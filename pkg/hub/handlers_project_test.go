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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHubManagedProjectPath(t *testing.T) {
	path, err := localProjectPath("my-test-project")
	require.NoError(t, err)

	homeDir, err := os.UserHomeDir()
	require.NoError(t, err)

	// Default (no content in either dir) should resolve to projects/
	expected := filepath.Join(homeDir, ".scion", "projects", "my-test-project")
	assert.Equal(t, expected, path)
}

func TestHubManagedProjectPath_NeverFallsBackToLegacyDir(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	slug := "both-dirs-exist"
	globalDir := filepath.Join(tmpHome, ".scion")

	// projects/{slug} has no real content yet, and a pre-migration
	// ~/.scion/groves/{slug} still holds real workspace content. Before this
	// project resolved a legacy fallback here; now MigrateLegacyGlobalLayout
	// is responsible for moving any such content into projects/ at boot,
	// before this function is ever reached, so it must always resolve to
	// projects/ and never read groves/ itself.
	projectsDir := filepath.Join(globalDir, "projects", slug)
	require.NoError(t, os.MkdirAll(filepath.Join(projectsDir, ".scion"), 0755))

	grovesDir := filepath.Join(globalDir, "groves", slug)
	require.NoError(t, os.MkdirAll(grovesDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(grovesDir, "README.md"), []byte("# workspace"), 0644))

	path, err := localProjectPath(slug)
	require.NoError(t, err)
	assert.Equal(t, projectsDir, path, "should always resolve to the projects path, never the legacy directory")
}

func TestHubManagedProjectPath_UsesProjectsDirWhenEmpty(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	slug := "neither-has-content"
	globalDir := filepath.Join(tmpHome, ".scion")

	projectsDir := filepath.Join(globalDir, "projects", slug)
	require.NoError(t, os.MkdirAll(filepath.Join(projectsDir, "shared-dirs"), 0755))

	path, err := localProjectPath(slug)
	require.NoError(t, err)
	assert.Equal(t, projectsDir, path, "should resolve to the projects path even when it only contains infrastructure dirs")
}

func TestHubManagedProjectPath_EmptySlug(t *testing.T) {
	_, err := localProjectPath("")
	require.Error(t, err, "empty slug should return an error")
	assert.Contains(t, err.Error(), "slug must not be empty")
}

func TestCreateProject_HubManaged_NoGitRemote(t *testing.T) {
	srv, _ := testServer(t)

	body := CreateProjectRequest{
		Name: "Hub Managed Project",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	assert.Equal(t, "Hub Managed Project", project.Name)
	assert.Equal(t, "hub-managed-project", project.Slug)
	assert.Empty(t, project.GitRemote, "hub-managed project should have no git remote")

	// Verify the local hub-managed workspace has no .scion regular file, and
	// resolves via ~/.scion/broker-workspaces/<slug> to its external config dir.
	workspacePath, err := localProjectPath(project.Slug)
	require.NoError(t, err)

	scionEntry := filepath.Join(workspacePath, ".scion")
	_, err = os.Lstat(scionEntry)
	assert.True(t, os.IsNotExist(err), "local hub-managed project should not write a .scion file in workspace")

	configDir := config.GetProjectConfigDir(workspacePath)
	require.NotEqual(t, workspacePath, configDir, "broker workspace record should resolve to an external project config dir")
	settingsPath := filepath.Join(configDir, "settings.yaml")

	_, err = os.Stat(settingsPath)
	assert.NoError(t, err, "settings.yaml should exist for hub-managed project")

	// Cleanup
	t.Cleanup(func() {
		_ = os.RemoveAll(filepath.Dir(configDir))
		_ = os.RemoveAll(workspacePath)
	})
}

func TestCreateProject_GitBacked_NoFilesystemInit(t *testing.T) {
	srv, _ := testServer(t)

	body := CreateProjectRequest{
		Name:      "Git Project",
		GitRemote: "github.com/test/repo",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	assert.Equal(t, "github.com/test/repo", project.GitRemote)

	// Verify no filesystem was created for git-backed project
	workspacePath, err := localProjectPath(project.Slug)
	require.NoError(t, err)

	_, err = os.Stat(workspacePath)
	assert.True(t, os.IsNotExist(err), "no workspace directory should be created for git-backed projects")
}

func TestPopulateAgentConfig_HubManagedProject_SetsWorkspace(t *testing.T) {
	srv, _ := testServer(t)

	project := &store.Project{
		ID:   tid("project-hub-managed"),
		Name: "Hub Managed",
		Slug: "hub-managed",
		// No GitRemote — hub-managed project
	}

	agent := &store.Agent{
		ID:            "agent-test",
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

	expectedPath, err := localProjectPath("hub-managed")
	require.NoError(t, err)
	assert.Equal(t, expectedPath, agent.AppliedConfig.Workspace,
		"Workspace should be set for hub-managed projects")
	assert.Nil(t, agent.AppliedConfig.GitClone,
		"GitClone should not be set for hub-managed projects")
}

func TestPopulateAgentConfig_HubManagedProject_RemoteBroker_WorkspaceSet(t *testing.T) {
	srv, _ := testServer(t)

	project := &store.Project{
		ID:   "project-hub-managed-remote",
		Name: "Hub Native Remote",
		Slug: "hub-managed-remote",
		// No GitRemote — hub-managed project
	}

	agent := &store.Agent{
		ID:            "agent-remote",
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

	// populateAgentConfig sets Workspace for hub-managed projects.
	// For remote brokers, the createAgent handler later swaps this to
	// WorkspaceStoragePath. Here we verify the initial workspace is set.
	expectedPath, err := localProjectPath("hub-managed-remote")
	require.NoError(t, err)
	assert.Equal(t, expectedPath, agent.AppliedConfig.Workspace)
}

func TestPopulateAgentConfig_GitProject_NoWorkspace(t *testing.T) {
	srv, _ := testServer(t)

	project := &store.Project{
		ID:        tid("project-git"),
		Name:      "Git Project",
		Slug:      "git-project",
		GitRemote: "github.com/test/repo",
	}

	agent := &store.Agent{
		ID:            "agent-test",
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

	assert.Empty(t, agent.AppliedConfig.Workspace,
		"Workspace should not be set for git-backed projects")
	assert.NotNil(t, agent.AppliedConfig.GitClone,
		"GitClone should be set for git-backed projects")
}

// TestPopulateAgentConfig_StampsHarnessConfigID verifies that populateAgentConfig
// resolves the agent's harness-config name to a Hub record and stamps its ID and
// content hash so the broker can hydrate it from storage (§7.3 step 4). Without
// this the broker can only use harness-configs present on its local filesystem.
func TestPopulateAgentConfig_StampsHarnessConfigID(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	hcID := "a0000000-0000-0000-0000-000000000001"
	hc := &store.HarnessConfig{
		ID:          hcID,
		Name:        "claude",
		Slug:        "claude",
		Harness:     "claude",
		Scope:       store.HarnessConfigScopeGlobal,
		Status:      store.HarnessConfigStatusActive,
		ContentHash: "deadbeef",
	}
	if err := st.CreateHarnessConfig(ctx, hc); err != nil {
		t.Fatalf("create harness config: %v", err)
	}

	project := &store.Project{ID: "project-hc", Name: "HC Project", Slug: "hc-project"}
	agent := &store.Agent{
		ID: "agent-hc",
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
		},
	}

	require.NoError(t, srv.populateAgentConfig(ctx, agent, project, nil))

	if agent.AppliedConfig.HarnessConfigID != hcID {
		t.Errorf("expected HarnessConfigID %q, got %q", hcID, agent.AppliedConfig.HarnessConfigID)
	}
	if agent.AppliedConfig.HarnessConfigHash != "deadbeef" {
		t.Errorf("expected HarnessConfigHash 'deadbeef', got %q", agent.AppliedConfig.HarnessConfigHash)
	}
}

// TestPopulateAgentConfig_HarnessConfigFromTemplateDefault verifies the fallback
// path: when the agent has no explicit harness-config name, the template's
// DefaultHarnessConfig is used to resolve and stamp the harness-config ID.
func TestPopulateAgentConfig_HarnessConfigFromTemplateDefault(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	hcID := "b0000000-0000-0000-0000-000000000002"
	hc := &store.HarnessConfig{
		ID:          hcID,
		Name:        "claude-web",
		Slug:        "claude-web",
		Harness:     "claude",
		Scope:       store.HarnessConfigScopeGlobal,
		Status:      store.HarnessConfigStatusActive,
		ContentHash: "cafef00d",
	}
	if err := st.CreateHarnessConfig(ctx, hc); err != nil {
		t.Fatalf("create harness config: %v", err)
	}

	project := &store.Project{ID: "project-hc2", Name: "HC Project 2", Slug: "hc-project-2"}
	template := &store.Template{ID: "tmpl-1", Slug: "t1", DefaultHarnessConfig: "claude-web"}
	agent := &store.Agent{
		ID:            "agent-hc2",
		AppliedConfig: &store.AgentAppliedConfig{}, // no explicit harness-config
	}

	require.NoError(t, srv.populateAgentConfig(ctx, agent, project, template))

	if agent.AppliedConfig.HarnessConfigID != hcID {
		t.Errorf("expected HarnessConfigID %q from template default, got %q", hcID, agent.AppliedConfig.HarnessConfigID)
	}
	if agent.AppliedConfig.HarnessConfigHash != "cafef00d" {
		t.Errorf("expected HarnessConfigHash 'cafef00d', got %q", agent.AppliedConfig.HarnessConfigHash)
	}
}

// TestPopulateAgentConfig_NoTelemetryWrittenToRecord: create writes no
// telemetry into the agent record (ptone/scion#4222). Template telemetry is
// ignored (ptone/scion#4524), and the hub default and the project policy are
// resolved per dispatch (dispatchTelemetry), so a create without request
// telemetry leaves InlineConfig.Telemetry nil.
func TestPopulateAgentConfig_NoTelemetryWrittenToRecord(t *testing.T) {
	srv, _ := testServer(t)

	hubEnabled := true
	srv.config.TelemetryConfig = &api.TelemetryConfig{
		Enabled: &hubEnabled,
		Cloud:   &api.TelemetryCloudConfig{Endpoint: "https://hub-otel.example.com"},
	}
	tmplEnabled := true
	template := &store.Template{
		ID:   "tmpl-no-tel",
		Slug: "no-tel-template",
		AgentConfig: &api.ScionConfig{
			Telemetry: &api.TelemetryConfig{
				Enabled: &tmplEnabled,
				Cloud:   &api.TelemetryCloudConfig{Endpoint: "https://template-otel.example.com"},
			},
		},
	}
	project := &store.Project{
		ID:          "project-no-tel",
		Slug:        "no-tel-project",
		Annotations: map[string]string{projectSettingTelemetryEnabled: "false"},
	}
	agent := &store.Agent{ID: "agent-no-tel", AppliedConfig: &store.AgentAppliedConfig{}}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, template))

	if agent.AppliedConfig.InlineConfig != nil {
		assert.Nil(t, agent.AppliedConfig.InlineConfig.Telemetry,
			"neither template, hub nor project telemetry may be written into the agent record")
	}
}

// TestPopulateAgentConfig_RequesterTelemetryKept: the requester's own inline
// telemetry is kept as given; nothing (template, hub, project) is merged
// into it.
func TestPopulateAgentConfig_RequesterTelemetryKept(t *testing.T) {
	srv, _ := testServer(t)

	hubEnabled := true
	srv.config.TelemetryConfig = &api.TelemetryConfig{Enabled: &hubEnabled}
	project := &store.Project{
		ID:          "project-req-tel",
		Slug:        "req-tel-project",
		Annotations: map[string]string{projectSettingTelemetryEnabled: "true"},
	}
	disabled := false
	agent := &store.Agent{
		ID: "agent-req-tel",
		AppliedConfig: &store.AgentAppliedConfig{
			InlineConfig: &api.ScionConfig{
				Telemetry: &api.TelemetryConfig{
					Enabled: &disabled,
					Cloud:   &api.TelemetryCloudConfig{Endpoint: "https://inline-otel.example.com"},
				},
			},
		},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

	tel := agent.AppliedConfig.InlineConfig.Telemetry
	require.NotNil(t, tel)
	require.NotNil(t, tel.Enabled)
	assert.False(t, *tel.Enabled, "the project policy is not written over the requester's value")
	assert.Equal(t, "https://inline-otel.example.com", tel.Cloud.Endpoint)
}

// TestCreateAgent_HubManagedProject_ExplicitBroker_AutoLinks tests that creating an agent
// in a hub-managed project with an explicitly selected broker auto-links the broker as a
// provider, even if it wasn't previously registered as one.
func TestCreateAgent_HubManagedProject_ExplicitBroker_AutoLinks(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a runtime broker
	broker := &store.RuntimeBroker{
		ID:     tid("broker-hub-autolink"),
		Slug:   "hub-autolink-broker",
		Name:   "Hub Autolink Broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	// Create a hub-managed project (no git remote, no default broker, no providers)
	project := &store.Project{
		ID:   tid("project-hub-autolink"),
		Slug: "hub-autolink",
		Name: "Hub Autolink Project",
		// No GitRemote — hub-managed
		// No DefaultRuntimeBrokerID
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Create agent with explicit broker — this should auto-link the broker
	body := map[string]interface{}{
		"name":            "autolink-agent",
		"projectId":       project.ID,
		"runtimeBrokerId": broker.ID,
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", body)
	// The explicitly selected broker is remote and has no checkout of the
	// hub-managed project, so the create is refused (ptone/scion#5813);
	// broker resolution, and so the auto-link, runs before that refusal.
	require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "remote runtime broker cannot reach")

	// Verify the broker was auto-linked as a provider
	provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
	require.NoError(t, err, "Broker should have been auto-linked as a provider")
	assert.Equal(t, broker.ID, provider.BrokerID)
	assert.Equal(t, DevUserID, provider.LinkedBy, "the link records the linking user")

	// Verify the broker was set as the default
	updatedProject, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, broker.ID, updatedProject.DefaultRuntimeBrokerID,
		"Broker should be set as the default for the project")
}

// TestCreateProject_HubManaged_AutoProvide tests that creating a hub-managed project
// auto-links brokers with auto_provide enabled.
func TestCreateProject_HubManaged_AutoProvide(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a broker with auto_provide enabled
	broker := &store.RuntimeBroker{
		ID:          tid("broker-autoprovide"),
		Slug:        "autoprovide-broker",
		Name:        "Auto Provide Broker",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	// Create a hub-managed project via the API
	body := CreateProjectRequest{
		Name: "Auto Provide Project",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))
	assert.Empty(t, project.GitRemote, "should be hub-managed")

	// Verify the auto-provide broker was linked
	provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
	require.NoError(t, err, "Auto-provide broker should be linked as a provider")
	assert.Equal(t, "auto-provide", provider.LinkedBy)

	// Verify the broker was set as the default
	updatedProject, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, broker.ID, updatedProject.DefaultRuntimeBrokerID,
		"Auto-provide broker should be set as the default")

	// Now create an agent — should work without explicit broker
	agentBody := map[string]interface{}{
		"name":      "autoprovide-agent",
		"projectId": project.ID,
	}
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/agents", agentBody)
	// The auto-provided default broker is remote and has no checkout of the
	// hub-managed project: the create resolves to it and is then refused
	// (ptone/scion#5813).
	require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "remote runtime broker cannot reach")

	// Cleanup hub-managed project filesystem
	workspacePath, err := localProjectPath(project.Slug)
	if err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })
	}
}

