package delivery

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/reconciler"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// ---------------------------------------------------------------
// helpers
// ---------------------------------------------------------------

func readWorkerEventStatus(
	t *testing.T,
	collection *mongo.Collection,
	id bson.ObjectID,
) string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var doc struct {
		DeliveryStatus string `bson:"delivery_status"`
	}
	if err := collection.FindOne(ctx, bson.M{"_id": id}).Decode(&doc); err != nil {
		t.Fatalf("read event status: %v", err)
	}
	return doc.DeliveryStatus
}

func markWorkerEventProcessing(
	t *testing.T,
	collection *mongo.Collection,
	id bson.ObjectID,
	expected int,
) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := collection.UpdateOne(
		ctx,
		bson.M{"_id": id},
		bson.M{"$set": bson.M{
			"delivery_status":       lifecycle.StatusProcessing,
			"fanout_status":         "completed",
			"fanout_expected_count": expected,
			"fanout_completed_at":   time.Now().UTC(),
		}},
	)
	if err != nil {
		t.Fatalf("seed event lifecycle state: %v", err)
	}
}

func seedProcessingDelivery(
	t *testing.T,
	collection *mongo.Collection,
	deliveryID bson.ObjectID,
	attempts, maxAttempts int,
	lease time.Time,
	token string,
) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := collection.UpdateOne(
		ctx,
		bson.M{"_id": deliveryID},
		bson.M{"$set": bson.M{
			"status":       StatusProcessing,
			"attempts":     attempts,
			"max_attempts": maxAttempts,
			"lease_until":  lease,
			"lease_token":  token,
			"updated_at":   time.Now().UTC(),
		}},
	)
	if err != nil {
		t.Fatalf("seed processing delivery: %v", err)
	}
}

// ---------------------------------------------------------------
// Concurrent claims
// ---------------------------------------------------------------

// Many workers race to claim one due delivery. Exactly one claim may win,
// and the winner must be the only holder of the lease token.
func TestLeaseConvergenceConcurrentClaimsHaveSingleOwner(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	eventID := insertWorkerIntegrationEvent(t, db.events)
	endpointID := insertWorkerIntegrationEndpoint(t, db.endpoints, "http://127.0.0.1:1", "", 3)
	deliveryID := insertWorkerIntegrationDelivery(t, db.deliveries, eventID, endpointID, 3)

	const workerCount = 24
	start := make(chan struct{})
	tokens := make(chan string, workerCount)
	var wg sync.WaitGroup

	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			worker := newIntegrationWorker(db, time.Second)
			<-start

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			claim, err := worker.claim(ctx)
			if err != nil {
				if !errors.Is(err, mongo.ErrNoDocuments) {
					t.Errorf("unexpected claim error: %v", err)
				}
				tokens <- ""
				return
			}
			tokens <- claim.Delivery.LeaseToken
		}()
	}

	close(start)
	wg.Wait()
	close(tokens)

	winners := 0
	var winningToken string
	for token := range tokens {
		if token != "" {
			winners++
			winningToken = token
		}
	}
	if winners != 1 {
		t.Fatalf("claim winners = %d; want exactly 1", winners)
	}
	if winningToken == "" {
		t.Fatal("winning claim has an empty lease token")
	}

	state := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if state.Status != StatusProcessing {
		t.Errorf("status = %q; want processing", state.Status)
	}
	if state.LeaseToken != winningToken {
		t.Errorf("stored lease token = %q; want the single winning token %q", state.LeaseToken, winningToken)
	}
	if state.LeaseUntil == nil || !state.LeaseUntil.After(time.Now()) {
		t.Errorf("lease_until = %v; want a future time", state.LeaseUntil)
	}
}

// ---------------------------------------------------------------
// Exhausted lease recovery
// ---------------------------------------------------------------

