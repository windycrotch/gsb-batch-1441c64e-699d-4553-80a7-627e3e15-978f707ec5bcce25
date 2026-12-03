//nolint:testpackage // the limiter and its reservations are unexported and are exercised directly.
package messages

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	cacheImpl "github.com/go-core-fx/cachefx/cache"
	"github.com/stretchr/testify/require"
)

func newTestQueueConfig(maxPending int64) QueueConfig {
	return QueueConfig{
		MaxPending:           maxPending,
		StatsRefreshInterval: time.Hour,
		StatsCacheTTL:        time.Minute,
	}
}

// TestCheckRejectsWhenStaleStatsUnderreportPending pins the refresh-window
// problem: the cached statistics still say the device has room, but the
// database (and the enqueue calls made inside the window) already reached the
// limit. Check must reject instead of trusting the stale snapshot.
func TestCheckRejectsWhenStaleStatsUnderreportPending(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(2))

	// Two messages already stored, but the cached snapshot predates them.
	insertTestMessage(t, repo, testDeviceID, "msg-1")
	insertTestMessage(t, repo, testDeviceID, "msg-2")

	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)
}

// TestCheckCountsReservationsInsideRefreshWindow pins the cumulative part of the
// bug: several enqueues between refreshes must all count toward MaxPending,
// even when the database is not yet up to date because the messages are still
// being inserted.
func TestCheckCountsReservationsInsideRefreshWindow(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(3))

	// A snapshot with no pending messages: every reservation below is inside the
	// refresh window.
	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	require.NoError(t, limiter.Check(ctx, testDeviceID))
	insertTestMessage(t, repo, testDeviceID, "msg-1")
	limiter.Commit(testDeviceID)

	require.NoError(t, limiter.Check(ctx, testDeviceID))
	insertTestMessage(t, repo, testDeviceID, "msg-2")
	limiter.Commit(testDeviceID)

	// Third slot fits exactly (2 pending + 1 = 3), which is still below the limit.
	require.NoError(t, limiter.Check(ctx, testDeviceID))
	insertTestMessage(t, repo, testDeviceID, "msg-3")
	limiter.Commit(testDeviceID)

	// The fourth one must be rejected: the pending count already reached MaxPending.
	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)
}

// TestCheckCountsInFlightReservations pins that slots reserved by concurrent
// enqueues whose messages are not inserted yet are counted too. Without it,
// N callers that pass the check before any insert would all be allowed.
func TestCheckCountsInFlightReservations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(2))

	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	// Two slots reserved, neither stored yet.
	require.NoError(t, limiter.Check(ctx, testDeviceID))
	require.NoError(t, limiter.Check(ctx, testDeviceID))

	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)
}

// TestReleaseReturnsReservation pins that a failed enqueue gives its slot back,
// so the next request is not rejected because of a message that was never stored.
func TestReleaseReturnsReservation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(1))

	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	require.NoError(t, limiter.Check(ctx, testDeviceID))
	// The enqueue failed: the slot is given back.
	limiter.Release(testDeviceID)

	require.NoError(t, limiter.Check(ctx, testDeviceID))
	limiter.Commit(testDeviceID)
}

// TestCheckWithoutStatsUsesReservations pins the "key not found" contract: no
// statistics is not an error and the enqueue is allowed, but the reservations
// accumulated since the last refresh still cap it.
func TestCheckWithoutStatsUsesReservations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(2))

	// No statistics in the cache at all.
	require.NoError(t, limiter.Check(ctx, testDeviceID))
	require.NoError(t, limiter.Check(ctx, testDeviceID))

	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)
}

// TestCheckFailsOnCacheReadError pins that a cache failure other than "key not
// found" must fail the enqueue with an identifiable error instead of falling
// back to "no limit".
func TestCheckFailsOnCacheReadError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	storage := &errorCache{Cache: cacheImpl.NewMemory(time.Minute), getErr: errCacheBoom}
	limiter := newTestLimiter(t, repo, storage, newTestQueueConfig(1))

	err := limiter.Check(ctx, testDeviceID)
	require.ErrorIs(t, err, ErrQueueStatsUnavailable)
	require.ErrorIs(t, err, errCacheBoom)
}

// TestCheckFailsOnCorruptedStats pins that a corrupted statistics entry surfaces
// as the identifiable error too, rather than being read as "no limit".
func TestCheckFailsOnCorruptedStats(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(1))

	require.NoError(t, cache.Set(ctx, limiter.makeKey(testDeviceID), []byte("not json")))

	err := limiter.Check(ctx, testDeviceID)
	require.ErrorIs(t, err, ErrQueueStatsUnavailable)
}

