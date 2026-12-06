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

package telegram

import (
	"context"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type dmDelivery struct {
	topic string
	msg   *messages.StructuredMessage
}

// dmTestBroker returns a broker with a linked user (Telegram ID 456) who can
// read project proj-1 (slug alpha), which has an agent "coder", and a
// recorder for what the broker delivers to the Hub.
func dmTestBroker(t *testing.T) (*TelegramBrokerV2, *fakeTGServerV2, *fakeHubClient, func() []dmDelivery) {
	t.Helper()
	dmLastTarget.Delete("456")
	b, tgSrv, hub, principal := newDMScopeBroker(t)
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-1", Slug: "coder"}}

	var mu sync.Mutex
	var got []dmDelivery
	b.InboundHandler = func(topic string, msg *messages.StructuredMessage) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, dmDelivery{topic, msg})
	}
	return b, tgSrv, hub, func() []dmDelivery {
		mu.Lock()
		defer mu.Unlock()
		return append([]dmDelivery(nil), got...)
	}
}

func dmText(text string) *TGMessage {
	return &TGMessage{
		MessageID: 10,
		From:      &TGUser{ID: 456, Username: "alice"},
		Chat:      TGChat{ID: 456, Type: "private"},
		Text:      text,
	}
}

func TestV2_DirectMessage_AddressedAgentIsDelivered(t *testing.T) {
	b, tgSrv, _, delivered := dmTestBroker(t)

	b.handleIncomingMessageV2(b.gen, dmText("@coder please look at this"))

	got := delivered()
	require.Len(t, got, 1)
	assert.Equal(t, "scion.project.proj-1.agent.coder.messages", got[0].topic)
	assert.Equal(t, "please look at this", got[0].msg.Msg)
	assert.Equal(t, "agent:coder", got[0].msg.Recipient)
	assert.Empty(t, tgSrv.getSentMessages(), "no reply on success")
}

func TestV2_DirectMessage_FollowUpGoesToLastAgent(t *testing.T) {
	b, _, _, delivered := dmTestBroker(t)

	b.handleIncomingMessageV2(b.gen, dmText("@alpha/coder first"))
	b.handleIncomingMessageV2(b.gen, dmText("and a follow-up"))

	got := delivered()
	require.Len(t, got, 2)
	assert.Equal(t, "and a follow-up", got[1].msg.Msg)
	assert.Equal(t, got[0].topic, got[1].topic)
}

func TestV2_DirectMessage_NoTargetGetsHelp(t *testing.T) {
	b, tgSrv, _, delivered := dmTestBroker(t)

	b.handleIncomingMessageV2(b.gen, dmText("hello?"))

	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "@agent")
}

func TestV2_DirectMessage_UnknownAgent(t *testing.T) {
	b, tgSrv, _, delivered := dmTestBroker(t)

	b.handleIncomingMessageV2(b.gen, dmText("@ghost hi"))

	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "No agent named ghost")
}

func TestV2_DirectMessage_AmbiguousAgentNeedsProject(t *testing.T) {
	b, tgSrv, hub, delivered := dmTestBroker(t)
	principal := "user:alice@example.com"
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}, {ID: "proj-2", Slug: "beta"}}}
	hub.agents["proj-2"] = []AgentInfo{{ID: "a-2", Slug: "coder"}}

	b.handleIncomingMessageV2(b.gen, dmText("@coder hi"))
	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "@project/coder")

	b.handleIncomingMessageV2(b.gen, dmText("@beta/coder hi"))
	assert.Len(t, delivered(), 1)
}

func TestV2_DirectMessage_UnlinkedSenderGetsRegisterHint(t *testing.T) {
	b, tgSrv, _, delivered := dmTestBroker(t)
	m := dmText("@coder hi")
	m.From = &TGUser{ID: 999}
	m.Chat = TGChat{ID: 999, Type: "private"}

	b.handleIncomingMessageV2(b.gen, m)

	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "/register")
}

func TestV2_Publish_AgentMessageToRememberedDMTarget(t *testing.T) {
	b, tgSrv, _, delivered := dmTestBroker(t)
	_ = delivered
	saveTestGroupLink(t, b.store, -200, "proj-1", "alpha", "")

	require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", agentReplyFor("user:alice@example.com")))

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, int64(456), sent[0].ChatID)
	got, ok := dmLastTarget.Load("456")
	require.True(t, ok, "a reply in the DM is routed to the agent that wrote last")
	assert.Equal(t, dmTarget{"proj-1", "coder"}, got)
}
