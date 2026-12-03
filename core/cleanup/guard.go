package cleanup

import (
	"context"
	"errors"
	"sync"
	"time"
)

// RoundStatus describes the verified outcome of one cleanup round.
type RoundStatus string

const (
	// RoundCompleted means the task ran to completion with a non-canceled
	// context and returned no error.
	RoundCompleted RoundStatus = "completed"
	// RoundFailed means the task finished with an error. The individual
	// failures are still logged by the task itself.
	RoundFailed RoundStatus = "failed"
	// RoundCanceled means the round was interrupted by shutdown or a deadline
	// before it could finish. Records it did not process must not be reported
	// as cleaned up.
	RoundCanceled RoundStatus = "canceled"
	// RoundSkipped means a trigger arrived while another round for the same
	// job was already running. The trigger did not execute the task again, so
	// the same batch can never be deleted twice by overlapping rounds.
	RoundSkipped RoundStatus = "skipped"
)

// RoundReport is the observable result of a single cleanup round attempt.
type RoundReport struct {
	// Name identifies the cleanup job (usually the owning system name).
	Name string
	// Status is the classified outcome.
	Status RoundStatus
	// StartedAt and FinishedAt bracket the task execution.
	StartedAt  time.Time
	FinishedAt time.Time
	// Duration is how long the task ran. It is zero for skipped rounds.
	Duration time.Duration
	// Err is the task error, or the context error that canceled the round.
	Err error
}

// Complete reports whether the round processed its work to completion. A
// canceled or failed round is never complete.
func (r RoundReport) Complete() bool {
	return r.Status == RoundCompleted
}

// Task is one cleanup round. Tasks must cooperate with context cancellation:
// when the context is canceled (shutdown or round timeout) they should stop
// issuing new work and return the context error so the round is reported as
// canceled rather than completed.
type Task func(ctx context.Context) error

// RoundObserver receives a report for every round attempt, including skipped
// and canceled ones. Implementations must be safe for concurrent use.
type RoundObserver func(RoundReport)

// Guard serializes rounds for one named cleanup job. Every trigger - tick
// driven, manual, or shutdown concurrent - goes through Run, so at most one
// round executes at a time. Overlapping triggers are coalesced into a skipped
// report instead of running the task a second time.
type Guard struct {
	name     string
	observer RoundObserver

	mu      sync.Mutex
	running bool
	active  sync.WaitGroup
}

// NewGuard creates a Guard for the named job. The observer may be nil.
func NewGuard(name string, observer RoundObserver) *Guard {
	return &Guard{name: name, observer: observer}
}

// Name returns the job name.
func (g *Guard) Name() string {
	return g.name
}

// Run executes task unless a round is already in flight. If another round is
// running it returns a RoundSkipped report immediately and never invokes task.
// The returned report is always delivered to the observer.
func (g *Guard) Run(ctx context.Context, task Task) RoundReport {
	g.mu.Lock()
	if g.running {
		g.mu.Unlock()
		report := RoundReport{
			Name:       g.name,
			Status:     RoundSkipped,
			StartedAt:  time.Now(),
			FinishedAt: time.Now(),
		}
		g.notify(report)
		return report
	}
	g.running = true
	g.active.Add(1)
	g.mu.Unlock()

	started := time.Now()
	err := task(ctx)
	finished := time.Now()

	g.mu.Lock()
	g.running = false
	g.mu.Unlock()
	g.active.Done()

	report := RoundReport{
		Name:       g.name,
		Status:     classify(ctx, err),
		StartedAt:  started,
		FinishedAt: finished,
		Duration:   finished.Sub(started),
		Err:        err,
	}
	if report.Status == RoundCanceled && report.Err == nil {
		report.Err = ctx.Err()
	}
	g.notify(report)
	return report
}

// Wait blocks until the currently executing round has finished. If no round
// is running it returns immediately. The context can abort the wait; in that
// case the caller is responsible for cancellation (the loop cancels its round
// context when stopping).
func (g *Guard) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		g.active.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *Guard) notify(report RoundReport) {
	if g.observer != nil {
		g.observer(report)
	}
}

// classify maps a task result and its context to the verified round status.
// Cancellation takes precedence over a nil error: a round whose context was
// canceled must never be reported as completed, even if the task returned
// nil after doing partial work.
func classify(ctx context.Context, err error) RoundStatus {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return RoundCanceled
		}
		return RoundFailed
	}
	if ctx != nil && ctx.Err() != nil {
		return RoundCanceled
	}
	return RoundCompleted
}
