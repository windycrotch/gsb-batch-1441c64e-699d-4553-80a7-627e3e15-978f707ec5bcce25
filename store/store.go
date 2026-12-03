// Package store implements a sharded concurrent in-memory key-value store with
// support for multiple data types, TTL-based expiration, and persistence.
//
// Concurrency model:
//   - The store is partitioned into 16 shards; each shard protects its map with
//     an independent sync.RWMutex. This design reduces lock contention under
//     high concurrency compared to a single global lock.
//   - Keys are assigned to shards using the FNV-1a 32-bit hash of the key
//     modulo NumShards.
//   - Expired keys are removed via a combination of lazy deletion on access
//     (Get, Incr) and a background active expiry goroutine that samples keys
//     in each shard.
//
// Persistence:
//   - RDB snapshots write the entire dataset to a custom binary file using a
//     temp file + fsync + atomic rename, so a failed save never corrupts the
//     previous snapshot.
//   - AOF journaling logs every mutating command in RESP format with absolute
//     expiration instants and logical timestamps. AOF rewrite snapshots the
//     dataset into a temp file while buffering concurrent writes, then swaps
//     and drains the buffer atomically so no command is ever lost.
package store

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hoangNguyenDev3/kache/resp"
)

// Exported error values returned by Store operations.
var (
	ErrKeyNotFound  = fmt.Errorf("key not found")
	ErrKeyExpired   = fmt.Errorf("key expired")
	ErrWrongType    = fmt.Errorf("wrong type")
	ErrWrongNode    = fmt.Errorf("wrong node")
	ErrStoreStopped = errors.New("store is shutting down")
)

// NumShards is the number of shards in the store.
const NumShards = 16

// Entry represents a value stored in the database with an optional expiration
// time. UpdatedAt is the monotonic logical timestamp of the last mutation that
// produced this entry; it makes RDB/AOF merge independent of load order.
type Entry struct {
	Value     interface{}
	ExpiresAt *time.Time
	UpdatedAt uint64
}

// Shard holds a portion of the data store protected by its own RWMutex.
// tombstones is only populated while persistence files are being loaded and
// records the timestamp of the latest DEL per key, so an older snapshot value
// cannot resurrect a key that a newer journal entry had deleted.
type Shard struct {
	data       map[string]*Entry
	tombstones map[string]uint64
	mu         sync.RWMutex
}

// rewriteEntry is a mutating command journaled while an AOF rewrite is in
// progress. It is appended to the compacted AOF after the file swap when its
// sequence number is newer than the shard's snapshot cut-over sequence.
type rewriteEntry struct {
	cmd      []string
	ts       uint64
	shardIdx int
	seq      uint64
}

// Store represents a sharded concurrent in-memory key-value store.
// It supports strings, hashes, lists, TTL-based expiration, atomic
// increment, and optional AOF/RDB persistence.
type Store struct {
	shards [NumShards]*Shard
	aof    *AOFWriter
	config *StoreConfig
	done   chan struct{}
	rdbMu  sync.Mutex
	aofMu  sync.Mutex

	// rewriteMu is the rewrite cut-over gate. Readers (normal AOF appends)
	// take it in RLock mode; the rewrite swap takes the write lock, at which
	// point no journal append can be in flight and no new one can start.
	rewriteMu sync.RWMutex
	// bufMu guards rewriteActive/rewriteBuf, which are touched by every
	// append concurrently (appenders hold different shard locks, so the shard
	// lock alone cannot serialize this shared slice).
	bufMu         sync.Mutex
	rewriteActive bool
	rewriteBuf    []rewriteEntry

	// logicalTS issues monotonically increasing mutation timestamps.
	logicalTS atomic.Uint64

	// stopped flips on when shutdown begins; mutating operations then fail
	// fast instead of committing memory state they can no longer journal.
	stopped  atomic.Bool
	stopOnce sync.Once

	// loading is true while RDB/AOF files are replayed. Replayed mutations
	// skip journaling and participate in timestamp-based merging.
	loading  bool
	replayTS uint64
}

// StoreConfig holds configuration for the store, including persistence paths
// and the interval between active expiry garbage-collection passes.
type StoreConfig struct {
	AOFPath    string
	RDBPath    string
	GCInterval time.Duration
}

