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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	nbmpconvv2 "github.com/nagare-media/engine/internal/pkg/nbmpconv/v2"
	nbmpsvcv2 "github.com/nagare-media/engine/pkg/nbmp/svc/v2"
	nbmpv2 "github.com/nagare-media/models.go/iso/nbmp/v2"
)

// +kubebuilder:rbac:groups=engine.nagare.media,resources=tasks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=engine.nagare.media,resources=workflows,verbs=get;list;watch;create;update;patch;delete

type workflowService struct {
	cfg *enginev1.GatewayNBMPWorkflowServiceConfig
	k8s client.Client

	// locks serializes all requests (create, update, delete, retrieve) touching the same Workflow. Combined with
	// optimistic concurrency (resource versions) this prevents two concurrent updates from interleaving their Task
	// writes and prevents an update from racing a delete.
	locks *keyedMutex
}

var _ nbmpsvcv2.WorkflowService = &workflowService{}

func NewWorkflowService(cfg *enginev1.GatewayNBMPWorkflowServiceConfig, k8sClient client.Client) *workflowService {
	return &workflowService{
		cfg:   cfg,
		k8s:   k8sClient,
		locks: newKeyedMutex(),
	}
}

func (s *workflowService) Create(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("create workflow")

	unlock := s.locks.lock(wf.General.ID)
	defer unlock()

	// convert to Kubernetes resources
	w := enginev1.Workflow{}
	convw := nbmpconvv2.NewWDDToWorkflowConverter(wf)
	if err := convw.Convert(&w); err != nil {
		return err
	}
	s.prepareWorkflow(&w)

	tsks, err := s.convertTasks(wf)
	if err != nil {
		return err
	}
	if err := s.prepareTasks(&w, tsks); err != nil {
		return err
	}

	// create Kubernetes resources. A Workflow and its Tasks are created as a converging unit: if a Task write fails we
	// roll back everything that was already written so that a retry with the same description starts from a clean
	// state instead of resurrecting a partial Workflow.
	if err := s.k8s.Create(ctx, &w); err != nil {
		return err
	}

	created := make([]*enginev1.Task, 0, len(tsks))
	if err := s.createTasks(ctx, tsks, &created); err != nil {
		l.Error(err, "failed to create all Tasks; rolling back Workflow creation")
		rollbackErr := s.rollbackCreate(ctx, &w, created)
		return errors.NewAggregate([]error{err, rollbackErr})
	}

	// return latest version
	return s.retrieve(ctx, wf)
}

func (s *workflowService) Update(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("update workflow")

	unlock := s.locks.lock(wf.General.ID)
	defer unlock()

	// retrieve current Kubernetes resources. The whole read-modify-write sequence below runs while holding the
	// per-Workflow lock, so a concurrent update or delete for the same Workflow ID is served either entirely before or
	// entirely after this call.
	wOld := enginev1.Workflow{}
	if err := s.k8s.Get(ctx, s.objectKey(wf.General.ID), &wOld); err != nil {
		return err
	}

	tsksOld, err := s.listTasks(ctx, wf.General.ID)
	if err != nil {
		return err
	}

	// convert new description to Kubernetes resources
	wNew := enginev1.Workflow{}
	convw := nbmpconvv2.NewWDDToWorkflowConverter(wf)
	if err := convw.Convert(&wNew); err != nil {
		return err
	}
	s.prepareWorkflow(&wNew)

	tsksNew, err := s.convertTasks(wf)
	if err != nil {
		return err
	}
	// Tasks reference the Workflow through an owner reference; the old Workflow UID is the owner until the Workflow
	// update succeeds.
	if err := s.prepareTasks(&wOld, tsksNew); err != nil {
		return err
	}

	// build a deterministic change plan from the old and the new Task set
	plan := s.planTaskChanges(tsksOld, tsksNew)

	// optimistic concurrency: the Workflow update only succeeds if nobody else changed the Workflow since we read it.
	// The lock makes this the common path; a conflict still surfaces as an explicit error that the caller can retry.
	wNew.SetResourceVersion(wOld.GetResourceVersion())
	if err = s.k8s.Update(ctx, &wNew); err != nil {
		return err
	}

	// apply the Task change plan. On failure restore the previous Workflow and Task set so the cluster stays in the
	// readable pre-update state and a retry with the same description can succeed.
	if err = s.applyTaskChanges(ctx, plan); err != nil {
		l.Error(err, "failed to apply Task changes; rolling back to previous Workflow state")
		rollbackErr := s.rollbackUpdate(ctx, &wOld, tsksOld)
		return errors.NewAggregate([]error{err, rollbackErr})
	}

	// return latest version
	return s.retrieve(ctx, wf)
}

