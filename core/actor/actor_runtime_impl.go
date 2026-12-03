package actor

import (
	"context"
	"fmt"
	"reflect"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pojol/braid/core"
	"github.com/pojol/braid/core/node"
	"github.com/pojol/braid/lib/log"
	"github.com/pojol/braid/lib/mpsc"
	"github.com/pojol/braid/lib/pubsub"
	"github.com/pojol/braid/router/msg"
)

type RecoveryFunc func(interface{})
type EventHandler func(*msg.Wrapper) error

type systemKey struct{}
type actorKey struct{}

type Runtime struct {
	Id           string
	Ty           string
	Sys          core.ISystem
	q            *mpsc.Queue
	reenterQueue *mpsc.Queue
	closed       int32
	closeCh      chan struct{}
	shutdownCh   chan struct{}
	chains       map[string]core.IChain
	recovery     RecoveryFunc

	// acceptMu serializes message acceptance against the closed-state
	// transition. A message is only added to the queue (and to the caller's
	// wait group) while the actor is still accepting; once the actor stops
	// accepting, every subsequent message is rejected without touching the
	// wait group, so a caller can never be left waiting on a message that will
	// never be processed.
	acceptMu sync.Mutex

	// active counts messages currently being executed by the update loop, so
	// the shutdown check can wait for handlers that were already popped off
	// the queue.
	active int32

	exitOnce   sync.Once
	finishOnce sync.Once
	// checkCloseOnce starts the drain watcher exactly once, no matter whether
	// the shutdown signal is observed by the update loop or by ExitWithTimeout.
	checkCloseOnce sync.Once

	timers    map[core.ITimer]struct{}
	timerChan chan core.ITimer
	//timerWg   sync.WaitGroup // 用于等待所有 timer goroutine 退出

	actorCtx *actorContext
}

func (a *Runtime) Type() string {
	return a.Ty
}

func (a *Runtime) ID() string {
	return a.Id
}

func (a *Runtime) Init(ctx context.Context) {
	a.q = mpsc.New()
	a.reenterQueue = mpsc.New()
	atomic.StoreInt32(&a.closed, 0) // 初始化closed状态为0（未关闭）
	a.closeCh = make(chan struct{})
	a.shutdownCh = make(chan struct{})
	a.chains = make(map[string]core.IChain)
	a.recovery = defaultRecovery
	a.actorCtx = &actorContext{
		ctx: ctx,
	}

	a.actorCtx.ctx = context.WithValue(a.actorCtx.ctx, systemKey{}, a.Sys)
	a.actorCtx.ctx = context.WithValue(a.actorCtx.ctx, actorKey{}, a)

	a.timers = make(map[core.ITimer]struct{})
	a.timerChan = make(chan core.ITimer, 1024)

	go a.update()
}

func defaultRecovery(r interface{}) {
	log.WarnF("[braid.actor] Recovered from panic: %v\nStack trace:\n%s\n", r, debug.Stack())
}

func (a *Runtime) Context() core.ActorContext {
	return a.actorCtx
}

func (a *Runtime) OnEvent(ev string, chainFunc func(ctx core.ActorContext) core.IChain) error {
	if _, exists := a.chains[ev]; exists {
		return fmt.Errorf("actor: repeat register event %v", ev)
	}
	a.chains[ev] = chainFunc(a.actorCtx)
	return nil
}

// OnTimer register timer
//
//	dueTime: Delay time before starting the timer (in milliseconds). If 0, starts immediately
//	interval: Time interval between executions (in milliseconds). If 0, executes only once
//	f: Callback function
//	args: Arguments for the callback function
func (a *Runtime) OnTimer(dueTime int64, interval int64, f func(interface{}) error, args interface{}) core.ITimer {
	info := NewTimerInfo(
		time.Duration(dueTime)*time.Millisecond,
		time.Duration(interval)*time.Millisecond,
		f, args)

	a.timers[info] = struct{}{}
	//a.timerWg.Add(1)

	go func() {
		//defer a.timerWg.Done()

		// 如果 dueTime 大于 0，使用 dueTime 进行第一次触发
		if info.dueTime > 0 {
			<-time.After(info.dueTime)
			a.timerChan <- info
		}

		// interval == 0 means "run once": there is nothing to tick, so do not
		// construct a zero-interval ticker (which panics).
		if info.interval <= 0 {
			if info.dueTime == 0 {
				a.timerChan <- info
			}
			return
		}

		info.ticker = time.NewTicker(info.interval)

		for {
			select {
			case <-info.ticker.C:
				a.timerChan <- info
			case <-a.shutdownCh:
				return
			}
		}
	}()

	return info
}

