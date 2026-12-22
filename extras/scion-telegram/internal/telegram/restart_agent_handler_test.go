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
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restartingHub is a fakeHubClient that records agent restarts.
type restartingHub struct {
	*fakeHubClient
	restarted chan [3]string
	warnings  []string
	err       error
}

func (r *restartingHub) RestartAgent(_ context.Context, projectID, agentID, onBehalfOf string) ([]string, error) {
	r.restarted <- [3]string{projectID, agentID, onBehalfOf}
	return r.warnings, r.err
}

// waitForReply waits until the fake Telegram server has n messages and
// returns the last one's text.
func waitForReply(t *testing.T, tgSrv *fakeTGServerV2, n int) string {
	t.Helper()
	require.Eventually(t, func() bool { return len(tgSrv.getSentMessages()) >= n }, 5*time.Second, 10*time.Millisecond)
	sent := tgSrv.getSentMessages()
	return sent[len(sent)-1].Text
}

func dmRestart(h *CommandHandler, text string) {
	h.HandleCommand(&TGMessage{Text: text, Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
}

func newRestartingHandler(t *testing.T) (*CommandHandler, *fakeTGServerV2, *restartingHub, string) {
	t.Helper()
	h, tgSrv, hub, store := newTestCommandHandler(t)
	principal := linkTestUser(t, store, 456, "alice@example.com")
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-1", Slug: "coder"}}
	rh := &restartingHub{fakeHubClient: hub, restarted: make(chan [3]string, 1)}
	h.hubClient = rh
	return h, tgSrv, rh, principal
}

func TestRestart_DM_RestartsAgentAsLinkedUser(t *testing.T) {
	h, tgSrv, hub, principal := newRestartingHandler(t)

	dmRestart(h, "/restart alpha coder")

	select {
	case got := <-hub.restarted:
		assert.Equal(t, [3]string{"proj-1", "a-1", principal}, got)
	case <-time.After(5 * time.Second):
		t.Fatal("agent was not restarted")
	}
	assert.Contains(t, waitForReply(t, tgSrv, 2), "✅ Agent coder in alpha restarted in the same workspace (new session)")
}

func TestRestart_DM_ProjectAndAgentMatchIgnoreCase(t *testing.T) {
	h, tgSrv, hub, principal := newRestartingHandler(t)

	dmRestart(h, "/restart ALPHA Coder")

	assert.Equal(t, [3]string{"proj-1", "a-1", principal}, <-hub.restarted)
	assert.Contains(t, waitForReply(t, tgSrv, 2), "✅")
}

func TestRestart_DM_UnknownProject(t *testing.T) {
	h, tgSrv, hub, _ := newRestartingHandler(t)

	dmRestart(h, "/restart ghost coder")

	text := waitForReply(t, tgSrv, 1)
	assert.Contains(t, text, `No project "ghost"`)
	assert.NotContains(t, text, "/projects")
	assert.Empty(t, hub.restarted)
}

func TestRestart_DM_UnknownAgentHasNoAgentsHint(t *testing.T) {
	h, tgSrv, _, _ := newRestartingHandler(t)

	dmRestart(h, "/restart alpha ghost")

	assert.NotContains(t, waitForReply(t, tgSrv, 1), "/agents")
}

func TestRestart_UnlinkedUserIsRejected(t *testing.T) {
	h, tgSrv, hub, _ := newRestartingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/restart alpha coder", Chat: TGChat{ID: 999, Type: "private"}, From: &TGUser{ID: 999}})

	assert.Equal(t, registerHint, waitForReply(t, tgSrv, 1))
	assert.Empty(t, hub.restarted)
}

func TestRestart_Group_RestartsAgentInLinkedProject(t *testing.T) {
	h, tgSrv, hub, principal := newRestartingHandler(t)
	require.NoError(t, h.store.SaveGroupLink(context.Background(), &GroupLink{
		ChatID: -100, ProjectID: "proj-1", ProjectSlug: "alpha", Active: true,
	}))

	h.HandleCommand(&TGMessage{Text: "/restart coder", Chat: TGChat{ID: -100, Type: "group"}, From: &TGUser{ID: 456}})

	assert.Equal(t, [3]string{"proj-1", "a-1", principal}, <-hub.restarted)
	assert.Contains(t, waitForReply(t, tgSrv, 2), "✅")
}

func TestRestart_Group_UnknownAgentMentionsAgentsCommand(t *testing.T) {
	h, tgSrv, _, _ := newRestartingHandler(t)
	require.NoError(t, h.store.SaveGroupLink(context.Background(), &GroupLink{
		ChatID: -100, ProjectID: "proj-1", ProjectSlug: "alpha", Active: true,
	}))

	h.HandleCommand(&TGMessage{Text: "/restart ghost", Chat: TGChat{ID: -100, Type: "group"}, From: &TGUser{ID: 456}})

	assert.Contains(t, waitForReply(t, tgSrv, 1), "/agents lists them.")
}

func TestRestart_Group_NotLinked(t *testing.T) {
	h, tgSrv, hub, _ := newRestartingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/restart coder", Chat: TGChat{ID: -100, Type: "group"}, From: &TGUser{ID: 456}})

	assert.Contains(t, waitForReply(t, tgSrv, 1), "not linked")
	assert.Empty(t, hub.restarted)
}

func TestRestart_Group_InactiveLinkIsNotLinked(t *testing.T) {
	h, tgSrv, hub, _ := newRestartingHandler(t)
	require.NoError(t, h.store.SaveGroupLink(context.Background(), &GroupLink{
		ChatID: -100, ProjectID: "proj-1", ProjectSlug: "alpha", Active: false,
	}))

	h.HandleCommand(&TGMessage{Text: "/restart coder", Chat: TGChat{ID: -100, Type: "group"}, From: &TGUser{ID: 456}})

	assert.Contains(t, waitForReply(t, tgSrv, 1), "not linked")
	assert.Empty(t, hub.restarted)
}

func TestRestart_HubWarningIsNotReportedAsSuccess(t *testing.T) {
	h, tgSrv, hub, _ := newRestartingHandler(t)
	hub.warnings = []string{"agent is launching; restart not performed"}

	dmRestart(h, "/restart alpha coder")
	<-hub.restarted

	text := waitForReply(t, tgSrv, 2)
	assert.Contains(t, text, "agent is launching; restart not performed")
	assert.NotContains(t, text, "✅")
}

func TestRestart_HubErrorsGetFriendlyText(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"forbidden", &HubError{Op: "restart agent", StatusCode: 403, Code: "forbidden"}, "don't have permission to restart agent coder in alpha"},
		{"not found", &HubError{Op: "restart agent", StatusCode: 404}, "Agent coder was not found in alpha"},
		{"conflict", &HubError{Op: "restart agent", StatusCode: 409}, "cannot be restarted right now"},
		{"transport", errors.New(`Post "http://10.1.2.3:8080/x": dial tcp: timeout`), "Failed to restart agent coder. Please try again later."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, tgSrv, hub, _ := newRestartingHandler(t)
			hub.err = c.err

			dmRestart(h, "/restart alpha coder")
			<-hub.restarted

			text := waitForReply(t, tgSrv, 2)
			assert.Contains(t, text, "❌")
			assert.Contains(t, text, c.want)
			assert.NotContains(t, text, "10.1.2.3")
			assert.NotContains(t, text, "returned status")
		})
	}
}

