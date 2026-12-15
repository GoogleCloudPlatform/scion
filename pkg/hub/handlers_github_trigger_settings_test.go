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
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bindProjectRoleForGitHubTriggerTest(t *testing.T, s store.Store, projectID, userID, roleName string) {
	t.Helper()
	ctx := context.Background()
	rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
}

func createSystemUserForGitHubTriggerTest(t *testing.T, s store.Store, prefix string, systemRole string) *store.User {
	t.Helper()
	id := hubConfigTokenUser(t, s, prefix, systemRole)
	u, err := s.GetUser(context.Background(), id)
	require.NoError(t, err)
	return u
}

func createUserForGitHubTriggerTest(t *testing.T, s store.Store, prefix string, legacyRole string) *store.User {
	t.Helper()
	id := tid(prefix)
	u := &store.User{
		ID:          id,
		Email:       id + "@example.com",
		DisplayName: prefix,
		Role:        legacyRole,
		Status:      store.UserStatusActive,
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(context.Background(), u))
	return u
}

func doRawTriggerSettingsAsUser(t *testing.T, srv *Server, user *store.User, method, path string, rawBody []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(rawBody))
	if len(rawBody) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	authUser := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "api")
	ctx := contextWithCredentialContext(
		contextWithIdentity(req.Context(), authUser),
		CredentialContext{Kind: CredentialKindInteractive},
	)
	rr := httptest.NewRecorder()
	srv.mux.ServeHTTP(rr, req.WithContext(ctx))
	return rr
}

func TestGitHubTriggerPermissions_RoleMatrixAndTestAdminPolicy(t *testing.T) {
	srv, s, _ := tsaServer(t)
	ctx := context.Background()

	owner := taUser(t, s, "ght-perm-owner", store.SystemRoleHubMember)
	admin := taUser(t, s, "ght-perm-admin", store.SystemRoleHubMember)
	member := taUser(t, s, "ght-perm-member", store.SystemRoleHubMember)
	viewer := taUser(t, s, "ght-perm-viewer", store.SystemRoleHubMember)
	outsider := taUser(t, s, "ght-perm-outsider", store.SystemRoleHubMember)
	humanSuper := taUser(t, s, "ght-perm-super", store.SystemRoleSuperAdmin)
	issuer := taUser(t, s, "ght-perm-issuer", store.SystemRoleSuperAdmin)

	projectID := tid("ght-perm-proj")
	taProject(t, s, projectID, owner.ID)
	bindProjectRoleForGitHubTriggerTest(t, s, projectID, admin.ID, store.ProjectRoleAdmin)
	bindProjectRoleForGitHubTriggerTest(t, s, projectID, member.ID, store.ProjectRoleMember)
	bindProjectRoleForGitHubTriggerTest(t, s, projectID, viewer.ID, store.ProjectRoleViewer)

	testSuper := tsaIssue(t, srv, issuer, testAdminRoleSuperAdmin)
	testSuperIdent := tsaIdentity(t, s, testSuper.Identity.ID)

	proj, err := s.GetProject(ctx, projectID)
	require.NoError(t, err)
	res := githubTriggerResource(proj)

	decideUser := func(u *store.User, action, permID string) Decision {
		ident := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "api")
		return srv.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(ident),
			Credential: CredentialContext{Kind: CredentialKindInteractive},
			Resource:   res,
			Action:     Action(action),
			Permission: permID,
		})
	}

	cases := []struct {
		name          string
		user          *store.User
		wantComment   bool
		wantConfigure bool
	}{
		{"project-owner", owner, true, true},
		{"project-admin", admin, true, true},
		{"project-member", member, true, false},
		{"project-viewer", viewer, false, false},
		{"non-member", outsider, false, false},
		{"human-super-admin", humanSuper, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dc := decideUser(tc.user, permissions.ActionComment, "github_trigger.comment")
			assert.Equal(t, tc.wantComment, dc.Allowed, "github_trigger.comment: %s", dc.Reason)

			dcfg := decideUser(tc.user, permissions.ActionConfigure, "github_trigger.configure")
			assert.Equal(t, tc.wantConfigure, dcfg.Allowed, "github_trigger.configure: %s", dcfg.Reason)
		})
	}

	// github_trigger.comment and github_trigger.configure are both deny under
	// test-admin policy at step 0c, while remaining grantable at project scope
	// (github_trigger.comment is also scope-aware grantable via project-scoped
	// group memberships; ptone/scion#10041).
	dComment := srv.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(testSuperIdent),
		Credential: credentialContextForIdentity(testSuperIdent),
		Resource:   res,
		Action:     Action(permissions.ActionComment),
		Permission: "github_trigger.comment",
	})
	assert.False(t, dComment.Allowed, "test_super_admin must be denied github_trigger.comment")
	assert.Equal(t, DeniedByTestAdminPolicy, dComment.DeniedBy, "test_super_admin github_trigger.comment denial reason: %s", dComment.Reason)

	dConfigure := srv.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(testSuperIdent),
		Credential: credentialContextForIdentity(testSuperIdent),
		Resource:   res,
		Action:     Action(permissions.ActionConfigure),
		Permission: "github_trigger.configure",
	})
	assert.False(t, dConfigure.Allowed, "test_super_admin must be denied github_trigger.configure")
	assert.Equal(t, DeniedByTestAdminPolicy, dConfigure.DeniedBy, "test_super_admin github_trigger.configure denial reason: %s", dConfigure.Reason)

	for _, roleName := range []string{store.ProjectRoleOwner, store.ProjectRoleAdmin, store.ProjectRoleMember} {
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		grantee := taUser(t, s, "ght-perm-grantee-"+roleName, store.SystemRoleHubMember)
		rec := doRequestWithToken(t, srv, testSuper.AccessToken, http.MethodPost, "/api/v1/projects/"+projectID+"/members",
			addProjectMemberRequest{RoleDefinitionID: rd.ID, PrincipalType: "user", PrincipalID: grantee.ID})
		assert.Less(t, rec.Code, 300, "test_super_admin must still be able to grant %s: %s", roleName, rec.Body.String())
	}
}

