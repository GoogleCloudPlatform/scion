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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// ProjectMembershipService — RS1 bounded domain service
//
// All project membership and ownership mutations flow through this service.
// HTTP handlers validate transport input and delegate; they never directly
// create, update, or delete project RoleBindings. Seed/migration/recovery
// paths use narrow typed exemptions already modeled by AF1.
//
// The service implements:
//   - The CT1 D5 typed governance matrix (actor/operation/target authority)
//   - CT1 D4 one-binding-per-principal invariant with atomic replacement
//   - CT1 D1 atomic ownership transfer
//   - CT1 D2 active-at-decision-time lifecycle enforcement
//   - CT1 D3 group eligibility for project-admin
//   - Delegation checks (non-amplification / conditional-on-increase)
//   - Last-owner post-state invariant
//   - Durable audit for every authority change
//   - Stable denial codes (lower_snake_case)
// ---------------------------------------------------------------------------

// ProjectMembershipService is the bounded domain service for project
// membership and ownership mutations.
type ProjectMembershipService struct {
	store   store.Store
	authz   *AuthzService
	logger  *slog.Logger
	nowFunc func() time.Time

	// onMembershipLoss, when set, is called after a transaction that wrote
	// a membership loss check commits, so the check is processed right away
	// (ptone/scion#3433). The hub server sets it; the reconciler processes
	// the check regardless.
	onMembershipLoss func()

	// userAdmitted, when set, returns userID's admission to projectID with
	// its Source, reading through st (a transaction inside one). The hub
	// server sets it to its live admission check (userAdmissionByIDOn);
	// LeaveProject takes the remaining access after a leave from it
	// (ptone/scion#7494). Unset, a leave counts only group bindings.
	userAdmitted func(ctx context.Context, st store.Store, userID, projectID string) (ProjectAdmissionResult, error)

	// onGroupMembershipChanged, when set, is called post-commit when a
	// user's membership in a project:<slug>:members group changed
	// (ptone/scion#2723). The hub server wires this to
	// InvalidatePooledGroupCacheForUser.
	onGroupMembershipChanged func(userID string)

	// onMemberRemoved, when set, is called post-commit when a user's project
	// membership is removed (ptone/scion#12774, SEC-3) so presence emits an
	// immediate offline transition to that project.
	onMemberRemoved func(ctx context.Context, projectID, userID string)

	// onDesktopMemberLosses, when set, is called post-commit for principals
	// whose final qualifying project membership ended in the transaction so
	// desktop streams and control are fenced using the transition's cutoff.
	onDesktopMemberLosses func(ctx context.Context, losses []desktopMemberLoss)
}

// notifyMembershipLoss runs the post-commit membership loss callback.
func (svc *ProjectMembershipService) notifyMembershipLoss() {
	if svc != nil && svc.onMembershipLoss != nil {
		svc.onMembershipLoss()
	}
}

// notifyGroupMembershipChanged runs the post-commit group cache invalidation
// callback for user principals.
func (svc *ProjectMembershipService) notifyGroupMembershipChanged(principalType, principalID string) {
	if svc != nil && svc.onGroupMembershipChanged != nil &&
		principalType == store.RoleBindingPrincipalUser && principalID != "" {
		svc.onGroupMembershipChanged(principalID)
	}
}

func (svc *ProjectMembershipService) notifyMemberRemoved(ctx context.Context, projectID, principalType, principalID string) {
	if svc != nil && svc.onMemberRemoved != nil &&
		principalType == store.RoleBindingPrincipalUser && principalID != "" && projectID != "" {
		svc.onMemberRemoved(ctx, projectID, principalID)
	}
}

func (svc *ProjectMembershipService) notifyDesktopMemberLosses(ctx context.Context, losses []desktopMemberLoss) {
	if svc != nil && svc.onDesktopMemberLosses != nil && len(losses) > 0 {
		svc.onDesktopMemberLosses(ctx, losses)
	}
}

// NewProjectMembershipService creates a new ProjectMembershipService.
func NewProjectMembershipService(
	s store.Store,
	authz *AuthzService,
	logger *slog.Logger,
) *ProjectMembershipService {
	return &ProjectMembershipService{
		store:   s,
		authz:   authz,
		logger:  logger,
		nowFunc: time.Now,
	}
}

// createAuditRecord writes a mutation audit record synchronously within the
// caller's context (and transaction, if any). Unlike the fire-and-forget
// emitMutationAudit, this returns an error so the caller can roll back.
func (svc *ProjectMembershipService) createAuditRecord(ctx context.Context, txStore store.Store, record *store.MutationAuditRecord) error {
	// E.2a: consolidated actor/credential-snapshot/correlation helper (plan
	// §3.3), replacing this function's own copy of the extraction logic.
	// ApplyActor only fills fields the caller has not already set explicitly.
	auditActorFromContext(ctx).ApplyActor(record)
	if record.Timestamp.IsZero() {
		record.Timestamp = svc.nowFunc()
	}
	return txStore.CreateMutationAudit(ctx, record)
}

// ---------------------------------------------------------------------------
// Request / Result / Decision types
// ---------------------------------------------------------------------------

// MembershipOp identifies the kind of membership mutation.
type MembershipOp string

const (
	MembershipOpAdd      MembershipOp = "add"
	MembershipOpUpdate   MembershipOp = "update"
	MembershipOpRemove   MembershipOp = "remove"
	MembershipOpTransfer MembershipOp = "transfer"
	// MembershipOpLeave is a project self-leave (LeaveProject,
	// ptone/scion#7494): self governance, the governance matrix and the
	// hub-level override are not consulted.
	MembershipOpLeave MembershipOp = "leave"
)

// MembershipRequest describes a project membership mutation.
type MembershipRequest struct {
	Op        MembershipOp
	ProjectID string
	Actor     UserIdentity

	// Add fields
	PrincipalType string
	PrincipalID   string
	RoleDefID     string
	NotBefore     *time.Time
	ExpiresAt     *time.Time

	// CreateOnly, when true, makes AddMember atomic-create-only: if any
	// built-in membership binding already exists for the same
	// principal/project the call returns a 409 conflict instead of
	// replacing. Set by the generic role-binding POST endpoint; the
	// explicit membership endpoints leave it false so replacement
	// semantics are preserved.
	CreateOnly bool

	// Update/Remove fields
	BindingID string

	// Update fields
	NewRoleDefID string

	// Transfer fields — the target user who will become the new owner.
	NewOwnerID string

	// LossTrigger names the event recorded on the membership loss check a
	// remove writes (ptone/scion#3433). Empty means member_remove.
	LossTrigger store.MembershipLossTrigger
}

// MembershipDecision captures the governance outcome.
type MembershipDecision struct {
	Allowed    bool
	DenialCode string
	Reason     string
	HTTPStatus int
	// Details carries structured denial context (e.g. roleDefinitionId,
	// requiredPermission, currentRoleDefinitionIds) for the PUT/DELETE
	// principal endpoints (ptone/scion#2529 P1). Additive: nil for every
	// existing call site, which keeps AddMember/UpdateMemberRole/RemoveMember
	// responses byte-identical.
	Details map[string]interface{}
}

// MembershipResult is the outcome of a successful membership mutation.
type MembershipResult struct {
	Binding  *store.RoleBinding
	OldRole  string
	NewRole  string
	Op       MembershipOp
	Replaced bool // true when an existing binding was atomically replaced
	Removed  *store.RoleBinding
	// For transfer: the old owner's new binding (downgraded to member).
	TransferOldOwnerBinding *store.RoleBinding
}

// ---------------------------------------------------------------------------
// Governance matrix — effective role resolution
// ---------------------------------------------------------------------------

// projectEffectiveRole returns the actor's effective project role, considering
// both direct bindings and group-derived bindings. Returns the highest-authority
// role found. "active-at-decision-time" per CT1 D2.
func (svc *ProjectMembershipService) projectEffectiveRole(ctx context.Context, userID, projectID string) string {
	now := svc.nowFunc()

	// 1. Direct user bindings.
	directBindings, err := svc.store.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		return ""
	}
	// Unclamped reads: apply the test identity clamps (fail closed: no
	// role on a kind-read error).
	if directBindings, err = hubClampBindingsForUser(ctx, svc.store, svc.authz, userID, directBindings); err != nil {
		return ""
	}

	rdCache := make(map[string]*store.RoleDefinition)
	getRoleDef := func(rdID string) *store.RoleDefinition {
		if rd, ok := rdCache[rdID]; ok {
			return rd
		}
		rd, err := svc.store.GetRoleDefinition(ctx, rdID)
		if err != nil {
			return nil
		}
		rdCache[rdID] = rd
		return rd
	}

	bestRole := ""
	for _, rb := range directBindings {
		if rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if !isBindingActive(rb, now) {
			continue
		}
		rd := getRoleDef(rb.RoleDefinitionID)
		if rd == nil {
			continue
		}
		bestRole = higherProjectRole(bestRole, builtInRoleName(rd))
	}

	// 2. Group-derived bindings.
	groupIDs, err := svc.store.GetEffectiveGroups(ctx, userID)
	if err == nil && len(groupIDs) > 0 {
		var principals []store.PrincipalRef
		for _, gid := range groupIDs {
			principals = append(principals, store.PrincipalRef{Type: store.RoleBindingPrincipalGroup, ID: gid})
		}
		groupBindings, err := svc.store.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
		if err == nil {
			groupBindings, err = hubClampBindingsForUser(ctx, svc.store, svc.authz, userID, groupBindings)
		}
		if err == nil {
			for _, rb := range groupBindings {
				if rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
					continue
				}
				if !isBindingActive(rb, now) {
					continue
				}
				rd := getRoleDef(rb.RoleDefinitionID)
				if rd == nil {
					continue
				}
				// Groups can only confer admin or member, never owner.
				if builtInRoleName(rd) == store.ProjectRoleOwner {
					continue
				}
				bestRole = higherProjectRole(bestRole, builtInRoleName(rd))
			}
		}
	}

	return bestRole
}

// isActorDirectOwner checks whether the actor has an active direct project-owner
// binding. This is the stricter check used for owner-level operations per CT1 D2.
func (svc *ProjectMembershipService) isActorDirectOwner(ctx context.Context, userID, projectID string) bool {
	return svc.authz.IsProjectOwner(ctx, userID, projectID)
}

// ---------------------------------------------------------------------------
// R4 O-1: tx-aware authority re-evaluation helpers
//
// These variants read the actor's effective role and direct-owner status from
// the provided (transactional) store *after* the project lock has been
// acquired. This closes the TOCTOU window between pre-lock governance checks
// and the locked decision point: a concurrent demotion that commits between
// the pre-lock check and lock acquisition is visible to these helpers.
// ---------------------------------------------------------------------------

// projectEffectiveRoleFromStore is like projectEffectiveRole but reads from the
// provided store (which should be the transactional store inside a locked tx).
// R5 O-1: returns an error so callers can distinguish "no role" from "store
// failure" and surface 500 instead of a misleading 403.
func (svc *ProjectMembershipService) projectEffectiveRoleFromStore(ctx context.Context, s store.Store, userID, projectID string) (string, error) {
	now := svc.nowFunc()

	directBindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		return "", fmt.Errorf("list direct bindings for actor %s: %w", userID, err)
	}
	// Unclamped reads (the tx store): apply the test identity clamps.
	if directBindings, err = hubClampBindingsForUser(ctx, s, svc.authz, userID, directBindings); err != nil {
		return "", fmt.Errorf("test identity clamp for actor %s: %w", userID, err)
	}

	rdCache := make(map[string]*store.RoleDefinition)
	getRoleDef := func(rdID string) (*store.RoleDefinition, error) {
		if rd, ok := rdCache[rdID]; ok {
			return rd, nil
		}
		rd, err := s.GetRoleDefinition(ctx, rdID)
		if err != nil {
			return nil, fmt.Errorf("get role definition %s: %w", rdID, err)
		}
		rdCache[rdID] = rd
		return rd, nil
	}

	bestRole := ""
	for _, rb := range directBindings {
		if rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if !isBindingActive(rb, now) {
			continue
		}
		rd, err := getRoleDef(rb.RoleDefinitionID)
		if err != nil {
			return "", err
		}
		bestRole = higherProjectRole(bestRole, builtInRoleName(rd))
	}

	// Group-derived bindings (read from tx store).
	groupIDs, err := s.GetEffectiveGroups(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("get effective groups for actor %s: %w", userID, err)
	}
	if len(groupIDs) > 0 {
		var principals []store.PrincipalRef
		for _, gid := range groupIDs {
			principals = append(principals, store.PrincipalRef{Type: store.RoleBindingPrincipalGroup, ID: gid})
		}
		groupBindings, err := s.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
		if err != nil {
			return "", fmt.Errorf("list group bindings: %w", err)
		}
		if groupBindings, err = hubClampBindingsForUser(ctx, s, svc.authz, userID, groupBindings); err != nil {
			return "", fmt.Errorf("test identity clamp for actor %s: %w", userID, err)
		}
		for _, rb := range groupBindings {
			if rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
				continue
			}
			if !isBindingActive(rb, now) {
				continue
			}
			rd, err := getRoleDef(rb.RoleDefinitionID)
			if err != nil {
				return "", err
			}
			if builtInRoleName(rd) == store.ProjectRoleOwner {
				continue
			}
			bestRole = higherProjectRole(bestRole, builtInRoleName(rd))
		}
	}

	return bestRole, nil
}

