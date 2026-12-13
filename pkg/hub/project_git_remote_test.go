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
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projectremote"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestProjectGitRemote_EligibilityAndValidation(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// 1. Non-git project -> 422 Unprocessable Entity.
	nonGit := &store.Project{
		ID:        tid("proj-nongit"),
		Name:      "Non Git Project",
		Slug:      "non-git-project",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, nonGit))
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+nonGit.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote: "https://github.com/acme/widgets.git",
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// 2. Global hub project -> 422 Unprocessable Entity.
	globalProj := &store.Project{
		ID:        tid("proj-global"),
		Name:      "Global",
		Slug:      "global",
		GitRemote: "github.com/acme/global",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, globalProj))
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+globalProj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote: "https://github.com/acme/widgets.git",
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// 3. Valid git-backed project for validation & method checks.
	proj := &store.Project{
		ID:        tid("proj-val"),
		Name:      "Val Project",
		Slug:      "val-project",
		GitRemote: "github.com/acme/widgets",
		Labels:    map[string]string{store.LabelCloneURL: "https://github.com/acme/widgets.git"},
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Wrong HTTP method -> 405.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/git-remote", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// Blank gitRemote -> 400.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote: "   ",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// Embedded credentials, file://, ext:: -> 400 and never echo secret.
	const secretSentinel = "ghp_SUPERSECRET999"
	for _, bad := range []string{
		"https://user:" + secretSentinel + "@github.com/acme/widgets.git",
		"file:///tmp/repo",
		"ext::sh -c id",
		"/tmp/local-repo",
	} {
		rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
			GitRemote: bad,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for %q: %s", bad, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), secretSentinel)
	}

	// Invalid defaultBranch -> 400.
	badBranch := "bad..branch"
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote:     "https://github.com/acme/widgets.git",
		DefaultBranch: &badBranch,
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 4. Active workspace migration -> 409 Conflict.
	mig := &store.ProjectWorkspaceMigration{
		ID:          tid("mig-active"),
		ProjectID:   proj.ID,
		State:       store.WorkspaceMigrationStateMoving,
		FromMode:    store.WorkspaceModeShared,
		ToMode:      store.WorkspaceModePerAgent,
		GitRemote:   "github.com/acme/widgets",
		PreserveAs:  "legacy-workspace",
		InitiatorID: DevUserID,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	require.NoError(t, s.CreateProjectWorkspaceMigration(ctx, mig))
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote: "https://gitlab.com/acme/widgets.git",
	})
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
}

