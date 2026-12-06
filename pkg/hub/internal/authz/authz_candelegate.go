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
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Phase 1F: CanDelegate admission gate.
//
// CanDelegate must be called on every path that creates authority. The
// current wiring:
//
//   - Role binding creation (admin): wired in handlers_roles.go:createRoleBinding.
//   - Project membership: wired in handlers_project_members.go (add/update/delete).
//   - Group membership: wired in handlers_groups.go:authorizeGroupMemberGrant
//     (addGroupMember, and createGroup when a parent group is given).
//   - Agent delegation: wired in handlers_agents_core.go:createAgentInProject.
//   - Scheduled dispatch: wired in server.go:authorizeScheduledAgentCreate.
//   - Policy routes: removed in CO1 cutover.
//   - Custom role definition create/update: wired in handlers_roles.go:createRoleDefinition.
//   - Project visitor grant and window extension: wired in
//     handlers_project_visitors.go:actorHoldsVisitorPermissions.

// GrantType identifies the kind of authority being delegated.
type GrantType string

const (
	GrantTypeRoleBinding       GrantType = "role_binding"
	GrantTypeGroupMembership   GrantType = "group_membership"
	GrantTypeAgentDelegation   GrantType = "agent_delegation"
	GrantTypeCustomRole        GrantType = "custom_role"
	GrantTypeProjectMembership GrantType = "project_membership"
)

// GrantDescriptor describes authority being created or modified.
type GrantDescriptor struct {
	// Type of grant being created.
	Type GrantType

	// For role bindings: the role definition being bound.
	RoleDefinitionID string
	RolePermissions  []string // resolved permissions if available

	// For group membership: the target group.
	GroupID string

	// For agent delegation: the role/scopes being delegated.
	AgentRole   string
	AgentScopes []principal.AgentTokenScope
	ProjectID   string // target project

	// For custom roles: the permissions being defined.
	CustomRolePermissions []string

	// Scope of the grant.
	ScopeType string // "system", "project"
	ScopeID   string

	// GranteeType and GranteeID name the principal that receives the
	// grant, when the caller knows it ("user", "group" or "agent"; the ID
	// may be a user's email on the membership paths). CanDelegate refuses
	// any grant to an admin-kind test identity (test_hub_admin,
	// test_super_admin): its authority is fixed at issuance.
	GranteeType string
	GranteeID   string
}

// CanDelegate checks whether the actor has sufficient authority to create
// the described grant. Returns a Decision indicating whether the delegation
// is permitted.
//
// The core rule: an actor can only delegate authority they themselves possess.
// Super-admin can delegate anything. Scoped admins can only delegate
// permissions they hold via their own role bindings.
func (a *AuthzService) CanDelegate(ctx context.Context, actor principal.Identity, grant GrantDescriptor) Decision {
	if actor == nil {
		return Decision{Allowed: false, Reason: "missing actor"}
	}

	// A delivery credential cannot delegate any permission. The check keys
	// on the concrete type and comes before every allow path below,
	// including the AgentRoleNone allow for an agent delegation with no
	// scopes.
	if _, ok := actor.(*HubDeliveryIdentity); ok {
		return Decision{Allowed: false, Reason: "delivery credential cannot delegate"}
	}
	// An agent delegated credential delegates nothing onward: no v1
	// operation passes delegated authority on (.design/agent-delegation.md
	// §12.3).
	if _, ok := actor.(*DelegatedAgentIdentity); ok {
		return Decision{Allowed: false, Reason: "delegated credential cannot delegate"}
	}
	// A visitor (a federated account) manages no resource, so it
	// delegates nothing.
	// Without a classifier the visitor kind cannot be read, so the check
	// fails closed instead of being skipped.
	if a == nil || a.cls == nil {
		return Decision{Allowed: false, Reason: "unrecognized principal kind"}
	}
	if a.PrincipalContext(actor).Kind == authzkernel.PrincipalKindVisitor {
		return Decision{Allowed: false, Reason: "visitor cannot delegate"}
	}

	// An admin-kind test identity holds exactly its issuance binding: no
	// actor, not even a super-admin, adds authority to it afterwards. The
	// check runs before the super-admin shortcut below, and reads the
	// grantee's kind through KindForPrincipal; a read error denies.
	if denied := a.RefuseTestAdminGrantee(ctx, grant); denied != nil {
		return *denied
	}

	// An admin-kind test identity grants no deny-classified permission
	// (test-admin policy, design §3.7: no test kind can hold or grant
	// them), through any grant path that confers roles: a role binding
	// (system or project), a custom role definition, or a group membership
	// whose group closure holds roles. The check runs before the
	// super-admin shortcut and before the actor's own permissions are
	// compared, so neither the role claim nor its bindings admit it.
	if denied := a.RefuseTestAdminDeniedGrant(ctx, actor, grant); denied != nil {
		return *denied
	}
	// Every grant an admin-kind test identity makes must expire with it
	// (admin tier A3): without the request's grant shaping it is refused.
	if denied := a.refuseTestAdminUnshapedGrant(ctx, actor, grant); denied != nil {
		return *denied
	}

	// Scoped credentials (UAT) can only delegate within their credential scope.
	if scoped, ok := actor.(*principal.ScopedUserIdentity); ok {
		if denied := a.enforceUATDelegation(ctx, scoped, grant); denied != nil {
			return *denied
		}
	}

	// Any grant descriptor that names a ProjectID must not contradict its
	// ScopeType or ScopeID.
	if reason := validateGrantProjectConsistency(grant); reason != "" {
		return Decision{Allowed: false, Reason: reason}
	}

	// Super-admin can delegate anything.
	if user, ok := actor.(principal.UserIdentity); ok && principal.IsUnscopedLocalPlatformAdmin(user) {
		return Decision{
			Allowed: true,
			Reason:  "super-admin can delegate any authority",
		}
	}

	// Route to type-specific delegation check.
	switch grant.Type {
	case GrantTypeRoleBinding:
		return a.canDelegateRoleBinding(ctx, actor, grant)
	case GrantTypeGroupMembership:
		return a.canDelegateGroupMembership(ctx, actor, grant)
	case GrantTypeAgentDelegation:
		return a.canDelegateAgent(ctx, actor, grant)
	case GrantTypeCustomRole:
		return a.canDelegateCustomRole(ctx, actor, grant)
	case GrantTypeProjectMembership:
		return a.canDelegateProjectMembership(ctx, actor, grant)
	default:
		return Decision{Allowed: false, Reason: "unknown grant type: " + string(grant.Type)}
	}
}

