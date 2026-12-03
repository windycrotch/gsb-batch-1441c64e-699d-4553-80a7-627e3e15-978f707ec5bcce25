# Auth service integration tests

The tests under `internal/auth_test` exercise the session lifecycle against a
real PostgreSQL database and a real NATS server, because the guarantees being
verified (atomic keystore rotation, unique active records, shared validity
checks between HTTP and NATS) are database- and transport-level properties.

## Running

From `auth_service/`:

```bash
go test ./internal/...
```

The tests need Docker (a `postgres:16-alpine` container is started and removed
per run). No external NATS is required: an in-process NATS server is booted by
the harness.

To run against an already-provisioned database instead of Docker, point the
suite at it:

```bash
TEST_DATABASE_URL='postgres://user:pass@127.0.0.1:5432/auth_test_db?sslmode=disable' \
  go test ./internal/...
```

The suite applies the migrations in `migrations/` on startup and only ever
inserts its own uniquely-named users and roles, so it is safe to run against a
disposable database. Use `-short` to skip these integration tests.

## What is covered

- `TestSignUpSignInFlowUnchanged` — the existing registration/login flow still
  issues usable tokens and creates one session per login.
- `TestConcurrentRefreshOnlyOneWins` — N concurrent renewals of the same refresh
  token: exactly one succeeds, the rest return 401, and exactly one active
  keystore record remains.
- `TestRefreshRollbackKeepsOldSession` — a failure while writing the replacement
  record rolls the transaction back, leaving the original session usable.
- `TestSignOutRefreshRaceControlled` / `TestSignOutAndRefreshConcurrent` —
  signout vs renewal: whichever commits first wins; the outcome is always either
  "session gone" or "exactly one live replacement session", never a mix.
- `TestRevokedTokenRejectedOverNATS` / `TestRevokedTokenAfterRefreshRejectedOverNATS`
  — the NATS `authentication` endpoint uses the same validity check as the HTTP
  middleware, so tokens invalidated by signout or rotation are rejected on both.
- `TestRefreshRejectsMismatchedTokenPair` / `TestRefreshRequiresBearerToken` —
  the access and refresh token IDs must identify the same record, and the
  Authorization header is required.
