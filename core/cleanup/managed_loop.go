package cleanup

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultRoundTimeout bounds a single cleanup round when LoopConfig.RoundTimeout
// is not set. It matches the historical RunLoop timeout.
const DefaultRoundTimeout = 30 * time.Second

// DefaultInterval is used when LoopConfig.Interval is zero or negative.
const DefaultInterval = time.Minute

// LoopConfig configures a managed cleanup loop.
type LoopConfig struct {
	// Name is used in round reports and log messages.
	Name string
	// Interval is the delay between rounds. The first round runs only after
	// one interval, matching the historical RunLoop behavior.
	Interval time.Duration
	// RoundTimeout bounds each round's context. Zero or negative uses
	// DefaultRoundTimeout.
	RoundTimeout time.Duration
	// Observer receives every round report. May be nil.
	Observer RoundObserver
}

// Loop runs a cleanup Task on a fixed interval and coordinates shutdown.
//
// Rounds are executed synchronously by the loop goroutine and serialized by an
// embedded Guard, so tick rounds and manual Trigger calls can never overlap.
// Stop signals the loop, cancels the context of a round in flight, and waits
// for the loop to exit (the active round included) or for the caller's context
// to expire.
type Loop struct {
	cfg   LoopConfig
	task  Task
	guard *Guard

	stopCh    chan struct{}
	doneCh    chan struct{}
	stopOnce  sync.Once
	doneOnce  sync.Once
	startOnce sync.Once
	started   atomic.Bool

	cancelRoot context.CancelFunc
}

// NewLoop creates a Loop. It does not start any goroutine; call Start.
func NewLoop(cfg LoopConfig, task Task) *Loop {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.RoundTimeout <= 0 {
		cfg.RoundTimeout = DefaultRoundTimeout
	}

	l := &Loop{
		cfg:    cfg,
		task:   task,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	l.guard = NewGuard(cfg.Name, cfg.Observer)
	return l
}

// Guard exposes the single-flight guard so callers can observe or wait for
// rounds that were triggered manually.
func (l *Loop) Guard() *Guard {
	return l.guard
}

// Start launches the tick goroutine. The parent context only governs the loop
// root; Stop is the primary shutdown mechanism. Start is safe to call once;
// repeated calls are ignored.
func (l *Loop) Start(parent context.Context) {
	l.startOnce.Do(func() {
		root, cancel := context.WithCancel(parent)
		l.cancelRoot = cancel
		l.started.Store(true)
		go l.run(root)
	})
}

// Done returns a channel closed once the loop goroutine has exited.
func (l *Loop) Done() <-chan struct{} {
	return l.doneCh
}

// Trigger runs a round immediately through the same single-flight guard used by
// tick rounds. If a round is already running it returns a skipped report without
// executing the task.
func (l *Loop) Trigger(ctx context.Context) RoundReport {
	return l.guard.Run(ctx, l.task)
}

// Stop requests the loop to stop, cancels any round context in flight, and
// waits for the loop to finish. If ctx expires before the loop exits, Stop
// returns ctx.Err() (typically context.DeadlineExceeded); the cancellation has
// already been delivered so a cooperative round aborts. Stop is safe to call
// more than once; only the first call drives shutdown.
func (l *Loop) Stop(ctx context.Context) error {
	l.stopOnce.Do(func() {
		close(l.stopCh)
		if l.cancelRoot != nil {
			l.cancelRoot()
		}
	})

	if !l.started.Load() {
		l.doneOnce.Do(func() { close(l.doneCh) })
		return nil
	}

	select {
	case <-l.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Loop) run(root context.Context) {
	defer l.doneOnce.Do(func() { close(l.doneCh) })

	timer := time.NewTimer(l.cfg.Interval)
	defer timer.Stop()

	for {
		select {
		case <-l.stopCh:
			return
		case <-root.Done():
			return
		case <-timer.C:
			l.runRound(root)
			timer.Reset(l.cfg.Interval)
		}
	}
}

func (l *Loop) runRound(root context.Context) {
	ctx, cancel := context.WithTimeout(root, l.cfg.RoundTimeout)
	defer cancel()

	l.guard.Run(ctx, l.task)
}
