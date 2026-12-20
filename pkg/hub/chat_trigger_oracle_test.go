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
// when hub.chat_triggers is off (even with hub.triggers on), source routes
// answer 404 and emitChatTriggerEvent performs zero store reads.
func TestChatTriggerFlagOff_ZeroStoreReadsAndRoutes404(t *testing.T) {
	srv, baseStore, projA, _, owner, _, _ := newChatTriggerOracleServer(t)
	setChatTriggerExperimentsForTest(t, srv, true, false)

	sourcesPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat"
	rr := doChatTriggerOracleReq(t, srv, owner, http.MethodGet, sourcesPath, nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPut, sourcesPath, map[string]any{"group": true, "direct": false})
	assert.Equal(t, http.StatusNotFound, rr.Code)

	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, sourcesPath, nil)
	assert.Equal(t, http.StatusNotFound, rr.Code)

	// Construct a separate Server wrapping a HookStore with hub.chat_triggers off
	// and verify emitChatTriggerEvent performs zero store reads.
	var sourceLookups atomic.Int64
	var convLookups atomic.Int64
	hs := &hubstorefakes.HookStore{
		Store: baseStore,
		OnGetChatTriggerProjectSource: func(ctx context.Context, projectID string) (*store.ChatTriggerProjectSource, error) {
			sourceLookups.Add(1)
			return baseStore.GetChatTriggerProjectSource(ctx, projectID)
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
	assert.Equal(t, int64(0), sourceLookups.Load(), "hub.chat_triggers off must perform zero project-source lookups")
	assert.Equal(t, int64(0), convLookups.Load(), "hub.chat_triggers off must perform zero conversation lookups")
}

// TestChatTriggerSources_AuthzMatrix verifies Rev 4 §2, Addendum A Rulings 2–5,
// and SEC3R4-1A..4B for GET/PUT/DELETE /api/v1/projects/{id}/trigger-sources/chat
// and uniform non-oracle refusal in authorizeChatTriggerSource.
func TestChatTriggerSources_AuthzMatrix(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	srv, s, projA, projB, owner, viewer, projAdmin := newChatTriggerOracleServer(t)

	setDirectExp := func(direct bool) {
		var active []experiments.Experiment
		for _, e := range srv.experimentRegistry().All() {
			switch e.Name {
			case experiments.Triggers, experiments.ChatTriggers, experiments.ChatReactions:
				e.Default = true
			case experiments.ChatTriggersDirect:
				e.Default = direct
			}
			active = append(active, e)
		}
		reg, regErr := experiments.NewRegistry(active, nil)
		require.NoError(t, regErr)
		srv.experiments = reg
		srv.reconcileTriggerDrainer(context.Background())
	}
	setDirectExp(false)

	mkUserWithProjectRole := func(email, displayName, sysRole, projRole string) *store.User {
		u := &store.User{
			ID:          uuid.NewString(),
			Email:       email,
			DisplayName: displayName,
			Role:        sysRole,
			Status:      "active",
			Created:     now,
		}
		require.NoError(t, s.CreateUser(ctx, u))
		if projRole != "" {
			rd, err := s.GetRoleDefinitionByName(ctx, projRole, store.RoleScopeProject)
			require.NoError(t, err)
			rb := &store.RoleBinding{
				RoleDefinitionID: rd.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      u.ID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          projA.ID,
				CreatedBy:        owner.ID,
				CreatedAt:        now,
			}
			if projRole == store.ProjectRoleVisitor {
				_, err = s.CreateVisitorRoleBinding(ctx, rb)
			} else {
				_, err = s.CreateRoleBinding(ctx, rb)
			}
			require.NoError(t, err)
		}
		return u
	}

	projOwner := mkUserWithProjectRole("proj-owner-r4@example.com", "Proj Owner R4", store.UserRoleMember, store.ProjectRoleOwner)
	projMember := mkUserWithProjectRole("proj-member-r4@example.com", "Proj Member R4", store.UserRoleMember, store.ProjectRoleMember)
	visIssuer := "https://partner.example.com"
	visEmail := "proj-visitor-r4@partner.example.com"
	projVisitor := &store.User{
		ID:             uuid.NewString(),
		DisplayName:    "Proj Visitor R4",
		Role:           store.UserRoleViewer,
		Status:         store.UserStatusActive,
		Kind:           store.UserKindFederated,
		HomeIssuer:     &visIssuer,
		FederatedEmail: &visEmail,
		Created:        now,
	}
	require.NoError(t, s.CreateFederatedUser(ctx, projVisitor))
	visRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleVisitor, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: visRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      projVisitor.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projA.ID,
		CreatedBy:        owner.ID,
		CreatedAt:        now,
	})
	require.NoError(t, err)
	stranger := mkUserWithProjectRole("stranger-r4@example.com", "Stranger R4", store.UserRoleMember, "")
	hubAdmin := mkUserWithProjectRole("hub-admin-pii@example.com", "Secret HubAdmin Name", store.UserRoleAdmin, "")
	hubAdminRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      hubAdmin.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        owner.ID,
		CreatedAt:        now,
	})
	require.NoError(t, err)

	sourcesPathA := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat"

	// 1. Fresh project (missing row): GET returns 200 {group:false, direct:false, directActive:false} with updatedBy/updatedAt omitted (Ruling 5 / SEC3R4-4B).
	rr := doChatTriggerOracleReq(t, srv, viewer, http.MethodGet, sourcesPathA, nil)
	require.Equal(t, http.StatusOK, rr.Code, "project-viewer GET must return 200; body=%s", rr.Body.String())
	var rawMap map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rawMap))
	assert.Equal(t, false, rawMap["group"])
	assert.Equal(t, false, rawMap["direct"])
	assert.Equal(t, false, rawMap["directActive"])
	_, hasUpdatedBy := rawMap["updatedBy"]
	_, hasUpdatedAt := rawMap["updatedAt"]
	assert.False(t, hasUpdatedBy, "updatedBy must be omitted when no row exists")
	assert.False(t, hasUpdatedAt, "updatedAt must be omitted when no row exists")

	// 2. GET authz matrix (SEC3R4-4A).
	for _, u := range []*store.User{owner, hubAdmin, projOwner, projAdmin, projMember, viewer} {
		assert.Equal(t, http.StatusOK, doChatTriggerOracleReq(t, srv, u, http.MethodGet, sourcesPathA, nil).Code, "GET should be 200 for %s", u.Email)
	}
	assert.Equal(t, http.StatusForbidden, doChatTriggerOracleReq(t, srv, projVisitor, http.MethodGet, sourcesPathA, nil).Code, "project-visitor GET must be 403")
	assert.Equal(t, http.StatusForbidden, doChatTriggerOracleReq(t, srv, stranger, http.MethodGet, sourcesPathA, nil).Code, "stranger GET must be 403")

	doAgentReq := func(method, path, agentProjID string, scopes []AgentTokenScope, body any) *httptest.ResponseRecorder {
		ag := &agentIdentityWrapper{
			AgentTokenClaims: &AgentTokenClaims{
				ProjectID: agentProjID,
				Scopes:    scopes,
			},
		}
		ag.Subject = uuid.NewString()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req := httptest.NewRequest(method, path, &buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req = req.WithContext(contextWithIdentity(req.Context(), ag))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		return rec
	}
	assert.Equal(t, http.StatusForbidden, doAgentReq(http.MethodGet, sourcesPathA, projB.ID, []AgentTokenScope{ScopeProjectRead}, nil).Code)
	assert.Equal(t, http.StatusForbidden, doAgentReq(http.MethodGet, sourcesPathA, projA.ID, []AgentTokenScope{ScopeAgentNotify}, nil).Code)
	assert.Equal(t, http.StatusOK, doAgentReq(http.MethodGet, sourcesPathA, projA.ID, []AgentTokenScope{ScopeProjectRead}, nil).Code)

	// 3. PUT/DELETE role & principal matrix (SEC3R4-1A).
	for _, u := range []*store.User{projMember, viewer, projVisitor, stranger} {
		assert.Equal(t, http.StatusForbidden, doChatTriggerOracleReq(t, srv, u, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": false}).Code, "PUT must be 403 for %s", u.Email)
		assert.Equal(t, http.StatusForbidden, doChatTriggerOracleReq(t, srv, u, http.MethodDelete, sourcesPathA, nil).Code, "DELETE must be 403 for %s", u.Email)
	}
	assert.Equal(t, http.StatusForbidden, doAgentReq(http.MethodPut, sourcesPathA, projA.ID, []AgentTokenScope{ScopeProjectRead}, map[string]any{"group": true, "direct": false}).Code)
	assert.Equal(t, http.StatusForbidden, doAgentReq(http.MethodDelete, sourcesPathA, projA.ID, []AgentTokenScope{ScopeProjectRead}, nil).Code)

	// 4. Empty-body PUT {} -> 400 (Addendum B); PUT direct:true while hub.chat_triggers_direct is off -> 400 ValidationError naming experiment.
	rr = doChatTriggerOracleReq(t, srv, hubAdmin, http.MethodPut, sourcesPathA, map[string]any{})
	assert.Equal(t, http.StatusBadRequest, rr.Code, "empty-body PUT {} must return 400; body=%s", rr.Body.String())

	rr = doChatTriggerOracleReq(t, srv, hubAdmin, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": true})
	assert.Equal(t, http.StatusBadRequest, rr.Code, "PUT direct:true with experiment off must return 400; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), experiments.ChatTriggersDirect)
	_, err = s.GetChatTriggerProjectSource(ctx, projA.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "refused PUT must not persist a row")

	// 5. Ruling 2: no-op PUT (false, false when no row) -> 200, NO audit record, NO row written.
	rr = doChatTriggerOracleReq(t, srv, hubAdmin, http.MethodPut, sourcesPathA, map[string]any{"group": false, "direct": false})
	assert.Equal(t, http.StatusOK, rr.Code)
	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: projA.ID})
	require.NoError(t, err)
	assert.Empty(t, audits, "no-op PUT must emit zero audit records")

	// 6. Hub-admin PUT {group: true, direct: false} -> 200, durable audit emitted,
	// GET as project-viewer returns opaque UUID updatedBy without PII (Ruling 5 / SEC3R4-4B).
	rr = doChatTriggerOracleReq(t, srv, hubAdmin, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": false})
	require.Equal(t, http.StatusOK, rr.Code, "hub-admin PUT group:true must succeed; body=%s", rr.Body.String())
	rr = doChatTriggerOracleReq(t, srv, viewer, http.MethodGet, sourcesPathA, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), hubAdmin.ID)
	assert.NotContains(t, rr.Body.String(), hubAdmin.Email)
	assert.NotContains(t, rr.Body.String(), hubAdmin.DisplayName)

	audits, _, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mutationTypeChatTriggerSourcesUpdated, TargetID: projA.ID})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Contains(t, audits[0].AfterSummary, `"group_before":false`)
	assert.Contains(t, audits[0].AfterSummary, `"group_after":true`)

	// No-op PUT with same flags (true, false) writes NO additional audit record.
	rr = doChatTriggerOracleReq(t, srv, projAdmin, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": false})
	require.Equal(t, http.StatusOK, rr.Code)
	audits, _, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mutationTypeChatTriggerSourcesUpdated, TargetID: projA.ID})
	require.NoError(t, err)
	assert.Len(t, audits, 1, "no-op PUT must not write a second audit record")

	// 7. Addendum B partial-update & experiment-off contract:
	// Enable hub.chat_triggers_direct, PUT {group:false, direct:true} as project-owner,
	// seed direct + group events/fires, then toggle experiment off and verify:
	//   - GET returns stored direct:true unmasked + directActive:false
	//   - PUT {group:true} (absent direct) preserves direct=true, does NOT purge,
	//     and writes an audit carrying only present "group":true plus before/after
	//   - No-op PUT {group:true} writes no audit and does no purge
	//   - PUT {direct:true} while experiment off returns 400 naming experiment
	//   - Explicit PUT {direct:false} while experiment off purges direct data + audits
	//   - DELETE while experiment off purges direct data iff stored true
	seedChatEvFire := func(convID, convKind string) string {
		ev := &store.TriggerEvent{
			ID: uuid.NewString(), ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat,
			SourceID: convID, Type: "chat.message.text", Subject: "chat:" + convID,
			DedupKey: uuid.NewString(), OccurredAt: now, ReceivedAt: now,
			Attributes: map[string]string{"conversation_kind": convKind},
			Payload:    `{"body":"hi"}`, Facts: `{"message":{"kind":"text","body":"hi"}}`,
			Origin: "user", Status: store.TriggerEventStatusProcessed, CreatedAt: now,
		}
		require.NoError(t, s.CreateTriggerEvent(ctx, ev))
		return ev.ID
	}

	setDirectExp(true)
	rr = doChatTriggerOracleReq(t, srv, projOwner, http.MethodPut, sourcesPathA, map[string]any{"group": false, "direct": true})
	require.Equal(t, http.StatusOK, rr.Code, "project-owner PUT {false,true} must succeed; body=%s", rr.Body.String())
	var activeResp ChatTriggerSourcesResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &activeResp))
	assert.False(t, activeResp.Group)
	assert.True(t, activeResp.Direct)
	assert.True(t, activeResp.DirectActive)

	grpEvOffID := seedChatEvFire(uuid.NewString(), "group")
	dmEvOffID := seedChatEvFire(uuid.NewString(), "direct")

	setDirectExp(false)
	// GET is unmasked + directActive:false.
	rr = doChatTriggerOracleReq(t, srv, viewer, http.MethodGet, sourcesPathA, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	var unmaskedResp ChatTriggerSourcesResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &unmaskedResp))
	assert.False(t, unmaskedResp.Group)
	assert.True(t, unmaskedResp.Direct, "Addendum B: GET must return stored direct:true unmasked while experiment is off")
	assert.False(t, unmaskedResp.DirectActive, "Addendum B: GET must report directActive:false while experiment is off")

	// Partial PUT {group:true} while experiment off: preserves direct=true, NO purge, audit carries only present field.
	auditsBeforePartial, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mutationTypeChatTriggerSourcesUpdated, TargetID: projA.ID})
	require.NoError(t, err)
	rr = doChatTriggerOracleReq(t, srv, projAdmin, http.MethodPut, sourcesPathA, map[string]any{"group": true})
	require.Equal(t, http.StatusOK, rr.Code, "partial PUT {group:true} with experiment off must succeed; body=%s", rr.Body.String())
	var afterPartialResp ChatTriggerSourcesResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &afterPartialResp))
	assert.True(t, afterPartialResp.Group)
	assert.True(t, afterPartialResp.Direct, "absent direct must be preserved")
	assert.False(t, afterPartialResp.DirectActive)
	storedAfterPartial, err := s.GetChatTriggerProjectSource(ctx, projA.ID)
	require.NoError(t, err)
	assert.True(t, storedAfterPartial.GroupEnabled)
	assert.True(t, storedAfterPartial.DirectEnabled, "stored DirectEnabled must remain true")
	_, err = s.GetTriggerEvent(ctx, dmEvOffID)
	assert.NoError(t, err, "partial PUT {group:true} must NOT purge direct event")
	_, err = s.GetTriggerEvent(ctx, grpEvOffID)
	assert.NoError(t, err)

	auditsAfterPartial, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mutationTypeChatTriggerSourcesUpdated, TargetID: projA.ID})
	require.NoError(t, err)
	require.Len(t, auditsAfterPartial, len(auditsBeforePartial)+1)
	var latestPartialAudit map[string]any
	require.NoError(t, json.Unmarshal([]byte(auditsAfterPartial[len(auditsAfterPartial)-1].AfterSummary), &latestPartialAudit))
	assert.Equal(t, true, latestPartialAudit["group"], "audit must carry present field group")
	_, hasDirectInPartialAudit := latestPartialAudit["direct"]
	assert.False(t, hasDirectInPartialAudit, "audit must omit absent field direct")
	assert.Equal(t, true, latestPartialAudit["direct_before"])
	assert.Equal(t, true, latestPartialAudit["direct_after"])

	// Repeat partial PUT {group:true} -> no-op, silent (no new audit).
	rr = doChatTriggerOracleReq(t, srv, projAdmin, http.MethodPut, sourcesPathA, map[string]any{"group": true})
	require.Equal(t, http.StatusOK, rr.Code)
	auditsAfterNoOp, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mutationTypeChatTriggerSourcesUpdated, TargetID: projA.ID})
	require.NoError(t, err)
	assert.Len(t, auditsAfterNoOp, len(auditsAfterPartial), "no-op partial PUT must emit zero audit records")

	// PUT {direct:true} while experiment off -> 400 naming experiment.
	rr = doChatTriggerOracleReq(t, srv, projAdmin, http.MethodPut, sourcesPathA, map[string]any{"direct": true})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), experiments.ChatTriggersDirect)

	// Explicit PUT {direct:false} while experiment off -> honoured, purges direct data, preserves group, audits only "direct".
	rr = doChatTriggerOracleReq(t, srv, projAdmin, http.MethodPut, sourcesPathA, map[string]any{"direct": false})
	require.Equal(t, http.StatusOK, rr.Code, "explicit PUT {direct:false} with experiment off must succeed; body=%s", rr.Body.String())
	_, err = s.GetTriggerEvent(ctx, dmEvOffID)
	assert.ErrorIs(t, err, store.ErrNotFound, "explicit PUT {direct:false} while experiment off must purge direct event")
	_, err = s.GetTriggerEvent(ctx, grpEvOffID)
	assert.NoError(t, err, "explicit PUT {direct:false} must preserve group event")
	auditsAfterExplicitOff, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mutationTypeChatTriggerSourcesUpdated, TargetID: projA.ID})
	require.NoError(t, err)
	require.Len(t, auditsAfterExplicitOff, len(auditsAfterNoOp)+1)
	var latestExplicitOffAudit map[string]any
	require.NoError(t, json.Unmarshal([]byte(auditsAfterExplicitOff[len(auditsAfterExplicitOff)-1].AfterSummary), &latestExplicitOffAudit))
	assert.Equal(t, false, latestExplicitOffAudit["direct"])
	_, hasGroupInExplicitOff := latestExplicitOffAudit["group"]
	assert.False(t, hasGroupInExplicitOff)
	assert.Equal(t, true, latestExplicitOffAudit["direct_before"])
	assert.Equal(t, false, latestExplicitOffAudit["direct_after"])

	// DELETE while experiment off with stored direct=true -> purges direct data, preserves group, deletes row.
	setDirectExp(true)
	rr = doChatTriggerOracleReq(t, srv, projOwner, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": true})
	require.Equal(t, http.StatusOK, rr.Code)
	dmEvDelOffID := seedChatEvFire(uuid.NewString(), "direct")
	setDirectExp(false)
	rr = doChatTriggerOracleReq(t, srv, projOwner, http.MethodDelete, sourcesPathA, nil)
	require.Equal(t, http.StatusOK, rr.Code, "DELETE while experiment off must succeed; body=%s", rr.Body.String())
	_, err = s.GetTriggerEvent(ctx, dmEvDelOffID)
	assert.ErrorIs(t, err, store.ErrNotFound, "DELETE while experiment off with stored direct=true must purge direct event")
	_, err = s.GetTriggerEvent(ctx, grpEvOffID)
	assert.NoError(t, err, "DELETE must preserve group event")
	_, err = s.GetChatTriggerProjectSource(ctx, projA.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "DELETE must remove the project source row")

	// 8. Ruling 2 / SEC3R4-1D per-kind purge matrix with experiment on.
	setDirectExp(true)
	rr = doChatTriggerOracleReq(t, srv, projOwner, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": true})
	require.Equal(t, http.StatusOK, rr.Code)
	grpEvID := seedChatEvFire(uuid.NewString(), "group")
	dmEv1ID := seedChatEvFire(uuid.NewString(), "direct")
	dmEv2ID := seedChatEvFire(uuid.NewString(), "direct")

	// PUT {group: true, direct: false} (direct true->false): purges direct events, preserves group event.
	rr = doChatTriggerOracleReq(t, srv, projAdmin, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": false})
	require.Equal(t, http.StatusOK, rr.Code)
	_, err = s.GetTriggerEvent(ctx, dmEv1ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "direct true->false must purge direct event 1")
	_, err = s.GetTriggerEvent(ctx, dmEv2ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "direct true->false must purge direct event 2")
	_, err = s.GetTriggerEvent(ctx, grpEvID)
	assert.NoError(t, err, "direct true->false must preserve group event")

	// PUT {group: false, direct: false} (group true->false): does NOT purge group event (Ruling 2).
	rr = doChatTriggerOracleReq(t, srv, projAdmin, http.MethodPut, sourcesPathA, map[string]any{"group": false, "direct": false})
	require.Equal(t, http.StatusOK, rr.Code)
	_, err = s.GetTriggerEvent(ctx, grpEvID)
	assert.NoError(t, err, "group true->false must NOT purge group event")

	// Re-enable both, seed a new direct event, then DELETE -> purges direct event, preserves group event, writes deleted audit.
	rr = doChatTriggerOracleReq(t, srv, projOwner, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": true})
	require.Equal(t, http.StatusOK, rr.Code)
	dmEv3ID := seedChatEvFire(uuid.NewString(), "direct")
	rr = doChatTriggerOracleReq(t, srv, projOwner, http.MethodDelete, sourcesPathA, nil)
	require.Equal(t, http.StatusOK, rr.Code)
	_, err = s.GetTriggerEvent(ctx, dmEv3ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "DELETE with direct=true must purge direct event")
	_, err = s.GetTriggerEvent(ctx, grpEvID)
	assert.NoError(t, err, "DELETE must preserve group event")
	delAudits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: mutationTypeChatTriggerSourcesDeleted, TargetID: projA.ID})
	require.NoError(t, err)
	require.Len(t, delAudits, 2)

	// 9. Scoped UAT coverage (SEC3R4-1A & SEC3R4-4A).
	if srv.uatService != nil {
		mintProj := func(targetProjID string, scopes ...string) string {
			key, _, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(owner.ID), CreateTokenParams{
				UserID: owner.ID, Name: "chat-src-proj-" + uuid.NewString()[:8], Boundary: projectBoundary(targetProjID), Scopes: scopes,
			})
			require.NoError(t, mErr)
			return key
		}
		projReadTok := mintProj(projA.ID, "project:read")
		projManageTok := mintProj(projA.ID, "trigger:chat_manage")
		otherProjTok := mintProj(projB.ID, "project:read", "trigger:chat_manage")

		assert.Equal(t, http.StatusOK, doRequestWithToken(t, srv, projReadTok, http.MethodGet, sourcesPathA, nil).Code)
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, otherProjTok, http.MethodGet, sourcesPathA, nil).Code)
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, projReadTok, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": false}).Code)
		assert.Equal(t, http.StatusForbidden, doRequestWithToken(t, srv, otherProjTok, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": false}).Code)
		assert.Equal(t, http.StatusOK, doRequestWithToken(t, srv, projManageTok, http.MethodPut, sourcesPathA, map[string]any{"group": true, "direct": false}).Code)
		assert.Equal(t, http.StatusOK, doRequestWithToken(t, srv, projManageTok, http.MethodDelete, sourcesPathA, nil).Code)
	}

	// 10. Ruling 4 / SEC3R4-2B & 2C: uniform non-oracle 404 on authorizeChatTriggerSource.
	projBGroup := &store.Conversation{
		ID: uuid.NewString(), Kind: "group", Surface: "native",
		ExternalRef: "thread:" + projB.ID + ":secret-b", ProjectID: &projB.ID, DriftState: "active",
	}
	require.NoError(t, s.CreateConversation(ctx, projBGroup))

	agentA := &store.Agent{
		ID: uuid.NewString(), Slug: "ag-r4", Name: "Ag R4", ProjectID: projA.ID, Phase: "running", CreatedBy: owner.ID,
	}
	require.NoError(t, s.CreateAgent(ctx, agentA))
	dmKey, err := messages.DMConversationKey("agent", agentA.ID, "user", owner.ID)
	require.NoError(t, err)
	dmConv := &store.Conversation{
		ID: uuid.NewString(), Kind: "direct", Surface: "native", ExternalRef: dmKey, DriftState: "active",
	}
	require.NoError(t, s.CreateConversation(ctx, dmConv))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: dmConv.ID, PrincipalKind: "user", PrincipalID: owner.ID, Role: "member", JoinedAt: now,
	}))
	require.NoError(t, s.AddParticipant(ctx, &store.ConversationParticipant{
		ID: uuid.NewString(), ConversationID: dmConv.ID, PrincipalKind: "agent", PrincipalID: agentA.ID, Role: "member", JoinedAt: now,
	}))

	triggersPathA := "/api/v1/projects/" + projA.ID + "/triggers"
	mkMsgTrigger := func(name, sourceID string) map[string]any {
		return map[string]any{
			"name":   name,
			"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": sourceID},
			"match":  map[string]any{"types": []string{"chat.message.text"}},
			"action": map[string]any{"type": store.TriggerActionMessage, "agentId": agentA.ID, "message": "hi"},
		}
	}

	r1 := doChatTriggerOracleReq(t, srv, projMember, http.MethodPost, triggersPathA, mkMsgTrigger("probe-1", uuid.NewString()))
	r2 := doChatTriggerOracleReq(t, srv, projMember, http.MethodPost, triggersPathA, mkMsgTrigger("probe-2", projBGroup.ID))
	r3 := doChatTriggerOracleReq(t, srv, projMember, http.MethodPost, triggersPathA, mkMsgTrigger("probe-3", dmConv.ID))
	assert.Equal(t, http.StatusNotFound, r1.Code)
	assert.Equal(t, r1.Code, r2.Code)
	assert.Equal(t, r1.Code, r3.Code)
	assert.JSONEq(t, r1.Body.String(), r2.Body.String(), "nonexistent vs ProjB group must return identical 404")
	assert.JSONEq(t, r1.Body.String(), r3.Body.String(), "nonexistent vs ProjA DM must return identical 404")

	// Empty source.id succeeds as dormant trigger while both flags remain false (SEC3R4-2C).
	dormantRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, triggersPathA, mkMsgTrigger("dormant-proj-wide", ""))
	assert.Equal(t, http.StatusCreated, dormantRR.Code, "dormant empty source.id must succeed with flags off; body=%s", dormantRR.Body.String())
	_, err = s.GetChatTriggerProjectSource(ctx, projA.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "dormant trigger create must leave flags off")

	// DM user participant with react-only trigger while direct_enabled=false -> 400 with `--direct` hint, never enables implicitly.
	reactDM := map[string]any{
		"name":   "dm-react-hint",
		"source": map[string]any{"kind": store.TriggerSourceKindChat, "id": dmConv.ID},
		"match":  map[string]any{"types": []string{"chat.message.text"}},
		"action": map[string]any{"type": store.TriggerActionReact, "emoji": "👍"},
	}
	dmHintRR := doChatTriggerOracleReq(t, srv, owner, http.MethodPost, triggersPathA, reactDM)
	assert.Equal(t, http.StatusBadRequest, dmHintRR.Code, "DM react create while direct_enabled=false must return 400; body=%s", dmHintRR.Body.String())
	assert.Contains(t, dmHintRR.Body.String(), "scion trigger chat enable --direct")
	_, err = s.GetChatTriggerProjectSource(ctx, projA.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "DM hint refusal must never enable implicitly")

	// 11. SEC3R4-1C [D3]: with group_enabled=true on projA, a projectless legacy group
	// (conv.ProjectID == nil) and a Project B group emit 0 events in Project A.
	require.NoError(t, s.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID: projA.ID, GroupEnabled: true, DirectEnabled: false, UpdatedBy: owner.ID,
	}))
	projectlessGroup := &store.Conversation{
		ID: uuid.NewString(), Kind: "group", Surface: "native",
		ExternalRef: "thread:legacy-projectless-" + uuid.NewString()[:8], DriftState: "active",
	}
	require.NoError(t, s.CreateConversation(ctx, projectlessGroup))
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: projA.ID, ConversationID: projectlessGroup.ID, MessageID: uuid.NewString(),
		Body: "projectless legacy group", SenderKind: "user", SenderID: owner.ID,
	})
	srv.emitChatTriggerEvent(ctx, chatTriggerEmitInput{
		ProjectID: projA.ID, ConversationID: projBGroup.ID, MessageID: uuid.NewString(),
		Body: "project B group", SenderKind: "user", SenderID: owner.ID,
	})
	for _, cid := range []string{projectlessGroup.ID, projBGroup.ID} {
		evs, listErr := s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: cid}, store.ListOptions{Limit: 10})
		require.NoError(t, listErr)
		assert.Empty(t, evs.Items, "[D3]: conversation %s must emit 0 events in projA", cid)
	}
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

	// 2. Enable group chat trigger source, create a target agent + active chat trigger (with
	// real InitiatorAttribution and offline="queue" for live e2e delivery, R2),
	// and post a message with an @email mention [D2].
	sourcesPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat"
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPut, sourcesPath, map[string]any{
		"group":  true,
		"direct": false,
	})
	require.Equal(t, http.StatusOK, rr.Code, "enabling group chat source must succeed; body=%s", rr.Body.String())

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

	// 6. Disable group chat source -> association auth fails closed on later evaluation (GO #3).
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, sourcesPath, nil)
	require.Equal(t, http.StatusOK, rr.Code)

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

