// Copyright 2020 the go-etl Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package taskgroup

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Breeze0806/go-etl/config"
	coreconst "github.com/Breeze0806/go-etl/datax/common/config/core"
	"github.com/Breeze0806/go-etl/datax/common/plugin/loader"
	"github.com/Breeze0806/go-etl/datax/common/spi/reader"
	"github.com/Breeze0806/go-etl/datax/common/spi/writer"
	"github.com/Breeze0806/go-etl/datax/core/taskgroup/runner"
	"github.com/Breeze0806/go-etl/datax/core/transport/channel"
	"github.com/Breeze0806/go-etl/datax/core/transport/exchange"
	"github.com/pingcap/errors"
	"go.uber.org/atomic"
)

// Stats - Information or metrics related to the task's execution
type Stats struct {
	TaskID  int64             `json:"taskID"`
	Channel channel.StatsJSON `json:"channel"`
}

type taskExecer struct {
	Err error

	taskConf    *config.JSON // Task JSON Configuration - Configuration for a task in JSON format
	taskID      int64        // Task ID - Unique identifier for the task
	jobID       int64        // Job ID - Unique identifier for the job
	taskGroupID int64        // Task Group ID - Unique identifier for the task group
	ctx         context.Context
	key         string

	readTask  reader.Task
	writeTask writer.Task

	// Retry policy configured by the owning Container. retryMaxCount is the
	// maximum number of retries (the initial execution is not a retry), and
	// retryInterval is the backoff between attempts.
	retryMaxCount int32
	retryInterval time.Duration

	attemptCount *atomic.Int32 // Number of attempts started for this task

	// attemptMu guards the resources of the active attempt.
	attemptMu sync.Mutex
	attempt   *attemptRun

	// Compatibility mirrors of the active attempt resources. They are updated
	// whenever a new attempt starts and are safe to read through Stats.
	channel      *channel.Channel // Log Channel - Channel used for logging task-related information
	writerRunner runner.Runner    // Write Runner - Component responsible for writing operations in the task
	readerRunner runner.Runner    // Read Runner - Component responsible for executing the main operations of the task
	exchanger    *exchange.RecordExchanger
}

// attemptRun bundles all resources owned by a single execution attempt.
// Every retry creates a fresh attemptRun (and therefore a fresh channel and
// exchanger), so records and channel statistics of a failed attempt can never
// be counted twice or read as dirty data by the next attempt.
type attemptRun struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	errs   chan error

	ch *channel.Channel
	ex *exchange.RecordExchanger
	rd runner.Runner
	wr runner.Runner

	releaseOnce sync.Once
}

// release cancels the attempt context, waits for both read/write runner
// goroutines (including their Destroy hooks) to stop, marks the exchanger
// shutdown and closes the channel. It is safe to call concurrently and more
// than once.
func (a *attemptRun) release() {
	a.releaseOnce.Do(func() {
		a.cancel()
		a.wg.Wait()
		_ = a.ex.Shutdown()
		a.ch.Close()
	})
}

