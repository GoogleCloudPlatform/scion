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
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	hub.agents["proj-2"] = []AgentInfo{{ID: "a-2", Slug: "coder", CreatedBy: "scion-456"}}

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
	got, ok := b.dmLastTarget.Load("456")
	require.True(t, ok, "a reply in the DM is routed to the agent that wrote last")
	assert.Equal(t, dmTarget{"proj-1", "coder"}, got)
}

func TestV2_DirectMessage_UnknownCommandIsNotRoutedToLastAgent(t *testing.T) {
	b, tgSrv, _, delivered := dmTestBroker(t)
	b.rememberDMTarget("456", "proj-1", "coder")

	b.handleIncomingMessageV2(b.gen, dmText("/frobnicate now"))

	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "Unknown command")
	assert.NotContains(t, sent[0].Text, "/new")
}

func TestV2_DirectMessage_LinkChangeForgetsLastTarget(t *testing.T) {
	b, _, _, _ := dmTestBroker(t)
	b.rememberDMTarget("456", "proj-1", "coder")
	b.rememberDMTarget("789", "proj-1", "coder")

	b.gen.registration.onLinkChange("456")

	_, ok := b.dmLastTarget.Load("456")
	assert.False(t, ok, "re-link or unregister drops the remembered target")
	_, ok = b.dmLastTarget.Load("789")
	assert.True(t, ok, "other users keep theirs")
}

func TestV2_DirectMessage_LastTargetIsPerBroker(t *testing.T) {
	b1, _, _, _ := dmTestBroker(t)
	b2, _, _, _ := dmTestBroker(t)
	b1.rememberDMTarget("456", "proj-1", "coder")

	_, ok := b2.dmLastTarget.Load("456")
	assert.False(t, ok)
}

func TestV2_DirectMessage_ConfigureForgetsLastTarget(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := NewV2(slog.Default())
	defer b.Close()
	cfg := map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tgSrv.srv.URL,
		"hub_url":      "http://hub.test",
		"broker_id":    "broker-test",
		"db_path":      filepath.Join(t.TempDir(), "test.db"),
	}
	require.NoError(t, b.Configure(cfg))
	b.rememberDMTarget("456", "proj-1", "coder")

	require.NoError(t, b.Configure(cfg))

	_, ok := b.dmLastTarget.Load("456")
	assert.False(t, ok)
}

func TestV2_FindAgentProject_NilHubClient(t *testing.T) {
	b, _, _, _ := dmTestBroker(t)
	_, _, err := b.findAgentProject(context.Background(), nil, "user:alice@example.com", "", "coder")
	assert.ErrorIs(t, err, errHubNotConfigured)
}

func TestV2_FindAgentProject_SkipsForbiddenProjectOnlyWithoutProjectRef(t *testing.T) {
	b, _, hub, _ := dmTestBroker(t)
	principal := "user:alice@example.com"
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-0", Slug: "zero"}, {ID: "proj-1", Slug: "alpha"}}}
	hub.listAgentsErrByProject = map[string]error{"proj-0": &HubError{Op: "list agents", StatusCode: http.StatusForbidden, Code: "forbidden"}}
	ctx := context.Background()

	id, _, err := b.findAgentProject(ctx, hub, principal, "", "coder")
	require.NoError(t, err)
	assert.Equal(t, "proj-1", id)

	_, _, err = b.findAgentProject(ctx, hub, principal, "zero", "coder")
	assert.Error(t, err, "an explicit project that refuses is an error")

	hub.listAgentsErrByProject["proj-0"] = &HubError{Op: "list agents", StatusCode: http.StatusForbidden, Code: "forbidden", Message: "on-behalf-of principal is gone"}
	_, _, err = b.findAgentProject(ctx, hub, principal, "", "coder")
	assert.Error(t, err, "a stale link is an error")

	hub.listAgentsErrByProject["proj-0"] = &HubError{Op: "list agents", StatusCode: http.StatusInternalServerError, Code: "internal_error"}
	_, _, err = b.findAgentProject(ctx, hub, principal, "", "coder")
	assert.Error(t, err, "other failures are errors")
}

func TestV2_Publish_FailedDMSendDoesNotRememberTarget(t *testing.T) {
	b, tgSrv, _, _ := dmTestBroker(t)
	tgSrv.mu.Lock()
	tgSrv.failSendMessage = true
	tgSrv.mu.Unlock()

	_ = b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", agentReplyFor("user:alice@example.com"))

	_, ok := b.dmLastTarget.Load("456")
	assert.False(t, ok)
}

func TestV2_Publish_DeniedRecipientDoesNotRememberTarget(t *testing.T) {
	b, _, hub, _ := dmTestBroker(t)
	principal := "user:alice@example.com"
	hub.userProjects = map[string][]ProjectOption{principal: {}}

	require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", agentReplyFor("user:alice@example.com")))

	_, ok := b.dmLastTarget.Load("456")
	assert.False(t, ok)
}

