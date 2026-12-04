package jobs

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/alfg/openencoder/api/types"
)

// CreateRequest is the input for creating a job.
type CreateRequest struct {
	GUID        string
	Preset      string
	Source      string
	Destination string
}

// Create writes the job (and its encode record) to the database first, then
// enqueues a message carrying the attempt token.
//
// If either the encode record or the queue message fails, the job is moved to
// "error" so it is never left queued with no worker to run it.
func Create(store ControlStore, queue Queue, req CreateRequest) (*types.Job, error) {
	attempt := NewAttempt()

	job := types.Job{
		GUID:        req.GUID,
		Preset:      req.Preset,
		Source:      req.Source,
		Destination: req.Destination,
		Status:      types.JobQueued,
		Attempt:     attempt,
	}

	created, err := store.CreateJob(job)
	if err != nil {
		return nil, err
	}

	ed := types.Encode{
		JobID:    created.ID,
		Progress: types.NewNullFloat64(0),
		Probe:    types.NewNullString("{}"),
		Options:  types.NewNullString("{}"),
	}
	encode, err := store.CreateEncode(ed)
	if err != nil {
		_ = store.UpdateJobStatusByID(int(created.ID), types.JobError)
		return created, fmt.Errorf("create encode: %w", err)
	}
	created.EncodeID = encode.EncodeID

	if err := queue.Enqueue(Message{
		GUID:        created.GUID,
		Attempt:     attempt,
		Preset:      created.Preset,
		Source:      created.Source,
		Destination: created.Destination,
	}); err != nil {
		_ = store.UpdateJobStatusByID(int(created.ID), types.JobError)
		return created, fmt.Errorf("%w: %v", ErrEnqueueFailed, err)
	}

	return created, nil
}

// CancelResult describes the outcome of a cancel request.
type CancelResult struct {
	// PreviousStatus is the status observed before the cancel was applied.
	PreviousStatus string
	// Status is the job's status after the request.
	Status string
	// Cancelled reports whether this request actually cancelled a live job.
	Cancelled bool
	// Reason explains a no-op result (empty when cancelled).
	Reason string
}

// Cancel atomically cancels a queued or executing job. Cancelling rotates the
// attempt token, so every queued copy of the job and the currently running
// worker become stale. Jobs that already finished are left untouched.
func Cancel(store ControlStore, id int64) (CancelResult, error) {
	if _, err := store.GetJobByID(id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CancelResult{}, ErrJobNotFound
		}
		return CancelResult{}, err
	}

	previous, cancelled, err := store.CancelJob(id, NewAttempt())
	if err != nil {
		return CancelResult{}, err
	}

	if !cancelled {
		return CancelResult{
			PreviousStatus: previous,
			Status:         previous,
			Cancelled:      false,
			Reason:         fmt.Sprintf("job is already %q; nothing to cancel", previous),
		}, nil
	}

	return CancelResult{
		PreviousStatus: previous,
		Status:         types.JobCancelled,
		Cancelled:      true,
	}, nil
}

// SetStatusResult describes the outcome of an explicit status override.
type SetStatusResult struct {
	PreviousStatus string
	Status         string
	Applied        bool
	Reason         string
}

// SetStatus applies an explicit terminal status override to a job.
//
// Only terminal statuses (completed, error, cancelled) may be set this way, and
// only while the job is still owned by its current attempt. Anything else must
// go through Cancel or Restart so the worker and the queue stay in sync.
func SetStatus(store ControlStore, id int64, status string) (SetStatusResult, error) {
	if !types.IsFinishedStatus(status) {
		return SetStatusResult{}, fmt.Errorf(
			"%q is not a terminal status; use cancel or restart instead", status)
	}

	job, err := store.GetJobByID(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SetStatusResult{}, ErrJobNotFound
		}
		return SetStatusResult{}, err
	}

	applied, err := store.ForceTerminal(id, job.Attempt, status)
	if err != nil {
		return SetStatusResult{}, err
	}
	if !applied {
		latest, _ := store.GetJobByID(id)
		previous := job.Status
		if latest != nil {
			previous = latest.Status
		}
		return SetStatusResult{
			PreviousStatus: previous,
			Status:         previous,
			Applied:        false,
			Reason:         "job changed concurrently; status override was not applied",
		}, nil
	}

	return SetStatusResult{
		PreviousStatus: job.Status,
		Status:         status,
		Applied:        true,
	}, nil
}

// RestartResult describes the outcome of a restart request.
type RestartResult struct {
	PreviousStatus string
	Status         string
	Started        bool
	Reason         string
}

// Restart atomically moves a finished job (completed, error or cancelled) to
// "restarting" under a fresh attempt token, then enqueues it.
//
// Only one of any number of concurrent restart requests can win; the others
// observe a non-finished status and are rejected. If enqueueing fails, the job
// is reverted to its previous status instead of being left waiting forever.
func Restart(store ControlStore, queue Queue, id int64) (RestartResult, error) {
	job, err := store.GetJobByID(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RestartResult{}, ErrJobNotFound
		}
		return RestartResult{}, err
	}

	attempt := NewAttempt()
	previous, started, err := store.BeginRestart(id, attempt)
	if err != nil {
		return RestartResult{}, err
	}

	if !started {
		return RestartResult{
			PreviousStatus: previous,
			Status:         previous,
			Started:        false,
			Reason: fmt.Sprintf(
				"job is %q; only completed, error or cancelled jobs can be restarted", previous),
		}, nil
	}

	if err := queue.Enqueue(Message{
		GUID:        job.GUID,
		Attempt:     attempt,
		Preset:      job.Preset,
		Source:      job.Source,
		Destination: job.Destination,
	}); err != nil {
		// Revert only if this restart still owns the job. If a concurrent cancel
		// already rotated the attempt, that cancel correctly wins and the revert
		// becomes a no-op.
		if rerr := store.RevertRestart(id, attempt, previous); rerr != nil {
			return RestartResult{}, rerr
		}
		return RestartResult{
			PreviousStatus: previous,
			Status:         previous,
			Started:        false,
			Reason:         "failed to enqueue job; restart aborted",
		}, fmt.Errorf("%w: %v", ErrEnqueueFailed, err)
	}

	// Re-read the job: a cancel may have landed between BeginRestart and the
	// enqueue. In that case the cancel is authoritative, and the message we just
	// queued is stale (the worker drops it because the attempt rotated).
	current, err := store.GetJobByID(id)
	if err != nil {
		return RestartResult{}, err
	}
	if current.Attempt != attempt {
		return RestartResult{
			PreviousStatus: previous,
			Status:         current.Status,
			Started:        false,
			Reason:         "cancel won the race; the queued message will be discarded",
		}, nil
	}

	return RestartResult{
		PreviousStatus: previous,
		Status:         types.JobRestarting,
		Started:        true,
	}, nil
}
