// Copyright (c) 2014-2019 Ludovic Fauvet
// Licensed under the MIT license

package http

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/etix/mirrorbits/database/interfaces"
	"github.com/etix/mirrorbits/filesystem"
	"github.com/etix/mirrorbits/mirrors"
	"github.com/gomodule/redigo/redis"
)

/*
	Storage layout of the download statistics (unchanged, shared with the
	mirrorstats page, the file stats endpoint and the CLI/RPC queries):

	Total (all files, all mirrors):
	STATS_TOTAL

	List of hashes for a file:
	STATS_FILE							= path -> value		All time
	STATS_FILE_[year]					= path -> value		By year
	STATS_FILE_[year]_[month]			= path -> value		By month
	STATS_FILE_[year]_[month]_[day]		= path -> value		By day

	List of hashes for a mirror:
	STATS_MIRROR						= mirror -> value	All time
	STATS_MIRROR_[year]					= mirror -> value	By year
	STATS_MIRROR_[year]_[month]			= mirror -> value	By month
	STATS_MIRROR_[year]_[month]_[day]	= mirror -> value	By day

	and, for the downloaded bytes, the same layout with the
	STATS_MIRROR_BYTES prefix.

	The dates used in the keys are always UTC, so a download counted just
	before or after a local midnight is consistently attributed to the same
	day as the one displayed by the stats pages.
*/

const (
	// downloadDedupePrefix is the prefix of the keys remembering that a
	// download of a given (client, file, mirror) triple was recently counted.
	downloadDedupePrefix = "DOWNLOADED_"

	// downloadReplayPrefix is the prefix of the per-event idempotency keys
	// used to replay downloads that happened while Redis was unavailable.
	downloadReplayPrefix = "DOWNLOAD_REPLAY_"

	// defaultDownloadFlushInterval is how often pending downloads are
	// replayed while Redis was unavailable.
	defaultDownloadFlushInterval = time.Second

	// defaultPendingDownloadsLimit is the maximum number of downloads kept in
	// memory while Redis is unavailable. The backlog is bounded so that a long
	// outage cannot exhaust the process memory; events beyond the limit are
	// dropped (and reported through Dropped()).
	defaultPendingDownloadsLimit = 4096

	// defaultDownloadSeenLimit bounds the in-memory deduplication map used
	// while Redis is unavailable.
	defaultDownloadSeenLimit = 16384

	// downloadReplayTTL is the lifetime of the per-event idempotency keys.
	// It only needs to outlive the retries of a single event.
	downloadReplayTTL = 5 * time.Minute
)

// countDownloadScript atomically decides whether a download must be counted
// and, when it must, records it in the statistics hashes.
//
// When ARGV[1] (the deduplication window in seconds) is greater than zero:
//   - if the deduplication key already exists, the request is another chunk of
//     an ongoing download; its expiry is refreshed (the window slides with
//     every chunk, like the historical GET/SET implementation) and the
//     counters are left untouched;
//   - otherwise the key is created and the download is counted.
//
// When ARGV[1] is zero, deduplication is disabled: the download is always
// counted and KEYS[1] is simply given a one second expiry.
//
// Keeping the check, the key creation and the increments inside a single Lua
// script makes the whole operation atomic: when a client fires several
// sharded requests concurrently, exactly one of them observes a missing key,
// so the download is counted exactly once.
//
// KEYS: 1 dedupe key, 2..5 file stats (day, month, year, all-time),
// 6..9 mirror stats (day, month, year, all-time), 10..13 mirror bytes stats
// (day, month, year, all-time), 14 global total.
// ARGV: 1 dedupe window (s), 2 file path, 3 mirror ID, 4 file size.
const countDownloadScript = `
local ttl = tonumber(ARGV[1])
if ttl > 0 then
	if redis.call('EXISTS', KEYS[1]) == 1 then
		redis.call('EXPIRE', KEYS[1], ttl)
		return 0
	end
	redis.call('SET', KEYS[1], '1', 'EX', ttl)
end
for i = 2, 5 do
	redis.call('HINCRBY', KEYS[i], ARGV[2], 1)
end
for i = 6, 9 do
	redis.call('HINCRBY', KEYS[i], ARGV[3], 1)
end
for i = 10, 13 do
	redis.call('HINCRBY', KEYS[i], ARGV[3], ARGV[4])
end
redis.call('INCRBY', KEYS[14], 1)
return 1
`

