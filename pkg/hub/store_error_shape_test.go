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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// failingAckMountsDispatcher returns a configured error from
// DispatchAgentAcknowledgeMounts so store-error-shape tests can verify the
// fallback error path in handleAgentAcknowledgeMounts.
type failingAckMountsDispatcher struct {
	AgentDispatcher
	err error
}

func (d *failingAckMountsDispatcher) DispatchAgentAcknowledgeMounts(_ context.Context, _ *store.Agent, _ string) (*AcknowledgeMountsResponse, error) {
	return nil, d.err
}

// failingReactionDetailWebChatStore wraps a WebChatStore and overrides
// GetMessageReactionDetail to return an injected error.
type failingReactionDetailWebChatStore struct {
	WebChatStore
	webchat.MessageReactionStore
	err error
}

func (f *failingReactionDetailWebChatStore) GetMessageReactionDetail(_ context.Context, _, _, _ string) (store.MessageReactions, error) {
	return store.MessageReactions{}, f.err
}

// reactionHookStore embeds HookStore alongside the inner store.ReactionWriter
// so reactionWriterFrom(srv.store) succeeds when injecting store faults into
// handleConversationMessageReaction.
type reactionHookStore struct {
	*hubstorefakes.HookStore
	store.ReactionWriter
}

func enableTestExperiments(t *testing.T, srv *Server, overrides map[string]bool) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"overrides": overrides})
	require.NoError(t, err)
	fake := newFakeHubSettingStore()
	fake.seed("experiments", json.RawMessage(raw))
	ops := NewOperationalSettings(fake, emptyKoanf(), emptyKoanf())
	_, err = ops.Refresh(context.Background())
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
}

func attachTestWebChatStore(t *testing.T, srv *Server, s store.Store) WebChatStore {
	t.Helper()
	type dbProvider interface {
		DB() *sql.DB
	}
	p, ok := s.(dbProvider)
	require.True(t, ok)
	wcs := NewWebChatStore(p.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)
	return wcs
}

func createStoreErrTestAdmin(t *testing.T, s store.Store, prefix string) (*store.User, UserIdentity) {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          api.NewUUID(),
		Email:       prefix + "@example.com",
		DisplayName: prefix,
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, u))
	superRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: superRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      u.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        store.SystemReconcileCreatedBy,
		CreatedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	return u, NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "session")
}

// TestAgentAcknowledgeMounts_StoreErrorShape verifies handleAgentAcknowledgeMounts
// maps store and dispatch errors via writeStoreErr (ptone/scion#11267).
func TestAgentAcknowledgeMounts_StoreErrorShape(t *testing.T) {
	t.Run("agent_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		_, adminIdent := createStoreErrTestAdmin(t, s, "ackmounts-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+missingID+"/acknowledge-mounts", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleAgentAcknowledgeMounts(rr, req, missingID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Agent not found")
	})

	t.Run("dispatch_internal_error", func(t *testing.T) {
		srv, s := testServer(t)
		_, adminIdent := createStoreErrTestAdmin(t, s, "ackmounts-dispatch-err")
		_, agent, _ := setupConvTestData(t, s)
		srv.SetDispatcher(&failingAckMountsDispatcher{
			AgentDispatcher: srv.GetDispatcher(),
			err:             errors.New("injected dispatch failure"),
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/acknowledge-mounts", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleAgentAcknowledgeMounts(rr, req, agent.ID)

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})
}

// TestAgentHoldLift_StoreErrorShape verifies handleAgentHoldLift maps store
// errors via writeStoreErr (ptone/scion#11267).
func TestAgentHoldLift_StoreErrorShape(t *testing.T) {
	t.Run("agent_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		_, adminIdent := createStoreErrTestAdmin(t, s, "holdlift-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+missingID+"/hold/lift", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleAgentHoldLift(rr, req, missingID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Agent not found")
	})

	t.Run("agent_internal_error", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetAgent: func(_ context.Context, _ string) (*store.Agent, error) {
					return nil, errors.New("injected store failure")
				},
			}
		})
		_, adminIdent := createStoreErrTestAdmin(t, s, "holdlift-err")
		agentID := api.NewUUID()

		fault.Arm()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/hold/lift", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleAgentHoldLift(rr, req, agentID)

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})
}

// TestChatPrefs_StoreErrorShape verifies handleChatPrefs maps store errors via
// writeStoreErr (ptone/scion#11267).
func TestChatPrefs_StoreErrorShape(t *testing.T) {
	t.Run("agent_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		attachTestWebChatStore(t, srv, s)
		_, adminIdent := createStoreErrTestAdmin(t, s, "chatprefs-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/prefs?agentId="+missingID, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleChatPrefs(rr, req)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Agent not found")
	})

	t.Run("agent_internal_error", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetAgent: func(_ context.Context, _ string) (*store.Agent, error) {
					return nil, errors.New("injected store failure")
				},
			}
		})
		attachTestWebChatStore(t, srv, s)
		_, adminIdent := createStoreErrTestAdmin(t, s, "chatprefs-err")
		agentID := api.NewUUID()

		fault.Arm()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/prefs?agentId="+agentID, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleChatPrefs(rr, req)

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})
}

