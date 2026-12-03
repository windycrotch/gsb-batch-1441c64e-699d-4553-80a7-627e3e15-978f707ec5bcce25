package service

import (
	"context"

	encryptionAPI "github.com/mycontroller-org/server/v2/pkg/encryption"
	types "github.com/mycontroller-org/server/v2/pkg/types"
	msgTY "github.com/mycontroller-org/server/v2/pkg/types/message"
	rsTY "github.com/mycontroller-org/server/v2/pkg/types/resource_service"
	serviceTY "github.com/mycontroller-org/server/v2/pkg/types/service"
	sfTY "github.com/mycontroller-org/server/v2/pkg/types/service_filter"
	"github.com/mycontroller-org/server/v2/pkg/types/topic"
	"github.com/mycontroller-org/server/v2/pkg/utils"
	helper "github.com/mycontroller-org/server/v2/pkg/utils/filter_sort"
	loggerUtils "github.com/mycontroller-org/server/v2/pkg/utils/logger"
	queueUtils "github.com/mycontroller-org/server/v2/pkg/utils/queue"
	busTY "github.com/mycontroller-org/server/v2/plugin/bus/types"
	gwTY "github.com/mycontroller-org/server/v2/plugin/gateway/types"
	"go.uber.org/zap"
)

const (
	defaultQueueSize = int(50)
	defaultWorkers   = int(1)
)

// GatewayService owns the gateway lifecycle chain: bus events are enqueued and
// dispatched to the per-gateway ordered lifecycle coordinator.
type GatewayService struct {
	ctx         context.Context
	logger      *zap.Logger
	store       *Store
	bus         busTY.Plugin
	eventsQueue *queueUtils.QueueSpec
	filter      *sfTY.ServiceFilter
	enc         *encryptionAPI.Encryption

	// lc serializes start/reload/stop per gateway and owns the running table.
	lc *lifecycleCoordinator
}

func New(ctx context.Context, filter *sfTY.ServiceFilter) (serviceTY.Service, error) {
	logger, err := loggerUtils.FromContext(ctx)
	if err != nil {
		return nil, err
	}
	bus, err := busTY.FromContext(ctx)
	if err != nil {
		return nil, err
	}
	enc, err := encryptionAPI.FromContext(ctx)
	if err != nil {
		return nil, err
	}

	store := &Store{services: make(map[string]gatewayInstance)}
	svc := &GatewayService{
		ctx:    ctx,
		logger: logger.Named("gateway_service"),
		store:  store,
		bus:    bus,
		filter: filter,
		enc:    enc,
	}
	svc.lc = newLifecycleCoordinator(ctx, svc.logger, bus, store, enc, filter, nil)

	svc.eventsQueue = &queueUtils.QueueSpec{
		Topic:          topic.TopicServiceGateway,
		Queue:          queueUtils.New(svc.logger, "gateway", defaultQueueSize, svc.processEvent, defaultWorkers),
		SubscriptionId: -1,
	}

	return svc, nil
}

// Name returns the service name.
func (svc *GatewayService) Name() string {
	return "gateway_service"
}

// StartGateway orders a start operation for the gateway through its serialized
// per-gateway lifecycle chain.
func (svc *GatewayService) StartGateway(ctx context.Context, cfg *gwTY.Config) error {
	return svc.lc.StartGateway(ctx, cfg)
}

// StopGateway orders a stop operation for the gateway through its serialized
// per-gateway lifecycle chain.
func (svc *GatewayService) StopGateway(ctx context.Context, id string) error {
	return svc.lc.StopGateway(ctx, id)
}

// ReloadGateway orders an atomic reload operation for the gateway through its
// serialized per-gateway lifecycle chain.
func (svc *GatewayService) ReloadGateway(ctx context.Context, cfg *gwTY.Config) error {
	return svc.lc.ReloadGateway(ctx, cfg)
}

