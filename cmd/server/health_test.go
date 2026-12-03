package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/middleware"
)

// discardLogger silences the handler's log lines; declared once so the
// tests share it.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakePinger is a local database double: it fails while down, and comes
// back the moment the test clears it, so the health check's recovery
// path is exercised without a real Postgres.
type fakePinger struct {
	err error
}

func (p *fakePinger) PingContext(context.Context) error { return p.err }

// fakeRateLimitState lets a test present the shared limiter in a given
// state without building a real Redis double here.
type fakeRateLimitState struct {
	state middleware.RateLimitState
	ok    bool
}

func (f fakeRateLimitState) SharedRateLimitState() (middleware.RateLimitState, bool) {
	return f.state, f.ok
}

func healthBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("health body is not JSON: %v: %s", err, body)
	}
	return out
}

// The database unreachable is a 503, and the body must not leak the
// driver's error (host names, users, ports). Recovery returns 200
// without an operator doing anything.
func TestHealthReflectsDatabaseAndRecovers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &fakePinger{err: errors.New("dial tcp db.internal.example:5432: connect: connection refused")}
	r := gin.New()
	r.GET("/health", healthHandler(db, nil, discardLogger()))

	// Down: 503, no connection detail in the body.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("down health = %d, want 503", w.Code)
	}
	body := w.Body.String()
	for _, secret := range []string{"db.internal.example", "5432", "connection refused"} {
		if strings.Contains(body, secret) {
			t.Fatalf("health body leaks %q: %s", secret, body)
		}
	}
	if got := healthBody(t, []byte(body))["checks"].(map[string]any)["database"]; got != "error" {
		t.Fatalf("database check = %v, want error", got)
	}

	// Recovered: 200.
	db.err = nil
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("recovered health = %d, want 200", w.Code)
	}
	if got := healthBody(t, w.Body.Bytes())["checks"].(map[string]any)["database"]; got != "ok" {
		t.Fatalf("database check = %v, want ok", got)
	}
}

// A degraded shared limiter is visible in /health but is not a 503: the
// process is still serving and still limiting.
func TestHealthReportsRateLimitStateWithoutFailing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &fakePinger{}
	rl := fakeRateLimitState{ok: true, state: middleware.RateLimitState{Mode: "degraded", Degraded: true}}
	r := gin.New()
	r.GET("/health", healthHandler(db, rl, discardLogger()))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("health with a degraded limiter = %d, want 200 (still serving)", w.Code)
	}
	checks := healthBody(t, w.Body.Bytes())["checks"].(map[string]any)
	if checks["rate_limit"] != "degraded" {
		t.Fatalf("rate_limit check = %v, want degraded", checks["rate_limit"])
	}
}

// With no shared limiter configured (pure in-memory), the health body
// is the baseline shape: no rate_limit check is invented.
func TestHealthOmitsRateLimitWhenMemoryOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &fakePinger{}
	rl := fakeRateLimitState{ok: false}
	r := gin.New()
	r.GET("/health", healthHandler(db, rl, discardLogger()))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("health = %d, want 200", w.Code)
	}
	checks := healthBody(t, w.Body.Bytes())["checks"].(map[string]any)
	if _, present := checks["rate_limit"]; present {
		t.Fatalf("rate_limit present for a memory-only limiter: %v", checks)
	}
	if checks["database"] != "ok" {
		t.Fatalf("database check = %v, want ok", checks["database"])
	}
}
