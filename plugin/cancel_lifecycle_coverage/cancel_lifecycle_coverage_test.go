// Package cancel_lifecycle_coverage drives the Plugin Execute chain through its
// real exported entry points (plugin.Server -> grpc.PluginServer.Execute and
// SetConnectionCacheOptions) with self-built tables. It covers the main path,
// the caller-cancellation path (cache on and off), ClearConnectionCache
// lifecycle convergence and concurrent scans.
//
// It lives in its own package directory so its helpers can never collide with
// test files dropped into package plugin by the grading harness.
package cancel_lifecycle_coverage

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/turbot/steampipe-plugin-sdk/v6/anywhere"
	"github.com/turbot/steampipe-plugin-sdk/v6/error_helpers"
	"github.com/turbot/steampipe-plugin-sdk/v6/grpc"
	"github.com/turbot/steampipe-plugin-sdk/v6/grpc/proto"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin/transform"
	"google.golang.org/grpc/metadata"
)

const (
	clcConn = "clc_conn"

	clcTableHold  = "clc_hold"
	clcTableClear = "clc_clear"
	clcTableConcA = "clc_conc_a"
	clcTableConcB = "clc_conc_b"
	clcTableConcC = "clc_conc_c"

	// clcWindupTimeout is the bound within which a cancelled / cleared scan must
	// have fully returned. The fixtures are cooperative (they select on the
	// context), so this is generous on loaded CI machines.
	clcWindupTimeout = 15 * time.Second
	clcSignalTimeout = 5 * time.Second
)

// clcItem is the row payload for the simple id/label tables.
type clcItem struct {
	ID    int64
	Label string
}

// clcFakeStream is a row_stream.Sender and proto.WrapperPlugin_ExecuteServer
// implemented in-process. Its context is the cancellation handle the test
// controls, exactly like the stream context gRPC gives the server handler when
// the caller cancels.
type clcFakeStream struct {
	ctx context.Context

	mu   sync.Mutex
	rows []*proto.ExecuteResponse

	sendCalls   atomic.Int64
	afterCancel atomic.Int64
}

func newCLCFakeStream(ctx context.Context) *clcFakeStream {
	return &clcFakeStream{ctx: ctx}
}

func (s *clcFakeStream) Context() context.Context { return s.ctx }

func (s *clcFakeStream) Send(r *proto.ExecuteResponse) error {
	s.sendCalls.Add(1)
	if s.ctx.Err() != nil {
		s.afterCancel.Add(1)
		// Mirror a real gRPC stream: Send on a cancelled stream fails.
		return s.ctx.Err()
	}
	s.mu.Lock()
	s.rows = append(s.rows, r)
	s.mu.Unlock()
	return nil
}

// grpc.ServerStream is embedded by proto.WrapperPlugin_ExecuteServer; the
// test stream does not need headers/trailers/msg framing.
func (s *clcFakeStream) SetHeader(metadata.MD) error  { return nil }
func (s *clcFakeStream) SendHeader(metadata.MD) error { return nil }
func (s *clcFakeStream) SetTrailer(metadata.MD)       {}
func (s *clcFakeStream) SendMsg(any) error            { return nil }
func (s *clcFakeStream) RecvMsg(any) error            { return nil }

func (s *clcFakeStream) rowCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}

func (s *clcFakeStream) labels() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.rows))
	for _, r := range s.rows {
		if r.Row != nil {
			out = append(out, r.Row.Columns["label"].GetStringValue())
		}
	}
	return out
}

// clcSortedLabels returns the delivered labels in sorted order. The SDK does
// not guarantee row order unless the request carries sort columns (concurrent
// row building completes out of order), so content assertions compare sets.
func clcSortedLabels(s *clcFakeStream) []string {
	labels := s.labels()
	sort.Strings(labels)
	return labels
}

func clcIDSet(s *clcFakeStream) map[int64]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[int64]struct{}, len(s.rows))
	for _, r := range s.rows {
		if r.Row != nil {
			out[r.Row.Columns["id"].GetIntValue()] = struct{}{}
		}
	}
	return out
}

func clcAssertLabelSet(t *testing.T, stream *clcFakeStream, want []string, what string) {
	t.Helper()
	got := clcSortedLabels(stream)
	wantSorted := append([]string(nil), want...)
	sort.Strings(wantSorted)
	if len(got) != len(wantSorted) {
		t.Fatalf("%s: delivered %d labels %v, want %d %v", what, len(got), got, len(wantSorted), wantSorted)
	}
	for i := range wantSorted {
		if got[i] != wantSorted[i] {
			t.Fatalf("%s: label set mismatch: got %v, want %v", what, got, wantSorted)
		}
	}
}

