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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// seedT4aRolesAndHubMemberPolicy extends seedGCPTestRoles with the built-in
// project-admin role definition and the hub-member system role binding on the
// hub-members group, matching pkg/hub/seed.go so D5=C handler tests exercise
// real AuthzService decisions without altering fake_deps_test.go.
func seedT4aRolesAndHubMemberPolicy(t testing.TB, st store.Store) {
	t.Helper()
	ctx := context.Background()

	ensureRole := func(name, scopeType string, perms []string) *store.RoleDefinition {
		if existing, err := st.GetRoleDefinitionByName(ctx, name, scopeType); err == nil {
			return existing
		}
		rd, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          api.NewUUID(),
			Name:        name,
			ScopeType:   scopeType,
			Permissions: perms,
		})
		if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
		if rd == nil {
			rd, err = st.GetRoleDefinitionByName(ctx, name, scopeType)
			require.NoError(t, err)
		}
		return rd
	}

	// In production (pkg/hub/seed.go:projectOwnerPermissionIDs,
	// projectAdminPermissionIDs), neither project-owner nor project-admin holds
	// gcp_service_account.{create,read,delete,list,verify,mint,use} — they hold
	// project.manage and gcp_service_account.assign, and
	// projectGCPServiceAccountCapabilities translates project.manage into SA
	// collection/item capabilities. Excluding those direct SA permissions here
	// prevents tests from masking projectGCPServiceAccountCapabilities.
	excludedProjectSAPerms := map[string]bool{
		"gcp_service_account.create": true,
		"gcp_service_account.read":   true,
		"gcp_service_account.delete": true,
		"gcp_service_account.list":   true,
		"gcp_service_account.verify": true,
		"gcp_service_account.mint":   true,
		"gcp_service_account.use":    true,
	}
	var ownerPerms, adminPerms []string
	for _, p := range hubtestutil.AllRegistryIDs() {
		if excludedProjectSAPerms[p] {
			continue
		}
		ownerPerms = append(ownerPerms, p)
		if p == "project.delete" || p == "project.set_messaging_policy" {
			continue
		}
		adminPerms = append(adminPerms, p)
	}
	if ownerRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject); err == nil {
		ownerRD.Permissions = ownerPerms
		_, err = st.UpdateRoleDefinition(ctx, ownerRD)
		require.NoError(t, err)
	} else {
		ensureRole(store.ProjectRoleOwner, store.RoleScopeProject, ownerPerms)
	}
	ensureRole(store.ProjectRoleAdmin, store.RoleScopeProject, adminPerms)

	// System hub-member role grants directory/catalog read+list including
	// gcp_service_account.read and gcp_service_account.list (matching
	// hubMemberPermissionIDs in pkg/hub/seed.go).
	hubMemberRD := ensureRole(store.SystemRoleHubMember, store.RoleScopeSystem, []string{
		"user.read",
		"group.read",
		"group.list",
		"template.read",
		"template.list",
		"harness_config.read",
		"harness_config.list",
		"broker.read",
		"broker.list",
		"broker.create",
		"gcp_service_account.read",
		"gcp_service_account.list",
		"skill.read",
		"skill.list",
		"quota.read",
		"role.read",
		"hub.settings.read",
		"project.create",
	})

	hubMembersGroup, err := st.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: hubMemberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalGroup,
		PrincipalID:      hubMembersGroup.ID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        "system",
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
}

func newT4aAuthzTest(t *testing.T) (*fakeDeps, *Service, store.Store, *store.User, *store.User, *store.User, *store.Project) {
	t.Helper()
	deps := newTestDeps(t)
	st := deps.Store()
	seedT4aRolesAndHubMemberPolicy(t, st)
	owner, member, outsider, project := setupGCPAuthzFixture(t, st)
	svc := New(deps)
	return deps, &svc, st, owner, member, outsider, project
}

func newT4aBasicTest(t *testing.T, opts ...hubtest.Option) (*fakeDeps, *Service, store.Store, *principal.AuthenticatedUser) {
	t.Helper()
	deps := newTestDeps(t, opts...)
	st := deps.Store()
	seedT4aRolesAndHubMemberPolicy(t, st)
	_, adminIdent := seedGCPAdminUser(t, st)
	svc := New(deps)
	return deps, &svc, st, adminIdent
}

func newT4aTestWithMinting(t *testing.T, opts ...hubtest.Option) (*fakeDeps, *Service, store.Store, *t4aMockGCPAdmin, *principal.AuthenticatedUser) {
	t.Helper()
	deps, svc, st, adminIdent := newT4aBasicTest(t, opts...)
	mock := &t4aMockGCPAdmin{}
	deps.iamAdmin = mock
	deps.config.GCPProjectID = "test-hub-project"
	deps.tokenGenerator = &mockGCPTokenGenerator{email: "hub-sa@test-hub-project.iam.gserviceaccount.com"}
	return deps, svc, st, mock, adminIdent
}

func grantT4aSuperAdmin(t testing.TB, st store.Store, userID string) {
	t.Helper()
	ctx := context.Background()
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
}

func makeT4aProjectMemberUser(t *testing.T, st store.Store, project *store.Project, id, displayName, groupRole string) *store.User {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          id,
		Email:       id + "@test.com",
		DisplayName: displayName,
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, st.CreateUser(ctx, u))
	ensureGCPHubMember(t, st, u.ID)
	hubtestutil.AddProjectMemberWithRole(t, st, project, u.ID, groupRole)
	return u
}

