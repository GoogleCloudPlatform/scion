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
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// authorizedDomainsKey is the koanf path of the sign-in domain list.
const authorizedDomainsKey = "server.auth.authorized_domains"

// adminEmailsKey is the koanf path of the hub admin email list.
const adminEmailsKey = "server.hub.admin_emails"

// serviceAccountAdminEmailsMessage is the message of the save-time refusal
// when server.hub.admin_emails contains a Google service account address.
// It names the field and no specific email or domain.
const serviceAccountAdminEmailsMessage = "server.hub.admin_emails cannot include Google service accounts (*.gserviceaccount.com); " +
	"service accounts are excluded from admin_emails promotion. To grant an automation principal admin access, " +
	"let it sign in once and promote the user via Admin > Users, PATCH /api/v1/users/{id}, or `scion admin promote`."

// authorizedDomainsPinnedReason is the skipped reason of a saved
// authorized_domains on a node whose SCION_SERVER_* variable pins the list.
const authorizedDomainsPinnedReason = "Saved; a deployment setting on this Hub pins this value."

// authorizedDomainsLockoutMessage is the message of the save-time refusal.
// It names no domain or email.
const authorizedDomainsLockoutMessage = "This authorized_domains list would refuse sign-in for your account. " +
	"Include your email domain, or add your email to admin_emails."

// domainRestrictedEmptyDomainsMessage is the message of the save-time refusal
// when server.auth.user_access_mode is domain_restricted and
// server.auth.authorized_domains has no non-blank entries (ptone/scion#6798).
// It names the field and no domain or email.
const domainRestrictedEmptyDomainsMessage = "server.auth.authorized_domains cannot be empty when server.auth.user_access_mode is domain_restricted. " +
	"Add at least one allowed domain, or choose a different user_access_mode."

// authorizedDomainsForSnapshot returns the authorized domain list the hub
// runs with for snap. Domains come solely from the snapshot (which already
// falls back to seed bootstrap when the DB access row is absent).
//
// The list is applied as loaded (copied, not otherwise normalised), as at
// startup: the matcher lowercases both sides, and dropping blank entries
// could turn a list that matches nothing into an empty one, which allows
// every domain.
func authorizedDomainsForSnapshot(snap Layer1Snapshot) []string {
	return slices.Clone(snap.AuthorizedDomains)
}

// LogAuthorizedDomains logs one startup INFO record naming the effective source
// and value of server.auth.authorized_domains.
func (s *Server) LogAuthorizedDomains(snap Layer1Snapshot) {
	source := "default"
	if ops := s.GetOperationalSettings(); ops != nil {
		ops.mu.RLock()
		if st, ok := ops.cache["access"]; ok {
			if st.Origin != "" {
				source = st.Origin
			} else {
				source = "managed"
			}
		} else if len(snap.AuthorizedDomains) > 0 {
			source = "seed"
		}
		ops.mu.RUnlock()
	} else if len(snap.AuthorizedDomains) > 0 {
		source = "file"
	}
	slog.Info("Hub authorized_domains in effect",
		"source", source,
		"authorized_domains", snap.AuthorizedDomains,
		"count", len(snap.AuthorizedDomains))
}

