package api

import (
	"bufio"
	"cmp"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/artie-labs/ducktape/api/pkg/ducktape"
	"github.com/artie-labs/ducktape/internal/utils"
	"github.com/duckdb/duckdb-go/v2"
)

var (
	// flushInterval is the maximum number of rows the Appender buffers before flushing.
	// Tunable via DUCKTAPE_FLUSH_ROWS.
	flushInterval = envIntDefault("DUCKTAPE_FLUSH_ROWS", 100_000)

	// flushBytesLimit is the maximum payload size the Appender buffers before flushing.
	// Tunable via DUCKTAPE_FLUSH_BYTES. Larger values amortise round-trip cost to remote
	// destinations (e.g. MotherDuck) at the price of more in-process memory per stream.
	flushBytesLimit = envIntDefault("DUCKTAPE_FLUSH_BYTES", 32*1024*1024)

	// maxScannerBuffer caps the size of a single NDJSON line read by the bufio.Scanner.
	// Tunable via DUCKTAPE_SCANNER_BUFFER for tables with large text/blob columns.
	maxScannerBuffer = envIntDefault("DUCKTAPE_SCANNER_BUFFER", 4*1024*1024)
)

// AppendErrorKind classifies an append failure so the HTTP layer can set the status code and the
// response's retryable flag deterministically.
type AppendErrorKind int

const (
	// kindContent is a permanent problem with the request payload (malformed JSON, a value that
	// cannot be cast, an over-long line, a column-count mismatch). Nothing was committed and
	// resending the identical body would fail again, so it is never retryable.
	kindContent AppendErrorKind = iota
	// kindTransient is a transport or server-side failure (client disconnect, drain, flush/IO error,
	// database unavailable). The transaction is rolled back, so no rows are durable and the identical
	// request with the same idempotency key is safe to retry.
	kindTransient
)

// AppendError wraps an append failure with its classification. Callers use errors.As to recover the kind.
type AppendError struct {
	kind AppendErrorKind
	err  error
}

func (e *AppendError) Error() string { return e.err.Error() }
func (e *AppendError) Unwrap() error { return e.err }

// Retryable reports whether the identical request (same idempotency key) can safely be resent.
func (e *AppendError) Retryable() bool { return e.kind == kindTransient }

func contentError(format string, args ...any) *AppendError {
	return &AppendError{kind: kindContent, err: fmt.Errorf(format, args...)}
}

func transientError(err error, format string, args ...any) *AppendError {
	return &AppendError{kind: kindTransient, err: fmt.Errorf(format+": %w", append(args, any(err))...)}
}

// errDraining marks the specific transient condition where the server is shutting down and has stopped admitting
// new appends. It maps to HTTP 503; other transient failures map to 500. Both are retryable.
var errDraining = errors.New("server is draining and no longer accepting new append requests")

// AppendResult is the outcome of an append attempt.
type AppendResult struct {
	RowsAppended int64
	BytesRead    uint64
	// Replayed is true when a completed idempotency key was found and no new rows were written.
	Replayed bool
}

// AppendOptions carries the idempotency key alongside the target descriptors for an append. An empty
// IdempotencyKey means the request is not deduplicated (but is still fully transactional).
type AppendOptions struct {
	DSN            string
	Database       string
	Schema         string
	Table          string
	IdempotencyKey string
}

func envIntDefault(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		slog.Warn(fmt.Sprintf("Invalid value for environment variable %q: %q, using fallback %d", key, v, fallback))
		return fallback
	}
	if n <= 0 {
		slog.Warn(fmt.Sprintf("Non-positive value for environment variable %q: %q, using fallback %d", key, v, fallback))
		return fallback
	}
	return n
}

