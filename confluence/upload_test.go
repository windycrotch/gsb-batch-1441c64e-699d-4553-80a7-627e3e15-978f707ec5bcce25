package confluence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/log"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/sync/errgroup"
)

// uploadTestEnv bundles everything a single upload test needs: a Handler backed by real
// file-based piece storage and an on-disk metainfo cache, all inside the test's temp directory so
// residual partial data can be detected by walking the directory.
type uploadTestEnv struct {
	t        *testing.T
	h        *Handler
	cl       *torrent.Client
	store    storage.ClientImplCloser
	dataDir  string
	cacheDir string
}

func newUploadTestEnv(t *testing.T) *uploadTestEnv {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	cacheDir := filepath.Join(base, "metainfo")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		t.Fatal(err)
	}

	// Use the classic (non-memory-mapped) file IO. The default mmap backend keeps a long-lived
	// mapped handle per OpenTorrent that blocks part-file rename on Windows when two uploads of the
	// same info hash run back to back; classic IO closes its write handles via CloseWriters. This
	// is the supported configuration for a storage path written to by multiple opens.
	t.Setenv("TORRENT_STORAGE_DEFAULT_FILE_IO", "classic")
	storeImpl := storage.NewFileByInfoHash(dataDir)
	t.Cleanup(func() { storeImpl.Close() })

	cfg := torrent.TestingConfig(t)
	cfg.DefaultStorage = storeImpl
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatalf("creating torrent client: %v", err)
	}
	t.Cleanup(func() { cl.Close() })

	quietLogger := log.Default.FilterLevel(log.Critical)
	h := &Handler{
		TC:           cl,
		Storage:      storage.NewClient(storeImpl),
		Logger:       &quietLogger,
		TorrentGrace: time.Second,
	}
	h.MetainfoCacheDir = &cacheDir
	h.DeleteTorrentData = func(ih metainfo.Hash) error {
		return os.RemoveAll(filepath.Join(dataDir, ih.HexString()))
	}
	h.init()
	return &uploadTestEnv{
		t: t, h: h, cl: cl, store: storeImpl, dataDir: dataDir, cacheDir: cacheDir,
	}
}

// uploadFile describes one file inside an upload request.
type uploadFile struct {
	name string
	data []byte
}

// newUploadRequest builds a multipart/form-data POST /upload request carrying the given files.
func newUploadRequest(t *testing.T, torrentName string, files ...uploadFile) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if torrentName != "" {
		if err := mw.WriteField("name", torrentName); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range files {
		// Build the disposition manually so directory components in the filename survive, matching
		// what a browser directory upload sends.
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition",
			fmt.Sprintf(`form-data; name="files"; filename=%q`, f.name))
		header.Set("Content-Type", "application/octet-stream")
		part, err := mw.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// doUpload runs one upload against the handler and returns the recorded response.
func (e *uploadTestEnv) doUpload(req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	return rr
}

// uploadSuccess performs an upload that must succeed, decodes the returned .torrent, and returns
// the metainfo and the info hash.
func (e *uploadTestEnv) uploadSuccess(t *testing.T, name string, files ...uploadFile) (*metainfo.MetaInfo, metainfo.Hash) {
	t.Helper()
	rr := e.doUpload(newUploadRequest(t, name, files...))
	if rr.Code != http.StatusOK {
		t.Fatalf("upload failed with status %d: %s", rr.Code, rr.Body.String())
	}
	mi, err := metainfo.Load(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatalf("response is not a valid .torrent: %v", err)
	}
	return mi, mi.HashInfoBytes()
}

// readAllViaData fetches the whole torrent through the ordinary /data read path, exactly as an
// external caller would, and returns the bytes. It blocks until data is available like production.
func (e *uploadTestEnv) readAllViaData(t *testing.T, ih metainfo.Hash) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/data?ih="+ih.HexString(), nil)
	rr := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		e.h.ServeHTTP(rr, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("/data for %s did not return", ih.HexString())
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("/data returned status %d: %s", rr.Code, rr.Body.String())
	}
	return rr.Body.Bytes()
}

