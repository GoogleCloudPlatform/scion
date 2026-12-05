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

package authz

import (
	"context"
	"errors"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	principal2 "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// delegationCeilingCacheKey is the context key for request-scoped caching of
// delegation edge lookups.
type delegationCeilingCacheKey struct{}

// DelegationCeilingCache stores delegation edge lookups within a single request
// to avoid redundant store queries. It is NOT safe across requests.
type DelegationCeilingCache struct {
	edges map[string][]*store.DelegationEdge // key: "delegateType:delegateID"
	perms map[string][]string                // key: "principalType:principalID:scopeType:scopeID"
	// authority caches user delegator authority keyed by delegator,
	// resource, action, permission and edge scope.
	authority map[string]delegatorAuthorityResult
}

// AuthorityCount returns the number of cached delegator authority entries.
func (c *DelegationCeilingCache) AuthorityCount() int {
	if c == nil {
		return 0
	}
	return len(c.authority)
}

// delegatorAuthorityResult is one cached ResolveUserDelegatorAuthority result.
type delegatorAuthorityResult struct {
	allowed bool
	reason  string
	err     error
}

// GetDelegationCeilingCache retrieves or creates the request-scoped cache from context.
func GetDelegationCeilingCache(ctx context.Context) *DelegationCeilingCache {
	if cache, ok := ctx.Value(delegationCeilingCacheKey{}).(*DelegationCeilingCache); ok {
		return cache
	}
	return nil
}

// ContextWithDelegationCeilingCache attaches a delegation ceiling cache to the context.
func ContextWithDelegationCeilingCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, delegationCeilingCacheKey{}, &DelegationCeilingCache{
		edges:     make(map[string][]*store.DelegationEdge),
		perms:     make(map[string][]string),
		authority: make(map[string]delegatorAuthorityResult),
	})
}

// IsReadOnlyOperation reports whether action is a read-class action (read,
// list, verify). Any other action, including actions added later, is not
// read-class. It is one input to CeilingReadAllowance and never allows on
// its own.
func IsReadOnlyOperation(action authzkernel.Action) bool {
	switch action {
	case authzkernel.ActionRead, authzkernel.ActionList, authzkernel.ActionVerify:
		return true
	default:
		return false
	}
}

// MigrationDelegatorID is the typed user delegator recorded by the
// delegation-edge backfill for agents that predate delegation edges. It is
// the only delegator that is not a real principal; it is recognised by exact
// type and ID and never by a failed lookup.
const MigrationDelegatorID = "system/migration"

// IsMigrationSentinel reports whether edge was recorded by the delegation-edge
// backfill (exact user:system/migration delegator).
func IsMigrationSentinel(edge *store.DelegationEdge) bool {
	return edge != nil && edge.DelegatorType == store.DelegationPrincipalUser && edge.DelegatorID == MigrationDelegatorID
}

// sensitiveReadResourceTypes are resource types whose reads expose material
// (secret values, environment, injected material). Reads of these types never
// qualify for a read allowance in the delegation ceiling.
var sensitiveReadResourceTypes = map[string]bool{
	"secret":   true,
	"env":      true,
	"env_var":  true,
	"material": true,
}

// CeilingReadAllowance reports whether a request is a registered,
// non-sensitive read. Only such requests may run where the delegation ceiling
// grants a bounded read allowance (a missing edge after the backfill, or the
// migration sentinel at its frozen edge role). The action must be read, list
// or verify, the exact permission must be registered with a read-class
// action, and the resource type must not carry material.
func CeilingReadAllowance(resource authzkernel.Resource, action authzkernel.Action, permissionID string) bool {
	if !IsReadOnlyOperation(action) {
		return false
	}
	if sensitiveReadResourceTypes[resource.Type] {
		return false
	}
	for _, perm := range permissions.Registry {
		if perm.ID == permissionID {
			switch perm.Action {
			case "read", "list", "verify":
				return !sensitiveReadResourceTypes[perm.Resource]
			default:
				return false
			}
		}
	}
	return false
}

// CheckDelegationCeiling verifies that every live ancestor in the agent's
// delegation chain holds permissionID for the request's resource. Returns
// (allowed, reason, error). A non-nil error means an authorization lookup
// failed; the caller denies.
//
// Scope derivation: the ceiling scope is the PRINCIPAL's own project
// (AgentIdentity.ProjectID()). Delegation edges are created with the agent's
// project ID. A resource in a different project maps to that project's scope,
// where no edge of the agent matches, so the request is denied.
//
// The chain rules:
//   - Every link must name a live delegator. A user delegator must exist and be
//     active; an agent delegator must exist and not be deleted (a stopped agent
//     is live). A non-live delegator supplies no authority for any permission.
//   - The exact migration sentinel (user:system/migration) supplies a frozen
//     ceiling at the edge role for registered non-sensitive reads only.
//   - A user delegator holds the permission through super-admin, a role grant
//     in the edge scope or system scope, or a named relationship to this
//     resource evaluated through the common relationship stages.
//   - An agent delegator holds the permission through its stored role scopes,
//     and the walk continues to its own delegator.
//   - The walk is bounded by MaxDelegationDepth and a repeated delegate denies.
//   - The Grandfathered flag is provenance metadata only.
//
// cause, when non-nil, receives a structural classification of the deny
// (see DenyCause) for the specific sub-cases callers need to distinguish.
// It is left at its zero value ("") for every other outcome, including
// allows and denials with no dedicated classification.
//
// note, when given and non-nil, is filled from an unrecorded-hop denial
// (see unrecordedHopNote). Only the first value is used. The note is an
// explicit out-parameter, so nothing is stored in the request context.
func (a *AuthzService) CheckDelegationCeiling(
	ctx context.Context,
	req AuthzRequest,
	permissionID string,
	agentID string,
	explain *[]DecisionStep,
	cause *DenyCause,
	note ...*unrecordedHopNote,
) (bool, string, error) {
	// A HubDeliveryIdentity principal (ptone/scion#2228 part 2) never takes
	// the ordinary delegator-permission proof below: it is routed to its own
	// arm before the AgentIdentity assertion this function would otherwise
	// reach. A typed nil also matches this type assertion, which is exactly
	// why checkHubDeliveryCeiling's first check handles h == nil itself
	// rather than relying on a panic-free path through the rest of this
	// function.
	if h, ok := req.Principal.Identity.(*HubDeliveryIdentity); ok {
		return a.checkHubDeliveryCeiling(ctx, req, h, permissionID, agentID, explain, cause)
	}

	// An agent's use of a user-scope secret takes the user-scope secret
	// parent ceiling instead of the generic walk below. Whether it applies
	// is decided only by UserSecretParentProofApplies.
	if UserSecretParentProofApplies(req, permissionID) {
		return a.CheckUserSecretParentCeiling(ctx, req, agentID, explain, cause, note...)
	}

	// scopeType is fixed to RoleScopeProject: delegation edges are
	// project-scoped.
	scopeType := store.RoleScopeProject
	scopeID := ""
	if agent, ok := req.Principal.Identity.(principal2.AgentIdentity); ok {
		scopeID = agent.ProjectID()
	}
	if scopeID == "" {
		a.logger.Warn("delegation ceiling: identity has no project scope, denying",
			"principal_type", store.DelegationPrincipalAgent,
			"principal_id", agentID,
			"identity_type", fmt.Sprintf("%T", req.Principal.Identity),
		)
	}

	// A resource in another project is evaluated in that project's scope,
	// where the agent has no edge.
	resourceProjectID := ResourceProjectScope(req.Resource)
	if resourceProjectID != "" && resourceProjectID != scopeID {
		scopeID = resourceProjectID
	}

	attested := req.Principal.Identity != nil && a.Attested(req.Principal.Identity)
	// A status read of a descendant (authz_launcher_read.go) is decided
	// here, once, from the authenticated principal and the handler's
	// stored target; it is never derived from a hop of the walk.
	// The walk starts at agentID, so the caller the predicate decides for
	// must be that agent.
	descendantRead := false
	creatorLabelEdit := false
	if caller, ok := req.Principal.Identity.(principal2.AgentIdentity); ok && caller.ID() == agentID {
		descendantRead = DescendantStatusReadHolds(caller, req.Resource, req.Action, permissionID)
		creatorLabelEdit = CreatorLabelEditHolds(caller, req.Resource, req.Action, permissionID)
	}
	return a.walkDelegationChainCore(ctx, req.Resource, req.Action, permissionID, agentID, attested, descendantRead, creatorLabelEdit, scopeType, scopeID, explain, cause, note...)
}

