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

package multiidentity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// Service implements multi-identity profile endpoints and domain operations.
type Service struct {
	deps    Deps
	runtime *Runtime
}

// New creates a Service backed by deps and runtime (if runtime is nil, a fresh
// Runtime with default rate limits is created).
func New(deps Deps, runtime *Runtime) *Service {
	if runtime == nil {
		runtime = NewRuntime()
	}
	return &Service{deps: deps, runtime: runtime}
}

// rejectCrossSiteMutation enforces browser same-origin CSRF defense on mutating
// endpoints (Hub CORS defaults allow '*').
func rejectCrossSiteMutation(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" || r.Header.Get("Origin") == "null" {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "cross-site request rejected", nil)
		return true
	}
	return false
}

func (s *Service) requireExperiment(w http.ResponseWriter) bool {
	if !s.deps.ExperimentEnabled() {
		apierr.NotFound(w, "Endpoint")
		return false
	}
	return true
}

func userLoginIdentityID(u principal.UserIdentity) string {
	if au, ok := u.(interface{ LoginIdentityID() string }); ok && au != nil {
		return au.LoginIdentityID()
	}
	return ""
}

func userLoginEmail(u principal.UserIdentity) string {
	if au, ok := u.(interface{ LoginEmail() string }); ok && au != nil {
		return au.LoginEmail()
	}
	return ""
}

func userAuthTime(u principal.UserIdentity) time.Time {
	if au, ok := u.(interface{ AuthTime() time.Time }); ok && au != nil {
		return au.AuthTime()
	}
	return time.Time{}
}

func (s *Service) requireStepUp(w http.ResponseWriter, user principal.UserIdentity, returnTo string) bool {
	authTime := userAuthTime(user)
	now := s.deps.Now()
	if authTime.IsZero() || now.Sub(authTime) > MaxLinkStepUpAge || authTime.After(now.Add(2*time.Minute)) {
		if returnTo == "" {
			returnTo = DefaultRedirectAfter
		}
		reauthURL := "/auth/login?reauth=1&return_to=" + url.QueryEscape(s.safeRedirectPath(returnTo))
		apierr.WriteError(w, http.StatusForbidden, ErrCodeStepUpRequired,
			"recent re-authentication required for this operation",
			map[string]any{"reauthUrl": reauthURL})
		return false
	}
	return true
}

func (s *Service) safeRedirectPath(raw string) string {
	if raw == "" {
		return DefaultRedirectAfter
	}
	p := s.deps.LocalRedirectPath(raw)
	if p == "" || p == "/" {
		return DefaultRedirectAfter
	}
	return p
}

func (s *Service) bindingToView(b *store.ExternalIdentityBinding, currentLoginIdentityID string) IdentityView {
	var lastLogin *time.Time
	if b.LastLoginAt != nil {
		t := b.LastLoginAt.UTC()
		lastLogin = &t
	}
	return IdentityView{
		ID:               b.ID,
		Provider:         b.Provider,
		Email:            b.Email,
		EmailVerified:    b.EmailVerified,
		HostedDomain:     b.HostedDomain,
		DisplayName:      b.DisplayName,
		AvatarURL:        s.deps.SanitizeAvatarURL(b.AvatarURL),
		IsPrimary:        b.IsPrimary,
		IsCurrentSession: currentLoginIdentityID != "" && b.ID == currentLoginIdentityID,
		CreatedAt:        b.CreatedAt.UTC(),
		LastLoginAt:      lastLogin,
	}
}

// ListUserIdentityViews returns the non-federation linked identities for userID.
func (s *Service) ListUserIdentityViews(ctx context.Context, userID, currentLoginIdentityID string) ([]IdentityView, error) {
	bindings, err := s.deps.Store().GetExternalIdentitiesByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	views := make([]IdentityView, 0, len(bindings))
	for _, b := range bindings {
		if b == nil || b.Provider == ProviderFederation {
			continue
		}
		views = append(views, s.bindingToView(b, currentLoginIdentityID))
	}
	return views, nil
}

