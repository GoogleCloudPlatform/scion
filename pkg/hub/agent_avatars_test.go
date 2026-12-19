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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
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
