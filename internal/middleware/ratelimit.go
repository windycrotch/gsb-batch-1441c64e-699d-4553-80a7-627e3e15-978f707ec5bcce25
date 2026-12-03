// Rate limiting middleware with pluggable backends.
//
// Two backends are supported: an in-process fixed-window limiter (the
// default and the fallback) and a Redis-compatible shared limiter
// (enabled with REDIS_URL). The shared limiter is wrapped in a state
// machine. While Redis answers, it is authoritative for every instance.
// When a request finds Redis unreachable, the whole backend moves once
// to the in-process limiter — not every request deciding for itself —
// and the transition is logged, counted, and probe-scheduled. While
// degraded the fallback still limits: it grants at most that instance's
// share of what the window has left. When a probe reaches Redis again,
// the grants the fallback made are published to the shared bucket as
// additive deltas, so the window's ledger stays continuous: the
// degraded requests are neither dropped from the shared count (which
// let a recovered bucket grant a fresh allowance) nor added twice (which
// made honest callers hit 429 after a flurry).
//
// Every window is aligned to a fixed boundary derived from the wall
// clock (windowStart = truncate(now, window)). Both backends therefore
// operate on the same window id for the same scope. This is what makes
// a mid-window switch continuous: the shared bucket's window is the
// fallback's window, and both key their state by that id.
package middleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

// RateLimitBackend abstracts the rate limiting storage.
type RateLimitBackend interface {
	Allow(key string, rate int, window time.Duration) bool
}

// windowStart is the fixed-window boundary a call at now belongs to.
// Aligning on the Unix epoch (rather than on each caller's first sight
// of a key) means every instance and both backends agree on which
// window is being counted; a switch between them mid-window does not
// restart the allowance.
func windowStart(now time.Time, window time.Duration) time.Time {
	if window <= 0 {
		return now
	}
	w := int64(window)
	return time.Unix(0, now.UnixNano()-now.UnixNano()%w)
}

// ─── In-Memory Backend (default and fallback) ───