// CheckUserSecretParentCeiling is CheckDelegationCeiling's arm for an
// agent's use of a user-scope secret (UserSecretParentProofApplies): it
// evaluates EvaluateUserSecretParentCeiling for the request's principal and
// resource. The principal must be a non-nil AgentIdentity whose ID is
// agentID. A ceiling_error decision is returned as an error, so Decide
// denies with ceiling_error; any other deny sets cause and, for
// ceiling_unrecorded, note.
func (a *AuthzService) CheckUserSecretParentCeiling(
	ctx context.Context,
	req AuthzRequest,
	agentID string,
	explain *[]DecisionStep,
	cause *DenyCause,
	note ...*unrecordedHopNote,
) (bool, string, error) {
	setCause := func(c DenyCause) {
		if cause != nil {
			*cause = c
		}
	}
	principal, ok := req.Principal.Identity.(principal2.AgentIdentity)
	if !ok || principal2.IsNilIdentity(principal) || principal.ID() == "" || principal.ID() != agentID {
		secretParentStep(explain, "error", "the principal is not the agent under evaluation")
		setCause(DenyCauseCeilingError)
		return false, "user secret parent ceiling: invalid principal", errUserSecretParentCeiling
	}
	d, hop := a.EvaluateUserSecretParentCeilingWithChain(ctx, principal, req.Resource, explain, req.userSecretChain)
	if d.Allowed {
		if d.uatIntrinsic {
			a.RecordUATIntrinsic(ctx, SecretUsePermission, uatIntrinsicPathStep10)
		}
		return true, "user secret parent ceiling passed", nil
	}
	setCause(d.DenyCause)
	if d.DenyCause == DenyCauseCeilingError {
		return false, "user secret parent ceiling: " + d.Reason, fmt.Errorf("%w: %s", errUserSecretParentCeiling, d.Reason)
	}
	if len(note) > 0 && note[0] != nil && d.DenyCause == DenyCauseCeilingUnrecorded {
		*note[0] = hop
	}
	return false, "user secret parent ceiling: " + d.Reason, nil
}

// DescendantReadReasonMarker is appended to the reason of a delegation
// ceiling that passed only because a bounded hop admitted the status read
// of a descendant, and from there to the allowed decision's Reason
// (authz.go), so the audit record shows it. It is a fixed string.
const DescendantReadReasonMarker = "delegation ceiling: descendant status read"

// DescendantReadPassesHop reports whether edge admits permissionID only
// through the descendant status read: descendantRead is set, the
// permission is agent.read, and the edge is bounded with a ceiling version
// this code knows whose frozen IDs do not already hold agent.read. An unrecorded, principal or unknown kind, or an
// unknown ceiling version, is never admitted here; those keep their own
// rules, which fail closed (permissions.FrozenPermissionCeiling.Allows).
func DescendantReadPassesHop(edge *store.DelegationEdge, permissionID string, descendantRead bool) bool {
	if !descendantRead || permissionID != PermissionAgentRead || edge == nil || edge.Kind != store.EffectCeilingBounded {
		return false
	}
	frozen, ok := UatHopEffectCeiling(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling).Frozen()
	if !ok {
		return false
	}
	switch frozen.Version {
	case permissions.CeilingVersionUnspecified, permissions.CeilingVersionV1:
		// A ceiling that already holds agent.read allows it on the normal
		// path; only a ceiling without it needs (and records) the
		// descendant status read.
		return !frozen.Allows(PermissionAgentRead)
	default:
		return false
	}
}

// creatorLabelEditReasonMarker is appended to the reason of a delegation
// ceiling that passed only because a bounded hop admitted a direct-creator
// label edit. It is a fixed string.
const creatorLabelEditReasonMarker = "delegation ceiling: creator label edit"

// creatorLabelEditPassesHop reports whether edge admits permissionID only
// through the creator_label direct-child rule (authz_agent_labels.go):
// creatorLabelEdit is set, the permission is agent.update, and the edge is
// bounded with a known ceiling version whose frozen IDs do not already hold
// agent.update.
func creatorLabelEditPassesHop(edge *store.DelegationEdge, permissionID string, creatorLabelEdit bool) bool {
	if !creatorLabelEdit || permissionID != PermissionAgentUpdate || edge == nil || edge.Kind != store.EffectCeilingBounded {
		return false
	}
	frozen, ok := UatHopEffectCeiling(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling).Frozen()
	if !ok {
		return false
	}
	switch frozen.Version {
	case permissions.CeilingVersionUnspecified, permissions.CeilingVersionV1:
		return !frozen.Allows(PermissionAgentUpdate)
	default:
		return false
	}
}

// MaxDelegationDepth limits the delegation chain walk.
const MaxDelegationDepth = 10

