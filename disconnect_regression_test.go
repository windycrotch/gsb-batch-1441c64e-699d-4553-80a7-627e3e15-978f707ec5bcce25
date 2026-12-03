package adler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/catalinfl/adler"
	"github.com/lxzan/gws"
)

// TestOnDisconnectIsAdditive verifies that OnDisconnect listeners run in
// addition to, not instead of, the application's HandleDisconnect callback.
func TestOnDisconnectIsAdditive(t *testing.T) {
	a := adler.New(adler.WithDispatchAsync(true))

	handleCalls := make(chan struct{}, 4)
	listenerCalls := make(chan *adler.Session, 4)

	a.HandleDisconnect(func(*adler.Session) { handleCalls <- struct{}{} })
	a.OnDisconnect(func(s *adler.Session) { listenerCalls <- s })
	a.OnDisconnect(func(*adler.Session) { listenerCalls <- nil })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	defer srv.Close()

	conn, _, err := gws.NewClient(gws.BuiltinEventHandler{}, &gws.ClientOption{Addr: wsURL(srv.URL)})
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	go conn.ReadLoop()

	if err := conn.NetConn().Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}

	waitSignal(t, handleCalls, "HandleDisconnect callback did not run")

	select {
	case <-listenerCalls:
	case <-time.After(2 * time.Second):
		t.Fatal("OnDisconnect listener did not run alongside HandleDisconnect")
	}
	select {
	case <-listenerCalls:
	case <-time.After(2 * time.Second):
		t.Fatal("second OnDisconnect listener did not run")
	}
}

// TestSessionIsClosedTracksConnectionLifecycle verifies IsClosed reports false
// for a live connection and true once the client disconnects.
func TestSessionIsClosedTracksConnectionLifecycle(t *testing.T) {
	a := adler.New(adler.WithDispatchAsync(true))
	sessions := make(chan *adler.Session, 1)
	disconnected := make(chan struct{}, 1)

	a.HandleConnect(func(s *adler.Session) { sessions <- s })
	a.HandleDisconnect(func(*adler.Session) { disconnected <- struct{}{} })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	defer srv.Close()

	conn, _, err := gws.NewClient(gws.BuiltinEventHandler{}, &gws.ClientOption{Addr: wsURL(srv.URL)})
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	go conn.ReadLoop()

	s := waitSession(t, sessions, "missing session")
	if s.IsClosed() {
		t.Fatal("live session reported as closed")
	}

	if err := conn.NetConn().Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	waitSignal(t, disconnected, "disconnect callback did not run")
	if !s.IsClosed() {
		t.Fatal("disconnected session still reported as open")
	}

	var nilSession *adler.Session
	if !nilSession.IsClosed() {
		t.Fatal("nil session should report closed")
	}
}
