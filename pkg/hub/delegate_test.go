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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

type spyDelegateDispatcher struct {
	AgentDispatcher
	mu         sync.Mutex
	dispatched []*messages.StructuredMessage
	err        error
}

func (d *spyDelegateDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, _ string, _ bool, sm *messages.StructuredMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return d.err
	}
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
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/bulk-dismiss", alice, map[string]any{"mode": "snapshot"}).Code)
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/interactions", alice, nil).Code)
	assert.Equal(t, http.StatusNotFound, doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/interactions/clear-played", alice, map[string]any{"mode": "snapshot"}).Code)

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

func mintDelegateTestUAT(t *testing.T, s store.Store, userID, projectID string, scopes []string) string {
	t.Helper()
	raw := "scion_pat_" + uuid.NewString()
	sum := sha256.Sum256([]byte(raw))
	exp := time.Now().Add(time.Hour)
	require.NoError(t, s.CreateUserAccessToken(context.Background(), &store.UserAccessToken{
		ID:        uuid.NewString(),
		UserID:    userID,
		Name:      "delegate-test-uat",
		Prefix:    raw[:14],
		KeyHash:   hex.EncodeToString(sum[:]),
		ProjectID: projectID,
		Scopes:    scopes,
		ExpiresAt: &exp,
		Created:   time.Now(),
	}))
	return raw
}

func doDelegateBearerRequest(t *testing.T, srv *Server, method, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestDelegate_ExplicitRecipientGuardsSessionOnlyDispatchAndLifecycle(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	spyDisp := &spyDelegateDispatcher{}
	srv.dispatcher = spyDisp

	admin := &store.User{ID: uuid.NewString(), Email: "del2-admin@example.com", DisplayName: "Admin", Role: "admin", Status: store.UserStatusActive}
	alice := &store.User{ID: uuid.NewString(), Email: "del2-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, admin))
	require.NoError(t, s.CreateUser(ctx, alice))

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

	projA := &store.Project{ID: uuid.NewString(), Name: "Voice Proj A", Slug: "voice-proj-a"}
	projB := &store.Project{ID: uuid.NewString(), Name: "Voice Proj B", Slug: "voice-proj-b"}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))
	aliceProjABinding := bindProjectRoleForDelegateTest(t, s, alice.ID, projA.ID, store.ProjectRoleMember)
	bindProjectRoleForDelegateTest(t, s, alice.ID, projB.ID, store.ProjectRoleMember)

	agentA := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "agent-a",
		Name:        "Agent A",
		ProjectID:   projA.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agentA))
	agentTok, err := srv.GenerateAgentToken(agentA.ID, projA.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// --- Session-only enforcement & UAT boundary checks ---
	uatProjAReadOnly := mintDelegateTestUAT(t, s, alice.ID, projA.ID, []string{"project:read"})
	uatProjAMsg := mintDelegateTestUAT(t, s, alice.ID, projA.ID, []string{"project:read", "agent:message"})
	uatProjBMsg := mintDelegateTestUAT(t, s, alice.ID, projB.ID, []string{"project:read", "agent:message"})

	// Scoped UATs must be refused on session-only routes (GET /delegate, GET /replies, POST /replies/{id}/ack).
	assert.Equal(t, http.StatusForbidden, doDelegateBearerRequest(t, srv, http.MethodGet, "/api/v1/delegate", uatProjAReadOnly, nil).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateBearerRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", uatProjAMsg, nil).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateBearerRequest(t, srv, http.MethodGet, "/api/v1/delegate/interactions", uatProjAMsg, nil).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateBearerRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/"+uuid.NewString()+"/ack", uatProjAMsg, map[string]any{"action": "acknowledged"}).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateBearerRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/bulk-dismiss", uatProjAMsg, map[string]any{"mode": "snapshot"}).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateBearerRequest(t, srv, http.MethodPost, "/api/v1/delegate/interactions/clear-played", uatProjAMsg, map[string]any{"mode": "snapshot"}).Code)

	// On POST /api/v1/delegate/messages, UAT without agent:message or scoped to another project is denied;
	// UAT scoped to projA with agent:message succeeds.
	assert.Equal(t, http.StatusForbidden, doDelegateBearerRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", uatProjAReadOnly, map[string]any{
		"agentId": agentA.ID,
		"message": "missing scope",
	}).Code)
	assert.Equal(t, http.StatusForbidden, doDelegateBearerRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", uatProjBMsg, map[string]any{
		"agentId": agentA.ID,
		"message": "wrong project boundary",
	}).Code)
	uatSendRec := doDelegateBearerRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", uatProjAMsg, map[string]any{
		"agentId": agentA.ID,
		"message": "in-boundary UAT send",
	})
	require.Equal(t, http.StatusOK, uatSendRec.Code, uatSendRec.Body.String())
	var sendResp hubdelegate.SendMessageResponse
	require.NoError(t, json.Unmarshal(uatSendRec.Body.Bytes(), &sendResp))
	sentRow, err := s.GetMessage(ctx, sendResp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchDispatched, sentRow.DispatchState)

	// --- Dispatch failure & nil dispatcher state handling ---
	spyDisp.err = errors.New("broker connection refused")
	failRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId": agentA.ID,
		"message": "broker fails",
	})
	assert.Equal(t, http.StatusBadGateway, failRec.Code)
	spyDisp.err = nil

	srv.dispatcher = nil
	nilDispRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId": agentA.ID,
		"message": "nil dispatcher",
	})
	assert.Equal(t, http.StatusServiceUnavailable, nilDispRec.Code)
	var errBody struct {
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(nilDispRec.Body.Bytes(), &errBody))
	failedMsgID, _ := errBody.Error.Details["messageId"].(string)
	require.NotEmpty(t, failedMsgID)
	failedRow, err := s.GetMessage(ctx, failedMsgID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchFailed, failedRow.DispatchState)
	srv.dispatcher = spyDisp

	// --- Explicit recipient_id cannot bypass delegate DM guards ---
	// 1. Unsolicited DM (no delegate-sent message) with explicit recipient_id + conversation_id and conversation_ref.
	unsolicitedDelID := uuid.NewString()
	unsolicitedKey, err := messages.DMConversationKey("agent", agentA.ID, "delegate", unsolicitedDelID)
	require.NoError(t, err)
	unsolicitedConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: unsolicitedKey,
	})
	require.NoError(t, err)
	for _, body := range []map[string]any{
		{"conversation_id": unsolicitedConv.ID, "recipient_id": unsolicitedDelID, "msg": "bypass 1"},
		{"conversation_ref": "conv:" + unsolicitedConv.ID, "recipient_id": unsolicitedDelID, "recipient": "delegate:" + unsolicitedDelID, "msg": "bypass 2"},
	} {
		rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentTok, body)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	}

	// 2. Experiment OFF with explicit recipient_id + conversation_id must return 404.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, false)
	expOffRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_id": sendResp.ConversationID,
		"recipient_id":    sendResp.DelegateID,
		"recipient":       "delegate:" + sendResp.DelegateID,
		"msg":             "experiment off bypass",
	})
	assert.Equal(t, http.StatusNotFound, expOffRec.Code, expOffRec.Body.String())
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// 3. Interactive prompts (decisions / secret_request / command_request) are rejected on delegate DM.
	promptRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_ref": "conv:" + sendResp.ConversationID,
		"msg":              "pick one",
		"decisions": []map[string]any{
			{"id": "d1", "question": "Proceed?", "choices": []string{"Yes", "No"}},
		},
	})
	assert.Equal(t, http.StatusBadRequest, promptRec.Code, promptRec.Body.String())

	// 4. Valid delegate DM reply with explicit recipient_id routes through deliveryDelegateDirect.
	validExplicitRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_id": sendResp.ConversationID,
		"recipient_id":    sendResp.DelegateID,
		"recipient":       "delegate:" + sendResp.DelegateID,
		"msg":             "explicit recipient_id reply",
	})
	require.Equal(t, http.StatusOK, validExplicitRec.Code, validExplicitRec.Body.String())

	repliesRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil)
	require.Equal(t, http.StatusOK, repliesRec.Code)
	var listResp hubdelegate.ListRepliesResponse
	require.NoError(t, json.Unmarshal(repliesRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Replies, 1)
	assert.Equal(t, "explicit recipient_id reply", listResp.Replies[0].Body)
	replyID := listResp.Replies[0].ID

	// --- Denied reply leaves zero orphaned rows in messages; owner can ack unreachable reply + audit recorded ---
	msgsBefore, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: sendResp.ConversationID}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	countBefore := len(msgsBefore.Items)

	// Revoke Alice's project access.
	require.NoError(t, s.DeleteRoleBinding(ctx, aliceProjABinding))
	deniedReplyRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentTok, map[string]any{
		"conversation_id": sendResp.ConversationID,
		"recipient_id":    sendResp.DelegateID,
		"msg":             "must not persist when revoked",
	})
	assert.Equal(t, http.StatusForbidden, deniedReplyRec.Code)

	msgsAfterDenied, err := s.ListMessages(ctx, store.MessageFilter{ConversationID: sendResp.ConversationID}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Equal(t, countBefore, len(msgsAfterDenied.Items), "denied delegate reply must leave zero orphaned message rows")

	// Owner can still ack/clear the pending reply even after losing project access, and ack emits audit.
	ackUnreachableRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/"+replyID+"/ack", alice, map[string]any{
		"action": "acknowledged",
	})
	require.Equal(t, http.StatusOK, ackUnreachableRec.Code, ackUnreachableRec.Body.String())

	ackAudits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		TargetID: replyID,
		Limit:    10,
	})
	require.NoError(t, err)
	foundAckAudit := false
	for _, a := range ackAudits {
		if a.MutationType == "delegate.replies.ack" {
			foundAckAudit = true
			assert.Equal(t, "user", a.ActorPrincipalKind)
			assert.Equal(t, alice.ID, a.ActorPrincipalID)
			assert.Equal(t, "delegate", a.ExecutorKind)
			assert.Equal(t, sendResp.DelegateID, a.ExecutorID)
		}
	}
	assert.True(t, foundAckAudit, "expected delegate.replies.ack audit record")

	// --- User deletion purges pending replies and removes PersonalDelegate ---
	charlie := &store.User{ID: uuid.NewString(), Email: "del2-charlie@example.com", DisplayName: "Charlie", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, charlie))
	bindPricingTestSystemRole(t, s, charlie.ID, store.SystemRoleHubMember)
	charlieDel, err := s.GetOrCreatePersonalDelegate(ctx, charlie.ID)
	require.NoError(t, err)
	require.NoError(t, s.EnqueueDelegateReply(ctx, &store.DelegatePendingReply{
		DelegateID:      charlieDel.ID,
		OwnerUserID:     charlie.ID,
		ConversationID:  uuid.NewString(),
		MessageID:       uuid.NewString(),
		SenderAgentID:   agentA.ID,
		SenderAgentSlug: agentA.Slug,
	}, 10))

	delUserRec := doDelegateUserRequest(t, srv, http.MethodDelete, "/api/v1/users/"+charlie.ID, admin, nil)
	require.Equal(t, http.StatusNoContent, delUserRec.Code, delUserRec.Body.String())

	_, err = s.GetPersonalDelegateByOwner(ctx, charlie.ID)
	assert.True(t, errors.Is(err, store.ErrNotFound), "user deletion must delete PersonalDelegate")
	remCharlie, err := s.ListDelegatePendingReplies(ctx, charlieDel.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, remCharlie, "user deletion must purge pending delegate replies")
}

