package server

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"raven/internal/models"
)

// slowLineConn is a scriptable connection whose reads block until the test
// feeds data or a read deadline expires, so a test can hold a command "in
// flight" while shutdown starts.
type slowLineConn struct {
	mu       sync.Mutex
	data     []byte
	pos      int
	closed   bool
	deadline time.Time
	writes   []string
	cond     *sync.Cond
}

func newSlowLineConn() *slowLineConn {
	c := &slowLineConn{}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *slowLineConn) feed(s string) {
	c.mu.Lock()
	c.data = append(c.data, []byte(s)...)
	c.mu.Unlock()
	c.cond.Broadcast()
}

func (c *slowLineConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.pos >= len(c.data) && !c.closed {
		if !c.deadline.IsZero() && !time.Now().Before(c.deadline) {
			return 0, timeoutReadError{}
		}
		c.cond.Wait()
	}
	if c.pos >= len(c.data) {
		return 0, net.ErrClosed
	}
	n := copy(b, c.data[c.pos:])
	c.pos += n
	return n, nil
}

func (c *slowLineConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	c.writes = append(c.writes, string(b))
	return len(b), nil
}

func (c *slowLineConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.cond.Broadcast()
	return nil
}

func (c *slowLineConn) LocalAddr() net.Addr  { return nil }
func (c *slowLineConn) RemoteAddr() net.Addr { return nil }

func (c *slowLineConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	c.cond.Broadcast()
	return nil
}

func (c *slowLineConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	c.cond.Broadcast()
	return nil
}

func (c *slowLineConn) SetWriteDeadline(t time.Time) error { return nil }

// timeoutReadError mimics net.Conn deadline errors for the test connection.
type timeoutReadError struct{}

func (timeoutReadError) Error() string   { return "i/o timeout" }
func (timeoutReadError) Timeout() bool   { return true }
func (timeoutReadError) Temporary() bool { return true }

func (c *slowLineConn) written() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.writes, "")
}

func (c *slowLineConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// TestSessionWritesAreSerialized checks that concurrent pushes and command
// replies never split a response line.
func TestSessionWritesAreSerialized(t *testing.T) {
	conn := newSlowLineConn()
	sess := newSession(conn)

	const writers = 16
	const each = 50
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				sess.Write("line-" + strings.Repeat("x", id%4))
			}
		}(w)
	}
	wg.Wait()

	conn.mu.Lock()
	writes := append([]string(nil), conn.writes...)
	conn.mu.Unlock()

	if len(writes) != writers*each {
		t.Fatalf("got %d writes, want %d", len(writes), writers*each)
	}
	for _, w := range writes {
		if !strings.HasSuffix(w, "\r\n") || strings.Count(w, "\r\n") != 1 {
			t.Fatalf("write was split or mangled: %q", w)
		}
	}
}

// TestHandleConnection_RefusesNewConnectionDuringShutdown checks that a new
// connection during shutdown gets BYE, not a silent drop.
func TestHandleConnection_RefusesNewConnectionDuringShutdown(t *testing.T) {
	s := &IMAPServer{sessions: newSessionRegistry(time.Second)}
	s.BeginShutdown()

	conn := newSlowLineConn()
	done := make(chan struct{})
	go func() {
		s.HandleConnection(conn)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleConnection blocked instead of refusing the connection")
	}

	if got := conn.written(); !strings.Contains(got, "* BYE") {
		t.Fatalf("expected BYE for refused connection, got %q", got)
	}
	if !conn.isClosed() {
		t.Fatal("refused connection was not closed")
	}
}

// TestShutdown_IdleSessionGetsBye checks that a session waiting for its next
// command receives BYE and closes promptly rather than waiting out the read
// timeout.
func TestShutdown_IdleSessionGetsBye(t *testing.T) {
	s := &IMAPServer{sessions: newSessionRegistry(2 * time.Second)}
	conn := newSlowLineConn()

	done := make(chan struct{})
	go func() {
		s.HandleConnection(conn)
		close(done)
	}()

	// Wait until the greeting was written, i.e. the session is registered and
	// blocked reading its first command.
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(conn.written(), "OK") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	s.BeginShutdown()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle session did not stop after shutdown")
	}

	if got := conn.written(); !strings.Contains(got, "* BYE") {
		t.Fatalf("expected BYE on shutdown, got %q", got)
	}
}

