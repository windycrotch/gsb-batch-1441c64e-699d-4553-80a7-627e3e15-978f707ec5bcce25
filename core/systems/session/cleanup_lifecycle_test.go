package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/Authula/authula/core/cleanup"
	internaltests "github.com/Authula/authula/internal/tests"
	"github.com/Authula/authula/models"
)

func TestSessionCleanupSystem_CloseWithContextDrainsInFlightRound(t *testing.T) {
	t.Parallel()

	svc := &internaltests.MockSessionService{}
	started := make(chan struct{})
	release := make(chan struct{})
	svc.On("DeleteAllExpired", mock.Anything).Run(func(mock.Arguments) {
		close(started)
		<-release
	}).Return(nil)

	logger := &internaltests.LevelRecordingLogger{}
	system := NewSessionCleanupSystem(logger, models.SessionConfig{
		AutoCleanup:     true,
		CleanupInterval: time.Millisecond,
	}, svc)

	require.NoError(t, system.Init(context.Background()))
	<-started

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- system.CloseWithContext(context.Background())
	}()

	select {
	case err := <-closeDone:
		t.Fatalf("CloseWithContext must wait for the in-flight round: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("CloseWithContext did not return after the round finished")
	}

	select {
	case <-system.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not exit")
	}

	svc.AssertNumberOfCalls(t, "DeleteAllExpired", 1)
	svc.AssertExpectations(t)

	// Shutdown cancels the round context; the round that was still in flight
	// is reported as canceled (not completed), while Close still waited for
	// the round's goroutine to exit.
	require.Eventually(t, func() bool {
		for _, record := range logger.Records() {
			if record.Message == "session cleanup round canceled before completion" {
				return true
			}
		}
		return false
	}, time.Second, 5*time.Millisecond)
	assert.NotContains(t, logger.Messages(), "session cleanup round completed")
}

func TestSessionCleanupSystem_CloseWithContextTimeoutReportsFailure(t *testing.T) {
	t.Parallel()

	svc := &internaltests.MockSessionService{}
	started := make(chan struct{})
	release := make(chan struct{})
	svc.On("DeleteAllExpired", mock.Anything).Run(func(mock.Arguments) {
		close(started)
		<-release
	}).Return(nil)

	logger := &internaltests.LevelRecordingLogger{}
	system := NewSessionCleanupSystem(logger, models.SessionConfig{
		AutoCleanup:     true,
		CleanupInterval: time.Millisecond,
	}, svc)

	require.NoError(t, system.Init(context.Background()))
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := system.CloseWithContext(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// The timed-out shutdown result is cached and a later Close reports the
	// same outcome instead of driving a second shutdown.
	require.ErrorIs(t, system.Close(), context.DeadlineExceeded)

	close(release)

	select {
	case <-system.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("loop goroutine did not exit after releasing the round")
	}

	svc.AssertNumberOfCalls(t, "DeleteAllExpired", 1)

	require.Eventually(t, func() bool {
		for _, record := range logger.Records() {
			if record.Message == "session cleanup round canceled before completion" {
				return true
			}
		}
		return false
	}, time.Second, 5*time.Millisecond, "the interrupted round must be reported as canceled, not completed")

	assert.NotContains(t, logger.Messages(), "session cleanup round completed")
}

func TestSessionCleanupSystem_TriggerCoalescesConcurrentRounds(t *testing.T) {
	t.Parallel()

	svc := &internaltests.MockSessionService{}
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	svc.On("DeleteAllExpired", mock.Anything).Run(func(mock.Arguments) {
		startOnce.Do(func() { close(started) })
		<-release
	}).Return(nil)

	system := NewSessionCleanupSystem(&internaltests.MockLogger{}, models.SessionConfig{}, svc)

	reports := make(chan cleanup.RoundReport, 8)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		reports <- system.Trigger(context.Background())
	}()

	<-started

	for range 4 {
		reports <- system.Trigger(context.Background())
	}

	close(release)
	wg.Wait()
	close(reports)

	var completed, skipped int
	for report := range reports {
		switch report.Status {
		case cleanup.RoundCompleted:
			completed++
		case cleanup.RoundSkipped:
			skipped++
		default:
			t.Errorf("unexpected round status %s", report.Status)
		}
	}

	assert.Equal(t, 1, completed)
	assert.Equal(t, 4, skipped)
	svc.AssertNumberOfCalls(t, "DeleteAllExpired", 1)
	svc.AssertExpectations(t)

	require.NoError(t, system.Close())
}

func TestSessionCleanupSystem_CloseDisabledIsIdempotent(t *testing.T) {
	t.Parallel()

	svc := &internaltests.MockSessionService{}
	system := NewSessionCleanupSystem(&internaltests.MockLogger{}, models.SessionConfig{AutoCleanup: false}, svc)

	require.NoError(t, system.Init(context.Background()))
	require.NoError(t, system.Close())
	require.NoError(t, system.Close())

	svc.AssertNotCalled(t, "DeleteAllExpired", mock.Anything)
}
