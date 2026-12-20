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

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gitidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectGitIdentity_CRUDAndLegacyNormalization(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	proj := &store.Project{
		ID:   "proj-gi-crud",
		Name: "Git Identity CRUD",
		Slug: "git-identity-crud",
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	base := "/api/v1/projects/" + proj.ID + "/git-identity"

	// 1. Unset returns default.
	rec := doRequest(t, srv, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got store.GitIdentityConfig
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, api.GitIdentityModeDefault, got.Mode)

	// 2. Legacy "bot" row normalizes to "default" on GET.
	proj.GitIdentity = &store.GitIdentityConfig{Mode: "bot", Name: "legacy", Email: "legacy@example.com"}
	require.NoError(t, s.UpdateProject(ctx, proj))
	rec = doRequest(t, srv, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got = store.GitIdentityConfig{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, api.GitIdentityModeDefault, got.Mode)
	assert.Empty(t, got.Name)
	assert.Empty(t, got.Email)

	// 3. PUT rejects legacy modes and invalid custom payloads.
	for _, body := range []map[string]string{
		{"mode": "bot"},
		{"mode": "co-authored"},
		{"mode": "custom", "name": "Only Name"},
		{"mode": "custom", "email": "only@example.com"},
		{"mode": "custom", "name": "Bad\nName", "email": "bad@example.com"},
	} {
		rec = doRequest(t, srv, http.MethodPut, base, body)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body=%v resp=%s", body, rec.Body.String())
	}

	// 4. PUT custom trims and persists.
	rec = doRequest(t, srv, http.MethodPut, base, map[string]string{
		"mode":  "custom",
		"name":  "  Release Bot  ",
		"email": " release@example.com ",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got = store.GitIdentityConfig{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, api.GitIdentityModeCustom, got.Mode)
	assert.Equal(t, "Release Bot", got.Name)
	assert.Equal(t, "release@example.com", got.Email)

	// 5. PUT delegator clears stale custom name/email.
	rec = doRequest(t, srv, http.MethodPut, base, map[string]string{
		"mode":  "delegator",
		"name":  "Stale",
		"email": "stale@example.com",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got = store.GitIdentityConfig{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, api.GitIdentityModeDelegator, got.Mode)
	assert.Empty(t, got.Name)
	assert.Empty(t, got.Email)

	// 6. DELETE resets to nil (GET returns default).
	rec = doRequest(t, srv, http.MethodDelete, base, nil)
	require.Equal(t, http.StatusNoContent, rec.Code)
	rec = doRequest(t, srv, http.MethodGet, base, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	got = store.GitIdentityConfig{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, api.GitIdentityModeDefault, got.Mode)
}

func TestDispatchGitIdentity_ModesPrecedenceAndRestart(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	human := &store.User{
		ID:          "user-root-human",
		Email:       "alice@example.com",
		DisplayName: "Alice Root",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, human))

	proj := &store.Project{
		ID:   "proj-gi-dispatch",
		Name: "Git Identity Dispatch",
		Slug: "git-identity-dispatch",
		GitIdentity: &store.GitIdentityConfig{
			Mode: api.GitIdentityModeDelegator,
		},
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	disp := srv.dispatcher.(*HTTPAgentDispatcher)

	t.Run("delegator_subagent_uses_root_human_and_explicit_env_outranks", func(t *testing.T) {
		agent := &store.Agent{
			ID:        "agent-sub-1",
			Slug:      "agent-sub-1",
			Name:      "Sub Agent",
			ProjectID: proj.ID,
			CreatedBy: "agent-parent",
			OwnerID:   "agent-parent",
			Ancestry:  []string{human.ID, "agent-parent"},
			AppliedConfig: &store.AgentAppliedConfig{
				Env: map[string]string{
					gitidentity.EnvGitAuthorName: "Explicit Override",
				},
			},
		}

		req, err := disp.buildCreateRequest(ctx, agent, "TestDispatchGitIdentity")
		require.NoError(t, err)
		assert.Equal(t, "Explicit Override", req.ResolvedEnv[gitidentity.EnvGitAuthorName])
		assert.Equal(t, "alice@example.com", req.ResolvedEnv[gitidentity.EnvGitAuthorEmail])
		assert.Equal(t, api.DefaultGitUserName, req.ResolvedEnv[gitidentity.EnvGitCommitterName])
		assert.Equal(t, api.DefaultGitUserEmail, req.ResolvedEnv[gitidentity.EnvGitCommitterEmail])
		assert.Equal(t, api.EnvKindPlain, req.EnvClassifications[gitidentity.EnvGitAuthorEmail])
	})

	t.Run("template_overrides_project_and_restart_picks_up_project_update", func(t *testing.T) {
		// Agent with template custom config overrides project delegator.
		agentWithTpl := &store.Agent{
			ID:        "agent-tpl-1",
			Slug:      "agent-tpl-1",
			Name:      "Template Agent",
			ProjectID: proj.ID,
			Ancestry:  []string{human.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				GitIdentity: &api.GitIdentityConfig{
					Mode:  api.GitIdentityModeCustom,
					Name:  "Template Bot",
					Email: "tpl@example.com",
				},
			},
		}
		req, err := disp.buildCreateRequest(ctx, agentWithTpl, "TestDispatchGitIdentity")
		require.NoError(t, err)
		assert.Equal(t, "Template Bot", req.ResolvedEnv[gitidentity.EnvGitAuthorName])
		assert.Equal(t, "tpl@example.com", req.ResolvedEnv[gitidentity.EnvGitAuthorEmail])
		assert.Equal(t, "Template Bot", req.ResolvedEnv[gitidentity.EnvGitCommitterName])
		assert.Equal(t, "tpl@example.com", req.ResolvedEnv[gitidentity.EnvGitCommitterEmail])

		// Agent without template config picks up project updates live on restart (buildStartEnv).
		agentPlain := &store.Agent{
			ID:        "agent-plain-1",
			Slug:      "agent-plain-1",
			Name:      "Plain Agent",
			ProjectID: proj.ID,
			Ancestry:  []string{human.ID},
		}
		startRes, err := disp.buildStartEnv(ctx, agentPlain, mintSiteRestart, "TestRestart")
		require.NoError(t, err)
		assert.Equal(t, "Alice Root", startRes.resolvedEnv[gitidentity.EnvGitAuthorName])
		assert.Equal(t, "alice@example.com", startRes.resolvedEnv[gitidentity.EnvGitAuthorEmail])

		// Update project git-identity to custom via API and verify next restart reflects it.
		rec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+proj.ID+"/git-identity", map[string]string{
			"mode":  "custom",
			"name":  "Updated Project Bot",
			"email": "updated@example.com",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		startRes2, err := disp.buildStartEnv(ctx, agentPlain, mintSiteRestart, "TestRestart")
		require.NoError(t, err)
		assert.Equal(t, "Updated Project Bot", startRes2.resolvedEnv[gitidentity.EnvGitAuthorName])
		assert.Equal(t, "updated@example.com", startRes2.resolvedEnv[gitidentity.EnvGitAuthorEmail])
		assert.Equal(t, "Updated Project Bot", startRes2.resolvedEnv[gitidentity.EnvGitCommitterName])
		assert.Equal(t, "updated@example.com", startRes2.resolvedEnv[gitidentity.EnvGitCommitterEmail])
	})

	t.Run("headless_delegator_falls_back_to_default", func(t *testing.T) {
		proj.GitIdentity = &store.GitIdentityConfig{Mode: api.GitIdentityModeDelegator}
		require.NoError(t, s.UpdateProject(ctx, proj))

		headless := &store.Agent{
			ID:        "agent-headless-1",
			Slug:      "agent-headless-1",
			Name:      "Headless Trigger Agent",
			ProjectID: proj.ID,
			CreatedBy: "trigger-nonexistent-user",
		}
		req, err := disp.buildCreateRequest(ctx, headless, "TestHeadless")
		require.NoError(t, err)
		assert.Empty(t, req.ResolvedEnv[gitidentity.EnvGitAuthorName])
		assert.Empty(t, req.ResolvedEnv[gitidentity.EnvGitAuthorEmail])
		assert.Empty(t, req.ResolvedEnv[gitidentity.EnvGitCommitterName])
		assert.Empty(t, req.ResolvedEnv[gitidentity.EnvGitCommitterEmail])
	})
}
