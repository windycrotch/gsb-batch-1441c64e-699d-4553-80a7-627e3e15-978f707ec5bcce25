package jobs

import (
	"fmt"

	"github.com/alfg/openencoder/api/types"
)

// Runner executes a job's pipeline for exactly one attempt token.
type Runner struct {
	Store   Store
	Stage   Stage
	Alerter Alerter
}

// RunResult is the terminal outcome of an execution.
type RunResult struct {
	// FinalStatus is the status the job was left in, or "" when this attempt
	// never owned the job (it was stale or already cancelled before start).
	FinalStatus string
	// Ignored is true when this attempt lost the claim, e.g. a duplicate or
	// stale queue message.
	Ignored bool
}

// HandleMessage validates an incoming queue message against the live job and
// runs it only when the message still represents the job's current attempt in
// an executable status.
//
// This is the worker's front door: a cancelled job, a restarted job, or a
// duplicate message is dropped here without touching state.
func HandleMessage(store Store, stage Stage, alerter Alerter, msg Message) (RunResult, error) {
	if msg.GUID == "" || msg.Attempt == "" {
		return RunResult{Ignored: true}, nil
	}

	job, err := store.GetJobByGUID(msg.GUID)
	if err != nil {
		return RunResult{}, err
	}
	if job.Attempt != msg.Attempt {
		log.Infof("ignoring stale message for job %s (message attempt %s, current %s)",
			msg.GUID, msg.Attempt, job.Attempt)
		return RunResult{Ignored: true}, nil
	}
	if !types.IsActiveStatus(job.Status) {
		log.Infof("ignoring job %s in non-executable status %q", msg.GUID, job.Status)
		return RunResult{Ignored: true}, nil
	}

	runner := &Runner{Store: store, Stage: stage, Alerter: alerter}
	return runner.Run(msg.GUID, msg.Attempt, *job)
}

// Run executes the job identified by guid for the given attempt token.
//
// Before each stage starts it verifies, atomically, that this attempt still
// owns the job and that the status is still executable. If the job was
// cancelled (or restarted) in the meantime, the runner stops, cleans up its
// temporary directory and guarantees the job's terminal status is "cancelled"
// (or the new attempt's status, which it must not overwrite).
func (r *Runner) Run(guid string, attempt string, job types.Job) (RunResult, error) {
	// 1. Claim ownership. A job that is already cancelled, already owned by
	// another attempt, or already executing is ignored.
	claimed, err := r.Store.ClaimJob(guid, attempt)
	if err != nil {
		return RunResult{}, err
	}
	if !claimed {
		return RunResult{Ignored: true}, nil
	}

	// From here on the attempt owns the job in "downloading". Every subsequent
	// stage re-checks ownership before it starts.
	if err := r.beforeStage(guid, attempt, job); err != nil {
		return *err.result, err.err
	}
	if err := r.Stage.Download(&job); err != nil {
		return r.fail(guid, attempt, job, err)
	}

	if ok, err := r.advance(guid, attempt, []string{types.JobDownloading}, types.JobProbing); err != nil {
		return RunResult{}, err
	} else if !ok {
		return r.stop(guid, attempt, job)
	}

	if err := r.beforeStage(guid, attempt, job); err != nil {
		return *err.result, err.err
	}
	probeJSON, err := r.Stage.Probe(job)
	if err != nil {
		return r.fail(guid, attempt, job, err)
	}
	if err := r.Store.UpdateEncodeProbeByID(job.EncodeID, probeJSON); err != nil {
		return r.fail(guid, attempt, job, err)
	}

	if ok, err := r.advance(guid, attempt, []string{types.JobProbing}, types.JobEncoding); err != nil {
		return RunResult{}, err
	} else if !ok {
		return r.stop(guid, attempt, job)
	}

	// Re-check ownership after the transition into "encoding". A cancel that
	// lands in the window between that transition and this check must still
	// prevent ffmpeg from starting at all: "cancelled never enters encoding"
	// is an invariant, not merely a best-effort check. cancelled() additionally
	// lets the stage poll during the long-running encode.
	if err := r.beforeStage(guid, attempt, job); err != nil {
		return *err.result, err.err
	}
	err = r.Stage.Encode(job, probeJSON, func() bool {
		return !r.owns(guid, attempt)
	})
	if err != nil {
		if err == ErrCancelled {
			return r.stop(guid, attempt, job)
		}
		return r.fail(guid, attempt, job, err)
	}

	if ok, err := r.advance(guid, attempt, []string{types.JobEncoding}, types.JobUploading); err != nil {
		return RunResult{}, err
	} else if !ok {
		return r.stop(guid, attempt, job)
	}

	if err := r.beforeStage(guid, attempt, job); err != nil {
		return *err.result, err.err
	}
	if err := r.Stage.Upload(job); err != nil {
		return r.fail(guid, attempt, job, err)
	}

	if ok, err := r.advance(guid, attempt, []string{types.JobUploading}, types.JobCompleted); err != nil {
		return RunResult{}, err
	} else if !ok {
		return r.stop(guid, attempt, job)
	}

	r.cleanup(job)

	if r.Alerter != nil {
		_ = r.Alerter.NotifyCompleted(job)
	}

	return RunResult{FinalStatus: types.JobCompleted}, nil
}

