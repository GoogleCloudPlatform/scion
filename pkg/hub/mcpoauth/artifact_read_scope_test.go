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

package mcpoauth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifactReadScope_NormalizationAndCeiling(t *testing.T) {
	// Advertisement is gated on hub.artifacts_apps.
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeMessaging}, mcpoauth.SupportedScopesFor(false))
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke}, mcpoauth.SupportedScopesFor(true))

	// Plural alias must never be accepted.
	_, err := mcpoauth.ValidateAndNormalizeScopesFor("mcp:artifacts:read", nil, true)
	assert.Error(t, err)

	// Sole selector for mcp:artifact:read is artifact:read (permission ID "artifact.read").
	artCeiling, ok := mcpoauth.CeilingForScopes([]string{mcpoauth.ScopeArtifactRead})
	require.True(t, ok)
	assert.Equal(t, permissions.CeilingVersionV1, artCeiling.Version)
	assert.Equal(t, []string{"artifact.read"}, artCeiling.PermissionIDs)
	assert.True(t, artCeiling.Allows("artifact.read"))
	assert.False(t, artCeiling.Allows("artifact.create"))
	assert.False(t, artCeiling.Allows("artifact.manage"))
	assert.False(t, artCeiling.Allows("artifact.app.invoke"))
	assert.False(t, artCeiling.Allows("artifact.app.publish"))
	assert.False(t, artCeiling.Allows("artifact.app.respond"))
	assert.False(t, artCeiling.Allows("project.read"))
	assert.False(t, artCeiling.Allows("agent.message"))
	assert.False(t, artCeiling.Allows("inbox.read"))

	// Existing messaging scopes must NOT gain artifact.read.
	for _, sc := range []string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeMessaging} {
		c, ok := mcpoauth.CeilingForScopes([]string{sc})
		require.True(t, ok)
		assert.False(t, c.Allows("artifact.read"), "scope %s must not include artifact.read", sc)
	}

	// Omitted scope defaults.
	scopes, err := mcpoauth.ValidateAndNormalizeScopesFor("", nil, true)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead}, scopes)

	scopes, err = mcpoauth.ValidateAndNormalizeScopesFor("", nil, false)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, scopes)

	// Restricted static client excluding artifact read keeps previously valid omitted-scope auth working.
	scopes, err = mcpoauth.ValidateAndNormalizeScopesFor("", []string{mcpoauth.ScopeMessaging}, true)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, scopes)

	// Restricted static client forbidding messaging default requires explicit allowed request.
	_, err = mcpoauth.ValidateAndNormalizeScopesFor("", []string{mcpoauth.ScopeArtifactRead}, true)
	assert.Error(t, err)
	_, err = mcpoauth.ValidateAndNormalizeScopesFor("", []string{mcpoauth.ScopeMessagingRead}, true)
	assert.Error(t, err)

	// Explicit narrow requests never auto-append mcp:artifact:read.
	scopes, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:messaging", nil, true)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, scopes)

	scopes, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:messaging:read", nil, true)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead}, scopes)

	// Explicit mcp:artifact:read alone works when enabled, rejected when disabled.
	scopes, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:artifact:read", nil, true)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeArtifactRead}, scopes)

	_, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:artifact:read", nil, false)
	assert.Error(t, err)

	// Explicit disallowed scope rejected even when apps are enabled.
	_, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:messaging mcp:artifact:read", []string{mcpoauth.ScopeMessaging}, true)
	assert.Error(t, err)
}

func TestArtifactReadScope_RefreshRecognitionAndNoWidening(t *testing.T) {
	// Pre-change grant holding only mcp:messaging stays un-widened on refresh.
	scopes, err := mcpoauth.ResolveRefreshScopes("", []string{mcpoauth.ScopeMessaging})
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, scopes)

	_, err = mcpoauth.ResolveRefreshScopes("mcp:artifact:read", []string{mcpoauth.ScopeMessaging})
	assert.Error(t, err)

	// Multi-scope grant preserves verbatim on empty refresh and supports down-scoping.
	both := []string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead}
	scopes, err = mcpoauth.ResolveRefreshScopes("", both)
	require.NoError(t, err)
	assert.Equal(t, both, scopes)

	scopes, err = mcpoauth.ResolveRefreshScopes("mcp:messaging", both)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, scopes)

	scopes, err = mcpoauth.ResolveRefreshScopes("mcp:messaging:read mcp:artifact:read", both)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeArtifactRead}, scopes)

	scopes, err = mcpoauth.ResolveRefreshScopes("mcp:artifact:read", both)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeArtifactRead}, scopes)

	// Artifact-only grant cannot up-scope to messaging.
	_, err = mcpoauth.ResolveRefreshScopes("mcp:messaging:read", []string{mcpoauth.ScopeArtifactRead})
	assert.Error(t, err)
	_, err = mcpoauth.ResolveRefreshScopes("mcp:messaging", []string{mcpoauth.ScopeArtifactRead})
	assert.Error(t, err)
}

