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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCatalogGrantContainment_CustomSystemRole_DirectGroupAndHubMembers verifies
// that a custom system-scope role duplicated from hub-member or hub-viewer —
// whether bound directly to a user (including as a custom default_user_role),
// via a custom group, or on the hub-members group — can read/list global
// catalog resources (skills, templates, harness configs) and CANNOT read or
// list another user's user-scoped or another project's project-scoped records,
// while hub-admin and super-admin retain full cross-scope visibility.
func TestCatalogGrantContainment_CustomSystemRole_DirectGroupAndHubMembers(t *testing.T) {
	modes := []struct {
		name      string
		rolePerms []string
		bind      func(t *testing.T, ctx context.Context, s store.Store, user *store.User, customRole *store.RoleDefinition)
	}{
		{
			name:      "direct_default_user_role_hub_member_clone",
			rolePerms: hubMemberPermissionIDs(),
			bind: func(t *testing.T, ctx context.Context, s store.Store, user *store.User, customRole *store.RoleDefinition) {
				t.Helper()
				_, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
					PrincipalType:    store.RoleBindingPrincipalUser,
					PrincipalID:      user.ID,
					RoleDefinitionID: customRole.ID,
					ScopeType:        store.RoleScopeSystem,
					CreatedBy:        store.SystemDefaultRoleCreatedBy,
				})
				require.NoError(t, err)
			},
		},
		{
			name:      "direct_default_user_role_hub_viewer_clone",
			rolePerms: hubViewerPermissionIDs(),
			bind: func(t *testing.T, ctx context.Context, s store.Store, user *store.User, customRole *store.RoleDefinition) {
				t.Helper()
				_, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
					PrincipalType:    store.RoleBindingPrincipalUser,
					PrincipalID:      user.ID,
					RoleDefinitionID: customRole.ID,
					ScopeType:        store.RoleScopeSystem,
					CreatedBy:        store.SystemDefaultRoleCreatedBy,
				})
				require.NoError(t, err)
			},
		},
		{
			name:      "custom_group_binding_hub_member_clone",
			rolePerms: hubMemberPermissionIDs(),
			bind: func(t *testing.T, ctx context.Context, s store.Store, user *store.User, customRole *store.RoleDefinition) {
				t.Helper()
				grp := &store.Group{
					ID:        tid("custom-catalog-grp"),
					Name:      "custom-catalog-grp",
					Slug:      "custom-catalog-grp",
					GroupType: store.GroupTypeExplicit,
				}
				require.NoError(t, s.CreateGroup(ctx, grp))
				require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
					GroupID:    grp.ID,
					MemberType: store.GroupMemberTypeUser,
					MemberID:   user.ID,
					Role:       store.GroupMemberRoleMember,
				}))
				_, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
					PrincipalType:    store.RoleBindingPrincipalGroup,
					PrincipalID:      grp.ID,
					RoleDefinitionID: customRole.ID,
					ScopeType:        store.RoleScopeSystem,
					CreatedBy:        store.AdminAPICreatedBy,
				})
				require.NoError(t, err)
			},
		},
		{
			name:      "hub_members_group_rebound_to_hub_member_clone",
			rolePerms: hubMemberPermissionIDs(),
			bind: func(t *testing.T, ctx context.Context, s store.Store, user *store.User, customRole *store.RoleDefinition) {
				t.Helper()
				hubMembersGrp, err := s.GetGroupBySlug(ctx, "hub-members")
				require.NoError(t, err)
				// Replace built-in hub-member binding on hub-members with the custom clone.
				bindings, err := s.ListRoleBindingsForScope(ctx, store.RoleScopeSystem, "")
				require.NoError(t, err)
				for _, b := range bindings {
					if b.PrincipalType == store.RoleBindingPrincipalGroup && b.PrincipalID == hubMembersGrp.ID {
						require.NoError(t, s.DeleteRoleBinding(ctx, b.ID))
					}
				}
				_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
					PrincipalType:    store.RoleBindingPrincipalGroup,
					PrincipalID:      hubMembersGrp.ID,
					RoleDefinitionID: customRole.ID,
					ScopeType:        store.RoleScopeSystem,
					CreatedBy:        store.AdminAPICreatedBy,
				})
				require.NoError(t, err)
				ensureHubMembership(ctx, s, user.ID)
			},
		},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			srv, s := testServer(t)
			ctx := context.Background()

			// Alice owns private user-scoped and project-scoped catalog records.
			alice := createNamedTestUser(t, s, "alice-"+tc.name, store.UserRoleMember)
			ensureHubMembership(ctx, s, alice.ID)
			project := &store.Project{
				ID:        tid("proj-" + tc.name),
				Name:      "Private Project",
				Slug:      "private-proj-" + tc.name,
				CreatedBy: alice.ID,
			}
			require.NoError(t, s.CreateProject(ctx, project))
			createTestUserWithProjectRole(t, s, alice.ID, alice.Email, project.ID, store.ProjectRoleOwner)

			// Carol holds ONLY the custom system-scope role (not a member of project).
			carol := createNamedTestUser(t, s, "carol-"+tc.name, store.UserRoleMember)
			customRole := seedCustomRoleDef(t, s, "clone-"+tc.name, store.RoleScopeSystem, tc.rolePerms)
			tc.bind(t, ctx, s, carol, customRole)

			// Global, Alice's user-scoped, Carol's own user-scoped, and Project-scoped records.
			globalSkill := createTestSkill(t, s, "global-skill-"+tc.name, store.SkillScopeGlobal, "", alice.ID)
			aliceSkill := createTestSkill(t, s, "alice-skill-"+tc.name, store.SkillScopeUser, alice.ID, alice.ID)
			carolSkill := createTestSkill(t, s, "carol-skill-"+tc.name, store.SkillScopeUser, carol.ID, carol.ID)
			projSkill := createTestSkill(t, s, "proj-skill-"+tc.name, store.SkillScopeProject, project.ID, alice.ID)

			globalTpl := createAuthzTestTemplate(t, s, "global-tpl-"+tc.name, store.TemplateScopeGlobal, "", alice.ID)
			aliceTpl := createAuthzTestTemplate(t, s, "alice-tpl-"+tc.name, store.TemplateScopeUser, alice.ID, alice.ID)
			carolTpl := createAuthzTestTemplate(t, s, "carol-tpl-"+tc.name, store.TemplateScopeUser, carol.ID, carol.ID)
			projTpl := createAuthzTestTemplate(t, s, "proj-tpl-"+tc.name, store.TemplateScopeProject, project.ID, alice.ID)

			globalHC := createAuthzTestHarnessConfig(t, s, "global-hc-"+tc.name, store.HarnessConfigScopeGlobal, "", alice.ID)
			aliceHC := createAuthzTestHarnessConfig(t, s, "alice-hc-"+tc.name, store.HarnessConfigScopeUser, alice.ID, alice.ID)
			carolHC := createAuthzTestHarnessConfig(t, s, "carol-hc-"+tc.name, store.HarnessConfigScopeUser, carol.ID, carol.ID)
			projHC := createAuthzTestHarnessConfig(t, s, "proj-hc-"+tc.name, store.HarnessConfigScopeProject, project.ID, alice.ID)

			// 1. Positive: Carol CAN read global catalog items.
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/skills/"+globalSkill.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/templates/"+globalTpl.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/harness-configs/"+globalHC.ID, nil).Code)

			// 2. Positive: Carol CAN read her own user-scoped items (relationship grant).
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/skills/"+carolSkill.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/templates/"+carolTpl.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/harness-configs/"+carolHC.ID, nil).Code)

			// 3. Negative: Carol CANNOT read Alice's user-scoped items.
			assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/skills/"+aliceSkill.ID, nil).Code)
			assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID, nil).Code)
			assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID, nil).Code)

			// 4. Negative: Carol CANNOT read Project's project-scoped items.
			assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/skills/"+projSkill.ID, nil).Code)
			assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/templates/"+projTpl.ID, nil).Code)
			assert.Equal(t, http.StatusNotFound, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/harness-configs/"+projHC.ID, nil).Code)

			// 5. Positive/Negative list checks: Carol's list responses include
			// global catalog items and NEVER leak Alice's user-scoped or
			// Project's project-scoped items.
			skillIDs := func(path string) []string {
				t.Helper()
				rec := doRequestAsUser(t, srv, carol, http.MethodGet, path, nil)
				require.Equal(t, http.StatusOK, rec.Code, "path %s: %s", path, rec.Body.String())
				var r ListSkillsResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &r))
				ids := make([]string, len(r.Skills))
				for i, item := range r.Skills {
					ids[i] = item.ID
				}
				return ids
			}
			tplIDs := func(path string) []string {
				t.Helper()
				rec := doRequestAsUser(t, srv, carol, http.MethodGet, path, nil)
				require.Equal(t, http.StatusOK, rec.Code, "path %s: %s", path, rec.Body.String())
				var r ListTemplatesResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &r))
				ids := make([]string, len(r.Templates))
				for i, item := range r.Templates {
					ids[i] = item.ID
				}
				return ids
			}
			hcIDs := func(path string) []string {
				t.Helper()
				rec := doRequestAsUser(t, srv, carol, http.MethodGet, path, nil)
				require.Equal(t, http.StatusOK, rec.Code, "path %s: %s", path, rec.Body.String())
				var r ListHarnessConfigsResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &r))
				ids := make([]string, len(r.HarnessConfigs))
				for i, item := range r.HarnessConfigs {
					ids[i] = item.ID
				}
				return ids
			}

			assert.Contains(t, skillIDs("/api/v1/skills?scope=global"), globalSkill.ID)
			assert.NotContains(t, skillIDs("/api/v1/skills?scope=user&scopeId="+alice.ID), aliceSkill.ID)
			assert.NotContains(t, skillIDs("/api/v1/skills?scope=project&scopeId="+project.ID), projSkill.ID)

			assert.Contains(t, tplIDs("/api/v1/templates?scope=global"), globalTpl.ID)
			assert.NotContains(t, tplIDs("/api/v1/templates?scope=user&scopeId="+alice.ID), aliceTpl.ID)
			assert.NotContains(t, tplIDs("/api/v1/templates?scope=project&scopeId="+project.ID), projTpl.ID)

			assert.Contains(t, hcIDs("/api/v1/harness-configs?scope=global"), globalHC.ID)
			assert.NotContains(t, hcIDs("/api/v1/harness-configs?scope=user&scopeId="+alice.ID), aliceHC.ID)
			assert.NotContains(t, hcIDs("/api/v1/harness-configs?scope=project&scopeId="+project.ID), projHC.ID)

			// 6. Positive: once Carol is added as project-member, she CAN read Project's items.
			createTestUserWithProjectRole(t, s, carol.ID, carol.Email, project.ID, store.ProjectRoleMember)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/skills/"+projSkill.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/templates/"+projTpl.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, carol, http.MethodGet, "/api/v1/harness-configs/"+projHC.ID, nil).Code)

			// 7. Positive: built-in hub-admin (which holds skill.read) and super-admin
			// (which holds all catalog permissions) RETAIN full cross-user and
			// cross-project catalog access.
			hubAdmin := createSkillScopeAdmin(t, s, "ha-"+tc.name)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, hubAdmin, http.MethodGet, "/api/v1/skills/"+aliceSkill.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, hubAdmin, http.MethodGet, "/api/v1/skills/"+projSkill.ID, nil).Code)

			superAdmin := createScopeSuperAdmin(t, s, "sa-"+tc.name)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, superAdmin, http.MethodGet, "/api/v1/skills/"+aliceSkill.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, superAdmin, http.MethodGet, "/api/v1/skills/"+projSkill.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, superAdmin, http.MethodGet, "/api/v1/templates/"+aliceTpl.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, superAdmin, http.MethodGet, "/api/v1/templates/"+projTpl.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, superAdmin, http.MethodGet, "/api/v1/harness-configs/"+aliceHC.ID, nil).Code)
			assert.Equal(t, http.StatusOK, doRequestAsUser(t, srv, superAdmin, http.MethodGet, "/api/v1/harness-configs/"+projHC.ID, nil).Code)
		})
	}
}