// Start starts the event listener and asks the resource service to load all
// registered gateways.
func (svc *GatewayService) Start() error {
	if svc.filter.Disabled {
		svc.logger.Info("gateway service disabled")
		return nil
	}

	if svc.filter.HasFilter() {
		svc.logger.Info("gateway service filter config", zap.Any("filter", svc.filter))
	} else {
		svc.logger.Debug("there is no filter applied to gateway service")
	}

	// on event receive add it in to our local queue
	id, err := svc.bus.Subscribe(svc.eventsQueue.Topic, svc.onEvent)
	if err != nil {
		return err
	}
	svc.eventsQueue.SubscriptionId = id

	// load gateways
	reqEvent := rsTY.ServiceEvent{
		Type:    rsTY.TypeGateway,
		Command: rsTY.CommandLoadAll,
	}
	return svc.bus.Publish(topic.TopicServiceResourceServer, reqEvent)
}

// Close converges the whole gateway lifecycle on service shutdown: the event
// ingress is stopped, every registered gateway is stopped one by one and a
// failure for one gateway never interrupts the remaining gateways.
func (svc *GatewayService) Close() error {
	if svc.filter != nil && svc.filter.Disabled {
		// The event worker is created in New even when the service is disabled;
		// release it. No gateway was subscribed or started in this mode.
		svc.eventsQueue.Close()
		return nil
	}

	return svc.lc.closeAll(func() {
		if svc.eventsQueue != nil && svc.eventsQueue.SubscriptionId >= 0 {
			if err := svc.bus.Unsubscribe(svc.eventsQueue.Topic, svc.eventsQueue.SubscriptionId); err != nil {
				svc.logger.Error("error on unsubscribing gateway events", zap.Error(err))
			}
			svc.eventsQueue.SubscriptionId = -1
		}
		svc.eventsQueue.Close()
	})
}

func (svc *GatewayService) onEvent(event *busTY.BusData) {
	reqEvent := &rsTY.ServiceEvent{}
	err := event.LoadData(reqEvent)
	if err != nil {
		svc.logger.Warn("Failed to convert to target type", zap.Error(err))
		return
	}
	if reqEvent.Type == "" {
		svc.logger.Warn("received an empty event", zap.Any("event", event))
		return
	}
	svc.logger.Debug("Event added into processing queue", zap.Any("event", reqEvent))
	status := svc.eventsQueue.Produce(reqEvent)
	if !status {
		svc.logger.Warn("Failed to store the event into queue", zap.Any("event", reqEvent))
	}
}

// processEvent from the queue. Each lifecycle command is handed to the
// per-gateway ordered coordinator; the queue worker waits for the operation to
// finish before processing the next event, which preserves arrival order for
// the commands consumed here.
func (svc *GatewayService) processEvent(item interface{}) error {
	reqEvent := item.(*rsTY.ServiceEvent)
	svc.logger.Debug("Processing a request", zap.Any("event", reqEvent))

	if reqEvent.Type != rsTY.TypeGateway {
		svc.logger.Warn("unsupported event type", zap.Any("event", reqEvent))
	}

	switch reqEvent.Command {
	case rsTY.CommandStart:
		gwCfg := svc.getGatewayConfig(reqEvent)
		if gwCfg != nil && helper.IsMine(svc.filter, gwCfg.Provider.GetString(types.KeyType), gwCfg.ID, gwCfg.Labels) {
			if err := svc.lc.StartGateway(svc.ctx, gwCfg); err != nil {
				svc.logger.Error("error on starting a service", zap.Error(err), zap.String("id", gwCfg.ID))
			}
		}

	case rsTY.CommandStop:
		id := reqEvent.ID
		if id == "" {
			gwCfg := svc.getGatewayConfig(reqEvent)
			if gwCfg != nil {
				id = gwCfg.ID
			}
		}
		if id != "" {
			if err := svc.lc.StopGateway(svc.ctx, id); err != nil {
				svc.logger.Error("error on stopping a service", zap.Error(err), zap.String("id", id))
			}
		}

	case rsTY.CommandReload:
		gwCfg := svc.getGatewayConfig(reqEvent)
		if gwCfg != nil {
			// Reload is a single ordered operation: stop the old instance fully,
			// then start the replacement with the new configuration.
			if err := svc.lc.ReloadGateway(svc.ctx, gwCfg); err != nil {
				svc.logger.Error("error on reloading a service", zap.Error(err), zap.String("id", gwCfg.ID))
			}
		}

	case rsTY.CommandUnloadAll:
		if err := svc.lc.shutdownRegistered(svc.ctx); err != nil {
			svc.logger.Error("error on unloading all gateways", zap.Error(err))
		}

	case rsTY.CommandGetSleepingQueue:
		svc.processSleepingQueueRequest(reqEvent)

	case rsTY.CommandClearSleepingQueue:
		svc.clearSleepingQueue(reqEvent)

	default:
		svc.logger.Warn("unsupported command", zap.Any("event", reqEvent))
	}
	return nil
}

