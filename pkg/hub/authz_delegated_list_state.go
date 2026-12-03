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
	"slices"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// errDelegatedListAdmissionSet is returned when a request's list admission
// is set a second time.
var errDelegatedListAdmissionSet = errors.New("delegated list admission already set")

// delegatedListMode is the shape of a delegated list scope.
type delegatedListMode int

const (
	// delegatedListNone lists nothing.
	delegatedListNone delegatedListMode = iota
	// delegatedListExplicit lists items of an explicit project set.
	delegatedListExplicit
	// delegatedListAllProjects lists items of any project, less the
	// excluded ones. Only a hub-bounded grant whose authorizing user has
	// an unrestricted list scope gets it.
	delegatedListAllProjects
)

// delegatedListScope is the tagged scope the delegated list arm returns.
// Whatever the mode, an item is returned only when its own project is in
// the scope, admits the authorizing user for the item permission, and the
// item filter allows the item.
type delegatedListScope struct {
	Mode delegatedListMode
	// ProjectIDs is the explicit project set (Explicit mode): the
	// authorizing user's set intersected with the grant boundary.
	ProjectIDs []string
	// Excluded lists projects an access constraint removes from an
	// unrestricted scope (AllProjects mode).
	Excluded []string
}

// admitsProject reports whether projectID is inside the scope.
func (sc delegatedListScope) admitsProject(projectID string) bool {
	if projectID == "" {
		return false
	}
	switch sc.Mode {
	case delegatedListExplicit:
		return slices.Contains(sc.ProjectIDs, projectID)
	case delegatedListAllProjects:
		return !slices.Contains(sc.Excluded, projectID)
	default:
		return false
	}
}

// listItemOutcome is the item filter's decision for one item.
type listItemOutcome uint8

const (
	listItemAllowed listItemOutcome = iota + 1
	listItemDenied
	listItemDroppedByAdmission
)

// ListFilterCollector is the request-scoped state of a delegated list's
// item filter. routeGuard installs one for every admitted list route and
// flushes it once when the request ends. Each distinct item is decided and
// counted once, however many passes of the list examine it.
//
// All fields are unexported; construction is pinned to NewListFilterCollector
// and context installation is pinned to ContextWithListFilterCollector in
// authzInternalSetters.
type ListFilterCollector struct {
	itemPermission string

	mu sync.Mutex
	// started is set when the list arm runs; a request that never reached
	// it writes no aggregated record.
	started bool
	// complete is set when the handler finished its list.
	complete bool
	flushed  bool
	// resourceType is the item resource type, recorded on the aggregated
	// record.
	resourceType string
	scope        delegatedListScope
	scopeSet     bool
	// itemChecked and itemCode cache the per-request part of the item
	// decision (the route, chain and permission checks): "" when it
	// passed, otherwise the code every item is denied with.
	itemChecked bool
	itemCode    string
	itemState   *DelegatedRequestState

	decided   map[string]listItemOutcome
	allowed   int
	denied    int
	dropped   int
	deniedIDs []string
	truncated bool
}

// NewListFilterCollector constructs a request-scoped ListFilterCollector.
// Pinned to (*Server).admitDelegatedRequest in authzInternalSetters.
func NewListFilterCollector(itemPermission string) *ListFilterCollector {
	return &ListFilterCollector{itemPermission: itemPermission, decided: map[string]listItemOutcome{}}
}

type listFilterCollectorKey struct{}

// ContextWithListFilterCollector attaches c to ctx under a private context key.
// Pinned to (*Server).admitDelegatedRequest in authzInternalSetters.
func ContextWithListFilterCollector(ctx context.Context, c *ListFilterCollector) context.Context {
	return context.WithValue(ctx, listFilterCollectorKey{}, c)
}

func listFilterCollectorFromContext(ctx context.Context) *ListFilterCollector {
	c, _ := ctx.Value(listFilterCollectorKey{}).(*ListFilterCollector)
	return c
}

// setDelegatedListAdmission records the request's list scope. The list arm
// sets it exactly once; a second call is a server error.
func (c *ListFilterCollector) setDelegatedListAdmission(resourceType string, scope delegatedListScope) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scopeSet {
		return errDelegatedListAdmissionSet
	}
	c.resourceType = resourceType
	c.scope = scope
	c.scopeSet = true
	return nil
}

// start marks that the list arm ran, so the request writes its aggregated
// record.
func (c *ListFilterCollector) start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started = true
}

// markComplete records that the handler finished its list.
func (c *ListFilterCollector) markComplete() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.complete = true
}

// allowedItem reports whether the item filter allowed resource in this
// request.
func (c *ListFilterCollector) allowedItem(resource Resource) bool {
	if c == nil || resource.ID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return resource.Type == c.resourceType && c.decided[resource.ID] == listItemAllowed
}

