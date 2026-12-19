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
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// This file holds the effect-ceiling rules for delegation edges: the ceiling
// and provenance frozen when an agent is created, and the way the frozen
// ceilings of an agent's chain bound the scopes minted into its token and the
// permissions the step-10 walk allows.
//
// A ceiling has three kinds (store.EffectCeilingKind):
//   - bounded: PermissionIDs is the complete allow-list, read under Version;
//   - principal: no credential caveat; the live principal is the only bound;
//   - unrecorded: provenance was not recorded (the zero value). It never
//     carries IDs and is never read as principal.

// Structural provenance outcomes. Each one denies; none is a lookup fault.
var (
	// ErrProvenanceMissing: the agent has no active project-scoped edge and
	// is not exempt under the pre-backfill rule.
	ErrProvenanceMissing = errors.New("provenance: no active project-scoped edge")
	// ErrProvenanceAmbiguous: the agent has more than one active
	// project-scoped edge.
	ErrProvenanceAmbiguous = errors.New("provenance: more than one active project-scoped edge")
	// ErrProvenanceChain: the chain is invalid (depth, cycle, an unsupported
	// delegator type or ceiling kind, or a deleted source agent).
	ErrProvenanceChain = errors.New("provenance: chain invalid")
)

var (
	// ErrSourceNotAllowed: the source credential is not accepted as an
	// authority source on this server (an identity kind that cannot create
	// authority, or a dev_local hop that fails a local-development check).
	ErrSourceNotAllowed = errors.New("provenance: source credential not accepted on this server")
	// ErrSourceCeilingUnrecorded: the source credential's ceiling version is
	// not one FrozenPermissionCeiling.Allows interprets.
	ErrSourceCeilingUnrecorded = errors.New("provenance: source ceiling version not interpreted")
)

// Neutral reasons returned with ceiling denials.
const (
	ReasonDevLocalDisabled  = "local development authority is not enabled on this server"
	ReasonPrincipalInactive = "principal inactive"
	ReasonNoUsableRole      = "the token's scopes fit no usable agent role; add the selectors for readonly, request role=none explicitly, or create from a session"
)

// SelfOperationPermissionIDs is the reviewed list of agent permissions that
// apply only to the bearer itself. Under a bounded ceiling these are allowed
// when the target is the acting agent.
var SelfOperationPermissionIDs = []string{
	"agent.status_update",
	"agent.notify",
	"agent.token_refresh",
	"agent.port_forward",
}

// NonSelfOperationPermissionIDs lists agent-scoped permissions without a UAT
// selector that are deliberately not self operations. A bounded ceiling
// allows them only by listing them. A hop recorded from a user access token
// is the one exception: UatHopEffectCeiling adds secret.use to it, under its
// own rule (UatIntrinsicPermissionIDs), for any target. secret.use stays out
// of the self-operation set, which applies to every bounded ceiling and only
// to the bearer itself.
var NonSelfOperationPermissionIDs = []string{
	"secret.use",
	"agent.identity_token",
}

var SelfOperationSet = toPermissionSet(SelfOperationPermissionIDs)

// UatIntrinsicPermissionIDs are the agent-only permissions that a token's
// permission list cannot express and does not narrow. A session-created
// agent of the same role has their effect; each is still bound by a
// per-item relationship or ownership rule outside the ceiling.
// project.secret_read and agent.identity_token are deliberately not here.
var UatIntrinsicPermissionIDs = []string{
	"secret.deliver", "env_var.deliver", "skill_injection.deliver", "secret.use",
}

var UatIntrinsicPermissionSet = toPermissionSet(UatIntrinsicPermissionIDs)

// UatRecordedHop reports whether a recorded edge's bounded ceiling was copied
// from a user access token of the edge's own delegator — either directly
// (SourceCredentialKind == "uat") or through a consistent UAT-initiated
// scheduler/trigger hop (SourceCredentialKind == "scheduler",
// InitiatorCredentialKind == "uat", carrying a revision reference and with
// InitiatorPrincipal == SourcePrincipal == the edge's user delegator;
// headless-identity-note.md §2.2). delegatorType and delegatorID are the
// edge's delegator (for a credential not yet recorded on an edge, the
// requester, which is the source principal). Every writer records a token edge
// with that user as its delegator; an edge whose delegator or initiator is
// anyone else is inconsistent and gets no intrinsic permission.
func UatRecordedHop(delegatorType, delegatorID string, prov store.AuthorityProvenance, c store.EffectCeiling) bool {
	if c.Kind != store.EffectCeilingBounded ||
		!KnownProvenanceVersion(prov.ProvenanceVersion) ||
		prov.SourcePrincipalKind != store.DelegationPrincipalUser ||
		prov.SourcePrincipalID == "" ||
		delegatorType != store.DelegationPrincipalUser ||
		delegatorID != prov.SourcePrincipalID {
		return false
	}
	if prov.SourceCredentialKind == store.SourceCredentialUAT {
		return true
	}
	return prov.SourceCredentialKind == store.SourceCredentialScheduler &&
		prov.SourceEventID != "" &&
		prov.SourceAuthorizationRevision >= 1 &&
		prov.InitiatorCredentialKind == store.InitiatorCredentialKindUAT &&
		prov.InitiatorPrincipalKind == store.DelegationPrincipalUser &&
		prov.InitiatorPrincipalID == prov.SourcePrincipalID
}

// UatHopEffectCeiling is the ceiling a recorded hop applies: the stored ceiling,
// plus UatIntrinsicPermissionIDs when the hop is UatRecordedHop. It never
// changes a stored row: the result is a copy, and the stored ceiling's Version
// is kept, so a version FrozenPermissionCeiling.Allows does not interpret
// still denies every permission. Every reader of a hop's ceiling goes through
// it (TestUATIntrinsic_CeilingReadersUseHopCeiling pins the sites).
func UatHopEffectCeiling(delegatorType, delegatorID string, prov store.AuthorityProvenance, c store.EffectCeiling) store.EffectCeiling {
	if !UatRecordedHop(delegatorType, delegatorID, prov, c) {
		return c
	}
	ids := make([]string, 0, len(c.PermissionIDs)+len(UatIntrinsicPermissionIDs))
	ids = append(ids, c.PermissionIDs...)
	ids = append(ids, UatIntrinsicPermissionIDs...)
	out := c
	out.PermissionIDs = SortedUniqueIDs(ids)
	return out
}

// UatIntrinsicDecides reports whether the intrinsic rule alone admits
// permissionID on a hop: its stored ceiling denies it and
// UatHopEffectCeiling allows it. Explain steps and the
// scion.hub.authz.uat_intrinsic counter use it.
func UatIntrinsicDecides(delegatorType, delegatorID string, prov store.AuthorityProvenance, c store.EffectCeiling, permissionID string) bool {
	return UatIntrinsicPermissionSet[permissionID] &&
		!EffectCeilingAllows(c, permissionID, false) &&
		EffectCeilingAllows(UatHopEffectCeiling(delegatorType, delegatorID, prov, c), permissionID, false)
}

