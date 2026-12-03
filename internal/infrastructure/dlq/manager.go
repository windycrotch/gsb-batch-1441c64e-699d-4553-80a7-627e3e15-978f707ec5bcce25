package dlq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/emoss08/gtc/internal/core/domain"
	"github.com/emoss08/gtc/internal/core/ports"
	"github.com/emoss08/gtc/internal/infrastructure/metrics"
)

// ErrShuttingDown is returned by retry/discard operations accepted before
// BeginShutdown closed the mutation gate. Once the process is stopping, no
// dead-letter entry may be changed through the manager.
var ErrShuttingDown = errors.New("dead-letter manager is shutting down")

// Manager owns the dead-letter queue: it counts repeated failures of the
// same event per sink, parks poison events once a threshold is reached, and
// serves the triage API (list/retry/discard). Retries are delivered to the
// sink layer registered by the decorator — below transforms, so a parked
// event is never re-transformed (masking is not idempotent).
type Manager struct {
	store        Store
	threshold    int
	retryTimeout time.Duration
	logger       *slog.Logger

	mu       sync.Mutex
	failures map[string]failureRecord // key: "<sink>:<event_id>"
	sinks    map[string]domain.Sink   // sink name -> resilience-wrapped sink

	// lifecycleMu guards stopping and the admission of in-flight mutations.
	// beginMutation takes the read lock (so a stopped gate cannot race an
	// admission); BeginShutdown takes the write lock to flip the gate and
	// then waits for every admitted operation's opsWG.Done.
	lifecycleMu sync.RWMutex
	stopping    bool
	opsWG       sync.WaitGroup
}

type failureRecord struct {
	count int
	first time.Time
}

var _ ports.DLQManager = (*Manager)(nil)

type ManagerParams struct {
	Store Store
	// Threshold is how many times the same event must fail a sink (one
	// full resilience cycle each, across stream replays) before parking.
	Threshold    int
	RetryTimeout time.Duration
	Logger       *slog.Logger
}

func NewManager(p ManagerParams) *Manager {
	if p.Threshold <= 0 {
		p.Threshold = 3
	}
	if p.RetryTimeout <= 0 {
		p.RetryTimeout = 10 * time.Second
	}
	return &Manager{
		store:        p.Store,
		threshold:    p.Threshold,
		retryTimeout: p.RetryTimeout,
		logger:       p.Logger.With(slog.String("component", "dlq")),
		failures:     make(map[string]failureRecord),
		sinks:        make(map[string]domain.Sink),
	}
}

// BeginShutdown closes the mutation gate for the rest of the process: later
// Retry, RetryAll and Discard calls fail with ErrShuttingDown without touching
// the store, so a service that is stopping can neither accept new triage
// requests nor change a dead-letter entry. It waits for mutations already
// admitted to finish (bounded by ctx); the gate is flipped synchronously
// before that wait, so rejection starts immediately. Idempotent.
func (m *Manager) BeginShutdown(ctx context.Context) error {
	m.lifecycleMu.Lock()
	m.stopping = true
	m.lifecycleMu.Unlock()

	finished := make(chan struct{})
	go func() {
		m.opsWG.Wait()
		close(finished)
	}()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ShuttingDown reports whether the mutation gate is closed.
func (m *Manager) ShuttingDown() bool {
	m.lifecycleMu.RLock()
	defer m.lifecycleMu.RUnlock()
	return m.stopping
}

// beginMutation admits one retry/discard operation. A nil error means the
// caller must call m.opsWG.Done() when the operation finishes.
func (m *Manager) beginMutation() error {
	m.lifecycleMu.RLock()
	defer m.lifecycleMu.RUnlock()
	if m.stopping {
		return ErrShuttingDown
	}
	m.opsWG.Add(1)
	return nil
}

// WrapSink decorates a (resilience-wrapped) sink with dead-lettering and
// registers it as the retry target for its entries.
func (m *Manager) WrapSink(inner domain.Sink) domain.Sink {
	m.mu.Lock()
	m.sinks[inner.Name()] = inner
	m.mu.Unlock()
	return &Sink{inner: inner, manager: m}
}

// recordFailure increments the failure count for (sink, event) and reports
// whether the parking threshold has been reached.
func (m *Manager) recordFailure(sinkName, eventID string) (int, time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	key := sinkName + ":" + eventID
	rec := m.failures[key]
	if rec.count == 0 {
		rec.first = time.Now().UTC()
	}
	rec.count++
	m.failures[key] = rec
	return rec.count, rec.first, rec.count >= m.threshold
}

func (m *Manager) clearFailure(sinkName, eventID string) {
	m.mu.Lock()
	delete(m.failures, sinkName+":"+eventID)
	m.mu.Unlock()
}

// failureInfo reports how many failure cycles the event went through and
// when the first was. An event never counted (a permanent failure isolated
// on first sight) has failed once, now.
func (m *Manager) failureInfo(sinkName, eventID string) (int, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.failures[sinkName+":"+eventID]; ok && rec.count > 0 {
		return rec.count, rec.first
	}
	return 1, time.Now().UTC()
}

// clearFailures forgets recorded failures for a delivered batch. Failures are
// rare, so the common case is one map length check.
func (m *Manager) clearFailures(sinkName string, events []domain.CDCEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.failures) == 0 {
		return
	}
	for i := range events {
		delete(m.failures, sinkName+":"+events[i].ID)
	}
}