// isActorDirectOwnerFromStore checks whether the actor has an active direct
// project-owner binding using the provided (transactional) store.
// R5 O-1: returns an error so callers can distinguish "not owner" from "store
// failure" and surface 500 instead of a misleading 403.
//
// Fail-closed defence in depth: the five in-transaction "only direct project
// owners" refusals (AddMember x2, UpdateMemberRole x2, RemoveMember x1) pair
// this check with an actorRole of project-owner. With valid data that
// combination cannot occur: projectEffectiveRoleFromStore takes project-owner
// only from direct bindings, the store rejects group and agent project-owner
// bindings, and only one project-scoped project-owner role definition can
// exist. The branches are kept on purpose. They can still be reached when a
// direct owner binding expires between the two independent svc.nowFunc()
// reads, and they guard against future group or derived ownership. Their
// pins reach them through the pinNoDirectOwnerStore test seam.
func (svc *ProjectMembershipService) isActorDirectOwnerFromStore(ctx context.Context, s store.Store, userID, projectID string) (bool, error) {
	now := svc.nowFunc()
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		return false, fmt.Errorf("list bindings for owner check %s: %w", userID, err)
	}
	if bindings, err = hubClampBindingsForUser(ctx, s, svc.authz, userID, bindings); err != nil {
		return false, fmt.Errorf("test identity clamp for owner check %s: %w", userID, err)
	}
	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	if err != nil {
		return false, fmt.Errorf("get owner role definition: %w", err)
	}
	for _, b := range bindings {
		if b.ScopeType == store.RoleScopeProject && b.ScopeID == projectID &&
			b.RoleDefinitionID == ownerRD.ID && isBindingActive(b, now) {
			return true, nil
		}
	}
	return false, nil
}

// ---------------------------------------------------------------------------
// Global admin authority — hub-level role-binding permission override
// ---------------------------------------------------------------------------

// hubRoleBindingPermission returns the system-scope permission ID for the
// given membership operation, or "" for unknown operations.
func hubRoleBindingPermission(op MembershipOp) string {
	switch op {
	case MembershipOpAdd, MembershipOpUpdate:
		return "role_binding.create"
	case MembershipOpRemove:
		return "role_binding.delete"
	default:
		return ""
	}
}

// actorHasHubRoleBindingAuthority checks whether the actor holds the hub-level
// role_binding permission corresponding to the membership operation (create for
// add/update, delete for remove). This allows global administrators (super-admin,
// hub-admin, or any custom system-scoped role carrying these permissions) to
// manage project-scoped role bindings even when they have no project role.
//
// The check uses the AuthzService's effective permission resolver, which accounts
// for group-derived bindings, activation windows, and access constraints.
//
// Requirement: brief §1 — "A session-authenticated actor with effective
// hub/system role_binding.create or role_binding.delete authority must be able
// to manage project-scoped role bindings even when the actor is not a project
// member."
//
// NOTE: This method uses the AuthzService's own store (non-transactional).
// It is suitable for pre-transaction checks (governance gate) but NOT for
// authoritative in-transaction decisions. Use actorHasHubRoleBindingAuthorityTx
// for the transactional recheck that closes the TOCTOU window.
//
// A request sent with a user access token never holds this authority
// (membershipCallerIsToken): a token acts on membership only through its
// holder's own project role, under the governance matrix and the
// direct-owner rule.
func (svc *ProjectMembershipService) actorHasHubRoleBindingAuthority(ctx context.Context, actorID string, op MembershipOp) bool {
	if svc.authz == nil || membershipCallerIsToken(ctx) {
		return false
	}
	permission := hubRoleBindingPermission(op)
	if permission == "" {
		return false
	}

	perms, err := svc.authz.GetEffectivePermissions(ctx, "user", actorID, store.RoleScopeSystem, "")
	if err != nil {
		svc.logger.Warn("hub authority check failed (fail-closed)",
			"actor_id", actorID, "op", op, "error", err)
		return false
	}
	for _, p := range perms {
		if p == permission {
			return true
		}
	}
	return false
}

// actorHasHubRoleBindingAuthorityTx re-evaluates hub-level role_binding
// authority from the provided transactional store. This MUST be called inside
// WithTx after the project lock to close the TOCTOU window between the
// pre-transaction governance check and the locked decision point.
//
// Concurrent authority removals (system grant revocation, group membership
// removal, actor suspension, access constraint changes) that commit between
// the pre-lock check and lock acquisition are visible through the tx store
// because the tx reads the latest committed state of role_bindings.
//
// SQLite safety: this reads system-scoped bindings through the tx store
// (same connection the tx holds), avoiding the deadlock that would occur
// if we called svc.authz.getEffectivePermissions (which uses the outer
// store, a separate connection attempt on the single-writer pool).
//
// Returns (bool, error) so callers can distinguish "no authority" from
// "store failure" and surface 500 instead of a misleading 403.
//
// A request sent with a user access token never holds this authority, as
// for actorHasHubRoleBindingAuthority.
func (svc *ProjectMembershipService) actorHasHubRoleBindingAuthorityTx(ctx context.Context, tx store.Store, actorID string, op MembershipOp) (bool, error) {
	if membershipCallerIsToken(ctx) {
		return false, nil
	}
	permission := hubRoleBindingPermission(op)
	if permission == "" {
		return false, nil
	}

	now := svc.nowFunc()

	// 1. Collect principals: direct user + group-expanded.
	principals := []store.PrincipalRef{{Type: store.RoleBindingPrincipalUser, ID: actorID}}
	groupIDs, err := tx.GetEffectiveGroups(ctx, actorID)
	if err != nil {
		// Fail closed: group resolution failure means we cannot evaluate
		// group-derived system authority.
		return false, fmt.Errorf("group resolution for hub authority: %w", err)
	}
	for _, gid := range groupIDs {
		principals = append(principals, store.PrincipalRef{Type: store.RoleBindingPrincipalGroup, ID: gid})
	}

	// 2. Fetch all bindings for these principals from the tx store.
	bindings, err := tx.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return false, fmt.Errorf("list bindings for hub authority: %w", err)
	}
	// This read is unclamped (the tx store, not the authorization
	// service's), so apply the test-identity grant clamp: a test identity
	// never holds hub-level role-binding authority beyond member. A
	// kind-read error fails closed.
	bindings, err = hubClampTestIdentityBindings(ctx, tx, svc.authz, principals, bindings)
	if err != nil {
		return false, fmt.Errorf("test identity clamp for hub authority: %w", err)
	}

	// 3. Filter to system-scoped, active bindings and check permissions.
	for _, b := range bindings {
		if b.ScopeType != store.RoleScopeSystem {
			continue
		}
		// Activation window check.
		if !isBindingActive(b, now) {
			continue
		}
		rd, rdErr := tx.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if rdErr != nil {
			continue // skip unresolvable — fail closed per permission
		}
		for _, p := range rd.Permissions {
			if p == permission {
				return true, nil
			}
		}
	}

	return false, nil
}

// ---------------------------------------------------------------------------
// Actor admission at the service boundary
// ---------------------------------------------------------------------------

// allowedMembershipCredentials is the closed allowlist of credential kinds
// admitted for every exported ProjectMembershipService mutation and for the
// assignable-roles view (AddMember, UpdateMemberRole, RemoveMember,
// TransferOwnership, SetMemberRoles, AssignableRoles) without a further
// token check: interactive session JWTs and dev credentials. A user access
// token is admitted by checkMembershipActor under the token rules below;
// every other kind is refused.
//
// HTTP handler-level checks remain as defense-in-depth, but cannot be the
// only enforcement — direct service callers (e.g., via admin role-binding
// endpoints) must also be gated.
var allowedMembershipCredentials = map[CredentialKind]bool{
	CredentialKindInteractive: true,
	CredentialKindDev:         true,
}

// ErrCodeMembershipCredentialInsufficient is the stable denial code for
// membership mutations rejected due to credential kind.
const ErrCodeMembershipCredentialInsufficient = "credential_insufficient"

// systemCallerContextKey marks a context as belonging to a trusted internal
// caller (migration, reconciliation, system recovery). Contexts carrying
// this key bypass the credential-kind check but NOT authorization.
//
// Usage (narrow and explicit):
//
//	ctx = WithSystemCaller(ctx)
//	svc.AddMember(ctx, req)
type systemCallerContextKey struct{}

// WithSystemCaller returns a context marked as a trusted internal system
// caller. This bypasses credential-kind enforcement in membership mutations.
// Only used by narrow, trusted internal paths (migrations, reconciliation).
func WithSystemCaller(ctx context.Context) context.Context {
	return context.WithValue(ctx, systemCallerContextKey{}, true)
}

// isSystemCaller returns true if the context is marked as an internal system
// caller via WithSystemCaller.
func isSystemCaller(ctx context.Context) bool {
	v, _ := ctx.Value(systemCallerContextKey{}).(bool)
	return v
}

// membershipCallerIsToken reports whether the request is sent with a user
// access token: the credential kind is a user access token, or the
// identity is a token identity. Either one marks a token caller, so a
// context that carries only one of them is still treated as a token.
func membershipCallerIsToken(ctx context.Context) bool {
	return GetCredentialContextFromContext(ctx).Kind == CredentialKindUAT ||
		IsScopedUserIdentity(GetIdentityFromContext(ctx))
}

// checkMembershipActor admits the caller of a membership operation on
// projectID at the service boundary. It returns a denial decision if the
// caller is refused, nil if admitted.
//
//   - System callers (marked via WithSystemCaller) are admitted.
//   - Interactive session and dev credentials are admitted.
//   - A user access token is admitted only when its identity is a token
//     identity and it passes project.manage on the project through the
//     authorization service: its selectors must carry project:manage, its
//     boundary must cover the project, and a project-boundary token's
//     holder must still be a member of the project. The governance matrix,
//     CanDelegate and the other invariants of the operation apply after
//     this, through the holder's own project role.
//   - Every other credential kind, and a missing one, is refused.
//
// In every admitted case the context identity must be the request actor.
func (svc *ProjectMembershipService) checkMembershipActor(ctx context.Context, actorID, projectID string) *MembershipDecision {
	// Trusted internal callers bypass the credential gate.
	if isSystemCaller(ctx) {
		return nil
	}

	cred := GetCredentialContextFromContext(ctx)

	// Reject missing credential context (no credential == no trust).
	if cred.Kind == "" {
		return &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeMembershipCredentialInsufficient,
			Reason:     "membership changes require a user session or a user access token",
			HTTPStatus: 403,
		}
	}

	token := cred.Kind == CredentialKindUAT
	if !token && !allowedMembershipCredentials[cred.Kind] {
		return &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeMembershipCredentialInsufficient,
			Reason:     fmt.Sprintf("membership changes require a user session or a user access token; credential kind %q is not allowed", cred.Kind),
			HTTPStatus: 403,
		}
	}

	// Bind credential identity to actor ID: the context identity must
	// match the actor specified in the request.
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeMembershipCredentialInsufficient,
			Reason:     "membership mutations require an authenticated identity",
			HTTPStatus: 403,
		}
	}
	if identity.ID() != actorID {
		return &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeMembershipCredentialInsufficient,
			Reason:     "credential identity does not match the actor",
			HTTPStatus: 403,
		}
	}
	if !token {
		if IsScopedUserIdentity(identity) {
			// A token identity is admitted only under the token rules.
			return &MembershipDecision{
				Allowed:    false,
				DenialCode: ErrCodeMembershipCredentialInsufficient,
				Reason:     "a user access token identity requires a user access token credential",
				HTTPStatus: 403,
			}
		}
		return nil // accepted
	}

	// A user access token: the identity must be a token identity, so its
	// selectors and boundary are known.
	if !IsScopedUserIdentity(identity) {
		return &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeMembershipCredentialInsufficient,
			Reason:     "a user access token credential requires a token identity",
			HTTPStatus: 403,
		}
	}
	if svc.authz == nil {
		return &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeMembershipCredentialInsufficient,
			Reason:     "membership changes by user access token require the authorization service",
			HTTPStatus: 403,
		}
	}
	if projectID == "" {
		return &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeForbidden,
			Reason:     "membership changes by user access token require a project",
			HTTPStatus: 403,
		}
	}
	if d := svc.authz.CheckAccess(ctx, identity, Resource{Type: "project", ID: projectID}, ActionManage); !d.Allowed {
		return &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeForbidden,
			Reason:     "the user access token does not allow project.manage on this project",
			HTTPStatus: 403,
		}
	}
	return nil // accepted
}

// ---------------------------------------------------------------------------
// Governance check — the CT1 D5 typed governance matrix
// ---------------------------------------------------------------------------