// TestCreateAgent_HubManagedProject_NoProviders_NoBroker tests that creating an agent
// in a hub-managed project with no providers and no explicit broker returns an appropriate error.
func TestDeleteProject_HubManaged_RemovesFilesystem(t *testing.T) {
	srv, s := testServer(t)

	// Create a hub-managed project via the API (initializes filesystem)
	project, workspacePath := createTestHubManagedProject(t, srv, "FS Delete Test")

	// Verify filesystem exists before deletion
	_, err := os.Stat(workspacePath)
	require.NoError(t, err, "workspace should exist before deletion")

	// Delete project via API
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Verify filesystem was removed
	_, err = os.Stat(workspacePath)
	assert.True(t, os.IsNotExist(err), "workspace should be deleted from filesystem")

	// Verify project deleted from database
	ctx := context.Background()
	_, err = s.GetProject(ctx, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "project should be deleted from database")
}

// TestDeleteProject_NFSSharedDirStorage_RemovesExportTree is Phase 2 item 3
// (ptone/scion#1802): when the hub's own global settings.yaml has
// server.shared_dir_storage backend "nfs", deleting a project must remove
// that project's shared-dir tree from the NFS export via the same
// symlink-safe resolver used by creation, not just leak it.
func TestDeleteProject_NFSSharedDirStorage_RemovesExportTree(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	globalScionDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(globalScionDir, 0755))

	hostBase := filepath.Join(tmpHome, "nfs-export")
	require.NoError(t, os.MkdirAll(hostBase, 0o2775))

	settingsYAML := `schema_version: "1"
server:
  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: ` + tmpHome + `
      shares:
        - id: nfs-export
          pv_name: pv
`
	require.NoError(t, os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(settingsYAML), 0644))

	srv, s := testServer(t)
	// The hub resolves shared dirs from its in-memory server.project_storage
	// (synthesized from the settings above at startup), never per request.
	useNFSSharedDirStorage(srv, hostBase)
	project := createTestGitProject(t, srv, "NFS Delete Test", "github.com/test/nfs-delete-repo")

	// Pre-populate the project's shared-dir tree on the "export" exactly as
	// resolveSharedDirs would have, with real content inside it.
	leaf := filepath.Join(hostBase, "projects", project.ID, "shared-dirs", "scratchpad")
	require.NoError(t, os.MkdirAll(leaf, 0o2775))
	require.NoError(t, os.WriteFile(filepath.Join(leaf, "note.txt"), []byte("hello"), 0o644))

	// A sibling project's tree must survive.
	siblingID := "11111111-2222-3333-4444-555555555555"
	siblingLeaf := filepath.Join(hostBase, "projects", siblingID, "shared-dirs", "scratchpad")
	require.NoError(t, os.MkdirAll(siblingLeaf, 0o2775))
	require.NoError(t, os.WriteFile(filepath.Join(siblingLeaf, "keep.txt"), []byte("keep"), 0o644))

	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
	// The project's storage is removed in the background after the commit.
	srv.storageCleanupWG.Wait()

	_, err := os.Stat(filepath.Join(hostBase, "projects", project.ID))
	assert.True(t, os.IsNotExist(err), "the deleted project's NFS shared-dir tree must be removed")

	info, err := os.Stat(filepath.Join(siblingLeaf, "keep.txt"))
	require.NoError(t, err, "a sibling project's shared-dir tree must survive untouched")
	assert.False(t, info.IsDir())

	ctx := context.Background()
	_, err = s.GetProject(ctx, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "project should be deleted from database")
}

func TestDeleteProject_GitBacked_NoFilesystemCleanup(t *testing.T) {
	srv, s := testServer(t)

	// Create a git-backed project (no filesystem initialization)
	project := createTestGitProject(t, srv, "Git Delete Test", "github.com/test/git-delete-repo")

	// Delete project via API
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Verify project deleted from database
	ctx := context.Background()
	_, err := s.GetProject(ctx, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "project should be deleted from database")
}

