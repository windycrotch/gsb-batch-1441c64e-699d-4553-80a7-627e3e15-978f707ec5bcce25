// Copyright (c) 2025 Arnaud Rebillout
// Licensed under the MIT license

package http

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/etix/mirrorbits/filesystem"
	"github.com/etix/mirrorbits/mirrors"
	"github.com/gomodule/redigo/redis"
)

// ---------------------------------------------------------------------------
// In-memory implementation of downloadStore used by the tests.

// fakeDownloadStore implements downloadStore in memory. It mimics the
// semantics of the Lua scripts: a download is counted only when its
// deduplication key is not present (or expired), and its presence is
// refreshed on subsequent requests when a deduplication window is set. It
// can be switched to a failure state to exercise the outage and recovery
// logic.
type fakeDownloadStore struct {
	mu      sync.Mutex
	keys    map[string]time.Time // dedupe key -> expiry
	now     func() time.Time
	failing bool
	// failErr is the error returned while failing. When nil, a generic
	// connection error is returned.
	failErr error

	counted    int64
	countedByM map[int]int64
	bytesByM   map[int]int64
	countedByF map[string]int64
	attempts   int64
}

func newFakeDownloadStore(now func() time.Time) *fakeDownloadStore {
	return &fakeDownloadStore{
		keys:       make(map[string]time.Time),
		now:        now,
		countedByM: make(map[int]int64),
		bytesByM:   make(map[int]int64),
		countedByF: make(map[string]int64),
	}
}

func (s *fakeDownloadStore) setFailing(failing bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = failing
	s.failErr = err
}

func (s *fakeDownloadStore) Count(event downloadEvent) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	atomic.AddInt64(&s.attempts, 1)

	if s.failing {
		err := s.failErr
		if err == nil {
			err = errStoreUnavailable
		}
		return false, err
	}

	now := s.now()

	// Expire the deduplication keys whose window is over. This mirrors the
	// automatic expiration done by Redis.
	for k, expires := range s.keys {
		if !expires.After(now) {
			delete(s.keys, k)
		}
	}

	if event.replayKey != "" {
		// Replay of a download that happened during an outage. The per-event
		// key makes the replay idempotent.
		if _, ok := s.keys[event.replayKey]; ok {
			return false, nil
		}
		s.keys[event.replayKey] = now.Add(downloadReplayTTL)

		if event.ttl > 0 {
			if _, ok := s.keys[event.key]; ok {
				// A live request already accounted for this download.
				s.keys[event.key] = now.Add(event.ttl)
				return false, nil
			}
			s.keys[event.key] = now.Add(event.ttl)
		}
	} else if event.ttl > 0 {
		if _, ok := s.keys[event.key]; ok {
			// Chunk of an ongoing download: only refresh the window.
			s.keys[event.key] = now.Add(event.ttl)
			return false, nil
		}
		s.keys[event.key] = now.Add(event.ttl)
	}

	s.counted++
	s.countedByM[event.mirror.ID]++
	s.bytesByM[event.mirror.ID] += event.file.Size
	s.countedByF[event.file.Path]++
	return true, nil
}

func (s *fakeDownloadStore) Counted() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counted
}

func (s *fakeDownloadStore) CountedForMirror(id int) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.countedByM[id]
}

func (s *fakeDownloadStore) CountedForFile(path string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.countedByF[path]
}

func (s *fakeDownloadStore) Attempts() int64 {
	return atomic.LoadInt64(&s.attempts)
}

// ---------------------------------------------------------------------------
// Helpers

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func makeTestMirror(id int) mirrors.Mirror {
	return mirrors.Mirror{
		ID:      id,
		Name:    fmt.Sprintf("mirror%d", id),
		HttpURL: fmt.Sprintf("http://mirror%d.example.com/", id),
	}
}

func makeTestFile(path string) filesystem.FileInfo {
	return filesystem.FileInfo{
		Path:    path,
		Size:    1024,
		ModTime: time.Date(2025, 6, 1, 6, 0, 0, 0, time.UTC),
		Sha256:  "deadbeef",
	}
}

