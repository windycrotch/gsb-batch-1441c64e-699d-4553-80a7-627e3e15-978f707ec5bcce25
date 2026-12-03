package authula

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Authula/authula/models"
)

// ShutdownPhase identifies one ordered stage of the shutdown lifecycle. The
// stable string values are part of the observable log contract: operators and
// acceptance checks can assert that phases appear in this order.
type ShutdownPhase string

const (
	// ShutdownPhaseHTTP stops the HTTP listener from accepting new requests
	// and drains requests already in flight.
	ShutdownPhaseHTTP ShutdownPhase = "http-stop"
	// ShutdownPhaseCleanup stops background cleanup loops and waits for the
	// round currently executing to finish or be canceled.
	ShutdownPhaseCleanup ShutdownPhase = "cleanup-drain"
	// ShutdownPhasePlugins closes every registered plugin.
	ShutdownPhasePlugins ShutdownPhase = "plugins-close"
	// ShutdownPhaseSystems performs the canonical close of core systems. It
	// is idempotent for systems already drained in the cleanup phase.
	ShutdownPhaseSystems ShutdownPhase = "systems-close"
)

// PhaseStatus is the verified outcome of one shutdown phase.
type PhaseStatus string

const (
	PhaseOK     PhaseStatus = "ok"
	PhaseFailed PhaseStatus = "failed"
)

// PhaseReport describes one shutdown phase.
type PhaseReport struct {
	Phase    ShutdownPhase
	Status   PhaseStatus
	Duration time.Duration
	Err      error
}

// ShutdownReport is the observable result of a complete shutdown sequence.
type ShutdownReport struct {
	StartedAt  time.Time
	FinishedAt time.Time
	Timeout    time.Duration
	Phases     []PhaseReport
}

// Complete reports whether every phase finished successfully within the
// shutdown budget. Callers must treat an incomplete report as a failed
// shutdown and exit with a non-zero status rather than reporting success.
func (r ShutdownReport) Complete() bool {
	for _, phase := range r.Phases {
		if phase.Status != PhaseOK {
			return false
		}
	}
	return len(r.Phases) > 0
}

// FailedPhases returns the phases that did not complete successfully.
func (r ShutdownReport) FailedPhases() []PhaseReport {
	var failed []PhaseReport
	for _, phase := range r.Phases {
		if phase.Status != PhaseOK {
			failed = append(failed, phase)
		}
	}
	return failed
}

// HTTPServerCloser is the subset of *http.Server used by the shutdown
// sequence. *http.Server satisfies it.
type HTTPServerCloser interface {
	Shutdown(ctx context.Context) error
}

// ShutdownOptions configures the ordered shutdown sequence.
type ShutdownOptions struct {
	// Timeout is the total budget for all phases. When positive, the context
	// passed to Shutdown is derived with this deadline. Zero means the
	// caller's context deadline (if any) is used.
	Timeout time.Duration
}

// SystemCloseReport is the result of closing one core system with a context.
type SystemCloseReport struct {
	Name     string
	Duration time.Duration
	Err      error
}

