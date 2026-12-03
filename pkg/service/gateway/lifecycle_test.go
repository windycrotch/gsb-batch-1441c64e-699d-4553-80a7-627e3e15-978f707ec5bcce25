package service

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gwapi "github.com/mycontroller-org/server/v2/pkg/api/gateway"
	types "github.com/mycontroller-org/server/v2/pkg/types"
	msgTY "github.com/mycontroller-org/server/v2/pkg/types/message"
	rsTY "github.com/mycontroller-org/server/v2/pkg/types/resource_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stateWithMessage reports whether the recorded states for id contain a down
// state whose message includes want.
func stateWithMessage(h *harness, id, want string) bool {
	for _, st := range h.rec.statesFor(id) {
		if st.Status == types.StatusDown && strings.Contains(st.Message, want) {
			return true
		}
	}
	return false
}

// waitForDownReason waits for a down state carrying the expected reason.
func waitForDownReason(t *testing.T, h *harness, id, reason string) {
	t.Helper()
	h.rec.waitForState(t, 3*time.Second, func(all []recordedState) bool {
		for _, rs := range all {
			if rs.gatewayID == id && rs.state.Status == types.StatusDown &&
				strings.Contains(rs.state.Message, reason) && !rs.state.Since.IsZero() {
				return true
			}
		}
		return false
	})
	require.True(t, stateWithMessage(h, id, reason), "expected down state with reason %q for %s, got %+v", reason, id, h.rec.statesFor(id))
}

// waitForExactDownMessage waits for a down state whose message equals want
// exactly (avoids matching an earlier failure message that merely contains the
// same substring) and returns the matched state.
func waitForExactDownMessage(t *testing.T, h *harness, id, want string) types.State {
	t.Helper()
	h.rec.waitForState(t, 3*time.Second, func(all []recordedState) bool {
		for _, rs := range all {
			if rs.gatewayID == id && rs.state.Status == types.StatusDown && rs.state.Message == want {
				return true
			}
		}
		return false
	})
	var matched types.State
	found := false
	for _, st := range h.rec.statesFor(id) {
		if st.Status == types.StatusDown && st.Message == want {
			matched = st
			found = true
		}
	}
	require.True(t, found, "expected exact down message", "id=%s want=%q got=%+v", id, want, h.rec.statesFor(id))
	return matched
}

// waitForUpCount waits until the gateway has published at least minUp up
// states with the standard success message (used to distinguish a fresh
// post-reload UP from the initial one).
func waitForUpCount(t *testing.T, h *harness, id string, minUp int) {
	t.Helper()
	h.rec.waitForState(t, 3*time.Second, func(all []recordedState) bool {
		ups := 0
		for _, rs := range all {
			if rs.gatewayID == id && rs.state.Status == types.StatusUp &&
				rs.state.Message == "Started successfully" {
				ups++
			}
		}
		return ups >= minUp
	})
	ups := 0
	for _, st := range h.rec.statesFor(id) {
		if st.Status == types.StatusUp && st.Message == "Started successfully" {
			ups++
		}
	}
	require.GreaterOrEqual(t, ups, minUp, "expected at least %d up states for %s, got %+v", minUp, id, h.rec.statesFor(id))
}

// ---------------------------------------------------------------------------
// 1. start failure: not in running table + published down state with reason
// ---------------------------------------------------------------------------

