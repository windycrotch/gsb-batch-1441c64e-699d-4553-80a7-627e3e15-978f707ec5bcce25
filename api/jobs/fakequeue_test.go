package jobs_test

import (
	"errors"
	"sync"

	"github.com/alfg/openencoder/api/jobs"
)

// fakeQueue records enqueued messages and can be made to fail.
type fakeQueue struct {
	mu       sync.Mutex
	messages []jobs.Message
	fail     bool
	calls    int
	// onAttempt, when set, runs inside Enqueue before it decides to fail. It
	// lets a test inject a concurrent cancel/restart in the enqueue window.
	onAttempt func(jobs.Message)
}

func (q *fakeQueue) Enqueue(msg jobs.Message) error {
	q.mu.Lock()
	hook := q.onAttempt
	q.mu.Unlock()

	if hook != nil {
		hook(msg)
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls++
	if q.fail {
		return errors.New("queue unavailable")
	}
	q.messages = append(q.messages, msg)
	return nil
}

func (q *fakeQueue) last() (jobs.Message, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.messages) == 0 {
		return jobs.Message{}, false
	}
	return q.messages[len(q.messages)-1], true
}

func (q *fakeQueue) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.messages)
}

var _ jobs.Queue = (*fakeQueue)(nil)
