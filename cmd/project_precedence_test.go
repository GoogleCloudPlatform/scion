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

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setOrUnsetTestEnv sets key to val for the test, or removes it entirely
// when val is empty (an empty SCION_ value would still override settings).
func setOrUnsetTestEnv(t *testing.T, key, val string) {
	t.Helper()
	t.Setenv(key, val)
	if val == "" {
		require.NoError(t, os.Unsetenv(key))
	}
}

// setProjectFlagForTest sets the --project flag variable as the root command
// leaves it (--global becomes "global") and restores it after the test.
func setProjectFlagForTest(t *testing.T, flag string) {
	t.Helper()
	origProject, origGlobal := projectPath, globalMode
	t.Cleanup(func() { projectPath, globalMode = origProject, origGlobal })
	projectPath, globalMode = flag, false
}

// TestRequireHub_ProjectFlagPrecedence drives the CLI entry point
// with the --project / -g / --global values the root command passes through
// (--global becomes "global"). An explicit flag must win over the
// SCION_PROJECT* environment of an agent container (ptone/scion#3123), and
// -g global with no project ID resolves to the hub's Global project
// (ptone/scion#3124). The full precedence table lives in
// pkg/hubsync TestEnsureHubReady_ProjectPrecedence.
func TestRequireHub_ProjectFlagPrecedence(t *testing.T) {
	const (
		envProjectID  = "env-project-id"
		globalLocalID = "global-local-id"
		hubGlobalID   = "hub-global-project-id"
	)

	cases := []struct {
		name string
		flag string
		// passResolvedCwd passes config.GetResolvedProjectDir("") with no
		// flag, as harness-config sync, push and install do.
		passResolvedCwd bool
		globalProjectID string
		envID, envSlug  string
		wantID          string
	}{
		{name: "-g global beats env", flag: "global", globalProjectID: globalLocalID, envID: envProjectID, envSlug: "env-project", wantID: globalLocalID},
		{name: "-g global beats env, hub Global", flag: "global", envID: envProjectID, envSlug: "env-project", wantID: hubGlobalID},
		{name: "-g global, no env, hub Global", flag: "global", wantID: hubGlobalID},
		{name: "no flag, env wins", flag: "", globalProjectID: globalLocalID, envID: envProjectID, envSlug: "env-project", wantID: envProjectID},
		{name: "no flag, no env, global settings", flag: "", globalProjectID: globalLocalID, wantID: globalLocalID},
		{name: "no flag, resolved cwd dir, env wins", passResolvedCwd: true, globalProjectID: globalLocalID, envID: envProjectID, envSlug: "env-project", wantID: envProjectID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/healthz":
					_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
				case "/api/v1/projects":
					var projects []hubclient.Project
					if r.URL.Query().Get("slug") == "global" {
						projects = append(projects, hubclient.Project{ID: hubGlobalID, Name: "Global", Slug: "global"})
					}
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": projects, "totalCount": len(projects)})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			tmpHome := t.TempDir()
			globalDir := filepath.Join(tmpHome, ".scion")
			require.NoError(t, os.MkdirAll(globalDir, 0755))
			settings := fmt.Sprintf("hub:\n  enabled: true\n  endpoint: %s\n", server.URL)
			if tc.globalProjectID != "" {
				settings = "project_id: " + tc.globalProjectID + "\n" + settings
			}
			require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settings), 0644))

			t.Setenv("HOME", tmpHome)
			setOrUnsetTestEnv(t, "SCION_HUB_ENDPOINT", server.URL)
			setOrUnsetTestEnv(t, "SCION_HUB_URL", "")
			setOrUnsetTestEnv(t, "SCION_HUB_PROJECT_ID", "")
			setOrUnsetTestEnv(t, "SCION_PROJECT_ID", tc.envID)
			setOrUnsetTestEnv(t, "SCION_PROJECT", tc.envSlug)
			setOrUnsetTestEnv(t, "SCION_DEV_TOKEN", "test-dev-token")
			setOrUnsetTestEnv(t, "SCION_AUTH_TOKEN", "")
			t.Chdir(tmpHome)
			setProjectFlagForTest(t, tc.flag)

			arg := tc.flag
			if tc.passResolvedCwd {
				resolved, err := config.GetResolvedProjectDir("")
				require.NoError(t, err)
				arg = resolved
			}

			hubCtx, err := requireHub(arg)
			require.NoError(t, err)
			require.NotNil(t, hubCtx)
			assert.Equal(t, tc.wantID, hubCtx.ProjectID)

			id, err := GetProjectID(hubCtx)
			require.NoError(t, err)
			assert.Equal(t, tc.wantID, id)
		})
	}
}

