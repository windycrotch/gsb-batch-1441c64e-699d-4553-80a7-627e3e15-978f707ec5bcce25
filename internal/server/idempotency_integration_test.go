//go:build integration

package server_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func doIdempotent(t *testing.T, srv *httptest.Server, token, key, body string) *http.Response {
	t.Helper()
	return doWithHeaders(t, srv, http.MethodPost, "/v1/widgets", token, body, map[string]string{"Idempotency-Key": key})
}

func TestCreateAndIdempotentReplay(t *testing.T) {
	t.Parallel()
	srv, token, _ := newTestServer(t)

	first := doIdempotent(t, srv, token, "key-1", `{"name":"alpha"}`)
	defer first.Body.Close()
	if first.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(first.Body)
		t.Fatalf("create status = %d, want 201, body=%s", first.StatusCode, body)
	}

	second := doIdempotent(t, srv, token, "key-1", `{"name":"alpha"}`)
	defer second.Body.Close()
	if second.StatusCode != http.StatusCreated {
		t.Fatalf("replay status = %d, want 201", second.StatusCode)
	}
	if second.Header.Get("Idempotency-Replayed") != "true" {
		t.Error("expected Idempotency-Replayed header on the replayed response")
	}
	if second.Header.Get("Location") != first.Header.Get("Location") {
		t.Errorf("replay Location = %q, want %q", second.Header.Get("Location"), first.Header.Get("Location"))
	}
	firstBody, _ := io.ReadAll(first.Body)
	secondBody, _ := io.ReadAll(second.Body)
	if !bytes.Equal(firstBody, secondBody) {
		t.Errorf("replay body differs from the original:\n%q\n%q", secondBody, firstBody)
	}
}

func TestIdempotentReplayRequiresCurrentWritePermission(t *testing.T) {
	t.Parallel()
	srv, writer, issuer := newTestServer(t)
	first := doIdempotent(t, srv, writer, "permission-change", `{"name":"alpha"}`)
	defer first.Body.Close()
	if first.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", first.StatusCode)
	}
	reader, err := issuer.Mint("tester", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	retry := doIdempotent(t, srv, reader, "permission-change", `{"name":"alpha"}`)
	defer retry.Body.Close()
	if retry.StatusCode != http.StatusForbidden {
		t.Fatalf("retry after permission removal = %d, want 403", retry.StatusCode)
	}
	if retry.Header.Get("Idempotency-Replayed") != "" {
		t.Fatal("stored response was replayed without write permission")
	}
}

func TestIdempotencyKeyConflictOnDifferentBody(t *testing.T) {
	t.Parallel()
	srv, token, _ := newTestServer(t)

	first := doIdempotent(t, srv, token, "conflict-key", `{"name":"alpha"}`)
	defer first.Body.Close()
	if first.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(first.Body)
		t.Fatalf("create status = %d, want 201, body=%s", first.StatusCode, body)
	}

	second := doIdempotent(t, srv, token, "conflict-key", `{"name":"beta"}`)
	defer second.Body.Close()
	if second.StatusCode != http.StatusConflict {
		t.Fatalf("reuse status = %d, want 409", second.StatusCode)
	}
	if ct := second.Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("content-type = %q, want application/problem+json", ct)
	}
}

func TestConcurrentIdempotentCreateMakesOneWidget(t *testing.T) {
	t.Parallel()
	srv, token, _ := newTestServer(t)

	const n = 6
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/widgets", strings.NewReader(`{"name":"race"}`))
			if err != nil {
				codes[i] = -1
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Idempotency-Key", "concurrent-key")
			resp, err := srv.Client().Do(req)
			if err != nil {
				codes[i] = -1
				return
			}
			codes[i] = resp.StatusCode
			resp.Body.Close()
		}()
	}
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusCreated {
			t.Errorf("request %d code = %d, want 201", i, code)
		}
	}

	list := do(t, srv, http.MethodGet, "/v1/widgets", "", "")
	defer list.Body.Close()
	body, _ := io.ReadAll(list.Body)
	if !strings.Contains(string(body), `"total":1`) {
		t.Errorf("expected exactly one widget, got: %s", body)
	}
}

