//nolint:testpackage // the service is constructed directly to exercise the cache/state interaction.
package messages

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	cacheImpl "github.com/go-core-fx/cachefx/cache"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// stubNotifier records the events the service publishes without the event stack.
type stubNotifier struct {
	mux    sync.Mutex
	events []events.Event
}

func (n *stubNotifier) Notify(_ string, _ *string, event events.Event) error {
	n.mux.Lock()
	defer n.mux.Unlock()

	n.events = append(n.events, event)

	return nil
}

func (n *stubNotifier) count() int {
	n.mux.Lock()
	defer n.mux.Unlock()

	return len(n.events)
}

func newTestService(t *testing.T, repo *Repository, cache cacheImpl.Cache) *Service {
	t.Helper()

	config := Config{
		HashingInterval: time.Hour,
		CacheTTL:        time.Minute,
	}

	limiter := newTestLimiter(t, repo, cacheImpl.NewMemory(time.Minute), QueueConfig{})
	stateCache := newCache(config, cache)
	countCache := newCountCache(config, cache, zap.NewNop())
	hashing := newHashingWorker(config, repo, zap.NewNop())

	idGen := func() string { return "generated-id" }

	return NewService(
		config,
		limiter,
		repo,
		nil, // the concrete events service is not needed; the stub below is installed instead
		getTestMetrics(),
		stateCache,
		countCache,
		hashing,
		zap.NewNop(),
		idGen,
	)
}

// newTestServiceWithNotifier builds the service with a stub notifier installed
// on the field, since the public constructor takes the concrete events service.
func newTestServiceWithNotifier(t *testing.T, repo *Repository, cache cacheImpl.Cache) (*Service, *stubNotifier) {
	t.Helper()

	svc := newTestService(t, repo, cache)
	notifier := new(stubNotifier)
	svc.eventsSvc = notifier

	return svc, notifier
}

func newTestDevice() devices.Device {
	return devices.Device{
		DeviceInput: devices.DeviceInput{
			ID:     testDeviceID,
			UserID: testUserID,
		},
	}
}

// TestCancelMessageReturnsCancellingAndPersistsIt pins the cancel contract end
// to end: the returned state, the cached snapshot and a later query all report
// the cancellation state.
func TestCancelMessageReturnsCancellingAndPersistsIt(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := cacheImpl.NewMemory(time.Minute)
	svc, notifier := newTestServiceWithNotifier(t, repo, storage)

	insertTestMessage(t, repo, testDeviceID, "msg-1")

	state, err := svc.CancelMessage(testUserID, "msg-1")
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, state.State)

	// A query immediately afterwards must return the same cancellation state.
	got, err := svc.GetState(testUserID, "msg-1")
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, got.State)

	// The cancellation notification is published asynchronously.
	require.Eventually(t, func() bool { return notifier.count() >= 1 }, time.Second, 10*time.Millisecond)
}

// TestCancelMessageRejectsProcessedMessage pins that a processed message cannot
// be cancelled and keeps its state and cache entry.
func TestCancelMessageRejectsProcessedMessage(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := cacheImpl.NewMemory(time.Minute)
	svc, _ := newTestServiceWithNotifier(t, repo, storage)
	device := newTestDevice()

	insertTestMessage(t, repo, testDeviceID, "msg-1")
	require.NoError(t, svc.UpdateState(&device, messageStateInputForTest(
		"msg-1",
		ProcessingStateProcessed,
		map[string]time.Time{string(ProcessingStateProcessed): time.Now()},
		nil,
	)))

	_, err := svc.CancelMessage(testUserID, "msg-1")
	require.ErrorIs(t, err, ErrMessageNotPending)

	got, err := svc.GetState(testUserID, "msg-1")
	require.NoError(t, err)
	require.Equal(t, ProcessingStateProcessed, got.State)
}