func TestDeleteProject_DeleteAgents_DispatchesToBroker(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Set up a mock dispatcher to track agent deletion
	disp := &deleteDispatcher{}
	srv.SetDispatcher(disp)

	project, broker, agent1 := setupOnlineBrokerAgent(t, s, "project-del")

	// Create a second agent in the same project
	agent2 := &store.Agent{
		ID:              tid("agent-online-project-del-2"),
		Slug:            "agent-online-project-del-2-slug",
		Name:            "Agent Online project-del 2",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, agent2))

	// Delete project with force — live agents are cascade-deleted
	// (without force the delete is refused, ptone/scion#4811)
	rec := doRequest(t, srv, http.MethodDelete,
		"/api/v1/projects/"+project.ID+"?force=true", nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Verify dispatcher was called for both agents
	assert.Equal(t, 2, disp.deleteCalls,
		"DispatchAgentDelete should be called once per agent")

	// Verify project deleted from database
	_, err := s.GetProject(ctx, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Verify agents cascade-deleted from database
	_, err = s.GetAgent(ctx, agent1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetAgent(ctx, agent2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestDeleteProject_AlwaysCascadeDeletesAgents(t *testing.T) {
	srv, s := testServer(t)

	disp := &deleteDispatcher{}
	srv.SetDispatcher(disp)

	project, _, _ := setupOnlineBrokerAgent(t, s, "project-nodelflag")

	// Delete project without explicit deleteAgents param — with force,
	// agents should still be deleted (ptone/scion#4811)
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"?force=true", nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Dispatcher should have been called (cascade delete is always on)
	assert.Equal(t, 1, disp.deleteCalls,
		"DispatchAgentDelete should always be called when deleting a project")

	// Project should be deleted from database
	ctx := context.Background()
	_, err := s.GetProject(ctx, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestCreateAgent_HubManagedProject_NoProviders_NoBroker(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a hub-managed project with no providers
	project := &store.Project{
		ID:   tid("project-hub-noproviders"),
		Slug: "hub-noproviders",
		Name: "No Providers Project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	body := map[string]interface{}{
		"name":      "orphan-agent",
		"projectId": project.ID,
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", body)
	// Should fail because there are no providers and no broker specified
	assert.NotEqual(t, http.StatusCreated, rec.Code,
		"Should fail when no providers exist and no broker is specified")
}

// TestAutoLinkProviders_HubManagedProject_NoLocalPath verifies that autoLinkProviders
// does NOT set LocalPath on the provider for hub-managed projects. The hub's local
// path is not valid for remote brokers — instead, projectSlug is sent so each
// broker resolves the path on its own filesystem.
func TestAutoLinkProviders_HubManagedProject_NoLocalPath(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a broker with auto_provide enabled
	broker := &store.RuntimeBroker{
		ID:          tid("broker-localpath-auto"),
		Slug:        "localpath-auto-broker",
		Name:        "LocalPath Auto Broker",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	// Create a hub-managed project via the API — this triggers autoLinkProviders
	body := CreateProjectRequest{
		Name: "LocalPath Auto Project",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))
	assert.Empty(t, project.GitRemote, "should be hub-managed")

	// Verify the auto-linked provider does NOT have LocalPath set
	provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
	require.NoError(t, err, "Auto-provide broker should be linked as a provider")
	assert.Equal(t, "auto-provide", provider.LinkedBy)
	assert.Empty(t, provider.LocalPath,
		"LocalPath should NOT be set for hub-managed project auto-linked provider")

	// Cleanup hub-managed project filesystem
	workspacePath, err := localProjectPath(project.Slug)
	if err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })
	}
}

// TestAutoLinkProviders_GitProject_NoLocalPath verifies that autoLinkProviders
// does NOT set LocalPath on the provider for git-backed projects.
func TestAutoLinkProviders_GitProject_NoLocalPath(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a broker with auto_provide enabled
	broker := &store.RuntimeBroker{
		ID:          tid("broker-localpath-git"),
		Slug:        "localpath-git-broker",
		Name:        "LocalPath Git Broker",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	// Create a git-backed project via the API — this also triggers autoLinkProviders
	body := CreateProjectRequest{
		Name:      "LocalPath Git Project",
		GitRemote: "github.com/test/localpath-git-repo",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	// Verify the provider does NOT have LocalPath set
	provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
	require.NoError(t, err, "Auto-provide broker should be linked")
	assert.Empty(t, provider.LocalPath,
		"LocalPath should NOT be set for git-backed project providers")
}

// TestDeleteProject_HubManaged_DispatchesCleanupToBrokers verifies that deleting a
// hub-managed project dispatches CleanupProject to each provider broker (except the
// embedded/co-located broker).
func TestDeleteProject_HubManaged_DispatchesCleanupToBrokers(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a hub-managed project
	project := &store.Project{
		ID:   tid("project-cleanup-dispatch"),
		Slug: "cleanup-dispatch",
		Name: "Cleanup Dispatch Project",
		// No GitRemote — hub-managed
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Create two brokers
	broker1 := &store.RuntimeBroker{
		ID:       tid("broker-cleanup-1"),
		Slug:     "cleanup-broker-1",
		Name:     "Cleanup Broker 1",
		Status:   store.BrokerStatusOnline,
		Endpoint: "http://broker1:9800",
	}
	broker2 := &store.RuntimeBroker{
		ID:       tid("broker-cleanup-2"),
		Slug:     "cleanup-broker-2",
		Name:     "Cleanup Broker 2",
		Status:   store.BrokerStatusOnline,
		Endpoint: "http://broker2:9800",
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker1))
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker2))

	// Link both as providers
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker1.ID,
		BrokerName: broker1.Name,
		LinkedBy:   "test",
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker2.ID,
		BrokerName: broker2.Name,
		LinkedBy:   "test",
	}))

	// Set up a mock client and dispatcher
	mockClient := &mockRuntimeBrokerClient{}
	disp := NewHTTPAgentDispatcherWithClient(s, mockClient, false, slog.Default())
	srv.SetDispatcher(disp)

	// Delete project
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Verify CleanupProject was called for both brokers
	assert.Equal(t, 2, mockClient.cleanupCalls, "CleanupProject should be called for each provider broker")
	assert.Contains(t, mockClient.cleanupSlugs, "cleanup-dispatch")

	// Verify project deleted from database
	_, err := s.GetProject(ctx, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestDeleteProject_Forced_BrokerKeepsDirIsAuditedNotFailed: on a forced
// delete a remote broker that still has agents of the project keeps its
// project directory and answers the cleanup with 409. The hub logs and
// audits that as kept on that broker; the forced delete succeeds and is
// never rolled back.
func TestDeleteProject_Forced_BrokerKeepsDirIsAuditedNotFailed(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project, broker, agent := setupOnlineBrokerAgent(t, s, "forced-kept")
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		LinkedBy:   "test",
	}))
	mockClient := &mockRuntimeBrokerClient{cleanupErr: &brokerStatusError{
		StatusCode: http.StatusConflict,
		Body:       `{"error":{"code":"conflict","message":"the project still has agents on this Runtime Broker"}}`,
	}}
	srv.SetDispatcher(NewHTTPAgentDispatcherWithClient(s, mockClient, false, slog.Default()))
	logs := &syncLogBuffer{}
	srv.projectsLog = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID+"?force=true", nil)
	requireBrokerDirKeptBody(t, rec)

	_, err := s.GetProject(ctx, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "the forced delete stands")
	_, err = s.GetAgent(ctx, agent.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, 1, mockClient.cleanupCalls)

	out := logs.String()
	kept := false
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, `msg="`+projectfs.AuditMessage+`"`) && strings.Contains(l, "tree=project-dir") &&
			strings.Contains(l, "outcome=kept") && strings.Contains(l, "deleter=hub") &&
			strings.Contains(l, "project_id="+project.ID) && strings.Contains(l, "Runtime Broker "+broker.ID) {
			kept = true
		}
	}
	assert.True(t, kept, "the broker's kept project directory must be audited as kept:\n%s", out)
	assert.Contains(t, out, `msg="project directory kept on broker"`)
	assert.NotContains(t, out, "failed to cleanup project on broker", "a 409 is the kept outcome, not a failure")
}

// TestDeleteProject_HubManaged_SkipsEmbeddedBroker verifies that the embedded broker
// (co-located hub+broker) is not called for cleanup since the hub handles its own copy.
func TestDeleteProject_HubManaged_SkipsEmbeddedBroker(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a hub-managed project
	project := &store.Project{
		ID:   tid("project-cleanup-embedded"),
		Slug: "cleanup-embedded",
		Name: "Cleanup Embedded Project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Create embedded and remote brokers
	embeddedBroker := &store.RuntimeBroker{
		ID:       tid("broker-embedded"),
		Slug:     "embedded-broker",
		Name:     "Embedded Broker",
		Status:   store.BrokerStatusOnline,
		Endpoint: "http://localhost:9800",
	}
	remoteBroker := &store.RuntimeBroker{
		ID:       tid("broker-remote"),
		Slug:     "remote-broker",
		Name:     "Remote Broker",
		Status:   store.BrokerStatusOnline,
		Endpoint: "http://remote:9800",
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, embeddedBroker))
	require.NoError(t, s.CreateRuntimeBroker(ctx, remoteBroker))

	// Link both as providers
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   embeddedBroker.ID,
		BrokerName: embeddedBroker.Name,
		LinkedBy:   "test",
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   remoteBroker.ID,
		BrokerName: remoteBroker.Name,
		LinkedBy:   "test",
	}))

	// Mark embedded broker
	srv.SetEmbeddedBrokerID(embeddedBroker.ID)

	// Set up mock client and dispatcher
	mockClient := &mockRuntimeBrokerClient{}
	disp := NewHTTPAgentDispatcherWithClient(s, mockClient, false, slog.Default())
	srv.SetDispatcher(disp)

	// Delete project
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Only the remote broker should receive CleanupProject, not the embedded one
	assert.Equal(t, 1, mockClient.cleanupCalls, "CleanupProject should only be called for non-embedded brokers")
	assert.Contains(t, mockClient.cleanupSlugs, "cleanup-embedded")
}

// TestDeleteProject_GitBacked_LinkedProvider_NoCleanupDispatched verifies that
// deleting a git-backed project does NOT trigger cleanup on a broker where the
// project is linked at a local path (that directory is externally managed).
// Providers without a local path are covered by
// TestDeleteProject_GitBacked_SlugProvider_DispatchesCleanup.
func TestDeleteProject_GitBacked_LinkedProvider_NoCleanupDispatched(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a git-backed project
	project := &store.Project{
		ID:        tid("project-git-nocleanup"),
		Slug:      "git-nocleanup",
		Name:      "Git No Cleanup Project",
		GitRemote: "github.com/test/nocleanup",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Create a broker and link as provider
	broker := &store.RuntimeBroker{
		ID:       tid("broker-git-nocleanup"),
		Slug:     "git-nocleanup-broker",
		Name:     "Git NoCleanup Broker",
		Status:   store.BrokerStatusOnline,
		Endpoint: "http://broker:9800",
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		LocalPath:  "/srv/checkouts/nocleanup",
		LinkedBy:   "test",
	}))

	// Set up mock client and dispatcher
	mockClient := &mockRuntimeBrokerClient{}
	disp := NewHTTPAgentDispatcherWithClient(s, mockClient, false, slog.Default())
	srv.SetDispatcher(disp)

	// Delete project
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// CleanupProject should NOT be called for git-backed projects
	assert.Equal(t, 0, mockClient.cleanupCalls, "CleanupProject should not be called for a git project linked at a local path")
}

// TestResolveRuntimeBroker_HubManagedProject_NoLocalPath verifies that when a broker
// is auto-linked during agent creation for a hub-managed project, LocalPath is NOT
// set. Remote brokers resolve the path themselves via projectSlug.
func TestResolveRuntimeBroker_HubManagedProject_NoLocalPath(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a runtime broker (not auto-provide — will be explicitly selected)
	broker := &store.RuntimeBroker{
		ID:     tid("broker-resolve-localpath"),
		Slug:   "resolve-localpath-broker",
		Name:   "Resolve LocalPath Broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	// Create a hub-managed project with no providers
	project := &store.Project{
		ID:   tid("project-resolve-localpath"),
		Slug: "resolve-localpath",
		Name: "Resolve LocalPath Project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// Create agent with explicit broker — triggers resolveRuntimeBroker auto-link
	agentBody := map[string]interface{}{
		"name":            "resolve-localpath-agent",
		"projectId":       project.ID,
		"runtimeBrokerId": broker.ID,
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", agentBody)
	// The broker is remote and has no checkout of the hub-managed project,
	// so the create itself is refused (ptone/scion#5813); broker resolution,
	// and so the auto-link, runs before that refusal.
	require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "remote runtime broker cannot reach")

	// Verify the auto-linked provider does NOT have LocalPath set
	provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
	require.NoError(t, err, "Broker should have been auto-linked")
	assert.Equal(t, DevUserID, provider.LinkedBy, "the link records the linking user")
	assert.Empty(t, provider.LocalPath,
		"LocalPath should NOT be set when auto-linking during agent creation for hub-managed project")
}

// TestProjectRegisterPreservesProviderLocalPath verifies that re-registering a
// project from a local checkout does not overwrite an existing provider's empty
// localPath. This prevents a hub-managed git project (where agents clone from a
// URL) from being accidentally converted into a linked project.
func TestProjectRegisterPreservesProviderLocalPath(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a broker
	broker := &store.RuntimeBroker{
		ID:     tid("broker-preserve-path"),
		Name:   "Preserve Path Broker",
		Slug:   "preserve-path-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	// Step 1: Register project (creates it) — this is the initial hub-managed creation.
	// The broker is linked WITH a localPath (simulating CLI-initiated creation).
	body := map[string]interface{}{
		"name":      "preserve-path-project",
		"gitRemote": "github.com/test/preserve-path",
		"brokerId":  broker.ID,
		"path":      "/original/path/.scion",
	}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", body)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.True(t, resp.Created, "project should be newly created")
	projectID := resp.Project.ID

	// Verify provider has localPath from initial registration
	provider, err := s.GetProjectProvider(ctx, projectID, broker.ID)
	require.NoError(t, err)
	assert.Equal(t, "/original/path/.scion", provider.LocalPath,
		"newly created project should have localPath from registration")

	// Now simulate converting to hub-managed: clear localPath directly
	// (as autoLinkProviders would do, or via admin action)
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     store.BrokerStatusOnline,
		LinkedBy:   "auto-provide",
		// LocalPath intentionally empty — hub-managed provider
	}))

	// Verify localPath is now empty
	provider, err = s.GetProjectProvider(ctx, projectID, broker.ID)
	require.NoError(t, err)
	assert.Empty(t, provider.LocalPath, "provider should have no localPath after reset")

	// Step 2: Re-register from local checkout (CLI hubsync). This should NOT
	// overwrite the empty localPath with the new path.
	body2 := map[string]interface{}{
		"name":      "preserve-path-project",
		"gitRemote": "github.com/test/preserve-path",
		"brokerId":  broker.ID,
		"path":      "/new/local/checkout/.scion",
	}
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", body2)
	require.Equal(t, http.StatusOK, rec2.Code, "body: %s", rec2.Body.String())

	var resp2 RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec2.Body).Decode(&resp2))
	assert.False(t, resp2.Created, "project should already exist")

	// Verify the provider's localPath was preserved (still empty)
	provider, err = s.GetProjectProvider(ctx, projectID, broker.ID)
	require.NoError(t, err)
	assert.Empty(t, provider.LocalPath,
		"re-registration should not overwrite existing provider's empty localPath")
}

