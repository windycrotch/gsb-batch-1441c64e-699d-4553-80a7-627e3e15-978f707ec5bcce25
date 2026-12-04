package jobs_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alfg/openencoder/api/jobs"
	"github.com/alfg/openencoder/api/types"
)

// fakeStage is a jobs.Stage double that records which stages ran and lets a
// test observe cancellation polling.
type fakeStage struct {
	mu sync.Mutex

	downloadCalls int
	probeCalls    int
	encodeCalls   int
	uploadCalls   int
	cleanupCalls  int

	downloadErr error
	probeErr    error
	uploadErr   error

	// encodeBlock, when non-nil, keeps Encode running until it is closed.
	encodeBlock chan struct{}
	// downloadBlock, when non-nil, keeps Download running until it is closed.
	// A nil channel means download returns immediately.
	downloadBlock chan struct{}
	// probeBlock, when non-nil, keeps Probe running until it is closed.
	probeBlock chan struct{}
	// encodePolled reports how many times Encode polled the cancelled func.
	encodePolled int32
	// encodeCancelled records whether Encode observed a cancellation.
	encodeCancelled bool
}

func (s *fakeStage) Download(job *types.Job) error {
	s.mu.Lock()
	s.downloadCalls++
	block := s.downloadBlock
	s.mu.Unlock()
	if block != nil {
		<-block
	}
	return s.downloadErr
}

func (s *fakeStage) Probe(job types.Job) (string, error) {
	s.mu.Lock()
	s.probeCalls++
	block := s.probeBlock
	s.mu.Unlock()
	if block != nil {
		<-block
	}
	return `{"streams":[]}`, s.probeErr
}

func (s *fakeStage) Encode(job types.Job, probeJSON string, cancelled func() bool) error {
	s.mu.Lock()
	s.encodeCalls++
	block := s.encodeBlock
	s.mu.Unlock()

	if block != nil {
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-block:
				return nil
			case <-ticker.C:
				atomic.AddInt32(&s.encodePolled, 1)
				if cancelled() {
					s.mu.Lock()
					s.encodeCancelled = true
					s.mu.Unlock()
					return jobs.ErrCancelled
				}
			}
		}
	}

	if cancelled() {
		s.mu.Lock()
		s.encodeCancelled = true
		s.mu.Unlock()
		return jobs.ErrCancelled
	}
	return nil
}

func (s *fakeStage) Upload(job types.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploadCalls++
	return s.uploadErr
}

func (s *fakeStage) Cleanup(job types.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupCalls++
	return nil
}

func (s *fakeStage) counts() (download, probe, encode, upload, cleanup int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.downloadCalls, s.probeCalls, s.encodeCalls, s.uploadCalls, s.cleanupCalls
}

func (s *fakeStage) startedEncoding() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.encodeCalls > 0
}

var _ jobs.Stage = (*fakeStage)(nil)

func newRunner(store *fakeStore, stage *fakeStage) *jobs.Runner {
	return &jobs.Runner{Store: store, Stage: stage}
}

// waitUntil polls cond until it is true or the deadline passes.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met before deadline")
		}
		time.Sleep(time.Millisecond)
	}
}

// --- Create ---

// TestCreateEnqueueFailureMarksJobError verifies a creation whose queue delivery
// fails is not left "queued" forever.
func TestCreateEnqueueFailureMarksJobError(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{fail: true}

	created, err := jobs.Create(store, queue, jobs.CreateRequest{
		GUID: "g1", Preset: "p", Source: "s", Destination: "d",
	})
	if err == nil || !errors.Is(err, jobs.ErrEnqueueFailed) {
		t.Fatalf("expected ErrEnqueueFailed, got %v", err)
	}
	if created == nil {
		t.Fatal("expected created job to be returned")
	}
	if got := store.get(created.ID).Status; got != types.JobError {
		t.Fatalf("expected job status %q, got %q", types.JobError, got)
	}
	if queue.count() != 0 {
		t.Fatalf("expected no enqueued messages, got %d", queue.count())
	}
}