// newTestCounter creates a DownloadCounter with a fake clock and a fast
// flush interval so tests do not depend on wall-clock time.
func newTestCounter(t *testing.T, store *fakeDownloadStore, clock *fakeClock) *DownloadCounter {
	t.Helper()
	c := newDownloadCounter(store, clock.Now, time.Hour, 128, 128)
	t.Cleanup(c.Terminate)
	return c
}

// ---------------------------------------------------------------------------
// Tests

// Concurrent sharded requests from the same client for the same file content
// and the same mirror must be counted exactly once.
func TestDownloadCounterConcurrentChunksCountOnce(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	const chunks = 64
	var wg sync.WaitGroup
	var accepted int64

	wg.Add(chunks)
	for i := 0; i < chunks; i++ {
		go func() {
			defer wg.Done()
			if c.CountDownload(m, f, "1.2.3.4/torrent/1.0", 10*time.Minute) {
				atomic.AddInt64(&accepted, 1)
			}
		}()
	}
	wg.Wait()

	if got := store.Counted(); got != 1 {
		t.Fatalf("expected the concurrent chunks to be counted once, got %d", got)
	}
	if accepted != 1 {
		t.Fatalf("expected exactly one chunk to be accepted, got %d", accepted)
	}
}

// Distinct clients, and the same client for distinct files, must each be
// counted. This guards against a deduplication key that would be too coarse.
func TestDownloadCounterDistinctClientsAndFiles(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)

	m := makeTestMirror(42)
	f1 := makeTestFile("/one.tgz")
	f2 := makeTestFile("/two.tgz")

	if !c.CountDownload(m, f1, "client-a", time.Minute) {
		t.Fatal("first download of client-a should be counted")
	}
	if c.CountDownload(m, f1, "client-a", time.Minute) {
		t.Fatal("chunk of the same download should be deduplicated")
	}
	if !c.CountDownload(m, f1, "client-b", time.Minute) {
		t.Fatal("another client downloading the same file should be counted")
	}
	if !c.CountDownload(m, f2, "client-a", time.Minute) {
		t.Fatal("the same client downloading another file should be counted")
	}

	if got := store.Counted(); got != 3 {
		t.Fatalf("expected 3 counted downloads, got %d", got)
	}
}

// Once the deduplication window expires, a new ranged request is a new
// download and must be counted again.
func TestDownloadCounterWindowExpiry(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	if !c.CountDownload(m, f, "client", time.Minute) {
		t.Fatal("first download should be counted")
	}
	clock.Advance(30 * time.Second)
	if c.CountDownload(m, f, "client", time.Minute) {
		t.Fatal("chunk within the window should be deduplicated")
	}
	// The window slides: another 30s after the last chunk is still within
	// the window.
	clock.Advance(30 * time.Second)
	if c.CountDownload(m, f, "client", time.Minute) {
		t.Fatal("chunk within the sliding window should be deduplicated")
	}
	clock.Advance(61 * time.Second)
	if !c.CountDownload(m, f, "client", time.Minute) {
		t.Fatal("a download after the window expired should be counted")
	}

	if got := store.Counted(); got != 2 {
		t.Fatalf("expected 2 counted downloads, got %d", got)
	}
}

// A new version of the file (different size/modtime/hashes) invalidates the
// deduplication state: the first chunk of the new download is counted again.
func TestDownloadCounterFileContentChangeInvalidates(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	if !c.CountDownload(m, f, "client", time.Hour) {
		t.Fatal("first download should be counted")
	}
	// A new chunk of the same download, same content.
	if c.CountDownload(m, f, "client", time.Hour) {
		t.Fatal("chunk of the unchanged file should be deduplicated")
	}

	// The file is replaced by a new version.
	newVersion := makeTestFile("/testy.tgz")
	newVersion.Size = 2048
	newVersion.ModTime = f.ModTime.Add(24 * time.Hour)
	newVersion.Sha256 = "cafebabe"

	if !c.CountDownload(m, newVersion, "client", time.Hour) {
		t.Fatal("the first download of the new file version should be counted")
	}

	if got := store.Counted(); got != 2 {
		t.Fatalf("expected 2 counted downloads (old and new version), got %d", got)
	}
}