// TestGetProjectID_UnlinkedGlobalExplainsFlag covers the remaining
// ptone/scion#3124 case: a hub context on the local global directory with
// no project ID and no git remote explains how to reach a hub project
// instead of asking for a git origin remote.
func TestGetProjectID_UnlinkedGlobalExplainsFlag(t *testing.T) {
	t.Chdir(t.TempDir()) // not a git repository

	_, err := GetProjectID(&HubContext{IsGlobal: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--project <slug|id>")
	assert.NotContains(t, err.Error(), "Pass --global")
	assert.NotContains(t, err.Error(), "git origin remote")

	// A non-global project keeps the git remote guidance.
	_, err = GetProjectID(&HubContext{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no git origin remote found")
}

// TestRequireHubClient_ProjectFlagPrecedence covers the conversation and
// notifications path: with --global (or -g <dir>) the settings project ID
// comes from that project, not from SCION_PROJECT_ID in the agent
// container's environment; without a flag the environment still wins
// (ptone/scion#3123).
func TestRequireHubClient_ProjectFlagPrecedence(t *testing.T) {
	const (
		envProjectID  = "env-project-id"
		globalLocalID = "global-local-id"
	)
	cases := []struct {
		name   string
		flag   string
		wantID string
	}{
		{name: "--global beats env", flag: "global", wantID: globalLocalID},
		{name: "no flag, env wins", flag: "", wantID: envProjectID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			globalDir := filepath.Join(tmpHome, ".scion")
			require.NoError(t, os.MkdirAll(globalDir, 0755))
			settings := "project_id: " + globalLocalID + "\nhub:\n  enabled: true\n  endpoint: https://hub.invalid\n"
			require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settings), 0644))

			t.Setenv("HOME", tmpHome)
			setOrUnsetTestEnv(t, "SCION_HUB_ENDPOINT", "https://hub.invalid")
			setOrUnsetTestEnv(t, "SCION_HUB_URL", "")
			setOrUnsetTestEnv(t, "SCION_HUB_PROJECT_ID", "")
			setOrUnsetTestEnv(t, "SCION_PROJECT_ID", envProjectID)
			setOrUnsetTestEnv(t, "SCION_PROJECT", "env-project")
			setOrUnsetTestEnv(t, "SCION_DEV_TOKEN", "test-dev-token")
			setOrUnsetTestEnv(t, "SCION_AUTH_TOKEN", "")
			t.Chdir(tmpHome)
			setProjectFlagForTest(t, tc.flag)

			got, _, err := requireHubClient()
			require.NoError(t, err)
			id, err := resolveProjectID(got, "")
			require.NoError(t, err)
			assert.Equal(t, tc.wantID, id)
		})
	}
}

// setupFlagPrecedenceHome writes ~/.scion/settings.yaml (with project_id
// localID when set) pointing at endpoint, makes HOME the cwd, and sets an
// agent container environment with SCION_PROJECT_ID envID.
func setupFlagPrecedenceHome(t *testing.T, endpoint, localID, envID string) {
	t.Helper()
	tmpHome := t.TempDir()
	globalDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0755))
	settings := fmt.Sprintf("hub:\n  enabled: true\n  endpoint: %s\n", endpoint)
	if localID != "" {
		settings = "project_id: " + localID + "\n" + settings
	}
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settings), 0644))

	t.Setenv("HOME", tmpHome)
	setOrUnsetTestEnv(t, "SCION_HUB_ENDPOINT", endpoint)
	setOrUnsetTestEnv(t, "SCION_HUB_URL", "")
	setOrUnsetTestEnv(t, "SCION_HUB_PROJECT_ID", "")
	setOrUnsetTestEnv(t, "SCION_PROJECT_ID", envID)
	setOrUnsetTestEnv(t, "SCION_PROJECT", "env-project")
	setOrUnsetTestEnv(t, "SCION_DEV_TOKEN", "test-dev-token")
	setOrUnsetTestEnv(t, "SCION_AUTH_TOKEN", "")
	t.Chdir(tmpHome)
}

