package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	encryptionAPI "github.com/mycontroller-org/server/v2/pkg/encryption"
	types "github.com/mycontroller-org/server/v2/pkg/types"
	"github.com/mycontroller-org/server/v2/pkg/types/cmap"
	msgTY "github.com/mycontroller-org/server/v2/pkg/types/message"
	rsTY "github.com/mycontroller-org/server/v2/pkg/types/resource_service"
	sfTY "github.com/mycontroller-org/server/v2/pkg/types/service_filter"
	"github.com/mycontroller-org/server/v2/pkg/types/topic"
	loggerUtils "github.com/mycontroller-org/server/v2/pkg/utils/logger"
	busEmbedded "github.com/mycontroller-org/server/v2/plugin/bus/embedded"
	busTY "github.com/mycontroller-org/server/v2/plugin/bus/types"
	gwTY "github.com/mycontroller-org/server/v2/plugin/gateway/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// ---------------------------------------------------------------------------
// controllable fake gateway instance (no real hardware)
// ---------------------------------------------------------------------------

// fakeGateway implements gatewayInstance with scriptable Start/Stop behaviour
// and optional gates that block the operation until the test releases them.
type fakeGateway struct {
	id    string
	label string

	startCount atomic.Int64
	stopCount  atomic.Int64

	// error returned by Start/Stop; set before the operation runs.
	startErr atomic.Pointer[error]
	stopErr  atomic.Pointer[error]

	// When non-nil, Start blocks on this channel before returning.
	startRelease chan struct{}
	startEntered chan struct{}
	startOnce    sync.Once

	// When non-nil, Stop blocks on this channel before returning.
	stopRelease chan struct{}
	stopEntered chan struct{}
	stopOnce    sync.Once

	// shared ordered call log (label/action entries)
	callLog *callLog

	// sleeping queue data returned by the fake.
	queueMu sync.Mutex
	queue   map[string][]msgTY.Message

	// occupancy counters shared with the factory
	active    *atomic.Int64
	maxActive *atomic.Int64
}

func newFakeGateway(id, label string, log *callLog, active, maxActive *atomic.Int64) *fakeGateway {
	return &fakeGateway{
		id:           id,
		label:        label,
		startEntered: make(chan struct{}),
		stopEntered:  make(chan struct{}),
		callLog:      log,
		queue:        make(map[string][]msgTY.Message),
		active:       active,
		maxActive:    maxActive,
	}
}

func (f *fakeGateway) EnableStartGate() {
	f.startRelease = make(chan struct{})
}

func (f *fakeGateway) ReleaseStart() {
	if f.startRelease != nil {
		close(f.startRelease)
	}
}

