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
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokerbudget"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
)

// baseDeps is the live view of *Server that implements every hubdeps
// capability. Rules (P3-1 §2.2): read at call time, never snapshot; never
// return a typed nil inside an interface; call the original function; no
// side effects; no package state; value receiver (zero alloc).
type baseDeps struct {
	s *Server //nolint:unused // reserved for A4/R2 getters (design §3.2.2)
}

var (
	_ hubdeps.Attestor           = baseDeps{}
	_ hubdeps.Callers            = baseDeps{}
	_ hubdeps.IdentityClassifier = baseDeps{}
	_ hubdeps.AgentIdentities    = baseDeps{}
)

// explicitIdentityClassification is an opt-in marker for hub-local test fake
// identity types that need a PrincipalKind/CredentialKind from
// baseDeps.Contexts without being one of the explicitly classified concrete
// production types (ptone/scion#2123). The method is unexported for the same
// reason localAncestryProvenance is: no type outside package hub can implement
// it, so classification can never be forged by an external caller.
type explicitIdentityClassification interface {
	authzClassification() (PrincipalKind, CredentialKind)
}

// principalContextForIdentity classifies identity using authz's native arms
// composed with the hub IdentityClassifier. Hub callers keep calling this
// unchanged.
func principalContextForIdentity(identity Identity) PrincipalContext {
	return ClassifyPrincipal(identity, baseDeps{})
}

// credentialContextForIdentity classifies identity using authz's native arms
// composed with the hub IdentityClassifier. Hub callers keep calling this
// unchanged.
func credentialContextForIdentity(identity Identity) CredentialContext {
	return ClassifyCredential(identity, baseDeps{})
}

// newAuthzServiceWith creates an AuthzService wired with hubSeams() and w.
// Together with (*AuthzService).withStore (which forwards an existing
// service's own seams), these are the only non-test callers of
// newAuthzServiceWithSeams (authz.New at A3-p4), enforced by the C1 guard
// (authz_seams_guard_test.go).
func newAuthzServiceWith(s store.Store, logger *slog.Logger, w authzWiring) *AuthzService {
	return newAuthzServiceWithSeams(s, logger, hubSeams(), w)
}

// NewAuthzService creates a new AuthzService with production hub seams and
// zero (fail-closed) security wiring.
func NewAuthzService(s store.Store, logger *slog.Logger) *AuthzService {
	return newAuthzServiceWith(s, logger, authzWiring{})
}

// AuthzRequestFromContext builds a request from authentication middleware
// context using hub's Callers and IdentityClassifier seams.
func AuthzRequestFromContext(ctx context.Context, resource Resource, action Action) AuthzRequest {
	return authzRequestFromContextWith(ctx, baseDeps{}, baseDeps{}, resource, action)
}

// isLegacyPreSplitAgentJWT reports whether identity is a genuine pre-split
// hub-signed agent JWT: one that ValidateAgentToken actually verified and
// found carried no scope_schema claim on the wire (AgentTokenClaims.
// legacyScopeSchema). Direct construction of an AgentTokenClaims literal never
// sets legacyScopeSchema, and non-hub-JWT AgentIdentity implementations always
// report false.
func isLegacyPreSplitAgentJWT(identity AgentIdentity) bool {
	wrapped, ok := identity.(*agentIdentityWrapper)
	return ok && wrapped != nil && wrapped.AgentTokenClaims != nil && wrapped.legacyScopeSchema
}

// effectiveAgentScopes applies the ptone/scion#2339 pre-split compatibility
// rule using the hub IdentityClassifier.
func effectiveAgentScopes(agent AgentIdentity) []AgentTokenScope {
	return effectiveAgentScopesWith(agent, baseDeps{})
}

// BuildDecisionAuditRecord builds a *store.DecisionAuditRecord from an
// AuthzRequest/Decision pair using hub's Callers seam.
func BuildDecisionAuditRecord(ctx context.Context, request AuthzRequest, decision Decision) *store.DecisionAuditRecord {
	return buildDecisionAuditRecordWith(ctx, baseDeps{}, request, decision)
}

