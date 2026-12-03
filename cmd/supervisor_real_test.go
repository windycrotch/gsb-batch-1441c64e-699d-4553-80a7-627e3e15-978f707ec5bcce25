package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	_ "modernc.org/sqlite"

	authula "github.com/Authula/authula"
	"github.com/Authula/authula/config"
	"github.com/Authula/authula/events"
	"github.com/Authula/authula/internal/sqlitedsn"
	internaltests "github.com/Authula/authula/internal/tests"
	"github.com/Authula/authula/models"
)

// TestSupervisor_RealRuntimeRestartIsolation drives the production assembly
// path (config -> authula.New -> SQLite + gochannel bus + cleanup systems)
// through a restart and then a signal shutdown. It proves that both paths use
// the same ordered teardown, that the previous generation's cleanup loops are
// stopped, and that record counts survive the restart.
func TestSupervisor_RealRuntimeRestartIsolation(t *testing.T) {
	logger := &internaltests.LevelRecordingLogger{}
	dbPath := filepath.Join(t.TempDir(), "authula-restart.db")

	cfg := config.NewDefaultConfig()
	cfg.Logger.Logger = logger
	cfg.Database = models.DatabaseConfig{Provider: "sqlite", URL: dbPath}
	cfg.Session.AutoCleanup = true
	cfg.Session.CleanupInterval = 10 * time.Millisecond
	cfg.Session.MaxSessionsPerUser = 0
	cfg.Verification.AutoCleanup = true
	cfg.Verification.CleanupInterval = 10 * time.Millisecond
	cfg.EventBus = models.EventBusConfig{
		Provider:  events.ProviderGoChannel,
		GoChannel: &models.GoChannelConfig{BufferSize: 100},
	}

	restart := make(chan struct{}, 1)
	signals := make(chan os.Signal, 1)
	genBuilt := make(chan struct{}, 8)

	var generations []*authula.Auth
	factory := func() (Runtime, error) {
		auth := authula.New(&authula.AuthConfig{Config: cfg})
		generations = append(generations, auth)
		if len(generations) == 1 {
			seedRestartAcceptanceData(t, auth.DB())
		}
		genBuilt <- struct{}{}
		return auth, nil
	}

	sup := &Supervisor{
		Addr:            "127.0.0.1:0",
		Logger:          logger,
		ShutdownTimeout: 5 * time.Second,
		Signals:         signals,
		Restart:         restart,
		NewRuntime:      factory,
		Release:         ReleaseRuntimeResources,
	}

	codeCh := runSupervisorAsync(t, sup)

	select {
	case <-genBuilt:
	case <-time.After(15 * time.Second):
		t.Fatal("first generation was not assembled")
	}
	require.Len(t, generations, 1)

	firstDB := generations[0].DB()
	require.Eventually(t, func() bool {
		return countRestartRows(t, firstDB, &models.Session{}, "expires_at < ?", time.Now().UTC()) == 0 &&
			countRestartRows(t, firstDB, &models.Verification{}, "expires_at < ?", time.Now().UTC()) == 0
	}, 5*time.Second, 20*time.Millisecond, "first generation cleanup did not remove expired rows")

	assert.Equal(t, int64(1), countRestartRows(t, firstDB, &models.Session{}, ""))
	assert.Equal(t, int64(1), countRestartRows(t, firstDB, &models.Verification{}, ""))

	// Trigger the shared restart path.
	restart <- struct{}{}

	select {
	case <-genBuilt:
	case <-time.After(15 * time.Second):
		t.Fatal("second generation was not assembled after restart")
	}
	require.Len(t, generations, 2)

	// Let the new generation run a few cleanup rounds against the same file DB.
	time.Sleep(200 * time.Millisecond)

	// The previous generation's cleanup loops must be fully stopped.
	for _, system := range generations[0].CoreSystems() {
		done, ok := system.(interface{ Done() <-chan struct{} })
		require.True(t, ok)
		select {
		case <-done.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("previous generation system %s loop survived restart", system.Name())
		}
	}

	// Final signal shutdown of generation two.
	signals <- syscall.SIGTERM
	code := waitCode(t, codeCh, 15*time.Second)
	assert.Equal(t, exitOK, code)

	for _, system := range generations[1].CoreSystems() {
		done, ok := system.(interface{ Done() <-chan struct{} })
		require.True(t, ok)
		select {
		case <-done.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("final generation system %s loop did not stop", system.Name())
		}
	}

	// Open a fresh connection to verify persisted counts after both releases.
	sqlDB, err := sql.Open("sqlite", sqlitedsn.Build(dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	countDB := bun.NewDB(sqlDB, sqlitedialect.New())

	assert.Equal(t, int64(0), countRestartRows(t, countDB, &models.Session{}, "expires_at < ?", time.Now().UTC()))
	assert.Equal(t, int64(0), countRestartRows(t, countDB, &models.Verification{}, "expires_at < ?", time.Now().UTC()))
	assert.Equal(t, int64(1), countRestartRows(t, countDB, &models.Session{}, ""))
	assert.Equal(t, int64(1), countRestartRows(t, countDB, &models.Verification{}, ""))

	// Both teardowns must emit the same ordered phase sequence.
	var startedPhases []string
	for _, record := range logger.Records() {
		if record.Message != "shutdown phase started" {
			continue
		}
		for i := 0; i+1 < len(record.Args); i += 2 {
			if key, ok := record.Args[i].(string); ok && key == "phase" {
				if value, ok := record.Args[i+1].(string); ok {
					startedPhases = append(startedPhases, value)
				}
			}
		}
	}
	wantOrder := []string{
		string(authula.ShutdownPhaseHTTP),
		string(authula.ShutdownPhaseCleanup),
		string(authula.ShutdownPhasePlugins),
		string(authula.ShutdownPhaseSystems),
	}
	require.Len(t, startedPhases, 8, "expected one full phase sequence per generation, got %v", startedPhases)
	assert.Equal(t, wantOrder, startedPhases[:4], "restart teardown phase order")
	assert.Equal(t, wantOrder, startedPhases[4:], "signal teardown phase order")

	for _, record := range logger.Records() {
		if record.Level == "error" {
			assert.NotContains(t, record.Message, "cleanup failed")
			assert.NotContains(t, record.Message, "shutdown phase failed")
			assert.NotContains(t, record.Message, "did not complete within the configured timeout")
		}
	}
}

func seedRestartAcceptanceData(t *testing.T, db bun.IDB) {
	t.Helper()

	ctx := context.Background()
	now := time.Now().UTC()

	_, err := db.NewInsert().Model(&models.User{
		ID:       "user-restart-acceptance",
		Name:     "Restart Acceptance",
		Email:    "restart-acceptance@example.com",
		Metadata: map[string]any{},
	}).Exec(ctx)
	require.NoError(t, err)

	sessions := []*models.Session{
		{ID: "rsess-exp-1", UserID: "user-restart-acceptance", Token: "rsess-token-exp-1", ExpiresAt: now.Add(-time.Hour)},
		{ID: "rsess-fresh-1", UserID: "user-restart-acceptance", Token: "rsess-token-fresh-1", ExpiresAt: now.Add(time.Hour)},
	}
	_, err = db.NewInsert().Model(&sessions).Exec(ctx)
	require.NoError(t, err)

	verifications := []*models.Verification{
		{ID: "rver-exp-1", UserID: strPtr("user-restart-acceptance"), Identifier: "r1@example.com", Token: "rver-token-exp-1", Type: models.TypeEmailVerification, ExpiresAt: now.Add(-time.Hour)},
		{ID: "rver-fresh-1", UserID: strPtr("user-restart-acceptance"), Identifier: "r2@example.com", Token: "rver-token-fresh-1", Type: models.TypeEmailVerification, ExpiresAt: now.Add(time.Hour)},
	}
	_, err = db.NewInsert().Model(&verifications).Exec(ctx)
	require.NoError(t, err)
}

func countRestartRows(t *testing.T, db bun.IDB, model any, where string, args ...any) int64 {
	t.Helper()

	query := db.NewSelect().Model(model)
	if where != "" {
		query = query.Where(where, args...)
	}
	count, err := query.Count(context.Background())
	require.NoError(t, err)
	return int64(count)
}

func strPtr(value string) *string {
	return &value
}
