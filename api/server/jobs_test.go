package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alfg/openencoder/api/jobs"
	"github.com/alfg/openencoder/api/types"
	"github.com/gin-gonic/gin"
)

// handlerStore is an in-memory jobs.ControlStore for handler tests.
type handlerStore struct {
	mu   sync.Mutex
	jobs map[int64]*types.Job
}

func newHandlerStore() *handlerStore {
	return &handlerStore{jobs: map[int64]*types.Job{}}
}

func (s *handlerStore) add(j types.Job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := j
	s.jobs[j.ID] = &cp
}

func (s *handlerStore) status(id int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs[id].Status
}

func (s *handlerStore) GetJobByID(id int64) (*types.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil, errNoRows{}
	}
	cp := *j
	return &cp, nil
}

func (s *handlerStore) GetJobStatusByID(id int64) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return "", errNoRows{}
	}
	return j.Status, nil
}

func (s *handlerStore) CreateJob(job types.Job) (*types.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job.ID = int64(len(s.jobs) + 1)
	cp := job
	s.jobs[job.ID] = &cp
	out := job
	return &out, nil
}

func (s *handlerStore) CreateEncode(ed types.Encode) (*types.Encode, error) {
	cp := ed
	cp.EncodeID = ed.JobID + 100
	return &cp, nil
}

func (s *handlerStore) CancelJob(id int64, newAttempt string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return "", false, errNoRows{}
	}
	if !types.IsActiveStatus(j.Status) {
		return j.Status, false, nil
	}
	prev := j.Status
	j.Status = types.JobCancelled
	j.Attempt = newAttempt
	return prev, true, nil
}

func (s *handlerStore) BeginRestart(id int64, newAttempt string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return "", false, errNoRows{}
	}
	if !types.IsFinishedStatus(j.Status) {
		return j.Status, false, nil
	}
	prev := j.Status
	j.Status = types.JobRestarting
	j.Attempt = newAttempt
	return prev, true, nil
}

func (s *handlerStore) RevertRestart(id int64, attempt string, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return errNoRows{}
	}
	if j.Attempt == attempt && j.Status == types.JobRestarting {
		j.Status = to
	}
	return nil
}

func (s *handlerStore) ForceTerminal(id int64, attempt string, status string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return false, errNoRows{}
	}
	if j.Attempt != attempt || !types.IsActiveStatus(j.Status) {
		return false, nil
	}
	j.Status = status
	return true, nil
}

func (s *handlerStore) UpdateJobStatusByID(id int, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[int64(id)]
	if !ok {
		return errNoRows{}
	}
	j.Status = status
	return nil
}

var _ jobs.ControlStore = (*handlerStore)(nil)

// errNoRows mirrors sql.ErrNoRows for the handler not-found paths.
type errNoRows struct{}

func (errNoRows) Error() string { return "sql: no rows in result set" }
func (errNoRows) Is(target error) bool {
	return target != nil && target.Error() == "sql: no rows in result set"
}

// handlerQueue records enqueued messages and can be made to fail.
type handlerQueue struct {
	mu       sync.Mutex
	messages []jobs.Message
	fail     bool
}

func (q *handlerQueue) Enqueue(msg jobs.Message) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.fail {
		return errQueueDown{}
	}
	q.messages = append(q.messages, msg)
	return nil
}

func (q *handlerQueue) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.messages)
}

var _ jobs.Queue = (*handlerQueue)(nil)

type errQueueDown struct{}

func (errQueueDown) Error() string { return "queue unavailable" }

// --- test harness ---

func newTestRouter(store *handlerStore, queue *handlerQueue) *gin.Engine {
	gin.SetMode(gin.TestMode)
	storeOverride = store
	queueOverride = queue

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(JwtIdentityKey, &types.User{Username: "op", Role: RoleOperator})
		c.Next()
	})
	r.POST("/api/jobs", createJobHandler)
	r.POST("/api/jobs/:id/cancel", cancelJobByIDHandler)
	r.POST("/api/jobs/:id/restart", restartJobByIDHandler)
	return r
}

func resetOverrides() {
	storeOverride = nil
	queueOverride = nil
}

func doRequest(t *testing.T, r http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	out := map[string]interface{}{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", w.Body.String(), err)
	}
	return out
}

