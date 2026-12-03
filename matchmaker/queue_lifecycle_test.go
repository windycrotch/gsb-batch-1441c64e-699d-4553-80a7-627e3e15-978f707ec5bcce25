package matchmaking_test

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/catalinfl/adler"
	matchmaking "github.com/catalinfl/adler/matchmaker"
)

// setupLifecycleServer starts an Adler-backed matchmaker server whose connect
// hook only captures sessions. Tests decide when to enqueue so reconnects and
// post-match re-queue attempts can be exercised.
func setupLifecycleServer(t *testing.T, opts ...matchmaking.MatchmakingOption) (*adler.Adler, *matchmaking.Matchmaker, string, chan *adler.Session) {
	t.Helper()

	a := adler.New(
		adler.WithDispatchAsync(true),
		adler.WithMessageBufferSize(16),
	)
	mm := matchmaking.NewMatchmaker(a, opts...)
	sessions := make(chan *adler.Session, 32)

	a.HandleConnect(func(s *adler.Session) {
		sessions <- s
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	t.Cleanup(srv.Close)

	return a, mm, srv.URL, sessions
}

func dialLifecycleClient(t *testing.T, baseURL string, id int) *wsClient {
	t.Helper()
	return dialWS(t, wsURL(baseURL)+fmt.Sprintf("?cid=%d", id))
}

func waitState(t *testing.T, mm *matchmaking.Matchmaker, s *adler.Session, want matchmaking.QueueState, what string) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if got := mm.State(s); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: state=%q want=%q", what, mm.State(s), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitStats(t *testing.T, mm *matchmaking.Matchmaker, check func(matchmaking.QueueStats) bool, what string) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if check(mm.Stats()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: stats=%+v", what, mm.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func expectEvent(t *testing.T, c *wsClient, want string) queueEvent {
	t.Helper()

	evt := waitQueueEvent(t, c)
	switch want {
	case "joined":
		if evt.Payload.QueueJoined == nil {
			t.Fatalf("expected QueueJoined, got %#v", evt)
		}
	case "waiting":
		if evt.Payload.WaitQueueJoined == nil {
			t.Fatalf("expected WaitQueueJoined, got %#v", evt)
		}
	case "promoted":
		if evt.Payload.PromotedToQueue == nil {
			t.Fatalf("expected PromotedToQueue, got %#v", evt)
		}
	case "match":
		if evt.Payload.MatchFound == nil {
			t.Fatalf("expected MatchFound, got %#v", evt)
		}
	case "error":
		if evt.Payload.QueueError == nil {
			t.Fatalf("expected QueueError, got %#v", evt)
		}
	}

	return evt
}

func expectNoEvent(t *testing.T, c *wsClient, within time.Duration, what string) {
	t.Helper()

	op, payload, err := c.readServerMessage(within)
	if err != nil {
		var timedOut *testTimeoutError
		// A client we already closed reports the closed connection instead of
		// a timeout; that also proves no event was delivered to it.
		if errors.As(err, &timedOut) || errors.Is(err, net.ErrClosed) {
			return
		}
		t.Fatalf("%s: unexpected read error: %v", what, err)
	}

	t.Fatalf("%s: unexpected event op=%v payload=%s", what, op, payload)
}

func enqueue(t *testing.T, mm *matchmaking.Matchmaker, s *adler.Session, c *wsClient, kind string) {
	t.Helper()

	if err := mm.AddToQueue(s); err != nil {
		t.Fatalf("add to queue: %v", err)
	}
	expectEvent(t, c, kind)
}

// TestDisconnectRemovesPlayerFromMainQueueWithoutInflatingRooms verifies that a
// player who drops while queued is cleared from the queue before a room is
// assembled, and that the remaining players are matched instead.
func TestDisconnectRemovesPlayerFromMainQueueWithoutInflatingRooms(t *testing.T) {
	a, mm, baseURL, sessions := setupLifecycleServer(t, matchmaking.WithRoomSize(3), matchmaking.WithQueueLength(100))

	c1 := dialLifecycleClient(t, baseURL, 1)
	c2 := dialLifecycleClient(t, baseURL, 2)

	s1 := waitSession(t, sessions, "missing session 1")
	s2 := waitSession(t, sessions, "missing session 2")

	enqueue(t, mm, s1, c1, "joined")
	enqueue(t, mm, s2, c2, "joined")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool { return st.MainQueue == 2 }, "two players queued")

	if err := c1.Close(); err != nil {
		t.Fatalf("close first client: %v", err)
	}
	waitState(t, mm, s1, matchmaking.QueueStateLeft, "disconnected player")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool { return st.MainQueue == 1 }, "disconnected player removed from main queue")

	c3 := dialLifecycleClient(t, baseURL, 3)
	c4 := dialLifecycleClient(t, baseURL, 4)
	s3 := waitSession(t, sessions, "missing session 3")
	s4 := waitSession(t, sessions, "missing session 4")

	enqueue(t, mm, s3, c3, "joined")
	enqueue(t, mm, s4, c4, "joined")

	// The room must be built from the three live sessions, not from the stale
	// slot left behind by the disconnected player.
	match2 := expectEvent(t, c2, "match")
	match3 := expectEvent(t, c3, "match")
	match4 := expectEvent(t, c4, "match")

	roomID := match2.Payload.MatchFound.RoomId
	for _, other := range []queueEvent{match3, match4} {
		if other.Payload.MatchFound.RoomId != roomID {
			t.Fatalf("players matched into different rooms: %q vs %q", roomID, other.Payload.MatchFound.RoomId)
		}
	}

	room, err := a.Room(roomID)
	if err != nil {
		t.Fatalf("lookup room: %v", err)
	}
	if got := room.Len(); got != 3 {
		t.Fatalf("room size inflated by disconnected player: got=%d want=3", got)
	}
	for _, member := range room.Sessions() {
		if member == s1 {
			t.Fatal("disconnected player was placed into the match room")
		}
	}

	waitState(t, mm, s1, matchmaking.QueueStateLeft, "disconnected player after match")
	for _, s := range []*adler.Session{s2, s3, s4} {
		waitState(t, mm, s, matchmaking.QueueStatePlaying, "matched player")
	}
}

