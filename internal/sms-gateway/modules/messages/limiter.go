package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/go-core-fx/cachefx/cache"
	"github.com/samber/lo"
	"go.uber.org/zap"
)

type limitItem struct {
	Reason string `json:"reason"`
	// Pending is the number of messages pending for the device at the moment the
	// statistics were refreshed. It lets Check combine the snapshot with the
	// messages enqueued after it was taken.
	Pending int64 `json:"pending"`
}

func (i *limitItem) Marshal() ([]byte, error) {
	data, err := json.Marshal(i)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal limit item: %w", err)
	}

	return data, nil
}

func (i *limitItem) Unmarshal(data []byte) error {
	if err := json.Unmarshal(data, i); err != nil {
		return fmt.Errorf("failed to unmarshal limit item: %w", err)
	}

	return nil
}

// deviceReservations tracks the queue slots consumed by Enqueue calls.
//
// accepted counts the slots taken since the last stored statistics, including
// those still in flight. The snapshot pending count does not include them, so
// Check adds them on top. inFlight marks the subset whose message has not been
// inserted yet: those are also absent from a fresh database count, which is why
// a check that re-reads the count must not add them twice.
type deviceReservations struct {
	accepted int64
	inFlight int64
}

type Limiter struct {
	config QueueConfig

	messages *Repository
	cache    *cache.Typed[*limitItem]

	refreshQueue map[string]struct{}
	reserved     map[string]*deviceReservations
	mux          sync.Mutex

	metrics *metrics
	logger  *zap.Logger
}

func NewLimiter(
	config QueueConfig,
	messages *Repository,
	storage cache.Cache,
	metrics *metrics,
	logger *zap.Logger,
) *Limiter {
	return &Limiter{
		config: config,

		messages: messages,
		cache:    cache.NewTyped[*limitItem](storage),

		refreshQueue: make(map[string]struct{}),
		reserved:     make(map[string]*deviceReservations),
		mux:          sync.Mutex{},

		metrics: metrics,
		logger:  logger,
	}
}

func (l *Limiter) Run(ctx context.Context) {
	l.logger.Info("Starting limiter...")
	ticker := time.NewTicker(l.config.StatsRefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			l.logger.Info("Limiter stopped")
			return
		case <-ticker.C:
			l.process(ctx)
		}
	}
}

// Check verifies the device queue limits and reserves one pending slot when the
// enqueue is allowed.
//
// The statistics in the cache are a snapshot taken at refresh time, so on their
// own they would let messages enqueued inside the refresh window bypass
// MaxPending. Check therefore combines the snapshot with a fresh database count
// and with the slots reserved by in-flight Enqueue calls, and only then decides.
// On success the caller must either Commit the reservation after the message was
// stored, or Release it if the enqueue failed.
func (l *Limiter) Check(ctx context.Context, deviceID string) error {
	if l.config.IsEmpty() {
		return nil
	}

	item, err := l.cache.Get(ctx, l.makeKey(deviceID))
	switch {
	case errors.Is(err, cache.ErrKeyNotFound):
		// No statistics yet: there is nothing to compare against, so the check
		// passes. Slots reserved since the last snapshot are still accumulated,
		// so a device that is never refreshed cannot enqueue without bound.
		return l.reserve(ctx, deviceID, 0, false)
	case err != nil:
		// A cache failure must not be read as "no limit": refuse the enqueue and
		// let the caller detect the cause.
		l.metrics.IncLimiterQueryError(checkMaxPending)
		return fmt.Errorf("%w: %w", ErrQueueStatsUnavailable, err)
	}

	if item == nil {
		item = new(limitItem)
	}

	if item.Reason != "" {
		return l.reject(item.Reason)
	}

	if l.config.MaxPending <= 0 {
		l.metrics.IncLimiterCheck(false)
		return nil
	}

	return l.reserve(ctx, deviceID, item.Pending, true)
}

// Commit marks a reserved slot as stored. The slot stays counted through the
// in-flight accounting until the next refresh snapshot includes the message.
func (l *Limiter) Commit(deviceID string) {
	l.mux.Lock()
	defer l.mux.Unlock()

	r, ok := l.reserved[deviceID]
	if !ok {
		return
	}

	if r.inFlight > 0 {
		r.inFlight--
	}

	l.forgetIfIdle(deviceID, r)
}