// TestCreateEnqueueFailureJobCannotBeClaimed verifies that a job whose enqueue
// failed is truly dead: a stray worker message cannot start it.
func TestCreateEnqueueFailureJobCannotBeClaimed(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{fail: true}

	created, _ := jobs.Create(store, queue, jobs.CreateRequest{
		GUID: "g1", Preset: "p", Source: "s", Destination: "d",
	})

	stage := &fakeStage{}
	runner := newRunner(store, stage)
	result, err := runner.Run("g1", created.Attempt, store.get(created.ID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !result.Ignored {
		t.Fatalf("expected errored job to be ignored, got %+v", result)
	}
	if d, p, e, u, _ := stage.counts(); d+p+e+u != 0 {
		t.Fatalf("errored job ran stages: %d/%d/%d/%d", d, p, e, u)
	}
}

// TestCreatePersistsBeforeEnqueue verifies the happy path and that the message
// carries the job's attempt token.
func TestCreatePersistsBeforeEnqueue(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}

	created, err := jobs.Create(store, queue, jobs.CreateRequest{
		GUID: "g1", Preset: "p", Source: "s", Destination: "d",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if created.Status != types.JobQueued {
		t.Fatalf("expected queued, got %q", created.Status)
	}
	if created.Attempt == "" {
		t.Fatal("expected an attempt token on creation")
	}

	msg, ok := queue.last()
	if !ok {
		t.Fatal("expected an enqueued message")
	}
	if msg.GUID != "g1" || msg.Attempt != created.Attempt {
		t.Fatalf("message does not carry attempt: %+v", msg)
	}
}

// --- Cancel ---

// TestCancelQueuedJobInvalidatesQueueCopy verifies a cancelled-but-not-started
// job never runs, even though a queue message for it still exists.
func TestCancelQueuedJobInvalidatesQueueCopy(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}

	created, err := jobs.Create(store, queue, jobs.CreateRequest{
		GUID: "g1", Preset: "p", Source: "s", Destination: "d",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	msg, _ := queue.last()

	result, err := jobs.Cancel(store, created.ID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !result.Cancelled || result.Status != types.JobCancelled {
		t.Fatalf("expected cancel to win, got %+v", result)
	}

	// The stale worker message must not be able to claim the job.
	stage := &fakeStage{}
	runResult, err := newRunner(store, stage).Run(msg.GUID, msg.Attempt, store.get(created.ID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !runResult.Ignored {
		t.Fatalf("expected stale message to be ignored, got %+v", runResult)
	}
	if d, p, e, u, _ := stage.counts(); d+p+e+u != 0 {
		t.Fatalf("cancelled job ran stages: %d/%d/%d/%d", d, p, e, u)
	}
	if got := store.get(created.ID).Status; got != types.JobCancelled {
		t.Fatalf("expected cancelled, got %q", got)
	}
}

// TestHandleMessageDropsCancelledQueuedJob exercises the worker's real message
// front door for a job cancelled before any worker picked it up.
func TestHandleMessageDropsCancelledQueuedJob(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}
	stage := &fakeStage{}

	created, err := jobs.Create(store, queue, jobs.CreateRequest{
		GUID: "g1", Preset: "p", Source: "s", Destination: "d",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	msg, _ := queue.last()

	if _, err := jobs.Cancel(store, created.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	res, err := jobs.HandleMessage(store, stage, nil, msg)
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if !res.Ignored {
		t.Fatalf("cancelled queued job must be dropped, got %+v", res)
	}
	if d, p, e, u, _ := stage.counts(); d+p+e+u != 0 {
		t.Fatalf("cancelled job ran stages: %d/%d/%d/%d", d, p, e, u)
	}
}

// TestCancelDuringEncodingStopsBeforeUpload verifies that a cancel observed
// while encoding prevents upload and converges on cancelled, with cleanup.
func TestCancelDuringEncodingStopsBeforeUpload(t *testing.T) {
	store := newFakeStore()
	job := store.add(types.Job{
		ID: 1, GUID: "g1", Preset: "p", Source: "s", Destination: "d",
		Status: types.JobQueued, Attempt: "a1",
	})

	stage := &fakeStage{encodeBlock: make(chan struct{})}

	var cancelErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		waitUntil(t, stage.startedEncoding)
		_, cancelErr = jobs.Cancel(store, job.ID)
	}()

	result, err := newRunner(store, stage).Run(job.GUID, "a1", store.get(job.ID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	wg.Wait()
	if cancelErr != nil {
		t.Fatalf("cancel: %v", cancelErr)
	}

	if result.FinalStatus != types.JobCancelled {
		t.Fatalf("expected cancelled final status, got %q", result.FinalStatus)
	}
	download, probe, encode, upload, cleanup := stage.counts()
	if download != 1 || probe != 1 || encode != 1 {
		t.Fatalf("unexpected stage counts: %d/%d/%d", download, probe, encode)
	}
	if upload != 0 {
		t.Fatal("cancelled job must not upload")
	}
	if cleanup < 1 {
		t.Fatal("cancelled job must clean its temp directory")
	}
	if got := store.get(job.ID).Status; got != types.JobCancelled {
		t.Fatalf("expected cancelled in store, got %q", got)
	}
	if atomic.LoadInt32(&stage.encodePolled) == 0 {
		t.Fatal("encode should have polled for cancellation")
	}
	if !stage.encodeCancelled {
		t.Fatal("encode should have observed cancellation")
	}
}

// TestCancelWhileDownloadingSkipsProbeAndEncode verifies the per-stage check:
// a cancel that lands during download stops the run before probe/encode.
func TestCancelWhileDownloadingSkipsProbeAndEncode(t *testing.T) {
	store := newFakeStore()
	job := store.add(types.Job{
		ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1",
	})
	block := make(chan struct{})
	stage := &fakeStage{downloadBlock: block}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		waitUntil(t, func() bool {
			st, _, _ := store.GetJobStatusAndAttemptByGUID("g1")
			return st == types.JobDownloading
		})
		_, _ = jobs.Cancel(store, job.ID)
		close(block)
	}()

	result, err := newRunner(store, stage).Run(job.GUID, "a1", store.get(job.ID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	wg.Wait()

	if result.FinalStatus != types.JobCancelled {
		t.Fatalf("expected cancelled, got %+v", result)
	}
	if _, probe, encode, upload, cleanup := stage.counts(); probe != 0 || encode != 0 || upload != 0 || cleanup < 1 {
		t.Fatalf("cancel during download must skip later stages: probe=%d encode=%d upload=%d cleanup=%d",
			probe, encode, upload, cleanup)
	}
	if got := store.get(job.ID).Status; got != types.JobCancelled {
		t.Fatalf("expected cancelled in store, got %q", got)
	}
}

// TestCancelWhileProbingSkipsEncode verifies a cancel landing during probe
// prevents encoding from ever starting.
func TestCancelWhileProbingSkipsEncode(t *testing.T) {
	store := newFakeStore()
	job := store.add(types.Job{
		ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1",
	})
	block := make(chan struct{})
	stage := &fakeStage{probeBlock: block}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		waitUntil(t, func() bool {
			st, _, _ := store.GetJobStatusAndAttemptByGUID("g1")
			return st == types.JobProbing
		})
		_, _ = jobs.Cancel(store, job.ID)
		close(block)
	}()

	result, err := newRunner(store, stage).Run(job.GUID, "a1", store.get(job.ID))
	wg.Wait()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if result.FinalStatus != types.JobCancelled {
		t.Fatalf("expected cancelled, got %+v", result)
	}
	if _, _, encode, upload, _ := stage.counts(); encode != 0 || upload != 0 {
		t.Fatalf("cancel during probe must skip encode/upload: encode=%d upload=%d", encode, upload)
	}
}

// TestStaleAttemptCannotStartAnyStage verifies an already-cancelled attempt runs
// no stages at all.
func TestStaleAttemptCannotStartAnyStage(t *testing.T) {
	store := newFakeStore()
	job := store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1"})
	stage := &fakeStage{}

	_, _ = jobs.Cancel(store, job.ID)

	result, err := newRunner(store, stage).Run("g1", "a1", store.get(job.ID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !result.Ignored {
		t.Fatalf("expected stale attempt to be ignored, got %+v", result)
	}
	if d, p, e, u, _ := stage.counts(); d+p+e+u != 0 {
		t.Fatalf("stale attempt ran stages: %d/%d/%d/%d", d, p, e, u)
	}
}

// TestCancelDoesNotResurrectFinishedJob verifies cancel on a completed job is a
// no-op and never rewrites its terminal state.
func TestCancelDoesNotResurrectFinishedJob(t *testing.T) {
	store := newFakeStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobCompleted, Attempt: "a1"})

	result, err := jobs.Cancel(store, 1)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if result.Cancelled {
		t.Fatal("completed job must not be cancelled")
	}
	if result.Status != types.JobCompleted {
		t.Fatalf("expected completed, got %q", result.Status)
	}
}

// --- Restart ---

// TestRestartRejectsActiveJobs verifies restart is only allowed once a job has
// finished. Restarting a queued/running job must not create a second instance.
func TestRestartRejectsActiveJobs(t *testing.T) {
	for _, status := range []string{
		types.JobQueued, types.JobDownloading, types.JobProbing,
		types.JobEncoding, types.JobUploading, types.JobRestarting,
	} {
		t.Run(status, func(t *testing.T) {
			store := newFakeStore()
			queue := &fakeQueue{}
			store.add(types.Job{ID: 1, GUID: "g1", Status: status, Attempt: "a1"})

			result, err := jobs.Restart(store, queue, 1)
			if err != nil {
				t.Fatalf("restart: %v", err)
			}
			if result.Started {
				t.Fatalf("restart of %q must be rejected", status)
			}
			if queue.count() != 0 {
				t.Fatalf("rejected restart must not enqueue, got %d", queue.count())
			}
			if got := store.get(1).Status; got != status {
				t.Fatalf("status changed from %q to %q", status, got)
			}
		})
	}
}

// TestRestartFinishedJobEnqueuesNewAttempt verifies a finished job can be
// restarted with a fresh attempt token.
func TestRestartFinishedJobEnqueuesNewAttempt(t *testing.T) {
	for _, status := range []string{types.JobCompleted, types.JobError, types.JobCancelled} {
		t.Run(status, func(t *testing.T) {
			store := newFakeStore()
			queue := &fakeQueue{}
			store.add(types.Job{ID: 1, GUID: "g1", Status: status, Attempt: "old"})

			result, err := jobs.Restart(store, queue, 1)
			if err != nil {
				t.Fatalf("restart: %v", err)
			}
			if !result.Started {
				t.Fatalf("restart of %q must be allowed", status)
			}
			msg, ok := queue.last()
			if !ok {
				t.Fatal("expected enqueued message")
			}
			if msg.Attempt == "old" || msg.Attempt == "" {
				t.Fatalf("expected fresh attempt, got %q", msg.Attempt)
			}
			if got := store.get(1).Attempt; got != msg.Attempt {
				t.Fatalf("job attempt %q != message attempt %q", got, msg.Attempt)
			}
			if got := store.get(1).Status; got != types.JobRestarting {
				t.Fatalf("expected restarting, got %q", got)
			}
		})
	}
}

// TestDuplicateRestartClicksCreateOneInstance verifies a double-click restart
// yields exactly one queued message and one live attempt.
func TestDuplicateRestartClicksCreateOneInstance(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobError, Attempt: "a1"})

	if res, err := jobs.Restart(store, queue, 1); err != nil || !res.Started {
		t.Fatalf("first restart: %+v err=%v", res, err)
	}
	if res, _ := jobs.Restart(store, queue, 1); res.Started {
		t.Fatalf("second restart must be rejected, got %+v", res)
	}
	if queue.count() != 1 {
		t.Fatalf("expected exactly 1 queued message, got %d", queue.count())
	}
	current := store.get(1)
	if current.Status != types.JobRestarting {
		t.Fatalf("expected restarting, got %q", current.Status)
	}
}

// TestConcurrentRestartsOnlyOneWins fires many restart requests concurrently
// against a single finished job and asserts exactly one execution instance.
func TestConcurrentRestartsOnlyOneWins(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobError, Attempt: "a1"})

	const n = 32
	var wg sync.WaitGroup
	results := make([]jobs.RestartResult, n)
	errs := make([]error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = jobs.Restart(store, queue, 1)
		}(i)
	}
	wg.Wait()

	winners := 0
	for i, r := range results {
		if errs[i] != nil {
			t.Fatalf("restart %d: %v", i, errs[i])
		}
		if r.Started {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("expected exactly 1 winner, got %d", winners)
	}
	if queue.count() != 1 {
		t.Fatalf("expected exactly 1 queued message, got %d", queue.count())
	}
}

// TestConcurrentCancelAndRestartYieldsOneTerminalState races cancel and restart
// against a finished job. The result must be a single, explicable state and at
// most one queue message.
func TestConcurrentCancelAndRestartYieldsOneTerminalState(t *testing.T) {
	for i := 0; i < 20; i++ {
		store := newFakeStore()
		queue := &fakeQueue{}
		store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobError, Attempt: "a1"})

		var wg sync.WaitGroup
		wg.Add(2)
		var cancelRes jobs.CancelResult
		var restartRes jobs.RestartResult
		var cancelErr, restartErr error
		go func() {
			defer wg.Done()
			cancelRes, cancelErr = jobs.Cancel(store, 1)
		}()
		go func() {
			defer wg.Done()
			restartRes, restartErr = jobs.Restart(store, queue, 1)
		}()
		wg.Wait()

		if cancelErr != nil || restartErr != nil {
			t.Fatalf("unexpected errors: cancel=%v restart=%v", cancelErr, restartErr)
		}

		final := store.get(1).Status
		switch {
		case cancelRes.Cancelled && !restartRes.Started:
			if final != types.JobCancelled {
				t.Fatalf("expected cancelled, got %q", final)
			}
		case !cancelRes.Cancelled && restartRes.Started:
			if final != types.JobRestarting {
				t.Fatalf("expected restarting, got %q", final)
			}
		default:
			if final != types.JobRestarting && final != types.JobCancelled {
				t.Fatalf("unexpected final status %q", final)
			}
		}
		if queue.count() > 1 {
			t.Fatalf("expected at most 1 queue message, got %d", queue.count())
		}
		// Whatever won, the queued message must match the live attempt so a
		// worker can never execute a stale instance.
		if msg, ok := queue.last(); ok {
			if current := store.get(1); current.Attempt != msg.Attempt && current.Status != types.JobCancelled {
				t.Fatalf("queued message attempt %q does not match live %q (status %q)",
					msg.Attempt, current.Attempt, current.Status)
			}
		}
	}
}

// TestRestartEnqueueFailureReverts verifies a failed enqueue does not leave the
// job stuck in "restarting" with no worker.
func TestRestartEnqueueFailureReverts(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{fail: true}
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobError, Attempt: "a1"})

	result, err := jobs.Restart(store, queue, 1)
	if err == nil || !errors.Is(err, jobs.ErrEnqueueFailed) {
		t.Fatalf("expected ErrEnqueueFailed, got %v", err)
	}
	if result.Started {
		t.Fatal("failed restart must not report started")
	}
	if got := store.get(1).Status; got != types.JobError {
		t.Fatalf("expected reverted to error, got %q", got)
	}
}

// TestRestartEnqueueFailureDoesNotOverrideCancel verifies that if a cancel
// rotates the attempt after the restart began, the failed-restart revert does
// not undo the cancel.
func TestRestartEnqueueFailureDoesNotOverrideCancel(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{fail: true}
	// Insert a cancel between BeginRestart and the revert by running it from the
	// enqueue hook (which happens exactly in that window).
	queue.onAttempt = func(msg jobs.Message) {
		_, _ = jobs.Cancel(store, 1)
	}
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobCompleted, Attempt: "a1"})

	_, _ = jobs.Restart(store, queue, 1)

	if got := store.get(1).Status; got != types.JobCancelled {
		t.Fatalf("expected cancel to win, got %q", got)
	}
}

