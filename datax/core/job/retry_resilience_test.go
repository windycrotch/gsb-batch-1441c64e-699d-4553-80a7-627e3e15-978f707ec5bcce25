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

package job

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Breeze0806/go-etl/config"
	"github.com/Breeze0806/go-etl/datax/common/plugin"
	"github.com/Breeze0806/go-etl/datax/common/plugin/loader"
	"github.com/Breeze0806/go-etl/datax/common/spi/reader"
	"github.com/Breeze0806/go-etl/datax/common/spi/writer"
	"github.com/Breeze0806/go-etl/datax/core/transport/exchange"
	"github.com/Breeze0806/go-etl/element"
)

// End-to-end resilience tests through the real job.Container entry point.
// Types use the jrRes prefix to avoid colliding with the package's existing
// help_test.go mocks.

const (
	jrResReaderName = "jrResE2EReader"
	jrResWriterName = "jrResE2EWriter"
)

var jrResFailure = errors.New("jrRes injected e2e failure")

type jrResScript struct {
	mu sync.Mutex

	readerStarts int
	writerStarts int
	written      int

	// failFirstWriterAttempts makes the first N StartWrite calls fail before
	// consuming any record.
	failFirstWriterAttempts int
	supportFailover         bool
	blockingReader          bool

	readStartedCh chan struct{}
	readStoppedCh chan struct{}
	onceStarted   sync.Once
	onceStopped   sync.Once
}

func newJRResScript(supportFailover, blockingReader bool, failFirst int) *jrResScript {
	return &jrResScript{
		supportFailover:         supportFailover,
		blockingReader:          blockingReader,
		failFirstWriterAttempts: failFirst,
		readStartedCh:           make(chan struct{}),
		readStoppedCh:           make(chan struct{}),
	}
}

func (s *jrResScript) incReader() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readerStarts++
}

func (s *jrResScript) incWriter() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writerStarts++
	return s.writerStarts
}

func (s *jrResScript) addWritten(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.written += n
}

func (s *jrResScript) snapshot() (readerStarts, writerStarts, written int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readerStarts, s.writerStarts, s.written
}

func (s *jrResScript) signalStarted() {
	s.onceStarted.Do(func() { close(s.readStartedCh) })
}

func (s *jrResScript) signalStopped() {
	s.onceStopped.Do(func() { close(s.readStoppedCh) })
}

// ---- reader ----

type jrResReaderJob struct{ *plugin.BaseJob }

func (j *jrResReaderJob) Init(ctx context.Context) error    { return nil }
func (j *jrResReaderJob) Destroy(ctx context.Context) error { return nil }
func (j *jrResReaderJob) Split(ctx context.Context, number int) ([]*config.JSON, error) {
	return []*config.JSON{testJSONFromString(`{}`)}, nil
}

type jrResReaderTask struct {
	*plugin.BaseTask
	s       *jrResScript
	records int
}

func (t *jrResReaderTask) Init(ctx context.Context) error    { return nil }
func (t *jrResReaderTask) Destroy(ctx context.Context) error { return nil }

func (t *jrResReaderTask) StartRead(ctx context.Context, sender plugin.RecordSender) error {
	t.s.incReader()
	if t.s.blockingReader {
		t.s.signalStarted()
		<-ctx.Done()
		t.s.signalStopped()
		return ctx.Err()
	}
	for i := 0; i < t.records; i++ {
		value := fmt.Sprintf("jrRes-record-%d", i)
		record := element.NewDefaultRecord()
		column := element.NewDefaultColumn(element.NewStringColumnValue(value), "name", len(value))
		if err := record.Add(column); err != nil {
			return err
		}
		if err := sender.SendWriter(record); err != nil {
			return err
		}
	}
	return sender.Terminate()
}

type jrResReaderPlugin struct {
	s       *jrResScript
	records int
}

func (p *jrResReaderPlugin) Job() reader.Job {
	return &jrResReaderJob{BaseJob: plugin.NewBaseJob()}
}

func (p *jrResReaderPlugin) Task() reader.Task {
	return &jrResReaderTask{BaseTask: plugin.NewBaseTask(), s: p.s, records: p.records}
}

// ---- writer ----

type jrResWriterJob struct{ *plugin.BaseJob }

func (j *jrResWriterJob) Init(ctx context.Context) error    { return nil }
func (j *jrResWriterJob) Destroy(ctx context.Context) error { return nil }
func (j *jrResWriterJob) Split(ctx context.Context, number int) ([]*config.JSON, error) {
	return []*config.JSON{testJSONFromString(`{}`)}, nil
}

type jrResWriterTask struct {
	*plugin.BaseTask
	s *jrResScript
}

func (t *jrResWriterTask) Init(ctx context.Context) error    { return nil }
func (t *jrResWriterTask) Destroy(ctx context.Context) error { return nil }

func (t *jrResWriterTask) SupportFailOver() bool { return t.s.supportFailover }

func (t *jrResWriterTask) StartWrite(ctx context.Context, receiver plugin.RecordReceiver) error {
	attempt := t.s.incWriter()
	if attempt <= t.s.failFirstWriterAttempts {
		return jrResFailure
	}
	count := 0
	for {
		record, err := receiver.GetFromReader()
		if err != nil {
			switch {
			case errors.Is(err, exchange.ErrTerminate),
				errors.Is(err, exchange.ErrShutdown),
				errors.Is(err, exchange.ErrEmpty):
				t.s.addWritten(count)
				if errors.Is(err, exchange.ErrEmpty) && ctx.Err() != nil {
					return ctx.Err()
				}
				return nil
			default:
				return err
			}
		}
		_ = record
		count++
	}
}