// EvaluateProgenyGrant checks progeny access using hub's Attestor seam.
func EvaluateProgenyGrant(
	agent AgentIdentity,
	relType RelationshipType,
	resourceID string,
	resourceType string,
	creatorID string,
	allowProgeny bool,
) RelationshipGrantResult {
	return EvaluateProgenyGrantWith(baseDeps{}, agent, relType, resourceID, resourceType, creatorID, allowProgeny)
}

func logAuthzCheckFault(ctx context.Context, logger *slog.Logger, site, warnMsg string, err error, attrs ...any) {
	logAuthzCheckFaultWith(ctx, baseDeps{}, logger, site, warnMsg, err, attrs...)
}

// hubSeams returns the production hub-backed authzSeams bundle. Every field is
// populated with the stateless value-receiver baseDeps{} adapter and is never
// nil.
func hubSeams() authzSeams {
	return authzSeams{
		Classifier: baseDeps{},
		Attestor:   baseDeps{},
		Callers:    baseDeps{},
		Identities: baseDeps{},
	}
}

func (baseDeps) AncestryIsHubAttested(id principal.Identity) bool { return AncestryIsHubAttested(id) }
func (baseDeps) Identity(ctx context.Context) principal.Identity  { return GetIdentityFromContext(ctx) }
func (baseDeps) User(ctx context.Context) principal.UserIdentity {
	return GetUserIdentityFromContext(ctx)
}
func (baseDeps) Broker(ctx context.Context) principal.BrokerIdentity {
	return GetBrokerIdentityFromContext(ctx)
}
func (baseDeps) ViewAsMember(ctx context.Context) (string, bool) {
	return viewAsMemberUserFromContext(ctx)
}
func (baseDeps) Route(ctx context.Context) string { return routeFromContext(ctx) }

// Contexts classifies hub-owned concrete identity types (and hub-local
// explicitIdentityClassification test fakes). Principal-owned types
// (*AuthenticatedUser, *ScopedUserIdentity), authz-owned types
// (*hubDeliveryIdentity, *DelegatedAgentIdentity), nil, typed-nil, and
// unrecognized types return ok=false.
func (baseDeps) Contexts(id principal.Identity) (authzkernel.PrincipalContext, principal.CredentialContext, bool) {
	if isNilIdentity(id) {
		return authzkernel.PrincipalContext{}, principal.CredentialContext{}, false
	}
	switch v := id.(type) {
	case *DevUser:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindDev, ID: id.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindDev}, true
	case *agentIdentityWrapper:
		if v.AgentTokenClaims == nil {
			return unclassifiedHubIdentity(id)
		}
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindAgent, ID: v.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindAgentJWT, ID: v.Claims.ID}, true
	case *storedAgentIdentity:
		if v.agent == nil {
			return unclassifiedHubIdentity(id)
		}
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindAgent, ID: v.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindAgentJWT}, true
	case *peerAgentIdentity:
		if v.agent == nil {
			return unclassifiedHubIdentity(id)
		}
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindAgent, ID: v.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindAgentJWT}, true
	case *explainAgentIdentity:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindAgent, ID: id.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindAgentJWT}, true
	case *FederatedUserIdentity:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindFederatedUser, ID: id.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: id.Type()}, true
	case *FederatedAgentIdentity:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindFederatedAgent, ID: id.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: id.Type()}, true
	case *FederatedServiceIdentity:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindFederatedService, ID: id.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: id.Type()}, true
	case *VisitorIdentity:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindVisitor, ID: id.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: id.Type()}, true
	case *brokerIdentityImpl:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindBroker, ID: id.ID(), Identity: id},
			principal.CredentialContext{Kind: principal.CredentialKindBroker}, true
	default:
		if c, ok := id.(explicitIdentityClassification); ok {
			pk, ck := c.authzClassification()
			return authzkernel.PrincipalContext{Kind: pk, ID: id.ID(), Identity: id},
				principal.CredentialContext{Kind: ck, Type: id.Type()}, true
		}
		return authzkernel.PrincipalContext{}, principal.CredentialContext{}, false
	}
}