// TestCancelThenRestartRunsNewInstance verifies a cancelled job can be restarted
// and the old attempt remains dead.
func TestCancelThenRestartRunsNewInstance(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}
	job := store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1"})

	if _, err := jobs.Cancel(store, 1); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got := store.get(1).Status; got != types.JobCancelled {
		t.Fatalf("expected cancelled, got %q", got)
	}

	res, err := jobs.Restart(store, queue, 1)
	if err != nil || !res.Started {
		t.Fatalf("restart: %v started=%v", err, res.Started)
	}
	msg, _ := queue.last()

	// The old attempt must not run.
	old := &fakeStage{}
	if r, _ := newRunner(store, old).Run("g1", "a1", store.get(job.ID)); !r.Ignored {
		t.Fatalf("old attempt ran: %+v", r)
	}
	if d, p, e, u, _ := old.counts(); d+p+e+u != 0 {
		t.Fatalf("old attempt ran stages: %d/%d/%d/%d", d, p, e, u)
	}

	// The new attempt runs to completion.
	cur := store.get(1)
	newStage := &fakeStage{}
	if r, err := newRunner(store, newStage).Run("g1", msg.Attempt, cur); err != nil || r.FinalStatus != types.JobCompleted {
		t.Fatalf("new attempt: %+v err=%v", r, err)
	}
	if got := store.get(1).Status; got != types.JobCompleted {
		t.Fatalf("expected completed, got %q", got)
	}
}

