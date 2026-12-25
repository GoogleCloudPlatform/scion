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
	"log/slog"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// GoogleIdentityResolver — resolves a validated Google identity to a local Hub
// user via the external identity binding system.
//
// Extracted from ge_exchange.go so the GE credential-exchange
// endpoint and the external-bearer authentication path (auth_external_bearer.go)
// share exactly one resolution/provisioning/suspension code path. Both must
// reach identical decisions for the same Google identity during the soak
// between the two mechanisms.
// ---------------------------------------------------------------------------

var (
	errBindingConflict       = errors.New("external identity binding conflicts with existing user")
	errAmbiguousLinkage      = errors.New("ambiguous email-to-user linkage")
	errNonAuthoritativeEmail = errors.New("email domain not authoritative for automatic linkage")
)

// ResolvePolicy carries per-request policy decisions that Resolve needs but
// cannot infer from the validated identity alone.
type ResolvePolicy struct {
	// PreAuthorized skips the Hub sign-in policy (the injected authorize func)
	// for first-time provisioning. Set ONLY for service accounts admitted by
	// allowed_gcp_projects: the project allowlist IS the authorization decision.
	// It never bypasses the suspension check on an already-bound user — that
	// check runs unconditionally in Resolve/resolveAfterConflict.
	PreAuthorized bool

	// DisallowServiceAccounts refuses *.gserviceaccount.com identities on both
	// existing-binding resolution and first-time bootstrap. Interactive OAuth
	// callers always set this to true.
	DisallowServiceAccounts bool
}

// GoogleIdentityResolver resolves a validated Google identity (see
// google_credential_validator.go) to a local Hub user, applying:
//   - Sub-bound identity: (provider=google, issuer, sub) -> user, so an email
//     change or a recycled email does not move the account.
//   - Authoritative-domain bootstrap: a first-time link by email happens only
//     for Gmail, matching Workspace hd, or a Google service-account email
//     (Google controls gserviceaccount.com).
//   - The Hub sign-in policy (authorize) and role assignment (roleFor) for
//     newly provisioned users, matching interactive OAuth.
//   - The same live sign-in policy and account-state handling (suspension,
//     authorization unless PreAuthorized, invited activation, role/grant
//     sync) for every existing record too, on every call — no cache, so a
//     suspension or policy change takes effect on the very next request.
type GoogleIdentityResolver struct {
	users     store.UserStore
	extIDs    store.ExternalIdentityStore
	authorize func(ctx context.Context, email string) bool
	roleFor   func(ctx context.Context, email string) string
	log       *slog.Logger

	// signInDenial, when set via SetSignInDenial, is the code-returning
	// form of authorize (authorize is derived from it). It lets the
	// existing-record branches record the decision's denial code in the
	// audit entry without evaluating the policy again. Nil by default.
	signInDenial func(ctx context.Context, email string) string

	// platformAuthSA is the configured platform/transport auth service
	// account email, if any. Set via SetPlatformAuthSA after construction
	// (server.go wires it from the same Server field used by
	// provisionUser). Empty by default, which leaves the check in Resolve
	// inert — safe for the many existing callers that construct a resolver
	// directly without setting it.
	platformAuthSA string

	// driverPrincipals is the hub's auth.proxy.driverPrincipals set
	// (ptone/scion#4240, phase WS2), set via SetDriverPrincipals. Resolve
	// never resolves or provisions a user for a driver principal. Empty by
	// default, which leaves the check inert.
	driverPrincipals driverPrincipalSet

	// orphanUserCleanup, when set via SetOrphanUserCleanup, is the guarded
	// delete of a provisioned user that lost the binding race. Nil uses
	// the fallback in cleanupProvisionedUser.
	orphanUserCleanup func(ctx context.Context, userID string) (bool, error)

	// policyDeps carries the additional server-config-derived callbacks
	// (role assignment, super-admin binding, grant sync, audit) that
	// applyLiveSignInPolicy uses to give an existing record found by email
	// the same account-state handling as interactive login. Set via
	// SetSignInPolicyDeps (server.go wires it from the same Server methods
	// provisionUser uses). Zero value is safe: every field except authorize
	// degrades to a no-op, and authorize/suspension are always enforced
	// directly from r.authorize regardless of whether this is set — see
	// Resolve's email-match branch.
	policyDeps signInPolicyDeps
}