func TestArtifactReadScope_MetadataAndPendingConsentRecheck(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))

	now := time.Now().UTC().Truncate(time.Microsecond)
	deps := &fakeDeps{
		st: cs,
		exps: map[string]bool{
			experiments.MCPServer:     true,
			experiments.MCPOAuth:      true,
			experiments.ArtifactsApps: false,
		},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     "app-client",
			ClientName:   "App Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		}},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "alice@example.com", "Alice", store.UserRoleMember, "session"),
		canAccessProj: true,
		now:           now,
	}
	svc := mcpoauth.New(deps)

	// 1. Discovery omits mcp:artifact:read when hub.artifacts_apps is disabled.
	assertDiscoveryScopes := func(want []string) {
		t.Helper()
		prmRec := httptest.NewRecorder()
		svc.HandleProtectedResourceMetadata(prmRec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))
		require.Equal(t, http.StatusOK, prmRec.Code)
		var prm oauthex.ProtectedResourceMetadata
		require.NoError(t, json.Unmarshal(prmRec.Body.Bytes(), &prm))
		assert.Equal(t, want, prm.ScopesSupported)

		asRec := httptest.NewRecorder()
		svc.HandleAuthorizationServerMetadata(asRec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
		require.Equal(t, http.StatusOK, asRec.Code)
		var asMeta oauthex.AuthServerMeta
		require.NoError(t, json.Unmarshal(asRec.Body.Bytes(), &asMeta))
		assert.Equal(t, want, asMeta.ScopesSupported)
	}

	assertDiscoveryScopes([]string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeMessaging})

	// 2. Enable hub.artifacts_apps -> both discovery documents advertise mcp:artifact:read and mcp:artifact:invoke.
	deps.exps[experiments.ArtifactsApps] = true
	assertDiscoveryScopes([]string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke})

	// 3. Start omitted-scope authorization while apps are enabled -> pending request includes mcp:artifact:read.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {"app-client"},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"state":                 {"s1"},
	}
	authRec := httptest.NewRecorder()
	svc.HandleAuthorize(authRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, http.StatusFound, authRec.Code)
	loc := authRec.Header().Get("Location")
	require.True(t, strings.HasPrefix(loc, "/oauth/consent/"))
	reqID := strings.TrimPrefix(loc, "/oauth/consent/")

	// Flip hub.artifacts_apps OFF before consent approval -> approval must be refused with invalid_scope.
	deps.exps[experiments.ArtifactsApps] = false
	approveReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
	approveReq.Header.Set("Content-Type", "application/json")
	approveRec := httptest.NewRecorder()
	svc.HandleConsent(approveRec, approveReq, reqID)
	assert.Equal(t, http.StatusBadRequest, approveRec.Code)
	var errBody map[string]string
	require.NoError(t, json.Unmarshal(approveRec.Body.Bytes(), &errBody))
	assert.Equal(t, "invalid_scope", errBody["error"])

	grants, err := cs.ListMCPOAuthGrantsByUser(ctx, userID)
	require.NoError(t, err)
	assert.Empty(t, grants, "pending grant must not be issued after hub.artifacts_apps is disabled")
}

