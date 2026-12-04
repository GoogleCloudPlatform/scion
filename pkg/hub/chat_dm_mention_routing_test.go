//go:build !no_sqlite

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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parseDeliveryEnvelope(t *testing.T, deliveryText string) messaging.DeliveryEnvelope {
	t.Helper()
	const begin = "---BEGIN SCION MESSAGE---\n"
	const end = "\n---END SCION MESSAGE---"
	start := strings.Index(deliveryText, begin)
	require.NotEqual(t, -1, start, "missing begin delimiter in %q", deliveryText)
	rest := deliveryText[start+len(begin):]
	stop := strings.Index(rest, end)
	require.NotEqual(t, -1, stop, "missing end delimiter in %q", deliveryText)
	var env messaging.DeliveryEnvelope
	require.NoError(t, json.Unmarshal([]byte(rest[:stop]), &env))
	return env
}

// TestChatV2_DM_MentionedAgentReceivesReadableReplyableConversation reproduces
// and verifies ptone/scion#9451 (Option A): when a human @mentions a second
// agent inside a 1:1 user-agent DM, the mentioned agent receives its own
// human<->mentioned-agent 1:1 DM conversation ID with provenance metadata,
// can read and reply in that DM, and is still denied read/post access to the
// original 1:1 DM.
func TestChatV2_DM_MentionedAgentReceivesReadableReplyableConversation(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	agentA := &store.Agent{
		ID:        tid("dm-mention-route-a"),
		ProjectID: proj.ID,
		Name:      "DM Primary A",
		Slug:      "dm-primary-a",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	agentB := &store.Agent{
		ID:        tid("dm-mention-route-b"),
		ProjectID: proj.ID,
		Name:      "DM Mentioned B",
		Slug:      "dm-mentioned-b",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	for _, a := range []*store.Agent{agentA, agentB} {
		require.NoError(t, s.CreateAgent(ctx, a))
	}

	dmKey := "dm:agent:" + agentA.ID + ":user:" + DevUserID
	setDMConversationID(t, s, dmKey, proj.ID)

	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/messages",
		map[string]string{"content": "please take a look @dm-mentioned-b"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	dispatched := dispatcher.getMessages()
	require.Len(t, dispatched, 2)
	envelopes := make(map[string]messaging.DeliveryEnvelope, len(dispatched))
	for _, d := range dispatched {
		require.NotNil(t, d.structured)
		envelopes[d.agentSlug] = parseDeliveryEnvelope(t, d.structured.DeliveryText)
	}

	envA, ok := envelopes[agentA.Slug]
	require.True(t, ok, "expected envelope for primary agent %s", agentA.Slug)
	require.NotNil(t, envA.Conversation, "primary agent must receive its 1:1 DM conversation")
	assert.Equal(t, "message", envA.Type)
	assert.Empty(t, envA.Metadata["mention_context"], "primary envelope must not carry mention_context")

	envB, ok := envelopes[agentB.Slug]
	require.True(t, ok, "expected envelope for mentioned agent %s", agentB.Slug)
	require.NotNil(t, envB.Conversation, "mentioned agent must receive its human<->mentioned-agent DM conversation")
	assert.Equal(t, "mention", envB.Type)
	assert.Equal(t, "direct", envB.Conversation.Kind)
	assert.NotEqual(t, envA.Conversation.ID, envB.Conversation.ID,
		"mentioned agent must not receive the original 1:1 DM conversation ID")

	// Verify envB.Conversation.ID matches the canonical user<->agentB DM.
	wantBKey, err := messages.DMConversationKey("user", DevUserID, "agent", agentB.ID)
	require.NoError(t, err)
	wantBConv, err := s.GetConversationByExternalRef(ctx, "native", wantBKey)
	require.NoError(t, err)
	assert.Equal(t, wantBConv.ID, envB.Conversation.ID)

	// Verify provenance metadata is present and does not leak original DM ID.
	mc := envB.Metadata["mention_context"]
	assert.Contains(t, mc, "agent:"+agentA.Slug)
	assert.NotContains(t, mc, envA.Conversation.ID)

	// Privacy invariant: mentioned agent must NEVER gain read or post access to the original 1:1 DM.
	readOrigReq := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+envA.Conversation.ID+"/messages", nil)
	readOrigReq = readOrigReq.WithContext(agentContextWithScopes(agentB.ID, proj.ID, []AgentTokenScope{ScopeProjectRead}))
	readOrigRR := httptest.NewRecorder()
	srv.handleConvListMessages(readOrigRR, readOrigReq, envA.Conversation.ID)
	require.Equal(t, http.StatusForbidden, readOrigRR.Code,
		"mentioned agent must be denied read access to the original 1:1 DM")

	replyOrigPayload, _ := json.Marshal(OutboundMessageRequest{
		ConversationRef: "conv:" + envA.Conversation.ID,
		Msg:             "should be denied",
		Type:            "chat",
	})
	replyOrigReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentB.ID+"/outbound-message", bytes.NewReader(replyOrigPayload))
	replyOrigReq.Header.Set("Content-Type", "application/json")
	replyOrigReq = replyOrigReq.WithContext(agentContextWithScopes(agentB.ID, proj.ID, []AgentTokenScope{ScopeProjectRead}))
	replyOrigRR := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(replyOrigRR, replyOrigReq, agentB.ID)
	require.Equal(t, http.StatusBadRequest, replyOrigRR.Code,
		"mentioned agent must be denied posting to the original 1:1 DM")

	// Mentioned agent CAN read and reply to its delivered conversation.
	readBReq := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+envB.Conversation.ID+"/messages", nil)
	readBReq = readBReq.WithContext(agentContextWithScopes(agentB.ID, proj.ID, []AgentTokenScope{ScopeProjectRead}))
	readBRR := httptest.NewRecorder()
	srv.handleConvListMessages(readBRR, readBReq, envB.Conversation.ID)
	require.Equal(t, http.StatusOK, readBRR.Code, "body: %s", readBRR.Body.String())

	var listed store.ListResult[store.Message]
	require.NoError(t, json.Unmarshal(readBRR.Body.Bytes(), &listed))
	require.Len(t, listed.Items, 1, "sole-copy mention must be visible in conversation catch-up/messages")
	assert.Equal(t, messages.TypeMention, listed.Items[0].Type)
	assert.False(t, listed.Items[0].FanoutCopy)

	replyPayload, _ := json.Marshal(OutboundMessageRequest{
		ConversationRef: "conv:" + envB.Conversation.ID,
		Msg:             "got it, looking now",
		Type:            "chat",
	})
	replyReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentB.ID+"/outbound-message", bytes.NewReader(replyPayload))
	replyReq.Header.Set("Content-Type", "application/json")
	replyReq = replyReq.WithContext(agentContextWithScopes(agentB.ID, proj.ID, []AgentTokenScope{ScopeProjectRead}))
	replyRR := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(replyRR, replyReq, agentB.ID)
	require.Equal(t, http.StatusOK, replyRR.Code, "body: %s", replyRR.Body.String())
}

