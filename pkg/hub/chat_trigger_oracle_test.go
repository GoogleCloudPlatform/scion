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
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setChatTriggerExperimentsForTest(t *testing.T, srv *Server, triggersOn, chatTriggersOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.Triggers:
			e.Default = triggersOn
		case experiments.ChatTriggers:
			e.Default = chatTriggersOn
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	srv.reconcileTriggerDrainer(context.Background())
}

func newChatTriggerOracleServer(t *testing.T) (*Server, store.Store, *store.Project, *store.Project, *store.User, *store.User, *store.User) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s := testServer(t)

	if srv.webChatStore == nil {
		dbProvider, ok := s.(interface{ DB() *sql.DB })
		require.True(t, ok)
		wcs := NewWebChatStore(dbProvider.DB(), "sqlite")
		require.NoError(t, wcs.Init())
		srv.SetWebChatStore(wcs)
	}

	setChatTriggerExperimentsForTest(t, srv, true, true)

	owner := &store.User{ID: uuid.NewString(), Email: "owner@example.com", DisplayName: "Owner", Role: store.UserRoleMember, Status: "active", Created: now}
	viewer := &store.User{ID: uuid.NewString(), Email: "viewer@example.com", DisplayName: "Viewer", Role: store.UserRoleMember, Status: "active", Created: now}
	outsider := &store.User{ID: uuid.NewString(), Email: "outsider@example.com", DisplayName: "Outsider", Role: store.UserRoleMember, Status: "active", Created: now}
	for _, u := range []*store.User{owner, viewer, outsider} {
		require.NoError(t, s.CreateUser(ctx, u))
	}

	projA := &store.Project{ID: uuid.NewString(), Name: "Proj A", Slug: "proj-a", OwnerID: owner.ID}
	projB := &store.Project{ID: uuid.NewString(), Name: "Proj B", Slug: "proj-b", OwnerID: owner.ID}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))

	bindRole := func(projectID, userID, roleName string) {
		rd, rErr := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, rErr)
		_, rErr = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        owner.ID,
			CreatedAt:        now,
		})
		require.NoError(t, rErr)
	}

	bindRole(projA.ID, owner.ID, store.ProjectRoleAdmin)
	bindRole(projA.ID, outsider.ID, store.ProjectRoleAdmin)
	bindRole(projA.ID, viewer.ID, store.ProjectRoleViewer)
	bindRole(projB.ID, owner.ID, store.ProjectRoleAdmin)

	return srv, s, projA, projB, owner, viewer, outsider
}

func doChatTriggerOracleReq(t *testing.T, srv *Server, user *store.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	ident := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "session")
	req = req.WithContext(contextWithIdentity(req.Context(), ident))
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)
	return rr
}

type countingChatTriggerStore struct {
	store.Store
	bindingLookups atomic.Int64
	convLookups    atomic.Int64
}

func (c *countingChatTriggerStore) GetChatTriggerBindingByConversation(ctx context.Context, conversationID string) (*store.ChatTriggerBinding, error) {
	c.bindingLookups.Add(1)
	return c.Store.GetChatTriggerBindingByConversation(ctx, conversationID)
}

func (c *countingChatTriggerStore) GetConversation(ctx context.Context, id string) (*store.Conversation, error) {
	c.convLookups.Add(1)
	return c.Store.GetConversation(ctx, id)
}

