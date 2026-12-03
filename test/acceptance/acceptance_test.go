package acceptance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/emoss08/gtc/internal/core/domain"
	"github.com/emoss08/gtc/internal/core/ports"
	"github.com/emoss08/gtc/internal/core/services"
	"github.com/emoss08/gtc/internal/infrastructure/dlq"
	"github.com/emoss08/gtc/internal/infrastructure/resilience"
	"github.com/emoss08/gtc/internal/infrastructure/server"
)

// ---------------------------------------------------------------------------
// Fakes: a fake dead-letter store and scripted downstream sinks.
// ---------------------------------------------------------------------------

// accStore is an in-memory dlq.Store with the same semantics as the Redis
// store (not-found sentinel, newest-independent listing, O(1) length).
type accStore struct {
	mu      sync.Mutex
	entries map[string]domain.DeadLetterEntry
}

var _ dlq.Store = (*accStore)(nil)

func newAccStore() *accStore {
	return &accStore{entries: make(map[string]domain.DeadLetterEntry)}
}

func (s *accStore) Park(_ context.Context, entry domain.DeadLetterEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[entry.ID] = entry
	return nil
}

func (s *accStore) Get(_ context.Context, id string) (*domain.DeadLetterEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok {
		return nil, dlq.ErrNotFound
	}
	return &entry, nil
}

func (s *accStore) List(_ context.Context, limit int) ([]domain.DeadLetterEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.DeadLetterEntry, 0, len(s.entries))
	for _, entry := range s.entries {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *accStore) Remove(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[id]; !ok {
		return dlq.ErrNotFound
	}
	delete(s.entries, id)
	return nil
}

func (s *accStore) Len(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.entries)), nil
}

func (s *accStore) snapshotIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.entries))
	for id := range s.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// accRefused mimics a TCP connection refused so domain.IsUnavailable classifies
// it exactly like a real downstream that is not listening.
func accRefused() error {
	return &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: os.NewSyscallError("connect", syscall.ECONNREFUSED),
	}
}

// accSink is a downstream that can be switched down/up and records every
// event it applied, in order.
type accSink struct {
	name string

	mu      sync.Mutex
	down    bool
	applied []string
	calls   int
}

func newAccSink(name string) *accSink { return &accSink{name: name} }

func (s *accSink) Name() string                     { return s.name }
func (s *accSink) Initialize(context.Context) error { return nil }
func (s *accSink) Shutdown(context.Context) error   { return nil }
func (s *accSink) HealthCheck(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return accRefused()
	}
	return nil
}

func (s *accSink) Process(_ context.Context, events []domain.CDCEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.down {
		return fmt.Errorf("%s process batch: %w", s.name, accRefused())
	}
	for _, event := range events {
		s.applied = append(s.applied, event.ID)
	}
	return nil
}

func (s *accSink) setDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

func (s *accSink) appliedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.applied)
}

// accWALReader / accWALInfo stand in for the replication reader; the
// acceptance paths drive ProcessBatch directly, so Start is never used.
type accWALReader struct{}

func (accWALReader) Start(context.Context, ports.WALBatchHandler) error { return nil }
func (accWALReader) Stop(context.Context) error                         { return nil }
func (accWALReader) CurrentLSN() string                                 { return "0/0" }

type accWALInfo struct{}

func (accWALInfo) Streaming() bool    { return true }
func (accWALInfo) CurrentLSN() string { return "0/1" }

// accChecker is a HealthChecker whose answer is fixed by the test. Keeping it
// fully healthy means a /readiness 503 is driven solely by stall records,
// which is the contract under test.
type accChecker struct {
	ready    bool
	statuses map[string]bool
}

func (c *accChecker) IsReady() bool                 { return c.ready }
func (c *accChecker) SinkStatuses() map[string]bool { return c.statuses }

// ---------------------------------------------------------------------------
// Environment: the real CDC service + real HTTP server + real DLQ manager
// wired to the fakes, served over a real loopback HTTP listener.
// ---------------------------------------------------------------------------

