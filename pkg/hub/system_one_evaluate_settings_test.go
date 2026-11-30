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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemonespec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

func seedTestSystemOneInstance(t *testing.T, s store.Store, name string, enabled bool, opts map[string]string) *store.SystemOneInstance {
	t.Helper()
	inst := &store.SystemOneInstance{
		ID:       api.NewUUID(),
		Name:     name,
		Adapter:  "typesafe",
		Model:    "jev-1.14.0",
		Endpoint: "https://api.typesafe.ai",
		Enabled:  enabled,
		Auth: store.SystemOneInstanceAuth{
			Kind:       systemoneprovider.InstanceAuthAPIKey,
			SecretName: "TEST_API_KEY",
		},
		Options: opts,
	}
	require.NoError(t, s.CreateSystemOneInstance(context.Background(), inst))
	return inst
}

// TestProjectSettings_SystemOneEvaluationValidationAndAuthz verifies S1a item 4
// write validation and authority rules (design §4.6, ptone/scion#10138):
//   - owner with human credentials can set mode, hub-credentialed allowlisted
//     subset, and default in subset;
//   - invalid mode, non-subset instance, project-scoped instance,
//     project_or_hub instance, and default outside subset are refused (400);
//   - agent callers and non-owner members are refused (403).
func TestProjectSettings_SystemOneEvaluationValidationAndAuthz(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-settings-owner@example.com",
		DisplayName: "Settings Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, owner))

	member := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-settings-member@example.com",
		DisplayName: "Settings Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, member))

	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a Settings Project",
		Slug:    "s1a-settings-proj",
		OwnerID: owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	bindEvalProjectRole(t, s, owner.ID, proj.ID, store.ProjectRoleOwner)
	bindEvalProjectRole(t, s, member.ID, proj.ID, store.ProjectRoleMember)

	// Seed Hub instances:
	// - inst-managed: no secret_scope (eligible)
	// - inst-hub: secret_scope=hub (eligible)
	// - inst-proj: secret_scope=project (ineligible)
	// - inst-proj-or-hub: secret_scope=project_or_hub (ineligible)
	// - inst-unlisted: hub-scoped, NOT in project allowlist (ineligible)
	seedTestSystemOneInstance(t, s, "inst-managed", true, nil)
	seedTestSystemOneInstance(t, s, "inst-hub", true, map[string]string{systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeHub})
	seedTestSystemOneInstance(t, s, "inst-proj", true, map[string]string{systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeProject})
	seedTestSystemOneInstance(t, s, "inst-proj-or-hub", true, map[string]string{systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeProjectOrHub})
	seedTestSystemOneInstance(t, s, "inst-unlisted", true, map[string]string{systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeHub})

	_, _, err := s.SetProjectSystemOneInstances(ctx, proj.ID, []string{"inst-managed", "inst-hub", "inst-proj", "inst-proj-or-hub"})
	require.NoError(t, err)

	settingsPath := "/api/v1/projects/" + proj.ID + "/settings"

	// 1. Non-owner member refused (403).
	rec := doRequestAsUser(t, srv, member, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluation": "users",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 2. Agent caller refused (403).
	agentIdent := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		ProjectID: proj.ID,
		Scopes:    ScopesForRole(AgentRoleFull),
	}}
	agentIdent.Subject = api.NewUUID()
	rec = doEvalIdentityReq(t, srv, agentIdent, CredentialContext{
		Kind: CredentialKindAgentJWT,
		ID:   "ajwt-settings",
	}, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluation": "users_and_agents",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 3. Invalid mode refused (400).
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluation": "everyone",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 4. Instance not in project allowlist refused (400).
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluationInstances": []string{"inst-unlisted"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 5. Project-scoped instance refused (400).
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluationInstances": []string{"inst-proj"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 6. project_or_hub-scoped instance refused (400).
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluationInstances": []string{"inst-proj-or-hub"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 7. Default outside evaluation subset refused (400).
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluationInstances":       []string{"inst-hub"},
		"systemOneEvaluationDefaultInstance": "inst-managed",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 8. Valid owner write with both hub-credentialed instances + valid default succeeds (200).
	rec = doRequestAsUser(t, srv, owner, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluation":                "users_and_agents",
		"systemOneEvaluationInstances":       []string{"inst-managed", "inst-hub"},
		"systemOneEvaluationDefaultInstance": "inst-hub",
	})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	updated, err := s.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	assert.Equal(t, "users_and_agents", updated.Annotations[projectSettingSystemOneEvaluation])
	assert.Equal(t, `["inst-hub","inst-managed"]`, updated.Annotations[projectSettingSystemOneEvaluationInstances])
	assert.Equal(t, "inst-hub", updated.Annotations[projectSettingSystemOneEvaluationDefaultInstance])
}