func TestDelegate_ReplyCorrelationParentAuthzAndOldCLICompat(t *testing.T) {
	srv, s := testServer(t)
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	spy := &spyDelegateDispatcher{}
	srv.dispatcher = spy

	ctx := context.Background()
	alice := &store.User{ID: uuid.NewString(), Email: "corr-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	bob := &store.User{ID: uuid.NewString(), Email: "corr-bob@example.com", DisplayName: "Bob", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))
	bindPricingTestSystemRole(t, s, alice.ID, store.SystemRoleHubMember)
	bindPricingTestSystemRole(t, s, bob.ID, store.SystemRoleHubMember)

	projA := &store.Project{ID: uuid.NewString(), Name: "Alpha", Slug: "alpha-corr"}
	projB := &store.Project{ID: uuid.NewString(), Name: "Beta", Slug: "beta-corr"}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))
	aliceBinding := bindProjectRoleForDelegateTest(t, s, alice.ID, projA.ID, store.ProjectRoleMember)
	bindProjectRoleForDelegateTest(t, s, bob.ID, projB.ID, store.ProjectRoleMember)

	agentA := &store.Agent{ID: uuid.NewString(), Slug: "builder-a", Name: "Builder A", ProjectID: projA.ID, OwnerID: alice.ID, MessageMode: store.MessageModeProject}
	agentB := &store.Agent{ID: uuid.NewString(), Slug: "builder-b", Name: "Builder B", ProjectID: projB.ID, OwnerID: bob.ID, MessageMode: store.MessageModeProject}
	require.NoError(t, s.CreateAgent(ctx, agentA))
	require.NoError(t, s.CreateAgent(ctx, agentB))

	// Alice dispatches two messages to agentA; Bob dispatches one to agentB.
	send1Rec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId":   agentA.ID,
		"message":   "first request",
		"requestId": "req-corr-1",
	})
	require.Equal(t, http.StatusOK, send1Rec.Code, send1Rec.Body.String())
	var send1 hubdelegate.SendMessageResponse
	require.NoError(t, json.Unmarshal(send1Rec.Body.Bytes(), &send1))

	// Delivered outbound envelope includes both parent message ID and conversation.id.
	require.NotNil(t, spy.last())
	assert.Contains(t, spy.last().DeliveryText, send1.MessageID)
	assert.Contains(t, spy.last().DeliveryText, send1.ConversationID)

	send2Rec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", alice, map[string]any{
		"agentId":   agentA.ID,
		"message":   "second request",
		"requestId": "req-corr-2",
	})
	require.Equal(t, http.StatusOK, send2Rec.Code, send2Rec.Body.String())
	var send2 hubdelegate.SendMessageResponse
	require.NoError(t, json.Unmarshal(send2Rec.Body.Bytes(), &send2))

	sendBobRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/messages", bob, map[string]any{
		"agentId":   agentB.ID,
		"message":   "bob request",
		"requestId": "req-corr-bob",
	})
	require.Equal(t, http.StatusOK, sendBobRec.Code, sendBobRec.Body.String())
	var sendBob hubdelegate.SendMessageResponse
	require.NoError(t, json.Unmarshal(sendBobRec.Body.Bytes(), &sendBob))

	agentATok, err := srv.GenerateAgentToken(agentA.ID, projA.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	// 1. Reversed reply with explicit valid reply_to_message_id (replying to send2 first).
	rep2Rec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentATok, map[string]any{
		"conversation_ref":    "conv:" + send1.ConversationID,
		"reply_to_message_id": send2.MessageID,
		"msg":                 "answer to second",
	})
	require.Equal(t, http.StatusOK, rep2Rec.Code, rep2Rec.Body.String())
	var rep2Resp struct {
		MessageID string `json:"message_id"`
	}
	require.NoError(t, json.Unmarshal(rep2Rec.Body.Bytes(), &rep2Resp))

	// 2. Old CLI compat: reply WITHOUT reply_to_message_id accepted and stored with NULL parent.
	repStandaloneRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentATok, map[string]any{
		"conversation_ref": "conv:" + send1.ConversationID,
		"msg":              "old cli standalone reply",
	})
	require.Equal(t, http.StatusOK, repStandaloneRec.Code, repStandaloneRec.Body.String())
	var repStandaloneResp struct {
		MessageID string `json:"message_id"`
	}
	require.NoError(t, json.Unmarshal(repStandaloneRec.Body.Bytes(), &repStandaloneResp))

	// 3. Invalid explicit reply_to_message_id rejections:
	//    a) Malformed UUID -> 400
	badUUIDRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentATok, map[string]any{
		"conversation_ref":    "conv:" + send1.ConversationID,
		"reply_to_message_id": "not-a-uuid",
		"msg":                 "bad uuid",
	})
	assert.Equal(t, http.StatusBadRequest, badUUIDRec.Code)

	//    b) Wrong direction (replying to agentA's own inbound reply) -> 403
	wrongDirRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentATok, map[string]any{
		"conversation_ref":    "conv:" + send1.ConversationID,
		"reply_to_message_id": rep2Resp.MessageID,
		"msg":                 "reply to self",
	})
	assert.Equal(t, http.StatusForbidden, wrongDirRec.Code)

	//    c) Cross-owner / cross-conversation / wrong agent (Bob's dispatch to agentB) -> 403
	crossOwnerRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentATok, map[string]any{
		"conversation_ref":    "conv:" + send1.ConversationID,
		"reply_to_message_id": sendBob.MessageID,
		"msg":                 "cross owner parent",
	})
	assert.Equal(t, http.StatusForbidden, crossOwnerRec.Code)

	//    d) Non-existent parent UUID -> 403
	missingParentRec := doDelegateAgentRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agentA.ID+"/outbound-message", agentATok, map[string]any{
		"conversation_ref":    "conv:" + send1.ConversationID,
		"reply_to_message_id": uuid.NewString(),
		"msg":                 "missing parent",
	})
	assert.Equal(t, http.StatusForbidden, missingParentRec.Code)

	// 4. GET /api/v1/delegate/replies returns parent metadata for correlated reply
	//    and omits it for standalone reply.
	listRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil)
	require.Equal(t, http.StatusOK, listRec.Code)
	var listResp hubdelegate.ListRepliesResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Replies, 2)

	byID := make(map[string]hubdelegate.PendingReplyView, 2)
	for _, r := range listResp.Replies {
		byID[r.MessageID] = r
	}
	corrView := byID[rep2Resp.MessageID]
	assert.Equal(t, send2.MessageID, corrView.ReplyToMessageID)
	assert.Equal(t, projA.Slug, corrView.ProjectSlug)
	require.NotNil(t, corrView.Parent)
	assert.Equal(t, send2.MessageID, corrView.Parent.MessageID)
	assert.Equal(t, agentA.Slug, corrView.Parent.RecipientSlug)
	assert.Equal(t, projA.Slug, corrView.Parent.ProjectSlug)
	assert.True(t, corrView.Parent.Accepted)

	standaloneView := byID[repStandaloneResp.MessageID]
	assert.Empty(t, standaloneView.ReplyToMessageID)
	assert.Nil(t, standaloneView.Parent)

	// 5. Revoked project access never exposes replies or parent metadata on GET /api/v1/delegate/replies
	//    or GET /api/v1/delegate/interactions.
	// First verify Alice sees her accepted dispatches on GET /api/v1/delegate/interactions,
	// and completed reply once acknowledged with reason "completed" (and hidden once dismissed).
	ackCompRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/"+corrView.ID+"/ack", alice, map[string]any{
		"action": "acknowledged",
		"reason": "completed",
	})
	require.Equal(t, http.StatusOK, ackCompRec.Code)

	interRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/interactions", alice, nil)
	require.Equal(t, http.StatusOK, interRec.Code)
	var interResp hubdelegate.ListInteractionsResponse
	require.NoError(t, json.Unmarshal(interRec.Body.Bytes(), &interResp))
	assert.GreaterOrEqual(t, len(interResp.Dispatches), 2)
	require.Len(t, interResp.CompletedReplies, 1)
	assert.Equal(t, corrView.ID, interResp.CompletedReplies[0].ID)
	assert.Equal(t, send2.MessageID, interResp.CompletedReplies[0].ReplyToMessageID)

	// Dismissing after completion preserves first_completed_at and keeps it in GET /api/v1/delegate/interactions;
	// Clear played hides it from GET /api/v1/delegate/interactions without deleting messages.
	ackDismissRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/replies/"+corrView.ID+"/ack", alice, map[string]any{
		"action": "acknowledged",
		"reason": "dismissed",
	})
	require.Equal(t, http.StatusOK, ackDismissRec.Code)
	interAfterDismissRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/interactions", alice, nil)
	require.Equal(t, http.StatusOK, interAfterDismissRec.Code)
	var interAfterDismiss hubdelegate.ListInteractionsResponse
	require.NoError(t, json.Unmarshal(interAfterDismissRec.Body.Bytes(), &interAfterDismiss))
	require.Len(t, interAfterDismiss.CompletedReplies, 1, "completed reply must be preserved after later dismiss")
	assert.Equal(t, corrView.ID, interAfterDismiss.CompletedReplies[0].ID)

	clearRec := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/interactions/clear-played", alice, map[string]any{
		"mode":           "snapshot",
		"as_of_revision": interAfterDismiss.Revision,
	})
	require.Equal(t, http.StatusOK, clearRec.Code)
	interAfterClearRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/interactions", alice, nil)
	require.Equal(t, http.StatusOK, interAfterClearRec.Code)
	var interAfterClear hubdelegate.ListInteractionsResponse
	require.NoError(t, json.Unmarshal(interAfterClearRec.Body.Bytes(), &interAfterClear))
	assert.Empty(t, interAfterClear.CompletedReplies, "cleared played reply must be hidden from interactions")

	// Admin in view_as_member mode without project membership sees empty interactions.
	require.NoError(t, s.DeleteRoleBinding(ctx, aliceBinding))
	revokedListRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/replies", alice, nil)
	require.Equal(t, http.StatusOK, revokedListRec.Code)
	var revokedResp hubdelegate.ListRepliesResponse
	require.NoError(t, json.Unmarshal(revokedListRec.Body.Bytes(), &revokedResp))
	assert.Empty(t, revokedResp.Replies)

	vamIdent := NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, store.UserRoleAdmin, string(ClientTypeWeb)).WithViewAsMember()
	vamReq := httptest.NewRequest(http.MethodGet, "/api/v1/delegate/interactions", nil)
	vamCtx := contextWithIdentity(vamReq.Context(), vamIdent)
	vamCtx = contextWithCredentialContext(vamCtx, credentialContextForIdentity(vamIdent))
	vamCtx = contextWithViewAsMember(vamCtx, alice.ID)
	vamReq = vamReq.WithContext(vamCtx)
	revokedInterRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(revokedInterRec, vamReq)
	require.Equal(t, http.StatusOK, revokedInterRec.Code)
	var revokedInterResp hubdelegate.ListInteractionsResponse
	require.NoError(t, json.Unmarshal(revokedInterRec.Body.Bytes(), &revokedInterResp))
	assert.Empty(t, revokedInterResp.Dispatches)
	assert.Empty(t, revokedInterResp.CompletedReplies)
}

