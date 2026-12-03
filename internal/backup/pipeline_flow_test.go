package backup_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"

	"github.com/kushal1o1/bunker/internal/backup"
	"github.com/kushal1o1/bunker/internal/execx"
)

// --- a scripted in-process executor ---------------------------------------

// scriptExec answers one artifact command with bytes a test registered. It
// stands in for an SSH connection in the pull pipeline's failure tests.
type scriptExec struct {
	mu   sync.Mutex
	byID map[string]*scriptProc // keyed by Artifact.ID
	arts []backup.Artifact
}

func newScriptExec(arts []backup.Artifact) *scriptExec {
	return &scriptExec{byID: map[string]*scriptProc{}, arts: arts}
}

// on registers what artifact id writes and its exit code.
func (s *scriptExec) on(id, out string, code int) *scriptProc {
	p := &scriptProc{out: out, code: code}
	s.mu.Lock()
	s.byID[id] = p
	s.mu.Unlock()
	return p
}

func (s *scriptExec) Exec(ctx context.Context, argv []string) (execx.Process, error) {
	s.mu.Lock()
	var match *scriptProc
	for _, a := range s.arts {
		if execx.ShellJoin(a.Argv()) == execx.ShellJoin(argv) {
			match = s.byID[a.ID()]
		}
	}
	s.mu.Unlock()
	if match == nil {
		return nil, fmt.Errorf("scriptExec: no handler for %q", execx.ShellJoin(argv))
	}
	match.ctx = ctx
	return match, nil
}

type scriptProc struct {
	out  string
	code int
	ctx  context.Context

	// gate, when non-nil, holds the stream until it is closed. A cancelled
	// ctx ends the stream with its error, like a connection torn down.
	gate   chan struct{}
	offset int
	once   sync.Once
}

func (p *scriptProc) Stdout() io.Reader { return p }

func (p *scriptProc) Read(b []byte) (int, error) {
	if p.gate != nil {
		select {
		case <-p.gate:
		case <-p.ctx.Done():
			return 0, fmt.Errorf("cancelled: %w", p.ctx.Err())
		}
	}
	if p.offset >= len(p.out) {
		return 0, io.EOF
	}
	n := copy(b, p.out[p.offset:])
	p.offset += n
	return n, nil
}

func (p *scriptProc) Wait() error {
	if p.code != 0 {
		return fmt.Errorf("remote exit %d", p.code)
	}
	return nil
}

func (p *scriptProc) Kill() error {
	p.once.Do(func() {
		if p.gate != nil {
			close(p.gate)
		}
	})
	return nil
}

// --- helpers --------------------------------------------------------------

