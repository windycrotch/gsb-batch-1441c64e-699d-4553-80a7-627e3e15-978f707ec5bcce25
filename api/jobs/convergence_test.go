package jobs_test

import (
	"testing"
	"time"

	"github.com/alfg/openencoder/api/jobs"
	"github.com/alfg/openencoder/api/types"
)

// TestCancelledJobNeverStartsEncode is a direct assertion of the core
// requirement: once a job is cancelled, no code path may start encoding.
//
// The stage fails the test if Encode is ever entered, so any future regression
// that drops the pre-encode ownership check surfaces here.
func TestCancelledJobNeverStartsEncode(t *testing.T) {
	store := newFakeStore()
	job := store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1"})
	if _, err := jobs.Cancel(store, job.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	stage := &fakeStage{}

	done := make(chan jobs.RunResult, 1)
	go func() {
		r, _ := newRunner(store, stage).Run(job.GUID, "a1", store.get(job.ID))
		done <- r
	}()

	select {
	case r := <-done:
		if !r.Ignored {
			t.Fatalf("cancelled job must be ignored, got %+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("runner blocked instead of ignoring a cancelled job")
	}

	if stage.startedEncoding() {
		t.Fatal("encode must never be entered for a cancelled job")
	}
	if got := store.get(job.ID).Status; got != types.JobCancelled {
		t.Fatalf("expected cancelled, got %q", got)
	}
}

// TestCancelAfterCreateBeforeWorkerRunsQueueCopy verifies the full create ->
// cancel -> (worker receives stale message) sequence converges on cancelled and
// the worker does nothing.
func TestCancelAfterCreateBeforeWorkerRunsQueueCopy(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}

	created, err := jobs.Create(store, queue, jobs.CreateRequest{
		GUID: "g1", Preset: "p", Source: "s", Destination: "d",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	msg, _ := queue.last()

	if _, err := jobs.Cancel(store, created.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	// The worker finally dequeues the message.
	stage := &fakeStage{}
	result, err := jobs.HandleMessage(store, stage, nil, msg)
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !result.Ignored {
		t.Fatalf("stale message must be dropped, got %+v", result)
	}
	if d, p, e, u, _ := stage.counts(); d+p+e+u != 0 {
		t.Fatalf("cancelled job ran stages: %d/%d/%d/%d", d, p, e, u)
	}
	if got := store.get(created.ID).Status; got != types.JobCancelled {
		t.Fatalf("expected cancelled, got %q", got)
	}
}

// TestRestartOfCancelledJobRunsOldMessageNeverRuns verifies the restart of a
// cancelled job produces a fresh attempt whose old message is dead.
func TestRestartOfCancelledJobRunsOldMessageNeverRuns(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}

	created, err := jobs.Create(store, queue, jobs.CreateRequest{
		GUID: "g1", Preset: "p", Source: "s", Destination: "d",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	oldMsg, _ := queue.last()
	if _, err := jobs.Cancel(store, created.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	res, err := jobs.Restart(store, queue, created.ID)
	if err != nil || !res.Started {
		t.Fatalf("restart: %+v err=%v", res, err)
	}
	newMsg, _ := queue.last()

	// The old message must never execute.
	oldStage := &fakeStage{}
	if r, _ := jobs.HandleMessage(store, oldStage, nil, oldMsg); !r.Ignored {
		t.Fatalf("old message ran: %+v", r)
	}
	if d, p, e, u, _ := oldStage.counts(); d+p+e+u != 0 {
		t.Fatalf("old message ran stages")
	}

	// The new message runs exactly once.
	newStage := &fakeStage{}
	if r, err := jobs.HandleMessage(store, newStage, nil, newMsg); err != nil || r.FinalStatus != types.JobCompleted {
		t.Fatalf("new message: %+v err=%v", r, err)
	}
	if got := store.get(created.ID).Status; got != types.JobCompleted {
		t.Fatalf("expected completed, got %q", got)
	}
}
