package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	captainv1 "github.com/benthosdev/benthos-captain/api/v1alpha1"
	"github.com/benthosdev/benthos-captain/internal/controller/metrics"
	"github.com/benthosdev/benthos-captain/internal/pkg/resource"
)

// PipelineReconciler reconciles a Pipeline object
type PipelineReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// RolloutTimeout bounds how long a release (configuration change) or a
	// replica change may stay incomplete before the Pipeline is reported as
	// failed. Defaults to DefaultRolloutTimeout when zero.
	RolloutTimeout time.Duration

	// Now returns the current time. It defaults to time.Now and exists so
	// tests can drive rollout deadlines deterministically.
	Now func() time.Time
}

type PipelineScope struct {
	Log      *logr.Logger
	Ctx      context.Context
	Client   client.Client
	Pipeline *captainv1.Pipeline
}

const (
	StatusRunning      = "Running"
	StatusProvisioning = "Provisioning"
	StatusUpdating     = "Updating"
	StatusScalingUp    = "Scaling up"
	StatusScalingDown  = "Scaling down"
	StatusFailed       = "Deployment failed"
)

const (
	// DefaultRolloutTimeout is how long a rollout may stay incomplete before it
	// is considered failed.
	DefaultRolloutTimeout = 2 * time.Minute

	// progressRequeueInterval is how often an in-flight rollout is re-checked
	// even if the Deployment emits no new status events, so the failure
	// deadline is always enforced.
	progressRequeueInterval = 15 * time.Second
)

// +kubebuilder:rbac:groups=captain.benthos.dev,resources=pipelines,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=captain.benthos.dev,resources=pipelines/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=captain.benthos.dev,resources=pipelines/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments/status,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete

// Reconcile is the main reconcile loop for the Benthos Pipeline
func (r *PipelineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.Log.WithName("pipeline")

	// fetch Pipeline
	pipeline := &captainv1.Pipeline{}
	err := r.Get(ctx, req.NamespacedName, pipeline)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Return and don't requeue
			logger.Info("pipeline resource not found")
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		logger.Error(err, "failed to get pipeline")
		return reconcile.Result{}, err
	}

	metrics.PipelineReconciles.WithLabelValues(pipeline.Name).Inc()

	// handle pipeline deletion
	if !pipeline.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, pipeline)
	}

	// Ensure the finalizer exists. Patch the object instead of updating it so
	// a concurrent user edit of the spec is never overwritten.
	if !controllerutil.ContainsFinalizer(pipeline, captainv1.PipelineFinalizer) {
		logger.Info("adding finalizer for pipeline")
		base := pipeline.DeepCopy()
		controllerutil.AddFinalizer(pipeline, captainv1.PipelineFinalizer)
		if err := r.Patch(ctx, pipeline, client.MergeFrom(base)); err != nil {
			if apierrors.IsNotFound(err) {
				return reconcile.Result{}, nil
			}
			logger.Error(err, "failed to add finalizer to pipeline, requeueing")
			return reconcile.Result{}, err
		}
	}

	scope := &PipelineScope{
		Log:      &logger,
		Ctx:      ctx,
		Client:   r.Client,
		Pipeline: pipeline,
	}

	return r.reconcileNormal(scope)
}

// reconcileNormal handles normal reconciles
func (r *PipelineReconciler) reconcileNormal(scope *PipelineScope) (ctrl.Result, error) {
	releaseHash, err := resource.ReleaseHash(scope.Pipeline.Spec)
	if err != nil {
		return reconcile.Result{}, errors.Wrapf(err, "failed to compute release hash for pipeline %s", scope.Pipeline.Name)
	}

	// create or update the Benthos ConfigMap with the current spec
	if _, err := r.createOrPatchConfigMap(scope, releaseHash); err != nil {
		return reconcile.Result{}, err
	}

	// create or update the Benthos Deployment with the current spec. Because
	// the release hash is part of the pod template this is declarative: the
	// newest spec always wins and repeated reconciles converge on it.
	if _, err := r.createOrPatchDeployment(scope, releaseHash); err != nil {
		return reconcile.Result{}, err
	}

	// Fetch the deployment to read its latest rollout status.
	key := types.NamespacedName{Name: scope.Pipeline.Name, Namespace: scope.Pipeline.Namespace}
	deployment := &appsv1.Deployment{}
	if err := r.Get(scope.Ctx, key, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			// Deployment is gone (e.g. deleted mid-reconcile); the next
			// reconcile will recreate it.
			return reconcile.Result{Requeue: true}, nil
		}
		return reconcile.Result{}, errors.Wrapf(err, "failed to get deployment %s", scope.Pipeline.Name)
	}

	scope.Log.Info("Found deployment", "status", deployment.Status)

	return r.setPipelineStatus(scope, deployment, releaseHash)
}

