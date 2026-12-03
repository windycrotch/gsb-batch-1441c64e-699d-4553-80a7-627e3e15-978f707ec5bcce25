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

package savedata

import (
	"errors"
	"testing"

	"github.com/pagefaultgames/rogueserver/defs"
)

// fakeTx records the order and payload of the operations UpdateAll performs.
type fakeTx struct {
	active      string
	trainerId   int
	secretId    int
	system      *defs.SystemSaveData
	sessions    map[int]defs.SessionSaveData
	events      []string
	failOnEvent string
}

func (t *fakeTx) record(event string) error {
	t.events = append(t.events, event)
	if t.failOnEvent == event {
		return errTxFailure
	}

	return nil
}

var errTxFailure = errors.New("tx failure")

func (t *fakeTx) LockActiveSession(uuid []byte, clientSessionId string) error {
	if err := t.record("lock"); err != nil {
		return err
	}

	if t.active == "" {
		t.active = clientSessionId
		return nil
	}

	if t.active != clientSessionId {
		return ErrSessionNotActive
	}

	return nil
}

func (t *fakeTx) FetchTrainerIds(uuid []byte) (int, int, error) {
	if err := t.record("fetchIds"); err != nil {
		return 0, 0, err
	}

	return t.trainerId, t.secretId, nil
}

func (t *fakeTx) UpdateTrainerIds(trainerId, secretId int, uuid []byte) error {
	if err := t.record("updateIds"); err != nil {
		return err
	}

	t.trainerId = trainerId
	t.secretId = secretId

	return nil
}

func (t *fakeTx) GetSystemSave(uuid []byte) (defs.SystemSaveData, error) {
	if err := t.record("getSystem"); err != nil {
		return defs.SystemSaveData{}, err
	}

	if t.system == nil {
		return defs.SystemSaveData{}, ErrSaveNotExist
	}

	return *t.system, nil
}

func (t *fakeTx) GetSessionSave(uuid []byte, slot int) (defs.SessionSaveData, error) {
	if err := t.record("getSession"); err != nil {
		return defs.SessionSaveData{}, err
	}

	save, ok := t.sessions[slot]
	if !ok {
		return save, ErrSaveNotExist
	}

	return save, nil
}