// TestChatTriggerDeleteTopic_PurgesBindingsEventsFiresAndRefusesAuth verifies:
//  1. DELETE /api/v1/chat/topics/{topicId} purges chat trigger_events (including
//     facts) and trigger_fires, and authorizeChatEventSource returns false.
//  2. DELETE /api/v1/conversations/{id} (with webChatStore enabled) purges the
//     same rows and authorizeChatEventSource returns false.
//  3. Backstop: if a conversation is soft-deleted while the project chat source
//     flag remains enabled, authorizeChatEventSource refuses (false).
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

		sourcesPath := "/api/v1/projects/" + projA.ID + "/trigger-sources/chat"
		rr := doChatTriggerOracleReq(t, srv, owner, http.MethodPut, sourcesPath, map[string]any{"group": true, "direct": false})
		require.Equal(t, http.StatusOK, rr.Code, "enable group chat source failed: %s", rr.Body.String())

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

	remEvs, err = s.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projA.ID, SourceKind: store.TriggerSourceKindChat, SourceID: conv2.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, remEvs.Items, "chat trigger_events must be deleted on conversation delete")
	remFires, err = s.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: projA.ID, TriggerID: tr2.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, remFires.Items, "chat trigger_fires must be deleted on conversation delete")
	authOK, authErr = authorizeChatEventSource(ctx, srv, &ev2)
	require.NoError(t, authErr)
	assert.False(t, authOK, "authorizeChatEventSource must refuse after conversation delete")

	// 3. Backstop: soft-deleting a conversation via webChatStore directly still causes
	// authorizeChatEventSource to re-load the conversation and refuse (H2 ruling).
	topic3ID, _, _, ev3 := createBoundTopicWithEventAndFire("backstop-route", "SECRET_BACKSTOP_BODY")
	require.NoError(t, srv.webChatStore.DeleteTopicWithOptions(ctx, topic3ID, DeleteTopicOptions{}))

	authOK, authErr = authorizeChatEventSource(ctx, srv, &ev3)
	require.NoError(t, authErr)
	assert.False(t, authOK, "authorizeChatEventSource must refuse when conversation is soft-deleted")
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
	require.NoError(t, s.UpsertChatTriggerProjectSource(ctx, &store.ChatTriggerProjectSource{
		ProjectID:    projA.ID,
		GroupEnabled: true,
		UpdatedBy:    owner.ID,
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
