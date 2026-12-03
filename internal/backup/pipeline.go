package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
	"github.com/kushal1o1/bunker/internal/config"
	"github.com/kushal1o1/bunker/internal/execx"
	"github.com/kushal1o1/bunker/internal/pathexp"
	"github.com/kushal1o1/bunker/internal/sshx"
)

type Result struct {
	Server   string
	Snapshot string
	// Dir is the local snapshot folder, or "" when storage is S3 only.
	Dir       string
	Artifacts []ArtifactEntry
	// UploadErr is set when the snapshot was stored locally but copying it
	// to S3 failed. The local snapshot is complete and usable.
	UploadErr error
}

type Runner struct {
	Cfg *config.Config
	// Stores is where snapshots go. Nil means open them from Cfg.
	Stores *Stores
	// Progress receives events as the run advances. It may be nil. With
	// several servers running at once it is called from several goroutines,
	// so it must be safe for concurrent use.
	Progress func(Event)
}

// EventKind identifies a step of one server's run.
type EventKind int

const (
	// Connecting: the run started and is opening the SSH connection.
	Connecting EventKind = iota
	// ArtifactStarted: the remote command for one artifact is about to run.
	ArtifactStarted
	// ArtifactDone: one artifact is stored and checksummed.
	ArtifactDone
	// Uploading: copying artifact Index of Total from local storage to S3.
	Uploading
)

// Event is one progress update from Runner.Run. Index is 1-based within
// Total artifacts; Size and Elapsed are set on ArtifactDone.
type Event struct {
	Server   string
	Kind     EventKind
	Artifact string
	Index    int
	Total    int
	Size     int64
	Elapsed  time.Duration
}

func (r *Runner) emit(e Event) {
	if r.Progress != nil {
		r.Progress(e)
	}
}

func (r *Runner) stores() (*Stores, error) {
	if r.Stores != nil {
		return r.Stores, nil
	}
	return OpenStores(r.Cfg)
}

