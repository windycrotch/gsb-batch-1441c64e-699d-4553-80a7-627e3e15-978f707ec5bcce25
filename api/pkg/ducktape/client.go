package ducktape

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"
)

type Client struct {
	baseURL    string
	httpClient *http.Client
	authToken  string
}

type ClientOption func(*Client)

func WithAuthToken(token string) ClientOption {
	return func(c *Client) {
		c.authToken = token
	}
}

func NewClient(baseURL string, opts ...ClientOption) *Client {
	tr := &http2.Transport{
		AllowHTTP: true,
		// Below the server's 2m idle timeout, so the client closes idle connections
		// first and an Append (non-retryable pipe body) doesn't race the server's idle GOAWAY.
		IdleConnTimeout: 90 * time.Second,
		DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	c := &Client{baseURL: baseURL, httpClient: &http.Client{Transport: tr}}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func (c *Client) setAuthHeader(req *http.Request) {
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}
}

func (c *Client) Ping(
	ctx context.Context,
	connectionString string,
) error {
	url := fmt.Sprintf("%s%s", c.baseURL, PingRoute)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}

	req.Header.Set(DuckDBConnectionStringHeader, connectionString)
	c.setAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to ping duckdb: %s", resp.Status)
	}

	return nil
}

func (c *Client) Execute(
	ctx context.Context,
	request ExecuteRequest,
	connectionString string,
	marshalFunc func(r ExecuteRequest) ([]byte, error),
	unmarshalFunc func(r []byte) (*ExecuteResponse, error),
) (*ExecuteResponse, error) {
	url := fmt.Sprintf("%s%s", c.baseURL, ExecuteRoute)
	body, err := marshalFunc(request)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(DuckDBConnectionStringHeader, connectionString)
	c.setAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return unmarshalFunc(responseBody)
}

func (c *Client) Query(
	ctx context.Context,
	request QueryRequest,
	connectionString string,
	marshalFunc func(r QueryRequest) ([]byte, error),
	unmarshalFunc func(r []byte) (*QueryResponse, error),
) (*QueryResponse, error) {
	url := fmt.Sprintf("%s%s", c.baseURL, QueryRoute)
	body, err := marshalFunc(request)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(DuckDBConnectionStringHeader, connectionString)
	c.setAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return unmarshalFunc(responseBody)
}

// Append streams rows from streamIterator to the server. It waits for streamIterator to return, so the iterator
// shouldn't block. It is equivalent to AppendIdempotent with an empty idempotency key: the write is transactional
// but the server does not deduplicate retries, so callers needing safe retries should use AppendIdempotent.
func (c *Client) Append(
	ctx context.Context,
	connectionString string,
	database string,
	schema string,
	table string,
	streamIterator iter.Seq[RowMessageResult],
	marshalFunc func(r RowMessage) ([]byte, error),
	unmarshalFunc func(r []byte) (*AppendResponse, error),
) (*AppendResponse, error) {
	return c.AppendIdempotent(ctx, "", connectionString, database, schema, table, streamIterator, marshalFunc, unmarshalFunc)
}

// AppendIdempotent streams rows to the server carrying idempotencyKey in the X-Ducktape-Idempotency-Key header.
// When idempotencyKey is non-empty, the server makes the append safely retryable:
//   - a successful response is recorded durably and replayed on every later request with the same key, so the
//     target table never receives duplicate rows even across server restarts;
//   - a failed response carries AppendResponse.Retryable. When it is true (a transport/draining/transient error),
//     no rows were committed and the identical request can be resent with the same key. Content errors
//     (Retryable == false, e.g. a malformed row) are permanent and must not be retried unchanged.
//
// The same streamIterator must produce the identical row sequence on every attempt, since a retry re-sends the body.
func (c *Client) AppendIdempotent(
	ctx context.Context,
	idempotencyKey string,
	connectionString string,
	database string,
	schema string,
	table string,
	streamIterator iter.Seq[RowMessageResult],
	marshalFunc func(r RowMessage) ([]byte, error),
	unmarshalFunc func(r []byte) (*AppendResponse, error),
) (*AppendResponse, error) {
	headers := map[string]string{
		DuckDBConnectionStringHeader: connectionString,
		DuckDBDatabaseHeader:         database,
		DuckDBSchemaHeader:           schema,
		DuckDBTableHeader:            table,
	}
	if idempotencyKey != "" {
		headers[IdempotencyKeyHeader] = idempotencyKey
	}
	encoded := func(yield func([]byte, error) bool) {
		for result := range streamIterator {
			if result.Err != nil {
				yield(nil, fmt.Errorf("error in row message result: %w", result.Err))
				return
			}
			bytes, err := marshalFunc(result.Row)
			if !yield(bytes, err) {
				return
			}
			if err != nil {
				return
			}
		}
	}
	return streamAppend(ctx, c, AppendRoute, headers, encoded, true, unmarshalFunc)
}

// defaultAppendRetryBackoff is the wait before resending a retryable append, doubled each attempt. It is a var so
// tests can shrink it; production code should leave it at the default.
var defaultAppendRetryBackoff = 200 * time.Millisecond

