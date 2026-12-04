// Package jobs implements the shared job lifecycle used by the HTTP API and by
// the encoding worker.
//
// The database is the single source of truth for a job. Each time a job starts
// (on create or on restart) a fresh attempt token is minted and persisted. A
// queue message carries that token, and every worker-side state change is a
// compare-and-set on (guid, attempt, status):
//
//	queued/restarting --claim--> downloading --> probing --> encoding --> uploading --> completed
//
// Cancel rotates the attempt token and writes "cancelled" atomically. That
// makes every queued copy of the job stale (the worker drops it without running
// anything) and tells a running worker to stop at its next check. Because all
// transitions are atomic and attempt-guarded, a cancel that wins the race can
// never be overwritten by a worker that lost it.
package jobs

import (
	"errors"

	"github.com/alfg/openencoder/api/logging"
	"github.com/alfg/openencoder/api/types"
	"github.com/rs/xid"
)

// log is the package logger.
var log = logging.Log

// ErrCancelled is returned by a stage that observed the job being cancelled.
var ErrCancelled = errors.New("cancelled")

// ErrJobNotFound is returned when a job id does not exist.
var ErrJobNotFound = errors.New("job does not exist")

// ErrEnqueueFailed is returned when the queue rejects a message. The caller
// must have already compensated the job's status so it cannot be left queued
// forever with no worker.
var ErrEnqueueFailed = errors.New("failed to enqueue job")

// ErrNotRestartable is returned when a restart is requested for a job that is
// still queued or executing.
var ErrNotRestartable = errors.New("job is not restartable")

// NewAttempt mints a fresh attempt token for a job execution instance.
func NewAttempt() string {
	return xid.New().String()
}

// Store is the subset of the jobs database operations required to drive a job's
// lifecycle. It is implemented by *data.JobsOp and by test doubles.
type Store interface {
	GetJobByGUID(guid string) (*types.Job, error)
	GetJobStatusByGUID(guid string) (string, error)
	GetJobStatusAndAttemptByGUID(guid string) (status string, attempt string, err error)
	UpdateJobStatusByID(id int, status string) error

	// ClaimJob atomically moves a queued/restarting job to downloading for the
	// given attempt and reports whether this attempt won the claim.
	ClaimJob(guid string, attempt string) (bool, error)

	// TransitionJob atomically moves a job from one of the from statuses to to,
	// but only while the attempt still owns the job.
	TransitionJob(guid string, attempt string, from []string, to string) (bool, error)

	UpdateEncodeProbeByID(id int64, jsonString string) error
	UpdateEncodeOptionsByID(id int64, options string) error
	UpdateEncodeProgressByID(id int64, progress float64, speed string, fps float64) error
}

// ControlStore is the subset of the database operations required to create,
// cancel and restart jobs. It is implemented by *data.JobsOp and by test
// doubles.
type ControlStore interface {
	GetJobByID(id int64) (*types.Job, error)
	GetJobStatusByID(id int64) (string, error)
	CreateJob(job types.Job) (*types.Job, error)
	CreateEncode(ed types.Encode) (*types.Encode, error)
	CancelJob(id int64, newAttempt string) (string, bool, error)
	BeginRestart(id int64, newAttempt string) (string, bool, error)
	RevertRestart(id int64, attempt string, to string) error
	// ForceTerminal atomically sets a job to a terminal status only while the
	// given attempt still owns it. It is used by the status override endpoint.
	ForceTerminal(id int64, attempt string, status string) (bool, error)
	UpdateJobStatusByID(id int, status string) error
}

// Queue is the work queue seam. The production implementation wraps
// gocraft/work; tests use an in-memory fake.
type Queue interface {
	Enqueue(msg Message) error
}

// Message is a work queue message describing one attempt of one job.
type Message struct {
	GUID        string
	Attempt     string
	Preset      string
	Source      string
	Destination string
}

// Stage runs the actual pipeline work. The production implementation shells out
// to ffprobe/ffmpeg and talks to storage; tests use a fake.
//
// Download may mutate job.Source (for S3 streaming it is replaced by a presigned
// URL). Probe returns the serialized probe data. Encode must stop promptly and
// return ErrCancelled when cancelled reports true.
type Stage interface {
	Download(job *types.Job) error
	Probe(job types.Job) (string, error)
	Encode(job types.Job, probeJSON string, cancelled func() bool) error
	Upload(job types.Job) error
	// Cleanup removes the job's temporary working directory. It must be safe to
	// call multiple times and must not fail the run when the directory is gone.
	Cleanup(job types.Job) error
}

// Alerter sends an optional completion notification.
type Alerter interface {
	NotifyCompleted(job types.Job) error
}
