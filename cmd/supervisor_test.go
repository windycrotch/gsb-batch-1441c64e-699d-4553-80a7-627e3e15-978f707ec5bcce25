package main

import (
	"context"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	authula "github.com/Authula/authula"
	internaltests "github.com/Authula/authula/internal/tests"
	"github.com/Authula/authula/models"
)

type fakeSupervisorRuntime struct {
	logger        models.Logger
	report        authula.ShutdownReport
	shutdownCalls atomic.Int32
	serverShuts   atomic.Int32
	eventBus      models.EventBus
	db            bun.IDB
	onShutdown    func(ctx context.Context, server authula.HTTPServerCloser) authula.ShutdownReport
}

func (r *fakeSupervisorRuntime) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
}

func (r *fakeSupervisorRuntime) Logger() models.Logger     { return r.logger }
func (r *fakeSupervisorRuntime) EventBus() models.EventBus { return r.eventBus }
func (r *fakeSupervisorRuntime) DB() bun.IDB               { return r.db }

func (r *fakeSupervisorRuntime) Shutdown(ctx context.Context, server authula.HTTPServerCloser, _ authula.ShutdownOptions) authula.ShutdownReport {
	r.shutdownCalls.Add(1)
	if r.onShutdown != nil {
		return r.onShutdown(ctx, server)
	}
	if server != nil {
		if err := server.Shutdown(ctx); err == nil {
			r.serverShuts.Add(1)
		}
	}
	return r.report
}

func completeShutdownReport() authula.ShutdownReport {
	return authula.ShutdownReport{Phases: []authula.PhaseReport{
		{Phase: authula.ShutdownPhaseHTTP, Status: authula.PhaseOK},
		{Phase: authula.ShutdownPhaseCleanup, Status: authula.PhaseOK},
		{Phase: authula.ShutdownPhasePlugins, Status: authula.PhaseOK},
		{Phase: authula.ShutdownPhaseSystems, Status: authula.PhaseOK},
	}}
}

func incompleteCleanupReport() authula.ShutdownReport {
	return authula.ShutdownReport{Phases: []authula.PhaseReport{
		{Phase: authula.ShutdownPhaseHTTP, Status: authula.PhaseOK},
		{Phase: authula.ShutdownPhaseCleanup, Status: authula.PhaseFailed, Err: context.DeadlineExceeded},
		{Phase: authula.ShutdownPhasePlugins, Status: authula.PhaseOK},
		{Phase: authula.ShutdownPhaseSystems, Status: authula.PhaseOK},
	}}
}

func runSupervisorAsync(t *testing.T, sup *Supervisor) <-chan int {
	t.Helper()
	codeCh := make(chan int, 1)
	go func() { codeCh <- sup.Run(context.Background()) }()
	return codeCh
}

func waitCode(t *testing.T, codeCh <-chan int, timeout time.Duration) int {
	t.Helper()
	select {
	case code := <-codeCh:
		return code
	case <-time.After(timeout):
		t.Fatal("supervisor did not exit within the timeout")
		return -1
	}
}

func TestSupervisor_SignalShutdownReturnsZeroAndReleases(t *testing.T) {
	logger := &internaltests.LevelRecordingLogger{}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM

	rt := &fakeSupervisorRuntime{logger: logger, report: completeShutdownReport()}
	var releases atomic.Int32

	sup := &Supervisor{
		Addr:            "127.0.0.1:0",
		Logger:          logger,
		ShutdownTimeout: time.Second,
		Signals:         signals,
		Restart:         make(chan struct{}),
		NewRuntime:      func() (Runtime, error) { return rt, nil },
		Release:         func(Runtime) { releases.Add(1) },
	}

	code := waitCode(t, runSupervisorAsync(t, sup), 5*time.Second)

	assert.Equal(t, exitOK, code)
	assert.Equal(t, int32(1), rt.shutdownCalls.Load())
	assert.Equal(t, int32(1), rt.serverShuts.Load(), "the real HTTP server passed to Shutdown must be drained")
	assert.Equal(t, int32(1), releases.Load())
	assert.Contains(t, logger.Messages(), "Shutdown signal received")
	assert.Contains(t, logger.Messages(), "Graceful shutdown complete")
}

func TestSupervisor_IncompleteTeardownReturnsNonZero(t *testing.T) {
	logger := &internaltests.LevelRecordingLogger{}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGINT

	rt := &fakeSupervisorRuntime{logger: logger, report: incompleteCleanupReport()}

	sup := &Supervisor{
		Addr:            "127.0.0.1:0",
		Logger:          logger,
		ShutdownTimeout: 80 * time.Millisecond,
		Signals:         signals,
		Restart:         make(chan struct{}),
		NewRuntime:      func() (Runtime, error) { return rt, nil },
		Release:         func(Runtime) {},
	}

	started := time.Now()
	code := waitCode(t, runSupervisorAsync(t, sup), 5*time.Second)
	elapsed := time.Since(started)

	assert.Equal(t, exitShutdownIncomplete, code)
	assert.Less(t, elapsed, 2*time.Second)
	assert.Contains(t, logger.Messages(), "Shutdown did not complete within the configured timeout; exiting with non-zero status")
}

