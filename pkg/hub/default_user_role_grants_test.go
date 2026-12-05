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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func grantTestEnableExperiment(t *testing.T, srv *Server, st store.Store, enabled bool) {
	t.Helper()
	val := "false"
	if enabled {
		val = "true"
	}
	doc := json.RawMessage(`{"overrides":{"` + experiments.CustomDefaultUserRole + `":` + val + `}}`)
	_, err := st.UpsertHubSetting(context.Background(), "experiments", doc, "test", -1, "managed")
	require.NoError(t, err)
	ops := srv.GetOperationalSettings()
	if ops == nil {
		ops = NewOperationalSettings(st, emptyKoanf(), emptyKoanf())
		ops.server = srv
		srv.SetOperationalSettings(ops)
	}
	_, err = ops.Refresh(context.Background())
	require.NoError(t, err)
}

func grantTestSeedRole(t *testing.T, st store.Store, name, scopeType string, perms []string) *store.RoleDefinition {
	t.Helper()
	rd, err := st.CreateRoleDefinition(context.Background(), &store.RoleDefinition{
		Name:        name,
		Description: "test role " + name,
		ScopeType:   scopeType,
		Permissions: perms,
		System:      false,
	})
	require.NoError(t, err)
	return rd
}

func grantTestIsHubMember(t *testing.T, st store.Store, userID string) bool {
	t.Helper()
	ctx := context.Background()
	grp, err := st.GetGroupBySlug(ctx, hubMembersSlug)
	require.NoError(t, err)
	members, err := st.GetGroupMembers(ctx, grp.ID)
	require.NoError(t, err)
	for _, m := range members {
		if m.MemberType == store.GroupMemberTypeUser && m.MemberID == userID {
			return true
		}
	}
	return false
}

func grantTestSystemBindings(t *testing.T, st store.Store, userID string) []*store.RoleBinding {
	t.Helper()
	bindings, err := st.ListRoleBindingsForPrincipal(context.Background(), store.RoleBindingPrincipalUser, userID)
	require.NoError(t, err)
	var out []*store.RoleBinding
	for _, b := range bindings {
		if b.ScopeType == store.RoleScopeSystem {
			out = append(out, b)
		}
	}
	return out
}

func grantTestHubMembersSystemBindings(t *testing.T, st store.Store) []*store.RoleBinding {
	t.Helper()
	ctx := context.Background()
	grp, err := st.GetGroupBySlug(ctx, hubMembersSlug)
	require.NoError(t, err)
	bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalGroup, grp.ID)
	require.NoError(t, err)
	var out []*store.RoleBinding
	for _, b := range bindings {
		if b.ScopeType == store.RoleScopeSystem {
			out = append(out, b)
		}
	}
	return out
}

func grantTestAssertHubMembersBoundTo(t *testing.T, st store.Store, wantRoleDefID string) {
	t.Helper()
	bindings := grantTestHubMembersSystemBindings(t, st)
	require.Len(t, bindings, 1, "expected exactly 1 system-scope binding on hub-members")
	assert.Equal(t, wantRoleDefID, bindings[0].RoleDefinitionID)
	assert.Nil(t, bindings[0].NotBefore)
	assert.Nil(t, bindings[0].ExpiresAt)
}

func grantTestAssertHubMemberWithoutSentinel(t *testing.T, st store.Store, userID string) {
	t.Helper()
	assert.True(t, grantTestIsHubMember(t, st, userID), "user %s must be in hub-members", userID)
	for _, b := range grantTestSystemBindings(t, st, userID) {
		assert.NotEqual(t, store.SystemDefaultRoleCreatedBy, b.CreatedBy,
			"member must not hold legacy SystemDefaultRoleCreatedBy binding")
	}
}

func grantTestDriveOAuthLogin(t *testing.T, srv *Server, st store.Store, sub, email, displayName string) *store.User {
	t.Helper()
	ws := newTestWebServer(t, WebServerConfig{BaseURL: "http://localhost:8080"})
	ws.SetStore(st)
	ws.SetAccessSettingsProvider(srv)
	ws.SetDemotionSafe(&srv.demotionSafe)
	tokenSvc, err := NewUserTokenService(UserTokenConfig{AccessTokenDuration: DefaultGETokenTTL})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)
	ws.SetOAuthService(NewOAuthService(OAuthConfig{
		Web: OAuthClientConfig{
			Google: OAuthProviderConfig{ClientID: "cid", ClientSecret: "csec"},
		},
	}, nil))
	ws.oauthService.httpClient = &http.Client{
		Transport: &mockOAuthTransport{
			tokenJSON:    `{"access_token":"tok","token_type":"Bearer","expires_in":3600}`,
			userinfoJSON: `{"id":"` + sub + `","email":"` + email + `","verified_email":true,"name":"` + displayName + `"}`,
		},
	}

	reqSetup := httptest.NewRequest(http.MethodGet, "/auth/login/google", nil)
	recSetup := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(reqSetup, webSessionName)
	require.NoError(t, err)
	oauthState := "st-" + sub
	sess.Values[sessKeyOAuthState] = oauthState
	require.NoError(t, sess.Save(reqSetup, recSetup))

	reqCb := httptest.NewRequest(http.MethodGet, "/auth/callback/google?code=ok&state="+oauthState, nil)
	for _, c := range recSetup.Result().Cookies() {
		reqCb.AddCookie(c)
	}
	recCb := httptest.NewRecorder()
	ws.Handler().ServeHTTP(recCb, reqCb)
	require.Equal(t, http.StatusFound, recCb.Code)
	require.Equal(t, "/", recCb.Header().Get("Location"))

	u, err := st.GetUserByEmail(context.Background(), email)
	require.NoError(t, err)
	return u
}