// RefuseTestAdminGrantee denies a grant whose grantee is an admin-kind
// test identity: a user ID whose stored kind is an admin kind
// (KindForPrincipal), or a user email in an admin kind's reserved domain.
// A kind read error or unrecognized kind denies. Other grantees, and a
// grant that names none, pass.
func (a *AuthzService) RefuseTestAdminGrantee(ctx context.Context, grant GrantDescriptor) *Decision {
	if reason := TestAdminGranteeRefusal(ctx, a.store, a.KindCache(), grant.GranteeType, grant.GranteeID); reason != "" {
		return &Decision{Allowed: false, Reason: reason}
	}
	return nil
}

// Reasons of RefuseTestAdminDeniedGrant.
const (
	testAdminDelegationReasonDenied     = "test-admin policy: a test identity with an admin role cannot grant these permissions"
	TestAdminDelegationReasonUnverified = "test-admin policy: cannot verify the actor's kind or the grant's permissions (fail-closed)"
)

// RefuseTestAdminDeniedGrant denies a grant by an admin-kind test identity
// whose permission set holds a permission the test-admin policy does not
// allow (TestAdminPermissionDenied), except:
//   - for direct grants (role binding, project membership, custom role):
//     permissions in TestAdminGrantableAtProjectScope at project scope
//     (TestAdminGrantRefuses);
//   - for group-membership grants: permissions in
//     TestAdminGroupGrantableAtProjectScope conferred by a validly
//     project-scoped role binding in the group closure
//     (TestAdminGroupGrantRefuses), where each binding's effective scope is
//     resolved from the store at decision time (never trusted from the
//     request) and any unresolvable, missing, or mismatched scope fails
//     closed.
//
// A kind or permission read error denies. Each refusal is written to the
// test admin audit sink (class delegation).
//
// Agent delegations are not checked here, and neither decide step 0c (it
// never fires on an agent principal) nor the delegation-time ceiling
// (canDelegateAgent uses the global ceiling; actorHoldsAllPermissions
// reads raw permissions) applies the cage to them. The containment of an
// agent's secret material is instead: the material precheck admits only
// when the secret's provenance root (Ancestry[0], set by the hub, not by
// the caller) is an admitted project member (material_runtime.go check 5);
// SystemAuthorityProof refuses an admin-kind root for a deny-classified
// permission such as secret.use, so system authority does not stand in for
// membership; a test admin cannot be added as a project member
// (refuseTestAdminMemberGrantee, RefuseTestAdminGrantee); and the test hub
// gate. Re-review if any secret or material path is not gated by
// provenance-root membership, if any route lets a test admin gain
// membership or secret.use, or if Ancestry[0] can be set to another user.
// (A3: clamp a test admin's agent delegation scopes to the policy
// allow-set by construction.)
func (a *AuthzService) RefuseTestAdminDeniedGrant(ctx context.Context, actor principal.Identity, grant GrantDescriptor) *Decision {
	user, ok := actor.(principal.UserIdentity)
	if !ok || principal.IsNilIdentity(user) || grant.Type == GrantTypeAgentDelegation {
		return nil
	}
	caged, err := a.PrincipalIsCagedTestAdmin(ctx, user.ID())
	if err != nil {
		return &Decision{Allowed: false, Reason: TestAdminDelegationReasonUnverified, DeniedBy: DeniedByTestAdminPolicy}
	}
	if !caged {
		return nil
	}

	var denied []string
	if grant.Type == GrantTypeGroupMembership {
		denied, err = a.testAdminDeniedGroupPermissions(ctx, grant.GroupID)
		if err != nil {
			return &Decision{Allowed: false, Reason: TestAdminDelegationReasonUnverified, DeniedBy: DeniedByTestAdminPolicy}
		}
	} else {
		perms, pErr := a.grantPermissionSet(ctx, grant)
		if pErr != nil {
			return &Decision{Allowed: false, Reason: TestAdminDelegationReasonUnverified, DeniedBy: DeniedByTestAdminPolicy}
		}
		scope, sErr := a.testAdminGrantScope(ctx, grant)
		if sErr != nil {
			return &Decision{Allowed: false, Reason: TestAdminDelegationReasonUnverified, DeniedBy: DeniedByTestAdminPolicy}
		}
		// Every permission is checked: a grant is admitted only when none of
		// its deny-classified permissions falls outside the project-scope
		// exemption.
		seen := map[string]bool{}
		for _, p := range perms {
			if TestAdminGrantRefuses(p, scope) && !seen[p] {
				seen[p] = true
				denied = append(denied, p)
			}
		}
	}
	if len(denied) == 0 {
		return nil
	}
	sort.Strings(denied)
	a.ReportTestAdminPolicyDenial(ctx, user.ID(), "delegation", string(grant.Type)+":"+strings.Join(denied, ","))
	return &Decision{Allowed: false, Reason: testAdminDelegationReasonDenied + ": " + strings.Join(denied, ", "), DeniedBy: DeniedByTestAdminPolicy}
}