// An expired lease that has already consumed its attempt budget must be
// converged to a terminal failure, and the owning event's summary must be
// refreshed to reflect it. No webhook may be sent for such a delivery.
func TestLeaseConvergenceExhaustedLeaseSettlesEvent(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	eventID := insertWorkerIntegrationEvent(t, db.events)
	endpointID := insertWorkerIntegrationEndpoint(t, db.endpoints, server.URL, "", 3)
	deliveryID := insertWorkerIntegrationDelivery(t, db.deliveries, eventID, endpointID, 3)
	markWorkerEventProcessing(t, db.events, eventID, 1)

	seedProcessingDelivery(
		t, db.deliveries, deliveryID, 3, 3,
		time.Now().UTC().Add(-time.Minute), "expired-token",
	)

	worker := newIntegrationWorker(db, time.Second)
	if err := worker.processOne(context.Background()); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("processOne error = %v; want mongo.ErrNoDocuments", err)
	}

	state := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if state.Status != StatusFailed {
		t.Errorf("status = %q; want failed", state.Status)
	}
	if state.FailedAt == nil {
		t.Error("expected failed_at to be set")
	}
	if state.LeaseUntil != nil || state.LeaseToken != "" {
		t.Errorf("lease not cleared: until=%v token=%q", state.LeaseUntil, state.LeaseToken)
	}
	if state.NextAttemptAt != nil {
		t.Errorf("next_attempt_at = %v; want unset", state.NextAttemptAt)
	}
	if !strings.Contains(state.LastError, "maximum attempts") {
		t.Errorf("last_error = %q; want maximum attempts", state.LastError)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("webhook requests = %d; want 0", got)
	}

	if got := readWorkerEventStatus(t, db.events, eventID); got != lifecycle.StatusFailed {
		t.Errorf("event delivery_status = %q; want failed", got)
	}
}

