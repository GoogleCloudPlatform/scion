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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func makeCLITestTarGz(t *testing.T, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "scion",
		Mode:     0o755,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}))
	_, err := tw.Write(content)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func cliReleasesTestServer(t *testing.T, enableExperiment bool) (*Server, store.Store, *store.User, *store.User, *mockAuditLogger) {
	t.Helper()
	srv, s := testServer(t)
	localStor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(localStor)

	audit := &mockAuditLogger{}
	srv.auditLogger = audit

	if enableExperiment {
		setServerExperimentDefault(t, srv, experiments.HubCLIReleases, true)
	}

	ctx := context.Background()
	adminID := hubConfigTokenUser(t, s, "cli-rel-admin", store.SystemRoleSuperAdmin)
	admin, err := s.GetUser(ctx, adminID)
	require.NoError(t, err)

	member := &store.User{
		ID:          api.NewUUID(),
		Email:       "cli-rel-member@example.com",
		DisplayName: "Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, member))

	return srv, s, admin, member, audit
}

func TestCLIReleases_ExperimentDisabled_Returns404(t *testing.T) {
	srv, _, admin, member, _ := cliReleasesTestServer(t, false)

	clientPaths := []string{
		"/api/v1/cli-releases/manifest",
		"/api/v1/cli-releases/v0.12.0/SHA256SUMS",
		"/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
	}
	for _, p := range clientPaths {
		rec := doRequestAsUser(t, srv, member, http.MethodGet, p, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "GET %s should 404 when experiment is off", p)
	}

	adminCases := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/admin/maintenance/cli-releases", nil},
		{http.MethodPut, "/api/v1/admin/maintenance/cli-releases/config", map[string]any{"enabled": true}},
		{http.MethodPost, "/api/v1/admin/maintenance/cli-releases/mirror", map[string]any{"tag": "v0.12.0"}},
		{http.MethodPost, "/api/v1/admin/maintenance/cli-releases/v0.12.0/assets/linux/amd64", nil},
		{http.MethodDelete, "/api/v1/admin/maintenance/cli-releases/v0.12.0", nil},
	}
	for _, tc := range adminCases {
		rec := doRequestAsUser(t, srv, admin, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s should 404 when experiment is off", tc.method, tc.path)
	}
}

func TestCLIReleases_NotPublicOrBypassRoutes(t *testing.T) {
	clientPatterns := []string{
		"GET /api/v1/cli-releases/manifest",
		"GET /api/v1/cli-releases/{tag}/SHA256SUMS",
		"GET /api/v1/cli-releases/{tag}/assets/{os}/{arch}",
	}
	for _, pat := range clientPatterns {
		meta, ok := routeMetadataTable[pat]
		require.True(t, ok, "routeMetadataTable missing %q", pat)
		assert.Equal(t, RouteAuthenticated, meta.Classification, "%q must be RouteAuthenticated, never RoutePublic", pat)
	}
	adminPatterns := []string{
		"GET /api/v1/admin/maintenance/cli-releases",
		"PUT /api/v1/admin/maintenance/cli-releases/config",
		"POST /api/v1/admin/maintenance/cli-releases/mirror",
		"POST /api/v1/admin/maintenance/cli-releases/{tag}/assets/{os}/{arch}",
		"DELETE /api/v1/admin/maintenance/cli-releases/{tag}",
	}
	for _, pat := range adminPatterns {
		meta, ok := routeMetadataTable[pat]
		require.True(t, ok, "routeMetadataTable missing %q", pat)
		assert.Equal(t, RouteHubAdmin, meta.Classification, "%q must be RouteHubAdmin", pat)
		assert.Equal(t, "hub.maintenance.execute", meta.Permission, "%q must require hub.maintenance.execute", pat)
		assert.Equal(t, authzop.ReasonHostOperations, meta.SessionOnly, "%q must enforce SessionOnly(ReasonHostOperations)", pat)
	}
	for _, rt := range publicIngressRoutes {
		assert.False(t, strings.HasPrefix(rt.RouteID, "cliReleases.") || strings.HasPrefix(rt.RouteID, "admin.maintenance.cliReleases."),
			"publicIngressRoutes must not include CLI releases route %q", rt.RouteID)
	}
}

func userIdentForTest(u *store.User) *AuthenticatedUser {
	return NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, string(ClientTypeWeb))
}

