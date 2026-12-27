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
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scimserver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// scimDeps implements scimserver.SCIMDeps as a live view over *Server: every
// getter reads the server field when it is called, never at construction, so
// tests and hot-reloaded operational settings take effect on the next request.
type scimDeps struct {
	s *Server
}

var _ scimserver.SCIMDeps = scimDeps{}

func (d scimDeps) Store() store.Store { return d.s.store }

func (d scimDeps) SCIMEnabled() bool {
	return d.s.isSCIMProvisioningEnabled()
}

func (d scimDeps) EffectiveSCIMConfig() opsettings.SCIMConfig {
	return d.s.effectiveSCIMConfig()
}

func (d scimDeps) DefaultUserRole() string {
	return normalizedDefaultRole(d.s.DefaultUserRole())
}

func (d scimDeps) IsEmailDomainAuthorized(email string) bool {
	domains := d.s.AuthorizedDomains()
	if len(domains) == 0 {
		return true
	}
	return isEmailInDomains(email, domains)
}

func (d scimDeps) PublicURL() string {
	return d.s.HubEndpointFor(HubEndpointForSCIM)
}

func (d scimDeps) Now() time.Time {
	return d.s.scimNow()
}

func (d scimDeps) ClientIP(r *http.Request) string {
	return d.s.clientIP(r)
}

func (d scimDeps) IsAdminEmail(email string) bool {
	return d.s.isAdminEmail(email)
}

func (d scimDeps) IsTransportIdentity(email string) bool {
	return d.s.isTransportIdentity(email)
}

func (d scimDeps) ApplyAuditActor(ctx context.Context, record *store.MutationAuditRecord) {
	d.s.buildAuditActorFromContext(ctx).ApplyActor(record)
}

func (d scimDeps) EmitSCIMAuditEvent(ctx context.Context, input auditevent.SCIMEventInput) {
	d.s.emitSCIMAuditEvent(ctx, input)
}

func (d scimDeps) ApplyDefaultUserRoleGrantsTx(ctx context.Context, tx store.Store, userID, userRole string) error {
	return applyDefaultUserRoleGrants(ctx, tx, userID, userRole, d.s.DefaultUserRole(), d.s.CustomDefaultRoleEnabled())
}

func (d scimDeps) UserHoldsSystemRoleBinding(ctx context.Context, st store.Store, user *store.User) (bool, error) {
	return userHoldsSystemRoleBinding(ctx, st, user)
}

func (d scimDeps) CheckLastSuperAdminTx(ctx context.Context, tx store.Store, userID string) error {
	superAdminRD, err := tx.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		return fmt.Errorf("super-admin role definition lookup: %w", err)
	}
	if superAdminRD == nil {
		return fmt.Errorf("super-admin role definition not found")
	}
	if err := d.s.checkLastSuperAdminTx(ctx, tx, userID, superAdminRD); err != nil {
		if errors.Is(err, errLastSuperAdmin) {
			return scimserver.ErrLastSuperAdmin
		}
		return err
	}
	return nil
}

func (d scimDeps) CheckUserRemovalAdminLockoutTx(ctx context.Context, tx store.Store, now time.Time, userID string, forDelete bool) error {
	action := userRemovalSuspend
	if forDelete {
		action = userRemovalDelete
	}
	if err := checkUserRemovalAdminLockout(ctx, tx, now, userID, action); err != nil {
		var ge *GovernanceError
		if errors.As(err, &ge) && ge.Code == ErrCodeConstraintAdminLockout {
			return scimserver.ErrAdminLockout
		}
		return err
	}
	return nil
}

func (d scimDeps) RevokeUserAccessTokensForUserTx(ctx context.Context, tx store.Store, userID string) (int, error) {
	return revokeUserAccessTokensForUserTx(ctx, tx, userID)
}

func toSCIMDesktopLosses(losses []desktopMemberLoss) []scimserver.DesktopMemberLoss {
	if len(losses) == 0 {
		return nil
	}
	out := make([]scimserver.DesktopMemberLoss, len(losses))
	for i, l := range losses {
		out[i] = scimserver.DesktopMemberLoss{
			ProjectID: l.ProjectID,
			UserID:    l.UserID,
			Cutoff:    l.Cutoff,
		}
	}
	return out
}

func (d scimDeps) DeleteUserRowCascadeTx(ctx context.Context, tx store.Store, userID string, at time.Time) ([]scimserver.DesktopMemberLoss, error) {
	losses, err := deleteUserRowCascadeModeTx(ctx, tx, userID, at, false, tokenDeleteBindingsCheck)
	if err == nil {
		return toSCIMDesktopLosses(losses), nil
	}
	var blockedErr *userDeleteBlockedError
	var lastOwnerErr *lastProjectOwnerDeleteError
	var inProgressErr *userDeletionInProgressError
	switch {
	case errors.Is(err, errDeleteTargetMissing):
		return nil, scimserver.ErrDeleteTargetMissing
	case errors.Is(err, errBindingStateDrift), errors.Is(err, errUserRoleBindingsChanged):
		return nil, scimserver.ErrBindingStateDrift
	case errors.As(err, &blockedErr):
		return nil, scimserver.ErrDeleteBlockedByAgents
	case errors.As(err, &lastOwnerErr):
		return nil, scimserver.ErrDeleteBlockedByProjectOwner
	case errors.As(err, &inProgressErr):
		return nil, scimserver.ErrDeleteInProgress
	default:
		return nil, err
	}
}