func (svc *GatewayService) getGatewayConfig(reqEvent *rsTY.ServiceEvent) *gwTY.Config {
	cfg := &gwTY.Config{}
	err := reqEvent.LoadData(cfg)
	if err != nil {
		svc.logger.Error("error on data conversion", zap.Any("data", reqEvent.Data), zap.Error(err))
		return nil
	}
	return cfg
}

// clear sleeping queue messages
func (svc *GatewayService) clearSleepingQueue(reqEvent *rsTY.ServiceEvent) {
	ids := make(map[string]interface{})
	err := reqEvent.LoadData(&ids)
	if err != nil {
		svc.logger.Error("error on parsing input", zap.Error(err), zap.Any("input", reqEvent))
		return
	}
	gatewayID := utils.GetMapValueString(ids, types.KeyGatewayID, "")
	nodeID := utils.GetMapValueString(ids, types.KeyNodeID, "")
	if gatewayID == "" {
		return
	}
	if nodeID != "" {
		svc.lc.clearNodeSleepingQueue(gatewayID, nodeID)
	} else {
		svc.lc.clearGatewaySleepingQueue(gatewayID)
	}
}

// processRequest from server and sends the available queue message details.
// A gateway that is not in the running table but was explicitly stopped by
// this service is answered with an empty collection, so the console never
// receives stale queue data for a stopped gateway. Ids this service never
// managed get no answer, preserving sharded deployments where another filter
// shard owns the gateway.
func (svc *GatewayService) processSleepingQueueRequest(reqEvent *rsTY.ServiceEvent) {
	ids := make(map[string]interface{})
	err := reqEvent.LoadData(&ids)
	if err != nil {
		svc.logger.Error("error on parsing input", zap.Error(err), zap.Any("input", reqEvent))
		return
	}
	gatewayID := utils.GetMapValueString(ids, types.KeyGatewayID, "")
	nodeID := utils.GetMapValueString(ids, types.KeyNodeID, "")
	if gatewayID == "" {
		return
	}

	resEvent := &rsTY.ServiceEvent{
		Type:    reqEvent.Type,
		Command: reqEvent.ReplyCommand,
	}

	if nodeID != "" {
		messages := svc.lc.getNodeSleepingQueue(gatewayID, nodeID)
		switch {
		case messages != nil:
			resEvent.SetData(*messages)
		case svc.store.IsStoppedByThisService(gatewayID):
			// gateway stopped: report an empty node queue, never stale data
			resEvent.SetData(make([]msgTY.Message, 0))
		default:
			// not owned/known by this service: let another shard answer
			return
		}
	} else {
		messages := svc.lc.getGatewaySleepingQueue(gatewayID)
		switch {
		case messages != nil:
			resEvent.SetData(*messages)
		case svc.store.IsStoppedByThisService(gatewayID):
			// gateway stopped: report an empty gateway queue, never stale data
			resEvent.SetData(make(map[string][]msgTY.Message))
		default:
			// not owned/known by this service: let another shard answer
			return
		}
	}

	if err = svc.postResponse(reqEvent.ReplyTopic, resEvent); err != nil {
		svc.logger.Error("error on sending response", zap.Error(err), zap.Any("request", reqEvent))
	}
}

// post response to a topic
func (svc *GatewayService) postResponse(topic string, response *rsTY.ServiceEvent) error {
	if topic == "" {
		return nil
	}
	return svc.bus.Publish(topic, response)
}