// TestChatTriggerFlagOff_ZeroStoreReadsAndRoutes404 pins triggers-arch GO #2:
// when hub.chat_triggers is off (even with hub.triggers on), binding routes
// answer 404 and emitChatTriggerEvent performs zero store reads.
func TestChatTriggerFlagOff_ZeroStoreReadsAndRoutes404(t *testing.T) {
	srv, baseStore, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	setChatTriggerExperimentsForTest(t, srv, true, false)

	bindPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat/bindings"
	rr := doChatTriggerOracleReq(t, srv, owner, http.MethodGet, bindPath, nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPath, map[string]any{"conversationId": uuid.NewString()})
	assert.Equal(t, http.StatusNotFound, rr.Code)

	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, bindPath+"/"+uuid.NewString(), nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// Construct a separate Server wrapping a counting store with hub.chat_triggers off
	// and verify emitChatTriggerEvent performs zero store reads.
	cs := &countingChatTriggerStore{Store: baseStore}
	flagOffSrv := &Server{
		store:       cs,
		experiments: srv.experiments,
	}
	flagOffSrv.emitChatTriggerEvent(context.Background(), chatTriggerEmitInput{
		ProjectID:      projA.ID,
		ConversationID: uuid.NewString(),
		MessageID:      uuid.NewString(),
		Body:           "should not read store",
		SenderKind:     "user",
		SenderID:       owner.ID,
	})
	assert.Equal(t, int64(0), cs.bindingLookups.Load(), "hub.chat_triggers off must perform zero binding lookups")
	assert.Equal(t, int64(0), cs.convLookups.Load(), "hub.chat_triggers off must perform zero conversation lookups")
}

// TestChatTriggerBinding_AuthzMatrix is the R4-1 oracle test for conversation
// binding authorization (r4-typed-trigger-env-design.v1.md §3.4 + A1.1/A1.4 + GO #3):
//   - participant with trigger.create in conversation's project -> 201 Created, listable, deletable
//   - participant without trigger.create -> 403 Forbidden
//   - non-participant with trigger.create -> 403 Forbidden on POST
//   - agent principal -> 403 Forbidden on POST/DELETE
//   - cross-project binding (project != conversation.project_id [D3]) -> 400 refused
//   - direct (1:1) conversation -> 409 conversation_not_bindable
//   - unknown binding on DELETE -> 404
//   - non-participant holding project trigger.delete -> 204 on DELETE (GO #3)
func TestChatTriggerBinding_AuthzMatrix(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	srv, s, projA, projB, owner, viewer, outsider := newChatTriggerOracleServer(t)

	groupConv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":ops-group",
		ProjectID:   &projA.ID,
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, groupConv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: groupConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		Role:           "member",
		JoinedAt:       now,
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: groupConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    viewer.ID,
		Role:           "member",
		JoinedAt:       now,
	}))

	directConv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: "dm:user:" + owner.ID + ":user:" + viewer.ID,
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, directConv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: directConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		Role:           "member",
		JoinedAt:       now,
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: directConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    viewer.ID,
		Role:           "member",
		JoinedAt:       now,
	}))

	bindPathA := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat/bindings"
	bindPathB := "/api/v1/projects/" + projB.ID + "/trigger-sources/chat/bindings"

	// 1. Participant without trigger.create -> 403.
	rr := doChatTriggerOracleReq(t, srv, viewer, http.MethodPost, bindPathA, map[string]any{"conversationId": groupConv.ID})
	assert.Equal(t, http.StatusForbidden, rr.Code, "participant without trigger.create must be refused 403; body=%s", rr.Body.String())

	// 2. Non-participant with trigger.create -> 403.
	rr = doChatTriggerOracleReq(t, srv, outsider, http.MethodPost, bindPathA, map[string]any{"conversationId": groupConv.ID})
	assert.Equal(t, http.StatusForbidden, rr.Code, "non-participant with trigger.create must be refused 403; body=%s", rr.Body.String())

	// 3. Agent principal -> 403 on POST and DELETE (triggers-arch GO #3).
	agIdent := &agentIdentityWrapper{
		AgentTokenClaims: &AgentTokenClaims{
			ProjectID: projA.ID,
			Scopes:    []AgentTokenScope{ScopeAgentNotify},
		},
	}
	agIdent.Subject = uuid.NewString()
	{
		var buf bytes.Buffer
		require.NoError(t, json.NewEncoder(&buf).Encode(map[string]any{"conversationId": groupConv.ID}))
		req := httptest.NewRequest(http.MethodPost, bindPathA, &buf)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(), agIdent))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, "agent principal must be refused 403 on bind; body=%s", rec.Body.String())
	}

	// 4. Cross-project binding [D3]: projB != groupConv.ProjectID (projA) -> 400.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathB, map[string]any{"conversationId": groupConv.ID})
	assert.Equal(t, http.StatusBadRequest, rr.Code, "cross-project binding must be refused 400; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "conversation_project_mismatch")

	// 5. Direct conversation -> 409 conversation_not_bindable (A1.1).
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathA, map[string]any{"conversationId": directConv.ID})
	assert.Equal(t, http.StatusConflict, rr.Code, "direct conversation must be refused 409; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "conversation_not_bindable")

	// 6. Participant with trigger.create in conversation's project -> 201 Created.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathA, map[string]any{"conversationId": groupConv.ID})
	require.Equal(t, http.StatusCreated, rr.Code, "authorized participant must bind group conversation; body=%s", rr.Body.String())

	// 7. List bindings returns the bound conversation.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodGet, bindPathA, nil)
	require.Equal(t, http.StatusOK, rr.Code, "list bindings must return 200; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), groupConv.ID)

	// 8. Delete unknown binding -> 404.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, bindPathA+"/"+uuid.NewString(), nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// 9. Non-participant project admin (lacks trigger.delete) -> 403 on DELETE;
	// non-participant project owner (holds trigger.delete) -> 204 (GO #3).
	rr = doChatTriggerOracleReq(t, srv, outsider, http.MethodDelete, bindPathA+"/"+groupConv.ID, nil)
	assert.Equal(t, http.StatusForbidden, rr.Code, "non-participant lacking trigger.delete must be refused 403; body=%s", rr.Body.String())

	projOwner := &store.User{ID: uuid.NewString(), Email: "proj-owner@example.com", DisplayName: "Proj Owner", Role: store.UserRoleMember, Status: "active", Created: now}
	require.NoError(t, s.CreateUser(ctx, projOwner))
	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      projOwner.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projA.ID,
		CreatedBy:        owner.ID,
		CreatedAt:        now,
	})
	require.NoError(t, err)

	rr = doChatTriggerOracleReq(t, srv, projOwner, http.MethodDelete, bindPathA+"/"+groupConv.ID, nil)
	assert.Equal(t, http.StatusNoContent, rr.Code, "non-participant project owner holding trigger.delete must unbind; body=%s", rr.Body.String())
}

