package data

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/alfg/openencoder/api/types"
	"github.com/lib/pq"
)

// Jobs represents the Jobs database operations.
type Jobs interface {
	GetJobs(offset, count int) *[]types.Job
	GetJobByID(id int64) (*types.Job, error)
	GetJobByGUID(guid string) (*types.Job, error)
	GetJobStatusByID(id int64) (string, error)
	GetJobStatusByGUID(guid string) (string, error)
	GetJobStatusAndAttemptByGUID(guid string) (status string, attempt string, err error)
	GetJobsCount() int
	GetJobsStats() (*[]Stats, error)
	CreateJob(job types.Job) (*types.Job, error)
	CreateEncode(ed types.Encode) (*types.Encode, error)
	UpdateEncodeProbeByID(id int64, jsonString string) error
	UpdateEncodeOptionsByID(id int64, options string) error
	UpdateTransferProgressByID(id int64, progress float64) error
	UpdateEncodeProgressByID(id int64, progress float64, speed string, fps float64) error
	UpdateJobByID(id int, job types.Job) *types.Job
	UpdateJobStatusByID(id int, status string) error
	UpdateJobStatusByGUID(guid string, status string) error

	// ClaimJob atomically takes ownership of a queued/restarting job for the
	// given attempt token and moves it to "downloading". It returns false when
	// the attempt is stale (already cancelled or restarted) or another worker
	// already won the claim.
	ClaimJob(guid string, attempt string) (bool, error)

	// TransitionJob atomically moves a job from one of the "from" statuses to
	// "to", but only while the job is still owned by the given attempt token.
	// It returns false when the job was cancelled or taken over in the meantime.
	TransitionJob(guid string, attempt string, from []string, to string) (bool, error)

	// CancelJob atomically cancels a job if it is queued or executing, rotating
	// the attempt token so every queued copy and running worker becomes stale.
	// It returns the status observed before the cancel and whether the job was
	// actually cancelled.
	CancelJob(id int64, newAttempt string) (previousStatus string, cancelled bool, err error)

	// BeginRestart atomically moves a finished job (completed, error or
	// cancelled) to "restarting" under a fresh attempt token. It returns the
	// previous status and whether the restart was allowed.
	BeginRestart(id int64, newAttempt string) (previousStatus string, started bool, err error)

	// RevertRestart undoes a restart that could not be enqueued, moving the job
	// back to its pre-restart status (only if it is still "restarting" under the
	// given attempt).
	RevertRestart(id int64, attempt string, to string) error

	// ForceTerminal atomically sets a job to a terminal status while the given
	// attempt still owns it. Admins use this to override a stuck job without
	// letting a slow worker overwrite the result.
	ForceTerminal(id int64, attempt string, status string) (bool, error)
}

// JobsOp represents a job operation.
type JobsOp struct{}

var _ Jobs = &JobsOp{}

// jobSelect is the projection shared by the job queries.
const jobSelect = `
    jobs.*,
    encode.id "encode.id",
    encode.probe "encode.probe",
    encode.options "encode.options",
    encode.progress "encode.progress",
    encode.speed "encode.speed",
    encode.fps "encode.fps"`

// GetJobs Gets all jobs.
func (j JobsOp) GetJobs(offset, count int) *[]types.Job {
	const query = `
      SELECT ` + jobSelect + `
      FROM jobs
      LEFT JOIN encode ON jobs.id = encode.job_id
      ORDER BY jobs.id DESC
      LIMIT $1 OFFSET $2`

	db, err := ConnectDB()
	if err != nil {
		return &[]types.Job{}
	}
	defer db.Close()

	jobs := []types.Job{}
	if err := db.Select(&jobs, query, count, offset); err != nil {
		log.Warn(err)
	}
	return &jobs
}

