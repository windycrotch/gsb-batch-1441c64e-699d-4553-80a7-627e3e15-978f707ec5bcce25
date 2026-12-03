//go:build integration

package widget

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/y0f/gophling/v2/internal/auth"
	"github.com/y0f/gophling/v2/internal/idempotency"
	"github.com/y0f/gophling/v2/internal/testutil"
)

func idemAdmin() auth.Principal {
	return auth.Principal{Subject: "tester", Roles: []string{"admin"}}
}

func idemKeyState(t *testing.T, pool *pgxpool.Pool, key string) (pending bool, status *int) {
	t.Helper()
	var gotPending bool
	var gotStatus *int
	err := pool.QueryRow(context.Background(),
		"SELECT pending, response_status FROM idempotency_keys WHERE key = $1", key).Scan(&gotPending, &gotStatus)
	if err != nil {
		t.Fatalf("read idempotency key %q: %v", key, err)
	}
	return gotPending, gotStatus
}

func outboxCount(t *testing.T, pool *pgxpool.Pool, aggregateID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		"SELECT count(*) FROM outbox_messages WHERE aggregate_id = $1", aggregateID).Scan(&n); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	return n
}

// An idempotent update performed twice with the same claim changes the widget
// once and enqueues a single update event.
func TestIdempotentUpdateReplaysWithoutDuplicateChangeOrEvent(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	svc := NewService(NewRepository(pool))
	ctx := context.Background()
	admin := idemAdmin()

	created, err := svc.Create(ctx, admin, Input{Name: "alpha", Status: "active"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	claim := idempotency.Claim{Key: "tester:update-1", Hash: "hash-update-1", TTL: time.Hour}

	first, err := svc.UpdateIdempotent(ctx, admin, created.ID, Input{Name: "beta", Status: "archived"}, claim)
	if err != nil {
		t.Fatalf("first idempotent update: %v", err)
	}
	if first.Name != "beta" {
		t.Fatalf("first update name = %q, want beta", first.Name)
	}
	// The finished row stores the 200 and is no longer pending.
	pending, status := idemKeyState(t, pool, claim.Key)
	if pending || status == nil || *status != 200 {
		t.Fatalf("key state pending=%v status=%v, want finished 200", pending, status)
	}

	if _, err := svc.UpdateIdempotent(ctx, admin, created.ID, Input{Name: "gamma", Status: "active"}, claim); !errors.Is(err, idempotency.ErrReserved) {
		t.Fatalf("replay attempt = %v, want ErrReserved", err)
	}

	got, err := svc.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Name != "beta" || got.Status != "archived" {
		t.Fatalf("widget changed on replay: %+v", got)
	}
	if n := outboxCount(t, pool, created.ID); n != 2 { // created + one updated
		t.Fatalf("outbox rows = %d, want 2", n)
	}
}

// Replaying an idempotent delete returns the stored success and never emits a
// second deletion event.
func TestIdempotentDeleteReplaysWithoutDuplicateEvent(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	svc := NewService(NewRepository(pool))
	ctx := context.Background()
	admin := idemAdmin()

	created, err := svc.Create(ctx, admin, Input{Name: "alpha", Status: "active"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	claim := idempotency.Claim{Key: "tester:delete-1", Hash: "hash-delete-1", TTL: time.Hour}

	if err := svc.DeleteIdempotent(ctx, admin, created.ID, claim); err != nil {
		t.Fatalf("first idempotent delete: %v", err)
	}
	pending, status := idemKeyState(t, pool, claim.Key)
	if pending || status == nil || *status != 204 {
		t.Fatalf("key state pending=%v status=%v, want finished 204", pending, status)
	}
	if err := svc.DeleteIdempotent(ctx, admin, created.ID, claim); !errors.Is(err, idempotency.ErrReserved) {
		t.Fatalf("replay attempt = %v, want ErrReserved", err)
	}
	if n := outboxCount(t, pool, created.ID); n != 2 { // created + one deleted
		t.Fatalf("outbox rows = %d, want 2", n)
	}
}

// A delete of a missing widget rolls the claim back too, so the same key can be
// used again once a widget exists.
func TestIdempotentDeleteOfMissingWidgetReleasesKey(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	svc := NewService(NewRepository(pool))
	ctx := context.Background()
	admin := idemAdmin()
	claim := idempotency.Claim{Key: "tester:delete-missing", Hash: "hash-delete-missing", TTL: time.Hour}

	missing := uuid.New()
	if err := svc.DeleteIdempotent(ctx, admin, missing, claim); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing = %v, want ErrNotFound", err)
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM idempotency_keys WHERE key = $1", claim.Key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("failed delete left %d idempotency rows, want 0", n)
	}

	created, err := svc.Create(ctx, admin, Input{Name: "alpha", Status: "active"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.DeleteIdempotent(ctx, admin, created.ID, claim); err != nil {
		t.Fatalf("retry of released key = %v, want success", err)
	}
}

// An update of a missing widget rolls the claim back and leaves no event.
func TestIdempotentUpdateOfMissingWidgetReleasesKey(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	svc := NewService(NewRepository(pool))
	ctx := context.Background()
	admin := idemAdmin()
	claim := idempotency.Claim{Key: "tester:update-missing", Hash: "hash-update-missing", TTL: time.Hour}

	if _, err := svc.UpdateIdempotent(ctx, admin, uuid.New(), Input{Name: "x", Status: "active"}, claim); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing = %v, want ErrNotFound", err)
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM idempotency_keys WHERE key = $1", claim.Key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("failed update left %d idempotency rows, want 0", n)
	}
	if events := outboxEvents(t, pool, uuid.New()); len(events) != 0 {
		t.Fatalf("failed update emitted events: %+v", events)
	}
}

// A key whose TTL has expired but has not yet been purged is reclaimed by a new
// update or delete rather than blocking as reserved.
func TestIdempotentUpdateAndDeleteReclaimExpiredKey(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	svc := NewService(NewRepository(pool))
	ctx := context.Background()
	admin := idemAdmin()

	created, err := svc.Create(ctx, admin, Input{Name: "alpha", Status: "active"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	expired := idempotency.Claim{Key: "tester:reclaimed", Hash: "hash-old", TTL: -time.Minute}
	if _, err := svc.UpdateIdempotent(ctx, admin, created.ID, Input{Name: "stale", Status: "active"}, expired); err != nil {
		t.Fatalf("expired-claim update: %v", err)
	}

	fresh := idempotency.Claim{Key: "tester:reclaimed", Hash: "hash-new", TTL: time.Hour}
	if _, err := svc.UpdateIdempotent(ctx, admin, created.ID, Input{Name: "fresh", Status: "archived"}, fresh); err != nil {
		t.Fatalf("reclaim on update: %v", err)
	}
	if err := svc.DeleteIdempotent(ctx, admin, created.ID, fresh); !errors.Is(err, idempotency.ErrReserved) {
		t.Fatalf("live key reuse = %v, want ErrReserved", err)
	}

	// Let the key's TTL pass (the reaper has not run), then a delete with the
	// same key value reclaims it.
	if _, err := pool.Exec(ctx, "UPDATE idempotency_keys SET expires_at = now() - interval '1 minute' WHERE key = $1", fresh.Key); err != nil {
		t.Fatal(err)
	}
	other, err := svc.Create(ctx, admin, Input{Name: "beta", Status: "active"})
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	reclaimed := idempotency.Claim{Key: "tester:reclaimed", Hash: "hash-newer", TTL: time.Hour}
	if err := svc.DeleteIdempotent(ctx, admin, other.ID, reclaimed); err != nil {
		t.Fatalf("reclaim on delete: %v", err)
	}
}

// Two concurrent idempotent updates with the same claim: exactly one performs
// the write, and the loser's transaction rolls back.
func TestConcurrentIdempotentUpdateWritesOnce(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	svc := NewService(NewRepository(pool))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin := idemAdmin()

	created, err := svc.Create(ctx, admin, Input{Name: "alpha", Status: "active"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	claim := idempotency.Claim{Key: "tester:concurrent-update", Hash: "hash-concurrent", TTL: time.Hour}

	const n = 4
	errs := make(chan error, n)
	for range n {
		go func() {
			_, err := svc.UpdateIdempotent(ctx, admin, created.ID, Input{Name: "beta", Status: "archived"}, claim)
			errs <- err
		}()
	}
	var reserved, succeeded int
	for range n {
		err := <-errs
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, idempotency.ErrReserved):
			reserved++
		default:
			t.Fatalf("concurrent update returned unexpected error: %v", err)
		}
	}
	if succeeded != 1 || reserved != n-1 {
		t.Fatalf("succeeded=%d reserved=%d, want 1 and %d", succeeded, reserved, n-1)
	}
	if n := outboxCount(t, pool, created.ID); n != 2 {
		t.Fatalf("outbox rows = %d, want 2", n)
	}
}
