package hosttest

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deepnoodle-ai/workflow"
	"github.com/deepnoodle-ai/workflow/internal/require"
)

// twoSteps dispatches a then b, so a settled a leaves b held in the outbox.
const twoSteps = `{"steps": [
  {"name": "a", "action": "x", "next": ["b"]},
  {"name": "b", "action": "x"}]}`

// TestPausedRunSurvivesReopen: Pause and Resume are durable. A second store
// opened on the same database, as a restarted process would, reads the
// paused status and its reason, still refuses the held step, and after a
// Resume there drives the run to completion.
func testPausedRunSurvivesReopen(t *testing.T, h Harness) {
	s := open(t, h)
	ctx := context.Background()
	startRuns(t, s, twoSteps, "r")
	handlers, calls := counting()

	// Settle a by delivering its result, so b is dispatched and waits in the
	// outbox without any worker ever claiming it.
	_, err := s.Deliver(ctx, "r", workflow.Event{
		Kind: workflow.EventStepCompleted, StepID: "main/a#1",
	})
	require.NoError(t, err)
	require.True(t, pause(t, s, "r", "freeze"))

	// A new process, with an empty definition cache, sees the pause.
	cold := s.reopen(t, kinds, Options{})
	run, err := cold.GetRun(context.Background(), "r")
	require.NoError(t, err)
	require.Equal(t, workflow.StatusPaused, run.Status)
	require.Equal(t, "freeze", run.State.Reason)
	events, err := cold.Events(context.Background(), "r")
	require.NoError(t, err)
	require.Equal(t, workflow.EventPause, events[len(events)-1].Kind)

	// The held step is not claimable from the new process either.
	w := &Worker{Store: cold, Handlers: handlers}
	require.NoError(t, runOnceWithin(t, w, context.Background(), 10*time.Second))
	require.Equal(t, 0, calls("r"), "a restarted process claimed a held step")
	_, err = w.Execute(context.Background(), JobRef{RunID: "r", StepID: "main/b#1", StepKind: "action"})
	require.ErrorIs(t, err, ErrNotClaimable)

	// Resume through the new store reopens the outbox without moving the
	// job's due time, and the run then finishes.
	require.True(t, resume(t, cold, "r"))
	run, err = cold.GetRun(context.Background(), "r")
	require.NoError(t, err)
	require.Equal(t, workflow.StatusRunning, run.Status)
	require.NoError(t, runOnceWithin(t,
		&Worker{Store: cold, Handlers: handlers}, context.Background(), 10*time.Second))
	require.Equal(t, 1, calls("r"))
	require.Equal(t, workflow.StatusCompleted, runStatus(t, cold, "r"))
}

// TestResumeMakesOverdueJobsClaimableAtOnce: a retry's backoff ends while the
// run is paused, so the job is due but cannot be claimed. Pause and Resume
// never rewrite its run_at, so at Resume the same row is immediately due and
// runs at once rather than waiting again.
func testResumeMakesOverdueJobsClaimableAtOnce(t *testing.T, h Harness) {
	s := open(t, h)
	ctx := context.Background()
	startRuns(t, s, retryThenCharge, "r")
	handlers, calls := failFirst()
	require.NoError(t, runOnceWithin(t, &Worker{Store: s, Handlers: handlers}, ctx, 10*time.Second))
	require.Equal(t, []workflow.StepID{"main/fetch#1"}, calls())
	require.True(t, pause(t, s, "r", "look"))

	row, ok := s.job(t, "r", "main/fetch#2", "step")
	require.True(t, ok)
	dueAt := row.RunAt

	time.Sleep(300 * time.Millisecond) // the 200ms backoff (plus jitter) ends during the pause
	require.NoError(t, runOnceWithin(t, &Worker{Store: s, Handlers: handlers}, ctx, 10*time.Second))
	require.Equal(t, []workflow.StepID{"main/fetch#1"}, calls(), "a due job ran while paused")

	require.True(t, resume(t, s, "r"))
	row, ok = s.job(t, "r", "main/fetch#2", "step")
	require.True(t, ok)
	require.True(t, row.RunAt.Equal(dueAt), "Resume moved run_at: was %s, now %s", dueAt, row.RunAt)

	require.NoError(t, runOnceWithin(t, &Worker{Store: s, Handlers: handlers}, ctx, 10*time.Second))
	require.Equal(t, []workflow.StepID{"main/fetch#1", "main/fetch#2", "main/charge#1"}, calls())
	require.Equal(t, workflow.StatusCompleted, runStatus(t, s, "r"))
}