// unclassifiedHubIdentity is the Contexts answer for a hub-owned agent identity
// whose inner claims or row is nil. It is not an agent: Kind stays empty, so
// Decide denies it as an unrecognised principal kind, and the ID is left empty
// because reading it would dereference the nil inner pointer (the pre-split
// code panicked here). Contexts answers ok=true with the empty Kind (instead
// of ok=false) because ClassifyPrincipal's unrecognised-type fallback reads
// identity.ID(), which would panic for exactly these values.
func unclassifiedHubIdentity(id principal.Identity) (authzkernel.PrincipalContext, principal.CredentialContext, bool) {
	return authzkernel.PrincipalContext{Identity: id}, principal.CredentialContext{}, true
}

func (baseDeps) LegacyPreSplitAgentJWT(id principal.AgentIdentity) bool {
	return isLegacyPreSplitAgentJWT(id)
}

func (baseDeps) EffectSource(id principal.Identity) (hubdeps.EffectSourceKind, string) {
	if isNilIdentity(id) {
		return hubdeps.EffectSourceNone, ""
	}
	switch v := id.(type) {
	case *DevUser:
		if !isTrustedLocalDevUser(v) {
			return hubdeps.EffectSourceNone, ""
		}
		return hubdeps.EffectSourceTrustedLocalDev, ""
	case *agentIdentityWrapper:
		if v.AgentTokenClaims == nil || v.ID() == "" {
			return hubdeps.EffectSourceNone, ""
		}
		return hubdeps.EffectSourceHubAgentJWT, v.ID()
	default:
		return hubdeps.EffectSourceNone, ""
	}
}

func (baseDeps) StoredAgent(a *store.Agent) principal.AgentIdentity {
	if a == nil {
		return nil
	}
	return &storedAgentIdentity{agent: a}
}

func (baseDeps) AgentToken(subject, projectID string, ancestry []string, scopes []principal.AgentTokenScope) principal.AgentIdentity {
	return &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: subject},
		ProjectID: projectID,
		Ancestry:  ancestry,
		Scopes:    scopes,
	}}
}

// desktopDeps implements desktops.Deps as a live view over *Server without
// adding top-level files or (*Server) methods.
type desktopDeps struct {
	s *Server
}

var _ desktops.Deps = desktopDeps{}

func (d desktopDeps) Store() store.Store { return d.s.store }

func (d desktopDeps) Now() time.Time { return timeNow() }

func (d desktopDeps) GlobalDesktopsExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.Desktops)
}

func (d desktopDeps) BudgetLedger() *brokerbudget.Ledger { return d.s.desktopBudgetLedger }

func (d desktopDeps) DesktopBudgetAdmissionEnabled() bool {
	return d.s.experimentEnabled(experiments.DesktopsBrokerBudget)
}

func (d desktopDeps) CallerIdentity(ctx context.Context) (desktops.Caller, bool) {
	if user := GetUserIdentityFromContext(ctx); user != nil {
		if principal.IsScopedUserIdentity(user) {
			return desktops.Caller{}, false
		}
		return desktops.Caller{
			PrincipalID:   user.ID(),
			PrincipalKind: store.DesktopPrincipalHuman,
			IsAdmin:       d.s.isHubAdminIdentity(ctx, user),
			IsDevUser:     user.ID() == DevUserID && d.s.authConfig.DevAuthEnabled,
		}, true
	}
	if ag := GetAgentIdentityFromContext(ctx); ag != nil {
		return desktops.Caller{
			PrincipalID:   ag.ID(),
			PrincipalKind: store.DesktopPrincipalAgent,
			IsAdmin:       false,
		}, true
	}
	return desktops.Caller{}, false
}

func (d desktopDeps) AuthorizeProjectAccess(w http.ResponseWriter, r *http.Request, project *store.Project, mutate bool) bool {
	action := ActionRead
	if mutate {
		action = ActionUpdate
	}
	return d.s.authorize(w, r, projectResource(project), action)
}

func (d desktopDeps) ProjectAccessAllowed(ctx context.Context, project *store.Project) bool {
	id := GetIdentityFromContext(ctx)
	if id == nil || project == nil {
		return false
	}
	return d.s.authzService.CheckAccess(ctx, id, projectResource(project), ActionRead).Allowed
}

