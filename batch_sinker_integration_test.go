package pipelines

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastiflow/pipelines/datastreams"
	"github.com/elastiflow/pipelines/datastreams/sinks"
	"github.com/elastiflow/pipelines/datastreams/sources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// batchRecorder collects flushed batches in a concurrency-safe way.
type batchRecorder[T any] struct {
	mu      sync.Mutex
	batches [][]T
	errFn   func([]T) error
	gate    <-chan struct{}
}

func (r *batchRecorder[T]) onFlush(ctx context.Context, batch []T) error {
	if r.gate != nil {
		select {
		case <-r.gate:
		case <-ctx.Done():
		}
	}
	cp := append([]T(nil), batch...)
	r.mu.Lock()
	r.batches = append(r.batches, cp)
	r.mu.Unlock()
	if r.errFn != nil {
		return r.errFn(batch)
	}
	return nil
}

func (r *batchRecorder[T]) snapshot() [][]T {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([][]T, len(r.batches))
	for i, b := range r.batches {
		cp[i] = append([]T(nil), b...)
	}
	return cp
}

// passThrough is a no-op pipeline stage used to give a pipeline a sink stream.
func passThrough[T any](ds datastreams.DataStream[T]) datastreams.DataStream[T] {
	return ds
}

// items returns every flushed element, in flush order.
func (r *batchRecorder[T]) items() []T {
	var out []T
	for _, b := range r.snapshot() {
		out = append(out, b...)
	}
	return out
}

// TestPipeline_BatchSinker_EndToEnd verifies that a pipeline using BatchSinker
// persists every element exactly once, including the trailing partial batch,
// when the source finishes normally.
func TestPipeline_BatchSinker_EndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errs := make(chan error, 8)
	rec := &batchRecorder[int]{}

	p := New[int, int](ctx, sources.FromArray([]int{1, 2, 3, 4, 5, 6, 7}), errs).
		Start(passThrough[int])

	require.NoError(t, p.Sink(sinks.NewBatchSinker(rec.onFlush, 3, errs)))

	assert.Equal(t, [][]int{{1, 2, 3}, {4, 5, 6}, {7}}, rec.snapshot())
	assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7}, rec.items())

	select {
	case err := <-errs:
		t.Fatalf("unexpected error: %v", err)
	default:
	}
}

// TestPipeline_BatchSinker_CloseFlushesPartialBatch verifies that closing a
// pipeline with items still buffered in memory flushes them instead of losing
// them.
func TestPipeline_BatchSinker_CloseFlushesPartialBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errs := make(chan error, 8)
	rec := &batchRecorder[int]{}

	in := make(chan int)
	p := New[int, int](ctx, sources.FromChannel(in), errs).Start(passThrough[int])

	sinkDone := make(chan error, 1)
	go func() {
		sinkDone <- p.Sink(sinks.NewBatchSinker(rec.onFlush, 10, errs))
	}()

	// The input channel is unbuffered and the pipeline has a single
	// pass-through stage, so each send completes only after the item has
	// moved through the source into the stream the sink reads. By the time
	// the third send returns, the first two items are already held in the
	// sink's in-memory batch.
	for i := 1; i <= 3; i++ {
		in <- i
	}
	cancel()

	select {
	case err := <-sinkDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("sink did not return after pipeline close")
	}

	// The first two items were already delivered to the sink before the third
	// send returned, so they must be persisted exactly once by the final
	// flush. The third item may still be in flight, so it is not required.
	items := rec.items()
	seen := make(map[int]int, len(items))
	for _, v := range items {
		seen[v]++
	}
	for v := 1; v <= 2; v++ {
		assert.Equal(t, 1, seen[v], "buffered element %d was not flushed exactly once", v)
	}
	for v, n := range seen {
		assert.Equal(t, 1, n, "element %d was submitted %d times", v, n)
	}
}

