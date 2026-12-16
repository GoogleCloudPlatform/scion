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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projectremote"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/workspacemigrate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectCreate_AllowedCloneHosts(t *testing.T) {
	t.Run("unset allows any host", func(t *testing.T) {
		identityTestHome(t)
		srv, _ := testServer(t)
		argvLog, _ := localGateFakeGit(t)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
			Name:          "Allow All Default",
			GitRemote:     "https://unlisted.example.invalid/org/repo.git",
			WorkspaceMode: "shared",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		require.Len(t, localGateCloneInvocations(t, argvLog), 1)
	})

	t.Run("listed host allowed across URL forms", func(t *testing.T) {
		identityTestHome(t)
		srv, _ := testServer(t)
		srv.config.AllowedCloneHosts = []string{"github.com", "ghe.corp.invalid:8443"}
		argvLog, _ := localGateFakeGit(t)

		for _, tc := range []struct {
			name     string
			remote   string
			cloneURL string
		}{
			{"https default", "github.com/acme/repo-one", "https://GITHUB.COM:443/acme/repo-one.git"},
			{"explicit port", "ghe.corp.invalid:8443/acme/repo-two", "https://ghe.corp.invalid:8443/acme/repo-two.git"},
		} {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
				Name:          "Allowed " + tc.name,
				GitRemote:     tc.remote,
				WorkspaceMode: "shared",
				Labels:        map[string]string{store.LabelCloneURL: tc.cloneURL},
			})
			require.Equal(t, http.StatusCreated, rec.Code, "%s: %s", tc.name, rec.Body.String())
		}
		require.Len(t, localGateCloneInvocations(t, argvLog), 2)
	})

	t.Run("unlisted and lookalike hosts refused with 422 before clone", func(t *testing.T) {
		identityTestHome(t)
		srv, s := testServer(t)
		srv.config.AllowedCloneHosts = []string{"github.com"}
		argvLog, _ := localGateFakeGit(t)

		cases := []struct {
			name     string
			cloneURL string
			wantHost string
		}{
			{"unlisted host", "https://gitlab.com/acme/repo.git", "gitlab.com"},
			{"lookalike prefix", "https://evil-github.com/acme/repo.git", "evil-github.com"},
			{"lookalike suffix", "https://github.com.evil.com/acme/repo.git", "github.com.evil.com"},
			{"non-default port", "https://github.com:8443/acme/repo.git", "github.com:8443"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
					Name:          "Refused " + tc.name,
					GitRemote:     "github.com/acme/placeholder",
					WorkspaceMode: "shared",
					Labels:        map[string]string{store.LabelCloneURL: tc.cloneURL},
				})
				require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), tc.wantHost)
				assert.Contains(t, rec.Body.String(), config.AllowedCloneHostsKey)
				assert.Empty(t, localGateCloneInvocations(t, argvLog))

				list, err := s.ListProjects(context.Background(), store.ProjectFilter{}, store.ListOptions{Limit: 1000})
				require.NoError(t, err)
				for _, p := range list.Items {
					assert.NotEqual(t, "Refused "+tc.name, p.Name, "refused create must roll back project row")
				}
			})
		}
	})

	t.Run("owner restriction allows listed owner and refuses others", func(t *testing.T) {
		identityTestHome(t)
		srv, _ := testServer(t)
		srv.config.AllowedCloneHosts = []string{"github.com/acme"}
		argvLog, _ := localGateFakeGit(t)

		okRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
			Name:          "Allowed Owner",
			GitRemote:     "github.com/acme/app",
			WorkspaceMode: "shared",
			Labels:        map[string]string{store.LabelCloneURL: "https://github.com/ACME/app.git"},
		})
		require.Equal(t, http.StatusCreated, okRec.Code, okRec.Body.String())
		require.Len(t, localGateCloneInvocations(t, argvLog), 1)

		for _, tc := range []struct {
			badURL   string
			wantText string
		}{
			{"https://github.com/other/app.git", "github.com"},
			{"https://github.com/acme-evil/app.git", "github.com"},
			{"https://github.com/acme/../other/app.git", config.AllowedCloneHostsKey},
		} {
			badRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
				Name:          "Refused Owner",
				GitRemote:     "github.com/acme/placeholder",
				WorkspaceMode: "shared",
				Labels:        map[string]string{store.LabelCloneURL: tc.badURL},
			})
			require.Equal(t, http.StatusUnprocessableEntity, badRec.Code, "%s: %s", tc.badURL, badRec.Body.String())
			assert.Contains(t, badRec.Body.String(), tc.wantText)
		}
		require.Len(t, localGateCloneInvocations(t, argvLog), 1, "refused creates must not invoke git clone")
	})

	t.Run("shared backend provisionSharedWorkspace refuses unlisted host before filesystem work", func(t *testing.T) {
		srv, _ := testServer(t)
		srv.config.AllowedCloneHosts = []string{"github.com/acme"}

		proj := &store.Project{
			ID:        api.NewUUID(),
			Name:      "Shared Backend Refused",
			Slug:      "shared-backend-refused",
			GitRemote: "evil.example/org/repo",
			Labels: map[string]string{
				store.LabelWorkspaceMode: store.WorkspaceModeShared,
				store.LabelCloneURL:      "https://evil.example/org/repo.git",
			},
		}
		err := srv.provisionSharedWorkspace(context.Background(), proj)
		require.ErrorIs(t, err, config.ErrCloneHostNotAllowed)
		assert.Contains(t, err.Error(), "evil.example")
	})

	t.Run("per-agent git project create refuses unlisted host with 422", func(t *testing.T) {
		identityTestHome(t)
		srv, s := testServer(t)
		srv.config.AllowedCloneHosts = []string{"github.com/acme"}

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
			Name:          "Per-Agent Refused",
			GitRemote:     "https://gitlab.com/other/repo.git",
			WorkspaceMode: "per-agent",
		})
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "gitlab.com")

		list, err := s.ListProjects(context.Background(), store.ProjectFilter{}, store.ListOptions{Limit: 1000})
		require.NoError(t, err)
		for _, p := range list.Items {
			assert.NotEqual(t, "Per-Agent Refused", p.Name)
		}
	})
}

