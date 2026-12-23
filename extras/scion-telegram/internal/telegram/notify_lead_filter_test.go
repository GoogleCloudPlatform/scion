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
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV2_Publish_LeadMainNotificationSplit(t *testing.T) {
	const leadSpec = "alpha=lead-codex-hub:lead-broker"
	cases := []struct {
		name     string
		mode     string
		template string
		lookup   error
		want     int // messages delivered per notification
	}{
		{"main/lead template", modeMain, "lead-codex-hub", nil, 0},
		{"main/other template", modeMain, "worker", nil, 1},
		{"main/lookup error", modeMain, "", errors.New("hub down"), 1},
		{"lead/lead template", modeLead, "lead-codex-hub", nil, 1},
		{"lead/other template", modeLead, "worker", nil, 0},
		{"lead/lookup error", modeLead, "", errors.New("hub down"), 0},
		{"generic/lead template", "", "lead-codex-hub", nil, 1},
		{"generic/other template", "", "worker", nil, 1},
		{"generic/lookup error", "", "", errors.New("hub down"), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, tgSrv, hub, principal := newDMScopeBroker(t)
			b.mode, b.leadTemplates = tc.mode, leadSpec
			b.projectSlugMap = map[string]string{"proj-1": "alpha"}
			hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
			hub.agents["proj-1"] = []AgentInfo{{Slug: "coder", Template: tc.template}}
			hub.listAgentsErr = tc.lookup
			ctx := context.Background()
			to := "user:alice@example.com"
			topic := "scion.project.proj-1.agent.coder.messages"

			require.NoError(t, b.Publish(ctx, topic, stateChangeFor(to)))
			assert.Len(t, tgSrv.getSentMessages(), tc.want, "state change")
			require.NoError(t, b.Publish(ctx, topic, inputNeededFor(to)))
			assert.Len(t, tgSrv.getSentMessages(), 2*tc.want, "input needed")
			if tc.mode != "" {
				assert.Len(t, hub.agentCalls(), 1, "the project's templates are cached")
			}
		})
	}
}

func TestV2_Publish_LeadMainNotificationSplit_NoLeadTemplate(t *testing.T) {
	cases := map[string]int{modeLead: 0, modeMain: 1, "": 1}
	for mode, want := range cases {
		t.Run("mode="+mode, func(t *testing.T) {
			b, tgSrv, hub, principal := newDMScopeBroker(t)
			b.mode, b.leadTemplates = mode, "alpha=lead-codex-hub:lead-broker"
			b.projectSlugMap = map[string]string{"proj-2": "assistant"}
			hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-2", Slug: "assistant"}}}
			hub.agents["proj-2"] = []AgentInfo{{Slug: "pomoshnik", Template: "assistant-tpl"}}
			ctx := context.Background()
			to := "user:alice@example.com"
			topic := "scion.project.proj-2.agent.pomoshnik.messages"
			require.NoError(t, b.Publish(ctx, topic, stateChangeFor(to)))
			require.NoError(t, b.Publish(ctx, topic, inputNeededFor(to)))
			assert.Len(t, tgSrv.getSentMessages(), 2*want)
		})
	}
}

func leadSplitBroker(t *testing.T, mode string) (*TelegramBrokerV2, *fakeTGServerV2, *fakeHubClient, string) {
	b, tgSrv, hub, principal := newDMScopeBroker(t)
	b.mode, b.leadTemplates = mode, "alpha=lead-codex-hub:lead-broker"
	b.projectSlugMap = map[string]string{"proj-1": "alpha"}
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	return b, tgSrv, hub, principal
}

func TestV2_LeadMainSplit_MissRefreshesAgentList(t *testing.T) {
	for mode, want := range map[string]int{modeLead: 1, modeMain: 0} {
		t.Run(mode, func(t *testing.T) {
			b, tgSrv, hub, _ := leadSplitBroker(t, mode)
			hub.agents["proj-1"] = []AgentInfo{{Slug: "other", Template: "worker"}}
			ctx := context.Background()
			to := "user:alice@example.com"
			topic := "scion.project.proj-1.agent.newlead.messages"

			// Slug unknown: cached list is fetched, miss within 3s does not refetch.
			require.NoError(t, b.Publish(ctx, topic, stateChangeFor(to)))
			require.NoError(t, b.Publish(ctx, topic, inputNeededFor(to)))
			assert.Len(t, hub.agentCalls(), 1)

			// The agent appears; after the miss window the list is refreshed.
			hub.agents["proj-1"] = append(hub.agents["proj-1"], AgentInfo{Slug: "newlead", Template: "lead-codex-hub"})
			b.leadTplMu.Lock()
			for k, e := range b.leadTplCache {
				e.at = e.at.Add(-leadTplMissTTL - time.Second)
				b.leadTplCache[k] = e
			}
			b.leadTplMu.Unlock()
			before := len(tgSrv.getSentMessages())
			require.NoError(t, b.Publish(ctx, topic, stateChangeFor(to)))
			assert.Len(t, hub.agentCalls(), 2)
			assert.Len(t, tgSrv.getSentMessages(), before+want)
		})
	}
}

