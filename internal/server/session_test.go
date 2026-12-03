package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kernelshard/expose/internal/server/protocol"
)

// waitUntil polls condition until it is true or the deadline elapses.
func waitUntil(t *testing.T, condition func() bool, timeout time.Duration, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !condition() {
		t.Fatal(message)
	}
}

// assertPipeClosed fails unless a read on the pipe end returns an error
// (the peer closed its side).
func assertPipeClosed(t *testing.T, c net.Conn, message string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1)
	if _, err := c.Read(buf); err == nil {
		t.Fatalf("%s: expected connection to be closed", message)
	}
}

// assertPipeIdle fails if any byte arrives or the pipe is closed within the
// probe window. It proves a queued data socket was never written to.
func assertPipeIdle(t *testing.T, c net.Conn, message string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	buf := make([]byte, 1)
	n, err := c.Read(buf)
	if n != 0 || err == nil {
		t.Fatalf("%s: expected no traffic on queued data socket, got n=%d err=%v", message, n, err)
	}
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("%s: expected a read timeout (idle socket), got: %v", message, err)
	}
	_ = c.SetReadDeadline(time.Time{})
}

// registerViaHandler drives a full control handshake on a fresh pipe pair and
// returns the client end plus the issued session secret.
func registerViaHandler(t *testing.T, srv *Server, subdomain string) (net.Conn, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	go srv.handleControlConnection(serverConn)

	req := protocol.TunnelRequest{Type: protocol.TypeControl, Subdomain: subdomain}
	if err := json.NewEncoder(clientConn).Encode(req); err != nil {
		t.Fatalf("failed to encode control request: %v", err)
	}

	var resp protocol.TunnelResponse
	if err := json.NewDecoder(clientConn).Decode(&resp); err != nil {
		t.Fatalf("failed to decode control response: %v", err)
	}
	if resp.Error != "" {
		t.Fatalf("unexpected registration error: %s", resp.Error)
	}
	return clientConn, resp.SessionSecret
}

// queueDataConnection drives a data handshake and returns the client end of a
// socket parked in the session's buffer.
func queueDataConnection(t *testing.T, srv *Server, subdomain, secret string) net.Conn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	go srv.handleControlConnection(serverConn)

	req := protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     subdomain,
		SessionSecret: secret,
	}
	if err := json.NewEncoder(clientConn).Encode(req); err != nil {
		t.Fatalf("failed to encode data request: %v", err)
	}

	session, ok := srv.sessions.Load(subdomain)
	if !ok {
		t.Fatalf("session for %q not found", subdomain)
	}
	waitUntil(t, func() bool {
		return len(session.dataConns) == 1
	}, time.Second, "data connection was not parked in the session buffer")
	return clientConn
}

func TestSession_NewSessionStartsActive(t *testing.T) {
	session := newSession(nil, "alice", "secret", defaultDataConnBuffer)

	if session.State() != stateActive {
		t.Fatalf("expected stateActive, got %v", session.State())
	}
	if session.sessionSecret != "secret" || session.subdomain != "alice" {
		t.Fatal("session did not retain its registration parameters")
	}
	if cap(session.dataConns) != defaultDataConnBuffer {
		t.Fatalf("expected buffer capacity %d, got %d", defaultDataConnBuffer, cap(session.dataConns))
	}

	select {
	case <-session.Retained():
		t.Fatal("retained signal must not be closed on an active session")
	case <-session.Done():
		t.Fatal("done signal must not be closed on an active session")
	default:
	}
}

func TestSession_MarkRetainedTransitionsState(t *testing.T) {
	session := newSession(nil, "alice", "secret", defaultDataConnBuffer)

	if !session.markRetained() {
		t.Fatal("first markRetained should report a state change")
	}
	if session.State() != stateRetained {
		t.Fatalf("expected stateRetained, got %v", session.State())
	}
	if session.markRetained() {
		t.Fatal("second markRetained must be a no-op")
	}
	if session.State() != stateRetained {
		t.Fatal("idempotent markRetained must not change state again")
	}

	select {
	case <-session.Retained():
	default:
		t.Fatal("retained signal must be closed after entering retention")
	}
}