// HandleListMyIdentities handles GET /api/v1/users/me/identities.
func (s *Service) HandleListMyIdentities(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	user, ok := s.deps.AuthenticatedCaller(w, r)
	if !ok {
		return
	}
	views, err := s.ListUserIdentityViews(r.Context(), user.ID(), userLoginIdentityID(user))
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	allowSelfServiceMerge, allowErr := s.deps.AllowSelfServiceMerge(r.Context())
	if allowErr != nil {
		if log := s.deps.Logger(); log != nil {
			log.ErrorContext(r.Context(), "failed to read allow_self_service_merge setting; failing closed", "error", allowErr)
		}
		// Fail closed to false so the UI hides self-service merge on read errors.
		allowSelfServiceMerge = false
	}
	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, ListIdentitiesResponse{
		Identities:            views,
		AllowSelfServiceMerge: allowSelfServiceMerge,
	})
}

// HandleAdminListIdentities handles GET /api/v1/admin/users/{userId}/identities.
func (s *Service) HandleAdminListIdentities(w http.ResponseWriter, r *http.Request, userID string) {
	if !s.requireExperiment(w) {
		return
	}
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	if _, ok := s.deps.RequireAdminRead(w, r); !ok {
		return
	}
	if _, err := s.deps.Store().GetUser(r.Context(), userID); err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	views, err := s.ListUserIdentityViews(r.Context(), userID, "")
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, ListIdentitiesResponse{Identities: views})
}

// HandleLinkStart handles POST /api/v1/users/me/identities/link/start.
func (s *Service) HandleLinkStart(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user, ok := s.deps.RequireSessionCaller(w, r)
	if !ok {
		return
	}

	now := s.deps.Now()
	if !s.runtime.ipLimiter.Allow(s.deps.ClientIP(r), now) || !s.runtime.userLimiter.Allow(user.ID(), now) {
		apierr.WriteError(w, http.StatusTooManyRequests, ErrCodeRateLimitExceeded, "too many identity link requests; please wait and retry", nil)
		return
	}

	var req LinkStartRequest
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			apierr.BadRequest(w, "invalid request body")
			return
		}
	}
	redirectAfter := s.safeRedirectPath(req.RedirectAfter)

	if !s.requireStepUp(w, user, redirectAfter) {
		return
	}

	ctx := r.Context()
	liveUser, err := s.deps.Store().GetUser(ctx, user.ID())
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if liveUser == nil || liveUser.Status != store.UserStatusActive || !liveUser.IsHumanKind() || s.deps.IsReservedIdentity(liveUser.Email) {
		apierr.Forbidden(w)
		return
	}

	state, err := randomURLSafeToken(32)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	csrfToken, err := randomURLSafeToken(32)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	nonce, err := randomURLSafeToken(32)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	pkceVerifier, err := randomURLSafeToken(32)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	codeChallenge := pkceChallengeS256(pkceVerifier)

	callbackURL := strings.TrimRight(s.deps.WebBaseURL(), "/") + "/auth/link/callback/google"
	authURL, err := s.deps.BuildGoogleLinkAuthURL(callbackURL, state, nonce, codeChallenge)
	if err != nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, ErrCodeOAuthNotConfigured, "Google OAuth is not configured for identity linking", nil)
		return
	}

	// Best-effort sweep of expired challenges so abandoned rows do not retain
	// nonce/pkce_verifier material indefinitely.
	_, _ = s.deps.Store().DeleteExpiredIdentityLinkChallenges(ctx, now)

	challenge := &store.IdentityLinkChallenge{
		StateHash:            sha256Hex(state),
		CSRFCookieHash:       sha256Hex(csrfToken),
		UserID:               liveUser.ID,
		InitiatingIdentityID: userLoginIdentityID(user),
		SessionGeneration:    liveUser.SessionGeneration,
		Purpose:              store.IdentityLinkPurposeLink,
		Provider:             ProviderGoogle,
		Nonce:                nonce,
		PKCEVerifier:         pkceVerifier,
		RedirectAfter:        redirectAfter,
		ExpiresAt:            now.Add(LinkChallengeTTL),
	}
	if err := s.deps.Store().CreateIdentityLinkChallenge(ctx, challenge); err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     LinkCSRFCookieName,
		Value:    csrfToken,
		Path:     LinkCSRFCookiePath,
		MaxAge:   int(LinkChallengeTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.deps.CookieSecure(r),
		SameSite: http.SameSiteLaxMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, LinkStartResponse{AuthorizeURL: authURL})
}

