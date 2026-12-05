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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/templatecache"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

func setupK8sResumeBrokerServer(t *testing.T, tmplErr error) (*Server, string, *runtime.RunConfig, *int) {
	t.Helper()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	globalScionDir := filepath.Join(fakeHome, ".scion")
	require.NoError(t, os.MkdirAll(globalScionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte("schema_version: \"1\"\n"), 0o644))

	projectDir := filepath.Join(t.TempDir(), ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte("schema_version: \"1\"\nproject_id: proj-k8s-http\n"), 0o644))

	// Install a minimal task_flag container-script harness config in projectDir
	// so it is found regardless of newTestServer's HOME setup.
	hcDir := filepath.Join(projectDir, "harness-configs", "gemini-cli")
	require.NoError(t, os.MkdirAll(hcDir, 0o755))
	hcYAML := `harness: gemini-cli
image: scion-test:latest
provisioner:
  interface_version: 1
  command: ["python3", "$HOME/.scion/harness/provision.py"]
  timeout: 10s
  lifecycle_events: ["pre-start"]
command:
  base: ["gemini-cli"]
  resume_flag: "--continue"
  task_flag: "--prompt-interactive"
`
	require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte(hcYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(hcDir, "provision.py"), []byte("#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n"), 0o755))

	var captured runtime.RunConfig
	runCalls := 0
	realMgr := agent.NewManager(&runtime.MockRuntime{
		NameFunc: func() string { return "kubernetes" },
		ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
		RunFunc: func(_ context.Context, cfg runtime.RunConfig) (string, error) {
			runCalls++
			captured = cfg
			return "pod-resumed", nil
		},
	})

	srv := newTestServer(t)
	srv.config.ForceRuntime = "kubernetes"
	srv.config.AllowContainerScriptHarnesses = true
	srv.manager = realMgr
	srv.runtime = &runtime.MockRuntime{NameFunc: func() string { return "kubernetes" }}

	// Seed the broker's own template cache (where Hydrator stores hydrated
	// templates on non-colocated brokers) so ProvisionAgent accepts the path.
	cacheDir := filepath.Join(globalScionDir, "cache", "templates")
	cache, err := templatecache.New(cacheDir, 1<<20)
	require.NoError(t, err)
	tplJSON := []byte(`{"harness_config":"gemini-cli"}`)
	sum := sha256.Sum256(tplJSON)
	fileHash := "sha256:" + hex.EncodeToString(sum[:])
	entryKey := templatecache.EntryKey([]transfer.FileInfo{{
		Path: "scion-agent.json",
		Size: int64(len(tplJSON)),
		Hash: fileHash,
	}})
	_, err = cache.Put(entryKey, map[string][]byte{
		"scion-agent.json": tplJSON,
	})
	require.NoError(t, err)
	srv.cache = cache
	srv.config.TemplateCacheDir = cacheDir
	prevRoots := config.SetTemplateHydrationRoots(cacheDir)
	t.Cleanup(func() { config.SetTemplateHydrationRoots(prevRoots...) })

	hc := &recreationHubClient{stubHubClient{templates: &stubTemplateService{
		getFunc: func(ctx context.Context, ref string) (*hubclient.Template, error) {
			if tmplErr != nil {
				return nil, tmplErr
			}
			return &hubclient.Template{
				ID:          "tpl-k8s",
				Slug:        "k8s-dev",
				Scope:       "global",
				Status:      "active",
				ContentHash: entryKey,
				Files: []hubclient.TemplateFile{{
					Path: "scion-agent.json",
					Size: int64(len(tplJSON)),
					Hash: fileHash,
				}},
			}, nil
		},
	}}}
	srv.hubMu.Lock()
	srv.hubConnections["hub-1"] = &HubConnection{
		Name:      "hub-1",
		HubClient: hc,
		Hydrator:  templatecache.NewHydrator(cache, hc),
	}
	srv.hubMu.Unlock()

	return srv, projectDir, &captured, &runCalls
}