// TestCreateProject_GitBacked_RandomID verifies that projects created with a git
// remote (but no explicit ID) get random UUIDs, and that creating two projects
// for the same repository produces different IDs with serial-numbered slugs.
func TestCreateProject_GitBacked_RandomID(t *testing.T) {
	srv, _ := testServer(t)

	sshURL := "git@github.com:acme/widgets.git"
	httpsURL := "https://github.com/acme/widgets.git"

	// Create first project via SSH URL
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name:      "Widgets",
		GitRemote: sshURL,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project1 store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project1))
	assert.NotEmpty(t, project1.ID)
	assert.Equal(t, "widgets", project1.Slug)

	// Create second project via HTTPS URL (same repo) — should create a NEW project
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name:      "Widgets",
		GitRemote: httpsURL,
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project2 store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project2))
	assert.NotEmpty(t, project2.ID)
	assert.NotEqual(t, project1.ID, project2.ID, "two projects for same URL should have different IDs")
	assert.Equal(t, "widgets-1", project2.Slug, "second project should get serial-numbered slug")
	assert.Equal(t, "Widgets (1)", project2.Name, "second project should get serial display name")
}

// TestCreateProject_NoGitRemote_RandomID verifies that projects without a git
// remote get a random UUID.
func TestCreateProject_NoGitRemote_RandomID(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name: "No Remote Project",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))
	assert.NotEmpty(t, project.ID)
}

// TestRegisterProject_GitBacked_RandomID verifies that the register endpoint
// assigns a random UUID (not deterministic) to projects created from a git remote.
func TestRegisterProject_GitBacked_RandomID(t *testing.T) {
	srv, _ := testServer(t)

	gitRemote := "git@github.com:acme/gadgets.git"

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name:      "Gadgets",
		GitRemote: gitRemote,
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.NotEmpty(t, resp.Project.ID)
	assert.True(t, resp.Created)

	// ID should NOT be the deterministic hash — it should be a random UUID
	deterministicID := util.HashProjectID(util.NormalizeGitRemote(gitRemote))
	assert.NotEqual(t, deterministicID, resp.Project.ID, "registered project ID should be random, not deterministic")
}

// TestDeleteProject_CascadesEnvVarsSecretsHarnessConfigs verifies that deleting a
// project removes all project-scoped env vars, secrets, and harness configs.
func TestDeleteProject_CascadesEnvVarsSecretsHarnessConfigs(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := createTestGitProject(t, srv, "Cascade Resources Test", "github.com/test/cascade-resources")

	// Create project-scoped env vars
	require.NoError(t, s.CreateEnvVar(ctx, &store.EnvVar{
		ID: api.NewUUID(), Key: "LOG_LEVEL", Value: "debug",
		Scope: store.ScopeProject, ScopeID: project.ID,
	}))
	require.NoError(t, s.CreateEnvVar(ctx, &store.EnvVar{
		ID: api.NewUUID(), Key: "REGION", Value: "us-east-1",
		Scope: store.ScopeProject, ScopeID: project.ID,
	}))

	// Create project-scoped secrets
	require.NoError(t, s.CreateSecret(ctx, &store.Secret{
		ID: api.NewUUID(), Key: "API_KEY", EncryptedValue: "enc-val-1",
		Scope: store.ScopeProject, ScopeID: project.ID, Version: 1,
	}))

	// Create project-scoped harness config
	require.NoError(t, s.CreateHarnessConfig(ctx, &store.HarnessConfig{
		ID: api.NewUUID(), Name: "project-hc", Slug: "project-hc",
		Harness: "claude", Scope: store.ScopeProject, ScopeID: project.ID,
		Status: store.HarnessConfigStatusActive,
	}))

	// Create project-scoped templates
	require.NoError(t, s.CreateTemplate(ctx, &store.Template{
		ID: api.NewUUID(), Name: "project-tmpl", Slug: "project-tmpl",
		Harness: "claude", Scope: store.ScopeProject, ScopeID: project.ID,
		Status: store.TemplateStatusActive,
	}))

	// Also create a hub-scoped env var that should NOT be deleted
	hubEnvVarID := api.NewUUID()
	require.NoError(t, s.CreateEnvVar(ctx, &store.EnvVar{
		ID: hubEnvVarID, Key: "GLOBAL_VAR", Value: "keep-me",
		Scope: store.ScopeHub, ScopeID: "test-hub-id",
	}))

	// Verify resources exist before deletion
	envVars, err := s.ListEnvVars(ctx, store.EnvVarFilter{Scope: store.ScopeProject, ScopeID: project.ID})
	require.NoError(t, err)
	assert.Len(t, envVars, 2)

	secrets, err := s.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeProject, ScopeID: project.ID})
	require.NoError(t, err)
	assert.Len(t, secrets, 1)

	// Delete project via API
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Verify project-scoped env vars were deleted
	envVars, err = s.ListEnvVars(ctx, store.EnvVarFilter{Scope: store.ScopeProject, ScopeID: project.ID})
	require.NoError(t, err)
	assert.Empty(t, envVars, "project env vars should be cascade deleted")

	// Verify project-scoped secrets were deleted
	secrets, err = s.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeProject, ScopeID: project.ID})
	require.NoError(t, err)
	assert.Empty(t, secrets, "project secrets should be cascade deleted")

	// Verify project-scoped harness configs were deleted
	hcResult, err := s.ListHarnessConfigs(ctx, store.HarnessConfigFilter{Scope: store.ScopeProject, ScopeID: project.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, hcResult.Items, "project harness configs should be cascade deleted")

	// Verify project-scoped templates were deleted
	tmplResult, err := s.ListTemplates(ctx, store.TemplateFilter{Scope: store.ScopeProject, ScopeID: project.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, tmplResult.Items, "project templates should be cascade deleted")

	// Verify hub-scoped env var was NOT deleted
	hubVars, err := s.ListEnvVars(ctx, store.EnvVarFilter{Scope: store.ScopeHub, ScopeID: "test-hub-id"})
	require.NoError(t, err)
	assert.Len(t, hubVars, 1, "hub-scoped env var should not be affected")
}

// TestDeleteProject_CleansUpProjectConfigsDir verifies that deleting a project
// removes the ~/.scion/project-configs/<slug>__<short-uuid>/ directory.
func TestDeleteProject_CleansUpProjectConfigsDir(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := createTestGitProject(t, srv, "Config Cleanup Test", "github.com/test/config-cleanup-repo")

	// Create the project-configs directory that would exist in workstation mode
	marker := &config.ProjectMarker{
		ProjectID:   project.ID,
		ProjectSlug: project.Slug,
	}
	extPath, err := marker.ExternalProjectPath()
	require.NoError(t, err)

	// Create the directory structure: ~/.scion/project-configs/<slug>__<uuid>/.scion/
	require.NoError(t, os.MkdirAll(extPath, 0755))
	// Also create an agents/ sibling directory
	agentsDir := filepath.Join(filepath.Dir(extPath), "agents", "test-agent", "home")
	require.NoError(t, os.MkdirAll(agentsDir, 0755))

	projectConfigDir := filepath.Dir(extPath)
	t.Cleanup(func() { _ = os.RemoveAll(projectConfigDir) })

	// Verify directory exists before deletion
	_, err = os.Stat(projectConfigDir)
	require.NoError(t, err, "project-configs dir should exist before deletion")

	// Delete project via API
	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+project.ID, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)

	// Verify project-configs directory was removed
	_, err = os.Stat(projectConfigDir)
	assert.True(t, os.IsNotExist(err), "project-configs dir should be removed after project deletion")

	// Verify project deleted from database
	_, err = s.GetProject(ctx, project.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestProjectRegister_CreatesMembershipGroup verifies that registering a new project
// automatically creates a membership group with the caller as owner.
func TestProjectRegister_CreatesMembershipGroup(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name:      "Membership Test",
		GitRemote: "https://github.com/test/membership-test.git",
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.True(t, resp.Created)

	// Members group should exist
	membersSlug := "project:" + resp.Project.Slug + ":members"
	group, err := s.GetGroupBySlug(ctx, membersSlug)
	require.NoError(t, err, "members group should have been created")
	assert.Equal(t, resp.Project.ID, group.ProjectID)

	// The dev user should be a flat collaboration member (no role=owner semantics, ptone/scion#2723)
	members, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)
	require.Len(t, members, 1, "should have exactly one member (the creator)")
	assert.Equal(t, DevUserID, members[0].MemberID)
	assert.Equal(t, store.GroupMemberRoleMember, members[0].Role)
}

// TestProjectRegister_ExistingProject_BackfillsGroupWithoutAddingCaller
// verifies that registering against an existing project (linking) backfills
// the membership group for projects created before group support was added,
// but does not grant the calling/linking identity membership in that group —
// group membership continues to reflect the project's own ownership records,
// not who happened to resolve it via register.
func TestProjectRegister_ExistingProject_BackfillsGroupWithoutAddingCaller(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a project directly in the store (simulating one created before
	// membership group support was added — no group exists yet), with its
	// canonical project-owner role binding for the original creator.
	creatorID := tid("original-creator-id")
	permSeedUser(t, ctx, s, creatorID)
	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Pre-Existing Project",
		Slug:      "pre-existing-project",
		GitRemote: "github.com/test/pre-existing",
		CreatedBy: creatorID,
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, srv.createProjectOwnerRoleBinding(ctx, project.ID, creatorID))

	// Verify no members group exists yet
	_, err := s.GetGroupBySlug(ctx, "project:"+project.Slug+":members")
	require.ErrorIs(t, err, store.ErrNotFound, "members group should not exist yet")

	// Register (link) via the API, as an identity authorized to update this
	// project (the default test identity is a hub super-admin) — this should
	// backfill the group.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:   project.ID,
		Name: project.Name,
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.False(t, resp.Created, "should find existing project")

	// Members group should now exist
	membersSlug := "project:" + project.Slug + ":members"
	group, err := s.GetGroupBySlug(ctx, membersSlug)
	require.NoError(t, err, "members group should have been created on link")
	assert.Equal(t, project.ID, group.ProjectID)

	// Only the original creator (who holds the project role binding) should be
	// synced as a collaboration member — the caller who merely linked the
	// already-existing project is not granted membership.
	members, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)

	memberRoles := make(map[string]string)
	for _, m := range members {
		memberRoles[m.MemberID] = m.Role
	}
	assert.Equal(t, store.GroupMemberRoleMember, memberRoles[creatorID], "original creator should be synced as a flat member")
	_, devAdded := memberRoles[DevUserID]
	assert.False(t, devAdded, "linking caller should not be granted membership")
}