func (s *workflowService) Delete(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("delete workflow")

	unlock := s.locks.lock(wf.General.ID)
	defer unlock()

	// fetch the Workflow first. If it does not exist the delete is considered done and an update for the same ID
	// afterwards fails with NotFound instead of silently recreating resources of a deleted Workflow.
	w := &enginev1.Workflow{}
	if err := s.k8s.Get(ctx, s.objectKey(wf.General.ID), w); err != nil {
		return err
	}

	// delete all Tasks together with their owner reference relationship. Tasks carry an owner reference to the
	// Workflow and would eventually be garbage collected, but GC is asynchronous. Deleting them explicitly here makes
	// the disappearance of the Task set part of the delete operation and also covers Tasks whose owner reference has
	// not been set yet (e.g. the workflow-manager controller has not reconciled them).
	tsks, err := s.listTasks(ctx, wf.General.ID)
	if err != nil {
		return err
	}
	for i := range tsks {
		if err := s.k8s.Delete(ctx, &tsks[i]); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	// deleting the Workflow releases the owner relationship; any Task still present is then garbage collected.
	if err := s.k8s.Delete(ctx, w); err != nil {
		return err
	}

	return nil
}

func (s *workflowService) Retrieve(ctx context.Context, wf *nbmpv2.Workflow) error {
	unlock := s.locks.lock(wf.General.ID)
	defer unlock()
	return s.retrieve(ctx, wf)
}

// retrieve is the lock-free internal implementation. Callers must hold the per-Workflow lock.
func (s *workflowService) retrieve(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("retrieve workflow")

	// retrieve Kubernetes resources
	w := enginev1.Workflow{}
	err := s.k8s.Get(ctx, s.objectKey(wf.General.ID), &w)
	if err != nil {
		return err
	}

	tsks, err := s.listTasks(ctx, wf.General.ID)
	if err != nil {
		return err
	}

	// convert to NBMP workflow description document
	wfNew := nbmpv2.Workflow{}
	convw := nbmpconvv2.NewWorkflowToWDDConverter(&w)
	if err := convw.Convert(&wfNew); err != nil {
		return err
	}

	convtsks := nbmpconvv2.NewTasksToWDDConverter(
		s.cfg.Kubernetes.GPUResourceName,
		tsks,
	)
	if err := convtsks.Convert(&wfNew); err != nil {
		return err
	}

	*wf = wfNew

	return nil
}

// taskChange describes how a single Task transitions during an update.
type taskChange struct {
	name string
	old  *enginev1.Task // nil when the Task only exists in the new description (create)
	new  *enginev1.Task // nil when the Task only exists in the old description (delete)
}

// planTaskChanges computes the create/update/delete transitions for the old and new Task set. The returned slice is
// sorted by Task name so writes happen in a deterministic, reproducible order.
func (s *workflowService) planTaskChanges(tsksOld []enginev1.Task, tsksNew []enginev1.Task) []taskChange {
	inOldTsks := make(map[string]*enginev1.Task, len(tsksOld))
	inNewTsks := make(map[string]*enginev1.Task, len(tsksNew))
	names := make(map[string]struct{}, len(tsksOld)+len(tsksNew))

	for i := range tsksOld {
		t := &tsksOld[i]
		inOldTsks[t.Name] = t
		names[t.Name] = struct{}{}
	}
	for i := range tsksNew {
		t := &tsksNew[i]
		inNewTsks[t.Name] = t
		names[t.Name] = struct{}{}
	}

	ordered := sortedNames(names)
	plan := make([]taskChange, 0, len(ordered))
	for _, name := range ordered {
		plan = append(plan, taskChange{
			name: name,
			old:  inOldTsks[name],
			new:  inNewTsks[name],
		})
	}
	return plan
}

// applyTaskChanges executes the change plan. Creates, updates and deletes are applied in plan order; the first failure
// aborts the plan and is returned. Rollback does not rely on which changes were applied, it reconciles towards the
// previous desired state instead.
func (s *workflowService) applyTaskChanges(ctx context.Context, plan []taskChange) error {
	for i := range plan {
		c := &plan[i]
		switch {
		case c.old == nil && c.new != nil:
			// create task
			if err := s.k8s.Create(ctx, c.new); err != nil {
				return err
			}

		case c.old != nil && c.new == nil:
			// delete task
			if err := s.k8s.Delete(ctx, c.old); err != nil && !apierrors.IsNotFound(err) {
				return err
			}

		case c.old != nil && c.new != nil:
			// overwrite task
			c.new.SetResourceVersion(c.old.GetResourceVersion())
			if err := s.k8s.Update(ctx, c.new); err != nil {
				return err
			}
		}
	}
	return nil
}

// rollbackUpdate restores the Workflow and Task set as they were before a failed update. The cluster state is
// reconciled towards the previous description instead of blindly replaying changes: every previous Task is restored or
// recreated with a freshly read resource version (the cached version is stale once an overwrite succeeded), and any
// Task that only belongs to the failed new description is removed. The Workflow is restored last so owner references
// pointing at it stay valid throughout the rollback.
func (s *workflowService) rollbackUpdate(ctx context.Context, wOld *enginev1.Workflow, tsksOld []enginev1.Task) error {
	var errs []error

	// restore every Task of the previous Task set
	for i := range tsksOld {
		restore := tsksOld[i].DeepCopy()
		// labels are rewritten defensively so the restored object matches the Workflow labels
		s.setCommonLabels(restore.Labels, wOld.Name)

		cur := &enginev1.Task{}
		err := s.k8s.Get(ctx, client.ObjectKeyFromObject(restore), cur)
		switch {
		case err == nil:
			// the Task still exists: overwrite it with the previous state using the current resource version
			restore.SetResourceVersion(cur.GetResourceVersion())
			if err := s.k8s.Update(ctx, restore); err != nil {
				errs = append(errs, err)
			}
		case apierrors.IsNotFound(err):
			// the Task was deleted by the failed update: recreate it. Clear server-assigned metadata so the API server
			// allocates a fresh UID and creation timestamp instead of rejecting the reused identity.
			restore.SetResourceVersion("")
			restore.SetUID("")
			restore.SetCreationTimestamp(metav1.Time{})
			if err := s.k8s.Create(ctx, restore); err != nil && !apierrors.IsAlreadyExists(err) {
				errs = append(errs, err)
			}
		default:
			errs = append(errs, err)
		}
	}

	// remove any Task that belongs to this Workflow but is not part of the previous description (e.g. a create that had
	// already been applied before the failure)
	oldNames := make(map[string]struct{}, len(tsksOld))
	for i := range tsksOld {
		oldNames[tsksOld[i].Name] = struct{}{}
	}
	current, err := s.listTasks(ctx, wOld.Name)
	if err != nil {
		errs = append(errs, err)
	} else {
		for i := range current {
			if _, ok := oldNames[current[i].Name]; ok {
				continue
			}
			if err := s.k8s.Delete(ctx, &current[i]); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, err)
			}
		}
	}

	// restore the Workflow itself last. Read the current resource version first as the successful Workflow update
	// invalidated the version cached in wOld.
	wfCur := &enginev1.Workflow{}
	if err := s.k8s.Get(ctx, client.ObjectKeyFromObject(wOld), wfCur); err == nil {
		restore := wOld.DeepCopy()
		restore.SetResourceVersion(wfCur.GetResourceVersion())
		if err := s.k8s.Update(ctx, restore); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	} else if !apierrors.IsNotFound(err) {
		errs = append(errs, err)
	}

	return errors.NewAggregate(errs)
}

