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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/pagefaultgames/rogueserver/defs"
)

const (
	validVersion = "1.12.0.10"
)

// newTestServer wires the real savedata handlers onto a mux and routes
// authentication to a fixed UUID. Every request therefore travels through the
// production HTTP entry points.
func newTestServer(t *testing.T, store SavedataStoreInterface) *httptest.Server {
	t.Helper()

	previousStore := SavedataStore
	previousUUID := UUIDFromRequest

	SavedataStore = store
	UUIDFromRequest = func(r *http.Request) ([]byte, error) {
		if r.Header.Get("Authorization") == "" {
			return nil, errors.New("missing token")
		}

		return memUUID, nil
	}

	t.Cleanup(func() {
		SavedataStore = previousStore
		UUIDFromRequest = previousUUID
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/savedata/session/{action}", handleSession)
	mux.HandleFunc("POST /savedata/updateall", handleUpdateAll)

	return httptest.NewServer(mux)
}

func systemSave(trainerId, secretId, playTime int, version string) defs.SystemSaveData {
	return defs.SystemSaveData{
		TrainerId: trainerId,
		SecretId:  secretId,
		GameStats: map[string]any{
			"playTime": float64(playTime),
		},
		VoucherCounts:    map[string]int{},
		GameVersion:      version,
		AppliedMigrators: map[string]int{},
	}
}

func sessionSave(seed string, wave int, playTime int) defs.SessionSaveData {
	return defs.SessionSaveData{
		Seed:        seed,
		WaveIndex:   wave,
		PlayTime:    playTime,
		GameVersion: validVersion,
	}
}

func postUpdateAll(t *testing.T, server *httptest.Server, clientSessionId string, slot int, system defs.SystemSaveData, session defs.SessionSaveData) (int, string) {
	t.Helper()

	body, err := encodeUpdateAll(clientSessionId, slot, system, session)
	if err != nil {
		t.Fatalf("failed to encode request: %s", err)
	}

	code, respBody, err := doUpdateAll(server, body)
	if err != nil {
		t.Fatalf("request failed: %s", err)
	}

	return code, respBody
}

func encodeUpdateAll(clientSessionId string, slot int, system defs.SystemSaveData, session defs.SessionSaveData) ([]byte, error) {
	return json.Marshal(CombinedSaveData{
		System:          system,
		Session:         session,
		SessionSlotId:   slot,
		ClientSessionId: clientSessionId,
	})
}

// doUpdateAll performs the request without *testing.T so it can be called from
// goroutines.
func doUpdateAll(server *httptest.Server, body []byte) (int, string, error) {
	req, err := http.NewRequest(http.MethodPost, server.URL+"/savedata/updateall", bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "dGVzdA==")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)

	return resp.StatusCode, buf.String(), nil
}

func getSession(t *testing.T, server *httptest.Server, clientSessionId string, slot int) int {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/savedata/session/get?slot=%d&clientSessionId=%s", server.URL, slot, clientSessionId), nil)
	if err != nil {
		t.Fatalf("failed to build request: %s", err)
	}
	req.Header.Set("Authorization", "dGVzdA==")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %s", err)
	}
	defer resp.Body.Close()

	return resp.StatusCode
}

// assertStateUnchanged verifies that neither save (nor anything else the
// rejected submission could have touched) moved from the seeded values.
func assertStateUnchanged(t *testing.T, store *memStore, wantSystem *defs.SystemSaveData, wantSession defs.SessionSaveData, slot int) {
	t.Helper()

	system := store.getSystem()
	switch {
	case wantSystem == nil && system != nil:
		t.Fatalf("system save was created by a rejected submission: %+v", system)
	case wantSystem != nil && system == nil:
		t.Fatalf("system save was deleted by a rejected submission")
	case wantSystem != nil && system != nil:
		if !reflect.DeepEqual(*wantSystem, *system) {
			t.Fatalf("system save changed by a rejected submission:\n got: %+v\nwant: %+v", *system, *wantSystem)
		}
	}

	session, ok := store.getSession(slot)
	if !ok {
		t.Fatalf("session save %d was removed by a rejected submission", slot)
	}

	if !reflect.DeepEqual(wantSession, session) {
		t.Fatalf("session save changed by a rejected submission:\n got: %+v\nwant: %+v", session, wantSession)
	}
}