// TestProjectClone_ResetsSystemOneEvaluationModeToOff verifies that cloning a
// project removes scion.io/system-one-evaluation (absent == "off") while
// copying the subset and default annotations as-is (design §4.11, Q2 ruling).
func TestProjectClone_ResetsSystemOneEvaluationModeToOff(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	ownerID := hubConfigTokenUser(t, s, "s1a-clone-owner", store.SystemRoleHubMember)
	owner, err := s.GetUser(ctx, ownerID)
	require.NoError(t, err)

	src := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a Clone Source",
		Slug:    "s1a-clone-src",
		OwnerID: owner.ID,
		Annotations: map[string]string{
			projectSettingSystemOneEvaluation:                SystemOneEvaluationModeUsersAndAgents,
			projectSettingSystemOneEvaluationInstances:       `["inst-hub"]`,
			projectSettingSystemOneEvaluationDefaultInstance: "inst-hub",
		},
	}
	require.NoError(t, s.CreateProject(ctx, src))
	bindEvalProjectRole(t, s, owner.ID, src.ID, store.ProjectRoleOwner)

	rec := doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone", map[string]any{
		"name": "S1a Clone Dest",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	cloned, err := s.GetProjectBySlug(ctx, "s1a-clone-dest")
	require.NoError(t, err)

	_, hasMode := cloned.Annotations[projectSettingSystemOneEvaluation]
	assert.False(t, hasMode, "clone must remove scion.io/system-one-evaluation so effective mode defaults to off")
	assert.Equal(t, `["inst-hub"]`, cloned.Annotations[projectSettingSystemOneEvaluationInstances])
	assert.Equal(t, "inst-hub", cloned.Annotations[projectSettingSystemOneEvaluationDefaultInstance])

	eff, err := srv.EffectiveSystemOneEvaluationConfig(ctx, cloned)
	require.NoError(t, err)
	assert.Equal(t, SystemOneEvaluationModeOff, eff.Mode)
	assert.Empty(t, eff.Instances)
	assert.Empty(t, eff.DefaultInstance)
}

// TestEffectiveSystemOneEvaluationConfig_ReIntersection verifies that
// EffectiveSystemOneEvaluationConfig re-intersects stored settings at read time
// against the current project allowlist and live Hub instance hub-credential
// eligibility (design §§4.6, 4.11).
func TestEffectiveSystemOneEvaluationConfig_ReIntersection(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	instA := seedTestSystemOneInstance(t, s, "inst-a", true, map[string]string{systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeHub})
	seedTestSystemOneInstance(t, s, "inst-b", true, nil)

	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a ReIntersect Project",
		Slug:    "s1a-reintersect-proj",
		OwnerID: api.NewUUID(),
		Annotations: map[string]string{
			projectSettingSystemOneEvaluation:                SystemOneEvaluationModeUsersAndAgents,
			projectSettingSystemOneEvaluationInstances:       `["inst-a","inst-b"]`,
			projectSettingSystemOneEvaluationDefaultInstance: "inst-a",
		},
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	_, _, err := s.SetProjectSystemOneInstances(ctx, proj.ID, []string{"inst-a", "inst-b"})
	require.NoError(t, err)

	// 1. Both allowlisted and hub-credentialed -> both present, default kept.
	eff, err := srv.EffectiveSystemOneEvaluationConfig(ctx, proj)
	require.NoError(t, err)
	assert.Equal(t, SystemOneEvaluationModeUsersAndAgents, eff.Mode)
	assert.Equal(t, []string{"inst-a", "inst-b"}, eff.Instances)
	assert.Equal(t, "inst-a", eff.DefaultInstance)

	// 2. Remove inst-b from project allowlist -> inst-b dropped, inst-a + default kept.
	_, _, err = s.RemoveProjectSystemOneInstance(ctx, proj.ID, "inst-b")
	require.NoError(t, err)
	eff, err = srv.EffectiveSystemOneEvaluationConfig(ctx, proj)
	require.NoError(t, err)
	assert.Equal(t, []string{"inst-a"}, eff.Instances)
	assert.Equal(t, "inst-a", eff.DefaultInstance)

	// 3. Switch inst-a to project-scoped secret -> inst-a dropped AND default cleared.
	instA.Options = map[string]string{systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeProject}
	require.NoError(t, s.UpdateSystemOneInstance(ctx, instA))
	eff, err = srv.EffectiveSystemOneEvaluationConfig(ctx, proj)
	require.NoError(t, err)
	assert.Empty(t, eff.Instances)
	assert.Empty(t, eff.DefaultInstance)
}

