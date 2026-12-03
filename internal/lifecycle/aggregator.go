// Package lifecycle derives the parent event's delivery_status from its
// child delivery records.
//
// The aggregator is the sole writer of events.delivery_status. Ingestion
// writes an initial placeholder, but only the aggregator can move the
// parent to a terminal state. Workers, replay, and the reconciler must
// invoke the aggregator rather than writing events.delivery_status
// directly. See docs/architecture/event-delivery-lifecycle.md §5 and §12.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Parent event delivery_status values.
const (
	StatusDisabled      = "disabled"
	StatusManaged       = "managed"
	StatusPending       = "pending"
	StatusProcessing    = "processing"
	StatusDelivered     = "delivered"
	StatusFailed        = "failed"
	StatusNoDestination = "no_destination"
)

// Aggregator recomputes parent delivery_status from child deliveries.
type Aggregator struct {
	events     *mongo.Collection
	deliveries *mongo.Collection
}

// NewAggregator creates an Aggregator backed by the given collections.
func NewAggregator(
	events *mongo.Collection,
	deliveries *mongo.Collection,
) *Aggregator {
	return &Aggregator{
		events:     events,
		deliveries: deliveries,
	}
}

// AggregateEvent recomputes events.delivery_status for a single event and
// writes the result.
//
// Idempotent and safe to run concurrently. Every write is fenced by the
// number of terminal child deliveries observed for the snapshot that
// produced it (delivery_status_settled) and by the highest replay cycle
// observed in that same snapshot (delivery_status_cycle). A write computed
// from an older child snapshot therefore cannot be applied after a newer
// one, so an out-of-order concurrent call cannot flip a terminal parent back
// to pending/processing (the "stuck in an intermediate state" failure),
// while replay can still reset a failed parent once its cycle advances.
//
// If the event does not exist, returns mongo.ErrNoDocuments.
// If the event is disabled, the aggregator does not change its status.
func (a *Aggregator) AggregateEvent(
	ctx context.Context,
	tid tenant.TenantID,
	eventID bson.ObjectID,
) error {
	if tid == "" {
		return errors.New("aggregate event: tenant ID is required")
	}
	var event struct {
		ID             bson.ObjectID `bson:"_id"`
		TenantID       string        `bson:"tenant_id"`
		DeliveryStatus string        `bson:"delivery_status"`
		FanoutStatus   string        `bson:"fanout_status"`
		ExpectedCount  int           `bson:"fanout_expected_count"`
	}
	if err := a.events.FindOne(
		ctx, bson.M{"_id": eventID, "tenant_id": string(tid)},
	).Decode(&event); err != nil {
		return err
	}

	// Disabled events terminate independently of deliveries.
	if event.DeliveryStatus == StatusDisabled {
		return nil
	}

	now := time.Now().UTC()

	// Aggregate child delivery states up front: the settled count and replay
	// cycle are part of every state transition's write fence, including the
	// fan-out branches below.
	counts, total, settled, replayCycle, err := a.deliveryCounts(ctx, tid, eventID)
	if err != nil {
		return err
	}

	delivered := counts[StatusDelivered]
	failed := counts[StatusFailed]
	pending := counts[StatusPending]
	processing := counts[StatusProcessing]

	// Zero matching endpoints: fan-out completed with expected count 0.
	// This is a terminal state and requires no delivery work.
	if event.FanoutStatus == "completed" && event.ExpectedCount == 0 {
		return a.writeStatus(ctx, tid, eventID, StatusNoDestination, now, nil, settled, replayCycle)
	}

	// Fan-out incomplete: do not attempt to derive a terminal status yet.
	// The reconciler will re-run fan-out; once that completes, this method
	// is called again and produces a terminal state.
	if event.FanoutStatus == "in_progress" || event.FanoutStatus == "incomplete" {
		return a.writeStatus(ctx, tid, eventID, StatusProcessing, now, nil, settled, replayCycle)
	}

	// Zero child deliveries and fan-out not marked complete: still processing.
	// The reconciler will recover the missing fan-out.
	if total == 0 {
		return a.writeStatus(ctx, tid, eventID, StatusProcessing, now, nil, settled, replayCycle)
	}

	switch {
	case processing > 0:
		return a.writeStatus(ctx, tid, eventID, StatusProcessing, now, nil, settled, replayCycle)
	case pending > 0:
		return a.writeStatus(ctx, tid, eventID, StatusPending, now, nil, settled, replayCycle)
	case delivered == total:
		return a.writeStatus(ctx, tid, eventID, StatusDelivered, now, &now, settled, replayCycle)
	case delivered+failed == total && failed > 0:
		return a.writeStatus(ctx, tid, eventID, StatusFailed, now, nil, settled, replayCycle)
	default:
		return a.writeStatus(ctx, tid, eventID, StatusProcessing, now, nil, settled, replayCycle)
	}
}