// RecordedProvenanceRequiredIDs are the permissions whose effect is issuing,
// using or delivering sensitive material. An unrecorded hop never allows
// them.
var RecordedProvenanceRequiredIDs = []string{
	"gcp_service_account.use",
	"gcp_service_account.assign",
	"project.secret_read",
	"secret.use",
	"secret.deliver",
	"env_var.deliver",
	"skill_injection.deliver",
	"agent.identity_token",
}

var RecordedProvenanceRequired = toPermissionSet(RecordedProvenanceRequiredIDs)

// PermissionAgentIdentityToken is the permission ScopeIdentityToken covers.
// FilterScopes issues the scope only under a chain ceiling that allows it.
const PermissionAgentIdentityToken = "agent.identity_token"

// LegacyChainExcludedPermissions are the permissions covered by
// CeilingOptionalRoleScopes (every additive scope added to existing role
// bundles, starting with the artifact permissions). A chain with no
// recorded bound (an unrecorded ceiling or a migration-sentinel edge) never
// held them, so it is not issued those scopes and is denied these
// permissions at use. Principal chains are unaffected: their authority is
// the live user.
//
// Every Reserved permission is in the set too. Today that keeps
// artifact.update excluded after it left project:artifact:write when it
// was marked Reserved (ptone/scion#3652). This covers a permission only
// while it is reserved: when you un-reserve a row, decide whether
// unrecorded chains may hold it, and if not, cover it with a
// ceiling-optional scope or add it to this set explicitly.
//
// user.list is not Reserved (the user list checks it) and is not in the
// set: it maps to no agent scope, so no agent role, and no unrecorded
// chain, can hold it.
var LegacyChainExcludedPermissions = toPermissionSet(append(AgentScopeCoverage(sortedOptionalRoleScopes()), permissions.ReservedIDs()...))