func TestProjectGitHubTriggerSettings_ProtectedAnnotationPatchGuardAndClone(t *testing.T) {
	srv, s := testServer(t)
	setGitHubTriggersExperimentForRouting(t, srv, true)
	ctx := context.Background()

	super := createSystemUserForGitHubTriggerTest(t, s, "ght-patch-super", store.SystemRoleSuperAdmin)

	projID := tid("ght-patch-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      projID,
		Name:    "patch-proj",
		Slug:    "patch-proj",
		Created: time.Now(),
		Updated: time.Now(),
	}))
	bindProjectRoleForGitHubTriggerTest(t, s, projID, super.ID, store.ProjectRoleOwner)

	projectPath := "/api/v1/projects/" + projID
	settingsPath := projectPath + "/trigger-sources/github"

	// 1. Adding a scion.dev/github-triggers.* annotation via generic PATCH is refused 409 protected_annotation.
	rr := doRawTriggerSettingsAsUser(t, srv, super, http.MethodPatch, projectPath,
		[]byte(`{"name":"should-not-apply","annotations":{"scion.dev/github-triggers.unmatched-command-reply":"true"}}`))
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), ErrCodeProtectedAnnotation)

	stored, err := s.GetProject(ctx, projID)
	require.NoError(t, err)
	assert.Equal(t, "patch-proj", stored.Name, "refused PATCH must not partially mutate project")
	assert.Empty(t, stored.Annotations)

	// 2. Configure trigger settings via dedicated PUT endpoint.
	rr = doRequestAsUser(t, srv, super, http.MethodPut, settingsPath, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "Hello triggers",
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// 3. Modifying or removing scion.dev/github-triggers.* via generic PATCH ({} / null / changed value) -> 409 protected_annotation.
	for _, badPatch := range []string{
		`{"annotations":{"scion.dev/github-triggers.unmatched-command-reply":"false"}}`,
		`{"annotations":{}}`,
		`{"annotations":null}`,
		`{"annotations":{"unrelated":"value"}}`,
	} {
		rr = doRawTriggerSettingsAsUser(t, srv, super, http.MethodPatch, projectPath, []byte(badPatch))
		require.Equal(t, http.StatusConflict, rr.Code, "payload %s: %s", badPatch, rr.Body.String())
		assert.Contains(t, rr.Body.String(), ErrCodeProtectedAnnotation)
	}

	// 4. Generic PATCH omitting annotations succeeds and preserves scion.dev/github-triggers.* annotations.
	rr = doRawTriggerSettingsAsUser(t, srv, super, http.MethodPatch, projectPath, []byte(`{"name":"patch-proj-renamed"}`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	stored, err = s.GetProject(ctx, projID)
	require.NoError(t, err)
	assert.Equal(t, "patch-proj-renamed", stored.Name)
	assert.Equal(t, "true", stored.Annotations[AnnotationGitHubTriggersUnmatchedReply])
	assert.Equal(t, "Hello triggers", stored.Annotations[AnnotationGitHubTriggersUnmatchedText])
	assert.Equal(t, super.ID, stored.Annotations[AnnotationGitHubTriggersUpdatedBy])

	// 5. Generic PATCH resending the exact stored scion.dev/github-triggers.* annotations succeeds.
	sameAnnotationsBody, err := json.Marshal(map[string]any{
		"name":        "patch-proj-same-ann",
		"annotations": stored.Annotations,
	})
	require.NoError(t, err)
	rr = doRawTriggerSettingsAsUser(t, srv, super, http.MethodPatch, projectPath, sameAnnotationsBody)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// 6. Cloning the project does NOT propagate scion.dev/github-triggers.* annotations.
	rr = doRequestAsUser(t, srv, super, http.MethodPost, projectPath+"/clone", CloneProjectRequest{
		Name: "Cloned Trigger Project",
	})
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var cloned store.Project
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &cloned))
	storedClone, err := s.GetProject(ctx, cloned.ID)
	require.NoError(t, err)
	for k := range storedClone.Annotations {
		assert.False(t, strings.HasPrefix(k, AnnotationGitHubTriggersPrefix),
			"cloned project must not inherit %s annotation", k)
	}
}

