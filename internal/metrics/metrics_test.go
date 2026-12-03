package metrics

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestReloadStateTransitions(t *testing.T) {
	r := NewReloadState()
	if r.LastOK.Load() != 1 {
		t.Fatal("expected initial reload state to be healthy")
	}

	r.RecordFailure(errString("boom"), 2)
	if r.LastOK.Load() != 0 {
		t.Fatal("expected last status to be failure")
	}
	if r.FailureTotal.Load() != 1 || r.SuccessTotal.Load() != 0 {
		t.Fatalf("unexpected counters: success=%d failure=%d", r.SuccessTotal.Load(), r.FailureTotal.Load())
	}
	lastOK, _, _, lastError, problems := r.Status()
	if lastOK {
		t.Fatal("Status reported OK after failure")
	}
	if lastError != "boom" || problems != 2 {
		t.Fatalf("unexpected failure details: error=%q problems=%d", lastError, problems)
	}

	r.RecordSuccess(0)
	if r.LastOK.Load() != 1 {
		t.Fatal("expected last status to recover to success")
	}
	if r.SuccessTotal.Load() != 1 {
		t.Fatalf("expected one success, got %d", r.SuccessTotal.Load())
	}
	_, lastSuccessAt, _, lastError, _ := r.Status()
	if lastSuccessAt.IsZero() || lastError != "" {
		t.Fatalf("unexpected success details: at=%v error=%q", lastSuccessAt, lastError)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestWritePrometheusContainsReloadAndRecordingMetrics(t *testing.T) {
	m := NewMetrics()
	m.AuthKeysReload.RecordFailure(errString(`bad "rules"`), 1)
	m.RecordingsActiveSessions.Store(2)
	m.RecordingsActiveBytes.Store(4096)
	m.RecordingsUsageBytes.Store(12288)
	m.RecordingsLimitBytes.Store(6144)
	m.RecordingsOverLimit.Store(1)
	m.RecordingsCleanupDeletedTotal.Add(3)
	m.RecordingsCleanupRunsOverLimitTotal.Add(1)
	m.RecordingsCleanupLastRunTimestamp.Store(time.Now().Unix())
	m.ConnectionsRevokedTotal.Add(2)

	var buf bytes.Buffer
	if err := m.WritePrometheus(&buf); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	out := buf.String()

	expected := []string{
		"cardea_connections_revoked_total 2",
		`cardea_authorized_keys_reloads_total{result="success"} 0`,
		`cardea_authorized_keys_reloads_total{result="failure"} 1`,
		"cardea_authorized_keys_reload_last_status 0",
		"cardea_authorized_keys_reload_last_failure_timestamp_seconds",
		`cardea_authorized_keys_reload_last_error_info{error="bad \"rules\"",problems="1"} 1`,
		"cardea_recordings_active_sessions 2",
		"cardea_recordings_active_bytes 4096",
		"cardea_recordings_usage_bytes 12288",
		"cardea_recordings_limit_bytes 6144",
		"cardea_recordings_over_limit 1",
		"cardea_recordings_cleanup_deleted_total 3",
		`cardea_recordings_cleanup_runs_total{result="over_limit"} 1`,
		"cardea_recordings_cleanup_last_run_timestamp_seconds",
		"# EOF",
	}
	for _, want := range expected {
		if !strings.Contains(out, want) {
			t.Errorf("expected metrics output to contain %q\nfull output:\n%s", want, out)
		}
	}
}

func TestEscapeLabelValue(t *testing.T) {
	if got := EscapeLabelValue(`a"b\c` + "\n"); got != `a\"b\\c\n` {
		t.Fatalf("unexpected escaping: %q", got)
	}
}