func TestIdempotencyKeyIsScopedToPrincipal(t *testing.T) {
	t.Parallel()
	srv, tokenA, issuer := newTestServer(t)
	tokenB, err := issuer.Mint("other", []string{"admin"}, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	first := doIdempotent(t, srv, tokenA, "shared-key", `{"name":"from-a"}`)
	defer first.Body.Close()
	if first.StatusCode != http.StatusCreated {
		t.Fatalf("first create status = %d, want 201", first.StatusCode)
	}
	firstBody, _ := io.ReadAll(first.Body)

	// Same key, different caller, different body. Before the key was scoped
	// this was a 409 (A's stored hash) or A's response replayed to B.
	second := doIdempotent(t, srv, tokenB, "shared-key", `{"name":"from-b"}`)
	defer second.Body.Close()
	if second.StatusCode != http.StatusCreated {
		t.Fatalf("second create status = %d, want 201", second.StatusCode)
	}
	secondBody, _ := io.ReadAll(second.Body)
	if bytes.Equal(firstBody, secondBody) {
		t.Fatalf("second caller received the first caller's stored response: %s", secondBody)
	}
	if !strings.Contains(string(secondBody), `"from-b"`) {
		t.Fatalf("second response = %s, want the second caller's own widget", secondBody)
	}
}

func createWidgetForIdempotency(t *testing.T, srv *httptest.Server, token, name string) string {
	t.Helper()
	resp := do(t, srv, http.MethodPost, "/v1/widgets", token, `{"name":"`+name+`"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("setup create = %d %s", resp.StatusCode, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	return "/v1/widgets/" + created.ID
}

func doWithIdempotencyKey(t *testing.T, srv *httptest.Server, method, path, token, key, body string) *http.Response {
	t.Helper()
	return doWithHeaders(t, srv, method, path, token, body, map[string]string{"Idempotency-Key": key})
}

// Update replays the original response for a repeated key, and returns 409
// when the same key arrives with a different body.
func TestUpdateIdempotentReplayAndConflict(t *testing.T) {
	t.Parallel()
	srv, token, _ := newTestServer(t)
	path := createWidgetForIdempotency(t, srv, token, "alpha")
	body := `{"name":"beta","status":"archived"}`

	first := doWithIdempotencyKey(t, srv, http.MethodPut, path, token, "update-key", body)
	defer first.Body.Close()
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first update = %d", first.StatusCode)
	}
	firstBody, _ := io.ReadAll(first.Body)

	replay := doWithIdempotencyKey(t, srv, http.MethodPut, path, token, "update-key", body)
	defer replay.Body.Close()
	if replay.StatusCode != http.StatusOK {
		t.Fatalf("replay = %d, want 200", replay.StatusCode)
	}
	if replay.Header.Get("Idempotency-Replayed") != "true" {
		t.Error("replay missing Idempotency-Replayed header")
	}
	replayBody, _ := io.ReadAll(replay.Body)
	if !bytes.Equal(firstBody, replayBody) {
		t.Errorf("replay body = %s, want %s", replayBody, firstBody)
	}

	conflict := doWithIdempotencyKey(t, srv, http.MethodPut, path, token, "update-key", `{"name":"gamma"}`)
	defer conflict.Body.Close()
	if conflict.StatusCode != http.StatusConflict {
		t.Fatalf("different body = %d, want 409", conflict.StatusCode)
	}

	// The conflicting request must not have changed the stored widget.
	read := do(t, srv, http.MethodGet, path, "", "")
	defer read.Body.Close()
	readBody, _ := io.ReadAll(read.Body)
	if !strings.Contains(string(readBody), `"name":"beta"`) {
		t.Fatalf("widget changed after a 409: %s", readBody)
	}
}

// Delete replays the stored 204 for a repeated key while the widget is gone; a
// fresh key against the same path is a normal 404.
func TestDeleteIdempotentReplayAndFreshKey404(t *testing.T) {
	t.Parallel()
	srv, token, _ := newTestServer(t)
	path := createWidgetForIdempotency(t, srv, token, "alpha")

	first := doWithIdempotencyKey(t, srv, http.MethodDelete, path, token, "delete-key", "")
	defer first.Body.Close()
	if first.StatusCode != http.StatusNoContent {
		t.Fatalf("first delete = %d, want 204", first.StatusCode)
	}

	replay := doWithIdempotencyKey(t, srv, http.MethodDelete, path, token, "delete-key", "")
	defer replay.Body.Close()
	if replay.StatusCode != http.StatusNoContent {
		t.Fatalf("replay = %d, want 204", replay.StatusCode)
	}
	if replay.Header.Get("Idempotency-Replayed") != "true" {
		t.Error("replay missing Idempotency-Replayed header")
	}

	fresh := doWithIdempotencyKey(t, srv, http.MethodDelete, path, token, "another-delete-key", "")
	defer fresh.Body.Close()
	if fresh.StatusCode != http.StatusNotFound {
		t.Fatalf("new-key delete of a missing widget = %d, want 404", fresh.StatusCode)
	}
}

// A delete that fails with 404 does not keep the key.
func TestFailedIdempotentDeleteReleasesKey(t *testing.T) {
	t.Parallel()
	srv, token, _ := newTestServer(t)
	path := createWidgetForIdempotency(t, srv, token, "alpha")
	missing := "/v1/widgets/" + uuid.NewString()

	first := doWithIdempotencyKey(t, srv, http.MethodDelete, missing, token, "released-delete-key", "")
	defer first.Body.Close()
	if first.StatusCode != http.StatusNotFound {
		t.Fatalf("delete missing widget = %d, want 404", first.StatusCode)
	}
	retry := doWithIdempotencyKey(t, srv, http.MethodDelete, path, token, "released-delete-key", "")
	defer retry.Body.Close()
	if retry.StatusCode != http.StatusNoContent {
		t.Fatalf("retry with the released key = %d, want 204", retry.StatusCode)
	}
}
