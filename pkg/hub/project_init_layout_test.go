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
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// layoutEntry describes a relative entry (file or dir) inside a project config tree.
type layoutEntry struct {
	rel   string
	isDir bool
}

// collectTreeLayout returns the sorted list of relative paths and dir/file kinds
// beneath root (excluding root itself).
func collectTreeLayout(t *testing.T, root string) []layoutEntry {
	t.Helper()
	var entries []layoutEntry
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." || d.Name() == ".settings.lock" {
			return nil
		}
		entries = append(entries, layoutEntry{
			rel:   filepath.ToSlash(rel),
			isDir: d.IsDir(),
		})
		return nil
	})
	require.NoError(t, err)
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].rel < entries[j].rel
	})
	return entries
}

// TestInitHubManagedProject_MatchesCLIInitProjectLayout verifies that local
// hub-native project creation routes through config.InitProject and produces
// the exact same .scion marker and external project-config layout as CLI
// InitProject on a non-git directory, while also recording hub connection
// settings and project identity.
func TestInitHubManagedProject_MatchesCLIInitProjectLayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, _ := testServer(t)

	// 1. Create a hub-native project via the API (local workspace backend).
	project, hubWorkspace := createTestHubManagedProject(t, srv, "Layout Parity")
	hubScionEntry := filepath.Join(hubWorkspace, config.DotScion)

	// 2. Initialize a non-git project via CLI config.InitProject (current-dir form).
	cliWorkspace := filepath.Join(t.TempDir(), "cli-parity")
	require.NoError(t, os.MkdirAll(cliWorkspace, 0o755))
	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(cliWorkspace))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	const cliProjectID = "11111111-2222-4333-8444-555555555555"
	require.NoError(t, config.InitProject("", nil, config.InitProjectOpts{
		SkipRuntimeCheck: true,
		ProjectID:        cliProjectID,
	}))
	cliScionEntry := filepath.Join(cliWorkspace, config.DotScion)

	// Both workspaces must use the .scion marker file (external layout).
	assert.True(t, config.IsProjectMarkerFile(hubScionEntry), "hub-native .scion must be a marker file")
	assert.True(t, config.IsProjectMarkerFile(cliScionEntry), "CLI non-git .scion must be a marker file")

	hubMarker, err := config.ReadProjectMarker(hubScionEntry)
	require.NoError(t, err)
	assert.Equal(t, project.ID, hubMarker.ProjectID)
	assert.Equal(t, project.Slug, hubMarker.ProjectSlug)

	cliMarker, err := config.ReadProjectMarker(cliScionEntry)
	require.NoError(t, err)
	assert.Equal(t, cliProjectID, cliMarker.ProjectID)
	assert.Equal(t, "cli-parity", cliMarker.ProjectSlug)

	// Both workspaces must have identical workspace-level .scion entries and
	// identical external project-config directory layouts.
	hubExtDir := config.GetProjectConfigDir(hubScionEntry)
	cliExtDir := config.GetProjectConfigDir(cliScionEntry)
	require.NotEqual(t, hubScionEntry, hubExtDir)
	require.NotEqual(t, cliScionEntry, cliExtDir)

	assert.Equal(t, collectTreeLayout(t, cliExtDir), collectTreeLayout(t, hubExtDir),
		"hub-native external project-config layout must match CLI InitProject layout")
	assert.Equal(t, []layoutEntry{
		{rel: "agents", isDir: true},
		{rel: "settings.yaml", isDir: false},
		{rel: "templates", isDir: true},
	}, collectTreeLayout(t, hubExtDir))

	// Verify hub-native settings and metadata in the resolved settings.yaml.
	vs, err := config.LoadVersionedSettings(hubExtDir)
	require.NoError(t, err)
	assert.Equal(t, "1", vs.SchemaVersion)
	assert.Equal(t, hubWorkspace, vs.WorkspacePath)
	require.NotNil(t, vs.Hub)
	require.NotNil(t, vs.Hub.Enabled)
	assert.True(t, *vs.Hub.Enabled)
	assert.Equal(t, srv.HubEndpointFor(HubEndpointForProjectSettings), vs.Hub.Endpoint)
	assert.Equal(t, project.ID, vs.Hub.ProjectID)
}

