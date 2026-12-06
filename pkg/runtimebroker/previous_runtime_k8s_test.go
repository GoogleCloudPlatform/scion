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

package runtimebroker

// ptone/scion#7974: when runtimes.<k8s>.list_all_namespaces=true and an
// agent's namespace changes, start lists the old-namespace pod through the
// agent's own runtime, which previously bypassed stopInPreviousRuntime and
// left two pods for one agent. Restart already handles this case.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	k8sListAllAgent   = "test-agent-1"
	k8sListAllProject = "proj-k8s-list-all"
	k8sListAllOldNS   = "ns-old"
	k8sListAllNewNS   = "ns-new"
)

// k8sStartRecordingManager delegates List and StopTarget to a real
// agent.Manager backed by *runtime.KubernetesRuntime, while Start creates a
// pod in rt.DefaultNamespace on the fake clientset (mirroring KubernetesRuntime.Run's
// namespace placement without requiring pod exec/wait loops) and records
// whether the old-namespace pod was still present when Start ran.
type k8sStartRecordingManager struct {
	agent.Manager
	cs *k8sfake.Clientset
	rt *runtime.KubernetesRuntime

	mu                  sync.Mutex
	startCalls          int
	stopTargets         []runtime.RunRef
	oldPodExistsAtStart bool
}

func (m *k8sStartRecordingManager) StopTarget(ctx context.Context, ref runtime.RunRef) error {
	m.mu.Lock()
	m.stopTargets = append(m.stopTargets, ref)
	m.mu.Unlock()
	return m.Manager.StopTarget(ctx, ref)
}

func (m *k8sStartRecordingManager) Start(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
	_, err := m.cs.CoreV1().Pods(k8sListAllOldNS).Get(ctx, k8sListAllAgent, metav1.GetOptions{})
	oldExists := err == nil

	m.mu.Lock()
	m.startCalls++
	m.oldPodExistsAtStart = oldExists
	m.mu.Unlock()

	// Create the new pod in the runtime's target namespace if one does not
	// already exist there, mirroring KubernetesRuntime.Run's placement.
	targetNS := m.rt.DefaultNamespace
	if _, getErr := m.cs.CoreV1().Pods(targetNS).Get(ctx, opts.Name, metav1.GetOptions{}); k8serrors.IsNotFound(getErr) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      opts.Name,
				Namespace: targetNS,
				UID:       types.UID("uid-new-" + opts.Name),
				Labels: map[string]string{
					"scion.agent":              "true",
					"scion.name":               opts.Name,
					projectkeys.LabelProjectID: k8sListAllProject,
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		if _, cerr := m.cs.CoreV1().Pods(targetNS).Create(ctx, pod, metav1.CreateOptions{}); cerr != nil {
			return nil, cerr
		}
	}

	return &api.AgentInfo{
		ID:          opts.Name,
		Name:        opts.Name,
		ContainerID: opts.Name,
		Phase:       "running",
		Runtime:     m.rt.Name(),
		Kubernetes: &api.AgentK8sMetadata{
			Namespace: targetNS,
			PodName:   opts.Name,
		},
	}, nil
}

type k8sListAllFixture struct {
	srv        *Server
	cs         *k8sfake.Clientset
	rt         *runtime.KubernetesRuntime
	mgr        *k8sStartRecordingManager
	projectDir string
	logs       *bytes.Buffer
}