// checkGovernance evaluates whether the actor is permitted to perform the
// described operation on the target role. Returns a decision with a stable
// denial code if denied.
//
// When the actor has no project role, a hub-level authority override is
// checked: actors with effective hub/system role_binding.create or
// role_binding.delete authority can manage project-scoped role bindings.
// Global admin override bypasses the project governance matrix and
// direct-owner requirement, but CanDelegate and last-owner invariants
// are enforced separately by the calling mutation methods.
func (svc *ProjectMembershipService) checkGovernance(ctx context.Context, req MembershipRequest, targetRoleName string) MembershipDecision {
	actorRole := svc.projectEffectiveRole(ctx, req.Actor.ID(), req.ProjectID)
	if actorRole == "" {
		// Brief §1: hub-level role_binding authority override. Server-side
		// re-proof — the handler-level check only gates the HTTP endpoint;
		// the domain service re-validates at its own boundary.
		if svc.actorHasHubRoleBindingAuthority(ctx, req.Actor.ID(), req.Op) {
			return MembershipDecision{Allowed: true}
		}
		return *noProjectRoleDecision()
	}

	// The governance matrix from CT1 D5:
	//
	// Actor role   | Target: member | Target: admin | Target: owner
	// -------------|----------------|---------------|---------------
	// member       | No             | No            | No
	// admin        | Yes (add/change/remove) | No   | No
	// owner        | Yes            | Yes           | Yes (last-owner guard)
	//
	// For update (role change), both old and new target roles must be governed.
	// For remove, the target role must be governed.
	// For add, the target role must be governed.

	permitted := svc.isOperationPermitted(actorRole, req.Op, targetRoleName)
	if !permitted {
		code := ErrCodeRoleAssignmentForbidden
		if isProtectedRole(targetRoleName) {
			code = ErrCodeTargetRoleProtected
		}
		return MembershipDecision{
			Allowed:    false,
			DenialCode: code,
			Reason:     fmt.Sprintf("actor role %q cannot %s target role %q", actorRole, req.Op, targetRoleName),
			HTTPStatus: 403,
		}
	}

	// Owner-level operations require a direct owner binding, not group-derived.
	// This check does not apply to hub-level global admins (already returned
	// above when actorRole == "").
	if requiresDirectOwner(targetRoleName) {
		if !svc.isActorDirectOwner(ctx, req.Actor.ID(), req.ProjectID) {
			return MembershipDecision{
				Allowed:    false,
				DenialCode: ErrCodeRoleAssignmentForbidden,
				Reason:     "only direct project owners can manage admin and owner roles",
				HTTPStatus: 403,
			}
		}
	}

	return MembershipDecision{Allowed: true}
}

// isOperationPermitted implements the governance matrix.
func (svc *ProjectMembershipService) isOperationPermitted(actorRole string, op MembershipOp, targetRole string) bool {
	switch actorRole {
	case store.ProjectRoleOwner:
		// Owners can perform any operation on any target role.
		return true
	case store.ProjectRoleAdmin:
		// Admins can only manage ordinary members and viewers.
		return targetRole == store.ProjectRoleMember || targetRole == store.ProjectRoleViewer
	default:
		// Members cannot manage membership.
		return false
	}
}

// requiresDirectOwner returns true if the target role requires the actor to
// hold a direct (not group-derived) project-owner binding.
func requiresDirectOwner(targetRole string) bool {
	return targetRole == store.ProjectRoleOwner || targetRole == store.ProjectRoleAdmin
}

// isProtectedRole returns true if the target role is protected (admin/owner).
func isProtectedRole(role string) bool {
	return role == store.ProjectRoleOwner || role == store.ProjectRoleAdmin
}

// ---------------------------------------------------------------------------
// Role kind
// ---------------------------------------------------------------------------

// roleKindBuiltIn and roleKindCustom are the only two values projectRoleKind
// returns. Review r2 R2-6: N1 centralised the derivation in projectRoleKind,
// but the "builtin"/"custom" string literals it returns were still
// hand-typed at every comparison and default site; a typo there would
// compile. These constants are that single spelling.
const (
	roleKindBuiltIn = "builtin"
	roleKindCustom  = "custom"
)

// projectRoleKind returns roleKindBuiltIn or roleKindCustom for a
// project-scoped role name, for the additive roleKind response field
// (ptone/scion#2529 P1). N1 (review r1): this was previously inlined at four
// call sites
// (list/add/projectMemberEnricher.group in handlers_project_members.go, plus the
// audit code in project_membership_set.go); extracted here so there is
// exactly one definition of "builtin" vs "custom" for display and audit
// purposes.
//
// It takes the definition, not the name: a custom (non-system) role that
// holds a built-in name is custom (ptone/scion#5519). A nil definition is
// custom.
func projectRoleKind(rd *store.RoleDefinition) string {
	if store.IsBuiltInProjectMembershipRoleDef(rd) {
		return roleKindBuiltIn
	}
	return roleKindCustom
}

// ---------------------------------------------------------------------------
// Principal eligibility
// ---------------------------------------------------------------------------

// principalEligibleForRole checks whether the principal type is eligible for
// the target role. Per CT1 D3:
//   - project-owner: direct user only (permanent invariant)
//   - project-admin: direct user or group (D3 approved)
//   - project-member, project-viewer: user, agent, or group
//
// It takes the definition: a custom (non-system) role that holds a built-in
// name gets the custom-role rule (ptone/scion#5519).
func principalEligibleForRole(principalType string, rd *store.RoleDefinition) bool {
	roleName := ""
	if rd != nil {
		roleName = rd.Name
	}
	// L4 (review r1): the custom-role branch is reached only for a role name
	// explicitly known NOT to be built-in — not as the switch's default. A
	// name that reaches the switch below without matching any case (e.g. an
	// unanticipated built-in role added to the registry but not here) fails
	// closed instead of silently falling through to the permissive
	// user/group rule meant for custom roles.
	if !store.IsBuiltInProjectMembershipRoleDef(rd) {
		// Custom project-scoped roles (ptone/scion#2529 D1, ruling "block"):
		// user and group only. A custom binding on an agent is a delegation
		// grant and stays hub-gated via /admin/role-bindings. This is the
		// one eligibility switch for custom roles; no other call site may
		// special-case principal type for custom-role eligibility.
		return principalType == store.RoleBindingPrincipalUser ||
			principalType == store.RoleBindingPrincipalGroup
	}
	switch roleName {
	case store.ProjectRoleOwner:
		return principalType == store.RoleBindingPrincipalUser
	case store.ProjectRoleAdmin:
		// D3: groups are now eligible for project-admin.
		return principalType == store.RoleBindingPrincipalUser ||
			principalType == store.RoleBindingPrincipalGroup
	case store.ProjectRoleMember, store.ProjectRoleViewer:
		// project-viewer is assignable wherever project-member is
		// (ptone/scion#5519).
		return principalType == store.RoleBindingPrincipalUser ||
			principalType == store.RoleBindingPrincipalAgent ||
			principalType == store.RoleBindingPrincipalGroup
	default:
		// Fail closed: IsBuiltInProjectMembershipRole said this name is
		// built-in, but it matches none of the cases above. Should not
		// happen; if it ever does, refuse rather than guess.
		return false
	}
}

// ---------------------------------------------------------------------------
// Core mutation operations
// ---------------------------------------------------------------------------

