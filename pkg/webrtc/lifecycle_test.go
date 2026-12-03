package webrtc

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"v/pkg/chat"
)

func resetRegistry(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		SetRoomIdleTimeout(30 * time.Second)
	})

	RoomsLock.Lock()
	for _, room := range Rooms {
		room.mu.Lock()
		if !room.closed {
			room.closed = true
			close(room.done)
		}
		room.mu.Unlock()
		room.Hub.Shutdown()
		room.Peers.Close()
	}
	Rooms = make(map[string]*Room)
	Streams = make(map[string]*Room)
	RoomsLock.Unlock()

	InitRegistry()
}

func eventually(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", d)
}

func TestRoomReclaimedAfterIdleGrace(t *testing.T) {
	resetRegistry(t)
	SetRoomIdleTimeout(40 * time.Millisecond)
	uuid := "room-1"

	_, _, room := GetOrCreateRoom(uuid)
	if room == nil {
		t.Fatal("expected a room")
	}

	eventually(t, 200*time.Millisecond, func() bool {
		return RoomCount() == 0 && StreamCount() == 0
	})
	if !room.IsClosed() {
		t.Fatal("room should be closed after the grace period")
	}
	if !room.Hub.Closed() {
		t.Fatal("chat hub should be shut down with the room")
	}
}

func TestEveryConnectionKindKeepsRoomAlive(t *testing.T) {
	kinds := map[string]func(string) (*Room, bool){
		"meeting": AcquireRoom,
		"chat":    AcquireExistingRoom,
		"viewer":  AcquireExistingRoom,
		"stream": func(u string) (*Room, bool) {
			return AcquireExistingStream(StreamUUID(u))
		},
	}

	for name, acquire := range kinds {
		name, acquire := name, acquire
		t.Run(name, func(t *testing.T) {
			resetRegistry(t)
			SetRoomIdleTimeout(40 * time.Millisecond)
			uuid := "room-" + name

			_, suuid, _ := GetOrCreateRoom(uuid)
			var room *Room
			var ok bool
			if name == "stream" {
				room, ok = AcquireExistingStream(suuid)
			} else {
				room, ok = acquire(uuid)
			}
			if !ok || room == nil {
				t.Fatalf("%s connection did not acquire a room", name)
			}

			// Beyond the grace period the room must survive.
			time.Sleep(150 * time.Millisecond)
			if room.IsClosed() {
				t.Fatalf("%s connection should keep the room alive", name)
			}
			if RoomCount() != 1 {
				t.Fatalf("room must stay registered, count=%d", RoomCount())
			}

			ReleaseRoom(room)
			eventually(t, 200*time.Millisecond, func() bool {
				return room.IsClosed() && RoomCount() == 0
			})
		})
	}
}

func TestReconnectDuringGraceCancelsReclaim(t *testing.T) {
	resetRegistry(t)
	SetRoomIdleTimeout(60 * time.Millisecond)
	uuid := "room-reconnect"

	_, _, room := GetOrCreateRoom(uuid)
	acquired, ok := AcquireRoom(uuid)
	if !ok || acquired != room {
		t.Fatal("expected to acquire the existing room")
	}
	ReleaseRoom(room)

	// Re-enter while the grace timer is still armed.
	time.Sleep(20 * time.Millisecond)
	again, ok := AcquireExistingRoom(uuid)
	if !ok {
		t.Fatal("reconnect within the grace period should reuse the room")
	}
	if again != room {
		t.Fatal("reconnect within the grace period must reuse the same room object")
	}

	time.Sleep(120 * time.Millisecond)
	if room.IsClosed() {
		t.Fatal("reconnect must cancel the pending reclaim")
	}

	ReleaseRoom(again)
	eventually(t, 200*time.Millisecond, func() bool { return room.IsClosed() })
}

func TestChatHubClosedOnReclaimStopsWrites(t *testing.T) {
	resetRegistry(t)
	SetRoomIdleTimeout(30 * time.Millisecond)

	_, _, room := GetOrCreateRoom("room-chat")
	room, ok := AcquireRoom("room-chat")
	if !ok {
		t.Fatal("acquire failed")
	}
	// Hold the room so the reclaim happens deliberately via ReleaseRoom, not
	// because a short test grace happened to expire mid-setup.
	SetRoomIdleTimeout(30 * time.Millisecond)

	messages := make(chan []byte, 8)
	client := &chat.Client{Hub: room.Hub, Send: messages}
	if !room.Hub.Register(client) {
		t.Fatal("register failed")
	}

	releaseDone := make(chan struct{})
	go func() {
		defer close(releaseDone)
		for {
			select {
			case msg := <-messages:
				select {
				case sink <- msg:
				default:
				}
			case <-room.Hub.Done():
				return
			}
		}
	}()

	// Broadcasting before reclaim works.
	if !room.Hub.Broadcast([]byte("before")) {
		t.Fatal("broadcast before reclaim should succeed")
	}

	ReleaseRoom(room)
	eventually(t, 200*time.Millisecond, func() bool { return room.Hub.Closed() })
	// A drained broadcast may still be accepted by the channel while Run is
	// finishing up; wait for Run to exit before asserting refusal.
	select {
	case <-room.Hub.Done():
	}
	time.Sleep(20 * time.Millisecond)

	// Broadcasting after reclaim must be refused: the hub is closed.
	if room.Hub.Broadcast([]byte("after")) {
		t.Fatal("broadcast after reclaim must be refused")
	}

	// New chat clients can no longer register.
	late := &chat.Client{Hub: room.Hub, Send: make(chan []byte, 1)}
	if room.Hub.Register(late) {
		t.Fatal("register on a reclaimed hub must be refused")
	}
	<-releaseDone
}