func grantTestDriveProxyLogin(t *testing.T, srv *Server, st store.Store, sub, email, displayName string) *store.User {
	t.Helper()
	ws := newTestWebServer(t, WebServerConfig{
		AuthMode: "proxy",
		ProxyAuthenticator: &mockProxyAuthenticator{
			user: &ProxyUserInfo{Subject: sub, Email: email, DisplayName: displayName},
		},
	})
	ws.SetStore(st)
	ws.SetAccessSettingsProvider(srv)
	ws.SetDemotionSafe(&srv.demotionSafe)
	tokenSvc, err := NewUserTokenService(UserTokenConfig{AccessTokenDuration: DefaultGETokenTTL})
	require.NoError(t, err)
	ws.SetUserTokenService(tokenSvc)

	req := httptest.NewRequest(http.MethodGet, "/projects", nil)
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)
	require.NotEqual(t, http.StatusForbidden, rec.Code)
	require.NotEqual(t, http.StatusInternalServerError, rec.Code)

	u, err := st.GetUserByEmail(context.Background(), email)
	require.NoError(t, err)
	return u
}

func TestCustomDefaultUserRole_UnifiedHubMembersGroupBinding(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	grantTestEnableExperiment(t, srv, st, true)

	hubMemberRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)

	// Custom role without project.create (only user.read + broker.read).
	restrictedRD := grantTestSeedRole(t, st, "restricted-member", store.RoleScopeSystem, []string{"user.read", "broker.read"})

	// Existing member (in hub-members) and existing viewer (hub-viewer, not in hub-members).
	existingMember := &store.User{
		ID: generateID(), Email: "existing-member@example.com", DisplayName: "Existing Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, existingMember))
	require.NoError(t, syncHubRoleGrants(ctx, st, existingMember.ID, store.UserRoleMember, store.SystemReconcileCreatedBy))

	existingViewer := &store.User{
		ID: generateID(), Email: "existing-viewer@example.com", DisplayName: "Existing Viewer",
		Role: store.UserRoleViewer, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, existingViewer))
	require.NoError(t, syncHubRoleGrants(ctx, st, existingViewer.ID, store.UserRoleViewer, store.SystemReconcileCreatedBy))

	canCreateProject := func(u *store.User) bool {
		dec := srv.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "test")),
			Resource:   hubScopedResource("project", "hub"),
			Action:     ActionCreate,
			Permission: "project.create",
		})
		return dec.Allowed
	}

	// Initially: hub-members holds hub-member -> existingMember can create projects; viewer cannot.
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)
	assert.True(t, canCreateProject(existingMember), "standard member should be able to create projects")
	assert.False(t, canCreateProject(existingViewer), "viewer should not be able to create projects")

	// Save custom default_user_role via PUT /api/v1/admin/server-config (DB mode).
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{
			"auth": map[string]any{
				"default_user_role": restrictedRD.Name,
			},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// hub-members binding is atomically replaced with restrictedRD (exactly 1 system binding),
	// and existingMember's effective access changes immediately without restart or re-login.
	grantTestAssertHubMembersBoundTo(t, st, restrictedRD.ID)
	assert.False(t, canCreateProject(existingMember), "existing member should immediately lose project.create under restricted-member")
	assert.False(t, canCreateProject(existingViewer), "viewer remains unaffected")
	assert.False(t, grantTestIsHubMember(t, st, existingViewer.ID))

	// CAS conflict on access section rolls back atomically: hub-members binding stays restrictedRD.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"expected_revisions": map[string]int64{"access": 999},
		"server": map[string]any{
			"auth": map[string]any{
				"default_user_role": store.UserRoleMember,
			},
		},
	})
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, restrictedRD.ID)

	// Switching back to "member" atomically restores hub-member on hub-members.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{
			"auth": map[string]any{
				"default_user_role": store.UserRoleMember,
			},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)
	assert.True(t, canCreateProject(existingMember), "existing member should immediately regain project.create")
}

func TestCustomDefaultUserRole_StartupSeedAndMigration(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	grantTestEnableExperiment(t, srv, st, true)

	hubMemberRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)
	customRD := grantTestSeedRole(t, st, "startup-custom-member", store.RoleScopeSystem, []string{"user.read", "broker.read"})

	// 1. Seed legacy per-user SystemDefaultRoleCreatedBy bindings across user states.
	legacyMember := &store.User{
		ID: generateID(), Email: "legacy-member@example.com", DisplayName: "Legacy Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, legacyMember))
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: customRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      legacyMember.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemDefaultRoleCreatedBy,
	})
	require.NoError(t, err)

	legacyViewer := &store.User{
		ID: generateID(), Email: "legacy-viewer@example.com", DisplayName: "Legacy Viewer",
		Role: store.UserRoleViewer, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, legacyViewer))
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: customRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      legacyViewer.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemDefaultRoleCreatedBy,
	})
	require.NoError(t, err)

	legacyInvited := &store.User{
		ID: generateID(), Email: "legacy-invited@example.com", DisplayName: "Legacy Invited",
		Role: store.UserRoleMember, Status: store.UserStatusInvited, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, legacyInvited))
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: customRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      legacyInvited.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemDefaultRoleCreatedBy,
	})
	require.NoError(t, err)

	// Simulate an older binary having left BOTH hub-member and customRD on hub-members.
	hubMembersGrp, err := st.GetGroupBySlug(ctx, hubMembersSlug)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: customRD.ID,
		PrincipalType:    store.RoleBindingPrincipalGroup,
		PrincipalID:      hubMembersGrp.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)
	require.Len(t, grantTestHubMembersSystemBindings(t, st), 2)

	// Run startup seeding with defaultRole=customRD.Name, customEnabled=true.
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, st, customRD.Name, true)

	// Legacy member is migrated into hub-members and all sentinel bindings are deleted.
	grantTestAssertHubMemberWithoutSentinel(t, st, legacyMember.ID)
	assert.Empty(t, grantTestSystemBindings(t, st, legacyMember.ID))

	// Viewer and invited users had sentinel bindings removed and were NOT added to hub-members.
	assert.False(t, grantTestIsHubMember(t, st, legacyViewer.ID))
	assert.Empty(t, grantTestSystemBindings(t, st, legacyViewer.ID))
	assert.False(t, grantTestIsHubMember(t, st, legacyInvited.ID))
	assert.Empty(t, grantTestSystemBindings(t, st, legacyInvited.ID))

	// hub-members converges to exactly one binding pointing to customRD (no hub-member duplicate).
	grantTestAssertHubMembersBoundTo(t, st, customRD.ID)

	// Re-running startup seeding (restart) is idempotent and keeps customRD without re-adding hub-member.
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, st, customRD.Name, true)
	grantTestAssertHubMembersBoundTo(t, st, customRD.ID)

	// Restart with experiment disabled falls back to built-in hub-member (single binding).
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, st, customRD.Name, false)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	// Restart with custom role enabled again converges back to customRD.
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, st, customRD.Name, true)
	grantTestAssertHubMembersBoundTo(t, st, customRD.ID)

	// Restart with missing custom role falls back to hub-member (single binding).
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, st, "does-not-exist", true)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)
}

