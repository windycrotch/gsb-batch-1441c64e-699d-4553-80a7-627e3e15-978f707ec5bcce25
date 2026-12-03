package matchmaking

import (
	"container/list"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalinfl/adler"
	"github.com/lxzan/gws"
)

// newTestMatchmaker builds a Matchmaker without starting the worker goroutine,
// so tests can drive the worker functions deterministically.
func newTestMatchmaker(buffer int) *Matchmaker {
	return &Matchmaker{
		commands:       make(chan matchmakingCommand, buffer),
		waitQueue:      list.New(),
		queue:          list.New(),
		inWaitQueueMap: map[*adler.Session]*list.Element{},
		inQueueMap:     map[*adler.Session]*list.Element{},
		maxQueue:       2,
		roomSize:       4,
		minRoomSize:    4,
		states:         map[*adler.Session]QueueState{},
		pendingCleanup: map[*adler.Session]struct{}{},
		cleanupCh:      make(chan struct{}, 1),
	}
}

// newLiveSession returns a session backed by a real Adler server so worker code
// that emits queue notifications can run without hitting a nil session store.
// The caller must close the returned connection to end the session.
func newLiveSession(t *testing.T) *adler.Session {
	t.Helper()

	a := adler.New(adler.WithMessageBufferSize(8))
	sessions := make(chan *adler.Session, 1)
	a.HandleConnect(func(s *adler.Session) { sessions <- s })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	t.Cleanup(srv.Close)

	conn, _, err := gws.NewClient(gws.BuiltinEventHandler{}, &gws.ClientOption{Addr: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err != nil {
		t.Fatalf("dial test session: %v", err)
	}
	t.Cleanup(func() { _ = conn.NetConn().Close() })
	go conn.ReadLoop()

	select {
	case s := <-sessions:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("timed out capturing a live test session")
		return nil
	}
}

// putMain adds s to the main queue directly. Tests use this instead of
// handleAddToQueue because a zero-value Session has no server attached and
// cannot emit queue-joined notifications.
func putMain(m *Matchmaker, s *adler.Session, now time.Time) {
	element := m.queue.PushBack(&queueItem{session: s, enqueuedAt: now})
	m.inQueueMap[s] = element
	m.setState(s, QueueStateQueued)
}

func putWaiting(m *Matchmaker, s *adler.Session, now time.Time) {
	element := m.waitQueue.PushBack(&queueItem{session: s, enqueuedAt: now})
	m.inWaitQueueMap[s] = element
	m.setState(s, QueueStateWaiting)
}

func TestRemoveFromQueueRejectsFullCommandBuffer(t *testing.T) {
	m := &Matchmaker{commands: make(chan matchmakingCommand, 1)}
	s := &adler.Session{}
	m.commands <- matchmakingCommand{kind: matchmakingCommandAdd, session: s}
	result := make(chan error, 1)
	go func() { result <- m.RemoveFromQueue(s) }()

	select {
	case err := <-result:
		if !errors.Is(err, ErrMatchmakerBusy) {
			t.Fatalf("full command buffer: got=%v want=%v", err, ErrMatchmakerBusy)
		}
	case <-time.After(time.Second):
		<-m.commands
		<-result
		t.Fatal("RemoveFromQueue blocked on a full command buffer")
	}
	if cmd := <-m.commands; cmd.kind != matchmakingCommandAdd {
		t.Fatal("rejected removal replaced the pending add command")
	}
	if err := m.RemoveFromQueue(s); err != nil {
		t.Fatalf("enqueue removal after freeing buffer: %v", err)
	}
	if cmd := <-m.commands; cmd.kind != matchmakingCommandRemove || cmd.session != s {
		t.Fatalf("unexpected removal command: %#v", cmd)
	}
}

func TestRemoveFromQueueRejectsNilSession(t *testing.T) {
	m := &Matchmaker{commands: make(chan matchmakingCommand, 1)}
	if err := m.RemoveFromQueue(nil); !errors.Is(err, ErrSessionNil) {
		t.Fatalf("nil session: got=%v want=%v", err, ErrSessionNil)
	}
	if len(m.commands) != 0 {
		t.Fatal("nil session was enqueued")
	}
}

// TestDisconnectBusyRetryWithRealConnection drives a real WebSocket disconnect
// through the HTTP upgrade path while the command buffer is full, verifying the
// busy cleanup is retried and the player eventually leaves every queue.
func TestDisconnectBusyRetryWithRealConnection(t *testing.T) {
	a := adler.New(adler.WithMessageBufferSize(8))
	m := newTestMatchmaker(1)
	m.maxQueue = 10
	m.adler = a

	sessions := make(chan *adler.Session, 1)
	disconnected := make(chan struct{}, 1)
	a.HandleConnect(func(s *adler.Session) { sessions <- s })
	a.HandleDisconnect(func(*adler.Session) { disconnected <- struct{}{} })
	a.OnDisconnect(m.handleDisconnect)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	defer srv.Close()

	conn, _, err := gws.NewClient(gws.BuiltinEventHandler{}, &gws.ClientOption{Addr: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	go conn.ReadLoop()

	s := waitLiveSession(t, sessions, "missing live session")
	now := time.Now()
	putMain(m, s, now)

	// Fill the single-slot command channel so the disconnect hook cannot
	// schedule cleanup and must fall back to the retry path.
	m.commands <- matchmakingCommand{kind: matchmakingCommandAdd, session: &adler.Session{}}

	if err := conn.NetConn().Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	waitLiveSignal(t, disconnected, "disconnect callback did not fire")

	if got := pendingCleanupLen(m); got != 1 {
		t.Fatalf("busy disconnect was not queued for retry: pending=%d", got)
	}
	if got := m.State(s); got != QueueStateQueued {
		t.Fatalf("busy disconnect must not fake cleanup: state=%q", got)
	}
	if _, exists := m.inQueueMap[s]; !exists {
		t.Fatal("busy disconnect dropped the queue entry without a completed retry")
	}

	<-m.commands
	m.processPendingCleanups()

	if got := m.State(s); got != QueueStateLeft {
		t.Fatalf("retry did not clean the disconnected player: state=%q", got)
	}
	if _, exists := m.inQueueMap[s]; exists {
		t.Fatal("retry left a stale main-queue entry")
	}
	if got := pendingCleanupLen(m); got != 0 {
		t.Fatalf("retry did not clear the pending set: pending=%d", got)
	}
}

func waitLiveSession(t *testing.T, ch <-chan *adler.Session, msg string) *adler.Session {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal(msg)
		return nil
	}
}

func waitLiveSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal(msg)
	}
}

// pendingCleanupLen reads the retry set under its mutex; a real disconnect
// callback may write it from an HTTP goroutine.
func pendingCleanupLen(m *Matchmaker) int {
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	return len(m.pendingCleanup)
}

func TestAddToQueueRejectsFullCommandBuffer(t *testing.T) {
	m := &Matchmaker{commands: make(chan matchmakingCommand, 1)}
	s := &adler.Session{}
	if err := m.AddToQueue(s); err != nil {
		t.Fatalf("add on free buffer: %v", err)
	}
	if err := m.AddToQueue(s); !errors.Is(err, ErrMatchmakerBusy) {
		t.Fatalf("add on full buffer: got=%v want=%v", err, ErrMatchmakerBusy)
	}
	<-m.commands
	if err := m.AddToQueue(s); err != nil {
		t.Fatalf("add after draining buffer: %v", err)
	}
	if cmd := <-m.commands; cmd.kind != matchmakingCommandAdd || cmd.session != s {
		t.Fatalf("unexpected add command: %#v", cmd)
	}
}

func TestAddToQueueRejectsNilSession(t *testing.T) {
	m := &Matchmaker{commands: make(chan matchmakingCommand, 1)}
	if err := m.AddToQueue(nil); !errors.Is(err, ErrSessionNil) {
		t.Fatalf("nil session: got=%v want=%v", err, ErrSessionNil)
	}
	if len(m.commands) != 0 {
		t.Fatal("nil session was enqueued")
	}
}

// TestDisconnectCleanupRetriesWhenCommandBufferFull verifies the disconnect
// hook does not pretend to clean up when the command channel is full: the
// removal is recorded as pending and later retried by the worker.
func TestDisconnectCleanupRetriesWhenCommandBufferFull(t *testing.T) {
	m := newTestMatchmaker(1) // room for one command only
	s := &adler.Session{}

	now := time.Now()
	putMain(m, s, now)
	if got := m.State(s); got != QueueStateQueued {
		t.Fatalf("setup state: got=%q want=%q", got, QueueStateQueued)
	}

	// Occupy the command channel so the disconnect hook cannot schedule.
	m.commands <- matchmakingCommand{kind: matchmakingCommandAdd, session: &adler.Session{}}

	m.handleDisconnect(s)

	if got := pendingCleanupLen(m); got != 1 {
		t.Fatalf("busy cleanup was not recorded for retry: pending=%d", got)
	}
	if got := m.State(s); got != QueueStateQueued {
		t.Fatalf("busy cleanup must not fake success: state=%q", got)
	}
	if _, exists := m.inQueueMap[s]; !exists {
		t.Fatal("busy cleanup dropped the player from the queue without retrying")
	}

	// Drain the occupying command, then let the retry path run.
	<-m.commands
	m.processPendingCleanups()

	if got := m.State(s); got != QueueStateLeft {
		t.Fatalf("retry did not clean the player: state=%q", got)
	}
	if _, exists := m.inQueueMap[s]; exists {
		t.Fatal("retried cleanup left a stale queue entry")
	}
	if got := pendingCleanupLen(m); got != 0 {
		t.Fatalf("pending cleanup was not cleared after retry: pending=%d", got)
	}
}

// TestCleanupCommandPurgesMainQueue verifies a cleanup command removes a main-queue session and its index entry.
func TestCleanupCommandPurgesMainQueue(t *testing.T) {
	m := newTestMatchmaker(4)
	s := &adler.Session{}

	now := time.Now()
	putMain(m, s, now)

	m.handleCleanupCommand(s, now)
	if _, exists := m.inQueueMap[s]; exists {
		t.Fatal("cleanup left the main-queue index entry")
	}
	if got := m.State(s); got != QueueStateLeft {
		t.Fatalf("cleaned main session state: got=%q", got)
	}
	if m.queue.Len() != 0 {
		t.Fatalf("cleanup left a main-queue element: got=%d", m.queue.Len())
	}

	// Repeated cleanup commands are no-ops.
	m.handleCleanupCommand(s, now)
	if got := m.State(s); got != QueueStateLeft {
		t.Fatalf("repeated cleanup changed state: %q", got)
	}
	if m.queue.Len() != 0 {
		t.Fatalf("repeated cleanup restored queue entries: main=%d", m.queue.Len())
	}
}

// TestCleanupCommandPurgesWaitingQueue verifies a cleanup command removes a
// waiting session and its index entry. The main queue is kept occupied so
// cleanup does not trigger a promotion event.
func TestCleanupCommandPurgesWaitingQueue(t *testing.T) {
	m := newTestMatchmaker(4)
	m.maxQueue = 1
	s := &adler.Session{}

	now := time.Now()
	putMain(m, &adler.Session{}, now)
	putWaiting(m, s, now)

	m.handleCleanupCommand(s, now)
	if _, exists := m.inWaitQueueMap[s]; exists {
		t.Fatal("cleanup left the waiting-queue index entry")
	}
	if got := m.State(s); got != QueueStateLeft {
		t.Fatalf("cleaned waiting session state: got=%q", got)
	}
	if m.waitQueue.Len() != 0 {
		t.Fatalf("cleanup left a waiting-queue element: got=%d", m.waitQueue.Len())
	}

	// Repeated cleanup commands are no-ops.
	m.handleCleanupCommand(s, now)
	if got := m.State(s); got != QueueStateLeft {
		t.Fatalf("repeated cleanup changed state: %q", got)
	}
	if m.waitQueue.Len() != 0 {
		t.Fatalf("repeated cleanup restored queue entries: waiting=%d", m.waitQueue.Len())
	}
}

// TestRepeatedCleanupDoesNotPromoteFromMainQueueTwice verifies that cleaning a
// player who was already purged does not free extra capacity or promote an
// additional waiter.
func TestRepeatedCleanupDoesNotPromoteFromMainQueueTwice(t *testing.T) {
	m := newTestMatchmaker(4)
	m.maxQueue = 1
	main := newLiveSession(t)
	waiter := newLiveSession(t)

	now := time.Now()
	putMain(m, main, now)
	putWaiting(m, waiter, now)

	m.handleCleanupCommand(main, now)
	if _, exists := m.inQueueMap[waiter]; !exists {
		t.Fatal("waiter was not promoted after the only main slot opened")
	}
	if _, exists := m.inWaitQueueMap[waiter]; exists {
		t.Fatal("promoted waiter remained in the waiting queue")
	}

	// A second cleanup for the same player must not emit another promotion or
	// duplicate the waiter in the main queue.
	m.handleCleanupCommand(main, now)
	if m.queue.Len() != 1 {
		t.Fatalf("repeated cleanup duplicated main-queue entries: got=%d want=1", m.queue.Len())
	}
	if m.waitQueue.Len() != 0 {
		t.Fatalf("repeated cleanup re-added the promoted waiter: got=%d", m.waitQueue.Len())
	}
}