// HandleLinkCallback handles GET /auth/link/callback/google on the WebServer.
func (s *Service) HandleLinkCallback(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}

	// Always clear the single-use CSRF cookie on exit.
	clearCSRFCookie := func() {
		http.SetCookie(w, &http.Cookie{
			Name:     LinkCSRFCookieName,
			Value:    "",
			Path:     LinkCSRFCookiePath,
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   s.deps.CookieSecure(r),
			SameSite: http.SameSiteLaxMode,
		})
	}
	defer clearCSRFCookie()

	w.Header().Set("Cache-Control", "no-store")
	now := s.deps.Now()
	if !s.runtime.ipLimiter.Allow(s.deps.ClientIP(r), now) {
		s.redirectLinkError(w, r, DefaultRedirectAfter, ErrCodeRateLimitExceeded)
		return
	}

	sessUser, ok := s.deps.ActiveWebSessionUser(r)
	if !ok || sessUser.UserID == "" {
		http.Redirect(w, r, "/login?error=session_required", http.StatusFound)
		return
	}
	if !s.runtime.userLimiter.Allow(sessUser.UserID, now) {
		s.redirectLinkError(w, r, DefaultRedirectAfter, ErrCodeRateLimitExceeded)
		return
	}

	q := r.URL.Query()
	if q.Get("error") != "" {
		s.redirectLinkError(w, r, DefaultRedirectAfter, ErrCodeOAuthDenied)
		return
	}
	code := q.Get("code")
	state := q.Get("state")
	csrfCookie, cookieErr := r.Cookie(LinkCSRFCookieName)
	if code == "" || state == "" || cookieErr != nil || csrfCookie == nil || csrfCookie.Value == "" {
		s.redirectLinkError(w, r, DefaultRedirectAfter, ErrCodeInvalidState)
		return
	}

	redirectAfter, linkErr := s.CompleteLink(r.Context(), sessUser, code, state, csrfCookie.Value)
	if linkErr != nil {
		s.redirectLinkError(w, r, redirectAfter, mapLinkErrorCode(linkErr))
		return
	}

	s.redirectLinkSuccess(w, r, redirectAfter)
}

