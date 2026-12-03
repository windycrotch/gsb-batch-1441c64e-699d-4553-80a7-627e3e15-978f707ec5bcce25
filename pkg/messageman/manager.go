// Package messageman contains the message manager.
package messageman

import (
	"context"
	"fmt"
	"log"
	"reflect"
	"sync"
	"time"

	"github.com/bluenviron/gomavlib/v4"
	"github.com/bluenviron/gomavlib/v4/pkg/dialects/common"
	"github.com/bluenviron/gomavlib/v4/pkg/message"
)

const (
	// nodeInactiveAfter is the default period after which a node that has not
	// emitted any frame is considered offline.
	nodeInactiveAfter = 30 * time.Second

	// nodeCleanupInterval is the default period between idle-node sweeps.
	nodeCleanupInterval = 10 * time.Second
)

var zero reflect.Value

func getTarget(msg message.Message) (byte, byte, bool) {
	rv := reflect.ValueOf(msg).Elem()
	ts := rv.FieldByName("TargetSystem")
	tc := rv.FieldByName("TargetComponent")

	if ts != zero && tc != zero {
		return byte(ts.Uint()), byte(tc.Uint()), true
	}

	return 0, 0, false
}

type remoteNodeKey struct {
	channel     *gomavlib.Channel
	systemID    byte
	componentID byte
}

func (i remoteNodeKey) String() string {
	return fmt.Sprintf("chan=%s sid=%d cid=%d", i.channel, i.systemID, i.componentID)
}

// Manager is a message manager.
type Manager struct {
	Ctx              context.Context
	Wg               *sync.WaitGroup
	StreamReqDisable bool
	Node             *gomavlib.Node

	// NodeIdleTimeout is the period a node may stay silent before it is
	// considered offline. Offline nodes are removed from directed routing
	// candidates even before the next cleanup sweep. A non-positive value
	// selects the default (30s).
	NodeIdleTimeout time.Duration

	// NodeCleanupInterval is the period of the background sweep that deletes
	// expired node registrations. A non-positive value selects the default
	// (10s).
	NodeCleanupInterval time.Duration

	// Now is the time source used to timestamp node appearances and evaluate
	// liveness. It defaults to time.Now; tests may replace it with a
	// controllable clock to advance time deterministically.
	Now func() time.Time

	remoteNodeMutex sync.RWMutex
	remoteNodes     map[remoteNodeKey]time.Time
}

// Initialize initializes a Manager.
func (m *Manager) Initialize() error {
	m.remoteNodes = make(map[remoteNodeKey]time.Time)

	if m.NodeIdleTimeout <= 0 {
		m.NodeIdleTimeout = nodeInactiveAfter
	}
	if m.NodeCleanupInterval <= 0 {
		m.NodeCleanupInterval = nodeCleanupInterval
	}
	if m.Now == nil {
		m.Now = time.Now
	}

	m.Wg.Add(1)
	go m.run()

	return nil
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) run() {
	defer m.Wg.Done()

	// delete remote nodes after a period of inactivity
	ticker := time.NewTicker(m.NodeCleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.CleanupExpired()

		case <-m.Ctx.Done():
			return
		}
	}
}

// CleanupExpired deletes every node whose last seen time is older than
// NodeIdleTimeout. It is safe to call concurrently with ProcessFrame and
// ProcessChannelClose: all state mutations happen under remoteNodeMutex and
// the freshness check is performed while holding the lock, so a node that
// reappeared (or was refreshed) concurrently is never deleted.
func (m *Manager) CleanupExpired() {
	m.remoteNodeMutex.Lock()
	defer m.remoteNodeMutex.Unlock()

	now := m.now()

	for rnode, lastSeen := range m.remoteNodes {
		if now.Sub(lastSeen) >= m.NodeIdleTimeout {
			log.Printf("node disappeared after idle timeout: %s", rnode)
			delete(m.remoteNodes, rnode)
		}
	}
}

// HasNode reports whether a node with the given system and component IDs is
// registered on any channel, regardless of its liveness state. It is mainly
// intended for tests and diagnostics.
func (m *Manager) HasNode(systemID byte, componentID byte) bool {
	m.remoteNodeMutex.RLock()
	defer m.remoteNodeMutex.RUnlock()

	for key := range m.remoteNodes {
		if key.systemID == systemID && key.componentID == componentID {
			return true
		}
	}
	return false
}

// CountNodes returns the number of registered keys matching the exact system
// and component IDs. Keys differ by channel, so the same identity announced
// on several connections is counted once per connection. It is mainly intended
// for tests and diagnostics.
func (m *Manager) CountNodes(systemID byte, componentID byte) int {
	m.remoteNodeMutex.RLock()
	defer m.remoteNodeMutex.RUnlock()

	count := 0
	for key := range m.remoteNodes {
		if key.systemID == systemID && key.componentID == componentID {
			count++
		}
	}
	return count
}

// NodeOnline reports whether at least one online (fresh) registration matches
// the given IDs. A componentID of 0 matches every component of the system,
// mirroring the MAVLink convention used for directed routing.
func (m *Manager) NodeOnline(systemID byte, componentID byte) bool {
	m.remoteNodeMutex.RLock()
	defer m.remoteNodeMutex.RUnlock()

	now := m.now()

	for key, lastSeen := range m.remoteNodes {
		if now.Sub(lastSeen) >= m.NodeIdleTimeout {
			continue
		}
		if key.systemID != systemID {
			continue
		}
		if componentID != 0 && key.componentID != componentID {
			continue
		}
		return true
	}
	return false
}

