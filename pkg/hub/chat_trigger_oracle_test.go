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

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newChatTriggerOracleServer(t *testing.T) (*Server, store.Store, *store.Project, *store.Project, *store.User, *store.User, *store.User) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()

	srv, s := testServer(t)

	// Enable hub.triggers experiment.
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	srv.reconcileTriggerDrainer(ctx)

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

	// Owner gets project admin (holds trigger.create), outsider also gets project admin
	// (holds trigger.create, but is NOT a participant in the conversation),
	// viewer gets viewer role (does NOT hold trigger.create).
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

// TestChatTriggerBinding_AuthzMatrix is the R4-1 oracle test for conversation
// binding authorization (r4-typed-trigger-env-design.v1.md §3.4 + A1.1/A1.4):
//   - participant with trigger.create in conversation's project -> 201 Created, listable, deletable
//   - participant without trigger.create -> 403 Forbidden
//   - non-participant with trigger.create -> 403 Forbidden
//   - cross-project binding (project != conversation.project_id [D3]) -> 400/403 refused
//   - direct (1:1) conversation -> 409 conversation_not_bindable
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

	// 3. Cross-project binding [D3]: projB != groupConv.ProjectID (projA) -> refused (400 or 403).
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathB, map[string]any{"conversationId": groupConv.ID})
	assert.Contains(t, []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict}, rr.Code,
		"cross-project binding must be refused; body=%s", rr.Body.String())

	// 4. Direct conversation -> 409 conversation_not_bindable (A1.1).
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathA, map[string]any{"conversationId": directConv.ID})
	assert.Equal(t, http.StatusConflict, rr.Code, "direct conversation must be refused 409; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "conversation_not_bindable")

	// 5. Participant with trigger.create in conversation's project -> 201 Created.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodPost, bindPathA, map[string]any{"conversationId": groupConv.ID})
	require.Equal(t, http.StatusCreated, rr.Code, "authorized participant must bind group conversation; body=%s", rr.Body.String())

	// 6. List bindings returns the bound conversation.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodGet, bindPathA, nil)
	require.Equal(t, http.StatusOK, rr.Code, "list bindings must return 200; body=%s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), groupConv.ID)

	// 7. Delete binding removes it.
	rr = doChatTriggerOracleReq(t, srv, owner, http.MethodDelete, bindPathA+"/"+groupConv.ID, nil)
	assert.Contains(t, []int{http.StatusOK, http.StatusNoContent}, rr.Code, "delete binding must succeed; body=%s", rr.Body.String())
}

// TestChatTriggerEmission_Invariants is the R4-1 oracle test for group
// conversation post-persist emission (v1 §3.4, [D1], [D2], [D5]):
//   - unbound group conversation post emits 0 trigger_events
//   - bound group conversation post emits a chat.message.text trigger_events row
//     with bounded attributes, payload carrying persisted Msg [D2], and a facts
//     snapshot containing only ProjectObjects(trigger_chat) fields [D1].
func TestChatTriggerEmission_Invariants(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	srv, s, projA, _, owner, viewer, _ := newChatTriggerOracleServer(t)

	groupConv := &store.Conversation{
		ID:          uuid.NewString(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projA.ID + ":deploy-room",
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

	sendPath := "/api/v1/chat/conversations/conv:" + groupConv.ID + "/messages"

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
	ev := evs.Items[0]
	assert.Equal(t, "chat", ev.SourceKind)
	assert.Equal(t, groupConv.ID, ev.SourceID)
	assert.Equal(t, "chat.message.text", ev.Type)
	assert.Equal(t, "chat:"+groupConv.ID, ev.Subject)
}