func TestCustomDefaultUserRole_AllProvisioningPaths(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	grantTestEnableExperiment(t, srv, st, true)

	customRole := grantTestSeedRole(t, st, "custom-all-paths", store.RoleScopeSystem, []string{"user.read", "broker.read"})
	srv.config.DefaultUserRole = customRole.Name
	srv.config.UserAccessMode = "open"
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, st, customRole.Name, true)
	grantTestAssertHubMembersBoundTo(t, st, customRole.ID)

	resolver := NewGoogleIdentityResolver(
		st,
		st,
		srv.isUserAuthorized,
		func(ctx context.Context, email string) string {
			return srv.getUserRole(ctx, email, "", "")
		},
		slog.Default(),
	)
	resolver.SetSignInPolicyDeps(srv.signInPolicyDeps())

	seedInvited := func(email string) *store.User {
		u := &store.User{
			ID: generateID(), Email: email, DisplayName: "Invited",
			Role: store.UserRoleMember, Status: store.UserStatusInvited, Created: time.Now(),
		}
		require.NoError(t, st.CreateUser(ctx, u))
		return u
	}

	// 1. provisionUser: new + invited activation
	uProvNew, err := srv.provisionUser(ctx, &ExternalUserInfo{Email: "prov-new@example.com", DisplayName: "Prov New"})
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, uProvNew.Role)
	grantTestAssertHubMemberWithoutSentinel(t, st, uProvNew.ID)

	invProv := seedInvited("prov-inv@example.com")
	uProvInv, err := srv.provisionUser(ctx, &ExternalUserInfo{Email: invProv.Email, DisplayName: "Prov Inv"})
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, uProvInv.Status)
	assert.Equal(t, store.UserRoleMember, uProvInv.Role)
	grantTestAssertHubMemberWithoutSentinel(t, st, uProvInv.ID)

	// 2. WebServer.handleOAuthCallback: new + invited activation + subsequent login
	uOAuthNew := grantTestDriveOAuthLogin(t, srv, st, "sub-oauth-new", "oauth-new@example.com", "OAuth New")
	assert.Equal(t, store.UserRoleMember, uOAuthNew.Role)
	grantTestAssertHubMemberWithoutSentinel(t, st, uOAuthNew.ID)
	_ = grantTestDriveOAuthLogin(t, srv, st, "sub-oauth-new", "oauth-new@example.com", "OAuth New")
	grantTestAssertHubMemberWithoutSentinel(t, st, uOAuthNew.ID)

	invOAuth := seedInvited("oauth-inv@example.com")
	uOAuthInv := grantTestDriveOAuthLogin(t, srv, st, "sub-oauth-inv", invOAuth.Email, "OAuth Inv")
	assert.Equal(t, store.UserStatusActive, uOAuthInv.Status)
	grantTestAssertHubMemberWithoutSentinel(t, st, uOAuthInv.ID)

	// 3. WebServer.proxyAuthMiddleware: new + invited activation + subsequent login
	uProxyNew := grantTestDriveProxyLogin(t, srv, st, "sub-proxy-new", "proxy-new@example.com", "Proxy New")
	assert.Equal(t, store.UserRoleMember, uProxyNew.Role)
	grantTestAssertHubMemberWithoutSentinel(t, st, uProxyNew.ID)
	_ = grantTestDriveProxyLogin(t, srv, st, "sub-proxy-new", "proxy-new@example.com", "Proxy New")
	grantTestAssertHubMemberWithoutSentinel(t, st, uProxyNew.ID)

	invProxy := seedInvited("proxy-inv@example.com")
	uProxyInv := grantTestDriveProxyLogin(t, srv, st, "sub-proxy-inv", invProxy.Email, "Proxy Inv")
	assert.Equal(t, store.UserStatusActive, uProxyInv.Status)
	grantTestAssertHubMemberWithoutSentinel(t, st, uProxyInv.ID)

	// 4. GoogleIdentityResolver.Resolve: new + invited activation + bound re-resolve
	uResNew, err := resolver.Resolve(ctx, &ValidatedGoogleIdentity{
		Subject: "sub-res-new", Email: "res-new@gmail.com", EmailVerified: true,
		DisplayName: "Res New", Issuer: googleCanonicalIssuer, UpstreamExpiry: time.Now().Add(time.Hour),
	}, ResolvePolicy{})
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, uResNew.Role)
	grantTestAssertHubMemberWithoutSentinel(t, st, uResNew.ID)

	_, err = resolver.Resolve(ctx, &ValidatedGoogleIdentity{
		Subject: "sub-res-new", Email: "res-new@gmail.com", EmailVerified: true,
		DisplayName: "Res New", Issuer: googleCanonicalIssuer, UpstreamExpiry: time.Now().Add(time.Hour),
	}, ResolvePolicy{})
	require.NoError(t, err)
	grantTestAssertHubMemberWithoutSentinel(t, st, uResNew.ID)

	invRes := seedInvited("res-inv@gmail.com")
	uResInv, err := resolver.Resolve(ctx, &ValidatedGoogleIdentity{
		Subject: "sub-res-inv", Email: invRes.Email, EmailVerified: true,
		DisplayName: "Res Inv", Issuer: googleCanonicalIssuer, UpstreamExpiry: time.Now().Add(time.Hour),
	}, ResolvePolicy{})
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusActive, uResInv.Status)
	grantTestAssertHubMemberWithoutSentinel(t, st, uResInv.ID)
}