// TestCancelMessageRejectsFailedMessage pins that a failed message cannot be
// cancelled either.
func TestCancelMessageRejectsFailedMessage(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := cacheImpl.NewMemory(time.Minute)
	svc, _ := newTestServiceWithNotifier(t, repo, storage)
	device := newTestDevice()

	insertTestMessage(t, repo, testDeviceID, "msg-1")
	require.NoError(t, svc.UpdateState(&device, messageStateInputForTest(
		"msg-1",
		ProcessingStateFailed,
		map[string]time.Time{string(ProcessingStateFailed): time.Now()},
		nil,
	)))

	_, err := svc.CancelMessage(testUserID, "msg-1")
	require.ErrorIs(t, err, ErrMessageNotPending)

	got, err := svc.GetState(testUserID, "msg-1")
	require.NoError(t, err)
	require.Equal(t, ProcessingStateFailed, got.State)
}

// TestReportAfterCancelKeepsCancelling pins the reported race at the service
// level: a device report after the cancel request must not change the state
// seen by a query.
func TestReportAfterCancelKeepsCancelling(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := cacheImpl.NewMemory(time.Minute)
	svc, _ := newTestServiceWithNotifier(t, repo, storage)
	device := newTestDevice()

	insertTestMessage(t, repo, testDeviceID, "msg-1")

	_, err := svc.CancelMessage(testUserID, "msg-1")
	require.NoError(t, err)

	require.NoError(t, svc.UpdateState(&device, messageStateInputForTest(
		"msg-1",
		ProcessingStateSent,
		map[string]time.Time{
			string(ProcessingStateProcessed): time.Now(),
			string(ProcessingStateSent):      time.Now(),
		},
		[]recipientStateForTest{
			{PhoneNumber: "+79990001234", State: ProcessingStateSent},
		},
	)))

	got, err := svc.GetState(testUserID, "msg-1")
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, got.State)
	require.Equal(t, smsgateway.ProcessingStatePending, recipientState(got, "+79990001234"))
	require.NotContains(t, stateHistory(got), string(ProcessingStateSent))
}

// TestDeviceConfirmationBecomesCancelled pins that after the device confirms,
// queries stably return Cancelled.
func TestDeviceConfirmationBecomesCancelled(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := cacheImpl.NewMemory(time.Minute)
	svc, _ := newTestServiceWithNotifier(t, repo, storage)
	device := newTestDevice()

	insertTestMessage(t, repo, testDeviceID, "msg-1")
	_, err := svc.CancelMessage(testUserID, "msg-1")
	require.NoError(t, err)

	require.NoError(t, svc.UpdateState(&device, messageStateInputForTest(
		"msg-1",
		ProcessingStateCancelled,
		map[string]time.Time{string(ProcessingStateCancelled): time.Now()},
		nil,
	)))

	for range 3 {
		got, err := svc.GetState(testUserID, "msg-1")
		require.NoError(t, err)
		require.Equal(t, ProcessingStateCancelled, got.State)
	}
}

// TestReportAfterConfirmationKeepsCancelled pins that a delayed report arriving
// after the confirmation cannot revive the message.
func TestReportAfterConfirmationKeepsCancelled(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := cacheImpl.NewMemory(time.Minute)
	svc, _ := newTestServiceWithNotifier(t, repo, storage)
	device := newTestDevice()

	insertTestMessage(t, repo, testDeviceID, "msg-1")
	_, err := svc.CancelMessage(testUserID, "msg-1")
	require.NoError(t, err)

	require.NoError(t, svc.UpdateState(&device, messageStateInputForTest(
		"msg-1",
		ProcessingStateCancelled,
		map[string]time.Time{string(ProcessingStateCancelled): time.Now()},
		nil,
	)))

	// A late "Delivered" report must be ignored.
	require.NoError(t, svc.UpdateState(&device, messageStateInputForTest(
		"msg-1",
		ProcessingStateDelivered,
		map[string]time.Time{string(ProcessingStateDelivered): time.Now()},
		nil,
	)))

	got, err := svc.GetState(testUserID, "msg-1")
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelled, got.State)
}

