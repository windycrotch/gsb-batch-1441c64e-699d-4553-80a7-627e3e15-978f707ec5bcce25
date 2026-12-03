package middleware

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// discardLogger silences the transition log lines in tests.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestResilient builds a shared limiter on the local Redis double,
// with a fake clock and the given replica count. The store key is
// unique per test so parallel tests never share fallback counters.
func newTestResilient(t *testing.T, redis *fakeRedis, clock *fakeClock, replicas int) *resilientBackend {
	t.Helper()
	prefix := "rl:" + t.Name() + ":"
	r := newResilientBackend(fakeRedisClient{redis}, prefix, ResilientConfig{
		Replicas:      replicas,
		ProbeInterval: 10 * time.Second,
	}, discardLogger(), clock.Now, nil)
	t.Cleanup(r.Stop)
	return r
}

// fakeRedisClient adapts *fakeRedis to the RedisClient interface.
type fakeRedisClient struct{ r *fakeRedis }

func (c fakeRedisClient) Eval(ctx context.Context, script string, keys []string, args ...any) RedisResult {
	return c.r.Eval(ctx, script, keys, args...)
}

// A healthy backend grants exactly the configured limit per window and
// answers 429 past it — the baseline, unchanged by the rewrite.
func TestResilientHealthyLimitsPerWindow(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)

	window := time.Minute
	if got := allowN(r, "ip:auth:1.2.3.4", 3, window, 5); got != 3 {
		t.Fatalf("healthy backend allowed %d of 5, want 3", got)
	}
	if state := r.State(); state.Degraded {
		t.Fatalf("backend must be healthy after successful calls: %+v", state)
	}
}

// Redis down: requests are still limited by the fallback, not all let
// through. This is the "degrade, do not fail open" requirement.
func TestResilientDegradesAndStillLimits(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)
	redis.SetDown(true)

	window := time.Minute
	// The first request trips the transition; all of them are served
	// by the fallback and capped at the limit.
	if got := allowN(r, "ip:auth:1.2.3.4", 3, window, 6); got != 3 {
		t.Fatalf("degraded backend allowed %d of 6, want 3", got)
	}
	state := r.State()
	if !state.Degraded || state.Mode != "degraded" {
		t.Fatalf("backend should be degraded: %+v", state)
	}
	if state.LastError == "" {
		t.Fatal("degraded state should carry the backend error for observability")
	}
}

// Once degraded, the fallback is not a per-request probe: of many
// requests the bulk never reach Redis, only the occasional probe does.
func TestResilientDoesNotHammerDeadBackend(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)
	redis.SetDown(true)

	// Degrade on the first call.
	r.Allow("ip:auth:1.2.3.4", 100, time.Minute)
	if redis.failures.Load() != 1 {
		t.Fatalf("first request should reach the dead backend once, got %d", redis.failures.Load())
	}

	// A burst inside the probe interval must not retry the backend.
	for range 50 {
		r.Allow("ip:auth:1.2.3.4", 100, time.Minute)
	}
	if n := redis.failures.Load(); n != 1 {
		t.Fatalf("backend was hit %d times while degraded; the fallback should not probe per request", n)
	}
}

// Recovery must count each request exactly once. A caller spends part
// of the budget on the shared bucket, part on the fallback, and after
// recovery can spend only the genuine remainder — no fresh allowance
// (the double count would 429 honest users early), and no extra quota.
func TestResilientRecoveryCarriesFallbackGrants(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)

	window := time.Minute
	const limit = 10
	const healthyGranted = 3
	const fallbackGranted = 4

	// Healthy first: three grants live in the shared bucket.
	if got := allowN(r, "k", limit, window, healthyGranted); got != healthyGranted {
		t.Fatalf("healthy grants = %d, want %d", got, healthyGranted)
	}

	// Redis drops. The fallback inherits the shared count, so at most
	// limit-healthyGranted remain, and we spend four of them.
	redis.SetDown(true)
	if got := allowN(r, "k", limit, window, fallbackGranted); got != fallbackGranted {
		t.Fatalf("fallback granted %d, want %d", got, fallbackGranted)
	}

	// Redis returns. Advance past the probe interval so the next
	// request is the transition probe, not another fallback grant.
	clock.Advance(31 * time.Second)
	redis.SetDown(false)

	// From here every grant is counted once. The window has
	// limit - (healthyGranted + fallbackGranted) = 3 left, so the
	// probe plus two more succeed and the fourth is refused. A
	// double-count would refuse all three.
	postRecovery := allowN(r, "k", limit, window, 4)
	if postRecovery != 3 {
		t.Fatalf("post-recovery granted %d, want 3 (remaining budget); a double count or extra quota changes this", postRecovery)
	}
	if state := r.State(); state.Degraded {
		t.Fatalf("backend should be healthy after a successful probe: %+v", state)
	}

	// The shared bucket's ledger equals every attempt made in the
	// window, counted exactly once. A fallback grant dropped on recovery
	// would leave the ledger short; a fallback grant re-added would leave
	// it long. (A denied attempt still increments the fixed-window
	// counter, so the ledger counts attempts, not grants.)
	ws := windowStart(clock.Now(), window)
	const attempts = healthyGranted + fallbackGranted + 4 // 3 + 4 + 4
	if got := redis.count(r.storePrefix(), "k", ws); got != attempts {
		t.Fatalf("shared ledger = %d, want %d (every attempt counted once across the switch)",
			got, attempts)
	}
}

