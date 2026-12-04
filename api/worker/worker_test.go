package worker

import (
	"sync"
	"testing"

	"github.com/alfg/openencoder/api/jobs"
	"github.com/alfg/openencoder/api/types"
	"github.com/gocraft/work"
)

// TestMessageFromJobExtractsArgs verifies the queue payload maps onto the
// lifecycle message, including the attempt token.
func TestMessageFromJobExtractsArgs(t *testing.T) {
	job := &work.Job{
		Name: "encode",
		Args: map[string]interface{}{
			"guid":        "g1",
			"attempt":     "a1",
			"preset":      "p",
			"source":      "s",
			"destination": "d",
		},
	}

	msg := messageFromJob(job)
	want := jobs.Message{GUID: "g1", Attempt: "a1", Preset: "p", Source: "s", Destination: "d"}
	if msg != want {
		t.Fatalf("got %+v, want %+v", msg, want)
	}
}

// TestMessageFromJobMissingAttempt covers a legacy/malformed message with no
// attempt token: it must produce an empty attempt, which the lifecycle drops.
func TestMessageFromJobMissingAttempt(t *testing.T) {
	job := &work.Job{Name: "encode", Args: map[string]interface{}{"guid": "g1"}}
	msg := messageFromJob(job)
	if msg.Attempt != "" {
		t.Fatalf("expected empty attempt, got %q", msg.Attempt)
	}
}

// TestPipelineStageImplementsStage asserts the production pipeline satisfies the
// lifecycle's Stage seam.
func TestPipelineStageImplementsStage(t *testing.T) {
	var _ jobs.Stage = (*pipelineStage)(nil)
}

// fakeWorkerStore is a minimal jobs.Store for driving the real handleJobMessage
// path without Postgres.
type fakeWorkerStore struct {
	mu      sync.Mutex
	status  string
	attempt string
	guid    string
	claimed bool
}

func (s *fakeWorkerStore) GetJobByGUID(guid string) (*types.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &types.Job{
		GUID: guid, Status: s.status, Attempt: s.attempt,
		Encode: types.Encode{EncodeID: 7},
	}, nil
}

func (s *fakeWorkerStore) GetJobStatusByGUID(guid string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, nil
}

func (s *fakeWorkerStore) GetJobStatusAndAttemptByGUID(guid string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, s.attempt, nil
}

func (s *fakeWorkerStore) UpdateJobStatusByID(id int, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
	return nil
}

func (s *fakeWorkerStore) ClaimJob(guid string, attempt string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempt != attempt || (s.status != types.JobQueued && s.status != types.JobRestarting) {
		return false, nil
	}
	s.status = types.JobDownloading
	return true, nil
}

func (s *fakeWorkerStore) TransitionJob(guid string, attempt string, from []string, to string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempt != attempt {
		return false, nil
	}
	for _, f := range from {
		if s.status == f {
			s.status = to
			return true, nil
		}
	}
	return false, nil
}

func (s *fakeWorkerStore) UpdateEncodeProbeByID(id int64, jsonString string) error { return nil }
func (s *fakeWorkerStore) UpdateEncodeOptionsByID(id int64, options string) error  { return nil }
func (s *fakeWorkerStore) UpdateEncodeProgressByID(id int64, progress float64, speed string, fps float64) error {
	return nil
}

func (s *fakeWorkerStore) set(status, attempt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
	s.attempt = attempt
}

var _ jobs.Store = (*fakeWorkerStore)(nil)

// fakeWorkerStage records stage calls for the worker integration test.
type fakeWorkerStage struct {
	mu       sync.Mutex
	down     int
	probe    int
	encode   int
	upload   int
	cleanup  int
	encodeFn func(cancelled func() bool) error
}

func (s *fakeWorkerStage) Download(job *types.Job) error {
	s.mu.Lock()
	s.down++
	s.mu.Unlock()
	return nil
}

func (s *fakeWorkerStage) Probe(job types.Job) (string, error) {
	s.mu.Lock()
	s.probe++
	s.mu.Unlock()
	return "{}", nil
}

func (s *fakeWorkerStage) Encode(job types.Job, probeJSON string, cancelled func() bool) error {
	s.mu.Lock()
	s.encode++
	_ = s.encodeFn
	s.mu.Unlock()
	if s.encodeFn != nil {
		return s.encodeFn(cancelled)
	}
	if cancelled() {
		return jobs.ErrCancelled
	}
	return nil
}

func (s *fakeWorkerStage) Upload(job types.Job) error {
	s.mu.Lock()
	s.upload++
	s.mu.Unlock()
	return nil
}

func (s *fakeWorkerStage) Cleanup(job types.Job) error {
	s.mu.Lock()
	s.cleanup++
	s.mu.Unlock()
	return nil
}

var _ jobs.Stage = (*fakeWorkerStage)(nil)

// TestHandleMessageWithStoreRunsCancelledQueuedJobDropped drives the worker's
// real message handler against a job cancelled before it ran: no stage may run.
func TestHandleMessageWithStoreRunsCancelledQueuedJobDropped(t *testing.T) {
	store := &fakeWorkerStore{}
	store.set(types.JobCancelled, "a1")
	stage := &fakeWorkerStage{}

	res, err := jobs.HandleMessage(store, stage, nil, jobs.Message{
		GUID: "g1", Attempt: "a1", Preset: "p", Source: "s", Destination: "d",
	})
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.Ignored {
		t.Fatalf("expected cancelled message to be ignored, got %+v", res)
	}
	if stage.down+stage.probe+stage.encode+stage.upload != 0 {
		t.Fatalf("cancelled message ran a stage")
	}
}

// TestHandleMessageWithStoreRunsOnceForDuplicateMessages drives duplicate queue
// deliveries through the real handler and asserts exactly one run.
func TestHandleMessageWithStoreRunsOnceForDuplicateMessages(t *testing.T) {
	store := &fakeWorkerStore{}
	store.set(types.JobQueued, "a1")
	msg := jobs.Message{GUID: "g1", Attempt: "a1", Preset: "p", Source: "s", Destination: "d"}

	first := &fakeWorkerStage{}
	if res, err := jobs.HandleMessage(store, first, nil, msg); err != nil || res.FinalStatus != types.JobCompleted {
		t.Fatalf("first handle: %+v err=%v", res, err)
	}

	second := &fakeWorkerStage{}
	if res, err := jobs.HandleMessage(store, second, nil, msg); err != nil || !res.Ignored {
		t.Fatalf("duplicate handle should be ignored: %+v err=%v", res, err)
	}
	if second.down+second.probe+second.encode+second.upload != 0 {
		t.Fatal("duplicate delivery ran a stage")
	}
}