// TestRequireHub_ClearedPathKeepsEnvProject covers a
// cross-project message send: --project names another project, but the
// caller clears the path to resolve the sender's own project. An empty
// path is not an explicit target, so SCION_PROJECT_ID wins and the hub
// Global project is never looked up.
func TestRequireHub_ClearedPathKeepsEnvProject(t *testing.T) {
	const envProjectID = "env-project-id"
	for _, hubHasGlobal := range []bool{true, false} {
		t.Run(fmt.Sprintf("hub Global %v", hubHasGlobal), func(t *testing.T) {
			globalLookups := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/healthz":
					_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
				case "/api/v1/projects":
					var projects []hubclient.Project
					if r.URL.Query().Get("slug") == "global" {
						globalLookups++
						if hubHasGlobal {
							projects = append(projects, hubclient.Project{ID: "hub-global", Name: "Global", Slug: "global"})
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": projects, "totalCount": len(projects)})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			setupFlagPrecedenceHome(t, server.URL, "", envProjectID)
			setProjectFlagForTest(t, "other-project")

			hubCtx, err := requireHub("")
			require.NoError(t, err)
			require.NotNil(t, hubCtx)
			assert.Equal(t, envProjectID, hubCtx.ProjectID)
			assert.Zero(t, globalLookups, "no Global project lookup expected")
		})
	}
}

// TestTemplateSyncHubContext covers template sync after hub link: the
// context targets the just-linked project, and with --global the settings
// keep the global project's own ID over SCION_PROJECT_ID.
func TestTemplateSyncHubContext(t *testing.T) {
	const (
		envProjectID  = "env-project-id"
		globalLocalID = "global-local-id"
		linkedID      = "linked-project-id"
	)
	setupFlagPrecedenceHome(t, "https://hub.invalid", globalLocalID, envProjectID)
	setProjectFlagForTest(t, "global")

	globalDir, err := config.GetResolvedProjectDir("global")
	require.NoError(t, err)

	hubCtx, err := templateSyncHubContext(globalDir, "https://hub.invalid", linkedID, true)
	require.NoError(t, err)
	require.NotNil(t, hubCtx.Client)
	assert.Equal(t, linkedID, hubCtx.ProjectID)
	assert.Equal(t, globalDir, hubCtx.ProjectPath)
	require.NotNil(t, hubCtx.Settings)
	assert.Equal(t, globalLocalID, hubCtx.Settings.ProjectID)
	assert.True(t, hubCtx.IsGlobal, "the global project path must be reported as global")

	id, err := GetProjectID(hubCtx)
	require.NoError(t, err)
	assert.Equal(t, linkedID, id)
}

// TestTemplateSyncHubContext_NonGlobalProject pins IsGlobal to false when
// template sync targets a regular project directory.
func TestTemplateSyncHubContext_NonGlobalProject(t *testing.T) {
	const linkedID = "linked-project-id"
	setupFlagPrecedenceHome(t, "https://hub.invalid", "", "")

	projectDir := filepath.Join(t.TempDir(), "proj", ".scion")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "settings.yaml"),
		[]byte("hub:\n  enabled: true\n  endpoint: https://hub.invalid\n"), 0644))
	resolvedDir, err := filepath.EvalSymlinks(projectDir)
	require.NoError(t, err)

	hubCtx, err := templateSyncHubContext(resolvedDir, "https://hub.invalid", linkedID, false)
	require.NoError(t, err)
	assert.False(t, hubCtx.IsGlobal, "a regular project path must not be reported as global")
	assert.Equal(t, linkedID, hubCtx.ProjectID)
}

// TestTemplateSyncHubContext_SymlinkedGlobalDir pins IsGlobal to the
// caller's value when ~/.scion is a symlink. hub link resolves the path
// once and gets isGlobal=true; template sync must keep that value rather
// than re-resolving the path, which follows the symlink and reports false.
func TestTemplateSyncHubContext_SymlinkedGlobalDir(t *testing.T) {
	const linkedID = "linked-project-id"
	setupFlagPrecedenceHome(t, "https://hub.invalid", "global-local-id", "")
	home := os.Getenv("HOME")
	realDir := filepath.Join(t.TempDir(), "real-scion")
	require.NoError(t, os.Rename(filepath.Join(home, ".scion"), realDir))
	require.NoError(t, os.Symlink(realDir, filepath.Join(home, ".scion")))

	resolvedPath, isGlobal, err := config.ResolveProjectPath("global")
	require.NoError(t, err)
	require.True(t, isGlobal, "hub link resolves the global dir as global")

	hubCtx, err := templateSyncHubContext(resolvedPath, "https://hub.invalid", linkedID, isGlobal)
	require.NoError(t, err)
	assert.True(t, hubCtx.IsGlobal, "template sync keeps the caller's isGlobal")
	assert.Equal(t, resolvedPath, hubCtx.ProjectPath)
	assert.Equal(t, linkedID, hubCtx.ProjectID)
}

