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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// Tests for design §10 (ptone/scion#1713): 'scion --global templates
// delete' and 'scion --global templates clone' with a hub endpoint and a hub token
// holding only the template selectors (no project:read) reach the template
// API from a fresh HOME without reading any project. Project scope keeps
// its project lookup.
//
// The hub is the current hub of the CLI context (tuHubSettings): both
// commands define their own boolean --hub ("only search Hub"), which
// shadows the root --hub <url>, and SCION_HUB_ENDPOINT would make the run
// an agent hub context, which skips the project checks.

// runTemplatesRoot runs 'scion <args>' through the root command, then
// resets the templates delete/clone flags and the root flags it may have
// set.
func runTemplatesRoot(t *testing.T, args ...string) error {
	t.Helper()
	restoreAllSilenceUsage(t)
	resetFlags := func(fs *pflag.FlagSet, names ...string) {
		for _, name := range names {
			if f := fs.Lookup(name); f != nil {
				require.NoError(t, f.Value.Set(f.DefValue))
				f.Changed = false
			}
		}
	}
	reset := func() {
		resetFlags(templatesDeleteCmd.Flags(), "local", "hub-only", "scope")
		if alias := resolveCommandPath(rootCmd, "template.delete"); alias != nil {
			resetFlags(alias.Flags(), "local", "hub-only", "scope")
		}
		resetFlags(templatesSyncCmd.Flags(), "name", "all", "scope")
		resetFlags(templatesPushCmd.Flags(), "name", "all", "scope")
		if alias := resolveCommandPath(rootCmd, "template.sync"); alias != nil {
			resetFlags(alias.Flags(), "name", "all", "scope")
		}
		if alias := resolveCommandPath(rootCmd, "template.push"); alias != nil {
			resetFlags(alias.Flags(), "name", "all", "scope")
		}
		resetFlags(templatesListCmd.Flags(), "local", "limit", "all")
		if alias := resolveCommandPath(rootCmd, "template.list"); alias != nil {
			resetFlags(alias.Flags(), "local", "limit", "all")
		}
		resetFlags(templatesShowCmd.Flags(), "local", "hub-only")
		if alias := resolveCommandPath(rootCmd, "template.show"); alias != nil {
			resetFlags(alias.Flags(), "local", "hub-only")
		}
		resetFlags(templatesPullCmd.Flags(), "to")
		if alias := resolveCommandPath(rootCmd, "template.pull"); alias != nil {
			resetFlags(alias.Flags(), "to")
		}
		resetFlags(templatesCloneCmd.Flags(), "local", "hub-only")
		if alias := resolveCommandPath(rootCmd, "template.clone"); alias != nil {
			resetFlags(alias.Flags(), "local", "hub-only")
		}
		resetFlags(rootCmd.PersistentFlags(), "global", "hub", "project", "yes", "non-interactive")
		rootCmd.SetArgs(nil)
		rootCmd.SetErr(nil)
	}
	reset()
	t.Cleanup(reset)
	rootCmd.SetErr(&strings.Builder{})
	rootCmd.SetArgs(args)
	var err error
	_ = captureStdout(t, func() { err = rootCmd.Execute() })
	return err
}

// tuHubSettings selects the hub endpoint as the current hub in the CLI
// context (~/.scion/context.yaml), as 'scion hub add' plus 'scion use' do.
func tuHubSettings(t *testing.T, endpoint string) {
	t.Helper()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(home, config.DotScion, "context.yaml"),
		[]byte("version: 1\ncurrent_hub: ci\nhubs:\n  ci:\n    endpoint: "+endpoint+"\n"), 0o600))
}

func TestTemplatesDelete_GlobalWithHubTokenSkipsProject(t *testing.T) {
	hub, srv := newTUHub(t)
	tuSetup(t)
	tuHubSettings(t, srv.URL)
	err := runTemplatesRoot(t, "--yes", "--non-interactive",
		"--global", "templates", "delete", "base")
	requests, _, projectHits := hub.snapshot()
	require.NoError(t, err, "requests: %v", requests)
	assert.Empty(t, projectHits, "a --global delete must not read any project")
	hub.mu.Lock()
	defer hub.mu.Unlock()
	assert.Equal(t, []string{tuGlobalTemplateID}, hub.deleted)
}

func TestTemplatesClone_GlobalWithHubTokenSkipsProject(t *testing.T) {
	hub, srv := newTUHub(t)
	tuSetup(t)
	tuHubSettings(t, srv.URL)
	err := runTemplatesRoot(t, "--yes", "--non-interactive",
		"--global", "templates", "clone", "base", "base-copy")
	requests, _, projectHits := hub.snapshot()
	require.NoError(t, err, "requests: %v", requests)
	assert.Empty(t, projectHits, "a --global clone must not read any project")
	hub.mu.Lock()
	defer hub.mu.Unlock()
	assert.Equal(t, []string{tuGlobalTemplateID}, hub.downloaded)
	home, _ := os.UserHomeDir()
	assert.DirExists(t, filepath.Join(home, config.DotScion, "templates", "base-copy"))
}

