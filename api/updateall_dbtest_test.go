//go:build dbtest
// +build dbtest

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
	"sync"
	"testing"

	"github.com/pagefaultgames/rogueserver/db"
	"github.com/pagefaultgames/rogueserver/defs"
)

/*
These tests exercise POST /savedata/updateall through the production HTTP
handler backed by the real MySQL storage layer.

They are opt-in because they need a live MariaDB/MySQL instance:

	ROGUESERVER_TEST_DSN='root:roguetest@tcp(127.0.0.1:13307)/rogue_test' \
		go test -tags=dbtest ./api/...

The schema is created with the same DDL the devsetup build uses.
*/

var dbTestUUID = []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xA0, 0xB0, 0xC0, 0xD0, 0xE0, 0xF0, 0x01}

func newDBTestServer(t *testing.T) *httptest.Server {
	t.Helper()

	setupDBForTests(t)

	previousUUID := UUIDFromRequest
	UUIDFromRequest = func(r *http.Request) ([]byte, error) {
		if r.Header.Get("Authorization") == "" {
			return nil, errors.New("missing token")
		}

		return dbTestUUID, nil
	}

	t.Cleanup(func() {
		UUIDFromRequest = previousUUID
		SavedataStore = db.Store
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/savedata/session/{action}", HandleSessionForTests)
	mux.HandleFunc("POST /savedata/updateall", HandleUpdateAllForTests)

	return httptest.NewServer(mux)
}

func dbSystem(trainerId, secretId, playTime int) defs.SystemSaveData {
	return defs.SystemSaveData{
		TrainerId:        trainerId,
		SecretId:         secretId,
		GameVersion:      "1.12.0.10",
		GameStats:        map[string]any{"playTime": float64(playTime), "battles": float64(1)},
		VoucherCounts:    map[string]int{},
		AppliedMigrators: map[string]int{},
	}
}

func dbSession(seed string, wave, playTime int) defs.SessionSaveData {
	return defs.SessionSaveData{Seed: seed, WaveIndex: wave, PlayTime: playTime, GameVersion: "1.12.0.10"}
}

func resetDBAccount(t *testing.T, system *defs.SystemSaveData, session *defs.SessionSaveData, active string) {
	t.Helper()

	if err := db.ResetTestAccount(dbTestUUID, "dbtest", system, session, active); err != nil {
		t.Fatalf("failed to reset account: %s", err)
	}
}

func dbPost(server *httptest.Server, system defs.SystemSaveData, session defs.SessionSaveData, slot int, client string) (int, string, error) {
	body, err := json.Marshal(map[string]any{
		"system":          system,
		"session":         session,
		"sessionSlotId":   slot,
		"clientSessionId": client,
	})
	if err != nil {
		return 0, "", err
	}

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

func TestDBUpdateAllAtomicFailureAndRetry(t *testing.T) {
	server := newDBTestServer(t)
	defer server.Close()

	oldSystem := dbSystem(1, 2, 100)
	oldSession := dbSession("seed-a", 1, 100)
	resetDBAccount(t, &oldSystem, &oldSession, "client-1")

	// Make the system write fail after the session write has already happened
	// inside the transaction: a trigger rejects every system-save write while
	// leaving the existing row readable, so the rollback can be observed.
	if err := db.BreakSystemSaveWrites(); err != nil {
		t.Fatalf("failed to arm system write failure: %s", err)
	}
	t.Cleanup(func() { _ = db.AllowSystemSaveWrites() })

	code, body, err := dbPost(server, dbSystem(1, 2, 200), dbSession("seed-a", 5, 200), 0, "client-1")
	if err != nil {
		t.Fatalf("request failed: %s", err)
	}

	if code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when the system write fails, got %d: %s", code, body)
	}

	storedSession, err := db.ReadTestSessionSave(dbTestUUID, 0)
	if err != nil {
		t.Fatalf("failed to read session save: %s", err)
	}
	if storedSession.WaveIndex != 1 {
		t.Fatalf("session save was left half-written: wave %d, want 1", storedSession.WaveIndex)
	}

	storedSystem, err := db.ReadTestSystemSave(dbTestUUID)
	if err != nil {
		t.Fatalf("failed to read system save: %s", err)
	}
	if v := storedSystem.GameStats.(map[string]any)["playTime"]; v != float64(100) {
		t.Fatalf("system save was changed: playTime %v, want 100", v)
	}

	// Clear the transient failure and retry with the same payload.
	if err := db.AllowSystemSaveWrites(); err != nil {
		t.Fatalf("failed to clear system write failure: %s", err)
	}

	code, body, err = dbPost(server, dbSystem(1, 2, 200), dbSession("seed-a", 5, 200), 0, "client-1")
	if err != nil {
		t.Fatalf("request failed: %s", err)
	}

	if code != http.StatusOK {
		t.Fatalf("retry after rollback should succeed, got %d: %s", code, body)
	}

	storedSession, _ = db.ReadTestSessionSave(dbTestUUID, 0)
	if storedSession.WaveIndex != 5 {
		t.Fatalf("retry did not store session save: %+v", storedSession)
	}
}

func TestDBUpdateAllConcurrentTakeover(t *testing.T) {
	server := newDBTestServer(t)
	defer server.Close()

	const rounds = 10

	for round := 0; round < rounds; round++ {
		oldSystem := dbSystem(1, 2, 100)
		oldSession := dbSession("seed-a", 1, 100)
		resetDBAccount(t, &oldSystem, &oldSession, "")

		var wg sync.WaitGroup
		start := make(chan struct{})
		results := make(chan dbRoundResult, 2)

		// Each device submits a distinguishable wave so the final state proves
		// which client actually wrote.
		submissions := map[string]int{"device-a": 4, "device-b": 6}

		for client, wave := range submissions {
			client, wave := client, wave
			wg.Add(1)

			go func() {
				defer wg.Done()
				<-start

				code, body, _ := dbPost(server, dbSystem(1, 2, 200), dbSession("seed-a", wave, 200), 0, client)
				results <- dbRoundResult{client: client, wave: wave, code: code, body: body}
			}()
		}

		close(start)
		wg.Wait()
		close(results)

		var winner dbRoundResult
		winners := 0
		for result := range results {
			switch result.code {
			case http.StatusOK:
				winners++
				winner = result
			case http.StatusBadRequest:
			default:
				t.Fatalf("round %d: unexpected status %d from %s: %s", round, result.code, result.client, result.body)
			}
		}

		if winners != 1 {
			t.Fatalf("round %d: expected exactly one successful submitter, got %d", round, winners)
		}

		stored, err := db.ReadTestSessionSave(dbTestUUID, 0)
		if err != nil {
			t.Fatalf("round %d: failed to read session save: %s", round, err)
		}

		if stored.WaveIndex != winner.wave {
			t.Fatalf("round %d: stored wave %d belongs to a different client than the winner %s (wave %d)", round, stored.WaveIndex, winner.client, winner.wave)
		}
	}
}

type dbRoundResult struct {
	client string
	wave   int
	code   int
	body   string
}

func TestDBUpdateAllStaleDeviceRejected(t *testing.T) {
	server := newDBTestServer(t)
	defer server.Close()

	oldSystem := dbSystem(1, 2, 100)
	oldSession := dbSession("seed-a", 1, 100)
	resetDBAccount(t, &oldSystem, &oldSession, "device-old")

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/savedata/session/get?slot=0&clientSessionId=device-new", server.URL), nil)
	if err != nil {
		t.Fatalf("failed to build request: %s", err)
	}
	req.Header.Set("Authorization", "dGVzdA==")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %s", err)
	}
	resp.Body.Close()

	code, body, err := dbPost(server, dbSystem(1, 2, 200), dbSession("seed-a", 5, 200), 0, "device-old")
	if err != nil {
		t.Fatalf("request failed: %s", err)
	}

	if code != http.StatusBadRequest {
		t.Fatalf("stale device should be rejected, got %d: %s", code, body)
	}

	storedSession, _ := db.ReadTestSessionSave(dbTestUUID, 0)
	if storedSession.WaveIndex != 1 {
		t.Fatalf("stale device wrote data: %+v", storedSession)
	}

	// Re-acquiring a session restores ownership for the old device.
	if resp, err = http.DefaultClient.Do(newAuthRequest(t, fmt.Sprintf("%s/savedata/session/get?slot=0&clientSessionId=device-old", server.URL))); err != nil {
		t.Fatalf("request failed: %s", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("old device failed to re-acquire session: %d", resp.StatusCode)
	}

	code, body, err = dbPost(server, dbSystem(1, 2, 200), dbSession("seed-a", 5, 200), 0, "device-old")
	if err != nil {
		t.Fatalf("request failed: %s", err)
	}

	if code != http.StatusOK {
		t.Fatalf("recovered device should save, got %d: %s", code, body)
	}
}

func newAuthRequest(t *testing.T, url string) *http.Request {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("failed to build request: %s", err)
	}
	req.Header.Set("Authorization", "dGVzdA==")

	return req
}