// CompleteLink verifies the single-use challenge, exchanges the PKCE code,
// validates the Google OIDC id_token (including nonce and email_verified),
// enforces D3/SEC-3 domain policy and conflict rules, and links the identity.
// It returns the validated redirect path and any typed error.
func (s *Service) CompleteLink(ctx context.Context, sessUser SessionUser, code, state, csrfToken string) (string, error) {
	now := s.deps.Now()
	ch, err := s.deps.Store().ConsumeIdentityLinkChallenge(
		ctx,
		sha256Hex(state),
		sha256Hex(csrfToken),
		sessUser.UserID,
		store.IdentityLinkPurposeLink,
		now,
	)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DefaultRedirectAfter, ErrInvalidState
		}
		return DefaultRedirectAfter, err
	}
	redirectAfter := s.safeRedirectPath(ch.RedirectAfter)

	liveUser, err := s.deps.Store().GetUser(ctx, sessUser.UserID)
	if err != nil {
		return redirectAfter, err
	}
	if liveUser == nil || liveUser.Status != store.UserStatusActive || !liveUser.IsHumanKind() {
		return redirectAfter, ErrSessionRevoked
	}
	if liveUser.SessionGeneration != ch.SessionGeneration {
		return redirectAfter, ErrSessionRevoked
	}
	initID := ch.InitiatingIdentityID
	if initID == "" {
		initID = sessUser.LoginIdentityID
	}
	if err := verifyInitiatingIdentityExists(ctx, s.deps.Store(), initID, sessUser.UserID); err != nil {
		return redirectAfter, err
	}

	callbackURL := strings.TrimRight(s.deps.WebBaseURL(), "/") + "/auth/link/callback/google"
	idToken, clientID, err := s.deps.ExchangeGoogleCodeWithPKCE(ctx, code, callbackURL, ch.PKCEVerifier)
	if err != nil {
		return redirectAfter, fmt.Errorf("%s: %w", ErrCodeOAuthExchangeFailed, err)
	}

	validated, err := s.deps.ValidateGoogleIDToken(ctx, idToken, []string{clientID})
	if err != nil {
		if errors.Is(err, googleid.ErrGoogleUnverifiedEmail) {
			return redirectAfter, ErrUnverifiedEmail
		}
		return redirectAfter, fmt.Errorf("%s: %w", ErrCodeOAuthExchangeFailed, err)
	}
	if !validated.EmailVerified {
		return redirectAfter, ErrUnverifiedEmail
	}
	if ch.Nonce == "" || subtle.ConstantTimeCompare([]byte(validated.Nonce), []byte(ch.Nonce)) != 1 {
		return redirectAfter, ErrInvalidNonce
	}

	targetEmail := NormalizeEmail(validated.Email)
	if targetEmail == "" {
		return redirectAfter, ErrUnverifiedEmail
	}
	if validated.IsServiceAccount || googleid.IsGoogleServiceAccount(targetEmail) {
		return redirectAfter, ErrServiceAccountNotAllowed
	}
	if s.deps.IsReservedIdentity(targetEmail) {
		return redirectAfter, ErrReservedIdentity
	}
	if isSA, saErr := s.deps.IsRegisteredGCPSA(ctx, targetEmail); saErr != nil {
		return redirectAfter, saErr
	} else if isSA {
		return redirectAfter, ErrServiceAccountNotAllowed
	}

	// D3 / SEC-3: strict domain check against targetEmail ONLY (never
	// inheriting admin_emails bypass from the initiating admin's profile).
	if denial := s.deps.CheckTargetIdentityDomainPolicy(ctx, targetEmail); denial != "" {
		return redirectAfter, ErrUnauthorizedDomain
	}

	sanitizedAvatar := s.deps.SanitizeAvatarURL(validated.AvatarURL)
	normalizedHD := strings.ToLower(strings.TrimSpace(validated.HostedDomain))
	var linkedBindingID string

	txErr := s.deps.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockUserRow(ctx, sessUser.UserID, true); err != nil {
			return err
		}
		lockedUser, err := tx.GetUser(ctx, sessUser.UserID)
		if err != nil {
			return err
		}
		if lockedUser == nil || lockedUser.Status != store.UserStatusActive || !lockedUser.IsHumanKind() {
			return ErrSessionRevoked
		}
		if lockedUser.SessionGeneration != ch.SessionGeneration {
			return ErrSessionRevoked
		}
		if err := verifyInitiatingIdentityExists(ctx, tx, initID, sessUser.UserID); err != nil {
			return err
		}

		// 1. Check subject binding conflict / idempotency.
		existing, err := tx.GetExternalIdentity(ctx, ProviderGoogle, googleid.GoogleCanonicalIssuer, validated.Subject)
		if err == nil && existing != nil {
			if existing.UserID != sessUser.UserID {
				return ErrIdentityAlreadyClaimed
			}
			// Already linked to this same profile: idempotently refresh metadata.
			if existing.Email != targetEmail {
				if err := tx.UpdateExternalIdentityEmail(ctx, existing.ID, targetEmail); err != nil {
					return err
				}
			}
			if err := tx.UpdateExternalIdentityLoginMetadata(ctx, existing.ID, true, normalizedHD, validated.DisplayName, sanitizedAvatar, now); err != nil {
				return err
			}
			linkedBindingID = existing.ID
			_, err = s.deps.SyncUserAdminRoleTx(ctx, tx, lockedUser)
			return err
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}

		// 2. Check email conflicts against other users (unmigrated legacy
		// profiles) and other external_identities rows.
		if otherUser, uErr := tx.GetUserByEmail(ctx, targetEmail); uErr == nil && otherUser != nil && otherUser.ID != sessUser.UserID {
			return ErrIdentityAlreadyClaimed
		} else if uErr != nil && !errors.Is(uErr, store.ErrNotFound) {
			return uErr
		}
		otherBindings, bErr := tx.GetExternalIdentitiesByEmail(ctx, targetEmail)
		if bErr != nil {
			return bErr
		}
		for _, ob := range otherBindings {
			if ob != nil && ob.UserID != sessUser.UserID {
				return ErrIdentityAlreadyClaimed
			}
		}

		// 3. Determine is_primary: true only if the user currently has no
		// primary binding (e.g. legacy unbackfilled user).
		userBindings, err := tx.GetExternalIdentitiesByUserID(ctx, sessUser.UserID)
		if err != nil {
			return err
		}
		hasPrimary := false
		for _, ub := range userBindings {
			if ub != nil && ub.IsPrimary {
				hasPrimary = true
				break
			}
		}

		newID := uuid.New().String()
		binding := &store.ExternalIdentityBinding{
			ID:            newID,
			Provider:      ProviderGoogle,
			Issuer:        googleid.GoogleCanonicalIssuer,
			Subject:       validated.Subject,
			UserID:        sessUser.UserID,
			Email:         targetEmail,
			EmailVerified: true,
			HostedDomain:  normalizedHD,
			DisplayName:   validated.DisplayName,
			AvatarURL:     sanitizedAvatar,
			IsPrimary:     !hasPrimary,
		}
		if err := tx.CreateExternalIdentity(ctx, binding); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return ErrIdentityAlreadyClaimed
			}
			return err
		}
		linkedBindingID = newID

		// Re-evaluate D1 admin_emails in case the newly linked identity
		// promotes this profile to admin.
		_, err = s.deps.SyncUserAdminRoleTx(ctx, tx, lockedUser)
		return err
	})
	if txErr != nil {
		return redirectAfter, txErr
	}

	// Emit audit event post-commit.
	if evt, err := auditevent.BuildUserIdentityLinkedEvent(ctx, auditevent.UserIdentityEventInput{
		TargetUserID: sessUser.UserID,
		Principal:    auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: sessUser.UserID},
	}, auditevent.UserIdentityLinkedPayload{
		TargetUserID:    sessUser.UserID,
		IdentityID:      linkedBindingID,
		Provider:        ProviderGoogle,
		Email:           targetEmail,
		HostedDomain:    normalizedHD,
		LoginIdentityID: sessUser.LoginIdentityID,
		LoginEmail:      sessUser.LoginEmail,
	}); err == nil {
		s.deps.EmitAuditEvent(ctx, evt)
	}

	return redirectAfter, nil
}

