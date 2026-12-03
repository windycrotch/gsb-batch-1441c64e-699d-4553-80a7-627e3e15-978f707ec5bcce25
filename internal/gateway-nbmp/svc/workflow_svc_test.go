/*
Copyright 2022-2025 The nagare media authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package svc

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
)

// assertTaskSet fails the test if the stored Tasks for workflowID do not exactly match wantTaskIDs.
func assertTaskSet(t *testing.T, s *workflowService, workflowID string, wantTaskIDs ...string) {
	t.Helper()
	got := taskNames(t, s, workflowID)
	want := append([]string(nil), wantTaskIDs...)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("task set mismatch: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("task set mismatch: got %v, want %v", got, want)
		}
	}
}

// getWorkflow reads the current Workflow object.
func getWorkflow(t *testing.T, s *workflowService, workflowID string) *enginev1.Workflow {
	t.Helper()
	w := &enginev1.Workflow{}
	if err := s.k8s.Get(context.Background(), s.objectKey(workflowID), w); err != nil {
		t.Fatalf("get workflow %q: %v", workflowID, err)
	}
	return w
}

// getTask reads the current Task object.
func getTask(t *testing.T, s *workflowService, taskName string) *enginev1.Task {
	t.Helper()
	tk := &enginev1.Task{}
	if err := s.k8s.Get(context.Background(),
		client.ObjectKey{Namespace: testNamespace, Name: taskName}, tk); err != nil {
		t.Fatalf("get task %q: %v", taskName, err)
	}
	return tk
}

func workflowExists(t *testing.T, s *workflowService, workflowID string) bool {
	t.Helper()
	w := &enginev1.Workflow{}
	err := s.k8s.Get(context.Background(), s.objectKey(workflowID), w)
	if err == nil {
		return true
	}
	if apierrors.IsNotFound(err) {
		return false
	}
	t.Fatalf("unexpected error checking workflow existence: %v", err)
	return false
}

// TestCreateWorkflow verifies the happy path of creating a Workflow together with its Tasks and that every object
// carries the common labels and the owner relationship.
func TestCreateWorkflow(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	wf := buildWDD("wf-create", "create", "t1", "t2")
	if err := s.Create(ctx, wf); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// the Workflow exists in the configured namespace
	w := getWorkflow(t, s, "wf-create")
	if w.Namespace != testNamespace {
		t.Fatalf("workflow namespace = %q, want %q", w.Namespace, testNamespace)
	}
	if w.Labels[enginev1.WorkflowNamespaceLabel] != testNamespace ||
		w.Labels[enginev1.WorkflowNameLabel] != "wf-create" {
		t.Fatalf("workflow labels wrong: %v", w.Labels)
	}

	assertTaskSet(t, s, "wf-create", "t1", "t2")

	// every Task carries the common labels, lives in the namespace and references the Workflow as controller owner
	for _, name := range []string{"t1", "t2"} {
		tk := getTask(t, s, name)
		if tk.Namespace != testNamespace {
			t.Fatalf("task %q namespace = %q, want %q", name, tk.Namespace, testNamespace)
		}
		if tk.Labels[enginev1.WorkflowNamespaceLabel] != testNamespace {
			t.Fatalf("task %q missing workflow namespace label: %v", name, tk.Labels)
		}
		if tk.Labels[enginev1.WorkflowNameLabel] != "wf-create" {
			t.Fatalf("task %q missing workflow name label: %v", name, tk.Labels)
		}
		if len(tk.OwnerReferences) != 1 {
			t.Fatalf("task %q owner references = %v, want 1", name, tk.OwnerReferences)
		}
		ref := tk.OwnerReferences[0]
		if ref.Name != "wf-create" || ref.UID != w.UID || ref.Controller == nil || !*ref.Controller {
			t.Fatalf("task %q owner reference wrong: %+v", name, ref)
		}
		if tk.Spec.WorkflowRef.Name != "wf-create" {
			t.Fatalf("task %q workflowRef = %q, want wf-create", name, tk.Spec.WorkflowRef.Name)
		}
	}
}

// TestCreateRollsBackOnTaskFailure verifies that a failure while creating one of the Tasks removes the Workflow and
// any already created Tasks so no partial Workflow remains.
func TestCreateRollsBackOnTaskFailure(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	// fail the creation of the second task; the first ("t1") has already been written
	fc.failOnce(namedTask("t2"), newServerError())

	wf := buildWDD("wf-create-fail", "create-fail", "t1", "t2")
	err := s.Create(ctx, wf)
	if err == nil {
		t.Fatal("Create should fail when a Task write fails")
	}

	if workflowExists(t, s, "wf-create-fail") {
		t.Fatal("workflow should have been rolled back")
	}
	assertTaskSet(t, s, "wf-create-fail")

	// a retry with the same description now succeeds because nothing was left behind
	fc.setFailureRule(nil)
	if err := s.Create(ctx, buildWDD("wf-create-fail", "create-fail", "t1", "t2")); err != nil {
		t.Fatalf("retry Create failed: %v", err)
	}
	assertTaskSet(t, s, "wf-create-fail", "t1", "t2")
}

// TestUpdateAddUpdateDeleteTasks covers the normal update path: adding, modifying and removing Tasks in one request.
func TestUpdateAddUpdateDeleteTasks(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	// initial description: t1, t2
	if err := s.Create(ctx, buildWDD("wf-update", "update", "t1", "t2")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t1Before := getTask(t, s, "t1")
	rvT1Before := t1Before.ResourceVersion

	// new description: t1 (modified via a changed function instance configuration), t3 (added); t2 removed
	wfNew := buildWDD("wf-update", "update-new", "t1", "t3")
	if err := s.Update(ctx, wfNew); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	assertTaskSet(t, s, "wf-update", "t1", "t3")

	// t2 must be gone
	t2 := &enginev1.Task{}
	err := s.k8s.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "t2"}, t2)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected t2 to be deleted, got err=%v task=%+v", err, t2)
	}

	// t1 was overwritten: resource version changed and labels still match the Workflow
	t1After := getTask(t, s, "t1")
	if t1After.ResourceVersion == rvT1Before {
		t.Fatal("t1 should have been updated (resource version changed)")
	}
	if t1After.Labels[enginev1.WorkflowNameLabel] != "wf-update" {
		t.Fatalf("t1 labels wrong after update: %v", t1After.Labels)
	}

	// t3 was created with correct labels and owner
	t3 := getTask(t, s, "t3")
	if t3.Labels[enginev1.WorkflowNamespaceLabel] != testNamespace ||
		t3.Labels[enginev1.WorkflowNameLabel] != "wf-update" {
		t.Fatalf("t3 labels wrong: %v", t3.Labels)
	}
	if len(t3.OwnerReferences) != 1 || t3.OwnerReferences[0].Name != "wf-update" {
		t.Fatalf("t3 owner reference wrong: %+v", t3.OwnerReferences)
	}

	// the Workflow reflects the new description
	w := getWorkflow(t, s, "wf-update")
	if w.Spec.HumanReadable == nil || w.Spec.HumanReadable.Name == nil ||
		*w.Spec.HumanReadable.Name != "update-new" {
		t.Fatalf("workflow description not updated: %+v", w.Spec)
	}
}

// TestUpdateRollsBackAndRetrySucceeds injects a failure in the middle of an update and asserts that the cluster returns
// to the pre-update state and that a subsequent retry with the same description succeeds.
func TestUpdateRollsBackAndRetrySucceeds(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	if err := s.Create(ctx, buildWDD("wf-rollback", "rb", "t1", "t2")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	wBefore := getWorkflow(t, s, "wf-rollback")
	t1Before := getTask(t, s, "t1")

	// new description deletes t2, keeps t1, adds t3. Fail the creation of t3: at that point the Workflow was already
	// updated and t2 may already have been deleted. Rollback must restore the old state.
	fc.failOnce(namedTask("t3"), newServerError())
	wfNew := buildWDD("wf-rollback", "rb-new", "t1", "t3")
	err := s.Update(ctx, wfNew)
	if err == nil {
		t.Fatal("Update should fail when a Task write fails")
	}

	// the Workflow is back to the old description
	wAfter := getWorkflow(t, s, "wf-rollback")
	if wAfter.UID != wBefore.UID {
		t.Fatalf("workflow identity changed during rollback: UID before=%q after=%q", wBefore.UID, wAfter.UID)
	}
	if wAfter.Spec.HumanReadable == nil || *wAfter.Spec.HumanReadable.Name != "rb" {
		t.Fatalf("workflow not rolled back to old description: %+v", wAfter.Spec)
	}

	// the old Task set is restored, no Task from the failed new description remains
	assertTaskSet(t, s, "wf-rollback", "t1", "t2")
	t1Restored := getTask(t, s, "t1")
	if t1Restored.Labels[enginev1.WorkflowNameLabel] != "wf-rollback" {
		t.Fatalf("restored t1 labels wrong: %v", t1Restored.Labels)
	}
	// restored t1 carries the same spec content as before the failed update
	if t1Restored.Spec.WorkflowRef.Name != t1Before.Spec.WorkflowRef.Name {
		t.Fatal("restored t1 spec differs from original")
	}
	// the restored Task keeps its owner relationship to the Workflow
	if len(t1Restored.OwnerReferences) != 1 ||
		t1Restored.OwnerReferences[0].Name != "wf-rollback" ||
		t1Restored.OwnerReferences[0].UID != wAfter.UID {
		t.Fatalf("restored t1 owner reference wrong: %+v", t1Restored.OwnerReferences)
	}
	// t2 was deleted by the failed update and had to be recreated by rollback. The fake client does not generate UIDs
	// (a real API server does), so assert on identity, labels and the owner relationship instead.
	t2Restored := getTask(t, s, "t2")
	if t2Restored.Namespace != testNamespace {
		t.Fatalf("recreated t2 namespace = %q, want %q", t2Restored.Namespace, testNamespace)
	}
	if t2Restored.Labels[enginev1.WorkflowNameLabel] != "wf-rollback" {
		t.Fatalf("recreated t2 labels wrong: %v", t2Restored.Labels)
	}
	if len(t2Restored.OwnerReferences) != 1 || t2Restored.OwnerReferences[0].Name != "wf-rollback" {
		t.Fatalf("recreated t2 owner reference wrong: %+v", t2Restored.OwnerReferences)
	}

	// retry the same description without any injected failure: it must now succeed
	fc.setFailureRule(nil)
	if err := s.Update(ctx, buildWDD("wf-rollback", "rb-new", "t1", "t3")); err != nil {
		t.Fatalf("retry Update failed: %v", err)
	}
	assertTaskSet(t, s, "wf-rollback", "t1", "t3")
}

// TestUpdateRollbackRemovesAlreadyCreatedTask verifies the rollback branch where a new Task was already created before
// a later Task write fails: the created Task must be removed and the previous set restored.
func TestUpdateRollbackRemovesAlreadyCreatedTask(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	// initial set t1, t2; the new description t1, t3, t4 creates t3 and t4 in sorted order. Let t3 succeed and fail on
	// t4, so rollback must delete the already-created t3 in addition to restoring t2.
	if err := s.Create(ctx, buildWDD("wf-rb2", "rb2", "t1", "t2")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	fc.failOnce(namedTask("t4"), newServerError())

	err := s.Update(ctx, buildWDD("wf-rb2", "rb2-new", "t1", "t3", "t4"))
	if err == nil {
		t.Fatal("Update should fail")
	}

	assertTaskSet(t, s, "wf-rb2", "t1", "t2")
	w := getWorkflow(t, s, "wf-rb2")
	if w.Spec.HumanReadable == nil || *w.Spec.HumanReadable.Name != "rb2" {
		t.Fatalf("workflow not restored: %+v", w.Spec)
	}

	// retry converges to the new description
	fc.setFailureRule(nil)
	if err := s.Update(ctx, buildWDD("wf-rb2", "rb2-new", "t1", "t3", "t4")); err != nil {
		t.Fatalf("retry Update failed: %v", err)
	}
	assertTaskSet(t, s, "wf-rb2", "t1", "t3", "t4")
}

// TestUpdateFailureOnFirstTask still converges when the very first Task write fails and nothing Task-related changed.
func TestUpdateFailureOnFirstTask(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	if err := s.Create(ctx, buildWDD("wf-firstfail", "ff", "t1", "t2")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// fail the first Task operation encountered (sorted plan order starts with t1)
	fc.failOnce(anyTask(), newServerError())
	err := s.Update(ctx, buildWDD("wf-firstfail", "ff-new", "t1", "t2", "t3"))
	if err == nil {
		t.Fatal("Update should fail")
	}

	// rollback restores the readable old state and a retry succeeds
	assertTaskSet(t, s, "wf-firstfail", "t1", "t2")
	w := getWorkflow(t, s, "wf-firstfail")
	if w.Spec.HumanReadable == nil || *w.Spec.HumanReadable.Name != "ff" {
		t.Fatalf("workflow not restored: %+v", w.Spec)
	}

	fc.setFailureRule(nil)
	if err := s.Update(ctx, buildWDD("wf-firstfail", "ff-new", "t1", "t2", "t3")); err != nil {
		t.Fatalf("retry Update failed: %v", err)
	}
	assertTaskSet(t, s, "wf-firstfail", "t1", "t2", "t3")
}

// TestConcurrentUpdatesNoInterleaving runs many concurrent updates with different Task sets and verifies that the
// final state is exactly one of the submitted descriptions, never an interleaved or orphaned Task set.
func TestConcurrentUpdatesNoInterleaving(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	if err := s.Create(ctx, buildWDD("wf-concurrent", "cc", "base")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// each description uses a disjoint set of Task IDs so an interleaving would leave Tasks from multiple descriptions
	const iterations = 20
	var wg sync.WaitGroup
	errs := make(chan error, iterations)
	for i := 0; i < iterations; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			taskA := fmt.Sprintf("a-%d", i)
			taskB := fmt.Sprintf("b-%d", i)
			wf := buildWDD("wf-concurrent", fmt.Sprintf("cc-%d", i), taskA, taskB)
			// optimistic concurrency conflicts are a valid outcome of contention; the caller retries the same description
			if err := s.Update(ctx, wf); err != nil {
				if apierrors.IsConflict(err) {
					return
				}
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent update returned unexpected error: %v", err)
	}

	// the final Task set must be exactly one of the submitted descriptions
	got := taskNames(t, s, "wf-concurrent")
	if len(got) != 2 {
		t.Fatalf("expected exactly the 2 Tasks of one description, got %d: %v", len(got), got)
	}
	idx := -1
	for i := 0; i < iterations; i++ {
		if got[0] == fmt.Sprintf("a-%d", i) && got[1] == fmt.Sprintf("b-%d", i) {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("final task set %v does not match any submitted description", got)
	}

	// no orphaned Tasks: every stored Task belongs to the Workflow via labels and owner reference
	tsks, err := s.listTasks(ctx, "wf-concurrent")
	if err != nil {
		t.Fatalf("listTasks: %v", err)
	}
	for _, tk := range tsks {
		if tk.Labels[enginev1.WorkflowNameLabel] != "wf-concurrent" ||
			tk.Labels[enginev1.WorkflowNamespaceLabel] != testNamespace {
			t.Fatalf("task %q has inconsistent labels: %v", tk.Name, tk.Labels)
		}
		if len(tk.OwnerReferences) != 1 || tk.OwnerReferences[0].Name != "wf-concurrent" {
			t.Fatalf("task %q has wrong owner: %+v", tk.Name, tk.OwnerReferences)
		}
	}

	// the whole cluster contains no Task outside the current set
	all := &enginev1.TaskList{}
	if err := fc.List(ctx, all, client.InNamespace(testNamespace)); err != nil {
		t.Fatalf("list all tasks: %v", err)
	}
	if len(all.Items) != 2 {
		t.Fatalf("expected 2 tasks total in namespace, got %d", len(all.Items))
	}
}

// TestConcurrentUpdateAndDelete verifies that an update racing a delete never resurrects a deleted Workflow or leaves
// orphaned Tasks behind.
func TestConcurrentUpdateAndDelete(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	if err := s.Create(ctx, buildWDD("wf-race", "race", "t1", "t2")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	const iterations = 30
	var wg sync.WaitGroup
	var deleteErr, updateErr error
	var mu sync.Mutex

	for i := 0; i < iterations; i++ {
		// delete
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.Delete(ctx, nbmpWorkflowStub("wf-race"))
			mu.Lock()
			if err != nil && !apierrors.IsNotFound(err) {
				deleteErr = err
			}
			mu.Unlock()
		}()

		// update with a new description
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := s.Update(ctx, buildWDD("wf-race", fmt.Sprintf("race-%d", i), "t1", "t3"))
			mu.Lock()
			if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				updateErr = err
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	if deleteErr != nil {
		t.Fatalf("delete returned unexpected error: %v", deleteErr)
	}
	if updateErr != nil {
		t.Fatalf("update returned unexpected error: %v", updateErr)
	}

	// the lock serializes the two operations; the last writer determines the outcome, but both valid end states are
	// fully consistent (either deleted or exactly one coherent description).
	if workflowExists(t, s, "wf-race") {
		// survived because an update ran after the delete acquired/released the lock: it must be a coherent description
		assertTaskSet(t, s, "wf-race", "t1", "t3")
	} else {
		// deleted: no Task may remain in the namespace for this Workflow
		assertTaskSet(t, s, "wf-race")
		all := &enginev1.TaskList{}
		if err := fc.List(ctx, all, client.InNamespace(testNamespace)); err != nil {
			t.Fatalf("list all tasks: %v", err)
		}
		if len(all.Items) != 0 {
			t.Fatalf("expected no tasks after delete, got %d", len(all.Items))
		}
	}
}

// TestDeleteCleansUpTasksAndOwnerRefs verifies that deleting a Workflow removes its Tasks and the owner relationship.
func TestDeleteCleansUpTasksAndOwnerRefs(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	if err := s.Create(ctx, buildWDD("wf-delete", "del", "t1", "t2", "t3")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := s.Delete(ctx, nbmpWorkflowStub("wf-delete")); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	if workflowExists(t, s, "wf-delete") {
		t.Fatal("workflow should be deleted")
	}
	assertTaskSet(t, s, "wf-delete")

	all := &enginev1.TaskList{}
	if err := fc.List(ctx, all, client.InNamespace(testNamespace)); err != nil {
		t.Fatalf("list all tasks: %v", err)
	}
	if len(all.Items) != 0 {
		t.Fatalf("expected all tasks gone after workflow delete, got %d", len(all.Items))
	}
}

// TestDeleteIsIdempotent verifies that deleting a non-existing Workflow returns NotFound.
func TestDeleteIsIdempotent(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	err := s.Delete(ctx, nbmpWorkflowStub("wf-missing"))
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound, got %v", err)
	}
}

// TestUpdateAfterDeleteFails verifies that after a delete an update for the same ID fails explicitly instead of
// recreating partial resources.
func TestUpdateAfterDeleteFails(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	if err := s.Create(ctx, buildWDD("wf-gone", "gone", "t1")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := s.Delete(ctx, nbmpWorkflowStub("wf-gone")); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	// an update must fail with NotFound and must not create a Workflow or any Task
	err := s.Update(ctx, buildWDD("wf-gone", "gone-again", "t1", "t2"))
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound on update after delete, got %v", err)
	}
	if workflowExists(t, s, "wf-gone") {
		t.Fatal("update after delete must not recreate the workflow")
	}
	assertTaskSet(t, s, "wf-gone")
}

// TestLabelsAreConsistentAcrossBranches verifies the public Workflow labels on Tasks and the Workflow are identical in
// every branch, so label-based listing selects exactly the right Tasks.
func TestLabelsAreConsistentAcrossBranches(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	if err := s.Create(ctx, buildWDD("wf-labels", "lbl", "t1", "t2")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// update: create t3, update t1, delete t2
	if err := s.Update(ctx, buildWDD("wf-labels", "lbl2", "t1", "t3")); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	tsks, err := s.listTasks(ctx, "wf-labels")
	if err != nil {
		t.Fatalf("listTasks: %v", err)
	}
	if len(tsks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(tsks))
	}
	for _, tk := range tsks {
		if tk.Labels[enginev1.WorkflowNamespaceLabel] != testNamespace {
			t.Fatalf("task %q namespace label = %q", tk.Name, tk.Labels[enginev1.WorkflowNamespaceLabel])
		}
		if tk.Labels[enginev1.WorkflowNameLabel] != "wf-labels" {
			t.Fatalf("task %q name label = %q", tk.Name, tk.Labels[enginev1.WorkflowNameLabel])
		}
	}

	// listing with the labels returns exactly these tasks and a wrong label value returns none
	wrong := &enginev1.TaskList{}
	if err := fc.List(ctx, wrong,
		client.InNamespace(testNamespace),
		client.MatchingLabels(map[string]string{
			enginev1.WorkflowNamespaceLabel: testNamespace,
			enginev1.WorkflowNameLabel:      "does-not-exist",
		})); err != nil {
		t.Fatalf("list with wrong label: %v", err)
	}
	if len(wrong.Items) != 0 {
		t.Fatalf("expected no tasks for unknown workflow label, got %d", len(wrong.Items))
	}
}

// TestRetrieveReflectsClusterState verifies Retrieve returns the current Workflow and Task set.
func TestRetrieveReflectsClusterState(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)
	ctx := context.Background()

	if err := s.Create(ctx, buildWDD("wf-retrieve", "rtr", "t1", "t2")); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	wf := nbmpWorkflowStub("wf-retrieve")
	if err := s.Retrieve(ctx, wf); err != nil {
		t.Fatalf("Retrieve failed: %v", err)
	}
	if wf.General.ID != "wf-retrieve" || wf.General.Name != "rtr" {
		t.Fatalf("retrieve returned wrong general section: %+v", wf.General)
	}
}

// TestRetrieveMissingReturnsNotFound ensures retrieving an unknown Workflow surfaces NotFound.
func TestRetrieveMissingReturnsNotFound(t *testing.T) {
	scheme := testScheme(t)
	fc := newFakeClient(scheme)
	s := newTestService(fc)

	err := s.Retrieve(context.Background(), nbmpWorkflowStub("nope"))
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound, got %v", err)
	}
}

// TestKeyedMutex verifies the per-key locking primitive serializes same-key callers and allows different keys
// concurrently, and cleans up entries.
func TestKeyedMutex(t *testing.T) {
	m := newKeyedMutex()

	// same key is exclusive
	unlockA := m.lock("k")
	acquired := make(chan struct{})
	go func() {
		u := m.lock("k")
		close(acquired)
		u()
	}()
	select {
	case <-acquired:
		t.Fatal("second lock on same key should block while first is held")
	default:
	}
	unlockA()
	<-acquired

	// different keys do not block each other
	u1 := m.lock("a")
	u2 := m.lock("b")
	u1()
	u2()

	// entries are cleaned up after release
	if len(m.locks) != 0 {
		t.Fatalf("expected empty lock map, got %d entries", len(m.locks))
	}
}