// Recovery of an exhausted expired lease racing a worker that (incorrectly)
// still believes it owns the delivery must yield exactly one terminal
// outcome. A delivery that has been marked delivered must never be flipped
// back to failed.
func TestLeaseConvergenceRecoveryRacingSuccessHasSingleTerminalState(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	const token = "racing-token"

	eventID := insertWorkerIntegrationEvent(t, db.events)
	endpointID := insertWorkerIntegrationEndpoint(t, db.endpoints, "http://127.0.0.1:1", "", 1)
	deliveryID := insertWorkerIntegrationDelivery(t, db.deliveries, eventID, endpointID, 1)
	markWorkerEventProcessing(t, db.events, eventID, 1)

	seedProcessingDelivery(
		t, db.deliveries, deliveryID, 1, 1,
		time.Now().UTC().Add(-time.Minute), token,
	)

	worker := newIntegrationWorker(db, time.Second)

	held := Delivery{
		ID:          deliveryID,
		TenantID:    string(workerIntegrationTenant),
		EventID:     eventID,
		EndpointID:  endpointID,
		LeaseToken:  token,
		Attempts:    0,
		MaxAttempts: 1,
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var successErr error
	wg.Add(2)

	go func() {
		defer wg.Done()
		<-start
		_, successErr = worker.recordSuccess(context.Background(), held)
	}()

	go func() {
		defer wg.Done()
		<-start
		if err := worker.failExhaustedLeases(context.Background()); err != nil {
			t.Errorf("failExhaustedLeases: %v", err)
		}
	}()

	close(start)
	wg.Wait()

	final := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	switch final.Status {
	case StatusDelivered:
		if successErr != nil {
			t.Errorf("delivered but recordSuccess reported %v", successErr)
		}
		if final.FailedAt != nil {
			t.Errorf("delivered delivery has failed_at set: %v", final.FailedAt)
		}
		if got := readWorkerEventStatus(t, db.events, eventID); got != lifecycle.StatusDelivered {
			t.Errorf("event delivery_status = %q; want delivered", got)
		}
	case StatusFailed:
		if successErr == nil {
			t.Error("recordSuccess unexpectedly wrote over a failed delivery")
		}
		if final.DeliveredAt != nil {
			t.Errorf("failed delivery has delivered_at set: %v", final.DeliveredAt)
		}
		if got := readWorkerEventStatus(t, db.events, eventID); got != lifecycle.StatusFailed {
			t.Errorf("event delivery_status = %q; want failed", got)
		}
	default:
		t.Fatalf("status = %q; want exactly one terminal state", final.Status)
	}
	if final.LeaseUntil != nil || final.LeaseToken != "" {
		t.Errorf("lease not cleared: until=%v token=%q", final.LeaseUntil, final.LeaseToken)
	}
}

// ---------------------------------------------------------------
// Stale worker results after a reclaim
// ---------------------------------------------------------------

type staleOutcomeScenario struct {
	name string
	// firstStatus is the HTTP status the original (stale) worker receives.
	firstStatus int
	// secondStatus is the HTTP status the reclaiming worker receives.
	secondStatus int
	// maxAttempts controls whether the reclaiming worker settles the
	// delivery as failed (1) or leaves it retryable (3).
	maxAttempts int
	// wantStatus is the terminal state the reclaiming worker must leave.
	wantStatus string
}

// Worker A claims a delivery and stalls mid-request. Its lease expires and
// worker B reclaims it and settles it. Whatever A eventually reports —
// success, a retryable failure, or a terminal failure — must be rejected, and
// the delivery and its event summary must keep the state B wrote.
func TestLeaseConvergenceStaleWorkerResultIsRejected(t *testing.T) {
	scenarios := []staleOutcomeScenario{
		{
			name:         "stale success after delivered",
			firstStatus:  http.StatusNoContent,
			secondStatus: http.StatusNoContent,
			maxAttempts:  3,
			wantStatus:   StatusDelivered,
		},
		{
			name:         "stale retryable failure after delivered",
			firstStatus:  http.StatusServiceUnavailable,
			secondStatus: http.StatusNoContent,
			maxAttempts:  3,
			wantStatus:   StatusDelivered,
		},
		{
			name:         "stale terminal failure after delivered",
			firstStatus:  http.StatusInternalServerError,
			secondStatus: http.StatusNoContent,
			maxAttempts:  1,
			wantStatus:   StatusDelivered,
		},
		{
			name:         "stale success after terminal failure",
			firstStatus:  http.StatusNoContent,
			secondStatus: http.StatusInternalServerError,
			maxAttempts:  1,
			wantStatus:   StatusFailed,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			db := newWorkerIntegrationDB(t)

			var requests atomic.Int32
			aArrived := make(chan struct{})
			releaseA := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseA) }) }

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch requests.Add(1) {
				case 1:
					close(aArrived)
					<-releaseA
					w.WriteHeader(sc.firstStatus)
				default:
					w.WriteHeader(sc.secondStatus)
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(release)

			eventID := insertWorkerIntegrationEvent(t, db.events)
			endpointID := insertWorkerIntegrationEndpoint(
				t, db.endpoints, server.URL, "", sc.maxAttempts,
			)
			deliveryID := insertWorkerIntegrationDelivery(
				t, db.deliveries, eventID, endpointID, sc.maxAttempts,
			)
			markWorkerEventProcessing(t, db.events, eventID, 1)

			const lease = time.Second
			workerA := newRecoveryWorker(db, lease)
			workerB := newRecoveryWorker(db, lease)

			errA := make(chan error, 1)
			go func() { errA <- workerA.processOne(context.Background()) }()

			select {
			case <-aArrived:
			case <-time.After(5 * time.Second):
				t.Fatal("worker A never reached the receiver")
			}

			time.Sleep(lease + 200*time.Millisecond)

			if err := workerB.processOne(context.Background()); err != nil {
				t.Fatalf("worker B reclaim: %v", err)
			}

			afterB := readWorkerDeliveryState(t, db.deliveries, deliveryID)
			if afterB.Status != sc.wantStatus {
				t.Fatalf("after B: status = %q; want %q", afterB.Status, sc.wantStatus)
			}

			release()

			var returnedErr error
			select {
			case returnedErr = <-errA:
			case <-time.After(5 * time.Second):
				t.Fatal("worker A never returned")
			}

			switch sc.firstStatus {
			case http.StatusNoContent:
				// A believes it succeeded, so its fenced write must have
				// been rejected.
				if returnedErr == nil || !strings.Contains(returnedErr.Error(), "no longer owned by this lease") {
					t.Fatalf("worker A err = %v; want 'no longer owned by this lease'", returnedErr)
				}
			case http.StatusServiceUnavailable:
				if returnedErr == nil || !strings.Contains(returnedErr.Error(), "no longer owned by this lease") {
					t.Fatalf("worker A err = %v; want 'no longer owned by this lease'", returnedErr)
				}
			case http.StatusInternalServerError:
				if returnedErr == nil || !strings.Contains(returnedErr.Error(), "no longer owned by this lease") {
					t.Fatalf("worker A err = %v; want 'no longer owned by this lease'", returnedErr)
				}
			}

			final := readWorkerDeliveryState(t, db.deliveries, deliveryID)
			if final.Status != afterB.Status {
				t.Errorf("status changed from %q to %q after stale worker returned", afterB.Status, final.Status)
			}
			if final.Attempts != afterB.Attempts {
				t.Errorf("attempts changed from %d to %d by stale worker", afterB.Attempts, final.Attempts)
			}
			if final.LastError != afterB.LastError {
				t.Errorf("last_error changed from %q to %q by stale worker", afterB.LastError, final.LastError)
			}
			if !sameTime(final.DeliveredAt, afterB.DeliveredAt) {
				t.Errorf("delivered_at changed: before %v, after %v", afterB.DeliveredAt, final.DeliveredAt)
			}
			if !sameTime(final.FailedAt, afterB.FailedAt) {
				t.Errorf("failed_at changed: before %v, after %v", afterB.FailedAt, final.FailedAt)
			}
			if final.LeaseUntil != nil || final.LeaseToken != "" {
				t.Errorf("lease not cleared: until=%v token=%q", final.LeaseUntil, final.LeaseToken)
			}

			wantEvent := lifecycle.StatusDelivered
			if sc.wantStatus == StatusFailed {
				wantEvent = lifecycle.StatusFailed
			}
			if got := readWorkerEventStatus(t, db.events, eventID); got != wantEvent {
				t.Errorf("event delivery_status = %q; want %q", got, wantEvent)
			}

			// Even if a late aggregation was triggered for this event, it
			// must not move the parent off B's terminal outcome.
			workerB.aggregate(context.Background(), workerIntegrationTenant, eventID)
			finalEvent := readWorkerEventStatus(t, db.events, eventID)
			if sc.wantStatus == StatusDelivered && finalEvent != lifecycle.StatusDelivered {
				t.Errorf("event delivery_status regressed to %q after late aggregation", finalEvent)
			}
			if sc.wantStatus == StatusFailed && finalEvent != lifecycle.StatusFailed {
				t.Errorf("event delivery_status regressed to %q after late aggregation", finalEvent)
			}

			if afterB.Status == StatusDelivered && final.Status == StatusFailed {
				t.Error("delivered delivery was rewritten to failed")
			}

			if got := requests.Load(); got != 2 {
				t.Errorf("webhook requests = %d; want 2", got)
			}
		})
	}
}

