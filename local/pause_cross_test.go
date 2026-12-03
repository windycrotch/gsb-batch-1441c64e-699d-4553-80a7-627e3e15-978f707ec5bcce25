package local_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/deepnoodle-ai/workflow"
	"github.com/deepnoodle-ai/workflow/internal/require"
	"github.com/deepnoodle-ai/workflow/local"
)

// localCrossDoc dispatches start then work, so a held run keeps one step
// queued after start settles.
const localCrossDoc = `{"steps": [
  {"name": "start", "action": "x", "next": ["work"]},
  {"name": "work", "action": "x"}]}`

// gatedRunner blocks the start handler on release, and records every call,
// so a test can pause the run before any step settles. A nil Save saves
// nothing.
func gatedRunner(save func(context.Context, string, *workflow.State) error) (
	*local.Runner, *sync.Mutex, *[]workflow.StepID, chan struct{}, chan struct{},
) {
	var (
		mu    sync.Mutex
		calls []workflow.StepID
	)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	runner := &local.Runner{
		Save: save,
		Handlers: map[string]workflow.Handler{
			"action": func(_ context.Context, job workflow.Job) (any, error) {
				mu.Lock()
				calls = append(calls, job.StepID)
				mu.Unlock()
				if job.Step == "start" {
					once.Do(func() { close(started) })
					<-release
				}
				return nil, nil
			},
		},
	}
	return runner, &mu, &calls, started, release
}

// TestLocalPauseResumeOrdering: Pause and Resume calls made concurrently are
// applied one at a time by the run's single loop. The saved status always
// matches the last call that applied, and no state is ever both paused and
// running.
func TestLocalPauseResumeOrdering(t *testing.T) {
	def, err := workflow.Load([]byte(localCrossDoc), kinds)
	require.NoError(t, err)

	store := &memStore{}
	runner, _, _, started, release := gatedRunner(store.save)
	run, err := runner.Start(context.Background(), "r", def, nil)
	require.NoError(t, err)
	<-started // start's handler is in flight and parked
	require.NoError(t, run.Pause("freeze"))
	close(release) // start settles during the pause; work stays held

	const writers = 8
	const each = 25
	var wg sync.WaitGroup
	statuses := make(chan workflow.RunStatus, writers*each)
	for i := range writers {
		wg.Go(func() {
			for j := 0; j < each; j++ {
				var err error
				if (i+j)%2 == 0 {
					err = run.Resume()
				} else {
					err = run.Pause("hammer")
				}
				if err != nil && !errors.Is(err, local.ErrNotRunning) {
					t.Errorf("pause/resume: %v", err)
					return
				}
				statuses <- store.load(t).Status
			}
		})
	}
	wg.Wait()
	close(statuses)

	// Every saved state is a single, coherent status: the run is paused,
	// running, or has reached its terminal status once a Resume let the held
	// work finish. Never an empty or contradictory one.
	for st := range statuses {
		require.True(t, st == workflow.StatusRunning ||
			st == workflow.StatusPaused || st == workflow.StatusCompleted,
			"unexpected saved status %q", st)
	}

	// A run still paused is resumed; one that a Resume already finished is
	// simply waited for.
	if store.load(t).Status == workflow.StatusPaused {
		require.NoError(t, run.Resume())
	}
	final, err := run.Wait()
	require.NoError(t, err)
	require.Equal(t, workflow.StatusCompleted, final.Status)
}

// TestLocalHeldStepRunsOnceAfterResume: while paused the held step's handler
// is never called; after Resume it runs exactly once and the run completes.
func TestLocalHeldStepRunsOnceAfterResume(t *testing.T) {
	def, err := workflow.Load([]byte(localCrossDoc), kinds)
	require.NoError(t, err)

	runner, mu, calls, started, release := gatedRunner(nil)
	run, err := runner.Start(context.Background(), "r", def, nil)
	require.NoError(t, err)
	<-started
	require.NoError(t, run.Pause("freeze"))
	close(release) // start settles; work is dispatched and held

	// Give the loop every chance to call work's handler while still paused.
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	require.Equal(t, []workflow.StepID{"main/start#1"}, slices.Clone(*calls))
	mu.Unlock()

	require.NoError(t, run.Resume())
	st, err := run.Wait()
	require.NoError(t, err)
	require.Equal(t, workflow.StatusCompleted, st.Status)
	mu.Lock()
	require.Equal(t, []workflow.StepID{"main/start#1", "main/work#1"}, slices.Clone(*calls))
	mu.Unlock()
}

// TestLocalRestartKeepsThePause: a run saved while paused stays paused in a
// new process. The held step does not run until the new process resumes it,
// then it runs and the run finishes with no step executed twice.
func TestLocalRestartKeepsThePause(t *testing.T) {
	def, err := workflow.Load([]byte(localCrossDoc), kinds)
	require.NoError(t, err)
	store := &memStore{}
	held := make(chan struct{})
	var once sync.Once
	save := func(ctx context.Context, runID string, st *workflow.State) error {
		if st.Status == workflow.StatusPaused &&
			slices.Contains(st.InFlight(), "main/work#1") {
			once.Do(func() { close(held) })
		}
		return store.save(ctx, runID, st)
	}

	first, mu, calls, started, release := gatedRunner(save)
	ctx, stop := context.WithCancel(context.Background())
	run, err := first.Start(ctx, "r", def, nil)
	require.NoError(t, err)
	<-started
	require.NoError(t, run.Pause("freeze"))
	close(release) // start settles while paused, so work is dispatched and held
	<-held         // the paused, work-holding state is saved before the stop
	stop()         // the process stops while paused
	_, err = run.Wait()
	require.ErrorIs(t, err, context.Canceled)

	saved := store.load(t)
	require.Equal(t, workflow.StatusPaused, saved.Status)
	require.Equal(t, "freeze", saved.Reason)
	require.Equal(t, []workflow.StepID{"main/work#1"}, saved.InFlight())
	mu.Lock()
	require.Equal(t, []workflow.StepID{"main/start#1"}, slices.Clone(*calls))
	mu.Unlock()

	// A fresh process continues the saved run: it remains paused on start.
	second := &local.Runner{
		Save:     store.save,
		Handlers: first.Handlers,
	}
	run, err = second.Resume(context.Background(), "r", def, saved)
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	require.Equal(t, []workflow.StepID{"main/start#1"}, slices.Clone(*calls),
		"the restarted process ran a held step while still paused")
	mu.Unlock()
	require.Equal(t, workflow.StatusPaused, store.load(t).Status)

	require.NoError(t, run.Resume())
	st, err := run.Wait()
	require.NoError(t, err)
	require.Equal(t, workflow.StatusCompleted, st.Status)
	mu.Lock()
	require.Equal(t, []workflow.StepID{"main/start#1", "main/work#1"}, slices.Clone(*calls))
	mu.Unlock()
}