func TestSession_ReleaseIsIdempotent(t *testing.T) {
	session := newSession(nil, "alice", "secret", defaultDataConnBuffer)
	session.release()
	session.release() // must not panic on closing done twice

	if session.State() != stateReleased {
		t.Fatalf("expected stateReleased, got %v", session.State())
	}
	select {
	case <-session.Done():
	case <-time.After(time.Second):
		t.Fatal("done signal must be closed after release")
	}
	select {
	case <-session.Retained():
	default:
		t.Fatal("retained signal must be closed when an active session is released directly")
	}
}

func TestSession_ParkDataConnectionOnlyWhileActive(t *testing.T) {
	c1, s1 := net.Pipe()
	defer c1.Close()
	defer s1.Close()
	c2, s2 := net.Pipe()
	defer c2.Close()
	defer s2.Close()

	session := newSession(nil, "alice", "secret", 1)
	if !session.parkDataConnection(s1) {
		t.Fatal("active session must accept data connections")
	}
	if session.parkDataConnection(s2) {
		t.Fatal("full buffer must reject excess data connections")
	}

	session.markRetained()
	c3, s3 := net.Pipe()
	defer c3.Close()
	defer s3.Close()
	if session.parkDataConnection(s3) {
		t.Fatal("retained session must not accept new data connections")
	}
	assertPipeClosed(t, c3, "rejected data socket")
}

func TestSession_CloseQueuedDataConns(t *testing.T) {
	clientA, serverA := net.Pipe()
	defer clientA.Close()
	clientB, serverB := net.Pipe()
	defer clientB.Close()

	session := newSession(nil, "alice", "secret", defaultDataConnBuffer)
	if !session.parkDataConnection(serverA) || !session.parkDataConnection(serverB) {
		t.Fatal("failed to park queued data connections")
	}

	session.closeQueuedDataConns()
	if len(session.dataConns) != 0 {
		t.Fatalf("expected empty buffer after cleanup, got %d queued", len(session.dataConns))
	}
	assertPipeClosed(t, clientA, "queued socket A")
	assertPipeClosed(t, clientB, "queued socket B")
}

func TestSession_TerminateReleasesAndClosesSockets(t *testing.T) {
	controlClient, controlServer := net.Pipe()
	defer controlClient.Close()
	dataClient, dataServer := net.Pipe()
	defer dataClient.Close()

	session := newSession(controlServer, "alice", "secret", defaultDataConnBuffer)
	if !session.parkDataConnection(dataServer) {
		t.Fatal("failed to park data connection")
	}

	session.terminate()
	session.terminate() // idempotent, must not panic

	if session.State() != stateReleased {
		t.Fatalf("expected stateReleased, got %v", session.State())
	}
	assertPipeClosed(t, controlClient, "control socket")
	assertPipeClosed(t, dataClient, "queued data socket")
}

func TestSession_NextDataConnectionUnblocksOnRetention(t *testing.T) {
	session := newSession(nil, "alice", "secret", defaultDataConnBuffer)
	got := make(chan bool, 1)
	go func() {
		_, ok := session.nextDataConnection(make(chan struct{}))
		got <- ok
	}()

	session.markRetained()
	select {
	case ok := <-got:
		if ok {
			t.Fatal("nextDataConnection must fail once the session is retained")
		}
	case <-time.After(time.Second):
		t.Fatal("nextDataConnection did not unblock on retention")
	}
}

func TestRegistry_RegisterLoadAndCollision(t *testing.T) {
	registry := newSessionRegistry()
	session := newSession(nil, "alice", "s1", defaultDataConnBuffer)

	if err := registry.register("alice", session); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	loaded, ok := registry.Load("alice")
	if !ok || loaded != session {
		t.Fatal("Load did not return the registered session")
	}

	other := newSession(nil, "alice", "s2", defaultDataConnBuffer)
	if err := registry.register("alice", other); err == nil {
		t.Fatal("duplicate registration must fail while the lease is held")
	}
}

func TestRegistry_TakeoverSwapsAndReturnsPrevious(t *testing.T) {
	registry := newSessionRegistry()
	old := newSession(nil, "alice", "old-secret", defaultDataConnBuffer)
	if err := registry.register("alice", old); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	old.markRetained()

	fresh := newSession(nil, "alice", "new-secret", defaultDataConnBuffer)
	previous, err := registry.takeoverRetained("alice", fresh)
	if err != nil {
		t.Fatalf("takeover of retained lease failed: %v", err)
	}
	if previous != old {
		t.Fatal("takeover must return the previous lease holder")
	}
	loaded, ok := registry.Load("alice")
	if !ok || loaded != fresh || !loaded.isActive() {
		t.Fatal("registry must hold the new active session after takeover")
	}
}

