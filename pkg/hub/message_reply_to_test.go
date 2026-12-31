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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type replyToCaptureDispatcher struct {
	mu         sync.Mutex
	dispatched []replyToDispatched
}

type replyToDispatched struct {
	AgentID      string
	AgentSlug    string
	DeliveryText string
	Msg          *messages.StructuredMessage
}

func (d *replyToCaptureDispatcher) DispatchAgentMessage(_ context.Context, agent *store.Agent, _ string, _ bool, sm *messages.StructuredMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var copied *messages.StructuredMessage
	var deliveryText string
	if sm != nil {
		c := *sm
		copied = &c
		deliveryText = sm.DeliveryText
	}
	d.dispatched = append(d.dispatched, replyToDispatched{
		AgentID:      agent.ID,
		AgentSlug:    agent.Slug,
		DeliveryText: deliveryText,
		Msg:          copied,
	})
	return nil
}

func (d *replyToCaptureDispatcher) items() []replyToDispatched {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]replyToDispatched, len(d.dispatched))
	copy(out, d.dispatched)
	return out
}

func (d *replyToCaptureDispatcher) DispatchAgentCreate(_ context.Context, _ *store.Agent) (*CreateDispatchResult, error) {
	return nil, nil
}
func (d *replyToCaptureDispatcher) DispatchAgentProvision(_ context.Context, _ *store.Agent) error {
	return nil
}
func (d *replyToCaptureDispatcher) DispatchAgentReprovision(_ context.Context, _ *store.Agent, _ ReprovisionOptions) error {
	return nil
}
func (d *replyToCaptureDispatcher) DispatchAgentStart(_ context.Context, _ *store.Agent, _ string, _ bool) error {
	return nil
}
func (d *replyToCaptureDispatcher) DispatchAgentStop(_ context.Context, _ *store.Agent) error {
	return nil
}
func (d *replyToCaptureDispatcher) DispatchAgentRestart(_ context.Context, _ *store.Agent) error {
	return nil
}
func (d *replyToCaptureDispatcher) DispatchAgentResetAuth(_ context.Context, _ *store.Agent) error {
	return nil
}
func (d *replyToCaptureDispatcher) DispatchAgentDelete(_ context.Context, _ *store.Agent, _, _, _ bool, _ time.Time) error {
	return nil
}
func (d *replyToCaptureDispatcher) DispatchAgentLogs(_ context.Context, _ *store.Agent, _ int) (string, error) {
	return "", nil
}
func (d *replyToCaptureDispatcher) DispatchAgentExec(_ context.Context, _ *store.Agent, _ []string, _ int) (string, int, error) {
	return "", 0, nil
}
func (d *replyToCaptureDispatcher) DispatchCheckAgentPrompt(_ context.Context, _ *store.Agent) (bool, error) {
	return false, nil
}
func (d *replyToCaptureDispatcher) DispatchAgentCreateWithGather(_ context.Context, _ *store.Agent) (*CreateDispatchResult, error) {
	return nil, nil
}
func (d *replyToCaptureDispatcher) DispatchFinalizeEnv(_ context.Context, _ *store.Agent, _ map[string]string) (*CreateDispatchResult, error) {
	return nil, nil
}

func postOutboundReplyTo(t *testing.T, srv *Server, projectID, agentID string, payload OutboundMessageRequest) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/outbound-message", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: agentID},
		ProjectID: projectID,
	}}))
	rr := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(rr, req, agentID)
	return rr
}

func postAgentMessageReplyTo(t *testing.T, srv *Server, targetAgentID string, ident Identity, payload MessageRequest) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+targetAgentID+"/message", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), ident))
	rr := httptest.NewRecorder()
	srv.handleAgentMessage(rr, req, targetAgentID)
	return rr
}

func seedTestBroker(t *testing.T, s store.Store) *store.RuntimeBroker {
	t.Helper()
	b := &store.RuntimeBroker{
		ID:       api.NewUUID(),
		Name:     "reply-test-broker",
		Slug:     "reply-test-broker",
		Status:   store.BrokerStatusOnline,
		Endpoint: "http://127.0.0.1:9999",
	}
	require.NoError(t, s.CreateRuntimeBroker(context.Background(), b))
	return b
}

