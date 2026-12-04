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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestartAgent_InlineConfigAppliesEditsClearedAndChangedFields proves that
// POST /api/v1/agents/{id}/restart applies inlineConfig edits, cleared_fields
// (including resource sub-fields and removed env keys), and sets RerenderKeys
// from changed_fields and cleared system_prompt, without persisting
// cleared_fields/changed_fields to scion-agent.json (ptone/scion#6780).
func TestRestartAgent_InlineConfigAppliesEditsClearedAndChangedFields(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := newTestServer(t)
	mgr := srv.manager.(*mockManager)

	projectDir := filepath.Join(t.TempDir(), ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	agentName := "restart-inline-agent"
	cfgPath := writeAgentConfig(t, projectDir, agentName, api.ScionConfig{
		Harness:      "claude",
		Model:        "old-model",
		MaxTurns:     api.IntPtr(10),
		SystemPrompt: "old prompt",
		Resources: &api.ResourceSpec{
			Limits: api.ResourceList{CPU: "1", Memory: "2Gi"},
		},
		Env: map[string]string{"OLD_KEY": "old-val", "KEPT_KEY": "kept-val"},
	})

	body := map[string]interface{}{
		"resolvedEnv": map[string]string{"SCION_AGENT_ID": "agent-uuid-6780"},
		"projectPath": projectDir,
		"inlineConfig": map[string]interface{}{
			"model":     "new-model",
			"max_turns": 25,
			"resources": map[string]interface{}{
				"limits": map[string]string{"cpu": "2"},
			},
			"env":            map[string]string{"KEPT_KEY": "kept-val"},
			"cleared_fields": []string{"env.OLD_KEY", "resources.limits.memory", "system_prompt"},
			"changed_fields": []string{"skills"},
		},
	}
	rawBody, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentName+"/restart", strings.NewReader(string(rawBody)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Equal(t, 1, mgr.startCalls)

	got, raw := readAgentConfig(t, cfgPath)
	assert.Equal(t, "new-model", got.Model)
	assert.True(t, api.IntPtrEqual(got.MaxTurns, api.IntPtr(25)), "max_turns = %s, want 25", api.FormatCountLimit(got.MaxTurns))
	require.NotNil(t, got.Resources)
	assert.Equal(t, "2", got.Resources.Limits.CPU)
	assert.Empty(t, got.Resources.Limits.Memory, "cleared resource subfield must be removed")
	assert.NotEqual(t, "old prompt", got.SystemPrompt, "cleared system_prompt must revert to inherited value")
	_, hasOldKey := got.Env["OLD_KEY"]
	assert.False(t, hasOldKey, "cleared env.OLD_KEY must be removed")
	assert.Equal(t, "kept-val", got.Env["KEPT_KEY"])
	assert.NotContains(t, raw, "cleared_fields", "cleared_fields must not be persisted")
	assert.NotContains(t, raw, "changed_fields", "changed_fields must not be persisted")

	assert.ElementsMatch(t, []string{"skills", "system_prompt"}, mgr.lastStartOpts.RerenderKeys)
}

// TestRestartAgent_InlineConfigOlderHubOmitsInlineConfig proves that a restart
// from an older Hub that sends no inlineConfig preserves the stored
// scion-agent.json and leaves RerenderKeys empty (ptone/scion#6780).
func TestRestartAgent_InlineConfigOlderHubOmitsInlineConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := newTestServer(t)
	mgr := srv.manager.(*mockManager)

	projectDir := filepath.Join(t.TempDir(), ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	agentName := "restart-older-hub"
	cfgPath := writeAgentConfig(t, projectDir, agentName, api.ScionConfig{
		Harness:  "claude",
		Model:    "stored-model",
		MaxTurns: api.IntPtr(7),
	})

	body := map[string]interface{}{
		"resolvedEnv": map[string]string{"SCION_AGENT_ID": "agent-uuid-older"},
		"projectPath": projectDir,
	}
	rawBody, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentName+"/restart", strings.NewReader(string(rawBody)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Equal(t, 1, mgr.startCalls)
	got, _ := readAgentConfig(t, cfgPath)
	assert.Equal(t, "stored-model", got.Model)
	assert.True(t, api.IntPtrEqual(got.MaxTurns, api.IntPtr(7)))
	assert.Empty(t, mgr.lastStartOpts.RerenderKeys)
}

// TestRestartAgent_InlineConfigPreStopRefusalLeavesContainerRunning proves that
// pre-stop guards on POST /api/v1/agents/{id}/restart (volume policy,
// hosted-config policy, conflicting inlineConfig.Kubernetes placement, and
// agent directory containment) refuse with 4xx before the stop leg runs and
// without mutating scion-agent.json (ptone/scion#6780).
func TestRestartAgent_InlineConfigPreStopRefusalLeavesContainerRunning(t *testing.T) {
	t.Run("disallowed_control_path_volume", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv := newTestServer(t)
		mgr := srv.manager.(*mockManager)

		projectDir := filepath.Join(t.TempDir(), ".scion")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		agentName := "restart-bad-vol"
		cfgPath := writeAgentConfig(t, projectDir, agentName, api.ScionConfig{
			Harness:  "claude",
			Model:    "kept-model",
			MaxTurns: api.IntPtr(12),
		})
		mgr.mu.Lock()
		mgr.agents = append(mgr.agents, api.AgentInfo{
			ID:              "cid-bad-vol",
			ContainerID:     "cid-bad-vol",
			Name:            agentName,
			Slug:            agentName,
			ProjectPath:     projectDir,
			Phase:           "running",
			ContainerStatus: "Up 1 hour",
		})
		mgr.mu.Unlock()

		body := map[string]interface{}{
			"resolvedEnv": map[string]string{"SCION_AGENT_ID": "agent-uuid-vol"},
			"projectPath": projectDir,
			"inlineConfig": map[string]interface{}{
				"model": "should-not-apply",
				"volumes": []map[string]interface{}{
					{"source": "/var/run/docker.sock", "target": "/var/run/docker.sock"},
				},
			},
		}
		rawBody, err := json.Marshal(body)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentName+"/restart", strings.NewReader(string(rawBody)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "control_path_mount")
		assert.Zero(t, mgr.stopCalls, "refused restart must not stop the running container")
		assert.Zero(t, mgr.startCalls, "refused restart must not start a container")
		got, _ := readAgentConfig(t, cfgPath)
		assert.Equal(t, "kept-model", got.Model, "refused restart must not mutate scion-agent.json")
	})

	t.Run("hosted_config_refusal", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv := newTestServer(t)
		require.False(t, srv.config.WorkstationMode, "hosted-config check requires hosted broker mode")
		mgr := srv.manager.(*mockManager)

		projectDir := filepath.Join(t.TempDir(), ".scion")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		agentName := "restart-hosted-vol"
		cfgPath := writeAgentConfig(t, projectDir, agentName, api.ScionConfig{
			Harness:  "claude",
			Model:    "kept-model",
			MaxTurns: api.IntPtr(12),
		})
		mgr.mu.Lock()
		mgr.agents = append(mgr.agents, api.AgentInfo{
			ID:              "cid-hosted-vol",
			ContainerID:     "cid-hosted-vol",
			Name:            agentName,
			Slug:            agentName,
			ProjectPath:     projectDir,
			Phase:           "running",
			ContainerStatus: "Up 1 hour",
		})
		mgr.mu.Unlock()

		// Non-control-path host bind passes checkRequestVolumes and must be
		// refused by checkHostedRequestConfig before the stop leg.
		body := map[string]interface{}{
			"resolvedEnv": map[string]string{"SCION_AGENT_ID": "agent-uuid-hosted"},
			"projectPath": projectDir,
			"inlineConfig": map[string]interface{}{
				"model": "should-not-apply",
				"volumes": []map[string]interface{}{
					{"source": "/srv/shared-data", "target": "/mnt/shared-data"},
				},
			},
		}
		rawBody, err := json.Marshal(body)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentName+"/restart", strings.NewReader(string(rawBody)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), hostedguard.ErrorCode)
		assert.Zero(t, mgr.stopCalls, "refused restart must not stop the running container")
		assert.Zero(t, mgr.startCalls, "refused restart must not start a container")
		got, _ := readAgentConfig(t, cfgPath)
		assert.Equal(t, "kept-model", got.Model, "refused restart must not mutate scion-agent.json")
	})

	t.Run("conflicting_inline_kubernetes_placement", func(t *testing.T) {
		f, agentDir := newOrderFixture(t, plGlobal(""), plGoodRecord(), `{"model": "kept-model", "max_turns": 12, "kubernetes": {"namespace": "agents"}}`)
		cfgPath := filepath.Join(agentDir, "scion-agent.json")
		before := readFile(t, cfgPath)

		w := postAgentOpFor(t, f.srv, plOrderAgent, "restart", projectBody(f.dotScion,
			`, "inlineConfig": {"model": "should-not-apply", "kubernetes": {"runtimeClassName": "kata"}}`))

		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "kubernetes.runtimeClassName in the request is set, but the agent runtime configures no runtime class")
		assert.Zero(t, f.mgr.stopCalls, "refused restart must not stop the running container")
		assert.Zero(t, f.mgr.startCalls, "refused restart must not start a container")
		assert.Equal(t, before, readFile(t, cfgPath), "refused restart must not mutate scion-agent.json")
	})

	t.Run("agent_dir_containment", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv := newTestServer(t)
		mgr := srv.manager.(*mockManager)

		projectDir := filepath.Join(t.TempDir(), ".scion")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		// Place a scion-agent.json at the traversal target (<projectDir>/escape)
		// to verify CheckAgentDirContained blocks before any read/write or stop.
		escapeDir := filepath.Join(projectDir, "escape")
		require.NoError(t, os.MkdirAll(escapeDir, 0o755))
		cfgPath := filepath.Join(escapeDir, "scion-agent.json")
		initialCfg, err := json.Marshal(api.ScionConfig{Harness: "claude", Model: "kept-model"})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(cfgPath, initialCfg, 0o644))

		mgr.mu.Lock()
		mgr.agents = append(mgr.agents, api.AgentInfo{
			ID:              "safe-id",
			ContainerID:     "cid-escape",
			Name:            "../escape",
			Slug:            "safe-id",
			Labels:          map[string]string{"scion.name": "safe-id"},
			ProjectPath:     projectDir,
			Phase:           "running",
			ContainerStatus: "Up 1 hour",
		})
		mgr.mu.Unlock()

		body := map[string]interface{}{
			"resolvedEnv": map[string]string{"SCION_AGENT_ID": "agent-uuid-escape"},
			"projectPath": projectDir,
			"inlineConfig": map[string]interface{}{
				"model": "should-not-apply",
			},
		}
		rawBody, err := json.Marshal(body)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/safe-id/restart", strings.NewReader(string(rawBody)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "agent id resolves outside the project's agent directory")
		assert.Zero(t, mgr.stopCalls, "refused restart must not stop the running container")
		assert.Zero(t, mgr.startCalls, "refused restart must not start a container")
		got, _ := readAgentConfig(t, cfgPath)
		assert.Equal(t, "kept-model", got.Model, "refused restart must not mutate scion-agent.json")
	})
}