func (d desktopDeps) IsEffectiveProjectMember(ctx context.Context, userID, projectID string) (bool, error) {
	return d.IsEffectiveProjectMemberInStore(ctx, d.s.store, userID, projectID)
}

func (d desktopDeps) IsEffectiveProjectMemberInStore(ctx context.Context, st store.Store, userID, projectID string) (bool, error) {
	if st == nil {
		st = d.s.store
	}
	return userHasDesktopProjectMembership(ctx, st, d.s.authzService, userID, projectID)
}

func (d desktopDeps) HasContinuousProjectMembership(ctx context.Context, userID, projectID string, since time.Time) (bool, error) {
	return d.HasContinuousProjectMembershipInStore(ctx, d.s.store, userID, projectID, since)
}

func (d desktopDeps) HasContinuousProjectMembershipInStore(ctx context.Context, st store.Store, userID, projectID string, since time.Time) (bool, error) {
	if st == nil {
		st = d.s.store
	}
	return userHadQualifyingMembershipContinuous(ctx, st, d.s.authzService, userID, projectID, since, timeNow().UTC())
}

func (d desktopDeps) IsDevUser(principalID string) bool {
	return d.s.authConfig.DevAuthEnabled && principalID == DevUserID
}

func (d desktopDeps) CheckOrigin(r *http.Request) bool {
	return checkVoiceOrigin(r)
}

func (d desktopDeps) BrokerAdapter() desktops.BrokerAdapter {
	return d.s.desktopBrokerAdapter
}

// desktopSessionOnlyAllowed enforces the session-only bearer disposition the
// catalog records for every desktop route. A user caller must hold an
// interactive session or dev credential; a user access token (scoped or not)
// or any other user credential gets the standard 403 with reason
// INTERACTIVE_STATE and credential session_required. Agent and unauthenticated
// callers are left to the desktops handlers (agent JWT is admitted, no identity
// is 401). It writes the refusal and returns false when the call must stop.
func desktopSessionOnlyAllowed(w http.ResponseWriter, r *http.Request) bool {
	ctx := r.Context()
	if GetUserIdentityFromContext(ctx) == nil {
		return true
	}
	if sessionCredentialAllowed(ctx) {
		return true
	}
	writeSessionOnlyDenial(w, ErrCodeForbidden,
		"desktops require an interactive session", authzop.ReasonInteractiveState)
	return false
}

// desktopByIDHandler serves /api/v1/desktops/ behind desktopSessionOnlyAllowed.
func desktopByIDHandler(s *Server) http.HandlerFunc {
	h := desktopsArea(s)
	return func(w http.ResponseWriter, r *http.Request) {
		if !desktopSessionOnlyAllowed(w, r) {
			return
		}
		h.HandleDesktopByID(w, r)
	}
}

func desktopsArea(s *Server) *desktops.Handlers {
	return desktops.NewHandlers(desktopDeps{s: s})
}

// desktopMemberLoss records one user who lost their final qualifying
// membership in ProjectID at Cutoff, with pre-loss desktop participant rows
// already deleted atomically inside the membership-transition transaction.
type desktopMemberLoss struct {
	ProjectID string
	UserID    string
	Cutoff    time.Time
}

func resolveAffectedUsersForPrincipalTx(ctx context.Context, tx store.Store, principalType, principalID string) ([]string, error) {
	switch principalType {
	case store.RoleBindingPrincipalUser:
		if principalID == "" {
			return nil, nil
		}
		return []string{principalID}, nil
	case store.RoleBindingPrincipalGroup:
		if principalID == "" {
			return nil, nil
		}
		return transitiveGroupMemberUsers(ctx, tx, principalID)
	default:
		return nil, nil
	}
}

func desktopClampFn(authzSvc *AuthzService) func(context.Context, store.Store, string, []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return func(ctx context.Context, st store.Store, userID string, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
		return hubClampBindingsForUser(ctx, st, authzSvc, userID, bindings)
	}
}

