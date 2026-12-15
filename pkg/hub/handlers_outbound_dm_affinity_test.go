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
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dmAffinitySetup builds a native DM between agent and user with "web" and
// "telegram" spokes registered ("slack" is deliberately not registered).
func dmAffinitySetup(t *testing.T) (*Server, store.Store, WebChatStore, *store.Project, *store.Agent, *store.User, *store.Conversation) {
	t.Helper()
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: eventbus.InProcessBusName, Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "web", Bus: nullSpokeEventBus{}},
		{Name: "telegram", Bus: nullSpokeEventBus{}},
	}, slog.Default())
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	proxy := NewMessageBrokerProxy(fanout, s, events,
		func() AgentDispatcher { return nil }, slog.Default())
	proxy.Start()
	t.Cleanup(proxy.Stop)
	srv.SetMessageBrokerProxy(proxy)
	srv.mu.RLock()
	proxy.webChatStore = srv.webChatStore
	srv.mu.RUnlock()
	proxy.subscribeProjectUserMessages(project.ID)

	dmKey, err := messages.DMConversationKey("agent", agent.ID, "user", user.ID)
	require.NoError(t, err)
	dmConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind: "direct", Surface: "native", ExternalRef: dmKey, DriftState: "active",
	})
	require.NoError(t, err)
	return srv, s, wcs, project, agent, user, dmConv
}

// replyChannel sends a conv-ref reply and returns the stored channel.
func replyChannel(t *testing.T, srv *Server, s store.Store, projectID, agentID, convID, text string) string {
	t.Helper()
	rr := postConvRefNoRecipient(t, srv, projectID, agentID, text, "conv:"+convID)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var ch string
	require.Eventually(t, func() bool {
		msgs, err := s.ListMessages(context.Background(), store.MessageFilter{ConversationID: convID}, store.ListOptions{Limit: 20})
		if err != nil {
			return false
		}
		for i := range msgs.Items {
			if msgs.Items[i].Msg == text {
				ch = msgs.Items[i].Channel
				return true
			}
		}
		return false
	}, 5*time.Second, 50*time.Millisecond, "message not persisted")
	return ch
}

// seedUserDMMessage stores a message sent by the user in the DM conversation.
func seedUserDMMessage(t *testing.T, s store.Store, project *store.Project, agent *store.Agent, user *store.User, convID, channel string, at time.Time) {
	t.Helper()
	require.NoError(t, s.CreateMessage(context.Background(), &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      project.ID,
		Sender:         "user:" + user.Email,
		SenderID:       user.ID,
		Recipient:      "agent:" + agent.Slug,
		RecipientID:    agent.ID,
		AgentID:        agent.ID,
		Msg:            "user says hi via " + channel,
		Type:           messages.TypeInstruction,
		Channel:        channel,
		ConversationID: convID,
		CreatedAt:      at,
	}))
}

func TestDMReplyChannel_Native(t *testing.T) {
	for _, tc := range []struct {
		name string
		last string // channel of the user's last message in the DM; "" = none
		want string
	}{
		{"telegram last message routes reply to telegram", "telegram", "telegram"},
		{"web last message stays web", "web", "web"},
		{"no user message stays web", "", "web"},
		{"unregistered channel is ignored", "slack", "web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, _, project, agent, user, dmConv := dmAffinitySetup(t)
			if tc.last != "" {
				seedUserDMMessage(t, s, project, agent, user, dmConv.ID, tc.last, time.Now().Add(-time.Minute))
			}
			got := replyChannel(t, srv, s, project.ID, agent.ID, dmConv.ID, "dm reply")
			assert.Equal(t, tc.want, got)
		})
	}
}