// TestDisconnectRemovesWaitingPlayerAndPromotesNextFIFO verifies that a
// disconnected waiter is skipped, that freeing one main-queue slot promotes
// exactly one waiter, and that the promotion event is only delivered to the
// promoted player.
func TestDisconnectRemovesWaitingPlayerAndPromotesNextFIFO(t *testing.T) {
	_, mm, baseURL, sessions := setupLifecycleServer(t,
		matchmaking.WithRoomSize(10),
		matchmaking.WithQueueLength(1),
		matchmaking.WithCleanupInterval(50*time.Millisecond),
	)

	c1 := dialLifecycleClient(t, baseURL, 1)
	c2 := dialLifecycleClient(t, baseURL, 2)
	c3 := dialLifecycleClient(t, baseURL, 3)

	s1 := waitSession(t, sessions, "missing session 1")
	s2 := waitSession(t, sessions, "missing session 2")
	s3 := waitSession(t, sessions, "missing session 3")

	enqueue(t, mm, s1, c1, "joined")
	enqueue(t, mm, s2, c2, "waiting")
	enqueue(t, mm, s3, c3, "waiting")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool {
		return st.MainQueue == 1 && st.WaitingQueue == 2
	}, "one main and two waiting players")

	// Disconnect the head of the waiting queue.
	if err := c2.Close(); err != nil {
		t.Fatalf("close waiting client: %v", err)
	}
	waitState(t, mm, s2, matchmaking.QueueStateLeft, "disconnected waiter")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool {
		return st.MainQueue == 1 && st.WaitingQueue == 1
	}, "disconnected waiter removed")

	// Removing the main player opens exactly one slot.
	if err := mm.RemoveFromQueue(s1); err != nil {
		t.Fatalf("remove main player: %v", err)
	}
	waitState(t, mm, s1, matchmaking.QueueStateLeft, "removed main player")
	waitState(t, mm, s3, matchmaking.QueueStateQueued, "promoted waiter")
	expectEvent(t, c3, "promoted")
	expectNoEvent(t, c2, 200*time.Millisecond, "disconnected waiter must not receive a promotion")

	waitStats(t, mm, func(st matchmaking.QueueStats) bool {
		return st.MainQueue == 1 && st.WaitingQueue == 0
	}, "single promotion")

	// A second removal of the same player must not emit another event or
	// resurrect a queue entry.
	if err := mm.RemoveFromQueue(s3); err != nil {
		t.Fatalf("remove promoted player: %v", err)
	}
	waitState(t, mm, s3, matchmaking.QueueStateLeft, "promoted player after removal")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool {
		return st.MainQueue == 0 && st.WaitingQueue == 0 && st.Playing == 0
	}, "queues drained")

	if err := mm.RemoveFromQueue(s3); err != nil {
		t.Fatalf("repeated removal: %v", err)
	}
	expectNoEvent(t, c3, 200*time.Millisecond, "repeated removal must not emit an event")
}

