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

//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// TestStart_MigratedSharedPlainAgentStartsOnShareClone reproduces a stopped
// agent originally provisioned in shared-plain mode on an NFS-backed project
// (leaving explicit_workspace=true and a /workspace volume in scion-agent.json)
// being started after the project migrates to clone-per-agent.
func TestStart_MigratedSharedPlainAgentStartsOnShareClone(t *testing.T) {
	sl := newSharedLayoutStarter(t, "docker")

	// Pre-migration shared workspace directory on the NFS share.
	sharedWS := filepath.Join(sl.root, "workspace")
	mustMkdirAll(t, sharedWS)

	// Step 1: start the agent in shared-plain mode (explicit shared workspace).
	_, _, err := sl.start(func(o *api.StartOptions) {
		o.Workspace = sharedWS
		o.Env["SCION_WORKSPACE_MODE"] = "shared-plain"
	})
	require.NoError(t, err, "pre-migration shared-plain start must succeed")

	// Confirm the persisted broker-local scion-agent.json matches the shape
	// recorded on the VM: explicit_workspace=true and /workspace volume.
	persistedBytes, err := os.ReadFile(filepath.Join(sl.ext, "scion-agent.json"))
	require.NoError(t, err)
	var persisted api.ScionConfig
	require.NoError(t, json.Unmarshal(persistedBytes, &persisted))
	require.True(t, persisted.ExplicitWorkspace, "pre-migration scion-agent.json should record explicit_workspace=true")
	require.Equal(t, sharedWS, extractWorkspaceFromVolumes(persisted.Volumes))

	// Step 2: simulate the workspace migration moving <root>/workspace -> shared-dirs/orig-workspace.
	origDest := filepath.Join(sl.root, "shared-dirs", "orig-workspace")
	mustMkdirAll(t, filepath.Dir(origDest))
	require.NoError(t, os.Rename(sharedWS, origDest))

	// Step 3: restart the stopped agent with hub-rewritten clone-per-agent appliedConfig.
	cfg, _, err := sl.start(func(o *api.StartOptions) {
		o.FreshProvision = false
		o.Workspace = ""
		o.GitClone = &api.GitCloneConfig{
			URL:    "https://example.com/repo.git",
			Branch: "main",
		}
		o.Env["SCION_WORKSPACE_MODE"] = "clone-per-agent"
	})
	require.NoError(t, err, "post-migration clone-per-agent start of previously stopped shared-plain agent must succeed")

	wantShareWS := filepath.Join(sl.root, "agents", "test-agent", "workspace")
	assert.Equal(t, wantShareWS, cfg.Workspace, "agent must start on its own directory on the share")
	assert.DirExists(t, wantShareWS, "NFS leaf helpers must create the agent's workspace on the share")
	assert.Empty(t, extractWorkspaceFromVolumes(cfg.Volumes), "stale /workspace volume from scion-agent.json must not be mounted")

	// Guard check: a genuinely legacy agent whose broker-local <agentDir>/workspace
	// holds work must STILL be refused with ErrAgentWorkspaceOffShare.
	slLegacy := newSharedLayoutStarter(t, "docker")
	legacyLocalWS := filepath.Join(slLegacy.ext, "workspace")
	mustMkdirAll(t, legacyLocalWS)
	require.NoError(t, os.WriteFile(filepath.Join(slLegacy.ext, "scion-agent.json"), []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(legacyLocalWS, "work.txt"), []byte("unmigrated"), 0o644))
	_, _, legacyErr := slLegacy.start(func(o *api.StartOptions) {
		o.FreshProvision = false
		o.GitClone = &api.GitCloneConfig{
			URL:    "https://example.com/repo.git",
			Branch: "main",
		}
		o.Env["SCION_WORKSPACE_MODE"] = "clone-per-agent"
	})
	require.ErrorIs(t, legacyErr, ErrAgentWorkspaceOffShare, "genuinely legacy broker-local workspace with work must still be refused")
}