func TestUpdateAllFailureRollsBackBothSavesAndRetrySucceeds(t *testing.T) {
	oldSystem := systemSave(1, 2, 100, validVersion)
	oldSession := sessionSave("seed-a", 1, 100)

	store := newMemStore()
	store.seed(1, 2, &oldSystem, map[int]defs.SessionSaveData{0: oldSession}, "client-1")

	server := newTestServer(t, store)
	defer server.Close()

	newSystem := systemSave(1, 2, 200, validVersion)
	newSession := sessionSave("seed-a", 5, 200)

	// Fail after the session save has already been written inside the
	// transaction, i.e. the exact window that used to leave a half-submitted
	// save behind.
	store.setFail("storeSystem", errInjected)

	code, body := postUpdateAll(t, server, "client-1", 0, newSystem, newSession)
	if code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when the system write fails, got %d: %s", code, body)
	}

	if store.commitCount() != 0 {
		t.Fatalf("failed submission committed %d times, want 0", store.commitCount())
	}
	if store.rollbackCount() != 1 {
		t.Fatalf("failed submission rolled back %d times, want 1", store.rollbackCount())
	}

	assertStateUnchanged(t, store, &oldSystem, oldSession, 0)

	// The client retries with the very same payload; nothing is stale now, so
	// it must succeed (this is the "existing wave index is greater" failure).
	store.setFail("storeSystem", nil)

	code, body = postUpdateAll(t, server, "client-1", 0, newSystem, newSession)
	if code != http.StatusOK {
		t.Fatalf("retry after rollback should succeed, got %d: %s", code, body)
	}

	if store.commitCount() != 1 {
		t.Fatalf("successful retry committed %d times, want 1", store.commitCount())
	}

	storedSystem := store.getSystem()
	if storedSystem == nil || storedSystem.GameStats.(map[string]any)["playTime"] != float64(200) {
		t.Fatalf("system save was not updated by the retry: %+v", storedSystem)
	}

	storedSession, ok := store.getSession(0)
	if !ok || storedSession.WaveIndex != 5 {
		t.Fatalf("session save was not updated by the retry: %+v (exists=%v)", storedSession, ok)
	}
}

func TestUpdateAllFailsAtomicallyAtEveryWriteStep(t *testing.T) {
	// lastActivity is intentionally non-fatal (it is bookkeeping), so it is
	// excluded here.
	steps := []string{"storeSession", "stats", "storeSystem"}

	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			oldSystem := systemSave(1, 2, 100, validVersion)
			oldSession := sessionSave("seed-a", 1, 100)

			store := newMemStore()
			store.seed(1, 2, &oldSystem, map[int]defs.SessionSaveData{0: oldSession}, "client-1")
			store.setFail(step, errInjected)

			server := newTestServer(t, store)
			defer server.Close()

			code, body := postUpdateAll(t, server, "client-1", 0, systemSave(1, 2, 200, validVersion), sessionSave("seed-a", 5, 200))
			if code != http.StatusInternalServerError {
				t.Fatalf("expected 500 when %q fails, got %d: %s", step, code, body)
			}

			if store.commitCount() != 0 {
				t.Fatalf("failed submission at %q committed, want none", step)
			}

			assertStateUnchanged(t, store, &oldSystem, oldSession, 0)
		})
	}
}

func TestUpdateAllFirstSubmissionIsAtomic(t *testing.T) {
	// A brand-new account has no saves and no trainer IDs. A failing write must
	// not leave IDs or a lone save behind.
	for _, step := range []string{"updateIds", "storeSession", "storeSystem"} {
		t.Run(step, func(t *testing.T) {
			store := newMemStore()
			store.setFail(step, errInjected)

			server := newTestServer(t, store)
			defer server.Close()

			code, body := postUpdateAll(t, server, "client-1", 0, systemSave(7, 8, 0, validVersion), sessionSave("seed-a", 1, 0))
			if code != http.StatusInternalServerError {
				t.Fatalf("expected 500 when %q fails, got %d: %s", step, code, body)
			}

			if system := store.getSystem(); system != nil {
				t.Fatalf("system save left behind by failed first submission: %+v", system)
			}
			if _, ok := store.getSession(0); ok {
				t.Fatalf("session save left behind by failed first submission")
			}

			snapshot := store.snapshot()
			if snapshot.trainerId != 0 || snapshot.secretId != 0 {
				t.Fatalf("trainer IDs were persisted by a failed first submission: %+v", snapshot)
			}
		})
	}
}

