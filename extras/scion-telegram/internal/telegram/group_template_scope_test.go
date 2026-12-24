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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	coderTopicG    = "scion.project.proj-1.agent.coder.messages"
	reviewerTopicG = "scion.project.proj-1.agent.reviewer.messages"
)

// Review item 1: body mentions, the default restore and attachments.

func TestGroupTemplate_BodyMentionOfPersonalAgentIsNotDelivered(t *testing.T) {
	b, delivered, tgSrv := groupTemplateBroker(t, "alpha="+grpTpl, mixedAgents)
	b.handleGroupMessage(b.gen, groupMsg("@reviewer please ask @coder about the plan"))
	assert.Equal(t, []string{reviewerTopicG}, delivered(), "the body-mentioned personal agent gets no mention message")
	assert.Empty(t, tgSrv.getSentMessages())
}

func TestGroupTemplate_BodyMentionOnlyDoesNotRestoreAPersonalDefault(t *testing.T) {
	// Not mention-only: the default (personal coder) would be restored after the body-mention filter emptied the targets.
	b, delivered, _ := groupTemplateBroker(t, "alpha="+grpTpl, mixedAgents)
	t.Setenv("SCION_TELEGRAM_GROUP_MENTION_ONLY", "false")
	b.handleGroupMessage(b.gen, groupMsg("what does @reviewer think about it"))
	assert.Equal(t, []string{reviewerTopicG}, delivered(), "only the mention notification of the group agent; never the personal default")
}

func TestGroupTemplate_BodyMentionOfPersonalAgentAloneGetsHintNotDelivery(t *testing.T) {
	b, delivered, tgSrv := groupTemplateBroker(t, "alpha="+grpTpl, mixedAgents)
	t.Setenv("SCION_TELEGRAM_GROUP_MENTION_ONLY", "false")
	b.handleGroupMessage(b.gen, groupMsg("what does @coder think about it"))
	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, groupTemplateHint, sent[0].Text)
}

func TestGroupTemplate_AttachmentToPersonalAgentIsRefused(t *testing.T) {
	b, delivered, tgSrv := groupTemplateBroker(t, "alpha="+grpTpl, mixedAgents)
	m := replyToBot(b, "🤖 coder done")
	m.Text = ""
	m.Document = &TGDocument{FileID: "f1", FileName: "a.txt"}
	b.handleGroupMessage(b.gen, m)
	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, groupTemplateHint, sent[0].Text)
}

func TestGroupTemplate_RestrictGroupRecipients(t *testing.T) {
	b, _, _ := groupTemplateBroker(t, "alpha="+grpTpl, mixedAgents)
	hub := b.gen.hubClient
	classified := ClassifiedMentions{
		StartMentions: []Mention{{Kind: "agent", Name: "coder"}},
		BodyMentions:  []Mention{{Kind: "agent", Name: "coder"}, {Kind: "agent", Name: "reviewer"}, {Kind: "user", Name: "bob"}},
	}
	targets, c, dropped, onlyUnknown := b.restrictGroupRecipients(context.Background(), hub, b.gen.groupTemplates, "proj-1", "alpha", "user:alice@example.com", []string{"coder", "reviewer"}, classified)
	assert.True(t, dropped)
	assert.False(t, onlyUnknown)
	assert.Equal(t, []string{"reviewer"}, targets)
	assert.Empty(t, c.StartMentions)
	assert.Equal(t, []Mention{{Kind: "agent", Name: "reviewer"}, {Kind: "user", Name: "bob"}}, c.BodyMentions)
	// the attachment recipients are built from the restricted set
	assert.Equal(t, []string{"reviewer"}, inboundRecipients(targets, c, false))

	// a project without an entry: nothing changes
	targets, c, dropped, _ = b.restrictGroupRecipients(context.Background(), hub, testGroupTemplates(t, "beta="+grpTpl), "proj-1", "alpha", "user:alice@example.com", []string{"coder", "reviewer"}, classified)
	assert.False(t, dropped)
	assert.Equal(t, []string{"coder", "reviewer"}, targets)
	assert.Len(t, c.BodyMentions, 3)
}

// Review item 2 and 4: commands in a group of a project with a group template.

func kbText(kb *InlineKeyboardMarkup) string {
	out := ""
	if kb == nil {
		return out
	}
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			out += b.Text + "|" + b.CallbackData + ";"
		}
	}
	return out
}

