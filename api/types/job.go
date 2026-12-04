package types

import (
	"database/sql"
	"encoding/json"
)

// Job status types.
const (
	JobQueued      = "queued"
	JobDownloading = "downloading"
	JobProbing     = "probing"
	JobEncoding    = "encoding"
	JobUploading   = "uploading"
	JobCompleted   = "completed"
	JobError       = "error"
	JobCancelled   = "cancelled"
	JobRestarting  = "restarting"
)

// JobStatuses All job status types.
var JobStatuses = []string{
	JobQueued,
	JobDownloading,
	JobProbing,
	JobEncoding,
	JobUploading,
	JobCompleted,
	JobError,
	JobCancelled,
	JobRestarting,
}

// ActiveJobStatuses are the statuses of a job that is either waiting to run or
// currently executing. A job in one of these statuses owns a live execution
// attempt and may still be cancelled.
var ActiveJobStatuses = []string{
	JobQueued,
	JobDownloading,
	JobProbing,
	JobEncoding,
	JobUploading,
	JobRestarting,
}

// FinishedJobStatuses are the statuses of a job that is no longer executing.
// Only a finished job may be restarted.
var FinishedJobStatuses = []string{
	JobCompleted,
	JobError,
	JobCancelled,
}

// IsActiveStatus reports whether status means the job is queued or executing.
func IsActiveStatus(status string) bool {
	for _, s := range ActiveJobStatuses {
		if s == status {
			return true
		}
	}
	return false
}

// IsFinishedStatus reports whether status means the job has finished running.
func IsFinishedStatus(status string) bool {
	for _, s := range FinishedJobStatuses {
		if s == status {
			return true
		}
	}
	return false
}

// Job describes the job info.
type Job struct {
	ID          int64  `db:"id" json:"id"`
	GUID        string `db:"guid" json:"guid"`
	Preset      string `db:"preset" json:"preset"`
	CreatedDate string `db:"created_date" json:"created_date"`
	Status      string `db:"status" json:"status"`
	Source      string `db:"source" json:"source"`
	Destination string `db:"destination" json:"destination"`

	// Attempt identifies the single live execution instance of this job. It is
	// minted when the job is created or restarted and rotated on cancel. Queue
	// messages carry it, and every worker-side state change is a compare-and-set
	// on (guid, attempt, status), so stale queue copies and stale workers can
	// never run or overwrite the current instance.
	Attempt string `db:"attempt" json:"attempt,omitempty"`

	// EncodeData.
	Encode `db:"encode"`

	LocalSource      string `json:"local_source,omitempty"`
	LocalDestination string `json:"local_destination,omitempty"`
	Streaming        bool   `json:"streaming"`
}

// Encode describes the encode data.
type Encode struct {
	EncodeID int64       `db:"id" json:"-"`
	JobID    int64       `db:"job_id" json:"-"`
	Probe    NullString  `db:"probe" json:"probe,omitempty"`
	Options  NullString  `db:"options" json:"options,omitempty"`
	Progress NullFloat64 `db:"progress" json:"progress,omitempty"`
	Speed    NullString  `db:"speed" json:"speed"`
	FPS      NullFloat64 `db:"fps" json:"fps"`
}

// NullString is an alias for sql.NullString data type
type NullString struct {
	sql.NullString
}

// MarshalJSON for NullString
func (ns *NullString) MarshalJSON() ([]byte, error) {
	if !ns.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(ns.String)
}

// NullInt64 is an alias for sql.NullInt64 data type
type NullInt64 struct {
	sql.NullInt64
}

// MarshalJSON for NullInt64
func (ni *NullInt64) MarshalJSON() ([]byte, error) {
	if !ni.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(ni.Int64)
}

// NullFloat64 is an alias for sql.NullFloat64 data type
type NullFloat64 struct {
	sql.NullFloat64
}

// MarshalJSON for NullFloat64
func (nf *NullFloat64) MarshalJSON() ([]byte, error) {
	if !nf.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(nf.Float64)
}

// NewNullString builds a valid NullString.
func NewNullString(s string) NullString {
	return NullString{NullString: sql.NullString{String: s, Valid: true}}
}

// NewNullFloat64 builds a valid NullFloat64.
func NewNullFloat64(f float64) NullFloat64 {
	return NullFloat64{NullFloat64: sql.NullFloat64{Float64: f, Valid: true}}
}
