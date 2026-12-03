package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// WritingMarker is an empty-ish marker object inside a snapshot folder. It
// is written before the first artifact and removed only once the snapshot is
// fully stored (including the S3 upload), so any process can tell "manifest
// exists but the snapshot is still being written" from "complete". List
// ignores it: it only accepts snapshot-ID directories, and verify reads what
// the manifest names. It is also removed by Delete with the rest of the
// snapshot.
const WritingMarker = ".writing"

// WritingStaleAfter bounds how long a marker keeps a snapshot off limits. A
// process killed without cleanup leaves its marker behind; after this long
// retention may treat the snapshot as prunable rather than protecting it
// forever.
const WritingStaleAfter = 24 * time.Hour

// writingMarkerBody encodes the moment the run claimed the snapshot, so a
// leftover marker from a crashed run can be aged out.
func writingMarkerBody(now time.Time) []byte {
	return []byte(now.UTC().Format(time.RFC3339Nano))
}

// markWriting places the writing marker in one store. It is best effort: a
// store that cannot hold the marker does not fail the run (the in-process
// lease still protects it from a same-process retention pass).
func markWriting(ctx context.Context, st Store, server, snapshot string) {
	if st == nil {
		return
	}
	w, err := st.Create(ctx, server, snapshot, WritingMarker)
	if err != nil {
		return
	}
	if _, err := w.Write(writingMarkerBody(time.Now())); err != nil {
		w.Abort()
		return
	}
	if err := w.Commit(); err != nil {
		w.Abort()
	}
}

// clearWriting removes the marker from every configured store, detached from
// a cancelled ctx, so a snapshot that finished is immediately prunable by any
// process.
func clearWriting(ctx context.Context, stores *Stores, server, snapshot string) {
	if stores == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	for _, st := range []Store{stores.Local, stores.Remote} {
		if rm, ok := st.(interface {
			RemoveFile(context.Context, string, string, string) error
		}); ok {
			rm.RemoveFile(ctx, server, snapshot, WritingMarker)
		}
	}
}

// SnapshotInFlight reports whether some process is still writing snapshot:
// either this process holds its lease, or a live writing marker exists in
// either store. Retention must never prune such a snapshot.
func SnapshotInFlight(ctx context.Context, stores *Stores, server, snapshot string) bool {
	if stores == nil {
		return false
	}
	if InUse(stores, server, snapshot) {
		return true
	}
	for _, st := range []Store{stores.Local, stores.Remote} {
		if st == nil {
			continue
		}
		if writingRecent(ctx, st, server, snapshot, WritingStaleAfter) {
			return true
		}
	}
	return false
}

// writingRecent reports whether st holds a writing marker for the snapshot
// that is younger than age. A marker that is present but unreadable counts as
// recent: it is safer to leave a snapshot alone than to delete one that may
// be mid-write.
func writingRecent(ctx context.Context, st Store, server, snapshot string, age time.Duration) bool {
	r, err := st.Open(ctx, server, snapshot, WritingMarker)
	if err != nil {
		return false
	}
	data, readErr := io.ReadAll(io.LimitReader(r, 64))
	r.Close()
	if readErr != nil {
		return true
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil {
		return true
	}
	return time.Since(t) < age
}

// busyWindow bounds how long a writing marker makes a *different process*
// treat a server as busy. It is shorter than WritingStaleAfter: a marker
// left by a crashed run blocks new runs only for this long, while retention
// keeps protecting the snapshot until the longer WritingStaleAfter.
const busyWindow = time.Hour

// ServerInFlight reports the snapshot of server that another process is
// still writing, if any, by looking for a recent writing marker in either
// store. Together with the in-process lease this makes a second run of the
// same server fail instead of writing it concurrently. Check-then-write is
// not atomic without a storage-side lock, so the two runs can still overlap
// for the instant before the first marker lands; nextFreeSnapshotID keeps
// them from sharing a directory even then.
func ServerInFlight(ctx context.Context, stores *Stores, server string) (snapshot string, busy bool) {
	if stores == nil {
		return "", false
	}
	// Only the newest snapshots can be in flight; NewSnapshotID is chosen
	// from the current time. Checking a few keeps the cost a handful of
	// requests rather than a scan of the whole history.
	const window = 3
	seen := map[string]bool{}
	for _, st := range []Store{stores.Local, stores.Remote} {
		if st == nil {
			continue
		}
		ids, err := st.SnapshotIDs(ctx, server)
		if err != nil {
			continue
		}
		if len(ids) > window {
			ids = ids[:window]
		}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			if writingRecent(ctx, st, server, id, busyWindow) {
				return id, true
			}
		}
	}
	return "", false
}