type memoryBackend struct {
	mu       sync.Mutex
	visitors map[string]*visitor

	now        func() time.Time
	sweepEvery time.Duration

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

type visitor struct {
	count int
	// windowStart is when the current window opened, and window is the
	// length it was opened with. Both are needed by the sweeper: it
	// must not drop a counter whose window is still running, or the
	// caller silently gets a fresh allowance.
	windowStart time.Time
	window      time.Duration
}

// NewMemoryBackend returns the process-local limiter and starts its
// sweeper. Call Stop (directly, or through StopRateLimitBackend) at
// shutdown so the sweeper goroutine exits.
func NewMemoryBackend() RateLimitBackend {
	return newMemoryBackend(time.Minute, time.Now)
}

// newMemoryBackend is the testable form: the sweep interval and the
// clock are injectable.
func newMemoryBackend(sweepEvery time.Duration, now func() time.Time) *memoryBackend {
	if now == nil {
		now = time.Now
	}
	mb := &memoryBackend{
		visitors:   make(map[string]*visitor),
		now:        now,
		sweepEvery: sweepEvery,
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	if sweepEvery > 0 {
		go mb.sweep()
	} else {
		close(mb.done)
	}
	return mb
}

func (mb *memoryBackend) sweep() {
	ticker := time.NewTicker(mb.sweepEvery)
	defer ticker.Stop()
	defer close(mb.done)
	for {
		select {
		case <-mb.stop:
			return
		case <-ticker.C:
			mb.cleanup()
		}
	}
}

// Stop ends the sweeper goroutine and waits for it to return. It is
// idempotent and safe to call from a shutdown handler racing with the
// ticker.
func (mb *memoryBackend) Stop() {
	mb.stopOnce.Do(func() { close(mb.stop) })
	// done is always closed: immediately when no sweeper was started,
	// and by the sweeper when one was.
	<-mb.done
}

// Stopped reports a channel closed when the sweeper has exited. Tests
// use it to prove the goroutine really terminated.
func (mb *memoryBackend) Stopped() <-chan struct{} { return mb.done }

func (mb *memoryBackend) Allow(key string, rate int, window time.Duration) bool {
	now := mb.now()

	mb.mu.Lock()
	defer mb.mu.Unlock()

	// Fixed window: the counter resets when the window it opened in
	// closes, not when the caller falls silent. Resetting on idle meant
	// a caller who kept sending never rolled over — they stayed locked
	// out until they went quiet for a full window, which for the
	// hour-long OTP budget is an hour of silence from a whole NATed
	// office. windowStart is aligned to the epoch so the same window id
	// is used by the Redis backend for the same key.
	//
	// The map is keyed by (key, window), not key alone: two scopes that
	// happen to share an address but have different window lengths are
	// distinct budgets, and the shorter one must not reset the longer
	// one's counter for the rest of its window.
	mapKey := visitorKey(key, window)
	ws := windowStart(now, window)
	v := mb.visitors[mapKey]
	if v == nil || !v.windowStart.Equal(ws) {
		v = &visitor{count: 0, windowStart: ws, window: window}
		mb.visitors[mapKey] = v
	}

	v.count++
	return v.count <= rate
}

// visitorKey is the in-memory map key for a budget: the limiter key
// plus the window length, so window lengths never collide.
func visitorKey(key string, window time.Duration) string {
	return key + "|" + strconv.FormatInt(int64(window), 10)
}

// cleanup drops counters whose window has closed. It must respect each
// entry's own window: a flat threshold shorter than the window deletes
// live counters, which hands the caller a fresh allowance — a fixed
// 5-minute sweep turned the hour-long OTP budget into "30 sends per
// five idle minutes", roughly ten times what it advertises.
func (mb *memoryBackend) cleanup() {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	now := mb.now()
	for key, v := range mb.visitors {
		// Short windows linger a little so the map is not rebuilt on
		// every sweep; the entry is expired either way, so keeping it
		// costs nothing but a map slot.
		ttl := max(v.window, 5*time.Minute)
		if now.Sub(v.windowStart) > ttl {
			delete(mb.visitors, key)
		}
	}
}

// ─── Redis Backend (optional) ───

// RedisClient is a minimal interface for Redis operations needed by rate limiting.
// Compatible with github.com/redis/go-redis/v9.
type RedisClient interface {
	Eval(ctx context.Context, script string, keys []string, args ...any) RedisResult
}

// RedisResult is the minimal result interface.
type RedisResult interface {
	Int64() (int64, error)
}

type redisBackend struct {
	client RedisClient
	// prefix namespaces keys per install (e.g. "kg:<hash>:rl:") so two
	// deployments sharing one Redis DB do not share rate-limit counters.
	prefix string
}

// rlOpTimeout bounds one Redis rate-limit call. Without it a slow or
// wedged endpoint would stall every limited request behind go-redis'
// multi-second dial/read timeouts before failing over.
const rlOpTimeout = 250 * time.Millisecond

// rateLimitScript is atomic INCR + expire for one window's key. The
// key carries the window id, so a new window is a new key and an
// abandoned key expires on its own. PEXPIREAT is millisecond precision
// so short windows behave the same in tests as the minute/hour ones in
// production.
const rateLimitScript = `
local key = KEYS[1]
local current = redis.call('INCR', key)
if current == 1 then
  redis.call('PEXPIREAT', key, ARGV[1])
end
return current
`

// reconcileScript publishes one instance's fallback grants for a
// window as an *additive* delta to the shared bucket, once. It reads
// the shared count (KEYS[1]) and the per-instance high-water mark
// (KEYS[2]); it adds only the part of mine not already published, so a
// retried or repeated reconcile after a partial failure never counts a
// request twice, and concurrent fallback instances each contribute
// their own grants. The window's shared key already holds the count
// recorded before degradation, so the delta is added to it, not
// folded in as a max.
const reconcileScript = `
local cur = tonumber(redis.call('GET', KEYS[1]) or '0')
local pub = tonumber(redis.call('GET', KEYS[2]) or '0')
local mine = tonumber(ARGV[1])
local add = mine - pub
if add > 0 then
  cur = redis.call('INCRBY', KEYS[1], add)
  if cur == add then
    redis.call('PEXPIRE', KEYS[1], ARGV[2])
  end
  redis.call('SET', KEYS[2], mine)
  redis.call('PEXPIRE', KEYS[2], ARGV[2])
end
return cur
`

// key is the shared bucket for a key in a specific window.
func (rb *redisBackend) key(key string, ws time.Time) string {
	return rb.prefix + "c:" + key + ":" + strconv.FormatInt(ws.UnixNano(), 10)
}

// instanceKey is the per-instance high-water mark companion to the
// shared bucket, used by reconcileScript to make delta publication
// idempotent.
func (rb *redisBackend) instanceKey(key string, ws time.Time, instanceID string) string {
	return rb.prefix + "i:" + instanceID + ":" + key + ":" + strconv.FormatInt(ws.UnixNano(), 10)
}

// allow increments and reports the shared count for the window now
// belongs to. The returned count and window start let the caller cache
// the count for a later degradation and know which window it belongs to.
func (rb *redisBackend) allow(key string, rate int, window time.Duration, now time.Time) (allowed bool, count int64, ws time.Time, err error) {
	ws = windowStart(now, window)
	ctx, cancel := context.WithTimeout(context.Background(), rlOpTimeout)
	defer cancel()
	result := rb.client.Eval(ctx, rateLimitScript, []string{rb.key(key, ws)}, ws.Add(window).UnixMilli())
	count, err = result.Int64()
	if err != nil {
		return false, 0, ws, err
	}
	return count <= int64(rate), count, ws, nil
}

// publishDelta adds this instance's unpublished fallback grants for a
// window to the shared bucket, never twice, and returns the bucket's
// count afterwards.
func (rb *redisBackend) publishDelta(key string, window time.Duration, ws time.Time, mine int64, instanceID string, now time.Time) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), rlOpTimeout)
	defer cancel()
	ttl := msUntil(ws.Add(window), now)
	result := rb.client.Eval(ctx, reconcileScript,
		[]string{rb.key(key, ws), rb.instanceKey(key, ws, instanceID)}, mine, ttl)
	return result.Int64()
}