// WalkDelegationChain walks the delegation chain upward from agentID and
// verifies that every delegator is live and holds permissionID for resource.
// attested states whether the starting agent's ancestry is hub-attested; it
// governs the pre-backfill allowance for a missing first edge. scopeType and
// scopeID define the delegation scope for every link.
func (a *AuthzService) WalkDelegationChain(
	ctx context.Context,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID string,
	agentID string,
	attested bool,
	scopeType, scopeID string,
	explain *[]DecisionStep,
) (bool, string, error) {
	return a.WalkDelegationChainWithCause(ctx, resource, action, permissionID, agentID, attested, scopeType, scopeID, explain, nil)
}

// WalkDelegationChainWithCause is WalkDelegationChain that also records a
// DenyCause when cause is non-nil: DenyCauseCeilingOrphaned for a delegator
// that does not resolve or is deleted and for a migration-provenance deny,
// and DenyCauseCeilingDelegatorLacksPermission for a delegator that resolves
// (including a user that is not active, for example suspended or invited)
// but does not hold the permission. After a hop's delegator-authority check
// passes, HopEffectCeilingDeny applies the hop's frozen provenance and
// effect ceiling and records ceiling_source_not_allowed, ceiling_unrecorded
// or ceiling_effect_exceeded. A lookup error is returned as an error and
// classified by the caller. Every other deny leaves cause unchanged.
//
// note, when given and non-nil, is filled from a hop's ceiling_unrecorded
// denial (see logUnrecordedHop). Only the first value is used.
func (a *AuthzService) WalkDelegationChainWithCause(
	ctx context.Context,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID string,
	agentID string,
	attested bool,
	scopeType, scopeID string,
	explain *[]DecisionStep,
	cause *DenyCause,
	note ...*unrecordedHopNote,
) (bool, string, error) {
	return a.walkDelegationChainCore(ctx, resource, action, permissionID, agentID, attested, false, false, scopeType, scopeID, explain, cause, note...)
}

// walkDelegationChainCore is WalkDelegationChainWithCause with
// descendantRead and creatorLabelEdit: each is true only when
// CheckDelegationCeiling found that the authenticated caller satisfies
// DescendantStatusReadHolds (single-agent GET) or CreatorLabelEditHolds
// (direct-child merge label PATCH). Then a bounded hop does not deny the
// respective permission (HopEffectCeilingDenyFor); every delegator check still
// runs first, at every hop. Every other caller passes false.
func (a *AuthzService) walkDelegationChainCore(
	ctx context.Context,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID string,
	agentID string,
	attested bool,
	descendantRead bool,
	creatorLabelEdit bool,
	scopeType, scopeID string,
	explain *[]DecisionStep,
	cause *DenyCause,
	note ...*unrecordedHopNote,
) (bool, string, error) {
	usedDescendantRead := false
	usedCreatorLabel := false
	allowed, reason, err := a.walkDelegationChainHops(ctx, resource, action, permissionID, agentID, attested, descendantRead, creatorLabelEdit, &usedDescendantRead, &usedCreatorLabel, scopeType, scopeID, explain, cause, note...)
	if allowed && usedDescendantRead {
		reason += " (" + DescendantReadReasonMarker + ")"
	}
	if allowed && usedCreatorLabel {
		reason += " (" + creatorLabelEditReasonMarker + ")"
	}
	return allowed, reason, err
}

