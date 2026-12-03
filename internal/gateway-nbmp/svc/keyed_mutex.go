/*
Copyright 2022-2025 The nagare media authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package svc

import "sync"

// keyedMutex provides mutual exclusion per string key. Locking the same key (e.g. a Workflow ID) serializes all
// operations targeting that Workflow while operations on different Workflows can still proceed concurrently. This makes
// the read-modify-write sequences in the Workflow service (Workflow together with its Task set) converge instead of
// interleaving when two requests arrive at the same time.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	// mu serializes the holders of this key.
	mu sync.Mutex
	// wait counts how many callers are currently holding or waiting for this key. The entry can only be removed from
	// keyedMutex.locks once wait reaches zero so that waiting callers keep using the same mutex instance.
	wait int
}

func newKeyedMutex() *keyedMutex {
	return &keyedMutex{
		locks: make(map[string]*keyedLock),
	}
}

// lock acquires the lock for key. The returned function must be called exactly once to release the lock.
func (m *keyedMutex) lock(key string) func() {
	m.mu.Lock()
	l, ok := m.locks[key]
	if !ok {
		l = &keyedLock{}
		m.locks[key] = l
	}
	l.wait++
	m.mu.Unlock()

	l.mu.Lock()

	return func() {
		l.mu.Unlock()

		m.mu.Lock()
		l.wait--
		if l.wait == 0 {
			// only delete the entry if no other caller is waiting on this exact mutex instance
			if cur, ok := m.locks[key]; ok && cur == l {
				delete(m.locks, key)
			}
		}
		m.mu.Unlock()
	}
}
