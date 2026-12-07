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

// Default-agent delivery for agent posts into group conversations
// (ptone/scion#4605). Each test posts through the real outbound handler
// into a group conversation and asserts both whether the default agent
// received a delivery and the response's default_agent_result,
// woken_agents and no_agent_woken fields.
//
// Run: go test ./pkg/hub/ -run 'TestGroupDefaultAgentWake' -count=1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// groupWakeFixture is a group conversation created by sender, with the
// mention-fanout agents (sender, target, bystander) in one project.
type groupWakeFixture struct {
	srv        *Server
	s          store.Store
	projectID  string
	sender     *store.Agent
	target     *store.Agent
	bystander  *store.Agent
	convID     string
	dmConvID   string
	dispatcher *recordingDispatcher
}

func newGroupWakeFixture(t *testing.T) *groupWakeFixture {
	t.Helper()
	srv, s, project, sender, target, bystander, dmConvID, dispatcher := mentionFanoutSetup(t)
	wireWebBrokerForMentionTests(t, srv, s, project.ID, dispatcher)
	grantAgentProjectAccess(t, s, sender.ID, project.ID)

	createBytes, _ := json.Marshal(createConversationRequest{
		DisplayName: "gdw-group-conversation",
		ProjectID:   project.ID,
		Kind:        "group",
	})
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/conversations", bytes.NewReader(createBytes))
	createReq.Header.Set("Content-Type", "application/json")
	createReq = createReq.WithContext(agentContextWithScopes(sender.ID, project.ID, []AgentTokenScope{ScopeProjectRead}))
	createRR := httptest.NewRecorder()
	srv.handleCreateConversation(createRR, createReq)
	require.Equal(t, http.StatusCreated, createRR.Code, "body: %s", createRR.Body.String())
	var created conversationResponse
	require.NoError(t, json.Unmarshal(createRR.Body.Bytes(), &created))

	return &groupWakeFixture{srv: srv, s: s, projectID: project.ID, sender: sender,
		target: target, bystander: bystander, convID: created.ID, dmConvID: dmConvID, dispatcher: dispatcher}
}

func (f *groupWakeFixture) setDefault(t *testing.T, agentID string) {
	t.Helper()
	ctx := context.Background()
	conv, err := f.s.GetConversation(ctx, f.convID)
	require.NoError(t, err)
	conv.DefaultAgentID = &agentID
	require.NoError(t, f.s.UpdateConversation(ctx, conv))
}

// groupWakeResponse is the subset of the outbound response under test.
type groupWakeResponse struct {
	MessageID          string                   `json:"message_id"`
	MentionResults     []messages.MentionResult `json:"mention_results"`
	DefaultAgentResult *messages.MentionResult  `json:"default_agent_result"`
	WokenAgents        []string                 `json:"woken_agents"`
	NoAgentWoken       *bool                    `json:"no_agent_woken"`
}

func (f *groupWakeFixture) post(t *testing.T, msg, msgType string) groupWakeResponse {
	t.Helper()
	return f.postRequest(t, OutboundMessageRequest{
		Msg:             msg,
		Type:            msgType,
		ConversationRef: "conv:" + f.convID,
	})
}

func (f *groupWakeFixture) postRequest(t *testing.T, r OutboundMessageRequest) groupWakeResponse {
	t.Helper()
	body, _ := json.Marshal(r)
	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/agents/"+f.sender.ID+"/outbound-message", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(agentCtx(req.Context(), f.sender))
	rr := httptest.NewRecorder()
	f.srv.handleAgentOutboundMessage(rr, req, f.sender.ID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	var resp groupWakeResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.MessageID)
	return resp
}

