package controller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"reflect"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	captainv1 "github.com/benthosdev/benthos-captain/api/v1alpha1"
	"github.com/benthosdev/benthos-captain/internal/pkg/resource"
)

// This suite runs the reconciler against a fake client. The fake client has no
// Deployment controller, so the helper functions below simulate the Deployment
// controller's status updates explicitly. That lets the suite exercise rollout
// convergence, failure deadlines and status conflict handling
// deterministically, without waiting for real pods to start.

const testNamespace = "default"

func newTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	Expect(captainv1.AddToScheme(scheme)).To(Succeed())
	return scheme
}

type fakeHarness struct {
	scheme *runtime.Scheme
	recon  *PipelineReconciler
	clock  time.Time
	// generations tracks the real API server's Deployment generation
	// semantics: a create sets generation 1 and a spec change bumps it.
	generations map[types.NamespacedName]int64
	// resumed makes the simulated Deployment controller observe the newest
	// generation before status can report it freshly.
	resumed map[types.NamespacedName]bool
}

func newFakeHarness() *fakeHarness {
	scheme := newTestScheme()

	h := &fakeHarness{
		scheme:      scheme,
		clock:       time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		generations: map[types.NamespacedName]int64{},
		resumed:     map[types.NamespacedName]bool{},
	}

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&captainv1.Pipeline{}).
		Build()

	// Wrap the fake client so it behaves like a real API server + a real
	// Deployment controller for the fields the tests depend on:
	//   * generation is assigned on create and bumped whenever the stored spec
	//     changes (including template annotation changes);
	//   * after a spec change the controller has not yet observed the new
	//     generation, so observedGeneration is reset to the old value until
	//     the simulated controller publishes a new status.
	cli := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if dp, ok := obj.(*appsv1.Deployment); ok {
				dp.Generation = 1
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if dp, ok := obj.(*appsv1.Deployment); ok {
				return h.updateDeployment(ctx, c, dp, opts...)
			}
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if dp, ok := obj.(*appsv1.Deployment); ok {
				return h.patchDeployment(ctx, c, dp, patch, opts...)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if dp, ok := obj.(*appsv1.Deployment); ok && subResourceName == "status" {
				return h.updateDeploymentStatus(ctx, c, dp, opts...)
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	h.recon = &PipelineReconciler{
		Client:         cli,
		Scheme:         scheme,
		RolloutTimeout: 2 * time.Minute,
		Now:            func() time.Time { return h.clock },
	}
	return h
}

func keyFor(o client.Object) types.NamespacedName {
	return types.NamespacedName{Name: o.GetName(), Namespace: o.GetNamespace()}
}

// updateDeployment applies a full-object update while preserving the server
// side generation bookkeeping.
func (h *fakeHarness) updateDeployment(ctx context.Context, c client.Client, dp *appsv1.Deployment, opts ...client.UpdateOption) error {
	key := keyFor(dp)
	existing := &appsv1.Deployment{}
	if err := c.Get(ctx, key, existing); err != nil {
		return err
	}
	gen := h.generations[key]
	if gen == 0 {
		gen = 1
	}
	if !reflect.DeepEqual(existing.Spec, dp.Spec) {
		gen++
	}
	dp.Generation = gen
	h.generations[key] = gen
	return c.Update(ctx, dp, opts...)
}

// patchDeployment applies a patch, then bumps the generation if the spec
// changed, mirroring the API server's PrepareForUpdate hook.
func (h *fakeHarness) patchDeployment(ctx context.Context, c client.Client, dp *appsv1.Deployment, patch client.Patch, opts ...client.PatchOption) error {
	key := keyFor(dp)
	existing := &appsv1.Deployment{}
	if err := c.Get(ctx, key, existing); err != nil {
		return err
	}
	if err := c.Patch(ctx, dp, patch, opts...); err != nil {
		return err
	}

	gen := h.generations[key]
	if gen == 0 {
		gen = existing.Generation
		if gen == 0 {
			gen = 1
		}
	}
	if !reflect.DeepEqual(existing.Spec, dp.Spec) {
		gen++
	}
	h.generations[key] = gen

	if dp.Generation == gen {
		return nil
	}
	// Persist the bumped generation with a dedicated patch.
	before := dp.DeepCopy()
	before.Generation = dp.Generation
	dp.Generation = gen
	return c.Patch(ctx, dp, client.MergeFrom(before), opts...)
}

// updateDeploymentStatus publishes status with the observed generation the
// simulated Deployment controller has actually reached.
func (h *fakeHarness) updateDeploymentStatus(ctx context.Context, c client.Client, dp *appsv1.Deployment, opts ...client.SubResourceUpdateOption) error {
	key := keyFor(dp)
	gen := h.generations[key]
	if gen == 0 {
		gen = dp.Generation
	}
	if !h.resumed[key] {
		// The controller has not observed the newest spec yet: publish the
		// previous generation so a stale status cannot satisfy the newest
		// release.
		dp.Status.ObservedGeneration = gen - 1
		if dp.Status.ObservedGeneration < 1 {
			dp.Status.ObservedGeneration = 1
		}
		return c.SubResource("status").Update(ctx, dp, opts...)
	}
	dp.Status.ObservedGeneration = gen
	return c.SubResource("status").Update(ctx, dp, opts...)
}

func (h *fakeHarness) advance(d time.Duration) { h.clock = h.clock.Add(d) }

func (h *fakeHarness) createPipeline(name string, spec captainv1.PipelineSpec) *captainv1.Pipeline {
	p := &captainv1.Pipeline{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec:       spec,
	}
	Expect(h.recon.Create(context.Background(), p)).To(Succeed())
	return p
}

func (h *fakeHarness) getPipeline(name string) *captainv1.Pipeline {
	p := &captainv1.Pipeline{}
	Expect(h.recon.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNamespace}, p)).To(Succeed())
	return p
}