func msUntil(end, now time.Time) int64 {
	ms := end.Sub(now).Milliseconds()
	if ms < 1 {
		return 1
	}
	return ms
}

// ─── Degraded ledger (shared by in-process instances) ───

// degradedEntry is one key's fallback state for one window: the shared
// count the fallback started from, how many requests it has granted
// since, and how many of those have been published to the shared
// bucket. key is carried so a snapshot can be published without
// re-deriving it.
type degradedEntry struct {
	key       string
	ws        time.Time
	window    time.Duration
	base      int64
	granted   int64
	published int64
}

// degradedStore holds the fallback counters for one install prefix. A
// package-level registry hands every backend with the same prefix the
// same store, so replicas running in the same process share one
// fallback ledger rather than each granting the full budget.
type degradedStore struct {
	mu      sync.Mutex
	entries map[string]*degradedEntry
}

var (
	degradedStoresMu sync.Mutex
	degradedStores   = map[string]*degradedStore{}
)

func storeForPrefix(prefix string) *degradedStore {
	degradedStoresMu.Lock()
	defer degradedStoresMu.Unlock()
	st := degradedStores[prefix]
	if st == nil {
		st = &degradedStore{entries: make(map[string]*degradedEntry)}
		degradedStores[prefix] = st
	}
	return st
}

func dropStore(prefix string, st *degradedStore) {
	degradedStoresMu.Lock()
	defer degradedStoresMu.Unlock()
	if degradedStores[prefix] == st {
		delete(degradedStores, prefix)
	}
}

func entryKey(key string, ws time.Time) string {
	return key + "|" + strconv.FormatInt(ws.UnixNano(), 10)
}

// grant charges one request to the fallback ledger and reports whether
// it fits within share. The shared count the window started from is
// captured the first time a key is seen in a window.
func (st *degradedStore) grant(key string, ws time.Time, window time.Duration, base, share int64) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	k := entryKey(key, ws)
	e := st.entries[k]
	if e == nil || !e.ws.Equal(ws) || e.window != window {
		e = &degradedEntry{key: key, ws: ws, window: window, base: base}
		st.entries[k] = e
	}
	if e.granted >= share {
		return false
	}
	e.granted++
	return true
}

