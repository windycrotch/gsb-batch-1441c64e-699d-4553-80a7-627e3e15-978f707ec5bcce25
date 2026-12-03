package sqllite

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/RealZimboGuy/gopherflow/internal/controllers"
	"github.com/RealZimboGuy/gopherflow/internal/engine"
	"github.com/RealZimboGuy/gopherflow/internal/repository"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/core"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/domain"
	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/models"
	"github.com/RealZimboGuy/gopherflow/test/integration/common"
)

// stuckHeldWorkflow strands id under holderID with an old modified and a stale
// heartbeat, the state FindStuckWorkflows selects.
func stuckHeldWorkflow(t *testing.T, db *sql.DB, id, holderID int64) {
	t.Helper()
	old := time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05.000")
	if _, err := db.Exec(`UPDATE workflow SET executor_id = ?, modified = ? WHERE id = ?`, holderID, old, id); err != nil {
		t.Fatalf("strand: %v", err)
	}
	if _, err := db.Exec(`UPDATE executors SET last_active = ? WHERE id = ?`, old, holderID); err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}
}

// newHeldWorkflow inserts an EXECUTING workflow held by the node's executor.
func newHeldWorkflow(t *testing.T, wm *engine.WorkflowManager, externalID string) (id, holderID int64) {
	t.Helper()
	holderID = wm.ExecutorID()
	id, err := wm.WorkflowRepo.Save(&domain.Workflow{
		Status:         "EXECUTING",
		ExecutorGroup:  "default",
		WorkflowType:   "QuickWorkflow",
		ExternalID:     externalID,
		BusinessKey:    "race",
		State:          "Init",
		NextActivation: nullTime(time.Now().Add(-time.Hour)),
	})
	if err != nil {
		t.Fatalf("seed workflow: %v", err)
	}
	return id, holderID
}

// TestRepairWinsAgainstAManualChangeOnAHeldRow: when a repair reclaim and a
// manual state change race a row a dead node still holds, the repair is the only
// writer that can win (the manual change is refused while the row is SCHEDULED or
// EXECUTING). History must then say REPAIRED and no executor may hold the row.
func TestRepairWinsAgainstAManualChangeOnAHeldRow(t *testing.T) {
	t.Setenv("GFLOW_ENGINE_STUCK_WORKFLOWS_REPAIR_AFTER_MINUTES", "0")
	RunTestWithSetup(t, func(t *testing.T, port int) {
		migrateTestDB(t)
		db := openTestDB(t)
		clock := core.NewRealClock()
		registry := map[string]func() core.Workflow{
			"QuickWorkflow": func() core.Workflow { return &common.QuickWorkflow{} },
		}
		wm := newManager(t, db, clock, registry)
		holderID := registerExecutor(t, wm, db, "stuck-node")
		id, _ := newHeldWorkflow(t, wm, "race-repair-wins")
		stuckHeldWorkflow(t, db, id, holderID)

		// The real HTTP controller, served over httptest so no second App is needed.
		ctrl := controllers.NewWorkflowsController(
			repository.NewWorkflowRepository(db, clock),
			repository.NewWorkflowActionRepository(db, clock),
			wm,
			repository.NewUserRepository(db, clock),
		)
		mux := http.NewServeMux()
		ctrl.Routes(mux)
		server := httptest.NewServer(mux)
		defer server.Close()

		// First, while still held: the manual change is refused with 409 and writes nothing.
		if code := postStateChangeURL(t, server.URL, id, "Review"); code != http.StatusConflict {
			t.Fatalf("manual change on a held row = %d, want 409", code)
		}

		// The repair then wins the row.
		wm.RepairPassForTest(t.Context())

		if n := countActions(t, db, id, "REPAIRED"); n != 1 {
			t.Fatalf("REPAIRED actions = %d, want 1", n)
		}
		after := getWorkflow(t, db, id)
		if after.ExecutorID.Valid {
			t.Error("history says REPAIRED but an executor still holds the row")
		}
		if after.Status != "IN_PROGRESS" {
			t.Errorf("status = %q, want IN_PROGRESS after reclaim", after.Status)
		}

		// A second repair is a guarded no-op: no extra REPAIRED row.
		wm.RepairPassForTest(t.Context())
		if n := countActions(t, db, id, "REPAIRED"); n != 1 {
			t.Errorf("repeat repair added history; REPAIRED actions = %d, want 1", n)
		}
	})
}

