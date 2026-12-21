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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type peerProjectionFixture struct {
	srv        *Server
	store      store.Store
	project    *store.Project
	otherProj  *store.Project
	owner      *store.User
	member     *store.User
	caller     *store.Agent
	child      *store.Agent
	grandchild *store.Agent
	peer       *store.Agent
	callerTok  string
}

func newPeerProjectionFixture(t *testing.T) *peerProjectionFixture {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID:          api.NewUUID(),
		Email:       "pp-owner@example.com",
		DisplayName: "PP Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, owner))

	member := &store.User{
		ID:          api.NewUUID(),
		Email:       "pp-member@example.com",
		DisplayName: "PP Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, member))

	proj := &store.Project{
		ID:        api.NewUUID(),
		Name:      "PP Project",
		Slug:      "pp-project",
		CreatedBy: owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	srv.createProjectMembersGroup(ctx, proj)
	msgAuthzAddProjectMember(t, s, owner.ID, proj.ID, proj.Slug, store.GroupMemberRoleOwner)
	msgAuthzAddProjectMember(t, s, member.ID, proj.ID, proj.Slug, store.GroupMemberRoleMember)

	otherProj := &store.Project{
		ID:        api.NewUUID(),
		Name:      "PP Other",
		Slug:      "pp-other",
		CreatedBy: owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, otherProj))
	srv.createProjectMembersGroup(ctx, otherProj)
	msgAuthzAddProjectMember(t, s, owner.ID, otherProj.ID, otherProj.Slug, store.GroupMemberRoleOwner)

	now := time.Now().UTC().Truncate(time.Second)

	makeAgent := func(slug, ownerID string, ancestry []string, task, msg, summary string) *store.Agent {
		a := &store.Agent{
			ID:                  api.NewUUID(),
			Slug:                slug,
			Name:                slug,
			Template:            "default",
			ProjectID:           proj.ID,
			Phase:               string(state.PhaseRunning),
			Activity:            string(state.ActivityThinking),
			ToolName:            "run_command",
			ConnectionState:     "connected",
			ContainerStatus:     "running",
			RuntimeState:        "running",
			ExitReason:          "signaled",
			StalledFromActivity: "thinking",
			SuspendReason:       "idle",
			SuspendPolicy:       "auto",
			Image:               "gcr.io/example/agent:v1",
			Runtime:             "docker",
			MessageMode:         "project",
			Labels:              map[string]string{"team": "core"},
			Annotations:         map[string]string{"internal.note": "annotation-" + slug},
			TaskSummary:         summary,
			Message:             msg,
			StartupWarnings:     []string{"startup-warn-" + slug},
			ExposedPorts:        []store.ExposedPort{{Port: 8080, Label: "http", ExposedAt: now, ExposedBy: ownerID}},
			ReportedImageDigest: "sha256:abcdef0123456789",
			CreatedBy:           ownerID,
			OwnerID:             ownerID,
			Ancestry:            ancestry,
			Created:             now,
			Updated:             now,
			LastSeen:            now,
			LastActivityEvent:   now,
			AppliedConfig: &store.AgentAppliedConfig{
				Harness:       "claude",
				HarnessConfig: "claude",
				ModelSize:     "medium",
				CreatorName:   "creator-" + slug,
				Task:          task,
				Branch:        "branch-" + slug,
				Workspace:     "/work/" + slug,
				Env: map[string]string{
					"PLAIN_VAR": "plain-val-" + slug,
					"API_KEY":   "secret-val-" + slug,
				},
			},
			PendingConfig: &store.AgentPendingConfig{
				Config:      map[string]json.RawMessage{"task": json.RawMessage(`"pending-task-` + slug + `"`)},
				SavedBy:     "user:" + ownerID,
				SavedByName: "owner",
				SavedAt:     now,
			},
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			StartupWarnings: []string{"startup-warn-" + slug},
			ExitReason:      "signaled",
		}))
		return a
	}

	caller := makeAgent("pp-caller", owner.ID, []string{owner.ID}, "caller-task", "caller-message", "caller-summary")
	child := makeAgent("pp-child", owner.ID, []string{owner.ID, caller.ID}, "child-task", "child-message", "child-summary")
	grandchild := makeAgent("pp-grandchild", owner.ID, []string{owner.ID, caller.ID, child.ID}, "grandchild-task", "grandchild-message", "grandchild-summary")
	peer := makeAgent("pp-peer", member.ID, []string{member.ID}, "peer-task", "peer-message", "peer-summary")

	// Enable decisions and seed one open decision on both caller and peer so
	// include=decisions is exercised on both full and peer rows.
	setDecisionsExperiment(t, srv, true)
	convID := testEnsureConvForKey(t, s, proj.ID, "pp-decisions")
	seedDecision := func(ag *store.Agent) {
		decs, err := messages.NormalizeDecisions("decisions", decisionInputs(t, `[{"id":"d1","question":"Proceed?","choices":["yes","no"]}]`))
		require.NoError(t, err)
		_, err = s.CreateDecisionPrompt(ctx, &store.DecisionPromptInput{
			Message: &store.Message{
				ID:             api.NewUUID(),
				ProjectID:      proj.ID,
				Sender:         "agent:" + ag.Slug,
				SenderID:       ag.ID,
				Recipient:      "chat",
				ConversationID: convID,
				Channel:        "web",
				CreatedAt:      now,
			},
			Intro:          "Proceed?",
			AskerAgentID:   ag.ID,
			AskerAgentName: ag.Slug,
			Decisions:      decs,
		})
		require.NoError(t, err)
	}
	seedDecision(caller)
	seedDecision(peer)

	callerTok := srv.generateRecordedAgentToken(t, caller.ID, proj.ID, []AgentTokenScope{ScopeProjectRead}, nil)

	return &peerProjectionFixture{
		srv:        srv,
		store:      s,
		project:    proj,
		otherProj:  otherProj,
		owner:      owner,
		member:     member,
		caller:     caller,
		child:      child,
		grandchild: grandchild,
		peer:       peer,
		callerTok:  callerTok,
	}
}

