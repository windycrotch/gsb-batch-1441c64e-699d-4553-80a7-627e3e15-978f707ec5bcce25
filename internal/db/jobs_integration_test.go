// jobs_integration_test.go — exercises WriteJobBatch against a real
// Postgres. Set TEST_DATABASE_URL to a scratch database to enable:
//
//	TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5432/careerscout_test?sslmode=disable go test ./internal/db/ -run Integration -v
//
// The test creates the tables it needs (IF NOT EXISTS, matching
// migrations/005_new_data_layer.sql) and cleans up its own rows.
package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func integrationClient(t *testing.T) (*Client, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping Postgres integration test")
	}
	ctx := context.Background()
	c, err := New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(c.Close)
	return c, ctx
}

const integrationDDL = `
CREATE EXTENSION IF NOT EXISTS "uuid-ossp";

CREATE TABLE IF NOT EXISTS companies (
    id         UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    domain     TEXT NOT NULL UNIQUE,
    name       TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS data_sources (
    id              UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    public_ref      TEXT UNIQUE NOT NULL,
    company_id      UUID NOT NULL REFERENCES companies(id),
    discovery_method TEXT NOT NULL DEFAULT 'test',
    discovery_tier  TEXT NOT NULL DEFAULT 'tier1',
    endpoint_url    TEXT NOT NULL UNIQUE,
    status          TEXT NOT NULL DEFAULT 'active',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS jobs (
    id              UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    company_id      UUID NOT NULL REFERENCES companies(id),
    source_id       UUID NOT NULL REFERENCES data_sources(id),
    external_id     TEXT NOT NULL,
    title           TEXT NOT NULL,
    title_normalized TEXT GENERATED ALWAYS AS (lower(regexp_replace(title, '[^a-zA-Z0-9\s]', '', 'g'))) STORED,
    location_raw    TEXT,
    salary_min      INTEGER,
    salary_max      INTEGER,
    salary_currency TEXT,
    apply_url       TEXT,
    posted_at       TIMESTAMPTZ,
    first_seen_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    fetched_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    is_active       BOOLEAN DEFAULT TRUE,
    deactivated_at  TIMESTAMPTZ,
    raw_json        JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(source_id, external_id)
);
`

// setupSource creates the schema, one company and one data_source with a
// unique endpoint, and registers cleanup of all rows it created.
func setupSource(t *testing.T, c *Client, ctx context.Context) (sourceID, companyID, endpoint string) {
	t.Helper()
	if _, err := c.pool.Exec(ctx, integrationDDL); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	domain := "integration-" + suffix + ".example"
	endpoint = "https://" + domain + "/api/jobs"

	if err := c.pool.QueryRow(ctx, `INSERT INTO companies (domain) VALUES ($1) RETURNING id`, domain).Scan(&companyID); err != nil {
		t.Fatalf("insert company: %v", err)
	}
	if err := c.pool.QueryRow(ctx,
		`INSERT INTO data_sources (public_ref, company_id, endpoint_url) VALUES ($1, $2, $3) RETURNING id`,
		"ref_"+suffix, companyID, endpoint,
	).Scan(&sourceID); err != nil {
		t.Fatalf("insert data source: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx := context.Background()
		c.pool.Exec(cleanCtx, `DELETE FROM jobs WHERE source_id = $1`, sourceID)  //nolint:errcheck
		c.pool.Exec(cleanCtx, `DELETE FROM data_sources WHERE id = $1`, sourceID) //nolint:errcheck
		c.pool.Exec(cleanCtx, `DELETE FROM companies WHERE id = $1`, companyID)   //nolint:errcheck
	})
	return sourceID, companyID, endpoint
}

type jobRow struct {
	title       string
	location    string
	isActive    bool
	firstSeenAt time.Time
	lastSeenAt  time.Time
	deactivated *time.Time
}

func readJob(t *testing.T, c *Client, ctx context.Context, sourceID, externalID string) *jobRow {
	t.Helper()
	var r jobRow
	err := c.pool.QueryRow(ctx,
		`SELECT title, COALESCE(location_raw,''), is_active, first_seen_at, last_seen_at, deactivated_at
		 FROM jobs WHERE source_id = $1 AND external_id = $2`, sourceID, externalID).
		Scan(&r.title, &r.location, &r.isActive, &r.firstSeenAt, &r.lastSeenAt, &r.deactivated)
	if err != nil {
		return nil
	}
	return &r
}

func countJobs(t *testing.T, c *Client, ctx context.Context, sourceID string) int {
	t.Helper()
	var n int
	if err := c.pool.QueryRow(ctx, `SELECT COUNT(*) FROM jobs WHERE source_id = $1`, sourceID).Scan(&n); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	return n
}

func TestIntegrationResolveSource(t *testing.T) {
	c, ctx := integrationClient(t)
	sourceID, companyID, endpoint := setupSource(t, c, ctx)

	src, err := c.GetDataSourceByEndpoint(ctx, endpoint)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if src.ID != sourceID || src.CompanyID != companyID {
		t.Fatalf("wrong source resolved: %+v", src)
	}

	if _, err := c.GetDataSourceByEndpoint(ctx, "https://nope.example/x"); err == nil {
		t.Fatal("expected ErrSourceNotFound")
	} else if !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("expected ErrSourceNotFound, got %v", err)
	}
}