// TestChatV2Interagent_StoreErrorShape verifies handleConversationInteragent
// maps store errors via writeStoreErr (ptone/scion#11267).
func TestChatV2Interagent_StoreErrorShape(t *testing.T) {
	t.Run("message_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		admin, adminIdent := createStoreErrTestAdmin(t, s, "interagent-msg-notfound")
		_, agent, _ := setupConvTestData(t, s)
		dmKey := fmt.Sprintf("dm:agent:%s:user:%s", agent.ID, admin.ID)
		missingMsgID := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/conversations/placeholder/interagent?messageId="+missingMsgID, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleConversationInteragent(rr, req, dmKey)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message not found")
	})

	t.Run("agent_internal_error", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetAgent: func(_ context.Context, _ string) (*store.Agent, error) {
					return nil, errors.New("injected store failure")
				},
			}
		})
		admin, adminIdent := createStoreErrTestAdmin(t, s, "interagent-agent-err")
		_, agent, _ := setupConvTestData(t, s)
		dmKey := fmt.Sprintf("dm:agent:%s:user:%s", agent.ID, admin.ID)
		msgID := api.NewUUID()

		fault.Arm()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/conversations/placeholder/interagent?messageId="+msgID, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleConversationInteragent(rr, req, dmKey)

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})
}

// TestMessagePolicies_StoreErrorShape verifies message policy handlers map
// store errors via writeStoreErr (ptone/scion#11267).
func TestMessagePolicies_StoreErrorShape(t *testing.T) {
	t.Run("project_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		enableTestExperiments(t, srv, map[string]bool{experiments.MessagePolicies: true})
		_, adminIdent := createStoreErrTestAdmin(t, s, "mp-proj-notfound")
		missingProjectID := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+missingProjectID+"/message-policies", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleProjectMessagePolicies(rr, req, missingProjectID, "")

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Project not found")
	})

	t.Run("get_policy_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		enableTestExperiments(t, srv, map[string]bool{experiments.MessagePolicies: true})
		_, adminIdent := createStoreErrTestAdmin(t, s, "mp-get-notfound")
		project, _, _ := setupConvTestData(t, s)
		missingPolicy := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.ID+"/message-policies/"+missingPolicy, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleProjectMessagePolicies(rr, req, project.ID, missingPolicy)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message policy not found")
	})

	t.Run("patch_policy_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		enableTestExperiments(t, srv, map[string]bool{experiments.MessagePolicies: true})
		_, adminIdent := createStoreErrTestAdmin(t, s, "mp-patch-notfound")
		project, _, _ := setupConvTestData(t, s)
		missingPolicy := api.NewUUID()

		req := httptest.NewRequest(http.MethodPatch, "/api/v1/projects/"+project.ID+"/message-policies/"+missingPolicy, bytes.NewBufferString(`{}`))
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleProjectMessagePolicies(rr, req, project.ID, missingPolicy)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message policy not found")
	})

	t.Run("delete_policy_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		enableTestExperiments(t, srv, map[string]bool{experiments.MessagePolicies: true})
		_, adminIdent := createStoreErrTestAdmin(t, s, "mp-delete-notfound")
		project, _, _ := setupConvTestData(t, s)
		missingPolicy := api.NewUUID()

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/projects/"+project.ID+"/message-policies/"+missingPolicy, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleProjectMessagePolicies(rr, req, project.ID, missingPolicy)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message policy not found")
	})

	t.Run("test_policy_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		enableTestExperiments(t, srv, map[string]bool{experiments.MessagePolicies: true})
		_, adminIdent := createStoreErrTestAdmin(t, s, "mp-test-notfound")
		project, _, _ := setupConvTestData(t, s)
		missingPolicy := api.NewUUID()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project.ID+"/message-policies/"+missingPolicy+"/test", bytes.NewBufferString(`{}`))
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleProjectMessagePolicies(rr, req, project.ID, missingPolicy+"/test")

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message policy not found")
	})

	t.Run("decisions_policy_path_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		enableTestExperiments(t, srv, map[string]bool{experiments.MessagePolicies: true})
		_, adminIdent := createStoreErrTestAdmin(t, s, "mp-dec-path-notfound")
		project, _, _ := setupConvTestData(t, s)
		missingPolicy := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.ID+"/message-policies/"+missingPolicy+"/decisions", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleProjectMessagePolicies(rr, req, project.ID, missingPolicy+"/decisions")

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message policy not found")
	})

	t.Run("decisions_policy_query_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		enableTestExperiments(t, srv, map[string]bool{experiments.MessagePolicies: true})
		_, adminIdent := createStoreErrTestAdmin(t, s, "mp-dec-query-notfound")
		project, _, _ := setupConvTestData(t, s)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.ID+"/message-policies/decisions?policy_id=no-such-policy", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleProjectMessagePolicies(rr, req, project.ID, "decisions")

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message policy not found")
	})

	t.Run("list_policies_internal_error", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnListMessagePolicies: func(_ context.Context, _ store.MessagePolicyFilter, _ store.ListOptions) (*store.ListResult[store.MessagePolicy], error) {
					return nil, errors.New("injected store failure")
				},
			}
		})
		enableTestExperiments(t, srv, map[string]bool{experiments.MessagePolicies: true})
		_, adminIdent := createStoreErrTestAdmin(t, s, "mp-list-err")
		project, _, _ := setupConvTestData(t, s)

		fault.Arm()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.ID+"/message-policies", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), adminIdent))
		rr := httptest.NewRecorder()
		srv.handleProjectMessagePolicies(rr, req, project.ID, "")

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})
}