// snapshot returns the open-window entries and their grants.
func (st *degradedStore) snapshot(now time.Time) []degradedEntry {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]degradedEntry, 0, len(st.entries))
	for k, e := range st.entries {
		if !now.Before(e.ws.Add(e.window)) {
			delete(st.entries, k)
			continue
		}
		out = append(out, *e)
	}
	return out
}

// markPublished records that mine grants for a window have reached
// Redis. Only the instance's own bookkeeping is advanced, so a
// concurrent grant made after the snapshot is published next pass.
func (st *degradedStore) markPublished(key string, ws time.Time, mine int64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if e := st.entries[entryKey(key, ws)]; e != nil && mine > e.published {
		e.published = mine
	}
}

// prune drops entries whose window has closed, so the map does not grow
// across windows. Grants from a closed window are dropped rather than
// published: they belong to a window that has ended, and the shared
// bucket for it has expired.
func (st *degradedStore) prune(now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, e := range st.entries {
		if !now.Before(e.ws.Add(e.window)) {
			delete(st.entries, k)
		}
	}
}

// ─── Resilient backend: shared limiter with a convergent fallback ───

type backendMode int32

const (
	modeHealthy backendMode = iota
	modeDegraded
)

// RateLimitState is an observable snapshot of the shared backend's
// state, for /health-style endpoints and for tests.
type RateLimitState struct {
	Mode       string // "healthy" or "degraded"
	Since      time.Time
	LastError  string
	Degraded   bool
	ProbeDueIn time.Duration
}

// ResilientConfig tunes the shared limiter's fallback.
type ResilientConfig struct {
	// Replicas is how many instances run against the same Redis. While
	// degraded each instance grants at most 1/Replicas of what a window
	// has left, so the replicas' combined grants stay within the
	// configured limit without a shared counter. 1 means a single
	// instance (or a deployment that accepts per-instance limiting
	// during an outage).
	Replicas int
	// ProbeInterval is how often, while degraded, one request is allowed
	// to test the shared backend and carry the fallback's grants back.
	ProbeInterval time.Duration
}

// resilientBackend uses Redis for shared, cross-instance limiting and a
// per-process limiter while Redis is unavailable. Degradation and
// recovery are whole-backend state transitions: one caller performs the
// transition, everyone else observes it, and the transition is logged
// and exported as a metric. Requests never decide backend by backend.
type resilientBackend struct {
	redis         *redisBackend
	store         *degradedStore
	replicas      int64
	now           func() time.Time
	probeInterval time.Duration
	logger        *slog.Logger
	instanceID    string

	mode    atomic.Int32
	since   atomic.Int64
	lastErr atomic.Value // string

	// nextProbe is the earliest wall-clock time a degraded backend may
	// probe Redis again. One probe at a time, one transition at a time.
	nextProbe atomic.Int64

	// switchMu serializes the recovery transition against concurrent
	// fallback grants, so no grant lands in the gap between the final
	// published snapshot and the backend becoming healthy again.
	switchMu sync.Mutex

	mu    sync.Mutex
	cache map[string]sharedCount

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// sharedCount is the last count Redis reported for a key in a window.
type sharedCount struct {
	ws     time.Time
	window time.Duration
	count  int64
}

// NewResilientRedisBackend wires a Redis rate limiter that falls back to
// an in-memory limiter on Redis failure. prefix namespaces keys per
// install.
func NewResilientRedisBackend(client RedisClient, prefix string) RateLimitBackend {
	return newResilientBackend(client, prefix, ResilientConfig{}, nil, time.Now, nil)
}

// NewResilientRedisBackendWithConfig is NewResilientRedisBackend with
// the fallback's replica count and probe interval spelled out.
func NewResilientRedisBackendWithConfig(client RedisClient, prefix string, cfg ResilientConfig, logger *slog.Logger) RateLimitBackend {
	return newResilientBackend(client, prefix, cfg, logger, time.Now, nil)
}

func newResilientBackend(client RedisClient, prefix string, cfg ResilientConfig, logger *slog.Logger, now func() time.Time, store *degradedStore) *resilientBackend {
	if now == nil {
		now = time.Now
	}
	replicas := cfg.Replicas
	if replicas <= 0 {
		replicas = 1
	}
	probe := cfg.ProbeInterval
	if probe <= 0 {
		probe = 5 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	if store == nil {
		store = storeForPrefix(prefix)
	}
	r := &resilientBackend{
		redis:         &redisBackend{client: client, prefix: prefix},
		store:         store,
		replicas:      int64(replicas),
		now:           now,
		probeInterval: probe,
		logger:        logger,
		instanceID:    newInstanceID(),
		cache:         make(map[string]sharedCount),
		stop:          make(chan struct{}),
		done:          make(chan struct{}),
	}
	r.lastErr.Store("")
	RateLimitBackendHealthy.Set(1)
	go r.sweep()
	return r
}
func newInstanceID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// sweep prunes stale fallback and cache entries. It exits on Stop, so
// no rate-limit goroutine outlives the process.
func (r *resilientBackend) sweep() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	defer close(r.done)
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			now := r.now()
			r.store.prune(now)
			r.mu.Lock()
			for k, c := range r.cache {
				// A cache entry is only useful for the window it
				// describes. Drop it once that window has closed, using
				// the entry's own window so an hour-long bucket is not
				// pruned early.
				if !now.Before(c.ws.Add(c.window)) {
					delete(r.cache, k)
				}
			}
			r.mu.Unlock()
		}
	}
}

