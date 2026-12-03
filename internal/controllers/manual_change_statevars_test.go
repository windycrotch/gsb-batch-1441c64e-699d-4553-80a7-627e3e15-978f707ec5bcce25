package controllers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/RealZimboGuy/gopherflow/pkg/gopherflow/models"
)

// A manual state-var change is refused while a worker holds the workflow, by the
// same rule as a manual state change: the worker would overwrite the variable.
func TestManualStateVarChangeIsRefusedWhileTheWorkflowRuns(t *testing.T) {
	rc := newRealController(t)
	id := rc.seedWorkflow(t, "ext-var-running")

	for _, status := range []string{"SCHEDULED", "EXECUTING"} {
		if err := rc.Workflow.UpdateWorkflowStatus(id, status); err != nil {
			t.Fatalf("UpdateWorkflowStatus: %v", err)
		}
		before, err := rc.Workflow.FindByID(id)
		if err != nil {
			t.Fatalf("FindByID: %v", err)
		}

		r := postJSON(t, "/api/workflows/1/statevars", models.UpdateStateVarRequest{Key: "colour", Value: "red"})
		r.SetPathValue("id", itoa(id))
		w := httptest.NewRecorder()
		rc.Ctrl.handleUpdateStateVar(w, r)

		if w.Code != http.StatusConflict {
			t.Errorf("statevars while %s: status = %d, want 409; body %s", status, w.Code, w.Body.String())
		}
		after, err := rc.Workflow.FindByID(id)
		if err != nil {
			t.Fatalf("FindByID: %v", err)
		}
		if after.Modified != before.Modified {
			t.Errorf("a refused state-var change touched modified; want the row untouched")
		}
		if after.StateVars.String != before.StateVars.String {
			t.Errorf("a refused state-var change changed state vars")
		}
	}
}

// On a workflow nobody holds, the state-var change succeeds and records the operator.
func TestManualStateVarChangeSucceedsWhenNotHeld(t *testing.T) {
	rc := newRealController(t)
	id := rc.seedWorkflow(t, "ext-var-ok")

	r := postJSON(t, "/api/workflows/1/statevars", models.UpdateStateVarRequest{Key: "colour", Value: "green"})
	r.SetPathValue("id", itoa(id))
	w := httptest.NewRecorder()
	rc.Ctrl.handleUpdateStateVar(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", w.Code, w.Body.String())
	}
	after, err := rc.Workflow.FindByID(id)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if after.StateVars.String != `{"colour":"green"}` {
		t.Errorf("state vars = %q, want the new key", after.StateVars.String)
	}
	actions, err := rc.Actions.FindAllByWorkflowID(id)
	if err != nil {
		t.Fatalf("FindAllByWorkflowID: %v", err)
	}
	found := false
	for _, a := range *actions {
		if a.Type == "LOG" && a.Text == "User unknown updated state var: colour" {
			found = true
		}
	}
	if !found {
		t.Error("the state-var change did not record an action naming the operator")
	}
}
