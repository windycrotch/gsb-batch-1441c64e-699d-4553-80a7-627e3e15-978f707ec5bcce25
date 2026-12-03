package backup_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/kushal1o1/bunker/internal/backup"
	"github.com/kushal1o1/bunker/internal/config"
	"github.com/kushal1o1/bunker/internal/model"
)

// gatedServer is a fake SSH server with one switch: while block is set, the
// artifact command waits until release is closed, so a test can race a
// second run, cancel a run, or prune storage while a snapshot is mid-write.
type gatedServer struct {
	inner *fakeServer

	mu      sync.Mutex
	started chan struct{} // a token per command that reached the responder
	release chan struct{} // closed by unblock
	block   bool
}

func startGatedServer(t *testing.T, block bool) *gatedServer {
	t.Helper()
	g := &gatedServer{
		started: make(chan struct{}, 16),
		release: make(chan struct{}),
		block:   block,
	}
	g.inner = startFakeServer(t, g.respond)
	return g
}

func (g *gatedServer) respond(cmd string) ([]byte, int) {
	g.mu.Lock()
	block := g.block
	g.mu.Unlock()
	select {
	case g.started <- struct{}{}:
	default:
	}
	if block {
		select {
		case <-g.release:
		case <-time.After(15 * time.Second): // never hang a failing test
		}
	}
	if strings.Contains(cmd, "tar ") {
		return []byte("FAKETAR" + strings.Repeat("x", 64)), 0
	}
	return []byte("unexpected command: " + cmd), 1
}

// unblock releases any responder waiting on the gate.
func (g *gatedServer) unblock() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

// waitStarted waits until one artifact command reached the fake server.
func (g *gatedServer) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the fake server to receive the artifact command")
	}
}

// --- config ---------------------------------------------------------------