// requireNoMentionRowFor asserts that no mention copy addressed to agentID
// was stored in conversationID.
func requireNoMentionRowFor(t *testing.T, s store.Store, conversationID, agentID string) {
	t.Helper()
	rows, err := s.ListMessages(context.Background(), store.MessageFilter{
		ConversationID: conversationID, Type: messages.TypeMention,
	}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	for _, m := range rows.Items {
		require.NotEqual(t, agentID, m.RecipientID,
			"no message row may be stored for an agent that was not woken")
	}
}

func requireNoAgentWoken(t *testing.T, resp groupWakeResponse) {
	t.Helper()
	require.Empty(t, resp.WokenAgents)
	require.NotNil(t, resp.NoAgentWoken, "a group post that reached no agent must set no_agent_woken")
	require.True(t, *resp.NoAgentWoken)
}

func TestGroupDefaultAgentWake_NoMentionWakesDefault(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	resp := f.post(t, "status update for the group", "")

	got := dispatchesTo(f.dispatcher, f.target.ID)
	require.Len(t, got, 1, "the default agent must receive the post exactly once")
	require.NotNil(t, got[0].StructuredMessage)
	require.Equal(t, messages.TypeMention, got[0].StructuredMessage.Type)
	require.Equal(t, f.convID, got[0].StructuredMessage.ConversationID,
		"the copy must land in the group conversation")
	require.Equal(t, "default_agent", got[0].StructuredMessage.Metadata["mention_position"])
	require.Equal(t, resp.MessageID, got[0].StructuredMessage.Metadata["mention_of"])
	require.Empty(t, dispatchesTo(f.dispatcher, f.bystander.ID))

	require.NotNil(t, resp.DefaultAgentResult)
	require.Equal(t, f.target.Slug, resp.DefaultAgentResult.Slug)
	require.Equal(t, "delivered", resp.DefaultAgentResult.Status)
	require.Equal(t, []string{f.target.Slug}, resp.WokenAgents)
	require.Nil(t, resp.NoAgentWoken, "no_agent_woken must be omitted when an agent was woken")
}

func TestGroupDefaultAgentWake_AgentMentionLeavesDefaultAlone(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	resp := f.post(t, "@"+mentionBystanderSlug+" please take this", "")

	require.Len(t, dispatchesTo(f.dispatcher, f.bystander.ID), 1)
	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID),
		"a post that @mentions an agent must not also reach the default agent")

	require.Nil(t, resp.DefaultAgentResult)
	require.Equal(t, []string{mentionBystanderSlug}, resp.WokenAgents)
	require.Nil(t, resp.NoAgentWoken)
}

func TestGroupDefaultAgentWake_FailedAgentMentionLeavesDefaultAlone(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	resp := f.post(t, "@gdw-no-such-agent are you there", "")

	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID),
		"a post whose agent mention failed must not reach the default agent")
	require.Len(t, resp.MentionResults, 1)
	require.Equal(t, "not_found", resp.MentionResults[0].Status)
	require.Nil(t, resp.DefaultAgentResult)
	requireNoAgentWoken(t, resp)
}

func TestGroupDefaultAgentWake_NoDefaultReportsNoAgentWoken(t *testing.T) {
	f := newGroupWakeFixture(t)

	resp := f.post(t, "anyone around", "")

	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID))
	require.Empty(t, dispatchesTo(f.dispatcher, f.bystander.ID))
	require.Nil(t, resp.DefaultAgentResult)
	requireNoAgentWoken(t, resp)
}

func TestGroupDefaultAgentWake_DefaultDeniedPairwise(t *testing.T) {
	f := newGroupWakeFixture(t)
	ctx := context.Background()
	target, err := f.s.GetAgent(ctx, f.target.ID)
	require.NoError(t, err)
	target.MessageMode = store.MessageModeNone
	require.NoError(t, f.s.UpdateAgent(ctx, target))
	f.setDefault(t, f.target.ID)

	resp := f.post(t, "status update for the group", "")

	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID),
		"a default agent the sender may not message must not receive the post")
	require.NotNil(t, resp.DefaultAgentResult)
	require.Equal(t, f.target.Slug, resp.DefaultAgentResult.Slug)
	require.Equal(t, "unauthorized", resp.DefaultAgentResult.Status)
	// The pre-check's own wording ("message delivery denied"), not the
	// later delivery's ("Message delivery denied"): the pairwise check
	// must refuse before delivery is attempted, so no row is stored.
	require.Equal(t, "message delivery denied", resp.DefaultAgentResult.Error,
		"the pairwise check must refuse before delivery is attempted")
	requireNoMentionRowFor(t, f.s, f.convID, f.target.ID)
	requireNoAgentWoken(t, resp)

	participants, err := f.s.ListParticipants(ctx, f.convID)
	require.NoError(t, err)
	for _, p := range participants {
		require.False(t, p.PrincipalKind == "agent" && p.PrincipalID == f.target.ID,
			"a refused default agent must not be registered as a participant")
	}
}

