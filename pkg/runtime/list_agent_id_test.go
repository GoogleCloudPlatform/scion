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

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestDockerRuntime_List_PopulatesAgentID(t *testing.T) {
	const wantID = "11111111-2222-3333-4444-555555555555"

	tmpDir := t.TempDir()
	mockDocker := filepath.Join(tmpDir, "mock-docker")
	script := `#!/bin/sh
echo '{"ID":"ctr-with-id","Names":"proj--worker","Status":"Up 5 minutes","Image":"scion:latest","Labels":"scion.agent=true,scion.name=worker,agent_id=spoofed-id","ScionAgent":"true","ScionName":"worker","AgentID":"` + wantID + `"}'
echo '{"ID":"ctr-no-id","Names":"proj--legacy","Status":"Up 5 minutes","Image":"scion:latest","Labels":"scion.agent=true,scion.name=legacy","ScionAgent":"true","ScionName":"legacy","AgentID":""}'
`
	if err := os.WriteFile(mockDocker, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write mock docker: %v", err)
	}

	rt := &DockerRuntime{Command: mockDocker}
	agents, err := rt.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("expected 2 agents, got %d", len(agents))
	}

	byContainer := map[string]api.AgentInfo{}
	for _, a := range agents {
		byContainer[a.ContainerID] = a
	}

	if got := byContainer["ctr-with-id"].ID; got != wantID {
		t.Errorf("ctr-with-id ID = %q, want %q", got, wantID)
	}
	if got := byContainer["ctr-no-id"].ID; got != "" {
		t.Errorf("ctr-no-id ID = %q, want empty", got)
	}
}

func TestKubernetesRuntime_List_PopulatesAgentID(t *testing.T) {
	const wantID = "22222222-3333-4444-5555-666666666666"

	clientset := k8sfake.NewClientset()
	pods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "proj--worker",
				Namespace: "default",
				UID:       "pod-uid-1",
				Labels: map[string]string{
					"scion.name":     "worker",
					api.LabelAgentID: wantID,
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: agentContainerName, Image: "scion:latest"}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "proj--legacy",
				Namespace: "default",
				UID:       "pod-uid-2",
				Labels: map[string]string{
					"scion.name": "legacy",
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: agentContainerName, Image: "scion:latest"}},
			},
		},
	}
	for _, pod := range pods {
		if _, err := clientset.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create pod %s: %v", pod.Name, err)
		}
	}

	fc := fake.NewSimpleDynamicClient(k8sruntime.NewScheme())
	rt := NewKubernetesRuntime(k8s.NewTestClient(fc, clientset))

	agents, err := rt.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("expected 2 agents, got %d", len(agents))
	}

	byContainer := map[string]api.AgentInfo{}
	for _, a := range agents {
		byContainer[a.ContainerID] = a
	}

	if got := byContainer["proj--worker"].ID; got != wantID {
		t.Errorf("proj--worker ID = %q, want %q", got, wantID)
	}
	if got := byContainer["proj--legacy"].ID; got != "" {
		t.Errorf("proj--legacy ID = %q, want empty", got)
	}
}

func TestPodmanRuntime_List_PopulatesAgentID(t *testing.T) {
	const wantID = "33333333-4444-5555-6666-777777777777"

	tmpDir := t.TempDir()
	mockPodman := filepath.Join(tmpDir, "mock-podman")
	jsonOutput := `[{"Id":"podman-ctr-1","Names":["proj--worker"],"Status":"Up 2 hours","Image":"scion:latest","Labels":{"scion.name":"worker","agent_id":"` + wantID + `"}}]`
	script := "#!/bin/sh\necho '" + jsonOutput + "'\n"
	if err := os.WriteFile(mockPodman, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write mock podman: %v", err)
	}

	rt := &PodmanRuntime{Command: mockPodman}
	agents, err := rt.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	if got := agents[0].ID; got != wantID {
		t.Errorf("ID = %q, want %q", got, wantID)
	}
}

func TestAppleContainerRuntime_List_PopulatesAgentID(t *testing.T) {
	const wantID = "44444444-5555-6666-7777-888888888888"

	tmpDir := t.TempDir()
	mockContainer := filepath.Join(tmpDir, "mock-container")
	jsonOutput := `[{"status":"running","configuration":{"id":"apple-ctr-1","labels":{"scion.name":"worker","agent_id":"` + wantID + `"},"image":{"reference":"scion:latest"}}}]`
	script := "#!/bin/sh\necho '" + jsonOutput + "'\n"
	if err := os.WriteFile(mockContainer, []byte(script), 0755); err != nil {
		t.Fatalf("failed to write mock container: %v", err)
	}

	rt := &AppleContainerRuntime{Command: mockContainer}
	agents, err := rt.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	if got := agents[0].ID; got != wantID {
		t.Errorf("ID = %q, want %q", got, wantID)
	}
}

func TestCloudRunSandboxRuntime_List_PopulatesAgentID(t *testing.T) {
	const wantID = "55555555-6666-7777-8888-999999999999"

	stateFile := filepath.Join(t.TempDir(), "state.json")
	rt := &CloudRunSandboxRuntime{
		bin:          "/nonexistent",
		state:        newSandboxStateStore(stateFile),
		rootDir:      t.TempDir(),
		watchCancels: make(map[string]context.CancelFunc),
	}
	rt.state.add(&sandboxStateEntry{
		SandboxName: "sb-1",
		AgentID:     "proj--worker",
		Project:     "proj",
		ProjectID:   "proj-1",
		Labels: map[string]string{
			"scion.name":     "worker",
			api.LabelAgentID: wantID,
		},
	})

	agents, err := rt.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	if got := agents[0].ID; got != wantID {
		t.Errorf("ID = %q, want %q", got, wantID)
	}
}

func TestSubstrateRuntime_List_PopulatesAgentID(t *testing.T) {
	const wantID = "66666666-7777-8888-9999-aaaaaaaaaaaa"

	rec := &callRecorder{}
	rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
	defer closeServer()

	substrateAgentStateMu.Lock()
	substrateAgentRecords["uid-id-test"] = &substrateAgentRecord{
		Labels: map[string]string{
			"scion.name":     "worker",
			api.LabelAgentID: wantID,
		},
		Project: "proj-a",
	}
	substrateAgentStateMu.Unlock()

	fc.listActors = func(*ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
		return &ateapipb.ListActorsResponse{
			Actors: []*ateapipb.Actor{
				{
					Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-proj", Name: "proj--worker", Uid: "uid-id-test"},
					Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
				},
			},
		}, nil
	}

	agents, err := rt.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}
	if got := agents[0].ID; got != wantID {
		t.Errorf("ID = %q, want %q", got, wantID)
	}
}