func (e *uploadTestEnv) metainfoCachePath(ih metainfo.Hash) string {
	return filepath.Join(e.cacheDir, ih.HexString()+".torrent")
}

func (e *uploadTestEnv) torrentDataPath(ih metainfo.Hash) string {
	return filepath.Join(e.dataDir, ih.HexString())
}

func (e *uploadTestEnv) assertNoMetainfo(t *testing.T, ih metainfo.Hash) {
	t.Helper()
	if _, err := os.Stat(e.metainfoCachePath(ih)); !os.IsNotExist(err) {
		t.Fatalf("metainfo for %s should not have been published, stat err=%v", ih.HexString(), err)
	}
}

// assertNoTorrentData passes when the torrent's data directory is either absent or empty.
func (e *uploadTestEnv) assertNoTorrentData(t *testing.T, ih metainfo.Hash) {
	t.Helper()
	entries, err := os.ReadDir(e.torrentDataPath(ih))
	if err == nil && len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, en := range entries {
			names = append(names, en.Name())
		}
		t.Fatalf("residual data for %s should have been rolled back, found %v", ih.HexString(), names)
	}
}

// sampleFiles returns deterministic small files spanning several pieces. For a few tens of KiB,
// ChoosePieceLength typically picks 16 KiB, giving multiple pieces to exercise partial failure.
func sampleFiles() []uploadFile {
	a := bytes.Repeat([]byte("alpha-"), 4000) // 24 KiB
	b := bytes.Repeat([]byte("bravo-"), 3000) // 18 KiB
	return []uploadFile{
		{name: "a.txt", data: a},
		{name: "sub/b.txt", data: b},
	}
}

func concatUploadData(files []uploadFile) []byte {
	var out []byte
	for _, f := range files {
		out = append(out, f.data...)
	}
	return out
}

// expectedMetainfo builds the metainfo the upload handler derives for the same inputs, so tests can
// know the info hash without a successful upload.
func expectedMetainfo(t *testing.T, name string, files []uploadFile) (*metainfo.MetaInfo, metainfo.Hash) {
	t.Helper()
	info := metainfo.Info{Name: name}
	var total int64
	for _, f := range files {
		p := strings.Split(f.name, "/")
		info.Files = append(info.Files, metainfo.FileInfo{
			Length:   int64(len(f.data)),
			Path:     p,
			PathUtf8: p,
		})
		total += int64(len(f.data))
	}
	info.PieceLength = metainfo.ChoosePieceLength(total)
	pr, pw := io.Pipe()
	go func() {
		for _, f := range files {
			_, _ = pw.Write(f.data)
		}
		_ = pw.Close()
	}()
	pieces, err := metainfo.GeneratePieces(pr, info.PieceLength, nil)
	if err != nil {
		t.Fatal(err)
	}
	info.Pieces = pieces
	mi := &metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info)}
	return mi, mi.HashInfoBytes()
}

// failingStorage wraps a real storage and forces piece WriteAt calls at or after failFromPiece to
// return an error: a repeatable storage-write failure injection point.
type failingStorage struct {
	inner         storage.ClientImpl
	failFromPiece int
}

func (f *failingStorage) OpenTorrent(
	ctx context.Context, info *metainfo.Info, ih metainfo.Hash,
) (storage.TorrentImpl, error) {
	tImpl, err := f.inner.OpenTorrent(ctx, info, ih)
	if err != nil {
		return tImpl, err
	}
	// Backends populate either PieceWithHash or Piece. Wrap whichever is set while preserving the
	// other, since storage.Torrent.PieceWithHash falls back to Piece itself.
	if tImpl.PieceWithHash != nil {
		orig := tImpl.PieceWithHash
		tImpl.PieceWithHash = func(p metainfo.Piece, h g.Option[[]byte]) storage.PieceImpl {
			return &failingPiece{PieceImpl: orig(p, h), index: p.Index(), fs: f}
		}
	}
	if tImpl.Piece != nil {
		orig := tImpl.Piece
		tImpl.Piece = func(p metainfo.Piece) storage.PieceImpl {
			return &failingPiece{PieceImpl: orig(p), index: p.Index(), fs: f}
		}
	}
	return tImpl, nil
}