// ---------------------------------------------------------------
// Disabled endpoint
// ---------------------------------------------------------------

// A delivery whose endpoint is disabled must converge to a terminal failure
// the next time it is claimed, and the owning event summary must be updated.
// It must not be retried or left in a processing state.
func TestLeaseConvergenceDisabledEndpointSettlesDeliveryAndEvent(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	eventID := insertWorkerIntegrationEvent(t, db.events)
	endpointID := insertWorkerIntegrationEndpoint(t, db.endpoints, server.URL, "", 3)
	deliveryID := insertWorkerIntegrationDelivery(t, db.deliveries, eventID, endpointID, 3)
	markWorkerEventProcessing(t, db.events, eventID, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.endpoints.UpdateOne(
		ctx,
		bson.M{"_id": endpointID},
		bson.M{"$set": bson.M{"enabled": false, "disabled_at": time.Now().UTC()}},
	); err != nil {
		t.Fatalf("disable endpoint: %v", err)
	}

	worker := newIntegrationWorker(db, time.Second)

	// A disabled endpoint's pending delivery converges on the next claim.
	if err := worker.processOne(context.Background()); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("first processOne error = %v; want mongo.ErrNoDocuments", err)
	}

	state := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if state.Status != StatusFailed {
		t.Fatalf("status = %q; want failed", state.Status)
	}
	if state.FailedAt == nil {
		t.Error("expected failed_at to be set")
	}
	if state.Attempts != 0 {
		t.Errorf("attempts = %d; want 0 (no HTTP attempt was made)", state.Attempts)
	}
	if state.NextAttemptAt != nil {
		t.Errorf("next_attempt_at = %v; want unset", state.NextAttemptAt)
	}
	if state.LeaseUntil != nil || state.LeaseToken != "" {
		t.Errorf("lease not cleared: until=%v token=%q", state.LeaseUntil, state.LeaseToken)
	}
	if !strings.Contains(state.LastError, "endpoint disabled") {
		t.Errorf("last_error = %q; want endpoint disabled", state.LastError)
	}

	if got := readWorkerEventStatus(t, db.events, eventID); got != lifecycle.StatusFailed {
		t.Errorf("event delivery_status = %q; want failed", got)
	}

	// A later poll must find nothing to do: the delivery must not retry.
	if err := worker.processOne(context.Background()); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("second processOne error = %v; want mongo.ErrNoDocuments", err)
	}

	again := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if again.Status != StatusFailed {
		t.Errorf("status after second poll = %q; want failed", again.Status)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("webhook requests = %d; want 0", got)
	}
}