func TestProjectGitHubTriggerSettings_ReadinessAndRepoRoutingWarning(t *testing.T) {
	srv, s := testServer(t)
	setGitHubTriggersExperimentForRouting(t, srv, true)
	ctx := context.Background()

	// Serve GET /app via a local mock server to verify project-scoped readiness (§10.2).
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	}))
	var repoCheckCalls atomic.Int32
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			repoCheckCalls.Add(1)
			http.Error(w, "unexpected association repo check", http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/app" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": 99,
			"slug": "scion-triggers-bot",
			"events": ["issues", "pull_request", "pull_request_review", "pull_request_review_comment"],
			"permissions": {"contents": "write", "metadata": "read", "pull_requests": "write"}
		}`))
	}))
	t.Cleanup(mockGH.Close)

	srv.mu.Lock()
	srv.config.GitHubAppConfig = GitHubAppServerConfig{
		AppID:           99,
		PrivateKey:      keyPEM,
		APIBaseURL:      mockGH.URL,
		WebhooksEnabled: true,
		WebhookSecret:   "whsec-test-secret",
	}
	srv.mu.Unlock()

	super := createSystemUserForGitHubTriggerTest(t, s, "ght-route-super", store.SystemRoleSuperAdmin)
	memberA := createUserForGitHubTriggerTest(t, s, "ght-route-member-a", store.UserRoleMember)
	memberB := createUserForGitHubTriggerTest(t, s, "ght-route-member-b", store.UserRoleMember)
	otherCreator := createUserForGitHubTriggerTest(t, s, "ght-route-other-creator", store.UserRoleMember)

	instID := int64(7001)
	otherInstID := int64(7002)
	// Intentionally omit "Acme/Widgets" from cached Repositories and mark projB
	// degraded/repo_not_accessible to verify candidacy follows G5-core's
	// IsGitHubTriggerCandidate (§4.2 steps 1-3: installation ID + host-pinned remote).
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "Acme",
		AccountType:    "Organization",
		AppID:          99,
		Repositories:   []string{"Acme/OtherRepo"},
		Status:         store.GitHubInstallationStatusActive,
	}))
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: otherInstID,
		AccountLogin:   "OtherOrg",
		AccountType:    "Organization",
		AppID:          99,
		Repositories:   []string{"Acme/Widgets", "OtherOrg/Unrelated"},
		Status:         store.GitHubInstallationStatusActive,
	}))

	webHost := srv.githubAppWebHost()
	projA := tid("ght-route-proj-a")
	projB := tid("ght-route-proj-b")
	projC := tid("ght-route-proj-c")
	projOtherInst := tid("ght-route-proj-other-inst")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:                   projA,
		Name:                 "alpha",
		Slug:                 "alpha",
		GitRemote:            "https://" + webHost + "/Acme/Widgets.git",
		GitHubInstallationID: &instID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:                   projB,
		Name:                 "bravo",
		Slug:                 "bravo",
		GitRemote:            "https://" + webHost + "/acme/widgets.git",
		GitHubInstallationID: &instID,
		GitHubAppStatus: &store.GitHubAppProjectStatus{
			State:     store.GitHubAppStateDegraded,
			ErrorCode: "repo_not_accessible",
		},
		Created: time.Now(),
		Updated: time.Now(),
	}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:                   projC,
		Name:                 "charlie",
		Slug:                 "charlie",
		GitRemote:            "https://" + webHost + "/acme/widgets",
		GitHubInstallationID: &instID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}))
	// Project bound to a DIFFERENT installation (even with the same repo path and
	// a creator GITHUB_TOKEN that buildGitHubAssociationReport would probe): must
	// neither appear in OtherProjects nor be probed on a project-reader GET.
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:                   projOtherInst,
		Name:                 "delta-other-inst",
		Slug:                 "delta-other-inst",
		CreatedBy:            otherCreator.ID,
		OwnerID:              otherCreator.ID,
		GitRemote:            "https://" + webHost + "/Acme/Widgets.git",
		GitHubInstallationID: &otherInstID,
		Created:              time.Now(),
		Updated:              time.Now(),
	}))
	require.NoError(t, s.CreateSecret(ctx, &store.Secret{
		ID:             tid("ght-other-creator-pat"),
		Key:            "GITHUB_TOKEN",
		EncryptedValue: "ghp_other_creator_token",
		SecretType:     store.SecretTypeEnvironment,
		Scope:          store.ScopeUser,
		ScopeID:        otherCreator.ID,
		Version:        1,
		Created:        time.Now(),
		Updated:        time.Now(),
	}))
	bindProjectRoleForGitHubTriggerTest(t, s, projA, memberA.ID, store.ProjectRoleMember)
	bindProjectRoleForGitHubTriggerTest(t, s, projB, memberB.ID, store.ProjectRoleMember)

	pathA := "/api/v1/projects/" + projA + "/trigger-sources/github"
	pathB := "/api/v1/projects/" + projB + "/trigger-sources/github"

	// 1. Multiple candidate projects with no primary set -> multi_project_repo warning + sorted sibling project names.
	// Also verify a project-reader GET does NOT invoke buildGitHubAssociationReport.
	rr := doRequestAsUser(t, srv, memberA, http.MethodGet, pathA, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	srv.githubAssociationReportCache.mu.Lock()
	assocValid := srv.githubAssociationReportCache.valid
	assocLastFullBuild := srv.githubAssociationReportCache.lastFullBuild
	assocEntriesLen := len(srv.githubAssociationReportCache.entries)
	srv.githubAssociationReportCache.mu.Unlock()
	assert.False(t, assocValid, "project-reader GET must not build the hub-wide association report")
	assert.True(t, assocLastFullBuild.IsZero(), "project-reader GET must not set lastFullBuild on association report cache")
	assert.Zero(t, assocEntriesLen, "project-reader GET must not populate association report entries")
	assert.Zero(t, repoCheckCalls.Load(), "project-reader GET must not trigger outbound creator repo-access probes")

	// Ensure hub-admin-only webhook configuration booleans are never exposed on the project view (§10.2).
	var rawMap map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rawMap))
	readinessMap, ok := rawMap["readiness"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, readinessMap, "webhooks_enabled")
	assert.NotContains(t, readinessMap, "has_webhook_secret")

	var respA ProjectGitHubTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &respA))
	assert.False(t, respA.Readiness.Ready)
	assert.Equal(t, []string{"issue_comment"}, respA.Readiness.MissingEvents)
	assert.Equal(t, []string{"issues:write"}, respA.Readiness.MissingPermissions)
	assert.Equal(t, "scion-triggers-bot", respA.Readiness.AppSlug)
	assert.Nil(t, respA.Routing.PrimaryProject)
	assert.False(t, respA.Routing.IsPrimary)
	assert.Equal(t, GitHubTriggerRoutingStatusNone, respA.Routing.Status)
	assert.Equal(t, []string{"bravo", "charlie"}, respA.Routing.OtherProjects)
	assert.Equal(t, []string{WarningGitHubTriggersMultiProjectRepo}, respA.Warnings)

	// 2. Configure projA as primary via the G5-core HTTP route (never writing store fields directly).
	rr = doRequestAsUser(t, srv, super, http.MethodPut, "/api/v1/github-app/repo-routing/Acme/Widgets", GitHubRepoRoutingPutRequest{
		InstallationID:   instID,
		PrimaryProjectID: projA,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	// 3. projA now sees is_primary=true, primary_project={projA, "alpha"}, and no multi_project_repo warning.
	rr = doRequestAsUser(t, srv, memberA, http.MethodGet, pathA, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	respA = ProjectGitHubTriggerSettingsResponse{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &respA))
	require.NotNil(t, respA.Routing.PrimaryProject)
	assert.Equal(t, projA, respA.Routing.PrimaryProject.ID)
	assert.Equal(t, "alpha", respA.Routing.PrimaryProject.Name)
	assert.True(t, respA.Routing.IsPrimary)
	assert.Equal(t, GitHubTriggerRoutingStatusOK, respA.Routing.Status)
	assert.Equal(t, []string{"bravo", "charlie"}, respA.Routing.OtherProjects)
	assert.Empty(t, respA.Warnings)

	// 4. projB sees is_primary=false, primary_project={projA, "alpha"}, other_projects=["alpha", "charlie"], and no warning.
	rr = doRequestAsUser(t, srv, memberB, http.MethodGet, pathB, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var respB ProjectGitHubTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &respB))
	require.NotNil(t, respB.Routing.PrimaryProject)
	assert.Equal(t, projA, respB.Routing.PrimaryProject.ID)
	assert.Equal(t, "alpha", respB.Routing.PrimaryProject.Name)
	assert.False(t, respB.Routing.IsPrimary)
	assert.Equal(t, []string{"alpha", "charlie"}, respB.Routing.OtherProjects)
	assert.Empty(t, respB.Warnings)

	// 5. Stale primary (projA detached from installation) fails open: projB sees
	// primary_project=nil, other_projects=["charlie"], and multi_project_repo warning again.
	storedA, err := s.GetProject(ctx, projA)
	require.NoError(t, err)
	storedA.GitHubInstallationID = nil
	require.NoError(t, s.UpdateProject(ctx, storedA))
	srv.invalidateGitHubAssociation(projA)

	rr = doRequestAsUser(t, srv, memberB, http.MethodGet, pathB, nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	respB = ProjectGitHubTriggerSettingsResponse{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &respB))
	assert.Nil(t, respB.Routing.PrimaryProject)
	assert.False(t, respB.Routing.IsPrimary)
	assert.Equal(t, GitHubTriggerRoutingStatusStalePrimary, respB.Routing.Status)
	assert.Equal(t, []string{"charlie"}, respB.Routing.OtherProjects)
	assert.Equal(t, []string{WarningGitHubTriggersMultiProjectRepo}, respB.Warnings)
}

// TestProjectGitHubTriggerSettings_ScopedTokens pins bearer-token boundary and
// selector enforcement for GET and PUT /api/v1/projects/{id}/trigger-sources/github.
func TestProjectGitHubTriggerSettings_ScopedTokens(t *testing.T) {
	srv, s := testServer(t)
	setGitHubTriggersExperimentForRouting(t, srv, true)

	ownerID := tid("ght-tok-owner")
	projID := tid("ght-tok-proj")
	otherProjID := tid("ght-tok-other")
	createRS1Project(t, s, projID, ownerID)
	require.NoError(t, s.CreateProject(context.Background(), &store.Project{
		ID:      otherProjID,
		Name:    "ght-tok-other",
		Slug:    "ght-tok-other",
		Created: time.Now(),
		Updated: time.Now(),
	}))
	bindProjectRoleForGitHubTriggerTest(t, s, otherProjID, ownerID, store.ProjectRoleOwner)

	mintHub := func(scopes ...string) string {
		key, _, err := srv.uatService.CreateTokenWithParams(rs4MintContext(ownerID), CreateTokenParams{
			UserID: ownerID, Name: "ght-hub-" + tid("tok"), Boundary: hubBoundary(), Scopes: scopes,
		})
		require.NoError(t, err)
		return key
	}
	mintProj := func(targetProjID string, scopes ...string) string {
		key, _, err := srv.uatService.CreateTokenWithParams(rs4MintContext(ownerID), CreateTokenParams{
			UserID: ownerID, Name: "ght-proj-" + tid("tok"), Boundary: projectBoundary(targetProjID), Scopes: scopes,
		})
		require.NoError(t, err)
		return key
	}

	projReadTok := mintProj(projID, "project:read")
	projConfigureTok := mintProj(projID, "github_trigger:configure")
	otherProjBothTok := mintProj(otherProjID, "project:read", "github_trigger:configure")
	hubReadTok := mintHub("project:read")
	hubConfigureTok := mintHub("github_trigger:configure")
	hubUnrelatedTok := mintHub("template:read")

	path := "/api/v1/projects/" + projID + "/trigger-sources/github"
	putBody := ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "Scoped token update",
	}

	// GET requires project:read on a covering boundary (projID or hub).
	rec := doRequestWithToken(t, srv, projReadTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, hubReadTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, projConfigureTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "configure selector without project:read must fail GET: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, otherProjBothTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "other-project boundary must fail GET: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, hubUnrelatedTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "unrelated hub token must fail GET: %s", rec.Body.String())

	// PUT requires github_trigger:configure on a covering boundary (projID or hub).
	rec = doRequestWithToken(t, srv, projReadTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "project:read without github_trigger:configure must fail PUT: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, otherProjBothTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "other-project boundary must fail PUT: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, hubUnrelatedTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "unrelated hub token must fail PUT: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, projConfigureTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, hubConfigureTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestProjectGitHubTriggerSettings_Capabilities(t *testing.T) {
	srv, s, _ := tsaServer(t)
	setGitHubTriggersExperimentForRouting(t, srv, true)

	ctx := context.Background()
	projID := tid("ght-cap-proj")
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      projID,
		Name:    "ght-cap-proj",
		Slug:    "ght-cap-proj",
		Created: time.Now(),
		Updated: time.Now(),
	}))

	adminUser := createUserForGitHubTriggerTest(t, s, "ght-cap-admin", store.UserRoleMember)
	bindProjectRoleForGitHubTriggerTest(t, s, projID, adminUser.ID, store.ProjectRoleAdmin)

	viewerUser := createUserForGitHubTriggerTest(t, s, "ght-cap-viewer", store.UserRoleMember)
	bindProjectRoleForGitHubTriggerTest(t, s, projID, viewerUser.ID, store.ProjectRoleViewer)

	// test_super_admin holds project.update (via super_admin bypass on non-denied perms)
	// but is explicitly denied github_trigger.configure by authz_test_admin_policy.go.
	issuer := taUser(t, s, "ght-cap-issuer", store.SystemRoleSuperAdmin)
	testSuper := tsaIssue(t, srv, issuer, testAdminRoleSuperAdmin)
	testSuperIdent := tsaIdentity(t, s, testSuper.Identity.ID)

	path := "/api/v1/projects/" + projID + "/trigger-sources/github"

	// 1. Configurer (project admin) gets "configure" on GET and PUT.
	rec := doRawTriggerSettingsAsUser(t, srv, adminUser, http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var adminGet ProjectGitHubTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adminGet))
	require.NotNil(t, adminGet.Cap)
	assert.Contains(t, adminGet.Cap.Actions, permissions.ActionConfigure)

	// Verify GET did not mutate project state or write a mutation audit record.
	storedBefore, err := s.GetProject(ctx, projID)
	require.NoError(t, err)
	assert.Empty(t, storedBefore.Annotations)
	auditsBefore, totalBefore, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: githubTriggerSettingsAuditMutation,
		TargetID:     projID,
	})
	require.NoError(t, err)
	assert.Zero(t, totalBefore, "GET capability computation must not write mutation audit records")
	assert.Empty(t, auditsBefore, "GET capability computation must not write mutation audit records")

	putBody, err := json.Marshal(ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "Updated by admin",
	})
	require.NoError(t, err)
	rec = doRawTriggerSettingsAsUser(t, srv, adminUser, http.MethodPut, path, putBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var adminPut ProjectGitHubTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adminPut))
	require.NotNil(t, adminPut.Cap)
	assert.Contains(t, adminPut.Cap.Actions, permissions.ActionConfigure)

	// 2. Reader (project viewer) gets _capabilities without "configure" on GET, and 403 on PUT.
	rec = doRawTriggerSettingsAsUser(t, srv, viewerUser, http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var viewerGet ProjectGitHubTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &viewerGet))
	require.NotNil(t, viewerGet.Cap)
	assert.NotContains(t, viewerGet.Cap.Actions, permissions.ActionConfigure)

	rec = doRawTriggerSettingsAsUser(t, srv, viewerUser, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 3. Divergence case: test_super_admin has project.update allowed, but
	// github_trigger.configure denied by test-admin policy. _capabilities must
	// follow github_trigger.configure (absent), matching PUT 403.
	projUpdateDecision := srv.authzService.CheckAccess(
		ctx,
		testSuperIdent,
		projectResource(storedBefore),
		ActionUpdate,
	)
	require.True(t, projUpdateDecision.Allowed, "precondition: test_super_admin should have project.update")

	rec = doRequestWithToken(t, srv, testSuper.AccessToken, http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var tsaGet ProjectGitHubTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tsaGet))
	require.NotNil(t, tsaGet.Cap)
	assert.NotContains(t, tsaGet.Cap.Actions, permissions.ActionConfigure)

	rec = doRequestWithToken(t, srv, testSuper.AccessToken, http.MethodPut, path, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "Attempt by test_super_admin",
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

// TestProjectGitHubTriggerSettings_AgentJWT pins agent-JWT, delegated-agent,
// and user-kind behavior for GET and PUT /api/v1/projects/{id}/trigger-sources/github:
//   - T-1: same-project agent JWT with ScopeProjectRead gets 200 with uniformly
//     redacted routing (primary_project=null, other_projects=null, redacted=true),
//     preserved is_primary/status/readiness/warnings, no configure capability,
//     and zero mutation audit rows.
//   - T-2: user session, scoped UAT, and FederatedServiceIdentity receive full
//     unredacted routing with redacted omitted.
//   - T-4: agent PUT (valid body, malformed JSON, missing project) and
//     delegated-agent GET/PUT are refused with 403.
//   - T-5: cross-project agent, agent lacking ScopeProjectRead, unbound
//     empty-ProjectID agent, and visitor are refused with 403 on GET.
//   - T-6(1): GET /api/v1/github-app stays admin-gated (403 for agents).
func TestProjectGitHubTriggerSettings_AgentJWT(t *testing.T) {
	srv, s := testServer(t)
	setGitHubTriggersExperimentForRouting(t, srv, true)

	ctx := context.Background()

	// Configure a mock GitHub App identity endpoint so readiness is populated
	// and we can verify hub-admin webhook booleans are never leaked.
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privKey),
	}))
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": 99,
			"slug": "scion-triggers-bot",
			"events": ["issue_comment", "issues", "pull_request", "pull_request_review", "pull_request_review_comment"],
			"permissions": {"contents": "write", "issues": "write", "metadata": "read", "pull_requests": "write"}
		}`))
	}))
	t.Cleanup(mockGH.Close)

	srv.mu.Lock()
	srv.config.GitHubAppConfig = GitHubAppServerConfig{
		AppID:           99,
		PrivateKey:      keyPEM,
		APIBaseURL:      mockGH.URL,
		WebhooksEnabled: true,
		WebhookSecret:   "whsec-test-secret",
	}
	srv.mu.Unlock()

	super := createSystemUserForGitHubTriggerTest(t, s, "ght-agent-super", store.SystemRoleSuperAdmin)
	owner := createUserForGitHubTriggerTest(t, s, "ght-agent-owner", store.UserRoleMember)
	instID := int64(7101)
	soloInstID := int64(7102)
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "Acme",
		AccountType:    "Organization",
		AppID:          99,
		Repositories:   []string{"Acme/Widgets"},
		Status:         store.GitHubInstallationStatusActive,
	}))
	require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: soloInstID,
		AccountLogin:   "SoloOrg",
		AccountType:    "Organization",
		AppID:          99,
		Repositories:   []string{"SoloOrg/OnlyRepo"},
		Status:         store.GitHubInstallationStatusActive,
	}))

	webHost := srv.githubAppWebHost()
	projA := tid("ght-agent-proj-a")
	projB := tid("ght-agent-proj-b")
	projC := tid("ght-agent-proj-c")
	projSolo := tid("ght-agent-proj-solo")

	for _, p := range []*store.Project{
		{ID: projA, Name: "alpha-secret-a", Slug: "alpha-secret-a", OwnerID: owner.ID, CreatedBy: owner.ID, GitRemote: "https://" + webHost + "/Acme/Widgets.git", GitHubInstallationID: &instID, Created: time.Now(), Updated: time.Now()},
		{ID: projB, Name: "bravo-sibling-b", Slug: "bravo-sibling-b", OwnerID: owner.ID, CreatedBy: owner.ID, GitRemote: "https://" + webHost + "/acme/widgets.git", GitHubInstallationID: &instID, Created: time.Now(), Updated: time.Now()},
		{ID: projC, Name: "charlie-sibling-c", Slug: "charlie-sibling-c", OwnerID: owner.ID, CreatedBy: owner.ID, GitRemote: "https://" + webHost + "/acme/widgets", GitHubInstallationID: &instID, Created: time.Now(), Updated: time.Now()},
		{ID: projSolo, Name: "solo-proj", Slug: "solo-proj", OwnerID: owner.ID, CreatedBy: owner.ID, GitRemote: "https://" + webHost + "/SoloOrg/OnlyRepo.git", GitHubInstallationID: &soloInstID, Created: time.Now(), Updated: time.Now()},
	} {
		require.NoError(t, s.CreateProject(ctx, p))
		bindProjectRoleForGitHubTriggerTest(t, s, p.ID, owner.ID, store.ProjectRoleOwner)
	}

	agentA := tid("ght-agent-a")
	createCredTestAgent(t, s, agentA, projA, owner.ID)
	tokA, err := srv.GenerateAgentToken(agentA, projA, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	tokANoRead, credNoRead, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID:   agentA,
		ProjectID: projA,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
	}, "")
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, credNoRead))

	agentB := tid("ght-agent-b")
	createCredTestAgent(t, s, agentB, projB, owner.ID)
	tokB, err := srv.GenerateAgentToken(agentB, projB, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	agentSolo := tid("ght-agent-solo")
	createCredTestAgent(t, s, agentSolo, projSolo, owner.ID)
	tokSolo, err := srv.GenerateAgentToken(agentSolo, projSolo, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	pathA := "/api/v1/projects/" + projA + "/trigger-sources/github"
	pathB := "/api/v1/projects/" + projB + "/trigger-sources/github"
	pathSolo := "/api/v1/projects/" + projSolo + "/trigger-sources/github"

	assertRedactedRoutingJSON := func(t *testing.T, raw []byte, wantIsPrimary bool, wantStatus string, forbiddenSubstrings ...string) ProjectGitHubTriggerSettingsResponse {
		t.Helper()
		var rawMap map[string]any
		require.NoError(t, json.Unmarshal(raw, &rawMap))
		readinessMap, ok := rawMap["readiness"].(map[string]any)
		require.True(t, ok, "readiness must be present")
		assert.NotContains(t, readinessMap, "webhooks_enabled")
		assert.NotContains(t, readinessMap, "has_webhook_secret")

		routingMap, ok := rawMap["routing"].(map[string]any)
		require.True(t, ok, "routing must be present")
		vPrimary, hasPrimary := routingMap["primary_project"]
		assert.True(t, hasPrimary, "primary_project key must be present")
		assert.Nil(t, vPrimary, "primary_project must be null")
		vOther, hasOther := routingMap["other_projects"]
		assert.True(t, hasOther, "other_projects key must be present")
		assert.Nil(t, vOther, "other_projects must be null")
		assert.Equal(t, true, routingMap["redacted"])

		bodyStr := string(raw)
		for _, sub := range forbiddenSubstrings {
			assert.NotContains(t, bodyStr, sub, "redacted agent GET body must not leak %q", sub)
		}

		var resp ProjectGitHubTriggerSettingsResponse
		require.NoError(t, json.Unmarshal(raw, &resp))
		assert.Nil(t, resp.Routing.PrimaryProject)
		assert.Nil(t, resp.Routing.OtherProjects)
		assert.True(t, resp.Routing.Redacted)
		assert.Equal(t, wantIsPrimary, resp.Routing.IsPrimary)
		assert.Equal(t, wantStatus, resp.Routing.Status)
		assert.Equal(t, "scion-triggers-bot", resp.Readiness.AppSlug)
		assert.True(t, resp.Cap == nil || !slices.Contains(resp.Cap.Actions, permissions.ActionConfigure),
			"_capabilities must not advertise configure for agents")
		return resp
	}

	// T-1(a): Same-project agent JWT GET with no primary configured -> 200, redacted, multi_project_repo warning, 0 audits.
	rec := doRequestWithToken(t, srv, tokA, http.MethodGet, pathA, nil)
	t.Logf("same-project agent JWT GET %s -> HTTP %d", pathA, rec.Code)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	respA := assertRedactedRoutingJSON(t, rec.Body.Bytes(), false, GitHubTriggerRoutingStatusNone,
		"bravo-sibling-b", "charlie-sibling-c", projB, projC)
	assert.Equal(t, []string{WarningGitHubTriggersMultiProjectRepo}, respA.Warnings)

	_, auditTotal, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: githubTriggerSettingsAuditMutation,
		TargetID:     projA,
	})
	require.NoError(t, err)
	assert.Zero(t, auditTotal, "agent GET must write zero mutation audit records")

	// T-1(b): Uniform null even on a solo project with zero siblings (no existence inference).
	rec = doRequestWithToken(t, srv, tokSolo, http.MethodGet, pathSolo, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_ = assertRedactedRoutingJSON(t, rec.Body.Bytes(), false, GitHubTriggerRoutingStatusNone)

	// Set projB as active primary via HTTP route.
	rec = doRequestAsUser(t, srv, super, http.MethodPut, "/api/v1/github-app/repo-routing/Acme/Widgets", GitHubRepoRoutingPutRequest{
		InstallationID:   instID,
		PrimaryProjectID: projB,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// T-1(c): Foreign primary (projA agent) -> is_primary=false, status=ok, primary_project=null, other_projects=null, redacted=true.
	rec = doRequestWithToken(t, srv, tokA, http.MethodGet, pathA, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	respA = assertRedactedRoutingJSON(t, rec.Body.Bytes(), false, GitHubTriggerRoutingStatusOK,
		"bravo-sibling-b", "charlie-sibling-c", projB, projC)
	assert.Empty(t, respA.Warnings)

	// T-1(d): Own primary (projB agent) -> is_primary=true, status=ok, primary_project=null, other_projects=null, redacted=true.
	rec = doRequestWithToken(t, srv, tokB, http.MethodGet, pathB, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	respB := assertRedactedRoutingJSON(t, rec.Body.Bytes(), true, GitHubTriggerRoutingStatusOK,
		"alpha-secret-a", "charlie-sibling-c", projA, projC)
	assert.Empty(t, respB.Warnings)

	// T-2: User-kind identities (session user, project-boundary scoped UAT, and
	// DevUser) still receive unredacted routing with redacted absent;
	// FederatedServiceIdentity does not implement UserIdentity and is refused 403.
	assertUnredactedUserGET := func(t *testing.T, label string, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, "%s GET: %s", label, rec.Body.String())
		var rawMap map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rawMap))
		routingMap, ok := rawMap["routing"].(map[string]any)
		require.True(t, ok)
		assert.NotContains(t, routingMap, "redacted", "%s must not set redacted", label)

		var resp ProjectGitHubTriggerSettingsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Routing.PrimaryProject, "%s must see primary_project", label)
		assert.Equal(t, projB, resp.Routing.PrimaryProject.ID)
		assert.Equal(t, "bravo-sibling-b", resp.Routing.PrimaryProject.Name)
		assert.Equal(t, []string{"bravo-sibling-b", "charlie-sibling-c"}, resp.Routing.OtherProjects)
		assert.False(t, resp.Routing.Redacted)
	}

	assertUnredactedUserGET(t, "session user", doRawTriggerSettingsAsUser(t, srv, owner, http.MethodGet, pathA, nil))

	projReadUAT, _, err := srv.uatService.CreateTokenWithParams(rs4MintContext(owner.ID), CreateTokenParams{
		UserID: owner.ID, Name: "ght-agent-uat-" + tid("tok"), Boundary: projectBoundary(projA), Scopes: []string{"project:read"},
	})
	require.NoError(t, err)
	assertUnredactedUserGET(t, "scoped UAT", doRequestWithToken(t, srv, projReadUAT, http.MethodGet, pathA, nil))

	// DevUser also implements principal.UserIdentity and receives unredacted routing.
	assertUnredactedUserGET(t, "DevUser", doRequest(t, srv, http.MethodGet, pathA, nil))

	// FederatedServiceIdentity does NOT implement principal.UserIdentity (lacks
	// DisplayName/Role); it is treated fail-closed as a non-user identity (403 on
	// GET from Authz and 403 on PUT before st.GetProject).
	fedSvcIdent := NewFederatedServiceIdentity("https://issuer.example", tid("ght-fed-svc"), "sa@issuer.example", nil)
	_, fedSvcIsUser := Identity(fedSvcIdent).(UserIdentity)
	assert.False(t, fedSvcIsUser, "FederatedServiceIdentity does not implement UserIdentity")
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		fedReq := httptest.NewRequest(method, pathA, nil)
		fedCtx := contextWithCredentialContext(
			contextWithIdentity(fedReq.Context(), fedSvcIdent),
			CredentialContext{Kind: CredentialKindFederation},
		)
		fedRec := httptest.NewRecorder()
		srv.mux.ServeHTTP(fedRec, fedReq.WithContext(fedCtx))
		assert.Equal(t, http.StatusForbidden, fedRec.Code, "FederatedServiceIdentity %s must be 403: %s", method, fedRec.Body.String())
	}

	// T-4(1): Same-project AgentRoleFull JWT PUT with valid body -> 403, annotations unchanged, 0 audit rows.
	rec = doRequestWithToken(t, srv, tokA, http.MethodPut, pathA, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
		UnmatchedCommandText:  "Agent mutation attempt",
	})
	t.Logf("same-project agent JWT PUT %s -> HTTP %d", pathA, rec.Code)
	assert.Equal(t, http.StatusForbidden, rec.Code, "agent JWT must fail PUT: %s", rec.Body.String())

	storedA, err := s.GetProject(ctx, projA)
	require.NoError(t, err)
	assert.Empty(t, storedA.Annotations, "agent PUT must not mutate project annotations")
	_, auditTotal, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: githubTriggerSettingsAuditMutation,
		TargetID:     projA,
	})
	require.NoError(t, err)
	assert.Zero(t, auditTotal, "refused agent PUT must write zero mutation audit records")

	// T-4(2): Same-project agent JWT PUT with malformed JSON -> 403 (deny precedes body parsing, not 400).
	badReq := httptest.NewRequest(http.MethodPut, pathA, strings.NewReader(`{bad-json`))
	badReq.Header.Set("Authorization", "Bearer "+tokA)
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRec, badReq)
	assert.Equal(t, http.StatusForbidden, badRec.Code, "agent PUT with malformed JSON must return 403 before body parsing: %s", badRec.Body.String())

	// T-4(3): Same-project agent JWT PUT on non-existent project ID -> uniform 403 (not 404).
	missingPath := "/api/v1/projects/" + tid("ght-agent-missing") + "/trigger-sources/github"
	rec = doRequestWithToken(t, srv, tokA, http.MethodPut, missingPath, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "agent PUT on missing project must return uniform 403: %s", rec.Body.String())

	// T-4(4): Delegated-agent credential (scion_adt_...) GET and PUT through full HTTP mux -> 403.
	curReg := srv.experimentRegistry()
	var expList []experiments.Experiment
	for _, e := range curReg.All() {
		if e.Name == experiments.AgentDelegation {
			e.Default = true
		}
		expList = append(expList, e)
	}
	nextReg, err := experiments.NewRegistry(expList, curReg.Retired())
	require.NoError(t, err)
	srv.setExperimentRegistry(nextReg)
	require.True(t, srv.experimentEnabled(experiments.AgentDelegation))

	tokAClaims, err := srv.agentTokenService.ValidateAgentToken(tokA)
	require.NoError(t, err)
	tokACred, err := s.GetAgentCredentialByJTIHash(ctx, hashJTI(tokAClaims.ID))
	require.NoError(t, err)
	grant := &store.AgentDelegationGrant{
		AgentID: agentA, AgentProjectID: projA, IssuerUserID: owner.ID,
		BoundaryKind: "project", BoundaryProjectID: projA, CeilingVersion: 1,
		CeilingPermissionIDs: []string{"project.read", "github_trigger.configure"},
		Name:                 "ght-adt-grant", MaxCredentialTTLSeconds: agentDelegationCredentialDefaultTTL,
		ExpiresAt: time.Now().Add(time.Hour), IssuanceAuditID: tid("ght-adt-audit"),
	}
	require.NoError(t, s.CreateAgentDelegationGrant(ctx, grant))
	adtToken, adtHash, err := newDelegatedCredentialToken()
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentDelegatedCredential(ctx, &store.AgentDelegatedCredential{
		GrantID: grant.ID, AgentID: agentA, KeyHash: adtHash, Prefix: delegatedCredentialPrefix,
		Audience: srv.agentDelegationAudience(), CeilingPermissionIDs: []string{"project.read", "github_trigger.configure"},
		ExchangeAgentCredentialID: tokACred.ID, ExpiresAt: time.Now().Add(30 * time.Minute),
	}))
	rec = doRequestWithToken(t, srv, adtToken, http.MethodGet, pathA, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "delegated-agent GET must be 403: %s", rec.Body.String())
	rec = doRequestWithToken(t, srv, adtToken, http.MethodPut, pathA, ProjectGitHubTriggerSettingsUpdateRequest{
		UnmatchedCommandReply: true,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, "delegated-agent PUT must be 403: %s", rec.Body.String())

	// T-5(1): Cross-project agent JWT GET -> 403.
	rec = doRequestWithToken(t, srv, tokB, http.MethodGet, pathA, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "cross-project agent JWT must fail GET: %s", rec.Body.String())

	// T-5(1b): Agent JWT GET on a non-existent project UUID -> uniform 403 (not 404).
	rec = doRequestWithToken(t, srv, tokA, http.MethodGet, missingPath, nil)
	t.Logf("agent JWT GET non-existent project %s -> HTTP %d", missingPath, rec.Code)
	assert.Equal(t, http.StatusForbidden, rec.Code, "agent JWT GET on non-existent project must return 403 not 404: %s", rec.Body.String())

	// T-5(2): Same-project agent JWT without ScopeProjectRead -> 403.
	rec = doRequestWithToken(t, srv, tokANoRead, http.MethodGet, pathA, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "agent JWT without ScopeProjectRead must fail GET: %s", rec.Body.String())

	// T-5(3): Unbound / empty-ProjectID agent identity with ScopeProjectRead -> 403.
	unboundClaims := &AgentTokenClaims{
		ProjectID: "",
		Scopes:    []AgentTokenScope{ScopeProjectRead},
	}
	unboundClaims.Subject = agentA
	unboundIdent := &agentIdentityWrapper{AgentTokenClaims: unboundClaims}
	unboundReq := httptest.NewRequest(http.MethodGet, pathA, nil)
	unboundRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(unboundRec, unboundReq.WithContext(contextWithIdentity(unboundReq.Context(), unboundIdent)))
	assert.Equal(t, http.StatusForbidden, unboundRec.Code, "unbound empty-ProjectID agent identity must fail GET: %s", unboundRec.Body.String())

	// T-5(4): Visitor identity GET -> 403.
	visitorIdent := NewVisitorIdentity(tid("ght-visitor"), "https://visitor.example", "visitor-sub", "visitor@example.com", "Visitor")
	visReq := httptest.NewRequest(http.MethodGet, pathA, nil)
	visCtx := contextWithCredentialContext(
		contextWithIdentity(visReq.Context(), visitorIdent),
		CredentialContext{Kind: CredentialKindFederation},
	)
	visRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(visRec, visReq.WithContext(visCtx))
	assert.Equal(t, http.StatusForbidden, visRec.Code, "visitor identity must fail GET: %s", visRec.Body.String())

	// T-6(1): GET /api/v1/github-app stays admin-gated (403 for AgentRoleFull).
	rec = doRequestWithToken(t, srv, tokA, http.MethodGet, "/api/v1/github-app", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "agent JWT must fail admin GET /api/v1/github-app: %s", rec.Body.String())
}
