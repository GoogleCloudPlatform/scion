// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

// TestConduitTransport_SelectedFromRuntimeList_DockerAndKubernetes verifies the
// regression in ptone/scion#10126: DockerRuntime.List and KubernetesRuntime.List
// must populate AgentInfo.ID from the agent_id label so usesConduitTransport
// selects conduit delivery instead of silently falling back to exec.
func TestConduitTransport_SelectedFromRuntimeList_DockerAndKubernetes(t *testing.T) {
	t.Run("docker", func(t *testing.T) {
		const agentUUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

		tmpDir := t.TempDir()
		mockDocker := filepath.Join(tmpDir, "mock-docker")
		script := `#!/bin/sh
if [ "$1" = "ps" ]; then
  echo '{"ID":"ctr-docker-1","Names":"proj--worker","Status":"Up 5 minutes","Image":"scion:latest","Labels":"scion.agent=true,scion.name=worker,agent_id=` + agentUUID + `,` + LabelConduitDeliver + `=true","ScionAgent":"true","ScionName":"worker","AgentID":"` + agentUUID + `"}'
  exit 0
fi
echo "unexpected docker command: $*" >&2
exit 1
`
		if err := os.WriteFile(mockDocker, []byte(script), 0755); err != nil {
			t.Fatalf("write mock docker: %v", err)
		}

		rt := &runtime.DockerRuntime{Command: mockDocker}
		agents, err := rt.List(context.Background(), nil)
		if err != nil {
			t.Fatalf("DockerRuntime.List: %v", err)
		}
		if len(agents) != 1 {
			t.Fatalf("expected 1 listed agent, got %d", len(agents))
		}

		del := &fakeDeliverer{answers: []fakeAnswer{answer(http.StatusOK, "delivered")}}
		mgr := &AgentManager{
			Runtime:    rt,
			newHarness: func(string) api.Harness { return &deliveryTestHarness{spec: shippedSpec} },
		}
		mgr.SetConduitDeliverer(del)

		if !mgr.usesConduitTransport(&agents[0]) {
			t.Fatalf("usesConduitTransport(docker listed agent) = false, want true (ID=%q, Labels=%v)", agents[0].ID, agents[0].Labels)
		}
		if agents[0].ID != agentUUID {
			t.Fatalf("listed docker agent ID = %q, want %q", agents[0].ID, agentUUID)
		}

		// Also verify end-to-end delivery takes conduit rather than calling docker exec.
		if err := mgr.deliver(context.Background(), deliveryRequest{agentID: "worker", message: "hello", messageIDs: []string{"m-1"}}); err != nil {
			t.Fatalf("deliver over conduit failed: %v", err)
		}
		if del.calls() != 1 {
			t.Fatalf("conduit deliverer calls = %d, want 1", del.calls())
		}
	})

	t.Run("kubernetes", func(t *testing.T) {
		const agentUUID = "ffffffff-1111-2222-3333-444444444444"

		clientset := k8sfake.NewClientset()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "proj--worker",
				Namespace: "default",
				UID:       "pod-uid-conduit",
				Labels: map[string]string{
					"scion.agent":       "true",
					"scion.name":        "worker",
					api.LabelAgentID:    agentUUID,
					LabelConduitDeliver: "true",
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "agent", Image: "scion:latest"}},
			},
		}
		if _, err := clientset.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create pod: %v", err)
		}

		fc := fake.NewSimpleDynamicClient(k8sruntime.NewScheme())
		rt := runtime.NewKubernetesRuntime(k8s.NewTestClient(fc, clientset))

		agents, err := rt.List(context.Background(), nil)
		if err != nil {
			t.Fatalf("KubernetesRuntime.List: %v", err)
		}
		if len(agents) != 1 {
			t.Fatalf("expected 1 listed agent, got %d", len(agents))
		}

		del := &fakeDeliverer{answers: []fakeAnswer{answer(http.StatusOK, "delivered")}}
		mgr := &AgentManager{
			Runtime:    rt,
			newHarness: func(string) api.Harness { return &deliveryTestHarness{spec: shippedSpec} },
		}
		mgr.SetConduitDeliverer(del)

		if !mgr.usesConduitTransport(&agents[0]) {
			t.Fatalf("usesConduitTransport(k8s listed agent) = false, want true (ID=%q, Labels=%v)", agents[0].ID, agents[0].Labels)
		}
		if agents[0].ID != agentUUID {
			t.Fatalf("listed k8s agent ID = %q, want %q", agents[0].ID, agentUUID)
		}

		// Also verify end-to-end delivery takes conduit rather than calling k8s exec
		// (the fake clientset has no exec RESTClient, so exec fallback would fail).
		if err := mgr.deliver(context.Background(), deliveryRequest{agentID: "worker", message: "hello", messageIDs: []string{"m-2"}}); err != nil {
			t.Fatalf("deliver over conduit failed: %v", err)
		}
		if del.calls() != 1 {
			t.Fatalf("conduit deliverer calls = %d, want 1", del.calls())
		}
	})
}
