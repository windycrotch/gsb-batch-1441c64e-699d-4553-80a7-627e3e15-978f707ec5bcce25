package messageman_test

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gomavlib/v4"
	"github.com/bluenviron/gomavlib/v4/pkg/dialects/common"
	"github.com/bluenviron/gomavlib/v4/pkg/frame"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mavp2p/pkg/messageman"
)

// manualClock is a controllable time source used to advance liveness clocks
// deterministically without sleeping through the real idle period.
type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func newManualClock() *manualClock {
	return &manualClock{t: time.Unix(1_700_000_000, 0)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// lcClient is a gomavlib client node with a sync.Once-guarded Close so tests
// may close a peer early (to exercise disconnect handling) and still let
// t.Cleanup close it again safely.
type lcClient struct {
	*gomavlib.Node
	closeOnce sync.Once
}

func (c *lcClient) Close() {
	c.closeOnce.Do(c.Node.Close)
}

// lifecycleHarness wires a real gomavlib TCP server node to a Manager and runs
// an event pump that mirrors main.run: inbound frames and channel-close events
// are handed to the Manager exactly like the production program does. All
// endpoints are loopback TCP sockets; no external network or hardware is used.
type lifecycleHarness struct {
	t      *testing.T
	addr   string
	node   *gomavlib.Node
	m      *messageman.Manager
	clock  *manualClock
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	pumpWg sync.WaitGroup

	chMu       sync.Mutex
	channels   []*gomavlib.Channel
	closedOnce sync.Once
}

type harnessConfig struct {
	idle      time.Duration
	cleanup   time.Duration
	fakeClock bool
}

func freeTCPPort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

func newLifecycleHarness(t *testing.T, cfg harnessConfig) *lifecycleHarness {
	t.Helper()

	port := freeTCPPort(t)
	h := &lifecycleHarness{
		t:    t,
		addr: fmt.Sprintf("127.0.0.1:%d", port),
	}

	h.node = &gomavlib.Node{
		Endpoints: []gomavlib.Endpoint{
			&gomavlib.EndpointTCPServer{Address: h.addr},
		},
		OutVersion:       gomavlib.V2,
		OutSystemID:      22,
		OutComponentID:   13,
		Dialect:          common.Dialect,
		HeartbeatDisable: true,
	}
	require.NoError(t, h.node.Initialize())

	ctx, cancel := context.WithCancel(context.Background())
	h.ctx = ctx
	h.cancel = cancel

	m := &messageman.Manager{
		Ctx:                 ctx,
		Wg:                  &h.wg,
		StreamReqDisable:    true,
		Node:                h.node,
		NodeIdleTimeout:     cfg.idle,
		NodeCleanupInterval: cfg.cleanup,
	}
	if cfg.fakeClock {
		h.clock = newManualClock()
		m.Now = h.clock.Now
	}
	h.m = m
	require.NoError(t, h.m.Initialize())

	h.pumpWg.Add(1)
	go h.pump()

	t.Cleanup(h.close)
	return h
}

func (h *lifecycleHarness) pump() {
	defer h.pumpWg.Done()

	for {
		select {
		case evt := <-h.node.Events():
			switch e := evt.(type) {
			case *gomavlib.EventChannelOpen:
				h.chMu.Lock()
				h.channels = append(h.channels, e.Channel)
				h.chMu.Unlock()

			case *gomavlib.EventChannelClose:
				h.m.ProcessChannelClose(e)

			case *gomavlib.EventFrame:
				h.m.ProcessFrame(e)
			}

		case <-h.ctx.Done():
			return
		}
	}
}

func (h *lifecycleHarness) close() {
	h.closedOnce.Do(func() {
		h.cancel()
		h.pumpWg.Wait()
		h.wg.Wait()
		h.node.Close()
	})
}

func (h *lifecycleHarness) dial(systemID, componentID byte) *lcClient {
	h.t.Helper()

	c := &lcClient{
		Node: &gomavlib.Node{
			Endpoints: []gomavlib.Endpoint{
				&gomavlib.EndpointTCPClient{Address: h.addr},
			},
			OutVersion:       gomavlib.V2,
			OutSystemID:      systemID,
			OutComponentID:   componentID,
			Dialect:          common.Dialect,
			HeartbeatDisable: true,
		},
	}
	require.NoError(h.t, c.Initialize())
	h.t.Cleanup(c.Close)

	// Initialize returns before the client endpoint has finished dialing and
	// registered its channel with the client node. Wait for the client's own
	// ChannelOpen event so the first WriteMessageAll cannot be dropped against
	// an empty channel set.
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case evt := <-c.Events():
			if _, ok := evt.(*gomavlib.EventChannelOpen); ok {
				return c
			}
		case <-time.After(time.Until(deadline)):
			h.t.Fatalf("timed out waiting for client %d/%d channel open", systemID, componentID)
		}
	}
}