// userHasDesktopProjectMembership evaluates Desktops-scoped project
// membership for userID in projectID. Only independently qualifying direct
// project paths (direct user RoleBinding) and timed 1-hop user -> group ->
// project paths are accepted; paths that depend on an untimed group-in-group
// hop (group_child_groups) are excluded (tracked in ptone/scion#12808).
func userHasDesktopProjectMembership(
	ctx context.Context,
	st store.Store,
	authzSvc *AuthzService,
	userID, projectID string,
) (bool, error) {
	if st == nil || userID == "" || projectID == "" {
		return false, nil
	}
	now := timeNow().UTC()
	clamp := desktopClampFn(authzSvc)

	directRaw, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		return false, fmt.Errorf("list direct bindings for user %s: %w", userID, err)
	}
	directRaw, err = clamp(ctx, st, userID, directRaw)
	if err != nil {
		return false, fmt.Errorf("clamp direct bindings for user %s: %w", userID, err)
	}

	rdCache := make(map[string]*store.RoleDefinition)
	getRoleDef := func(rdID string) (*store.RoleDefinition, error) {
		if rd, ok := rdCache[rdID]; ok {
			return rd, nil
		}
		rd, rdErr := st.GetRoleDefinition(ctx, rdID)
		if rdErr != nil {
			return nil, fmt.Errorf("get role definition %s: %w", rdID, rdErr)
		}
		if rd == nil {
			return nil, fmt.Errorf("role definition %s is nil", rdID)
		}
		rdCache[rdID] = rd
		return rd, nil
	}

	for _, rb := range directRaw {
		if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if !authz.IsBindingActive(rb, now) {
			continue
		}
		rd, rdErr := getRoleDef(rb.RoleDefinitionID)
		if rdErr != nil {
			return false, rdErr
		}
		if rd.ConfersProjectMembership() {
			return true, nil
		}
	}

	// 1-hop direct user -> group memberships only (no group_child_groups walk).
	groupIntervals, err := st.ListUserGroupMembershipIntervals(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("list direct group memberships for user %s: %w", userID, err)
	}
	seenGroups := make(map[string]struct{}, len(groupIntervals))
	var principals []store.PrincipalRef
	for _, gi := range groupIntervals {
		if gi.ExpiresAt != nil && !gi.ExpiresAt.After(now) {
			continue
		}
		if _, seen := seenGroups[gi.GroupID]; !seen {
			seenGroups[gi.GroupID] = struct{}{}
			principals = append(principals, store.PrincipalRef{Type: store.RoleBindingPrincipalGroup, ID: gi.GroupID})
		}
	}
	if len(principals) == 0 {
		return false, nil
	}
	groupRaw, err := st.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return false, fmt.Errorf("list 1-hop group bindings for user %s: %w", userID, err)
	}
	groupRaw, err = clamp(ctx, st, userID, groupRaw)
	if err != nil {
		return false, fmt.Errorf("clamp 1-hop group bindings for user %s: %w", userID, err)
	}
	for _, rb := range groupRaw {
		if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if !authz.IsBindingActive(rb, now) {
			continue
		}
		rd, rdErr := getRoleDef(rb.RoleDefinitionID)
		if rdErr != nil {
			return false, rdErr
		}
		if builtInRoleName(rd) == store.ProjectRoleOwner || !rd.ConfersProjectMembership() {
			continue
		}
		return true, nil
	}
	return false, nil
}