func (m *Manager) park(
	ctx context.Context,
	sinkName string,
	event domain.CDCEvent,
	cause error,
	attempts int,
	firstFailed time.Time,
) error {
	entry := domain.DeadLetterEntry{
		ID:            sinkName + ":" + event.ID,
		SinkName:      sinkName,
		Schema:        event.Schema,
		Table:         event.Table,
		Operation:     event.Operation.String(),
		LSN:           event.Metadata.LSN,
		Error:         cause.Error(),
		Attempts:      attempts,
		FirstFailedAt: firstFailed,
		LastFailedAt:  time.Now().UTC(),
		Event:         event,
	}

	if err := m.store.Park(ctx, entry); err != nil {
		return err
	}

	m.clearFailure(sinkName, event.ID)
	metrics.DLQParkedTotal.WithLabelValues(sinkName).Inc()
	m.updateDepthGauge(ctx)

	m.logger.Warn("event parked in dead-letter queue",
		slog.String("entry_id", entry.ID),
		slog.String("sink", sinkName),
		slog.String("table", entry.Schema+"."+entry.Table),
		slog.String("error", entry.Error),
		slog.Int("attempts", attempts),
	)
	return nil
}

// --- ports.DLQManager ---

func (m *Manager) List(ctx context.Context, limit int) ([]domain.DeadLetterEntry, error) {
	return m.store.List(ctx, limit)
}

func (m *Manager) Len(ctx context.Context) (int64, error) {
	return m.store.Len(ctx)
}

func (m *Manager) Retry(ctx context.Context, id string) error {
	if err := m.beginMutation(); err != nil {
		return err
	}
	defer m.opsWG.Done()

	entry, err := m.store.Get(ctx, id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	sink, ok := m.sinks[entry.SinkName]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("sink %q is not active in this instance", entry.SinkName)
	}

	retryCtx, cancel := context.WithTimeout(ctx, m.retryTimeout)
	defer cancel()

	if procErr := sink.Process(retryCtx, []domain.CDCEvent{entry.Event}); procErr != nil {
		entry.Attempts++
		entry.Error = procErr.Error()
		entry.LastFailedAt = time.Now().UTC()
		if parkErr := m.store.Park(ctx, *entry); parkErr != nil {
			m.logger.Error("failed to update dead-letter entry after retry",
				slog.String("entry_id", id), slog.String("error", parkErr.Error()))
		}
		metrics.DLQRetriedTotal.WithLabelValues(entry.SinkName, "failure").Inc()
		return fmt.Errorf("retry failed: %w", procErr)
	}

	if err := m.store.Remove(ctx, id); err != nil {
		return fmt.Errorf("retry succeeded but entry removal failed: %w", err)
	}
	metrics.DLQRetriedTotal.WithLabelValues(entry.SinkName, "success").Inc()
	m.updateDepthGauge(ctx)

	m.logger.Info("dead-letter entry retried successfully",
		slog.String("entry_id", id), slog.String("sink", entry.SinkName))
	return nil
}

func (m *Manager) RetryAll(ctx context.Context) (domain.RetryResult, error) {
	if err := m.beginMutation(); err != nil {
		return domain.RetryResult{}, err
	}
	defer m.opsWG.Done()

	entries, err := m.store.List(ctx, 0)
	if err != nil {
		return domain.RetryResult{}, err
	}

	result := domain.RetryResult{}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		result.Retried++
		if err := m.Retry(ctx, entry.ID); err != nil {
			result.Failed++
			result.Failures = append(result.Failures, domain.RetryFailure{
				ID:    entry.ID,
				Error: err.Error(),
			})
			// The gate closed mid-sweep (shutdown started): stop issuing
			// retries and surface the rejection together with the counts.
			if errors.Is(err, ErrShuttingDown) {
				result.Success = false
				return result, err
			}
		} else {
			result.Succeeded++
		}
	}
	result.Success = result.Failed == 0
	return result, nil
}

func (m *Manager) Discard(ctx context.Context, id string) error {
	if err := m.beginMutation(); err != nil {
		return err
	}
	defer m.opsWG.Done()

	if err := m.store.Remove(ctx, id); err != nil {
		return err
	}
	m.updateDepthGauge(ctx)
	m.logger.Info("dead-letter entry discarded", slog.String("entry_id", id))
	return nil
}

func (m *Manager) updateDepthGauge(ctx context.Context) {
	if n, err := m.store.Len(ctx); err == nil {
		metrics.DLQEntries.Set(float64(n))
	}
}