func TestRestart_EmptySlugFallsBackToID(t *testing.T) {
	h, tgSrv, hub, principal := newRestartingHandler(t)
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-1"}}

	dmRestart(h, "/restart alpha a-1")

	assert.Equal(t, [3]string{"proj-1", "a-1", principal}, <-hub.restarted)
	assert.Contains(t, waitForReply(t, tgSrv, 2), "Agent a-1 in alpha restarted")
}

func TestHelp_HasOnlyTelegramHTMLTags(t *testing.T) {
	allowed := map[string]bool{"b": true, "strong": true, "i": true, "em": true, "u": true, "ins": true,
		"s": true, "strike": true, "del": true, "a": true, "code": true, "pre": true}
	tag := regexp.MustCompile(`</?([a-zA-Z][a-zA-Z0-9-]*)[^>]*>`)
	for _, chat := range []TGChat{{ID: 456, Type: "private"}, {ID: -100, Type: "group"}} {
		h, tgSrv, _, _ := newTestCommandHandler(t)
		h.HandleCommand(&TGMessage{Text: "/help", Chat: chat, From: &TGUser{ID: 456}})
		text := waitForReply(t, tgSrv, 1)
		for _, m := range tag.FindAllStringSubmatch(text, -1) {
			assert.True(t, allowed[strings.ToLower(m[1])], "chat %d: unsupported HTML tag %s in help", chat.ID, m[0])
		}
		assert.Contains(t, text, "/restart &lt;")
		assert.Contains(t, text, "/new &lt;")
	}
}

func TestRestart_UnknownAgentIsReported(t *testing.T) {
	h, tgSrv, hub, _ := newRestartingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/restart alpha ghost", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "No agent ghost")
	assert.Empty(t, hub.restarted)
}

func TestRestart_BadUsageShowsUsage(t *testing.T) {
	h, tgSrv, _, _ := newRestartingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/restart coder", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, restartUsage, sent[0].Text)
}