func groupAgents() []AgentInfo {
	return []AgentInfo{
		{ID: "a-1", Slug: "coder", Template: perTpl, Phase: "running"},
		{ID: "a-2", Slug: "reviewer", Template: grpTpl, Phase: "running"},
		{ID: "a-3", Slug: "legacy", Phase: "running"}, // no template reported: fail closed
	}
}

func groupCmd(text string) *TGMessage {
	return &TGMessage{Text: text, MessageID: 5, Chat: TGChat{ID: -200, Type: "group"}, From: &TGUser{ID: 456}}
}

func TestGroupTemplate_DefaultOffersOnlyGroupAgents(t *testing.T) {
	h, tgSrv, hub := newGroupHandler(t)
	h.groupTemplates = testGroupTemplates(t, "alpha="+grpTpl)
	hub.agents["proj-1"] = groupAgents()
	h.HandleCommand(groupCmd("/default"))
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	kb := kbText(sent[0].ReplyMarkup)
	assert.Contains(t, kb, "reviewer")
	assert.NotContains(t, kb, "coder")
	assert.NotContains(t, kb, "legacy")
}

func TestGroupTemplate_DefaultWithoutEntryOffersAll(t *testing.T) {
	h, tgSrv, hub := newGroupHandler(t)
	h.groupTemplates = testGroupTemplates(t, "beta="+grpTpl)
	hub.agents["proj-1"] = groupAgents()
	h.HandleCommand(groupCmd("/default"))
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	kb := kbText(sent[0].ReplyMarkup)
	assert.Contains(t, kb, "reviewer")
	assert.Contains(t, kb, "coder")
}

func TestGroupTemplate_AgentsListsOnlyGroupAgents(t *testing.T) {
	h, tgSrv, hub := newGroupHandler(t)
	h.groupTemplates = testGroupTemplates(t, "alpha="+grpTpl)
	hub.agents["proj-1"] = groupAgents()
	h.HandleCommand(groupCmd("/agents"))
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "reviewer")
	assert.NotContains(t, sent[0].Text, "coder")
}

func TestGroupTemplate_TerminalOnlyGroupAgents(t *testing.T) {
	h, tgSrv, hub := newGroupHandler(t)
	h.groupTemplates = testGroupTemplates(t, "alpha="+grpTpl)
	hub.agents["proj-1"] = groupAgents()
	h.HandleCommand(groupCmd("/terminal coder"))
	h.HandleCommand(groupCmd("/terminal reviewer"))
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 2)
	assert.Contains(t, sent[0].Text, "not found")
	assert.Contains(t, sent[1].Text, "/agents/a-2/terminal")
}

