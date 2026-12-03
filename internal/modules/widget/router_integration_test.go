//go:build integration

package widget_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/y0f/gophling/v2/internal/auth"
	//forge:begin idempotency
	"github.com/y0f/gophling/v2/internal/idempotency"
	//forge:end idempotency
	"github.com/y0f/gophling/v2/internal/modules/widget"
	"github.com/y0f/gophling/v2/internal/observability"
	"github.com/y0f/gophling/v2/internal/server"
	"github.com/y0f/gophling/v2/internal/testutil"
)

// newRouterServer serves the widget API through the real router, so requests
// pass the OpenAPI validator and the authenticator as they do in production.
func newRouterServer(t *testing.T) (*httptest.Server, *auth.DevIssuer, *pgxpool.Pool) {
	t.Helper()
	pool := testutil.NewDB(t)
	tel, err := observability.Setup(context.Background(), observability.TelemetryConfig{ServiceName: "widget-test"})
	if err != nil {
		t.Fatal(err)
	}
	verifier, issuer, err := auth.NewVerifier(context.Background(), auth.Settings{Issuer: "forge", Audience: "forge"}, true)
	if err != nil {
		t.Fatal(err)
	}
	h := widget.NewHandler(widget.NewService(widget.NewRepository(pool)))
	//forge:begin idempotency
	h.EnableIdempotency(idempotency.NewStore(pool, time.Hour))
	//forge:end idempotency
	router, err := server.NewRouter(server.RouterDeps{
		Logger: slog.New(slog.DiscardHandler), Telemetry: tel, Health: server.NewHealth(pool),
		Authenticator: auth.NewAuthenticator(verifier), API: h,
		Config: server.RouterConfig{RateLimitPerSecond: 1000, RateLimitBurst: 1000, MaxBodyBytes: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return srv, issuer, pool
}

func send(t *testing.T, srv *httptest.Server, method, path, token, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

func mint(t *testing.T, issuer *auth.DevIssuer, subject string) string {
	t.Helper()
	token, err := issuer.Mint(subject, []string{"admin"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

//forge:begin idempotency

// Idempotency keys are scoped to the token's subject. A token without one must
// not share a namespace with every other such token, where one caller would be
// served another's stored create.
func TestIdempotencyKeyRequiresASubject(t *testing.T) {
	t.Parallel()
	srv, issuer, pool := newRouterServer(t)
	token := mint(t, issuer, "")

	resp, body := send(t, srv, http.MethodPost, "/v1/widgets", token, `{"name":"x"}`, map[string]string{"Idempotency-Key": "1"})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "subject (sub) claim") {
		t.Fatalf("subject-less idempotent create = %d %s, want 400 asking for a subject (sub) claim", resp.StatusCode, body)
	}
	var n int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM widgets").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d widgets created, want 0", n)
	}
}

func countOutbox(t *testing.T, pool *pgxpool.Pool, id string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		"SELECT count(*) FROM outbox_messages WHERE aggregate_id = $1", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func createWidgetPath(t *testing.T, srv *httptest.Server, token, name string) (id, path string) {
	t.Helper()
	resp, body := send(t, srv, http.MethodPost, "/v1/widgets", token, `{"name":"`+name+`"}`, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup create = %d %s", resp.StatusCode, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	return created.ID, "/v1/widgets/" + created.ID
}

// A replayed update returns the original status and body with the replay
// header, changes no row, and enqueues no second event.
func TestUpdateIdempotentReplay(t *testing.T) {
	t.Parallel()
	srv, issuer, pool := newRouterServer(t)
	token := mint(t, issuer, "u")
	id, path := createWidgetPath(t, srv, token, "alpha")

	body := `{"name":"beta","description":"d","status":"archived"}`
	first, firstBody := send(t, srv, http.MethodPut, path, token, body, map[string]string{"Idempotency-Key": "upd-1"})
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first update = %d %s", first.StatusCode, firstBody)
	}
	if first.Header.Get("Idempotency-Replayed") != "" {
		t.Fatal("first response must not be marked as a replay")
	}

	replay, replayBody := send(t, srv, http.MethodPut, path, token, body, map[string]string{"Idempotency-Key": "upd-1"})
	if replay.StatusCode != http.StatusOK {
		t.Fatalf("replay = %d %s, want 200", replay.StatusCode, replayBody)
	}
	if replay.Header.Get("Idempotency-Replayed") != "true" {
		t.Fatal("replay missing Idempotency-Replayed header")
	}
	if replayBody != firstBody {
		t.Fatalf("replay body = %s, want %s", replayBody, firstBody)
	}

	// A same-key retry with a different body is a 409 and changes nothing.
	conflict, _ := send(t, srv, http.MethodPut, path, token, `{"name":"gamma"}`, map[string]string{"Idempotency-Key": "upd-1"})
	if conflict.StatusCode != http.StatusConflict {
		t.Fatalf("different body = %d, want 409", conflict.StatusCode)
	}

	if n := countOutbox(t, pool, id); n != 2 { // created + one updated
		t.Fatalf("outbox rows = %d, want 2", n)
	}
	resp, current := send(t, srv, http.MethodGet, path, "", "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(current, `"name":"beta"`) {
		t.Fatalf("widget state after replay/conflict = %d %s", resp.StatusCode, current)
	}
}

// Concurrent updates with one key all succeed: one executes, the rest replay,
// and the outbox holds a single update event.
func TestConcurrentIdempotentUpdateExecutesOnce(t *testing.T) {
	t.Parallel()
	srv, issuer, pool := newRouterServer(t)
	token := mint(t, issuer, "u")
	id, path := createWidgetPath(t, srv, token, "alpha")

	const n = 6
	var wg sync.WaitGroup
	codes := make([]int, n)
	replayed := make([]bool, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPut, srv.URL+path, strings.NewReader(`{"name":"beta"}`))
			if err != nil {
				codes[i] = -1
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Idempotency-Key", "concurrent-update")
			resp, err := srv.Client().Do(req)
			if err != nil {
				codes[i] = -1
				return
			}
			codes[i] = resp.StatusCode
			replayed[i] = resp.Header.Get("Idempotency-Replayed") == "true"
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}()
	}
	wg.Wait()

	replayCount := 0
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("request %d code = %d, want 200", i, code)
		}
		if replayed[i] {
			replayCount++
		}
	}
	if replayCount != n-1 {
		t.Errorf("replayed %d requests, want %d", replayCount, n-1)
	}
	if n := countOutbox(t, pool, id); n != 2 {
		t.Fatalf("outbox rows = %d, want 2", n)
	}
}

// A failed idempotent update (missing widget) releases the key: the same key
// later drives a real update successfully.
func TestIdempotentUpdateOfMissingWidgetReleasesKey(t *testing.T) {
	t.Parallel()
	srv, issuer, _ := newRouterServer(t)
	token := mint(t, issuer, "u")

	missing := "/v1/widgets/" + uuid.NewString()
	resp, _ := send(t, srv, http.MethodPut, missing, token, `{"name":"x"}`, map[string]string{"Idempotency-Key": "upd-missing"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("update missing = %d, want 404", resp.StatusCode)
	}

	_, path := createWidgetPath(t, srv, token, "alpha")
	resp, body := send(t, srv, http.MethodPut, path, token, `{"name":"beta"}`, map[string]string{"Idempotency-Key": "upd-missing"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retry with released key = %d %s, want 200", resp.StatusCode, body)
	}
}

// Replaying a delete returns the stored 204 even though the widget is gone, and
// emits one deletion event. A new key still gets a 404 for the missing widget.
func TestDeleteIdempotentReplayAndNewKey404(t *testing.T) {
	t.Parallel()
	srv, issuer, pool := newRouterServer(t)
	token := mint(t, issuer, "u")
	id, path := createWidgetPath(t, srv, token, "alpha")

	first, _ := send(t, srv, http.MethodDelete, path, token, "", map[string]string{"Idempotency-Key": "del-1"})
	if first.StatusCode != http.StatusNoContent {
		t.Fatalf("first delete = %d, want 204", first.StatusCode)
	}
	replay, replayBody := send(t, srv, http.MethodDelete, path, token, "", map[string]string{"Idempotency-Key": "del-1"})
	if replay.StatusCode != http.StatusNoContent {
		t.Fatalf("replay = %d %s, want 204", replay.StatusCode, replayBody)
	}
	if replay.Header.Get("Idempotency-Replayed") != "true" {
		t.Fatal("replay missing Idempotency-Replayed header")
	}
	if replayBody != "" {
		t.Fatalf("204 replay must have no body, got %q", replayBody)
	}
	got, _ := send(t, srv, http.MethodGet, path, "", "", nil)
	if got.StatusCode != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", got.StatusCode)
	}
	// A different key is a fresh request against a missing widget: 404, not 204.
	other, _ := send(t, srv, http.MethodDelete, path, token, "", map[string]string{"Idempotency-Key": "del-2"})
	if other.StatusCode != http.StatusNotFound {
		t.Fatalf("new-key delete of missing widget = %d, want 404", other.StatusCode)
	}
	if n := countOutbox(t, pool, id); n != 2 { // created + one deleted
		t.Fatalf("outbox rows = %d, want 2", n)
	}
}

// Concurrent deletes with one key: one executes, the others replay the 204.
func TestConcurrentIdempotentDeleteExecutesOnce(t *testing.T) {
	t.Parallel()
	srv, issuer, pool := newRouterServer(t)
	token := mint(t, issuer, "u")
	id, path := createWidgetPath(t, srv, token, "alpha")

	const n = 6
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodDelete, srv.URL+path, nil)
			if err != nil {
				codes[i] = -1
				return
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Idempotency-Key", "concurrent-delete")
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
		if code != http.StatusNoContent {
			t.Errorf("request %d code = %d, want 204", i, code)
		}
	}
	if n := countOutbox(t, pool, id); n != 2 {
		t.Fatalf("outbox rows = %d, want 2", n)
	}
}

// A 404 delete must not occupy the key: retrying it once the widget exists
// performs the deletion.
func TestIdempotentDeleteOfMissingWidgetReleasesKey(t *testing.T) {
	t.Parallel()
	srv, issuer, _ := newRouterServer(t)
	token := mint(t, issuer, "u")

	missing := "/v1/widgets/" + uuid.NewString()
	resp, _ := send(t, srv, http.MethodDelete, missing, token, "", map[string]string{"Idempotency-Key": "del-missing"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete missing = %d, want 404", resp.StatusCode)
	}
	_, path := createWidgetPath(t, srv, token, "alpha")
	resp, _ = send(t, srv, http.MethodDelete, path, token, "", map[string]string{"Idempotency-Key": "del-missing"})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("retry with released key = %d, want 204", resp.StatusCode)
	}
}

// The same header value used by two different callers names two independent
// keys: each performs its own write and sees its own response.
func TestIdempotencyKeyOnUpdateIsScopedToPrincipal(t *testing.T) {
	t.Parallel()
	srv, issuer, pool := newRouterServer(t)
	tokenA := mint(t, issuer, "alice")
	tokenB, err := issuer.Mint("bob", []string{"admin"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	_, pathA := createWidgetPath(t, srv, tokenA, "a-widget")
	_, pathB := createWidgetPath(t, srv, tokenB, "b-widget")

	respA, bodyA := send(t, srv, http.MethodPut, pathA, tokenA, `{"name":"from-a"}`, map[string]string{"Idempotency-Key": "shared"})
	if respA.StatusCode != http.StatusOK {
		t.Fatalf("alice update = %d %s", respA.StatusCode, bodyA)
	}
	respB, bodyB := send(t, srv, http.MethodPut, pathB, tokenB, `{"name":"from-b"}`, map[string]string{"Idempotency-Key": "shared"})
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("bob update = %d %s, want independent 200", respB.StatusCode, bodyB)
	}
	if !strings.Contains(bodyB, "from-b") || strings.Contains(bodyB, "from-a") {
		t.Fatalf("bob received alice's response: %s", bodyB)
	}
	var widgets int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM widgets").Scan(&widgets); err != nil {
		t.Fatal(err)
	}
	if widgets != 2 {
		t.Fatalf("widgets = %d, want 2", widgets)
	}
}

//forge:end idempotency

// A body must be exactly one JSON document: a second value or trailing bytes
// mean a truncated or concatenated payload, not a valid request.
func TestRejectsTrailingDataAfterTheJSONBody(t *testing.T) {
	t.Parallel()
	srv, issuer, _ := newRouterServer(t)
	token := mint(t, issuer, "u")

	resp, body := send(t, srv, http.MethodPost, "/v1/widgets", token, `{"name":"a"}`, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup create = %d %s", resp.StatusCode, body)
	}
	var created struct{ ID string }
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}

	cases := []struct{ name, method, path, body string }{
		{"replace with every field and trailing garbage", http.MethodPut, "/v1/widgets/" + created.ID, `{"name":"a","description":"","status":"active"}xyz`},
		{"replace with trailing garbage", http.MethodPut, "/v1/widgets/" + created.ID, `{"name":"a"}xyz`},
		{"create with two objects", http.MethodPost, "/v1/widgets", `{"name":"a"} {"name":"b"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := send(t, srv, tc.method, tc.path, token, tc.body, nil)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s %s = %d %s, want 400", tc.method, tc.path, resp.StatusCode, body)
			}
		})
	}
}

// Every skipped row is still read, so the offset is capped by the contract.
func TestListRejectsAnOffsetBeyondTheMaximum(t *testing.T) {
	t.Parallel()
	srv, issuer, _ := newRouterServer(t)
	token := mint(t, issuer, "u")

	if resp, body := send(t, srv, http.MethodGet, "/v1/widgets?offset=10000", token, "", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("offset=10000 = %d %s, want 200", resp.StatusCode, body)
	}
	if resp, body := send(t, srv, http.MethodGet, "/v1/widgets?offset=2147483647", token, "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("offset=2147483647 = %d %s, want 400", resp.StatusCode, body)
	}
}

// The list order (created_at DESC, id DESC) must be served by an index, so a
// page does not sort the whole table.
func TestListPageIsReadFromTheIndex(t *testing.T) {
	t.Parallel()
	pool := testutil.NewDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO widgets (name) SELECT 'w' || g FROM generate_series(1, 20000) g`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "ANALYZE widgets"); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, "EXPLAIN SELECT * FROM widgets ORDER BY created_at DESC, id DESC LIMIT 20 OFFSET 0")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "widgets_created_at_idx") || strings.Contains(joined, "Sort") {
		t.Errorf("list page is not an ordered index scan:\n%s", joined)
	}
}