// GetJobByID Gets a job by ID.
func (j JobsOp) GetJobByID(id int64) (*types.Job, error) {
	const query = `
      SELECT ` + jobSelect + `
      FROM jobs
      LEFT JOIN encode ON jobs.id = encode.job_id
      WHERE jobs.id = $1`

	db, err := ConnectDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	job := types.Job{}
	if err := db.Get(&job, query, id); err != nil {
		log.Warn(err)
		return nil, missingRow(err, "job", id)
	}
	return &job, nil
}

// GetJobByGUID Gets a job by GUID.
func (j JobsOp) GetJobByGUID(guid string) (*types.Job, error) {
	const query = `
      SELECT ` + jobSelect + `
      FROM jobs
      LEFT JOIN encode ON jobs.id = encode.job_id
      WHERE jobs.guid = $1`

	db, err := ConnectDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	job := types.Job{}
	if err := db.Get(&job, query, guid); err != nil {
		log.Warn(err)
		return nil, missingRow(err, "job", guid)
	}
	return &job, nil
}

// missingRow normalises sql.ErrNoRows so callers can test with
// errors.Is(err, sql.ErrNoRows) while still getting a useful message.
func missingRow(err error, kind string, id interface{}) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s %v: %w", kind, id, sql.ErrNoRows)
	}
	return err
}

// GetJobStatusByID Gets a job status by ID.
func (j JobsOp) GetJobStatusByID(id int64) (string, error) {
	var status string
	const query = `SELECT status FROM jobs WHERE id = $1`

	db, err := ConnectDB()
	if err != nil {
		return "", err
	}
	defer db.Close()

	if err := db.Get(&status, query, id); err != nil {
		log.Error(err)
		return "", err
	}
	return status, nil
}

// GetJobStatusByGUID Gets a job status by GUID.
func (j JobsOp) GetJobStatusByGUID(guid string) (string, error) {
	var status string
	const query = `SELECT status FROM jobs WHERE jobs.guid = $1`

	db, err := ConnectDB()
	if err != nil {
		return "", err
	}
	defer db.Close()

	if err := db.Get(&status, query, guid); err != nil {
		log.Error(err)
		return "", err
	}
	return status, nil
}

// GetJobStatusAndAttemptByGUID reads a job's status and current attempt token.
func (j JobsOp) GetJobStatusAndAttemptByGUID(guid string) (string, string, error) {
	var row struct {
		Status  string `db:"status"`
		Attempt string `db:"attempt"`
	}
	const query = `SELECT status, attempt FROM jobs WHERE jobs.guid = $1`

	db, err := ConnectDB()
	if err != nil {
		return "", "", err
	}
	defer db.Close()

	if err := db.Get(&row, query, guid); err != nil {
		log.Error(err)
		return "", "", err
	}
	return row.Status, row.Attempt, nil
}

// GetJobsCount Gets a count of all jobs.
func (j JobsOp) GetJobsCount() int {
	var count int
	const query = `SELECT COUNT(*) FROM jobs`

	db, err := ConnectDB()
	if err != nil {
		return 0
	}
	defer db.Close()

	if err := db.Get(&count, query); err != nil {
		log.Error(err)
	}
	return count
}

// Stats struct for displaying status and count of a job.
type Stats struct {
	Status string `db:"status" json:"status"`
	Count  int    `db:"count" json:"count"`
}

// GetJobsStats Gets a count of each status.
func (j JobsOp) GetJobsStats() (*[]Stats, error) {
	const query = `SELECT status, count(status) "count" FROM jobs GROUP BY status`

	s := []Stats{}
	db, err := ConnectDB()
	if err != nil {
		return &s, err
	}
	defer db.Close()

	if err := db.Select(&s, query); err != nil {
		log.Error(err)
		return &s, err
	}

	// Return every known status, including those with no rows.
	counts := map[string]int{}
	for _, v := range s {
		counts[v.Status] = v.Count
	}
	resp := []Stats{}
	for _, v := range types.JobStatuses {
		resp = append(resp, Stats{Status: v, Count: counts[v]})
	}
	return &resp, nil
}

