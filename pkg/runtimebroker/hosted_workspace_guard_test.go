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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func decodeWorkspaceNotPermittedError(t *testing.T, w *httptest.ResponseRecorder) (code, msg, reason string) {
	t.Helper()
	var resp struct {
		Error struct {
			Code    string                 `json:"code"`
			Message string                 `json:"message"`
			Details map[string]interface{} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode error body %q: %v", w.Body.String(), err)
	}
	reason, _ = resp.Error.Details[api.BrokerErrDetailReason].(string)
	return resp.Error.Code, resp.Error.Message, reason
}

// TestCreateAgent_HostedBrokerRefusesExternalAbsoluteWorkspace verifies L3: a
// hosted broker given an absolute workspace outside its permitted roots via a
// direct broker API call refuses the request with workspace_not_permitted,
// fixed public text (no leaked host path), and creates no container.
func TestCreateAgent_HostedBrokerRefusesExternalAbsoluteWorkspace(t *testing.T) {
	setupTestScionEnv(t)

	outsideDir := filepath.Join(t.TempDir(), "external-host-dir")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outsideDir: %v", err)
	}

	runCalled := false
	rt := &runtime.MockRuntime{
		NameFunc: func() string { return "docker" },
		RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
			runCalled = true
			return "unexpected-container", nil
		},
	}
	mgr := agent.NewManager(rt)

	cfg := testServerConfig()
	cfg.BrokerID = "hosted-ws-broker"
	cfg.WorkstationMode = false
	cfg.ForceRuntime = "docker"
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	endAsyncLaunchesAtCleanup(t, srv)

	bodyBytes, err := json.Marshal(CreateAgentRequest{
		Name: "hosted-abs-ws-agent",
		Config: &CreateAgentConfig{
			Workspace: outsideDir,
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(string(bodyBytes)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	code, msg, reason := decodeWorkspaceNotPermittedError(t, w)
	if code != api.LaunchCodeWorkspaceNotPermitted {
		t.Fatalf("code = %q, want %q", code, api.LaunchCodeWorkspaceNotPermitted)
	}
	if reason != api.WorkspaceNotPermittedReasonProjectPathUnresolved {
		t.Fatalf("reason = %q, want %q", reason, api.WorkspaceNotPermittedReasonProjectPathUnresolved)
	}
	if msg != api.WorkspaceNotPermittedMessage(reason) {
		t.Fatalf("message = %q, want %q", msg, api.WorkspaceNotPermittedMessage(reason))
	}
	if strings.Contains(msg, outsideDir) || strings.Contains(msg, "external-host-dir") {
		t.Fatalf("message %q must not leak host path", msg)
	}
	if runCalled {
		t.Fatalf("runtime.Run must not be called when workspace is refused")
	}
}

// TestCreateAgent_HostedBrokerRefusesExternalAbsoluteWorkspaceWithProjectPath
// verifies that supplying an uninitialized ProjectPath (either a bare
// directory without .scion or a nonexistent .scion path) on a direct hosted
// broker create request does not admit an external absolute workspace as a
// containment root and writes no agent directory under the outside path.
func TestCreateAgent_HostedBrokerRefusesExternalAbsoluteWorkspaceWithProjectPath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		projectPath func(outsideDir string) string
		checkDir    func(outsideDir, agentName string) string
	}{
		{
			name:        "bare outside directory without .scion",
			projectPath: func(outsideDir string) string { return outsideDir },
			checkDir:    func(outsideDir, agentName string) string { return filepath.Join(outsideDir, "agents", agentName) },
		},
		{
			name:        "nonexistent .scion under outside parent",
			projectPath: func(outsideDir string) string { return filepath.Join(filepath.Dir(outsideDir), ".scion") },
			checkDir: func(outsideDir, agentName string) string {
				return filepath.Join(filepath.Dir(outsideDir), ".scion", "agents", agentName)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupTestScionEnv(t)

			outsideDir := filepath.Join(t.TempDir(), "external-host-dir")
			if err := os.MkdirAll(outsideDir, 0o755); err != nil {
				t.Fatalf("mkdir outsideDir: %v", err)
			}

			runCalled := false
			rt := &runtime.MockRuntime{
				NameFunc: func() string { return "docker" },
				RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
					runCalled = true
					return "unexpected-container", nil
				},
			}
			mgr := agent.NewManager(rt)

			cfg := testServerConfig()
			cfg.BrokerID = "hosted-ws-broker"
			cfg.WorkstationMode = false
			cfg.ForceRuntime = "docker"
			srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
			endAsyncLaunchesAtCleanup(t, srv)

			agentName := "hosted-uninit-project-agent"
			bodyBytes, err := json.Marshal(CreateAgentRequest{
				Name:        agentName,
				ProjectPath: tc.projectPath(outsideDir),
				Config: &CreateAgentConfig{
					Workspace: outsideDir,
				},
			})
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(string(bodyBytes)))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
			}
			code, msg, reason := decodeWorkspaceNotPermittedError(t, w)
			if code != api.LaunchCodeWorkspaceNotPermitted {
				t.Fatalf("code = %q, want %q", code, api.LaunchCodeWorkspaceNotPermitted)
			}
			if reason != api.WorkspaceNotPermittedReasonRootsUnresolved {
				t.Fatalf("reason = %q, want %q", reason, api.WorkspaceNotPermittedReasonRootsUnresolved)
			}
			if msg != api.WorkspaceNotPermittedMessage(reason) {
				t.Fatalf("message = %q, want %q", msg, api.WorkspaceNotPermittedMessage(reason))
			}
			if strings.Contains(msg, outsideDir) || strings.Contains(msg, "external-host-dir") {
				t.Fatalf("message %q must not leak host path", msg)
			}
			if runCalled {
				t.Fatalf("runtime.Run must not be called when workspace is refused")
			}
			if _, statErr := os.Stat(tc.checkDir(outsideDir, agentName)); !os.IsNotExist(statErr) {
				t.Fatalf("expected no agent directory under outside path, stat err = %v", statErr)
			}
			if filepath.Base(tc.projectPath(outsideDir)) == config.DotScion {
				if _, statErr := os.Stat(tc.projectPath(outsideDir)); !os.IsNotExist(statErr) {
					t.Fatalf("expected nonexistent .scion path not to be created, stat err = %v", statErr)
				}
			}
		})
	}
}

