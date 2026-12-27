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

// Package scimserver implements the RFC 7643/7644 SCIM 2.0 HTTP handlers
// (/scim/v2/ServiceProviderConfig, /ResourceTypes, /Schemas, /Users, /Groups)
// as an isolated pkg/hub area package wired through SCIMDeps.
package scimserver

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Sentinel errors returned by SCIMDeps methods so handlers in package
// scimserver can map Hub governance and cascade failures to sanitized RFC 7644
// responses without importing package hub.
var (
	ErrLastSuperAdmin              = errors.New("last active super-admin cannot be removed")
	ErrAdminLockout                = errors.New("last active access constraint administrator cannot be removed")
	ErrBindingStateDrift           = errors.New("user role bindings changed concurrently")
	ErrDeleteBlockedByAgents       = errors.New("user deletion blocked by active agents or delegations")
	ErrDeleteBlockedByProjectOwner = errors.New("user deletion blocked by sole project ownership")
	ErrDeleteInProgress            = errors.New("user deletion is already in progress")
	ErrDeleteTargetMissing         = errors.New("user delete target no longer exists")
	ErrQuotaExceeded               = errors.New("group member quota exceeded")
	ErrQuotaLockContention         = errors.New("group member quota temporarily unavailable")
	ErrGroupClosureChanged         = errors.New("group closure authority changed concurrently")
)

// Mutation audit event types recorded inside WithTx for SCIM 2.0 operations.
// Each value matches an AuditObligation.EventType in pkg/hub/authzop.
const (
	AuditTypeUserProvision  = "scim_user_provision"
	AuditTypeUserUpdate     = "scim_user_update"
	AuditTypeUserDeactivate = "scim_user_deactivate"
	AuditTypeUserDelete     = "scim_user_delete"
	AuditTypeGroupCreate    = "scim_group_create"
	AuditTypeGroupUpdate    = "scim_group_update"
	AuditTypeGroupDelete    = "scim_group_delete"
)

// DesktopMemberLoss records a principal whose final qualifying membership in
// ProjectID ended inside a SCIM transaction so the Hub can fence live desktop
// streams and control post-commit without affecting newer post-return grants.
type DesktopMemberLoss struct {
	ProjectID string
	UserID    string
	Cutoff    time.Time
}

// SCIMDeps is everything the SCIM 2.0 server endpoints need from the Hub.
// Package hub implements it with a live view over *Server (deps_scimserver.go)
// so configuration or service changes made after New() take effect immediately.
type SCIMDeps interface {
	// Store returns the Hub persistence store.
	Store() store.Store
	// SCIMEnabled reports whether both the hub.scim_provisioning experiment
	// and the effective SCIM configuration enabled flag are true.
	SCIMEnabled() bool
	// EffectiveSCIMConfig returns the resolved effective SCIM configuration.
	EffectiveSCIMConfig() opsettings.SCIMConfig
	// DefaultUserRole returns the Hub's configured non-privileged default role
	// for newly provisioned users ("member" or "viewer", never "admin").
	DefaultUserRole() string
	// IsEmailDomainAuthorized reports whether email satisfies the Hub's
	// configured authorized_domains policy (true when no domains are configured).
	IsEmailDomainAuthorized(email string) bool
	// PublicURL returns the Hub's configured public base URL (never derived
	// from HTTP Host headers).
	PublicURL() string
	// Now returns the current clock time.
	Now() time.Time
	// ClientIP extracts the trusted client IP address for audit attribution.
	ClientIP(r *http.Request) string

	// Reserved and privileged identity checks.
	IsAdminEmail(email string) bool
	IsTransportIdentity(email string) bool

	// Audit helpers.
	ApplyAuditActor(ctx context.Context, record *store.MutationAuditRecord)
	EmitSCIMAuditEvent(ctx context.Context, input auditevent.SCIMEventInput)

	// User lifecycle & governance helpers executed inside or after WithTx.
	ApplyDefaultUserRoleGrantsTx(ctx context.Context, tx store.Store, userID, userRole string) error
	UserHoldsSystemRoleBinding(ctx context.Context, st store.Store, user *store.User) (bool, error)
	CheckLastSuperAdminTx(ctx context.Context, tx store.Store, userID string) error
	CheckUserRemovalAdminLockoutTx(ctx context.Context, tx store.Store, now time.Time, userID string, forDelete bool) error
	RevokeUserAccessTokensForUserTx(ctx context.Context, tx store.Store, userID string) (int, error)
	DeleteUserRowCascadeTx(ctx context.Context, tx store.Store, userID string, at time.Time) ([]DesktopMemberLoss, error)
	RevokeDesktopGrantsForUserTx(ctx context.Context, tx store.Store, userID string) ([]DesktopMemberLoss, error)
	AfterUserDeleted(ctx context.Context, userID string)
	AfterUserDeactivated(ctx context.Context, userID string)
	NotifyDesktopMemberLosses(ctx context.Context, losses []DesktopMemberLoss)
	PublishConduitAuthzChanged(userID string)
	RevokeAgentDelegationGrantsForSuspendedUser(ctx context.Context, userID string)
	InvalidateProxyUserCache(emails ...string)

	// Group governance, quota, and cache invalidation helpers.
	GroupClosureAuthority(ctx context.Context, st store.Store, groupID string) (string, error)
	RecheckGroupClosureTx(ctx context.Context, tx store.Store, groupID, expectedClosure string) error
	TransitiveGroupMemberUsersTx(ctx context.Context, tx store.Store, groupID string) ([]string, error)
	RevokeDesktopGrantsOnGroupChangeTx(ctx context.Context, tx store.Store, userIDs []string) ([]DesktopMemberLoss, error)
	ReserveGroupMemberSlot(ctx context.Context, groupID, memberType, memberID string) (created bool, err error)
	ReleaseGroupMemberSlot(ctx context.Context, groupID, memberType, memberID string)
	EnqueueGroupChangeLoss(ctx context.Context, userIDs []string)
	InvalidatePooledGroupCacheForUser(userID string)
	InvalidatePooledGroupCacheAll()
}

// SCIMHandlers serves the RFC 7643/7644 /scim/v2/* endpoints.
type SCIMHandlers struct {
	d SCIMDeps
}

// NewSCIMHandlers returns the SCIM 2.0 endpoint handlers backed by d.
func NewSCIMHandlers(d SCIMDeps) *SCIMHandlers {
	return &SCIMHandlers{d: d}
}

func (h *SCIMHandlers) scimBaseURL() string {
	return scim.BuildLocation(h.d.PublicURL(), "scim", "v2")
}

func (h *SCIMHandlers) nowUTC() time.Time {
	return h.d.Now().UTC()
}

func (h *SCIMHandlers) requireEnabled(w http.ResponseWriter) bool {
	if h == nil || h.d == nil || !h.d.SCIMEnabled() {
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusNotFound,
			Detail: "SCIM provisioning is not enabled",
		})
		return false
	}
	return true
}

func scimPrincipalFromContext(ctx context.Context) *auditevent.IdentityRef {
	if tok, ok := authctx.SCIMToken(ctx); ok && tok.ID != "" {
		return &auditevent.IdentityRef{
			Kind: auditevent.IdentitySystem,
			ID:   "scim:" + tok.ID,
		}
	}
	return &auditevent.IdentityRef{
		Kind: auditevent.IdentitySystem,
		ID:   "scim",
	}
}
