package storage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// The regression tests here pin the "loss — reclaim — re-claim" chain of the
// instance lock at the storage entry point, over every backend. Two workers
// on the same database stand in for two processes (a claim or lease write is
// a statement, and its commit is what another process reads), so a stale
// write, a duplicated claim or a wedged residue is visible exactly as it
// would be in production.

// agoExpr renders a dialect-neutral "this many seconds ago" SQL expression
// for the timestamp columns, so the tests below can age a residue exactly.
func agoExpr(d *testDB, sec int) string {
	switch d.Storage.(type) {
	case *SQLiteStorage:
		return fmt.Sprintf("datetime('now', '-%d seconds')", sec)
	case *PostgresStorage:
		return fmt.Sprintf("NOW() - interval '%d seconds'", sec)
	case *MySQLStorage:
		return fmt.Sprintf("NOW() - INTERVAL %d SECOND", sec)
	}
	return fmt.Sprintf("NOW() - interval '%d seconds'", sec)
}

// backdateLease ages an instance's lease, as the clock would once the
// holder stopped refreshing it. It writes only the expiry: locked_at and
// locked_by keep the residue shape a crashed worker leaves.
func backdateLease(t *testing.T, d *testDB, instanceID string, secAgo int) {
	t.Helper()
	d.exec(t, context.Background(),
		`UPDATE workflow_instances SET lock_expires_at = `+agoExpr(d, secAgo)+` WHERE instance_id = ?`, instanceID)
}

// dropLeaseColumns leaves the residue of a worker that stopped between
// writing locked_by and writing its lease: a holder, but no expiry at all.
// The touch marker the grace period reads is aged by secAgo.
func dropLeaseColumns(t *testing.T, d *testDB, instanceID string, secAgo int) {
	t.Helper()
	d.exec(t, context.Background(),
		`UPDATE workflow_instances
		 SET lock_expires_at = NULL, lock_timeout_seconds = NULL, locked_at = NULL, updated_at = `+agoExpr(d, secAgo)+`
		 WHERE instance_id = ?`, instanceID)
}

// TestStorage_LockLossFencesStaleRound verifies the first requirement at
// storage level: the holder identity of each claim round is distinct — even
// for the same worker — and a stale round's status, output and history
// writes are refused instead of landing over the new holder's result.
func TestStorage_LockLossFencesStaleRound(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d, "fence-1", "wf")

		// Round 1 of worker w claims the instance under one epoch.
		first := NewLockIdentity("w")
		if ok, err := d.TryAcquireLock(ctx, "fence-1", first, 300); err != nil || !ok {
			t.Fatalf("round 1 acquire: %v %v", ok, err)
		}
		backdateLease(t, d, "fence-1", 3600)

		// The same worker's round 2 takes it over under a new epoch, because
		// round 1's lease expired (a crash, a hang, a long pause).
		second := NewLockIdentity("w")
		got, err := d.ClaimResumableWorkflows(ctx, second, []WorkflowVersion{{Name: "wf"}}, 300, 10)
		if err != nil {
			t.Fatalf("round 2 claim: %v", err)
		}
		if len(got) != 1 || got[0].InstanceID != "fence-1" {
			t.Fatalf("round 2 did not reclaim the expired instance: %v", got)
		}

		// Every write round 1 would still issue is refused: the holder check
		// compares the whole epoch, not the worker ID.
		ev := &HistoryEvent{InstanceID: "fence-1", ActivityID: "act:0", EventType: HistoryActivityCompleted, EventData: []byte(`{"round":1}`)}
		if err := d.AppendHistoryIfLocked(ctx, ev, first); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("round 1 history append: want ErrLockNotHeld, got %v", err)
		}
		if err := d.UpdateInstanceStatusIfLocked(ctx, "fence-1", StatusCompleted, "", first); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("round 1 status write: want ErrLockNotHeld, got %v", err)
		}
		if err := d.UpdateInstanceOutputIfLocked(ctx, "fence-1", []byte(`{"round":1}`), first); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("round 1 output write: want ErrLockNotHeld, got %v", err)
		}
		if err := d.UpdateInstanceInputIfLocked(ctx, "fence-1", []byte(`{"round":1}`), first); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("round 1 input write: want ErrLockNotHeld, got %v", err)
		}
		if err := d.RefreshLock(ctx, "fence-1", first, 300); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("round 1 lease refresh: want ErrLockNotHeld, got %v", err)
		}

		// Round 2's own writes land.
		if err := d.AppendHistoryIfLocked(ctx, ev, second); err != nil {
			t.Fatalf("round 2 history append: %v", err)
		}
		if err := d.UpdateInstanceOutputIfLocked(ctx, "fence-1", []byte(`{"round":2}`), second); err != nil {
			t.Fatalf("round 2 output write: %v", err)
		}
		inst, err := d.GetInstance(ctx, "fence-1")
		if err != nil || inst == nil {
			t.Fatalf("re-read instance: %v", err)
		}
		if string(inst.OutputData) != `{"round":2}` {
			t.Fatalf("output = %s; round 1 overwrote round 2", inst.OutputData)
		}
	})
}

