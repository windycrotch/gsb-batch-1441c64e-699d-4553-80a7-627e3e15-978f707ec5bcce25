package cleanup_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Authula/authula/core/cleanup"
)

func TestGuard_RunsIdleRoundAndReportsCompletion(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	var observed []cleanup.RoundReport
	var mu sync.Mutex

	guard := cleanup.NewGuard("session-cleanup", func(report cleanup.RoundReport) {
		mu.Lock()
		defer mu.Unlock()
		observed = append(observed, report)
	})

	report := guard.Run(context.Background(), func(context.Context) error {
		calls.Add(1)
		return nil
	})

	assert.Equal(t, cleanup.RoundCompleted, report.Status)
	assert.True(t, report.Complete())
	assert.Equal(t, int32(1), calls.Load())
	require.Len(t, observed, 1)
	assert.Equal(t, cleanup.RoundCompleted, observed[0].Status)
	assert.Equal(t, "session-cleanup", observed[0].Name)
}

func TestGuard_RunsSequentialRounds(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	guard := cleanup.NewGuard("job", nil)

	for range 3 {
		report := guard.Run(context.Background(), func(context.Context) error {
			calls.Add(1)
			return nil
		})
		assert.Equal(t, cleanup.RoundCompleted, report.Status)
	}

	assert.Equal(t, int32(3), calls.Load())
}

func TestGuard_CoalescesConcurrentTriggers(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	guard := cleanup.NewGuard("job", nil)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		report := guard.Run(context.Background(), func(ctx context.Context) error {
			calls.Add(1)
			close(started)
			<-release
			return nil
		})
		assert.Equal(t, cleanup.RoundCompleted, report.Status)
	}()

	<-started

	// While the first round is in flight, repeated triggers must not execute
	// the task again.
	for range 5 {
		report := guard.Run(context.Background(), func(context.Context) error {
			calls.Add(99)
			return nil
		})
		assert.Equal(t, cleanup.RoundSkipped, report.Status)
		assert.False(t, report.Complete())
	}

	close(release)
	wg.Wait()

	assert.Equal(t, int32(1), calls.Load(), "overlapping triggers must not run the task twice")
}

func TestGuard_ClassifiesCanceledRoundEvenWhenTaskReturnsNil(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	guard := cleanup.NewGuard("job", nil)
	report := guard.Run(ctx, func(context.Context) error { return nil })

	assert.Equal(t, cleanup.RoundCanceled, report.Status)
	assert.False(t, report.Complete())
	assert.ErrorIs(t, report.Err, context.Canceled)
}

func TestGuard_ClassifiesCanceledError(t *testing.T) {
	t.Parallel()

	guard := cleanup.NewGuard("job", nil)
	report := guard.Run(context.Background(), func(context.Context) error {
		return context.Canceled
	})

	assert.Equal(t, cleanup.RoundCanceled, report.Status)
	assert.ErrorIs(t, report.Err, context.Canceled)
}

func TestGuard_ClassifiesDeadlineExceeded(t *testing.T) {
	t.Parallel()

	guard := cleanup.NewGuard("job", nil)
	report := guard.Run(context.Background(), func(context.Context) error {
		return context.DeadlineExceeded
	})

	assert.Equal(t, cleanup.RoundCanceled, report.Status)
	assert.ErrorIs(t, report.Err, context.DeadlineExceeded)
}

func TestGuard_ClassifiesTaskFailure(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("delete failed")
	guard := cleanup.NewGuard("job", nil)
	report := guard.Run(context.Background(), func(context.Context) error {
		return wantErr
	})

	assert.Equal(t, cleanup.RoundFailed, report.Status)
	assert.False(t, report.Complete())
	assert.ErrorIs(t, report.Err, wantErr)
}

func TestGuard_ObserverReceivesSkippedReports(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var statuses []cleanup.RoundStatus

	guard := cleanup.NewGuard("job", func(report cleanup.RoundReport) {
		mu.Lock()
		defer mu.Unlock()
		statuses = append(statuses, report.Status)
	})

	go guard.Run(context.Background(), func(context.Context) error {
		close(started)
		<-release
		return nil
	})
	<-started

	_ = guard.Run(context.Background(), func(context.Context) error { return nil })

	close(release)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(statuses) == 2
	}, time.Second, 5*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []cleanup.RoundStatus{cleanup.RoundSkipped, cleanup.RoundCompleted}, statuses)
}

func TestGuard_WaitWaitsForActiveRound(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	guard := cleanup.NewGuard("job", nil)

	go guard.Run(context.Background(), func(context.Context) error {
		close(started)
		<-release
		return nil
	})
	<-started

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- guard.Wait(context.Background())
	}()

	select {
	case err := <-waitDone:
		t.Fatalf("Wait returned before the round finished: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(release)

	select {
	case err := <-waitDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Wait did not return after the round finished")
	}
}

func TestGuard_WaitRespectsContextTimeout(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	guard := cleanup.NewGuard("job", nil)

	go guard.Run(context.Background(), func(context.Context) error {
		close(started)
		<-release
		return nil
	})
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := guard.Wait(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	close(release)
}