// testAdminDeniedGroupPermissions resolves the group closure of groupID from
// the store at decision time and evaluates each role binding individually
// against its own effective scope (never trusting request-supplied scope
// fields). A binding's effective scope is store.RoleScopeProject only when
// both the binding and its role definition declare project scope and the
// binding names a non-empty project ScopeID; otherwise its effective scope
// is "" (fail closed). Any store error or nil binding/role definition returns
// an error so the caller fails closed.
func (a *AuthzService) testAdminDeniedGroupPermissions(ctx context.Context, groupID string) ([]string, error) {
	if groupID == "" {
		return nil, nil
	}
	if a.store == nil {
		return nil, errors.New("group delegation check: no store")
	}
	principals := []store.PrincipalRef{{Type: store.RoleBindingPrincipalGroup, ID: groupID}}
	parents, err := a.store.GetParentGroups(ctx, groupID)
	if err != nil {
		return nil, err
	}
	for _, id := range parents {
		principals = append(principals, store.PrincipalRef{Type: store.RoleBindingPrincipalGroup, ID: id})
	}
	bindings, err := a.store.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return nil, err
	}
	var denied []string
	seen := map[string]bool{}
	rdCache := map[string]*store.RoleDefinition{}
	for _, b := range bindings {
		if b == nil {
			return nil, errors.New("group delegation check: nil role binding")
		}
		rd, ok := rdCache[b.RoleDefinitionID]
		if !ok {
			var rdErr error
			rd, rdErr = a.store.GetRoleDefinition(ctx, b.RoleDefinitionID)
			if rdErr != nil {
				return nil, rdErr
			}
			if rd == nil {
				return nil, errors.New("group delegation check: role definition not found")
			}
			rdCache[b.RoleDefinitionID] = rd
		}
		bindingScope := ""
		if b.ScopeType == store.RoleScopeProject && rd.ScopeType == store.RoleScopeProject && b.ScopeID != "" {
			bindingScope = store.RoleScopeProject
		}
		for _, p := range rd.Permissions {
			if TestAdminGroupGrantRefuses(p, bindingScope) && !seen[p] {
				seen[p] = true
				denied = append(denied, p)
			}
		}
	}
	return denied, nil
}

// testAdminGrantScope returns the scope a grant binds at, for the
// project-scope exemption of the test-admin delegation check: the grant's
// ScopeType, except that a role binding or project membership naming a
// role definition binds at that role's scope, and a scope the two disagree
// on is no scope (""), which the exemption never matches. A custom role
// definition binds at its declared ScopeType; a group membership carries
// none.
func (a *AuthzService) testAdminGrantScope(ctx context.Context, grant GrantDescriptor) (string, error) {
	switch grant.Type {
	case GrantTypeRoleBinding, GrantTypeProjectMembership:
		if grant.RoleDefinitionID == "" {
			return grant.ScopeType, nil
		}
		rd, err := a.store.GetRoleDefinition(ctx, grant.RoleDefinitionID)
		if err != nil {
			return "", err
		}
		if rd.ScopeType != grant.ScopeType {
			return "", nil
		}
		return rd.ScopeType, nil
	case GrantTypeCustomRole:
		return grant.ScopeType, nil
	}
	return "", nil
}

// grantPermissionSet resolves the permissions a direct grant confers, for
// the test-admin delegation check (group-membership grants are evaluated
// per-binding in testAdminDeniedGroupPermissions).
func (a *AuthzService) grantPermissionSet(ctx context.Context, grant GrantDescriptor) ([]string, error) {
	switch grant.Type {
	case GrantTypeCustomRole:
		return grant.CustomRolePermissions, nil
	case GrantTypeRoleBinding, GrantTypeProjectMembership:
		perms := append([]string(nil), grant.RolePermissions...)
		if grant.RoleDefinitionID != "" {
			rd, err := a.store.GetRoleDefinition(ctx, grant.RoleDefinitionID)
			if err != nil {
				return nil, err
			}
			perms = append(perms, rd.Permissions...)
		}
		return perms, nil
	}
	return nil, nil
}

// Reasons of TestAdminGranteeRefusal.
const (
	TestAdminGranteeReasonRefused    = "an admin-kind test identity cannot receive grants"
	TestAdminGranteeReasonUnverified = "cannot verify the grantee's kind"
	FederatedGranteeReasonRefused    = "a federated account cannot receive grants through this path"
)

// TestAdminGranteeRefusal is the one admin-kind grantee check behind
// CanDelegate (RefuseTestAdminGrantee) and the project member PUT
// (refuseTestAdminMemberGrantee). It returns a non-empty reason when the
// grantee is an admin-kind test identity: a user email in an admin kind's
// reserved domain, or a user ID whose stored kind
// (KindForPrincipalVia through users, with cache when non-nil) is an admin
// kind. It refuses a federated account the same way: a user ID whose
// stored kind is federated, or an address of the federated synthetic shape
// (the visitor grant path, not this one, gives such an account access). It
// fails closed: a kind read error or an unrecognized kind refuses.
// Non-user grantees and an empty ID pass.
func TestAdminGranteeRefusal(ctx context.Context, users store.UserStore, cache *TestFixtureClampCache, principalType, principalID string) string {
	if principalType != store.RoleBindingPrincipalUser || principalID == "" {
		return ""
	}
	if reason := GranteeAddressRefusal(principalID); reason != "" {
		return reason
	}
	if users == nil {
		return TestAdminGranteeReasonUnverified
	}
	k, err := KindForPrincipalVia(ctx, users, cache, principalID)
	if err != nil {
		return TestAdminGranteeReasonUnverified
	}
	if k.IsTestAdmin() {
		return TestAdminGranteeReasonRefused
	}
	if k.IsFederated() {
		return FederatedGranteeReasonRefused
	}
	return ""
}