// walkDelegationChainHops is the walk itself. usedDescendantRead /
// usedCreatorLabel are set when a bounded hop admitted agent.read /
// agent.update only through DescendantReadPassesHop / creatorLabelEditPassesHop.
func (a *AuthzService) walkDelegationChainHops(
	ctx context.Context,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID string,
	agentID string,
	attested bool,
	descendantRead bool,
	creatorLabelEdit bool,
	usedDescendantRead *bool,
	usedCreatorLabel *bool,
	scopeType, scopeID string,
	explain *[]DecisionStep,
	cause *DenyCause,
	note ...*unrecordedHopNote,
) (bool, string, error) {
	var hopNote *unrecordedHopNote
	if len(note) > 0 {
		hopNote = note[0]
	}

	// The delegator side is evaluated for principals other than the
	// requester, so it must never read the requester's memoized principals
	// or access constraints. Masking here covers every caller; only
	// delegation edges, keyed by delegate, stay shared.
	ctx = MaskAuthzInputs(ctx)
	addStep := func(step, detail string) {
		if explain != nil {
			*explain = append(*explain, DecisionStep{Step: step, Detail: detail})
		}
	}
	setCause := func(c DenyCause) {
		if cause != nil {
			*cause = c
		}
	}

	if permissionID == "" {
		a.logger.Error("delegation ceiling evaluated without a permission; denying",
			"principal_id", agentID, "resource_type", resource.Type, "action", string(action))
		addStep("delegation_ceiling_no_permission", "no permission to evaluate")
		return false, "delegation ceiling: no permission to evaluate", nil
	}

	visited := make(map[string]bool, MaxDelegationDepth+1)
	delegateID := agentID
	for depth := 0; ; depth++ {
		if depth > MaxDelegationDepth {
			addStep("delegation_ceiling_depth", "delegation chain exceeded maximum depth")
			return false, "delegation chain exceeded maximum depth", nil
		}
		if visited[delegateID] {
			addStep("delegation_ceiling_cycle", fmt.Sprintf("delegate %s repeats in the chain", delegateID))
			return false, "delegation chain contains a cycle", nil
		}
		visited[delegateID] = true

		allEdges, err := a.GetCachedDelegationEdges(ctx, store.DelegationPrincipalAgent, delegateID)
		if err != nil {
			addStep("delegation_ceiling_error", fmt.Sprintf("delegation edge lookup failed: %v", err))
			return false, "delegation ceiling check failed (fail-closed): " + err.Error(), err
		}

		// Only edges in the request scope count: an agent with authority in
		// project P1 does not satisfy the ceiling for a request in P2.
		edges := FilterEdgesByScope(allEdges, scopeType, scopeID)
		var active []*store.DelegationEdge
		for _, e := range edges {
			if e.Active {
				active = append(active, e)
			}
		}

		if len(active) == 0 {
			// A chain with no edge has no recorded bound, so it is denied the
			// permissions such chains never held (LegacyChainExcludedPermissions)
			// before either no-edge allowance below.
			if LegacyChainExcludedPermissions[permissionID] {
				addStep("delegation_ceiling_no_edge_excluded",
					fmt.Sprintf("no delegation edge for agent:%s; %s requires a recorded delegation", delegateID, permissionID))
				setCause(DenyCauseCeilingUnrecorded)
				return false, fmt.Sprintf("no delegation edge for agent:%s: %s requires a recorded delegation", delegateID, permissionID), nil
			}
			if depth == 0 && attested {
				// Before the edge backfill runs, hub-attested agents may
				// have no edge yet. Once the backfill marker exists every
				// agent has an edge; a missing edge then permits only
				// registered non-sensitive reads (the project read
				// baseline) and denies everything else.
				if !a.BackfillCompleted(ctx) {
					addStep("delegation_ceiling_pre_backfill",
						fmt.Sprintf("no delegation edge for local agent:%s; backfill not complete", delegateID))
					return true, "no delegation edge (pre-backfill)", nil
				}
				if CeilingReadAllowance(resource, action, permissionID) {
					addStep("delegation_ceiling_no_edge_read_allowed",
						fmt.Sprintf("no delegation edge for local agent:%s; registered non-sensitive read allowed", delegateID))
					return true, "no delegation edge (post-backfill, read-only allowed)", nil
				}
			}
			addStep("delegation_ceiling_no_edge",
				fmt.Sprintf("no delegation edge for agent:%s; no delegated authority", delegateID))
			return false, fmt.Sprintf("no delegation edge for agent:%s (no delegated authority)", delegateID), nil
		}

		// A partial unique index allows at most one active edge per
		// (delegate, scope). More than one is an invariant violation and
		// denies.
		if len(active) > 1 {
			a.logger.Error("Multiple active delegation edges found (invariant violation)",
				"principal_type", store.DelegationPrincipalAgent,
				"principal_id", delegateID,
				"active_count", len(active))
			addStep("delegation_ceiling_duplicate_edges",
				fmt.Sprintf("%d active edges for agent:%s", len(active), delegateID))
			return false, fmt.Sprintf("multiple active delegation edges for agent:%s (fail-closed on invariant violation)", delegateID), nil
		}

		edge := active[0]
		if edge.Grandfathered {
			addStep("delegation_ceiling_grandfathered_edge_provenance",
				fmt.Sprintf("edge %s has grandfathered provenance (audit only)", edge.ID))
		}

		if IsMigrationSentinel(edge) {
			allowed, reason, err := a.MigrationSentinelCeiling(resource, action, delegateID, edge, permissionID, explain)
			if !allowed && err == nil {
				setCause(DenyCauseCeilingOrphaned)
			}
			return allowed, reason, err
		}

		switch edge.DelegatorType {
		case store.DelegationPrincipalUser:
			allowed, reason, err := a.ResolveUserDelegatorAuthority(ctx, edge.DelegatorID, resource, action, permissionID, edge.ScopeType, edge.ScopeID)
			if errors.Is(err, ErrCeilingProjectAccessFault) || errors.Is(err, ErrCeilingRelationshipLookupFault) {
				addStep("delegation_ceiling_error", fmt.Sprintf("delegator user %s: %s", edge.DelegatorID, reason))
				setCause(DenyCauseResolutionError)
				return false, "delegation ceiling check failed (fail-closed): " + reason, nil
			}
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					addStep("delegation_ceiling_delegator_not_live",
						fmt.Sprintf("delegator user %s does not exist", edge.DelegatorID))
					setCause(DenyCauseCeilingOrphaned)
					return false, fmt.Sprintf("delegator %s is not live", edge.DelegatorID), nil
				}
				addStep("delegation_ceiling_error", fmt.Sprintf("delegator user lookup failed: %v", err))
				return false, "delegation ceiling check failed (fail-closed): " + err.Error(), err
			}
			if !allowed {
				addStep("delegation_ceiling_denied",
					fmt.Sprintf("delegator user %s does not hold %s: %s", edge.DelegatorID, permissionID, reason))
				setCause(DenyCauseCeilingDelegatorLacksPermission)
				return false, fmt.Sprintf("delegator %s does not hold %s", edge.DelegatorID, permissionID), nil
			}
			if c, why := HopEffectCeilingDenyFor(edge, permissionID, resource, agentID, a.DevLocalAuthorityEnabled(), descendantRead, creatorLabelEdit); c != "" {
				addStep("delegation_ceiling_effect_denied", fmt.Sprintf("edge %s: %s", edge.ID, why))
				a.logUnrecordedHop(hopNote, c, edge, permissionID)
				setCause(c)
				return false, why, nil
			}
			if DescendantReadPassesHop(edge, permissionID, descendantRead) {
				*usedDescendantRead = true
				addStep("delegation_ceiling_descendant_read",
					fmt.Sprintf("edge %s: status read of a descendant of agent:%s", edge.ID, agentID))
			}
			if creatorLabelEditPassesHop(edge, permissionID, creatorLabelEdit) {
				*usedCreatorLabel = true
				addStep("delegation_ceiling_creator_label",
					fmt.Sprintf("edge %s: label edit of a direct child of agent:%s", edge.ID, agentID))
			}
			addStep("delegation_ceiling_allowed",
				fmt.Sprintf("delegator user %s holds %s (%s)", edge.DelegatorID, permissionID, reason))
			return true, "delegation ceiling passed", nil

		case store.DelegationPrincipalAgent:
			allowed, reason, err := a.CheckAgentHoldsPermissionFor(ctx, edge.DelegatorID, permissionID, edge.ScopeType, edge.ScopeID, creatorLabelEdit)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					addStep("delegation_ceiling_delegator_not_live",
						fmt.Sprintf("delegator agent %s does not exist", edge.DelegatorID))
					setCause(DenyCauseCeilingOrphaned)
					return false, fmt.Sprintf("delegator agent %s is not live", edge.DelegatorID), nil
				}
				addStep("delegation_ceiling_error", fmt.Sprintf("delegator agent lookup failed: %v", err))
				return false, "delegation ceiling check failed (fail-closed): " + err.Error(), err
			}
			if !allowed {
				addStep("delegation_ceiling_denied",
					fmt.Sprintf("delegator agent %s does not hold %s: %s", edge.DelegatorID, permissionID, reason))
				setCause(DenyCauseCeilingDelegatorLacksPermission)
				return false, fmt.Sprintf("delegator agent %s does not hold %s: %s", edge.DelegatorID, permissionID, reason), nil
			}
			if c, why := HopEffectCeilingDenyFor(edge, permissionID, resource, agentID, a.DevLocalAuthorityEnabled(), descendantRead, creatorLabelEdit); c != "" {
				addStep("delegation_ceiling_effect_denied", fmt.Sprintf("edge %s: %s", edge.ID, why))
				a.logUnrecordedHop(hopNote, c, edge, permissionID)
				setCause(c)
				return false, why, nil
			}
			if DescendantReadPassesHop(edge, permissionID, descendantRead) {
				*usedDescendantRead = true
				addStep("delegation_ceiling_descendant_read",
					fmt.Sprintf("edge %s: status read of a descendant of agent:%s", edge.ID, agentID))
			}
			if creatorLabelEditPassesHop(edge, permissionID, creatorLabelEdit) {
				*usedCreatorLabel = true
				addStep("delegation_ceiling_creator_label",
					fmt.Sprintf("edge %s: label edit of a direct child of agent:%s", edge.ID, agentID))
			}
			addStep("delegation_ceiling_link_allowed",
				fmt.Sprintf("delegator agent %s holds %s; continuing", edge.DelegatorID, permissionID))
			delegateID = edge.DelegatorID

		default:
			addStep("delegation_ceiling_unknown_delegator",
				fmt.Sprintf("edge %s has delegator type %q", edge.ID, edge.DelegatorType))
			return false, fmt.Sprintf("delegation edge %s has an unsupported delegator type", edge.ID), nil
		}
	}
}