// TestServer_SystemOneEvaluateRuleConsumerRegistration verifies that hub.New
// registers consumer system_one_evaluate with GrantIO(system_one) only (no CEL)
// and binds evaluate@v1 exclusively to system_one_evaluate (design §5).
func TestServer_SystemOneEvaluateRuleConsumerRegistration(t *testing.T) {
	srv, _ := testServer(t)
	eng := srv.RuleEngine()
	require.NotNil(t, eng)

	assert.True(t, eng.Supports(systemone.EvaluateConsumerName, systemone.DialectName))
	assert.False(t, eng.Supports(systemone.EvaluateConsumerName, ruleengine.DialectCEL))
	assert.False(t, eng.Supports("unregistered_eval_consumer", systemone.DialectName))

	setEvalExperimentOverrides(t, srv, map[string]bool{experiments.SystemOne: true})

	rawRule := `{"dialect":"system_one","inputs":["input.text"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Check"}],"output":{"question":"q1"}}}`
	for _, other := range []string{"trigger", "message_policy"} {
		_, err := eng.Compile(
			context.Background(),
			systemone.DialectName,
			rawRule,
			ruleengine.Kind(systemonespec.KindJudgmentBool),
			ruleengine.EnvironmentRef{Consumer: other, Name: systemonespec.EvaluateEnvironmentName},
		)
		require.Error(t, err, "consumer %q must not compile against evaluate environment", other)
	}
}