// revokeDesktopGrantsOnFinalLossTx evaluates each user's Desktops-scoped
// project membership (direct or 1-hop timed group path) in projectID inside tx
// immediately after the membership mutation. If a second qualifying direct or
// 1-hop path remains uninterrupted, the user's desktop grants and streams are
// preserved. When the final qualifying path is lost, pre-loss desktop
// participant rows are deleted unconditionally inside tx (under the transaction
// lock, zero cutoff so no clock skew can miss a pre-loss row) and a
// desktopMemberLoss entry carrying a strictly monotonic cutoff (scoped to the
// supported single-Hub-process LocalBrokerAdapter pilot topology; multi-replica
// HA is tracked in ptone/scion#12816) is returned for bounded post-commit
// broker fencing.
func revokeDesktopGrantsOnFinalLossTx(
	ctx context.Context,
	tx store.Store,
	authzSvc *AuthzService,
	projectID string,
	userIDs []string,
) ([]desktopMemberLoss, error) {
	if projectID == "" || len(userIDs) == 0 {
		return nil, nil
	}
	var losses []desktopMemberLoss
	for _, uid := range userIDs {
		if uid == "" {
			continue
		}
		isMember, err := userHasDesktopProjectMembership(ctx, tx, authzSvc, uid, projectID)
		if err != nil {
			return nil, fmt.Errorf("check desktop project membership for user %s in project %s: %w", uid, projectID, err)
		}
		if isMember {
			continue
		}
		cutoff := store.NextMonotonicTimestamp()
		if _, _, err := tx.DeleteDesktopParticipantsForPrincipal(ctx, projectID, uid, time.Time{}); err != nil {
			return nil, fmt.Errorf("delete desktop participants for user %s in project %s: %w", uid, projectID, err)
		}
		losses = append(losses, desktopMemberLoss{
			ProjectID: projectID,
			UserID:    uid,
			Cutoff:    cutoff,
		})
	}
	return losses, nil
}

// revokeDesktopGrantsOnGroupChangeTx inspects every project where each
// affected user currently holds a desktop participant row inside tx. For any
// project where the user's final qualifying direct or 1-hop membership was
// lost, pre-loss participant rows are deleted unconditionally inside tx;
// projects where a second qualifying direct or 1-hop path remained
// uninterrupted are untouched.
func revokeDesktopGrantsOnGroupChangeTx(
	ctx context.Context,
	tx store.Store,
	authzSvc *AuthzService,
	userIDs []string,
) ([]desktopMemberLoss, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	var losses []desktopMemberLoss
	for _, uid := range userIDs {
		if uid == "" {
			continue
		}
		projects, err := tx.ListDesktopParticipantProjects(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("list desktop participant projects for user %s: %w", uid, err)
		}
		for _, pid := range projects {
			isMember, err := userHasDesktopProjectMembership(ctx, tx, authzSvc, uid, pid)
			if err != nil {
				return nil, fmt.Errorf("check desktop project membership for user %s in project %s: %w", uid, pid, err)
			}
			if isMember {
				continue
			}
			cutoff := store.NextMonotonicTimestamp()
			if _, _, err := tx.DeleteDesktopParticipantsForPrincipal(ctx, pid, uid, time.Time{}); err != nil {
				return nil, fmt.Errorf("delete desktop participants for user %s in project %s: %w", uid, pid, err)
			}
			losses = append(losses, desktopMemberLoss{
				ProjectID: pid,
				UserID:    uid,
				Cutoff:    cutoff,
			})
		}
	}
	return losses, nil
}

// revokeAllDesktopGrantsForUserTx unconditionally deletes all desktop
// participant rows for userID across all live desktops inside tx (used on user
// suspension and user deletion, where the principal loses eligibility across
// every project) and records a monotonic cutoff for post-commit broker fencing.
func revokeAllDesktopGrantsForUserTx(
	ctx context.Context,
	tx store.Store,
	userID string,
) ([]desktopMemberLoss, error) {
	if userID == "" {
		return nil, nil
	}
	cutoff := store.NextMonotonicTimestamp()
	_, projects, err := tx.DeleteDesktopParticipantsForPrincipal(ctx, "", userID, time.Time{})
	if err != nil {
		return nil, fmt.Errorf("delete all desktop participants for user %s: %w", userID, err)
	}
	losses := make([]desktopMemberLoss, 0, len(projects))
	for _, pid := range projects {
		losses = append(losses, desktopMemberLoss{
			ProjectID: pid,
			UserID:    userID,
			Cutoff:    cutoff,
		})
	}
	return losses, nil
}

// membershipInterval represents one qualifying path's active half-open time
// window [Start, End). A zero Start represents -infinity; hasEnd==false
// represents +infinity (no expiry).
type membershipInterval struct {
	start  time.Time
	end    time.Time
	hasEnd bool
}

