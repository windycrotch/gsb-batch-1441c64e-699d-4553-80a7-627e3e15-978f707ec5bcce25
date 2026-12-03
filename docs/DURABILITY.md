# Durability Semantics

This document describes how Kache guarantees that a write acknowledged over
either entry point (RESP/TCP or REST/HTTP) survives AOF rewrite, process
restart, and shutdown, and how to observe the result.

## 1. AOF rewrite without losing writes

A rewrite compacts the AOF from the current in-memory dataset. It never blocks
or drops commands that arrive while it runs.

Mechanism (see `store/store.go`, `RewriteAOF`):

1. The rewrite activates a **rewrite gate** (`rewriteMu`) and a per-record
   **rewrite buffer**. Every subsequent journal append is both written to the
   old AOF (so it is already durable) and captured in the buffer together with
   its global, monotonically increasing AOF **sequence number**.
2. Each shard is snapshotted under its read lock. While a shard is locked, no
   mutation of its keys can commit, so the rewrite records the current AOF
   sequence as that shard's **cut-over sequence**.
3. The snapshot is written to a temp file, flushed and `fsync`ed.
4. Under the write gate (no append can be in flight), the temp file is
   atomically renamed over the old AOF and the writer is reopened.
5. Buffered records whose sequence is newer than their shard's cut-over
   sequence are re-appended to the new AOF.

Failure handling:

- Any failure **before** the rename leaves the original AOF complete and
   replayable; the temp file is removed. No half file is ever renamed into
   place.
- Individual AOF record writes are all-or-nothing: a failed write truncates the
   file back to the pre-record offset (`AOFWriter.LogRaw`), so a torn record
   can never be left in the journal.
- On replay, a torn trailing record (e.g. from a hard power loss) does not abort
   loading: the valid prefix is replayed and the incomplete tail is truncated
   away with a warning (`LoadAOF`).

## 2. TTL preservation and RDB/AOF merge

### Absolute expiration instants

Expiration is journaled as an **absolute Unix-millisecond instant**, never as a
relative duration:

- `SET key value PXAT <unix-ms>`
- `PEXPIREAT key <unix-ms>`

Because the instant is fixed, rewriting or replaying the AOF cannot amplify or
shorten the remaining TTL. The remaining TTL after a rewrite + restart differs
from the pre-rewrite TTL only by the elapsed wall-clock time (the acceptance
harness asserts ≤ ~1–2 s). RDB stores the same instant as Unix nanoseconds.

Already-expired keys are skipped both when writing snapshots and during replay,
so they cannot be resurrected.

### Order-independent RDB + AOF merge

Every entry carries a monotonic **logical timestamp** (`Entry.UpdatedAt`,
emitted into the AOF as a `KACHTS` marker and stored in RDB version 2).
`DEL` operations record a per-key **tombstone** timestamp.

While persistence files are loaded (`BeginLoading` … `EndLoading`), an entry is
applied only when its timestamp is at least as new as the in-memory value and
any tombstone. Consequently:

- loading RDB then AOF, or AOF then RDB, yields the same visible state;
- an older snapshot value can never overwrite a newer journal value;
- a key deleted in the journal stays deleted even if an older RDB contains it.

RDB version 1 files (no timestamp) still load; their entries get timestamp 0
and are therefore superseded by any journaled mutation.

## 3. SIGTERM / graceful shutdown

`runServer` (see `cmd/server.go`) performs an ordered shutdown:

1. Stop accepting new TCP connections and HTTP requests.
2. Drain TCP: commands already executing finish and their replies are flushed;
   idle connections are then closed. (`TCPServer.Shutdown`)
3. `Store.BeginShutdown` flips a shutdown flag. New mutations now fail fast
   with `ErrStoreStopped` instead of changing memory they could no longer
   journal; in-flight mutations still complete.
4. `Store.Stop` closes the AOF, which flushes buffered data and `fsync`s even
   under the `everysec`/`no` policies.
5. A final atomic RDB snapshot (temp + rename) is taken.

Thus an accepted write is either fully on disk and acknowledged, or fails
without a partial AOF record. On the next start the data matches the last
acknowledged write.

### Windows note

A raw Win32 `TerminateProcess` (what MSYS `kill -TERM` issues) cannot be caught
by any Go program. On Linux/deployment targets, real `SIGTERM` is delivered to
the Go handler and follows the path above. For local Windows testing, send
`CTRL_BREAK_EVENT` to a process started in its own process group; Go maps it to
`os.Interrupt`, which uses the same graceful path.

## 4. Concurrent writes to the same key

Each key belongs to one shard protected by a lock. A mutation updates memory and
appends its AOF record while holding that shard lock, and the AOF writer
serializes appends under its own mutex. Therefore the order of records in the
AOF is identical to the order in which concurrent writes commit to memory, and
replay reconstructs the final in-memory value exactly.

## 5. How to observe replay

### Automated

- White-box durability tests: `go test ./store/...`
   (`store/durability_test.go`) — rewrite interleave, injected rewrite
   failures, torn-tail truncation, TTL drift, RDB/AOF merge, shutdown, races.
- Black-box end-to-end tests over real TCP/HTTP servers:
   `go test ./tests/... -run TestE2E` (`tests/durability_e2e_test.go`).
- Race detector: `go test -race ./...`.

### Real-binary acceptance harness

`acceptance/acceptance_drive.py` drives the compiled server through both entry
points, interleaves a `BGREWRITEAOF` with concurrent TCP writes, waits for an
expiring key, performs a graceful shutdown, restarts against the same
directory, and verifies every key, the TTL drift, deletion/expiry, and the
absence of temp files:

```
go build -o kache .
python -I acceptance/acceptance_drive.py ./kache <resp-port> <http-port>
```

A passing run prints, for example:

```
ACCEPTANCE PASS: 183 keys verified, TTL drift 2s, no leftovers
```

### Manual

```
# start (uses a local temp dir)
./kache server --resp-port 6379 --http-port 8080 \
  --aof-path /tmp/k/appendonly.aof --rdb-path /tmp/k/dump.rdb --aof-fsync always

# write through both entries
redis-cli -p 6379 SET k v EX 60
curl -s -X POST localhost:8080/v1/kv/h -d '"via-http"' -H 'Content-Type: application/json'
redis-cli -p 6379 BGREWRITEAOF

# stop gracefully (SIGTERM), then restart and read back
kill -TERM <pid>
./kache server ... (same paths)
redis-cli -p 6379 GET k        # value present, TTL preserved
redis-cli -p 6379 TTL k
curl -s localhost:8080/v1/kv/h
```

The on-disk AOF is a sequence of RESP arrays and can be inspected directly with
any RESP-aware reader; each mutating command is preceded by its `KACHTS`
logical-timestamp marker and expirations appear as absolute `PXAT`/`PEXPIREAT`
instants.
