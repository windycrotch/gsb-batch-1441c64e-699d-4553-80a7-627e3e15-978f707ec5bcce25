package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	captainv1 "github.com/benthosdev/benthos-captain/api/v1alpha1"
	"github.com/benthosdev/benthos-captain/internal/controller"
	"github.com/benthosdev/benthos-captain/internal/pkg/resource"
)

// This program is a self-contained, runnable demonstration of the release
// lifecycle. It boots an envtest control plane (kube-apiserver + etcd), runs
// the real PipelineReconciler, and drives a Pipeline through:
//
//  1. initial provisioning and a successful rollout (Provisioning -> Running),
//  2. a configuration change (Running -> Updating -> Running),
//  3. a failed rollout (Updating -> Deployment failed with Ready=false),
//  4. rapid successive changes (the final config wins),
//  5. deletion (owned ConfigMap and Deployment are reclaimed).
//
// envtest does not include the Deployment controller, so the program publishes
// Deployment status the way that controller would, which makes the whole flow
// fast and deterministic.
//
// Usage:
//
//	KUBEBUILDER_ASSETS=/path/to/kubebuilder/bin go run ./hack/release-demo
//
// Run `make envtest` and `bin/setup-envtest use 1.27.1 -p path` to download the
// binaries if they are not installed yet.
func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "\nDEMO FAILED: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("\nAll release lifecycle scenarios completed successfully.")
}

func run() error {
	ctx := context.Background()

	fmt.Println("Starting envtest control plane...")
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		return fmt.Errorf("start envtest: %w", err)
	}
	defer func() {
		_ = env.Stop()
	}()

	if err := captainv1.AddToScheme(scheme.Scheme); err != nil {
		return err
	}
	cli, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return err
	}

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	if err := cli.Create(ctx, ns); err != nil {
		return err
	}

	reconciler := &controller.PipelineReconciler{
		Client:         cli,
		Scheme:         scheme.Scheme,
		RolloutTimeout: 2 * time.Minute,
	}

	reconcile := func(name string) error {
		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: name, Namespace: ns.Name},
		})
		return err
	}

	show := func(label, name string) error {
		p := &captainv1.Pipeline{}
		if err := cli.Get(ctx, types.NamespacedName{Name: name, Namespace: ns.Name}, p); err != nil {
			return err
		}
		fmt.Printf("%-28s READY=%-5t PHASE=%-18s AVAILABLE=%d MESSAGE=%q\n",
			label, p.Status.Ready, p.Status.Phase, p.Status.AvailableReplicas, p.Status.Message)
		return nil
	}

	pipeline := &captainv1.Pipeline{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-pipeline", Namespace: ns.Name},
		Spec: captainv1.PipelineSpec{
			Replicas: 2,
			Config:   &apiextensionsv1.JSON{Raw: []byte(`{"input":{"generate":{}}}`)},
		},
	}
	if err := cli.Create(ctx, pipeline); err != nil {
		return err
	}

	fmt.Println("\n[1] Initial release")
	if err := reconcile(pipeline.Name); err != nil {
		return err
	}
	if err := show("  after first reconcile", pipeline.Name); err != nil {
		return err
	}
	if err := publishStatus(ctx, cli, pipeline.Name, 2, 2, true); err != nil {
		return err
	}
	if err := reconcile(pipeline.Name); err != nil {
		return err
	}
	if err := show("  after rollout", pipeline.Name); err != nil {
		return err
	}

	fmt.Println("\n[2] Configuration change (Running -> Updating -> Running)")
	if err := updateConfig(ctx, cli, pipeline.Name, `{"input":{"generate":{"count":5}}}`); err != nil {
		return err
	}
	if err := reconcile(pipeline.Name); err != nil {
		return err
	}
	if err := show("  mid-rollout", pipeline.Name); err != nil {
		return err
	}
	if err := publishStatus(ctx, cli, pipeline.Name, 2, 2, true); err != nil {
		return err
	}
	if err := reconcile(pipeline.Name); err != nil {
		return err
	}
	if err := show("  after rollout", pipeline.Name); err != nil {
		return err
	}

	fmt.Println("\n[3] Failed release (Updating -> Deployment failed)")
	reconciler.RolloutTimeout = time.Nanosecond // fail immediately for the demo
	if err := updateConfig(ctx, cli, pipeline.Name, `{"input":{"generate":{"count":-1}}}`); err != nil {
		return err
	}
	if err := reconcile(pipeline.Name); err != nil {
		return err
	}
	if err := publishStatus(ctx, cli, pipeline.Name, 0, 0, false); err != nil {
		return err
	}
	if err := reconcile(pipeline.Name); err != nil {
		return err
	}
	if err := show("  broken release", pipeline.Name); err != nil {
		return err
	}
	reconciler.RolloutTimeout = 2 * time.Minute

	fmt.Println("\n[4] Rapid successive changes (last one wins)")
	reconciler.RolloutTimeout = time.Nanosecond
	for i, config := range []string{
		`{"input":{"generate":{"count":1}}}`,
		`{"input":{"generate":{"count":2}}}`,
		`{"input":{"generate":{"count":3}}}`,
	} {
		if err := updateConfig(ctx, cli, pipeline.Name, config); err != nil {
			return err
		}
		if i < 2 {
			if err := reconcile(pipeline.Name); err != nil {
				return err
			}
		}
	}
	reconciler.RolloutTimeout = 2 * time.Minute
	if err := reconcile(pipeline.Name); err != nil {
		return err
	}

	cm := &corev1.ConfigMap{}
	if err := cli.Get(ctx, types.NamespacedName{Name: resource.ConfigMapName(pipeline.Name), Namespace: ns.Name}, cm); err != nil {
		return err
	}
	fmt.Printf("  final ConfigMap benthos.yaml: %s\n", cm.Data["benthos.yaml"])
	dp := &appsv1.Deployment{}
	if err := cli.Get(ctx, types.NamespacedName{Name: pipeline.Name, Namespace: ns.Name}, dp); err != nil {
		return err
	}
	// Re-read the Pipeline: the local object above is stale after the updates.
	current := &captainv1.Pipeline{}
	if err := cli.Get(ctx, types.NamespacedName{Name: pipeline.Name, Namespace: ns.Name}, current); err != nil {
		return err
	}
	want, err := resource.ReleaseHash(current.Spec)
	if err != nil {
		return err
	}
	gotHash := dp.Spec.Template.Annotations[resource.ReleaseHashAnnotation]
	fmt.Printf("  deployment release hash matches final spec: %t\n", gotHash == want)
	if gotHash != want {
		return fmt.Errorf("deployment did not converge on the final spec: got %s want %s", gotHash, want)
	}

	fmt.Println("\n[5] Deletion reclaims owned resources")
	if err := cli.Delete(ctx, pipeline); err != nil {
		return err
	}
	for i := 0; i < 5; i++ {
		if err := reconcile(pipeline.Name); err != nil {
			return err
		}
		gone, err := allGone(ctx, cli, pipeline.Name)
		if err != nil {
			return err
		}
		if gone {
			break
		}
	}
	gone, err := allGone(ctx, cli, pipeline.Name)
	if err != nil {
		return err
	}
	fmt.Printf("  Pipeline, ConfigMap and Deployment removed: %t\n", gone)
	if !gone {
		return fmt.Errorf("owned resources were not reclaimed")
	}
	return nil
}