func (d scimDeps) RevokeDesktopGrantsForUserTx(ctx context.Context, tx store.Store, userID string) ([]scimserver.DesktopMemberLoss, error) {
	losses, err := revokeAllDesktopGrantsForUserTx(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	return toSCIMDesktopLosses(losses), nil
}

func (d scimDeps) RevokeDesktopGrantsOnGroupChangeTx(ctx context.Context, tx store.Store, userIDs []string) ([]scimserver.DesktopMemberLoss, error) {
	losses, err := revokeDesktopGrantsOnGroupChangeTx(ctx, tx, d.s.authzService, userIDs)
	if err != nil {
		return nil, err
	}
	return toSCIMDesktopLosses(losses), nil
}

func (d scimDeps) NotifyDesktopMemberLosses(ctx context.Context, losses []scimserver.DesktopMemberLoss) {
	if len(losses) == 0 {
		return
	}
	converted := make([]desktopMemberLoss, len(losses))
	for i, l := range losses {
		converted[i] = desktopMemberLoss{
			ProjectID: l.ProjectID,
			UserID:    l.UserID,
			Cutoff:    l.Cutoff,
		}
	}
	notifyDesktopMemberLosses(ctx, d.s, converted)
}

func (d scimDeps) AfterUserDeleted(ctx context.Context, userID string) {
	d.s.afterUserDeleted(ctx, userID)
}

func (d scimDeps) AfterUserDeactivated(ctx context.Context, userID string) {
	if userID == "" {
		return
	}
	_ = d.s.PresenceService().DisableUser(ctx, userID)
	d.s.publishUserSessionRevoked(ctx, userID)
}

func (d scimDeps) PublishConduitAuthzChanged(userID string) {
	if userID != "" {
		d.s.publishConduitAuthzChanged(conduitAuthzMatch{UserID: userID})
		return
	}
	d.s.publishConduitAuthzChanged(conduitAuthzMatch{})
}

func (d scimDeps) RevokeAgentDelegationGrantsForSuspendedUser(ctx context.Context, userID string) {
	d.s.revokeAgentDelegationGrantsBestEffort(ctx, store.AgentDelegationGrantFilter{IssuerUserID: userID}, revokeReasonIssuerSuspended)
}

func (d scimDeps) InvalidateProxyUserCache(emails ...string) {
	d.s.InvalidateProxyUserCache(emails...)
}

func (d scimDeps) GroupClosureAuthority(ctx context.Context, st store.Store, groupID string) (string, error) {
	return groupClosureAuthority(ctx, st, groupID)
}

func (d scimDeps) RecheckGroupClosureTx(ctx context.Context, tx store.Store, groupID, expectedClosure string) error {
	err := d.s.recheckGroupClosureTx(ctx, tx, groupID, groupMemberGrant{tokenClosure: expectedClosure})
	if errors.Is(err, errGroupClosureChanged) {
		return scimserver.ErrGroupClosureChanged
	}
	return err
}

func (d scimDeps) TransitiveGroupMemberUsersTx(ctx context.Context, tx store.Store, groupID string) ([]string, error) {
	return transitiveGroupMemberUsers(ctx, tx, groupID)
}

func (d scimDeps) ReserveGroupMemberSlot(ctx context.Context, groupID, memberType, memberID string) (bool, error) {
	if d.s.quotaService == nil {
		return false, nil
	}
	membershipID := groupMembershipQuotaID(groupID, memberType, memberID)
	created, err := d.s.quotaService.Reserve(ctx, store.LimitMaxMembersPerGroup, groupID, "group", groupID, membershipID)
	if err == nil {
		return created, nil
	}
	if errors.Is(err, store.ErrQuotaExceeded) {
		return false, scimserver.ErrQuotaExceeded
	}
	if errors.Is(err, ErrQuotaLockContention) {
		return false, scimserver.ErrQuotaLockContention
	}
	return false, err
}

func (d scimDeps) ReleaseGroupMemberSlot(ctx context.Context, groupID, memberType, memberID string) {
	d.s.releaseGroupMemberSlot(ctx, groupID, memberType, memberID)
}

func (d scimDeps) EnqueueGroupChangeLoss(ctx context.Context, userIDs []string) {
	d.s.enqueueGroupChangeLoss(ctx, userIDs)
}

func (d scimDeps) InvalidatePooledGroupCacheForUser(userID string) {
	d.s.InvalidatePooledGroupCacheForUser(userID)
}

func (d scimDeps) InvalidatePooledGroupCacheAll() {
	d.s.InvalidatePooledGroupCacheAll()
}

// scimArea returns the server's SCIM 2.0 endpoint handlers. New sets
// s.scimHandlers before registering routes; the fallback serves a Server built
// without New (tests) and never writes the field.
func (s *Server) scimArea() *scimserver.SCIMHandlers {
	if h := s.scimHandlers; h != nil {
		return h
	}
	return scimserver.NewSCIMHandlers(scimDeps{s})
}