// TestManualChangeWinsAgainstARepairOnAnUnheldRow: once a person's modified-guarded
// lock moves the row to LOCK, a repair that read the old version matches nothing,
// so the manual change survives with its operator action and no REPAIRED history.
func TestManualChangeWinsAgainstARepairOnAnUnheldRow(t *testing.T) {
	t.Setenv("GFLOW_ENGINE_STUCK_WORKFLOWS_REPAIR_AFTER_MINUTES", "0")
	RunTestWithSetup(t, func(t *testing.T, port int) {
		migrateTestDB(t)
		db := openTestDB(t)
		clock := core.NewRealClock()
		registry := map[string]func() core.Workflow{
			"QuickWorkflow": func() core.Workflow { return &common.QuickWorkflow{} },
		}
		wm := newManager(t, db, clock, registry)
		registerExecutor(t, wm, db, "repair-node")

		// An unheld, at-rest workflow a person is allowed to change.
		id, err := wm.WorkflowRepo.Save(&domain.Workflow{
			Status:         "IN_PROGRESS",
			ExecutorGroup:  "default",
			WorkflowType:   "QuickWorkflow",
			ExternalID:     "race-manual-wins",
			BusinessKey:    "race",
			State:          "Init",
			NextActivation: nullTime(time.Now().Add(time.Hour)),
		})
		if err != nil {
			t.Fatalf("seed workflow: %v", err)
		}

		ctrl := controllers.NewWorkflowsController(
			repository.NewWorkflowRepository(db, clock),
			repository.NewWorkflowActionRepository(db, clock),
			wm,
			repository.NewUserRepository(db, clock),
		)
		mux := http.NewServeMux()
		ctrl.Routes(mux)
		server := httptest.NewServer(mux)
		defer server.Close()

		if code := postStateChangeURL(t, server.URL, id, "Review"); code != http.StatusOK {
			t.Fatalf("manual change on an unheld row = %d, want 200", code)
		}

		// A repair pass over a row that is now LOCK must not touch it.
		wm.RepairPassForTest(t.Context())

		after := getWorkflow(t, db, id)
		if after.State != "Review" {
			t.Errorf("state = %q, want Review (the manual change was overwritten)", after.State)
		}
		if n := countActions(t, db, id, "REPAIRED"); n != 0 {
			t.Errorf("a repair touched a manually locked row; REPAIRED actions = %d, want 0", n)
		}
		if n := countOperatorActions(t, db, id); n != 1 {
			t.Errorf("operator LOG actions = %d, want 1", n)
		}
	})
}

// testAPIKeyLocal is the seeded admin API key the migration creates.
const testAPIKeyLocal = "b5f0e8c4-daa6-465c-bded-50ca22b798b2"

// countOperatorActions counts LOG actions a manual change writes.
func countOperatorActions(t *testing.T, db *sql.DB, workflowID int64) int {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM workflow_actions WHERE workflow_id = ? AND type = 'LOG'`,
		workflowID).Scan(&n); err != nil {
		t.Fatalf("count operator actions: %v", err)
	}
	return n
}

// postStateChangeURL drives the real /state endpoint on a test server and
// returns its HTTP status.
func postStateChangeURL(t *testing.T, baseURL string, id int64, state string) int {
	t.Helper()
	body, _ := json.Marshal(models.UpdateWorkflowStateRequest{State: state})
	req, err := http.NewRequest(http.MethodPost,
		fmt.Sprintf("%s/api/workflows/%d/state", baseURL, id), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", testAPIKeyLocal)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("post state change: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}