// AddMember adds a member to a project with governance, delegation, one-binding
// enforcement, and audit.
func (svc *ProjectMembershipService) AddMember(ctx context.Context, req MembershipRequest) (*MembershipResult, *MembershipDecision) {
	// Actor admission at the service boundary (checkMembershipActor).
	if denial := svc.checkMembershipActor(ctx, req.Actor.ID(), req.ProjectID); denial != nil {
		return nil, denial
	}

	// Resolve target role definition.
	roleDef, err := svc.store.GetRoleDefinition(ctx, req.RoleDefID)
	if err != nil {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "role definition not found", HTTPStatus: 400}
	}
	if !store.IsBuiltInProjectMembershipRoleDef(roleDef) {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "forbidden", Reason: "invalid project role: " + roleDef.Name, HTTPStatus: 400}
	}
	if roleDef.ScopeType != store.RoleScopeProject {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "forbidden", Reason: "only project-scoped roles can be assigned", HTTPStatus: 400}
	}

	// Principal eligibility.
	if !principalEligibleForRole(req.PrincipalType, roleDef) {
		return nil, &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodePrincipalIneligible,
			Reason:     fmt.Sprintf("role %q requires direct users only; cannot be assigned to %s principals", roleDef.Name, req.PrincipalType),
			HTTPStatus: 400,
		}
	}

	// Governance check.
	decision := svc.checkGovernance(ctx, req, builtInRoleName(roleDef))
	if !decision.Allowed {
		return nil, &decision
	}

	// Delegation check (non-amplification): actor must hold all permissions
	// in the target role.
	if svc.authz != nil {
		delDecision := svc.authz.CanDelegate(ctx, req.Actor, GrantDescriptor{
			Type:             GrantTypeRoleBinding,
			RoleDefinitionID: req.RoleDefID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          req.ProjectID,
			GranteeType:      req.PrincipalType,
			GranteeID:        req.PrincipalID,
		})
		if !delDecision.Allowed {
			return nil, canDelegateRefusal(roleDef, delDecision.Reason)
		}
	}

	// Principal address: a user must be an email or a well-formed user ID,
	// an agent a well-formed agent ID, as on members PUT
	// (ptone/scion#3478). Checked once the actor is authorized; the
	// canonical spelling is stored.
	principalID, ok := canonicalMemberPrincipalID(req.PrincipalType, req.PrincipalID)
	if !ok {
		return nil, &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeInvalidRequest,
			Reason:     memberPrincipalAddressMessage(req.PrincipalType, req.PrincipalID),
			HTTPStatus: 400,
		}
	}
	req.PrincipalID = principalID

	// Project members groups cannot be granted roles. Checked after the
	// actor is authorized (so the refusal is only visible to callers who may
	// manage this project) and before the transaction: the marker
	// annotations cannot be changed through the API.
	if isProjectMembersGroupPrincipal(ctx, svc.store, req.PrincipalType, req.PrincipalID) {
		return nil, projectMembersGroupPrincipalDecision(req.PrincipalID)
	}

	// R3-1 + O-1: acquire project lock and check existing bindings inside the
	// same transaction. The lock serializes concurrent membership mutations
	// for this project (FOR UPDATE on PostgreSQL; no-op on SQLite). The D4
	// existing-binding check inside the locked tx prevents two concurrent
	// AddMember requests from both seeing zero bindings and both creating.
	//
	// R4 O-1: the actor's effective role and direct-owner status are
	// re-evaluated from the transactional store AFTER acquiring the lock.
	//
	// R2-1: hub-level authority is re-evaluated inside the transaction from
	// the tx store, closing the TOCTOU window where concurrent authority
	// revocation (system grant removal, group membership change, actor
	// suspension, access constraint) could commit between the pre-tx
	// governance check and the locked decision point.
	var result *MembershipResult
	var membersGroupChanged bool
	txErr := svc.store.WithTx(ctx, func(tx store.Store) error {
		// Acquire project-scoped membership lock.
		if err := tx.LockProjectForMembership(ctx, req.ProjectID); err != nil {
			return fmt.Errorf("lock project: %w", err)
		}

		// R4 O-1: re-evaluate actor authority under lock.
		// R5 O-1: propagate store errors as 500 instead of masking as 403.
		actorRole, roleErr := svc.projectEffectiveRoleFromStore(ctx, tx, req.Actor.ID(), req.ProjectID)
		if roleErr != nil {
			return fmt.Errorf("authority lookup failed under lock: %w", roleErr)
		}
		// hubOverride tracks whether the actor is authorized through
		// hub-level role_binding authority rather than a project role.
		// When true, project governance matrix and direct-owner checks
		// are skipped, but CanDelegate and last-owner guards still apply.
		hubOverride := false
		actorIsDirectOwner := false
		if actorRole == "" {
			// R2-1: revalidate hub-level authority from the tx store.
			// This reads the latest committed state of system-scoped
			// bindings through the same transaction, closing the TOCTOU
			// window. Fail closed on store errors.
			hasHubAuth, hubErr := svc.actorHasHubRoleBindingAuthorityTx(ctx, tx, req.Actor.ID(), req.Op)
			if hubErr != nil {
				return fmt.Errorf("hub authority revalidation failed (fail-closed): %w", hubErr)
			}
			if hasHubAuth {
				hubOverride = true
			} else {
				return asGovernanceDenial(*noProjectRoleUnderLockDecision())
			}
		}
		if !hubOverride {
			var ownerErr error
			actorIsDirectOwner, ownerErr = svc.isActorDirectOwnerFromStore(ctx, tx, req.Actor.ID(), req.ProjectID)
			if ownerErr != nil {
				return fmt.Errorf("owner lookup failed under lock: %w", ownerErr)
			}
			if !svc.isOperationPermitted(actorRole, req.Op, builtInRoleName(roleDef)) {
				return governanceDenial(403, fmt.Sprintf("actor role %q cannot %s target role %q (re-evaluated under lock)", actorRole, req.Op, roleDef.Name))
			}
			// Fail-closed defence in depth; see isActorDirectOwnerFromStore.
			if requiresDirectOwner(builtInRoleName(roleDef)) && !actorIsDirectOwner {
				return governanceDenial(403, "only direct project owners can manage admin and owner roles (re-evaluated under lock)")
			}
		}

		// One-binding invariant (D4): re-check under lock.
		existingBindings, err := svc.findExistingDirectBindingsFromStore(ctx, tx, req.PrincipalType, req.PrincipalID, req.ProjectID)
		if err != nil {
			return fmt.Errorf("check existing bindings: %w", err)
		}
		if len(existingBindings) > 0 {
			// Atomic replacement inline (D4): replace existing binding(s) with
			// the new role inside this locked transaction.
			primary := svc.highestAuthorityBindingFromStore(ctx, tx, existingBindings)
			if primary == nil {
				primary = existingBindings[0]
			}
			oldRoleDef, rdErr := tx.GetRoleDefinition(ctx, primary.RoleDefinitionID)
			if rdErr != nil {
				return fmt.Errorf("resolve existing role: %w", rdErr)
			}

			// RS3: CreateOnly enforcement — the generic role-binding POST
			// endpoint sets CreateOnly=true so that it never mutates an
			// existing built-in membership. The check runs inside the
			// locked transaction, making it atomic: a concurrent create
			// that wins the lock first will cause the loser to see the
			// winner's binding here and correctly conflict.
			if req.CreateOnly {
				if oldRoleDef.Name == roleDef.Name && len(existingBindings) == 1 {
					// Exact duplicate built-in — conflict, not false success.
					return governanceDenial(409,
						fmt.Sprintf("principal already has built-in membership role %q in this project", oldRoleDef.Name))
				}
				// Different built-in — conflict naming the existing role.
				return governanceDenial(409,
					fmt.Sprintf("principal already has built-in membership role %q in this project; use the project membership endpoint to change roles", oldRoleDef.Name))
			}

			// Idempotent: same role and single binding → return existing.
			if oldRoleDef.Name == roleDef.Name && len(existingBindings) == 1 {
				if changed, syncErr := syncProjectMembersGroupPrincipalTx(ctx, tx, req.ProjectID, req.PrincipalType, req.PrincipalID, svc.nowFunc()); syncErr != nil {
					return syncErr
				} else if changed {
					membersGroupChanged = true
				}
				result = &MembershipResult{Binding: primary, NewRole: roleDef.Name, Op: MembershipOpAdd, Replaced: false}
				return nil
			}
			// Governance check for the old role (since we're replacing it).
			// actorRole already re-evaluated under lock above.
			// Hub-override actors bypass the project governance matrix.
			if !hubOverride {
				if !svc.isOperationPermitted(actorRole, req.Op, builtInRoleName(oldRoleDef)) {
					reason := fmt.Sprintf("actor role %q cannot %s target role %q", actorRole, req.Op, oldRoleDef.Name)
					if isProtectedRole(builtInRoleName(oldRoleDef)) {
						reason = "target role is protected: " + reason
					}
					return governanceDenial(403, reason)
				}
				// Fail-closed defence in depth; see isActorDirectOwnerFromStore.
				if requiresDirectOwner(builtInRoleName(oldRoleDef)) && !actorIsDirectOwner {
					return governanceDenial(403, "only direct project owners can manage admin and owner roles")
				}
			}
			// Last-owner guard for demotions (ptone/scion#2769): note
			// whether a usable owner binding is being replaced, then check
			// the post-state after the replacement.
			// One instant for the pre-state and post-state checks.
			now := svc.nowFunc()
			var demotedOwners []*store.RoleBinding
			removedUsable := false
			if builtInRoleName(roleDef) != store.ProjectRoleOwner {
				var oErr error
				if demotedOwners, oErr = ownerBindingsAmong(ctx, tx, existingBindings); oErr != nil {
					return oErr
				}
				if removedUsable, oErr = anyUsableOwnerBinding(ctx, tx, demotedOwners, now); oErr != nil {
					return fmt.Errorf("cannot verify usable owner: %w", oErr)
				}
			}
			replaced, rErr := svc.replaceBindingTx(ctx, tx, existingBindings, roleDef.ID, req.Actor.ID())
			if rErr != nil {
				return rErr
			}
			if len(demotedOwners) > 0 {
				if err := enforceOwnerRemovalTx(ctx, tx, req.ProjectID, now, removedUsable); err != nil {
					return err
				}
			}
			if changed, syncErr := syncProjectMembersGroupPrincipalTx(ctx, tx, req.ProjectID, req.PrincipalType, req.PrincipalID, now); syncErr != nil {
				return syncErr
			} else if changed {
				membersGroupChanged = true
			}
			if aErr := svc.createAuditRecord(ctx, tx, &store.MutationAuditRecord{
				MutationType: "project_member_role_change",
				TargetType:   "project_membership",
				TargetID:     req.ProjectID,
				BeforeSummary: marshalAuditJSON(map[string]string{
					"principalId": primary.PrincipalID,
					"role":        oldRoleDef.Name,
				}),
				AfterSummary: marshalAuditJSON(map[string]string{
					"principalId": primary.PrincipalID,
					"role":        roleDef.Name,
				}),
			}); aErr != nil {
				return aErr
			}
			result = &MembershipResult{Binding: replaced, OldRole: oldRoleDef.Name, NewRole: roleDef.Name, Op: MembershipOpAdd, Replaced: true}
			return nil
		}

		// Create the new binding and audit record.
		created, cErr := tx.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: req.RoleDefID,
			PrincipalType:    req.PrincipalType,
			PrincipalID:      req.PrincipalID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          req.ProjectID,
			NotBefore:        req.NotBefore,
			ExpiresAt:        req.ExpiresAt,
			CreatedBy:        req.Actor.ID(),
		})
		if cErr != nil {
			return cErr
		}
		if changed, syncErr := syncProjectMembersGroupPrincipalTx(ctx, tx, req.ProjectID, req.PrincipalType, req.PrincipalID, svc.nowFunc()); syncErr != nil {
			return syncErr
		} else if changed {
			membersGroupChanged = true
		}
		if aErr := svc.createAuditRecord(ctx, tx, &store.MutationAuditRecord{
			MutationType: "project_member_add",
			TargetType:   "project_membership",
			TargetID:     req.ProjectID,
			AfterSummary: marshalAuditJSON(map[string]string{
				"principalType": req.PrincipalType,
				"principalId":   req.PrincipalID,
				"role":          roleDef.Name,
			}),
		}); aErr != nil {
			return aErr
		}
		result = &MembershipResult{Binding: created, NewRole: roleDef.Name, Op: MembershipOpAdd}
		return nil
	})
	if txErr != nil {
		if txErr == store.ErrAlreadyExists {
			return nil, &MembershipDecision{Allowed: false, DenialCode: "conflict", Reason: "this member already has this role in this project", HTTPStatus: 409}
		}
		if d := storeMembersGroupPrincipalDecision(txErr); d != nil {
			return nil, d
		}
		if isLastOwnerError(txErr) {
			return nil, lastOwnerDenial()
		}
		var gdErr *governanceDenialError
		if errors.As(txErr, &gdErr) {
			return nil, &gdErr.decision
		}
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: "failed to create binding: " + txErr.Error(), HTTPStatus: 500}
	}

	if membersGroupChanged {
		svc.notifyGroupMembershipChanged(req.PrincipalType, req.PrincipalID)
	}

	svc.logger.Info("project member added via service",
		"project_id", req.ProjectID, "binding_id", result.Binding.ID,
		"role", roleDef.Name, "principal", req.PrincipalType+":"+req.PrincipalID,
		"actor_id", req.Actor.ID())

	return result, nil
}

