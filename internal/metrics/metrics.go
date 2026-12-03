package metrics

import (
	"fmt"
	"io"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hectorm/cardea/internal/config"
)

var startTime = time.Now()

// ReloadState holds the observable outcome of the most recent authorized_keys
// file reload. A reload that fails (unreadable file or parse diagnostic) keeps
// the previously active rules and is recorded as a failure so operators can
// distinguish a successful rollout from a rejected rewrite.
type ReloadState struct {
	mu             sync.RWMutex
	lastSuccessAt  time.Time
	lastFailureAt  time.Time
	lastError      string
	lastProblemCnt int

	SuccessTotal atomic.Uint64
	FailureTotal atomic.Uint64
	// LastOK is 1 when the most recent reload (or the initial load) succeeded,
	// and 0 when the most recent reload failed.
	LastOK atomic.Int32
}

func NewReloadState() *ReloadState {
	r := &ReloadState{}
	// The initial file was loaded successfully while constructing the server.
	r.LastOK.Store(1)
	return r
}

func (r *ReloadState) RecordSuccess(problemCount int) {
	r.SuccessTotal.Add(1)
	r.LastOK.Store(1)
	r.mu.Lock()
	r.lastSuccessAt = time.Now()
	r.lastError = ""
	r.lastProblemCnt = problemCount
	r.mu.Unlock()
}

func (r *ReloadState) RecordFailure(err error, problemCount int) {
	r.FailureTotal.Add(1)
	r.LastOK.Store(0)
	r.mu.Lock()
	r.lastFailureAt = time.Now()
	r.lastProblemCnt = problemCount
	if err != nil {
		r.lastError = err.Error()
	}
	r.mu.Unlock()
}

// Status returns the last reload outcome and its details.
func (r *ReloadState) Status() (lastOK bool, lastSuccessAt, lastFailureAt time.Time, lastError string, problemCount int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.LastOK.Load() == 1, r.lastSuccessAt, r.lastFailureAt, r.lastError, r.lastProblemCnt
}

// EscapeLabelValue escapes a string for use as a Prometheus text-format label
// value.
func EscapeLabelValue(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

type Metrics struct {
	NodeID                              string
	ConnectionsActive                   atomic.Int64
	ConnectionsTotal                    atomic.Uint64
	ConnectionRejectionsTotal           atomic.Uint64
	ConnectionsRevokedTotal             atomic.Uint64
	SessionsActive                      atomic.Int64
	SessionsTotal                       atomic.Uint64
	SessionRejectionsTotal              atomic.Uint64
	PortForwardsLocalActive             atomic.Int64
	PortForwardsLocalTotal              atomic.Uint64
	PortForwardsRemoteActive            atomic.Int64
	PortForwardsRemoteTotal             atomic.Uint64
	SocketForwardsLocalActive           atomic.Int64
	SocketForwardsLocalTotal            atomic.Uint64
	SocketForwardsRemoteActive          atomic.Int64
	SocketForwardsRemoteTotal           atomic.Uint64
	ForwardRejectionsTotal              atomic.Uint64
	ReceivedBytesTotal                  atomic.Uint64
	SentBytesTotal                      atomic.Uint64
	AuthSuccessesTotal                  atomic.Uint64
	AuthFailuresUnknownKeyTotal         atomic.Uint64
	AuthFailuresDeniedStartTimeTotal    atomic.Uint64
	AuthFailuresDeniedExpiryTimeTotal   atomic.Uint64
	AuthFailuresDeniedTimeWindowTotal   atomic.Uint64
	AuthFailuresDeniedSourceTotal       atomic.Uint64
	AuthFailuresDeniedBackendTotal      atomic.Uint64
	AuthFailuresInvalidBackendTotal     atomic.Uint64
	RateLimitRejectionsTotal            atomic.Uint64
	BackendErrorsTimeoutTotal           atomic.Uint64
	BackendErrorsRefusedTotal           atomic.Uint64
	BackendErrorsFailedAuthTotal        atomic.Uint64
	BackendErrorsUnknownHostTotal       atomic.Uint64
	BackendErrorsMismatchedHostkeyTotal atomic.Uint64
	BackendErrorsOtherTotal             atomic.Uint64

	AuthKeysReload *ReloadState

	RecordingsActiveSessions            atomic.Int64
	RecordingsActiveBytes               atomic.Int64
	RecordingsUsageBytes                atomic.Int64
	RecordingsLimitBytes                atomic.Int64
	RecordingsOverLimit                 atomic.Int32
	RecordingsCleanupDeletedTotal       atomic.Uint64
	RecordingsCleanupRunsCleanTotal     atomic.Uint64
	RecordingsCleanupRunsOverLimitTotal atomic.Uint64
	RecordingsCleanupRunsErrorTotal     atomic.Uint64
	RecordingsCleanupLastRunTimestamp   atomic.Int64
}

func NewMetrics() *Metrics {
	return &Metrics{
		AuthKeysReload: NewReloadState(),
	}
}

type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) printf(format string, args ...any) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintf(ew.w, format, args...)
}