func TestV2_DirectMessage_FailedDeliveryDoesNotRememberTarget(t *testing.T) {
	b, tgSrv, _, _ := dmTestBroker(t)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hubSrv.Close()
	b.mu.Lock()
	b.InboundHandler = nil
	b.hubURL = hubSrv.URL
	b.httpClient = hubSrv.Client()
	b.mu.Unlock()

	b.handleIncomingMessageV2(b.gen, dmText("@coder hi"))

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "not delivered")
	_, ok := b.dmLastTarget.Load("456")
	assert.False(t, ok)
	cc, err := b.store.GetConversationContext(context.Background(), "456", "proj-1", "coder")
	require.NoError(t, err)
	assert.Nil(t, cc)
}

func TestV2_DirectMessage_AgentNameParsing(t *testing.T) {
	for name, tc := range map[string]struct {
		text     string
		wantMsg  string
		wantHelp bool
	}{
		"newline separator": {"@coder\nplease", "please", false},
		"colon":             {"@coder: hi", "hi", false},
		"comma":             {"@coder, hi", "hi", false},
		"tab":               {"@coder\thi", "hi", false},
		"empty project":     {"@/coder hi", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			b, tgSrv, _, delivered := dmTestBroker(t)
			b.handleIncomingMessageV2(b.gen, dmText(tc.text))
			if tc.wantHelp {
				assert.Empty(t, delivered())
				sent := tgSrv.getSentMessages()
				require.Len(t, sent, 1)
				assert.Contains(t, sent[0].Text, "@agent")
				return
			}
			got := delivered()
			require.Len(t, got, 1)
			assert.Equal(t, tc.wantMsg, got[0].msg.Msg)
		})
	}
}

func TestV2_DirectMessage_ForeignAgentIsRefused(t *testing.T) {
	t.Setenv(envDMOwnAgentsOnly, "true")
	b, tgSrv, hub, delivered := dmTestBroker(t)
	hub.agents["proj-1"] = append(hub.agents["proj-1"], AgentInfo{ID: "a-9", Slug: "bobs", CreatedBy: "scion-777"})

	b.handleIncomingMessageV2(b.gen, dmText("@bobs hi"))

	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "not created by you")
}

func TestV2_DirectMessage_FollowUpToForeignAgentIsRefused(t *testing.T) {
	t.Setenv(envDMOwnAgentsOnly, "true")
	b, tgSrv, hub, delivered := dmTestBroker(t)
	// The user's remembered target is now an agent owned by someone else.
	b.rememberDMTarget("456", "proj-1", "bobs")
	hub.agents["proj-1"] = append(hub.agents["proj-1"], AgentInfo{ID: "a-9", Slug: "bobs", CreatedBy: "scion-777"})

	b.handleIncomingMessageV2(b.gen, dmText("follow up"))

	assert.Empty(t, delivered())
	require.Len(t, tgSrv.getSentMessages(), 1)
}

func TestV2_DirectMessage_AgentWithoutCreatorIsRefused(t *testing.T) {
	t.Setenv(envDMOwnAgentsOnly, "true")
	b, _, hub, delivered := dmTestBroker(t)
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-1", Slug: "coder"}}

	b.handleIncomingMessageV2(b.gen, dmText("@coder hi"))

	assert.Empty(t, delivered(), "unknown ownership fails closed")
}

// After an ownership transfer the former creator is no longer the owner.
func TestV2_DirectMessage_FormerCreatorIsRefused(t *testing.T) {
	t.Setenv(envDMOwnAgentsOnly, "true")
	b, _, hub, delivered := dmTestBroker(t)
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-1", Slug: "coder", CreatedBy: "scion-456", OwnerID: "scion-777"}}

	b.handleIncomingMessageV2(b.gen, dmText("@coder hi"))

	assert.Empty(t, delivered())
}

func TestAgentOwnedBy_NoHubClient(t *testing.T) {
	b := NewV2(slog.Default())
	sender := &senderLink{mapping: &TelegramUserMapping{ScionUserID: "scion-456"}, principal: "user:alice@example.com"}
	owned, err := b.agentOwnedBy(context.Background(), nil, sender, "proj-1", "coder")
	assert.False(t, owned)
	assert.ErrorIs(t, err, errHubNotConfigured)
}

func TestV2_DirectMessage_OwnerIDAlsoCounts(t *testing.T) {
	t.Setenv(envDMOwnAgentsOnly, "true")
	b, _, hub, delivered := dmTestBroker(t)
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-1", Slug: "coder", OwnerID: "scion-456"}}

	b.handleIncomingMessageV2(b.gen, dmText("@coder hi"))

	assert.Len(t, delivered(), 1)
}

func TestV2_DirectMessage_ForeignAgentAllowedByDefault(t *testing.T) {
	b, _, hub, delivered := dmTestBroker(t)
	hub.agents["proj-1"] = append(hub.agents["proj-1"], AgentInfo{ID: "a-9", Slug: "bobs", CreatedBy: "scion-777"})

	b.handleIncomingMessageV2(b.gen, dmText("@bobs hi"))

	assert.Len(t, delivered(), 1)
}
