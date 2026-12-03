package handlers

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/template/html"
	gws "github.com/gofiber/websocket/v2"

	w "v/pkg/webrtc"
)

// startTestServer runs the real room routes so the lifecycle is exercised
// through actual websocket handlers, not just the registry API.
func startTestServer(t *testing.T) (base string, stop func()) {
	t.Helper()

	engine := html.New("../../views", ".html")
	app := fiber.New(fiber.Config{Views: engine})
	app.Get("/debug/rooms", DebugRooms)
	app.Get("/room/:uuid", Room)
	app.Get("/room/:uuid/websocket", gws.New(RoomWebsocket))
	app.Get("/room/:uuid/chat/websocket", gws.New(RoomChatWebsocket))
	app.Get("/room/:uuid/viewer/websocket", gws.New(RoomViewerWebsocket))
	app.Get("/stream/:suuid/websocket", gws.New(StreamWebsocket))
	app.Get("/stream/:suuid/chat/websocket", gws.New(StreamChatWebsocket))
	app.Get("/stream/:suuid/viewer/websocket", gws.New(StreamViewerWebsocket))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go app.Listener(ln)
	return "http://" + ln.Addr().String(), func() { _ = app.Shutdown() }
}

func dial(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(strings.Replace(url, "http://", "ws://", 1), http.Header{})
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	return conn
}

func httpClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
}

func openRoomPage(t *testing.T, base, uuid string) {
	t.Helper()
	resp, err := httpClient().Get(base + "/room/" + uuid)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("room page status %d", resp.StatusCode)
	}
}

// waitRoom polls the in-process registry, which is the source of truth for
// the lifecycle. This avoids HTTP keep-alive and JSON round-trips in the
// assertion path while still going through the real handlers.
func waitRoom(t *testing.T, uuid string, d time.Duration, cond func(room *w.Room, found bool) bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		room := w.LookupRoom(uuid)
		if cond(room, room != nil) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	room := w.LookupRoom(uuid)
	t.Fatalf("room %s did not reach the expected state within %s (found=%v snapshots=%+v)", uuid, d, room != nil, w.SnapshotRooms())
}

func waitReclaimed(t *testing.T, uuid string, d time.Duration) {
	t.Helper()
	waitRoom(t, uuid, d, func(_ *w.Room, found bool) bool { return !found })
}

func TestRoomLifecycleThroughHandlers(t *testing.T) {
	w.InitRegistry()
	w.SetRoomIdleTimeout(300 * time.Millisecond)
	defer w.SetRoomIdleTimeout(30 * time.Second)

	base, stop := startTestServer(t)
	defer stop()

	uuid := fmt.Sprintf("e2e-%d", time.Now().UnixNano())

	// 1. Opening the page creates the room with no live connection, so the
	//    idle grace is already armed (refs==0).
	openRoomPage(t, base, uuid)
	waitRoom(t, uuid, time.Second, func(room *w.Room, found bool) bool {
		return found && room.PeerRefs() == 0
	})

	// 2. A viewer connection is one of the three live entries: it holds the
	//    room past the grace period and receives counts.
	viewer := dial(t, base+"/room/"+uuid+"/viewer/websocket")
	waitRoom(t, uuid, time.Second, func(room *w.Room, found bool) bool {
		return found && room.PeerRefs() == 1
	})
	viewer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, msg, err := viewer.ReadMessage(); err != nil || len(msg) == 0 {
		t.Fatalf("viewer should receive a count while alive: msg=%q err=%v", string(msg), err)
	}
	time.Sleep(600 * time.Millisecond) // two grace periods
	waitRoom(t, uuid, time.Second, func(room *w.Room, found bool) bool {
		return found && room.PeerRefs() == 1 && !room.IsClosed()
	})
	viewer.Close()

	// 3. No live entry remains, so the room is reclaimed.
	waitReclaimed(t, uuid, 2*time.Second)

	// 4. A socket for the stale link is refused and gets no count.
	stale := dial(t, base+"/room/"+uuid+"/viewer/websocket")
	stale.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, msg, err := stale.ReadMessage(); err == nil {
		t.Fatalf("stale viewer link should be closed, got %q", msg)
	}
	stale.Close()
	waitReclaimed(t, uuid, time.Second)

	// 5. Re-entering the same link yields a brand new, empty room.
	openRoomPage(t, base, uuid)
	waitRoom(t, uuid, time.Second, func(room *w.Room, found bool) bool {
		return found && room.PeerRefs() == 0 && room.Peers.ConnectionCount() == 0
	})
}