// unrecordedHopNote receives, from a chain walk, whether a
// ceiling_unrecorded denial came from a hop that delegation-provenance
// adoption can address: an unrecorded row (provenance version 0), denied a
// permission an adopted ceiling carries. A hop denied only because its
// provenance version is not understood is not adoptable. The note is
// descriptive: it selects response details and is never read by an
// authorization decision. It is passed as an explicit out-parameter and is
// never stored in a request context.
type unrecordedHopNote struct {
	adoptable bool
}

// Adoptable reports whether the recorded unrecorded hop is adoptable under V1.
func (n unrecordedHopNote) Adoptable() bool { return n.adoptable }

// logUnrecordedHop logs at Debug, server-side only, the delegate whose hop
// denied with ceiling_unrecorded, so an admin can correlate the denial with
// the delegation-adoption status view, and fills note when it is non-nil.
// Nothing here reaches the caller.
func (a *AuthzService) logUnrecordedHop(note *unrecordedHopNote, cause DenyCause, edge *store.DelegationEdge, permissionID string) {
	if cause != DenyCauseCeilingUnrecorded {
		return
	}
	unrecordedRow := edge.ProvenanceVersion == 0 && edge.Kind == store.EffectCeilingUnrecorded
	adoptable := unrecordedRow && AdoptionCeilingCovers(permissionID)
	if note != nil {
		note.adoptable = adoptable
	}
	if a.logger == nil {
		return
	}
	if !unrecordedRow {
		a.logger.Debug("delegation ceiling: hop with an unsupported provenance version denied a permission that requires recorded provenance",
			"delegate_id", edge.DelegateID, "scope_id", edge.ScopeID, "permission", permissionID,
			"provenance_version", edge.ProvenanceVersion)
		return
	}
	if !adoptable {
		a.logger.Debug("delegation ceiling: unrecorded hop denied a permission no adopted ceiling carries",
			"delegate_id", edge.DelegateID, "scope_id", edge.ScopeID, "permission", permissionID)
		return
	}
	a.logger.Debug("delegation ceiling: unrecorded hop denied a permission that requires recorded provenance",
		"delegate_id", edge.DelegateID, "scope_id", edge.ScopeID, "permission", permissionID,
		"remediation_path", DelegationAdoptionPath)
}

// adoptionCeilingIDs is the union of the compatibility policy V1 ceilings
// over every role, with the assigned-service-account additions.
var adoptionCeilingIDs = func() map[string]bool {
	ids := map[string]bool{}
	for _, role := range permissions.CompatibilityRoles() {
		row, _ := permissions.CompatibilityCeiling(permissions.CompatibilityPolicyV1, role, true)
		for _, id := range row {
			ids[id] = true
		}
	}
	return ids
}()

// AdoptionCeilingCovers reports whether some compatibility policy V1 ceiling
// carries permissionID. A permission no adopted ceiling carries (for
// example one registered after V1) is not addressed by adoption, so its
// ceiling_unrecorded denial does not name adoption as the remedy.
func AdoptionCeilingCovers(permissionID string) bool {
	return adoptionCeilingIDs[permissionID]
}

// HopEffectCeilingDeny applies a hop's frozen provenance and effect ceiling
// to permissionID, after the delegator-authority check has passed for the
// hop. It returns the empty cause when the hop passes. In order:
//   - a dev_local hop requires dev auth on this server and the delegator
//     user:DevUserID (the delegator-authority check has already denied a
//     missing or inactive delegator);
//   - a hop whose provenance version is not understood denies every
//     permission in RecordedProvenanceRequired;
//   - a bounded hop denies a permission its ceiling (UatHopEffectCeiling)
//     does not allow, with the self-operation exception only when the
//     resource is the acting agent;
//   - an unrecorded hop denies every permission in
//     RecordedProvenanceRequired or LegacyChainExcludedPermissions and
//     passes the rest;
//   - a principal hop passes.
func HopEffectCeilingDeny(edge *store.DelegationEdge, permissionID string, resource authzkernel.Resource, actingAgentID string, devLocalEnabled bool) (DenyCause, string) {
	return HopEffectCeilingDenyFor(edge, permissionID, resource, actingAgentID, devLocalEnabled, false, false)
}

// HopEffectCeilingDenyFor is HopEffectCeilingDeny with descendantRead and
// creatorLabelEdit (see walkDelegationChainCore): when set, a bounded hop does
// not deny agent.read (descendant status read) or agent.update (direct-child
// label edit). Neither permission has an agent scope, so no frozen ceiling
// holds it; the exceptions are limited to those exact stored-target routes,
// the way selfTarget is limited to the acting agent itself. The provenance
// checks above them still apply, and every other permission is unchanged.
func HopEffectCeilingDenyFor(edge *store.DelegationEdge, permissionID string, resource authzkernel.Resource, actingAgentID string, devLocalEnabled, descendantRead, creatorLabelEdit bool) (DenyCause, string) {
	if hasDevLocalProvenance(edge) {
		if !devLocalEnabled {
			return DenyCauseCeilingSourceNotAllowed, "delegation ceiling: " + ReasonDevLocalDisabled
		}
		if edge.DelegatorType != store.DelegationPrincipalUser || edge.DelegatorID != principal2.DevUserID {
			return DenyCauseCeilingSourceNotAllowed, "delegation ceiling: local development provenance with another delegator"
		}
	}
	if !KnownProvenanceVersion(edge.ProvenanceVersion) && RecordedProvenanceRequired[permissionID] {
		return DenyCauseCeilingUnrecorded, fmt.Sprintf("delegation ceiling: %s requires recorded provenance", permissionID)
	}
	switch edge.Kind {
	case store.EffectCeilingPrincipal:
		return "", ""
	case store.EffectCeilingUnrecorded:
		if RecordedProvenanceRequired[permissionID] || LegacyChainExcludedPermissions[permissionID] {
			return DenyCauseCeilingUnrecorded, fmt.Sprintf("delegation ceiling: %s requires recorded provenance", permissionID)
		}
		return "", ""
	default:
		if DescendantReadPassesHop(edge, permissionID, descendantRead) || creatorLabelEditPassesHop(edge, permissionID, creatorLabelEdit) {
			return "", ""
		}
		selfTarget := resource.Type == "agent" && resource.ID != "" && resource.ID == actingAgentID
		if !EffectCeilingAllows(UatHopEffectCeiling(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling), permissionID, selfTarget) {
			return DenyCauseCeilingEffectExceeded, fmt.Sprintf("delegation ceiling: %s is outside the frozen effect ceiling", permissionID)
		}
		return "", ""
	}
}

