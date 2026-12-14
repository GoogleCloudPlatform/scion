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

package versionskew

import (
	"context"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

const (
	// DefaultHealthSummaryLimit caps the skewed agent rows returned by the
	// health summary. The visible total is still reported.
	DefaultHealthSummaryLimit = 50

	// DefaultHealthSummaryPageSize is the store page size used while listing
	// running agents for the version-skew section.
	DefaultHealthSummaryPageSize = 200

	// DefaultHealthSummaryScanLimit bounds how many running agents one summary
	// reads from the store. Past it the section is marked scan_limited / truncated.
	DefaultHealthSummaryScanLimit = 2000

	// ExpectedSourceHub indicates the agent's reported runtime was compared
	// against the fleet hub version (HealthSummaryHub.Version).
	ExpectedSourceHub = "hub"

	// ExpectedSourceBroker indicates the agent's reported runtime was compared
	// against its runtime broker's version (used when the hub fleet has no
	// single known version, such as during a rolling hub upgrade).
	ExpectedSourceBroker = "broker"

	// MismatchFieldImageVersion names a mismatch on reportedRuntime.imageVersion.
	MismatchFieldImageVersion = "image_version"

	// MismatchFieldImageRevision names a mismatch on reportedRuntime.imageRevision.
	MismatchFieldImageRevision = "image_revision"

	// MismatchFieldSciontoolVersion names a mismatch on reportedRuntime.sciontoolVersion.
	MismatchFieldSciontoolVersion = "sciontool_version"

	hubVersionMixed = "mixed"
)

// HealthSummaryAgentVersionSkew is the caller-scoped agent version skew
// section of GET /api/v1/admin/health/summary (ptone/scion#6858). It lists
// active running agents whose reported image or sciontool build differs from
// the expected hub or broker build among agents the caller may read. Two
// callers can see different lists; the section never changes overall status.
type HealthSummaryAgentVersionSkew struct {
	// Unavailable is true when running agents could not be listed while
	// hub.agent_version_skew_visibility is enabled.
	Unavailable bool `json:"unavailable,omitempty"`
	// Items lists skewed running agents visible to the caller, capped at
	// DefaultHealthSummaryLimit. Never null unless Unavailable is true.
	Items []HealthAgentVersionSkew `json:"items"`
	// Total is the number of skewed running agents visible to the caller among
	// the rows scanned. When ScanLimited is true it is a lower bound.
	Total int `json:"total"`
	// Truncated is true when Total exceeds len(Items), or when ScanLimited is true.
	Truncated bool `json:"truncated"`
	// ScanLimited is true when the store held more running agents than one
	// summary reads.
	ScanLimited bool `json:"scan_limited"`
}

// HealthAgentVersionSkew is one active running agent whose reported runtime
// build differs from the expected build.
type HealthAgentVersionSkew struct {
	AgentID          string   `json:"agent_id"`
	AgentName        string   `json:"agent_name"`
	AgentSlug        string   `json:"agent_slug"`
	ProjectID        string   `json:"project_id"`
	ProjectSlug      string   `json:"project_slug"`
	BrokerID         string   `json:"broker_id,omitempty"`
	ExpectedVersion  string   `json:"expected_version"`
	ExpectedSource   string   `json:"expected_source"`
	ImageVersion     string   `json:"image_version,omitempty"`
	ImageRevision    string   `json:"image_revision,omitempty"`
	SciontoolVersion string   `json:"sciontool_version,omitempty"`
	MismatchedFields []string `json:"mismatched_fields"`
}

// HealthSummaryInput provides store, authorization, and version inputs for
// BuildHealthSummary.
type HealthSummaryInput struct {
	// ListRunningAgents fetches one page of non-deleted running agents.
	ListRunningAgents func(ctx context.Context, opts store.ListOptions) (*store.ListResult[store.Agent], error)
	// FilterReadable filters agents down to those the caller is authorized to read.
	FilterReadable func(ctx context.Context, agents []store.Agent) ([]store.Agent, error)
	// ResolveProjectSlugs maps project IDs to slugs for the final capped items.
	// Optional; if nil, ProjectSlug is left empty.
	ResolveProjectSlugs func(ctx context.Context, projectIDs []string) map[string]string
	// HubVersion is the fleet hub version (HealthSummaryHub.Version).
	HubVersion string
	// BrokerVersions maps RuntimeBrokerID to normalized broker build token.
	BrokerVersions map[string]string
	// Limit caps Items (defaults to DefaultHealthSummaryLimit when <= 0).
	Limit int
	// PageSize is the store list page size (defaults to DefaultHealthSummaryPageSize when <= 0).
	PageSize int
	// ScanLimit bounds how many running agents are scanned (defaults to DefaultHealthSummaryScanLimit when <= 0).
	ScanLimit int
}

// NormalizeBuildToken bounds and normalizes a build token for version-skew
// comparison. Empty, whitespace-only, non-printable, "dev", and "unknown"
// tokens normalize to "" (treated as unknown, never false-positive).
func NormalizeBuildToken(v string) string {
	v = strings.TrimSpace(BoundedPrintable(v, MaxVersionTokenBytes))
	if v == "" || strings.EqualFold(v, "dev") || strings.EqualFold(v, "unknown") {
		return ""
	}
	return v
}

// ResolveExpectedVersion chooses the expected build token for an agent:
// the fleet hub version when it is a single known version, otherwise the
// agent's broker version when known. Returns ("", "") when no single known
// version is available.
func ResolveExpectedVersion(hubVersion string, brokerVersions map[string]string, brokerID string) (string, string) {
	if hubVersion != hubVersionMixed {
		if hv := NormalizeBuildToken(hubVersion); hv != "" {
			return hv, ExpectedSourceHub
		}
	}
	if brokerID != "" && len(brokerVersions) > 0 {
		if bv := NormalizeBuildToken(brokerVersions[brokerID]); bv != "" {
			return bv, ExpectedSourceBroker
		}
	}
	return "", ""
}

// CompareReportedRuntime compares an agent's reported runtime provenance
// against expectedVersion using version.CompareBuild semantics.
//
// Image provenance follows version.Short()'s precedence: when imageVersion is
// present (a tagged release build), imageVersion is compared; otherwise when
// imageRevision is present (a commit-stamped build), imageRevision is compared
// (shortened to 8 characters when expectedVersion is a short token).
// sciontoolVersion is always compared independently so host-mounted binary
// drift is distinguished from image rootfs drift.
//
// Nil or unreported/unknown/dev fields are treated as unknown and never
// produce a mismatch.
func CompareReportedRuntime(expectedVersion string, reported *api.AgentReportedRuntime) []string {
	expected := NormalizeBuildToken(expectedVersion)
	if expected == "" || reported == nil {
		return nil
	}

	var mismatched []string
	imgVer := NormalizeBuildToken(reported.ImageVersion)
	imgRev := NormalizeBuildToken(reported.ImageRevision)
	toolVer := NormalizeBuildToken(reported.SciontoolVersion)

	if imgVer != "" {
		if version.CompareBuild(expected, imgVer) == version.BuildMatchDifferent {
			mismatched = append(mismatched, MismatchFieldImageVersion)
		}
	} else if imgRev != "" {
		revToken := imgRev
		if len(revToken) > 8 && len(expected) <= 8 {
			revToken = revToken[:8]
		}
		if version.CompareBuild(expected, revToken) == version.BuildMatchDifferent {
			mismatched = append(mismatched, MismatchFieldImageRevision)
		}
	}

	if toolVer != "" {
		if version.CompareBuild(expected, toolVer) == version.BuildMatchDifferent {
			mismatched = append(mismatched, MismatchFieldSciontoolVersion)
		}
	}

	return mismatched
}

// BuildHealthSummary builds the caller-scoped agent_version_skew section of
// the health summary.
func BuildHealthSummary(ctx context.Context, in HealthSummaryInput) (*HealthSummaryAgentVersionSkew, error) {
	out := &HealthSummaryAgentVersionSkew{
		Items: []HealthAgentVersionSkew{},
	}
	if in.ListRunningAgents == nil || in.FilterReadable == nil {
		return out, nil
	}

	limit := in.Limit
	if limit < 1 {
		limit = DefaultHealthSummaryLimit
	}
	pageSize := in.PageSize
	if pageSize < 1 {
		pageSize = DefaultHealthSummaryPageSize
	}
	scanLimit := in.ScanLimit
	if scanLimit < 1 {
		scanLimit = DefaultHealthSummaryScanLimit
	}

	type candidate struct {
		agent           store.Agent
		expectedVersion string
		expectedSource  string
		mismatched      []string
	}

	var candidates []candidate
	var candidateAgents []store.Agent

	scanned := 0
	opts := store.ListOptions{Limit: pageSize, SkipTotalCount: true}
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
				out.ScanLimited = true
				out.Truncated = true
				break
			}
			scanned++
			ag := page.Items[i]
			if !ag.DeletedAt.IsZero() || ag.Phase != string(state.PhaseRunning) || ag.ReportedRuntime == nil {
				continue
			}
			expectedVer, expectedSrc := ResolveExpectedVersion(in.HubVersion, in.BrokerVersions, ag.RuntimeBrokerID)
			if expectedVer == "" {
				continue
			}
			mismatched := CompareReportedRuntime(expectedVer, ag.ReportedRuntime)
			if len(mismatched) == 0 {
				continue
			}
			candidates = append(candidates, candidate{
				agent:           ag,
				expectedVersion: expectedVer,
				expectedSource:  expectedSrc,
				mismatched:      mismatched,
			})
			candidateAgents = append(candidateAgents, ag)
		}
		if out.ScanLimited {
			break
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		if scanned >= scanLimit {
			out.ScanLimited = true
			out.Truncated = true
			break
		}
		opts.Cursor = page.NextCursor
	}

	if len(candidates) == 0 {
		return out, nil
	}

	readable, err := in.FilterReadable(ctx, candidateAgents)
	if err != nil {
		return nil, err
	}
	allowedIDs := make(map[string]bool, len(readable))
	for i := range readable {
		allowedIDs[readable[i].ID] = true
	}

	visible := make([]candidate, 0, len(readable))
	for _, c := range candidates {
		if allowedIDs[c.agent.ID] {
			visible = append(visible, c)
		}
	}

	sort.SliceStable(visible, func(i, j int) bool {
		if visible[i].agent.ProjectID != visible[j].agent.ProjectID {
			return visible[i].agent.ProjectID < visible[j].agent.ProjectID
		}
		li, lj := agentSortKey(visible[i].agent), agentSortKey(visible[j].agent)
		if li != lj {
			return li < lj
		}
		return visible[i].agent.ID < visible[j].agent.ID
	})

	out.Total = len(visible)
	if len(visible) > limit {
		visible = visible[:limit]
		out.Truncated = true
	}

	var slugs map[string]string
	if in.ResolveProjectSlugs != nil && len(visible) > 0 {
		projectIDs := make([]string, 0, len(visible))
		seenProject := make(map[string]bool, len(visible))
		for _, c := range visible {
			if c.agent.ProjectID != "" && !seenProject[c.agent.ProjectID] {
				seenProject[c.agent.ProjectID] = true
				projectIDs = append(projectIDs, c.agent.ProjectID)
			}
		}
		slugs = in.ResolveProjectSlugs(ctx, projectIDs)
	}

	for _, c := range visible {
		item := HealthAgentVersionSkew{
			AgentID:          c.agent.ID,
			AgentName:        c.agent.Name,
			AgentSlug:        c.agent.Slug,
			ProjectID:        c.agent.ProjectID,
			ProjectSlug:      slugs[c.agent.ProjectID],
			BrokerID:         c.agent.RuntimeBrokerID,
			ExpectedVersion:  c.expectedVersion,
			ExpectedSource:   c.expectedSource,
			ImageVersion:     NormalizeBuildToken(c.agent.ReportedRuntime.ImageVersion),
			ImageRevision:    NormalizeBuildToken(c.agent.ReportedRuntime.ImageRevision),
			SciontoolVersion: NormalizeBuildToken(c.agent.ReportedRuntime.SciontoolVersion),
			MismatchedFields: c.mismatched,
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func agentSortKey(a store.Agent) string {
	if a.Slug != "" {
		return a.Slug
	}
	return a.Name
}