// TestChatTriggerEmission_Invariants is the R4-1 oracle + e2e test for group
// conversation post-persist emission, facts snapshot [D1], persisted Msg [D2],
// self-delivery skip (#9950), include_agent_messages prefilter, typed v3
// evaluation, and unbind association-auth refusal (GO #3).
func TestChatTriggerEmission_Invariants(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	srv, s, projA, _, owner, viewer, _ := newChatTriggerOracleServer(t)

	topicID := "topic-" + uuid.NewString()[:8]
	groupConv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":" + topicID,
		ProjectID:   &projA.ID,
		DriftState:  "active",
	}
	require.NoError(t, s.CreateConversation(ctx, groupConv))
	require.NoError(t, srv.webChatStore.CreateTopic(ctx, WebChatTopic{
		ID:             topicID,
		ProjectID:      projA.ID,
		Name:           "deploy-room",
		ConversationID: groupConv.ID,
		CreatedBy:      owner.ID,
		CreatedAt:      now,
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: groupConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    owner.ID,
		Role:           "member",
		JoinedAt:       now,
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID:             uuid.NewString(),
		ConversationID: groupConv.ID,
		PrincipalKind:  "user",
		PrincipalID:    viewer.ID,
		Role:           "member",
		JoinedAt:       now,
	}))

	sendPath := "/api/v1/chat/conversations/" + topicID + "/messages"

	// 1. Unbound conversation: posting emits zero trigger_events.
	rr := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, sendPath, map[string]any{
		"content": "hello unbound",
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, rr.Code, "unbound group send must succeed; body=%s", rr.Body.String())

	evs, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	assert.Empty(t, evs.Items, "unbound conversation must emit zero trigger_events")

	// 2. Bind conversation and post a message with an @email mention [D2].
	bindPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat/bindings"
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPath, map[string]any{
		"conversationId": groupConv.ID,
	})
	require.Equal(t, http.StatusCreated, rr.Code, "binding must succeed; body=%s", rr.Body.String())

	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, sendPath, map[string]any{
		"content": "ping @" + viewer.Email + " deploy ready",
	})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, rr.Code, "bound group send must succeed; body=%s", rr.Body.String())

	evs, err = s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: "chat"}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	require.Len(t, evs.Items, 1, "bound group conversation post must emit exactly 1 chat trigger_events row")
	userEv := evs.Items[0]
	assert.Equal(t, "chat", userEv.SourceKind)
	assert.Equal(t, groupConv.ID, userEv.SourceID)
	assert.Equal(t, "chat.message.text", userEv.Type)
	assert.Equal(t, "chat:"+groupConv.ID, userEv.Subject)
	assert.Equal(t, "user", userEv.Origin)
	require.NotEmpty(t, userEv.Facts, "facts snapshot must be persisted [D1]")

	// [D1]: facts snapshot deserializes cleanly via UnmarshalTriggerChatSnapshot and contains only projected fields.
	snapObjs, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(userEv.Facts))
	require.NoError(t, err)
	require.Contains(t, snapObjs, "message")
	require.Contains(t, snapObjs, "actor")
	assert.NotContains(t, snapObjs, "recipient", "opposite-end key must never appear in snapshot")

	// 3. Evaluate the emitted user event through trigger.Evaluate with typed v3 rule!
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	userRuleTr := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  projA.ID,
		Name:       "user-text-rule",
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   groupConv.ID,
		MatchTypes: []string{"chat.message.text"},
		MatchRules: []store.TriggerMatchRule{
			{Dialect: "cel", Expr: `event.message.kind == "text" && event.actor.kind == "user"`},
		},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"targetAgentId":"ag-1","message":"matched"}`,
		Status:        store.TriggerStatusActive,
	}
	evalRes, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:       trigger.FireEventFromStored(&userEv, nil),
		StoredEvent: &userEv,
		Triggers:    []*store.Trigger{userRuleTr},
		Mode:        trigger.EvalDryRun,
	}, trigger.EvalDeps{
		Rules:            rules,
		Experiment:       srv.experimentEnabled,
		SourceAuthorizer: &hubChatSourceAuthorizerForTest{srv: srv},
	})
	require.NoError(t, err)
	require.Len(t, evalRes.Candidates, 1)
	assert.Equal(t, trigger.CandidateOutcomeMatched, evalRes.Candidates[0].Outcome, "typed v3 rule must match emitted user event")

	// 4. Self-delivery skip (#9950): same agent sender & recipient, non-delegated -> 0 new events.
	agentID := uuid.NewString()
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      projA.ID,
		ConversationID: groupConv.ID,
		MessageID:      uuid.NewString(),
		Body:           "self loop",
		SenderKind:     "agent",
		SenderID:       agentID,
		SenderSlug:     "bot-1",
		RecipientKind:  "agent",
		RecipientID:    agentID,
		Delegated:      false,
	})
	evsAfterSelf, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: "chat"}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	assert.Len(t, evsAfterSelf.Items, 1, "#9950 self-delivery must emit zero events")

	// 5. Agent-sent message: stored with origin="agent", excluded by default, matched when includeAgentMessages=true.
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projA.ID,
		ConversationID:  groupConv.ID,
		MessageID:       uuid.NewString(),
		Body:            "agent status update",
		SenderKind:      "agent",
		SenderID:        agentID,
		SenderSlug:      "bot-1",
		SenderProjectID: projA.ID,
	})
	evsAfterAgent, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: "chat"}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	require.Len(t, evsAfterAgent.Items, 2, "agent-sent message on bound conversation must be stored")

	var agentEv store.TriggerEvent
	for _, item := range evsAfterAgent.Items {
		if item.Origin == "agent" {
			agentEv = item
		}
	}
	require.Equal(t, "agent", agentEv.Origin)

	trDefaultOff := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            projA.ID,
		Name:                 "agent-excluded",
		SourceKind:           store.TriggerSourceKindChat,
		SourceID:             groupConv.ID,
		MatchTypes:           []string{"chat.message.text"},
		MatchRules:           []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.message.kind == "text"`}},
		ActionType:           store.TriggerActionMessage,
		ActionPayload:        `{"targetAgentId":"ag-1","message":"matched"}`,
		IncludeAgentMessages: false,
		Status:               store.TriggerStatusActive,
	}
	trOptIn := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            projA.ID,
		Name:                 "agent-opt-in",
		SourceKind:           store.TriggerSourceKindChat,
		SourceID:             groupConv.ID,
		MatchTypes:           []string{"chat.message.text"},
		MatchRules:           []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.message.kind == "text" && event.actor.kind == "agent"`}},
		ActionType:           store.TriggerActionMessage,
		ActionPayload:        `{"targetAgentId":"ag-1","message":"matched"}`,
		IncludeAgentMessages: true,
		Status:               store.TriggerStatusActive,
	}
	agentEvalRes, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:       trigger.FireEventFromStored(&agentEv, nil),
		StoredEvent: &agentEv,
		Triggers:    []*store.Trigger{trDefaultOff, trOptIn},
		Mode:        trigger.EvalDryRun,
	}, trigger.EvalDeps{
		Rules:            rules,
		Experiment:       srv.experimentEnabled,
		SourceAuthorizer: &hubChatSourceAuthorizerForTest{srv: srv},
	})
	require.NoError(t, err)
	require.Len(t, agentEvalRes.Candidates, 2)
	assert.Equal(t, trigger.CandidateOutcomeNoMatch, agentEvalRes.Candidates[0].Outcome)
	assert.Equal(t, trigger.CandidateReasonAgentMessagesExcluded, agentEvalRes.Candidates[0].Reason)
	assert.Equal(t, trigger.CandidateOutcomeMatched, agentEvalRes.Candidates[1].Outcome)

	// 6. Unbind conversation -> association auth fails closed on later evaluation (GO #3).
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, bindPath+"/"+groupConv.ID, nil)
	require.Equal(t, http.StatusNoContent, rr.Code)

	unboundEvalRes, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:       trigger.FireEventFromStored(&userEv, nil),
		StoredEvent: &userEv,
		Triggers:    []*store.Trigger{userRuleTr},
		Mode:        trigger.EvalDryRun,
	}, trigger.EvalDeps{
		Rules:            rules,
		Experiment:       srv.experimentEnabled,
		SourceAuthorizer: &hubChatSourceAuthorizerForTest{srv: srv},
	})
	require.NoError(t, err)
	require.Len(t, unboundEvalRes.Candidates, 1)
	assert.Equal(t, trigger.CandidateOutcomeSkipped, unboundEvalRes.Candidates[0].Outcome)
	assert.Equal(t, trigger.CandidateReasonSourceUnauthorized, unboundEvalRes.Candidates[0].Reason)
}

type hubChatSourceAuthorizerForTest struct {
	srv *Server
}

func (a *hubChatSourceAuthorizerForTest) AuthorizeEventSource(ctx context.Context, ev *store.TriggerEvent) (bool, error) {
	return authorizeChatEventSource(ctx, a.srv, ev)
}
