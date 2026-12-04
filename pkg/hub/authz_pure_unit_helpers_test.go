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
	"log/slog"
	"sort"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var pureTestUUIDNamespace = uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8")

func pureTID(name string) string {
	return uuid.NewSHA1(pureTestUUIDNamespace, []byte("pure-authz:"+name)).String()
}

type pureStubAgent struct {
	id        string
	projectID string
	ancestry  []string
	scopes    []principal.AgentTokenScope
}

func (a *pureStubAgent) ID() string        { return a.id }
func (a *pureStubAgent) Type() string      { return "agent" }
func (a *pureStubAgent) ProjectID() string { return a.projectID }
func (a *pureStubAgent) Scopes() []principal.AgentTokenScope {
	return append([]principal.AgentTokenScope(nil), a.scopes...)
}
func (a *pureStubAgent) HasScope(s principal.AgentTokenScope) bool {
	for _, sc := range a.scopes {
		if sc == s {
			return true
		}
	}
	return false
}
func (a *pureStubAgent) Ancestry() []string { return append([]string(nil), a.ancestry...) }
func (a *pureStubAgent) OriginUserID() string {
	if len(a.ancestry) > 0 {
		return a.ancestry[0]
	}
	return ""
}
func (a *pureStubAgent) TokenID() string { return "pure-jti-" + a.id }

func pureAgentToken(id, projectID string, ancestry []string, scopes []AgentTokenScope) AgentIdentity {
	return &pureStubAgent{id: id, projectID: projectID, ancestry: ancestry, scopes: scopes}
}

type pureStubFederatedAgent struct {
	pureStubAgent
}

func pureFederatedAgent(id, projectID string, ancestry []string, scopes []AgentTokenScope) AgentIdentity {
	return &pureStubFederatedAgent{pureStubAgent: pureStubAgent{id: id, projectID: projectID, ancestry: ancestry, scopes: scopes}}
}

type pureUnitClassifier struct{}

func (pureUnitClassifier) Contexts(id principal.Identity) (authzkernel.PrincipalContext, principal.CredentialContext, bool) {
	if ag, ok := id.(*pureStubFederatedAgent); ok && ag != nil {
		return authzkernel.PrincipalContext{Kind: PrincipalKindFederatedAgent, ID: ag.id, Identity: ag},
			principal.CredentialContext{Kind: principal.CredentialKindFederation, Type: ag.Type()},
			true
	}
	if ag, ok := id.(*pureStubAgent); ok && ag != nil {
		return authzkernel.PrincipalContext{Kind: PrincipalKindAgent, ID: ag.id, Identity: ag},
			principal.CredentialContext{Kind: CredentialKindAgentJWT, Type: string(CredentialKindAgentJWT)},
			true
	}
	if st, ok := id.(*matAssocStubAgentIdentity); ok && st != nil && st.agent != nil {
		return authzkernel.PrincipalContext{Kind: PrincipalKindAgent, ID: st.agent.ID, Identity: st},
			principal.CredentialContext{Kind: CredentialKindAgentJWT, Type: string(CredentialKindAgentJWT)},
			true
	}
	return authzkernel.PrincipalContext{}, principal.CredentialContext{}, false
}
func (pureUnitClassifier) LegacyPreSplitAgentJWT(principal.AgentIdentity) bool { return false }
func (pureUnitClassifier) EffectSource(id principal.Identity) (hubdeps.EffectSourceKind, string) {
	if ag, ok := id.(*pureStubAgent); ok && ag != nil && ag.id != "" {
		return hubdeps.EffectSourceHubAgentJWT, ag.id
	}
	return hubdeps.EffectSourceNone, ""
}

type pureUnitAttestor struct{}

func (pureUnitAttestor) AncestryIsHubAttested(id principal.Identity) bool {
	switch v := id.(type) {
	case *pureStubAgent:
		return v != nil
	case *matAssocStubAgentIdentity:
		return v != nil && v.agent != nil
	default:
		return false
	}
}

type pureUnitIdentities struct{}

