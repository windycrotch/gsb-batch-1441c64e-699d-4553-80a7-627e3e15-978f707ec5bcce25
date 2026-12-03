package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/uptrace/bun"

	authula "github.com/Authula/authula"
	"github.com/Authula/authula/cmd/shared/configloader"
	"github.com/Authula/authula/env"
	"github.com/Authula/authula/internal/bootstrap"
	"github.com/Authula/authula/models"
)

// Exit codes returned by the standalone process. A failed or timed-out
// teardown exits non-zero so supervisors and operators can detect that the
// process did not finish its lifecycle.
const (
	exitOK                 = 0
	exitShutdownIncomplete = 1
	exitRuntimeFailure     = 1
	defaultShutdownTimeout = 15 * time.Second
	envShutdownTimeout     = "AUTHULA_SHUTDOWN_TIMEOUT"
)

// Run Authula with plugins built from config file.
//
// The standalone command is a thin process wrapper around the same composition
// root used by embedders. Signal-driven shutdown and the restart loop both go
// through Supervisor, which runs the ordered, bounded lifecycle implemented in
// authula.Auth.Shutdown.
func main() {
	env.LoadEnvConfig()

	config, configExists := loadConfig()

	logger := authula.InitLogger(config)
	if !configExists {
		logger.Debug("No config file found, continuing", "path", env.GetEnv(env.EnvConfigPath, "config.toml"))
	}

	// Route Auth's internal logs through the same fan-out/handler so the
	// supervisor and the composition root emit one coherent log stream.
	config.Logger.Logger = logger

	shutdownTimeout := ShutdownTimeoutFromEnv(logger)

	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, syscall.SIGINT, syscall.SIGTERM)

	// restartChan is the in-process restart request slot. The restart branch
	// shares the signal branch's teardown semantics; each restart builds a
	// fresh Authula generation so the previous cleanup loops are gone.
	restartChan := make(chan struct{})

	port := env.GetEnv(env.EnvPort, "8080")

	supervisor := &Supervisor{
		Addr:            ":" + port,
		Logger:          logger,
		ShutdownTimeout: shutdownTimeout,
		Signals:         signalChan,
		Restart:         restartChan,
		NewRuntime: func() (Runtime, error) {
			pluginsList := bootstrap.BuildPluginsFromConfig(config)
			return authula.New(&authula.AuthConfig{
				Config:  config,
				Plugins: pluginsList,
			}), nil
		},
		Release: ReleaseRuntimeResources,
	}

	os.Exit(supervisor.Run(context.Background()))
}

// loadConfig loads configuration with proper precedence:
func loadConfig() (*models.Config, bool) {
	configPath := env.GetEnv(env.EnvConfigPath, "config.toml")

	config, exists, err := configloader.Load(configPath)
	if err != nil {
		panic(err)
	}

	return config, exists
}

// Runtime is the Authula surface one server generation drives. *authula.Auth
// satisfies it.
type Runtime interface {
	Handler() http.Handler
	Logger() models.Logger
	Shutdown(ctx context.Context, server authula.HTTPServerCloser, opts authula.ShutdownOptions) authula.ShutdownReport
	EventBus() models.EventBus
	DB() bun.IDB
}

// RuntimeFactory assembles one fresh Authula generation: config, plugins,
// core services and the background cleanup systems with their own loops.
type RuntimeFactory func() (Runtime, error)

// ReleaseFunc releases resources owned by a generation after the ordered
// lifecycle phases ran (event bus, database pools).
type ReleaseFunc func(Runtime)

// Supervisor runs Authula generations until a process signal or a restart
// request. Both termination paths invoke the same ordered teardown; a restart
// then builds a brand-new runtime, so no cleanup loop from the previous
// generation can survive.
type Supervisor struct {
	// Addr is the TCP address the HTTP server listens on (e.g. ":8080" or
	// "127.0.0.1:0" in tests).
	Addr string
	// Logger receives supervisor-level lifecycle logs.
	Logger models.Logger
	// ShutdownTimeout is the total budget for one teardown sequence. Zero
	// falls back to defaultShutdownTimeout.
	ShutdownTimeout time.Duration
	// Signals delivers process termination signals.
	Signals <-chan os.Signal
	// Restart delivers restart requests.
	Restart <-chan struct{}
	// NewRuntime builds a generation.
	NewRuntime RuntimeFactory
	// Release optionally closes event bus and database resources after
	// teardown.
	Release ReleaseFunc

	listen func(network, addr string) (net.Listener, error)
}