// Shutdown runs the single shared teardown semantics used by both process
// termination (SIGINT/SIGTERM) and in-process restart:
//
//  1. stop accepting new HTTP requests and drain in-flight requests;
//  2. stop background cleanup loops, letting the active round finish or
//     canceling it;
//  3. close plugins;
//  4. close core systems.
//
// Every phase emits structured start/completion/failure logs with the stable
// phase name, and the returned report records the verified outcome. The
// sequence always attempts every phase; errors are aggregated into the report
// instead of panicking or hanging silently.
func (auth *Auth) Shutdown(ctx context.Context, server HTTPServerCloser, opts ShutdownOptions) ShutdownReport {
	logger := auth.loggerOrNop()
	report := ShutdownReport{StartedAt: time.Now(), Timeout: opts.Timeout}

	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	report.Phases = append(report.Phases, auth.runShutdownPhase(ctx, logger, ShutdownPhaseHTTP, func(phaseCtx context.Context) error {
		if server == nil {
			return nil
		}
		return server.Shutdown(phaseCtx)
	}))

	report.Phases = append(report.Phases, auth.runShutdownPhase(ctx, logger, ShutdownPhaseCleanup, func(phaseCtx context.Context) error {
		results := auth.DrainBackgroundSystems(phaseCtx)
		var errs []error
		for _, result := range results {
			if result.Err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", result.Name, result.Err))
			}
		}
		return errors.Join(errs...)
	}))

	report.Phases = append(report.Phases, auth.runShutdownPhase(ctx, logger, ShutdownPhasePlugins, func(context.Context) error {
		return auth.ClosePlugins()
	}))

	report.Phases = append(report.Phases, auth.runShutdownPhase(ctx, logger, ShutdownPhaseSystems, func(context.Context) error {
		return auth.CloseSystems()
	}))

	report.FinishedAt = time.Now()

	if report.Complete() {
		logger.Info("shutdown completed",
			"duration", report.FinishedAt.Sub(report.StartedAt).String(),
			"phases", len(report.Phases),
		)
	} else {
		failed := report.FailedPhases()
		names := make([]string, 0, len(failed))
		for _, phase := range failed {
			names = append(names, string(phase.Phase))
		}
		logger.Error("shutdown completed with incomplete phases",
			"duration", report.FinishedAt.Sub(report.StartedAt).String(),
			"failed_phases", names,
		)
	}

	return report
}

// DrainBackgroundSystems stops and waits for the core systems that support
// bounded, cancellation-aware shutdown (the periodic cleanup systems). It is
// the "let the active cleanup round finish or be canceled" stage: each such
// system's CloseWithContext signals its loop, cancels an in-flight round and
// waits within ctx. Systems without that capability are left for the canonical
// CloseSystems stage so every CoreSystem.Close is invoked exactly once by the
// shutdown sequence.
func (auth *Auth) DrainBackgroundSystems(ctx context.Context) []SystemCloseReport {
	if auth == nil {
		return nil
	}

	logger := auth.loggerOrNop()
	var reports []SystemCloseReport

	for _, system := range auth.systems {
		closer, ok := system.(models.SystemWithContext)
		if !ok {
			continue
		}

		started := time.Now()
		err := closer.CloseWithContext(ctx)
		reports = append(reports, SystemCloseReport{
			Name:     system.Name(),
			Duration: time.Since(started),
			Err:      err,
		})

		if err != nil {
			logger.Error("failed to drain background core system", "system", system.Name(), "error", err)
		}
	}

	return reports
}

// CoreSystems returns the registered core systems. It is intended for
// lifecycle tooling and tests that need to inspect background system state.
func (auth *Auth) CoreSystems() []models.CoreSystem {
	if auth == nil {
		return nil
	}
	return auth.systems
}

func (auth *Auth) runShutdownPhase(ctx context.Context, logger models.Logger, phase ShutdownPhase, fn func(context.Context) error) PhaseReport {
	started := time.Now()
	logger.Info("shutdown phase started", "phase", string(phase))

	var err error
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("panic: %v", recovered)
			}
		}()
		err = fn(ctx)
	}()

	report := PhaseReport{
		Phase:    phase,
		Duration: time.Since(started),
		Err:      err,
	}

	if err != nil {
		report.Status = PhaseFailed
		logger.Error("shutdown phase failed",
			"phase", string(phase),
			"duration", report.Duration.String(),
			"error", err,
		)
		return report
	}

	report.Status = PhaseOK
	logger.Info("shutdown phase completed",
		"phase", string(phase),
		"duration", report.Duration.String(),
	)
	return report
}

func (auth *Auth) loggerOrNop() models.Logger {
	if auth != nil && auth.logger != nil {
		return auth.logger
	}
	return nopLogger{}
}

// nopLogger is used only when an Auth was constructed without a logger (for
// example in focused unit tests); production construction always supplies one.
type nopLogger struct{}

func (nopLogger) Debug(string, ...any) {}
func (nopLogger) Info(string, ...any)  {}
func (nopLogger) Warn(string, ...any)  {}
func (nopLogger) Error(string, ...any) {}
