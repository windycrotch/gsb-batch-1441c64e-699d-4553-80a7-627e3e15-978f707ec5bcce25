package web

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// limiterTTL — сколько запись respId хранится без использования.
	limiterTTL = time.Hour
	// limiterSweepInterval — период фоновой очистки.
	limiterSweepInterval = 10 * time.Minute
)

// limiterEntry — состояние одного respId: токен-бакет и время последнего
// использования. Поля читаются и изменяются только под limiterStore.mu.
type limiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// limiterStore — потокобезопасное хранилище лимитеров, по одному на respId.
//
// Инварианты:
//   - get-or-create выполняется под одним мьютексом, поэтому два параллельных
//     запроса одного respId никогда не создают два разных лимитера;
//   - sweep() удаляет только записи, которые не использовались дольше ttl,
//     и делает это под тем же мьютексом, что и allow(), поэтому «только что
//     использованный» лимитер не может быть удалён между обновлением seen и
//     проверкой ttl;
//   - releaseAll() полностью сбрасывает состояние (используется при остановке
//     процесса/рестарте), чтобы новый запрос получил полный burst.
type limiterStore struct {
	mu      sync.Mutex
	entries map[uint64]*limiterEntry

	limit rate.Limit
	burst int
	ttl   time.Duration
	now   func() time.Time

	creates   uint64
	evictions uint64
}

func newLimiterStore(limit rate.Limit, burst int, ttl time.Duration) *limiterStore {
	if burst < 1 {
		burst = 1
	}
	return &limiterStore{
		entries: make(map[uint64]*limiterEntry),
		limit:   limit,
		burst:   burst,
		ttl:     ttl,
		now:     time.Now,
	}
}

// allow проверяет и, при необходимости, создаёт лимитер для respId.
// Отказ в допуске не расходует токены: rate.Limiter.AllowN обновляет
// состояние только для успешного запроса.
func (s *limiterStore) allow(respID uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	entry, ok := s.entries[respID]
	if !ok {
		entry = &limiterEntry{limiter: rate.NewLimiter(s.limit, s.burst)}
		s.entries[respID] = entry
		s.creates++
	}
	// Обновляем отметку активности до проверки лимита: запрос уже «использует»
	// запись, даже если будет отклонён. Sweep под тем же мьютексом не сможет
	// удалить эту запись.
	entry.lastSeen = now
	return entry.limiter.AllowN(now, 1)
}

// sweep удаляет записи, не использовавшиеся дольше ttl. Возвращает число
// удалённых записей. Вызывается фоновым воркером.
func (s *limiterStore) sweep() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	removed := 0
	for id, entry := range s.entries {
		if now.Sub(entry.lastSeen) > s.ttl {
			delete(s.entries, id)
			s.evictions++
			removed++
		}
	}
	return removed
}

// release удаляет состояние одного respId (например, при закрытии
// WebSocket-соединения во время остановки).
func (s *limiterStore) release(respID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, respID)
}

// releaseAll полностью очищает состояние. Граница рестарта: после неё первый
// запрос respId получает новый лимитер с полным burst.
func (s *limiterStore) releaseAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = make(map[uint64]*limiterEntry)
}

func (s *limiterStore) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// entryFor возвращает указатель на текущую запись (для диагностики/тестов).
func (s *limiterStore) entryFor(respID uint64) *limiterEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[respID]
}

// stats — счётчики созданий/вытеснений (для диагностики/тестов).
func (s *limiterStore) stats() (creates, evictions uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creates, s.evictions
}