func decodeAgentListRawItemsByID(t *testing.T, body []byte) map[string]map[string]json.RawMessage {
	t.Helper()
	var env struct {
		Agents []map[string]json.RawMessage `json:"agents"`
	}
	require.NoError(t, json.Unmarshal(body, &env), string(body))
	byID := make(map[string]map[string]json.RawMessage, len(env.Agents))
	for _, item := range env.Agents {
		var id string
		require.NoError(t, json.Unmarshal(item["id"], &id))
		byID[id] = item
	}
	return byID
}

func assertPeerRowProjected(t *testing.T, raw map[string]json.RawMessage, want *store.Agent, expectDecisions bool) {
	t.Helper()
	// Omitted fields must not appear on peer rows.
	omittedKeys := []string{
		"appliedConfig",
		"pendingConfig",
		"annotations",
		"taskSummary",
		"message",
		"startupWarnings",
		"exposedPorts",
		"reportedRuntime",
		"reportedImageDigest",
		"pinnedRuntimeTarget",
		"toolName",
		"connectionState",
		"runtimeState",
		"runtime",
		"runtimeBrokerId",
		"runtimeBrokerName",
		"ownerId",
		"image",
		"lastReincarnatedAt",
		"resolvedHarness",
		"harnessCapabilities",
		"authority",
		"cloudLogging",
		"harnessAuth",
		"workspacePlacement",
		"launch",
		"suspension",
	}
	for _, key := range omittedKeys {
		_, present := raw[key]
		assert.False(t, present, "peer row must omit %q (got %s)", key, string(raw[key]))
	}

	// Non-omitempty zero scalars must carry zero values.
	assert.Equal(t, "false", string(raw["detached"]))
	assert.Equal(t, "0", string(raw["stateVersion"]))
	assert.Equal(t, "0", string(raw["generation"]))

	// Allowlisted discovery and CLI operational fields must be preserved.
	presentKeys := []string{
		"id",
		"slug",
		"name",
		"template",
		"projectId",
		"project",
		"projectSlug",
		"labels",
		"phase",
		"activity",
		"suspendReason",
		"suspendPolicy",
		"containerStatus",
		"messageMode",
		"ancestry",
		"createdBy",
		"created",
		"updated",
		"lastActivityEvent",
		"lastSeen",
		"exitReason",
		"stalledFromActivity",
		"provisionedOnly",
		"deletion",
		"harnessConfig",
		"harness",
		"harnessVendor",
		"modelSize",
		"_capabilities",
	}
	for _, key := range presentKeys {
		_, present := raw[key]
		assert.True(t, present, "peer row must include allowlisted key %q", key)
	}

	var decoded AgentWithCapabilities
	b, err := json.Marshal(raw)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &decoded))
	assert.Equal(t, want.ID, decoded.ID)
	assert.Equal(t, want.Slug, decoded.Slug)
	assert.Equal(t, want.Name, decoded.Name)
	assert.Equal(t, want.Ancestry, decoded.Ancestry)
	assert.Equal(t, want.Labels, decoded.Labels)
	assert.Equal(t, want.ExitReason, decoded.ExitReason)
	assert.Equal(t, want.StalledFromActivity, decoded.StalledFromActivity)
	assert.Equal(t, "claude", decoded.HarnessConfig)
	assert.Equal(t, "claude", decoded.Harness)
	assert.Equal(t, "anthropic", decoded.HarnessVendor)
	assert.Equal(t, "medium", decoded.ModelSize)
	if expectDecisions {
		require.NotNil(t, decoded.Decisions, "peer row must preserve aggregate decisions counts")
		assert.Equal(t, api.AgentDecisionStateOpen, decoded.Decisions.State)
		assert.Equal(t, 1, decoded.Decisions.OpenCount)
	}
}