var sink = make(chan []byte, 1)

func TestOldViewerStopsReceivingCounts(t *testing.T) {
	resetRegistry(t)
	SetRoomIdleTimeout(30 * time.Millisecond)

	_, _, room := GetOrCreateRoom("room-viewer")
	room, ok := AcquireExistingRoom("room-viewer")
	if !ok {
		t.Fatal("acquire failed")
	}
	ReleaseRoom(room)

	var writes int32
	stop := make(chan struct{})
	go func() {
		<-room.Done()
		close(stop)
	}()

	ViewerPump(room.Done(), time.NewTicker(5*time.Millisecond).C, func() int { return 0 }, func(string) error {
		atomic.AddInt32(&writes, 1)
		return nil
	})

	select {
	case <-stop:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("room was not reclaimed")
	}
	before := atomic.LoadInt32(&writes)

	// Give a would-be rogue pump time to keep writing if it were still alive.
	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(&writes) != before {
		t.Fatalf("viewer pump kept writing after reclaim: %d -> %d", before, atomic.LoadInt32(&writes))
	}
}

func TestReentryAfterReclaimStartsFresh(t *testing.T) {
	resetRegistry(t)
	SetRoomIdleTimeout(30 * time.Millisecond)
	uuid := "room-fresh"

	_, suuid, old := GetOrCreateRoom(uuid)
	room, ok := AcquireRoom(uuid)
	if !ok {
		t.Fatal("acquire failed")
	}
	if !room.Hub.Broadcast([]byte("old message")) {
		t.Fatal("broadcast before reclaim must succeed")
	}
	ReleaseRoom(room)
	eventually(t, 200*time.Millisecond, func() bool { return old.IsClosed() })

	fresh, ok := AcquireRoom(uuid)
	if !ok {
		t.Fatal("re-entry after reclaim should succeed")
	}
	if fresh == old {
		t.Fatal("re-entry after reclaim must get a brand new room")
	}
	if fresh.Hub == old.Hub {
		t.Fatal("fresh room must have a brand new chat hub")
	}
	if fresh.Peers == old.Peers {
		t.Fatal("fresh room must have brand new peers")
	}
	if fresh.Peers.ConnectionCount() != 0 {
		t.Fatalf("fresh room must start empty, got %d peers", fresh.Peers.ConnectionCount())
	}

	RoomsLock.RLock()
	mapped := Rooms[uuid]
	streamed := Streams[suuid]
	RoomsLock.RUnlock()
	if mapped != fresh || streamed != fresh {
		t.Fatal("registry must point at the fresh room only")
	}
}

func TestReclaimAndReentryRaceKeepsSingleRoom(t *testing.T) {
	for i := 0; i < 200; i++ {
		resetRegistry(t)
		SetRoomIdleTimeout(5 * time.Millisecond)
		uuid := fmt.Sprintf("race-%d", i)

		_, _, room := GetOrCreateRoom(uuid)
		if _, ok := AcquireRoom(uuid); !ok {
			t.Fatalf("iteration %d: initial acquire failed", i)
		}
		ReleaseRoom(room)

		// Fire the re-entry right around the grace deadline.
		time.Sleep(5 * time.Millisecond)
		entrant, ok := AcquireRoom(uuid)
		if !ok {
			t.Fatalf("iteration %d: re-entry failed", i)
		}

		RoomsLock.RLock()
		mapped := Rooms[uuid]
		RoomsLock.RUnlock()

		if mapped != entrant {
			if !room.IsClosed() {
				t.Fatalf("iteration %d: new entrant does not own the map entry and old room is not closed", i)
			}
		}
		if room.IsClosed() && entrant == room {
			t.Fatalf("iteration %d: new entrant received the room being reclaimed", i)
		}
		if !room.IsClosed() && mapped == room {
			// Reclaim was cancelled: the entrant must be the same room.
			if entrant != room {
				t.Fatalf("iteration %d: reclaim cancelled but entrant got another room", i)
			}
		}

		ReleaseRoom(entrant)
		eventually(t, 100*time.Millisecond, func() bool {
			return entrant.IsClosed() || entrant != room
		})
		eventually(t, 150*time.Millisecond, func() bool { return RoomCount() == 0 })
	}
}

func TestConcurrentAcquiresAtDeadline(t *testing.T) {
	resetRegistry(t)
	SetRoomIdleTimeout(10 * time.Millisecond)
	uuid := "race-many"

	_, _, room := GetOrCreateRoom(uuid)
	if _, ok := AcquireRoom(uuid); !ok {
		t.Fatal("initial acquire failed")
	}
	ReleaseRoom(room)
	time.Sleep(10 * time.Millisecond)

	const n = 16
	var wg sync.WaitGroup
	acquired := make([]*Room, n)
	okFlags := make([]bool, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			acquired[i], okFlags[i] = AcquireRoom(uuid)
		}(i)
	}
	wg.Wait()

	var live *Room
	for i := 0; i < n; i++ {
		if !okFlags[i] {
			t.Fatalf("g%d: acquire failed", i)
		}
		if live == nil {
			live = acquired[i]
		}
		if acquired[i] != live {
			t.Fatalf("g%d: concurrent entrants got different rooms", i)
		}
	}

	RoomsLock.RLock()
	mapped := Rooms[uuid]
	RoomsLock.RUnlock()
	if mapped != live {
		t.Fatal("registry must point at the room all entrants share")
	}

	for i := 0; i < n; i++ {
		ReleaseRoom(acquired[i])
	}
	eventually(t, 150*time.Millisecond, func() bool { return live.IsClosed() })
}