// TestRestartAgent_InlineConfigStopAbortDoesNotMutateConfig proves that if the
// stop leg aborts on a run conflict (previousRunId does not match the running
// container), scion-agent.json is not mutated (ptone/scion#6780).
func TestRestartAgent_InlineConfigStopAbortDoesNotMutateConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := newTestServer(t)
	mgr := srv.manager.(*mockManager)

	projectDir := filepath.Join(t.TempDir(), ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	agentName := "restart-run-conflict"
	cfgPath := writeAgentConfig(t, projectDir, agentName, api.ScionConfig{
		Harness: "claude",
		Model:   "original-model",
	})
	mgr.mu.Lock()
	mgr.agents = append(mgr.agents, api.AgentInfo{
		ID:              "cid-conflict",
		ContainerID:     "cid-conflict",
		Name:            agentName,
		Slug:            agentName,
		ProjectPath:     projectDir,
		Phase:           "running",
		ContainerStatus: "Up 1 hour",
		RunID:           "run-newer",
	})
	mgr.mu.Unlock()

	body := map[string]interface{}{
		"resolvedEnv":   map[string]string{"SCION_AGENT_ID": "agent-uuid-conflict"},
		"projectPath":   projectDir,
		"previousRunId": "run-older",
		"inlineConfig": map[string]interface{}{
			"model": "new-model-not-applied",
		},
	}
	rawBody, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentName+"/restart", strings.NewReader(string(rawBody)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Zero(t, mgr.startCalls)
	got, _ := readAgentConfig(t, cfgPath)
	assert.Equal(t, "original-model", got.Model, "aborted restart must not mutate scion-agent.json")
}