// TestResumeKeepsAFutureJobsDeadline: a job still in the future when the run
// is resumed keeps its original run_at and stays unclaimable until that time;
// Resume neither advances nor postpones it.
func testResumeKeepsAFutureJobsDeadline(t *testing.T, h Harness) {
	s := open(t, h)
	ctx := context.Background()
	startRuns(t, s, twoSteps, "r")
	handlers, calls := counting()
	_, err := s.Deliver(ctx, "r", workflow.Event{
		Kind: workflow.EventStepCompleted, StepID: "main/a#1",
	})
	require.NoError(t, err)
	require.True(t, pause(t, s, "r", "look"))

	// Push b's job an hour into the future (a negative age moves run_at later).
	s.h.Backdate(t, s, "r", -time.Hour)
	row, ok := s.job(t, "r", "main/b#1", "step")
	require.True(t, ok)
	require.True(t, row.RunAt.After(time.Now()), "the job is not future-dated")
	futureAt := row.RunAt

	require.True(t, resume(t, s, "r"))
	row, ok = s.job(t, "r", "main/b#1", "step")
	require.True(t, ok)
	require.True(t, row.RunAt.Equal(futureAt), "Resume moved a future job's run_at")

	// It is not due and cannot be claimed before its deadline.
	require.NoError(t, runOnceWithin(t, &Worker{Store: s, Handlers: handlers}, ctx, 10*time.Second))
	require.Equal(t, 0, calls("r"))
	stats, err := s.QueueStats(ctx)
	require.NoError(t, err)
	for _, q := range stats {
		require.Equal(t, 0, q.Due, "a future job counted as due")
	}
	require.Equal(t, workflow.StatusRunning, runStatus(t, s, "r"))

	// Bring the deadline back: the same, unchanged job then runs.
	s.h.Backdate(t, s, "r", time.Hour)
	require.NoError(t, runOnceWithin(t, &Worker{Store: s, Handlers: handlers}, ctx, 10*time.Second))
	require.Equal(t, 1, calls("r"))
	require.Equal(t, workflow.StatusCompleted, runStatus(t, s, "r"))
}

// TestPauseAfterAClaimKeepsTheClaimRefundable: a worker claims a step and has
// not started its handler when the run pauses. The claim is given back
// without consuming a retry, the step cannot be claimed while paused, and
// after Resume it is claimed again and runs.
func testPauseAfterAClaimKeepsTheClaimRefundable(t *testing.T, h Harness) {
	s := open(t, h)
	ctx := context.Background()
	startRuns(t, s, twoSteps, "r")
	handlers, calls := counting()

	// Settle a by hand so only b is queued and unclaimed.
	_, err := s.Deliver(ctx, "r", workflow.Event{
		Kind: workflow.EventStepCompleted, StepID: "main/a#1",
	})
	require.NoError(t, err)
	first := &Worker{Store: s, ID: "first", Handlers: handlers}
	first.defaults()
	claimed, err := first.claim(ctx, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, workflow.StepID("main/b#1"), claimed[0].StepID)
	require.Equal(t, 1, claimed[0].Claims)

	require.True(t, pause(t, s, "r", "freeze"))
	// The handler never ran: give the claim back, as a worker that only held
	// the lease does. The refund leaves claims at the pre-claim count.
	first.release(claimed[0])
	row, ok := s.job(t, "r", "main/b#1", "step")
	require.True(t, ok)
	require.Equal(t, 0, row.Claims, "the give-back consumed a retry")
	require.Equal(t, "", row.LeaseOwner, "the job is still leased")
	require.Equal(t, 0, calls("r"), "the handler ran while paused")

	// No worker can claim it while the run is paused.
	idle := &Worker{Store: s, ID: "idle", Handlers: handlers}
	idle.defaults()
	again, err := idle.claim(ctx, 1)
	require.NoError(t, err)
	require.Empty(t, again)

	require.True(t, resume(t, s, "r"))
	require.NoError(t, runOnceWithin(t, &Worker{Store: s, Handlers: handlers}, ctx, 10*time.Second))
	require.Equal(t, 1, calls("r"))
	require.Equal(t, workflow.StatusCompleted, runStatus(t, s, "r"))
}

