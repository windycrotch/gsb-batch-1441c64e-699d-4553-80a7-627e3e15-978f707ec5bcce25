// jobs.go — Persistence for the normalisation pipeline (Team 7).
//
// Resolves data_sources rows by endpoint URL and writes canonical job
// batches to the jobs table. Every batch is written in a single
// transaction: either all jobs in the batch take effect or none do.
// Batches for the same source are serialised with a row lock on the
// data_sources row so concurrent consumers cannot interleave.
package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrSourceNotFound is returned when no data_sources row exists for an
// endpoint URL. Callers must treat this as a message-level failure: the
// envelope cannot be written without a source and must remain
// redeliverable.
var ErrSourceNotFound = errors.New("db: no data_sources row for endpoint")

// DataSource is the subset of data_sources needed by the jobs writer.
type DataSource struct {
	ID          string
	CompanyID   string
	EndpointURL string
}

// JobRecord is one canonical job to persist. The normalise package maps
// its CanonicalJob onto this struct so db never imports normalise.
type JobRecord struct {
	ExternalID     string
	Title          string
	Location       string
	SalaryMin      *int64
	SalaryMax      *int64
	SalaryCurrency string
	ApplyURL       string
	PostedAt       *time.Time
	RawJSON        []byte
}

// GetDataSourceByEndpoint resolves a data_sources row by its endpoint URL.
// Returns ErrSourceNotFound when the endpoint is unknown.
func (c *Client) GetDataSourceByEndpoint(ctx context.Context, endpoint string) (*DataSource, error) {
	const q = `
		SELECT id, company_id, endpoint_url
		FROM data_sources
		WHERE endpoint_url = $1
		LIMIT 1
	`
	var s DataSource
	err := c.pool.QueryRow(ctx, q, endpoint).Scan(&s.ID, &s.CompanyID, &s.EndpointURL)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: %q", ErrSourceNotFound, endpoint)
		}
		return nil, fmt.Errorf("db: resolve source for endpoint %q: %w", endpoint, err)
	}
	return &s, nil
}

// WriteJobBatch atomically applies one fetch batch for a single source:
//
//   - every record is upserted on (source_id, external_id); first_seen_at
//     is set on insert and never overwritten, last_seen_at only moves
//     forward (GREATEST), and a reappearing job is reactivated;
//   - jobs of this source that are absent from the batch are marked
//     inactive (is_active = FALSE) rather than deleted;
//   - the whole batch runs in one transaction — any failure rolls back
//     every row, so a crashed or cancelled service never leaves half a
//     batch behind and the message can be redelivered;
//   - batches for the same source are serialised with SELECT ... FOR
//     UPDATE on the data_sources row, so two concurrent consumers
//     processing the same source cannot interleave upserts/deactivations.
//
// seenAt is the capture timestamp from the message envelope; it makes
// redelivery of the same message converge to the same row state.
func (c *Client) WriteJobBatch(ctx context.Context, sourceID, companyID string, jobs []JobRecord, seenAt time.Time) error {
	if seenAt.IsZero() {
		seenAt = time.Now()
	}

	tx, err := c.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("db: begin job batch tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after Commit

	// Serialise concurrent batches for this source.
	if _, err := tx.Exec(ctx, `SELECT id FROM data_sources WHERE id = $1 FOR UPDATE`, sourceID); err != nil {
		return fmt.Errorf("db: lock source %s: %w", sourceID, err)
	}

	const upsert = `
		INSERT INTO jobs (
			company_id, source_id, external_id, title,
			location_raw, salary_min, salary_max, salary_currency,
			apply_url, posted_at, raw_json,
			first_seen_at, last_seen_at, fetched_at,
			is_active, deactivated_at, updated_at
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8,
			$9, $10, $11,
			$12, $12, $12,
			TRUE, NULL, NOW()
		)
		ON CONFLICT (source_id, external_id) DO UPDATE SET
			title           = COALESCE(NULLIF(EXCLUDED.title, ''), jobs.title),
			location_raw    = EXCLUDED.location_raw,
			salary_min      = EXCLUDED.salary_min,
			salary_max      = EXCLUDED.salary_max,
			salary_currency = EXCLUDED.salary_currency,
			apply_url       = EXCLUDED.apply_url,
			posted_at       = COALESCE(EXCLUDED.posted_at, jobs.posted_at),
			raw_json        = EXCLUDED.raw_json,
			last_seen_at    = GREATEST(jobs.last_seen_at, EXCLUDED.last_seen_at),
			fetched_at      = GREATEST(jobs.fetched_at, EXCLUDED.fetched_at),
			is_active       = TRUE,
			deactivated_at  = NULL,
			updated_at      = NOW()
	`
	externalIDs := make([]string, 0, len(jobs))
	for _, j := range jobs {
		if _, err := tx.Exec(ctx, upsert,
			companyID, sourceID, j.ExternalID, j.Title,
			j.Location, j.SalaryMin, j.SalaryMax, j.SalaryCurrency,
			j.ApplyURL, j.PostedAt, j.RawJSON,
			seenAt,
		); err != nil {
			return fmt.Errorf("db: upsert job %s/%s: %w", sourceID, j.ExternalID, err)
		}
		externalIDs = append(externalIDs, j.ExternalID)
	}

	// Mark jobs that disappeared from this fetch as inactive. Never delete.
	const deactivate = `
		UPDATE jobs
		SET is_active = FALSE, deactivated_at = NOW(), updated_at = NOW()
		WHERE source_id = $1
		  AND is_active
		  AND NOT (external_id = ANY($2))
	`
	if _, err := tx.Exec(ctx, deactivate, sourceID, externalIDs); err != nil {
		return fmt.Errorf("db: deactivate missing jobs for source %s: %w", sourceID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("db: commit job batch for source %s: %w", sourceID, err)
	}
	return nil
}