// sortedOptionalRoleScopes returns the keys of CeilingOptionalRoleScopes in
// sorted order.
func sortedOptionalRoleScopes() []principal.AgentTokenScope {
	out := make([]principal.AgentTokenScope, 0, len(CeilingOptionalRoleScopes))
	for s := range CeilingOptionalRoleScopes {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// HubDeliveryPermissionList is the fixed set of delivery permissions an
// agent-created edge may carry through ParentDeliverEligibility, in sorted
// order. It is derived from HubDeliveryPermissionIDs
// (authz_delivery_credential.go) so the two cannot drift.
var HubDeliveryPermissionList = sortedPermissionKeys(HubDeliveryPermissionIDs)

var HubDeliveryPermissionSet = toPermissionSet(HubDeliveryPermissionList)

// sortedPermissionKeys returns the keys of set in sorted order.
func sortedPermissionKeys(set map[string]struct{}) []string {
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	return SortedUniqueIDs(ids)
}

// ZeroCoverageScopeMapping is the reviewed table for agent scopes that cover
// no registry permission. Under a bounded ceiling such a scope is issued only
// through an entry here, and only when the ceiling allows the mapped
// permission. The GCP token scope maps to gcp_service_account.assign, the
// parent permission of gcp_service_account.use.
var ZeroCoverageScopeMapping = map[string]string{principal.ScopeGCPTokenPrefix: "gcp_service_account.assign"}

func toPermissionSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// SortedUniqueIDs returns ids sorted and de-duplicated, never nil.
func SortedUniqueIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// KnownCeilingVersion reports whether FrozenPermissionCeiling.Allows
// interprets v.
func KnownCeilingVersion(v permissions.CeilingVersion) bool {
	switch v {
	case permissions.CeilingVersionUnspecified, permissions.CeilingVersionV1:
		return true
	default:
		return false
	}
}

// KnownProvenanceVersion reports whether this binary understands provenance
// version v. Exactly version 1 is understood.
func KnownProvenanceVersion(v int) bool {
	return v == store.ProvenanceVersionV1
}

// hasDevLocalProvenance reports whether edge was recorded from the
// recognized local development user.
func hasDevLocalProvenance(edge *store.DelegationEdge) bool {
	return edge != nil && edge.SourceCredentialKind == store.SourceCredentialDevLocal
}

// EffectCeilingAllows is the one predicate for "does this frozen ceiling
// allow this permission". selfTarget is true when the resource is the bearer
// agent itself.
//   - principal: allows every permission;
//   - unrecorded: denies every permission in RecordedProvenanceRequired or
//     LegacyChainExcludedPermissions and applies the frozen legacy
//     characterization to the rest;
//   - bounded: FrozenPermissionCeiling.Allows under the recorded Version, or
//     a self operation on the bearer itself;
//   - any other kind: denies.
func EffectCeilingAllows(c store.EffectCeiling, permissionID string, selfTarget bool) bool {
	if permissionID == "" {
		return false
	}
	switch c.Kind {
	case store.EffectCeilingPrincipal:
		return true
	case store.EffectCeilingUnrecorded:
		return !RecordedProvenanceRequired[permissionID] && !LegacyChainExcludedPermissions[permissionID]
	case store.EffectCeilingBounded:
		frozen, ok := c.Frozen()
		if !ok {
			return false
		}
		if frozen.Allows(permissionID) {
			return true
		}
		return selfTarget && SelfOperationSet[permissionID]
	default:
		return false
	}
}

// AgentScopeCoverage returns the registry permission IDs whose AgentScopes
// are covered by scopes: a permission is included when any of its
// AgentScopes is in scopes. It reads permissions.Registry, never edits it,
// and never adds permissions from ZeroCoverageScopeMapping.
func AgentScopeCoverage(scopes []principal.AgentTokenScope) []string {
	want := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		want[string(s)] = true
	}
	var ids []string
	for _, perm := range permissions.Registry {
		for _, as := range perm.AgentScopes {
			if want[as] {
				ids = append(ids, perm.ID)
				break
			}
		}
	}
	return SortedUniqueIDs(ids)
}

// ZeroCoverageMappedPermission returns the reviewed permission for a scope
// with zero registry coverage, matched by prefix.
func ZeroCoverageMappedPermission(scope principal.AgentTokenScope) (string, bool) {
	s := string(scope)
	for prefix, perm := range ZeroCoverageScopeMapping {
		if strings.HasPrefix(s, prefix) && len(s) > len(prefix) {
			return perm, true
		}
	}
	return "", false
}

// CeilingAllowsScope reports whether scope may be issued under c:
//   - principal → true;
//   - unrecorded → true except for the CeilingOptionalRoleScopes (frozen
//     legacy characterization; see LegacyChainExcludedPermissions);
//   - bounded → with zero registry coverage, the scope needs a
//     ZeroCoverageScopeMapping entry whose permission c allows; otherwise
//     every covered permission is allowed by c or is a self operation;
//   - any other kind → false.
func CeilingAllowsScope(c store.EffectCeiling, scope principal.AgentTokenScope) bool {
	switch c.Kind {
	case store.EffectCeilingPrincipal:
		return true
	case store.EffectCeilingUnrecorded:
		return !CeilingOptionalRoleScopes[scope]
	case store.EffectCeilingBounded:
	default:
		return false
	}
	frozen, ok := c.Frozen()
	if !ok {
		return false
	}
	coverage := AgentScopeCoverage([]principal.AgentTokenScope{scope})
	if len(coverage) == 0 {
		perm, mapped := ZeroCoverageMappedPermission(scope)
		return mapped && frozen.Allows(perm)
	}
	for _, perm := range coverage {
		if !frozen.Allows(perm) && !SelfOperationSet[perm] {
			return false
		}
	}
	return true
}

// CeilingOptionalRoleScopes are role scopes that do not decide whether a
// role fits a ceiling (RoleFitsCeiling) or may be delegated
// (CanAgentDelegateToAgent). Every scope added to an existing agent role
// bundle (ScopesForRole) must be listed here (enforced by
// TestScopesForRole_NonOptionalScopesAreFrozen, reviewed in
// TestCeilingOptionalRoleScopesAreReviewed): a child whose ceiling does not
// allow one still gets the role, and the mint filter (CeilingAllowsScope at
// issue time) leaves the scope out of its tokens with droppedScopesWarning
// until a top-down 'scion reset-auth --reissue-scopes'. This prevents a deploy
// that adds a role scope from breaking delegation for pre-deploy agent JWTs,
// frozen bounded agent chains, or existing UAT selector sets (ptone/scion#8324).
var CeilingOptionalRoleScopes = map[principal.AgentTokenScope]bool{
	principal.ScopeProjectArtifactRead:          true,
	principal.ScopeProjectArtifactWrite:         true,
	principal.ScopeProjectArtifactRequestReview: true,
	principal.ScopeProjectArtifactAppPublish:    true,
	principal.ScopeProjectArtifactAppRespond:    true,
	principal.ScopeProjectSkillWrite:            true,
	principal.ScopeSystemOneEvaluate:            true,
}

// RoleFitsCeiling reports whether every scope of role, other than the
// CeilingOptionalRoleScopes, passes CeilingAllowsScope under c.
func RoleFitsCeiling(c store.EffectCeiling, role agentrole.AgentRole) bool {
	for _, scope := range agentrole.ScopesForRole(role) {
		if CeilingOptionalRoleScopes[scope] {
			continue
		}
		if !CeilingAllowsScope(c, scope) {
			return false
		}
	}
	return true
}

// NoUsableRoleMessage is the denial message for a defaulted role that fits
// no role above none under c. For a bounded ceiling it names the UAT
// selectors the readonly role, the smallest role above none, still needs:
// for each non-optional readonly scope, every covered permission c does not
// allow, as its registry UATScope. The names come from the static registry,
// so the message reveals nothing about any principal. It falls back to
// ReasonNoUsableRole when no selector can be named.
func NoUsableRoleMessage(c store.EffectCeiling) string {
	missing := MissingRoleSelectors(c, agentrole.AgentRoleReadOnly)
	if len(missing) == 0 {
		return ReasonNoUsableRole
	}
	return "the token's scopes fit no usable agent role; the readonly role also needs the selectors " +
		strings.Join(missing, ", ") + "; add them, request role=none explicitly, or create from a session"
}

// RoleCeilingDenialMessage is the denial message when an explicit role does
// not fit hop ceiling c, together with the sorted missing UAT selectors (nil
// when no selector list can be named). Selector names come from the static
// registry, so the message reveals nothing about any principal. c must be a
// hop ceiling (UatHopEffectCeiling passed inline by callers).
func RoleCeilingDenialMessage(c store.EffectCeiling, role agentrole.AgentRole, subject string) (string, []string) {
	missing := MissingRoleSelectors(c, role)
	if len(missing) == 0 {
		return fmt.Sprintf("the credential's scopes do not cover %s %q; request a role the token covers, request role=none explicitly, or create from a session", subject, role), nil
	}
	return fmt.Sprintf("the credential's scopes do not cover %s %q; it also needs the selectors %s; add them, request a role the token covers, request role=none explicitly, or create from a session",
		subject, role, strings.Join(missing, ", ")), missing
}

// RoleCapWarning formats the warning when a defaulted role was capped from
// `from` to `to` under hop ceiling c, together with the sorted missing UAT
// selectors for `from`. Returns ("", nil) when from == to. Selector names
// come from the static registry, so the warning reveals nothing about any
// principal. c must be a hop ceiling (UatHopEffectCeiling passed inline).
func RoleCapWarning(c store.EffectCeiling, from, to agentrole.AgentRole) (string, []string) {
	if from == to {
		return "", nil
	}
	missing := MissingRoleSelectors(c, from)
	if len(missing) == 0 {
		return fmt.Sprintf("agent role capped from %q to %q by the credential's delegation ceiling", from, to), nil
	}
	return fmt.Sprintf("agent role capped from %q to %q: the token lacks the selectors %s",
		from, to, strings.Join(missing, ", ")), missing
}

// MissingRoleSelectors returns, sorted, the UAT selectors whose permissions
// a bounded ceiling c lacks for role's non-optional scopes, using the same
// per-permission rule as CeilingAllowsScope (a self operation never
// blocks). It returns nil for any other ceiling kind, and nil when a
// selector cannot be named (a covered permission without a UAT selector,
// or a required scope with no registry coverage), so the caller never
// presents an incomplete list as the full set. c must be a hop ceiling:
// NoUsableRoleMessage, RoleCeilingDenialMessage, and RoleCapWarning are its
// only callers, and their callers pass UatHopEffectCeiling inline, which
// TestUATIntrinsic_CeilingReadersUseHopCeiling and
// TestMissingRoleSelectorsSingleCaller enforce.
func MissingRoleSelectors(c store.EffectCeiling, role agentrole.AgentRole) []string {
	if c.Kind != store.EffectCeilingBounded {
		return nil
	}
	frozen, ok := c.Frozen()
	if !ok {
		return nil
	}
	var selectors []string
	for _, scope := range agentrole.ScopesForRole(role) {
		if CeilingOptionalRoleScopes[scope] {
			continue
		}
		coverage := AgentScopeCoverage([]principal.AgentTokenScope{scope})
		if len(coverage) == 0 {
			return nil
		}
		for _, permID := range coverage {
			if frozen.Allows(permID) || SelfOperationSet[permID] {
				continue
			}
			p, ok := RegistryPermission(permID)
			if !ok || p.UATScope == "" {
				return nil
			}
			selectors = append(selectors, p.UATScope)
		}
	}
	return SortedUniqueIDs(selectors)
}

// ChildRoleWithinCeiling decides the child's stored role under the source's
// frozen ceiling. roleExplicit is true when the request named a role.
//   - an explicit role=none is always allowed;
//   - an explicit role that does not fit denies with ceiling_effect_exceeded;
//   - a defaulted role becomes the lower of role (the pre-cap role) and the
//     highest of full > baseline > readonly that fits. A defaulted pre-cap
//     role of none is kept as is (no cap applies to it). When no role above
//     none fits, it denies with ceiling_effect_exceeded; a defaulted role is
//     never capped to none.
func ChildRoleWithinCeiling(c store.EffectCeiling, role agentrole.AgentRole, roleExplicit bool) (agentrole.AgentRole, DenyCause, bool) {
	if roleExplicit {
		if role == agentrole.AgentRoleNone || RoleFitsCeiling(c, role) {
			return role, "", true
		}
		return "", DenyCauseCeilingEffectExceeded, false
	}
	if role == agentrole.AgentRoleNone {
		return role, "", true
	}
	for _, candidate := range []agentrole.AgentRole{agentrole.AgentRoleFull, agentrole.AgentRoleBaseline, agentrole.AgentRoleReadOnly} {
		if RoleFitsCeiling(c, candidate) {
			return agentrole.MinRole(role, candidate), "", true
		}
	}
	return "", DenyCauseCeilingEffectExceeded, false
}

// ChildEffectCeiling returns the ceiling for a new agent created under an
// agent parent whose own edge ceiling is source: bounded, Version V1, with
// IDs = (source bounded: the coverage IDs source allows; otherwise the
// coverage alone) ∪ parentDeliver. parentDeliver is restricted to
// HubDeliveryPermissionIDs.
func ChildEffectCeiling(source store.EffectCeiling, parentCoverage []string, parentDeliver []string) store.EffectCeiling {
	var ids []string
	if source.Kind == store.EffectCeilingBounded {
		frozen, ok := source.Frozen()
		for _, p := range parentCoverage {
			if ok && frozen.Allows(p) {
				ids = append(ids, p)
			}
		}
	} else {
		ids = append(ids, parentCoverage...)
	}
	for _, d := range parentDeliver {
		if HubDeliveryPermissionSet[d] {
			ids = append(ids, d)
		}
	}
	return store.EffectCeiling{
		Kind:          store.EffectCeilingBounded,
		Version:       permissions.CeilingVersionV1,
		PermissionIDs: SortedUniqueIDs(ids),
	}
}

// ChainCeiling is the fold of every hop's frozen ceiling on an agent's chain.
type ChainCeiling struct {
	Ceiling        store.EffectCeiling // the fold
	UnrecordedHops int                 // number of unrecorded hops on the chain
}

// ActiveProjectEdges returns the active edges of agentID in the project scope
// projectID, read from the store.
func (a *AuthzService) ActiveProjectEdges(ctx context.Context, agentID, projectID string) ([]*store.DelegationEdge, error) {
	all, err := a.store.GetDelegationEdgesForDelegate(ctx, store.DelegationPrincipalAgent, agentID)
	if err != nil {
		return nil, fmt.Errorf("delegation edge lookup for agent %s: %w", agentID, err)
	}
	all = ReissueOverlayFrom(ctx).edges(store.DelegationPrincipalAgent, agentID, all)
	var active []*store.DelegationEdge
	for _, e := range FilterEdgesByScope(all, store.RoleScopeProject, projectID) {
		if e.Active {
			active = append(active, e)
		}
	}
	return active, nil
}

// DevLocalHopUsable applies both local-development checks to a hop with
// dev_local provenance: dev-auth is enabled on this server, and the hop's
// delegator is user:DevUserID and that user is active (CheckUserAccount, the
// account-status rule shared with decide). devUserActive caches
// the GetUser result across hops of one fold. A failed check returns
// ErrSourceNotAllowed; a GetUser fault returns a wrapped lookup error.
func (a *AuthzService) DevLocalHopUsable(ctx context.Context, edge *store.DelegationEdge, devUserActive *bool) error {
	if !a.DevLocalAuthorityEnabled() {
		return fmt.Errorf("%w: %s", ErrSourceNotAllowed, ReasonDevLocalDisabled)
	}
	if edge.DelegatorType != store.DelegationPrincipalUser || edge.DelegatorID != principal.DevUserID {
		return fmt.Errorf("%w: %s", ErrSourceNotAllowed, ReasonPrincipalInactive)
	}
	if devUserActive != nil && *devUserActive {
		return nil
	}
	switch user, err := CheckUserAccount(ctx, a.store, DevUserPrincipal()); ClassifyUserAccount(user, err) {
	case AccountAllowed:
	case AccountLookupFault:
		return fmt.Errorf("local development user lookup: %w", err)
	default:
		return fmt.Errorf("%w: %s", ErrSourceNotAllowed, ReasonPrincipalInactive)
	}
	if devUserActive != nil {
		*devUserActive = true
	}
	return nil
}

// ChainEffectCeiling walks the agent's active project-scoped edges upward
// (depth ≤ MaxDelegationDepth) and folds every hop's frozen ceiling:
//   - bounded hops intersect over the registry: the result holds each
//     registry permission that every bounded hop's own Allows admits; a
//     hop recorded from a user access token contributes UatHopEffectCeiling;
//   - principal is the identity element;
//   - an unrecorded hop adds no narrowing and is counted in UnrecordedHops;
//   - a hop whose ProvenanceVersion fails KnownProvenanceVersion is counted
//     as unrecorded too, and a bounded ceiling on it intersects as usual.
//
// Result kind: bounded if any hop is bounded; otherwise unrecorded if any hop
// is unrecorded; otherwise principal.
//
// Each hop with dev_local provenance gets both local-development checks.
// The agent's own missing edge (depth 0) while the edge backfill is not
// complete is exempt and folds as one unrecorded hop; the migration sentinel
// edge folds as an unrecorded terminal hop.
//
// Errors: ErrProvenanceMissing (also wrapping ErrOwnEdgeMissing when the
// agent's own edge is the missing one, and an *AncestorEdgeMissingError
// naming the creator or ancestor otherwise), ErrProvenanceAmbiguous,
// ErrProvenanceChain, ErrSourceNotAllowed, and wrapped lookup errors. On an
// error the returned ChainCeiling is the zero value.
func (a *AuthzService) ChainEffectCeiling(ctx context.Context, agent *store.Agent) (ChainCeiling, error) {
	chain, _, err := a.ChainEffectCeilingWalk(ctx, agent)
	if err != nil {
		return ChainCeiling{}, err
	}
	return chain, nil
}

// ChainEffectCeilingWalk is ChainEffectCeiling's walk. On success it returns
// the same ChainCeiling and a nil error. On an error it also returns
// unrecordedBelow: the number of unrecorded hops (as HopUnrecorded counts
// them) strictly below the hop at which the walk stopped, the hops a
// permission check walking up from the agent passes before it reaches that
// hop. The one exception is a hop with a ceiling kind this binary does not
// know: when its provenance version is not understood either, and it passes
// any local-development checks, it is counted too, because a permission
// check denies it as unrecorded before reading the kind. Only
// reincarnateChainUnrecorded reads unrecordedBelow; every other caller goes
// through ChainEffectCeiling.
func (a *AuthzService) ChainEffectCeilingWalk(ctx context.Context, agent *store.Agent) (chain ChainCeiling, unrecordedBelow int, err error) {
	return a.chainEffectCeilingWalkWith(ctx, agent, a.ActiveProjectEdges)
}

func (a *AuthzService) chainEffectCeilingWalkWith(
	ctx context.Context,
	agent *store.Agent,
	activeProjectEdges func(ctx context.Context, agentID, projectID string) ([]*store.DelegationEdge, error),
) (chain ChainCeiling, unrecordedBelow int, err error) {
	if activeProjectEdges == nil {
		activeProjectEdges = a.ActiveProjectEdges
	}
	if agent == nil {
		return ChainCeiling{}, 0, fmt.Errorf("%w: no agent", ErrProvenanceChain)
	}
	var (
		bounded       []permissions.FrozenPermissionCeiling
		unrecorded    int
		devUserActive bool
		visited       = make(map[string]bool, MaxDelegationDepth+1)
		delegateID    = agent.ID
	)
walk:
	for depth := 0; ; depth++ {
		if depth > MaxDelegationDepth {
			return ChainCeiling{}, unrecorded, fmt.Errorf("%w: maximum depth exceeded", ErrProvenanceChain)
		}
		if visited[delegateID] {
			return ChainCeiling{}, unrecorded, fmt.Errorf("%w: agent %s repeats in the chain", ErrProvenanceChain, delegateID)
		}
		visited[delegateID] = true

		active, err := activeProjectEdges(ctx, delegateID, agent.ProjectID)
		if err != nil {
			return ChainCeiling{}, unrecorded, err
		}
		if len(active) == 0 {
			if depth == 0 && !a.BackfillCompleted(ctx) {
				unrecorded++
				break walk
			}
			if depth == 0 {
				return ChainCeiling{}, unrecorded, fmt.Errorf("%w: %w: agent %s", ErrProvenanceMissing, ErrOwnEdgeMissing, delegateID)
			}
			return ChainCeiling{}, unrecorded, fmt.Errorf("%w: %w", ErrProvenanceMissing, &AncestorEdgeMissingError{AgentID: delegateID, Depth: depth})
		}
		if len(active) > 1 {
			return ChainCeiling{}, unrecorded, fmt.Errorf("%w: agent %s", ErrProvenanceAmbiguous, delegateID)
		}
		edge := active[0]
		below := unrecorded // unrecorded hops below this one
		if IsMigrationSentinel(edge) {
			unrecorded++
			break walk
		}

		switch edge.Kind {
		case store.EffectCeilingBounded:
			// The intrinsic additions of a token hop enter before the fold,
			// so a narrower hop anywhere on the chain still bounds them.
			frozen, _ := UatHopEffectCeiling(edge.DelegatorType, edge.DelegatorID, edge.AuthorityProvenance, edge.EffectCeiling).Frozen()
			bounded = append(bounded, frozen)
		case store.EffectCeilingPrincipal, store.EffectCeilingUnrecorded:
		default:
			// A permission check (HopEffectCeilingDeny) applies a dev_local
			// hop's checks, then denies a hop whose provenance version is not
			// understood with ceiling_unrecorded, before it reads the kind.
			// unrecordedBelow counts such a hop as unrecorded, so it agrees.
			chainErr := fmt.Errorf("%w: edge %s has ceiling kind %q", ErrProvenanceChain, edge.ID, edge.Kind)
			if KnownProvenanceVersion(edge.ProvenanceVersion) {
				return ChainCeiling{}, below, chainErr
			}
			if hasDevLocalProvenance(edge) {
				if err := a.DevLocalHopUsable(ctx, edge, &devUserActive); err != nil {
					return ChainCeiling{}, below, err
				}
			}
			return ChainCeiling{}, below + 1, chainErr
		}
		if HopUnrecorded(edge) {
			unrecorded++
		}

		if hasDevLocalProvenance(edge) {
			if err := a.DevLocalHopUsable(ctx, edge, &devUserActive); err != nil {
				return ChainCeiling{}, below, err
			}
		}

		switch edge.DelegatorType {
		case store.DelegationPrincipalUser:
			break walk
		case store.DelegationPrincipalAgent:
			delegateID = edge.DelegatorID
		default:
			return ChainCeiling{}, below, fmt.Errorf("%w: edge %s has delegator type %q", ErrProvenanceChain, edge.ID, edge.DelegatorType)
		}
	}

	return ChainCeiling{Ceiling: FoldCeilings(bounded, unrecorded), UnrecordedHops: unrecorded}, 0, nil
}

// HopUnrecorded reports whether one active edge is an unrecorded hop as
// ChainEffectCeiling counts it: the migration sentinel, an edge with the
// unrecorded ceiling kind, or an edge whose provenance version fails
// KnownProvenanceVersion (provenance version 0 included).
func HopUnrecorded(edge *store.DelegationEdge) bool {
	return IsMigrationSentinel(edge) ||
		edge.Kind == store.EffectCeilingUnrecorded ||
		!KnownProvenanceVersion(edge.ProvenanceVersion)
}

// ErrOwnEdgeMissing marks a ChainEffectCeiling ErrProvenanceMissing that was
// found at depth 0: the agent itself has no active edge in its project (after
// the edge backfill completed). The returned error wraps both sentinels, so
// errors.Is(err, ErrProvenanceMissing) still holds.
var ErrOwnEdgeMissing = errors.New("provenance: the agent has no edge of its own")

// AncestorEdgeMissingError is the detail of a ChainEffectCeiling
// ErrProvenanceMissing found above depth 0: AgentID is the agent's creator
// (Depth 1) or a further ancestor (Depth > 1) that has no active edge in the
// agent's project: for example it was deleted, its own delegator was
// deleted, its create was rolled back, or (in stored or legacy data) it is
// in another project. The walk wraps it together with
// ErrProvenanceMissing, so errors.Is(err, ErrProvenanceMissing) still holds.
type AncestorEdgeMissingError struct {
	AgentID string
	Depth   int
}

func (e *AncestorEdgeMissingError) Error() string {
	if e.Depth == 1 {
		return "creator agent " + e.AgentID
	}
	return fmt.Sprintf("ancestor agent %s (%d levels up)", e.AgentID, e.Depth)
}

// FoldCeilings returns the fold of the bounded hops' ceilings: bounded V1
// over the registry permissions every bounded hop allows when there is any
// bounded hop; otherwise unrecorded when unrecordedHops > 0; otherwise
// principal.
func FoldCeilings(bounded []permissions.FrozenPermissionCeiling, unrecordedHops int) store.EffectCeiling {
	if len(bounded) == 0 {
		if unrecordedHops > 0 {
			return store.EffectCeiling{Kind: store.EffectCeilingUnrecorded}
		}
		return store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	}
	ids := []string{}
	for _, perm := range permissions.Registry {
		allowed := true
		for _, f := range bounded {
			if !f.Allows(perm.ID) {
				allowed = false
				break
			}
		}
		if allowed {
			ids = append(ids, perm.ID)
		}
	}
	return store.EffectCeiling{
		Kind:          store.EffectCeilingBounded,
		Version:       permissions.CeilingVersionV1,
		PermissionIDs: SortedUniqueIDs(ids),
	}
}

// ScopeCeilings is the single input set for every agent-token scope filter.
// Mint, refresh, the scheduler's agent fire identity, the service-account
// parent ceiling's agent source and EffectiveAgentAuthority obtain it from
// loadScopeCeilings and pass it to FilterScopes; no other code filters an
// agent's scope list by a ceiling.
type ScopeCeilings struct {
	Chain ChainCeiling // ChainEffectCeiling(agent)
	// Assignments are the agent's active service-account assignment rows,
	// as loaded. Rows are never dropped, so a row that fails a check is
	// never read as "no row".
	Assignments []store.AgentServiceAccountAssignment
	// DevLocalUsable is true when no loaded row has local-development
	// provenance, or every such row passes both local-development checks.
	// The zero value is false, so a ScopeCeilings built without
	// loadScopeCeilings withholds the GCP token scope of such a row.
	DevLocalUsable bool
}

// assignmentHasDevLocalProvenance reports whether an assignment was recorded
// from the local development user, directly or by the scheduler under a
// revision that user authorized.
func assignmentHasDevLocalProvenance(a store.AgentServiceAccountAssignment) bool {
	if a.SourceCredentialKind == store.SourceCredentialDevLocal {
		return true
	}
	return a.SourceCredentialKind == store.SourceCredentialScheduler &&
		a.InitiatorCredentialKind == store.InitiatorCredentialKindDevLocal
}

// loadScopeCeilings loads the scope-filter inputs. It performs no filtering.
//
// For each assignment row with local-development provenance it applies the
// local-development checks in this order, setting DevLocalUsable to false on
// the first that fails: dev authority is enabled on this server (no lookup
// when it is not); the row's source principal is user DevUserID (no lookup
// on a mismatch); then, at most once per load, that user exists and is
// active. A failed check is not an error: mint withholds only that
// account's GCP token scope.
//
// Errors: those of ChainEffectCeiling, and wrapped lookup errors from the
// assignment store or from the local development user lookup.
func (a *AuthzService) loadScopeCeilings(ctx context.Context, agent *store.Agent) (ScopeCeilings, error) {
	chain, err := a.ChainEffectCeiling(ctx, agent)
	if err != nil {
		return ScopeCeilings{}, err
	}
	rows, err := a.store.GetActiveAgentServiceAccountAssignments(ctx, agent.ID)
	if err != nil {
		return ScopeCeilings{}, fmt.Errorf("service-account assignment lookup for agent %s: %w", agent.ID, err)
	}
	sc := ScopeCeilings{Chain: chain, Assignments: rows, DevLocalUsable: true}
	devUserChecked := false
	for _, row := range rows {
		if !assignmentHasDevLocalProvenance(row) || !sc.DevLocalUsable {
			continue
		}
		if !a.DevLocalAuthorityEnabled() {
			sc.DevLocalUsable = false
			continue
		}
		if row.SourcePrincipalKind != store.DelegationPrincipalUser || row.SourcePrincipalID != principal.DevUserID {
			sc.DevLocalUsable = false
			continue
		}
		if devUserChecked {
			continue
		}
		devUserChecked = true
		switch user, err := CheckUserAccount(ctx, a.store, DevUserPrincipal()); ClassifyUserAccount(user, err) {
		case AccountAllowed:
		case AccountLookupFault:
			return ScopeCeilings{}, fmt.Errorf("local development user lookup: %w", err)
		default:
			sc.DevLocalUsable = false
		}
	}
	return sc, nil
}

// assignmentAllowsGCPScope is the assignment rule for the GCP token scope
// of one service account (scope is exactly GCPTokenScopeForSA of it):
//   - no active row → true: the agent's account was assigned before
//     assignments were recorded, and only the chain rule applies;
//   - more than one row → false (ambiguous);
//   - one row → true only when the row is for exactly this account (never a
//     prefix match), carries a known provenance version and a recorded
//     ceiling that allows gcp_service_account.assign, and, when it has
//     local-development provenance, sc.DevLocalUsable.
//
// Every write that sets an assign-mode identity records a row in the same
// transaction, so "no row" never means a writer skipped the record.
func assignmentAllowsGCPScope(sc ScopeCeilings, scope principal.AgentTokenScope) bool {
	switch len(sc.Assignments) {
	case 0:
		return true
	case 1:
	default:
		return false
	}
	row := sc.Assignments[0]
	if row.ServiceAccountID == "" || principal.GCPTokenScopeForSA(row.ServiceAccountID) != scope {
		return false
	}
	if !KnownProvenanceVersion(row.ProvenanceVersion) || row.Kind == store.EffectCeilingUnrecorded {
		return false
	}
	if !EffectCeilingAllows(UatHopEffectCeiling(row.SourcePrincipalKind, row.SourcePrincipalID, row.AuthorityProvenance, row.EffectCeiling), GcpServiceAccountAssignPermission, false) {
		return false
	}
	if assignmentHasDevLocalProvenance(row) && !sc.DevLocalUsable {
		return false
	}
	return true
}

// FilterScopes is the one pure scope filter. It returns the candidates, in
// order, less every scope that fails either rule:
//  1. the chain rule, CeilingAllowsScope(chain, scope);
//  2. for a GCP token scope (prefix ScopeGCPTokenPrefix) only, the
//     assignment rule, assignmentAllowsGCPScope(sc, scope);
//  3. for ScopeIdentityToken only, the recorded-provenance rule: the chain
//     ceiling must allow agent.identity_token (EffectCeilingAllows), so an
//     unrecorded chain, which CeilingAllowsScope alone would admit, never
//     gets it.
//
// chain is passed separately from sc so a caller can pass a projected chain
// ceiling; FilterScopes never reads sc.Chain.
func FilterScopes(candidates []principal.AgentTokenScope, chain store.EffectCeiling, sc ScopeCeilings) []principal.AgentTokenScope {
	out := make([]principal.AgentTokenScope, 0, len(candidates))
	for _, scope := range candidates {
		if !CeilingAllowsScope(chain, scope) {
			continue
		}
		if strings.HasPrefix(string(scope), principal.ScopeGCPTokenPrefix) && !assignmentAllowsGCPScope(sc, scope) {
			continue
		}
		if scope == principal.ScopeIdentityToken && !EffectCeilingAllows(chain, PermissionAgentIdentityToken, false) {
			continue
		}
		out = append(out, scope)
	}
	return out
}

// MintCandidateScopes returns the scopes a mint starts from: the role scopes
// plus the config-derived scopes from agentRoleAndScopes, de-duplicated.
// When mintDevAuthOverride is set, a role below full (including none) is
// raised to full before its scopes are taken. When mintIdentityTokenScope is
// set (server.oidc.agent_identity_tokens), ScopeIdentityToken is added for
// every role above none; FilterScopes then issues it only under a chain
// ceiling that allows agent.identity_token. As the final step, shell
// execution containers are capped to scopes ∩ ShellRuntimeScopes
// (ptone/scion#9743).
func (a *AuthzService) MintCandidateScopes(agent *store.Agent) []principal.AgentTokenScope {
	role, additional := agentrole.AgentRoleAndScopes(agent)
	if a != nil && a.mintDevAuthOverride && agentrole.CompareRoles(role, agentrole.AgentRoleFull) < 0 {
		role = agentrole.AgentRoleFull
	}
	scopes := agentrole.ScopesForRole(role)
	if a != nil && a.mintIdentityTokenScope && len(scopes) > 0 {
		additional = append(append([]principal.AgentTokenScope{}, additional...), principal.ScopeIdentityToken)
	}
	seen := make(map[principal.AgentTokenScope]bool, len(scopes)+len(additional))
	for _, s := range scopes {
		seen[s] = true
	}
	for _, s := range additional {
		if !seen[s] {
			scopes = append(scopes, s)
			seen[s] = true
		}
	}
	return capShellRuntimeScopes(agent, scopes)
}

// CeilingFilteredAgentScopes returns the agent-token scopes a mint or refresh
// may issue for agent, given the candidate scopes:
//
//	sc, err := a.loadScopeCeilings(ctx, agent)
//	return FilterScopes(candidates, sc.Chain.Ceiling, sc), err
//
// Errors: those of ChainEffectCeiling.
//
// For an agent rooted at an admin-kind test identity the result is then
// clamped (ClampTestAdminRootedScopes, admin tier A3).
func (a *AuthzService) CeilingFilteredAgentScopes(ctx context.Context, agent *store.Agent, candidates []principal.AgentTokenScope) ([]principal.AgentTokenScope, error) {
	scopes, err := a.chainFilteredAgentScopes(ctx, agent, candidates)
	if err != nil {
		return nil, err
	}
	return a.ClampTestAdminRootedScopes(ctx, agent, scopes)
}

// chainFilteredAgentScopes is CeilingFilteredAgentScopes without the
// test-admin clamp: the scopes the agent's chain ceilings allow. Only the
// coverage of a child edge's ceiling uses it (AgentRowEffectCeiling): the
// clamp is not frozen into edges, because every descendant of an agent
// rooted at an admin-kind identity inherits that root and has its own
// tokens clamped at mint. Freezing it would make the full role never fit
// such an agent's sub-agents and change the A2 delivery eligibility, which
// stays as it was.
func (a *AuthzService) chainFilteredAgentScopes(ctx context.Context, agent *store.Agent, candidates []principal.AgentTokenScope) ([]principal.AgentTokenScope, error) {
	sc, err := a.loadScopeCeilings(ctx, agent)
	if err != nil {
		return nil, err
	}
	return FilterScopes(candidates, sc.Chain.Ceiling, sc), nil
}

// DeliverIDsAllowedByChain is the pure step of ParentDeliverEligibility: the
// delivery permissions the chain allows, exactly when the chain has no
// unrecorded hop and its ceiling is not unrecorded. No self-operation
// exception applies.
func DeliverIDsAllowedByChain(chain ChainCeiling) []string {
	if chain.UnrecordedHops != 0 || chain.Ceiling.Kind == store.EffectCeilingUnrecorded {
		return nil
	}
	var ids []string
	for _, d := range HubDeliveryPermissionList {
		if EffectCeilingAllows(chain.Ceiling, d, false) {
			ids = append(ids, d)
		}
	}
	return ids
}

// IsStructuralProvenanceError reports whether err is a structural chain
// outcome (missing, ambiguous or invalid chain, or a source that is not
// accepted) rather than a lookup fault.
func IsStructuralProvenanceError(err error) bool {
	return errors.Is(err, ErrProvenanceMissing) ||
		errors.Is(err, ErrProvenanceAmbiguous) ||
		errors.Is(err, ErrProvenanceChain) ||
		errors.Is(err, ErrSourceNotAllowed) ||
		errors.Is(err, ErrSourceCeilingUnrecorded)
}

// ParentDeliverEligibility returns the delivery permissions an edge created
// by parent agent P may carry: each of HubDeliveryPermissionList that P's
// whole chain allows (DeliverIDsAllowedByChain over ChainEffectCeiling(P)).
// A structural chain outcome yields (nil, nil); a lookup fault is returned.
func (a *AuthzService) ParentDeliverEligibility(ctx context.Context, parent *store.Agent) ([]string, error) {
	chain, err := a.ChainEffectCeiling(ctx, parent)
	if err != nil {
		if IsStructuralProvenanceError(err) {
			return nil, nil
		}
		return nil, err
	}
	return DeliverIDsAllowedByChain(chain), nil
}

// CeilingDenyCauseForError maps a ceiling or provenance error to its
// DenyCause. ok is false for a lookup fault (the caller maps it to 503).
func CeilingDenyCauseForError(err error) (DenyCause, bool) {
	switch {
	case errors.Is(err, ErrSourceNotAllowed):
		return DenyCauseCeilingSourceNotAllowed, true
	case errors.Is(err, ErrSourceCeilingUnrecorded):
		return DenyCauseCeilingUnrecorded, true
	case errors.Is(err, ErrProvenanceMissing),
		errors.Is(err, ErrProvenanceAmbiguous),
		errors.Is(err, ErrProvenanceChain):
		return DenyCauseCeilingOrphaned, true
	default:
		return "", false
	}
}

// SourceEffectCeiling returns the ceiling and provenance to freeze for a
// write authorized by an interactive request identity. It type-switches on
// the concrete identity:
//   - *AuthenticatedUser (session): principal, provenance session;
//   - the recognized local development user (isTrustedLocalDevUser):
//     principal, provenance dev_local;
//   - *ScopedUserIdentity (UAT) whose ceiling version Allows interprets:
//     bounded, with the UAT's Version and IDs copied unchanged; any other
//     version → ErrSourceCeilingUnrecorded;
//   - *agentIdentityWrapper with verified claims, parent agent P: bounded V1
//     over P's current coverage (bounded further by P's own edge ceiling)
//     plus ParentDeliverEligibility(P). When P has no active edge, the
//     coverage-only form applies while the edge backfill is not complete;
//     otherwise ErrProvenanceMissing;
//   - every other identity, including nil and typed-nil pointers →
//     ErrSourceNotAllowed.
//
// It does not consult the principal's live grants; the walk does that at use
// time. Callers write nothing on any error.
func (a *AuthzService) SourceEffectCeiling(ctx context.Context, identity principal.Identity) (store.EffectCeiling, store.AuthorityProvenance, error) {
	switch id := identity.(type) {
	case *principal.ScopedUserIdentity:
		if id == nil || id.UserIdentity == nil {
			return store.EffectCeiling{}, store.AuthorityProvenance{}, ErrSourceNotAllowed
		}
		return a.uatSourceEffectCeiling(ctx, id)
	case *principal.AuthenticatedUser:
		if id == nil || id.ID() == "" {
			return store.EffectCeiling{}, store.AuthorityProvenance{}, ErrSourceNotAllowed
		}
		return store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourcePrincipalKind:  store.DelegationPrincipalUser,
			SourcePrincipalID:    id.ID(),
			SourceCredentialKind: store.SourceCredentialSession,
		}, nil
	default:
		kind, agentID := a.effectSource(identity)
		switch kind {
		case hubdeps.EffectSourceTrustedLocalDev:
			return store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, store.AuthorityProvenance{
				ProvenanceVersion:    store.ProvenanceVersionV1,
				SourcePrincipalKind:  store.DelegationPrincipalUser,
				SourcePrincipalID:    principal.DevUserID,
				SourceCredentialKind: store.SourceCredentialDevLocal,
			}, nil
		case hubdeps.EffectSourceHubAgentJWT:
			if agentID == "" {
				return store.EffectCeiling{}, store.AuthorityProvenance{}, ErrSourceNotAllowed
			}
			tokenID := ""
			if ag, ok := identity.(principal.AgentIdentity); ok && !principal.IsNilIdentity(ag) {
				tokenID = ag.TokenID()
			}
			return a.agentSourceEffectCeiling(ctx, agentID, tokenID)
		default:
			return store.EffectCeiling{}, store.AuthorityProvenance{}, ErrSourceNotAllowed
		}
	}
}