func TestGroupTemplate_RestartOnlyGroupAgents(t *testing.T) {
	h, tgSrv, hub, _ := newRestartingHandler(t)
	h.groupTemplates = testGroupTemplates(t, "alpha="+grpTpl)
	require.NoError(t, h.store.SaveGroupLink(context.Background(), &GroupLink{ChatID: -200, ProjectID: "proj-1", ProjectSlug: "alpha", LinkedAt: time.Now().UTC(), Active: true}))
	hub.agents["proj-1"] = groupAgents()

	h.HandleCommand(groupCmd("/restart coder"))
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, hub.restarted, "a personal agent is not restarted from the group")
	require.NotEmpty(t, tgSrv.getSentMessages())
	assert.Contains(t, tgSrv.getSentMessages()[0].Text, "No agent coder")

	h.HandleCommand(groupCmd("/restart reviewer"))
	select {
	case r := <-hub.restarted:
		assert.Equal(t, "a-2", r[1])
	case <-time.After(5 * time.Second):
		t.Fatal("group agent was not restarted")
	}

	// a DM is not affected
	h.HandleCommand(&TGMessage{Text: "/restart alpha coder", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	select {
	case r := <-hub.restarted:
		assert.Equal(t, "a-1", r[1])
	case <-time.After(5 * time.Second):
		t.Fatal("DM restart of a personal agent was refused")
	}
}

func dflt(slug string) *CallbackQuery {
	return &CallbackQuery{ID: "cb-1", From: &TGUser{ID: 456}, Message: &TGMessage{MessageID: 7, Chat: TGChat{ID: -200, Type: "group"}}, Data: "dflt:" + slug}
}

func TestGroupTemplate_DefaultCallbackAcceptsOnlyGroupAgents(t *testing.T) {
	h, _, hub, store := newTestCallbackHandler(t)
	h.groupTemplates = testGroupTemplates(t, "alpha="+grpTpl)
	linkTestUser(t, store, 456, "alice@example.com")
	hub.agents["proj-1"] = groupAgents()
	ctx := context.Background()
	require.NoError(t, store.SaveGroupLink(ctx, &GroupLink{ChatID: -200, ProjectID: "proj-1", ProjectSlug: "alpha", LinkedAt: time.Now().UTC(), Active: true}))

	_, err := h.HandleCallback(ctx, dflt("coder"))
	require.NoError(t, err)
	_, err = h.HandleCallback(ctx, dflt("legacy"))
	require.NoError(t, err)
	l, _ := store.GetGroupLink(ctx, -200)
	assert.Equal(t, "", l.DefaultAgent)

	_, err = h.HandleCallback(ctx, dflt("reviewer"))
	require.NoError(t, err)
	l, _ = store.GetGroupLink(ctx, -200)
	assert.Equal(t, "reviewer", l.DefaultAgent)

	_, err = h.HandleCallback(ctx, dflt("__none__"))
	require.NoError(t, err)
	l, _ = store.GetGroupLink(ctx, -200)
	assert.Equal(t, "", l.DefaultAgent)
}

func TestGroupTemplate_SetupOffersAndAcceptsOnlyGroupAgents(t *testing.T) {
	h, tgSrv, hub, store := newTestCallbackHandler(t)
	h.groupTemplates = testGroupTemplates(t, "p1="+grpTpl)
	linkTestUser(t, store, 42, "alice@example.com")
	hub.agents["p1"] = groupAgents()
	ctx := context.Background()

	_, err := h.HandleCallback(ctx, setupCallback("setup:proj:p1", 42))
	require.NoError(t, err)
	edited := tgSrv.getEditedTexts()
	require.Len(t, edited, 1)
	all := kbText(edited[0].ReplyMarkup)
	assert.Contains(t, all, "reviewer")
	assert.NotContains(t, all, "coder")
	assert.NotContains(t, all, "legacy")

	_, err = h.HandleCallback(ctx, setupCallback("setup:dflt:coder", 42))
	require.NoError(t, err)
	l, _ := store.GetGroupLink(ctx, -100)
	assert.Nil(t, l, "a personal agent cannot become the default in setup")
}

// Review item 3: outbound paths into groups.

func outboundBroker(t *testing.T, env string) (*TelegramBrokerV2, *fakeTGServerV2) {
	t.Helper()
	t.Setenv(groupTemplatesEnv, env)
	tgSrv := newFakeTGServerV2(t)
	hub := newFakeHubClient()
	hub.agents["proj-1"] = mixedAgents
	b := newTestBrokerV2WithHub(t, tgSrv, hub)
	ctx := context.Background()
	linkTestUser(t, b.store, 456, "alice@example.com")
	require.NoError(t, b.store.SaveGroupLink(ctx, &GroupLink{
		ChatID: -200, ProjectID: "proj-1", ProjectSlug: "alpha", LinkedBy: "456", NotifyInGroup: true, LinkedAt: time.Now().UTC(), Active: true,
	}))
	return b, tgSrv
}

func TestGroupTemplate_BroadcastToTheGroupOnlyFromGroupAgents(t *testing.T) {
	for _, tc := range []struct {
		name, env, topic string
		want             int
	}{
		{"personal agent: not broadcast", "alpha=" + grpTpl, coderTopicG, 0},
		{"group agent: broadcast", "alpha=" + grpTpl, reviewerTopicG, 1},
		{"unknown agent: fail closed", "alpha=" + grpTpl, "scion.project.proj-1.agent.ghost.messages", 0},
		{"no agent in the topic: fail closed", "alpha=" + grpTpl, "scion.project.proj-1.broadcast", 0},
		{"project without entry: as before", "beta=" + grpTpl, coderTopicG, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, tgSrv := outboundBroker(t, tc.env)
			require.NoError(t, b.Publish(context.Background(), tc.topic, messages.NewInstruction("agent:x", "broadcast", "hello all")))
			assert.Len(t, tgSrv.getSentMessages(), tc.want)
		})
	}
}