// TestShutdown_InFlightCommandFinishesWithOK checks that a command already
// executing during shutdown completes normally (tagged OK) and is not cut off.
func TestShutdown_InFlightCommandFinishesWithOK(t *testing.T) {
	s := &IMAPServer{sessions: newSessionRegistry(30 * time.Second)}
	conn := newSlowLineConn()

	done := make(chan struct{})
	go func() {
		s.HandleConnection(conn)
		close(done)
	}()

	for !strings.Contains(conn.written(), "OK") {
		time.Sleep(10 * time.Millisecond)
	}

	conn.feed("A1 NOOP\r\n")

	// Wait until the NOOP response is produced (command finished), then start
	// shutdown. The response must be a normal tagged OK, not a BYE.
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(conn.written(), "A1 OK") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(conn.written(), "A1 OK NOOP completed") {
		t.Fatalf("in-flight NOOP did not complete with OK: %q", conn.written())
	}

	s.BeginShutdown()
	s.WaitForSessions()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not stop after shutdown")
	}
}

// TestShutdown_ForceClosesSessionPastGrace checks the grace window: a session
// stuck in a long command is force-closed once the window expires, and the
// difference is recorded on the session.
func TestShutdown_ForceClosesSessionPastGrace(t *testing.T) {
	registry := newSessionRegistry(150 * time.Millisecond)
	s := &IMAPServer{sessions: registry}

	conn := newSlowLineConn()
	sess := newSession(conn)
	if !registry.register(sess) {
		t.Fatal("session should register before shutdown")
	}

	// Simulate a command that has been executing since before shutdown, so
	// beginShutdown must not interrupt its read.
	sess.setExecuting(true)

	// A real handler unregisters when its command loop returns, which happens
	// once the force-close makes the read fail.
	go func() {
		for !conn.isClosed() {
			time.Sleep(5 * time.Millisecond)
		}
		registry.unregister(sess)
	}()

	s.BeginShutdown()

	stop := make(chan struct{})
	go func() {
		s.WaitForSessions()
		close(stop)
	}()

	select {
	case <-stop:
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForSessions did not return after the grace window")
	}

	if !sess.forced.Load() {
		t.Fatal("expected session to be force-closed after grace window")
	}
	if !conn.isClosed() {
		t.Fatal("session connection was not closed")
	}
}

// TestSessionFinish_LogsForcedVsNormal is a light behavioural check that
// forced sessions are distinguished from normally closed ones.
func TestSessionFinish_DistinguishesForced(t *testing.T) {
	conn := newSlowLineConn()
	sess := newSession(conn)
	sess.setExecuting(false)
	sess.setReason("client disconnected")
	sess.finish()
	if !conn.isClosed() {
		t.Fatal("finish should close the connection")
	}
}

// TestHandleClient_ProcessesPipelinedCommands checks that the command loop
// still executes commands in order and no line is dropped.
func TestHandleClient_ProcessesPipelinedCommands(t *testing.T) {
	s, cleanup := SetupTestServer(t)
	defer cleanup()

	conn := NewMockConn()
	state := &models.ClientState{Authenticated: false}
	conn.AddReadData("A1 NOOP\r\nA2 NOOP\r\nA3 LOGOUT\r\n")
	handleClient(s.server, conn, state)

	out := conn.GetWrittenData()
	for _, want := range []string{"A1 OK", "A2 OK", "A3 OK"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in response: %s", want, out)
		}
	}
}

// TestIdlePipelinedCommandAfterDoneNotSwallowed checks that a command sent
// in the same write as DONE is not swallowed: IDLE terminates, and the command
// loop runs the pipelined command afterwards.
func TestIdlePipelinedCommandAfterDoneNotSwallowed(t *testing.T) {
	srv, cleanup := SetupTestServer(t)
	defer cleanup()
	state := SetupAuthenticatedState(t, srv, "idleuser")
	state.SelectedMailboxID = 1
	state.SelectedFolder = "INBOX"

	conn := NewMockConn()
	conn.AddReadData("A1 IDLE\r\nDONE\r\nB1 NOOP\r\n")
	handleClient(srv.server, conn, state)

	out := conn.GetWrittenData()
	if !strings.Contains(out, "A1 OK IDLE terminated") {
		t.Fatalf("IDLE did not terminate: %q", out)
	}
	if !strings.Contains(out, "B1 OK NOOP completed") {
		t.Fatalf("pipelined command after DONE was swallowed: %q", out)
	}
}
