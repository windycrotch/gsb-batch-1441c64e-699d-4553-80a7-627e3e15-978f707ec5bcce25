/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright 2021 The LibreGraph Authors.
 */

package ldif

import (
	"context"
	"encoding/base64"
	"net"
	"sync"

	"github.com/go-ldap/ldap/v3"
	"github.com/longsleep/rndm"

	"github.com/libregraph/idm/pkg/ldapserver"
)

// pagingSession is the state of one LDAP simple paged search cursor. It is
// owned by the connection which started the search and can only be advanced by
// a single reader at a time.
type pagingSession struct {
	cookie string
	conn   net.Conn

	// entries is an immutable list of candidate entries taken from the
	// snapshot which was active when the search started. Paging never mixes
	// entries from a newer LDIF snapshot.
	entries []*ldifEntry

	// pos is the position in entries. It is only mutated while busy is held
	// by the reader which advances the session.
	pos int

	// busy and closed are guarded by pagingRegistry.mu.
	busy   bool
	closed bool
}

// pagingRegistry keeps track of all active paging sessions. It gives every
// cookie a single owner and guarantees that only one reader at a time can
// advance it.
type pagingRegistry struct {
	mu       sync.Mutex
	sessions map[string]*pagingSession
	byConn   map[net.Conn]map[string]struct{}

	watchOnce sync.Once
}

func newPagingRegistry() *pagingRegistry {
	return &pagingRegistry{
		sessions: make(map[string]*pagingSession),
		byConn:   make(map[net.Conn]map[string]struct{}),
	}
}

// newSession creates, registers and claims a new paging session. The returned
// session is busy and must be released by the caller.
func (r *pagingRegistry) newSession(conn net.Conn, entries []*ldifEntry) *pagingSession {
	r.mu.Lock()
	defer r.mu.Unlock()

	var cookie string
	for {
		cookie = base64.RawStdEncoding.EncodeToString(rndm.GenerateRandomBytes(8))
		if _, exists := r.sessions[cookie]; !exists {
			break
		}
	}

	s := &pagingSession{
		cookie:  cookie,
		conn:    conn,
		entries: entries,
		busy:    true,
	}
	r.sessions[cookie] = s
	if r.byConn[conn] == nil {
		r.byConn[conn] = make(map[string]struct{})
	}
	r.byConn[conn][cookie] = struct{}{}
	return s
}

// acquire claims the session for the given connection. It never blocks: if
// another reader is currently advancing the cursor, or the cookie belongs to
// another connection, a non-success result code is returned instead.
func (r *pagingRegistry) acquire(cookie string, conn net.Conn) (*pagingSession, ldapserver.LDAPResultCode) {
	r.mu.Lock()
	defer r.mu.Unlock()

	s, ok := r.sessions[cookie]
	if !ok || s.closed {
		return nil, ldap.LDAPResultUnwillingToPerform
	}
	if s.conn != conn || s.busy {
		return nil, ldap.LDAPResultBusy
	}
	s.busy = true
	return s, ldap.LDAPResultSuccess
}

// release hands the session back after a page has been served. If done is
// true the cursor is finished and its table entry is removed immediately.
func (r *pagingRegistry) release(s *pagingSession, done bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	current, ok := r.sessions[s.cookie]
	if !ok || current != s {
		// Session was already invalidated (abandon, connection close or
		// shutdown). Nothing to release.
		return
	}
	if done {
		r.removeLocked(s)
		return
	}
	s.busy = false
}

// abandon invalidates a paging session. A subsequent continuation with the
// same cookie will fail and the cursor can no longer be advanced.
func (r *pagingRegistry) abandon(cookie string, conn net.Conn) ldapserver.LDAPResultCode {
	r.mu.Lock()
	defer r.mu.Unlock()

	s, ok := r.sessions[cookie]
	if !ok || s.closed {
		return ldap.LDAPResultUnwillingToPerform
	}
	if s.conn != conn || s.busy {
		return ldap.LDAPResultBusy
	}
	r.removeLocked(s)
	return ldap.LDAPResultSuccess
}

func (r *pagingRegistry) removeLocked(s *pagingSession) {
	s.closed = true
	delete(r.sessions, s.cookie)
	if cookies, ok := r.byConn[s.conn]; ok {
		delete(cookies, s.cookie)
		if len(cookies) == 0 {
			delete(r.byConn, s.conn)
		}
	}
}

// closeConn invalidates all paging sessions owned by the given connection.
func (r *pagingRegistry) closeConn(conn net.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for cookie := range r.byConn[conn] {
		if s, ok := r.sessions[cookie]; ok {
			s.closed = true
			delete(r.sessions, cookie)
		}
	}
	delete(r.byConn, conn)
}

// closeAll invalidates all paging sessions, for example on server shutdown.
func (r *pagingRegistry) closeAll() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for cookie, s := range r.sessions {
		s.closed = true
		delete(r.sessions, cookie)
	}
	r.byConn = make(map[net.Conn]map[string]struct{})
}

// watch closes all sessions as soon as the server context is cancelled, so
// shutdown never waits for a paging pump timeout.
func (r *pagingRegistry) watch(ctx context.Context) {
	if ctx == nil {
		return
	}
	r.watchOnce.Do(func() {
		context.AfterFunc(ctx, r.closeAll)
	})
}

func pagingResponseControl(cookie []byte) ldap.Control {
	return &ldap.ControlPaging{
		PagingSize: 0,
		Cookie:     cookie,
	}
}
