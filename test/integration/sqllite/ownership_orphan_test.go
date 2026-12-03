package sqllite

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/core"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
	"github.com/RealZimboGuy/gopherflow/test/integration/common"
)

// TestOrphanIsReleasedButLongTaskIsNot models the write-failure orphan the task
// describes: a row still carries this node's executor id while the node is not
// actually running it ("the row still says I hold it, but I do not").
//
// The orphan loop must:
//   - release such a row once it has been untouched past the age threshold, so it
//     re-enters the scheduler, and record one REPAIRED action;
//   - leave a genuinely long-running task alone, even though its row is just as
//     old, because the node tracks it in its in-flight set.
func TestOrphanIsReleasedButLongTaskIsNot(t *testing.T) {
	RunTestWithSetup(t, func(t *testing.T, port int) {
		migrateTestDB(t)
		db := openTestDB(t)
		clock := core.NewRealClock()
		registry := map[string]func() core.Workflow{
			"QuickWorkflow": func() core.Workflow { return &common.QuickWorkflow{} },
		}
		wm := newManager(t, db, clock, registry)
		nodeID := registerExecutor(t, wm, db, "orphan-node")

		insertHeld := func(externalID string) int64 {
			id, err := wm.WorkflowRepo.Save(&domain.Workflow{
				Status:         "EXECUTING",
				ExecutorGroup:  "default",
				WorkflowType:   "QuickWorkflow",
				ExternalID:     externalID,
				BusinessKey:    "orphan",
				State:          "Init",
				NextActivation: nullTime(time.Now().Add(-time.Hour)),
			})
			if err != nil {
				t.Fatalf("seed %s: %v", externalID, err)
			}
			old := time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05.000")
			if _, err := db.Exec(
				`UPDATE workflow SET executor_id = ?, modified = ? WHERE id = ?`, nodeID, old, id); err != nil {
				t.Fatalf("hold %s: %v", externalID, err)
			}
			return id
		}

		orphanID := insertHeld("orphan-stranded")
		longTaskID := insertHeld("orphan-long-task")

		// The long task is genuinely running on this node: it is in the in-flight set.
		wm.HoldForTest(longTaskID)
		// The orphan is deliberately NOT held in flight: a failed write left the row
		// pointing at this node with nothing running.

		released := wm.ReleaseOrphansForTest(context.Background(), 5*time.Minute)
		if released != 1 {
			t.Fatalf("released %d workflows, want exactly 1 (the orphan)", released)
		}

		orphan := getWorkflow(t, db, orphanID)
		if orphan.ExecutorID.Valid {
			t.Error("the orphan still carries the node's executor id after release")
		}
		if orphan.Status != "IN_PROGRESS" {
			t.Errorf("orphan status = %q, want IN_PROGRESS so it re-enters scheduling", orphan.Status)
		}
		if n := countActions(t, db, orphanID, "REPAIRED"); n != 1 {
			t.Errorf("orphan REPAIRED actions = %d, want 1", n)
		}

		longTask := getWorkflow(t, db, longTaskID)
		if !longTask.ExecutorID.Valid || longTask.ExecutorID.String != strconv.FormatInt(nodeID, 10) {
			t.Error("the long task was released despite being in flight")
		}
		if longTask.Status != "EXECUTING" {
			t.Errorf("long task status = %q, want it left EXECUTING", longTask.Status)
		}
		if n := countActions(t, db, longTaskID, "REPAIRED"); n != 0 {
			t.Errorf("the long task accumulated %d REPAIRED actions, want 0", n)
		}

		// A second pass releases nothing new: the released row is no longer held by this
		// node, so the orphan release has no duplicate side effect.
		if again := wm.ReleaseOrphansForTest(context.Background(), 5*time.Minute); again != 0 {
			t.Errorf("a second orphan pass released %d more, want 0", again)
		}
		if n := countActions(t, db, orphanID, "REPAIRED"); n != 1 {
			t.Errorf("orphan REPAIRED actions after a second pass = %d, want 1", n)
		}
	})
}