func (a *Runtime) CancelTimer(t core.ITimer) {
	if t == nil {
		return
	}

	log.InfoF("[braid.timer] %v timer cancel", a.Id)

	t.Stop()
	delete(a.timers, t)
}

// Sub subscribes to a message
//
//	If this is the first subscription to this topic, opts will take effect (you can set some options for the topic, such as ttl)
//	topic: A subject that contains a group of channels (e.g., if topic = offline messages, channel = actorId, then each actor can get its own offline messages in this topic)
//	channel: Represents different categories within a topic
//	callback: Callback function for successful subscription
func (a *Runtime) Sub(topic string, channel string, callback func(ctx core.ActorContext) core.IChain, opts ...pubsub.TopicOption) error {

	ch, err := a.Sys.Sub(topic, channel, opts...)
	if err != nil {
		return fmt.Errorf("failed to subscribe to topic %s: %w", topic, err)
	}

	ch.Arrived(a.q)

	a.OnEvent(channel, callback)

	return nil
}

func (a *Runtime) Call(idOrSymbol, actorType, event string, mw *msg.Wrapper) error {

	if mw.Req.Header.OrgActorID == "" { // Only record the original sender
		mw.Req.Header.OrgActorID = a.Id
		mw.Req.Header.OrgActorType = a.Ty
	}

	// Updated to the latest value on each call
	mw.Req.Header.PrevActorType = a.Ty

	return a.Sys.Call(idOrSymbol, actorType, event, mw)
}

func (a *Runtime) Received(mw *msg.Wrapper) error {

	if mw.Req.Header.OrgActorID != "" {
		if mw.Req.Header.OrgActorID == a.Id {
			return node.ErrSelfCall
		}
	}

	// Acceptance and the transition to "not accepting" are serialized: either
	// the message is queued and counted, or it is rejected and the caller's
	// wait group is left untouched. There is no window where a message is
	// counted but never processed.
	a.acceptMu.Lock()
	if atomic.LoadInt32(&a.closed) != 0 {
		a.acceptMu.Unlock()
		// Actor已关闭，不处理消息，也不增加计数器
		log.WarnF("actor %v is closed, message %v will be ignored", a.Id, mw.Req.Header.Event)
		return fmt.Errorf("%w: actor %v", core.ErrActorClosed, a.Id)
	}

	if wg := mw.GetWg(); wg != nil {
		wg.Add(1)
	}
	a.q.Push(mw)
	a.acceptMu.Unlock()

	return nil
}

