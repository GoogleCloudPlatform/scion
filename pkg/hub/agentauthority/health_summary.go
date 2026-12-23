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

// Package agentauthority builds the caller-scoped agent_authority section of
// GET /api/v1/admin/health/summary: running agents that have lost authority
// because their delegation chain is orphaned or revoked.
package agentauthority

import (
	"context"
	"sort"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// DefaultLimit caps the agent rows returned. The total is still reported.
	DefaultLimit = 50
	// DefaultPageSize is the store page size used while listing running agents.
	DefaultPageSize = 200
	// DefaultScanLimit bounds how many running agents one summary reads. Past
	// it the section is marked scan_limited and truncated.
	DefaultScanLimit = 2000
)

// HealthSummary is the agent_authority section of the health summary. It
// lists running agents whose authority is orphaned or revoked among the
// agents the caller may read, so two callers can see different lists. It is
// warning-only and never changes the overall status.
type HealthSummary struct {
	// Unavailable is true when running agents could not be listed.
	Unavailable bool `json:"unavailable,omitempty"`
	// Items lists affected running agents visible to the caller, capped at
	// DefaultLimit. Never null unless Unavailable is true.
	Items []HealthAgent `json:"items"`
	// Total is the number of affected running agents visible to the caller
	// among the rows scanned. When ScanLimited is true it is a lower bound.
	Total int `json:"total"`
	// Truncated is true when Total exceeds len(Items), or ScanLimited is true.
	Truncated bool `json:"truncated"`
	// ScanLimited is true when the store held more running agents than one
	// summary reads.
	ScanLimited bool `json:"scan_limited"`
}

// HealthAgent is one running agent that lost authority.
type HealthAgent struct {
	AgentID     string `json:"agent_id"`
	AgentName   string `json:"agent_name"`
	AgentSlug   string `json:"agent_slug"`
	ProjectID   string `json:"project_id"`
	ProjectSlug string `json:"project_slug"`
	// State is orphaned or revoked.
	State string `json:"state"`
	Cause string `json:"cause,omitempty"`
	// AncestorKind, AncestorID and AncestorSlug name the principal the
	// cause names. They are set only when the caller may read that
	// principal; the ID is empty otherwise.
	AncestorKind    string `json:"ancestor_kind,omitempty"`
	AncestorID      string `json:"ancestor_id,omitempty"`
	AncestorSlug    string `json:"ancestor_slug,omitempty"`
	AncestorDeleted bool   `json:"ancestor_deleted,omitempty"`
}

// Input provides the store and authorization inputs for Build.
type Input struct {
	// ListRunningAgents fetches one page of non-deleted running agents.
	ListRunningAgents func(ctx context.Context, opts store.ListOptions) (*store.ListResult[store.Agent], error)
	// FilterReadable filters agents down to those the caller may read.
	FilterReadable func(ctx context.Context, agents []store.Agent) ([]store.Agent, error)
	// Authority returns an agent's authority state as the caller may see
	// it, or nil when it cannot be computed.
	Authority func(ctx context.Context, agent *store.Agent) *api.AgentAuthority
	// ResolveProjectSlugs maps project IDs to slugs. Optional.
	ResolveProjectSlugs func(ctx context.Context, projectIDs []string) map[string]string
	// Limit, PageSize and ScanLimit default to the package constants when <= 0.
	Limit     int
	PageSize  int
	ScanLimit int
}

// Build builds the agent_authority section. Only agents in phase running are
// examined: a stopped agent with broken authority is listed by the orphaned
// agents report instead.
func Build(ctx context.Context, in Input) (*HealthSummary, error) {
	out := &HealthSummary{Items: []HealthAgent{}}
	if in.ListRunningAgents == nil || in.FilterReadable == nil || in.Authority == nil {
		return out, nil
	}
	limit, pageSize, scanLimit := in.Limit, in.PageSize, in.ScanLimit
	if limit < 1 {
		limit = DefaultLimit
	}
	if pageSize < 1 {
		pageSize = DefaultPageSize
	}
	if scanLimit < 1 {
		scanLimit = DefaultScanLimit
	}

	var running []store.Agent
	scanned := 0
	opts := store.ListOptions{Limit: pageSize, SkipTotalCount: true}
scan:
	for {
		page, err := in.ListRunningAgents(ctx, opts)
		if err != nil {
			return nil, err
		}
		if page == nil {
			break
		}
		for i := range page.Items {
			if scanned >= scanLimit {
				out.ScanLimited, out.Truncated = true, true
				break scan
			}
			scanned++
			ag := page.Items[i]
			if !ag.DeletedAt.IsZero() || ag.Phase != string(state.PhaseRunning) {
				continue
			}
			running = append(running, ag)
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		if scanned >= scanLimit {
			out.ScanLimited, out.Truncated = true, true
			break
		}
		opts.Cursor = page.NextCursor
	}
	if len(running) == 0 {
		return out, nil
	}

	readable, err := in.FilterReadable(ctx, running)
	if err != nil {
		return nil, err
	}

	var items []HealthAgent
	for i := range readable {
		ag := &readable[i]
		auth := in.Authority(ctx, ag)
		if !auth.Flagged() {
			continue
		}
		item := HealthAgent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			AgentSlug: ag.Slug,
			ProjectID: ag.ProjectID,
			State:     auth.State,
			Cause:     auth.Cause,
		}
		if p := auth.Principal; p != nil && p.ID != "" {
			item.AncestorKind = p.Kind
			item.AncestorID = p.ID
			item.AncestorSlug = p.Slug
			item.AncestorDeleted = p.Deleted
		}
		items = append(items, item)
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].ProjectID != items[j].ProjectID {
			return items[i].ProjectID < items[j].ProjectID
		}
		if items[i].AgentSlug != items[j].AgentSlug {
			return items[i].AgentSlug < items[j].AgentSlug
		}
		return items[i].AgentID < items[j].AgentID
	})
	out.Total = len(items)
	if len(items) > limit {
		items = items[:limit]
		out.Truncated = true
	}
	if in.ResolveProjectSlugs != nil && len(items) > 0 {
		var ids []string
		seen := map[string]bool{}
		for _, it := range items {
			if it.ProjectID != "" && !seen[it.ProjectID] {
				seen[it.ProjectID] = true
				ids = append(ids, it.ProjectID)
			}
		}
		slugs := in.ResolveProjectSlugs(ctx, ids)
		for i := range items {
			items[i].ProjectSlug = slugs[items[i].ProjectID]
		}
	}
	if items != nil {
		out.Items = items
	}
	return out, nil
}
