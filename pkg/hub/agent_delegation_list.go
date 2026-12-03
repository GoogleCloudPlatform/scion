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
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Delegated lists (.design/agent-delegation.md §11.8).
//
// A list request made with an agent delegated credential takes its scope
// only from the delegated list arm (delegatedListScope): the authorizing
// user's own list scope for the operation's primary permission,
// intersected with the grant boundary. Every candidate item is then decided
// by the item filter (delegatedListItemRead) for the route's item-filter
// permission, through the same delegated procedure as a single request,
// including the authorizing user's project admission on the item's own
// project. Paging goes through listAuthorizedOrAll's per-item scan, so
// items, totals and the sealed resume cursor all follow those decisions.
//
// A list request writes one primary decision record (the list arm) and one
// aggregated item-filter record (store.DecisionAuditRecordKindListFilter),
// flushed by routeGuard when the request ends.

// errCodeDelegatedListSortUnsupported is the 400 a delegated credential gets
// for a sorted (sort=) or ID-filtered (ids=) hub agent list: a delegated
// list serves the default order only.
const errCodeDelegatedListSortUnsupported = "delegated_list_sort_unsupported"

// delegatedListScope is the delegated list arm (.design/agent-delegation.md
// §11.8) for the list permission permissionID on items of resourceType. It
// runs the route, chain and permission checks of a delegated request for
// permissionID (the operation's primary permission), resolves the
// authorizing user's own list scope for it and intersects that with the
// grant boundary. When narrowProject is set (the project form of a list,
// GET /api/v1/projects/{p}/agents), the scope is further intersected with
// that one project before its mode is decided, so it is Explicit {P} or
// None. It writes the request's primary decision record and sets the
// request's list admission. Any failure, and an empty scope, is a
// delegatedListNone scope with a deny record; err is set only for a server
// error, after which the caller still answers with an empty list.
func (s *Server) delegatedListScope(ctx context.Context, d *DelegatedAgentIdentity, resourceType, permissionID, narrowProject string) (delegatedListScope, error) {
	a := s.authzService
	none := delegatedListScope{Mode: delegatedListNone}
	request := AuthzRequest{
		Principal:  principalContextForIdentity(d),
		Credential: credentialContextForIdentity(d),
		Resource:   Resource{Type: resourceType},
		Action:     ActionList,
		Permission: permissionID,
	}
	c := listFilterCollectorFromContext(ctx)
	deny := func(code string) {
		a.emitAgentDelegationDecision(ctx, request, a.agentDelegationDeny(request, d, code))
		if c != nil {
			_ = c.setDelegatedListAdmission(resourceType, none)
		}
	}
	if c == nil {
		// routeGuard installs a collector on every admitted list route.
		deny(agentDelegationCodeCredentialNotAdmitted)
		return none, errors.New("delegated list: no item filter for this request")
	}
	c.start()

	st, spec, entry, code := a.agentDelegationRouteChecks(ctx, d)
	if code == "" {
		code = a.agentDelegationPermissionChecks(d, st, spec, entry, permissionID, false)
	}
	if code != "" {
		deny(code)
		return none, nil
	}

	issuerScope, err := a.resolveListScopesForPrincipal(ctx, st.issuerPC, permissionID)
	if err != nil {
		deny(agentDelegationCodeLookupError)
		return none, nil
	}
	scopes := issuerScope.Scopes
	boundary := d.Boundary()
	switch boundary.Kind {
	case BoundaryKindProject:
		scopes = scopes.Intersection(ScopeSetExplicit(boundary.ProjectID))
	case BoundaryKindHub:
	default:
		deny(agentDelegationCodeGrantBoundaryInvalid)
		return none, nil
	}
	if narrowProject != "" {
		// When the issuer's own scope holds the project but the grant boundary
		// removes it, the boundary is the reason, not the issuer's authority.
		issuerHolds := !issuerScope.Scopes.Intersection(ScopeSetExplicit(narrowProject)).IsNone() &&
			!slices.Contains(issuerScope.ExcludedProjectIDs, narrowProject)
		scopes = scopes.Intersection(ScopeSetExplicit(narrowProject))
		if scopes.IsNone() && issuerHolds {
			deny(agentDelegationCodeOutsideBoundary)
			return none, nil
		}
	}

	scope := delegatedListScope{Mode: delegatedListExplicit}
	switch {
	case scopes.IsNone():
		deny(agentDelegationCodeIssuerAuthority)
		return none, nil
	case scopes.IsAll():
		scope.Mode = delegatedListAllProjects
		scope.Excluded = canonicalizeStringSlice(append([]string(nil), issuerScope.ExcludedProjectIDs...))
	default:
		// An access constraint excluding a project from an unrestricted
		// scope still excludes it after the boundary intersection.
		for _, pid := range scopes.ProjectIDs() {
			if !slices.Contains(issuerScope.ExcludedProjectIDs, pid) {
				scope.ProjectIDs = append(scope.ProjectIDs, pid)
			}
		}
		if len(scope.ProjectIDs) == 0 {
			deny(agentDelegationCodeIssuerAuthority)
			return none, nil
		}
		scope.ProjectIDs = canonicalizeStringSlice(scope.ProjectIDs)
	}

	if err := c.setDelegatedListAdmission(resourceType, scope); err != nil {
		a.emitAgentDelegationDecision(ctx, request, a.agentDelegationDeny(request, d, agentDelegationCodeEvaluationError))
		return none, err
	}
	a.emitAgentDelegationDecision(ctx, request, a.agentDelegationAllow(request, d, st, nil))
	return scope, nil
}

