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

package agentrole

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AgentRole represents a named authorization tier for agents.
// Each role maps to a fixed bundle of JWT scopes.
type AgentRole string

const (
	AgentRoleNone     AgentRole = "none"
	AgentRoleReadOnly AgentRole = "readonly"
	AgentRoleBaseline AgentRole = "baseline"
	AgentRoleFull     AgentRole = "full"
)

// ValidAgentRole returns true if r is one of the four stock roles.
func ValidAgentRole(r AgentRole) bool {
	switch r {
	case AgentRoleNone, AgentRoleReadOnly, AgentRoleBaseline, AgentRoleFull:
		return true
	}
	return false
}

// ScopesForRole returns the JWT scopes granted by a named agent role.
//
// Additive-scope rule (ptone/scion#8324): every scope added to an existing
// role bundle MUST also be listed in ceilingOptionalRoleScopes
// (authz_effect_ceiling.go), enforced by
// TestScopesForRole_NonOptionalScopesAreFrozen. Adding a non-optional scope to
// an existing role causes canAgentDelegateToAgent to reject delegation with
// 403 for running agents whose pre-deploy JWTs lack the scope, and permanently
// blocks agent-created chains whose frozen EffectCeilingBounded edge predates
// the scope until a hub super-admin runs 'scion reset-auth --reissue-scopes'
// top-down (see docs-site/src/content/docs/reference/permissions-policy.md).
//
// Scopes in ceilingOptionalRoleScopes are part of the bundle but never decide
// whether a role fits a ceiling (roleFitsCeiling) or may be delegated
// (canAgentDelegateToAgent); a mint drops them with droppedScopesWarning when
// the source ceiling lacks their permission.
//
// Returns nil for AgentRoleNone (caller should set NoAuth=true instead).
// GCP token scopes and the identity token scope are NOT included here. The
// GCP token scope is appended from agent config (AgentRoleAndScopes); the
// identity token scope is appended at mint when the hub sets
// server.oidc.agent_identity_tokens (AuthzService.mintCandidateScopes).
func ScopesForRole(role AgentRole) []principal.AgentTokenScope {
	return FilterWithheldRoleScopesForTest(testing.Testing(), scopesForRole(role))
}

// RoleScopesWithheldForTest holds scopes omitted by a test simulating a
// pre-deploy binary whose role bundle predates an additive scope
// (ptone/scion#8324). Only _test.go code writes it, and
// FilterWithheldRoleScopesForTest ignores it outside a test binary
// (testing.Testing()), so no production path can alter role bundles.
var RoleScopesWithheldForTest map[principal.AgentTokenScope]bool

func FilterWithheldRoleScopesForTest(inTestBinary bool, scopes []principal.AgentTokenScope) []principal.AgentTokenScope {
	if !inTestBinary || len(RoleScopesWithheldForTest) == 0 || len(scopes) == 0 {
		return scopes
	}
	out := make([]principal.AgentTokenScope, 0, len(scopes))
	for _, s := range scopes {
		if !RoleScopesWithheldForTest[s] {
			out = append(out, s)
		}
	}
	return out
}

func scopesForRole(role AgentRole) []principal.AgentTokenScope {
	switch role {
	case AgentRoleNone:
		return nil
	case AgentRoleReadOnly:
		return []principal.AgentTokenScope{
			principal.ScopeProjectRead,
			// Reporting its own status is a control-plane concern, not a
			// write to project state: updateAgentStatus admits an agent
			// token only for the bearer's own agent ID (ptone/scion#7926).
			principal.ScopeAgentStatusUpdate,
			principal.ScopeProjectArtifactRead,
		}
	case AgentRoleBaseline:
		return []principal.AgentTokenScope{
			principal.ScopeProjectRead,
			principal.ScopeAgentStatusUpdate,
			principal.ScopeAgentTokenRefresh,
			principal.ScopeAgentNotify,
			principal.ScopeAgentPortForward,
			principal.ScopeProjectArtifactRead,
			// Publishing artifacts is how an agent hands a document to
			// readers on other brokers or in the web UI; it only writes
			// artifacts homed in the agent's own project.
			principal.ScopeProjectArtifactWrite,
			principal.ScopeProjectArtifactRequestReview,
			principal.ScopeProjectArtifactAppPublish,
			principal.ScopeProjectArtifactAppRespond,
			principal.ScopeSystemOneEvaluate,
		}
	case AgentRoleFull:
		return []principal.AgentTokenScope{
			principal.ScopeProjectRead,
			principal.ScopeAgentStatusUpdate,
			principal.ScopeAgentTokenRefresh,
			principal.ScopeAgentNotify,
			principal.ScopeAgentPortForward,
			principal.ScopeAgentCreate,
			principal.ScopeAgentSAAssign,
			principal.ScopeAgentLifecycle,
			principal.ScopeProjectSecretRead,
			principal.ScopeProjectTemplateWrite,
			principal.ScopeProjectSkillWrite,
			principal.ScopeAgentSetMessageMode,
			principal.ScopeProjectArtifactRead,
			principal.ScopeProjectArtifactWrite,
			principal.ScopeProjectArtifactRequestReview,
			principal.ScopeProjectArtifactAppPublish,
			principal.ScopeProjectArtifactAppRespond,
			principal.ScopeSystemOneEvaluate,
		}
	case "":
		return nil
	default:
		return nil
	}
}

// RoleOrdinal returns the numeric ordering for role comparison.
// none(0) < readonly(1) < baseline(2) < full(3).
func RoleOrdinal(r AgentRole) int {
	switch r {
	case AgentRoleNone:
		return 0
	case AgentRoleReadOnly:
		return 1
	case AgentRoleBaseline:
		return 2
	case AgentRoleFull:
		return 3
	case "":
		return 0 // fail-closed for missing roles
	default:
		return 0 // fail-closed for unknown/invalid roles
	}
}

// CompareRoles returns negative if a < b, 0 if equal, positive if a > b.
func CompareRoles(a, b AgentRole) int {
	return RoleOrdinal(a) - RoleOrdinal(b)
}

// MinRole returns the least-privileged role from the given set.
func MinRole(roles ...AgentRole) AgentRole {
	if len(roles) == 0 {
		return AgentRoleFull
	}
	min := roles[0]
	for _, r := range roles[1:] {
		if RoleOrdinal(r) < RoleOrdinal(min) {
			min = r
		}
	}
	return min
}

// AgentRoleAndScopes extracts the effective role and config-based additional
// scopes (e.g. GCP token) from the agent record. Used by all dispatch call
// sites to keep role/scope computation in a single place.
func AgentRoleAndScopes(agent *store.Agent) (AgentRole, []principal.AgentTokenScope) {
	if agent == nil {
		return AgentRoleNone, nil
	}
	// Missing role data is treated as least-privileged. Existing pre-role
	// agents are backfilled to an explicit full role during store migration.
	role := AgentRoleNone
	if agent.AppliedConfig != nil && agent.AppliedConfig.AgentRole != "" {
		role = AgentRole(agent.AppliedConfig.AgentRole)
	}

	var additionalScopes []principal.AgentTokenScope
	if agent.AppliedConfig != nil {
		// GCP token scope is config-based, not role-based.
		if gcpID := agent.AppliedConfig.GCPIdentity; gcpID != nil && gcpID.MetadataMode == store.GCPMetadataModeAssign && gcpID.ServiceAccountID != "" {
			additionalScopes = append(additionalScopes, principal.GCPTokenScopeForSA(gcpID.ServiceAccountID))
		}
	}
	return role, additionalScopes
}