// SetSignInPolicyDeps wires every existing-record branch of Resolve (bound
// identity, email match, and the unique-email collision handback) to the
// same live sign-in policy and account-state handling that interactive
// login uses (see applyLiveSignInPolicy), so a pre-existing record picked up
// by this resolver cannot drift from login's behavior. Optional: the
// sign-in policy check (authorize) and suspension enforcement apply
// unconditionally either way (see liveSignInPolicyDeps); this only fills in
// role assignment, super-admin binding, grant sync, and audit — the many
// callers that construct a resolver without server-config wiring keep
// working with those left as no-ops.
func (r *GoogleIdentityResolver) SetSignInPolicyDeps(deps signInPolicyDeps) {
	r.policyDeps = deps
}

// SetSignInDenial replaces the resolver's sign-in policy check with deny,
// which returns "" when email may sign in, otherwise the denial code (see
// checkSignInDenial). authorize is derived from deny, so both forms of the
// check always agree. Typically (*Server).signInDenial.
func (r *GoogleIdentityResolver) SetSignInDenial(deny func(ctx context.Context, email string) string) {
	if deny == nil {
		return
	}
	r.signInDenial = deny
	r.authorize = func(ctx context.Context, email string) bool {
		return deny(ctx, email) == ""
	}
}

// liveSignInPolicyDeps returns r.policyDeps with the fields that must never
// silently depend on SetSignInPolicyDeps having been called: authorize and
// signInDenial (always the resolver's own configured check) and
// UpdateUser (defaults to r.users.UpdateUser, since persisting a state
// transition like invited -> active must not depend on optional wiring).
// Used by every existing-record branch of Resolve.
func (r *GoogleIdentityResolver) liveSignInPolicyDeps() signInPolicyDeps {
	deps := r.policyDeps
	deps.authorize = r.authorize
	deps.signInDenial = r.signInDenial
	if deps.withTx == nil {
		if txer, ok := r.users.(interface {
			WithTx(context.Context, func(store.Store) error) error
		}); ok {
			deps.withTx = txer.WithTx
		}
	}
	if deps.UpdateUser == nil {
		deps.UpdateUser = r.users.UpdateUser
	}
	return deps
}

// SetPlatformAuthSA records the hub's configured platform/transport auth
// service account so Resolve can refuse to resolve or provision a user for
// that identity. Resolve is the single resolution entry point shared by two
// callers with different service-account handling: the GE exchange endpoint
// rejects every service-account credential itself before Resolve is reached
// (ge_exchange.go's Step 1.5), so here this check duplicates that existing
// rejection; the external-bearer path admits a service-account identity
// whose GCP project is on its allowed_gcp_projects list, so on that path
// this check is the one that applies. It is narrow — a backstop for the one
// configured identity, not a general service-account gate.
func (r *GoogleIdentityResolver) SetPlatformAuthSA(email string) {
	r.platformAuthSA = email
}

// SetDriverPrincipals records the hub's proxy driver principals (WS2) so
// Resolve refuses to resolve or provision a user for one: a driver
// principal is a transport for test identity web sessions, never a user.
// Resolve is the one resolution entry point of both Google identity paths
// (the external-bearer path and the GE exchange endpoint), so this single
// check covers both.
func (r *GoogleIdentityResolver) SetDriverPrincipals(drivers driverPrincipalSet) {
	r.driverPrincipals = drivers
}

// SetOrphanUserCleanup sets the guarded cleanup Resolve uses for a user
// row it provisioned and then lost to a concurrent binding of the same
// subject (cleanupProvisionedUser). server.go wires
// Server.cleanupOrphanedProvisionedUser, which deletes the row in a
// transaction only while nothing depends on it. Nil keeps the fallback.
func (r *GoogleIdentityResolver) SetOrphanUserCleanup(fn func(ctx context.Context, userID string) (bool, error)) {
	r.orphanUserCleanup = fn
}

