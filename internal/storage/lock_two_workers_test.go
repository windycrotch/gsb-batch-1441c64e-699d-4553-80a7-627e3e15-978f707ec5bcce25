package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests here model two worker processes competing for one instance with
// two independent SQLiteStorage handles over the same database file. Two
// handles, unlike two goroutines on one handle, cannot share an in-process
// lock or a snapshot cache: every observation crosses the database's
// commit boundary, as it does between real workers. They need no container,
// so the acceptance path runs anywhere.

func twoWorkerStorage(t *testing.T) (a, b *SQLiteStorage, ctx context.Context) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "two-workers.db")
	init, err := NewSQLiteStorage(path)
	if err != nil {
		t.Fatalf("open init storage: %v", err)
	}
	if err := InitializeTestSchema(context.Background(), init); err != nil {
		_ = init.Close()
		t.Fatalf("initialize schema: %v", err)
	}
	// Close the schema-creating handle before the workers open theirs, so
	// the temp directory is releasable on Windows when the test ends.
	_ = init.Close()
	_ = os.Remove(path + "-shm")
	_ = os.Remove(path + "-wal")

	open := func() *SQLiteStorage {
		s, err := NewSQLiteStorage(path)
		if err != nil {
			t.Fatalf("open storage handle: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	a, b = open(), open()
	return a, b, context.Background()
}

func newWorkerInstance(t *testing.T, ctx context.Context, s Storage, id, wf string) {
	t.Helper()
	now := time.Now()
	if err := s.CreateInstance(ctx, &WorkflowInstance{
		InstanceID: id, WorkflowName: wf, Status: StatusRunning,
		InputData: []byte(`{}`), StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

// ageLease ages the lease through one worker's connection, as another worker's
// clock would once the holder stopped refreshing it.
func ageLease(t *testing.T, s Storage, id string, sec int) {
	t.Helper()
	if _, err := s.Conn(context.Background()).ExecContext(context.Background(),
		fmt.Sprintf(`UPDATE workflow_instances SET lock_expires_at = datetime('now', '-%d seconds') WHERE instance_id = ?`, sec), id); err != nil {
		t.Fatalf("age lease of %s: %v", id, err)
	}
}

// TestTwoWorkers_OnlyOneAdvancesAnInstance: two workers claim the same
// instance at the same moment; exactly one gets it, and the other leaves it
// alone rather than running it a second time.
func TestTwoWorkers_OnlyOneAdvancesAnInstance(t *testing.T) {
	a, b, ctx := twoWorkerStorage(t)
	newWorkerInstance(t, ctx, a, "race-1", "rw")

	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	claimers := []struct {
		s      *SQLiteStorage
		worker string
	}{{a, "wA"}, {b, "wB"}}
	for _, c := range claimers {
		wg.Add(1)
		go func(c struct {
			s      *SQLiteStorage
			worker string
		}) {
			defer wg.Done()
			<-start
			got, err := c.s.ClaimResumableWorkflows(ctx, NewLockIdentity(c.worker), []WorkflowVersion{{Name: "rw"}}, 300, 10)
			if err != nil {
				t.Errorf("%s claim: %v", c.worker, err)
				return
			}
			if len(got) == 1 && got[0].InstanceID == "race-1" {
				wins.Add(1)
			}
		}(c)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d workers claimed the same instance; want exactly 1", wins.Load())
	}
}

// TestTwoWorkers_LostRoundWritesAreRefused: worker A's run loses its lease
// to B's takeover, and A's later status/output/history writes are refused,
// leaving B's result intact. This is the full loss → reclaim → re-claim
// chain over two handles.
func TestTwoWorkers_LostRoundWritesAreRefused(t *testing.T) {
	a, b, ctx := twoWorkerStorage(t)
	newWorkerInstance(t, ctx, a, "loss-1", "rw")

	roundA := NewLockIdentity("wA")
	if got, err := a.ClaimResumableWorkflows(ctx, roundA, []WorkflowVersion{{Name: "rw"}}, 300, 10); err != nil || len(got) != 1 {
		t.Fatalf("A claim: %v %v", got, err)
	}
	// A's run is still in flight (say, paused in a long activity) when its
	// lease runs out.
	ageLease(t, b, "loss-1", 3600)

	roundB := NewLockIdentity("wB")
	if got, err := b.ClaimResumableWorkflows(ctx, roundB, []WorkflowVersion{{Name: "rw"}}, 300, 10); err != nil || len(got) != 1 {
		t.Fatalf("B reclaim: %v %v", got, err)
	}
	if err := b.AppendHistoryIfLocked(ctx, &HistoryEvent{
		InstanceID: "loss-1", ActivityID: "act:0", EventType: HistoryActivityCompleted, EventData: []byte(`{"by":"B"}`),
	}, roundB); err != nil {
		t.Fatalf("B history: %v", err)
	}
	if err := b.UpdateInstanceOutputIfLocked(ctx, "loss-1", []byte(`{"by":"B"}`), roundB); err != nil {
		t.Fatalf("B output: %v", err)
	}

	// A's late writes all lose.
	for name, err := range map[string]error{
		"status": a.UpdateInstanceStatusIfLocked(ctx, "loss-1", StatusFailed, "", roundA),
		"output": a.UpdateInstanceOutputIfLocked(ctx, "loss-1", []byte(`{"by":"A"}`), roundA),
		"history": a.AppendHistoryIfLocked(ctx, &HistoryEvent{
			InstanceID: "loss-1", ActivityID: "act:1", EventType: HistoryActivityCompleted,
		}, roundA),
		"input": a.UpdateInstanceInputIfLocked(ctx, "loss-1", []byte(`{"by":"A"}`), roundA),
	} {
		if !errors.Is(err, ErrLockNotHeld) {
			t.Errorf("A's late %s write: want ErrLockNotHeld, got %v", name, err)
		}
	}
	inst, err := b.GetInstance(ctx, "loss-1")
	if err != nil || inst == nil {
		t.Fatalf("re-read: %v", err)
	}
	if string(inst.OutputData) != `{"by":"B"}` || inst.Status != StatusCompleted {
		t.Fatalf("final = %s %s; A overwrote B", inst.Status, inst.OutputData)
	}
}

// TestTwoWorkers_CrashResidueReclaimed: A claims, then disappears without
// running (the crash a claim leaves behind). After the lease passes, B
// claims the residue and finishes the instance.
func TestTwoWorkers_CrashResidueReclaimed(t *testing.T) {
	a, b, ctx := twoWorkerStorage(t)
	newWorkerInstance(t, ctx, a, "crash-1", "cw")

	if got, err := a.ClaimResumableWorkflows(ctx, NewLockIdentity("wA"), []WorkflowVersion{{Name: "cw"}}, 300, 10); err != nil || len(got) != 1 {
		t.Fatalf("A claim: %v %v", got, err)
	}
	ageLease(t, b, "crash-1", 3600)

	roundB := NewLockIdentity("wB")
	got, err := b.ClaimResumableWorkflows(ctx, roundB, []WorkflowVersion{{Name: "cw"}}, 300, 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("residue not reclaimable by B: %v %v", got, err)
	}
	if err := b.UpdateInstanceStatusIfLocked(ctx, "crash-1", StatusRunning, "", roundB); err != nil {
		t.Fatalf("B running: %v", err)
	}
	if err := b.UpdateInstanceOutputIfLocked(ctx, "crash-1", []byte(`{"done":true}`), roundB); err != nil {
		t.Fatalf("B output: %v", err)
	}
	inst, _ := b.GetInstance(ctx, "crash-1")
	if inst.Status != StatusCompleted || string(inst.OutputData) != `{"done":true}` {
		t.Fatalf("residue was not carried to completion: %s %s", inst.Status, inst.OutputData)
	}
}

// TestTwoWorkers_LeaseLessResidueReclaimed: the crash happened between
// writing the holder and writing the lease, so only the holder is there.
// Once the row has sat untouched for a lease, B can claim it; a row touched
// just now is not stolen from a holder that may still be working.
func TestTwoWorkers_LeaseLessResidueReclaimed(t *testing.T) {
	a, b, ctx := twoWorkerStorage(t)
	newWorkerInstance(t, ctx, a, "old-1", "cw")
	newWorkerInstance(t, ctx, a, "fresh-1", "cw")
	for _, id := range []string{"old-1", "fresh-1"} {
		if ok, err := a.TryAcquireLock(ctx, id, NewLockIdentity("wA"), 300); err != nil || !ok {
			t.Fatalf("acquire %s: %v %v", id, ok, err)
		}
	}
	// old-1: the lease write never happened, and it has sat for hours.
	// fresh-1: the lease write never happened, but a protocol touched it a
	// moment ago (so it may be a holder still at work).
	a.Conn(ctx).ExecContext(ctx, `UPDATE workflow_instances
		SET lock_expires_at = NULL, locked_at = NULL, updated_at = datetime('now', '-3 hours')
		WHERE instance_id = ?`, "old-1")
	a.Conn(ctx).ExecContext(ctx, `UPDATE workflow_instances
		SET lock_expires_at = NULL, locked_at = NULL, updated_at = datetime('now')
		WHERE instance_id = ?`, "fresh-1")

	got, err := b.ClaimResumableWorkflows(ctx, NewLockIdentity("wB"), []WorkflowVersion{{Name: "cw"}}, 300, 10)
	if err != nil {
		t.Fatal(err)
	}
	var oldClaimed, freshClaimed bool
	for _, wf := range got {
		switch wf.InstanceID {
		case "old-1":
			oldClaimed = true
		case "fresh-1":
			freshClaimed = true
		}
	}
	if !oldClaimed {
		t.Fatal("the long-untouched lease-less residue was not reclaimed")
	}
	if freshClaimed {
		t.Fatal("a just-touched lease-less row was stolen")
	}
}

// TestTwoWorkers_SweepResidueThenRuns: the leader's sweep frees A's crashed
// residue, then a run under a fresh epoch carries it to completion; a live
// B run beside it is not touched by the sweep.
func TestTwoWorkers_SweepResidueThenRuns(t *testing.T) {
	a, b, ctx := twoWorkerStorage(t)
	newWorkerInstance(t, ctx, a, "sweep-dead", "cw")
	newWorkerInstance(t, ctx, a, "sweep-live", "cw")
	if ok, err := a.TryAcquireLock(ctx, "sweep-dead", NewLockIdentity("dead"), 300); err != nil || !ok {
		t.Fatalf("dead acquire: %v %v", ok, err)
	}
	if ok, err := b.TryAcquireLock(ctx, "sweep-live", NewLockIdentity("live"), 300); err != nil || !ok {
		t.Fatalf("live acquire: %v %v", ok, err)
	}
	ageLease(t, b, "sweep-dead", 3600)

	stale, err := a.CleanupStaleLocks(ctx, 300)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 1 || stale[0].InstanceID != "sweep-dead" {
		t.Fatalf("sweep reclaimed %v; want only the dead holder's instance", stale)
	}
	inst, _ := b.GetInstance(ctx, "sweep-live")
	if inst.LockedBy == "" {
		t.Fatal("the sweep cleared a live run's lock")
	}

	roundC := NewLockIdentity("wC")
	if ok, err := a.TryAcquireLock(ctx, "sweep-dead", roundC, 300); err != nil || !ok {
		t.Fatalf("re-acquire swept instance: %v %v", ok, err)
	}
	if err := a.UpdateInstanceOutputIfLocked(ctx, "sweep-dead", []byte(`{"ok":true}`), roundC); err != nil {
		t.Fatalf("complete swept instance: %v", err)
	}
}
