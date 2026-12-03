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
	"log/slog"
	"time"
)

// setDevLocalAuthorityEnabled updates the server's dev-local authority flag
// for hub tests. Production code sets Server.devLocalAuthority once in
// Server.New and never mutates it afterwards.
func (s *Server) setDevLocalAuthorityEnabled(enabled bool) {
	s.devLocalAuthority.Store(enabled)
}

// setAuthzTestAdminTier is a test-only helper for tests that toggle the admin
// test-identity tier switch on an existing Server's AuthzService mid-test.
// Production code wires this exclusively at construction via authzWiring.
func setAuthzTestAdminTier(svc *AuthzService, enabled func(kind string) bool, now func() time.Time) {
	c := svc.kindCache()
	if c == nil {
		return
	}
	c.mu.Lock()
	c.adminTier = enabled
	c.now = now
	c.mu.Unlock()
}

// Test-only hub seam wrappers for unit tests that call internal authz helpers
// directly without an *AuthzService instance.
func agentScopeRestriction(agent AgentIdentity, resource Resource) Restriction {
	return agentScopeRestrictionWith(agent, resource, baseDeps{})
}

func suppliedCredentialCompatible(ctx context.Context, principal PrincipalContext, derived, supplied CredentialContext) bool {
	return suppliedCredentialCompatibleWith(ctx, baseDeps{}, principal, derived, supplied)
}

func brokerOnBehalfOfAuthorizes(ctx context.Context, principal PrincipalContext, supplied CredentialContext) bool {
	return brokerOnBehalfOfAuthorizesWith(ctx, baseDeps{}, principal, supplied)
}

func relationshipStageAncestryAttested(principal PrincipalContext, permissionID string) bool {
	return relationshipStageAncestryAttestedWith(baseDeps{}, principal, permissionID)
}

func noteAuthzStopped(ctx context.Context, logger *slog.Logger, site string, err error, attrs ...any) bool {
	return noteAuthzStoppedWith(ctx, baseDeps{}, logger, site, err, attrs...)
}