// --- Worker execution ---

// TestWorkerStageFailureMarksError verifies a genuine stage failure ends in
// "error", cleans up, and does not change a cancelled job.
func TestWorkerStageFailureMarksError(t *testing.T) {
	store := newFakeStore()
	job := store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1"})
	stage := &fakeStage{uploadErr: errors.New("upload failed")}

	result, err := newRunner(store, stage).Run(job.GUID, "a1", *job)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if result.FinalStatus != types.JobError {
		t.Fatalf("expected error, got %q", result.FinalStatus)
	}
	if _, _, _, upload, cleanup := stage.counts(); upload != 1 || cleanup < 1 {
		t.Fatalf("expected upload attempt + cleanup, got %d/%d", upload, cleanup)
	}
	if got := store.get(1).Status; got != types.JobError {
		t.Fatalf("expected error in store, got %q", got)
	}
}

// TestDuplicateQueueMessagesRunOnce verifies two workers handling the same
// queued message results in one execution; the second claim loses.
func TestDuplicateQueueMessagesRunOnce(t *testing.T) {
	store := newFakeStore()
	job := store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1"})

	stage1 := &fakeStage{}
	r1, err := newRunner(store, stage1).Run("g1", "a1", store.get(job.ID))
	if err != nil {
		t.Fatalf("run1: %v", err)
	}
	if r1.FinalStatus != types.JobCompleted {
		t.Fatalf("expected completed, got %q", r1.FinalStatus)
	}

	stage2 := &fakeStage{}
	r2, err := newRunner(store, stage2).Run("g1", "a1", store.get(job.ID))
	if err != nil {
		t.Fatalf("run2: %v", err)
	}
	if !r2.Ignored {
		t.Fatalf("duplicate run should be ignored, got %+v", r2)
	}
	if d, p, e, u, _ := stage2.counts(); d+p+e+u != 0 {
		t.Fatalf("duplicate worker ran stages: %d/%d/%d/%d", d, p, e, u)
	}
	if got := store.get(1).Status; got != types.JobCompleted {
		t.Fatalf("expected completed, got %q", got)
	}
}

