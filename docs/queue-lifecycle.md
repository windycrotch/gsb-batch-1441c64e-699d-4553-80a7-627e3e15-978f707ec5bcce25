# Queue And Callback Lifecycle

Rasbora keeps every task and callback in a Redis backed queue. This document
describes the guarantees of that queue so operators can reason about a task or a
callback which looks stuck.

## States

Every item has exactly one status stored in `rasbora:queue:<name>:status`:

| Status     | Meaning                                                            |
| ---------- | ------------------------------------------------------------------ |
| `waiting`  | The item is in the waiting queue and can be claimed.               |
| `working`  | A worker holds a claim for the item and is processing it.          |
| `finished` | Terminal. The item is complete and is never processed again.       |
| `failed`   | Terminal. The item gave up; the last error is kept in the logs hash. |

`waiting` and `working` items are unique: a waiting entry is never created while
an item is already working, and a working item always has exactly one owner.
Terminal items are never enqueued or claimed again, so a repeated success
callback is not delivered twice.

## Claims

A claim is stored in `rasbora:queue:<name>:worker` as
`<worker_id>|<token>|<claimed_at_millis>|<priority>`. The random token makes
every claim unique, so a worker which lost its claim can not pass a claim check
performed by the current owner. Status transitions (`finished`, `failed`,
`retry`) are rejected with `claim is no longer owned by this worker` when the
caller does not own the current claim; the retry counter is never touched in
that case.

## Retries

`retry` counts failed attempts, not deliveries:

- Enqueueing a new item sets the counter to `0`.
- Each failed processing attempt increments it exactly once, in the same atomic
  step that either puts the item back into `waiting` or, when the configured
  `MakeAsFailedAfterRetry` limit is reached, marks it as `failed` and keeps the
  last error.
- A delivery interrupted by a shutdown signal does not count: the item returns
  to `waiting` unchanged (`Release`).

## Crash Recovery

A worker which dies while holding a claim would otherwise leave the item in
`working` forever. Every `Dequeue` resolves abandoned claims first:

- Claims owned by the polling worker itself are abandoned (the worker is idle,
  so it can not be processing the item).
- Claims of other workers are abandoned when the owner is no longer alive
  according to the cluster heartbeat (`Heartbeat.Enabled` must be on for this
  check). The claim age must also exceed a grace period, so a worker which just
  started and has not published its first heartbeat is not mistaken for dead.
- With heartbeat disabled only the claim age is used.

Abandoned items spend one retry. Below the limit they go back to `waiting`; at
the limit they are marked `failed` and the payload is handed back to the polling
worker so a terminal failure callback can be queued for the business receiver.

## Shutdown

`SIGINT`/`SIGTERM` cancel the component context. Polling loops use tickers, so
they stop promptly instead of finishing a long sleep. In-flight callback
deliveries are aborted through the request context; the callback is returned to
the waiting queue with `Release` (no retry counted, never lost), and the
restful task manager shuts its listener down gracefully.

## Acceptance Tests

The tests run against a real Redis and a controllable HTTP receiver:

```bash
docker run -d --rm --name rasbora-test-redis -p 6390:6379 redis:7-alpine
go test ./internal/database/ ./src/callbacks/ ./src/videotranscoder/ -count=1
```

Set `RASBORA_TEST_REDIS_ADDR` to use another Redis instance. The scenarios
covered are a receiver answering `500` then `200`, a worker crash after a
claim, concurrent dequeues of the same task, and a shutdown during a delivery.