func (h *lifecycleHarness) channel(i int) *gomavlib.Channel {
	h.t.Helper()
	h.chMu.Lock()
	defer h.chMu.Unlock()
	require.Greater(h.t, len(h.channels), i)
	return h.channels[i]
}

func (h *lifecycleHarness) waitChannelCount(want int) {
	h.t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.chMu.Lock()
		got := len(h.channels)
		h.chMu.Unlock()
		if got >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %d channels", want)
}

func (h *lifecycleHarness) waitOnline(systemID, componentID byte) {
	h.t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.m.NodeOnline(systemID, componentID) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for node %d/%d to be online", systemID, componentID)
}

func (h *lifecycleHarness) waitNodeGone(systemID, componentID byte) {
	h.t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !h.m.HasNode(systemID, componentID) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for node %d/%d to be removed", systemID, componentID)
}

func lcHeartbeat() *common.MessageHeartbeat {
	return &common.MessageHeartbeat{
		Type:           common.MAV_TYPE_GCS,
		SystemStatus:   common.MAV_STATE_ACTIVE,
		MavlinkVersion: 3,
	}
}

func sendHeartbeat(t *testing.T, c *lcClient) {
	t.Helper()
	require.NoError(t, c.WriteMessageAll(lcHeartbeat()))
}

func lcCommand(targetSystem, targetComponent byte, marker byte) *common.MessageCommandLong {
	return &common.MessageCommandLong{
		TargetSystem:    targetSystem,
		TargetComponent: targetComponent,
		Command:         common.MAV_CMD_DO_FOLLOW,
		Confirmation:    marker,
	}
}

func sendCommand(t *testing.T, c *lcClient, targetSystem, targetComponent byte, marker byte) {
	t.Helper()
	require.NoError(t, c.WriteMessageAll(lcCommand(targetSystem, targetComponent, marker)))
}

// waitCommand waits for a CommandLong carrying the given marker.
func waitCommand(t *testing.T, c *lcClient, marker byte, timeout time.Duration) *common.MessageCommandLong {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for CommandLong marker=%d on client sys=%d", marker, c.OutSystemID)
		}

		select {
		case evt := <-c.Events():
			if ef, ok := evt.(*gomavlib.EventFrame); ok {
				if cmd, isCmd := ef.Frame.GetMessage().(*common.MessageCommandLong); isCmd && cmd.Confirmation == marker {
					return cmd
				}
			}

		case <-time.After(remaining):
			t.Fatalf("timed out waiting for CommandLong marker=%d on client sys=%d", marker, c.OutSystemID)
		}
	}
}

// assertNoCommandMarker drains c's events for window and fails if a CommandLong
// with the given marker is delivered.
func assertNoCommandMarker(t *testing.T, c *lcClient, marker byte, window time.Duration) {
	t.Helper()

	deadline := time.Now().Add(window)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}

		select {
		case evt := <-c.Events():
			if ef, ok := evt.(*gomavlib.EventFrame); ok {
				if cmd, isCmd := ef.Frame.GetMessage().(*common.MessageCommandLong); isCmd && cmd.Confirmation == marker {
					t.Fatalf("unexpected CommandLong marker=%d delivered to client sys=%d", marker, c.OutSystemID)
				}
			}

		case <-time.After(remaining):
			return
		}
	}
}

// countCommandMarker counts CommandLong frames with the given marker received
// on c during window.
func countCommandMarker(t *testing.T, c *lcClient, marker byte, window time.Duration) int {
	t.Helper()

	count := 0
	deadline := time.Now().Add(window)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return count
		}

		select {
		case evt := <-c.Events():
			if ef, ok := evt.(*gomavlib.EventFrame); ok {
				if cmd, isCmd := ef.Frame.GetMessage().(*common.MessageCommandLong); isCmd && cmd.Confirmation == marker {
					count++
				}
			}

		case <-time.After(remaining):
			return count
		}
	}
}