func TestUpdateAllValidationRejectionsLeaveNoWrites(t *testing.T) {
	oldSystem := systemSave(1, 2, 100, validVersion)
	oldSession := sessionSave("seed-a", 3, 100)

	tests := []struct {
		name         string
		system       defs.SystemSaveData
		session      defs.SessionSaveData
		slot         int
		wantStatus   int
		wantResponse string
		dropMigrator bool
		skipInBeta   bool
	}{
		{
			name:         "trainer id mismatch",
			system:       systemSave(9, 2, 200, validVersion),
			session:      sessionSave("seed-a", 5, 200),
			slot:         0,
			wantStatus:   http.StatusBadRequest,
			wantResponse: ErrIdMismatch.Error(),
		},
		{
			name:         "secret id mismatch",
			system:       systemSave(1, 9, 200, validVersion),
			session:      sessionSave("seed-a", 5, 200),
			slot:         0,
			wantStatus:   http.StatusBadRequest,
			wantResponse: ErrIdMismatch.Error(),
		},
		{
			name:         "playtime regression",
			system:       systemSave(1, 2, 50, validVersion),
			session:      sessionSave("seed-a", 5, 50),
			slot:         0,
			wantStatus:   http.StatusBadRequest,
			wantResponse: ErrGreaterPlaytime.Error(),
		},
		{
			name:         "version too low",
			skipInBeta:   true,
			system:       systemSave(1, 2, 200, "1.10.0"),
			session:      sessionSave("seed-a", 5, 200),
			slot:         0,
			wantStatus:   http.StatusBadRequest,
			wantResponse: ErrVersionTooLow.Error(),
		},
		{
			name:         "migrators desynced",
			skipInBeta:   true,
			system:       systemSave(1, 2, 200, validVersion),
			session:      sessionSave("seed-a", 5, 200),
			slot:         0,
			wantStatus:   http.StatusBadRequest,
			wantResponse: ErrMigratorsDesynced.Error(),
			dropMigrator: true,
		},
		{
			name:         "wave index regression",
			system:       systemSave(1, 2, 200, validVersion),
			session:      sessionSave("seed-a", 2, 200),
			slot:         0,
			wantStatus:   http.StatusBadRequest,
			wantResponse: ErrExistingWaveIndexGreater.Error(),
		},
		{
			name:         "slot out of range",
			system:       systemSave(1, 2, 200, validVersion),
			session:      sessionSave("seed-a", 5, 200),
			slot:         defs.SessionSlotCount,
			wantStatus:   http.StatusInternalServerError,
			wantResponse: "slot id 5 out of range",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if defs.IsBeta && tt.skipInBeta {
				t.Skip("version and migrator checks are disabled in beta builds")
			}

			seededSystem := oldSystem
			if tt.dropMigrator {
				seededSystem.AppliedMigrators = map[string]int{"1.2.0": 5}
			}

			store := newMemStore()
			store.seed(1, 2, &seededSystem, map[int]defs.SessionSaveData{0: oldSession}, "client-1")

			server := newTestServer(t, store)
			defer server.Close()

			// Only the migrator case needs the submitted save to drop an applied
			// migrator; all others exercise their own validation.
			system := tt.system
			if tt.dropMigrator {
				system.AppliedMigrators = map[string]int{}
			}

			code, body := postUpdateAll(t, server, "client-1", tt.slot, system, tt.session)
			if code != tt.wantStatus {
				t.Fatalf("expected status %d, got %d: %s", tt.wantStatus, code, body)
			}

			if !bytes.Contains([]byte(body), []byte(tt.wantResponse)) {
				t.Fatalf("expected response to contain %q, got %q", tt.wantResponse, body)
			}

			if store.commitCount() != 0 {
				t.Fatalf("rejected submission committed, want none")
			}

			// Slot was rejected before any read, so slot 0 remains the only save.
			assertStateUnchanged(t, store, &seededSystem, oldSession, 0)
		})
	}
}