// TestPipeline_BatchSinker_Backpressure verifies that a slow flush blocks the
// producer instead of letting the pipeline grow its memory use.
func TestPipeline_BatchSinker_Backpressure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errs := make(chan error, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	flushStarted := make(chan struct{}, 1)
	var inFlight, maxInFlight int32
	rec := &batchRecorder[int]{gate: release}
	flush := func(ctx context.Context, batch []int) error {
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
		return rec.onFlush(ctx, batch)
	}

	in := make(chan int) // unbuffered so writes reflect downstream demand
	p := New[int, int](ctx, sources.FromChannel(in), errs).
		Start(func(ds datastreams.DataStream[int]) datastreams.DataStream[int] {
			return ds.Run(func(v int) (int, error) { return v, nil })
		})

	sinkDone := make(chan error, 1)
	go func() {
		sinkDone <- p.Sink(sinks.NewBatchSinker(flush, 1, errs))
	}()

	const total = 50
	var sent int64
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		for i := 0; i < total; i++ {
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
		t.Fatal("no flush started")
	}

	// The flush is blocked; the pipeline must stop consuming after the few
	// items already in flight rather than buffering the whole 50-item input.
	time.Sleep(100 * time.Millisecond)
	assert.LessOrEqual(t, atomic.LoadInt64(&sent), int64(8),
		"producer was not backpressured; it sent %d of %d items", atomic.LoadInt64(&sent), total)

	unblock()

	select {
	case <-producerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("producer did not finish after the flush was released")
	}
	close(in)

	select {
	case err := <-sinkDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("sink did not drain after the flush was released")
	}

	assert.Equal(t, int32(1), atomic.LoadInt32(&maxInFlight), "flushes must not run concurrently")
	assert.Len(t, rec.items(), int(total), "not every item was flushed once")
}

// TestPipelines_BatchSinker_SharedErrorChannel verifies that, with several
// pipeline copies sharing one error channel, failures from each copy are all
// reported.
func TestPipelines_BatchSinker_SharedErrorChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errs := make(chan error, 16)
	root := New[int, int](ctx, sources.FromArray([]int{1, 2, 3}), errs)

	const copies = 3
	const batchSize = 3
	copiesRoot := root.Copy(copies)

	var wg sync.WaitGroup
	for i, p := range copiesRoot {
		wg.Add(1)
		rec := &batchRecorder[int]{}
		name := "copy-" + string(rune('A'+i)) + "-failed"
		go func(p *Pipeline[int, int], rec *batchRecorder[int], name string) {
			defer wg.Done()
			bs := sinks.NewBatchSinker(func(ctx context.Context, batch []int) error {
				if err := rec.onFlush(ctx, batch); err != nil {
					return err
				}
				return errors.New(name)
			}, batchSize, errs)
			_ = p.Start(passThrough[int]).Sink(bs)
		}(p, rec, name)
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("copies sharing an error channel did not finish")
	}

	// Each copy flushes its own 3-item batch once and reports one error.
	got := collectSharedErrors(t, errs, copies)
	assert.Len(t, got, copies)
	msgs := make(map[string]bool)
	for _, err := range got {
		msgs[err.Error()] = true
	}
	for i := 0; i < copies; i++ {
		name := "copy-" + string(rune('A'+i)) + "-failed"
		assert.True(t, msgs[name], "missing error for %s; got %v", name, msgs)
	}
}

// collectSharedErrors reads want errors from errs and then confirms no extra
// error is pending.
func collectSharedErrors(t *testing.T, errs <-chan error, want int) []error {
	t.Helper()
	got := make([]error, 0, want)
	deadline := time.After(3 * time.Second)
	for len(got) < want {
		select {
		case err := <-errs:
			got = append(got, err)
		case <-deadline:
			t.Fatalf("timed out waiting for %d errors, got %d", want, len(got))
		}
	}
	select {
	case err := <-errs:
		t.Fatalf("unexpected extra error: %v", err)
	default:
	}
	return got
}