func (m *Metrics) WritePrometheus(w io.Writer) error {
	ew := &errWriter{w: w}

	m.writeGoMetrics(ew)
	m.writeCardeaMetrics(ew)
	ew.printf("# EOF\n")

	return ew.err
}

func (m *Metrics) writeGoMetrics(ew *errWriter) {
	threads, _ := runtime.ThreadCreateProfile(nil)

	rms := []metrics.Sample{
		{Name: "/gc/cycles/automatic:gc-cycles"},
		{Name: "/gc/cycles/forced:gc-cycles"},
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/gc/gogc:percent"},
		{Name: "/gc/gomemlimit:bytes"},
		{Name: "/gc/heap/live:bytes"},
		{Name: "/gc/heap/tiny/allocs:objects"},
		{Name: "/gc/limiter/last-enabled:gc-cycle"},
		{Name: "/gc/scan/globals:bytes"},
		{Name: "/gc/scan/heap:bytes"},
		{Name: "/gc/scan/stack:bytes"},
		{Name: "/gc/scan/total:bytes"},
		{Name: "/gc/stack/starting-size:bytes"},
		{Name: "/sync/mutex/wait/total:seconds"},
	}
	metrics.Read(rms)
	rm := make(map[string]metrics.Value, len(rms))
	for _, s := range rms {
		rm[s.Name] = s.Value
	}

	ew.printf("# TYPE go_info gauge\n")
	ew.printf("# HELP go_info Information about the Go environment.\n")
	ew.printf("go_info{version=%q} 1\n", runtime.Version())

	ew.printf("# TYPE go_goroutines gauge\n")
	ew.printf("# HELP go_goroutines Number of goroutines that currently exist.\n")
	ew.printf("go_goroutines %d\n", runtime.NumGoroutine())

	ew.printf("# TYPE go_threads gauge\n")
	ew.printf("# HELP go_threads Number of OS threads created.\n")
	ew.printf("go_threads %d\n", threads)

	ew.printf("# TYPE go_sched_gomaxprocs_threads gauge\n")
	ew.printf("# HELP go_sched_gomaxprocs_threads The current runtime.GOMAXPROCS setting, or the number of operating system threads that can execute user-level Go code simultaneously. Sourced from /sched/gomaxprocs:threads.\n")
	ew.printf("go_sched_gomaxprocs_threads %d\n", runtime.GOMAXPROCS(0))

	ew.printf("# TYPE go_gc_cycles_automatic_gc_cycles_total counter\n")
	ew.printf("# HELP go_gc_cycles_automatic_gc_cycles_total Count of completed GC cycles generated by the Go runtime. Sourced from /gc/cycles/automatic:gc-cycles.\n")
	ew.printf("go_gc_cycles_automatic_gc_cycles_total %d\n", rm["/gc/cycles/automatic:gc-cycles"].Uint64())

	ew.printf("# TYPE go_gc_cycles_forced_gc_cycles_total counter\n")
	ew.printf("# HELP go_gc_cycles_forced_gc_cycles_total Count of completed GC cycles forced by the application. Sourced from /gc/cycles/forced:gc-cycles.\n")
	ew.printf("go_gc_cycles_forced_gc_cycles_total %d\n", rm["/gc/cycles/forced:gc-cycles"].Uint64())

	ew.printf("# TYPE go_gc_cycles_total_gc_cycles_total counter\n")
	ew.printf("# HELP go_gc_cycles_total_gc_cycles_total Count of all completed GC cycles. Sourced from /gc/cycles/total:gc-cycles.\n")
	ew.printf("go_gc_cycles_total_gc_cycles_total %d\n", rm["/gc/cycles/total:gc-cycles"].Uint64())

	ew.printf("# TYPE go_gc_gogc_percent gauge\n")
	ew.printf("# HELP go_gc_gogc_percent Heap size target percentage configured by the user, otherwise 100. This value is set by the GOGC environment variable, and the runtime/debug.SetGCPercent function. Sourced from /gc/gogc:percent.\n")
	ew.printf("go_gc_gogc_percent %d\n", rm["/gc/gogc:percent"].Uint64())

	ew.printf("# TYPE go_gc_gomemlimit_bytes gauge\n")
	ew.printf("# HELP go_gc_gomemlimit_bytes Go runtime memory limit configured by the user, otherwise math.MaxInt64. This value is set by the GOMEMLIMIT environment variable, and the runtime/debug.SetMemoryLimit function. Sourced from /gc/gomemlimit:bytes.\n")
	ew.printf("go_gc_gomemlimit_bytes %d\n", rm["/gc/gomemlimit:bytes"].Uint64())

	ew.printf("# TYPE go_gc_heap_live_bytes gauge\n")
	ew.printf("# HELP go_gc_heap_live_bytes Heap memory occupied by live objects that were marked by the previous GC. Sourced from /gc/heap/live:bytes.\n")
	ew.printf("go_gc_heap_live_bytes %d\n", rm["/gc/heap/live:bytes"].Uint64())

	ew.printf("# TYPE go_gc_heap_tiny_allocs_objects_total counter\n")
	ew.printf("# HELP go_gc_heap_tiny_allocs_objects_total Count of small allocations that are packed together into blocks. These allocations are counted separately from other allocations because each individual allocation is not tracked by the runtime, only their block. Each block is already accounted for in allocs-by-size and frees-by-size. Sourced from /gc/heap/tiny/allocs:objects.\n")
	ew.printf("go_gc_heap_tiny_allocs_objects_total %d\n", rm["/gc/heap/tiny/allocs:objects"].Uint64())

	ew.printf("# TYPE go_gc_limiter_last_enabled_gc_cycle gauge\n")
	ew.printf("# HELP go_gc_limiter_last_enabled_gc_cycle GC cycle the last time the GC CPU limiter was enabled. This metric is useful for diagnosing the root cause of an out-of-memory error, because the limiter trades memory for CPU time when the GC's CPU time gets too high. This is most likely to occur with use of SetMemoryLimit. The first GC cycle is cycle 1, so a value of 0 indicates that it was never enabled. Sourced from /gc/limiter/last-enabled:gc-cycle.\n")
	ew.printf("go_gc_limiter_last_enabled_gc_cycle %d\n", rm["/gc/limiter/last-enabled:gc-cycle"].Uint64())

	ew.printf("# TYPE go_gc_scan_globals_bytes gauge\n")
	ew.printf("# HELP go_gc_scan_globals_bytes The total amount of global variable space that is scannable. Sourced from /gc/scan/globals:bytes.\n")
	ew.printf("go_gc_scan_globals_bytes %d\n", rm["/gc/scan/globals:bytes"].Uint64())

	ew.printf("# TYPE go_gc_scan_heap_bytes gauge\n")
	ew.printf("# HELP go_gc_scan_heap_bytes The total amount of heap space that is scannable. Sourced from /gc/scan/heap:bytes.\n")
	ew.printf("go_gc_scan_heap_bytes %d\n", rm["/gc/scan/heap:bytes"].Uint64())

	ew.printf("# TYPE go_gc_scan_stack_bytes gauge\n")
	ew.printf("# HELP go_gc_scan_stack_bytes The number of bytes of stack that were scanned last GC cycle. Sourced from /gc/scan/stack:bytes.\n")
	ew.printf("go_gc_scan_stack_bytes %d\n", rm["/gc/scan/stack:bytes"].Uint64())

	ew.printf("# TYPE go_gc_scan_total_bytes gauge\n")
	ew.printf("# HELP go_gc_scan_total_bytes The total amount space that is scannable. Sum of all metrics in /gc/scan. Sourced from /gc/scan/total:bytes.\n")
	ew.printf("go_gc_scan_total_bytes %d\n", rm["/gc/scan/total:bytes"].Uint64())

	ew.printf("# TYPE go_gc_stack_starting_size_bytes gauge\n")
	ew.printf("# HELP go_gc_stack_starting_size_bytes The stack size of new goroutines. Sourced from /gc/stack/starting-size:bytes.\n")
	ew.printf("go_gc_stack_starting_size_bytes %d\n", rm["/gc/stack/starting-size:bytes"].Uint64())

	ew.printf("# TYPE go_sync_mutex_wait_total_seconds_total counter\n")
	ew.printf("# HELP go_sync_mutex_wait_total_seconds_total Approximate cumulative time goroutines have spent blocked on a sync.Mutex, sync.RWMutex, or runtime-internal lock. This metric is useful for identifying global changes in lock contention. Collect a mutex or block profile using the runtime/pprof package for more detailed contention data. Sourced from /sync/mutex/wait/total:seconds.\n")
	ew.printf("go_sync_mutex_wait_total_seconds_total %g\n", rm["/sync/mutex/wait/total:seconds"].Float64())
}

