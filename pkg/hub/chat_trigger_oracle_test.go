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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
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

	bindRole(projA.ID, owner.ID, store.ProjectRoleOwner)
	bindRole(projA.ID, outsider.ID, store.ProjectRoleAdmin)
	bindRole(projA.ID, viewer.ID, store.ProjectRoleViewer)
	bindRole(projB.ID, owner.ID, store.ProjectRoleOwner)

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
	ctx := contextWithIdentity(req.Context(), ident)
	ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(ident))
	req = req.WithContext(ctx)
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req)
	return rr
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

	// Construct a separate Server wrapping a HookStore with hub.chat_triggers off
	// and verify emitChatTriggerEvent performs zero store reads.
	var bindingLookups atomic.Int64
	var convLookups atomic.Int64
	hs := &hubstorefakes.HookStore{
		Store: baseStore,
		OnGetChatTriggerBindingByConversation: func(ctx context.Context, conversationID string) (*store.ChatTriggerBinding, error) {
			bindingLookups.Add(1)
			return baseStore.GetChatTriggerBindingByConversation(ctx, conversationID)
		},
		OnGetConversation: func(ctx context.Context, id string) (*store.Conversation, error) {
			convLookups.Add(1)
			return baseStore.GetConversation(ctx, id)
		},
	}
	flagOffSrv := &Server{
		store:       hs,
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
	assert.Equal(t, int64(0), bindingLookups.Load(), "hub.chat_triggers off must perform zero binding lookups")
	assert.Equal(t, int64(0), convLookups.Load(), "hub.chat_triggers off must perform zero conversation lookups")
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

	// 2. Non-participant with trigger.create -> 404 (M1: no existence oracle on POST).
	rr = doChatTriggerOracleReq(t, srv, outsider, http.MethodPost, bindPathA, map[string]any{"conversationId": groupConv.ID})
	assert.Equal(t, http.StatusNotFound, rr.Code, "non-participant with trigger.create must receive 404 (no existence oracle); body=%s", rr.Body.String())

	// 2b. M1 POST probing: missing UUID, other-user DM, and other-project group all answer 404 for non-participant with trigger.create.
	nonMember := &store.User{ID: uuid.NewString(), Email: "stranger-m1@example.com", DisplayName: "Stranger M1", Role: store.UserRoleMember, Status: "active", Created: now}
	require.NoError(t, s.CreateUser(ctx, nonMember))
	otherGroupB := &store.Conversation{
		ID: uuid.NewString(), Kind: "group", Surface: "native",
		ExternalRef: "thread:" + projB.ID + ":secret-b", ProjectID: &projB.ID, DriftState: "active",
	}
	require.NoError(t, s.CreateConversation(ctx, otherGroupB))
	assert.Equal(t, http.StatusNotFound, doChatTriggerOracleReq(t, srv, outsider, http.MethodPost, bindPathA, map[string]any{"conversationId": uuid.NewString()}).Code, "missing UUID must answer 404")
	assert.Equal(t, http.StatusNotFound, doChatTriggerOracleReq(t, srv, outsider, http.MethodPost, bindPathA, map[string]any{"conversationId": directConv.ID}).Code, "other-user DM must answer 404 to non-participant")
	assert.Equal(t, http.StatusNotFound, doChatTriggerOracleReq(t, srv, outsider, http.MethodPost, bindPathA, map[string]any{"conversationId": otherGroupB.ID}).Code, "other-project group must answer 404 to non-participant")

	// 3. Agent principal -> 403 on POST and DELETE (triggers-arch GO #3 + rev10048 R4).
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

		delReq := httptest.NewRequest(http.MethodDelete, bindPathA+"/"+groupConv.ID, nil)
		delReq = delReq.WithContext(contextWithIdentity(delReq.Context(), agIdent))
		delRec := httptest.NewRecorder()
		srv.mux.ServeHTTP(delRec, delReq)
		assert.Equal(t, http.StatusForbidden, delRec.Code, "R4: agent principal must be refused 403 on unbind; body=%s", delRec.Body.String())
	}

	// 4. Cross-project binding [D3]: projB != groupConv.ProjectID (projA) -> 400.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathB, map[string]any{"conversationId": groupConv.ID})
	assert.Equal(t, http.StatusBadRequest, rr.Code, "cross-project binding must be refused 400; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "conversation_project_mismatch")

	// 5. Direct / non-group conversations ("direct" and legacy/unknown "dm" kind, O2) -> 409 conversation_not_bindable (A1.1).
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathA, map[string]any{"conversationId": directConv.ID})
	assert.Equal(t, http.StatusConflict, rr.Code, "direct conversation must be refused 409; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "conversation_not_bindable")

	{
		// Exercise positive mapHubConversationKind(conv.Kind) == "group" check on a
		// legacy "dm" / unknown kind without triggering ent's enum validator.
		nonGroupSrv := &Server{
			store: &hubstorefakes.HookStore{
				Store: s,
				OnGetConversation: func(ctx context.Context, id string) (*store.Conversation, error) {
					if id == groupConv.ID {
						return &store.Conversation{
							ID:        groupConv.ID,
							Kind:      "dm",
							Surface:   "native",
							ProjectID: &projA.ID,
						}, nil
					}
					return s.GetConversation(ctx, id)
				},
			},
			experiments:  srv.experiments,
			authzService: srv.authzService,
		}
		var buf bytes.Buffer
		require.NoError(t, json.NewEncoder(&buf).Encode(map[string]any{"conversationId": groupConv.ID}))
		req := httptest.NewRequest(http.MethodPost, bindPathA, &buf)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(), NewAuthenticatedUser(owner.ID, owner.Email, owner.DisplayName, owner.Role, "session")))
		rec := httptest.NewRecorder()
		nonGroupSrv.createChatTriggerBinding(rec, req, projA.ID)
		assert.Equal(t, http.StatusConflict, rec.Code, "O2: non-group (dm) conversation must be refused 409; body=%s", rec.Body.String())
		assert.Contains(t, rec.Body.String(), "conversation_not_bindable")
	}

	// 6. Participant with trigger.create in conversation's project -> 201 Created.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathA, map[string]any{"conversationId": groupConv.ID})
	require.Equal(t, http.StatusCreated, rr.Code, "authorized participant must bind group conversation; body=%s", rr.Body.String())

	// 7. List bindings returns the bound conversation for authorized user.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodGet, bindPathA, nil)
	require.Equal(t, http.StatusOK, rr.Code, "list bindings must return 200; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), groupConv.ID)

	// 7b. H1: Agent GET isolation and project:read scope enforcement.
	doAgentGet := func(agentProjID string, scopes []AgentTokenScope) *httptest.ResponseRecorder {
		ag := &agentIdentityWrapper{
			AgentTokenClaims: &AgentTokenClaims{
				ProjectID: agentProjID,
				Scopes:    scopes,
			},
		}
		ag.Subject = uuid.NewString()
		req := httptest.NewRequest(http.MethodGet, bindPathA, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), ag))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		return rec
	}
	assert.Equal(t, http.StatusForbidden, doAgentGet(projB.ID, []AgentTokenScope{ScopeProjectRead}).Code, "H1: cross-project agent with project:read must be refused 403")
	assert.Equal(t, http.StatusForbidden, doAgentGet(projB.ID, nil).Code, "H1: cross-project scope-less agent must be refused 403")
	assert.Equal(t, http.StatusForbidden, doAgentGet(projA.ID, []AgentTokenScope{ScopeAgentNotify}).Code, "H1: same-project agent without project:read must be refused 403")
	sameProjReadRec := doAgentGet(projA.ID, []AgentTokenScope{ScopeProjectRead})
	assert.Equal(t, http.StatusOK, sameProjReadRec.Code, "H1: same-project agent with project:read must return 200; body=%s", sameProjReadRec.Body.String())
	assert.Contains(t, sameProjReadRec.Body.String(), groupConv.ID)

	// 7c. L2: Scoped UAT coverage (project-boundary, hub-boundary, missing scope, wrong-project boundary).
	if srv.uatService != nil {
		mintProj := func(targetProjID string, scopes ...string) string {
			key, _, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(owner.ID), CreateTokenParams{
				UserID: owner.ID, Name: "chat-bind-proj-" + uuid.NewString()[:8], Boundary: projectBoundary(targetProjID), Scopes: scopes,
			})
			require.NoError(t, mErr)
			return key
		}
		mintHub := func(scopes ...string) string {
			key, _, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(owner.ID), CreateTokenParams{
				UserID: owner.ID, Name: "chat-bind-hub-" + uuid.NewString()[:8], Boundary: hubBoundary(), Scopes: scopes,
			})
			require.NoError(t, mErr)
			return key
		}

		projReadTok := mintProj(projA.ID, "trigger:read")
		projCreateTok := mintProj(projA.ID, "trigger:create")
		projDeleteTok := mintProj(projA.ID, "trigger:delete")
		otherProjAllTok := mintProj(projB.ID, "trigger:read", "trigger:create", "trigger:delete")
		hubReadTok := mintHub("trigger:read")
		hubUnrelatedTok := mintHub("template:read")

		// GET requires trigger:read on covering boundary.
		assert.Equal(t, http.StatusOK, doRequestWithToken(t, srv, projReadTok, http.MethodGet, bindPathA, nil).Code)
		assert.Equal(t, http.StatusOK, doRequestWithToken(t, srv, hubReadTok, http.MethodGet, bindPathA, nil).Code)
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, projCreateTok, http.MethodGet, bindPathA, nil).Code)
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, otherProjAllTok, http.MethodGet, bindPathA, nil).Code)
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, hubUnrelatedTok, http.MethodGet, bindPathA, nil).Code)

		// POST requires trigger:create on covering boundary.
		uatConv := &store.Conversation{
			ID: uuid.NewString(), Kind: "group", Surface: "native",
			ExternalRef: "thread:" + projA.ID + ":uat-group", ProjectID: &projA.ID, DriftState: "active",
		}
		require.NoError(t, s.CreateConversation(ctx, uatConv))
		require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
			ID: uuid.NewString(), ConversationID: uatConv.ID, PrincipalKind: "user", PrincipalID: owner.ID, Role: "member", JoinedAt: now,
		}))
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, projReadTok, http.MethodPost, bindPathA, map[string]any{"conversationId": uatConv.ID}).Code)
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, otherProjAllTok, http.MethodPost, bindPathA, map[string]any{"conversationId": uatConv.ID}).Code)
		assert.Equal(t, http.StatusCreated, doRequestWithToken(t, srv, projCreateTok, http.MethodPost, bindPathA, map[string]any{"conversationId": uatConv.ID}).Code)

		// DELETE requires trigger:delete (or participant + trigger:create) on covering boundary.
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, projReadTok, http.MethodDelete, bindPathA+"/"+uatConv.ID, nil).Code)
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, otherProjAllTok, http.MethodDelete, bindPathA+"/"+uatConv.ID, nil).Code)
		assert.Equal(t, http.StatusNoContent, doRequestWithToken(t, srv, projDeleteTok, http.MethodDelete, bindPathA+"/"+uatConv.ID, nil).Code)
	}

	// 8. Delete unknown binding -> 404 for authorized caller; M1: non-member receives 403 identically for unknown and bound (no oracle).
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, bindPathA+"/"+uuid.NewString(), nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Equal(t, http.StatusForbidden, doChatTriggerOracleReq(t, srv, nonMember, http.MethodDelete, bindPathA+"/"+uuid.NewString(), nil).Code, "M1: non-member DELETE unknown must answer 403")
	assert.Equal(t, http.StatusForbidden, doChatTriggerOracleReq(t, srv, nonMember, http.MethodDelete, bindPathA+"/"+groupConv.ID, nil).Code, "M1: non-member DELETE bound must answer 403 (same as unknown)")

	// 9. M1: Non-participant project admin (holds trigger.create, lacks trigger.delete) -> 404 on DELETE (same as missing);
	// non-participant project owner (holds trigger.delete) -> 204 (GO #3).
	rr = doChatTriggerOracleReq(t, srv, outsider, http.MethodDelete, bindPathA+"/"+groupConv.ID, nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, "M1: non-participant lacking trigger.delete must answer 404 (no existence oracle); body=%s", rr.Body.String())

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

	// 2. Bind conversation, create a target agent + active chat trigger (with
	// real InitiatorAttribution and offline="queue" for live e2e delivery, R2),
	// and post a message with an @email mention [D2].
	bindPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat/bindings"
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPath, map[string]any{
		"conversationId": groupConv.ID,
	})
	require.Equal(t, http.StatusCreated, rr.Code, "binding must succeed; body=%s", rr.Body.String())

	recDisp := &recordingDispatcher{}
	srv.SetDispatcher(recDisp)

	targetAgent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "deploy-bot",
		Name:      "Deploy Bot",
		ProjectID: projA.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	// Author the chat trigger through the real HTTP API so recorded authority
	// (EffectCeiling + InitiatorAttribution) is stamped for live delivery (R2).
	createTrResp := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/projects/"+projA.ID+"/triggers", map[string]any{
		"name":   "user-text-rule",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": groupConv.ID},
		"match": map[string]any{
			"types": []string{"chat.message.text"},
			"rules": []map[string]any{
				{"dialect": "cel", "expr": `event.message.kind == "text" && event.actor.kind == "user"`},
			},
		},
		"action": map[string]any{
			"type":    store.TriggerActionMessage,
			"agentId": targetAgent.ID,
			"message": "matched {{event.type}}",
			"offline": "queue",
		},
	})
	require.Equal(t, http.StatusCreated, createTrResp.Code, "authoring chat trigger via HTTP must succeed; body=%s", createTrResp.Body.String())
	var createdTr TriggerResponse
	require.NoError(t, json.Unmarshal(createTrResp.Body.Bytes(), &createdTr))
	userRuleTr, err := s.GetTrigger(ctx, createdTr.ID)
	require.NoError(t, err)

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
	snapObjs, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(userEv.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	require.Contains(t, snapObjs, "message")
	require.Contains(t, snapObjs, "actor")
	assert.NotContains(t, snapObjs, "recipient", "opposite-end key must never appear in snapshot")

	// [D2] (rev10048 R2): message.body MUST equal the persisted store.Message.Msg
	// and message.body_source MUST equal "persisted".
	persistedMsg, err := s.GetMessage(ctx, userEv.DedupKey)
	require.NoError(t, err, "persisted store.Message must exist for userEv.DedupKey")
	bodyVal, hasBody := snapObjs["message"].ObjectField("body")
	require.True(t, hasBody)
	assert.Equal(t, persistedMsg.Msg, bodyVal, "[D2]: message.body must equal persisted store.Message.Msg")
	bodySrcVal, hasBodySrc := snapObjs["message"].ObjectField("body_source")
	require.True(t, hasBodySrc)
	assert.Equal(t, "persisted", bodySrcVal, "[D2]: message.body_source must be 'persisted'")

	// 3. Live end-to-end message action delivery via trigger.Dispatcher.HandleItem
	// + serverTriggerCore (rev10048 R2): evaluates userEv in EvalLive mode against
	// userRuleTr, delivers the message action ("offline":"queue"), and records status=fired.
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         s,
		Core:          serverTriggerCore{srv: srv},
		SubjectClaims: trigger.NewSubjectClaims(s, s, nil),
		Rules:         srv.TriggerRules(),
	})
	require.NoError(t, err)
	evPayload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: userEv.ID,
	})
	require.NoError(t, err)
	handleRes := disp.HandleItem(ctx, durablequeue.Item{
		Seq:       1,
		Kind:      trigger.EventQueueKind,
		DedupKey:  userEv.ID,
		ProjectID: projA.ID,
		Payload:   evPayload,
	}, nil)
	require.True(t, handleRes.Done, "R2: live Dispatcher.HandleItem must succeed; err=%v", handleRes.Err)

	firesAfterLive, err := s.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: projA.ID, TriggerID: userRuleTr.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, firesAfterLive.Items, 1, "R2: live dispatch must create 1 trigger_fire for the matched chat event")
	assert.Equal(t, userEv.ID, firesAfterLive.Items[0].EventID)
	assert.Equal(t, store.TriggerFireStatusFired, firesAfterLive.Items[0].Status, "R2: live message action must complete with status=fired; err=%s", firesAfterLive.Items[0].Error)
	recDisp.mu.Lock()
	require.Len(t, recDisp.calls, 1, "R2: live message action must deliver 1 message to target agent")
	assert.Equal(t, targetAgent.ID, recDisp.calls[0].Agent.ID)
	assert.Contains(t, recDisp.calls[0].Message, "matched")
	recDisp.mu.Unlock()

	// Also verify EvalDryRun matches the same typed v3 rule.
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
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

	// 4b. O4 FINAL Pin (2): 16 KiB all-control-char body expands >64 KiB in JSON -> fails closed (0 events emitted, logs facts_unavailable/snapshot_too_large).
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:      projA.ID,
		ConversationID: groupConv.ID,
		MessageID:      uuid.NewString(),
		Body:           strings.Repeat("\x00", rulefacts.MaxBodyBytes),
		SenderKind:     "user",
		SenderID:       owner.ID,
	})
	evsAfterCtrl, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: "chat"}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	assert.Len(t, evsAfterCtrl.Items, 1, "O4 Pin 2: 16 KiB all-control-char body must fail closed with zero events emitted")

	// 5. Agent-sent message: stored with origin="agent", carries resolved mentions (O3),
	// excluded by default, matched when includeAgentMessages=true.
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projA.ID,
		ConversationID:  groupConv.ID,
		MessageID:       uuid.NewString(),
		Body:            "agent status update",
		SenderKind:      "agent",
		SenderID:        agentID,
		SenderSlug:      "bot-1",
		SenderProjectID: projA.ID,
		MentionUserIDs:  []string{viewer.ID},
		MentionAgentIDs: []string{targetAgent.ID},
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
	agentSnap, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(agentEv.Facts), store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	ctxVal, ok := agentSnap["message"].ObjectField("context")
	require.True(t, ok)
	ctxObj, ok := ctxVal.(*rulefacts.Object)
	require.True(t, ok)
	mentionsVal, ok := ctxObj.ObjectField("mentions")
	require.True(t, ok, "O3: agent group post snapshot must carry resolved mentions")
	mentionsObj, ok := mentionsVal.(*rulefacts.Object)
	require.True(t, ok)
	uIDs, _ := mentionsObj.ObjectField("user_ids")
	aIDs, _ := mentionsObj.ObjectField("agent_ids")
	assert.Equal(t, []string{viewer.ID}, uIDs)
	assert.Equal(t, []string{targetAgent.ID}, aIDs)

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

