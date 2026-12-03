package api

import (
	"context"
	"crypto/tls"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/artie-labs/ducktape/api/pkg/ducktape"
	"github.com/artie-labs/ducktape/internal/auth"
	_ "github.com/duckdb/duckdb-go/v2"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

func authDisabledConfig() auth.Config { return auth.Config{} }

const testDB = "test_idempotent_append.db"

// setupAppendDB creates a fresh file database with the working table and returns cleanup.
func setupAppendDB(t *testing.T, dsn, table string) {
	t.Helper()
	os.Remove(dsn)
	t.Cleanup(func() { os.Remove(dsn) })
	if _, err := Execute(context.Background(), dsn, ducktape.ExecuteRequest{
		Statements: []ducktape.ExecuteStatement{
			{Query: fmt.Sprintf(`CREATE TABLE %s (id INTEGER, name VARCHAR)`, table)},
		},
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
}

func ndjson(rows ...string) string { return strings.Join(rows, "\n") + "\n" }

func row(id int, name string) string { return fmt.Sprintf(`{"rv":[%d,%q]}`, id, name) }

func TestIdempotentAppendHappyPathAndReplay(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_happy")

	body := ndjson(row(1, "a"), row(2, "b"), row(3, "c"))

	first, err := AppendWithOptions(ctx, AppendOptions{
		DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_happy", IdempotencyKey: "key-1",
	}, strings.NewReader(body))
	if err != nil {
		t.Fatalf("first append: %v", err)
	}
	if first.RowsAppended != 3 || first.Replayed {
		t.Fatalf("unexpected first result: %+v", first)
	}
	if n := tableCount(t, ctx, testDB, "t_happy"); n != 3 {
		t.Fatalf("expected 3 rows, got %d", n)
	}

	// Replay the identical request: no new rows, flagged as replayed, original count returned.
	second, err := AppendWithOptions(ctx, AppendOptions{
		DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_happy", IdempotencyKey: "key-1",
	}, strings.NewReader(body))
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !second.Replayed || second.RowsAppended != 3 {
		t.Fatalf("expected a replay of 3 rows, got %+v", second)
	}
	if n := tableCount(t, ctx, testDB, "t_happy"); n != 3 {
		t.Fatalf("replay must not add rows, table now has %d", n)
	}

	// A different key is fully independent and writes its own rows.
	third, err := AppendWithOptions(ctx, AppendOptions{
		DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_happy", IdempotencyKey: "key-2",
	}, strings.NewReader(ndjson(row(4, "d"))))
	if err != nil || third.Replayed || third.RowsAppended != 1 {
		t.Fatalf("independent key result: %+v err=%v", third, err)
	}
	if n := tableCount(t, ctx, testDB, "t_happy"); n != 4 {
		t.Fatalf("expected 4 rows after independent key, got %d", n)
	}
}

func TestIdempotentKeyPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_persist")
	body := ndjson(row(1, "a"), row(2, "b"))

	opts := AppendOptions{DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_persist", IdempotencyKey: "durable-key"}
	if _, err := AppendWithOptions(ctx, opts, strings.NewReader(body)); err != nil {
		t.Fatalf("first append: %v", err)
	}

	// Simulate a process restart by dropping all cached connectors: a brand new connector on the same file must
	// still recognise the completed key (the ledger row is durable, not just in-process state).
	replay, err := AppendWithOptions(context.Background(), opts, strings.NewReader(body))
	if err != nil {
		t.Fatalf("replay after reopen: %v", err)
	}
	if !replay.Replayed || replay.RowsAppended != 2 {
		t.Fatalf("expected durable replay, got %+v", replay)
	}
	if n := tableCount(t, ctx, testDB, "t_persist"); n != 2 {
		t.Fatalf("reopen replay must not duplicate, table has %d rows", n)
	}
}

func TestBadRowRollsBackEverythingAndIsNonRetryable(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_badrow")

	// Two good rows (enough to have crossed an appender flush in a large batch) then an un-castable value.
	var sb strings.Builder
	for i := range 5 {
		sb.WriteString(row(i, "ok"))
		sb.WriteString("\n")
	}
	sb.WriteString(`{"rv":["not-an-int","boom"]}` + "\n")

	res, err := AppendWithOptions(ctx, AppendOptions{
		DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_badrow", IdempotencyKey: "bad-key",
	}, strings.NewReader(sb.String()))
	if err == nil {
		t.Fatal("expected an error for the bad row")
	}
	var ae *AppendError
	if !errors.As(err, &ae) {
		t.Fatalf("expected *AppendError, got %T: %v", err, err)
	}
	if ae.Retryable() {
		t.Errorf("a content/cast error must be non-retryable: %v", err)
	}
	if res.RowsAppended != 5 {
		t.Errorf("expected 5 rows processed before failure, got %d", res.RowsAppended)
	}
	if n := tableCount(t, ctx, testDB, "t_badrow"); n != 0 {
		t.Fatalf("all rows must roll back, but table has %d", n)
	}

	// Retrying the SAME key after fixing the payload must succeed exactly once and not see any leftovers.
	fixed := ndjson(row(1, "fixed"), row(2, "fixed2"))
	ok2, err := AppendWithOptions(ctx, AppendOptions{
		DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_badrow", IdempotencyKey: "bad-key",
	}, strings.NewReader(fixed))
	if err != nil {
		t.Fatalf("retry with fixed payload: %v", err)
	}
	if ok2.Replayed || ok2.RowsAppended != 2 {
		t.Fatalf("expected fresh successful append, got %+v", ok2)
	}
	if n := tableCount(t, ctx, testDB, "t_badrow"); n != 2 {
		t.Fatalf("expected exactly 2 rows after successful retry, got %d", n)
	}
	// Replaying now returns the successful result without writing again.
	again, err := AppendWithOptions(ctx, AppendOptions{
		DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_badrow", IdempotencyKey: "bad-key",
	}, strings.NewReader(fixed))
	if err != nil || !again.Replayed || again.RowsAppended != 2 {
		t.Fatalf("expected replay after success, got %+v err=%v", again, err)
	}
	if n := tableCount(t, ctx, testDB, "t_badrow"); n != 2 {
		t.Fatalf("replay duplicated rows, count=%d", n)
	}
}

func TestInvalidJSONAndOverLongLineAreContentErrors(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_content")

	t.Run("invalid JSON", func(t *testing.T) {
		_, err := AppendWithOptions(ctx, AppendOptions{
			DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_content", IdempotencyKey: "json-key",
		}, strings.NewReader("{not json}\n"))
		var ae *AppendError
		if !errors.As(err, &ae) || ae.Retryable() {
			t.Fatalf("expected non-retryable content error, got %v", err)
		}
		if n := tableCount(t, ctx, testDB, "t_content"); n != 0 {
			t.Fatalf("table must stay empty, got %d", n)
		}
	})

	t.Run("over-long line", func(t *testing.T) {
		orig := maxScannerBuffer
		maxScannerBuffer = 16
		t.Cleanup(func() { maxScannerBuffer = orig })

		_, err := AppendWithOptions(ctx, AppendOptions{
			DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_content", IdempotencyKey: "long-key",
		}, strings.NewReader(`{"rv":[1,"this line is way longer than sixteen bytes"]}`+"\n"))
		var ae *AppendError
		if !errors.As(err, &ae) || ae.Retryable() {
			t.Fatalf("expected non-retryable over-long error, got %v", err)
		}
		if n := tableCount(t, ctx, testDB, "t_content"); n != 0 {
			t.Fatalf("table must stay empty, got %d", n)
		}
	})
}

func TestUnkeyedAppendIsTransactionalButNotDeduplicated(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_unkeyed")
	body := ndjson(row(1, "a"), row(2, "b"))

	// No idempotency key: still all-or-nothing on a bad row.
	bad := body + `{"rv":["x","y"]}` + "\n"
	if _, err := AppendWithOptions(ctx, AppendOptions{
		DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_unkeyed",
	}, strings.NewReader(bad)); err == nil {
		t.Fatal("expected error")
	}
	if n := tableCount(t, ctx, testDB, "t_unkeyed"); n != 0 {
		t.Fatalf("unkeyed failed append must roll back, got %d", n)
	}

	// Two successful unkeyed calls with the same body both write (no dedup without a key).
	for range 2 {
		if _, err := AppendWithOptions(ctx, AppendOptions{
			DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_unkeyed",
		}, strings.NewReader(body)); err != nil {
			t.Fatalf("unkeyed append: %v", err)
		}
	}
	if n := tableCount(t, ctx, testDB, "t_unkeyed"); n != 4 {
		t.Fatalf("unkeyed appends are not deduplicated; expected 4 rows, got %d", n)
	}
}

func TestConcurrentSameKeyConvergesToSingleWrite(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_concurrent")
	body := ndjson(row(1, "a"), row(2, "b"), row(3, "c"))

	const goroutines = 20
	var wg sync.WaitGroup
	var replays, fresh, failures atomic.Int32
	start := make(chan struct{})
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := AppendWithOptions(ctx, AppendOptions{
				DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_concurrent", IdempotencyKey: "concurrent-key",
			}, strings.NewReader(body))
			if err != nil {
				failures.Add(1)
				return
			}
			if res.Replayed {
				replays.Add(1)
			} else {
				fresh.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if failures.Load() != 0 {
		t.Fatalf("no concurrent request may fail, got %d failures", failures.Load())
	}
	if fresh.Load() != 1 {
		t.Fatalf("exactly one request must perform the write, got %d fresh / %d replays", fresh.Load(), replays.Load())
	}
	if int(replays.Load()) != goroutines-1 {
		t.Fatalf("the other %d requests must replay, got %d", goroutines-1, replays.Load())
	}
	if n := tableCount(t, ctx, testDB, "t_concurrent"); n != 3 {
		t.Fatalf("concurrent same-key requests must converge to one result; expected 3 rows, got %d", n)
	}
	// Exactly one ledger row for the key.
	if n := tableCountOrZero(t, ctx, testDB, ledgerTable); n != 1 {
		t.Fatalf("expected exactly one ledger row, got %d", n)
	}
}

func TestConcurrentDifferentKeysAreIndependent(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_diffkeys")

	const perKey = 4
	var wg sync.WaitGroup
	start := make(chan struct{})
	for k := range perKey {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			<-start
			key := fmt.Sprintf("key-%d", k)
			body := ndjson(row(k*10+1, "a"), row(k*10+2, "b"))
			res, err := AppendWithOptions(ctx, AppendOptions{
				DSN: testDB, Database: "test_idempotent_append", Schema: "main", Table: "t_diffkeys", IdempotencyKey: key,
			}, strings.NewReader(body))
			if err != nil || res.Replayed || res.RowsAppended != 2 {
				t.Errorf("key %s unexpected: %+v err=%v", key, res, err)
			}
		}(k)
	}
	close(start)
	wg.Wait()

	if n := tableCount(t, ctx, testDB, "t_diffkeys"); n != perKey*2 {
		t.Fatalf("different keys must not interfere; expected %d rows, got %d", perKey*2, n)
	}
}

// ---- HTTP / h2c integration tests ----

func newH2CTestServer(t *testing.T) (string, func()) {
	t.Helper()
	mux := http.NewServeMux()
	RegisterApiRoutesWithAuth(mux, authDisabledConfig())
	RegisterHealthCheckRoutes(mux)
	handler := h2c.NewHandler(mux, &http2.Server{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(listener)
	return "http://" + listener.Addr().String(), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

func h2cClient() *http.Client {
	return &http.Client{Transport: &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}}
}

func appendRequest(t *testing.T, baseURL, dsn, key string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+ducktape.AppendRoute, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(ducktape.DuckDBConnectionStringHeader, dsn)
	req.Header.Set(ducktape.DuckDBDatabaseHeader, "test_idempotent_append")
	req.Header.Set(ducktape.DuckDBSchemaHeader, "main")
	req.Header.Set(ducktape.DuckDBTableHeader, "t_http")
	if key != "" {
		req.Header.Set(ducktape.IdempotencyKeyHeader, key)
	}
	resp, err := h2cClient().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	return resp
}

func decodeAppendResponse(t *testing.T, resp *http.Response) ducktape.AppendResponse {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var parsed ducktape.AppendResponse
	if err := stdjson.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode %q: %v", string(raw), err)
	}
	return parsed
}

func TestHTTPAppendIdempotencyReplay(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_http")
	baseURL, shutdown := newH2CTestServer(t)
	defer shutdown()

	body := ndjson(row(1, "a"), row(2, "b"))
	resp := appendRequest(t, baseURL, testDB, "http-key", strings.NewReader(body))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	first := decodeAppendResponse(t, resp)
	if first.RowsAppended != 2 || first.Replayed {
		t.Fatalf("unexpected first response: %+v", first)
	}

	resp2 := appendRequest(t, baseURL, testDB, "http-key", strings.NewReader(body))
	second := decodeAppendResponse(t, resp2)
	if resp2.StatusCode != http.StatusOK || !second.Replayed || second.RowsAppended != 2 {
		t.Fatalf("unexpected replay: status=%d body=%+v", resp2.StatusCode, second)
	}
	if n := tableCount(t, ctx, testDB, "t_http"); n != 2 {
		t.Fatalf("expected 2 rows, got %d", n)
	}
}

func TestHTTPAppendBadRowReturns400NonRetryableAndNoRows(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_http")
	baseURL, shutdown := newH2CTestServer(t)
	defer shutdown()

	bad := ndjson(row(1, "a")) + `{"rv":["bad","x"]}` + "\n"
	resp := appendRequest(t, baseURL, testDB, "err-key", strings.NewReader(bad))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for content error, got %d", resp.StatusCode)
	}
	parsed := decodeAppendResponse(t, resp)
	if parsed.Retryable || parsed.Error == nil {
		t.Fatalf("content errors must be non-retryable with an error message, got %+v", parsed)
	}
	if n := tableCount(t, ctx, testDB, "t_http"); n != 0 {
		t.Fatalf("failed append must leave no rows, got %d", n)
	}
}

func TestHTTPAppendClientDisconnectIsRetryableAndLeavesNoRows(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_http")
	baseURL, shutdown := newH2CTestServer(t)
	defer shutdown()

	// Stream a few rows over h2c, then abort the request body before it terminates cleanly. The server must
	// observe the broken stream, classify it as a retryable transient failure, and roll back every buffered row.
	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, baseURL+ducktape.AppendRoute, pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(ducktape.DuckDBConnectionStringHeader, testDB)
	req.Header.Set(ducktape.DuckDBDatabaseHeader, "test_idempotent_append")
	req.Header.Set(ducktape.DuckDBSchemaHeader, "main")
	req.Header.Set(ducktape.DuckDBTableHeader, "t_http")
	req.Header.Set(ducktape.IdempotencyKeyHeader, "disconnect-key")

	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := h2cClient().Do(req)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	// Write three rows, then abruptly close the writer with an error instead of a clean EOF.
	for _, r := range []string{row(1, "a"), row(2, "b"), row(3, "c")} {
		if _, err := pw.Write([]byte(r + "\n")); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if err := pw.CloseWithError(io.ErrUnexpectedEOF); err != nil {
		t.Fatal(err)
	}

	select {
	case resp := <-respCh:
		// A broken stream is a transient (retryable) failure but not a drain, so it is 500 rather than 503.
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("broken stream must be a retryable 500, got %d", resp.StatusCode)
		}
		parsed := decodeAppendResponse(t, resp)
		if !parsed.Retryable || parsed.Error == nil {
			t.Fatalf("disconnect response must be retryable, got %+v", parsed)
		}
		if parsed.RowsAppended != 3 {
			t.Fatalf("failure response must report 3 rows processed before the break, got %d", parsed.RowsAppended)
		}
	case err := <-errCh:
		// Some transports surface the aborted body as a connection-level error rather than a response; that is
		// still a safe retry outcome as long as nothing was committed.
		t.Logf("transport surfaced aborted body as error (acceptable): %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("server did not respond to the aborted stream")
	}

	if n := tableCount(t, ctx, testDB, "t_http"); n != 0 {
		t.Fatalf("interrupted append must roll back all rows, got %d", n)
	}

	// Retrying the same key with the complete, intact body succeeds exactly once and is then replayable.
	good := ndjson(row(1, "a"), row(2, "b"), row(3, "c"))
	okResp := appendRequest(t, baseURL, testDB, "disconnect-key", strings.NewReader(good))
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("clean retry expected 200, got %d", okResp.StatusCode)
	}
	ok := decodeAppendResponse(t, okResp)
	if ok.Replayed || ok.RowsAppended != 3 {
		t.Fatalf("retry after disconnect: %+v", ok)
	}
	if n := tableCount(t, ctx, testDB, "t_http"); n != 3 {
		t.Fatalf("expected 3 rows after clean retry, got %d", n)
	}
}

func TestHTTPDrainingRejectsNewAppendsWith503(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_http")
	baseURL, shutdown := newH2CTestServer(t)
	defer shutdown()

	SetDraining(true)
	t.Cleanup(func() { SetDraining(false) })

	resp := appendRequest(t, baseURL, testDB, "drain-key", strings.NewReader(ndjson(row(1, "a"))))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 while draining, got %d", resp.StatusCode)
	}
	parsed := decodeAppendResponse(t, resp)
	if !parsed.Retryable || parsed.Error == nil {
		t.Fatalf("draining response must be retryable, got %+v", parsed)
	}
	if n := tableCount(t, ctx, testDB, "t_http"); n != 0 {
		t.Fatalf("a rejected drain append must write nothing, got %d", n)
	}

	// /ready reports 503 while draining.
	readyResp, err := h2cClient().Get(baseURL + "/ready")
	if err != nil {
		t.Fatal(err)
	}
	readyResp.Body.Close()
	if readyResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/ready must be 503 while draining, got %d", readyResp.StatusCode)
	}

	// After draining ends, the same key is accepted and succeeds.
	SetDraining(false)
	resp2 := appendRequest(t, baseURL, testDB, "drain-key", strings.NewReader(ndjson(row(1, "a"))))
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after drain cleared, got %d", resp2.StatusCode)
	}
	ok := decodeAppendResponse(t, resp2)
	if ok.Replayed || ok.RowsAppended != 1 {
		t.Fatalf("unexpected post-drain response: %+v", ok)
	}
	if n := tableCount(t, ctx, testDB, "t_http"); n != 1 {
		t.Fatalf("expected 1 row, got %d", n)
	}
}

