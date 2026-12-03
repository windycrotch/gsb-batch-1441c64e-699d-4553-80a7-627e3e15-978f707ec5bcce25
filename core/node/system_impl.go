package node

import (
	"context"
	"errors"
	fmt "fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opentracing/opentracing-go"
	"github.com/pojol/braid/core"
	"github.com/pojol/braid/core/addressbook"
	"github.com/pojol/braid/def"
	"github.com/pojol/braid/lib/grpc"
	"github.com/pojol/braid/lib/log"
	"github.com/pojol/braid/lib/pubsub"
	"github.com/pojol/braid/lib/span"
	"github.com/pojol/braid/lib/tracer"
	"github.com/pojol/braid/router"
	"github.com/pojol/braid/router/msg"
	realgrpc "google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

type NormalSystem struct {
	addressbook *addressbook.AddressBook
	actoridmap  map[string]core.IActor
	client      *grpc.Client
	ps          *pubsub.Pubsub
	acceptor    *Acceptor
	loader      core.IActorLoader
	factory     core.IActorFactory

	nodeID   string
	nodeIP   string
	nodePort int

	callTimeout  time.Duration // sync call timeout
	drainTimeout time.Duration // how long in-flight remote calls may finish during shutdown

	trac tracer.ITracer

	// lifecycleMu serializes "accept a remote routing request" with the
	// running -> exiting transition. It guarantees that once Exit flips the
	// state, no new request can be counted as in-flight, and that every
	// accepted request is either drained or aborted with a definite reply.
	lifecycleMu sync.Mutex
	state       int32
	inFlightCnt int32
	inFlight    sync.WaitGroup

	drainTimedOut    int32
	drainSignal      chan struct{}
	drainSignalOnce  sync.Once
	cleanupPending   int32
	shutdownOnce     sync.Once
	shutdownComplete chan struct{}

	sync.RWMutex
}

var ErrSelfCall = errors.New("cannot call self node through RPC")

const (
	defaultCallTimeout  = 5 * time.Second
	defaultDrainTimeout = 10 * time.Second
)

func buildSystemWithOption(nodId, nodeIp string, nodePort int, loader core.IActorLoader, factory core.IActorFactory, trac tracer.ITracer) core.ISystem {
	return buildSystemWithLifecycle(nodId, nodeIp, nodePort, defaultCallTimeout, defaultDrainTimeout, loader, factory, trac)
}

func buildSystemWithLifecycle(nodId, nodeIp string, nodePort int, callTimeout, drainTimeout time.Duration, loader core.IActorLoader, factory core.IActorFactory, trac tracer.ITracer) core.ISystem {
	var err error

	if callTimeout <= 0 {
		callTimeout = defaultCallTimeout
	}
	if drainTimeout <= 0 {
		drainTimeout = defaultDrainTimeout
	}

	sys := &NormalSystem{
		actoridmap:       make(map[string]core.IActor),
		nodeID:           nodId,
		nodeIP:           nodeIp,
		nodePort:         nodePort,
		trac:             trac,
		callTimeout:      callTimeout,
		drainTimeout:     drainTimeout,
		state:            int32(core.NodeStateRunning),
		drainSignal:      make(chan struct{}),
		shutdownComplete: make(chan struct{}),
	}

	if loader == nil || factory == nil {
		panic("braid.system loader or factory is nil!")
	}

	var unaryInterceptors []realgrpc.UnaryClientInterceptor
	if trac != nil && trac.GetTracing() != nil {
		unaryInterceptors = append(unaryInterceptors, span.ClientInterceptor(trac.GetTracing().(opentracing.Tracer)))
	}
	sys.client = grpc.BuildClientWithOption(grpc.ClientAppendUnaryInterceptors(unaryInterceptors...))
	sys.loader = loader
	sys.factory = factory

	sys.ps = pubsub.BuildWithOption()

	sys.addressbook = addressbook.New(core.AddressInfo{
		Node: sys.nodeID,
		Ip:   sys.nodeIP,
		Port: sys.nodePort,
	})

	if sys.nodePort != 0 {
		sys.acceptor, err = NewAcceptor(sys, sys.nodePort, trac)
		if err != nil {
			panic(fmt.Errorf("braid.system new acceptor err %v", err.Error()))
		}

		// run grpc acceptor
		sys.acceptor.server.Run()
	}

	return sys
}

func (sys *NormalSystem) Loader(ty string) core.IActorBuilder {
	return sys.loader.Builder(ty, sys)
}

func (sys *NormalSystem) AddressBook() core.IAddressBook {
	return sys.addressbook
}

func (sys *NormalSystem) Register(ctx context.Context, builder core.IActorBuilder) (core.IActor, error) {

	if builder.GetID() == "" || builder.GetType() == "" {
		return nil, fmt.Errorf("braid.system register actor id %v type %v parm err", builder.GetID(), builder.GetType())
	}

	// A registering actor would write address book records after the node's
	// cleanup; reject it once shutdown has begun.
	if sys.State() != core.NodeStateRunning {
		return nil, fmt.Errorf("braid.system node %v is exiting, cannot register actor %v", sys.nodeID, builder.GetID())
	}

	sys.Lock()
	if _, ok := sys.actoridmap[builder.GetID()]; ok {
		sys.Unlock()
		return nil, core.ErrActorRegisterRepeat
	}
	sys.Unlock()

	if builder.GetGlobalQuantityLimit() != 0 {

		if builder.GetNodeUnique() {
			for _, v := range sys.actoridmap {
				if v.Type() == builder.GetType() {
					return nil, fmt.Errorf("[barid.system] register unique type actor %v in %v", builder.GetType(), sys.nodeID)
				}
			}
		}

		cnt, err := sys.addressbook.GetActorTypeCount(ctx, builder.GetType())
		if err != nil {
			return nil, fmt.Errorf("[barid.system] get type count err %v", err)
		}
		if int(cnt) >= builder.GetGlobalQuantityLimit() {
			return nil, fmt.Errorf("braid.system actor %v global quantity limit current count %v", builder.GetType(), cnt)
		}
	}

	// Register first, then build
	err := sys.addressbook.Register(ctx, builder.GetType(), builder.GetID(), builder.GetWeight())
	if err != nil {
		return nil, err
	}

	// Instantiate actor
	var actor core.IActor
	if builder.GetConstructor() != nil {
		actor = builder.GetConstructor()(builder)
		actor.Init(ctx)
	} else {
		panic(fmt.Errorf("braid.system actor %v register err, constructor is nil", builder.GetType()))
	}

	sys.Lock()
	sys.actoridmap[builder.GetID()] = actor
	sys.Unlock()

	log.InfoF("braid.system node %v register %v %v succ", sys.addressbook.NodeID, builder.GetType(), builder.GetID())
	return actor, nil
}

func (sys *NormalSystem) Unregister(id, ty string) error {
	// First, check if the actor exists and get it
	log.InfoF("braid.system unregister actor id %v node %v ty %v", id, sys.addressbook.NodeID, ty)

	sys.RLock()
	actor, exists := sys.actoridmap[id]
	sys.RUnlock()

	if exists {
		// Call Exit on the actor
		actor.Exit()

		// Remove the actor from the map
		sys.Lock()
		delete(sys.actoridmap, id)
		sys.Unlock()
	}

	// Unregister from the address book
	ac := sys.factory.Get(ty)
	if ac == nil {
		return fmt.Errorf("braid.system unregister actor id %v unknown type %v", id, ty)
	}

	err := sys.addressbook.Unregister(context.TODO(), id, sys.factory.Get(ty).Weight)
	if err != nil {
		// Log the error, but don't return it as the actor has already been removed locally
		log.WarnF("braid.system unregister actor id %s failed from address book err: %v", id, err)
	}

	log.InfoF("braid.system unregister actor id %s successfully", id)

	return nil
}

func (sys *NormalSystem) Actors() []core.IActor {
	actors := []core.IActor{}
	for _, v := range sys.actoridmap {
		actors = append(actors, v)
	}
	return actors
}

func (sys *NormalSystem) Call(idOrSymbol, actorType, event string, mw *msg.Wrapper) error {
	// Set message header information
	mw.Req.Header.Event = event
	mw.Req.Header.TargetActorID = idOrSymbol
	mw.Req.Header.TargetActorType = actorType

	var info core.AddressInfo
	var actor core.IActor
	var err error

	if sys.trac != nil {
		span, err := sys.trac.GetSpan(span.SystemCall)
		if err == nil {
			mw.Ctx = span.Begin(mw.Ctx)

			span.SetTag("orgActor", mw.Req.Header.OrgActorType)
			span.SetTag("tarActor", actorType)
			span.SetTag("event", event)
			span.SetTag("method", "call")
			span.SetTag("id", idOrSymbol)

			defer span.End(mw.Ctx)
		}
	}

	if idOrSymbol == "" {
		return fmt.Errorf("braid.system call unknown target id")
	}

	switch idOrSymbol {
	case def.SymbolWildcard:
		info, err = sys.addressbook.GetWildcardActor(mw.Ctx, sys.nodeID, actorType)
		// Check if the wildcard actor is local
		sys.RLock()
		actor, ok := sys.actoridmap[info.ActorId]
		sys.RUnlock()
		if ok {
			return sys.localCall(actor, mw)
		}
	case def.SymbolLocalFirst:
		actor, info, err = sys.findLocalOrWildcardActor(mw.Ctx, actorType)
		if err != nil {
			return err
		}
		if actor != nil {
			// Local call
			return sys.localCall(actor, mw)
		}
	default:
		// First, check if it's a local call
		sys.RLock()
		actorp, ok := sys.actoridmap[idOrSymbol]
		sys.RUnlock()

		if ok {
			return sys.localCall(actorp, mw)
		}

		// If not local, get from addressbook
		info, err = sys.addressbook.GetByID(mw.Ctx, idOrSymbol)
		log.InfoF("braid.system id call %v is not local, get from addressbook ip %v port %v err %v", idOrSymbol, info.Ip, info.Port, err)
	}

	if err != nil {
		return fmt.Errorf("braid.system call id %v ty %v err %w", idOrSymbol, actorType, err)
	}

	if info.Ip == sys.nodeIP && info.Port == sys.nodePort {
		if err := sys.addressbook.Unregister(mw.Ctx, info.ActorId, sys.factory.Get(actorType).Weight); err != nil {
			log.WarnF("braid.system unregister stale actor record err actorTy %v actorID %v err %v", actorType, info.ActorId, err)
		}
		log.WarnF("braid.system found inconsistent actor record actorTy %v actorID %v call ev %v, cleaned up", actorType, info.ActorId, event)

		return ErrSelfCall
	}

	// At this point, we know it's a remote call
	return sys.handleRemoteCall(mw.Ctx, info, mw)
}

func (sys *NormalSystem) findLocalOrWildcardActor(ctx context.Context, ty string) (core.IActor, core.AddressInfo, error) {
	sys.RLock()

	for id, actor := range sys.actoridmap {
		if actor.Type() == ty {
			sys.RUnlock()
			return actor, core.AddressInfo{ActorId: id, ActorTy: ty}, nil
		}
	}
	sys.RUnlock()

	// If not found locally, use GetWildcardActor to perform a random search across the cluster
	info, err := sys.addressbook.GetWildcardActor(ctx, sys.nodeID, ty)
	return nil, info, err
}

func (sys *NormalSystem) localCall(actorp core.IActor, mw *msg.Wrapper) error {

	wg := mw.GetWg()
	if wg == nil {
		return actorp.Received(mw)
	}

	root := wg.Count() == 0
	if root {
		log.DebugF("braid.system local call root event %v id %v", mw.Req.Header.Event, mw.Req.Header.TargetActorID)
		mw.Done = make(chan struct{})
		ready := make(chan struct{})
		go func() {
			<-ready // Wait for Received to complete

			waitCh := make(chan struct{})
			go func() {
				wg.Wait()
				close(waitCh)
			}()

			select {
			case <-waitCh:
				// 正常完成
			case <-time.After(sys.callTimeout):
				log.WarnF("braid.system wait timeout for event %v id %v, remaining tasks: %d",
					mw.Req.Header.Event, mw.Req.Header.TargetActorID, wg.Count())
				if mw.Err == nil {
					mw.Err = fmt.Errorf("braid.system wait timeout, some tasks did not complete")
				}
			}

			close(mw.Done)
		}()

		if err := actorp.Received(mw); err != nil {
			close(ready) // Ensure the ready channel is closed even in case of an error
			return err
		}
		close(ready) // Notify the goroutine that Received has completed

		select {
		case <-mw.Done:
			return nil
		case <-mw.Ctx.Done():
			timeoutErr := fmt.Errorf("braid actor %v message %v processing timed out",
				mw.Req.Header.TargetActorID, mw.Req.Header.Event)
			if mw.Err != nil {
				timeoutErr = fmt.Errorf("%w: %v", mw.Err, timeoutErr)
			}
			mw.Err = timeoutErr
			return timeoutErr
		}
	} else {
		log.DebugF("braid.system local call received event %v id %v", mw.Req.Header.Event, mw.Req.Header.TargetActorID)
		return actorp.Received(mw)
	}
}

func (sys *NormalSystem) handleRemoteCall(ctx context.Context, addrinfo core.AddressInfo, mw *msg.Wrapper) error {
	res := &router.RouteRes{}
	err := sys.client.CallWait(ctx,
		fmt.Sprintf("%s:%d", addrinfo.Ip, addrinfo.Port),
		"/router.Acceptor/routing",
		&router.RouteReq{Msg: mw.Req},
		res)

	if err != nil {
		// Translate the remote lifecycle errors into the same sentinel errors
		// a local caller sees, so callers can tell "the node is exiting" or
		// "the node aborted the call at its drain deadline" apart from a plain
		// connection failure. gRPC does not carry Go error identity across the
		// wire, so the sentinel is recovered from the status message.
		if st, ok := status.FromError(err); ok {
			switch {
			case strings.Contains(st.Message(), core.ErrNodeExiting.Error()):
				return fmt.Errorf("%w: %v", core.ErrNodeExiting, err)
			case errors.Is(err, core.ErrNodeDrainTimeout) || strings.Contains(st.Message(), core.ErrNodeDrainTimeout.Error()):
				return fmt.Errorf("%w: %v", core.ErrNodeDrainTimeout, err)
			case strings.Contains(st.Message(), core.ErrActorClosed.Error()):
				return fmt.Errorf("%w: %v", core.ErrActorClosed, err)
			}
		}
		return err
	}

	mw.Res = res.Msg
	return nil
}

func (sys *NormalSystem) Send(idOrSymbol, actorType, event string, mw *msg.Wrapper) error {
	// Set message header information
	mw.Req.Header.Event = event
	mw.Req.Header.TargetActorID = idOrSymbol
	mw.Req.Header.TargetActorType = actorType

	var info core.AddressInfo
	var actor core.IActor
	var err error

	if sys.trac != nil {
		span, err := sys.trac.GetSpan(span.SystemCall)
		if err == nil {
			mw.Ctx = span.Begin(mw.Ctx)

			span.SetTag("orgActor", mw.Req.Header.OrgActorType)
			span.SetTag("tarActor", actorType)
			span.SetTag("event", event)
			span.SetTag("method", "send")
			span.SetTag("id", idOrSymbol)

			defer span.End(mw.Ctx)
		}
	}

	if idOrSymbol == "" {
		return fmt.Errorf("braid.system send unknown target id")
	}

	switch idOrSymbol {
	case def.SymbolWildcard:
		info, err = sys.addressbook.GetWildcardActor(mw.Ctx, sys.nodeID, actorType)
		// Check if the wildcard actor is local
		sys.RLock()
		actor, ok := sys.actoridmap[info.ActorId]
		sys.RUnlock()
		if ok {
			return actor.Received(mw)
		}
	case def.SymbolLocalFirst:
		actor, info, err = sys.findLocalOrWildcardActor(mw.Ctx, actorType)
		if err != nil {
			return err
		}
		if actor != nil {
			return actor.Received(mw)
		}
	default:
		// First, check if it's a local call
		sys.RLock()
		actorp, ok := sys.actoridmap[idOrSymbol]
		sys.RUnlock()

		if ok {
			return actorp.Received(mw)
		}

		// If not local, get from addressbook
		info, err = sys.addressbook.GetByID(mw.Ctx, idOrSymbol)
	}

	if err != nil {
		return fmt.Errorf("braid.system send id %v ty %v err %w", idOrSymbol, actorType, err)
	}

	if info.Ip == sys.nodeIP && info.Port == sys.nodePort {
		if err := sys.addressbook.Unregister(mw.Ctx, info.ActorId, sys.factory.Get(actorType).Weight); err != nil {
			log.WarnF("braid.system unregister stale actor record err actorTy %v actorID %v err %v", actorType, info.ActorId, err)
		}
		log.WarnF("braid.system found inconsistent actor record actorTy %v actorID %v call ev %v, cleaned up", actorType, info.ActorId, event)
		return ErrSelfCall
	}

	return sys.handleRemoteSend(info, mw)
}

func (sys *NormalSystem) handleRemoteSend(info core.AddressInfo, mw *msg.Wrapper) error {
	return sys.client.Call(mw.Ctx,
		fmt.Sprintf("%s:%d", info.Ip, info.Port),
		"/router.Acceptor/routing",
		&router.RouteReq{Msg: mw.Req},
		nil) // We don't need the response for Send
}

func (sys *NormalSystem) Pub(topic string, event string, body []byte) error {
	return sys.ps.GetTopic(topic).Pub(context.TODO(), event, body)
}

func (sys *NormalSystem) Sub(topic string, channel string, opts ...pubsub.TopicOption) (*pubsub.Channel, error) {
	return sys.ps.GetOrCreateTopic(topic).Sub(context.TODO(), channel)
}

func (sys *NormalSystem) FindActor(ctx context.Context, id string) (core.IActor, error) {
	sys.RLock()
	defer sys.RUnlock()

	if _, ok := sys.actoridmap[id]; ok {
		actorp := sys.actoridmap[id]
		return actorp, nil
	}

	return nil, fmt.Errorf("braid.system find actor %v err", id)
}

// State returns the current shutdown lifecycle state.
func (sys *NormalSystem) State() core.NodeState {
	return core.NodeState(atomic.LoadInt32(&sys.state))
}

// Status returns a consistent snapshot of the shutdown lifecycle.
func (sys *NormalSystem) Status() core.NodeStatus {
	return core.NodeStatus{
		State:                   core.NodeState(atomic.LoadInt32(&sys.state)),
		InFlight:                int(atomic.LoadInt32(&sys.inFlightCnt)),
		DrainTimedOut:           atomic.LoadInt32(&sys.drainTimedOut) == 1,
		AddressBookCleanPending: atomic.LoadInt32(&sys.cleanupPending) == 1,
	}
}

// Route accepts a remote routing request. Requests that arrive while the node
// is running are counted as in-flight and allowed to complete. Requests that
// arrive after the node entered the exiting state fail with ErrNodeExiting.
// Requests still running when the drain window expires fail with
// ErrNodeDrainTimeout.
func (sys *NormalSystem) Route(ctx context.Context, mw *msg.Wrapper) (*msg.Wrapper, error) {

	sys.lifecycleMu.Lock()
	if core.NodeState(atomic.LoadInt32(&sys.state)) != core.NodeStateRunning {
		sys.lifecycleMu.Unlock()
		log.WarnF("braid.system node %v is exiting, reject remote routing event %v id %v",
			sys.nodeID, mw.Req.GetHeader().GetEvent(), mw.Req.GetHeader().GetTargetActorID())
		return nil, core.ErrNodeExiting
	}
	// Register as in-flight while still holding lifecycleMu: the transition to
	// the exiting state also takes lifecycleMu, so a request can never slip
	// between "the state is running" and "the request is counted".
	sys.inFlight.Add(1)
	atomic.AddInt32(&sys.inFlightCnt, 1)
	sys.lifecycleMu.Unlock()

	callDone := make(chan error, 1)
	go func() {
		callDone <- sys.Call(
			mw.Req.Header.TargetActorID,
			mw.Req.Header.TargetActorType,
			mw.Req.Header.Event, mw)
	}()

	var err error
	select {
	case err = <-callDone:
	case <-sys.drainSignal:
		// The drain window expired; the caller must not be left hanging even
		// though the underlying local call may still be running.
		err = core.ErrNodeDrainTimeout
	}

	atomic.AddInt32(&sys.inFlightCnt, -1)
	sys.inFlight.Done()

	return mw, err
}

// signalDrain aborts in-flight remote calls that outlived the drain window.
func (sys *NormalSystem) signalDrain() {
	sys.drainSignalOnce.Do(func() {
		close(sys.drainSignal)
	})
}

// CleanupAddressBook removes this node's address book records. It retries on
// failure and records whether a retry is still pending, so a failed cleanup is
// observable and can be re-run instead of silently leaving stale records.
func (sys *NormalSystem) CleanupAddressBook(ctx context.Context) error {
	const attempts = 3
	var lastErr error

	for i := 0; i < attempts; i++ {
		if err := sys.addressbook.Clear(ctx); err == nil {
			atomic.StoreInt32(&sys.cleanupPending, 0)
			if i > 0 {
				log.InfoF("braid.system node %v addressbook cleanup succeeded after %d attempts", sys.nodeID, i+1)
			}
			return nil
		} else {
			lastErr = err
			log.WarnF("braid.system node %v addressbook cleanup attempt %d/%d failed: %v", sys.nodeID, i+1, attempts, err)
		}

		if i < attempts-1 {
			select {
			case <-ctx.Done():
				i = attempts
			case <-time.After(200 * time.Millisecond):
			}
		}
	}

	atomic.StoreInt32(&sys.cleanupPending, 1)
	log.ErrorF("braid.system node %v addressbook cleanup failed, records may be stale, call CleanupAddressBook to retry: %v", sys.nodeID, lastErr)
	return lastErr
}

// Exit initiates a graceful shutdown. It is idempotent; concurrent callers
// observe the same shutdown and their wait group completes only after it
// finished.
func (sys *NormalSystem) Exit(wait *sync.WaitGroup) {
	sys.shutdownOnce.Do(func() {
		go sys.runShutdown()
	})

	if wait != nil {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-sys.shutdownComplete
		}()
	}
}

