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
	"strings"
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

// isolateProjectInitEnv points HOME (and USERPROFILE on Windows) at a fresh
// temp dir and clears ambient SCION_* variables that config.InitProject and
// config.LoadVersionedSettings read, so tests remain hermetic when run inside
// an agent container (ptone/scion#11510).
func isolateProjectInitEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, name := range []string{
		"SCION_HUB_ENABLED",
		"SCION_HUB_LINKED",
		"SCION_HUB_ENDPOINT",
		"SCION_HUB_URL",
		"SCION_HUB_PROJECT_ID",
		"SCION_HUB_LOCAL_ONLY",
		"SCION_HUB_TOKEN",
		"SCION_HUB_API_KEY",
		"SCION_PROJECT_ID",
		"SCION_PROJECT_TYPE",
		"SCION_AGENT_ID",
		"SCION_HOST_UID",
		"SCION_CLI_MODE",
		"SCION_DEFAULT_TEMPLATE",
		"SCION_SCHEMA_VERSION",
	} {
		t.Setenv(name, "")
	}
	for _, kv := range os.Environ() {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(name, "SCION_HUB_") && !strings.HasPrefix(name, "SCION_HUB_TEST_") {
			t.Setenv(name, "")
		}
	}
}

// TestInitHubManagedProject_MatchesCLIInitProjectLayout verifies that local
// hub-native project creation routes through config.InitProject and produces
// the exact same .scion marker and external project-config layout as CLI
// InitProject on a non-git directory, while also recording hub connection
// settings and project identity.
func TestInitHubManagedProject_MatchesCLIInitProjectLayout(t *testing.T) {
	isolateProjectInitEnv(t)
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

	// Hub-native workspace uses broker-private workspace record (no .scion regular
	// file in workspace); CLI non-git workspace uses standard .scion/ directory.
	_, err = os.Lstat(hubScionEntry)
	assert.True(t, os.IsNotExist(err), "hub-native workspace must not have a .scion regular file")
	hubRecID, ok := config.BrokerWorkspaceProjectID(hubWorkspace)
	require.True(t, ok, "hub-native workspace must have a broker-workspaces record")
	assert.Equal(t, project.ID, hubRecID)

	cliInfo, err := os.Stat(cliScionEntry)
	require.NoError(t, err)
	assert.True(t, cliInfo.IsDir(), "CLI non-git .scion must be a directory")
	cliGotID, err := config.ReadProjectID(cliScionEntry)
	require.NoError(t, err)
	assert.Equal(t, cliProjectID, cliGotID)

	// Both resolve to external project-config directories under ~/.scion/project-configs/.
	hubExtDir := config.GetProjectConfigDir(hubWorkspace)
	cliExtDir := config.GetProjectConfigDir(cliScionEntry)
	require.NotEqual(t, hubWorkspace, hubExtDir)
	require.NotEqual(t, cliScionEntry, cliExtDir)

	assert.Equal(t, []layoutEntry{
		{rel: "agents", isDir: true},
		{rel: "settings.yaml", isDir: false},
	}, collectTreeLayout(t, cliExtDir),
		"CLI non-git external project-config layout must contain agents/ and settings.yaml")
	assert.Equal(t, []layoutEntry{
		{rel: "agents", isDir: true},
		{rel: "settings.yaml", isDir: false},
		{rel: "templates", isDir: true},
	}, collectTreeLayout(t, hubExtDir))

	// Verify hub-native settings and metadata in the resolved settings.yaml.
	vs, err := config.LoadVersionedSettings(hubExtDir)
	require.NoError(t, err)
	assert.Equal(t, "1", vs.SchemaVersion)
	require.NotNil(t, vs.Hub)
	require.NotNil(t, vs.Hub.Enabled)
	assert.True(t, *vs.Hub.Enabled)
	assert.Equal(t, srv.HubEndpointFor(HubEndpointForProjectSettings), vs.Hub.Endpoint)
	assert.Equal(t, project.ID, vs.Hub.ProjectID)
}