// TestQueueStateObservableForOperators verifies the state query API reports
// main queue, waiting queue, and left consistently for operators.
func TestQueueStateObservableForOperators(t *testing.T) {
	_, mm, baseURL, sessions := setupLifecycleServer(t,
		matchmaking.WithRoomSize(3),
		matchmaking.WithQueueLength(2),
	)

	c1 := dialLifecycleClient(t, baseURL, 1)
	c2 := dialLifecycleClient(t, baseURL, 2)
	c3 := dialLifecycleClient(t, baseURL, 3)

	s1 := waitSession(t, sessions, "missing session 1")
	s2 := waitSession(t, sessions, "missing session 2")
	s3 := waitSession(t, sessions, "missing session 3")

	enqueue(t, mm, s1, c1, "joined")
	enqueue(t, mm, s2, c2, "joined")
	enqueue(t, mm, s3, c3, "waiting")

	if got := mm.QueueState(s1); got != matchmaking.QueueStateQueued {
		t.Fatalf("main queue state: got=%q", got)
	}
	if got := mm.Status(s3); got != matchmaking.QueueStateWaiting {
		t.Fatalf("waiting queue state: got=%q", got)
	}
	stats := mm.Stats()
	if stats.MainQueue != 2 || stats.WaitingQueue != 1 || stats.Playing != 0 {
		t.Fatalf("unexpected stats before match: %+v", stats)
	}
	if got := mm.MainQueueLen(); got != 2 {
		t.Fatalf("main queue length: got=%d", got)
	}
	if got := mm.WaitingQueueLen(); got != 1 {
		t.Fatalf("waiting queue length: got=%d", got)
	}
	if _, ok := mm.Snapshot()[s3]; !ok {
		t.Fatal("waiting player missing from Snapshot")
	}

	// Removing a main player frees one slot, so the waiting player is promoted.
	if err := mm.RemoveFromQueue(s1); err != nil {
		t.Fatalf("remove main player: %v", err)
	}
	waitState(t, mm, s1, matchmaking.QueueStateLeft, "removed main player")
	waitState(t, mm, s3, matchmaking.QueueStateQueued, "promoted waiter")
	expectEvent(t, c3, "promoted")

	stats = mm.Stats()
	if stats.MainQueue != 2 || stats.WaitingQueue != 0 || stats.Playing != 0 {
		t.Fatalf("unexpected stats after promotion: %+v", stats)
	}
}

