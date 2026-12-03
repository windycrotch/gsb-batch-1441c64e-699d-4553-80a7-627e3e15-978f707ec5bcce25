// Copyright (c) 2014-2019 Ludovic Fauvet
// Licensed under the MIT license

//go:build integration

package http

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/etix/mirrorbits/testing"
	"github.com/gomodule/redigo/redis"
)

// These tests exercise the real Lua scripts against a live Redis server.
//
// Run them with:
//
//	go test -tags integration ./http/ -run TestRedisDownloadCounter
//
// A local Redis can be started with:
//
//	docker run --rm -p 6379:6379 redis:7-alpine
//
// The tests use database 15 and flush it, so they never touch the data used
// by a real instance. Set MIRRORBITS_TEST_REDIS to point at another server.
// When no server is reachable the tests are skipped.

func integrationDate(t time.Time) string {
	return t.UTC().Format("2006_01_02")
}

func integrationStats(t *testing.T, r redis.Conn, key, member string) int64 {
	t.Helper()
	v, err := redis.Int64(r.Do("HGET", key, member))
	if err == redis.ErrNil {
		return 0
	}
	if err != nil {
		t.Fatalf("HGET %s %s: %s", key, member, err)
	}
	return v
}

// Concurrent sharded requests hitting the Lua script must be counted
// exactly once, even though they race against each other.
func TestRedisDownloadCounterConcurrentChunksCountOnce(t *testing.T) {
	pool := IntegrationRedis(t)
	c := NewDownloadCounter(pool)
	defer c.Terminate()

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	const chunks = 128
	start := make(chan struct{})
	var wg sync.WaitGroup
	var accepted int64

	wg.Add(chunks)
	for i := 0; i < chunks; i++ {
		go func() {
			defer wg.Done()
			<-start
			if c.CountDownload(m, f, "1.2.3.4/torrent", 10*time.Minute) {
				atomic.AddInt64(&accepted, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if accepted != 1 {
		t.Fatalf("expected exactly one chunk to be accepted, got %d", accepted)
	}

	conn := pool.Get()
	defer conn.Close()

	date := integrationDate(time.Now())
	if got := integrationStats(t, conn, "STATS_FILE_"+date, f.Path); got != 1 {
		t.Fatalf("expected STATS_FILE day counter to be 1, got %d", got)
	}
	if got := integrationStats(t, conn, "STATS_MIRROR_"+date, "42"); got != 1 {
		t.Fatalf("expected STATS_MIRROR day counter to be 1, got %d", got)
	}
	if got := integrationStats(t, conn, "STATS_MIRROR_BYTES_"+date, "42"); got != f.Size {
		t.Fatalf("expected STATS_MIRROR_BYTES day counter to be %d, got %d", f.Size, got)
	}

	// The deduplication key must exist and carry an expiry (the window slides).
	ttl, err := redis.Int64(conn.Do("TTL", downloadDedupeKey("1.2.3.4/torrent", m, f)))
	if err != nil {
		t.Fatal(err)
	}
	if ttl <= 0 {
		t.Fatalf("expected the deduplication key to have an expiry, got ttl=%d", ttl)
	}

	// Every statistics bucket (day, month, year, all-time) must be coherent.
	for _, key := range []string{"STATS_FILE_" + date, "STATS_FILE_" + date[:7], "STATS_FILE_" + date[:4], "STATS_FILE"} {
		if got := integrationStats(t, conn, key, f.Path); got != 1 {
			t.Fatalf("expected %s to be 1, got %d", key, got)
		}
	}
	if v, err := redis.Int64(conn.Do("GET", "STATS_TOTAL")); err != nil || v != 1 {
		t.Fatalf("expected STATS_TOTAL to be 1, got %d (%v)", v, err)
	}
}

// A new version of the file, or a change of the selected mirror, must be
// counted as a new download even within the deduplication window.
func TestRedisDownloadCounterInvalidation(t *testing.T) {
	pool := IntegrationRedis(t)
	c := NewDownloadCounter(pool)
	defer c.Terminate()

	f := makeTestFile("/testy.tgz")
	m1 := makeTestMirror(1)
	m2 := makeTestMirror(2)

	if !c.CountDownload(m1, f, "client", time.Hour) {
		t.Fatal("first download must be counted")
	}
	if c.CountDownload(m1, f, "client", time.Hour) {
		t.Fatal("a chunk of the same download must be deduplicated")
	}

	// Same path, new content.
	v2 := f
	v2.Size = 2048
	v2.ModTime = f.ModTime.Add(24 * time.Hour)
	v2.Sha256 = "cafebabe"
	if !c.CountDownload(m1, v2, "client", time.Hour) {
		t.Fatal("a download of the new file version must be counted")
	}

	// Same content, another mirror.
	if !c.CountDownload(m2, v2, "client", time.Hour) {
		t.Fatal("a download redirected to another mirror must be counted")
	}

	conn := pool.Get()
	defer conn.Close()

	date := integrationDate(time.Now())
	if got := integrationStats(t, conn, "STATS_FILE_"+date, f.Path); got != 3 {
		t.Fatalf("expected 3 file downloads, got %d", got)
	}
	if got := integrationStats(t, conn, "STATS_MIRROR_"+date, "1"); got != 2 {
		t.Fatalf("expected mirror 1 to have 2 downloads, got %d", got)
	}
	if got := integrationStats(t, conn, "STATS_MIRROR_"+date, "2"); got != 1 {
		t.Fatalf("expected mirror 2 to have 1 download, got %d", got)
	}
}

// Downloads that happened while Redis was unavailable are backfilled once it
// comes back, and the replay is idempotent (flushing twice counts once).
func TestRedisDownloadCounterBackfill(t *testing.T) {
	pool := IntegrationRedis(t)

	// A store that fails on demand, wrapping the real pool.
	store := &failingStore{inner: redisDownloadStore{r: pool}}
	c := newDownloadCounter(store, time.Now, time.Hour, 128, 128)
	defer c.Terminate()
	// Drive the flushes manually.
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	store.setFailing(true)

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
		t.Fatalf("expected one download to be accepted during the outage, got %d", accepted)
	}
	if got := c.Pending(); got != 1 {
		t.Fatalf("expected 1 pending download, got %d", got)
	}

	// Redis comes back.
	store.setFailing(false)
	c.FlushPending()
	if got := c.Pending(); got != 0 {
		t.Fatalf("expected an empty backlog, got %d", got)
	}

	conn := pool.Get()
	defer conn.Close()

	date := integrationDate(time.Now())
	if got := integrationStats(t, conn, "STATS_FILE_"+date, f.Path); got != 1 {
		t.Fatalf("expected the backfilled download to be counted once, got %d", got)
	}

	// Flushing again must not count it a second time.
	c.FlushPending()
	if got := integrationStats(t, conn, "STATS_FILE_"+date, f.Path); got != 1 {
		t.Fatalf("a second flush must not recount the download, got %d", got)
	}

	// Replaying the same event explicitly (as if the reply of a successful
	// attempt had been lost) must not count it a second time either: the
	// per-event idempotency key is claimed with SET NX.
	if _, err := store.Count(downloadEvent{
		key:       downloadDedupeKey("client", m, f),
		replayKey: downloadReplayPrefix + "manual",
		mirror:    m,
		file:      f,
		at:        time.Now(),
		ttl:       0,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Count(downloadEvent{
		key:       downloadDedupeKey("client", m, f),
		replayKey: downloadReplayPrefix + "manual",
		mirror:    m,
		file:      f,
		at:        time.Now(),
		ttl:       0,
	}); err != nil {
		t.Fatal(err)
	}
	if got := integrationStats(t, conn, "STATS_FILE_"+date, f.Path); got != 2 {
		t.Fatalf("expected the manual replay to be counted once, got %d", got)
	}
}

// A live chunk arriving right after the recovery of a backfilled download
// must not be counted again: the replay reinstalls the deduplication window.
func TestRedisDownloadCounterBackfillThenLiveChunk(t *testing.T) {
	pool := IntegrationRedis(t)

	store := &failingStore{inner: redisDownloadStore{r: pool}}
	c := newDownloadCounter(store, time.Now, time.Hour, 128, 128)
	defer c.Terminate()
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	store.setFailing(true)
	if !c.CountDownload(m, f, "client", 10*time.Minute) {
		t.Fatal("the download must be accepted during the outage")
	}
	store.setFailing(false)
	c.FlushPending()

	if got := c.Pending(); got != 0 {
		t.Fatalf("expected an empty backlog, got %d", got)
	}

	// A live chunk of the same download arrives.
	if c.CountDownload(m, f, "client", 10*time.Minute) {
		t.Fatal("a live chunk right after the recovery must be deduplicated")
	}

	conn := pool.Get()
	defer conn.Close()

	date := integrationDate(time.Now())
	if got := integrationStats(t, conn, "STATS_FILE_"+date, f.Path); got != 1 {
		t.Fatalf("expected exactly one download, got %d", got)
	}
}

// A download that happened during an outage is backfilled into the statistics
// bucket of the day it actually happened, not the day it was replayed. This is
// what keeps the "today" figure of the stats page consistent when an outage
// spans a UTC midnight.
func TestRedisDownloadCounterBackfillKeepsOriginalDay(t *testing.T) {
	pool := IntegrationRedis(t)

	store := &failingStore{inner: redisDownloadStore{r: pool}}

	// Clock starts on the day before, 23:59 UTC.
	day := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	at := day.Add(24*time.Hour - time.Minute)
	clock := &mutableClock{t: at}
	c := newDownloadCounter(store, clock.Now, time.Hour, 128, 128)
	defer c.Terminate()
	c.stopOnce.Do(func() { close(c.stop) })
	c.wg.Wait()

	m := makeTestMirror(42)
	f := makeTestFile("/testy.tgz")

	store.setFailing(true)
	if !c.CountDownload(m, f, "client", 10*time.Minute) {
		t.Fatal("the download must be accepted during the outage")
	}

	// The outage lasts past midnight, Redis comes back on the next day.
	clock.set(at.Add(2 * time.Minute))
	store.setFailing(false)
	c.FlushPending()

	conn := pool.Get()
	defer conn.Close()

	// The download is counted in the bucket of the day it happened.
	oldDate := integrationDate(at)
	if got := integrationStats(t, conn, "STATS_FILE_"+oldDate, f.Path); got != 1 {
		t.Fatalf("expected the backfilled download in the %s bucket, got %d", oldDate, got)
	}

	// It is not counted in the bucket of the replay day.
	newDate := integrationDate(clock.Now())
	if oldDate != newDate {
		if got := integrationStats(t, conn, "STATS_FILE_"+newDate, f.Path); got != 0 {
			t.Fatalf("the download must not leak into the %s bucket, got %d", newDate, got)
		}
	}

	// The all-time and total counters are incremented regardless of the day.
	if got := integrationStats(t, conn, "STATS_FILE", f.Path); got != 1 {
		t.Fatalf("expected the all-time file counter to be 1, got %d", got)
	}
	if v, err := redis.Int64(conn.Do("GET", "STATS_TOTAL")); err != nil || v != 1 {
		t.Fatalf("expected STATS_TOTAL to be 1, got %d (%v)", v, err)
	}
}

// mutableClock is a clock that can be moved forward, used to simulate an
// outage spanning a day boundary.
type mutableClock struct {
	t time.Time
}

func (c *mutableClock) Now() time.Time { return c.t }

func (c *mutableClock) set(t time.Time) { c.t = t }

// failingStore wraps a real store and can be switched to a failure state.
type failingStore struct {
	inner   downloadStore
	failing int32
}

func (s *failingStore) setFailing(failing bool) {
	var v int32
	if failing {
		v = 1
	}
	atomic.StoreInt32(&s.failing, v)
}

func (s *failingStore) Count(event downloadEvent) (bool, error) {
	if atomic.LoadInt32(&s.failing) == 1 {
		return false, errStoreUnavailable
	}
	return s.inner.Count(event)
}
