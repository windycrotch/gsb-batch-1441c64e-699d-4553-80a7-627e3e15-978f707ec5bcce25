package sinks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastiflow/pipelines/datastreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// mockFlusher is a thread-safe helper for testing onFlush calls.
type mockFlusher[T any] struct {
	mock.Mock
}

func (m *mockFlusher[T]) onFlush(ctx context.Context, batch []T) error {
	args := m.Called(batch)
	return args.Error(0)
}

// recordingFlusher records every batch handed to it and optionally returns an
// error. Batches are copied on receipt, so later mutations of a slice cannot
// hide a bug.
type recordingFlusher[T any] struct {
	mu      sync.Mutex
	batches [][]T
	errFn   func([]T) error
	// gate, when set, blocks each flush until it is closed or the context is
	// canceled.
	gate <-chan struct{}
	// started, when set, receives a token when a flush begins (non-blocking).
	started chan<- struct{}
}

func (r *recordingFlusher[T]) onFlush(ctx context.Context, batch []T) error {
	cp := append([]T(nil), batch...)
	r.mu.Lock()
	r.batches = append(r.batches, cp)
	r.mu.Unlock()

	if r.started != nil {
		select {
		case r.started <- struct{}{}:
		default:
		}
	}
	if r.gate != nil {
		select {
		case <-r.gate:
		case <-ctx.Done():
		}
	}
	if r.errFn != nil {
		return r.errFn(batch)
	}
	return nil
}

func (r *recordingFlusher[T]) snapshot() [][]T {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.batches) == 0 {
		return nil
	}
	cp := make([][]T, len(r.batches))
	for i, b := range r.batches {
		cp[i] = append([]T(nil), b...)
	}
	return cp
}

func (r *recordingFlusher[T]) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.batches)
}

// newClosedDataStream builds a DataStream backed by a buffered channel that
// already holds the given values and is closed, so the sink terminates through
// the "input channel closed" path deterministically.
func newClosedDataStream[T any](ctx context.Context, errs chan error, values ...T) datastreams.DataStream[T] {
	in := make(chan T, len(values))
	for _, v := range values {
		in <- v
	}
	close(in)
	return datastreams.New(ctx, in, errs)
}

// collectErrors waits for want errors, then verifies no extra errors arrive.
func collectErrors(t *testing.T, errs <-chan error, want int) []error {
	t.Helper()
	got := make([]error, 0, want)
	deadline := time.After(2 * time.Second)
	for len(got) < want {
		select {
		case err := <-errs:
			got = append(got, err)
		case <-deadline:
			t.Fatalf("timed out waiting for %d errors, received %d: %v", want, len(got), got)
		}
	}
	select {
	case err := <-errs:
		t.Fatalf("received unexpected extra error: %v", err)
	default:
	}
	return got
}

func TestNewSinker(t *testing.T) {
	mockFlushFunc := func(context.Context, []int) error { return nil }
	errs := make(chan error, 1)
	batchSize := 10

	sinker := NewBatchSinker(mockFlushFunc, batchSize, errs)

	require.NotNil(t, sinker)
	assert.NotNil(t, sinker.onFlush)
	assert.NotNil(t, sinker.batch)
	assert.Equal(t, 0, len(sinker.batch), "Batch slice should be initialized with a length of 0")
	assert.Equal(t, batchSize, cap(sinker.batch), "Batch slice should have capacity equal to batchSize")
}