// ==========================================================================
// Register-existing-project authorization
//
// Register both creates new projects and resolves + mutates existing ones
// (by client-supplied id, slug, or git remote). The create path is gated by
// hub-scope project.create; the resolve-existing path additionally requires
// project-update authorization on the resolved project before any mutation
// (group backfill, provider link, default-broker set). These tests cover
// that additional gate.
// ==========================================================================

// TestProjectRegister_ExistingProject_DeniesNonMemberWithoutBroker verifies
// that a hub member who holds only the hub-scope project.create permission,
// and has no binding on a specific existing project, is denied when register
// resolves that project by ID — and that no membership is granted as a
// side effect of the denied request.
func TestProjectRegister_ExistingProject_DeniesNonMemberWithoutBroker(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID: tid("register-authz-owner-1"), Email: "register-owner-1@test.com",
		DisplayName: "Owner", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	project := &store.Project{
		ID: tid("register-authz-project-1"), Name: "Other's Project", Slug: "others-project-1",
		OwnerID: owner.ID, CreatedBy: owner.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)

	membersSlug := "project:" + project.Slug + ":members"
	group, err := s.GetGroupBySlug(ctx, membersSlug)
	require.NoError(t, err)
	membersBefore, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)

	other := &store.User{
		ID: tid("register-authz-other-1"), Email: "register-other-1@test.com",
		DisplayName: "Other Member", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, other))
	ensureHubMembership(ctx, s, other.ID) // grants hub-scope project.create only

	rec := doRequestAsUser(t, srv, other, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:   project.ID,
		Name: project.Name,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code,
		"member with no binding on an existing project should be denied register; body: %s", rec.Body.String())

	// No membership change on the target project's group.
	membersAfter, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)
	assert.Len(t, membersAfter, len(membersBefore), "denied register must not change group membership")
	for _, m := range membersAfter {
		assert.NotEqual(t, other.ID, m.MemberID, "denied caller must not be added to the project's members group")
	}
}

// TestProjectRegister_ExistingProject_DeniesNonMemberWithBroker verifies that
// the same deny holds when a brokerId is included in the request, and that no
// provider row or default-broker assignment lands as a result of the denied
// request.
func TestProjectRegister_ExistingProject_DeniesNonMemberWithBroker(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID: tid("register-authz-owner-2"), Email: "register-owner-2@test.com",
		DisplayName: "Owner", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	project := &store.Project{
		ID: tid("register-authz-project-2"), Name: "Other's Project 2", Slug: "others-project-2",
		OwnerID: owner.ID, CreatedBy: owner.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)

	broker := &store.RuntimeBroker{
		ID: tid("register-authz-broker-1"), Name: "Register Authz Broker", Slug: "register-authz-broker-1",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	other := &store.User{
		ID: tid("register-authz-other-2"), Email: "register-other-2@test.com",
		DisplayName: "Other Member", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, other))
	ensureHubMembership(ctx, s, other.ID) // grants hub-scope project.create only

	rec := doRequestAsUser(t, srv, other, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:       project.ID,
		Name:     project.Name,
		BrokerID: broker.ID,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code,
		"member with no binding on an existing project should be denied register; body: %s", rec.Body.String())

	// No provider row was created for the target project.
	_, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "denied register must not link the broker as a provider")

	// The project's default runtime broker must remain unset.
	stored, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.DefaultRuntimeBrokerID, "denied register must not set a default runtime broker")

	// No membership change either.
	membersSlug := "project:" + project.Slug + ":members"
	group, err := s.GetGroupBySlug(ctx, membersSlug)
	require.NoError(t, err)
	members, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)
	for _, m := range members {
		assert.NotEqual(t, other.ID, m.MemberID, "denied caller must not be added to the project's members group")
	}
}

// TestProjectRegister_ExistingProject_OwnerCanLinkBroker verifies that the
// project owner registering/linking their own already-existing project still
// succeeds: the broker is linked as a provider and the default runtime
// broker is set.
func TestProjectRegister_ExistingProject_OwnerCanLinkBroker(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID: tid("register-authz-owner-3"), Email: "register-owner-3@test.com",
		DisplayName: "Owner", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	project := &store.Project{
		ID: tid("register-authz-project-3"), Name: "My Own Project", Slug: "my-own-project-3",
		OwnerID: owner.ID, CreatedBy: owner.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)

	broker := &store.RuntimeBroker{
		ID: tid("register-authz-broker-2"), Name: "Owner Link Broker", Slug: "owner-link-broker-2",
		Status: store.BrokerStatusOnline, CreatedBy: owner.ID,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	rec := doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:       project.ID,
		Name:     project.Name,
		BrokerID: broker.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, "project owner should be able to link a broker to their own project; body: %s", rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.False(t, resp.Created, "should find existing project")

	provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
	require.NoError(t, err, "owner's broker link should create a provider row")
	assert.Equal(t, broker.ID, provider.BrokerID)
	assert.Equal(t, owner.ID, provider.LinkedBy, "the link records the linking user")

	stored, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, broker.ID, stored.DefaultRuntimeBrokerID, "owner's broker link should set the default runtime broker")
}

// TestProjectRegister_NewProject_MemberWithCreateSucceeds verifies that a hub
// member holding only hub-scope project.create (not hub-admin/super-admin)
// can still register a brand-new project. This is the create path, which
// this gate must not regress.
func TestProjectRegister_NewProject_MemberWithCreateSucceeds(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	member := &store.User{
		ID: tid("register-authz-newproject-member"), Email: "register-newproject-member@test.com",
		DisplayName: "New Project Member", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, member))
	ensureHubMembership(ctx, s, member.ID) // grants hub-scope project.create only

	rec := doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name:      "Brand New Member Project",
		GitRemote: "https://github.com/test/register-authz-newproject",
	})
	require.Equal(t, http.StatusOK, rec.Code, "member with project.create should be able to register a new project; body: %s", rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Created, "expected a new project to be created")
	assert.Equal(t, member.ID, resp.Project.OwnerID)
}

// TestProjectRegister_GitRemoteMatch_DeniedFallsThroughToNewCallerOwnedProject
// verifies that when register resolves an existing project only via an
// INCIDENTAL single git-remote match (not an explicit id), and the caller
// cannot update that project, register does not 403 — this is a legitimate
// hub link/sync/provide flow, and GetProjectsByGitRemote already supports
// more than one project sharing a remote. Instead it falls through to the
// ordinary create-new-project path and provisions a new, caller-owned
// project carrying the same git remote, running the full create path (quota
// reservation and owner role binding included), and never mutates or
// describes the other user's project in the response.
func TestProjectRegister_GitRemoteMatch_DeniedFallsThroughToNewCallerOwnedProject(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID: tid("register-authz-gitremote-owner"), Email: "register-gitremote-owner@test.com",
		DisplayName: "Owner", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	remote := "github.com/test/register-authz-gitremote-fallthrough"
	existing := &store.Project{
		ID: tid("register-authz-gitremote-existing"), Name: "Existing Remote Project", Slug: "register-authz-gitremote-existing",
		GitRemote: util.NormalizeGitRemote(remote), OwnerID: owner.ID, CreatedBy: owner.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, existing))
	srv.seedProjectCreatorMembership(ctx, existing)

	membersSlug := "project:" + existing.Slug + ":members"
	group, err := s.GetGroupBySlug(ctx, membersSlug)
	require.NoError(t, err)
	membersBefore, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)

	other := seedHubMemberNoProjects(t, s, "register-authz-gitremote-other") // grants hub-scope project.create only

	rec := doRequestAsUser(t, srv, other, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name:      "New Project Same Remote",
		GitRemote: remote,
	})
	require.Equal(t, http.StatusOK, rec.Code,
		"a denied incidental git-remote match must fall through to create, not 403; body: %s", rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Created, "expected a new project to be created")
	assert.NotEqual(t, existing.ID, resp.Project.ID, "the new project must not be the other user's existing project")
	assert.Equal(t, other.ID, resp.Project.OwnerID, "the new project must be owned by the caller")
	assert.Equal(t, util.NormalizeGitRemote(remote), resp.Project.GitRemote)
	assert.Empty(t, resp.Matches, "the response must not describe or list the other user's existing project")

	// The other user's existing project is untouched.
	membersAfter, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)
	assert.Len(t, membersAfter, len(membersBefore), "the other user's project group must be unchanged")
	for _, m := range membersAfter {
		assert.NotEqual(t, other.ID, m.MemberID, "the caller must not be added to the other user's project")
	}

	// The new project ran the full create path: the caller has an owner role
	// binding on it (createProjectOwnerRoleBinding), not just a bare row.
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, other.ID)
	require.NoError(t, err)
	var foundOwnerBinding bool
	for _, rb := range bindings {
		if rb.ScopeType == store.RoleScopeProject && rb.ScopeID == resp.Project.ID {
			foundOwnerBinding = true
		}
	}
	assert.True(t, foundOwnerBinding, "the caller should hold a role binding on their new project")
}

// TestProjectRegister_SlugMatch_DeniesNonMemberWithoutBroker verifies that a
// denied match via the slug/global-project lookup (no git remote, name
// matches an existing project's slug) still 403s outright rather than
// falling through to create — this is a known, documented limitation for
// this change: it does not broaden member registration against the global
// project.
func TestProjectRegister_SlugMatch_DeniesNonMemberWithoutBroker(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID: tid("register-authz-slug-owner"), Email: "register-slug-owner@test.com",
		DisplayName: "Owner", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	name := "Register Authz Slug Project"
	project := &store.Project{
		ID: tid("register-authz-slug-project"), Name: name, Slug: api.Slugify(name),
		OwnerID: owner.ID, CreatedBy: owner.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)

	other := seedHubMemberNoProjects(t, s, "register-authz-slug-other") // grants hub-scope project.create only

	rec := doRequestAsUser(t, srv, other, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name: name, // no id, no gitRemote -> resolves via slug lookup
	})
	assert.Equal(t, http.StatusForbidden, rec.Code,
		"a denied slug/global-project match must still 403 (known limitation, not fixed here); body: %s", rec.Body.String())
}