// reconcileDelete cleans up owned resources and releases the finalizer.
func (r *PipelineReconciler) reconcileDelete(ctx context.Context, pipeline *captainv1.Pipeline) (ctrl.Result, error) {
	// Delete owned resources explicitly so that cleanup does not depend on
	// the API server garbage collector (which is not present in envtest).
	if err := r.deleteOwned(ctx, pipeline); err != nil {
		return reconcile.Result{}, err
	}

	if controllerutil.ContainsFinalizer(pipeline, captainv1.PipelineFinalizer) {
		base := pipeline.DeepCopy()
		controllerutil.RemoveFinalizer(pipeline, captainv1.PipelineFinalizer)
		if err := r.Patch(ctx, pipeline, client.MergeFrom(base)); err != nil {
			if apierrors.IsNotFound(err) {
				return reconcile.Result{}, nil
			}
			return reconcile.Result{}, err
		}
	}
	return reconcile.Result{}, nil
}

// deleteOwned deletes the ConfigMap and Deployment controlled by the Pipeline.
// Resources not controlled by this Pipeline are left untouched.
func (r *PipelineReconciler) deleteOwned(ctx context.Context, pipeline *captainv1.Pipeline) error {
	if err := r.deleteIfOwned(ctx, pipeline, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      resource.ConfigMapName(pipeline.Name),
		Namespace: pipeline.Namespace,
	}}); err != nil {
		return err
	}
	if err := r.deleteIfOwned(ctx, pipeline, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      pipeline.Name,
		Namespace: pipeline.Namespace,
	}}); err != nil {
		return err
	}
	return nil
}

func (r *PipelineReconciler) deleteIfOwned(ctx context.Context, pipeline *captainv1.Pipeline, obj client.Object) error {
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	owner := metav1.GetControllerOf(obj)
	if owner == nil || owner.UID != pipeline.UID {
		// Not managed by this Pipeline; don't delete someone else's resource.
		return nil
	}

	if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *PipelineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&captainv1.Pipeline{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.ConfigMap{}).
		Complete(r)
}

func (r *PipelineReconciler) rolloutTimeout() time.Duration {
	if r.RolloutTimeout > 0 {
		return r.RolloutTimeout
	}
	return DefaultRolloutTimeout
}