func TestBatchSinker_Sink(t *testing.T) {
	testcases := []struct {
		name        string
		batchSize   int
		input       []int
		expected    [][]int
		assertFlush func(t *testing.T, flusher *mockFlusher[int])
	}{
		{
			name:      "call the onFlush function with a full batch",
			batchSize: 3,
			input:     []int{1, 2, 3},
			expected:  [][]int{{1, 2, 3}},
			assertFlush: func(t *testing.T, flusher *mockFlusher[int]) {
				flusher.AssertCalled(t, "onFlush", []int{1, 2, 3})
			},
		},
		{
			name:      "if full batch is not reached before timeout, flush the remaining items",
			batchSize: 5,
			input:     []int{1, 2, 3},
			expected:  [][]int{{1, 2, 3}},
			assertFlush: func(t *testing.T, flusher *mockFlusher[int]) {
				flusher.AssertCalled(t, "onFlush", []int{1, 2, 3})
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()

			flusher := &mockFlusher[int]{}
			errChan := make(chan error, 1)
			flusher.On("onFlush", mock.Anything).Return(nil)
			sinker := NewBatchSinker(flusher.onFlush, tc.batchSize, errChan)
			sinker.batch = make([]int, 0, tc.batchSize)

			inChan := make(chan int, len(tc.input))
			sourceDS := datastreams.New[int](ctx, inChan, errChan)
			go func() {
				for _, val := range tc.input {
					inChan <- val
				}
			}()

			// Send data
			_ = sinker.Sink(ctx, sourceDS)

			// Assertions
			tc.assertFlush(t, flusher)
		})
	}
}

// TestBatchSinker_Sink_NormalCompletion covers the ordinary shutdown path:
// full batches are flushed in order, the trailing partial batch is flushed
// exactly once, and empty input never invokes onFlush.
func TestBatchSinker_Sink_NormalCompletion(t *testing.T) {
	testcases := []struct {
		name      string
		batchSize int
		input     []int
		want      [][]int
	}{
		{
			name:      "exact multiple of batch size",
			batchSize: 2,
			input:     []int{1, 2, 3, 4},
			want:      [][]int{{1, 2}, {3, 4}},
		},
		{
			name:      "trailing partial batch",
			batchSize: 3,
			input:     []int{1, 2, 3, 4, 5},
			want:      [][]int{{1, 2, 3}, {4, 5}},
		},
		{
			name:      "single item per batch",
			batchSize: 1,
			input:     []int{1, 2, 3},
			want:      [][]int{{1}, {2}, {3}},
		},
		{
			name:      "batch size larger than input",
			batchSize: 10,
			input:     []int{1, 2, 3},
			want:      [][]int{{1, 2, 3}},
		},
		{
			name:      "non-positive batch size flushes everything once",
			batchSize: 0,
			input:     []int{1, 2, 3},
			want:      [][]int{{1, 2, 3}},
		},
		{
			name:      "empty input is never flushed",
			batchSize: 5,
			input:     nil,
			want:      nil,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			errs := make(chan error, 4)
			f := &recordingFlusher[int]{}
			s := NewBatchSinker(f.onFlush, tc.batchSize, errs)

			err := s.Sink(ctx, newClosedDataStream[int](ctx, errs, tc.input...))
			require.NoError(t, err)

			assert.Equal(t, tc.want, f.snapshot())
			select {
			case err := <-errs:
				t.Fatalf("unexpected error: %v", err)
			default:
			}
		})
	}
}

// TestBatchSinker_Sink_ContextCancelFlushesRemainder verifies that data
// accumulated in memory when the pipeline is closed is still persisted exactly
// once.
func TestBatchSinker_Sink_ContextCancelFlushesRemainder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errs := make(chan error, 4)
	f := &recordingFlusher[int]{}
	s := NewBatchSinker(f.onFlush, 5, errs)

	in := make(chan int)
	done := make(chan error, 1)
	go func() {
		done <- s.Sink(ctx, datastreams.New(ctx, in, errs))
	}()

	// The input channel is unbuffered, so each send completes only once the
	// sink has received the value: after the last send, the sink holds all
	// three items in its partial batch.
	for i := 1; i <= 3; i++ {
		in <- i
	}
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Sink did not return after context cancellation")
	}

	assert.Equal(t, [][]int{{1, 2, 3}}, f.snapshot())
}