func TestStartFailurePublishesDownAndKeepsOutOfTable(t *testing.T) {
	h := newHarness(t)
	id := "gw-start-failure"
	cfg := testConfig(id, true)

	h.factory.setConfigureNew(func(fg *fakeGateway) {
		fg.setStartError(errors.New("bind: address already in use"))
	})

	err := h.gs.StartGateway(h.ctx, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bind: address already in use")

	// the failed gateway must not enter the running table
	assert.Nil(t, h.gs.store.Get(id))

	// and an explicit down state with the failure reason + timestamp is published
	waitForDownReason(t, h, id, "bind: address already in use")

	// after fixing the cause, a subsequent start succeeds and publishes up
	h.factory.setConfigureNew(nil)
	require.NoError(t, h.gs.StartGateway(h.ctx, cfg))
	require.NotNil(t, h.gs.store.Get(id))

	h.rec.waitForState(t, 3*time.Second, func(all []recordedState) bool {
		for _, rs := range all {
			if rs.gatewayID == id && rs.state.Status == types.StatusUp &&
				rs.state.Message == "Started successfully" && !rs.state.Since.IsZero() {
				return true
			}
		}
		return false
	})
	states := h.rec.statesFor(id)
	last := states[len(states)-1]
	assert.Equal(t, types.StatusUp, last.Status)
	assert.Equal(t, "Started successfully", last.Message)
	assert.False(t, last.Since.IsZero())
}

// ---------------------------------------------------------------------------
// 2. stop failure: stays in the running table and a retry succeeds
// ---------------------------------------------------------------------------

func TestStopFailureRetainsEntryAndRetrySucceeds(t *testing.T) {
	h := newHarness(t)
	id := "gw-stop-retry"
	cfg := testConfig(id, true)

	require.NoError(t, h.gs.StartGateway(h.ctx, cfg))
	instance := h.factory.lastFake(id)
	require.NotNil(t, instance)
	require.NotNil(t, h.gs.store.Get(id))

	// first stop attempt fails: the entry must be retained for retry
	instance.setStopError(errors.New("connection close timeout"))
	err := h.gs.StopGateway(h.ctx, id)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection close timeout")
	assert.NotNil(t, h.gs.store.Get(id), "failed stop must not remove the gateway from the running table")
	assert.Equal(t, int64(1), instance.stopCount.Load())
	waitForDownReason(t, h, id, "connection close timeout")

	// retry with a healthy instance: stop succeeds and the entry is removed
	instance.setStopError(nil)
	require.NoError(t, h.gs.StopGateway(h.ctx, id))
	assert.Nil(t, h.gs.store.Get(id))
	assert.Equal(t, int64(2), instance.stopCount.Load())

	terminalState := waitForExactDownMessage(t, h, id, "Stopped by request")
	assert.Equal(t, types.StatusDown, terminalState.Status)
	assert.Equal(t, "Stopped by request", terminalState.Message)
	assert.False(t, terminalState.Since.IsZero())
}

// ---------------------------------------------------------------------------
// 3. reload: old instance fully exits first; failed old exit aborts the reload
//    so two instances can never occupy the same gateway
// ---------------------------------------------------------------------------

func TestReloadStopsOldBeforeStartingNewAndAbortsOnStopFailure(t *testing.T) {
	h := newHarness(t)
	id := "gw-reload-order"
	cfgV1 := testConfig(id, true)
	cfgV2 := testConfig(id, true)
	cfgV2.Description = "reloaded with new configuration"

	require.NoError(t, h.gs.StartGateway(h.ctx, cfgV1))
	old := h.factory.lastFake(id)
	require.NotNil(t, old)
	createdAfterFirstStart := h.factory.createdCount(id)
	require.Equal(t, 1, createdAfterFirstStart)

	// Make the old instance fail to exit. The reload must stop here and must
	// not create/start a replacement.
	old.setStopError(errors.New("old instance exit failed"))
	err := h.gs.ReloadGateway(h.ctx, cfgV2)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "previous instance failed to stop")

	// old instance remains the registered one; no new instance was created
	assert.Same(t, old, h.gs.store.Get(id))
	assert.Equal(t, int64(1), old.stopCount.Load())
	assert.Equal(t, createdAfterFirstStart, h.factory.createdCount(id), "reload must not start a replacement when the old instance fails to exit")
	waitForDownReason(t, h, id, "old instance exit failed")

	// Once the old instance can exit, reload completes: old stop -> new start.
	old.setStopError(nil)
	require.NoError(t, h.gs.ReloadGateway(h.ctx, cfgV2))

	assert.Equal(t, int64(2), old.stopCount.Load())
	newInstance := h.factory.lastFake(id)
	require.NotNil(t, newInstance)
	assert.NotSame(t, old, newInstance)
	assert.Equal(t, int64(1), newInstance.startCount.Load())
	assert.Same(t, newInstance, h.gs.store.Get(id))

	// wait for the replacement up state to be published on the state channel.
	// The initial start already produced one UP; the successful reload adds a
	// second one.
	waitForUpCount(t, h, id, 2)

	// global order: old stop (successful attempt) before new start
	oldStopOK := h.log.indexOf(id + "/" + old.label + ":stop")
	newStart := h.log.indexOf(id + "/" + newInstance.label + ":start")
	assert.GreaterOrEqual(t, oldStopOK, 0)
	assert.Greater(t, newStart, oldStopOK, "old instance must stop before the replacement starts")

	// state chain for the successful reload contains a reload down followed by up
	states := h.rec.statesFor(id)
	var sawReloadDown, sawUpAfterReload bool
	for _, st := range states {
		if st.Status == types.StatusDown && strings.Contains(st.Message, "Reload") {
			sawReloadDown = true
		}
		if sawReloadDown && st.Status == types.StatusUp {
			sawUpAfterReload = true
		}
	}
	assert.True(t, sawReloadDown, "expected a reload down state in the chain: %+v", states)
	assert.True(t, sawUpAfterReload, "expected an up state after the reload down: %+v", states)
}