func newT4aHubScopedSA(idName, email string) *store.GCPServiceAccount {
	return &store.GCPServiceAccount{
		ID:                 hubtestutil.TID(idName),
		Scope:              store.ScopeHub,
		ScopeID:            "hub-instance-1",
		Email:              email,
		ProjectID:          "hub-gcp-project",
		DisplayName:        "Hub-wide SA",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedBy:          hubtestutil.TID("user-somebody-else"),
		CreatedAt:          time.Now(),
	}
}

func seedT4aListMix(t *testing.T, ctx context.Context, st store.Store, owner *store.User, project *store.Project) (mine, hub string) {
	t.Helper()
	other := seedGCPProject(t, st, hubtestutil.TID("project-list-other"), "Other", "other-list", owner.ID)

	mk := func(idName, email, scope, scopeID, createdBy string) {
		require.NoError(t, st.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
			ID:        hubtestutil.TID(idName),
			Scope:     scope,
			ScopeID:   scopeID,
			Email:     email,
			ProjectID: "gcp-proj",
			CreatedBy: createdBy,
			CreatedAt: time.Now(),
		}))
	}
	mine = "mine@p.iam.gserviceaccount.com"
	hub = "hubwide@p.iam.gserviceaccount.com"
	mk("sa-list-mine", mine, store.ScopeProject, project.ID, owner.ID)
	mk("sa-list-other", "other@p.iam.gserviceaccount.com", store.ScopeProject, other.ID, owner.ID)
	mk("sa-list-hub", hub, store.ScopeHub, "hub-instance-1", hubtestutil.TID("user-hub-sa-creator"))
	return mine, hub
}

func topLevelSAEmails(t *testing.T, deps *fakeDeps, svc *Service, user *store.User, query string) []string {
	t.Helper()
	rec := doGCPRequest(t, deps, svc, userIdentityFor(user), http.MethodGet, "/api/v1/gcp-service-accounts?"+query, nil)
	require.Equal(t, http.StatusOK, rec.Code, "list failed: %s", rec.Body.String())

	var resp ListGCPServiceAccountsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	emails := make([]string, 0, len(resp.Items))
	for _, item := range resp.Items {
		emails = append(emails, item.Email)
	}
	return emails
}

func doGCPRequestRaw(t testing.TB, deps *fakeDeps, svc *Service, as principal.Identity, method, target string, rawBody []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := deps.env.Request(method, target, rawBody, as)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return hubtest.Serve(t, newGCPTestHandler(svc), req)
}

func t4aContains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

// t4aMockGCPAdmin mirrors pkg/hub's mockGCPServiceAccountAdmin, recording
// SetIAMPolicy calls even when policyErr is non-nil (used by retry/no-retry
// assertions in handlers_gcp_identity_test.go).
type t4aMockGCPAdmin struct {
	createErr   error
	policyErr   error
	deleteErr   error
	createdSAs  []string
	deletedSAs  []string
	lastEmail   string
	lastProject string
	iamPolicies []mockIAMPolicyCall
}

var _ gcpclient.GCPServiceAccountAdmin = (*t4aMockGCPAdmin)(nil)

func (m *t4aMockGCPAdmin) CreateServiceAccount(_ context.Context, projectID, accountID, _, _ string) (string, string, error) {
	if m.createErr != nil {
		return "", "", m.createErr
	}
	m.createdSAs = append(m.createdSAs, accountID)
	email := fmt.Sprintf("%s@%s.iam.gserviceaccount.com", accountID, projectID)
	m.lastEmail = email
	m.lastProject = projectID
	return email, "123456789012345678901", nil
}

func (m *t4aMockGCPAdmin) DeleteServiceAccount(_ context.Context, email string) error {
	m.deletedSAs = append(m.deletedSAs, email)
	return m.deleteErr
}

func (m *t4aMockGCPAdmin) SetIAMPolicy(_ context.Context, saEmail, member, role string) error {
	m.iamPolicies = append(m.iamPolicies, mockIAMPolicyCall{
		SAEmail: saEmail,
		Member:  member,
		Role:    role,
	})
	return m.policyErr
}

func (m *t4aMockGCPAdmin) AddRoleMembers(_ context.Context, _, _ string, _ []string) error {
	return nil
}

func (m *t4aMockGCPAdmin) RoleMembers(_ context.Context, _, _ string) ([]string, error) {
	return nil, nil
}

// t4aCountingChecker wraps store.FakeCallerPermissionChecker and counts
// CanActAs invocations for cache invalidation tests.
type t4aCountingChecker struct {
	mu    sync.Mutex
	inner *store.FakeCallerPermissionChecker
	calls int
}

func newT4aCountingChecker() *t4aCountingChecker {
	return &t4aCountingChecker{
		inner: store.NewFakeCallerPermissionChecker(),
	}
}

func (c *t4aCountingChecker) CanActAs(ctx context.Context, caller store.Principal, target *store.GCPServiceAccount) (store.ActAsResult, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.inner.CanActAs(ctx, caller, target)
}

func (c *t4aCountingChecker) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

var t4aCacheCaller = store.Principal{
	Kind:                store.PrincipalAgent,
	ID:                  "agent-1",
	ServiceAccountEmail: "caller@proj.iam.gserviceaccount.com",
}
