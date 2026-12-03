package middleware

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ─── Deterministic clock ───

// fakeClock is a manually advanced clock, so window-boundary tests do
// not sleep. It is safe for concurrent use.
type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock(at time.Time) *fakeClock { return &fakeClock{cur: at} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.cur = t
	c.mu.Unlock()
}

// ─── Redis double ───

// fakeRedis is a local stand-in for the shared backend. It implements
// the two scripts the limiter sends (INCR+expire and the additive
// reconcile) and nothing else. down makes every Eval fail, which is how
// tests drive degradation. No network is involved.
type fakeRedis struct {
	mu      sync.Mutex
	data    map[string]int64 // counter keys
	expires map[string]int64 // ms deadline per counter key
	pub     map[string]int64 // published high-water mark per instance key

	down atomic.Bool
	// evals counts successful calls, failures counts calls served while
	// down, so a test can assert both that the fallback kept limiting
	// and that it did not hammer a dead endpoint on every request.
	evals    atomic.Int64
	failures atomic.Int64
}

func newFakeRedis() *fakeRedis {
	return &fakeRedis{
		data:    make(map[string]int64),
		expires: make(map[string]int64),
		pub:     make(map[string]int64),
	}
}

func (f *fakeRedis) SetDown(down bool) { f.down.Store(down) }

type fakeResult struct {
	v   int64
	err error
}

func (r fakeResult) Int64() (int64, error) { return r.v, r.err }

func (f *fakeRedis) Eval(_ context.Context, script string, keys []string, args ...any) RedisResult {
	if f.down.Load() {
		f.failures.Add(1)
		return fakeResult{err: errors.New("connection refused")}
	}
	f.evals.Add(1)

	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case len(keys) == 1 && script == rateLimitScript: // INCR + expire
		key := keys[0]
		death, _ := args[0].(int64)
		f.data[key]++
		if f.data[key] == 1 {
			f.expires[key] = death
		}
		return fakeResult{v: f.data[key]}
	case len(keys) == 2 && script == reconcileScript: // additive delta
		counter, pubKey := keys[0], keys[1]
		mine, _ := args[0].(int64)
		death, _ := args[1].(int64)
		cur := f.data[counter]
		published := f.pub[pubKey]
		if add := mine - published; add > 0 {
			cur += add
			f.data[counter] = cur
			if f.data[counter] == add {
				f.expires[counter] = death
			}
			f.pub[pubKey] = mine
		}
		return fakeResult{v: cur}
	default:
		return fakeResult{err: errors.New("unexpected script")}
	}
}

// count is the shared count for a key in a window, for assertions.
func (f *fakeRedis) count(prefix, key string, ws time.Time) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.data[keyOf(prefix, key, ws)]
}

// keyOf mirrors redisBackend.key for the given prefix.
func keyOf(prefix, key string, ws time.Time) string {
	return prefix + "c:" + key + ":" + strconv.FormatInt(ws.UnixNano(), 10)
}

// ─── Helpers ───

// allowN sends n requests to b for key/rate/window and returns how many
// were allowed.
func allowN(b RateLimitBackend, key string, rate int, window time.Duration, n int) int {
	allowed := 0
	for range n {
		if b.Allow(key, rate, window) {
			allowed++
		}
	}
	return allowed
}

func mustMemory(t *testing.T) *memoryBackend {
	t.Helper()
	mb := NewMemoryBackend().(*memoryBackend)
	t.Cleanup(mb.Stop)
	return mb
}
