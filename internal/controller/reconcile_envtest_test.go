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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"

	ctrl "sigs.k8s.io/controller-runtime"

	captainv1 "github.com/benthosdev/benthos-captain/api/v1alpha1"
	"github.com/benthosdev/benthos-captain/internal/pkg/resource"
)

// These specs exercise the reconciler against a real API server (envtest),
// which supplies real Deployment generation accounting, status subresources,
// owner references and finalizer semantics. The Deployment controller is not
// part of the control plane, so rollout status is published the same way the
// Deployment controller would publish it.

var _ = Describe("Pipeline release lifecycle against a real API server", Serial, func() {
	var (
		ctx        context.Context
		reconciler *PipelineReconciler
		ns         *corev1.Namespace
	)

	BeforeEach(func() {
		ctx = context.Background()
		reconciler = &PipelineReconciler{
			Client:         k8sClient,
			Scheme:         scheme.Scheme,
			RolloutTimeout: 2 * time.Minute,
		}

		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "captain-test-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, ns)).To(Succeed())
	})

	createPipeline := func(name, config string, replicas int32) *captainv1.Pipeline {
		p := &captainv1.Pipeline{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: captainv1.PipelineSpec{
				Replicas: replicas,
				Config:   &apiextensionsv1.JSON{Raw: []byte(config)},
			},
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		return p
	}

	reconcile := func(name string) {
		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: name, Namespace: ns.Name},
		})
		Expect(err).NotTo(HaveOccurred())
	}

	getPipeline := func(name string) *captainv1.Pipeline {
		p := &captainv1.Pipeline{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns.Name}, p)
		}).Should(Succeed())
		return p
	}

	publishRolloutStatus := func(name string, updated, available int32, complete bool) {
		d := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns.Name}, d)).To(Succeed())
		desired := *d.Spec.Replicas
		now := metav1.Now()
		status := appsv1.DeploymentStatus{
			ObservedGeneration: d.Generation,
			Replicas:           desired,
			UpdatedReplicas:    updated,
			ReadyReplicas:      available,
			AvailableReplicas:  available,
			Conditions: []appsv1.DeploymentCondition{
				{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated", LastUpdateTime: now},
			},
		}
		if complete {
			status.ReadyReplicas = desired
			status.AvailableReplicas = desired
			status.UpdatedReplicas = desired
			status.Conditions = append(status.Conditions, appsv1.DeploymentCondition{
				Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable", LastUpdateTime: now,
			})
		}
		d.Status = status
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
	}

	It("publishes Running when the release is fully available", func() {
		createPipeline("publish", `{"input":{"generate":{}}}`, 1)

		reconcile("publish")
		p := getPipeline("publish")
		Expect(p.Status.Phase).To(Equal(StatusProvisioning))
		Expect(p.Status.Ready).To(BeFalse())

		publishRolloutStatus("publish", 1, 1, true)
		reconcile("publish")
		p = getPipeline("publish")
		Expect(p.Status.Phase).To(Equal(StatusRunning))
		Expect(p.Status.Ready).To(BeTrue())
		Expect(p.Status.AvailableReplicas).To(Equal(int32(1)))

		// The status must be persisted through the status subresource, so a
		// spec update is preserved by the API server.
		p.Spec.Replicas = 2
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		fresh := getPipeline("publish")
		Expect(fresh.Spec.Replicas).To(Equal(int32(2)))
		Expect(fresh.Status.Phase).To(Equal(StatusRunning))
	})

	It("enters Updating on a config change and converges to Running", func() {
		createPipeline("update", `{"input":{"generate":{"count":1}}}`, 1)
		reconcile("update")
		publishRolloutStatus("update", 1, 1, true)
		reconcile("update")
		Expect(getPipeline("update").Status.Phase).To(Equal(StatusRunning))

		// Git the new config, which really bumps the Deployment generation.
		p := getPipeline("update")
		p.Spec.Config.Raw = []byte(`{"input":{"generate":{"count":2}}}`)
		Expect(k8sClient.Update(ctx, p)).To(Succeed())

		reconcile("update")
		// The fake Deployment controller has not published status for the new
		// generation yet; the release must be reported as in progress.
		Expect(getPipeline("update").Status.Phase).To(Equal(StatusUpdating))
		Expect(getPipeline("update").Status.Ready).To(BeTrue())

		publishRolloutStatus("update", 1, 1, true)
		reconcile("update")
		got := getPipeline("update")
		Expect(got.Status.Phase).To(Equal(StatusRunning))
		Expect(got.Status.Ready).To(BeTrue())
		Expect(got.Status.ObservedReleaseHash).To(Equal(mustHash(got.Spec)))

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resource.ConfigMapName("update"), Namespace: ns.Name}, cm)).To(Succeed())
		Expect(cm.Data["benthos.yaml"]).To(Equal(`{"input":{"generate":{"count":2}}}`))
	})

	It("reports a failure when the new release never becomes available", func() {
		createPipeline("broken", `{"input":{"generate":{}}}`, 2)
		reconcile("broken")
		publishRolloutStatus("broken", 2, 2, true)
		reconcile("broken")

		p := getPipeline("broken")
		p.Spec.Config.Raw = []byte(`{"input":{"generate":{"count":1}}}`)
		Expect(k8sClient.Update(ctx, p)).To(Succeed())

		// Fast-forward past the deadline with a timeout that is already
		// exceeded, mirroring a rollout that never finishes.
		reconciler.RolloutTimeout = time.Nanosecond
		reconcile("broken")
		publishRolloutStatus("broken", 0, 0, false)
		reconcile("broken")

		got := getPipeline("broken")
		Expect(got.Status.Phase).To(Equal(StatusFailed))
		Expect(got.Status.Ready).To(BeFalse())
	})

	It("converges on the final config after rapid successive changes", func() {
		createPipeline("rapid", `{"input":{"generate":{"count":0}}}`, 1)
		reconcile("rapid")
		publishRolloutStatus("rapid", 1, 1, true)
		reconcile("rapid")

		for _, count := range []string{"1", "2", "3"} {
			p := getPipeline("rapid")
			p.Spec.Config.Raw = []byte(fmt.Sprintf(`{"input":{"generate":{"count":%s}}}`, count))
			Expect(k8sClient.Update(ctx, p)).To(Succeed())
			reconcile("rapid") // an intermediate reconcile must not win
		}

		dp := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "rapid", Namespace: ns.Name}, dp)).To(Succeed())
		last := captainv1.PipelineSpec{Replicas: 1, Config: &apiextensionsv1.JSON{Raw: []byte(`{"input":{"generate":{"count":3}}}`)}}
		Expect(dp.Spec.Template.Annotations[resource.ReleaseHashAnnotation]).To(Equal(mustHash(last)))

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resource.ConfigMapName("rapid"), Namespace: ns.Name}, cm)).To(Succeed())
		Expect(cm.Data["benthos.yaml"]).To(Equal(`{"input":{"generate":{"count":3}}}`))

		publishRolloutStatus("rapid", 1, 1, true)
		reconcile("rapid")
		Expect(getPipeline("rapid").Status.Phase).To(Equal(StatusRunning))
	})

	It("garbage collects owned resources on deletion", func() {
		createPipeline("delete", `{"input":{"generate":{}}}`, 1)
		reconcile("delete")
		publishRolloutStatus("delete", 1, 1, true)
		reconcile("delete")

		// Owner references must be present so the API server's garbage
		// collector would also reclaim the resources.
		dp := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "delete", Namespace: ns.Name}, dp)).To(Succeed())
		owner := metav1.GetControllerOf(dp)
		Expect(owner).NotTo(BeNil())
		Expect(owner.Name).To(Equal("delete"))

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resource.ConfigMapName("delete"), Namespace: ns.Name}, cm)).To(Succeed())
		owner = metav1.GetControllerOf(cm)
		Expect(owner).NotTo(BeNil())
		Expect(owner.Name).To(Equal("delete"))

		Expect(k8sClient.Delete(ctx, getPipeline("delete"))).To(Succeed())

		// The finalizer keeps the object alive until the reconciler runs and
		// removes both owned resources and the finalizer.
		Eventually(func() bool {
			_, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: "delete", Namespace: ns.Name},
			})
			Expect(err).NotTo(HaveOccurred())
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "delete", Namespace: ns.Name}, &captainv1.Pipeline{}))
		}, time.Second*10).Should(BeTrue())

		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "delete", Namespace: ns.Name}, &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: resource.ConfigMapName("delete"), Namespace: ns.Name}, &corev1.ConfigMap{}))).To(BeTrue())
	})
})

func mustHash(spec captainv1.PipelineSpec) string {
	h, err := resource.ReleaseHash(spec)
	Expect(err).NotTo(HaveOccurred())
	return h
}
