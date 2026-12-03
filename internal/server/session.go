package server

import (
	"net"
	"sync"
	"time"
)

// sessionState models the lease lifecycle of a registered subdomain.
type sessionState int

const (
	// stateActive means the control connection is alive and the session accepts
	// new data connections and public visitor traffic.
	stateActive sessionState = iota
	// stateRetained means the control connection is gone but the subdomain is
	// inside its retention (grace) window. The session no longer accepts traffic
	// and waits for either a takeover or lease expiry.
	stateRetained
	// stateReleased means the lease has ended: the session has been superseded by
	// a takeover, expired after the retention window, or torn down on shutdown.
	stateReleased
)

// defaultSessionRetention is the retention window applied when the server is
// not configured with an explicit one. It keeps the same order of magnitude as
// the existing control-plane timeouts (tens of seconds), so a brief network
// blip is absorbed while a dead tunnel is still reclaimed promptly.
const defaultSessionRetention = 30 * time.Second

// ClientConnection represents one leased subdomain session.
//
// A session starts in stateActive while its control connection is alive. When
// that control connection drops it transitions to stateRetained for a bounded
// retention window: queued data connections stay owned by this session (they
// are never handed to another session), no new visitor traffic is accepted and
// no new data connections are parked. A re-registration of the same subdomain
// takes over the lease, closing every queued socket, otherwise the session is
// fully released once the window elapses.
type ClientConnection struct {
	conn          net.Conn
	subdomain     string
	dataConns     chan net.Conn
	sessionSecret string

	mu    sync.Mutex
	state sessionState

	// retained is closed when the session leaves stateActive. Visitor requests
	// waiting for a free data connection select on it to fail fast instead of
	// blocking until their 5s timeout.
	retained chan struct{}
	// done is closed once the session reaches stateReleased.
	done chan struct{}
}

// newSession builds an active session for a freshly registered subdomain.
func newSession(conn net.Conn, subdomain, sessionSecret string, bufferSize int) *ClientConnection {
	return &ClientConnection{
		conn:          conn,
		subdomain:     subdomain,
		dataConns:     make(chan net.Conn, bufferSize),
		sessionSecret: sessionSecret,
		state:         stateActive,
		retained:      make(chan struct{}),
		done:          make(chan struct{}),
	}
}

// State returns the current lease state of the session.
func (c *ClientConnection) State() sessionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// isActive reports whether the session still owns a live control connection.
func (c *ClientConnection) isActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state == stateActive
}

// markRetained moves an active session into the retention window. It is a
// no-op if the session has already moved past stateActive.
func (c *ClientConnection) markRetained() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != stateActive {
		return false
	}
	c.state = stateRetained
	close(c.retained)
	return true
}

// release marks the session as released and closes its termination signal.
// It is safe to call more than once.
func (c *ClientConnection) release() {
	c.mu.Lock()
	if c.state == stateReleased {
		c.mu.Unlock()
		return
	}
	if c.state == stateActive {
		close(c.retained)
	}
	c.state = stateReleased
	done := c.done
	c.mu.Unlock()
	close(done)
}

// Retained returns a channel closed when the session leaves the active state.
func (c *ClientConnection) Retained() <-chan struct{} {
	return c.retained
}

// Done returns a channel closed once the session is fully released.
func (c *ClientConnection) Done() <-chan struct{} {
	return c.done
}

// closeQueuedDataConns closes every data connection still parked in this
// session's buffer. Closed sockets unblock any blocked reads (EOF) so no
// stale connection can be reused by a later session.
func (c *ClientConnection) closeQueuedDataConns() {
	for {
		select {
		case dc := <-c.dataConns:
			_ = dc.Close()
		default:
			return
		}
	}
}

// terminate ends the session unconditionally: it releases the lease, closes
// queued data connections and the control connection if one is still attached.
func (c *ClientConnection) terminate() {
	c.release()
	c.closeQueuedDataConns()
	if c.conn != nil {
		_ = c.conn.Close()
	}
}

// parkDataConnection stores a freshly arrived data socket in the session's
// buffer. It returns false (and leaves the caller responsible for closing the
// socket) when the session is no longer active or the buffer is full.
func (c *ClientConnection) parkDataConnection(conn net.Conn) bool {
	c.mu.Lock()
	if c.state != stateActive {
		c.mu.Unlock()
		return false
	}
	c.mu.Unlock()

	select {
	case c.dataConns <- conn:
		return true
	default:
		return false // Buffer full, drop excess sockets
	}
}

// nextDataConnection hands out a queued data connection to a visitor request.
// It blocks until one becomes available, the session leaves the active state
// (retention/takeover/expiry/shutdown) or the caller's stop channel fires.
func (c *ClientConnection) nextDataConnection(stopWaiting <-chan struct{}) (net.Conn, bool) {
	select {
	case dc := <-c.dataConns:
		return dc, true
	case <-c.retained:
		return nil, false
	case <-stopWaiting:
		return nil, false
	}
}

// sessionRegistry is the authoritative index of subdomain leases. Every
// mutation is serialized through its mutex, which makes active/retained
// transitions, takeovers and expiry race-free without relying on sync.Map
// compare-and-swap semantics.
type sessionRegistry struct {
	mu       sync.Mutex
	sessions map[string]*ClientConnection
}

func newSessionRegistry() *sessionRegistry {
	return &sessionRegistry{sessions: make(map[string]*ClientConnection)}
}

// Load returns the session currently holding the subdomain lease, if any.
func (r *sessionRegistry) Load(subdomain string) (*ClientConnection, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.sessions[subdomain]
	return c, ok
}

// register stores a brand-new active session. It fails while another session
// (active or retained) still holds the subdomain; callers must take over an
// existing lease explicitly instead of silently overwriting it.
func (r *sessionRegistry) register(subdomain string, session *ClientConnection) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.sessions[subdomain]; exists {
		return errSubdomainInUse(subdomain)
	}
	r.sessions[subdomain] = session
	return nil
}

// takeoverRetained atomically claims a subdomain only while its current lease
// holder is in retention. An active holder, or a retained holder that a
// concurrent takeover has already replaced, makes the claim fail so two
// registrations can never believe they own the same subdomain. When the key
// does not exist the new session is stored directly. The returned previous
// session is non-nil when a retained lease was replaced.
func (r *sessionRegistry) takeoverRetained(subdomain string, session *ClientConnection) (*ClientConnection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	current, ok := r.sessions[subdomain]
	if !ok {
		r.sessions[subdomain] = session
		return nil, nil
	}
	if current.isActive() {
		return nil, errSubdomainInUse(subdomain)
	}

	previous := r.sessions[subdomain]
	r.sessions[subdomain] = session
	return previous, nil
}

// delete removes a session from the index only if it is the current holder,
// preventing an expired reaper from deleting a session that took over later.
func (r *sessionRegistry) delete(subdomain string, session *ClientConnection) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current, ok := r.sessions[subdomain]; ok && current == session {
		delete(r.sessions, subdomain)
	}
}

// terminateAll releases every tracked session and closes all attached sockets.
// Used during shutdown so no retained session or queued data connection, and no
// background reaper, outlives the server.
func (r *sessionRegistry) terminateAll() []*ClientConnection {
	r.mu.Lock()
	sessions := make([]*ClientConnection, 0, len(r.sessions))
	for subdomain, session := range r.sessions {
		sessions = append(sessions, session)
		delete(r.sessions, subdomain)
	}
	r.mu.Unlock()

	for _, session := range sessions {
		session.terminate()
	}
	return sessions
}
