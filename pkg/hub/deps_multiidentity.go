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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/multiidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// multiIdentityDeps implements multiidentity.Deps as a live view over *Server
// (plus an optional *WebServer for browser callback session reads).
type multiIdentityDeps struct {
	s  *Server
	ws *WebServer
}

var _ multiidentity.Deps = multiIdentityDeps{}

func (d multiIdentityDeps) Store() store.Store { return d.s.store }

func (d multiIdentityDeps) Now() time.Time { return timeNow().UTC() }

func (d multiIdentityDeps) Logger() *slog.Logger {
	if d.s.authLog != nil {
		return d.s.authLog
	}
	return slog.Default()
}

func (d multiIdentityDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.HubMultiIdentity)
}

func (d multiIdentityDeps) AuthenticatedCaller(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		Unauthorized(w)
		return nil, false
	}
	if _, ok := selfReadCredential(ctx, identity, "user.self.profile"); !ok {
		refuseSelfReadCredential(w, r, identity, "user")
		return nil, false
	}
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		Unauthorized(w)
		return nil, false
	}
	if isReservedTestIdentityEmail(user.Email()) || d.s.authConfig.isTransportIdentity(user.Email()) {
		Forbidden(w)
		return nil, false
	}
	return user, true
}

func (d multiIdentityDeps) RequireSessionCaller(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool) {
	ctx := r.Context()
	user, ok := d.s.requireSessionCredentialFor(w, ctx, authzop.ReasonCredentialManagement)
	if !ok {
		return nil, false
	}
	if isReservedTestIdentityEmail(user.Email()) || d.s.authConfig.isTransportIdentity(user.Email()) {
		Forbidden(w)
		return nil, false
	}
	if _, federated := GetIdentityFromContext(ctx).(FederatedIdentity); federated {
		Forbidden(w)
		return nil, false
	}
	return user, true
}

func (d multiIdentityDeps) RequireAdminRead(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		Unauthorized(w)
		return nil, false
	}
	if GetAgentIdentityFromContext(ctx) != nil {
		Forbidden(w)
		return nil, false
	}
	user := GetUserIdentityFromContext(ctx)
	if user == nil {
		Forbidden(w)
		return nil, false
	}
	dec := d.s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(identity),
		Credential: credentialContextForIdentity(identity),
		Resource:   hubScopedResource("user", "*"),
		Action:     ActionUpdate,
		Permission: "user.update",
	})
	if !dec.Allowed {
		writeForbiddenStructured(w, "requires user.update permission", "user", ActionUpdate)
		return nil, false
	}
	return user, true
}

func (d multiIdentityDeps) RequireAdminUnlink(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool) {
	ctx := r.Context()
	actor, ok := d.s.requireSessionCredentialFor(w, ctx, authzop.ReasonCredentialManagement)
	if !ok {
		return nil, false
	}
	if d.s.testAdminPolicyRefuses(ctx, "deps_multiidentity.go:RequireAdminUnlink") {
		Forbidden(w)
		return nil, false
	}
	identity := GetIdentityFromContext(ctx)
	dec := d.s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(identity),
		Credential: credentialContextForIdentity(identity),
		Resource:   hubScopedResource("user", "*"),
		Action:     ActionUpdate,
		Permission: "user.update",
	})
	if !dec.Allowed {
		writeForbiddenStructured(w, "requires user.update permission", "user", ActionUpdate)
		return nil, false
	}
	return actor, true
}

func (d multiIdentityDeps) RequireAdminMerge(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool) {
	ctx := r.Context()
	actor, ok := d.s.requireSessionCredentialFor(w, ctx, authzop.ReasonCredentialManagement)
	if !ok {
		return nil, false
	}
	if d.s.testAdminPolicyRefuses(ctx, "deps_multiidentity.go:RequireAdminMerge") {
		Forbidden(w)
		return nil, false
	}
	identity := GetIdentityFromContext(ctx)
	dec := d.s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(identity),
		Credential: credentialContextForIdentity(identity),
		Resource:   hubScopedResource("user", "*"),
		Action:     Action("merge"),
		Permission: "user.merge",
	})
	if !dec.Allowed {
		writeForbiddenStructured(w, "requires user.merge permission", "user", Action("merge"))
		return nil, false
	}
	return actor, true
}