// stageError bundles a RunResult with an error for beforeStage.
type stageError struct {
	result *RunResult
	err    error
}

// beforeStage re-checks that the attempt still owns an executable job. It stops
// the run otherwise, cleaning up the job's temporary directory.
func (r *Runner) beforeStage(guid, attempt string, job types.Job) *stageError {
	if r.owns(guid, attempt) {
		return nil
	}
	result, err := r.stop(guid, attempt, job)
	if err != nil {
		return &stageError{result: &result, err: err}
	}
	return &stageError{result: &result, err: nil}
}

// advance performs the guarded transition into the next stage. It returns false
// when the attempt no longer owns the job.
func (r *Runner) advance(guid, attempt string, from []string, to string) (bool, error) {
	return r.Store.TransitionJob(guid, attempt, from, to)
}

// owns reports whether the attempt still owns the job in an executable status.
func (r *Runner) owns(guid, attempt string) bool {
	status, current, err := r.Store.GetJobStatusAndAttemptByGUID(guid)
	if err != nil {
		// On read failure prefer stopping over silently continuing.
		return false
	}
	return current == attempt && types.IsActiveStatus(status)
}

// stop handles a job that lost ownership. It always converges on the cancelled
// state unless a newer attempt has already taken the job over, in which case
// that attempt's status must win.
func (r *Runner) stop(guid, attempt string, job types.Job) (RunResult, error) {
	// A cancelled or restarted job must never keep its temporary files.
	r.cleanup(job)

	// Mark cancelled only if we still own the attempt; if another attempt owns
	// it, that attempt's state is authoritative and must not be overwritten.
	if ok, err := r.Store.TransitionJob(guid, attempt, types.ActiveJobStatuses, types.JobCancelled); err != nil {
		return RunResult{}, err
	} else if !ok {
		// Lost ownership: report whatever status is current without touching it.
		status, _, _ := r.Store.GetJobStatusAndAttemptByGUID(guid)
		return RunResult{FinalStatus: status, Ignored: true}, nil
	}

	return RunResult{FinalStatus: types.JobCancelled}, nil
}

// fail marks the job as errored for this attempt, unless it has been cancelled
// or taken over in the meantime.
func (r *Runner) fail(guid, attempt string, job types.Job, cause error) (RunResult, error) {
	latest, err := r.Store.GetJobByGUID(guid)
	if err != nil {
		return RunResult{}, fmt.Errorf("record job failure: %w", err)
	}

	// A cancel racing with the failure must win: never overwrite cancelled or a
	// newer attempt's state with "error".
	if latest.Attempt != attempt {
		r.cleanup(job)
		return RunResult{FinalStatus: latest.Status, Ignored: true}, nil
	}
	if ok, err := r.Store.TransitionJob(guid, attempt, types.ActiveJobStatuses, types.JobError); err != nil {
		return RunResult{}, err
	} else if !ok {
		status, _, _ := r.Store.GetJobStatusAndAttemptByGUID(guid)
		r.cleanup(job)
		return RunResult{FinalStatus: status, Ignored: true}, nil
	}

	r.cleanup(job)
	return RunResult{FinalStatus: types.JobError}, nil
}

// cleanup removes the job's temporary directory, logging but not propagating
// failures so a cleanup problem never masks the job's outcome.
func (r *Runner) cleanup(job types.Job) {
	if r.Stage == nil {
		return
	}
	if err := r.Stage.Cleanup(job); err != nil {
		log.Errorf("cleanup failed for job %s: %v", job.GUID, err)
	}
}
