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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testChoices = "Claude=dev-claude | Codex=dev-codex, Small=s|Large=l"

func TestParseTemplateChoices(t *testing.T) {
	sets, err := parseTemplateChoices(testChoices)
	require.NoError(t, err)
	assert.Equal(t, templateChoices{
		{{"Claude", "dev-claude"}, {"Codex", "dev-codex"}},
		{{"Small", "s"}, {"Large", "l"}},
	}, sets)
	assert.Equal(t, sets[0], sets.forTemplate("dev-codex"))
	assert.Nil(t, sets.forTemplate("other"))
	assert.Nil(t, sets.forTemplate(""))

	for _, empty := range []string{"", "  "} {
		sets, err = parseTemplateChoices(empty)
		require.NoError(t, err)
		assert.Empty(t, sets)
	}
	for _, bad := range []string{
		"Claude=a", "Claude=a|b", "Claude=a|=b", "Claude=a|Codex=", "Claude=a|Codex=a", "A=a|B=b,C=b|D=d",
		"A=a|B=b c", strings.Repeat("x", 65) + "=a|B=b", "A=a|B=b|C=c|D=d|E=e|F=f|G=g|H=h|I=i",
	} {
		_, err = parseTemplateChoices(bad)
		assert.Error(t, err, bad)
	}
}

func TestV2_Configure_InvalidTemplateChoicesFails(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := newTestBrokerV2WithConfig(t, tgSrv, map[string]string{configKeyTemplateChoices: testChoices})
	assert.Len(t, b.gen.commands.templateChoices, 2)
	err := b.Configure(testV2Config(t, tgSrv, map[string]string{configKeyTemplateChoices: "Claude=a"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), configKeyTemplateChoices)
}

// newChoiceHandler is a handler whose project alpha defaults to dev-claude.
func newChoiceHandler(t *testing.T) (*CommandHandler, *fakeTGServerV2, *creatingHub, string) {
	t.Helper()
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-claude:gpu")
	h, tg, hub, principal := newCreatingHandler(t)
	sets, err := parseTemplateChoices(testChoices)
	require.NoError(t, err)
	h.templateChoices = sets
	return h, tg, hub, principal
}

func newCommand(text string) *TGMessage {
	return &TGMessage{MessageID: 55, Text: text, Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}}
}

// press is a press of a button of the question sent in reply to orig.
func press(orig *TGMessage, data string, from int64) *CallbackQuery {
	cb := &CallbackQuery{ID: "cb", From: &TGUser{ID: from}, Data: data, Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: 456, Type: "private"}}}
	if orig != nil {
		reply := *orig
		cb.Message.ReplyToMessage = &reply
	}
	return cb
}

func noCreation(t *testing.T, h *CommandHandler, hub *creatingHub) {
	t.Helper()
	h.waitBackground()
	assert.Empty(t, hub.created)
}

func TestNewChoice_AsksThenCreatesChosenTemplate(t *testing.T) {
	t.Setenv(templateRolesEnv, "dev-codex=readonly")
	h, tg, hub, principal := newChoiceHandler(t)
	h.templateBrokers = "dev-codex=codex-broker"
	cmd := newCommand("/new alpha bug do it")

	h.HandleCommand(cmd)
	noCreation(t, h, hub)
	sent := tg.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, int64(55), sent[0].ReplyToMessageID)
	rows := sent[0].ReplyMarkup.InlineKeyboard
	require.Len(t, rows, 2)
	assert.Equal(t, "Claude", rows[0][0].Text)
	assert.Equal(t, "Codex", rows[1][0].Text)
	for _, r := range rows {
		assert.LessOrEqual(t, len(r[0].CallbackData), 64)
	}

	h.handleNewChoice(context.Background(), press(cmd, rows[1][0].CallbackData, 456))
	c := waitCreation(t, hub)
	assert.Equal(t, principal, c.onBehalfOf)
	assert.Equal(t, CreateAgentRequest{Name: "bug", Template: "dev-codex", RuntimeBrokerID: "codex-broker", Task: "do it", Notify: true, AgentRole: "readonly"}, c.req)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	require.Len(t, tg.editedTexts, 1)
	assert.Equal(t, "Template: Codex", tg.editedTexts[0].Text)
}

