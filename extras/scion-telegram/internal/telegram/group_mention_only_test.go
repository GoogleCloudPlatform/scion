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
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// groupModeBroker returns a broker with a group (-200) linked to proj-1 with
// default agent "coder", a linked user (Telegram ID 456) and a recorder of
// the topics delivered to agents.
func groupModeBroker(t *testing.T) (*TelegramBrokerV2, func() []string) {
	t.Helper()
	tgSrv := newFakeTGServerV2(t)
	hub := newFakeHubClient()
	hub.agents["proj-1"] = []AgentInfo{{Slug: "coder"}, {Slug: "reviewer"}}
	b := newTestBrokerV2WithHub(t, tgSrv, hub)
	ctx := context.Background()
	linkTestUser(t, b.store, 456, "alice@example.com")
	require.NoError(t, b.store.SaveGroupLink(ctx, &GroupLink{
		ChatID: -200, ProjectID: "proj-1", DefaultAgent: "coder",
		LinkedAt: time.Now().UTC(), Active: true,
	}))
	require.NoError(t, b.store.SaveProjectAgents(ctx, &ProjectAgents{
		User: "user:alice@example.com", ProjectID: "proj-1",
		Agents:      []AgentInfo{{Slug: "coder"}, {Slug: "reviewer"}},
		RefreshedAt: time.Now(),
	}))
	var mu sync.Mutex
	var topics []string
	b.InboundHandler = func(topic string, _ *messages.StructuredMessage) {
		mu.Lock()
		defer mu.Unlock()
		topics = append(topics, topic)
	}
	return b, func() []string {
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), topics...)
	}
}

func groupMsg(text string) *TGMessage {
	return &TGMessage{
		MessageID: 42,
		From:      &TGUser{ID: 456, Username: "alice"},
		Chat:      TGChat{ID: -200, Type: "group"},
		Date:      time.Now().Unix(),
		Text:      text,
	}
}

func TestV2_GroupMentionOnly_DefaultOffRoutesPlainText(t *testing.T) {
	b, delivered := groupModeBroker(t)
	b.handleGroupMessage(b.gen, groupMsg("just chatting"))
	assert.Equal(t, []string{"scion.project.proj-1.agent.coder.messages"}, delivered())
}

func TestV2_GroupMentionOnly_IgnoresPlainTextSilently(t *testing.T) {
	t.Setenv("SCION_TELEGRAM_GROUP_MENTION_ONLY", "true")
	b, delivered := groupModeBroker(t)
	b.handleGroupMessage(b.gen, groupMsg("just chatting"))
	assert.Empty(t, delivered())
}

func TestV2_GroupMentionOnly_IgnoresAttachmentWithoutMention(t *testing.T) {
	t.Setenv("SCION_TELEGRAM_GROUP_MENTION_ONLY", "true")
	b, delivered := groupModeBroker(t)
	m := groupMsg("")
	m.Document = &TGDocument{FileID: "f1", FileName: "a.txt"}
	b.handleGroupMessage(b.gen, m)
	assert.Empty(t, delivered())
}

func TestV2_GroupMentionOnly_AgentMentionDelivered(t *testing.T) {
	t.Setenv("SCION_TELEGRAM_GROUP_MENTION_ONLY", "true")
	b, delivered := groupModeBroker(t)
	b.handleGroupMessage(b.gen, groupMsg("@reviewer please look"))
	assert.Equal(t, []string{"scion.project.proj-1.agent.reviewer.messages"}, delivered())
}

func TestV2_GroupMentionOnly_BotMentionDelivered(t *testing.T) {
	t.Setenv("SCION_TELEGRAM_GROUP_MENTION_ONLY", "true")
	b, delivered := groupModeBroker(t)
	m := groupMsg("@" + b.botInfo.Username + " help")
	m.Entities = []MessageEntity{{Type: "mention", Offset: 0, Length: len(b.botInfo.Username) + 1}}
	b.handleGroupMessage(b.gen, m)
	assert.Equal(t, []string{"scion.project.proj-1.agent.coder.messages"}, delivered())
}