func TestGroupDefaultAgentWake_SelfPostDoesNotWakeSelf(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.sender.ID)

	resp := f.post(t, "my own update", "")

	require.Empty(t, dispatchesTo(f.dispatcher, f.sender.ID),
		"the default agent's own post must not be delivered back to it")
	require.NotNil(t, resp.DefaultAgentResult)
	require.Equal(t, f.sender.Slug, resp.DefaultAgentResult.Slug)
	require.Equal(t, "self", resp.DefaultAgentResult.Status)
	requireNoMentionRowFor(t, f.s, f.convID, f.sender.ID)
	requireNoAgentWoken(t, resp)
}

func TestGroupDefaultAgentWake_ExcludedTypeDoesNotWake(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	resp := f.post(t, "phase changed", messages.TypeStateChange)

	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID))
	require.Nil(t, resp.DefaultAgentResult)
	require.Empty(t, resp.WokenAgents)
	require.Nil(t, resp.NoAgentWoken, "a type that never reaches an agent must not report no_agent_woken")
}

func TestGroupDefaultAgentWake_HumanOnlyMentionLeavesDefaultAlone(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	ctx := context.Background()
	human := &store.User{
		ID:          tid("gdw-alice-human"),
		Email:       "alice-human@test.example",
		DisplayName: "Alice Smith",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, f.s.CreateUser(ctx, human))
	rd, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      human.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	cases := []struct {
		name string
		msg  string
	}{
		{name: "raw project member email", msg: "cc @parity-owner@test.example on this"},
		{name: "raw external email", msg: "cc @external-human@test.example on this"},
		{name: "display name slug", msg: "@alice-smith please review"},
		{name: "wrapped display name slug", msg: "**@alice-smith** please review"},
		{name: "email local part", msg: "hey @alice-human quick question"},
		{name: "user prefix mention", msg: "@user:parity-owner@test.example fyi"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(dispatchesTo(f.dispatcher, f.target.ID))
			resp := f.post(t, tc.msg, "")

			require.Len(t, dispatchesTo(f.dispatcher, f.target.ID), before,
				"a group post mentioning a human must not wake the default agent")
			require.Nil(t, resp.DefaultAgentResult)
			requireNoAgentWoken(t, resp)
		})
	}
	requireNoMentionRowFor(t, f.s, f.convID, f.target.ID)
}

func TestGroupDefaultAgentWake_HumanRecipientLeavesDefaultAlone(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	ctx := context.Background()
	wcs := f.srv.webChatStore
	require.NotNil(t, wcs)

	topicID := api.NewUUID()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: f.projectID, Name: "gdw-human-recipient-thread",
		DefaultAgent: f.target.Slug,
		CreatedBy:    tid("parity-owner"), CreatedAt: time.Now(),
	}))
	topicConvID, err := wcs.GetTopicConversationID(ctx, topicID)
	require.NoError(t, err)
	require.NotEmpty(t, topicConvID)

	cases := []struct {
		name string
		req  OutboundMessageRequest
	}{
		{
			name: "conv ref with user recipient",
			req: OutboundMessageRequest{
				ConversationRef: "conv:" + f.convID,
				Recipient:       "user:parity-owner@test.example",
				Msg:             "status update for the human",
			},
		},
		{
			name: "conversation id with user recipient",
			req: OutboundMessageRequest{
				ConversationID: f.convID,
				Recipient:      "user:parity-owner@test.example",
				Msg:            "status update for the human",
			},
		},
		{
			name: "topic conv ref with user recipient",
			req: OutboundMessageRequest{
				Recipient:       "user:parity-owner@test.example",
				Msg:             "status update for the human in thread",
				ConversationRef: "conv:" + topicConvID,
			},
		},
		{
			name: "conv ref with human recipient id",
			req: OutboundMessageRequest{
				ConversationRef: "conv:" + f.convID,
				RecipientID:     tid("parity-owner"),
				Msg:             "status update by recipient id",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(dispatchesTo(f.dispatcher, f.target.ID))
			resp := f.postRequest(t, tc.req)

			require.Len(t, dispatchesTo(f.dispatcher, f.target.ID), before,
				"a group post addressed to a human must not wake the default agent")
			require.Nil(t, resp.DefaultAgentResult)
			requireNoAgentWoken(t, resp)
		})
	}
	requireNoMentionRowFor(t, f.s, f.convID, f.target.ID)
	requireNoMentionRowFor(t, f.s, topicConvID, f.target.ID)
}