// MigrationSentinelCeiling evaluates an edge recorded by the delegation-edge
// backfill. The sentinel is not a principal and supplies no live authority:
// only registered non-sensitive reads run, bounded by the edge role frozen at
// backfill time. Every other permission (sensitive reads, attach, ports,
// messages, create, lifecycle, writes, unmapped permissions) denies.
func (a *AuthzService) MigrationSentinelCeiling(
	resource authzkernel.Resource,
	action authzkernel.Action,
	agentID string,
	edge *store.DelegationEdge,
	permissionID string,
	explain *[]DecisionStep,
) (bool, string, error) {
	addStep := func(step, detail string) {
		if explain != nil {
			*explain = append(*explain, DecisionStep{Step: step, Detail: detail})
		}
	}

	if !CeilingReadAllowance(resource, action, permissionID) {
		addStep("delegation_ceiling_migration_deny",
			fmt.Sprintf("migration-provenance edge for agent %s; %s is not a registered non-sensitive read", agentID, permissionID))
		return false, fmt.Sprintf("migration-provenance delegation permits registered non-sensitive reads only; %s denied", permissionID), nil
	}

	requiredScope := permissionToAgentScope(permissionID)
	if requiredScope == "" {
		addStep("delegation_ceiling_migration_allow_read",
			fmt.Sprintf("migration-provenance edge for agent %s; read allowed at frozen ceiling (role=%s)", agentID, edge.Role))
		return true, "migration-provenance delegation: read allowed at frozen ceiling", nil
	}
	for _, scope := range agentrole.ScopesForRole(agentrole.AgentRole(edge.Role)) {
		// The backfilled role predates the ceiling-optional role scopes, so
		// they are never covered here (LegacyChainExcludedPermissions).
		if CeilingOptionalRoleScopes[scope] {
			continue
		}
		if scope == requiredScope {
			addStep("delegation_ceiling_migration_allow_scope",
				fmt.Sprintf("migration-provenance edge for agent %s; scope %s covered by frozen ceiling (role=%s)", agentID, requiredScope, edge.Role))
			return true, "migration-provenance delegation: scope covered at frozen ceiling", nil
		}
	}
	addStep("delegation_ceiling_migration_deny_scope",
		fmt.Sprintf("migration-provenance edge for agent %s; scope %s not in frozen ceiling (role=%s)", agentID, requiredScope, edge.Role))
	return false, fmt.Sprintf("migration-provenance delegation: scope %s exceeds frozen ceiling (role=%s)", requiredScope, edge.Role), nil
}

// BackfillCompleted checks whether the delegation edge backfill migration
// has run by looking for the hub-settings marker.
//
// Caching is monotonic (R3-2): once latched to true, the value is permanent
// and the store is never re-queried. A false result (marker not yet present)
// is NOT cached — the store is re-queried on the next call so that the latch
// catches up as soon as the backfill completes. This prevents a race where
// the first call lands before the marker exists and permanently caches false,
// allowing edge-less agents for the entire process lifetime.
//
// Error handling:
//   - ErrNotFound → backfill has not run yet, return false (allow pre-backfill agents)
//   - nil (marker found) → latch true, return true (require edges, deny on absence)
//   - Any other error → return true (unknown state, fail closed — require edges)
func (a *AuthzService) BackfillCompleted(ctx context.Context) bool {
	// Fast path: once latched true, never re-query.
	if a.backfillDone.Load() {
		return true
	}
	// Not yet latched — query the store.
	_, err := a.store.GetHubSetting(ctx, "migration_delegation_edge_backfill_v1")
	if err == nil {
		a.backfillDone.Store(true)
		return true
	}
	if errors.Is(err, store.ErrNotFound) {
		// Genuinely pre-backfill. Do NOT cache — re-query next time.
		return false
	}
	// Store fault — fail closed (assume completed, require edges).
	a.logger.Error("backfillCompleted: store error, assuming completed (fail closed)", "error", err)
	return true
}

// FilterEdgesByScope returns only the edges whose scope matches the given
// scope type and ID. This prevents a cross-scope authority leak where an
// edge in project P1 could satisfy a ceiling check for a request in P2.
func FilterEdgesByScope(edges []*store.DelegationEdge, scopeType, scopeID string) []*store.DelegationEdge {
	var filtered []*store.DelegationEdge
	for _, e := range edges {
		if e.ScopeType == scopeType && e.ScopeID == scopeID {
			filtered = append(filtered, e)
		}
	}
	return filtered
}

// ResourceProjectScope returns the project ID that a resource belongs to.
// For resources of type "project", the resource itself IS the project.
// For resources with ParentType="project", the parent is the project.
// Returns "" if no project scope can be determined.
func ResourceProjectScope(r authzkernel.Resource) string {
	if r.Type == "project" && r.ID != "" {
		return r.ID
	}
	if r.ParentType == "project" && r.ParentID != "" {
		return r.ParentID
	}
	return ""
}

// GetCachedDelegationEdges retrieves delegation edges with request-scoped
// caching. It consults, in order: the existing per-decision
// DelegationCeilingCache (unchanged); then the phase-wide edges memo (see
// authz_request_inputs.go), whose key is untouched by MaskAuthzInputs, so
// this is the one input the delegation ceiling shares across decisions in a
// phase; then the store. A store error is returned directly and is never
// stored in either cache.
func (a *AuthzService) GetCachedDelegationEdges(ctx context.Context, delegateType, delegateID string) ([]*store.DelegationEdge, error) {
	edges, err := a.getCachedDelegationEdgesRaw(ctx, delegateType, delegateID)
	if err != nil {
		return nil, err
	}
	// A bulk scope re-issue dry run carries would-be edges in the context
	// (ReissueOverlay); nil everywhere else.
	return ReissueOverlayFrom(ctx).edges(delegateType, delegateID, edges), nil
}