// cleanupProvisionedUser removes the user row Resolve provisioned when the
// binding race went to a different user. The row normally has nothing
// attached, but a concurrent sign-in by another subject presenting the same
// email can bind to it and act through it before this runs
// (ptone/scion#2143), so the delete is guarded: with orphanUserCleanup set,
// that transaction locks the row, keeps it if it gained an external
// identity binding, a role binding, an agent or a delegation, and
// otherwise deactivates the edges it delegated and deletes it. Without it
// (resolvers built directly, as in tests), the row is kept when it gained
// an external identity binding and deleted otherwise. Failures are logged;
// the startup sweeps are the backstop for anything left behind.
func (r *GoogleIdentityResolver) cleanupProvisionedUser(ctx context.Context, userID string) {
	if r.orphanUserCleanup != nil {
		deleted, err := r.orphanUserCleanup(ctx, userID)
		switch {
		case err != nil:
			r.log.Warn("google identity resolver: failed to clean up orphaned user after conflict",
				"user_id", userID, "error", err)
		case !deleted:
			r.log.Warn("google identity resolver: kept a provisioned user that lost the binding race, because something depends on it",
				"user_id", userID)
		}
		return
	}
	bindings, err := r.extIDs.GetExternalIdentitiesByUserID(ctx, userID)
	if err != nil {
		r.log.Warn("google identity resolver: failed to check orphaned user bindings; keeping it",
			"user_id", userID, "error", err)
		return
	}
	if len(bindings) > 0 {
		r.log.Warn("google identity resolver: kept a provisioned user that lost the binding race, because it is bound",
			"user_id", userID)
		return
	}
	// No group-membership cleanup is needed: the user was provisioned just
	// before and has no memberships; the startup orphan sweep is the
	// backstop (ptone/scion#2769).
	if err := r.users.DeleteUser(ctx, userID); err != nil {
		r.log.Warn("google identity resolver: failed to clean up orphaned user after conflict",
			"user_id", userID, "error", err)
	}
}

// NewGoogleIdentityResolver creates a GoogleIdentityResolver.
//
// authorize implements the Hub sign-in policy (domain restriction, invite-only,
// admin bypass) — typically (*Server).isUserAuthorized. roleFor assigns the
// role for newly-provisioned users (honouring admin_emails) — typically
// func(ctx, email) string { return srv.getUserRole(ctx, email, "", "") }.
// Both default to safe fail-closed/fail-plain behavior when nil, so tests that
// don't exercise those paths can omit them.
func NewGoogleIdentityResolver(
	users store.UserStore,
	extIDs store.ExternalIdentityStore,
	authorize func(ctx context.Context, email string) bool,
	roleFor func(ctx context.Context, email string) string,
	log *slog.Logger,
) *GoogleIdentityResolver {
	if authorize == nil {
		// Fail closed: no policy means no provisioning.
		authorize = func(ctx context.Context, email string) bool { return false }
	}
	if roleFor == nil {
		roleFor = func(ctx context.Context, email string) string { return "member" }
	}
	if log == nil {
		log = slog.Default()
	}
	return &GoogleIdentityResolver{
		users:     users,
		extIDs:    extIDs,
		authorize: authorize,
		roleFor:   roleFor,
		log:       log,
	}
}

// Resolve resolves a validated Google identity to a local Hub user.
func (r *GoogleIdentityResolver) Resolve(ctx context.Context, identity *ValidatedGoogleIdentity, policy ResolvePolicy) (*store.User, error) {
	user, _, err := r.ResolveWithBinding(ctx, identity, policy)
	return user, err
}