func doCLIReleaseRequestAsUser(t *testing.T, srv *Server, user *store.User, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	token, _, _, err := srv.userTokenService.GenerateTokenPair(
		user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestCLIReleases_AuthzMatrix(t *testing.T) {
	srv, s, admin, member, _ := cliReleasesTestServer(t, true)
	ctx := context.Background()

	// Seed an enabled pinned release so client GET routes return 200 for authorized users.
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/maintenance/cli-releases/config", map[string]any{
		"enabled":    true,
		"mode":       "pinned",
		"pinned_tag": "v0.12.0",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	tgz := makeCLITestTarGz(t, []byte("fake-scion-binary-v0.12.0"))
	upRec := doCLIReleaseRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/maintenance/cli-releases/v0.12.0/assets/linux/amd64", tgz)
	require.Equal(t, http.StatusOK, upRec.Code, upRec.Body.String())

	// Enable test-admin tier so test_hub_admin JWT authenticates and reaches
	// TestAdminPolicyDeny on hub.maintenance.execute (returning 403).
	srv.setTestAdminTier(t, func(string) bool { return true }, time.Now)

	// Prepare credentials for authz matrix:
	// 1. Admin UAT (hub-bounded)
	adminUAT := mintHubBrokerUAT(t, srv, admin.ID, "hub_config:read", "hub_config:update")
	// 2. Member UAT (hub-bounded, self-scoped inbox:read)
	memberUAT := mintHubBrokerUAT(t, srv, member.ID, "inbox:read")
	// 3. Real persisted Agent + recorded Agent JWT so it authenticates and hits 403 authz denial.
	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "cli-rel-test-proj",
		Slug:    "cli-rel-test-proj",
		OwnerID: admin.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	ag := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "cli-rel-agent-1",
		Name:      "cli-rel-agent-1",
		ProjectID: proj.ID,
		OwnerID:   admin.ID,
		Phase:     "running",
	}
	require.NoError(t, s.CreateAgent(ctx, ag))
	agentToken := srv.generateRecordedAgentToken(t, ag.ID, proj.ID, []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	// 4. Test-admin user (test_hub_admin holding real hub-admin role binding)
	hubAdminRD, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	taExpires := time.Now().UTC().Add(30 * time.Minute)
	taPurpose := "cli releases authz matrix test"
	taIssuance := api.NewUUID()
	testAdmin := &store.User{
		ID:          api.NewUUID(),
		Email:       "cli-rel-test-admin@" + store.TestAdminEmailDomain(store.UserKindTestHubAdmin),
		DisplayName: "Test Admin",
		Role:        store.TestAdminRole(store.UserKindTestHubAdmin),
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestHubAdmin,
		ExpiresAt:   &taExpires,
		IssuedBy:    &admin.ID,
		Purpose:     &taPurpose,
		IssuanceID:  &taIssuance,
	}
	_, err = s.CreateTestAdminUser(ctx, testAdmin, hubAdminRD.ID)
	require.NoError(t, err)

	// Helper to run request with arbitrary context identity directly against srv.mux.
	runWithCtx := func(method, path string, body []byte, fn func(context.Context) context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if fn != nil {
			req = req.WithContext(fn(req.Context()))
		}
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		return w
	}

	// --- Admin routes: ONLY PrincipalUser + CredentialSessionJWT with hub.maintenance.execute ---
	adminRoutes := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/admin/maintenance/cli-releases", nil},
		{http.MethodPut, "/api/v1/admin/maintenance/cli-releases/config", []byte(`{"enabled":true,"mode":"pinned","pinned_tag":"v0.12.0"}`)},
		{http.MethodPost, "/api/v1/admin/maintenance/cli-releases/mirror", []byte(`{"tag":"v0.12.0"}`)},
		{http.MethodPost, "/api/v1/admin/maintenance/cli-releases/v0.12.0/assets/linux/amd64", tgz},
		{http.MethodDelete, "/api/v1/admin/maintenance/cli-releases/v0.12.0", nil},
	}
	for _, rt := range adminRoutes {
		// Unauthenticated -> 401
		unauthReq := httptest.NewRequest(rt.method, rt.path, bytes.NewReader(rt.body))
		unauthRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(unauthRec, unauthReq)
		assert.Equal(t, http.StatusUnauthorized, unauthRec.Code, "unauth %s %s", rt.method, rt.path)

		// Non-admin session -> 403
		memRec := doCLIReleaseRequestAsUser(t, srv, member, rt.method, rt.path, rt.body)
		assert.Equal(t, http.StatusForbidden, memRec.Code, "member session %s %s", rt.method, rt.path)

		// Admin UAT -> 403 (SessionOnly!)
		uatReq := httptest.NewRequest(rt.method, rt.path, bytes.NewReader(rt.body))
		uatReq.Header.Set("Authorization", "Bearer "+adminUAT)
		uatRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(uatRec, uatReq)
		assert.Equal(t, http.StatusForbidden, uatRec.Code, "admin UAT %s %s", rt.method, rt.path)

		// Agent JWT -> 403
		agRec := doRequestWithAgentToken(t, srv, rt.method, rt.path, nil, agentToken)
		assert.Equal(t, http.StatusForbidden, agRec.Code, "agent JWT %s %s", rt.method, rt.path)

		// Broker-OBO -> 403
		oboRec := runWithCtx(rt.method, rt.path, rt.body, func(c context.Context) context.Context {
			c = contextWithIdentity(c, userIdentForTest(admin))
			return contextWithBrokerOnBehalfOf(c, BrokerOnBehalfOf{Broker: &brokerIdentityImpl{brokerID: "broker-1"}, BrokerID: "broker-1"})
		})
		assert.Equal(t, http.StatusForbidden, oboRec.Code, "broker-OBO %s %s", rt.method, rt.path)

		// Test-admin -> 403 (hub.maintenance.execute is TestAdminPolicyDeny)
		taRec := runWithCtx(rt.method, rt.path, rt.body, func(c context.Context) context.Context {
			return contextWithIdentity(c, userIdentForTest(testAdmin))
		})
		assert.Equal(t, http.StatusForbidden, taRec.Code, "test-admin %s %s", rt.method, rt.path)
	}

	// --- Client download routes: UserIdentity only (401 unauth, 403 agent/broker/delegated/Broker-OBO, 200 user session & UAT) ---
	clientPaths := []string{
		"/api/v1/cli-releases/manifest",
		"/api/v1/cli-releases/v0.12.0/SHA256SUMS",
		"/api/v1/cli-releases/v0.12.0/assets/linux/amd64",
	}
	for _, p := range clientPaths {
		// Unauthenticated -> 401
		unauthReq := httptest.NewRequest(http.MethodGet, p, nil)
		unauthRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(unauthRec, unauthReq)
		assert.Equal(t, http.StatusUnauthorized, unauthRec.Code, "unauth GET %s", p)

		// Agent JWT -> 403
		agRec := doRequestWithAgentToken(t, srv, http.MethodGet, p, nil, agentToken)
		assert.Equal(t, http.StatusForbidden, agRec.Code, "agent JWT GET %s", p)

		// Broker identity -> 403
		brRec := runWithCtx(http.MethodGet, p, nil, func(c context.Context) context.Context {
			return contextWithIdentity(c, &brokerIdentityImpl{brokerID: "broker-1"})
		})
		assert.Equal(t, http.StatusForbidden, brRec.Code, "broker GET %s", p)

		// Broker-OBO -> 403
		oboRec := runWithCtx(http.MethodGet, p, nil, func(c context.Context) context.Context {
			c = contextWithIdentity(c, userIdentForTest(member))
			return contextWithBrokerOnBehalfOf(c, BrokerOnBehalfOf{Broker: &brokerIdentityImpl{brokerID: "broker-1"}, BrokerID: "broker-1"})
		})
		assert.Equal(t, http.StatusForbidden, oboRec.Code, "broker-OBO GET %s", p)

		// Regular non-admin session user -> 200
		memRec := doCLIReleaseRequestAsUser(t, srv, member, http.MethodGet, p, nil)
		assert.Equal(t, http.StatusOK, memRec.Code, "member session GET %s: %s", p, memRec.Body.String())

		// Regular user UAT -> 200
		uatRec := doRequestWithUAT(t, srv, memberUAT, http.MethodGet, p, nil)
		assert.Equal(t, http.StatusOK, uatRec.Code, "member UAT GET %s: %s", p, uatRec.Body.String())
	}
}

func TestCLIReleases_EndToEnd_HeadersAuditAndLogRedaction(t *testing.T) {
	srv, _, admin, member, audit := cliReleasesTestServer(t, true)

	// Enable hosting pinned to v0.12.0.
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/maintenance/cli-releases/config", map[string]any{
		"enabled":    true,
		"mode":       "pinned",
		"pinned_tag": "v0.12.0",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Upload linux/amd64 archive.
	tgz := makeCLITestTarGz(t, []byte("scion-binary-payload"))
	upRec := doCLIReleaseRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/maintenance/cli-releases/v0.12.0/assets/linux/amd64", tgz)
	require.Equal(t, http.StatusOK, upRec.Code, upRec.Body.String())

	// Download asset as regular member and verify hardened headers.
	dlRec := doRequestAsUser(t, srv, member, http.MethodGet, "/api/v1/cli-releases/v0.12.0/assets/linux/amd64", nil)
	require.Equal(t, http.StatusOK, dlRec.Code)
	assert.Equal(t, `attachment; filename="scion-linux-amd64.tar.gz"`, dlRec.Header().Get("Content-Disposition"))
	assert.Equal(t, "nosniff", dlRec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "sandbox", dlRec.Header().Get("Content-Security-Policy"))
	assert.Equal(t, "private, no-store", dlRec.Header().Get("Cache-Control"))
	assert.NotEmpty(t, dlRec.Header().Get("ETag"))
	assert.Equal(t, tgz, dlRec.Body.Bytes())

	// Active release delete refused without force, allowed with force=true.
	delRec := doRequestAsUser(t, srv, admin, http.MethodDelete, "/api/v1/admin/maintenance/cli-releases/v0.12.0", nil)
	assert.Equal(t, http.StatusConflict, delRec.Code)

	delForceRec := doRequestAsUser(t, srv, admin, http.MethodDelete, "/api/v1/admin/maintenance/cli-releases/v0.12.0?force=true", nil)
	assert.Equal(t, http.StatusOK, delForceRec.Code)

	// Verify audit events emitted for config_changed, asset_uploaded, release_deleted.
	require.Len(t, audit.cliReleaseEvents, 3)
	assert.Equal(t, CLIReleaseKindConfigChanged, audit.cliReleaseEvents[0].Kind)
	assert.Equal(t, CLIReleaseKindAssetUploaded, audit.cliReleaseEvents[1].Kind)
	assert.Equal(t, CLIReleaseKindReleaseDeleted, audit.cliReleaseEvents[2].Kind)

	// Verify LogAuditLogger.LogCLIReleaseEvent formats cleanly and handles nil safely.
	var logBuf bytes.Buffer
	origLogger := slog.Default()
	l := &LogAuditLogger{log: slog.New(slog.NewJSONHandler(&logBuf, nil))}
	_ = origLogger
	require.NoError(t, l.LogCLIReleaseEvent(context.Background(), &CLIReleaseEvent{
		Kind:      CLIReleaseKindAssetUploaded,
		Actor:     admin.Email,
		ActorID:   admin.ID,
		Tag:       "v0.12.0",
		OS:        "linux",
		Arch:      "amd64",
		SHA256:    "abc123",
		Size:      42,
		Origin:    "admin_upload",
		Timestamp: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
	}))
	assert.Contains(t, logBuf.String(), `"event_type":"cli_release"`)
	assert.Contains(t, logBuf.String(), `"kind":"asset_uploaded"`)
	var nilLogger *LogAuditLogger
	assert.NoError(t, nilLogger.LogCLIReleaseEvent(context.Background(), &CLIReleaseEvent{}))
	assert.NoError(t, l.LogCLIReleaseEvent(context.Background(), nil))
}

// unclassifiedUserIdentity implements UserIdentity via a named field (without
// embedding AuthenticatedUser) so credentialContextForIdentity returns an empty Kind.
type unclassifiedUserIdentity struct {
	u *AuthenticatedUser
}

func (i *unclassifiedUserIdentity) ID() string          { return i.u.ID() }
func (i *unclassifiedUserIdentity) Type() string        { return i.u.Type() }
func (i *unclassifiedUserIdentity) Email() string       { return i.u.Email() }
func (i *unclassifiedUserIdentity) DisplayName() string { return i.u.DisplayName() }
func (i *unclassifiedUserIdentity) Role() string        { return i.u.Role() }

func TestCLIReleases_ClientCredentialAllowlist(t *testing.T) {
	srv, _, admin, member, _ := cliReleasesTestServer(t, true)

	// Seed an enabled pinned release so allowed callers get 200.
	rec := doRequestAsUser(t, srv, admin, http.MethodPut, "/api/v1/admin/maintenance/cli-releases/config", map[string]any{
		"enabled":    true,
		"mode":       "pinned",
		"pinned_tag": "v0.12.0",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	tgz := makeCLITestTarGz(t, []byte("scion-binary-v0.12.0"))
	upRec := doCLIReleaseRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/admin/maintenance/cli-releases/v0.12.0/assets/linux/amd64", tgz)
	require.Equal(t, http.StatusOK, upRec.Code, upRec.Body.String())

	callManifest := func(fn func(context.Context) context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/cli-releases/manifest", nil)
		req = req.WithContext(fn(req.Context()))
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		return w
	}

	// Unclassified / empty CredentialKind -> 403
	unclassified := &unclassifiedUserIdentity{u: userIdentForTest(member)}
	require.Empty(t, credentialContextForIdentity(unclassified).Kind, "precondition: custom UserIdentity must classify to empty CredentialKind")
	w := callManifest(func(c context.Context) context.Context {
		return contextWithIdentity(c, unclassified)
	})
	assert.Equal(t, http.StatusForbidden, w.Code, "empty/unclassified CredentialKind must be denied with 403")

	// Non-allowed CredentialContext kinds paired with a UserIdentity -> 403
	deniedKinds := []CredentialKind{
		CredentialKindFederation,
		CredentialKindHubDelivery,
		CredentialKindSCIM,
		CredentialKindOAuth,
		CredentialKindBroker,
		CredentialKindAgentJWT,
		CredentialKindDelegatedAgent,
	}
	for _, kind := range deniedKinds {
		w := callManifest(func(c context.Context) context.Context {
			c = contextWithIdentity(c, userIdentForTest(member))
			return contextWithCredentialContext(c, CredentialContext{Kind: kind})
		})
		assert.Equal(t, http.StatusForbidden, w.Code, "CredentialKind %q must be denied with 403", kind)
	}

	// Allowlisted user credential kinds -> 200
	allowedKinds := []CredentialKind{
		CredentialKindInteractive,
		CredentialKindDev,
		CredentialKindUAT,
	}
	for _, kind := range allowedKinds {
		w := callManifest(func(c context.Context) context.Context {
			c = contextWithIdentity(c, userIdentForTest(member))
			return contextWithCredentialContext(c, CredentialContext{Kind: kind})
		})
		assert.Equal(t, http.StatusOK, w.Code, "CredentialKind %q should be admitted with 200", kind)
	}
}
