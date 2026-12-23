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

const (
	grpTpl = "group-agent-template"
	perTpl = "personal-agent-template"
)

func TestGroupTemplates_Of(t *testing.T) {
	for _, tc := range []struct {
		name, spec string
		id         string
		names      []string
		want       string
	}{
		{"empty", "", "proj-1", []string{"alpha"}, ""},
		{"slug", "alpha=" + grpTpl, "proj-1", []string{"alpha"}, grpTpl},
		{"id", "proj-1=" + grpTpl, "proj-1", []string{"alpha"}, grpTpl},
		{"case and spaces", " Alpha = " + grpTpl + " , beta=x", "proj-1", []string{"alpha"}, grpTpl},
		{"second entry", "beta=x,alpha=" + grpTpl, "proj-1", []string{"alpha"}, grpTpl},
		{"other project", "beta=x", "proj-1", []string{"alpha"}, ""},
		{"hub slug when the link recorded the display name", "alpha=" + grpTpl, "proj-1", []string{"Alpha Project"}, grpTpl},
		{"empty keys never match", "alpha=" + grpTpl, "", []string{""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gt, err := parseGroupTemplates(tc.spec)
			require.NoError(t, err)
			if gt != nil {
				gt.slugOf = map[string]string{"proj-1": "alpha"}
			}
			assert.Equal(t, tc.want, gt.of(tc.id, tc.names...))
		})
	}
}

func TestParseGroupTemplates_Invalid(t *testing.T) {
	for _, spec := range []string{"alpha", "alpha=", "=x", "alpha,beta=x", "alpha=x,ALPHA=y"} {
		_, err := parseGroupTemplates(spec)
		assert.Error(t, err, spec)
	}
	gt, err := parseGroupTemplates(" , ")
	require.NoError(t, err)
	assert.False(t, gt.active())
	gt, err = parseGroupTemplates("alpha=x,ALPHA=x")
	require.NoError(t, err, "the same rule twice is not a conflict")
	assert.Equal(t, "alpha=x", gt.String())
}

func TestV2_Configure_GroupTemplates(t *testing.T) {
	for _, tc := range []struct {
		name, key, env string
		wantErr        bool
		want           string
	}{
		{"none", "", "", false, ""},
		{"config key", "alpha=" + grpTpl, "", false, "alpha=" + grpTpl},
		{"env fallback", "", "alpha=" + grpTpl, false, "alpha=" + grpTpl},
		{"config key wins", "beta=x", "alpha=" + grpTpl, false, "beta=x"},
		{"invalid key fails closed", "alpha", "", true, ""},
		{"invalid env fails closed", "", "alpha=", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(groupTemplatesEnv, tc.env)
			tgSrv := newFakeTGServerV2(t)
			b := NewV2(slog.Default())
			t.Cleanup(func() { b.Close() })
			err := b.Configure(map[string]string{
				"bot_token":        "test-token",
				"api_base_url":     tgSrv.srv.URL,
				"db_path":          filepath.Join(t.TempDir(), "test.db"),
				"project_slug_map": `{"proj-1":"alpha"}`,
				groupTemplatesKey:  tc.key,
			})
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "invalid ")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, b.gen.groupTemplates.String())
			assert.Same(t, b.gen.groupTemplates, b.gen.commands.groupTemplates)
			assert.Same(t, b.gen.groupTemplates, b.gen.callbacks.groupTemplates)
			if tc.want == "alpha="+grpTpl {
				assert.Equal(t, grpTpl, b.gen.groupTemplates.of("proj-1", "Alpha Project"), "matched by the Hub slug")
			}
		})
	}
}

// testGroupTemplates parses a group_templates value for a handler test.
func testGroupTemplates(t *testing.T, spec string) *groupTemplates {
	t.Helper()
	gt, err := parseGroupTemplates(spec)
	require.NoError(t, err)
	return gt
}

// newGroupHandler is newCreatingHandler plus a group (-200) linked to alpha.
func newGroupHandler(t *testing.T) (*CommandHandler, *fakeTGServerV2, *creatingHub) {
	t.Helper()
	h, tgSrv, hub, _ := newCreatingHandler(t)
	require.NoError(t, h.store.SaveGroupLink(context.Background(), &GroupLink{
		ChatID: -200, ProjectID: "proj-1", ProjectSlug: "alpha", LinkedAt: time.Now().UTC(), Active: true,
	}))
	return h, tgSrv, hub
}