// Only the newest user message decides: web after telegram answers on web.
func TestDMReplyChannel_NewestUserMessageWins(t *testing.T) {
	srv, s, _, project, agent, user, dmConv := dmAffinitySetup(t)
	seedUserDMMessage(t, s, project, agent, user, dmConv.ID, "telegram", time.Now().Add(-2*time.Minute))
	seedUserDMMessage(t, s, project, agent, user, dmConv.ID, "web", time.Now().Add(-time.Minute))
	assert.Equal(t, "web", replyChannel(t, srv, s, project.ID, agent.ID, dmConv.ID, "dm reply"))
}

// A telegram message in another conversation must not influence this DM.
func TestDMReplyChannel_OtherConversationIgnored(t *testing.T) {
	srv, s, _, project, agent, user, dmConv := dmAffinitySetup(t)
	otherKey, err := messages.DMConversationKey("agent", api.NewUUID(), "user", user.ID)
	require.NoError(t, err)
	other := &store.Conversation{ID: api.NewUUID(), ProjectID: &project.ID, Kind: "direct", Surface: "native", ExternalRef: otherKey, DriftState: "active"}
	require.NoError(t, s.CreateConversation(context.Background(), other))
	seedUserDMMessage(t, s, project, agent, user, other.ID, "telegram", time.Now().Add(-time.Minute))
	assert.Equal(t, "web", replyChannel(t, srv, s, project.ID, agent.ID, dmConv.ID, "dm reply"))
}

// DEF-168 scenario: a stale affinity row says telegram but the DM's last user
// message is web; the affinity row must not be consulted.
func TestDMReplyChannel_AffinityRowIgnored(t *testing.T) {
	srv, s, wcs, project, agent, user, dmConv := dmAffinitySetup(t)
	require.NoError(t, wcs.RecordChannel(context.Background(), user.ID, project.ID, agent.ID, "telegram", time.Now()))
	seedUserDMMessage(t, s, project, agent, user, dmConv.ID, "web", time.Now().Add(-time.Minute))
	assert.Equal(t, "web", replyChannel(t, srv, s, project.ID, agent.ID, dmConv.ID, "dm reply"))
}

func TestDMReplyChannel_GroupConversationUnaffected(t *testing.T) {
	srv, s, _, project, agent, user, dmConv := dmAffinitySetup(t)
	ctx := context.Background()
	seedUserDMMessage(t, s, project, agent, user, dmConv.ID, "telegram", time.Now().Add(-time.Minute))

	group := &store.Conversation{ID: api.NewUUID(), ProjectID: &project.ID, Kind: "group", Surface: "native", DriftState: "active"}
	require.NoError(t, s.CreateConversation(ctx, group))
	require.NoError(t, s.EnsureParticipant(ctx, &store.ConversationParticipant{
		ConversationID: group.ID, PrincipalKind: "agent", PrincipalID: agent.ID, Role: "member",
	}))
	got := replyChannel(t, srv, s, project.ID, agent.ID, group.ID, "group reply")
	assert.Equal(t, "web", got, "telegram channel must not apply to group conversations")
}

// A DM reply on a non-web channel must still reach the web DM stream.
func TestPublishUserMessage_DMFansOutForNonWebChannel(t *testing.T) {
	userID := "11111111-0000-4000-8000-000000000001"
	agentID := "22222222-0000-4000-8000-000000000002"
	dmKey := "dm:agent:" + agentID + ":user:" + userID
	pub := NewChannelEventPublisher()
	defer pub.Close()
	pub.SetConversationResolver(func(context.Context, string) (string, string) { return "direct", dmKey })
	ch, unsub := pub.Subscribe("user." + userID + ".chat.dm")
	defer unsub()

	pub.PublishUserMessage(context.Background(), &store.Message{
		ID: "m1", ProjectID: "p1", Sender: "agent:coder", SenderID: agentID,
		Recipient: "user:alice", RecipientID: userID, AgentID: agentID, Msg: "hi",
		Channel: "telegram", ConversationID: "conv-dm", CreatedAt: time.Now(),
	}, nil, nil)
	receiveEventWithin(t, ch, "user.<id>.chat.dm")
}
