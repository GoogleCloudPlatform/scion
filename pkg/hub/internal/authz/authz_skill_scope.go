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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AgentSkillCatalogRoleName names the synthetic, never-persisted role that
// Decide grants agent principals so they can read the hub-wide (global)
// skill catalog (ptone/scion#1968). No role definition or binding with this
// name is stored. Because it is not in catalogCrossScopeRoles (and has
// System == false), FilterHubWideSkillGrants strips it for every non-hub-scoped
// skill just like hub-member, hub-viewer, and custom system roles: the agent's
// own-project skills are covered by its project-scoped JWT binding instead, its
// creator's own user-scoped skills by the common progeny grant
// (SkillProgenyAdapter, authz_skill_progeny.go), and other users' or other
// projects' skills by nothing.
const AgentSkillCatalogRoleName = "agent-skill-catalog"

// agentSkillCatalogPermissions is the complete permission set of the
// synthetic agent-skill-catalog role. Read-only by construction.
var agentSkillCatalogPermissions = []string{"skill.read", "skill.list"}

// AgentSkillCatalogBinding builds the synthetic system-scoped candidate
// binding (and its role definition) that grants an agent read/list on the
// hub skill catalog. Callers must only add it for Resource.Type == "skill"
// and must run FilterHubWideSkillGrants afterwards; the agent JWT scope
// restriction (project:read) and the delegation ceiling still apply on top.
func AgentSkillCatalogBinding(agent principal.AgentIdentity) (authzkernel.CandidateBinding, *authzkernel.RolePermissions) {
	roleID := "synthetic:agent-skill-catalog:" + agent.ID()
	perms := make(map[string]struct{}, len(agentSkillCatalogPermissions))
	for _, p := range agentSkillCatalogPermissions {
		perms[p] = struct{}{}
	}
	role := &authzkernel.RolePermissions{
		RoleID:      roleID,
		RoleName:    AgentSkillCatalogRoleName,
		ScopeType:   authzkernel.ScopeTypeSystem,
		Permissions: perms,
	}
	cb := authzkernel.CandidateBinding{
		BindingID:        "synthetic:agent-skill-catalog-binding:" + agent.ID(),
		RoleDefinitionID: roleID,
		PrincipalType:    "agent",
		PrincipalID:      agent.ID(),
		ScopeType:        authzkernel.ScopeTypeSystem,
	}
	return cb, role
}

// FilterHubWideSkillGrants removes every system-scoped candidate binding
// outside catalogCrossScopeRoles (built-in hub-admin and super-admin) unless
// the target skill is itself hub-scoped (scope "global").
//
// ptone/scion#1901 / ptone/scion#10374: a non-admin system-scope role
// (built-in hub-member/hub-viewer, synthetic agent-skill-catalog, or any custom
// system-scope role) must not be able to read another user's user-scoped skill,
// or another project's project-scoped skill, merely because the role carries
// skill.read/skill.list at system scope. That grant is meant to cover the
// hub-wide catalog only — per the ptone/scion#1793 ruling, "the hub-scope
// grant must cover hub-scope resources only."
//
// Left untouched, by construction:
//   - Project-scoped bindings (project-member/owner/admin): already
//     correctly contained by the kernel's scope containment check
//     (scopeApplies), which only applies a project-scoped grant when its
//     ScopeID matches the resource's project.
//   - Elevated built-in system-scoped roles (catalogCrossScopeRoles: hub-admin,
//     super-admin): hub admins retain visibility into every skill regardless of
//     scope, per the ptone/scion#1901 ruling ("readable only by the owning user
//     and hub admins").
//   - The resource-owner relationship grant (checkRelationshipGrants),
//     evaluated separately after the kernel: an owner keeps access to their
//     own user-scoped skill even once system-scoped catalog grants no longer
//     apply to it here.
//
// skillScope is the skill's own Scope value (store.SkillScope*), taken from
// Resource.ScopeKind. ptone/scion#1901 finding F4: this fails closed. Only
// "global" is exempt; user, project, an empty string, and any
// future or unrecognized value are all filtered like project/user. Before
// this fix, an ad hoc Resource{Type:"skill"} literal that forgot to set
// ScopeKind (see finding F3, canUseProjectGitHubToken) silently kept the
// system-scoped grant in force — exactly the #1901 leak, reopened through a
// different call site. Legitimate create-time checks that have no existing
// skill to read still pass an explicit scope via skillScopeResource (never a
// bare literal), so they are unaffected.
func FilterHubWideSkillGrants(candidates []authzkernel.CandidateBinding, roleDefs map[string]*authzkernel.RolePermissions, skillScope string) []authzkernel.CandidateBinding {
	return filterHubWideCatalogGrants(candidates, roleDefs, skillScope, store.SkillScopeGlobal)
}
