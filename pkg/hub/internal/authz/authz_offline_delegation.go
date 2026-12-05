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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/credentialmeta"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	principal2 "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// PermissionTestIdentityIssue is the permission every test identity route
// requires (test_identity.issue).
const PermissionTestIdentityIssue = "test_identity.issue"

// PermissionTestIdentityIssueAdmin is the permission required to issue a
// test hub-admin identity (test_identity.issue_admin).
const PermissionTestIdentityIssueAdmin = "test_identity.issue_admin"

// OfflineAdminScopeAdmitted reports whether scope is the offline hub-admin
// scope: never a super-admin variant (checked first), otherwise only the
// one canonical scope, byte for byte.
func OfflineAdminScopeAdmitted(scope string) bool {
	if store.IsSuperAdminIssueVariant(scope) {
		return false
	}
	return scope == store.TestInfraOfflineAdminDelegationScope
}

// OfflineGateFacts are the live facts the offline gate read for one
// request, for the audit records. All fields are unexported; construction is
// pinned to NewOfflineGateFacts in authzInternalSetters.
type OfflineGateFacts struct {
	hubID           string
	markerCreatedAt time.Time
	level           string
	// adminScope is true only when the gate admitted the hub-admin scope
	// (the setting on and the level admin or above).
	adminScope bool
}

// NewOfflineGateFacts constructs an OfflineGateFacts record. Pinned to
// (*workloadIssuerAuthenticator).offlineGrantorGate in authzInternalSetters.
func NewOfflineGateFacts(hubID string, markerCreatedAt time.Time, level string, adminScope bool) *OfflineGateFacts {
	return &OfflineGateFacts{
		hubID:           hubID,
		markerCreatedAt: markerCreatedAt,
		level:           level,
		adminScope:      adminScope,
	}
}

// HubID returns the hub ID recorded when the offline gate passed.
func (f *OfflineGateFacts) HubID() string {
	if f == nil {
		return ""
	}
	return f.hubID
}

// MarkerCreatedAt returns the timestamp of the hub offline marker read by the gate.
func (f *OfflineGateFacts) MarkerCreatedAt() time.Time {
	if f == nil {
		return time.Time{}
	}
	return f.markerCreatedAt
}

// Level returns the test-identity level string recorded by the offline gate.
func (f *OfflineGateFacts) Level() string {
	if f == nil {
		return ""
	}
	return f.level
}

// AdminScope reports whether the offline gate admitted the hub-admin scope.
func (f *OfflineGateFacts) AdminScope() bool {
	if f == nil {
		return false
	}
	return f.adminScope
}

// WorkloadDelegationState is the per-request state the arm attaches for
// the handlers: the delegation loaded for this request and the verified
// token facts the audit records. It never holds the token.
//
// All fields are unexported; construction is pinned to
// NewWorkloadDelegationState and context installation is pinned to
// ContextWithWorkloadDelegationState in authzInternalSetters.
type WorkloadDelegationState struct {
	delegation *store.TestIdentityDelegation
	sub        string
	tokenIAT   time.Time
	runLabel   string
	// offlineGatePassed is true only on the state authenticate builds for
	// THIS request after offlineGrantorGate passed for an offline
	// delegation. It is never set anywhere else, the state lives only in
	// this request's context, and Decide Step 5b4 adds the offline
	// synthetic grant only when it is true.
	offlineGatePassed bool
	// offline holds the facts the offline gate read for this request, for
	// the issuance audit. Nil for a human-grantor delegation.
	offline *OfflineGateFacts
}

// NewWorkloadDelegationState constructs a per-request WorkloadDelegationState.
// offlineGatePassed is derived from offline != nil so callers cannot construct
// an inconsistent state where offlineGatePassed is true without OfflineGateFacts.
// Pinned to (*workloadIssuerAuthenticator).authenticate in
// authzInternalSetters.
func NewWorkloadDelegationState(
	delegation *store.TestIdentityDelegation,
	sub string,
	tokenIAT time.Time,
	runLabel string,
	offline *OfflineGateFacts,
) *WorkloadDelegationState {
	return &WorkloadDelegationState{
		delegation:        delegation,
		sub:               sub,
		tokenIAT:          tokenIAT,
		runLabel:          runLabel,
		offlineGatePassed: offline != nil,
		offline:           offline,
	}
}

// Delegation returns the stored test-identity delegation row loaded for this request.
func (s *WorkloadDelegationState) Delegation() *store.TestIdentityDelegation {
	if s == nil {
		return nil
	}
	return s.delegation
}

// Sub returns the verified workload token subject claim.
func (s *WorkloadDelegationState) Sub() string {
	if s == nil {
		return ""
	}
	return s.sub
}

// TokenIAT returns the verified workload token issued-at timestamp.
func (s *WorkloadDelegationState) TokenIAT() time.Time {
	if s == nil {
		return time.Time{}
	}
	return s.tokenIAT
}

// RunLabel returns the optional run label carried on the workload request.
func (s *WorkloadDelegationState) RunLabel() string {
	if s == nil {
		return ""
	}
	return s.runLabel
}

// OfflineGatePassed reports whether the request passed the offline grantor gate.
func (s *WorkloadDelegationState) OfflineGatePassed() bool {
	if s == nil {
		return false
	}
	return s.offlineGatePassed
}