// sameDomainSet reports whether two domain lists hold the same entries,
// ignoring order, case and duplicates.
func sameDomainSet(a, b []string) bool {
	norm := func(in []string) []string {
		out := make([]string, 0, len(in))
		for _, d := range in {
			out = append(out, strings.ToLower(d))
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.Equal(norm(a), norm(b))
}

// WarnAuthorizedDomainsDrift logs one warning at startup when the saved
// authorized_domains differs from the deployment value the hub started
// with (ptone/scion#6000). Before that fix a saved list was stored but not
// enforced, so after an upgrade it may start to apply. The warning names
// which value is in effect and the list sizes, never the domains.
func (s *Server) WarnAuthorizedDomainsDrift(snap Layer1Snapshot) {
	if !snap.FromOperationalSettings || len(snap.AuthorizedDomains) == 0 {
		return
	}
	s.mu.RLock()
	startup := s.startupLayer1.AuthorizedDomains
	s.mu.RUnlock()
	if sameDomainSet(snap.AuthorizedDomains, startup) {
		return
	}
	slog.Warn("authorized_domains: the saved value differs from the deployment value",
		"in_effect", "saved",
		"saved_count", len(snap.AuthorizedDomains),
		"deployment_count", len(startup))
}

// authorizedDomainsLockout reports whether the access settings a save
// would leave in effect refuse sign-in for the saving account
// (ptone/scion#6000). It mirrors the admin and domain checks of
// checkSignInDenial: an email in admin_emails is always allowed, else a
// non-empty domain list must match the email. domains and admins are the
// lists that apply after the save. An empty email (no human sign-in to
// lock out) is never refused.
func authorizedDomainsLockout(email string, domains, admins []string) bool {
	e := strings.ToLower(strings.TrimSpace(email))
	if e == "" || len(domains) == 0 {
		return false
	}
	for _, a := range admins {
		if strings.ToLower(strings.TrimSpace(a)) == e {
			return false
		}
	}
	return !isEmailInDomains(e, domains)
}

// accessListsAfterDBSave returns the authorized domains and admin emails a
// DB-backed hub applies after saving the access document merged (the
// request merged on the stored row), worked out as ApplySnapshot does:
// both domains and admin_emails come directly from the merged DB document.
func (s *Server) accessListsAfterDBSave(merged opsettings.AccessSettings, _ bool) (domains, admins []string) {
	snap := Layer1Snapshot{FromOperationalSettings: true, AuthorizedDomains: merged.AuthorizedDomains}
	domains = authorizedDomainsForSnapshot(snap)
	admins = config.SanitizeEmailList(merged.AdminEmails)
	return domains, admins
}

// accessListsAfterFileSave returns the authorized domains and admin emails
// a file-mode hub applies after a save that sends the given values
// (sentDomains/sentAdmins report whether each key was sent). An unsent key
// keeps the loaded value, which is the running one.
func (s *Server) accessListsAfterFileSave(domainsSent bool, sentDomains []string, adminsSent bool, sentAdmins []string, _ bool) (domains, admins []string) {
	s.mu.RLock()
	runningDomains := slices.Clone(s.config.AuthorizedDomains)
	running := slices.Clone(s.config.AdminEmails)
	s.mu.RUnlock()
	if domainsSent {
		domains = slices.Clone(sentDomains)
	} else {
		domains = runningDomains
	}
	admins = running
	if adminsSent && len(sentAdmins) > 0 {
		admins = config.SanitizeEmailList(sentAdmins)
	}
	return domains, admins
}

// rejectAuthorizedDomainsLockout writes a 422 naming
// server.auth.authorized_domains and returns true when the access lists a
// save leaves in effect refuse sign-in for the saving account
// (authorizedDomainsLockout, ptone/scion#6000). Nothing has been written
// when it refuses.
//
// Test identity clamp: for an admin-kind test identity (or when its kind
// cannot be read) admin_emails grants no bypass here, so a test admin never
// counts as a real admin for this rule. Such callers are refused earlier
// anyway (rejectTestAdminSettingsWrite denies the access keys), and the
// check can only refuse a save, never allow one.
func (s *Server) rejectAuthorizedDomainsLockout(ctx context.Context, w http.ResponseWriter, email string, domains, admins []string) bool {
	if _, testAdmin := s.testAdminCallerIsAdminKind(ctx); testAdmin {
		admins = nil
	}
	if !authorizedDomainsLockout(email, domains, admins) {
		return false
	}
	// Multi-identity lockout guard (design §2.3): when hub.multi_identity is
	// enabled, allow the save if at least one verified linked Google identity
	// of the saving admin remains authorized under the new access lists.
	if s.experimentEnabled(experiments.HubMultiIdentity) && s.store != nil {
		if caller := GetUserIdentityFromContext(ctx); caller != nil && caller.ID() != "" {
			if bindings, err := s.store.GetExternalIdentitiesByUserID(ctx, caller.ID()); err == nil {
				for _, b := range bindings {
					if b != nil && b.Provider == "google" && b.EmailVerified && b.Email != "" {
						if !authorizedDomainsLockout(b.Email, domains, admins) {
							return false
						}
					}
				}
			}
		}
	}
	writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, authorizedDomainsLockoutMessage,
		map[string]interface{}{"field": authorizedDomainsKey})
	return true
}

// isDomainRestrictedWithoutDomains reports whether mode is domain_restricted
// and domains has no non-blank entries (ptone/scion#6798).
func isDomainRestrictedWithoutDomains(mode string, domains []string) bool {
	if strings.TrimSpace(mode) != "domain_restricted" {
		return false
	}
	for _, d := range domains {
		if strings.TrimSpace(d) != "" {
			return false
		}
	}
	return true
}

// rejectDomainRestrictedEmptyDomains writes a 422 naming
// server.auth.authorized_domains and returns true when mode is
// domain_restricted and domains is empty (ptone/scion#6798).
func rejectDomainRestrictedEmptyDomains(w http.ResponseWriter, mode string, domains []string) bool {
	if !isDomainRestrictedWithoutDomains(mode, domains) {
		return false
	}
	writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, domainRestrictedEmptyDomainsMessage,
		map[string]interface{}{"field": authorizedDomainsKey})
	return true
}