// TestGetProjectID_NoGitRemoteNonGlobal pins the error for a non-global
// project with no project ID and no git origin remote: it points at
// 'scion hub link' and, with local-only mode removed, no longer suggests
// --no-hub.
func TestGetProjectID_NoGitRemoteNonGlobal(t *testing.T) {
	t.Chdir(t.TempDir()) // not a git repository: no origin remote
	hubCtx := &HubContext{Settings: &config.Settings{}, IsGlobal: false}

	for name, get := range map[string]func(*HubContext) (string, error){
		"GetProjectID":        GetProjectID,
		"getProjectIDForKeys": getProjectIDForKeys,
	} {
		t.Run(name, func(t *testing.T) {
			id, err := get(hubCtx)
			require.Error(t, err)
			assert.Empty(t, id)
			assert.Contains(t, err.Error(), "no git origin remote found for this project")
			assert.Contains(t, err.Error(), "Run 'scion hub link' to link this project with the Hub")
			assert.NotContains(t, err.Error(), "--no-hub")
			assert.NotContains(t, err.Error(), "local-only")
		})
	}
}

// TestLoadHubClient_ProjectFlagPrecedence drives "project messaging get",
// a loadHubClient caller that reads the project ID from the returned
// settings. With --global or --project <dir>, the request goes to that
// project's own ID, not SCION_PROJECT_ID from the environment; without a
// flag the environment still wins (ptone/scion#3251).
//
// The --project <dir> case sets the root --project state that loadHubClient
// reads, as hub secret, hub env and the service account commands see it; it
// is not a "project messaging --project" invocation, whose own --project
// flag names a hub project ID or slug instead.
func TestLoadHubClient_ProjectFlagPrecedence(t *testing.T) {
	const (
		envProjectID  = "env-project-id"
		globalLocalID = "global-local-id"
		dirLocalID    = "dir-local-id"
	)
	cases := []struct {
		name string
		// flag is the --project value; "dir" stands for a project
		// directory created by the test.
		flag   string
		wantID string
	}{
		{name: "--global beats env", flag: "global", wantID: globalLocalID},
		// Root --project state (hub secret, hub env, service accounts),
		// not "project messaging --project".
		{name: "--project dir beats env", flag: "dir", wantID: dirLocalID},
		{name: "no flag, env wins", flag: "", wantID: envProjectID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Every messaging-policy request is recorded, so an extra
			// request cannot hide behind the one asserted on.
			var (
				mu          sync.Mutex
				policyPaths []string
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/messaging-policy") {
					mu.Lock()
					policyPaths = append(policyPaths, r.URL.Path)
					mu.Unlock()
				}
				_ = json.NewEncoder(w).Encode(hubclient.ProjectMessagingPolicy{CrossProjectInbound: "none"})
			}))
			defer server.Close()

			setupFlagPrecedenceHome(t, server.URL, globalLocalID, envProjectID)

			flag := tc.flag
			if flag == "dir" {
				projectDir := filepath.Join(t.TempDir(), "proj")
				scionDir := filepath.Join(projectDir, ".scion")
				require.NoError(t, os.MkdirAll(scionDir, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(scionDir, "settings.yaml"),
					[]byte("project_id: "+dirLocalID+"\n"), 0644))
				flag = projectDir
			}
			setProjectFlagForTest(t, flag)

			origJSON, origProject := outputJSONFlag, projectMessagingProject
			t.Cleanup(func() { outputJSONFlag, projectMessagingProject = origJSON, origProject })
			outputJSONFlag, projectMessagingProject = true, ""

			// RunE is called directly, so give the command the context
			// cobra's Execute would set.
			origCtx := projectMessagingGetCmd.Context()
			t.Cleanup(func() { projectMessagingGetCmd.SetContext(origCtx) })
			projectMessagingGetCmd.SetContext(context.Background())

			require.NoError(t, projectMessagingGetCmd.RunE(projectMessagingGetCmd, nil))
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, []string{"/api/v1/projects/" + tc.wantID + "/messaging-policy"}, policyPaths)
		})
	}
}

