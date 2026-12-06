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

// restartingHub is a fakeHubClient that records agent restarts.
type restartingHub struct {
	*fakeHubClient
	restarted chan [3]string
}

func (r *restartingHub) RestartAgent(_ context.Context, projectID, agentID, onBehalfOf string) error {
	r.restarted <- [3]string{projectID, agentID, onBehalfOf}
	return nil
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
	h, _, hub, principal := newRestartingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/restart alpha coder", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	select {
	case got := <-hub.restarted:
		assert.Equal(t, [3]string{"proj-1", "a-1", principal}, got)
	case <-time.After(5 * time.Second):
		t.Fatal("agent was not restarted")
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
