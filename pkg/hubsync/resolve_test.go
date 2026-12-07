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

package hubsync

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsHubProjectRef(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected bool
	}{
		{name: "empty string", input: "", expected: false},
		{name: "global keyword", input: "global", expected: false},
		{name: "home keyword", input: "home", expected: false},
		{name: "absolute path", input: "/tmp/project/.scion", expected: false},
		{name: "relative path dot", input: "./project", expected: false},
		{name: "relative path dotdot", input: "../project", expected: false},

		// Git URLs → hub references
		{name: "https git URL", input: "https://github.com/org/repo.git", expected: true},
		{name: "ssh git URL", input: "git@github.com:org/repo.git", expected: true},
		{name: "http git URL", input: "http://github.com/org/repo.git", expected: true},

		// Slug-like values (no matching local dir) → hub references
		{name: "simple slug", input: "my-project", expected: true},
		{name: "slug with numbers", input: "scion-agent-42", expected: true},
		{name: "UUID", input: "550e8400-e29b-41d4-a716-446655440000", expected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsHubProjectRef(tt.input)
			assert.Equal(t, tt.expected, result, "IsHubProjectRef(%q)", tt.input)
		})
	}
}

func TestIsHubProjectRef_LocalDirExists(t *testing.T) {
	// Create a temporary directory that matches a slug-like name
	tmpDir := t.TempDir()
	dirName := "my-local-project"
	localDir := filepath.Join(tmpDir, dirName)
	require.NoError(t, os.MkdirAll(localDir, 0755))

	// Change to the parent directory so the relative path resolves
	origDir, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origDir) })
	require.NoError(t, os.Chdir(tmpDir))

	// The slug-like name should resolve as a local path since the dir exists
	assert.False(t, IsHubProjectRef(dirName), "should be false when local directory exists")
}

func TestIsHubProjectRef_LocalScionDirExists(t *testing.T) {
	// Create a temporary directory with a .scion subdirectory
	tmpDir := t.TempDir()
	dirName := "my-project"
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, dirName, ".scion"), 0755))

	origDir, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origDir) })
	require.NoError(t, os.Chdir(tmpDir))

	assert.False(t, IsHubProjectRef(dirName), "should be false when .scion subdirectory exists")
}

func TestIsHubProjectRef_PathSeparator(t *testing.T) {
	// Paths with separators (even without leading ./ or /) are filesystem paths
	assert.False(t, IsHubProjectRef("path/to/project"))
}

func TestResolveProjectOnHub_ByUUID(t *testing.T) {
	projectID := "550e8400-e29b-41d4-a716-446655440000"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects/"+projectID {
			_ = json.NewEncoder(w).Encode(hubclient.Project{
				ID:   projectID,
				Name: "Test Project",
				Slug: "test-project",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	project, err := resolveProjectOnHub(context.Background(), client, projectID)
	require.NoError(t, err)
	assert.Equal(t, projectID, project.ID)
	assert.Equal(t, "Test Project", project.Name)
}

func TestResolveProjectOnHub_BySlug(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			slug := r.URL.Query().Get("slug")
			if slug == "my-project" {
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"projects": []hubclient.Project{
						{ID: "abc-123", Name: "My Project", Slug: "my-project"},
					},
					"totalCount": 1,
				})
				return
			}
			// Empty for name fallback
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"projects":   []hubclient.Project{},
				"totalCount": 0,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	project, err := resolveProjectOnHub(context.Background(), client, "my-project")
	require.NoError(t, err)
	assert.Equal(t, "abc-123", project.ID)
	assert.Equal(t, "my-project", project.Slug)
}

func TestResolveProjectOnHub_ByName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			name := r.URL.Query().Get("name")
			slug := r.URL.Query().Get("slug")
			if slug != "" {
				// Slug query returns nothing
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"projects":   []hubclient.Project{},
					"totalCount": 0,
				})
				return
			}
			if name == "My Project" {
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"projects": []hubclient.Project{
						{ID: "abc-456", Name: "My Project", Slug: "my-project"},
					},
					"totalCount": 1,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"projects":   []hubclient.Project{},
				"totalCount": 0,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	project, err := resolveProjectOnHub(context.Background(), client, "My Project")
	require.NoError(t, err)
	assert.Equal(t, "abc-456", project.ID)
}

func TestResolveProjectOnHub_ByGitURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			gitRemote := r.URL.Query().Get("gitRemote")
			if gitRemote != "" {
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"projects": []hubclient.Project{
						{ID: "git-project-1", Name: "Git Project", Slug: "git-project"},
					},
					"totalCount": 1,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"projects":   []hubclient.Project{},
				"totalCount": 0,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	project, err := resolveProjectOnHub(context.Background(), client, "https://github.com/org/repo.git")
	require.NoError(t, err)
	assert.Equal(t, "git-project-1", project.ID)
}