func TestNewChoice_CreatesAtOnceWhenNothingToAsk(t *testing.T) {
	for name, tc := range map[string]struct{ text, defaults, want string }{
		"explicit template":     {"/new alpha bug template=dev-codex do it", "alpha=dev-claude", "dev-codex"},
		"default not in a set":  {"/new alpha bug do it", "alpha=plain", "plain"},
		"no default configured": {"/new alpha bug do it", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			h, tg, hub, _ := newChoiceHandler(t)
			t.Setenv(newAgentDefaultsEnv, tc.defaults)
			h.HandleCommand(newCommand(tc.text))
			assert.Equal(t, tc.want, waitCreation(t, hub).req.Template)
			for _, m := range tg.getSentMessages() {
				assert.Nil(t, m.ReplyMarkup)
			}
		})
	}
}

func TestNewChoice_OnlyTheSenderChooses(t *testing.T) {
	h, tg, hub, _ := newChoiceHandler(t)
	cmd := newCommand("/new alpha bug do it")
	h.handleNewChoice(context.Background(), press(cmd, choiceData("dev-codex"), 999))
	noCreation(t, h, hub)
	tg.mu.Lock()
	require.Len(t, tg.answeredCallbacks, 1)
	assert.True(t, tg.answeredCallbacks[0].ShowAlert)
	assert.Empty(t, tg.editedTexts)
	tg.mu.Unlock()
}

func TestNewChoice_StalePressCreatesNothing(t *testing.T) {
	cmd := newCommand("/new alpha bug do it")
	for name, tc := range map[string]struct {
		cb       *CallbackQuery
		defaults string
	}{
		"command deleted":          {press(nil, choiceData("dev-codex"), 456), "alpha=dev-claude"},
		"choice removed":           {press(cmd, choiceData("gone"), 456), "alpha=dev-claude"},
		"project default changed":  {press(cmd, choiceData("dev-codex"), 456), "alpha=plain"},
		"default in another set":   {press(cmd, choiceData("dev-codex"), 456), "alpha=s"},
		"command edited to text":   {press(newCommand("alpha bug do it"), choiceData("dev-codex"), 456), "alpha=dev-claude"},
		"template= added by edit":  {press(newCommand("/new alpha bug template=x do it"), choiceData("dev-codex"), 456), "alpha=dev-claude"},
		"sender no longer in link": {press(&TGMessage{MessageID: 55, Text: cmd.Text, From: &TGUser{ID: 777}}, choiceData("dev-codex"), 777), "alpha=dev-claude"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, hub, _ := newChoiceHandler(t)
			t.Setenv(newAgentDefaultsEnv, tc.defaults)
			h.handleNewChoice(context.Background(), tc.cb)
			noCreation(t, h, hub)
		})
	}
}

func TestNewChoice_GroupUsesTheLinkAtThePress(t *testing.T) {
	h, tg, hub, _ := newChoiceHandler(t)
	ctx := context.Background()
	require.NoError(t, h.store.SaveGroupLink(ctx, &GroupLink{ChatID: -200, ProjectID: "proj-1", ProjectSlug: "alpha", LinkedAt: time.Now().UTC(), Active: true}))
	cmd := &TGMessage{MessageID: 55, Text: "/new@test_bot bug do it", Chat: TGChat{ID: -200, Type: "supergroup"}, From: &TGUser{ID: 456}}
	h.HandleCommand(cmd)
	require.Len(t, tg.getSentMessages(), 1)

	cb := press(cmd, choiceData("dev-codex"), 456)
	cb.Message.Chat = cmd.Chat
	h.handleNewChoice(ctx, cb)
	c := waitCreation(t, hub)
	assert.Equal(t, "proj-1", c.projectID)
	assert.Equal(t, "dev-codex", c.req.Template)
	assert.Equal(t, "gpu", c.req.RuntimeBrokerID, "the project's default broker is kept")
}

func TestV2_CallbackRoutesTemplateChoice(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := newTestBrokerV2WithConfig(t, tgSrv, map[string]string{configKeyTemplateChoices: testChoices})
	b.handleCallbackQuery(context.Background(), b.gen, press(nil, choiceData("dev-codex"), 456))
	tgSrv.mu.Lock()
	defer tgSrv.mu.Unlock()
	require.Len(t, tgSrv.answeredCallbacks, 1)
	assert.Equal(t, newChoiceGone, tgSrv.answeredCallbacks[0].Text)
}