// hasServiceAccountAdminEmail reports whether any entry in admins is a Google
// service account email (excluded from admin_emails promotion by
// determineUserRoleForEmails and userMatchesAdminSet).
func hasServiceAccountAdminEmail(admins []string) bool {
	for _, e := range admins {
		if isGoogleServiceAccount(strings.TrimSpace(e)) {
			return true
		}
	}
	return false
}

// rejectServiceAccountAdminEmails writes a 422 naming server.hub.admin_emails
// and returns true when admins contains a Google service account address.
func rejectServiceAccountAdminEmails(w http.ResponseWriter, admins []string) bool {
	if !hasServiceAccountAdminEmail(admins) {
		return false
	}
	writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, serviceAccountAdminEmailsMessage,
		map[string]interface{}{"field": adminEmailsKey})
	return true
}

// otherAdminLockoutWarning reports an advisory warning when the access lists a
// save leaves in effect would refuse sign-in for one or more active human
// administrators other than callerEmail (ptone/scion#6798). It names no emails
// or domains, and returns "" when no other administrator is affected or when
// the user store is unavailable.
func otherAdminLockoutWarning(ctx context.Context, st store.Store, callerEmail string, domains, admins []string) string {
	if st == nil || len(domains) == 0 {
		return ""
	}
	callerNorm := strings.ToLower(strings.TrimSpace(callerEmail))
	seen := make(map[string]struct{})
	lockedOut := 0
	cursor := ""
	const maxPages = 20
	for range maxPages {
		res, err := st.ListUsers(ctx, store.UserFilter{
			Role:   store.UserRoleAdmin,
			Status: store.UserStatusActive,
		}, store.ListOptions{
			Limit:          200,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			slog.Warn("access settings save: failed to check other administrators for lockout", "error", err)
			return ""
		}
		for _, u := range res.Items {
			if u.Kind != "" && u.Kind != store.UserKindHuman {
				continue
			}
			if isReservedTestIdentityEmail(u.Email) {
				continue
			}
			e := strings.ToLower(strings.TrimSpace(u.Email))
			if e == "" || e == callerNorm {
				continue
			}
			if _, dup := seen[e]; dup {
				continue
			}
			seen[e] = struct{}{}
			if authorizedDomainsLockout(e, domains, admins) {
				lockedOut++
			}
		}
		if res.NextCursor == "" || res.NextCursor == cursor {
			break
		}
		cursor = res.NextCursor
	}
	if lockedOut == 0 {
		return ""
	}
	if lockedOut == 1 {
		return "These access settings would refuse sign-in for 1 other administrator. " +
			"Include their email domain in server.auth.authorized_domains, or add their email to server.hub.admin_emails."
	}
	return fmt.Sprintf("These access settings would refuse sign-in for %d other administrators. "+
		"Include their email domains in server.auth.authorized_domains, or add their emails to server.hub.admin_emails.", lockedOut)
}

// rejectFileAccessLockout runs the save-time access checks for a file-mode
// server-config save (handlePutServerConfig), writes the 422 when it refuses,
// and returns any advisory warning about other administrators along with
// whether the request was refused.
func (s *Server) rejectFileAccessLockout(w http.ResponseWriter, r *http.Request, rawBody []byte, req *ServerConfigUpdateRequest) (string, bool) {
	top, err := parseFieldPresence(rawBody)
	if err != nil {
		return "", false // the typed decode reports malformed bodies
	}
	serverFP := top.nestedPresence("server")
	authFP := serverFP.nestedPresence("auth")
	domainsSent := authFP.has("authorized_domains")
	modeSent := authFP.has("user_access_mode")
	adminsSent := serverFP.nestedPresence("hub").has("admin_emails")
	if !adminsSent && !domainsSent && !modeSent {
		return "", false
	}
	var sentDomains, sentAdmins []string
	if req.Server != nil && req.Server.Auth != nil {
		sentDomains = req.Server.Auth.AuthorizedDomains
	}
	if req.Server != nil && req.Server.Hub != nil {
		sentAdmins = req.Server.Hub.AdminEmails
	}
	mode := s.UserAccessMode()
	if modeSent {
		mode = ""
		if req.Server != nil && req.Server.Auth != nil {
			mode = req.Server.Auth.UserAccessMode
		}
	}
	email := ""
	if caller := GetUserIdentityFromContext(r.Context()); caller != nil {
		email = caller.Email()
	}
	if adminsSent && rejectServiceAccountAdminEmails(w, sentAdmins) {
		return "", true
	}
	domains, admins := s.accessListsAfterFileSave(domainsSent, sentDomains, adminsSent, sentAdmins, false)
	if (modeSent || domainsSent) && rejectDomainRestrictedEmptyDomains(w, mode, domains) {
		return "", true
	}
	if adminsSent || domainsSent {
		if s.rejectAuthorizedDomainsLockout(r.Context(), w, email, domains, admins) {
			return "", true
		}
		return otherAdminLockoutWarning(r.Context(), s.store, email, domains, admins), false
	}
	return "", false
}

// rejectAccessResetLockout runs the lockout check for a reset of the access
// section (DELETE /api/v1/admin/server-config/sections/access) and writes
// the 422 when it refuses (ptone/scion#6000). Without a row the snapshot
// uses the bootstrap access section, so the lists after the reset are
// worked out from it as for a save (accessListsAfterDBSave): domains from
// the bootstrap list, else the startup list (and, on a node that pins the
// list, the pinned list as well); admin_emails from the bootstrap list,
// else the running one. The test identity clamp applies. A bootstrap
// section that cannot be read, or a nil ops, refuses the reset. Nothing is
// deleted when it refuses.
func (s *Server) rejectAccessResetLockout(ctx context.Context, w http.ResponseWriter, ops *OperationalSettings) bool {
	if ops == nil {
		// The reset handler refuses a hub without OperationalSettings
		// before it gets here; a nil ops still refuses the reset (fail
		// closed), it never skips the check.
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"Section reset requires DB-backed operational settings", nil)
		return true
	}
	var boot opsettings.AccessSettings
	if ops.bootstrapKoanf != nil {
		doc, err := opsettings.ExtractSectionFromKoanf(ops.bootstrapKoanf, "access")
		if err == nil && len(doc) > 0 {
			err = json.Unmarshal(doc, &boot)
		}
		if err != nil {
			slog.Error("Access reset: cannot read the bootstrap access section", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to reset section", nil)
			return true
		}
	}
	email := ""
	if caller := GetUserIdentityFromContext(ctx); caller != nil {
		email = caller.Email()
	}
	domains, admins := s.accessListsAfterDBSave(boot, false)
	if rejectServiceAccountAdminEmails(w, admins) {
		return true
	}
	if rejectDomainRestrictedEmptyDomains(w, boot.UserAccessMode, domains) {
		return true
	}
	return s.rejectAuthorizedDomainsLockout(ctx, w, email, domains, admins)
}
