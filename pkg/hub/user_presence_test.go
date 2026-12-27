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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func doPresenceRequest(
	t *testing.T,
	srv *Server,
	ident Identity,
	cred CredentialContext,
	method, path string,
	body any,
	headers map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		bodyReader = bytes.NewReader(b)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "http://hub.test"+path, bodyReader)
	req.Host = "hub.test"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	ctx := req.Context()
	if ident != nil {
		ctx = contextWithIdentity(ctx, ident)
	}
	if cred.Kind != "" {
		ctx = contextWithCredentialContext(ctx, cred)
	}
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

type fakePresenceProxyAuth struct {
	user *ProxyUserInfo
	err  error
}

func (f *fakePresenceProxyAuth) Authenticate(*http.Request) (*ProxyUserInfo, error) {
	return f.user, f.err
}
func (f *fakePresenceProxyAuth) Name() string               { return "fake-iap" }
func (f *fakePresenceProxyAuth) AssertionHeaders() []string { return nil }

func TestUserPresence_EndToEndAndSecurityInvariants(t *testing.T) {
	srv, st := testServer(t)
	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.SetEventPublisher(pub)
	ctx := context.Background()

	// Seed users: admin, userA (member of proj1), userB (member of proj1), userC (non-member).
	adminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin-pres@example.com",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	userA := &store.User{
		ID:          uuid.NewString(),
		Email:       "usera-pres@example.com",
		DisplayName: "User A",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	userB := &store.User{
		ID:          uuid.NewString(),
		Email:       "userb-pres@example.com",
		DisplayName: "User B",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	userC := &store.User{
		ID:          uuid.NewString(),
		Email:       "userc-pres@example.com",
		DisplayName: "User C",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	for _, u := range []*store.User{adminUser, userA, userB, userC} {
		require.NoError(t, st.CreateUser(ctx, u))
	}

	proj1 := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Presence Proj 1",
		Slug:    "pres-proj-1-" + uuid.NewString()[:6],
		OwnerID: adminUser.ID,
	}
	proj2 := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Presence Proj 2",
		Slug:    "pres-proj-2-" + uuid.NewString()[:6],
		OwnerID: adminUser.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj1))
	require.NoError(t, st.CreateProject(ctx, proj2))

	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	for _, uid := range []string{userA.ID, userB.ID} {
		_, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               uuid.NewString(),
			RoleDefinitionID: memberRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      uid,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj1.ID,
		})
		require.NoError(t, err)
	}

	adminIdent := NewAuthenticatedUser(adminUser.ID, adminUser.Email, adminUser.DisplayName, store.UserRoleAdmin, "")
	userAIdent := NewAuthenticatedUser(userA.ID, userA.Email, userA.DisplayName, store.UserRoleMember, "")
	userBIdent := NewAuthenticatedUser(userB.ID, userB.Email, userB.DisplayName, store.UserRoleMember, "")
	userCIdent := NewAuthenticatedUser(userC.ID, userC.Email, userC.DisplayName, store.UserRoleMember, "")
	sessionCred := CredentialContext{Kind: CredentialKindInteractive}
	sameOrigin := map[string]string{"Origin": "http://hub.test"}

	// 1. Default OFF: routes fail closed with 404 experiment_disabled.
	rec := doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "browser-a1", "state": "active"}, sameOrigin)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = doPresenceRequest(t, srv, userBIdent, sessionCred, http.MethodGet, "/api/v1/projects/"+proj1.ID+"/presence", nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Enable hub.user_presence.
	setServerExperimentDefault(t, srv, experiments.UserPresence, true)

	// 2. Hardening checks (SEC-6): cross-origin -> 403, non-JSON -> 415, unknown field -> 400.
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "browser-a1", "state": "active"},
		map[string]string{"Origin": "https://evil.example"})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "browser-a1", "state": "active"},
		map[string]string{"Origin": "http://hub.test", "Content-Type": "text/plain"})
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "browser-a1", "state": "active", "pageUrl": "/agents"}, sameOrigin)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 3. SessionOnly check (SEC-5, POL-3): scoped UAT rejected on write and human read.
	uatCred := CredentialContext{Kind: CredentialKindUAT}
	rec = doPresenceRequest(t, srv, userAIdent, uatCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "browser-a1", "state": "active"}, sameOrigin)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doPresenceRequest(t, srv, userBIdent, uatCred, http.MethodGet, "/api/v1/projects/"+proj1.ID+"/presence", nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 4. Valid heartbeat from userA -> active; userB sees active; userC gets 403; users.last_seen untouched.
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "browser-a1", "state": "active"}, sameOrigin)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store, private", rec.Header().Get("Cache-Control"))

	gotA, err := st.GetUser(ctx, userA.ID)
	require.NoError(t, err)
	assert.True(t, gotA.LastSeen.IsZero(), "presence heartbeats must not update users.last_seen (SEC-2, POL-5)")

	rec = doPresenceRequest(t, srv, userBIdent, sessionCred, http.MethodGet, "/api/v1/projects/"+proj1.ID+"/presence", nil, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store, private", rec.Header().Get("Cache-Control"))
	var snap struct {
		Presence map[string]string `json:"presence"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &snap))
	assert.Equal(t, map[string]string{userA.ID: "active"}, snap.Presence)

	rec = doPresenceRequest(t, srv, userCIdent, sessionCred, http.MethodGet, "/api/v1/projects/"+proj1.ID+"/presence", nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 5. Agent caller: rejected on write; allowed on home project (shared_projects only); denied on other project.
	agentIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: uuid.NewString()},
		ProjectID: proj1.ID,
		Scopes:    []AgentTokenScope{ScopeProjectRead},
	}}
	agentCred := CredentialContext{Kind: CredentialKindAgentJWT}
	rec = doPresenceRequest(t, srv, agentIdent, agentCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "agent-c", "state": "active"}, sameOrigin)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = doPresenceRequest(t, srv, agentIdent, agentCred, http.MethodGet, "/api/v1/projects/"+proj1.ID+"/presence", nil, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	rec = doPresenceRequest(t, srv, agentIdent, agentCred, http.MethodGet, "/api/v1/projects/"+proj2.ID+"/presence", nil, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// 6. Strict self-only preference guard (SEC-1, POL-4):
	// Admin cannot patch userA's preferences.presence.
	rec = doPresenceRequest(t, srv, adminIdent, sessionCred, http.MethodPatch, "/api/v1/users/"+userA.ID,
		map[string]any{"preferences": map[string]any{"presence": map[string]string{"visibility": "hidden"}}}, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// userA switches visibility to users_only -> self sees it, admin has it stripped on GET.
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPatch, "/api/v1/users/"+userA.ID,
		map[string]any{"preferences": map[string]any{"presence": map[string]string{"visibility": "users_only"}}}, nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = doPresenceRequest(t, srv, adminIdent, sessionCred, http.MethodGet, "/api/v1/users/"+userA.ID, nil, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	var adminRead UserWithCapabilities
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adminRead))
	if adminRead.Preferences != nil {
		assert.Nil(t, adminRead.Preferences.Presence, "admin must not see another user's preferences.presence (SEC-1, POL-4)")
	}

	// Agent now sees empty presence (userA is users_only); human userB still sees userA.
	rec = doPresenceRequest(t, srv, agentIdent, agentCred, http.MethodGet, "/api/v1/projects/"+proj1.ID+"/presence", nil, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	snap.Presence = nil
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &snap))
	assert.Empty(t, snap.Presence)

	// userA opts out (hidden) -> immediate DisableUser clears lease.
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPatch, "/api/v1/users/"+userA.ID,
		map[string]any{"preferences": map[string]any{"presence": map[string]string{"visibility": "hidden"}}}, nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = doPresenceRequest(t, srv, userBIdent, sessionCred, http.MethodGet, "/api/v1/projects/"+proj1.ID+"/presence", nil, nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	snap.Presence = nil
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &snap))
	assert.Empty(t, snap.Presence)

	// Re-enable userA to test proxy/IAP logout and revoke-sessions.
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPatch, "/api/v1/users/"+userA.ID,
		map[string]any{"preferences": map[string]any{"presence": map[string]string{"visibility": "shared_projects"}}}, nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "proxy-tab", "state": "active"}, sameOrigin)
	assert.Equal(t, http.StatusOK, rec.Code)

	// 7. Proxy/IAP logout clears presence lease before early return (SEC-3).
	ws := &WebServer{
		config:            WebServerConfig{AuthMode: "proxy"},
		presenceLogoutHub: srv,
	}
	logoutReq := httptest.NewRequest(http.MethodPost, "http://hub.test/auth/logout", nil)
	logoutReq.Header.Set("X-Scion-Presence-Client", "proxy-tab")
	logoutReq = logoutReq.WithContext(contextWithIdentity(logoutReq.Context(), userAIdent))
	logoutRec := httptest.NewRecorder()
	ws.handleLogout(logoutRec, logoutReq)
	assert.Equal(t, http.StatusOK, logoutRec.Code)

	stAfterLogout, err := srv.PresenceService().GetUserState(ctx, userA.ID)
	require.NoError(t, err)
	assert.Equal(t, store.PresenceStateOffline, stAfterLogout)

	// 8. revoke-sessions clears presence and publishes session_revoked SSE close (SEC-3, SEC-7).
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "rev-tab", "state": "active"}, sameOrigin)
	assert.Equal(t, http.StatusOK, rec.Code)

	memCh, unsub := srv.events.Subscribe(membershipChangedSubjectFor(userA.ID))
	defer unsub()

	rec = doPresenceRequest(t, srv, adminIdent, sessionCred, http.MethodPost, "/api/v1/users/"+userA.ID+"/revoke-sessions", nil, nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	stAfterRevoke, err := srv.PresenceService().GetUserState(ctx, userA.ID)
	require.NoError(t, err)
	assert.Equal(t, store.PresenceStateOffline, stAfterRevoke)

	select {
	case evt := <-memCh:
		assert.True(t, membershipChangedNames(evt, userA.ID))
		assert.Equal(t, membershipChangedReasonSessionRevoked, membershipChangedReason(evt))
	case <-time.After(2 * time.Second):
		t.Fatal("expected session_revoked membershipChangedEvent on revoke-sessions")
	}

	// 9. userActivityMiddleware exempts /api/v1/presence and /api/v1/presence/offline
	// through the full srv.Handler() middleware chain.
	webToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		userB.ID, userB.Email, userB.DisplayName, userB.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/v1/presence", `{"clientId":"mw-tab","state":"active"}`},
		{"/api/v1/presence/offline", `{"clientId":"mw-tab"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://hub.test"+tc.path, bytes.NewBufferString(tc.body))
		req.Host = "hub.test"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://hub.test")
		req.Header.Set("Authorization", "Bearer "+webToken)
		wRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(wRec, req)
		assert.Equal(t, http.StatusOK, wRec.Code, "path=%s", tc.path)
	}
	if srv.userActivity != nil {
		srv.userActivity.Close(ctx)
	}
	gotBAfterHandler, err := st.GetUser(ctx, userB.ID)
	require.NoError(t, err)
	assert.True(t, gotBAfterHandler.LastSeen.IsZero(), "full srv.Handler() middleware must not update users.last_seen on presence endpoints")

	// 10. Proxy/IAP logout without scion_session cookie or context identity falls back
	// to ProxyAuthenticator.Authenticate(r) + store lookup.
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "iap-nocookie", "state": "active"}, sameOrigin)
	assert.Equal(t, http.StatusOK, rec.Code)

	wsProxyFallback := &WebServer{
		config: WebServerConfig{
			AuthMode:           "proxy",
			ProxyAuthenticator: &fakePresenceProxyAuth{user: &ProxyUserInfo{Email: userA.Email}},
		},
		store:             st,
		presenceLogoutHub: srv,
	}
	iapLogoutReq := httptest.NewRequest(http.MethodPost, "http://hub.test/auth/logout", nil)
	iapLogoutReq.Header.Set("X-Scion-Presence-Client", "iap-nocookie")
	iapLogoutRec := httptest.NewRecorder()
	wsProxyFallback.handleLogout(iapLogoutRec, iapLogoutReq)
	assert.Equal(t, http.StatusOK, iapLogoutRec.Code)

	stAfterIAPFallback, err := srv.PresenceService().GetUserState(ctx, userA.ID)
	require.NoError(t, err)
	assert.Equal(t, store.PresenceStateOffline, stAfterIAPFallback)

	// 11. SCIM email sync (PublishConduitAuthzChanged) does NOT clear presence or
	// emit session_revoked; SCIM deactivation (AfterUserDeactivated) DOES.
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "scim-tab", "state": "active"}, sameOrigin)
	assert.Equal(t, http.StatusOK, rec.Code)

	sd := scimDeps{s: srv}
	sd.PublishConduitAuthzChanged(userA.ID)
	stAfterEmailSync, err := srv.PresenceService().GetUserState(ctx, userA.ID)
	require.NoError(t, err)
	assert.Equal(t, store.PresenceStateActive, stAfterEmailSync, "SCIM non-deactivating email sync must not clear presence")
	select {
	case evt := <-memCh:
		t.Fatalf("unexpected membershipChangedEvent on non-deactivating SCIM sync: %+v", evt)
	case <-time.After(50 * time.Millisecond):
	}

	sd.AfterUserDeactivated(ctx, userA.ID)
	stAfterSCIMDeact, err := srv.PresenceService().GetUserState(ctx, userA.ID)
	require.NoError(t, err)
	assert.Equal(t, store.PresenceStateOffline, stAfterSCIMDeact, "SCIM deactivation must clear presence")
	select {
	case evt := <-memCh:
		assert.True(t, membershipChangedNames(evt, userA.ID))
		assert.Equal(t, membershipChangedReasonSessionRevoked, membershipChangedReason(evt))
	case <-time.After(2 * time.Second):
		t.Fatal("expected session_revoked membershipChangedEvent on SCIM deactivation")
	}

	// 12. afterUserDeleted publishes session_revoked to close open SSE streams.
	srv.afterUserDeleted(ctx, userA.ID)
	select {
	case evt := <-memCh:
		assert.True(t, membershipChangedNames(evt, userA.ID))
		assert.Equal(t, membershipChangedReasonSessionRevoked, membershipChangedReason(evt))
	case <-time.After(2 * time.Second):
		t.Fatal("expected session_revoked membershipChangedEvent on afterUserDeleted")
	}
}