func newK8sListAllFixture(t *testing.T, listAll bool) *k8sListAllFixture {
	t.Helper()
	clearSCIONEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	projectDir := filepath.Join(home, ".scion", "projects", "proj", ".scion")
	if err := os.MkdirAll(filepath.Join(projectDir, "agents", k8sListAllAgent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteProjectID(projectDir, k8sListAllProject); err != nil {
		t.Fatal(err)
	}
	globalDotScion := filepath.Join(home, ".scion")
	globalSettings := "schema_version: \"1\"\n" +
		"active_profile: k8s\n" +
		"profiles:\n" +
		"    k8s:\n" +
		"        runtime: k8s\n" +
		"runtimes:\n" +
		"    k8s:\n" +
		"        type: kubernetes\n" +
		"        namespace: " + k8sListAllNewNS + "\n"
	if err := os.WriteFile(filepath.Join(globalDotScion, "settings.yaml"), []byte(globalSettings), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := "schema_version: \"1\"\n"
	if err := os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	agentHome := config.GetAgentHomePath(projectDir, k8sListAllAgent)
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatal(err)
	}
	info, _ := json.Marshal(api.AgentInfo{Name: k8sListAllAgent, HarnessConfig: "default"})
	if err := os.WriteFile(filepath.Join(agentHome, "agent-info.json"), info, 0o644); err != nil {
		t.Fatal(err)
	}

	cs := k8sfake.NewClientset()
	client := k8s.NewTestClient(fake.NewSimpleDynamicClient(k8sruntime.NewScheme()), cs)
	rt := runtime.NewKubernetesRuntime(client)
	rt.DefaultNamespace = k8sListAllNewNS
	rt.ListAllNamespaces = listAll

	mgr := &k8sStartRecordingManager{
		Manager: agent.NewManager(rt),
		cs:      cs,
		rt:      rt,
	}

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	srv.resolveAuxiliaryRuntime = withoutRecord(func(projectPath, agentName, profile string) runtime.Runtime {
		return rt
	})
	logs := &bytes.Buffer{}
	srv.agentLifecycleLog = slog.New(slog.NewJSONHandler(logs, nil))

	return &k8sListAllFixture{
		srv:        srv,
		cs:         cs,
		rt:         rt,
		mgr:        mgr,
		projectDir: projectDir,
		logs:       logs,
	}
}

func (f *k8sListAllFixture) createPod(t *testing.T, ns, name, projectID, runID string) {
	t.Helper()
	labels := map[string]string{
		"scion.agent":              "true",
		"scion.name":               name,
		projectkeys.LabelProjectID: projectID,
	}
	if runID != "" {
		labels[api.LabelRunID] = runID
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   ns,
			UID:         types.UID("uid-" + ns + "-" + name),
			Labels:      labels,
			Annotations: map[string]string{projectkeys.LabelProjectPath: f.projectDir},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if _, err := f.cs.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod %s/%s: %v", ns, name, err)
	}
}

func (f *k8sListAllFixture) podExists(t *testing.T, ns, name string) bool {
	t.Helper()
	_, err := f.cs.CoreV1().Pods(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil && !k8serrors.IsNotFound(err) {
		t.Fatalf("get pod %s/%s: %v", ns, name, err)
	}
	return err == nil
}

func (f *k8sListAllFixture) startAgent(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"projectPath":` + jsonString(t, f.projectDir) + `}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+k8sListAllAgent+"/start?projectId="+k8sListAllProject, strings.NewReader(body))
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	return w
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ptone/scion#7974: with list_all_namespaces=true and a namespace change,
// start stops the stale pod in the old namespace before starting the new pod,
// leaving exactly one pod in the new namespace, and never touches pods
// belonging to a different agent or different project in the old namespace.
func TestStartAgent_K8sListAllNamespaces_NamespaceChangeRemovesOldPodAndLeavesOthersUntouched(t *testing.T) {
	f := newK8sListAllFixture(t, true)
	f.createPod(t, k8sListAllOldNS, k8sListAllAgent, k8sListAllProject, "run-old-1")
	f.createPod(t, k8sListAllOldNS, "other-agent", k8sListAllProject, "run-other")
	f.createPod(t, "ns-other-proj", k8sListAllAgent, "proj-different", "run-foreign")

	w := f.startAgent(t)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body %s; want 202", w.Code, w.Body.String())
	}
	if f.podExists(t, k8sListAllOldNS, k8sListAllAgent) {
		t.Fatalf("stale pod %s/%s still exists after start", k8sListAllOldNS, k8sListAllAgent)
	}
	if !f.podExists(t, k8sListAllNewNS, k8sListAllAgent) {
		t.Fatalf("new pod %s/%s was not created", k8sListAllNewNS, k8sListAllAgent)
	}
	if !f.podExists(t, k8sListAllOldNS, "other-agent") {
		t.Fatalf("different agent pod %s/other-agent was deleted", k8sListAllOldNS)
	}
	if !f.podExists(t, "ns-other-proj", k8sListAllAgent) {
		t.Fatalf("other-project pod ns-other-proj/%s was deleted", k8sListAllAgent)
	}

	f.mgr.mu.Lock()
	startCalls := f.mgr.startCalls
	oldExistsAtStart := f.mgr.oldPodExistsAtStart
	stopTargets := append([]runtime.RunRef(nil), f.mgr.stopTargets...)
	f.mgr.mu.Unlock()

	if startCalls != 1 {
		t.Fatalf("Start calls = %d, want 1", startCalls)
	}
	if oldExistsAtStart {
		t.Fatal("old-namespace pod still existed when Start ran; want stop before Start")
	}
	if len(stopTargets) != 1 || stopTargets[0].ID != k8sListAllOldNS+"/"+k8sListAllAgent || stopTargets[0].RunID != "run-old-1" {
		t.Fatalf("StopTarget calls = %+v, want [{ID:%q RunID:%q}]", stopTargets, k8sListAllOldNS+"/"+k8sListAllAgent, "run-old-1")
	}
}

// Same namespace with list_all_namespaces=true: the running pod in the target
// namespace is NOT deleted by stopInPreviousRuntime.
func TestStartAgent_K8sListAllNamespaces_SameNamespaceDoesNotDeleteRunningPod(t *testing.T) {
	f := newK8sListAllFixture(t, true)
	f.createPod(t, k8sListAllNewNS, k8sListAllAgent, k8sListAllProject, "run-current")

	w := f.startAgent(t)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body %s; want 202", w.Code, w.Body.String())
	}
	if !f.podExists(t, k8sListAllNewNS, k8sListAllAgent) {
		t.Fatalf("running pod %s/%s in target namespace was deleted", k8sListAllNewNS, k8sListAllAgent)
	}

	f.mgr.mu.Lock()
	stopTargets := append([]runtime.RunRef(nil), f.mgr.stopTargets...)
	f.mgr.mu.Unlock()
	if len(stopTargets) != 0 {
		t.Fatalf("StopTarget calls = %+v, want none for same-namespace pod", stopTargets)
	}
}