func TestV2_GroupMentionOnly_ReplyToBotDelivered(t *testing.T) {
	t.Setenv("SCION_TELEGRAM_GROUP_MENTION_ONLY", "true")
	b, delivered := groupModeBroker(t)
	m := groupMsg("and then?")
	m.ReplyToMessage = &TGMessage{
		MessageID: 41,
		From:      &TGUser{ID: b.botInfo.ID, IsBot: true},
		Text:      "🤖 reviewer done",
	}
	b.handleGroupMessage(b.gen, m)
	assert.Equal(t, []string{"scion.project.proj-1.agent.reviewer.messages"}, delivered())
}

// A mid-sentence @agent is a body mention, not an address: with a default
// agent configured it must not bring the default agent back.
func TestV2_GroupMentionOnly_BodyMentionDoesNotRestoreDefault(t *testing.T) {
	t.Setenv(envGroupMentionOnly, "true")
	b, delivered := groupModeBroker(t)
	b.handleGroupMessage(b.gen, groupMsg("what does @reviewer think?"))
	for _, topic := range delivered() {
		assert.NotEqual(t, "scion.project.proj-1.agent.coder.messages", topic, "the unmentioned default agent got the message")
	}
}

// A sender whose link needs re-registering gets no reply to unaddressed
// group text in mention-only mode: that text reaches no agent anyway.
func TestV2_GroupMentionOnly_StaleLinkPlainTextNoReply(t *testing.T) {
	t.Setenv(envGroupMentionOnly, "true")
	tgSrv := newFakeTGServerV2(t)
	hub := newFakeHubClient()
	b := newTestBrokerV2WithHub(t, tgSrv, hub)
	ctx := context.Background()
	require.NoError(t, b.store.SaveUserMapping(ctx, &TelegramUserMapping{TelegramUserID: "456", ScionUserID: "scion-456", LinkedAt: time.Now().UTC()}))
	require.NoError(t, b.store.SaveGroupLink(ctx, &GroupLink{
		ChatID: -200, ProjectID: "proj-1", DefaultAgent: "coder", LinkedAt: time.Now().UTC(), Active: true,
	}))
	b.handleGroupMessage(b.gen, groupMsg("just chatting"))
	assert.Empty(t, tgSrv.getSentMessages())
}

func TestV2_Configure_RoutingSettings(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	t.Setenv(envGroupMentionOnly, "false")
	t.Setenv(envDMOwnAgentsOnly, "true")
	b := NewV2(slog.Default())
	t.Cleanup(func() { b.Close() })
	require.NoError(t, b.Configure(routingTestConfig(t, tgSrv, map[string]string{configKeyGroupMentionOnly: "true"})))
	assert.True(t, b.gen.groupMentionOnly, "the config key wins over the environment")
	assert.True(t, b.gen.dmOwnAgentsOnly, "the environment is the fallback")

	for _, tc := range []struct{ key, env, value string }{
		{configKeyGroupMentionOnly, "", "ture"},
		{"", envDMOwnAgentsOnly, "yes"},
	} {
		bad := NewV2(slog.Default())
		t.Cleanup(func() { bad.Close() })
		extra := map[string]string{}
		if tc.key != "" {
			extra[tc.key] = tc.value
		} else {
			t.Setenv(tc.env, tc.value)
		}
		err := bad.Configure(routingTestConfig(t, tgSrv, extra))
		require.Error(t, err, tc)
		assert.Contains(t, err.Error(), tc.value)
	}
}

func routingTestConfig(t *testing.T, tgSrv *fakeTGServerV2, extra map[string]string) map[string]string {
	t.Helper()
	cfg := map[string]string{
		"bot_token": "test-token", "api_base_url": tgSrv.srv.URL, "hub_url": "http://hub.test",
		"broker_id": "broker-test", "db_path": filepath.Join(t.TempDir(), "test.db"),
	}
	for k, v := range extra {
		cfg[k] = v
	}
	return cfg
}