// TestBatchSinker_Sink_FlushErrorsAreReported verifies that onFlush failures
// are forwarded to the error channel in order, both for asynchronous full-batch
// flushes and for the synchronous final flush.
func TestBatchSinker_Sink_FlushErrorsAreReported(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errs := make(chan error, 8)
	f := &recordingFlusher[int]{errFn: func(batch []int) error {
		return fmt.Errorf("flush failed for batch %v", batch)
	}}
	s := NewBatchSinker(f.onFlush, 2, errs)

	require.NoError(t, s.Sink(ctx, newClosedDataStream[int](ctx, errs, 1, 2, 3, 4, 5, 6)))

	require.Equal(t, 3, f.count())
	got := collectErrors(t, errs, 3)
	assert.Len(t, got, 3)
	assert.True(t, strings.Contains(got[0].Error(), "[1 2]"), "first error out of order: %v", got[0])
	assert.True(t, strings.Contains(got[1].Error(), "[3 4]"), "second error out of order: %v", got[1])
	assert.True(t, strings.Contains(got[2].Error(), "[5 6]"), "third error out of order: %v", got[2])
}

// TestBatchSinker_Sink_Backpressure verifies that a slow flush stops the sink
// from consuming further input, which blocks the producer instead of letting
// memory grow without bound.
func TestBatchSinker_Sink_Backpressure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errs := make(chan error, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	flushStarted := make(chan struct{}, 1)
	var inFlight, maxInFlight int32
	s := NewBatchSinker(func(context.Context, []int) error {
		cur := atomic.AddInt32(&inFlight, 1)
		defer atomic.AddInt32(&inFlight, -1)
		for {
			max := atomic.LoadInt32(&maxInFlight)
			if cur <= max || atomic.CompareAndSwapInt32(&maxInFlight, max, cur) {
				break
			}
		}
		select {
		case flushStarted <- struct{}{}:
		default:
		}
		<-release
		return nil
	}, 1, errs)

	in := make(chan int) // unbuffered: the producer blocks when the sink stops reading
	sinkDone := make(chan error, 1)
	go func() {
		sinkDone <- s.Sink(ctx, datastreams.New(ctx, in, errs))
	}()

	var sent int64
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		for i := 0; i < 50; i++ {
			select {
			case in <- i:
				atomic.AddInt64(&sent, 1)
			case <-ctx.Done():
				return
			}
		}
	}()

	select {
	case <-flushStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first flush never started")
	}

	// While the flush is blocked, the sink must not keep draining the input
	// channel: at most the item being flushed and one in-flight item are read.
	time.Sleep(100 * time.Millisecond)
	assert.LessOrEqual(t, atomic.LoadInt64(&sent), int64(2),
		"producer was not blocked by a slow flush; it sent %d items", atomic.LoadInt64(&sent))

	unblock()

	select {
	case <-producerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("producer did not finish after the flush was released")
	}

	cancel()
	select {
	case err := <-sinkDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Sink did not return")
	}

	assert.Equal(t, int32(1), atomic.LoadInt32(&maxInFlight), "flushes must not run concurrently")
}

// TestBatchSinker_Sink_RepeatedShutdownIsSafe verifies that further Sink calls
// on an already-shut-down sink (closed pipe or canceled context) neither panic
// nor resubmit already-flushed elements.
func TestBatchSinker_Sink_RepeatedShutdownIsSafe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errs := make(chan error, 4)
	f := &recordingFlusher[int]{}
	s := NewBatchSinker(f.onFlush, 5, errs)

	// First run: a partial batch that is flushed exactly once at channel close.
	first := newClosedDataStream[int](ctx, errs, 1, 2, 3)
	require.NoError(t, s.Sink(ctx, first), "first shutdown should not error")
	require.Equal(t, [][]int{{1, 2, 3}}, f.snapshot())

	// Re-sinking the drained pipe must not resubmit that batch.
	require.NoError(t, s.Sink(ctx, first), "re-sinking a drained pipe should not error")

	// Repeated shutdowns on an already-canceled context must also be safe.
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	second := datastreams.New(canceled, make(chan int), errs)
	for i := 0; i < 3; i++ {
		require.NoError(t, s.Sink(canceled, second), "sinking under a canceled context should not error")
	}

	assert.Equal(t, [][]int{{1, 2, 3}}, f.snapshot(), "elements were submitted more than once")

	seen := make(map[int]int)
	for _, batch := range f.snapshot() {
		for _, v := range batch {
			seen[v]++
		}
	}
	for v, n := range seen {
		assert.Equal(t, 1, n, "element %d was submitted %d times", v, n)
	}
}