type accEnv struct {
	t       *testing.T
	ctx     context.Context
	httpCli *http.Client
	store   *accStore
	mgr     *dlq.Manager
	srv     *server.Server
	httpSrv *httptest.Server
	checker *accChecker
	a       *accSink
	b       *accSink
	svc     ports.CDCService
}

func newAccEnv(t *testing.T) *accEnv {
	t.Helper()

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := newAccStore()
	mgr := dlq.NewManager(dlq.ManagerParams{
		Store:        store,
		Threshold:    3,
		RetryTimeout: 2 * time.Second,
		Logger:       logger,
	})

	a := newAccSink("downstream-a")
	b := newAccSink("downstream-b")

	// Production layering for the stall path: DLQ decorator over the
	// resilience (retry + circuit breaker) wrapper over the fake sink.
	// The outage must propagate as unavailable and never park anything.
	resCfg := resilience.ResilienceConfig{
		AttemptTimeout:      time.Second,
		MaxRetries:          1,
		InitialBackoff:      time.Millisecond,
		MaxBackoff:          2 * time.Millisecond,
		CircuitOpenDuration: 20 * time.Millisecond,
		FailureThreshold:    5,
	}
	wrap := func(sink domain.Sink) domain.Sink {
		return mgr.WrapSink(resilience.NewResilientSink(sink, resCfg))
	}

	svc := services.NewCDCService(services.CDCServiceParams{
		WALReader: accWALReader{},
		Registry: services.NewSinkRegistryWithSinks(services.RegistryParams{
			Sinks: []domain.Sink{wrap(a), wrap(b)},
		}),
		Logger: logger,
		Config: services.CDCServiceConfig{
			ParallelSinks:       true,
			StallBackoffInitial: time.Millisecond,
			StallBackoffMax:     5 * time.Millisecond,
		},
	})

	checker := &accChecker{
		ready:    true,
		statuses: map[string]bool{"downstream-a": true, "downstream-b": true},
	}
	srv := server.New(server.ServerParams{
		Config:  server.Config{Port: 0},
		Checker: checker,
		DLQ:     mgr,
		Stalls:  svc,
		WAL:     accWALInfo{},
		Logger:  logger,
	})
	httpSrv := httptest.NewServer(srv.Router())
	t.Cleanup(httpSrv.Close)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = svc.Stop(stopCtx)
	})

	return &accEnv{
		t:       t,
		ctx:     ctx,
		httpCli: &http.Client{Timeout: 10 * time.Second},
		store:   store,
		mgr:     mgr,
		srv:     srv,
		httpSrv: httpSrv,
		checker: checker,
		a:       a,
		b:       b,
		svc:     svc,
	}
}

