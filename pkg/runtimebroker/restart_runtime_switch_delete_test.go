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

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// switchTestManager is a listCountingManager whose Start hook can mutate its
// listed entries and return an error (simulating a Start that creates a pod
// before failing part-way) and whose DeleteTarget removes the matching entry.
type switchTestManager struct {
	listCountingManager
	onStart func(ctx context.Context, opts api.StartOptions) error
}

func (m *switchTestManager) Start(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
	if m.onStart != nil {
		if err := m.onStart(ctx, opts); err != nil {
			return nil, err
		}
	}
	return m.listCountingManager.Start(ctx, opts)
}

func (m *switchTestManager) DeleteTarget(ctx context.Context, agentName, sharerKey string, ref runtime.RunRef, deleteFiles bool, projectPath string, removeBranch bool) (bool, error) {
	ok, err := m.listCountingManager.DeleteTarget(ctx, agentName, sharerKey, ref, deleteFiles, projectPath, removeBranch)
	if err != nil {
		return ok, err
	}
	// Remove the deleted container from the mock's listed entries so follow-up
	// requests observe the updated runtime state.
	kept := m.agents[:0]
	for _, a := range m.agents {
		if ref.ID != "" && a.ContainerID == ref.ID {
			continue
		}
		if ref.ID == "" && strings.EqualFold(a.Name, agentName) {
			continue
		}
		kept = append(kept, a)
	}
	m.agents = kept
	return ok, nil
}

