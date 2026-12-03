package models

import "net"

// Session is the connection-lifecycle view of one IMAP connection that
// handlers can use without depending on the server package. The concrete
// implementation lives in the server package.
type Session interface {
	// ShuttingDown reports whether the session was asked to stop.
	ShuttingDown() bool
	// ByeSent reports whether an untagged BYE was already sent.
	ByeSent() bool
	// MarkByeSent records that an untagged BYE was sent.
	MarkByeSent()
}

// SessionConn is implemented by connections that belong to a session.
type SessionConn interface {
	net.Conn
	IMAPSession() Session
}