func (pureUnitIdentities) StoredAgent(ag *store.Agent) principal.AgentIdentity {
	if ag == nil {
		return nil
	}
	return &matAssocStubAgentIdentity{agent: ag}
}
func (pureUnitIdentities) AgentToken(subject, projectID string, ancestry []string, scopes []principal.AgentTokenScope) principal.AgentIdentity {
	return &pureStubAgent{id: subject, projectID: projectID, ancestry: ancestry, scopes: scopes}
}

func pureUnitSeams() authzSeams {
	return authzSeams{
		Classifier: pureUnitClassifier{},
		Attestor:   pureUnitAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: pureUnitIdentities{},
	}
}

func newPureAuthz(st store.Store) *AuthzService {
	return newAuthzServiceWithSeams(st, slog.Default(), pureUnitSeams(), authzWiring{})
}

type pureFakeProgenyAdapter struct {
	kind    string
	perms   []string
	sources []SharingSource
	err     error
}

func (f pureFakeProgenyAdapter) Kind() string              { return f.kind }
func (f pureFakeProgenyAdapter) ReadPermissions() []string { return f.perms }
func (f pureFakeProgenyAdapter) Sources(context.Context, ProgenyQuery) ([]SharingSource, error) {
	return f.sources, f.err
}

func pureReleaseBuiltinProgenyAdapter(t *testing.T, a *AuthzService, kind string) {
	t.Helper()
	require.True(t, progenyOptInKinds[kind], "kind %q has no built-in adapter", kind)
	a.progenyAdapters.mu.Lock()
	defer a.progenyAdapters.mu.Unlock()
	if a.progenyAdapters.builtinReleased == nil {
		a.progenyAdapters.builtinReleased = map[string]bool{}
	}
	a.progenyAdapters.builtinReleased[kind] = true
}

type pureGoldenFixture struct {
	authz            *AuthzService
	store            store.Store
	projectAlpha     *store.Project
	projectBeta      *store.Project
	superAdminID     string
	memberAlphaID    string
	memberNoneID     string
	projectOwnerID   string
	projectAdminID   string
	secretID         string
	envVarID         string
	skillInjectionID string
}