func (f *failingStorage) Close() error {
	if c, ok := f.inner.(storage.ClientImplCloser); ok {
		return c.Close()
	}
	return nil
}

type failingPiece struct {
	storage.PieceImpl
	index int
	fs    *failingStorage
}

func (p *failingPiece) WriteAt(b []byte, off int64) (int, error) {
	if p.index >= p.fs.failFromPiece {
		return 0, fmt.Errorf("injected storage write failure at piece %d", p.index)
	}
	return p.PieceImpl.WriteAt(b, off)
}

// TestUploadSuccessServesConsistentData covers the happy path: an uploaded torrent is immediately
// and consistently readable through /data, /info and /metainfo, and the returned .torrent matches
// what those read paths serve.
func TestUploadSuccessServesConsistentData(t *testing.T) {
	env := newUploadTestEnv(t)
	files := sampleFiles()
	mi, ih := env.uploadSuccess(t, "sample", files...)

	if len(mi.InfoBytes) == 0 {
		t.Fatal("returned metainfo has no info bytes")
	}
	if _, err := os.Stat(env.metainfoCachePath(ih)); err != nil {
		t.Fatalf("metainfo not cached after successful upload: %v", err)
	}

	want := concatUploadData(files)
	if got := env.readAllViaData(t, ih); !bytes.Equal(got, want) {
		t.Fatalf("/data returned %d bytes, expected %d", len(got), len(want))
	}

	// /info must serve the same info dictionary that was uploaded.
	infoReq := httptest.NewRequest(http.MethodGet, "/info?ih="+ih.HexString(), nil)
	infoRR := httptest.NewRecorder()
	env.h.ServeHTTP(infoRR, infoReq)
	if infoRR.Code != http.StatusOK {
		t.Fatalf("/info status %d: %s", infoRR.Code, infoRR.Body.String())
	}
	if !bytes.Equal(infoRR.Body.Bytes(), mi.InfoBytes) {
		t.Fatal("/info bytes do not match the uploaded info dictionary")
	}

	// GET /metainfo must serve a .torrent whose hash equals the upload's info hash.
	metaReq := httptest.NewRequest(http.MethodGet, "/metainfo?ih="+ih.HexString(), nil)
	metaRR := httptest.NewRecorder()
	env.h.ServeHTTP(metaRR, metaReq)
	if metaRR.Code != http.StatusOK {
		t.Fatalf("/metainfo status %d: %s", metaRR.Code, metaRR.Body.String())
	}
	served, err := metainfo.Load(bytes.NewReader(metaRR.Body.Bytes()))
	if err != nil {
		t.Fatalf("served metainfo invalid: %v", err)
	}
	if served.HashInfoBytes() != ih {
		t.Fatal("served metainfo info hash mismatch")
	}
}

// TestUploadStorageFailureRollsBack injects a write failure mid-upload and asserts the handler
// returns an error, publishes no metainfo, and leaves no piece data behind. A retry of the same
// content then succeeds end to end, proving the next request starts from a clean state.
func TestUploadStorageFailureRollsBack(t *testing.T) {
	env := newUploadTestEnv(t)
	files := sampleFiles()
	_, expectedIH := expectedMetainfo(t, "sample", files)

	env.h.Storage = storage.NewClient(&failingStorage{inner: env.store, failFromPiece: 1})
	rr := env.doUpload(newUploadRequest(t, "sample", files...))
	if rr.Code == http.StatusOK {
		t.Fatal("upload should have failed after the injected storage error")
	}
	if !strings.Contains(rr.Body.String(), "injected storage write failure") {
		t.Fatalf("unexpected error body: %q", rr.Body.String())
	}
	env.assertNoMetainfo(t, expectedIH)
	env.assertNoTorrentData(t, expectedIH)
	assertNoStagingLeftovers(t)

	// Retry the identical upload against healthy storage: it must fully succeed and be readable.
	env.h.Storage = storage.NewClient(env.store)
	_, ih := env.uploadSuccess(t, "sample", files...)
	if ih != expectedIH {
		t.Fatalf("retry info hash %s != expected %s", ih.HexString(), expectedIH.HexString())
	}
	if got := env.readAllViaData(t, ih); !bytes.Equal(got, concatUploadData(files)) {
		t.Fatal("retry did not produce readable, consistent data")
	}
}