func assertFullRowPreserved(t *testing.T, raw map[string]json.RawMessage, want *store.Agent, wantTask, wantMsg, wantSummary string) {
	t.Helper()
	var decoded AgentWithCapabilities
	b, err := json.Marshal(raw)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &decoded))

	require.NotNil(t, decoded.AppliedConfig, "full row %s must retain appliedConfig", want.Slug)
	assert.Equal(t, wantTask, decoded.AppliedConfig.Task)
	assert.Equal(t, "creator-"+want.Slug, decoded.AppliedConfig.CreatorName)
	// Existing env redaction remains active on full rows for agent-JWT callers.
	assert.Empty(t, decoded.AppliedConfig.Env, "env redaction must still apply on full row %s", want.Slug)
	assert.Equal(t, wantMsg, decoded.Message)
	assert.Equal(t, wantSummary, decoded.TaskSummary)
	assert.Equal(t, map[string]string{"internal.note": "annotation-" + want.Slug}, decoded.Annotations)
	assert.Equal(t, []string{"startup-warn-" + want.Slug}, decoded.StartupWarnings)
	assert.Equal(t, want.OwnerID, decoded.OwnerID)
	assert.Equal(t, want.ToolName, decoded.ToolName)
	assert.Equal(t, want.Runtime, decoded.Runtime)
	assert.NotEmpty(t, decoded.ResolvedHarness, "full row %s with include=capabilities must retain resolvedHarness", want.Slug)
	assert.NotNil(t, decoded.HarnessCapabilities, "full row %s with include=capabilities must retain harnessCapabilities", want.Slug)
	assert.NotNil(t, decoded.Authority, "full row %s with include=authority must retain authority", want.Slug)
}