// getCachedDelegationEdgesRaw is GetCachedDelegationEdges without the
// re-issue overlay. Its caches hold store results only.
func (a *AuthzService) getCachedDelegationEdgesRaw(ctx context.Context, delegateType, delegateID string) ([]*store.DelegationEdge, error) {
	cache := GetDelegationCeilingCache(ctx)
	key := delegateType + ":" + delegateID

	if cache != nil {
		if edges, ok := cache.edges[key]; ok {
			return edges, nil
		}
	}

	// Phase-wide edges memo: bypassed entirely on a done ctx, so a
	// cancelled request falls straight through to the store call below
	// exactly as it does with no memo installed. Success only — an
	// edge-load error is returned directly and never stored, so it can
	// never manufacture an error the store did not itself produce.
	if memo := DelegationEdgesMemoFromContext(ctx); memo != nil && ctx.Err() == nil {
		memo.mu.Lock()
		if edges, ok := memo.edges[key]; ok {
			memo.mu.Unlock()
			if cache != nil {
				cache.edges[key] = edges
			}
			return edges, nil
		}
		memo.mu.Unlock()

		edges, err := a.store.GetDelegationEdgesForDelegate(ctx, delegateType, delegateID)
		if err != nil {
			return nil, err
		}

		memo.mu.Lock()
		if existing, ok := memo.edges[key]; ok {
			edges = existing
		} else {
			memo.edges[key] = edges
		}
		memo.mu.Unlock()

		if cache != nil {
			cache.edges[key] = edges
		}
		return edges, nil
	}

	edges, err := a.store.GetDelegationEdgesForDelegate(ctx, delegateType, delegateID)
	if err != nil {
		return nil, err
	}

	if cache != nil {
		cache.edges[key] = edges
	}
	return edges, nil
}

// getCachedEffectivePermissions retrieves effective permissions with request-scoped caching.
func (a *AuthzService) getCachedEffectivePermissions(ctx context.Context, principalType, principalID, scopeType, scopeID string) ([]string, error) {
	cache := GetDelegationCeilingCache(ctx)
	key := principalType + ":" + principalID + ":" + scopeType + ":" + scopeID

	if cache != nil {
		if perms, ok := cache.perms[key]; ok {
			return perms, nil
		}
	}

	perms, err := a.GetEffectivePermissions(ctx, principalType, principalID, scopeType, scopeID)
	if err != nil {
		return nil, err
	}

	if cache != nil {
		cache.perms[key] = perms
	}
	return perms, nil
}

// ResolveUserDelegatorAuthority reports whether a user delegator is live and
// holds permissionID for resource. It never evaluates a delegation ceiling.
//
// Order: the user must exist (ErrNotFound is returned so the caller records a
// non-live link) and be active before any grant is considered, so a deleted or
// suspended user supplies no authority, including through a super-admin
// binding that outlives the account. A live user then holds the permission
// through super-admin, a role grant in the edge scope or system scope, or a
// named relationship to this resource.
//
// The relationship path applies the delegator's live access constraints and
// the common relationship stages. The credential the delegator used when the
// edge was created is not recorded on the edge; its absence is not read as
// unrestricted authority, and every restriction that can be evaluated live is
// applied.
func (a *AuthzService) ResolveUserDelegatorAuthority(
	ctx context.Context,
	userID string,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID, scopeType, scopeID string,
) (bool, string, error) {
	cache := GetDelegationCeilingCache(ctx)
	key := userID + "|" + resource.Type + "|" + resource.ID + "|" + resource.ParentType + "|" + resource.ParentID + "|" + string(action) + "|" + permissionID + "|" + scopeType + "|" + scopeID
	if cache != nil {
		if r, ok := cache.authority[key]; ok {
			return r.allowed, r.reason, r.err
		}
	}
	allowed, reason, err := a.EvaluateUserDelegatorAuthority(ctx, userID, resource, action, permissionID, scopeType, scopeID)
	if cache != nil {
		cache.authority[key] = delegatorAuthorityResult{allowed: allowed, reason: reason, err: err}
	}
	return allowed, reason, err
}

func (a *AuthzService) EvaluateUserDelegatorAuthority(
	ctx context.Context,
	userID string,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID, scopeType, scopeID string,
) (bool, string, error) {
	user, err := a.store.GetUser(ctx, userID)
	if err != nil {
		return false, fmt.Sprintf("user %s lookup failed: %v", userID, err), err
	}
	if user == nil {
		return false, fmt.Sprintf("user %s not found", userID), store.ErrNotFound
	}
	if !UserAccountActive(user) {
		return false, fmt.Sprintf("user %s is %s", userID, user.Status), nil
	}

	if a.IsSystemAdmin(ctx, userID) {
		return true, "super-admin", nil
	}

	perms, err := a.getCachedEffectivePermissions(ctx, store.RoleBindingPrincipalUser, userID, scopeType, scopeID)
	if err != nil {
		return false, "", err
	}
	if scopeType == store.RoleScopeProject {
		systemPerms, err := a.getCachedEffectivePermissions(ctx, store.RoleBindingPrincipalUser, userID, store.RoleScopeSystem, "")
		if err != nil {
			return false, "", err
		}
		// perms is returned directly from the request-scoped cache
		// (getCachedEffectivePermissions), so it must not be appended to
		// in place: doing so can write into the cached slice's backing
		// array and corrupt the cache entry for later lookups. Build a
		// new slice instead.
		combined := make([]string, 0, len(perms)+len(systemPerms))
		combined = append(combined, perms...)
		combined = append(combined, systemPerms...)
		perms = combined
	}
	for _, p := range perms {
		if p == permissionID {
			return true, "role grant", nil
		}
	}

	allowed, reason, err := a.UserRelationshipAuthority(ctx, user, resource, action, permissionID)
	if err != nil || !allowed || !RelationshipExecutionClass(resource, permissionID) {
		return allowed, reason, err
	}
	// An execution-class permission held through a relationship grant also
	// requires the delegator's admission to the agent's project.
	return a.DelegatorExecutionAdmission(ctx, user, scopeType, scopeID, permissionID, reason)
}

// ErrCeilingProjectAccessFault is returned by UserRelationshipAuthority when
// the project-access stage could not evaluate the delegator's admission.
// The chain walk records it as DenyCauseResolutionError.
var ErrCeilingProjectAccessFault = errors.New("delegator project access check failed")

// ErrCeilingRelationshipLookupFault is returned by UserRelationshipAuthority
// when a relationship fact or source-active lookup failed on a store error.
// The chain walk records it as DenyCauseResolutionError.
var ErrCeilingRelationshipLookupFault = errors.New("delegator relationship lookup failed")