// TestProjectRegister_ExistingProject_DeprecatedBrokerFlow_DeniesNonMember
// pins that the project-update authz gate short-circuits BEFORE the
// deprecated embedded-broker flow runs: a caller who cannot update the
// resolved existing project is denied even when the request also carries an
// embedded broker payload, and no broker is created/mutated as a result.
//
// NOTE: this only pins the gate short-circuit. A separate, pre-existing
// ownership question in the embedded-broker flow itself (when the caller CAN
// update the project) is out of scope here and tracked elsewhere.
func TestProjectRegister_ExistingProject_DeprecatedBrokerFlow_DeniesNonMember(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID: tid("register-authz-embedded-owner"), Email: "register-embedded-owner@test.com",
		DisplayName: "Owner", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	project := &store.Project{
		ID: tid("register-authz-embedded-project"), Name: "Embedded Broker Project", Slug: "register-authz-embedded-project",
		OwnerID: owner.ID, CreatedBy: owner.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)

	brokerName := "register-authz-embedded-broker"
	other := seedHubMemberNoProjects(t, s, "register-authz-embedded-other") // grants hub-scope project.create only

	rec := doRequestAsUser(t, srv, other, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		ID:   project.ID,
		Name: project.Name,
		Broker: &RegisterProjectBrokerInfo{
			Name:    brokerName,
			Version: "1.0.0",
		},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code,
		"denied caller must not reach the embedded-broker flow; body: %s", rec.Body.String())

	_, err := s.GetRuntimeBrokerByName(ctx, brokerName)
	assert.ErrorIs(t, err, store.ErrNotFound, "denied register must not create a broker via the embedded-broker flow")

	assert.NotContains(t, rec.Body.String(), "secretKey", "denied register must not return a broker secret")
}

// ==========================================================================
// POST /api/v1/projects (createProject) — client-supplied-ID idempotency
//
// createProject's client-supplied-ID branch resolves an existing project the
// same way register does, and runs the same group-backfill sink. It needs
// the identical project-update authz gate before any mutation, and must not
// grant the caller membership on a project that already exists.
// ==========================================================================

// TestProjectCreate_ExistingID_DeniesNonMemberWithoutBinding verifies that a
// hub member who holds only hub-scope project.create, and has no binding on
// a specific existing project, is denied when createProject's idempotent
// client-supplied-ID branch resolves that project — and that no membership
// or owner role binding is granted as a side effect of the denied request.
func TestProjectCreate_ExistingID_DeniesNonMemberWithoutBinding(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID: tid("create-authz-owner-1"), Email: "create-owner-1@test.com",
		DisplayName: "Owner", Role: store.UserRoleMember, Status: "active", Created: time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	project := &store.Project{
		ID: tid("create-authz-project-1"), Name: "Other's Project", Slug: "create-authz-others-project-1",
		OwnerID: owner.ID, CreatedBy: owner.ID, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	srv.seedProjectCreatorMembership(ctx, project)

	membersSlug := "project:" + project.Slug + ":members"
	group, err := s.GetGroupBySlug(ctx, membersSlug)
	require.NoError(t, err)
	membersBefore, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)

	other := seedHubMemberNoProjects(t, s, "create-authz-other-1") // grants hub-scope project.create only

	rec := doRequestAsUser(t, srv, other, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		ID:   project.ID,
		Name: project.Name,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code,
		"member with no binding on an existing project should be denied create's idempotent resolve; body: %s", rec.Body.String())

	// No membership change on the target project's group.
	membersAfter, err := s.GetGroupMembers(ctx, group.ID)
	require.NoError(t, err)
	assert.Len(t, membersAfter, len(membersBefore), "denied create must not change group membership")
	for _, m := range membersAfter {
		assert.NotEqual(t, other.ID, m.MemberID, "denied caller must not be added to the project's members group")
	}

	// No owner role binding was created for the denied caller on this project.
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, other.ID)
	require.NoError(t, err)
	for _, rb := range bindings {
		assert.False(t, rb.ScopeType == store.RoleScopeProject && rb.ScopeID == project.ID,
			"denied caller must not receive any role binding on the target project; got %+v", rb)
	}
}

// TestProjectCreate_ExistingID_OwnerIdempotentSucceeds verifies that the
// create-new-project path still works for a hub member holding only
// project.create, and that the SAME member re-POSTing with the same
// client-supplied ID (now their own already-existing project) still
// succeeds idempotently.
func TestProjectCreate_ExistingID_OwnerIdempotentSucceeds(t *testing.T) {
	srv, s := testServer(t)

	member := seedHubMemberNoProjects(t, s, "create-authz-idem-owner") // grants hub-scope project.create only

	projectID := tid("create-authz-idem-project")
	body := CreateProjectRequest{
		ID:   projectID,
		Name: "Idempotent Owner Project",
	}

	rec1 := doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec1.Code, "member with project.create should be able to create a new project; body: %s", rec1.Body.String())

	var project1 store.Project
	require.NoError(t, json.NewDecoder(rec1.Body).Decode(&project1))
	assert.Equal(t, projectID, project1.ID)
	assert.Equal(t, member.ID, project1.OwnerID)

	// Re-POST with the same client-supplied ID, as the same (owning) member.
	rec2 := doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusOK, rec2.Code, "owner's idempotent re-create of their own project should succeed; body: %s", rec2.Body.String())

	var project2 store.Project
	require.NoError(t, json.NewDecoder(rec2.Body).Decode(&project2))
	assert.Equal(t, project1.ID, project2.ID)
}

// TestCreateProjectMembersGroup_OwnerNotInStore verifies that when the project
// owner does not yet exist in the users table (e.g. legacy proxy auth on a
// fresh Postgres deployment), the members group is still created. The group
// never carries an OwnerID (ptone/scion#2599), so there is no FK to violate.
func TestCreateProjectMembersGroup_OwnerNotInStore(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Create a project whose OwnerID is a valid UUID but has no corresponding
	// user record — simulating the fresh-deployment proxy-auth scenario described
	// in issue #434.
	ghostOwnerID := api.NewUUID()
	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Ghost Owner Project",
		Slug:      "ghost-owner-project",
		CreatedBy: ghostOwnerID,
		OwnerID:   ghostOwnerID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	// createProjectMembersGroup must succeed even though the owner user
	// does not exist.
	srv.createProjectMembersGroup(ctx, project)

	// The members group must still have been created.
	membersSlug := "project:" + project.Slug + ":members"
	group, err := s.GetGroupBySlug(ctx, membersSlug)
	require.NoError(t, err, "members group should have been created despite missing owner")
	assert.Equal(t, project.ID, group.ProjectID)
	assert.Empty(t, group.OwnerID, "members group never carries an OwnerID")
}

// =============================================================================
// Git-Workspace Hybrid (Shared Workspace Mode) Tests
// =============================================================================

func TestCreateProject_SharedWorkspace_SetsLabelAndInitFilesystem(t *testing.T) {
	srv, _ := testServer(t)

	// Create a local git repo to serve as the clone source
	sourceDir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = sourceDir
		require.NoError(t, cmd.Run(), "git %v", args)
	}

	allowLocalCloneFixture(t, sourceDir)

	body := CreateProjectRequest{
		Name:          "Shared WS Project",
		GitRemote:     "github.com/test/shared-ws",
		WorkspaceMode: "shared",
		Labels: map[string]string{
			"scion.dev/clone-url":      sourceDir,
			"scion.dev/default-branch": "master",
		},
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	assert.Equal(t, "github.com/test/shared-ws", project.GitRemote)
	assert.Equal(t, store.WorkspaceModeShared, project.Labels[store.LabelWorkspaceMode],
		"shared workspace label should be set")
	assert.True(t, project.IsSharedWorkspace(), "project should report as shared workspace")

	// Verify workspace was cloned (it's a git repo)
	workspacePath, err := localProjectPath(project.Slug)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })

	assert.True(t, util.IsGitRepoDir(workspacePath), "workspace should be a git repo")

	// Verify .scion directory was seeded
	scionDir := filepath.Join(workspacePath, ".scion")
	_, err = os.Stat(scionDir)
	assert.NoError(t, err, ".scion directory should exist for shared-workspace project")
}

// TestCreateProject_GitNoExplicitMode_NoWorkspaceLabel verifies that a git
// project created WITHOUT an explicit WorkspaceMode field does not receive a
// workspace-mode label. The downstream ResolveWorkspaceSharingMode defaults
// empty labels to shared-plain, which is the backward-compatible behavior for
// projects that predate workspace-mode support.
func TestCreateProject_GitNoExplicitMode_NoWorkspaceLabel(t *testing.T) {
	srv, _ := testServer(t)

	body := CreateProjectRequest{
		Name:      "No Mode Git Project",
		GitRemote: "github.com/test/no-mode",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	assert.Empty(t, project.Labels[store.LabelWorkspaceMode],
		"git project without explicit workspace mode should not have label")
	assert.False(t, project.IsSharedWorkspace())
}

// TestCreateProject_ExplicitPerAgent_StampsLabel verifies that creating a git
// project with WorkspaceMode: "per-agent" correctly persists the
// scion.dev/workspace-mode label so downstream dispatch resolves
// clone-per-agent instead of defaulting to shared-plain.
func TestCreateProject_ExplicitPerAgent_StampsLabel(t *testing.T) {
	srv, _ := testServer(t)

	body := CreateProjectRequest{
		Name:          "Per-Agent Git Project",
		GitRemote:     "github.com/test/per-agent",
		WorkspaceMode: "per-agent",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	assert.Equal(t, store.WorkspaceModePerAgent, project.Labels[store.LabelWorkspaceMode],
		"per-agent label should be stamped when workspace mode is explicitly set")
	assert.False(t, project.IsSharedWorkspace(), "per-agent project should not report as shared workspace")
	assert.False(t, project.IsWorktreePerAgent(), "per-agent project should not report as worktree-per-agent")
}

func TestCreateProject_WorktreePerAgent_StampsLabel(t *testing.T) {
	srv, _ := testServer(t)

	body := CreateProjectRequest{
		Name:          "Worktree Project",
		GitRemote:     "github.com/test/worktree",
		WorkspaceMode: "worktree-per-agent",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	assert.Equal(t, store.WorkspaceModeWorktreePerAgent, project.Labels[store.LabelWorkspaceMode],
		"worktree-per-agent label should be stamped")
	assert.True(t, project.IsWorktreePerAgent(), "project should report as worktree-per-agent")
	assert.False(t, project.IsSharedWorkspace(), "project should not report as shared workspace")
}

func TestCreateProject_WorktreePerAgent_NonGit_Rejected(t *testing.T) {
	srv, _ := testServer(t)

	body := CreateProjectRequest{
		Name:          "Non-Git Worktree",
		WorkspaceMode: "worktree-per-agent",
	}

	// Design #2703 §2.4: worktree-per-agent requires a git remote (it was
	// silently ignored before).
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "requires a git remote")
}

func TestPopulateAgentConfig_SharedWorkspace_SetsWorkspaceNotClone(t *testing.T) {
	srv, _ := testServer(t)

	project := &store.Project{
		ID:        tid("project-shared-ws"),
		Name:      "Shared WS",
		Slug:      "shared-ws",
		GitRemote: "github.com/test/shared",
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
		},
	}

	agent := &store.Agent{
		ID:            "agent-shared",
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

	expectedPath, err := localProjectPath("shared-ws")
	require.NoError(t, err)
	assert.Equal(t, expectedPath, agent.AppliedConfig.Workspace,
		"Workspace should be set for shared-workspace git projects")
	assert.Nil(t, agent.AppliedConfig.GitClone,
		"GitClone should NOT be set for shared-workspace git projects")
}

func TestPopulateAgentConfig_SharedWorkspace_DefaultsBranch(t *testing.T) {
	srv, _ := testServer(t)

	// Shared-workspace project with explicit default branch label
	project := &store.Project{
		ID:        "project-shared-branch",
		Name:      "Shared Branch",
		Slug:      "shared-branch",
		GitRemote: "github.com/test/shared-branch",
		Labels: map[string]string{
			store.LabelWorkspaceMode:   store.WorkspaceModeShared,
			"scion.dev/default-branch": "develop",
		},
	}

	agent := &store.Agent{
		ID:            "agent-branch-test",
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

	assert.Equal(t, "develop", agent.AppliedConfig.Branch,
		"Branch should default to project's default-branch label for shared workspace")

	// When branch is already set, it should not be overridden
	agent2 := &store.Agent{
		ID:            "agent-branch-test-2",
		AppliedConfig: &store.AgentAppliedConfig{Branch: "custom-branch"},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent2, project, nil))

	assert.Equal(t, "custom-branch", agent2.AppliedConfig.Branch,
		"Explicit branch should not be overridden by shared workspace default")

	// Without default-branch label, should default to "main"
	projectNoLabel := &store.Project{
		ID:        "project-shared-nolabel",
		Name:      "No Label",
		Slug:      "shared-nolabel",
		GitRemote: "github.com/test/nolabel",
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
		},
	}

	agent3 := &store.Agent{
		ID:            "agent-branch-test-3",
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent3, projectNoLabel, nil))

	assert.Equal(t, "main", agent3.AppliedConfig.Branch,
		"Branch should default to 'main' when no default-branch label is set")
}

