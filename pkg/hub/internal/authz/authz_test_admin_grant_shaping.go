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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Reason of refuseTestAdminUnshapedGrant.
const TestAdminDelegationReasonUnshaped = "test-admin policy: the grant cannot be bounded by the test identity's expiry (fail-closed)"

// refuseTestAdminUnshapedGrant denies a grant by an admin-kind test
// identity when the request context carries no grant shaping for that
// identity. Every grant such an identity makes must expire with it; the
// store enforces this on the write as well. Agent delegations are not
// written as grant rows: their bound is the effect ceiling
// (testAdminSourceEffectCeiling).
func (a *AuthzService) refuseTestAdminUnshapedGrant(ctx context.Context, actor principal.Identity, grant GrantDescriptor) *Decision {
	user, ok := actor.(principal.UserIdentity)
	if !ok || principal.IsNilIdentity(user) || grant.Type == GrantTypeAgentDelegation {
		return nil
	}
	caged, err := a.PrincipalIsCagedTestAdmin(ctx, user.ID())
	if err != nil {
		return &Decision{Allowed: false, Reason: TestAdminDelegationReasonUnverified, DeniedBy: DeniedByTestAdminPolicy}
	}
	if !caged {
		return nil
	}
	if g, ok := store.GrantShapingFromContext(ctx); ok && g.Valid() && g.IdentityID == user.ID() {
		return nil
	}
	a.ReportTestAdminPolicyDenial(ctx, user.ID(), "delegation", string(grant.Type)+":unshaped")
	return &Decision{Allowed: false, Reason: TestAdminDelegationReasonUnshaped, DeniedBy: DeniedByTestAdminPolicy}
}

// Agent delegation clamp (admin tier A3; carry items 2 and 7).
//
// An agent whose provenance root (fixture_root_id, set by the hub at create
// and inherited by every sub-agent) is an admin-kind test identity is never
// issued an agent token scope that covers a permission the test-admin
// policy does not allow. Decide step 0c never fires on an agent principal,
// so this bounds what such an agent can do by construction: the scopes are
// removed at every mint and refresh (CeilingFilteredAgentScopes), and the
// coverage of a sub-agent's edge ceiling is computed from the same
// filtered scopes, so no descendant regains them.

// TestAdminScopeAllowed reports whether scope may be issued to an agent
// rooted at an admin-kind test identity: every registry permission it
// covers is allow-classified. A scope with no registry coverage is allowed
// only through its reviewed ZeroCoverageScopeMapping permission, when that
// permission is allow-classified; any other scope fails closed.
func TestAdminScopeAllowed(scope principal.AgentTokenScope) bool {
	covered := AgentScopeCoverage([]principal.AgentTokenScope{scope})
	if len(covered) == 0 {
		perm, ok := ZeroCoverageMappedPermission(scope)
		return ok && !TestAdminPermissionDenied(perm)
	}
	for _, p := range covered {
		if TestAdminPermissionDenied(p) {
			return false
		}
	}
	return true
}

// ClampTestAdminRootedScopes returns scopes without the ones
// TestAdminScopeAllowed refuses, when agent is rooted at an admin-kind test
// identity; otherwise scopes unchanged. The root is the transitive
// provenance root (fixture_root_id, inherited by every sub-agent) and, as
// defence in depth, the head of the agent's ancestry (Ancestry[0], the
// root the material path and A2's dispatch rule key on): either one being
// an admin kind clamps. A provenance root whose row cannot be found is
// clamped (fail-closed: only test identities are provenance roots); an
// ancestry head with no row is not (humans head ancestries too). A kind
// read error is returned.
func (a *AuthzService) ClampTestAdminRootedScopes(ctx context.Context, agent *store.Agent, scopes []principal.AgentTokenScope) ([]principal.AgentTokenScope, error) {
	if agent == nil {
		return scopes, nil
	}
	clamp := false
	if agent.Fixture.RootID != "" {
		clamp = true
		if a != nil {
			k, err := a.KindForPrincipal(ctx, agent.Fixture.RootID)
			if err != nil {
				return nil, err
			}
			clamp = !k.Found || k.IsTestAdmin()
		}
	}
	if !clamp && len(agent.Ancestry) > 0 && agent.Ancestry[0] != "" && a != nil {
		k, err := a.KindForPrincipal(ctx, agent.Ancestry[0])
		if err != nil {
			return nil, err
		}
		clamp = k.IsTestAdmin()
	}
	if !clamp {
		return scopes, nil
	}
	out := make([]principal.AgentTokenScope, 0, len(scopes))
	for _, sc := range scopes {
		if TestAdminScopeAllowed(sc) {
			out = append(out, sc)
		}
	}
	return out, nil
}
