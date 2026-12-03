# Hermetic acceptance tests

`acceptance_test.go` drives the task's stall-lifecycle and dead-letter
contracts end-to-end with local fakes only — an in-memory `dlq.Store`,
scripted downstream sinks (connection-refused style failures), and a real
`httptest` server mounting the production `server.Server` router and the real
`services.CDCService` / `dlq.Manager` wiring (including the resilience and
DLQ decorator layers for the stall path). No PostgreSQL, Redis or other
external service is needed.

Run them with the rest of the suite:

```bash
go test ./test/acceptance/... -count=1
```

Coverage map (the five scenarios required by the task):

| Test | Requirement covered |
|------|---------------------|
| `TestAcceptanceSingleSinkStallConverges` | One downstream stalls: `/readiness` returns 503 and names it, `/api/stats` carries `sinks[].stalled`; after recovery and successful delivery of the held batch the stall clears, `/readiness` returns 200 and the `stalled` field disappears. |
| `TestAcceptanceMultipleSinksStallIndependently` | Two downstreams stall in one batch; each has its own record. Recovering only `downstream-a` clears only `a`'s stall while `b` stays 503/stalled; `b`'s recovery then converges the rest. |
| `TestAcceptanceReStallAfterRecovery` | A second outage in the same process creates a fresh stall record (new `since`), the `cdc_sink_stalled{sink}` gauge goes 1 then back to 0, and the second batch is delivered in order. |
| `TestAcceptanceDLQTriageContracts` | Single retry success (`200 {"status":"retried"}`), discard success (`200 {"status":"discarded"}`), and missing target (`404 {"code":"not_found"}`) are distinct; a failed single retry is `409 {"code":"retry_failed"}` and keeps the entry; batch retry returns counts plus `success`/`failures` and answers `207` on partial failure; after retry/discard the entries vanish and `GET /dlq` `total` matches the listed count. |
| `TestAcceptanceShutdownRejectsDLQMutations` | After the shutdown gate opens (the same `Server.BeginShutdown` + `Manager.BeginShutdown` sequence the FX `OnStop` hook runs), retry/discard/retry-all answer `503 {"code":"shutting_down"}`, the store is unchanged, and reads still succeed. |

Focused unit tests for the manager's shutdown gate and drain semantics live
in `../../internal/infrastructure/dlq/shutdown_test.go`; the pre-existing
`internal/core/services/outage_test.go` and
`internal/infrastructure/dlq/outage_test.go` cover the underlying hold and
parking behavior with miniredis.