// New creates and initializes a new Store with the given configuration.
// It allocates NumShards shards and starts a background active expiry
// goroutine when config is nil or GCInterval is non-negative.
func New(config *StoreConfig) *Store {
	s := &Store{
		config: config,
		done:   make(chan struct{}),
	}

	for i := 0; i < NumShards; i++ {
		s.shards[i] = &Shard{
			data:       make(map[string]*Entry),
			tombstones: make(map[string]uint64),
		}
	}

	if config == nil || config.GCInterval >= 0 {
		s.startGC()
	}

	return s
}

// getShard returns the shard for a given key using FNV-1a hashing.
// The hash is computed over the raw key bytes and reduced modulo NumShards
// to select the target shard. This keeps related keys colocated and
// distributes load evenly across shards.
func (s *Store) getShard(key string) *Shard {
	return s.shards[s.shardIndex(key)]
}

// shardIndex returns the shard number for key using the same FNV-1a hashing
// as getShard. It is used by the rewrite machinery, which tracks a cut-over
// sequence per shard.
func (s *Store) shardIndex(key string) int {
	h := fnv.New32a()
	h.Write([]byte(key))
	return int(h.Sum32() % NumShards)
}

func (s *Store) isStopped() bool {
	return s.stopped.Load()
}

// nextTS reserves and returns the next logical mutation timestamp.
func (s *Store) nextTS() uint64 {
	return s.logicalTS.Add(1)
}

// stampTS returns the timestamp to attach to a mutation. While replaying
// persistence files the journal's own KACHTS marker wins, so merged state is
// independent of replay order; live mutations always draw a fresh timestamp.
func (s *Store) stampTS() uint64 {
	if s.loading && s.replayTS != 0 {
		return s.replayTS
	}
	return s.logicalTS.Add(1)
}

// mergePut inserts or replaces an entry according to logical-timestamp order.
// Outside of file loading it is a plain overwrite. During loading, older
// entries (including deleted keys recorded as tombstones) lose to newer ones,
// which makes the combined RDB+AOF result independent of load order.
func (s *Store) mergePut(shard *Shard, key string, entry *Entry) {
	if !s.loading {
		shard.data[key] = entry
		return
	}

	if buriedTS, buried := shard.tombstones[key]; buried && buriedTS >= entry.UpdatedAt {
		return
	}
	if existing, ok := shard.data[key]; ok && existing.UpdatedAt >= entry.UpdatedAt {
		return
	}
	shard.data[key] = entry
	shard.tombstones[key] = entry.UpdatedAt
}

// applyDel deletes key honoring tombstones while loading. It reports whether
// a live entry was removed.
func (s *Store) applyDel(shard *Shard, key string, ts uint64) bool {
	_, existed := shard.data[key]
	delete(shard.data, key)
	if s.loading {
		shard.tombstones[key] = ts
	}
	return existed
}

// staleDuringLoad reports whether a replayed mutation carrying ts must be
// ignored because the shard already holds an equal-or-newer version of the
// key. Outside of the loading phase it always returns false, since live
// operations establish a fresh monotonic timestamp. This guard is what keeps
// RDB snapshot state and AOF journal state from double-applying (e.g. two
// INCR records replayed on top of a snapshot that already contains their
// result).
func (s *Store) staleDuringLoad(shard *Shard, key string, ts uint64) bool {
	if !s.loading || s.replayTS == 0 {
		return false
	}
	if existing, ok := shard.data[key]; ok && existing.UpdatedAt >= ts {
		return true
	}
	if buriedTS, buried := shard.tombstones[key]; buried && buriedTS >= ts {
		return true
	}
	return false
}

// EndLoading clears merge bookkeeping after all persistence files have been
// replayed. It must be called once at startup, after every LoadRDB/LoadAOF
// call, because timestamp-based merging stays active for the whole loading
// phase rather than being toggled per individual file.
func (s *Store) EndLoading() {
	s.loading = false
	for _, shard := range s.shards {
		shard.mu.Lock()
		shard.tombstones = make(map[string]uint64)
		shard.mu.Unlock()
	}
}

