package server

import (
	"errors"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/jobs"
	"github.com/gocraft/work"
)

// enqueueAdapter adapts a work.Enqueuer to jobs.Queue. Queue messages carry the
// job's attempt token so worker-side handlers can detect stale copies.
type enqueueAdapter struct {
	enqueuer *work.Enqueuer
}

func (e enqueueAdapter) Enqueue(msg jobs.Message) error {
	if e.enqueuer == nil {
		return errors.New("queue is not configured")
	}
	_, err := e.enqueuer.Enqueue(config.Get().WorkerJobName, work.Q{
		"guid":        msg.GUID,
		"attempt":     msg.Attempt,
		"preset":      msg.Preset,
		"source":      msg.Source,
		"destination": msg.Destination,
	})
	return err
}

var _ jobs.Queue = enqueueAdapter{}

// queueOverride lets tests substitute the queue. Production leaves it nil and
// gets the real work.Enqueuer-backed adapter.
var queueOverride jobs.Queue

// jobQueue returns the queue the job lifecycle should use.
func jobQueue() jobs.Queue {
	if queueOverride != nil {
		return queueOverride
	}
	return enqueueAdapter{enqueuer}
}

// storeOverride lets tests substitute the job store. Production leaves it nil
// and uses the real Postgres-backed data layer.
var storeOverride jobs.ControlStore

// jobStore returns the store the job lifecycle should use.
func jobStore() jobs.ControlStore {
	if storeOverride != nil {
		return storeOverride
	}
	return data.New().Jobs
}

// dataOverride lets tests substitute the whole data layer (for endpoints that
// need settings or encode lookups in addition to jobs).
var dataOverride *data.Data

// jobData returns the data layer used by job read endpoints.
func jobData() *data.Data {
	if dataOverride != nil {
		return dataOverride
	}
	return data.New()
}