// GranteeAddressRefusal is the address-shaped half of
// TestAdminGranteeRefusal: it returns a non-empty reason when address is in
// an admin kind's reserved test-identity domain or has the federated
// synthetic shape. It reads nothing. The batch invite address check
// (inviteBatchAddressRefusal) calls it too, so an address the grantee
// check would refuse is reported invalid before any membership step; the
// two cannot drift apart.
func GranteeAddressRefusal(address string) string {
	if store.IsTestAdminKind(store.TestIdentityEmailKind(address)) {
		return TestAdminGranteeReasonRefused
	}
	if store.IsFederatedSyntheticEmail(address) {
		return FederatedGranteeReasonRefused
	}
	return ""
}

// KindForPrincipal reads a user principal's stored kind through the
// service's store and clamp cache (KindForPrincipalVia).
func (a *AuthzService) KindForPrincipal(ctx context.Context, userID string) (PrincipalKind, error) {
	if a.store == nil {
		return PrincipalKind{}, errors.New("kind lookup: no store")
	}
	return KindForPrincipalVia(ctx, a.store, a.KindCache(), userID)
}

// KindCache returns the clamp's per-user kind cache of the service's store,
// or nil (uncached reads) when the store is not the clamped store.
func (a *AuthzService) KindCache() *TestFixtureClampCache {
	if a == nil {
		return nil
	}
	if c, ok := a.store.(*TestFixtureGrantClamp); ok {
		return c.cache
	}
	return nil
}

// enforceUATDelegation checks that a scoped UAT credential only delegates
// within its token boundary. It is the boundary half of CanDelegate for a
// UAT; the permission half is the ceiling intersection in
// actorHoldsAllPermissions, which every type-specific check applies.
//
//   - A group membership grant with no scope type and no ProjectID is not
//     confined here. canDelegateGroupMembership refuses system-scoped group
//     authority to every scoped credential, and checks project-scoped group
//     authority against the token's own authority in each project.
//   - A grant with no scope type that names a ProjectID, or is not a group
//     membership grant, is denied.
//   - A system-scoped grant is denied for every UAT, of either boundary
//     kind.
//   - A grant with any other non-project scope type is denied.
//   - A project-scoped custom role definition with no ScopeID and no
//     ProjectID names no project: the definition can be bound in every
//     project. Under a hub boundary it passes here, and canDelegateCustomRole
//     judges its permissions on the holder's system-scope authority within
//     the token ceiling (actorHoldsAllPermissions with no scope ID). Under a
//     project boundary it is denied.
//   - Any other project-scoped grant must name its project, and the token
//     boundary must allow that project (BoundaryAllows): a project boundary
//     allows only its own project, a hub boundary allows any project.
//   - Every project-scoped grant must agree between ProjectID and ScopeID
//     (validateProjectGrantScope): agent delegation and project membership
//     require ProjectID == ScopeID because their authority checks run on
//     ProjectID while the boundary check runs on ScopeID; other grant types
//     reject any non-empty ProjectID that differs from ScopeID.
//   - Under a hub boundary the holder must also currently have access to
//     that project (ProjectTargetAdmission), for the permission of the
//     operation that creates the grant, on that project. The boundary
//     alone never admits a project.
func (a *AuthzService) enforceUATDelegation(ctx context.Context, scoped *principal.ScopedUserIdentity, grant GrantDescriptor) *Decision {
	deny := func(reason string) *Decision {
		return &Decision{Allowed: false, Reason: reason}
	}
	if scoped == nil {
		return deny("scoped credential is missing")
	}

	switch grant.ScopeType {
	case "":
		if grant.ProjectID != "" {
			return deny("scoped credential cannot delegate a project grant without project scope")
		}
		if grant.Type != GrantTypeGroupMembership {
			return deny("scoped credential cannot delegate a grant without a scope type")
		}
		return nil
	case store.RoleScopeSystem:
		return deny("scoped credential cannot create system-scoped grants")
	case store.RoleScopeProject:
	default:
		return deny("scoped credential cannot delegate a grant with an unknown scope type")
	}

	if grant.ScopeID == "" {
		if grant.Type == GrantTypeCustomRole && scoped.Boundary().Kind == principal.BoundaryKindHub && grant.ProjectID == "" {
			return nil
		}
		return deny("scoped credential cannot delegate a project grant that names no project")
	}
	if reason := validateProjectGrantScope(grant); reason != "" {
		return deny(reason)
	}
	boundary := scoped.Boundary()
	if !BoundaryAllows(boundary, TargetScope{Kind: TargetScopeProject, ProjectID: grant.ScopeID}) {
		return deny("scoped credential cannot delegate outside its project")
	}
	if boundary.Kind != principal.BoundaryKindHub {
		return nil
	}

	permissionID, target, ok := uatDelegationAdmissionTarget(grant)
	if !ok {
		return deny("scoped credential cannot delegate this grant type into a project")
	}
	admission, err := a.ProjectTargetAdmission(ctx, a.PrincipalContext(scoped), grant.ScopeID, permissionID, target, nil)
	if err != nil || !admission.Admitted {
		return deny("scoped credential requires current access to the grant's project")
	}
	return nil
}