// deliveryCounts groups the event's child deliveries by status and returns
// the total count, the number of terminal deliveries, and the highest replay
// cycle observed among them.
//
// The replay cycle is read from the deliveries themselves rather than from
// the parent's replay_count: replay bumps replay_count before requeueing the
// failed children, so a parent-derived cycle could label a pre-requeue
// snapshot as post-replay. Deriving it from the same snapshot as the counts
// keeps every aggregation's ordering key internally consistent.
func (a *Aggregator) deliveryCounts(
	ctx context.Context,
	tid tenant.TenantID,
	eventID bson.ObjectID,
) (counts map[string]int, total, settled, cycle int, err error) {
	cursor, err := a.deliveries.Aggregate(
		ctx,
		mongo.Pipeline{
			bson.D{{Key: "$match", Value: bson.M{
				"event_id":  eventID,
				"tenant_id": string(tid),
			}}},
			bson.D{{Key: "$group", Value: bson.M{
				"_id":   "$status",
				"count": bson.M{"$sum": 1},
				"cycle": bson.M{"$max": bson.M{
					"$ifNull": bson.A{"$replay_cycle", 0},
				}},
			}}},
		},
	)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("aggregate deliveries: %w", err)
	}
	defer func() {
		_ = cursor.Close(ctx)
	}()

	counts = make(map[string]int)
	for cursor.Next(ctx) {
		var row struct {
			Status string `bson:"_id"`
			Count  int    `bson:"count"`
			Cycle  int    `bson:"cycle"`
		}
		if err := cursor.Decode(&row); err != nil {
			return nil, 0, 0, 0, fmt.Errorf("decode delivery aggregate: %w", err)
		}
		counts[row.Status] = row.Count
		total += row.Count
		if row.Status == StatusDelivered || row.Status == StatusFailed {
			settled += row.Count
		}
		if row.Cycle > cycle {
			cycle = row.Cycle
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, 0, 0, 0, fmt.Errorf("iterate delivery aggregate: %w", err)
	}

	return counts, total, settled, cycle, nil
}

// writeStatus persists the aggregated status with the correct timestamp.
//
// Every write is fenced by two monotonic counters recorded on the parent:
//
//   - delivery_status_cycle is the highest replay cycle seen in the child
//     snapshot. An older cycle cannot overwrite a newer one, while a newer
//     cycle may lower the settled count because replay returned deliveries
//     to pending.
//   - delivery_status_settled is the number of terminal child deliveries
//     observed by the write that produced the current status. A snapshot may
//     only advance (or repeat) that count.
//
// The snapshot that observes the final terminal state always has the highest
// settled count for its cycle, so a late intermediate write can never regress
// a terminal parent back to pending/processing. Intermediate observations
// (pending vs processing) may still swap among themselves, which is harmless.
func (a *Aggregator) writeStatus(
	ctx context.Context,
	tid tenant.TenantID,
	eventID bson.ObjectID,
	status string,
	now time.Time,
	deliveredAt *time.Time,
	settled int,
	replayCycle int,
) error {
	set := bson.M{
		"delivery_status":         status,
		"updated_at":              now,
		"delivery_status_settled": settled,
		"delivery_status_cycle":   replayCycle,
	}
	unset := bson.M{}

	switch status {
	case StatusDelivered:
		if deliveredAt != nil {
			set["delivered_at"] = *deliveredAt
		}
		unset["failed_at"] = ""
	case StatusFailed:
		set["failed_at"] = now
		unset["delivered_at"] = ""
	case StatusNoDestination:
		unset["failed_at"] = ""
		unset["delivered_at"] = ""
	default:
		unset["failed_at"] = ""
		unset["delivered_at"] = ""
	}

	update := bson.M{"$set": set}
	if len(unset) > 0 {
		update["$unset"] = unset
	}

	storedCycle := bson.M{"$ifNull": bson.A{"$delivery_status_cycle", 0}}
	storedSettled := bson.M{"$ifNull": bson.A{"$delivery_status_settled", -1}}

	// $expr guard: see the method comment for the ordering rule. A newer
	// replay cycle may lower the settled count (deliveries were requeued);
	// within the same cycle, settled must not go backwards.
	filter := bson.M{
		"_id":             eventID,
		"tenant_id":       string(tid),
		"delivery_status": bson.M{"$ne": StatusDisabled},
		"$expr": bson.M{"$or": bson.A{
			bson.M{"$gt": bson.A{replayCycle, storedCycle}},
			bson.M{"$and": bson.A{
				bson.M{"$eq": bson.A{replayCycle, storedCycle}},
				bson.M{"$gte": bson.A{settled, storedSettled}},
			}},
		}},
	}

	result, err := a.events.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("write parent delivery_status: %w", err)
	}
	if result.MatchedCount == 0 {
		// Either the event disappeared/was disabled, or a newer snapshot
		// already wrote a more settled state. The latter is expected under
		// concurrency and is not an error: the newest observation wins.
		var stillThere bson.M
		lookupErr := a.events.FindOne(
			ctx,
			bson.M{"_id": eventID, "tenant_id": string(tid)},
			options.FindOne().SetProjection(bson.M{"_id": 1, "delivery_status": 1}),
		).Decode(&stillThere)
		if errors.Is(lookupErr, mongo.ErrNoDocuments) {
			return errors.New(
				"write parent delivery_status: event disappeared or was disabled",
			)
		}
		if lookupErr != nil {
			return fmt.Errorf("verify parent event after fenced write: %w", lookupErr)
		}
		if s, _ := stillThere["delivery_status"].(string); s == StatusDisabled {
			return errors.New(
				"write parent delivery_status: event disappeared or was disabled",
			)
		}
		return nil
	}

	return nil
}