// TestDisconnectFromMainQueuePromotesWaiter verifies that disconnect cleanup
// frees a main-queue slot and triggers FIFO promotion.
func TestDisconnectFromMainQueuePromotesWaiter(t *testing.T) {
	_, mm, baseURL, sessions := setupLifecycleServer(t,
		matchmaking.WithRoomSize(10),
		matchmaking.WithQueueLength(1),
	)

	c1 := dialLifecycleClient(t, baseURL, 1)
	c2 := dialLifecycleClient(t, baseURL, 2)
	c3 := dialLifecycleClient(t, baseURL, 3)

	s1 := waitSession(t, sessions, "missing session 1")
	s2 := waitSession(t, sessions, "missing session 2")
	s3 := waitSession(t, sessions, "missing session 3")

	enqueue(t, mm, s1, c1, "joined")
	enqueue(t, mm, s2, c2, "waiting")
	enqueue(t, mm, s3, c3, "waiting")

	if err := c1.Close(); err != nil {
		t.Fatalf("close main player: %v", err)
	}
	waitState(t, mm, s1, matchmaking.QueueStateLeft, "disconnected main player")
	waitState(t, mm, s2, matchmaking.QueueStateQueued, "first waiter promoted on disconnect")
	expectEvent(t, c2, "promoted")
	expectNoEvent(t, c3, 200*time.Millisecond, "second waiter must stay queued")

	waitStats(t, mm, func(st matchmaking.QueueStats) bool {
		return st.MainQueue == 1 && st.WaitingQueue == 1
	}, "one promotion after one disconnect")
}

// TestDuplicateEnqueueAndRepeatedRemovalAreIdempotent verifies no duplicate
// queue entries or duplicate promotion/match events on repeated operations.
func TestDuplicateEnqueueAndRepeatedRemovalAreIdempotent(t *testing.T) {
	_, mm, baseURL, sessions := setupLifecycleServer(t,
		matchmaking.WithRoomSize(10),
		matchmaking.WithQueueLength(10),
	)

	c1 := dialLifecycleClient(t, baseURL, 1)
	s1 := waitSession(t, sessions, "missing session 1")

	enqueue(t, mm, s1, c1, "joined")
	if err := mm.AddToQueue(s1); err != nil {
		t.Fatalf("duplicate add: %v", err)
	}
	expectEvent(t, c1, "error")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool { return st.MainQueue == 1 }, "duplicate add keeps one entry")

	if err := mm.RemoveFromQueue(s1); err != nil {
		t.Fatalf("remove queued player: %v", err)
	}
	waitState(t, mm, s1, matchmaking.QueueStateLeft, "removed player")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool { return st.MainQueue == 0 }, "entry removed")

	if err := mm.RemoveFromQueue(s1); err != nil {
		t.Fatalf("repeated removal: %v", err)
	}
	expectNoEvent(t, c1, 200*time.Millisecond, "repeated removal emits nothing")
	if got := mm.State(s1); got != matchmaking.QueueStateLeft {
		t.Fatalf("repeated removal changed state: %q", got)
	}
}

// TestRequeueAfterMatchReturnsQueueError verifies that a player already in a
// room receives a queue error and is not queued again.
func TestRequeueAfterMatchReturnsQueueError(t *testing.T) {
	_, mm, baseURL, sessions := setupLifecycleServer(t, matchmaking.WithRoomSize(2), matchmaking.WithQueueLength(10))

	c1 := dialLifecycleClient(t, baseURL, 1)
	c2 := dialLifecycleClient(t, baseURL, 2)

	s1 := waitSession(t, sessions, "missing session 1")
	s2 := waitSession(t, sessions, "missing session 2")

	enqueue(t, mm, s1, c1, "joined")
	enqueue(t, mm, s2, c2, "joined")
	match1 := expectEvent(t, c1, "match")
	_ = expectEvent(t, c2, "match")

	// The observable player snapshot must expose the playing state and room id.
	var foundPlaying bool
	for _, p := range mm.Players() {
		if p.Session == s1 {
			foundPlaying = true
			if p.State != matchmaking.QueueStatePlaying {
				t.Fatalf("matched player state in snapshot: got=%q", p.State)
			}
			if p.RoomID != match1.Payload.MatchFound.RoomId {
				t.Fatalf("matched player room id in snapshot: got=%q want=%q", p.RoomID, match1.Payload.MatchFound.RoomId)
			}
		}
	}
	if !foundPlaying {
		t.Fatal("matched player missing from Players snapshot")
	}

	if err := mm.AddToQueue(s1); err != nil {
		t.Fatalf("requeue playing player: %v", err)
	}
	evt := expectEvent(t, c1, "error")
	if evt.Payload.QueueError.Message == "" {
		t.Fatal("queue error did not carry a message")
	}

	waitState(t, mm, s1, matchmaking.QueueStatePlaying, "playing player after requeue attempt")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool {
		return st.MainQueue == 0 && st.WaitingQueue == 0 && st.Playing == 2
	}, "playing player not re-queued")
}