func newPureGoldenFixture(t *testing.T) *pureGoldenFixture {
	t.Helper()
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	_ = st.DeleteHubSetting(ctx, "migration_delegation_edge_backfill_v1")

	f := &pureGoldenFixture{
		authz:            newPureAuthz(st),
		store:            st,
		superAdminID:     pureTID("golden-superadmin"),
		memberAlphaID:    pureTID("golden-member-alpha"),
		memberNoneID:     pureTID("golden-member-none"),
		projectOwnerID:   pureTID("golden-proj-owner"),
		projectAdminID:   pureTID("golden-proj-admin"),
		secretID:         pureTID("golden-secret"),
		envVarID:         pureTID("golden-envvar"),
		skillInjectionID: pureTID("golden-skill-inj"),
	}

	f.projectAlpha = &store.Project{ID: pureTID("golden-project-alpha"), Name: "Alpha", Slug: "golden-alpha", OwnerID: f.projectOwnerID}
	f.projectBeta = &store.Project{ID: pureTID("golden-project-beta"), Name: "Beta", Slug: "golden-beta", OwnerID: f.superAdminID}
	require.NoError(t, st.CreateProject(ctx, f.projectAlpha))
	require.NoError(t, st.CreateProject(ctx, f.projectBeta))

	for _, u := range []struct {
		id, email, role string
	}{
		{f.superAdminID, "superadmin@golden.test", store.UserRoleAdmin},
		{f.projectOwnerID, "projowner@golden.test", store.UserRoleMember},
		{f.projectAdminID, "projadmin@golden.test", store.UserRoleMember},
		{f.memberAlphaID, "member-alpha@golden.test", store.UserRoleMember},
		{f.memberNoneID, "member-none@golden.test", store.UserRoleMember},
	} {
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID: u.id, Email: u.email, DisplayName: u.email, Role: u.role, Status: store.UserStatusActive,
		}))
	}

	allPerms := make([]string, 0, len(permissions.Registry))
	for _, p := range permissions.Registry {
		allPerms = append(allPerms, p.ID)
	}
	projectPerms := []string{
		"project.read", "project.secret_read", "project.env_read",
		"secret.read", "env_var.read", "skill.read",
		"agent.create", "agent.read", "agent.update", "agent.delete", "agent.attach", "agent.message",
	}
	for _, def := range []struct {
		name, scope string
		perms       []string
	}{
		{store.SystemRoleSuperAdmin, store.RoleScopeSystem, allPerms},
		{store.ProjectRoleOwner, store.RoleScopeProject, projectPerms},
		{store.ProjectRoleAdmin, store.RoleScopeProject, projectPerms},
		{store.ProjectRoleMember, store.RoleScopeProject, projectPerms},
	} {
		if _, gerr := st.GetRoleDefinitionByName(ctx, def.name, def.scope); gerr != nil {
			_, cerr := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
				Name:        def.name,
				ScopeType:   def.scope,
				Permissions: def.perms,
			})
			require.NoError(t, cerr)
		}
	}

	bindRole := func(userID, roleName, scopeType, scopeID string) {
		rd, rerr := st.GetRoleDefinitionByName(ctx, roleName, scopeType)
		require.NoError(t, rerr)
		createdBy := "test"
		if roleName == store.SystemRoleSuperAdmin {
			createdBy = store.SystemReconcileCreatedBy
		}
		_, berr := st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        scopeType,
			ScopeID:          scopeID,
			CreatedBy:        createdBy,
		})
		require.NoError(t, berr)
	}
	bindRole(f.superAdminID, store.SystemRoleSuperAdmin, store.RoleScopeSystem, "")
	bindRole(f.projectOwnerID, store.ProjectRoleOwner, store.RoleScopeProject, f.projectAlpha.ID)
	bindRole(f.projectAdminID, store.ProjectRoleAdmin, store.RoleScopeProject, f.projectAlpha.ID)
	bindRole(f.memberAlphaID, store.ProjectRoleMember, store.RoleScopeProject, f.projectAlpha.ID)

	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID: f.secretID, Key: "GOLDEN_SECRET", EncryptedValue: "enc",
		Scope: store.ScopeUser, ScopeID: f.projectOwnerID,
		SecretType: store.SecretTypeEnvironment, Target: "GOLDEN_SECRET",
		AllowProgeny: true, CreatedBy: f.projectOwnerID,
	}))
	require.NoError(t, st.CreateEnvVar(ctx, &store.EnvVar{
		ID: f.envVarID, Key: "GOLDEN_ENV", Value: "v",
		Scope: store.ScopeUser, ScopeID: f.projectOwnerID,
		InjectionMode: store.InjectionModeAlways, AllowProgeny: true,
	}))
	return f
}

func pureDecidePerm(a *AuthzService, id Identity, res Resource, action Action, perm string, explain bool) Decision {
	return a.Decide(context.Background(), AuthzRequest{
		Principal:  a.principalContext(id),
		Credential: a.credentialContext(id),
		Resource:   res,
		Action:     action,
		Permission: perm,
		Explain:    explain,
	})
}

func pureRelationshipResult(t *testing.T, d Decision, rule RelationshipRuleID) RelationshipCandidateResult {
	t.Helper()
	require.NotNil(t, d.Provenance, "explain provenance")
	for _, r := range d.Provenance.Relationships {
		if r.Rule == rule {
			return r
		}
	}
	t.Fatalf("no relationship candidate result for %q in %+v", rule, d.Provenance.Relationships)
	return RelationshipCandidateResult{}
}