func TestGroupTemplate_NotifyInGroupOnlyForGroupAgents(t *testing.T) {
	for _, typ := range []string{messages.TypeStateChange, messages.TypeSystem} {
		for _, tc := range []struct {
			topic string
			want  int
		}{{coderTopicG, 0}, {reviewerTopicG, 1}} {
			t.Run(typ+" "+tc.topic, func(t *testing.T) {
				b, tgSrv := outboundBroker(t, "alpha="+grpTpl)
				msg := &messages.StructuredMessage{Version: messages.Version, Sender: "agent:x", Recipient: "user:alice@example.com", Msg: "done", Type: typ, Status: "completed"}
				require.NoError(t, b.Publish(context.Background(), tc.topic, msg))
				n := 0
				for _, m := range tgSrv.getSentMessages() {
					if m.ChatID == -200 {
						n++
					}
				}
				assert.Equal(t, tc.want, n)
			})
		}
	}
}

func TestGroupTemplate_InputNeededNotInGroupForPersonalAgent(t *testing.T) {
	for _, tc := range []struct {
		topic string
		want  int
	}{{coderTopicG, 0}, {reviewerTopicG, 1}} {
		t.Run(tc.topic, func(t *testing.T) {
			b, tgSrv := outboundBroker(t, "alpha="+grpTpl)
			msg := &messages.StructuredMessage{Version: messages.Version, Sender: "agent:x", Recipient: "user:alice@example.com", Msg: "continue?", Type: messages.TypeInputNeeded, Status: "waiting"}
			require.NoError(t, b.Publish(context.Background(), tc.topic, msg))
			n := 0
			for _, m := range tgSrv.getSentMessages() {
				if m.ChatID == -200 {
					n++
				}
			}
			assert.Equal(t, tc.want, n)
		})
	}
}

func TestGroupTemplate_AskCallbackFromGroupDeliveredOnlyToGroupAgents(t *testing.T) {
	for _, tc := range []struct {
		slug string
		want int
	}{{"coder", 0}, {"reviewer", 1}, {"ghost", 0}} {
		t.Run(tc.slug, func(t *testing.T) {
			b, _ := outboundBroker(t, "alpha="+grpTpl)
			ctx := context.Background()
			require.NoError(t, b.store.SavePendingAskUser(ctx, &PendingAskUser{
				RequestID: "req-1", MessageID: 50, ChatID: -200, AgentSlug: tc.slug, ProjectID: "proj-1",
				Choices: []string{"Yes", "No"}, ExpiresAt: time.Now().Add(time.Hour).UTC(),
			}))
			n := 0
			b.InboundHandler = func(string, *messages.StructuredMessage) { n++ }
			b.handleCallbackQuery(ctx, b.gen, &CallbackQuery{
				ID: "cb-1", From: &TGUser{ID: 456, Username: "alice"},
				Message: &TGMessage{MessageID: 50, Chat: TGChat{ID: -200, Type: "group"}}, Data: "ask:yes:req-1",
			})
			time.Sleep(100 * time.Millisecond)
			assert.Equal(t, tc.want, n)
			// A refused answer does not consume the prompt.
			p, err := b.store.GetPendingAskUser(ctx, "req-1")
			require.NoError(t, err)
			require.NotNil(t, p)
			assert.Equal(t, tc.want == 1, p.Responded)
		})
	}
}

// Review of #7682: the rule is keyed by the Hub slug, the group link recorded
// the project's display name (as /setup does).
func TestGroupTemplate_DisplayNameLinkMatchesSlugRule(t *testing.T) {
	for _, tc := range []struct {
		name    string
		slugMap map[string]string
		want    int
	}{
		{"hub slug known: personal agent refused", map[string]string{"proj-1": "alpha"}, 0},
		{"control: without the slug the rule does not match", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, delivered, _ := groupTemplateBroker(t, "alpha="+grpTpl, mixedAgents)
			ctx := context.Background()
			require.NoError(t, b.store.SaveGroupLink(ctx, &GroupLink{
				ChatID: -200, ProjectID: "proj-1", ProjectSlug: "Alpha Project", DefaultAgent: "coder", LinkedAt: time.Now().UTC(), Active: true,
			}))
			b.gen.groupTemplates.slugOf = tc.slugMap
			b.handleGroupMessage(b.gen, replyToBot(b, "🤖 coder done"))
			assert.Len(t, delivered(), tc.want)
		})
	}
}