func TestSupervisor_RestartUsesSameTeardownAndBuildsNewGeneration(t *testing.T) {
	logger := &internaltests.LevelRecordingLogger{}
	restart := make(chan struct{}, 1)
	signals := make(chan os.Signal, 1)
	genBuilt := make(chan struct{}, 8)

	var factoryCalls atomic.Int32
	var releaseCalls atomic.Int32
	var mu sync.Mutex
	var runtimes []*fakeSupervisorRuntime

	sup := &Supervisor{
		Addr:            "127.0.0.1:0",
		Logger:          logger,
		ShutdownTimeout: time.Second,
		Signals:         signals,
		Restart:         restart,
		NewRuntime: func() (Runtime, error) {
			factoryCalls.Add(1)
			rt := &fakeSupervisorRuntime{logger: logger, report: completeShutdownReport()}
			mu.Lock()
			runtimes = append(runtimes, rt)
			mu.Unlock()
			genBuilt <- struct{}{}
			return rt, nil
		},
		Release: func(Runtime) { releaseCalls.Add(1) },
	}

	codeCh := runSupervisorAsync(t, sup)

	select {
	case <-genBuilt:
	case <-time.After(5 * time.Second):
		t.Fatal("first generation was not built")
	}

	restart <- struct{}{}

	select {
	case <-genBuilt:
	case <-time.After(5 * time.Second):
		t.Fatal("second generation was not built after restart")
	}

	signals <- syscall.SIGTERM

	code := waitCode(t, codeCh, 5*time.Second)
	assert.Equal(t, exitOK, code)

	assert.Equal(t, int32(2), factoryCalls.Load(), "restart must assemble a fresh runtime")
	assert.Equal(t, int32(2), releaseCalls.Load(), "each generation must be released after shared teardown")

	mu.Lock()
	require.Len(t, runtimes, 2)
	assert.Equal(t, int32(1), runtimes[0].shutdownCalls.Load(), "previous generation must run the shared teardown")
	assert.Equal(t, int32(1), runtimes[1].shutdownCalls.Load(), "final generation must run the shared teardown")
	assert.Equal(t, int32(1), runtimes[0].serverShuts.Load())
	assert.Equal(t, int32(1), runtimes[1].serverShuts.Load())
	mu.Unlock()

	messages := logger.Messages()
	assert.Contains(t, messages, "Restart requested; tearing down current generation")
	assert.Contains(t, messages, "Restart teardown complete; starting a fresh generation")
	assert.Contains(t, messages, "Graceful shutdown complete")
}

func TestSupervisor_TeardownWatchdogBoundsHungShutdown(t *testing.T) {
	logger := &internaltests.LevelRecordingLogger{}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM

	releaseHung := make(chan struct{})
	rt := &fakeSupervisorRuntime{
		logger: logger,
		onShutdown: func(_ context.Context, server authula.HTTPServerCloser) authula.ShutdownReport {
			// The HTTP listener is stopped as in the real sequence, but a
			// later close step ignores cancellation and hangs.
			if server != nil {
				_ = server.Shutdown(context.Background())
			}
			<-releaseHung
			return completeShutdownReport()
		},
	}

	sup := &Supervisor{
		Addr:            "127.0.0.1:0",
		Logger:          logger,
		ShutdownTimeout: 80 * time.Millisecond,
		Signals:         signals,
		Restart:         make(chan struct{}),
		NewRuntime:      func() (Runtime, error) { return rt, nil },
		Release:         func(Runtime) {},
	}

	started := time.Now()
	code := waitCode(t, runSupervisorAsync(t, sup), 5*time.Second)
	elapsed := time.Since(started)

	assert.Equal(t, exitShutdownIncomplete, code)
	assert.Less(t, elapsed, 2*time.Second, "the outer watchdog must bound a hung teardown")
	assert.Contains(t, logger.Messages(), "Shutdown did not complete within the configured timeout; exiting with non-zero status")

	// Release the hung teardown goroutine so it does not outlive the test.
	close(releaseHung)
}

func TestShutdownTimeoutFromEnv(t *testing.T) {
	t.Setenv(envShutdownTimeout, "")
	assert.Equal(t, defaultShutdownTimeout, ShutdownTimeoutFromEnv(nil))

	t.Setenv(envShutdownTimeout, "250ms")
	assert.Equal(t, 250*time.Millisecond, ShutdownTimeoutFromEnv(nil))

	logger := &internaltests.LevelRecordingLogger{}
	t.Setenv(envShutdownTimeout, "not-a-duration")
	assert.Equal(t, defaultShutdownTimeout, ShutdownTimeoutFromEnv(logger))
	assert.Contains(t, logger.Messages(), "Invalid "+envShutdownTimeout+" value; using default")
}
