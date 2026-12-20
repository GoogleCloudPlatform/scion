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
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/avatars"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestAgentAvatars_SettingsEndpointsAndExplicitEdit(t *testing.T) {
	tempSettingsHome(t)
	srv, st := testServerWithOps(t, nil)
	ops := srv.GetOperationalSettings()
	ops.SetEventPublisher(NewChannelEventPublisher())
	propCtx, stopProp := context.WithCancel(context.Background())
	ops.StartPropagation(propCtx, srv)
	t.Cleanup(func() {
		stopProp()
		ops.StopPropagation()
	})

	ctx := context.Background()
	project := &store.Project{
		ID:   uuid.NewString(),
		Slug: "avatar-proj",
		Name: "Avatar Project",
	}
	require.NoError(t, st.CreateProject(ctx, project))

	agentA := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "bot-alpha",
		Name:      "Bot Alpha",
		ProjectID: project.ID,
		Phase:     "stopped",
	}
	agentB := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "bot-beta",
		Name:      "Bot Beta",
		ProjectID: project.ID,
		Phase:     "stopped",
	}
	require.NoError(t, st.CreateAgent(ctx, agentA))
	require.NoError(t, st.CreateAgent(ctx, agentB))

	// 1. Default Off mode: public settings omit branding; agent detail, list,
	//    compact view, and chat members all omit avatar.
	rec := doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/settings/public", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var pubOff map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pubOff))
	_, hasBranding := pubOff["branding"]
	assert.False(t, hasBranding)

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agentA.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detailOff map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detailOff))
	_, hasAvatar := detailOff["avatar"]
	assert.False(t, hasAvatar, "detail must omit avatar when avatars are off")

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces/"+project.ID+"/members", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var membersOff struct {
		Agents []chatAgentMemberEntry `json:"agents"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &membersOff))
	require.Len(t, membersOff.Agents, 2)
	for _, m := range membersOff.Agents {
		assert.Nil(t, m.Avatar, "chat members must omit avatar when avatars are off")
	}

	// 2. Enable pocket-bots with motion disabled via authorized PUT /api/v1/admin/server-config.
	putBody := json.RawMessage(`{
		"server": {
			"hub": {
				"branding": {
					"agent_avatars": "pocket-bots",
					"agent_avatar_motion": "disabled"
				}
			}
		}
	}`)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", putBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Public settings reflect selection and independent motion with zero booleans.
	rec = doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/settings/public", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var pubRaw map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pubRaw))
	assertJSONHasNoBooleans(t, pubRaw["branding"], "public.branding")
	var pubResp struct {
		Branding *config.PublicBranding `json:"branding"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pubResp))
	require.NotNil(t, pubResp.Branding)
	assert.Equal(t, config.AgentAvatarsPocketBots, pubResp.Branding.AgentAvatars)
	assert.Equal(t, config.AgentAvatarMotionDisabled, pubResp.Branding.AgentAvatarMotion)

	// 3. Detail, full list, compact graph view, and chat members all expose the
	//    exact same stable resolved avatar for each agent.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agentA.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detailA struct {
		Avatar *store.ResolvedAgentAvatar `json:"avatar"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detailA))
	require.NotNil(t, detailA.Avatar)
	assert.Equal(t, "pocket-bots", detailA.Avatar.Family)
	assert.Equal(t, "1", detailA.Avatar.Version)

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/agents", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listResp struct {
		Agents []struct {
			ID     string                     `json:"id"`
			Avatar *store.ResolvedAgentAvatar `json:"avatar"`
		} `json:"agents"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Agents, 2)
	listByID := map[string]*store.ResolvedAgentAvatar{}
	for _, a := range listResp.Agents {
		require.NotNil(t, a.Avatar)
		listByID[a.ID] = a.Avatar
	}
	assert.Equal(t, detailA.Avatar, listByID[agentA.ID])
	assert.NotEqual(t, listByID[agentA.ID].Body, listByID[agentB.ID].Body, "two agents in same project must prefer distinct silhouettes")

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/agents?view=compact", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var compactResp listAgentsCompactResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &compactResp))
	require.Len(t, compactResp.Agents, 2)
	for _, item := range compactResp.Agents {
		assert.Equal(t, listByID[item.ID], item.Avatar, "compact view avatar must match full list")
	}

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/chat/spaces/"+project.ID+"/members", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var membersOn struct {
		Agents []chatAgentMemberEntry `json:"agents"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &membersOn))
	require.Len(t, membersOn.Agents, 2)
	for _, m := range membersOn.Agents {
		assert.Equal(t, listByID[m.ID], m.Avatar, "chat members avatar must match full list")
	}

	// 4. Explicit avatar edit via PATCH: invalid input rejected with 400; valid
	//    explicit selection persisted and returned across endpoints.
	badPatch := json.RawMessage(`{"avatar":{"family":"pocket-bots","body":"unknown-bot","palette":"jade"}}`)
	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agentA.ID, badPatch)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	goodPatch := json.RawMessage(`{"avatar":{"family":"pocket-bots","body":"crab","palette":"honey"}}`)
	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agentA.ID, goodPatch)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var patchResp struct {
		Avatar      *store.ResolvedAgentAvatar `json:"avatar"`
		Disposition AgentUpdateDisposition     `json:"disposition"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &patchResp))
	require.NotNil(t, patchResp.Avatar)
	assert.Equal(t, "crab", patchResp.Avatar.Body)
	assert.Equal(t, "honey", patchResp.Avatar.Palette)
	assert.Contains(t, patchResp.Disposition.Applied, "avatar")

	// 5. Turn avatars Off then back On: Off omits avatar, On restores exact crab/honey face.
	offBody := json.RawMessage(`{"server":{"hub":{"branding":{"agent_avatars":"off"}}}}`)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", offBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agentA.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detailOffAgain map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detailOffAgain))
	_, hasAvatar = detailOffAgain["avatar"]
	assert.False(t, hasAvatar, "turning avatars off must omit avatar again")

	onAgainBody := json.RawMessage(`{"server":{"hub":{"branding":{"agent_avatars":"pocket-bots"}}}}`)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", onAgainBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+agentA.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detailRestored struct {
		Avatar *store.ResolvedAgentAvatar `json:"avatar"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detailRestored))
	require.NotNil(t, detailRestored.Avatar)
	assert.Equal(t, "crab", detailRestored.Avatar.Body)
	assert.Equal(t, "honey", detailRestored.Avatar.Palette)
}

func attachBrokerForAvatarCreateTest(t *testing.T, srv *Server, st store.Store, project *store.Project) {
	t.Helper()
	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "avatar-create-broker",
		Slug:   "avatar-create-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		LocalPath:  "/tmp/avatar-create-proj",
		Status:     store.BrokerStatusOnline,
	}))
	project.DefaultRuntimeBrokerID = broker.ID
	require.NoError(t, st.UpdateProject(ctx, project))
	srv.SetEmbeddedBrokerID(broker.ID)
}

func TestAgentAvatars_CreateExplicitInvalidAutoAndStoreFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("explicit, invalid, and auto create across global and project routes", func(t *testing.T) {
		srv, st := testServer(t)
		srv.mu.Lock()
		srv.applyBrandingLocked(&config.BrandingConfig{AgentAvatars: config.AgentAvatarsPocketBots})
		srv.mu.Unlock()

		project := &store.Project{
			ID:   uuid.NewString(),
			Slug: "avatar-create-proj",
			Name: "Avatar Create Project",
		}
		require.NoError(t, st.CreateProject(ctx, project))
		attachBrokerForAvatarCreateTest(t, srv, st, project)

		// 1. Valid explicit avatar via global POST /api/v1/agents.
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "explicit-global",
			ProjectID:     project.ID,
			ProvisionOnly: true,
			Avatar: &avatars.ExplicitRequest{
				Family:  "pocket-bots",
				Body:    "rover",
				Palette: "copper",
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var createGlobal CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createGlobal))
		require.NotNil(t, createGlobal.Agent)
		require.NotNil(t, createGlobal.Agent.Avatar)
		assert.Equal(t, &store.ResolvedAgentAvatar{
			Family:  "pocket-bots",
			Version: "1",
			Body:    "rover",
			Palette: "copper",
		}, createGlobal.Agent.Avatar)

		// 2. Valid explicit avatar via project-scoped POST /api/v1/projects/{id}/agents.
		rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents", CreateAgentRequest{
			Name:          "explicit-project",
			ProvisionOnly: true,
			Avatar: &avatars.ExplicitRequest{
				Family:  "pocket-bots",
				Body:    "luma",
				Palette: "iris",
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var createProj CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createProj))
		require.NotNil(t, createProj.Agent)
		require.NotNil(t, createProj.Agent.Avatar)
		assert.Equal(t, &store.ResolvedAgentAvatar{
			Family:  "pocket-bots",
			Version: "1",
			Body:    "luma",
			Palette: "iris",
		}, createProj.Agent.Avatar)

		// Confirm subsequent detail and list endpoints return the exact explicit assignments.
		rec = doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+createGlobal.Agent.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var detailGlobal struct {
			Avatar *store.ResolvedAgentAvatar `json:"avatar"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detailGlobal))
		assert.Equal(t, createGlobal.Agent.Avatar, detailGlobal.Avatar)

		// 3. Invalid explicit avatar on both global and project-scoped routes returns 400 and persists no agent.
		for _, tc := range []struct {
			name string
			path string
			req  CreateAgentRequest
		}{
			{
				name: "global invalid body",
				path: "/api/v1/agents",
				req: CreateAgentRequest{
					Name:          "bad-global",
					ProjectID:     project.ID,
					ProvisionOnly: true,
					Avatar:        &avatars.ExplicitRequest{Family: "pocket-bots", Body: "nonexistent", Palette: "jade"},
				},
			},
			{
				name: "project invalid palette",
				path: "/api/v1/projects/" + project.ID + "/agents",
				req: CreateAgentRequest{
					Name:          "bad-project",
					ProvisionOnly: true,
					Avatar:        &avatars.ExplicitRequest{Family: "pocket-bots", Body: "pip", Palette: "neon"},
				},
			},
		} {
			rec = doRequest(t, srv, http.MethodPost, tc.path, tc.req)
			require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", tc.name, rec.Body.String())
		}

		// Verify neither invalid create persisted an agent.
		beforeAuto, err := st.ListAgents(ctx, store.AgentFilter{ProjectID: project.ID}, store.ListOptions{})
		require.NoError(t, err)
		assert.Len(t, beforeAuto.Items, 2, "invalid avatar creates must persist zero agents")

		// 4. Omitted avatar falls back to automatic unique project-wide assignment.
		rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents", CreateAgentRequest{
			Name:          "auto-project",
			ProvisionOnly: true,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var createAuto CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createAuto))
		require.NotNil(t, createAuto.Agent)
		require.NotNil(t, createAuto.Agent.Avatar)
		assert.Equal(t, "pocket-bots", createAuto.Agent.Avatar.Family)
		assert.NotEqual(t, "rover", createAuto.Agent.Avatar.Body, "auto assignment must prefer unused silhouettes")
		assert.NotEqual(t, "luma", createAuto.Agent.Avatar.Body, "auto assignment must prefer unused silhouettes")

		// Confirm list endpoint matches all 3 agents' assignments.
		rec = doRequest(t, srv, http.MethodGet, "/api/v1/projects/"+project.ID+"/agents", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var listResp struct {
			Agents []struct {
				ID     string                     `json:"id"`
				Avatar *store.ResolvedAgentAvatar `json:"avatar"`
			} `json:"agents"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
		require.Len(t, listResp.Agents, 3)
		byID := map[string]*store.ResolvedAgentAvatar{}
		for _, a := range listResp.Agents {
			byID[a.ID] = a.Avatar
		}
		assert.Equal(t, createGlobal.Agent.Avatar, byID[createGlobal.Agent.ID])
		assert.Equal(t, createProj.Agent.Avatar, byID[createProj.Agent.ID])
		assert.Equal(t, createAuto.Agent.Avatar, byID[createAuto.Agent.ID])
	})

	t.Run("SetExplicit persistence failure compensates created agent and returns 500", func(t *testing.T) {
		injectedErr := errors.New("avatar store write failed")
		srv, rawStore, wrapped, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnUpsertAgentAvatar: func(context.Context, *store.AgentAvatar) error {
					return injectedErr
				},
			}
		})
		srv.avatarService = avatars.NewService(wrapped, nil)
		srv.mu.Lock()
		srv.applyBrandingLocked(&config.BrandingConfig{AgentAvatars: config.AgentAvatarsPocketBots})
		srv.mu.Unlock()

		project := &store.Project{
			ID:   uuid.NewString(),
			Slug: "avatar-fail-proj",
			Name: "Avatar Fail Project",
		}
		require.NoError(t, rawStore.CreateProject(ctx, project))
		attachBrokerForAvatarCreateTest(t, srv, rawStore, project)

		fault.Arm()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:          "explicit-fail",
			ProjectID:     project.ID,
			ProvisionOnly: true,
			Avatar: &avatars.ExplicitRequest{
				Family:  "pocket-bots",
				Body:    "pip",
				Palette: "jade",
			},
		})
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

		// Compensation must have rolled back the agent row so no orphaned agent remains.
		remaining, err := rawStore.ListAgents(ctx, store.AgentFilter{ProjectID: project.ID}, store.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, remaining.Items, "failed explicit avatar persistence must compensate and remove the created agent")
	})
}

func TestAvatarPacks_TwoHubRoundTripAndPermissions(t *testing.T) {
	ctx := context.Background()
	hubA, _ := testServer(t)
	hubB, storeB := testServer(t)

	// Non-admin member on Hub A: admitted on catalog/export, denied (403) on admin pack routes.
	memberUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "member-avatar@example.com",
		DisplayName: "Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, hubA.store.CreateUser(ctx, memberUser))

	recCat := doRequestAsUser(t, hubA, memberUser, http.MethodGet, "/api/v1/avatars/catalog", nil)
	require.Equal(t, http.StatusOK, recCat.Code, recCat.Body.String())

	recExpPB := doRequestAsUser(t, hubA, memberUser, http.MethodGet, "/api/v1/avatars/packs/pocket-bots/export", nil)
	require.Equal(t, http.StatusOK, recExpPB.Code, recExpPB.Body.String())
	assert.Contains(t, recExpPB.Body.String(), `"pack_id":"pocket-bots"`)

	recAdminDenied := doRequestAsUser(t, hubA, memberUser, http.MethodGet, "/api/v1/admin/avatar-packs", nil)
	assert.Equal(t, http.StatusForbidden, recAdminDenied.Code)

	recStageDenied := doRequestAsUser(t, hubA, memberUser, http.MethodPost, "/api/v1/admin/avatar-packs/stage", map[string]any{})
	assert.Equal(t, http.StatusForbidden, recStageDenied.Code)

	recInstallDenied := doRequestAsUser(t, hubA, memberUser, http.MethodPost, "/api/v1/admin/avatar-packs/install", map[string]any{"stageId": "x"})
	assert.Equal(t, http.StatusForbidden, recInstallDenied.Code)

	recDeleteDenied := doRequestAsUser(t, hubA, memberUser, http.MethodDelete, "/api/v1/admin/avatar-packs/field-notes?version=1.0.0", nil)
	assert.Equal(t, http.StatusForbidden, recDeleteDenied.Code)

	// Stage & install custom family pack (non-visor face + omitted gesture) on Hub A.
	fieldNotesJSON := json.RawMessage(`{
		"format_version": 1,
		"pack_id": "field-notes",
		"content_version": "1.0.0",
		"kind": "family",
		"display_name": "Field Notes",
		"author": "Scion Studio",
		"license": "Apache-2.0",
		"palettes": [{
			"id": "moss",
			"label": "Moss",
			"light": "#b7e4c7",
			"enamel": "#52b788",
			"shadow": "#2d6a4f",
			"rim": "#1b4332",
			"eyes": "#d8f3dc",
			"gradients": {
				"case": [
					{"offset": 0, "color": "#b7e4c7", "opacity": 1},
					{"offset": 1, "color": "#2d6a4f", "opacity": 1}
				]
			}
		}],
		"bodies": [{
			"id": "moss-critter",
			"name": "Moss Critter",
			"default_palette": "moss",
			"expression": "round",
			"pale": false,
			"face": {"x": 28, "y": 42, "width": 44, "height": 24, "rx": 8, "panel": "none", "pigment": "rim"},
			"shell": [{"kind": "circle", "cx": 50, "cy": 54, "r": 30, "fill": "@case"}]
		}]
	}`)

	recStageA := doRequest(t, hubA, http.MethodPost, "/api/v1/admin/avatar-packs/stage", fieldNotesJSON)
	require.Equal(t, http.StatusOK, recStageA.Code, recStageA.Body.String())
	var stageA avatars.StageResult
	require.NoError(t, json.Unmarshal(recStageA.Body.Bytes(), &stageA))
	require.True(t, stageA.Valid)
	require.NotEmpty(t, stageA.StageID)

	recInstA := doRequest(t, hubA, http.MethodPost, "/api/v1/admin/avatar-packs/install", map[string]string{"stageId": stageA.StageID})
	require.Equal(t, http.StatusCreated, recInstA.Code, recInstA.Body.String())

	// Export from Hub A and stage -> install into Hub B.
	recExpA := doRequest(t, hubA, http.MethodGet, "/api/v1/avatars/packs/field-notes/export?version=1.0.0", nil)
	require.Equal(t, http.StatusOK, recExpA.Code, recExpA.Body.String())

	recStageB := doRequest(t, hubB, http.MethodPost, "/api/v1/admin/avatar-packs/stage", json.RawMessage(recExpA.Body.Bytes()))
	require.Equal(t, http.StatusOK, recStageB.Code, recStageB.Body.String())
	var stageB avatars.StageResult
	require.NoError(t, json.Unmarshal(recStageB.Body.Bytes(), &stageB))
	require.True(t, stageB.Valid)
	assert.Equal(t, stageA.ContentHash, stageB.ContentHash)

	recInstB := doRequest(t, hubB, http.MethodPost, "/api/v1/admin/avatar-packs/install", map[string]string{"stageId": stageB.StageID})
	require.Equal(t, http.StatusCreated, recInstB.Code, recInstB.Body.String())

	// Duplicate import on Hub B is idempotent (200 OK).
	recStageDup := doRequest(t, hubB, http.MethodPost, "/api/v1/admin/avatar-packs/stage", json.RawMessage(recExpA.Body.Bytes()))
	require.Equal(t, http.StatusOK, recStageDup.Code)
	var stageDup avatars.StageResult
	require.NoError(t, json.Unmarshal(recStageDup.Body.Bytes(), &stageDup))
	assert.True(t, stageDup.Duplicate)
	recInstDup := doRequest(t, hubB, http.MethodPost, "/api/v1/admin/avatar-packs/install", map[string]string{"stageId": stageDup.StageID})
	require.Equal(t, http.StatusOK, recInstDup.Code)

	// Malicious payload returns 400 and leaves Hub B catalog intact.
	recMal := doRequest(t, hubB, http.MethodPost, "/api/v1/admin/avatar-packs/stage", json.RawMessage(`{"format_version":1,"pack_id":"evil","content_version":"1.0.0","display_name":"<script>alert(1)</script>","author":"x","license":"MIT","palettes":[],"bodies":[]}`))
	assert.Equal(t, http.StatusBadRequest, recMal.Code)

	// Conflicting content for (field-notes, 1.0.0) returns 409.
	conflictJSON := json.RawMessage(strings.Replace(string(fieldNotesJSON), "Field Notes", "Tampered Pack", 1))
	recConflict := doRequest(t, hubB, http.MethodPost, "/api/v1/admin/avatar-packs/stage", conflictJSON)
	assert.Equal(t, http.StatusConflict, recConflict.Code)

	// Template preview surfaces warnings for a missing optional pack reference.
	missingTpl := &store.Template{
		ID:      uuid.NewString(),
		Name:    "missing-avatar-tpl",
		Slug:    "missing-avatar-tpl",
		Harness: "generic",
		Scope:   "global",
		Status:  store.TemplateStatusActive,
		AgentConfig: &api.ScionConfig{
			Avatar: &api.TemplateAvatarConfig{
				Family:  "not-installed",
				Version: "1.0.0",
				Body:    "ghost",
				Palette: "mist",
			},
		},
	}
	require.NoError(t, storeB.CreateTemplate(ctx, missingTpl))

	recTplPreview := doRequest(t, hubB, http.MethodGet, "/api/v1/templates/"+missingTpl.ID, nil)
	require.Equal(t, http.StatusOK, recTplPreview.Code, recTplPreview.Body.String())
	var tplResp struct {
		AvatarPreview *avatars.TemplateAvatarPreview `json:"avatarPreview"`
	}
	require.NoError(t, json.Unmarshal(recTplPreview.Body.Bytes(), &tplResp))
	require.NotNil(t, tplResp.AvatarPreview)
	assert.Nil(t, tplResp.AvatarPreview.Resolved)
	require.NotEmpty(t, tplResp.AvatarPreview.Warnings)
	assert.Contains(t, tplResp.AvatarPreview.Warnings[0], "not-installed@1.0.0")
}

func TestAvatarPacks_BundledTemplatePortrait_NoGlobalCatalogWriteOrSquatting(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)

	srv.mu.Lock()
	srv.applyBrandingLocked(&config.BrandingConfig{AgentAvatars: config.AgentAvatarsPocketBots})
	srv.mu.Unlock()

	project := &store.Project{
		ID:   uuid.NewString(),
		Slug: "inline-portrait-proj",
		Name: "Inline Portrait Project",
	}
	require.NoError(t, st.CreateProject(ctx, project))
	attachBrokerForAvatarCreateTest(t, srv, st, project)

	// Create a non-admin member with project access to create agents from a template.
	memberUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "member-inline@example.com",
		DisplayName: "Member Inline",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, memberUser))
	projRole := createTestRoleDefinition(t, st, "inline-portrait-proj-member", store.RoleScopeProject,
		[]string{"project.read", "agent.create", "agent.read", "template.read"})
	_, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: projRole.ID,
		PrincipalType:    "user",
		PrincipalID:      memberUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
	})
	require.NoError(t, err)

	floatVal := func(v float64) *float64 { return &v }
	bundledPortrait := &api.AvatarPackManifest{
		FormatVersion:  api.AvatarPackFormatVersion,
		PackID:         "squat-check",
		ContentVersion: "1.0.0",
		Kind:           api.AvatarPackKindPortrait,
		DisplayName:    "Template Owl",
		Author:         "Template Author",
		License:        "Apache-2.0",
		Palettes: []api.AvatarPalette{{
			ID: "slate", Label: "Slate",
			Light: "#cbd5e1", Enamel: "#64748b", Shadow: "#334155", Rim: "#0f172a", Eyes: "#f8fafc",
		}},
		Bodies: []api.AvatarBody{{
			ID: "owl", Name: "Owl", DefaultPalette: "slate", Expression: "lens",
			Face: api.AvatarFaceGeometry{X: 26, Y: 36, Width: 48, Height: 28, RX: 10, Panel: "visor"},
			Shell: []api.AvatarPrimitive{{
				Kind: "rect", X: floatVal(20), Y: floatVal(24), Width: floatVal(60), Height: floatVal(56), RX: floatVal(20), Fill: "@case",
			}},
		}},
	}

	tpl := &store.Template{
		ID:          uuid.NewString(),
		Name:        "owl-template",
		Slug:        "owl-template",
		Harness:     "generic",
		Scope:       "project",
		ScopeID:     project.ID,
		ProjectID:   project.ID,
		Status:      store.TemplateStatusActive,
		ContentHash: "owl-hash",
		Files:       []store.TemplateFile{{Path: "scion-agent.yaml", Size: 10, Hash: "abc"}},
		AgentConfig: &api.ScionConfig{
			Avatar: &api.TemplateAvatarConfig{Portrait: bundledPortrait},
		},
	}
	require.NoError(t, st.CreateTemplate(ctx, tpl))

	// 1. Non-admin creates agent from bundled-portrait template:
	//    - Agent response includes inline avatar.manifest.
	//    - Zero rows written to avatar_packs; portrait NOT exposed in /api/v1/avatars/catalog.
	recCreate := doRequestAsUser(t, srv, memberUser, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:          "owl-agent-1",
		ProjectID:     project.ID,
		Template:      tpl.Slug,
		ProvisionOnly: true,
	})
	require.Equal(t, http.StatusCreated, recCreate.Code, recCreate.Body.String())
	var createResp struct {
		Agent struct {
			ID     string                     `json:"id"`
			Avatar *store.ResolvedAgentAvatar `json:"avatar"`
		} `json:"agent"`
	}
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &createResp))
	require.NotNil(t, createResp.Agent.Avatar)
	assert.Equal(t, "squat-check", createResp.Agent.Avatar.Family)
	assert.Equal(t, "owl", createResp.Agent.Avatar.Body)
	require.NotNil(t, createResp.Agent.Avatar.Manifest)

	packsBefore, err := st.ListAvatarPacks(ctx)
	require.NoError(t, err)
	assert.Empty(t, packsBefore, "non-admin template portrait must write zero rows to avatar_packs")

	recCatalog := doRequestAsUser(t, srv, memberUser, http.MethodGet, "/api/v1/avatars/catalog", nil)
	require.Equal(t, http.StatusOK, recCatalog.Code)
	assert.NotContains(t, recCatalog.Body.String(), `"squat-check"`, "template portrait must not leak into global catalog")

	// 2. Admin installs a legitimate pack with the same (pack_id, content_version):
	//    must succeed with 201 (no 409 squatting!).
	adminPackJSON := json.RawMessage(`{
		"format_version": 1,
		"pack_id": "squat-check",
		"content_version": "1.0.0",
		"kind": "family",
		"display_name": "Official Squat Check Pack",
		"author": "Hub Admin",
		"license": "Apache-2.0",
		"palettes": [{
			"id": "moss", "label": "Moss",
			"light": "#b7e4c7", "enamel": "#52b788", "shadow": "#2d6a4f", "rim": "#1b4332", "eyes": "#d8f3dc"
		}],
		"bodies": [{
			"id": "critter", "name": "Critter", "default_palette": "moss", "expression": "round",
			"face": {"x": 28, "y": 42, "width": 44, "height": 24, "rx": 8, "panel": "none", "pigment": "rim"},
			"shell": [{"kind": "circle", "cx": 50, "cy": 54, "r": 30, "fill": "@case"}]
		}]
	}`)
	recStage := doRequest(t, srv, http.MethodPost, "/api/v1/admin/avatar-packs/stage", adminPackJSON)
	require.Equal(t, http.StatusOK, recStage.Code, recStage.Body.String())
	var stageRes avatars.StageResult
	require.NoError(t, json.Unmarshal(recStage.Body.Bytes(), &stageRes))
	require.True(t, stageRes.Valid)

	recInstall := doRequest(t, srv, http.MethodPost, "/api/v1/admin/avatar-packs/install", map[string]string{"stageId": stageRes.StageID})
	require.Equal(t, http.StatusCreated, recInstall.Code, recInstall.Body.String())

	// 3. When Hub agent_avatars == "off", creating an agent from the bundled-portrait
	//    template writes zero new avatar_packs rows and omits avatar from response.
	srv.mu.Lock()
	srv.applyBrandingLocked(&config.BrandingConfig{AgentAvatars: config.AgentAvatarsOff})
	srv.mu.Unlock()

	packsBeforeOff, err := st.ListAvatarPacks(ctx)
	require.NoError(t, err)
	require.Len(t, packsBeforeOff, 1)

	recOff := doRequestAsUser(t, srv, memberUser, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:          "owl-agent-off",
		ProjectID:     project.ID,
		Template:      tpl.Slug,
		ProvisionOnly: true,
	})
	require.Equal(t, http.StatusCreated, recOff.Code, recOff.Body.String())
	var offResp struct {
		Agent struct {
			ID     string                     `json:"id"`
			Avatar *store.ResolvedAgentAvatar `json:"avatar"`
		} `json:"agent"`
	}
	require.NoError(t, json.Unmarshal(recOff.Body.Bytes(), &offResp))
	assert.Nil(t, offResp.Agent.Avatar, "Off must globally suppress avatar in response")

	packsAfterOff, err := st.ListAvatarPacks(ctx)
	require.NoError(t, err)
	assert.Len(t, packsAfterOff, 1, "Off-mode template create must write zero avatar_packs rows")
}
