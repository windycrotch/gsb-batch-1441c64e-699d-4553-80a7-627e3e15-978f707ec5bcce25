package server

import (
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hectorm/cardea/internal/health"
)

// This file contains end-to-end acceptance tests for the hot-reload closure
// and recording quota behavior. They exercise the real SSH server (with the
// in-process mock backend) and the real /readyz and /metrics HTTP endpoints.

func accDiscardLogger(t *testing.T) {
	t.Helper()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func accHTTPGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url) // #nosec G704 - test endpoint on loopback
	if err != nil {
		t.Fatalf("GET %s failed: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response from %s: %v", url, err)
	}
	return resp.StatusCode, string(body)
}

// accMetricValue extracts the numeric value of a Prometheus text metric line
// whose name is exactly name (a line with labels is matched by name prefix).
func accMetricValue(t *testing.T, body, name string) float64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, name+" ") || strings.HasPrefix(line, name+"{") {
			fields := strings.Fields(line)
			v, err := strconv.ParseFloat(fields[len(fields)-1], 64)
			if err != nil {
				t.Fatalf("failed to parse metric %s line %q: %v", name, line, err)
			}
			return v
		}
	}
	t.Fatalf("metric %q not found in metrics output", name)
	return 0
}

func accRandomToken(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"
	out := make([]byte, n)
	for i, v := range b {
		out[i] = alphabet[int(v)%len(alphabet)]
	}
	return string(out)
}