func (r *PipelineReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// setPipelineStatus derives the observable phase of the release from the
// Deployment's rollout status and writes it to the Pipeline status
// subresource. Only status fields are patched, so concurrent edits of the
// spec by a user are never overwritten.
func (r *PipelineReconciler) setPipelineStatus(scope *PipelineScope, deployment *appsv1.Deployment, releaseHash string) (ctrl.Result, error) {
	// base is a snapshot taken before the status is mutated; the resulting
	// merge patch therefore only touches status fields.
	base := scope.Pipeline.DeepCopy()

	now := r.now()
	desired := scope.Pipeline.Spec.Replicas
	status := deployment.Status
	timeout := r.rolloutTimeout()

	complete := releaseComplete(deployment, releaseHash, desired)

	if complete {
		// All replicas of the newest release are serving. Replica count is
		// reconciled into the deployment separately, so Ready only needs the
		// deployment to be considered available (or to have no replicas).
		scope.status(desired == 0 || status.AvailableReplicas >= desired, StatusRunning)
		scope.Pipeline.Status.ObservedReleaseHash = releaseHash
		scope.Pipeline.Status.PendingReleaseHash = ""
		scope.Pipeline.Status.ProgressingSince = nil
		scope.Pipeline.Status.Message = ""
	} else {
		// A rollout (new release or first deploy) begins a new progress
		// window. Scaling changes share the window keyed by the release hash.
		started := scope.Pipeline.Status.ProgressingSince
		if scope.Pipeline.Status.PendingReleaseHash != releaseHash || started == nil {
			started = &metav1.Time{Time: now.Truncate(time.Second)}
		}

		elapsed := now.Sub(started.Time)
		failed := elapsed >= timeout || progressingDeadlineExceeded(status)

		if failed {
			scope.status(false, StatusFailed)
			scope.Pipeline.Status.Message = fmt.Sprintf(
				"release %s did not become ready after %s (updated=%d/%d, available=%d/%d)",
				shortHash(releaseHash), elapsed.Round(time.Second),
				status.UpdatedReplicas, desired, status.AvailableReplicas, desired,
			)
		} else {
			// Ready reflects whether anything is currently serving: during a
			// rolling update the old release keeps serving, so Ready stays
			// true; during the very first deploy nothing is serving yet, so
			// Ready is false until the release completes.
			scope.status(status.AvailableReplicas > 0, incompletePhase(scope.Pipeline.Status.ObservedReleaseHash, releaseHash, status, desired))
			scope.Pipeline.Status.Message = fmt.Sprintf(
				"rollout of release %s in progress (updated=%d/%d, available=%d/%d)",
				shortHash(releaseHash), status.UpdatedReplicas, desired, status.AvailableReplicas, desired,
			)
		}

		scope.Pipeline.Status.PendingReleaseHash = releaseHash
		scope.Pipeline.Status.ProgressingSince = started
	}

	// available replicas always reflect what the deployment reports
	scope.Pipeline.Status.AvailableReplicas = status.AvailableReplicas

	scope.Log.Info("Setting Pipeline status.",
		"ready", scope.Pipeline.Status.Ready,
		"phase", scope.Pipeline.Status.Phase,
		"availableReplicas", scope.Pipeline.Status.AvailableReplicas)

	// Skip a no-op write; otherwise every reconcile would bump the object's
	// resourceVersion and re-trigger itself through the Pipeline watch.
	changed := !apiequality.Semantic.DeepEqual(base.Status, scope.Pipeline.Status)
	if changed {
		if err := r.Status().Patch(scope.Ctx, scope.Pipeline, client.MergeFrom(base)); err != nil {
			switch {
			case apierrors.IsNotFound(err):
				// The Pipeline was deleted while we were reconciling. Nothing to
				// update and nothing to retry.
				scope.Log.Info("pipeline deleted before status could be written")
				return reconcile.Result{}, nil
			case apierrors.IsConflict(err):
				// A concurrent writer updated the object. Drop this status write
				// and retry; the loop must not fail permanently on conflicts.
				scope.Log.Info("status update conflicted, requeueing")
				return reconcile.Result{Requeue: true}, nil
			default:
				return reconcile.Result{}, errors.Wrapf(err, "failed to update pipeline status %s", scope.Pipeline.Name)
			}
		}
	}

	if complete || scope.Pipeline.Status.Phase == StatusFailed {
		// Nothing left to wait for; the next Deployment/Pipeline event will
		// trigger a reconcile (a recovered release flips the phase back).
		return reconcile.Result{}, nil
	}

	// Re-check an in-flight rollout periodically so the failure deadline is
	// enforced even when the Deployment emits no further status events.
	remaining := timeout - now.Sub(scope.Pipeline.Status.ProgressingSince.Time)
	if remaining <= 0 || remaining < progressRequeueInterval {
		remaining = progressRequeueInterval
	}
	return reconcile.Result{RequeueAfter: remaining}, nil
}

// releaseComplete reports whether the Deployment has fully rolled out the
// release identified by releaseHash at the desired replica count.
func releaseComplete(deployment *appsv1.Deployment, releaseHash string, desired int32) bool {
	if deployment.Spec.Template.Annotations == nil ||
		deployment.Spec.Template.Annotations[resource.ReleaseHashAnnotation] != releaseHash {
		// The Deployment does not yet carry the newest release.
		return false
	}

	status := deployment.Status

	// The API server must have observed the newest template before its
	// status can be trusted.
	if deployment.Generation > 0 && status.ObservedGeneration < deployment.Generation {
		return false
	}

	if status.UpdatedReplicas < desired {
		return false
	}
	// During a rolling update with maxSurge the Deployment temporarily runs
	// more than `desired` replicas. The rollout is complete once the new
	// release covers `desired` and no surplus (old or extra) replicas remain,
	// i.e. total replicas is at or below the desired count.
	if status.Replicas > desired {
		return false
	}
	if status.AvailableReplicas < desired {
		return false
	}
	if getConditionStatus(status, appsv1.DeploymentAvailable) == corev1.ConditionFalse {
		return false
	}
	return true
}

// incompletePhase picks the phase describing an in-flight change.
func incompletePhase(observedHash, releaseHash string, status appsv1.DeploymentStatus, desired int32) string {
	switch {
	case observedHash == "":
		return StatusProvisioning
	case observedHash != releaseHash:
		return StatusUpdating
	case status.Replicas > desired:
		return StatusScalingDown
	case status.Replicas < desired:
		return StatusScalingUp
	default:
		// Replica counts are in line but the new release is not fully
		// available yet (e.g. new pods are still starting).
		return StatusUpdating
	}
}

// progressingDeadlineExceeded reports whether the Deployment controller itself
// declared the rollout as stuck.
func progressingDeadlineExceeded(status appsv1.DeploymentStatus) bool {
	for i := range status.Conditions {
		c := status.Conditions[i]
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
			return true
		}
	}
	return false
}

