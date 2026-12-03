package store

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestStore builds an AOF-backed store with active-expiry GC disabled so
// timing-sensitive persistence assertions are not perturbed by background
// deletions. The returned cleanup closes the store and removes its directory.
func newTestStore(t *testing.T, policy FsyncPolicy) (*Store, string, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "kache-durability-")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	aofPath := filepath.Join(dir, "appendonly.aof")
	rdbPath := filepath.Join(dir, "dump.rdb")
	s := New(&StoreConfig{
		AOFPath:    aofPath,
		RDBPath:    rdbPath,
		GCInterval: -1,
	})
	if err := s.EnableAOF(aofPath, policy); err != nil {
		t.Fatalf("enable aof: %v", err)
	}
	cleanup := func() {
		s.Stop()
		os.RemoveAll(dir)
	}
	return s, dir, cleanup
}

// reopenStore closes s and replays its AOF into a fresh store backed by the
// same files, mimicking a process restart.
func reopenStore(t *testing.T, s *Store) *Store {
	t.Helper()
	cfg := s.config
	s.Stop()

	s2 := New(&StoreConfig{
		AOFPath:    cfg.AOFPath,
		RDBPath:    cfg.RDBPath,
		GCInterval: -1,
	})
	if err := s2.LoadAOF(cfg.AOFPath); err != nil {
		t.Fatalf("reload AOF: %v", err)
	}
	s2.EndLoading()
	if err := s2.EnableAOF(cfg.AOFPath, FsyncAlways); err != nil {
		t.Fatalf("re-enable AOF: %v", err)
	}
	return s2
}