func accWaitForTmpRecording(t *testing.T, dir string, minSize int64) string {
	t.Helper()
	var found string
	err := waitFor(10*time.Second, func() error {
		matches, globErr := filepath.Glob(filepath.Join(dir, "*", "*", "*", "*.cast.gz.tmp"))
		if globErr != nil {
			return globErr
		}
		for _, path := range matches {
			if info, statErr := os.Stat(path); statErr == nil && info.Size() >= minSize {
				found = path
				return nil
			}
		}
		return fmt.Errorf("no active .cast.gz.tmp recording with size >= %d bytes under %s", minSize, dir)
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// TestAcceptanceRuleReloadClosure covers the first acceptance scenario:
// connections exist before and after a rule change; the connection whose
// permission was removed is closed promptly by the reload-triggered
// revalidation, the connection still allowed keeps working, and a brand new
// connection is judged against the new rules. /readyz and /metrics report the
// successful reload.
func TestAcceptanceRuleReloadClosure(t *testing.T) {
	accDiscardLogger(t)

	mockSrv, err := setupMockServer(t)
	if err != nil {
		t.Fatalf("setup mock backend: %v", err)
	}
	mockAddr := mockSrv.Address()
	mockHostKey := marshalAuthorizedKey(mockSrv.Signer().PublicKey())

	cliOld, pubOld, err := setupClient(t)
	if err != nil {
		t.Fatalf("setup old client: %v", err)
	}
	cliOld.User = fmt.Sprintf("alice@%s", mockAddr)
	keyOld := marshalAuthorizedKey(pubOld)

	cliKeep, pubKeep, err := setupClient(t)
	if err != nil {
		t.Fatalf("setup kept client: %v", err)
	}
	cliKeep.User = fmt.Sprintf("carol@%s", mockAddr)
	keyKeep := marshalAuthorizedKey(pubKeep)

	cliNew, pubNew, err := setupClient(t)
	if err != nil {
		t.Fatalf("setup new client: %v", err)
	}
	cliNew.User = fmt.Sprintf("bob@%s", mockAddr)
	keyNew := marshalAuthorizedKey(pubNew)

	rulesV1 := fmt.Sprintf(
		"permitconnect=\"alice@%s\" %s\npermitconnect=\"carol@%s\" %s\n",
		mockAddr, keyOld, mockAddr, keyKeep,
	)
	knownHosts := fmt.Sprintf("%s %s", mockAddr, mockHostKey)

	bastionSrv, err := setupBastionServer(t, rulesV1, knownHosts)
	if err != nil {
		t.Fatalf("setup bastion: %v", err)
	}
	healthSrv := setupHealthServerAndReturn(t, bastionSrv)
	healthURL := fmt.Sprintf("http://%s", healthSrv.Address())
	metrics := bastionSrv.Metrics()
	rulesFile := bastionSrv.Config().AuthorizedKeysFile

	// Connection established under the old rules for alice (to be revoked).
	connOld, err := connectToServer(t, cliOld, bastionSrv)
	if err != nil {
		t.Fatalf("old connection should be allowed: %v", err)
	}
	sessionOld, _, stdoutOld, err := createShellSession(t, connOld)
	if err != nil {
		t.Fatalf("create old shell: %v", err)
	}
	if err := waitForInitialPrompt(2*time.Second, t, stdoutOld); err != nil {
		t.Fatalf("old shell prompt: %v", err)
	}

	// Connection established under the old rules for carol but still permitted
	// after the change (must stay alive and usable).
	connKeep, err := connectToServer(t, cliKeep, bastionSrv)
	if err != nil {
		t.Fatalf("kept connection should be allowed: %v", err)
	}
	sessionKeep, stdinKeep, stdoutKeep, err := createShellSession(t, connKeep)
	if err != nil {
		t.Fatalf("create kept shell: %v", err)
	}
	if err := waitForInitialPrompt(2*time.Second, t, stdoutKeep); err != nil {
		t.Fatalf("kept shell prompt: %v", err)
	}

	// Rewrite the rules: alice/old key removed, carol kept, bob/new key added.
	rulesV2 := fmt.Sprintf(
		"permitconnect=\"carol@%s\" %s\npermitconnect=\"bob@%s\" %s\n",
		mockAddr, keyKeep, mockAddr, keyNew,
	)
	if err := os.WriteFile(rulesFile, []byte(rulesV2), 0600); err != nil {
		t.Fatalf("rewrite authorized keys: %v", err)
	}

	// The reload must be recorded as successful and must revoke the old
	// connection within a short observable window.
	if err := waitFor(10*time.Second, func() error {
		if metrics.AuthKeysReload.SuccessTotal.Load() < 1 {
			return fmt.Errorf("expected at least one successful reload")
		}
		if metrics.ConnectionsRevokedTotal.Load() < 1 {
			return fmt.Errorf("expected at least one revoked connection")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The revoked connection's session must end promptly.
	if err := waitForSessionEnd(10*time.Second, t, sessionOld); err != nil {
		t.Fatalf("revoked session was not closed after rule reload: %v", err)
	}

	// The still-authorized connection must remain fully operational.
	if err := waitFor(5*time.Second, func() error {
		resp, cmdErr := executeShellCommand(t, stdinKeep, stdoutKeep, "echo kept-rule-still-works")
		if cmdErr != nil {
			return cmdErr
		}
		if !strings.Contains(resp, "kept-rule-still-works") {
			return fmt.Errorf("kept session did not execute command, got %q", resp)
		}
		return nil
	}); err != nil {
		t.Fatalf("connection still satisfying rules was affected: %v", err)
	}
	_ = sessionKeep

	// A brand new connection after the change is judged by the new rules:
	// bob/new key is allowed and can run a command.
	connNew, err := connectToServer(t, cliNew, bastionSrv)
	if err != nil {
		t.Fatalf("new connection under new rules should be allowed: %v", err)
	}
	newSession, err := connNew.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer func() { _ = newSession.Close() }()
	output, err := newSession.Output("echo new-rule-allows-bob")
	if err != nil {
		t.Fatalf("new connection command failed: %v", err)
	}
	if !strings.Contains(string(output), "new-rule-allows-bob") {
		t.Fatalf("unexpected new connection output: %q", output)
	}

	// /readyz stays healthy after a successful reload and /metrics exposes the
	// reload and revocation state.
	status, body := accHTTPGet(t, healthURL+"/readyz")
	if status != http.StatusOK || !strings.Contains(body, "ok") {
		t.Fatalf("expected /readyz 200 ok after successful reload, got %d %q", status, body)
	}
	_, metricsBody := accHTTPGet(t, healthURL+"/metrics")
	if v := accMetricValue(t, metricsBody, "cardea_authorized_keys_reload_last_status"); v != 1 {
		t.Fatalf("expected reload last_status 1, got %v", v)
	}
	if !strings.Contains(metricsBody, `cardea_authorized_keys_reloads_total{result="success"}`) {
		t.Fatalf("metrics missing reload success counter:\n%s", metricsBody)
	}
	if v := accMetricValue(t, metricsBody, "cardea_connections_revoked_total"); v < 1 {
		t.Fatalf("expected cardea_connections_revoked_total >= 1, got %v", v)
	}
}

// TestAcceptanceReloadCorruptKeepsLastGood covers the second acceptance
// scenario: a corrupt rewrite fails the reload, the previous rules keep
// working for established and new connections, and the failure is
// distinguishable via /readyz and /metrics. Restoring a valid file returns the
// state to healthy.
func TestAcceptanceReloadCorruptKeepsLastGood(t *testing.T) {
	accDiscardLogger(t)

	mockSrv, err := setupMockServer(t)
	if err != nil {
		t.Fatalf("setup mock backend: %v", err)
	}
	mockAddr := mockSrv.Address()
	mockHostKey := marshalAuthorizedKey(mockSrv.Signer().PublicKey())

	cli, pub, err := setupClient(t)
	if err != nil {
		t.Fatalf("setup client: %v", err)
	}
	cli.User = fmt.Sprintf("alice@%s", mockAddr)
	keyStr := marshalAuthorizedKey(pub)

	rulesGood := fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, keyStr)
	knownHosts := fmt.Sprintf("%s %s", mockAddr, mockHostKey)

	bastionSrv, err := setupBastionServer(t, rulesGood, knownHosts)
	if err != nil {
		t.Fatalf("setup bastion: %v", err)
	}
	healthSrv := setupHealthServerAndReturn(t, bastionSrv)
	healthURL := fmt.Sprintf("http://%s", healthSrv.Address())
	metrics := bastionSrv.Metrics()
	rulesFile := bastionSrv.Config().AuthorizedKeysFile

	conn, err := connectToServer(t, cli, bastionSrv)
	if err != nil {
		t.Fatalf("connection should be allowed: %v", err)
	}
	session, stdin, stdout, err := createShellSession(t, conn)
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
		t.Fatalf("shell prompt: %v", err)
	}

	// Simulate a rewrite interrupted mid-write: truncate the valid rule line
	// in the middle of the public key so the file cannot parse cleanly.
	corrupt := rulesGood[:len(rulesGood)*2/3]
	if err := os.WriteFile(rulesFile, []byte(corrupt), 0600); err != nil {
		t.Fatalf("write corrupt rules: %v", err)
	}

	if err := waitFor(10*time.Second, func() error {
		if metrics.AuthKeysReload.FailureTotal.Load() < 1 {
			return fmt.Errorf("expected at least one failed reload")
		}
		if metrics.AuthKeysReload.LastOK.Load() != 0 {
			return fmt.Errorf("expected last reload status failure")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// No connection may have been revoked by a failed reload.
	if got := metrics.ConnectionsRevokedTotal.Load(); got != 0 {
		t.Fatalf("failed reload must not revoke connections, got %d revocations", got)
	}

	// /readyz must signal the degraded reload state with 503 and a message.
	status, body := accHTTPGet(t, healthURL+"/readyz")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("expected /readyz 503 after failed reload, got %d body %q", status, body)
	}
	if !strings.Contains(body, "authorized keys reload failed") {
		t.Fatalf("readyz body should explain the reload failure, got %q", body)
	}

	// /metrics must distinguish the failed reload with status 0 and counters.
	_, metricsBody := accHTTPGet(t, healthURL+"/metrics")
	if v := accMetricValue(t, metricsBody, "cardea_authorized_keys_reload_last_status"); v != 0 {
		t.Fatalf("expected reload last_status 0, got %v", v)
	}
	if !strings.Contains(metricsBody, `cardea_authorized_keys_reloads_total{result="failure"} 1`) &&
		!strings.Contains(metricsBody, `cardea_authorized_keys_reloads_total{result="failure"} 2`) {
		t.Fatalf("metrics missing failure counter:\n%s", metricsBody)
	}
	if !strings.Contains(metricsBody, "cardea_authorized_keys_reload_last_error_info{error=\"") {
		t.Fatalf("metrics missing last-error info:\n%s", metricsBody)
	}

	// The old rules remain active: the established shell is still usable.
	if err := waitFor(5*time.Second, func() error {
		resp, cmdErr := executeShellCommand(t, stdin, stdout, "echo old-rules-still-active")
		if cmdErr != nil {
			return cmdErr
		}
		if !strings.Contains(resp, "old-rules-still-active") {
			return fmt.Errorf("established session did not run command, got %q", resp)
		}
		return nil
	}); err != nil {
		t.Fatalf("established connection lost after corrupt reload: %v", err)
	}

	// A new connection authenticated against the retained good rules still works.
	connNew, err := connectToServer(t, cli, bastionSrv)
	if err != nil {
		t.Fatalf("new connection should still be allowed under retained rules: %v", err)
	}
	newSession, err := connNew.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	output, err := newSession.Output("echo retained-rules-allow-new")
	_ = newSession.Close()
	if err != nil {
		t.Fatalf("new connection command failed under retained rules: %v", err)
	}
	if !strings.Contains(string(output), "retained-rules-allow-new") {
		t.Fatalf("unexpected output: %q", output)
	}

	// The original session must still be alive (no end within a short window).
	if err := waitForSessionEnd(2*time.Second, t, session); err == nil {
		t.Fatal("established session was closed despite the failed reload retaining old rules")
	}

	// Restore a valid rules file: the reload succeeds and health recovers.
	if err := os.WriteFile(rulesFile, []byte(rulesGood), 0600); err != nil {
		t.Fatalf("restore rules: %v", err)
	}
	if err := waitFor(10*time.Second, func() error {
		if metrics.AuthKeysReload.LastOK.Load() != 1 {
			return fmt.Errorf("expected reload status to recover to success")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	status, body = accHTTPGet(t, healthURL+"/readyz")
	if status != http.StatusOK || !strings.Contains(body, "ok") {
		t.Fatalf("expected /readyz recovery to 200 ok, got %d %q", status, body)
	}
	if err := waitFor(5*time.Second, func() error {
		resp, cmdErr := executeShellCommand(t, stdin, stdout, "echo after-recovery")
		if cmdErr != nil {
			return cmdErr
		}
		if !strings.Contains(resp, "after-recovery") {
			return fmt.Errorf("session unusable after recovery, got %q", resp)
		}
		return nil
	}); err != nil {
		t.Fatalf("session not usable after restoring valid rules: %v", err)
	}
}

// TestAcceptanceRecordingQuotaActiveProtected covers the third acceptance
// scenario: an active recording plus historical files against a small quota.
// Cleanup must count the active session's footprint, delete oldest history to
// converge when possible, never remove the in-writing file, and expose the
// over-limit state when the protected active recording alone exceeds the cap.
func TestAcceptanceRecordingQuotaActiveProtected(t *testing.T) {
	accDiscardLogger(t)

	mockSrv, err := setupMockServer(t)
	if err != nil {
		t.Fatalf("setup mock backend: %v", err)
	}
	mockAddr := mockSrv.Address()
	mockHostKey := marshalAuthorizedKey(mockSrv.Signer().PublicKey())

	cli, pub, err := setupClient(t)
	if err != nil {
		t.Fatalf("setup client: %v", err)
	}
	cli.User = fmt.Sprintf("alice@%s", mockAddr)
	keyStr := marshalAuthorizedKey(pub)
	rules := fmt.Sprintf(`permitconnect="alice@%s" %s`, mockAddr, keyStr)
	knownHosts := fmt.Sprintf("%s %s", mockAddr, mockHostKey)

	t.Run("converges_while_protecting_active", func(t *testing.T) {
		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t, rules, knownHosts, func(srv *Server) error {
			srv.config.RecordingsDir = recordingsDir
			srv.config.RecordingsRetentionTime = 0
			srv.config.RecordingsMaxDiskUsage = "6KB"
			return nil
		})
		if err != nil {
			t.Fatalf("setup bastion: %v", err)
		}
		healthSrv := setupHealthServerAndReturn(t, bastionSrv)
		healthURL := fmt.Sprintf("http://%s", healthSrv.Address())
		metrics := bastionSrv.Metrics()

		// Five historical finished recordings, 2KB each, oldest first by age.
		historySizes := []int64{2048, 2048, 2048, 2048, 2048}
		for i, size := range historySizes {
			name := fmt.Sprintf("hist-%d.cast.gz", i+1)
			path := filepath.Join(recordingsDir, name)
			if writeErr := os.WriteFile(path, make([]byte, size), 0600); writeErr != nil {
				t.Fatalf("write history %s: %v", name, writeErr)
			}
			modTime := time.Now().Add(-time.Duration(5-i) * time.Hour)
			if chtimesErr := os.Chtimes(path, modTime, modTime); chtimesErr != nil {
				t.Fatalf("chtimes %s: %v", name, chtimesErr)
			}
		}

		// One live shell with recording enabled; its .tmp file is registered
		// as active and must be protected.
		conn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		session, stdin, stdout, err := createShellSession(t, conn)
		if err != nil {
			t.Fatalf("create shell: %v", err)
		}
		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Fatalf("prompt: %v", err)
		}
		_ = stdin
		// Wait until the header and prompt events have been flushed to the
		// active .tmp file so its footprint is accounted for.
		activeTmp := accWaitForTmpRecording(t, recordingsDir, 100)

		ok, deleted, cleanupErr := bastionSrv.diskCleanup()
		if cleanupErr != nil {
			t.Fatalf("diskCleanup error: %v", cleanupErr)
		}
		if !deleted {
			t.Fatal("expected cleanup to delete historical recordings")
		}
		if !ok {
			t.Fatalf("expected cleanup to converge under 6KB after removing oldest history, ok=false")
		}

		// The active file must still be present and writable.
		if _, statErr := os.Stat(activeTmp); statErr != nil {
			t.Fatalf("active recording was deleted by cleanup: %v", statErr)
		}

		// The three oldest historical files are gone; the newest two remain.
		for i := 1; i <= 3; i++ {
			if _, statErr := os.Stat(filepath.Join(recordingsDir, fmt.Sprintf("hist-%d.cast.gz", i))); !os.IsNotExist(statErr) {
				t.Errorf("expected hist-%d.cast.gz to be removed", i)
			}
		}
		for i := 4; i <= 5; i++ {
			if _, statErr := os.Stat(filepath.Join(recordingsDir, fmt.Sprintf("hist-%d.cast.gz", i))); statErr != nil {
				t.Errorf("expected hist-%d.cast.gz to remain: %v", i, statErr)
			}
		}

		if metrics.RecordingsCleanupDeletedTotal.Load() != 3 {
			t.Errorf("expected 3 deleted recordings, got %d", metrics.RecordingsCleanupDeletedTotal.Load())
		}
		if metrics.RecordingsOverLimit.Load() != 0 {
			t.Errorf("expected over_limit gauge 0 after convergence, got %d", metrics.RecordingsOverLimit.Load())
		}
		if metrics.RecordingsActiveSessions.Load() != 1 {
			t.Errorf("expected active sessions gauge 1, got %d", metrics.RecordingsActiveSessions.Load())
		}
		if metrics.RecordingsActiveBytes.Load() <= 0 {
			t.Errorf("expected active bytes gauge > 0, got %d", metrics.RecordingsActiveBytes.Load())
		}

		_, metricsBody := accHTTPGet(t, healthURL+"/metrics")
		if v := accMetricValue(t, metricsBody, "cardea_recordings_active_sessions"); v != 1 {
			t.Errorf("metrics active_sessions = %v, want 1", v)
		}
		if v := accMetricValue(t, metricsBody, "cardea_recordings_over_limit"); v != 0 {
			t.Errorf("metrics over_limit = %v, want 0", v)
		}
		if v := accMetricValue(t, metricsBody, "cardea_recordings_cleanup_deleted_total"); v != 3 {
			t.Errorf("metrics deleted_total = %v, want 3", v)
		}

		// The live session is still functional after cleanup.
		if _, cmdErr := executeShellCommand(t, stdin, stdout, "echo after-cleanup"); cmdErr != nil {
			t.Fatalf("live session unusable after cleanup: %v", cmdErr)
		}
		_ = session
	})

	t.Run("active_over_limit_is_observable", func(t *testing.T) {
		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t, rules, knownHosts, func(srv *Server) error {
			srv.config.RecordingsDir = recordingsDir
			srv.config.RecordingsRetentionTime = 0
			srv.config.RecordingsMaxDiskUsage = "1KB"
			return nil
		})
		if err != nil {
			t.Fatalf("setup bastion: %v", err)
		}
		healthSrv := setupHealthServerAndReturn(t, bastionSrv)
		healthURL := fmt.Sprintf("http://%s", healthSrv.Address())
		metrics := bastionSrv.Metrics()

		// Three historical 1KB files.
		for i := 1; i <= 3; i++ {
			path := filepath.Join(recordingsDir, fmt.Sprintf("old-%d.cast.gz", i))
			if writeErr := os.WriteFile(path, make([]byte, 1024), 0600); writeErr != nil {
				t.Fatalf("write history: %v", writeErr)
			}
			modTime := time.Now().Add(-time.Duration(i) * time.Hour)
			_ = os.Chtimes(path, modTime, modTime)
		}

		conn, err := connectToServer(t, cli, bastionSrv)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		_, stdin, stdout, err := createShellSession(t, conn)
		if err != nil {
			t.Fatalf("create shell: %v", err)
		}
		if err := waitForInitialPrompt(2*time.Second, t, stdout); err != nil {
			t.Fatalf("prompt: %v", err)
		}

		// Drive a large incompressible payload through the live recording so its
		// protected .tmp file grows beyond the 1KB quota.
		token := accRandomToken(t, 2500)
		if _, err := stdin.Write([]byte("echo " + token + "\r")); err != nil {
			t.Fatalf("write big command: %v", err)
		}
		resp, err := readUntil(5*time.Second, stdout, "mock$", 30000)
		if err != nil {
			t.Fatalf("drain big output: %v (partial %q)", err, resp)
		}
		if !strings.Contains(resp, token) {
			t.Fatal("big payload was not relayed to the session")
		}
		activeTmp := accWaitForTmpRecording(t, recordingsDir, 1024)

		ok, deleted, cleanupErr := bastionSrv.diskCleanup()
		if cleanupErr != nil {
			t.Fatalf("diskCleanup error: %v", cleanupErr)
		}
		if !deleted {
			t.Fatal("expected historical files to be deleted")
		}
		if ok {
			t.Fatal("expected cleanup to report still-over-limit because the protected active recording exceeds 1KB")
		}

		// Active file must survive cleanup.
		if _, statErr := os.Stat(activeTmp); statErr != nil {
			t.Fatalf("active recording was deleted: %v", statErr)
		}
		// All historical files are gone.
		for i := 1; i <= 3; i++ {
			if _, statErr := os.Stat(filepath.Join(recordingsDir, fmt.Sprintf("old-%d.cast.gz", i))); !os.IsNotExist(statErr) {
				t.Errorf("expected old-%d.cast.gz removed", i)
			}
		}

		if metrics.RecordingsOverLimit.Load() != 1 {
			t.Errorf("expected over_limit gauge 1, got %d", metrics.RecordingsOverLimit.Load())
		}
		if metrics.RecordingsCleanupRunsOverLimitTotal.Load() < 1 {
			t.Errorf("expected over_limit cleanup run counter >= 1, got %d", metrics.RecordingsCleanupRunsOverLimitTotal.Load())
		}

		_, metricsBody := accHTTPGet(t, healthURL+"/metrics")
		if v := accMetricValue(t, metricsBody, "cardea_recordings_over_limit"); v != 1 {
			t.Errorf("metrics over_limit = %v, want 1", v)
		}
		if !strings.Contains(metricsBody, `cardea_recordings_cleanup_runs_total{result="over_limit"}`) {
			t.Fatalf("metrics missing over_limit run counter:\n%s", metricsBody)
		}
	})

	t.Run("worker_enforces_quota_and_reports", func(t *testing.T) {
		recordingsDir := t.TempDir()
		bastionSrv, err := setupBastionServer(t, "", "", func(srv *Server) error {
			srv.config.RecordingsDir = recordingsDir
			srv.config.RecordingsRetentionTime = 0
			srv.config.RecordingsMaxDiskUsage = "1KB"
			srv.diskCleanupInterval = 100 * time.Millisecond
			return nil
		})
		if err != nil {
			t.Fatalf("setup bastion: %v", err)
		}
		metrics := bastionSrv.Metrics()

		for i := 1; i <= 4; i++ {
			path := filepath.Join(recordingsDir, fmt.Sprintf("worker-old-%d.cast.gz", i))
			if writeErr := os.WriteFile(path, make([]byte, 1024), 0600); writeErr != nil {
				t.Fatalf("write history: %v", writeErr)
			}
		}

		if err := waitFor(5*time.Second, func() error {
			if metrics.RecordingsCleanupDeletedTotal.Load() < 1 {
				return fmt.Errorf("worker has not deleted anything yet")
			}
			if metrics.RecordingsCleanupLastRunTimestamp.Load() == 0 {
				return fmt.Errorf("last-run timestamp not set")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		matches, _ := filepath.Glob(filepath.Join(recordingsDir, "*.cast.gz"))
		if len(matches) > 1 {
			t.Fatalf("expected worker cleanup to leave at most one 1KB file under the 1KB cap, got %d", len(matches))
		}
	})
}

// setupHealthServerAndReturn is a thin wrapper around setupHealthServer that
// returns the server (the helper already registers shutdown cleanup).
func setupHealthServerAndReturn(t testing.TB, bastionSrv *Server) *health.Server {
	t.Helper()
	healthSrv, err := setupHealthServer(t, bastionSrv)
	if err != nil {
		t.Fatalf("setup health server: %v", err)
	}
	return healthSrv
}
