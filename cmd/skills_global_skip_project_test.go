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
	"strings"
	"sync"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for ptone/scion#8001: skills read/admin commands (list, show,
// versions, resolve, deprecate, delete) under --global (and skills list
// --scope global) pass SkipProjectLink so a catalog-scoped hub UAT without
// project:read reaches the skill API without hitting /api/v1/projects.

type skillsGlobalHub struct {
	mu          sync.Mutex
	requests    []string
	projectHits []string
}

func (h *skillsGlobalHub) snapshot() (requests, projectHits []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.requests...), append([]string(nil), h.projectHits...)
}

func newSkillsGlobalHub(t *testing.T) (*skillsGlobalHub, *httptest.Server) {
	t.Helper()
	h := &skillsGlobalHub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.requests = append(h.requests, r.Method+" "+r.URL.RequestURI())
		if strings.HasPrefix(r.URL.Path, "/api/v1/projects") {
			h.projectHits = append(h.projectHits, r.Method+" "+r.URL.RequestURI())
		}
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case strings.HasPrefix(path, "/api/v1/projects"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "not_found", "message": "project not found"}})
		case r.Method == http.MethodGet && path == "/api/v1/skills":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skills": []map[string]any{
					{"id": "skill-1", "name": "lint", "scope": "global", "status": "active"},
				},
			})
		case r.Method == http.MethodGet && path == "/api/v1/skills/skill-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "skill-1", "name": "lint", "scope": "global", "status": "active",
			})
		case r.Method == http.MethodGet && path == "/api/v1/skills/skill-1/versions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"id": "ver-1", "skillId": "skill-1", "version": "1.0.0", "status": "published", "contentHash": "sha256:abc"},
				},
			})
		case r.Method == http.MethodPost && path == "/api/v1/skills/resolve":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resolved": []map[string]any{
					{"uri": "scion://skills/lint@1.0.0", "name": "lint", "resolvedVersion": "1.0.0", "contentHash": "sha256:abc"},
				},
			})
		case r.Method == http.MethodPost && path == "/api/v1/skills/skill-1/versions/ver-1/deprecate":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "ver-1", "skillId": "skill-1", "version": "1.0.0", "status": "deprecated",
			})
		case r.Method == http.MethodDelete && path == "/api/v1/skills/skill-1":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "not_found", "message": "not found"}})
		}
	}))
	t.Cleanup(srv.Close)
	return h, srv
}

func runSkillsRoot(t *testing.T, args ...string) error {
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
		resetFlags(skillsListCmd.Flags(), "scope", "search", "tags")
		resetFlags(skillsDeprecateCmd.Flags(), "version", "message", "replacement")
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

func TestSkillsCommands_GlobalWithHubTokenSkipsProject(t *testing.T) {
	cases := []struct {
		name      string
		inProject bool
		args      func(url string) []string
	}{
		{
			name: "list --global",
			args: func(url string) []string {
				return []string{"--hub", url, "--global", "skills", "list"}
			},
		},
		{
			name:      "list --scope global inside unreadable project",
			inProject: true,
			args: func(url string) []string {
				return []string{"--hub", url, "skills", "list", "--scope", "global"}
			},
		},
		{
			name: "show --global",
			args: func(url string) []string {
				return []string{"--hub", url, "--global", "skills", "show", "skill-1"}
			},
		},
		{
			name: "versions --global",
			args: func(url string) []string {
				return []string{"--hub", url, "--global", "skills", "versions", "skill-1"}
			},
		},
		{
			name: "resolve --global",
			args: func(url string) []string {
				return []string{"--hub", url, "--global", "skills", "resolve", "scion://skills/lint@1.0.0"}
			},
		},
		{
			name: "deprecate --global",
			args: func(url string) []string {
				return []string{"--hub", url, "--global", "skills", "deprecate", "skill-1", "--version", "1.0.0", "--message", "use v2"}
			},
		},
		{
			name: "delete --global",
			args: func(url string) []string {
				return []string{"--hub", url, "--global", "skills", "delete", "skill-1"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub, srv := newSkillsGlobalHub(t)
			cwd := tuSetup(t)
			if tc.inProject {
				writeTUProjectSettings(t, cwd, "unreadable-project-id")
			}
			err := runSkillsRoot(t, tc.args(srv.URL)...)
			requests, projectHits := hub.snapshot()
			require.NoError(t, err, "requests: %v", requests)
			assert.Empty(t, projectHits, "skills command under --global must not hit /api/v1/projects")
		})
	}
}