func TestCustomDefaultUserRole_AdminDemotion(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	grantTestEnableExperiment(t, srv, st, true)

	customRole := grantTestSeedRole(t, st, "custom-demote", store.RoleScopeSystem, []string{"user.read"})
	srv.config.DefaultUserRole = customRole.Name
	srv.config.AdminEmails = []string{"keep-admin@example.com"}
	srv.config.UserAccessMode = "open"
	srv.demotionSafe.Store(true)
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, st, customRole.Name, true)

	keepAdmin := &store.User{
		ID: generateID(), Email: "keep-admin@example.com", DisplayName: "Keep",
		Role: store.UserRoleAdmin, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, keepAdmin))
	srv.ensureSuperAdminBinding(ctx, keepAdmin.ID)

	seedDemotableAdmin := func(name, email string) *store.User {
		u := &store.User{
			ID: generateID(), Email: email, DisplayName: name,
			Role: store.UserRoleAdmin, Status: store.UserStatusActive, Created: time.Now(),
		}
		require.NoError(t, st.CreateUser(ctx, u))
		srv.ensureSuperAdminBinding(ctx, u.ID)
		return u
	}

	// 1. Login-time demotion via provisionUser.
	demoteLogin := seedDemotableAdmin("demote-login", "demote-login@example.com")
	u, err := srv.provisionUser(ctx, &ExternalUserInfo{Email: demoteLogin.Email, DisplayName: "Demote Login"})
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, u.Role)
	grantTestAssertHubMemberWithoutSentinel(t, st, demoteLogin.ID)
	assert.Empty(t, grantTestSystemBindings(t, st, demoteLogin.ID))

	// 2. Token refresh demotion.
	demoteRefresh := seedDemotableAdmin("demote-refresh", "demote-refresh@example.com")
	_, refreshTok, _, err := srv.userTokenService.MintTokenPair(UserTokenSubject{
		UserID:      demoteRefresh.ID,
		Email:       demoteRefresh.Email,
		DisplayName: demoteRefresh.DisplayName,
		Role:        store.UserRoleAdmin,
		ClientType:  ClientTypeCLI,
	})
	require.NoError(t, err)
	body, _ := json.Marshal(map[string]string{"refreshToken": refreshTok})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.handleAuthRefresh(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMemberWithoutSentinel(t, st, demoteRefresh.ID)
	assert.Empty(t, grantTestSystemBindings(t, st, demoteRefresh.ID))

	// 3. Web OAuth and proxy-auth demotion.
	demoteOAuth := seedDemotableAdmin("demote-oauth", "demote-oauth@example.com")
	_ = grantTestDriveOAuthLogin(t, srv, st, "sub-demote-oauth", demoteOAuth.Email, "Demote OAuth")
	grantTestAssertHubMemberWithoutSentinel(t, st, demoteOAuth.ID)

	demoteProxy := seedDemotableAdmin("demote-proxy", "demote-proxy@example.com")
	_ = grantTestDriveProxyLogin(t, srv, st, "sub-demote-proxy", demoteProxy.Email, "Demote Proxy")
	grantTestAssertHubMemberWithoutSentinel(t, st, demoteProxy.ID)

	// 4. Startup ReconcileSuperAdminBindings with DB-configured access + experiments rows.
	demoteStartup := seedDemotableAdmin("demote-startup", "demote-startup@example.com")
	_, err = st.UpsertHubSetting(ctx, "access", json.RawMessage(`{"default_user_role":"`+customRole.Name+`"}`), "test", -1, "managed")
	require.NoError(t, err)
	srvWithNilOps := &Server{}
	startupRole, startupCustomOn := startupDefaultUserRoleConfig(ctx, st, srvWithNilOps, "member")
	assert.Equal(t, customRole.Name, startupRole)
	assert.True(t, startupCustomOn)

	safe, err := reconcileSuperAdminBindings(ctx, st, []string{keepAdmin.Email}, startupRole, startupCustomOn)
	require.NoError(t, err)
	assert.True(t, safe)
	gotStartup, err := st.GetUser(ctx, demoteStartup.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, gotStartup.Role)
	grantTestAssertHubMemberWithoutSentinel(t, st, demoteStartup.ID)
	assert.Empty(t, grantTestSystemBindings(t, st, demoteStartup.ID))
}