// AllowSelfServiceMerge reads allow_self_service_merge directly from the live
// DB "access" hub_settings row without going through any in-memory cache,
// failing closed on DB errors (PR3-V2-SEC-3).
func (d multiIdentityDeps) AllowSelfServiceMerge(ctx context.Context) (bool, error) {
	if d.s.store == nil {
		return false, errors.New("store not configured")
	}
	row, err := d.s.store.GetHubSetting(ctx, "access")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	if row == nil || len(bytes.TrimSpace(row.Value)) == 0 {
		return true, nil
	}
	var access opsettings.AccessSettings
	if err := json.Unmarshal(row.Value, &access); err != nil {
		return false, err
	}
	if access.AllowSelfServiceMerge == nil {
		return true, nil
	}
	return *access.AllowSelfServiceMerge, nil
}

func (d multiIdentityDeps) IsDomainRestrictedHub() bool {
	return d.s.UserAccessMode() == "domain_restricted"
}

func (d multiIdentityDeps) IsAdminEmail(email string) bool {
	norm := strings.ToLower(strings.TrimSpace(email))
	if norm == "" {
		return false
	}
	for _, ae := range d.s.AdminEmails() {
		if strings.EqualFold(strings.TrimSpace(ae), norm) {
			return true
		}
	}
	return false
}

func (d multiIdentityDeps) ActiveWebSessionUser(r *http.Request) (multiidentity.SessionUser, bool) {
	if d.ws != nil && d.ws.sessionStore != nil {
		sess, err := d.ws.sessionStore.Get(r, webSessionName)
		if err != nil {
			return multiidentity.SessionUser{}, false
		}
		uid, _ := sess.Values[sessKeyUserID].(string)
		if uid == "" {
			return multiidentity.SessionUser{}, false
		}
		// Never admit test-identity or transport web sessions into identity linking.
		email, _ := sess.Values[sessKeyUserEmail].(string)
		if isReservedTestIdentityEmail(email) || d.s.authConfig.isTransportIdentity(email) {
			return multiidentity.SessionUser{}, false
		}
		lid, _ := sess.Values[sessKeyLoginIdentityID].(string)
		lemail, _ := sess.Values[sessKeyLoginEmail].(string)
		return multiidentity.SessionUser{
			UserID:          uid,
			LoginIdentityID: lid,
			LoginEmail:      lemail,
		}, true
	}
	if u := GetUserIdentityFromContext(r.Context()); u != nil {
		if isReservedTestIdentityEmail(u.Email()) || d.s.authConfig.isTransportIdentity(u.Email()) {
			return multiidentity.SessionUser{}, false
		}
		return multiidentity.SessionUser{
			UserID:          u.ID(),
			LoginIdentityID: userIdentityLoginID(u),
			LoginEmail:      userIdentityLoginEmail(u),
		}, true
	}
	return multiidentity.SessionUser{}, false
}

func (d multiIdentityDeps) WebBaseURL() string {
	if d.ws != nil && d.ws.config.BaseURL != "" {
		return d.ws.config.BaseURL
	}
	return d.s.HubEndpoints().Public
}

func (d multiIdentityDeps) CookieSecure(r *http.Request) bool {
	if r != nil && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(d.WebBaseURL()), "https://")
}

func (d multiIdentityDeps) LocalRedirectPath(raw string) string {
	return localRedirectPath(raw)
}

func (d multiIdentityDeps) SanitizeAvatarURL(raw string) string {
	return sanitizeAvatarURL(raw)
}

func (d multiIdentityDeps) ClientIP(r *http.Request) string {
	return d.s.ResolveClientIP(r)
}

func (d multiIdentityDeps) BuildGoogleLinkAuthURL(callbackURL, state, nonce, codeChallenge string) (string, error) {
	if d.s.oauthService == nil {
		return "", errors.New("oauth service not configured")
	}
	return d.s.oauthService.GetGoogleOIDCLinkAuthURL(OAuthClientTypeWeb, callbackURL, state, nonce, codeChallenge)
}

func (d multiIdentityDeps) ExchangeGoogleCodeWithPKCE(ctx context.Context, code, callbackURL, codeVerifier string) (string, string, error) {
	if d.s.oauthService == nil {
		return "", "", errors.New("oauth service not configured")
	}
	return d.s.oauthService.ExchangeGoogleCodeWithPKCE(ctx, OAuthClientTypeWeb, code, callbackURL, codeVerifier)
}

func (d multiIdentityDeps) ValidateGoogleIDToken(ctx context.Context, idToken string, allowedClientIDs []string) (*googleid.ValidatedGoogleIdentity, error) {
	validator := d.s.googleLinkValidator
	if validator == nil {
		validator = googleid.NewGoogleCredentialValidator(nil)
	}
	return validator.ValidateIDToken(ctx, idToken, allowedClientIDs)
}

func (d multiIdentityDeps) IsReservedIdentity(email string) bool {
	return d.s.authConfig.isTransportIdentity(email) || isReservedTestIdentityEmail(email)
}