// TestChatTriggerDeleteTopic_PurgesBindingsEventsFiresAndRefusesAuth promotes
// the sec10048 H2 PoC and pins triggers-arch's H2 ruling:
//  1. DELETE /api/v1/chat/topics/{topicId} purges chat_trigger_bindings, chat
//     trigger_events (including facts), and trigger_fires, and authorizeChatEventSource
//     returns false.
//  2. DELETE /api/v1/conversations/{id} (with webChatStore enabled) purges the
//     same rows and authorizeChatEventSource returns false.
//  3. Backstops: if a conversation is soft-deleted while a binding row remains,
//     authorizeChatEventSource refuses (false) AND trigger.RunMaintenance sweeps
//     the orphan binding, events, and fires.
func TestChatTriggerDeleteTopic_PurgesBindingsEventsFiresAndRefusesAuth(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	srv, s, projA, _, owner, viewer, _ := newChatTriggerOracleServer(t)

	// Enable hub.conversation_lifecycle so DELETE /api/v1/conversations/{id} is active.
	var activeExps []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.ConversationLifecycle {
			e.Default = true
		}
		activeExps = append(activeExps, e)
	}
	reg, err := experiments.NewRegistry(activeExps, nil)
	require.NoError(t, err)
	srv.experiments = reg

	createBoundTopicWithEventAndFire := func(name, secretBody string) (topicID string, conv *store.Conversation, tr *store.Trigger, ev store.TriggerEvent) {
		t.Helper()
		topicID = "topic-" + uuid.NewString()[:8]
		conv = &store.Conversation{
			ID:          uuid.NewString(),
			Kind:        "group",
			Surface:     "native",
			ExternalRef: "thread:" + projA.ID + ":" + topicID,
			ProjectID:   &projA.ID,
			DriftState:  "active",
		}
		require.NoError(t, s.CreateConversation(ctx, conv))
		require.NoError(t, srv.webChatStore.CreateTopic(ctx, WebChatTopic{
			ID:             topicID,
			ProjectID:      projA.ID,
			Name:           name,
			ConversationID: conv.ID,
			CreatedBy:      owner.ID,
			CreatedAt:      now,
		}))
		for _, uid := range []string{owner.ID, viewer.ID} {
			require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
				ID:             uuid.NewString(),
				ConversationID: conv.ID,
				PrincipalKind:  "user",
				PrincipalID:    uid,
				Role:           "member",
				JoinedAt:       now,
			}))
		}

		bindPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat/bindings"
		rr := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPath, map[string]any{"conversationId": conv.ID})
		require.Equal(t, http.StatusCreated, rr.Code, "bind failed: %s", rr.Body.String())

		rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, "/api/v1/chat/conversations/"+topicID+"/messages", map[string]any{
			"content": secretBody,
		})
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, rr.Code, "post failed: %s", rr.Body.String())

		evs, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv.ID}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Len(t, evs.Items, 1)
		ev = evs.Items[0]

		tr = &store.Trigger{
			ID:            uuid.NewString(),
			ProjectID:     projA.ID,
			Name:          "rule-" + name,
			SourceKind:    store.TriggerSourceKindChat,
			SourceID:      conv.ID,
			MatchTypes:    []string{"chat.message.text"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"targetAgentId":"ag-1","message":"ok"}`,
			Status:        store.TriggerStatusActive,
			CreatedBy:     owner.ID,
		}
		require.NoError(t, s.CreateTrigger(ctx, tr))
		fire := &store.TriggerFire{
			ID:          uuid.NewString(),
			TriggerID:   tr.ID,
			EventID:     ev.ID,
			ProjectID:   projA.ID,
			ActionIndex: 0,
			ActionType:  store.TriggerActionMessage,
			Subject:     ev.Subject,
			Status:      store.TriggerFireStatusFired,
			LeaseUntil:  now.Add(time.Minute),
		}
		claimed, _, err := s.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)
		return topicID, conv, tr, ev
	}

	// Create a keeper topic so last-thread guard permits deleting our test topics.
	keeperTopicID := "topic-" + uuid.NewString()[:8]
	keeperConv := &store.Conversation{
		ID: uuid.NewString(), Kind: "group", Surface: "native",
		ExternalRef: "thread:" + projA.ID + ":" + keeperTopicID, ProjectID: &projA.ID, DriftState: "active",
	}
	require.NoError(t, s.CreateConversation(ctx, keeperConv))
	require.NoError(t, srv.webChatStore.CreateTopic(ctx, WebChatTopic{
		ID: keeperTopicID, ProjectID: projA.ID, Name: "keeper", ConversationID: keeperConv.ID, CreatedBy: owner.ID, CreatedAt: now,
	}))

	// 1. DELETE /api/v1/chat/topics/{topicId}
	topic1ID, conv1, tr1, ev1 := createBoundTopicWithEventAndFire("topic-route", "SECRET_TOPIC_ROUTE_BODY")
	delResp := doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, "/api/v1/chat/topics/"+topic1ID, nil)
	require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, delResp.Code, "delete topic failed: %s", delResp.Body.String())

	_, bindErr := s.GetChatTriggerBinding(ctx, projA.ID, conv1.ID)
	assert.ErrorIs(t, bindErr, store.ErrNotFound, "chat_trigger_binding must be deleted on topic delete")
	remEvs, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv1.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, remEvs.Items, "chat trigger_events must be deleted on topic delete")
	remFires, err := s.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: projA.ID, TriggerID: tr1.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, remFires.Items, "chat trigger_fires must be deleted on topic delete")
	authOK, authErr := authorizeChatEventSource(ctx, srv, &ev1)
	require.NoError(t, authErr)
	assert.False(t, authOK, "authorizeChatEventSource must refuse after topic delete")

	// 2. DELETE /api/v1/conversations/{id} (with webChatStore enabled)
	_, conv2, tr2, ev2 := createBoundTopicWithEventAndFire("conv-route", "SECRET_CONV_ROUTE_BODY")
	delResp = doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, "/api/v1/conversations/"+conv2.ID, nil)
	require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, delResp.Code, "delete conversation failed: %s", delResp.Body.String())

	_, bindErr = s.GetChatTriggerBinding(ctx, projA.ID, conv2.ID)
	assert.ErrorIs(t, bindErr, store.ErrNotFound, "chat_trigger_binding must be deleted on conversation delete")
	remEvs, err = s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv2.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, remEvs.Items, "chat trigger_events must be deleted on conversation delete")
	remFires, err = s.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: projA.ID, TriggerID: tr2.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, remFires.Items, "chat trigger_fires must be deleted on conversation delete")
	authOK, authErr = authorizeChatEventSource(ctx, srv, &ev2)
	require.NoError(t, authErr)
	assert.False(t, authOK, "authorizeChatEventSource must refuse after conversation delete")

	// 3. Backstops: simulate post-commit cleanup failure by soft-deleting via webChatStore directly.
	topic3ID, conv3, tr3, ev3 := createBoundTopicWithEventAndFire("backstop-route", "SECRET_BACKSTOP_BODY")
	require.NoError(t, srv.webChatStore.DeleteTopicWithOptions(ctx, topic3ID, DeleteTopicOptions{}))

	// Even with the binding row still present, authorizeChatEventSource MUST re-load the conversation and refuse.
	stillBound, err := s.GetChatTriggerBinding(ctx, projA.ID, conv3.ID)
	require.NoError(t, err)
	require.NotNil(t, stillBound)
	authOK, authErr = authorizeChatEventSource(ctx, srv, &ev3)
	require.NoError(t, authErr)
	assert.False(t, authOK, "authorizeChatEventSource must refuse when conversation is soft-deleted even if binding row remains")

	// Retention sweep must clean up the orphan binding, event, and fire.
	maintRes, err := trigger.RunMaintenance(ctx, s, time.Now().UTC())
	require.NoError(t, err)
	assert.False(t, maintRes.ChatSweepSkipped, "production store must not skip orphan chat-binding sweep")
	assert.Empty(t, maintRes.ChatSweepSkipReason)
	assert.Equal(t, 1, maintRes.ChatBindingsPurged)
	_, bindErr = s.GetChatTriggerBinding(ctx, projA.ID, conv3.ID)
	assert.ErrorIs(t, bindErr, store.ErrNotFound)
	remEvs, err = s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv3.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, remEvs.Items)
	remFires, err = s.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: projA.ID, TriggerID: tr3.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, remFires.Items)
}

func TestEmitChatTriggerEvent_ReplyIntentPreservesRequestForAgentRecipient(t *testing.T) {
	t.Parallel()
	srv, s, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	ctx := context.Background()
	now := time.Now().UTC()

	groupConv := &store.Conversation{
		ID:          uuid.NewString(),
		ProjectID:   &projA.ID,
		Kind:        "group",
		Surface:     "telegram",
		ExternalRef: "thread:" + projA.ID + ":reply-intent-test",
		DisplayName: "reply-intent-test",
		CreatedAt:   now,
	}
	require.NoError(t, s.CreateConversation(ctx, groupConv))
	require.NoError(t, s.CreateChatTriggerBinding(ctx, &store.ChatTriggerBinding{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: groupConv.ID,
		BoundBy:        owner.ID,
		CreatedAt:      now,
	}))

	targetAgent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "reviewer",
		Name:      "Reviewer",
		ProjectID: projA.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, targetAgent))

	agentReplyMsgID := uuid.NewString()
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projA.ID,
		ConversationID:  groupConv.ID,
		MessageID:       agentReplyMsgID,
		CreatedAt:       now,
		MessageType:     messages.TypeReply,
		Body:            "yes, looks good",
		SenderKind:      "user",
		SenderID:        owner.ID,
		SenderSlug:      owner.Email,
		SenderName:      owner.DisplayName,
		SenderProjectID: projA.ID,
		IsBridgeSender:  true,
		RecipientKind:   "agent",
		RecipientID:     targetAgent.ID,
		RecipientAgent:  targetAgent,
		DeliverySurface: "group_post",
		DeliveryVia:     "explicit",
	})

	humanReplyMsgID := uuid.NewString()
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID:       projA.ID,
		ConversationID:  groupConv.ID,
		MessageID:       humanReplyMsgID,
		CreatedAt:       now,
		MessageType:     messages.TypeReply,
		Body:            "fyi to the room",
		SenderKind:      "user",
		SenderID:        owner.ID,
		SenderSlug:      owner.Email,
		SenderName:      owner.DisplayName,
		SenderProjectID: projA.ID,
		DeliverySurface: "web_chat",
		DeliveryVia:     "explicit",
	})

	evs, err := s.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  projA.ID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   groupConv.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evs.Items, 2)

	intentsByBody := make(map[string]any, 2)
	for _, ev := range evs.Items {
		snap, err := rulefacts.UnmarshalTriggerChatSnapshot([]byte(ev.Facts), store.MaxTriggerEventFactsBytes)
		require.NoError(t, err)
		body, ok := snap["message"].ObjectField("body")
		require.True(t, ok)
		intent, ok := snap["message"].ObjectField("intent")
		require.True(t, ok)
		intentsByBody[body.(string)] = intent
	}
	assert.Equal(t, "request", intentsByBody["yes, looks good"],
		"agent-addressed TypeReply in a bound group conversation must keep intent=request")
	assert.Equal(t, "inform", intentsByBody["fyi to the room"],
		"human-addressed TypeReply must map to intent=inform")
}

func TestResolveChatTriggerAddressee(t *testing.T) {
	manyActive := make([]string, 14)
	for i := range manyActive {
		manyActive[i] = fmt.Sprintf("ag-%02d", i+1)
	}
	wantTruncated := append([]string(nil), manyActive[:1+messages.MaxMentionRecipients]...)

	tests := []struct {
		name           string
		mappedKind     string
		recipientKind  string
		recipientID    string
		mentions       []string
		activeAgents   []string
		defaultAgentID string
		wantBasis      string
		wantAgentIDs   []string
	}{
		{
			name:           "non-participant mention filtered out among active mentions",
			mappedKind:     "group",
			mentions:       []string{"ag-nonpart", "ag-b", "ag-a"},
			activeAgents:   []string{"ag-a", "ag-b"},
			defaultAgentID: "ag-default",
			wantBasis:      rulefacts.AddresseeBasisMention,
			wantAgentIDs:   []string{"ag-b", "ag-a"},
		},
		{
			name:           "only non-participant mentions returns none without default fallback",
			mappedKind:     "group",
			mentions:       []string{"ag-nonpart-1", "ag-nonpart-2"},
			activeAgents:   []string{"ag-default"},
			defaultAgentID: "ag-default",
			wantBasis:      rulefacts.AddresseeBasisNone,
			wantAgentIDs:   []string{},
		},
		{
			name:           "duplicates deduplicated preserving first-mention order",
			mappedKind:     "group",
			mentions:       []string{"ag-c", "ag-a", "ag-c", "ag-b", "ag-a"},
			activeAgents:   []string{"ag-a", "ag-b", "ag-c"},
			defaultAgentID: "ag-default",
			wantBasis:      rulefacts.AddresseeBasisMention,
			wantAgentIDs:   []string{"ag-c", "ag-a", "ag-b"},
		},
		{
			name:           "more than 11 active mentions truncated to 1+MaxMentionRecipients in mention order",
			mappedKind:     "group",
			mentions:       manyActive,
			activeAgents:   manyActive,
			defaultAgentID: "ag-default",
			wantBasis:      rulefacts.AddresseeBasisMention,
			wantAgentIDs:   wantTruncated,
		},
		{
			name:           "no mentions with active default agent resolves default_agent",
			mappedKind:     "group",
			mentions:       nil,
			activeAgents:   []string{"ag-default", "ag-other"},
			defaultAgentID: "ag-default",
			wantBasis:      rulefacts.AddresseeBasisDefaultAgent,
			wantAgentIDs:   []string{"ag-default"},
		},
		{
			name:           "no mentions with inactive default agent returns none",
			mappedKind:     "group",
			mentions:       nil,
			activeAgents:   []string{"ag-other"},
			defaultAgentID: "ag-default",
			wantBasis:      rulefacts.AddresseeBasisNone,
			wantAgentIDs:   []string{},
		},
		{
			name:           "no mentions and no default agent returns none",
			mappedKind:     "group",
			mentions:       nil,
			activeAgents:   []string{"ag-other"},
			defaultAgentID: "",
			wantBasis:      rulefacts.AddresseeBasisNone,
			wantAgentIDs:   []string{},
		},
		{
			name:          "direct conversation with agent recipient resolves dm_peer",
			mappedKind:    "direct",
			recipientKind: "agent",
			recipientID:   "ag-dm",
			wantBasis:     rulefacts.AddresseeBasisDMPeer,
			wantAgentIDs:  []string{"ag-dm"},
		},
		{
			name:          "direct conversation with non-agent recipient returns none",
			mappedKind:    "direct",
			recipientKind: "user",
			recipientID:   "user-1",
			wantBasis:     rulefacts.AddresseeBasisNone,
			wantAgentIDs:  []string{},
		},
		{
			name:          "direct conversation with empty recipient returns none",
			mappedKind:    "direct",
			recipientKind: "agent",
			recipientID:   "",
			wantBasis:     rulefacts.AddresseeBasisNone,
			wantAgentIDs:  []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveChatTriggerAddressee(
				tc.mappedKind,
				tc.recipientKind,
				tc.recipientID,
				tc.mentions,
				tc.activeAgents,
				tc.defaultAgentID,
			)
			require.NotNil(t, got)
			assert.Equal(t, tc.wantBasis, got.Basis)
			assert.Equal(t, tc.wantAgentIDs, got.AgentIDs)
		})
	}
}
