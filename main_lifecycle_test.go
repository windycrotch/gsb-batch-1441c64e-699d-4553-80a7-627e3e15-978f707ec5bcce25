package main

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gomavlib/v4"
	"github.com/bluenviron/gomavlib/v4/pkg/dialects/common"
	"github.com/stretchr/testify/require"
)

// e2eClient is a gomavlib client node with a once-guarded Close so a peer can
// be closed early (disconnect simulation) and cleaned up safely afterwards.
type e2eClient struct {
	*gomavlib.Node
	closeOnce sync.Once
}

func (c *e2eClient) Close() {
	c.closeOnce.Do(c.Node.Close)
}

func e2eFreePort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

func e2eDial(t *testing.T, port int, systemID, componentID byte) *e2eClient {
	t.Helper()

	c := &e2eClient{
		Node: &gomavlib.Node{
			Endpoints: []gomavlib.Endpoint{
				&gomavlib.EndpointTCPClient{Address: fmt.Sprintf("127.0.0.1:%d", port)},
			},
			OutVersion:       gomavlib.V2,
			OutSystemID:      systemID,
			OutComponentID:   componentID,
			Dialect:          common.Dialect,
			HeartbeatDisable: true,
		},
	}
	require.NoError(t, c.Initialize())
	t.Cleanup(c.Close)

	// Wait for the client channel to be fully registered before the test
	// writes its first frame; otherwise WriteMessageAll can be dispatched to an
	// empty channel set and the frame is dropped.
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case evt := <-c.Events():
			if _, ok := evt.(*gomavlib.EventChannelOpen); ok {
				return c
			}
		case <-time.After(time.Until(deadline)):
			t.Fatalf("timed out waiting for client %d/%d channel open", systemID, componentID)
		}
	}
}

func e2eHeartbeat(t *testing.T, c *e2eClient) {
	t.Helper()
	require.NoError(t, c.WriteMessageAll(&common.MessageHeartbeat{
		Type:           common.MAV_TYPE_GCS,
		SystemStatus:   common.MAV_STATE_ACTIVE,
		MavlinkVersion: 3,
	}))
}

func e2eCommand(t *testing.T, c *e2eClient, targetSystem, targetComponent byte, marker byte) {
	t.Helper()
	require.NoError(t, c.WriteMessageAll(&common.MessageCommandLong{
		TargetSystem:    targetSystem,
		TargetComponent: targetComponent,
		Command:         common.MAV_CMD_DO_FOLLOW,
		Confirmation:    marker,
	}))
}

func e2eWaitCommand(t *testing.T, c *e2eClient, marker byte, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for CommandLong marker=%d on sys=%d", marker, c.OutSystemID)
		}

		select {
		case evt := <-c.Events():
			if ef, ok := evt.(*gomavlib.EventFrame); ok {
				if cmd, isCmd := ef.Frame.GetMessage().(*common.MessageCommandLong); isCmd && cmd.Confirmation == marker {
					return
				}
			}

		case <-time.After(remaining):
			t.Fatalf("timed out waiting for CommandLong marker=%d on sys=%d", marker, c.OutSystemID)
		}
	}
}

func e2eAssertNoCommand(t *testing.T, c *e2eClient, marker byte, window time.Duration) {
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
					t.Fatalf("unexpected CommandLong marker=%d delivered to sys=%d", marker, c.OutSystemID)
				}
			}

		case <-time.After(remaining):
			return
		}
	}
}