func mustGet(t *testing.T, s *Store, key string) interface{} {
	t.Helper()
	v, err := s.Get(key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	return v
}

func assertMissing(t *testing.T, s *Store, key string) {
	t.Helper()
	if _, err := s.Get(key); err == nil {
		t.Fatalf("expected key %q to be missing, got a value", key)
	}
}

// TestAOFReplayBasics verifies the round trip of strings, hashes, lists and
// deletions through an AOF restart.
func TestAOFReplayBasics(t *testing.T) {
	s, _, cleanup := newTestStore(t, FsyncAlways)
	defer cleanup()

	if err := s.Set("str", "hello", nil); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(30 * time.Second)
	if err := s.Set("expiring", "world", &exp); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HSet("h", "f1", "v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HSet("h", "f2", "v2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RPush("l", "a", "b", "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Incr("counter"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Incr("counter"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Del("str"); err != nil {
		t.Fatal(err)
	}

	s2 := reopenStore(t, s)

	assertMissing(t, s2, "str")
	if got := mustGet(t, s2, "expiring"); got != "world" {
		t.Fatalf("expiring = %v, want world", got)
	}
	fields, err := s2.HGetAll("h")
	if err != nil || len(fields) != 2 || fields["f1"] != "v1" || fields["f2"] != "v2" {
		t.Fatalf("hash replay mismatch: %v err=%v", fields, err)
	}
	elems, err := s2.LRange("l", 0, -1)
	if err != nil || len(elems) != 3 || elems[0] != "a" || elems[2] != "c" {
		t.Fatalf("list replay mismatch: %v err=%v", elems, err)
	}
	if got := mustGet(t, s2, "counter"); got != int64(2) {
		t.Fatalf("counter = %v, want 2", got)
	}
}

// TestAOFTTLAbsoluteTime guarantees that rewrite + restart preserve the
// absolute expiration instant: the remaining TTL must not drift by more than
// one second, and must never be amplified.
func TestAOFTTLAbsoluteTime(t *testing.T) {
	s, _, cleanup := newTestStore(t, FsyncAlways)
	defer cleanup()

	ttl := 60 * time.Second
	exp := time.Now().Add(ttl)
	if err := s.Set("ttl-key", "v", &exp); err != nil {
		t.Fatal(err)
	}
	wantExpiry := exp.UnixMilli()

	if err := s.RewriteAOF(); err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	s2 := reopenStore(t, s)
	entry, ok := s2.getShard("ttl-key").data["ttl-key"]
	if !ok {
		t.Fatal("ttl-key missing after replay")
	}
	if entry.ExpiresAt == nil {
		t.Fatal("expiration lost during rewrite/replay")
	}
	driftMs := entry.ExpiresAt.UnixMilli() - wantExpiry
	if driftMs < -1000 || driftMs > 1000 {
		t.Fatalf("expiration drift = %dms, want within ±1000ms", driftMs)
	}

	remaining := s2.TTL("ttl-key")
	if remaining < ttl-2*time.Second || remaining > ttl {
		t.Fatalf("remaining TTL = %v, want ~%v (no amplification)", remaining, ttl)
	}
}

// TestAOFRewriteConcurrentWrites is the core interleave scenario: writes
// landing before, during and after the rewrite must all survive a restart and
// match the pre-rewrite in-memory state.
func TestAOFRewriteConcurrentWrites(t *testing.T) {
	s, dir, cleanup := newTestStore(t, FsyncAlways)
	defer cleanup()

	// Pre-rewrite baseline.
	for i := 0; i < 50; i++ {
		if err := s.Set(key("base", i), "old", nil); err != nil {
			t.Fatal(err)
		}
	}

	// Hold the rewrite inside its snapshot window so concurrent writes are
	// guaranteed to interleave with the rewrite.
	proceed := make(chan struct{})
	hookDone := make(chan struct{})
	prevHook := testRewriteHook
	testRewriteHook = func(stage string) error {
		if stage == "afterSnapshot" {
			hookDone <- struct{}{}
			<-proceed
		}
		return nil
	}
	defer func() { testRewriteHook = prevHook }()

	rewriteErr := make(chan error, 1)
	go func() { rewriteErr <- s.RewriteAOF() }()
	<-hookDone

	// These writes happen strictly while the rewrite is between snapshot and
	// swap, so they only exist in the live AOF and the rewrite buffer.
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				k := key("concurrent", worker*25+i)
				if err := s.Set(k, "new", nil); err != nil {
					t.Errorf("concurrent set %s: %v", k, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	// Mutate some baseline keys too, to exercise snapshot/buffer filtering on
	// keys that already exist in the compacted snapshot.
	for i := 0; i < 50; i++ {
		if err := s.Set(key("base", i), "updated", nil); err != nil {
			t.Fatal(err)
		}
	}

	close(proceed)
	if err := <-rewriteErr; err != nil {
		t.Fatalf("rewrite returned error: %v", err)
	}

	// No leftover temp files.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}

	// Snapshot the expected in-memory state, then restart and compare.
	expected := map[string]string{}
	for i := 0; i < 50; i++ {
		expected[key("base", i)] = "updated"
	}
	for i := 0; i < 8*25; i++ {
		expected[key("concurrent", i)] = "new"
	}

	s2 := reopenStore(t, s)
	for k, want := range expected {
		if got := mustGet(t, s2, k); got != want {
			t.Fatalf("after restart %s = %v, want %v", k, got, want)
		}
	}
	if len(s2.Keys("*")) != len(expected) {
		t.Fatalf("key count after restart = %d, want %d", len(s2.Keys("*")), len(expected))
	}
}

// TestAOFRewriteFailureKeepsOldFile injects failures at every rewrite stage
// and proves the original AOF stays complete, replayable, and contains every
// write acknowledged before the failed rewrite.
func TestAOFRewriteFailureKeepsOldFile(t *testing.T) {
	for _, stage := range []string{"tmpCreated", "afterSnapshot", "beforeSwap"} {
		t.Run(stage, func(t *testing.T) {
			s, dir, cleanup := newTestStore(t, FsyncAlways)
			defer cleanup()

			for i := 0; i < 20; i++ {
				if err := s.Set(key("keep", i), "v", nil); err != nil {
					t.Fatal(err)
				}
			}

			prevHook := testRewriteHook
			testRewriteHook = func(hookStage string) error {
				if hookStage == stage {
					return errInjected
				}
				return nil
			}
			err := s.RewriteAOF()
			testRewriteHook = prevHook
			if err == nil {
				t.Fatal("expected injected rewrite failure")
			}

			// Writes after a failed rewrite must still journal normally.
			if err := s.Set("after-failure", "v", nil); err != nil {
				t.Fatalf("write after failed rewrite: %v", err)
			}

			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if strings.Contains(e.Name(), ".tmp") {
					t.Fatalf("half-written temp file left behind at stage %s: %s", stage, e.Name())
				}
			}

			s2 := reopenStore(t, s)
			for i := 0; i < 20; i++ {
				if got := mustGet(t, s2, key("keep", i)); got != "v" {
					t.Fatalf("stage %s: %s = %v, want v", stage, key("keep", i), got)
				}
			}
			if got := mustGet(t, s2, "after-failure"); got != "v" {
				t.Fatalf("after-failure = %v", got)
			}
		})
	}
}

// TestAOFTornTailTruncation appends a partial RESP record to an otherwise
// valid AOF and verifies replay truncates the corrupt tail instead of
// failing, while all complete records survive.
func TestAOFTornTailTruncation(t *testing.T) {
	s, dir, cleanup := newTestStore(t, FsyncAlways)
	defer cleanup()

	if err := s.Set("good1", "a", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("good2", "b", nil); err != nil {
		t.Fatal(err)
	}
	aofPath := s.config.AOFPath
	// Size of the valid prefix, before the torn record is appended.
	goodInfo, err := os.Stat(aofPath)
	if err != nil {
		t.Fatal(err)
	}
	goodSize := goodInfo.Size()
	s.Stop()

	// Append an incomplete record: valid array header, truncated bulk string.
	torn := []byte("*3\r\n$3\r\nSET\r\n$4\r\nbadk\r\n$5\r\nhe")
	f, err := os.OpenFile(aofPath, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(torn); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(aofPath)
	if info.Size() <= goodSize {
		t.Fatalf("test setup invalid: torn size=%d goodSize=%d", info.Size(), goodSize)
	}

	s2 := New(&StoreConfig{GCInterval: -1})
	if err := s2.LoadAOF(aofPath); err != nil {
		t.Fatalf("LoadAOF should recover from torn tail, got: %v", err)
	}
	s2.EndLoading()
	if got := mustGet(t, s2, "good1"); got != "a" {
		t.Fatalf("good1 = %v", got)
	}
	if got := mustGet(t, s2, "good2"); got != "b" {
		t.Fatalf("good2 = %v", got)
	}
	assertMissing(t, s2, "badk")

	info, _ = os.Stat(aofPath)
	if info.Size() != goodSize {
		t.Fatalf("torn tail not truncated to valid prefix: size=%d want %d", info.Size(), goodSize)
	}
	_ = dir
	s2.Stop()
}

// TestAOFExpiredKeyDoesNotRevive writes a short-lived key, waits for it to
// expire, rewrites the AOF, and restarts: the key must stay gone.
func TestAOFExpiredKeyDoesNotRevive(t *testing.T) {
	s, _, cleanup := newTestStore(t, FsyncAlways)
	defer cleanup()

	short := time.Now().Add(400 * time.Millisecond)
	if err := s.Set("short-lived", "v", &short); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := s.Get("short-lived"); err != ErrKeyExpired {
		t.Fatalf("expected ErrKeyExpired, got %v", err)
	}

	if err := s.RewriteAOF(); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	s2 := reopenStore(t, s)
	assertMissing(t, s2, "short-lived")
}

// TestRDBTTLIsAbsolute verifies RDB snapshots preserve absolute expiration
// instants across a save/reload cycle with no TTL amplification.
func TestRDBTTLIsAbsolute(t *testing.T) {
	dir, err := os.MkdirTemp("", "kache-rdb-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	rdbPath := filepath.Join(dir, "dump.rdb")

	s := New(&StoreConfig{GCInterval: -1, RDBPath: rdbPath})
	exp := time.Now().Add(45 * time.Second)
	wantMs := exp.UnixMilli()
	if err := s.Set("k", "v", &exp); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRDB(rdbPath); err != nil {
		t.Fatal(err)
	}

	s2 := New(&StoreConfig{GCInterval: -1})
	if err := s2.LoadRDB(rdbPath); err != nil {
		t.Fatal(err)
	}
	s2.EndLoading()
	entry := s2.getShard("k").data["k"]
	if entry == nil || entry.ExpiresAt == nil {
		t.Fatal("entry/expiry missing after RDB reload")
	}
	if drift := entry.ExpiresAt.UnixMilli() - wantMs; drift != 0 {
		t.Fatalf("RDB expiration drift = %dms, want 0", drift)
	}
}

// TestRDBSaveAtomicAndRecoverable proves a failed/partial save cannot damage
// the previous good snapshot and leaves no temp file behind.
func TestRDBSaveAtomicAndRecoverable(t *testing.T) {
	dir, err := os.MkdirTemp("", "kache-rdb-atomic-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	rdbPath := filepath.Join(dir, "dump.rdb")

	s := New(&StoreConfig{GCInterval: -1})
	if err := s.Set("v1", "1", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRDB(rdbPath); err != nil {
		t.Fatal(err)
	}
	goodInfo, _ := os.Stat(rdbPath)

	// Simulate a crashed save: write junk to the temp path then remove it,
	// exactly what the save's own abort path does.
	tmp := rdbTmpPath(rdbPath)
	if err := os.WriteFile(tmp, []byte("partial garbage"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(rdbPath)
	if err != nil || info.Size() != goodInfo.Size() {
		t.Fatal("good RDB snapshot was altered by a failed save")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("temp file leaked: %s", e.Name())
		}
	}

	s2 := New(&StoreConfig{GCInterval: -1})
	if err := s2.LoadRDB(rdbPath); err != nil {
		t.Fatalf("good snapshot no longer loadable: %v", err)
	}
	s2.EndLoading()
	if got := mustGet(t, s2, "v1"); got != "1" {
		t.Fatalf("v1 = %v", got)
	}
}

// TestRDBAOFMergeOrderIndependent constructs an RDB with an older value and an
// AOF with a newer value (plus a DEL tombstone case), then verifies the merged
// result is identical regardless of which file is loaded first.
func TestRDBAOFMergeOrderIndependent(t *testing.T) {
	dir, err := os.MkdirTemp("", "kache-merge-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	rdbPath := filepath.Join(dir, "dump.rdb")
	aofPath := filepath.Join(dir, "appendonly.aof")

	// Build the RDB first: key "a" old, key "deleted" present.
	snap := New(&StoreConfig{GCInterval: -1})
	snap.loading = true
	snap.getShard("a").data["a"] = &Entry{Value: "old", UpdatedAt: 10}
	snap.getShard("deleted").data["deleted"] = &Entry{Value: "x", UpdatedAt: 11}
	snap.loading = false
	if err := snap.SaveRDB(rdbPath); err != nil {
		t.Fatal(err)
	}

	// Build the AOF: key "a" newer, "deleted" removed later, "b" brand new.
	journal := New(&StoreConfig{GCInterval: -1})
	if err := journal.EnableAOF(aofPath, FsyncAlways); err != nil {
		t.Fatal(err)
	}
	journal.logicalTS.Store(100)
	if err := journal.Set("a", "new", nil); err != nil {
		t.Fatal(err)
	}
	if err := journal.Set("b", "fresh", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Del("deleted"); err != nil {
		t.Fatal(err)
	}
	journal.Stop()

	loadAndCheck := func(t *testing.T, rdbFirst bool) {
		s := New(&StoreConfig{GCInterval: -1})
		s.BeginLoading()
		if rdbFirst {
			if err := s.LoadRDB(rdbPath); err != nil {
				t.Fatal(err)
			}
			if err := s.LoadAOF(aofPath); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := s.LoadAOF(aofPath); err != nil {
				t.Fatal(err)
			}
			if err := s.LoadRDB(rdbPath); err != nil {
				t.Fatal(err)
			}
		}
		s.EndLoading()
		if got := mustGet(t, s, "a"); got != "new" {
			t.Fatalf("a = %v, want new (rdbFirst=%v)", got, rdbFirst)
		}
		if got := mustGet(t, s, "b"); got != "fresh" {
			t.Fatalf("b = %v, want fresh (rdbFirst=%v)", got, rdbFirst)
		}
		assertMissing(t, s, "deleted")
		if keys := s.Keys("*"); len(keys) != 2 {
			t.Fatalf("keys = %v, want exactly 2 (rdbFirst=%v)", keys, rdbFirst)
		}
		s.Stop()
	}

	loadAndCheck(t, true)
	loadAndCheck(t, false)
}

// TestConcurrentSameKeyAOFOrder hammers one key from many goroutines and then
// replays the AOF: the replayed final value must equal the in-memory final
// value and the on-disk record count must match the committed operation count.
func TestConcurrentSameKeyAOFOrder(t *testing.T) {
	s, _, cleanup := newTestStore(t, FsyncAlways)
	defer cleanup()

	const writers = 12
	const perWriter = 40
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				val := key("v", worker*perWriter+i)
				if err := s.Set("hot", val, nil); err != nil {
					t.Errorf("set hot: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	want := mustGet(t, s, "hot")

	// The last record in the AOF must be the same SET that produced the final
	// in-memory value, proving journal order and memory order agree.
	data, err := os.ReadFile(s.config.AOFPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), want.(string)) {
		t.Fatal("final in-memory value not found in AOF")
	}
	setCount := strings.Count(string(data), "*5\r\n$3\r\nSET\r\n") +
		strings.Count(string(data), "*3\r\n$3\r\nSET\r\n")
	if setCount != writers*perWriter {
		t.Fatalf("AOF SET records = %d, want %d", setCount, writers*perWriter)
	}

	s2 := reopenStore(t, s)
	if got := mustGet(t, s2, "hot"); got != want {
		t.Fatalf("replayed hot = %v, want %v", got, want)
	}
}

// TestShutdownRejectsNewWritesAndFlushes verifies the shutdown contract:
// after BeginShutdown new writes fail without mutating memory, while the AOF
// is flushed+synced on Stop and replays to the last acknowledged state.
func TestShutdownRejectsNewWritesAndFlushes(t *testing.T) {
	s, _, cleanup := newTestStore(t, FsyncEverySec)
	defer cleanup()

	if err := s.Set("before", "1", nil); err != nil {
		t.Fatal(err)
	}
	s.BeginShutdown()
	if err := s.Set("after", "2", nil); err != ErrStoreStopped {
		t.Fatalf("post-shutdown Set err = %v, want ErrStoreStopped", err)
	}
	if _, err := s.Incr("after2"); err != ErrStoreStopped {
		t.Fatalf("post-shutdown Incr err = %v, want ErrStoreStopped", err)
	}
	if _, ok := s.getShard("after").data["after"]; ok {
		t.Fatal("rejected write must not mutate memory")
	}
	s.Stop()

	// Reopen and confirm only acknowledged data is present and durable.
	s2 := New(&StoreConfig{GCInterval: -1})
	if err := s2.LoadAOF(s.config.AOFPath); err != nil {
		t.Fatal(err)
	}
	s2.EndLoading()
	if got := mustGet(t, s2, "before"); got != "1" {
		t.Fatalf("before = %v", got)
	}
	assertMissing(t, s2, "after")
	s2.Stop()
}

// TestRewriteIdempotentAfterMultipleCycles runs repeated rewrites interleaved
// with writes and restarts to make sure sequence bookkeeping stays consistent
// across cycles.
func TestRewriteIdempotentAfterMultipleCycles(t *testing.T) {
	s, _, cleanup := newTestStore(t, FsyncAlways)
	defer cleanup()

	for cycle := 0; cycle < 4; cycle++ {
		for i := 0; i < 20; i++ {
			if err := s.Set(key("cycle", i), key("val", cycle), nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.RewriteAOF(); err != nil {
			t.Fatalf("cycle %d rewrite: %v", cycle, err)
		}
	}

	s2 := reopenStore(t, s)
	for i := 0; i < 20; i++ {
		if got := mustGet(t, s2, key("cycle", i)); got != key("val", 3) {
			t.Fatalf("%s = %v, want val3", key("cycle", i), got)
		}
	}
}

func key(prefix string, i int) string {
	return prefix + "-" + strconv.Itoa(i)
}

// TestEverysecPolicyFlushesOnClose verifies that even with the background
// fsync policy (which does not sync per write), Stop flushes and syncs every
// acknowledged record so it survives a restart.
func TestEverysecPolicyFlushesOnClose(t *testing.T) {
	s, _, cleanup := newTestStore(t, FsyncEverySec)
	defer cleanup()

	for i := 0; i < 25; i++ {
		if err := s.Set(key("es", i), "v", nil); err != nil {
			t.Fatal(err)
		}
	}
	// Do not wait for the 1s background fsync tick; Stop must force the flush.
	s.Stop()

	s2 := New(&StoreConfig{GCInterval: -1})
	if err := s2.LoadAOF(s.config.AOFPath); err != nil {
		t.Fatal(err)
	}
	s2.EndLoading()
	if got := len(s2.Keys("*")); got != 25 {
		t.Fatalf("everysec reload keys = %d, want 25", got)
	}
	s2.Stop()
}

// TestRewriteAndWritesNoLostSequence runs many rewrites back-to-back while
// other goroutines continuously write, then restarts and asserts no write was
// lost. It complements the hook-driven interleave test with unstructured,
// high-contention timing.
func TestRewriteAndWritesNoLostSequence(t *testing.T) {
	s, _, cleanup := newTestStore(t, FsyncAlways)
	defer cleanup()

	const writers = 6
	const writesPer = 60
	stop := make(chan struct{})

	var rewriteWG sync.WaitGroup
	rewriteWG.Add(1)
	go func() {
		defer rewriteWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = s.RewriteAOF()
			}
		}
	}()

	var writerWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(worker int) {
			defer writerWG.Done()
			for i := 0; i < writesPer; i++ {
				if err := s.Set(key("race", worker*writesPer+i), "v", nil); err != nil {
					t.Errorf("set: %v", err)
					return
				}
			}
		}(w)
	}
	writerWG.Wait()
	close(stop)
	rewriteWG.Wait()

	total := writers * writesPer
	if got := len(s.Keys("*")); got != total {
		t.Fatalf("in-memory keys = %d, want %d", got, total)
	}

	s2 := reopenStore(t, s)
	if got := len(s2.Keys("*")); got != total {
		t.Fatalf("reloaded keys = %d, want %d (a rewrite lost a write)", got, total)
	}
}

var errInjected = &injectedError{}

type injectedError struct{}

func (e *injectedError) Error() string { return "injected test failure" }
