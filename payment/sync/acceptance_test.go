package sync_test

import (
	"context"
	"testing"

	psync "github.com/rasadov/EcommerceAPI/payment/sync"
	"github.com/rasadov/EcommerceAPI/pkg/kafka/stream"
)

// TestAcceptance_DuplicateAndOutOfOrderDelivery is the local acceptance
// scenario requested for the payment product-sync link: it feeds a hand-crafted
// sequence containing duplicate deliveries and an out-of-order update/delete to
// the real stream runner with in-memory fakes (no broker, no payment provider),
// and asserts the system converges to exactly one effective result per event.
func TestAcceptance_DuplicateAndOutOfOrderDelivery(t *testing.T) {
	ledger := newMemoryLedger()
	provider := newFakeProvider()
	processor := psync.NewProcessor(ledger, provider)

	create := createdEvent("acc-1", "Headphones", 59.9)
	updateA := updatedEvent("acc-1", "Headphones v2", 64.9)
	updateB := updatedEvent("acc-1", "Headphones v3", 69.9)
	delete := deletedEvent("acc-1")

	// Hand-crafted stream: duplicate create, an update redelivered twice, an
	// out-of-order older update arriving after the newer one, and a delete.
	messages := []*stream.Message{
		streamMessage(0, create),
		streamMessage(1, create), // duplicate delivery
		streamMessage(2, updateA),
		streamMessage(3, updateA), // duplicate delivery
		streamMessage(4, updateB),
		streamMessage(5, updateA), // stale, out-of-order but a distinct event
		streamMessage(6, delete),
		streamMessage(7, delete), // duplicate delivery
	}

	for _, m := range messages {
		if err := processor.HandleMessage(context.Background(), m); err != nil {
			t.Fatalf("message offset %d failed: %v", m.Offset, err)
		}
	}

	created, updated, deleted, localUpserts := provider.snapshot()

	// The provider product is created exactly once despite two create events.
	if created["acc-1"] != 1 {
		t.Fatalf("expected one provider registration, got %d", created["acc-1"])
	}
	if localUpserts != 1 {
		t.Fatalf("expected one local product record write, got %d", localUpserts)
	}
	// Each distinct update payload is applied exactly once. updateA arrives three
	// times (offsets 2, 3 and the stale out-of-order copy at 5) but shares one
	// event key, so it only takes effect once; updateB is a distinct event and
	// applies once. Two effective updates total, regardless of duplication or
	// arrival order.
	if updated["acc-1"] != 2 {
		t.Fatalf("expected two distinct update applications, got %d", updated["acc-1"])
	}
	// Delete applied once even though it was delivered twice.
	if deleted["acc-1"] != 1 {
		t.Fatalf("expected one delete, got %d", deleted["acc-1"])
	}

	// Every distinct event key must have a terminal succeeded ledger row.
	keys := []string{
		psync.EventKey(create),
		psync.EventKey(updateA),
		psync.EventKey(updateB),
		psync.EventKey(delete),
	}
	for _, key := range keys {
		rec, err := ledger.Get(context.Background(), key)
		if err != nil {
			t.Fatalf("missing ledger row for event %s: %v", key, err)
		}
		if rec.Status != psync.StatusSucceeded {
			t.Fatalf("event %s expected succeeded, got %s", key, rec.Status)
		}
	}
}