func TestRegistry_TakeoverRetainedRejectsActiveAndConcurrentLosers(t *testing.T) {
	registry := newSessionRegistry()
	active := newSession(nil, "alice", "a", defaultDataConnBuffer)
	if err := registry.register("alice", active); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// An active lease cannot be taken over via the retained path.
	rival := newSession(nil, "alice", "b", defaultDataConnBuffer)
	if _, err := registry.takeoverRetained("alice", rival); err == nil {
		t.Fatal("takeoverRetained must reject an active lease holder")
	}
	if current, _ := registry.Load("alice"); current != active {
		t.Fatal("rejected takeover must leave the active session in place")
	}

	// Two clients race to take over the same retained lease.
	active.markRetained()
	const contenders = 32
	var winners, losers int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range contenders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			candidate := newSession(nil, "alice", "c", defaultDataConnBuffer)
			_, err := registry.takeoverRetained("alice", candidate)
			if err == nil {
				atomic.AddInt64(&winners, 1)
			} else {
				atomic.AddInt64(&losers, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if winners != 1 {
		t.Fatalf("expected exactly one winning takeover, got %d (losers=%d)", winners, losers)
	}
	if losers != contenders-1 {
		t.Fatalf("expected %d losing takeovers, got %d", contenders-1, losers)
	}
}

func TestRegistry_DeleteOnlyRemovesCurrentHolder(t *testing.T) {
	registry := newSessionRegistry()
	old := newSession(nil, "alice", "old", defaultDataConnBuffer)
	_ = registry.register("alice", old)
	fresh := newSession(nil, "alice", "new", defaultDataConnBuffer)
	old.markRetained()
	if _, err := registry.takeoverRetained("alice", fresh); err != nil {
		t.Fatalf("takeover failed: %v", err)
	}

	// An expired reaper from the old session must not delete the new lease.
	registry.delete("alice", old)
	if _, ok := registry.Load("alice"); !ok {
		t.Fatal("stale holder must not be able to delete the current session")
	}

	registry.delete("alice", fresh)
	if _, ok := registry.Load("alice"); ok {
		t.Fatal("current holder must be able to delete its own entry")
	}
}

func TestRegistry_TerminateAllReleasesEverySession(t *testing.T) {
	registry := newSessionRegistry()
	controlA, serverA := net.Pipe()
	defer controlA.Close()
	controlB, serverB := net.Pipe()
	defer controlB.Close()
	dataA, dataServerA := net.Pipe()
	defer dataA.Close()

	sessionA := newSession(serverA, "alice", "s1", defaultDataConnBuffer)
	sessionB := newSession(serverB, "bob", "s2", defaultDataConnBuffer)
	if !sessionA.parkDataConnection(dataServerA) {
		t.Fatal("failed to park data connection")
	}
	_ = registry.register("alice", sessionA)
	_ = registry.register("bob", sessionB)
	sessionA.markRetained()

	terminated := registry.terminateAll()
	if len(terminated) != 2 {
		t.Fatalf("expected 2 terminated sessions, got %d", len(terminated))
	}
	if _, ok := registry.Load("alice"); ok {
		t.Fatal("registry must be empty after terminateAll")
	}
	if _, ok := registry.Load("bob"); ok {
		t.Fatal("registry must be empty after terminateAll")
	}
	assertPipeClosed(t, controlA, "alice control socket")
	assertPipeClosed(t, controlB, "bob control socket")
	assertPipeClosed(t, dataA, "alice queued data socket")
}

func TestServer_DefaultRetentionPeriod(t *testing.T) {
	srv := NewServer("localhost", 7890, 8080)
	if srv.retentionPeriod != defaultSessionRetention {
		t.Fatalf("expected default retention %v, got %v", defaultSessionRetention, srv.retentionPeriod)
	}
	if defaultSessionRetention <= 0 {
		t.Fatal("default retention period must be positive")
	}

	srv.SetRetentionPeriod(0)
	if srv.retentionPeriod != defaultSessionRetention {
		t.Fatal("non-positive retention values must be ignored")
	}
	srv.SetRetentionPeriod(-time.Second)
	if srv.retentionPeriod != defaultSessionRetention {
		t.Fatal("negative retention values must be ignored")
	}
	srv.SetRetentionPeriod(123 * time.Millisecond)
	if srv.retentionPeriod != 123*time.Millisecond {
		t.Fatal("explicit retention period was not applied")
	}

	other := NewServer("localhost", 7890, 8080).WithRetentionPeriod(7 * time.Second)
	if other.retentionPeriod != 7*time.Second {
		t.Fatal("WithRetentionPeriod did not configure the retention window")
	}
}

// A2: after the control connection drops, the session enters retention and
// visitor requests fail with an explicit gateway error without ever touching
// the stale session's queued data socket.
func TestServer_Retention_RejectsVisitorTraffic(t *testing.T) {
	srv := NewServer("localhost", 7890, 8080)
	srv.SetRetentionPeriod(300 * time.Millisecond)

	controlClient, secret := registerViaHandler(t, srv, "example")
	queuedClient := queueDataConnection(t, srv, "example", secret)
	defer controlClient.Close()
	defer queuedClient.Close()

	// Control connection drops: the lease enters retention.
	_ = controlClient.Close()
	waitUntil(t, func() bool {
		s, ok := srv.sessions.Load("example")
		return ok && s.State() == stateRetained
	}, time.Second, "session did not enter retention after control disconnect")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "example.localhost"
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 during retention, got %d", rec.Code)
	}

	// The queued socket must not have received a single request byte.
	assertPipeIdle(t, queuedClient, "retention window")

	// With no takeover, the lease expires, queued sockets are closed and the
	// subdomain disappears from the registry (A8).
	waitUntil(t, func() bool {
		_, ok := srv.sessions.Load("example")
		return !ok
	}, 2*time.Second, "subdomain was not released after retention expiry")
	assertPipeClosed(t, queuedClient, "queued socket after expiry")

	// After expiry, visitors get the standard not-found gateway error instead
	// of hanging, and the subdomain can be registered again.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Host = "example.localhost"
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 after lease expiry, got %d", rec2.Code)
	}
}