// Run executes the generation loop and returns the process exit code.
func (s *Supervisor) Run(ctx context.Context) int {
	logger := s.Logger
	if logger == nil {
		logger = authula.InitLogger(&models.Config{})
	}

	timeout := s.ShutdownTimeout
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}
	s.ShutdownTimeout = timeout

	listen := s.listen
	if listen == nil {
		listen = net.Listen
	}

	for generation := 1; ; generation++ {
		runtime, err := s.NewRuntime()
		if err != nil {
			logger.Error("failed to assemble Authula runtime", "generation", generation, "error", err)
			return exitRuntimeFailure
		}
		if runtime == nil {
			logger.Error("runtime factory returned a nil runtime", "generation", generation)
			return exitRuntimeFailure
		}

		listener, err := listen("tcp", s.Addr)
		if err != nil {
			logger.Error("failed to bind HTTP listener", "addr", s.Addr, "error", err)
			s.teardown(ctx, runtime, nil, timeout)
			s.release(runtime)
			return exitRuntimeFailure
		}

		server := &http.Server{Handler: runtime.Handler()}
		serverErrors := make(chan error, 1)
		go func() {
			logger.Info("Starting Authula standalone server",
				"generation", generation,
				"addr", listener.Addr().String(),
			)
			serverErrors <- server.Serve(listener)
		}()

		select {
		case err := <-serverErrors:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("HTTP server failed", "generation", generation, "error", err)
				report := s.teardown(ctx, runtime, server, timeout)
				s.release(runtime)
				if !report.Complete() {
					s.logIncomplete(logger, report, timeout)
					return exitShutdownIncomplete
				}
				return exitRuntimeFailure
			}

			logger.Warn("HTTP server stopped without a shutdown request", "generation", generation)
			report := s.teardown(ctx, runtime, server, timeout)
			s.release(runtime)
			if !report.Complete() {
				s.logIncomplete(logger, report, timeout)
				return exitShutdownIncomplete
			}
			return exitOK

		case <-s.Restart:
			logger.Info("Restart requested; tearing down current generation", "generation", generation)
			report := s.teardown(ctx, runtime, server, timeout)
			s.release(runtime)

			if !report.Complete() {
				s.logIncomplete(logger, report, timeout)
				logger.Error("Restart aborted: previous generation did not finish teardown",
					"generation", generation,
				)
				return exitShutdownIncomplete
			}

			logger.Info("Restart teardown complete; starting a fresh generation", "generation", generation)
			continue

		case sig := <-s.Signals:
			logger.Info("Shutdown signal received", "signal", sig.String(), "generation", generation)
			report := s.teardown(ctx, runtime, server, timeout)
			s.release(runtime)

			if !report.Complete() {
				s.logIncomplete(logger, report, timeout)
				return exitShutdownIncomplete
			}

			logger.Info("Graceful shutdown complete", "generations", generation)
			return exitOK

		case <-ctx.Done():
			logger.Info("Supervisor context canceled; shutting down", "generation", generation, "error", ctx.Err())
			report := s.teardown(ctx, runtime, server, timeout)
			s.release(runtime)
			if !report.Complete() {
				s.logIncomplete(logger, report, timeout)
				return exitShutdownIncomplete
			}
			return exitOK
		}
	}
}

// teardown runs the shared ordered lifecycle with a bounded budget. The same
// function backs the signal and restart branches. The budget ctx is passed to
// Auth.Shutdown for the context-aware HTTP and cleanup phases; an outer
// watchdog additionally guarantees that a synchronous plugin/system Close that
// ignores cancellation cannot hang the process past the budget. On watchdog
// expiry the returned report is incomplete and the caller exits non-zero (the
// still-running teardown goroutine is reclaimed when the process exits).
func (s *Supervisor) teardown(parent context.Context, runtime Runtime, server authula.HTTPServerCloser, timeout time.Duration) authula.ShutdownReport {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	done := make(chan authula.ShutdownReport, 1)
	go func() {
		done <- runtime.Shutdown(ctx, server, authula.ShutdownOptions{})
	}()

	select {
	case report := <-done:
		return report
	case <-ctx.Done():
		return authula.ShutdownReport{
			StartedAt: time.Now(),
			Timeout:   timeout,
			Phases: []authula.PhaseReport{{
				Phase:  authula.ShutdownPhase("shutdown-budget"),
				Status: authula.PhaseFailed,
				Err:    ctx.Err(),
			}},
		}
	}
}

func (s *Supervisor) release(runtime Runtime) {
	if s.Release != nil {
		s.Release(runtime)
		return
	}
	ReleaseRuntimeResources(runtime)
}

// ReleaseRuntimeResources closes the event bus and database pool owned by a
// generation. It is best-effort: the lifecycle phases have already drained the
// work that depends on them.
func ReleaseRuntimeResources(runtime Runtime) {
	if runtime == nil {
		return
	}

	if bus := runtime.EventBus(); bus != nil {
		_ = bus.Close()
	}

	if db := runtime.DB(); db != nil {
		if closer, ok := db.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}
}

func (s *Supervisor) logIncomplete(logger models.Logger, report authula.ShutdownReport, timeout time.Duration) {
	failed := report.FailedPhases()
	names := make([]string, 0, len(failed))
	for _, phase := range failed {
		names = append(names, string(phase.Phase))
	}

	logger.Error("Shutdown did not complete within the configured timeout; exiting with non-zero status",
		"timeout", timeout.String(),
		"failed_phases", names,
	)
}

// ShutdownTimeoutFromEnv reads AUTHULA_SHUTDOWN_TIMEOUT as a Go duration. An
// empty value uses the default; an invalid or non-positive value logs a
// warning and falls back to the default so a bad operator configuration cannot
// hang the process.
func ShutdownTimeoutFromEnv(logger models.Logger) time.Duration {
	raw := os.Getenv(envShutdownTimeout)
	if raw == "" {
		return defaultShutdownTimeout
	}

	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		if logger != nil {
			logger.Warn("Invalid "+envShutdownTimeout+" value; using default",
				"value", raw,
				"default", defaultShutdownTimeout.String(),
				"error", err,
			)
		}
		return defaultShutdownTimeout
	}

	return parsed
}