// uatSourceEffectCeiling is SourceEffectCeiling's UAT row.
func (a *AuthzService) uatSourceEffectCeiling(ctx context.Context, id *principal.ScopedUserIdentity) (store.EffectCeiling, store.AuthorityProvenance, error) {
	ceiling := id.Ceiling()
	if !KnownCeilingVersion(ceiling.Version) {
		return store.EffectCeiling{}, store.AuthorityProvenance{}, ErrSourceCeilingUnrecorded
	}
	ids := make([]string, len(ceiling.PermissionIDs))
	copy(ids, ceiling.PermissionIDs)
	boundary := id.Boundary()
	ec := store.EffectCeiling{
		Kind:              store.EffectCeilingBounded,
		Version:           ceiling.Version,
		PermissionIDs:     ids,
		BoundaryKind:      string(boundary.Kind),
		BoundaryProjectID: boundary.ProjectID,
	}
	if credID := id.CredentialID(); credID != "" {
		tok, err := a.store.GetUserAccessToken(ctx, credID)
		switch {
		case err == nil && tok != nil && tok.ExpiresAt != nil:
			exp := *tok.ExpiresAt
			ec.SourceExpiresAt = &exp
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return store.EffectCeiling{}, store.AuthorityProvenance{}, fmt.Errorf("access token lookup: %w", err)
		}
	}
	return ec, store.AuthorityProvenance{
		ProvenanceVersion:    store.ProvenanceVersionV1,
		SourcePrincipalKind:  store.DelegationPrincipalUser,
		SourcePrincipalID:    id.ID(),
		SourceCredentialKind: store.SourceCredentialUAT,
		SourceCredentialID:   id.CredentialID(),
	}, nil
}

