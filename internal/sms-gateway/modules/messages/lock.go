package messages

import "sync"

// messageLockKey identifies the lock guarding one message of one user. The
// ext_id alone is not unique across users.
func messageLockKey(userID, id string) string {
	return userID + "\x00" + id
}

// keyedMutex serializes operations that share the same key inside one process.
// Message state reports and cancellations take it, so a report can neither
// observe nor leave behind a half-applied cancellation and its cached snapshot
// cannot be overwritten by a stale write from the other path.
//
// Entries are dropped as soon as the last waiter releases them, so the map stays
// proportional to the requests in flight rather than to the messages ever seen.
type keyedMutex struct {
	mux     sync.Mutex
	entries map[string]*keyedMutexEntry
}

type keyedMutexEntry struct {
	mux  sync.Mutex
	refs int
}

func newKeyedMutex() *keyedMutex {
	return &keyedMutex{
		entries: make(map[string]*keyedMutexEntry),
	}
}

// Lock acquires the lock for key and returns the function that releases it.
func (k *keyedMutex) Lock(key string) func() {
	k.mux.Lock()
	entry, ok := k.entries[key]
	if !ok {
		entry = new(keyedMutexEntry)
		k.entries[key] = entry
	}
	entry.refs++
	k.mux.Unlock()

	entry.mux.Lock()

	return func() {
		entry.mux.Unlock()

		k.mux.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.entries, key)
		}
		k.mux.Unlock()
	}
}