// ---------------------------------------------------------------------------
// 4. concurrent reload + stop interleaving through the real event queue:
//    the stop that arrives while a reload is in flight is processed after the
//    reload completes and must stop the replacement (later stop wins).
// ---------------------------------------------------------------------------

func TestReloadAndStopInterleaving_LaterStopWins(t *testing.T) {
	h := newHarness(t)
	id := "gw-interleave"

	// Pre-register the old running instance directly; its stop is immediate.
	var oldActive, oldMax atomic.Int64
	old := newFakeGateway(id, "old", h.log, &oldActive, &oldMax)
	h.gs.store.Add(id, old)

	// The replacement created by the reload blocks inside Start until released.
	h.factory.setConfigureNew(func(fg *fakeGateway) {
		fg.EnableStartGate()
	})

	require.NoError(t, h.gs.Start())

	cfg := testConfig(id, true)

	// arrival #1: reload
	h.publishEvent(h.commandEvent(rsTY.CommandReload, id, cfg))

	// wait until the reload has stopped the old instance and created the
	// replacement (which then blocks inside Start).
	waitForCondition(t, 2*time.Second, func() bool {
		return old.stopCount.Load() == 1
	}, "old instance should be stopped by the reload")

	var newInst *fakeGateway
	waitForCondition(t, 2*time.Second, func() bool {
		newInst = h.factory.lastFake(id)
		return newInst != nil
	}, "replacement instance should have been created")
	require.True(t, newInst.WaitStartEntered(2*time.Second), "replacement start should be in progress")
	assert.Nil(t, h.gs.store.Get(id), "old removed, replacement not yet added while start is blocked")

	// arrival #2: stop while the reload is still in flight
	h.publishEvent(h.commandEvent(rsTY.CommandStop, id, nil))

	// release the replacement start; the queued stop must then stop it.
	newInst.ReleaseStart()

	waitForCondition(t, 3*time.Second, func() bool {
		return newInst.stopCount.Load() == 1
	}, "the later stop must stop the reloaded instance")
	waitForCondition(t, 3*time.Second, func() bool {
		return h.gs.store.Get(id) == nil
	}, "the gateway must end outside the running table after the later stop")

	// strict ordering across instances: old stop -> new start -> new stop
	oldStop := h.log.indexOf(id + "/old:stop")
	newStart := h.log.indexOf(id + "/" + newInst.label + ":start")
	newStop := h.log.indexOf(id + "/" + newInst.label + ":stop")
	assert.GreaterOrEqual(t, oldStop, 0)
	assert.Greater(t, newStart, oldStop)
	assert.Greater(t, newStop, newStart)

	// the final published state is an explicit down with the stop reason/time.
	// The bus delivers state callbacks asynchronously and in arbitrary
	// goroutine order, so assert on the matched state rather than slice last.
	terminalState := waitForExactDownMessage(t, h, id, "Stopped by request")
	assert.Equal(t, types.StatusDown, terminalState.Status)
	assert.Equal(t, "Stopped by request", terminalState.Message)
	assert.False(t, terminalState.Since.IsZero())

	// never more than one replacement instance active at a time
	assert.Equal(t, int64(0), h.factory.active.Load())
	assert.LessOrEqual(t, h.factory.maxActive.Load(), int64(1))
}

// ---------------------------------------------------------------------------
// 5. concurrent hammering of reload/stop/start: ordering invariants hold under
//    real concurrency and the race detector.
// ---------------------------------------------------------------------------