func (d multiIdentityDeps) IsRegisteredGCPSA(ctx context.Context, email string) (bool, error) {
	if d.s.store == nil || email == "" {
		return false, nil
	}
	sas, err := d.s.store.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
		Email: strings.ToLower(strings.TrimSpace(email)),
	})
	if err != nil {
		return false, err
	}
	return len(sas) > 0, nil
}

// CheckTargetIdentityDomainPolicy enforces D3 / SEC-3 strictly against
// targetEmail ONLY (never inheriting admin_emails bypass from the initiating
// user's existing identities). invite_only is intentionally NOT enforced here
// because the initiating user already holds an active Hub profile.
func (d multiIdentityDeps) CheckTargetIdentityDomainPolicy(ctx context.Context, targetEmail string) string {
	accessMode := d.s.UserAccessMode()
	if accessMode == "invite_only" {
		accessMode = "open"
	}
	return checkSignInDenial(ctx, targetEmail, d.s.AuthorizedDomains(), d.s.AdminEmails(), accessMode, d.s.store)
}

func (d multiIdentityDeps) SyncUserAdminRoleTx(ctx context.Context, tx store.Store, user *store.User) (bool, error) {
	if user == nil {
		return false, nil
	}
	emails, err := collectVerifiedGoogleEmails(ctx, tx, user.ID, user.Email)
	if err != nil {
		return false, err
	}
	uiPromoted := user.Role == store.UserRoleAdmin && hasUIPromotedBinding(ctx, tx, user.ID)
	newRole := determineUserRoleForEmails(emails, d.s.AdminEmails(), user.Role, d.s.demotionSafe.Load(), uiPromoted, d.s.DefaultUserRole())
	if newRole == user.Role {
		return false, nil
	}
	wasAdmin := user.Role == store.UserRoleAdmin
	user.Role = newRole
	if err := tx.UpdateUser(ctx, user); err != nil {
		return false, err
	}
	if newRole == store.UserRoleAdmin {
		ensureSuperAdminRoleBinding(ctx, tx, user.ID)
		return false, nil
	}
	if wasAdmin {
		deleteSuperAdminRoleBinding(ctx, tx, user.ID)
		if err := applyDefaultUserRoleGrants(ctx, tx, user.ID, newRole, d.s.DefaultUserRole(), d.s.CustomDefaultRoleEnabled()); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (d multiIdentityDeps) PublishIdentityUnlinked(userID, unlinkedIdentityID string) {
	publishIdentityUnlinked(d.s.getEventPublisher(), userID, unlinkedIdentityID)
}

func (d multiIdentityDeps) PublishUserMerged(sourceUserID string) {
	publishUserMerged(d.s.getEventPublisher(), sourceUserID)
}

func (d multiIdentityDeps) CleanupMergedSourcePostCommit(ctx context.Context, sourceUserID string, droppedSecretKeys []string) {
	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), userScopedDataCleanupTimeout)
	defer cancel()

	// Cancel scheduled chat messages and remove stars/reactions of merged source (PR3-SEC-5).
	d.s.deleteScheduledMessagesOfSender(bgCtx, sourceUserID)
	d.s.deleteMessageStarsOfUser(bgCtx, sourceUserID)
	d.s.deleteMessageReactionsOfUser(bgCtx, sourceUserID)

	// Release pending_secrets and delete dropped keep_target source secrets via SecretBackend (PR3-SEC-3).
	backend := d.s.GetSecretBackend()
	d.s.removeUserPendingSecrets(bgCtx, backend, sourceUserID)
	for _, key := range droppedSecretKeys {
		if backend != nil {
			if err := backend.Delete(bgCtx, key, secret.ScopeUser, sourceUserID); err != nil && !errors.Is(err, store.ErrNotFound) {
				d.Logger().Warn("user merge: failed to delete dropped source secret from backend",
					"source_user_id", sourceUserID, "key", key, "error", err)
			}
		} else if d.s.store != nil {
			if err := d.s.store.DeleteSecret(bgCtx, key, store.ScopeUser, sourceUserID); err != nil && !errors.Is(err, store.ErrNotFound) {
				d.Logger().Warn("user merge: failed to delete dropped source secret row",
					"source_user_id", sourceUserID, "key", key, "error", err)
			}
		}
	}
}

func (d multiIdentityDeps) PublishConduitAuthzChanged(userID string) {
	d.s.publishConduitAuthzChanged(conduitAuthzMatch{UserID: userID})
}

func (d multiIdentityDeps) InvalidatePooledGroupCacheForUser(userID string) {
	d.s.InvalidatePooledGroupCacheForUser(userID)
}

