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
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Agent delegation codes (.design/agent-delegation.md §8.4, §11.2). The
// decision procedure records the precise code in the decision's
// AgentDelegation block and Reason; external responses collapse to the
// admitted handler's own 403 or 404.
const (
	AgentDelegationCodeCredentialNotAdmitted      = "credential_not_admitted"
	AgentDelegationCodeExperimentDisabled         = "experiment_disabled"
	AgentDelegationCodeStateMissing               = "delegated_state_missing"
	agentDelegationCodeCredentialInactive         = "credential_inactive"
	AgentDelegationCodeInvalidAudience            = "invalid_audience"
	AgentDelegationCodeGrantInactive              = "grant_inactive"
	AgentDelegationCodeSubdelegation              = "subdelegation_not_supported"
	AgentDelegationCodeIssuerInvalid              = "issuer_invalid"
	AgentDelegationCodeIssuerSuspended            = "issuer_suspended"
	AgentDelegationCodeReservedIdentity           = "reserved_identity"
	AgentDelegationCodeGrantAgentChanged          = "grant_agent_changed"
	AgentDelegationCodeIssuerNotController        = "issuer_not_controller"
	AgentDelegationCodeIssuerProjectAccess        = "issuer_project_access"
	AgentDelegationCodeAgentCredentialInvalid     = "agent_credential_invalid"
	AgentDelegationCodePermissionUnresolved       = "permission_unresolved"
	AgentDelegationCodeOutsideCeiling             = "outside_ceiling"
	AgentDelegationCodePermissionNotDelegable     = "permission_not_delegable"
	AgentDelegationCodeGrantBoundaryInvalid       = "grant_boundary_invalid"
	AgentDelegationCodeTargetUnknown              = "target_unknown"
	AgentDelegationCodeOutsideBoundary            = "outside_boundary"
	AgentDelegationCodeOutsideBoundaryEligibility = "outside_boundary_eligibility"
	AgentDelegationCodeIssuerAuthority            = "issuer_authority"
	AgentDelegationCodeEvaluationError            = "evaluation_error"
	AgentDelegationCodeLookupError                = "lookup_error"

	// Decision-record reasons finer than the external code (§8.2 steps 4
	// and 9).
	AgentDelegationReasonGrantOtherAgent = "grant_bound_to_another_agent"
	AgentDelegationReasonIssuerMissing   = "issuer_missing"
	// AgentDelegationCodeIssuerTestIdentity: the issuer is a hub test
	// identity. Test identities never hold delegation (they are refused at
	// issuance, exchange and use, like token mint).
	AgentDelegationCodeIssuerTestIdentity = "issuer_test_identity"
)

// ActorKindAgentDelegated is the actor kind recorded for an agent
// delegated actor (mutation audit actor_kind, Decision.AgentDelegation).
const ActorKindAgentDelegated = string(authzkernel.PrincipalKindAgentDelegated)

// AgentDelegationAttribution is the attribution block of a decision for an
// agent delegated credential (.design/agent-delegation.md §14.1). Field
// names match the reserved G names (e2a_no_g_column_test.go). It is
// in-memory only: no decision-audit sink records it today.
type AgentDelegationAttribution struct {
	ActorKind                 string
	ActorAgentID              string
	AuthorizingUserID         string
	SourceGrantID             string
	ParentGrantID             string
	DelegationEdgeID          string
	ExchangeAgentCredentialID string
	// AgentDelegationCode is the agent delegation code of a deny; empty on
	// allow.
	AgentDelegationCode string
	// TargetScope and AccessSource are the issuer-authority evaluation's
	// resolved target scope and project access evidence, recorded on an
	// allow (.design/agent-delegation.md §11.2).
	TargetScope  TargetScope
	AccessSource ProjectAccessSource
}