// Offline returns the live OfflineGateFacts recorded when the offline gate passed,
// or nil for a human-grantor delegation.
func (s *WorkloadDelegationState) Offline() *OfflineGateFacts {
	if s == nil {
		return nil
	}
	return s.offline
}

type workloadDelegationStateKey struct{}

// ContextWithWorkloadDelegationState attaches st to ctx under a private
// context key. Pinned to serveWorkloadDelegation in authzInternalSetters.
func ContextWithWorkloadDelegationState(ctx context.Context, st *WorkloadDelegationState) context.Context {
	return context.WithValue(ctx, workloadDelegationStateKey{}, st)
}

// WorkloadDelegationFromContext returns the request's workload delegation
// state, or nil when the request was not authenticated by the arm.
func WorkloadDelegationFromContext(ctx context.Context) *WorkloadDelegationState {
	st, _ := ctx.Value(workloadDelegationStateKey{}).(*WorkloadDelegationState)
	return st
}

// OfflineDelegationBinding is Decide Step 5b4: the request-local synthetic
// grant of the delegation's one offline-admitted permission
// (test_identity.issue for the member scope, or test_identity.issue_admin
// for the hub-admin scope when the offline gate admitted it — never any
// spelling of test_identity.issue_super_admin) for a request authenticated
// through a test-infra offline delegation.
//
// It produces a binding only when every condition holds simultaneously:
//   - principal is a *ScopedUserIdentity whose CredentialID matches the
//     delegation;
//   - the request credential context is a workload delegation with that id;
//   - the request's workload delegation state names that delegation, its
//     grantor kind is offline, its grantor id is the principal, and
//     offlineGatePassed is true (set only by the arm after
//     offlineGrantorGate passed for this request).
//
// Otherwise it returns nils. It reads only the request context and its
// arguments, and shares no state with the agent synthetic bindings.
func OfflineDelegationBinding(ctx context.Context, principal authzkernel.PrincipalContext, credential principal2.CredentialContext, permissionID string) (*authzkernel.CandidateBinding, *authzkernel.RolePermissions) {
	if principal.Kind != authzkernel.PrincipalKindUser || principal.ID == "" {
		return nil, nil
	}
	scoped, ok := principal.Identity.(*principal2.ScopedUserIdentity)
	if !ok || scoped == nil {
		return nil, nil
	}
	reqCred := principal2.GetCredentialContextFromContext(ctx)
	if reqCred.Kind != credentialmeta.KindWorkloadDelegation {
		return nil, nil
	}
	st := WorkloadDelegationFromContext(ctx)
	if st == nil || !st.offlineGatePassed || st.delegation == nil {
		return nil, nil
	}
	// Never any spelling of the super-admin permission (checked only on
	// a gate-passed offline request, so ordinary decisions pay nothing).
	if store.IsSuperAdminIssueVariant(permissionID) {
		return nil, nil
	}
	d := st.delegation
	// The one permission this delegation's scope grants for this request.
	var granted string
	switch {
	case d.Scope == store.TestInfraOfflineDelegationScope:
		granted = PermissionTestIdentityIssue
	case OfflineAdminScopeAdmitted(d.Scope) && st.offline != nil && st.offline.adminScope:
		granted = PermissionTestIdentityIssueAdmin
	default:
		return nil, nil
	}
	if permissionID != granted {
		return nil, nil
	}
	switch {
	case d.ID == "",
		d.EffectiveGrantorKind() != store.DelegationGrantorTestInfraOffline,
		d.GrantorID != principal.ID,
		scoped.ID() != principal.ID,
		scoped.CredentialID() != d.ID,
		reqCred.ID != d.ID,
		credential.ID != d.ID:
		return nil, nil
	}
	id := "synthetic:test-infra-offline-delegation:" + d.ID
	role := &authzkernel.RolePermissions{
		RoleID:      id,
		RoleName:    "test-infra-offline-delegation",
		ScopeType:   authzkernel.ScopeTypeSystem,
		Permissions: map[string]struct{}{granted: {}},
	}
	cb := &authzkernel.CandidateBinding{
		BindingID:        id,
		RoleDefinitionID: id,
		PrincipalType:    "user",
		PrincipalID:      principal.ID,
		ScopeType:        authzkernel.ScopeTypeSystem,
	}
	return cb, role
}

// offlineGrantorStatusExempt reports whether the account-status gate
// (principalStatusGate) admits principal although it has no users row. It
// holds only when decide Step 5b4 grants this request
// (OfflineDelegationBinding returns a binding) and principal.ID is the
// reserved offline grantor id recomputed from the delegation's hub id. It
// reads only the request context and its arguments. principalStatusGate is
// its only caller, and only for a store.ErrNotFound users-row read.
func offlineGrantorStatusExempt(ctx context.Context, principal authzkernel.PrincipalContext, credential principal2.CredentialContext, permissionID string) bool {
	if cb, _ := OfflineDelegationBinding(ctx, principal, credential, permissionID); cb == nil {
		return false
	}
	st := WorkloadDelegationFromContext(ctx)
	if st == nil || st.delegation == nil {
		return false
	}
	reserved := store.TestInfraOfflineGrantorID(st.delegation.HubID)
	return reserved != "" && principal.ID == reserved
}
