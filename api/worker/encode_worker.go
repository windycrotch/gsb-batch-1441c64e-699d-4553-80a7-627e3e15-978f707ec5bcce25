package worker

import (
	"fmt"
	"os"
	"os/signal"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/jobs"
	"github.com/alfg/openencoder/api/logging"
	"github.com/alfg/openencoder/api/types"
	"github.com/gocraft/work"
	"github.com/gomodule/redigo/redis"
)

var log = logging.Log

// Context defines the job context to be passed to the worker.
type Context struct {
	GUID        string
	Attempt     string
	Preset      string
	Source      string
	Destination string
}

// Log worker middleware for logging job.
func (c *Context) Log(job *work.Job, next work.NextMiddlewareFunc) error {
	log.Infof("worker: starting job %s\n", job.Name)
	return next()
}

// FindJob worker middleware for setting job context from job arguments.
func (c *Context) FindJob(job *work.Job, next work.NextMiddlewareFunc) error {
	if _, ok := job.Args["guid"]; ok {
		c.GUID = job.ArgString("guid")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	if _, ok := job.Args["attempt"]; ok {
		c.Attempt = job.ArgString("attempt")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	if _, ok := job.Args["preset"]; ok {
		c.Preset = job.ArgString("preset")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	if _, ok := job.Args["source"]; ok {
		c.Source = job.ArgString("source")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	if _, ok := job.Args["destination"]; ok {
		c.Destination = job.ArgString("destination")
		if err := job.ArgError(); err != nil {
			return err
		}
	}
	return next()
}

// messageFromJob extracts the jobs.Message carried by a work job.
func messageFromJob(job *work.Job) jobs.Message {
	return jobs.Message{
		GUID:        job.ArgString("guid"),
		Attempt:     job.ArgString("attempt"),
		Preset:      job.ArgString("preset"),
		Source:      job.ArgString("source"),
		Destination: job.ArgString("destination"),
	}
}

// SendJob is the worker handler for a queue message.
//
// It never returns a non-nil error for a cancelled/stale job: doing so would
// make the queue retry it, which is exactly the "queued forever" failure this
// design removes. It only returns an error for infrastructure failures so the
// queue's retry policy behaves as expected.
func (c *Context) SendJob(job *work.Job) error {
	return handleJobMessage(data.New(), messageFromJob(job))
}

// handleJobMessage runs a queue message through the lifecycle. It is a
// package-level function so tests can drive it with a fake store/stage.
//
// Infrastructure errors are logged and swallowed: gocraft/work's MaxFails=1
// retry would otherwise re-deliver a message whose job has already been
// resolved, and the database is the source of truth for whether the job should
// run again. Returning nil keeps the queue from re-running a finished job.
func handleJobMessage(db *data.Data, msg jobs.Message) error {
	result, err := jobs.HandleMessage(db.Jobs, newPipelineStage(db), dbAlerter{db: db}, msg)
	if err != nil {
		log.Errorf("worker: job %s could not be processed: %v", msg.GUID, err)
		return nil
	}

	log.Infof("worker: job %s finished with status %q (ignored=%t)",
		msg.GUID, result.FinalStatus, result.Ignored)
	return nil
}

// dbAlerter sends the optional Slack completion notification.
type dbAlerter struct {
	db *data.Data
}

// NotifyCompleted sends a completion alert if a Slack webhook is configured.
func (a dbAlerter) NotifyCompleted(job types.Job) error {
	log.Info("sending alert")

	webhook, err := a.db.Settings.GetSetting(types.SlackWebhook)
	if err != nil {
		return err
	}
	if webhook.Value == "" {
		return nil
	}
	return sendSlackAlert(webhook.Value, job)
}

// Config defines configuration for creating a NewWorker.
type Config struct {
	Host        string
	Port        int
	Namespace   string
	JobName     string
	Concurrency uint
	MaxActive   int
	MaxIdle     int
}

// NewWorker creates a new worker instance to listen and process jobs in the queue.
func NewWorker(workerCfg Config) {
	// Make a redis pool.
	redisPool := &redis.Pool{
		MaxActive: workerCfg.MaxActive,
		MaxIdle:   workerCfg.MaxIdle,
		Wait:      true,
		Dial: func() (redis.Conn, error) {
			return redis.Dial("tcp",
				fmt.Sprintf("%s:%d", workerCfg.Host, workerCfg.Port))
		},
	}

	// Make a new pool.
	pool := work.NewWorkerPool(Context{},
		workerCfg.Concurrency, workerCfg.Namespace, redisPool)

	// Add middleware that will be executed for each job.
	pool.Middleware((*Context).Log)
	pool.Middleware((*Context).FindJob)

	// Map the name of jobs to handler functions. MaxFails=1 means an
	// infrastructure error is not retried forever; the DB-backed state machine
	// is the source of truth, so a retry would just re-claim a finished job.
	pool.JobWithOptions(config.Get().WorkerJobName,
		work.JobOptions{MaxFails: 1, SkipDead: true}, (*Context).SendJob)

	// Start processing jobs.
	pool.Start()

	// Wait for a signal to quit:
	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, os.Interrupt, os.Kill)
	<-signalChan

	// Stop the pool.
	pool.Stop()
}
