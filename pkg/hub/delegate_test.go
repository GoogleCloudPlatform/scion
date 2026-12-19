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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type spyDelegateDispatcher struct {
	AgentDispatcher
	mu         sync.Mutex
	dispatched []*messages.StructuredMessage
}

func (d *spyDelegateDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, _ string, _ bool, sm *messages.StructuredMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if sm != nil {
		cp := *sm
		d.dispatched = append(d.dispatched, &cp)
	}
	return nil
}

func (d *spyDelegateDispatcher) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.dispatched)
}

func (d *spyDelegateDispatcher) last() *messages.StructuredMessage {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.dispatched) == 0 {
		return nil
	}
	return d.dispatched[len(d.dispatched)-1]
}

func doDelegateUserRequest(t *testing.T, srv *Server, method, path string, user *store.User, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if user != nil {
		tok, _, err := srv.userTokenService.GenerateAccessToken(user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func doDelegateAgentRequest(t *testing.T, srv *Server, method, path, agentTok string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Agent-Token", agentTok)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func bindProjectRoleForDelegateTest(t *testing.T, s store.Store, userID, projectID, roleName string) string {
	t.Helper()
	ctx := context.Background()
	role, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	rb, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	return rb.ID
}

func TestDelegate_EndToEndAndSecurityInvariants(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	spyDisp := &spyDelegateDispatcher{}
	srv.dispatcher = spyDisp
	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.SetEventPublisher(pub)

	// Seed users: hub admin, Alice (project member), Bob (outsider).
	admin := &store.User{ID: uuid.NewString(), Email: "del-admin@example.com", DisplayName: "Admin", Role: "admin", Status: store.UserStatusActive}
	alice := &store.User{ID: uuid.NewString(), Email: "del-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	bob := &store.User{ID: uuid.NewString(), Email: "del-bob@example.com", DisplayName: "Bob", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, admin))
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))

	// Bind system roles.
	superRole, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: superRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)
	bindPricingTestSystemRole(t, s, alice.ID, store.SystemRoleHubMember)
	bindPricingTestSystemRole(t, s, bob.ID, store.SystemRoleHubMember)

	// Seed project and two agents (normal project-mode agent + message_mode=none agent).
	proj := &store.Project{ID: uuid.NewString(), Name: "Voice Project", Slug: "voice-project"}
	require.NoError(t, s.CreateProject(ctx, proj))
	aliceBindingID := bindProjectRoleForDelegateTest(t, s, alice.ID, proj.ID, store.ProjectRoleMember)

	buildAgent := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "build-agent",
		Name:        "Build Agent",
		ProjectID:   proj.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	silentAgent := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "silent-agent",
		Name:        "Silent Agent",
		ProjectID:   proj.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeNone,
	}
	require.NoError(t, s.CreateAgent(ctx, buildAgent))
	require.NoError(t, s.CreateAgent(ctx, silentAgent))

	agentTok, err := srv.GenerateAgentToken(buildAgent.ID, proj.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	// 1. Experiment OFF (default) => all delegate endpoints fail closed with 404.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, false)
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate", alice, nil).Code)
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId": buildAgent.ID,
		"message": "ping",
	}).Code)
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil).Code)

	// Enable hub.voice_mode.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// 2. Authentication boundaries: anonymous rejected (401), agent JWT rejected (403).
	assert.Equal(t, http.StatusUnauthorized, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate", nil, nil).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateAgentRequest(t, srv, http.MethodGet, "/api/v1/delegate", agentTok, nil).Code)

	// 3. One stable delegate per owning user.
	getRec1 := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate", alice, nil)
	require.Equal(t, http.StatusOK, getRec1.Code, getRec1.Body.String())
	var delResp1 hubdelegate.DelegateResponse
	require.NoError(t, json.Unmarshal(getRec1.Body.Bytes(), &delResp1))
	require.NotNil(t, delResp1.Delegate)
	aliceDelegateID := delResp1.Delegate.ID

	getRec2 := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate", alice, nil)
	require.Equal(t, http.StatusOK, getRec2.Code)
	var delResp2 hubdelegate.DelegateResponse
	require.NoError(t, json.Unmarshal(getRec2.Body.Bytes(), &delResp2))
	assert.Equal(t, aliceDelegateID, delResp2.Delegate.ID)

	// 4. Outbound delegate send: rejects unauthorized project (Bob) and message_mode=none.
	bobSend := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", bob, map[string]any{
		"agentId": buildAgent.ID,
		"message": "unauthorized attempt",
	})
	assert.Equal(t, http.StatusForbidden, bobSend.Code)

	noneSend := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId": silentAgent.ID,
		"message": "should fail on message_mode=none",
	})
	assert.Equal(t, http.StatusForbidden, noneSend.Code)

	// 5. Authorized outbound delegate send: distinct DM key, Hub-stamped sender_kind,
	// forged metadata stripped, excluded from webchat_dm and interagent views, audit recorded.
	sendRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId": buildAgent.ID,
		"message": "Ask the build agent what failed",
		"metadata": map[string]string{
			messages.MetadataSenderKind:    "forged-value",
			messages.MetadataSenderVisitor: "true",
		},
	})
	require.Equal(t, http.StatusOK, sendRec.Code, sendRec.Body.String())
	var sendResp hubdelegate.SendMessageResponse
	require.NoError(t, json.Unmarshal(sendRec.Body.Bytes(), &sendResp))
	assert.Equal(t, aliceDelegateID, sendResp.DelegateID)
	assert.Equal(t, "dm:agent:"+buildAgent.ID+":delegate:"+aliceDelegateID, sendResp.DMKey)
	assert.NotEmpty(t, sendResp.ConversationID)
	assert.NotEmpty(t, sendResp.MessageID)

	// Verify dispatched message to agent has distinct delegate sender + Hub-stamped sender_kind.
	require.Equal(t, 1, spyDisp.count())
	dispatched := spyDisp.last()
	assert.Equal(t, "delegate:"+aliceDelegateID, dispatched.Sender)
	assert.Equal(t, messages.SenderKindLiveAgent, dispatched.Metadata[messages.MetadataSenderKind])
	assert.Empty(t, dispatched.Metadata[messages.MetadataSenderVisitor], "forged reserved metadata must be stripped")

	// Verify excluded from interagent view.
	sentRow, err := s.GetMessage(ctx, sendResp.MessageID)
	require.NoError(t, err)
	assert.False(t, interagentMessageInvolvesAgent(sentRow, buildAgent))

	// Verify distinct audit attribution (owning user + delegate executor).
	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID: buildAgent.ID,
		Limit:    10,
	})
	require.NoError(t, err)
	foundDelegateAudit := false
	for _, a := range audits {
		if a.MutationType == "delegate.message.send" {
			foundDelegateAudit = true
			assert.Equal(t, "user", a.ActorPrincipalKind)
			assert.Equal(t, alice.ID, a.ActorPrincipalID)
			assert.Equal(t, "delegate", a.ExecutorKind)
			assert.Equal(t, aliceDelegateID, a.ExecutorID)
		}
	}
	assert.True(t, foundDelegateAudit, "expected distinct delegate.message.send audit record")

	// 6. Unsolicited agent-initiated delegate DM is rejected (Phase 1 is reply-only).
	unsolicitedDMKey, err := messages.DMConversationKey("agent", buildAgent.ID, "delegate", uuid.NewString())
	require.NoError(t, err)
	unsolicitedConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: unsolicitedDMKey,
	})
	require.NoError(t, err)
	unsolicitedRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_ref": "conv:" + unsolicitedConv.ID,
		"msg":              "unsolicited ping",
	})
	assert.Equal(t, http.StatusForbidden, unsolicitedRec.Code, unsolicitedRec.Body.String())

	// 7. Reply retargeting to another user on the delegate DM is rejected.
	retargetRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_id": sendResp.ConversationID,
		"recipient":       "user:" + bob.Email,
		"msg":             "retargeted reply",
	})
	assert.GreaterOrEqual(t, retargetRec.Code, 400, "reply retargeting must be rejected")

	// 8. Agent replies on existing delegate-initiated DM -> containerless durable delivery
	// with zero Runtime Broker / container dispatch and owner-only wake event.
	aliceWakeCh, unsubAlice := srv.events.Subscribe("user." + alice.ID + ".delegate.reply")
	defer unsubAlice()
	bobWakeCh, unsubBob := srv.events.Subscribe("user." + bob.ID + ".delegate.reply")
	defer unsubBob()

	dispatchesBeforeReply := spyDisp.count()
	replyRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_ref": "conv:" + sendResp.ConversationID,
		"msg":              "Build failed in pkg/foo: missing import",
	})
	require.Equal(t, http.StatusOK, replyRec.Code, replyRec.Body.String())
	assert.Equal(t, dispatchesBeforeReply, spyDisp.count(), "delegate reply must perform zero container/broker dispatch")

	select {
	case ev := <-aliceWakeCh:
		assert.Equal(t, "user."+alice.ID+".delegate.reply", ev.Subject)
	case <-time.After(2 * time.Second):
		t.Fatal("expected wake event on owning user's delegate subject")
	}
	select {
	case ev := <-bobWakeCh:
		t.Fatalf("unexpected wake event leaked to non-owner Bob: %+v", ev)
	default:
	}

	// 9. Owner reads pending reply; non-owner Bob sees nothing and cannot ack Alice's reply.
	aliceRepliesRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil)
	require.Equal(t, http.StatusOK, aliceRepliesRec.Code)
	var aliceReplies hubdelegate.ListRepliesResponse
	require.NoError(t, json.Unmarshal(aliceRepliesRec.Body.Bytes(), &aliceReplies))
	require.Len(t, aliceReplies.Replies, 1)
	assert.Equal(t, "Build failed in pkg/foo: missing import", aliceReplies.Replies[0].Body)
	replyID := aliceReplies.Replies[0].ID

	bobRepliesRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", bob, nil)
	require.Equal(t, http.StatusOK, bobRepliesRec.Code)
	var bobReplies hubdelegate.ListRepliesResponse
	require.NoError(t, json.Unmarshal(bobRepliesRec.Body.Bytes(), &bobReplies))
	assert.Empty(t, bobReplies.Replies)

	bobAckRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/"+replyID+"/ack", bob, map[string]any{"action": "acknowledged"})
	assert.Equal(t, http.StatusNotFound, bobAckRec.Code, "cross-user ack must return 404")

	// 10. Revoking Alice's project access immediately withholds pending replies on presentation
	// and blocks new agent replies.
	require.NoError(t, s.DeleteRoleBinding(ctx, aliceBindingID))
	aliceRepliesAfterRevoke := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil)
	require.Equal(t, http.StatusOK, aliceRepliesAfterRevoke.Code)
	var revokedList hubdelegate.ListRepliesResponse
	require.NoError(t, json.Unmarshal(aliceRepliesAfterRevoke.Body.Bytes(), &revokedList))
	assert.Empty(t, revokedList.Replies, "revoked project access must withhold pending replies immediately")

	replyWhileRevoked := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_ref": "conv:" + sendResp.ConversationID,
		"msg":              "reply after revocation",
	})
	assert.Equal(t, http.StatusForbidden, replyWhileRevoked.Code)

	// Restore Alice's project access -> reply becomes visible again and can be presented + acked.
	bindProjectRoleForDelegateTest(t, s, alice.ID, proj.ID, store.ProjectRoleMember)
	presentRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/"+replyID+"/ack", alice, map[string]any{"action": "presented"})
	require.Equal(t, http.StatusOK, presentRec.Code)
	ackRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/"+replyID+"/ack", alice, map[string]any{"action": "acknowledged"})
	require.Equal(t, http.StatusOK, ackRec.Code)

	// 11. User suspension purges pending replies and fails closed immediately.
	replyRec2 := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+buildAgent.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_ref": "conv:" + sendResp.ConversationID,
		"msg":              "reply before suspension",
	})
	require.Equal(t, http.StatusOK, replyRec2.Code)

	suspendRec := doDelegateUserRequest(t, srv, http.MethodPatch, "/api/v1/users/"+alice.ID, admin, map[string]any{
		"status": store.UserStatusSuspended,
	})
	require.Equal(t, http.StatusOK, suspendRec.Code, suspendRec.Body.String())

	remainingAfterSuspend, err := s.ListDelegatePendingReplies(ctx, aliceDelegateID, 10)
	require.NoError(t, err)
	assert.Empty(t, remainingAfterSuspend, "user suspension must purge pending delegate replies")

	assert.Equal(t, http.StatusForbidden, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId": buildAgent.ID,
		"message": "send while suspended",
	}).Code)

	// 12. Rate limit shares the owning user's 30/min human send budget.
	// Reactivate Alice and exhaust the remaining 29 tokens in her human bucket.
	reactivateRec := doDelegateUserRequest(t, srv, http.MethodPatch, "/api/v1/users/"+alice.ID, admin, map[string]any{
		"status": store.UserStatusActive,
	})
	require.Equal(t, http.StatusOK, reactivateRec.Code)

	got429 := false
	for i := 0; i < chatSendHumanRatePerMinute+5; i++ {
		r := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
			"agentId": buildAgent.ID,
			"message": "burst test",
		})
		if r.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
		require.Equal(t, http.StatusOK, r.Code, "unexpected status before rate limit: %s", r.Body.String())
	}
	assert.True(t, got429, "delegate outbound sends must be rate-limited within owning user's human send budget")
}
