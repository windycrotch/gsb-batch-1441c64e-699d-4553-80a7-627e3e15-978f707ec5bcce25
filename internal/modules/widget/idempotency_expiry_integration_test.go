//go:build integration

package widget

import (
	"context"
	"testing"
	"time"

	"github.com/y0f/gophling/v2/internal/auth"
	"github.com/y0f/gophling/v2/internal/idempotency"
	"github.com/y0f/gophling/v2/internal/testutil"
)

// Once the reaper purges an expired key, a retry with the same header value is
// a brand-new request: a new write happens rather than a replay, and the old
// stored response is gone.
func TestPurgedKeyIsTreatedAsANewRequest(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	store := idempotency.NewStore(pool, time.Hour)
	svc := NewService(NewRepository(pool))
	ctx := context.Background()
	admin := auth.Principal{Subject: "tester", Roles: []string{"admin"}}

	first, err := svc.Create(ctx, admin, Input{Name: "first", Status: "active"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	claim := idempotency.Claim{Key: "tester:purge-me", Hash: "hash-purge", TTL: -time.Minute}
	if _, err := svc.CreateIdempotent(ctx, admin, Input{Name: "idem", Status: "active"}, claim); err != nil {
		t.Fatalf("idempotent create: %v", err)
	}

	// The reaper (PurgeExpired) removes the expired key.
	removed, err := store.PurgeExpired(ctx)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if removed == 0 {
		t.Fatal("reaper removed no rows")
	}

	// Same key value, now a fresh request: it creates another widget instead
	// of replaying the stored response.
	again := idempotency.Claim{Key: "tester:purge-me", Hash: "hash-purge", TTL: time.Hour}
	second, err := svc.CreateIdempotent(ctx, admin, Input{Name: "second", Status: "active"}, again)
	if err != nil {
		t.Fatalf("create after purge: %v", err)
	}
	if second.ID == first.ID {
		t.Fatal("reused key after purge returned the first widget instead of creating one")
	}

	// A pending row whose request never finished is reclaimed by the same
	// purge once its TTL passes, so a crash cannot permanently hold the key.
	pending := idempotency.Claim{Key: "tester:crashed", Hash: "hash-crashed", TTL: -time.Minute}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := idempotency.ClaimKey(ctx, tx, pending); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PurgeExpired(ctx); err != nil {
		t.Fatalf("purge pending: %v", err)
	}
	if _, err := svc.CreateIdempotent(ctx, admin, Input{Name: "recovered", Status: "active"},
		idempotency.Claim{Key: "tester:crashed", Hash: "hash-crashed", TTL: time.Hour}); err != nil {
		t.Fatalf("reuse after pending row purged: %v", err)
	}
}