// validateProjectGrantScope checks that a project-scoped grant with a
// non-empty ScopeID does not name a different ProjectID. Grant types whose
// type-specific checks evaluate authority on ProjectID (agent delegation and
// project membership) always require ProjectID == ScopeID; other grant types
// reject any non-empty ProjectID that differs from ScopeID.
func validateProjectGrantScope(grant GrantDescriptor) string {
	switch grant.Type {
	case GrantTypeAgentDelegation, GrantTypeProjectMembership:
		if grant.ProjectID != grant.ScopeID {
			return "scoped credential cannot delegate a project grant that names two projects"
		}
	default:
		if grant.ProjectID != "" && grant.ProjectID != grant.ScopeID {
			return "scoped credential cannot delegate a project grant that names two projects"
		}
	}
	return ""
}

// validateGrantProjectConsistency rejects a grant descriptor that carries a
// ProjectID alongside a non-project ScopeType or a disagreeing ScopeID. It
// leaves descriptors with empty ScopeType and ScopeID to the UAT gate and
// type-specific checks.
func validateGrantProjectConsistency(grant GrantDescriptor) string {
	if grant.ProjectID == "" {
		return ""
	}
	if grant.ScopeType != "" && grant.ScopeType != store.RoleScopeProject {
		return "project-scoped grant requires scope type project"
	}
	if grant.ScopeID != "" && grant.ProjectID != grant.ScopeID {
		return "project-scoped grant names two projects"
	}
	if grant.ScopeType == store.RoleScopeProject && grant.ScopeID == "" {
		return "project-scoped grant requires a scope ID matching project ID"
	}
	return ""
}

// uatDelegationAdmissionTarget names the permission and the project target
// on which a hub-boundary UAT's project access is checked before it may
// create grant. The permission is the one the operation creating the grant
// enforces:
//
//   - an agent delegation is created by agent creation, which enforces
//     agent.create on an agent in the project;
//   - a project membership, or a project role binding for a built-in
//     project role, is created by the project membership routes, which
//     enforce project.manage on the project;
//   - a project role binding for a custom role is admitted on
//     project.manage on the project as its project-level access check. Its
//     route additionally enforces role_binding.create at hub level.
//
// Any other grant type has no project admission target, and ok is false.
// A grant whose ScopeType is not project, whose ScopeID is empty, or that
// fails validateProjectGrantScope returns ok == false; enforceUATDelegation
// denies those cases before it gets here.
func uatDelegationAdmissionTarget(grant GrantDescriptor) (permissionID string, target authzkernel.Resource, ok bool) {
	if grant.ScopeType != store.RoleScopeProject || grant.ScopeID == "" {
		return "", authzkernel.Resource{}, false
	}
	if validateProjectGrantScope(grant) != "" {
		return "", authzkernel.Resource{}, false
	}
	switch grant.Type {
	case GrantTypeAgentDelegation:
		return "agent.create", authzkernel.Resource{Type: "agent", ParentType: "project", ParentID: grant.ScopeID}, true
	case GrantTypeRoleBinding, GrantTypeProjectMembership:
		return "project.manage", authzkernel.Resource{Type: "project", ID: grant.ScopeID}, true
	default:
		return "", authzkernel.Resource{}, false
	}
}

// canDelegateRoleBinding checks whether the actor holds all permissions that
// would be granted by binding the target role definition.
func (a *AuthzService) canDelegateRoleBinding(ctx context.Context, actor principal.Identity, grant GrantDescriptor) Decision {
	// Resolve the target role's permissions.
	targetPerms := grant.RolePermissions
	if len(targetPerms) == 0 && grant.RoleDefinitionID != "" {
		rd, err := a.store.GetRoleDefinition(ctx, grant.RoleDefinitionID)
		if err != nil {
			return Decision{Allowed: false, Reason: "cannot resolve target role definition"}
		}
		targetPerms = rd.Permissions
	}
	if len(targetPerms) == 0 {
		// Empty permission set — nothing to delegate.
		return Decision{Allowed: true, Reason: "empty permission set"}
	}

	return a.actorHoldsAllPermissions(ctx, actor, targetPerms, grant.ScopeType, grant.ScopeID)
}