// TestMessages_StoreErrorShape verifies message handlers map store errors via
// writeStoreErr (ptone/scion#11267).
func TestMessages_StoreErrorShape(t *testing.T) {
	t.Run("get_message_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		_, userIdent := createStoreErrTestAdmin(t, s, "msg-get-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+missingID, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), userIdent))
		rr := httptest.NewRecorder()
		srv.handleMessageRoutes(rr, req)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message not found")
	})

	t.Run("mark_read_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		_, userIdent := createStoreErrTestAdmin(t, s, "msg-read-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/messages/"+missingID+"/read", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), userIdent))
		rr := httptest.NewRecorder()
		srv.handleMessageRoutes(rr, req)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message not found")
	})

	t.Run("delivery_internal_error", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetMessage: func(_ context.Context, _ string) (*store.Message, error) {
					return nil, errors.New("injected store failure")
				},
			}
		})
		enableTestExperiments(t, srv, map[string]bool{experiments.MessageDeliveryStatus: true})
		_, userIdent := createStoreErrTestAdmin(t, s, "msg-delivery-err")
		msgID := api.NewUUID()

		fault.Arm()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/messages/"+msgID+"/delivery", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), userIdent))
		rr := httptest.NewRecorder()
		srv.handleGetMessageDelivery(rr, req, msgID)

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})
}

// TestNotifications_StoreErrorShape verifies notification, subscription, and
// subscription-template handlers map store errors via writeStoreErr
// (ptone/scion#11267).
func TestNotifications_StoreErrorShape(t *testing.T) {
	t.Run("ack_notification_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		_, userIdent := createStoreErrTestAdmin(t, s, "notif-ack-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/"+missingID+"/ack", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), userIdent))
		rr := httptest.NewRecorder()
		srv.handleNotificationRoutes(rr, req)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Notification not found")
	})

	t.Run("patch_subscription_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		_, userIdent := createStoreErrTestAdmin(t, s, "notif-sub-patch-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodPatch, "/api/v1/notifications/subscriptions/"+missingID, bytes.NewBufferString(`{"triggerActivities":["COMPLETED"]}`))
		req = req.WithContext(contextWithIdentity(req.Context(), userIdent))
		rr := httptest.NewRecorder()
		srv.handleNotificationRoutes(rr, req)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Subscription not found")
	})

	t.Run("delete_subscription_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		_, userIdent := createStoreErrTestAdmin(t, s, "notif-sub-del-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/notifications/subscriptions/"+missingID, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), userIdent))
		rr := httptest.NewRecorder()
		srv.handleNotificationRoutes(rr, req)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Subscription not found")
	})

	t.Run("delete_template_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		_, userIdent := createStoreErrTestAdmin(t, s, "notif-tmpl-del-notfound")
		missingID := api.NewUUID()

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/notifications/templates/"+missingID, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), userIdent))
		rr := httptest.NewRecorder()
		srv.handleNotificationRoutes(rr, req)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Template not found")
	})
}