// intervalsCover reports whether the union of intervals covers every instant
// in [since, until] with zero gap (using exclusive expiry semantics, so an
// interval ending at t covers instants strictly < t; coverage through until
// requires the union's frontier to be strictly > until or unbounded).
func intervalsCover(intervals []membershipInterval, since, until time.Time) bool {
	if len(intervals) == 0 {
		return false
	}
	sorted := make([]membershipInterval, len(intervals))
	copy(sorted, intervals)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].start.Equal(sorted[j].start) {
			return sorted[i].start.Before(sorted[j].start)
		}
		if sorted[i].hasEnd != sorted[j].hasEnd {
			return !sorted[i].hasEnd // unbounded first on tie
		}
		return sorted[i].end.After(sorted[j].end)
	})

	covered := since
	advanced := false
	for _, iv := range sorted {
		if iv.hasEnd && !iv.end.After(covered) {
			continue
		}
		if !iv.start.IsZero() && iv.start.After(covered) {
			// Strict gap (covered, iv.start): remaining intervals start even later.
			return false
		}
		if !iv.hasEnd {
			return true
		}
		if iv.end.After(covered) {
			covered = iv.end
			advanced = true
			if covered.After(until) {
				return true
			}
		}
	}
	return advanced && covered.After(until)
}

func intersectMembershipInterval(startA time.Time, endA *time.Time, startB time.Time, notBeforeB, endB *time.Time) (membershipInterval, bool) {
	start := startA
	if !startB.IsZero() && (start.IsZero() || startB.After(start)) {
		start = startB
	}
	if notBeforeB != nil {
		nb := notBeforeB.UTC()
		if start.IsZero() || nb.After(start) {
			start = nb
		}
	}
	var end time.Time
	hasEnd := false
	if endA != nil {
		end = endA.UTC()
		hasEnd = true
	}
	if endB != nil {
		eb := endB.UTC()
		if !hasEnd || eb.Before(end) {
			end = eb
			hasEnd = true
		}
	}
	if hasEnd && !start.IsZero() && !start.Before(end) {
		return membershipInterval{}, false
	}
	return membershipInterval{start: start, end: end, hasEnd: hasEnd}, true
}