// TestCatalogGrantContainment_SystemAuthorityProofAndMintTime verifies that
// SystemAuthorityProof and MintTimeSystemGrant (which share
// applyHubWideScopeFilters with Decide) contain custom system-scope roles the
// same way as built-in hub-member: project-scoped catalog authority is denied,
// while global-catalog mint eligibility is preserved, and hub-admin/super-admin
// retain project-scoped SystemAuthorityProof.
func TestCatalogGrantContainment_SystemAuthorityProofAndMintTime(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:   tid("proj-mint-contain"),
		Name: "Mint Contain Project",
		Slug: "mint-contain-project",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	customRole := seedCustomRoleDef(t, s, "hub-member-clone-mint", store.RoleScopeSystem, hubMemberPermissionIDs())
	carol := createNamedTestUser(t, s, "carol-mint-contain", store.UserRoleMember)
	_, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      carol.ID,
		RoleDefinitionID: customRole.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemDefaultRoleCreatedBy,
	})
	require.NoError(t, err)

	hubAdmin := createSkillScopeAdmin(t, s, "ha-mint-contain")
	superAdmin := createScopeSuperAdmin(t, s, "sa-mint-contain")

	carolPrincipal := PrincipalContext{Kind: PrincipalKindUser, ID: carol.ID}
	hubAdminPrincipal := PrincipalContext{Kind: PrincipalKindUser, ID: hubAdmin.ID}
	superAdminPrincipal := PrincipalContext{Kind: PrincipalKindUser, ID: superAdmin.ID}

	catalogPerms := []string{
		"skill.read", "skill.list",
		"template.read", "template.list",
		"harness_config.read", "harness_config.list",
	}

	for _, perm := range catalogPerms {
		t.Run(perm, func(t *testing.T) {
			class := ContemplatedProjectClass(perm)

			// Custom system-scope role does NOT grant project-scoped catalog authority.
			ok, err := srv.authzService.SystemAuthorityProof(ctx, carolPrincipal, project.ID, perm, class)
			require.NoError(t, err)
			assert.False(t, ok, "custom hub-member clone must not have SystemAuthorityProof for project-scoped %s", perm)

			// Custom system-scope role REMAINS mint-eligible for the global catalog.
			mintOK, err := srv.authzService.MintTimeSystemGrant(ctx, carolPrincipal, perm)
			require.NoError(t, err)
			assert.True(t, mintOK, "custom hub-member clone must remain mint-eligible for global catalog %s", perm)

			// Built-in super-admin retains project-scoped SystemAuthorityProof
			// for all catalog permissions; hub-admin retains it for skill.*
			// (the catalog permissions in hubAdminPermissionIDs).
			if perm == "skill.read" || perm == "skill.list" {
				haOK, err := srv.authzService.SystemAuthorityProof(ctx, hubAdminPrincipal, project.ID, perm, class)
				require.NoError(t, err)
				assert.True(t, haOK, "hub-admin must retain SystemAuthorityProof for %s", perm)
			}

			saOK, err := srv.authzService.SystemAuthorityProof(ctx, superAdminPrincipal, project.ID, perm, class)
			require.NoError(t, err)
			assert.True(t, saOK, "super-admin must retain SystemAuthorityProof for %s", perm)
		})
	}

	// Effective permissions report appliesInProjects=false for the custom
	// hub-member clone's catalog permissions, matching built-in hub-member.
	epResp, err := srv.authzService.ResolveEffectivePermissions(ctx, carolPrincipal, EffectiveScope{})
	require.NoError(t, err)
	byPerm := make(map[string]EffectivePermissionEntry, len(epResp.Permissions))
	for _, p := range epResp.Permissions {
		byPerm[p.ID] = p
	}
	for _, perm := range []string{"skill.read", "template.read", "harness_config.read"} {
		entry, found := byPerm[perm]
		require.True(t, found, "custom hub-member clone should hold %s at hub scope", perm)
		assert.False(t, entry.AppliesInProjects, "custom hub-member clone %s must report appliesInProjects=false", perm)
	}

	// Regression (R1): built-in global-catalog-author and custom system roles
	// carrying *_global permissions MUST remain mint-eligible for hub-boundary
	// skill.create_global / template.create_global (TargetClassKindHubResource).
	t.Run("global_catalog_author_and_custom_global_writer_mint_create_global", func(t *testing.T) {
		author := createNamedTestUser(t, s, "gca-mint-r1", store.UserRoleMember)
		gcaRole, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleGlobalCatalogAuthor, store.RoleScopeSystem)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      author.ID,
			RoleDefinitionID: gcaRole.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.AdminAPICreatedBy,
		})
		require.NoError(t, err)

		customWriter := createNamedTestUser(t, s, "custom-global-writer-r1", store.UserRoleMember)
		customWriterRole := seedCustomRoleDef(t, s, "custom-global-writer-r1", store.RoleScopeSystem, []string{
			"skill.create_global", "template.create_global",
		})
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      customWriter.ID,
			RoleDefinitionID: customWriterRole.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.AdminAPICreatedBy,
		})
		require.NoError(t, err)

		for _, u := range []*store.User{author, customWriter} {
			p := PrincipalContext{Kind: PrincipalKindUser, ID: u.ID}
			for _, perm := range []string{"skill.create_global", "template.create_global"} {
				ok, err := srv.authzService.MintTimeSystemGrant(ctx, p, perm)
				require.NoError(t, err)
				assert.True(t, ok, "user %s must retain MintTimeSystemGrant for %s", u.Email, perm)
			}
		}
	})

	// Regression (F1): a custom system-scope role holding only skill.register
	// (no hub-admin/super-admin) must agree across MintTimeSystemGrant,
	// session Decide, and hub-boundary UAT Decide on /api/v1/skill-registries.
	t.Run("custom_skill_register_role_mint_and_decide_agree", func(t *testing.T) {
		regMgr := createNamedTestUser(t, s, "custom-skill-reg-mgr", store.UserRoleMember)
		regRole := seedCustomRoleDef(t, s, "custom-skill-reg-role", store.RoleScopeSystem, []string{"skill.register"})
		_, err := s.CreateRoleBinding(ctx, &store.RoleBinding{
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      regMgr.ID,
			RoleDefinitionID: regRole.ID,
			ScopeType:        store.RoleScopeSystem,
			CreatedBy:        store.AdminAPICreatedBy,
		})
		require.NoError(t, err)

		// Mint-time check admits skill.register.
		p := PrincipalContext{Kind: PrincipalKindUser, ID: regMgr.ID}
		mintOK, err := srv.authzService.MintTimeSystemGrant(ctx, p, "skill.register")
		require.NoError(t, err)
		assert.True(t, mintOK, "custom skill.register role must pass MintTimeSystemGrant")

		// Session Decide admits GET and POST /api/v1/skill-registries.
		getRec := doRequestAsUser(t, srv, regMgr, http.MethodGet, "/api/v1/skill-registries", nil)
		assert.Equal(t, http.StatusOK, getRec.Code, "session GET /api/v1/skill-registries: %s", getRec.Body.String())

		postRec := doRequestAsUser(t, srv, regMgr, http.MethodPost, "/api/v1/skill-registries", CreateSkillRegistryRequest{
			Name:     "custom-role-reg-session",
			Endpoint: "https://example.invalid/custom-session",
		})
		assert.Equal(t, http.StatusCreated, postRec.Code, "session POST /api/v1/skill-registries: %s", postRec.Body.String())

		// Hub-boundary UAT minted with skill:register admits GET and POST /api/v1/skill-registries.
		tok := mintHubConfigToken(t, srv, regMgr.ID, hubBoundary(), "skill:register")
		uatGet := callWithKey(t, srv, tok, http.MethodGet, "/api/v1/skill-registries", nil)
		assert.Equal(t, http.StatusOK, uatGet.Code, "UAT GET /api/v1/skill-registries: %s", uatGet.Body.String())

		uatPost := callWithKey(t, srv, tok, http.MethodPost, "/api/v1/skill-registries", CreateSkillRegistryRequest{
			Name:     "custom-role-reg-uat",
			Endpoint: "https://example.invalid/custom-uat",
		})
		assert.Equal(t, http.StatusCreated, uatPost.Code, "UAT POST /api/v1/skill-registries: %s", uatPost.Body.String())
	})
}
