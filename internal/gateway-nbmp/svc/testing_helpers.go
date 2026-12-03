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
	"sort"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	"github.com/nagare-media/models.go/base"
	nbmpv2 "github.com/nagare-media/models.go/iso/nbmp/v2"
)

const (
	testNamespace   = "test-ns"
	testGPUResource = "nvidia.com/gpu"
	testOutputID    = "sink"
)

// testScheme builds a runtime.Scheme containing the engine API types and the built-in Kubernetes types, mirroring the
// scheme the gateway constructs in production.
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(enginev1.AddToScheme(scheme))
	return scheme
}

// newFakeClient builds a controller-runtime fake client backed by the given scheme with the given seed objects.
func newFakeClient(scheme *runtime.Scheme, objs ...client.Object) *failingClient {
	inner := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		Build()
	return newFailingClient(inner)
}

// newTestService builds a workflowService backed by a failing fake client and the production-like scheme.
func newTestService(c client.Client) *workflowService {
	cfg := &enginev1.GatewayNBMPWorkflowServiceConfig{
		Kubernetes: enginev1.GatewayNBMPWorkflowServiceKubernetesConfig{
			Namespace:       testNamespace,
			GPUResourceName: testGPUResource,
		},
	}
	return NewWorkflowService(cfg, c)
}

// buildWDD constructs a valid NBMP workflow description with one Task per given task ID. Every Task is a generic
// function connected to a workflow output, which is the smallest description the WDD-to-Tasks converter accepts.
func buildWDD(workflowID string, name string, taskIDs ...string) *nbmpv2.Workflow {
	wf := &nbmpv2.Workflow{
		General: nbmpv2.General{
			ID:          workflowID,
			Name:        name,
			Description: name + " description",
		},
		Output: nbmpv2.Output{
			MediaParameters: []nbmpv2.MediaParameter{{
				StreamID:         testOutputID,
				Name:             testOutputID,
				Protocol:         "dummy",
				Mode:             ptr.To(nbmpv2.PushMediaAccessMode),
				CachingServerURL: base.URI("dummy://" + testOutputID),
			}},
		},
	}

	for _, id := range taskIDs {
		instance := "instance-" + id
		wf.Processing.FunctionRestrictions = append(wf.Processing.FunctionRestrictions, nbmpv2.FunctionRestriction{
			Instance: instance,
			General: &nbmpv2.General{
				ID: "ClusterFunction/generic-noop",
			},
		})
		wf.Processing.ConnectionMap = append(wf.Processing.ConnectionMap, nbmpv2.ConnectionMapping{
			ConnectionID: id + "-" + testOutputID,
			From: nbmpv2.ConnectionMappingPort{
				ID:       id,
				Instance: instance,
				PortName: "out",
			},
			To: nbmpv2.ConnectionMappingPort{
				ID: testOutputID,
			},
		})
	}

	return wf
}

// taskNames returns the sorted names of the Tasks currently stored for a Workflow.
func taskNames(t *testing.T, s *workflowService, workflowID string) []string {
	t.Helper()
	tsks, err := s.listTasks(context.Background(), workflowID)
	if err != nil {
		t.Fatalf("listTasks failed: %v", err)
	}
	names := make([]string, 0, len(tsks))
	for _, task := range tsks {
		names = append(names, task.Name)
	}
	sort.Strings(names)
	return names
}

// nbmpWorkflowStub builds the minimal NBMP workflow description the service needs for delete/retrieve requests: only
// the general ID is populated, exactly like the HTTP layer does for DELETE and GET requests.
func nbmpWorkflowStub(workflowID string) *nbmpv2.Workflow {
	return &nbmpv2.Workflow{
		General: nbmpv2.General{ID: workflowID},
	}
}