// UpdateMemberRole changes a member's role with governance, delegation,
// last-owner guard, one-binding enforcement, and audit.
func (svc *ProjectMembershipService) UpdateMemberRole(ctx context.Context, req MembershipRequest) (*MembershipResult, *MembershipDecision) {
	// Actor admission at the service boundary (checkMembershipActor).
	if denial := svc.checkMembershipActor(ctx, req.Actor.ID(), req.ProjectID); denial != nil {
		return nil, denial
	}

	// Fetch existing binding.
	existing, err := svc.store.GetRoleBinding(ctx, req.BindingID)
	if err != nil {
		if err == store.ErrNotFound {
			return nil, &MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "binding not found", HTTPStatus: 404}
		}
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: err.Error(), HTTPStatus: 500}
	}
	if existing.ScopeType != store.RoleScopeProject || existing.ScopeID != req.ProjectID {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "binding not found in this project", HTTPStatus: 404}
	}

	// Resolve old and new role definitions.
	oldRoleDef, err := svc.store.GetRoleDefinition(ctx, existing.RoleDefinitionID)
	if err != nil {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: "cannot resolve old role", HTTPStatus: 500}
	}
	newRoleDef, err := svc.store.GetRoleDefinition(ctx, req.NewRoleDefID)
	if err != nil {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "new role definition not found", HTTPStatus: 400}
	}
	if !store.IsBuiltInProjectMembershipRoleDef(newRoleDef) {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "forbidden", Reason: "invalid project role: " + newRoleDef.Name, HTTPStatus: 400}
	}
	if newRoleDef.ScopeType != store.RoleScopeProject {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "forbidden", Reason: "only project-scoped roles can be assigned", HTTPStatus: 400}
	}

	// Principal eligibility for new role.
	if !principalEligibleForRole(existing.PrincipalType, newRoleDef) {
		return nil, &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodePrincipalIneligible,
			Reason:     fmt.Sprintf("role %q cannot be assigned to %s principals", newRoleDef.Name, existing.PrincipalType),
			HTTPStatus: 400,
		}
	}
	// A role change re-creates the binding, so it is refused for a project
	// members group principal. Deleting the existing binding stays allowed.
	if isProjectMembersGroupPrincipal(ctx, svc.store, existing.PrincipalType, existing.PrincipalID) {
		return nil, projectMembersGroupPrincipalDecision(existing.PrincipalID)
	}

	// Governance: check both old and new target roles.
	decision := svc.checkGovernance(ctx, req, builtInRoleName(oldRoleDef))
	if !decision.Allowed {
		return nil, &decision
	}
	if oldRoleDef.Name != newRoleDef.Name {
		decision = svc.checkGovernance(ctx, req, builtInRoleName(newRoleDef))
		if !decision.Allowed {
			return nil, &decision
		}
	}

	// Delegation: conditional-on-increase. Check only when authority increases.
	if projectRoleLevel(builtInRoleName(newRoleDef)) > projectRoleLevel(builtInRoleName(oldRoleDef)) {
		if svc.authz != nil {
			delDecision := svc.authz.CanDelegate(ctx, req.Actor, GrantDescriptor{
				Type:             GrantTypeRoleBinding,
				RoleDefinitionID: req.NewRoleDefID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          req.ProjectID,
				GranteeType:      req.PrincipalType,
				GranteeID:        req.PrincipalID,
			})
			if !delDecision.Allowed {
				return nil, canDelegateRefusalFor(newRoleDef, "the new role", delDecision.Reason)
			}
		}
	}

	// Atomic replacement inside a transaction: create new binding, delete old
	// binding, enforce last-owner guard, and write audit record.
	// R3-1: acquire project lock to prevent write-skew under PostgreSQL.
	// R2-R1: the last-owner check is inside the transaction to prevent TOCTOU.
	// R4 O-1: re-evaluate actor authority and re-fetch target inside the lock.
	// R2-1: hub authority is re-evaluated inside the tx to close the TOCTOU window.
	var created *store.RoleBinding
	var membersGroupChanged bool
	var desktopLosses []desktopMemberLoss
	txErr := svc.store.WithTx(ctx, func(tx store.Store) error {
		// A change that drops access_constraint.admin takes the
		// admin-guard lock before the project lock, the order user
		// delete uses.
		if roleHasConstraintAdmin(oldRoleDef) && !roleHasConstraintAdmin(newRoleDef) {
			if err := lockConstraintAdminGuard(ctx, tx); err != nil {
				return err
			}
		}
		// Acquire project-scoped membership lock.
		if err := tx.LockProjectForMembership(ctx, req.ProjectID); err != nil {
			return fmt.Errorf("lock project: %w", err)
		}

		// R4 O-1: re-evaluate actor authority under lock.
		// R5 O-1: propagate store errors as 500 instead of masking as 403.
		actorRole, roleErr := svc.projectEffectiveRoleFromStore(ctx, tx, req.Actor.ID(), req.ProjectID)
		if roleErr != nil {
			return fmt.Errorf("authority lookup failed under lock: %w", roleErr)
		}
		hubOverride := false
		if actorRole == "" {
			// R2-1: revalidate hub-level authority from the tx store.
			hasHubAuth, hubErr := svc.actorHasHubRoleBindingAuthorityTx(ctx, tx, req.Actor.ID(), req.Op)
			if hubErr != nil {
				return fmt.Errorf("hub authority revalidation failed (fail-closed): %w", hubErr)
			}
			if hasHubAuth {
				hubOverride = true
			} else {
				return asGovernanceDenial(*noProjectRoleUnderLockDecision())
			}
		}

		// Re-fetch the target binding under lock to detect concurrent removal.
		existing, err = tx.GetRoleBinding(ctx, req.BindingID)
		if err != nil {
			if err == store.ErrNotFound {
				return governanceDenial(404, "binding not found (re-fetched under lock)")
			}
			return fmt.Errorf("re-fetch binding: %w", err)
		}
		// Re-resolve old role under lock.
		oldRoleDef, err = tx.GetRoleDefinition(ctx, existing.RoleDefinitionID)
		if err != nil {
			return fmt.Errorf("resolve old role under lock: %w", err)
		}

		// Re-validate governance under lock with fresh actor role.
		// Hub-override actors bypass project governance matrix.
		if !hubOverride {
			actorIsDirectOwner, ownerErr := svc.isActorDirectOwnerFromStore(ctx, tx, req.Actor.ID(), req.ProjectID)
			if ownerErr != nil {
				return fmt.Errorf("owner lookup failed under lock: %w", ownerErr)
			}
			if !svc.isOperationPermitted(actorRole, req.Op, builtInRoleName(oldRoleDef)) {
				return governanceDenial(403, fmt.Sprintf("actor role %q cannot %s target role %q (re-evaluated under lock)", actorRole, req.Op, oldRoleDef.Name))
			}
			if oldRoleDef.Name != newRoleDef.Name {
				if !svc.isOperationPermitted(actorRole, req.Op, builtInRoleName(newRoleDef)) {
					return governanceDenial(403, fmt.Sprintf("actor role %q cannot %s target role %q (re-evaluated under lock)", actorRole, req.Op, newRoleDef.Name))
				}
			}
			// Fail-closed defence in depth; see isActorDirectOwnerFromStore.
			if requiresDirectOwner(builtInRoleName(oldRoleDef)) && !actorIsDirectOwner {
				return governanceDenial(403, "only direct project owners can manage admin and owner roles (re-evaluated under lock)")
			}
			// Fail-closed defence in depth; see isActorDirectOwnerFromStore.
			if oldRoleDef.Name != newRoleDef.Name && requiresDirectOwner(builtInRoleName(newRoleDef)) && !actorIsDirectOwner {
				return governanceDenial(403, "only direct project owners can manage admin and owner roles (re-evaluated under lock)")
			}
		}

		// Last-owner guard (inside tx for serialization, ptone/scion#2769):
		// note whether the demoted binding is a usable owner, then check the
		// post-state after the delete and re-create below.
		demotesOwner := builtInRoleName(oldRoleDef) == store.ProjectRoleOwner && builtInRoleName(newRoleDef) != store.ProjectRoleOwner
		now := svc.nowFunc() // one instant for the pre-state and post-state checks
		removedUsable := false
		if demotesOwner {
			if removedUsable, err = anyUsableOwnerBinding(ctx, tx, []*store.RoleBinding{existing}, now); err != nil {
				return fmt.Errorf("cannot verify usable owner: %w", err)
			}
		}

		// Constraint-admin lockout guard, shared with user suspend and
		// delete.
		if !roleHasConstraintAdmin(newRoleDef) {
			if err := checkRoleBindingRemovalAdminLockout(ctx, tx, now, existing); err != nil {
				return err
			}
		}

		// Carry forward continuous effective start across an atomic
		// qualifying -> qualifying role replacement so desktop grants backed
		// by this binding do not experience a synthetic continuity gap.
		var effectiveSince time.Time
		if oldRoleDef != nil && newRoleDef != nil &&
			oldRoleDef.ConfersProjectMembership() && newRoleDef.ConfersProjectMembership() &&
			isBindingActive(existing, now) {
			effectiveSince = existing.EffectiveStart()
		}

		// Delete old binding before creating replacement to satisfy the D4
		// partial unique index (one binding per principal per project).
		if err := tx.DeleteRoleBinding(ctx, req.BindingID); err != nil {
			return fmt.Errorf("delete old binding: %w", err)
		}
		created, err = tx.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: req.NewRoleDefID,
			PrincipalType:    existing.PrincipalType,
			PrincipalID:      existing.PrincipalID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          req.ProjectID,
			NotBefore:        existing.NotBefore,
			ExpiresAt:        existing.ExpiresAt,
			CreatedBy:        req.Actor.ID(),
			EffectiveSince:   effectiveSince,
		})
		if err != nil {
			return fmt.Errorf("create replacement binding: %w", err)
		}
		if demotesOwner {
			if err := enforceOwnerRemovalTx(ctx, tx, req.ProjectID, now, removedUsable); err != nil {
				return err
			}
		}
		// A role change can end access (for example a role without agent
		// read): re-evaluate the principal (ptone/scion#3433). A no-op
		// when access continues.
		if err := enqueueMembershipLossForPrincipalTx(ctx, tx, existing.PrincipalType, existing.PrincipalID, req.ProjectID, store.MembershipLossTriggerMemberRoleChange, auditActorFromContext(ctx)); err != nil {
			return err
		}
		affectedUsers, err := resolveAffectedUsersForPrincipalTx(ctx, tx, existing.PrincipalType, existing.PrincipalID)
		if err != nil {
			return err
		}
		desktopLosses, err = revokeDesktopGrantsOnFinalLossTx(ctx, tx, svc.authz, req.ProjectID, affectedUsers)
		if err != nil {
			return err
		}
		if changed, syncErr := syncProjectMembersGroupPrincipalTx(ctx, tx, req.ProjectID, existing.PrincipalType, existing.PrincipalID, now); syncErr != nil {
			return syncErr
		} else if changed {
			membersGroupChanged = true
		}
		return svc.createAuditRecord(ctx, tx, &store.MutationAuditRecord{
			MutationType: "project_member_role_change",
			TargetType:   "project_membership",
			TargetID:     req.ProjectID,
			BeforeSummary: marshalAuditJSON(map[string]string{
				"principalId": existing.PrincipalID,
				"role":        oldRoleDef.Name,
			}),
			AfterSummary: marshalAuditJSON(map[string]string{
				"principalId": existing.PrincipalID,
				"role":        newRoleDef.Name,
			}),
		})
	})
	if txErr != nil {
		if isLastOwnerError(txErr) {
			return nil, lastOwnerDenial()
		}
		var gdErr *governanceDenialError
		if errors.As(txErr, &gdErr) {
			return nil, &gdErr.decision
		}
		if d := constraintAdminLockoutDecision(txErr); d != nil {
			return nil, d
		}
		if d := storeMembersGroupPrincipalDecision(txErr); d != nil {
			return nil, d
		}
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: "role change failed: " + txErr.Error(), HTTPStatus: 500}
	}

	svc.notifyMembershipLoss()
	svc.notifyDesktopMemberLosses(ctx, desktopLosses)
	if membersGroupChanged {
		svc.notifyGroupMembershipChanged(existing.PrincipalType, existing.PrincipalID)
	}

	svc.logger.Info("project member role changed via service",
		"project_id", req.ProjectID, "old_role", oldRoleDef.Name,
		"new_role", newRoleDef.Name, "principal", existing.PrincipalType+":"+existing.PrincipalID,
		"actor_id", req.Actor.ID())

	return &MembershipResult{
		Binding: created,
		OldRole: oldRoleDef.Name,
		NewRole: newRoleDef.Name,
		Op:      MembershipOpUpdate,
	}, nil
}

// RemoveMember removes a project member with governance, last-owner guard,
// and audit.
func (svc *ProjectMembershipService) RemoveMember(ctx context.Context, req MembershipRequest) (*MembershipResult, *MembershipDecision) {
	// Actor admission at the service boundary (checkMembershipActor).
	if denial := svc.checkMembershipActor(ctx, req.Actor.ID(), req.ProjectID); denial != nil {
		return nil, denial
	}

	// Fetch binding.
	binding, err := svc.store.GetRoleBinding(ctx, req.BindingID)
	if err != nil {
		if err == store.ErrNotFound {
			return nil, &MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "binding not found", HTTPStatus: 404}
		}
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: err.Error(), HTTPStatus: 500}
	}
	if binding.ScopeType != store.RoleScopeProject || binding.ScopeID != req.ProjectID {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "binding not found in this project", HTTPStatus: 404}
	}

	// Resolve target role.
	roleDef, err := svc.store.GetRoleDefinition(ctx, binding.RoleDefinitionID)
	if err != nil {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: "cannot resolve role", HTTPStatus: 500}
	}

	// Governance check.
	decision := svc.checkGovernance(ctx, req, builtInRoleName(roleDef))
	if !decision.Allowed {
		return nil, &decision
	}

	// Delete the binding, enforce last-owner guard, and write audit inside a
	// transaction. R3-1: acquire project lock to prevent write-skew.
	// R2-R1: the last-owner check MUST be inside the transaction.
	// R4 O-1: re-evaluate actor authority and re-fetch target inside the lock.
	// R2-1: hub authority is re-evaluated inside the tx to close the TOCTOU window.
	var membersGroupChanged bool
	var desktopLosses []desktopMemberLoss
	txErr := svc.store.WithTx(ctx, func(tx store.Store) error {
		// Removing a constraint-admin binding takes the admin-guard lock
		// before the project lock, the order user delete uses.
		if roleHasConstraintAdmin(roleDef) {
			if err := lockConstraintAdminGuard(ctx, tx); err != nil {
				return err
			}
		}
		// Acquire project-scoped membership lock.
		if err := tx.LockProjectForMembership(ctx, req.ProjectID); err != nil {
			return fmt.Errorf("lock project: %w", err)
		}

		// R4 O-1: re-evaluate actor authority under lock.
		// R5 O-1: propagate store errors as 500 instead of masking as 403.
		actorRole, roleErr := svc.projectEffectiveRoleFromStore(ctx, tx, req.Actor.ID(), req.ProjectID)
		if roleErr != nil {
			return fmt.Errorf("authority lookup failed under lock: %w", roleErr)
		}
		hubOverride := false
		if actorRole == "" {
			// R2-1: revalidate hub-level authority from the tx store.
			hasHubAuth, hubErr := svc.actorHasHubRoleBindingAuthorityTx(ctx, tx, req.Actor.ID(), req.Op)
			if hubErr != nil {
				return fmt.Errorf("hub authority revalidation failed (fail-closed): %w", hubErr)
			}
			if hasHubAuth {
				hubOverride = true
			} else {
				return governanceDenial(403, "actor has no project role (re-evaluated under lock)")
			}
		}

		// Re-fetch the target binding under lock.
		binding, err = tx.GetRoleBinding(ctx, req.BindingID)
		if err != nil {
			if err == store.ErrNotFound {
				return governanceDenial(404, "binding not found (re-fetched under lock)")
			}
			return fmt.Errorf("re-fetch binding: %w", err)
		}
		// Re-resolve role under lock.
		roleDef, err = tx.GetRoleDefinition(ctx, binding.RoleDefinitionID)
		if err != nil {
			return fmt.Errorf("resolve role under lock: %w", err)
		}

		// Re-validate governance under lock.
		// Hub-override actors bypass project governance matrix.
		if !hubOverride {
			if !svc.isOperationPermitted(actorRole, req.Op, builtInRoleName(roleDef)) {
				return governanceDenial(403, fmt.Sprintf("actor role %q cannot %s target role %q (re-evaluated under lock)", actorRole, req.Op, roleDef.Name))
			}
			if requiresDirectOwner(builtInRoleName(roleDef)) {
				actorIsDirectOwner, ownerErr := svc.isActorDirectOwnerFromStore(ctx, tx, req.Actor.ID(), req.ProjectID)
				if ownerErr != nil {
					return fmt.Errorf("owner lookup failed under lock: %w", ownerErr)
				}
				// Fail-closed defence in depth; see isActorDirectOwnerFromStore.
				if !actorIsDirectOwner {
					return governanceDenial(403, "only direct project owners can manage admin and owner roles (re-evaluated under lock)")
				}
			}
		}

		// Last-owner guard (inside tx for serialization, ptone/scion#2769)
		// and the constraint-admin lockout guard (shared with user suspend
		// and delete), around the delete: the remove step LeaveProject
		// shares (removeProjectBindingsTx), with one instant for the
		// pre-state and post-state checks.
		var ownerBindings []*store.RoleBinding
		if builtInRoleName(roleDef) == store.ProjectRoleOwner {
			ownerBindings = []*store.RoleBinding{binding}
		}
		if err := removeProjectBindingsTx(ctx, tx, req.ProjectID, svc.nowFunc(), []*store.RoleBinding{binding}, ownerBindings); err != nil {
			return err
		}
		// Ask for the removed principal's standing to be re-evaluated
		// (ptone/scion#3433): a user, or every transitive member user of a
		// group principal.
		lossTrigger := req.LossTrigger
		if lossTrigger == "" {
			lossTrigger = store.MembershipLossTriggerMemberRemove
		}
		if err := enqueueMembershipLossForPrincipalTx(ctx, tx, binding.PrincipalType, binding.PrincipalID, req.ProjectID, lossTrigger, auditActorFromContext(ctx)); err != nil {
			return err
		}
		affectedUsers, err := resolveAffectedUsersForPrincipalTx(ctx, tx, binding.PrincipalType, binding.PrincipalID)
		if err != nil {
			return err
		}
		desktopLosses, err = revokeDesktopGrantsOnFinalLossTx(ctx, tx, svc.authz, req.ProjectID, affectedUsers)
		if err != nil {
			return err
		}
		if changed, syncErr := syncProjectMembersGroupPrincipalTx(ctx, tx, req.ProjectID, binding.PrincipalType, binding.PrincipalID, svc.nowFunc()); syncErr != nil {
			return syncErr
		} else if changed {
			membersGroupChanged = true
		}
		return svc.createAuditRecord(ctx, tx, &store.MutationAuditRecord{
			MutationType: "project_member_remove",
			TargetType:   "project_membership",
			TargetID:     req.ProjectID,
			BeforeSummary: marshalAuditJSON(map[string]string{
				"principalId": binding.PrincipalID,
				"role":        roleDef.Name,
			}),
		})
	})
	if txErr != nil {
		if isLastOwnerError(txErr) {
			return nil, lastOwnerDenial()
		}
		var gdErr *governanceDenialError
		if errors.As(txErr, &gdErr) {
			return nil, &gdErr.decision
		}
		if d := constraintAdminLockoutDecision(txErr); d != nil {
			return nil, d
		}
		if txErr == store.ErrNotFound {
			return nil, &MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "binding not found", HTTPStatus: 404}
		}
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: txErr.Error(), HTTPStatus: 500}
	}

	svc.notifyMembershipLoss()
	svc.notifyDesktopMemberLosses(ctx, desktopLosses)
	if membersGroupChanged {
		svc.notifyGroupMembershipChanged(binding.PrincipalType, binding.PrincipalID)
	}
	svc.notifyMemberRemoved(ctx, req.ProjectID, binding.PrincipalType, binding.PrincipalID)

	svc.logger.Info("project member removed via service",
		"project_id", req.ProjectID, "binding_id", req.BindingID,
		"role", roleDef.Name, "principal", binding.PrincipalType+":"+binding.PrincipalID,
		"actor_id", req.Actor.ID())

	return &MembershipResult{
		Binding: binding,
		OldRole: roleDef.Name,
		Op:      MembershipOpRemove,
		Removed: binding,
	}, nil
}