// TestCheckDisabledWithoutLimits pins that an empty queue configuration keeps
// Check a no-op.
func TestCheckDisabledWithoutLimits(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	storage := &errorCache{Cache: cacheImpl.NewMemory(time.Minute), getErr: errCacheBoom}
	limiter := newTestLimiter(t, repo, storage, QueueConfig{})

	require.NoError(t, limiter.Check(ctx, testDeviceID))
}

// TestCachedLimitReasonIsReported pins that a limit computed by a refresh is
// surfaced as the queue limit error on the next check.
func TestCachedLimitReasonIsReported(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(1))

	insertTestMessage(t, repo, testDeviceID, "msg-1")

	refreshNow(ctx, limiter, testDeviceID)

	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)
}

// TestRefreshStoresDatabasePendingCount pins the refresh contract: after a
// refresh the cached statistics match the database pending count.
func TestRefreshStoresDatabasePendingCount(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(10))

	insertTestMessage(t, repo, testDeviceID, "msg-1")
	insertTestMessage(t, repo, testDeviceID, "msg-2")
	// Scheduled in the future, so not counted as pending yet.
	insertTestScheduledMessage(t, repo, testDeviceID, "msg-3", time.Now().Add(time.Hour))

	refreshNow(ctx, limiter, testDeviceID)

	item, err := getLimitItem(ctx, limiter, testDeviceID)
	require.NoError(t, err)
	require.NotNil(t, item)
	require.Equal(t, int64(2), item.Pending)
	require.Empty(t, item.Reason)

	dbPending, err := repo.CountPending(ctx, testDeviceID)
	require.NoError(t, err)
	require.Equal(t, dbPending, item.Pending)
}

// TestRefreshKeepsPreviousStatsOnCountFailure pins that a failed count does not
// overwrite the previous statistics with a fabricated value.
func TestRefreshKeepsPreviousStatsOnCountFailure(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(10))

	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 5, ""))

	insertTestMessage(t, repo, testDeviceID, "msg-1")

	// A cancelled context makes the database read fail.
	refreshNow(ctx, limiter, testDeviceID)

	item, err := getLimitItem(ctx, limiter, testDeviceID)
	require.NoError(t, err)
	require.NotNil(t, item)
	require.Equal(t, int64(5), item.Pending)
}

// TestCacheWriteFailureDoesNotFailEnqueue pins that storing the statistics is
// best effort: a write failure is logged (and does not panic) and the message
// that was already stored stays counted by the limiter itself.
func TestCacheWriteFailureDoesNotFailEnqueue(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	storage := &errorCache{Cache: cacheImpl.NewMemory(time.Minute), setErr: errCacheBoom}
	limiter := newTestLimiter(t, repo, storage, newTestQueueConfig(3))

	// No statistics can be stored, so Check falls back to reservation counting.
	require.NoError(t, limiter.Check(ctx, testDeviceID))
	insertTestMessage(t, repo, testDeviceID, "msg-1")
	limiter.Commit(testDeviceID)

	require.NoError(t, limiter.Check(ctx, testDeviceID))
	insertTestMessage(t, repo, testDeviceID, "msg-2")
	limiter.Commit(testDeviceID)

	require.NoError(t, limiter.Check(ctx, testDeviceID))
	insertTestMessage(t, repo, testDeviceID, "msg-3")
	limiter.Commit(testDeviceID)

	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)

	// The refresh could not store its result, but enqueued messages are unaffected.
	refreshNow(ctx, limiter, testDeviceID)
}

// TestConcurrentEnqueuesRespectMaxPending pins the concurrency guarantee end to
// end: N goroutines call Check, insert a message on success and commit it.
// Exactly MaxPending messages may be stored.
func TestConcurrentEnqueuesRespectMaxPending(t *testing.T) {
	t.Parallel()

	const maxPending = 3
	const callers = 12

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(maxPending))

	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	var (
		wg       sync.WaitGroup
		mux      sync.Mutex
		accepted int
		rejected int
	)

	for i := range callers {
		wg.Go(func() {
			err := limiter.Check(ctx, testDeviceID)
			if errors.Is(err, ErrQueueLimitExceeded) {
				mux.Lock()
				rejected++
				mux.Unlock()
				return
			}
			require.NoError(t, err)

			msg := newMessageModel(testUserID, fmt.Sprintf("msg-%d", i), testDeviceID,
				[]string{"+79990001234"}, 0, nil, nil, nil, true, false)
			// Commit after the insert, mirroring Service.Enqueue.
			require.NoError(t, repo.Insert(msg))
			limiter.Commit(testDeviceID)

			mux.Lock()
			accepted++
			mux.Unlock()
		})
	}

	wg.Wait()

	require.Equal(t, maxPending, accepted)
	require.Equal(t, callers-maxPending, rejected)

	dbPending, err := repo.CountPending(ctx, testDeviceID)
	require.NoError(t, err)
	require.Equal(t, int64(maxPending), dbPending)
}

