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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// creatingHub is a fakeHubClient that records agent creations.
type creatingHub struct {
	*fakeHubClient
	created chan creation
}

type creation struct {
	projectID, onBehalfOf string
	req                   CreateAgentRequest
}

func (c *creatingHub) CreateAgent(_ context.Context, projectID string, req CreateAgentRequest, onBehalfOf string) (*CreatedAgent, error) {
	c.created <- creation{projectID, onBehalfOf, req}
	return &CreatedAgent{ID: "a-1", Slug: req.Name, Name: req.Name}, nil
}

func newCreatingHandler(t *testing.T) (*CommandHandler, *fakeTGServerV2, *creatingHub, string) {
	t.Helper()
	h, tgSrv, hub, store := newTestCommandHandler(t)
	principal := linkTestUser(t, store, 456, "alice@example.com")
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	ch := &creatingHub{fakeHubClient: hub, created: make(chan creation, 1)}
	h.hubClient = ch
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
	assert.Equal(t, CreateAgentRequest{Name: "fix-bug", Template: "dev-template", Profile: "gpu", Task: "fix the login page", Notify: true}, c.req)
}

func TestNew_ExplicitTemplateWinsOverDefault(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-template:gpu")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug template=other do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	c := waitCreation(t, hub)
	assert.Equal(t, "other", c.req.Template)
	assert.Equal(t, "gpu", c.req.Profile)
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