func TestStartAgentHTTP_K8sResume_MissingState_ClonePerAgent_Returns202WithWarning(t *testing.T) {
	srv, projectDir, captured, runCalls := setupK8sResumeBrokerServer(t, nil)

	reqBody := map[string]any{
		"projectPath":   projectDir,
		"resume":        true,
		"templateName":  "k8s-dev",
		"templateId":    "tpl-k8s",
		"templateHash":  "abc123def456",
		"harnessConfig": "gemini-cli",
		"workspaceMode": string(store.SharingModeClonePerAgent),
		"gitClone":      &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		"inlineConfig":  &api.ScionConfig{Image: "scion-test:latest", HarnessConfig: "gemini-cli"},
	}
	payload, err := json.Marshal(reqBody)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/k8s-resumed-clone/start?projectId=proj-k8s-http", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	require.Equal(t, http.StatusAccepted, w.Code, "body=%s", w.Body.String())
	require.Equal(t, 1, *runCalls)
	assert.False(t, captured.Resume, "RunConfig.Resume must be false when K8s home did not persist")
	assert.Contains(t, captured.Task, "unpushed local work was not preserved")
	assert.NotContains(t, captured.Task, "home, workspace, and mounted volumes are preserved")

	var resp CreateAgentResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotNil(t, resp.Agent)
	joinedWarnings := strings.Join(resp.Agent.Warnings, " | ")
	assert.Contains(t, joinedWarnings, "fresh git clone")
	assert.Contains(t, joinedWarnings, "unpushed")
}

func TestStartAgentHTTP_K8sResume_MissingState_DeletedHubTemplate_FailsWithoutStartingPod(t *testing.T) {
	srv, projectDir, _, runCalls := setupK8sResumeBrokerServer(t, errors.New("404 template not found"))

	reqBody := map[string]any{
		"projectPath":   projectDir,
		"resume":        true,
		"templateName":  "k8s-dev",
		"templateId":    "tpl-k8s",
		"templateHash":  "abc123def456",
		"workspaceMode": string(store.SharingModeClonePerAgent),
		"gitClone":      &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
	}
	payload, err := json.Marshal(reqBody)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/k8s-deleted-tpl/start?projectId=proj-k8s-http", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "template_error")
	assert.Equal(t, 0, *runCalls, "pod must not be started when Hub template hydration fails")
}

func TestStartAgentHTTP_K8sResume_MissingState_SharedWithoutNFS_Returns409(t *testing.T) {
	srv, projectDir, _, runCalls := setupK8sResumeBrokerServer(t, nil)

	reqBody := map[string]any{
		"projectPath":     projectDir,
		"resume":          true,
		"sharedWorkspace": true,
		"workspaceMode":   store.WorkspaceModeShared,
		"templateName":    "k8s-dev",
		"templateId":      "tpl-k8s",
		"templateHash":    "sha256:k8s",
		"harnessConfig":   "gemini-cli",
	}
	payload, err := json.Marshal(reqBody)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/k8s-shared-409/start?projectId=proj-k8s-http", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, 0, *runCalls, "pod must not be started when shared agent state is missing without NFS")
}

func TestStartAgentHTTP_K8sResume_MissingState_WorktreeWithoutNFS_Returns409(t *testing.T) {
	srv, projectDir, _, runCalls := setupK8sResumeBrokerServer(t, nil)

	reqBody := map[string]any{
		"projectPath":   projectDir,
		"resume":        true,
		"workspaceMode": store.WorkspaceModeWorktreePerAgent,
		"gitClone":      &api.GitCloneConfig{URL: "https://github.com/example/repo.git", Branch: "main"},
		"templateName":  "k8s-dev",
		"templateId":    "tpl-k8s",
		"templateHash":  "abc123def456",
		"harnessConfig": "gemini-cli",
		"resolvedEnv":   map[string]string{"SCION_AGENT_ID": "agent-wt-409"},
	}
	payload, err := json.Marshal(reqBody)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/k8s-wt-409/start?projectId=proj-k8s-http", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, 0, *runCalls, "pod must not be started when worktree-per-agent state is missing without NFS")
}