// delegatedListItemRead is the item filter of a delegated list, in the
// shape listAuthorizedOrAll's per-item scan takes. Each item is allowed only
// when the request's list admission is set, the route, chain and
// permission checks pass for the route's item-filter permission, the
// item's project is inside the list scope, and the authorizing user's live
// authority (including project admission on that project) allows the item
// permission on the item. It never calls Decide and writes no record of its
// own: outcomes go to the request's collector, which writes the one
// aggregated record.
func (s *Server) delegatedListItemRead(ctx context.Context, identity Identity, resources []Resource) ([]bool, error) {
	d, _ := identity.(*DelegatedAgentIdentity)
	c := listFilterCollectorFromContext(ctx)
	if d == nil || c == nil {
		return make([]bool, len(resources)), nil
	}
	return c.filterItems(ctx, s.authzService, d, resources)
}

// flushListFilter writes the request's aggregated item-filter record, once,
// through the shared record builder. routeGuard defers it for every
// admitted list route, so it also runs when the handler panics or the
// request is cancelled. The record says incomplete exactly when the handler
// did not mark its list complete; a client that goes away after a complete
// response does not change that. It is emitted on a context that is not
// cancelled. A request that never reached the list arm writes no record.
func (s *Server) flushListFilter(ctx context.Context, c *ListFilterCollector) {
	summary, resourceType, due := c.summary()
	if !due {
		return
	}
	a := s.authzService
	if a == nil || a.decisionAuditEmitter == nil {
		return
	}
	d, _ := GetIdentityFromContext(ctx).(*DelegatedAgentIdentity)
	if d == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	request := AuthzRequest{
		Principal:  principalContextForIdentity(d),
		Credential: credentialContextForIdentity(d),
		Resource:   Resource{Type: resourceType},
		Action:     ActionRead,
		Permission: summary.ItemPermission,
	}
	decision := Decision{
		Allowed:         true,
		Reason:          "agent delegation: list filter",
		AlwaysAudit:     true,
		AgentDelegation: buildAgentDelegationAttribution(d, ""),
	}
	decision = decorateDecision(decision, request, request.Principal, request.Credential, auditPermissionID(request))
	record := BuildDecisionAuditRecord(ctx, request, decision)
	record.Sampled = a.DecisionAuditSampleRate < 1.0
	record.RecordKind = store.DecisionAuditRecordKindListFilter
	record.ListFilter = &summary
	a.decisionAuditEmitter.EmitDecisionAudit(ctx, record)
}

// listDelegated pages a delegated list through listAuthorizedOrAll's
// per-item scan (authorizeEach is always true, so the store's direct path
// is never taken), with the item filter as the per-item decision. cursor is
// the request cursor exactly as the client sent it: listAuthorizedOrAll
// opens it against binding and seals the cursor it returns, once, so the
// caller returns NextCursor unchanged. cursorFor must issue inner cursors
// with the same binding.
func listDelegated[T any](
	ctx context.Context,
	s *Server,
	d *DelegatedAgentIdentity,
	cursor string,
	limit int,
	binding string,
	fetch func(context.Context, store.ListOptions) (*store.ListResult[T], error),
	resource func(*T) Resource,
	cursorFor func(*T) string,
) (authorizedListResult[T], error) {
	return listAuthorizedOrAll(ctx, d, cursor, limit, binding, s.listCursorSealer, true,
		fetch, resource, cursorFor, s.delegatedListItemRead)
}