// A3: a re-registration during the retention window is a takeover: all old
// queued data connections are closed, the new session starts with an empty
// buffer and only consumes sockets authenticated with its own secret.
func TestServer_Retention_TakeoverClosesQueuedAndStartsEmpty(t *testing.T) {
	srv := NewServer("localhost", 7890, 8080)
	srv.SetRetentionPeriod(5 * time.Second) // long enough that expiry cannot race the test

	controlClient, oldSecret := registerViaHandler(t, srv, "example")
	oldQueued := queueDataConnection(t, srv, "example", oldSecret)
	defer oldQueued.Close()

	oldSession, ok := srv.sessions.Load("example")
	if !ok {
		t.Fatal("original session missing")
	}

	_ = controlClient.Close()
	waitUntil(t, func() bool {
		return oldSession.State() == stateRetained
	}, time.Second, "old session did not enter retention")

	// Re-register the same subdomain inside the retention window.
	newControl, newSecret := registerViaHandler(t, srv, "example")
	defer newControl.Close()

	if newSecret == oldSecret {
		t.Fatal("takeover must issue a fresh session secret")
	}

	newSession, ok := srv.sessions.Load("example")
	if !ok {
		t.Fatal("new session missing after takeover")
	}
	if newSession == oldSession {
		t.Fatal("takeover must replace the session object")
	}
	if !newSession.isActive() {
		t.Fatal("new session must start active")
	}
	if len(newSession.dataConns) != 0 {
		t.Fatalf("new session must start with an empty buffer, got %d queued", len(newSession.dataConns))
	}

	// Every socket queued by the old session is closed.
	assertPipeClosed(t, oldQueued, "old queued socket after takeover")
	if oldSession.State() != stateReleased {
		t.Fatal("old session must be released after takeover")
	}

	// Sockets presenting the old secret must not be admitted to the new session.
	staleClient, staleServer := net.Pipe()
	defer staleClient.Close()
	go srv.handleControlConnection(staleServer)
	_ = json.NewEncoder(staleClient).Encode(protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     "example",
		SessionSecret: oldSecret,
	})
	assertPipeClosed(t, staleClient, "stale secret data socket")
	if len(newSession.dataConns) != 0 {
		t.Fatal("stale-secret socket must never enter the new session buffer")
	}

	// The new session only consumes its own freshly queued connections.
	newQueued := queueDataConnection(t, srv, "example", newSecret)
	defer newQueued.Close()
	if len(newSession.dataConns) != 1 {
		t.Fatalf("expected 1 queued connection in new session, got %d", len(newSession.dataConns))
	}
}

