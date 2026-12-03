package storage

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// A lock outlives its holder in two ways, and a reclaim must recognize both:
//
//   - The lease the holder stamped ran out. Every protocol that takes an
//     instance lock stamps lock_expires_at and a running execution refreshes
//     it, so an expired lease means the holder stopped refreshing (a crash,
//     a hang, a worker that went away).
//   - The row names a holder but carries no lease at all. A writer that
//     stops between writing locked_by and writing lock_expires_at leaves
//     exactly that, and so may a row written by a hand or an older version.
//     Without a special case such rows are wedged forever: comparing a NULL
//     expiry is NULL, so no claim, sweep or acquisition ever matches them,
//     and the instance never runs again.
//
// The second case is reclaimed only once the row has gone untouched for
// graceSec seconds — as long as a lease lasts — so a row a protocol touched a
// moment ago, and that somehow lost its expiry, is not stolen from a holder
// still working. A live holder always carries a fresh lease, so it matches
// neither case.
//
// The comparison instants are passed in by the caller (the app's clock) rather
// than read from the database: the protocols that stamp leases (TryAcquireLock,
// RefreshLock, claims) write the app's clock, and mixing it with the database's
// NOW() would let clock skew between app and database declare a fresh lease
// stale — the sweep would steal instances that are still running.

// lockTimeDialect renders the fragment of a staleness test that is specific
// to one SQL dialect. SQLite keeps timestamps as TEXT and needs datetime()
// around them; PostgreSQL and MySQL keep native timestamp columns.
type lockTimeDialect struct {
	// column normalizes a datetime column for comparison.
	column func(string) string
	// absent renders "col holds no value". A SQLite TEXT column can hold ''
	// where NULL was meant, and comparing '' as a timestamp yields NULL; the
	// native timestamp columns of the other dialects can only hold NULL.
	absent func(string) string
	// param binds a time for a datetime comparison.
	param func(time.Time) any
}

var (
	sqliteLockTime = lockTimeDialect{
		column: func(col string) string { return "datetime(" + col + ")" },
		absent: func(col string) string { return "(" + col + " IS NULL OR " + col + " = '')" },
		param:  func(t time.Time) any { return canonicalTS(t) },
	}
	postgresLockTime = lockTimeDialect{
		column: func(col string) string { return col },
		absent: func(col string) string { return col + " IS NULL" },
		param:  func(t time.Time) any { return t.UTC() },
	}
	mysqlLockTime = lockTimeDialect{
		column: func(col string) string { return col },
		absent: func(col string) string { return col + " IS NULL" },
		param:  func(t time.Time) any { return t.UTC() },
	}
)

// staleLockCond renders the staleness condition for a row that a claim or
// sweep may take over, and the two arguments it binds in the order they
// appear in the SQL text: the instant "now", then the cutoff a lease-less
// residue must predate. next renders the dialect's next placeholder.
func (d lockTimeDialect) staleLockCond(now, cutoff time.Time, next func() string) (string, []any) {
	nowP, cutoffP := next(), next()
	return fmt.Sprintf(
			`(%s < %s OR (%s AND locked_by <> '' AND COALESCE(%s, %s) < %s))`,
			d.column("lock_expires_at"), d.column(nowP),
			d.absent("lock_expires_at"),
			d.column("locked_at"), d.column("updated_at"), d.column(cutoffP)),
		[]any{d.param(now), d.param(cutoff)}
}

// leaseCutoff answers the cutoff for a graceSec-long lease: the instant a
// lease-less residue must predate to count as stale. A non-positive grace is
// raised to one second so a residue is never "immediately stale".
func leaseCutoff(now time.Time, graceSec int) time.Time {
	if graceSec < 1 {
		graceSec = 1
	}
	return now.Add(-time.Duration(graceSec) * time.Second)
}

// runSweepSeam calls the test seam, if one is installed, after a sweep's scan.
func runSweepSeam(ctx context.Context) {
	if sweepBetweenScanAndClear != nil {
		sweepBetweenScanAndClear(ctx)
	}
}

// sweepBetweenScanAndClear runs between a sweep's scan and its release. It is
// nil in production; a test sets it to re-lease a scanned row (or do anything
// else) and check that the sweep's release and report are conditional.
var sweepBetweenScanAndClear func(ctx context.Context)

// onlyUnlocked filters stale to the instances a sweep actually cleared. A
// row another process re-leased between the sweep's scan and its release is
// held again (locked_by set) and is not part of the sweep's result, so the
// caller resumes only what it freed. next renders the dialect's placeholder.
func onlyUnlocked(ctx context.Context, conn Executor, stale []StaleWorkflowInfo, next func() string) ([]StaleWorkflowInfo, error) {
	if len(stale) == 0 {
		return stale, nil
	}
	names := make(map[string]string, len(stale))
	placeholders := make([]string, 0, len(stale))
	args := make([]any, 0, len(stale))
	for _, s := range stale {
		names[s.InstanceID] = s.WorkflowName
		placeholders = append(placeholders, next())
		args = append(args, s.InstanceID)
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT instance_id FROM workflow_instances
		WHERE instance_id IN (`+strings.Join(placeholders, ",")+`)
		AND (locked_by IS NULL OR locked_by = '')
	`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	cleared := make([]StaleWorkflowInfo, 0, len(stale))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		cleared = append(cleared, StaleWorkflowInfo{InstanceID: id, WorkflowName: names[id]})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cleared, nil
}