func testIdentity(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func onePathArtifact() backup.Artifact {
	return &backup.FilesArtifact{RemotePath: "/srv/data"}
}

func listIDs(t *testing.T, dir string) []string {
	t.Helper()
	info, err := backup.ListSnapshots(dir, "web")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range info {
		out = append(out, s.ID+":"+s.Status.String())
	}
	return out
}

// --- pipeline tests -------------------------------------------------------

func TestTakeSnapshotFailureLeavesNothingForList(t *testing.T) {
	dir := t.TempDir()
	art := onePathArtifact()
	ex := newScriptExec([]backup.Artifact{art})
	ex.on(art.ID(), "partial-bytes", 1)

	if _, err := backup.TakeSnapshot(context.Background(), ex, &backup.LocalStore{Dir: dir}, "web", []backup.Artifact{art}, testIdentity(t).Recipient(), nil); err == nil {
		t.Fatal("TakeSnapshot succeeded with a failing command")
	}
	if ids := listIDs(t, dir); len(ids) != 0 {
		t.Fatalf("failed snapshot is still listable: %v", ids)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("failed run left %d entries in the storage root", len(entries))
	}
}

// Cancelling mid-stream must leave nothing behind, and cleanup must still run
// although ctx is already cancelled.
func TestTakeSnapshotCancelCleansUpAfterCtxCancelled(t *testing.T) {
	dir := t.TempDir()
	art := onePathArtifact()
	ex := newScriptExec([]backup.Artifact{art})
	p := ex.on(art.ID(), strings.Repeat("x", 64<<10), 0)
	p.gate = make(chan struct{}) // never closed: only ctx can end the stream

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel while the artifact is blocked mid-stream; the reader notices
	// ctx on its own and the run has to clean up with a dead ctx.
	cancel()

	if _, err := backup.TakeSnapshot(ctx, ex, &backup.LocalStore{Dir: dir}, "web", []backup.Artifact{art}, testIdentity(t).Recipient(), nil); err == nil {
		t.Fatal("TakeSnapshot succeeded despite cancellation")
	}
	if ids := listIDs(t, dir); len(ids) != 0 {
		t.Fatalf("cancelled snapshot is still listable: %v", ids)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("cancelled run left %d entries in the storage root", len(entries))
	}
}

func TestTakeSnapshotSuccessIsComplete(t *testing.T) {
	dir := t.TempDir()
	art := onePathArtifact()
	id := testIdentity(t)
	ex := newScriptExec([]backup.Artifact{art})
	ex.on(art.ID(), "hello world", 0)

	man, err := backup.TakeSnapshot(context.Background(), ex, &backup.LocalStore{Dir: dir}, "web", []backup.Artifact{art}, id.Recipient(), nil)
	if err != nil {
		t.Fatalf("TakeSnapshot: %v", err)
	}
	info, err := backup.ListSnapshots(dir, "web")
	if err != nil || len(info) != 1 {
		t.Fatalf("ListSnapshots = %+v, %v", info, err)
	}
	if info[0].Status != backup.Complete || info[0].ID != man.Snapshot {
		t.Fatalf("snapshot %s is %s, want complete", man.Snapshot, info[0].Status)
	}

	f, err := os.Open(filepath.Join(backup.SnapshotDir(dir, "web", man.Snapshot), man.Artifacts[0].File))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := decryptToString(t, f, id); got != "hello world" {
		t.Fatalf("decrypted artifact = %q, want %q", got, "hello world")
	}
}

// Cleanup must reach every configured store, even when ctx was cancelled
// before it started.
func TestCleanupSnapshotRunsAfterCancellationAcrossStores(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	local := &recordingStore{name: "local", where: "/local"}
	remote := &recordingStore{name: "s3", where: "s3://bucket"}
	err := backup.CleanupSnapshot(ctx, &backup.Stores{Local: local, Remote: remote}, "web", "2026-10-17T09-00-00")
	if err != nil {
		t.Fatalf("CleanupSnapshot: %v", err)
	}
	if !local.deleted() || !remote.deleted() {
		t.Fatalf("cleanup did not reach both stores: local=%v remote=%v", local.deleted(), remote.deleted())
	}
	if local.ctxCancelled() || remote.ctxCancelled() {
		t.Fatalf("cleanup ran with a cancelled ctx: local=%v remote=%v", local.ctxCancelled(), remote.ctxCancelled())
	}
}

// One failing store must not stop cleanup of the other.
func TestCleanupSnapshotContinuesAfterOneStoreFails(t *testing.T) {
	local := &recordingStore{name: "local", where: "/local", fail: true}
	remote := &recordingStore{name: "s3", where: "s3://bucket"}
	err := backup.CleanupSnapshot(context.Background(), &backup.Stores{Local: local, Remote: remote}, "web", "2026-10-17T09-00-00")
	if err == nil {
		t.Fatal("CleanupSnapshot returned nil, want the failing store's error")
	}
	if !remote.deleted() {
		t.Fatal("a failing local delete stopped the S3 cleanup")
	}
}

// recordingStore records Delete calls and whether its ctx was cancelled.
type recordingStore struct {
	name, where string
	fail        bool

	mu        sync.Mutex
	sawDelete bool
	cancelled bool
}

func (r *recordingStore) Name() string  { return r.name }
func (r *recordingStore) Where() string { return r.where }
func (r *recordingStore) Create(_ context.Context, _, _, _ string) (backup.ArtifactWriter, error) {
	return nil, fmt.Errorf("unused")
}
func (r *recordingStore) PutManifest(_ context.Context, _ *backup.Manifest) error { return nil }
func (r *recordingStore) Manifest(_ context.Context, _, _ string) (*backup.Manifest, error) {
	return nil, fmt.Errorf("unused")
}
func (r *recordingStore) Open(_ context.Context, _, _, _ string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("unused")
}
func (r *recordingStore) List(_ context.Context, _ string) ([]backup.SnapshotInfo, error) {
	return nil, nil
}
func (r *recordingStore) SnapshotIDs(_ context.Context, _ string) ([]string, error) { return nil, nil }

func (r *recordingStore) Delete(ctx context.Context, _, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sawDelete = true
	if ctx.Err() != nil {
		r.cancelled = true
	}
	if r.fail {
		return fmt.Errorf("%s: delete refused", r.name)
	}
	return nil
}

func (r *recordingStore) deleted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sawDelete
}

func (r *recordingStore) ctxCancelled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelled
}

// decryptToString decrypts an age+zstd artifact with the test identity.
func decryptToString(t *testing.T, r io.Reader, id *age.X25519Identity) string {
	t.Helper()
	ar, err := age.Decrypt(r, id)
	if err != nil {
		t.Fatalf("age decrypt: %v", err)
	}
	zr, err := zstd.NewReader(ar)
	if err != nil {
		t.Fatalf("zstd reader: %v", err)
	}
	defer zr.Close()
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	return string(data)
}