func TestArtifactReadScope_DCRAndCIMDRegisteredScopeCeiling(t *testing.T) {
	svc, deps, _ := newDCRTestHarness(t)
	deps.exps[experiments.ArtifactsApps] = false

	// DCR rejects mcp:artifact:read while hub.artifacts_apps is disabled.
	payload, _ := json.Marshal(map[string]any{
		"client_name":   "Apps Disabled Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
		"scope":         "mcp:artifact:read",
	})
	rec := postDCR(svc, "203.0.113.10", "application/json", payload)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Enable hub.artifacts_apps.
	deps.exps[experiments.ArtifactsApps] = true

	// DCR rejects plural alias.
	pluralPayload, _ := json.Marshal(map[string]any{
		"client_name":   "Plural Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
		"scope":         "mcp:artifacts:read",
	})
	rec = postDCR(svc, "203.0.113.10", "application/json", pluralPayload)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// DCR with explicit scope ceiling "mcp:messaging" stores and enforces ceiling.
	narrowPayload, _ := json.Marshal(map[string]any{
		"client_name":   "Narrow DCR Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
		"scope":         "mcp:messaging",
	})
	rec = postDCR(svc, "203.0.113.11", "application/json", narrowPayload)
	require.Equal(t, http.StatusCreated, rec.Code)
	var dcrResp oauthex.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &dcrResp))
	assert.Equal(t, "mcp:messaging", dcrResp.Scope)

	resolved, ok := svc.ResolveClient(context.Background(), dcrResp.ClientID)
	require.True(t, ok)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, resolved.AllowedScopes)

	// Authorize with explicit mcp:artifact:read against narrow DCR client -> redirect invalid_scope.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {dcrResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {"mcp:artifact:read"},
		"state":                 {"s-narrow"},
	}
	authRec := httptest.NewRecorder()
	svc.HandleAuthorize(authRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, http.StatusFound, authRec.Code)
	redir, err := url.Parse(authRec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "invalid_scope", redir.Query().Get("error"))

	// CIMD with explicit scope ceiling.
	cimdURL := "https://client.example.com/oauth/client.json"
	cimdDoc := `{"client_id":"` + cimdURL + `","client_name":"CIMD Narrow","redirect_uris":["https://client.example.com/cb"],"token_endpoint_auth_method":"none","scope":"mcp:messaging"}`
	rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(cimdDoc)),
		}, nil
	})))
	cimdSvc := mcpoauth.NewWithRuntime(deps, rt)
	cimdResolved, ok := cimdSvc.ResolveClient(context.Background(), cimdURL)
	require.True(t, ok)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, cimdResolved.AllowedScopes)

	// DCR with foreign OIDC scope + recognized Scion scope -> 201 narrowed to [mcp:messaging].
	foreignPayload, _ := json.Marshal(map[string]any{
		"client_name":   "OIDC Plus MCP Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
		"scope":         "openid profile mcp:messaging",
	})
	rec = postDCR(svc, "203.0.113.12", "application/json", foreignPayload)
	require.Equal(t, http.StatusCreated, rec.Code)
	var foreignResp oauthex.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &foreignResp))
	assert.Equal(t, "mcp:messaging", foreignResp.Scope)
	foreignResolved, ok := svc.ResolveClient(context.Background(), foreignResp.ClientID)
	require.True(t, ok)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, foreignResolved.AllowedScopes)
	assert.True(t, foreignResolved.ScopeRestricted)

	// Apps-disabled + DCR scope "mcp:messaging mcp:artifact:read" -> 201 narrowed to [mcp:messaging],
	// and authorize requesting mcp:artifact:read redirects invalid_scope.
	deps.exps[experiments.ArtifactsApps] = false
	mixedOffPayload, _ := json.Marshal(map[string]any{
		"client_name":   "Cached Discovery Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
		"scope":         "mcp:messaging mcp:artifact:read",
	})
	rec = postDCR(svc, "203.0.113.13", "application/json", mixedOffPayload)
	require.Equal(t, http.StatusCreated, rec.Code)
	var mixedOffResp oauthex.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &mixedOffResp))
	assert.Equal(t, "mcp:messaging", mixedOffResp.Scope)
	mixedOffQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {mixedOffResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {"mcp:artifact:read"},
		"state":                 {"s-mixed-off"},
	}
	mixedAuthRec := httptest.NewRecorder()
	svc.HandleAuthorize(mixedAuthRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+mixedOffQ.Encode(), nil))
	require.Equal(t, http.StatusFound, mixedAuthRec.Code)
	mixedRedir, err := url.Parse(mixedAuthRec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "invalid_scope", mixedRedir.Query().Get("error"))

	// CIMD doc with only foreign scope "openid" still resolves without failing client lookup,
	// and authorize (both omitted scope and explicit scope) redirects invalid_scope rather than widening to default.
	deps.exps[experiments.ArtifactsApps] = true
	foreignCIMDURL := "https://foreign.example.com/oauth/client.json"
	foreignCIMDDoc := `{"client_id":"` + foreignCIMDURL + `","client_name":"Foreign CIMD","redirect_uris":["https://foreign.example.com/cb"],"token_endpoint_auth_method":"none","scope":"openid"}`
	foreignCIMDRT := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(foreignCIMDDoc)),
		}, nil
	})))
	foreignCIMDSvc := mcpoauth.NewWithRuntime(deps, foreignCIMDRT)
	foreignCIMDResolved, ok := foreignCIMDSvc.ResolveClient(context.Background(), foreignCIMDURL)
	require.True(t, ok)
	assert.True(t, foreignCIMDResolved.ScopeRestricted)
	assert.Empty(t, foreignCIMDResolved.AllowedScopes)

	for _, tc := range []struct {
		name  string
		scope string
	}{
		{name: "omitted", scope: ""},
		{name: "explicit_messaging", scope: "mcp:messaging"},
	} {
		t.Run("cimd_empty_intersection/"+tc.name, func(t *testing.T) {
			cq := url.Values{
				"response_type":         {"code"},
				"client_id":             {foreignCIMDURL},
				"redirect_uri":          {"https://foreign.example.com/cb"},
				"code_challenge":        {pkceS256(verifier)},
				"code_challenge_method": {"S256"},
				"resource":              {"https://mcp.example.com/mcp"},
				"state":                 {"s-cimd-empty"},
			}
			if tc.scope != "" {
				cq.Set("scope", tc.scope)
			}
			crec := httptest.NewRecorder()
			foreignCIMDSvc.HandleAuthorize(crec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+cq.Encode(), nil))
			require.Equal(t, http.StatusFound, crec.Code)
			credir, err := url.Parse(crec.Header().Get("Location"))
			require.NoError(t, err)
			assert.Equal(t, "invalid_scope", credir.Query().Get("error"))
		})
	}
}

