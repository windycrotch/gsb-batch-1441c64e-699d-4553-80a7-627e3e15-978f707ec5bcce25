package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	_ "modernc.org/sqlite"

	"github.com/Authula/authula/internal/migrationmanager"
	"github.com/Authula/authula/internal/sqlitedsn"
	internaltests "github.com/Authula/authula/internal/tests"
	"github.com/Authula/authula/migrations"
	"github.com/Authula/authula/models"
)

// acceptanceOutput is a thread-safe capture of the child process output.
type acceptanceOutput struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *acceptanceOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *acceptanceOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// TestProcessAcceptance_SQLiteLifecycle builds the real standalone binary,
// seeds a local SQLite database with expired and fresh sessions/verifications,
// starts the process with the in-memory gochannel event bus, delivers a real
// termination signal and verifies:
//   - the process exits with code 0 on the graceful path,
//   - log lines show the shutdown phases in the contracted order,
//   - expired records were removed while fresh records survive.
func TestProcessAcceptance_SQLiteLifecycle(t *testing.T) {
	repoRoot := repoRootForTest(t)
	runDir := t.TempDir()

	binPath := filepath.Join(runDir, "authula-acceptance-bin")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	buildAcceptanceBinary(t, repoRoot, binPath)

	dbPath := filepath.Join(runDir, "acceptance.db")
	seedAcceptanceSQLite(t, dbPath)

	configPath := filepath.Join(runDir, "config.toml")
	writeAcceptanceConfig(t, configPath)

	port := freeAcceptancePort(t)

	out := &acceptanceOutput{}
	cmd := exec.Command(binPath)
	cmd.Dir = runDir
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.SysProcAttr = acceptanceSysProcAttr()
	cmd.Env = filterEnv(os.Environ(), "AUTHULA_DATABASE_URL=")
	cmd.Env = append(cmd.Env,
		"AUTHULA_CONFIG_PATH="+configPath,
		"PORT="+strconv.Itoa(port),
		"AUTHULA_SHUTDOWN_TIMEOUT=8s",
		"GO_ENV=acceptance",
	)

	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	require.NoError(t, cmd.Start())

	require.Eventually(t, func() bool {
		return strings.Contains(out.String(), "Starting Authula standalone server")
	}, 30*time.Second, 100*time.Millisecond, "binary did not start:\n%s", out.String())

	// Observe cleanup completing while the process is alive, so the signal is
	// delivered between rounds rather than racing a mid-delete round.
	verifySQLDB, err := sql.Open("sqlite", sqlitedsn.Build(dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = verifySQLDB.Close() })
	verifyDB := bun.NewDB(verifySQLDB, sqlitedialect.New())

	require.Eventually(t, func() bool {
		return acceptanceCount(t, verifyDB, &models.Session{}, "expires_at < ?", time.Now().UTC()) == 0 &&
			acceptanceCount(t, verifyDB, &models.Verification{}, "expires_at < ?", time.Now().UTC()) == 0
	}, 10*time.Second, 100*time.Millisecond, "cleanup did not remove expired rows before signal:\n%s", out.String())

	t.Logf("seeded counts: 4 sessions (3 expired), 3 verifications (2 expired); " +
		"pre-signal expired counts reached zero")

	if err := sendAcceptanceSignal(t, cmd); err != nil {
		t.Skipf("cannot deliver a termination signal to the child in this environment: %v\noutput:\n%s", err, out.String())
	}

	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()

	select {
	case err := <-waitErr:
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				t.Fatalf("process exited with non-zero code %d:\n%s", exitErr.ExitCode(), out.String())
			}
			t.Fatalf("process wait failed: %v\noutput:\n%s", err, out.String())
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("process did not exit after signal within 20s:\n%s", out.String())
	}

	require.NotNil(t, cmd.ProcessState)
	assert.Equal(t, 0, cmd.ProcessState.ExitCode(), "graceful shutdown must exit zero:\n%s", out.String())

	output := out.String()
	cleanOutput := stripANSI(output)
	assertAcceptancePhaseOrder(t, cleanOutput)
	assert.NotContains(t, cleanOutput, "session expired cleanup failed")
	assert.NotContains(t, cleanOutput, "Verification expired cleanup failed")
	assert.NotContains(t, cleanOutput, "shutdown phase failed")
	assert.NotContains(t, cleanOutput, "did not complete within the configured timeout")

	// Final persistence check through a fresh read connection.
	assert.Equal(t, int64(0), acceptanceCount(t, verifyDB, &models.Session{}, "expires_at < ?", time.Now().UTC()))
	assert.Equal(t, int64(0), acceptanceCount(t, verifyDB, &models.Verification{}, "expires_at < ?", time.Now().UTC()))
	assert.Equal(t, int64(1), acceptanceCount(t, verifyDB, &models.Session{}, ""), "fresh session must survive")
	assert.Equal(t, int64(1), acceptanceCount(t, verifyDB, &models.Verification{}, ""), "fresh verification must survive")
}

