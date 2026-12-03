package verification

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

func TestVerificationCleanupSystem_CloseWithContextDrainsRound(t *testing.T) {
	t.Parallel()

	svc := &internaltests.MockVerificationService{}
	started := make(chan struct{})
	release := make(chan struct{})
	svc.On("DeleteExpired", mock.Anything).Run(func(mock.Arguments) {
		close(started)
		<-release
	}).Return(nil)

	logger := &internaltests.LevelRecordingLogger{}
	system := NewVerificationCleanupSystem(logger, models.VerificationConfig{
		AutoCleanup:     true,
		CleanupInterval: time.Millisecond,
	}, svc)

	require.NoError(t, system.Init(context.Background()))
	<-started

	done := make(chan error, 1)
	go func() { done <- system.CloseWithContext(context.Background()) }()

	select {
	case err := <-done:
		t.Fatalf("CloseWithContext must wait for the in-flight round: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-done)

	select {
	case <-system.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not exit")
	}

	svc.AssertNumberOfCalls(t, "DeleteExpired", 1)

	require.Eventually(t, func() bool {
		for _, record := range logger.Records() {
			if record.Message == "verification cleanup round canceled before completion" {
				return true
			}
		}
		return false
	}, time.Second, 5*time.Millisecond)
	assert.NotContains(t, logger.Messages(), "verification cleanup round completed")
}

func TestVerificationCleanupSystem_TriggerCoalescesConcurrentRounds(t *testing.T) {
	t.Parallel()

	svc := &internaltests.MockVerificationService{}
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	svc.On("DeleteExpired", mock.Anything).Run(func(mock.Arguments) {
		startOnce.Do(func() { close(started) })
		<-release
	}).Return(nil)

	system := NewVerificationCleanupSystem(&internaltests.MockLogger{}, models.VerificationConfig{}, svc)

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
	svc.AssertNumberOfCalls(t, "DeleteExpired", 1)
	require.NoError(t, system.Close())
}

func TestVerificationCleanupSystem_CanceledRoundNotReportedComplete(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	svc := &internaltests.MockVerificationService{}
	svc.On("DeleteExpired", mock.Anything).Run(func(args mock.Arguments) {
		close(started)
		ctx := args.Get(0).(context.Context)
		<-ctx.Done()
	}).Return(context.Canceled)

	logger := &internaltests.LevelRecordingLogger{}
	system := NewVerificationCleanupSystem(logger, models.VerificationConfig{
		AutoCleanup:     true,
		CleanupInterval: time.Millisecond,
	}, svc)

	require.NoError(t, system.Init(context.Background()))
	<-started

	require.NoError(t, system.CloseWithContext(context.Background()))

	assert.Contains(t, logger.Messages(), "verification cleanup round canceled before completion")
	assert.NotContains(t, logger.Messages(), "verification cleanup round completed")
	svc.AssertExpectations(t)
}