// TestStaleWriteAfterResumeCannotOverwriteTheNewState: a claim held across a
// pause is given back and re-claimed after Resume. The old claim's late
// fenced write is rejected and must not overwrite the new claim's state or
// settle the step twice.
func testStaleWriteAfterResumeCannotOverwriteTheNewState(t *testing.T, h Harness) {
	s := open(t, h)
	ctx := context.Background()
	startRuns(t, s, twoSteps, "r")
	handlers, calls := counting()
	_, err := s.Deliver(ctx, "r", workflow.Event{
		Kind: workflow.EventStepCompleted, StepID: "main/a#1",
	})
	require.NoError(t, err)

	old := &Worker{Store: s, ID: "old", Handlers: handlers}
	old.defaults()
	c1, err := old.claim(ctx, 1)
	require.NoError(t, err)
	require.Len(t, c1, 1)
	fence1 := c1[0].Fence
	require.True(t, pause(t, s, "r", "freeze"))
	old.release(c1[0]) // refunded; the job is open again
	require.True(t, resume(t, s, "r"))

	// A new worker claims the same job: the fence moves on.
	young := &Worker{Store: s, ID: "young", Handlers: handlers}
	young.defaults()
	c2, err := young.claim(ctx, 1)
	require.NoError(t, err)
	require.Len(t, c2, 1)
	require.Equal(t, c1[0].JobID, c2[0].JobID)
	require.True(t, c2[0].Fence > fence1, "the new claim did not advance the fence")

	// The old claim's late result write changes no row.
	stale := old.settle(ctx, c1[0], c1[0].At, workflow.Event{
		Kind:   workflow.EventStepCompleted,
		StepID: "main/b#1",
		Output: "stale",
	}, old.Logger)
	require.False(t, stale.settled, "the stale claim settled the job")

	// The new claim settles the step exactly once, and the run completes.
	outcome := young.process(ctx, c2[0])
	require.NoError(t, outcome.err)
	require.True(t, outcome.settled)
	require.Equal(t, 1, calls("r"))
	require.Equal(t, workflow.StatusCompleted, runStatus(t, s, "r"))
	events, err := s.Events(ctx, "r")
	require.NoError(t, err)
	var completions int
	for _, ev := range events {
		if ev.Kind == workflow.EventStepCompleted && ev.StepID == "main/b#1" {
			completions++
		}
	}
	require.Equal(t, 1, completions, "the stale write recorded a second completion")
}

// stepCalls records the StepID of every handler call, safely.
type stepCalls struct {
	mu    sync.Mutex
	steps []workflow.StepID
}

func (c *stepCalls) add(id workflow.StepID) {
	c.mu.Lock()
	c.steps = append(c.steps, id)
	c.mu.Unlock()
}

func (c *stepCalls) list() []workflow.StepID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.steps)
}

// TestPauseLetsARunningStepFinishAndSettle: a step whose handler is already
// running when the run pauses is allowed to finish; its result is recorded on
// the normal path, not discarded, while the step it dispatches stays held
// until Resume.
func testPauseLetsARunningStepFinishAndSettle(t *testing.T, h Harness) {
	s := open(t, h)
	ctx := context.Background()
	startRuns(t, s, twoSteps, "r")
	started := make(chan struct{})
	release := make(chan struct{})
	var calls stepCalls
	handlers := map[string]workflow.Handler{
		"action": func(_ context.Context, job workflow.Job) (any, error) {
			calls.add(job.StepID)
			if job.Step == "a" {
				close(started)
				<-release
			}
			return "ok", nil
		},
	}
	w := &Worker{Store: s, Poll: 10 * time.Millisecond, Handlers: handlers}
	goRun(t, w)
	await(t, "a's handler starts", started)
	require.True(t, pause(t, s, "r", "freeze"))
	close(release) // the in-flight step finishes during the pause

	// a settles and b is dispatched but held: the run stays paused.
	waitUntil(t, "b is dispatched", func() bool {
		_, ok := s.job(t, "r", "main/b#1", "step")
		return ok
	})
	require.Equal(t, workflow.StatusPaused, runStatus(t, s, "r"))
	steps, err := s.Steps(ctx, "r")
	require.NoError(t, err)
	require.Equal(t, StepCompleted, steps[0].Status, "the in-flight result was discarded")
	require.Equal(t, []workflow.StepID{"main/a#1"}, calls.list())

	require.True(t, resume(t, s, "r"))
	waitStatus(t, s, "r", workflow.StatusCompleted)
	require.Equal(t, []workflow.StepID{"main/a#1", "main/b#1"}, calls.list())
}

// TestShutdownOfAPausedRunGivesBackAnUnsettledJob: at the shutdown deadline,
// a claimed job whose run was paused before it settled is given back, not
// failed, and does not count toward MaxClaims. It still cannot run while
// paused; after Resume another worker finishes it.
func testShutdownOfAPausedRunGivesBackAnUnsettledJob(t *testing.T, h Harness) {
	s := open(t, h)
	startRuns(t, s, oneStep, "r")
	w := &Worker{
		Store: s,
		Poll:  10 * time.Millisecond,
		Handlers: map[string]workflow.Handler{
			"action": func(ctx context.Context, _ workflow.Job) (any, error) {
				<-ctx.Done() // run until the shutdown deadline cuts the handler
				return nil, ctx.Err()
			},
		},
	}
	done := goRun(t, w)
	waitUntil(t, "the job is claimed", func() bool { return w.Active() >= 1 })
	require.True(t, pause(t, s, "r", "freeze"))

	// The deadline passes before the handler can settle: the claim is given
	// back rather than turned into a failure.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- w.Shutdown(ctx) }()
	require.ErrorIs(t, await(t, "Shutdown returns", result), context.DeadlineExceeded)
	<-done

	claims, leased := soleJob(t, s, "r")
	require.Equal(t, 0, claims, "the give-back counted toward MaxClaims")
	require.False(t, leased, "the job stayed leased")
	require.Equal(t, workflow.StatusPaused, runStatus(t, s, "r"))
	steps, err := s.Steps(context.Background(), "r")
	require.NoError(t, err)
	require.Equal(t, StepDispatched, steps[0].Status, "the unsettled job was recorded as an attempt")

	// Still held while paused; after Resume a fresh worker finishes it once.
	require.True(t, resume(t, s, "r"))
	var ran atomic.Int32
	startWorker(t, &Worker{
		Store: s,
		Handlers: map[string]workflow.Handler{
			"action": func(context.Context, workflow.Job) (any, error) {
				ran.Add(1)
				return "ok", nil
			},
		},
	})
	waitStatus(t, s, "r", workflow.StatusCompleted)
	require.Equal(t, int32(1), ran.Load())
}

