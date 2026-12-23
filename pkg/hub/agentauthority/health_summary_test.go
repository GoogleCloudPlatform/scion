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

package agentauthority

import (
	"context"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func agentRow(id, phase string) store.Agent {
	return store.Agent{ID: id, Slug: "slug-" + id, Name: "name-" + id, ProjectID: "p1", Phase: phase}
}

func listOnePage(agents ...store.Agent) func(context.Context, store.ListOptions) (*store.ListResult[store.Agent], error) {
	return func(_ context.Context, _ store.ListOptions) (*store.ListResult[store.Agent], error) {
		return &store.ListResult[store.Agent]{Items: agents}, nil
	}
}

func allReadable(_ context.Context, a []store.Agent) ([]store.Agent, error) { return a, nil }

func TestBuild_OnlyRunningFlaggedAgents(t *testing.T) {
	deleted := agentRow("deleted", "running")
	deleted.DeletedAt = time.Now()
	states := map[string]*api.AgentAuthority{
		"orphaned": {State: api.AgentAuthorityOrphaned, Cause: api.AgentAuthorityCauseDelegatorDeleted,
			Principal: &api.AgentAuthorityPrincipal{Kind: "agent", ID: "anc-1", Slug: "old-parent", Deleted: true}},
		"revoked": {State: api.AgentAuthorityRevoked, Cause: "user_delete_cascade",
			Principal: &api.AgentAuthorityPrincipal{Kind: "user", Deleted: true}},
		"live":      {State: api.AgentAuthorityLive},
		"stopped":   {State: api.AgentAuthorityOrphaned},
		"deleted":   {State: api.AgentAuthorityOrphaned},
		"nil-state": nil,
	}
	sec, err := Build(context.Background(), Input{
		ListRunningAgents: listOnePage(
			agentRow("orphaned", "running"), agentRow("revoked", "running"), agentRow("live", "running"),
			agentRow("stopped", "stopped"), deleted, agentRow("nil-state", "running"),
		),
		FilterReadable: allReadable,
		Authority:      func(_ context.Context, a *store.Agent) *api.AgentAuthority { return states[a.ID] },
		ResolveProjectSlugs: func(context.Context, []string) map[string]string {
			return map[string]string{"p1": "proj"}
		},
	})
	require.NoError(t, err)
	require.Len(t, sec.Items, 2, "only running, flagged agents")
	assert.Equal(t, 2, sec.Total)
	assert.False(t, sec.Truncated)

	byID := map[string]HealthAgent{}
	for _, it := range sec.Items {
		byID[it.AgentID] = it
	}
	o := byID["orphaned"]
	assert.Equal(t, "proj", o.ProjectSlug)
	assert.Equal(t, "anc-1", o.AncestorID)
	assert.Equal(t, "old-parent", o.AncestorSlug)
	assert.True(t, o.AncestorDeleted)
	r := byID["revoked"]
	assert.Empty(t, r.AncestorID, "a redacted principal names no ancestor")
	assert.Empty(t, r.AncestorKind)
}

func TestBuild_OnlyReadableAgents(t *testing.T) {
	sec, err := Build(context.Background(), Input{
		ListRunningAgents: listOnePage(agentRow("mine", "running"), agentRow("theirs", "running")),
		FilterReadable: func(_ context.Context, a []store.Agent) ([]store.Agent, error) {
			var out []store.Agent
			for _, ag := range a {
				if ag.ID == "mine" {
					out = append(out, ag)
				}
			}
			return out, nil
		},
		Authority: func(context.Context, *store.Agent) *api.AgentAuthority {
			return &api.AgentAuthority{State: api.AgentAuthorityOrphaned}
		},
	})
	require.NoError(t, err)
	require.Len(t, sec.Items, 1)
	assert.Equal(t, "mine", sec.Items[0].AgentID)
}

func TestBuild_LimitAndScanLimit(t *testing.T) {
	var agents []store.Agent
	for _, id := range []string{"a", "b", "c", "d"} {
		agents = append(agents, agentRow(id, "running"))
	}
	flagged := func(context.Context, *store.Agent) *api.AgentAuthority {
		return &api.AgentAuthority{State: api.AgentAuthorityRevoked}
	}
	sec, err := Build(context.Background(), Input{
		ListRunningAgents: listOnePage(agents...), FilterReadable: allReadable, Authority: flagged, Limit: 2,
	})
	require.NoError(t, err)
	assert.Len(t, sec.Items, 2)
	assert.Equal(t, 4, sec.Total)
	assert.True(t, sec.Truncated)
	assert.False(t, sec.ScanLimited)

	sec, err = Build(context.Background(), Input{
		ListRunningAgents: listOnePage(agents...), FilterReadable: allReadable, Authority: flagged, ScanLimit: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, sec.Total)
	assert.True(t, sec.ScanLimited)
	assert.True(t, sec.Truncated)
}

func TestBuild_ListErrorIsReturned(t *testing.T) {
	_, err := Build(context.Background(), Input{
		ListRunningAgents: func(context.Context, store.ListOptions) (*store.ListResult[store.Agent], error) {
			return nil, assert.AnError
		},
		FilterReadable: allReadable,
		Authority:      func(context.Context, *store.Agent) *api.AgentAuthority { return nil },
	})
	require.ErrorIs(t, err, assert.AnError)
}