func TestUpdateAllRejectsStaleDeviceWithoutWrites(t *testing.T) {
	oldSystem := systemSave(1, 2, 100, validVersion)
	oldSession := sessionSave("seed-a", 1, 100)

	store := newMemStore()
	store.seed(1, 2, &oldSystem, map[int]defs.SessionSaveData{0: oldSession}, "device-old")

	server := newTestServer(t, store)
	defer server.Close()

	// New device takes over the account through the session endpoint.
	if code := getSession(t, server, "device-new", 0); code != http.StatusOK {
		t.Fatalf("new device failed to acquire session, got %d", code)
	}

	if active := store.activeClient(); active != "device-new" {
		t.Fatalf("active session is %q, want device-new", active)
	}

	// Old device keeps trying to submit its progress.
	code, body := postUpdateAll(t, server, "device-old", 0, systemSave(1, 2, 200, validVersion), sessionSave("seed-a", 5, 200))
	if code != http.StatusBadRequest {
		t.Fatalf("stale device submission should be rejected with 400, got %d: %s", code, body)
	}

	if !bytes.Contains([]byte(body), []byte("session out of date: not active")) {
		t.Fatalf("unexpected rejection message: %q", body)
	}

	if store.commitCount() != 0 {
		t.Fatalf("stale device wrote %d times, want 0", store.commitCount())
	}

	assertStateUnchanged(t, store, &oldSystem, oldSession, 0)

	// New device continues to save normally.
	code, body = postUpdateAll(t, server, "device-new", 0, systemSave(1, 2, 300, validVersion), sessionSave("seed-a", 6, 300))
	if code != http.StatusOK {
		t.Fatalf("new device submission should succeed, got %d: %s", code, body)
	}

	storedSession, ok := store.getSession(0)
	if !ok || storedSession.WaveIndex != 6 {
		t.Fatalf("new device progress was not stored: %+v", storedSession)
	}
}

func TestUpdateAllStaleDeviceRecoversAfterSessionFetch(t *testing.T) {
	oldSystem := systemSave(1, 2, 100, validVersion)
	oldSession := sessionSave("seed-a", 1, 100)

	store := newMemStore()
	store.seed(1, 2, &oldSystem, map[int]defs.SessionSaveData{0: oldSession}, "device-old")

	server := newTestServer(t, store)
	defer server.Close()

	if code := getSession(t, server, "device-new", 0); code != http.StatusOK {
		t.Fatalf("new device failed to acquire session, got %d", code)
	}

	code, _ := postUpdateAll(t, server, "device-old", 0, systemSave(1, 2, 200, validVersion), sessionSave("seed-a", 5, 200))
	if code != http.StatusBadRequest {
		t.Fatalf("stale device should be rejected, got %d", code)
	}

	// The old device re-runs session acquisition, becoming active again.
	if code := getSession(t, server, "device-old", 0); code != http.StatusOK {
		t.Fatalf("old device failed to re-acquire session, got %d", code)
	}

	code, body := postUpdateAll(t, server, "device-old", 0, systemSave(1, 2, 200, validVersion), sessionSave("seed-a", 5, 200))
	if code != http.StatusOK {
		t.Fatalf("restored device should save again, got %d: %s", code, body)
	}

	storedSession, ok := store.getSession(0)
	if !ok || storedSession.WaveIndex != 5 {
		t.Fatalf("restored device progress was not stored: %+v", storedSession)
	}
}

func TestUpdateAllRejectsMissingClientSession(t *testing.T) {
	store := newMemStore()
	store.seed(1, 2, nil, map[int]defs.SessionSaveData{}, "")

	server := newTestServer(t, store)
	defer server.Close()

	code, body := postUpdateAll(t, server, "", 0, systemSave(1, 2, 0, validVersion), sessionSave("seed-a", 1, 0))
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing clientSessionId, got %d: %s", code, body)
	}

	if store.commitCount() != 0 {
		t.Fatalf("request without clientSessionId committed")
	}
}