// canDelegateGroupMembership checks whether the actor can add a member to
// a group.
//
// A member of a group holds the authority of every role binding on the
// group's closure: the group itself and every group that transitively
// contains it. When the member is itself a group, every principal in that
// member's subtree gains the same closure authority, so one check on the
// target group's closure covers the whole subtree.
//
// For a session, group membership is governed by group roles (RS1 D3):
//   - project-scoped bindings on the closure are not checked here; project
//     delegation is governed where a project role is assigned to a group
//     (ProjectMembershipService);
//   - for system-scoped bindings on the closure, the actor must hold every
//     permission they carry.
//
// For a user access token, membership never carries authority beyond the
// caller's:
//   - a system-scoped binding on the closure refuses the token;
//   - a binding of any scope other than system or project refuses it;
//   - for each project with a project-scoped binding on the closure, the
//     token boundary must allow that project, and the token must hold, in
//     that project, every permission those bindings carry: the holder's
//     live role bindings intersected with the token ceiling
//     (canDelegateGroupMembershipForToken).
func (a *AuthzService) canDelegateGroupMembership(ctx context.Context, actor principal.Identity, grant GrantDescriptor) Decision {
	groupID := grant.GroupID
	if groupID == "" {
		return Decision{Allowed: true, Reason: "no group specified"}
	}

	// Build the principal closure of the target group: the group itself plus
	// all ancestor groups that transitively contain it.
	groupPrincipals := []store.PrincipalRef{
		{Type: store.RoleBindingPrincipalGroup, ID: groupID},
	}

	parentGroups, err := a.store.GetParentGroups(ctx, groupID)
	if err != nil {
		a.logger.Warn("failed to resolve parent groups for delegation check",
			"group_id", groupID, "error", err)
		return Decision{Allowed: false, Reason: "cannot resolve parent group closure"}
	}
	for _, pgID := range parentGroups {
		groupPrincipals = append(groupPrincipals, store.PrincipalRef{
			Type: store.RoleBindingPrincipalGroup,
			ID:   pgID,
		})
	}

	// Fetch ALL role bindings for the group closure in one batched query.
	bindings, err := a.store.ListRoleBindingsForPrincipals(ctx, groupPrincipals, nil, nil)
	if err != nil {
		a.logger.Warn("failed to list role bindings for group closure",
			"group_id", groupID, "error", err)
		return Decision{Allowed: false, Reason: "cannot resolve group role bindings"}
	}

	// If the group (and its ancestors) have no role bindings, no authority
	// is being delegated through this membership addition.
	if len(bindings) == 0 {
		return Decision{Allowed: true, Reason: "group has no role bindings; no authority delegation required"}
	}

	// RS1 D3: for a session, only system-scoped bindings are checked.
	// Project-level delegation is governed at role assignment time
	// (ProjectMembershipService). A token also has its project-scoped
	// bindings checked below.
	var systemBindings []*store.RoleBinding
	for _, b := range bindings {
		if b.ScopeType == store.RoleScopeSystem {
			systemBindings = append(systemBindings, b)
		}
	}

	// A user access token never delegates system-scoped group authority,
	// and must itself hold the project authority the closure carries.
	if scoped, ok := actor.(*principal.ScopedUserIdentity); ok && scoped != nil {
		if len(systemBindings) > 0 {
			return Decision{
				Allowed: false,
				Reason:  "scoped credential cannot delegate system-scoped group authority",
			}
		}
		return a.canDelegateGroupMembershipForToken(ctx, scoped, bindings)
	}

	// If no system-scoped bindings, group membership is purely group-governed
	// per D3. Allow the delegation.
	if len(systemBindings) == 0 {
		return Decision{Allowed: true, Reason: "RS1 D3: group membership governed by group roles; no system-scoped authority to delegate"}
	}

	// For system-scoped bindings, verify the actor holds each permission.
	type scopeKey struct {
		scopeType string
		scopeID   string
	}
	permsByScope := make(map[scopeKey]map[string]struct{})
	rdCache := make(map[string]*store.RoleDefinition)

	for _, b := range systemBindings {
		rd, ok := rdCache[b.RoleDefinitionID]
		if !ok {
			var rdErr error
			rd, rdErr = a.store.GetRoleDefinition(ctx, b.RoleDefinitionID)
			if rdErr != nil {
				a.logger.Warn("failed to resolve role definition for group binding",
					"binding_id", b.ID, "role_definition_id", b.RoleDefinitionID, "error", rdErr)
				return Decision{Allowed: false, Reason: "cannot resolve role definition for group binding"}
			}
			if rd == nil {
				a.logger.Warn("role definition not found for group binding",
					"binding_id", b.ID, "role_definition_id", b.RoleDefinitionID)
				return Decision{Allowed: false, Reason: "role definition not found for group binding"}
			}
			rdCache[b.RoleDefinitionID] = rd
		}
		sk := scopeKey{scopeType: b.ScopeType, scopeID: b.ScopeID}
		if permsByScope[sk] == nil {
			permsByScope[sk] = make(map[string]struct{})
		}
		for _, perm := range rd.Permissions {
			permsByScope[sk][perm] = struct{}{}
		}
	}

	for sk, perms := range permsByScope {
		permList := make([]string, 0, len(perms))
		for p := range perms {
			permList = append(permList, p)
		}
		decision := a.actorHoldsAllPermissions(ctx, actor, permList, sk.scopeType, sk.scopeID)
		if !decision.Allowed {
			return Decision{
				Allowed: false,
				Reason:  "actor cannot delegate inherited system-scoped group authority: " + decision.Reason,
			}
		}
	}

	return Decision{Allowed: true, Reason: "actor holds all system-scoped permissions inherited through group membership"}
}