// runShutdown executes the ordered graceful shutdown sequence:
//
//  1. enter the exiting state (new remote routing is rejected, in-flight calls
//     keep running);
//  2. drain in-flight calls inside the drain window, aborting the survivors
//     with ErrNodeDrainTimeout once the window expires;
//  3. stop the listener (only after the drain finished);
//  4. exit the local actors;
//  5. remove the node's address book records.
func (sys *NormalSystem) runShutdown() {
	defer close(sys.shutdownComplete)

	log.InfoF("braid.system node %v begin graceful shutdown state %v in-flight %d drain timeout %v",
		sys.nodeID, sys.State(), atomic.LoadInt32(&sys.inFlightCnt), sys.drainTimeout)

	// 1. Enter the exiting state. Holding lifecycleMu guarantees that no new
	// remote request can be counted as in-flight from this point on.
	sys.lifecycleMu.Lock()
	atomic.StoreInt32(&sys.state, int32(core.NodeStateExiting))
	sys.lifecycleMu.Unlock()

	log.InfoF("braid.system node %v entered exiting state, in-flight %d", sys.nodeID, atomic.LoadInt32(&sys.inFlightCnt))

	// 2. Drain in-flight calls, bounded by the drain window.
	drained := make(chan struct{})
	go func() {
		sys.inFlight.Wait()
		close(drained)
	}()

	select {
	case <-drained:
		log.InfoF("braid.system node %v drain complete, all in-flight calls finished", sys.nodeID)
	case <-time.After(sys.drainTimeout):
		atomic.StoreInt32(&sys.drainTimedOut, 1)
		log.WarnF("braid.system node %v drain timeout after %v with %d in-flight calls remaining, aborting them",
			sys.nodeID, sys.drainTimeout, atomic.LoadInt32(&sys.inFlightCnt))
		sys.signalDrain()

		// Give the in-flight handlers a bounded grace period to observe the
		// abort signal and reply to their callers.
		select {
		case <-drained:
		case <-time.After(2 * time.Second):
			log.WarnF("braid.system node %v %d in-flight calls did not acknowledge drain abort",
				sys.nodeID, atomic.LoadInt32(&sys.inFlightCnt))
		}
	}

	// 3. Exit local actors. After the drain timed out a handler may still be
	// running; bound the wait so the node still finishes its cleanup and exits.
	actorExitTimeout := time.Duration(0)
	if atomic.LoadInt32(&sys.drainTimedOut) == 1 {
		// Bound the grace period to the drain budget so a handler that ignores
		// the abort cannot keep the node from cleaning up and exiting.
		actorExitTimeout = sys.drainTimeout
		if actorExitTimeout > 2*time.Second {
			actorExitTimeout = 2 * time.Second
		}
	}
	actors := sys.Actors()
	var actorWg sync.WaitGroup
	for _, actor := range actors {
		actorWg.Add(1)
		go func(a core.IActor) {
			defer actorWg.Done()
			if actorExitTimeout > 0 {
				if !a.ExitWithTimeout(actorExitTimeout) {
					log.WarnF("braid.system actor %v did not drain within the shutdown grace period", a.ID())
				}
			} else {
				a.Exit()
			}
			log.InfoF("braid.system actor exit %v", a.ID())
		}(actor)
	}
	actorWg.Wait()

	// 4. Remove address book records only after the actors and in-flight calls
	// are gone. The listener stays up until this point so a caller that already
	// resolved this node's address still gets a definite ErrNodeExiting instead
	// of a bare connection error while the record is being removed.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sys.CleanupAddressBook(ctx); err != nil {
		log.WarnF("braid.system node %v addressbook cleanup pending: %v", sys.nodeID, err)
	} else {
		log.InfoF("braid.system addressbook exit")
	}

	// 5. Stop the listener last: from here on the node is no longer reachable,
	// and it has already disappeared from the address book.
	if sys.nodePort != 0 && sys.acceptor != nil {
		sys.acceptor.Exit()
		log.InfoF("braid.system acceptor exit")
	}

	atomic.StoreInt32(&sys.state, int32(core.NodeStateExited))
	log.InfoF("braid.system node %v graceful shutdown complete", sys.nodeID)
}