// TestUpdateAllConcurrentTakeover fires takeover and update requests at the
// same time. Whichever order the store serializes them in, at most one client
// may write, and the stored saves must belong to the winning client only.
func TestUpdateAllConcurrentTakeover(t *testing.T) {
	oldSystem := systemSave(1, 2, 100, validVersion)
	oldSession := sessionSave("seed-a", 1, 100)

	store := newMemStore()
	store.seed(1, 2, &oldSystem, map[int]defs.SessionSaveData{0: oldSession}, "")

	server := newTestServer(t, store)
	defer server.Close()

	const rounds = 20

	for round := 0; round < rounds; round++ {
		store.seed(1, 2, &oldSystem, map[int]defs.SessionSaveData{0: oldSession}, "")
		store.resetTransfers()

		var wg sync.WaitGroup
		start := make(chan struct{})

		results := make(chan struct {
			client string
			code   int
		}, 2)

		for _, client := range []string{"device-a", "device-b"} {
			client := client
			wg.Add(1)

			go func() {
				defer wg.Done()
				<-start

				body, err := encodeUpdateAll(client, 0, systemSave(1, 2, 200, validVersion), sessionSave("seed-a", 5, 200))
				if err != nil {
					t.Errorf("failed to encode request: %s", err)
					return
				}

				code, _, err := doUpdateAll(server, body)
				if err != nil {
					t.Errorf("request failed: %s", err)
					return
				}

				results <- struct {
					client string
					code   int
				}{client, code}
			}()
		}

		close(start)
		wg.Wait()
		close(results)

		winners := 0
		var winner string
		for result := range results {
			switch result.code {
			case http.StatusOK:
				winners++
				winner = result.client
			case http.StatusBadRequest:
			default:
				t.Fatalf("round %d: unexpected status %d for %s", round, result.code, result.client)
			}
		}

		if winners != 1 {
			t.Fatalf("round %d: expected exactly one successful submitter, got %d", round, winners)
		}

		if store.commitCount() != 1 {
			t.Fatalf("round %d: expected one commit, got %d", round, store.commitCount())
		}

		if active := store.activeClient(); active != winner {
			t.Fatalf("round %d: active client %q does not match winner %q", round, active, winner)
		}

		if stored, ok := store.getSession(0); !ok || stored.WaveIndex != 5 {
			t.Fatalf("round %d: winning save was not stored", round)
		}

		// The loser must not have touched the data; the winner's payload is the
		// only state.
		system := store.getSystem()
		if system == nil || system.GameStats.(map[string]any)["playTime"] != float64(200) {
			t.Fatalf("round %d: unexpected system state: %+v", round, system)
		}
	}
}

func TestSessionUpdateRejectsStaleDevice(t *testing.T) {
	oldSystem := systemSave(1, 2, 100, validVersion)
	oldSession := sessionSave("seed-a", 1, 100)

	store := newMemStore()
	store.seed(1, 2, &oldSystem, map[int]defs.SessionSaveData{0: oldSession}, "device-old")

	server := newTestServer(t, store)
	defer server.Close()

	if code := getSession(t, server, "device-new", 0); code != http.StatusOK {
		t.Fatalf("new device failed to acquire session, got %d", code)
	}

	body, err := json.Marshal(sessionSave("seed-a", 9, 900))
	if err != nil {
		t.Fatalf("failed to encode body: %s", err)
	}

	code, respBody, err := doRequest(server, http.MethodPost, "/savedata/session/update?slot=0&clientSessionId=device-old", body)
	if err != nil {
		t.Fatalf("request failed: %s", err)
	}

	if code != http.StatusBadRequest {
		t.Fatalf("stale single-save update should be rejected, got %d: %s", code, respBody)
	}

	if stored, _ := store.getSession(0); stored.WaveIndex != 1 {
		t.Fatalf("stale device overwrote the slot: %+v", stored)
	}
}

func TestSessionClearAndDeleteRejectStaleDevice(t *testing.T) {
	oldSystem := systemSave(1, 2, 100, validVersion)
	oldSession := sessionSave("seed-a", 1, 100)

	for _, action := range []string{"clear", "delete"} {
		t.Run(action, func(t *testing.T) {
			store := newMemStore()
			store.seed(1, 2, &oldSystem, map[int]defs.SessionSaveData{0: oldSession}, "device-old")

			server := newTestServer(t, store)
			defer server.Close()

			if code := getSession(t, server, "device-new", 0); code != http.StatusOK {
				t.Fatalf("new device failed to acquire session, got %d", code)
			}

			body, _ := json.Marshal(oldSession)
			code, respBody, err := doRequest(server, http.MethodPost, "/savedata/session/"+action+"?slot=0&clientSessionId=device-old", body)
			if err != nil {
				t.Fatalf("request failed: %s", err)
			}

			if code != http.StatusBadRequest {
				t.Fatalf("%s from stale device should be rejected, got %d: %s", action, code, respBody)
			}

			if _, ok := store.getSession(0); !ok {
				t.Fatalf("%s from stale device erased the slot", action)
			}
		})
	}
}

func doRequest(server *httptest.Server, method, path string, body []byte) (int, string, error) {
	req, err := http.NewRequest(method, server.URL+path, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "dGVzdA==")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)

	return resp.StatusCode, buf.String(), nil
}
