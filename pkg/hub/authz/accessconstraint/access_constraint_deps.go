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

package accessconstraint

import (
	"context"
	"errors"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// PermissionSource decouples access-constraint services (PreviewService,
// GovernanceService, CapabilitiesService) from hub.AuthzService and
// hub-only policy helpers.
type PermissionSource interface {
	GetEffectivePermissions(ctx context.Context, principalType, principalID, scopeType, scopeID string) ([]string, error)
	IntersectCredentialCaveats(actor principal.Identity, perms []string) []string
	LoadAllAccessConstraints(ctx context.Context) ([]*store.AccessConstraint, error)
	ClampTestIdentityBindings(ctx context.Context, st store.Store, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error)
	RejectInvitedHubRoleBinding(ctx context.Context, st store.Store, rb *store.RoleBinding) error
	AuditCredential(ctx context.Context) (*auditevent.CredentialRef, error)
}

// BindingsClamper applies test-identity role-binding clamps against st.
type BindingsClamper func(ctx context.Context, st store.Store, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error)

// AuditCredentialFunc extracts the audit credential reference from ctx.
type AuditCredentialFunc func(ctx context.Context) (*auditevent.CredentialRef, error)

// defaultAuditCredential builds a basic CredentialRef from the context's
// CredentialContext when no hub-level AuditCredentialFunc is wired.
func defaultAuditCredential(ctx context.Context) (*auditevent.CredentialRef, error) {
	credential := principal.GetCredentialContextFromContext(ctx)
	if credential.Kind == "" {
		return nil, nil
	}
	ref, err := auditevent.NewCredentialRef(auditevent.CredentialRefInput{
		Kind: auditevent.CredentialKind(credential.Kind),
		ID:   credential.ID,
	})
	if err != nil {
		return nil, err
	}
	return &ref, nil
}

// lookupUserForKindConstraint mirrors hub's fail-closed user lookup for
// constraint-admin resolution: a missing or malformed user ID reports
// found=false with no error; any other store error is returned.
func lookupUserForKindConstraint(ctx context.Context, users store.UserStore, userID string) (u *store.User, found bool, err error) {
	u, err = users.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return u, true, nil
}
