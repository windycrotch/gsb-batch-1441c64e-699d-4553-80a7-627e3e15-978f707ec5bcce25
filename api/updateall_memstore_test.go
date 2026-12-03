/*
	Copyright (C) 2024 - 2025  Pagefault Games

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU Affero General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU Affero General Public License for more details.

	You should have received a copy of the GNU Affero General Public License
	along with this program.  If not, see <http://www.gnu.org/licenses/>.
*/

package api

import (
	"database/sql"
	"errors"
	"sync"

	"github.com/pagefaultgames/rogueserver/api/savedata"
	"github.com/pagefaultgames/rogueserver/defs"
)

// Memory-backed SavedataStoreInterface used by the updateall HTTP tests. It
// models the transactional guarantees the SQL store provides:
//
//   - every RunSaveTransaction works on a private copy of the account state
//     and only replaces the shared state when the callback succeeds, so any
//     failed step leaves both saves untouched (the SQL analogue is a rollback);
//   - transactions are serialized by a single lock, so the active-session
//     check and the writes that follow cannot interleave with a takeover
//     (the SQL analogue is SELECT ... FOR UPDATE on the active-session row).
type memStore struct {
	mu    sync.Mutex
	state memState

	// fail injects errors per operation name to simulate a step failing.
	fail map[string]error

	rollbacks int
	commits   []commitRecord
}

type memState struct {
	trainerId   int
	secretId    int
	system      *defs.SystemSaveData
	sessions    map[int]defs.SessionSaveData
	active      string
	statsGen    int
	activityGen int
}

type commitRecord struct {
	client string
}

var memUUID = []byte{0x01, 0x02, 0x03, 0x04}

func newMemStore() *memStore {
	return &memStore{
		state: memState{sessions: map[int]defs.SessionSaveData{}},
		fail:  map[string]error{},
	}
}

func cloneSystem(s defs.SystemSaveData) defs.SystemSaveData {
	c := s

	if s.GameStats != nil {
		stats := make(map[string]any)
		if m, ok := s.GameStats.(map[string]any); ok {
			for k, v := range m {
				stats[k] = v
			}
		}
		c.GameStats = stats
	}

	if s.AppliedMigrators != nil {
		migrators := make(map[string]int, len(s.AppliedMigrators))
		for k, v := range s.AppliedMigrators {
			migrators[k] = v
		}
		c.AppliedMigrators = migrators
	}

	if s.VoucherCounts != nil {
		vouchers := make(map[string]int, len(s.VoucherCounts))
		for k, v := range s.VoucherCounts {
			vouchers[k] = v
		}
		c.VoucherCounts = vouchers
	}

	return c
}

func (s memState) clone() memState {
	c := s

	c.sessions = make(map[int]defs.SessionSaveData, len(s.sessions))
	for slot, save := range s.sessions {
		c.sessions[slot] = save
	}

	if s.system != nil {
		system := cloneSystem(*s.system)
		c.system = &system
	}

	return c
}

func (m *memStore) failWith(op string) error {
	if err := m.fail[op]; err != nil {
		return err
	}

	return nil
}

func (m *memStore) RunSaveTransaction(fn func(tx savedata.SaveDataTx) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	staged := m.state.clone()
	tx := &memTx{store: m, state: &staged}

	err := fn(tx)
	if err != nil {
		m.rollbacks++
		return err
	}

	m.state = staged
	m.commits = append(m.commits, commitRecord{client: tx.client})

	return nil
}

func (m *memStore) IsActiveSession(uuid []byte, sessionId string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.failWith("isActive"); err != nil {
		return false, err
	}

	return m.state.active == "" || m.state.active == sessionId, nil
}

func (m *memStore) AcquireActiveSession(uuid []byte, clientSessionId string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.failWith("updateActive"); err != nil {
		return err
	}

	m.state.active = clientSessionId

	return nil
}

func (m *memStore) ReadSessionSaveData(uuid []byte, slot int) (defs.SessionSaveData, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	save, ok := m.state.sessions[slot]
	if !ok {
		return save, sql.ErrNoRows
	}

	return save, nil
}

func (m *memStore) StoreSessionSaveData(uuid []byte, data defs.SessionSaveData, slot int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.failWith("storeSession"); err != nil {
		return err
	}

	m.state.sessions[slot] = data

	return nil
}

func (m *memStore) DeleteSessionSaveData(uuid []byte, slot int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.state.sessions, slot)

	return nil
}

func (m *memStore) UpdateAccountLastActivity(uuid []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.failWith("lastActivity"); err != nil {
		return err
	}

	m.state.activityGen++

	return nil
}

func (m *memStore) TryAddSeedCompletion(uuid []byte, seed string, mode int) (bool, error) {
	return true, nil
}