// RemoveVisitor revokes the visitor grant of the federated account
// visitorID on projectID: it deletes the account's project-visitor binding
// and writes the project_visitor_revoke audit record in one transaction,
// and returns the deleted binding.
//
// The caller has already admitted the actor with project.manage_visitors
// on the project (authorizeProjectVisitorManagement), so RemoveVisitor
// applies no governance matrix of its own. A visitor binding confers no
// project membership, so RemoveVisitor takes no project membership lock
// and enqueues no membership loss check.
//
// Only a project-visitor binding is removed: when visitorID has no visitor
// grant on projectID the result is store.ErrNotFound, and a binding of any
// other role, scope or principal type is refused with
// store.ErrVisitorBindingRefused. The caller publishes the conduit
// authorization change once RemoveVisitor returns, as the callers of
// RemoveMember do.
//
// Removing a binding a visitor rule created also records an exclusion of
// the visitor from that rule, by actorID, in the same transaction, so the
// rule does not create the binding again; the rule's other visitors are
// unchanged.
func (svc *ProjectMembershipService) RemoveVisitor(ctx context.Context, projectID, visitorID, actorID string) (*store.RoleBinding, error) {
	var removed *store.RoleBinding
	err := svc.store.WithTx(ctx, func(tx store.Store) error {
		u, rb, err := projectVisitorBinding(ctx, tx, projectID, visitorID)
		if err != nil {
			return err
		}
		if err := requireProjectVisitorBinding(ctx, tx, rb, projectID); err != nil {
			return err
		}
		if rb.SourceRuleID != nil {
			// The exclusion is recorded before the binding is deleted. The rule
			// read is plain and the exclusion table has no foreign key, so the
			// revoke locks no rule or project row and cannot wait in a cycle
			// with a rule change or a project deletion. A binding whose rule no
			// longer exists is still removed, with no rule to exclude them from.
			err := tx.CreateProjectVisitorExclusion(ctx, *rb.SourceRuleID, u.ID, actorID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if err := tx.DeleteRoleBinding(ctx, rb.ID); err != nil {
			return err
		}
		subject, err := federationSubjectOf(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		if err := writeVisitorAudit(ctx, tx, mutationTypeProjectVisitorRevoke, projectID,
			visitorAuditSummary(u, rb, subject), nil); err != nil {
			return err
		}
		removed = rb
		return nil
	})
	if err != nil {
		return nil, err
	}
	svc.logger.Info("project visitor removed via service",
		"project_id", projectID, "binding_id", removed.ID, "visitor_id", visitorID)
	return removed, nil
}

// requireProjectVisitorBinding returns store.ErrVisitorBindingRefused
// unless rb binds the seeded project-visitor role to a user principal at
// the scope of projectID.
func requireProjectVisitorBinding(ctx context.Context, st store.Store, rb *store.RoleBinding, projectID string) error {
	if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID ||
		rb.PrincipalType != store.RoleBindingPrincipalUser {
		return store.ErrVisitorBindingRefused
	}
	rd, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleVisitor, store.RoleScopeProject)
	if err != nil {
		return err
	}
	if !rd.System || rd.ConfersProjectMembership() || rb.RoleDefinitionID != rd.ID {
		return store.ErrVisitorBindingRefused
	}
	return nil
}

// TransferOwnership atomically transfers project ownership from one user to
// another. The new owner gets a project-owner binding; the current actor's
// owner binding is downgraded to project-member. This is one atomic operation
// with post-state owner invariant verification per CT1 D1.
func (svc *ProjectMembershipService) TransferOwnership(ctx context.Context, req MembershipRequest) (*MembershipResult, *MembershipDecision) {
	// Actor admission at the service boundary (checkMembershipActor).
	if denial := svc.checkMembershipActor(ctx, req.Actor.ID(), req.ProjectID); denial != nil {
		return nil, denial
	}

	if req.NewOwnerID == "" {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "forbidden", Reason: "newOwnerId is required", HTTPStatus: 400}
	}

	// Actor must be a direct project owner.
	if !svc.isActorDirectOwner(ctx, req.Actor.ID(), req.ProjectID) {
		return nil, &MembershipDecision{
			Allowed:    false,
			DenialCode: ErrCodeRoleAssignmentForbidden,
			Reason:     "only direct project owners can transfer ownership",
			HTTPStatus: 403,
		}
	}

	// Self-transfer is a no-op.
	if req.NewOwnerID == req.Actor.ID() {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "conflict", Reason: "cannot transfer ownership to yourself", HTTPStatus: 409}
	}

	// Verify new owner is a valid user. Only ErrNotFound is 400 not_found;
	// any other lookup error is a store fault and gives 500, as in the
	// in-transaction re-check below (D1 of ptone/scion#2769).
	newOwner, err := svc.store.GetUser(ctx, req.NewOwnerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "target user not found", HTTPStatus: 400}
		}
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: "ownership transfer failed: look up target user: " + err.Error(), HTTPStatus: 500}
	}
	if !userAccountActive(newOwner) {
		return nil, &MembershipDecision{Allowed: false, DenialCode: ErrCodePrincipalIneligible, Reason: "target user is not active", HTTPStatus: 400}
	}
	// An admin-kind test identity holds only its issuance binding: it is
	// never made a project owner. The kind is read through
	// kindForPrincipal; a read error or unrecognized kind refuses.
	if denied := svc.refuseTestAdminNewOwner(ctx, newOwner); denied != nil {
		return nil, denied
	}

	// Resolve role definitions.
	ownerRoleDef, err := svc.store.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	if err != nil {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: "cannot resolve owner role", HTTPStatus: 500}
	}
	memberRoleDef, err := svc.store.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	if err != nil {
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: "cannot resolve member role", HTTPStatus: 500}
	}

	// A user access token transfers ownership only when it may grant the
	// owner role (CanDelegate): its selectors must carry every permission
	// of project-owner, so a token never grants a role above its own
	// authority.
	if membershipCallerIsToken(ctx) {
		if svc.authz == nil {
			return nil, &MembershipDecision{Allowed: false, DenialCode: ErrCodeMembershipCredentialInsufficient, Reason: "ownership transfer by user access token requires the authorization service", HTTPStatus: 403}
		}
		delDecision := svc.authz.CanDelegate(ctx, req.Actor, GrantDescriptor{
			Type:             GrantTypeRoleBinding,
			RoleDefinitionID: ownerRoleDef.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          req.ProjectID,
			GranteeType:      store.RoleBindingPrincipalUser,
			GranteeID:        req.NewOwnerID,
		})
		if !delDecision.Allowed {
			return nil, canDelegateRefusal(ownerRoleDef, delDecision.Reason)
		}
	}

	// All transfer mutations, post-state invariant, and audit happen in one
	// transaction. If anything fails, the entire transfer is rolled back.
	// R4 O-1: re-verify actor is still a direct owner after acquiring the lock.
	var newOwnerBinding, oldActorBinding *store.RoleBinding
	var newOwnerGroupChanged, oldOwnerGroupChanged bool
	var desktopLosses []desktopMemberLoss
	txErr := svc.store.WithTx(ctx, func(tx store.Store) error {
		// R3-1: acquire project-scoped membership lock.
		if err := tx.LockProjectForMembership(ctx, req.ProjectID); err != nil {
			return fmt.Errorf("lock project: %w", err)
		}

		// R4 O-1: re-verify actor is still a direct owner under lock.
		// R5 O-1: propagate store errors as 500 instead of masking as 403.
		stillOwner, ownerErr := svc.isActorDirectOwnerFromStore(ctx, tx, req.Actor.ID(), req.ProjectID)
		if ownerErr != nil {
			return fmt.Errorf("owner lookup failed under lock: %w", ownerErr)
		}
		if !stillOwner {
			return governanceDenial(403, "actor is no longer a direct project owner (re-evaluated under lock)")
		}

		// Re-check the new owner under the lock (ptone/scion#2769): the
		// pre-check above ran outside the transaction, so a concurrent
		// suspend or delete could have landed since.
		txNewOwner, nuErr := tx.GetUser(ctx, req.NewOwnerID)
		if nuErr != nil {
			if errors.Is(nuErr, store.ErrNotFound) {
				return asGovernanceDenial(MembershipDecision{Allowed: false, DenialCode: "not_found", Reason: "target user not found", HTTPStatus: 400})
			}
			return fmt.Errorf("re-check new owner under lock: %w", nuErr)
		}
		if !userAccountActive(txNewOwner) {
			return asGovernanceDenial(MembershipDecision{Allowed: false, DenialCode: ErrCodePrincipalIneligible, Reason: "target user is not active", HTTPStatus: 400})
		}

		// Step 1: Give the new owner a project-owner binding (or replace existing).
		existingNewOwnerBindings, findErr := svc.findExistingDirectBindingsFromStore(ctx, tx, store.RoleBindingPrincipalUser, req.NewOwnerID, req.ProjectID)
		if findErr != nil {
			return fmt.Errorf("find new owner bindings: %w", findErr)
		}
		if len(existingNewOwnerBindings) > 0 {
			// Replace existing binding(s) with owner role — delete all, create one.
			var rErr error
			newOwnerBinding, rErr = svc.replaceBindingTx(ctx, tx, existingNewOwnerBindings, ownerRoleDef.ID, req.Actor.ID())
			if rErr != nil {
				return fmt.Errorf("promote new owner: %w", rErr)
			}
		} else {
			var cErr error
			newOwnerBinding, cErr = tx.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: ownerRoleDef.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      req.NewOwnerID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          req.ProjectID,
				CreatedBy:        req.Actor.ID(),
			})
			if cErr != nil {
				return fmt.Errorf("create owner binding: %w", cErr)
			}
		}

		// Step 2: Downgrade the actor's owner binding to member.
		actorBindings, findErr := svc.findExistingDirectBindingsFromStore(ctx, tx, store.RoleBindingPrincipalUser, req.Actor.ID(), req.ProjectID)
		if findErr != nil {
			return fmt.Errorf("find actor bindings: %w", findErr)
		}
		if len(actorBindings) > 0 {
			var rErr error
			oldActorBinding, rErr = svc.replaceBindingTx(ctx, tx, actorBindings, memberRoleDef.ID, req.Actor.ID())
			if rErr != nil {
				return fmt.Errorf("downgrade old owner: %w", rErr)
			}
		}

		// Step 3: Point project.OwnerID at the new owner, so the old owner no
		// longer gets access through the resource-owner relationship rule
		// (ptone/scion#2554). Use the narrow writer, not a Get plus full-row
		// UpdateProject: a full-row write can clobber a concurrent PATCH. The
		// PATCH/transfer interleaving (a transfer landing inside a PATCH's
		// read-then-write window) is pinned by
		// TestUpdateProject_ConcurrentTransferOwnershipSurvives.
		if upErr := tx.SetProjectOwnerID(ctx, req.ProjectID, req.NewOwnerID); upErr != nil {
			return fmt.Errorf("update project owner: %w", upErr)
		}

		// Post-state invariant: at least one usable owner remains
		// (ptone/scion#2769). This runs inside the transaction, so it reads
		// the post-state; a violation is 409 last_owner, not 500.
		hasUsable, uErr := projectHasUsableOwner(ctx, tx, req.ProjectID, svc.nowFunc(), "")
		if uErr != nil {
			return fmt.Errorf("post-state usable owner check: %w", uErr)
		}
		if !hasUsable {
			return &lastOwnerError{projectID: req.ProjectID}
		}

		// Re-evaluate the previous owner (ptone/scion#3433); normally a
		// no-op, since the previous owner stays a member.
		if err := enqueueMembershipLossTx(ctx, tx, req.Actor.ID(), req.ProjectID, store.MembershipLossTriggerOwnershipTransfer, auditActorFromContext(ctx)); err != nil {
			return err
		}
		transferLosses, err := revokeDesktopGrantsOnFinalLossTx(ctx, tx, svc.authz, req.ProjectID, []string{req.Actor.ID()})
		if err != nil {
			return err
		}
		desktopLosses = transferLosses

		syncNow := svc.nowFunc()
		if changed, syncErr := syncProjectMembersGroupPrincipalTx(ctx, tx, req.ProjectID, store.RoleBindingPrincipalUser, req.NewOwnerID, syncNow); syncErr != nil {
			return syncErr
		} else if changed {
			newOwnerGroupChanged = true
		}
		if changed, syncErr := syncProjectMembersGroupPrincipalTx(ctx, tx, req.ProjectID, store.RoleBindingPrincipalUser, req.Actor.ID(), syncNow); syncErr != nil {
			return syncErr
		} else if changed {
			oldOwnerGroupChanged = true
		}

		// Audit record inside the same transaction.
		return svc.createAuditRecord(ctx, tx, &store.MutationAuditRecord{
			MutationType: "project_ownership_transfer",
			TargetType:   "project_membership",
			TargetID:     req.ProjectID,
			BeforeSummary: marshalAuditJSON(map[string]string{
				"oldOwnerId": req.Actor.ID(),
			}),
			AfterSummary: marshalAuditJSON(map[string]string{
				"newOwnerId":   req.NewOwnerID,
				"oldOwnerRole": store.ProjectRoleMember,
				"newOwnerRole": store.ProjectRoleOwner,
			}),
		})
	})
	if txErr != nil {
		if isLastOwnerError(txErr) {
			return nil, lastOwnerDenial()
		}
		var gdErr *governanceDenialError
		if errors.As(txErr, &gdErr) {
			return nil, &gdErr.decision
		}
		return nil, &MembershipDecision{Allowed: false, DenialCode: "internal_error", Reason: "ownership transfer failed: " + txErr.Error(), HTTPStatus: 500}
	}

	svc.notifyMembershipLoss()
	svc.notifyDesktopMemberLosses(ctx, desktopLosses)
	if newOwnerGroupChanged {
		svc.notifyGroupMembershipChanged(store.RoleBindingPrincipalUser, req.NewOwnerID)
	}
	if oldOwnerGroupChanged {
		svc.notifyGroupMembershipChanged(store.RoleBindingPrincipalUser, req.Actor.ID())
	}

	svc.logger.Info("project ownership transferred via service",
		"project_id", req.ProjectID,
		"old_owner", req.Actor.ID(),
		"new_owner", req.NewOwnerID,
		"actor_id", req.Actor.ID())

	return &MembershipResult{
		Binding:                 newOwnerBinding,
		OldRole:                 store.ProjectRoleOwner,
		NewRole:                 store.ProjectRoleOwner,
		Op:                      MembershipOpTransfer,
		TransferOldOwnerBinding: oldActorBinding,
	}, nil
}