// A window spent while degraded grants nothing after recovery. This is
// the second direction of the same invariant: the fallback's grants
// reach the shared bucket, so an exhausted window stays exhausted.
func TestResilientRecoveryDoesNotResetExhaustedWindow(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)
	const limit = 3
	window := time.Minute

	redis.SetDown(true)
	// Spend the whole budget in the fallback.
	if got := allowN(r, "k", limit, window, 5); got != limit {
		t.Fatalf("fallback granted %d, want %d", got, limit)
	}

	clock.Advance(31 * time.Second)
	redis.SetDown(false)

	// Probe + serve: must remain limited.
	if r.Allow("k", limit, window) {
		t.Fatal("after recovery the exhausted window granted more requests")
	}
	if got := allowN(r, "k", limit, window, 10); got != 0 {
		t.Fatalf("recovered exhausted window granted %d, want 0", got)
	}
}

// Two scopes with different window lengths are independent, and one
// exhausting does not touch the other's remaining budget.
func TestResilientScopesIndependent(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)

	minuteKey := "ip:auth:1.2.3.4"
	hourKey := "ip:otp_send:1.2.3.4"

	if got := allowN(r, minuteKey, 3, time.Minute, 5); got != 3 {
		t.Fatalf("minute scope grants = %d, want 3", got)
	}
	// The hour scope is untouched and still has its full budget.
	if got := allowN(r, hourKey, 3, time.Hour, 5); got != 3 {
		t.Fatalf("hour scope grants = %d, want 3", got)
	}
}

// A degraded window, once the clock crosses the boundary, opens a new
// window in both backends. The fallback does not carry the old grants
// into the new window, and the shared bucket's new key starts fresh.
func TestResilientWindowRollsOverAcrossDegradation(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)
	const limit = 2
	window := time.Minute

	redis.SetDown(true)
	if got := allowN(r, "k", limit, window, 3); got != limit {
		t.Fatalf("fallback granted %d, want %d", got, limit)
	}
	// Next window: the fallback's grant count for the old key must not
	// leak, and the fallback still limits.
	clock.Advance(window)
	if got := allowN(r, "k", limit, window, 3); got != limit {
		t.Fatalf("next window granted %d, want %d", got, limit)
	}
}

// Recovery across a window boundary must not publish the old window's
// grants into the new window's shared bucket. The old window's key has
// expired; the new window starts from its own count.
func TestResilientRecoveryAcrossWindowBoundary(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)
	const limit = 4
	window := time.Minute

	// Spend the old window's budget while degraded.
	redis.SetDown(true)
	if got := allowN(r, "k", limit, window, 6); got != limit {
		t.Fatalf("old window fallback granted %d, want %d", got, limit)
	}

	// Cross the boundary, then let Redis return so the next request
	// probes. The old window's grants belong to an expired key and must
	// not land in the new window.
	clock.Advance(window + 31*time.Second)
	redis.SetDown(false)

	newWS := windowStart(clock.Now(), window)
	const newAttempts = limit + 2
	if got := allowN(r, "k", limit, window, newAttempts); got != limit {
		t.Fatalf("new window granted %d, want its own limit %d", got, limit)
	}
	// The new window's shared bucket holds exactly the new window's
	// attempts. A leak of the old window's four grants would add four
	// more; the fixed-window counter counts every attempt, denied ones
	// included, so the honest total is newAttempts.
	if c := redis.count(r.storePrefix(), "k", newWS); c != newAttempts {
		t.Fatalf("new window's shared bucket holds %d, want %d (old-window grants must not be carried over)", c, newAttempts)
	}
}