// Changing the selected mirror invalidates the deduplication state.
func TestDownloadCounterMirrorChangeInvalidates(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)

	f := makeTestFile("/testy.tgz")
	m1 := makeTestMirror(1)
	m2 := makeTestMirror(2)

	if !c.CountDownload(m1, f, "client", time.Hour) {
		t.Fatal("first download from mirror 1 should be counted")
	}
	if c.CountDownload(m1, f, "client", time.Hour) {
		t.Fatal("chunk from the same mirror should be deduplicated")
	}

	// The selection now redirects to another mirror.
	if !c.CountDownload(m2, f, "client", time.Hour) {
		t.Fatal("a download redirected to another mirror should be counted")
	}

	if got := store.CountedForMirror(1); got != 1 {
		t.Fatalf("mirror 1 should have 1 download, got %d", got)
	}
	if got := store.CountedForMirror(2); got != 1 {
		t.Fatalf("mirror 2 should have 1 download, got %d", got)
	}
}

// Downloads are counted even when deduplication is disabled (non ranged
// requests), independently of the client identity.
func TestDownloadCounterWithoutDeduplication(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	for i := 0; i < 3; i++ {
		if !c.CountDownload(m, f, "client", 0) {
			t.Fatalf("download #%d should be counted", i)
		}
	}
	if got := store.Counted(); got != 3 {
		t.Fatalf("expected 3 counted downloads, got %d", got)
	}
}

// During an outage, downloads are deduplicated in memory (a burst of chunks
// is counted once) and queued. Once the store is back, the queue is replayed
// and the download is counted, exactly once.
func TestDownloadCounterOutageBackfill(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)
	// The test drives the flushes manually.
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	store.setFailing(true, nil)

	const chunks = 32
	var wg sync.WaitGroup
	var accepted int64
	wg.Add(chunks)
	for i := 0; i < chunks; i++ {
		go func() {
			defer wg.Done()
			if c.CountDownload(m, f, "client", 10*time.Minute) {
				atomic.AddInt64(&accepted, 1)
			}
		}()
	}
	wg.Wait()

	if accepted != 1 {
		t.Fatalf("expected exactly one chunk to be accepted during the outage, got %d", accepted)
	}
	if got := c.Pending(); got != 1 {
		t.Fatalf("expected 1 pending download, got %d", got)
	}
	if got := store.Counted(); got != 0 {
		t.Fatalf("nothing should have been counted while the store is down, got %d", got)
	}

	// Redis comes back.
	store.setFailing(false, nil)
	c.FlushPending()

	if got := c.Pending(); got != 0 {
		t.Fatalf("the backlog should be empty after recovery, got %d", got)
	}
	if got := store.Counted(); got != 1 {
		t.Fatalf("the backfilled download should be counted exactly once, got %d", got)
	}

	// Flushing again must not count it a second time: the replay is
	// idempotent.
	c.FlushPending()
	if got := store.Counted(); got != 1 {
		t.Fatalf("a second flush must not recount the download, got %d", got)
	}
}

// Several downloads of different files during an outage are all backfilled
// after recovery.
func TestDownloadCounterOutageBackfillMultiple(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	store.setFailing(true, nil)

	files := []string{"/a.tgz", "/b.tgz", "/c.tgz"}
	for _, path := range files {
		c.CountDownload(m, makeTestFile(path), "client", 10*time.Minute)
	}
	// A sharded burst for the first file.
	for i := 0; i < 10; i++ {
		c.CountDownload(m, makeTestFile("/a.tgz"), "client", 10*time.Minute)
	}

	if got := c.Pending(); got != len(files) {
		t.Fatalf("expected %d pending downloads, got %d", len(files), got)
	}

	store.setFailing(false, nil)
	c.FlushPending()

	for _, path := range files {
		if got := store.CountedForFile(path); got != 1 {
			t.Fatalf("file %s should be counted once, got %d", path, got)
		}
	}
	if got := store.Counted(); got != int64(len(files)) {
		t.Fatalf("expected %d counted downloads, got %d", len(files), got)
	}
}