// BusyError reports that a backup run for a server could not start because
// another run is already writing a snapshot of that server into the same
// storage. A second run must fail instead of racing the first into the same
// <server>/<snapshot> directory.
type BusyError struct {
	Server   string
	Snapshot string
}

func (e *BusyError) Error() string {
	if e.Snapshot != "" {
		return fmt.Sprintf("server %q is already being backed up (snapshot %s in progress)", e.Server, e.Snapshot)
	}
	return fmt.Sprintf("server %q is already being backed up", e.Server)
}

// IsServerBusy reports whether err is (or wraps) a BusyError.
func IsServerBusy(err error) bool {
	var b *BusyError
	return errors.As(err, &b)
}

// Lease marks one server as being written by this process. A run holds it
// from before it connects until it has completely finished, including the
// upload to S3, so a concurrent run of the same server fails and retention
// can tell which snapshot is off limits.
type Lease struct {
	server   string
	snapshot string
	keys     []string
	once     sync.Once
}

var inflight = struct {
	sync.Mutex
	m map[string]*Lease
}{m: map[string]*Lease{}}

// lockKeys names one storage location and server. Both stores are locked, so
// a run that writes local+S3 conflicts with a run configured for either side
// alone at the same place. The server name keeps different servers parallel.
func lockKeys(stores *Stores, server string) []string {
	var keys []string
	if stores.Local != nil {
		keys = append(keys, "local|"+filepath.Clean(stores.Local.Where())+"|"+server)
	}
	if stores.Remote != nil {
		keys = append(keys, stores.Remote.Name()+"|"+stores.Remote.Where()+"|"+server)
	}
	return keys
}

// Acquire leases the right to write snapshot for server. It never waits: if
// any location already has a running snapshot of that server, the caller gets
// a *BusyError naming it. The returned Lease must be Release'd when the run
// ends, whatever the outcome; Release is safe to call more than once.
func Acquire(stores *Stores, server, snapshot string) (*Lease, error) {
	if stores == nil {
		return nil, errors.New("no storage configured")
	}
	keys := lockKeys(stores, server)
	if len(keys) == 0 {
		return nil, errors.New("no storage configured")
	}
	inflight.Lock()
	defer inflight.Unlock()
	for _, k := range keys {
		if other, ok := inflight.m[k]; ok {
			return nil, &BusyError{Server: server, Snapshot: other.snapshot}
		}
	}
	l := &Lease{server: server, snapshot: snapshot, keys: keys}
	for _, k := range keys {
		inflight.m[k] = l
	}
	return l, nil
}

// Release frees the lease. Calling it more than once is harmless.
func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		inflight.Lock()
		defer inflight.Unlock()
		for _, k := range l.keys {
			if inflight.m[k] == l {
				delete(inflight.m, k)
			}
		}
	})
}

// InUse reports whether a run in this process is currently writing snapshot
// of server into stores. Retention uses it to leave a snapshot alone while it
// is still being written, even if a copy already looks complete (the local
// manifest is written before the S3 upload starts).
func InUse(stores *Stores, server, snapshot string) bool {
	if snapshot == "" || stores == nil {
		return false
	}
	inflight.Lock()
	defer inflight.Unlock()
	for _, k := range lockKeys(stores, server) {
		if l, ok := inflight.m[k]; ok && l.snapshot == snapshot {
			return true
		}
	}
	return false
}

// BusySnapshot returns the snapshot a run in this process is writing for
// server, if any. It answers "is this server busy at all" when the snapshot
// ID is not known yet (for example during the SSH connection phase).
func BusySnapshot(stores *Stores, server string) (snapshot string, busy bool) {
	if stores == nil {
		return "", false
	}
	inflight.Lock()
	defer inflight.Unlock()
	for _, k := range lockKeys(stores, server) {
		if l, ok := inflight.m[k]; ok {
			return l.snapshot, true
		}
	}
	return "", false
}