func TestCustomDefaultUserRole_AdminOverride(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	grantTestEnableExperiment(t, srv, st, true)

	customRole := grantTestSeedRole(t, st, "custom-override", store.RoleScopeSystem, []string{"user.read"})
	srv.config.DefaultUserRole = customRole.Name
	srv.config.UserAccessMode = "open"
	seedDefaultGroupsAndBindingsWithDefaultRole(ctx, st, customRole.Name, true)

	u1, err := srv.provisionUser(ctx, &ExternalUserInfo{Email: "override1@example.com", DisplayName: "Override 1"})
	require.NoError(t, err)
	grantTestAssertHubMemberWithoutSentinel(t, st, u1.ID)

	// Admin PATCH to "viewer" removes hub-members and grants hub-viewer.
	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/users/"+u1.ID, map[string]string{"role": store.UserRoleViewer})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.False(t, grantTestIsHubMember(t, st, u1.ID))
	hubViewerRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
	require.NoError(t, err)
	bindings := grantTestSystemBindings(t, st, u1.ID)
	require.Len(t, bindings, 1)
	assert.Equal(t, hubViewerRD.ID, bindings[0].RoleDefinitionID)

	// Admin PATCH back to "member" restores hub-members and removes hub-viewer.
	rec = doRequest(t, srv, http.MethodPatch, "/api/v1/users/"+u1.ID, map[string]string{"role": store.UserRoleMember})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMemberWithoutSentinel(t, st, u1.ID)
	assert.Empty(t, grantTestSystemBindings(t, st, u1.ID))
}

