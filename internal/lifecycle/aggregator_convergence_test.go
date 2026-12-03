package lifecycle

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// readEventDoc returns the raw persisted event document.
func readEventDoc(
	t *testing.T,
	events *mongo.Collection,
	id bson.ObjectID,
) bson.M {
	t.Helper()

	var got bson.M
	if err := events.FindOne(
		context.Background(), bson.M{"_id": id},
	).Decode(&got); err != nil {
		t.Fatalf("read event: %v", err)
	}
	return got
}

func setDeliveryStatus(
	t *testing.T,
	deliveries *mongo.Collection,
	id bson.ObjectID,
	status string,
) {
	t.Helper()

	if _, err := deliveries.UpdateOne(
		context.Background(),
		bson.M{"_id": id},
		bson.M{"$set": bson.M{"status": status, "updated_at": time.Now().UTC()}},
	); err != nil {
		t.Fatalf("update delivery status: %v", err)
	}
}

// An event whose parent is momentarily marked delivered while a child is
// still pending must converge to a terminal state once that child settles;
// it must not remain delivered (which would contradict the delivery set)
// nor remain stuck in pending/processing.
func TestAggregateSettlesAfterMixedOutcomes(t *testing.T) {
	db := newAggregatorTestDB(t, "relay_lifecycle_convergence_mixed")
	events := db.Collection("events")
	deliveries := db.Collection("deliveries")

	eventID := seedEvent(t, events, 3)
	seedDelivery(t, deliveries, eventID, "delivered")
	d2 := seedDelivery(t, deliveries, eventID, "pending")
	d3 := seedDelivery(t, deliveries, eventID, "processing")

	agg := NewAggregator(events, deliveries)
	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("AggregateEvent: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusProcessing {
		t.Fatalf("status = %q; want processing while children are in flight", got)
	}

	// One child fails terminally, one is still pending.
	setDeliveryStatus(t, deliveries, d3, "failed")
	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("AggregateEvent: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusPending {
		t.Errorf("status = %q; want pending while a child is retryable", got)
	}

	// The last child settles as failed: mixed outcome must be failed.
	setDeliveryStatus(t, deliveries, d2, "failed")
	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("AggregateEvent: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusFailed {
		t.Errorf("status = %q; want failed after all children settled", got)
	}

	// The parent must not be left in an intermediate state.
	doc := readEventDoc(t, events, eventID)
	status, _ := doc["delivery_status"].(string)
	if status == StatusPending || status == StatusProcessing {
		t.Errorf("parent left in intermediate state %q after all children settled", status)
	}
	if got := readEventStatus(t, events, eventID); got != StatusFailed {
		t.Fatalf("status = %q; want failed", got)
	}
}

// A snapshot computed before any delivery settled must not overwrite the
// terminal state written by a snapshot that saw every delivery settle.
// This models the worker/aggregator interleaving where an older aggregate
// call lands after a newer one.
func TestAggregateStaleWriteCannotRegressTerminalStatus(t *testing.T) {
	db := newAggregatorTestDB(t, "relay_lifecycle_convergence_regress")
	events := db.Collection("events")
	deliveries := db.Collection("deliveries")

	eventID := seedEvent(t, events, 2)
	seedDelivery(t, deliveries, eventID, "delivered")
	deliveryTwo := seedDelivery(t, deliveries, eventID, "pending")

	agg := NewAggregator(events, deliveries)
	aggB := NewAggregator(events, deliveries)

	// Snapshot A: one delivered, one pending.
	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("snapshot A: %v", err)
	}
	afterA := readEventDoc(t, events, eventID)
	if afterA["delivery_status"] != StatusPending {
		t.Fatalf("snapshot A status = %v; want pending", afterA["delivery_status"])
	}

	// Snapshot B: both delivered.
	setDeliveryStatus(t, deliveries, deliveryTwo, "delivered")
	if err := aggB.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("snapshot B: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusDelivered {
		t.Fatalf("snapshot B status = %q; want delivered", got)
	}

	// A late re-run against the *old* child state can never happen in
	// production because children already moved; the risk is a duplicate
	// aggregator call that read an older child snapshot. Simulate by
	// rewinding one child only for the aggregator read is not possible
	// through the public API, so instead assert that a repeated caller
	// cannot lower the settled fence.
	//
	// Simulate the stale write directly: writing delivery status pending
	// for a settled count of 0 must be rejected by the fence.
	if err := agg.writeStatus(
		context.Background(), aggregatorTestTenant, eventID,
		StatusPending, time.Now().UTC(), nil, 0, 0,
	); err != nil {
		t.Fatalf("stale write: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusDelivered {
		t.Errorf("status = %q; want delivered after rejected stale write", got)
	}
}