func TestDelegateRecallProjects_MatchesHTTPListProjects(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	spyDisp := &spyDelegateDispatcher{}
	srv.dispatcher = spyDisp
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	setServerExperimentDefault(t, srv, experiments.VoiceRecall, true)

	alice := &store.User{ID: uuid.NewString(), Email: "proj-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	bob := &store.User{ID: uuid.NewString(), Email: "proj-bob@example.com", DisplayName: "Bob", Role: "member", Status: store.UserStatusActive}
	carol := &store.User{ID: uuid.NewString(), Email: "proj-carol@example.com", DisplayName: "Carol", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))
	require.NoError(t, s.CreateUser(ctx, carol))
	bindPricingTestSystemRole(t, s, alice.ID, store.SystemRoleHubMember)
	bindPricingTestSystemRole(t, s, bob.ID, store.SystemRoleHubMember)
	bindPricingTestSystemRole(t, s, carol.ID, store.SystemRoleHubMember)

	// Alice sees 5 non-template projects: 3 with agents and 2 with ZERO agents.
	for i, name := range []string{"Alpha", "Beta", "Gamma", "Zero Agent One", "Zero Agent Two"} {
		slug := "alice-proj-" + string(rune('a'+i))
		p := &store.Project{ID: uuid.NewString(), Name: name, Slug: slug}
		require.NoError(t, s.CreateProject(ctx, p))
		bindProjectRoleForDelegateTest(t, s, alice.ID, p.ID, store.ProjectRoleMember)
		if i < 3 {
			require.NoError(t, s.CreateAgent(ctx, &store.Agent{
				ID:          uuid.NewString(),
				Slug:        "worker-" + string(rune('a'+i)),
				Name:        "Worker " + name,
				ProjectID:   p.ID,
				MessageMode: store.MessageModeDirect,
			}))
		}
	}

	// Template project authorized to Alice must be excluded just like GET /api/v1/projects.
	tmpl := &store.Project{
		ID:     uuid.NewString(),
		Name:   "Alice Template",
		Slug:   "alice-template",
		Labels: map[string]string{store.LabelTemplate: "true"},
	}
	require.NoError(t, s.CreateProject(ctx, tmpl))
	bindProjectRoleForDelegateTest(t, s, alice.ID, tmpl.ID, store.ProjectRoleMember)

	// Bob's 2 projects are unauthorized to Alice.
	for i, name := range []string{"Bob Private One", "Bob Private Two"} {
		p := &store.Project{ID: uuid.NewString(), Name: name, Slug: "bob-priv-" + string(rune('a'+i))}
		require.NoError(t, s.CreateProject(ctx, p))
		bindProjectRoleForDelegateTest(t, s, bob.ID, p.ID, store.ProjectRoleMember)
	}

	// Verify HTTP GET /api/v1/projects returns TotalCount == 5 for Alice.
	httpRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/projects", alice, nil)
	require.Equal(t, http.StatusOK, httpRec.Code)
	var httpResp ListProjectsResponse
	require.NoError(t, json.Unmarshal(httpRec.Body.Bytes(), &httpResp))
	require.Equal(t, 5, httpResp.TotalCount)

	// Verify live delegate ReadRecall(KindProjects) matches HTTP TotalCount == 5.
	aliceIdent := NewAuthenticatedUser(alice.ID, alice.Email, alice.DisplayName, alice.Role, string(ClientTypeWeb))
	facts, err := srv.delegateArea().ReadRecall(ctx, aliceIdent, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindProjects, Limit: recall.MaxProjectNames}},
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusOK, facts.Status)
	require.NotNil(t, facts.Projects)
	assert.Equal(t, httpResp.TotalCount, facts.Projects.TotalCount)
	assert.Len(t, facts.Projects.Names, 5)
	assert.Contains(t, facts.Projects.Names, "Zero Agent One")
	assert.Contains(t, facts.Projects.Names, "Zero Agent Two")
	assert.NotContains(t, facts.Projects.Names, "Bob Private One")
	assert.NotContains(t, facts.Projects.Names, "Bob Private Two")
	assert.NotContains(t, facts.Projects.Names, "Alice Template")
	assert.Empty(t, facts.Facts)
	assert.Zero(t, spyDisp.count(), "project summary read must never dispatch")

	// Carol has 0 authorized projects (and no personal delegate row): both HTTP and ReadRecall return verified 0.
	carolHTTPRec := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/projects", carol, nil)
	require.Equal(t, http.StatusOK, carolHTTPRec.Code)
	var carolHTTPResp ListProjectsResponse
	require.NoError(t, json.Unmarshal(carolHTTPRec.Body.Bytes(), &carolHTTPResp))
	require.Equal(t, 0, carolHTTPResp.TotalCount)

	carolIdent := NewAuthenticatedUser(carol.ID, carol.Email, carol.DisplayName, carol.Role, string(ClientTypeWeb))
	carolFacts, err := srv.delegateArea().ReadRecall(ctx, carolIdent, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindProjects, Limit: recall.MaxProjectNames}},
	})
	require.NoError(t, err)
	assert.Equal(t, recall.StatusOK, carolFacts.Status)
	require.NotNil(t, carolFacts.Projects)
	assert.Equal(t, 0, carolFacts.Projects.TotalCount)
	assert.Empty(t, carolFacts.Projects.Names)
	assert.False(t, carolFacts.Projects.Truncated)
	assert.Zero(t, spyDisp.count())
}

