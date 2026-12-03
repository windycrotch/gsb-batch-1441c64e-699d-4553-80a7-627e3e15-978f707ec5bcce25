package recorder

import (
	"path/filepath"
	"sync"
)

// ActiveRegistry tracks the recordings that are currently open and being
// written. Cleanup uses it to include the active sessions' footprint in the
// quota accounting and to never select their temporary files for deletion.
type ActiveRegistry struct {
	mu   sync.RWMutex
	recs map[*AsciicastV3Recorder]struct{}
}

func NewActiveRegistry() *ActiveRegistry {
	return &ActiveRegistry{
		recs: make(map[*AsciicastV3Recorder]struct{}),
	}
}

// Register adds an open recorder to the registry. It is safe to call with a
// nil registry or recorder.
func (r *ActiveRegistry) Register(rec *AsciicastV3Recorder) {
	if r == nil || rec == nil {
		return
	}
	r.mu.Lock()
	r.recs[rec] = struct{}{}
	r.mu.Unlock()
}

// Unregister removes a recorder once its session has finished.
func (r *ActiveRegistry) Unregister(rec *AsciicastV3Recorder) {
	if r == nil || rec == nil {
		return
	}
	r.mu.Lock()
	delete(r.recs, rec)
	r.mu.Unlock()
}

// ActiveSnapshot returns the cleaned temporary file paths of every recorder
// still open, mapped to the current size of its on-disk file as reported by
// the open handle. Directory-entry metadata for a file being concurrently
// written can be stale (or zero on some platforms), so cleanup must use these
// live sizes when accounting for active sessions.
func (r *ActiveRegistry) ActiveSnapshot() map[string]int64 {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	recs := make([]*AsciicastV3Recorder, 0, len(r.recs))
	for rec := range r.recs {
		recs = append(recs, rec)
	}
	r.mu.RUnlock()

	snapshot := make(map[string]int64, len(recs))
	for _, rec := range recs {
		snapshot[filepath.Clean(rec.TmpPath())] = rec.UsageBytes()
	}
	return snapshot
}

// ActiveTmpPaths returns the cleaned temporary file paths of every recorder
// still open. These paths must be excluded from cleanup deletion candidates.
func (r *ActiveRegistry) ActiveTmpPaths() map[string]struct{} {
	snapshot := r.ActiveSnapshot()
	paths := make(map[string]struct{}, len(snapshot))
	for path := range snapshot {
		paths[path] = struct{}{}
	}
	return paths
}

// ActiveUsageBytes returns the total current on-disk size of the temporary
// files belonging to open recorders.
func (r *ActiveRegistry) ActiveUsageBytes() int64 {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	recs := make([]*AsciicastV3Recorder, 0, len(r.recs))
	for rec := range r.recs {
		recs = append(recs, rec)
	}
	r.mu.RUnlock()

	var total int64
	for _, rec := range recs {
		total += rec.UsageBytes()
	}
	return total
}

// ActiveCount returns the number of open recorders.
func (r *ActiveRegistry) ActiveCount() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.recs)
}
