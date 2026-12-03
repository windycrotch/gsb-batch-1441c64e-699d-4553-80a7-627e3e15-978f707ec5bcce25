package engine

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/core"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
)

// repairFixture wires a repair pass over a repo the test can script.
type repairFixture struct {
	wm       *WorkflowManager
	stuck    []domain.Workflow
	repairOK map[int64]bool // id -> what RepairStuckWorkflow returns
	actions  []domain.WorkflowAction
}

func newRepairFixture() *repairFixture {
	f := &repairFixture{repairOK: map[int64]bool{}}
	repo := &MockWorkflowRepo{
		FindStuckWorkflowsFunc: func(string, string, int) (*[]domain.Workflow, error) {
			return &f.stuck, nil
		},
		RepairStuckWorkflowFunc: func(id int64, _ time.Time) bool { return f.repairOK[id] },
	}
	actionRepo := &MockWorkflowActionRepo{SaveFunc: func(a *domain.WorkflowAction) (int64, error) {
		f.actions = append(f.actions, *a)
		return 1, nil
	}}
	registry := map[string]func() core.Workflow{}
	f.wm = NewWorkflowManager(repo, actionRepo, nil, nil, nil, &registry, nil)
	f.wm.executorID = 3
	return f
}

// A successful reclaim writes exactly one REPAIRED history row and counts one repair.
func TestRepairStuckWorkflowsWritesHistoryOnlyForWonReclaims(t *testing.T) {
	f := newRepairFixture()
	f.stuck = []domain.Workflow{
		{ID: 1, Modified: time.Now(), ExecutorID: sql.NullString{String: "7", Valid: true}},
		{ID: 2, Modified: time.Now(), ExecutorID: sql.NullString{String: "8", Valid: true}},
	}
	f.repairOK[1] = true  // this node wins
	f.repairOK[2] = false // another node re-held or changed it first

	f.wm.repairStuckWorkflows(context.Background())

	var repaired int
	for _, a := range f.actions {
		if a.Type != "REPAIRED" {
			t.Errorf("unexpected action type %q", a.Type)
		}
		if a.WorkflowID != 1 {
			t.Errorf("history written for workflow %d, want only 1", a.WorkflowID)
		}
		repaired++
	}
	if repaired != 1 {
		t.Errorf("REPAIRED actions = %d, want exactly 1", repaired)
	}
	if got := f.wm.stats.Snapshot().Repairs; got != 1 {
		t.Errorf("repair counter = %d, want 1", got)
	}
}

// A pass that wins nothing writes no history and counts no repair, so a
// repeatedly-scanned stuck row cannot accumulate duplicate side effects.
func TestRepairStuckWorkflowsWritesNothingWhenEveryReclaimLoses(t *testing.T) {
	f := newRepairFixture()
	f.stuck = []domain.Workflow{{ID: 1, Modified: time.Now()}, {ID: 2, Modified: time.Now()}}
	// both reclaims lose (default false in the map)

	f.wm.repairStuckWorkflows(context.Background())

	if len(f.actions) != 0 {
		t.Errorf("lost reclaims wrote %d actions, want none", len(f.actions))
	}
	if got := f.wm.stats.Snapshot().Repairs; got != 0 {
		t.Errorf("repair counter = %d, want 0", got)
	}
}

// The REPAIRED row names the previous holder, so the audit trail shows whose
// claim was reclaimed.
func TestRepairStuckWorkflowsRecordsThePreviousExecutor(t *testing.T) {
	f := newRepairFixture()
	f.stuck = []domain.Workflow{{ID: 1, Modified: time.Now(), ExecutorID: sql.NullString{String: "42", Valid: true}}}
	f.repairOK[1] = true

	f.wm.repairStuckWorkflows(context.Background())

	if len(f.actions) != 1 {
		t.Fatalf("actions = %d, want 1", len(f.actions))
	}
	if f.actions[0].ExecutorID != f.wm.executorID {
		t.Errorf("action executor = %d, want the repairing node %d", f.actions[0].ExecutorID, f.wm.executorID)
	}
	if !strings.Contains(f.actions[0].Text, "42") {
		t.Errorf("action text %q does not name the previous executor 42", f.actions[0].Text)
	}
}