// Two replicas behind one Redis: while both are healthy the shared
// bucket bounds them to the configured limit. This is the baseline the
// degradation must not worsen.
func TestResilientMultiInstanceSharedBudget(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	const limit = 6
	prefix := "rl:multi:" + t.Name() + ":"

	a := newTestResilientWithPrefix(t, redis, clock, 1, prefix)
	b := newTestResilientWithPrefix(t, redis, clock, 1, prefix)

	// Both healthy, hammering the same key: the shared bucket enforces
	// the limit across them.
	allowed := allowN(a, "k", limit, time.Minute, 8) + allowN(b, "k", limit, time.Minute, 8)
	if allowed != limit {
		t.Fatalf("two healthy replicas granted %d, want %d", allowed, limit)
	}
}

// Two replicas degrade together (the same Redis is down for both). With
// Replicas=2 each grants at most half the remaining budget, so the
// pair's combined grants stay within the limit rather than doubling it.
func TestResilientDegradedReplicasShareBudget(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	const limit = 10
	prefix := "rl:degraded:" + t.Name() + ":"

	a := newTestResilientWithPrefix(t, redis, clock, 2, prefix)
	b := newTestResilientWithPrefix(t, redis, clock, 2, prefix)
	redis.SetDown(true)

	// Each replica may grant (limit/2) = 5. Their total must be at most
	// the limit, not the 2× a per-instance budget would allow.
	allowed := allowN(a, "k", limit, time.Minute, 8) + allowN(b, "k", limit, time.Minute, 8)
	if allowed > limit {
		t.Fatalf("two degraded replicas granted %d, want at most %d", allowed, limit)
	}
}

func newTestResilientWithPrefix(t *testing.T, redis *fakeRedis, clock *fakeClock, replicas int, prefix string) *resilientBackend {
	t.Helper()
	r := newResilientBackend(fakeRedisClient{redis}, prefix, ResilientConfig{
		Replicas:      replicas,
		ProbeInterval: 10 * time.Second,
	}, discardLogger(), clock.Now, nil)
	t.Cleanup(r.Stop)
	return r
}

// Through the real middleware, a degraded backend still answers 429
// with Retry-After past the limit: the degradation must not turn into
// "let everything through".
func TestResilientDegradedMiddlewareStillReturns429(t *testing.T) {
	gin.SetMode(gin.TestMode)
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)
	redis.SetDown(true)

	// Route the package default at this backend for the test.
	prev := defaultBackend
	SetRateLimitBackend(r)
	t.Cleanup(func() { SetRateLimitBackend(prev) })

	eng := gin.New()
	eng.GET("/x", RateLimitByIPScoped("otp", 2, time.Hour), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	codes := make([]int, 0, 5)
	for range 5 {
		w := httptest.NewRecorder()
		eng.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
		codes = append(codes, w.Code)
		if w.Code == http.StatusTooManyRequests {
			if ra := w.Header().Get("Retry-After"); ra != "3600" {
				t.Fatalf("429 Retry-After = %q, want 3600 for the hourly window", ra)
			}
		}
	}
	allowed, denied := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			allowed++
		case http.StatusTooManyRequests:
			denied++
		}
	}
	if allowed != 2 || denied != 3 {
		t.Fatalf("degraded middleware: %d allowed / %d denied, want 2 / 3", allowed, denied)
	}
}

// Concurrent requests during a switch never grant more than the limit.
// Workers hammer the fallback while another goroutine flips Redis back
// up and a request performs the transition probe.
func TestResilientConcurrentSwitchStaysBounded(t *testing.T) {
	redis := newFakeRedis()
	clock := newFakeClock(time.Unix(0, 0))
	r := newTestResilient(t, redis, clock, 1)

	const limit = 40
	window := time.Minute

	// Healthy phase: spend ten.
	healthyGranted := allowN(r, "k", limit, window, 10)

	// Degrade.
	redis.SetDown(true)
	r.Allow("k", limit, window) // trip the transition
	// That trip request may itself have been granted by the fallback.

	clock.Advance(31 * time.Second) // past the probe interval

	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if r.Allow("k", limit, window) {
					allowed.Add(1)
				}
			}
		}()
	}
	// Bring Redis back mid-burst; one of the workers' requests (or the
	// trip's successor) will be the successful probe.
	time.Sleep(200 * time.Microsecond)
	redis.SetDown(false)
	wg.Wait()

	// Healthy grants plus everything the fallback and the switch
	// granted must not exceed the limit. A double count would push it
	// over; a fresh allowance would too.
	if total := allowed.Load() + int64(healthyGranted); total > limit {
		t.Fatalf("window granted %d requests, limit is %d", total, limit)
	}
}