// Release returns a reserved slot when the message could not be stored.
func (l *Limiter) Release(deviceID string) {
	l.mux.Lock()
	defer l.mux.Unlock()

	r, ok := l.reserved[deviceID]
	if !ok {
		return
	}

	if r.inFlight > 0 {
		r.inFlight--
	}
	if r.accepted > 0 {
		r.accepted--
	}

	l.forgetIfIdle(deviceID, r)
}

// forgetIfIdle drops the reservation record of a device once it no longer holds
// any slot, so devices that stop enqueuing do not leak entries. Callers must
// hold l.mux.
func (l *Limiter) forgetIfIdle(deviceID string, r *deviceReservations) {
	if r.accepted == 0 && r.inFlight == 0 {
		delete(l.reserved, deviceID)
	}
}

// reserve decides whether one more slot fits under MaxPending and reserves it.
//
// Counting and reserving happen under the same lock, so two concurrent checks
// cannot both act on the same pending count. When the statistics exist
// (withStats), the pending count is re-read from the database inside the lock:
// that is the only way to see messages stored after the snapshot was taken.
// The in-flight reservations are absent from that count and are added on top.
// When the count read fails the snapshot is used instead, and the snapshot plus
// the reservations since it is a conservative upper bound, so a database
// failure fails closed rather than open.
func (l *Limiter) reserve(ctx context.Context, deviceID string, snapshotPending int64, withStats bool) error {
	if l.config.MaxPending <= 0 {
		l.metrics.IncLimiterCheck(false)
		return nil
	}

	l.mux.Lock()
	defer l.mux.Unlock()

	r, ok := l.reserved[deviceID]
	if !ok {
		r = new(deviceReservations)
		l.reserved[deviceID] = r
	}

	var effective int64
	if withStats {
		dbPending := snapshotPending
		if count, countErr := l.messages.CountPending(ctx, deviceID); countErr != nil {
			l.logger.Error("failed to count pending messages", zap.String("device_id", deviceID), zap.Error(countErr))
			l.metrics.IncLimiterQueryError(checkMaxPending)
			// A failed count still knows about the reservations: the snapshot plus
			// everything enqueued since it is a conservative upper bound.
			dbPending = snapshotPending + r.accepted
		} else {
			dbPending = count
		}

		// Both terms count each stored message once: the snapshot counts what was
		// pending when it was taken, accepted counts the reservations made after
		// it (stored or still in flight). Taking the maximum keeps the estimate
		// accurate when the snapshot lags behind the database, and still counts an
		// in-flight message that neither term includes yet.
		effective = max(dbPending, snapshotPending+r.accepted)
	} else {
		effective = r.accepted
	}

	if effective >= l.config.MaxPending {
		return l.rejectLocked(deviceID, effective)
	}

	r.accepted++
	r.inFlight++

	l.metrics.IncLimiterCheck(false)
	return nil
}

func (l *Limiter) reject(reason string) error {
	l.logger.Warn("Queue limit exceeded", zap.String("reason", reason))
	l.metrics.IncLimiterCheck(true)

	return fmt.Errorf("%w: %s", ErrQueueLimitExceeded, reason)
}

func (l *Limiter) rejectLocked(deviceID string, effective int64) error {
	l.logger.Warn(
		"Queue limit exceeded",
		zap.String("device_id", deviceID),
		zap.Int64("pending", effective),
		zap.Int64("max_pending", l.config.MaxPending),
	)
	l.metrics.IncLimiterCheck(true)

	return fmt.Errorf(
		"%w: too many pending messages: %d / %d",
		ErrQueueLimitExceeded, effective, l.config.MaxPending,
	)
}

func (l *Limiter) Refresh(_ context.Context, deviceID string) error {
	l.mux.Lock()
	defer l.mux.Unlock()

	l.refreshQueue[deviceID] = struct{}{}

	l.logger.Debug("Queued device for refresh", zap.String("device_id", deviceID))
	l.metrics.IncLimiterRefresh()
	return nil
}

func (l *Limiter) process(ctx context.Context) {
	l.mux.Lock()
	ids := slices.AppendSeq(make([]string, 0, len(l.refreshQueue)), maps.Keys(l.refreshQueue))
	clear(l.refreshQueue)
	l.mux.Unlock()

	if len(ids) == 0 {
		return
	}

	l.logger.Debug("Refreshing queue limits", zap.Int("count", len(ids)))
	l.metrics.SetLimiterBatchSize(len(ids))

	for _, deviceID := range ids {
		l.processOne(ctx, deviceID)
	}
}