func TestNew_GroupTemplate_Table(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      string
		chat     TGChat
		text     string
		wantTpl  string
		wantNone bool
	}{
		{"group: template forced", "alpha=" + grpTpl, TGChat{ID: -200, Type: "group"}, "/new bug do it", grpTpl, false},
		{"group: template= from the user ignored", "alpha=" + grpTpl, TGChat{ID: -200, Type: "group"}, "/new bug template=" + perTpl + " do it", grpTpl, false},
		{"group: wins over the /new default", "alpha=" + grpTpl, TGChat{ID: -200, Type: "group"}, "/new bug do it", grpTpl, false},
		{"group: project without entry keeps the user's template", "beta=" + grpTpl, TGChat{ID: -200, Type: "group"}, "/new bug template=" + perTpl + " do it", perTpl, false},
		{"group: project without entry keeps the default", "beta=" + grpTpl, TGChat{ID: -200, Type: "group"}, "/new bug do it", "dev-template", false},
		{"dm: unchanged, user's template wins", "alpha=" + grpTpl, TGChat{ID: 456, Type: "private"}, "/new alpha bug template=" + perTpl + " do it", perTpl, false},
		{"dm: unchanged, default", "alpha=" + grpTpl, TGChat{ID: 456, Type: "private"}, "/new alpha bug do it", "dev-template", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(newAgentDefaultsEnv, "alpha=dev-template:gpu")
			h, _, hub := newGroupHandler(t)
			h.groupTemplates = testGroupTemplates(t, tc.env)
			h.HandleCommand(&TGMessage{Text: tc.text, Chat: tc.chat, From: &TGUser{ID: 456}})
			c := waitCreation(t, hub)
			assert.Equal(t, tc.wantTpl, c.req.Template)
			assert.Equal(t, "bug", c.req.Name)
		})
	}
}

func TestNew_GroupTemplate_LeadModeRefusedInGroup(t *testing.T) {
	h, tgSrv, hub := newGroupHandler(t)
	h.mode, h.leadTemplates = modeLead, "alpha=lead:lead-broker"
	h.groupTemplates = testGroupTemplates(t, "alpha="+grpTpl)
	h.HandleCommand(&TGMessage{Text: "/new do it", Chat: TGChat{ID: -200, Type: "group"}, From: &TGUser{ID: 456}})
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, hub.created)
	sent := tgSrv.getSentMessages()
	require.NotEmpty(t, sent)
	assert.Equal(t, groupTemplateHint, sent[len(sent)-1].Text)
}