// replayDownloadScript counts a download that happened while Redis was
// unavailable.
//
// KEYS[1] is a per-event idempotency key. It is claimed with SET NX: if it
// already exists, a previous attempt of the same event was already counted
// (for instance a retry after a lost reply) and nothing is incremented. This
// is what guarantees that backfilling never counts a download twice, while
// still counting distinct events (which have distinct keys) separately.
//
// When ARGV[2] (the remaining part of the original deduplication window in
// seconds) is greater than zero, KEYS[2] (the regular deduplication key) is
// also set, so a live chunk arriving right after the recovery is not counted
// again. If KEYS[2] already exists, a live request already accounted for the
// download: the replay only refreshes the window and does not increment.
//
// KEYS: 1 replay key, 2 dedupe key, 3..6 file stats, 7..10 mirror stats,
// 11..14 mirror bytes stats, 15 global total.
// ARGV: 1 replay key TTL (s), 2 dedupe window (s), 3 file path, 4 mirror ID,
// 5 file size.
const replayDownloadScript = `
if not redis.call('SET', KEYS[1], '1', 'NX', 'EX', tonumber(ARGV[1])) then
	return 0
end
local ttl = tonumber(ARGV[2])
if ttl > 0 then
	if redis.call('EXISTS', KEYS[2]) == 1 then
		redis.call('EXPIRE', KEYS[2], ttl)
		return 0
	end
	redis.call('SET', KEYS[2], '1', 'EX', ttl)
end
for i = 3, 6 do
	redis.call('HINCRBY', KEYS[i], ARGV[3], 1)
end
for i = 7, 10 do
	redis.call('HINCRBY', KEYS[i], ARGV[4], 1)
end
for i = 11, 14 do
	redis.call('HINCRBY', KEYS[i], ARGV[4], ARGV[5])
end
redis.call('INCRBY', KEYS[15], 1)
return 1
`

var (
	// errStoreUnavailable is returned by a downloadStore when the underlying
	// storage (Redis) is unreachable or not ready yet.
	errStoreUnavailable = errors.New("download counter: store unavailable")
)

// downloadEvent describes a single download that must be accounted for.
type downloadEvent struct {
	// key is the deduplication key of the download.
	key string
	// replayKey is only set for downloads that happened while the store was
	// unavailable. It makes their replay idempotent.
	replayKey string
	mirror    mirrors.Mirror
	file      filesystem.FileInfo
	at        time.Time
	// ttl is the deduplication window. Zero means deduplication is disabled.
	ttl time.Duration
}

// downloadStore is the storage abstraction used by the download counter.
// The production implementation is backed by the Redis connection shared
// with the rest of the application; tests can provide an in-memory
// implementation that can be switched to a failure state.
type downloadStore interface {
	// Count atomically records the download when it must be counted and
	// returns true; it returns false when the download was deduplicated.
	Count(event downloadEvent) (counted bool, err error)
}

// redisDownloadStore implements downloadStore on top of the application
// Redis connection.
type redisDownloadStore struct {
	r interfaces.Redis
}

// statsKeys returns the statistics keys of the file and mirror statistics
// buckets (day, month, year, all-time) for the UTC day of t.
func statsKeys(t time.Time) (file []interface{}, mirror []interface{}, bytes []interface{}) {
	date := t.UTC().Format("2006_01_02")

	file = []interface{}{
		"STATS_FILE_" + date,
		"STATS_FILE_" + date[:7],
		"STATS_FILE_" + date[:4],
		"STATS_FILE",
	}
	mirror = []interface{}{
		"STATS_MIRROR_" + date,
		"STATS_MIRROR_" + date[:7],
		"STATS_MIRROR_" + date[:4],
		"STATS_MIRROR",
	}
	bytes = []interface{}{
		"STATS_MIRROR_BYTES_" + date,
		"STATS_MIRROR_BYTES_" + date[:7],
		"STATS_MIRROR_BYTES_" + date[:4],
		"STATS_MIRROR_BYTES",
	}
	return
}