func TestProjectGitRemote_TransitionsDryRunAndGitHubAppMatrix(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// Seed two GitHub installations: acme (1001) and otherorg (1002).
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 1001,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		Status:         store.GitHubInstallationStatusActive,
		Repositories:   []string{"acme/widgets", "acme/gadgets", "acme/shared-lib"},
	}))
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 1002,
		AccountLogin:   "otherorg",
		AccountType:    "Organization",
		Status:         store.GitHubInstallationStatusActive,
		Repositories:   []string{"otherorg/widgets"},
	}))

	instID := int64(1001)
	proj := &store.Project{
		ID:                   tid("proj-gh"),
		Name:                 "GH Project",
		Slug:                 "gh-project",
		GitRemote:            "github.com/acme/widgets",
		GitHubInstallationID: &instID,
		GitHubAppStatus:      &store.GitHubAppProjectStatus{State: "ok"},
		GitHubExtraRepos: []store.GitHubExtraRepo{
			{Repo: "acme/shared-lib", AddedAt: time.Now().UTC()},
			{Repo: "acme/gadgets", AddedAt: time.Now().UTC()},
		},
		Labels: map[string]string{
			store.LabelCloneURL:      "https://github.com/acme/widgets.git",
			store.LabelSourceURL:     "https://github.com/acme/widgets",
			store.LabelDefaultBranch: "main",
		},
		Annotations: map[string]string{
			githubInstallationBindingAnnotation:        `{"installation_id":1001,"remote":"github.com/acme/widgets","bound_by":"dev"}`,
			"scion.dev/github-triggers.unmatched-note": "keep-me",
		},
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Add an active GitHub trigger to verify activeTriggerCount and preservation.
	require.NoError(t, s.CreateTrigger(ctx, &store.Trigger{
		ID:            tid("trig-gh-1"),
		ProjectID:     proj.ID,
		Name:          "gh-pr-trigger",
		SourceKind:    store.TriggerSourceKindGitHub,
		SourceID:      "github",
		Status:        store.TriggerStatusActive,
		MatchTypes:    []string{"pull_request.opened"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"a1","message":"hi"}`,
		CreatedBy:     DevUserID,
	}))

	// 1. Transport-only change (HTTPS -> SSH on same repo) preserves GitHub App binding & extra repos.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote: "git@github.com:acme/widgets.git",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp projectremote.UpdateProjectGitRemoteResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Applied)
	assert.Equal(t, projectremote.ChangeKindTransportOnly, resp.ChangeKind)
	assert.False(t, resp.GitHubApp.WillUnbind)
	require.NotNil(t, resp.GitHubApp.NewInstallationID)
	assert.Equal(t, int64(1001), *resp.GitHubApp.NewInstallationID)
	assert.Empty(t, resp.GitHubApp.ExtraReposCleared)
	assert.Equal(t, 1, resp.GitHubApp.ActiveTriggerCount)

	stored, err := s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, "git@github.com:acme/widgets.git", stored.Labels[store.LabelCloneURL])
	assert.NotEmpty(t, stored.Annotations[githubInstallationBindingAnnotation], "transport-only must preserve binding")
	assert.Len(t, stored.GitHubExtraRepos, 2)

	// 2. Dry-run for same-owner rename (acme/widgets -> acme/gadgets) without re-bind does not mutate store.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote: "https://github.com/acme/gadgets.git",
		DryRun:    true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp = projectremote.UpdateProjectGitRemoteResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.False(t, resp.Applied)
	assert.Nil(t, resp.Project)
	assert.Equal(t, projectremote.ChangeKindSameOwner, resp.ChangeKind)
	assert.True(t, resp.GitHubApp.WillUnbind)
	assert.ElementsMatch(t, []string{"acme/shared-lib", "acme/gadgets"}, resp.GitHubApp.ExtraReposCleared)
	assert.Equal(t, 1, resp.GitHubApp.ActiveTriggerCount)
	assert.NotEmpty(t, resp.GitHubApp.BindableInstallations)

	storedAfterDryRun, err := s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, "github.com/acme/widgets", storedAfterDryRun.GitRemote)

	// 3. Hub admin atomic re-bind to SAME installation ID (1001) on acme/gadgets:
	//    stamps fresh binding with newNorm, retains acme/shared-lib, drops colliding acme/gadgets.
	rebindID := int64(1001)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote:            "https://github.com/acme/gadgets.git",
		GitHubInstallationID: &rebindID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp = projectremote.UpdateProjectGitRemoteResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Applied)
	assert.Equal(t, []string{"acme/gadgets"}, resp.GitHubApp.ExtraReposCleared)
	require.NotNil(t, resp.GitHubApp.NewInstallationID)
	assert.Equal(t, int64(1001), *resp.GitHubApp.NewInstallationID)

	stored, err = s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, "github.com/acme/gadgets", stored.GitRemote)
	assert.Contains(t, stored.Annotations[githubInstallationBindingAnnotation], `"remote":"github.com/acme/gadgets"`)
	require.Len(t, stored.GitHubExtraRepos, 1)
	assert.Equal(t, "acme/shared-lib", stored.GitHubExtraRepos[0].Repo)

	// 4. Provider change (GitHub -> GitLab) unconditionally deletes binding, clears installation/status/extra repos,
	//    and preserves GitHub trigger annotations.
	newBranch := "develop"
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote:     "https://gitlab.com/acme/gadgets.git",
		DefaultBranch: &newBranch,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp = projectremote.UpdateProjectGitRemoteResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.True(t, resp.Applied)
	assert.Equal(t, projectremote.ChangeKindProviderChanged, resp.ChangeKind)
	assert.True(t, resp.GitHubApp.WillUnbind)
	assert.Nil(t, resp.GitHubApp.NewInstallationID)
	assert.Equal(t, "develop", resp.Next.DefaultBranch)

	stored, err = s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, "gitlab.com/acme/gadgets", stored.GitRemote)
	assert.Equal(t, "https://gitlab.com/acme/gadgets.git", stored.Labels[store.LabelCloneURL])
	assert.Equal(t, "develop", stored.Labels[store.LabelDefaultBranch])
	assert.Nil(t, stored.GitHubInstallationID)
	assert.Nil(t, stored.GitHubAppStatus)
	assert.Empty(t, stored.GitHubExtraRepos)
	assert.Empty(t, stored.Annotations[githubInstallationBindingAnnotation])
	assert.Equal(t, "keep-me", stored.Annotations["scion.dev/github-triggers.unmatched-note"])

	// 5. Clearing defaultBranch with empty string resets to "main".
	emptyBranch := ""
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote:     "https://gitlab.com/acme/gadgets.git",
		DefaultBranch: &emptyBranch,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, err = s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	_, hasBranch := stored.Labels[store.LabelDefaultBranch]
	assert.False(t, hasBranch)
}

func TestProjectGitRemote_NonAdminCannotPassGitHubInstallationID(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 2001,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		Status:         store.GitHubInstallationStatusActive,
		Repositories:   []string{"acme/newrepo"},
	}))

	member := &store.User{
		ID:          tid("user-proj-owner"),
		Email:       "owner@example.com",
		DisplayName: "Project Owner",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, member))

	proj := &store.Project{
		ID:        tid("proj-nonadmin"),
		Name:      "NonAdmin Project",
		Slug:      "nonadmin-project",
		GitRemote: "github.com/acme/oldrepo",
		Labels:    map[string]string{store.LabelCloneURL: "https://github.com/acme/oldrepo.git"},
		OwnerID:   member.ID,
		CreatedBy: member.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	instID := int64(2001)
	rec := doRequestAsUser(t, srv, member, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote:            "https://github.com/acme/newrepo.git",
		GitHubInstallationID: &instID,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestProjectGitRemote_AutoAssociateConcurrentGuard(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: 3001,
		AccountLogin:   "acme",
		AccountType:    "Organization",
		Status:         store.GitHubInstallationStatusActive,
		Repositories:   []string{"acme/repo-a"},
	}))

	proj := &store.Project{
		ID:        tid("proj-concurrent"),
		Name:      "Concurrent Project",
		Slug:      "concurrent-project",
		GitRemote: "gitlab.com/acme/repo-b",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Calling AutoAssociateGitHubInstallation with a stale expectedNewRemote must be a no-op.
	deps := projectRemoteDeps{s: srv}
	id, refreshed := deps.AutoAssociateGitHubInstallation(ctx, proj.ID, "github.com/acme/repo-a")
	assert.Nil(t, id)
	assert.Nil(t, refreshed)

	stored, err := s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.GitHubInstallationID)
	assert.Equal(t, "gitlab.com/acme/repo-b", stored.GitRemote)
}

func TestProjectGitRemote_SCMSecretsSSHAndAgentReconciliation(t *testing.T) {
	srv, s := testServer(t)
	srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-secret"))
	setServerExperimentDefault(t, srv, experiments.SCMMultiProvider, true)
	setServerExperimentDefault(t, srv, experiments.ProjectSSHKey, true)
	ctx := context.Background()

	proj := &store.Project{
		ID:        tid("proj-scm-ag"),
		Name:      "SCM Agent Project",
		Slug:      "scm-agent-project",
		GitRemote: "github.com/acme/widgets",
		Labels: map[string]string{
			store.LabelCloneURL:      "https://github.com/acme/widgets.git",
			store.LabelDefaultBranch: "main",
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
		},
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Store project secrets (verify values are never returned, keys are matched, old secrets kept).
	const tokenSentinel = "glpat-NEVER-RETURN-VALUE"
	_, _, err := srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:    "GITLAB_TOKEN",
		Value:   tokenSentinel,
		Scope:   secret.ScopeProject,
		ScopeID: proj.ID,
	})
	require.NoError(t, err)
	_, _, err = srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:    "GITHUB_TOKEN",
		Value:   "ghp-old-kept",
		Scope:   secret.ScopeProject,
		ScopeID: proj.ID,
	})
	require.NoError(t, err)

	// Create 3 agents: 1 stopped matching old remote, 1 running matching old remote, 1 custom URL.
	ag1 := &store.Agent{
		ID:        tid("ag-match-stopped"),
		Slug:      "ag-match-stopped",
		Name:      "ag-match-stopped",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseStopped),
		AppliedConfig: &store.AgentAppliedConfig{
			GitClone: &api.GitCloneConfig{URL: "https://github.com/acme/widgets.git", Branch: "main"},
		},
	}
	ag2 := &store.Agent{
		ID:        tid("ag-match-running"),
		Slug:      "ag-match-running",
		Name:      "ag-match-running",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{
			GitClone: &api.GitCloneConfig{URL: "git@github.com:acme/widgets.git", Branch: "main"},
		},
	}
	ag3 := &store.Agent{
		ID:        tid("ag-custom"),
		Slug:      "ag-custom",
		Name:      "ag-custom",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseStopped),
		AppliedConfig: &store.AgentAppliedConfig{
			GitClone: &api.GitCloneConfig{URL: "https://github.com/custom/other.git", Branch: "main"},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, ag1))
	require.NoError(t, s.CreateAgent(ctx, ag2))
	require.NoError(t, s.CreateAgent(ctx, ag3))

	// 1. Dry-run with reconcileAgents=false reports stale=2, reconciled=0.
	reconcileFalse := false
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote:       "https://gitlab.com/acme/widgets.git",
		DryRun:          true,
		ReconcileAgents: &reconcileFalse,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), tokenSentinel)
	var resp projectremote.UpdateProjectGitRemoteResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, "gitlab", resp.SCM.Provider)
	assert.Equal(t, []string{"GITLAB_TOKEN"}, resp.SCM.MatchingSecretKeys)
	assert.Contains(t, resp.SCM.ExpectedSecretKeys, "GL_ACME__WIDGETS")
	assert.Equal(t, 3, resp.Agents.Total)
	assert.Equal(t, 1, resp.Agents.Running)
	assert.Equal(t, 2, resp.Agents.MatchingOldRemote)
	assert.Equal(t, 0, resp.Agents.Reconciled)
	assert.Equal(t, 2, resp.Agents.Stale)

	// 2. Apply with default reconcileAgents (true) and branch change.
	branch := "release"
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote:     "https://gitlab.com/acme/widgets.git",
		DefaultBranch: &branch,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp = projectremote.UpdateProjectGitRemoteResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, 2, resp.Agents.Reconciled)
	assert.Equal(t, 0, resp.Agents.Stale)

	got1, err := s.GetAgent(ctx, ag1.ID)
	require.NoError(t, err)
	assert.Equal(t, "https://gitlab.com/acme/widgets.git", got1.AppliedConfig.GitClone.URL)
	assert.Equal(t, "release", got1.AppliedConfig.GitClone.Branch)

	got2, err := s.GetAgent(ctx, ag2.ID)
	require.NoError(t, err)
	assert.Equal(t, "https://gitlab.com/acme/widgets.git", got2.AppliedConfig.GitClone.URL)

	got3, err := s.GetAgent(ctx, ag3.ID)
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/custom/other.git", got3.AppliedConfig.GitClone.URL, "custom agent URL must not be overwritten")

	// Old GITHUB_TOKEN secret must still exist (never auto-deleted).
	metas, err := srv.secretBackend.List(ctx, secret.Filter{Scope: secret.ScopeProject, ScopeID: proj.ID})
	require.NoError(t, err)
	var names []string
	for _, m := range metas {
		names = append(names, m.Name)
	}
	assert.Contains(t, names, "GITHUB_TOKEN")

	// 3. SSH transition to unpinned custom host reports sshHostPinned=false (no TOFU auto-pin).
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-remote", projectremote.UpdateProjectGitRemoteRequest{
		GitRemote: "ssh://git@git.internal.example:2222/acme/widgets.git",
		DryRun:    true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp = projectremote.UpdateProjectGitRemoteResponse{}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, projectremote.TransportSSH, resp.SCM.Transport)
	assert.Equal(t, "git.internal.example", resp.SCM.SSHHost)
	assert.Equal(t, 2222, resp.SCM.SSHPort)
	assert.False(t, resp.SCM.SSHKeyConfigured)
	assert.False(t, resp.SCM.SSHHostPinned)
}

func TestUpdateProject_CloneURLLabelDriftRejected(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID:        tid("proj-patch-drift"),
		Name:      "Patch Drift Project",
		Slug:      "patch-drift-project",
		GitRemote: "github.com/acme/widgets",
		Labels: map[string]string{
			store.LabelCloneURL: "https://github.com/acme/widgets.git",
		},
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	// Different normalized remote via PATCH -> 400 pointing to PUT /api/v1/projects/{id}/git-remote.
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+proj.ID, map[string]any{
		"labels": map[string]string{
			store.LabelCloneURL: "https://gitlab.com/acme/widgets.git",
		},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "PUT /api/v1/projects/{id}/git-remote")

	// Same normalized remote (transport-only HTTPS -> SSH) via PATCH -> 200 OK.
	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/projects/"+proj.ID, map[string]any{
		"labels": map[string]string{
			store.LabelCloneURL: "git@github.com:acme/widgets.git",
		},
	})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