// ---------------------------------------------------------------------------
// Capabilities — server-derived operation/target capabilities
// ---------------------------------------------------------------------------

// MembershipCapabilities describes what actions the actor can perform on
// project membership. This replaces the C0 owner-only advisory capability.
type MembershipCapabilities struct {
	CanManageMembers bool     `json:"canManageMembers"`
	CanManageAdmins  bool     `json:"canManageAdmins"`
	CanManageOwners  bool     `json:"canManageOwners"`
	CanTransfer      bool     `json:"canTransfer"`
	Actions          []string `json:"actions"` // backward compat

	// Per-operation capabilities (ptone/scion#2964). For built-in project
	// roles (owner/admin) all three follow tier authority; for an actor with
	// no built-in project role under the hub override, each requires
	// project.manage on the project plus the system-scope role_binding.*
	// permission the server enforces for that operation:
	//   - CanAddMembers: role_binding.create
	//   - CanEditMembers: role_binding.create and role_binding.delete
	//   - CanRemoveMembers: role_binding.delete
	CanAddMembers    bool `json:"canAddMembers"`
	CanEditMembers   bool `json:"canEditMembers"`
	CanRemoveMembers bool `json:"canRemoveMembers"`

	// CanManageCustomRoles reports whether the actor may grant custom
	// project roles (ptone/scion#2529). Additive field. It is decided by
	// customRoleAuthorityFromStore (role_binding.create), the same function
	// the members PUT uses, so the UI never infers custom-role authority
	// from owner authority. For the hub-override path (no project role), it
	// also requires project.manage on the project.
	CanManageCustomRoles bool `json:"canManageCustomRoles"`

	// CanRemoveCustomRoles reports whether the actor may remove custom
	// project roles (role_binding.delete, plus project.manage on the
	// hub-override path). Additive field used by row removal so a
	// delete-only hub-override actor can remove members holding custom roles.
	CanRemoveCustomRoles bool `json:"canRemoveCustomRoles"`

	// CanLeave and LeaveBlockedReason are the caller's project leave
	// capabilities (ptone/scion#7494), set only while the
	// hub.project_self_leave experiment is on and left out otherwise.
	// CanLeave reports whether a leave would currently remove at least one
	// direct binding; LeaveBlockedReason is last_owner or group_derived
	// when a leave is refused for that reason. The dry run is the final
	// authority.
	CanLeave           *bool  `json:"canLeave,omitempty"`
	LeaveBlockedReason string `json:"leaveBlockedReason,omitempty"`
}

// ComputeCapabilities returns the membership capabilities for the given actor.
func (svc *ProjectMembershipService) ComputeCapabilities(ctx context.Context, userID, projectID string) *MembershipCapabilities {
	caps := &MembershipCapabilities{Actions: []string{}}

	effectiveRole, roleErr := svc.projectEffectiveRoleFromStore(ctx, svc.store, userID, projectID)
	if roleErr != nil {
		svc.logger.Warn("project effective role lookup failed for capabilities (fail-closed)",
			"user_id", userID, "project_id", projectID, "error", roleErr)
		return caps
	}

	// For actors with no built-in project role, every members mutation endpoint
	// and assignable-roles still require project.manage on the project (the
	// same CheckAccess(ActionManage) gate the handlers enforce).
	canManageProject := false
	if effectiveRole == "" && svc.authz != nil {
		if identity := GetIdentityFromContext(ctx); identity != nil && identity.ID() == userID {
			canManageProject = svc.authz.CheckAccess(ctx, identity, Resource{Type: "project", ID: projectID}, ActionManage).Allowed
		}
	}

	switch effectiveRole {
	case store.ProjectRoleOwner:
		isDirectOwner := svc.isActorDirectOwner(ctx, userID, projectID)
		if isDirectOwner {
			caps.CanManageMembers = true
			caps.CanManageAdmins = true
			caps.CanManageOwners = true
			caps.CanAddMembers = true
			caps.CanEditMembers = true
			caps.CanRemoveMembers = true
			caps.CanTransfer = true
			caps.Actions = []string{
				"manage_members", "manage_admins", "manage_owners", "transfer_ownership",
			}
		} else {
			// D3 guarantees groups cannot hold project-owner, so effective
			// owner without direct binding should not happen. Log a
			// fail-closed detection warning and grant admin-level caps.
			svc.logger.Warn("D3 violation detection: effective owner without direct binding",
				"user_id", userID, "project_id", projectID)
			caps.CanManageMembers = true
			caps.CanAddMembers = true
			caps.CanEditMembers = true
			caps.CanRemoveMembers = true
			caps.Actions = []string{"manage_members"}
		}
	case store.ProjectRoleAdmin:
		caps.CanManageMembers = true
		caps.CanAddMembers = true
		caps.CanEditMembers = true
		caps.CanRemoveMembers = true
		caps.Actions = []string{"manage_members"}
	case "":
		// Hub-level role_binding override (ptone/scion#2964): when the actor
		// has no built-in project role, capabilities match what the server
		// allows per operation:
		//   - project.manage on the project (CheckAccess ActionManage)
		//   - add: system-scope role_binding.create
		//   - remove: system-scope role_binding.delete
		//   - edit (built-in role change in SetMemberRoles): both create and delete
		//   - transfer: always false (TransferOwnership requires direct project owner)
		if canManageProject {
			hasCreate := svc.actorHasHubRoleBindingAuthority(ctx, userID, MembershipOpAdd)
			hasDelete := svc.actorHasHubRoleBindingAuthority(ctx, userID, MembershipOpRemove)
			caps.CanAddMembers = hasCreate
			caps.CanEditMembers = hasCreate && hasDelete
			caps.CanRemoveMembers = hasDelete
			if hasCreate || hasDelete {
				caps.CanManageMembers = true
				caps.CanManageAdmins = true
				caps.CanManageOwners = true
				caps.Actions = []string{
					"manage_members", "manage_admins", "manage_owners",
				}
			}
		}
	default:
		// Member or viewer: read-only.
	}

	// Custom-role authority is not a function of the built-in role switched
	// on above: it is a direct owner, or an actor with no project role who
	// holds project.manage plus hub role_binding.create (grant) /
	// role_binding.delete (remove). Fail closed on a lookup error.
	customCreate, err := svc.customRoleAuthorityFromStore(ctx, svc.store, userID, projectID, PermRoleBindingCreate)
	if err != nil {
		svc.logger.Warn("custom role create authority lookup failed for capabilities (fail-closed)",
			"user_id", userID, "project_id", projectID, "error", err)
	} else if customCreate.Allowed && (customCreate.Via != customRoleAuthorityViaHub || canManageProject) {
		caps.CanManageCustomRoles = true
	}

	customDelete, err := svc.customRoleAuthorityFromStore(ctx, svc.store, userID, projectID, PermRoleBindingDelete)
	if err != nil {
		svc.logger.Warn("custom role delete authority lookup failed for capabilities (fail-closed)",
			"user_id", userID, "project_id", projectID, "error", err)
	} else if customDelete.Allowed && (customDelete.Via != customRoleAuthorityViaHub || canManageProject) {
		caps.CanRemoveCustomRoles = true
	}

	return caps
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// findExistingDirectBindingsFromStore returns only the built-in membership
// bindings for the given principal in the given project. Custom project-scoped
// role bindings are excluded so that membership mutations (add/replace/transfer)
// never delete additive custom roles.
//
// Uses the provided store (which may be a transactional store).
// O-1: errors are propagated, not silently swallowed.
func (svc *ProjectMembershipService) findExistingDirectBindingsFromStore(ctx context.Context, s store.Store, principalType, principalID, projectID string) ([]*store.RoleBinding, error) {
	bindings, err := s.ListRoleBindingsForPrincipal(ctx, principalType, principalID)
	if err != nil {
		return nil, fmt.Errorf("list bindings for principal %s/%s: %w", principalType, principalID, err)
	}
	var result []*store.RoleBinding
	for _, b := range bindings {
		if b.ScopeType != store.RoleScopeProject || b.ScopeID != projectID {
			continue
		}
		// Resolve the role definition to determine whether this is a
		// built-in membership binding or a custom project-scoped role.
		// Only built-in membership bindings participate in membership
		// replacement; custom bindings must be preserved.
		rd, rdErr := s.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if rdErr != nil {
			return nil, fmt.Errorf("resolve role definition %s for binding %s: %w", b.RoleDefinitionID, b.ID, rdErr)
		}
		if store.IsBuiltInProjectMembershipRoleDef(rd) {
			result = append(result, b)
		}
	}
	return result, nil
}

// replaceBindingTx creates a new binding with the given role and deletes all
// old bindings inside the provided transactional store. All errors are
// propagated — no silent swallowing (R-6).
// O-2: uses the highest-authority binding's lifecycle metadata (NotBefore/ExpiresAt),
// not an arbitrary old[0].
func (svc *ProjectMembershipService) replaceBindingTx(ctx context.Context, tx store.Store, old []*store.RoleBinding, newRoleDefID, createdBy string) (*store.RoleBinding, error) {
	if len(old) == 0 {
		return nil, fmt.Errorf("replaceBindingTx: no bindings to replace")
	}
	// Use the highest-authority binding's metadata for the replacement.
	// Must use tx (not svc.store) to avoid SQLite deadlock inside a transaction.
	primary := svc.highestAuthorityBindingFromStore(ctx, tx, old)
	if primary == nil {
		primary = old[0]
	}
	// Carry forward the earliest continuous effective start across active,
	// membership-conferring project bindings being replaced atomically (for
	// example ownership transfer downgrading the old owner to project-member).
	var effectiveSince time.Time
	if newRD, rdErr := tx.GetRoleDefinition(ctx, newRoleDefID); rdErr == nil && newRD != nil && newRD.ConfersProjectMembership() {
		now := svc.nowFunc()
		for _, b := range old {
			if b == nil || b.ScopeType != store.RoleScopeProject || !isBindingActive(b, now) {
				continue
			}
			oldRD, oErr := tx.GetRoleDefinition(ctx, b.RoleDefinitionID)
			if oErr != nil || oldRD == nil || !oldRD.ConfersProjectMembership() {
				continue
			}
			if start := b.EffectiveStart(); !start.IsZero() && (effectiveSince.IsZero() || start.Before(effectiveSince)) {
				effectiveSince = start
			}
		}
	}

	// Delete all old bindings first to satisfy the D4 partial unique index
	// (one binding per principal per project). Must delete before creating
	// the replacement to avoid a constraint violation.
	for _, b := range old {
		if err := tx.DeleteRoleBinding(ctx, b.ID); err != nil {
			return nil, fmt.Errorf("delete old binding %s: %w", b.ID, err)
		}
	}

	created, err := tx.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: newRoleDefID,
		PrincipalType:    primary.PrincipalType,
		PrincipalID:      primary.PrincipalID,
		ScopeType:        primary.ScopeType,
		ScopeID:          primary.ScopeID,
		NotBefore:        primary.NotBefore,
		ExpiresAt:        primary.ExpiresAt,
		CreatedBy:        createdBy,
		EffectiveSince:   effectiveSince,
	})
	if err != nil {
		return nil, fmt.Errorf("create replacement: %w", err)
	}

	return created, nil
}