func seconds(ttl time.Duration) int64 {
	s := int64(ttl / time.Second)
	if s < 0 {
		return 0
	}
	return s
}

func (s redisDownloadStore) Count(event downloadEvent) (bool, error) {
	if s.r == nil {
		return false, errStoreUnavailable
	}

	conn := s.r.Get()
	defer conn.Close()

	if err := conn.Err(); err != nil {
		return false, errStoreUnavailable
	}

	fileKeys, mirrorKeys, bytesKeys := statsKeys(event.at)

	if event.replayKey != "" {
		keys := make([]interface{}, 0, 15)
		keys = append(keys, event.replayKey, event.key)
		keys = append(keys, fileKeys...)
		keys = append(keys, mirrorKeys...)
		keys = append(keys, bytesKeys...)
		keys = append(keys, "STATS_TOTAL")

		args := make([]interface{}, 0, 5+len(keys)+5)
		args = append(args, replayDownloadScript, len(keys))
		args = append(args, keys...)
		args = append(args,
			seconds(downloadReplayTTL),
			seconds(event.ttl),
			event.file.Path,
			event.mirror.ID,
			event.file.Size,
		)

		counted, err := redis.Int(conn.Do("EVAL", args...))
		if err != nil {
			return false, err
		}
		return counted == 1, nil
	}

	keys := make([]interface{}, 0, 14)
	keys = append(keys, event.key)
	keys = append(keys, fileKeys...)
	keys = append(keys, mirrorKeys...)
	keys = append(keys, bytesKeys...)
	keys = append(keys, "STATS_TOTAL")

	args := make([]interface{}, 0, 4+len(keys)+4)
	args = append(args, countDownloadScript, len(keys))
	args = append(args, keys...)
	args = append(args,
		seconds(event.ttl),
		event.file.Path,
		event.mirror.ID,
		event.file.Size,
	)

	counted, err := redis.Int(conn.Do("EVAL", args...))
	if err != nil {
		return false, err
	}
	return counted == 1, nil
}

// isRetryableStoreError reports whether an error means that the store is
// temporarily unavailable (in which case the download should be queued and
// retried later) rather than a permanent error (in which case retrying would
// never succeed and the event must be dropped).
func isRetryableStoreError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errStoreUnavailable) {
		return true
	}
	var redisErr redis.Error
	if errors.As(err, &redisErr) {
		msg := redisErr.Error()
		// LOADING (a dataset is being loaded in memory) and BUSY (a script is
		// running) are transient. Other server-side errors (WRONGTYPE, ...)
		// will not go away by themselves.
		return strings.HasPrefix(msg, "LOADING") || strings.HasPrefix(msg, "BUSY")
	}
	return true
}

// pendingDownload is a download that happened while the store was unavailable
// and that must be replayed once it comes back.
type pendingDownload struct {
	event downloadEvent
}

