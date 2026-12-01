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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilterHubWideCatalogGrants_AllowlistAndFailClosed(t *testing.T) {
	systemRole := func(id, name string, perms []string) *RolePermissions {
		rp := NewRolePermissions(id, name, ScopeTypeSystem, perms)
		rp.System = true
		return rp
	}
	customRole := func(id, name string, perms []string) *RolePermissions {
		rp := NewRolePermissions(id, name, ScopeTypeSystem, perms)
		rp.System = false
		return rp
	}
	projectRole := func(id, name string, perms []string) *RolePermissions {
		return NewRolePermissions(id, name, ScopeTypeProject, perms)
	}

	allCatalogPerms := []string{
		"skill.read", "skill.list", "skill.update",
		"template.read", "template.list", "template.update",
		"harness_config.read", "harness_config.list", "harness_config.update",
	}

	roleDefs := map[string]*RolePermissions{
		"rd-hub-admin":        systemRole("rd-hub-admin", store.SystemRoleHubAdmin, allCatalogPerms),
		"rd-super-admin":      systemRole("rd-super-admin", store.SystemRoleSuperAdmin, allCatalogPerms),
		"rd-spoof-hub-admin":  customRole("rd-spoof-hub-admin", store.SystemRoleHubAdmin, allCatalogPerms),
		"rd-spoof-super":      customRole("rd-spoof-super", store.SystemRoleSuperAdmin, allCatalogPerms),
		"rd-hub-member":       systemRole("rd-hub-member", store.SystemRoleHubMember, allCatalogPerms),
		"rd-hub-viewer":       systemRole("rd-hub-viewer", store.SystemRoleHubViewer, allCatalogPerms),
		"rd-custom-clone":     customRole("rd-custom-clone", "custom-hub-member-clone", allCatalogPerms),
		"rd-agent-catalog":    customRole("rd-agent-catalog", agentSkillCatalogRoleName, []string{"skill.read", "skill.list"}),
		"rd-project-member":   projectRole("rd-project-member", store.ProjectRoleMember, allCatalogPerms),
		"rd-custom-proj-role": projectRole("rd-custom-proj-role", "custom-project-reader", allCatalogPerms),
	}

	candidates := []CandidateBinding{
		{BindingID: "b-hub-admin", RoleDefinitionID: "rd-hub-admin", ScopeType: ScopeTypeSystem},
		{BindingID: "b-super-admin", RoleDefinitionID: "rd-super-admin", ScopeType: ScopeTypeSystem},
		{BindingID: "b-spoof-hub-admin", RoleDefinitionID: "rd-spoof-hub-admin", ScopeType: ScopeTypeSystem},
		{BindingID: "b-spoof-super", RoleDefinitionID: "rd-spoof-super", ScopeType: ScopeTypeSystem},
		{BindingID: "b-hub-member", RoleDefinitionID: "rd-hub-member", ScopeType: ScopeTypeSystem},
		{BindingID: "b-hub-viewer", RoleDefinitionID: "rd-hub-viewer", ScopeType: ScopeTypeSystem},
		{BindingID: "b-custom-clone", RoleDefinitionID: "rd-custom-clone", ScopeType: ScopeTypeSystem},
		{BindingID: "b-agent-catalog", RoleDefinitionID: "rd-agent-catalog", ScopeType: ScopeTypeSystem},
		{BindingID: "b-dangling-nil-role", RoleDefinitionID: "rd-missing", ScopeType: ScopeTypeSystem},
		{BindingID: "b-project-member", RoleDefinitionID: "rd-project-member", ScopeType: ScopeTypeProject, ScopeID: "proj-1"},
		{BindingID: "b-custom-proj-role", RoleDefinitionID: "rd-custom-proj-role", ScopeType: ScopeTypeProject, ScopeID: "proj-1"},
	}

	bindingIDs := func(cbs []CandidateBinding) []string {
		out := make([]string, len(cbs))
		for i, cb := range cbs {
			out[i] = cb.BindingID
		}
		return out
	}

	resourceTypes := []struct {
		name        string
		resType     string
		globalScope string
		nonGlobals  []string
	}{
		{
			name:        "skill",
			resType:     permissions.ResourceSkill,
			globalScope: store.SkillScopeGlobal,
			nonGlobals:  []string{store.SkillScopeUser, store.SkillScopeProject, "", "unknown"},
		},
		{
			name:        "template",
			resType:     permissions.ResourceTemplate,
			globalScope: store.TemplateScopeGlobal,
			nonGlobals:  []string{store.TemplateScopeUser, store.TemplateScopeProject, "", "unknown"},
		},
		{
			name:        "harness_config",
			resType:     permissions.ResourceHarnessConfig,
			globalScope: store.HarnessConfigScopeGlobal,
			nonGlobals:  []string{store.HarnessConfigScopeUser, store.HarnessConfigScopeProject, "", "unknown"},
		},
	}

	wantNonGlobal := []string{
		"b-hub-admin",
		"b-super-admin",
		"b-project-member",
		"b-custom-proj-role",
	}

	for _, rt := range resourceTypes {
		t.Run(rt.name, func(t *testing.T) {
			// Global scope keeps every candidate binding untouched.
			gotGlobal := applyHubWideScopeFilters(candidates, roleDefs, ProjectTargetClass{
				ResourceType: rt.resType,
				ScopeKind:    rt.globalScope,
			})
			require.Len(t, gotGlobal, len(candidates), "global scope must retain all candidates")

			// Every non-global scope (including empty/unknown) strips every
			// system-scope binding except built-in hub-admin and super-admin,
			// while preserving project-scoped bindings.
			for _, scope := range rt.nonGlobals {
				t.Run("scope="+scope, func(t *testing.T) {
					got := applyHubWideScopeFilters(candidates, roleDefs, ProjectTargetClass{
						ResourceType: rt.resType,
						ScopeKind:    scope,
					})
					assert.Equal(t, wantNonGlobal, bindingIDs(got))
				})
			}
		})
	}
}