// A4/A8: once the retention window elapses with no takeover, the subdomain is
// fully released and another client can claim it with no inherited state.
func TestServer_Retention_ExpiryAllowsFreshRegistration(t *testing.T) {
	srv := NewServer("localhost", 7890, 8080)
	srv.SetRetentionPeriod(150 * time.Millisecond)

	controlClient, oldSecret := registerViaHandler(t, srv, "example")
	oldQueued := queueDataConnection(t, srv, "example", oldSecret)
	defer oldQueued.Close()

	_ = controlClient.Close()
	waitUntil(t, func() bool {
		_, ok := srv.sessions.Load("example")
		return !ok
	}, 2*time.Second, "subdomain was not released after the retention window")
	assertPipeClosed(t, oldQueued, "old queued socket after expiry")

	// Another client now claims the same name.
	newControl, newSecret := registerViaHandler(t, srv, "example")
	defer newControl.Close()

	newSession, ok := srv.sessions.Load("example")
	if !ok || !newSession.isActive() {
		t.Fatal("fresh registration after expiry must create an active session")
	}
	if newSecret == oldSecret {
		t.Fatal("fresh registration must issue a new secret")
	}
	if len(newSession.dataConns) != 0 {
		t.Fatalf("fresh session must inherit no queued connections, got %d", len(newSession.dataConns))
	}
}

// A6: the configured retention duration controls how long the lease is held
// after the control connection disappears.
func TestServer_Retention_RespectsConfiguredDuration(t *testing.T) {
	const retention = 200 * time.Millisecond
	srv := NewServer("localhost", 7890, 8080)
	srv.SetRetentionPeriod(retention)

	controlClient, _ := registerViaHandler(t, srv, "timed")
	defer controlClient.Close()
	_ = controlClient.Close()

	session, ok := srv.sessions.Load("timed")
	if !ok {
		t.Fatal("session missing after disconnect")
	}
	waitUntil(t, func() bool {
		return session.State() == stateRetained
	}, time.Second, "session did not enter retention")

	// Still held well before the configured window.
	time.Sleep(retention / 2)
	if _, ok := srv.sessions.Load("timed"); !ok {
		t.Fatal("lease must not be released before the retention window elapses")
	}

	// Released shortly after the window.
	waitUntil(t, func() bool {
		_, ok := srv.sessions.Load("timed")
		return !ok
	}, 2*time.Second, "lease was not released at the configured time")
}

// A5: shutting the server down terminates retained sessions, closes every
// queued data connection and lets all background reapers exit.
func TestServer_Stop_ClosesRetainedSessionsAndReapers(t *testing.T) {
	srv := NewServer("localhost", 0, 0)
	srv.SetRetentionPeriod(time.Hour) // reapers would block forever without shutdown

	ctx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() {
		startErr <- srv.Start(ctx)
	}()
	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("server did not become ready")
	}

	controlA, secretA := registerViaHandler(t, srv, "alice")
	controlB, secretB := registerViaHandler(t, srv, "bob")
	queuedA := queueDataConnection(t, srv, "alice", secretA)
	queuedB := queueDataConnection(t, srv, "bob", secretB)
	defer queuedA.Close()
	defer queuedB.Close()

	sessionA, _ := srv.sessions.Load("alice")
	sessionB, _ := srv.sessions.Load("bob")
	_ = controlA.Close()
	_ = controlB.Close()
	waitUntil(t, func() bool {
		return sessionA.State() == stateRetained && sessionB.State() == stateRetained
	}, time.Second, "sessions did not enter retention before shutdown")

	cancel()
	select {
	case err := <-startErr:
		if err != nil {
			t.Fatalf("server stopped with error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after context cancellation")
	}

	// Stop waits for reapers; a second Stop must be a safe no-op.
	if err := srv.Stop(); err != nil {
		t.Fatalf("second Stop returned an error: %v", err)
	}

	if _, ok := srv.sessions.Load("alice"); ok {
		t.Fatal("alice session survived shutdown")
	}
	if _, ok := srv.sessions.Load("bob"); ok {
		t.Fatal("bob session survived shutdown")
	}
	assertPipeClosed(t, queuedA, "alice queued socket after Stop")
	assertPipeClosed(t, queuedB, "bob queued socket after Stop")

	// All tracked reapers must have drained.
	done := make(chan struct{})
	go func() {
		srv.reapers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("background reaper goroutines leaked after Stop")
	}
}

