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

package hub

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// mockAgentLister implements agentLister with canned pagination for tests.
type mockAgentLister struct {
	agents []store.Agent
	// pageSize controls pagination; 0 means return all in one page.
	pageSize int
	// listErr, if non-nil, is returned by ListAgents.
	listErr error
}

func (m *mockAgentLister) ListAgents(_ context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	agents := m.agents

	// Simple cursor pagination: cursor is the string index to start from.
	start := 0
	if opts.Cursor != "" {
		for i, a := range agents {
			if a.ID == opts.Cursor {
				start = i
				break
			}
		}
	}

	limit := len(agents)
	if m.pageSize > 0 && m.pageSize < limit-start {
		limit = start + m.pageSize
	} else {
		limit = len(agents)
	}
	if start > len(agents) {
		start = len(agents)
	}
	if limit > len(agents) {
		limit = len(agents)
	}

	items := agents[start:limit]
	next := ""
	if limit < len(agents) {
		next = agents[limit].ID
	}
	return &store.ListResult[store.Agent]{Items: items, NextCursor: next}, nil
}

func makeAgent(id, slug string) store.Agent {
	return store.Agent{ID: id, Slug: slug, Name: slug, ProjectID: "proj-1"}
}

func agentPtr(a store.Agent) *store.Agent {
	return &a
}

func slugs(agents []*store.Agent) []string {
	s := make([]string, len(agents))
	for i, a := range agents {
		s[i] = a.Slug
	}
	return s
}

func TestResolveRoutingAgents(t *testing.T) {
	alpha := makeAgent("id-alpha", "alpha")
	foo := makeAgent("id-foo", "foo")
	bar := makeAgent("id-bar", "bar")
	baz := makeAgent("id-baz", "baz")

	allAgents := []store.Agent{alpha, foo, bar, baz}

	tests := []struct {
		name             string
		content          string
		defaultAgent     *store.Agent
		agents           []store.Agent
		wantSlugs        []string
		wantUnresolved   []string
		wantEmpty        bool
		wantMentionNames []string
		pageSize         int
	}{
		{
			name:         "no mentions, default present",
			content:      "hello",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"alpha"},
		},
		{
			name:         "no mentions, no default",
			content:      "hello",
			defaultAgent: nil,
			agents:       allAgents,
			wantEmpty:    true,
		},
		{
			name:         "additive mention: hello @foo",
			content:      "hello @foo",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"alpha", "foo"},
		},
		{
			name:         "leading mention override: @foo hello",
			content:      "@foo hello",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"foo"},
		},
		{
			name:         "two leading mentions: @foo @bar hello",
			content:      "@foo @bar hello",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"foo", "bar"},
		},
		{
			name:         "default also mentioned: hello @alpha @foo",
			content:      "hello @alpha @foo",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"alpha", "foo"},
		},
		{
			name:             "unresolved leading: @unknown hello @foo",
			content:          "@unknown hello @foo",
			defaultAgent:     agentPtr(alpha),
			agents:           allAgents,
			wantSlugs:        []string{"alpha", "foo"},
			wantUnresolved:   []string{"unknown"},
			wantMentionNames: []string{"unknown", "foo"},
		},
		{
			name:         "case-varied mentions: @FOO @Foo hello",
			content:      "@FOO @Foo hello",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			// ExtractMentions deduplicates case-insensitively
			wantSlugs: []string{"foo"},
		},
		{
			name:         "duplicate mentions: @foo @bar @foo hello",
			content:      "@foo @bar @foo hello",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"foo", "bar"},
		},
		{
			name:             "all unresolved mentions",
			content:          "hello @nobody @noone",
			defaultAgent:     agentPtr(alpha),
			agents:           allAgents,
			wantSlugs:        []string{"alpha"},
			wantUnresolved:   []string{"nobody", "noone"},
			wantMentionNames: []string{"nobody", "noone"},
		},
		{
			name:         "leading mention is default: @alpha hello @foo",
			content:      "@alpha hello @foo",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			// Leading @alpha overrides → alpha is primary from mention, foo additive
			wantSlugs: []string{"alpha", "foo"},
		},
		{
			name:         "no default, single mention",
			content:      "@foo hello",
			defaultAgent: nil,
			agents:       allAgents,
			wantSlugs:    []string{"foo"},
		},
		{
			name:         "no default, multiple mentions, first is primary",
			content:      "hello @foo @bar",
			defaultAgent: nil,
			agents:       allAgents,
			// No default, non-leading: first resolved mention is primary.
			wantSlugs: []string{"foo", "bar"},
		},
		{
			name:         "leading whitespace before mention",
			content:      "  @foo hello",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"foo"},
		},
		{
			name:         "mention with trailing punctuation: @foo! hello",
			content:      "@foo! hello",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			// ExtractMentions strips trailing punctuation
			wantSlugs: []string{"foo"},
		},
		{
			name:         "leading possessive mention overrides default: @foo's proposal",
			content:      "@foo's proposal",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"foo"},
		},
		{
			name:         "additive typographic possessive mention: check @foo’s, please",
			content:      "check @foo\u2019s, please",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"alpha", "foo"},
		},
		{
			name:         "pagination: agents beyond first page",
			content:      "hello @baz",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			pageSize:     2, // alpha, foo on page 1; bar, baz on page 2
			wantSlugs:    []string{"alpha", "baz"},
		},
		{
			name:         "empty content",
			content:      "",
			defaultAgent: agentPtr(alpha),
			agents:       allAgents,
			wantSlugs:    []string{"alpha"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lister := &mockAgentLister{agents: tt.agents, pageSize: tt.pageSize}
			plan, err := resolveRoutingAgents(context.Background(), lister, "proj-1", tt.content, tt.defaultAgent)
			require.NoError(t, err)

			if tt.wantEmpty {
				assert.Empty(t, plan.Agents, "expected no agents")
				return
			}

			require.NotEmpty(t, plan.Agents, "expected agents")
			assert.Equal(t, tt.wantSlugs, slugs(plan.Agents), "agent slugs")

			if tt.wantUnresolved != nil {
				assert.Equal(t, tt.wantUnresolved, plan.UnresolvedMentions, "unresolved mentions")
			}

			if tt.wantMentionNames != nil {
				assert.Equal(t, tt.wantMentionNames, plan.MentionNames, "mention names")
			}
		})
	}
}

