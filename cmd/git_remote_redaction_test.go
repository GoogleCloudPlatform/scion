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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type gitRemoteCredentialCase struct {
	name    string
	raw     string
	secrets []string
}

var gitRemoteCredentialCases = []gitRemoteCredentialCase{
	{
		name:    "user and password",
		raw:     "https://user:s3cr3tpass@example.com/org/repo.git",
		secrets: []string{"s3cr3tpass"},
	},
	{
		name:    "user-only token",
		raw:     "https://ghp_onlytoken42@example.com/org/repo.git",
		secrets: []string{"ghp_onlytoken42"},
	},
	{
		name:    "credential query parameter",
		raw:     "https://example.com/org/repo.git?token=querytok42&access_token=accesstok42",
		secrets: []string{"querytok42", "accesstok42"},
	},
}

func assertNoSecrets(t *testing.T, s string, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		assert.NotContains(t, s, secret)
	}
}

func initTempGitRepoWithOrigin(t *testing.T, remoteURL string) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	require.NoError(t, cmd.Run())

	add := exec.Command("git", "remote", "add", "origin", remoteURL)
	add.Dir = dir
	require.NoError(t, add.Run())
	return dir
}

func TestResolveProjectIDByGitRemote_RedactsCredentials(t *testing.T) {
	t.Run("not found session", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"projects": []hubclient.Project{}, "totalCount": 0})
		}))
		defer srv.Close()
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		for _, tc := range gitRemoteCredentialCases {
			t.Run(tc.name, func(t *testing.T) {
				repoDir := initTempGitRepoWithOrigin(t, tc.raw)
				t.Chdir(repoDir)

				hubCtx := &HubContext{Client: client}
				_, err := resolveProjectIDByGitRemote(hubCtx, false)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "no project found for git remote:")
				assertNoSecrets(t, err.Error(), tc.secrets)
				assert.Contains(t, err.Error(), "example.com/org/repo.git")
			})
		}
	})

	t.Run("not found scoped token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"projects": []hubclient.Project{}, "totalCount": 0})
		}))
		defer srv.Close()
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		for _, tc := range gitRemoteCredentialCases {
			t.Run(tc.name, func(t *testing.T) {
				repoDir := initTempGitRepoWithOrigin(t, tc.raw)
				t.Chdir(repoDir)

				t.Setenv("SCION_HUB_TOKEN", "scion_pat_testtoken")
				hubCtx := &HubContext{
					Client:         client,
					CredentialKind: hubsync.CredentialKindHubToken,
				}
				_, err := resolveProjectIDByGitRemote(hubCtx, false)
				require.Error(t, err)
				assert.ErrorIs(t, err, hubsync.ErrScopedTokenProjectNotFound)
				assertNoSecrets(t, err.Error(), tc.secrets)
				assert.Contains(t, err.Error(), "example.com/org/repo.git")
			})
		}
	})

	t.Run("multiple projects match", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []hubclient.Project{
					{ID: "p-1", Name: "repo-1"},
					{ID: "p-2", Name: "repo-2"},
				},
				"totalCount": 2,
			})
		}))
		defer srv.Close()
		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		for _, tc := range gitRemoteCredentialCases {
			t.Run(tc.name, func(t *testing.T) {
				repoDir := initTempGitRepoWithOrigin(t, tc.raw)
				t.Chdir(repoDir)

				hubCtx := &HubContext{Client: client}
				_, err := resolveProjectIDByGitRemote(hubCtx, true)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "multiple projects match git remote")
				assertNoSecrets(t, err.Error(), tc.secrets)
				assert.Contains(t, err.Error(), "example.com/org/repo.git")
			})
		}
	})
}

func TestHubStatusProjectContext_RedactsGitRemote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"projects": []hubclient.Project{}, "totalCount": 0})
	}))
	defer srv.Close()
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	for _, tc := range gitRemoteCredentialCases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := initTempGitRepoWithOrigin(t, tc.raw)
			projectPath := filepath.Join(repoDir, ".scion")
			require.NoError(t, os.MkdirAll(projectPath, 0755))

			settings := &config.Settings{}

			// Capture stdout for printProjectContext
			origStdout := os.Stdout
			r, w, pipeErr := os.Pipe()
			require.NoError(t, pipeErr)
			os.Stdout = w
			printProjectContext(client, projectPath, false, settings, true)
			_ = w.Close()
			os.Stdout = origStdout

			var buf bytes.Buffer
			_, _ = io.Copy(&buf, r)
			_ = r.Close()

			textOut := buf.String()
			assert.Contains(t, textOut, "Git Remote:")
			assertNoSecrets(t, textOut, tc.secrets)
			assert.Contains(t, textOut, "example.com/org/repo.git")

			jsonOut := getProjectContextJSON(client, projectPath, false, settings, true)
			remoteVal, ok := jsonOut["gitRemote"].(string)
			require.True(t, ok, "expected gitRemote in JSON output")
			assertNoSecrets(t, remoteVal, tc.secrets)
			assert.Contains(t, remoteVal, "example.com/org/repo.git")
		})
	}
}

func TestResolveHubProjectByRef_ScopedTokenRedactsGitURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"projects": []hubclient.Project{}, "totalCount": 0})
	}))
	defer srv.Close()
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	for _, tc := range gitRemoteCredentialCases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := resolveHubProjectByRef(context.Background(), client, tc.raw, true)
			require.Error(t, err)
			assert.ErrorIs(t, err, hubsync.ErrScopedTokenProjectNotFound)
			assertNoSecrets(t, err.Error(), tc.secrets)
			assert.Contains(t, err.Error(), "example.com/org/repo.git")
		})
	}
}

func TestUseLookup_RedactsGitURLCredentials(t *testing.T) {
	for _, tc := range gitRemoteCredentialCases {
		t.Run(tc.name, func(t *testing.T) {
			l := &useLookup{
				ref:         tc.raw,
				searched:    []useHub{{Name: "hub1", Endpoint: "https://hub.example.com"}},
				searchedUAT: true,
			}
			err := l.notFoundError()
			require.Error(t, err)
			assertNoSecrets(t, err.Error(), tc.secrets)
			assert.Contains(t, err.Error(), "example.com/org/repo.git")

			ambigErr := useAmbiguousError(tc.raw, []useMatch{
				{Hub: useHub{Name: "hub1", Endpoint: "https://hub.example.com"}, ID: "1", Slug: "repo-1"},
				{Hub: useHub{Name: "hub1", Endpoint: "https://hub.example.com"}, ID: "2", Slug: "repo-2"},
			})
			require.Error(t, ambigErr)
			assertNoSecrets(t, ambigErr.Error(), tc.secrets)
			assert.Contains(t, ambigErr.Error(), "example.com/org/repo.git")

			multiHubErr := useAmbiguousError(tc.raw, []useMatch{
				{Hub: useHub{Name: "hub1", Endpoint: "https://hub1.example.com"}, ID: "1", Slug: "repo-1"},
				{Hub: useHub{Name: "hub2", Endpoint: "https://hub2.example.com"}, ID: "2", Slug: "repo-2"},
			})
			require.Error(t, multiHubErr)
			assert.Contains(t, multiHubErr.Error(), "exists on several hubs")
			assert.Contains(t, multiHubErr.Error(), "--hub hub1")
			assert.Contains(t, multiHubErr.Error(), "--hub hub2")
			assertNoSecrets(t, multiHubErr.Error(), tc.secrets)
			assert.Contains(t, multiHubErr.Error(), "example.com/org/repo.git")
		})
	}
}