func TestIntegrationUpsertRedeliveryAndDeactivation(t *testing.T) {
	c, ctx := integrationClient(t)
	sourceID, companyID, _ := setupSource(t, c, ctx)

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	batch := []JobRecord{
		{ExternalID: "j1", Title: "Engineer", Location: "London", RawJSON: []byte(`{"id":"j1"}`)},
		{ExternalID: "j2", Title: "Designer", Location: "Berlin", RawJSON: []byte(`{"id":"j2"}`)},
	}
	if err := c.WriteJobBatch(ctx, sourceID, companyID, batch, t1); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if n := countJobs(t, c, ctx, sourceID); n != 2 {
		t.Fatalf("expected 2 jobs, got %d", n)
	}
	first := readJob(t, c, ctx, sourceID, "j1")
	if first == nil || !first.isActive {
		t.Fatal("j1 should exist and be active")
	}

	// Redeliver the exact same message — must converge to the same state.
	if err := c.WriteJobBatch(ctx, sourceID, companyID, batch, t1); err != nil {
		t.Fatalf("redelivery write: %v", err)
	}
	if n := countJobs(t, c, ctx, sourceID); n != 2 {
		t.Fatalf("redelivery must not duplicate rows, got %d", n)
	}
	again := readJob(t, c, ctx, sourceID, "j1")
	if !again.firstSeenAt.Equal(first.firstSeenAt) {
		t.Fatalf("first_seen_at overwritten: %v → %v", first.firstSeenAt, again.firstSeenAt)
	}
	if !again.lastSeenAt.Equal(first.lastSeenAt) {
		t.Fatalf("last_seen_at changed on identical redelivery: %v → %v", first.lastSeenAt, again.lastSeenAt)
	}

	// Next fetch: j1 updated, j2 gone, j3 new.
	t2 := t1.Add(time.Hour)
	batch2 := []JobRecord{
		{ExternalID: "j1", Title: "Senior Engineer", Location: "Remote", RawJSON: []byte(`{"id":"j1","v":2}`)},
		{ExternalID: "j3", Title: "PM", RawJSON: []byte(`{"id":"j3"}`)},
	}
	if err := c.WriteJobBatch(ctx, sourceID, companyID, batch2, t2); err != nil {
		t.Fatalf("second write: %v", err)
	}
	if n := countJobs(t, c, ctx, sourceID); n != 3 {
		t.Fatalf("expected 3 jobs (j2 deactivated, not deleted), got %d", n)
	}

	j1 := readJob(t, c, ctx, sourceID, "j1")
	if j1.title != "Senior Engineer" || j1.location != "Remote" {
		t.Fatalf("j1 not updated: %+v", j1)
	}
	if !j1.firstSeenAt.Equal(first.firstSeenAt) {
		t.Fatal("first_seen_at must be preserved across updates")
	}
	if j1.lastSeenAt.Before(j1.firstSeenAt) {
		t.Fatal("last_seen_at must be >= first_seen_at")
	}

	j2 := readJob(t, c, ctx, sourceID, "j2")
	if j2 == nil || j2.isActive {
		t.Fatal("j2 disappeared from the fetch and must be inactive, not deleted")
	}
	if j2.deactivated == nil {
		t.Fatal("j2 must carry deactivated_at")
	}

	// Stale redelivery of an OLD message must not move last_seen_at backwards.
	if err := c.WriteJobBatch(ctx, sourceID, companyID, batch, t1); err != nil {
		t.Fatalf("stale write: %v", err)
	}
	j1AfterStale := readJob(t, c, ctx, sourceID, "j1")
	if j1AfterStale.lastSeenAt.Before(j1.lastSeenAt) {
		t.Fatalf("last_seen_at went backwards: %v → %v", j1.lastSeenAt, j1AfterStale.lastSeenAt)
	}
}

func TestIntegrationBatchIsAtomic(t *testing.T) {
	c, ctx := integrationClient(t)
	sourceID, companyID, _ := setupSource(t, c, ctx)

	good := JobRecord{ExternalID: "ok", Title: "Good", RawJSON: []byte(`{"id":"ok"}`)}
	bad := JobRecord{ExternalID: "bad", Title: "Bad", RawJSON: []byte(`this is not json`)}

	err := c.WriteJobBatch(ctx, sourceID, companyID, []JobRecord{good, bad}, time.Now())
	if err == nil {
		t.Fatal("batch containing an invalid row must fail")
	}
	if n := countJobs(t, c, ctx, sourceID); n != 0 {
		t.Fatalf("failed batch must roll back entirely, found %d rows", n)
	}
}

func TestIntegrationConcurrentBatchesSameSource(t *testing.T) {
	c, ctx := integrationClient(t)
	sourceID, companyID, _ := setupSource(t, c, ctx)

	seenAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	const workers = 8

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			// Every worker upserts the SAME external IDs — the end state
			// must still be exactly one row per external_id.
			jobs := []JobRecord{
				{ExternalID: "shared-1", Title: fmt.Sprintf("T%d", w), RawJSON: []byte(`{"id":"shared-1"}`)},
				{ExternalID: "shared-2", Title: fmt.Sprintf("T%d", w), RawJSON: []byte(`{"id":"shared-2"}`)},
			}
			if err := c.WriteJobBatch(ctx, sourceID, companyID, jobs, seenAt); err != nil {
				errs <- err
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}

	if n := countJobs(t, c, ctx, sourceID); n != 2 {
		t.Fatalf("concurrent batches must converge to one row per external_id, got %d", n)
	}
}