// AgentDelegationHooks are the server facts decideAgentDelegation needs
// that AuthzService does not own. Server.AuthzWiring passes them at
// construction; a missing hook denies.
type AgentDelegationHooks struct {
	// Enabled reports whether hub.agent_delegation is on right now.
	Enabled func() bool
	// Audience returns this hub's delegated-credential audience.
	Audience func() string
	// ReservedIdentity reports whether email is a reserved platform
	// identity (isReservedPlatformIdentity).
	ReservedIdentity func(email string) bool
	// Standing returns nil only when the agent is in good standing
	// (Server.agentStanding).
	Standing func(ctx context.Context, agentID string) error
	// Policy returns the hub's narrowing of the agent-delegation policy
	// (the agent_delegation_policy settings section). An error denies.
	Policy func() (opsettings.AgentDelegationPolicySettings, error)
	// AdmissionFor looks up the route admission table entry for (method, routeID)
	// in pkg/hub's agentDelegationAdmittedRoutes table (design §3.3.5).
	AdmissionFor func(method string, routeID DelegatedRouteID) (AgentDelegationAdmission, bool)
	// Now returns the current time.
	Now func() time.Time
}

func (h AgentDelegationHooks) complete() bool {
	return h.Enabled != nil && h.Audience != nil && h.ReservedIdentity != nil && h.Standing != nil && h.Policy != nil && h.AdmissionFor != nil && h.Now != nil
}

// CatalogOperationByID returns the catalog operation with id.
func CatalogOperationByID(id authzop.OperationID) (authzop.OperationSpec, bool) {
	for _, spec := range authzop.Catalog {
		if spec.ID == id {
			return spec, true
		}
	}
	return authzop.OperationSpec{}, false
}

// CatalogAdmitsDelegated reports whether spec admits the agent delegated
// principal with the agent delegated credential.
func CatalogAdmitsDelegated(spec authzop.OperationSpec) bool {
	return slices.Contains(spec.Principals, authzop.PrincipalAgentDelegated) &&
		slices.Contains(spec.Credentials, authzop.CredentialDelegatedAgent)
}

// IsAgentPhaseSuspended reports whether the agent's lifecycle phase is
// suspended.
func IsAgentPhaseSuspended(agent *store.Agent) bool {
	return agent.Phase == string(state.PhaseSuspended)
}

// IssuerControlsAgent reports whether userID is the agent's current owner
// or a user in its recorded ancestry, read from the stored agent row.
func IssuerControlsAgent(agent *store.Agent, userID string) bool {
	if agent == nil || userID == "" {
		return false
	}
	return agent.OwnerID == userID || slices.Contains(agent.Ancestry, userID)
}