// raceConfig builds a config that pulls one path from the gated server, with
// an optional local folder and an optional fake-S3 bucket.
func raceConfig(t *testing.T, g *gatedServer, localDir string, f *fakeS3) *config.Config {
	t.Helper()
	keyPath, khPath := writeAuthKeyFiles(t, g.inner)
	identity := writeIdentity(t)
	_, port, err := net.SplitHostPort(g.inner.addr)
	if err != nil {
		t.Fatal(err)
	}
	storage := "storage:\n"
	if localDir != "" {
		storage += "  dir: " + localDir + "\n"
	}
	cfgText := fmt.Sprintf(`servers:
  web:
    host: 127.0.0.1
    ssh:
      user: backup-svc
      port: %s
      key: %s
      known_hosts: %s
    backup:
      paths: [/srv/data]
%s
encryption:
  identity: %s
concurrency: 2
`, port, keyPath, khPath, storage, identity)

	cfgPath := filepath.Join(t.TempDir(), "bunker.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadTestConfig(t, cfgPath)
	if f != nil {
		cfg.Storage.S3 = &model.S3Spec{Endpoint: f.url, Bucket: testBucket, Prefix: "prod/"}
	}
	return cfg
}

type runOutcome struct {
	res *backup.Result
	err error
}

// runOne starts one Runner.Run in the background.
func runOne(r *backup.Runner, ctx context.Context) <-chan runOutcome {
	ch := make(chan runOutcome, 1)
	go func() {
		res, err := r.Run(ctx, "web")
		ch <- runOutcome{res, err}
	}()
	return ch
}

// --- tests ----------------------------------------------------------------

// Two runs of one server at the same time: exactly one proceeds and the other
// fails as busy, before writing anything. Storage ends with one complete
// snapshot.
func TestConcurrentRunsOfOneServerOnlyOneWrites(t *testing.T) {
	g := startGatedServer(t, true)
	dir := filepath.Join(t.TempDir(), "backups")
	cfg := raceConfig(t, g, dir, nil)
	r := &backup.Runner{Cfg: cfg}

	first := runOne(r, context.Background())
	g.waitStarted(t)
	second := runOne(r, context.Background())

	got := <-second
	if got.err == nil {
		t.Fatal("second run of a busy server succeeded, want a failure")
	}
	if !backup.IsServerBusy(got.err) {
		t.Fatalf("second run err = %v, want a BusyError", got.err)
	}
	if got.res != nil {
		t.Fatalf("busy run returned a result: %+v", got.res)
	}

	g.unblock()
	got = <-first
	if got.err != nil {
		t.Fatalf("first run failed: %v", got.err)
	}

	snaps, err := backup.ListSnapshots(dir, "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || snaps[0].Status != backup.Complete {
		t.Fatalf("storage has %d snapshot(s) (%+v), want exactly one complete", len(snaps), snaps)
	}
	if snaps[0].ID != got.res.Snapshot {
		t.Errorf("stored snapshot %s != successful run's %s", snaps[0].ID, got.res.Snapshot)
	}
}

// The slot is released when a run ends, so a later run of the same server
// succeeds and gets a fresh snapshot instead of overwriting the first one.
func TestRunAfterRunSucceedsWithNewSnapshot(t *testing.T) {
	g := startGatedServer(t, false)
	dir := filepath.Join(t.TempDir(), "backups")
	cfg := raceConfig(t, g, dir, nil)
	r := &backup.Runner{Cfg: cfg}

	res1, err := r.Run(context.Background(), "web")
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	res2, err := r.Run(context.Background(), "web")
	if err != nil {
		t.Fatalf("second (sequential) run: %v", err)
	}
	if res2.Snapshot == res1.Snapshot {
		t.Fatalf("second run reused snapshot ID %s", res1.Snapshot)
	}
	snaps, _ := backup.ListSnapshots(dir, "web")
	if len(snaps) != 2 {
		t.Fatalf("storage has %d snapshots, want 2", len(snaps))
	}
	for _, s := range snaps {
		if s.Status != backup.Complete {
			t.Errorf("snapshot %s is %s, want complete", s.ID, s.Status)
		}
	}
}

// A cancelled run leaves nothing that list can see and nothing verify can
// find, in local storage and in S3, including no open multipart uploads.
func TestCancelledRunCleansUpBothStores(t *testing.T) {
	f := startFakeS3(t)
	g := startGatedServer(t, true)
	dir := filepath.Join(t.TempDir(), "backups")
	cfg := raceConfig(t, g, dir, f)
	ctx, cancel := context.WithCancel(context.Background())

	r := &backup.Runner{Cfg: cfg, Stores: f.stores(t, cfg)}
	ch := runOne(r, ctx)
	g.waitStarted(t)
	// Remember the snapshot this run is writing, to prove it is gone after.
	inFlight, _ := backup.BusySnapshot(f.stores(t, cfg), "web")
	cancel()
	g.unblock() // the reader notices the cancelled ctx on its own

	got := <-ch
	if got.err == nil {
		t.Fatal("cancelled run returned a nil error")
	}

	// Local: no visible snapshot, and no leftover folder at all.
	if snaps, _ := backup.ListSnapshots(dir, "web"); len(snaps) != 0 {
		t.Fatalf("cancelled run left %d local snapshot(s): %+v", len(snaps), snaps)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "web")); len(entries) != 0 {
		t.Fatalf("cancelled run left %d entries under the local server folder", len(entries))
	}

	// S3: no visible snapshot and no stalled multipart upload.
	st := f.store(t, cfg)
	if snaps, err := st.List(context.Background(), "web"); err != nil || len(snaps) != 0 {
		t.Fatalf("cancelled run left S3 snapshots: %+v, %v", snaps, err)
	}
	assertNoIncompleteUploads(t, st, "prod/web/")

	// Verify on both stores reports the snapshot missing.
	if inFlight != "" {
		if _, err := (&backup.Verifier{Cfg: cfg, Store: &backup.LocalStore{Dir: dir}}).Verify(context.Background(), "web", inFlight); err == nil {
			t.Fatalf("verify found the cancelled local snapshot %s", inFlight)
		}
		if _, err := f.verifier(t, cfg).Verify(context.Background(), "web", inFlight); err == nil {
			t.Fatalf("verify found the cancelled S3 snapshot %s", inFlight)
		}
	} else {
		t.Fatal("could not observe the in-flight snapshot ID")
	}
}

