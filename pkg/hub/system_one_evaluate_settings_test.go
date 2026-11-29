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
	"testing"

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
	bindProjectRole(t, s, owner.ID, proj.ID, store.ProjectRoleOwner)
	bindProjectRole(t, s, member.ID, proj.ID, store.ProjectRoleMember)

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
	ownerIdent := NewAuthenticatedUser(owner.ID, owner.Email, owner.DisplayName, owner.Role, "api")
	memberIdent := NewAuthenticatedUser(member.ID, member.Email, member.DisplayName, member.Role, "api")

	// 1. Non-owner member refused (403).
	rec := doRequestAsUser(t, srv, memberIdent, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluation": "users",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 2. Agent caller refused (403).
	agentIdent := &agentIdentityWrapper{claims: &AgentTokenClaims{
		ProjectID: proj.ID,
		Scopes:    ScopesForRole(AgentRoleFull),
	}}
	agentIdent.claims.Subject = api.NewUUID()
	rec = doRequestWithIdentity(t, srv, agentIdent, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluation": "users_and_agents",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 3. Invalid mode refused (400).
	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluation": "everyone",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 4. Instance not in project allowlist refused (400).
	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluationInstances": []string{"inst-unlisted"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 5. Project-scoped instance refused (400).
	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluationInstances": []string{"inst-proj"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 6. project_or_hub-scoped instance refused (400).
	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluationInstances": []string{"inst-proj-or-hub"},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 7. Default outside evaluation subset refused (400).
	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodPut, settingsPath, map[string]any{
		"systemOneEvaluationInstances":       []string{"inst-hub"},
		"systemOneEvaluationDefaultInstance": "inst-managed",
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 8. Valid owner write with both hub-credentialed instances + valid default succeeds (200).
	rec = doRequestAsUser(t, srv, ownerIdent, http.MethodPut, settingsPath, map[string]any{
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

	owner := &store.User{
		ID:          api.NewUUID(),
		Email:       "s1a-clone-owner@example.com",
		DisplayName: "Clone Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	bindSystemRole(t, s, owner.ID, store.SystemRoleHubMember)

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
	bindProjectRole(t, s, owner.ID, src.ID, store.ProjectRoleOwner)

	ownerIdent := NewAuthenticatedUser(owner.ID, owner.Email, owner.DisplayName, owner.Role, "api")
	rec := doRequestAsUser(t, srv, ownerIdent, http.MethodPost, "/api/v1/projects/"+src.ID+"/clone", map[string]any{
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

	setExperimentEnabled(t, srv, experiments.SystemOne, true)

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
