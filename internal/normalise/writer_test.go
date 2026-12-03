package normalise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/careerscout/careerscout/internal/db"
	"go.uber.org/zap"
)

// ── In-memory Store fake ────────────────────────────────────────────────

type capturedBatch struct {
	source SourceRef
	jobs   []CanonicalJob
	seenAt time.Time
}

type fakeStore struct {
	sources    map[string]SourceRef // endpoint → source
	batches    []capturedBatch
	writeErr   error // injected WriteBatch failure
	resolveErr error // injected ResolveSource failure
}

func (f *fakeStore) ResolveSource(_ context.Context, endpoint string) (SourceRef, error) {
	if f.resolveErr != nil {
		return SourceRef{}, f.resolveErr
	}
	src, ok := f.sources[endpoint]
	if !ok {
		return SourceRef{}, fmt.Errorf("%w: %q", db.ErrSourceNotFound, endpoint)
	}
	return src, nil
}

func (f *fakeStore) WriteBatch(_ context.Context, source SourceRef, jobs []CanonicalJob, seenAt time.Time) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.batches = append(f.batches, capturedBatch{source: source, jobs: jobs, seenAt: seenAt})
	return nil
}

// ── Helpers ─────────────────────────────────────────────────────────────

func testLogger(t *testing.T) *zap.Logger {
	t.Helper()
	return zap.NewNop()
}

func envelopeJSON(t *testing.T, env RawJobEnvelope) []byte {
	t.Helper()
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return b
}

const twoJobsPayload = `{"jobs": [
	{"id": "j1", "title": "Engineer", "location": "London", "applyUrl": "https://x/1", "salary": "USD 50,000 to 70,000"},
	{"id": "j2", "title": "Designer", "location": "Berlin", "applyUrl": "https://x/2"}
]}`

// ── Writer ──────────────────────────────────────────────────────────────

func TestWriterUnknownSourceFailsAndWritesNothing(t *testing.T) {
	store := &fakeStore{sources: map[string]SourceRef{}}
	w := NewWriterWithStore(store, testLogger(t))

	err := w.Write(context.Background(), "https://unknown.example/api", []CanonicalJob{{ExternalJobID: "j1"}}, time.Now())
	if err == nil {
		t.Fatal("expected error for unknown source endpoint")
	}
	if !errors.Is(err, db.ErrSourceNotFound) {
		t.Fatalf("expected ErrSourceNotFound, got %v", err)
	}
	if len(store.batches) != 0 {
		t.Fatalf("no batch may be written for an unknown source, got %d", len(store.batches))
	}
}

func TestWriterResolvesSourceAndWritesBatch(t *testing.T) {
	src := SourceRef{SourceID: "src-1", CompanyID: "co-1", Endpoint: "https://a.example/api"}
	store := &fakeStore{sources: map[string]SourceRef{src.Endpoint: src}}
	w := NewWriterWithStore(store, testLogger(t))

	seenAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	jobs := []CanonicalJob{{ExternalJobID: "j1", Title: "Engineer"}}
	if err := w.Write(context.Background(), src.Endpoint, jobs, seenAt); err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(store.batches) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(store.batches))
	}
	got := store.batches[0]
	if got.source.SourceID != "src-1" || got.source.CompanyID != "co-1" {
		t.Fatalf("batch attributed to wrong source: %+v", got.source)
	}
	if !got.seenAt.Equal(seenAt) {
		t.Fatalf("seenAt not propagated: %v", got.seenAt)
	}
}

func TestWriterBatchFailurePropagates(t *testing.T) {
	src := SourceRef{SourceID: "src-1", CompanyID: "co-1", Endpoint: "https://a.example/api"}
	store := &fakeStore{
		sources:  map[string]SourceRef{src.Endpoint: src},
		writeErr: errors.New("db exploded mid-batch"),
	}
	w := NewWriterWithStore(store, testLogger(t))

	err := w.Write(context.Background(), src.Endpoint, []CanonicalJob{{ExternalJobID: "j1"}}, time.Now())
	if err == nil {
		t.Fatal("write failure must propagate so the message stays redeliverable")
	}
}

// ── Consumer ────────────────────────────────────────────────────────────

func newTestConsumer(store Store) *Consumer {
	return NewConsumer(nil, NewNormaliser(zap.NewNop()), NewWriterWithStore(store, zap.NewNop()), zap.NewNop())
}

func TestConsumerMissingSourceEndpointFailsMessage(t *testing.T) {
	store := &fakeStore{sources: map[string]SourceRef{}}
	c := newTestConsumer(store)

	env := RawJobEnvelope{Domain: "a.example", CompanyID: "co-1", RawJSON: json.RawMessage(twoJobsPayload)}
	if err := c.process(context.Background(), envelopeJSON(t, env)); err == nil {
		t.Fatal("envelope without source_endpoint must fail the message")
	}
	if len(store.batches) != 0 {
		t.Fatal("nothing may be written without a source endpoint")
	}
}