// lcAnnounceFrame builds a heartbeat frame whose header carries the announced
// system/component IDs. The frame is fixed through the harness node so its
// checksum is valid, mirroring a frame decoded from a real endpoint.
func lcAnnounceFrame(t *testing.T, node *gomavlib.Node, systemID, componentID byte) *frame.V2Frame {
	t.Helper()

	fr := &frame.V2Frame{
		SequenceNumber: 1,
		SystemID:       systemID,
		ComponentID:    componentID,
		Message:        lcHeartbeat(),
	}
	require.NoError(t, node.FixFrame(fr))
	return fr
}

// TestLifecycleClock_DirectedExpiryReappear drives the full A1 -> A2 -> A3
// lifecycle over real loopback TCP endpoints with a controllable clock:
// directed delivery while fresh, broadcast after the idle period, and
// restored directed delivery after the node reappears.
func TestLifecycleClock_DirectedExpiryReappear(t *testing.T) {
	h := newLifecycleHarness(t, harnessConfig{
		idle:      2 * time.Second,
		cleanup:   time.Hour, // sweep is invoked explicitly in this test
		fakeClock: true,
	})

	target := h.dial(99, 34)
	witness := h.dial(77, 88)
	sender := h.dial(4, 5)
	h.waitChannelCount(3)

	// A1: a real heartbeat over TCP registers the target; a directed command
	// reaches only the target connection.
	sendHeartbeat(t, target)
	h.waitOnline(99, 34)

	sendCommand(t, sender, 99, 34, 1)
	waitCommand(t, target, 1, 2*time.Second)
	assertNoCommandMarker(t, witness, 1, 300*time.Millisecond)

	// A2: advance the clock past the idle period and run the sweep. The target
	// is offline, so the next directed command falls back to broadcast and the
	// online witness receives a copy. The still-open target connection also
	// receives the broadcast copy at transport level.
	h.clock.Advance(3 * time.Second)
	h.m.CleanupExpired()
	require.False(t, h.m.NodeOnline(99, 34))

	sendCommand(t, sender, 99, 34, 2)
	waitCommand(t, witness, 2, 2*time.Second)
	waitCommand(t, target, 2, 2*time.Second)

	// A3: the silent target reappears with a fresh heartbeat at the advanced
	// clock. A sweep must keep the freshly refreshed registration.
	sendHeartbeat(t, target)
	h.waitOnline(99, 34)
	h.m.CleanupExpired()
	require.True(t, h.m.NodeOnline(99, 34))
	require.Equal(t, 1, h.m.CountNodes(99, 34))

	// Directed routing is restored: marker 3 reaches only the target.
	sendCommand(t, sender, 99, 34, 3)
	waitCommand(t, target, 3, 2*time.Second)
	assertNoCommandMarker(t, witness, 3, 300*time.Millisecond)
}

// TestLifecycleRealTime_IdleSweep exercises the production background sweep
// with short real durations and real wall-clock advancement.
func TestLifecycleRealTime_IdleSweep(t *testing.T) {
	h := newLifecycleHarness(t, harnessConfig{
		idle:      500 * time.Millisecond,
		cleanup:   50 * time.Millisecond,
		fakeClock: false,
	})

	target := h.dial(99, 34)
	witness := h.dial(77, 88)
	sender := h.dial(4, 5)
	h.waitChannelCount(3)

	sendHeartbeat(t, target)
	h.waitOnline(99, 34)

	sendCommand(t, sender, 99, 34, 10)
	waitCommand(t, target, 10, 2*time.Second)
	assertNoCommandMarker(t, witness, 10, 250*time.Millisecond)

	// The target goes silent; the background sweep/liveness check flips it
	// offline after the real idle period.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && h.m.NodeOnline(99, 34) {
		time.Sleep(10 * time.Millisecond)
	}
	require.False(t, h.m.NodeOnline(99, 34), "target should expire after the idle period")

	// A2: directed command degrades to broadcast; the witness gets the copy.
	sendCommand(t, sender, 99, 34, 11)
	waitCommand(t, witness, 11, 2*time.Second)
	waitCommand(t, target, 11, 2*time.Second)

	// A3: target reappears; several sweeps run while it is fresh and must not
	// remove it.
	sendHeartbeat(t, target)
	h.waitOnline(99, 34)
	time.Sleep(150 * time.Millisecond)
	require.True(t, h.m.NodeOnline(99, 34))

	sendCommand(t, sender, 99, 34, 12)
	waitCommand(t, target, 12, 2*time.Second)
	assertNoCommandMarker(t, witness, 12, 250*time.Millisecond)
}