// agentSourceEffectCeiling is SourceEffectCeiling's agent row.
func (a *AuthzService) agentSourceEffectCeiling(ctx context.Context, agentID, tokenID string) (store.EffectCeiling, store.AuthorityProvenance, error) {
	parent, err := a.store.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.EffectCeiling{}, store.AuthorityProvenance{}, fmt.Errorf("%w: source agent %s not found", ErrProvenanceChain, agentID)
		}
		return store.EffectCeiling{}, store.AuthorityProvenance{}, fmt.Errorf("source agent lookup: %w", err)
	}
	ec, err := a.AgentRowEffectCeiling(ctx, parent)
	if err != nil {
		return store.EffectCeiling{}, store.AuthorityProvenance{}, err
	}
	return ec, store.AuthorityProvenance{
		ProvenanceVersion:    store.ProvenanceVersionV1,
		SourcePrincipalKind:  store.DelegationPrincipalAgent,
		SourcePrincipalID:    parent.ID,
		SourceCredentialKind: store.SourceCredentialAgent,
		SourceCredentialID:   tokenID,
	}, nil
}

// AgentRowEffectCeiling returns the ceiling an authority-producing write by
// the stored agent parent carries (the agent row of SourceEffectCeiling):
// bounded V1 over parent's current coverage, bounded further by parent's own
// edge ceiling, plus ParentDeliverEligibility(parent). When parent has no
// active edge, the coverage-only form applies while the edge backfill is not
// complete; otherwise ErrProvenanceMissing. A nil or deleted parent is
// ErrProvenanceChain.
func (a *AuthzService) AgentRowEffectCeiling(ctx context.Context, parent *store.Agent) (store.EffectCeiling, error) {
	if parent == nil || !parent.DeletedAt.IsZero() {
		return store.EffectCeiling{}, fmt.Errorf("%w: source agent deleted", ErrProvenanceChain)
	}

	active, err := a.ActiveProjectEdges(ctx, parent.ID, parent.ProjectID)
	if err != nil {
		return store.EffectCeiling{}, err
	}
	if len(active) > 1 {
		return store.EffectCeiling{}, fmt.Errorf("%w: agent %s", ErrProvenanceAmbiguous, parent.ID)
	}
	if len(active) == 0 && a.BackfillCompleted(ctx) {
		return store.EffectCeiling{}, fmt.Errorf("%w: agent %s", ErrProvenanceMissing, parent.ID)
	}

	// Unclamped on purpose (chainFilteredAgentScopes): the child's own
	// tokens are clamped at mint when its root is an admin-kind identity.
	scopes, err := a.chainFilteredAgentScopes(ctx, parent, a.MintCandidateScopes(parent))
	if err != nil {
		return store.EffectCeiling{}, err
	}
	coverage := AgentScopeCoverage(scopes)

	var (
		parentCeiling store.EffectCeiling
		deliver       []string
	)
	if len(active) == 1 {
		parentCeiling = UatHopEffectCeiling(active[0].DelegatorType, active[0].DelegatorID, active[0].AuthorityProvenance, active[0].EffectCeiling)
		deliver, err = a.ParentDeliverEligibility(ctx, parent)
		if err != nil {
			return store.EffectCeiling{}, err
		}
	}

	ec := ChildEffectCeiling(parentCeiling, coverage, deliver)
	ec.BoundaryKind = string(permissions.BoundaryKindProject)
	ec.BoundaryProjectID = parent.ProjectID
	return ec, nil
}
