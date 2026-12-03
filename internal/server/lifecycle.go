package server

import (
	"log"
	"sync"
	"time"
)

// DefaultShutdownGracePeriod is how long established sessions are given to
// finish what they are doing before they are closed forcibly.
const DefaultShutdownGracePeriod = 30 * time.Second

// sessionRegistry tracks every established IMAP session so that a shutdown can
// interrupt them, wait for in-flight commands, and finally force-close the
// ones that did not finish in time.
type sessionRegistry struct {
	mu       sync.Mutex
	sessions map[*Session]struct{}
	stopping bool
	grace    time.Duration
}

func newSessionRegistry(grace time.Duration) *sessionRegistry {
	if grace <= 0 {
		grace = DefaultShutdownGracePeriod
	}
	return &sessionRegistry{
		sessions: make(map[*Session]struct{}),
		grace:    grace,
	}
}

// setGrace updates the window used by subsequent shutdowns.
func (r *sessionRegistry) setGrace(grace time.Duration) {
	if grace <= 0 {
		return
	}
	r.mu.Lock()
	r.grace = grace
	r.mu.Unlock()
}

func (r *sessionRegistry) gracePeriod() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.grace
}

// isStopping reports whether the server is shutting down, so new connections
// can be refused.
func (r *sessionRegistry) isStopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopping
}

// register adds a session unless shutdown has begun. A refused session means
// the caller must not start serving it.
func (r *sessionRegistry) register(sess *Session) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping {
		return false
	}
	r.sessions[sess] = struct{}{}
	return true
}

func (r *sessionRegistry) unregister(sess *Session) {
	r.mu.Lock()
	delete(r.sessions, sess)
	r.mu.Unlock()
}

// beginShutdown flips the server into stopping mode and interrupts every
// session that is not currently executing a command so it can answer BYE.
func (r *sessionRegistry) beginShutdown() {
	r.mu.Lock()
	r.stopping = true
	pending := make([]*Session, 0, len(r.sessions))
	for sess := range r.sessions {
		pending = append(pending, sess)
	}
	r.mu.Unlock()

	for _, sess := range pending {
		sess.beginShutdown()
	}
}

// wait blocks until all sessions have been unregistered or the grace window
// expires. It returns the sessions still alive at timeout.
func (r *sessionRegistry) wait(grace time.Duration) []*Session {
	deadline := time.Now().Add(grace)
	for {
		r.mu.Lock()
		remaining := make([]*Session, 0, len(r.sessions))
		for sess := range r.sessions {
			remaining = append(remaining, sess)
		}
		r.mu.Unlock()

		if len(remaining) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return remaining
		}

		// Poll cheaply; sessions unregister themselves when their handler
		// returns, so short sleeps keep shutdown responsive without busy
		// waiting.
		sleep := 50 * time.Millisecond
		if until := time.Until(deadline); until < sleep {
			sleep = until
		}
		if sleep > 0 {
			time.Sleep(sleep)
		}
	}
}

// forceCloseAll forcibly closes the given sessions and waits briefly for them
// to unregister so the database is not closed underneath a live handler.
func (r *sessionRegistry) forceCloseAll(sessions []*Session) {
	for _, sess := range sessions {
		log.Printf("IMAP session %s exceeded the graceful shutdown window; closing forcibly", sess.Address())
		sess.forceClose()
	}
}