// list_all_namespaces=false behaves exactly as before: own runtime only lists
// DefaultNamespace, so a pod in another namespace is not seen via own runtime.
func TestStartAgent_K8sListAllNamespacesFalse_Unchanged(t *testing.T) {
	f := newK8sListAllFixture(t, false)
	f.createPod(t, k8sListAllOldNS, k8sListAllAgent, k8sListAllProject, "run-old-1")

	w := f.startAgent(t)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body %s; want 202", w.Code, w.Body.String())
	}
	if !f.podExists(t, k8sListAllOldNS, k8sListAllAgent) {
		t.Fatalf("with list_all_namespaces=false, own runtime should not have deleted %s/%s", k8sListAllOldNS, k8sListAllAgent)
	}
	f.mgr.mu.Lock()
	stopTargets := append([]runtime.RunRef(nil), f.mgr.stopTargets...)
	f.mgr.mu.Unlock()
	if len(stopTargets) != 0 {
		t.Fatalf("StopTarget calls = %+v, want none when list_all_namespaces=false", stopTargets)
	}
}

// When stopping the old-namespace pod fails (generic API error or RBAC
// Forbidden), start is refused with 409 naming the agent and previous
// namespace (never leaking raw runtime errors) and does not start a second pod.
func TestStartAgent_K8sListAllNamespaces_StopFailsRefused(t *testing.T) {
	cases := []struct {
		name      string
		deleteErr error
		secret    string
	}{
		{
			name:      "generic_api_error",
			deleteErr: errors.New("apiserver refused: secret-cluster-host:6443"),
			secret:    "secret-cluster-host",
		},
		{
			name:      "forbidden",
			deleteErr: k8serrors.NewForbidden(corev1.Resource("pods"), k8sListAllAgent, errors.New("user system:serviceaccount:secret-sa cannot delete resource pods")),
			secret:    "secret-sa",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newK8sListAllFixture(t, true)
			f.createPod(t, k8sListAllOldNS, k8sListAllAgent, k8sListAllProject, "")
			f.cs.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
				return true, nil, tc.deleteErr
			})

			w := f.startAgent(t)
			if w.Code != http.StatusConflict {
				t.Fatalf("start status = %d, body %s; want 409", w.Code, w.Body.String())
			}
			body := w.Body.String()
			if !strings.Contains(body, k8sListAllAgent) || !strings.Contains(body, k8sListAllOldNS) {
				t.Errorf("409 body %s does not name agent and previous namespace", body)
			}
			if strings.Contains(body, tc.secret) {
				t.Errorf("409 body %s leaks raw runtime error", body)
			}
			f.mgr.mu.Lock()
			startCalls := f.mgr.startCalls
			f.mgr.mu.Unlock()
			if startCalls != 0 {
				t.Fatalf("Start calls = %d, want 0 when old-namespace stop fails", startCalls)
			}
		})
	}
}