func TestConcurrentLifecycleCommands_Invariants(t *testing.T) {
	h := newHarness(t)
	id := "gw-concurrent-hammer"

	require.NoError(t, h.gs.StartGateway(h.ctx, testConfig(id, true)))

	var wg sync.WaitGroup
	const goroutines = 32
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Each caller owns its config, mirroring the real event path where
			// every bus event decodes a fresh gateway configuration (and
			// DecryptSecrets mutates it).
			cfg := testConfig(id, true)
			switch i % 4 {
			case 0:
				_ = h.gs.ReloadGateway(h.ctx, cfg)
			case 1:
				_ = h.gs.StopGateway(h.ctx, id)
			case 2:
				_ = h.gs.StartGateway(h.ctx, cfg)
			case 3:
				_ = h.gs.ReloadGateway(h.ctx, cfg)
			}
		}(i)
	}
	wg.Wait()

	// Dedicated state collector subscribed after the mixed burst settled, so it
	// only observes the controlled terminal cycle below.
	terminalRec := subscribeStateRecorder(t, h.bus)

	// Ensure a current instance exists (a Start is a no-op when one is
	// running), then stop it deterministically: the terminal stop always
	// publishes an explicit down state with the stop reason.
	require.NoError(t, h.gs.StartGateway(h.ctx, testConfig(id, true)))
	require.NoError(t, h.gs.StopGateway(h.ctx, id))

	assert.Nil(t, h.gs.store.Get(id))
	assert.Equal(t, int64(0), h.factory.active.Load(), "every started instance must have been stopped")
	assert.LessOrEqual(t, h.factory.maxActive.Load(), int64(1), "two instances must never be active for the same gateway")

	// every created instance was started and eventually stopped exactly once
	for _, fg := range h.factory.fakesFor(id) {
		assert.Equal(t, int64(1), fg.startCount.Load(), "instance %s should start once", fg.label)
		assert.Equal(t, int64(1), fg.stopCount.Load(), "instance %s should stop once", fg.label)
	}

	// the terminal down state must reach the state publication channel
	terminalRec.waitForState(t, 3*time.Second, func(all []recordedState) bool {
		for _, rs := range all {
			if rs.gatewayID == id && rs.state.Status == types.StatusDown &&
				rs.state.Message == "Stopped by request" && !rs.state.Since.IsZero() {
				return true
			}
		}
		return false
	})
}

// ---------------------------------------------------------------------------
// 6. service shutdown: all registered gateways are stopped one by one; a
//    failure for one gateway does not interrupt the others; the failing one
//    remains registered for retry.
// ---------------------------------------------------------------------------

func TestCloseStopsAllGatewaysAndContinuesOnFailure(t *testing.T) {
	h := newHarness(t)

	ids := []string{"gw-close-ok-1", "gw-close-failing", "gw-close-ok-2"}
	h.factory.setConfigureNew(func(fg *fakeGateway) {
		if fg.id == "gw-close-failing" {
			fg.setStopError(errors.New("shutdown stop boom"))
		}
	})

	fakes := make(map[string]*fakeGateway, len(ids))
	for _, id := range ids {
		require.NoError(t, h.gs.StartGateway(h.ctx, testConfig(id, true)))
		fakes[id] = h.factory.lastFake(id)
	}
	assert.Len(t, h.gs.store.ListIDs(), len(ids))

	closeErr := h.gs.Close()
	require.Error(t, closeErr)
	assert.Contains(t, closeErr.Error(), "gw-close-failing")

	// successful gateways were stopped and removed
	assert.Nil(t, h.gs.store.Get("gw-close-ok-1"))
	assert.Nil(t, h.gs.store.Get("gw-close-ok-2"))
	assert.Equal(t, int64(1), fakes["gw-close-ok-1"].stopCount.Load())
	assert.Equal(t, int64(1), fakes["gw-close-ok-2"].stopCount.Load())

	// the failing gateway was attempted, remains registered and published its
	// failure reason
	assert.NotNil(t, h.gs.store.Get("gw-close-failing"), "failed stop during close keeps the gateway registered")
	assert.Equal(t, int64(1), fakes["gw-close-failing"].stopCount.Load())
	waitForDownReason(t, h, "gw-close-failing", "shutdown stop boom")
	for _, id := range []string{"gw-close-ok-1", "gw-close-ok-2"} {
		h.rec.waitForState(t, 2*time.Second, func(all []recordedState) bool {
			for _, rs := range all {
				if rs.gatewayID == id && rs.state.Status == types.StatusDown {
					return true
				}
			}
			return false
		})
		assert.NotEmpty(t, h.rec.statesFor(id), "gateway %s should publish a down state during close", id)
	}

	// Close is idempotent and reports the same aggregated result
	assert.Equal(t, closeErr.Error(), h.gs.Close().Error())
}

// ---------------------------------------------------------------------------
// 7. sleeping queue queries (console API over the bus query channel) must not
//    return data for a gateway after it has been stopped.
// ---------------------------------------------------------------------------