// TestChatV2_DM_LeadingMentionKeepsDMPartnerPrimaryAndRoutesMentionToOwnDM
// verifies that a leading @other-agent mention inside a 1:1 user-agent DM
// keeps the DM partner as primary and fans out @other-agent into its own DM
// with provenance, rather than overriding the DM partner and stamping the
// original DM's conversation ID onto @other-agent.
func TestChatV2_DM_LeadingMentionKeepsDMPartnerPrimaryAndRoutesMentionToOwnDM(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	agentA := &store.Agent{
		ID:        tid("dm-lead-a"),
		ProjectID: proj.ID,
		Name:      "DM Lead A",
		Slug:      "dm-lead-a",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	agentB := &store.Agent{
		ID:        tid("dm-lead-b"),
		ProjectID: proj.ID,
		Name:      "DM Lead B",
		Slug:      "dm-lead-b",
		Phase:     "idle",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	for _, a := range []*store.Agent{agentA, agentB} {
		require.NoError(t, s.CreateAgent(ctx, a))
	}

	dmKey := "dm:agent:" + agentA.ID + ":user:" + DevUserID
	setDMConversationID(t, s, dmKey, proj.ID)

	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/messages",
		map[string]string{"content": "@dm-lead-b please review this"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	dispatched := dispatcher.getMessages()
	require.Len(t, dispatched, 2, "both DM partner and leading-mentioned agent must be dispatched")
	envelopes := make(map[string]messaging.DeliveryEnvelope, len(dispatched))
	for _, d := range dispatched {
		require.NotNil(t, d.structured)
		envelopes[d.agentSlug] = parseDeliveryEnvelope(t, d.structured.DeliveryText)
	}

	envA := envelopes[agentA.Slug]
	require.NotNil(t, envA.Conversation)
	assert.Equal(t, "message", envA.Type)

	envB := envelopes[agentB.Slug]
	require.NotNil(t, envB.Conversation)
	assert.Equal(t, "mention", envB.Type)
	assert.NotEqual(t, envA.Conversation.ID, envB.Conversation.ID)
	assert.Contains(t, envB.Metadata["mention_context"], "agent:"+agentA.Slug)
	assert.NotContains(t, envB.Metadata["mention_context"], envA.Conversation.ID)

	// Privacy invariant: agentB still cannot read agentA's DM.
	readOrigReq := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+envA.Conversation.ID+"/messages", nil)
	readOrigReq = readOrigReq.WithContext(agentContextWithScopes(agentB.ID, proj.ID, []AgentTokenScope{ScopeProjectRead}))
	readOrigRR := httptest.NewRecorder()
	srv.handleConvListMessages(readOrigRR, readOrigReq, envA.Conversation.ID)
	require.Equal(t, http.StatusForbidden, readOrigRR.Code)

	// agentB can read and reply to its own DM.
	readBReq := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+envB.Conversation.ID+"/messages", nil)
	readBReq = readBReq.WithContext(agentContextWithScopes(agentB.ID, proj.ID, []AgentTokenScope{ScopeProjectRead}))
	readBRR := httptest.NewRecorder()
	srv.handleConvListMessages(readBRR, readBReq, envB.Conversation.ID)
	require.Equal(t, http.StatusOK, readBRR.Code)

	replyPayload, _ := json.Marshal(OutboundMessageRequest{
		ConversationRef: "conv:" + envB.Conversation.ID,
		Msg:             "on it",
		Type:            "chat",
	})
	replyReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentB.ID+"/outbound-message", bytes.NewReader(replyPayload))
	replyReq.Header.Set("Content-Type", "application/json")
	replyReq = replyReq.WithContext(agentContextWithScopes(agentB.ID, proj.ID, []AgentTokenScope{ScopeProjectRead}))
	replyRR := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(replyRR, replyReq, agentB.ID)
	require.Equal(t, http.StatusOK, replyRR.Code, "body: %s", replyRR.Body.String())
}