func assertAcceptancePhaseOrder(t *testing.T, output string) {
	t.Helper()

	tokens := []string{
		"Shutdown signal received",
		"phase=http-stop",
		"phase=cleanup-drain",
		"phase=plugins-close",
		"phase=systems-close",
		"Graceful shutdown complete",
	}

	positions := make([]int, 0, len(tokens))
	for _, token := range tokens {
		pos := strings.Index(output, token)
		require.NotEqual(t, -1, pos, "log output missing %q\noutput:\n%s", token, output)
		positions = append(positions, pos)
	}

	for i := 1; i < len(positions); i++ {
		assert.Less(t, positions[i-1], positions[i],
			"phase order violated: %q appeared before %q\noutput:\n%s", tokens[i-1], tokens[i], output)
	}
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

// stripANSI removes terminal color/formatting sequences so log assertions can
// match key=value pairs even when the tint handler emits colors to a pipe.
func stripANSI(value string) string {
	return ansiEscape.ReplaceAllString(value, "")
}

func buildAcceptanceBinary(t *testing.T, repoRoot, binPath string) {
	t.Helper()

	buildCmd := exec.Command("go", "build", "-o", binPath, "./cmd")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var buildOut strings.Builder
	buildCmd.Stdout = &buildOut
	buildCmd.Stderr = &buildOut
	if err := buildCmd.Run(); err != nil {
		t.Fatalf("failed to build acceptance binary: %v\n%s", err, buildOut.String())
	}
}

func repoRootForTest(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Clean(filepath.Join(filepath.Dir(filename), ".."))
}

func writeAcceptanceConfig(t *testing.T, configPath string) {
	t.Helper()

	config := strings.Join([]string{
		`app_name = "authula-acceptance"`,
		``,
		`[database]`,
		`provider = "sqlite"`,
		`url = "acceptance.db"`,
		``,
		`[logger]`,
		`level = "info"`,
		``,
		`[session]`,
		`auto_cleanup = true`,
		`cleanup_interval = "100ms"`,
		`max_sessions_per_user = 0`,
		``,
		`[verification]`,
		`auto_cleanup = true`,
		`cleanup_interval = "100ms"`,
		``,
		`[event_bus]`,
		`provider = "gochannel"`,
		``,
	}, "\n")

	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o644))
}

func seedAcceptanceSQLite(t *testing.T, dbPath string) {
	t.Helper()

	sqlDB, err := sql.Open("sqlite", sqlitedsn.Build(dbPath))
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	db := bun.NewDB(sqlDB, sqlitedialect.New())
	logger := &internaltests.MockLogger{}
	migrator, err := migrations.NewMigrator(db, logger)
	require.NoError(t, err)
	require.NoError(t, migrationmanager.NewManager(migrator).RunCore(context.Background(), "sqlite"))

	ctx := context.Background()
	now := time.Now().UTC()

	_, err = db.NewInsert().Model(&models.User{
		ID:       "user-process-acceptance",
		Name:     "Process Acceptance",
		Email:    "process-acceptance@example.com",
		Metadata: map[string]any{},
	}).Exec(ctx)
	require.NoError(t, err)

	sessions := []*models.Session{
		{ID: "psess-exp-1", UserID: "user-process-acceptance", Token: "psess-token-exp-1", ExpiresAt: now.Add(-time.Hour)},
		{ID: "psess-exp-2", UserID: "user-process-acceptance", Token: "psess-token-exp-2", ExpiresAt: now.Add(-2 * time.Hour)},
		{ID: "psess-exp-3", UserID: "user-process-acceptance", Token: "psess-token-exp-3", ExpiresAt: now.Add(-30 * time.Minute)},
		{ID: "psess-fresh-1", UserID: "user-process-acceptance", Token: "psess-token-fresh-1", ExpiresAt: now.Add(time.Hour)},
	}
	_, err = db.NewInsert().Model(&sessions).Exec(ctx)
	require.NoError(t, err)

	verifications := []*models.Verification{
		{ID: "pver-exp-1", UserID: acceptancePtr("user-process-acceptance"), Identifier: "p1@example.com", Token: "pver-token-exp-1", Type: models.TypeEmailVerification, ExpiresAt: now.Add(-time.Hour)},
		{ID: "pver-exp-2", UserID: acceptancePtr("user-process-acceptance"), Identifier: "p2@example.com", Token: "pver-token-exp-2", Type: models.TypePasswordResetRequest, ExpiresAt: now.Add(-90 * time.Minute)},
		{ID: "pver-fresh-1", UserID: acceptancePtr("user-process-acceptance"), Identifier: "p3@example.com", Token: "pver-token-fresh-1", Type: models.TypeEmailVerification, ExpiresAt: now.Add(time.Hour)},
	}
	_, err = db.NewInsert().Model(&verifications).Exec(ctx)
	require.NoError(t, err)
}

func acceptanceCount(t *testing.T, db bun.IDB, model any, where string, args ...any) int64 {
	t.Helper()
	query := db.NewSelect().Model(model)
	if where != "" {
		query = query.Where(where, args...)
	}
	count, err := query.Count(context.Background())
	require.NoError(t, err)
	return int64(count)
}

func acceptancePtr(value string) *string { return &value }

func freeAcceptancePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return port
}

func filterEnv(env []string, dropPrefixes ...string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		drop := false
		for _, prefix := range dropPrefixes {
			if strings.HasPrefix(entry, prefix) {
				drop = true
				break
			}
		}
		if !drop {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}