// Stop ends the sweeper goroutine and drops this install's fallback
// ledger. The shared Redis client is closed by its owner.
func (r *resilientBackend) Stop() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
	dropStore(r.storePrefix(), r.store)
}

// storePrefix recovers the prefix the store is registered under.
func (r *resilientBackend) storePrefix() string { return r.redis.prefix }

func (r *resilientBackend) Allow(key string, rate int, window time.Duration) bool {
	now := r.now()
	ws := windowStart(now, window)

	if backendMode(r.mode.Load()) == modeHealthy {
		ok, count, usedWS, err := r.redis.allow(key, rate, window, now)
		if err == nil {
			r.recordShared(key, window, usedWS, count)
			return ok
		}
		r.degrade(err, now)
		// The request that found Redis down is still served, by the
		// fallback, in the same window.
		return r.allowLocal(key, rate, window, ws)
	}

	// Degraded: only the probe slot talks to Redis. Everything else is
	// answered by the fallback, so a still-dead endpoint is not
	// hammered and the state does not flap on every request.
	if r.probeAllowed(now) {
		return r.probe(key, rate, window, now, ws)
	}
	return r.allowLocal(key, rate, window, ws)
}

// probe is the one request-per-interval that returns the backend to the
// shared counter. It holds r.switchMu across the whole transition so a
// concurrent fallback grant either lands before the snapshot is
// published or after the backend is healthy again — never in the gap
// where it would be neither counted by Redis nor published to it.
func (r *resilientBackend) probe(key string, rate int, window time.Duration, now, ws time.Time) bool {
	r.switchMu.Lock()
	defer r.switchMu.Unlock()

	// Publish the grants the fallback made. Holding switchMu means the
	// snapshot cannot gain new grants while it is being sent, so one
	// pass is enough; a delta a retry sends twice is cancelled out by
	// the reconcile script's published mark.
	if err := r.publishAll(now); err != nil {
		r.noteError(err, now)
		return r.grantLocked(key, rate, window, ws)
	}
	// Redis answered: commit the switch, then serve this request from
	// the shared counter.
	r.recover(now)

	ok, count, usedWS, err := r.redis.allow(key, rate, window, now)
	if err == nil {
		r.recordShared(key, window, usedWS, count)
		return ok
	}
	// Redis answered the publishes but not this INCR: stay degraded
	// rather than leave the ledger split. The fallback shares this
	// window with the published count, so it will not over-grant.
	r.degradeUnconditional(err, now)
	return r.grantLocked(key, rate, window, ws)
}