// TestLifecycle_SameTargetTwoConnections covers A4: the same system/component
// identity registered on two TCP connections is a directed target on both,
// with exactly one copy per connection.
func TestLifecycle_SameTargetTwoConnections(t *testing.T) {
	h := newLifecycleHarness(t, harnessConfig{
		idle:      time.Hour,
		cleanup:   time.Hour,
		fakeClock: true,
	})

	targetA := h.dial(99, 34)
	targetB := h.dial(99, 34)
	sender := h.dial(4, 5)
	h.waitChannelCount(3)

	sendHeartbeat(t, targetA)
	sendHeartbeat(t, targetB)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && h.m.CountNodes(99, 34) != 2 {
		time.Sleep(5 * time.Millisecond)
	}
	require.Equal(t, 2, h.m.CountNodes(99, 34))

	sendCommand(t, sender, 99, 34, 20)

	require.Equal(t, 1, countCommandMarker(t, targetA, 20, 500*time.Millisecond))
	require.Equal(t, 1, countCommandMarker(t, targetB, 20, 500*time.Millisecond))
}

// TestLifecycle_SelfOnlyBroadcast covers A5: when the sender's own connection
// is the only match for the target, the frame is broadcast to the other
// connections and the sender receives no loopback copy.
func TestLifecycle_SelfOnlyBroadcast(t *testing.T) {
	h := newLifecycleHarness(t, harnessConfig{
		idle:      time.Hour,
		cleanup:   time.Hour,
		fakeClock: true,
	})

	// the sender itself owns the targeted identity
	sender := h.dial(99, 34)
	witness := h.dial(77, 88)
	h.waitChannelCount(2)

	sendHeartbeat(t, sender)
	h.waitOnline(99, 34)
	require.Equal(t, 1, h.m.CountNodes(99, 34))

	sendCommand(t, sender, 99, 34, 30)

	waitCommand(t, witness, 30, 2*time.Second)
	assertNoCommandMarker(t, sender, 30, 400*time.Millisecond)
}

// TestLifecycle_CloseThenRouting covers A6/A7 through the real event pump:
// closing the target connection removes its registration, the orphaned
// directed message falls back to broadcast, and the router keeps routing to a
// surviving connection afterwards.
func TestLifecycle_CloseThenRouting(t *testing.T) {
	h := newLifecycleHarness(t, harnessConfig{
		idle:      400 * time.Millisecond,
		cleanup:   50 * time.Millisecond,
		fakeClock: false,
	})

	victim := h.dial(99, 34)
	survivor := h.dial(77, 88)
	sender := h.dial(4, 5)
	h.waitChannelCount(3)

	sendHeartbeat(t, victim)
	h.waitOnline(99, 34)

	sendCommand(t, sender, 99, 34, 40)
	waitCommand(t, victim, 40, 2*time.Second)

	// A6: the target connection closes; the pump delivers EventChannelClose to
	// the Manager and the registration is removed.
	victim.Close()
	h.waitNodeGone(99, 34)

	// The closed connection is no longer a directed target: the message is
	// broadcast and the surviving connection receives it.
	sendCommand(t, sender, 99, 34, 41)
	waitCommand(t, survivor, 41, 2*time.Second)

	// A7: the router process keeps working and directed routing to the
	// survivor still succeeds.
	sendHeartbeat(t, survivor)
	h.waitOnline(77, 88)

	sendCommand(t, sender, 77, 88, 42)
	waitCommand(t, survivor, 42, 2*time.Second)
}