// TestInitHubManagedProject_Idempotent verifies that calling
// initHubManagedProject more than once on the local backend preserves the
// broker-private workspace record, external config path, custom files, and hub settings.
func TestInitHubManagedProject_Idempotent(t *testing.T) {
	isolateProjectInitEnv(t)
	srv, _ := testServer(t)

	project, workspacePath := createTestHubManagedProject(t, srv, "Idempotent Native")
	extDir := config.GetProjectConfigDir(workspacePath)
	require.NotEqual(t, workspacePath, extDir)

	recordBefore, ok := config.BrokerWorkspaceProjectID(workspacePath)
	require.True(t, ok)

	// Add a custom template file and custom setting to verify preservation.
	customTemplate := filepath.Join(extDir, "templates", "custom.yaml")
	require.NoError(t, os.WriteFile(customTemplate, []byte("name: custom\n"), 0o644))
	require.NoError(t, config.UpdateSetting(extDir, "default_template", "custom", false))

	// Re-run initHubManagedProject.
	require.NoError(t, srv.initHubManagedProject(context.Background(), project))

	_, statErr := os.Lstat(filepath.Join(workspacePath, config.DotScion))
	assert.True(t, os.IsNotExist(statErr), "hub-native workspace must not gain a .scion entry")

	recordAfter, ok := config.BrokerWorkspaceProjectID(workspacePath)
	require.True(t, ok)
	assert.Equal(t, recordBefore, recordAfter, "broker-workspaces record must remain unchanged")
	assert.Equal(t, extDir, config.GetProjectConfigDir(workspacePath), "external config path must remain unchanged")

	customData, err := os.ReadFile(customTemplate)
	require.NoError(t, err)
	assert.Equal(t, "name: custom\n", string(customData), "custom files must be preserved")

	vs, err := config.LoadVersionedSettings(extDir)
	require.NoError(t, err)
	assert.Equal(t, "custom", vs.DefaultTemplate, "custom settings must be preserved")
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
	isolateProjectInitEnv(t)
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
	// in broker-workspaces and hub connection settings in its resolved external
	// config dir, without placing a .scion file in the workspace.
	nativeProj, nativeWorkspace := createTestHubManagedProject(t, srv, "Native Converged")
	nativeExtDir := config.GetProjectConfigDir(nativeWorkspace)

	for name, tc := range map[string]struct {
		workspace       string
		extDir          string
		projectID       string
		useBrokerRecord bool
	}{
		"shared-workspace-clone": {workspace: sharedWorkspace, extDir: sharedExtDir, projectID: sharedProj.ID},
		"hub-native":             {workspace: nativeWorkspace, extDir: nativeExtDir, projectID: nativeProj.ID, useBrokerRecord: true},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.useBrokerRecord {
				gotID, ok := config.BrokerWorkspaceProjectID(tc.workspace)
				require.True(t, ok)
				assert.Equal(t, tc.projectID, gotID)
			} else {
				ident, err := config.ReadWorkspaceIdentity(tc.workspace)
				require.NoError(t, err)
				require.NotNil(t, ident)
				assert.Equal(t, tc.projectID, ident.ID)
			}

			vs, err := config.LoadVersionedSettings(tc.extDir)
			require.NoError(t, err)
			require.NotNil(t, vs.Hub)
			require.NotNil(t, vs.Hub.Enabled)
			assert.True(t, *vs.Hub.Enabled)
			assert.Equal(t, tc.projectID, vs.Hub.ProjectID)
		})
	}
}

// TestInitHubManagedProject_SlugRenameUpdatesRecordAndPreservesSettings verifies
// that renaming a hub-native project's slug on the local backend migrates the
// broker-private workspace record and project-configs directory, preserving
// settings.yaml and shared-dir resolution without writing any .scion file.
func TestInitHubManagedProject_SlugRenameUpdatesRecordAndPreservesSettings(t *testing.T) {
	isolateProjectInitEnv(t)
	srv, _ := testServer(t)

	project, oldWorkspace := createTestHubManagedProject(t, srv, "Rename Native")
	oldRecID, ok := config.BrokerWorkspaceProjectID(oldWorkspace)
	require.True(t, ok)
	require.Equal(t, project.ID, oldRecID)

	// Set a custom key in settings.yaml before renaming.
	require.NoError(t, config.UpdateSetting(oldWorkspace, "default_template", "custom-pre-rename", false))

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
	_, err = os.Lstat(filepath.Join(newWorkspace, config.DotScion))
	require.True(t, os.IsNotExist(err), "renamed workspace must not have a .scion regular file")

	// Broker workspace record must be migrated to newSlug with the same ProjectID.
	gotID, ok := config.BrokerWorkspaceProjectID(newWorkspace)
	require.True(t, ok, "broker workspace record must exist under renamed slug")
	assert.Equal(t, renamed.ID, gotID)

	// Resolved external config dir must contain settings.yaml with hub keys and custom key intact.
	newExtDir := config.GetProjectConfigDir(newWorkspace)
	require.NotEqual(t, newWorkspace, newExtDir)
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

// TestInitHubManagedProject_SlugRenameSkipsForeignRecord verifies that slug
// rename never moves a broker-workspaces record whose ProjectID does not match
// the project being renamed.
func TestInitHubManagedProject_SlugRenameSkipsForeignRecord(t *testing.T) {
	isolateProjectInitEnv(t)
	srv, _ := testServer(t)

	project, oldWorkspace := createTestHubManagedProject(t, srv, "Foreign Marker Source")
	const foreignID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	oldRecPath, err := config.BrokerWorkspaceRecordPath(project.Slug)
	require.NoError(t, err)
	require.NoError(t, config.WriteWorkspaceRecord(oldRecPath, foreignID))

	const newSlug = "foreign-marker-renamed"
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+project.ID, map[string]string{
		"slug": newSlug,
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	// Foreign record under old slug must remain untouched; new slug gets no record.
	gotOld, err := config.ReadWorkspaceRecord(oldRecPath)
	require.NoError(t, err)
	assert.Equal(t, foreignID, gotOld)
	newRecPath, err := config.BrokerWorkspaceRecordPath(newSlug)
	require.NoError(t, err)
	_, err = os.Lstat(newRecPath)
	assert.True(t, os.IsNotExist(err))
	_ = oldWorkspace
}