// highestAuthorityBindingFromStore is like highestAuthorityBinding but reads
// role definitions from the provided store (which may be a transactional
// store). This variant must be used when called from inside a WithTx
// callback to avoid SQLite deadlocks.
func (svc *ProjectMembershipService) highestAuthorityBindingFromStore(ctx context.Context, s store.Store, bindings []*store.RoleBinding) *store.RoleBinding {
	if len(bindings) <= 1 {
		if len(bindings) == 1 {
			return bindings[0]
		}
		return nil
	}
	var best *store.RoleBinding
	bestLevel := -1
	for _, b := range bindings {
		rd, err := s.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if err != nil {
			continue
		}
		level := projectRoleLevel(builtInRoleName(rd))
		if level > bestLevel {
			bestLevel = level
			best = b
		}
	}
	return best
}

// applyRolePlanTx applies one rolePlan's mutations inside an open
// SetMemberRoles transaction (ptone/scion#2529 P1, project_membership_set.go):
// every Remove is deleted, then every Create is created (D4 partial unique
// index ordering: a stale not-yet-deleted binding row must not collide with
// the new one). The new binding half of plan.BuiltInChange, if any, inherits
// NotBefore/ExpiresAt from the old binding it replaces; every other create
// uses notBefore/expiresAt as given.
//
// This is the ONLY place SetMemberRoles mutates role bindings, and it is a
// purpose-named step — not a reusable forwarder — so the authzop mutation
// catalog (catalog.go) can classify it as exactly what it is: the governed
// delete-then-create step of the membership service's "set roles for
// principal" engine (review r1 F3). By the time this is called,
// SetMemberRoles has already run the credential gate and CanDelegate
// pre-transaction, and has re-evaluated governance/custom-role authority —
// including the F1 role_binding.* structural guard and an actor-authority-
// change check (review r2 R2-2) — under the project lock inside this same
// transaction, immediately before this call. This is the same ordering
// AddMember/UpdateMemberRole/TransferOwnership use before replaceBindingTx
// above. The last-owner check runs AFTER this call, inside the same
// transaction: it is a post-state count over the full binding set (the
// Remove/Create pairs this function just applied), and a violation rolls
// back every mutation this call made, along with everything else in the
// transaction (review r2 R2-1). A dedicated OperationID (e.g.
// project.membership.set) is deferred: wiring one needs a route_metadata.go
// entry, out of scope for P1 (ptone/scion#2529).
//
// Returns the created bindings keyed by role definition ID, for the caller's
// audit rows and built-in-swap bookkeeping.
func (svc *ProjectMembershipService) applyRolePlanTx(ctx context.Context, tx store.Store, plan rolePlan, principalType, principalID, projectID, createdBy string, notBefore, expiresAt *time.Time, effectiveSince time.Time) (map[string]*store.RoleBinding, error) {
	for _, b := range plan.Remove {
		if err := tx.DeleteRoleBinding(ctx, b.ID); err != nil {
			return nil, fmt.Errorf("delete binding %s: %w", b.ID, err)
		}
	}

	created := make(map[string]*store.RoleBinding, len(plan.Create))
	for _, d := range plan.Create {
		nb := &store.RoleBinding{
			RoleDefinitionID: d.ID,
			PrincipalType:    principalType,
			PrincipalID:      principalID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        createdBy,
			NotBefore:        notBefore,
			ExpiresAt:        expiresAt,
		}
		if plan.BuiltInChange != nil && plan.BuiltInChange.New.ID == d.ID {
			nb.NotBefore = plan.BuiltInChange.Old.NotBefore
			nb.ExpiresAt = plan.BuiltInChange.Old.ExpiresAt
		}
		if !effectiveSince.IsZero() && d.ConfersProjectMembership() {
			nb.EffectiveSince = effectiveSince
		}
		cb, err := tx.CreateRoleBinding(ctx, nb)
		if err != nil {
			return nil, fmt.Errorf("create binding for role %s: %w", d.ID, err)
		}
		created[d.ID] = cb
	}
	return created, nil
}

// lastOwnerError is returned by enforceOwnerRemovalTx (and the transfer
// post-state check) when the last-owner invariant would be violated. Callers
// can type-assert to produce the appropriate denial response. The denial
// code stays last_owner.
type lastOwnerError struct {
	projectID string
}

func (e *lastOwnerError) Error() string {
	return "cannot remove or demote the last project owner — at least one usable (active, existing) owner must remain"
}

// isLastOwnerError returns true if the error is a last-owner invariant violation.
func isLastOwnerError(err error) bool {
	_, ok := err.(*lastOwnerError)
	return ok
}

// lastOwnerDenial converts a lastOwnerError into a MembershipDecision.
func lastOwnerDenial() *MembershipDecision {
	return &MembershipDecision{
		Allowed:    false,
		DenialCode: ErrCodeLastOwner,
		Reason:     "cannot remove or demote the last project owner — at least one usable (active, existing) owner must remain",
		HTTPStatus: 409,
	}
}

// constraintAdminLockoutDecision converts a constraint-admin lockout
// refusal into a MembershipDecision with the code and status the user
// suspend and delete paths return. It returns nil for any other error.
func constraintAdminLockoutDecision(err error) *MembershipDecision {
	var ge *GovernanceError
	if !errors.As(err, &ge) || ge.Code != ErrCodeConstraintAdminLockout {
		return nil
	}
	return &MembershipDecision{
		Allowed:    false,
		DenialCode: ge.Code,
		Reason:     ge.Message,
		HTTPStatus: governanceErrorStatus(ge.Code),
		Details:    ge.Details,
	}
}

// marshalAuditJSON marshals a map to JSON for audit records. Falls back to
// fmt.Sprint on error.
func marshalAuditJSON(m map[string]string) string {
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Sprint(m)
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// R-3: Migration/backfill for existing multi-role principals
// ---------------------------------------------------------------------------

// MultiRoleMigrationResult captures the outcome of the migration.
type MultiRoleMigrationResult struct {
	ProjectID    string
	PrincipalID  string
	KeptRole     string
	DeletedCount int
	// NonComparable is set when the bindings include custom/non-comparable
	// roles that cannot be deterministically ordered.
	NonComparable bool
	Error         error
}

// MigrateMultiRoleBindings scans all project-scoped bindings and consolidates
// any principal with more than one built-in membership binding per project. The
// highest-authority built-in binding is kept (using projectRoleLevel); lower
// duplicates are deleted transactionally.
//
// Custom (non-membership) project-scoped bindings are additive and are ignored
// entirely — they do not participate in deduplication or conflict analysis.
// Valid coexistence states (one built-in + N custom, or zero built-in + N
// custom) pass through without modification (D-002).
//
// Bindings whose role definition cannot be resolved (orphaned/unknown) fail
// closed: the migration returns an error result for that principal, preventing
// startup. This ensures corruption is never silently classified as custom.
//
// This is idempotent: re-running on a clean database is a no-op.
// R2-R2: paginates through all projects; no silent cap.
func (svc *ProjectMembershipService) MigrateMultiRoleBindings(ctx context.Context) ([]MultiRoleMigrationResult, error) {
	// Paginate through all projects (R2-R2: no silent 10k cap).
	const pageSize = 500
	var allProjects []store.Project
	cursor := ""
	for {
		projectResult, err := svc.store.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{
			Limit:  pageSize,
			Cursor: cursor,
		})
		if err != nil {
			return nil, fmt.Errorf("listing projects (cursor=%s): %w", cursor, err)
		}
		allProjects = append(allProjects, projectResult.Items...)
		if projectResult.NextCursor == "" || len(projectResult.Items) < pageSize {
			break
		}
		cursor = projectResult.NextCursor
	}

	svc.logger.Info("migration: scanning projects for multi-role bindings",
		"project_count", len(allProjects))

	var results []MultiRoleMigrationResult

	for _, p := range allProjects {
		bindings, err := svc.store.ListRoleBindingsForScope(ctx, store.RoleScopeProject, p.ID)
		if err != nil {
			results = append(results, MultiRoleMigrationResult{
				ProjectID: p.ID, Error: err,
			})
			continue
		}

		// Group bindings by principal key (type:id).
		type principalKey struct {
			Type string
			ID   string
		}
		grouped := make(map[principalKey][]*store.RoleBinding)
		for _, b := range bindings {
			key := principalKey{Type: b.PrincipalType, ID: b.PrincipalID}
			grouped[key] = append(grouped[key], b)
		}

		for key, pBindings := range grouped {
			if len(pBindings) <= 1 {
				continue // no duplicate
			}

			// D-002: Classify each binding as built-in membership or
			// custom/additive. Only built-in membership bindings participate
			// in deduplication; custom bindings are ignored entirely.
			type bindingRole struct {
				binding *store.RoleBinding
				role    string
				level   int
			}
			var builtIns []bindingRole
			var hasOrphan bool
			for _, b := range pBindings {
				rd, rdErr := svc.store.GetRoleDefinition(ctx, b.RoleDefinitionID)
				if rdErr != nil {
					// Cannot determine membership status for this binding.
					// Fail closed: do not silently classify orphaned/unknown
					// role definitions as custom (D-002 requirement).
					hasOrphan = true
					svc.logger.Error("migration: binding references unknown role definition",
						"project_id", p.ID, "principal", key.Type+":"+key.ID,
						"binding_id", b.ID, "role_definition_id", b.RoleDefinitionID,
						"error", rdErr)
					break
				}
				if store.IsBuiltInProjectMembershipRoleDef(rd) {
					builtIns = append(builtIns, bindingRole{
						binding: b, role: rd.Name, level: projectRoleLevel(builtInRoleName(rd)),
					})
				}
				// Custom project-scoped roles are additive: ignored by
				// membership migration (D-002).
			}

			if hasOrphan {
				results = append(results, MultiRoleMigrationResult{
					ProjectID:     p.ID,
					PrincipalID:   key.ID,
					NonComparable: true,
					Error:         fmt.Errorf("binding references unknown/orphaned role definition — cannot classify membership status (fail-closed)"),
				})
				continue
			}

			// Only deduplicate when there are multiple built-in membership
			// bindings. A single built-in coexisting with any number of
			// custom bindings is the expected steady state (D-002).
			if len(builtIns) <= 1 {
				continue
			}

			// Find the highest-authority built-in binding.
			best := builtIns[0]
			for _, br := range builtIns[1:] {
				if br.level > best.level {
					best = br
				}
			}

			// Delete all except the best, inside a transaction.
			var deleted int
			txErr := svc.store.WithTx(ctx, func(tx store.Store) error {
				for _, br := range builtIns {
					if br.binding.ID == best.binding.ID {
						continue
					}
					if err := tx.DeleteRoleBinding(ctx, br.binding.ID); err != nil {
						return fmt.Errorf("delete binding %s: %w", br.binding.ID, err)
					}
					deleted++
				}
				return nil
			})

			result := MultiRoleMigrationResult{
				ProjectID:    p.ID,
				PrincipalID:  key.ID,
				KeptRole:     best.role,
				DeletedCount: deleted,
				Error:        txErr,
			}
			results = append(results, result)

			if txErr == nil {
				svc.logger.Info("migration: consolidated multi-role bindings",
					"project_id", p.ID, "principal", key.Type+":"+key.ID,
					"kept_role", best.role, "deleted", deleted)
			} else {
				svc.logger.Error("migration: failed to consolidate",
					"project_id", p.ID, "principal", key.Type+":"+key.ID,
					"error", txErr)
			}
		}
	}

	return results, nil
}

// refuseTestAdminNewOwner refuses an ownership transfer to an admin-kind
// test identity or a federated account (403), reading the kind through kindForPrincipal (the row's
// own classification when no authorization service is wired). A read
// error or an unrecognized kind refuses too.
func (svc *ProjectMembershipService) refuseTestAdminNewOwner(ctx context.Context, newOwner *store.User) *MembershipDecision {
	var k principalKind
	var err error
	if svc.authz != nil {
		k, err = svc.authz.KindForPrincipal(ctx, newOwner.ID)
	} else {
		k, err = classifyUserKind(newOwner)
	}
	if err != nil || k.IsTestAdmin() {
		return &MembershipDecision{Allowed: false, DenialCode: "forbidden", Reason: testAdminGranteeReasonRefused, HTTPStatus: 403}
	}
	if k.IsFederated() {
		return &MembershipDecision{Allowed: false, DenialCode: "forbidden", Reason: federatedGranteeReasonRefused, HTTPStatus: 403}
	}
	return nil
}