// TestConcurrentWorkersOnlyOneRuns starts many workers for the same message and
// asserts exactly one claims and runs.
func TestConcurrentWorkersOnlyOneRuns(t *testing.T) {
	store := newFakeStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1"})

	const n = 16
	var wg sync.WaitGroup
	results := make([]jobs.RunResult, n)
	stages := make([]*fakeStage, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		stages[i] = &fakeStage{}
		go func(i int) {
			defer wg.Done()
			results[i], _ = newRunner(store, stages[i]).Run("g1", "a1", store.get(1))
		}(i)
	}
	wg.Wait()

	completed := 0
	for i, r := range results {
		if r.Ignored {
			if d, p, e, u, _ := stages[i].counts(); d+p+e+u != 0 {
				t.Fatalf("ignored worker %d ran stages", i)
			}
			continue
		}
		if r.FinalStatus == types.JobCompleted {
			completed++
		}
	}
	if completed != 1 {
		t.Fatalf("expected exactly 1 completed run, got %d", completed)
	}
	if got := store.get(1).Status; got != types.JobCompleted {
		t.Fatalf("expected completed, got %q", got)
	}
}

// TestWorkerRunsOneOfEachStage verifies the happy path ordering: each stage runs
// exactly once and the job ends completed.
func TestWorkerRunsOneOfEachStage(t *testing.T) {
	store := newFakeStore()
	job := store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1"})
	stage := &fakeStage{}

	result, err := newRunner(store, stage).Run(job.GUID, "a1", *job)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if result.FinalStatus != types.JobCompleted {
		t.Fatalf("expected completed, got %q", result.FinalStatus)
	}
	if d, p, e, u, c := stage.counts(); d != 1 || p != 1 || e != 1 || u != 1 || c != 1 {
		t.Fatalf("expected one of each stage, got %d/%d/%d/%d/%d", d, p, e, u, c)
	}
	if got := store.get(1).Status; got != types.JobCompleted {
		t.Fatalf("expected completed in store, got %q", got)
	}
}