// newTaskExecer - Creates a new task executor based on the context (ctx), task
// configuration (taskConf), job ID, task group ID and the initial attempt
// count. It will report an error if the task ID does not exist, or if the
// configured writer or reader does not exist.
func newTaskExecer(ctx context.Context, taskConf *config.JSON,
	jobID, taskGroupID int64, attemptCount int) (t *taskExecer, err error) {
	t = &taskExecer{
		taskConf:      taskConf,
		ctx:           ctx,
		jobID:         jobID,
		taskGroupID:   taskGroupID,
		retryMaxCount: 1,
		attemptCount:  atomic.NewInt32(int32(attemptCount)),
	}

	t.taskID, err = taskConf.GetInt64(coreconst.TaskID)
	if err != nil {
		return nil, err
	}
	t.key = fmt.Sprintf("%v-%v-%v", jobID, taskGroupID, t.taskID)
	readName, writeName := "", ""
	readName, err = taskConf.GetString(coreconst.JobReaderName)
	if err != nil {
		return nil, err
	}

	writeName, err = taskConf.GetString(coreconst.JobWriterName)
	if err != nil {
		return nil, err
	}

	var readConf, writeConf *config.JSON
	readConf, err = taskConf.GetConfig(coreconst.JobReaderParameter)
	if err != nil {
		return nil, err
	}

	writeConf, err = taskConf.GetConfig(coreconst.JobWriterParameter)
	if err != nil {
		return nil, err
	}

	readTask, ok := loader.LoadReaderTask(readName)
	if !ok {
		return nil, errors.Errorf("reader task name (%v) does not exist", readName)
	}
	readTask.SetJobID(jobID)
	readTask.SetTaskGroupID(taskGroupID)
	readTask.SetTaskID(t.taskID)
	readTask.SetPluginJobConf(readConf)
	readTask.SetPeerPluginName(writeName)
	readTask.SetPeerPluginJobConf(writeConf)
	t.readTask = readTask

	writeTask, ok := loader.LoadWriterTask(writeName)
	if !ok {
		return nil, errors.Errorf("writer task name (%v) does not exist", writeName)
	}
	writeTask.SetJobID(jobID)
	writeTask.SetTaskGroupID(taskGroupID)
	writeTask.SetTaskID(t.taskID)
	writeTask.SetPluginJobConf(writeConf)
	writeTask.SetPeerPluginName(readName)
	writeTask.SetPeerPluginJobConf(readConf)
	t.writeTask = writeTask

	return
}

// AttemptCount - Number of attempts started for the task
func (t *taskExecer) AttemptCount() int32 {
	return t.attemptCount.Load()
}

// Do - Executes the read/write task and drives bounded failover retries.
//
// A failed attempt is retried only when the writer declares
// SupportFailOver and the number of retries already used is below the
// configured maximum. Before every retry the previous attempt's read/write
// resources are fully released and a fresh, independently counted channel is
// used. Cancellation of t.ctx stops running attempts, interrupts retry
// backoff and suppresses any further retry; the returned error is the
// context cancellation error so callers can recognize cancellation via
// errors.Is/== context.Canceled.
//
// Do implements schedule.Task and is invoked by the task group scheduler.
func (t *taskExecer) Do() error {
	log.Debugf("taskExecer %v start to do", t.key)
	defer log.Debugf("taskExecer %v end to do", t.key)

	maxRetries := t.retryMaxCount
	if maxRetries < 0 {
		maxRetries = 0
	}
	retryInterval := t.retryInterval
	if retryInterval < 0 {
		retryInterval = 0
	}

	var lastErr error
	for attempt := int32(1); ; attempt++ {
		// Do not start a new attempt when the owning context is already
		// canceled (this covers queued tasks picked up after cancellation).
		if err := t.ctx.Err(); err != nil {
			return err
		}
		t.attemptCount.Inc()

		attemptErr := t.runAttempt()
		if attemptErr == nil {
			return nil
		}
		lastErr = attemptErr
		log.Errorf("taskExecer %v attempt(%v) fail, err: %v", t.Key(), attempt, attemptErr)

		// Cancellation has priority over retry decisions: once the context is
		// done no new retry may be scheduled.
		if err := t.ctx.Err(); err != nil {
			return err
		}

		// Retry only when the write side explicitly supports failover and the
		// retry budget is not exhausted.
		if !t.WriterSuportFailOverport() || attempt-1 >= maxRetries {
			return t.exhaustedError(attempt, maxRetries, lastErr)
		}

		if !t.waitRetryInterval(retryInterval) {
			return t.ctx.Err()
		}
	}
}