func TestConsumerUnknownEndpointFailsMessage(t *testing.T) {
	store := &fakeStore{sources: map[string]SourceRef{}}
	c := newTestConsumer(store)

	env := RawJobEnvelope{
		Domain:         "a.example",
		SourceEndpoint: "https://ghost.example/api",
		RawJSON:        json.RawMessage(twoJobsPayload),
		CapturedAt:     time.Now(),
	}
	if err := c.process(context.Background(), envelopeJSON(t, env)); err == nil {
		t.Fatal("unknown source endpoint must fail the message so it can be redelivered")
	}
	if len(store.batches) != 0 {
		t.Fatal("no source-less jobs may be written")
	}
}

func TestConsumerHappyPathWritesResolvedBatch(t *testing.T) {
	src := SourceRef{SourceID: "src-1", CompanyID: "co-1", Endpoint: "https://a.example/api"}
	store := &fakeStore{sources: map[string]SourceRef{src.Endpoint: src}}
	c := newTestConsumer(store)

	captured := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	env := RawJobEnvelope{
		Domain:         "a.example",
		SourceEndpoint: src.Endpoint,
		RawJSON:        json.RawMessage(twoJobsPayload),
		CapturedAt:     captured,
	}
	if err := c.process(context.Background(), envelopeJSON(t, env)); err != nil {
		t.Fatalf("process: %v", err)
	}
	if len(store.batches) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(store.batches))
	}
	b := store.batches[0]
	if b.source.SourceID != "src-1" {
		t.Fatalf("wrong source: %+v", b.source)
	}
	if len(b.jobs) != 2 {
		t.Fatalf("expected 2 jobs, got %d", len(b.jobs))
	}
	if !b.seenAt.Equal(captured) {
		t.Fatalf("seenAt should come from the envelope, got %v", b.seenAt)
	}
}

func TestConsumerSkipsUnmappableRecordsButWritesTheRest(t *testing.T) {
	src := SourceRef{SourceID: "src-1", CompanyID: "co-1", Endpoint: "https://a.example/api"}
	store := &fakeStore{sources: map[string]SourceRef{src.Endpoint: src}}
	c := newTestConsumer(store)

	// Second record has no recognisable ID field → skipped.
	payload := `{"jobs": [
		{"id": "j1", "title": "Engineer"},
		{"title": "Mystery Job"},
		{"jobId": "j3", "title": "PM"}
	]}`
	env := RawJobEnvelope{Domain: "a.example", SourceEndpoint: src.Endpoint, RawJSON: json.RawMessage(payload), CapturedAt: time.Now()}
	if err := c.process(context.Background(), envelopeJSON(t, env)); err != nil {
		t.Fatalf("process: %v", err)
	}
	if len(store.batches) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(store.batches))
	}
	if got := len(store.batches[0].jobs); got != 2 {
		t.Fatalf("expected 2 mappable jobs, got %d", got)
	}
}

func TestConsumerWriteFailureFailsMessage(t *testing.T) {
	src := SourceRef{SourceID: "src-1", CompanyID: "co-1", Endpoint: "https://a.example/api"}
	store := &fakeStore{
		sources:  map[string]SourceRef{src.Endpoint: src},
		writeErr: errors.New("tx rolled back"),
	}
	c := newTestConsumer(store)

	env := RawJobEnvelope{Domain: "a.example", SourceEndpoint: src.Endpoint, RawJSON: json.RawMessage(twoJobsPayload), CapturedAt: time.Now()}
	if err := c.process(context.Background(), envelopeJSON(t, env)); err == nil {
		t.Fatal("write failure must fail the message so it is redelivered")
	}
}

// ── Normaliser ──────────────────────────────────────────────────────────

func TestNormaliserUnwrapsDoubleEncodedPayload(t *testing.T) {
	n := NewNormaliser(zap.NewNop())

	// The replay producer emits raw_json as a JSON string.
	inner, _ := json.Marshal(twoJobsPayload)
	env := RawJobEnvelope{Domain: "a.example", RawJSON: inner}

	jobs, err := n.Normalise(context.Background(), env)
	if err != nil {
		t.Fatalf("normalise: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("expected 2 jobs from double-encoded payload, got %d", len(jobs))
	}
	if jobs[0].ExternalJobID != "j1" || jobs[0].Title != "Engineer" {
		t.Fatalf("unexpected first job: %+v", jobs[0])
	}
	if jobs[0].SalaryMin != 50000 || jobs[0].SalaryMax != 70000 {
		t.Fatalf("salary not parsed: %+v", jobs[0])
	}
}
