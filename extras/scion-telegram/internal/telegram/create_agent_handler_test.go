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
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// creatingHub is a fakeHubClient that records agent creations.
type creatingHub struct {
	*fakeHubClient
	created chan creation
	// err, when set, is what CreateAgent returns instead of an agent.
	err error
}

type creation struct {
	projectID, onBehalfOf string
	req                   CreateAgentRequest
}

func (c *creatingHub) CreateAgent(_ context.Context, projectID string, req CreateAgentRequest, onBehalfOf string) (*CreatedAgent, error) {
	c.created <- creation{projectID, onBehalfOf, req}
	if c.err != nil {
		return nil, c.err
	}
	return &CreatedAgent{ID: "a-1", Slug: req.Name, Name: req.Name}, nil
}

func newCreatingHandler(t *testing.T) (*CommandHandler, *fakeTGServerV2, *creatingHub, string) {
	t.Helper()
	h, tgSrv, hub, store := newTestCommandHandler(t)
	principal := linkTestUser(t, store, 456, "alice@example.com")
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	ch := &creatingHub{fakeHubClient: hub, created: make(chan creation, 1)}
	h.hubClient = ch
	// The create runs in the background: finish it before the store and the
	// fake Telegram server are closed.
	t.Cleanup(h.waitBackground)
	return h, tgSrv, ch, principal
}

func waitCreation(t *testing.T, ch *creatingHub) creation {
	t.Helper()
	select {
	case c := <-ch.created:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("agent was not created")
		return creation{}
	}
}

func TestNew_DM_CreatesAgentAsLinkedUser(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-template:gpu")
	h, _, hub, principal := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha Fix-Bug fix the login page", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	c := waitCreation(t, hub)
	assert.Equal(t, "proj-1", c.projectID)
	assert.Equal(t, principal, c.onBehalfOf)
	assert.Equal(t, CreateAgentRequest{Name: "fix-bug", Template: "dev-template", RuntimeBrokerID: "gpu", Task: "fix the login page", Notify: true}, c.req)
}

func TestNew_ExplicitTemplateWinsOverDefault(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-template:gpu")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug template=other do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	c := waitCreation(t, hub)
	assert.Equal(t, "other", c.req.Template)
	assert.Equal(t, "gpu", c.req.RuntimeBrokerID)
}

func TestNew_UnknownProjectIsReported(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new nope bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, `No project "nope"`)
	assert.Empty(t, hub.created)
}

func TestNew_ExistingAgentNameIsRefused(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-0", Slug: "bug"}}

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "already exists")
	assert.Empty(t, hub.created)
}

func TestNew_UnlinkedSenderGetsRegisterHint(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 999, Type: "private"}, From: &TGUser{ID: 999}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, registerHint, sent[0].Text)
	assert.Empty(t, hub.created)
}

func TestProjects_ListsLinkedUsersProjects(t *testing.T) {
	h, tgSrv, _, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/projects", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "alpha")
}

// remembered records rememberDM calls.
type remembered struct {
	mu    sync.Mutex
	calls []string
}

func (r *remembered) fn(_ context.Context, _ Store, userID, projectID, slug string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, userID+"/"+projectID+"/"+slug)
	return nil
}

func (r *remembered) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// replies waits for the background create to finish and returns every
// message sent to the fake Telegram server.
func replies(h *CommandHandler, tgSrv *fakeTGServerV2) []string {
	h.waitBackground()
	var out []string
	for _, m := range tgSrv.getSentMessages() {
		out = append(out, m.Text)
	}
	return out
}