func TestGroupTemplate_SetupMatchesHubSlugNotDisplayName(t *testing.T) {
	h, tgSrv, hub, store := newTestCallbackHandler(t)
	h.groupTemplates = testGroupTemplates(t, "alpha="+grpTpl)
	h.SetProjects([]ProjectOption{{ID: "p1", Name: "Alpha Project", Slug: "alpha"}})
	linkTestUser(t, store, 42, "alice@example.com")
	hub.agents["p1"] = groupAgents()
	ctx := context.Background()

	_, err := h.HandleCallback(ctx, setupCallback("setup:proj:p1", 42))
	require.NoError(t, err)
	edited := tgSrv.getEditedTexts()
	require.Len(t, edited, 1)
	all := kbText(edited[0].ReplyMarkup)
	assert.Contains(t, all, "reviewer")
	assert.NotContains(t, all, "coder")

	_, err = h.HandleCallback(ctx, setupCallback("setup:dflt:coder", 42))
	require.NoError(t, err)
	l, _ := store.GetGroupLink(ctx, -100)
	assert.Nil(t, l, "a personal agent cannot become the default in setup")
}

func TestGroupTemplate_UnlinkedGroupFailsClosed(t *testing.T) {
	b, _ := outboundBroker(t, "alpha="+grpTpl)
	ctx := context.Background()
	got := b.filterGroupChats(ctx, b.store, b.gen.hubClient, b.gen.groupTemplates, []int64{-200, -999, 456}, "reviewer", "user:alice@example.com")
	assert.Equal(t, []int64{-200, 456}, got, "a group without a link is dropped while a rule is active")
	got = b.filterGroupChats(ctx, b.store, b.gen.hubClient, nil, []int64{-200, -999, 456}, "coder", "")
	assert.Equal(t, []int64{-200, -999, 456}, got, "no rules: unchanged")
	assert.False(t, b.groupAgentAllowed(ctx, b.store, b.gen.hubClient, b.gen.groupTemplates, nil, "reviewer", "user:alice@example.com"))
}

func TestGroupTemplate_AskCallbackFromUnlinkedGroupRefused(t *testing.T) {
	b, _ := outboundBroker(t, "alpha="+grpTpl)
	ctx := context.Background()
	require.NoError(t, b.store.SavePendingAskUser(ctx, &PendingAskUser{
		RequestID: "req-1", MessageID: 50, ChatID: -999, AgentSlug: "reviewer", ProjectID: "proj-1",
		Choices: []string{"Yes", "No"}, ExpiresAt: time.Now().Add(time.Hour).UTC(),
	}))
	n := 0
	b.InboundHandler = func(string, *messages.StructuredMessage) { n++ }
	b.handleCallbackQuery(ctx, b.gen, &CallbackQuery{
		ID: "cb-1", From: &TGUser{ID: 456, Username: "alice"},
		Message: &TGMessage{MessageID: 50, Chat: TGChat{ID: -999, Type: "group"}}, Data: "ask:yes:req-1",
	})
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, n)
	p, err := b.store.GetPendingAskUser(ctx, "req-1")
	require.NoError(t, err)
	assert.False(t, p.Responded)
}

// A notification on a user-scoped topic names its agent only in the sender.
func TestGroupTemplate_UserTopicNotifyUsesSender(t *testing.T) {
	for _, tc := range []struct {
		sender string
		want   int
	}{{"agent:reviewer", 1}, {"agent:coder", 0}, {"user:bob@example.com", 0}} {
		t.Run(tc.sender, func(t *testing.T) {
			b, tgSrv := outboundBroker(t, "alpha="+grpTpl)
			msg := &messages.StructuredMessage{Version: messages.Version, Sender: tc.sender, Recipient: "user:alice@example.com", Msg: "done", Type: messages.TypeStateChange, Status: "completed"}
			require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.user.u-1.messages", msg))
			n := 0
			for _, m := range tgSrv.getSentMessages() {
				if m.ChatID == -200 {
					n++
				}
			}
			assert.Equal(t, tc.want, n)
		})
	}
}

// Without a principal the agent list is not read (no X-Scion-On-Behalf-Of).
func TestAgentTemplateAs_NoPrincipal(t *testing.T) {
	b, _ := outboundBroker(t, "alpha="+grpTpl)
	hub := &countingHub{fakeHubClient: newFakeHubClient()}
	tpl, known := b.agentTemplateAs(context.Background(), hub, "proj-1", "", "reviewer")
	assert.False(t, known)
	assert.Empty(t, tpl)
	assert.Zero(t, hub.listAgents)
}

type countingHub struct {
	*fakeHubClient
	listAgents int
}

func (h *countingHub) ListAgents(ctx context.Context, projectID, principal string) ([]AgentInfo, error) {
	h.listAgents++
	return h.fakeHubClient.ListAgents(ctx, projectID, principal)
}