// TestTemplatesDelete_ProjectScopeStillLinksProject: without --global,
// delete keeps the project link and admission flow: a project the token
// cannot read stops it before any delete, and a readable linked project is
// looked up and its template deleted.
func TestTemplatesDelete_ProjectScopeStillLinksProject(t *testing.T) {
	t.Run("unreadable project fails before delete", func(t *testing.T) {
		hub, srv := newTUHub(t)
		cwd := tuSetup(t)
		writeTUProjectSettings(t, cwd, "unreadable-project-id")
		tuHubSettings(t, srv.URL)
		err := runTemplatesRoot(t, "--yes", "--non-interactive",
			"templates", "delete", "base")
		require.Error(t, err)
		_, _, projectHits := hub.snapshot()
		assert.NotEmpty(t, projectHits)
		hub.mu.Lock()
		defer hub.mu.Unlock()
		assert.Empty(t, hub.deleted)
	})

	t.Run("linked project is looked up", func(t *testing.T) {
		hub, srv := newTUHub(t)
		cwd := tuSetup(t)
		writeTUProjectSettings(t, cwd, tuProjectID)
		tuHubSettings(t, srv.URL)
		err := runTemplatesRoot(t, "--yes", "--non-interactive",
			"templates", "delete", "base")
		requests, _, projectHits := hub.snapshot()
		require.NoError(t, err, "requests: %v", requests)
		assert.Contains(t, projectHits, "GET /api/v1/projects/"+tuProjectID)
		hub.mu.Lock()
		defer hub.mu.Unlock()
		// Without --global or --scope, delete defaults to project scope so only
		// the project template is deleted (ptone/scion#8318).
		assert.Equal(t, []string{"tmpl-project-1"}, hub.deleted)
	})
}

// TestTemplatesGlobal_InGitCheckoutSkipsProject runs --global delete and
// clone from a git checkout with a remote, where a project lookup by git
// remote is possible. A --global delete searches the global scope only and
// makes no project request at all; clone, whose source search covers all
// scopes, makes no project-by-ID request.
func TestTemplatesGlobal_InGitCheckoutSkipsProject(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		hub, srv := newTUHub(t)
		cwd := tuSetup(t)
		pfGitInit(t, cwd, "https://github.com/acme/repo.git")
		tuHubSettings(t, srv.URL)
		err := runTemplatesRoot(t, "--yes", "--non-interactive", "--global", "templates", "delete", "base")
		requests, _, projectHits := hub.snapshot()
		require.NoError(t, err, "requests: %v", requests)
		assert.Empty(t, projectHits, "a --global delete must not read any project")
		hub.mu.Lock()
		defer hub.mu.Unlock()
		assert.Equal(t, []string{tuGlobalTemplateID}, hub.deleted)
	})

	t.Run("clone", func(t *testing.T) {
		hub, srv := newTUHub(t)
		cwd := tuSetup(t)
		pfGitInit(t, cwd, "https://github.com/acme/repo.git")
		tuHubSettings(t, srv.URL)
		err := runTemplatesRoot(t, "--yes", "--non-interactive", "--global", "templates", "clone", "base", "base-copy")
		requests, _, projectHits := hub.snapshot()
		require.NoError(t, err, "requests: %v", requests)
		for _, hit := range projectHits {
			assert.NotRegexp(t, `^GET /api/v1/projects/[^?]`, hit, "a --global clone must not read a project by ID")
		}
		hub.mu.Lock()
		defer hub.mu.Unlock()
		assert.Equal(t, []string{tuGlobalTemplateID}, hub.downloaded)
	})
}

// TestTemplatesHubFlag_DoesNotShadowRootHub covers ptone/scion#8001: the
// local Hub-only search flag on templates show/delete/clone (and their
// singular template aliases) is --hub-only, so root --hub <url> is parsed
// as the Hub endpoint instead of being shadowed as a boolean flag.
func TestTemplatesHubFlag_DoesNotShadowRootHub(t *testing.T) {
	for _, rootVerb := range []string{"templates", "template"} {
		t.Run(rootVerb+"/show", func(t *testing.T) {
			hub, srv := newTUHub(t)
			tuSetup(t)
			// Create a same-named local global template so --hub-only is
			// exercised to disambiguate non-interactively.
			home, _ := os.UserHomeDir()
			createTestTemplate(t, home, "base")

			err := runTemplatesRoot(t, "--hub", srv.URL, "--global", "--non-interactive",
				rootVerb, "show", "base", "--hub-only")
			requests, _, projectHits := hub.snapshot()
			require.NoError(t, err, "requests: %v", requests)
			assert.Empty(t, projectHits)
			assert.Contains(t, requests, "GET /api/v1/templates")
		})

		t.Run(rootVerb+"/delete", func(t *testing.T) {
			hub, srv := newTUHub(t)
			tuSetup(t)
			home, _ := os.UserHomeDir()
			createTestTemplate(t, home, "base")

			err := runTemplatesRoot(t, "--hub", srv.URL, "--global", "--yes", "--non-interactive",
				rootVerb, "delete", "base", "--hub-only")
			requests, _, projectHits := hub.snapshot()
			require.NoError(t, err, "requests: %v", requests)
			assert.Empty(t, projectHits)
			hub.mu.Lock()
			defer hub.mu.Unlock()
			assert.Equal(t, []string{tuGlobalTemplateID}, hub.deleted)
		})

		t.Run(rootVerb+"/clone", func(t *testing.T) {
			hub, srv := newTUHub(t)
			tuSetup(t)
			home, _ := os.UserHomeDir()
			createTestTemplate(t, home, "base")

			err := runTemplatesRoot(t, "--hub", srv.URL, "--global", "--yes", "--non-interactive",
				rootVerb, "clone", "base", "base-copy", "--hub-only")
			requests, _, projectHits := hub.snapshot()
			require.NoError(t, err, "requests: %v", requests)
			assert.Empty(t, projectHits)
			hub.mu.Lock()
			defer hub.mu.Unlock()
			assert.Equal(t, []string{tuGlobalTemplateID}, hub.downloaded)
		})
	}
}