func shortHash(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

func getConditionStatus(ds appsv1.DeploymentStatus, condition appsv1.DeploymentConditionType) corev1.ConditionStatus {
	for i := range ds.Conditions {
		c := ds.Conditions[i]
		if c.Type == condition {
			return c.Status
		}
	}
	return corev1.ConditionUnknown
}

// status is a wrapper for settings the pipeline status options
func (ps *PipelineScope) status(ready bool, phase string) {
	ps.Pipeline.Status.Ready = ready
	ps.Pipeline.Status.Phase = phase
}

// createOrPatchDeployment updates a benthos deployment or creates it if it doesn't exist
func (r *PipelineReconciler) createOrPatchDeployment(scope *PipelineScope, releaseHash string) (ctrl.Result, error) {
	name := scope.Pipeline.Name
	namespace := scope.Pipeline.Namespace
	spec := scope.Pipeline.Spec

	scope.Log.Info("Creating deployment", "name", name, "releaseHash", shortHash(releaseHash))

	dp := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	op, err := controllerutil.CreateOrPatch(scope.Ctx, scope.Client, dp, func() error {
		template := resource.NewDeployment(name, namespace, spec, releaseHash)

		// Deployment selector is immutable we only change this value if we're creating a new resource.
		if dp.CreationTimestamp.IsZero() {
			dp.Spec.Selector = &metav1.LabelSelector{
				MatchLabels: template.Spec.Selector.MatchLabels,
			}
			dp.Spec.Template.ObjectMeta = template.Spec.Template.ObjectMeta
		}

		// Update the template, ignore metadata (labels and annotations may
		// have been added by others, only the release annotation is ours).
		if dp.Spec.Template.Annotations == nil {
			dp.Spec.Template.Annotations = map[string]string{}
		}
		for k, v := range template.Spec.Template.Annotations {
			dp.Spec.Template.Annotations[k] = v
		}
		dp.Spec.Template.Spec = template.Spec.Template.Spec
		dp.Spec.Replicas = template.Spec.Replicas

		err := controllerutil.SetControllerReference(scope.Pipeline, dp, r.Scheme)
		if err != nil {
			return errors.Wrapf(err, "Failed to set controller reference on deployment %s", name)
		}

		return nil
	})
	if err != nil {
		metrics.PipelineFailedReconciles.WithLabelValues(name).Inc()
		return reconcile.Result{}, errors.Wrapf(err, "Failed to reconcile deployment %s", name)
	}
	scope.Log.Info("Succesfully reconciled deployment", "name", name, "operation", op)
	return reconcile.Result{}, nil
}

// createOrPatchConfigMap updates a config map or creates it if it doesn't exist
func (r *PipelineReconciler) createOrPatchConfigMap(scope *PipelineScope, releaseHash string) (ctrl.Result, error) {
	name := scope.Pipeline.Name
	cmName := resource.ConfigMapName(name)

	scope.Log.Info("Creating config map", "name", cmName, "releaseHash", shortHash(releaseHash))

	sc := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: scope.Pipeline.Namespace}}
	op, err := controllerutil.CreateOrPatch(scope.Ctx, scope.Client, sc, func() error {
		// Replace the whole data map so removed configFiles do not linger.
		sc.Data = resource.ConfigMapData(scope.Pipeline.Spec)
		if sc.Annotations == nil {
			sc.Annotations = map[string]string{}
		}
		sc.Annotations[resource.ReleaseHashAnnotation] = releaseHash

		err := controllerutil.SetControllerReference(scope.Pipeline, sc, r.Scheme)
		if err != nil {
			return errors.Wrapf(err, "Failed to set controller reference on configmap %s", cmName)
		}
		return nil
	})
	if err != nil {
		return reconcile.Result{}, errors.Wrapf(err, "Failed to reconcile config map %s", cmName)
	}

	scope.Log.Info("Successfully reconciled config map", "name", cmName, "operation", op)
	return reconcile.Result{}, nil
}