func handleAppend(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if r.ProtoMajor != 2 {
		err := fmt.Errorf("HTTP/2 is required, got %s", r.Proto)
		writeAppendError(w, &AppendError{kind: kindContent, err: err}, 0)
		return
	}

	dsn := r.Header.Get(ducktape.DuckDBConnectionStringHeader)
	if dsn == "" {
		err := fmt.Errorf("%q header is required", ducktape.DuckDBConnectionStringHeader)
		writeAppendError(w, &AppendError{kind: kindContent, err: err}, 0)
		return
	}

	database := r.Header.Get(ducktape.DuckDBDatabaseHeader)
	if database == "" {
		err := fmt.Errorf("%q header is required", ducktape.DuckDBDatabaseHeader)
		writeAppendError(w, &AppendError{kind: kindContent, err: err}, 0)
		return
	}

	schema := cmp.Or(r.Header.Get(ducktape.DuckDBSchemaHeader), "main")

	table := r.Header.Get(ducktape.DuckDBTableHeader)
	if table == "" {
		err := fmt.Errorf("%q header is required", ducktape.DuckDBTableHeader)
		writeAppendError(w, &AppendError{kind: kindContent, err: err}, 0)
		return
	}

	key := r.Header.Get(ducktape.IdempotencyKeyHeader)

	// While draining, reject new appends before touching the database or reading the body. Accepted requests are
	// tracked so shutdown lets them finish; the 503 is explicitly retryable and carries no side effects, so load
	// balancers/clients can redeliver later.
	done, accepted := beginAppend()
	if !accepted {
		writeAppendError(w, &AppendError{kind: kindTransient, err: errDraining}, 0)
		return
	}
	defer done()

	result, err := AppendWithOptions(r.Context(), AppendOptions{
		DSN:            dsn,
		Database:       database,
		Schema:         schema,
		Table:          table,
		IdempotencyKey: key,
	}, r.Body)
	if err != nil {
		var appendErr *AppendError
		if !errors.As(err, &appendErr) {
			appendErr = &AppendError{kind: kindTransient, err: err}
		}
		// RowsAppended reports how many rows the server had processed before the failure. Because the request is
		// transactional, none of them are durable, but the number tells the caller how far the stream got and that
		// a retry with the same key resumes cleanly from zero committed rows.
		writeAppendError(w, appendErr, result.RowsAppended)
		return
	}

	response := ducktape.AppendResponse{
		RowsAppended:   result.RowsAppended,
		Replayed:       result.Replayed,
		IdempotencyKey: key,
	}
	body, err := json.Marshal(response)
	if err != nil {
		writeAppendError(w, &AppendError{kind: kindTransient, err: fmt.Errorf("failed to marshal response: %w", err)}, 0)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
	slog.Info(fmt.Sprintf("append complete for table %s.%s.%s", database, schema, table),
		slog.Int64("totalRowsAppended", result.RowsAppended),
		slog.Uint64("totalBytesRead", result.BytesRead),
		slog.Bool("replayed", result.Replayed),
		slog.Duration("elapsed", time.Since(start)))
}

// writeAppendError serialises a classified failure.
//   - Content errors (bad JSON, failed cast, over-long line, missing header) → 400, retryable=false.
//   - Draining (the server has stopped admitting new appends)              → 503, retryable=true.
//   - Any other transient error (disconnect, flush/IO/commit failure)       → 500, retryable=true.
//
// rowsProcessed is the number of rows the server read before failing; because every append is transactional,
// none of them are durable on an error. It is echoed so callers can see how far the stream progressed.
func writeAppendError(w http.ResponseWriter, appendErr *AppendError, rowsProcessed int64) {
	retryable := appendErr.kind == kindTransient
	status := http.StatusBadRequest
	switch {
	case !retryable:
		status = http.StatusBadRequest
	case errors.Is(appendErr.err, errDraining):
		status = http.StatusServiceUnavailable
	default:
		status = http.StatusInternalServerError
	}
	errMsg := appendErr.err.Error()
	response := ducktape.AppendResponse{
		RowsAppended: rowsProcessed,
		Retryable:    retryable,
		Error:        &errMsg,
	}
	body, marshalErr := json.Marshal(response)
	if marshalErr != nil {
		slog.Error("failed to marshal append error response", slog.Any("error", marshalErr))
		http.Error(w, errMsg, status)
		return
	}
	slog.Error("append failed", slog.Any("error", appendErr.err), slog.Bool("retryable", retryable), slog.Int64("rowsProcessed", rowsProcessed))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// Append preserves the original unkeyed, transactional append entry point used by existing callers and tests.
func Append(ctx context.Context, dsn string, database string, schema string, table string, input io.Reader) (rowsAppended int64, bytesRead uint64, err error) {
	result, err := AppendWithOptions(ctx, AppendOptions{
		DSN:      dsn,
		Database: database,
		Schema:   schema,
		Table:    table,
	}, input)
	if err != nil {
		return 0, result.BytesRead, err
	}
	return result.RowsAppended, result.BytesRead, nil
}

// AppendWithOptions streams NDJSON rows from input into the target table with all-or-nothing semantics and,
// when a non-empty idempotency key is supplied, durable deduplication.
//
// Guarantees:
//   - The data write runs in a single DuckDB transaction. Any failure (bad row, cast error, over-long line,
//     client disconnect, drain) rolls the transaction back, so a failed call never leaves partially written
//     rows. There is no ambiguous "some rows committed" state.
//   - With an idempotency key, the ledger row recording success is inserted in the same transaction, so a
//     completed key is durable across restarts and a repeated request is replayed without writing again.
//   - Concurrent requests sharing a key are serialised in-process and converge to one outcome; the ledger's
//     primary key additionally guards cross-process double commits.
func AppendWithOptions(ctx context.Context, opts AppendOptions, input io.Reader) (AppendResult, error) {
	// Serialise concurrent in-process requests for the same key+target so they converge to one write.
	var release func()
	if opts.IdempotencyKey != "" {
		release = keyLocks.lock(idempotencyScope{
			dsn:      opts.DSN,
			database: opts.Database,
			schema:   opts.Schema,
			table:    opts.Table,
			key:      opts.IdempotencyKey,
		})
		defer release()
	}

	connector, err := utils.NewConnector(ctx, opts.DSN)
	if err != nil {
		return AppendResult{}, transientError(err, "failed to start a SQL client for append(%q)", "duckdb")
	}
	defer connector.Close()

	db := connector.GetDB()

	if err = db.PingContext(ctx); err != nil {
		return AppendResult{}, transientError(err, "failed to validate the DB connection for append(%q)", "duckdb")
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return AppendResult{}, transientError(err, "failed to get a connection for append(%q)", "duckdb")
	}
	defer conn.Close()

	// A fast path for repeated keys: if it already completed, replay the stored outcome without opening a
	// transaction or reading the request body again.
	if opts.IdempotencyKey != "" {
		rec, found, lookupErr := lookupLedger(ctx, conn, opts.Schema, opts.Table, opts.IdempotencyKey)
		if lookupErr != nil {
			// A missing ledger table simply means no key has ever completed; treat as not found and create it below.
			if !isMissingTableError(lookupErr) {
				return AppendResult{}, transientError(lookupErr, "failed to look up idempotency key")
			}
		} else if found {
			slog.Info("replaying completed idempotent append",
				slog.String("table", fmt.Sprintf("%s.%s.%s", opts.Database, opts.Schema, opts.Table)),
				slog.String("idempotencyKey", opts.IdempotencyKey),
				slog.Int64("rowsAppended", rec.rowsAppended))
			return AppendResult{
				RowsAppended: rec.rowsAppended,
				BytesRead:    uint64(rec.bytesRead),
				Replayed:     true,
			}, nil
		}
	}

	// Create the ledger once, autocommitted and before any append transaction, so concurrent appends never race
	// DuckDB's catalog with duplicate CREATEs. Only needed when deduplication is requested.
	if opts.IdempotencyKey != "" {
		if err := ensureLedgerTable(ctx, conn); err != nil {
			return AppendResult{}, transientError(err, "failed to initialise idempotency ledger")
		}
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return AppendResult{}, transientError(err, "failed to begin a transaction for append")
	}
	// Committed explicitly on success. On every error path this rollback guarantees zero durable rows;
	// rolling back an already-committed transaction is a harmless no-op-ish error that we ignore.
	committed := false
	defer func() {
		if !committed {
			// Detach from the request context: a client disconnect must not prevent the rollback that
			// releases DuckDB's write lock and discards the partial write.
			_ = tx.Rollback()
		}
	}()

	columnMetadata, err := utils.GetColumnMetadata(ctx, conn, opts.Database, opts.Schema, opts.Table)
	if err != nil {
		return AppendResult{}, transientError(err, "failed to get column metadata for append(%q)", "duckdb")
	}

	var appender *duckdb.Appender
	err = conn.Raw(func(driverConn any) error {
		var appErr error
		appender, appErr = duckdb.NewAppender(driverConn.(driver.Conn), opts.Database, opts.Schema, opts.Table)
		return appErr
	})
	if err != nil {
		return AppendResult{}, transientError(err, "failed to create an appender(%q)", "duckdb")
	}

	result, streamErr := streamRows(ctx, appender, columnMetadata, opts, input)
	// Close flushes any buffered rows within the still-open transaction. Even on success we must close before
	// commit so all chunks are materialised; a flush failure aborts and rolls back.
	closeErr := appender.Close()
	if streamErr != nil {
		return result, streamErr
	}
	if closeErr != nil {
		return result, transientError(closeErr, "failed to close appender for database %s, schema %s, table %s", opts.Database, opts.Schema, opts.Table)
	}

	if opts.IdempotencyKey != "" {
		if err := insertLedger(ctx, conn, opts.Schema, opts.Table, opts.IdempotencyKey, result.RowsAppended, int64(result.BytesRead)); err != nil {
			if errors.Is(err, errDuplicateKey) {
				// Another process/request committed the same key first. Roll back our write and replay theirs.
				_ = tx.Rollback()
				committed = true
				rec, found, lookupErr := lookupLedger(context.Background(), conn, opts.Schema, opts.Table, opts.IdempotencyKey)
				if lookupErr != nil || !found {
					return AppendResult{}, transientError(err, "idempotency key was completed concurrently but its record could not be read")
				}
				return AppendResult{
					RowsAppended: rec.rowsAppended,
					BytesRead:    uint64(rec.bytesRead),
					Replayed:     true,
				}, nil
			}
			return result, transientError(err, "failed to record idempotency key")
		}
	}

	// Commit with a detached context so a disconnecting client cannot strand the open transaction (which would
	// hold DuckDB's write lock until connection teardown). On commit failure the deferred rollback cleans up.
	if err := tx.Commit(); err != nil {
		return result, transientError(err, "failed to commit the append transaction")
	}
	committed = true

	return result, nil
}

// streamRows drives the NDJSON scan and the appender inside the caller's transaction. It returns the running
// counters alongside any classified error; callers still close the appender and roll back regardless.
func streamRows(ctx context.Context, appender *duckdb.Appender, columnMetadata []utils.ColumnMetadata, opts AppendOptions, input io.Reader) (AppendResult, error) {
	var result AppendResult

	scanner := bufio.NewScanner(input)
	// Per-line scanner buffer; tunable via DUCKTAPE_SCANNER_BUFFER for unusually wide rows.
	buf := make([]byte, 0, min(64*1024, maxScannerBuffer))
	scanner.Buffer(buf, maxScannerBuffer)
	var bytesSinceFlush uint64

	for scanner.Scan() {
		// A disconnected/draining client cancels the request context: stop promptly so the handler can roll
		// back and answer with a retryable failure rather than consuming a body that will never arrive.
		if err := ctx.Err(); err != nil {
			return result, transientError(err, "append interrupted for database %s, schema %s, table %s after %d rows", opts.Database, opts.Schema, opts.Table, result.RowsAppended)
		}

		line := scanner.Bytes()
		if len(line) == 0 {
			continue // Skip empty lines
		}

		lineBytes := uint64(len(line))
		result.BytesRead += lineBytes
		bytesSinceFlush += lineBytes

		var rowMsg ducktape.RowMessage
		if err := json.Unmarshal(line, &rowMsg); err != nil {
			return result, contentError("failed to unmarshal row message for database %s, schema %s, table %s: %v", opts.Database, opts.Schema, opts.Table, err)
		}

		values := make([]driver.Value, len(rowMsg.Values))
		for i, v := range rowMsg.Values {
			if i >= len(columnMetadata) {
				return result, contentError("value index %d exceeds number of columns %d for database %s, schema %s, table %s", i, len(columnMetadata), opts.Database, opts.Schema, opts.Table)
			}
			convertedValue, err := utils.ConvertValue(v, columnMetadata[i])
			if err != nil {
				return result, contentError("failed to convert value while appending for database %s, schema %s, table %s: %v", opts.Database, opts.Schema, opts.Table, err)
			}
			values[i] = convertedValue
		}

		if err := appender.AppendRow(values...); err != nil {
			return result, contentError("failed to append row for database %s, schema %s, table %s: %v", opts.Database, opts.Schema, opts.Table, err)
		}

		result.RowsAppended++

		// Flush if we've reached row limit OR bytes limit. A flush failure is a database-side/transient error.
		if result.RowsAppended%int64(flushInterval) == 0 || bytesSinceFlush >= uint64(flushBytesLimit) {
			slog.Info(fmt.Sprintf("flushing appender for database %s, schema %s, table %s", opts.Database, opts.Schema, opts.Table), slog.Int64("rowsAppended", result.RowsAppended), slog.Uint64("bytesRead", result.BytesRead), slog.Uint64("bytesSinceFlush", bytesSinceFlush))
			if err := appender.Flush(); err != nil {
				return result, transientError(err, "failed to flush appender for database %s, schema %s, table %s", opts.Database, opts.Schema, opts.Table)
			}
			bytesSinceFlush = 0 // Reset counter after flush
		}
	}

	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(err, bufio.ErrTooLong) {
			return result, contentError(
				"failed to read request stream for database %s, schema %s, table %s: row %d exceeded the scanner buffer limit of %d bytes; set DUCKTAPE_SCANNER_BUFFER env var to a larger value",
				opts.Database, opts.Schema, opts.Table, result.RowsAppended+1, maxScannerBuffer,
			)
		}
		return result, transientError(err, "failed to read request stream for database %s, schema %s, table %s", opts.Database, opts.Schema, opts.Table)
	}

	return result, nil
}

// isMissingTableError recognises DuckDB's catalog error when the ledger table has not been created yet.
func isMissingTableError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "does not exist") || strings.Contains(msg, "catalog")
}