// When deleting the old-namespace pod returns NotFound (the pod or namespace
// vanished between List and Delete), start proceeds normally.
func TestStartAgent_K8sListAllNamespaces_StopNotFoundProceeds(t *testing.T) {
	f := newK8sListAllFixture(t, true)
	f.createPod(t, k8sListAllOldNS, k8sListAllAgent, k8sListAllProject, "run-old-1")
	f.cs.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, k8serrors.NewNotFound(corev1.Resource("pods"), k8sListAllAgent)
	})

	w := f.startAgent(t)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start status = %d, body %s; want 202", w.Code, w.Body.String())
	}
	if !f.podExists(t, k8sListAllNewNS, k8sListAllAgent) {
		t.Fatalf("new pod %s/%s was not created", k8sListAllNewNS, k8sListAllAgent)
	}
	f.mgr.mu.Lock()
	startCalls := f.mgr.startCalls
	stopTargets := append([]runtime.RunRef(nil), f.mgr.stopTargets...)
	f.mgr.mu.Unlock()
	if startCalls != 1 {
		t.Fatalf("Start calls = %d, want 1", startCalls)
	}
	if len(stopTargets) != 1 || stopTargets[0].ID != k8sListAllOldNS+"/"+k8sListAllAgent || stopTargets[0].RunID != "run-old-1" {
		t.Fatalf("StopTarget calls = %+v, want [{ID:%q RunID:%q}]", stopTargets, k8sListAllOldNS+"/"+k8sListAllAgent, "run-old-1")
	}
}

// When multiple pods of the agent exist across namespaces, start refuses with
// 409 without deleting either pod or starting another.
func TestStartAgent_K8sListAllNamespaces_AmbiguousPodsRefused(t *testing.T) {
	f := newK8sListAllFixture(t, true)
	f.createPod(t, k8sListAllOldNS, k8sListAllAgent, k8sListAllProject, "run-1")
	f.createPod(t, "ns-older", k8sListAllAgent, k8sListAllProject, "run-2")

	w := f.startAgent(t)
	if w.Code != http.StatusConflict {
		t.Fatalf("start status = %d, body %s; want 409", w.Code, w.Body.String())
	}
	if !f.podExists(t, k8sListAllOldNS, k8sListAllAgent) || !f.podExists(t, "ns-older", k8sListAllAgent) {
		t.Fatal("ambiguous start deleted a pod; want neither deleted")
	}
	f.mgr.mu.Lock()
	startCalls := f.mgr.startCalls
	stopTargets := append([]runtime.RunRef(nil), f.mgr.stopTargets...)
	f.mgr.mu.Unlock()
	if startCalls != 0 || len(stopTargets) != 0 {
		t.Fatalf("Start calls = %d, StopTarget calls = %d; want 0, 0", startCalls, len(stopTargets))
	}
}