// findChannelsBySystemID returns the channels that host at least one online
// node of the given system. Entries past NodeIdleTimeout are ignored, so an
// expired node is never used as a directed target. The returned set is
// de-duplicated by channel.
func (m *Manager) findChannelsBySystemID(systemID byte) map[*gomavlib.Channel]struct{} {
	m.remoteNodeMutex.RLock()
	defer m.remoteNodeMutex.RUnlock()

	now := m.now()
	channels := make(map[*gomavlib.Channel]struct{})

	for key, lastSeen := range m.remoteNodes {
		if now.Sub(lastSeen) >= m.NodeIdleTimeout {
			continue
		}
		if key.systemID == systemID {
			channels[key.channel] = struct{}{}
		}
	}
	return channels
}

// findChannelsBySystemAndComponentID returns the channels that host an online
// node with the given system and component IDs. Expired entries are ignored.
// The returned set is de-duplicated by channel, so a channel holding several
// matching registrations (or reached through several keys) is selected at most
// once.
func (m *Manager) findChannelsBySystemAndComponentID(systemID byte, componentID byte) map[*gomavlib.Channel]struct{} {
	m.remoteNodeMutex.RLock()
	defer m.remoteNodeMutex.RUnlock()

	now := m.now()
	channels := make(map[*gomavlib.Channel]struct{})

	for key, lastSeen := range m.remoteNodes {
		if now.Sub(lastSeen) >= m.NodeIdleTimeout {
			continue
		}
		if key.systemID == systemID && key.componentID == componentID {
			channels[key.channel] = struct{}{}
		}
	}
	return channels
}

// touchNode records that a node was seen on a channel at the current time.
func (m *Manager) touchNode(key remoteNodeKey) {
	m.remoteNodeMutex.Lock()
	defer m.remoteNodeMutex.Unlock()

	if _, ok := m.remoteNodes[key]; !ok {
		log.Printf("node appeared: %s", key)
	}

	m.remoteNodes[key] = m.now()
}

// routeDirected tries to deliver evt to every online channel matching the
// message target, excluding the channel the frame came from. It returns true
// when the frame was handled by directed delivery (at least one other channel
// accepted it). It returns false when there is no deliverable directed target,
// in which case the caller must fall back to broadcasting.
func (m *Manager) routeDirected(evt *gomavlib.EventFrame) bool {
	systemID, componentID, hasTarget := getTarget(evt.Message())
	if !hasTarget || systemID == 0 {
		return false
	}

	var channels map[*gomavlib.Channel]struct{}
	if componentID == 0 {
		channels = m.findChannelsBySystemID(systemID)
	} else {
		channels = m.findChannelsBySystemAndComponentID(systemID, componentID)
	}

	if len(channels) == 0 {
		log.Printf(
			"Warning: no online node addressed by systemID=%d and componentID=%d; falling back to broadcast",
			systemID, componentID)
		return false
	}

	delivered := false

	for channel := range channels {
		// never route a frame back to the connection it arrived from
		if channel == evt.Channel {
			log.Printf(
				"Warning: channel %s is the sender of the frame addressed to systemID=%d componentID=%d; skipping self",
				evt.Channel, systemID, componentID)
			continue
		}

		if err := m.Node.WriteFrameTo(channel, evt.Frame); err != nil {
			// A write failure must not kill the router or leave the frame
			// undelivered: log it and let the fallback broadcast below cover
			// the remaining connections. The dead channel's registrations are
			// removed by ProcessChannelClose once gomavlib reports the close.
			log.Printf("Warning: failed to route frame to channel %s: %v", channel, err)
			continue
		}

		delivered = true
	}

	return delivered
}

// ProcessFrame processes a EventFrame.
func (m *Manager) ProcessFrame(evt *gomavlib.EventFrame) {
	key := remoteNodeKey{
		channel:     evt.Channel,
		systemID:    evt.SystemID(),
		componentID: evt.ComponentID(),
	}

	m.touchNode(key)

	// stop stream request messages
	if !m.StreamReqDisable {
		if _, ok := evt.Message().(*common.MessageRequestDataStream); ok {
			return
		}
	}

	// If the message has a target and at least one online, non-sender target
	// exists, route it only to those connections.
	if m.routeDirected(evt) {
		return
	}

	// Otherwise (no target, no online target, or the only match is the sender
	// itself), route the message to every other connection. This never drops
	// the frame silently.
	if err := m.Node.WriteFrameExcept(evt.Channel, evt.Frame); err != nil {
		log.Printf("Warning: failed to broadcast frame from channel %s: %v", evt.Channel, err)
	}
}

// ProcessChannelClose processes a EventChannelClose.
func (m *Manager) ProcessChannelClose(evt *gomavlib.EventChannelClose) {
	m.remoteNodeMutex.Lock()
	defer m.remoteNodeMutex.Unlock()

	// delete remote nodes associated to channel
	for key := range m.remoteNodes {
		if key.channel == evt.Channel {
			delete(m.remoteNodes, key)
			log.Printf("node disappeared: %s", key)
		}
	}
}