// BeginLoading activates timestamp-based merge semantics before persistence
// files are replayed. New stores default to non-loading mode, so this is only
// needed when merging multiple files (RDB + AOF) into one store.
func (s *Store) BeginLoading() {
	s.loading = true
}

// RDBPath returns the configured RDB snapshot path (empty if unset).
func (s *Store) RDBPath() string {
	if s.config == nil {
		return ""
	}
	return s.config.RDBPath
}

// AOFPath returns the configured AOF file path (empty if unset).
func (s *Store) AOFPath() string {
	if s.config == nil {
		return ""
	}
	return s.config.AOFPath
}

// Config returns a copy of the store's persistence configuration.
func (s *Store) Config() StoreConfig {
	if s.config == nil {
		return StoreConfig{}
	}
	return *s.config
}

// encodeWithTS prefixes a journal command with its KACHTS logical-timestamp
// marker (when ts is non-zero) and returns the raw RESP bytes for one atomic
// AOF record.
func (s *Store) encodeWithTS(cmd []string, ts uint64) []byte {
	if ts == 0 {
		return resp.FormatCommand(cmd)
	}
	var buf bytes.Buffer
	buf.Write(resp.FormatCommand([]string{"KACHTS", strconv.FormatUint(ts, 10)}))
	buf.Write(resp.FormatCommand(cmd))
	return buf.Bytes()
}

// logAOF appends one mutating command (with its logical timestamp) to the
// AOF. While a rewrite is active, the record is additionally captured in the
// rewrite buffer so it can be re-appended to the compacted file after the
// atomic swap. The call happens while the command's shard lock is held, which
// is what makes the buffered sequence identical to the in-memory commit order.
func (s *Store) logAOF(cmd []string, ts uint64) error {
	if s.aof == nil || s.loading {
		return nil
	}
	if s.isStopped() {
		return ErrStoreStopped
	}

	data := s.encodeWithTS(cmd, ts)

	s.rewriteMu.RLock()
	defer s.rewriteMu.RUnlock()

	seq, err := s.aof.LogRaw(data)
	if err != nil {
		return err
	}

	s.bufMu.Lock()
	if s.rewriteActive {
		s.rewriteBuf = append(s.rewriteBuf, rewriteEntry{
			cmd:      cmd,
			ts:       ts,
			shardIdx: s.shardIndex(cmd[1]),
			seq:      seq,
		})
	}
	s.bufMu.Unlock()
	return nil
}

// Set stores a key with the given value and optional absolute expiration time.
// It is safe for concurrent use by multiple goroutines. The journal records
// the absolute expiration instant (PXAT), so replaying the command preserves
// the remaining TTL exactly instead of re-deriving a relative one.
func (s *Store) Set(key string, value interface{}, expiry *time.Time) error {
	if s.isStopped() {
		return ErrStoreStopped
	}
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if s.isStopped() {
		return ErrStoreStopped
	}

	ts := s.stampTS()
	entry := &Entry{
		Value:     value,
		ExpiresAt: expiry,
		UpdatedAt: ts,
	}
	s.mergePut(shard, key, entry)

	return s.journalSet(key, value, expiry, ts)
}

// journalSet writes the SET record for a value, using PXAT (absolute Unix
// millisecond instant) whenever the key carries an expiration.
func (s *Store) journalSet(key string, value interface{}, expiry *time.Time, ts uint64) error {
	cmd := []string{"SET", key, fmt.Sprintf("%v", value)}
	if expiry != nil {
		cmd = append(cmd, "PXAT", strconv.FormatInt(expiry.UnixMilli(), 10))
	}
	return s.logAOF(cmd, ts)
}

// Get retrieves the value associated with key.
// It performs lazy deletion: if the key has expired, Get returns
// ErrKeyExpired without removing the key from the shard.
// It is safe for concurrent use by multiple goroutines.
func (s *Store) Get(key string) (interface{}, error) {
	shard := s.getShard(key)
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	// Check if key exists
	entry, ok := shard.data[key]
	if !ok {
		return nil, ErrKeyNotFound
	}

	// Check expiry — lazy deletion: return error but do not delete
	if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
		return nil, ErrKeyExpired
	}

	return entry.Value, nil
}