// TestHandleMessageDropsStaleAndDuplicateMessages exercises the worker's real
// message front door: stale attempts and non-executable statuses must be dropped
// without running any stage.
func TestHandleMessageDropsStaleAndDuplicateMessages(t *testing.T) {
	store := newFakeStore()
	queue := &fakeQueue{}
	stage := &fakeStage{}

	created, err := jobs.Create(store, queue, jobs.CreateRequest{
		GUID: "g1", Preset: "p", Source: "s", Destination: "d",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	msg, _ := queue.last()

	// First delivery runs the job.
	res, err := jobs.HandleMessage(store, stage, nil, msg)
	if err != nil {
		t.Fatalf("handle: %v", err)
	}
	if res.FinalStatus != types.JobCompleted {
		t.Fatalf("expected completed, got %q", res.FinalStatus)
	}

	// A duplicate delivery of the same message must be dropped.
	res, err = jobs.HandleMessage(store, stage, nil, msg)
	if err != nil {
		t.Fatalf("duplicate handle: %v", err)
	}
	if !res.Ignored {
		t.Fatalf("duplicate delivery ran: %+v", res)
	}

	// A stale message for a cancelled job must be dropped.
	_, _ = jobs.Cancel(store, created.ID)
	res, err = jobs.HandleMessage(store, stage, nil, msg)
	if err != nil {
		t.Fatalf("stale handle: %v", err)
	}
	if !res.Ignored {
		t.Fatalf("stale delivery ran: %+v", res)
	}
	if got := store.get(created.ID).Status; got != types.JobCompleted {
		t.Fatalf("cancel of completed job must be a no-op, got %q", got)
	}
}

// --- Status override ---

// TestSetStatusOnlyAllowsTerminalStatuses verifies the admin override cannot
// drive a job back into an executable state.
func TestSetStatusOnlyAllowsTerminalStatuses(t *testing.T) {
	store := newFakeStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobEncoding, Attempt: "a1"})

	for _, status := range []string{types.JobQueued, types.JobEncoding, types.JobRestarting} {
		if _, err := jobs.SetStatus(store, 1, status); err == nil {
			t.Fatalf("non-terminal status %q must be rejected", status)
		}
	}

	res, err := jobs.SetStatus(store, 1, types.JobError)
	if err != nil {
		t.Fatalf("set terminal: %v", err)
	}
	if !res.Applied || res.Status != types.JobError {
		t.Fatalf("expected applied error, got %+v", res)
	}
	if got := store.get(1).Status; got != types.JobError {
		t.Fatalf("expected error, got %q", got)
	}
}

// TestSetStatusLosesToConcurrentCancel verifies a late status override cannot
// overwrite a cancel that rotated the attempt.
func TestSetStatusLosesToConcurrentCancel(t *testing.T) {
	store := newFakeStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobEncoding, Attempt: "a1"})
	_, _ = jobs.Cancel(store, 1)

	res, err := jobs.SetStatus(store, 1, types.JobCompleted)
	if err != nil {
		t.Fatalf("set status: %v", err)
	}
	if res.Applied {
		t.Fatal("override must not apply after cancel")
	}
	if got := store.get(1).Status; got != types.JobCancelled {
		t.Fatalf("expected cancelled, got %q", got)
	}
}