// TestCreateJobHandlerEnqueueFailureReturns503AndMarksError verifies the create
// handler never reports success when the queue is down, and the persisted job
// is not left queued.
func TestCreateJobHandlerEnqueueFailureReturns503AndMarksError(t *testing.T) {
	store := newHandlerStore()
	queue := &handlerQueue{fail: true}
	r := newTestRouter(store, queue)
	defer resetOverrides()

	w := doRequest(t, r, http.MethodPost, "/api/jobs",
		`{"preset":"p","source":"s","dest":"d"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", w.Code, w.Body.String())
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.jobs) != 1 {
		t.Fatalf("expected the job to be persisted, got %d jobs", len(store.jobs))
	}
	for _, j := range store.jobs {
		if j.Status != types.JobError {
			t.Fatalf("expected persisted job marked %q, got %q", types.JobError, j.Status)
		}
	}
	if queue.count() != 0 {
		t.Fatalf("expected no queued messages, got %d", queue.count())
	}
}

// TestCreateJobHandlerSuccess verifies the happy path enqueues one attempt-token
// message.
func TestCreateJobHandlerSuccess(t *testing.T) {
	store := newHandlerStore()
	queue := &handlerQueue{}
	r := newTestRouter(store, queue)
	defer resetOverrides()

	w := doRequest(t, r, http.MethodPost, "/api/jobs",
		`{"preset":"p","source":"s","dest":"d"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if queue.count() != 1 {
		t.Fatalf("expected 1 queued message, got %d", queue.count())
	}
	msg := queue.messages[0]
	if msg.Attempt == "" || msg.GUID == "" {
		t.Fatalf("message missing identity: %+v", msg)
	}
}

// TestCancelHandlerWinsForQueuedJob verifies cancel reports success for a live
// job.
func TestCancelHandlerWinsForQueuedJob(t *testing.T) {
	store := newHandlerStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobQueued, Attempt: "a1"})
	r := newTestRouter(store, &handlerQueue{})
	defer resetOverrides()

	w := doRequest(t, r, http.MethodPost, "/api/jobs/1/cancel", "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	out := decode(t, w)
	if out["cancelled"] != true {
		t.Fatalf("expected cancelled=true, got %v", out)
	}
	if store.status(1) != types.JobCancelled {
		t.Fatalf("expected cancelled status, got %q", store.status(1))
	}
}

// TestCancelHandlerIsNoOpForFinishedJob verifies a completed job is not
// resurrected.
func TestCancelHandlerIsNoOpForFinishedJob(t *testing.T) {
	store := newHandlerStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobCompleted, Attempt: "a1"})
	r := newTestRouter(store, &handlerQueue{})
	defer resetOverrides()

	w := doRequest(t, r, http.MethodPost, "/api/jobs/1/cancel", "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	out := decode(t, w)
	if out["cancelled"] != false {
		t.Fatalf("expected cancelled=false, got %v", out)
	}
	if store.status(1) != types.JobCompleted {
		t.Fatalf("expected completed preserved, got %q", store.status(1))
	}
}

// TestRestartHandlerRejectsActiveJob verifies restarting a running job yields a
// conflict and enqueues nothing (so no duplicate instance is created).
func TestRestartHandlerRejectsActiveJob(t *testing.T) {
	store := newHandlerStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobEncoding, Attempt: "a1"})
	queue := &handlerQueue{}
	r := newTestRouter(store, queue)
	defer resetOverrides()

	w := doRequest(t, r, http.MethodPost, "/api/jobs/1/restart", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
	}
	if queue.count() != 0 {
		t.Fatalf("rejected restart enqueued %d messages", queue.count())
	}
	if store.status(1) != types.JobEncoding {
		t.Fatalf("status changed to %q", store.status(1))
	}
}

// TestRestartHandlerEnqueueFailureReturns503 verifies a failed queue delivery
// reverts the job instead of leaving it stuck "restarting".
func TestRestartHandlerEnqueueFailureReturns503(t *testing.T) {
	store := newHandlerStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobError, Attempt: "a1"})
	queue := &handlerQueue{fail: true}
	r := newTestRouter(store, queue)
	defer resetOverrides()

	w := doRequest(t, r, http.MethodPost, "/api/jobs/1/restart", "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", w.Code, w.Body.String())
	}
	if store.status(1) != types.JobError {
		t.Fatalf("expected reverted to error, got %q", store.status(1))
	}
}

// TestConcurrentRestartRequestsThroughHandler verifies concurrent HTTP restart
// requests yield exactly one queued message and one live attempt.
func TestConcurrentRestartRequestsThroughHandler(t *testing.T) {
	store := newHandlerStore()
	store.add(types.Job{ID: 1, GUID: "g1", Status: types.JobCancelled, Attempt: "a1"})
	queue := &handlerQueue{}
	r := newTestRouter(store, queue)
	defer resetOverrides()

	const n = 12
	var wg sync.WaitGroup
	codes := make([]int, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			w := doRequest(t, r, http.MethodPost, "/api/jobs/1/restart", "")
			codes[i] = w.Code
		}(i)
	}
	wg.Wait()

	winners := 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			winners++
		case http.StatusConflict:
		default:
			t.Fatalf("unexpected status code %d", c)
		}
	}
	if winners != 1 {
		t.Fatalf("expected 1 successful restart, got %d", winners)
	}
	if queue.count() != 1 {
		t.Fatalf("expected 1 queued message, got %d", queue.count())
	}
}