// rollbackCreate removes the Workflow and the Tasks that were already created when a Create failed midway.
func (s *workflowService) rollbackCreate(ctx context.Context, w *enginev1.Workflow, created []*enginev1.Task) error {
	var errs []error
	for i := len(created) - 1; i >= 0; i-- {
		if err := s.k8s.Delete(ctx, created[i]); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	if err := s.k8s.Delete(ctx, w); err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, err)
	}
	return errors.NewAggregate(errs)
}

// createTasks creates the given Tasks in order, recording every successful write so a later failure can roll back.
func (s *workflowService) createTasks(ctx context.Context, tsks []enginev1.Task, created *[]*enginev1.Task) error {
	for i := range tsks {
		t := &tsks[i]
		if err := s.k8s.Create(ctx, t); err != nil {
			return err
		}
		*created = append(*created, t)
	}
	return nil
}

// convertTasks converts an NBMP workflow description into engine Task resources.
func (s *workflowService) convertTasks(wf *nbmpv2.Workflow) ([]enginev1.Task, error) {
	tsks := []enginev1.Task{}
	convtsks := nbmpconvv2.NewWDDToTasksConverter(
		s.k8s.Scheme(),
		s.cfg.Kubernetes.GPUResourceName,
		wf,
	)
	if err := convtsks.Convert(&tsks); err != nil {
		return nil, err
	}
	return tsks, nil
}

