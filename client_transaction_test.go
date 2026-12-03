// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package stun

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/stun/v5/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errTestConnectionClosed = errors.New("write on closed connection")
	errTestReadTimeout      = errors.New("read timeout")
	errTestRetransmitWrite  = errors.New("retransmit write failed")
	errTestInitialWrite     = errors.New("initial write failed")
)

// lifecycleAgent is a ClientAgent whose events are driven explicitly by the
// test, giving deterministic control over retransmission timing.
type lifecycleAgent struct {
	mux      sync.Mutex
	h        Handler
	started  map[[TransactionIDSize]byte]int
	stopErr  error
	startErr func(id [TransactionIDSize]byte) error
	stopHook func(id [TransactionIDSize]byte)
}

func newLifecycleAgent() *lifecycleAgent {
	return &lifecycleAgent{started: make(map[[TransactionIDSize]byte]int)}
}

func (a *lifecycleAgent) SetHandler(h Handler) error {
	a.mux.Lock()
	a.h = h
	a.mux.Unlock()

	return nil
}

func (a *lifecycleAgent) Close() error { return nil }

func (*lifecycleAgent) Collect(time.Time) error { return nil }

func (*lifecycleAgent) Process(*Message) error { return nil }

// startCount returns how many times Start was called for id.
func (a *lifecycleAgent) startCount(id [TransactionIDSize]byte) int {
	a.mux.Lock()
	defer a.mux.Unlock()

	return a.started[id]
}

func (a *lifecycleAgent) Start(id [TransactionIDSize]byte, _ time.Time) error {
	a.mux.Lock()
	a.started[id]++
	a.mux.Unlock()
	if a.startErr != nil {
		return a.startErr(id)
	}

	return nil
}

func (a *lifecycleAgent) Stop(id [TransactionIDSize]byte) error {
	if a.stopHook != nil {
		a.stopHook(id)
	}

	return a.stopErr
}

// emit synchronously invokes the client handler as if the agent produced an
// event for id. It mirrors how the real Agent calls the handler.
func (a *lifecycleAgent) emit(e Event) {
	a.mux.Lock()
	h := a.h
	a.mux.Unlock()
	if h != nil {
		h(e)
	}
}

// eventRecorder records every handler invocation for a single transaction and
// exposes helpers to assert on the terminal event.
type eventRecorder struct {
	events []Event
	wg     sync.WaitGroup
}

func (r *eventRecorder) handler() Handler {
	r.wg.Add(1)

	return func(e Event) {
		r.events = append(r.events, e)
		r.wg.Done()
	}
}

func (r *eventRecorder) wait(t *testing.T) {
	t.Helper()
	ch := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(ch)
	}()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for callback")
	}
}

// countingConnection records writes and supports failing them on demand.
type countingConnection struct {
	mux        sync.Mutex
	writes     int
	failWrite  error
	closed     bool
	writeHook  func(n int) error
	writeCount atomic.Int32
}

func (c *countingConnection) Write(b []byte) (int, error) {
	c.writeCount.Add(1)
	c.mux.Lock()
	defer c.mux.Unlock()
	if c.closed {
		return 0, errTestConnectionClosed
	}
	c.writes++
	if c.writeHook != nil {
		if err := c.writeHook(c.writes); err != nil {
			return 0, err
		}
	}
	if c.failWrite != nil {
		return 0, c.failWrite
	}

	return len(b), nil
}

func (*countingConnection) Read([]byte) (int, error) {
	// Block until closed is observed by the read loop. NewClient's read
	// goroutine calls Read; returning EOF repeatedly is acceptable.
	time.Sleep(time.Millisecond)

	return 0, errTestReadTimeout
}

func (c *countingConnection) Close() error {
	c.mux.Lock()
	c.closed = true
	c.mux.Unlock()

	return nil
}

func (c *countingConnection) totalWrites() int {
	c.mux.Lock()
	defer c.mux.Unlock()

	return c.writes
}

