package verification

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Authula/authula/core/cleanup"
	"github.com/Authula/authula/models"
	"github.com/Authula/authula/services"
)

type VerificationCleanupSystem struct {
	logger              models.Logger
	config              models.VerificationConfig
	verificationService services.VerificationService

	loop      *cleanup.Loop
	closeOnce sync.Once
	closeErr  error
}

func NewVerificationCleanupSystem(
	logger models.Logger,
	config models.VerificationConfig,
	verificationService services.VerificationService,
) *VerificationCleanupSystem {
	s := &VerificationCleanupSystem{
		verificationService: verificationService,
		config:              config,
		logger:              logger,
	}

	interval := config.CleanupInterval
	if interval <= 0 {
		interval = time.Minute
	}

	s.loop = cleanup.NewLoop(cleanup.LoopConfig{
		Name:     s.Name(),
		Interval: interval,
		Observer: s.observeRound,
	}, s.cleanup)

	return s
}

func (s *VerificationCleanupSystem) Name() string {
	return "VerificationCleanupSystem"
}

func (s *VerificationCleanupSystem) Init(ctx context.Context) error {
	if !s.config.AutoCleanup {
		return nil
	}

	s.loop.Start(ctx)
	return nil
}

// Close stops the cleanup loop with an unbounded wait. The lifecycle
// coordinator uses CloseWithContext to enforce the shutdown budget.
func (s *VerificationCleanupSystem) Close() error {
	return s.CloseWithContext(context.Background())
}

// CloseWithContext stops new rounds, cancels a round in flight, and waits for
// it to finish or for ctx to expire. It is idempotent.
func (s *VerificationCleanupSystem) CloseWithContext(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.closeErr = s.loop.Stop(ctx)
		if s.closeErr != nil && !errors.Is(s.closeErr, context.Canceled) {
			s.logger.Warn("verification cleanup shutdown did not drain in time", "error", s.closeErr)
		}
	})
	return s.closeErr
}

// Done returns the channel closed when the cleanup loop has exited.
func (s *VerificationCleanupSystem) Done() <-chan struct{} {
	return s.loop.Done()
}

// Trigger runs one cleanup round through the reentrant single-flight guard.
// Concurrent or repeated triggers never execute the deletion task twice.
func (s *VerificationCleanupSystem) Trigger(ctx context.Context) cleanup.RoundReport {
	return s.loop.Trigger(ctx)
}

func (s *VerificationCleanupSystem) observeRound(report cleanup.RoundReport) {
	switch report.Status {
	case cleanup.RoundCompleted:
		s.logger.Info("verification cleanup round completed",
			"system", s.Name(),
			"duration", report.Duration.String(),
		)
	case cleanup.RoundSkipped:
		s.logger.Debug("verification cleanup round skipped: previous round still running",
			"system", s.Name(),
		)
	case cleanup.RoundCanceled:
		s.logger.Warn("verification cleanup round canceled before completion",
			"system", s.Name(),
			"duration", report.Duration.String(),
			"error", report.Err,
		)
	case cleanup.RoundFailed:
		s.logger.Warn("verification cleanup round finished with errors",
			"system", s.Name(),
			"duration", report.Duration.String(),
			"error", report.Err,
		)
	}
}

// cleanup runs one verification expiry round. Cancellation is reported as a
// canceled round by the guard instead of being logged as a cleanup failure.
func (s *VerificationCleanupSystem) cleanup(ctx context.Context) error {
	if err := s.verificationService.DeleteExpired(ctx); err != nil {
		if ctx != nil && ctx.Err() != nil {
			s.logger.Warn("Verification expired cleanup canceled", "error", err)
			return err
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			s.logger.Warn("Verification expired cleanup canceled", "error", err)
			return err
		}
		s.logger.Error("Verification expired cleanup failed", "error", err)
		return err
	}
	return nil
}
