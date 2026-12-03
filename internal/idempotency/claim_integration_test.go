//go:build integration

package idempotency

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/y0f/gophling/v2/internal/testutil"
)

// A retry arriving while the first request's transaction is still open waits
// for it and then replays the stored response, rather than returning a
// conflict or performing the write twice.
func TestReplayWaitsForAnInFlightClaim(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	store := NewStore(pool, time.Hour)
	ctx := context.Background()

	claim := Claim{Key: "tester:in-flight", Hash: Hash([]byte("tester"), []byte("/v1/widgets/x"), []byte(`{"name":"x"}`)), TTL: time.Hour}

	// The in-flight request holds its claim in an open transaction, like a
	// write that is still running.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := ClaimKey(ctx, tx, claim); err != nil {
		t.Fatalf("claim: %v", err)
	}

	replayDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		store.Replay(rec, httptest.NewRequest(http.MethodPut, "/v1/widgets/x", nil), claim, "/v1/widgets/")
		replayDone <- rec
	}()

	// The replay's read blocks on the open transaction until it commits.
	// Finish and commit the in-flight request.
	if err := Finish(ctx, tx, claim, http.StatusOK, map[string]string{"id": "widget-1", "name": "x"}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	select {
	case rec := <-replayDone:
		if rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" {
			t.Fatalf("replay = %d replayed=%q, want 200 with replay header", rec.Code, rec.Header().Get("Idempotency-Replayed"))
		}
		if rec.Header().Get("Location") != "/v1/widgets/widget-1" {
			t.Fatalf("Location = %q, want /v1/widgets/widget-1", rec.Header().Get("Location"))
		}
		if !strings.Contains(rec.Body.String(), "widget-1") {
			t.Fatalf("replay body = %s", rec.Body.String())
		}
	case <-time.After(replayWait):
		t.Fatal("replay did not return after the in-flight claim finished")
	}
}

// A committed pending row (the state between a claim and its finish when the
// two are observed from another connection) makes Lookup report ErrPending and
// makes Replay poll until the row is finished.
func TestReplayPollsUntilPendingRowFinishes(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	store := NewStore(pool, time.Hour)
	ctx := context.Background()
	claim := Claim{Key: "tester:pending-row", Hash: "hash-pending", TTL: time.Hour}

	if _, err := pool.Exec(ctx,
		"INSERT INTO idempotency_keys (key, request_hash, response_status, response_body, expires_at, pending) VALUES ($1, $2, NULL, NULL, now() + interval '1 hour', TRUE)",
		claim.Key, claim.Hash); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup(ctx, claim.Key, claim.Hash); !errors.Is(err, ErrPending) {
		t.Fatalf("lookup of a pending row = %v, want ErrPending", err)
	}

	replayDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		store.Replay(rec, httptest.NewRequest(http.MethodPut, "/v1/widgets/x", nil), claim, "/v1/widgets/")
		replayDone <- rec
	}()

	// The in-flight request finishes its row on another connection while the
	// replay is polling.
	time.Sleep(100 * time.Millisecond)
	if _, err := pool.Exec(ctx,
		"UPDATE idempotency_keys SET response_status = 200, response_body = $2, pending = FALSE WHERE key = $1",
		claim.Key, []byte(`{"id":"widget-2","name":"x"}`)); err != nil {
		t.Fatal(err)
	}

	select {
	case rec := <-replayDone:
		if rec.Code != http.StatusOK || rec.Header().Get("Idempotency-Replayed") != "true" {
			t.Fatalf("replay = %d replayed=%q, want 200 with replay header", rec.Code, rec.Header().Get("Idempotency-Replayed"))
		}
		if rec.Header().Get("Location") != "/v1/widgets/widget-2" {
			t.Fatalf("Location = %q", rec.Header().Get("Location"))
		}
	case <-time.After(replayWait):
		t.Fatal("replay did not pick up the finished row")
	}
}

// A key held in flight for a different request fingerprint is a conflict, not a
// wait.
func TestInFlightClaimWithDifferentHashIsConflict(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	store := NewStore(pool, time.Hour)
	ctx := context.Background()

	// Stage the pending row without an open transaction so the replay can read
	// it immediately rather than blocking on a row lock.
	if _, err := pool.Exec(ctx,
		"INSERT INTO idempotency_keys (key, request_hash, response_status, response_body, expires_at, pending) VALUES ($1, $2, NULL, NULL, now() + interval '1 hour', TRUE)",
		"tester:mixed", "hash-a"); err != nil {
		t.Fatal(err)
	}

	other := Claim{Key: "tester:mixed", Hash: "hash-b", TTL: time.Hour}
	rec := httptest.NewRecorder()
	store.Replay(rec, httptest.NewRequest(http.MethodPut, "/v1/widgets/x", nil), other, "/v1/widgets/")
	if rec.Code != http.StatusConflict {
		t.Fatalf("different in-flight request = %d, want 409", rec.Code)
	}
}

// A claim is released when its transaction rolls back, so the next request
// acquires it instead of waiting forever.
func TestRolledBackClaimIsReusable(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	store := NewStore(pool, time.Hour)
	ctx := context.Background()
	claim := Claim{Key: "tester:rolled-back", Hash: "hash-x", TTL: time.Hour}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := ClaimKey(ctx, tx, claim); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	if record, err := store.Lookup(ctx, claim.Key, claim.Hash); err != nil || record != nil {
		t.Fatalf("lookup after rollback = %v, %v, want no row", record, err)
	}

	// A fresh transaction can claim the same key.
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Rollback(ctx) }()
	if err := ClaimKey(ctx, tx2, claim); err != nil {
		t.Fatalf("re-claim after rollback: %v", err)
	}
}