// A5 (direct path): Stop also cleans up sessions created without a live
// listener, and terminating an active session closes its control socket.
func TestServer_Stop_TerminatesActiveSession(t *testing.T) {
	srv := NewServer("localhost", 7890, 8080)
	controlClient, controlServer := net.Pipe()
	defer controlClient.Close()

	sub, secret, err := srv.registerSubdomain(controlServer, "carol")
	if err != nil {
		t.Fatalf("registration failed: %v", err)
	}
	if secret == "" {
		t.Fatal("expected a non-empty session secret")
	}

	dataClient, dataServer := net.Pipe()
	defer dataClient.Close()
	session, ok := srv.sessions.Load(sub)
	if !ok {
		t.Fatal("session missing")
	}
	if !session.parkDataConnection(dataServer) {
		t.Fatal("failed to park data connection")
	}

	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop returned error: %v", err)
	}
	if _, ok := srv.sessions.Load(sub); ok {
		t.Fatal("session must be removed from the registry on Stop")
	}
	assertPipeClosed(t, controlClient, "control socket after Stop")
	assertPipeClosed(t, dataClient, "queued data socket after Stop")
}

// A1: the main registration and forwarding path keeps working while the
// control connection stays alive and no retention was triggered.
func TestServer_Retention_ActiveSessionForwardsTraffic(t *testing.T) {
	srv := NewServer("localhost", 0, 0)

	tunnelClientConn, tunnelServerConn := net.Pipe()
	defer tunnelClientConn.Close()

	sub, _, err := srv.registerSubdomain(tunnelClientConn, "dave")
	if err != nil {
		t.Fatalf("failed to register subdomain: %v", err)
	}
	session, ok := srv.sessions.Load(sub)
	if !ok || !session.isActive() {
		t.Fatal("registered session must be active")
	}
	if !session.parkDataConnection(tunnelServerConn) {
		t.Fatal("failed to park data connection")
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	go func() {
		buf := make([]byte, 1024)
		n, _ := tunnelClientConn.Read(buf)
		if n > 0 {
			resp := "HTTP/1.1 200 OK\r\nContent-Length: 12\r\n\r\nHello World!"
			_, _ = tunnelClientConn.Write([]byte(resp))
		}
	}()

	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Host = "dave.localhost"

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed on the active session: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "Hello World!" {
		t.Fatalf("expected %q, got %q", "Hello World!", string(body))
	}
}

// A2 (concurrent edge): a visitor already waiting for a data connection must
// be failed with a gateway error the moment the control connection drops,
// instead of blocking until its 5 second timeout.
func TestServer_Retention_WaitingVisitorFailsFast(t *testing.T) {
	srv := NewServer("localhost", 7890, 8080)
	srv.SetRetentionPeriod(5 * time.Second)

	controlClient, _ := registerViaHandler(t, srv, "erin")
	defer controlClient.Close()
	session, ok := srv.sessions.Load("erin")
	if !ok {
		t.Fatal("session missing")
	}

	result := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "erin.localhost"
		srv.ServeHTTP(rec, req)
		result <- rec.Code
	}()

	// Give the goroutine time to enter the blocking select.
	time.Sleep(50 * time.Millisecond)
	_ = controlClient.Close()
	waitUntil(t, func() bool {
		return session.State() == stateRetained
	}, time.Second, "session did not enter retention")

	select {
	case code := <-result:
		if code != http.StatusBadGateway {
			t.Fatalf("expected 502 for waiting visitor, got %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting visitor was not failed fast when retention started")
	}
}