// listAgentsDelegated is the hub agent list (GET /api/v1/agents) for an
// agent delegated credential. It serves the default (legacy) order only.
// The scope comes from the delegated list arm for agent.list; every agent
// is then decided for agent.read. Totals and the sealed cursor count only
// returned agents. Each returned agent carries only the read capability,
// its environment is redacted, and the response has no scope capabilities.
func (s *Server) listAgentsDelegated(w http.ResponseWriter, r *http.Request, d *DelegatedAgentIdentity) {
	if !admitDelegatedListHandler(w, r, opAgentList, hubAgentCollectionTarget) {
		return
	}
	ctx, query := r.Context(), r.URL.Query()
	perfSetEndpoint(ctx, perfEndpointAgentsGlobalLegacy)
	if query.Get("sort") != "" || query.Get("ids") != "" {
		writeError(w, http.StatusBadRequest, errCodeDelegatedListSortUnsupported,
			"a delegated credential lists agents in the default order only; sort and ids are not supported", nil)
		return
	}
	limit, err := parseAuthorizedListLimit(query.Get("limit"))
	if err != nil {
		BadRequest(w, err.Error())
		return
	}
	view := legacyAgentListView(query)
	c := listFilterCollectorFromContext(ctx)
	writeEmpty := func() {
		if c != nil {
			c.markComplete()
		}
		s.writeAgentList(ctx, w, view, agentListIncludes{}, ListAgentsResponse{
			Agents:       []AgentWithCapabilities{},
			ServerTime:   time.Now().UTC(),
			Capabilities: &Capabilities{Actions: []string{}},
		})
	}

	// Any refusal by the list arm, and a server error, answers 200 with an
	// empty list plus the arm's deny record (.design/agent-delegation.md
	// §11.8: any error denies, an empty list plus a decision audit), never a
	// 403 that would tell the caller which check failed.
	scope, err := s.delegatedListScope(ctx, d, "agent", "agent.list", "")
	if err != nil {
		slog.WarnContext(ctx, "listAgentsDelegated: list scope failed; answering an empty list", "error", err)
	}
	if err != nil || scope.Mode == delegatedListNone {
		writeEmpty()
		return
	}
	// The delegated caller is not a user, so it owns no project and shares
	// none: the mine and shared classifications list nothing.
	if q := query.Get("scope"); q == "mine" || q == "shared" || query.Get("mine") == "true" {
		writeEmpty()
		return
	}

	filter, queryScope, ok := s.agentListQueryFilter(ctx, w, query, d, scope.admitsProject)
	if !ok {
		return
	}
	if queryScope != store.AgentQueryScopeNone {
		writeEmpty()
		return
	}
	if scope.Mode == delegatedListExplicit {
		filter.AuthorizedProjectIDs = append([]string(nil), scope.ProjectIDs...)
	}
	if len(scope.Excluded) > 0 {
		filter.ExcludedProjectIDs = append([]string(nil), scope.Excluded...)
	}

	binding := scopedCursorBinding("agents", filter, d)
	result, err := listDelegated(ctx, s, d, query.Get("cursor"), limit, binding,
		func(ctx context.Context, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
			defer perfPhaseStart(ctx, perfPhaseListDBRead)()
			return s.store.ListAgents(ctx, filter, opts)
		},
		agentResource,
		func(a *store.Agent) string { return authorizedListCursor(a.Created, a.ID, binding) })
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	agents, scopeCap := s.buildGlobalAgentPage(ctx, d, result.Items)
	if c != nil {
		c.markComplete()
	}
	s.writeAgentList(ctx, w, view, agentListIncludes{capabilities: agentListIncludesCapabilities(query)}, ListAgentsResponse{
		Agents:                agents,
		NextCursor:            result.NextCursor,
		TotalCount:            result.TotalCount,
		TotalCountApproximate: result.TotalCountApproximate,
		ServerTime:            time.Now().UTC(),
		Capabilities:          scopeCap,
	})
}