// record stores the outcome of a newly decided item.
func (c *ListFilterCollector) record(id string, outcome listItemOutcome) {
	c.decided[id] = outcome
	switch outcome {
	case listItemAllowed:
		c.allowed++
		return
	case listItemDroppedByAdmission:
		c.dropped++
	default:
		c.denied++
	}
	if len(c.deniedIDs) < store.DecisionAuditListFilterMaxDeniedIDs {
		c.deniedIDs = append(c.deniedIDs, id)
	} else {
		c.truncated = true
	}
}

// Dropped reports the number of items dropped by admission so far.
func (c *ListFilterCollector) Dropped() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropped
}

// summary returns the aggregated record's list-filter block and whether
// the record is due: the list arm ran and no record was written yet. It
// marks the collector flushed.
func (c *ListFilterCollector) summary() (store.DecisionAuditListFilter, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started || c.flushed {
		return store.DecisionAuditListFilter{}, "", false
	}
	c.flushed = true
	return store.DecisionAuditListFilter{
		ItemPermission:     c.itemPermission,
		Allowed:            c.allowed,
		Denied:             c.denied,
		DroppedByAdmission: c.dropped,
		DeniedIDs:          append([]string(nil), c.deniedIDs...),
		Truncated:          c.truncated,
		Incomplete:         !c.complete,
	}, c.resourceType, true
}

// filterItems decides each resource in resources for a delegated list request,
// recording every distinct item once on c.
func (c *ListFilterCollector) filterItems(ctx context.Context, a *AuthzService, d *DelegatedAgentIdentity, resources []Resource) ([]bool, error) {
	allowed := make([]bool, len(resources))
	if c == nil || d == nil {
		return allowed, nil
	}

	// c.mu is held across the store reads below (the route checks and each
	// EvaluateBearerCeiling). That is safe: the collector belongs to this one
	// request, and nothing called under the lock re-enters the collector. Do
	// not call anything that reads it (allowedItem, capabilities) from here.
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.itemChecked {
		c.itemChecked = true
		st, spec, entry, code := a.agentDelegationRouteChecks(ctx, d)
		if code == "" {
			code = a.agentDelegationPermissionChecks(d, st, spec, entry, c.itemPermission, true)
		}
		c.itemCode, c.itemState = code, st
	}

	for i, r := range resources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.ID == "" {
			continue
		}
		if outcome, seen := c.decided[r.ID]; seen {
			allowed[i] = outcome == listItemAllowed
			continue
		}
		outcome := c.decideItem(ctx, a, d, r)
		c.record(r.ID, outcome)
		allowed[i] = outcome == listItemAllowed
	}
	return allowed, nil
}

// decideItem decides one item that was not decided yet in this request.
// c.mu is held.
func (c *ListFilterCollector) decideItem(ctx context.Context, a *AuthzService, d *DelegatedAgentIdentity, r Resource) listItemOutcome {
	if !c.scopeSet || r.Type != c.resourceType {
		return listItemDroppedByAdmission
	}
	if c.itemCode != "" {
		return listItemDenied
	}
	projectID, ok := projectOfListItem(r)
	if !ok || !c.scope.admitsProject(projectID) {
		return listItemDroppedByAdmission
	}
	_, code := a.agentDelegationTargetCheck(ctx, d, c.itemState, c.itemPermission, r, TargetScopeEvidence{})
	switch code {
	case "":
		return listItemAllowed
	case agentDelegationCodeIssuerProjectAccess, agentDelegationCodeOutsideBoundary:
		return listItemDroppedByAdmission
	default:
		return listItemDenied
	}
}

// projectOfListItem returns the project an item of a delegated list belongs
// to: its project parent. An item without one is never listed.
func projectOfListItem(r Resource) (string, bool) {
	if r.ParentType != "project" || r.ParentID == "" {
		return "", false
	}
	return r.ParentID, true
}

// emitListFilterAudit writes the aggregated list-filter decision audit record
// through the service's configured decisionAuditEmitter.
func (a *AuthzService) emitListFilterAudit(ctx context.Context, d *DelegatedAgentIdentity, resourceType string, summary store.DecisionAuditListFilter) {
	if a == nil || a.decisionAuditEmitter == nil || d == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	request := AuthzRequest{
		Principal:  a.principalContext(d),
		Credential: a.credentialContext(d),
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
	record := buildDecisionAuditRecordWith(ctx, a.callers, request, decision)
	record.Sampled = a.DecisionAuditSampleRate < 1.0
	record.RecordKind = store.DecisionAuditRecordKindListFilter
	record.ListFilter = &summary
	a.decisionAuditEmitter.EmitDecisionAudit(ctx, record)
}
