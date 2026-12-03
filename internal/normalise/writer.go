// Package normalise — writer.go
// Persists canonical job batches. Storage goes through the Store
// interface so tests can substitute an in-memory implementation while
// production uses the real Postgres implementation in internal/db.
package normalise

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/careerscout/careerscout/internal/db"
	"go.uber.org/zap"
)

// SourceRef identifies the data_sources row a batch belongs to.
type SourceRef struct {
	SourceID  string
	CompanyID string
	Endpoint  string
}

// Store abstracts job persistence. The Postgres implementation is
// pgStore (backed by db.Client); tests may substitute a fake.
//
// Contract:
//   - ResolveSource maps an endpoint URL to its data_sources row and
//     returns an error wrapping db.ErrSourceNotFound when the endpoint
//     is unknown — the message must then fail and stay redeliverable.
//   - WriteBatch applies the whole batch atomically: any error means
//     nothing was written.
type Store interface {
	ResolveSource(ctx context.Context, endpoint string) (SourceRef, error)
	WriteBatch(ctx context.Context, source SourceRef, jobs []CanonicalJob, seenAt time.Time) error
}

// Writer resolves sources and persists canonical job batches.
type Writer struct {
	store Store
	log   *zap.Logger
}

// NewWriter creates a Writer backed by the real Postgres client.
func NewWriter(dbClient *db.Client, log *zap.Logger) *Writer {
	return NewWriterWithStore(pgStore{client: dbClient}, log)
}

// NewWriterWithStore creates a Writer with an explicit storage backend.
func NewWriterWithStore(store Store, log *zap.Logger) *Writer {
	return &Writer{store: store, log: log}
}

// Write resolves the source for endpoint and atomically persists the
// batch. Any error — unknown source included — is returned to the
// caller so the message stays uncommitted and can be redelivered.
func (w *Writer) Write(ctx context.Context, endpoint string, jobs []CanonicalJob, seenAt time.Time) error {
	source, err := w.store.ResolveSource(ctx, endpoint)
	if err != nil {
		if errors.Is(err, db.ErrSourceNotFound) {
			w.log.Error("source endpoint not registered in data_sources — message will be redelivered",
				zap.String("endpoint", endpoint),
			)
		}
		return fmt.Errorf("normalise: resolve source: %w", err)
	}

	if err := w.store.WriteBatch(ctx, source, jobs, seenAt); err != nil {
		return fmt.Errorf("normalise: write batch: %w", err)
	}

	w.log.Info("job batch stored",
		zap.String("source_id", source.SourceID),
		zap.String("endpoint", source.Endpoint),
		zap.Int("job_count", len(jobs)),
	)
	return nil
}

// ── Postgres-backed Store ─────────────────────────────────────────────

// pgStore adapts db.Client to the Store interface.
type pgStore struct {
	client *db.Client
}

func (s pgStore) ResolveSource(ctx context.Context, endpoint string) (SourceRef, error) {
	src, err := s.client.GetDataSourceByEndpoint(ctx, endpoint)
	if err != nil {
		return SourceRef{}, err
	}
	return SourceRef{SourceID: src.ID, CompanyID: src.CompanyID, Endpoint: src.EndpointURL}, nil
}

func (s pgStore) WriteBatch(ctx context.Context, source SourceRef, jobs []CanonicalJob, seenAt time.Time) error {
	records := make([]db.JobRecord, 0, len(jobs))
	for _, j := range jobs {
		records = append(records, db.JobRecord{
			ExternalID:     j.ExternalJobID,
			Title:          j.Title,
			Location:       j.Location,
			SalaryMin:      salaryToInt(j.SalaryMin),
			SalaryMax:      salaryToInt(j.SalaryMax),
			SalaryCurrency: j.SalaryCurrency,
			ApplyURL:       j.ApplyURL,
			PostedAt:       j.PostedAt,
			RawJSON:        j.RawJSON,
		})
	}
	return s.client.WriteJobBatch(ctx, source.SourceID, source.CompanyID, records, seenAt)
}

// salaryToInt converts a best-effort parsed salary to the jobs table's
// INTEGER columns; non-positive values become NULL.
func salaryToInt(v float64) *int64 {
	if v <= 0 {
		return nil
	}
	n := int64(v + 0.5)
	return &n
}
