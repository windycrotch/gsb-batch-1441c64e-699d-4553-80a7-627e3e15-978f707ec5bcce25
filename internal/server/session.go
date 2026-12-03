package server

import (
	"crypto/tls"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"raven/internal/models"
)

// Session represents one IMAP connection together with its lifecycle state.
//
// A session owns the connection from the greeting until the final close. It
// serializes every write to the connection so that untagged pushes (for
// example the EXISTS/RECENT responses IDLE sends) can never interleave with
// the tagged response of a command that is being handled at the same time, and
// can never split a response line in half.
//
// It also tracks whether a command is currently executing. That distinction
// lets shutdown interrupt sessions that are merely waiting for the next
// command, while leaving APPEND or FETCH that are already in flight alone for
// the duration of the grace window.
type Session struct {
	writeMu sync.Mutex

	mu   sync.Mutex
	conn net.Conn
	addr string

	closing   atomic.Bool
	executing atomic.Bool
	byeSent   atomic.Bool
	forced    atomic.Bool

	closeCh   chan struct{}
	closeOnce sync.Once

	reasonMu sync.Mutex
	reason   string
}

func newSession(conn net.Conn) *Session {
	sess := &Session{
		conn:    conn,
		closeCh: make(chan struct{}),
		reason:  "client disconnected",
	}
	if conn != nil && conn.RemoteAddr() != nil {
		sess.addr = conn.RemoteAddr().String()
	}
	return sess
}

// Session returns the session that owns this connection, if any. Handlers use
// it through the SessionCarrier interface on the connection wrapper.
func (s *Session) Session() *Session { return s }

// IMAPSession satisfies models.SessionConn so handlers can reach the session
// through the models package without importing the server package.
func (s *Session) IMAPSession() models.Session { return s }

// ShuttingDown reports whether the session was asked to stop.
func (s *Session) ShuttingDown() bool { return s.closing.Load() }

// ByeSent reports whether an untagged BYE was already sent.
func (s *Session) ByeSent() bool { return s.byeSent.Load() }

// MarkByeSent records that an untagged BYE was sent.
func (s *Session) MarkByeSent() { s.byeSent.Store(true) }

// Write appends CRLF and writes one complete response under the session write
// lock. Every server-side write to the connection goes through here.
func (s *Session) Write(response string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	conn := s.currentConn()
	if conn == nil {
		return
	}
	_, _ = conn.Write([]byte(response + "\r\n"))
}

func (s *Session) currentConn() net.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn
}

func (s *Session) setConn(conn net.Conn) {
	s.mu.Lock()
	s.conn = conn
	if conn != nil && conn.RemoteAddr() != nil {
		s.addr = conn.RemoteAddr().String()
	}
	s.mu.Unlock()
}

// Address identifies the session in logs.
func (s *Session) Address() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.addr == "" {
		return "<unknown>"
	}
	return s.addr
}

// beginShutdown marks the session as closing and, unless a command is already
// executing, nudges the blocking read so the command loop can observe the
// shutdown and answer with BYE. In-flight commands are left undisturbed.
func (s *Session) beginShutdown() {
	s.closing.Store(true)
	s.closeOnce.Do(func() { close(s.closeCh) })

	if s.executing.Load() {
		return
	}
	if conn := s.currentConn(); conn != nil {
		_ = conn.SetReadDeadline(time.Now())
	}
}

func (s *Session) isClosing() bool { return s.closing.Load() }

func (s *Session) setExecuting(executing bool) { s.executing.Store(executing) }

func (s *Session) setReason(reason string) {
	if reason == "" {
		return
	}
	s.reasonMu.Lock()
	s.reason = reason
	s.reasonMu.Unlock()
}

func (s *Session) getReason() string {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	return s.reason
}

// forceClose closes the connection after the graceful window expired.
func (s *Session) forceClose() {
	s.forced.Store(true)
	if conn := s.currentConn(); conn != nil {
		_ = conn.Close()
	}
}

// finish closes the connection and logs whether the session ended normally or
// was forced closed at the end of the shutdown grace window.
func (s *Session) finish() {
	if conn := s.currentConn(); conn != nil {
		_ = conn.Close()
	}

	if s.forced.Load() {
		log.Printf("IMAP session %s force-closed after graceful shutdown window (%s)", s.Address(), s.getReason())
		return
	}
	log.Printf("IMAP session %s closed normally (%s)", s.Address(), s.getReason())
}

// sessionConn wraps a net.Conn so that handlers keep working with the plain
// net.Conn API while the server can recover the owning session and serialize
// its writes. It forwards TLS state so STARTTLS detection keeps working
// through the wrapper.
type sessionConn struct {
	net.Conn
	sess *Session
}

func (c *sessionConn) Session() *Session { return c.sess }

// IMAPSession satisfies models.SessionConn.
func (c *sessionConn) IMAPSession() models.Session { return c.sess }

// RebindSession attaches the same session to a new underlying connection
// (after STARTTLS upgraded it) and returns a wrapper carrying the session.
func (c *sessionConn) RebindSession(conn net.Conn) net.Conn {
	return attachSession(c.sess, conn)
}

// UnwrapSession returns the raw connection beneath the session wrapper. STARTTLS
// uses it so the TLS layer does not nest a second session wrapper.
func (c *sessionConn) UnwrapSession() net.Conn { return c.Conn }

// IsTLS reports whether the wrapped connection is encrypted.
func (c *sessionConn) IsTLS() bool {
	if _, ok := c.Conn.(*tls.Conn); ok {
		return true
	}
	type tlsAware interface{ IsTLS() bool }
	if ta, ok := c.Conn.(tlsAware); ok {
		return ta.IsTLS()
	}
	return false
}

// SessionCarrier is implemented by connections that belong to a session.
type sessionCarrier interface {
	Session() *Session
}

func sessionFromConn(conn net.Conn) *Session {
	if carrier, ok := conn.(sessionCarrier); ok {
		return carrier.Session()
	}
	return nil
}

// attachSession binds conn to the session and returns a wrapper carrying the
// session. It is used for the plain connection, the TLS connection produced by
// STARTTLS, and the implicit-TLS connection of port 993.
func attachSession(sess *Session, conn net.Conn) net.Conn {
	if sess == nil || conn == nil {
		return conn
	}
	sess.setConn(conn)
	if existing, ok := conn.(*sessionConn); ok && existing.sess == sess {
		return conn
	}
	return &sessionConn{Conn: conn, sess: sess}
}

// writeSessionResponse writes a response through the owning session when the
// connection carries one, falling back to a direct write for connections used
// in isolation by tests.
func writeSessionResponse(conn net.Conn, response string) {
	if carrier, ok := conn.(sessionCarrier); ok {
		if sess := carrier.Session(); sess != nil {
			sess.Write(response)
			return
		}
	}
	_, _ = conn.Write([]byte(response + "\r\n"))
}