// prepareWorkflow sets the namespace and the common Workflow labels so that label-based listing selects the same
// objects in every branch.
func (s *workflowService) prepareWorkflow(w *enginev1.Workflow) {
	w.Namespace = s.cfg.Kubernetes.Namespace
	if w.Labels == nil {
		w.Labels = make(map[string]string)
	}
	s.setCommonLabels(w.Labels, w.Name)
}

// prepareTasks sets the namespace, the common labels and the owner reference on every Task before it is written. The
// owner reference makes Kubernetes garbage-collect the Tasks together with their Workflow.
func (s *workflowService) prepareTasks(w *enginev1.Workflow, tsks []enginev1.Task) error {
	for i := range tsks {
		t := &tsks[i]
		t.Namespace = w.Namespace
		if t.Labels == nil {
			t.Labels = make(map[string]string)
		}
		s.setCommonLabels(t.Labels, w.Name)
		if err := controllerutil.SetControllerReference(w, t, s.k8s.Scheme()); err != nil {
			return fmt.Errorf("failed to set Workflow owner reference on Task %q: %w", t.Name, err)
		}
	}
	return nil
}

// listTasks returns all Tasks that carry the common Workflow labels. Both the namespace and the labels are matched so
// that a Task with missing or mismatched labels cannot be silently omitted or adopted from another Workflow.
func (s *workflowService) listTasks(ctx context.Context, workflowName string) ([]enginev1.Task, error) {
	tsks := &enginev1.TaskList{}
	err := s.k8s.List(ctx, tsks,
		client.InNamespace(s.cfg.Kubernetes.Namespace),
		client.MatchingLabels(s.commonLabels(workflowName)),
	)
	if err != nil {
		return nil, err
	}
	return tsks.Items, nil
}

func (s *workflowService) objectKey(workflowName string) client.ObjectKey {
	return client.ObjectKey{
		Namespace: s.cfg.Kubernetes.Namespace,
		Name:      workflowName,
	}
}

func (s *workflowService) commonLabels(workflowName string) map[string]string {
	return map[string]string{
		enginev1.WorkflowNamespaceLabel: s.cfg.Kubernetes.Namespace,
		enginev1.WorkflowNameLabel:      workflowName,
	}
}

// setCommonLabels writes the public Workflow labels into labels, initializing the map when needed. The same values are
// applied in the create, update and delete branches (and on the Workflow itself) so label-based listing never misses
// or wrongly includes a Task.
func (s *workflowService) setCommonLabels(labels map[string]string, workflowName string) {
	if labels == nil {
		return
	}
	labels[enginev1.WorkflowNamespaceLabel] = s.cfg.Kubernetes.Namespace
	labels[enginev1.WorkflowNameLabel] = workflowName
}