// DelegatedChainCode checks the delegated request's revocation chain and
// actor state (.design/agent-delegation.md §11.2 steps 1-5c) against the
// rows the middleware loaded. It returns "" when every check passes and the
// agent delegation code of the first failure otherwise.
func (a *AuthzService) DelegatedChainCode(ctx context.Context, st *DelegatedRequestState) string {
	h := a.agentDelegation
	now := h.Now()
	c, g := st.credential, st.grant
	if c == nil || g == nil {
		return AgentDelegationCodeStateMissing
	}
	id := st.identity
	// 1. The credential is active, unexpired and for this hub.
	if c.RevokedAt != nil || !now.Before(c.ExpiresAt) {
		return agentDelegationCodeCredentialInactive
	}
	if aud := h.Audience(); aud == "" || c.Audience != aud {
		return AgentDelegationCodeInvalidAudience
	}
	// 2. The grant is the credential's, bound to the same agent, active,
	// unexpired and at ceiling version 1.
	if g.ID != c.GrantID || g.AgentID != c.AgentID || g.ID != id.grantID || g.AgentID != id.agentID {
		return AgentDelegationCodeGrantInactive
	}
	if g.RevokedAt != nil || !now.Before(g.ExpiresAt) || g.CeilingVersion != int(permissions.CeilingVersionV1) {
		return AgentDelegationCodeGrantInactive
	}
	// 3. No parent chain in v1.
	if g.ParentGrantID != "" || g.AllowSubdelegation || g.Depth != 0 {
		return AgentDelegationCodeSubdelegation
	}
	// 4. The issuer is an existing, active, local user and not a reserved
	// platform identity. Grants are issued only by a local session user
	// with a store row, so a stored issuer row is a local user.
	if st.issuer == nil || st.issuer.ID != g.IssuerUserID {
		return AgentDelegationCodeIssuerInvalid
	}
	if !UserAccountActive(st.issuer) {
		return AgentDelegationCodeIssuerSuspended
	}
	if h.ReservedIdentity(st.issuer.Email) {
		return AgentDelegationCodeReservedIdentity
	}
	// A test identity never holds delegation: this path does not run the
	// JWT row block that applies a test identity's expiry and feature
	// switch, so it refuses test identities outright.
	if !st.issuer.IsHumanKind() || store.IsReservedTestIdentityEmail(st.issuer.Email) {
		return AgentDelegationCodeIssuerTestIdentity
	}
	// 5. The actor agent: standing, not suspended, same project and
	// generation as at issuance, no reincarnation in flight.
	agent := st.agent
	if agent == nil || agent.ID != g.AgentID || !agent.DeletedAt.IsZero() {
		return AgentDelegationCodeGrantAgentChanged
	}
	if err := h.Standing(ctx, agent.ID); err != nil {
		if errors.Is(err, ErrAgentNotInStanding) {
			return AgentDelegationCodeGrantAgentChanged
		}
		return AgentDelegationCodeLookupError
	}
	if IsAgentPhaseSuspended(agent) || agent.ProjectID != g.AgentProjectID ||
		agent.Generation != g.AgentGeneration || store.ReincarnationInFlight(agent.ReincarnationState) {
		return AgentDelegationCodeGrantAgentChanged
	}
	// 5a. The issuer still controls the agent (stored row only).
	if !IssuerControlsAgent(agent, g.IssuerUserID) {
		return AgentDelegationCodeIssuerNotController
	}
	// 5b. The issuer is still admitted to the agent's project.
	if principal.IsNilIdentity(st.issuerPC.Identity) {
		return AgentDelegationCodeIssuerInvalid
	}
	adm, err := a.ProjectTargetAdmission(ctx, st.issuerPC, agent.ProjectID, AgentDelegationCreatePermission, AgentResource(agent), st.memo)
	if err != nil || !adm.Admitted {
		return AgentDelegationCodeIssuerProjectAccess
	}
	// 5c. The exchange agent credential is the one recorded, unrevoked for
	// any reason, and unexpired.
	ac := st.exchangeCred
	if ac == nil || ac.ID != c.ExchangeAgentCredentialID || ac.AgentID != agent.ID ||
		ac.RevokedAt != nil || !now.Before(ac.ExpiresAt) {
		return AgentDelegationCodeAgentCredentialInvalid
	}
	return ""
}

// BearerStageAgentDelegationCode maps an EvaluateBearerCeiling deny stage to
// its agent delegation code (.design/agent-delegation.md §11.2).
func BearerStageAgentDelegationCode(stage string) string {
	switch stage {
	case BearerStageBoundaryInvalid:
		return AgentDelegationCodeGrantBoundaryInvalid
	case BearerStageTargetUnknown:
		return AgentDelegationCodeTargetUnknown
	case BearerStageOutsideBoundary:
		return AgentDelegationCodeOutsideBoundary
	case BearerStageCeiling:
		return AgentDelegationCodeOutsideCeiling
	case BearerStageBoundaryEligibility:
		return AgentDelegationCodeOutsideBoundaryEligibility
	case BearerStageProjectAccess:
		return AgentDelegationCodeIssuerProjectAccess
	case BearerStageAuthority:
		return AgentDelegationCodeIssuerAuthority
	default:
		return AgentDelegationCodeEvaluationError
	}
}

