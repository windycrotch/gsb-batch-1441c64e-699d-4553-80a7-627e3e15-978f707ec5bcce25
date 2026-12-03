package api

import "sync"

// idempotencyScope identifies the target an idempotency key applies to. A key is only meaningful
// for one (database, schema, table); the same key string against a different table is independent.
type idempotencyScope struct {
	dsn      string
	database string
	schema   string
	table    string
	key      string
}

// keyLocks serializes concurrent in-process requests carrying the same idempotency key against the
// same target, so they converge to a single outcome instead of racing into the database. Entries are
// removed once no goroutine holds them, so the map stays bounded by the number of in-flight keys.
// DuckDB's primary-key constraint on the ledger table is the additional cross-process backstop.
var keyLocks = newKeyedMutex()

type keyedMutex struct {
	mu    sync.Mutex
	locks map[idempotencyScope]*keyEntry
}

type keyEntry struct {
	// held counts goroutines currently owning this entry; the map entry is deleted when it returns to zero.
	held int
	mu   sync.Mutex
}

func newKeyedMutex() *keyedMutex {
	return &keyedMutex{locks: make(map[idempotencyScope]*keyEntry)}
}

// lock acquires the per-key mutex and returns a release function. The release must be called exactly
// once when the request is done with the key.
func (km *keyedMutex) lock(scope idempotencyScope) func() {
	km.mu.Lock()
	entry, ok := km.locks[scope]
	if !ok {
		entry = &keyEntry{}
		km.locks[scope] = entry
	}
	entry.held++
	km.mu.Unlock()

	entry.mu.Lock()

	return func() {
		entry.mu.Unlock()

		km.mu.Lock()
		entry.held--
		if entry.held == 0 {
			delete(km.locks, scope)
		}
		km.mu.Unlock()
	}
}