// Incr atomically increments the numeric value stored at key by one.
// If the key does not exist, it is initialized to 1. The operation is
// performed under the shard's write lock so it is safe for concurrent use.
func (s *Store) Incr(key string) (int64, error) {
	if s.isStopped() {
		return 0, ErrStoreStopped
	}
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if s.isStopped() {
		return 0, ErrStoreStopped
	}

	ts := s.stampTS()
	journal := func() error { return s.logAOF([]string{"INCR", key}, ts) }

	// During RDB+AOF merging, skip a journaled increment that is older than
	// the snapshot value already in memory.
	if s.staleDuringLoad(shard, key, ts) {
		if entry, ok := shard.data[key]; ok {
			if v, ok := entry.Value.(int64); ok {
				return v, nil
			}
		}
		return 0, nil
	}

	// Get existing value
	entry, ok := shard.data[key]
	if !ok {
		// Key doesn't exist, initialize to 1
		shard.data[key] = &Entry{
			Value:     int64(1),
			ExpiresAt: nil,
			UpdatedAt: ts,
		}
		return 1, journal()
	}

	// Check expiry
	if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
		delete(shard.data, key)
		shard.data[key] = &Entry{
			Value:     int64(1),
			ExpiresAt: nil,
			UpdatedAt: ts,
		}
		return 1, journal()
	}

	// Check type and increment
	switch v := entry.Value.(type) {
	case int64:
		newVal := v + 1
		entry.Value = newVal
		entry.UpdatedAt = ts
		return newVal, journal()
	case int:
		newVal := int64(v) + 1
		entry.Value = newVal
		entry.UpdatedAt = ts
		return newVal, journal()
	case string:
		// Try to parse as integer
		var intVal int64
		if _, err := fmt.Sscanf(v, "%d", &intVal); err != nil {
			return 0, ErrWrongType
		}
		newVal := intVal + 1
		entry.Value = newVal
		entry.UpdatedAt = ts
		return newVal, journal()
	default:
		return 0, ErrWrongType
	}
}

// Del deletes one or more keys and returns the number of keys removed.
// Each key is locked individually at the shard level; the operation is
// safe for concurrent use by multiple goroutines.
func (s *Store) Del(keys ...string) (int, error) {
	if s.isStopped() {
		return 0, ErrStoreStopped
	}
	count := 0
	for _, key := range keys {
		shard := s.getShard(key)
		shard.mu.Lock()
		if s.isStopped() {
			shard.mu.Unlock()
			return count, ErrStoreStopped
		}
		ts := s.stampTS()
		if s.staleDuringLoad(shard, key, ts) {
			shard.mu.Unlock()
			continue
		}
		if s.applyDel(shard, key, ts) {
			count++
		}
		err := s.logAOF([]string{"DEL", key}, ts)
		shard.mu.Unlock()
		if err != nil {
			return count, err
		}
	}
	return count, nil
}

// Expire sets a TTL on an existing key. It returns true if the timeout
// was set, or false if the key does not exist. The absolute expiration
// instant is journaled as PEXPIREAT so it survives rewrite and restart
// unchanged.
func (s *Store) Expire(key string, duration time.Duration) (bool, error) {
	if s.isStopped() {
		return false, ErrStoreStopped
	}
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if s.isStopped() {
		return false, ErrStoreStopped
	}

	entry, ok := shard.data[key]
	if !ok {
		return false, nil
	}

	ts := s.stampTS()
	if s.staleDuringLoad(shard, key, ts) {
		return false, nil
	}
	expiresAt := time.Now().Add(duration)
	entry.ExpiresAt = &expiresAt
	entry.UpdatedAt = ts

	cmd := []string{"PEXPIREAT", key, strconv.FormatInt(expiresAt.UnixMilli(), 10)}
	if err := s.logAOF(cmd, ts); err != nil {
		return false, err
	}
	return true, nil
}