// TestBatchSinker_Sink_ClosedErrorChannelDoesNotPanic verifies that reporting
// a flush error after the caller closed the error channel is harmless.
func TestBatchSinker_Sink_ClosedErrorChannelDoesNotPanic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errs := make(chan error)
	close(errs)

	f := &recordingFlusher[int]{errFn: func([]int) error { return errors.New("flush boom") }}

	// Final synchronous flush path.
	s := NewBatchSinker(f.onFlush, 10, errs)
	require.NoError(t, s.Sink(ctx, newClosedDataStream[int](ctx, errs, 1, 2, 3)))

	// Asynchronous full-batch flush path.
	f2 := &recordingFlusher[int]{errFn: func([]int) error { return errors.New("flush boom") }}
	s2 := NewBatchSinker(f2.onFlush, 2, errs)
	require.NoError(t, s2.Sink(ctx, newClosedDataStream[int](ctx, errs, 1, 2, 3, 4)))
}

// TestBatchSinker_Sink_SharedErrorChannelKeepsAllErrors verifies that when
// several sinks share one error channel, a failure in any of them is still
// reported.
func TestBatchSinker_Sink_SharedErrorChannelKeepsAllErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errs := make(chan error, 8)

	f1 := &recordingFlusher[int]{errFn: func([]int) error { return errors.New("sink one failed") }}
	f2 := &recordingFlusher[int]{errFn: func([]int) error { return errors.New("sink two failed") }}
	s1 := NewBatchSinker(f1.onFlush, 2, errs)
	s2 := NewBatchSinker(f2.onFlush, 2, errs)

	var wg sync.WaitGroup
	results := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		results <- s1.Sink(ctx, newClosedDataStream[int](ctx, errs, 1, 2))
	}()
	go func() {
		defer wg.Done()
		results <- s2.Sink(ctx, newClosedDataStream[int](ctx, errs, 3, 4))
	}()

	waited := make(chan struct{})
	go func() { wg.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("sinks sharing an error channel did not finish")
	}
	close(results)
	for err := range results {
		require.NoError(t, err)
	}

	got := collectErrors(t, errs, 2)
	msgs := []string{got[0].Error(), got[1].Error()}
	assert.Contains(t, msgs, "sink one failed")
	assert.Contains(t, msgs, "sink two failed")
}

// TestBatchSinker_Sink_SharedErrorChannelWithoutReaderDoesNotBlock verifies
// that an unread error channel cannot stall any sink sharing it.
func TestBatchSinker_Sink_SharedErrorChannelWithoutReaderDoesNotBlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errs := make(chan error) // deliberately unbuffered and never read

	f1 := &recordingFlusher[int]{errFn: func([]int) error { return errors.New("one") }}
	f2 := &recordingFlusher[int]{errFn: func([]int) error { return errors.New("two") }}
	s1 := NewBatchSinker(f1.onFlush, 2, errs)
	s2 := NewBatchSinker(f2.onFlush, 2, errs)

	done := make(chan struct{}, 2)
	go func() {
		_ = s1.Sink(ctx, newClosedDataStream[int](ctx, errs, 1, 2))
		done <- struct{}{}
	}()
	go func() {
		_ = s2.Sink(ctx, newClosedDataStream[int](ctx, errs, 3, 4))
		done <- struct{}{}
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("sink %d blocked on an unread error channel", i+1)
		}
	}
}

