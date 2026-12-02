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
	"net/http"
	"time"
)

// requireWritePermission checks that the authenticated user has the specified
// permission on the hub resource with an "update" action. It writes an error
// response and returns a zero UserIdentity + false if denied.
// Returns the authenticated user and true if the caller should proceed.
func (s *Server) requireWritePermission(w http.ResponseWriter, r *http.Request, permission string) (UserIdentity, bool) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
		return nil, false
	}
	user, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return nil, false
	}
	decision := s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "hub", ID: "hub"},
		Action:     Action("update"),
		Permission: permission,
	})
	if !decision.Allowed {
		Forbidden(w)
		return nil, false
	}
	return user, true
}

// requireUpdateOnReadGuardedRoute is the write check for a route whose
// route guard checks the read permission: a mutating method also needs
// the update permission. Like the server-config write check, it is skipped
// when no authz service is wired. It writes the refusal and returns false
// when the caller lacks the permission.
func (s *Server) requireUpdateOnReadGuardedRoute(w http.ResponseWriter, r *http.Request, permission string) bool {
	if s.authzService == nil {
		return true
	}
	_, ok := s.requireWritePermission(w, r, permission)
	return ok
}

// SetUATIntrinsicMetrics installs the intrinsic-rule use counter.
func (s *Server) SetUATIntrinsicMetrics(m uatIntrinsicMetrics) {
	if s == nil || s.authzService == nil {
		return
	}
	s.authzService.SetUATIntrinsicMetrics(m)
}

// authzWiring builds the construction-time security wiring for s.authzService.
// All callbacks close over s and read live state lazily at call time.
func (s *Server) authzWiring(cfg ServerConfig) authzWiring {
	return authzWiring{
		DevLocalAuthority:      s.devLocalAuthority.Load,
		MintDevAuthOverride:    cfg.DevAuthToken != "",
		MintIdentityTokenScope: cfg.OIDCConfig.AgentIdentityTokens && s.oidcKeyManager != nil,
		SAIAMCheckMode:         s.saAssignCheckModeValue,
		AgentDelegation:        s.agentDelegationHooks(),
		TestAdminTier: TestAdminTierHooks{
			Enabled: func(kind string) bool { return s.testAdminTierEnabled(testAdminKind(kind)) },
			Now:     func() time.Time { return s.testIdentities.clock() },
		},
		TestAdminDenied: func(ctx context.Context, userID, class, subject string) {
			s.recordTestAdminPolicyDenial(ctx, userID, class, subject)
		},
	}
}