// TestTransactionDuplicateSubmitRejectedDuringRetransmit covers requirement 1:
// re-submitting the same ID before the transaction ends is rejected and does
// not disturb the registered transaction.
func TestTransactionDuplicateSubmitRejectedDuringRetransmit(t *testing.T) {
	agent := newLifecycleAgent()
	conn := new(countingConnection)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithRTO(10*time.Millisecond),
		WithTimeoutRate(time.Hour),
	)
	require.NoError(t, err)
	defer func() {
		_ = client.Close()
	}()

	msg := MustBuild(TransactionID)
	msg.Encode()

	var (
		rec      eventRecorder
		terminal atomic.Int32
	)
	handler := func(e Event) {
		terminal.Add(1)
		rec.events = append(rec.events, e)
	}
	require.NoError(t, client.Start(msg, handler))
	require.Equal(t, 1, agent.startCount(msg.TransactionID))

	// First timeout triggers a retransmission; the transaction stays registered.
	agent.emit(Event{TransactionID: msg.TransactionID, Error: ErrTransactionTimeOut})
	assert.Equal(t, 2, agent.startCount(msg.TransactionID), "should have retransmitted")

	// Same ID while still active must be rejected and must not replace the
	// registered handler.
	assert.ErrorIs(t, client.Start(MustBuild(NewTransactionIDSetter(msg.TransactionID)), func(Event) {
		t.Fatal("duplicate handler must not be registered")
	}), ErrTransactionExists)

	// A second retransmission proves the registered transaction is untouched.
	agent.emit(Event{TransactionID: msg.TransactionID, Error: ErrTransactionTimeOut})
	assert.Equal(t, 3, agent.startCount(msg.TransactionID))

	// Success terminates the transaction exactly once.
	agent.emit(Event{TransactionID: msg.TransactionID, Message: MustBuild(TransactionID, BindingSuccess)})
	assert.Equal(t, int32(1), terminal.Load(), "callback must fire exactly once")
	require.Len(t, rec.events, 1)
	assert.NoError(t, rec.events[0].Error)

	// After it has ended the same ID may be submitted again.
	require.NoError(t, client.Start(MustBuild(NewTransactionIDSetter(msg.TransactionID)), func(Event) {}))
}

