package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Authula/authula/core/cleanup"
	"github.com/Authula/authula/models"
	"github.com/Authula/authula/services"
)

type SessionCleanupSystem struct {
	logger         models.Logger
	config         models.SessionConfig
	sessionService services.SessionService

	loop      *cleanup.Loop
	closeOnce sync.Once
	closeErr  error
}

func NewSessionCleanupSystem(
	logger models.Logger,
	config models.SessionConfig,
	sessionService services.SessionService,
) *SessionCleanupSystem {
	s := &SessionCleanupSystem{
		logger:         logger,
		config:         config,
		sessionService: sessionService,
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

func (s *SessionCleanupSystem) Name() string {
	return "SessionCleanupSystem"
}

func (s *SessionCleanupSystem) Init(ctx context.Context) error {
	if !s.config.AutoCleanup {
		return nil
	}

	s.loop.Start(ctx)
	return nil
}

// Close stops the cleanup loop with an unbounded wait. It is retained for the
// models.CoreSystem contract and for callers that do not have a shutdown
// deadline; the lifecycle coordinator uses CloseWithContext.
func (s *SessionCleanupSystem) Close() error {
	return s.CloseWithContext(context.Background())
}

// CloseWithContext stops accepting new rounds, cancels a round still in
// flight, and waits for it to finish or for ctx to expire. It is idempotent:
// the first call performs the shutdown and later calls return its result.
func (s *SessionCleanupSystem) CloseWithContext(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.closeErr = s.loop.Stop(ctx)
		if s.closeErr != nil && !errors.Is(s.closeErr, context.Canceled) {
			s.logger.Warn("session cleanup shutdown did not drain in time", "error", s.closeErr)
		}
	})
	return s.closeErr
}

// Done returns the channel closed when the cleanup loop has exited. When
// auto-cleanup is disabled the loop was never started and the channel is
// closed immediately by Stop/Done coordination.
func (s *SessionCleanupSystem) Done() <-chan struct{} {
	return s.loop.Done()
}

// Trigger runs one cleanup round through the reentrant single-flight guard.
// It is safe to call concurrently with tick rounds and shutdown; overlapping
// triggers are skipped instead of deleting the same records twice.
func (s *SessionCleanupSystem) Trigger(ctx context.Context) cleanup.RoundReport {
	return s.loop.Trigger(ctx)
}

func (s *SessionCleanupSystem) observeRound(report cleanup.RoundReport) {
	switch report.Status {
	case cleanup.RoundCompleted:
		s.logger.Info("session cleanup round completed",
			"system", s.Name(),
			"duration", report.Duration.String(),
		)
	case cleanup.RoundSkipped:
		s.logger.Debug("session cleanup round skipped: previous round still running",
			"system", s.Name(),
		)
	case cleanup.RoundCanceled:
		s.logger.Warn("session cleanup round canceled before completion",
			"system", s.Name(),
			"duration", report.Duration.String(),
			"error", report.Err,
		)
	case cleanup.RoundFailed:
		s.logger.Warn("session cleanup round finished with errors",
			"system", s.Name(),
			"duration", report.Duration.String(),
			"error", report.Err,
		)
	}
}

// cleanup executes one session cleanup round. The detailed per-step errors are
// logged here with the historical messages; the returned error lets the loop
// classify and report the round outcome accurately. Cancellation is logged at
// warn level as an expected shutdown event rather than as a cleanup failure.
func (s *SessionCleanupSystem) cleanup(ctx context.Context) error {
	var roundErr error

	if err := s.sessionService.DeleteAllExpired(ctx); err != nil {
		if isCanceled(ctx, err) {
			s.logger.Warn("session expired cleanup canceled", "error", err)
		} else {
			s.logger.Error("session expired cleanup failed", "error", err)
		}
		roundErr = err
	}

	if err := s.enforceMaxSessionsPerUser(ctx); err != nil {
		if isCanceled(ctx, err) {
			s.logger.Warn("session max sessions enforcement canceled", "error", err)
		} else {
			s.logger.Error("session max sessions enforcement failed", "error", err)
		}
		if roundErr == nil {
			roundErr = err
		}
	}

	return roundErr
}

func (s *SessionCleanupSystem) enforceMaxSessionsPerUser(ctx context.Context) error {
	if s.config.MaxSessionsPerUser <= 0 {
		return nil
	}

	userIDs, err := s.sessionService.GetDistinctUserIDs(ctx)
	if err != nil {
		return err
	}

	for _, userID := range userIDs {
		if err := s.sessionService.DeleteOldestByUserID(ctx, userID, s.config.MaxSessionsPerUser); err != nil {
			s.logger.Error("failed to enforce max sessions for user", "user_id", userID, "error", err)
		}
	}

	return nil
}

func isCanceled(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