// TestBatchSinker_Sink_CancelWhileFlushInFlightDoesNotDuplicate verifies that
// canceling the context while a full batch is being flushed neither flushes
// that batch a second time nor loses it.
func TestBatchSinker_Sink_CancelWhileFlushInFlightDoesNotDuplicate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errs := make(chan error, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	started := make(chan struct{}, 1)
	f := &recordingFlusher[int]{gate: release, started: started}
	s := NewBatchSinker(f.onFlush, 2, errs)

	in := make(chan int)
	done := make(chan error, 1)
	go func() {
		done <- s.Sink(ctx, datastreams.New(ctx, in, errs))
	}()

	in <- 1
	in <- 2

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("flush never started")
	}

	// Cancel while the flush is running: the in-flight batch must be waited
	// for and must not be submitted again.
	cancel()
	unblock()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Sink did not return")
	}

	assert.Equal(t, [][]int{{1, 2}}, f.snapshot())
}

// TestBatchSinker_Sink_UnbufferedErrorChannelWithActiveReader verifies that
// flush errors still reach a caller reading an unbuffered error channel while
// the sink runs.
func TestBatchSinker_Sink_UnbufferedErrorChannelWithActiveReader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errs := make(chan error) // unbuffered, but actively drained
	received := make(chan error, 4)
	go func() {
		for err := range errs {
			received <- err
		}
	}()

	f := &recordingFlusher[int]{errFn: func(batch []int) error {
		return fmt.Errorf("flush failed for batch %v", batch)
	}}
	s := NewBatchSinker(f.onFlush, 2, errs)

	require.NoError(t, s.Sink(ctx, newClosedDataStream[int](ctx, errs, 1, 2, 3)))
	close(errs)

	got := collectErrors(t, received, 2)
	assert.Len(t, got, 2)
	assert.Contains(t, got[0].Error(), "[1 2]")
	assert.Contains(t, got[1].Error(), "[3]")
}

// TestBatchSinker_Sink_CanceledContextFlushErrorIsReported verifies that an
// error produced by the final flush during cancellation still reaches the
// caller's error channel.
func TestBatchSinker_Sink_CanceledContextFlushErrorIsReported(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	deferredCancel := cancel // ensure cleanup even if the test fails early
	defer deferredCancel()

	errs := make(chan error, 4)
	f := &recordingFlusher[int]{errFn: func(batch []int) error {
		return fmt.Errorf("flush failed for batch %v", batch)
	}}
	s := NewBatchSinker(f.onFlush, 5, errs)

	in := make(chan int)
	done := make(chan error, 1)
	go func() {
		done <- s.Sink(ctx, datastreams.New(ctx, in, errs))
	}()

	in <- 1
	in <- 2
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Sink did not return after cancellation")
	}

	got := collectErrors(t, errs, 1)
	assert.Len(t, got, 1)
	assert.Contains(t, got[0].Error(), "[1 2]")
	assert.Equal(t, [][]int{{1, 2}}, f.snapshot())
}

// TestBatchSinker_NextDoesNotAliasPreviousBatch verifies that a batch handed
// to onFlush owns its backing array and cannot be mutated by later appends,
// which would otherwise resubmit duplicated or corrupted elements.
func TestBatchSinker_NextDoesNotAliasPreviousBatch(t *testing.T) {
	s := NewBatchSinker(func(context.Context, []int) error { return nil }, 2, nil)

	s.batch = append(s.batch, 1, 2)
	batch := s.Next()
	require.Equal(t, []int{1, 2}, batch)

	// Collect more elements into what must be a fresh buffer.
	s.batch = append(s.batch, 3, 4, 5)

	assert.Equal(t, []int{1, 2}, batch, "previously returned batch was mutated by later appends")
	assert.Equal(t, []int{3, 4, 5}, s.batch)
}