// TestChatV2_DM_MentionReusesExistingDMAndUnauthorizedCreatesNoDM verifies
// that DM mention routing reuses an existing user<->mentioned-agent DM and
// that an unauthorized mention leaves no DM conversation behind.
func TestChatV2_DM_MentionReusesExistingDMAndUnauthorizedCreatesNoDM(t *testing.T) {
	srv, s, _, proj, _ := setupSendTest(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := t.Context()

	dispatcher := &brokerMockDispatcher{}
	srv.SetDispatcher(dispatcher)

	// Create a non-super-admin project member user so MessageModeNone denies them.
	memberUser := &store.User{
		ID:          tid("dm-reuse-member"),
		Email:       "dm-reuse-member@test.local",
		DisplayName: "DM Reuse Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, memberUser))
	require.NoError(t, s.CreateGroup(ctx, &store.Group{
		ID:        tid("dm-reuse-members-grp"),
		Name:      "Send Test Members",
		Slug:      projectMembersGroupSlug(proj.Slug),
		GroupType: store.GroupTypeExplicit,
		ProjectID: proj.ID,
	}))
	msgAuthzAddProjectMember(t, s, memberUser.ID, proj.ID, proj.Slug, store.GroupMemberRoleMember)

	agentA := &store.Agent{
		ID:          tid("dm-reuse-a"),
		ProjectID:   proj.ID,
		Name:        "DM Reuse A",
		Slug:        "dm-reuse-a",
		Phase:       "idle",
		OwnerID:     memberUser.ID,
		CreatedBy:   memberUser.ID,
		MessageMode: store.MessageModeProject,
	}
	agentB := &store.Agent{
		ID:          tid("dm-reuse-b"),
		ProjectID:   proj.ID,
		Name:        "DM Reuse B",
		Slug:        "dm-reuse-b",
		Phase:       "idle",
		OwnerID:     memberUser.ID,
		CreatedBy:   memberUser.ID,
		MessageMode: store.MessageModeProject,
	}
	otherOwnerID := mustCreateActiveUser(t, s, "other-owner-dm-mention")
	agentUnauth := &store.Agent{
		ID:          tid("dm-unauth-c"),
		ProjectID:   proj.ID,
		Name:        "DM Unauth C",
		Slug:        "dm-unauth-c",
		Phase:       "idle",
		OwnerID:     otherOwnerID,
		CreatedBy:   otherOwnerID,
		MessageMode: store.MessageModeNone,
	}
	for _, a := range []*store.Agent{agentA, agentB, agentUnauth} {
		require.NoError(t, s.CreateAgent(ctx, a))
	}

	// Pre-create memberUser<->agentB DM so we verify reuse.
	existingBConv, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, srv.messageLog, "user", memberUser.ID, "agent", agentB.ID)
	require.NoError(t, err)

	dmKey := "dm:agent:" + agentA.ID + ":user:" + memberUser.ID
	setDMConversationID(t, s, dmKey, proj.ID)

	rec := doRequestAsUser(t, srv, memberUser, http.MethodPost,
		"/api/v1/chat/conversations/"+dmKey+"/messages",
		map[string]string{"content": "looping in @dm-reuse-b and @dm-unauth-c"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	dispatched := dispatcher.getMessages()
	envelopes := make(map[string]messaging.DeliveryEnvelope, len(dispatched))
	for _, d := range dispatched {
		require.NotNil(t, d.structured)
		envelopes[d.agentSlug] = parseDeliveryEnvelope(t, d.structured.DeliveryText)
	}

	envB, ok := envelopes[agentB.Slug]
	require.True(t, ok)
	require.NotNil(t, envB.Conversation)
	assert.Equal(t, existingBConv.ConversationID, envB.Conversation.ID, "must reuse existing user<->agentB DM")

	_, unauthDispatched := envelopes[agentUnauth.Slug]
	assert.False(t, unauthDispatched, "unauthorized agent must not be dispatched")

	unauthKey, err := messages.DMConversationKey("user", memberUser.ID, "agent", agentUnauth.ID)
	require.NoError(t, err)
	_, err = s.GetConversationByExternalRef(ctx, "native", unauthKey)
	assert.ErrorIs(t, err, store.ErrNotFound, "unauthorized mention must not create a DM conversation")
}

// TestMentionFanout_AgentDM_StampsProvenanceWithoutLeakingParentConvID verifies
// that the agent-sender mention fan-out path (deliverAgentMentionCopy) stamps
// non-stripped mention_context provenance when routing a DM mention into a
// sender<->target DM, without leaking the parent DM conversation ID or a
// human's email address.
func TestMentionFanout_AgentDM_StampsProvenanceWithoutLeakingParentConvID(t *testing.T) {
	srv, s, project, sender, primary, bystander, dmConvID, dispatcher := mentionFanoutSetup(t)
	enableEnvelopeSwitch(t, srv, s)
	ctx := context.Background()

	// 1. Agent-to-agent DM mentioning @bystander.
	rr := sendViaOutbound(t, srv, sender, dmConvID, "checking with @"+bystander.Slug)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	got := dispatchesTo(dispatcher, bystander.ID)
	require.Len(t, got, 1)
	envB := parseDeliveryEnvelope(t, got[0].StructuredMessage.DeliveryText)
	require.NotNil(t, envB.Conversation)
	assert.Equal(t, "mention", envB.Type)
	assert.Contains(t, envB.Metadata["mention_context"], "agent:"+primary.Slug)

	// Parent DM ID must not appear in mention_context and bystander gets 403 on it.
	assert.NotEqual(t, dmConvID, envB.Conversation.ID)
	assert.NotContains(t, envB.Metadata["mention_context"], dmConvID)

	readParentReq := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/"+dmConvID+"/messages", nil)
	readParentReq = readParentReq.WithContext(agentContextWithScopes(bystander.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	readParentRR := httptest.NewRecorder()
	srv.handleConvListMessages(readParentRR, readParentReq, dmConvID)
	require.Equal(t, http.StatusForbidden, readParentRR.Code)

	// 2. Agent-to-human DM mentioning @bystander must not leak owner's email.
	wireWebBrokerForMentionTests(t, srv, s, project.ID, dispatcher)
	owner, err := s.GetUser(ctx, project.OwnerID)
	require.NoError(t, err)

	userBody, _ := json.Marshal(OutboundMessageRequest{
		Recipient: "user:" + owner.Email,
		Msg:       "fyi @" + bystander.Slug,
		Type:      "instruction",
	})
	userReq := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+sender.ID+"/outbound-message", bytes.NewReader(userBody))
	userReq.Header.Set("Content-Type", "application/json")
	userReq = userReq.WithContext(agentCtx(userReq.Context(), sender))
	userRR := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(userRR, userReq, sender.ID)
	require.Equal(t, http.StatusOK, userRR.Code, "body: %s", userRR.Body.String())

	gotAll := dispatchesTo(dispatcher, bystander.ID)
	require.Len(t, gotAll, 2)
	envB2 := parseDeliveryEnvelope(t, gotAll[1].StructuredMessage.DeliveryText)
	require.NotEmpty(t, envB2.Metadata["mention_context"])
	assert.NotContains(t, envB2.Metadata["mention_context"], owner.Email,
		"agent-to-human DM mention provenance must not disclose the human's email")
}
