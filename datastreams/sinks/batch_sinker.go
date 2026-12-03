package sinks

import (
	"context"
	"sync"
	"time"

	"github.com/elastiflow/pipelines/datastreams"
)

// BatchSinker is a generic sink that collects items of type T into batches.
// When a batch reaches a configured size, it is flushed to a user-provided
// function for processing. It is designed to be used as a terminal stage in a pipeline.
//
// Flushes run asynchronously, but at most one flush is in flight at a time.
// If the flush function is slower than the rate at which items arrive, the
// sink stops reading from its input stream until the in-flight flush
// completes. That propagates backpressure to the upstream producer instead of
// accumulating an unbounded number of pending batches in memory.
//
// Flush errors are queued and published on the configured error channel by a
// dedicated goroutine, so a slow or unresponsive error consumer can never
// stall a flush, and several sinks sharing one error channel cannot block or
// lose each other's errors.
type BatchSinker[T any] struct {
	onFlush   func(context.Context, []T) error
	batch     []T
	batchSize int
	errs      chan error

	// mu serializes Sink calls and guards the batch buffer, making repeated
	// or concurrent Sink invocations (for example a second shutdown on an
	// already-closed pipe) safe and idempotent.
	mu sync.Mutex

	// flushWg tracks every asynchronous flush that has been started.
	flushWg sync.WaitGroup
	// flushMu is locked by the Sink goroutine before an flush is launched and
	// unlocked by the flush goroutine when the call returns. Holding it across
	// the flush bounds concurrency to one and creates backpressure.
	flushMu sync.Mutex

	// errMu guards pending, the queue of flush errors waiting to be published.
	errMu     sync.Mutex
	pending   []error
	errNotify chan struct{}
}

// NewBatchSinker creates and returns a new BatchSinker.
//
// **Parameters:**
//   - `onFlush`: The function to call when a batch is ready for processing.
//   - `batchSize`: The number of items to collect in a batch before flushing.
//     A non-positive size disables size-based flushing; the accumulated items
//     are then handed to `onFlush` once, when the stream ends or the context
//     is canceled.
//   - `errs`: The channel where any errors from the `onFlush` function will be sent.
//     Passing `nil` disables error reporting.
func NewBatchSinker[T any](onFlush func(context.Context, []T) error, batchSize int, errs chan error) *BatchSinker[T] {
	if batchSize < 0 {
		batchSize = 0
	}
	return &BatchSinker[T]{
		onFlush:   onFlush,
		batch:     make([]T, 0, batchSize),
		batchSize: batchSize,
		errs:      errs,
		errNotify: make(chan struct{}, 1),
	}
}

// Sink consumes items from a DataStream, adding them to an internal batch.
// Whenever the batch reaches its configured capacity it is handed to a
// separate goroutine that calls the flush function.
//
// If the input channel is closed, the context is canceled, or a previously
// canceled context is observed, any items accumulated in a partial batch are
// flushed exactly once. A partial batch is never submitted twice: each batch
// is detached from the sink before being flushed, and an empty batch is never
// submitted at all.
//
// Sink always returns nil. Failures from the flush function are reported on
// the configured error channel instead.
func (s *BatchSinker[T]) Sink(ctx context.Context, ds datastreams.DataStream[T]) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.forwardErrors(stop)
	}()
	// On return, stop the error forwarder and wait for it. It observes stop
	// even while blocked on a send, so this cannot hang the sink.
	defer func() {
		close(stop)
		<-done
	}()

	in := ds.Out()
	for {
		// Prioritize shutdown over a still-open input stream. Without this
		// pre-check a select with both the done channel and the input ready
		// could pick either at random, making "closed pipeline" runs
		// nondeterministic.
		if ctx.Err() != nil {
			s.finish(ctx)
			return nil
		}
		select {
		case <-ctx.Done():
			s.finish(ctx)
			return nil
		case val, ok := <-in:
			if !ok {
				s.finish(ctx)
				return nil
			}
			s.batch = append(s.batch, val)
			if s.batchSize > 0 && len(s.batch) >= s.batchSize {
				s.dispatch(ctx, s.takeBatch())
			}
		}
	}
}

// dispatch hands a full batch to an asynchronous flush. It blocks while a
// previous flush is still running, which is what bounds memory usage and
// propagates backpressure to the upstream producer.
func (s *BatchSinker[T]) dispatch(ctx context.Context, batch []T) {
	s.flushMu.Lock()
	s.flushWg.Add(1)
	go func() {
		defer s.flushWg.Done()
		defer s.flushMu.Unlock()
		s.flush(ctx, batch)
	}()
}

// finish waits for all asynchronous flushes to settle and then flushes any
// remaining partial batch synchronously, so the last full batch is always
// submitted before the trailing partial one. Nothing is flushed when the sink
// holds no pending items.
func (s *BatchSinker[T]) finish(ctx context.Context) {
	s.flushWg.Wait()
	if len(s.batch) == 0 {
		return
	}
	s.flush(ctx, s.takeBatch())
}