func (e *accEnv) doRequest(method, path, body string) (int, map[string]any, []byte) {
	e.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewBufferString(body)
	}
	req, err := http.NewRequestWithContext(e.ctx, method, e.httpSrv.URL+path, reader)
	if err != nil {
		e.t.Fatalf("build request %s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.httpCli.Do(req)
	if err != nil {
		e.t.Fatalf("request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	return resp.StatusCode, decoded, raw
}

func (e *accEnv) get(path string) (int, map[string]any, []byte) {
	return e.doRequest(http.MethodGet, path, "")
}

func (e *accEnv) post(path, body string) (int, map[string]any, []byte) {
	return e.doRequest(http.MethodPost, path, body)
}

func accWait(t *testing.T, what string, deadline time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type accReadiness struct {
	Status       string `json:"status"`
	StalledSinks []struct {
		Sink     string    `json:"sink"`
		Since    time.Time `json:"since"`
		Attempts int       `json:"attempts"`
		Error    string    `json:"error"`
	} `json:"stalled_sinks"`
}

func (e *accEnv) readiness() (int, accReadiness) {
	code, _, raw := e.get("/readiness")
	var resp accReadiness
	if err := json.Unmarshal(raw, &resp); err != nil {
		e.t.Fatalf("invalid readiness JSON %q: %v", raw, err)
	}
	return code, resp
}

func (e *accEnv) statsSink(name string) map[string]any {
	_, _, raw := e.get("/api/stats")
	var stats struct {
		Ready bool             `json:"ready"`
		Sinks []map[string]any `json:"sinks"`
	}
	if err := json.Unmarshal(raw, &stats); err != nil {
		e.t.Fatalf("invalid stats JSON: %v", err)
	}
	for _, sink := range stats.Sinks {
		if sink["name"] == name {
			return sink
		}
	}
	return nil
}

func accBatch(ids ...string) []domain.CDCEvent {
	events := make([]domain.CDCEvent, len(ids))
	for i, id := range ids {
		events[i] = domain.CDCEvent{
			ID:        id,
			Operation: domain.OperationUpdate,
			Schema:    "public",
			Table:     "shipments",
			NewData:   map[string]any{"id": id},
			Metadata:  domain.EventMetadata{LSN: id},
		}
	}
	return events
}

func (e *accEnv) runBatchAsync(ids ...string) <-chan []domain.SinkResult {
	ch := make(chan []domain.SinkResult, 1)
	go func() {
		ch <- e.svc.ProcessBatch(e.ctx, accBatch(ids...))
	}()
	return ch
}

func accAwaitResults(t *testing.T, ch <-chan []domain.SinkResult) []domain.SinkResult {
	t.Helper()
	select {
	case results := <-ch:
		return results
	case <-time.After(10 * time.Second):
		t.Fatal("the batch never completed")
		return nil
	}
}

func accAllSucceeded(results []domain.SinkResult) bool {
	for _, result := range results {
		if !result.Success {
			return false
		}
	}
	return true
}

func (e *accEnv) seedEntry(id, sinkName string) domain.DeadLetterEntry {
	e.t.Helper()
	entry := domain.DeadLetterEntry{
		ID:            id,
		SinkName:      sinkName,
		Schema:        "public",
		Table:         "orders",
		Operation:     "UPDATE",
		LSN:           id,
		Error:         "document rejected by destination",
		Attempts:      3,
		FirstFailedAt: time.Now().UTC().Add(-time.Minute),
		LastFailedAt:  time.Now().UTC(),
		Event: domain.CDCEvent{
			ID:        id,
			Operation: domain.OperationUpdate,
			Schema:    "public",
			Table:     "orders",
			NewData:   map[string]any{"id": id},
			Metadata:  domain.EventMetadata{LSN: id},
		},
	}
	if err := e.store.Park(e.ctx, entry); err != nil {
		e.t.Fatalf("seed DLQ entry %s: %v", id, err)
	}
	return entry
}

func (e *accEnv) dlqList() (int64, []domain.DeadLetterEntry) {
	e.t.Helper()
	code, _, raw := e.get("/dlq")
	if code != http.StatusOK {
		e.t.Fatalf("GET /dlq: unexpected code %d body %s", code, raw)
	}
	var list struct {
		Total   int64                    `json:"total"`
		Entries []domain.DeadLetterEntry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		e.t.Fatalf("invalid DLQ list JSON: %v", err)
	}
	return list.Total, list.Entries
}

// ---------------------------------------------------------------------------
// Scenario 1: one downstream stalls, stays recorded while down, and fully
// converges (503 -> 200, stats.stalled disappears) once it takes the backlog.
// ---------------------------------------------------------------------------

func TestAcceptanceSingleSinkStallConverges(t *testing.T) {
	e := newAccEnv(t)

	e.a.setDown(true)
	results := e.runBatchAsync("acc-1")

	accWait(t, "readiness reports the stalled downstream-a", 5*time.Second, func() bool {
		code, ready := e.readiness()
		return code == http.StatusServiceUnavailable &&
			ready.Status == "not_ready" &&
			len(ready.StalledSinks) == 1 &&
			ready.StalledSinks[0].Sink == "downstream-a" &&
			ready.StalledSinks[0].Attempts > 0 &&
			!ready.StalledSinks[0].Since.IsZero()
	})

	// /api/stats attaches the stall to that sink only.
	st := e.statsSink("downstream-a")
	if st == nil {
		t.Fatal("/api/stats must list downstream-a")
	}
	if _, ok := st["stalled"]; !ok {
		t.Fatalf("downstream-a stats must carry stalled while held: %+v", st)
	}
	if st := e.statsSink("downstream-b"); st != nil {
		if _, ok := st["stalled"]; ok {
			t.Fatalf("the healthy second sink must not carry stalled: %+v", st)
		}
	}
	if n, _ := e.store.Len(e.ctx); n != 0 {
		t.Fatalf("an unavailable sink must never park events, got %d dead letters", n)
	}

	// Recovery: the held backlog is delivered and the lifecycle converges.
	e.a.setDown(false)
	if rs := accAwaitResults(t, results); !accAllSucceeded(rs) {
		t.Fatalf("the held batch must succeed once the sink recovers: %+v", rs)
	}

	accWait(t, "readiness returns 200 after convergence", 5*time.Second, func() bool {
		code, ready := e.readiness()
		return code == http.StatusOK && ready.Status == "ready" && len(ready.StalledSinks) == 0
	})
	st = e.statsSink("downstream-a")
	if _, ok := st["stalled"]; ok {
		t.Fatalf("the stalled field must disappear from /api/stats after convergence: %+v", st)
	}

	if got := e.a.appliedIDs(); !slices.Equal(got, []string{"acc-1"}) {
		t.Errorf("downstream-a applied %v, want [acc-1]", got)
	}
	if got := e.b.appliedIDs(); !slices.Equal(got, []string{"acc-1"}) {
		t.Errorf("downstream-b applied %v, want [acc-1]", got)
	}
}

// ---------------------------------------------------------------------------
// Scenario 2: two downstreams stall in the same batch; each is recorded and
// cleared independently — recovering one must not erase the other's stall.
// ---------------------------------------------------------------------------

func TestAcceptanceMultipleSinksStallIndependently(t *testing.T) {
	e := newAccEnv(t)

	e.a.setDown(true)
	e.b.setDown(true)
	results := e.runBatchAsync("multi-1")

	accWait(t, "both downstreams reported stalled", 5*time.Second, func() bool {
		code, ready := e.readiness()
		if code != http.StatusServiceUnavailable || len(ready.StalledSinks) != 2 {
			return false
		}
		names := map[string]bool{}
		for _, stall := range ready.StalledSinks {
			names[stall.Sink] = true
		}
		return names["downstream-a"] && names["downstream-b"]
	})

	// Recover only A. Its stall must clear while B's record stays.
	e.a.setDown(false)
	accWait(t, "only downstream-b remains stalled", 5*time.Second, func() bool {
		code, ready := e.readiness()
		return code == http.StatusServiceUnavailable &&
			len(ready.StalledSinks) == 1 &&
			ready.StalledSinks[0].Sink == "downstream-b"
	})

	if st := e.statsSink("downstream-a"); st != nil {
		if _, ok := st["stalled"]; ok {
			t.Fatalf("recovering A must clear only A's stall: %+v", st)
		}
	}
	stB := e.statsSink("downstream-b")
	if stB == nil {
		t.Fatal("/api/stats must still list downstream-b")
	}
	if _, ok := stB["stalled"]; !ok {
		t.Fatalf("B must remain stalled in /api/stats: %+v", stB)
	}

	accWait(t, "A took the held backlog", 2*time.Second, func() bool {
		return slices.Equal(e.a.appliedIDs(), []string{"multi-1"})
	})
	select {
	case <-results:
		t.Fatal("the shared batch must remain held while downstream-b is down")
	default:
	}

	// Now recover B: its own stall clears and the batch completes.
	e.b.setDown(false)
	if rs := accAwaitResults(t, results); !accAllSucceeded(rs) {
		t.Fatalf("the batch must succeed once B recovers: %+v", rs)
	}
	accWait(t, "readiness converges after both recover", 5*time.Second, func() bool {
		code, ready := e.readiness()
		return code == http.StatusOK && len(ready.StalledSinks) == 0
	})
	for _, name := range []string{"downstream-a", "downstream-b"} {
		st := e.statsSink(name)
		if st == nil {
			t.Fatalf("/api/stats missing sink %s", name)
		}
		if _, ok := st["stalled"]; ok {
			t.Fatalf("%s stall must be cleared independently: %+v", name, st)
		}
	}
	if got := e.b.appliedIDs(); !slices.Equal(got, []string{"multi-1"}) {
		t.Errorf("downstream-b applied %v, want [multi-1]", got)
	}
}

// ---------------------------------------------------------------------------
// Scenario 3: the same process enters stall again after a full recovery; a
// fresh record is created and converges again, with the gauge following.
// ---------------------------------------------------------------------------

func TestAcceptanceReStallAfterRecovery(t *testing.T) {
	e := newAccEnv(t)

	e.a.setDown(true)
	first := e.runBatchAsync("re-1")
	var since1 time.Time
	accWait(t, "first stall recorded", 5*time.Second, func() bool {
		code, ready := e.readiness()
		if code != http.StatusServiceUnavailable {
			return false
		}
		for _, stall := range ready.StalledSinks {
			if stall.Sink == "downstream-a" {
				since1 = stall.Since
				return true
			}
		}
		return false
	})
	e.a.setDown(false)
	if rs := accAwaitResults(t, first); !accAllSucceeded(rs) {
		t.Fatalf("first cycle batch failed: %+v", rs)
	}
	accWait(t, "first convergence", 5*time.Second, func() bool {
		code, ready := e.readiness()
		return code == http.StatusOK && len(ready.StalledSinks) == 0
	})

	// Second outage in the same process.
	e.a.setDown(true)
	second := e.runBatchAsync("re-2")
	var since2 time.Time
	accWait(t, "second stall re-recorded", 5*time.Second, func() bool {
		code, ready := e.readiness()
		if code != http.StatusServiceUnavailable {
			return false
		}
		for _, stall := range ready.StalledSinks {
			if stall.Sink == "downstream-a" {
				since2 = stall.Since
				return true
			}
		}
		return false
	})
	if !since2.After(since1) {
		t.Fatalf("re-stall must create a fresh lifecycle record: since1=%v since2=%v", since1, since2)
	}
	accWait(t, "stall gauge set to 1 during re-stall", 2*time.Second, func() bool {
		code, _, raw := e.get("/metrics")
		return code == http.StatusOK && bytes.Contains(raw, []byte(`cdc_sink_stalled{sink="downstream-a"} 1`))
	})

	e.a.setDown(false)
	if rs := accAwaitResults(t, second); !accAllSucceeded(rs) {
		t.Fatalf("second cycle batch failed: %+v", rs)
	}
	accWait(t, "second convergence", 5*time.Second, func() bool {
		code, ready := e.readiness()
		return code == http.StatusOK && len(ready.StalledSinks) == 0
	})
	accWait(t, "stall gauge reset to 0 after convergence", 2*time.Second, func() bool {
		_, _, raw := e.get("/metrics")
		return bytes.Contains(raw, []byte(`cdc_sink_stalled{sink="downstream-a"} 0`))
	})

	if got := e.a.appliedIDs(); !slices.Equal(got, []string{"re-1", "re-2"}) {
		t.Errorf("both cycles must deliver in order, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// Scenario 4: DLQ triage returns checkable outcomes — single retry success,
// discard success and missing target are distinct codes/bodies; batch retry
// reports counts and never claims overall success on partial failure; list
// total stays equal to the actual entries.
// ---------------------------------------------------------------------------

func TestAcceptanceDLQTriageContracts(t *testing.T) {
	e := newAccEnv(t)

	okSink := newAccSink("dlq-ok")
	badSink := newAccSink("dlq-bad")
	badSink.setDown(true)
	e.mgr.WrapSink(okSink)
	e.mgr.WrapSink(badSink)

	e.seedEntry("dlq-ok:1", "dlq-ok")
	e.seedEntry("dlq-bad:2", "dlq-bad")
	e.seedEntry("dlq-bad:3", "dlq-bad")

	// Batch retry with one healthy target and two still-broken targets.
	code, _, raw := e.post("/dlq/retry", `{"all":true}`)
	if code != http.StatusMultiStatus {
		t.Fatalf("partial batch retry must answer 207 Multi-Status, got %d: %s", code, raw)
	}
	var result domain.RetryResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("invalid retry result JSON: %v", err)
	}
	if result.Retried != 3 || result.Succeeded != 1 || result.Failed != 2 || result.Success {
		t.Fatalf("batch result must show 3 attempted / 1 ok / 2 failed and success=false, got %+v", result)
	}
	failedIDs := map[string]bool{}
	for _, failure := range result.Failures {
		failedIDs[failure.ID] = true
	}
	if !failedIDs["dlq-bad:2"] || !failedIDs["dlq-bad:3"] {
		t.Fatalf("failures must name the two stuck entries, got %+v", result.Failures)
	}
	if got := okSink.appliedIDs(); !slices.Equal(got, []string{"dlq-ok:1"}) {
		t.Fatalf("the healthy target must receive its entry once, got %v", got)
	}

	// The list and its total agree with what remains.
	total, entries := e.dlqList()
	if total != 2 || len(entries) != 2 {
		t.Fatalf("after partial retry total=%d entries=%d, want 2/2", total, len(entries))
	}
	remaining := map[string]bool{}
	for _, entry := range entries {
		remaining[entry.ID] = true
	}
	if !remaining["dlq-bad:2"] || !remaining["dlq-bad:3"] {
		t.Fatalf("the two failed entries must remain, got %v", remaining)
	}

	// Single retry against a target that still fails: 409 with a stable code,
	// and the entry is preserved (with an updated attempt count). The batch
	// sweep above already counted one failed attempt (seeded 3 -> 4); this
	// explicit retry is the next one (4 -> 5).
	code, body, raw := e.post("/dlq/retry", `{"id":"dlq-bad:2"}`)
	if code != http.StatusConflict {
		t.Fatalf("a failed single retry must be 409, got %d: %s", code, raw)
	}
	if body["code"] != "retry_failed" || body["id"] != "dlq-bad:2" {
		t.Fatalf("retry-failure body must carry code/id, got %v", body)
	}
	if entry, err := e.store.Get(e.ctx, "dlq-bad:2"); err != nil || entry.Attempts != 5 {
		t.Fatalf("the failed retry must keep and update the entry (want attempts=5): %+v err=%v", entry, err)
	}

	// Missing target: 404 + code not_found on both endpoints, distinct from
	// the success bodies below.
	for _, call := range []struct{ path, payload string }{
		{"/dlq/retry", `{"id":"missing:9"}`},
		{"/dlq/discard", `{"id":"missing:9"}`},
	} {
		code, body, raw := e.post(call.path, call.payload)
		if code != http.StatusNotFound {
			t.Fatalf("%s missing target must be 404, got %d: %s", call.path, code, raw)
		}
		if body["code"] != "not_found" || body["id"] != "missing:9" {
			t.Fatalf("%s missing-target body must be code=not_found with id, got %v", call.path, body)
		}
	}

	// Discard one remaining entry: 200 with a distinct checkable body; it
	// disappears from the list and a repeat discard is 404.
	code, body, raw = e.post("/dlq/discard", `{"id":"dlq-bad:2"}`)
	if code != http.StatusOK || body["status"] != "discarded" || body["id"] != "dlq-bad:2" {
		t.Fatalf("discard success must be 200 {status:discarded,id}, got %d %s", code, raw)
	}
	if total, entries := e.dlqList(); total != 1 || len(entries) != 1 || entries[0].ID != "dlq-bad:3" {
		t.Fatalf("after discard want only dlq-bad:3, got total=%d entries=%+v", total, entries)
	}
	code, _, _ = e.post("/dlq/discard", `{"id":"dlq-bad:2"}`)
	if code != http.StatusNotFound {
		t.Fatalf("discarding an already-gone entry must be 404, got %d", code)
	}

	// The last stuck target recovers: single retry succeeds with the distinct
	// retried body and the queue drains to zero with matching total.
	badSink.setDown(false)
	code, body, raw = e.post("/dlq/retry", `{"id":"dlq-bad:3"}`)
	if code != http.StatusOK || body["status"] != "retried" || body["id"] != "dlq-bad:3" {
		t.Fatalf("retry success must be 200 {status:retried,id}, got %d %s", code, raw)
	}
	if total, entries := e.dlqList(); total != 0 || len(entries) != 0 {
		t.Fatalf("after the final retry the queue must be empty, got total=%d entries=%d", total, len(entries))
	}
	if got := badSink.appliedIDs(); !slices.Equal(got, []string{"dlq-bad:3"}) {
		t.Fatalf("recovered target applied %v, want [dlq-bad:3]", got)
	}
}

// ---------------------------------------------------------------------------
// Scenario 5: during shutdown no new retry/discard request is accepted and no
// dead-letter entry changes state; reads keep working.
// ---------------------------------------------------------------------------

func TestAcceptanceShutdownRejectsDLQMutations(t *testing.T) {
	e := newAccEnv(t)
	e.seedEntry("shut:1", "dlq-ok")
	e.seedEntry("shut:2", "dlq-ok")

	// Mirror the FX OnStop ordering: the HTTP gate flips first, then the
	// manager gate closes and drains in-flight operations.
	e.srv.BeginShutdown()
	if err := e.mgr.BeginShutdown(context.Background()); err != nil {
		t.Fatalf("manager BeginShutdown: %v", err)
	}

	for _, call := range []struct {
		path    string
		payload string
	}{
		{"/dlq/retry", `{"id":"shut:1"}`},
		{"/dlq/discard", `{"id":"shut:1"}`},
		{"/dlq/retry", `{"all":true}`},
	} {
		code, body, raw := e.post(call.path, call.payload)
		if code != http.StatusServiceUnavailable {
			t.Errorf("%s %s: shutdown must reject with 503, got %d: %s", call.path, call.payload, code, raw)
		}
		if body["code"] != "shutting_down" {
			t.Errorf("%s: body code must be shutting_down, got %v", call.path, body)
		}
	}

	// Read endpoints remain available and the queue state is untouched.
	code, _, raw := e.get("/dlq")
	if code != http.StatusOK {
		t.Fatalf("DLQ list must remain readable during shutdown, got %d: %s", code, raw)
	}
	if total, _ := e.store.Len(e.ctx); total != 2 {
		t.Fatalf("no mutation may change the queue during shutdown, len=%d", total)
	}
	for _, id := range []string{"shut:1", "shut:2"} {
		entry, err := e.store.Get(e.ctx, id)
		if err != nil || entry.ID != id {
			t.Fatalf("entry %s must be unchanged: %+v err=%v", id, entry, err)
		}
	}
	if err := e.mgr.Retry(e.ctx, "shut:1"); !errors.Is(err, dlq.ErrShuttingDown) {
		t.Fatalf("manager-level retry must also be rejected, got %v", err)
	}
	if err := e.mgr.Discard(e.ctx, "shut:2"); !errors.Is(err, dlq.ErrShuttingDown) {
		t.Fatalf("manager-level discard must also be rejected, got %v", err)
	}
}
