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

package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type projectSAListCaps struct {
	scope []string
	items map[string][]string
}

func listProjectSACapsAs(t *testing.T, deps *fakeDeps, svc *Service, user *store.User, projectID string) projectSAListCaps {
	t.Helper()
	return listSACapsAt(t, deps, svc, user, fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", projectID))
}

func listSACapsAt(t *testing.T, deps *fakeDeps, svc *Service, user *store.User, path string) projectSAListCaps {
	t.Helper()
	rec := doGCPRequest(t, deps, svc, userIdentityFor(user), http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp struct {
		Items []struct {
			ID  string              `json:"id"`
			Cap *authz.Capabilities `json:"_capabilities"`
		} `json:"items"`
		Cap *authz.Capabilities `json:"_capabilities"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	out := projectSAListCaps{items: map[string][]string{}}
	if resp.Cap != nil {
		out.scope = resp.Cap.Actions
	}
	for _, it := range resp.Items {
		if it.Cap != nil {
			out.items[it.ID] = it.Cap.Actions
		} else {
			out.items[it.ID] = nil
		}
	}
	return out
}

// TestListProjectGCPServiceAccounts_CapabilitiesMatchHandlers checks the
// register (create), mint, delete and verify capabilities the project list
// reports for a project owner, a project admin and plain members, on
// accounts the caller did and did not register, and that each reported value
// agrees with what the matching action handler does.
func TestListProjectGCPServiceAccounts_CapabilitiesMatchHandlers(t *testing.T) {
	deps, svc, s, _, _ := newT4aTestWithMinting(t)
	owner, _, _, project := setupGCPAuthzFixture(t, s)
	ctx := context.Background()

	admin := makeT4aProjectMemberUser(t, s, project, hubtestutil.TID("sa-caps-admin"), "Admin", store.GroupMemberRoleAdmin)
	member := makeT4aProjectMemberUser(t, s, project, hubtestutil.TID("sa-caps-member"), "Member", store.GroupMemberRoleMember)
	registrar := makeT4aProjectMemberUser(t, s, project, hubtestutil.TID("sa-caps-registrar"), "Registrar", store.GroupMemberRoleMember)

	// One account registered by a plain member, one by someone else entirely,
	// so neither the owner nor the admin registered any of them.
	byRegistrar := &store.GCPServiceAccount{
		ID: hubtestutil.TID("sa-caps-by-registrar"), Scope: store.ScopeProject, ScopeID: project.ID,
		Email: "by-registrar@gcp-proj.iam.gserviceaccount.com", ProjectID: "gcp-proj",
		CreatedBy: registrar.ID,
	}
	byOther := &store.GCPServiceAccount{
		ID: hubtestutil.TID("sa-caps-by-other"), Scope: store.ScopeProject, ScopeID: project.ID,
		Email: "by-other@gcp-proj.iam.gserviceaccount.com", ProjectID: "gcp-proj",
		CreatedBy: hubtestutil.TID("sa-caps-someone-else"),
	}
	require.NoError(t, s.CreateGCPServiceAccount(ctx, byRegistrar))
	require.NoError(t, s.CreateGCPServiceAccount(ctx, byOther))

	type want struct {
		create, mint, delete, verify bool
	}
	cases := []struct {
		name string
		user *store.User
		sa   map[string]want // per account: delete/verify only
		col  want            // collection: create/mint only
	}{
		{"owner", owner,
			map[string]want{byRegistrar.ID: {delete: true, verify: true}, byOther.ID: {delete: true, verify: true}},
			want{create: true, mint: true}},
		{"admin", admin,
			map[string]want{byRegistrar.ID: {delete: true, verify: true}, byOther.ID: {delete: true, verify: true}},
			want{create: true, mint: true}},
		{"member", member,
			map[string]want{byRegistrar.ID: {}, byOther.ID: {}},
			want{}},
		{"member_who_registered", registrar,
			map[string]want{byRegistrar.ID: {}, byOther.ID: {}},
			want{}},
	}

	paths := map[string]string{
		"nested": fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID),
		"flat":   fmt.Sprintf("/api/v1/gcp-service-accounts?scope=project&scopeId=%s", project.ID),
	}
	for _, tc := range cases {
		for route, path := range paths {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				got := listSACapsAt(t, deps, svc, tc.user, path)
				assert.Equal(t, tc.col.create, t4aContains(got.scope, "create"), "reported create")
				assert.Equal(t, tc.col.mint, t4aContains(got.scope, "mint"), "reported mint")
				for id, w := range tc.sa {
					caps, ok := got.items[id]
					require.True(t, ok, "account %s listed", id)
					assert.Equal(t, w.delete, t4aContains(caps, "delete"), "reported delete on %s", id)
					assert.Equal(t, w.verify, t4aContains(caps, "verify"), "reported verify on %s", id)
					// Read is reported as before.
					assert.Contains(t, caps, "read", "reported read on %s", id)
				}
			})
		}
	}

	// Where an action is not reported, its handler refuses it.
	for _, u := range []*store.User{member, registrar} {
		rec := doGCPRequest(t, deps, svc, userIdentityFor(u), http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID), map[string]string{})
		assert.Equal(t, http.StatusForbidden, rec.Code, "mint as %s", u.DisplayName)

		rec = doGCPRequest(t, deps, svc, userIdentityFor(u), http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts", project.ID),
			map[string]string{"email": "new@gcp-proj.iam.gserviceaccount.com"})
		assert.Equal(t, http.StatusForbidden, rec.Code, "create as %s", u.DisplayName)

		for _, id := range []string{byRegistrar.ID, byOther.ID} {
			rec = doGCPRequest(t, deps, svc, userIdentityFor(u), http.MethodPost,
				fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", project.ID, id), nil)
			assert.Equal(t, http.StatusForbidden, rec.Code, "verify %s as %s", id, u.DisplayName)

			rec = doGCPRequest(t, deps, svc, userIdentityFor(u), http.MethodDelete,
				fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s", project.ID, id), nil)
			assert.Equal(t, http.StatusForbidden, rec.Code, "delete %s as %s", id, u.DisplayName)
		}
	}

	// Where an action is reported, its handler allows it.
	rec := doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s/verify", project.ID, byOther.ID), nil)
	assert.Equal(t, http.StatusOK, rec.Code, "verify as admin: %s", rec.Body.String())
	rec = doGCPRequest(t, deps, svc, userIdentityFor(admin), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID), map[string]string{})
	assert.Equal(t, http.StatusCreated, rec.Code, "mint as admin: %s", rec.Body.String())
	rec = doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodDelete,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/%s", project.ID, byRegistrar.ID), nil)
	assert.Equal(t, http.StatusOK, rec.Code, "delete as owner: %s", rec.Body.String())
}

// TestListProjectGCPServiceAccounts_MintNotReportedWhenUnconfigured checks
// that an owner is not offered mint when the mint handler would refuse it
// because minting is not configured, while register is still offered.
func TestListProjectGCPServiceAccounts_MintNotReportedWhenUnconfigured(t *testing.T) {
	deps, svc, _, owner, _, _, project := newT4aAuthzTest(t)

	got := listProjectSACapsAs(t, deps, svc, owner, project.ID)
	assert.True(t, t4aContains(got.scope, "create"), "reported create")
	assert.False(t, t4aContains(got.scope, "mint"), "reported mint")

	rec := doGCPRequest(t, deps, svc, userIdentityFor(owner), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/gcp-service-accounts/mint", project.ID), map[string]string{})
	assert.NotEqual(t, http.StatusCreated, rec.Code)
}

// TestGCPServiceAccountCapabilities_ParityWithEnforcement checks the matrix of
// principal x service-account scope x action, verifying that per-item
// _capabilities produced by projectGCPServiceAccountCapabilities agree with
// live enforcement (gcpServiceAccountVerdict for read/delete/verify, and
// ReachableFromProject + CheckAccess for assign) across hub, project, user,
// malformed project, legacy parentless, and unknown scopes.
func TestGCPServiceAccountCapabilities_ParityWithEnforcement(t *testing.T) {
	deps, svc, s, _, _ := newT4aTestWithMinting(t)
	deps.authz = authz.NewAuthzServiceWithSeams(s, slog.Default(), authz.AuthzSeams{
		Classifier: nativeIdentityClassifier{},
		Attestor:   gcsTestAttestor{},
		Callers:    deps.Callers(),
		Identities: gcsAgentIdentities{},
	}, authz.AuthzWiring{})
	_, _, _, project := setupGCPAuthzFixture(t, s)
	ctx := context.Background()

	// Ensure project-member role matches production (pkg/hub/seed.go) by
	// including gcp_service_account.assign.
	if memberRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject); err == nil {
		if !t4aContains(memberRD.Permissions, "gcp_service_account.assign") {
			memberRD.Permissions = append(memberRD.Permissions, "gcp_service_account.assign")
			_, err = s.UpdateRoleDefinition(ctx, memberRD)
			require.NoError(t, err)
		}
	}

	// Seed principals representing each column of the matrix.
	hubAdminUser := &store.User{
		ID: hubtestutil.TID("parity-hub-admin"), Email: "parity-hub-admin@test.com",
		DisplayName: "Hub Admin", Role: store.UserRoleAdmin, Status: "active", Created: time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, hubAdminUser))
	ensureGCPHubMember(t, s, hubAdminUser.ID)
	grantT4aSuperAdmin(t, s, hubAdminUser.ID)
	// Give hubAdminUser active project membership so the hub-boundary UAT
	// passes Stage 4 ProjectTargetAdmission on project-scoped SAs (positive
	// control) while staying denied on hub-scoped and user-scoped SAs.
	hubtestutil.AddProjectMemberWithRole(t, s, project, hubAdminUser.ID, store.GroupMemberRoleMember)

	hubMemberUser := &store.User{
		ID: hubtestutil.TID("parity-hub-member"), Email: "parity-hub-member@test.com",
		DisplayName: "Hub Member", Role: store.UserRoleMember, Status: "active", Created: time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, hubMemberUser))
	ensureGCPHubMember(t, s, hubMemberUser.ID)

	creatorUser := makeT4aProjectMemberUser(t, s, project, hubtestutil.TID("parity-creator"), "Creator", store.GroupMemberRoleMember)
	projectMemberUser := makeT4aProjectMemberUser(t, s, project, hubtestutil.TID("parity-proj-member"), "Project Member", store.GroupMemberRoleMember)

	hubAdminIdent := principal.NewAuthenticatedUser(hubAdminUser.ID, hubAdminUser.Email, hubAdminUser.DisplayName, store.UserRoleAdmin, "api")
	hubMemberIdent := userIdentityFor(hubMemberUser)
	creatorIdent := userIdentityFor(creatorUser)
	projectMemberIdent := userIdentityFor(projectMemberUser)

	hubUAT := principal.NewScopedUserIdentityWithBoundaryAndDecoration(
		hubAdminIdent,
		principal.TokenBoundary{Kind: principal.BoundaryKindHub},
		[]string{"gcp_service_account:read", "gcp_service_account:verify", "gcp_service_account:assign", "gcp_service_account:list"},
		api.NewUUID(),
		permissions.FrozenPermissionCeiling{
			Version: permissions.CeilingVersionV1,
			PermissionIDs: []string{
				"gcp_service_account.read",
				"gcp_service_account.verify",
				"gcp_service_account.assign",
				"gcp_service_account.list",
			},
		},
		nil,
	)

	creatorHubUAT := principal.NewScopedUserIdentityWithBoundaryAndDecoration(
		creatorIdent,
		principal.TokenBoundary{Kind: principal.BoundaryKindHub},
		[]string{"gcp_service_account:read", "gcp_service_account:verify", "gcp_service_account:delete", "gcp_service_account:assign", "gcp_service_account:list"},
		api.NewUUID(),
		permissions.FrozenPermissionCeiling{
			Version: permissions.CeilingVersionV1,
			PermissionIDs: []string{
				"gcp_service_account.read",
				"gcp_service_account.verify",
				"gcp_service_account.delete",
				"gcp_service_account.assign",
				"gcp_service_account.list",
			},
		},
		nil,
	)

	creatorProjectUAT := principal.NewScopedUserIdentityWithBoundaryAndDecoration(
		creatorIdent,
		principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: project.ID},
		[]string{"gcp_service_account:read", "gcp_service_account:verify", "gcp_service_account:delete", "gcp_service_account:assign", "gcp_service_account:list"},
		api.NewUUID(),
		permissions.FrozenPermissionCeiling{
			Version: permissions.CeilingVersionV1,
			PermissionIDs: []string{
				"gcp_service_account.read",
				"gcp_service_account.verify",
				"gcp_service_account.delete",
				"gcp_service_account.assign",
				"gcp_service_account.list",
			},
		},
		nil,
	)

	agentIdent := &fakeAgentIdentity{
		id:        hubtestutil.TID("parity-agent"),
		projectID: project.ID,
		scopes:    []principal.AgentTokenScope{principal.ScopeProjectRead, principal.ScopeAgentSAAssign},
	}

	brokerIdent := &fakeBrokerIdentity{
		id: hubtestutil.TID("parity-broker"),
	}

	// Build service accounts for each scope (all created by creatorUser so
	// hubAdminUser, hubMemberUser, and projectMemberUser are non-creators).
	hubSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("parity-sa-hub"), Scope: store.ScopeHub, ScopeID: "hub-instance-1",
		Email: "parity-hub@p.iam.gserviceaccount.com", ProjectID: "p", CreatedBy: creatorUser.ID,
		Verified: true, VerificationStatus: store.GCPVerificationVerified,
	}
	projectSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("parity-sa-proj"), Scope: store.ScopeProject, ScopeID: project.ID,
		Email: "parity-proj@p.iam.gserviceaccount.com", ProjectID: "p", CreatedBy: creatorUser.ID,
		Verified: true, VerificationStatus: store.GCPVerificationVerified,
	}
	userSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("parity-sa-user"), Scope: store.ScopeUser, ScopeID: creatorUser.ID,
		Email: "parity-user@p.iam.gserviceaccount.com", ProjectID: "p", CreatedBy: creatorUser.ID,
		Verified: true, VerificationStatus: store.GCPVerificationVerified,
	}
	legacyParentlessSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("parity-sa-legacy"), Scope: "", ScopeID: "",
		Email: "parity-legacy@p.iam.gserviceaccount.com", ProjectID: "p", CreatedBy: creatorUser.ID,
		Verified: true, VerificationStatus: store.GCPVerificationVerified,
	}
	malformedProjectSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("parity-sa-malformed-proj"), Scope: store.ScopeProject, ScopeID: "",
		Email: "parity-malformed@p.iam.gserviceaccount.com", ProjectID: "p", CreatedBy: creatorUser.ID,
		Verified: true, VerificationStatus: store.GCPVerificationVerified,
	}
	unknownScopeSA := &store.GCPServiceAccount{
		ID: hubtestutil.TID("parity-sa-unknown"), Scope: "organization", ScopeID: "org-1",
		Email: "parity-unknown@p.iam.gserviceaccount.com", ProjectID: "p", CreatedBy: creatorUser.ID,
		Verified: true, VerificationStatus: store.GCPVerificationVerified,
	}
	for _, sa := range []*store.GCPServiceAccount{hubSA, projectSA, userSA} {
		require.NoError(t, s.CreateGCPServiceAccount(ctx, sa))
	}

	type wantCaps struct {
		read, delete, verify, assign bool
	}

	principals := []struct {
		name  string
		ident principal.Identity
	}{
		{"hub_admin", hubAdminIdent},
		{"hub_member", hubMemberIdent},
		{"creator", creatorIdent},
		{"project_member", projectMemberIdent},
		{"hub_boundary_uat", hubUAT},
		{"creator_hub_uat", creatorHubUAT},
		{"creator_project_uat", creatorProjectUAT},
		{"agent", agentIdent},
		{"broker", brokerIdent},
	}

	scopes := []struct {
		name string
		sa   *store.GCPServiceAccount
	}{
		{"hub", hubSA},
		{"project", projectSA},
		{"user", userSA},
		{"legacy_parentless", legacyParentlessSA},
		{"malformed_project", malformedProjectSA},
		{"unknown", unknownScopeSA},
	}

	// Expected advertised capabilities for each (principal, scope) pair.
	expected := map[string]map[string]wantCaps{
		"hub_admin": {
			"hub":               {read: true, delete: true, verify: true, assign: true},
			"project":           {read: true, delete: true, verify: true, assign: true},
			"user":              {read: false, delete: false, verify: false, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
		"hub_member": {
			"hub":               {read: true, delete: false, verify: false, assign: true},
			"project":           {read: true, delete: false, verify: false, assign: false},
			"user":              {read: false, delete: false, verify: false, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
		"creator": {
			"hub":               {read: true, delete: true, verify: true, assign: true},
			"project":           {read: true, delete: false, verify: false, assign: true},
			"user":              {read: true, delete: true, verify: true, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
		"project_member": {
			"hub":               {read: true, delete: false, verify: false, assign: true},
			"project":           {read: true, delete: false, verify: false, assign: true},
			"user":              {read: false, delete: false, verify: false, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
		"hub_boundary_uat": {
			"hub":               {read: false, delete: false, verify: false, assign: false},
			"project":           {read: true, delete: false, verify: false, assign: true},
			"user":              {read: false, delete: false, verify: false, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
		"creator_hub_uat": {
			"hub":               {read: false, delete: false, verify: false, assign: false},
			"project":           {read: true, delete: false, verify: false, assign: true},
			"user":              {read: false, delete: false, verify: false, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
		"creator_project_uat": {
			"hub":               {read: false, delete: false, verify: false, assign: false},
			"project":           {read: false, delete: false, verify: false, assign: true},
			"user":              {read: false, delete: false, verify: false, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
		"agent": {
			"hub":               {read: false, delete: false, verify: false, assign: false},
			"project":           {read: false, delete: false, verify: false, assign: false},
			"user":              {read: false, delete: false, verify: false, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
		"broker": {
			"hub":               {read: false, delete: false, verify: false, assign: false},
			"project":           {read: false, delete: false, verify: false, assign: false},
			"user":              {read: false, delete: false, verify: false, assign: false},
			"legacy_parentless": {read: false, delete: false, verify: false, assign: false},
			"malformed_project": {read: false, delete: false, verify: false, assign: false},
			"unknown":           {read: false, delete: false, verify: false, assign: false},
		},
	}

	authzSvc := deps.Authz()
	for _, p := range principals {
		for _, sc := range scopes {
			t.Run(p.name+"/"+sc.name, func(t *testing.T) {
				reqCtx := principal.ContextWithIdentity(deps.env.Callers.WithContext(ctx, p.ident), p.ident)
				rawCap := authzSvc.ComputeCapabilities(reqCtx, p.ident, authz.GcpServiceAccountResource(sc.sa))
				items := []GCPServiceAccountWithCapabilities{{GCPServiceAccount: *sc.sa, Cap: rawCap}}
				svc.projectGCPServiceAccountCapabilities(reqCtx, items, nil, "")
				got := items[0].Cap
				require.NotNil(t, got)

				want := expected[p.name][sc.name]
				assert.Equal(t, want.read, authz.CapabilityAllows(got, authzkernel.ActionRead), "read capability")
				assert.Equal(t, want.delete, authz.CapabilityAllows(got, authzkernel.ActionDelete), "delete capability")
				assert.Equal(t, want.verify, authz.CapabilityAllows(got, authzkernel.ActionVerify), "verify capability")
				assert.Equal(t, want.assign, authz.CapabilityAllows(got, authzkernel.ActionAssign), "assign capability")

				// Parity against live enforcement for read (non-project scopes),
				// delete, and verify.
				verdictActions := []authzkernel.Action{authzkernel.ActionDelete, authzkernel.ActionVerify}
				if sc.sa.Scope != store.ScopeProject {
					verdictActions = append([]authzkernel.Action{authzkernel.ActionRead}, verdictActions...)
				}
				for _, action := range verdictActions {
					verdict, err := svc.gcpServiceAccountVerdict(reqCtx, sc.sa, action)
					liveAllowed := err == nil && verdict.allowed
					if sc.sa.Scope == store.ScopeProject && sc.sa.ScopeID == "" {
						liveAllowed = false
					}
					if authz.CapabilityAllows(got, action) {
						assert.True(t, liveAllowed, "advertised %s must be allowed by live verdict", action)
					}
					assert.Equal(t, liveAllowed, authz.CapabilityAllows(got, action), "parity for %s", action)
				}

				// Parity against live enforcement for assign: ReachableFromProject && CheckAccess.
				liveAssign := sc.sa.ReachableFromProject(project.ID) &&
					authzSvc.CheckAccess(reqCtx, p.ident, authz.GcpServiceAccountResource(sc.sa), authzkernel.ActionAssign).Allowed
				assert.Equal(t, liveAssign, authz.CapabilityAllows(got, authzkernel.ActionAssign), "parity for assign")
			})
		}
	}
}

// TestGCPServiceAccountCapabilities_FlatByIDParity exercises the flat by-id
// endpoints (GET, POST /verify, DELETE) for user-scoped and hub-scoped
// accounts, confirming that _capabilities on GET matches what verify, delete,
// and assign actually permit — including for an admin creator on a user-scoped
// account (no assign advertised) and a non-creator admin (denied 404).
func TestGCPServiceAccountCapabilities_FlatByIDParity(t *testing.T) {
	deps, svc, s, _, _ := newT4aTestWithMinting(t)
	_, _, _, _ = setupGCPAuthzFixture(t, s)
	ctx := context.Background()

	adminCreator := &store.User{
		ID: hubtestutil.TID("flat-parity-admin-creator"), Email: "flat-parity-admin-creator@test.com",
		DisplayName: "Admin Creator", Role: store.UserRoleAdmin, Status: "active", Created: time.Now().UTC(),
	}
	otherAdmin := &store.User{
		ID: hubtestutil.TID("flat-parity-other-admin"), Email: "flat-parity-other-admin@test.com",
		DisplayName: "Other Admin", Role: store.UserRoleAdmin, Status: "active", Created: time.Now().UTC(),
	}
	memberCreator := &store.User{
		ID: hubtestutil.TID("flat-parity-member-creator"), Email: "flat-parity-member-creator@test.com",
		DisplayName: "Member Creator", Role: store.UserRoleMember, Status: "active", Created: time.Now().UTC(),
	}
	for _, u := range []*store.User{adminCreator, otherAdmin, memberCreator} {
		require.NoError(t, s.CreateUser(ctx, u))
		ensureGCPHubMember(t, s, u.ID)
	}
	grantT4aSuperAdmin(t, s, adminCreator.ID)
	grantT4aSuperAdmin(t, s, otherAdmin.ID)

	adminCreatorIdent := principal.NewAuthenticatedUser(adminCreator.ID, adminCreator.Email, adminCreator.DisplayName, store.UserRoleAdmin, "api")
	otherAdminIdent := principal.NewAuthenticatedUser(otherAdmin.ID, otherAdmin.Email, otherAdmin.DisplayName, store.UserRoleAdmin, "api")
	memberCreatorIdent := userIdentityFor(memberCreator)

	userSAByMember := mkSA(t, s, "flat-parity-user-member", "user-member@p.iam.gserviceaccount.com",
		store.ScopeUser, memberCreator.ID, memberCreator.ID)
	userSAByAdmin := mkSA(t, s, "flat-parity-user-admin", "user-admin@p.iam.gserviceaccount.com",
		store.ScopeUser, adminCreator.ID, adminCreator.ID)
	hubSA := mkSA(t, s, "flat-parity-hub", "hub-parity@p.iam.gserviceaccount.com",
		store.ScopeHub, "hub-instance-1", memberCreator.ID)

	// Non-creator admin is denied on user-scoped SA (404 on GET, verify, delete).
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, flatSAPath + userSAByMember.ID},
		{http.MethodPost, flatSAPath + userSAByMember.ID + "/verify"},
		{http.MethodDelete, flatSAPath + userSAByMember.ID},
	} {
		rec := doGCPRequest(t, deps, svc, otherAdminIdent, tc.method, tc.path, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "non-creator admin %s %s", tc.method, tc.path)
	}

	// Creator-held scoped user access tokens (both hub-boundary and
	// project-boundary) are denied on user-scoped SAs (404 on GET, verify,
	// delete) even when the token belongs to the creator.
	uatScopes := []string{
		"gcp_service_account:read",
		"gcp_service_account:verify",
		"gcp_service_account:delete",
		"gcp_service_account:assign",
		"gcp_service_account:list",
	}
	uatCeiling := permissions.FrozenPermissionCeiling{
		Version: permissions.CeilingVersionV1,
		PermissionIDs: []string{
			"gcp_service_account.read",
			"gcp_service_account.verify",
			"gcp_service_account.delete",
			"gcp_service_account.assign",
			"gcp_service_account.list",
		},
	}
	for _, tc := range []struct {
		name  string
		ident principal.Identity
		sa    *store.GCPServiceAccount
	}{
		{
			"member_creator_hub_uat",
			principal.NewScopedUserIdentityWithBoundaryAndDecoration(
				memberCreatorIdent,
				principal.TokenBoundary{Kind: principal.BoundaryKindHub},
				uatScopes, api.NewUUID(), uatCeiling, nil,
			),
			userSAByMember,
		},
		{
			"member_creator_project_uat",
			principal.NewScopedUserIdentityWithBoundaryAndDecoration(
				memberCreatorIdent,
				principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: hubtestutil.TID("flat-parity-proj")},
				uatScopes, api.NewUUID(), uatCeiling, nil,
			),
			userSAByMember,
		},
		{
			"admin_creator_hub_uat",
			principal.NewScopedUserIdentityWithBoundaryAndDecoration(
				adminCreatorIdent,
				principal.TokenBoundary{Kind: principal.BoundaryKindHub},
				uatScopes, api.NewUUID(), uatCeiling, nil,
			),
			userSAByAdmin,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, req := range []struct {
				method string
				path   string
			}{
				{http.MethodGet, flatSAPath + tc.sa.ID},
				{http.MethodPost, flatSAPath + tc.sa.ID + "/verify"},
				{http.MethodDelete, flatSAPath + tc.sa.ID},
			} {
				rec := doGCPRequest(t, deps, svc, tc.ident, req.method, req.path, nil)
				assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s %s", tc.name, req.method, req.path)
			}
		})
	}

	// Creator (both non-admin and admin) gets read/delete/verify and NO assign
	// on their user-scoped SA, and verify + delete succeed.
	for _, tc := range []struct {
		name  string
		ident principal.Identity
		sa    *store.GCPServiceAccount
	}{
		{"member_creator", memberCreatorIdent, userSAByMember},
		{"admin_creator", adminCreatorIdent, userSAByAdmin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doGCPRequest(t, deps, svc, tc.ident, http.MethodGet, flatSAPath+tc.sa.ID, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			got := decodeSAWithCaps(t, rec.Body.Bytes())
			require.NotNil(t, got.Cap)
			assert.Contains(t, got.Cap.Actions, string(authzkernel.ActionRead))
			assert.Contains(t, got.Cap.Actions, string(authzkernel.ActionDelete))
			assert.Contains(t, got.Cap.Actions, string(authzkernel.ActionVerify))
			assert.NotContains(t, got.Cap.Actions, string(authzkernel.ActionAssign),
				"user-scoped SA must never advertise assign")

			rec = doGCPRequest(t, deps, svc, tc.ident, http.MethodPost, flatSAPath+tc.sa.ID+"/verify", nil)
			assert.Equal(t, http.StatusOK, rec.Code, "verify user-scoped SA: %s", rec.Body.String())

			rec = doGCPRequest(t, deps, svc, tc.ident, http.MethodDelete, flatSAPath+tc.sa.ID, nil)
			assert.Equal(t, http.StatusOK, rec.Code, "delete user-scoped SA: %s", rec.Body.String())
		})
	}

	// Hub-scoped SA: other admin sees read/delete/verify/assign and verify succeeds.
	rec := doGCPRequest(t, deps, svc, otherAdminIdent, http.MethodGet, flatSAPath+hubSA.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeSAWithCaps(t, rec.Body.Bytes())
	require.NotNil(t, got.Cap)
	assert.Contains(t, got.Cap.Actions, string(authzkernel.ActionRead))
	assert.Contains(t, got.Cap.Actions, string(authzkernel.ActionDelete))
	assert.Contains(t, got.Cap.Actions, string(authzkernel.ActionVerify))
	assert.Contains(t, got.Cap.Actions, string(authzkernel.ActionAssign))

	rec = doGCPRequest(t, deps, svc, otherAdminIdent, http.MethodPost, flatSAPath+hubSA.ID+"/verify", nil)
	assert.Equal(t, http.StatusOK, rec.Code, "verify hub-scoped SA as admin: %s", rec.Body.String())
}
