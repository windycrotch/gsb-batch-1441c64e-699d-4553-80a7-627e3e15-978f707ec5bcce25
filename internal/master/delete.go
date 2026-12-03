// delete.go implements the unified instance deletion semantics shared by the
// single-instance DELETE endpoint, the new batch-delete endpoint, and the MCP
// delete_instance tool. It coordinates with the periodic maintenance tasks
// through per-instance locks and the Instance.deleted flag, guarantees that a
// deleted instance is fully stopped (graceful within GracefulTimeout, then
// force-killed), removed from the registry only after the process is reaped,
// and persisted before the caller observes success.
package master

import (
	"encoding/json"
	"net/http"
	"sync"
)

// Batch deletion limits and per-id outcome statuses. The status strings are
// part of the HTTP contract of POST /api/v1/instances/batch-delete and are
// returned verbatim for every requested id.
const (
	// MaxBatchDeleteIDs is the maximum number of ids accepted in one
	// batch-delete request. Larger batches are rejected with 400 and no
	// instance is touched.
	MaxBatchDeleteIDs = 100

	// DeleteResultDeleted means the id existed (and was not the API key) and
	// the instance was stopped, removed from the registry, and persisted.
	DeleteResultDeleted = "deleted"

	// DeleteResultNotFound means no instance with that id is registered.
	DeleteResultNotFound = "not_found"

	// DeleteResultForbidden means the id refers to a protected resource that
	// must never be deleted (the special APIKeyID entry).
	DeleteResultForbidden = "forbidden"
)

// BatchDeleteRequest is the body of POST /api/v1/instances/batch-delete.
type BatchDeleteRequest struct {
	IDs []string `json:"ids"`
}

// BatchDeleteResult is the per-id outcome returned in the batch response array.
// ID echoes the requested id and Status is one of DeleteResultDeleted,
// DeleteResultNotFound, or DeleteResultForbidden.
type BatchDeleteResult struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// deleteLockFor returns the per-instance mutex used to serialize deletion and
// restart/control operations for the given id. Locks are created lazily and
// never removed; the map is guarded by deleteMu.
func (m *Master) deleteLockFor(id string) *sync.Mutex {
	m.deleteMu.Lock()
	defer m.deleteMu.Unlock()
	if m.deleteLocks == nil {
		m.deleteLocks = make(map[string]*sync.Mutex)
	}
	lock, ok := m.deleteLocks[id]
	if !ok {
		lock = &sync.Mutex{}
		m.deleteLocks[id] = lock
	}
	return lock
}

// DeleteInstance is the single shared deletion semantic for every delete path
// (REST DELETE /instances/{id}, REST POST /instances/batch-delete, and MCP
// delete_instance).
//
// For APIKeyID it returns DeleteResultForbidden without touching anything.
// Otherwise it acquires the per-id lifecycle lock (so a concurrent periodic
// restart or another delete cannot interleave), re-checks the registry, marks
// the instance deleted before any process operation (so periodic restart and
// cleanup tasks and log writers skip it), stops the child process through the
// shared StopInstance path (graceful signal within GracefulTimeout, force kill
// afterwards; the call returns only after the process is reaped), removes the
// entry from the registry, synchronously persists the state file, and broadcasts
// an SSE "delete" event.
//
// The returned status is one of the DeleteResult* constants.
func (m *Master) DeleteInstance(id string) string {
	if id == APIKeyID {
		return DeleteResultForbidden
	}

	lock := m.deleteLockFor(id)
	lock.Lock()
	defer lock.Unlock()

	instance, ok := m.FindInstance(id)
	if !ok {
		return DeleteResultNotFound
	}

	// Mark for deletion FIRST and publish the flag. Every background path
	// (periodic restart/cleanup, log writer, heartbeat monitor) checks this
	// flag and the StartInstance guard refuses to relaunch a deleted instance.
	instance.deleted = true
	m.Instances.Store(id, instance)

	// Stop the process and wait for full convergence. StopInstance is
	// idempotent and serialized by the instance's own stopMu; it performs the
	// graceful-signal -> wait GracefulTimeout -> force-kill sequence and only
	// returns once the child process has exited and been reaped.
	if instance.Status != "stopped" {
		m.StopInstance(instance)
	}

	// Remove from the registry only after the process has been stopped.
	m.Instances.Delete(id)

	// Persist synchronously so that when this call returns (and therefore when
	// the HTTP response is sent), the GOB state file no longer contains the
	// deleted entry. A failure is logged but the registry removal stands.
	if err := m.SaveState(); err != nil {
		m.Logger.Error("DeleteInstance: persist state after delete failed: %v [%v]", err, id)
	}

	m.SendSSEEvent("delete", instance)
	m.Logger.Info("Instance deleted: %v [%v]", instance.Alias, id)

	return DeleteResultDeleted
}

// HandleBatchDeleteInstances handles POST /api/v1/instances/batch-delete.
//
// Request body: {"ids":["id1","id2",...]}. The ids list must be non-empty and
// contain at most MaxBatchDeleteIDs (100) entries; validation failures return
// 400 with an explanatory JSON error and delete nothing. Duplicate ids within
// the request are de-duplicated for processing (each unique id is deleted at
// most once) while the response contains one result per requested id in
// original order. Each result status is "deleted", "not_found", or
// "forbidden"; the APIKeyID special entry is always "forbidden".
//
// The whole request is tracked by deleteWG so SIGTERM shutdown waits for an
// in-flight batch to converge before persisting final state and closing HTTP.
func (m *Master) HandleBatchDeleteInstances(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		HTTPError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	m.deleteWG.Add(1)
	defer m.deleteWG.Done()

	var req BatchDeleteRequest
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		HTTPError(w, "Invalid request body: expected JSON object with an \"ids\" array", http.StatusBadRequest)
		return
	}

	if len(req.IDs) == 0 {
		HTTPError(w, "Invalid request: \"ids\" must be a non-empty array", http.StatusBadRequest)
		return
	}

	if len(req.IDs) > MaxBatchDeleteIDs {
		HTTPError(w, "Invalid request: \"ids\" exceeds the maximum of 100 instances per batch-delete request", http.StatusBadRequest)
		return
	}

	// De-duplicate while preserving first-seen order. Processing goes through
	// the shared DeleteInstance core, which also serializes against concurrent
	// deletes and periodic tasks per id.
	uniqueIDs := make([]string, 0, len(req.IDs))
	seen := make(map[string]struct{}, len(req.IDs))
	for _, id := range req.IDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}

	outcomes := make(map[string]string, len(uniqueIDs))
	for _, id := range uniqueIDs {
		outcomes[id] = m.DeleteInstance(id)
	}

	// Emit one result per requested id, in request order, so clients can map
	// responses back to their input entries. Repeated ids share the single
	// processing outcome.
	results := make([]BatchDeleteResult, 0, len(req.IDs))
	for _, id := range req.IDs {
		results = append(results, BatchDeleteResult{
			ID:     id,
			Status: outcomes[id],
		})
	}

	WriteJSON(w, http.StatusOK, results)
}
