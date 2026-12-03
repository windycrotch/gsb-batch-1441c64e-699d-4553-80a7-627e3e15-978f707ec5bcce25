package cleanup_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Authula/authula/core/cleanup"
)

func TestLoop_RunsAtEachInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		loop := cleanup.NewLoop(cleanup.LoopConfig{
			Name:     "tick-job",
			Interval: 10 * time.Millisecond,
		}, func(context.Context) error {
			calls.Add(1)
			return nil
		})

		loop.Start(context.Background())
		synctest.Wait()
		assert.Zero(t, calls.Load(), "the first round must wait for one interval")

		time.Sleep(25 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, int32(2), calls.Load())

		require.NoError(t, loop.Stop(context.Background()))
		<-loop.Done()
		assert.Equal(t, int32(2), calls.Load())
	})
}

func TestLoop_StopBeforeFirstTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		loop := cleanup.NewLoop(cleanup.LoopConfig{
			Name:     "idle-job",
			Interval: time.Hour,
		}, func(context.Context) error {
			calls.Add(1)
			return nil
		})

		loop.Start(context.Background())
		synctest.Wait()
		require.NoError(t, loop.Stop(context.Background()))
		<-loop.Done()

		assert.Zero(t, calls.Load())
	})
}

func TestLoop_StopWaitsForInFlightTickRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var calls atomic.Int32

		loop := cleanup.NewLoop(cleanup.LoopConfig{
			Name:     "slow-job",
			Interval: 10 * time.Millisecond,
		}, func(ctx context.Context) error {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return nil
		})

		loop.Start(context.Background())

		time.Sleep(10 * time.Millisecond)
		<-started
		synctest.Wait()

		stopErr := make(chan error, 1)
		go func() { stopErr <- loop.Stop(context.Background()) }()
		synctest.Wait()

		select {
		case <-loop.Done():
			t.Fatal("loop must not finish while the round is in flight")
		default:
		}

		close(release)

		select {
		case err := <-stopErr:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("Stop did not return after the round finished")
		}
		<-loop.Done()
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestLoop_StopCancelsCooperativeRoundAndReportsCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reports []cleanup.RoundReport
		var mu sync.Mutex
		started := make(chan struct{})

		loop := cleanup.NewLoop(cleanup.LoopConfig{
			Name:     "cooperative-job",
			Interval: 10 * time.Millisecond,
			Observer: func(report cleanup.RoundReport) {
				mu.Lock()
				defer mu.Unlock()
				reports = append(reports, report)
			},
		}, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})

		loop.Start(context.Background())
		<-started
		synctest.Wait()

		require.NoError(t, loop.Stop(context.Background()))
		<-loop.Done()

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, reports, 1)
		assert.Equal(t, cleanup.RoundCanceled, reports[0].Status)
		assert.False(t, reports[0].Complete())
		assert.ErrorIs(t, reports[0].Err, context.Canceled)
	})
}

func TestLoop_StopReturnsDeadlineWhenRoundIgnoresCancellation(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})

	loop := cleanup.NewLoop(cleanup.LoopConfig{
		Name:     "uncooperative-job",
		Interval: time.Millisecond,
	}, func(context.Context) error {
		close(started)
		<-release
		return nil
	})

	loop.Start(context.Background())
	<-started

	stopCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	err := loop.Stop(stopCtx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	// The round is still running; release it and let the loop exit so the
	// goroutine does not leak.
	close(release)

	select {
	case <-loop.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not exit after the round was released")
	}

	// Stop after the loop exited is safe and returns nil.
	require.NoError(t, loop.Stop(context.Background()))
}

func TestLoop_TriggerIsCoalescedWithTickRound(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var taskCalls atomic.Int32
	var reports []cleanup.RoundReport
	var mu sync.Mutex

	loop := cleanup.NewLoop(cleanup.LoopConfig{
		Name:     "trigger-job",
		Interval: time.Hour, // no tick during the test
		Observer: func(report cleanup.RoundReport) {
			mu.Lock()
			defer mu.Unlock()
			reports = append(reports, report)
		},
	}, func(context.Context) error {
		taskCalls.Add(1)
		close(started)
		<-release
		return nil
	})

	// First Trigger runs the round in the calling goroutine.
	go func() {
		report := loop.Trigger(context.Background())
		assert.Equal(t, cleanup.RoundCompleted, report.Status)
	}()
	<-started

	// Concurrent triggers are skipped by the single-flight guard.
	skipped := loop.Trigger(context.Background())
	assert.Equal(t, cleanup.RoundSkipped, skipped.Status)

	close(release)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reports) == 2
	}, time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(1), taskCalls.Load())

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, reports, 2)
	assert.Equal(t, cleanup.RoundSkipped, reports[0].Status)
	assert.Equal(t, cleanup.RoundCompleted, reports[1].Status)

	require.NoError(t, loop.Stop(context.Background()))
}

func TestLoop_StopWithoutStartClosesDone(t *testing.T) {
	t.Parallel()

	loop := cleanup.NewLoop(cleanup.LoopConfig{Name: "never-started"}, func(context.Context) error {
		return nil
	})

	require.NoError(t, loop.Stop(context.Background()))

	select {
	case <-loop.Done():
	default:
		t.Fatal("Done must be closed when Stop is called without Start")
	}
}
