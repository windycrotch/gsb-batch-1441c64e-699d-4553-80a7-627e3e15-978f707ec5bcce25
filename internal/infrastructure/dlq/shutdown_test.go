package dlq

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/emoss08/gtc/internal/core/domain"
)

// TestManagerShutdownGateRejectsMutations verifies the stopping lifecycle:
// after BeginShutdown the mutation gate is closed, Retry/RetryAll/Discard
// fail with ErrShuttingDown and the store is untouched.
func TestManagerShutdownGateRejectsMutations(t *testing.T) {
	store := newMemStore()
	m := newTestManager(store)
	ctx := context.Background()

	if err := store.Park(ctx, entry("meili:0/1", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}

	if err := m.BeginShutdown(ctx); err != nil {
		t.Fatalf("BeginShutdown: %v", err)
	}
	if !m.ShuttingDown() {
		t.Fatal("ShuttingDown must report true after BeginShutdown")
	}
	// Idempotent: a second drain with no in-flight ops returns immediately.
	if err := m.BeginShutdown(ctx); err != nil {
		t.Fatalf("second BeginShutdown must be idempotent: %v", err)
	}

	if err := m.Retry(ctx, "meili:0/1"); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Retry after shutdown must return ErrShuttingDown, got %v", err)
	}
	if err := m.Discard(ctx, "meili:0/1"); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("Discard after shutdown must return ErrShuttingDown, got %v", err)
	}
	if _, err := m.RetryAll(ctx); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("RetryAll after shutdown must return ErrShuttingDown, got %v", err)
	}

	if n, err := store.Len(ctx); err != nil || n != 1 {
		t.Fatalf("the gate must not change queue state: len=%d err=%v", n, err)
	}
	if e, err := store.Get(ctx, "meili:0/1"); err != nil || e.ID != "meili:0/1" {
		t.Fatalf("the parked entry must be unchanged: %+v err=%v", e, err)
	}
}

// shutdownDrainSink blocks inside Process until release is closed, letting a
// test hold one retry in flight across BeginShutdown.
type shutdownDrainSink struct {
	name    string
	entered chan struct{}
	release chan struct{}
}

func (s *shutdownDrainSink) Name() string                      { return s.name }
func (s *shutdownDrainSink) Initialize(context.Context) error  { return nil }
func (s *shutdownDrainSink) Shutdown(context.Context) error    { return nil }
func (s *shutdownDrainSink) HealthCheck(context.Context) error { return nil }

func (s *shutdownDrainSink) Process(ctx context.Context, _ []domain.CDCEvent) error {
	close(s.entered)
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestManagerBeginShutdownDrainsInFlightMutation proves the gate waits for an
// admitted retry to finish instead of racing it, and that a mutation arriving
// once the gate is flipped is rejected even while the drain is still waiting.
func TestManagerBeginShutdownDrainsInFlightMutation(t *testing.T) {
	store := newMemStore()
	m := NewManager(ManagerParams{
		Store:        store,
		Threshold:    3,
		RetryTimeout: 10 * time.Second,
		Logger:       discardLogger(),
	})
	ctx := context.Background()

	e := entry("slow:0/1", time.Now().UTC())
	e.SinkName = "slow"
	if err := store.Park(ctx, e); err != nil {
		t.Fatal(err)
	}

	sink := &shutdownDrainSink{name: "slow", entered: make(chan struct{}), release: make(chan struct{})}
	m.WrapSink(sink)

	retryErr := make(chan error, 1)
	go func() { retryErr <- m.Retry(ctx, "slow:0/1") }()
	select {
	case <-sink.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight retry never reached the sink")
	}

	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- m.BeginShutdown(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for !m.ShuttingDown() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !m.ShuttingDown() {
		t.Fatal("BeginShutdown did not flip the gate")
	}

	// The gate is closed while the admitted retry is still running.
	if err := m.Discard(ctx, "slow:0/1"); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("new mutation during drain must be rejected, got %v", err)
	}

	close(sink.release)
	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("BeginShutdown must wait for the in-flight retry: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("BeginShutdown did not drain the in-flight mutation")
	}
	select {
	case err := <-retryErr:
		if err != nil {
			t.Fatalf("the admitted retry must complete successfully: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the in-flight retry did not finish")
	}
	if n, _ := store.Len(ctx); n != 0 {
		t.Fatalf("the successful in-flight retry must remove the entry, got %d", n)
	}
}

// TestRetryAllResultMarksPartialFailure checks the result structure the HTTP
// layer turns into 207: counts plus an explicit success flag and per-item
// failures.
func TestRetryAllResultMarksPartialFailure(t *testing.T) {
	store := newMemStore()
	m := newTestManager(store)
	recovered := &flakySink{name: "a", failures: 3}
	broken := &flakySink{name: "b", failures: 1000}
	sinkA := m.WrapSink(recovered)
	sinkB := m.WrapSink(broken)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		_ = sinkA.Process(ctx, events("0/100"))
		_ = sinkB.Process(ctx, events("0/200"))
	}

	result, err := m.RetryAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Retried != 2 || result.Succeeded != 1 || result.Failed != 1 {
		t.Fatalf("unexpected counts: %+v", result)
	}
	if result.Success {
		t.Error("a sweep with a failed entry must report success=false")
	}
	if len(result.Failures) != 1 || result.Failures[0].ID != "b:0/200" {
		t.Fatalf("failures must name the stuck entry, got %+v", result.Failures)
	}
	if n, _ := store.Len(ctx); n != 1 {
		t.Fatalf("only the still-failing entry remains, got %d", n)
	}
}