// TestStorage_ConcurrentClaimsAreDisjoint verifies the second requirement:
// under true concurrency, workers claiming resumable instances never
// receive the same instance twice. On SQLite (one writer at a time) the
// claims still must not overlap; the test is skipped there only when the
// backend cannot run claims concurrently, which the storage test helper
// reports by backend name.
func TestStorage_ConcurrentClaimsAreDisjoint(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		const n = 20
		const workers = 5
		const batch = 3
		for i := 0; i < n; i++ {
			createTestInstance(t, ctx, d, fmt.Sprintf("dc-%02d", i), "dc_wf")
		}

		var (
			mu      sync.Mutex
			seen    = map[string]string{}
			total   int
			wg      sync.WaitGroup
			start   = make(chan struct{})
			claimEr = make(chan error, workers)
		)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				<-start
				holder := NewLockIdentity(fmt.Sprintf("w%d", w))
				for {
					got, err := d.ClaimResumableWorkflows(ctx, holder, []WorkflowVersion{{Name: "dc_wf"}}, 300, batch)
					if err != nil {
						claimEr <- err
						return
					}
					if len(got) == 0 {
						return
					}
					mu.Lock()
					for _, wf := range got {
						if prev, dup := seen[wf.InstanceID]; dup {
							mu.Unlock()
							claimEr <- fmt.Errorf("instance %s claimed by both %s and w%d", wf.InstanceID, prev, w)
							return
						}
						seen[wf.InstanceID] = fmt.Sprintf("w%d", w)
						total++
					}
					mu.Unlock()
				}
			}(w)
		}
		close(start)
		wg.Wait()
		select {
		case err := <-claimEr:
			t.Fatal(err)
		default:
		}
		if total != n {
			t.Fatalf("claimed %d of %d instances across %d workers", total, n, workers)
		}
	})
}

// TestStorage_LeaseLessResidueIsReclaimed verifies the third requirement's
// residue half: a lock row with no lease at all — a crash between the holder
// write and the expiry write — does not wedge the instance forever. Once it
// has gone untouched for a lease's worth of time it is claimable again; a
// row the protocols just touched is not stolen from a live holder.
func TestStorage_LeaseLessResidueIsReclaimed(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d, "residue-old", "rw")
		createTestInstance(t, ctx, d, "residue-fresh", "rw")
		now := NewLockIdentity("w")
		for _, id := range []string{"residue-old", "residue-fresh"} {
			if ok, err := d.TryAcquireLock(ctx, id, now, 300); err != nil || !ok {
				t.Fatalf("acquire %s: %v %v", id, ok, err)
			}
		}
		dropLeaseColumns(t, d, "residue-old", 7200)
		dropLeaseColumns(t, d, "residue-fresh", 0)

		got, err := d.ClaimResumableWorkflows(ctx, NewLockIdentity("other"), []WorkflowVersion{{Name: "rw"}}, 300, 10)
		if err != nil {
			t.Fatal(err)
		}
		var claimedOld, claimedFresh bool
		for _, wf := range got {
			switch wf.InstanceID {
			case "residue-old":
				claimedOld = true
			case "residue-fresh":
				claimedFresh = true
			}
		}
		if !claimedOld {
			t.Fatal("a lease-less residue that sat for hours is still wedged")
		}
		if claimedFresh {
			t.Fatal("a just-touched lease-less row was stolen from its holder")
		}
	})
}

