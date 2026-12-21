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
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/avatars"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Agent list views selected by the "view" query parameter of
// GET /api/v1/agents and GET /api/v1/projects/{id}/agents.
const (
	agentListViewFull    = "full"
	agentListViewCompact = "compact"
)

// agentListIncludeCapabilities is the include= value that adds each item's
// resolvedHarness and harnessCapabilities to a full-view agent list
// (ptone/scion#8227).
const agentListIncludeCapabilities = "capabilities"

// agentListIncludeDecisions is the include= value that adds each item's
// aggregate pending-question (decision) state to a full-view agent list
// (ptone/scion#11695).
const agentListIncludeDecisions = "decisions"

// agentListIncludes selects optional per-item enrichments on full-view agent
// list responses.
type agentListIncludes struct {
	authority    bool
	capabilities bool
	decisions    bool
}

func agentListQueryIncludes(query url.Values, token string) bool {
	for _, v := range query["include"] {
		for _, part := range strings.Split(v, ",") {
			if strings.TrimSpace(part) == token {
				return true
			}
		}
	}
	return false
}

func agentListIncludesCapabilities(query url.Values) bool {
	return agentListQueryIncludes(query, agentListIncludeCapabilities)
}

func agentListIncludesDecisions(query url.Values) bool {
	return agentListQueryIncludes(query, agentListIncludeDecisions)
}

func parseAgentListIncludes(query url.Values) agentListIncludes {
	return agentListIncludes{
		authority:    agentListIncludesAuthority(query),
		capabilities: agentListIncludesCapabilities(query),
		decisions:    agentListIncludesDecisions(query),
	}
}