func TestProjectGitRemoteUpdate_AllowedCloneHosts(t *testing.T) {
	newProject := func(t *testing.T, s store.Store, name, remote, cloneURL string) *store.Project {
		t.Helper()
		p := &store.Project{
			ID:        api.NewUUID(),
			Name:      name,
			Slug:      name,
			GitRemote: remote,
			OwnerID:   DevUserID,
			CreatedBy: DevUserID,
			Labels: map[string]string{
				store.LabelWorkspaceMode: store.WorkspaceModeShared,
				store.LabelCloneURL:      cloneURL,
			},
		}
		require.NoError(t, s.CreateProject(context.Background(), p))
		return p
	}

	t.Run("unset allows updating to any host", func(t *testing.T) {
		srv, s := testServer(t)
		proj := newProject(t, s, "remote-unset", "github.com/acme/app", "https://github.com/acme/app.git")

		rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
			GitRemote: "https://gitlab.com/other/repo.git",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		updated, err := s.GetProject(context.Background(), proj.ID)
		require.NoError(t, err)
		assert.Equal(t, "gitlab.com/other/repo", updated.GitRemote)
	})

	t.Run("listed host and owner allowed; unlisted and wrong owner refused with 422", func(t *testing.T) {
		srv, s := testServer(t)
		srv.config.AllowedCloneHosts = []string{"github.com/acme"}
		proj := newProject(t, s, "remote-allowlist", "github.com/acme/app", "https://github.com/acme/app.git")

		// Refused on dry-run and apply for unlisted host.
		for _, dryRun := range []bool{true, false} {
			rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
				GitRemote: "https://evil.example/acme/app.git",
				DryRun:    dryRun,
			})
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "evil.example")
			assert.Contains(t, rec.Body.String(), config.AllowedCloneHostsKey)
		}

		// Refused for disallowed owner on allowed host.
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
			GitRemote: "https://github.com/other/app.git",
		})
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "github.com")

		// Stored remote must remain unchanged after refused updates.
		unchanged, err := s.GetProject(context.Background(), proj.ID)
		require.NoError(t, err)
		assert.Equal(t, "github.com/acme/app", unchanged.GitRemote)

		// Allowed host + owner succeeds.
		okRec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
			GitRemote: "https://github.com/acme/app-v2.git",
		})
		require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
		updated, err := s.GetProject(context.Background(), proj.ID)
		require.NoError(t, err)
		assert.Equal(t, "github.com/acme/app-v2", updated.GitRemote)
	})
}

func TestProjectWorkspacePull_AllowedCloneHosts(t *testing.T) {
	newSharedProject := func(t *testing.T, s store.Store, slug, remote, cloneURL string) *store.Project {
		t.Helper()
		p := &store.Project{
			ID:        api.NewUUID(),
			Name:      slug,
			Slug:      slug,
			GitRemote: remote,
			OwnerID:   DevUserID,
			CreatedBy: DevUserID,
			Labels: map[string]string{
				store.LabelWorkspaceMode: store.WorkspaceModeShared,
				store.LabelCloneURL:      cloneURL,
			},
		}
		require.NoError(t, s.CreateProject(context.Background(), p))
		return p
	}

	t.Run("stored disallowed remote refused with 422 before filesystem or git work", func(t *testing.T) {
		identityTestHome(t)
		srv, s := testServer(t)
		argvLog, _ := localGateFakeGit(t)
		// Project stored before allow-list was configured (no workspace dir on disk).
		proj := newSharedProject(t, s, "pull-refused-legacy", "evil.example/org/repo", "https://evil.example/org/repo.git")
		srv.config.AllowedCloneHosts = []string{"github.com/acme"}

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace/pull", nil)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "evil.example")
		assert.Contains(t, rec.Body.String(), config.AllowedCloneHostsKey)
		assert.Empty(t, localGateCloneInvocations(t, argvLog))
	})

	t.Run("listed remote proceeds past allow-list check", func(t *testing.T) {
		identityTestHome(t)
		srv, s := testServer(t)
		proj := newSharedProject(t, s, "pull-allowed", "github.com/acme/repo", "https://github.com/acme/repo.git")
		srv.config.AllowedCloneHosts = []string{"github.com/acme"}

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace/pull", nil)
		// Passes the allow-list gate and reaches the workspace-not-provisioned 409 check.
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), config.AllowedCloneHostsKey)
	})

	t.Run("unset allow-list preserves default pull behaviour", func(t *testing.T) {
		identityTestHome(t)
		srv, s := testServer(t)
		proj := newSharedProject(t, s, "pull-unset", "unlisted.example/org/repo", "https://unlisted.example/org/repo.git")

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/workspace/pull", nil)
		// Passes URL gate and reaches the workspace-not-provisioned 409 check.
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), config.AllowedCloneHostsKey)
	})
}