// TestConcurrentPauseAndResumeHammer: many Pause and Resume writes race for
// one run. A paused run is never observed with a claimable step, and its
// final status matches the last write that applied.
func testConcurrentPauseAndResumeHammer(t *testing.T, h Harness) {
	s := open(t, h)
	ctx := context.Background()
	startRuns(t, s, oneStep, "r")
	require.True(t, pause(t, s, "r", "freeze"))
	p := pauser(t, s)

	// While the writes race, keep claiming and refunding the one step job.
	// The claim query's run-status check is atomic with its lease: a step of
	// a paused run is never returned, so the handler never runs while paused.
	// Every claim is given back with its refund, so the job's count toward
	// MaxClaims stays at zero.
	stop := make(chan struct{})
	var claimWG sync.WaitGroup
	var claimErr atomic.Bool
	claimer := &Worker{Store: s, Handlers: map[string]workflow.Handler{"action": nil}}
	claimer.defaults()
	claimWG.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, err := claimer.claim(ctx, 1)
			if err != nil {
				claimErr.Store(true)
				return
			}
			for _, c := range got {
				claimer.release(c) // refund: claims returns to its prior value
			}
		}
	})

	const writers = 8
	const each = 25
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			for j := 0; j < each; j++ {
				var err error
				if (i+j)%2 == 0 {
					_, err = p.Resume(ctx, "r")
				} else {
					_, err = p.Pause(ctx, "r", "hammer")
				}
				if err != nil {
					t.Errorf("pause/resume: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	claimWG.Wait()
	require.False(t, claimErr.Load(), "a claim query failed during the pause/resume race")

	// The repeated refunds never consumed a retry: the one job is unclaimed.
	row, ok := s.job(t, "r", "main/a#1", "step")
	require.True(t, ok)
	require.Equal(t, 0, row.Claims)
	require.Equal(t, "", row.LeaseOwner)

	// The event log is the authoritative order: the last pause/resume event
	// that applied decides the final status, regardless of which goroutine's
	// call returned first.
	events, err := s.Events(ctx, "r")
	require.NoError(t, err)
	var transitions []workflow.EventKind
	for _, ev := range events {
		if ev.Kind == workflow.EventPause || ev.Kind == workflow.EventResume {
			transitions = append(transitions, ev.Kind)
		}
	}
	require.NotEmpty(t, transitions)
	for i, kind := range transitions {
		// Adjacent stored transitions alternate: two of the same kind cannot
		// both have applied, since Apply no-ops a repeat.
		if i > 0 {
			require.NotEqual(t, transitions[i-1], kind, "two equal transitions were both applied")
		}
	}
	var want workflow.RunStatus
	if transitions[len(transitions)-1] == workflow.EventResume {
		want = workflow.StatusRunning
	} else {
		want = workflow.StatusPaused
	}
	run, err := s.GetRun(ctx, "r")
	require.NoError(t, err)
	require.Equal(t, want, run.Status, "the final status is not the last applied write")

	// End the run deterministically from whichever state it landed in. A
	// paused run still refuses the claim until it is resumed.
	if run.Status == workflow.StatusPaused {
		blocked := &Worker{Store: s, Handlers: map[string]workflow.Handler{"action": nil}}
		blocked.defaults()
		got, err := blocked.claim(ctx, 1)
		require.NoError(t, err)
		require.Empty(t, got, "a paused run's step was claimable")
		require.True(t, resume(t, s, "r"))
	}
	handlers, calls := counting()
	require.NoError(t, runOnceWithin(t, &Worker{Store: s, Handlers: handlers}, ctx, 10*time.Second))
	require.Equal(t, workflow.StatusCompleted, runStatus(t, s, "r"))
	require.Equal(t, 1, calls("r"), "the step ran more than once across the race")
}