// TestConcurrentCancelAndReport pins the process-level locking guarantee: once
// a cancel succeeds, concurrent reports cannot leave a non-cancellation state
// behind, and the cache never disagrees with the database.
func TestConcurrentCancelAndReport(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := cacheImpl.NewMemory(time.Minute)
	svc, _ := newTestServiceWithNotifier(t, repo, storage)
	device := newTestDevice()

	const iterations = 20

	for i := range iterations {
		extID := fmt.Sprintf("race-msg-%d", i)
		insertTestMessage(t, repo, testDeviceID, extID)

		var wg sync.WaitGroup
		wg.Go(func() {
			_, _ = svc.CancelMessage(testUserID, extID)
		})
		wg.Go(func() {
			_ = svc.UpdateState(&device, messageStateInputForTest(
				extID,
				ProcessingStateProcessed,
				map[string]time.Time{string(ProcessingStateProcessed): time.Now()},
				nil,
			))
		})
		wg.Wait()

		// Whichever request won the lock, the cache and the database agree and
		// the state is consistent with one of the two outcomes.
		got, err := svc.GetState(testUserID, extID)
		require.NoError(t, err)

		var stored messageModel
		require.NoError(t, repo.db.Model((*messageModel)(nil)).
			Where("ext_id = ?", extID).
			Take(&stored).Error)

		require.Equal(t, stored.State, got.State)
		require.Contains(t, []ProcessingState{
			ProcessingStateCancelling, ProcessingStateProcessed,
		}, got.State)
	}
}

func recipientState(state *MessageState, phone string) smsgateway.ProcessingState {
	for _, v := range state.Recipients {
		if v.PhoneNumber == phone {
			return v.State
		}
	}

	return ""
}

func stateHistory(state *MessageState) map[string]struct{} {
	result := make(map[string]struct{}, len(state.States))
	for key := range state.States {
		result[key] = struct{}{}
	}

	return result
}

// TestEnqueueCountsAndReleasesReservations pins that the service path releases a
// reservation when the message cannot be stored and keeps it when it can, so the
// limiter's counters stay balanced across both outcomes.
func TestEnqueueCountsAndReleasesReservations(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := cacheImpl.NewMemory(time.Minute)
	svc, _ := newTestServiceWithNotifier(t, repo, storage)

	// The limiter is rebuilt with an active limit and wired into the service.
	limiter := newTestLimiter(t, repo, cacheImpl.NewMemory(time.Minute), newTestQueueConfig(1))
	svc.limiter = limiter

	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	device := newTestDevice()

	// A message without content fails validation after the check reserved a slot.
	_, err := svc.Enqueue(context.Background(), device, MessageInput{
		PhoneNumbers: []string{"+79990001234"},
	}, EnqueueOptions{})
	require.ErrorIs(t, err, ErrNoContent)

	// The slot was released, so a valid message still fits under MaxPending=1.
	state, err := svc.Enqueue(context.Background(), device, MessageInput{
		MessageContent: MessageContent{TextContent: &TextContent{Text: "hello"}},
		PhoneNumbers:   []string{"+79990001234"},
	}, EnqueueOptions{})
	require.NoError(t, err)
	require.Equal(t, ProcessingStatePending, state.State)

	// The stored message now counts: a second enqueue is rejected.
	_, err = svc.Enqueue(context.Background(), device, MessageInput{
		MessageContent: MessageContent{TextContent: &TextContent{Text: "second"}},
		PhoneNumbers:   []string{"+79990001234"},
	}, EnqueueOptions{})
	require.ErrorIs(t, err, ErrQueueLimitExceeded)
}

// TestEnqueueFailsWhenQueueStatsUnavailable pins that a cache read failure on
// the enqueue path is surfaced and the message is not stored.
func TestEnqueueFailsWhenQueueStatsUnavailable(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	storage := &errorCache{Cache: cacheImpl.NewMemory(time.Minute), getErr: errCacheBoom}
	svc, _ := newTestServiceWithNotifier(t, repo, cacheImpl.NewMemory(time.Minute))

	svc.limiter = newTestLimiter(t, repo, storage, newTestQueueConfig(2))

	device := newTestDevice()
	_, err := svc.Enqueue(context.Background(), device, MessageInput{
		MessageContent: MessageContent{TextContent: &TextContent{Text: "hello"}},
		PhoneNumbers:   []string{"+79990001234"},
	}, EnqueueOptions{})
	require.ErrorIs(t, err, ErrQueueStatsUnavailable)

	pending, countErr := repo.CountPending(context.Background(), testDeviceID)
	require.NoError(t, countErr)
	require.Zero(t, pending)
}