// HandleSetPrimary handles PUT /api/v1/users/me/identities/{id}/primary.
func (s *Service) HandleSetPrimary(w http.ResponseWriter, r *http.Request, identityID string) {
	if !s.requireExperiment(w) {
		return
	}
	if r.Method != http.MethodPut {
		apierr.MethodNotAllowed(w, http.MethodPut)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user, ok := s.deps.RequireSessionCaller(w, r)
	if !ok {
		return
	}
	if identityID == "" {
		apierr.BadRequest(w, "identity ID is required")
		return
	}

	ctx := r.Context()
	var (
		updatedTarget *store.ExternalIdentityBinding
		oldPrimaryID  string
		oldEmail      string
		changed       bool
	)

	txErr := s.deps.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockUserRow(ctx, user.ID(), true); err != nil {
			return err
		}
		lockedUser, err := tx.GetUser(ctx, user.ID())
		if err != nil {
			return err
		}
		if lockedUser == nil || lockedUser.Status != store.UserStatusActive || !lockedUser.IsHumanKind() {
			return store.ErrNotFound
		}

		bindings, err := tx.GetExternalIdentitiesByUserID(ctx, user.ID())
		if err != nil {
			return err
		}
		var (
			target     *store.ExternalIdentityBinding
			oldPrimary *store.ExternalIdentityBinding
		)
		for _, b := range bindings {
			if b == nil || b.Provider == ProviderFederation {
				continue
			}
			if b.ID == identityID {
				target = b
			}
			if b.IsPrimary {
				oldPrimary = b
			}
		}
		if target == nil || target.Provider != ProviderGoogle {
			return store.ErrNotFound
		}
		if !target.EmailVerified || NormalizeEmail(target.Email) == "" {
			return ErrUnverifiedEmail
		}

		targetEmail := NormalizeEmail(target.Email)
		oldEmail = lockedUser.Email
		if oldPrimary != nil {
			oldPrimaryID = oldPrimary.ID
		}

		if target.IsPrimary && NormalizeEmail(lockedUser.Email) == targetEmail {
			cp := *target
			updatedTarget = &cp
			return nil
		}

		if oldPrimary != nil && oldPrimary.ID != target.ID {
			if err := tx.SetExternalIdentityPrimary(ctx, oldPrimary.ID, false); err != nil {
				return err
			}
		}
		if !target.IsPrimary {
			if err := tx.SetExternalIdentityPrimary(ctx, target.ID, true); err != nil {
				return err
			}
		}
		lockedUser.Email = targetEmail
		if err := tx.UpdateUser(ctx, lockedUser); err != nil {
			return err
		}

		cp := *target
		cp.IsPrimary = true
		cp.Email = targetEmail
		updatedTarget = &cp
		changed = true
		return nil
	})
	if txErr != nil {
		if errors.Is(txErr, ErrUnverifiedEmail) {
			apierr.WriteError(w, http.StatusBadRequest, ErrCodeUnverifiedEmail, "only verified Google identities can be set as primary", nil)
			return
		}
		apierr.WriteErrorFromErr(w, txErr, "")
		return
	}

	if changed {
		if evt, err := auditevent.BuildUserIdentityPrimaryChangedEvent(ctx, auditevent.UserIdentityEventInput{
			TargetUserID: user.ID(),
			Principal:    auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: user.ID()},
		}, auditevent.UserIdentityPrimaryChangedPayload{
			TargetUserID:    user.ID(),
			OldPrimaryID:    oldPrimaryID,
			NewPrimaryID:    updatedTarget.ID,
			OldEmail:        oldEmail,
			NewEmail:        updatedTarget.Email,
			LoginIdentityID: userLoginIdentityID(user),
			LoginEmail:      userLoginEmail(user),
		}); err == nil {
			s.deps.EmitAuditEvent(ctx, evt)
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, s.bindingToView(updatedTarget, userLoginIdentityID(user)))
}