// Downloads that happen more than one deduplication window apart during the
// same outage are distinct downloads and must all be backfilled.
func TestDownloadCounterOutageBackfillSeparateWindows(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	store.setFailing(true, nil)
	if !c.CountDownload(m, f, "client", time.Minute) {
		t.Fatal("first download should be accepted")
	}
	// Same client, same file, but after the deduplication window: this is a
	// new download.
	clock.Advance(2 * time.Minute)
	if !c.CountDownload(m, f, "client", time.Minute) {
		t.Fatal("a download after the window expired should be accepted")
	}

	if got := c.Pending(); got != 2 {
		t.Fatalf("expected 2 pending downloads, got %d", got)
	}

	store.setFailing(false, nil)
	c.FlushPending()

	if got := store.Counted(); got != 2 {
		t.Fatalf("expected 2 distinct downloads to be backfilled, got %d", got)
	}
}

// The backlog is bounded: beyond the limit downloads are dropped (and
// reported) instead of growing the memory indefinitely.
func TestDownloadCounterBacklogBounded(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newDownloadCounter(store, clock.Now, time.Hour, 8, 8)
	t.Cleanup(c.Terminate)
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	store.setFailing(true, nil)

	for i := 0; i < 20; i++ {
		c.CountDownload(m, makeTestFile(fmt.Sprintf("/file-%d.tgz", i)), "client", time.Minute)
	}

	if got := c.Pending(); got != 8 {
		t.Fatalf("the backlog must be capped at 8, got %d", got)
	}
	if got := c.Dropped(); got != 12 {
		t.Fatalf("expected 12 dropped downloads, got %d", got)
	}

	store.setFailing(false, nil)
	c.FlushPending()
	if got := store.Counted(); got != 8 {
		t.Fatalf("expected the 8 queued downloads to be backfilled, got %d", got)
	}
}

// A permanent error (as opposed to a transient outage) must not block the
// backlog: the offending event is dropped and the remaining ones are
// replayed.
func TestDownloadCounterPermanentErrorDoesNotBlockBacklog(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	store.setFailing(true, nil)
	c.CountDownload(m, makeTestFile("/a.tgz"), "client", time.Minute)
	c.CountDownload(m, makeTestFile("/b.tgz"), "client", time.Minute)

	// Recovery, but the store now rejects the commands for a permanent
	// reason (e.g. a WRONGTYPE error).
	store.setFailing(true, redis.Error("WRONGTYPE Operation against a key holding the wrong kind of value"))
	c.FlushPending()

	// A permanent error is dropped, the backlog drains.
	if got := c.Pending(); got != 0 {
		t.Fatalf("the backlog should be drained despite the permanent error, got %d pending", got)
	}
}

// Flushing while the store is still down must keep the events for a later
// attempt instead of losing them.
func TestDownloadCounterFlushWhileDownKeepsBacklog(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	store.setFailing(true, nil)
	c.CountDownload(m, makeTestFile("/a.tgz"), "client", time.Minute)

	c.FlushPending()
	if got := c.Pending(); got != 1 {
		t.Fatalf("the download must be kept while the store is down, got %d pending", got)
	}

	store.setFailing(false, nil)
	c.FlushPending()
	if got := store.Counted(); got != 1 {
		t.Fatalf("expected the download to be backfilled, got %d", got)
	}
}

// A download replayed after the end of its deduplication window must not
// prevent a later live request from being counted.
func TestDownloadCounterBackfillDoesNotMaskLaterDownload(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newTestCounter(t, store, clock)
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	store.setFailing(true, nil)
	c.CountDownload(m, f, "client", time.Minute)

	// The outage lasts longer than the deduplication window.
	clock.Advance(10 * time.Minute)

	store.setFailing(false, nil)
	c.FlushPending()

	// The backfilled download must not install a deduplication window that
	// hides the next legitimate download.
	if got := store.Counted(); got != 1 {
		t.Fatalf("expected the backfilled download to be counted, got %d", got)
	}
	if !c.CountDownload(m, f, "client", time.Minute) {
		t.Fatal("a download after the original window expired should be counted")
	}
	if got := store.Counted(); got != 2 {
		t.Fatalf("expected 2 counted downloads, got %d", got)
	}
}