// A delivery requeued by replay and then facing a disabled endpoint must also
// converge terminally instead of staying pending indefinitely.
func TestLeaseConvergenceReplayedDeliveryWithDisabledEndpointSettles(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	eventID := insertWorkerIntegrationEvent(t, db.events)
	endpointID := insertWorkerIntegrationEndpoint(t, db.endpoints, "http://127.0.0.1:1", "", 3)
	deliveryID := insertWorkerIntegrationDelivery(t, db.deliveries, eventID, endpointID, 3)
	markWorkerEventProcessing(t, db.events, eventID, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Replay-style requeue: back to pending, attempt counter reset.
	if _, err := db.deliveries.UpdateOne(
		ctx,
		bson.M{"_id": deliveryID},
		bson.M{
			"$set": bson.M{
				"status":       StatusPending,
				"attempts":     0,
				"replay_cycle": 1,
				"updated_at":   time.Now().UTC(),
			},
			"$unset": bson.M{"failed_at": "", "delivered_at": "", "last_error": ""},
		},
	); err != nil {
		t.Fatalf("requeue delivery: %v", err)
	}
	if _, err := db.endpoints.UpdateOne(
		ctx,
		bson.M{"_id": endpointID},
		bson.M{"$set": bson.M{"enabled": false}},
	); err != nil {
		t.Fatalf("disable endpoint: %v", err)
	}

	worker := newIntegrationWorker(db, time.Second)
	if err := worker.processOne(context.Background()); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("processOne error = %v; want mongo.ErrNoDocuments", err)
	}

	state := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if state.Status != StatusFailed {
		t.Errorf("status = %q; want failed", state.Status)
	}
	if state.FailedAt == nil {
		t.Error("expected failed_at to be set")
	}
	if got := readWorkerEventStatus(t, db.events, eventID); got != lifecycle.StatusFailed {
		t.Errorf("event delivery_status = %q; want failed", got)
	}
}

// ---------------------------------------------------------------
// Reconciler lease reset
// ---------------------------------------------------------------

// The reconciler must not reset an expired lease that has already exhausted
// its attempt budget back to pending: that would resurrect a delivery that
// can never succeed and leave the event pending forever.
func TestLeaseConvergenceReconcilerDoesNotResurrectExhaustedLease(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	eventID := insertWorkerIntegrationEvent(t, db.events)
	endpointID := insertWorkerIntegrationEndpoint(t, db.endpoints, "http://127.0.0.1:1", "", 3)
	deliveryID := insertWorkerIntegrationDelivery(t, db.deliveries, eventID, endpointID, 3)
	markWorkerEventProcessing(t, db.events, eventID, 1)

	seedProcessingDelivery(
		t, db.deliveries, deliveryID, 3, 3,
		time.Now().UTC().Add(-time.Minute), "exhausted-token",
	)

	store := reconciler.NewStore(db.db)
	if _, err := store.ResetExpiredLeases(context.Background(), time.Now().UTC()); err != nil {
		t.Fatalf("ResetExpiredLeases: %v", err)
	}

	state := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if state.Status != StatusProcessing {
		t.Errorf("status = %q; want processing (exhausted lease must not be reset)", state.Status)
	}

	// A worker's next poll converges it terminally.
	worker := newIntegrationWorker(db, time.Second)
	if err := worker.processOne(context.Background()); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("processOne error = %v; want mongo.ErrNoDocuments", err)
	}
	final := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if final.Status != StatusFailed {
		t.Errorf("status = %q; want failed", final.Status)
	}
	if got := readWorkerEventStatus(t, db.events, eventID); got != lifecycle.StatusFailed {
		t.Errorf("event delivery_status = %q; want failed", got)
	}
}

// sameTime compares optional timestamps so that "both unset" counts as equal.
func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
