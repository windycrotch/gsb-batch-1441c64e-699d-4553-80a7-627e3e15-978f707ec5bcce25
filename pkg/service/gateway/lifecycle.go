package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	encryptionAPI "github.com/mycontroller-org/server/v2/pkg/encryption"
	types "github.com/mycontroller-org/server/v2/pkg/types"
	msgTY "github.com/mycontroller-org/server/v2/pkg/types/message"
	sfTY "github.com/mycontroller-org/server/v2/pkg/types/service_filter"
	busUtils "github.com/mycontroller-org/server/v2/pkg/utils/bus_utils"
	helper "github.com/mycontroller-org/server/v2/pkg/utils/filter_sort"
	busTY "github.com/mycontroller-org/server/v2/plugin/bus/types"
	gwProvider "github.com/mycontroller-org/server/v2/plugin/gateway/provider"
	gwTY "github.com/mycontroller-org/server/v2/plugin/gateway/types"
	"go.uber.org/zap"
)

// lifecycleOpBuffer keeps control commands queued per gateway. Control commands
// are rare (start/reload/stop), so a small buffer is more than enough.
const lifecycleOpBuffer = 64

// ErrGatewayServiceClosing is returned when a lifecycle operation is submitted
// after the gateway service has started shutting down.
var ErrGatewayServiceClosing = errors.New("gateway service is closing")

// instanceFactory creates the runtime instance for a gateway configuration.
// The production factory builds the real provider service; tests inject a fake.
type instanceFactory func(ctx context.Context, gatewayCfg *gwTY.Config) (gatewayInstance, error)

// defaultInstanceFactory is the production wiring: build the provider backed
// service through the registered gateway plugin.
func defaultInstanceFactory(ctx context.Context, gatewayCfg *gwTY.Config) (gatewayInstance, error) {
	return gwProvider.GetService(ctx, gatewayCfg)
}

type lifecycleOpKind int

const (
	lifecycleOpStart lifecycleOpKind = iota
	lifecycleOpStop
	lifecycleOpReload
)

// lifecycleOp is a single ordered operation for one gateway.
type lifecycleOp struct {
	kind  lifecycleOpKind
	id    string
	cfg   *gwTY.Config
	reply chan error
}

// gatewayActor serializes every lifecycle operation of a single gateway. Each
// gateway owns one actor goroutine and a FIFO channel, so start/reload/stop
// requests take effect in the order they were submitted and a later stop can
// never be overwritten by an earlier reload still finishing.
type gatewayActor struct {
	ch chan *lifecycleOp
}