// allowLocal grants one request from the fallback.
func (r *resilientBackend) allowLocal(key string, rate int, window time.Duration, ws time.Time) bool {
	r.switchMu.Lock()
	defer r.switchMu.Unlock()
	return r.grantLocked(key, rate, window, ws)
}

// grantLocked is allowLocal for a caller already holding switchMu: the
// probe's transition and a fallback grant must not interleave, so the
// probe reuses this rather than re-locking. The share is derived from
// the shared count the fallback started from, so a window that already
// spent its budget grants nothing more.
func (r *resilientBackend) grantLocked(key string, rate int, window time.Duration, ws time.Time) bool {
	RateLimitFallbackRequests.Inc()
	// cachedShared gives the first fallback grant after a switch the
	// shared count it inherited, not zero, so the switch grants no extra
	// allowance. Reading it under switchMu means it is not raced by the
	// probe's recordShared.
	base := r.cachedShared(key, ws)
	share := degradedShare(int64(rate), base, r.replicas)
	return r.store.grant(key, ws, window, base, share)
}

// degradedShare is how many more requests this instance may grant in a
// window, given the shared count it started from and the replica count.
// floor((rate-base)/replicas) keeps the replicas' combined grants at or
// below the configured limit. Zero when the window is already spent.
func degradedShare(rate, base, replicas int64) int64 {
	if replicas < 1 {
		replicas = 1
	}
	avail := rate - base
	if avail <= 0 {
		return 0
	}
	return avail / replicas
}

// publishAll sends every unpublished fallback grant for this install to
// the shared bucket as an additive delta, then advances the store's
// published marks so a retry cannot send the same grants twice. Callers
// hold switchMu, so the snapshot is stable for the transition.
func (r *resilientBackend) publishAll(now time.Time) error {
	entries := r.store.snapshot(now)
	for _, e := range entries {
		if e.granted <= e.published {
			continue
		}
		n, err := r.redis.publishDelta(e.key, e.window, e.ws, e.granted, r.instanceID, now)
		if err != nil {
			return err
		}
		r.store.markPublished(e.key, e.ws, e.granted)
		r.recordShared(e.key, e.window, e.ws, n)
	}
	return nil
}

func (r *resilientBackend) recordShared(key string, window time.Duration, ws time.Time, count int64) {
	r.mu.Lock()
	r.cache[key] = sharedCount{ws: ws, window: window, count: count}
	r.mu.Unlock()
}

func (r *resilientBackend) cachedShared(key string, ws time.Time) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.cache[key]; ok && c.ws.Equal(ws) {
		return c.count
	}
	return 0
}

func (r *resilientBackend) probeAllowed(now time.Time) bool {
	next := r.nextProbe.Load()
	if now.UnixNano() < next {
		return false
	}
	return r.nextProbe.CompareAndSwap(next, now.Add(r.probeInterval).UnixNano())
}

func (r *resilientBackend) degrade(err error, now time.Time) {
	if err != nil {
		r.lastErr.Store(err.Error())
	}
	if r.mode.CompareAndSwap(int32(modeHealthy), int32(modeDegraded)) {
		r.enterDegraded(now, err)
	}
}

func (r *resilientBackend) degradeUnconditional(err error, now time.Time) {
	r.mode.Store(int32(modeDegraded))
	r.noteError(err, now)
}

func (r *resilientBackend) enterDegraded(now time.Time, err error) {
	r.since.Store(now.UnixNano())
	r.nextProbe.Store(now.Add(r.probeInterval).UnixNano())
	RateLimitBackendHealthy.Set(0)
	RateLimitBackendTransitions.WithLabelValues("degraded").Inc()
	r.logger.Warn("rate limit backend degraded; serving from in-process counters",
		"error", err, "probe_interval", r.probeInterval, "replicas", r.replicas)
}

func (r *resilientBackend) noteError(err error, now time.Time) {
	if err != nil {
		r.lastErr.Store(err.Error())
	}
	r.nextProbe.Store(now.Add(r.probeInterval).UnixNano())
}