// decideAgentDelegation is the only decision procedure for a request made
// with an agent delegated credential (.design/agent-delegation.md §11.2).
// decide routes every matched delegated principal/credential pair here
// after its classification block; none of the ordinary pipeline's steps
// run for it. Authority comes only from the grant: the request is allowed
// only when the route admits the credential, the permission is the
// operation's own, the credential ceiling and the delegation policy both
// hold it, the whole revocation chain is live, and the issuer's live
// authority on the resolved target allows it (EvaluateBearerCeiling).
// Every decision is marked AlwaysAudit; every deny carries
// DeniedByAgentDelegation. Any lookup error denies.
func (a *AuthzService) decideAgentDelegation(ctx context.Context, request AuthzRequest, _ *ProjectAdmissionCache) Decision {
	identity, _ := request.Principal.Identity.(*DelegatedAgentIdentity)
	deny := func(code string) Decision {
		return a.AgentDelegationDeny(request, identity, code)
	}

	st, spec, entry, code := a.AgentDelegationRouteChecks(ctx, identity)
	if code != "" {
		return deny(code)
	}

	// 7. Exactly one canonical permission: the explicit Permission, or the
	// table-driven resolver.
	permissionID := request.Permission
	if permissionID == "" {
		resolved, err := ResolveResourcePermission(request.Resource.Type, request.Action)
		if err != nil || resolved == "" {
			return deny(AgentDelegationCodePermissionUnresolved)
		}
		permissionID = resolved
	}
	// 7a-9. The permission is admitted on the route and held by the
	// credential, the grant and the policy. Decide never accepts the
	// route's item-filter permission.
	if code := a.AgentDelegationPermissionChecks(identity, st, spec, entry, permissionID, false); code != "" {
		return deny(code)
	}

	// 10-11. The issuer's live authority on the resolved target.
	eval, code := a.agentDelegationTargetCheck(ctx, identity, st, permissionID, request.Resource, request.TargetEvidence)
	if code != "" {
		return deny(code)
	}
	return a.AgentDelegationAllow(request, identity, st, eval)
}

// buildAgentDelegationAttribution is the attribution block of a decision for
// identity, with code on a deny.
func buildAgentDelegationAttribution(identity *DelegatedAgentIdentity, code string) *AgentDelegationAttribution {
	at := &AgentDelegationAttribution{ActorKind: ActorKindAgentDelegated, AgentDelegationCode: code}
	if identity != nil {
		at.ActorAgentID = identity.agentID
		at.AuthorizingUserID = identity.authorizingUserID
		at.SourceGrantID = identity.grantID
		at.ExchangeAgentCredentialID = identity.exchangeAgentCredID
	}
	return at
}

// AgentDelegationDeny is the decorated deny decision for request with the
// agent delegation code code.
func (a *AuthzService) AgentDelegationDeny(request AuthzRequest, identity *DelegatedAgentIdentity, code string) Decision {
	d := Decision{
		Allowed:         false,
		Reason:          "agent delegation: " + code,
		DeniedBy:        DeniedByAgentDelegation,
		AlwaysAudit:     true,
		AgentDelegation: buildAgentDelegationAttribution(identity, code),
	}
	return DecorateDecision(d, request, a.PrincipalContext(request.Principal.Identity),
		a.CredentialContext(request.Principal.Identity), AuditPermissionID(request))
}

// AgentDelegationAllow is the decorated allow decision for request, with
// the issuer-authority evaluation eval (nil when the decision has no
// single target, as for a list scope).
func (a *AuthzService) AgentDelegationAllow(request AuthzRequest, identity *DelegatedAgentIdentity, st *DelegatedRequestState, eval *BearerEvaluation) Decision {
	at := buildAgentDelegationAttribution(identity, "")
	if eval != nil {
		at.TargetScope = eval.TargetScope
		at.AccessSource = eval.AccessSource
	}
	d := Decision{
		Allowed:         true,
		Reason:          "agent delegation",
		MatchedGrant:    "agent_delegation:" + st.grant.ID,
		AlwaysAudit:     true,
		AgentDelegation: at,
	}
	return DecorateDecision(d, request, a.PrincipalContext(request.Principal.Identity),
		a.CredentialContext(request.Principal.Identity), AuditPermissionID(request))
}