func TestV2_LeadMainSplit_Principal(t *testing.T) {
	t.Run("falls back to RecipientID", func(t *testing.T) {
		b, _, hub, principal := leadSplitBroker(t, modeMain)
		hub.agents["proj-1"] = []AgentInfo{{Slug: "coder", Template: "worker"}}
		m := stateChangeFor("user:Alice Display")
		m.RecipientID = "scion-uid-1"
		mapping, err := b.store.GetUserMappingByEmail(context.Background(), "alice@example.com")
		require.NoError(t, err)
		mapping.ScionUserID = "scion-uid-1"
		require.NoError(t, b.store.SaveUserMapping(context.Background(), mapping))

		b.notifyOtherBot(context.Background(), b.store, hub, b.mode, b.leadTemplates, m, "proj-1", "coder")
		calls := hub.agentCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, principal, calls[0].OnBehalfOf)
	})
	for mode, skip := range map[string]bool{modeMain: false, modeLead: true} {
		t.Run("no principal, no hub call, "+mode, func(t *testing.T) {
			b, _, hub, _ := leadSplitBroker(t, mode)
			m := stateChangeFor("user:nobody@example.com")
			got := b.notifyOtherBot(context.Background(), b.store, hub, b.mode, b.leadTemplates, m, "proj-1", "coder")
			assert.Equal(t, skip, got)
			assert.Empty(t, hub.agentCalls())
		})
	}
}

func TestV2_LeadMainSplit_OtherTypesUnfiltered(t *testing.T) {
	for _, mode := range []string{modeMain, modeLead} {
		for _, typ := range []string{messages.TypeChat, messages.TypeSystem, messages.TypeMention, messages.TypeInstruction} {
			b, _, hub, _ := leadSplitBroker(t, mode)
			hub.agents["proj-1"] = []AgentInfo{{Slug: "coder", Template: "lead-codex-hub"}}
			m := stateChangeFor("user:alice@example.com")
			m.Type = typ
			assert.False(t, b.notifyOtherBot(context.Background(), b.store, hub, b.mode, b.leadTemplates, m, "proj-1", "coder"), "%s/%s", mode, typ)
			assert.Empty(t, hub.agentCalls())
		}
	}
}

// /setup stores the project's display name in the group link; the lead
// template keyed by the Hub slug must still match.
func TestV2_LeadMainSplit_DisplayNameLinkUsesHubSlug(t *testing.T) {
	b, tgSrv, hub, _ := leadSplitBroker(t, modeLead)
	require.NoError(t, b.store.SaveGroupLink(context.Background(), &GroupLink{
		ChatID: -500, ProjectID: "proj-1", ProjectSlug: "Alpha Project", LinkedAt: time.Now().UTC(), Active: true,
	}))
	hub.agents["proj-1"] = []AgentInfo{{Slug: "coder", Template: "lead-codex-hub"}}
	require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", stateChangeFor("user:alice@example.com")))
	assert.Len(t, tgSrv.getSentMessages(), 1, "the lead bot delivers its lead agent")
}

func TestV2_LeadMainSplit_NonAgentSenderIsNotASlug(t *testing.T) {
	b, _, hub, _ := leadSplitBroker(t, modeMain)
	m := stateChangeFor("user:alice@example.com")
	m.Sender = "system"
	assert.False(t, b.notifyOtherBot(context.Background(), b.store, hub, b.mode, b.leadTemplates, m, "proj-1", ""))
	assert.Empty(t, hub.agentCalls())
}

func TestV2_LeadMainSplit_GroupNotificationUsesLinker(t *testing.T) {
	b, _, hub, principal := leadSplitBroker(t, modeMain)
	require.NoError(t, b.store.SaveGroupLink(context.Background(), &GroupLink{
		ChatID: -500, ProjectID: "proj-1", ProjectSlug: "alpha", LinkedBy: "456", LinkedAt: time.Now().UTC(), Active: true,
	}))
	hub.agents["proj-1"] = []AgentInfo{{Slug: "coder", Template: "lead-codex-hub"}}
	m := stateChangeFor("")
	m.Recipient = ""
	assert.True(t, b.notifyOtherBot(context.Background(), b.store, hub, b.mode, b.leadTemplates, m, "proj-1", "coder"))
	calls := hub.agentCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, principal, calls[0].OnBehalfOf)
}

func TestV2_LeadTemplateCache_PrunedAndClearedOnConfigure(t *testing.T) {
	b, _, hub, _ := leadSplitBroker(t, modeMain)
	b.leadTplMu.Lock()
	b.leadTplCache = map[string]leadTplEntry{"old": {at: time.Now().Add(-leadTplTTL - time.Second), failed: true}}
	b.leadTplWarn = map[string]bool{"old": true}
	b.leadTplMu.Unlock()

	b.fetchLeadTemplates(context.Background(), hub, modeMain, "new", "proj-1", "user:alice@example.com")
	b.leadTplMu.Lock()
	_, old := b.leadTplCache["old"]
	_, oldWarn := b.leadTplWarn["old"]
	b.leadTplMu.Unlock()
	assert.False(t, old, "expired entries are pruned")
	assert.False(t, oldWarn)

	b.clearLeadTemplates()
	b.leadTplMu.Lock()
	defer b.leadTplMu.Unlock()
	assert.Empty(t, b.leadTplCache)
}

// Publish reads mode and lead_templates while Configure changes them; run
// with -race.
func TestV2_PublishDuringConfigure_LeadSplit(t *testing.T) {
	tgSrv := newFakeTGServerV2(t)
	b := NewV2(slog.Default())
	t.Cleanup(func() { b.Close() })
	cfg := func(mode string) map[string]string {
		return map[string]string{
			"bot_token": "test-token", "api_base_url": tgSrv.srv.URL, "hub_url": "http://hub.test",
			"broker_id": "broker-test", "db_path": filepath.Join(t.TempDir(), "test.db"),
			"mode": mode, "lead_templates": "alpha=lead:b",
		}
	}
	require.NoError(t, b.Configure(cfg(modeMain)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 4; i++ {
			_ = b.Configure(cfg([]string{modeLead, modeMain}[i%2]))
		}
	}()
	for i := 0; i < 20; i++ {
		_ = b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", stateChangeFor("user:alice@example.com"))
	}
	<-done
}