// blockOnFirstPieceStorage stalls the first write for a target info hash until the test releases
// it after cancelling the request.
type blockOnFirstPieceStorage struct {
	inner   storage.ClientImpl
	target  metainfo.Hash
	entered chan struct{}
	proceed chan struct{}
	once    sync.Once
}

func (b *blockOnFirstPieceStorage) OpenTorrent(
	ctx context.Context, info *metainfo.Info, ih metainfo.Hash,
) (storage.TorrentImpl, error) {
	tImpl, err := b.inner.OpenTorrent(ctx, info, ih)
	if err != nil || ih != b.target {
		return tImpl, err
	}
	if tImpl.PieceWithHash != nil {
		orig := tImpl.PieceWithHash
		tImpl.PieceWithHash = func(p metainfo.Piece, h g.Option[[]byte]) storage.PieceImpl {
			return &blockingPiece{PieceImpl: orig(p, h), b: b, index: p.Index()}
		}
	}
	if tImpl.Piece != nil {
		orig := tImpl.Piece
		tImpl.Piece = func(p metainfo.Piece) storage.PieceImpl {
			return &blockingPiece{PieceImpl: orig(p), b: b, index: p.Index()}
		}
	}
	return tImpl, nil
}

type blockingPiece struct {
	storage.PieceImpl
	b     *blockOnFirstPieceStorage
	index int
}

func (p *blockingPiece) WriteAt(data []byte, off int64) (int, error) {
	if p.index == 0 {
		p.b.once.Do(func() { close(p.b.entered) })
		select {
		case <-p.b.proceed:
		case <-time.After(15 * time.Second):
		}
	}
	return p.PieceImpl.WriteAt(data, off)
}

// TestUploadClientCancellationRollsBack cancels the request while a piece write is in flight and
// asserts that staged pieces, partially committed pieces, and the metainfo are all absent after
// the handler returns.
func TestUploadClientCancellationRollsBack(t *testing.T) {
	env := newUploadTestEnv(t)
	files := sampleFiles()
	_, ih := expectedMetainfo(t, "sample", files)

	block := &blockOnFirstPieceStorage{
		inner:   env.store,
		target:  ih,
		entered: make(chan struct{}),
		proceed: make(chan struct{}),
	}
	env.h.Storage = storage.NewClient(block)

	ctx, cancel := context.WithCancel(context.Background())
	req := newUploadRequest(t, "sample", files...).WithContext(ctx)
	rr := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		env.h.ServeHTTP(rr, req)
		close(served)
	}()

	select {
	case <-block.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("upload never reached the blocking piece write")
	}
	cancel()
	close(block.proceed)

	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled upload did not finish")
	}
	if rr.Code == http.StatusOK {
		t.Fatal("cancelled upload must not report success")
	}
	env.assertNoMetainfo(t, ih)
	env.assertNoTorrentData(t, ih)
	assertNoStagingLeftovers(t)
}