func TestGroupDefaultAgentWake_CodeBlockHumanMentionStillWakesDefault(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	resp := f.post(t, "status update:\n```\n@parity-owner@test.example\n```", "")

	got := dispatchesTo(f.dispatcher, f.target.ID)
	require.Len(t, got, 1, "a human mention inside a fenced code block must not suppress default-agent wake")
	require.NotNil(t, resp.DefaultAgentResult)
	require.Equal(t, "delivered", resp.DefaultAgentResult.Status)
	require.Equal(t, []string{f.target.Slug}, resp.WokenAgents)
	require.Nil(t, resp.NoAgentWoken)
}

func TestGroupDefaultAgentWake_DeletedDefaultReportedUnreachable(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)
	markAgentSoftDeleted(t, f.s, f.target.ID)

	resp := f.post(t, "status update for the group", "")

	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID))
	require.NotNil(t, resp.DefaultAgentResult)
	require.Equal(t, f.target.Slug, resp.DefaultAgentResult.Slug)
	require.Equal(t, "unreachable", resp.DefaultAgentResult.Status)
	requireNoAgentWoken(t, resp)
}

// A post into a native thread whose topic names the default agent (with no
// human recipient or mention): the copy lands in the thread's conversation
// and carries the thread's key.
func TestGroupDefaultAgentWake_TopicDefaultWokenByConvRef(t *testing.T) {
	f := newGroupWakeFixture(t)
	ctx := context.Background()
	wcs := f.srv.webChatStore
	require.NotNil(t, wcs)

	topicID := api.NewUUID()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: f.projectID, Name: "gdw-thread",
		DefaultAgent: f.target.Slug,
		CreatedBy:    tid("parity-owner"), CreatedAt: time.Now(),
	}))
	topicConvID, err := wcs.GetTopicConversationID(ctx, topicID)
	require.NoError(t, err)
	require.NotEmpty(t, topicConvID)
	conv, err := f.s.GetConversation(ctx, topicConvID)
	require.NoError(t, err)
	require.Nil(t, conv.DefaultAgentID, "precondition: the default comes from the topic only")
	require.NotEmpty(t, conv.ExternalRef, "precondition: the topic conversation has a thread key")

	resp := f.postRequest(t, OutboundMessageRequest{
		ConversationRef: "conv:" + topicConvID,
		Msg:             "status update for the thread",
	})

	got := dispatchesTo(f.dispatcher, f.target.ID)
	require.Len(t, got, 1, "the topic's default agent must receive the thread post exactly once")
	require.NotNil(t, got[0].StructuredMessage)
	require.Equal(t, messages.TypeMention, got[0].StructuredMessage.Type)
	require.Equal(t, topicConvID, got[0].StructuredMessage.ConversationID)
	require.Equal(t, conv.ExternalRef, got[0].StructuredMessage.Metadata["mention_source"])
	require.Equal(t, "default_agent", got[0].StructuredMessage.Metadata["mention_position"])

	require.NotNil(t, resp.DefaultAgentResult)
	require.Equal(t, f.target.Slug, resp.DefaultAgentResult.Slug)
	require.Equal(t, "delivered", resp.DefaultAgentResult.Status)
	require.Equal(t, []string{f.target.Slug}, resp.WokenAgents)
	require.Nil(t, resp.NoAgentWoken)
}

// The reporting fields belong to group posts only: a post to a user, or an
// agent-to-agent DM, reports neither.
func TestGroupDefaultAgentWake_UserPostReportsNeither(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	resp := f.postRequest(t, OutboundMessageRequest{
		Recipient: "user:parity-owner@test.example",
		Msg:       "a direct note",
	})

	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID))
	require.Nil(t, resp.DefaultAgentResult)
	require.Empty(t, resp.WokenAgents)
	require.Nil(t, resp.NoAgentWoken, "a post to a user must not report no_agent_woken")
}

func TestGroupDefaultAgentWake_AgentDMReportsNeither(t *testing.T) {
	f := newGroupWakeFixture(t)

	rr := sendViaOutbound(t, f.srv, f.sender, f.dmConvID, "a direct note")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &raw))
	require.NotContains(t, raw, "default_agent_result")
	require.NotContains(t, raw, "woken_agents")
	require.NotContains(t, raw, "no_agent_woken")
}