// groupTemplateBroker is a broker with a group (-200) linked to alpha
// (proj-1) whose default agent "coder" is a personal agent; "reviewer" is a
// group agent. Mention-only mode is on, as in the platform.
func groupTemplateBroker(t *testing.T, env string, agents []AgentInfo) (*TelegramBrokerV2, func() []string, *fakeTGServerV2) {
	t.Helper()
	t.Setenv("SCION_TELEGRAM_GROUP_MENTION_ONLY", "true")
	t.Setenv(groupTemplatesEnv, env)
	tgSrv := newFakeTGServerV2(t)
	hub := newFakeHubClient()
	hub.agents["proj-1"] = agents
	b := newTestBrokerV2WithHub(t, tgSrv, hub)
	ctx := context.Background()
	linkTestUser(t, b.store, 456, "alice@example.com")
	require.NoError(t, b.store.SaveGroupLink(ctx, &GroupLink{
		ChatID: -200, ProjectID: "proj-1", ProjectSlug: "alpha", DefaultAgent: "coder", LinkedAt: time.Now().UTC(), Active: true,
	}))
	require.NoError(t, b.store.SaveProjectAgents(ctx, &ProjectAgents{
		User: "user:alice@example.com", ProjectID: "proj-1", Agents: agents, RefreshedAt: time.Now(),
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
	}, tgSrv
}

var mixedAgents = []AgentInfo{{Slug: "coder", Template: perTpl}, {Slug: "reviewer", Template: grpTpl}}

func botMention(b *TelegramBrokerV2, rest string) *TGMessage {
	m := groupMsg("@" + b.botInfo.Username + " " + rest)
	m.Entities = []MessageEntity{{Type: "mention", Offset: 0, Length: len(b.botInfo.Username) + 1}}
	return m
}

func replyToBot(b *TelegramBrokerV2, botText string) *TGMessage {
	m := groupMsg("and then?")
	m.ReplyToMessage = &TGMessage{MessageID: 41, From: &TGUser{ID: b.botInfo.ID, IsBot: true}, Text: botText}
	return m
}

func TestGroupTemplate_Delivery_Table(t *testing.T) {
	const reviewerTopic = "scion.project.proj-1.agent.reviewer.messages"
	const coderTopic = "scion.project.proj-1.agent.coder.messages"
	for _, tc := range []struct {
		name     string
		env      string
		agents   []AgentInfo
		msg      func(b *TelegramBrokerV2) *TGMessage
		want     []string
		wantHint string // text of the reply in the group, "" = none
	}{
		{"agent mention: group agent delivered", "alpha=" + grpTpl, mixedAgents,
			func(b *TelegramBrokerV2) *TGMessage { return groupMsg("@reviewer look") }, []string{reviewerTopic}, ""},
		{"agent mention: personal agent refused with hint", "alpha=" + grpTpl, mixedAgents,
			func(b *TelegramBrokerV2) *TGMessage { return groupMsg("@coder look") }, nil, groupTemplateHint},
		{"bot mention routed to personal default agent: refused", "alpha=" + grpTpl, mixedAgents,
			func(b *TelegramBrokerV2) *TGMessage { return botMention(b, "help") }, nil, groupTemplateHint},
		{"bot mention, default agent is a group agent: delivered", "alpha=" + grpTpl,
			[]AgentInfo{{Slug: "coder", Template: grpTpl}, {Slug: "reviewer", Template: perTpl}},
			func(b *TelegramBrokerV2) *TGMessage { return botMention(b, "help") }, []string{coderTopic}, ""},
		{"reply to a personal agent's message: refused", "alpha=" + grpTpl, mixedAgents,
			func(b *TelegramBrokerV2) *TGMessage { return replyToBot(b, "🤖 coder done") }, nil, groupTemplateHint},
		{"reply to a group agent's message: delivered", "alpha=" + grpTpl, mixedAgents,
			func(b *TelegramBrokerV2) *TGMessage { return replyToBot(b, "🤖 reviewer done") }, []string{reviewerTopic}, ""},
		{"reply naming an agent missing from the list: refused (unknown)", "alpha=" + grpTpl, mixedAgents,
			func(b *TelegramBrokerV2) *TGMessage { return replyToBot(b, "🤖 ghost done") }, nil, groupTemplateUnknownText},
		{"project without entry: personal agent still delivered", "beta=" + grpTpl, mixedAgents,
			func(b *TelegramBrokerV2) *TGMessage { return groupMsg("@coder look") }, []string{coderTopic}, ""},
		{"no env at all: unchanged", "", mixedAgents,
			func(b *TelegramBrokerV2) *TGMessage { return botMention(b, "help") }, []string{coderTopic}, ""},
		{"agents of the Hub without template info: refused (fail closed)", "alpha=" + grpTpl,
			[]AgentInfo{{Slug: "coder"}, {Slug: "reviewer"}},
			func(b *TelegramBrokerV2) *TGMessage { return groupMsg("@reviewer look") }, nil, groupTemplateHint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, delivered, tgSrv := groupTemplateBroker(t, tc.env, tc.agents)
			b.handleGroupMessage(b.gen, tc.msg(b))
			assert.Equal(t, tc.want, delivered())
			var texts []string
			for _, m := range tgSrv.getSentMessages() {
				texts = append(texts, m.Text)
			}
			if tc.wantHint == "" {
				assert.Empty(t, texts)
			} else {
				assert.Equal(t, []string{tc.wantHint}, texts)
			}
		})
	}
}

func TestGroupTemplate_AtAllDeliversOnlyToGroupAgents(t *testing.T) {
	b, delivered, _ := groupTemplateBroker(t, "alpha="+grpTpl, mixedAgents)
	b.handleGroupMessage(b.gen, groupMsg("@all status?"))
	assert.Equal(t, []string{"scion.project.proj-1.agent.reviewer.messages"}, delivered())
}

func TestGroupTemplate_HubDownFailsClosed(t *testing.T) {
	b, delivered, tgSrv := groupTemplateBroker(t, "alpha="+grpTpl, mixedAgents)
	b.gen.hubClient = nil // the template check cannot ask the Hub; the cached list still resolves @reviewer
	b.handleGroupMessage(b.gen, groupMsg("@reviewer look"))
	assert.Empty(t, delivered())
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, groupTemplateUnknownText, sent[0].Text)
}

func TestGroupTemplate_DMNotAffected(t *testing.T) {
	// The group filter lives in handleGroupMessage only: a DM to a personal agent is routed as before.
	t.Setenv(groupTemplatesEnv, "alpha="+grpTpl)
	b, tgSrv, hub, delivered := dmTestBroker(t)
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-1", Slug: "coder", CreatedBy: "scion-456", Template: perTpl}}

	b.handleIncomingMessageV2(b.gen, dmText("@coder please look"))

	got := delivered()
	require.Len(t, got, 1)
	assert.Equal(t, "scion.project.proj-1.agent.coder.messages", got[0].topic)
	assert.Empty(t, tgSrv.getSentMessages())
}