// TestStart_MigratedLocalProjectClonePerAgentPermitsOwnWorkspace reproduces a
// workstation/local-backend project migrated from shared-plain to
// clone-per-agent whose settings.yaml still carries workspace_path pointing to
// the pre-migration shared directory. Both a newly created agent and a
// previously stopped shared-plain agent must start on their own per-agent
// workspace under project-configs/<slug>__<id>/.scion/agents/<name>/workspace.
func TestStart_MigratedLocalProjectClonePerAgentPermitsOwnWorkspace(t *testing.T) {
	f := newSharedDirStorageRunFixture(t)
	home := f.tmpDir

	// Local-backend project-configs directory with pre-migration workspace_path.
	oldSharedWS := filepath.Join(home, config.GlobalDir, "projects", "wm-local")
	mustMkdirAll(t, oldSharedWS)
	projCfgDir := filepath.Join(home, config.GlobalDir, config.ProjectConfigsDir, "wm-local__2983fb12", config.DotScion)
	mustMkdirAll(t, projCfgDir)
	require.NoError(t, os.WriteFile(filepath.Join(projCfgDir, projectkeys.ProjectIDFile), []byte("2983fb12-60f6-4973-b586-2cc25acf6212\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projCfgDir, projectkeys.ProjectSlugFile), []byte("wm-local\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(projCfgDir, "settings.yaml"), []byte("schema_version: \"1\"\nworkspace_path: "+oldSharedWS+"\n"), 0o644))
	// Post-migration .scion marker restored in the old shared workspace path.
	require.NoError(t, os.WriteFile(filepath.Join(oldSharedWS, config.DotScion), []byte("project_id: 2983fb12-60f6-4973-b586-2cc25acf6212\n"), 0o644))

	runLocalStart := func(opts api.StartOptions) (runtime.RunConfig, error) {
		var cfg runtime.RunConfig
		mockRT := &runtime.MockRuntime{
			NameFunc: func() string { return "docker" },
			RunFunc: func(_ context.Context, rc runtime.RunConfig) (string, error) {
				cfg = rc
				return "mock-id", nil
			},
		}
		_, err := NewManager(mockRT).Start(context.Background(), opts)
		return cfg, err
	}

	t.Run("new agent after migration", func(t *testing.T) {
		cfg, err := runLocalStart(api.StartOptions{
			Name:           "wm-local-new",
			ProjectPath:    projCfgDir,
			NoAuth:         true,
			FreshProvision: true,
			GitClone: &api.GitCloneConfig{
				URL:    "https://example.com/repo.git",
				Branch: "main",
			},
			Env: map[string]string{
				"SCION_AGENT_ID":       "agent-local-new",
				"SCION_PROJECT_ID":     "2983fb12-60f6-4973-b586-2cc25acf6212",
				"SCION_WORKSPACE_MODE": "clone-per-agent",
			},
		})
		require.NoError(t, err, "new clone-per-agent agent on migrated local project must pass workspace root validation")
		wantWS := filepath.Join(projCfgDir, "agents", "wm-local-new", "workspace")
		assert.Equal(t, wantWS, cfg.Workspace)
		assert.DirExists(t, wantWS)
	})

	t.Run("stopped pre-migration agent restarted after migration", func(t *testing.T) {
		// Provision first in shared-plain mode so scion-agent.json has explicit_workspace=true
		// and /workspace volume pointing to oldSharedWS (and no per-agent workspace dir).
		_, err := runLocalStart(api.StartOptions{
			Name:           "wm-local-stopped",
			ProjectPath:    projCfgDir,
			Workspace:      oldSharedWS,
			NoAuth:         true,
			FreshProvision: true,
			Env: map[string]string{
				"SCION_AGENT_ID":       "agent-local-stopped",
				"SCION_PROJECT_ID":     "2983fb12-60f6-4973-b586-2cc25acf6212",
				"SCION_WORKSPACE_MODE": "shared-plain",
			},
		})
		require.NoError(t, err)

		// Restart after migration with clone-per-agent appliedConfig.
		cfg, err := runLocalStart(api.StartOptions{
			Name:           "wm-local-stopped",
			ProjectPath:    projCfgDir,
			Workspace:      "",
			NoAuth:         true,
			FreshProvision: false,
			GitClone: &api.GitCloneConfig{
				URL:    "https://example.com/repo.git",
				Branch: "main",
			},
			Env: map[string]string{
				"SCION_AGENT_ID":       "agent-local-stopped",
				"SCION_PROJECT_ID":     "2983fb12-60f6-4973-b586-2cc25acf6212",
				"SCION_WORKSPACE_MODE": "clone-per-agent",
			},
		})
		require.NoError(t, err, "restarting pre-migration stopped agent on migrated local project must succeed")
		wantWS := filepath.Join(projCfgDir, "agents", "wm-local-stopped", "workspace")
		assert.Equal(t, wantWS, cfg.Workspace, "restarted agent must mount its own per-agent clone workspace, not the old shared workspace")
		assert.DirExists(t, wantWS)
		assert.Empty(t, extractWorkspaceFromVolumes(cfg.Volumes), "stale /workspace volume must not be mounted")
	})

	t.Run("explicit workspace override with clone-per-agent keeps explicit workspace", func(t *testing.T) {
		// When an explicit workspace is passed alongside clone-per-agent,
		// GetAgent must honor persisted.ExplicitWorkspace and must not
		// recreate <agentDir>/workspace.
		explicitDir := filepath.Join(oldSharedWS, "explicit-sub")
		mustMkdirAll(t, explicitDir)
		agentDir := filepath.Join(projCfgDir, "agents", "wm-local-explicit")
		mustMkdirAll(t, filepath.Join(agentDir, "home"))
		require.NoError(t, os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte(`{"explicit_workspace":true}`+"\n"), 0o644))

		ctx := contextWithClonePerAgentWorkspace(context.Background(), api.StartOptions{
			GitClone: &api.GitCloneConfig{URL: "https://example.com/repo.git", Branch: "main"},
			Env:      map[string]string{"SCION_WORKSPACE_MODE": "clone-per-agent"},
		})
		_, _, gotWS, _, err := GetAgent(ctx, "wm-local-explicit", "", "", "shell", projCfgDir, "", "", "", explicitDir)
		require.NoError(t, err)
		assert.Empty(t, gotWS, "GetAgent must skip per-agent workspace recovery when an explicit workspace is passed")
		assert.NoDirExists(t, filepath.Join(agentDir, "workspace"), "GetAgent must not create <agentDir>/workspace when an explicit workspace is passed")
	})
}
