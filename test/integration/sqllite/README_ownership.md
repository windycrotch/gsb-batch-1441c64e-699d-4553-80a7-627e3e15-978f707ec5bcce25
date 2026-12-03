# Workflow ownership: claim, reclaim and manual intervention

These tests are the reproducible local sample for multi-node ownership. They use
SQLite and require no external services:

```bash
go test ./test/integration/sqllite/ -count=1 -v \
  -run 'TestTwoNodesContendForOneWorkflow|TestCrashedHolderIsReclaimedAndRunsAgain|TestRepairWinsAgainstAManualChangeOnAHeldRow|TestManualChangeWinsAgainstARepairOnAnUnheldRow|TestOrphanIsReleasedButLongTaskIsNot'
```

Each test drives the real repositories and (where stated) the real HTTP handlers
backed by a migrated SQLite database. The engine keeps its queue in package-level
state, so a single process cannot run two full engines at once; the multi-node
"nodes" are therefore distinct `WorkflowManager` instances with distinct executor
rows over the one database, driven through the same methods the scheduler, repair
service and orphan loop run in production.

## The state-transition guarantees

A workflow row carries a `status`, an `executor_id` and a `modified` version.
Every ownership transition is a single guarded SQL statement keyed on that
version, so at most one writer wins any transition.

| Transition | Writer | Guard |
| --- | --- | --- |
| Claim (NEW/IN_PROGRESS → SCHEDULED, holder set) | scheduler poll | `modified` unchanged, `executor_id IS NULL`, status NEW/IN_PROGRESS |
| Reclaim (held → IN_PROGRESS, holder cleared, due now) | repair service | `modified` unchanged, status SCHEDULED/EXECUTING |
| Manual lock (→ LOCK, holder cleared) | `/state` handler | `modified` unchanged |
| Manual state-var write | `/statevars` handler | `modified` unchanged (`SaveWorkflowVariablesIfCurrent`) |
| Orphan release (held → IN_PROGRESS, holder cleared) | the holding node itself | `modified` unchanged, holder still this node |

## Scenarios

### 1. Two nodes contend for one workflow — only one wins
`TestTwoNodesContendForOneWorkflow`. Two managers poll the same pending workflow.
The first guarded claim wins; the second matches the now-stale version and gives up
**without writing any history**. The row ends SCHEDULED under exactly one executor
with exactly one SCHEDULED action. The poll loop records the workflow in its local
in-flight set *before* the claim and removes it on a lost claim
(`internal/engine/workflow_manager.go`, `orphans.go`).

### 2. A holder stops heart-beating — reclaimed, then runs again
`TestCrashedHolderIsReclaimedAndRunsAgain`. A node holds a workflow as EXECUTING
with a stale heartbeat. The repair service's `FindStuckWorkflows` selects it and
`RepairStuckWorkflow` reclaims it in one statement: status IN_PROGRESS,
executor_id NULL, due now, with one REPAIRED action. A second repair pass matches
nothing (the version moved), so there are no duplicate side effects. A scheduler
poll then re-claims it. The reclaim and a claim are mutually exclusive because
both key on `modified`.

### 3. Reclaim versus a manual change — one self-consistent outcome
- `TestRepairWinsAgainstAManualChangeOnAHeldRow`: while the row is held,
  `POST /api/workflows/{id}/state` returns **409** with a readable reason and
  changes nothing; the repair then wins, and history can never say REPAIRED while
  an executor still holds the row.
- `TestManualChangeWinsAgainstARepairOnAnUnheldRow`: on an unheld row the manual
  change's modified-guarded lock wins and records the operator; the subsequent
  repair matches the stale version and leaves the row alone, so a successful
  manual change is never overwritten.

The same 409 rule applies to `POST /api/workflows/{id}/statevars`, whose write is
now also modified-guarded (`SaveWorkflowVariablesIfCurrent`).

### 4. A write-failure orphan is released by its own node; a long task is not
`TestOrphanIsReleasedButLongTaskIsNot`. Two rows carry the node's executor id and
are old. One is a genuine long task present in the node's in-flight set; the other
is an orphan — the row says the node holds it but nothing is running. One orphan
pass releases only the orphan (IN_PROGRESS, no holder, one REPAIRED action) and
leaves the long task EXECUTING. Reclaiming is the holding node's job: the
cross-node repair service only acts on dead heartbeats, so a live node's long task
is never mistaken for stuck.

## Observability
Every successful reclaim and orphan release increments the node's repair counter,
which the stats flusher writes to `executor_stats.repairs` and the executors page
charts. Each one also leaves a REPAIRED row in the workflow's action history.