func TestListProjectAgents_AgentJWTPeerProjection_LegacyAndSorted(t *testing.T) {
	f := newPeerProjectionFixture(t)
	base := "/api/v1/projects/" + f.project.ID + "/agents"

	modes := []struct {
		name  string
		query string
	}{
		{"legacy", "include=capabilities,authority,decisions"},
		{"sorted_updated", "sort=updated&dir=desc&include=capabilities,authority,decisions"},
		{"sorted_created", "sort=created&dir=asc&include=capabilities,authority,decisions"},
		{"sorted_fit", "sort=updated&fit=500&include=capabilities,authority,decisions"},
	}

	for _, m := range modes {
		t.Run("agent_jwt_full_"+m.name, func(t *testing.T) {
			rec := doRequestWithAgentToken(t, f.srv, http.MethodGet, base+"?"+m.query, nil, f.callerTok)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			byID := decodeAgentListRawItemsByID(t, rec.Body.Bytes())
			require.Len(t, byID, 4, "all same-project agents must remain listed")

			assertFullRowPreserved(t, byID[f.caller.ID], f.caller, "caller-task", "caller-message", "caller-summary")
			assertFullRowPreserved(t, byID[f.child.ID], f.child, "child-task", "child-message", "child-summary")
			assertFullRowPreserved(t, byID[f.grandchild.ID], f.grandchild, "grandchild-task", "grandchild-message", "grandchild-summary")
			assertPeerRowProjected(t, byID[f.peer.ID], f.peer, true)
		})
	}

	for _, m := range []struct {
		name  string
		query string
	}{
		{"legacy_compact", "view=compact"},
		{"sorted_compact", "sort=updated&dir=desc&view=compact"},
	} {
		t.Run("agent_jwt_"+m.name, func(t *testing.T) {
			rec := doRequestWithAgentToken(t, f.srv, http.MethodGet, base+"?"+m.query, nil, f.callerTok)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			byID := decodeAgentListRawItemsByID(t, rec.Body.Bytes())
			require.Len(t, byID, 4)

			// Self and descendants keep creatorName and message in compact view.
			for _, ag := range []*store.Agent{f.caller, f.child, f.grandchild} {
				assert.Contains(t, byID[ag.ID], "creatorName")
				assert.Contains(t, byID[ag.ID], "message")
			}
			// Peer omits creatorName and message in compact view, while keeping badges.
			assert.NotContains(t, byID[f.peer.ID], "creatorName")
			assert.NotContains(t, byID[f.peer.ID], "message")
			assert.Contains(t, byID[f.peer.ID], "harnessVendor")
			assert.Contains(t, byID[f.peer.ID], "modelSize")
		})
	}

	t.Run("project_member_and_owner_and_uat_unchanged", func(t *testing.T) {
		uatKey, _, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(f.owner.ID), CreateTokenParams{
			UserID:   f.owner.ID,
			Name:     "pp-uat",
			Boundary: projectBoundary(f.project.ID),
			Scopes:   []string{"agent:list"},
		})
		require.NoError(t, err)

		checkUser := func(name string, recBody []byte) {
			byID := decodeAgentListRawItemsByID(t, recBody)
			require.Contains(t, byID, f.peer.ID, "%s must see peer", name)
			peerRaw := byID[f.peer.ID]
			assert.Contains(t, peerRaw, "appliedConfig", "%s must still receive peer appliedConfig", name)
			assert.Contains(t, peerRaw, "annotations", "%s must still receive peer annotations", name)
			assert.Contains(t, peerRaw, "taskSummary", "%s must still receive peer taskSummary", name)
			assert.Contains(t, peerRaw, "message", "%s must still receive peer message", name)
		}

		memberRec := doRequestAsUser(t, f.srv, f.member, http.MethodGet, base, nil)
		require.Equal(t, http.StatusOK, memberRec.Code, memberRec.Body.String())
		checkUser("member", memberRec.Body.Bytes())

		ownerRec := doRequestAsUser(t, f.srv, f.owner, http.MethodGet, base, nil)
		require.Equal(t, http.StatusOK, ownerRec.Code, ownerRec.Body.String())
		checkUser("owner", ownerRec.Body.Bytes())

		uatRec := doRequestWithUAT(t, f.srv, uatKey, http.MethodGet, base, nil)
		require.Equal(t, http.StatusOK, uatRec.Code, uatRec.Body.String())
		checkUser("uat", uatRec.Body.Bytes())
	})
}