func (a *Runtime) ReenterCall(idOrSymbol, actorType, event string, rmw *msg.Wrapper) core.IFuture {
	if rmw.Req.Header.OrgActorID == "" {
		rmw.Req.Header.OrgActorID = a.Id
		rmw.Req.Header.OrgActorType = a.Ty
	}
	rmw.Req.Header.PrevActorType = a.Ty

	reenterFuture := NewFuture()
	callFuture := NewFuture()

	deadline, ok := rmw.Ctx.Deadline()
	var timeout time.Duration
	if ok {
		timeout = time.Until(deadline)
	} else {
		timeout = 30 * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)

	go func() {
		select {
		case <-rmw.Ctx.Done():
			log.WarnF("[ReenterCall] Context canceled: %v", rmw.Ctx.Err())
			cancel()

			errWrapper := &msg.Wrapper{
				Ctx: rmw.Ctx,
				Err: rmw.Ctx.Err(),
			}

			reenterFuture.Complete(errWrapper)
		case <-callFuture.done:
		}
	}()

	go func() {
		defer cancel()
		log.InfoF("[ReenterCall] Starting call to %s.%s", actorType, event)

		swappedWrapper := msg.Swap(rmw)
		//swappedWrapper.Ctx = ctx

		err := a.Sys.Call(idOrSymbol, actorType, event, swappedWrapper)
		if err != nil {
			callFuture.Complete(&msg.Wrapper{
				Ctx: ctx,
				Err: err,
			})
			return
		}

		callFuture.Complete(swappedWrapper)
	}()

	// 设置回调，将处理放入重入队列
	callFuture.Then(func(ret *msg.Wrapper) {

		reenterMsg := &reenterMessage{
			action: func(mw *msg.Wrapper) error {

				defer func() {
					if r := recover(); r != nil {
						log.ErrorF("panic in ReenterCall: %v", r)
						rmw.Err = fmt.Errorf("panic in ReenterCall: %v", r)
						reenterFuture.Complete(rmw)
					}
				}()

				if mw.Err != nil {
					rmw.Err = mw.Err
					reenterFuture.Complete(rmw)
					return mw.Err
				}

				rmw.Res = mw.Res
				reenterFuture.Complete(rmw)
				return nil
			},
			msg: ret,
		}

		a.reenterQueue.Push(reenterMsg)
	})

	return reenterFuture
}

func (a *Runtime) update() {
	// Local copy that is nilled out once the shutdown signal has been observed,
	// so the closed channel does not make select spin.
	shutdownCh := a.shutdownCh

	for {
		select {
		case timerInfo := <-a.timerChan:
			if atomic.LoadInt32(&a.closed) != 0 {
				continue
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						a.recovery(r)
					}
				}()

				if err := timerInfo.Execute(); err != nil {
					log.WarnF("actor %v timer callback error: %v", a.Id, err)
				}
			}()
		case <-a.q.C:
			// Count the message as active before removing it from the queue:
			// otherwise there is a window where it is neither queued nor
			// active, and the drain watcher could conclude the actor is idle
			// while a handler is about to run.
			atomic.AddInt32(&a.active, 1)

			msgInterface := a.q.Pop()
			if msgInterface == nil {
				atomic.AddInt32(&a.active, -1)
				continue
			}

			mw, ok := msgInterface.(*msg.Wrapper)
			if !ok {
				log.WarnF("actor %v received non-Message type %v", a.Id, reflect.TypeOf(msgInterface))
				atomic.AddInt32(&a.active, -1)
				continue
			}

			func() {
				defer func() {
					if r := recover(); r != nil {
						a.recovery(r)
					}

					if wg := mw.GetWg(); wg != nil {
						wg.Done()
					}
					atomic.AddInt32(&a.active, -1)
				}()

				if chain, ok := a.chains[mw.Req.Header.Event]; ok {
					err := chain.Execute(mw)
					if err != nil {
						log.WarnF("actor %v event %v execute err %v", a.Id, mw.Req.Header.Event, err)
					}
				} else {
					log.WarnF("actor %v No handlers for message type: %s", a.Id, mw.Req.Header.Event)
				}
			}()

		case <-a.reenterQueue.C:
			reenterMsgInterface := a.reenterQueue.Pop()
			if reenterMsg, ok := reenterMsgInterface.(*reenterMessage); ok {
				reenterMsg.action(reenterMsg.msg.(*msg.Wrapper))
			}

		case <-shutdownCh:
			// Stop accepting new messages atomically with the state flip, so
			// any message either got accepted before this point (and will be
			// drained) or is rejected and never counted.
			a.stopAccepting()
			a.checkCloseOnce.Do(func() { go a.checkClose() })
			shutdownCh = nil // no longer select on a closed channel
		case <-a.closeCh:
			log.DebugF("[braid.actor] %s exiting closed", a.Id)
			// This goroutine is the only queue consumer, so it must give back
			// the wait count for any message abandoned by a forced close: such
			// a message was accepted (the caller's wait count was incremented)
			// but will never be executed, and without the Done the caller would
			// block forever. On a normal drain the queue is already empty.
			a.drainAbandoned()
			return
		}
	}
}