func (m *Metrics) writeCardeaMetrics(ew *errWriter) {
	ew.printf("# TYPE cardea_build_info gauge\n")
	ew.printf("# HELP cardea_build_info Build information.\n")
	ew.printf("cardea_build_info{version=%q} 1\n", config.Version)

	ew.printf("# TYPE cardea_node_info gauge\n")
	ew.printf("# HELP cardea_node_info Node information.\n")
	ew.printf("cardea_node_info{node_id=%q} 1\n", m.NodeID)

	ew.printf("# TYPE cardea_start_time_seconds gauge\n")
	ew.printf("# HELP cardea_start_time_seconds Start time of Cardea since unix epoch in seconds.\n")
	ew.printf("cardea_start_time_seconds %g\n", float64(startTime.UnixNano())/1e9)

	ew.printf("# TYPE cardea_connections_active gauge\n")
	ew.printf("# HELP cardea_connections_active Current number of active connections.\n")
	ew.printf("cardea_connections_active %d\n", m.ConnectionsActive.Load())

	ew.printf("# TYPE cardea_connections_total counter\n")
	ew.printf("# HELP cardea_connections_total Total number of connections.\n")
	ew.printf("cardea_connections_total %d\n", m.ConnectionsTotal.Load())

	ew.printf("# TYPE cardea_connection_rejections_total counter\n")
	ew.printf("# HELP cardea_connection_rejections_total Total number of connections rejected because the connection limit was reached.\n")
	ew.printf("cardea_connection_rejections_total %d\n", m.ConnectionRejectionsTotal.Load())

	ew.printf("# TYPE cardea_connections_revoked_total counter\n")
	ew.printf("# HELP cardea_connections_revoked_total Total number of established connections closed because they no longer satisfy the authorized keys rules after a reload or periodic revalidation.\n")
	ew.printf("cardea_connections_revoked_total %d\n", m.ConnectionsRevokedTotal.Load())

	ew.printf("# TYPE cardea_sessions_active gauge\n")
	ew.printf("# HELP cardea_sessions_active Current number of active sessions.\n")
	ew.printf("cardea_sessions_active %d\n", m.SessionsActive.Load())

	ew.printf("# TYPE cardea_sessions_total counter\n")
	ew.printf("# HELP cardea_sessions_total Total number of sessions.\n")
	ew.printf("cardea_sessions_total %d\n", m.SessionsTotal.Load())

	ew.printf("# TYPE cardea_session_rejections_total counter\n")
	ew.printf("# HELP cardea_session_rejections_total Total number of session channels rejected because the per-connection session limit was reached.\n")
	ew.printf("cardea_session_rejections_total %d\n", m.SessionRejectionsTotal.Load())

	ew.printf("# TYPE cardea_port_forwards_local_active gauge\n")
	ew.printf("# HELP cardea_port_forwards_local_active Current number of active local port forwards.\n")
	ew.printf("cardea_port_forwards_local_active %d\n", m.PortForwardsLocalActive.Load())

	ew.printf("# TYPE cardea_port_forwards_local_total counter\n")
	ew.printf("# HELP cardea_port_forwards_local_total Total number of local port forwards.\n")
	ew.printf("cardea_port_forwards_local_total %d\n", m.PortForwardsLocalTotal.Load())

	ew.printf("# TYPE cardea_port_forwards_remote_active gauge\n")
	ew.printf("# HELP cardea_port_forwards_remote_active Current number of active remote port forwards.\n")
	ew.printf("cardea_port_forwards_remote_active %d\n", m.PortForwardsRemoteActive.Load())

	ew.printf("# TYPE cardea_port_forwards_remote_total counter\n")
	ew.printf("# HELP cardea_port_forwards_remote_total Total number of remote port forwards.\n")
	ew.printf("cardea_port_forwards_remote_total %d\n", m.PortForwardsRemoteTotal.Load())

	ew.printf("# TYPE cardea_socket_forwards_local_active gauge\n")
	ew.printf("# HELP cardea_socket_forwards_local_active Current number of active local socket forwards.\n")
	ew.printf("cardea_socket_forwards_local_active %d\n", m.SocketForwardsLocalActive.Load())

	ew.printf("# TYPE cardea_socket_forwards_local_total counter\n")
	ew.printf("# HELP cardea_socket_forwards_local_total Total number of local socket forwards.\n")
	ew.printf("cardea_socket_forwards_local_total %d\n", m.SocketForwardsLocalTotal.Load())

	ew.printf("# TYPE cardea_socket_forwards_remote_active gauge\n")
	ew.printf("# HELP cardea_socket_forwards_remote_active Current number of active remote socket forwards.\n")
	ew.printf("cardea_socket_forwards_remote_active %d\n", m.SocketForwardsRemoteActive.Load())

	ew.printf("# TYPE cardea_socket_forwards_remote_total counter\n")
	ew.printf("# HELP cardea_socket_forwards_remote_total Total number of remote socket forwards.\n")
	ew.printf("cardea_socket_forwards_remote_total %d\n", m.SocketForwardsRemoteTotal.Load())

	ew.printf("# TYPE cardea_forward_rejections_total counter\n")
	ew.printf("# HELP cardea_forward_rejections_total Total number of forwarding channels rejected because the per-connection forwarding limit was reached.\n")
	ew.printf("cardea_forward_rejections_total %d\n", m.ForwardRejectionsTotal.Load())

	ew.printf("# TYPE cardea_received_bytes_total counter\n")
	ew.printf("# HELP cardea_received_bytes_total Total bytes received from clients.\n")
	ew.printf("cardea_received_bytes_total %d\n", m.ReceivedBytesTotal.Load())

	ew.printf("# TYPE cardea_sent_bytes_total counter\n")
	ew.printf("# HELP cardea_sent_bytes_total Total bytes sent to clients.\n")
	ew.printf("cardea_sent_bytes_total %d\n", m.SentBytesTotal.Load())

	ew.printf("# TYPE cardea_auth_successes_total counter\n")
	ew.printf("# HELP cardea_auth_successes_total Total number of successful authentications.\n")
	ew.printf("cardea_auth_successes_total %d\n", m.AuthSuccessesTotal.Load())

	ew.printf("# TYPE cardea_auth_failures_total counter\n")
	ew.printf("# HELP cardea_auth_failures_total Total number of failed authentications.\n")
	ew.printf("cardea_auth_failures_total{reason=\"unknown_key\"} %d\n", m.AuthFailuresUnknownKeyTotal.Load())
	ew.printf("cardea_auth_failures_total{reason=\"denied_start_time\"} %d\n", m.AuthFailuresDeniedStartTimeTotal.Load())
	ew.printf("cardea_auth_failures_total{reason=\"denied_expiry_time\"} %d\n", m.AuthFailuresDeniedExpiryTimeTotal.Load())
	ew.printf("cardea_auth_failures_total{reason=\"denied_time_window\"} %d\n", m.AuthFailuresDeniedTimeWindowTotal.Load())
	ew.printf("cardea_auth_failures_total{reason=\"denied_source\"} %d\n", m.AuthFailuresDeniedSourceTotal.Load())
	ew.printf("cardea_auth_failures_total{reason=\"denied_backend\"} %d\n", m.AuthFailuresDeniedBackendTotal.Load())
	ew.printf("cardea_auth_failures_total{reason=\"invalid_backend\"} %d\n", m.AuthFailuresInvalidBackendTotal.Load())

	if m.AuthKeysReload != nil {
		_, lastSuccessAt, lastFailureAt, lastError, problemCount := m.AuthKeysReload.Status()

		ew.printf("# TYPE cardea_authorized_keys_reloads_total counter\n")
		ew.printf("# HELP cardea_authorized_keys_reloads_total Total number of authorized keys file reload attempts by result.\n")
		ew.printf("cardea_authorized_keys_reloads_total{result=\"success\"} %d\n", m.AuthKeysReload.SuccessTotal.Load())
		ew.printf("cardea_authorized_keys_reloads_total{result=\"failure\"} %d\n", m.AuthKeysReload.FailureTotal.Load())

		ew.printf("# TYPE cardea_authorized_keys_reload_last_status gauge\n")
		ew.printf("# HELP cardea_authorized_keys_reload_last_status 1 if the most recent authorized keys reload succeeded (or the initial load is active), 0 if it failed and the previous rules were retained.\n")
		ew.printf("cardea_authorized_keys_reload_last_status %d\n", m.AuthKeysReload.LastOK.Load())

		ew.printf("# TYPE cardea_authorized_keys_reload_last_success_timestamp_seconds gauge\n")
		ew.printf("# HELP cardea_authorized_keys_reload_last_success_timestamp_seconds Unix timestamp of the last successful authorized keys reload.\n")
		if !lastSuccessAt.IsZero() {
			ew.printf("cardea_authorized_keys_reload_last_success_timestamp_seconds %g\n", float64(lastSuccessAt.UnixNano())/1e9)
		} else {
			ew.printf("cardea_authorized_keys_reload_last_success_timestamp_seconds 0\n")
		}

		ew.printf("# TYPE cardea_authorized_keys_reload_last_failure_timestamp_seconds gauge\n")
		ew.printf("# HELP cardea_authorized_keys_reload_last_failure_timestamp_seconds Unix timestamp of the last failed authorized keys reload.\n")
		if !lastFailureAt.IsZero() {
			ew.printf("cardea_authorized_keys_reload_last_failure_timestamp_seconds %g\n", float64(lastFailureAt.UnixNano())/1e9)
		} else {
			ew.printf("cardea_authorized_keys_reload_last_failure_timestamp_seconds 0\n")
		}

		ew.printf("# TYPE cardea_authorized_keys_reload_last_error_info gauge\n")
		ew.printf("# HELP cardea_authorized_keys_reload_last_error_info Contains the error and number of parse problems of the last failed reload (empty error after a successful reload).\n")
		ew.printf("cardea_authorized_keys_reload_last_error_info{error=\"%s\",problems=\"%d\"} 1\n", EscapeLabelValue(lastError), problemCount)
	}

	ew.printf("# TYPE cardea_rate_limit_rejections_total counter\n")
	ew.printf("# HELP cardea_rate_limit_rejections_total Total number of rate limit rejections.\n")
	ew.printf("cardea_rate_limit_rejections_total %d\n", m.RateLimitRejectionsTotal.Load())

	ew.printf("# TYPE cardea_backend_errors_total counter\n")
	ew.printf("# HELP cardea_backend_errors_total Total number of backend errors.\n")
	ew.printf("cardea_backend_errors_total{reason=\"timeout\"} %d\n", m.BackendErrorsTimeoutTotal.Load())
	ew.printf("cardea_backend_errors_total{reason=\"refused\"} %d\n", m.BackendErrorsRefusedTotal.Load())
	ew.printf("cardea_backend_errors_total{reason=\"failed_auth\"} %d\n", m.BackendErrorsFailedAuthTotal.Load())
	ew.printf("cardea_backend_errors_total{reason=\"unknown_host\"} %d\n", m.BackendErrorsUnknownHostTotal.Load())
	ew.printf("cardea_backend_errors_total{reason=\"mismatched_hostkey\"} %d\n", m.BackendErrorsMismatchedHostkeyTotal.Load())
	ew.printf("cardea_backend_errors_total{reason=\"other\"} %d\n", m.BackendErrorsOtherTotal.Load())

	ew.printf("# TYPE cardea_recordings_active_sessions gauge\n")
	ew.printf("# HELP cardea_recordings_active_sessions Current number of recording sessions whose files are still being written.\n")
	ew.printf("cardea_recordings_active_sessions %d\n", m.RecordingsActiveSessions.Load())

	ew.printf("# TYPE cardea_recordings_active_bytes gauge\n")
	ew.printf("# HELP cardea_recordings_active_bytes Number of bytes currently occupied by recording files that are still being written (included in the quota accounting and never deleted by cleanup).\n")
	ew.printf("cardea_recordings_active_bytes %d\n", m.RecordingsActiveBytes.Load())

	ew.printf("# TYPE cardea_recordings_usage_bytes gauge\n")
	ew.printf("# HELP cardea_recordings_usage_bytes Total accounted size of the recordings directory at the last cleanup scan, including active session files.\n")
	ew.printf("cardea_recordings_usage_bytes %d\n", m.RecordingsUsageBytes.Load())

	ew.printf("# TYPE cardea_recordings_limit_bytes gauge\n")
	ew.printf("# HELP cardea_recordings_limit_bytes Configured fixed-size recording quota in bytes; 0 when a percentage quota or no byte quota is configured.\n")
	ew.printf("cardea_recordings_limit_bytes %d\n", m.RecordingsLimitBytes.Load())

	ew.printf("# TYPE cardea_recordings_over_limit gauge\n")
	ew.printf("# HELP cardea_recordings_over_limit 1 if the last cleanup left the recordings directory above the configured quota (typically because active recordings cannot be deleted), 0 otherwise.\n")
	ew.printf("cardea_recordings_over_limit %d\n", m.RecordingsOverLimit.Load())

	ew.printf("# TYPE cardea_recordings_cleanup_deleted_total counter\n")
	ew.printf("# HELP cardea_recordings_cleanup_deleted_total Total number of recording files removed by cleanup.\n")
	ew.printf("cardea_recordings_cleanup_deleted_total %d\n", m.RecordingsCleanupDeletedTotal.Load())

	ew.printf("# TYPE cardea_recordings_cleanup_runs_total counter\n")
	ew.printf("# HELP cardea_recordings_cleanup_runs_total Total number of recording cleanup runs by result.\n")
	ew.printf("cardea_recordings_cleanup_runs_total{result=\"clean\"} %d\n", m.RecordingsCleanupRunsCleanTotal.Load())
	ew.printf("cardea_recordings_cleanup_runs_total{result=\"over_limit\"} %d\n", m.RecordingsCleanupRunsOverLimitTotal.Load())
	ew.printf("cardea_recordings_cleanup_runs_total{result=\"error\"} %d\n", m.RecordingsCleanupRunsErrorTotal.Load())

	ew.printf("# TYPE cardea_recordings_cleanup_last_run_timestamp_seconds gauge\n")
	ew.printf("# HELP cardea_recordings_cleanup_last_run_timestamp_seconds Unix timestamp of the last recording cleanup run.\n")
	if ts := m.RecordingsCleanupLastRunTimestamp.Load(); ts > 0 {
		ew.printf("cardea_recordings_cleanup_last_run_timestamp_seconds %d\n", ts)
	} else {
		ew.printf("cardea_recordings_cleanup_last_run_timestamp_seconds 0\n")
	}
}