func TestNew_CreatedAgentIsRememberedAfterSuccess(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	rec := &remembered{}
	h.rememberDM = rec.fn

	h.HandleCommand(&TGMessage{Text: "/new alpha Bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	waitCreation(t, hub)

	got := replies(h, tgSrv)
	require.Len(t, got, 2)
	assert.Contains(t, got[1], "created in alpha")
	assert.Equal(t, []string{"456/proj-1/bug"}, rec.get())
}

func TestNew_StartOutcomeUnknownIsRemembered(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	hub.err = &HubError{Op: "create agent", StatusCode: http.StatusGatewayTimeout, Code: "start_outcome_unknown"}
	rec := &remembered{}
	h.rememberDM = rec.fn

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	waitCreation(t, hub)

	got := replies(h, tgSrv)
	require.Len(t, got, 2)
	assert.Contains(t, got[1], "still starting")
	assert.Equal(t, []string{"456/proj-1/bug"}, rec.get())
}

func TestNew_FailedCreateIsNotRemembered(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
		not  string
	}{
		{"forbidden without denied_action", &HubError{Op: "create agent", StatusCode: 403, Code: "forbidden", Message: "You don't have permission to create agents in this project"},
			"alice@example.com) doesn't have permission to create agents in alpha", "forbidden:"},
		{"forbidden with denied_action", &HubError{Op: "create agent", StatusCode: 403, Code: "forbidden", Details: map[string]interface{}{"denied_action": "create", "resource_type": "agent"}},
			"permission to create agents in alpha", ""},
		{"stale link", &HubError{Op: "create agent", StatusCode: 403, Code: "forbidden", Message: "on-behalf-of principal not active"},
			staleLinkText, ""},
		{"other 4xx", &HubError{Op: "create agent", StatusCode: 400, Code: "validation_error", Message: "template \"x\" not found"},
			`template "x" not found`, "status 400"},
		{"5xx", &HubError{Op: "create agent", StatusCode: 500, Code: "internal", Message: "dial tcp 10.0.0.5:9000: refused"},
			"Failed to create agent bug. Please try again later.", "10.0.0.5"},
		{"transport", errors.New(`Post "http://hub.internal:8080/api/v1/projects/proj-1/agents": EOF`),
			"Failed to create agent bug. Please try again later.", "hub.internal"},
		{"name taken", errAgentExists, "already exists in alpha", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, tgSrv, hub, _ := newCreatingHandler(t)
			hub.err = tc.err
			rec := &remembered{}
			h.rememberDM = rec.fn

			h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
			waitCreation(t, hub)

			got := replies(h, tgSrv)
			require.Len(t, got, 2)
			assert.Contains(t, got[1], tc.want)
			if tc.not != "" {
				assert.NotContains(t, got[1], tc.not)
			}
			assert.Empty(t, rec.get())
		})
	}
}

func TestNew_ErrorReplyIsTruncated(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	hub.err = &HubError{Op: "create agent", StatusCode: 400, Code: "validation_error", Message: strings.Repeat("x", 5000)}

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	waitCreation(t, hub)

	got := replies(h, tgSrv)
	require.Len(t, got, 2)
	assert.LessOrEqual(t, len(got[1]), maxTelegramMessageLength)
}

func TestNew_ProjectMatchIsCaseInsensitive(t *testing.T) {
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new Alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	assert.Equal(t, "proj-1", waitCreation(t, hub).projectID)
}