// canDelegateGroupMembershipForToken is the token half of
// canDelegateGroupMembership, for a closure with no system-scoped binding.
// Every binding must be project-scoped and name its project. For each such
// project, the token boundary must allow the project, and the token must
// hold every permission the project's closure bindings carry in that
// project (actorHoldsAllPermissions: the holder's live role bindings, plus
// its system-scoped ones, intersected with the token ceiling). Any read
// error refuses.
func (a *AuthzService) canDelegateGroupMembershipForToken(ctx context.Context, scoped *principal.ScopedUserIdentity, bindings []*store.RoleBinding) Decision {
	permsByProject := make(map[string]map[string]struct{})
	rdCache := make(map[string]*store.RoleDefinition)
	for _, b := range bindings {
		if b.ScopeType != store.RoleScopeProject {
			return Decision{Allowed: false, Reason: "scoped credential cannot delegate group authority of scope " + b.ScopeType}
		}
		if b.ScopeID == "" {
			return Decision{Allowed: false, Reason: "scoped credential cannot delegate a project group binding that names no project"}
		}
		rd, ok := rdCache[b.RoleDefinitionID]
		if !ok {
			var err error
			rd, err = a.store.GetRoleDefinition(ctx, b.RoleDefinitionID)
			if err != nil || rd == nil {
				return Decision{Allowed: false, Reason: "cannot resolve role definition for group binding"}
			}
			rdCache[b.RoleDefinitionID] = rd
		}
		if permsByProject[b.ScopeID] == nil {
			permsByProject[b.ScopeID] = make(map[string]struct{})
		}
		for _, perm := range rd.Permissions {
			permsByProject[b.ScopeID][perm] = struct{}{}
		}
	}
	if len(permsByProject) == 0 {
		return Decision{Allowed: true, Reason: "group closure carries no role binding"}
	}

	projects := make([]string, 0, len(permsByProject))
	for p := range permsByProject {
		projects = append(projects, p)
	}
	sort.Strings(projects)
	boundary := scoped.Boundary()
	for _, projectID := range projects {
		if !BoundaryAllows(boundary, TargetScope{Kind: TargetScopeProject, ProjectID: projectID}) {
			return Decision{Allowed: false, Reason: "scoped credential cannot delegate group authority outside its boundary"}
		}
		perms := make([]string, 0, len(permsByProject[projectID]))
		for p := range permsByProject[projectID] {
			perms = append(perms, p)
		}
		sort.Strings(perms)
		decision := a.actorHoldsAllPermissions(ctx, scoped, perms, store.RoleScopeProject, projectID)
		if !decision.Allowed {
			return Decision{Allowed: false, Reason: "scoped credential cannot delegate project-scoped group authority it does not hold: " + decision.Reason}
		}
	}
	return Decision{Allowed: true, Reason: "scoped credential holds every project permission carried by the group closure"}
}

// canDelegateAgent checks whether the actor holds all scopes/permissions
// that the new agent would receive.
func (a *AuthzService) canDelegateAgent(ctx context.Context, actor principal.Identity, grant GrantDescriptor) Decision {
	// For agent callers: check scope-by-scope.
	if agentActor, ok := actor.(principal.AgentIdentity); ok {
		return a.CanAgentDelegateToAgent(agentActor, grant)
	}

	// For user callers: verify the user has agent-create authority in the
	// target project. Agent creation already caps the effective role to the
	// project maximum (and, for agent callers, the parent agent's role).
	// CanDelegate adds the check that the user has at least the base
	// create-agent permission. For role-level escalation prevention between
	// users, the system relies on the role ceiling logic rather than
	// individual permission matching, because user permissions come from
	// both role bindings AND policies, and the policy-granted permissions
	// (e.g., project member create-agents policy) are the primary source of
	// agent creation authority for most users.
	agentRole := agentrole.AgentRole(grant.AgentRole)
	if agentRole == agentrole.AgentRoleNone || agentRole == "" {
		return Decision{Allowed: true, Reason: "agent role has no permissions to delegate"}
	}

	// Check the user can create agents (has agent.create permission).
	createPerms := []string{"agent.create"}
	decision := a.actorHoldsAllPermissions(ctx, actor, createPerms, store.RoleScopeProject, grant.ProjectID)
	if !decision.Allowed {
		return decision
	}

	// For additional agent scopes beyond the standard role, verify the user
	// holds those permissions too.
	if len(grant.AgentScopes) > 0 {
		extraPerms := scopesToPermissionIDs(grant.AgentScopes)
		if len(extraPerms) > 0 {
			return a.actorHoldsAllPermissions(ctx, actor, extraPerms, store.RoleScopeProject, grant.ProjectID)
		}
	}

	return Decision{Allowed: true, Reason: "user has agent-create authority; role ceiling governs effective role"}
}

// CanAgentDelegateToAgent checks that an agent creating a sub-agent holds
// at least the scopes being delegated.
//
// Compares against effectiveAgentScopes(agentActor), not agentActor.Scopes()
// directly, so a verified legacy token (isLegacyPreSplitAgentJWT,
// ptone/scion#2339) is judged by the same effective scopes the synthetic
// grant and the credential-scope restriction use, rather than its literal,
// pre-split scope list.
func (a *AuthzService) CanAgentDelegateToAgent(agentActor principal.AgentIdentity, grant GrantDescriptor) Decision {
	// Resolve the requested role to scopes.
	// A role's CeilingOptionalRoleScopes are not required of the actor: the
	// child's ceiling is derived from the parent's ceiling-filtered role
	// coverage (agentSourceEffectCeiling), so the mint filter leaves such a
	// scope out of the child's tokens whenever the parent's chain does not
	// allow it. Scopes requested explicitly (grant.AgentScopes) are always
	// required.
	requestedRole := agentrole.AgentRole(grant.AgentRole)
	var requestedScopes []principal.AgentTokenScope
	for _, s := range agentrole.ScopesForRole(requestedRole) {
		if !CeilingOptionalRoleScopes[s] {
			requestedScopes = append(requestedScopes, s)
		}
	}
	requestedScopes = append(requestedScopes, grant.AgentScopes...)

	actorScopes := a.effectiveAgentScopes(agentActor)
	actorScopeSet := make(map[principal.AgentTokenScope]bool, len(actorScopes))
	for _, s := range actorScopes {
		actorScopeSet[s] = true
	}

	for _, s := range requestedScopes {
		if !actorScopeSet[s] {
			return Decision{
				Allowed: false,
				Reason:  "agent lacks scope for delegation: " + string(s),
			}
		}
	}

	return Decision{Allowed: true, Reason: "agent holds all delegated scopes"}
}