func TestUserPresence_ChatMembersAndLegacyEndpointAndDeleteOffline(t *testing.T) {
	srv, st := testServer(t)
	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.SetEventPublisher(pub)
	ctx := context.Background()

	adminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "admin-chatpres@example.com",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	userA := &store.User{
		ID:          uuid.NewString(),
		Email:       "usera-chatpres@example.com",
		DisplayName: "User A",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	userB := &store.User{
		ID:          uuid.NewString(),
		Email:       "userb-chatpres@example.com",
		DisplayName: "User B",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	for _, u := range []*store.User{adminUser, userA, userB} {
		require.NoError(t, st.CreateUser(ctx, u))
	}

	proj := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Chat Presence Project",
		Slug:    "chat-pres-proj-" + uuid.NewString()[:6],
		OwnerID: adminUser.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	for _, uid := range []string{adminUser.ID, userA.ID, userB.ID} {
		_, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID:               uuid.NewString(),
			RoleDefinitionID: memberRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      uid,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
		})
		require.NoError(t, err)
	}

	// Enable hub.user_presence.
	setServerExperimentDefault(t, srv, experiments.UserPresence, true)

	sessionCred := CredentialContext{Kind: CredentialKindInteractive}
	sameOrigin := map[string]string{"Origin": "http://hub.test"}
	userAIdent := NewAuthenticatedUser(userA.ID, userA.Email, userA.DisplayName, store.UserRoleMember, "")
	userBIdent := NewAuthenticatedUser(userB.ID, userB.Email, userB.DisplayName, store.UserRoleMember, "")

	// 1. userA reports "away" via /api/v1/presence; userB reports via legacy POST /api/v1/chat/presence.
	rec := doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodPost, "/api/v1/presence",
		map[string]string{"clientId": "tab-a", "state": "away"}, sameOrigin)
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doPresenceRequest(t, srv, userBIdent, sessionCred, http.MethodPost, "/api/v1/chat/presence",
		map[string]any{"projectIds": []string{proj.ID}}, sameOrigin)
	require.Equal(t, http.StatusOK, rec.Code)

	// 2. GET /api/v1/chat/spaces/{projectId}/members returns PresenceService states
	//    and Cache-Control: no-store, private.
	rec = doPresenceRequest(t, srv, userBIdent, sessionCred, http.MethodGet,
		"/api/v1/chat/spaces/"+proj.ID+"/members?include=humans", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store, private", rec.Header().Get("Cache-Control"))

	var resp struct {
		Humans []struct {
			ID            string `json:"id"`
			PresenceState string `json:"presenceState"`
		} `json:"humans"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	statesByID := make(map[string]string, len(resp.Humans))
	for _, h := range resp.Humans {
		statesByID[h.ID] = h.PresenceState
	}
	assert.Equal(t, "away", statesByID[userA.ID])
	assert.Equal(t, "active", statesByID[userB.ID])
	assert.Equal(t, "", statesByID[adminUser.ID])

	// 3. Opt-out userB -> legacy POST /api/v1/chat/presence honors opt-out and returns disabled.
	rec = doPresenceRequest(t, srv, userBIdent, sessionCred, http.MethodPatch, "/api/v1/users/"+userB.ID,
		map[string]any{"preferences": map[string]any{"presence": map[string]any{"visibility": "hidden"}}}, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doPresenceRequest(t, srv, userBIdent, sessionCred, http.MethodPost, "/api/v1/chat/presence",
		map[string]any{"projectIds": []string{proj.ID}}, sameOrigin)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"ok","state":"disabled"}`, rec.Body.String())

	// Members endpoint now omits presence for userB (empty string, indistinguishable from offline).
	rec = doPresenceRequest(t, srv, userAIdent, sessionCred, http.MethodGet,
		"/api/v1/chat/spaces/"+proj.ID+"/members?include=humans", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	resp.Humans = nil
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	statesByID = make(map[string]string, len(resp.Humans))
	for _, h := range resp.Humans {
		statesByID[h.ID] = h.PresenceState
	}
	assert.Equal(t, "", statesByID[userB.ID])

	// 4. Deleting active/away userA emits project.<proj>.presence offline SSE event.
	presCh, unsubPres := srv.events.Subscribe("project." + proj.ID + ".presence")
	defer unsubPres()

	rec = doRequest(t, srv, http.MethodDelete, "/api/v1/users/"+userA.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code)

	select {
	case evt := <-presCh:
		var payload struct {
			UserID string `json:"userId"`
			State  string `json:"state"`
		}
		require.NoError(t, json.Unmarshal(evt.Data, &payload))
		assert.Equal(t, userA.ID, payload.UserID)
		assert.Equal(t, "offline", payload.State)
	case <-time.After(2 * time.Second):
		t.Fatal("expected offline presence SSE event on user deletion")
	}
}

func TestUserPresence_LegacyChatEndpointHardeningAndActivityExemption(t *testing.T) {
	srv, st := testServer(t)
	pub := NewChannelEventPublisher()
	defer pub.Close()
	srv.SetEventPublisher(pub)
	ctx := context.Background()

	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "legacy-hardening@example.com",
		DisplayName: "Legacy Hardening",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, user))

	proj := &store.Project{
		ID:      uuid.NewString(),
		Name:    "Legacy Hardening Proj",
		Slug:    "legacy-hardening-" + uuid.NewString()[:6],
		OwnerID: user.ID,
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		RoleDefinitionID: memberRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      user.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)

	userIdent := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, store.UserRoleMember, "")
	sessionCred := CredentialContext{Kind: CredentialKindInteractive}
	uatCred := CredentialContext{Kind: CredentialKindUAT}
	sameOrigin := map[string]string{"Origin": "http://hub.test"}

	// 1. With hub.user_presence OFF: legacy behavior accepts POST /api/v1/chat/presence
	//    without Origin header.
	setServerExperimentDefault(t, srv, experiments.UserPresence, false)
	rec := doPresenceRequest(t, srv, userIdent, sessionCred, http.MethodPost, "/api/v1/chat/presence",
		map[string]any{"projectIds": []string{proj.ID}}, nil)
	assert.Equal(t, http.StatusOK, rec.Code)

	// 2. With hub.user_presence ON: full presence invariants apply.
	setServerExperimentDefault(t, srv, experiments.UserPresence, true)

	// Non-session UAT credential -> 403.
	rec = doPresenceRequest(t, srv, userIdent, uatCred, http.MethodPost, "/api/v1/chat/presence",
		map[string]any{"projectIds": []string{proj.ID}}, sameOrigin)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Missing Origin -> 403.
	rec = doPresenceRequest(t, srv, userIdent, sessionCred, http.MethodPost, "/api/v1/chat/presence",
		map[string]any{"projectIds": []string{proj.ID}}, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Cross-origin -> 403.
	rec = doPresenceRequest(t, srv, userIdent, sessionCred, http.MethodPost, "/api/v1/chat/presence",
		map[string]any{"projectIds": []string{proj.ID}}, map[string]string{"Origin": "https://evil.example"})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// Non-JSON Content-Type -> 415.
	rec = doPresenceRequest(t, srv, userIdent, sessionCred, http.MethodPost, "/api/v1/chat/presence",
		map[string]any{"projectIds": []string{proj.ID}},
		map[string]string{"Origin": "http://hub.test", "Content-Type": "text/plain"})
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	// Valid interactive session + same-origin JSON -> 200 with Cache-Control: no-store, private.
	// Run through full srv.Handler() middleware to verify users.last_seen is not updated.
	webToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "http://hub.test/api/v1/chat/presence", bytes.NewBufferString(`{"projectIds":[]}`))
	req.Host = "hub.test"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://hub.test")
	req.Header.Set("Authorization", "Bearer "+webToken)
	wRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(wRec, req)
	require.Equal(t, http.StatusOK, wRec.Code)
	assert.Equal(t, "no-store, private", wRec.Header().Get("Cache-Control"))
	if srv.userActivity != nil {
		srv.userActivity.Close(ctx)
	}
	gotUser, err := st.GetUser(ctx, user.ID)
	require.NoError(t, err)
	assert.True(t, gotUser.LastSeen.IsZero(), "POST /api/v1/chat/presence must not update users.last_seen when hub.user_presence is enabled")

	// Rate-limit exhaustion: burst is 10; 1 request already succeeded above, so 9 more succeed and the next -> 429.
	for i := 1; i < 10; i++ {
		r := doPresenceRequest(t, srv, userIdent, sessionCred, http.MethodPost, "/api/v1/chat/presence",
			map[string]any{"projectIds": []string{proj.ID}}, sameOrigin)
		require.Equal(t, http.StatusOK, r.Code, "burst request %d should succeed", i+1)
	}
	throttled := doPresenceRequest(t, srv, userIdent, sessionCred, http.MethodPost, "/api/v1/chat/presence",
		map[string]any{"projectIds": []string{proj.ID}}, sameOrigin)
	assert.Equal(t, http.StatusTooManyRequests, throttled.Code)
	assert.NotEmpty(t, throttled.Header().Get("Retry-After"))
}