func TestDelegateSource_AuthzAndNonEnumeration(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	alice := &store.User{ID: uuid.NewString(), Email: "src-alice@example.com", DisplayName: "Alice", Role: "member", Status: store.UserStatusActive}
	bob := &store.User{ID: uuid.NewString(), Email: "src-bob@example.com", DisplayName: "Bob", Role: "member", Status: store.UserStatusActive}
	require.NoError(t, s.CreateUser(ctx, alice))
	require.NoError(t, s.CreateUser(ctx, bob))
	bindPricingTestSystemRole(t, s, alice.ID, store.SystemRoleHubMember)
	bindPricingTestSystemRole(t, s, bob.ID, store.SystemRoleHubMember)

	projA := &store.Project{ID: uuid.NewString(), Name: "Source Alpha", Slug: "src-alpha"}
	require.NoError(t, s.CreateProject(ctx, projA))
	bindProjectRoleForDelegateTest(t, s, alice.ID, projA.ID, store.ProjectRoleMember)

	agentA := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "src-designer",
		Name:        "Source Designer",
		ProjectID:   projA.ID,
		OwnerID:     alice.ID,
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, s.CreateAgent(ctx, agentA))

	delAlice, err := s.GetOrCreatePersonalDelegate(ctx, alice.ID)
	require.NoError(t, err)
	_, err = s.GetOrCreatePersonalDelegate(ctx, bob.ID)
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Microsecond)
	convID := uuid.NewString()
	const (
		replyBody   = "HUB-E2E-SECRET-REPLY-BY-THREE"
		sentBody    = "HUB-E2E-SECRET-OUTBOUND"
		expiredBody = "HUB-E2E-SECRET-EXPIRED"
	)

	sentMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convID,
		Sender:         hubdelegate.PrincipalKind + ":" + delAlice.ID,
		SenderID:       delAlice.ID,
		Recipient:      "agent:" + agentA.Slug,
		RecipientID:    agentA.ID,
		Msg:            sentBody,
		Type:           "instruction",
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      now.Add(-2 * time.Hour),
	}
	require.NoError(t, s.CreateMessage(ctx, sentMsg))

	replyMsg := &store.Message{
		ID:               uuid.NewString(),
		ProjectID:        projA.ID,
		ConversationID:   convID,
		Sender:           "agent:" + agentA.Slug,
		SenderID:         agentA.ID,
		Recipient:        hubdelegate.PrincipalKind + ":" + delAlice.ID,
		RecipientID:      delAlice.ID,
		Msg:              replyBody,
		Type:             "instruction",
		ReplyToMessageID: sentMsg.ID,
		CreatedAt:        now.Add(-1 * time.Hour),
	}
	require.NoError(t, s.CreateMessage(ctx, replyMsg))

	expiredMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convID,
		Sender:         "agent:" + agentA.Slug,
		SenderID:       agentA.ID,
		Recipient:      hubdelegate.PrincipalKind + ":" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            expiredBody,
		Type:           "instruction",
		CreatedAt:      now.Add(-8 * 24 * time.Hour),
	}
	require.NoError(t, s.CreateMessage(ctx, expiredMsg))

	// 1. Experiment OFF: GET returns 404 experiment_disabled, POST returns 405.
	recOff := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, alice, nil)
	assert.Equal(t, http.StatusNotFound, recOff.Code)
	assert.Equal(t, "no-store", recOff.Header().Get("Cache-Control"))
	assert.Contains(t, recOff.Body.String(), "experiment_disabled")
	assert.NotContains(t, recOff.Body.String(), replyBody)

	recPost := doDelegateUserRequest(t, srv, http.MethodPost, "/api/v1/delegate/sources/"+replyMsg.ID, alice, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, recPost.Code)
	assert.Equal(t, "no-store", recPost.Header().Get("Cache-Control"))

	// Enable hub.voice_mode only -> still 404 experiment_disabled (hub.voice_recall required).
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	recRecallOff := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, alice, nil)
	assert.Equal(t, http.StatusNotFound, recRecallOff.Code)
	assert.Contains(t, recRecallOff.Body.String(), "experiment_disabled")

	// Enable hub.voice_recall as well.
	setServerExperimentDefault(t, srv, experiments.VoiceRecall, true)

	// 2. Non-session credential (UAT bearer) is rejected (403, session-only).
	uatToken := mintDelegateTestUAT(t, s, alice.ID, projA.ID, []string{"project:read", "agent:message"})
	recUAT := doDelegateBearerRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, uatToken, nil)
	assert.Equal(t, http.StatusForbidden, recUAT.Code)
	assert.NotContains(t, recUAT.Body.String(), replyBody)

	// 3. Authorized Alice reads reply and outbound source -> 200 OK with verbatim body.
	recReply := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, alice, nil)
	require.Equal(t, http.StatusOK, recReply.Code, "body=%s", recReply.Body.String())
	assert.Equal(t, "no-store", recReply.Header().Get("Cache-Control"))
	var replyResp hubdelegate.SourceViewResponse
	require.NoError(t, json.Unmarshal(recReply.Body.Bytes(), &replyResp))
	assert.Equal(t, "reply", replyResp.Kind)
	assert.Equal(t, replyBody, replyResp.Body)
	assert.True(t, replyResp.VerifiedLink)
	assert.Equal(t, hubdelegate.SourceParentVerified, replyResp.ParentStatus)

	recSent := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+sentMsg.ID, alice, nil)
	require.Equal(t, http.StatusOK, recSent.Code)
	var sentResp hubdelegate.SourceViewResponse
	require.NoError(t, json.Unmarshal(recSent.Body.Bytes(), &sentResp))
	assert.Equal(t, "sent", sentResp.Kind)
	assert.Equal(t, sentBody, sentResp.Body)

	// 4. Authorized Alice reading expired source -> 410 source_expired (post-authz only).
	recExpired := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+expiredMsg.ID, alice, nil)
	assert.Equal(t, http.StatusGone, recExpired.Code)
	assert.Contains(t, recExpired.Body.String(), hubdelegate.ErrCodeSourceExpired)
	assert.NotContains(t, recExpired.Body.String(), expiredBody)

	// 5. Cross-user Bob (IDOR on fresh + expired) -> 404 source_unavailable (identical to unknown UUID).
	recUnknown := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+uuid.NewString(), bob, nil)
	assert.Equal(t, http.StatusNotFound, recUnknown.Code)
	assert.Contains(t, recUnknown.Body.String(), hubdelegate.ErrCodeSourceUnavailable)

	recBobReply := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, bob, nil)
	assert.Equal(t, http.StatusNotFound, recBobReply.Code)
	assert.Equal(t, recUnknown.Body.String(), recBobReply.Body.String())

	recBobExpired := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+expiredMsg.ID, bob, nil)
	assert.Equal(t, http.StatusNotFound, recBobExpired.Code)
	assert.Equal(t, recUnknown.Body.String(), recBobExpired.Body.String())

	// 6. Deleted agent -> 404 source_unavailable (indistinguishable).
	require.NoError(t, s.DeleteAgent(ctx, agentA.ID))
	recDeleted := doDelegateUserRequest(t, srv, http.MethodGet, "/api/v1/delegate/sources/"+replyMsg.ID, alice, nil)
	assert.Equal(t, http.StatusNotFound, recDeleted.Code)
	assert.Equal(t, recUnknown.Body.String(), recDeleted.Body.String())
	assert.NotContains(t, recDeleted.Body.String(), replyBody)
}