// canDelegateCustomRole checks whether the actor holds all permissions
// defined in the custom role. A project-scoped definition carries no scope
// ID, so actorHoldsAllPermissions resolves only the actor's system-scope
// bindings for it: the definition can be bound in every project. A token's
// ceiling is intersected there as for every other grant.
func (a *AuthzService) canDelegateCustomRole(ctx context.Context, actor principal.Identity, grant GrantDescriptor) Decision {
	if len(grant.CustomRolePermissions) == 0 {
		return Decision{Allowed: true, Reason: "custom role has no permissions"}
	}
	return a.actorHoldsAllPermissions(ctx, actor, grant.CustomRolePermissions, grant.ScopeType, grant.ScopeID)
}

// canDelegateProjectMembership checks whether the actor can manage members in
// a project. RS1: relaxed from C0 owner-only to the CT1 D5 governance matrix.
// Both project-owner and project-admin (direct or group-derived) may manage
// membership. Target-role governance is enforced by ProjectMembershipService,
// not here — this gate only checks base membership management authority.
func (a *AuthzService) canDelegateProjectMembership(ctx context.Context, actor principal.Identity, grant GrantDescriptor) Decision {
	if grant.ProjectID == "" {
		return Decision{Allowed: false, Reason: "project membership requires a project ID"}
	}
	userID := actor.ID()
	if a.IsProjectOwner(ctx, userID, grant.ProjectID) {
		return Decision{Allowed: true, Reason: "project owner can manage membership"}
	}
	if a.IsProjectOwnerOrAdmin(ctx, userID, grant.ProjectID) {
		return Decision{Allowed: true, Reason: "project admin can manage membership (RS1 governance matrix)"}
	}
	return Decision{Allowed: false, Reason: "only project owners and admins can manage project membership"}
}

// actorHoldsAllPermissions resolves the actor's effective permissions in the
// given scope and checks that every permission in targetPerms is held.
// Permissions come from role bindings. Credential caveats (UAT project scope,
// agent JWT scopes) are intersected with the resolved permissions so that
// delegation checks enforce the same restrictions as normal CheckAccess.
func (a *AuthzService) actorHoldsAllPermissions(ctx context.Context, actor principal.Identity, targetPerms []string, scopeType, scopeID string) Decision {
	actorPerms, err := a.GetEffectivePermissions(ctx, actor.Type(), actor.ID(), scopeType, scopeID)
	if err != nil {
		a.logger.Warn("failed to resolve actor permissions for delegation check",
			"actor_id", actor.ID(), "error", err)
		return Decision{Allowed: false, Reason: "failed to resolve actor permissions"}
	}

	// Also include system-scoped permissions (they apply everywhere).
	if scopeType == store.RoleScopeProject {
		systemPerms, err := a.GetEffectivePermissions(ctx, actor.Type(), actor.ID(), store.RoleScopeSystem, "")
		if err == nil {
			actorPerms = append(actorPerms, systemPerms...)
		}
	}

	// R4 gap (b): Intersect resolved permissions with credential caveats.
	// This mirrors the restrictions built in CheckAccess (steps 7a/7b) so
	// that delegation checks honour the same credential scope boundaries.
	actorPerms = a.IntersectCredentialCaveats(actor, actorPerms)

	actorPermSet := make(map[string]bool, len(actorPerms))
	for _, p := range actorPerms {
		actorPermSet[p] = true
	}

	for _, perm := range targetPerms {
		if !actorPermSet[perm] {
			return Decision{
				Allowed: false,
				Reason:  "actor lacks permission for delegation: " + perm,
			}
		}
	}

	return Decision{Allowed: true, Reason: "actor holds all required permissions"}
}

// IntersectCredentialCaveats filters a permission set through the credential
// restrictions carried by the actor's identity. If the actor has no credential
// caveats (full session), the permissions are returned unchanged.
func (a *AuthzService) IntersectCredentialCaveats(actor principal.Identity, perms []string) []string {
	var restriction *authzkernel.Restriction

	switch v := actor.(type) {
	case *DelegatedAgentIdentity:
		// Nothing is delegable onward from an agent delegated credential.
		return []string{}
	case *principal.ScopedUserIdentity:
		if v != nil {
			// Always apply the ceiling restriction, even when it has no
			// permission IDs at all: an empty or malformed ceiling denies
			// delegation of every permission rather than lifting the
			// restriction. CanDelegate applies the same ceiling as Decide;
			// no scope implies another.
			r := CeilingRestriction(v.Ceiling())
			restriction = &r
		}
	case principal.AgentIdentity:
		// Zero Resource: CanDelegate reasons about a target-agnostic
		// permission set, never one resource instance, so the
		// gcp_service_account.use per-SA match (agentScopeRestriction's one
		// resource-aware exception) can never engage here, so
		// gcp_service_account.use is always filtered out of an agent's
		// delegable set.
		r := a.agentScopeRestriction(v, authzkernel.Resource{})
		restriction = &r
	}

	if restriction == nil || restriction.Check == nil {
		return perms
	}

	filtered := make([]string, 0, len(perms))
	for _, p := range perms {
		if restriction.Check(p) {
			filtered = append(filtered, p)
		}
	}
	return filtered
}

// scopesToPermissionIDs maps agent token scopes to permission IDs using
// the permissions registry.
func scopesToPermissionIDs(scopes []principal.AgentTokenScope) []string {
	scopeSet := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		scopeSet[string(s)] = true
	}

	seen := make(map[string]bool)
	var ids []string
	for _, p := range permissions.Registry {
		for _, s := range p.AgentScopes {
			if scopeSet[s] && !seen[p.ID] {
				seen[p.ID] = true
				ids = append(ids, p.ID)
			}
		}
	}
	return ids
}