// TTL returns the remaining time to live of a key.
// It returns -2s if the key does not exist, -1s if the key exists
// but has no expiry, and a positive duration otherwise.
func (s *Store) TTL(key string) time.Duration {
	shard := s.getShard(key)
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	entry, ok := shard.data[key]
	if !ok {
		return -2 * time.Second // Key does not exist
	}

	if entry.ExpiresAt == nil {
		return -1 * time.Second // Key exists but has no expiry
	}

	remaining := time.Until(*entry.ExpiresAt)
	if remaining < 0 {
		return -2 * time.Second
	}

	return remaining
}

// Keys returns all non-expired keys in the store.
// The pattern argument is currently reserved; all keys are returned.
// It is safe for concurrent use because it acquires a read lock on
// each shard while iterating.
func (s *Store) Keys(pattern string) []string {
	keys := make([]string, 0)

	for _, shard := range s.shards {
		shard.mu.RLock()
		for k, entry := range shard.data {
			// Check expiry
			if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
				continue
			}
			keys = append(keys, k)
		}
		shard.mu.RUnlock()
	}

	return keys
}

// GC scans all shards and removes expired keys, returning the number
// of keys deleted. It acquires a write lock on each shard sequentially.
func (s *Store) GC() int {
	now := time.Now()
	removed := 0

	for _, shard := range s.shards {
		shard.mu.Lock()
		for key, entry := range shard.data {
			if entry.ExpiresAt != nil && now.After(*entry.ExpiresAt) {
				delete(shard.data, key)
				removed++
			}
		}
		shard.mu.Unlock()
	}

	return removed
}

// isExpired checks if an entry has expired
func isExpired(expiresAt *time.Time) bool {
	return expiresAt != nil && time.Now().After(*expiresAt)
}

func (s *Store) startGC() {
	interval := 100 * time.Millisecond
	if s.config != nil && s.config.GCInterval > 0 {
		interval = s.config.GCInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-ticker.C:
				s.activeExpiry()
			}
		}
	}()
}

func (s *Store) activeExpiry() {
	for i := 0; i < NumShards; i++ {
		shard := s.shards[i]
		for {
			shard.mu.Lock()
			// Collect up to 20 keys that have expiry set
			sampled := 0
			expired := 0
			now := time.Now()
			for key, entry := range shard.data {
				if entry.ExpiresAt != nil {
					sampled++
					if now.After(*entry.ExpiresAt) {
						delete(shard.data, key)
						expired++
					}
				}
				if sampled >= 20 {
					break
				}
			}
			shard.mu.Unlock()

			// If less than 25% expired, move to next shard
			if sampled == 0 || float64(expired)/float64(sampled) < 0.25 {
				break
			}
			// Otherwise repeat this shard immediately
		}
	}
}

// BeginShutdown marks the store as shutting down. From this point on, new
// mutating operations fail with ErrStoreStopped instead of committing memory
// state they could no longer journal; in-flight operations still run to
// completion and their AOF records are flushed by Stop.
func (s *Store) BeginShutdown() {
	s.stopped.Store(true)
}

// Stop signals background goroutines to exit, flushes and closes the AOF
// writer. It is safe to call multiple times.
func (s *Store) Stop() {
	s.stopOnce.Do(func() {
		s.stopped.Store(true)
		close(s.done)
	})
	if s.aof != nil {
		if err := s.aof.Close(); err != nil {
			slog.Error("failed to close aof", "error", err)
		}
	}
}

// SaveRDBBackground launches SaveRDB in a background goroutine.
// If a save is already in progress, the call is ignored.
func (s *Store) SaveRDBBackground() {
	go func() {
		if !s.rdbMu.TryLock() {
			return
		}
		defer s.rdbMu.Unlock()
		if s.config != nil && s.config.RDBPath != "" {
			if err := s.SaveRDB(s.config.RDBPath); err != nil {
				slog.Error("background rdb save failed", "error", err)
			}
		}
	}()
}

// testRewriteHook is used by white-box tests to inject failures at defined
// points of a rewrite. Production code leaves it nil.
var testRewriteHook func(stage string) error

// rewriteTmpPath returns the temp-file path for an AOF rewrite. The PID
// suffix keeps concurrent rewrites of different store instances from
// colliding on the same temp name.
func rewriteTmpPath(aofPath string) string {
	return aofPath + ".tmp." + strconv.Itoa(os.Getpid())
}