func (l *Limiter) processOne(ctx context.Context, deviceID string) {
	// Reservations made before this point may or may not be visible to the
	// database count below. Taking their in-flight markers as the new baseline
	// keeps every reservation made after the count, so the snapshot never loses
	// one.
	l.mux.Lock()
	acceptedStart, inFlightStart := int64(0), int64(0)
	if r, ok := l.reserved[deviceID]; ok {
		acceptedStart, inFlightStart = r.accepted, r.inFlight
	}
	l.mux.Unlock()

	item, ok := l.processDevice(ctx, deviceID)
	if !ok {
		// The count failed: keep the previous statistics instead of replacing
		// them with a value that was never read.
		return
	}

	if err := l.cache.Set(ctx, l.makeKey(deviceID), item, cache.WithTTL(l.config.StatsCacheTTL)); err != nil {
		// Storing the statistics only affects later checks; the messages enqueued
		// so far are already stored and must not be reported as failed.
		l.logger.Warn(
			"failed to cache limit item",
			zap.String("device_id", deviceID),
			zap.Any("item", item),
			zap.Error(err),
		)
		return
	}

	// The stored snapshot now accounts for the messages that were stored before
	// the count. The new baseline keeps the reservations that happened during the
	// refresh plus those still in flight, so a subsequent check neither loses a
	// reservation nor counts a stored message twice.
	l.mux.Lock()
	if r, ok := l.reserved[deviceID]; ok {
		r.accepted = inFlightStart + max(0, r.accepted-acceptedStart)
		l.forgetIfIdle(deviceID, r)
	}
	l.mux.Unlock()
}

func (l *Limiter) processDevice(ctx context.Context, deviceID string) (*limitItem, bool) {
	item := new(limitItem)

	if l.config.MaxPending > 0 {
		pendingCount, err := l.messages.CountPending(ctx, deviceID)
		if err != nil {
			l.logger.Error("failed to count pending messages", zap.String("device_id", deviceID), zap.Error(err))
			l.metrics.IncLimiterQueryError(checkMaxPending)
			return nil, false
		}

		item.Pending = pendingCount
		if pendingCount >= l.config.MaxPending {
			item.Reason = fmt.Sprintf("too many pending messages: %d / %d", pendingCount, l.config.MaxPending)
			return item, true
		}
	}

	if reason := l.checkOldestPending(ctx, deviceID); reason != "" {
		item.Reason = reason
		return item, true
	}

	if reason := l.checkLastStates(ctx, deviceID); reason != "" {
		item.Reason = reason
		return item, true
	}

	return item, true
}

func (l *Limiter) checkOldestPending(ctx context.Context, deviceID string) string {
	if l.config.MaxPendingAge <= 0 {
		return ""
	}

	oldestPending, err := l.messages.GetOldestPendingTime(ctx, deviceID)
	if err != nil {
		l.logger.Error("failed to get oldest pending message", zap.String("device_id", deviceID), zap.Error(err))
		l.metrics.IncLimiterQueryError(checkMaxPendingAge)
		return ""
	}

	if oldestPending != nil && time.Since(*oldestPending) > l.config.MaxPendingAge {
		return fmt.Sprintf("too old pending message: %s", oldestPending.Format(time.RFC3339))
	}

	return ""
}

func (l *Limiter) checkLastStates(ctx context.Context, deviceID string) string {
	if l.config.MaxFailed <= 0 || l.config.MaxFailedAge <= 0 {
		return ""
	}

	since := time.Now().Add(-l.config.MaxFailedAge)
	lastStates, err := l.messages.GetStatesInTimeWindow(ctx, deviceID, since, l.config.MaxFailed)
	if err != nil {
		l.logger.Error("failed to get failed states in time window", zap.String("device_id", deviceID), zap.Error(err))
		l.metrics.IncLimiterQueryError(checkMaxFailed)
		return ""
	}

	if len(lastStates) < l.config.MaxFailed {
		return ""
	}

	if lo.EveryBy(
		lastStates,
		func(state ProcessingState) bool {
			return state == ProcessingStateFailed
		},
	) {
		return "too many failed messages"
	}

	return ""
}

func (l *Limiter) makeKey(deviceID string) string {
	return "limit:" + deviceID
}