func TestResolveProjectOnHub_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"projects":   []hubclient.Project{},
				"totalCount": 0,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	_, err = resolveProjectOnHub(context.Background(), client, "nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestResolveProjectOnHub_MultipleByName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			slug := r.URL.Query().Get("slug")
			if slug != "" {
				// No slug match
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"projects":   []hubclient.Project{},
					"totalCount": 0,
				})
				return
			}
			// Name returns multiple
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"projects": []hubclient.Project{
					{ID: "id-1", Name: "dupe", Slug: "dupe-1"},
					{ID: "id-2", Name: "dupe", Slug: "dupe-2"},
				},
				"totalCount": 2,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	_, err = resolveProjectOnHub(context.Background(), client, "dupe")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "multiple projects found")
}

func TestResolveHubProjectRef_IsGlobal(t *testing.T) {
	const (
		globalUUID      = "11111111-1111-1111-1111-111111111111"
		normalUUID      = "22222222-2222-2222-2222-222222222222"
		namedGlobalUUID = "33333333-3333-3333-3333-333333333333"
	)

	cases := []struct {
		name         string
		ref          string
		cwdInProject bool
		hubProjects  []hubclient.Project
		wantID       string
		wantGlobal   bool
	}{
		{
			name:         "normal slug from global fallback reports IsGlobal=false",
			ref:          "other-project",
			cwdInProject: false,
			hubProjects: []hubclient.Project{
				{ID: normalUUID, Name: "Other", Slug: "other-project"},
			},
			wantID:     normalUUID,
			wantGlobal: false,
		},
		{
			name:         "normal slug from local project fallback reports IsGlobal=false",
			ref:          "other-project",
			cwdInProject: true,
			hubProjects: []hubclient.Project{
				{ID: normalUUID, Name: "Other", Slug: "other-project"},
			},
			wantID:     normalUUID,
			wantGlobal: false,
		},
		{
			name:         "Global project by UUID from local project fallback reports IsGlobal=true",
			ref:          globalUUID,
			cwdInProject: true,
			hubProjects: []hubclient.Project{
				{ID: globalUUID, Name: "Global", Slug: "global"},
			},
			wantID:     globalUUID,
			wantGlobal: true,
		},
		{
			name:         "Global project by name with reserved slug reports IsGlobal=true",
			ref:          "Global",
			cwdInProject: true,
			hubProjects: []hubclient.Project{
				{ID: globalUUID, Name: "Global", Slug: "global"},
			},
			wantID:     globalUUID,
			wantGlobal: true,
		},
		{
			name:         "non-global project named Global from global fallback reports IsGlobal=false",
			ref:          "Global",
			cwdInProject: false,
			hubProjects: []hubclient.Project{
				{ID: namedGlobalUUID, Name: "Global", Slug: "global-team"},
			},
			wantID:     namedGlobalUUID,
			wantGlobal: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/healthz":
					_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
				case "/api/v1/projects":
					q := r.URL.Query()
					var matched []hubclient.Project
					for _, p := range tc.hubProjects {
						if slug := q.Get("slug"); slug != "" && p.Slug == slug {
							matched = append(matched, p)
						} else if name := q.Get("name"); name != "" && p.Name == name {
							matched = append(matched, p)
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]interface{}{
						"projects":   matched,
						"totalCount": len(matched),
					})
				default:
					for _, p := range tc.hubProjects {
						if r.URL.Path == "/api/v1/projects/"+p.ID {
							_ = json.NewEncoder(w).Encode(p)
							return
						}
					}
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			tmpHome := t.TempDir()
			globalDir := filepath.Join(tmpHome, ".scion")
			require.NoError(t, os.MkdirAll(globalDir, 0755))
			require.NoError(t, os.WriteFile(
				filepath.Join(globalDir, "settings.yaml"),
				[]byte("hub:\n  enabled: true\n  endpoint: "+server.URL+"\n"),
				0644,
			))

			localRoot := filepath.Join(t.TempDir(), "local-proj")
			localScion := filepath.Join(localRoot, ".scion")
			require.NoError(t, os.MkdirAll(localScion, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(localScion, "project-id"), []byte("local-id\n"), 0644))

			t.Setenv("HOME", tmpHome)
			setOrUnsetEnv(t, "SCION_HUB_ENDPOINT", server.URL)
			setOrUnsetEnv(t, "SCION_HUB_URL", "")
			setOrUnsetEnv(t, "SCION_HUB_PROJECT_ID", "")
			setOrUnsetEnv(t, "SCION_PROJECT_ID", "")
			setOrUnsetEnv(t, "SCION_PROJECT", "")
			setOrUnsetEnv(t, "SCION_DEV_TOKEN", "test-dev-token")
			setOrUnsetEnv(t, "SCION_AUTH_TOKEN", "")

			if tc.cwdInProject {
				t.Chdir(localRoot)
			} else {
				t.Chdir(tmpHome)
			}

			hubCtx, err := EnsureHubReady(tc.ref, EnsureHubReadyOptions{
				AutoConfirm:     true,
				ExplicitProject: true,
			})
			require.NoError(t, err)
			require.NotNil(t, hubCtx)
			assert.Equal(t, tc.wantID, hubCtx.ProjectID)
			assert.Equal(t, tc.wantGlobal, hubCtx.IsGlobal)
		})
	}
}