func (r *resilientBackend) recover(now time.Time) {
	if r.mode.CompareAndSwap(int32(modeDegraded), int32(modeHealthy)) {
		prevSince := r.since.Load()
		r.since.Store(now.UnixNano())
		RateLimitBackendHealthy.Set(1)
		RateLimitBackendTransitions.WithLabelValues("healthy").Inc()
		r.logger.Info("rate limit backend recovered; shared counters resumed",
			"degraded_for", now.Sub(time.Unix(0, prevSince)))
	}
}

// State returns an observable snapshot of the backend state.
func (r *resilientBackend) State() RateLimitState {
	state := RateLimitState{Mode: "healthy"}
	if backendMode(r.mode.Load()) == modeDegraded {
		state.Mode = "degraded"
		state.Degraded = true
	}
	if since := r.since.Load(); since != 0 {
		state.Since = time.Unix(0, since)
	}
	if v, ok := r.lastErr.Load().(string); ok {
		state.LastError = v
	}
	probeAt := time.Unix(0, r.nextProbe.Load())
	state.ProbeDueIn = time.Until(probeAt)
	if state.ProbeDueIn < 0 {
		state.ProbeDueIn = 0
	}
	return state
}

// ─── Default backend (package-level) ───

var defaultBackend RateLimitBackend = NewMemoryBackend()

// SetRateLimitBackend sets the global rate limit backend (call once at
// startup). The backend it replaces is stopped if it owns a sweeper, so
// the process does not leave the bootstrap limiter's goroutine running
// behind the one that actually serves requests.
func SetRateLimitBackend(b RateLimitBackend) {
	if prev := defaultBackend; prev != nil && prev != b {
		if s, ok := prev.(interface{ Stop() }); ok {
			s.Stop()
		}
	}
	defaultBackend = b
}

// StopRateLimitBackend stops the default backend's sweeper, if it has
// one. The server calls it during graceful shutdown so no goroutine
// outlives the process.
func StopRateLimitBackend() {
	if s, ok := defaultBackend.(interface{ Stop() }); ok {
		s.Stop()
	}
}

// SharedRateLimitState reports the shared limiter's state when one is
// installed. ok is false for a pure in-memory backend, where there is
// no degradation state to observe.
func SharedRateLimitState() (RateLimitState, bool) {
	if p, ok := defaultBackend.(interface{ State() RateLimitState }); ok {
		return p.State(), true
	}
	return RateLimitState{}, false
}

// ─── Middleware ───

// rateLimited answers 429. Retry-After is the whole window: the backend
// does not say when this caller's count falls back under the limit, and
// a full window always clears it.
func rateLimited(c *gin.Context, window time.Duration) {
	c.Header("Retry-After", strconv.Itoa(max(1, int(window.Seconds()))))
	abortWithError(c, http.StatusTooManyRequests, "RATE_LIMITED", "too many requests, please try again later")
}

// RateLimit creates a rate limiting middleware using the configured backend.
func RateLimit(rate int, window time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.ClientIP()
		if ak, exists := c.Get("api_key"); exists {
			if apiKey, ok := ak.(interface{ GetID() string }); ok {
				key = "apikey:" + apiKey.GetID()
			}
		}

		if !defaultBackend.Allow(key, rate, window) {
			rateLimited(c, window)
			return
		}
		c.Next()
	}
}

// RateLimitByIPScoped is RateLimitByIP with its own counter.
//
// RateLimitByIP buckets on "ip:<addr>" alone, so two of them on one
// route share a single counter and fight over whose rate/window wins.
// A scope gives an endpoint that needs a tighter budget than its group
// — /auth/otp/send, which mails an address the caller chose — a bucket
// of its own instead of eating into the shared one. The scope is also
// part of the key, so a minute-long scope and an hour-long scope never
// share a counter.
func RateLimitByIPScoped(scope string, rate int, window time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !defaultBackend.Allow("ip:"+scope+":"+c.ClientIP(), rate, window) {
			rateLimited(c, window)
			return
		}
		c.Next()
	}
}

// RateLimitByIP creates a rate limiter keyed by IP only.
func RateLimitByIP(rate int, window time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !defaultBackend.Allow("ip:"+c.ClientIP(), rate, window) {
			rateLimited(c, window)
			return
		}
		c.Next()
	}
}
