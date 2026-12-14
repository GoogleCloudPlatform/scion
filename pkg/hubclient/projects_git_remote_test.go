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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectService_UpdateGitRemote(t *testing.T) {
	t.Parallel()

	var gotMethod, gotPath string
	var gotReq UpdateProjectGitRemoteRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.RawPath
		if gotPath == "" {
			gotPath = r.URL.Path
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))

		w.Header().Set("Content-Type", "application/json")
		installID := int64(42)
		_ = json.NewEncoder(w).Encode(UpdateProjectGitRemoteResponse{
			Applied:    !gotReq.DryRun,
			ChangeKind: "provider_changed",
			Previous: RemoteSnapshot{
				GitRemote:     "github.com/acme/widgets",
				CloneURL:      "https://github.com/acme/widgets.git",
				DefaultBranch: "main",
				Provider:      "github",
				Transport:     "https",
			},
			Next: RemoteSnapshot{
				GitRemote:     "gitlab.com/acme/widgets",
				CloneURL:      "https://gitlab.com/acme/widgets.git",
				DefaultBranch: "develop",
				Provider:      "gitlab",
				Transport:     "https",
			},
			GitHubApp: GitHubAppRemoteImpact{
				PreviouslyAssociated:   true,
				PreviousInstallationID: &installID,
				WillUnbind:             true,
				ExtraReposCleared:      []string{"acme/shared"},
				BindableInstallations:  []GitHubInstallationSummary{},
			},
			SCM: SCMRemoteImpact{
				Provider:           "gitlab",
				Transport:          "https",
				MatchingSecretKeys: []string{"GITLAB_TOKEN"},
				ExpectedSecretKeys: []string{"GL_ACME__WIDGETS", "GL_ACME", "GITLAB_TOKEN"},
			},
			Agents: AgentRemoteImpact{
				Total:             2,
				MatchingOldRemote: 2,
				Reconciled:        2,
			},
			Workspace: WorkspaceRemoteImpact{
				SharingMode: "clone-per-agent",
				ProjectType: "hub-managed",
				Warnings:    []string{},
			},
		})
	}))
	defer srv.Close()

	client, err := New(srv.URL)
	require.NoError(t, err)

	branch := "develop"
	reconcile := true
	resp, err := client.Projects().UpdateGitRemote(context.Background(), "proj/1", &UpdateProjectGitRemoteRequest{
		GitRemote:       "https://gitlab.com/acme/widgets.git",
		DefaultBranch:   &branch,
		DryRun:          false,
		ReconcileAgents: &reconcile,
	})
	require.NoError(t, err)

	assert.Equal(t, http.MethodPut, gotMethod)
	assert.Equal(t, "/api/v1/projects/proj%2F1/git-remote", gotPath)
	assert.Equal(t, "https://gitlab.com/acme/widgets.git", gotReq.GitRemote)
	require.NotNil(t, gotReq.DefaultBranch)
	assert.Equal(t, "develop", *gotReq.DefaultBranch)

	assert.True(t, resp.Applied)
	assert.Equal(t, "provider_changed", resp.ChangeKind)
	assert.True(t, resp.GitHubApp.WillUnbind)
	assert.Equal(t, []string{"GITLAB_TOKEN"}, resp.SCM.MatchingSecretKeys)
	assert.Equal(t, 2, resp.Agents.Reconciled)
}