// TestRefreshResyncsReservations pins that after a refresh the cached count
// matches the database, and that a reservation made inside the refresh window
// keeps counting until its message is stored, so the limit is never bypassed.
func TestRefreshResyncsReservations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(3))

	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	// First message stored.
	require.NoError(t, limiter.Check(ctx, testDeviceID))
	insertTestMessage(t, repo, testDeviceID, "msg-1")
	limiter.Commit(testDeviceID)

	// Second slot reserved but not stored yet when the refresh runs.
	require.NoError(t, limiter.Check(ctx, testDeviceID))
	refreshNow(ctx, limiter, testDeviceID)

	item, err := getLimitItem(ctx, limiter, testDeviceID)
	require.NoError(t, err)
	require.NotNil(t, item)
	require.Equal(t, int64(1), item.Pending)

	// Store the reserved message; its slot stays counted.
	insertTestMessage(t, repo, testDeviceID, "msg-2")
	limiter.Commit(testDeviceID)

	// One more slot fits: 2 stored, MaxPending is 3.
	require.NoError(t, limiter.Check(ctx, testDeviceID))
	insertTestMessage(t, repo, testDeviceID, "msg-3")
	limiter.Commit(testDeviceID)

	// The queue is now full, even though the snapshot still says one is pending.
	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)

	refreshNow(ctx, limiter, testDeviceID)

	item, err = getLimitItem(ctx, limiter, testDeviceID)
	require.NoError(t, err)
	require.NotNil(t, item)
	require.Equal(t, int64(3), item.Pending)
	require.NotEmpty(t, item.Reason)
}

// TestRefreshDoesNotLoseConcurrentReservation pins that a reservation taken
// while the refresh is running survives the snapshot reset, so it cannot be
// silently forgotten.
func TestRefreshDoesNotLoseConcurrentReservation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(2))

	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	require.NoError(t, limiter.Check(ctx, testDeviceID))

	refreshNow(ctx, limiter, testDeviceID)

	// One slot is in flight, so only one more fits under MaxPending=2.
	require.NoError(t, limiter.Check(ctx, testDeviceID))
	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)
}

// TestCheckCountsCurrentEnqueueBeforeInsert pins the core refresh-window
// requirement at the call level described by the task: when the statistics have
// not been refreshed yet, the enqueue being processed itself is counted, so the
// request that reaches MaxPending is refused instead of being allowed by the
// stale snapshot.
func TestCheckCountsCurrentEnqueueBeforeInsert(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newTestRepository(t)
	cache := cacheImpl.NewMemory(time.Minute)
	limiter := newTestLimiter(t, repo, cache, newTestQueueConfig(2))

	// A snapshot written before either message was enqueued.
	require.NoError(t, setLimitItem(t, limiter, testDeviceID, 0, ""))

	require.NoError(t, limiter.Check(ctx, testDeviceID))
	require.NoError(t, limiter.Check(ctx, testDeviceID))

	// The third request is counted on top of the two in-flight enqueues.
	require.ErrorIs(t, limiter.Check(ctx, testDeviceID), ErrQueueLimitExceeded)
}

// TestRepeatedSameStateReportAppliesRecipients pins that a report whose
// message state equals the stored one still applies its recipient progress,
// so the parsing of the report payload is not skipped by the cancellation guard.
func TestRepeatedSameStateReportAppliesRecipients(t *testing.T) {
	t.Parallel()

	repo := newTestRepository(t)
	message := insertTestMessage(t, repo, testDeviceID, "msg-1")

	require.NoError(t, repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateSent,
		Recipients: []messageRecipientModel{
			newMessageRecipient("+79990001234", ProcessingStateSent, nil),
		},
	}))

	// A repeated Sent report with an error detail must still update the recipient.
	deliveryError := "delivery failed"
	require.NoError(t, repo.UpdateState(&messageModel{
		ID:    message.ID,
		State: ProcessingStateSent,
		Recipients: []messageRecipientModel{
			newMessageRecipient("+79990001234", ProcessingStateFailed, &deliveryError),
		},
	}))

	recipients := loadTestRecipients(t, repo, message.ID)
	require.Equal(t, string(ProcessingStateFailed), string(recipients[0].State))
	require.Equal(t, deliveryError, *recipients[0].Error)
	require.Equal(t, ProcessingStateSent, loadTestMessage(t, repo, message.ID).State)
}