func TestPopulateAgentConfig_WorktreePerAgent_SetsCloneNotWorkspace(t *testing.T) {
	srv, _ := testServer(t)

	project := &store.Project{
		ID:        tid("project-wt"),
		Name:      "Worktree Project",
		Slug:      "worktree-proj",
		GitRemote: "github.com/test/worktree",
		Labels: map[string]string{
			store.LabelWorkspaceMode:   store.WorkspaceModeWorktreePerAgent,
			"scion.dev/default-branch": "main",
		},
	}

	agent := &store.Agent{
		ID:            "agent-worktree",
		AppliedConfig: &store.AgentAppliedConfig{},
	}

	require.NoError(t, srv.populateAgentConfig(context.Background(), agent, project, nil))

	assert.NotNil(t, agent.AppliedConfig.GitClone,
		"GitClone should be set for worktree-per-agent projects (broker decides how to use it)")
	assert.Contains(t, agent.AppliedConfig.GitClone.URL, "worktree",
		"GitClone URL should reference the project remote")
	assert.Empty(t, agent.AppliedConfig.Workspace,
		"Workspace should NOT be set for worktree-per-agent projects")
}

func TestCloneSharedWorkspaceProject_Success(t *testing.T) {
	srv, _ := testServer(t)

	// Create a local git repo to serve as the "remote"
	sourceDir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = sourceDir
		require.NoError(t, cmd.Run(), "git %v", args)
	}

	allowLocalCloneFixture(t, sourceDir)

	project := &store.Project{
		ID:        "project-clone-test",
		Name:      "Clone Test",
		Slug:      "clone-test-" + api.NewUUID()[:8],
		GitRemote: "local/test/repo",
		Labels: map[string]string{
			store.LabelWorkspaceMode:   store.WorkspaceModeShared,
			"scion.dev/clone-url":      sourceDir,
			"scion.dev/default-branch": "master",
		},
	}

	err := srv.cloneSharedWorkspaceProject(context.Background(), project)
	require.NoError(t, err)

	// Verify the workspace was created with a git repo
	workspacePath, err := localProjectPath(project.Slug)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })

	assert.True(t, util.IsGitRepoDir(workspacePath), "workspace should be a git repo")

	// Verify .scion directory was created
	scionDir := filepath.Join(workspacePath, ".scion")
	_, err = os.Stat(scionDir)
	assert.NoError(t, err, ".scion directory should exist in cloned workspace")

	// The source repository does not ignore .scion/agents/; the seeded clone
	// must still pass the provisioning ignore check, without a tracked
	// .gitignore change.
	ignored := util.IsIgnored(workspacePath, ".scion/agents/")
	assert.True(t, ignored, ".scion/agents/ should be git-ignored in the seeded shared workspace")
	_, err = os.Stat(filepath.Join(workspacePath, ".gitignore"))
	assert.True(t, os.IsNotExist(err), "seeding should not create a tracked .gitignore")

	// Verify git identity
	cmd := exec.Command("git", "-C", workspacePath, "config", "user.name")
	output, err := cmd.Output()
	require.NoError(t, err)
	assert.Equal(t, "Scion", strings.TrimSpace(string(output)))
}

func TestCloneSharedWorkspaceProject_IgnoreRuleFailure_CleansUpWithoutPath(t *testing.T) {
	srv, _ := testServer(t)

	// The source repository's tracked .gitignore un-ignores .scion/agents/, so
	// the seed cannot make agent state ignored and must fail the clone.
	sourceDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, ".gitignore"), []byte("!.scion/agents/\n"), 0644))
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"add", ".gitignore"},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = sourceDir
		require.NoError(t, cmd.Run(), "git %v", args)
	}

	allowLocalCloneFixture(t, sourceDir)

	project := &store.Project{
		ID:        "project-clone-unignored",
		Name:      "Clone Unignored",
		Slug:      "clone-unignored-" + api.NewUUID()[:8],
		GitRemote: "local/test/unignored",
		Labels: map[string]string{
			store.LabelWorkspaceMode:   store.WorkspaceModeShared,
			"scion.dev/clone-url":      sourceDir,
			"scion.dev/default-branch": "master",
		},
	}
	workspacePath, err := localProjectPath(project.Slug)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })

	err = srv.cloneSharedWorkspaceProject(context.Background(), project)
	require.Error(t, err)
	assert.Equal(t, "shared workspace clone failed: could not set up the .scion/agents/ ignore rule", err.Error())
	assert.NotContains(t, err.Error(), workspacePath, "the error reaches API responses and must not name the host path")
	_, statErr := os.Stat(workspacePath)
	assert.True(t, os.IsNotExist(statErr), "workspace directory should be cleaned up when the ignore rule cannot be set up")
}

func TestCloneSharedWorkspaceProject_InitProjectFailure_CleansUpWithoutPath(t *testing.T) {
	srv, _ := testServer(t)

	// Make .scion/project-id a directory in the source repository so
	// config.InitProject fails when reading the project-id file.
	sourceDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(sourceDir, ".scion", "project-id"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, ".scion", "project-id", "keep"), []byte("block\n"), 0644))
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"add", ".scion/project-id/keep"},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = sourceDir
		require.NoError(t, cmd.Run(), "git %v", args)
	}

	allowLocalCloneFixture(t, sourceDir)

	project := &store.Project{
		ID:        "project-clone-init-fail",
		Name:      "Clone Init Fail",
		Slug:      "clone-init-fail-" + api.NewUUID()[:8],
		GitRemote: "local/test/init-fail",
		Labels: map[string]string{
			store.LabelWorkspaceMode:   store.WorkspaceModeShared,
			"scion.dev/clone-url":      sourceDir,
			"scion.dev/default-branch": "master",
		},
	}
	workspacePath, err := localProjectPath(project.Slug)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })

	err = srv.cloneSharedWorkspaceProject(context.Background(), project)
	require.Error(t, err)
	assert.Equal(t, "shared workspace clone failed: could not initialize .scion project", err.Error())
	assert.NotContains(t, err.Error(), workspacePath, "the error reaches API responses and must not name the host path")
	_, statErr := os.Stat(workspacePath)
	assert.True(t, os.IsNotExist(statErr), "workspace directory should be cleaned up when .scion init fails")
}

func TestCloneSharedWorkspaceProject_Failure_CleansUp(t *testing.T) {
	srv, _ := testServer(t)

	project := &store.Project{
		ID:        "project-clone-fail",
		Name:      "Clone Fail",
		Slug:      "clone-fail-" + api.NewUUID()[:8],
		GitRemote: "github.com/nonexistent/repo",
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
		},
	}

	err := srv.cloneSharedWorkspaceProject(context.Background(), project)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shared workspace clone failed")

	// Verify the workspace directory was cleaned up
	workspacePath, pathErr := localProjectPath(project.Slug)
	require.NoError(t, pathErr)
	_, statErr := os.Stat(workspacePath)
	assert.True(t, os.IsNotExist(statErr), "workspace directory should be cleaned up on clone failure")
}

func TestCreateProject_SharedWorkspace_CloneFailure_RollsBackProject(t *testing.T) {
	srv, st := testServer(t)

	body := CreateProjectRequest{
		Name:          "Clone Fail Project",
		GitRemote:     "github.com/nonexistent/repo-that-does-not-exist",
		WorkspaceMode: "shared",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	// Clone failure returns 422 for classified errors (auth, not-found) or 500 for generic errors
	assert.True(t, rec.Code == http.StatusInternalServerError || rec.Code == http.StatusUnprocessableEntity,
		"shared workspace project creation should fail when clone fails (got %d): %s", rec.Code, rec.Body.String())

	// Verify no project record was left behind
	result, err := st.ListProjects(context.Background(), store.ProjectFilter{
		Name: "Clone Fail Project",
	}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, result.Items, "project record should be rolled back on clone failure")
}

func TestCreateProject_SharedWorkspace_InitProjectFailure_RollsBackProject(t *testing.T) {
	srv, st := testServer(t)

	// Make .scion/project-id a directory in the source repository so
	// config.InitProject fails during the shared-workspace clone.
	sourceDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(sourceDir, ".scion", "project-id"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, ".scion", "project-id", "keep"), []byte("block\n"), 0644))
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"add", ".scion/project-id/keep"},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = sourceDir
		require.NoError(t, cmd.Run(), "git %v", args)
	}

	allowLocalCloneFixture(t, sourceDir)

	slug := "init-fail-" + api.NewUUID()[:8]
	workspacePath, err := localProjectPath(slug)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })

	body := CreateProjectRequest{
		Name:          "Init Fail Project",
		Slug:          slug,
		GitRemote:     "github.com/test/init-fail",
		WorkspaceMode: "shared",
		Labels: map[string]string{
			"scion.dev/clone-url":      sourceDir,
			"scion.dev/default-branch": "master",
		},
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	assert.Equal(t, http.StatusInternalServerError, rec.Code,
		"shared workspace project creation should fail when .scion init fails (got %d): %s", rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "shared workspace clone failed: could not initialize .scion project")
	assert.NotContains(t, rec.Body.String(), workspacePath, "API error must not leak host workspace path")

	// Verify no project record was left behind
	result, err := st.ListProjects(context.Background(), store.ProjectFilter{
		Name: "Init Fail Project",
	}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, result.Items, "project record should be rolled back when .scion init fails")

	// Verify no workspace directory was left behind
	_, statErr := os.Stat(workspacePath)
	assert.True(t, os.IsNotExist(statErr), "workspace directory should be cleaned up when .scion init fails")
}

func TestResolveCloneToken_NoCredentials(t *testing.T) {
	srv, _ := testServer(t)

	project := &store.Project{
		ID:        "project-no-creds",
		GitRemote: "github.com/test/repo",
	}

	_, token := srv.resolveGitCredential(context.Background(), project)
	assert.Empty(t, token, "should return empty when no credentials available")
}