func switchRestartBody(t *testing.T, runID string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"runId":       runID,
		"projectPath": cwdDotScion(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func switchAgentEntry(name, containerID, projectID, runID string) api.AgentInfo {
	e := labelled(name, containerID, projectID, "")
	if runID != "" {
		e = withRun(e, runID)
	}
	return e
}

// newRuntimeSwitchFixture builds a docker-default broker with a registered
// kubernetes auxiliary runtime whose Start targets kubernetes via ForceRuntime
// (so restart switches from recorded docker to kubernetes without needing a
// live cluster).
func newRuntimeSwitchFixture(t *testing.T) (*Server, *switchTestManager, *switchTestManager) {
	t.Helper()
	setupTestScionEnv(t)

	dockerMgr := &switchTestManager{}
	k8sMgr := &switchTestManager{}

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	cfg.ForceRuntime = "kubernetes"

	dockerRT := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	k8sRT := &runtime.MockRuntime{NameFunc: func() string { return "kubernetes" }}

	srv := New(cfg, dockerMgr, dockerRT, config.RuntimeBuildRecord{})
	srv.auxiliaryRuntimesMu.Lock()
	srv.auxiliaryRuntimes["kubernetes"] = auxiliaryRuntime{Runtime: k8sRT, Manager: k8sMgr}
	srv.auxiliaryRuntimesMu.Unlock()
	return srv, dockerMgr, k8sMgr
}

// TestRestartRuntimeSwitchFailure_DeleteRefusesAmbiguous reproduces
// ptone/scion#2936:
//  1. Agent's recorded runtime is docker (holding cid-docker, run-old).
//  2. Restart switches to kubernetes, stops docker (leaving cid-docker listed),
//     and Start on kubernetes fails after creating pod-k8s (run-new).
//  3. currentRunID sees both runs and reports "" (so the hub clears runId
//     while keeping runtime=docker).
//  4. The hub's next delete carries runtime=docker and no runId. It MUST refuse
//     with 409 Conflict (ambiguous) instead of deleting only docker and
//     orphaning pod-k8s.
//  5. Once pod-k8s is deleted with runId=run-new, a subsequent delete with
//     runtime=docker removes cid-docker so no resource remains in either runtime.
func TestRestartRuntimeSwitchFailure_DeleteRefusesAmbiguous(t *testing.T) {
	const (
		agentName = "dev"
		projectID = "proj-switch-2936"
	)
	srv, dockerMgr, k8sMgr := newRuntimeSwitchFixture(t)
	dockerMgr.agents = []api.AgentInfo{switchAgentEntry(agentName, "cid-docker", projectID, "run-old")}
	k8sMgr.onStart = func(_ context.Context, opts api.StartOptions) error {
		// Simulate Start creating the k8s pod before failing part-way.
		k8sMgr.agents = append(k8sMgr.agents, switchAgentEntry(agentName, "pod-k8s", projectID, opts.RunID))
		return errors.New("k8s pod readiness wait failed")
	}

	// Step 1: Restart with recorded runtime=docker, switching to kubernetes.
	restartReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/agents/"+agentName+"/restart?projectId="+projectID+"&"+api.RecordedRuntimeQueryParam+"=docker",
		strings.NewReader(switchRestartBody(t, "run-new")))
	restartReq.Header.Set("Content-Type", "application/json")
	rw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rw, restartReq)
	if rw.Code != http.StatusInternalServerError {
		t.Fatalf("restart status = %d, want 500; body = %s", rw.Code, rw.Body.String())
	}
	var errBody struct {
		Error APIError `json:"error"`
	}
	if err := json.NewDecoder(rw.Body).Decode(&errBody); err != nil {
		t.Fatalf("decode restart error: %v", err)
	}
	if got, ok := errBody.Error.Details[api.BrokerErrorDetailCurrentRunID]; !ok || got != "" {
		t.Fatalf("restart currentRunId = (%v, present=%v), want (\"\", true); details = %v", got, ok, errBody.Error.Details)
	}
	if len(dockerMgr.agents) != 1 || len(k8sMgr.agents) != 1 {
		t.Fatalf("expected 1 docker entry and 1 k8s entry after failed switch; got docker=%d k8s=%d",
			len(dockerMgr.agents), len(k8sMgr.agents))
	}

	// Step 2: Hub deletes with recorded runtime=docker and no runId.
	delReq := httptest.NewRequest(http.MethodDelete,
		"/api/v1/agents/"+agentName+"?projectId="+projectID+"&"+api.RecordedRuntimeQueryParam+"=docker",
		nil)
	dw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dw, delReq)
	if dw.Code != http.StatusConflict {
		t.Fatalf("delete status = %d, want 409 Conflict (ambiguous across docker and kubernetes); body = %s", dw.Code, dw.Body.String())
	}
	if dockerMgr.DeleteCalls() != 0 || k8sMgr.DeleteCalls() != 0 {
		t.Fatalf("ambiguous delete acted on runtimes: docker=%d k8s=%d, want 0/0",
			dockerMgr.DeleteCalls(), k8sMgr.DeleteCalls())
	}

	// Step 3: Run-scoped delete removes pod-k8s on kubernetes, then name delete
	// removes cid-docker on docker — leaving no resource in either runtime.
	delK8sReq := httptest.NewRequest(http.MethodDelete,
		"/api/v1/agents/"+agentName+"?projectId="+projectID+"&"+api.RecordedRuntimeQueryParam+"=docker&runId=run-new",
		nil)
	dkw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dkw, delK8sReq)
	if dkw.Code != http.StatusNoContent {
		t.Fatalf("run-scoped k8s delete status = %d, want 204; body = %s", dkw.Code, dkw.Body.String())
	}
	if len(k8sMgr.agents) != 0 {
		t.Fatalf("k8s still has %d entries after run-scoped delete", len(k8sMgr.agents))
	}

	delDockerReq := httptest.NewRequest(http.MethodDelete,
		"/api/v1/agents/"+agentName+"?projectId="+projectID+"&"+api.RecordedRuntimeQueryParam+"=docker",
		nil)
	ddw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ddw, delDockerReq)
	if ddw.Code != http.StatusNoContent {
		t.Fatalf("docker delete status = %d, want 204; body = %s", ddw.Code, ddw.Body.String())
	}
	if len(dockerMgr.agents) != 0 || len(k8sMgr.agents) != 0 {
		t.Fatalf("expected no remaining resources; docker=%d k8s=%d", len(dockerMgr.agents), len(k8sMgr.agents))
	}
}

// TestRestartRuntimeSwitchFailure_NoPodCreatedDoesNotTrack verifies that when
// the switched runtime fails before creating any container, subsequent deletes
// stay within the recorded runtime without listing the switched runtime.
func TestRestartRuntimeSwitchFailure_NoPodCreatedDoesNotTrack(t *testing.T) {
	const (
		agentName = "dev"
		projectID = "proj-switch-nopod"
	)
	srv, dockerMgr, k8sMgr := newRuntimeSwitchFixture(t)
	dockerMgr.agents = []api.AgentInfo{switchAgentEntry(agentName, "cid-docker", projectID, "run-old")}
	k8sMgr.onStart = func(_ context.Context, _ api.StartOptions) error {
		return errors.New("k8s admission rejected before pod creation")
	}

	restartReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/agents/"+agentName+"/restart?projectId="+projectID+"&"+api.RecordedRuntimeQueryParam+"=docker",
		strings.NewReader(switchRestartBody(t, "run-new")))
	restartReq.Header.Set("Content-Type", "application/json")
	rw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rw, restartReq)
	if rw.Code != http.StatusInternalServerError {
		t.Fatalf("restart status = %d, want 500; body = %s", rw.Code, rw.Body.String())
	}

	k8sListsBefore := k8sMgr.lists.Load()
	delReq := httptest.NewRequest(http.MethodDelete,
		"/api/v1/agents/"+agentName+"?projectId="+projectID+"&"+api.RecordedRuntimeQueryParam+"=docker",
		nil)
	dw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dw, delReq)
	if dw.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204; body = %s", dw.Code, dw.Body.String())
	}
	if got := k8sMgr.lists.Load() - k8sListsBefore; got != 0 {
		t.Errorf("k8sMgr listed %d times on delete when failed switch created no pod, want 0", got)
	}
}