// DownloadCounter counts downloads while making sure that ranged (ie.
// sharded) requests coming from the same client for the same file and the
// same mirror are counted only once per deduplication window.
//
// When the store is unavailable the decision cannot be made safely in the
// database, so the download is deduplicated in memory and queued. A
// background loop replays the queue when the store comes back. The queue is
// bounded and its auxiliary structures are purged as their windows expire, so
// a long outage cannot grow the memory usage indefinitely.
type DownloadCounter struct {
	store downloadStore
	now   func() time.Time
	seq   uint64

	flushInterval time.Duration
	pendingLimit  int
	seenLimit     int

	mu      sync.Mutex
	seen    map[string]time.Time // in-memory windows while the store is down
	seenSeq []string
	queue   []*pendingDownload
	head    int
	dropped uint64

	flushMu sync.Mutex

	kick     chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewDownloadCounter returns a DownloadCounter using the application Redis
// connection.
func NewDownloadCounter(r interfaces.Redis) *DownloadCounter {
	return newDownloadCounter(redisDownloadStore{r: r}, time.Now,
		defaultDownloadFlushInterval, defaultPendingDownloadsLimit, defaultDownloadSeenLimit)
}

func newDownloadCounter(store downloadStore, now func() time.Time,
	flushInterval time.Duration, pendingLimit, seenLimit int) *DownloadCounter {

	if flushInterval <= 0 {
		flushInterval = defaultDownloadFlushInterval
	}
	if pendingLimit < 1 {
		pendingLimit = 1
	}
	if seenLimit < 1 {
		seenLimit = 1
	}

	c := &DownloadCounter{
		store:         store,
		now:           now,
		flushInterval: flushInterval,
		pendingLimit:  pendingLimit,
		seenLimit:     seenLimit,
		seen:          make(map[string]time.Time),
		kick:          make(chan struct{}, 1),
		stop:          make(chan struct{}),
	}

	c.wg.Add(1)
	go c.run()

	return c
}

// CountDownload records a download of fileinfo from clientKey, redirected to
// mirror m. clientKey identifies the client (typically the (IP, User-Agent)
// couple) and window is the deduplication window: ranged requests belonging
// to the same download and happening within that window are counted only
// once. A window of zero disables deduplication, in which case every call is
// counted.
//
// The deduplication key embeds the identity of the file content (size,
// modtime and hashes) and the identity of the selected mirror. When a file is
// replaced by a new version or when the selection picks another mirror, a
// fresh key is used and the new download is counted again.
//
// It returns true when the download was accepted (counted immediately or
// queued for a later replay).
func (c *DownloadCounter) CountDownload(m mirrors.Mirror, fileinfo filesystem.FileInfo, clientKey string, window time.Duration) bool {
	now := c.now()

	ttl := window
	if ttl < 0 {
		ttl = 0
	}

	key := downloadDedupeKey(clientKey, m, fileinfo)
	if ttl == 0 {
		// Deduplication is disabled: every call is a distinct download, so
		// each gets its own key. The key still expires (it is created with a
		// one second TTL) but never blocks another download.
		key += "/" + strconv.FormatUint(atomic.AddUint64(&c.seq, 1), 10)
	}

	event := downloadEvent{
		key:    key,
		mirror: m,
		file:   fileinfo,
		at:     now,
		ttl:    ttl,
	}

	counted, err := c.store.Count(event)
	if err == nil {
		if c.pendingLen() > 0 {
			// The store is reachable again: give the pending queue a chance
			// to be replayed without waiting for the next ticker.
			c.kickFlush()
		}
		return counted
	}

	if !isRetryableStoreError(err) {
		// The store rejected the command for a permanent reason (for
		// instance a corrupted statistics key). Retrying would never help.
		log.Errorf("Download counter: could not count download: %s", err.Error())
		return false
	}

	// The store is unreachable or still loading. Deduplicate in memory for
	// the duration of the outage and remember the download so it can be
	// replayed once the store is back.
	return c.deferDownload(event)
}

// deferDownload handles a download that could not be checked against the
// store.
func (c *DownloadCounter) deferDownload(event downloadEvent) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	c.purgeSeenLocked(now)

	if expires, ok := c.seen[event.key]; ok && expires.After(now) {
		// Same client, same file, same mirror within the deduplication
		// window: this is another chunk of the same download. Refresh the
		// window like the Redis path would do.
		c.seen[event.key] = now.Add(event.ttl)
		return false
	}

	c.seen[event.key] = now.Add(event.ttl)
	c.seenSeq = append(c.seenSeq, event.key)
	c.trimSeenLocked()

	if len(c.queue)-c.head >= c.pendingLimit {
		c.dropped++
		if c.dropped == 1 || c.dropped%1000 == 0 {
			log.Warningf("Download counter: backlog full, dropping download (%d dropped so far)", c.dropped)
		}
		return false
	}

	event.replayKey = downloadReplayPrefix + event.key[len(downloadDedupePrefix):] +
		"/" + strconv.FormatUint(atomic.AddUint64(&c.seq, 1), 10)
	c.queue = append(c.queue, &pendingDownload{event: event})
	return true
}