func (f *fakeGateway) WaitStartEntered(timeout time.Duration) bool {
	select {
	case <-f.startEntered:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (f *fakeGateway) EnableStopGate() {
	f.stopRelease = make(chan struct{})
}

func (f *fakeGateway) ReleaseStop() {
	if f.stopRelease != nil {
		close(f.stopRelease)
	}
}

func (f *fakeGateway) WaitStopEntered(timeout time.Duration) bool {
	select {
	case <-f.stopEntered:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (f *fakeGateway) setStartError(err error) {
	f.startErr.Store(&err)
}

func (f *fakeGateway) setStopError(err error) {
	f.stopErr.Store(&err)
}

func (f *fakeGateway) Start() error {
	f.startCount.Add(1)
	f.callLog.append(f.id, f.label, "start")

	f.startOnce.Do(func() { close(f.startEntered) })
	if f.startRelease != nil {
		<-f.startRelease
	}

	if errPtr := f.startErr.Load(); errPtr != nil && *errPtr != nil {
		return *errPtr
	}

	// mark occupancy only after a successful start
	n := f.active.Add(1)
	for {
		max := f.maxActive.Load()
		if n <= max || f.maxActive.CompareAndSwap(max, n) {
			break
		}
	}
	return nil
}

func (f *fakeGateway) Stop() error {
	f.stopCount.Add(1)
	f.callLog.append(f.id, f.label, "stop")

	f.stopOnce.Do(func() { close(f.stopEntered) })
	if f.stopRelease != nil {
		<-f.stopRelease
	}

	if errPtr := f.stopErr.Load(); errPtr != nil && *errPtr != nil {
		// failed exit: the instance still occupies the gateway
		return *errPtr
	}

	f.active.Add(-1)
	return nil
}

func (f *fakeGateway) GetGatewaySleepingQueue() map[string][]msgTY.Message {
	f.queueMu.Lock()
	defer f.queueMu.Unlock()
	out := make(map[string][]msgTY.Message, len(f.queue))
	for node, msgs := range f.queue {
		cp := make([]msgTY.Message, len(msgs))
		copy(cp, msgs)
		out[node] = cp
	}
	return out
}

func (f *fakeGateway) GetNodeSleepingQueue(nodeID string) []msgTY.Message {
	f.queueMu.Lock()
	defer f.queueMu.Unlock()
	msgs := f.queue[nodeID]
	cp := make([]msgTY.Message, len(msgs))
	copy(cp, msgs)
	return cp
}

func (f *fakeGateway) ClearGatewaySleepingQueue() {
	f.queueMu.Lock()
	defer f.queueMu.Unlock()
	f.queue = make(map[string][]msgTY.Message)
}

func (f *fakeGateway) ClearNodeSleepingQueue(nodeID string) {
	f.queueMu.Lock()
	defer f.queueMu.Unlock()
	delete(f.queue, nodeID)
}

// ---------------------------------------------------------------------------
// ordered call log
// ---------------------------------------------------------------------------

type callLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *callLog) append(id, label, action string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprintf("%s/%s:%s", id, label, action))
}

func (l *callLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.entries...)
}

// indexOf returns the index of the first entry containing needle, or -1.
func (l *callLog) indexOf(needle string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, e := range l.entries {
		if strings.Contains(e, needle) {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// fake instance factory
// ---------------------------------------------------------------------------

type fakeFactory struct {
	log       *callLog
	active    atomic.Int64
	maxActive atomic.Int64

	mu           sync.Mutex
	byID         map[string][]*fakeGateway
	configureNew func(fg *fakeGateway)
}

func newFakeFactory(log *callLog) *fakeFactory {
	return &fakeFactory{
		log:  log,
		byID: make(map[string][]*fakeGateway),
	}
}

func (f *fakeFactory) create(_ context.Context, cfg *gwTY.Config) (gatewayInstance, error) {
	f.mu.Lock()
	seq := len(f.byID[cfg.ID])
	fg := newFakeGateway(cfg.ID, fmt.Sprintf("new-%d", seq), f.log, &f.active, &f.maxActive)
	f.byID[cfg.ID] = append(f.byID[cfg.ID], fg)
	configure := f.configureNew
	f.mu.Unlock()

	if configure != nil {
		configure(fg)
	}
	return fg, nil
}

// setConfigureNew installs the hook applied to every newly created fake.
func (f *fakeFactory) setConfigureNew(fn func(fg *fakeGateway)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.configureNew = fn
}

func (f *fakeFactory) lastFake(id string) *fakeGateway {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.byID[id]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

func (f *fakeFactory) createdCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.byID[id])
}

// fakesFor returns a snapshot of all fake instances created for the id, in
// creation order.
func (f *fakeFactory) fakesFor(id string) []*fakeGateway {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.byID[id]
	out := make([]*fakeGateway, len(list))
	copy(out, list)
	return out
}

// ---------------------------------------------------------------------------
// state recorder: captures everything published on the state channel
// ---------------------------------------------------------------------------

type recordedState struct {
	gatewayID string
	state     types.State
}

type stateRecorder struct {
	mu     sync.Mutex
	states []recordedState
}

func (r *stateRecorder) add(id string, state types.State) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, recordedState{gatewayID: id, state: state})
}

func (r *stateRecorder) snapshot() []recordedState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedState(nil), r.states...)
}