func (t *fakeTx) UpdateAccountStats(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error {
	return t.record("stats")
}

func (t *fakeTx) StoreSessionSave(uuid []byte, slot int, data defs.SessionSaveData) error {
	if err := t.record("storeSession"); err != nil {
		return err
	}

	t.sessions[slot] = data

	return nil
}

func (t *fakeTx) StoreSystemSave(uuid []byte, data defs.SystemSaveData) error {
	if err := t.record("storeSystem"); err != nil {
		return err
	}

	t.system = &data

	return nil
}

func (t *fakeTx) UpdateAccountLastActivity(uuid []byte) error {
	return t.record("lastActivity")
}

type fakeStore struct {
	tx  *fakeTx
	err error
}

func (s *fakeStore) RunSaveTransaction(fn func(tx SaveDataTx) error) error {
	if s.err != nil {
		return s.err
	}

	return fn(s.tx)
}

func newFakeStore() *fakeStore {
	return &fakeStore{tx: &fakeTx{sessions: map[int]defs.SessionSaveData{}}}
}

func TestUpdateAllValidatesBeforeWriting(t *testing.T) {
	oldSystem := defs.SystemSaveData{TrainerId: 1, SecretId: 2, GameVersion: "1.0.0", GameStats: map[string]any{"playTime": float64(10)}}
	oldSession := defs.SessionSaveData{Seed: "s", WaveIndex: 3}

	store := newFakeStore()
	store.tx.active = "client"
	store.tx.trainerId = 1
	store.tx.secretId = 2
	store.tx.system = &oldSystem
	store.tx.sessions[0] = oldSession

	called := map[string]bool{}
	err := UpdateAll(store, []byte{1}, "client", 0, defs.SystemSaveData{TrainerId: 1, SecretId: 2}, defs.SessionSaveData{Seed: "s", WaveIndex: 5}, UpdateAllValidator{
		Ids: func(storedTrainerId, storedSecretId int) error {
			called["ids"] = true
			return nil
		},
		System: func(old defs.SystemSaveData) error {
			called["system"] = true
			if old.TrainerId != 1 {
				t.Fatalf("system validator saw wrong old save: %+v", old)
			}
			return nil
		},
		Session: func(old defs.SessionSaveData) error {
			called["session"] = true
			if old.WaveIndex != 3 {
				t.Fatalf("session validator saw wrong old save: %+v", old)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("UpdateAll returned error: %s", err)
	}

	for _, name := range []string{"ids", "system", "session"} {
		if !called[name] {
			t.Fatalf("%s validator was not called", name)
		}
	}

	// Validators run before the first write.
	var firstWrite int
	for i, event := range store.tx.events {
		if event == "storeSession" || event == "stats" || event == "storeSystem" || event == "lastActivity" {
			firstWrite = i
			break
		}
	}
	if firstWrite == 0 {
		t.Fatalf("no write events recorded: %v", store.tx.events)
	}

	for i := 0; i < firstWrite; i++ {
		switch store.tx.events[i] {
		case "storeSession", "stats", "storeSystem", "lastActivity", "updateIds":
			t.Fatalf("write %q happened before validation completed: %v", store.tx.events[i], store.tx.events)
		}
	}

	if got, ok := store.tx.sessions[0]; !ok || got.WaveIndex != 5 {
		t.Fatalf("session was not stored after successful validation: %+v", got)
	}
}

func TestUpdateAllSkipsValidatorsWhenNoExistingSave(t *testing.T) {
	store := newFakeStore()
	store.tx.active = "client"

	called := false
	err := UpdateAll(store, []byte{1}, "client", 0, defs.SystemSaveData{TrainerId: 4, SecretId: 5}, defs.SessionSaveData{Seed: "s", WaveIndex: 1}, UpdateAllValidator{
		System: func(old defs.SystemSaveData) error {
			called = true
			return nil
		},
		Session: func(old defs.SessionSaveData) error {
			called = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("UpdateAll returned error: %s", err)
	}

	if called {
		t.Fatalf("validators must not run when no existing save exists")
	}

	if store.tx.trainerId != 4 || store.tx.secretId != 5 {
		t.Fatalf("IDs were not created on first accepted save: %d/%d", store.tx.trainerId, store.tx.secretId)
	}
}

func TestUpdateAllRejectsNonOwnerBeforeAnyRead(t *testing.T) {
	store := newFakeStore()
	store.tx.active = "other"

	err := UpdateAll(store, []byte{1}, "client", 0, defs.SystemSaveData{TrainerId: 1, SecretId: 2}, defs.SessionSaveData{}, UpdateAllValidator{})
	if !errors.Is(err, ErrSessionNotActive) {
		t.Fatalf("expected ErrSessionNotActive, got %v", err)
	}

	for _, event := range store.tx.events {
		if event != "lock" {
			t.Fatalf("stale client performed %q after the ownership check: %v", event, store.tx.events)
		}
	}
}

func TestUpdateAllDoesNotCreateIdsOnRejectedSubmission(t *testing.T) {
	// A first submission whose validators reject it must not persist the
	// trainer IDs; those are only created together with an accepted save.
	store := newFakeStore()
	store.tx.active = "client"

	err := UpdateAll(store, []byte{1}, "client", 0, defs.SystemSaveData{TrainerId: 7, SecretId: 8}, defs.SessionSaveData{}, UpdateAllValidator{
		Ids: func(storedTrainerId, storedSecretId int) error {
			return NewRequestError(400, errors.New("rejected"))
		},
	})
	if err == nil {
		t.Fatalf("expected submission to be rejected")
	}

	if store.tx.trainerId != 0 || store.tx.secretId != 0 {
		t.Fatalf("trainer IDs were stored by a rejected submission: %d/%d", store.tx.trainerId, store.tx.secretId)
	}
}

func TestUpdateAllRejectsInvalidSystemAndSlotRange(t *testing.T) {
	tests := []struct {
		name   string
		slot   int
		sys    defs.SystemSaveData
		status int
	}{
		// Invalid system data and out-of-range slots are rejected by the store
		// write path, which maps to 500 as the single-save endpoints did.
		{name: "invalid system data", slot: 0, sys: defs.SystemSaveData{}, status: 500},
		{name: "slot above range", slot: defs.SessionSlotCount, sys: defs.SystemSaveData{TrainerId: 1, SecretId: 2}, status: 500},
		{name: "negative slot", slot: -1, sys: defs.SystemSaveData{TrainerId: 1, SecretId: 2}, status: 500},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			store.tx.active = "client"

			err := UpdateAll(store, []byte{1}, "client", tt.slot, tt.sys, defs.SessionSaveData{}, UpdateAllValidator{})
			if err == nil {
				t.Fatalf("expected rejection")
			}

			var reqErr *RequestError
			if !errors.As(err, &reqErr) {
				t.Fatalf("expected RequestError, got %T: %v", err, err)
			}

			if reqErr.Status != tt.status {
				t.Fatalf("expected status %d, got %d", tt.status, reqErr.Status)
			}

			if _, ok := store.tx.sessions[tt.slot]; ok {
				t.Fatalf("rejected submission wrote a save")
			}
		})
	}
}