// ErrCeilingHoldLookup is returned by CheckAgentHoldsPermission when the
// agent hold lookup fails. Like every other ceiling lookup fault it is
// returned by the chain walk, so the decision denies with
// DenyCauseCeilingError.
var ErrCeilingHoldLookup = errors.New("delegator agent hold lookup failed")

// UserRelationshipAuthority evaluates the named relationship grants of a live
// user delegator on resource through the common relationship stages, with the
// user's access constraints as the restriction set.
func (a *AuthzService) UserRelationshipAuthority(
	ctx context.Context,
	user *store.User,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID string,
) (bool, string, error) {
	identity := principal2.NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "")
	principal := authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindUser, ID: user.ID, Identity: identity}

	principals, err := a.AuthorizationPrincipals(ctx, identity)
	if err != nil {
		return false, "", err
	}
	closure := make(map[string]struct{}, len(principals))
	for _, p := range principals {
		closure[p.Type+":"+p.ID] = struct{}{}
	}
	restrictions := a.loadAccessConstraintRestrictions(ctx, closure, authzkernel.ResourceContext{
		ResourceType: resource.Type,
		ResourceID:   resource.ID,
		OwnerID:      resource.OwnerID,
		ProjectID:    ProjectIDForResource(resource),
		Ancestry:     resource.Ancestry,
	})

	// Stage 2c (project access) is on for the delegator: a relationship
	// grant (owner or ancestor) is honoured only while the user is admitted
	// to the project that governs the target (the stage resolves it from
	// the resource, never from the edge scope). The memo is fresh and the
	// request context is not used: the delegator is not the requester.
	out := a.EvaluateRelationshipCandidates(ctx, principal, resource, action, permissionID, restrictions, true,
		&relationshipProjectAccess{memo: &ProjectAdmissionCache{}})
	if out.accepted != nil {
		return true, "relationship grant: " + out.accepted.MatchedGrant, nil
	}
	if out.projectAccessFault {
		// The project-access lookup failed: indeterminate, fail closed.
		return false, "relationship project access check failed (fail-closed)", ErrCeilingProjectAccessFault
	}
	if out.lookupFault {
		// A relationship fact or source-active lookup failed: indeterminate, fail closed.
		return false, "relationship lookup failed (fail-closed)", ErrCeilingRelationshipLookupFault
	}
	if out.restrictedBy != "" {
		return false, "relationship grant restricted by " + out.restrictedBy, nil
	}
	return false, fmt.Sprintf("user lacks permission %s", permissionID), nil
}

// CheckAgentHoldsPermission reports whether an agent delegator is live and
// holds permissionID through its stored role scopes. A missing, deleted or
// held agent returns store.ErrNotFound so the caller records a non-live
// link. A stopped agent is live.
func (a *AuthzService) CheckAgentHoldsPermission(
	ctx context.Context,
	agentID, permissionID, scopeType, scopeID string,
) (bool, string, error) {
	return a.CheckAgentHoldsPermissionFor(ctx, agentID, permissionID, scopeType, scopeID, false)
}

func (a *AuthzService) CheckAgentHoldsPermissionFor(
	ctx context.Context,
	agentID, permissionID, scopeType, scopeID string,
	creatorLabelEdit bool,
) (bool, string, error) {
	agent, err := a.store.GetAgent(ctx, agentID)
	if err != nil {
		return false, fmt.Sprintf("agent %s lookup failed: %v", agentID, err), err
	}
	if agent == nil || !agent.DeletedAt.IsZero() {
		return false, fmt.Sprintf("agent %s is deleted", agentID), store.ErrNotFound
	}
	agent = ReissueOverlayFrom(ctx).Agent(agent)
	// A held agent (ptone/scion#3433) is not live, like a deleted one. A
	// hold lookup error is returned wrapped in ErrCeilingHoldLookup, and
	// Decide denies it with the ceiling-error cause.
	held, err := a.store.HasActiveAgentHold(ctx, agentID)
	if err != nil {
		return false, fmt.Sprintf("agent %s hold lookup failed: %v", agentID, err), fmt.Errorf("%w: %w", ErrCeilingHoldLookup, err)
	}
	if held {
		return false, fmt.Sprintf("agent %s is not live", agentID), store.ErrNotFound
	}

	role, additionalScopes := agentrole.AgentRoleAndScopes(agent)
	scopes := append(agentrole.ScopesForRole(role), additionalScopes...)
	// An agent delegator rooted at an admin-kind test identity holds no
	// scope its tokens are never issued (admin tier A3), so the ceiling it
	// passes on is no wider than its own tokens.
	scopes, err = a.ClampTestAdminRootedScopes(ctx, agent, scopes)
	if err != nil {
		return false, fmt.Sprintf("agent %s provenance root lookup failed: %v", agentID, err), fmt.Errorf("%w: %w", ErrCeilingHoldLookup, err)
	}

	requiredScope := permissionToAgentScope(permissionID)
	if requiredScope == "" {
		// Direct-child label edit (ptone/scion#9867): agent.update has no
		// agent scope, so an intermediate live, unheld agent delegator in the
		// same project passes the hop while the walk continues to the root user.
		if creatorLabelEdit && permissionID == PermissionAgentUpdate {
			if scopeType == store.RoleScopeProject && agent.ProjectID == scopeID {
				return true, "agent creator label edit delegation hop", nil
			}
			return false, fmt.Sprintf("delegator agent %s is outside project %s", agentID, scopeID), nil
		}
		// No agent scope maps to this permission: only the project read
		// baseline applies, for registered read/list permissions in the
		// agent's own project.
		for _, perm := range permissions.Registry {
			if perm.ID == permissionID {
				if perm.Action == "read" || perm.Action == "list" {
					if scopeType == store.RoleScopeProject && agent.ProjectID == scopeID {
						return true, "agent project read baseline", nil
					}
				}
				break
			}
		}
		return false, fmt.Sprintf("no agent scope maps to permission %s", permissionID), nil
	}

	for _, scope := range scopes {
		if scope == requiredScope {
			return true, "holds scope", nil
		}
	}

	return false, fmt.Sprintf("agent lacks scope %s for permission %s", requiredScope, permissionID), nil
}

// permissionToAgentScope maps a permission ID to the agent token scope
// that would grant it. Returns "" if no mapping exists.
func permissionToAgentScope(permissionID string) principal2.AgentTokenScope {
	for _, perm := range permissions.Registry {
		if perm.ID == permissionID && len(perm.AgentScopes) > 0 {
			// Return the first agent scope (they map to token scopes).
			return principal2.AgentTokenScope(perm.AgentScopes[0])
		}
	}
	return ""
}