// AgentDelegationRouteChecks runs §11.2 steps 0-6 for identity: the
// request state the middleware loaded, the admission table entry routeGuard
// matched, the experiment, the revocation chain and actor state, and the
// catalog admission of the operation. It returns the request state, the
// operation and the entry, and "" when every check passes; otherwise the
// agent delegation code of the first failure.
func (a *AuthzService) AgentDelegationRouteChecks(ctx context.Context, identity *DelegatedAgentIdentity) (*DelegatedRequestState, authzop.OperationSpec, AgentDelegationAdmission, string) {
	var (
		spec  authzop.OperationSpec
		entry AgentDelegationAdmission
	)
	if identity == nil {
		return nil, spec, entry, AgentDelegationCodeCredentialNotAdmitted
	}
	st := DelegatedStateFromContext(ctx)
	if st == nil || st.identity != identity {
		// The identity must be the one the middleware built for this
		// request, with its loaded rows.
		return nil, spec, entry, AgentDelegationCodeStateMissing
	}

	// 0. The operation routeGuard matched in the admission table, and the
	// experiment.
	entry, ok := DelegatedAdmissionFromContext(ctx)
	if !ok {
		return nil, spec, entry, AgentDelegationCodeCredentialNotAdmitted
	}
	if !a.agentDelegation.complete() {
		return nil, spec, entry, AgentDelegationCodeExperimentDisabled
	}
	if listed, ok := a.agentDelegation.AdmissionFor(entry.Method, entry.RouteID); !ok || listed.Operation != entry.Operation {
		return nil, spec, entry, AgentDelegationCodeCredentialNotAdmitted
	}
	if !a.agentDelegation.Enabled() {
		return nil, spec, entry, AgentDelegationCodeExperimentDisabled
	}

	// 1-5c. The revocation chain and actor state.
	if code := a.DelegatedChainCode(ctx, st); code != "" {
		return nil, spec, entry, code
	}

	// 6. The catalog admits the delegated pair for the operation (defence
	// in depth: the admission table drift test pins the same fact).
	spec, ok = CatalogOperationByID(entry.Operation)
	if !ok || !CatalogAdmitsDelegated(spec) {
		return nil, spec, entry, AgentDelegationCodeCredentialNotAdmitted
	}
	return st, spec, entry, ""
}

// AgentDelegationPermissionChecks runs §11.2 steps 7a-9 for permissionID:
// it is the operation's primary permission, a listed secondary check or,
// only when itemFilter is set, the route's item-filter permission; the
// credential ceiling and the grant's ceiling hold it; and the hub
// agent-delegation policy holds it for the grant's boundary kind. It
// returns "" or the agent delegation code of the first failure.
func (a *AuthzService) AgentDelegationPermissionChecks(identity *DelegatedAgentIdentity, st *DelegatedRequestState, spec authzop.OperationSpec, entry AgentDelegationAdmission, permissionID string, itemFilter bool) string {
	// 7a. The operation's primary permission, a listed secondary check, or
	// the item filter on the item-filter path only.
	switch {
	case itemFilter:
		if entry.ItemFilter == "" || permissionID != entry.ItemFilter {
			return AgentDelegationCodeCredentialNotAdmitted
		}
	case permissionID != spec.BasePermission && !slices.Contains(entry.Secondary, permissionID):
		return AgentDelegationCodeCredentialNotAdmitted
	}

	// 8. The credential ceiling holds it, and the credential ceiling is a
	// subset of the grant's.
	ceiling := identity.Ceiling()
	grantCeiling := permissions.FrozenPermissionCeiling{Version: permissions.CeilingVersionV1, PermissionIDs: st.grant.CeilingPermissionIDs}
	if !ceiling.Allows(permissionID) || !grantCeiling.Allows(permissionID) {
		return AgentDelegationCodeOutsideCeiling
	}

	// 9. The hub agent-delegation policy holds it for the grant's boundary
	// kind, and the hub setting has not removed it. A setting the hub
	// cannot read denies.
	narrowing, err := a.agentDelegation.Policy()
	if err != nil {
		return AgentDelegationCodeLookupError
	}
	if !AgentDelegableUnder(narrowing, permissionID, permissions.BoundaryKind(identity.Boundary().Kind)) {
		return AgentDelegationCodePermissionNotDelegable
	}
	return ""
}

// agentDelegationTargetCheck runs §11.2 steps 10-11: the issuer's live
// authority on target for permissionID, evaluated as a bearer of the
// grant's boundary with the credential's ceiling. It returns the
// evaluation and "" on allow, or the agent delegation code of the deny
// stage.
func (a *AuthzService) agentDelegationTargetCheck(ctx context.Context, identity *DelegatedAgentIdentity, st *DelegatedRequestState, permissionID string, target authzkernel.Resource, evidence TargetScopeEvidence) (*BearerEvaluation, string) {
	eval := a.EvaluateBearerCeiling(ctx, st.issuerPC, identity.Boundary(), identity.Ceiling(), permissionID, target,
		BearerOptions{Evidence: evidence, Memo: st.memo})
	if !eval.Decision.Allowed {
		return &eval, BearerStageAgentDelegationCode(eval.Stage)
	}
	return &eval, ""
}