func TestListAgentsGlobal_AgentJWTWithRoleBinding_ProjectsPeers(t *testing.T) {
	f := newPeerProjectionFixture(t)
	ctx := context.Background()

	listRole := createTestRoleDefinition(t, f.store, "pp-agent-list", store.RoleScopeProject, []string{"agent.list"})
	_, err := f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: listRole.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      f.caller.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.project.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		path string
	}{
		{"legacy_full", "/api/v1/agents?include=capabilities,authority,decisions"},
		{"sorted_full", "/api/v1/agents?sort=updated&dir=desc&include=capabilities,authority,decisions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequestWithAgentToken(t, f.srv, http.MethodGet, tc.path, nil, f.callerTok)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			byID := decodeAgentListRawItemsByID(t, rec.Body.Bytes())
			require.Len(t, byID, 4)

			assertFullRowPreserved(t, byID[f.caller.ID], f.caller, "caller-task", "caller-message", "caller-summary")
			assertFullRowPreserved(t, byID[f.child.ID], f.child, "child-task", "child-message", "child-summary")
			assertFullRowPreserved(t, byID[f.grandchild.ID], f.grandchild, "grandchild-task", "grandchild-message", "grandchild-summary")
			assertPeerRowProjected(t, byID[f.peer.ID], f.peer, true)
		})
	}

	t.Run("compact", func(t *testing.T) {
		rec := doRequestWithAgentToken(t, f.srv, http.MethodGet, "/api/v1/agents?view=compact", nil, f.callerTok)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		byID := decodeAgentListRawItemsByID(t, rec.Body.Bytes())
		require.Len(t, byID, 4)
		assert.Contains(t, byID[f.caller.ID], "creatorName")
		assert.Contains(t, byID[f.caller.ID], "message")
		assert.NotContains(t, byID[f.peer.ID], "creatorName")
		assert.NotContains(t, byID[f.peer.ID], "message")
	})
}

func TestListProjectAgents_AgentJWTPeerProjection_DeletedPeerPreservesDeletedAt(t *testing.T) {
	f := newPeerProjectionFixture(t)
	ctx := context.Background()

	markAgentSoftDeletedAt(t, ctx, f.store, f.peer.ID, time.Now().UTC())

	rec := doRequestWithAgentToken(t, f.srv, http.MethodGet,
		"/api/v1/projects/"+f.project.ID+"/agents?includeDeleted=true", nil, f.callerTok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	byID := decodeAgentListRawItemsByID(t, rec.Body.Bytes())
	require.Contains(t, byID, f.peer.ID, "soft-deleted peer must be returned when includeDeleted=true")
	peerRaw := byID[f.peer.ID]

	assert.NotContains(t, peerRaw, "appliedConfig")
	assert.NotContains(t, peerRaw, "annotations")
	assert.NotContains(t, peerRaw, "taskSummary")
	assert.NotContains(t, peerRaw, "message")

	var decoded AgentWithCapabilities
	b, err := json.Marshal(peerRaw)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &decoded))
	assert.False(t, decoded.DeletedAt.IsZero(), "soft-deleted peer must retain deletedAt")
}

func TestListProjectAgents_AgentJWTPeerProjection_SingleAgentGetUnchanged(t *testing.T) {
	f := newPeerProjectionFixture(t)

	for _, pair := range []struct {
		name        string
		peerPath    string
		missingPath string
	}{
		{
			name:        "project_route",
			peerPath:    "/api/v1/projects/" + f.project.ID + "/agents/" + f.peer.Slug,
			missingPath: "/api/v1/projects/" + f.project.ID + "/agents/does-not-exist-xyz",
		},
		{
			name:        "global_route",
			peerPath:    "/api/v1/agents/" + f.peer.Slug,
			missingPath: "/api/v1/agents/does-not-exist-xyz",
		},
	} {
		t.Run(pair.name, func(t *testing.T) {
			peerRec := doRequestWithAgentToken(t, f.srv, http.MethodGet, pair.peerPath, nil, f.callerTok)
			missingRec := doRequestWithAgentToken(t, f.srv, http.MethodGet, pair.missingPath, nil, f.callerTok)
			assert.Equal(t, http.StatusNotFound, peerRec.Code, peerRec.Body.String())
			assert.Equal(t, http.StatusNotFound, missingRec.Code, missingRec.Body.String())
			assert.JSONEq(t, missingRec.Body.String(), peerRec.Body.String())
		})
	}

	for _, ag := range []*store.Agent{f.caller, f.child, f.grandchild} {
		rec := doRequestWithAgentToken(t, f.srv, http.MethodGet,
			"/api/v1/projects/"+f.project.ID+"/agents/"+ag.Slug, nil, f.callerTok)
		assert.Equal(t, http.StatusOK, rec.Code, "GET %s must still succeed: %s", ag.Slug, rec.Body.String())
	}
}