func (h *fakeHarness) updateSpec(name string, mutate func(*captainv1.PipelineSpec)) {
	p := h.getPipeline(name)
	mutate(&p.Spec)
	Expect(h.recon.Update(context.Background(), p)).To(Succeed())
	// The Deployment controller has not yet observed a changed template.
	delete(h.resumed, types.NamespacedName{Name: name, Namespace: testNamespace})
}

func (h *fakeHarness) getDeployment(name string) *appsv1.Deployment {
	d := &appsv1.Deployment{}
	Expect(h.recon.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNamespace}, d)).To(Succeed())
	return d
}

func (h *fakeHarness) getConfigMap(name string) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{}
	Expect(h.recon.Get(context.Background(), types.NamespacedName{Name: resource.ConfigMapName(name), Namespace: testNamespace}, cm)).To(Succeed())
	return cm
}

func (h *fakeHarness) reconcile(name string) ctrl.Result {
	res, err := h.recon.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: testNamespace},
	})
	Expect(err).NotTo(HaveOccurred())
	return res
}

// completeRollout simulates the Deployment controller finishing a rollout of
// the newest release at the desired replica count.
func (h *fakeHarness) completeRollout(name string) {
	d := h.getDeployment(name)
	h.resumed[keyFor(d)] = true
	desired := *d.Spec.Replicas
	now := metav1.NewTime(h.clock)
	d.Status = appsv1.DeploymentStatus{
		ObservedGeneration: d.Generation,
		Replicas:           desired,
		UpdatedReplicas:    desired,
		ReadyReplicas:      desired,
		AvailableReplicas:  desired,
		Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable"},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable", LastUpdateTime: now},
		},
	}
	Expect(h.recon.Status().Update(context.Background(), d)).To(Succeed())
}

// startRollout simulates the Deployment controller beginning to roll out the
// newest release: the old replicas are still available, some are updated.
func (h *fakeHarness) startRollout(name string, updated, available int32) {
	d := h.getDeployment(name)
	h.resumed[keyFor(d)] = true
	desired := *d.Spec.Replicas
	now := metav1.NewTime(h.clock)
	d.Status = appsv1.DeploymentStatus{
		ObservedGeneration: d.Generation,
		Replicas:           desired,
		UpdatedReplicas:    updated,
		ReadyReplicas:      available,
		AvailableReplicas:  available,
		Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable"},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated", LastUpdateTime: now},
		},
	}
	Expect(h.recon.Status().Update(context.Background(), d)).To(Succeed())
}

func spec(config string, replicas int32) captainv1.PipelineSpec {
	return captainv1.PipelineSpec{
		Replicas: replicas,
		Config:   &apiextensionsv1.JSON{Raw: []byte(config)},
	}
}

