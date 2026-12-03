package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/artie-labs/ducktape/api/pkg/ducktape"
	"github.com/artie-labs/ducktape/internal/utils"
	_ "github.com/duckdb/duckdb-go/v2"
)

func runtimeYield() { runtime.Gosched() }

func TestKeyedMutexSerializesSameKey(t *testing.T) {
	km := newKeyedMutex()
	scope := idempotencyScope{dsn: "d", database: "db", schema: "main", table: "t", key: "k1"}

	var inside atomic.Int32
	var maxInside atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release := km.lock(scope)
			cur := inside.Add(1)
			for {
				seen := maxInside.Load()
				if cur <= seen || maxInside.CompareAndSwap(seen, cur) {
					break
				}
			}
			// Hold briefly to raise the chance of overlap if locking were broken.
			runtimeYield()
			inside.Add(-1)
			release()
		}()
	}
	wg.Wait()

	if got := maxInside.Load(); got != 1 {
		t.Fatalf("same-key requests must be serialised, but observed %d concurrent holders", got)
	}
	if len(km.locks) != 0 {
		t.Fatalf("released entries must be removed, map still has %d entries", len(km.locks))
	}
}

func TestKeyedMutexDifferentKeysRunConcurrentlyAndDoNotShareLocks(t *testing.T) {
	km := newKeyedMutex()
	scopeA := idempotencyScope{dsn: "d", database: "db", schema: "main", table: "t", key: "a"}
	scopeB := idempotencyScope{dsn: "d", database: "db", schema: "main", table: "t", key: "b"}
	scopeC := idempotencyScope{dsn: "d", database: "other", schema: "main", table: "t", key: "a"} // same key, different db

	relA := km.lock(scopeA)
	relB := km.lock(scopeB)
	relC := km.lock(scopeC)
	if len(km.locks) != 3 {
		t.Fatalf("expected 3 distinct lock entries, got %d", len(km.locks))
	}
	relA()
	relB()
	relC()
	if len(km.locks) != 0 {
		t.Fatalf("expected all entries removed after release, got %d", len(km.locks))
	}
}

func TestIsDuplicateKeyError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{errors.New(`Constraint Error: Duplicate key "k: x" violates primary key constraint`), true},
		{errors.New("constraint error: violation of primary key"), true},
		{errors.New("some unrelated failure"), false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := isDuplicateKeyError(tc.err); got != tc.want {
			t.Errorf("isDuplicateKeyError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestAppendErrorClassification(t *testing.T) {
	ce := contentError("bad row")
	if ce.Retryable() {
		t.Error("content errors must not be retryable")
	}
	te := transientError(errors.New("reset"), "stream failed")
	if !te.Retryable() {
		t.Error("transient errors must be retryable")
	}
	var target *AppendError
	if !errors.As(ce, &target) || target.kind != kindContent {
		t.Error("errors.As must recover the content AppendError")
	}
}

// openLedgerConn creates the ledger table on a fresh connection and returns it for direct ledger assertions.
func openLedgerConn(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	connector, err := utils.NewConnector(ctx, dsn)
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	defer connector.Close()
	conn, err := connector.GetDB().Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	if err := ensureLedgerTable(ctx, conn); err != nil {
		t.Fatalf("ensure ledger: %v", err)
	}
}

func TestLedgerInsertLookupAndDuplicate(t *testing.T) {
	dsn := "test_ledger_unit.db"
	t.Cleanup(func() { os.Remove(dsn) })
	os.Remove(dsn)
	ctx := context.Background()
	if _, err := Execute(ctx, dsn, ducktape.ExecuteRequest{
		Statements: []ducktape.ExecuteStatement{{Query: `CREATE TABLE t_ledger (id INTEGER)`}},
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	openLedgerConn(t, dsn)

	connector, err := utils.NewConnector(ctx, dsn)
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	defer connector.Close()
	conn, err := connector.GetDB().Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()

	if _, found, err := lookupLedger(ctx, conn, "main", "t_ledger", "k1"); err != nil || found {
		t.Fatalf("expected missing key, got found=%v err=%v", found, err)
	}
	if err := insertLedger(ctx, conn, "main", "t_ledger", "k1", 7, 99); err != nil {
		t.Fatalf("insert: %v", err)
	}
	rec, found, err := lookupLedger(ctx, conn, "main", "t_ledger", "k1")
	if err != nil || !found {
		t.Fatalf("expected stored key, got found=%v err=%v", found, err)
	}
	if rec.rowsAppended != 7 || rec.bytesRead != 99 {
		t.Errorf("stored record = %+v, want rows=7 bytes=99", rec)
	}
	if err := insertLedger(ctx, conn, "main", "t_ledger", "k1", 8, 1); !errors.Is(err, errDuplicateKey) {
		t.Fatalf("expected errDuplicateKey, got %v", err)
	}
}

func TestAppendResultZeroValueWhenFailing(t *testing.T) {
	// Sanity: the result returned alongside an error carries counters accumulated so far but no commit happens.
	dsn := "test_append_fail_counters.db"
	t.Cleanup(func() { os.Remove(dsn) })
	os.Remove(dsn)
	ctx := context.Background()
	if _, err := Execute(ctx, dsn, ducktape.ExecuteRequest{
		Statements: []ducktape.ExecuteStatement{{Query: `CREATE TABLE t_fail (id INTEGER, name VARCHAR)`}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// 2 valid rows then an un-castable value; the transaction must roll back so the table stays empty.
	ndjson := "{\"rv\":[1,\"a\"]}\n{\"rv\":[2,\"b\"]}\n{\"rv\":[\"nope\",\"c\"]}\n"
	res, err := AppendWithOptions(ctx, AppendOptions{
		DSN: dsn, Database: "test_append_fail_counters", Schema: "main", Table: "t_fail", IdempotencyKey: "k",
	}, strings.NewReader(ndjson))
	if err == nil {
		t.Fatal("expected a content error, got nil")
	}
	var ae *AppendError
	if !errors.As(err, &ae) || ae.Retryable() {
		t.Fatalf("expected a non-retryable content error, got %v", err)
	}
	if res.RowsAppended != 2 {
		t.Errorf("expected counters to show 2 processed rows before the bad one, got %d", res.RowsAppended)
	}
	if n := tableCount(t, ctx, dsn, "t_fail"); n != 0 {
		t.Fatalf("rolled-back append must leave 0 rows, table has %d", n)
	}
	if n := tableCountOrZero(t, ctx, dsn, ledgerTable); n != 0 {
		t.Fatalf("rolled-back append must not write a ledger row, ledger has %d", n)
	}
}

// tableCountOrZero counts rows in a table that may not exist yet (e.g. the ledger before any successful key).
func tableCountOrZero(t *testing.T, ctx context.Context, dsn, table string) int {
	rows, err := Query(ctx, dsn, ducktape.QueryRequest{Query: fmt.Sprintf("SELECT COUNT(*) AS n FROM %s", table)})
	if err != nil {
		if isMissingTableError(err) {
			return 0
		}
		t.Fatalf("count %s: %v", table, err)
	}
	n, ok := rows[0]["n"].(int64)
	if !ok {
		t.Fatalf("count returned %T", rows[0]["n"])
	}
	return int(n)
}

func tableCount(t *testing.T, ctx context.Context, dsn, table string) int {
	t.Helper()
	rows, err := Query(ctx, dsn, ducktape.QueryRequest{Query: fmt.Sprintf("SELECT COUNT(*) AS n FROM %s", table)})
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	n, ok := rows[0]["n"].(int64)
	if !ok {
		t.Fatalf("count returned %T", rows[0]["n"])
	}
	return int(n)
}
