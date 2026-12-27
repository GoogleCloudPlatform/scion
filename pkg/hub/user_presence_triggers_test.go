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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func doUserPresenceTriggerRequest(
	t *testing.T,
	srv *Server,
	ident Identity,
	method, path string,
	body any,
) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	ctx := contextWithIdentity(req.Context(), ident)
	if ident != nil {
		if ident.Type() == "agent" {
			ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindAgentJWT})
		} else {
			ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive})
		}
	}
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func TestUserPresenceTriggers_AuthoringCapsSelfTargetAuditAndFireAuthz(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	// Seed admin, member userA, and two agents in proj1, plus an unrelated proj2.
	adminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin-pt@example.com",
		DisplayName: "Admin PT",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	userA := &store.User{
		ID:          uuid.NewString(),
		Email:       "usera-pt@example.com",
		DisplayName: "User A PT",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	outsider := &store.User{
		ID:          uuid.NewString(),
		Email:       "outsider-pt@example.com",
		DisplayName: "Outsider PT",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	for _, u := range []*store.User{adminUser, userA, outsider} {
		require.NoError(t, st.CreateUser(ctx, u))
	}

	proj1 := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Presence Trigger Proj 1",
		Slug:    "pt-proj-1-" + uuid.NewString()[:6],
		OwnerID: adminUser.ID,
	}
	proj2 := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Presence Trigger Proj 2",
		Slug:    "pt-proj-2-" + uuid.NewString()[:6],
		OwnerID: adminUser.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj1))
	require.NoError(t, st.CreateProject(ctx, proj2))

	ownerProjRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	rbA := &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: ownerProjRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userA.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj1.ID,
	}
	_, err = st.CreateRoleBinding(ctx, rbA)
	require.NoError(t, err)

	agent1 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "agent-pt-1",
		Name:      "agent-pt-1",
		ProjectID: proj1.ID,
		OwnerID:   userA.ID,
		Phase:     "running",
	}
	agent2 := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "agent-pt-2",
		Name:      "agent-pt-2",
		ProjectID: proj1.ID,
		OwnerID:   userA.ID,
		Phase:     "running",
	}
	for _, ag := range []*store.Agent{agent1, agent2} {
		require.NoError(t, st.CreateAgent(ctx, ag))
	}

	userAIdent := NewAuthenticatedUser(userA.ID, userA.Email, userA.DisplayName, store.UserRoleMember, "")
	agent1Ident := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: agent1.ID},
		ProjectID: proj1.ID,
		Scopes:    []AgentTokenScope{ScopeProjectRead, ScopeAgentNotify},
	}}

	triggersURL := "/api/v1/projects/" + proj1.ID + "/triggers"

	// 1. Default OFF: hub.presence_triggers disabled rejects authoring (Hub-admin global disable).
	setServerExperimentDefault(t, srv, experiments.Triggers, true)
	setServerExperimentDefault(t, srv, experiments.UserPresence, true)
	setServerExperimentDefault(t, srv, experiments.PresenceTriggers, false)

	rec := doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodPost, triggersURL, map[string]any{
		"name":   "presence-off",
		"source": map[string]any{"kind": store.TriggerSourceKindUserPresence},
		"match":  map[string]any{"types": []string{"user_presence.online"}},
		"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "User is back"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Enable hub.presence_triggers.
	setServerExperimentDefault(t, srv, experiments.PresenceTriggers, true)

	// 2. Permanent non-dispatch message-only cap on CREATE:
	//    - non-message actions (dispatch_agent, exec) rejected
	//    - dispatch-class message (offline="start") rejected
	//    - wake=true message rejected
	//    - mismatched source.id rejected
	badCreateCases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "dispatch_agent_rejected",
			body: map[string]any{
				"name":   "bad-dispatch",
				"source": map[string]any{"kind": store.TriggerSourceKindUserPresence},
				"match":  map[string]any{"types": []string{"user_presence.online"}},
				"action": map[string]any{"type": "dispatch_agent", "agentName": "spawned", "task": "hello"},
			},
		},
		{
			name: "exec_rejected",
			body: map[string]any{
				"name":   "bad-exec",
				"source": map[string]any{"kind": store.TriggerSourceKindUserPresence},
				"match":  map[string]any{"types": []string{"user_presence.online"}},
				"action": map[string]any{"type": "exec", "agentId": agent1.ID, "command": []string{"echo", "hi"}},
			},
		},
		{
			name: "offline_start_message_rejected",
			body: map[string]any{
				"name":   "bad-offline-start",
				"source": map[string]any{"kind": store.TriggerSourceKindUserPresence},
				"match":  map[string]any{"types": []string{"user_presence.online"}},
				"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "hi", "offline": "start"},
			},
		},
		{
			name: "wake_message_rejected",
			body: map[string]any{
				"name":   "bad-wake",
				"source": map[string]any{"kind": store.TriggerSourceKindUserPresence},
				"match":  map[string]any{"types": []string{"user_presence.online"}},
				"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "hi", "wake": true},
			},
		},
		{
			name: "cross_project_source_id_rejected",
			body: map[string]any{
				"name":   "bad-source-id",
				"source": map[string]any{"kind": store.TriggerSourceKindUserPresence, "id": proj2.ID},
				"match":  map[string]any{"types": []string{"user_presence.online"}},
				"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "hi"},
			},
		},
	}
	for _, tc := range badCreateCases {
		t.Run("create_"+tc.name, func(t *testing.T) {
			r := doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodPost, triggersURL, tc.body)
			assert.Equal(t, http.StatusBadRequest, r.Code, "body=%s", r.Body.String())
		})
	}

	// 3. Valid non-dispatch message trigger creation succeeds.
	rec = doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodPost, triggersURL, map[string]any{
		"name":   "user-back-notify",
		"source": map[string]any{"kind": store.TriggerSourceKindUserPresence},
		"match":  map[string]any{"types": []string{"user_presence.online"}},
		"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "User is online"},
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body=%s", rec.Body.String())
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)

	// 4. Permanent non-dispatch message-only cap on UPDATE:
	//    rejects dispatch_agent, offline="start", and wake=true.
	badUpdateCases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "dispatch_agent_rejected",
			body: map[string]any{
				"action": map[string]any{"type": "dispatch_agent", "agentName": "spawned", "task": "hello"},
			},
		},
		{
			name: "offline_start_rejected",
			body: map[string]any{
				"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "hi", "offline": "start"},
			},
		},
		{
			name: "wake_rejected",
			body: map[string]any{
				"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "hi", "wake": true},
			},
		},
	}
	for _, tc := range badUpdateCases {
		t.Run("update_"+tc.name, func(t *testing.T) {
			r := doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodPatch, triggersURL+"/"+created.ID, tc.body)
			assert.Equal(t, http.StatusBadRequest, r.Code, "body=%s", r.Body.String())
		})
	}

	// Valid non-dispatch message update succeeds.
	rec = doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodPatch, triggersURL+"/"+created.ID, map[string]any{
		"action": map[string]any{"type": "message", "agentId": agent2.ID, "message": "Updated online notice"},
	})
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	// 5. AgentCallerSelfTargetOnly on CREATE:
	//    agent1 targeting agent2 -> 403; agent1 targeting agent1 -> 201.
	rec = doUserPresenceTriggerRequest(t, srv, agent1Ident, http.MethodPost, triggersURL, map[string]any{
		"name":   "agent-cross-target",
		"source": map[string]any{"kind": store.TriggerSourceKindUserPresence},
		"match":  map[string]any{"types": []string{"user_presence.online"}},
		"action": map[string]any{"type": "message", "agentId": agent2.ID, "message": "Not self"},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())

	rec = doUserPresenceTriggerRequest(t, srv, agent1Ident, http.MethodPost, triggersURL, map[string]any{
		"name":   "agent-self-target",
		"source": map[string]any{"kind": store.TriggerSourceKindUserPresence},
		"match":  map[string]any{"types": []string{"user_presence.online"}},
		"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "Self only"},
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body=%s", rec.Body.String())
	var agentTrigger struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &agentTrigger))
	require.NotEmpty(t, agentTrigger.ID)

	// 5b. AgentCallerSelfTargetOnly on UPDATE: grant agent1 direct rule authoring
	// (trigger.update + rule.author_direct with hub.rule_proposals enabled) and
	// verify PATCH targeting agent2 is still 403 while PATCH targeting agent1 succeeds.
	setServerExperimentDefault(t, srv, experiments.RuleProposals, true)
	agentUpdateRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "agent-direct-trigger-update-" + uuid.NewString()[:6],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"trigger.update", permissionRuleAuthorDirect},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: agentUpdateRole.ID,
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      agent1.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj1.ID,
	})
	require.NoError(t, err)

	rec = doUserPresenceTriggerRequest(t, srv, agent1Ident, http.MethodPatch, triggersURL+"/"+agentTrigger.ID, map[string]any{
		"action": map[string]any{"type": "message", "agentId": agent2.ID, "message": "Try retarget"},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())

	rec = doUserPresenceTriggerRequest(t, srv, agent1Ident, http.MethodPatch, triggersURL+"/"+agentTrigger.ID, map[string]any{
		"action": map[string]any{"type": "message", "agentId": agent1.ID, "message": "Still self"},
	})
	assert.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	setServerExperimentDefault(t, srv, experiments.RuleProposals, false)

	// 6. Fire-time SourceAuthorizer (authorizeUserPresenceEventSource):
	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj1.ID,
		SourceKind: store.TriggerSourceKindUserPresence,
		SourceID:   proj1.ID,
		Type:       "user_presence.online",
		Subject:    "user:" + userA.ID,
		Attributes: map[string]string{
			"user_id":        userA.ID,
			"edge":           "online",
			"previous_state": "offline",
			"current_state":  "online",
		},
	}
	ok, err := authorizeUserPresenceEventSource(ctx, srv, ev)
	require.NoError(t, err)
	assert.True(t, ok, "active shared_projects member must be authorized")

	// Cross-project user (outsider) -> denied.
	evOutsider := *ev
	evOutsider.Attributes = map[string]string{"user_id": outsider.ID}
	ok, err = authorizeUserPresenceEventSource(ctx, srv, &evOutsider)
	require.NoError(t, err)
	assert.False(t, ok, "non-member must be denied")

	// users_only -> denied.
	uA, err := st.GetUser(ctx, userA.ID)
	require.NoError(t, err)
	uA.Preferences = &store.UserPreferences{Presence: &store.PresencePreference{Visibility: store.PresenceVisibilityUsersOnly}}
	require.NoError(t, st.UpdateUser(ctx, uA))
	ok, err = authorizeUserPresenceEventSource(ctx, srv, ev)
	require.NoError(t, err)
	assert.False(t, ok, "users_only user must be denied at fire time")

	// hidden -> denied.
	uA.Preferences.Presence.Visibility = store.PresenceVisibilityHidden
	require.NoError(t, st.UpdateUser(ctx, uA))
	ok, err = authorizeUserPresenceEventSource(ctx, srv, ev)
	require.NoError(t, err)
	assert.False(t, ok, "hidden user must be denied at fire time")

	// Restore shared_projects, then suspend -> denied.
	uA.Preferences.Presence.Visibility = store.PresenceVisibilitySharedProjects
	uA.Status = store.UserStatusSuspended
	require.NoError(t, st.UpdateUser(ctx, uA))
	ok, err = authorizeUserPresenceEventSource(ctx, srv, ev)
	require.NoError(t, err)
	assert.False(t, ok, "suspended user must be denied at fire time")

	// Restore active, then disable hub.presence_triggers -> denied.
	uA.Status = store.UserStatusActive
	require.NoError(t, st.UpdateUser(ctx, uA))
	setServerExperimentDefault(t, srv, experiments.PresenceTriggers, false)
	ok, err = authorizeUserPresenceEventSource(ctx, srv, ev)
	require.NoError(t, err)
	assert.False(t, ok, "disabled hub.presence_triggers must fail closed at fire time")
	setServerExperimentDefault(t, srv, experiments.PresenceTriggers, true)

	// 7. Fire-time CheckRecordedAuthority (checkUserPresenceTriggerRecordedAuthority):
	storedUserTr, err := st.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	refusal, err := (serverTriggerCore{srv: srv}).CheckRecordedAuthority(ctx, storedUserTr)
	require.NoError(t, err)
	assert.Empty(t, refusal, "active project member trigger must pass CheckRecordedAuthority")

	storedAgentTr, err := st.GetTrigger(ctx, agentTrigger.ID)
	require.NoError(t, err)
	refusal, err = (serverTriggerCore{srv: srv}).CheckRecordedAuthority(ctx, storedAgentTr)
	require.NoError(t, err)
	assert.Empty(t, refusal, "self-targeted agent trigger in good standing must pass CheckRecordedAuthority")

	// Tampered non-self-target agent trigger -> refused at fire time.
	tamperedAgentTr := *storedAgentTr
	tamperedAgentTr.Actions = []store.TriggerAction{{
		Type:    store.TriggerActionMessage,
		Payload: `{"agentId":"` + agent2.ID + `","message":"tampered"}`,
	}}
	refusal, err = (serverTriggerCore{srv: srv}).CheckRecordedAuthority(ctx, &tamperedAgentTr)
	require.NoError(t, err)
	assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, refusal)

	// Tampered dispatch-class message trigger -> refused at fire time.
	tamperedDispatchTr := *storedUserTr
	tamperedDispatchTr.Actions = []store.TriggerAction{{
		Type:    store.TriggerActionMessage,
		Payload: `{"agentId":"` + agent1.ID + `","message":"tampered","offline":"start"}`,
	}}
	refusal, err = (serverTriggerCore{srv: srv}).CheckRecordedAuthority(ctx, &tamperedDispatchTr)
	require.NoError(t, err)
	assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, refusal)

	// Removing userA's project membership -> userA loses ActionRead -> refused at fire time.
	require.NoError(t, st.DeleteRoleBinding(ctx, rbA.ID))
	refusal, err = (serverTriggerCore{srv: srv}).CheckRecordedAuthority(ctx, storedUserTr)
	require.NoError(t, err)
	assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, refusal)

	// Restore membership for enqueue test.
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: ownerProjRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userA.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj1.ID,
	})
	require.NoError(t, err)

	// 8. Projects with zero active user_presence triggers persist zero
	// trigger_events rows; projects with an active user_presence trigger
	// enqueue the content-free user_presence.online event.
	// Give userA membership in proj2 (which has zero user_presence triggers).
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: ownerProjRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userA.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj2.ID,
	})
	require.NoError(t, err)

	_, err = srv.PresenceService().UpsertLease(ctx, userA.ID, "browser-e2e", store.PresenceStateActive, 1)
	require.NoError(t, err)

	evListProj2, err := st.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  proj2.ID,
		SourceKind: store.TriggerSourceKindUserPresence,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, evListProj2.Items, "project with zero active user_presence triggers must persist zero events")

	evList, err := st.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  proj1.ID,
		SourceKind: store.TriggerSourceKindUserPresence,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evList.Items, 1)
	presenceEventID := evList.Items[0].ID
	assert.Equal(t, "user_presence.online", evList.Items[0].Type)
	assert.Equal(t, proj1.ID, evList.Items[0].SourceID)
	assert.Equal(t, "user:"+userA.ID, evList.Items[0].Subject)
	assert.Equal(t, map[string]string{
		"user_id":        userA.ID,
		"edge":           "online",
		"previous_state": "offline",
		"current_state":  "online",
	}, evList.Items[0].Attributes)
	assert.Empty(t, evList.Items[0].Payload)

	// 8b. Stored user_presence events are excluded from GET /trigger-events,
	// return 404 on GET /trigger-events/{id}, and return 404 on
	// POST /triggers/simulate with eventId.
	eventsURL := "/api/v1/projects/" + proj1.ID + "/trigger-events"
	rec = doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodGet, eventsURL, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	var listResp struct {
		Events     []json.RawMessage `json:"events"`
		TotalCount int               `json:"totalCount"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Empty(t, listResp.Events, "ListTriggerEvents must exclude user_presence events")
	assert.Zero(t, listResp.TotalCount)

	rec = doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodGet, eventsURL+"?source=user_presence", nil)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	assert.Empty(t, listResp.Events, "ListTriggerEvents?source=user_presence must return empty list")
	assert.Zero(t, listResp.TotalCount)

	rec = doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodGet, eventsURL+"/"+presenceEventID, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "GetTriggerEvent must return 404 for user_presence events")

	simulateURL := "/api/v1/projects/" + proj1.ID + "/triggers/simulate"
	rec = doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodPost, simulateURL, map[string]any{
		"eventId": presenceEventID,
	})
	assert.Equal(t, http.StatusNotFound, rec.Code, "SimulateTriggers by eventId must return 404 for user_presence events")

	// 8c. validateUserPresenceTriggerSourceChangeWithoutActions fails closed on
	// malformed JSON payloads.
	badJSONRec := httptest.NewRecorder()
	assert.False(t, validateUserPresenceTriggerSourceChangeWithoutActions(
		badJSONRec,
		httptest.NewRequest(http.MethodPatch, triggersURL, nil),
		store.TriggerSourceKindWebhook,
		nil,
		[]store.TriggerAction{{Type: store.TriggerActionMessage, Payload: "{not-json"}},
	))
	assert.Equal(t, http.StatusBadRequest, badJSONRec.Code)

	// 9. Delete trigger and verify metadata-only audit logs for create, update, delete (SEC-8).
	rec = doUserPresenceTriggerRequest(t, srv, userAIdent, http.MethodDelete, triggersURL+"/"+created.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, "body=%s", rec.Body.String())

	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: created.ID, Limit: 20})
	require.NoError(t, err)
	seenTypes := map[string]bool{}
	for _, a := range audits {
		seenTypes[a.MutationType] = true
		assert.NotContains(t, a.AfterSummary, "User is online", "audit summary must be metadata-only")
		assert.NotContains(t, a.AfterSummary, "Updated online notice", "audit summary must be metadata-only")
		if a.MutationType == triggerhandlers.TriggerMutationTypeCreate || a.MutationType == triggerhandlers.TriggerMutationTypeUpdate {
			assert.Contains(t, a.AfterSummary, `"source_kind":"user_presence"`)
		}
	}
	assert.True(t, seenTypes[triggerhandlers.TriggerMutationTypeCreate], "create audit must be recorded")
	assert.True(t, seenTypes[triggerhandlers.TriggerMutationTypeUpdate], "update audit must be recorded")
	assert.True(t, seenTypes[mutationTypeTriggerDelete], "delete audit must be recorded")

	// Avoid unused time import if needed; verify OccurredAt is recent.
	assert.False(t, evList.Items[0].OccurredAt.Before(time.Now().Add(-1*time.Minute)))
}