// FlushPending replays the downloads that happened while the store was
// unavailable. It stops at the first retryable error and keeps the remaining
// events for the next attempt. Events that cannot be counted for a permanent
// reason are dropped (and logged) so that a single poisoned event cannot block
// the whole backlog.
func (c *DownloadCounter) FlushPending() {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()

	c.mu.Lock()
	c.purgeSeenLocked(c.now())
	c.mu.Unlock()

	for {
		c.mu.Lock()
		if c.head >= len(c.queue) {
			c.queue = nil
			c.head = 0
			c.mu.Unlock()
			return
		}
		event := c.queue[c.head].event
		c.mu.Unlock()

		// Only refresh the live deduplication window if it is still
		// active; a download replayed after the end of its window must not
		// hide a later, legitimate download.
		claim := event
		if remaining := event.at.Add(event.ttl).Sub(c.now()); remaining > 0 {
			claim.ttl = remaining
		} else {
			claim.ttl = 0
		}

		if _, err := c.store.Count(claim); err != nil {
			if isRetryableStoreError(err) {
				// The store is still unavailable; keep the event for the
				// next round.
				return
			}
			log.Errorf("Download counter: dropping unreplayable download: %s", err.Error())
		}

		c.mu.Lock()
		c.head++
		if c.head >= 64 && c.head*2 >= len(c.queue) {
			remaining := copy(c.queue, c.queue[c.head:])
			c.queue = c.queue[:remaining]
			c.head = 0
		}
		c.mu.Unlock()
	}
}

// Terminate stops the replay loop and makes a final attempt to flush the
// pending downloads.
func (c *DownloadCounter) Terminate() {
	c.stopOnce.Do(func() {
		close(c.stop)
	})
	c.wg.Wait()
}

// Pending returns the number of downloads waiting to be replayed.
func (c *DownloadCounter) Pending() int {
	return c.pendingLen()
}

func (c *DownloadCounter) pendingLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queue) - c.head
}

// Dropped returns the number of downloads that could not be queued because
// the backlog was full.
func (c *DownloadCounter) Dropped() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropped
}

func (c *DownloadCounter) run() {
	defer c.wg.Done()

	ticker := time.NewTicker(c.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stop:
			c.FlushPending()
			return
		case <-ticker.C:
			c.FlushPending()
		case <-c.kick:
			c.FlushPending()
		}
	}
}

func (c *DownloadCounter) kickFlush() {
	select {
	case c.kick <- struct{}{}:
	default:
		// A flush is already scheduled.
	}
}

func (c *DownloadCounter) purgeSeenLocked(now time.Time) {
	for len(c.seenSeq) > 0 {
		key := c.seenSeq[0]
		expires, ok := c.seen[key]
		if ok && expires.After(now) {
			break
		}
		c.seenSeq = c.seenSeq[1:]
		delete(c.seen, key)
	}
	if len(c.seenSeq) == 0 {
		c.seenSeq = nil
	}
}

func (c *DownloadCounter) trimSeenLocked() {
	for len(c.seen) > c.seenLimit && len(c.seenSeq) > 0 {
		key := c.seenSeq[0]
		c.seenSeq = c.seenSeq[1:]
		delete(c.seen, key)
	}
}

// downloadDedupeKey builds the deduplication key of a download. Beside the
// client identity and the file path, it includes the content identity of the
// file (size, modtime and hashes) and the identity of the selected mirror.
// This means that when a file is replaced by a new version, or when the
// selection picks another mirror, a fresh key is used and the first chunk of
// the new download is counted again.
func downloadDedupeKey(clientKey string, m mirrors.Mirror, fileinfo filesystem.FileInfo) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "client:%s\n", clientKey)
	fmt.Fprintf(hash, "file:%s\n", fileinfo.Path)
	fmt.Fprintf(hash, "size:%d\n", fileinfo.Size)
	fmt.Fprintf(hash, "modtime:%d\n", fileinfo.ModTime.UnixNano())
	fmt.Fprintf(hash, "sha1:%s\n", fileinfo.Sha1)
	fmt.Fprintf(hash, "sha256:%s\n", fileinfo.Sha256)
	fmt.Fprintf(hash, "md5:%s\n", fileinfo.Md5)
	fmt.Fprintf(hash, "mirror:%d\n", m.ID)
	fmt.Fprintf(hash, "mirror-url:%s\n", m.HttpURL)
	return downloadDedupePrefix + hex.EncodeToString(hash.Sum(nil))
}
