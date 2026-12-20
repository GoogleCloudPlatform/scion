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
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func setupStartEnvGatherFixture(t *testing.T, createAgentDir bool) (*Server, *mockManager, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	projectRoot := t.TempDir()
	projectDir := filepath.Join(projectRoot, ".scion")
	hcDir := filepath.Join(projectDir, "harness-configs", "claude")
	if err := os.MkdirAll(hcDir, 0o755); err != nil {
		t.Fatalf("mkdir harness-config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: claude\n"+claudeAuthBlock), 0o644); err != nil {
		t.Fatalf("write harness-config: %v", err)
	}
	if createAgentDir {
		agentDir := filepath.Join(projectDir, "agents", "agent-gather")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatalf("mkdir agent dir: %v", err)
		}
		cfgBytes, err := json.Marshal(api.ScionConfig{
			HarnessConfig: "claude",
			Env:           map[string]string{"ANTHROPIC_API_KEY": ""},
		})
		if err != nil {
			t.Fatalf("marshal scion-agent.json: %v", err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), cfgBytes, 0o644); err != nil {
			t.Fatalf("write scion-agent.json: %v", err)
		}
	}

	srv := newTestServer(t)
	return srv, srv.manager.(*mockManager), projectDir
}

func TestStartAgent_EnvGather_MissingRequiredKeyReturns202WithoutStarting(t *testing.T) {
	srv, mgr, projectDir := setupStartEnvGatherFixture(t, true)

	body, err := json.Marshal(map[string]any{
		"projectPath":   projectDir,
		"harnessConfig": "claude",
		"profile":       "",
		"gatherEnv":     true,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/start?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var envResp EnvRequirementsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &envResp); err != nil {
		t.Fatalf("unmarshal EnvRequirementsResponse: %v", err)
	}
	if !slices.Contains(envResp.Needs, "ANTHROPIC_API_KEY") {
		t.Fatalf("expected ANTHROPIC_API_KEY in Needs, got %v", envResp.Needs)
	}
	if mgr.startCalls != 0 {
		t.Fatalf("expected mgr.Start NOT to be called when env requirements are missing, got %d calls", mgr.startCalls)
	}
}

func TestStartAgent_EnvGather_SatisfiedKeyStartsAgent(t *testing.T) {
	srv, mgr, projectDir := setupStartEnvGatherFixture(t, true)

	body, err := json.Marshal(map[string]any{
		"projectPath":   projectDir,
		"harnessConfig": "claude",
		"profile":       "",
		"gatherEnv":     true,
		"resolvedEnv": map[string]string{
			"ANTHROPIC_API_KEY": "sk-ant-test-123",
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/start?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var agentResp CreateAgentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &agentResp); err != nil {
		t.Fatalf("unmarshal CreateAgentResponse: %v", err)
	}
	if agentResp.Agent == nil {
		t.Fatalf("expected Agent in response, got body: %s", w.Body.String())
	}
	if mgr.startCalls != 1 {
		t.Fatalf("expected mgr.Start to be called once when required env is satisfied, got %d", mgr.startCalls)
	}
}

func TestStartAgent_EnvGather_MissingAgentDirEvaluatesRequirements(t *testing.T) {
	// No on-disk agentDir: simulates a broker whose agent state directory was
	// lost and will be re-provisioned on the fly by GetAgent.
	srv, mgr, projectDir := setupStartEnvGatherFixture(t, false)

	body, err := json.Marshal(map[string]any{
		"projectPath":   projectDir,
		"harnessConfig": "claude",
		"profile":       "",
		"gatherEnv":     true,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/start?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var envResp EnvRequirementsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &envResp); err != nil {
		t.Fatalf("unmarshal EnvRequirementsResponse: %v", err)
	}
	if !slices.Contains(envResp.Needs, "ANTHROPIC_API_KEY") {
		t.Fatalf("expected ANTHROPIC_API_KEY in Needs for missing agentDir, got %v", envResp.Needs)
	}
	if mgr.startCalls != 0 {
		t.Fatalf("expected mgr.Start NOT to be called when missing agentDir lacks required env, got %d", mgr.startCalls)
	}
}

func TestStartAgent_EnvGather_SharedWorkspaceMissingDirReturns409(t *testing.T) {
	srv, mgr, projectDir := setupStartEnvGatherFixture(t, false)

	body, err := json.Marshal(map[string]any{
		"projectPath":     projectDir,
		"harnessConfig":   "claude",
		"sharedWorkspace": true,
		"gatherEnv":       true,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/start?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for sharedWorkspace missing agentDir, got %d: %s", w.Code, w.Body.String())
	}
	if mgr.startCalls != 0 {
		t.Fatalf("expected mgr.Start NOT to be called on 409 conflict, got %d", mgr.startCalls)
	}
}

func TestStartAgent_EnvGather_NoAuthAndShellSkipGather(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{
			name: "noAuth skips gather",
			body: map[string]any{
				"harnessConfig": "claude",
				"noAuth":        true,
				"gatherEnv":     true,
			},
		},
		{
			name: "shell skips gather",
			body: map[string]any{
				"harnessConfig": config.ShellHarnessConfigName,
				"gatherEnv":     true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, mgr, projectDir := setupStartEnvGatherFixture(t, true)
			tc.body["projectPath"] = projectDir
			tc.body["profile"] = ""
			body, err := json.Marshal(tc.body)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/start?projectId=proj-1", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusAccepted {
				t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
			}
			if mgr.startCalls != 1 {
				t.Fatalf("expected mgr.Start to be called once when gather is skipped, got %d", mgr.startCalls)
			}
		})
	}
}

func TestRestartAgent_EnvGather_MissingEnvLeavesContainerRunning(t *testing.T) {
	srv, mgr, projectDir := setupStartEnvGatherFixture(t, true)
	mgr.agents = []api.AgentInfo{{
		Name:        "agent-gather",
		ContainerID: "ctr-running-1",
		ProjectPath: projectDir,
		Labels:      map[string]string{"scion.project_id": "proj-1"},
	}}

	body, err := json.Marshal(map[string]any{
		"projectPath":   projectDir,
		"harnessConfig": "claude",
		"profile":       "",
		"gatherEnv":     true,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/restart?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var envResp EnvRequirementsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &envResp); err != nil {
		t.Fatalf("unmarshal EnvRequirementsResponse: %v", err)
	}
	if !slices.Contains(envResp.Needs, "ANTHROPIC_API_KEY") {
		t.Fatalf("expected ANTHROPIC_API_KEY in Needs, got %v", envResp.Needs)
	}
	if mgr.stopCalls != 0 {
		t.Fatalf("expected mgr.Stop NOT to be called when env requirements are missing, got %d", mgr.stopCalls)
	}
	if mgr.startCalls != 0 {
		t.Fatalf("expected mgr.Start NOT to be called when env requirements are missing, got %d", mgr.startCalls)
	}
}

func TestRestartAgent_EnvGather_SatisfiedEnvStopsAndStarts(t *testing.T) {
	srv, mgr, projectDir := setupStartEnvGatherFixture(t, true)
	mgr.agents = []api.AgentInfo{{
		Name:        "agent-gather",
		ContainerID: "ctr-running-1",
		ProjectPath: projectDir,
		Labels:      map[string]string{"scion.project_id": "proj-1"},
	}}

	body, err := json.Marshal(map[string]any{
		"projectPath":   projectDir,
		"harnessConfig": "claude",
		"profile":       "",
		"gatherEnv":     true,
		"resolvedEnv": map[string]string{
			"ANTHROPIC_API_KEY": "sk-ant-test-123",
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/restart?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var agentResp CreateAgentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &agentResp); err != nil {
		t.Fatalf("unmarshal CreateAgentResponse: %v", err)
	}
	if agentResp.Agent == nil {
		t.Fatalf("expected Agent in response, got body: %s", w.Body.String())
	}
	if mgr.stopCalls != 1 {
		t.Fatalf("expected mgr.Stop to be called once, got %d", mgr.stopCalls)
	}
	if mgr.startCalls != 1 {
		t.Fatalf("expected mgr.Start to be called once, got %d", mgr.startCalls)
	}
}

func TestStartAgent_CheckEnvOnly_SatisfiedReturns202WithoutStarting(t *testing.T) {
	srv, mgr, projectDir := setupStartEnvGatherFixture(t, true)

	body, err := json.Marshal(map[string]any{
		"projectPath":   projectDir,
		"harnessConfig": "claude",
		"profile":       "",
		"gatherEnv":     true,
		"checkEnvOnly":  true,
		"resolvedEnv": map[string]string{
			"ANTHROPIC_API_KEY": "sk-ant-test-123",
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/start?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var envResp EnvRequirementsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &envResp); err != nil {
		t.Fatalf("unmarshal EnvRequirementsResponse: %v", err)
	}
	if len(envResp.Needs) != 0 {
		t.Fatalf("expected empty Needs when satisfied, got %v", envResp.Needs)
	}
	if mgr.startCalls != 0 {
		t.Fatalf("expected mgr.Start NOT to be called on checkEnvOnly, got %d", mgr.startCalls)
	}
}

func TestStartAgent_CheckEnvOnly_MissingReturns202WithNeeds(t *testing.T) {
	srv, mgr, projectDir := setupStartEnvGatherFixture(t, true)

	body, err := json.Marshal(map[string]any{
		"projectPath":   projectDir,
		"harnessConfig": "claude",
		"profile":       "",
		"gatherEnv":     true,
		"checkEnvOnly":  true,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-gather/start?projectId=proj-1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var envResp EnvRequirementsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &envResp); err != nil {
		t.Fatalf("unmarshal EnvRequirementsResponse: %v", err)
	}
	if !slices.Contains(envResp.Needs, "ANTHROPIC_API_KEY") {
		t.Fatalf("expected ANTHROPIC_API_KEY in Needs, got %v", envResp.Needs)
	}
	if mgr.startCalls != 0 {
		t.Fatalf("expected mgr.Start NOT to be called on checkEnvOnly, got %d", mgr.startCalls)
	}
}