// TestInitHubManagedProject_Idempotent verifies that calling
// initHubManagedProject more than once on the local backend preserves the
// marker file, external config path, custom files, and hub settings.
func TestInitHubManagedProject_Idempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, _ := testServer(t)

	project, workspacePath := createTestHubManagedProject(t, srv, "Idempotent Native")
	scionEntry := filepath.Join(workspacePath, config.DotScion)
	extDir := config.GetProjectConfigDir(scionEntry)
	require.NotEqual(t, scionEntry, extDir)

	markerBefore, err := os.ReadFile(scionEntry)
	require.NoError(t, err)

	// Add a custom template file and custom setting to verify preservation.
	customTemplate := filepath.Join(extDir, "templates", "custom.yaml")
	require.NoError(t, os.WriteFile(customTemplate, []byte("name: custom\n"), 0o644))
	require.NoError(t, config.UpdateSetting(scionEntry, "default_template", "custom", false))

	// Re-run initHubManagedProject.
	require.NoError(t, srv.initHubManagedProject(context.Background(), project))

	markerAfter, err := os.ReadFile(scionEntry)
	require.NoError(t, err)
	assert.Equal(t, string(markerBefore), string(markerAfter), ".scion marker must remain unchanged")
	assert.Equal(t, extDir, config.GetProjectConfigDir(scionEntry), "external config path must remain unchanged")

	customData, err := os.ReadFile(customTemplate)
	require.NoError(t, err)
	assert.Equal(t, "name: custom\n", string(customData), "custom files must be preserved")

	vs, err := config.LoadVersionedSettings(extDir)
	require.NoError(t, err)
	assert.Equal(t, "custom", vs.DefaultTemplate, "custom settings must be preserved")
	assert.Equal(t, workspacePath, vs.WorkspacePath)
	require.NotNil(t, vs.Hub)
	require.NotNil(t, vs.Hub.Enabled)
	assert.True(t, *vs.Hub.Enabled)
	assert.Equal(t, project.ID, vs.Hub.ProjectID)
}

// TestInitHubManagedProject_ConvergesAllThreePaths verifies that all three
// local initialization paths (CLI InitProject, hub shared-workspace clone, and
// hub-native project creation) use config.InitProject and produce consistent
// layouts matching their repository type (git vs non-git) with matching
// workspace identity and hub connection settings.
func TestInitHubManagedProject_ConvergesAllThreePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, _ := testServer(t)

	// Create a local source git repository for the shared-workspace clone path
	// and a CLI git InitProject reference.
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

	// Path 2: hub shared-workspace clone.
	sharedProj := sharedWorkspaceProject("shared-clone-parity")
	sharedProj.Labels[store.LabelCloneURL] = sourceDir
	sharedProj.Labels[store.LabelDefaultBranch] = "master"
	require.NoError(t, srv.cloneSharedWorkspaceProject(context.Background(), sharedProj))
	sharedWorkspace, err := localProjectPath(sharedProj.Slug)
	require.NoError(t, err)
	sharedScion := filepath.Join(sharedWorkspace, config.DotScion)
	sharedExtDir := config.GetProjectConfigDir(sharedScion)

	// Path 1 (git): CLI InitProject on a second clone of the same repo.
	cliGitRepo := filepath.Join(t.TempDir(), "cli-git-parity")
	cmd := exec.Command("git", "clone", sourceDir, cliGitRepo)
	require.NoError(t, cmd.Run())
	cliGitScion := filepath.Join(cliGitRepo, config.DotScion)
	require.NoError(t, config.InitProject(cliGitScion, nil, config.InitProjectOpts{
		SkipRuntimeCheck: true,
		ProjectID:        "22222222-3333-4444-8555-666666666666",
	}))
	cliGitExtDir := config.GetProjectConfigDir(cliGitScion)

	// Shared-workspace clone matches CLI git InitProject layout.
	assert.Equal(t, collectTreeLayout(t, cliGitScion), collectTreeLayout(t, sharedScion))
	assert.Equal(t, collectTreeLayout(t, cliGitExtDir), collectTreeLayout(t, sharedExtDir))

	// Path 3: hub-native project creation (non-git) produces the hub identity
	// and hub connection settings in its resolved external config dir, just
	// like Path 2 does.
	nativeProj, nativeWorkspace := createTestHubManagedProject(t, srv, "Native Converged")
	nativeScion := filepath.Join(nativeWorkspace, config.DotScion)
	nativeExtDir := config.GetProjectConfigDir(nativeScion)

	for name, tc := range map[string]struct {
		workspace string
		extDir    string
		projectID string
	}{
		"shared-workspace-clone": {workspace: sharedWorkspace, extDir: sharedExtDir, projectID: sharedProj.ID},
		"hub-native":             {workspace: nativeWorkspace, extDir: nativeExtDir, projectID: nativeProj.ID},
	} {
		t.Run(name, func(t *testing.T) {
			ident, err := config.ReadWorkspaceIdentity(tc.workspace)
			require.NoError(t, err)
			require.NotNil(t, ident)
			assert.Equal(t, tc.projectID, ident.ID)

			vs, err := config.LoadVersionedSettings(tc.extDir)
			require.NoError(t, err)
			require.NotNil(t, vs.Hub)
			require.NotNil(t, vs.Hub.Enabled)
			assert.True(t, *vs.Hub.Enabled)
			assert.Equal(t, tc.projectID, vs.Hub.ProjectID)
		})
	}
}

