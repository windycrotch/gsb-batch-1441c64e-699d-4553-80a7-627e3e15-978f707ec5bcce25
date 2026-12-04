package jobs_test

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/alfg/openencoder/api/jobs"
	"github.com/alfg/openencoder/api/types"
)

// fakeStore is an in-memory jobs.Store + jobs.ControlStore that mirrors the
// production compare-and-set semantics: every transition is guarded by both the
// job's current status and its attempt token.
type fakeStore struct {
	mu   sync.Mutex
	jobs map[int64]*types.Job
	byID map[string]int64

	// encode updates are recorded separately for assertions.
	probes   map[int64]string
	options  map[int64]string
	progress map[int64]float64
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		jobs:     map[int64]*types.Job{},
		byID:     map[string]int64{},
		probes:   map[int64]string{},
		options:  map[int64]string{},
		progress: map[int64]float64{},
	}
}

func (s *fakeStore) add(job types.Job) *types.Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := job
	s.jobs[job.ID] = &cp
	s.byID[job.GUID] = job.ID
	out := job
	return &out
}

func (s *fakeStore) get(id int64) types.Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return types.Job{}
	}
	return *j
}

// --- jobs.Store ---

func (s *fakeStore) GetJobByGUID(guid string) (*types.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byID[guid]
	if !ok {
		return nil, fmt.Errorf("job %q not found", guid)
	}
	cp := *s.jobs[id]
	return &cp, nil
}

func (s *fakeStore) GetJobStatusByGUID(guid string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byID[guid]
	if !ok {
		return "", errors.New("not found")
	}
	return s.jobs[id].Status, nil
}

func (s *fakeStore) GetJobStatusAndAttemptByGUID(guid string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byID[guid]
	if !ok {
		return "", "", errors.New("not found")
	}
	j := s.jobs[id]
	return j.Status, j.Attempt, nil
}

func (s *fakeStore) ClaimJob(guid string, attempt string) (bool, error) {
	return s.TransitionJob(guid, attempt,
		[]string{types.JobQueued, types.JobRestarting}, types.JobDownloading)
}

func (s *fakeStore) TransitionJob(guid string, attempt string, from []string, to string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id, ok := s.byID[guid]
	if !ok {
		return false, errors.New("not found")
	}
	j := s.jobs[id]
	if j.Attempt != attempt {
		return false, nil
	}
	for _, f := range from {
		if j.Status == f {
			j.Status = to
			return true, nil
		}
	}
	return false, nil
}

func (s *fakeStore) UpdateEncodeProbeByID(id int64, jsonString string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probes[id] = jsonString
	return nil
}

func (s *fakeStore) UpdateEncodeOptionsByID(id int64, options string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.options[id] = options
	return nil
}

func (s *fakeStore) UpdateEncodeProgressByID(id int64, progress float64, speed string, fps float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress[id] = progress
	return nil
}

// --- jobs.ControlStore ---

func (s *fakeStore) GetJobByID(id int64) (*types.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	cp := *j
	return &cp, nil
}

func (s *fakeStore) CreateJob(job types.Job) (*types.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if job.ID == 0 {
		job.ID = int64(len(s.jobs) + 1)
	}
	if _, exists := s.byID[job.GUID]; exists {
		return nil, fmt.Errorf("duplicate guid %q", job.GUID)
	}
	cp := job
	s.jobs[job.ID] = &cp
	s.byID[job.GUID] = job.ID
	out := job
	return &out, nil
}

func (s *fakeStore) CreateEncode(ed types.Encode) (*types.Encode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := ed
	cp.EncodeID = ed.JobID*10 + 1
	return &cp, nil
}

func (s *fakeStore) CancelJob(id int64, newAttempt string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return "", false, sql.ErrNoRows
	}
	if !types.IsActiveStatus(j.Status) {
		return j.Status, false, nil
	}
	previous := j.Status
	j.Status = types.JobCancelled
	j.Attempt = newAttempt
	return previous, true, nil
}

func (s *fakeStore) BeginRestart(id int64, newAttempt string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return "", false, sql.ErrNoRows
	}
	if !types.IsFinishedStatus(j.Status) {
		return j.Status, false, nil
	}
	previous := j.Status
	j.Status = types.JobRestarting
	j.Attempt = newAttempt
	return previous, true, nil
}

func (s *fakeStore) RevertRestart(id int64, attempt string, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return sql.ErrNoRows
	}
	if j.Attempt == attempt && j.Status == types.JobRestarting {
		j.Status = to
	}
	return nil
}

func (s *fakeStore) ForceTerminal(id int64, attempt string, status string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return false, sql.ErrNoRows
	}
	if j.Attempt != attempt || !types.IsActiveStatus(j.Status) {
		return false, nil
	}
	j.Status = status
	return true, nil
}

func (s *fakeStore) UpdateJobStatusByID(id int, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[int64(id)]
	if !ok {
		return sql.ErrNoRows
	}
	j.Status = status
	return nil
}

var _ jobs.Store = (*fakeStore)(nil)
var _ jobs.ControlStore = (*fakeStore)(nil)

func (s *fakeStore) GetJobStatusByID(id int64) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return "", sql.ErrNoRows
	}
	return j.Status, nil
}