func TestCustomDefaultUserRole_RoleEditGuardBoundToHubMembers(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	grantTestEnableExperiment(t, srv, st, true)

	roleA := grantTestSeedRole(t, st, "holder-role-a", store.RoleScopeSystem, []string{"user.read"})
	ineligibleOther := grantTestSeedRole(t, st, "other-with-skill", store.RoleScopeSystem, []string{"user.read", "skill.create"})

	// Save roleA as default_user_role so it is bound to hub-members.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{"auth": map[string]any{"default_user_role": roleA.Name}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, roleA.ID)

	// 1. Update guard blocks adding unsupported bare catalog write permissions to roleA.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+roleA.ID, updateRoleDefinitionRequest{
		Name:        roleA.Name,
		Description: "attempt to add skill.create while bound",
		Permissions: []string{"user.read", "skill.create"},
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 2. Update guard blocks renaming an ineligible role onto the active default_user_role name.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+ineligibleOther.ID, updateRoleDefinitionRequest{
		Name:        roleA.Name,
		Description: "rename bypass attempt",
		Permissions: []string{"user.read", "skill.create"},
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// 3. Even if default_user_role is pointed elsewhere or the experiment is off,
	// if hub-members still holds a custom role binding (e.g. before restart in
	// file mode), roleIsBoundToHubMembers still blocks adding unsupported writes.
	srv.config.DefaultUserRole = store.UserRoleMember
	grantTestEnableExperiment(t, srv, st, false)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+roleA.ID, updateRoleDefinitionRequest{
		Name:        roleA.Name,
		Description: "attempt while bound to hub-members with experiment off",
		Permissions: []string{"user.read", "harness_config.create"},
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "hub-members")

	// 4. Once hub-members is reconciled back to hub-member, updating the
	// unreferenced role succeeds.
	hubMemberRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{"auth": map[string]any{"default_user_role": store.UserRoleMember}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+roleA.ID, updateRoleDefinitionRequest{
		Name:        roleA.Name,
		Description: "no longer bound to hub-members",
		Permissions: []string{"user.read", "skill.create"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestCustomDefaultUserRole_RuntimeExperimentToggleEchoAndRename(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	grantTestEnableExperiment(t, srv, st, true)
	ops := srv.GetOperationalSettings()
	require.NotNil(t, ops)

	hubMemberRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)
	customRD := grantTestSeedRole(t, st, "runtime-toggle-custom", store.RoleScopeSystem, []string{"user.read", "broker.read"})

	// Save custom default_user_role -> hub-members immediately binds to customRD.
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{"auth": map[string]any{"default_user_role": customRD.Name}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, customRD.ID)

	// (a) Runtime disable of hub.custom_default_user_role immediately falls back
	// hub-members to built-in hub-member (matching GET default_user_role_warning).
	_, err = ops.Update(ctx, "experiments",
		json.RawMessage(`{"overrides":{"`+experiments.CustomDefaultUserRole+`":false}}`), "admin", -1, "managed")
	require.NoError(t, err)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	// (b) Simulate restart with experiment off (still hub-member), then runtime
	// re-enable of hub.custom_default_user_role -> hub-members immediately
	// converges back to customRD.
	srv.ReconcileStartupAdminBindings(ctx)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	_, err = ops.Update(ctx, "experiments",
		json.RawMessage(`{"overrides":{"`+experiments.CustomDefaultUserRole+`":true}}`), "admin", -1, "managed")
	require.NoError(t, err)
	grantTestAssertHubMembersBoundTo(t, st, customRD.ID)

	// (c) Echo save of default_user_role repairs any drift on hub-members even
	// when the access row itself is unchanged.
	hubMembersGrp, err := st.GetGroupBySlug(ctx, hubMembersSlug)
	require.NoError(t, err)
	require.NoError(t, st.WithTx(ctx, func(tx store.Store) error {
		_, rErr := reconcileHubMembersGroupBindingTx(ctx, tx, nil, hubMembersGrp.ID, hubMemberRD, store.SystemReconcileCreatedBy, nil)
		return rErr
	}))
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/server-config", map[string]any{
		"server": map[string]any{"auth": map[string]any{"default_user_role": customRD.Name}},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, customRD.ID)

	// (d) Renaming the configured custom role away immediately reconciles
	// hub-members back to hub-member (matching GET role_not_found warning),
	// and renaming it back immediately restores customRD on hub-members.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+customRD.ID, updateRoleDefinitionRequest{
		Name:        "runtime-toggle-custom-renamed",
		Description: "renamed away",
		Permissions: []string{"user.read", "broker.read"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+customRD.ID, updateRoleDefinitionRequest{
		Name:        customRD.Name,
		Description: "renamed back",
		Permissions: []string{"user.read", "broker.read"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, customRD.ID)

	// (e) Experiment-on flow: rename custom role away (falls back to hub-member),
	// then POST /api/v1/admin/roles creating a new role under the configured name ->
	// hub-members immediately binds to the newly created role.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+customRD.ID, updateRoleDefinitionRequest{
		Name:        "runtime-toggle-custom-old",
		Description: "renamed away to make room for new role",
		Permissions: []string{"user.read", "broker.read"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/admin/roles", createRoleDefinitionRequest{
		Name:        customRD.Name,
		Description: "newly created under configured default name",
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"user.read", "broker.read"},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var createdRD store.RoleDefinition
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createdRD))
	grantTestAssertHubMembersBoundTo(t, st, createdRD.ID)

	// (f) Delete while experiment off -> re-enable (stays hub-member) ->
	// duplicate or import under the configured name immediately binds hub-members.
	_, err = ops.Update(ctx, "experiments",
		json.RawMessage(`{"overrides":{"`+experiments.CustomDefaultUserRole+`":false}}`), "admin", -1, "managed")
	require.NoError(t, err)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/admin/roles/"+createdRD.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	_, err = ops.Update(ctx, "experiments",
		json.RawMessage(`{"overrides":{"`+experiments.CustomDefaultUserRole+`":true}}`), "admin", -1, "managed")
	require.NoError(t, err)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	// Duplicate customRD (currently named runtime-toggle-custom-old) back to customRD.Name.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/admin/roles/"+customRD.ID+"/duplicate", duplicateRoleDefinitionRequest{
		Name: customRD.Name,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var dupRD store.RoleDefinition
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &dupRD))
	grantTestAssertHubMembersBoundTo(t, st, dupRD.ID)

	// (g) Edit from ineligible -> eligible without renaming: disable experiment,
	// add skill.create to dupRD, re-enable experiment (hub-members stays hub-member
	// due to role_ineligible), then remove skill.create keeping the same name ->
	// hub-members immediately binds to dupRD.
	_, err = ops.Update(ctx, "experiments",
		json.RawMessage(`{"overrides":{"`+experiments.CustomDefaultUserRole+`":false}}`), "admin", -1, "managed")
	require.NoError(t, err)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+dupRD.ID, updateRoleDefinitionRequest{
		Name:        dupRD.Name,
		Description: "made ineligible while experiment off",
		Permissions: []string{"user.read", "skill.create"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	_, err = ops.Update(ctx, "experiments",
		json.RawMessage(`{"overrides":{"`+experiments.CustomDefaultUserRole+`":true}}`), "admin", -1, "managed")
	require.NoError(t, err)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+dupRD.ID, updateRoleDefinitionRequest{
		Name:        dupRD.Name,
		Description: "made eligible again without renaming",
		Permissions: []string{"user.read", "broker.read"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, dupRD.ID)

	// (h) Import under configured name after rename-away also reconciles immediately.
	rec = doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+dupRD.ID, updateRoleDefinitionRequest{
		Name:        "runtime-toggle-custom-dup-old",
		Description: "renamed away before import",
		Permissions: []string{"user.read", "broker.read"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/admin/roles/import", map[string]any{
		"version": "1",
		"roles": []map[string]any{
			{
				"name":        customRD.Name,
				"description": "imported under configured default name",
				"scopeType":   store.RoleScopeSystem,
				"permissions": []string{"user.read", "broker.read"},
			},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	importedRD, err := st.GetRoleDefinitionByName(ctx, customRD.Name, store.RoleScopeSystem)
	require.NoError(t, err)
	grantTestAssertHubMembersBoundTo(t, st, importedRD.ID)
}

func TestCustomDefaultUserRole_ReservedRoleNames(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	grantTestEnableExperiment(t, srv, st, true)

	customMember := grantTestSeedRole(t, st, "member", store.RoleScopeSystem, []string{"user.read"})
	customViewer := grantTestSeedRole(t, st, "viewer", store.RoleScopeSystem, []string{"user.read"})
	customAdmin := grantTestSeedRole(t, st, "admin", store.RoleScopeSystem, []string{"user.read"})
	eligible := grantTestSeedRole(t, st, "custom-safe", store.RoleScopeSystem, []string{"user.read"})

	// Reserved names must never appear in eligible_default_roles; they appear in ineligible_default_roles.
	listed, ineligible := listDefaultRoles(ctx, st)
	var names []string
	for _, r := range listed {
		names = append(names, r.Name)
	}
	assert.Contains(t, names, eligible.Name)
	assert.NotContains(t, names, customMember.Name)
	assert.NotContains(t, names, customViewer.Name)
	assert.NotContains(t, names, customAdmin.Name)
	var ineligibleNames []string
	for _, r := range ineligible {
		ineligibleNames = append(ineligibleNames, r.Name)
	}
	assert.Contains(t, ineligibleNames, customMember.Name)
	assert.Contains(t, ineligibleNames, customViewer.Name)
	assert.Contains(t, ineligibleNames, customAdmin.Name)

	// When default_user_role is unset (built-in "member"), updating the unrelated
	// custom role named "member" to add skill.create must NOT be blocked by the guard.
	srv.config.DefaultUserRole = ""
	srv.config.UserAccessMode = "open"
	rec := doRequest(t, srv, http.MethodPut, "/api/v1/admin/roles/"+customMember.ID, updateRoleDefinitionRequest{
		Name:        "member",
		Description: "unrelated custom role named member",
		Permissions: []string{"user.read", "skill.create"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Provisioning with default_user_role == "" or "member" grants hub-members.
	uMember, err := srv.provisionUser(ctx, &ExternalUserInfo{Email: "res-member@example.com", DisplayName: "Member"})
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleMember, uMember.Role)
	grantTestAssertHubMemberWithoutSentinel(t, st, uMember.ID)

	// Provisioning with default_user_role == "viewer" grants built-in hub-viewer.
	srv.config.DefaultUserRole = store.UserRoleViewer
	uViewer, err := srv.provisionUser(ctx, &ExternalUserInfo{Email: "res-viewer@example.com", DisplayName: "Viewer"})
	require.NoError(t, err)
	assert.Equal(t, store.UserRoleViewer, uViewer.Role)
	assert.False(t, grantTestIsHubMember(t, st, uViewer.ID))
	hubViewerRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
	require.NoError(t, err)
	viewerBindings := grantTestSystemBindings(t, st, uViewer.ID)
	require.Len(t, viewerBindings, 1)
	assert.Equal(t, hubViewerRD.ID, viewerBindings[0].RoleDefinitionID)
	assert.NotEqual(t, customViewer.ID, viewerBindings[0].RoleDefinitionID)
}

func TestCustomDefaultUserRole_StartupConfigPrecedenceMatchesSnapshot(t *testing.T) {
	_, st := testServer(t)
	ctx := context.Background()

	// Enable experiment in DB so both startup and runtime see custom default roles enabled.
	_, err := st.UpsertHubSetting(ctx, "experiments",
		json.RawMessage(`{"overrides":{"`+experiments.CustomDefaultUserRole+`":true}}`), "test", -1, "managed")
	require.NoError(t, err)

	srvNoOps := &Server{}

	// Case 1: DB "access" row absent -> falls back to cfgDefaultRole.
	gotRole, gotEnabled := startupDefaultUserRoleConfig(ctx, st, srvNoOps, store.UserRoleViewer)
	assert.Equal(t, store.UserRoleViewer, gotRole)
	assert.True(t, gotEnabled)

	// Case 2a: DB "access" row present with custom role AND env var set to "member" ->
	// node-local env var wins on this node, matching OperationalSettings.Snapshot() (Option 1, ptone/scion#2068).
	_, err = st.UpsertHubSetting(ctx, "access",
		json.RawMessage(`{"default_user_role":"restricted"}`), "test", -1, "managed")
	require.NoError(t, err)

	bootstrapK := koanf.New(".")
	require.NoError(t, bootstrapK.Load(confmap.Provider(map[string]any{
		"server.auth.default_user_role": store.UserRoleMember,
	}, "."), nil))

	t.Run("node-local env wins over managed DB row", func(t *testing.T) {
		t.Setenv("SCION_SERVER_AUTH_DEFAULTUSERROLE", store.UserRoleMember)
		envK := koanf.New(".")
		require.NoError(t, envK.Load(confmap.Provider(map[string]any{
			"server.auth.default_user_role": store.UserRoleMember,
		}, "."), nil))
		ops := NewOperationalSettings(st, bootstrapK, envK)
		_, err := ops.Refresh(ctx)
		require.NoError(t, err)
		snap := ops.Snapshot()

		gotRole, gotEnabled := startupDefaultUserRoleConfig(ctx, st, srvNoOps, store.UserRoleMember)
		assert.Equal(t, store.UserRoleMember, snap.DefaultUserRole)
		assert.Equal(t, snap.DefaultUserRole, gotRole, "startup default_user_role must match runtime snapshot when DB row and env var are both set")
		assert.True(t, gotEnabled)
	})

	// Case 2b: DB "access" row present with custom role and no env var ->
	// DB row wins over bootstrap config, matching OperationalSettings.Snapshot().
	opsNoEnv := NewOperationalSettings(st, bootstrapK, emptyKoanf())
	_, err = opsNoEnv.Refresh(ctx)
	require.NoError(t, err)
	snapNoEnv := opsNoEnv.Snapshot()

	gotRole, gotEnabled = startupDefaultUserRoleConfig(ctx, st, srvNoOps, store.UserRoleMember)
	assert.Equal(t, "restricted", snapNoEnv.DefaultUserRole)
	assert.Equal(t, snapNoEnv.DefaultUserRole, gotRole, "startup default_user_role must match runtime snapshot when DB row wins over bootstrap")
	assert.True(t, gotEnabled)

	// Case 3: DB "access" row present with empty default_user_role AND cfgDefaultRole="viewer" ->
	// DB row is authoritative ("" -> effective "member"), matching OperationalSettings.Snapshot().
	_, err = st.UpsertHubSetting(ctx, "access", json.RawMessage(`{}`), "test", -1, "managed")
	require.NoError(t, err)
	bootstrapViewerK := koanf.New(".")
	require.NoError(t, bootstrapViewerK.Load(confmap.Provider(map[string]any{
		"server.auth.default_user_role": store.UserRoleViewer,
	}, "."), nil))
	opsEmpty := NewOperationalSettings(st, bootstrapViewerK, emptyKoanf())
	_, err = opsEmpty.Refresh(ctx)
	require.NoError(t, err)
	snapEmpty := opsEmpty.Snapshot()

	gotRole, _ = startupDefaultUserRoleConfig(ctx, st, srvNoOps, store.UserRoleViewer)
	assert.Equal(t, "", snapEmpty.DefaultUserRole)
	assert.Equal(t, snapEmpty.DefaultUserRole, gotRole, "startup default_user_role must match runtime snapshot when DB access row has empty default_user_role")
}

type defaultRoleFaultStore struct {
	store.Store
	lookupRoleName string
	lookupErr      error
	failCreateRB   error
}

func (f *defaultRoleFaultStore) GetRoleDefinitionByName(ctx context.Context, name, scopeType string) (*store.RoleDefinition, error) {
	if f.lookupErr != nil && name == f.lookupRoleName {
		return nil, f.lookupErr
	}
	return f.Store.GetRoleDefinitionByName(ctx, name, scopeType)
}

func (f *defaultRoleFaultStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return f.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&defaultRoleFaultStore{
			Store:          tx,
			lookupRoleName: f.lookupRoleName,
			lookupErr:      f.lookupErr,
			failCreateRB:   f.failCreateRB,
		})
	})
}

func (f *defaultRoleFaultStore) CreateRoleBinding(ctx context.Context, rb *store.RoleBinding) (*store.RoleBinding, error) {
	if f.failCreateRB != nil {
		return nil, f.failCreateRB
	}
	return f.Store.CreateRoleBinding(ctx, rb)
}

func TestCustomDefaultUserRole_LookupErrorFailsClosedAndTxRollsBack(t *testing.T) {
	_, st := testServer(t)
	ctx := context.Background()

	hubMemberRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	require.NoError(t, err)
	customRole := grantTestSeedRole(t, st, "custom-tx-test", store.RoleScopeSystem, []string{"user.read"})

	// 1. Transient store lookup error in resolveHubMembersTargetRole returns error
	// and does not clobber the existing hub-members binding.
	lookupFault := &defaultRoleFaultStore{
		Store:          st,
		lookupRoleName: customRole.Name,
		lookupErr:      errors.New("simulated transient db error"),
	}
	_, err = resolveHubMembersTargetRole(ctx, lookupFault, customRole.Name, true, false)
	require.Error(t, err)
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)

	// 2. Failure during CreateRoleBinding inside WithTx rolls back BOTH the
	// access hub_setting upsert and any hub-members binding mutation atomically.
	createFault := &defaultRoleFaultStore{
		Store:        st,
		failCreateRB: errors.New("simulated binding write error"),
	}
	hubMembersGrp, err := st.GetGroupBySlug(ctx, hubMembersSlug)
	require.NoError(t, err)
	err = createFault.WithTx(ctx, func(tx store.Store) error {
		if _, uErr := tx.UpsertHubSetting(ctx, "access", json.RawMessage(`{"default_user_role":"`+customRole.Name+`"}`), "admin", -1, "managed"); uErr != nil {
			return uErr
		}
		_, rErr := reconcileHubMembersGroupBindingTx(ctx, tx, nil, hubMembersGrp.ID, customRole, store.AdminAPICreatedBy, nil)
		return rErr
	})
	require.Error(t, err)

	// Neither the access setting nor the hub-members binding was committed.
	_, err = st.GetHubSetting(ctx, "access")
	assert.ErrorIs(t, err, store.ErrNotFound, "rollback must revert access setting upsert on binding failure")
	grantTestAssertHubMembersBoundTo(t, st, hubMemberRD.ID)
}

func TestCustomDefaultUserRole_FallbackSyncsPersistedUserRole(t *testing.T) {
	_, st := testServer(t)
	ctx := context.Background()

	// Persisted User.Role="viewer" with defaultRole="member" syncs hub-viewer.
	uViewer := &store.User{
		ID: generateID(), Email: "race-viewer@example.com", DisplayName: "Race Viewer",
		Role: store.UserRoleViewer, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, uViewer))
	require.NoError(t, applyDefaultUserRoleGrants(ctx, st, uViewer.ID, store.UserRoleViewer, store.UserRoleMember, true))
	assert.False(t, grantTestIsHubMember(t, st, uViewer.ID), "persisted viewer must not be added to hub-members")
	hubViewerRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubViewer, store.RoleScopeSystem)
	require.NoError(t, err)
	bindings := grantTestSystemBindings(t, st, uViewer.ID)
	require.Len(t, bindings, 1)
	assert.Equal(t, hubViewerRD.ID, bindings[0].RoleDefinitionID)

	// Vice versa: persisted User.Role="member" with defaultRole="viewer" syncs hub-members.
	uMember := &store.User{
		ID: generateID(), Email: "race-member@example.com", DisplayName: "Race Member",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, uMember))
	require.NoError(t, applyDefaultUserRoleGrants(ctx, st, uMember.ID, store.UserRoleMember, store.UserRoleViewer, true))
	grantTestAssertHubMemberWithoutSentinel(t, st, uMember.ID)
}

// TestCustomDefaultUserRole_ConcurrentFirstSignIn_Postgres exercises concurrent
// first sign-in and transactional hub_settings + hub-members role-binding
// replacement on real Postgres (and SQLite when PG is not configured).
func TestCustomDefaultUserRole_ConcurrentFirstSignIn_Postgres(t *testing.T) {
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	reconcileBuiltInRoles(ctx, st)
	seedDefaultGroupsAndBindings(ctx, st)

	customRole := grantTestSeedRole(t, st, "pg-custom-member", store.RoleScopeSystem, []string{"user.read"})
	hubMembersGrp, err := st.GetGroupBySlug(ctx, hubMembersSlug)
	require.NoError(t, err)

	// Transactional UpsertHubSetting + reconcileHubMembersGroupBindingTx on Postgres.
	require.NoError(t, st.WithTx(ctx, func(tx store.Store) error {
		if _, err := tx.UpsertHubSetting(ctx, "access", json.RawMessage(`{"default_user_role":"`+customRole.Name+`"}`), "admin", -1, "managed"); err != nil {
			return err
		}
		_, err := reconcileHubMembersGroupBindingTx(ctx, tx, nil, hubMembersGrp.ID, customRole, store.AdminAPICreatedBy, nil)
		return err
	}))
	grantTestAssertHubMembersBoundTo(t, st, customRole.ID)

	// Concurrent first sign-in grants add the user to hub-members cleanly with no sentinel bindings.
	u := &store.User{
		ID: generateID(), Email: "pg-concurrent@example.com", DisplayName: "PG Concurrent",
		Role: store.UserRoleMember, Status: store.UserStatusActive, Created: time.Now(),
	}
	require.NoError(t, st.CreateUser(ctx, u))

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- applyDefaultUserRoleGrants(ctx, st, u.ID, store.UserRoleMember, customRole.Name, true)
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
	grantTestAssertHubMemberWithoutSentinel(t, st, u.ID)
}