func TestProjectNotFoundError_RedactsGitURLCredentials(t *testing.T) {
	cases := []struct {
		name      string
		err       *ProjectNotFoundError
		want      string
		forbidden []string
	}{
		{
			name:      "user and password",
			err:       &ProjectNotFoundError{Ref: "https://user:s3cr3tpass@example.com/org/repo.git", GitURL: true},
			want:      "no project found for git URL 'https://user:xxxxx@example.com/org/repo.git'",
			forbidden: []string{"s3cr3tpass"},
		},
		{
			name:      "user-only token",
			err:       &ProjectNotFoundError{Ref: "https://ghp_secrettoken123@example.com/org/repo.git", GitURL: true},
			want:      "no project found for git URL 'https://xxxxx@example.com/org/repo.git'",
			forbidden: []string{"ghp_secrettoken123"},
		},
		{
			name:      "credential query parameter token",
			err:       &ProjectNotFoundError{Ref: "https://example.com/org/repo.git?token=qsecret99", GitURL: true},
			want:      "no project found for git URL 'https://example.com/org/repo.git?token=xxxxx'",
			forbidden: []string{"qsecret99"},
		},
		{
			name:      "credential query parameter access_token",
			err:       &ProjectNotFoundError{Ref: "https://example.com/org/repo.git?access_token=atok88&ref=main", GitURL: true},
			want:      "no project found for git URL 'https://example.com/org/repo.git?access_token=xxxxx&ref=main'",
			forbidden: []string{"atok88"},
		},
		{
			name: "clean git URL unchanged",
			err:  &ProjectNotFoundError{Ref: "https://example.com/org/repo.git", GitURL: true},
			want: "no project found for git URL 'https://example.com/org/repo.git'",
		},
		{
			name: "non-git ref unchanged",
			err:  &ProjectNotFoundError{Ref: "my-project", GitURL: false},
			want: "project 'my-project' not found on hub",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.err.Error()
			assert.Equal(t, tc.want, got)
			for _, secret := range tc.forbidden {
				assert.NotContains(t, got, secret)
			}
		})
	}
}

func TestResolveProjectOnHub_GitURLErrorsRedactCredentials(t *testing.T) {
	urls := []struct {
		name   string
		raw    string
		secret string
	}{
		{"user+pass", "https://alice:hunter2secret@example.com/org/repo.git", "hunter2secret"},
		{"user-only", "https://tok_only_secret@example.com/org/repo.git", "tok_only_secret"},
		{"query-token", "https://example.com/org/repo.git?token=query_secret_val", "query_secret_val"},
		{"query-access-token", "https://example.com/org/repo.git?access_token=access_secret_val", "access_secret_val"},
	}

	t.Run("not found", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects":   []hubclient.Project{},
				"totalCount": 0,
			})
		}))
		defer server.Close()

		client, err := hubclient.New(server.URL)
		require.NoError(t, err)

		for _, u := range urls {
			t.Run(u.name, func(t *testing.T) {
				_, err := resolveProjectOnHub(context.Background(), client, u.raw)
				require.Error(t, err)
				var notFound *ProjectNotFoundError
				require.ErrorAs(t, err, &notFound)
				assert.True(t, notFound.GitURL)
				assert.NotContains(t, notFound.Ref, u.secret)
				assert.NotContains(t, err.Error(), u.secret)
				assert.Contains(t, err.Error(), "example.com/org/repo.git")
			})
		}
	})

	t.Run("multiple projects", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []hubclient.Project{
					{ID: "p-1", Name: "repo-1", Slug: "repo-1"},
					{ID: "p-2", Name: "repo-2", Slug: "repo-2"},
				},
				"totalCount": 2,
			})
		}))
		defer server.Close()

		client, err := hubclient.New(server.URL)
		require.NoError(t, err)

		for _, u := range urls {
			t.Run(u.name, func(t *testing.T) {
				_, err := resolveProjectOnHub(context.Background(), client, u.raw)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "multiple projects found for git URL")
				assert.NotContains(t, err.Error(), u.secret)
				assert.Contains(t, err.Error(), "example.com/org/repo.git")
			})
		}
	})
}

func TestResolveHubProjectRef_ScopedTokenRedactsGitURLCredentials(t *testing.T) {
	var lists int
	server := emptyProjectListHub(t, &lists)
	setupGlobalHubProject(t, "11111111-2222-3333-4444-555555555555", server.URL)
	t.Setenv("SCION_HUB_TOKEN", "scion_pat_testtoken")

	cases := []struct {
		name   string
		raw    string
		secret string
	}{
		{"user+pass", "https://user:topsecret99@example.com/org/repo.git", "topsecret99"},
		{"user-only", "https://onlytoken99@example.com/org/repo.git", "onlytoken99"},
		{"query-token", "https://example.com/org/repo.git?access_token=qtoken99", "qtoken99"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := EnsureHubReady(tc.raw, EnsureHubReadyOptions{EndpointOverride: server.URL})
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrScopedTokenProjectNotFound))
			assert.NotContains(t, err.Error(), tc.secret)
			assert.Contains(t, err.Error(), "example.com/org/repo.git")
		})
	}
}