func TestResolveRoutingAgents_DeletedAgentsExcluded(t *testing.T) {
	alpha := makeAgent("id-alpha", "alpha")
	deletedFoo := makeAgent("id-foo", "foo")
	deletedFoo.DeletedAt = deletedFoo.Created.Add(1) // non-zero = deleted

	lister := &mockAgentLister{agents: []store.Agent{alpha, deletedFoo}}
	plan, err := resolveRoutingAgents(context.Background(), lister, "proj-1", "@foo hello", agentPtr(alpha))
	require.NoError(t, err)

	// foo is deleted, so it should not resolve
	assert.Equal(t, []string{"alpha"}, slugs(plan.Agents))
	assert.Contains(t, plan.UnresolvedMentions, "foo")
}

func TestResolveRoutingAgents_StoreError(t *testing.T) {
	lister := &mockAgentLister{listErr: fmt.Errorf("db connection lost")}
	_, err := resolveRoutingAgents(context.Background(), lister, "proj-1", "@foo hello", agentPtr(makeAgent("id-alpha", "alpha")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "db connection lost")
}

func TestResolveRoutingAgents_MentionCapOrdering(t *testing.T) {
	// Create 12 agents — 10 cap + default + one over cap
	var agents []store.Agent
	for i := 0; i < 12; i++ {
		slug := fmt.Sprintf("agent-%02d", i)
		agents = append(agents, makeAgent(fmt.Sprintf("id-%02d", i), slug))
	}
	defaultAgent := agentPtr(agents[0])

	// Build content with 11 mentions (beyond the 10-cap)
	var mentions []string
	for i := 1; i < 12; i++ {
		mentions = append(mentions, fmt.Sprintf("@agent-%02d", i))
	}
	content := "hello " + joinStrings(mentions)

	lister := &mockAgentLister{agents: agents}
	plan, err := resolveRoutingAgents(context.Background(), lister, "proj-1", content, defaultAgent)
	require.NoError(t, err)

	// Default + 10 mention cap = 11 total agents
	assert.LessOrEqual(t, len(plan.Agents), 11, "should respect mention cap")
	assert.Equal(t, "agent-00", plan.Agents[0].Slug, "default should be primary")
}

func TestDeduplicateAgentsByID(t *testing.T) {
	a := &store.Agent{ID: "1", Slug: "alpha"}
	b := &store.Agent{ID: "2", Slug: "beta"}

	result := deduplicateAgentsByID([]*store.Agent{a, b, a, b, a})
	assert.Len(t, result, 2)
	assert.Equal(t, "alpha", result[0].Slug)
	assert.Equal(t, "beta", result[1].Slug)
}

func TestResolveRoutingAgents_WrappedMentionsKeepAgentRoutingUnchanged(t *testing.T) {
	alpha := makeAgent("id-alpha", "alpha")
	foo := makeAgent("id-foo", "foo")
	lister := &mockAgentLister{agents: []store.Agent{alpha, foo}}

	t.Run("wrapped agent mentions do not route when no default", func(t *testing.T) {
		plan, err := resolveRoutingAgents(context.Background(), lister, "proj-1",
			`(@foo) **@foo** "@foo" FYI:@foo`, nil)
		require.NoError(t, err)
		assert.Empty(t, plan.Agents)
		assert.Empty(t, plan.MentionNames)
		assert.Empty(t, plan.HumanMentionNames, "agent slugs are still excluded from human mention candidates")
	})

	t.Run("wrapped agent mentions do not fan out alongside default, wrapped human names still collected", func(t *testing.T) {
		plan, err := resolveRoutingAgents(context.Background(), lister, "proj-1",
			"check (@alice-smith), **@bob-jones**, and (**@foo**); ignore `(@carol)`", agentPtr(alpha))
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha"}, slugs(plan.Agents))
		assert.Empty(t, plan.MentionNames)
		assert.Equal(t, []string{"alice-smith", "bob-jones"}, plan.HumanMentionNames)
	})
}

func TestResolveRoutingAgentsWithOptions_CodeSpanMentions(t *testing.T) {
	alpha := makeAgent("id-alpha", "alpha")
	foo := makeAgent("id-foo", "foo")
	lister := &mockAgentLister{agents: []store.Agent{alpha, foo}}

	t.Run("flag off ignores standalone code-span mention", func(t *testing.T) {
		plan, err := resolveRoutingAgentsWithOptions(context.Background(), lister, "proj-1",
			"`@foo` please check with `@jane@example.com`", agentPtr(alpha), messages.MentionOptions{CodeSpanMentions: false})
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha"}, slugs(plan.Agents))
		assert.Empty(t, plan.MentionNames)
		assert.Empty(t, plan.HumanMentionNames)
	})

	t.Run("flag on promotes leading code-span mention override and human code-span mention", func(t *testing.T) {
		plan, err := resolveRoutingAgentsWithOptions(context.Background(), lister, "proj-1",
			"`@foo` please check with `@jane@example.com` and ignore `` `@alpha` ``", agentPtr(alpha), messages.MentionOptions{CodeSpanMentions: true})
		require.NoError(t, err)
		assert.Equal(t, []string{"foo"}, slugs(plan.Agents), "leading `@foo` should override default alpha")
		assert.Equal(t, []string{"foo", "jane@example.com"}, plan.MentionNames)
		assert.Equal(t, []string{"jane@example.com"}, plan.HumanMentionNames)
	})

	t.Run("flag on does not promote multi-token or slash code spans", func(t *testing.T) {
		plan, err := resolveRoutingAgentsWithOptions(context.Background(), lister, "proj-1",
			"`@foo please run` and `@playwright/test`", agentPtr(alpha), messages.MentionOptions{CodeSpanMentions: true})
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha"}, slugs(plan.Agents))
		assert.Empty(t, plan.MentionNames)
	})
}

func TestResolveRoutingAgents_LeadingHumanMention(t *testing.T) {
	alpha := makeAgent("id-alpha", "alpha")
	foo := makeAgent("id-foo", "foo")
	bar := makeAgent("id-bar", "bar")
	lister := &mockAgentLister{agents: []store.Agent{alpha, foo, bar}}

	humans := []chatMemberEntry{
		{ID: "u-alice", Kind: "user", DisplayName: "Alice Smith", Email: "alice@example.com"},
		{ID: "u-alice-2", Kind: "user", DisplayName: "Alice Smith", Email: "alice2@example.com"},
		{ID: "u-bob", Kind: "user", DisplayName: "Bob Jones", Email: "bob@example.com"},
		{ID: "u-foo", Kind: "user", DisplayName: "foo", Email: "foo-human@example.com"},
	}

	tests := []struct {
		name              string
		content           string
		defaultAgent      *store.Agent
		mentionOpts       messages.MentionOptions
		senderUserID      string
		wantSlugs         []string
		wantEmpty         bool
		wantLeadingHuman  bool
		wantHumanLoaderOn bool
	}{
		{
			name:              "leading human mention by email local part skips default",
			content:           "@alice can you check this",
			defaultAgent:      agentPtr(alpha),
			wantEmpty:         true,
			wantLeadingHuman:  true,
			wantHumanLoaderOn: true,
		},
		{
			name:              "leading human mention by hyphenated display name skips default",
			content:           "@alice-smith can you check this",
			defaultAgent:      agentPtr(alpha),
			wantEmpty:         true,
			wantLeadingHuman:  true,
			wantHumanLoaderOn: true,
		},
		{
			name:              "leading human mention by full email skips default",
			content:           "@alice@example.com can you check this",
			defaultAgent:      agentPtr(alpha),
			wantEmpty:         true,
			wantLeadingHuman:  true,
			wantHumanLoaderOn: true,
		},
		{
			name:              "leading human mention with later agent mention skips default and keeps agent",
			content:           "@alice can you check this with @foo and @bar",
			defaultAgent:      agentPtr(alpha),
			wantSlugs:         []string{"foo", "bar"},
			wantLeadingHuman:  true,
			wantHumanLoaderOn: true,
		},
		{
			name:              "leading human mention with later mention of default agent keeps explicit default",
			content:           "@alice please review what @alpha wrote",
			defaultAgent:      agentPtr(alpha),
			wantSlugs:         []string{"alpha"},
			wantLeadingHuman:  true,
			wantHumanLoaderOn: true,
		},
		{
			name:              "leading agent mention takes precedence over matching human name",
			content:           "@foo hello",
			defaultAgent:      agentPtr(alpha),
			wantSlugs:         []string{"foo"},
			wantLeadingHuman:  false,
			wantHumanLoaderOn: false,
		},
		{
			name:              "mid-message human mention still routes to default",
			content:           "can @alice check this",
			defaultAgent:      agentPtr(alpha),
			wantSlugs:         []string{"alpha"},
			wantLeadingHuman:  false,
			wantHumanLoaderOn: false,
		},
		{
			name:              "mid-message human mention with agent mention routes to default plus agent",
			content:           "can @alice and @foo check this",
			defaultAgent:      agentPtr(alpha),
			wantSlugs:         []string{"alpha", "foo"},
			wantLeadingHuman:  false,
			wantHumanLoaderOn: false,
		},
		{
			name:              "leading unresolvable mention still routes to default",
			content:           "@nobody hello",
			defaultAgent:      agentPtr(alpha),
			wantSlugs:         []string{"alpha"},
			wantLeadingHuman:  false,
			wantHumanLoaderOn: true,
		},
		{
			name:              "leading unresolvable mention with later agent routes to default plus agent",
			content:           "@nobody hello @foo",
			defaultAgent:      agentPtr(alpha),
			wantSlugs:         []string{"alpha", "foo"},
			wantLeadingHuman:  false,
			wantHumanLoaderOn: true,
		},
		{
			name:              "code-span leading human mention skips default when enabled",
			content:           "`@alice` can you check this",
			defaultAgent:      agentPtr(alpha),
			mentionOpts:       messages.MentionOptions{CodeSpanMentions: true},
			wantEmpty:         true,
			wantLeadingHuman:  true,
			wantHumanLoaderOn: true,
		},
		{
			name:              "plain message without mentions does not call human loader",
			content:           "hello world",
			defaultAgent:      agentPtr(alpha),
			wantSlugs:         []string{"alpha"},
			wantLeadingHuman:  false,
			wantHumanLoaderOn: false,
		},
		{
			name:              "leading self-mention does not skip default",
			content:           "@bob note to self",
			defaultAgent:      agentPtr(alpha),
			senderUserID:      "u-bob",
			wantSlugs:         []string{"alpha"},
			wantLeadingHuman:  false,
			wantHumanLoaderOn: true,
		},
		{
			name:              "leading mention matching both sender and another human still skips default",
			content:           "@alice-smith can you check this",
			defaultAgent:      agentPtr(alpha),
			senderUserID:      "u-alice",
			wantEmpty:         true,
			wantLeadingHuman:  true,
			wantHumanLoaderOn: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			plan, err := resolveRoutingAgentsWithConfig(context.Background(), lister, "proj-1", tt.content, tt.defaultAgent, routingResolveOptions{
				MentionOptions: tt.mentionOpts,
				SenderUserID:   tt.senderUserID,
				HumanMembers: func() []chatMemberEntry {
					called = true
					return humans
				},
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantLeadingHuman, plan.LeadingHumanMention, "LeadingHumanMention")
			assert.Equal(t, tt.wantHumanLoaderOn, called, "HumanMembers lazy loader invocation")
			if tt.wantEmpty {
				assert.Empty(t, plan.Agents, "expected no agents")
			} else {
				assert.Equal(t, tt.wantSlugs, slugs(plan.Agents), "agent slugs")
			}
		})
	}
}

func TestResolveRoutingAgents_KeepDefaultPrimary(t *testing.T) {
	alpha := makeAgent("id-alpha", "alpha")
	beta := makeAgent("id-beta", "beta")
	gamma := makeAgent("id-gamma", "gamma")
	lister := &mockAgentLister{agents: []store.Agent{alpha, beta, gamma}}

	t.Run("leading mention of another agent keeps default primary", func(t *testing.T) {
		plan, err := resolveRoutingAgentsWithConfig(context.Background(), lister, "proj-1", "@beta please review", agentPtr(alpha), routingResolveOptions{
			KeepDefaultPrimary: true,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha", "beta"}, slugs(plan.Agents))
		assert.True(t, plan.PrimaryIsDefault)
	})

	t.Run("leading mention of default agent deduplicates cleanly", func(t *testing.T) {
		plan, err := resolveRoutingAgentsWithConfig(context.Background(), lister, "proj-1", "@alpha @gamma check this", agentPtr(alpha), routingResolveOptions{
			KeepDefaultPrimary: true,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha", "gamma"}, slugs(plan.Agents))
		assert.True(t, plan.PrimaryIsDefault)
	})

	t.Run("nil default agent falls back to mentioned agents", func(t *testing.T) {
		plan, err := resolveRoutingAgentsWithConfig(context.Background(), lister, "proj-1", "@beta hello", nil, routingResolveOptions{
			KeepDefaultPrimary: true,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"beta"}, slugs(plan.Agents))
		assert.False(t, plan.PrimaryIsDefault)
	})
}

func joinStrings(ss []string) string {
	result := ""
	for i, s := range ss {
		if i > 0 {
			result += " "
		}
		result += s
	}
	return result
}
