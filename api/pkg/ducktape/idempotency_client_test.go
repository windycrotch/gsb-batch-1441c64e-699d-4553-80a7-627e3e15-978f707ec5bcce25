package ducktape

import (
	"encoding/json"
	"io"
	"iter"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestAppendIdempotentHeader(t *testing.T) {
	var gotKey string
	var gotCount atomic.Int32
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get(IdempotencyKeyHeader)
		gotCount.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_ = json.NewEncoder(w).Encode(AppendResponse{RowsAppended: 1, IdempotencyKey: gotKey})
	})
	client := NewClient(server.URL)
	rows := func(yield func(RowMessageResult) bool) {
		yield(RowMessageResult{Row: RowMessage{Values: []any{1}}})
	}
	decode := func(b []byte) (*AppendResponse, error) {
		var r AppendResponse
		return &r, json.Unmarshal(b, &r)
	}

	// A non-empty key is forwarded in the dedicated header.
	resp, err := client.AppendIdempotent(t.Context(), "abc-123", "dsn", "db", "main", "t", rows, marshalRow, decode)
	if err != nil {
		t.Fatalf("AppendIdempotent: %v", err)
	}
	if gotKey != "abc-123" {
		t.Fatalf("expected idempotency header abc-123, got %q", gotKey)
	}
	if resp.IdempotencyKey != "abc-123" {
		t.Fatalf("expected echoed key, got %q", resp.IdempotencyKey)
	}

	// The legacy Append path (empty key) must not send the header.
	if _, err := client.Append(t.Context(), "dsn", "db", "main", "t", rows, marshalRow, decode); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if gotKey != "" {
		t.Fatalf("expected no idempotency header for keyless append, got %q", gotKey)
	}
	if gotCount.Load() != 2 {
		t.Fatalf("expected two requests, got %d", gotCount.Load())
	}
}

func TestAppendWithRetryStopsOnNonRetryable(t *testing.T) {
	var calls atomic.Int32
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		errMsg := "permanent content error"
		_ = json.NewEncoder(w).Encode(AppendResponse{Retryable: false, Error: &errMsg})
	})
	client := NewClient(server.URL)
	rows := func() iter.Seq[RowMessageResult] {
		return func(yield func(RowMessageResult) bool) {
			yield(RowMessageResult{Row: RowMessage{Values: []any{1}}})
		}
	}
	resp, err := client.AppendWithRetry(t.Context(), 5, "k", "dsn", "db", "main", "t",
		rows, marshalRow, func(b []byte) (*AppendResponse, error) {
			var r AppendResponse
			return &r, json.Unmarshal(b, &r)
		})
	if err != nil {
		t.Fatalf("a parsed non-retryable response should return without transport error: %v", err)
	}
	if resp == nil || resp.Error == nil || resp.Retryable {
		t.Fatalf("expected a non-retryable error response, got %+v", resp)
	}
	if calls.Load() != 1 {
		t.Fatalf("non-retryable errors must not be retried; server saw %d calls", calls.Load())
	}
}

func TestAppendWithRetryRetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			errMsg := "draining"
			_ = json.NewEncoder(w).Encode(AppendResponse{Retryable: true, Error: &errMsg})
			return
		}
		_ = json.NewEncoder(w).Encode(AppendResponse{RowsAppended: 2})
	})
	client := NewClient(server.URL)
	// Keep backoff negligible so the test stays fast.
	old := defaultAppendRetryBackoff
	defaultAppendRetryBackoff = 1
	t.Cleanup(func() { defaultAppendRetryBackoff = old })

	rows := func() iter.Seq[RowMessageResult] {
		return func(yield func(RowMessageResult) bool) {
			yield(RowMessageResult{Row: RowMessage{Values: []any{1}}})
			yield(RowMessageResult{Row: RowMessage{Values: []any{2}}})
		}
	}
	resp, err := client.AppendWithRetry(t.Context(), 5, "k", "dsn", "db", "main", "t",
		rows, marshalRow, func(b []byte) (*AppendResponse, error) {
			var r AppendResponse
			return &r, json.Unmarshal(b, &r)
		})
	if err != nil {
		t.Fatalf("expected eventual success, got %v", err)
	}
	if resp.RowsAppended != 2 || resp.Error != nil {
		t.Fatalf("unexpected final response: %+v", resp)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 attempts (2 failures + success), got %d", calls.Load())
	}
}

func TestAppendWithRetryExhaustsAttempts(t *testing.T) {
	var calls atomic.Int32
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
		errMsg := "still draining"
		_ = json.NewEncoder(w).Encode(AppendResponse{Retryable: true, Error: &errMsg})
	})
	client := NewClient(server.URL)
	old := defaultAppendRetryBackoff
	defaultAppendRetryBackoff = 1
	t.Cleanup(func() { defaultAppendRetryBackoff = old })

	rows := func() iter.Seq[RowMessageResult] {
		return func(yield func(RowMessageResult) bool) { yield(RowMessageResult{Row: RowMessage{Values: []any{1}}}) }
	}
	_, err := client.AppendWithRetry(t.Context(), 3, "k", "dsn", "db", "main", "t",
		rows, marshalRow, func(b []byte) (*AppendResponse, error) {
			var r AppendResponse
			return &r, json.Unmarshal(b, &r)
		})
	if err == nil {
		t.Fatal("expected an error after exhausting attempts")
	}
	if calls.Load() != 3 {
		t.Fatalf("expected exactly maxAttempts=3 calls, got %d", calls.Load())
	}
}
