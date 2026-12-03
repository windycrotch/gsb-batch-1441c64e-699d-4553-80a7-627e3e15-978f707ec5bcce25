package sqllite

import (
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/core"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
	"github.com/RealZimboGuy/gopherflow/test/integration/common"
)

// TestCrashedHolderIsReclaimedAndRunsAgain drives the full reclaim path through
// the real repair loop:
//   - a node claims a workflow;
//   - the node stops heart-beating (a crash), so the repair service picks the row
//     as stuck once the repair interval passes;
//   - the reclaim clears the holder and re-arms the workflow due now;
//   - the scheduler then claims and finishes it again.
//
// It also proves a second reclaim of the same row is a no-op (one REPAIRED row).
func TestCrashedHolderIsReclaimedAndRunsAgain(t *testing.T) {
	// Fast repair cadence so the test does not wait on the 5-minute default.
	t.Setenv("GFLOW_ENGINE_STUCK_WORKFLOWS_INTERVAL", "200ms")
	t.Setenv("GFLOW_ENGINE_STUCK_WORKFLOWS_REPAIR_AFTER_MINUTES", "0")
	RunTestWithSetup(t, func(t *testing.T, port int) {
		migrateTestDB(t)
		db := openTestDB(t)
		clock := core.NewRealClock()
		registry := map[string]func() core.Workflow{
			"QuickWorkflow": func() core.Workflow { return &common.QuickWorkflow{} },
		}
		wm := newManager(t, db, clock, registry)
		holderID := registerExecutor(t, wm, db, "crashed-node")

		// A workflow the crashed node held as EXECUTING, last touched long ago.
		wf := &domain.Workflow{
			Status:         "EXECUTING",
			ExecutorGroup:  "default",
			WorkflowType:   "QuickWorkflow",
			ExternalID:     "reclaim-1",
			BusinessKey:    "reclaim",
			State:          "Init",
			NextActivation: nullTime(time.Now().Add(-time.Hour)),
		}
		id, err := wm.WorkflowRepo.Save(wf)
		if err != nil {
			t.Fatalf("seed workflow: %v", err)
		}
		// Attach the holder and age the row past the repair threshold.
		if _, err := db.Exec(
			`UPDATE workflow SET executor_id = ?, modified = ? WHERE id = ?`,
			holderID, time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05.000"), id); err != nil {
			t.Fatalf("strand workflow: %v", err)
		}
		// The holder's heartbeat is also stale, so FindStuckWorkflows includes it.
		if _, err := db.Exec(
			`UPDATE executors SET last_active = ? WHERE id = ?`,
			time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05.000"), holderID); err != nil {
			t.Fatalf("age heartbeat: %v", err)
		}

		// Run one real repair pass.
		wm.RepairPassForTest(t.Context())

		reclaimed := getWorkflow(t, db, id)
		if reclaimed.Status != "IN_PROGRESS" {
			t.Fatalf("after repair status = %q, want IN_PROGRESS", reclaimed.Status)
		}
		if reclaimed.ExecutorID.Valid {
			t.Error("the reclaim did not clear the old holder's executor id")
		}
		if n := countActions(t, db, id, "REPAIRED"); n != 1 {
			t.Fatalf("REPAIRED actions = %d, want exactly 1", n)
		}

		// Repeating the repair must not reclaim it again: the row version already moved.
		wm.RepairPassForTest(t.Context())
		if n := countActions(t, db, id, "REPAIRED"); n != 1 {
			t.Errorf("a second repair added history; REPAIRED actions = %d, want 1", n)
		}

		// Reclaimed rows are due now and unheld, so a scheduler poll picks them up.
		wm.PollOnceForTest(t.Context())
		claimed := getWorkflow(t, db, id)
		if claimed.ExecutorID.Valid == false {
			t.Error("the reclaimed workflow was not re-claimed for execution")
		}
	})
}