// CreateJob creates a job in database.
func (j JobsOp) CreateJob(job types.Job) (*types.Job, error) {
	const query = `
      INSERT INTO
        jobs (guid,preset,status,source,destination,attempt)
      VALUES (:guid,:preset,:status,:source,:destination,:attempt)
      RETURNING id`

	db, err := ConnectDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return nil, err
	}

	stmt, err := tx.PrepareNamed(query)
	if err != nil {
		tx.Rollback()
		return nil, err
	}

	var id int64 // Returned ID.
	if err := stmt.QueryRowx(&job).Scan(&id); err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	job.ID = id
	return &job, nil
}

// CreateEncode creates encode in database.
func (j JobsOp) CreateEncode(ed types.Encode) (*types.Encode, error) {
	const query = `
      INSERT INTO
        encode (probe,options,progress,job_id)
      VALUES (:probe,:options,:progress,:job_id)
      RETURNING id`

	db, err := ConnectDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return nil, err
	}

	stmt, err := tx.PrepareNamed(query)
	if err != nil {
		tx.Rollback()
		return nil, err
	}

	var id int64 // Returned ID.
	if err := stmt.QueryRowx(&ed).Scan(&id); err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	ed.EncodeID = id
	return &ed, nil
}

// UpdateEncodeProbeByID Update encode probe by ID.
func (j JobsOp) UpdateEncodeProbeByID(id int64, jsonString string) error {
	const query = `UPDATE encode SET probe = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	if _, err := db.Exec(query, jsonString, id); err != nil {
		log.Error(err)
		return err
	}
	return nil
}

// UpdateEncodeOptionsByID Update encode options by ID.
func (j JobsOp) UpdateEncodeOptionsByID(id int64, options string) error {
	const query = `UPDATE encode SET options = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	if _, err := db.Exec(query, options, id); err != nil {
		log.Error(err)
		return err
	}
	return nil
}

// UpdateTransferProgressByID Update progress by ID.
func (j JobsOp) UpdateTransferProgressByID(id int64, progress float64) error {
	const query = `UPDATE encode SET progress = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	if _, err := db.Exec(query, progress, id); err != nil {
		log.Error(err)
		return err
	}
	return nil
}

// UpdateEncodeProgressByID Update progress, speed, and fps by ID.
func (j JobsOp) UpdateEncodeProgressByID(id int64, progress float64, speed string, fps float64) error {
	const query = `
        UPDATE encode
        SET progress = $1, speed = $2, fps = $3
        WHERE id = $4`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	if _, err := db.Exec(query, progress, speed, fps, id); err != nil {
		log.Error(err)
		return err
	}
	return nil
}

// UpdateJobByID Update job by ID.
func (j JobsOp) UpdateJobByID(id int, job types.Job) *types.Job {
	const query = `UPDATE jobs SET status = :status WHERE id = :id`

	db, err := ConnectDB()
	if err != nil {
		return &job
	}
	defer db.Close()

	if _, err := db.NamedExec(query, &job); err != nil {
		log.Error(err)
	}
	return &job
}

// UpdateJobStatusByID Update job by ID.
func (j JobsOp) UpdateJobStatusByID(id int, status string) error {
	const query = `UPDATE jobs SET status = $1 WHERE id = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	if _, err := db.Exec(query, status, id); err != nil {
		log.Error(err)
		return err
	}
	return nil
}

// UpdateJobStatusByGUID Update job status by GUID.
func (j JobsOp) UpdateJobStatusByGUID(guid string, status string) error {
	const query = `UPDATE jobs SET status = $1 WHERE guid = $2`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	if _, err := db.Exec(query, status, guid); err != nil {
		log.Error(err)
		return err
	}
	return nil
}

// ClaimJob atomically claims a queued or restarting job for an attempt.
func (j JobsOp) ClaimJob(guid string, attempt string) (bool, error) {
	return j.TransitionJob(guid, attempt,
		[]string{types.JobQueued, types.JobRestarting}, types.JobDownloading)
}

