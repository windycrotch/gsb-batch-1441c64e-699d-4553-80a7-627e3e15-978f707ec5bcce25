package server

import (
	"fmt"
	"log/slog"
)

// reloadAuthorizedKeysFile reloads the authorized keys file and closes the
// loop between a successful rewrite and active connection enforcement.
//
// The reload is all-or-nothing: if the file cannot be read or parsed without
// diagnostics (for example because a rewrite left it truncated or malformed),
// the previously active rules remain in place and the failure is recorded in
// the metrics/health state so it is observable through /metrics and /readyz.
//
// On success the new database is swapped atomically and every established
// connection is revalidated immediately; connections that no longer satisfy the
// new rules are closed, while connections still allowed are untouched.
func (srv *Server) reloadAuthorizedKeysFile(path string) error {
	authKeysDB, warnings, err := srv.readAuthorizedKeysFile(path)
	if err != nil {
		reloadErr := fmt.Errorf("read/parse authorized keys file: %w", err)
		srv.metrics.AuthKeysReload.RecordFailure(reloadErr, len(warnings))
		slog.Error("error reloading authorized keys file; keeping previous rules",
			"file", path, "error", reloadErr)
		return reloadErr
	}

	if len(warnings) > 0 {
		// The parser skips malformed lines instead of failing outright. For a
		// reload that would silently shrink the effective rule set (and could
		// disconnect users based on a partially written file), treat any parse
		// diagnostic as a rejected rewrite, matching the
		// `cardea -validate-authorized-keys` semantics.
		logAuthorizedKeysWarnings(warnings)
		reloadErr := fmt.Errorf("authorized keys file has %d parse problem(s); keeping previous rules", len(warnings))
		srv.metrics.AuthKeysReload.RecordFailure(reloadErr, len(warnings))
		slog.Error("error reloading authorized keys file; keeping previous rules",
			"file", path, "problems", len(warnings))
		return reloadErr
	}

	srv.authKeysMu.Lock()
	srv.authKeysDB = authKeysDB
	srv.authKeysMu.Unlock()

	srv.metrics.AuthKeysReload.RecordSuccess(len(warnings))
	slog.Info("reloaded authorized keys file",
		"file", path, "key_count", len(authKeysDB))

	// Enforce the new rules against already established connections right
	// away, instead of waiting for the periodic revalidation ticker.
	srv.revalidateActiveConnections()

	return nil
}
