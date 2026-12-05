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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// authzPermissionSource adapts *AuthzService and hub-level policy helpers to
// accessconstraint.PermissionSource. It is a live view over *AuthzService
// (never snapshotting fields at construction).
type authzPermissionSource struct {
	authz *AuthzService
}

var _ PermissionSource = authzPermissionSource{}

func newAccessConstraintPermissionSource(authz *AuthzService) PermissionSource {
	return authzPermissionSource{authz: authz}
}

func (d authzPermissionSource) GetEffectivePermissions(ctx context.Context, principalType, principalID, scopeType, scopeID string) ([]string, error) {
	return d.authz.GetEffectivePermissions(ctx, principalType, principalID, scopeType, scopeID)
}

func (d authzPermissionSource) IntersectCredentialCaveats(actor Identity, perms []string) []string {
	return d.authz.IntersectCredentialCaveats(actor, perms)
}

func (d authzPermissionSource) LoadAllAccessConstraints(ctx context.Context) ([]*store.AccessConstraint, error) {
	return d.authz.LoadAllAccessConstraints(ctx)
}

func (d authzPermissionSource) ClampTestIdentityBindings(ctx context.Context, st store.Store, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return hubClampTestIdentityBindings(ctx, st, d.authz, principals, bindings)
}

func (d authzPermissionSource) RejectInvitedHubRoleBinding(ctx context.Context, st store.Store, rb *store.RoleBinding) error {
	return rejectInvitedHubRoleBinding(ctx, st, rb)
}

func (d authzPermissionSource) AuditCredential(ctx context.Context) (*auditevent.CredentialRef, error) {
	return accessConstraintAuditCredential(ctx)
}

func accessConstraintAuditCredential(ctx context.Context) (*auditevent.CredentialRef, error) {
	credential := GetCredentialContextFromContext(ctx)
	if credential.Kind == "" {
		return nil, nil
	}
	input := auditevent.CredentialRefInput{Kind: auditevent.CredentialKind(credential.Kind), ID: credential.ID}
	if decoration, ok := CredentialDecorationFromContext(ctx); ok {
		input.Name = decoration.TokenName
		input.BoundaryKind = auditevent.CredentialBoundaryKind(decoration.Boundary.Kind)
		input.BoundaryProjectID = decoration.Boundary.ProjectID
		input.Labels = decoration.Labels
	}
	principalID := ""
	if identity := GetIdentityFromContext(ctx); !isNilIdentity(identity) {
		principalID = identity.ID()
	}
	input.SessionMode = viewAsMemberSessionModeFor(ctx, principalID)
	ref, err := auditevent.NewCredentialRef(input)
	if err != nil {
		return nil, err
	}
	return &ref, nil
}

// checkUserRemovalAdminLockout wraps CheckUserRemovalAdminLockout with the
// unwired test-identity clamp (no AuthzService: admin-kind test identities
// never count as constraint admins).
func checkUserRemovalAdminLockout(ctx context.Context, st store.Store, now time.Time, userID string, action userRemovalAction) error {
	return CheckUserRemovalAdminLockout(ctx, st, now, userID, action, func(ctx context.Context, st store.Store, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
		return clampTestIdentityBindingsWith(ctx, st, baseDeps{}, nil, principals, bindings)
	})
}

// hubClampTestIdentityBindings is clampTestIdentityBindings for hub callers:
// the view-as-member marker is always read through hub's own Callers
// (baseDeps), explicitly, so the clamp applies whether or not authz is wired
// (authz may be nil in tests that disable it). The authz-side function
// instead fails closed when it has no Callers seam.
func hubClampTestIdentityBindings(ctx context.Context, st store.Store, authz *AuthzService, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return clampTestIdentityBindingsWith(ctx, st, baseDeps{}, authz, principals, bindings)
}

// hubClampBindingsForUser is clampBindingsForUser for hub callers; see
// hubClampTestIdentityBindings.
func hubClampBindingsForUser(ctx context.Context, st store.Store, authz *AuthzService, userID string, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return hubClampTestIdentityBindings(ctx, st, authz, []store.PrincipalRef{{Type: store.RoleBindingPrincipalUser, ID: userID}}, bindings)
}