// TestConcurrentUploadsSameInfoHash fires many identical uploads concurrently. Per-info-hash
// serialization must make them run one after another, each publishing the same consistent view,
// and the settled read paths must return exactly the uploaded bytes.
func TestConcurrentUploadsSameInfoHash(t *testing.T) {
	env := newUploadTestEnv(t)
	files := sampleFiles()
	_, ih := expectedMetainfo(t, "sample", files)

	const n = 8
	var g errgroup.Group
	for i := 0; i < n; i++ {
		g.Go(func() error {
			rr := env.doUpload(newUploadRequest(t, "sample", files...))
			if rr.Code != http.StatusOK {
				return fmt.Errorf("upload failed with status %d: %s", rr.Code, rr.Body.String())
			}
			mi, err := metainfo.Load(bytes.NewReader(rr.Body.Bytes()))
			if err != nil {
				return fmt.Errorf("invalid metainfo returned: %w", err)
			}
			if mi.HashInfoBytes() != ih {
				return errors.New("upload published wrong info hash")
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}

	if got := env.readAllViaData(t, ih); !bytes.Equal(got, concatUploadData(files)) {
		t.Fatal("concurrent uploads left inconsistent piece data")
	}
	if _, err := os.Stat(env.metainfoCachePath(ih)); err != nil {
		t.Fatalf("metainfo missing after concurrent uploads: %v", err)
	}
}

// TestFailedUploadDoesNotPoisonMetainfoCache verifies that after a failure the metainfo cache is
// absent, so the read paths are never told a torrent is complete while its pieces are missing. A
// clean retry afterwards works immediately.
func TestFailedUploadDoesNotPoisonMetainfoCache(t *testing.T) {
	env := newUploadTestEnv(t)
	files := sampleFiles()
	_, ih := expectedMetainfo(t, "sample", files)

	env.h.Storage = storage.NewClient(&failingStorage{inner: env.store, failFromPiece: 0})
	rr := env.doUpload(newUploadRequest(t, "sample", files...))
	if rr.Code == http.StatusOK {
		t.Fatal("expected failing upload")
	}
	env.assertNoMetainfo(t, ih)
	env.assertNoTorrentData(t, ih)

	env.h.Storage = storage.NewClient(env.store)
	env.uploadSuccess(t, "sample", files...)
	if got := env.readAllViaData(t, ih); !bytes.Equal(got, concatUploadData(files)) {
		t.Fatal("data not readable after clean retry")
	}
}

// TestUploadMissingFieldsAreRejected checks malformed requests fail before touching storage and
// leave no state behind.
func TestUploadMissingFieldsAreRejected(t *testing.T) {
	env := newUploadTestEnv(t)

	// Missing name field.
	rr := env.doUpload(newUploadRequest(t, "", sampleFiles()...))
	if rr.Code == http.StatusOK {
		t.Fatal("upload without a name must be rejected")
	}
	// Only the storage backend's own bookkeeping database (.torrent.db*) may exist; no per-torrent
	// data directory and no metainfo may have been created.
	for _, dir := range []string{env.dataDir, env.cacheDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, en := range entries {
			if strings.HasPrefix(en.Name(), ".torrent.db") {
				continue
			}
			t.Fatalf("rejected upload left state in %s: %s", dir, en.Name())
		}
	}
}

// TestUploadDifferentInfoHashesAreIndependent confirms two concurrent uploads of different content
// use isolated staging areas and both commit intact (no cross-contamination between attempts).
func TestUploadDifferentInfoHashesAreIndependent(t *testing.T) {
	env := newUploadTestEnv(t)
	filesA := []uploadFile{{name: "a", data: bytes.Repeat([]byte("A"), 20000)}}
	filesB := []uploadFile{{name: "b", data: bytes.Repeat([]byte("B"), 20000)}}
	var g errgroup.Group
	g.Go(func() error {
		rr := env.doUpload(newUploadRequest(t, "torrent-a", filesA...))
		if rr.Code != http.StatusOK {
			return fmt.Errorf("A failed: %s", rr.Body.String())
		}
		return nil
	})
	g.Go(func() error {
		rr := env.doUpload(newUploadRequest(t, "torrent-b", filesB...))
		if rr.Code != http.StatusOK {
			return fmt.Errorf("B failed: %s", rr.Body.String())
		}
		return nil
	})
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}
	_, ihA := expectedMetainfo(t, "torrent-a", filesA)
	_, ihB := expectedMetainfo(t, "torrent-b", filesB)
	if !bytes.Equal(env.readAllViaData(t, ihA), concatUploadData(filesA)) {
		t.Fatal("torrent A data corrupted by concurrent upload")
	}
	if !bytes.Equal(env.readAllViaData(t, ihB), concatUploadData(filesB)) {
		t.Fatal("torrent B data corrupted by concurrent upload")
	}
	assertNoStagingLeftovers(t)
}

// assertNoStagingLeftovers checks the OS temp directory contains no confluence upload staging
// directories, proving failed/interrupted attempts removed their private staging area.
func assertNoStagingLeftovers(t *testing.T) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "confluence-upload-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("staging directories leaked: %v", matches)
	}
}