// TestRestartRuntimeSwitchFailure_RelistErrorStillTracks verifies that if the
// failure-path re-list cannot list the switched runtime, the broker still
// tracks it fail-safe so a subsequent delete checks it instead of orphaning it.
func TestRestartRuntimeSwitchFailure_RelistErrorStillTracks(t *testing.T) {
	const (
		agentName = "dev"
		projectID = "proj-switch-relisterr"
	)
	srv, dockerMgr, k8sMgr := newRuntimeSwitchFixture(t)
	dockerMgr.agents = []api.AgentInfo{switchAgentEntry(agentName, "cid-docker", projectID, "run-old")}
	k8sMgr.onStart = func(_ context.Context, opts api.StartOptions) error {
		k8sMgr.agents = append(k8sMgr.agents, switchAgentEntry(agentName, "pod-k8s", projectID, opts.RunID))
		k8sMgr.listErr = errors.New("transient k8s api error")
		return errors.New("k8s pod start failed")
	}

	restartReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/agents/"+agentName+"/restart?projectId="+projectID+"&"+api.RecordedRuntimeQueryParam+"=docker",
		strings.NewReader(switchRestartBody(t, "run-new")))
	restartReq.Header.Set("Content-Type", "application/json")
	rw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rw, restartReq)
	if rw.Code != http.StatusInternalServerError {
		t.Fatalf("restart status = %d, want 500; body = %s", rw.Code, rw.Body.String())
	}

	// Transient k8s list error clears before delete arrives.
	k8sMgr.listErr = nil
	delReq := httptest.NewRequest(http.MethodDelete,
		"/api/v1/agents/"+agentName+"?projectId="+projectID+"&"+api.RecordedRuntimeQueryParam+"=docker",
		nil)
	dw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dw, delReq)
	if dw.Code != http.StatusConflict {
		t.Fatalf("delete status = %d, want 409 Conflict; body = %s", dw.Code, dw.Body.String())
	}
}

// TestRestartRuntimeSwitchFailure_ProjectScoped verifies that tracking a failed
// runtime-type switch for an agent in project A does not cause a delete of a
// same-named agent in project B to consult the switched runtime.
func TestRestartRuntimeSwitchFailure_ProjectScoped(t *testing.T) {
	const (
		agentName = "dev"
		projA     = "proj-switch-a"
		projB     = "proj-switch-b"
	)
	srv, dockerMgr, k8sMgr := newRuntimeSwitchFixture(t)
	dockerMgr.agents = []api.AgentInfo{
		switchAgentEntry(agentName, "cid-a", projA, "run-a-old"),
		switchAgentEntry(agentName, "cid-b", projB, "run-b-old"),
	}
	k8sMgr.onStart = func(_ context.Context, opts api.StartOptions) error {
		k8sMgr.agents = append(k8sMgr.agents, switchAgentEntry(agentName, "pod-a", projA, opts.RunID))
		return errors.New("k8s start failed")
	}

	restartReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/agents/"+agentName+"/restart?projectId="+projA+"&"+api.RecordedRuntimeQueryParam+"=docker",
		strings.NewReader(switchRestartBody(t, "run-a-new")))
	restartReq.Header.Set("Content-Type", "application/json")
	rw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rw, restartReq)
	if rw.Code != http.StatusInternalServerError {
		t.Fatalf("restart status = %d, want 500; body = %s", rw.Code, rw.Body.String())
	}

	k8sListsBefore := k8sMgr.lists.Load()
	delBReq := httptest.NewRequest(http.MethodDelete,
		"/api/v1/agents/"+agentName+"?projectId="+projB+"&"+api.RecordedRuntimeQueryParam+"=docker",
		nil)
	dbw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dbw, delBReq)
	if dbw.Code != http.StatusNoContent {
		t.Fatalf("project B delete status = %d, want 204; body = %s", dbw.Code, dbw.Body.String())
	}
	if got := k8sMgr.lists.Load() - k8sListsBefore; got != 0 {
		t.Errorf("k8sMgr listed %d times on project B delete, want 0", got)
	}
}