// TestTransactionTerminalEventExactlyOnce covers requirement 2: exhausting
// retransmissions or receiving a success response fires the callback exactly
// once, removes the registration, and lets the same ID be reused.
func TestTransactionTerminalEventExactlyOnce(t *testing.T) {
	t.Run("RetransmissionsExhausted", func(t *testing.T) {
		agent := newLifecycleAgent()
		conn := new(countingConnection)
		client, err := NewClient(conn,
			WithAgent(agent),
			WithRTO(10*time.Millisecond),
			WithTimeoutRate(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		msg := MustBuild(TransactionID)
		msg.Encode()

		var (
			calls atomic.Int32
			first Event
			mux   sync.Mutex
		)
		require.NoError(t, client.Start(msg, func(e Event) {
			if calls.Add(1) == 1 {
				mux.Lock()
				first = e
				mux.Unlock()
			}
		}))

		// Drive one timeout past the default attempt budget. defaultMaxAttempts
		// retransmissions are allowed, so emit timeout defaultMaxAttempts times.
		for range defaultMaxAttempts {
			agent.emit(Event{TransactionID: msg.TransactionID, Error: ErrTransactionTimeOut})
		}
		// One more timeout must terminate the transaction, not retransmit.
		starts := agent.startCount(msg.TransactionID)
		agent.emit(Event{TransactionID: msg.TransactionID, Error: ErrTransactionTimeOut})
		assert.Equal(t, starts, agent.startCount(msg.TransactionID), "must not retransmit past the budget")

		assert.Equal(t, int32(1), calls.Load(), "callback must fire exactly once")
		mux.Lock()
		assert.ErrorIs(t, first.Error, ErrTransactionTimeOut, "terminal error must be the timeout")
		mux.Unlock()

		// A late duplicate event for the same ID must not fire a second callback.
		agent.emit(Event{TransactionID: msg.TransactionID, Message: MustBuild(TransactionID, BindingSuccess)})
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("SuccessResponse", func(t *testing.T) {
		agent := newLifecycleAgent()
		conn := new(countingConnection)
		client, err := NewClient(conn,
			WithAgent(agent),
			WithRTO(10*time.Millisecond),
			WithTimeoutRate(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		msg := MustBuild(TransactionID)
		msg.Encode()
		rec := new(eventRecorder)
		require.NoError(t, client.Start(msg, rec.handler()))

		agent.emit(Event{TransactionID: msg.TransactionID, Message: MustBuild(TransactionID, BindingSuccess)})
		rec.wait(t)
		require.Len(t, rec.events, 1)
		assert.NoError(t, rec.events[0].Error)

		// Late timeout contribution must be dropped, and same ID is reusable.
		agent.emit(Event{TransactionID: msg.TransactionID, Error: ErrTransactionTimeOut})
		assert.Len(t, rec.events, 1)
		require.NoError(t, client.Start(MustBuild(NewTransactionIDSetter(msg.TransactionID)), func(Event) {}))
	})
}

// TestTransactionCloseEndsAllExactlyOnce covers requirement 3: Close ends every
// in-progress transaction with a close error exactly once, stops writing, and
// keeps the repeat-Close semantics.
func TestTransactionCloseEndsAllExactlyOnce(t *testing.T) {
	agent := newLifecycleAgent()
	conn := new(countingConnection)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithRTO(10*time.Millisecond),
		WithTimeoutRate(time.Hour),
	)
	require.NoError(t, err)

	ids := make([][TransactionIDSize]byte, 8)
	for i := range ids {
		msg := MustBuild(TransactionID)
		msg.Encode()
		ids[i] = msg.TransactionID
	}

	var (
		mux   sync.Mutex
		calls = make(map[[TransactionIDSize]byte]int)
		errs  = make(map[[TransactionIDSize]byte]error)
		all   = new(sync.WaitGroup)
	)
	all.Add(len(ids))
	for _, id := range ids {
		h := func(e Event) {
			mux.Lock()
			calls[e.TransactionID]++
			errs[e.TransactionID] = e.Error
			mux.Unlock()
			all.Done()
		}
		require.NoError(t, client.Start(MustBuild(NewTransactionIDSetter(id)), h))
	}

	writesBeforeClose := conn.totalWrites()
	require.NoError(t, client.Close())

	done := make(chan struct{})
	go func() {
		all.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Close did not notify all transactions")
	}

	mux.Lock()
	defer mux.Unlock()
	for _, id := range ids {
		assert.Equal(t, 1, calls[id], "each transaction must be notified exactly once")
		assert.ErrorIs(t, errs[id], ErrClientClosed)
	}

	// No write may occur after Close returns, including from a late
	// retransmission triggered by a stray agent event.
	agent.emit(Event{TransactionID: ids[0], Error: ErrTransactionTimeOut})
	assert.Equal(t, writesBeforeClose, conn.totalWrites(), "no write allowed after Close")

	// Repeat Close keeps its existing error semantics.
	assert.ErrorIs(t, client.Close(), ErrClientClosed)
}

// TestTransactionRetransmitWriteFailure covers requirement 4: a failed
// retransmission write ends the transaction with a write error, cleans up the
// registration, and allows the same ID to be submitted again.
func TestTransactionRetransmitWriteFailure(t *testing.T) {
	agent := newLifecycleAgent()
	conn := new(countingConnection)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithRTO(10*time.Millisecond),
		WithTimeoutRate(time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	writeErr := errTestRetransmitWrite
	// First write (initial) succeeds, second (retransmission) fails.
	conn.writeHook = func(n int) error {
		if n >= 2 {
			return writeErr
		}

		return nil
	}

	msg := MustBuild(TransactionID)
	msg.Encode()
	rec := new(eventRecorder)
	require.NoError(t, client.Start(msg, rec.handler()))

	agent.emit(Event{TransactionID: msg.TransactionID, Error: ErrTransactionTimeOut})
	rec.wait(t)
	require.Len(t, rec.events, 1)
	assert.ErrorIs(t, rec.events[0].Error, writeErr, "terminal error must be the write error")

	// The registration must be gone, so the same ID can be submitted again.
	conn.mux.Lock()
	conn.writeHook = nil
	conn.mux.Unlock()
	require.NoError(t, client.Start(MustBuild(NewTransactionIDSetter(msg.TransactionID)), func(Event) {}))
}

// TestTransactionConcurrentDistinctAndClose covers requirement 5: concurrent
// distinct transactions do not cross-talk, and Close racing with
// retransmissions produces neither missing nor duplicate callbacks.
func TestTransactionConcurrentDistinctAndClose(t *testing.T) {
	const (
		concurrency = 64
		rounds      = 20
	)

	for range rounds {
		agent := newLifecycleAgent()
		conn := new(countingConnection)
		client, err := NewClient(conn,
			WithAgent(agent),
			WithRTO(10*time.Millisecond),
			WithTimeoutRate(time.Hour),
		)
		require.NoError(t, err)

		var (
			mux   sync.Mutex
			calls = make(map[[TransactionIDSize]byte]int)
			wg    sync.WaitGroup
		)
		wg.Add(concurrency)

		ids := make([][TransactionIDSize]byte, concurrency)
		for i := range ids {
			msg := MustBuild(TransactionID)
			msg.Encode()
			ids[i] = msg.TransactionID
			h := func(e Event) {
				mux.Lock()
				calls[e.TransactionID]++
				mux.Unlock()
				wg.Done()
			}
			require.NoError(t, client.Start(MustBuild(NewTransactionIDSetter(msg.TransactionID)), h))
		}

		// Race retransmissions against Close.
		var races sync.WaitGroup
		races.Add(concurrency)
		for _, id := range ids {
			go func() {
				defer races.Done()
				agent.emit(Event{TransactionID: id, Error: ErrTransactionTimeOut})
			}()
		}
		go func() {
			_ = client.Close()
		}()
		races.Wait()

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "missing callback: not all transactions were notified")
		}

		// Close may or may not have won before Close-checked writes; but once
		// Close returns no further writes are allowed.
		writesAtReturn := conn.totalWrites()
		agent.emit(Event{TransactionID: ids[0], Error: ErrTransactionTimeOut})
		assert.Equal(t, writesAtReturn, conn.totalWrites(), "no write after Close")

		mux.Lock()
		for _, id := range ids {
			assert.Equal(t, 1, calls[id], "exactly one callback per transaction")
		}
		mux.Unlock()

		require.NoError(t, conn.Close())
	}
}

// TestTransactionStartWriteFailureReusable covers the initial-write failure
// path: the registration is cleaned up so a later submission is not rejected
// with a stale ErrTransactionExists.
func TestTransactionStartWriteFailureReusable(t *testing.T) {
	agent := newLifecycleAgent()
	conn := new(countingConnection)
	client, err := NewClient(conn,
		WithAgent(agent),
		WithRTO(10*time.Millisecond),
		WithTimeoutRate(time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	writeErr := errTestInitialWrite
	failing := atomic.Bool{}
	failing.Store(true)
	conn.writeHook = func(int) error {
		if failing.Load() {
			return writeErr
		}

		return nil
	}

	msg := MustBuild(TransactionID)
	msg.Encode()
	assert.ErrorIs(t, client.Start(msg, func(Event) {}), writeErr)

	// The failed write must not leave a stale registration behind.
	failing.Store(false)
	require.NoError(t, client.Start(MustBuild(NewTransactionIDSetter(msg.TransactionID)), func(Event) {}))
}

// TestTransactionHotPathNoAlloc guards the zero-allocation hot path of Start
// with a handler, including the new pin/reference bookkeeping.
func TestTransactionHotPathNoAlloc(t *testing.T) {
	agent := newLifecycleAgent()
	conn := new(countingConnection)
	client, err := NewClient(conn, WithAgent(agent), WithTimeoutRate(time.Hour), WithNoRetransmit)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	request := MustBuild(TransactionID)
	request.Encode()
	// Each iteration starts a fresh transaction with a unique ID and ends it
	// before the next one, so the registry stays empty and no allocation is
	// attributable to reuse of a previous ID.
	success := MustBuild(TransactionID, BindingSuccess)
	noop := func(Event) {}
	next := func(i int) {
		request.TransactionID[i%TransactionIDSize] = byte(i + 1)
		request.Encode()
	}

	var i int
	testutil.ShouldNotAllocate(t, func() {
		next(i)
		i++
		if err := client.Start(request, noop); err != nil {
			t.Fatalf("start failed: %v", err)
		}
		agent.emit(Event{TransactionID: request.TransactionID, Message: success})
	})
}