func TestSleepingQueueQueryReturnsEmptyAfterStop(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.gs.Start())

	id := "gw-sleeping-queue"
	cfg := testConfig(id, true)
	h.factory.setConfigureNew(func(fg *fakeGateway) {
		fg.queue["node-1"] = []msgTY.Message{{GatewayID: id, NodeID: "node-1", Type: msgTY.TypeSet}}
	})
	require.NoError(t, h.gs.StartGateway(h.ctx, cfg))

	// the console-facing API uses the same state/bus channels and does not need
	// storage for sleeping queue queries.
	consoleAPI := gwapi.New(h.ctx, h.logger, nil, h.enc, h.bus)

	gwQueue, err := consoleAPI.GetGatewaySleepingQueue(id)
	require.NoError(t, err)
	assert.Contains(t, gwQueue, "node-1")

	nodeQueue, err := consoleAPI.GetNodeSleepingQueue(id, "node-1")
	require.NoError(t, err)
	assert.Len(t, nodeQueue, 1)

	// stop the gateway: it leaves the running table
	require.NoError(t, h.gs.StopGateway(h.ctx, id))
	require.Nil(t, h.gs.store.Get(id))

	// subsequent console queries must return empty data, not the stale queue
	gwQueueAfter, err := consoleAPI.GetGatewaySleepingQueue(id)
	require.NoError(t, err)
	assert.Empty(t, gwQueueAfter)

	nodeQueueAfter, err := consoleAPI.GetNodeSleepingQueue(id, "node-1")
	require.NoError(t, err)
	assert.Empty(t, nodeQueueAfter)
}

// ---------------------------------------------------------------------------
// 8. the UnloadAll event runs the same all-gateways sweep through the queue.
// ---------------------------------------------------------------------------

func TestUnloadAllEventStopsRegisteredGateways(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.gs.Start())

	for _, id := range []string{"gw-unload-1", "gw-unload-2"} {
		require.NoError(t, h.gs.StartGateway(h.ctx, testConfig(id, true)))
	}

	h.publishEvent(h.commandEvent(rsTY.CommandUnloadAll, "", nil))

	waitForCondition(t, 3*time.Second, func() bool {
		return len(h.gs.store.ListIDs()) == 0
	}, "unloadAll should remove all gateways from the running table")

	for _, id := range []string{"gw-unload-1", "gw-unload-2"} {
		waitForExactDownMessage(t, h, id, "Stopped by request")
	}
}

// ---------------------------------------------------------------------------
// 9. Store tombstone: a successfully stopped id is remembered so query
//    responses can return empty; a later (re)start clears the marker.
// ---------------------------------------------------------------------------

func TestStoreStopTombstone(t *testing.T) {
	store := &Store{services: make(map[string]gatewayInstance)}
	fg := newFakeGateway("gw-tomb", "new-0", &callLog{}, new(atomic.Int64), new(atomic.Int64))

	store.Add("gw-tomb", fg)
	assert.False(t, store.IsStoppedByThisService("gw-tomb"))
	assert.Same(t, fg, store.Get("gw-tomb"))

	store.Remove("gw-tomb")
	assert.Nil(t, store.Get("gw-tomb"))
	assert.True(t, store.IsStoppedByThisService("gw-tomb"))

	// a restart clears the stopped marker
	store.Add("gw-tomb", fg)
	assert.False(t, store.IsStoppedByThisService("gw-tomb"))
}

// ---------------------------------------------------------------------------
// 10. A stop for an id this service does not manage is a silent no-op: no
//     spurious state is published (important in filter-sharded deployments
//     where every shard receives the command).
// ---------------------------------------------------------------------------

func TestStopUnknownGatewayPublishesNoState(t *testing.T) {
	h := newHarness(t)
	id := "gw-never-managed"

	require.NoError(t, h.gs.StopGateway(h.ctx, id))
	assert.Nil(t, h.gs.store.Get(id))
	assert.False(t, h.gs.store.IsStoppedByThisService(id))
	assert.Empty(t, h.rec.statesFor(id))
}

// ---------------------------------------------------------------------------
// 11. Reload of a disabled configuration converges to an explicit down state
//     and never starts an instance.
// ---------------------------------------------------------------------------

func TestReloadDisabledConfigConvergesDownWithoutStart(t *testing.T) {
	h := newHarness(t)
	id := "gw-reload-disabled"
	require.NoError(t, h.gs.StartGateway(h.ctx, testConfig(id, true)))
	require.NotNil(t, h.gs.store.Get(id))

	disabledCfg := testConfig(id, false)
	require.NoError(t, h.gs.ReloadGateway(h.ctx, disabledCfg))

	assert.Nil(t, h.gs.store.Get(id))
	waitForExactDownMessage(t, h, id, "Gateway is disabled")
	// the reload stopped the original instance and created no replacement
	assert.Equal(t, 1, h.factory.createdCount(id))
}