// lifecycleCoordinator holds the concurrency machinery shared by all gateway
// actors and the lifecycle operations they run.
type lifecycleCoordinator struct {
	ctx         context.Context
	logger      *zap.Logger
	bus         busTY.Plugin
	store       *Store
	enc         *encryptionAPI.Encryption
	filter      *sfTY.ServiceFilter
	newInstance instanceFactory

	actorsMu   sync.Mutex
	actors     map[string]*gatewayActor
	actorsWG   sync.WaitGroup
	actorsDone chan struct{}

	closing   atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func newLifecycleCoordinator(ctx context.Context, logger *zap.Logger, bus busTY.Plugin, store *Store, enc *encryptionAPI.Encryption, filter *sfTY.ServiceFilter, factory instanceFactory) *lifecycleCoordinator {
	if factory == nil {
		factory = defaultInstanceFactory
	}
	return &lifecycleCoordinator{
		ctx:         ctx,
		logger:      logger,
		bus:         bus,
		store:       store,
		enc:         enc,
		filter:      filter,
		newInstance: factory,
		actors:      make(map[string]*gatewayActor),
		actorsDone:  make(chan struct{}),
	}
}

// actorFor returns the serialized actor for the gateway, creating it on first use.
func (c *lifecycleCoordinator) actorFor(id string) *gatewayActor {
	c.actorsMu.Lock()
	defer c.actorsMu.Unlock()

	actor, found := c.actors[id]
	if !found {
		actor = &gatewayActor{ch: make(chan *lifecycleOp, lifecycleOpBuffer)}
		c.actors[id] = actor
		c.actorsWG.Add(1)
		go c.runActor(actor)
	}
	return actor
}

// runActor processes the gateway's operations strictly one at a time and in
// channel (arrival) order.
func (c *lifecycleCoordinator) runActor(actor *gatewayActor) {
	defer c.actorsWG.Done()

	for {
		select {
		case op := <-actor.ch:
			if op == nil {
				return
			}
			var err error
			switch op.kind {
			case lifecycleOpStart:
				err = c.applyStart(op.cfg)
			case lifecycleOpStop:
				err = c.applyStop(op.id)
			case lifecycleOpReload:
				err = c.applyReload(op.cfg)
			default:
				err = fmt.Errorf("unknown lifecycle operation kind:%d", op.kind)
			}
			// reply has a buffer of one, so the actor never blocks on the caller.
			op.reply <- err
		case <-c.actorsDone:
			return
		}
	}
}

// submit enqueues an operation for the gateway and waits for its result.
// Operations for the same gateway are applied in FIFO order by its actor.
// Submissions after the coordinator started closing are rejected.
func (c *lifecycleCoordinator) submit(ctx context.Context, id string, op *lifecycleOp) error {
	return c.submitOp(ctx, id, op, true)
}

// submitForShutdown enqueues a stop operation as part of the final shutdown
// sweep. It bypasses the closing rejection because the sweep itself is what
// must stop the registered gateways after the ingress has been drained.
func (c *lifecycleCoordinator) submitForShutdown(ctx context.Context, id string, op *lifecycleOp) error {
	return c.submitOp(ctx, id, op, false)
}

func (c *lifecycleCoordinator) submitOp(ctx context.Context, id string, op *lifecycleOp, rejectWhenClosing bool) error {
	if id == "" {
		return errors.New("gateway id can not be empty")
	}
	if rejectWhenClosing && c.closing.Load() {
		return ErrGatewayServiceClosing
	}

	op.reply = make(chan error, 1)
	actor := c.actorFor(id)

	select {
	case actor.ch <- op:
	case <-c.actorsDone:
		return ErrGatewayServiceClosing
	case <-ctx.Done():
		return ctx.Err()
	}

	select {
	case err := <-op.reply:
		return err
	case <-c.actorsDone:
		return ErrGatewayServiceClosing
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StartGateway orders a start operation for the given configuration.
func (c *lifecycleCoordinator) StartGateway(ctx context.Context, cfg *gwTY.Config) error {
	if cfg == nil {
		return errors.New("gateway config can not be nil")
	}
	return c.submit(ctx, cfg.ID, &lifecycleOp{kind: lifecycleOpStart, cfg: cfg})
}

// StopGateway orders a stop operation for the gateway id.
func (c *lifecycleCoordinator) StopGateway(ctx context.Context, id string) error {
	return c.submit(ctx, id, &lifecycleOp{kind: lifecycleOpStop, id: id})
}

// ReloadGateway orders a reload operation for the given configuration. The
// reload is a single ordered operation: the old instance is fully stopped
// before the replacement is started.
func (c *lifecycleCoordinator) ReloadGateway(ctx context.Context, cfg *gwTY.Config) error {
	if cfg == nil {
		return errors.New("gateway config can not be nil")
	}
	return c.submit(ctx, cfg.ID, &lifecycleOp{kind: lifecycleOpReload, cfg: cfg})
}

// publishState publishes a gateway state (status, reason and timestamp) through
// the existing state publication channel consumed by the console/resource
// service.
func (c *lifecycleCoordinator) publishState(id, status, message string) {
	state := types.State{
		Status:  status,
		Message: message,
		Since:   time.Now(),
	}
	busUtils.SetGatewayState(c.logger, c.bus, id, state)
}

// applyStart executes a start operation on the gateway actor.
func (c *lifecycleCoordinator) applyStart(cfg *gwTY.Config) error {
	if cfg == nil || cfg.ID == "" {
		return errors.New("gateway config with a non-empty id is required")
	}

	// decrypt secrets, tokens carried by the config
	if err := c.enc.DecryptSecrets(cfg); err != nil {
		c.logger.Error("error on decrypting gateway secrets", zap.String("id", cfg.ID), zap.Error(err))
		c.publishState(cfg.ID, types.StatusDown, fmt.Sprintf("Failed to decrypt gateway secrets: %s", err.Error()))
		return err
	}

	if c.closing.Load() {
		return ErrGatewayServiceClosing
	}

	if !cfg.Enabled {
		c.logger.Info("gateway is not enabled; start skipped", zap.String("gatewayId", cfg.ID))
		c.publishState(cfg.ID, types.StatusDown, "Gateway is disabled")
		return nil
	}

	if existing := c.store.Get(cfg.ID); existing != nil {
		c.logger.Info("no action needed. gateway service is in running state.", zap.String("gatewayId", cfg.ID))
		return nil
	}

	return c.startNewInstance(cfg)
}

// startNewInstance creates and starts the instance and only adds it to the
// running table after a successful start. Any failure is published as a down
// state carrying the reason and the gateway stays out of the running table.
func (c *lifecycleCoordinator) startNewInstance(cfg *gwTY.Config) error {
	start := time.Now()
	c.logger.Info("starting a gateway", zap.Any("id", cfg.ID))

	instance, err := c.newInstance(c.ctx, cfg)
	if err != nil {
		c.logger.Error("failed to create a gateway instance", zap.String("id", cfg.ID), zap.Error(err))
		c.publishState(cfg.ID, types.StatusDown, fmt.Sprintf("Failed to start gateway: %s", err.Error()))
		return err
	}

	if err := instance.Start(); err != nil {
		c.logger.Error("failed to start a gateway", zap.String("id", cfg.ID), zap.String("timeTaken", time.Since(start).String()), zap.Error(err))
		c.publishState(cfg.ID, types.StatusDown, fmt.Sprintf("Failed to start gateway: %s", err.Error()))
		return err
	}

	// Start succeeded: the gateway enters the running table and the up state is
	// published through the existing channel.
	c.store.Add(cfg.ID, instance)
	c.publishState(cfg.ID, types.StatusUp, "Started successfully")
	c.logger.Info("started a gateway", zap.String("id", cfg.ID), zap.String("timeTaken", time.Since(start).String()))
	return nil
}

// applyStop executes a stop operation on the gateway actor.
func (c *lifecycleCoordinator) applyStop(id string) error {
	if id == "" {
		return errors.New("gateway id can not be empty")
	}
	c.logger.Info("stopping a gateway", zap.Any("id", id))

	instance := c.store.Get(id)
	if instance == nil {
		// Not registered with this service (already stopped, or owned by another
		// filter shard). Nothing to stop and no state to publish; keep the
		// state channel free of spurious transitions.
		c.logger.Debug("gateway is not in the running table; stop ignored", zap.String("id", id))
		return nil
	}

	return c.stopInstance(id, instance, "Stopped by request")
}

// stopInstance stops a registered instance and converges the running table and
// state chain.
//
//   - on success the instance is removed from the table and a down state with
//     the given reason is published;
//   - on failure the instance stays in the table (so the stop can be retried)
//     and a down state carrying the failure reason is published; the error is
//     returned to the caller.
func (c *lifecycleCoordinator) stopInstance(id string, instance gatewayInstance, reason string) error {
	start := time.Now()
	if err := instance.Stop(); err != nil {
		c.logger.Error("failed to stop a gateway", zap.String("id", id), zap.String("timeTaken", time.Since(start).String()), zap.Error(err))
		c.publishState(id, types.StatusDown, fmt.Sprintf("Failed to stop (%s): %s", reason, err.Error()))
		// Intentionally keep the entry in the running table for retry.
		return err
	}

	c.logger.Info("stopped a gateway", zap.String("id", id), zap.String("timeTaken", time.Since(start).String()))
	c.publishState(id, types.StatusDown, reason)
	c.store.Remove(id)
	return nil
}

// applyReload executes a reload operation on the gateway actor. The whole
// reload is serialized against every other operation of the same gateway.
func (c *lifecycleCoordinator) applyReload(cfg *gwTY.Config) error {
	if cfg == nil || cfg.ID == "" {
		return errors.New("gateway config with a non-empty id is required")
	}

	if err := c.enc.DecryptSecrets(cfg); err != nil {
		c.logger.Error("error on decrypting gateway secrets", zap.String("id", cfg.ID), zap.Error(err))
		c.publishState(cfg.ID, types.StatusDown, fmt.Sprintf("Failed to decrypt gateway secrets: %s", err.Error()))
		return err
	}

	c.logger.Info("reloading a gateway", zap.String("id", cfg.ID))

	// Step 1: the old instance must exit completely before the new configuration
	// is started.
	if current := c.store.Get(cfg.ID); current != nil {
		if err := c.stopInstance(cfg.ID, current, "Reload: previous instance exited"); err != nil {
			// Old instance exit failed: it remains the registered instance. Starting
			// a replacement now would leave two instances occupying the same gateway,
			// so the reload is aborted and the failure state is already published.
			c.logger.Error("reload aborted: previous gateway instance failed to exit", zap.String("id", cfg.ID), zap.Error(err))
			return fmt.Errorf("reload aborted for gateway %s: previous instance failed to stop: %w", cfg.ID, err)
		}
	} else {
		// No instance registered with this service (never started here, already
		// stopped, or owned by another shard). The start phase below still brings
		// the new configuration up when this service owns the filter.
		c.logger.Debug("reload: no running instance to replace", zap.String("id", cfg.ID))
	}

	if c.closing.Load() {
		return ErrGatewayServiceClosing
	}

	// A disabled configuration converges to the explicit down state.
	if !cfg.Enabled {
		c.publishState(cfg.ID, types.StatusDown, "Gateway is disabled")
		return nil
	}

	// Respect the service filter used for sharded gateway deployments.
	if !helper.IsMine(c.filter, cfg.Provider.GetString(types.KeyType), cfg.ID, cfg.Labels) {
		c.logger.Info("gateway is not owned by this service filter; start skipped", zap.String("id", cfg.ID))
		return nil
	}

	// Step 2: start the replacement using the new configuration. A start failure
	// publishes the down state with the reason and keeps the gateway out of the
	// running table.
	return c.startNewInstance(cfg)
}

// shutdownRegistered stops all gateways currently in the running table one by
// one. Every gateway is attempted even if an earlier stop fails; failed gateways
// remain registered for retry. The returned error joins all stop failures.
func (c *lifecycleCoordinator) shutdownRegistered(ctx context.Context) error {
	ids := c.store.ListIDs()
	var errs []error
	for _, id := range ids {
		// Use the shutdown submission path: closing is already set, but the
		// sweep's own stop operations must still reach the actors.
		op := &lifecycleOp{kind: lifecycleOpStop, id: id}
		if err := c.submitForShutdown(ctx, id, op); err != nil {
			c.logger.Error("error on stopping a gateway during shutdown", zap.String("id", id), zap.Error(err))
			errs = append(errs, fmt.Errorf("gateway %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// closeAll drains the ordered actors after the event ingress has been stopped
// and runs the final shutdown sweep. It is safe to call multiple times; the
// first call performs the sweep and subsequent calls return its result.
func (c *lifecycleCoordinator) closeAll(ingressStopper func()) error {
	c.closeOnce.Do(func() {
		c.closing.Store(true)

		// Stop the bus/event ingress first so no new operations can be queued
		// while the shutdown sweep is in progress.
		if ingressStopper != nil {
			ingressStopper()
		}

		// Stop every registered gateway, one by one, without letting a single
		// failure interrupt the remaining gateways.
		c.closeErr = c.shutdownRegistered(context.Background())

		// Release all per-gateway actor goroutines.
		close(c.actorsDone)
		c.actorsWG.Wait()
	})
	return c.closeErr
}

// sleeping queue accessors backed by the running table. A gateway that has been
// stopped successfully is removed from the table, so these return nil and the
// query layer reports an empty queue instead of stale data.

func (c *lifecycleCoordinator) getGatewaySleepingQueue(gatewayID string) *map[string][]msgTY.Message {
	instance := c.store.Get(gatewayID)
	if instance == nil {
		return nil
	}
	messages := instance.GetGatewaySleepingQueue()
	return &messages
}

func (c *lifecycleCoordinator) getNodeSleepingQueue(gatewayID, nodeID string) *[]msgTY.Message {
	instance := c.store.Get(gatewayID)
	if instance == nil {
		return nil
	}
	messages := instance.GetNodeSleepingQueue(nodeID)
	return &messages
}

func (c *lifecycleCoordinator) clearGatewaySleepingQueue(gatewayID string) {
	if instance := c.store.Get(gatewayID); instance != nil {
		instance.ClearGatewaySleepingQueue()
	}
}

func (c *lifecycleCoordinator) clearNodeSleepingQueue(gatewayID, nodeID string) {
	if instance := c.store.Get(gatewayID); instance != nil {
		instance.ClearNodeSleepingQueue(nodeID)
	}
}