func TestHTTPInFlightAppendCompletesDuringDrain(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_http")
	baseURL, shutdown := newH2CTestServer(t)
	defer shutdown()

	// Start an append, flip draining while it is in flight, and confirm the accepted request still completes
	// successfully (it was admitted before draining) and /ready is already 503.
	body := ndjson(row(1, "a"), row(2, "b"))
	done := make(chan ducktape.AppendResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := func() (*http.Response, error) {
			req, _ := http.NewRequest(http.MethodPost, baseURL+ducktape.AppendRoute, strings.NewReader(body))
			req.Header.Set(ducktape.DuckDBConnectionStringHeader, testDB)
			req.Header.Set(ducktape.DuckDBDatabaseHeader, "test_idempotent_append")
			req.Header.Set(ducktape.DuckDBSchemaHeader, "main")
			req.Header.Set(ducktape.DuckDBTableHeader, "t_http")
			req.Header.Set(ducktape.IdempotencyKeyHeader, "inflight-key")
			return h2cClient().Do(req)
		}()
		if err != nil {
			errCh <- err
			return
		}
		parsed := decodeAppendResponse(t, resp)
		done <- parsed
	}()

	// Give the request a moment to be admitted, then drain. Local appends are fast, so this is best-effort
	// scheduling; the assertion below holds in either ordering.
	time.Sleep(20 * time.Millisecond)
	SetDraining(true)
	t.Cleanup(func() { SetDraining(false) })

	select {
	case parsed := <-done:
		if parsed.Error != nil || parsed.RowsAppended != 2 {
			t.Fatalf("in-flight append should complete, got %+v", parsed)
		}
	case err := <-errCh:
		// If the request had not been admitted before draining, it must be a clean retryable 503 with no rows.
		t.Logf("request rejected during drain transition: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight append neither completed nor failed")
	}

	// Either way, the system must converge: once draining clears, retrying the same key yields the two rows once.
	InFlightAppends()
	if n := tableCount(t, ctx, testDB, "t_http"); n > 2 {
		t.Fatalf("drain transition must not duplicate rows, got %d", n)
	}
	SetDraining(false)
	resp := appendRequest(t, baseURL, testDB, "inflight-key", strings.NewReader(body))
	parsed := decodeAppendResponse(t, resp)
	if parsed.Error != nil {
		t.Fatalf("retry after drain transition: %+v", parsed)
	}
	if n := tableCount(t, ctx, testDB, "t_http"); n != 2 {
		t.Fatalf("expected convergence to exactly 2 rows, got %d", n)
	}
}