func pureSeedExecutionAgent(t *testing.T, st store.Store, agentID, projectID string, ancestry []string, edgeDelegator string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID: agentID, Slug: "pure-" + agentID[:8], Name: "pure-" + agentID[:8],
		ProjectID: projectID, Phase: "running",
		OwnerID: edgeDelegator, CreatedBy: edgeDelegator, Ancestry: ancestry,
	}))
	delegatorType := store.DelegationPrincipalUser
	if len(ancestry) > 1 && edgeDelegator == ancestry[len(ancestry)-1] {
		delegatorType = store.DelegationPrincipalAgent
	}
	require.NoError(t, st.CreateDelegationEdge(ctx, &store.DelegationEdge{
		ID: pureTID("edge-" + agentID), DelegatorType: delegatorType, DelegatorID: edgeDelegator,
		DelegateType: store.DelegationPrincipalAgent, DelegateID: agentID,
		ScopeType: store.RoleScopeProject, ScopeID: projectID, Role: string(AgentRoleFull), Active: true,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourcePrincipalKind:  store.DelegationPrincipalUser,
			SourcePrincipalID:    ancestry[0],
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))
}

func pureSetBackfillCompleted(t *testing.T, st store.Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.GetHubSetting(ctx, "migration_delegation_edge_backfill_v1"); err == nil {
		return
	}
	_, err := st.UpsertHubSetting(ctx, "migration_delegation_edge_backfill_v1",
		json.RawMessage(`{"schema_version":1,"completed":true}`), "migration", 0, "seeded")
	require.NoError(t, err)
}

func pureAllRegisteredAgentScopes() []AgentTokenScope {
	seen := map[string]bool{}
	var out []AgentTokenScope
	for _, p := range permissions.Registry {
		for _, s := range p.AgentScopes {
			if !seen[s] {
				seen[s] = true
				out = append(out, AgentTokenScope(s))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func pureCreateDCEdge(t *testing.T, st store.Store, delegatorType, delegatorID, delegateType, delegateID, scopeType, scopeID, role string) {
	t.Helper()
	require.NoError(t, st.CreateDelegationEdge(context.Background(), &store.DelegationEdge{
		ID:            pureTID("edge-" + delegatorID + "-" + delegateID),
		DelegatorType: delegatorType,
		DelegatorID:   delegatorID,
		DelegateType:  delegateType,
		DelegateID:    delegateID,
		ScopeType:     scopeType,
		ScopeID:       scopeID,
		Role:          role,
		Active:        true,
	}))
}

func pureCreateUser(t *testing.T, st store.Store, userID, email, projectID, projectRole string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: userID, Email: email, DisplayName: email, Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	if projectID != "" && projectRole != "" {
		rd, err := st.GetRoleDefinitionByName(ctx, projectRole, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        "test",
		})
		require.NoError(t, err)
	}
}

func pureWithTestProgenyPolicyRow(t *testing.T, kind, permissionID string) {
	t.Helper()
	orig := permissions.RelationshipPolicies
	rows := append([]permissions.RelationshipPolicy(nil), orig...)
	rows = append(rows, permissions.RelationshipPolicy{
		Relationship:   string(RelationshipRuleProgeny),
		PrincipalKinds: []string{"agent"},
		ResourceType:   kind,
		PermissionIDs:  []string{permissionID},
		ReadOnly:       true,
	})
	permissions.RelationshipPolicies = rows
	t.Cleanup(func() { permissions.RelationshipPolicies = orig })
}

func pureWithDeliveryCredentialKinds(t *testing.T, kinds ...CredentialKind) {
	t.Helper()
	set := map[CredentialKind]struct{}{}
	for _, k := range kinds {
		set[k] = struct{}{}
	}
	deliveryCredentialKindsMu.Lock()
	saved := deliveryCredentialKinds
	deliveryCredentialKinds = set
	deliveryCredentialKindsMu.Unlock()
	t.Cleanup(func() {
		deliveryCredentialKindsMu.Lock()
		deliveryCredentialKinds = saved
		deliveryCredentialKindsMu.Unlock()
	})
}

var pureNotAdmittedReasons = []string{
	"not admitted by credential policy",
	"credential kind not admitted",
	"credential kind is not admitted for this permission",
	"delivery credential is limited to deliver permissions",
	"delivery permission requires an internal delivery credential",
}

func pureAssertRequestNotAdmitted(t *testing.T, d Decision, msg string) {
	t.Helper()
	assert.False(t, d.Allowed, "%s: reason %q", msg, d.Reason)
	assert.Contains(t, pureNotAdmittedReasons, d.Reason, "%s: unexpected deny reason %q", msg, d.Reason)
}
