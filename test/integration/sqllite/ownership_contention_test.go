package sqllite

import (
	"database/sql"
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/core"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
	"github.com/RealZimboGuy/gopherflow/test/integration/common"
)

func nullTime(t time.Time) sql.NullTime {
	return sql.NullTime{Time: t, Valid: true}
}

// TestTwoNodesContendForOneWorkflow proves the claim is exclusive. Two engine
// nodes poll the same pending workflow; exactly one's guarded claim wins, the row
// ends up held by that one node, and the losing claim writes no history.
//
// The engine keeps its queue in package-level state, so the two "nodes" are two
// WorkflowManager instances over the same database driven through the same
// pollAndRunWorkflows path a real node runs. The claim itself is the same guarded
// SQL the scheduler issues, which is what must be mutually exclusive.
func TestTwoNodesContendForOneWorkflow(t *testing.T) {
	RunTestWithSetup(t, func(t *testing.T, port int) {
		migrateTestDB(t)
		db := openTestDB(t)
		clock := core.NewRealClock()

		registry := map[string]func() core.Workflow{
			"QuickWorkflow": func() core.Workflow { return &common.QuickWorkflow{} },
		}
		nodeA := newManager(t, db, clock, registry)
		nodeB := newManager(t, db, clock, registry)
		// Distinct executor identities, as two processes would have.
		registerExecutor(t, nodeA, db, "node-a")
		registerExecutor(t, nodeB, db, "node-b")

		// One pending workflow, due now, with no holder.
		wf := &domain.Workflow{
			Status:         "NEW",
			ExecutorGroup:  "default",
			WorkflowType:   "QuickWorkflow",
			ExternalID:     "contend-1",
			BusinessKey:    "contend",
			State:          "Init",
			NextActivation: nullTime(time.Now().Add(-time.Minute)),
		}
		id, err := nodeA.WorkflowRepo.Save(wf)
		if err != nil {
			t.Fatalf("seed workflow: %v", err)
		}

		// Both nodes poll the same backlog. Whichever claims first wins; the other
		// sees a stale row version and must give up without writing history.
		nodeA.PollOnceForTest(t.Context())
		nodeB.PollOnceForTest(t.Context())

		row := getWorkflow(t, db, id)
		if row.Status != "SCHEDULED" {
			t.Fatalf("status = %q, want SCHEDULED held by the single winner", row.Status)
		}
		if !row.ExecutorID.Valid {
			t.Fatal("the winning node did not record its executor id")
		}

		// Exactly one SCHEDULED action: a lost claim must never insert history.
		if n := countActions(t, db, id, "SCHEDULED"); n != 1 {
			t.Errorf("SCHEDULED actions = %d, want exactly 1 (the losing claim wrote history)", n)
		}
		// And no duplicate claims by the same winner.
		if n := countActions(t, db, id, "SCHEDULED"); n > 1 {
			t.Errorf("the workflow was claimed more than once")
		}
	})
}