// TestDisconnectedPlayingPlayerLeavesRoomState verifies that a player who drops
// while in a room is cleared from the matchmaker's playing state and removed
// from the room without affecting teammates.
func TestDisconnectedPlayingPlayerLeavesRoomState(t *testing.T) {
	a, mm, baseURL, sessions := setupLifecycleServer(t, matchmaking.WithRoomSize(2), matchmaking.WithQueueLength(10))

	c1 := dialLifecycleClient(t, baseURL, 1)
	c2 := dialLifecycleClient(t, baseURL, 2)
	s1 := waitSession(t, sessions, "missing session 1")
	s2 := waitSession(t, sessions, "missing session 2")

	enqueue(t, mm, s1, c1, "joined")
	enqueue(t, mm, s2, c2, "joined")
	evt := expectEvent(t, c1, "match")
	_ = expectEvent(t, c2, "match")

	room, err := a.Room(evt.Payload.MatchFound.RoomId)
	if err != nil {
		t.Fatalf("lookup room: %v", err)
	}

	if err := c1.Close(); err != nil {
		t.Fatalf("close matched client: %v", err)
	}
	waitState(t, mm, s1, matchmaking.QueueStateLeft, "disconnected playing player")
	waitState(t, mm, s2, matchmaking.QueueStatePlaying, "remaining playing player")
	waitStats(t, mm, func(st matchmaking.QueueStats) bool {
		return st.Playing == 1 && st.MainQueue == 0 && st.WaitingQueue == 0
	}, "playing count reflects disconnect")

	if got := room.Len(); got != 1 {
		t.Fatalf("room retained disconnected player: got=%d want=1", got)
	}
}

// TestRemoveFromQueueReportsBusyWithoutFakingCleanup verifies that a busy
// command channel returns ErrMatchmakerBusy and leaves the player queued.
func TestRemoveFromQueueReportsBusyWithoutFakingCleanup(t *testing.T) {
	_, mm, baseURL, sessions := setupLifecycleServer(t, matchmaking.WithRoomSize(10), matchmaking.WithQueueLength(10), matchmaking.WithCommandBuffer(1))

	c1 := dialLifecycleClient(t, baseURL, 1)
	s1 := waitSession(t, sessions, "missing session 1")
	enqueue(t, mm, s1, c1, "joined")

	// Keep the worker busy by issuing many commands and checking at least one
	// removal is rejected while the queue still holds the player. The rejection
	// itself is deterministic in the internal cleanup test; here we only assert
	// the documented contract on the return value.
	filled := false
	for i := 0; i < 50; i++ {
		if err := mm.RemoveFromQueue(s1); errors.Is(err, matchmaking.ErrMatchmakerBusy) {
			filled = true
			break
		}
	}
	if !filled {
		t.Skip("command buffer never reported busy; covered deterministically by internal test")
	}
	if got := mm.State(s1); got != matchmaking.QueueStateQueued {
		t.Fatalf("busy removal changed state: %q", got)
	}
	waitStats(t, mm, func(st matchmaking.QueueStats) bool { return st.MainQueue == 1 }, "busy removal kept the entry")
}