// HandleUnlinkMyIdentity handles DELETE /api/v1/users/me/identities/{id}.
func (s *Service) HandleUnlinkMyIdentity(w http.ResponseWriter, r *http.Request, identityID string) {
	if !s.requireExperiment(w) {
		return
	}
	if r.Method != http.MethodDelete {
		apierr.MethodNotAllowed(w, http.MethodDelete)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user, ok := s.deps.RequireSessionCaller(w, r)
	if !ok {
		return
	}
	if !s.requireStepUp(w, user, DefaultRedirectAfter) {
		return
	}
	s.handleUnlink(w, r, user, user.ID(), identityID)
}

// HandleAdminUnlinkIdentity handles DELETE /api/v1/admin/users/{userId}/identities/{id}.
func (s *Service) HandleAdminUnlinkIdentity(w http.ResponseWriter, r *http.Request, targetUserID, identityID string) {
	if !s.requireExperiment(w) {
		return
	}
	if r.Method != http.MethodDelete {
		apierr.MethodNotAllowed(w, http.MethodDelete)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	actor, ok := s.deps.RequireAdminUnlink(w, r)
	if !ok {
		return
	}
	s.handleUnlink(w, r, actor, targetUserID, identityID)
}

func (s *Service) handleUnlink(w http.ResponseWriter, r *http.Request, actor principal.UserIdentity, targetUserID, identityID string) {
	if targetUserID == "" || identityID == "" {
		apierr.BadRequest(w, "user ID and identity ID are required")
		return
	}

	var req UnlinkRequest
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			apierr.BadRequest(w, "invalid request body")
			return
		}
	}

	ctx := r.Context()
	var (
		unlinkedBinding *store.ExternalIdentityBinding
		promotedPrimary *store.ExternalIdentityBinding
		oldPrimaryEmail string
		roleDemoted     bool
	)

	txErr := s.deps.Store().WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockUserRow(ctx, targetUserID, true); err != nil {
			return err
		}
		lockedUser, err := tx.GetUser(ctx, targetUserID)
		if err != nil {
			return err
		}
		if lockedUser == nil || lockedUser.Status != store.UserStatusActive || !lockedUser.IsHumanKind() {
			return store.ErrNotFound
		}

		bindings, err := tx.GetExternalIdentitiesByUserID(ctx, targetUserID)
		if err != nil {
			return err
		}
		interactive := make([]*store.ExternalIdentityBinding, 0, len(bindings))
		var target *store.ExternalIdentityBinding
		for _, b := range bindings {
			if b == nil || b.Provider == ProviderFederation {
				continue
			}
			interactive = append(interactive, b)
			if b.ID == identityID {
				target = b
			}
		}
		if target == nil {
			return store.ErrNotFound
		}
		if len(interactive) <= 1 {
			return ErrCannotUnlinkLastIdentity
		}

		if target.IsPrimary {
			if req.NewPrimaryIdentityID == "" {
				return ErrCannotUnlinkPrimaryIdentity
			}
			var replacement *store.ExternalIdentityBinding
			for _, b := range interactive {
				if b.ID == req.NewPrimaryIdentityID && b.ID != target.ID {
					replacement = b
					break
				}
			}
			if replacement == nil || replacement.Provider != ProviderGoogle || !replacement.EmailVerified || NormalizeEmail(replacement.Email) == "" {
				return ErrCannotUnlinkPrimaryIdentity
			}
			oldPrimaryEmail = lockedUser.Email
			if err := tx.SetExternalIdentityPrimary(ctx, target.ID, false); err != nil {
				return err
			}
			if err := tx.SetExternalIdentityPrimary(ctx, replacement.ID, true); err != nil {
				return err
			}
			lockedUser.Email = NormalizeEmail(replacement.Email)
			if err := tx.UpdateUser(ctx, lockedUser); err != nil {
				return err
			}
			cp := *replacement
			cp.IsPrimary = true
			cp.Email = lockedUser.Email
			promotedPrimary = &cp
		}

		if err := tx.DeleteExternalIdentity(ctx, target.ID); err != nil {
			return err
		}
		cp := *target
		unlinkedBinding = &cp

		// Atomic D1 admin_emails re-evaluation across remaining linked identities.
		demoted, err := s.deps.SyncUserAdminRoleTx(ctx, tx, lockedUser)
		if err != nil {
			return err
		}
		roleDemoted = demoted
		return nil
	})
	if txErr != nil {
		switch {
		case errors.Is(txErr, ErrCannotUnlinkLastIdentity):
			apierr.WriteError(w, http.StatusConflict, ErrCodeCannotUnlinkLastIdentity, "cannot unlink the last remaining identity on this profile", nil)
		case errors.Is(txErr, ErrCannotUnlinkPrimaryIdentity):
			apierr.WriteError(w, http.StatusConflict, ErrCodeCannotUnlinkPrimaryIdentity, "cannot unlink the primary identity; promote another identity first or pass newPrimaryIdentityId", nil)
		default:
			apierr.WriteErrorFromErr(w, txErr, "")
		}
		return
	}

	// Post-commit stream & cache invalidation (SEC-4).
	s.deps.PublishIdentityUnlinked(targetUserID, unlinkedBinding.ID)
	s.deps.PublishConduitAuthzChanged(targetUserID)
	if roleDemoted {
		s.deps.InvalidatePooledGroupCacheForUser(targetUserID)
	}

	// Audit events.
	if promotedPrimary != nil {
		if evt, err := auditevent.BuildUserIdentityPrimaryChangedEvent(ctx, auditevent.UserIdentityEventInput{
			TargetUserID: targetUserID,
			Principal:    auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: actor.ID()},
		}, auditevent.UserIdentityPrimaryChangedPayload{
			TargetUserID:    targetUserID,
			OldPrimaryID:    unlinkedBinding.ID,
			NewPrimaryID:    promotedPrimary.ID,
			OldEmail:        oldPrimaryEmail,
			NewEmail:        promotedPrimary.Email,
			LoginIdentityID: userLoginIdentityID(actor),
			LoginEmail:      userLoginEmail(actor),
		}); err == nil {
			s.deps.EmitAuditEvent(ctx, evt)
		}
	}
	if evt, err := auditevent.BuildUserIdentityUnlinkedEvent(ctx, auditevent.UserIdentityEventInput{
		TargetUserID: targetUserID,
		Principal:    auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: actor.ID()},
	}, auditevent.UserIdentityUnlinkedPayload{
		TargetUserID:           targetUserID,
		UnlinkedIdentityID:     unlinkedBinding.ID,
		UnlinkedProvider:       unlinkedBinding.Provider,
		UnlinkedEmail:          unlinkedBinding.Email,
		InvalidatedSessionMode: "unlinked_identity_only",
		LoginIdentityID:        userLoginIdentityID(actor),
		LoginEmail:             userLoginEmail(actor),
	}); err == nil {
		s.deps.EmitAuditEvent(ctx, evt)
	}

	resp := UnlinkResponse{
		UnlinkedIdentityID:        unlinkedBinding.ID,
		RoleDemoted:               roleDemoted,
		CurrentSessionInvalidated: actor.ID() == targetUserID && userLoginIdentityID(actor) == unlinkedBinding.ID,
	}
	if promotedPrimary != nil {
		resp.NewPrimaryIdentityID = promotedPrimary.ID
	}
	w.Header().Set("Cache-Control", "no-store")
	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (s *Service) redirectLinkSuccess(w http.ResponseWriter, r *http.Request, redirectAfter string) {
	u, err := url.Parse(s.safeRedirectPath(redirectAfter))
	if err != nil {
		http.Redirect(w, r, DefaultRedirectAfter+"?linked=success", http.StatusFound)
		return
	}
	q := u.Query()
	q.Set("linked", "success")
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Service) redirectLinkError(w http.ResponseWriter, r *http.Request, redirectAfter, errCode string) {
	u, err := url.Parse(s.safeRedirectPath(redirectAfter))
	if err != nil {
		http.Redirect(w, r, DefaultRedirectAfter+"?link_error="+url.QueryEscape(errCode), http.StatusFound)
		return
	}
	q := u.Query()
	q.Set("link_error", errCode)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func mapLinkErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrIdentityAlreadyClaimed):
		return ErrCodeIdentityAlreadyClaimed
	case errors.Is(err, ErrUnauthorizedDomain):
		return ErrCodeUnauthorizedDomain
	case errors.Is(err, ErrInvalidNonce):
		return ErrCodeInvalidNonce
	case errors.Is(err, ErrUnverifiedEmail):
		return ErrCodeUnverifiedEmail
	case errors.Is(err, ErrServiceAccountNotAllowed):
		return ErrCodeServiceAccountNotAllowed
	case errors.Is(err, ErrReservedIdentity):
		return ErrCodeReservedIdentity
	case errors.Is(err, ErrSessionRevoked):
		return ErrCodeSessionRevoked
	case errors.Is(err, ErrInvalidState):
		return ErrCodeInvalidState
	default:
		return ErrCodeOAuthExchangeFailed
	}
}

func verifyInitiatingIdentityExists(ctx context.Context, st store.Store, initID, userID string) error {
	if initID == "" {
		return nil
	}
	binding, err := st.GetExternalIdentityByID(ctx, initID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrSessionRevoked
		}
		return err
	}
	if binding == nil || binding.UserID != userID {
		return ErrSessionRevoked
	}
	return nil
}

func randomURLSafeToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func pkceChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