func TestResolveCloneToken_FallsBackToCreatorUserToken(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("sec-user-gh"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_user_token_123",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        "creator-user-1",
	}))

	backend := secret.NewLocalBackend(st, "test-hub-id", "test-secret")
	srv.SetSecretBackend(backend)

	project := &store.Project{
		ID:        "project-bootstrap",
		GitRemote: "github.com/test/private-repo",
		CreatedBy: "creator-user-1",
	}

	_, token := srv.resolveGitCredential(ctx, project)
	assert.Equal(t, "ghp_user_token_123", token, "should fall back to creator's user-scoped GITHUB_TOKEN")
}

func TestResolveCloneToken_PrefersProjectTokenOverUserToken(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("sec-project-gh"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_project_token",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeProject,
		ScopeID:        "project-with-both",
	}))
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             tid("sec-user-gh-2"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_user_token",
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GITHUB_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        "creator-user-2",
	}))

	backend := secret.NewLocalBackend(st, "test-hub-id", "test-secret")
	srv.SetSecretBackend(backend)

	project := &store.Project{
		ID:        "project-with-both",
		GitRemote: "github.com/test/repo",
		CreatedBy: "creator-user-2",
	}

	_, token := srv.resolveGitCredential(ctx, project)
	assert.Equal(t, "ghp_project_token", token, "should prefer project-scoped token over user-scoped token")
}

func TestCreateProject_AutoAssociatesGitHubInstallation(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	// Pre-register a GitHub App installation that covers "myorg/myrepo"
	inst := &store.GitHubInstallation{
		InstallationID: 77777,
		AccountLogin:   "myorg",
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{"myorg/myrepo"},
		Status:         store.GitHubInstallationStatusActive,
	}
	require.NoError(t, st.CreateGitHubInstallation(ctx, inst))

	// The creator (the dev user) proves access to the repository with their
	// own GitHub token; a repo-name match alone does not associate.
	giveUserGitHubToken(t, srv, st, DevUserID, "ghp_dev_creator")
	fakeCreatorAccess(srv, map[string]githubapp.RepoAccess{
		"ghp_dev_creator|myorg/myrepo": {Push: true, Pull: true},
	})

	// Create a project whose git remote matches the installation's repo.
	// Use a local git repo as clone source so the clone actually succeeds.
	sourceDir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = sourceDir
		require.NoError(t, cmd.Run(), "git %v", args)
	}

	allowLocalCloneFixture(t, sourceDir)

	body := CreateProjectRequest{
		Name:          "Auto Assoc Project",
		GitRemote:     "github.com/myorg/myrepo",
		WorkspaceMode: "shared",
		Labels: map[string]string{
			"scion.dev/clone-url":      sourceDir,
			"scion.dev/default-branch": "master",
		},
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	// Clean up the cloned workspace
	workspacePath, err := localProjectPath(project.Slug)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })

	// Verify the project was auto-associated with the installation
	updated, err := st.GetProject(ctx, project.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.GitHubInstallationID,
		"project should be auto-associated with GitHub App installation")
	assert.Equal(t, int64(77777), *updated.GitHubInstallationID)
}

func TestAutoAssociateGitHubInstallation_NoMatch(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	// Register an installation that covers a different repo
	inst := &store.GitHubInstallation{
		InstallationID: 88888,
		AccountLogin:   "otherorg",
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{"otherorg/otherrepo"},
		Status:         store.GitHubInstallationStatusActive,
	}
	require.NoError(t, st.CreateGitHubInstallation(ctx, inst))

	project := &store.Project{
		ID:        tid("project-no-match"),
		Name:      "No Match",
		Slug:      "no-match",
		GitRemote: "github.com/myorg/myrepo",
	}
	require.NoError(t, st.CreateProject(ctx, project))

	srv.autoAssociateGitHubInstallation(ctx, project)

	assert.Nil(t, project.GitHubInstallationID,
		"project should not be associated when no installation matches")
}

func TestAutoAssociateGitHubInstallation_SkipsSuspended(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	// Register a suspended installation that covers the repo
	inst := &store.GitHubInstallation{
		InstallationID: 99999,
		AccountLogin:   "myorg",
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{"myorg/myrepo"},
		Status:         store.GitHubInstallationStatusSuspended,
	}
	require.NoError(t, st.CreateGitHubInstallation(ctx, inst))

	project := &store.Project{
		ID:        tid("project-suspended"),
		Name:      "Suspended",
		Slug:      "suspended",
		GitRemote: "github.com/myorg/myrepo",
	}
	require.NoError(t, st.CreateProject(ctx, project))

	srv.autoAssociateGitHubInstallation(ctx, project)

	assert.Nil(t, project.GitHubInstallationID,
		"project should not be associated with a suspended installation")
}

func TestCreateProject_DuplicateGitRemote_SerialSlug(t *testing.T) {
	srv, _ := testServer(t)

	// Create the first project for a git remote.
	body1 := CreateProjectRequest{
		Name:      "widgets",
		GitRemote: "github.com/acme/widgets",
	}
	rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body1)
	require.Equal(t, http.StatusCreated, rec1.Code, "body: %s", rec1.Body.String())

	var project1 store.Project
	require.NoError(t, json.NewDecoder(rec1.Body).Decode(&project1))
	assert.Equal(t, "widgets", project1.Slug)

	// Create a second project for the same git remote.
	body2 := CreateProjectRequest{
		Name:      "widgets",
		GitRemote: "github.com/acme/widgets",
	}
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body2)
	require.Equal(t, http.StatusCreated, rec2.Code, "body: %s", rec2.Body.String())

	var project2 store.Project
	require.NoError(t, json.NewDecoder(rec2.Body).Decode(&project2))
	assert.Equal(t, "widgets-1", project2.Slug, "second project should get serial slug")
	assert.Equal(t, "widgets (1)", project2.Name, "display name should have serial qualifier")
	assert.NotEqual(t, project1.ID, project2.ID, "projects should have different IDs")
	assert.Equal(t, project1.GitRemote, project2.GitRemote, "projects should share the same git remote")

	// Create a third project.
	body3 := CreateProjectRequest{
		Name:      "widgets",
		GitRemote: "github.com/acme/widgets",
	}
	rec3 := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body3)
	require.Equal(t, http.StatusCreated, rec3.Code, "body: %s", rec3.Body.String())

	var project3 store.Project
	require.NoError(t, json.NewDecoder(rec3.Body).Decode(&project3))
	assert.Equal(t, "widgets-2", project3.Slug, "third project should get next serial slug")
	assert.Equal(t, "widgets (2)", project3.Name)
}

func TestCreateProject_ExplicitSlug_Unique(t *testing.T) {
	srv, _ := testServer(t)

	// Create first project with an explicit slug.
	body1 := CreateProjectRequest{
		Name: "My Project",
		Slug: "my-project",
	}
	rec1 := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body1)
	require.Equal(t, http.StatusCreated, rec1.Code, "body: %s", rec1.Body.String())

	var project1 store.Project
	require.NoError(t, json.NewDecoder(rec1.Body).Decode(&project1))
	assert.Equal(t, "my-project", project1.Slug)

	// Create second project with the same explicit slug — should get serial suffix.
	body2 := CreateProjectRequest{
		Name: "My Project",
		Slug: "my-project",
	}
	rec2 := doRequest(t, srv, http.MethodPost, "/api/v1/projects", body2)
	require.Equal(t, http.StatusCreated, rec2.Code, "body: %s", rec2.Body.String())

	var project2 store.Project
	require.NoError(t, json.NewDecoder(rec2.Body).Decode(&project2))
	assert.Equal(t, "my-project-1", project2.Slug, "server should assign serial slug when explicit slug is taken")
}

func TestCreateProject_ListByGitRemote_ReturnsMultiple(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Pre-create two projects for the same git remote.
	for _, g := range []*store.Project{
		{ID: tid("g1"), Name: "widgets", Slug: "widgets", GitRemote: "github.com/acme/widgets"},
		{ID: tid("g2"), Name: "widgets (1)", Slug: "widgets-1", GitRemote: "github.com/acme/widgets"},
	} {
		require.NoError(t, s.CreateProject(ctx, g))
	}

	// List projects by git remote should return both.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects?gitRemote=github.com/acme/widgets", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp struct {
		Projects []store.Project `json:"projects"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Len(t, resp.Projects, 2, "listing by git remote should return all matching projects")
}

// TestLegacyGroveRoutesRemoved is the negative test for design.md §2 row 7
// (and §7.2): the legacy /api/v1/groves aliases are gone, so both the
// collection route and a sub-path now 404 like any other unknown route,
// instead of silently continuing to serve the canonical project handlers.
func TestLegacyGroveRoutesRemoved(t *testing.T) {
	srv, _ := testServer(t)

	canonical := doRequest(t, srv, http.MethodGet, "/api/v1/projects", nil)
	require.Equal(t, http.StatusOK, canonical.Code, "body: %s", canonical.Body.String())

	legacy := doRequest(t, srv, http.MethodGet, "/api/v1/groves", nil)
	assert.Equal(t, http.StatusNotFound, legacy.Code, "body: %s", legacy.Body.String())

	legacySub := doRequest(t, srv, http.MethodGet, "/api/v1/groves/some-project", nil)
	assert.Equal(t, http.StatusNotFound, legacySub.Code, "body: %s", legacySub.Body.String())
}

func TestRegisterProjectRequestCanonicalIDOnly(t *testing.T) {
	var canonical RegisterProjectRequest
	require.NoError(t, json.Unmarshal([]byte(`{"id":"canonical","name":"Canonical","gitRemote":"github.com/acme/canonical"}`), &canonical))
	assert.Equal(t, "canonical", canonical.ID)

	// groveId/grove_id are no longer recognized aliases: the request decodes
	// with an empty ID rather than falling back to the legacy field.
	var legacyIgnored RegisterProjectRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"Legacy","gitRemote":"github.com/acme/legacy","groveId":"legacy-camel"}`), &legacyIgnored))
	assert.Empty(t, legacyIgnored.ID)
}

func TestListProjectsResponse_JSON_NoLegacyKeys(t *testing.T) {
	srv, _ := testServer(t)

	rec := doRequest(t, srv, http.MethodGet, "/api/v1/projects", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var m map[string]interface{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&m))

	if _, ok := m["projects"]; !ok {
		t.Errorf("missing 'projects' field")
	}
	if _, ok := m["groves"]; ok {
		t.Errorf("legacy 'groves' key present in response, want absent: %v", m["groves"])
	}
}

func TestRegisterProjectResponse_JSON_NoLegacyKeys(t *testing.T) {
	srv, _ := testServer(t)

	body := map[string]interface{}{
		"name":      "No Legacy Keys",
		"gitRemote": "https://github.com/test/no-legacy-keys.git",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", body)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var m map[string]interface{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&m))

	if _, ok := m["project"]; !ok {
		t.Errorf("missing 'project' field")
	}
	if _, ok := m["grove"]; ok {
		t.Errorf("legacy 'grove' key present in response, want absent: %v", m["grove"])
	}
}

func TestProjectRegisterAcceptsCanonicalJSONID(t *testing.T) {
	srv, _ := testServer(t)

	body := map[string]interface{}{
		"id":        tid("canonical_register_id"),
		"gitRemote": "https://github.com/test/canonical-register.git",
		"name":      "Canonical Register",
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", body)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.Project)
	assert.Equal(t, tid("canonical_register_id"), resp.Project.ID)
}