// writeSnapshotEntry serializes one in-memory entry into the compacted AOF.
// Every emitted command is prefixed by the entry's KACHTS marker so merges
// after restart stay order-independent.
func writeSnapshotEntry(bw *bufio.Writer, key string, entry *Entry) error {
	writeCmd := func(cmd []string) error {
		if _, err := bw.Write(resp.FormatCommand([]string{"KACHTS", strconv.FormatUint(entry.UpdatedAt, 10)})); err != nil {
			return err
		}
		_, err := bw.Write(resp.FormatCommand(cmd))
		return err
	}

	var isComposite bool

	switch v := entry.Value.(type) {
	case string:
		cmd := []string{"SET", key, v}
		if entry.ExpiresAt != nil {
			cmd = append(cmd, "PXAT", strconv.FormatInt(entry.ExpiresAt.UnixMilli(), 10))
		}
		if err := writeCmd(cmd); err != nil {
			return err
		}
	case int64:
		cmd := []string{"SET", key, strconv.FormatInt(v, 10)}
		if entry.ExpiresAt != nil {
			cmd = append(cmd, "PXAT", strconv.FormatInt(entry.ExpiresAt.UnixMilli(), 10))
		}
		if err := writeCmd(cmd); err != nil {
			return err
		}
	case *Hash:
		isComposite = true
		fields := v.GetFields()
		for field, val := range fields {
			if err := writeCmd([]string{"HSET", key, field, val}); err != nil {
				return err
			}
		}
	case *List:
		isComposite = true
		elements := v.GetElements()
		if len(elements) > 0 {
			if err := writeCmd(append([]string{"RPUSH", key}, elements...)); err != nil {
				return err
			}
		}
	default:
		return nil
	}

	// Hash/list expirations ride a separate PEXPIREAT record; string and
	// integer expirations are embedded in their SET PXAT record.
	if isComposite && entry.ExpiresAt != nil {
		if err := writeCmd([]string{"PEXPIREAT", key, strconv.FormatInt(entry.ExpiresAt.UnixMilli(), 10)}); err != nil {
			return err
		}
	}
	return nil
}

