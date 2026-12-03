package authula

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internaltests "github.com/Authula/authula/internal/tests"
	"github.com/Authula/authula/models"
)

type lifecycleFakeServer struct {
	mu        sync.Mutex
	shutdowns int
	err       error
}

func (s *lifecycleFakeServer) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shutdowns++
	return s.err
}

func (s *lifecycleFakeServer) ShutdownCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shutdowns
}

type lifecycleContextSystem struct {
	name          string
	closeCtxCalls int
	closeCalls    int
	blockUntilCtx bool
	returnErr     error
}

func (s *lifecycleContextSystem) Name() string               { return s.name }
func (s *lifecycleContextSystem) Init(context.Context) error { return nil }
func (s *lifecycleContextSystem) Close() error {
	s.closeCalls++
	return nil
}

func (s *lifecycleContextSystem) CloseWithContext(ctx context.Context) error {
	s.closeCtxCalls++
	if s.blockUntilCtx {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.returnErr
}

func phaseNamesFromRecords(records []internaltests.LogRecord, message string) []string {
	var phases []string
	for _, record := range records {
		if record.Message != message {
			continue
		}
		for i := 0; i+1 < len(record.Args); i += 2 {
			if key, ok := record.Args[i].(string); ok && key == "phase" {
				if value, ok := record.Args[i+1].(string); ok {
					phases = append(phases, value)
				}
			}
		}
	}
	return phases
}

func TestAuthShutdown_RunsPhasesInContractOrder(t *testing.T) {
	t.Parallel()

	logger := &internaltests.LevelRecordingLogger{}
	registry := &fakeAuthPluginRegistry{}
	plainSystem := &fakeAuthSystem{name: "plain-system"}
	contextSystem := &lifecycleContextSystem{name: "bounded-cleanup"}
	server := &lifecycleFakeServer{}

	auth := &Auth{
		logger:         logger,
		PluginRegistry: registry,
		systems:        []models.CoreSystem{plainSystem, contextSystem},
	}

	report := auth.Shutdown(context.Background(), server, ShutdownOptions{Timeout: 5 * time.Second})

	require.True(t, report.Complete(), "report: %+v", report.FailedPhases())
	assert.Empty(t, report.FailedPhases())

	wantOrder := []string{
		string(ShutdownPhaseHTTP),
		string(ShutdownPhaseCleanup),
		string(ShutdownPhasePlugins),
		string(ShutdownPhaseSystems),
	}
	assert.Equal(t, wantOrder, phaseNamesFromRecords(logger.Records(), "shutdown phase started"))
	assert.Equal(t, wantOrder, phaseNamesFromRecords(logger.Records(), "shutdown phase completed"))

	assert.Equal(t, 1, server.ShutdownCalls(), "HTTP server must be shut down exactly once")
	assert.Equal(t, 1, registry.closeAllCalls, "plugins must be closed once")
	assert.Equal(t, 1, plainSystem.closeCalls, "non-context systems are closed by the canonical systems phase")
	assert.Equal(t, 1, contextSystem.closeCtxCalls, "bounded systems are drained in the cleanup phase")
	assert.Equal(t, 1, contextSystem.closeCalls, "the canonical Close is still invoked for the context system (idempotent implementations tolerate this)")

	messages := logger.Messages()
	assert.Contains(t, messages, "shutdown completed")
}

func TestAuthShutdown_TimeoutMarksReportIncomplete(t *testing.T) {
	t.Parallel()

	logger := &internaltests.LevelRecordingLogger{}
	registry := &fakeAuthPluginRegistry{}
	stuck := &lifecycleContextSystem{name: "stuck-cleanup", blockUntilCtx: true}
	server := &lifecycleFakeServer{}

	auth := &Auth{
		logger:         logger,
		PluginRegistry: registry,
		systems:        []models.CoreSystem{stuck},
	}

	started := time.Now()
	report := auth.Shutdown(context.Background(), server, ShutdownOptions{Timeout: 80 * time.Millisecond})
	elapsed := time.Since(started)

	assert.False(t, report.Complete())
	require.Len(t, report.FailedPhases(), 1)
	assert.Equal(t, ShutdownPhaseCleanup, report.FailedPhases()[0].Phase)
	assert.ErrorIs(t, report.FailedPhases()[0].Err, context.DeadlineExceeded)
	assert.Less(t, elapsed, 2*time.Second, "shutdown must return promptly after the budget expires")

	// Later phases still run so plugins and the canonical systems close are
	// attempted even when cleanup drain times out.
	assert.Equal(t, 1, registry.closeAllCalls)
	assert.Equal(t, 1, stuck.closeCalls)

	assert.Contains(t, logger.Messages(), "shutdown completed with incomplete phases")
	assert.Contains(t, phaseNamesFromRecords(logger.Records(), "shutdown phase failed"), string(ShutdownPhaseCleanup))
}

func TestAuthShutdown_HTTPErrorStillRunsRemainingPhases(t *testing.T) {
	t.Parallel()

	logger := &internaltests.LevelRecordingLogger{}
	registry := &fakeAuthPluginRegistry{}
	server := &lifecycleFakeServer{err: context.DeadlineExceeded}

	auth := &Auth{logger: logger, PluginRegistry: registry}

	report := auth.Shutdown(context.Background(), server, ShutdownOptions{Timeout: time.Second})

	assert.False(t, report.Complete())
	require.Len(t, report.FailedPhases(), 1)
	assert.Equal(t, ShutdownPhaseHTTP, report.FailedPhases()[0].Phase)
	assert.Equal(t, 1, registry.closeAllCalls, "plugins are still closed after an HTTP shutdown error")
}

// TestAuthShutdown_SQLiteCleanupLifecycle is the acceptance scenario from the
// task: a real SQLite database and the in-memory gochannel event bus back the
// two cleanup systems. Expired sessions and verifications are deleted by the
// running rounds; the ordered shutdown then drains the loops, and the counts
// before/after prove the cleanup and teardown semantics.
func TestAuthShutdown_SQLiteCleanupLifecycle(t *testing.T) {
	t.Parallel()

	logger := &internaltests.LevelRecordingLogger{}
	cfg := newAuthTestConfig(t)
	cfg.Logger.Logger = logger
	cfg.Session.AutoCleanup = true
	cfg.Session.CleanupInterval = 20 * time.Millisecond
	cfg.Session.MaxSessionsPerUser = 0
	cfg.Verification.AutoCleanup = true
	cfg.Verification.CleanupInterval = 20 * time.Millisecond

	db := internaltests.NewSQLiteIntegrationDB(t)

	auth := New(&AuthConfig{
		Config: cfg,
		DB:     db,
	})
	t.Cleanup(func() { _ = auth.EventBus().Close() })
	require.NotNil(t, auth.EventBus(), "the in-memory event bus must be assembled")

	ctx := context.Background()
	now := time.Now().UTC()

	_, err := db.NewInsert().Model(&models.User{
		ID:       "user-acceptance",
		Name:     "Acceptance User",
		Email:    "acceptance@example.com",
		Metadata: map[string]any{},
	}).Exec(ctx)
	require.NoError(t, err)

	expiredSessions := []*models.Session{
		{ID: "sess-exp-1", UserID: "user-acceptance", Token: "token-sess-exp-1", ExpiresAt: now.Add(-time.Hour)},
		{ID: "sess-exp-2", UserID: "user-acceptance", Token: "token-sess-exp-2", ExpiresAt: now.Add(-2 * time.Hour)},
		{ID: "sess-exp-3", UserID: "user-acceptance", Token: "token-sess-exp-3", ExpiresAt: now.Add(-30 * time.Minute)},
	}
	freshSession := &models.Session{
		ID: "sess-fresh-1", UserID: "user-acceptance", Token: "token-sess-fresh-1", ExpiresAt: now.Add(time.Hour),
	}
	allSessions := append(expiredSessions, freshSession)
	_, err = db.NewInsert().Model(&allSessions).Exec(ctx)
	require.NoError(t, err)

	expiredVerifications := []*models.Verification{
		{ID: "ver-exp-1", UserID: ptrString("user-acceptance"), Identifier: "a@example.com", Token: "token-ver-exp-1", Type: models.TypeEmailVerification, ExpiresAt: now.Add(-time.Hour)},
		{ID: "ver-exp-2", UserID: ptrString("user-acceptance"), Identifier: "b@example.com", Token: "token-ver-exp-2", Type: models.TypePasswordResetRequest, ExpiresAt: now.Add(-time.Hour)},
	}
	freshVerification := &models.Verification{
		ID: "ver-fresh-1", UserID: ptrString("user-acceptance"), Identifier: "c@example.com", Token: "token-ver-fresh-1", Type: models.TypeEmailVerification, ExpiresAt: now.Add(time.Hour),
	}
	allVerifications := append(expiredVerifications, freshVerification)
	_, err = db.NewInsert().Model(&allVerifications).Exec(ctx)
	require.NoError(t, err)

	countExpiredSessions := func() int64 {
		count, err := db.NewSelect().Model(&models.Session{}).Where("expires_at < ?", time.Now().UTC()).Count(ctx)
		require.NoError(t, err)
		return int64(count)
	}
	countExpiredVerifications := func() int64 {
		count, err := db.NewSelect().Model(&models.Verification{}).Where("expires_at < ?", time.Now().UTC()).Count(ctx)
		require.NoError(t, err)
		return int64(count)
	}
	countAllSessions := func() int64 {
		count, err := db.NewSelect().Model(&models.Session{}).Count(ctx)
		require.NoError(t, err)
		return int64(count)
	}
	countAllVerifications := func() int64 {
		count, err := db.NewSelect().Model(&models.Verification{}).Count(ctx)
		require.NoError(t, err)
		return int64(count)
	}

	assert.Equal(t, int64(3), countExpiredSessions(), "seeded expired sessions before cleanup")
	assert.Equal(t, int64(2), countExpiredVerifications(), "seeded expired verifications before cleanup")

	// The running rounds must delete the expired rows while the process is up.
	require.Eventually(t, func() bool {
		return countExpiredSessions() == 0 && countExpiredVerifications() == 0
	}, 5*time.Second, 20*time.Millisecond, "cleanup rounds did not remove all expired records")

	assert.Equal(t, int64(1), countAllSessions(), "fresh session must survive cleanup")
	assert.Equal(t, int64(1), countAllVerifications(), "fresh verification must survive cleanup")

	messages := logger.Messages()
	assert.Contains(t, messages, "session cleanup round completed")
	assert.Contains(t, messages, "verification cleanup round completed")

	// The ordered shared shutdown drains the loops and closes everything.
	report := auth.Shutdown(context.Background(), &lifecycleFakeServer{}, ShutdownOptions{Timeout: 5 * time.Second})
	require.True(t, report.Complete(), "shutdown report: %+v", report.FailedPhases())

	for _, system := range auth.CoreSystems() {
		done, ok := system.(interface{ Done() <-chan struct{} })
		require.True(t, ok, "cleanup system %s must expose Done", system.Name())
		select {
		case <-done.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("cleanup system %s loop did not stop during shutdown", system.Name())
		}
	}

	// Counts are unchanged by teardown and the fresh records remain.
	assert.Equal(t, int64(0), countExpiredSessions())
	assert.Equal(t, int64(0), countExpiredVerifications())
	assert.Equal(t, int64(1), countAllSessions())
	assert.Equal(t, int64(1), countAllVerifications())

	// Phase order in the captured logs.
	started := phaseNamesFromRecords(logger.Records(), "shutdown phase started")
	assert.Equal(t, []string{
		string(ShutdownPhaseHTTP),
		string(ShutdownPhaseCleanup),
		string(ShutdownPhasePlugins),
		string(ShutdownPhaseSystems),
	}, started)

	// No cleanup step may log a failure for the healthy SQLite scenario.
	for _, record := range logger.Records() {
		if record.Level == "error" {
			assert.NotContains(t, record.Message, "cleanup failed")
			assert.NotContains(t, record.Message, "cleanup")
		}
	}
}

func ptrString(value string) *string {
	return &value
}