// userHadQualifyingMembershipContinuous reports whether the interval union of
// all Desktops-qualifying membership paths (direct project RoleBindings and
// timed 1-hop user -> group -> project paths; untimed group_child_groups hops
// are excluded) for userID in projectID covers [since, until] with zero gap.
// Each path's active interval is
// [max(edge CreatedAt/AddedAt, NotBefore), min(edge ExpiresAt or +inf)).
//
// Because coverage is computed as an interval union across all qualifying
// paths, an overlapping handoff (path B added after grant.CreatedAt but before
// path A expires) preserves the grant, while any gap (path B added strictly
// after path A expires) fails immediately on first use even before any sweeper
// runs.
func userHadQualifyingMembershipContinuous(
	ctx context.Context,
	st store.Store,
	authzSvc *AuthzService,
	userID, projectID string,
	since, until time.Time,
) (bool, error) {
	sinceUTC := since.UTC()
	untilUTC := until.UTC()
	if untilUTC.Before(sinceUTC) {
		untilUTC = sinceUTC
	}
	clamp := desktopClampFn(authzSvc)
	directRaw, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		return false, fmt.Errorf("list direct bindings for user %s: %w", userID, err)
	}
	directRaw, err = clamp(ctx, st, userID, directRaw)
	if err != nil {
		return false, fmt.Errorf("clamp direct bindings for user %s: %w", userID, err)
	}

	rdCache := make(map[string]*store.RoleDefinition)
	getRoleDef := func(rdID string) (*store.RoleDefinition, error) {
		if rd, ok := rdCache[rdID]; ok {
			return rd, nil
		}
		rd, rdErr := st.GetRoleDefinition(ctx, rdID)
		if rdErr != nil {
			return nil, fmt.Errorf("get role definition %s: %w", rdID, rdErr)
		}
		if rd == nil {
			return nil, fmt.Errorf("role definition %s is nil", rdID)
		}
		rdCache[rdID] = rd
		return rd, nil
	}

	var intervals []membershipInterval
	for _, rb := range directRaw {
		if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		rd, rdErr := getRoleDef(rb.RoleDefinitionID)
		if rdErr != nil {
			return false, rdErr
		}
		if !rd.ConfersProjectMembership() {
			continue
		}
		if iv, ok := intersectMembershipInterval(time.Time{}, nil, rb.CreatedAt.UTC(), rb.NotBefore, rb.ExpiresAt); ok {
			intervals = append(intervals, iv)
		}
	}

	groupIntervals, err := st.ListUserGroupMembershipIntervals(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("list user group membership intervals for user %s: %w", userID, err)
	}
	if len(groupIntervals) > 0 {
		seenGroups := make(map[string]struct{}, len(groupIntervals))
		principals := make([]store.PrincipalRef, 0, len(groupIntervals))
		for _, gi := range groupIntervals {
			if _, seen := seenGroups[gi.GroupID]; !seen {
				seenGroups[gi.GroupID] = struct{}{}
				principals = append(principals, store.PrincipalRef{Type: store.RoleBindingPrincipalGroup, ID: gi.GroupID})
			}
		}
		groupRaw, gErr := st.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
		if gErr != nil {
			return false, fmt.Errorf("list group bindings for user %s: %w", userID, gErr)
		}
		groupRaw, gErr = clamp(ctx, st, userID, groupRaw)
		if gErr != nil {
			return false, fmt.Errorf("clamp group bindings for user %s: %w", userID, gErr)
		}
		byGroup := make(map[string][]*store.RoleBinding)
		for _, rb := range groupRaw {
			if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
				continue
			}
			rd, rdErr := getRoleDef(rb.RoleDefinitionID)
			if rdErr != nil {
				return false, rdErr
			}
			if builtInRoleName(rd) == store.ProjectRoleOwner || !rd.ConfersProjectMembership() {
				continue
			}
			byGroup[rb.PrincipalID] = append(byGroup[rb.PrincipalID], rb)
		}
		for _, gi := range groupIntervals {
			for _, rb := range byGroup[gi.GroupID] {
				if iv, ok := intersectMembershipInterval(gi.AddedAt.UTC(), gi.ExpiresAt, rb.CreatedAt.UTC(), rb.NotBefore, rb.ExpiresAt); ok {
					intervals = append(intervals, iv)
				}
			}
		}
	}

	return intervalsCover(intervals, sinceUTC, untilUTC), nil
}

// notifyDesktopMemberLosses dispatches post-commit bounded broker stream and
// control revocation for each recorded final-path membership loss.
func notifyDesktopMemberLosses(ctx context.Context, s *Server, losses []desktopMemberLoss) {
	if s == nil || len(losses) == 0 {
		return
	}
	for _, loss := range losses {
		loss := loss
		deliver := func() {
			if err := desktopsArea(s).RevokeProjectMemberBefore(context.WithoutCancel(ctx), loss.ProjectID, loss.UserID, loss.Cutoff); err != nil {
				slog.Warn("desktop revocation after membership loss not fully confirmed",
					"project_id", loss.ProjectID, "principal_id", loss.UserID, "cutoff", loss.Cutoff, "error", err)
			}
		}
		if s.config.OnDesktopMemberRevoke != nil {
			s.config.OnDesktopMemberRevoke(ctx, loss.ProjectID, loss.UserID, loss.Cutoff, deliver)
		} else {
			deliver()
		}
	}
}

// desktopGuestHandler serves a desktop guest credential route. Both routes
// answer 404 unless hub.conduit and hub.desktops are enabled, and verify the
// guest credential themselves.
func desktopGuestHandler(s *Server, serve func(*desktops.GuestCredentials, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.experimentEnabled(conduitExperiment) || !s.experimentEnabled(experiments.Desktops) {
			NotFound(w, "route")
			return
		}
		serve(desktops.NewGuestCredentials(s.store), w, r)
	}
}

// CloseDesktopGuestSessions implements desktops.GuestSessionCloser: a deleted
// launch's guest connection is closed at once. The store already revoked the
// binding in the deleting transaction, so a connection that survives a
// failed close still fails its next renewal and every eligibility check.
func (d desktopDeps) CloseDesktopGuestSessions(ctx context.Context, desk *store.Desktop) {
	conduitForgetDesktopGuest(ctx, d.s, desk)
}