// RewriteAOF compacts the AOF from the current dataset without losing any
// command that arrives while the compaction runs.
//
// Protocol:
//  1. Activate the rewrite gate and a per-record buffer; every subsequent
//     journal append is both written to the old AOF and captured in the
//     buffer with its global AOF sequence number.
//  2. Snapshot each shard under its read lock, recording the AOF sequence at
//     which each shard's snapshot cut over.
//  3. Write the snapshot to a temp file, fsync it, then — under the write
//     gate so no append can be in flight — atomically rename it over the old
//     AOF and reopen the writer.
//  4. Drain buffered records whose sequence is newer than their shard's
//     cut-over sequence into the new AOF.
//
// A failure before the rename leaves the original AOF complete and replayable;
// the temp file is always removed on failure.
func (s *Store) RewriteAOF() error {
	if s.aof == nil {
		return nil
	}

	// Serialize rewrites against each other (mirrors RewriteAOFBackground).
	s.aofMu.Lock()
	defer s.aofMu.Unlock()

	s.bufMu.Lock()
	if s.rewriteActive {
		s.bufMu.Unlock()
		return nil
	}
	s.rewriteActive = true
	s.rewriteBuf = make([]rewriteEntry, 0)
	s.bufMu.Unlock()

	defer func() {
		s.bufMu.Lock()
		s.rewriteActive = false
		s.rewriteBuf = nil
		s.bufMu.Unlock()
	}()

	tmpPath := rewriteTmpPath(s.aof.Filename())
	f, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("failed to create temp AOF file: %w", err)
	}
	bw := bufio.NewWriter(f)

	abort := func(cause error) error {
		f.Close()
		if removeErr := os.Remove(tmpPath); removeErr != nil && !os.IsNotExist(removeErr) {
			slog.Warn("aof rewrite: failed to remove temp file", "path", tmpPath, "error", removeErr)
		}
		return cause
	}

	if testRewriteHook != nil {
		if hookErr := testRewriteHook("tmpCreated"); hookErr != nil {
			return abort(fmt.Errorf("aof rewrite aborted by hook: %w", hookErr))
		}
	}

	// Snapshot cut-over sequence per shard.
	snapshotSeq := make([]uint64, NumShards)
	var writeErr error
	for i, shard := range s.shards {
		shard.mu.RLock()
		// With this shard locked, no mutation of its keys can commit, hence
		// no such command can be appended to either the AOF or the buffer.
		snapshotSeq[i] = s.aof.CurrentSeq()
		for key, entry := range shard.data {
			if isExpired(entry.ExpiresAt) {
				continue
			}
			if writeErr = writeSnapshotEntry(bw, key, entry); writeErr != nil {
				break
			}
		}
		shard.mu.RUnlock()
		if writeErr != nil {
			return abort(fmt.Errorf("failed to write AOF snapshot entry: %w", writeErr))
		}
	}

	if testRewriteHook != nil {
		if hookErr := testRewriteHook("afterSnapshot"); hookErr != nil {
			return abort(fmt.Errorf("aof rewrite aborted by hook: %w", hookErr))
		}
	}

	if err = bw.Flush(); err != nil {
		return abort(fmt.Errorf("failed to flush temp AOF file: %w", err))
	}
	if err = f.Sync(); err != nil {
		return abort(fmt.Errorf("failed to sync temp AOF file: %w", err))
	}
	if err = f.Close(); err != nil {
		return abort(fmt.Errorf("failed to close temp AOF file: %w", err))
	}

	// Cut-over: the write gate waits for every in-flight append to finish.
	s.rewriteMu.Lock()
	defer s.rewriteMu.Unlock()

	// Snapshot the buffered commands while holding the buffer lock; no append
	// can mutate rewriteBuf after this point until we finish the swap.
	s.bufMu.Lock()
	buffered := make([]rewriteEntry, len(s.rewriteBuf))
	copy(buffered, s.rewriteBuf)
	s.bufMu.Unlock()

	if testRewriteHook != nil {
		if hookErr := testRewriteHook("beforeSwap"); hookErr != nil {
			s.bufMu.Lock()
			s.rewriteActive = false
			s.rewriteBuf = nil
			s.bufMu.Unlock()
			if removeErr := os.Remove(tmpPath); removeErr != nil && !os.IsNotExist(removeErr) {
				slog.Warn("aof rewrite: failed to remove temp file", "path", tmpPath, "error", removeErr)
			}
			return fmt.Errorf("aof rewrite aborted by hook: %w", hookErr)
		}
	}

	if err = s.aof.SwapAndReopen(tmpPath); err != nil {
		return fmt.Errorf("aof rewrite swap failed: %w", err)
	}

	// Re-append exactly the commands newer than each shard's snapshot.
	drained := 0
	for _, e := range buffered {
		if e.seq <= snapshotSeq[e.shardIdx] {
			continue
		}
		if _, err = s.aof.LogRaw(s.encodeWithTS(e.cmd, e.ts)); err != nil {
			return fmt.Errorf("failed to drain rewrite buffer: %w", err)
		}
		drained++
	}

	slog.Info("aof rewrite completed", "drained_commands", drained, "path", s.aof.Filename(), "component", "aof")
	return nil
}

// RewriteAOFBackground launches RewriteAOF in a background goroutine.
// If a rewrite is already in progress, the call is ignored.
func (s *Store) RewriteAOFBackground() {
	go func() {
		if !s.aofMu.TryLock() {
			return
		}
		defer s.aofMu.Unlock()
		if err := s.RewriteAOF(); err != nil {
			slog.Error("background aof rewrite failed", "error", err)
		}
	}()
}

// LockAll acquires a write lock on every shard in ascending order.
// It is used internally to provide atomicity for MULTI/EXEC transactions.
func (s *Store) LockAll() {
	for i := 0; i < NumShards; i++ {
		s.shards[i].mu.Lock()
	}
}

// UnlockAll releases the write lock on every shard in descending order.
// It must be paired with a prior LockAll call.
func (s *Store) UnlockAll() {
	for i := NumShards - 1; i >= 0; i-- {
		s.shards[i].mu.Unlock()
	}
}