// TestProjectSettings_SystemOneEvaluationOwnerOrAdminGuard pins the
// projectSystemOneOwnerOrAdminRule call site in
// validateSystemOneEvaluationSettings (ptone/scion#10138, review R2).
// Both callers hold project.update (proven by a 200 positive control on an
// unrelated setting) so removing the guard while ActionUpdate passes would
// silently admit their writes:
//   - a test_hub_admin identity (refused by testAdminPolicyRefuses), and
//   - a human Hub admin's hub-boundary scoped UAT with project:update who is
//     not a project owner or admin on the target project.
func TestProjectSettings_SystemOneEvaluationOwnerOrAdminGuard(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	srv.testAdminGate = testAdminGate{hubAdmin: true, hubID: "test-hub", hubClass: "test"}

	owner := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-guard-owner@example.com",
		DisplayName: "Guard Owner",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, owner))

	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "S1a Guard Project",
		Slug:    "s1a-guard-proj",
		OwnerID: owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	bindEvalProjectRole(t, s, owner.ID, proj.ID, store.ProjectRoleOwner)

	seedTestSystemOneInstance(t, s, "inst-hub", true, map[string]string{
		systemoneprovider.OptionSecretScope: systemoneprovider.SecretScopeHub,
	})
	_, _, err := s.SetProjectSystemOneInstances(ctx, proj.ID, []string{"inst-hub"})
	require.NoError(t, err)

	hubAdminRole, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)

	// Caller 1: test_hub_admin identity (holds hub-admin -> project.update is
	// testAdminPolicyAllow, but projectSystemOneOwnerOrAdminRule refuses).
	exp := time.Now().Add(30 * time.Minute)
	issuedBy := owner.ID
	issuanceID := api.NewUUID()
	testAdmin := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-guard-test-admin@" + store.TestHubAdminEmailDomain,
		DisplayName: "Test Hub Admin",
		Role:        store.TestAdminRole(store.UserKindTestHubAdmin),
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestHubAdmin,
		ExpiresAt:   &exp,
		IssuedBy:    &issuedBy,
		IssuanceID:  &issuanceID,
	}
	_, err = s.CreateTestAdminUser(ctx, testAdmin, hubAdminRole.ID)
	require.NoError(t, err)

	// Caller 2: human Hub admin's hub-boundary scoped UAT with project:update
	// (not bound as owner or admin on proj).
	hubAdmin := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-guard-hub-admin@example.com",
		DisplayName: "Hub Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, hubAdmin))
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: hubAdminRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      hubAdmin.ID,
		ScopeType:        store.RoleScopeSystem,
	})
	require.NoError(t, err)
	hubAdminUAT := mintEvalUAT(t, srv, hubAdmin, hubBoundary(), "project:update")

	settingsPath := "/api/v1/projects/" + proj.ID + "/settings"

	evalBodies := []struct {
		name string
		body map[string]any
	}{
		{
			name: "systemOneEvaluation",
			body: map[string]any{"systemOneEvaluation": "users"},
		},
		{
			name: "systemOneEvaluationInstances",
			body: map[string]any{"systemOneEvaluationInstances": []string{"inst-hub"}},
		},
		{
			name: "systemOneEvaluationDefaultInstance",
			body: map[string]any{"systemOneEvaluationDefaultInstance": "inst-hub"},
		},
	}

	callers := []struct {
		name      string
		maxTurns  int
		doRequest func(body map[string]any) *httptest.ResponseRecorder
	}{
		{
			name:     "test_hub_admin",
			maxTurns: 10,
			doRequest: func(body map[string]any) *httptest.ResponseRecorder {
				return doRequestAsUser(t, srv, testAdmin, http.MethodPut, settingsPath, body)
			},
		},
		{
			name:     "hub_admin_scoped_uat",
			maxTurns: 12,
			doRequest: func(body map[string]any) *httptest.ResponseRecorder {
				return doEvalBearerReq(t, srv, http.MethodPut, settingsPath, hubAdminUAT, body)
			},
		},
	}

	for _, c := range callers {
		t.Run(c.name, func(t *testing.T) {
			// Positive control: caller passes ActionUpdate on an unrelated setting.
			posRec := c.doRequest(map[string]any{"defaultMaxTurns": c.maxTurns})
			require.Equal(t, http.StatusOK, posRec.Code,
				"positive control PUT defaultMaxTurns must succeed: %s", posRec.Body.String())

			before, err := s.GetProject(ctx, proj.ID)
			require.NoError(t, err)
			wantMode := before.Annotations[projectSettingSystemOneEvaluation]
			wantInstances := before.Annotations[projectSettingSystemOneEvaluationInstances]
			wantDefault := before.Annotations[projectSettingSystemOneEvaluationDefaultInstance]

			// Each System One evaluation key must be refused with 403 and leave annotations unchanged.
			for _, tc := range evalBodies {
				rec := c.doRequest(tc.body)
				assert.Equal(t, http.StatusForbidden, rec.Code,
					"%s PUT %s must be refused by projectSystemOneOwnerOrAdminRule: %s",
					c.name, tc.name, rec.Body.String())

				after, err := s.GetProject(ctx, proj.ID)
				require.NoError(t, err)
				assert.Equal(t, wantMode, after.Annotations[projectSettingSystemOneEvaluation],
					"mode annotation must stay unchanged after refused %s PUT", tc.name)
				assert.Equal(t, wantInstances, after.Annotations[projectSettingSystemOneEvaluationInstances],
					"instances annotation must stay unchanged after refused %s PUT", tc.name)
				assert.Equal(t, wantDefault, after.Annotations[projectSettingSystemOneEvaluationDefaultInstance],
					"default instance annotation must stay unchanged after refused %s PUT", tc.name)
			}
		})
	}
}