// Run pulls a full snapshot from one server into local storage. It only ever
// executes the allowlisted commands on the remote side and reads their stdout.
//
// A run first claims the server's in-flight slot. If another run of the same
// server into the same storage is still going, it fails with a BusyError
// before connecting or writing anything. The slot is released when Run
// returns, whatever the outcome, so the next run can start.
func (r *Runner) Run(ctx context.Context, serverName string) (*Result, error) {
	spec := r.Cfg.Servers[serverName]

	stores, err := r.stores()
	if err != nil {
		return nil, err
	}
	store := stores.Primary()

	// Claim before connecting: a second run must fail on the server, not
	// after both have opened the same snapshot directory. The ID is bumped
	// past anything already stored so a run that starts in the same second
	// as the previous one cannot overwrite a complete snapshot.
	snapshot, err := nextFreeSnapshotID(ctx, stores, serverName, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	// Acquire fails with a BusyError naming the in-flight snapshot if this
	// process already has a run for the server.
	held, err := Acquire(stores, serverName, snapshot)
	if err != nil {
		return nil, err
	}
	defer held.Release()
	// A run from another process has no lease here; its writing marker is
	// what makes this server busy for us.
	if other, busy := ServerInFlight(ctx, stores, serverName); busy {
		return nil, &BusyError{Server: serverName, Snapshot: other}
	}

	// Any failure, including cancellation, removes the snapshot from every
	// store: a partial copy must never look like a backup. The writing
	// marker is dropped first so no process keeps treating the snapshot as
	// in flight.
	failCleanup := func(snapshot string) error {
		clearWriting(ctx, stores, serverName, snapshot)
		return CleanupSnapshot(ctx, stores, serverName, snapshot)
	}
	// Mark before connecting, so another process sees this server as busy
	// from the moment this run claims it; the marker is removed again if the
	// connection fails before any artifact is written.
	markWriting(ctx, store, serverName, snapshot)
	r.emit(Event{Server: serverName, Kind: Connecting})
	client, err := sshx.Connect(ctx, sshx.Config{
		Host:       spec.Host,
		Port:       spec.SSH.Port,
		User:       spec.SSH.User,
		KeyPath:    pathexp.Expand(spec.SSH.Key),
		KnownHosts: pathexp.Expand(spec.SSH.KnownHosts),
		Timeout:    spec.SSH.ConnectTimeout,
		KeepAlive:  spec.SSH.KeepAliveInterval,
	})
	if err != nil {
		failCleanup(snapshot)
		return nil, err
	}
	defer client.Close()

	recipient, err := ResolveRecipient(r.Cfg.Encryption)
	if err != nil {
		failCleanup(snapshot)
		return nil, err
	}

	man, err := takeSnapshot(ctx, sshExecutor{client}, store, serverName, buildArtifacts(spec), recipient, r.emit, snapshot, failCleanup)
	if err != nil {
		return nil, err
	}

	res := &Result{Server: serverName, Snapshot: snapshot, Artifacts: man.Artifacts}
	if stores.Local != nil {
		res.Dir = SnapshotDir(r.Cfg.Storage.Dir, serverName, snapshot)
	}
	if stores.Both() {
		// The SSH session is no longer needed; free it before a long upload.
		client.Close()
		created, _ := time.Parse(snapshotLayout, snapshot)
		info := SnapshotInfo{ID: snapshot, Created: created, Status: Complete, Manifest: man}
		res.UploadErr = CopySnapshot(ctx, stores.Local, stores.Remote, info, serverName, func(i, n int) {
			r.emit(Event{Server: serverName, Kind: Uploading, Index: i, Total: n})
		})
		// A cancelled run is not a backup: drop the local copy too. A plain
		// upload failure keeps the complete local snapshot (UploadErr).
		if err := ctx.Err(); err != nil {
			failCleanup(snapshot)
			return nil, err
		}
	} else if err := ctx.Err(); err != nil {
		failCleanup(snapshot)
		return nil, err
	}
	// Only now is the snapshot complete everywhere: release it for retention.
	clearWriting(ctx, stores, serverName, snapshot)
	return res, nil
}

// TakeSnapshot runs each artifact's command through ex and stores the
// result as one new snapshot of server: artifacts first, manifest.json last,
// so the snapshot only counts once it is whole. On any failure, including
// ctx being cancelled, the partial snapshot is deleted (best effort) and the
// error returned. emit may be nil. Pull mode and the agent both use it.
func TakeSnapshot(ctx context.Context, ex execx.Executor, store Store, server string, arts []Artifact, recipient *age.X25519Recipient, emit func(Event)) (*Manifest, error) {
	// One store, but the same rules as a pull run: a second snapshot of the
	// same server may not be written into the same place at the same time, and
	// the ID is bumped past anything already stored so two runs in the same
	// second cannot overwrite each other.
	single := &Stores{Local: store}
	snapshot, err := nextFreeSnapshotID(ctx, single, server, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	// Acquire fails with a BusyError if this process is already writing the
	// server; a run from another process is caught by its writing marker.
	lease, err := Acquire(single, server, snapshot)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	markWriting(ctx, store, server, snapshot)
	man, err := takeSnapshot(ctx, ex, store, server, arts, recipient, emit, snapshot, func(snapshot string) error {
		clearWriting(ctx, single, server, snapshot)
		cleanup(ctx, store, server, snapshot)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The single store holds the whole snapshot now; it is safe to prune.
	clearWriting(ctx, &Stores{Local: store}, server, snapshot)
	return man, nil
}

// takeSnapshot is TakeSnapshot with a preallocated snapshot ID and an
// explicit failure cleanup, so a pull run can clean both stores. cleanup must
// be safe to call after ctx is cancelled and must not block indefinitely.
func takeSnapshot(ctx context.Context, ex execx.Executor, store Store, server string, arts []Artifact, recipient *age.X25519Recipient, emit func(Event), snapshot string, cleanup func(snapshot string) error) (*Manifest, error) {
	if emit == nil {
		emit = func(Event) {}
	}
	now := time.Now().UTC()
	fail := func(err error) (*Manifest, error) {
		// Cleanup is best effort: the original failure is what the caller
		// needs to see, not a secondary delete error.
		_ = cleanup(snapshot)
		return nil, err
	}
	if len(arts) == 0 {
		return fail(fmt.Errorf("%s: nothing to back up", server))
	}

	man := &Manifest{
		Server:    server,
		Snapshot:  snapshot,
		CreatedAt: now.Format(time.RFC3339),
		Recipient: recipient.String(),
	}
	for i, art := range arts {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		emit(Event{Server: server, Kind: ArtifactStarted, Artifact: art.ID(), Index: i + 1, Total: len(arts)})
		start := time.Now()
		entry, err := pull(ctx, ex, art, store, server, snapshot, recipient)
		if err != nil {
			return fail(fmt.Errorf("%s: %w", art.ID(), err))
		}
		man.Artifacts = append(man.Artifacts, entry)
		emit(Event{Server: server, Kind: ArtifactDone, Artifact: art.ID(), Index: i + 1, Total: len(arts), Size: entry.Size, Elapsed: time.Since(start)})
	}

	if err := store.PutManifest(ctx, man); err != nil {
		return fail(fmt.Errorf("write manifest: %w", err))
	}
	return man, nil
}

// nextFreeSnapshotID returns the current snapshot ID, advanced one second at
// a time until it collides with nothing already stored for server in either
// store. Without this, starting a second run in the same second as the first
// would reuse that snapshot's directory and overwrite a complete backup.
//
// A store that cannot be listed is skipped: the run itself reports that
// store's failure later (and the local snapshot is kept, as before), which is
// better than refusing to start.
func nextFreeSnapshotID(ctx context.Context, stores *Stores, server string, now time.Time) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, st := range []Store{stores.Local, stores.Remote} {
		if st == nil {
			continue
		}
		ids, err := st.SnapshotIDs(ctx, server)
		if err != nil {
			continue
		}
		for _, id := range ids {
			taken[id] = true
		}
	}
	return probeSnapshotID(now, taken), nil
}

// probeSnapshotID walks forward from now until it finds an unused ID. A
// snapshot ID has one-second resolution, so a collision is one second away.
func probeSnapshotID(now time.Time, taken map[string]bool) string {
	t := now.UTC().Truncate(time.Second)
	for {
		id := NewSnapshotID(t)
		if !taken[id] {
			return id
		}
		t = t.Add(time.Second)
	}
}

// pull streams one artifact off the server: zstd-compress, age-encrypt, and
// write to the store, hashing the stored bytes on the way through.
func pull(ctx context.Context, ex execx.Executor, art Artifact, store Store, server, snapshot string, recipient *age.X25519Recipient) (ArtifactEntry, error) {
	// Everything that can fail locally is set up *before* the command starts.
	// Once Exec returns, the command is already writing into its stdout pipe;
	// if we then failed on a local error we would have to tear the process
	// down mid-stream, and pg_dump can block writing into a full pipe that
	// nothing is draining.
	rel := art.FilePath()
	w, err := store.Create(ctx, server, snapshot, rel)
	if err != nil {
		return ArtifactEntry{}, err
	}
	h := sha256.New()
	counted := &countWriter{}
	encW, err := age.Encrypt(io.MultiWriter(w, h, counted), recipient)
	if err != nil {
		w.Abort()
		return ArtifactEntry{}, fmt.Errorf("age encrypt: %w", err)
	}
	zw, err := zstd.NewWriter(encW)
	if err != nil {
		w.Abort()
		return ArtifactEntry{}, fmt.Errorf("zstd encoder: %w", err)
	}

	proc, err := ex.Exec(ctx, art.Argv())
	if err != nil {
		zw.Close()
		w.Abort()
		return ArtifactEntry{}, err
	}
	defer proc.Kill()

	abort := func(err error) (ArtifactEntry, error) {
		zw.Close()
		w.Abort()
		return ArtifactEntry{}, err
	}
	if _, err := io.Copy(zw, proc.Stdout()); err != nil {
		return abort(fmt.Errorf("stream: %w", err))
	}
	if err := zw.Close(); err != nil {
		return abort(fmt.Errorf("finalize zstd: %w", err))
	}
	if err := encW.Close(); err != nil {
		w.Abort()
		return ArtifactEntry{}, fmt.Errorf("finalize age: %w", err)
	}
	// Wait before Commit: a command that failed (pg_dump exit 1) must
	// never leave a committed artifact behind.
	if err := proc.Wait(); err != nil {
		w.Abort()
		return ArtifactEntry{}, err
	}
	if err := w.Commit(); err != nil {
		w.Abort()
		return ArtifactEntry{}, err
	}

	return ArtifactEntry{
		ID:     art.ID(),
		File:   rel,
		Size:   counted.n,
		SHA256: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// sshExecutor runs artifacts over an SSH connection: argv is quoted for the
// remote shell.
type sshExecutor struct{ c *sshx.Client }

func (e sshExecutor) Exec(ctx context.Context, argv []string) (execx.Process, error) {
	p, err := e.c.Exec(ctx, execx.ShellJoin(argv))
	if err != nil {
		return nil, err
	}
	return p, nil
}

// countWriter counts bytes written through it.
type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

func totalSize(arts []ArtifactEntry) int64 {
	var n int64
	for _, a := range arts {
		n += a.Size
	}
	return n
}
