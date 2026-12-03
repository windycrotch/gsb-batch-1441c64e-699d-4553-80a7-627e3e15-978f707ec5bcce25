package service

import (
	"context"
	"sync"
	"testing"
	"time"

	msgTY "github.com/mycontroller-org/server/v2/pkg/types/message"
	gwPlugin "github.com/mycontroller-org/server/v2/plugin/gateway"
	providerTY "github.com/mycontroller-org/server/v2/plugin/gateway/provider/type"
	gwTY "github.com/mycontroller-org/server/v2/plugin/gateway/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProviderType is a locally registered gateway plugin type. It stands in for
// a real hardware protocol (serial/MQTT/...) and lets the full production path
// gwProvider.GetService -> plugin Create -> Service.Start/Stop run without any
// hardware or external service.
const fakeProviderType = "lifecycle-test-fake-provider"

type fakeProviderPlugin struct {
	mu       sync.Mutex
	starts   int
	closes   int
	startErr error
	closeErr error
}

func (p *fakeProviderPlugin) Name() string { return fakeProviderType }

func (p *fakeProviderPlugin) Start(_ func(rawMsg *msgTY.RawMessage) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts++
	return p.startErr
}

func (p *fakeProviderPlugin) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closes++
	return p.closeErr
}

func (p *fakeProviderPlugin) Post(_ *msgTY.Message) error { return nil }

func (p *fakeProviderPlugin) ConvertToMessages(_ *msgTY.RawMessage) ([]*msgTY.Message, error) {
	return nil, nil
}

func (p *fakeProviderPlugin) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts, p.closes
}

var (
	fakeProviderOnce sync.Once
	fakeProvider     = &fakeProviderPlugin{}
)

func registerFakeProviderPlugin() {
	fakeProviderOnce.Do(func() {
		gwPlugin.Register(fakeProviderType, func(_ context.Context, _ *gwTY.Config) (providerTY.Plugin, error) {
			return fakeProvider, nil
		})
	})
}

// TestRealProviderAdapterLifecycle drives the production provider service
// (including its message queues and bus subscriptions) with the registered
// local fake plugin.
func TestRealProviderAdapterLifecycle(t *testing.T) {
	registerFakeProviderPlugin()

	fakeProvider.mu.Lock()
	fakeProvider.starts = 0
	fakeProvider.closes = 0
	fakeProvider.startErr = nil
	fakeProvider.closeErr = nil
	fakeProvider.mu.Unlock()

	h := newHarness(t)
	// use the production factory instead of the in-package fake instance
	h.gs.lc.newInstance = defaultInstanceFactory

	id := "gw-real-adapter"
	cfg := testConfig(id, true)
	cfg.Provider["Type"] = fakeProviderType

	require.NoError(t, h.gs.StartGateway(h.ctx, cfg))

	// the production Service wraps the fake plugin and is registered in the table
	instance := h.gs.store.Get(id)
	require.NotNil(t, instance)
	_, ok := instance.(interface {
		Start() error
		Stop() error
	})
	assert.True(t, ok)

	starts, closes := fakeProvider.counts()
	assert.Equal(t, 1, starts)
	assert.Equal(t, 0, closes)

	// up state published through the existing channel
	h.rec.waitForState(t, 2*time.Second, func(all []recordedState) bool {
		for _, rs := range all {
			if rs.gatewayID == id && rs.state.Status == "up" {
				return true
			}
		}
		return false
	})

	// stop through the same lifecycle chain: provider Close invoked, table cleared
	require.NoError(t, h.gs.StopGateway(h.ctx, id))
	waitForCondition(t, 2*time.Second, func() bool {
		return h.gs.store.Get(id) == nil
	}, "real provider gateway should be removed after stop")

	starts, closes = fakeProvider.counts()
	assert.Equal(t, 1, starts)
	assert.Equal(t, 1, closes)

	waitForDownReason(t, h, id, "Stopped by request")
}