// TestTemplatesReadCommands_GlobalWithHubTokenSkipsProject covers
// ptone/scion#8001: templates list, show, pull, and status under --global
// pass SkipProjectLink and make no /api/v1/projects requests, even inside a
// git checkout with a remote.
func TestTemplatesReadCommands_GlobalWithHubTokenSkipsProject(t *testing.T) {
	cases := []struct {
		name string
		args func(t *testing.T, url string) []string
	}{
		{
			name: "list",
			args: func(_ *testing.T, url string) []string {
				return []string{"--hub", url, "--global", "templates", "list"}
			},
		},
		{
			name: "show",
			args: func(_ *testing.T, url string) []string {
				return []string{"--hub", url, "--global", "--non-interactive", "templates", "show", "base"}
			},
		},
		{
			name: "pull",
			args: func(t *testing.T, url string) []string {
				dest := filepath.Join(t.TempDir(), "pulled-base")
				return []string{"--hub", url, "--global", "--non-interactive", "templates", "pull", "base", "--to", dest}
			},
		},
		{
			name: "status",
			args: func(_ *testing.T, url string) []string {
				return []string{"--hub", url, "--global", "templates", "status"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/clean_home", func(t *testing.T) {
			hub, srv := newTUHub(t)
			tuSetup(t)
			err := runTemplatesRoot(t, tc.args(t, srv.URL)...)
			requests, _, projectHits := hub.snapshot()
			require.NoError(t, err, "requests: %v", requests)
			assert.Empty(t, projectHits, "templates %s --global must not hit /api/v1/projects", tc.name)
		})

		t.Run(tc.name+"/git_checkout", func(t *testing.T) {
			hub, srv := newTUHub(t)
			cwd := tuSetup(t)
			pfGitInit(t, cwd, "https://github.com/acme/repo.git")
			err := runTemplatesRoot(t, tc.args(t, srv.URL)...)
			requests, _, projectHits := hub.snapshot()
			require.NoError(t, err, "requests: %v", requests)
			assert.Empty(t, projectHits, "templates %s --global in a git checkout must not hit /api/v1/projects", tc.name)
		})
	}
}

// TestTemplatesList_AgentModeSkipsUserScope covers ptone/scion#8001: in
// agent mode (SCION_AUTH_TOKEN without a caller user ID), 'scion templates
// list' must not issue a scope=user listing call or print a 401 warning.
func TestTemplatesList_AgentModeSkipsUserScope(t *testing.T) {
	var mu sync.Mutex
	var scopes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/templates":
			scope := r.URL.Query().Get("scope")
			mu.Lock()
			scopes = append(scopes, scope)
			mu.Unlock()
			if scope == "user" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "unauthorized", "message": "authentication required"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"templates": []map[string]string{
					{"id": "tmpl-1", "name": "base", "slug": "base", "scope": scope, "status": "active"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "not_found", "message": "not found"}})
		}
	}))
	t.Cleanup(srv.Close)

	tuSetup(t)
	require.NoError(t, os.Unsetenv("SCION_HUB_TOKEN"))
	t.Setenv("SCION_AUTH_TOKEN", "agent-jwt-token")
	t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
	t.Setenv("SCION_AGENT_NAME", "dev-agent")
	t.Setenv("SCION_PROJECT_ID", "proj-1")

	var err error
	stderr := captureStderr(t, func() {
		err = runTemplatesRoot(t, "templates", "list")
	})
	require.NoError(t, err)

	mu.Lock()
	gotScopes := append([]string(nil), scopes...)
	mu.Unlock()
	assert.Contains(t, gotScopes, "global")
	assert.Contains(t, gotScopes, "project")
	assert.NotContains(t, gotScopes, "user", "agent mode must not query scope=user templates")
	assert.NotContains(t, stderr, "Warning: could not list user templates", "no spurious 401 warning on stderr")
}