// After a cancelled run the server is free again: the next run succeeds.
func TestRunSucceedsAfterCancelledRun(t *testing.T) {
	g := startGatedServer(t, true)
	dir := filepath.Join(t.TempDir(), "backups")
	cfg := raceConfig(t, g, dir, nil)
	r := &backup.Runner{Cfg: cfg}

	ctx, cancel := context.WithCancel(context.Background())
	ch := runOne(r, ctx)
	g.waitStarted(t)
	cancel()
	if got := <-ch; got.err == nil {
		t.Fatal("cancelled run returned a nil error")
	}

	g.unblock()
	g.mu.Lock()
	g.block = false
	g.mu.Unlock()
	if _, err := r.Run(context.Background(), "web"); err != nil {
		t.Fatalf("run after cancelled run: %v", err)
	}
	if snaps, _ := backup.ListSnapshots(dir, "web"); len(snaps) != 1 || snaps[0].Status != backup.Complete {
		t.Fatalf("after recovery, snapshots = %+v, want one complete", snaps)
	}
}

// --- helpers --------------------------------------------------------------

// assertNoIncompleteUploads fails if any multipart upload under prefix is
// still open in the bucket.
func assertNoIncompleteUploads(t *testing.T, st *backup.S3Store, prefix string) {
	t.Helper()
	res, err := st.CoreForTest().ListMultipartUploads(context.Background(), testBucket, prefix, "", "", "", 1000)
	if err != nil {
		if isNoSuchUploadErr(err) {
			return
		}
		t.Fatalf("list multipart uploads: %v", err)
	}
	if len(res.Uploads) != 0 {
		t.Fatalf("%d incomplete multipart upload(s) left under %q: %+v", len(res.Uploads), prefix, res.Uploads)
	}
}

func isNoSuchUploadErr(err error) bool {
	var er minio.ErrorResponse
	if errors.As(err, &er) {
		return er.Code == "NoSuchUpload" || er.Code == "NoSuchBucket" || er.Code == "NotFound"
	}
	return errors.Is(err, fs.ErrNotExist)
}

// Delete must abort multipart uploads that were started but never completed
// under the snapshot's prefix; otherwise a cancelled upload keeps costing
// storage and is invisible to a normal object listing.
func TestS3DeleteAbortsIncompleteUploads(t *testing.T) {
	f := startFakeS3(t)
	cfg := s3Config(t, stdResponder, f, false)
	ctx := context.Background()
	st := f.store(t, cfg)
	core := st.CoreForTest()

	const snapshot = "2026-10-17T09-00-00"
	key := "prod/vps-01/" + snapshot + "/files/srv-data.tar.zst.age"
	uploadID, err := core.NewMultipartUpload(ctx, testBucket, key, minio.PutObjectOptions{})
	if err != nil {
		t.Fatalf("start multipart upload: %v", err)
	}
	if _, err := core.PutObjectPart(ctx, testBucket, key, uploadID, 1, strings.NewReader("part"), 4, minio.PutObjectPartOptions{}); err != nil {
		t.Fatalf("upload part: %v", err)
	}

	// Sanity: the upload is visible before the delete.
	if n := countIncompleteUploads(t, st, "prod/vps-01/"); n != 1 {
		t.Fatalf("%d incomplete uploads before Delete, want 1", n)
	}

	if err := st.Delete(ctx, "vps-01", snapshot); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if n := countIncompleteUploads(t, st, "prod/vps-01/"); n != 0 {
		t.Fatalf("%d incomplete upload(s) left after Delete, want 0", n)
	}
}

func countIncompleteUploads(t *testing.T, st *backup.S3Store, prefix string) int {
	t.Helper()
	res, err := st.CoreForTest().ListMultipartUploads(context.Background(), testBucket, prefix, "", "", "", 1000)
	if err != nil {
		if isNoSuchUploadErr(err) {
			return 0
		}
		t.Fatalf("list multipart uploads: %v", err)
	}
	return len(res.Uploads)
}

// In S3-only mode the artifacts stream straight into the bucket. A cancelled
// run must still leave neither objects nor a stalled multipart upload.
func TestCancelledS3OnlyRunLeavesNothing(t *testing.T) {
	f := startFakeS3(t)
	g := startGatedServer(t, true)
	cfg := raceConfig(t, g, "", f)
	ctx, cancel := context.WithCancel(context.Background())

	r := &backup.Runner{Cfg: cfg, Stores: f.stores(t, cfg)}
	ch := runOne(r, ctx)
	g.waitStarted(t)
	inFlight, _ := backup.BusySnapshot(f.stores(t, cfg), "web")
	cancel()
	g.unblock()

	got := <-ch
	if got.err == nil {
		t.Fatal("cancelled S3-only run returned a nil error")
	}
	st := f.store(t, cfg)
	if snaps, err := st.List(context.Background(), "web"); err != nil || len(snaps) != 0 {
		t.Fatalf("cancelled S3-only run left snapshots: %+v, %v", snaps, err)
	}
	if n := countIncompleteUploads(t, st, "prod/web/"); n != 0 {
		t.Fatalf("%d incomplete multipart upload(s) left behind", n)
	}
	if inFlight != "" {
		if _, err := f.verifier(t, cfg).Verify(context.Background(), "web", inFlight); err == nil {
			t.Fatalf("verify found cancelled snapshot %s", inFlight)
		}
	}
}

