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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostedExplicitWorkspaceRoots_LocalAndShared(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	globalDir := filepath.Join(tmpHome, ".scion")
	projRoot := filepath.Join(globalDir, "projects", "demo-proj")
	projScionDir := filepath.Join(projRoot, ".scion")
	require.NoError(t, os.MkdirAll(projScionDir, 0o755))

	siblingProjRoot := filepath.Join(globalDir, "projects", "other-proj")
	require.NoError(t, os.MkdirAll(filepath.Join(siblingProjRoot, ".scion"), 0o755))

	mountRoot := t.TempDir()
	sharedProjRoot := filepath.Join(mountRoot, "share1", "projects", "proj-uuid-1")
	sharedWS := filepath.Join(sharedProjRoot, "workspace")
	require.NoError(t, os.MkdirAll(sharedWS, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(sharedProjRoot, ".scion"), 0o755))

	siblingSharedWS := filepath.Join(mountRoot, "share1", "projects", "proj-uuid-2", "workspace")
	require.NoError(t, os.MkdirAll(siblingSharedWS, 0o755))

	globalWS := filepath.Join(globalDir, "workspace")
	require.NoError(t, os.MkdirAll(globalWS, 0o755))

	linkedRoot := filepath.Join(t.TempDir(), "linked-repo")
	linkedSubdir := filepath.Join(linkedRoot, "sub", "dir")
	linkedProjectDir := filepath.Join(linkedRoot, ".scion")
	require.NoError(t, os.MkdirAll(linkedSubdir, 0o755))
	require.NoError(t, os.MkdirAll(linkedProjectDir, 0o755))

	outsideDir := filepath.Join(t.TempDir(), "outside-dir")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))

	globalSettings := &config.VersionedSettings{
		Server: &config.V1ServerConfig{
			ProjectStorage: &config.V1ProjectStorageConfig{
				Backend: config.WorkspaceStorageBackendNFS,
				NFS: &config.V1NFSConfig{
					MountRoot:   mountRoot,
					SubPathRoot: "projects",
					Shares: []config.V1NFSShare{
						{ID: "share1", Server: "10.0.0.1", Export: "/export"},
					},
				},
			},
		},
	}

	// Linked project: admits its own subtree, rejects local/shared/global/outside.
	linkedRoots, err := hostedExplicitWorkspaceRootsFromGlobal(globalSettings, linkedRoot, linkedProjectDir)
	require.NoError(t, err)
	require.NotEmpty(t, linkedRoots)

	_, err = runtime.ValidateWorkspaceSource(linkedSubdir, linkedRoots...)
	assert.NoError(t, err)
	_, err = runtime.ValidateWorkspaceSource(projRoot, linkedRoots...)
	assert.Error(t, err, "linked project must not admit hub-managed local project")
	_, err = runtime.ValidateWorkspaceSource(sharedWS, linkedRoots...)
	assert.Error(t, err, "linked project must not admit shared-storage project")
	_, err = runtime.ValidateWorkspaceSource(globalWS, linkedRoots...)
	assert.Error(t, err, "linked project must not admit global workspace")
	_, err = runtime.ValidateWorkspaceSource(outsideDir, linkedRoots...)
	assert.Error(t, err)
	_, err = runtime.ValidateWorkspaceSource(filepath.Join(globalDir, "settings.yaml"), linkedRoots...)
	assert.Error(t, err)

	// Hub-managed local project: admits its own root, rejects sibling/shared/linked/global.
	localRoots, err := hostedExplicitWorkspaceRootsFromGlobal(globalSettings, projRoot, projScionDir)
	require.NoError(t, err)
	_, err = runtime.ValidateWorkspaceSource(projRoot, localRoots...)
	assert.NoError(t, err)
	_, err = runtime.ValidateWorkspaceSource(siblingProjRoot, localRoots...)
	assert.Error(t, err, "hub-managed local project must not admit sibling project")
	_, err = runtime.ValidateWorkspaceSource(sharedWS, localRoots...)
	assert.Error(t, err)
	_, err = runtime.ValidateWorkspaceSource(linkedSubdir, localRoots...)
	assert.Error(t, err)
	_, err = runtime.ValidateWorkspaceSource(globalWS, localRoots...)
	assert.Error(t, err)

	// Shared storage project: admits its own workspace, rejects sibling/local/linked/global.
	sharedRoots, err := hostedExplicitWorkspaceRootsFromGlobal(globalSettings, sharedProjRoot, filepath.Join(sharedProjRoot, ".scion"))
	require.NoError(t, err)
	_, err = runtime.ValidateWorkspaceSource(sharedWS, sharedRoots...)
	assert.NoError(t, err)
	_, err = runtime.ValidateWorkspaceSource(siblingSharedWS, sharedRoots...)
	assert.Error(t, err, "shared-storage project must not admit sibling project")
	_, err = runtime.ValidateWorkspaceSource(projRoot, sharedRoots...)
	assert.Error(t, err)
	_, err = runtime.ValidateWorkspaceSource(globalWS, sharedRoots...)
	assert.Error(t, err)

	// Global project: admits ~/.scion/workspace, rejects other projects.
	globalRoots, err := hostedExplicitWorkspaceRootsFromGlobal(globalSettings, globalDir, globalDir)
	require.NoError(t, err)
	_, err = runtime.ValidateWorkspaceSource(globalWS, globalRoots...)
	assert.NoError(t, err)
	_, err = runtime.ValidateWorkspaceSource(projRoot, globalRoots...)
	assert.Error(t, err)
	_, err = runtime.ValidateWorkspaceSource(sharedWS, globalRoots...)
	assert.Error(t, err)

	// Workstation mode keeps explicit workspaces unconstrained by hosted roots.
	wsRoots, err := workspaceSourceRootsForMode(context.Background(), true, false, outsideDir, globalSettings, linkedRoot, linkedProjectDir)
	require.NoError(t, err)
	assert.Nil(t, wsRoots)
	_, err = runtime.ValidateWorkspaceSource(outsideDir, wsRoots...)
	assert.NoError(t, err)
}