// TestInitHubManagedProject_SlugRenameUpdatesMarkerAndPreservesSettings is a
// regression test for R1: renaming a hub-native project's slug on the local
// backend must rewrite the moved workspace's .scion marker file so it resolves
// to the renamed project-configs directory, preserving settings.yaml and
// shared-dir resolution.
func TestInitHubManagedProject_SlugRenameUpdatesMarkerAndPreservesSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, _ := testServer(t)

	project, oldWorkspace := createTestHubManagedProject(t, srv, "Rename Native")
	oldScionEntry := filepath.Join(oldWorkspace, config.DotScion)
	require.True(t, config.IsProjectMarkerFile(oldScionEntry))

	oldMarker, err := config.ReadProjectMarker(oldScionEntry)
	require.NoError(t, err)

	// Set a custom key in settings.yaml before renaming.
	require.NoError(t, config.UpdateSetting(oldScionEntry, "default_template", "custom-pre-rename", false))

	// PATCH the project slug through the API.
	const newSlug = "rename-native-after"
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+project.ID, map[string]string{
		"slug": newSlug,
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var renamed store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&renamed))
	require.Equal(t, newSlug, renamed.Slug)

	newWorkspace, err := localProjectPath(renamed.Slug)
	require.NoError(t, err)
	newScionEntry := filepath.Join(newWorkspace, config.DotScion)
	require.True(t, config.IsProjectMarkerFile(newScionEntry), "renamed workspace .scion must remain a marker file")

	// Marker must report the new slug while keeping ProjectID and ProjectName.
	gotMarker, err := config.ReadProjectMarker(newScionEntry)
	require.NoError(t, err)
	assert.Equal(t, renamed.ID, gotMarker.ProjectID)
	assert.Equal(t, oldMarker.ProjectName, gotMarker.ProjectName)
	assert.Equal(t, newSlug, gotMarker.ProjectSlug)

	// Resolved external config dir must contain settings.yaml with hub keys and custom key intact.
	newExtDir := config.GetProjectConfigDir(newScionEntry)
	require.NotEqual(t, newScionEntry, newExtDir)
	_, err = os.Stat(filepath.Join(newExtDir, "settings.yaml"))
	require.NoError(t, err, "settings.yaml must exist in resolved external config dir after rename")

	vs, err := config.LoadVersionedSettings(newExtDir)
	require.NoError(t, err)
	assert.Equal(t, "custom-pre-rename", vs.DefaultTemplate, "custom setting must survive slug rename")
	require.NotNil(t, vs.Hub)
	require.NotNil(t, vs.Hub.Enabled)
	assert.True(t, *vs.Hub.Enabled)
	assert.Equal(t, renamed.ID, vs.Hub.ProjectID)

	// Shared-dir resolution must succeed for the renamed project record.
	sharedDir, err := resolveHubProjectSharedDirPath(&renamed, "docs")
	require.NoError(t, err)
	assert.Equal(t, resolveTestSharedDirPath(t, &renamed, "docs"), sharedDir)
}

// TestInitHubManagedProject_SlugRenameSkipsForeignMarker verifies that slug
// rename never rewrites a .scion marker whose ProjectID does not match the
// project being renamed.
func TestInitHubManagedProject_SlugRenameSkipsForeignMarker(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, _ := testServer(t)

	project, oldWorkspace := createTestHubManagedProject(t, srv, "Foreign Marker Source")
	oldScionEntry := filepath.Join(oldWorkspace, config.DotScion)

	foreignMarker := &config.ProjectMarker{
		ProjectID:   "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		ProjectName: "Foreign Project",
		ProjectSlug: "foreign-slug",
	}
	require.NoError(t, config.WriteProjectMarker(oldScionEntry, foreignMarker))

	const newSlug = "foreign-marker-renamed"
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+project.ID, map[string]string{
		"slug": newSlug,
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	newWorkspace, err := localProjectPath(newSlug)
	require.NoError(t, err)
	gotMarker, err := config.ReadProjectMarker(filepath.Join(newWorkspace, config.DotScion))
	require.NoError(t, err)
	assert.Equal(t, foreignMarker.ProjectID, gotMarker.ProjectID)
	assert.Equal(t, foreignMarker.ProjectName, gotMarker.ProjectName)
	assert.Equal(t, foreignMarker.ProjectSlug, gotMarker.ProjectSlug)
}
