package webrtc

import (
	"crypto/sha256"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"v/pkg/chat"

	"github.com/pion/webrtc/v3"
)

// defaultRoomIdleTimeout is the grace period a room with no live connections
// is kept before it is reclaimed.
const defaultRoomIdleTimeout = 30 * time.Second

// roomIdleTimeout holds the grace period in nanoseconds so it can be read and
// written safely while reclaim timers are being armed.
var roomIdleTimeout int64 = int64(defaultRoomIdleTimeout)

// IdleTimeout returns the current idle grace period.
func IdleTimeout() time.Duration {
	return time.Duration(atomic.LoadInt64(&roomIdleTimeout))
}

// SetRoomIdleTimeout changes the idle grace period and returns the previous
// value.
func SetRoomIdleTimeout(d time.Duration) time.Duration {
	old := atomic.SwapInt64(&roomIdleTimeout, int64(d))
	return time.Duration(old)
}

// StreamUUID derives the public stream id of a room from its room id.
func StreamUUID(uuid string) string {
	h := sha256.New()
	h.Write([]byte(uuid))
	return fmt.Sprintf("%x", h.Sum(nil))
}

// GetOrCreateRoom returns the room for uuid, creating it when it does not
// exist. It does not acquire a connection reference: a freshly created room
// starts its idle grace immediately so that merely opening the page without
// connecting does not leak the room.
func GetOrCreateRoom(uuid string) (string, string, *Room) {
	suuid := StreamUUID(uuid)

	RoomsLock.Lock()
	defer RoomsLock.Unlock()

	if room := Rooms[uuid]; room != nil {
		if _, ok := Streams[suuid]; !ok {
			Streams[suuid] = room
		}
		return uuid, suuid, room
	}

	room := newRoom(uuid, suuid)
	Rooms[uuid] = room
	Streams[suuid] = room
	room.scheduleReclaimIfIdle()
	log.Printf("room %s created; idle reclaim scheduled in %s", uuid, IdleTimeout())
	return uuid, suuid, room
}

// AcquireRoom registers a live connection on the room for uuid, creating the
// room if needed. The caller must call ReleaseRoom when the connection ends.
// It returns false only if uuid is empty.
func AcquireRoom(uuid string) (*Room, bool) {
	if uuid == "" {
		return nil, false
	}
	suuid := StreamUUID(uuid)

	RoomsLock.Lock()
	defer RoomsLock.Unlock()

	room := Rooms[uuid]
	if room == nil {
		room = newRoom(uuid, suuid)
		Rooms[uuid] = room
		Streams[suuid] = room
		log.Printf("room %s created by an incoming connection; idle reclaim suspended", uuid)
	}

	if !room.acquire() {
		// The room is being reclaimed. It has already been (or is about to
		// be) removed from the maps, so replace it with a brand new one
		// while we still hold the registry lock. The new entrant never gets
		// a room that is shutting down.
		room = newRoom(uuid, suuid)
		Rooms[uuid] = room
		Streams[suuid] = room
		if !room.acquire() {
			// A room created and not yet exposed cannot be closed; this is
			// only reachable through a logic bug.
			panic("webrtc: freshly created room is closed")
		}
		log.Printf("room %s replaced while reclaiming; old connections keep the stale room only", uuid)
	}

	refs := room.PeerRefs()
	log.Printf("room %s acquired (refs=%d)", uuid, refs)
	return room, true
}

// AcquireExistingRoom registers a live connection on an already existing
// room. It returns false when the room does not exist or is being reclaimed,
// so a socket for a stale link never resurrects a room.
func AcquireExistingRoom(uuid string) (*Room, bool) {
	if uuid == "" {
		return nil, false
	}

	RoomsLock.Lock()
	defer RoomsLock.Unlock()

	room := Rooms[uuid]
	if room == nil || !room.acquire() {
		return nil, false
	}
	log.Printf("room %s acquired (refs=%d)", uuid, room.PeerRefs())
	return room, true
}

// AcquireExistingStream registers a live connection on the room behind the
// stream id suuid.
func AcquireExistingStream(suuid string) (*Room, bool) {
	if suuid == "" {
		return nil, false
	}

	RoomsLock.Lock()
	room := Streams[suuid]
	if room == nil || !room.acquire() {
		RoomsLock.Unlock()
		return nil, false
	}
	// PeerRefs is read while still holding RoomsLock, matching the lock order
	// (RoomsLock -> room.mu) used everywhere else.
	refs := room.PeerRefs()
	RoomsLock.Unlock()

	log.Printf("stream %s acquired (room refs=%d)", suuid, refs)
	return room, true
}

// LookupRoom returns the current room of uuid without changing its lifecycle.
func LookupRoom(uuid string) *Room {
	RoomsLock.RLock()
	defer RoomsLock.RUnlock()
	return Rooms[uuid]
}

// LookupStream returns the current room behind suuid without changing its
// lifecycle.
func LookupStream(suuid string) *Room {
	RoomsLock.RLock()
	defer RoomsLock.RUnlock()
	return Streams[suuid]
}

// RoomCount returns the number of rooms currently held in memory.
func RoomCount() int {
	RoomsLock.RLock()
	defer RoomsLock.RUnlock()
	return len(Rooms)
}

// StreamCount returns the number of stream entries currently held in memory.
func StreamCount() int {
	RoomsLock.RLock()
	defer RoomsLock.RUnlock()
	return len(Streams)
}

// ReleaseRoom ends the connection reference taken by AcquireRoom,
// AcquireExistingRoom or AcquireExistingStream. When the last reference goes
// away the idle grace starts.
func ReleaseRoom(room *Room) {
	if room == nil {
		return
	}
	room.release()
}