func (d multiIdentityDeps) EmitAuditEvent(ctx context.Context, event auditevent.EnvelopeV1) {
	if d.s.decisionAuditLogger != nil && d.s.decisionAuditLogger.sink != nil {
		_ = d.s.decisionAuditLogger.sink.Emit(ctx, event)
		return
	}
	if sink, err := auditevent.NewSlogSink(d.Logger()); err == nil {
		_ = sink.Emit(ctx, event)
	}
}

func collectVerifiedGoogleEmails(ctx context.Context, st store.Store, userID, primaryEmail string) ([]string, error) {
	emails := make([]string, 0, 4)
	if primaryEmail != "" {
		emails = append(emails, strings.ToLower(strings.TrimSpace(primaryEmail)))
	}
	bindings, err := st.GetExternalIdentitiesByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, b := range bindings {
		if b == nil || b.Provider != multiidentity.ProviderGoogle || !b.EmailVerified {
			continue
		}
		em := strings.ToLower(strings.TrimSpace(b.Email))
		if em != "" {
			emails = append(emails, em)
		}
	}
	return emails, nil
}

func (s *Server) multiIdentityArea() *multiidentity.Service {
	return multiidentity.New(multiIdentityDeps{s: s}, s.multiIdentityRuntime)
}

func (s *Server) multiIdentityAreaForWeb(ws *WebServer) *multiidentity.Service {
	return multiidentity.New(multiIdentityDeps{s: s, ws: ws}, s.multiIdentityRuntime)
}

func (s *Server) handleUserMeIdentities(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleListMyIdentities(w, r)
}

func (s *Server) handleUserMeIdentityLinkStart(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleLinkStart(w, r)
}

func (s *Server) handleUserMeIdentitySetPrimary(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleSetPrimary(w, r, r.PathValue("id"))
}

func (s *Server) handleUserMeIdentityUnlink(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleUnlinkMyIdentity(w, r, r.PathValue("id"))
}

func (s *Server) handleAdminUserIdentities(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleAdminListIdentities(w, r, r.PathValue("userId"))
}

func (s *Server) handleAdminUserIdentityUnlink(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleAdminUnlinkIdentity(w, r, r.PathValue("userId"), r.PathValue("id"))
}

func (s *Server) handleAdminUsersMergePreview(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleAdminMergePreview(w, r)
}

func (s *Server) handleAdminUsersMergeCommit(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleAdminMergeCommit(w, r)
}

func (s *Server) handleAdminUsersMergesList(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleAdminListMerges(w, r)
}

func (s *Server) handleUserMeMergeStart(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleSelfServiceMergeStart(w, r)
}

func (s *Server) handleUserMeMergePreview(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleSelfServiceMergePreview(w, r)
}

func (s *Server) handleUserMeMergeCommit(w http.ResponseWriter, r *http.Request) {
	s.multiIdentityArea().HandleSelfServiceMergeCommit(w, r)
}

func readLiveAllowSelfServiceMergeBestEffort(ctx context.Context, st store.HubSettingStore) bool {
	if st == nil {
		return true
	}
	row, err := st.GetHubSetting(ctx, "access")
	if err != nil || row == nil || len(bytes.TrimSpace(row.Value)) == 0 {
		return true
	}
	var access opsettings.AccessSettings
	if err := json.Unmarshal(row.Value, &access); err != nil || access.AllowSelfServiceMerge == nil {
		return true
	}
	return *access.AllowSelfServiceMerge
}

func emitSelfServiceMergeSettingAudit(ctx context.Context, s *Server, r *http.Request, op string, prevAllowed, newAllowed bool) {
	if s == nil {
		return
	}
	actorID := "system"
	var loginID, loginEmail string
	if u := GetUserIdentityFromContext(ctx); u != nil {
		actorID = u.ID()
		loginID = userIdentityLoginID(u)
		loginEmail = userIdentityLoginEmail(u)
	}
	evt, err := auditevent.BuildSelfServiceMergeSettingChangedEvent(ctx, auditevent.UserIdentityEventInput{
		TargetUserID: actorID,
		Principal:    auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: actorID},
	}, auditevent.SelfServiceMergeSettingChangedPayload{
		Operation:       op,
		PreviousAllowed: prevAllowed,
		NewAllowed:      newAllowed,
		LoginIdentityID: loginID,
		LoginEmail:      loginEmail,
	})
	if err != nil {
		return
	}
	multiIdentityDeps{s: s}.EmitAuditEvent(ctx, evt)
	_ = r
}

func (s *Server) resolveUserByEmail(ctx context.Context, email string) (*store.User, error) {
	if s.experimentEnabled(experiments.HubMultiIdentity) {
		return multiidentity.ResolveUserByEmail(ctx, s.store, email)
	}
	return s.store.GetUserByEmail(ctx, email)
}