// flush executes the onFlush callback with the provided elements.
// If the callback returns an error, it is queued for delivery on the error
// channel. This function does nothing if the element slice is empty.
func (s *BatchSinker[T]) flush(ctx context.Context, elems []T) {
	if len(elems) == 0 {
		return
	}
	if err := s.onFlush(ctx, elems); err != nil {
		s.recordError(err)
	}
}

// recordError appends a flush error to the pending queue and wakes the
// forwarder. It never blocks, so error reporting cannot interfere with
// flushing, backpressure, or another sink sharing the same error channel.
func (s *BatchSinker[T]) recordError(err error) {
	if s.errs == nil || err == nil {
		return
	}
	s.errMu.Lock()
	s.pending = append(s.pending, err)
	s.errMu.Unlock()

	select {
	case s.errNotify <- struct{}{}:
	default:
	}
}

// popError removes and returns the oldest pending error, if any.
func (s *BatchSinker[T]) popError() (error, bool) {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if len(s.pending) == 0 {
		return nil, false
	}
	err := s.pending[0]
	s.pending[0] = nil
	s.pending = s.pending[1:]
	return err, true
}

// dropPending discards all queued errors.
func (s *BatchSinker[T]) dropPending() {
	s.errMu.Lock()
	s.pending = nil
	s.errMu.Unlock()
}

// errorDrainGrace bounds how long shutdown will wait for a queued error to be
// accepted by the error channel. It keeps Sink from hanging on a channel
// nobody reads while still giving a slow consumer a chance to receive errors
// submitted by the final flush.
const errorDrainGrace = 100 * time.Millisecond

// forwardErrors publishes queued flush errors until the sink is told to
// stop. While running, a delivery blocks until the error is accepted by the
// error channel, which preserves errors for a caller that is draining it.
// Delivery gives up only when shutdown is requested.
func (s *BatchSinker[T]) forwardErrors(stop <-chan struct{}) {
	for {
		select {
		case <-s.errNotify:
			if !s.flushPending(stop) {
				return
			}
		case <-stop:
			s.drainErrors()
			return
		}
	}
}

// flushPending delivers every currently queued error, in order. It reports
// whether the forwarder should keep running; when shutdown interrupts a
// delivery, the remaining queue is drained best-effort instead of discarded.
func (s *BatchSinker[T]) flushPending(stop <-chan struct{}) bool {
	for {
		err, ok := s.popError()
		if !ok {
			return true
		}
		if !s.deliverError(stop, err) {
			s.requeueError(err)
			s.drainErrors()
			return false
		}
	}
}

// deliverError attempts to publish a single error. It reports whether the
// forwarder should keep running. It never panics, even if the caller-owned
// error channel was closed concurrently.
func (s *BatchSinker[T]) deliverError(stop <-chan struct{}, err error) (keepGoing bool) {
	defer func() {
		if recover() != nil {
			keepGoing = false
		}
	}()
	if s.errs == nil {
		return false
	}

	select {
	case s.errs <- err:
		return true
	case <-stop:
		return false
	}
}

// requeueError puts an undelivered error back at the head of the queue.
func (s *BatchSinker[T]) requeueError(err error) {
	s.errMu.Lock()
	s.pending = append([]error{err}, s.pending...)
	s.errMu.Unlock()
}

// drainErrors makes best-effort delivery of the errors still queued at
// shutdown, spending at most errorDrainGrace in total, then discards what
// could not be delivered.
func (s *BatchSinker[T]) drainErrors() {
	deadline := time.Now().Add(errorDrainGrace)
	for {
		err, ok := s.popError()
		if !ok {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 || !s.deliverWithin(err, remaining) {
			s.dropPending()
			return
		}
	}
}

// deliverWithin publishes a single error, waiting at most grace for the
// channel to accept it. A send on a closed channel panics and is treated as a
// failed delivery.
func (s *BatchSinker[T]) deliverWithin(err error, grace time.Duration) (delivered bool) {
	defer func() {
		if recover() != nil {
			delivered = false
		}
	}()
	if s.errs == nil {
		return false
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case s.errs <- err:
		return true
	case <-timer.C:
		return false
	}
}

// Next returns the current batch and replaces it with a fresh empty slice.
// The returned slice owns its backing array, so it is safe to hand to an
// asynchronous flush while new items are collected into the replacement.
func (s *BatchSinker[T]) Next() []T {
	return s.takeBatch()
}

// takeBatch detaches the accumulated batch from the sink, guaranteeing that a
// slice handed to a flusher is never mutated by later appends.
func (s *BatchSinker[T]) takeBatch() []T {
	batch := s.batch
	size := s.batchSize
	if size <= 0 {
		// Size-based flushing is disabled; preserve whatever capacity the
		// batch buffer was configured with.
		size = cap(batch)
	}
	s.batch = make([]T, 0, size)
	return batch
}