func (m *memStore) AddOrUpdateAccountDailyRun(uuid []byte, score int, waveCompleted int) error {
	return nil
}

func (m *memStore) SetAccountBanned(uuid []byte, banned bool) error {
	return nil
}

func (m *memStore) ReadSeedCompleted(uuid []byte, seed string) (bool, error) {
	return false, nil
}

func (m *memStore) GetDailyRunSeed() (string, error) {
	return "seed", nil
}

// setFail configures (or clears, with nil) an injected failure for one step.
func (m *memStore) setFail(op string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err == nil {
		delete(m.fail, op)
		return
	}

	m.fail[op] = err
}

func (m *memStore) snapshot() memState {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.state.clone()
}

func (m *memStore) getSystem() *defs.SystemSaveData {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.state.system == nil {
		return nil
	}

	system := cloneSystem(*m.state.system)

	return &system
}

func (m *memStore) getSession(slot int) (defs.SessionSaveData, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	save, ok := m.state.sessions[slot]

	return save, ok
}

func (m *memStore) activeClient() string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.state.active
}

func (m *memStore) commitCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return len(m.commits)
}

func (m *memStore) resetTransfers() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.commits = nil
	m.rollbacks = 0
}

func (m *memStore) rollbackCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.rollbacks
}

// seed installs the pre-existing state a test wants to start from.
func (m *memStore) seed(trainerId, secretId int, system *defs.SystemSaveData, sessions map[int]defs.SessionSaveData, active string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.state.trainerId = trainerId
	m.state.secretId = secretId
	m.state.active = active

	if system != nil {
		s := cloneSystem(*system)
		m.state.system = &s
	}

	m.state.sessions = map[int]defs.SessionSaveData{}
	for slot, save := range sessions {
		m.state.sessions[slot] = save
	}
}

// memTx implements savedata.SaveDataTx against the staged memory state.
type memTx struct {
	store  *memStore
	state  *memState
	client string
}

var _ savedata.SaveDataTx = (*memTx)(nil)

func (t *memTx) LockActiveSession(uuid []byte, clientSessionId string) error {
	if err := t.store.failWith("lock"); err != nil {
		return err
	}

	t.client = clientSessionId

	if t.state.active == "" {
		t.state.active = clientSessionId
		return nil
	}

	if t.state.active != clientSessionId {
		return savedata.ErrSessionNotActive
	}

	return nil
}

func (t *memTx) FetchTrainerIds(uuid []byte) (int, int, error) {
	if err := t.store.failWith("fetchIds"); err != nil {
		return 0, 0, err
	}

	return t.state.trainerId, t.state.secretId, nil
}

func (t *memTx) UpdateTrainerIds(trainerId, secretId int, uuid []byte) error {
	if err := t.store.failWith("updateIds"); err != nil {
		return err
	}

	t.state.trainerId = trainerId
	t.state.secretId = secretId

	return nil
}

func (t *memTx) GetSystemSave(uuid []byte) (defs.SystemSaveData, error) {
	if err := t.store.failWith("getSystem"); err != nil {
		return defs.SystemSaveData{}, err
	}

	if t.state.system == nil {
		return defs.SystemSaveData{}, savedata.ErrSaveNotExist
	}

	return cloneSystem(*t.state.system), nil
}

func (t *memTx) GetSessionSave(uuid []byte, slot int) (defs.SessionSaveData, error) {
	if err := t.store.failWith("getSession"); err != nil {
		return defs.SessionSaveData{}, err
	}

	save, ok := t.state.sessions[slot]
	if !ok {
		return save, savedata.ErrSaveNotExist
	}

	return save, nil
}

func (t *memTx) UpdateAccountStats(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error {
	if err := t.store.failWith("stats"); err != nil {
		return err
	}

	if m, ok := stats.(map[string]any); ok {
		if playTime, ok := m["playTime"].(float64); ok {
			t.state.statsGen = int(playTime)
		}
	}

	return nil
}

func (t *memTx) StoreSessionSave(uuid []byte, slot int, data defs.SessionSaveData) error {
	if err := t.store.failWith("storeSession"); err != nil {
		return err
	}

	t.state.sessions[slot] = data

	return nil
}

func (t *memTx) StoreSystemSave(uuid []byte, data defs.SystemSaveData) error {
	if err := t.store.failWith("storeSystem"); err != nil {
		return err
	}

	system := cloneSystem(data)
	t.state.system = &system

	return nil
}

func (t *memTx) UpdateAccountLastActivity(uuid []byte) error {
	if err := t.store.failWith("lastActivity"); err != nil {
		return err
	}

	t.state.activityGen++

	return nil
}

var errInjected = errors.New("injected storage failure")