// TestStorage_SweepReclaimsResidueButNotLiveRuns verifies the third
// requirement's two halves together: the stale-lock sweep releases a crashed
// holder's residue (so the instance becomes claimable again) and leaves a
// live holder's fresh lease untouched.
func TestStorage_SweepReclaimsResidueButNotLiveRuns(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d, "sweep-dead", "sw")
		createTestInstance(t, ctx, d, "sweep-live", "sw")
		deadHolder, liveHolder := NewLockIdentity("dead"), NewLockIdentity("live")
		if ok, err := d.TryAcquireLock(ctx, "sweep-dead", deadHolder, 300); err != nil || !ok {
			t.Fatalf("dead acquire: %v %v", ok, err)
		}
		if ok, err := d.TryAcquireLock(ctx, "sweep-live", liveHolder, 300); err != nil || !ok {
			t.Fatalf("live acquire: %v %v", ok, err)
		}
		backdateLease(t, d, "sweep-dead", 3600)

		stale, err := d.CleanupStaleLocks(ctx, 300)
		if err != nil {
			t.Fatal(err)
		}
		var sawDead, sawLive bool
		for _, s := range stale {
			switch s.InstanceID {
			case "sweep-dead":
				sawDead = true
			case "sweep-live":
				sawLive = true
			}
		}
		if !sawDead {
			t.Fatal("the sweep did not reclaim a crashed holder's expired lease")
		}
		if sawLive {
			t.Fatal("the sweep reclaimed an instance whose lease was still live")
		}

		// The reclaimed instance is now claimable; the live one is not.
		got, err := d.ClaimResumableWorkflows(ctx, NewLockIdentity("next"), []WorkflowVersion{{Name: "sw"}}, 300, 10)
		if err != nil {
			t.Fatal(err)
		}
		var claimedDead, claimedLive bool
		for _, wf := range got {
			switch wf.InstanceID {
			case "sweep-dead":
				claimedDead = true
			case "sweep-live":
				claimedLive = true
			}
		}
		if !claimedDead {
			t.Fatal("the swept instance was not claimable again")
		}
		if claimedLive {
			t.Fatal("a live run's instance was claimed by another worker")
		}
		if inst, _ := d.GetInstance(ctx, "sweep-live"); inst.LockedBy == "" {
			t.Fatal("the sweep cleared a live run's lock")
		}
	})
}

// TestStorage_SweepDoesNotReportARowItDidNotClear verifies that a sweep that
// scans a stale row, then finds another process has re-leased it before the
// release, neither clears the new lease nor reports the instance: the caller
// would otherwise resume an instance a live worker owns.
func TestStorage_SweepDoesNotReportARowItDidNotClear(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d, "mid-1", "mw")
		if ok, err := d.TryAcquireLock(ctx, "mid-1", NewLockIdentity("dead"), 300); err != nil || !ok {
			t.Fatalf("acquire: %v %v", ok, err)
		}
		backdateLease(t, d, "mid-1", 3600)

		// Between the sweep's scan and its release, another worker re-leases
		// the row it had scanned as stale.
		old := sweepBetweenScanAndClear
		sweepBetweenScanAndClear = func(seamCtx context.Context) {
			if ok, err := d.TryAcquireLock(seamCtx, "mid-1", NewLockIdentity("winner"), 300); err != nil || !ok {
				t.Errorf("seam re-lease: %v %v", ok, err)
			}
		}
		t.Cleanup(func() { sweepBetweenScanAndClear = old })

		stale, err := d.CleanupStaleLocks(ctx, 300)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range stale {
			if s.InstanceID == "mid-1" {
				t.Fatal("the sweep reported an instance another worker re-leased mid-sweep")
			}
		}
		if inst, _ := d.GetInstance(ctx, "mid-1"); inst.LockedBy == "" {
			t.Fatal("the sweep cleared a lease another worker installed mid-sweep")
		}
	})
}

// TestStorage_ClaimedRowKeepsItsLease guards the claim against installing a
// lease that the database's own clock would consider stale at once: the
// caller-written times must agree with the staleness test. It is a smoke
// check on the clock agreement the cross-dialect tests above rely on.
func TestStorage_ClaimInstallsAFutureLease(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d, "lease-1", "lw")
		before := time.Now().UTC().Truncate(time.Second)
		got, err := d.ClaimResumableWorkflows(ctx, NewLockIdentity("w"), []WorkflowVersion{{Name: "lw"}}, 5, 10)
		if err != nil || len(got) != 1 {
			t.Fatalf("claim: %v %v", got, err)
		}
		inst, err := d.GetInstance(ctx, "lease-1")
		if err != nil || inst == nil || inst.LockExpiresAt == nil {
			t.Fatalf("re-read lease: %v", err)
		}
		if !inst.LockExpiresAt.After(before) {
			t.Fatalf("claim installed an already-expired lease: %v", *inst.LockExpiresAt)
		}
		// A second claim right away sees a live lease and takes nothing.
		if again, err := d.ClaimResumableWorkflows(ctx, NewLockIdentity("w2"), []WorkflowVersion{{Name: "lw"}}, 5, 10); err != nil || len(again) != 0 {
			t.Fatalf("second claim took a live lease: %v %v", again, err)
		}
	})
}