type jrResWriterPlugin struct{ s *jrResScript }

func (p *jrResWriterPlugin) Job() writer.Job {
	return &jrResWriterJob{BaseJob: plugin.NewBaseJob()}
}

func (p *jrResWriterPlugin) Task() writer.Task {
	return &jrResWriterTask{BaseTask: plugin.NewBaseTask(), s: p.s}
}

// ---- config / helpers ----

func jrResJobConfig(jobID int64, maxRetry int64, retryMs int64) *config.JSON {
	return testJSONFromString(fmt.Sprintf(`{
		"core": {
			"container": {
				"job": {"id": %d, "reportInterval": 60},
				"taskGroup": {
					"id": 0,
					"reportInterval": 60,
					"maxWorkerNumber": 4
				},
				"task": {
					"failover": {
						"retryIntervalInMsec": %d,
						"maxRetryTimes": %d
					}
				}
			}
		},
		"job": {
			"setting": {"speed": {"channel": 1}},
			"content": [
				{
					"reader": {"name": %q, "parameter": {}},
					"writer": {"name": %q, "parameter": {}},
					"transformer": ["1"]
				}
			]
		}
	}`, jobID, retryMs, maxRetry, jrResReaderName, jrResWriterName))
}

func jrResRegister(t *testing.T, s *jrResScript, records int) {
	t.Helper()
	resetLoader()
	t.Cleanup(resetLoader)
	loader.RegisterReader(jrResReaderName, &jrResReaderPlugin{s: s, records: records})
	loader.RegisterWriter(jrResWriterName, &jrResWriterPlugin{s: s})
}

func jrResRunStart(t *testing.T, c *Container, timeout time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.Start() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("job Container.Start did not return within %v", timeout)
		return nil
	}
}

func jrResWaitSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestJobContainer_RetryExhausted_FailsWithTaskID verifies A6 through the real
// job.Container entry: a task whose writer always fails and supports failover
// exhausts retries, and the job returns a non-nil error that locates the task
// (jobId-taskGroupId-taskId key).
func TestJobContainer_RetryExhausted_FailsWithTaskID(t *testing.T) {
	const jobID int64 = 909
	s := newJRResScript(true, false, 100) // every writer attempt fails
	jrResRegister(t, s, 8)

	c, err := NewContainer(context.Background(), jrResJobConfig(jobID, 1, 5))
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}
	err = jrResRunStart(t, c, 30*time.Second)
	if err == nil {
		t.Fatal("job Start should fail when a task exhausts retries")
	}
	msg := err.Error()
	wantKey := fmt.Sprintf("%d-0-0", jobID) // jobID, group index 0, merged taskId 0
	if !strings.Contains(msg, wantKey) {
		t.Errorf("job error %q does not contain task key %q", msg, wantKey)
	}
	if !strings.Contains(msg, "retry exhausted") {
		t.Errorf("job error %q should mention retry exhaustion", msg)
	}
	_, writerStarts, _ := s.snapshot()
	if writerStarts != 2 {
		t.Errorf("writer attempts = %d, want 2 (initial + maxRetryTimes=1)", writerStarts)
	}
}

// TestJobContainer_RetrySucceeds_StatsConsistent verifies A2/A1 through the
// real job entry: the first writer attempt fails, the retry succeeds and the
// published job metrics carry the exact number of synchronized records.
func TestJobContainer_RetrySucceeds_StatsConsistent(t *testing.T) {
	const jobID int64 = 910
	const records = 8
	s := newJRResScript(true, false, 1) // only the first attempt fails
	jrResRegister(t, s, records)

	c, err := NewContainer(context.Background(), jrResJobConfig(jobID, 2, 5))
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}
	if err := jrResRunStart(t, c, 30*time.Second); err != nil {
		t.Fatalf("job Start should succeed after retry: %v", err)
	}
	readerStarts, writerStarts, written := s.snapshot()
	if readerStarts != 2 {
		t.Errorf("reader starts = %d, want 2 (each attempt re-reads)", readerStarts)
	}
	if writerStarts != 2 {
		t.Errorf("writer starts = %d, want 2", writerStarts)
	}
	if written != records {
		t.Errorf("writer written records = %d, want %d (no double counting)", written, records)
	}
	metricsJSON := c.Metrics().JSON().String()
	if !strings.Contains(metricsJSON, fmt.Sprintf(`"totalRecord":%d`, records)) {
		t.Errorf("job metrics should contain totalRecord=%d, got %s", records, metricsJSON)
	}
}

// TestJobContainer_Cancel_ReturnsCanceled verifies the job-level cancellation
// contract: canceling the job context while a task is running makes Start
// return an error recognizable via errors.Is(context.Canceled), and no new
// task reader starts afterwards.
func TestJobContainer_Cancel_ReturnsCanceled(t *testing.T) {
	const jobID int64 = 911
	s := newJRResScript(true, true, 0) // blocking reader
	jrResRegister(t, s, 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := NewContainer(ctx, jrResJobConfig(jobID, 5, 5000))
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- c.Start() }()
	jrResWaitSignal(t, s.readStartedCh, 10*time.Second, "blocking reader start")
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("job Start error = %v, want an error wrapping context.Canceled", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("job Start did not return after cancellation")
	}

	jrResWaitSignal(t, s.readStoppedCh, 5*time.Second, "reader observe cancellation")
	time.Sleep(200 * time.Millisecond)
	readerStarts, writerStarts, _ := s.snapshot()
	if readerStarts != 1 {
		t.Errorf("reader starts after cancel = %d, want 1", readerStarts)
	}
	if writerStarts > 1 {
		t.Errorf("writer starts after cancel = %d, want at most 1", writerStarts)
	}
}
