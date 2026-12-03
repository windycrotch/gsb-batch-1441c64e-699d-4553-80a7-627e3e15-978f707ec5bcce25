package sync_test

import (
	"context"
	"errors"
	"fmt"
	stdsync "sync"
	"testing"
	"time"

	psync "github.com/rasadov/EcommerceAPI/payment/sync"
	"github.com/rasadov/EcommerceAPI/pkg/kafka/stream"
)

// memoryLedger is a goroutine-safe Ledger fake modelling the unique-key
// guarantees a SQL implementation provides.
type memoryLedger struct {
	mu      stdsync.Mutex
	records map[string]*psync.EventRecord
}

func newMemoryLedger() *memoryLedger {
	return &memoryLedger{records: make(map[string]*psync.EventRecord)}
}

func (l *memoryLedger) Get(_ context.Context, eventKey string) (*psync.EventRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.records[eventKey]
	if !ok {
		return nil, psync.ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

func (l *memoryLedger) CreateIfAbsent(_ context.Context, rec *psync.EventRecord) (*psync.EventRecord, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if existing, ok := l.records[rec.EventKey]; ok {
		cp := *existing
		return &cp, false, nil
	}
	cp := *rec
	l.records[rec.EventKey] = &cp
	return nil, true, nil
}

func (l *memoryLedger) MarkSucceeded(_ context.Context, eventKey string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.records[eventKey]
	if !ok {
		return psync.ErrNotFound
	}
	rec.Status = psync.StatusSucceeded
	return nil
}

func (l *memoryLedger) MarkDeadLettered(_ context.Context, eventKey, reason string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.records[eventKey]
	if !ok {
		return psync.ErrNotFound
	}
	rec.Status = psync.StatusDeadLettered
	rec.LastError = reason
	return nil
}

func (l *memoryLedger) IncrementAttempt(_ context.Context, eventKey, lastError string) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.records[eventKey]
	if !ok {
		return 0, psync.ErrNotFound
	}
	rec.Attempts++
	rec.LastError = lastError
	return rec.Attempts, nil
}

func (l *memoryLedger) status(eventKey string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec, ok := l.records[eventKey]; ok {
		return rec.Status
	}
	return ""
}

// fakeProvider counts side effects against the payment provider and local
// product records, and can be configured to fail temporarily.
type fakeProvider struct {
	mu stdsync.Mutex

	created      map[string]int
	updated      map[string]int
	deleted      map[string]int
	localUpserts int
	localDeletes int
	failUntil    map[string]int // productID -> number of calls to fail before succeeding
	callCount    map[string]int

	// failOpen, when non-nil, makes every call fail while it returns true. It
	// models an outage that spans a process restart.
	failOpen func() bool
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{
		created:   map[string]int{},
		updated:   map[string]int{},
		deleted:   map[string]int{},
		failUntil: map[string]int{},
		callCount: map[string]int{},
	}
}

var errProviderUnavailable = errors.New("payment provider unavailable")

func (f *fakeProvider) failNext(productID string, times int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failUntil[productID] = times
}

func (f *fakeProvider) shouldFail(productID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failOpen != nil && f.failOpen() {
		return true
	}
	remaining := f.failUntil[productID]
	if remaining <= 0 {
		return false
	}
	f.failUntil[productID] = remaining - 1
	return true
}

// RegisterProduct is retry-safe: if the provider already holds the product it
// only ensures the local record exists, mirroring the existence-check behaviour
// of the real adapter.
func (f *fakeProvider) RegisterProduct(_ context.Context, name string, priceCents int64, productID string) error {
	if f.shouldFail(productID) {
		return errProviderUnavailable
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.callCount[productID]++
	if _, exists := f.created[productID]; !exists {
		f.created[productID] = 1
	}
	f.localUpserts++
	return nil
}

func (f *fakeProvider) UpdateProduct(_ context.Context, productID, name string, priceCents int64) error {
	if f.shouldFail(productID) {
		return errProviderUnavailable
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updated[productID]++
	return nil
}

func (f *fakeProvider) DeleteProduct(_ context.Context, productID string) error {
	if f.shouldFail(productID) {
		return errProviderUnavailable
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted[productID]++
	f.localDeletes++
	return nil
}

func (f *fakeProvider) snapshot() (created, updated, deleted map[string]int, localUpserts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := func(m map[string]int) map[string]int {
		out := make(map[string]int, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	return cp(f.created), cp(f.updated), cp(f.deleted), f.localUpserts
}

func createdEvent(id, name string, price float64) []byte {
	return []byte(fmt.Sprintf(
		`{"type":"product_created","data":{"product_id":"%s","name":"%s","price":%f}}`,
		id, name, price))
}

func updatedEvent(id, name string, price float64) []byte {
	return []byte(fmt.Sprintf(
		`{"type":"product_updated","data":{"product_id":"%s","name":"%s","price":%f}}`,
		id, name, price))
}

func deletedEvent(id string) []byte {
	return []byte(fmt.Sprintf(`{"type":"product_deleted","data":{"product_id":"%s"}}`, id))
}

func streamMessage(offset int64, payload []byte) *stream.Message {
	return &stream.Message{Topic: "product_events", Partition: 0, Offset: offset, Value: payload}
}

func TestProcessor_DuplicateCreatedEventRegistersProviderOnce(t *testing.T) {
	ledger := newMemoryLedger()
	provider := newFakeProvider()
	processor := psync.NewProcessor(ledger, provider)
	ctx := context.Background()

	payload := createdEvent("p-1", "Camera", 9.99)
	key := psync.EventKey(payload)

	for i := 0; i < 3; i++ {
		if err := processor.HandleMessage(ctx, streamMessage(int64(i), payload)); err != nil {
			t.Fatalf("delivery %d failed: %v", i, err)
		}
	}

	created, _, _, localUpserts := provider.snapshot()
	if created["p-1"] != 1 {
		t.Fatalf("expected exactly one provider registration, got %d", created["p-1"])
	}
	if localUpserts != 1 {
		t.Fatalf("expected exactly one local product write, got %d", localUpserts)
	}
	if got := ledger.status(key); got != psync.StatusSucceeded {
		t.Fatalf("expected ledger status succeeded, got %q", got)
	}
}

func TestProcessor_RecoverableFailureRetriesThenSucceedsWithoutDuplicates(t *testing.T) {
	ledger := newMemoryLedger()
	provider := newFakeProvider()
	processor := psync.NewProcessor(ledger, provider).WithMaxAttempts(5)
	ctx := context.Background()

	payload := createdEvent("p-2", "Phone", 199.0)
	key := psync.EventKey(payload)
	provider.failNext("p-2", 2) // first two calls fail

	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		lastErr = processor.HandleMessage(ctx, streamMessage(0, payload))
		if lastErr == nil {
			break
		}
	}
	if lastErr != nil {
		t.Fatalf("event should eventually succeed: %v", lastErr)
	}

	rec, err := ledger.Get(ctx, key)
	if err != nil {
		t.Fatalf("ledger lookup: %v", err)
	}
	if rec.Attempts < 2 {
		t.Fatalf("expected failed attempts to be recorded, got %d", rec.Attempts)
	}
	if rec.Status != psync.StatusSucceeded {
		t.Fatalf("expected succeeded status, got %q", rec.Status)
	}

	created, _, _, localUpserts := provider.snapshot()
	if created["p-2"] != 1 || localUpserts != 1 {
		t.Fatalf("retry path must not duplicate provider/local records: created=%d upserts=%d",
			created["p-2"], localUpserts)
	}
}

func TestProcessor_PermanentFailureReachesExplicitGiveUpCondition(t *testing.T) {
	ledger := newMemoryLedger()
	provider := newFakeProvider()
	processor := psync.NewProcessor(ledger, provider).WithMaxAttempts(3)
	ctx := context.Background()

	payload := deletedEvent("p-3")
	key := psync.EventKey(payload)
	provider.failNext("p-3", 1000) // never recovers

	var gaveUp bool
	for i := 0; i < 5; i++ {
		err := processor.HandleMessage(ctx, streamMessage(0, payload))
		if err == nil {
			gaveUp = true
			break
		}
	}
	if !gaveUp {
		t.Fatal("processor did not acknowledge after reaching max attempts")
	}

	rec, err := ledger.Get(ctx, key)
	if err != nil {
		t.Fatalf("ledger lookup: %v", err)
	}
	if rec.Status != psync.StatusDeadLettered {
		t.Fatalf("expected dead-letter status, got %q", rec.Status)
	}
	if rec.Attempts < 3 {
		t.Fatalf("expected at least 3 attempts before giving up, got %d", rec.Attempts)
	}
	if rec.LastError == "" {
		t.Fatal("dead-letter row must retain the failure reason")
	}

	// Re-delivery of a dead-lettered message is acknowledged and never retried.
	if err := processor.HandleMessage(ctx, streamMessage(1, payload)); err != nil {
		t.Fatalf("dead-lettered redelivery should be acknowledged, got %v", err)
	}
	if _, _, deleted, _ := provider.snapshot(); deleted["p-3"] != 0 {
		t.Fatal("dead-lettered event must not invoke the provider again")
	}
}

func TestProcessor_CrashMidProcessingIsReplayedIdempotently(t *testing.T) {
	ledger := newMemoryLedger()
	provider := newFakeProvider()
	processor := psync.NewProcessor(ledger, provider)
	ctx := context.Background()

	payload := createdEvent("p-4", "Watch", 49.5)
	key := psync.EventKey(payload)

	// Simulate a first attempt that claimed the ledger row but died before
	// completion, leaving the record in "processing".
	if _, _, err := ledger.CreateIfAbsent(ctx, &psync.EventRecord{
		EventKey:  key,
		EventType: psync.TypeProductCreated,
		ProductID: "p-4",
		Payload:   payload,
		Status:    psync.StatusProcessing,
	}); err != nil {
		t.Fatal(err)
	}

	if err := processor.HandleMessage(ctx, streamMessage(0, payload)); err != nil {
		t.Fatalf("replay after crash failed: %v", err)
	}

	rec, err := ledger.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != psync.StatusSucceeded {
		t.Fatalf("replayed event should finish succeeded, got %q", rec.Status)
	}
	created, _, _, localUpserts := provider.snapshot()
	if created["p-4"] != 1 || localUpserts != 1 {
		t.Fatalf("crash replay must not double-register: created=%d upserts=%d",
			created["p-4"], localUpserts)
	}
}

func TestProcessor_DistinctEventsForSameProductAreAllApplied(t *testing.T) {
	ledger := newMemoryLedger()
	provider := newFakeProvider()
	processor := psync.NewProcessor(ledger, provider)
	ctx := context.Background()

	events := [][]byte{
		createdEvent("p-5", "Lamp", 10.0),
		updatedEvent("p-5", "Lamp v2", 12.0),
		updatedEvent("p-5", "Lamp v3", 14.0),
	}
	for i, payload := range events {
		if err := processor.HandleMessage(ctx, streamMessage(int64(i), payload)); err != nil {
			t.Fatalf("event %d failed: %v", i, err)
		}
		// Redelivery of the same payload must be a no-op.
		if err := processor.HandleMessage(ctx, streamMessage(int64(i), payload)); err != nil {
			t.Fatalf("redelivery %d failed: %v", i, err)
		}
	}

	created, updated, _, _ := provider.snapshot()
	if created["p-5"] != 1 {
		t.Fatalf("expected one create, got %d", created["p-5"])
	}
	if updated["p-5"] != 2 {
		t.Fatalf("expected two distinct updates, got %d", updated["p-5"])
	}
}

func TestProcessor_InvalidAndMalformedMessagesAreDeadLettered(t *testing.T) {
	ledger := newMemoryLedger()
	provider := newFakeProvider()
	processor := psync.NewProcessor(ledger, provider).WithMaxAttempts(2)
	ctx := context.Background()

	malformed := streamMessage(0, []byte("{not json"))
	if err := processor.HandleMessage(ctx, malformed); err != nil {
		t.Fatalf("malformed message must be acknowledged after dead-lettering: %v", err)
	}

	missingFields := streamMessage(1, []byte(`{"type":"product_created","data":{}}`))
	if err := processor.HandleMessage(ctx, missingFields); err != nil {
		t.Fatalf("invalid message must be acknowledged after dead-lettering: %v", err)
	}

	unknownType := streamMessage(2, []byte(`{"type":"product_teleported","data":{"product_id":"p-6"}}`))
	if err := processor.HandleMessage(ctx, unknownType); err != nil {
		t.Fatalf("unknown event type must be dead-lettered and acknowledged: %v", err)
	}

	deadLetters := 0
	for _, rec := range ledger.records {
		if rec.Status == psync.StatusDeadLettered {
			deadLetters++
		}
	}
	if deadLetters != 3 {
		t.Fatalf("expected 3 dead-letter rows, got %d", deadLetters)
	}
}

func TestProcessor_EndToEndWithStreamRestartAndRedelivery(t *testing.T) {
	ledger := newMemoryLedger()
	provider := newFakeProvider()
	processor := psync.NewProcessor(ledger, provider).WithMaxAttempts(100)

	payload := createdEvent("p-7", "Tablet", 299.0)
	key := psync.EventKey(payload)

	// Provider outage lasts until the simulated restart; attempts must keep
	// retrying without acknowledging the message.
	outage := true
	provider.failOpen = func() bool { return outage }

	source := stream.NewMemoryMessageSource("product_events", map[int32][]*stream.Message{
		0: {streamMessage(0, payload)},
	})

	noBackoff := stream.WithRetryBackoff(func(int) time.Duration { return time.Millisecond })

	// First run: cancel while the provider is still failing.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- stream.Run(ctx, source, "product_events", processor.HandleMessage, noBackoff)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("first run did not stop")
	}

	if got := source.CommittedOffset(0); got != -1 && got != 0 {
		t.Fatalf("failing message must not be acknowledged, committed=%d", got)
	}

	// Restart with the provider recovered: the same event is redelivered from
	// the untouched offset and now succeeds exactly once.
	outage = false
	source.Reopen()
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() {
		done2 <- stream.Run(ctx2, source, "product_events", processor.HandleMessage, noBackoff)
	}()
	wait := time.After(2 * time.Second)
	for source.CommittedOffset(0) != 1 {
		select {
		case <-wait:
			t.Fatal("restarted consumer did not acknowledge the message")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel2()
	<-done2

	rec, err := ledger.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != psync.StatusSucceeded {
		t.Fatalf("expected eventual success, got %q", rec.Status)
	}
	created, _, _, localUpserts := provider.snapshot()
	if created["p-7"] != 1 || localUpserts != 1 {
		t.Fatalf("at-least-once redelivery must converge to one side effect: created=%d upserts=%d",
			created["p-7"], localUpserts)
	}
}