// Peers returns the room peers used to count participants and push counts.
func (r *Room) PeersList() *Peers {
	return r.Peers
}

// Done is closed when the room is reclaimed. Long lived connection loops must
// select on it so they stop writing to a room that no longer exists.
func (r *Room) Done() <-chan struct{} {
	return r.done
}

// IsClosed reports whether the room has been reclaimed.
func (r *Room) IsClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func newRoom(uuid, suuid string) *Room {
	hub := chat.NewHub()
	p := &Peers{TrackLocals: make(map[string]*webrtc.TrackLocalStaticRTP)}
	room := &Room{
		Peers: p,
		Hub:   hub,
		uuid:  uuid,
		suuid: suuid,
		done:  make(chan struct{}),
	}
	go hub.Run()
	return room
}

// acquire is called with RoomsLock held; refs and the grace timer live under
// the room mutex. Lock order everywhere is RoomsLock -> room.mu.
func (r *Room) acquire() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return false
	}
	if r.timer != nil {
		stopped := r.timer.Stop()
		r.timer = nil
		if !stopped {
			// The timer already fired and is waiting for RoomsLock. It will
			// observe refs > 0 below and abort the reclaim.
			log.Printf("room %s reconnect raced the grace deadline; reclaim cancelled", r.uuid)
		}
	}
	r.refs++
	return true
}

func (r *Room) release() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if r.refs > 0 {
		r.refs--
	}
	refs := r.refs
	r.mu.Unlock()

	log.Printf("room %s released (refs=%d)", r.uuid, refs)
	if refs == 0 {
		r.scheduleReclaimIfIdle()
	}
}

func (r *Room) scheduleReclaimIfIdle() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed || r.refs != 0 || r.timer != nil {
		return
	}
	grace := IdleTimeout()
	r.timer = time.AfterFunc(grace, func() {
		reclaimRoom(r)
	})
	log.Printf("room %s is idle; reclaim scheduled in %s", r.uuid, grace)
}

// reclaimRoom removes a room from the registry and stops everything attached
// to it. It is safe to call concurrently with AcquireRoom: both take
// RoomsLock, then the room mutex, so exactly one of the outcomes happens:
// either the reclaim wins and the next entrant creates a new room, or the
// entrant wins (refs > 0) and the reclaim is cancelled.
func reclaimRoom(r *Room) {
	RoomsLock.Lock()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		RoomsLock.Unlock()
		return
	}
	if Rooms[r.uuid] != r {
		// The entry was already replaced; do not touch the live mapping.
		r.timer = nil
		r.mu.Unlock()
		RoomsLock.Unlock()
		return
	}
	if r.refs != 0 {
		// A new connection arrived at the deadline. Keep the room.
		r.timer = nil
		refs := r.refs
		r.mu.Unlock()
		RoomsLock.Unlock()
		log.Printf("room %s became active again at the deadline (refs=%d); reclaim cancelled", r.uuid, refs)
		return
	}

	delete(Rooms, r.uuid)
	if room, ok := Streams[r.suuid]; ok && room == r {
		delete(Streams, r.suuid)
	}
	r.timer = nil
	r.closed = true
	close(r.done)
	r.mu.Unlock()
	RoomsLock.Unlock()

	// Stop the chat hub and every peer connection outside of the registry
	// locks. New connections can no longer obtain this room: it is closed
	// and absent from both maps.
	r.Hub.Shutdown()
	r.Peers.Close()
	log.Printf("room %s reclaimed after idle grace; chat hub stopped, viewer push stopped, old connections detached", r.uuid)
}

// ViewerPump periodically writes the viewer count until done is closed. It
// returns as soon as done closes, which is what makes a reclaimed room stop
// pushing counts to its old viewers.
func ViewerPump(done <-chan struct{}, tick <-chan time.Time, count func() int, write func(string) error) {
	for {
		select {
		case <-done:
			return
		case <-tick:
			if err := write(fmt.Sprintf("%d", count())); err != nil {
				return
			}
		}
	}
}

// RoomSnapshot is a point-in-time view of a room's lifecycle state, used by
// the debug endpoint and by tests.
type RoomSnapshot struct {
	UUID           string `json:"uuid"`
	StreamUUID     string `json:"streamUuid"`
	Refs           int    `json:"refs"`
	PendingReclaim bool   `json:"pendingReclaim"`
	Closed         bool   `json:"closed"`
	Peers          int    `json:"peers"`
	ChatClosed     bool   `json:"chatClosed"`
}

func (r *Room) snapshot() RoomSnapshot {
	r.mu.Lock()
	refs, closed := r.refs, r.closed
	pending := r.timer != nil && !closed
	r.mu.Unlock()

	return RoomSnapshot{
		UUID:           r.uuid,
		StreamUUID:     r.suuid,
		Refs:           refs,
		PendingReclaim: pending,
		Closed:         closed,
		Peers:          r.Peers.ConnectionCount(),
		ChatClosed:     r.Hub.Closed(),
	}
}

// SnapshotRooms returns a snapshot of every room currently in memory.
func SnapshotRooms() []RoomSnapshot {
	RoomsLock.RLock()
	defer RoomsLock.RUnlock()

	snaps := make([]RoomSnapshot, 0, len(Rooms))
	for _, room := range Rooms {
		snaps = append(snaps, room.snapshot())
	}
	return snaps
}

func InitRegistry() {
	RoomsLock.Lock()
	defer RoomsLock.Unlock()
	if Rooms == nil {
		Rooms = make(map[string]*Room)
	}
	if Streams == nil {
		Streams = make(map[string]*Room)
	}
}

// PeerRefs returns the number of live connection references held by the room.
func (r *Room) PeerRefs() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refs
}