// A group conversation whose thread key names a topic that is linked to a
// different conversation does not take that topic's default agent.
func TestGroupDefaultAgentWake_TopicLinkedElsewhereIsIgnored(t *testing.T) {
	f := newGroupWakeFixture(t)
	ctx := context.Background()
	wcs := f.srv.webChatStore
	require.NotNil(t, wcs)

	topicID := api.NewUUID()
	require.NoError(t, wcs.CreateTopic(ctx, WebChatTopic{
		ID: topicID, ProjectID: f.projectID, Name: "gdw-linked-elsewhere",
		DefaultAgent: f.target.Slug,
		CreatedBy:    tid("parity-owner"), CreatedAt: time.Now(),
	}))
	topicConvID, err := wcs.GetTopicConversationID(ctx, topicID)
	require.NoError(t, err)
	topicConv, err := f.s.GetConversation(ctx, topicConvID)
	require.NoError(t, err)
	threadKey := topicConv.ExternalRef
	require.NotEmpty(t, threadKey)

	// Move the topic's own conversation off the thread key, and give the
	// fixture's group conversation that key. The topic still points at
	// its own conversation, not at the fixture's.
	topicConv.ExternalRef = threadKey + "-moved"
	require.NoError(t, f.s.UpdateConversation(ctx, topicConv))
	conv, err := f.s.GetConversation(ctx, f.convID)
	require.NoError(t, err)
	require.Nil(t, conv.DefaultAgentID)
	conv.ExternalRef = threadKey
	require.NoError(t, f.s.UpdateConversation(ctx, conv))

	resp := f.post(t, "status update for the group", "")

	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID),
		"a topic linked to another conversation must not supply the default agent")
	require.Nil(t, resp.DefaultAgentResult)
	requireNoAgentWoken(t, resp)
}

func TestGroupDefaultAgentWake_UserSuspendedDefaultReportsPhaseAndReason(t *testing.T) {
	f := newGroupWakeFixture(t)
	ctx := context.Background()
	require.NoError(t, f.s.UpdateAgentStatus(ctx, f.target.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	f.setDefault(t, f.target.ID)
	f.dispatcher.returnErr = errors.New("broker: agent not running")

	resp := f.post(t, "status update for user-suspended default", "")
	require.Empty(t, dispatchesTo(f.dispatcher, f.target.ID), "user-suspended default must not receive live dispatch while suspended")
	require.NotNil(t, resp.DefaultAgentResult)
	require.Equal(t, f.target.Slug, resp.DefaultAgentResult.Slug)
	require.Equal(t, "held", resp.DefaultAgentResult.Status)
	require.Equal(t, "suspended", resp.DefaultAgentResult.AgentPhase)
	require.Equal(t, "user", resp.DefaultAgentResult.SuspendReason)
	requireNoAgentWoken(t, resp)
}

func TestGroupDefaultAgentWake_AmbiguousHumanMentionDoesNotWakeDefault(t *testing.T) {
	f := newGroupWakeFixture(t)
	f.setDefault(t, f.target.ID)

	ctx := context.Background()
	rd, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	for _, u := range []*store.User{
		{
			ID:          tid("gdw-alex-1"),
			Email:       "alex.kim1@test.example",
			DisplayName: "Alex Kim",
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     time.Now(),
		},
		{
			ID:          tid("gdw-alex-2"),
			Email:       "alex.kim2@test.example",
			DisplayName: "Alex Kim",
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     time.Now(),
		},
	} {
		require.NoError(t, f.s.CreateUser(ctx, u))
		_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      u.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedBy:        "test",
		})
		require.NoError(t, err)
	}

	require.True(t, f.srv.groupPostMentionsHuman(ctx, f.projectID, "cc @alex-kim please take a look", nil),
		"ambiguous human display-name slug is still a human mention for wake suppression")

	before := len(dispatchesTo(f.dispatcher, f.target.ID))
	resp := f.post(t, "cc @alex-kim please take a look", "")
	require.Len(t, dispatchesTo(f.dispatcher, f.target.ID), before,
		"an ambiguous human mention must not wake the default agent")
	require.Nil(t, resp.DefaultAgentResult)
	requireNoAgentWoken(t, resp)
}