// AgentCompactItem is one agent in a view=compact agent list: the fields a
// graph or tree consumer needs (identity, project, status, detail message,
// lineage, messaging mode, creator) plus the same per-item capabilities and
// messageability and deletion view the full view carries. It deliberately
// has no appliedConfig: the only value taken from the applied configuration
// is CreatorName.
//
// Message, the agent's detail status message, has the same type and tag as
// the full item's field (store.Agent.Message) and is copied from the same
// full item, so compact emits exactly what full emits for every caller,
// including omitting it when empty.
//
// The JSON key set is fixed by TestAgentCompactView_KeySetIsAllowlist.
type AgentCompactItem struct {
	ID              string            `json:"id"`
	Slug            string            `json:"slug"`
	Name            string            `json:"name"`
	Template        string            `json:"template,omitempty"`
	ProjectID       string            `json:"projectId"`
	Project         string            `json:"project,omitempty"`
	ProjectSlug     string            `json:"projectSlug,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	Phase           string            `json:"phase,omitempty"`
	Activity        string            `json:"activity,omitempty"`
	SuspendReason   string            `json:"suspendReason,omitempty"`
	SuspendPolicy   string            `json:"suspendPolicy,omitempty"`
	ContainerStatus string            `json:"containerStatus,omitempty"`
	Message         string            `json:"message,omitempty"`
	MessageMode     string            `json:"messageMode"`
	Ancestry        []string          `json:"ancestry,omitempty"`
	CreatedBy       string            `json:"createdBy,omitempty"`
	CreatorName     string            `json:"creatorName,omitempty"`
	Created         time.Time         `json:"created"`
	Updated         time.Time         `json:"updated"`
	// LastActivityEvent is always emitted, as 0001-01-01T00:00:00Z when
	// unset, exactly like the full view.
	LastActivityEvent time.Time     `json:"lastActivityEvent"`
	Cap               *Capabilities `json:"_capabilities,omitempty"`
	// Messageability has the same type and tag as the full item's field and
	// is copied as is, so compact emits exactly what full emits for any
	// value. It is set only where the full view sets it (the global
	// endpoint).
	Messageability interface{} `json:"_messageability,omitempty"`
	// Deletion has the same type and tag as the full item's field (always
	// emitted, an explicit null when no delete is active or failed) and is
	// copied as is, so a graph loaded from the compact view shows the
	// same deletion state as one loaded from the full view.
	Deletion *store.DeletionInfo `json:"deletion"`
	// HarnessConfig, Harness, HarnessVendor and ModelSize have the same types
	// and tags as the full item's fields and are copied from it, so compact
	// emits exactly what full emits, including omitting them when empty.
	HarnessConfig string                     `json:"harnessConfig,omitempty"`
	Harness       string                     `json:"harness,omitempty"`
	HarnessVendor string                     `json:"harnessVendor,omitempty"`
	ModelSize     string                     `json:"modelSize,omitempty"`
	Avatar        *store.ResolvedAgentAvatar `json:"avatar,omitempty"`
}

// listAgentsCompactResponse is ListAgentsResponse with its agents replaced
// by compact items. The outer Agents field shadows the embedded one, so
// every other response field (nextCursor, totalCount, sort, dir, complete,
// stats, serverTime, _capabilities) is serialized from the very same value
// the full view would have written.
//
// This relies on ListAgentsResponse having no MarshalJSON method: one would
// be promoted onto this type and override the compact Agents field.
// TestAgentCompactView_ListAgentsResponseHasNoMarshalJSON fails if one is
// added.
type listAgentsCompactResponse struct {
	Agents []AgentCompactItem `json:"agents"`
	ListAgentsResponse
}

// toCompact maps one fully built full-view list item (capabilities,
// redaction, messageability and badges already applied) to its compact
// form. It makes no decision and reads nothing: it only copies fields.
func toCompact(a AgentWithCapabilities) AgentCompactItem {
	item := AgentCompactItem{
		ID:                a.ID,
		Slug:              a.Slug,
		Name:              a.Name,
		Template:          a.Template,
		ProjectID:         a.ProjectID,
		Project:           a.Project,
		ProjectSlug:       a.ProjectSlug,
		Labels:            a.Labels,
		Phase:             a.Phase,
		Activity:          a.Activity,
		SuspendReason:     a.SuspendReason,
		SuspendPolicy:     a.SuspendPolicy,
		ContainerStatus:   a.ContainerStatus,
		Message:           a.Message,
		MessageMode:       a.MessageMode,
		Ancestry:          a.Ancestry,
		CreatedBy:         a.CreatedBy,
		Created:           a.Created,
		Updated:           a.Updated,
		LastActivityEvent: a.LastActivityEvent,
		Cap:               a.Cap,
		Messageability:    a.Messageability,
		Deletion:          a.Deletion,
		HarnessConfig:     a.HarnessConfig,
		Harness:           a.Harness,
		HarnessVendor:     a.HarnessVendor,
		ModelSize:         a.ModelSize,
		Avatar:            a.Avatar,
	}
	if a.AppliedConfig != nil {
		item.CreatorName = a.AppliedConfig.CreatorName
	}
	return item
}

// parseSortedAgentListView validates the view parameter of a sorted-mode
// request: absent, empty or "full" selects the full view, "compact" the compact
// view, and anything else is a 400 written here.
func parseSortedAgentListView(w http.ResponseWriter, query url.Values) (string, bool) {
	switch v := query.Get("view"); v {
	case "", agentListViewFull:
		return agentListViewFull, true
	case agentListViewCompact:
		return agentListViewCompact, true
	default:
		BadRequest(w, "invalid view")
		return "", false
	}
}

// legacyAgentListView returns the view of a request without sort. Only
// "compact" selects the compact view; any other value, valid or not, keeps
// the legacy response unchanged, because legacy callers never got a 400 for
// an unknown parameter.
func legacyAgentListView(query url.Values) string {
	if query.Get("view") == agentListViewCompact {
		return agentListViewCompact
	}
	return agentListViewFull
}

// setAgentListLastReincarnatedAt populates LastReincarnatedAt for a page of
// agents with a single batched store query. Errors are logged at warn level
// unless the request context has already ended, and never fail the list
// response.
func (s *Server) setAgentListLastReincarnatedAt(ctx context.Context, agents []AgentWithCapabilities) {
	if s == nil || s.store == nil || len(agents) == 0 || ctx.Err() != nil {
		return
	}
	ids := make([]string, 0, len(agents))
	for i := range agents {
		if agents[i].ID != "" {
			ids = append(ids, agents[i].ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	latest, err := s.store.LatestCompletedAgentReincarnationsAt(ctx, ids)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			slog.WarnContext(ctx, "agent list: reading latest completed reincarnations failed; omitting lastReincarnatedAt",
				"error", err)
		}
		return
	}
	for i := range agents {
		if ts, ok := latest[agents[i].ID]; ok {
			t := ts.UTC()
			agents[i].LastReincarnatedAt = &t
		}
	}
}

// setAgentListDecisions populates each agent's aggregate decision-prompt state
// (open vs answered) with a single batched store query. It is a no-op when
// web.decisions is disabled. Errors are logged at warn level unless the request
// context has already ended, and never fail the list response.
func setAgentListDecisions(ctx context.Context, s *Server, agents []AgentWithCapabilities) {
	if s == nil || s.store == nil || len(agents) == 0 || ctx.Err() != nil {
		return
	}
	if !s.experimentEnabled(experiments.Decisions) {
		return
	}
	ids := make([]string, 0, len(agents))
	for i := range agents {
		if agents[i].ID != "" {
			ids = append(ids, agents[i].ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	byAgent, err := s.store.CountAgentDecisionsByAgentIDs(ctx, ids)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			slog.WarnContext(ctx, "agent list: counting agent decisions failed; omitting decisions",
				"error", err)
		}
		return
	}
	for i := range agents {
		counts, ok := byAgent[agents[i].ID]
		if !ok || (counts.Open == 0 && counts.Answered == 0) {
			continue
		}
		state := api.AgentDecisionStateAnswered
		if counts.Open > 0 {
			state = api.AgentDecisionStateOpen
		}
		agents[i].Decisions = &api.AgentDecisionSummary{
			State:         state,
			OpenCount:     counts.Open,
			AnsweredCount: counts.Answered,
		}
	}
}

// agentCanReadFullListRow reports whether an agent-token caller receives the
// full AgentWithCapabilities row for target in an agent list response.
// It matches the single-agent GET admission boundary: self in the same
// project, or a descendant admitted by authz.DescendantStatusReadHolds.
func agentCanReadFullListRow(caller AgentIdentity, target *store.Agent) bool {
	if caller == nil || target == nil {
		return false
	}
	if _, ok := caller.(*authz.HubDeliveryIdentity); ok {
		return false
	}
	callerID := caller.ID()
	projectID := caller.ProjectID()
	if callerID == "" || projectID == "" || target.ProjectID != projectID {
		return false
	}
	if target.ID == callerID {
		return true
	}
	return authz.DescendantStatusReadHolds(
		caller,
		authz.AgentStatusReadResource(target),
		ActionRead,
		authz.PermissionAgentRead,
	)
}

// partitionAgentListRows splits resp.Agents indices into rows that retain full
// AgentWithCapabilities fields (self and same-project descendants) and peer
// rows projected via projectPeerAgentSummary.
func partitionAgentListRows(caller AgentIdentity, agents []AgentWithCapabilities) (fullIndices, peerIndices []int) {
	for i := range agents {
		if agentCanReadFullListRow(caller, &agents[i].Agent) {
			fullIndices = append(fullIndices, i)
		} else {
			peerIndices = append(peerIndices, i)
		}
	}
	return fullIndices, peerIndices
}

// projectPeerAgentSummary returns a new AgentWithCapabilities containing only
// the allowlisted discovery and CLI-operational fields for a non-self,
// non-descendant peer row in an agent-token list response.
//
// Fields are copied explicitly onto a zero struct so any field added to
// store.Agent or AgentWithCapabilities in the future is omitted on peer rows
// unless explicitly added here.
func projectPeerAgentSummary(a AgentWithCapabilities) AgentWithCapabilities {
	return AgentWithCapabilities{
		Agent: store.Agent{
			// Core identity & project discovery (AgentCompactItem)
			ID:          a.ID,
			Slug:        a.Slug,
			Name:        a.Name,
			Template:    a.Template,
			ProjectID:   a.ProjectID,
			Project:     a.Project,
			ProjectSlug: a.ProjectSlug,
			Labels:      a.Labels,

			// Lifecycle, status & deletion discovery (AgentCompactItem)
			Phase:             a.Phase,
			Activity:          a.Activity,
			SuspendReason:     a.SuspendReason,
			SuspendPolicy:     a.SuspendPolicy,
			ContainerStatus:   a.ContainerStatus,
			MessageMode:       a.MessageMode,
			Ancestry:          a.Ancestry,
			CreatedBy:         a.CreatedBy,
			Created:           a.Created,
			Updated:           a.Updated,
			LastActivityEvent: a.LastActivityEvent,
			Deletion:          a.Deletion,
			HarnessConfig:     a.HarnessConfig,

			// Additional operational fields used by agent-mode CLI callers
			DeletedAt:           a.DeletedAt,
			LastSeen:            a.LastSeen,
			ExitReason:          a.ExitReason,
			StalledFromActivity: a.StalledFromActivity,
			ProvisionedOnly:     a.ProvisionedOnly,
		},
		Cap:            a.Cap,
		Messageability: a.Messageability,
		Harness:        a.Harness,
		HarnessVendor:  a.HarnessVendor,
		ModelSize:      a.ModelSize,
		Decisions:      a.Decisions,
	}
}

// resolveAgentAvatar resolves the active avatar for a single agent according to
// the Hub's live Appearance setting. Returns nil when avatars are off or the
// referenced pack is unavailable. Errors are logged at warn level and never
// fail the response.
func resolveAgentAvatar(ctx context.Context, s *Server, agent *store.Agent) *store.ResolvedAgentAvatar {
	if s == nil || s.avatarService == nil || agent == nil || agent.ID == "" || agent.ProjectID == "" || ctx.Err() != nil {
		return nil
	}
	branding := s.ResolvedBranding()
	if !branding.AgentAvatarsEnabled() {
		return nil
	}
	av, err := s.avatarService.ResolveForAgent(ctx, branding.AgentAvatars, avatars.AgentRef{
		ID:        agent.ID,
		ProjectID: agent.ProjectID,
		CreatedAt: agent.Created,
	})
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			slog.WarnContext(ctx, "agent avatar: resolution failed; omitting avatar",
				"agent_id", agent.ID, "error", err)
		}
		return nil
	}
	return av
}

// resolveAvatarsForStoreAgents resolves active avatars for a slice of store
// agents in one batched lookup (zero store queries when avatars are off).
func resolveAvatarsForStoreAgents(ctx context.Context, s *Server, agents []store.Agent) map[string]*store.ResolvedAgentAvatar {
	if s == nil || s.avatarService == nil || len(agents) == 0 || ctx.Err() != nil {
		return nil
	}
	branding := s.ResolvedBranding()
	if !branding.AgentAvatarsEnabled() {
		return nil
	}
	refs := make([]avatars.AgentRef, 0, len(agents))
	for i := range agents {
		if agents[i].ID == "" || agents[i].ProjectID == "" {
			continue
		}
		refs = append(refs, avatars.AgentRef{
			ID:        agents[i].ID,
			ProjectID: agents[i].ProjectID,
			CreatedAt: agents[i].Created,
		})
	}
	if len(refs) == 0 {
		return nil
	}
	resolved, err := s.avatarService.ResolveForAgents(ctx, branding.AgentAvatars, refs)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			slog.WarnContext(ctx, "agent avatars: batched resolution failed; omitting avatars",
				"error", err)
		}
		return nil
	}
	return resolved
}

// setAgentListAvatars populates each list item's resolved avatar with a single
// batched store lookup. It is a no-op (zero store queries) when avatars are off.
func setAgentListAvatars(ctx context.Context, s *Server, agents []AgentWithCapabilities) {
	if s == nil || s.avatarService == nil || len(agents) == 0 || ctx.Err() != nil {
		return
	}
	branding := s.ResolvedBranding()
	if !branding.AgentAvatarsEnabled() {
		return
	}
	refs := make([]avatars.AgentRef, 0, len(agents))
	for i := range agents {
		if agents[i].ID == "" || agents[i].ProjectID == "" {
			continue
		}
		refs = append(refs, avatars.AgentRef{
			ID:        agents[i].ID,
			ProjectID: agents[i].ProjectID,
			CreatedAt: agents[i].Created,
		})
	}
	if len(refs) == 0 {
		return
	}
	resolved, err := s.avatarService.ResolveForAgents(ctx, branding.AgentAvatars, refs)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			slog.WarnContext(ctx, "agent list: resolving avatars failed; omitting avatars",
				"error", err)
		}
		return
	}
	for i := range agents {
		if av, ok := resolved[agents[i].ID]; ok {
			agents[i].Avatar = av
		}
	}
}

// avatarsDeps implements avatars.Deps as a live view over *Server without
// adding top-level (*Server) methods.
type avatarsDeps struct {
	s *Server
}

var _ avatars.Deps = avatarsDeps{}

func (d avatarsDeps) AvatarService() *avatars.Service { return d.s.avatarService }

func (d avatarsDeps) RequireAuthenticated(w http.ResponseWriter, r *http.Request) (avatars.CallerIdentity, bool) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
		return avatars.CallerIdentity{}, false
	}
	user, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return avatars.CallerIdentity{}, false
	}
	return avatars.CallerIdentity{UserID: user.ID(), Email: user.Email()}, true
}

func (d avatarsDeps) requireAdminPermission(w http.ResponseWriter, r *http.Request, action Action, permission string) (avatars.CallerIdentity, bool) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
		return avatars.CallerIdentity{}, false
	}
	user, ok := identity.(UserIdentity)
	if !ok || d.s.authzService == nil {
		Forbidden(w)
		return avatars.CallerIdentity{}, false
	}
	decision := d.s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "hub", ID: "hub"},
		Action:     action,
		Permission: permission,
	})
	if !decision.Allowed {
		Forbidden(w)
		return avatars.CallerIdentity{}, false
	}
	return avatars.CallerIdentity{UserID: user.ID(), Email: user.Email()}, true
}

func (d avatarsDeps) RequireAdminRead(w http.ResponseWriter, r *http.Request) (avatars.CallerIdentity, bool) {
	return d.requireAdminPermission(w, r, ActionRead, "hub.config.read")
}

func (d avatarsDeps) RequireAdminWrite(w http.ResponseWriter, r *http.Request) (avatars.CallerIdentity, bool) {
	return d.requireAdminPermission(w, r, ActionUpdate, "hub.config.update")
}

// writeAgentList writes a fully built agent list response in the requested
// view. It is the last step of every agent list response on both
// endpoints: everything that decides membership, order, cursors, counts,
// stats and capabilities has already run, identically for both views, and
// only the per-item shape differs. It first sets every item's harness
// vendor and model size (setAgentListBadges), the same for both views, so
// every list path carries the badges. For agent-token callers, non-self and
// non-descendant peer rows are projected through projectPeerAgentSummary
// before serializing either view, and full-only enrichments other than
// aggregate decision counts are skipped for those rows. On the full view,
// inc.capabilities adds resolvedHarness and harnessCapabilities
// (populateAgentListCapabilities) and inc.authority adds each item's
// authority state (setAgentListAuthority); the compact view never does either.
func (s *Server) writeAgentList(ctx context.Context, w http.ResponseWriter, view string, inc agentListIncludes, resp ListAgentsResponse) {
	memo := s.setAgentListBadges(ctx, resp.Agents)
	setAgentListAvatars(ctx, s, resp.Agents)
	agentIdent := GetAgentIdentityFromContext(ctx)
	var fullIndices, peerIndices []int
	if agentIdent != nil && len(resp.Agents) > 0 {
		fullIndices, peerIndices = partitionAgentListRows(agentIdent, resp.Agents)
	}
	if view != agentListViewCompact {
		if len(peerIndices) == 0 {
			s.setAgentListLastReincarnatedAt(ctx, resp.Agents)
			if inc.capabilities {
				s.populateAgentListCapabilities(ctx, resp.Agents, memo)
			}
			if inc.authority {
				s.setAgentListAuthority(ctx, resp.Agents)
			}
		} else if len(fullIndices) > 0 {
			fullRows := make([]AgentWithCapabilities, len(fullIndices))
			for j, idx := range fullIndices {
				fullRows[j] = resp.Agents[idx]
			}
			s.setAgentListLastReincarnatedAt(ctx, fullRows)
			if inc.capabilities {
				s.populateAgentListCapabilities(ctx, fullRows, memo)
			}
			if inc.authority {
				s.setAgentListAuthority(ctx, fullRows)
			}
			for j, idx := range fullIndices {
				resp.Agents[idx] = fullRows[j]
			}
		}
		if inc.decisions {
			setAgentListDecisions(ctx, s, resp.Agents)
		}
		for _, idx := range peerIndices {
			resp.Agents[idx] = projectPeerAgentSummary(resp.Agents[idx])
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	for _, idx := range peerIndices {
		resp.Agents[idx] = projectPeerAgentSummary(resp.Agents[idx])
	}
	var items []AgentCompactItem
	if resp.Agents != nil {
		items = make([]AgentCompactItem, len(resp.Agents))
		for i := range resp.Agents {
			items[i] = toCompact(resp.Agents[i])
		}
	}
	writeJSON(w, http.StatusOK, listAgentsCompactResponse{Agents: items, ListAgentsResponse: resp})
}