func TestProjectPatchCloneURLLabel_AllowedCloneHosts(t *testing.T) {
	srv, s := testServer(t)
	srv.config.AllowedCloneHosts = []string{"github.com/acme"}

	legacy := &store.Project{
		ID:        api.NewUUID(),
		Name:      "patch-legacy",
		Slug:      "patch-legacy",
		GitRemote: "evil.example/org/repo",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
			store.LabelCloneURL:      "https://evil.example/org/repo",
		},
	}
	require.NoError(t, s.CreateProject(context.Background(), legacy))

	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+legacy.ID, map[string]any{
		"labels": map[string]string{store.LabelCloneURL: "https://evil.example/org/repo.git"},
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "evil.example")

	allowed := &store.Project{
		ID:        api.NewUUID(),
		Name:      "patch-allowed",
		Slug:      "patch-allowed",
		GitRemote: "github.com/acme/repo",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModeShared,
			store.LabelCloneURL:      "https://github.com/acme/repo",
		},
	}
	require.NoError(t, s.CreateProject(context.Background(), allowed))

	okRec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+allowed.ID, map[string]any{
		"labels": map[string]string{store.LabelCloneURL: "https://github.com/acme/repo.git"},
	})
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
}

func TestWorkspaceMigrationProbe_AllowedCloneHosts(t *testing.T) {
	srv, _ := testServer(t)
	srv.config.AllowedCloneHosts = []string{"github.com/acme"}

	lookupCalled := false
	probe := &hubWorkspaceMigrationGitProbe{
		srv: srv,
		lookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			lookupCalled = true
			return nil, assert.AnError
		},
	}

	res, err := probe.ProbeRemote(context.Background(), workspacemigrate.RemoteProbeInput{
		RemoteURL:        "https://evil.example/org/repo.git",
		NormalizedRemote: "evil.example/org/repo",
	})
	require.NoError(t, err)
	assert.False(t, res.Reachable)
	assert.Contains(t, res.Detail, "evil.example")
	assert.Contains(t, res.Detail, config.AllowedCloneHostsKey)
	assert.False(t, lookupCalled, "disallowed host must be refused before DNS/network lookup")
}

func TestNeverAPIWritable_AllowedCloneHostsRefused(t *testing.T) {
	body := `{"server":{"hub":{"allowed_clone_hosts":["github.com"]}}}`
	t.Run("file", func(t *testing.T) {
		rr, settingsPath := fileModePutServerConfig(t, &Server{}, body)
		assert.Equal(t, []string{config.AllowedCloneHostsKey}, tiaErrorKeys(t, rr))
		_, err := os.Stat(settingsPath)
		assert.True(t, os.IsNotExist(err), "a refused PUT writes no settings file")
	})
	for _, workstation := range []bool{false, true} {
		t.Run(map[bool]string{false: "db", true: "workstation"}[workstation], func(t *testing.T) {
			workstationHome(t)
			srv, st, _ := newSQLiteHubInMode(t, workstation, nil)
			before := hubSettingRevisions(t, st)
			rr := putServerConfig(t, srv, body)
			assert.Equal(t, []string{config.AllowedCloneHostsKey}, tiaErrorKeys(t, rr))
			assert.Equal(t, before, hubSettingRevisions(t, st), "a refused PUT writes no DB row")
		})
	}

	t.Run("get does not echo", func(t *testing.T) {
		settingsPath := tempSettingsHome(t)
		yaml := "schema_version: \"1\"\nserver:\n  hub:\n    allowed_clone_hosts:\n      - ghe.sentinel.internal/acme\n"
		require.NoError(t, os.WriteFile(settingsPath, []byte(yaml), 0o644))
		srv := &Server{}
		getRR := httptest.NewRecorder()
		srv.handleGetServerConfig(getRR)
		require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())
		assert.NotContains(t, getRR.Body.String(), "ghe.sentinel.internal")
		echo := httptest.NewRecorder()
		srv.handleAdminServerConfig(echo, adminRequest(http.MethodPut, "/api/v1/admin/server-config", getRR.Body.String()))
		assert.Equal(t, http.StatusOK, echo.Code, echo.Body.String())
		data, err := os.ReadFile(settingsPath)
		require.NoError(t, err)
		assert.Contains(t, string(data), "ghe.sentinel.internal/acme", "the file value is preserved")
	})
}