// TestCleanupExpiredClockInvariant is a deterministic white-box-ish state test:
// a sweep must remove only genuinely expired keys and must never delete a
// node that was refreshed at the current clock.
func TestCleanupExpiredClockInvariant(t *testing.T) {
	h := newLifecycleHarness(t, harnessConfig{
		idle:      time.Second,
		cleanup:   time.Hour,
		fakeClock: true,
	})

	h.dial(5, 6)
	h.waitChannelCount(1)
	ch := h.channel(0)

	h.m.ProcessFrame(&gomavlib.EventFrame{
		Frame:   lcAnnounceFrame(t, h.node, 99, 34),
		Channel: ch,
	})
	require.Equal(t, 1, h.m.CountNodes(99, 34))

	// still fresh after half the idle period: sweep keeps it
	h.clock.Advance(500 * time.Millisecond)
	h.m.CleanupExpired()
	require.True(t, h.m.HasNode(99, 34))
	require.True(t, h.m.NodeOnline(99, 34))

	// past the idle period: sweep removes it
	h.clock.Advance(2 * time.Second)
	h.m.CleanupExpired()
	require.False(t, h.m.HasNode(99, 34))

	// the node reappears at the advanced clock; an immediate sweep must not
	// delete the freshly refreshed registration (H2 stale-epoch race).
	h.m.ProcessFrame(&gomavlib.EventFrame{
		Frame:   lcAnnounceFrame(t, h.node, 99, 34),
		Channel: ch,
	})
	h.m.CleanupExpired()
	require.True(t, h.m.HasNode(99, 34))
	require.True(t, h.m.NodeOnline(99, 34))
}

// TestManagerConcurrentCloseCleanupRefresh hammers the three state-mutating
// entry points concurrently under the race detector. It reproduces the
// close-vs-sweep-vs-refresh window from H2 and asserts the Manager stays
// consistent and the refreshed node survives.
func TestManagerConcurrentCloseCleanupRefresh(t *testing.T) {
	port := freeTCPPort(t)

	node := &gomavlib.Node{
		Endpoints: []gomavlib.Endpoint{
			&gomavlib.EndpointTCPServer{Address: fmt.Sprintf("127.0.0.1:%d", port)},
		},
		OutVersion:       gomavlib.V2,
		OutSystemID:      22,
		OutComponentID:   13,
		Dialect:          common.Dialect,
		HeartbeatDisable: true,
	}
	require.NoError(t, node.Initialize())
	t.Cleanup(node.Close)

	client := &lcClient{
		Node: &gomavlib.Node{
			Endpoints: []gomavlib.Endpoint{
				&gomavlib.EndpointTCPClient{Address: fmt.Sprintf("127.0.0.1:%d", port)},
			},
			OutVersion:       gomavlib.V2,
			OutSystemID:      99,
			OutComponentID:   34,
			Dialect:          common.Dialect,
			HeartbeatDisable: true,
		},
	}
	require.NoError(t, client.Initialize())
	t.Cleanup(client.Close)

	evt := <-node.Events()
	openEvt, ok := evt.(*gomavlib.EventChannelOpen)
	require.True(t, ok)
	ch := openEvt.Channel

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	m := &messageman.Manager{
		Ctx:                 ctx,
		Wg:                  &wg,
		StreamReqDisable:    true,
		Node:                node,
		NodeIdleTimeout:     80 * time.Millisecond,
		NodeCleanupInterval: 20 * time.Millisecond,
	}
	require.NoError(t, m.Initialize())
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	announce := lcAnnounceFrame(t, node, 99, 34)

	stop := make(chan struct{})
	var workers sync.WaitGroup

	workers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				// a single frame is reused: this worker is the only caller
				m.ProcessFrame(&gomavlib.EventFrame{Frame: announce, Channel: ch})
			}
		}
	})

	workers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				m.CleanupExpired()
			}
		}
	})

	workers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				m.ProcessChannelClose(&gomavlib.EventChannelClose{Channel: ch})
			}
		}
	})

	workers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_ = m.NodeOnline(99, 34)
				_ = m.HasNode(99, 34)
				_ = m.CountNodes(99, 34)
			}
		}
	})

	time.Sleep(300 * time.Millisecond)
	close(stop)
	workers.Wait()

	cancel()
	wg.Wait()

	// after the storm, a fresh registration is visible and online
	m.ProcessFrame(&gomavlib.EventFrame{
		Frame:   lcAnnounceFrame(t, node, 99, 34),
		Channel: ch,
	})
	require.True(t, m.HasNode(99, 34))
	require.True(t, m.NodeOnline(99, 34))
}