// AppendWithRetry sends an idempotent append, resending only while the server reports a retryable failure or the
// request could not reach a server at all (connection reset, drain, timeout). It stops after maxAttempts total
// sends, on a permanent (non-retryable) content error, or when ctx is cancelled. Because every attempt carries the
// same idempotency key, retries cannot duplicate rows: a key that completed is replayed. streamIteratorFunc must
// return a fresh iterator over the identical rows on each call.
func (c *Client) AppendWithRetry(
	ctx context.Context,
	maxAttempts int,
	idempotencyKey string,
	connectionString string,
	database string,
	schema string,
	table string,
	streamIteratorFunc func() iter.Seq[RowMessageResult],
	marshalFunc func(r RowMessage) ([]byte, error),
	unmarshalFunc func(r []byte) (*AppendResponse, error),
) (*AppendResponse, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastResp *AppendResponse
	var lastErr error
	backoff := defaultAppendRetryBackoff

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err := c.AppendIdempotent(ctx, idempotencyKey, connectionString, database, schema, table,
			streamIteratorFunc(), marshalFunc, unmarshalFunc)

		if err == nil && (resp == nil || resp.Error == nil) {
			return resp, nil // committed (or replayed); done.
		}

		// A parsed server response that is not retryable is a permanent content error: do not resend.
		if resp != nil && resp.Error != nil && !resp.Retryable {
			return resp, err
		}

		lastResp, lastErr = resp, err

		if attempt == maxAttempts {
			break
		}
		// Both a server-side retryable response and a transport-level error (no response) are safe to resend.
		select {
		case <-ctx.Done():
			return lastResp, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
	return lastResp, fmt.Errorf("append not completed after %d attempts: %w", maxAttempts, lastErr)
}

// ZerobusTarget is the Databricks table a Zerobus append writes to, and the service principal it writes as.
type ZerobusTarget struct {
	// Endpoint is the workspace's Zerobus endpoint, such as https://<id>.zerobus.<region>.cloud.databricks.com.
	Endpoint string
	// WorkspaceURL is the workspace URL, used to get OAuth tokens.
	WorkspaceURL string
	// Table is catalog.schema.table.
	Table        string
	ClientID     string
	ClientSecret string
}

// AppendZerobusArrow streams an Arrow IPC stream into a Databricks table through Zerobus's Arrow Flight path. chunks
// are written back to back and must form one IPC stream: a schema matching the table's columns, then record batches.
// Ducktape sends the batches to Zerobus with zstd compression. It returns once Zerobus has acknowledged every row, and
// delivery is at-least-once: a failed append may have written some rows, so a retry can write them twice.
func (c *Client) AppendZerobusArrow(
	ctx context.Context,
	target ZerobusTarget,
	chunks iter.Seq2[[]byte, error],
	unmarshalFunc func(r []byte) (*AppendResponse, error),
) (*AppendResponse, error) {
	return streamAppend(ctx, c, ZerobusAppendArrowRoute, target.headers(), chunks, false, unmarshalFunc)
}

// CheckZerobus opens a Zerobus stream for target's table and closes it without writing a row. It returns an error when
// the endpoint, the client secret, the table or the service principal's access to it is wrong.
func (c *Client) CheckZerobus(ctx context.Context, target ZerobusTarget) error {
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+ZerobusCheckRoute, nil)
	if err != nil {
		return err
	}
	for key, value := range target.headers() {
		req.Header.Set(key, value)
	}
	c.setAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read the zerobus check response: %w", err)
	}
	var response ZerobusCheckResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("failed to parse the zerobus check response (%s): %w", resp.Status, err)
	}
	if response.Error != nil {
		return fmt.Errorf("zerobus check failed: %s", *response.Error)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("zerobus check failed: %s", resp.Status)
	}
	return nil
}

func (t ZerobusTarget) headers() map[string]string {
	return map[string]string{
		ZerobusEndpointHeader:     t.Endpoint,
		ZerobusWorkspaceURLHeader: t.WorkspaceURL,
		ZerobusTableHeader:        t.Table,
		ZerobusClientIDHeader:     t.ClientID,
		ZerobusClientSecretHeader: t.ClientSecret,
	}
}

// streamAppend streams rows to route back to back, with a newline after each one when newline is set (NDJSON). An
// error from rows stops the append. It waits for rows to return, so the iterator shouldn't block.
func streamAppend(
	ctx context.Context,
	c *Client,
	route string,
	headers map[string]string,
	rows iter.Seq2[[]byte, error],
	newline bool,
	unmarshalFunc func(r []byte) (*AppendResponse, error),
) (*AppendResponse, error) {
	url := fmt.Sprintf("%s%s", c.baseURL, route)
	req, err := http.NewRequestWithContext(ctx, "POST", url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/octet-stream")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	c.setAuthHeader(req)

	pr, pw := io.Pipe()

	// streamErr is an error from the iterator. It's only read after done is closed.
	var streamErr error
	// stopped tells the writer the request is over, so it stops pulling rows instead of filling its buffer first.
	var stopped atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		bw := bufio.NewWriterSize(pw, RecommendedBufferSize)
		for bytes, err := range rows {
			if stopped.Load() {
				return
			}
			if err != nil {
				streamErr = err
				pw.CloseWithError(err)
				return
			}
			if _, err = bw.Write(bytes); err != nil {
				pw.CloseWithError(err)
				return
			}
			if !newline {
				continue
			}
			if err = bw.WriteByte('\n'); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		if err := bw.Flush(); err != nil {
			pw.CloseWithError(err)
			return
		}
		pw.Close()
	}()

	req.Body = pr

	appendResp, err := func() (*AppendResponse, error) {
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		responseBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		return unmarshalFunc(responseBody)
	}()

	// The request is over. Stop the writer before its next row and unblock a write in progress, then wait for it, so
	// streamErr is safe to read and the iterator isn't running once Append returns.
	stopped.Store(true)
	pr.Close()
	<-done

	// The iterator's own error explains the failure better than whatever the HTTP request saw, unless the server
	// answered with its own error first.
	if streamErr != nil && (appendResp == nil || appendResp.Error == nil) {
		return nil, streamErr
	}
	return appendResp, err
}