// On shutdown the counter makes a final attempt to flush the backlog, so a
// restart does not lose downloads that were waiting for Redis.
func TestDownloadCounterTerminateFlushesBacklog(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	// A long flush interval ensures the background loop only flushes on the
	// shutdown signal.
	c := newDownloadCounter(store, clock.Now, time.Hour, 128, 128)

	m := makeTestMirror(42)
	store.setFailing(true, nil)
	c.CountDownload(m, makeTestFile("/testy.tgz"), "client", time.Minute)
	if got := c.Pending(); got != 1 {
		t.Fatalf("expected 1 pending download, got %d", got)
	}

	// Redis comes back right before the shutdown.
	store.setFailing(false, nil)

	// Terminate() must flush the backlog on its way out.
	c.Terminate()

	if got := c.Pending(); got != 0 {
		t.Fatalf("expected an empty backlog after shutdown, got %d", got)
	}
	if got := store.Counted(); got != 1 {
		t.Fatalf("expected the pending download to be flushed on shutdown, got %d", got)
	}
}

// The in-memory deduplication state used during an outage is purged once its
// windows expire, so it does not grow without bounds.
func TestDownloadCounterSeenPurged(t *testing.T) {
	clock := newFakeClock()
	store := newFakeDownloadStore(clock.Now)
	c := newDownloadCounter(store, clock.Now, time.Hour, 128, 16)
	t.Cleanup(c.Terminate)
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	store.setFailing(true, nil)

	for i := 0; i < 10; i++ {
		c.CountDownload(m, makeTestFile(fmt.Sprintf("/file-%d.tgz", i)), "client", time.Minute)
	}
	if got := len(c.seen); got > 16 {
		t.Fatalf("the in-memory dedupe map must be bounded, got %d entries", got)
	}

	// After the windows expire, the map is purged.
	clock.Advance(2 * time.Minute)
	c.FlushPending() // also purges the seen map
	if got := len(c.seen); got != 0 {
		t.Fatalf("the in-memory dedupe map should be empty after the windows expired, got %d", got)
	}
}

// The deduplication key must change when the file content or the mirror
// changes, and must be stable otherwise.
func TestDownloadDedupeKey(t *testing.T) {
	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	base := downloadDedupeKey("client", m, f)

	if got := downloadDedupeKey("client", m, f); got != base {
		t.Fatal("the deduplication key must be stable for the same inputs")
	}
	if got := downloadDedupeKey("other-client", m, f); got == base {
		t.Fatal("the deduplication key must depend on the client")
	}

	for name, mutate := range map[string]func() filesystem.FileInfo{
		"size": func() filesystem.FileInfo {
			f2 := f
			f2.Size++
			return f2
		},
		"modtime": func() filesystem.FileInfo {
			f2 := f
			f2.ModTime = f.ModTime.Add(time.Second)
			return f2
		},
		"sha1": func() filesystem.FileInfo {
			f2 := f
			f2.Sha1 = "aa"
			return f2
		},
		"sha256": func() filesystem.FileInfo {
			f2 := f
			f2.Sha256 = "bb"
			return f2
		},
		"md5": func() filesystem.FileInfo {
			f2 := f
			f2.Md5 = "cc"
			return f2
		},
	} {
		t.Run("file/"+name, func(t *testing.T) {
			if got := downloadDedupeKey("client", m, mutate()); got == base {
				t.Fatalf("the deduplication key must change when the file %s changes", name)
			}
		})
	}

	for name, mutate := range map[string]func() mirrors.Mirror{
		"id": func() mirrors.Mirror {
			m2 := m
			m2.ID = 43
			return m2
		},
		"url": func() mirrors.Mirror {
			m2 := m
			m2.HttpURL = "http://other.example.com/"
			return m2
		},
	} {
		t.Run("mirror/"+name, func(t *testing.T) {
			if got := downloadDedupeKey("client", mutate(), f); got == base {
				t.Fatalf("the deduplication key must change when the mirror %s changes", name)
			}
		})
	}
}