// TestStorage_ClaimHonoursFramework keeps the claim scoped to this runtime: a
// worker must not claim another runtime's instances, whatever the workflow
// name and version.
func TestStorage_ClaimHonoursFramework(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		now := time.Now()
		for id, fw := range map[string]string{"fw-go": "go", "fw-python": "python"} {
			if err := d.CreateInstance(ctx, &WorkflowInstance{
				InstanceID: id, WorkflowName: "fw_wf", Framework: fw, Status: StatusRunning,
				InputData: []byte(`{}`), StartedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := d.ClaimResumableWorkflows(ctx, NewLockIdentity("w"), []WorkflowVersion{{Name: "fw_wf"}}, 300, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].InstanceID != "fw-go" {
			t.Fatalf("claim took %v; want only the go instance", got)
		}
	})
}

// TestStorage_ReclaimResidueContinuesRun ties the chain together: a claim
// that crashed leaves its lease behind, the lease expires, another worker's
// claim takes the instance, and the instance runs to completion under the
// new holder — while the original holder's writes stay refused throughout.
func TestStorage_CrashedClaimResidueContinuesUnderNewHolder(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d, "crash-1", "cw")
		crashed := NewLockIdentity("w-crashed")
		if got, err := d.ClaimResumableWorkflows(ctx, crashed, []WorkflowVersion{{Name: "cw"}}, 300, 10); err != nil || len(got) != 1 {
			t.Fatalf("crashed claim: %v %v", got, err)
		}
		// The process dies; its lease runs out.
		backdateLease(t, d, "crash-1", 3600)

		next := NewLockIdentity("w-next")
		got, err := d.ClaimResumableWorkflows(ctx, next, []WorkflowVersion{{Name: "cw"}}, 300, 10)
		if err != nil || len(got) != 1 || got[0].InstanceID != "crash-1" {
			t.Fatalf("residue was not reclaimable: %v %v", got, err)
		}
		if err := d.UpdateInstanceStatusIfLocked(ctx, "crash-1", StatusRunning, "", next); err != nil {
			t.Fatalf("new holder cannot mark running: %v", err)
		}
		if err := d.AppendHistoryIfLocked(ctx, &HistoryEvent{
			InstanceID: "crash-1", ActivityID: "act:0", EventType: HistoryActivityCompleted, EventData: []byte(`{"by":"next"}`),
		}, next); err != nil {
			t.Fatalf("new holder cannot append history: %v", err)
		}
		if err := d.UpdateInstanceOutputIfLocked(ctx, "crash-1", []byte(`{"ok":true}`), next); err != nil {
			t.Fatalf("new holder cannot complete: %v", err)
		}

		// The crashed holder's late writes, should any still arrive, are all
		// refused, and the completed result stands.
		if err := d.UpdateInstanceOutputIfLocked(ctx, "crash-1", []byte(`{"late":true}`), crashed); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("crashed holder's output write: want ErrLockNotHeld, got %v", err)
		}
		if err := d.AppendHistoryIfLocked(ctx, &HistoryEvent{
			InstanceID: "crash-1", ActivityID: "act:1", EventType: HistoryActivityCompleted,
		}, crashed); !errors.Is(err, ErrLockNotHeld) {
			t.Fatalf("crashed holder's history write: want ErrLockNotHeld, got %v", err)
		}
		inst, _ := d.GetInstance(ctx, "crash-1")
		if inst.Status != StatusCompleted || string(inst.OutputData) != `{"ok":true}` {
			t.Fatalf("final instance = %s %s; want the new holder's completed result", inst.Status, inst.OutputData)
		}
	})
}

// TestStorage_ClaimExcludesTerminalInstances: a terminated instance is
// absorbing; a claim must not resurrect it just because its lease expired.
func TestStorage_ClaimExcludesTerminalInstances(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d, "term-1", "tw")
		if ok, err := d.TryAcquireLock(ctx, "term-1", NewLockIdentity("w"), 300); err != nil || !ok {
			t.Fatalf("acquire: %v %v", ok, err)
		}
		d.exec(t, ctx, `UPDATE workflow_instances SET status = 'cancelled' WHERE instance_id = ?`, "term-1")
		backdateLease(t, d, "term-1", 3600)

		got, err := d.ClaimResumableWorkflows(ctx, NewLockIdentity("w2"), []WorkflowVersion{{Name: "tw"}}, 300, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("claim resurrected a cancelled instance: %v", got)
		}
	})
}