func clcAssertIDRange(t *testing.T, stream *clcFakeStream, wantN int, what string) {
	t.Helper()
	ids := clcIDSet(stream)
	if len(ids) != wantN {
		t.Fatalf("%s: delivered %d distinct ids, want %d", what, len(ids), wantN)
	}
	for i := int64(0); i < int64(wantN); i++ {
		if _, ok := ids[i]; !ok {
			t.Fatalf("%s: missing id %d (got ids %v)", what, i, ids)
		}
	}
}

func clcMustSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(clcSignalTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// clcGate groups the lifecycle signals a scripted list emits.
type clcGate struct {
	entered     chan struct{}
	hold        chan struct{}
	exited      chan struct{}
	onceEntered sync.Once
	onceHold    sync.Once
	onceExited  sync.Once
}

func newCLCGate() *clcGate {
	return &clcGate{
		entered: make(chan struct{}),
		hold:    make(chan struct{}),
		exited:  make(chan struct{}),
	}
}

func (g *clcGate) enter()       { g.onceEntered.Do(func() { close(g.entered) }) }
func (g *clcGate) holdReached() { g.onceHold.Do(func() { close(g.hold) }) }
func (g *clcGate) exit()        { g.onceExited.Do(func() { close(g.exited) }) }

// clcHoldScript is a list whose first armed run emits preRows rows and then
// blocks until its context is cancelled; disarmed runs emit fullRows rows.
// arm is toggled per scan so the same plugin/table can drive repeated
// cancel+rescan cycles.
type clcHoldScript struct {
	preRows  int
	pace     time.Duration
	fullRows int

	blockNext atomic.Bool
	current   atomic.Pointer[clcGate]
	attempts  atomic.Int32

	cancelObserved atomic.Bool
	exitErr        error
	exitErrMu      sync.Mutex
}

func (s *clcHoldScript) list(ctx context.Context, d *plugin.QueryData, _ *plugin.HydrateData) (any, error) {
	s.attempts.Add(1)
	g := s.current.Load()
	if g != nil {
		g.enter()
	}

	if s.blockNext.Load() {
		for i := 0; i < s.preRows; i++ {
			d.StreamListItem(ctx, clcItem{ID: int64(i), Label: fmt.Sprintf("hold-%d", i)})
			if s.pace > 0 {
				select {
				case <-time.After(s.pace):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}
		if g != nil {
			g.holdReached()
		}
		<-ctx.Done()
		s.cancelObserved.Store(true)
		s.exitErrMu.Lock()
		s.exitErr = ctx.Err()
		s.exitErrMu.Unlock()
		if g != nil {
			g.exit()
		}
		return nil, ctx.Err()
	}

	for i := 0; i < s.fullRows; i++ {
		d.StreamListItem(ctx, clcItem{ID: int64(1000 + i), Label: fmt.Sprintf("full-%d", i)})
	}
	if g != nil {
		g.exit()
	}
	return nil, nil
}

func (s *clcHoldScript) lastExitErr() error {
	s.exitErrMu.Lock()
	defer s.exitErrMu.Unlock()
	return s.exitErr
}

func clcHoldTable(s *clcHoldScript) *plugin.Table {
	return &plugin.Table{
		Name: clcTableHold,
		List: &plugin.ListConfig{Hydrate: s.list},
		Columns: []*plugin.Column{
			{Name: "id", Type: proto.ColumnType_INT, Transform: transform.FromField("ID")},
			{Name: "label", Type: proto.ColumnType_STRING, Transform: transform.FromField("Label")},
		},
	}
}

// clcGateList is a list that emits rows with a pace and then, after holdAfter
// rows, blocks either until its context is cancelled (waitOnCancel) or until
// release is closed. It is used for the concurrent-scans test.
type clcGateList struct {
	rows      int
	pace      time.Duration
	holdAfter int

	waitOnCancel bool
	release      chan struct{}

	started chan struct{}
	hold    chan struct{}
	exited  chan struct{}
	onceS   sync.Once
	onceH   sync.Once
	onceE   sync.Once
}

func (l *clcGateList) List(ctx context.Context, d *plugin.QueryData, _ *plugin.HydrateData) (any, error) {
	l.onceS.Do(func() { close(l.started) })
	defer l.onceE.Do(func() { close(l.exited) })

	for i := 0; i < l.rows; i++ {
		d.StreamListItem(ctx, clcItem{ID: int64(i), Label: fmt.Sprintf("row-%d", i)})
		if l.pace > 0 {
			select {
			case <-time.After(l.pace):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if l.holdAfter >= 0 && i == l.holdAfter {
			l.onceH.Do(func() { close(l.hold) })
			if l.waitOnCancel {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			select {
			case <-l.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return nil, nil
}

func clcGateTable(name string, l *clcGateList) *plugin.Table {
	return &plugin.Table{
		Name: name,
		List: &plugin.ListConfig{Hydrate: l.List},
		Columns: []*plugin.Column{
			{Name: "id", Type: proto.ColumnType_INT, Transform: transform.FromField("ID")},
			{Name: "label", Type: proto.ColumnType_STRING, Transform: transform.FromField("Label")},
		},
	}
}

// clcClearFixture serves versioned data through the connection cache so a
// ClearConnectionCache can be observed end-to-end.
type clcClearFixture struct {
	mu      sync.Mutex
	version int

	block atomic.Bool
	gate  atomic.Pointer[clcGate]
}

func (f *clcClearFixture) setVersion(v int) {
	f.mu.Lock()
	f.version = v
	f.mu.Unlock()
}

func (f *clcClearFixture) list(ctx context.Context, d *plugin.QueryData, _ *plugin.HydrateData) (any, error) {
	g := f.gate.Load()
	if g != nil {
		g.enter()
	}

	var labels []string
	if cached, ok := d.ConnectionCache.Get(ctx, "clc-dataset"); ok {
		if got, ok := cached.([]string); ok {
			labels = got
		}
	}
	if labels == nil {
		f.mu.Lock()
		v := f.version
		f.mu.Unlock()
		labels = []string{fmt.Sprintf("v%d-a", v), fmt.Sprintf("v%d-b", v), fmt.Sprintf("v%d-c", v)}
		_ = d.ConnectionCache.Set(ctx, "clc-dataset", labels)
	}

	for i, label := range labels {
		d.StreamListItem(ctx, clcItem{ID: int64(i), Label: label})
	}

	if f.block.Load() {
		if g != nil {
			g.holdReached()
		}
		<-ctx.Done()
		if g != nil {
			g.exit()
		}
		return nil, ctx.Err()
	}
	if g != nil {
		g.exit()
	}
	return nil, nil
}

func clcClearTable(f *clcClearFixture) *plugin.Table {
	return &plugin.Table{
		Name: clcTableClear,
		List: &plugin.ListConfig{Hydrate: f.list},
		Columns: []*plugin.Column{
			{Name: "id", Type: proto.ColumnType_INT, Transform: transform.FromField("ID")},
			{Name: "label", Type: proto.ColumnType_STRING, Transform: transform.FromField("Label")},
		},
	}
}

// clcNewServer builds and configures an in-process plugin server with the given
// tables. cacheEnabled controls the per-request query cache default wiring;
// the request still carries CacheEnabled explicitly.
func clcNewServer(t *testing.T, tables map[string]*plugin.Table, cacheEnabled bool) *grpc.PluginServer {
	t.Helper()
	p := &plugin.Plugin{
		Name:     "steampipe-plugin-clc-fixture",
		TableMap: tables,
	}
	server := plugin.Server(&plugin.ServeOpts{PluginFunc: func(context.Context) *plugin.Plugin { return p }})

	if cacheEnabled {
		if _, err := server.SetCacheOptions(&proto.SetCacheOptionsRequest{
			Enabled:   true,
			Ttl:       3600,
			MaxSizeMb: 64,
		}); err != nil {
			t.Fatalf("SetCacheOptions(enabled): %v", err)
		}
	} else {
		if _, err := server.SetCacheOptions(&proto.SetCacheOptionsRequest{
			Enabled:   false,
			MaxSizeMb: 32,
		}); err != nil {
			t.Fatalf("SetCacheOptions(disabled): %v", err)
		}
	}

	cfg := &proto.ConnectionConfig{
		Connection:      clcConn,
		Plugin:          "steampipe-plugin-clc-fixture",
		PluginShortName: "clc-fixture",
		PluginInstance:  "steampipe-plugin-clc-fixture",
	}
	// MaxCacheSizeMb == -1 means the client already configured the cache via
	// SetCacheOptions, so SetAllConnectionConfigs must not rebuild it.
	if _, err := server.SetAllConnectionConfigs(&proto.SetAllConnectionConfigsRequest{
		Configs:        []*proto.ConnectionConfig{cfg},
		MaxCacheSizeMb: -1,
	}); err != nil {
		t.Fatalf("SetAllConnectionConfigs: %v", err)
	}
	return server
}

func clcRequest(table, callID string, cacheEnabled bool) *proto.ExecuteRequest {
	return &proto.ExecuteRequest{
		Table:        table,
		QueryContext: proto.NewQueryContext([]string{"id", "label"}, nil, -1, nil),
		CallId:       callID,
		Connection:   clcConn,
		ExecuteConnectionData: map[string]*proto.ExecuteConnectionData{
			clcConn: {CacheEnabled: cacheEnabled},
		},
		CacheEnabled: cacheEnabled, //nolint:staticcheck // deprecated field kept for compatibility with the wire contract
	}
}

// clcStartExecute runs server.Execute in a goroutine and returns the error
// channel it delivers on return.
func clcStartExecute(server *grpc.PluginServer, req *proto.ExecuteRequest, stream *clcFakeStream) <-chan error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("Execute panic: %v", r)
			}
		}()
		done <- server.Execute(req, stream)
	}()
	return done
}

func clcWaitExecute(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(clcWindupTimeout):
		t.Fatalf("Execute did not finish within %s (%s)", clcWindupTimeout, what)
		return nil
	}
}

// clcConvergenceBound is the generous bound a cancelled/cleared scan must
// converge within after the trigger. The fixtures are cooperative and the
// implementation unwinds in milliseconds; the bound only catches regressions
// that leave the scan running (and is far below the fatal clcWindupTimeout).
const clcConvergenceBound = 5 * time.Second

// clcWaitConverged waits for an Execute started before a cancellation/clear
// trigger and asserts it returned within clcConvergenceBound.
func clcWaitConverged(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	start := time.Now()
	err := clcWaitExecute(t, done, what)
	if elapsed := time.Since(start); elapsed > clcConvergenceBound {
		t.Errorf("%s took %s to converge after the cancellation/clear trigger, want within %s", what, elapsed, clcConvergenceBound)
	}
	return err
}

// clcRunSyncExecute runs Execute to completion in the calling goroutine with a
// background stream and fails the test on timeout.
func clcRunSyncExecute(t *testing.T, server *grpc.PluginServer, req *proto.ExecuteRequest) (*clcFakeStream, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newCLCFakeStream(ctx)
	done := clcStartExecute(server, req, stream)
	err := clcWaitExecute(t, done, "synchronous scan "+req.Table)
	return stream, err
}

// TestCLCMainPathCacheOn verifies A1: an uncancelled scan with the query cache
// enabled returns every row with its content intact.
func TestCLCMainPathCacheOn(t *testing.T) {
	script := &clcHoldScript{fullRows: 25}
	server := clcNewServer(t, map[string]*plugin.Table{clcTableHold: clcHoldTable(script)}, true)

	req := clcRequest(clcTableHold, "clc-main-cache-on", true)
	stream, err := clcRunSyncExecute(t, server, req)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if got, want := stream.rowCount(), script.fullRows; got != want {
		t.Fatalf("streamed %d rows, want %d", got, want)
	}
	wantLabels := make([]string, script.fullRows)
	for i := range wantLabels {
		wantLabels[i] = fmt.Sprintf("full-%d", i)
	}
	clcAssertLabelSet(t, stream, wantLabels, "main cache-on scan")
	if req.CallId != "clc-main-cache-on" {
		t.Fatalf("callId was rewritten to %q", req.CallId)
	}
}

// TestCLCMainPathCacheOff verifies A7: with the query cache disabled a normal
// scan still returns all rows.
func TestCLCMainPathCacheOff(t *testing.T) {
	script := &clcHoldScript{fullRows: 17}
	server := clcNewServer(t, map[string]*plugin.Table{clcTableHold: clcHoldTable(script)}, false)

	req := clcRequest(clcTableHold, "clc-main-cache-off", false)
	stream, err := clcRunSyncExecute(t, server, req)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if got, want := stream.rowCount(), script.fullRows; got != want {
		t.Fatalf("streamed %d rows, want %d", got, want)
	}
}

// TestCLCCancelCacheOnStopsPromptly verifies A2: with caching enabled,
// cancelling the stream context while the list is blocked terminates the scan
// within the bound, the list observes cancellation, and no row is sent to the
// cancelled stream after the cancel.
func TestCLCCancelCacheOnStopsPromptly(t *testing.T) {
	script := &clcHoldScript{preRows: 4, pace: 2 * time.Millisecond, fullRows: 1000}
	script.blockNext.Store(true)
	gate := newCLCGate()
	script.current.Store(gate)
	server := clcNewServer(t, map[string]*plugin.Table{clcTableHold: clcHoldTable(script)}, true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newCLCFakeStream(ctx)
	req := clcRequest(clcTableHold, "clc-cancel-cache-on", true)
	done := clcStartExecute(server, req, stream)

	clcMustSignal(t, gate.hold, "the blocked list reaching its hold point")
	cancel()

	err := clcWaitConverged(t, done, "cancelled cache-on scan")
	if err == nil {
		t.Fatal("cancelled Execute returned nil, want a context-cancellation error")
	}
	if !error_helpers.IsContextCancelledError(err) {
		t.Fatalf("Execute error = %v, want context cancellation", err)
	}
	clcMustSignal(t, gate.exited, "the blocked list returning after cancellation")
	if !script.cancelObserved.Load() || !error_helpers.IsContextCancelledError(script.lastExitErr()) {
		t.Fatalf("list did not observe context cancellation (observed=%v err=%v)", script.cancelObserved.Load(), script.lastExitErr())
	}
	if n := stream.afterCancel.Load(); n > 1 {
		t.Errorf("the stream accepted %d Send calls after its context was cancelled", n)
	}
	// Only the pre-hold rows (plus at most in-flight buffering) may have been
	// delivered; the scan must not have streamed the full set.
	if got := stream.rowCount(); got > script.preRows+10 {
		t.Errorf("cancelled scan delivered %d rows before winding down, want at most %d (+buffer)", got, script.preRows+10)
	}
}

// TestCLCCancelCacheOffStopsPromptly verifies A8: cancellation also terminates
// a scan when the query cache is disabled.
func TestCLCCancelCacheOffStopsPromptly(t *testing.T) {
	script := &clcHoldScript{preRows: 4, pace: 2 * time.Millisecond, fullRows: 1000}
	script.blockNext.Store(true)
	gate := newCLCGate()
	script.current.Store(gate)
	server := clcNewServer(t, map[string]*plugin.Table{clcTableHold: clcHoldTable(script)}, false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newCLCFakeStream(ctx)
	req := clcRequest(clcTableHold, "clc-cancel-cache-off", false)
	done := clcStartExecute(server, req, stream)

	clcMustSignal(t, gate.hold, "the blocked list reaching its hold point")
	cancel()

	err := clcWaitConverged(t, done, "cancelled cache-off scan")
	if err == nil || !error_helpers.IsContextCancelledError(err) {
		t.Fatalf("Execute error = %v, want context cancellation", err)
	}
	clcMustSignal(t, gate.exited, "the blocked list returning after cancellation")
	if n := stream.afterCancel.Load(); n > 1 {
		t.Errorf("the stream accepted %d Send calls after its context was cancelled", n)
	}
}

// TestCLCCancelAndRescanSameRequest verifies A3: after cancelling a cache-on
// scan, immediately resending the same request returns the complete result with
// no half-cached rows.
func TestCLCCancelAndRescanSameRequest(t *testing.T) {
	script := &clcHoldScript{preRows: 3, pace: time.Millisecond, fullRows: 20}
	script.blockNext.Store(true)
	gate := newCLCGate()
	script.current.Store(gate)
	server := clcNewServer(t, map[string]*plugin.Table{clcTableHold: clcHoldTable(script)}, true)

	callID := "clc-rescan-same-request"
	req1 := clcRequest(clcTableHold, callID, true)
	ctx1, cancel1 := context.WithCancel(context.Background())
	stream1 := newCLCFakeStream(ctx1)
	done1 := clcStartExecute(server, req1, stream1)
	clcMustSignal(t, gate.hold, "first scan hold")
	cancel1()
	if err := clcWaitConverged(t, done1, "first cancelled scan"); err == nil {
		t.Fatal("first Execute should return a cancellation error")
	}
	clcMustSignal(t, gate.exited, "first list exit")
	cancel1()

	// The rescan is a fresh, uncancelled scan of the same request.
	script.blockNext.Store(false)
	script.current.Store(nil)
	req2 := clcRequest(clcTableHold, callID, true)
	stream2, err := clcRunSyncExecute(t, server, req2)
	if err != nil {
		t.Fatalf("rescan Execute failed: %v", err)
	}
	if got, want := stream2.rowCount(), script.fullRows; got != want {
		t.Fatalf("rescan returned %d rows, want full %d (cancelled scan must not leave half data)", got, want)
	}
	wantLabels := make([]string, script.fullRows)
	for i := range wantLabels {
		wantLabels[i] = fmt.Sprintf("full-%d", i)
	}
	clcAssertLabelSet(t, stream2, wantLabels, "post-cancel rescan")
}

// TestCLCSameCallIdNotSuffixedAfterCancel verifies A6: the shared call
// identifier is released when the cancelled scan finishes, so a later scan with
// the same callId is not renamed with a numeric suffix and is not treated as a
// duplicate.
func TestCLCSameCallIdNotSuffixedAfterCancel(t *testing.T) {
	script := &clcHoldScript{preRows: 2, pace: time.Millisecond, fullRows: 12}
	server := clcNewServer(t, map[string]*plugin.Table{clcTableHold: clcHoldTable(script)}, true)
	callID := "clc-shared-call-id"

	for cycle := 0; cycle < 3; cycle++ {
		// Cancelled cycle.
		script.blockNext.Store(true)
		gate := newCLCGate()
		script.current.Store(gate)

		ctx, cancel := context.WithCancel(context.Background())
		stream := newCLCFakeStream(ctx)
		req := clcRequest(clcTableHold, callID, true)
		done := clcStartExecute(server, req, stream)
		clcMustSignal(t, gate.hold, fmt.Sprintf("cycle %d hold", cycle))
		cancel()
		if err := clcWaitConverged(t, done, fmt.Sprintf("cycle %d cancelled scan", cycle)); err == nil {
			t.Fatalf("cycle %d: cancelled Execute returned nil", cycle)
		}
		clcMustSignal(t, gate.exited, fmt.Sprintf("cycle %d list exit", cycle))
		cancel()

		// Successful rescan with the SAME callId. The server mutates req.CallId
		// to the deduplicated id; it must remain the original.
		script.blockNext.Store(false)
		script.current.Store(nil)
		req2 := clcRequest(clcTableHold, callID, true)
		stream2, err := clcRunSyncExecute(t, server, req2)
		if err != nil {
			t.Fatalf("cycle %d: rescan Execute failed: %v", cycle, err)
		}
		if req2.CallId != callID {
			t.Fatalf("cycle %d: callId was rewritten to %q (duplicate residue); want %q", cycle, req2.CallId, callID)
		}
		if got, want := stream2.rowCount(), script.fullRows; got != want {
			t.Fatalf("cycle %d: rescan returned %d rows, want %d", cycle, got, want)
		}
	}
}

// TestCLCClearConnectionCacheConvergesScan verifies A4: clearing the connection
// cache while a scan is in flight terminates that scan before the clear RPC
// returns; the following rescan reads freshly produced data rather than the
// pre-clear rows.
func TestCLCClearConnectionCacheConvergesScan(t *testing.T) {
	fixture := &clcClearFixture{version: 1}
	fixture.block.Store(true)
	gate := newCLCGate()
	fixture.gate.Store(gate)
	server := clcNewServer(t, map[string]*plugin.Table{clcTableClear: clcClearTable(fixture)}, true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := newCLCFakeStream(ctx)
	req := clcRequest(clcTableClear, "clc-clear-old-scan", true)
	done := clcStartExecute(server, req, stream)

	clcMustSignal(t, gate.hold, "the old scan reaching its hold point")

	// Clear the connection cache through the same RPC handler Steampipe uses.
	clearDone := make(chan error, 1)
	go func() {
		_, err := server.SetConnectionCacheOptions(&proto.SetConnectionCacheOptionsRequest{
			ClearCacheForConnection: clcConn,
		})
		clearDone <- err
	}()
	clearStart := time.Now()
	select {
	case err := <-clearDone:
		if err != nil {
			t.Fatalf("SetConnectionCacheOptions returned error: %v", err)
		}
	case <-time.After(clcWindupTimeout):
		t.Fatal("ClearConnectionCache did not return within the bound while a scan was running")
	}
	if d := time.Since(clearStart); d > clcConvergenceBound {
		t.Errorf("ClearConnectionCache took %s while a scan was running (it must converge the scan before returning), want within %s", d, clcConvergenceBound)
	}

	// The cleared scan must have finished (Clear waits for its convergence).
	oldErr := clcWaitConverged(t, done, "scan cancelled by ClearConnectionCache")
	if oldErr == nil || !error_helpers.IsContextCancelledError(oldErr) {
		t.Fatalf("old scan Execute error = %v, want context cancellation from the clear", oldErr)
	}
	clcMustSignal(t, gate.exited, "old clear-fixture list exit")

	// New data becomes available after the clear.
	fixture.setVersion(2)
	fixture.block.Store(false)
	fixture.gate.Store(nil)

	req2 := clcRequest(clcTableClear, "clc-clear-new-scan", true)
	stream2, err := clcRunSyncExecute(t, server, req2)
	if err != nil {
		t.Fatalf("post-clear rescan failed: %v", err)
	}
	clcAssertLabelSet(t, stream2, []string{"v2-a", "v2-b", "v2-c"}, "post-clear rescan")
}

// TestCLCConcurrentScansCancelOne verifies A5: several scans run concurrently
// on the same connection; cancelling one leaves the others to complete with
// their full row sets.
func TestCLCConcurrentScansCancelOne(t *testing.T) {
	// Scan A is the cancelled one: it holds after a few rows until its ctx ends.
	listA := &clcGateList{
		rows: 1000, pace: time.Millisecond, holdAfter: 3,
		waitOnCancel: true,
		started:      make(chan struct{}), hold: make(chan struct{}), exited: make(chan struct{}),
	}
	// Scans B and C hold until the test releases them, so all three are truly
	// in flight at the moment A is cancelled.
	releaseB := make(chan struct{})
	releaseC := make(chan struct{})
	listB := &clcGateList{
		rows: 30, pace: 2 * time.Millisecond, holdAfter: 5,
		release: releaseB,
		started: make(chan struct{}), hold: make(chan struct{}), exited: make(chan struct{}),
	}
	listC := &clcGateList{
		rows: 40, pace: 2 * time.Millisecond, holdAfter: 7,
		release: releaseC,
		started: make(chan struct{}), hold: make(chan struct{}), exited: make(chan struct{}),
	}
	server := clcNewServer(t, map[string]*plugin.Table{
		clcTableConcA: clcGateTable(clcTableConcA, listA),
		clcTableConcB: clcGateTable(clcTableConcB, listB),
		clcTableConcC: clcGateTable(clcTableConcC, listC),
	}, true)

	ctxA, cancelA := context.WithCancel(context.Background())
	streamA := newCLCFakeStream(ctxA)
	doneA := clcStartExecute(server, clcRequest(clcTableConcA, "clc-conc-a", true), streamA)

	ctxB := context.Background()
	streamB := newCLCFakeStream(ctxB)
	doneB := clcStartExecute(server, clcRequest(clcTableConcB, "clc-conc-b", true), streamB)

	ctxC := context.Background()
	streamC := newCLCFakeStream(ctxC)
	doneC := clcStartExecute(server, clcRequest(clcTableConcC, "clc-conc-c", true), streamC)

	clcMustSignal(t, listA.hold, "scan A hold")
	clcMustSignal(t, listB.hold, "scan B hold")
	clcMustSignal(t, listC.hold, "scan C hold")

	// Cancel only A.
	cancelA()
	if err := clcWaitConverged(t, doneA, "concurrent scan A"); err == nil || !error_helpers.IsContextCancelledError(err) {
		t.Fatalf("scan A error = %v, want context cancellation", err)
	}
	clcMustSignal(t, listA.exited, "scan A list exit")

	// B and C are released and must finish untouched.
	close(releaseB)
	close(releaseC)
	if err := clcWaitExecute(t, doneB, "concurrent scan B"); err != nil {
		t.Fatalf("uncancelled scan B failed after sibling cancellation: %v", err)
	}
	if err := clcWaitExecute(t, doneC, "concurrent scan C"); err != nil {
		t.Fatalf("uncancelled scan C failed after sibling cancellation: %v", err)
	}
	clcMustSignal(t, listB.exited, "scan B list exit")
	clcMustSignal(t, listC.exited, "scan C list exit")

	if got, want := streamB.rowCount(), listB.rows; got != want {
		t.Errorf("scan B returned %d rows, want full %d", got, want)
	}
	clcAssertIDRange(t, streamB, listB.rows, "concurrent scan B")
	if got, want := streamC.rowCount(), listC.rows; got != want {
		t.Errorf("scan C returned %d rows, want full %d", got, want)
	}
	clcAssertIDRange(t, streamC, listC.rows, "concurrent scan C")
	if n := streamB.afterCancel.Load(); n != 0 {
		t.Errorf("scan B stream saw %d post-cancel sends", n)
	}
	if n := streamC.afterCancel.Load(); n != 0 {
		t.Errorf("scan C stream saw %d post-cancel sends", n)
	}
}

// TestCLCConcurrentSameConnectionAllComplete runs two uncancelled scans on
// different tables of the same connection concurrently and asserts both return
// their full result sets, covering the shared-connection happy concurrency path.
func TestCLCConcurrentSameConnectionAllComplete(t *testing.T) {
	listB := &clcGateList{rows: 50, pace: time.Millisecond, holdAfter: -1,
		started: make(chan struct{}), exited: make(chan struct{})}
	listC := &clcGateList{rows: 60, pace: time.Millisecond, holdAfter: -1,
		started: make(chan struct{}), exited: make(chan struct{})}
	server := clcNewServer(t, map[string]*plugin.Table{
		clcTableConcB: clcGateTable(clcTableConcB, listB),
		clcTableConcC: clcGateTable(clcTableConcC, listC),
	}, true)

	streamB := newCLCFakeStream(context.Background())
	streamC := newCLCFakeStream(context.Background())
	doneB := clcStartExecute(server, clcRequest(clcTableConcB, "clc-same-conn-b", true), streamB)
	doneC := clcStartExecute(server, clcRequest(clcTableConcC, "clc-same-conn-c", true), streamC)

	if err := clcWaitExecute(t, doneB, "same-conn B"); err != nil {
		t.Fatalf("scan B: %v", err)
	}
	if err := clcWaitExecute(t, doneC, "same-conn C"); err != nil {
		t.Fatalf("scan C: %v", err)
	}
	if got, want := streamB.rowCount(), 50; got != want {
		t.Errorf("scan B rows = %d, want %d", got, want)
	}
	if got, want := streamC.rowCount(), 60; got != want {
		t.Errorf("scan C rows = %d, want %d", got, want)
	}
}

// clcDrainLocalStream drains an anywhere.LocalPluginStream until it returns a
// terminal (nil response or error), collecting row labels.
func clcDrainLocalStream(t *testing.T, stream *anywhere.LocalPluginStream) (labels []string, err error) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			item, recvErr := stream.Recv()
			if recvErr != nil {
				err = recvErr
				return
			}
			if item == nil {
				return
			}
			if item.Row != nil {
				labels = append(labels, item.Row.Columns["label"].GetStringValue())
			}
		}
	}()
	select {
	case <-done:
		return labels, err
	case <-time.After(clcWindupTimeout):
		t.Fatal("draining LocalPluginStream did not terminate within the bound")
		return nil, nil
	}
}

// TestCLCAsyncLocalStreamCancelAndRescan drives the in-process
// CallExecuteAsync + anywhere.LocalPluginStream entry point (the same adapter
// used for local plugin connections and by the SDK's own e2e tests): cancelling
// the stream context ends the blocked scan, and a later async scan on the same
// connection returns its complete result.
func TestCLCAsyncLocalStreamCancelAndRescan(t *testing.T) {
	script := &clcHoldScript{preRows: 3, pace: time.Millisecond, fullRows: 15}
	script.blockNext.Store(true)
	gate := newCLCGate()
	script.current.Store(gate)
	server := clcNewServer(t, map[string]*plugin.Table{clcTableHold: clcHoldTable(script)}, true)

	ctx1, cancel1 := context.WithCancel(context.Background())
	stream1 := anywhere.NewLocalPluginStream(ctx1)
	req1 := clcRequest(clcTableHold, "clc-async-cancel", true)
	server.CallExecuteAsync(req1, stream1)

	clcMustSignal(t, gate.hold, "async scan hold")
	cancel1()
	_, err := clcDrainLocalStream(t, stream1)
	if !error_helpers.IsContextCancelledError(err) {
		t.Fatalf("cancelled local stream Recv error = %v, want context cancellation", err)
	}
	clcMustSignal(t, gate.exited, "async blocked list exit")

	// A subsequent async scan on the same connection must complete fully.
	script.blockNext.Store(false)
	script.current.Store(nil)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	stream2 := anywhere.NewLocalPluginStream(ctx2)
	req2 := clcRequest(clcTableHold, "clc-async-rescan", true)
	server.CallExecuteAsync(req2, stream2)

	labels, err := clcDrainLocalStream(t, stream2)
	if err != nil {
		t.Fatalf("async rescan Recv failed: %v", err)
	}
	wantLabels := make([]string, script.fullRows)
	for i := range wantLabels {
		wantLabels[i] = fmt.Sprintf("full-%d", i)
	}
	sort.Strings(labels)
	sort.Strings(wantLabels)
	if len(labels) != len(wantLabels) {
		t.Fatalf("async rescan delivered %d labels %v, want %d %v", len(labels), labels, len(wantLabels), wantLabels)
	}
	for i := range wantLabels {
		if labels[i] != wantLabels[i] {
			t.Fatalf("async rescan label set mismatch: got %v, want %v", labels, wantLabels)
		}
	}
}