// TransitionJob performs a compare-and-set status change guarded by the
// attempt token and the expected current statuses.
func (j JobsOp) TransitionJob(guid string, attempt string, from []string, to string) (bool, error) {
	const query = `
      UPDATE jobs
      SET status = $1
      WHERE guid = $2
        AND attempt = $3
        AND status = ANY($4)`

	db, err := ConnectDB()
	if err != nil {
		return false, err
	}
	defer db.Close()

	res, err := db.Exec(query, to, guid, attempt, pq.Array(from))
	if err != nil {
		log.Error(err)
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// CancelJob atomically cancels an active job and invalidates its attempt.
func (j JobsOp) CancelJob(id int64, newAttempt string) (string, bool, error) {
	db, err := ConnectDB()
	if err != nil {
		return "", false, err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return "", false, err
	}

	var status string
	if err := tx.Get(&status, `SELECT status FROM jobs WHERE id = $1 FOR UPDATE`, id); err != nil {
		tx.Rollback()
		return "", false, err
	}

	// Cancel only applies to queued/executing jobs. A finished job is already
	// terminal, so this is a no-op that reports its status.
	if !types.IsActiveStatus(status) {
		if err := tx.Commit(); err != nil {
			return status, false, err
		}
		return status, false, nil
	}

	const update = `UPDATE jobs SET status = $1, attempt = $2 WHERE id = $3`
	if _, err := tx.Exec(update, types.JobCancelled, newAttempt, id); err != nil {
		tx.Rollback()
		return status, false, err
	}
	if err := tx.Commit(); err != nil {
		return status, false, err
	}
	return status, true, nil
}

// BeginRestart atomically starts a restart of a finished job.
func (j JobsOp) BeginRestart(id int64, newAttempt string) (string, bool, error) {
	db, err := ConnectDB()
	if err != nil {
		return "", false, err
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		return "", false, err
	}

	var status string
	if err := tx.Get(&status, `SELECT status FROM jobs WHERE id = $1 FOR UPDATE`, id); err != nil {
		tx.Rollback()
		return "", false, err
	}

	// Restart is only allowed once a job has finished (completed, error,
	// cancelled). This prevents a second execution instance for a job that is
	// still queued or running.
	if !types.IsFinishedStatus(status) {
		if err := tx.Commit(); err != nil {
			return status, false, err
		}
		return status, false, nil
	}

	const update = `UPDATE jobs SET status = $1, attempt = $2 WHERE id = $3`
	if _, err := tx.Exec(update, types.JobRestarting, newAttempt, id); err != nil {
		tx.Rollback()
		return status, false, err
	}
	if err := tx.Commit(); err != nil {
		return status, false, err
	}
	return status, true, nil
}

// RevertRestart rolls a restarting job back if enqueueing failed.
func (j JobsOp) RevertRestart(id int64, attempt string, to string) error {
	const query = `UPDATE jobs SET status = $1 WHERE id = $2 AND attempt = $3 AND status = $4`

	db, err := ConnectDB()
	if err != nil {
		return err
	}
	defer db.Close()

	if _, err := db.Exec(query, to, id, attempt, types.JobRestarting); err != nil {
		log.Error(err)
		return err
	}
	return nil
}

// ForceTerminal atomically sets a job to a terminal status while the attempt
// still owns it.
func (j JobsOp) ForceTerminal(id int64, attempt string, status string) (bool, error) {
	const query = `
      UPDATE jobs
      SET status = $1
      WHERE id = $2
        AND attempt = $3
        AND status = ANY($4)`

	db, err := ConnectDB()
	if err != nil {
		return false, err
	}
	defer db.Close()

	res, err := db.Exec(query, status, id, attempt, pq.Array(types.ActiveJobStatuses))
	if err != nil {
		log.Error(err)
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