var _ = Describe("Pipeline release reconciliation", func() {

	It("reports Provisioning on first reconcile and Running once the release is fully available", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 2))

		res := h.reconcile("pipe")
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))

		p := h.getPipeline("pipe")
		Expect(p.Status.Phase).To(Equal(StatusProvisioning))
		Expect(p.Status.Ready).To(BeFalse())
		Expect(p.Status.PendingReleaseHash).NotTo(BeEmpty())
		Expect(p.Status.ObservedReleaseHash).To(BeEmpty())
		pending := p.Status.PendingReleaseHash

		h.completeRollout("pipe")
		res = h.reconcile("pipe")
		Expect(res.RequeueAfter).To(BeZero())

		p = h.getPipeline("pipe")
		Expect(p.Status.Phase).To(Equal(StatusRunning))
		Expect(p.Status.Ready).To(BeTrue())
		Expect(p.Status.AvailableReplicas).To(Equal(int32(2)))
		Expect(p.Status.ObservedReleaseHash).To(Equal(pending))
		Expect(p.Status.PendingReleaseHash).To(BeEmpty())
		Expect(p.Status.ProgressingSince).To(BeNil())
	})

	It("enters Updating when the config changes, then returns to Running when the new release is available", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 1))
		h.reconcile("pipe")
		h.completeRollout("pipe")
		h.reconcile("pipe")

		before := h.getPipeline("pipe")
		Expect(before.Status.Phase).To(Equal(StatusRunning))

		h.advance(time.Minute)
		h.updateSpec("pipe", func(s *captainv1.PipelineSpec) {
			s.Config.Raw = []byte(`{"input":{"generate":{"count":10}}}`)
		})

		// The Deployment now carries the new release but the new pod is not
		// ready yet; the old replica still serves, so the Pipeline is Updating.
		h.reconcile("pipe")
		during := h.getPipeline("pipe")
		Expect(during.Status.Phase).To(Equal(StatusUpdating))
		Expect(during.Status.Ready).To(BeTrue())
		Expect(during.Status.ObservedReleaseHash).To(Equal(before.Status.ObservedReleaseHash))
		Expect(during.Status.PendingReleaseHash).NotTo(Equal(before.Status.PendingReleaseHash))
		Expect(during.Status.AvailableReplicas).To(Equal(int32(1)))
		Expect(during.Status.ProgressingSince).NotTo(BeNil())

		// A second reconcile before the rollout completes must not restart
		// the deadline window.
		h.advance(30 * time.Second)
		firstDeadline := *during.Status.ProgressingSince
		h.reconcile("pipe")
		during2 := h.getPipeline("pipe")
		Expect(during2.Status.ProgressingSince).To(Equal(&firstDeadline))
		Expect(during2.Status.Phase).To(Equal(StatusUpdating))

		h.advance(30 * time.Second)
		h.completeRollout("pipe")
		h.reconcile("pipe")
		after := h.getPipeline("pipe")
		Expect(after.Status.Phase).To(Equal(StatusRunning))
		Expect(after.Status.Ready).To(BeTrue())
		Expect(after.Status.AvailableReplicas).To(Equal(int32(1)))
		Expect(after.Status.ObservedReleaseHash).To(Equal(during.Status.PendingReleaseHash))
		Expect(after.Status.PendingReleaseHash).To(BeEmpty())
		Expect(after.Status.ProgressingSince).To(BeNil())

		// ConfigMap must match the latest spec.
		cm := h.getConfigMap("pipe")
		Expect(cm.Data["benthos.yaml"]).To(Equal(`{"input":{"generate":{"count":10}}}`))
	})

	It("fails the release after the timeout instead of reporting Updating forever", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 2))
		h.reconcile("pipe")
		h.completeRollout("pipe")
		h.reconcile("pipe")

		// Break the new release: the pod never starts, so the updated
		// replicas stay at zero while old replicas linger unavailable.
		h.updateSpec("pipe", func(s *captainv1.PipelineSpec) {
			s.Config.Raw = []byte(`{"input":{"generate":{"count":1}}}`)
			s.Image = "registry.example.invalid/benthos:broken"
		})
		h.reconcile("pipe")

		// The new pods never start, but the two old replicas keep serving.
		h.startRollout("pipe", 0, 2)

		// Immediately after the change the rollout is still in progress.
		h.advance(30 * time.Second)
		h.reconcile("pipe")
		p := h.getPipeline("pipe")
		Expect(p.Status.Phase).To(Equal(StatusUpdating))
		Expect(p.Status.Ready).To(BeTrue())

		// Once the timeout elapses the Pipeline reports a failure with
		// Ready=false rather than staying in Updating.
		h.advance(2 * time.Minute)
		h.reconcile("pipe")
		p = h.getPipeline("pipe")
		Expect(p.Status.Phase).To(Equal(StatusFailed))
		Expect(p.Status.Ready).To(BeFalse())
		Expect(p.Status.Message).To(ContainSubstring("did not become ready"))
		// AvailableReplicas reflects the Deployment: the old release still
		// serves even though the new one cannot start.
		Expect(p.Status.AvailableReplicas).To(Equal(int32(2)))

		// The failed release is reported without an error; the reconciler
		// does not thrash or repeatedly requeue immediately.
		res := h.reconcile("pipe")
		Expect(res.RequeueAfter).To(BeZero())
		Expect(res.Requeue).To(BeFalse())
	})

	It("recovers from a failed phase when the release later becomes available", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 1))
		h.reconcile("pipe")
		h.completeRollout("pipe")
		h.reconcile("pipe")

		h.updateSpec("pipe", func(s *captainv1.PipelineSpec) {
			s.Config.Raw = []byte(`{"input":{"generate":{"count":2}}}`)
		})
		h.reconcile("pipe")
		h.startRollout("pipe", 0, 1)
		h.advance(3 * time.Minute)
		h.reconcile("pipe")
		Expect(h.getPipeline("pipe").Status.Phase).To(Equal(StatusFailed))

		failedHash := h.getPipeline("pipe").Status.PendingReleaseHash
		h.completeRollout("pipe")
		h.reconcile("pipe")
		p := h.getPipeline("pipe")
		Expect(p.Status.Phase).To(Equal(StatusRunning))
		Expect(p.Status.Ready).To(BeTrue())
		Expect(p.Status.ObservedReleaseHash).To(Equal(failedHash))
		Expect(p.Status.PendingReleaseHash).To(BeEmpty())
	})

	It("converges on the last of several rapid config changes", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{"count":0}}}`, 1))
		h.reconcile("pipe")
		h.completeRollout("pipe")
		h.reconcile("pipe")

		// Three rapid edits. None of them is allowed to win over the last.
		for i, cfg := range []string{
			`{"input":{"generate":{"count":1}}}`,
			`{"input":{"generate":{"count":2}}}`,
			`{"input":{"generate":{"count":3}}}`,
		} {
			h.updateSpec("pipe", func(s *captainv1.PipelineSpec) {
				s.Config.Raw = []byte(cfg)
			})
			if i < 2 {
				h.reconcile("pipe") // an intermediate reconcile must not stick
			}
		}
		h.reconcile("pipe")

		// The Deployment must carry exactly the final release hash, and the
		// ConfigMap must carry exactly the final config.
		last := spec(`{"input":{"generate":{"count":3}}}`, 1)
		want, err := resource.ReleaseHash(last)
		Expect(err).NotTo(HaveOccurred())

		dp := h.getDeployment("pipe")
		Expect(dp.Spec.Template.Annotations[resource.ReleaseHashAnnotation]).To(Equal(want))
		cm := h.getConfigMap("pipe")
		Expect(cm.Data["benthos.yaml"]).To(Equal(`{"input":{"generate":{"count":3}}}`))

		h.completeRollout("pipe")
		h.reconcile("pipe")
		p := h.getPipeline("pipe")
		Expect(p.Status.Phase).To(Equal(StatusRunning))
		Expect(p.Status.ObservedReleaseHash).To(Equal(want))
		// Final config must match the last submitted spec, not an intermediate.
		Expect(cm.Data["benthos.yaml"]).To(Equal(`{"input":{"generate":{"count":3}}}`))
	})

	It("updates status without overwriting a concurrent spec edit", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 1))
		h.reconcile("pipe")
		h.completeRollout("pipe")
		h.reconcile("pipe")

		// A user edits the spec between the status read and the status write.
		// Simulate by mutating the stored object after the controller has
		// fetched it: the merge patch must only carry status fields.
		p := h.getPipeline("pipe")
		p.Spec.Config.Raw = []byte(`{"input":{"generate":{"count":42}}}`)
		Expect(h.recon.Update(context.Background(), p)).To(Succeed())

		// Now a stale status reconcile (carrying the old spec in memory) runs.
		h.startRollout("pipe", 0, 1)
		h.reconcile("pipe")

		final := h.getPipeline("pipe")
		Expect(final.Spec.Config.Raw).To(Equal([]byte(`{"input":{"generate":{"count":42}}}`)))
		Expect(final.Status.Phase).To(Equal(StatusUpdating))

		// The next status write with a fresh read (as the controller would do)
		// succeeds and reflects the user's spec hash, not the stale one.
		h.completeRollout("pipe")
		h.reconcile("pipe")
		want, err := resource.ReleaseHash(final.Spec)
		Expect(err).NotTo(HaveOccurred())
		Expect(h.getPipeline("pipe").Status.ObservedReleaseHash).To(Equal(want))
	})

	It("does not fail the reconcile loop when the status write hits a conflict", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 1))

		injection := apierrors.NewConflict(captainv1.GroupVersion.WithResource("pipelines").GroupResource(), "pipe", fmt.Errorf("simulated concurrent write"))
		h.recon.Client = interceptor.NewClient(h.recon.Client.(client.WithWatch), interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if injection != nil {
					err := injection
					injection = nil
					return err
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		})

		// h.reconcile asserts that Reconcile returns a nil error; a conflict
		// must therefore surface as a requeue, not a permanent failure.
		res := h.reconcile("pipe")
		Expect(res.Requeue).To(BeTrue())

		// The retried reconcile writes the status normally.
		h.completeRollout("pipe")
		h.reconcile("pipe")
		Expect(h.getPipeline("pipe").Status.Phase).To(Equal(StatusRunning))
	})

	It("treats a deleted pipeline as a no-op when writing status", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 1))

		h.recon.Client = interceptor.NewClient(h.recon.Client.(client.WithWatch), interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				return apierrors.NewNotFound(captainv1.GroupVersion.WithResource("pipelines").GroupResource(), obj.GetName())
			},
		})

		res := h.reconcile("pipe")
		Expect(res.Requeue).To(BeFalse())
		Expect(res.RequeueAfter).To(BeZero())
	})

	It("does not consider a maxSurge rollout complete while surplus replicas remain", func() {
		h := newFakeHarness()
		h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 2))
		h.reconcile("pipe")
		h.completeRollout("pipe")
		h.reconcile("pipe")

		h.updateSpec("pipe", func(s *captainv1.PipelineSpec) {
			s.Config.Raw = []byte(`{"input":{"generate":{"count":1}}}`)
		})
		h.reconcile("pipe")

		// Rolling update with maxSurge: 2 new + 1 old pod temporarily.
		d := h.getDeployment("pipe")
		h.resumed[keyFor(d)] = true
		now := metav1.NewTime(h.clock)
		d.Status = appsv1.DeploymentStatus{
			ObservedGeneration: d.Generation,
			Replicas:           3,
			UpdatedReplicas:    2,
			ReadyReplicas:      3,
			AvailableReplicas:  3,
			Conditions: []appsv1.DeploymentCondition{
				{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable"},
				{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated", LastUpdateTime: now},
			},
		}
		Expect(h.recon.Status().Update(context.Background(), d)).To(Succeed())

		h.reconcile("pipe")
		p := h.getPipeline("pipe")
		Expect(p.Status.Phase).To(Equal(StatusUpdating))
		Expect(p.Status.Ready).To(BeTrue())

		// Once the surplus pod terminates the release completes.
		h.completeRollout("pipe")
		h.reconcile("pipe")
		p = h.getPipeline("pipe")
		Expect(p.Status.Phase).To(Equal(StatusRunning))
		Expect(p.Status.Ready).To(BeTrue())
	})

	It("deletes the owned ConfigMap and Deployment when the Pipeline is deleted", func() {
		h := newFakeHarness()
		pipe := h.createPipeline("pipe", spec(`{"input":{"generate":{}}}`, 1))
		h.reconcile("pipe")
		h.completeRollout("pipe")
		h.reconcile("pipe")
		Expect(h.getPipeline("pipe").Finalizers).To(ContainElement(captainv1.PipelineFinalizer))

		// The fake client honours finalizers, mirroring a real API server.
		Expect(h.recon.Delete(context.Background(), h.getPipeline("pipe"))).To(Succeed())
		h.reconcile("pipe")

		Expect(apierrors.IsNotFound(h.recon.Get(context.Background(), types.NamespacedName{Name: "pipe", Namespace: testNamespace}, &captainv1.Pipeline{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(h.recon.Get(context.Background(), types.NamespacedName{Name: "pipe", Namespace: testNamespace}, &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(h.recon.Get(context.Background(), types.NamespacedName{Name: resource.ConfigMapName("pipe"), Namespace: testNamespace}, &corev1.ConfigMap{}))).To(BeTrue())
		_ = pipe
	})
})