func TestHostedExplicitWorkspaceRoots_GlobalDirErrors(t *testing.T) {
	orig := resolveHostedGlobalDir
	t.Cleanup(func() { resolveHostedGlobalDir = orig })

	t.Run("empty global dir returns clean error without nil wrap", func(t *testing.T) {
		resolveHostedGlobalDir = func() (string, error) { return "", nil }
		roots, err := hostedExplicitWorkspaceRootsFromGlobal(nil, "", "")
		assert.Nil(t, roots)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "%!w")
		assert.Contains(t, err.Error(), "empty global directory")
	})

	t.Run("non-nil lookup error is wrapped", func(t *testing.T) {
		boom := errors.New("home lookup failed")
		resolveHostedGlobalDir = func() (string, error) { return "", boom }
		roots, err := hostedExplicitWorkspaceRootsFromGlobal(nil, "", "")
		assert.Nil(t, roots)
		require.Error(t, err)
		assert.ErrorIs(t, err, boom)
	})
}

// TestHostedExplicitWorkspaceRoots_IgnoresProjectSettings verifies that
// project-level settings.yaml values (server.workspace_storage,
// server.project_storage, workspace_path) cannot widen the broker's hosted
// explicit-workspace containment roots.
func TestHostedExplicitWorkspaceRoots_IgnoresProjectSettings(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	globalDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	outsideMountRoot := t.TempDir()
	outsideCandidate := filepath.Join(outsideMountRoot, "share1", "projects", "proj-1", "workspace")
	require.NoError(t, os.MkdirAll(outsideCandidate, 0o755))

	outsideWorkspacePath := filepath.Join(t.TempDir(), "custom-ws-root")
	require.NoError(t, os.MkdirAll(outsideWorkspacePath, 0o755))

	projectDir := filepath.Join(globalDir, "projects", "demo-proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	projectSettingsYAML := fmt.Sprintf(`schema_version: "1"
workspace_path: %q
server:
  workspace_storage:
    backend: nfs
    nfs:
      mount_root: %q
      subpath_root: projects
      shares:
        - id: share1
          server: 10.0.0.1
          export: /export
`, outsideWorkspacePath, outsideMountRoot)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"), []byte(projectSettingsYAML), 0o644))

	roots, err := hostedExplicitWorkspaceRoots(context.Background(), projectDir, projectDir)
	require.NoError(t, err)
	require.NotEmpty(t, roots)

	// Neither the project-level server.workspace_storage mount_root nor
	// project-level workspace_path is admitted.
	_, err = runtime.ValidateWorkspaceSource(outsideCandidate, roots...)
	assert.Error(t, err, "project-level server.workspace_storage must not widen hosted L3 roots")

	_, err = runtime.ValidateWorkspaceSource(outsideWorkspacePath, roots...)
	assert.Error(t, err, "project-level workspace_path must not widen hosted L3 roots")
}

// TestStart_HostedExplicitWorkspaceContainment exercises the Start-path L3
// guard directly:
//   - a pre-existing agent with a persisted explicit workspace outside the
//     hosted roots is refused on Start (without reaching ProvisionAgent or
//     runtime.Run);
//   - a marker-style linked project with a project-relative workspace succeeds
//     through both Provision and Start;
//   - the same marker-style project whose external settings.yaml points
//     workspace_path outside the marker's directory is refused on Start;
//   - an in-repository .scion project with a relative workspace succeeds.
func TestStart_HostedExplicitWorkspaceContainment(t *testing.T) {
	writeMinimalHarness := func(t *testing.T, dir string) {
		t.Helper()
		hcDir := filepath.Join(dir, "harness-configs", "claude")
		require.NoError(t, os.MkdirAll(hcDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: claude\nimage: dummy:latest\n"), 0o644))
	}

	setupMarkerProject := func(t *testing.T, tmpHome, workspacePath string) (repoDir, externalScionDir string) {
		t.Helper()
		repoDir = filepath.Join(t.TempDir(), "linked-repo")
		require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "sub", "dir"), 0o755))

		scionDir := filepath.Join(repoDir, config.DotScion)
		require.NoError(t, os.MkdirAll(scionDir, 0o755))
		require.NoError(t, config.WriteProjectID(scionDir, "12345678-1234-1234-1234-1234567890ab"))

		var err error
		externalScionDir, err = config.GetGitProjectExternalConfigDir(scionDir)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(externalScionDir, 0o755))
		writeMinimalHarness(t, scionDir)
		writeMinimalHarness(t, externalScionDir)

		if workspacePath == "" {
			workspacePath = repoDir
		}
		settingsYAML := fmt.Sprintf("schema_version: \"1\"\nworkspace_path: %q\n", workspacePath)
		require.NoError(t, os.WriteFile(filepath.Join(externalScionDir, "settings.yaml"), []byte(settingsYAML), 0o644))
		return repoDir, externalScionDir
	}

	t.Run("persisted external explicit workspace refused on Start without ProvisionAgent", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		projectDir := filepath.Join(tmpHome, ".scion", "projects", "demo", ".scion")
		require.NoError(t, os.MkdirAll(projectDir, 0o755))
		writeMinimalHarness(t, projectDir)

		outsideDir := filepath.Join(t.TempDir(), "external-persisted-ws")
		require.NoError(t, os.MkdirAll(outsideDir, 0o755))

		// Pre-create the agent directory and scion-agent.json so GetAgent
		// returns the existing agent without invoking ProvisionAgent.
		agentDir := filepath.Join(projectDir, "agents", "existing-agent")
		require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "home"), 0o755))
		cfgBytes, err := json.Marshal(&api.ScionConfig{
			Harness:           "claude",
			HarnessConfig:     "claude",
			Image:             "dummy:latest",
			ExplicitWorkspace: true,
			Volumes: []api.VolumeMount{
				{Source: outsideDir, Target: "/workspace"},
			},
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), cfgBytes, 0o644))

		runCalled := false
		rt := &runtime.MockRuntime{
			NameFunc: func() string { return "docker" },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				runCalled = true
				return "unexpected-container", nil
			},
		}
		mgr := NewManager(rt)
		_, err = mgr.Start(context.Background(), api.StartOptions{
			Name:        "existing-agent",
			ProjectPath: projectDir,
			HostedMode:  true,
		})
		require.Error(t, err)
		var lf *runtime.LaunchFailure
		require.True(t, errors.As(err, &lf), "expected LaunchFailure, got %v", err)
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
		assert.False(t, runCalled, "runtime.Run must not be called when Start-path guard refuses")
	})

	t.Run("marker-style linked project relative workspace succeeds on hosted Start", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		repoDir, _ := setupMarkerProject(t, tmpHome, "")

		runCalled := false
		var capturedWS string
		rt := &runtime.MockRuntime{
			NameFunc: func() string { return "docker" },
			RunFunc: func(_ context.Context, rc runtime.RunConfig) (string, error) {
				runCalled = true
				capturedWS = rc.Workspace
				return "marker-container", nil
			},
		}
		mgr := NewManager(rt)
		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:          "marker-rel-agent",
			ProjectPath:   repoDir,
			Workspace:     "sub/dir",
			HarnessConfig: "claude",
			HostedMode:    true,
			NoAuth:        true,
		})
		require.NoError(t, err)
		assert.True(t, runCalled, "runtime.Run should be called for marker-style relative workspace")
		assert.True(t, samePath(capturedWS, filepath.Join(repoDir, "sub", "dir")),
			"workspace = %q, want %q", capturedWS, filepath.Join(repoDir, "sub", "dir"))
	})

	t.Run("marker-style linked project with workspace_path outside marker dir is refused on Start", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		outsideRoot := filepath.Join(t.TempDir(), "outside-root")
		require.NoError(t, os.MkdirAll(filepath.Join(outsideRoot, "sub", "dir"), 0o755))
		repoDir, _ := setupMarkerProject(t, tmpHome, outsideRoot)

		runCalled := false
		rt := &runtime.MockRuntime{
			NameFunc: func() string { return "docker" },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				runCalled = true
				return "unexpected-container", nil
			},
		}
		mgr := NewManager(rt)
		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:          "marker-widened-agent",
			ProjectPath:   repoDir,
			Workspace:     "sub/dir",
			HarnessConfig: "claude",
			HostedMode:    true,
			NoAuth:        true,
		})
		require.Error(t, err)
		var lf *runtime.LaunchFailure
		require.True(t, errors.As(err, &lf), "expected LaunchFailure, got %v", err)
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
		assert.False(t, runCalled, "runtime.Run must not be called when workspace_path points outside marker dir")
	})

	t.Run("in-repository .scion project relative workspace succeeds on hosted Start", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		repoDir := filepath.Join(t.TempDir(), "inrepo")
		scionDir := filepath.Join(repoDir, config.DotScion)
		require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "sub", "dir"), 0o755))
		require.NoError(t, os.MkdirAll(scionDir, 0o755))
		writeMinimalHarness(t, scionDir)

		runCalled := false
		rt := &runtime.MockRuntime{
			NameFunc: func() string { return "docker" },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				runCalled = true
				return "inrepo-container", nil
			},
		}
		mgr := NewManager(rt)
		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:          "inrepo-rel-agent",
			ProjectPath:   repoDir,
			Workspace:     "sub/dir",
			HarnessConfig: "claude",
			HostedMode:    true,
			NoAuth:        true,
		})
		require.NoError(t, err)
		assert.True(t, runCalled)
	})
}

func TestReprovision_HostedRefusesExternalAbsoluteWorkspace(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	projectDir := filepath.Join(tmpHome, ".scion", "projects", "demo", ".scion")
	agentDir := filepath.Join(projectDir, "agents", "test-agent")
	require.NoError(t, os.MkdirAll(agentDir, 0o755))

	outsideDir := filepath.Join(t.TempDir(), "external-workspace")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))

	mgr := &AgentManager{Runtime: &runtime.MockRuntime{}}
	_, err := mgr.Reprovision(context.Background(), api.StartOptions{
		Name:        "test-agent",
		ProjectPath: projectDir,
		Workspace:   outsideDir,
		HostedMode:  true,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrReprovisionRefused)

	var lf *runtime.LaunchFailure
	require.True(t, errors.As(err, &lf), "expected LaunchFailure, got %v", err)
	assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
}

func TestProvisionAgent_HostedRefusesExternalAbsoluteWorkspace(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	projectDir := filepath.Join(tmpHome, ".scion", "projects", "demo", ".scion")
	hcDir := filepath.Join(projectDir, "harness-configs", "claude")
	require.NoError(t, os.MkdirAll(hcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: claude\nimage: dummy:latest\n"), 0o644))

	outsideDir := filepath.Join(t.TempDir(), "external-workspace")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))

	ctx := api.ContextWithHostedMode(context.Background())
	_, _, _, err := ProvisionAgent(ctx, "test-agent", "", "", "claude", projectDir, "", "created", "", outsideDir, nil)
	require.Error(t, err)

	var lf *runtime.LaunchFailure
	require.True(t, errors.As(err, &lf), "expected LaunchFailure, got %v", err)
	assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
}

func TestValidateHostedAbsoluteWorkspace_PerProjectScoping(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	globalDir := filepath.Join(tmpHome, ".scion")

	projA := filepath.Join(globalDir, "projects", "proj-a")
	projAWS := filepath.Join(projA, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(projA, ".scion"), 0o755))
	require.NoError(t, os.MkdirAll(projAWS, 0o755))

	projB := filepath.Join(globalDir, "projects", "proj-b")
	projBWS := filepath.Join(projB, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(projB, ".scion"), 0o755))
	require.NoError(t, os.MkdirAll(projBWS, 0o755))

	// Prefix-similar sibling name ("proj-a-2") must not match "proj-a".
	projA2 := filepath.Join(globalDir, "projects", "proj-a-2")
	require.NoError(t, os.MkdirAll(filepath.Join(projA2, "workspace"), 0o755))

	// Symlink inside proj-a pointing to sibling proj-b.
	symlinkEscape := filepath.Join(projA, "link-to-b")
	require.NoError(t, os.Symlink(projBWS, symlinkEscape))

	// Dangling symlink inside proj-a pointing to a non-existent path in proj-b.
	danglingEscape := filepath.Join(projA, "dangling-to-b")
	require.NoError(t, os.Symlink(filepath.Join(projB, "does-not-exist"), danglingEscape))

	// Externalized project-configs sibling dirs.
	cfgA := filepath.Join(globalDir, "project-configs", "proj-a__1111", ".scion")
	cfgAWS := filepath.Join(cfgA, "agents", "agent-1", "workspace")
	require.NoError(t, os.MkdirAll(cfgAWS, 0o755))
	cfgB := filepath.Join(globalDir, "project-configs", "proj-b__2222", ".scion")
	cfgBWS := filepath.Join(cfgB, "agents", "agent-1", "workspace")
	require.NoError(t, os.MkdirAll(cfgBWS, 0o755))

	ctx := context.Background()

	t.Run("same-project workspace accepted", func(t *testing.T) {
		assert.NoError(t, ValidateHostedAbsoluteWorkspace(ctx, projA, projA))
		assert.NoError(t, ValidateHostedAbsoluteWorkspace(ctx, projA, projAWS))
		assert.NoError(t, ValidateHostedAbsoluteWorkspace(ctx, filepath.Join(projA, ".scion"), projAWS))
		assert.NoError(t, ValidateHostedAbsoluteWorkspace(ctx, cfgA, cfgAWS))
	})

	t.Run("sibling-project workspace rejected", func(t *testing.T) {
		for _, ws := range []string{projB, projBWS, filepath.Join(projA2, "workspace"), cfgBWS} {
			err := ValidateHostedAbsoluteWorkspace(ctx, projA, ws)
			require.Error(t, err, "expected sibling workspace %q to be rejected for proj-a", ws)
			var lf *runtime.LaunchFailure
			require.True(t, errors.As(err, &lf), "expected LaunchFailure, got %v", err)
			assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
		}
		err := ValidateHostedAbsoluteWorkspace(ctx, cfgA, cfgBWS)
		require.Error(t, err, "expected sibling project-configs workspace to be rejected")
	})

	t.Run("traversal escape rejected", func(t *testing.T) {
		traversal := filepath.Join(projA, "workspace", "..", "..", "proj-b", "workspace")
		err := ValidateHostedAbsoluteWorkspace(ctx, projA, traversal)
		require.Error(t, err)
		var lf *runtime.LaunchFailure
		require.True(t, errors.As(err, &lf))
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
	})

	t.Run("symlink and dangling-symlink escapes rejected", func(t *testing.T) {
		for _, ws := range []string{symlinkEscape, filepath.Join(symlinkEscape, "sub"), danglingEscape} {
			err := ValidateHostedAbsoluteWorkspace(ctx, projA, ws)
			require.Error(t, err, "expected symlink escape %q to be rejected", ws)
			var lf *runtime.LaunchFailure
			require.True(t, errors.As(err, &lf))
			assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
		}
	})

	t.Run("missing or ambiguous project fails closed", func(t *testing.T) {
		// Missing projectPath.
		err := ValidateHostedAbsoluteWorkspace(ctx, "", projAWS)
		require.Error(t, err)
		var lf *runtime.LaunchFailure
		require.True(t, errors.As(err, &lf))
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)

		// Broker-wide parent directories themselves are not a target project.
		for _, broad := range []string{
			filepath.Join(globalDir, "projects"),
			filepath.Join(globalDir, "project-configs"),
		} {
			err := ValidateHostedAbsoluteWorkspace(ctx, broad, projAWS)
			require.Error(t, err, "broker-wide parent %q must fail closed", broad)
			var lf *runtime.LaunchFailure
			require.True(t, errors.As(err, &lf))
			assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
		}

		// Both projectPath and projectDir empty in hostedExplicitWorkspaceRootsFromGlobal.
		roots, rerr := hostedExplicitWorkspaceRootsFromGlobal(nil, "", "")
		assert.Nil(t, roots)
		require.Error(t, rerr)
	})

	t.Run("symlinked .scion project dir fails closed", func(t *testing.T) {
		spoofProj := filepath.Join(globalDir, "projects", "spoof-proj")
		require.NoError(t, os.MkdirAll(spoofProj, 0o755))
		require.NoError(t, os.Symlink(filepath.Join(projB, ".scion"), filepath.Join(spoofProj, ".scion")))

		err := ValidateHostedAbsoluteWorkspace(ctx, spoofProj, projBWS)
		require.Error(t, err)
		var lf *runtime.LaunchFailure
		require.True(t, errors.As(err, &lf))
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
	})

	t.Run("shared storage root itself fails closed and sibling rejected", func(t *testing.T) {
		mountRoot := t.TempDir()
		sharedBase := filepath.Join(mountRoot, "share1", "projects")
		sharedA := filepath.Join(sharedBase, "uuid-a")
		sharedAWS := filepath.Join(sharedA, "workspace")
		sharedB := filepath.Join(sharedBase, "uuid-b")
		sharedBWS := filepath.Join(sharedB, "workspace")
		require.NoError(t, os.MkdirAll(sharedAWS, 0o755))
		require.NoError(t, os.MkdirAll(sharedBWS, 0o755))

		// Symlink inside sharedA pointing to sharedB.
		sharedLink := filepath.Join(sharedA, "link-to-b")
		require.NoError(t, os.Symlink(sharedBWS, sharedLink))

		globalSettings := &config.VersionedSettings{
			Server: &config.V1ServerConfig{
				ProjectStorage: &config.V1ProjectStorageConfig{
					Backend: config.WorkspaceStorageBackendNFS,
					NFS: &config.V1NFSConfig{
						MountRoot:   mountRoot,
						SubPathRoot: "projects",
						Shares: []config.V1NFSShare{
							{ID: "share1", Server: "10.0.0.1", Export: "/export"},
						},
					},
				},
			},
		}

		// Broker-wide shared base without a project ID fails closed.
		roots, err := hostedExplicitWorkspaceRootsFromGlobal(globalSettings, sharedBase, sharedBase)
		assert.Nil(t, roots)
		require.Error(t, err)

		// Per-project shared root accepts own workspace, rejects sibling, traversal, symlink.
		rootsA, err := hostedExplicitWorkspaceRootsFromGlobal(globalSettings, sharedA, sharedA)
		require.NoError(t, err)
		_, err = runtime.ValidateWorkspaceSource(sharedAWS, rootsA...)
		assert.NoError(t, err)
		_, err = runtime.ValidateWorkspaceSource(sharedBWS, rootsA...)
		assert.Error(t, err)
		_, err = runtime.ValidateWorkspaceSource(filepath.Join(sharedA, "..", "uuid-b", "workspace"), rootsA...)
		assert.Error(t, err)
		_, err = runtime.ValidateWorkspaceSource(sharedLink, rootsA...)
		assert.Error(t, err)
	})
}

func TestHostedExplicitWorkspaceRoots_ExternalConfigPrecedenceAndSymlinkProjectID(t *testing.T) {
	const (
		ownID   = "11111111-1111-1111-1111-111111111111"
		otherID = "22222222-2222-2222-2222-222222222222"
	)

	t.Run("broker-private workspace record takes precedence over planted .scion/project-id", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		globalDir := filepath.Join(tmpHome, ".scion")

		projRoot := filepath.Join(globalDir, "projects", "app")
		projScion := filepath.Join(projRoot, ".scion")
		require.NoError(t, os.MkdirAll(projScion, 0o755))

		recPath, err := config.BrokerWorkspaceRecordPath("app")
		require.NoError(t, err)
		require.NoError(t, config.WriteWorkspaceRecord(recPath, ownID))

		// Plant a different project ID inside the workspace-writable .scion dir.
		require.NoError(t, config.WriteProjectID(projScion, otherID))

		ownExtWS := filepath.Join(globalDir, "project-configs", "app__11111111", ".scion", "agents", "a1", "workspace")
		otherExtWS := filepath.Join(globalDir, "project-configs", "app__22222222", ".scion", "agents", "v1", "workspace")
		require.NoError(t, os.MkdirAll(ownExtWS, 0o755))
		require.NoError(t, os.MkdirAll(otherExtWS, 0o755))

		roots, err := hostedExplicitWorkspaceRootsFromGlobal(nil, projRoot, projScion)
		require.NoError(t, err)

		_, err = runtime.ValidateWorkspaceSource(ownExtWS, roots...)
		assert.NoError(t, err, "broker-recorded external project-configs workspace should be permitted")

		_, err = runtime.ValidateWorkspaceSource(otherExtWS, roots...)
		assert.Error(t, err, "planted .scion/project-id must not admit another project's external config root")
	})

	t.Run("hub-managed project without broker record ignores planted .scion/project-id", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		globalDir := filepath.Join(tmpHome, ".scion")

		projRoot := filepath.Join(globalDir, "projects", "plain-app")
		projScion := filepath.Join(projRoot, ".scion")
		require.NoError(t, os.MkdirAll(projScion, 0o755))
		require.NoError(t, config.WriteProjectID(projScion, otherID))

		otherExtWS := filepath.Join(globalDir, "project-configs", "plain-app__22222222", ".scion", "agents", "v1", "workspace")
		require.NoError(t, os.MkdirAll(otherExtWS, 0o755))

		roots, err := hostedExplicitWorkspaceRootsFromGlobal(nil, projRoot, projScion)
		require.NoError(t, err)

		_, err = runtime.ValidateWorkspaceSource(projRoot, roots...)
		assert.NoError(t, err)

		_, err = runtime.ValidateWorkspaceSource(otherExtWS, roots...)
		assert.Error(t, err, "planted .scion/project-id without broker record must not admit external config root")
	})

	t.Run("linked project refuses symlinked .scion/project-id and accepts regular file", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		globalDir := filepath.Join(tmpHome, ".scion")

		// External file holding another project's ID.
		targetIDFile := filepath.Join(t.TempDir(), "other-project-id")
		require.NoError(t, os.WriteFile(targetIDFile, []byte(otherID+"\n"), 0o644))

		linkedRoot := filepath.Join(t.TempDir(), "linked-app")
		linkedScion := filepath.Join(linkedRoot, ".scion")
		linkedSub := filepath.Join(linkedRoot, "sub")
		require.NoError(t, os.MkdirAll(linkedScion, 0o755))
		require.NoError(t, os.MkdirAll(linkedSub, 0o755))
		require.NoError(t, os.Symlink(targetIDFile, filepath.Join(linkedScion, "project-id")))

		otherExtWS := filepath.Join(globalDir, "project-configs", "linked-app__22222222", ".scion", "agents", "v1", "workspace")
		require.NoError(t, os.MkdirAll(otherExtWS, 0o755))

		roots, err := hostedExplicitWorkspaceRootsFromGlobal(nil, linkedRoot, linkedScion)
		require.NoError(t, err)

		_, err = runtime.ValidateWorkspaceSource(linkedSub, roots...)
		assert.NoError(t, err, "linked project's own directory remains permitted")

		_, err = runtime.ValidateWorkspaceSource(otherExtWS, roots...)
		assert.Error(t, err, "symlinked .scion/project-id must not admit another project's external config root")

		// Replace symlink with a regular project-id file: own external config root is admitted.
		require.NoError(t, os.Remove(filepath.Join(linkedScion, "project-id")))
		require.NoError(t, config.WriteProjectID(linkedScion, ownID))
		ownExtWS := filepath.Join(globalDir, "project-configs", "linked-app__11111111", ".scion", "agents", "a1", "workspace")
		require.NoError(t, os.MkdirAll(ownExtWS, 0o755))

		roots, err = hostedExplicitWorkspaceRootsFromGlobal(nil, linkedRoot, linkedScion)
		require.NoError(t, err)
		_, err = runtime.ValidateWorkspaceSource(ownExtWS, roots...)
		assert.NoError(t, err, "regular .scion/project-id should admit own external config root")
	})
}

func TestReprovisionAndStart_HostedExplicitWorkspaceUsesPathcanonWrapper(t *testing.T) {
	t.Run("Reprovision routes through validateHostedAbsoluteWorkspace", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		projRoot := filepath.Join(tmpHome, ".scion", "projects", "demo")
		projectDir := filepath.Join(projRoot, ".scion")
		agentDir := filepath.Join(projectDir, "agents", "test-agent")
		require.NoError(t, os.MkdirAll(agentDir, 0o755))

		invalidWS := filepath.Join(projRoot, "bad\x00ws")
		mgr := &AgentManager{Runtime: &runtime.MockRuntime{}}
		_, err := mgr.Reprovision(context.Background(), api.StartOptions{
			Name:        "test-agent",
			ProjectPath: projectDir,
			Workspace:   invalidWS,
			HostedMode:  true,
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrReprovisionRefused)
		assert.ErrorIs(t, err, pathcanon.ErrInvalidName)

		var lf *runtime.LaunchFailure
		require.True(t, errors.As(err, &lf), "expected LaunchFailure, got %v", err)
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
	})

	t.Run("Start final containment routes through validateHostedAbsoluteWorkspace", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		projRoot := filepath.Join(tmpHome, ".scion", "projects", "demo")
		projectDir := filepath.Join(projRoot, ".scion")
		hcDir := filepath.Join(projectDir, "harness-configs", "claude")
		require.NoError(t, os.MkdirAll(hcDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: claude\nimage: dummy:latest\n"), 0o644))

		agentDir := filepath.Join(projectDir, "agents", "existing-agent")
		require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "home"), 0o755))
		cfgBytes, err := json.Marshal(&api.ScionConfig{
			Harness:           "claude",
			HarnessConfig:     "claude",
			Image:             "dummy:latest",
			ExplicitWorkspace: true,
			Volumes: []api.VolumeMount{
				{Source: filepath.Join(projRoot, "bad\x00ws"), Target: "/workspace"},
			},
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), cfgBytes, 0o644))

		runCalled := false
		rt := &runtime.MockRuntime{
			NameFunc: func() string { return "docker" },
			RunFunc: func(_ context.Context, _ runtime.RunConfig) (string, error) {
				runCalled = true
				return "unexpected-container", nil
			},
		}
		mgr := NewManager(rt)
		_, err = mgr.Start(context.Background(), api.StartOptions{
			Name:        "existing-agent",
			ProjectPath: projectDir,
			HostedMode:  true,
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, pathcanon.ErrInvalidName)

		var lf *runtime.LaunchFailure
		require.True(t, errors.As(err, &lf), "expected LaunchFailure, got %v", err)
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
		assert.False(t, runCalled, "runtime.Run must not be called when workspace validation refuses")
	})
}

func TestHostedExplicitWorkspaceRoots_RejectsStrictAncestorOfSharedBase(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	mountRoot := t.TempDir()
	shareRoot := filepath.Join(mountRoot, "share1")
	sharedBase := filepath.Join(shareRoot, "projects")
	sharedA := filepath.Join(sharedBase, "uuid-a")
	sharedAWS := filepath.Join(sharedA, "workspace")
	require.NoError(t, os.MkdirAll(sharedAWS, 0o755))

	// Place .scion directories at strict ancestors of sharedBase.
	require.NoError(t, os.MkdirAll(filepath.Join(mountRoot, ".scion"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(shareRoot, ".scion"), 0o755))

	globalSettings := &config.VersionedSettings{
		Server: &config.V1ServerConfig{
			ProjectStorage: &config.V1ProjectStorageConfig{
				Backend: config.WorkspaceStorageBackendNFS,
				NFS: &config.V1NFSConfig{
					MountRoot:   mountRoot,
					SubPathRoot: "projects",
					Shares: []config.V1NFSShare{
						{ID: "share1", Server: "10.0.0.1", Export: "/export"},
					},
				},
			},
		},
	}

	for _, ancestor := range []string{mountRoot, shareRoot} {
		roots, err := hostedExplicitWorkspaceRootsFromGlobal(globalSettings, ancestor, filepath.Join(ancestor, ".scion"))
		assert.Nil(t, roots, "strict ancestor %q of sharedBase must not yield roots", ancestor)
		require.Error(t, err, "strict ancestor %q of sharedBase must fail closed", ancestor)
	}

	// A project under sharedBase continues to resolve normally.
	rootsA, err := hostedExplicitWorkspaceRootsFromGlobal(globalSettings, sharedA, filepath.Join(sharedA, ".scion"))
	require.NoError(t, err)
	_, err = runtime.ValidateWorkspaceSource(sharedAWS, rootsA...)
	assert.NoError(t, err)
}

func TestHostedExternalProjectConfigDir_StrictRejectsOversizeAndSymlinkScion(t *testing.T) {
	const ownID = "11111111-aaaa-aaaa-aaaa-111111111111"
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	projectsBase := filepath.Join(tmpHome, ".scion", "projects")

	t.Run("oversize project-id rejected", func(t *testing.T) {
		linkedRoot := filepath.Join(t.TempDir(), "oversize-app")
		linkedScion := filepath.Join(linkedRoot, ".scion")
		require.NoError(t, os.MkdirAll(linkedScion, 0o755))
		oversize := ownID + strings.Repeat(" ", int(config.MaxProjectIDFileBytes)-len(ownID)+1)
		require.NoError(t, os.WriteFile(filepath.Join(linkedScion, "project-id"), []byte(oversize), 0o644))

		assert.Empty(t, hostedExternalProjectConfigDir(linkedScion, projectsBase))
	})

	t.Run("symlinked .scion dir rejected", func(t *testing.T) {
		realScion := filepath.Join(t.TempDir(), "real-scion")
		require.NoError(t, os.MkdirAll(realScion, 0o755))
		require.NoError(t, config.WriteProjectID(realScion, ownID))

		linkedRoot := filepath.Join(t.TempDir(), "symlink-scion-app")
		require.NoError(t, os.MkdirAll(linkedRoot, 0o755))
		linkedScion := filepath.Join(linkedRoot, ".scion")
		if err := os.Symlink(realScion, linkedScion); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		assert.Empty(t, hostedExternalProjectConfigDir(linkedScion, projectsBase))
	})

	t.Run("valid regular project-id accepted", func(t *testing.T) {
		linkedRoot := filepath.Join(t.TempDir(), "valid-app")
		linkedScion := filepath.Join(linkedRoot, ".scion")
		require.NoError(t, os.MkdirAll(linkedScion, 0o755))
		require.NoError(t, config.WriteProjectID(linkedScion, ownID))

		extDir := hostedExternalProjectConfigDir(linkedScion, projectsBase)
		assert.Equal(t, filepath.Join(tmpHome, ".scion", "project-configs", "valid-app__11111111", ".scion"), extDir)
	})
}

func TestValidateHostedAbsoluteWorkspace_ReasonCodes(t *testing.T) {
	ctx := context.Background()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	projA := filepath.Join(tmpHome, ".scion", "projects", "proj-a")
	projAWS := filepath.Join(projA, "workspace")
	require.NoError(t, os.MkdirAll(projAWS, 0o755))
	outsideDir := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))

	assertReason := func(t *testing.T, err error, wantReason string) {
		t.Helper()
		require.Error(t, err)
		var lf *runtime.LaunchFailure
		require.ErrorAs(t, err, &lf)
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, lf.Code)
		assert.Equal(t, wantReason, lf.Reason)
	}

	t.Run("project_path_unresolved for empty projectPath", func(t *testing.T) {
		assertReason(t, ValidateHostedAbsoluteWorkspace(ctx, "", projAWS), api.WorkspaceNotPermittedReasonProjectPathUnresolved)
	})

	t.Run("project_path_unresolved preserves retired marker error for unwrapping", func(t *testing.T) {
		retiredProj := filepath.Join(tmpHome, ".scion", "projects", "retired-proj")
		require.NoError(t, os.MkdirAll(retiredProj, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(retiredProj, ".scion"), []byte("project-id: 11111111-2222-3333-4444-555555555555\nproject-slug: retired-proj\n"), 0o644))

		err := ValidateHostedAbsoluteWorkspace(ctx, retiredProj, retiredProj)
		assertReason(t, err, api.WorkspaceNotPermittedReasonProjectPathUnresolved)
		assert.ErrorIs(t, err, config.ErrRetiredProjectMarker)
	})

	t.Run("roots_unresolved for uninitialized outside project", func(t *testing.T) {
		assertReason(t, ValidateHostedAbsoluteWorkspace(ctx, outsideDir, outsideDir), api.WorkspaceNotPermittedReasonRootsUnresolved)
	})

	t.Run("outside_permitted_roots for path outside project root", func(t *testing.T) {
		assertReason(t, ValidateHostedAbsoluteWorkspace(ctx, projA, outsideDir), api.WorkspaceNotPermittedReasonOutsidePermittedRoots)
	})

	t.Run("invalid_source for NUL byte in workspace path", func(t *testing.T) {
		assertReason(t, ValidateHostedAbsoluteWorkspace(ctx, projA, projAWS+"\x00bad"), api.WorkspaceNotPermittedReasonInvalidSource)
	})

	t.Run("invalid_source for disallowed path under project root", func(t *testing.T) {
		disallowed := filepath.Join(projA, ".scion", "settings.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(disallowed), 0o755))
		assertReason(t, ValidateHostedAbsoluteWorkspace(ctx, projA, disallowed), api.WorkspaceNotPermittedReasonInvalidSource)
	})
}
