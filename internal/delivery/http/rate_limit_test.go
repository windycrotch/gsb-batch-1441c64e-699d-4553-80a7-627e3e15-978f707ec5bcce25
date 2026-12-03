package web

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// fakeClock — управляемые часы для детерминированных тестов limiter.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestLimiterStore(limit rate.Limit, burst int, ttl time.Duration, clock *fakeClock) *limiterStore {
	s := newLimiterStore(limit, burst, ttl)
	if clock != nil {
		s.now = clock.now
	}
	return s
}

// TestLimiterConcurrentSameRespIDCreatesOneEntry — при параллельных запросах
// одного respId создаётся ровно один лимитер и суммарно допускается не больше
// одного burst.
func TestLimiterConcurrentSameRespIDCreatesOneEntry(t *testing.T) {
	const (
		burst   = 10
		workers = 64
		calls   = 16
	)
	store := newTestLimiterStore(0, burst, time.Hour, nil) // limit=0: пополнения нет

	var allowed int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < calls; j++ {
				if store.allow(7) {
					atomic.AddInt64(&allowed, 1)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := atomic.LoadInt64(&allowed); got != burst {
		t.Fatalf("allowed = %d, want exactly %d (no double limiter, no token reset)", got, burst)
	}
	if creates, _ := store.stats(); creates != 1 {
		t.Fatalf("limiter creations = %d, want 1", creates)
	}
	if size := store.size(); size != 1 {
		t.Fatalf("store size = %d, want 1", size)
	}
}

// TestLimiterSweepBoundaryDoesNotDuplicate — allow и sweep на границе TTL не
// создают второй лимитер и не обнуляют уже израсходованные токены.
func TestLimiterSweepBoundaryDoesNotDuplicate(t *testing.T) {
	const burst = 10
	clock := newFakeClock()
	store := newTestLimiterStore(0, burst, time.Minute, clock)

	// Израсходуем половину burst.
	for i := 0; i < burst/2; i++ {
		if !store.allow(42) {
			t.Fatalf("request %d should be allowed", i)
		}
	}

	// Воркер очистки постоянно работает, пока запросы продолжают приходить.
	stop := make(chan struct{})
	var sweeper sync.WaitGroup
	sweeper.Add(1)
	go func() {
		defer sweeper.Done()
		for {
			select {
			case <-stop:
				return
			default:
				store.sweep()
			}
		}
	}()

	// Запросы «на границе»: каждый раз двигаем часы на половину TTL, чтобы
	// запись выглядела старой для наивной проверки, но фактически активной.
	var allowed int64
	for i := 0; i < 100; i++ {
		clock.advance(time.Minute / 2)
		if store.allow(42) {
			atomic.AddInt64(&allowed, 1)
		}
	}
	close(stop)
	sweeper.Wait()

	creates, evictions := store.stats()
	if creates != 1 {
		t.Fatalf("limiter creations = %d, want 1 (sweep must not recreate on boundary)", creates)
	}
	if evictions != 0 {
		t.Fatalf("evictions = %d, want 0 (an actively used entry must not be swept)", evictions)
	}
	// limit=0: после burst/2 исходных токенов допускается не более burst/2.
	if allowed > burst/2 {
		t.Fatalf("allowed = %d, want <= %d (quota must not be reset by sweep)", allowed, burst/2)
	}
}

// TestLimiterSweepEvictsOnlyInactive — очистка удаляет только давно неактивные
// записи и не трогает свежие.
func TestLimiterSweepEvictsOnlyInactive(t *testing.T) {
	clock := newFakeClock()
	store := newTestLimiterStore(rate.Inf, 1, time.Minute, clock)

	store.allow(1)
	clock.advance(2 * time.Minute)
	store.allow(2) // свежая запись

	if removed := store.sweep(); removed != 1 {
		t.Fatalf("swept = %d, want 1 (only the stale entry)", removed)
	}
	if store.size() != 1 {
		t.Fatalf("size = %d, want 1 (fresh entry must survive)", store.size())
	}
}

// TestLimiterRejectionDoesNotConsumeToken — отказ (429) не должен менять
// состояние бакета: следующий запрос после пополнения проходит.
func TestLimiterRejectionDoesNotConsumeToken(t *testing.T) {
	clock := newFakeClock()
	store := newTestLimiterStore(rate.Limit(1), 2, time.Hour, clock)

	// Полный burst: два запроса проходят.
	store.allow(5)
	store.allow(5)
	if store.allow(5) {
		t.Fatal("third immediate request must be rejected")
	}

	// +0.5s: 0.5 токена. Запрос отклоняется и НЕ должен списывать 0.5.
	clock.advance(500 * time.Millisecond)
	if store.allow(5) {
		t.Fatal("request with 0.5 token must be rejected")
	}

	// Ещё +0.5s: если отказ не тратил токен, доступен 1 токен -> allow.
	clock.advance(500 * time.Millisecond)
	if !store.allow(5) {
		t.Fatal("rejection must not consume tokens: request after refill must pass")
	}
}

// TestLimiterReleaseAllGivesFreshBucket — очистка при остановке (граница
// рестарта) возвращает полный burst, а не унаследованные токены.
func TestLimiterReleaseAllGivesFreshBucket(t *testing.T) {
	store := newTestLimiterStore(0, 3, time.Hour, nil)
	for i := 0; i < 3; i++ {
		if !store.allow(9) {
			t.Fatalf("request %d should pass with a fresh bucket", i)
		}
	}
	if store.allow(9) {
		t.Fatal("bucket must be exhausted")
	}

	store.releaseAll()
	if size := store.size(); size != 0 {
		t.Fatalf("size after releaseAll = %d, want 0", size)
	}
	for i := 0; i < 3; i++ {
		if !store.allow(9) {
			t.Fatalf("after releaseAll request %d must get full burst", i)
		}
	}
}

// TestLimiterReleaseSingleRespID — освобождение одной записи не затрагивает
// остальные respId.
func TestLimiterReleaseSingleRespID(t *testing.T) {
	store := newTestLimiterStore(0, 2, time.Hour, nil)
	store.allow(1)
	store.allow(1)
	store.allow(2)
	store.allow(2)

	store.release(1)
	if !store.allow(1) {
		t.Fatal("released respId must get a fresh bucket")
	}
	if store.allow(2) {
		t.Fatal("other respId must keep its exhausted bucket")
	}
}