func (r *stateRecorder) statesFor(id string) []types.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]types.State, 0)
	for _, rs := range r.states {
		if rs.gatewayID == id {
			out = append(out, rs.state)
		}
	}
	return out
}

// waitForState polls until predicate holds or the timeout elapses.
func (r *stateRecorder) waitForState(t *testing.T, timeout time.Duration, predicate func([]recordedState) bool) []recordedState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		snap := r.snapshot()
		if predicate(snap) {
			return snap
		}
		time.Sleep(2 * time.Millisecond)
	}
	return r.snapshot()
}

// ---------------------------------------------------------------------------
// harness
// ---------------------------------------------------------------------------

type harness struct {
	t       *testing.T
	ctx     context.Context
	logger  *zap.Logger
	bus     busTY.Plugin
	enc     *encryptionAPI.Encryption
	gs      *GatewayService
	rec     *stateRecorder
	log     *callLog
	factory *fakeFactory
}

// newHarness builds a GatewayService wired to the in-memory embedded bus,
// a no-op logger and a fake instance factory. The fake factory is injected;
// tests that need the real provider adapter can reset gs.lc.newInstance.
func newHarness(t *testing.T) *harness {
	t.Helper()

	logger := zap.NewNop()
	ctx := loggerUtils.WithContext(context.Background(), logger)

	bus, err := busEmbedded.NewClient(ctx, cmap.CustomMap{})
	require.NoError(t, err)
	ctx = busTY.WithContext(ctx, bus)

	enc := encryptionAPI.New(logger, "", nil, "")
	ctx = encryptionAPI.WithContext(ctx, enc)

	svcIface, err := New(ctx, &sfTY.ServiceFilter{})
	require.NoError(t, err)
	gs := svcIface.(*GatewayService)

	log := &callLog{}
	factory := newFakeFactory(log)
	gs.lc.newInstance = factory.create

	rec := subscribeStateRecorder(t, bus)

	h := &harness{
		t:       t,
		ctx:     ctx,
		logger:  logger,
		bus:     bus,
		enc:     enc,
		gs:      gs,
		rec:     rec,
		log:     log,
		factory: factory,
	}

	t.Cleanup(func() {
		_ = gs.Close()
		_ = bus.Close()
	})

	return h
}

// subscribeStateRecorder subscribes a fresh recorder to the gateway state
// publication channel (TopicServiceResourceServer / CommandUpdateState).
func subscribeStateRecorder(t *testing.T, bus busTY.Plugin) *stateRecorder {
	t.Helper()
	rec := &stateRecorder{}
	_, err := bus.Subscribe(topic.TopicServiceResourceServer, func(data *busTY.BusData) {
		event := &rsTY.ServiceEvent{}
		if err := data.LoadData(event); err != nil {
			return
		}
		if event.Command != rsTY.CommandUpdateState {
			return
		}
		state := &types.State{}
		if err := event.LoadData(state); err != nil {
			return
		}
		rec.add(event.ID, *state)
	})
	require.NoError(t, err)
	return rec
}

// testConfig builds a locally constructible gateway configuration with the
// given id and enabled flag. No real provider/hardware is involved when the
// fake factory is used.
func testConfig(id string, enabled bool) *gwTY.Config {
	return &gwTY.Config{
		ID:      id,
		Enabled: enabled,
		Provider: cmap.CustomMap{
			types.KeyType: "fake-lifecycle",
			"name":        "fake gateway",
		},
	}
}

// waitForCondition polls cond until it returns true or the timeout elapses.
func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	require.True(t, cond(), msg)
}

// publishEvent publishes a service event on the gateway service topic.
func (h *harness) publishEvent(event *rsTY.ServiceEvent) {
	h.t.Helper()
	require.NoError(h.t, h.bus.Publish(topic.TopicServiceGateway, event))
}

func (h *harness) commandEvent(command, id string, cfg *gwTY.Config) *rsTY.ServiceEvent {
	event := &rsTY.ServiceEvent{
		Type:    rsTY.TypeGateway,
		Command: command,
		ID:      id,
	}
	if cfg != nil {
		event.SetData(cfg)
	}
	return event
}