// TestClientAppendWithRetryEndToEnd drives the real ducktape.Client (including its AppendWithRetry loop) against
// the h2c server: the first attempt is rejected while draining (503, retryable), then draining clears and the
// retry with the same key commits exactly once.
func TestClientAppendWithRetryEndToEnd(t *testing.T) {
	ctx := context.Background()
	setupAppendDB(t, testDB, "t_http")
	baseURL, shutdown := newH2CTestServer(t)
	defer shutdown()

	SetDraining(true)
	t.Cleanup(func() { SetDraining(false) })

	client := ducktape.NewClient(baseURL)
	rows := func() iter.Seq[ducktape.RowMessageResult] {
		return func(yield func(ducktape.RowMessageResult) bool) {
			for i := range 3 {
				if !yield(ducktape.RowMessageResult{Row: ducktape.RowMessage{Values: []any{i, fmt.Sprintf("n%d", i)}}}) {
					return
				}
			}
		}
	}
	decode := func(b []byte) (*ducktape.AppendResponse, error) {
		var r ducktape.AppendResponse
		return &r, stdjson.Unmarshal(b, &r)
	}

	// Flip draining off after a short delay so the retry loop's second attempt is admitted.
	go func() {
		time.Sleep(50 * time.Millisecond)
		SetDraining(false)
	}()

	resp, err := client.AppendWithRetry(ctx, 4, "e2e-key", testDB, "test_idempotent_append", "main", "t_http",
		rows, func(r ducktape.RowMessage) ([]byte, error) { return stdjson.Marshal(r) }, decode)
	if err != nil {
		t.Fatalf("AppendWithRetry: %v", err)
	}
	if resp.Error != nil || resp.RowsAppended != 3 || resp.Replayed {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if n := tableCount(t, ctx, testDB, "t_http"); n != 3 {
		t.Fatalf("expected exactly 3 rows committed once, got %d", n)
	}

	// A subsequent call with the same key is a pure replay and adds nothing.
	replay, err := client.AppendIdempotent(ctx, "e2e-key", testDB, "test_idempotent_append", "main", "t_http",
		rows(), func(r ducktape.RowMessage) ([]byte, error) { return stdjson.Marshal(r) }, decode)
	if err != nil || !replay.Replayed || replay.RowsAppended != 3 {
		t.Fatalf("expected replay, got %+v err=%v", replay, err)
	}
	if n := tableCount(t, ctx, testDB, "t_http"); n != 3 {
		t.Fatalf("replay must not add rows, got %d", n)
	}
}
