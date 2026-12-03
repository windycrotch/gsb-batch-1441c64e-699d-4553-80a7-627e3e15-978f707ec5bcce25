package repository

import (
	"testing"
	"time"
)

// RepairStuckWorkflow reclaims a held, untouched workflow in one guarded update
// and hands it back due now with no executor.
func TestRepairStuckWorkflowReclaimsAnUntouchedHold(t *testing.T) {
	repo, _ := newWorkflowRepo(t)
	id, err := repo.Save(newWorkflow("ext-repair-ok"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	saved, err := repo.FindByID(id)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if !repo.MarkWorkflowAsScheduledForExecution(id, 9, saved.Modified) {
		t.Fatal("claim failed")
	}
	held, err := repo.FindByID(id)
	if err != nil {
		t.Fatalf("FindByID held: %v", err)
	}

	if !repo.RepairStuckWorkflow(id, held.Modified) {
		t.Fatal("the reclaim of a held, untouched workflow did not match")
	}

	after, err := repo.FindByID(id)
	if err != nil {
		t.Fatalf("FindByID after: %v", err)
	}
	if after.Status != "IN_PROGRESS" {
		t.Errorf("status = %q, want IN_PROGRESS", after.Status)
	}
	if after.ExecutorID.Valid {
		t.Errorf("executor_id = %v, want NULL", after.ExecutorID.String)
	}
}

// A second repair with the old modified value matches nothing: duplicate repairs
// must not produce duplicate side effects.
func TestRepairStuckWorkflowIsIdempotentOnTheSameVersion(t *testing.T) {
	repo, _ := newWorkflowRepo(t)
	id, err := repo.Save(newWorkflow("ext-repair-idem"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	saved, _ := repo.FindByID(id)
	if !repo.MarkWorkflowAsScheduledForExecution(id, 9, saved.Modified) {
		t.Fatal("claim failed")
	}
	// Pin an unambiguously old modified so the repair's new timestamp cannot round
	// to the same millisecond, which would hide whether the guard actually moved.
	old := time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05.000")
	if _, err := repo.db.Exec(`UPDATE workflow SET modified = ? WHERE id = ?`, old, id); err != nil {
		t.Fatalf("age row: %v", err)
	}
	stale, _ := repo.FindByID(id)
	staleModified := stale.Modified

	if !repo.RepairStuckWorkflow(id, staleModified) {
		t.Fatal("first reclaim failed")
	}
	if repo.RepairStuckWorkflow(id, staleModified) {
		t.Error("the second reclaim matched the already-repaired row")
	}
}

// Repair must not touch a row another node re-claimed and finished, nor one a
// manual change moved to LOCK: only held statuses are reclaimable.
func TestRepairStuckWorkflowLeavesFinishedAndLockedRowsAlone(t *testing.T) {
	repo, _ := newWorkflowRepo(t)

	finished, err := repo.Save(newWorkflow("ext-repair-finished"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := repo.UpdateWorkflowStatus(finished, "FINISHED"); err != nil {
		t.Fatalf("finish: %v", err)
	}
	finRow, _ := repo.FindByID(finished)
	if repo.RepairStuckWorkflow(finished, finRow.Modified) {
		t.Error("a FINISHED workflow was reclaimed")
	}
	finAfter, _ := repo.FindByID(finished)
	if finAfter.Status != "FINISHED" {
		t.Errorf("FINISHED row changed to %s", finAfter.Status)
	}

	locked, err := repo.Save(newWorkflow("ext-repair-locked"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	lockRow, _ := repo.FindByID(locked)
	if !repo.LockWorkflowByModified(locked, lockRow.Modified) {
		t.Fatal("manual lock failed")
	}
	// the lock changed modified; pass the stale value as a repair would read it
	if repo.RepairStuckWorkflow(locked, lockRow.Modified) {
		t.Error("a manually LOCKED workflow was reclaimed")
	}
	lockAfter, _ := repo.FindByID(locked)
	if lockAfter.Status != "LOCK" {
		t.Errorf("LOCK row changed to %s", lockAfter.Status)
	}
}

// A crash between rescheduling a run and clearing the executor id leaves an
// IN_PROGRESS row that still carries the dead holder. The repair must reclaim it
// too, not just SCHEDULED/EXECUTING rows.
func TestRepairStuckWorkflowReclaimsAnInProgressHold(t *testing.T) {
	repo, _ := newWorkflowRepo(t)
	id, err := repo.Save(newWorkflow("ext-repair-inprogress"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	saved, _ := repo.FindByID(id)
	if !repo.MarkWorkflowAsScheduledForExecution(id, 9, saved.Modified) {
		t.Fatal("claim failed")
	}
	// Simulate the crash window: IN_PROGRESS but still held by executor 9.
	if err := repo.UpdateWorkflowStatus(id, "IN_PROGRESS"); err != nil {
		t.Fatalf("reschedule: %v", err)
	}
	row, _ := repo.FindByID(id)
	if !row.ExecutorID.Valid {
		t.Fatal("test setup: expected the row to remain held")
	}

	if !repo.RepairStuckWorkflow(id, row.Modified) {
		t.Fatal("an IN_PROGRESS row still carrying a dead holder was not reclaimed")
	}
	after, _ := repo.FindByID(id)
	if after.ExecutorID.Valid || after.Status != "IN_PROGRESS" {
		t.Errorf("after repair: status=%s executor=%v, want IN_PROGRESS with no holder", after.Status, after.ExecutorID)
	}
}

// SaveWorkflowVariablesIfCurrent succeeds on the current modified and fails once
// the row has moved, so a manual state-var write cannot overwrite a claim/repair.
func TestSaveWorkflowVariablesIfCurrentGuardsOnModified(t *testing.T) {
	repo, _ := newWorkflowRepo(t)
	id, err := repo.Save(newWorkflow("ext-vars-guard"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	before, _ := repo.FindByID(id)

	if err := repo.SaveWorkflowVariablesIfCurrent(id, `{"k":"v"}`, before.Modified); err != nil {
		t.Fatalf("guarded write on the current version: %v", err)
	}
	after, _ := repo.FindByID(id)
	if after.StateVars.String != `{"k":"v"}` {
		t.Errorf("state vars = %q", after.StateVars.String)
	}

	// The write touched modified, so the old value is now stale.
	if err := repo.SaveWorkflowVariablesIfCurrent(id, `{"k":"w"}`, before.Modified); err != ErrWorkflowChanged {
		t.Errorf("stale write error = %v, want ErrWorkflowChanged", err)
	}
	still, _ := repo.FindByID(id)
	if still.StateVars.String != `{"k":"v"}` {
		t.Errorf("a stale write changed the vars to %q", still.StateVars.String)
	}
}

// A claim winning the row between the read and a state-var write makes the write
// fail, proving mutual exclusion with the scheduler's claim.
func TestSaveWorkflowVariablesIfCurrentLosesToAClaim(t *testing.T) {
	repo, _ := newWorkflowRepo(t)
	id, err := repo.Save(newWorkflow("ext-vars-claim"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	before, _ := repo.FindByID(id)

	if !repo.MarkWorkflowAsScheduledForExecution(id, 5, before.Modified) {
		t.Fatal("claim failed")
	}
	if err := repo.SaveWorkflowVariablesIfCurrent(id, `{"k":"v"}`, before.Modified); err != ErrWorkflowChanged {
		t.Errorf("write after a claim: %v, want ErrWorkflowChanged", err)
	}
}