// runAttempt executes a single read/write attempt with fresh resources and
// guarantees that all resources of the attempt are released before it returns.
func (t *taskExecer) runAttempt() error {
	attemptCtx, cancel := context.WithCancel(t.ctx)
	ar := &attemptRun{
		cancel: cancel,
		errs:   make(chan error, 2),
	}
	// The record channel is bound to the attempt context so that canceling the
	// attempt unblocks producers/consumers parked on the channel.
	ar.ch = channel.NewChannel(attemptCtx, t.taskConf)
	ar.ex = exchange.NewRecordExchangerWithoutTransformer(ar.ch)
	ar.rd = runner.NewReader(t.readTask, ar.ex, t.key)
	ar.wr = runner.NewWriter(t.writeTask, ar.ex, t.key)

	ar.wg.Add(2)
	t.publishAttempt(ar)

	log.Debugf("taskExecer %v attempt start to run writer", t.key)
	go func() {
		defer ar.wg.Done()
		if runErr := ar.wr.Run(attemptCtx); runErr != nil {
			log.Errorf("writer task(%v) fail, err: %v", t.Key(), runErr)
			ar.errs <- runErr
			return
		}
		ar.errs <- nil
	}()

	log.Debugf("taskExecer %v attempt start to run reader", t.key)
	go func() {
		defer ar.wg.Done()
		if runErr := ar.rd.Run(attemptCtx); runErr != nil {
			log.Errorf("reader task(%v) fail, err: %v", t.Key(), runErr)
			ar.errs <- runErr
			return
		}
		ar.errs <- nil
	}()

	outcome := t.waitAttemptResult(ar)

	// Fully release the previous read/write resources before the caller (the
	// retry loop) either backs off or gives up.
	ar.release()
	return outcome
}

// waitAttemptResult waits for both runners to finish successfully or for the
// first runner error. Cancellation of the owning context aborts the wait.
func (t *taskExecer) waitAttemptResult(ar *attemptRun) error {
	completed := 0
	for {
		select {
		case runErr := <-ar.errs:
			if runErr != nil {
				return runErr
			}
			completed++
			if completed == 2 {
				return nil
			}
		case <-t.ctx.Done():
			return t.ctx.Err()
		}
	}
}

// waitRetryInterval waits for the retry backoff. It returns false when the
// owning context is canceled while waiting.
func (t *taskExecer) waitRetryInterval(interval time.Duration) bool {
	if interval == 0 {
		select {
		case <-t.ctx.Done():
			return false
		default:
			return true
		}
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-t.ctx.Done():
		return false
	}
}

func (t *taskExecer) publishAttempt(ar *attemptRun) {
	t.attemptMu.Lock()
	defer t.attemptMu.Unlock()
	t.attempt = ar
	t.channel = ar.ch
	t.exchanger = ar.ex
	t.readerRunner = ar.rd
	t.writerRunner = ar.wr
}

func (t *taskExecer) exhaustedError(attempt, maxRetries int32, cause error) error {
	return errors.Errorf(
		"datax sync task failed after retry exhausted: key=%s jobId=%d taskGroupId=%d taskId=%d attempts=%d maxRetryTimes=%d cause=%v",
		t.key, t.jobID, t.taskGroupID, t.taskID, attempt, maxRetries, cause)
}

// Key - A keyword or identifier used in the context of the task, formatted
// as jobID-taskGroupID-taskID and stable across retries.
func (t *taskExecer) Key() string {
	return t.key
}

// WriterSuportFailOverport - Indicates whether the writer supports failover
// or error retry mechanisms. The misspelled name is kept for compatibility
// with the existing call sites and tests.
func (t *taskExecer) WriterSuportFailOverport() bool {
	return t.WriterSupportsFailOver()
}

// WriterSupportsFailOver reports whether the configured writer task declares
// support for failure retry.
func (t *taskExecer) WriterSupportsFailOver() bool {
	return t.writeTask != nil && t.writeTask.SupportFailOver()
}

// Shutdown cancels and releases the resources of the active attempt. It is
// safe to call concurrently and multiple times; the attempt's own release
// once-guard makes the cleanup idempotent.
func (t *taskExecer) Shutdown() {
	log.Debugf("taskExecer %v starts to shutdown", t.key)
	defer log.Debugf("taskExecer %v ends to shutdown", t.key)
	t.attemptMu.Lock()
	ar := t.attempt
	t.attemptMu.Unlock()
	if ar != nil {
		ar.release()
	}
}

// Get Stats - Retrieves the statistical information related to the current
// (latest) attempt's channel. Because every attempt uses a fresh channel,
// TotalRecord/TotalByte never accumulate the same batch more than once.
func (t *taskExecer) Stats() Stats {
	t.attemptMu.Lock()
	ch := t.channel
	t.attemptMu.Unlock()
	var channelStats channel.StatsJSON
	if ch != nil {
		channelStats = ch.StatsJSON()
	}
	return Stats{
		TaskID:  t.taskID,
		Channel: channelStats,
	}
}