// A run started by another process has no lease in this process; its writing
// marker must still make the server busy here.
func TestRunFailsWhenAnotherProcessIsWriting(t *testing.T) {
	g := startGatedServer(t, false)
	dir := filepath.Join(t.TempDir(), "backups")
	cfg := raceConfig(t, g, dir, nil)

	// Pretend another process claimed the next snapshot moments ago.
	id := backup.NewSnapshotID(time.Now().UTC())
	full := backup.SnapshotDir(dir, "web", id)
	if err := os.MkdirAll(full, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(full, backup.WritingMarker), []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := (&backup.Runner{Cfg: cfg}).Run(context.Background(), "web")
	if err == nil {
		t.Fatal("run succeeded while another process's marker was present")
	}
	if !backup.IsServerBusy(err) {
		t.Fatalf("err = %v, want a BusyError", err)
	}

	// A marker older than busyWindow no longer blocks new runs (it can only
	// be a crashed run by then).
	stale := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
	if err := os.WriteFile(filepath.Join(full, backup.WritingMarker), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (&backup.Runner{Cfg: cfg}).Run(context.Background(), "web"); err != nil {
		t.Fatalf("run after a stale marker: %v", err)
	}
}

// A finished run must clear its writing marker, so retention in another
// process does not keep skipping the snapshot forever.
func TestSuccessfulRunClearsWritingMarker(t *testing.T) {
	f := startFakeS3(t)
	g := startGatedServer(t, false)
	dir := filepath.Join(t.TempDir(), "backups")
	cfg := raceConfig(t, g, dir, f)

	res, err := (&backup.Runner{Cfg: cfg, Stores: f.stores(t, cfg)}).Run(context.Background(), "web")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(backup.SnapshotDir(dir, "web", res.Snapshot), backup.WritingMarker)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("local writing marker still present: %v", err)
	}
	st := f.store(t, cfg)
	if _, err := st.Open(context.Background(), "web", res.Snapshot, backup.WritingMarker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("S3 writing marker still present: %v", err)
	}
	if backup.SnapshotInFlight(context.Background(), f.stores(t, cfg), "web", res.Snapshot) {
		t.Fatal("SnapshotInFlight = true after a successful run")
	}
}

// The marker must not make a stored snapshot look incomplete to list or
// verify.
func TestWritingMarkerDoesNotAffectListOrVerify(t *testing.T) {
	f := startFakeS3(t)
	g := startGatedServer(t, false)
	dir := filepath.Join(t.TempDir(), "backups")
	cfg := raceConfig(t, g, dir, f)
	runner := &backup.Runner{Cfg: cfg, Stores: f.stores(t, cfg)}
	res, err := runner.Run(context.Background(), "web")
	if err != nil {
		t.Fatal(err)
	}
	// Put the marker back, as if the snapshot were still being uploaded.
	if err := os.WriteFile(filepath.Join(backup.SnapshotDir(dir, "web", res.Snapshot), backup.WritingMarker), []byte("now"), 0o600); err != nil {
		t.Fatal(err)
	}
	snaps, err := backup.ListSnapshots(dir, "web")
	if err != nil || len(snaps) != 1 || snaps[0].Status != backup.Complete {
		t.Fatalf("ListSnapshots with marker = %+v, %v", snaps, err)
	}
	vr, err := (&backup.Verifier{Cfg: cfg, Store: &backup.LocalStore{Dir: dir}}).Verify(context.Background(), "web", res.Snapshot)
	if err != nil || !vr.OK() {
		t.Fatalf("Verify with marker: err=%v ok=%v", err, vr != nil && vr.OK())
	}
}