func e2eCountCommand(t *testing.T, c *e2eClient, marker byte, window time.Duration) int {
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

// TestRouterLifecycleTCP is the end-to-end acceptance test through the real
// program entrypoint (newProgram -> main event loop -> messageman.Manager)
// with real loopback TCP endpoints and short, real idle/cleanup timings.
// It covers A1 (directed only to target), A2 (idle expiry degrades to
// broadcast), A3 (reappear restores directed), A4 (same identity on two
// connections, one copy each) and A5 (sender is the only target -> broadcast
// to others, no loopback).
func TestRouterLifecycleTCP(t *testing.T) {
	// newProgram parses into the package-global cli; restore the timing fields
	// so other root tests are unaffected regardless of execution order.
	oldIdle := cli.NodeIdleTimeout
	oldCleanup := cli.NodeCleanupInterval
	defer func() {
		cli.NodeIdleTimeout = oldIdle
		cli.NodeCleanupInterval = oldCleanup
	}()

	port := e2eFreePort(t)
	p, err := newProgram([]string{
		"--node-idle-timeout=300ms",
		"--node-cleanup-interval=60ms",
		fmt.Sprintf("tcps:127.0.0.1:%d", port),
	})
	require.NoError(t, err)
	defer p.close()

	target := e2eDial(t, port, 6, 7)
	witness := e2eDial(t, port, 8, 9)
	sender := e2eDial(t, port, 4, 5)

	// A1: heartbeat registration over real TCP, then a directed command.
	e2eHeartbeat(t, target)
	require.Eventually(t, func() bool {
		return p.messageMan.NodeOnline(6, 7)
	}, 3*time.Second, 10*time.Millisecond)

	e2eCommand(t, sender, 6, 7, 1)
	e2eWaitCommand(t, target, 1, 2*time.Second)
	e2eAssertNoCommand(t, witness, 1, 300*time.Millisecond)

	// A2: target stays silent past the idle period; directed routing flips to
	// broadcast and the online witness receives the copy.
	require.Eventually(t, func() bool {
		return !p.messageMan.NodeOnline(6, 7)
	}, 3*time.Second, 10*time.Millisecond)

	e2eCommand(t, sender, 6, 7, 2)
	e2eWaitCommand(t, witness, 2, 2*time.Second)
	e2eWaitCommand(t, target, 2, 2*time.Second)

	// A3: target reappears; fresh registration survives the periodic sweeps.
	e2eHeartbeat(t, target)
	require.Eventually(t, func() bool {
		return p.messageMan.NodeOnline(6, 7)
	}, 3*time.Second, 10*time.Millisecond)
	time.Sleep(120 * time.Millisecond)
	require.True(t, p.messageMan.NodeOnline(6, 7))

	e2eCommand(t, sender, 6, 7, 3)
	e2eWaitCommand(t, target, 3, 2*time.Second)
	e2eAssertNoCommand(t, witness, 3, 300*time.Millisecond)

	// A4: the same system/component identity appears on two fresh connections.
	// Use a dedicated identity so earlier phases' silence cannot expire these
	// registrations during the assertion.
	dupA := e2eDial(t, port, 11, 12)
	dupB := e2eDial(t, port, 11, 12)
	e2eHeartbeat(t, dupA)
	e2eHeartbeat(t, dupB)
	require.Eventually(t, func() bool {
		return p.messageMan.CountNodes(11, 12) == 2
	}, 3*time.Second, 10*time.Millisecond)

	e2eCommand(t, sender, 11, 12, 4)
	require.Equal(t, 1, e2eCountCommand(t, dupA, 4, 500*time.Millisecond))
	require.Equal(t, 1, e2eCountCommand(t, dupB, 4, 500*time.Millisecond))

	// A5: the sender's own identity is the only matching target; the frame is
	// broadcast to the other connections and the sender gets no loopback.
	e2eCommand(t, sender, 4, 5, 5)
	e2eWaitCommand(t, witness, 5, 2*time.Second)
	e2eAssertNoCommand(t, sender, 5, 400*time.Millisecond)
}

// TestRouterTCPCloseAndFailure covers A6/A7 through the real program: closing
// the target connection removes its registration, an orphaned directed frame
// is broadcast to a survivor, and subsequent directed routing still works.
func TestRouterTCPCloseAndFailure(t *testing.T) {
	oldIdle := cli.NodeIdleTimeout
	oldCleanup := cli.NodeCleanupInterval
	defer func() {
		cli.NodeIdleTimeout = oldIdle
		cli.NodeCleanupInterval = oldCleanup
	}()

	port := e2eFreePort(t)
	p, err := newProgram([]string{
		"--node-idle-timeout=300ms",
		"--node-cleanup-interval=60ms",
		fmt.Sprintf("tcps:127.0.0.1:%d", port),
	})
	require.NoError(t, err)
	defer p.close()

	victim := e2eDial(t, port, 9, 9)
	survivor := e2eDial(t, port, 10, 10)
	sender := e2eDial(t, port, 4, 5)

	e2eHeartbeat(t, victim)
	require.Eventually(t, func() bool {
		return p.messageMan.NodeOnline(9, 9)
	}, 3*time.Second, 10*time.Millisecond)

	e2eCommand(t, sender, 9, 9, 10)
	e2eWaitCommand(t, victim, 10, 2*time.Second)

	// A6: the target connection drops; the program's event loop processes the
	// close and the Manager drops the channel's registrations.
	victim.Close()
	require.Eventually(t, func() bool {
		return !p.messageMan.HasNode(9, 9)
	}, 3*time.Second, 10*time.Millisecond)

	// The closed connection is no longer a target: the directed frame falls
	// back to broadcast and the survivor receives it.
	e2eCommand(t, sender, 9, 9, 11)
	e2eWaitCommand(t, survivor, 11, 2*time.Second)

	// A7: the router is still alive and routes directed traffic to the
	// surviving connection.
	e2eHeartbeat(t, survivor)
	require.Eventually(t, func() bool {
		return p.messageMan.NodeOnline(10, 10)
	}, 3*time.Second, 10*time.Millisecond)

	e2eCommand(t, sender, 10, 10, 12)
	e2eWaitCommand(t, survivor, 12, 2*time.Second)
}