func updateConfig(ctx context.Context, cli client.Client, name, config string) error {
	p := &captainv1.Pipeline{}
	if err := cli.Get(ctx, types.NamespacedName{Name: name, Namespace: "demo"}, p); err != nil {
		return err
	}
	p.Spec.Config.Raw = []byte(config)
	return cli.Update(ctx, p)
}

// publishStatus mimics the Deployment controller publishing rollout progress.
func publishStatus(ctx context.Context, cli client.Client, name string, updated, available int32, complete bool) error {
	dp := &appsv1.Deployment{}
	if err := cli.Get(ctx, types.NamespacedName{Name: name, Namespace: "demo"}, dp); err != nil {
		return err
	}
	desired := *dp.Spec.Replicas
	now := metav1.Now()
	status := appsv1.DeploymentStatus{
		ObservedGeneration: dp.Generation,
		Replicas:           desired,
		UpdatedReplicas:    updated,
		ReadyReplicas:      available,
		AvailableReplicas:  available,
		Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated", LastUpdateTime: now},
		},
	}
	if complete {
		status.UpdatedReplicas = desired
		status.ReadyReplicas = desired
		status.AvailableReplicas = desired
		status.Conditions = append(status.Conditions, appsv1.DeploymentCondition{
			Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable", LastUpdateTime: now,
		})
	}
	dp.Status = status
	return cli.Status().Update(ctx, dp)
}

func allGone(ctx context.Context, cli client.Client, name string) (bool, error) {
	p := &captainv1.Pipeline{}
	if err := cli.Get(ctx, types.NamespacedName{Name: name, Namespace: "demo"}, p); err != nil && !isNotFound(err) {
		return false, err
	} else if err == nil {
		return false, nil
	}
	dp := &appsv1.Deployment{}
	if err := cli.Get(ctx, types.NamespacedName{Name: name, Namespace: "demo"}, dp); err != nil && !isNotFound(err) {
		return false, err
	} else if err == nil {
		return false, nil
	}
	cm := &corev1.ConfigMap{}
	if err := cli.Get(ctx, types.NamespacedName{Name: resource.ConfigMapName(name), Namespace: "demo"}, cm); err != nil && !isNotFound(err) {
		return false, err
	} else if err == nil {
		return false, nil
	}
	return true, nil
}

func isNotFound(err error) bool {
	return err != nil && (client.IgnoreNotFound(err) == nil)
}