// TestContainerProjectIDPrecedence_WorkspaceFiles covers ptone/scion#8302 across
// cmd callers (requireHubClient + resolveProjectID for notifications/conversations,
// and requireHub + GetProjectID for message/start/schedule): when a checked-out
// workspace contains a stale .scion/project-id or .scion/settings.yaml
// hub.project_id, implicit Hub CLI commands inside an agent container resolve
// SCION_PROJECT_ID instead of the workspace file, while explicit --project and
// --global flags still override SCION_PROJECT_ID.
func TestContainerProjectIDPrecedence_WorkspaceFiles(t *testing.T) {
	const (
		envProjectID   = "container-project-id"
		staleFileID    = "stale-workspace-project-id"
		staleHubFileID = "stale-workspace-hub-project-id"
		globalLocalID  = "global-local-project-id"
		explicitSlugID = "explicit-hub-project-id"
	)

	fixtures := []struct {
		name            string
		projectYAML     string
		fileID          string
		wantDirExplicit string
	}{
		{
			name:            "workspace .scion/project-id only",
			fileID:          staleFileID,
			wantDirExplicit: staleFileID,
		},
		{
			name:            "workspace v1 hub.project_id",
			projectYAML:     "schema_version: \"1\"\nhub:\n  project_id: " + staleHubFileID + "\n",
			wantDirExplicit: staleHubFileID,
		},
		{
			name:            "workspace .scion/project-id and v1 hub.project_id",
			projectYAML:     "schema_version: \"1\"\nhub:\n  project_id: " + staleHubFileID + "\n",
			fileID:          staleFileID,
			wantDirExplicit: staleHubFileID,
		},
	}

	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/healthz":
					_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
				case "/api/v1/projects":
					var projects []hubclient.Project
					if r.URL.Query().Get("slug") == "other-project" {
						projects = append(projects, hubclient.Project{ID: explicitSlugID, Name: "Other", Slug: "other-project"})
					}
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"projects": projects, "totalCount": len(projects)})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			setupFlagPrecedenceHome(t, server.URL, globalLocalID, envProjectID)
			setOrUnsetTestEnv(t, "SCION_AGENT_ID", "agent-uuid-1")
			setOrUnsetTestEnv(t, "SCION_HOST_UID", "1000")
			setOrUnsetTestEnv(t, "SCION_CLI_MODE", "agent")

			workspaceDir := filepath.Join(t.TempDir(), "checked-out-repo")
			dotScion := filepath.Join(workspaceDir, ".scion")
			require.NoError(t, os.MkdirAll(dotScion, 0o755))
			if fx.projectYAML != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dotScion, "settings.yaml"), []byte(fx.projectYAML), 0o644))
			}
			if fx.fileID != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dotScion, "project-id"), []byte(fx.fileID+"\n"), 0o644))
			}
			t.Chdir(workspaceDir)

			// 1. Implicit project (no --project / --global): SCION_PROJECT_ID wins on both CLI paths.
			setProjectFlagForTest(t, "")
			settings, _, err := requireHubClient()
			require.NoError(t, err)
			gotClientID, err := resolveProjectID(settings, "")
			require.NoError(t, err)
			assert.Equal(t, envProjectID, gotClientID, "requireHubClient/resolveProjectID must resolve SCION_PROJECT_ID")

			hubCtx, err := requireHub("")
			require.NoError(t, err)
			gotHubID, err := GetProjectID(hubCtx)
			require.NoError(t, err)
			assert.Equal(t, envProjectID, gotHubID, "requireHub/GetProjectID must resolve SCION_PROJECT_ID")

			_, gotSAID, err := resolveLinkedProjectForSA()
			require.NoError(t, err)
			assert.Equal(t, envProjectID, gotSAID, "resolveLinkedProjectForSA must resolve SCION_PROJECT_ID")

			// 2. Explicit --project <workspaceDir>: workspace files win over SCION_PROJECT_ID.
			setProjectFlagForTest(t, workspaceDir)
			dirSettings, _, err := requireHubClient()
			require.NoError(t, err)
			gotDirClientID, err := resolveProjectID(dirSettings, "")
			require.NoError(t, err)
			assert.Equal(t, fx.wantDirExplicit, gotDirClientID)

			dirHubCtx, err := requireHub(workspaceDir)
			require.NoError(t, err)
			gotDirHubID, err := GetProjectID(dirHubCtx)
			require.NoError(t, err)
			assert.Equal(t, fx.wantDirExplicit, gotDirHubID)

			// 3. Explicit --global: global project wins over SCION_PROJECT_ID.
			setProjectFlagForTest(t, "global")
			globalSettings, _, err := requireHubClient()
			require.NoError(t, err)
			gotGlobalClientID, err := resolveProjectID(globalSettings, "")
			require.NoError(t, err)
			assert.Equal(t, globalLocalID, gotGlobalClientID)

			// 4. Explicit --project <hub-slug>: hub reference wins over SCION_PROJECT_ID.
			setProjectFlagForTest(t, "other-project")
			slugHubCtx, err := requireHub("other-project")
			require.NoError(t, err)
			gotSlugID, err := GetProjectID(slugHubCtx)
			require.NoError(t, err)
			assert.Equal(t, explicitSlugID, gotSlugID)
		})
	}
}