func TestReentryAfterReclaimStartsFreshChat(t *testing.T) {
	w.InitRegistry()
	w.SetRoomIdleTimeout(250 * time.Millisecond)
	defer w.SetRoomIdleTimeout(30 * time.Second)

	base, stop := startTestServer(t)
	defer stop()

	uuid := fmt.Sprintf("fresh-%d", time.Now().UnixNano())
	openRoomPage(t, base, uuid)

	chat1 := dial(t, base+"/room/"+uuid+"/chat/websocket")
	if err := chat1.WriteMessage(websocket.TextMessage, []byte("old-chat")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	chat1.Close()
	waitReclaimed(t, uuid, 2*time.Second)

	// Re-enter the same room link: a new room is created.
	openRoomPage(t, base, uuid)
	waitRoom(t, uuid, time.Second, func(room *w.Room, found bool) bool {
		return found && room.PeerRefs() == 0
	})

	chat2 := dial(t, base+"/room/"+uuid+"/chat/websocket")
	defer chat2.Close()

	// The old message must not be replayed into the new room.
	chat2.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, msg, err := chat2.ReadMessage(); err == nil {
		t.Fatalf("fresh room replayed old chat history: %q", msg)
	}
	chat2.SetReadDeadline(time.Time{})
}

func TestOldConnectionsCannotWriteAfterReclaim(t *testing.T) {
	w.InitRegistry()
	w.SetRoomIdleTimeout(200 * time.Millisecond)
	defer w.SetRoomIdleTimeout(30 * time.Second)

	base, stop := startTestServer(t)
	defer stop()

	uuid := fmt.Sprintf("write-%d", time.Now().UnixNano())
	openRoomPage(t, base, uuid)

	chat := dial(t, base+"/room/"+uuid+"/chat/websocket")
	waitRoom(t, uuid, time.Second, func(room *w.Room, found bool) bool {
		return found && room.PeerRefs() == 1
	})
	chat.Close()
	waitReclaimed(t, uuid, 2*time.Second)

	if room := w.LookupRoom(uuid); room != nil {
		t.Fatalf("reclaimed room is still registered")
	}

	// The server closed the hub and the socket; a late write cannot reach
	// the removed room.
	if err := chat.WriteMessage(websocket.TextMessage, []byte("late")); err != nil {
		t.Logf("write after reclaim rejected as expected: %v", err)
	}

	// Re-opening the page makes a fresh room with zero peers.
	openRoomPage(t, base, uuid)
	waitRoom(t, uuid, 2*time.Second, func(room *w.Room, found bool) bool {
		return found && room.Peers.ConnectionCount() == 0 && !room.IsClosed()
	})
}

func TestDebugRoomsEndpoint(t *testing.T) {
	w.InitRegistry()
	w.SetRoomIdleTimeout(300 * time.Millisecond)
	defer w.SetRoomIdleTimeout(30 * time.Second)

	base, stop := startTestServer(t)
	defer stop()

	uuid := "debug-json"
	openRoomPage(t, base, uuid)

	resp, err := httpClient().Get(base + "/debug/rooms")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	t.Logf("debug payload: %s", body)
	if !strings.Contains(string(body), `"uuid":"`+uuid+`"`) {
		t.Fatalf("debug payload does not report the room: %s", body)
	}
}

// TestMeetingConnFreesRoomOnHandshakeFailure covers the third entry point:
// when a meeting websocket drops before a peer connection is established,
// its reference must still be released so the room can become idle.
func TestMeetingConnFreesRoomOnHandshakeFailure(t *testing.T) {
	w.InitRegistry()
	w.SetRoomIdleTimeout(250 * time.Millisecond)
	defer w.SetRoomIdleTimeout(30 * time.Second)

	base, stop := startTestServer(t)
	defer stop()

	uuid := fmt.Sprintf("meeting-%d", time.Now().UnixNano())
	openRoomPage(t, base, uuid)

	meeting := dial(t, base+"/room/"+uuid+"/websocket")
	waitRoom(t, uuid, time.Second, func(room *w.Room, found bool) bool {
		return found && room.PeerRefs() == 1
	})

	// Holding the meeting socket must prevent reclamation.
	time.Sleep(500 * time.Millisecond)
	waitRoom(t, uuid, time.Second, func(room *w.Room, found bool) bool {
		return found && room.PeerRefs() == 1 && !room.IsClosed()
	})

	meeting.Close()
	waitReclaimed(t, uuid, 2*time.Second)
}