// TestReactions_StoreErrorShape verifies reaction handlers map store errors
// via writeStoreErr (ptone/scion#11267).
func TestReactions_StoreErrorShape(t *testing.T) {
	t.Run("write_reaction_conversation_internal_error", func(t *testing.T) {
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *reactionHookStore {
			rw, ok := inner.(store.ReactionWriter)
			require.True(t, ok, "inner store must implement store.ReactionWriter")
			return &reactionHookStore{
				HookStore: &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnGetConversation: func(_ context.Context, _ string) (*store.Conversation, error) {
						return nil, errors.New("injected store failure")
					},
				},
				ReactionWriter: rw,
			}
		})
		enableTestExperiments(t, srv, map[string]bool{experiments.ChatReactions: true})
		_, userIdent := createStoreErrTestAdmin(t, s, "react-conv-err")
		convID := api.NewUUID()
		msgID := api.NewUUID()

		fault.Arm()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/conversations/"+convID+"/messages/"+msgID+"/reactions/thumbs_up", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), userIdent))
		rr := httptest.NewRecorder()
		srv.handleConversationMessageReaction(rr, req, convID, msgID, "thumbs_up")

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})

	t.Run("get_reactions_detail_not_found", func(t *testing.T) {
		srv, s := testServer(t)
		enableTestExperiments(t, srv, map[string]bool{experiments.ChatReactions: true})
		wcs := attachTestWebChatStore(t, srv, s)
		rs := messageReactionStoreFrom(wcs)
		require.NotNil(t, rs, "sqlite webchat store must implement MessageReactionStore")
		srv.SetWebChatStore(&failingReactionDetailWebChatStore{
			WebChatStore:         wcs,
			MessageReactionStore: rs,
			err:                  store.ErrNotFound,
		})
		project, agent, conv := setupConvTestData(t, s)
		addConvParticipant(t, s, conv.ID, "agent", agent.ID)
		msg := &store.Message{
			ID:             api.NewUUID(),
			ProjectID:      project.ID,
			ConversationID: conv.ID,
			Sender:         "agent:" + agent.Slug,
			SenderID:       agent.ID,
			Recipient:      "agent:" + agent.Slug,
			RecipientID:    agent.ID,
			Msg:            "hello",
			Type:           "instruction",
			CreatedAt:      time.Now().UTC(),
		}
		require.NoError(t, s.CreateMessage(context.Background(), msg))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+conv.ID+"/messages/"+msg.ID+"/reactions", nil)
		req = req.WithContext(projectReaderAgentContext(t, s, agent.ID, project.ID))
		rr := httptest.NewRecorder()
		srv.handleGetConversationMessageReactions(rr, req, conv.ID, msg.ID)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Message not found")
	})
}

// TestRoles_StoreErrorShape verifies deleteRoleBinding maps the super-admin
// role definition lookup error via writeStoreErr rather than passing a label
// as requestID (ptone/scion#11267).
func TestRoles_StoreErrorShape(t *testing.T) {
	setupBinding := func(t *testing.T, onLookup func(context.Context, string, string) (*store.RoleDefinition, error)) (*Server, *store.RoleBinding, UserIdentity, *storeFaultSwitch) {
		t.Helper()
		srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store:                     inner,
				Fault:                     f,
				OnGetRoleDefinitionByName: onLookup,
			}
		})
		ctx := context.Background()
		admin, adminIdent := createStoreErrTestAdmin(t, s, "roles-del-err")
		target := &store.User{
			ID:          api.NewUUID(),
			Email:       "roles-del-target@example.com",
			DisplayName: "roles-del-target",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Created:     time.Now().UTC(),
		}
		require.NoError(t, s.CreateUser(ctx, target))
		rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
		require.NoError(t, err)
		binding, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               api.NewUUID(),
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      target.ID,
			ScopeType:        store.RoleScopeSystem,
			ScopeID:          "",
			CreatedBy:        admin.ID,
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)
		return srv, binding, adminIdent, fault
	}

	t.Run("super_admin_role_def_not_found", func(t *testing.T) {
		srv, binding, adminIdent, fault := setupBinding(t, func(_ context.Context, _, _ string) (*store.RoleDefinition, error) {
			return nil, store.ErrNotFound
		})
		fault.Arm()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/role-bindings/"+binding.ID, nil)
		reqCtx := contextWithCredentialContext(contextWithIdentity(req.Context(), adminIdent), credentialContextForIdentity(adminIdent))
		req = req.WithContext(reqCtx)
		rr := httptest.NewRecorder()
		srv.deleteRoleBinding(rr, req, binding.ID, adminIdent)

		assertStoreErrorResponse(t, rr, http.StatusNotFound, ErrCodeNotFound, "Role Definition not found")
	})

	t.Run("super_admin_role_def_internal_error", func(t *testing.T) {
		srv, binding, adminIdent, fault := setupBinding(t, func(_ context.Context, _, _ string) (*store.RoleDefinition, error) {
			return nil, errors.New("injected store failure")
		})
		fault.Arm()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/role-bindings/"+binding.ID, nil)
		reqCtx := contextWithCredentialContext(contextWithIdentity(req.Context(), adminIdent), credentialContextForIdentity(adminIdent))
		req = req.WithContext(reqCtx)
		rr := httptest.NewRecorder()
		srv.deleteRoleBinding(rr, req, binding.ID, adminIdent)

		assertStoreErrorResponse(t, rr, http.StatusInternalServerError, ErrCodeInternalError, "Internal server error")
	})
}
