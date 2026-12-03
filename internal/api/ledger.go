package api

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
)

// ledgerTable is the per-database table that durably records completed idempotent appends. It lives in
// the main schema of the target catalog/database so it shares the database file's durability: after a
// process restart a previously completed key is still recognised. A row commits in the same transaction
// as the appended data, so the ledger and the table can never disagree.
const (
	ledgerSchema = "main"
	ledgerTable  = "ducktape_idempotency"
)

// createLedgerTableStmt creates the ledger if missing. The primary key on (target_schema, target_table,
// idempotency_key) makes a double-commit of the same key impossible even across processes; requests that
// omit a key are not recorded and therefore never collide (idempotency_key is empty only for unkeyed rows,
// and unkeyed appends simply do not insert a ledger row).
const createLedgerTableStmt = `
CREATE TABLE IF NOT EXISTS main.ducktape_idempotency (
    idempotency_key VARCHAR NOT NULL,
    target_schema    VARCHAR NOT NULL,
    target_table     VARCHAR NOT NULL,
    rows_appended    BIGINT  NOT NULL,
    bytes_read       BIGINT  NOT NULL,
    created_at       TIMESTAMP NOT NULL DEFAULT now(),
    PRIMARY KEY (target_schema, target_table, idempotency_key)
)`

// ledgerRecord is the persisted outcome of a completed idempotent append.
type ledgerRecord struct {
	rowsAppended int64
	bytesRead    int64
}

// ledgerDDLMu serialises ledger creation across concurrent appends in this process. It is only held for the brief
// autocommitted CREATE, never while streaming rows, so it does not limit append throughput. DuckDB raises a catalog
// write-write conflict when two transactions create the same table concurrently; doing the DDL once up front (and
// outside the append transactions) avoids that conflict.
var ledgerDDLMu sync.Mutex

// ledgerExists reports whether the ledger table is already present in the current catalog.
func ledgerExists(ctx context.Context, conn *sql.Conn) (bool, error) {
	const query = `
SELECT count(*)
FROM information_schema.tables
WHERE table_schema = ? AND table_name = ?`
	var n int
	if err := conn.QueryRowContext(ctx, query, ledgerSchema, ledgerTable).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ensureLedgerTable creates the ledger table (autocommitted, outside the append transaction) if it does not exist.
// It is safe to call concurrently and repeatedly: a conflict means another goroutine/process created it first.
func ensureLedgerTable(ctx context.Context, conn *sql.Conn) error {
	ledgerDDLMu.Lock()
	defer ledgerDDLMu.Unlock()

	exists, err := ledgerExists(ctx, conn)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err := conn.ExecContext(ctx, createLedgerTableStmt); err != nil {
		// Another process may have created it between the check and the create. Confirm rather than failing the append.
		if isCatalogWriteWriteConflict(err) {
			if exists, existErr := ledgerExists(ctx, conn); existErr == nil && exists {
				return nil
			}
		}
		return err
	}
	return nil
}

// isCatalogWriteWriteConflict recognises DuckDB's concurrent-DDL conflict.
func isCatalogWriteWriteConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "write-write conflict") || strings.Contains(msg, "catalog")
}

// lookupLedger returns the stored result for a completed key and ok=true. A missing row returns ok=false
// with no error, meaning the key has never completed and the append should proceed.
func lookupLedger(ctx context.Context, conn *sql.Conn, schema, table, key string) (ledgerRecord, bool, error) {
	const query = `
SELECT rows_appended, bytes_read
FROM main.ducktape_idempotency
WHERE target_schema = ? AND target_table = ? AND idempotency_key = ?`

	var rec ledgerRecord
	err := conn.QueryRowContext(ctx, query, schema, table, key).Scan(&rec.rowsAppended, &rec.bytesRead)
	if errors.Is(err, sql.ErrNoRows) {
		return ledgerRecord{}, false, nil
	}
	if err != nil {
		return ledgerRecord{}, false, err
	}
	return rec, true, nil
}

// insertLedger records a completed append inside the open transaction. A duplicate-key error is returned as
// errDuplicateKey so the caller can fall back to replaying the already-committed result rather than failing.
func insertLedger(ctx context.Context, conn *sql.Conn, schema, table, key string, rowsAppended, bytesRead int64) error {
	const stmt = `
INSERT INTO main.ducktape_idempotency (idempotency_key, target_schema, target_table, rows_appended, bytes_read)
VALUES (?, ?, ?, ?, ?)`
	if _, err := conn.ExecContext(ctx, stmt, key, schema, table, rowsAppended, bytesRead); err != nil {
		if isDuplicateKeyError(err) {
			return errDuplicateKey
		}
		return err
	}
	return nil
}

var errDuplicateKey = errors.New("idempotency key already completed")

// isDuplicateKeyError recognises DuckDB's primary-key/unique constraint violations across driver wrappers.
func isDuplicateKeyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate key") ||
		(strings.Contains(msg, "constraint error") && strings.Contains(msg, "primary key"))
}