func seedParentMessage(t *testing.T, s store.Store, projectID, convID, sender, senderID, recipient, recipientID, body, msgType string) *store.Message {
	t.Helper()
	if msgType == "" {
		msgType = messages.TypeInstruction
	}
	m := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      projectID,
		ConversationID: convID,
		Sender:         sender,
		SenderID:       senderID,
		Recipient:      recipient,
		RecipientID:    recipientID,
		Msg:            body,
		Type:           msgType,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}
	require.NoError(t, s.CreateMessage(context.Background(), m))
	return m
}

func TestReplyTo_DirectConversation_DirectAndBrokerPaths(t *testing.T) {
	for _, tc := range []struct {
		name      string
		useBroker bool
	}{
		{name: "direct_path", useBroker: false},
		{name: "broker_path", useBroker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				srv     *Server
				s       store.Store
				project *store.Project
				agent   *store.Agent
				user    *store.User
			)
			if tc.useBroker {
				srv, s, project, agent, user = def141BrokerSetup(t)
			} else {
				srv, s, project, agent, user = def138Setup(t)
			}
			wcs, _ := newTestWebChatStoreWithMessages(t)
			srv.SetWebChatStore(wcs)

			spyEvents := &spyEventPublisher{}
			srv.events = spyEvents
			if bp := srv.GetMessageBrokerProxy(); bp != nil {
				bp.events = spyEvents
			}

			ctx := context.Background()
			dmConv, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, nil, "user", user.ID, "agent", agent.ID)
			require.NoError(t, err)

			parent := seedParentMessage(t, s, project.ID, dmConv.ConversationID,
				"user:"+user.Email, user.ID, "agent:"+agent.Slug, agent.ID, "Can you check the build?", messages.TypeInstruction)

			// 1. Reply with --reply-to persists ReplyToMessageID on store.Message,
			//    records webchat_message_ext.reply_to_id, and publishes SSE with ReplyToMessageID.
			rr := postOutboundReplyTo(t, srv, project.ID, agent.ID, OutboundMessageRequest{
				Msg:              "Build is green now.",
				Type:             messages.TypeInstruction,
				ConversationRef:  "conv:" + dmConv.ConversationID,
				ReplyToMessageID: parent.ID,
			})
			require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

			var resp struct {
				MessageID      string `json:"message_id"`
				ConversationID string `json:"conversation_id"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			require.NotEmpty(t, resp.MessageID)
			assert.Equal(t, dmConv.ConversationID, resp.ConversationID)

			require.Eventually(t, func() bool {
				stored, getErr := s.GetMessage(ctx, resp.MessageID)
				return getErr == nil && stored != nil
			}, 3*time.Second, 20*time.Millisecond)

			stored, err := s.GetMessage(ctx, resp.MessageID)
			require.NoError(t, err)
			assert.Equal(t, parent.ID, stored.ReplyToMessageID, "stored row must persist ReplyToMessageID")

			ext, err := wcs.GetMessageExt(ctx, resp.MessageID)
			require.NoError(t, err)
			require.NotNil(t, ext, "webchat_message_ext row must be written for web chat reply preview")
			assert.Equal(t, parent.ID, ext.ReplyToID)

			require.Eventually(t, func() bool {
				for _, m := range spyEvents.getUserMessages() {
					if m.ID == resp.MessageID {
						return m.ReplyToMessageID == parent.ID
					}
				}
				return false
			}, 3*time.Second, 20*time.Millisecond, "SSE published message must carry ReplyToMessageID")

			// Verify userMessageEvent wire projection carries replyToMessageId.
			evt := userMessageEvent(stored, nil, dmConv.ExternalRef)
			assert.Equal(t, parent.ID, evt.ReplyToMessageID)

			// 2. Ordinary send without --reply-to leaves ReplyToMessageID empty and writes no reply ext.
			rrPlain := postOutboundReplyTo(t, srv, project.ID, agent.ID, OutboundMessageRequest{
				Msg:             "Standalone follow-up.",
				Type:            messages.TypeInstruction,
				ConversationRef: "conv:" + dmConv.ConversationID,
			})
			require.Equal(t, http.StatusOK, rrPlain.Code, "body: %s", rrPlain.Body.String())
			var plainResp struct {
				MessageID string `json:"message_id"`
			}
			require.NoError(t, json.Unmarshal(rrPlain.Body.Bytes(), &plainResp))

			require.Eventually(t, func() bool {
				m, getErr := s.GetMessage(ctx, plainResp.MessageID)
				return getErr == nil && m != nil
			}, 3*time.Second, 20*time.Millisecond)

			plainStored, err := s.GetMessage(ctx, plainResp.MessageID)
			require.NoError(t, err)
			assert.Empty(t, plainStored.ReplyToMessageID)
			plainExt, err := wcs.GetMessageExt(ctx, plainResp.MessageID)
			require.NoError(t, err)
			if plainExt != nil {
				assert.Empty(t, plainExt.ReplyToID)
			}
		})
	}
}

func TestReplyTo_GroupConversation_PersistAndDeliverToMentionedAndDefaultAgent(t *testing.T) {
	srv, s, project, sender, user := def138Setup(t)
	ctx := context.Background()

	wcs, _ := newTestWebChatStoreWithMessages(t)
	srv.SetWebChatStore(wcs)
	disp := &replyToCaptureDispatcher{}
	srv.SetDispatcher(disp)

	broker := seedTestBroker(t, s)
	peer := &store.Agent{
		ID:              tid("reply-group-peer"),
		Name:            "reviewer",
		Slug:            "reviewer",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
	}
	require.NoError(t, s.CreateAgent(ctx, peer))

	// Group conversation with peer as default agent.
	groupConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:           "group",
		Surface:        "native",
		ExternalRef:    "thread:" + project.ID + ":reply-group-topic",
		ProjectID:      &project.ID,
		DriftState:     "active",
		DisplayName:    "reply-group-topic",
		DefaultAgentID: &peer.ID,
	})
	require.NoError(t, err)

	parent := seedParentMessage(t, s, project.ID, groupConv.ID,
		"user:"+user.Email, user.ID, "thread:"+groupConv.ID, groupConv.ID, "Which shard owns this test?", messages.TypeChat)

	// 1. Group reply with @mention of peer: persists parent on primary row + webchat ext,
	//    and delivers reply_to in peer's mention envelope.
	rrMention := postOutboundReplyTo(t, srv, project.ID, sender.ID, OutboundMessageRequest{
		Msg:              "@reviewer it is shard 4.",
		Type:             messages.TypeInstruction,
		ConversationRef:  "conv:" + groupConv.ID,
		ReplyToMessageID: parent.ID,
	})
	require.Equal(t, http.StatusOK, rrMention.Code, "body: %s", rrMention.Body.String())

	var mentionResp struct {
		MessageID string `json:"message_id"`
	}
	require.NoError(t, json.Unmarshal(rrMention.Body.Bytes(), &mentionResp))

	storedPrimary, err := s.GetMessage(ctx, mentionResp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, parent.ID, storedPrimary.ReplyToMessageID)

	ext, err := wcs.GetMessageExt(ctx, mentionResp.MessageID)
	require.NoError(t, err)
	require.NotNil(t, ext)
	assert.Equal(t, parent.ID, ext.ReplyToID)

	dispatched := disp.items()
	require.Len(t, dispatched, 1, "expected one mention delivery to peer")
	assert.Equal(t, peer.ID, dispatched[0].AgentID)
	assert.Contains(t, dispatched[0].DeliveryText, `"reply_to": "`+parent.ID+`"`)

	// 2. Group reply without @mention wakes the group's default agent (peer) with reply_to intact.
	rrDefault := postOutboundReplyTo(t, srv, project.ID, sender.ID, OutboundMessageRequest{
		Msg:              "Adding one more detail for the default agent.",
		Type:             messages.TypeInstruction,
		ConversationRef:  "conv:" + groupConv.ID,
		ReplyToMessageID: parent.ID,
	})
	require.Equal(t, http.StatusOK, rrDefault.Code, "body: %s", rrDefault.Body.String())

	dispatched = disp.items()
	require.Len(t, dispatched, 2, "expected second delivery via group default agent wake")
	assert.Equal(t, peer.ID, dispatched[1].AgentID)
	assert.Contains(t, dispatched[1].DeliveryText, `"reply_to": "`+parent.ID+`"`)
}

func TestReplyTo_AgentToAgentDM_OutboundConvRefAndStructuredMessagePaths(t *testing.T) {
	srv, s, project, sender, _ := def138Setup(t)
	ctx := context.Background()

	wcs, _ := newTestWebChatStoreWithMessages(t)
	srv.SetWebChatStore(wcs)
	disp := &replyToCaptureDispatcher{}
	srv.SetDispatcher(disp)

	broker := seedTestBroker(t, s)
	target := &store.Agent{
		ID:              tid("reply-dm-target"),
		Name:            "reviewer",
		Slug:            "reviewer",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
	}
	require.NoError(t, s.CreateAgent(ctx, target))

	bystander := &store.Agent{
		ID:              tid("reply-dm-bystander"),
		Name:            "bystander",
		Slug:            "bystander",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
	}
	require.NoError(t, s.CreateAgent(ctx, bystander))

	dmConv, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, nil, "agent", sender.ID, "agent", target.ID)
	require.NoError(t, err)

	parent := seedParentMessage(t, s, project.ID, dmConv.ConversationID,
		"agent:"+target.Slug, target.ID, "agent:"+sender.Slug, sender.ID, "Please check line 42.", messages.TypeInstruction)

	// Path A: outbound endpoint with conv:<dm-id> -> ExecuteAgentDM.
	rrOut := postOutboundReplyTo(t, srv, project.ID, sender.ID, OutboundMessageRequest{
		Msg:              "Checked line 42, looks good.",
		Type:             messages.TypeInstruction,
		ConversationRef:  "conv:" + dmConv.ConversationID,
		ReplyToMessageID: parent.ID,
	})
	require.Equal(t, http.StatusOK, rrOut.Code, "body: %s", rrOut.Body.String())

	var outResp struct {
		MessageID string `json:"message_id"`
	}
	require.NoError(t, json.Unmarshal(rrOut.Body.Bytes(), &outResp))
	require.NotEmpty(t, outResp.MessageID)

	storedOut, err := s.GetMessage(ctx, outResp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, parent.ID, storedOut.ReplyToMessageID)

	extOut, err := wcs.GetMessageExt(ctx, outResp.MessageID)
	require.NoError(t, err)
	require.NotNil(t, extOut)
	assert.Equal(t, parent.ID, extOut.ReplyToID)

	dispatched := disp.items()
	require.Len(t, dispatched, 1)
	assert.Equal(t, target.ID, dispatched[0].AgentID)
	assert.Contains(t, dispatched[0].DeliveryText, `"reply_to": "`+parent.ID+`"`)

	// Path B: structured /message endpoint (@reviewer) -> handleAgentMessage -> ExecuteAgentDM.
	// Also @mentions @bystander: bystander receives a separate DM mention copy that MUST NOT
	// leak the private sender<->target DM's reply_to parent ID.
	senderIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: sender.ID},
		ProjectID: project.ID,
	}}
	rrDM := postAgentMessageReplyTo(t, srv, target.ID, senderIdent, MessageRequest{
		StructuredMessage: messages.NewInstruction("agent:"+sender.Slug, "agent:"+target.Slug, "Follow-up on line 42; FYI @bystander."),
		ReplyToMessageID:  parent.ID,
	})
	require.Equal(t, http.StatusOK, rrDM.Code, "body: %s", rrDM.Body.String())

	var dmResp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rrDM.Body.Bytes(), &dmResp))
	require.NotEmpty(t, dmResp.MessageID)

	storedDM, err := s.GetMessage(ctx, dmResp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, parent.ID, storedDM.ReplyToMessageID)

	dispatched = disp.items()
	require.Len(t, dispatched, 3, "expected target DM + bystander mention DM")
	assert.Equal(t, target.ID, dispatched[1].AgentID)
	assert.Contains(t, dispatched[1].DeliveryText, `"reply_to": "`+parent.ID+`"`)
	assert.Equal(t, bystander.ID, dispatched[2].AgentID)
	assert.NotContains(t, dispatched[2].DeliveryText, `"reply_to"`, "mention copy in a separate DM must not leak parent ID from another conversation")

	// Path C: ordinary DM without --reply-to omits reply_to from stored row and envelope.
	rrPlain := postAgentMessageReplyTo(t, srv, target.ID, senderIdent, MessageRequest{
		StructuredMessage: messages.NewInstruction("agent:"+sender.Slug, "agent:"+target.Slug, "Unrelated message."),
	})
	require.Equal(t, http.StatusOK, rrPlain.Code, "body: %s", rrPlain.Body.String())
	var plainResp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rrPlain.Body.Bytes(), &plainResp))

	storedPlain, err := s.GetMessage(ctx, plainResp.MessageID)
	require.NoError(t, err)
	assert.Empty(t, storedPlain.ReplyToMessageID)

	dispatched = disp.items()
	require.Len(t, dispatched, 4)
	assert.NotContains(t, dispatched[3].DeliveryText, `"reply_to"`)
}

func TestReplyTo_RefusalCases_NoPersistence(t *testing.T) {
	srv, s, project, sender, user := def138Setup(t)
	ctx := context.Background()

	disp := &replyToCaptureDispatcher{}
	srv.SetDispatcher(disp)

	target := &store.Agent{
		ID:        tid("reply-refuse-target"),
		Name:      "target",
		Slug:      "target",
		ProjectID: project.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, target))

	otherUser := &store.User{
		ID:          tid("reply-refuse-other-user"),
		Email:       "other@example.com",
		DisplayName: "Other User",
	}
	require.NoError(t, s.CreateUser(ctx, otherUser))

	// Direct conversation (sender <-> user)
	directConv, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, nil, "user", user.ID, "agent", sender.ID)
	require.NoError(t, err)

	// Group conversation (project)
	groupConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + project.ID + ":refuse-group",
		ProjectID:   &project.ID,
		DriftState:  "active",
		DisplayName: "refuse-group",
	})
	require.NoError(t, err)

	// Agent-to-agent DM (sender <-> target)
	agentDMConv, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, nil, "agent", sender.ID, "agent", target.ID)
	require.NoError(t, err)

	// Private DM that sender CANNOT see (otherUser <-> target)
	privateOtherConv, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, nil, "user", otherUser.ID, "agent", target.ID)
	require.NoError(t, err)
	unreadableMsg := seedParentMessage(t, s, project.ID, privateOtherConv.ConversationID,
		"user:"+otherUser.Email, otherUser.ID, "agent:"+target.Slug, target.ID, "secret DM", messages.TypeInstruction)

	// Another conversation the sender CAN see, used for cross-conversation refusal.
	crossConvMsg := seedParentMessage(t, s, project.ID, groupConv.ID,
		"user:"+user.Email, user.ID, "thread:"+groupConv.ID, groupConv.ID, "group msg", messages.TypeChat)
	directMsg := seedParentMessage(t, s, project.ID, directConv.ConversationID,
		"user:"+user.Email, user.ID, "agent:"+sender.Slug, sender.ID, "direct msg", messages.TypeInstruction)
	reactionMsg := seedParentMessage(t, s, project.ID, directConv.ConversationID,
		"user:"+user.Email, user.ID, "agent:"+sender.Slug, sender.ID, "thumbsup", messages.TypeReaction)

	countMessages := func(convID string) int {
		res, listErr := s.ListMessages(ctx, store.MessageFilter{ConversationID: convID}, store.ListOptions{Limit: 100})
		require.NoError(t, listErr)
		return len(res.Items)
	}

	type refuseCase struct {
		name          string
		replyTo       string
		wantStatus    int
		wantErrSubstr string
	}

	cases := func(crossParentID string) []refuseCase {
		return []refuseCase{
			{
				name:          "invalid_uuid",
				replyTo:       "not-a-uuid",
				wantStatus:    http.StatusBadRequest,
				wantErrSubstr: "reply_to_message_id must be a valid UUID",
			},
			{
				name:          "nonexistent_parent",
				replyTo:       uuid.NewString(),
				wantStatus:    http.StatusForbidden,
				wantErrSubstr: "reply_to_message_id is not authorized for this conversation",
			},
			{
				name:          "cross_conversation_parent",
				replyTo:       crossParentID,
				wantStatus:    http.StatusForbidden,
				wantErrSubstr: "reply_to_message_id is not authorized for this conversation",
			},
			{
				name:          "unauthorized_private_parent",
				replyTo:       unreadableMsg.ID,
				wantStatus:    http.StatusForbidden,
				wantErrSubstr: "reply_to_message_id is not authorized for this conversation",
			},
		}
	}

	// 1. Direct conversation refusals (plus reaction row).
	for _, tc := range append(cases(crossConvMsg.ID), refuseCase{
		name:          "reaction_parent",
		replyTo:       reactionMsg.ID,
		wantStatus:    http.StatusBadRequest,
		wantErrSubstr: "cannot reply to a reaction",
	}) {
		t.Run("direct/"+tc.name, func(t *testing.T) {
			before := countMessages(directConv.ConversationID)
			rr := postOutboundReplyTo(t, srv, project.ID, sender.ID, OutboundMessageRequest{
				Msg:              "should not persist",
				Type:             messages.TypeInstruction,
				ConversationRef:  "conv:" + directConv.ConversationID,
				ReplyToMessageID: tc.replyTo,
			})
			assert.Equal(t, tc.wantStatus, rr.Code, "body: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), tc.wantErrSubstr)
			assert.Equal(t, before, countMessages(directConv.ConversationID), "refused reply must not persist a row")
		})
	}

	// 2. Group conversation refusals.
	for _, tc := range cases(directMsg.ID) {
		t.Run("group/"+tc.name, func(t *testing.T) {
			before := countMessages(groupConv.ID)
			rr := postOutboundReplyTo(t, srv, project.ID, sender.ID, OutboundMessageRequest{
				Msg:              "should not persist",
				Type:             messages.TypeInstruction,
				ConversationRef:  "conv:" + groupConv.ID,
				ReplyToMessageID: tc.replyTo,
			})
			assert.Equal(t, tc.wantStatus, rr.Code, "body: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), tc.wantErrSubstr)
			assert.Equal(t, before, countMessages(groupConv.ID), "refused reply must not persist a row")
		})
	}

	// 3. Agent-to-agent DM refusals (both outbound conv: and structured /message paths).
	senderIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: sender.ID},
		ProjectID: project.ID,
	}}
	for _, tc := range cases(directMsg.ID) {
		t.Run("agent_dm_outbound/"+tc.name, func(t *testing.T) {
			before := countMessages(agentDMConv.ConversationID)
			rr := postOutboundReplyTo(t, srv, project.ID, sender.ID, OutboundMessageRequest{
				Msg:              "should not persist",
				Type:             messages.TypeInstruction,
				ConversationRef:  "conv:" + agentDMConv.ConversationID,
				ReplyToMessageID: tc.replyTo,
			})
			assert.Equal(t, tc.wantStatus, rr.Code, "body: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), tc.wantErrSubstr)
			assert.Equal(t, before, countMessages(agentDMConv.ConversationID), "refused reply must not persist a row")
		})
		t.Run("agent_dm_message/"+tc.name, func(t *testing.T) {
			before := countMessages(agentDMConv.ConversationID)
			rr := postAgentMessageReplyTo(t, srv, target.ID, senderIdent, MessageRequest{
				StructuredMessage: messages.NewInstruction("agent:"+sender.Slug, "agent:"+target.Slug, "should not persist"),
				ReplyToMessageID:  tc.replyTo,
			})
			assert.Equal(t, tc.wantStatus, rr.Code, "body: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), tc.wantErrSubstr)
			assert.Equal(t, before, countMessages(agentDMConv.ConversationID), "refused reply must not persist a row")
		})
	}

	// 4. Hub /message refuses reply_to_message_id on group[] multi-target fan-out.
	t.Run("group_recipient_rejected", func(t *testing.T) {
		before := countMessages(agentDMConv.ConversationID)
		rr := postAgentMessageReplyTo(t, srv, target.ID, senderIdent, MessageRequest{
			StructuredMessage: messages.NewInstruction("agent:"+sender.Slug, "group[agent:target,agent:other]", "should not fan out"),
			ReplyToMessageID:  directMsg.ID,
		})
		assert.Equal(t, http.StatusBadRequest, rr.Code, "body: %s", rr.Body.String())
		assert.Contains(t, rr.Body.String(), "reply_to_message_id is not accepted on group sends")
		assert.Equal(t, before, countMessages(agentDMConv.ConversationID), "refused group[] reply must not persist a row")
	})

	assert.Empty(t, disp.items(), "no refused reply may dispatch to any agent")
}

func TestReplyTo_HeldMessageRedrive_PreservesReplyTo(t *testing.T) {
	srv, s, project, sender, _ := def138Setup(t)
	ctx := context.Background()

	disp := &replyToCaptureDispatcher{}
	srv.SetDispatcher(disp)

	broker := seedTestBroker(t, s)
	target := &store.Agent{
		ID:              tid("reply-redrive-target"),
		Name:            "sleepy",
		Slug:            "sleepy",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		RunID:           "run-redrive-1",
		Phase:           "suspended",
		SuspendReason:   "user",
	}
	require.NoError(t, s.CreateAgent(ctx, target))

	dmConv, err := messaging.ResolveOrCreateDMConversation(ctx, s, s, nil, "agent", sender.ID, "agent", target.ID)
	require.NoError(t, err)

	parent := seedParentMessage(t, s, project.ID, dmConv.ConversationID,
		"agent:"+target.Slug, target.ID, "agent:"+sender.Slug, sender.ID, "Check this when you wake up.", messages.TypeInstruction)

	// Send a --reply-to DM while target is user-suspended (no --wake): held in awaiting_session.
	senderIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: sender.ID},
		ProjectID: project.ID,
	}}
	rr := postAgentMessageReplyTo(t, srv, target.ID, senderIdent, MessageRequest{
		StructuredMessage: messages.NewInstruction("agent:"+sender.Slug, "agent:"+target.Slug, "Checked and ready."),
		ReplyToMessageID:  parent.ID,
	})
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	var resp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.True(t, resp.Held, "message to user-suspended target should be held")
	require.NotEmpty(t, resp.MessageID)
	assert.Empty(t, disp.items(), "held message must not dispatch before target resumes")

	stored, err := s.GetMessage(ctx, resp.MessageID)
	require.NoError(t, err)
	assert.Equal(t, parent.ID, stored.ReplyToMessageID)

	// Resume target (mint run ID + rebind held messages, as start/resume does) and redrive.
	_, err = s.SetAgentRunID(ctx, target.ID, "run-redrive-1", nil)
	require.NoError(t, err)
	rebound, err := s.RebindHeldMessagesLaunch(ctx, target.ID, "", "run-redrive-1")
	require.NoError(t, err)
	assert.Equal(t, 1, rebound)
	require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
		Phase:    "running",
		Activity: "idle",
	}))

	srv.redriveAgentHeldMessagesOnce(ctx, target.ID)

	dispatched := disp.items()
	require.Len(t, dispatched, 1, "expected held message to be redriven once target is running")
	assert.Equal(t, target.ID, dispatched[0].AgentID)
	assert.Contains(t, dispatched[0].DeliveryText, `"reply_to": "`+parent.ID+`"`)
	assert.Contains(t, dispatched[0].DeliveryText, `"type": "reply"`)
}