// drainAbandoned releases the wait count of messages still queued when the
// actor stops for good.
func (a *Runtime) drainAbandoned() {
	for {
		queued := a.q.Pop()
		if queued == nil {
			return
		}
		mw, ok := queued.(*msg.Wrapper)
		if !ok {
			continue
		}
		if mw.Err == nil {
			mw.Err = fmt.Errorf("%w: actor %v forced closed before processing event %v", core.ErrActorClosed, a.Id, mw.Req.Header.Event)
		}
		if wg := mw.GetWg(); wg != nil {
			wg.Done()
		}
	}
}

func (a *Runtime) Exit() {
	// Backward-compatible unbounded exit: wait for the queue to drain, bounded
	// only by the runtime's own force-close timer.
	a.exitWithTimeout(0)
}

// stopAccepting atomically flips the actor from accepting to not-accepting.
// Because it does not need the update loop to observe shutdownCh, it works
// even while a message handler is executing for a long time.
func (a *Runtime) stopAccepting() {
	a.acceptMu.Lock()
	if atomic.CompareAndSwapInt32(&a.closed, 0, 1) {
		log.DebugF("[braid.actor] %s stopped accepting messages", a.Id)
		a.checkCloseOnce.Do(func() { go a.checkClose() })
	}
	a.acceptMu.Unlock()
}

// checkClose waits for the queue to empty and then closes closeCh, unblocking
// the update loop. Empty checks and the final transition are done under
// acceptMu so a message accepted concurrently cannot be missed.
func (a *Runtime) checkClose() {
	timeout := time.After(10 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		a.acceptMu.Lock()
		empty := a.q.Empty() && a.reenterQueue.Empty() && atomic.LoadInt32(&a.active) == 0
		a.acceptMu.Unlock()

		if empty {
			break
		}

		select {
		case <-timeout:
			log.WarnF("[braid.actor] %s force close due to timeout waiting for queue to empty remaining %v", a.Id, a.q.Count())
			goto ForceClose
		case <-ticker.C:
			continue
		}
	}

ForceClose:
	if atomic.CompareAndSwapInt32(&a.closed, 1, 2) {
		log.InfoF("[braid.actor] %s closing channel", a.Id)
		close(a.closeCh)
	}
}

// ExitWithTimeout stops accepting new messages and waits at most timeout for
// the queue to drain. It returns false if handlers were still running when the
// timeout expired; the actor has already stopped accepting messages either way,
// so it is logically exited even if a handler keeps running in the background.
func (a *Runtime) ExitWithTimeout(timeout time.Duration) bool {
	return a.exitWithTimeout(timeout)
}

func (a *Runtime) exitWithTimeout(timeout time.Duration) bool {
	log.DebugF("[braid.actor] %s exiting state %v remaining msg %v", a.Id, atomic.LoadInt32(&a.closed), a.q.Count())

	// Flip to "not accepting" synchronously. The update loop may be busy
	// running a long handler and unable to observe shutdownCh, but new
	// messages must already be rejected.
	a.stopAccepting()

	a.exitOnce.Do(func() {
		close(a.shutdownCh) // 发送关闭信号
	})

	drained := true
	if timeout > 0 {
		select {
		case <-a.closeCh:
		case <-time.After(timeout):
			drained = false
			log.WarnF("[braid.actor] %s exit timeout after %v, %d messages still queued; handler continues in background",
				a.Id, timeout, a.q.Count())
		}
	} else {
		<-a.closeCh // 等待所有消息处理完毕
	}

	a.finishOnce.Do(func() {
		for t := range a.timers {
			a.CancelTimer(t)
		}
		//a.timerWg.Wait()
	})

	if drained {
		log.InfoF("[braid.actor] %s has exited", a.Id)
	} else {
		log.InfoF("[braid.actor] %s stopped accepting messages", a.Id)
	}

	return drained
}