// TestReprovision_HostedBrokerRefusesExternalAbsoluteWorkspace verifies that
// a hosted broker surfaces a Reprovision explicit-workspace refusal as HTTP
// 400 with typed code workspace_not_permitted and fixed public text (never
// echoing the host path).
func TestReprovision_HostedBrokerRefusesExternalAbsoluteWorkspace(t *testing.T) {
	setupTestScionEnv(t)

	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	projectDir := filepath.Join(homeDir, ".scion", "projects", "demo", ".scion")
	agentDir := filepath.Join(projectDir, "agents", "hosted-reprov-agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}

	outsideDir := filepath.Join(t.TempDir(), "external-reprov-dir")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outsideDir: %v", err)
	}

	rt := &runtime.MockRuntime{
		NameFunc: func() string { return "docker" },
	}
	mgr := agent.NewManager(rt)

	cfg := testServerConfig()
	cfg.BrokerID = "hosted-reprov-broker"
	cfg.WorkstationMode = false
	cfg.ForceRuntime = "docker"
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	endAsyncLaunchesAtCleanup(t, srv)

	bodyBytes, err := json.Marshal(CreateAgentRequest{
		Name:          "hosted-reprov-agent",
		ProjectPath:   projectDir,
		ProvisionOnly: true,
		Reprovision:   true,
		Config: &CreateAgentConfig{
			Workspace: outsideDir,
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(string(bodyBytes)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	code, msg, reason := decodeWorkspaceNotPermittedError(t, w)
	if code != api.LaunchCodeWorkspaceNotPermitted {
		t.Fatalf("code = %q, want %q", code, api.LaunchCodeWorkspaceNotPermitted)
	}
	if reason != api.WorkspaceNotPermittedReasonOutsidePermittedRoots {
		t.Fatalf("reason = %q, want %q", reason, api.WorkspaceNotPermittedReasonOutsidePermittedRoots)
	}
	if msg != api.WorkspaceNotPermittedMessage(reason) {
		t.Fatalf("message = %q, want %q", msg, api.WorkspaceNotPermittedMessage(reason))
	}
	if strings.Contains(msg, outsideDir) || strings.Contains(msg, "external-reprov-dir") {
		t.Fatalf("message %q must not leak host path", msg)
	}
}

// TestRestartAgent_HostedBrokerRefusesExternalAbsoluteWorkspace verifies that
// a hosted broker restart of an agent whose persisted scion-agent.json holds
// ExplicitWorkspace=true and a /workspace volume outside permitted roots
// returns HTTP 400 with typed code workspace_not_permitted (not 500) and
// fixed public text without starting a container.
func TestRestartAgent_HostedBrokerRefusesExternalAbsoluteWorkspace(t *testing.T) {
	setupTestScionEnv(t)

	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	projectDir := filepath.Join(homeDir, ".scion", "projects", "demo", ".scion")
	hcDir := filepath.Join(projectDir, "harness-configs", "claude")
	if err := os.MkdirAll(hcDir, 0o755); err != nil {
		t.Fatalf("mkdir hcDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: claude\nimage: dummy:latest\n"), 0o644); err != nil {
		t.Fatalf("write harness config: %v", err)
	}

	outsideDir := filepath.Join(t.TempDir(), "external-restart-dir")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outsideDir: %v", err)
	}

	agentDir := filepath.Join(projectDir, "agents", "hosted-restart-agent")
	if err := os.MkdirAll(filepath.Join(agentDir, "home"), 0o755); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}
	cfgBytes, err := json.Marshal(&api.ScionConfig{
		Harness:           "claude",
		HarnessConfig:     "claude",
		Image:             "dummy:latest",
		ExplicitWorkspace: true,
		Volumes: []api.VolumeMount{
			{Source: outsideDir, Target: "/workspace"},
		},
	})
	if err != nil {
		t.Fatalf("marshal scion-agent.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), cfgBytes, 0o644); err != nil {
		t.Fatalf("write scion-agent.json: %v", err)
	}

	runCalled := false
	rt := &runtime.MockRuntime{
		NameFunc: func() string { return "docker" },
		RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
			runCalled = true
			return "unexpected-container", nil
		},
	}
	mgr := agent.NewManager(rt)

	cfg := testServerConfig()
	cfg.BrokerID = "hosted-restart-broker"
	cfg.WorkstationMode = false
	cfg.ForceRuntime = "docker"
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	endAsyncLaunchesAtCleanup(t, srv)

	bodyBytes, err := json.Marshal(map[string]string{
		"projectPath": projectDir,
		"profile":     "local",
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/hosted-restart-agent/restart", strings.NewReader(string(bodyBytes)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	code, msg, reason := decodeWorkspaceNotPermittedError(t, w)
	if code != api.LaunchCodeWorkspaceNotPermitted {
		t.Fatalf("code = %q, want %q", code, api.LaunchCodeWorkspaceNotPermitted)
	}
	if reason != api.WorkspaceNotPermittedReasonOutsidePermittedRoots {
		t.Fatalf("reason = %q, want %q", reason, api.WorkspaceNotPermittedReasonOutsidePermittedRoots)
	}
	if msg != api.WorkspaceNotPermittedMessage(reason) {
		t.Fatalf("message = %q, want %q", msg, api.WorkspaceNotPermittedMessage(reason))
	}
	if strings.Contains(msg, outsideDir) || strings.Contains(msg, "external-restart-dir") {
		t.Fatalf("message %q must not leak host path", msg)
	}
	if runCalled {
		t.Fatalf("runtime.Run must not be called when workspace is refused on restart")
	}
}

// TestCreateAgent_HostedBrokerPerProjectWorkspaceScoping verifies that on a
// hosted broker, explicit absolute workspace validation is scoped to the target
// project's own root:
//   - same-project workspace is accepted (not refused with workspace_not_permitted),
//   - sibling-project workspace (via ProjectPath, ProjectSlug, or shared storage)
//     is refused with HTTP 400 workspace_not_permitted,
//   - traversal and symlink escapes into a sibling project are refused,
//   - missing/ambiguous project fails closed even when the requested workspace
//     lies under a broker storage root.
func TestCreateAgent_HostedBrokerPerProjectWorkspaceScoping(t *testing.T) {
	setupTestScionEnv(t)

	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	projA := filepath.Join(homeDir, ".scion", "projects", "proj-a")
	projAWS := filepath.Join(projA, "workspace")
	if err := os.MkdirAll(filepath.Join(projA, ".scion"), 0o755); err != nil {
		t.Fatalf("mkdir projA: %v", err)
	}
	if err := os.MkdirAll(projAWS, 0o755); err != nil {
		t.Fatalf("mkdir projAWS: %v", err)
	}
	projB := filepath.Join(homeDir, ".scion", "projects", "proj-b")
	projBWS := filepath.Join(projB, "workspace")
	if err := os.MkdirAll(filepath.Join(projB, ".scion"), 0o755); err != nil {
		t.Fatalf("mkdir projB: %v", err)
	}
	if err := os.MkdirAll(projBWS, 0o755); err != nil {
		t.Fatalf("mkdir projBWS: %v", err)
	}
	symlinkToB := filepath.Join(projA, "escape-to-b")
	if err := os.Symlink(projBWS, symlinkToB); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	newHostedServer := func(t *testing.T, layout projectfs.Layout) (*Server, *bool) {
		t.Helper()
		runCalled := false
		rt := &runtime.MockRuntime{
			NameFunc: func() string { return "docker" },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				runCalled = true
				return "unexpected-container", nil
			},
		}
		mgr := agent.NewManager(rt)
		cfg := testServerConfig()
		cfg.BrokerID = "hosted-per-proj-broker"
		cfg.WorkstationMode = false
		cfg.ForceRuntime = "docker"
		cfg.StorageLayout = layout
		srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
		endAsyncLaunchesAtCleanup(t, srv)
		return srv, &runCalled
	}

	postCreate := func(t *testing.T, srv *Server, reqBody CreateAgentRequest) *httptest.ResponseRecorder {
		t.Helper()
		bodyBytes, err := json.Marshal(reqBody)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(string(bodyBytes)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}

	assertRefused := func(t *testing.T, w *httptest.ResponseRecorder, runCalled *bool, forbiddenSubstr string) {
		t.Helper()
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
		}
		code, msg, reason := decodeWorkspaceNotPermittedError(t, w)
		if code != api.LaunchCodeWorkspaceNotPermitted {
			t.Fatalf("code = %q, want %q", code, api.LaunchCodeWorkspaceNotPermitted)
		}
		if reason == "" || api.NormalizeWorkspaceNotPermittedReason(reason) != reason {
			t.Fatalf("reason = %q, want normalized WorkspaceNotPermittedReason", reason)
		}
		if msg != api.WorkspaceNotPermittedMessage(reason) {
			t.Fatalf("message = %q, want %q", msg, api.WorkspaceNotPermittedMessage(reason))
		}
		if forbiddenSubstr != "" && strings.Contains(msg, forbiddenSubstr) {
			t.Fatalf("message %q must not leak host path %q", msg, forbiddenSubstr)
		}
		if *runCalled {
			t.Fatalf("runtime.Run must not be called when workspace is refused")
		}
	}

	t.Run("same-project workspace passes guard", func(t *testing.T) {
		srv, _ := newHostedServer(t, projectfs.Layout{})
		// Reprovision of a non-existent agent fails later with 409 conflict,
		// proving the request cleared the workspace_not_permitted guard.
		w := postCreate(t, srv, CreateAgentRequest{
			Name:          "same-proj-agent",
			ProjectPath:   filepath.Join(projA, ".scion"),
			ProvisionOnly: true,
			Reprovision:   true,
			Config:        &CreateAgentConfig{Workspace: projAWS},
		})
		if w.Code == http.StatusBadRequest {
			code, _ := decodeError(t, w)
			if code == api.LaunchCodeWorkspaceNotPermitted {
				t.Fatalf("same-project workspace was unexpectedly refused with workspace_not_permitted: %s", w.Body.String())
			}
		}

		// Slug-dispatched (ProjectPath empty) same-project workspace also passes guard.
		w2 := postCreate(t, srv, CreateAgentRequest{
			Name:          "same-proj-slug-agent",
			ProjectSlug:   "proj-a",
			ProvisionOnly: true,
			Reprovision:   true,
			Config:        &CreateAgentConfig{Workspace: projAWS},
		})
		if w2.Code == http.StatusBadRequest {
			code, _ := decodeError(t, w2)
			if code == api.LaunchCodeWorkspaceNotPermitted {
				t.Fatalf("slug-dispatched same-project workspace was unexpectedly refused: %s", w2.Body.String())
			}
		}
	})

	t.Run("sibling-project workspace rejected via ProjectPath", func(t *testing.T) {
		srv, runCalled := newHostedServer(t, projectfs.Layout{})
		w := postCreate(t, srv, CreateAgentRequest{
			Name:        "sibling-path-agent",
			ProjectPath: filepath.Join(projA, ".scion"),
			Config:      &CreateAgentConfig{Workspace: projBWS},
		})
		assertRefused(t, w, runCalled, "proj-b")
	})

	t.Run("sibling-project workspace rejected via ProjectSlug", func(t *testing.T) {
		srv, runCalled := newHostedServer(t, projectfs.Layout{})
		w := postCreate(t, srv, CreateAgentRequest{
			Name:        "sibling-slug-agent",
			ProjectSlug: "proj-a",
			Config:      &CreateAgentConfig{Workspace: projBWS},
		})
		assertRefused(t, w, runCalled, "proj-b")
	})

	t.Run("traversal escape into sibling project rejected", func(t *testing.T) {
		srv, runCalled := newHostedServer(t, projectfs.Layout{})
		w := postCreate(t, srv, CreateAgentRequest{
			Name:        "traversal-agent",
			ProjectPath: filepath.Join(projA, ".scion"),
			Config:      &CreateAgentConfig{Workspace: filepath.Join(projA, "workspace", "..", "..", "proj-b", "workspace")},
		})
		assertRefused(t, w, runCalled, "proj-b")
	})

	t.Run("symlink escape into sibling project rejected", func(t *testing.T) {
		srv, runCalled := newHostedServer(t, projectfs.Layout{})
		w := postCreate(t, srv, CreateAgentRequest{
			Name:        "symlink-agent",
			ProjectPath: filepath.Join(projA, ".scion"),
			Config:      &CreateAgentConfig{Workspace: symlinkToB},
		})
		assertRefused(t, w, runCalled, "proj-b")
	})

	t.Run("missing project fails closed even for workspace under broker storage root", func(t *testing.T) {
		srv, runCalled := newHostedServer(t, projectfs.Layout{})
		w := postCreate(t, srv, CreateAgentRequest{
			Name:   "missing-project-agent",
			Config: &CreateAgentConfig{Workspace: projAWS},
		})
		assertRefused(t, w, runCalled, "proj-a")
	})

	t.Run("shared-storage sibling rejected and missing projectID fails closed", func(t *testing.T) {
		mountRoot := t.TempDir()
		sharedBase := filepath.Join(mountRoot, "share1", "projects")
		sharedA := filepath.Join(sharedBase, "uuid-a")
		sharedAWS := filepath.Join(sharedA, "workspace")
		sharedB := filepath.Join(sharedBase, "uuid-b")
		sharedBWS := filepath.Join(sharedB, "workspace")
		if err := os.MkdirAll(filepath.Join(sharedA, ".scion"), 0o755); err != nil {
			t.Fatalf("mkdir sharedA: %v", err)
		}
		if err := os.MkdirAll(sharedAWS, 0o755); err != nil {
			t.Fatalf("mkdir sharedAWS: %v", err)
		}
		if err := os.MkdirAll(sharedBWS, 0o755); err != nil {
			t.Fatalf("mkdir sharedBWS: %v", err)
		}

		layout := projectfs.Layout{
			Backend:     projectfs.BackendNFS,
			HostBase:    filepath.Join(mountRoot, "share1"),
			SubPathRoot: "projects",
		}
		srv, runCalled := newHostedServer(t, layout)

		// Sibling project on same share rejected.
		w := postCreate(t, srv, CreateAgentRequest{
			Name:        "shared-sibling-agent",
			ProjectSlug: "proj-a",
			ProjectID:   "uuid-a",
			Config:      &CreateAgentConfig{Workspace: sharedBWS},
		})
		assertRefused(t, w, runCalled, "uuid-b")

		// Missing ProjectID on shared layout fails closed.
		w2 := postCreate(t, srv, CreateAgentRequest{
			Name:        "shared-missing-id-agent",
			ProjectSlug: "proj-a",
			Config:      &CreateAgentConfig{Workspace: sharedAWS},
		})
		assertRefused(t, w2, runCalled, "uuid-a")
	})
}

// TestRestartAgent_HostedBrokerRefusesSiblingProjectWorkspace verifies that a
// hosted broker restart of an agent whose persisted scion-agent.json points at
// a sibling project's workspace returns HTTP 400 workspace_not_permitted.
func TestRestartAgent_HostedBrokerRefusesSiblingProjectWorkspace(t *testing.T) {
	setupTestScionEnv(t)

	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	projectDir := filepath.Join(homeDir, ".scion", "projects", "proj-a", ".scion")
	hcDir := filepath.Join(projectDir, "harness-configs", "claude")
	if err := os.MkdirAll(hcDir, 0o755); err != nil {
		t.Fatalf("mkdir hcDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: claude\nimage: dummy:latest\n"), 0o644); err != nil {
		t.Fatalf("write harness config: %v", err)
	}

	siblingWS := filepath.Join(homeDir, ".scion", "projects", "proj-b", "workspace")
	if err := os.MkdirAll(siblingWS, 0o755); err != nil {
		t.Fatalf("mkdir siblingWS: %v", err)
	}

	agentDir := filepath.Join(projectDir, "agents", "hosted-sibling-restart")
	if err := os.MkdirAll(filepath.Join(agentDir, "home"), 0o755); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}
	cfgBytes, err := json.Marshal(&api.ScionConfig{
		Harness:           "claude",
		HarnessConfig:     "claude",
		Image:             "dummy:latest",
		ExplicitWorkspace: true,
		Volumes: []api.VolumeMount{
			{Source: siblingWS, Target: "/workspace"},
		},
	})
	if err != nil {
		t.Fatalf("marshal scion-agent.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), cfgBytes, 0o644); err != nil {
		t.Fatalf("write scion-agent.json: %v", err)
	}

	runCalled := false
	rt := &runtime.MockRuntime{
		NameFunc: func() string { return "docker" },
		RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
			runCalled = true
			return "unexpected-container", nil
		},
	}
	mgr := agent.NewManager(rt)

	cfg := testServerConfig()
	cfg.BrokerID = "hosted-sibling-restart-broker"
	cfg.WorkstationMode = false
	cfg.ForceRuntime = "docker"
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	endAsyncLaunchesAtCleanup(t, srv)

	bodyBytes, err := json.Marshal(map[string]string{
		"projectPath": projectDir,
		"profile":     "local",
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/hosted-sibling-restart/restart", strings.NewReader(string(bodyBytes)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	code, msg, reason := decodeWorkspaceNotPermittedError(t, w)
	if code != api.LaunchCodeWorkspaceNotPermitted {
		t.Fatalf("code = %q, want %q", code, api.LaunchCodeWorkspaceNotPermitted)
	}
	if reason != api.WorkspaceNotPermittedReasonOutsidePermittedRoots {
		t.Fatalf("reason = %q, want %q", reason, api.WorkspaceNotPermittedReasonOutsidePermittedRoots)
	}
	if msg != api.WorkspaceNotPermittedMessage(reason) {
		t.Fatalf("message = %q, want %q", msg, api.WorkspaceNotPermittedMessage(reason))
	}
	if strings.Contains(msg, "proj-b") {
		t.Fatalf("message %q must not leak sibling project path", msg)
	}
	if runCalled {
		t.Fatalf("runtime.Run must not be called when sibling workspace is refused on restart")
	}
}

// TestCreateAgent_HostedBrokerMigratesRetiredMarkerBeforeWorkspaceCheck
// verifies that a hosted broker create request carrying an absolute project
// workspace for a pre-upgrade hub-managed project with a retired regular-file
// .scion marker triggers launch-time layout repair before workspace validation:
//   - with broker.layout_repair enabled, the marker is migrated to
//     broker-workspaces and the legitimate project workspace clears the guard;
//   - with broker.layout_repair disabled, the broker returns 412
//     retired_project_layout without modifying disk (never 400
//     workspace_not_permitted);
//   - even when broker.layout_repair migrates the marker, an out-of-root
//     absolute workspace is still refused with 400 workspace_not_permitted
//     (outside_permitted_roots).
func TestCreateAgent_HostedBrokerMigratesRetiredMarkerBeforeWorkspaceCheck(t *testing.T) {
	const (
		projSlug = "ptone-builder"
		projID   = "b396d82e-b778-46a2-a185-5f4ca65cbcad"
	)

	setupRetiredProject := func(t *testing.T) (globalDir, projDir, extScionDir string, srv *Server) {
		t.Helper()
		setupTestScionEnv(t)

		homeDir, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("UserHomeDir: %v", err)
		}
		globalDir = filepath.Join(homeDir, ".scion")
		projDir = filepath.Join(globalDir, "projects", projSlug)
		extScionDir = filepath.Join(globalDir, "project-configs", projSlug+"__b396d82e", ".scion")
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatalf("mkdir projDir: %v", err)
		}
		if err := os.MkdirAll(extScionDir, 0o755); err != nil {
			t.Fatalf("mkdir extScionDir: %v", err)
		}
		marker := "project-id: " + projID + "\nproject-name: " + projSlug + "\nproject-slug: " + projSlug + "\n"
		if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(marker), 0o644); err != nil {
			t.Fatalf("write retired marker: %v", err)
		}
		settingsYAML := "workspace_path: " + projDir + "\n"
		if err := os.WriteFile(filepath.Join(extScionDir, "settings.yaml"), []byte(settingsYAML), 0o644); err != nil {
			t.Fatalf("write settings.yaml: %v", err)
		}

		rt := &runtime.MockRuntime{
			NameFunc: func() string { return "docker" },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				return "unexpected-container", nil
			},
		}
		mgr := agent.NewManager(rt)
		cfg := testServerConfig()
		cfg.BrokerID = "hosted-retired-marker-broker"
		cfg.WorkstationMode = false
		cfg.ForceRuntime = "docker"
		srv = New(cfg, mgr, rt, config.RuntimeBuildRecord{})
		endAsyncLaunchesAtCleanup(t, srv)
		if err := srv.scanBrokerLayoutAtStartup(globalDir); err != nil {
			t.Fatalf("scanBrokerLayoutAtStartup: %v", err)
		}
		return globalDir, projDir, extScionDir, srv
	}

	postCreate := func(t *testing.T, srv *Server, reqBody CreateAgentRequest) *httptest.ResponseRecorder {
		t.Helper()
		bodyBytes, err := json.Marshal(reqBody)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(string(bodyBytes)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}

	t.Run("layout_repair enabled migrates marker and passes workspace guard", func(t *testing.T) {
		globalDir, projDir, _, srv := setupRetiredProject(t)

		// Reprovision of a non-existent agent fails later with 409 conflict,
		// proving the request migrated the marker and cleared the workspace guard.
		w := postCreate(t, srv, CreateAgentRequest{
			Name:          "coordinator",
			ProjectID:     projID,
			ProjectSlug:   projSlug,
			ProvisionOnly: true,
			Reprovision:   true,
			Config: &CreateAgentConfig{
				Workspace: projDir,
				HubAgentDefaults: &api.HubAgentDefaults{
					Experiments: []string{experiments.BrokerLayoutRepair},
				},
			},
		})
		if w.Code == http.StatusBadRequest {
			code, _, _ := decodeWorkspaceNotPermittedError(t, w)
			if code == api.LaunchCodeWorkspaceNotPermitted {
				t.Fatalf("expected retired marker to migrate and clear workspace guard, got 400 workspace_not_permitted: %s", w.Body.String())
			}
		}
		if _, err := os.Lstat(filepath.Join(projDir, ".scion")); !os.IsNotExist(err) {
			t.Fatalf("expected retired .scion marker to be removed after migration, lstat err = %v", err)
		}
		recordBytes, err := os.ReadFile(filepath.Join(globalDir, config.BrokerWorkspacesDir, projSlug))
		if err != nil {
			t.Fatalf("expected migrated broker-workspaces record: %v", err)
		}
		if strings.TrimSpace(string(recordBytes)) != projID {
			t.Fatalf("broker-workspaces record = %q, want %q", strings.TrimSpace(string(recordBytes)), projID)
		}
	})

	t.Run("layout_repair disabled returns 412 retired_project_layout without modifying disk", func(t *testing.T) {
		_, projDir, _, srv := setupRetiredProject(t)

		w := postCreate(t, srv, CreateAgentRequest{
			Name:          "coordinator",
			ProjectID:     projID,
			ProjectSlug:   projSlug,
			ProvisionOnly: true,
			Reprovision:   true,
			Config: &CreateAgentConfig{
				Workspace:        projDir,
				HubAgentDefaults: &api.HubAgentDefaults{},
			},
		})
		if w.Code != http.StatusPreconditionFailed {
			t.Fatalf("status = %d, want 412: %s", w.Code, w.Body.String())
		}
		code, msg := decodeError(t, w)
		if code != api.LaunchCodeRetiredProjectLayout {
			t.Fatalf("code = %q, want %q", code, api.LaunchCodeRetiredProjectLayout)
		}
		if !strings.Contains(msg, experiments.BrokerLayoutRepair) {
			t.Fatalf("message %q must mention experiment %s", msg, experiments.BrokerLayoutRepair)
		}
		if _, err := os.Lstat(filepath.Join(projDir, ".scion")); err != nil {
			t.Fatalf("expected retired marker to remain untouched when repair is disabled: %v", err)
		}
	})

	t.Run("out-of-root workspace still refused after marker migration", func(t *testing.T) {
		_, _, _, srv := setupRetiredProject(t)
		outsideDir := filepath.Join(t.TempDir(), "outside-host-dir")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("mkdir outsideDir: %v", err)
		}

		w := postCreate(t, srv, CreateAgentRequest{
			Name:          "coordinator",
			ProjectID:     projID,
			ProjectSlug:   projSlug,
			ProvisionOnly: true,
			Reprovision:   true,
			Config: &CreateAgentConfig{
				Workspace: outsideDir,
				HubAgentDefaults: &api.HubAgentDefaults{
					Experiments: []string{experiments.BrokerLayoutRepair},
				},
			},
		})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
		}
		code, msg, reason := decodeWorkspaceNotPermittedError(t, w)
		if code != api.LaunchCodeWorkspaceNotPermitted {
			t.Fatalf("code = %q, want %q", code, api.LaunchCodeWorkspaceNotPermitted)
		}
		if reason != api.WorkspaceNotPermittedReasonOutsidePermittedRoots {
			t.Fatalf("reason = %q, want %q", reason, api.WorkspaceNotPermittedReasonOutsidePermittedRoots)
		}
		if msg != api.WorkspaceNotPermittedMessage(reason) {
			t.Fatalf("message = %q, want %q", msg, api.WorkspaceNotPermittedMessage(reason))
		}
		if strings.Contains(msg, outsideDir) || strings.Contains(msg, "outside-host-dir") {
			t.Fatalf("message %q must not leak host path", msg)
		}
	})
}