func TestAuthorize_BlankExplicitScopeRejectedAndAuditEventsIncludeScopes(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))

	now := time.Now().UTC().Truncate(time.Microsecond)
	deps := &fakeDeps{
		st: cs,
		exps: map[string]bool{
			experiments.MCPServer:     true,
			experiments.MCPOAuth:      true,
			experiments.ArtifactsApps: true,
		},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		staticClients: []config.MCPOAuthStaticClientConfig{{
			ClientID:     "audit-client",
			ClientName:   "Audit Client",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		}},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "alice@example.com", "Alice", store.UserRoleMember, "session"),
		canAccessProj: true,
		now:           now,
	}
	svc := mcpoauth.New(deps)

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := pkceS256(verifier)

	// Explicit blank or whitespace-only ?scope= / ?scope=%20 must redirect invalid_scope
	// rather than falling back to the omitted-scope default.
	for _, rawQueryScope := range []string{"", "%20", "%20%09"} {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {"audit-client"},
			"redirect_uri":          {"http://127.0.0.1:44444/callback"},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
			"resource":              {"https://mcp.example.com/mcp"},
			"state":                 {"s-blank"},
		}
		rec := httptest.NewRecorder()
		svc.HandleAuthorize(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode()+"&scope="+rawQueryScope, nil))
		require.Equal(t, http.StatusFound, rec.Code)
		redir, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, "invalid_scope", redir.Query().Get("error"), "explicit blank scope %q must return invalid_scope", rawQueryScope)
	}

	// Omitted scope succeeds and consent_approved, token_issued, and token_refreshed audit events include canonical scopes.
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {"audit-client"},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"state":                 {"s-audit"},
	}
	authRec := httptest.NewRecorder()
	svc.HandleAuthorize(authRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, http.StatusFound, authRec.Code)
	reqID := strings.TrimPrefix(authRec.Header().Get("Location"), "/oauth/consent/")

	approveReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub"}`))
	approveReq.Header.Set("Content-Type", "application/json")
	approveRec := httptest.NewRecorder()
	svc.HandleConsent(approveRec, approveReq, reqID)
	require.Equal(t, http.StatusOK, approveRec.Code)
	var consentResp mcpoauth.ConsentDecisionResponse
	require.NoError(t, json.Unmarshal(approveRec.Body.Bytes(), &consentResp))
	redir, err := url.Parse(consentResp.RedirectURL)
	require.NoError(t, err)
	code := redir.Query().Get("code")
	require.NotEmpty(t, code)

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {"audit-client"},
		"redirect_uri":  {"http://127.0.0.1:44444/callback"},
		"code_verifier": {verifier},
		"resource":      {"https://mcp.example.com/mcp"},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	svc.HandleToken(tokRec, tokReq)
	require.Equal(t, http.StatusOK, tokRec.Code)
	var tokResp mcpoauth.TokenResponse
	require.NoError(t, json.Unmarshal(tokRec.Body.Bytes(), &tokResp))

	refreshForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {"audit-client"},
		"scope":         {"mcp:messaging:read"},
	}
	refreshReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refreshForm.Encode()))
	refreshReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refreshRec := httptest.NewRecorder()
	svc.HandleToken(refreshRec, refreshReq)
	require.Equal(t, http.StatusOK, refreshRec.Code)

	findAudit := func(eventType string) map[string]any {
		t.Helper()
		for _, rec := range deps.auditRecords {
			if rec.EventType == eventType {
				return rec.Details
			}
		}
		t.Fatalf("audit event %q not found", eventType)
		return nil
	}

	expectedDefault := []string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead}
	assert.Equal(t, expectedDefault, findAudit("mcp_oauth.consent_approved")["scopes"])
	assert.Equal(t, expectedDefault, findAudit("mcp_oauth.token_issued")["scopes"])
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead}, findAudit("mcp_oauth.token_refreshed")["scopes"])
}