func TestNew_NoProjectsHasNoTrailingColon(t *testing.T) {
	h, tgSrv, _, principal := newCreatingHandler(t)
	h.hubClient.(*creatingHub).userProjects[principal] = nil

	h.HandleCommand(&TGMessage{Text: "/new nope bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.NotContains(t, sent[0].Text, "among yours")
	assert.Contains(t, sent[0].Text, "no projects")
}

func TestNew_UnknownProjectReplyIsTruncated(t *testing.T) {
	h, tgSrv, _, principal := newCreatingHandler(t)
	var many []ProjectOption
	for i := 0; i < 600; i++ {
		many = append(many, ProjectOption{ID: "p" + strings.Repeat("x", i%7), Slug: "project-" + strings.Repeat("y", 20) + string(rune('a'+i%26)) + strings.Repeat("z", i%5)})
	}
	h.hubClient.(*creatingHub).userProjects[principal] = many

	h.HandleCommand(&TGMessage{Text: "/new nope bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	h.HandleCommand(&TGMessage{Text: "/projects", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 2)
	for _, m := range sent {
		assert.LessOrEqual(t, len(m.Text), maxTelegramMessageLength)
	}
}

func TestNew_Group_CreatesInLinkedProjectAndFollowsUpInDM(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	require.NoError(t, h.store.SaveGroupLink(context.Background(), &GroupLink{
		ChatID: -100, ProjectID: "proj-1", ProjectSlug: "alpha", LinkedAt: time.Now().UTC(), Active: true,
	}))
	rec := &remembered{}
	h.rememberDM = rec.fn

	h.HandleCommand(&TGMessage{Text: "/new bug do it", Chat: TGChat{ID: -100, Type: "group"}, From: &TGUser{ID: 456}})

	c := waitCreation(t, hub)
	assert.Equal(t, "proj-1", c.projectID)
	assert.Equal(t, "bug", c.req.Name)
	assert.Equal(t, "do it", c.req.Task)
	got := replies(h, tgSrv)
	require.Len(t, got, 3)
	assert.Contains(t, got[1], "created in alpha")
	assert.Contains(t, got[2], "It will write to you here")
	assert.Equal(t, []string{"456/proj-1/bug"}, rec.get())
}

func TestNew_Group_NotLinked(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new bug do it", Chat: TGChat{ID: -100, Type: "group"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "not linked")
	assert.Empty(t, hub.created)
}

func TestProjects_RefusedInGroup(t *testing.T) {
	h, tgSrv, _, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/projects", Chat: TGChat{ID: -100, Type: "group"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.NotContains(t, sent[0].Text, "alpha")
	assert.Contains(t, sent[0].Text, "direct message")
}

func TestNew_TemplateRoleFromEnv(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=lead:gpu")
	t.Setenv(templateRolesEnv, "lead=full")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c := waitCreation(t, hub)
	assert.Equal(t, "lead", c.req.Template)
	assert.Equal(t, "full", c.req.AgentRole)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug2 template=other do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c = waitCreation(t, hub)
	assert.Equal(t, "other", c.req.Template)
	assert.Equal(t, "", c.req.AgentRole)

	b, err := json.Marshal(c.req)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "agentRole")
}

func TestNew_TemplateBrokerOverridesProjectDefault(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=lead:project-broker")
	h, _, hub, _ := newCreatingHandler(t)
	h.templateBrokers = "lead=template-broker"

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Equal(t, "template-broker", waitCreation(t, hub).req.RuntimeBrokerID)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug2 template=other do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Equal(t, "project-broker", waitCreation(t, hub).req.RuntimeBrokerID, "a template not listed keeps the project default")
}

func TestNew_TemplateBrokerFromEnv(t *testing.T) {
	t.Setenv(templateBrokersEnv, "lead=env-broker")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug template=lead do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Equal(t, "env-broker", waitCreation(t, hub).req.RuntimeBrokerID)
}

// lastReply is the text of the last message sent to the fake Telegram server.
func lastReply(t *testing.T, tgSrv *fakeTGServerV2) string {
	t.Helper()
	sent := tgSrv.getSentMessages()
	require.NotEmpty(t, sent)
	return sent[len(sent)-1].Text
}

func TestNew_MainModeRefusesLeadAndDropsFull(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=worker:gpu,beta=lead:gpu")
	t.Setenv(templateRolesEnv, "lead=full,worker=full")
	h, tgSrv, hub, principal := newCreatingHandler(t)
	h.mode, h.leadTemplates = modeMain, "alpha=lead:lead-broker"
	hub.userProjects[principal] = append(hub.userProjects[principal], ProjectOption{ID: "proj-2", Slug: "beta"})

	h.HandleCommand(&TGMessage{Text: "/new alpha bug template=lead do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Equal(t, "Lead agents start in the lead bot.", lastReply(t, tgSrv), "an explicit lead template is refused")

	// beta's default template is a lead template: refused too.
	h.HandleCommand(&TGMessage{Text: "/new beta bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Equal(t, "Lead agents start in the lead bot.", lastReply(t, tgSrv), "a default lead template is refused")
	assert.Empty(t, hub.created)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug2 do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c := waitCreation(t, hub)
	assert.Equal(t, "worker", c.req.Template)
	assert.Equal(t, "", c.req.AgentRole, "main bot never requests role full")
}

func TestNew_ModeRefusesTemplateID(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	h.mode, h.leadTemplates = modeMain, "alpha=lead:lead-broker"

	h.HandleCommand(&TGMessage{Text: "/new alpha bug template=0b1e2c3d-4f50-6172-8394-a5b6c7d8e9f0 do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Equal(t, "Use the template name, not its ID.", lastReply(t, tgSrv))
	assert.Empty(t, hub.created)
}

func TestNew_LeadModeStartsLeadOnly(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=worker:gpu")
	h, _, hub, _ := newCreatingHandler(t)
	h.mode, h.leadTemplates = modeLead, "alpha=lead:lead-broker"

	h.HandleCommand(&TGMessage{Text: "/new alpha template=worker what is up", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c := waitCreation(t, hub)
	assert.Equal(t, "lead", c.req.Template)
	assert.Equal(t, "lead-broker", c.req.RuntimeBrokerID)
	assert.Equal(t, "full", c.req.AgentRole)
	assert.Contains(t, c.req.Task, "what is up")
	assert.True(t, strings.HasPrefix(c.req.Name, "lead-"))
}

func TestNew_LeadModeProjectWithoutTeam(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	h.mode, h.leadTemplates = modeLead, "beta=lead:p"

	h.HandleCommand(&TGMessage{Text: "/new alpha question", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Equal(t, "Project alpha has no lead team.", lastReply(t, tgSrv))
	assert.Empty(t, hub.created)
}

func TestNew_LeadModeUsage(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	h.mode, h.leadTemplates = modeLead, "alpha=lead:p"
	require.NoError(t, h.store.SaveGroupLink(context.Background(), &GroupLink{
		ChatID: -100, ProjectID: "proj-1", ProjectSlug: "alpha", LinkedAt: time.Now().UTC(), Active: true,
	}))

	h.HandleCommand(&TGMessage{Text: "/new alpha", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Equal(t, leadNewUsage, lastReply(t, tgSrv))
	h.HandleCommand(&TGMessage{Text: "/new", Chat: TGChat{ID: -100, Type: "group"}, From: &TGUser{ID: 456}})
	assert.Equal(t, leadNewUsageGroup, lastReply(t, tgSrv))
	assert.Empty(t, hub.created)
}

func TestNew_InvalidModeFailsClosed(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	h.mode = "Main"

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	assert.Contains(t, lastReply(t, tgSrv), "misconfigured")
	assert.Empty(t, hub.created)
}

func TestNew_NilAgentWithoutError(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	nilHub := &nilAgentHub{creatingHub: hub}
	h.hubClient = nilHub

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	waitCreation(t, hub)
	got := replies(h, tgSrv)
	require.Len(t, got, 2)
	assert.Contains(t, got[1], "Failed to create agent bug")
}

// nilAgentHub answers a create with neither an agent nor an error.
type nilAgentHub struct{ *creatingHub }

func (n *nilAgentHub) CreateAgent(ctx context.Context, projectID string, req CreateAgentRequest, onBehalfOf string) (*CreatedAgent, error) {
	_, _ = n.creatingHub.CreateAgent(ctx, projectID, req, onBehalfOf)
	return nil, nil
}

func TestHelp_LeadModeShowsLeadNew(t *testing.T) {
	for _, chat := range []TGChat{{ID: 456, Type: "private"}, {ID: -100, Type: "group"}} {
		h, tgSrv, _, _ := newTestCommandHandler(t)
		h.mode = modeLead
		h.HandleCommand(&TGMessage{Text: "/help", Chat: chat, From: &TGUser{ID: 456}})
		text := lastReply(t, tgSrv)
		assert.Contains(t, text, "lead agent")
		assert.NotContains(t, text, "template=")
	}
}
