# Shutdown and Restart Lifecycle

Authula treats process termination as an observable, ordered lifecycle rather
than a best-effort close. The standalone command (`cmd/main.go`) and library
callers use the same orchestration entry point, `Auth.Shutdown`
(`lifecycle.go`), and the restart loop in `cmd/supervisor.go` drives the same
teardown for every generation.

## Phase order

When the standalone process receives `SIGINT` or `SIGTERM` (on Windows,
Ctrl+C / Ctrl+Break is mapped to `SIGINT` by the Go runtime), the supervisor
logs `Shutdown signal received` and runs the following phases in order. Each
phase emits `shutdown phase started` and `shutdown phase completed` (or
`shutdown phase failed`) log records with the stable `phase` attribute:

1. `http-stop` — `http.Server.Shutdown` stops accepting new connections and
   drains requests already in flight.
2. `cleanup-drain` — every core system implementing
   `models.SystemWithContext` (the `SessionCleanupSystem` and
   `VerificationCleanupSystem`) is closed with the shutdown budget context.
   Their loops stop scheduling new rounds, cancel the context of a round still
   running, and wait for that round's goroutine to exit.
3. `plugins-close` — `PluginRegistry.CloseAll` closes every registered plugin
   (including plugin-owned cleanup loops such as API key, JWT, OAuth2 and TOTP
   trusted-device cleanup).
4. `systems-close` — `Auth.CloseSystems` performs the canonical
   `CoreSystem.Close` call. The core cleanup systems make `Close` idempotent
   (`sync.Once`), so the drain phase and this phase never stop a loop twice.

A final `shutdown completed` record (or `shutdown completed with incomplete
phases`) summarizes the result, followed by `Graceful shutdown complete` from
the supervisor.

## Timeout and exit codes

The total teardown budget defaults to 15 seconds and is configurable with the
`AUTHULA_SHUTDOWN_TIMEOUT` environment variable (a Go duration string, e.g.
`5s`, `250ms`). An invalid or non-positive value logs a warning and keeps the
default.

- If every phase completes within the budget, the process exits with status
  `0`.
- If a phase fails or the budget expires before teardown finishes, the
  supervisor logs the explicit message
  `Shutdown did not complete within the configured timeout; exiting with
  non-zero status` with the failed phase names and exits with status `1`.
- An outer watchdog in `Supervisor.teardown` bounds the whole `Auth.Shutdown`
  call, so a synchronous `Close` that ignores cancellation cannot hang the
  process silently.

Operators can therefore distinguish a fully drained shutdown (exit 0, all four
`phase=... completed` records) from an incomplete one (exit 1, a
`shutdown phase failed` / timeout record).

## Restart isolation

The restart branch (`Supervisor` receiving on its restart channel) calls the
exact same `teardown` function as the signal branch. After a successful
teardown the loop builds a brand-new `*authula.Auth` generation:

- `bootstrap.BuildPluginsFromConfig` instantiates fresh plugins;
- `Auth.New` creates fresh core services, event bus and core systems, each with
  its own cleanup loop and channels;
- the previous generation's cleanup loops have already exited (their `Done()`
  channels are closed) and its event bus / database pools are released via
  `ReleaseRuntimeResources`.

A restart whose teardown is incomplete aborts the restart and exits non-zero
instead of starting a second generation on top of a still-running one.

## Reentrant cleanup rounds

`core/cleanup` provides the building blocks used by the core cleanup systems:

- `Guard` is a single-flight lock for one named job. Tick rounds and manual
  `Trigger` calls go through `Guard.Run`; if a round is already running, the
  overlapping trigger returns a `RoundSkipped` report and never invokes the
  deletion task again. Concurrent or repeated triggers therefore cannot delete
  the same batch twice.
- `Loop` is the interval loop backed by a `Guard`. `Stop` closes the stop
  channel, cancels the active round context and waits for the loop to exit or
  for the caller's context to expire. `Trigger` starts an immediate round
  through the same guard.
- Every round produces a `RoundReport` with one of `completed`, `failed`,
  `canceled` or `skipped`. A round whose context was canceled is classified
  `canceled` even if the task returned nil after partial work, so an
  interrupted round is never reported as completed. The systems log round
  outcomes at info/warn/debug level; expected cancellation is logged as a
  warning, not as a cleanup failure, which keeps error logs quiet during
  shutdown.

The underlying deletes are predicate-based (`expires_at < now`), so even a
duplicate execution is naturally idempotent at the SQL level; the guard removes
the concurrent-duplicate window in-process.

## Verification

The lifecycle is covered by tests at every level:

- `core/cleanup/guard_test.go`, `core/cleanup/managed_loop_test.go` —
  single-flight coalescing, cancellation classification, stop/drain/timeout.
- `core/systems/session/cleanup_lifecycle_test.go` and
  `core/systems/verification/cleanup_lifecycle_test.go` — bounded
  `CloseWithContext`, timeout caching, concurrent trigger coalescing,
  canceled-round reporting.
- `lifecycle_test.go` — phase order, incomplete-report/exit semantics with fakes,
  and a real SQLite + in-memory gochannel bus scenario that seeds expired and
  fresh sessions/verifications and asserts count changes before and after
  shutdown.
- `cmd/supervisor_test.go` and `cmd/supervisor_real_test.go` — signal exit
  codes, the shared restart/signal teardown, the hung-teardown watchdog, and a
  two-generation SQLite restart that asserts the previous loops stop and row
  counts persist.
- `cmd/process_acceptance_test.go` builds the real binary, seeds a SQLite file
  and runs it with the gochannel bus, delivers a real signal (`SIGTERM` on
  Unix, `CTRL_BREAK` on Windows), and asserts exit code `0`, the ordered phase
  tokens in stderr (ANSI-stripped), and the session/verification counts after
  exit.

Run the process-level acceptance scenario with:

```bash
go test ./cmd/ -run TestProcessAcceptance_SQLiteLifecycle -count=1 -v
```

A manual local sample can use a `config.toml` with a SQLite file and the
in-memory bus:

```toml
[database]
provider = "sqlite"
url = "authula-acceptance.db"

[session]
auto_cleanup = true
cleanup_interval = "100ms"

[verification]
auto_cleanup = true
cleanup_interval = "100ms"

[event_bus]
provider = "gochannel"
```

then start the binary, seed `sessions` and `verifications` rows with past
`expires_at`, send `SIGTERM`, and inspect the exit code and the
`shutdown phase ...` log sequence.