// Concurrent aggregation calls over the same event must leave the parent in
// one of the states implied by the delivery set, never in a stale
// intermediate state caused by an earlier snapshot landing late.
func TestAggregateConcurrentCallsConverge(t *testing.T) {
	db := newAggregatorTestDB(t, "relay_lifecycle_convergence_race")
	events := db.Collection("events")
	deliveries := db.Collection("deliveries")

	eventID := seedEvent(t, events, 4)
	for i := 0; i < 4; i++ {
		seedDelivery(t, deliveries, eventID, "pending")
	}

	agg := NewAggregator(events, deliveries)

	const callers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, callers)

	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := agg.AggregateEvent(
				context.Background(), aggregatorTestTenant, eventID,
			); err != nil {
				errs <- err
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent aggregate: %v", err)
	}

	if got := readEventStatus(t, events, eventID); got != StatusPending {
		t.Fatalf("status = %q; want pending while all children are pending", got)
	}

	// Settle all children as delivered, then aggregate concurrently again.
	if _, err := deliveries.UpdateMany(
		context.Background(),
		bson.M{"event_id": eventID},
		bson.M{"$set": bson.M{"status": "delivered"}},
	); err != nil {
		t.Fatalf("settle children: %v", err)
	}

	start = make(chan struct{})
	errs = make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := agg.AggregateEvent(
				context.Background(), aggregatorTestTenant, eventID,
			); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent aggregate after settle: %v", err)
	}

	if got := readEventStatus(t, events, eventID); got != StatusDelivered {
		t.Errorf("status = %q; want delivered after all children settled", got)
	}
}

// A replayed event (replay_count advanced, replayed children back to pending)
// must be able to leave the failed terminal state and converge again.
func TestAggregateReplayCycleAllowsProgress(t *testing.T) {
	db := newAggregatorTestDB(t, "relay_lifecycle_convergence_replay")
	events := db.Collection("events")
	deliveries := db.Collection("deliveries")

	eventID := seedEvent(t, events, 1)
	seedDelivery(t, deliveries, eventID, "failed")

	agg := NewAggregator(events, deliveries)
	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("aggregate failed child: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusFailed {
		t.Fatalf("status = %q; want failed", got)
	}

	// Simulate replay: bump replay_count and requeue the failed child.
	s := time.Now().UTC()
	if _, err := events.UpdateOne(
		context.Background(),
		bson.M{"_id": eventID},
		bson.M{"$set": bson.M{"replay_count": 1, "last_replayed_at": s}},
	); err != nil {
		t.Fatalf("bump replay_count: %v", err)
	}
	if _, err := deliveries.UpdateMany(
		context.Background(),
		bson.M{"event_id": eventID},
		bson.M{"$set": bson.M{"status": "delivered"}},
	); err != nil {
		t.Fatalf("settle replayed child: %v", err)
	}

	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("aggregate after replay: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusDelivered {
		t.Errorf("status = %q; want delivered after replay cycle settled", got)
	}
}

// Replay bumps the parent's replay cycle and requeues the failed children.
// A snapshot computed before the requeue must not be able to undo the
// post-replay reset, even if it lands afterwards: the cycle fence orders
// them, so the newest cycle always wins.
func TestAggregateStalePreReplaySnapshotCannotBlockReplay(t *testing.T) {
	db := newAggregatorTestDB(t, "relay_lifecycle_convergence_replay_fence")
	events := db.Collection("events")
	deliveries := db.Collection("deliveries")

	eventID := seedEvent(t, events, 1)
	child := seedDelivery(t, deliveries, eventID, "failed")

	agg := NewAggregator(events, deliveries)
	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("aggregate pre-replay: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusFailed {
		t.Fatalf("status = %q; want failed", got)
	}

	// Replay requeues the child into the next cycle.
	if _, err := deliveries.UpdateOne(
		context.Background(),
		bson.M{"_id": child},
		bson.M{
			"$set": bson.M{
				"status":       "pending",
				"replay_cycle": 1,
				"attempts":     0,
				"updated_at":   time.Now().UTC(),
			},
			"$unset": bson.M{"failed_at": ""},
		},
	); err != nil {
		t.Fatalf("requeue child: %v", err)
	}

	// Post-replay aggregation observes cycle 1 with nothing settled yet.
	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("aggregate post-replay: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusPending {
		t.Fatalf("status = %q; want pending after replay requeue", got)
	}

	// A stale pre-replay snapshot (cycle 0, one settled failed child) lands
	// late and must be rejected.
	if err := agg.writeStatus(
		context.Background(), aggregatorTestTenant, eventID,
		StatusFailed, time.Now().UTC(), nil, 1, 0,
	); err != nil {
		t.Fatalf("stale pre-replay write: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusPending {
		t.Errorf("status = %q; want pending after rejected pre-replay write", got)
	}

	// The replayed child settling as delivered must still converge.
	if _, err := deliveries.UpdateOne(
		context.Background(),
		bson.M{"_id": child},
		bson.M{"$set": bson.M{"status": "delivered"}},
	); err != nil {
		t.Fatalf("settle replayed child: %v", err)
	}
	if err := agg.AggregateEvent(context.Background(), aggregatorTestTenant, eventID); err != nil {
		t.Fatalf("aggregate after settle: %v", err)
	}
	if got := readEventStatus(t, events, eventID); got != StatusDelivered {
		t.Errorf("status = %q; want delivered", got)
	}
}