// ResolveWithBinding resolves a validated Google identity to a local Hub user
// and its external_identities binding. The flow is:
//
//  1. Look up existing binding by (provider, canonical issuer, sub).
//  2. If found: verify the bound user exists, apply the live sign-in policy
//     and account-state handling (suspension, merged/non-eligible refusal,
//     authorization unless PreAuthorized, invited activation, role/grant
//     sync), update email if changed (updating users.email only when the
//     binding is primary). Return the user and binding.
//  3. If not found: attempt first-time bootstrap via email, guarded by the
//     authoritative email domain requirement, and apply the same policy and
//     account-state handling to the matched record.
//  4. Create atomic binding and return user and binding.
func (r *GoogleIdentityResolver) ResolveWithBinding(ctx context.Context, identity *ValidatedGoogleIdentity, policy ResolvePolicy) (*store.User, *store.ExternalIdentityBinding, error) {
	if identity == nil {
		// A GoogleCredentialValidator that returns (nil, nil) is a contract
		// violation, not a verification failure — return a generic error
		// rather than reaching the nil pointer dereference on identity.Issuer
		// below. Both callers (ge_exchange.go and auth_external_bearer.go)
		// already map an unrecognized Resolve error to a 5xx, not the 4xx
		// arms reserved for the named sentinels below.
		return nil, nil, fmt.Errorf("google identity resolver: no identity to resolve")
	}

	// See isReservedPlatformIdentity: every path that provisions a user or
	// mints/re-mints a hub token checks this. See SetPlatformAuthSA for how
	// the two callers of Resolve differ in whether this duplicates an
	// existing rejection or is the applicable check.
	// The platform service account and the proxy driver principals (WS2)
	// are transport identities, never users.
	if r.isTransportIdentity(identity.Email) {
		return nil, nil, ErrAccessDenied
	}
	// The reserved test-identity domain is never provisioned or resolved
	// here: test identities authenticate only with their own hub token.
	if isReservedTestIdentityEmail(identity.Email) {
		return nil, nil, ErrAccessDenied
	}
	if policy.DisallowServiceAccounts && isGoogleServiceAccount(identity.Email) {
		return nil, nil, ErrAccessDenied
	}

	canonicalIssuer := canonicalizeGoogleIssuer(identity.Issuer)
	normalizedHD := strings.ToLower(strings.TrimSpace(identity.HostedDomain))

	// Step 1: Look up existing binding.
	binding, err := r.extIDs.GetExternalIdentity(ctx, "google", canonicalIssuer, identity.Subject)
	if err == nil {
		// Binding exists — verify the bound user. Suspension and non-eligible
		// statuses (including merged) are always enforced here, regardless of
		// policy.PreAuthorized.
		user, err := r.users.GetUser(ctx, binding.UserID)
		if err != nil {
			r.log.Error("google identity resolver: bound user not found",
				"binding_id", binding.ID,
				"user_id", binding.UserID,
				"sub", identity.Subject)
			return nil, nil, fmt.Errorf("bound user not found: %w", err)
		}
		if user == nil {
			return nil, nil, fmt.Errorf("google identity resolver: bound user record is nil")
		}

		if user.Status == store.UserStatusSuspended {
			return nil, nil, ErrUserSuspended
		}
		if user.Status != store.UserStatusActive && user.Status != store.UserStatusInvited {
			return nil, nil, ErrAccessDenied
		}
		if !user.IsHumanKind() || isReservedTestIdentityEmail(user.Email) {
			return nil, nil, ErrAccessDenied
		}

		// Email drift: the presented email no longer matches the binding's
		// recorded email (informational, never relinks the subject-bound
		// identity). Update users.email ONLY when this binding is primary
		// (or for legacy un-backfilled single-binding rows whose email still
		// matches users.email and where no other primary exists). The binding's
		// own record of the email is updated further down, only after the
		// policy call succeeds: on denial neither the binding nor the profile
		// email may change.
		normalizedEmail := strings.ToLower(identity.Email)
		bindingEmailStale := strings.ToLower(binding.Email) != normalizedEmail
		callerChangedEmail := false
		if bindingEmailStale && (binding.IsPrimary || strings.EqualFold(user.Email, binding.Email)) {
			// If binding.IsPrimary is false (e.g. a legacy un-backfilled row),
			// double-check that no OTHER binding for this user is primary before
			// touching users.email.
			canUpdateUserEmail := binding.IsPrimary
			if !canUpdateUserEmail {
				if allBindings, listErr := r.extIDs.GetExternalIdentitiesByUserID(ctx, user.ID); listErr == nil {
					otherPrimary := false
					for _, eb := range allBindings {
						if eb.ID != binding.ID && eb.IsPrimary {
							otherPrimary = true
							break
						}
					}
					canUpdateUserEmail = !otherPrimary
				}
			}
			if canUpdateUserEmail {
				user.Email = normalizedEmail
				callerChangedEmail = true
			}
		}

		user, err = applyLiveSignInPolicy(ctx, r.liveSignInPolicyDeps(), user, identity.DisplayName, identity.AvatarURL, policy.PreAuthorized, signInPolicyPersistOpts{
			CallerChanged: callerChangedEmail,
			LoginEmail:    normalizedEmail,
		})
		if err != nil {
			return nil, nil, err
		}

		if bindingEmailStale {
			r.log.Info("google identity resolver: updating binding email",
				"sub", identity.Subject, "user_id", user.ID)
			_ = r.extIDs.UpdateExternalIdentityEmail(ctx, binding.ID, normalizedEmail)
			binding.Email = normalizedEmail
		}
		const lastLoginRefreshInterval = time.Hour
		now := time.Now().UTC().Truncate(time.Microsecond)
		sanitizedAvatar := sanitizeAvatarURL(identity.AvatarURL)
		lastLoginStale := binding.LastLoginAt == nil || now.Sub(*binding.LastLoginAt) > lastLoginRefreshInterval
		if !binding.EmailVerified ||
			lastLoginStale ||
			(normalizedHD != "" && binding.HostedDomain != normalizedHD) ||
			(identity.DisplayName != "" && binding.DisplayName == "") ||
			(sanitizedAvatar != "" && binding.AvatarURL == "") {
			binding.EmailVerified = true
			hdUpdate := ""
			if normalizedHD != "" {
				binding.HostedDomain = normalizedHD
				hdUpdate = normalizedHD
			}
			dnUpdate := ""
			if identity.DisplayName != "" && binding.DisplayName == "" {
				binding.DisplayName = identity.DisplayName
				dnUpdate = identity.DisplayName
			}
			avUpdate := ""
			if sanitizedAvatar != "" && binding.AvatarURL == "" {
				binding.AvatarURL = sanitizedAvatar
				avUpdate = sanitizedAvatar
			}
			binding.LastLoginAt = &now
			if updErr := r.extIDs.UpdateExternalIdentityLoginMetadata(ctx, binding.ID, true, hdUpdate, dnUpdate, avUpdate, now); updErr != nil {
				r.log.Warn("google identity resolver: failed to refresh login metadata",
					"binding_id", binding.ID, "user_id", user.ID, "error", updErr)
			}
		}

		return user, binding, nil
	}

	// A binding-lookup fault that is not "no such binding" must not be
	// silently treated as "no binding": that would let a transient store
	// error either provision a duplicate user or (for a non-authoritative
	// email) surface as 403 instead of the store fault it actually is. Only
	// store.ErrNotFound means "no binding exists yet".
	if !errors.Is(err, store.ErrNotFound) {
		r.log.Error("google identity resolver: external identity lookup failed",
			"sub", identity.Subject, "error", err)
		return nil, nil, fmt.Errorf("check external identity binding: %w", err)
	}

	// Step 2: No existing binding — attempt first-time bootstrap.
	// Automatic bootstrap only for authoritative email domains: Gmail,
	// verified Workspace hd, or (when service accounts are allowed) a Google
	// service-account email.
	authoritative := isAuthoritativeEmailDomain(identity.Email, identity.HostedDomain) ||
		(!policy.DisallowServiceAccounts && isGoogleServiceAccount(identity.Email))
	if !authoritative {
		r.log.Warn("google identity resolver: non-authoritative email, cannot auto-link",
			"hd", identity.HostedDomain,
			"sub", identity.Subject)
		return nil, nil, errNonAuthoritativeEmail
	}

	// Look up existing user by email.
	normalizedEmail := strings.ToLower(identity.Email)
	existingUser, err := r.users.GetUserByEmail(ctx, normalizedEmail)
	if err == nil {
		if existingUser == nil {
			return nil, nil, fmt.Errorf("google identity resolver: existing user record is nil")
		}
		// Found a user by email. Verify no conflicting binding exists.
		// The store returns an empty slice and a nil error for a user with
		// no bindings, so every non-nil error, store.ErrNotFound included,
		// is returned and no binding is created.
		existingBindings, listErr := r.extIDs.GetExternalIdentitiesByUserID(ctx, existingUser.ID)
		if listErr != nil {
			r.log.Error("google identity resolver: existing identities lookup failed",
				"sub", identity.Subject, "user_id", existingUser.ID, "error", listErr)
			return nil, nil, fmt.Errorf("look up existing identities for user: %w", listErr)
		}
		hasPrimary := false
		for _, eb := range existingBindings {
			if eb.IsPrimary {
				hasPrimary = true
			}
			if eb.Provider == "google" && eb.Issuer == canonicalIssuer && eb.Subject != identity.Subject {
				// Another Google subject is already bound to this user.
				r.log.Error("google identity resolver: conflicting Google binding",
					"existing_sub", eb.Subject,
					"new_sub", identity.Subject,
					"user_id", existingUser.ID)
				return nil, nil, errBindingConflict
			}
		}

		// Apply the same live sign-in policy and account-state handling
		// every sign-in path shares (see applyLiveSignInPolicy): suspension,
		// merged/non-eligible refusal, the live access policy (unless
		// PreAuthorized), invited-record activation, and role/grant sync.
		// On denial, no identity link is created for this sign-in.
		existingUser, err = applyLiveSignInPolicy(ctx, r.liveSignInPolicyDeps(), existingUser, identity.DisplayName, identity.AvatarURL, policy.PreAuthorized, signInPolicyPersistOpts{
			AlwaysPersist: true,
			LoginEmail:    normalizedEmail,
		})
		if err != nil {
			return nil, nil, err
		}

		// Create the binding atomically. If a concurrent resolution already
		// created it (unique constraint violation), fall back to the winner's
		// binding — this is the conflict-safe race-resolution path.
		now := time.Now().UTC().Truncate(time.Microsecond)
		newBinding := &ExternalIdentityBinding{
			ID:            uuid.New().String(),
			Provider:      "google",
			Issuer:        canonicalIssuer,
			Subject:       identity.Subject,
			UserID:        existingUser.ID,
			Email:         normalizedEmail,
			EmailVerified: true,
			HostedDomain:  normalizedHD,
			DisplayName:   identity.DisplayName,
			AvatarURL:     sanitizeAvatarURL(identity.AvatarURL),
			IsPrimary:     !hasPrimary,
			LastLoginAt:   &now,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := r.extIDs.CreateExternalIdentity(ctx, newBinding); err != nil {
			return r.resolveAfterConflict(ctx, canonicalIssuer, identity, existingUser.ID, err)
		}

		r.log.Info("google identity resolver: created new binding for existing user",
			"sub", identity.Subject,
			"user_id", existingUser.ID)
		return existingUser, newBinding, nil
	}

	// As with the binding lookup above, only store.ErrNotFound means "no
	// user with this email exists". Any other store error is returned, so
	// sign-in does not continue into new-user provisioning.
	if !errors.Is(err, store.ErrNotFound) {
		r.log.Error("google identity resolver: user lookup by email failed",
			"sub", identity.Subject, "error", err)
		return nil, nil, fmt.Errorf("look up user by email: %w", err)
	}

	// Prevent provisioning a duplicate profile when normalizedEmail is already
	// bound as a secondary verified Google email on another user's external
	// identity (ptone/scion#12661, SEC-8).
	secondaryBindings, secErr := r.extIDs.GetExternalIdentitiesByEmail(ctx, normalizedEmail)
	if secErr != nil {
		r.log.Error("google identity resolver: secondary email lookup failed",
			"sub", identity.Subject, "error", secErr)
		return nil, nil, fmt.Errorf("check secondary email bindings: %w", secErr)
	}
	for _, sb := range secondaryBindings {
		if sb != nil && sb.Provider == "google" && sb.EmailVerified {
			r.log.Error("google identity resolver: email already bound to another subject",
				"existing_sub", sb.Subject,
				"new_sub", identity.Subject,
				"user_id", sb.UserID)
			return nil, nil, errBindingConflict
		}
	}

	// No existing user by email — provision a new user through the normal path.
	// This requires the same authorization checks as regular login, unless
	// policy.PreAuthorized (service accounts admitted by allowed_gcp_projects).
	//
	// provisionNewUser may return an existing user instead of a newly created
	// one when a concurrent resolution wins the unique-email race. The
	// provisioned flag distinguishes the two cases for orphan cleanup below.
	user, provisioned, err := r.provisionNewUser(ctx, identity, policy)
	if err != nil {
		return nil, nil, err
	}

	// Create the binding. If a concurrent resolution already created it
	// (unique constraint violation), resolve via the winning binding and
	// clean up the orphaned user only if we actually provisioned a NEW user
	// that differs from the winner's user.
	now := time.Now().UTC().Truncate(time.Microsecond)
	newBinding := &ExternalIdentityBinding{
		ID:            uuid.New().String(),
		Provider:      "google",
		Issuer:        canonicalIssuer,
		Subject:       identity.Subject,
		UserID:        user.ID,
		Email:         normalizedEmail,
		EmailVerified: true,
		HostedDomain:  normalizedHD,
		DisplayName:   identity.DisplayName,
		AvatarURL:     sanitizeAvatarURL(identity.AvatarURL),
		IsPrimary:     true,
		LastLoginAt:   &now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := r.extIDs.CreateExternalIdentity(ctx, newBinding); err != nil {
		winner, winnerBinding, resolveErr := r.resolveAfterConflict(ctx, canonicalIssuer, identity, "", err)
		// Orphan cleanup: only delete if we provisioned a new user AND the
		// winner resolved to a different user. When all concurrent resolutions
		// converge on the same user (via email-collision resolution), the
		// user is NOT an orphan even if we lose the binding race.
		if provisioned && resolveErr == nil && winner != nil && winner.ID != user.ID {
			r.cleanupProvisionedUser(ctx, user.ID)
		}
		return winner, winnerBinding, resolveErr
	}

	return user, newBinding, nil
}

// resolveAfterConflict handles the case where CreateExternalIdentity failed
// due to a unique constraint violation (race between concurrent resolutions).
// It looks up the winning binding and resolves to the winner's user.
//
// If expectedUserID is non-empty (linking to an existing user), the winner's
// binding must point to the same user — otherwise it fails closed with
// errBindingConflict to prevent silently adopting a mismatched user.
func (r *GoogleIdentityResolver) resolveAfterConflict(ctx context.Context, canonicalIssuer string, identity *ValidatedGoogleIdentity, expectedUserID string, createErr error) (*store.User, *store.ExternalIdentityBinding, error) {
	// Retry by looking up the binding the winner created.
	winner, err := r.extIDs.GetExternalIdentity(ctx, "google", canonicalIssuer, identity.Subject)
	if err != nil {
		// Binding still not found: this was a genuine error, not a race.
		r.log.Error("google identity resolver: binding creation failed and no winning binding found",
			"create_error", createErr, "lookup_error", err, "sub", identity.Subject)
		return nil, nil, fmt.Errorf("failed to create identity binding: %w", createErr)
	}

	// If we expected a specific user (existing-user linkage path), validate
	// the winner bound to the same user. Fail closed otherwise.
	if expectedUserID != "" && winner.UserID != expectedUserID {
		r.log.Error("google identity resolver: conflict resolution mismatch — winner bound to different user",
			"expected_user_id", expectedUserID, "winner_user_id", winner.UserID,
			"sub", identity.Subject)
		return nil, nil, errBindingConflict
	}

	// Found the winner's binding — resolve to the winner's user.
	user, err := r.users.GetUser(ctx, winner.UserID)
	if err != nil {
		return nil, nil, fmt.Errorf("bound user not found after conflict resolution: %w", err)
	}
	if user == nil {
		return nil, nil, fmt.Errorf("google identity resolver: resolved user record is nil")
	}
	if user.Status == store.UserStatusSuspended {
		return nil, nil, ErrUserSuspended
	}
	if user.Status != store.UserStatusActive && user.Status != store.UserStatusInvited {
		return nil, nil, ErrAccessDenied
	}

	r.log.Info("google identity resolver: resolved to existing binding after race",
		"sub", identity.Subject, "user_id", user.ID)
	return user, winner, nil
}

// provisionNewUser creates a new user via the normal Hub provisioning path.
// Enforces the same domain/invite/allow-registration policy as the normal
// Hub login flow via the injected authorize func, UNLESS policy.PreAuthorized
// is set (service accounts admitted by allowed_gcp_projects: the project
// allowlist is itself the authorization decision). PreAuthorized never
// bypasses suspension checks — those happen in Resolve/resolveAfterConflict on
// every call, not just at provisioning time.
//
// Returns (user, true, nil) when a new user was created, or
// (winner, false, nil) when CreateUser lost a unique-email race and the
// winning user was found. The caller uses the provisioned flag to decide
// whether orphan cleanup is appropriate.
//
// When CreateUser fails with a unique-email constraint violation (concurrent
// resolution race), re-queries by normalized email. If the winning user is
// found and passes suspension checks, returns the winner with
// provisioned=false; otherwise returns the original create error to fail
// closed.
func (r *GoogleIdentityResolver) provisionNewUser(ctx context.Context, identity *ValidatedGoogleIdentity, policy ResolvePolicy) (user *store.User, provisioned bool, err error) {
	normalizedEmail := strings.ToLower(identity.Email)

	if policy.PreAuthorized {
		r.log.Info("google identity resolver: bypassing sign-in policy for pre-authorized principal",
			"sub", identity.Subject, "reason", "allowed_gcp_projects")
	} else if !r.authorize(ctx, normalizedEmail) {
		r.log.Warn("google identity resolver: user not authorized for auto-provisioning",
			"sub", identity.Subject)
		// Same audit record as the existing-record branches (auditDenied in
		// applyLiveSignInPolicy). The decision above stands; the code is
		// read only for the audit reason, and "" makes the reason follow
		// the access mode.
		if r.policyDeps.auditDenied != nil {
			denial := ""
			if r.signInDenial != nil {
				denial = r.signInDenial(ctx, normalizedEmail)
			}
			r.policyDeps.auditDenied(ctx, normalizedEmail, denial)
		}
		return nil, false, fmt.Errorf("%w: user not authorized for auto-provisioning", ErrAccessDenied)
	}

	newUser := &store.User{
		ID:          uuid.New().String(),
		Email:       normalizedEmail,
		DisplayName: identity.DisplayName,
		AvatarURL:   sanitizeAvatarURL(identity.AvatarURL),
		Role:        r.roleFor(ctx, normalizedEmail),
		Status:      store.UserStatusActive,
		Created:     time.Now(),
		LastLogin:   time.Now(),
	}

	if createErr := r.users.CreateUser(ctx, newUser); createErr != nil {
		// Unique-email collision: another concurrent resolution won the race
		// and created the user first. Re-query by email to find the winner.
		if errors.Is(createErr, store.ErrAlreadyExists) {
			winner, lookupErr := r.users.GetUserByEmail(ctx, normalizedEmail)
			if lookupErr != nil {
				// No winner found — return the original create error (fail closed).
				r.log.Error("google identity resolver: user creation conflict but no winner found",
					"create_error", createErr, "lookup_error", lookupErr)
				return nil, false, fmt.Errorf("create user: %w", createErr)
			}
			// The winner handback is policy-checked too, exactly like every
			// other existing-record path (see applyLiveSignInPolicy): the
			// winner is itself an existing record now, not a fresh
			// provision, even though this call started out provisioning one.
			winner, policyErr := applyLiveSignInPolicy(ctx, r.liveSignInPolicyDeps(), winner, identity.DisplayName, identity.AvatarURL, policy.PreAuthorized, signInPolicyPersistOpts{AlwaysPersist: true})
			if policyErr != nil {
				return nil, false, policyErr
			}
			r.log.Info("google identity resolver: resolved to existing user after email collision",
				"winner_user_id", winner.ID,
				"sub", identity.Subject)
			return winner, false, nil
		}
		return nil, false, fmt.Errorf("create user: %w", createErr)
	}

	if newUser.Role == store.UserRoleAdmin && r.policyDeps.ensureSuperAdminBinding != nil {
		r.policyDeps.ensureSuperAdminBinding(ctx, newUser.ID)
	}
	if r.policyDeps.applyDefaultGrants != nil {
		if err := r.policyDeps.applyDefaultGrants(ctx, newUser.ID, newUser.Role); err != nil {
			r.log.Warn("google identity resolver: failed to apply default user role grants",
				"user_id", newUser.ID, "role", newUser.Role, "error", err)
		}
	} else if r.policyDeps.syncGrants != nil {
		if err := r.policyDeps.syncGrants(ctx, newUser.ID, newUser.Role); err != nil {
			r.log.Warn("google identity resolver: failed to sync hub role grants",
				"user_id", newUser.ID, "role", newUser.Role, "error", err)
		}
	}

	r.log.Info("google identity resolver: provisioned new user",
		"user_id", newUser.ID,
		"role", newUser.Role,
		"sub", identity.Subject)

	return newUser, true, nil
}
