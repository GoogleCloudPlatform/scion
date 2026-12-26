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

func TestArtifactInvokeScope_PairingCeilingAndNormalization(t *testing.T) {
	// Advertisement is gated on hub.artifacts_apps.
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeMessaging}, mcpoauth.SupportedScopesFor(false))
	assert.Equal(t, []string{
		mcpoauth.ScopeMessagingRead,
		mcpoauth.ScopeMessaging,
		mcpoauth.ScopeArtifactRead,
		mcpoauth.ScopeArtifactInvoke,
	}, mcpoauth.SupportedScopesFor(true))

	// Omitted scope NEVER adds mcp:artifact:invoke.
	scopes, err := mcpoauth.ValidateAndNormalizeScopesFor("", nil, true)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead}, scopes)

	// mcp:artifact:invoke alone is always rejected (pairing required).
	_, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:artifact:invoke", nil, true)
	assert.Error(t, err)
	_, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:messaging mcp:artifact:invoke", nil, true)
	assert.Error(t, err)
	_, ok := mcpoauth.CeilingForScopes([]string{mcpoauth.ScopeArtifactInvoke})
	assert.False(t, ok, "CeilingForScopes must reject unpaired mcp:artifact:invoke")

	// Paired mcp:artifact:read mcp:artifact:invoke works when Apps enabled, rejected when disabled.
	scopes, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:artifact:invoke mcp:artifact:read", nil, true)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke}, scopes)

	_, err = mcpoauth.ValidateAndNormalizeScopesFor("mcp:artifact:read mcp:artifact:invoke", nil, false)
	assert.Error(t, err)

	// Ceiling for the pair contains ONLY artifact.read + artifact.app.invoke — zero general messaging or publish/respond rights.
	pairCeiling, ok := mcpoauth.CeilingForScopes([]string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke})
	require.True(t, ok)
	assert.Equal(t, permissions.CeilingVersionV1, pairCeiling.Version)
	assert.ElementsMatch(t, []string{"artifact.read", "artifact.app.invoke"}, pairCeiling.PermissionIDs)
	assert.True(t, pairCeiling.Allows("artifact.read"))
	assert.True(t, pairCeiling.Allows("artifact.app.invoke"))
	assert.False(t, pairCeiling.Allows("agent.message"))
	assert.False(t, pairCeiling.Allows("inbox.write"))
	assert.False(t, pairCeiling.Allows("inbox.read"))
	assert.False(t, pairCeiling.Allows("artifact.create"))
	assert.False(t, pairCeiling.Allows("artifact.manage"))
	assert.False(t, pairCeiling.Allows("artifact.app.publish"))
	assert.False(t, pairCeiling.Allows("artifact.app.respond"))

	// Restricted client ceiling without mcp:artifact:invoke rejects the pair.
	_, err = mcpoauth.ValidateAndNormalizeScopesFor(
		"mcp:artifact:read mcp:artifact:invoke",
		[]string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead},
		true,
	)
	assert.Error(t, err)

	// Restricted client allowing the pair accepts it.
	scopes, err = mcpoauth.ValidateAndNormalizeScopesFor(
		"mcp:artifact:read mcp:artifact:invoke",
		[]string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke},
		true,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke}, scopes)
}

func TestArtifactInvokeScope_RefreshPairingAndDownscope(t *testing.T) {
	pair := []string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke}
	all := []string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke}

	// Empty refresh preserves pair verbatim.
	scopes, err := mcpoauth.ResolveRefreshScopes("", pair)
	require.NoError(t, err)
	assert.Equal(t, pair, scopes)

	// Downscope to preview-only mcp:artifact:read is allowed.
	scopes, err = mcpoauth.ResolveRefreshScopes("mcp:artifact:read", pair)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeArtifactRead}, scopes)

	// Downscope to messaging-only from multi-scope grant is allowed.
	scopes, err = mcpoauth.ResolveRefreshScopes("mcp:messaging:read", all)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead}, scopes)

	// Downscope dropping read while keeping invoke is rejected.
	_, err = mcpoauth.ResolveRefreshScopes("mcp:artifact:invoke", pair)
	assert.Error(t, err)
	_, err = mcpoauth.ResolveRefreshScopes("mcp:messaging mcp:artifact:invoke", all)
	assert.Error(t, err)

	// Up-scope from read-only or messaging-only grant to invoke is rejected.
	_, err = mcpoauth.ResolveRefreshScopes("mcp:artifact:read mcp:artifact:invoke", []string{mcpoauth.ScopeArtifactRead})
	assert.Error(t, err)
	_, err = mcpoauth.ResolveRefreshScopes("mcp:artifact:read mcp:artifact:invoke", []string{mcpoauth.ScopeMessaging})
	assert.Error(t, err)
	_, err = mcpoauth.ResolveRefreshScopes("mcp:artifact:read mcp:artifact:invoke", []string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead})
	assert.Error(t, err)
}

func TestArtifactInvokeScope_DCRAndCIMDPairing(t *testing.T) {
	svc, deps, _ := newDCRTestHarness(t)
	deps.exps[experiments.ArtifactsApps] = true
	deps.activeSession = true

	// DCR with invoke alone -> 400 invalid_client_metadata (no usable Scion scope).
	invokeOnlyPayload, _ := json.Marshal(map[string]any{
		"client_name":   "Invoke Only Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
		"scope":         "mcp:artifact:invoke",
	})
	rec := postDCR(svc, "203.0.113.20", "application/json", invokeOnlyPayload)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// DCR with messaging + unpaired invoke -> narrowed to [mcp:messaging] only.
	unpairedPayload, _ := json.Marshal(map[string]any{
		"client_name":   "Unpaired Invoke Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
		"scope":         "mcp:messaging mcp:artifact:invoke",
	})
	rec = postDCR(svc, "203.0.113.21", "application/json", unpairedPayload)
	require.Equal(t, http.StatusCreated, rec.Code)
	var unpairedResp oauthex.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &unpairedResp))
	assert.Equal(t, "mcp:messaging", unpairedResp.Scope)

	// DCR with paired read + invoke -> 201 retaining both as client upper bound.
	pairedPayload, _ := json.Marshal(map[string]any{
		"client_name":   "Paired App Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
		"scope":         "mcp:artifact:read mcp:artifact:invoke",
	})
	rec = postDCR(svc, "203.0.113.22", "application/json", pairedPayload)
	require.Equal(t, http.StatusCreated, rec.Code)
	var pairedResp oauthex.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pairedResp))
	assert.Equal(t, "mcp:artifact:read mcp:artifact:invoke", pairedResp.Scope)

	// Authorize with DCR client requesting mcp:artifact:read mcp:artifact:invoke -> reaches consent.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	dcrAuthQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {pairedResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {"mcp:artifact:read mcp:artifact:invoke"},
		"state":                 {"s-dcr-invoke"},
	}
	dcrAuthRec := httptest.NewRecorder()
	svc.HandleAuthorize(dcrAuthRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+dcrAuthQ.Encode(), nil))
	require.Equal(t, http.StatusFound, dcrAuthRec.Code)
	assert.True(t, strings.HasPrefix(dcrAuthRec.Header().Get("Location"), "/oauth/consent/"), "expected consent redirect, got %q", dcrAuthRec.Header().Get("Location"))

	// DCR with omitted scope -> unrestricted ceiling; authorize with all 4 scopes reaches consent.
	omittedPayload, _ := json.Marshal(map[string]any{
		"client_name":   "Omitted Scope DCR Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
	})
	rec = postDCR(svc, "203.0.113.23", "application/json", omittedPayload)
	require.Equal(t, http.StatusCreated, rec.Code)
	var omittedResp oauthex.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &omittedResp))
	assert.Equal(t, "", omittedResp.Scope)

	dcrAllQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {omittedResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {"mcp:messaging:read mcp:messaging mcp:artifact:read mcp:artifact:invoke"},
		"state":                 {"s-dcr-all"},
	}
	dcrAllRec := httptest.NewRecorder()
	svc.HandleAuthorize(dcrAllRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+dcrAllQ.Encode(), nil))
	require.Equal(t, http.StatusFound, dcrAllRec.Code)
	assert.True(t, strings.HasPrefix(dcrAllRec.Header().Get("Location"), "/oauth/consent/"), "expected consent redirect, got %q", dcrAllRec.Header().Get("Location"))

	// CIMD with invoke alone -> empty intersection, restricted=true.
	cimdURL := "https://invoke-only.example.com/oauth/client.json"
	cimdDoc := `{"client_id":"` + cimdURL + `","client_name":"CIMD Invoke Only","redirect_uris":["https://invoke-only.example.com/cb"],"token_endpoint_auth_method":"none","scope":"mcp:artifact:invoke"}`
	rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(cimdDoc)),
		}, nil
	})))
	cimdSvc := mcpoauth.NewWithRuntime(deps, rt)
	resolved, ok := cimdSvc.ResolveClient(context.Background(), cimdURL)
	require.True(t, ok)
	assert.True(t, resolved.ScopeRestricted)
	assert.Empty(t, resolved.AllowedScopes)

	// CIMD with paired read + invoke -> retains both as client ceiling.
	cimdPairedURL := "https://paired.example.com/oauth/client.json"
	cimdPairedDoc := `{"client_id":"` + cimdPairedURL + `","client_name":"CIMD Paired","redirect_uris":["https://paired.example.com/cb"],"token_endpoint_auth_method":"none","scope":"mcp:artifact:read mcp:artifact:invoke"}`
	rt2 := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(cimdPairedDoc)),
		}, nil
	})))
	cimdPairedSvc := mcpoauth.NewWithRuntime(deps, rt2)
	resolvedPaired, ok := cimdPairedSvc.ResolveClient(context.Background(), cimdPairedURL)
	require.True(t, ok)
	assert.Equal(t, []string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke}, resolvedPaired.AllowedScopes)
	assert.True(t, resolvedPaired.ScopeRestricted)
}

func TestArtifactInvokeScope_AppsDisabledExchangeRefreshAndExistingTokens(t *testing.T) {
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
		staticClients: []config.MCPOAuthStaticClientConfig{
			{
				ClientID:      "app-client",
				ClientName:    "App Client",
				RedirectURIs:  []string{"http://127.0.0.1/callback"},
				AllowedScopes: []string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke},
			},
			{
				ClientID:      "narrow-static-client",
				ClientName:    "Narrow Static Client",
				RedirectURIs:  []string{"http://127.0.0.1/callback"},
				AllowedScopes: []string{mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead},
			},
		},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "alice@example.com", "Alice", store.UserRoleMember, "session"),
		canAccessProj: true,
		now:           now,
	}
	svc := mcpoauth.New(deps)

	runAuthorizeAndConsent := func(scopeParam string) (code, verifier string) {
		t.Helper()
		verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {"app-client"},
			"redirect_uri":          {"http://127.0.0.1:44444/callback"},
			"code_challenge":        {pkceS256(verifier)},
			"code_challenge_method": {"S256"},
			"resource":              {"https://mcp.example.com/mcp"},
			"scope":                 {scopeParam},
			"state":                 {"s1"},
		}
		authRec := httptest.NewRecorder()
		svc.HandleAuthorize(authRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
		require.Equal(t, http.StatusFound, authRec.Code)
		reqID := strings.TrimPrefix(authRec.Header().Get("Location"), "/oauth/consent/")

		approveReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub","approve_artifact_invoke":true}`))
		approveReq.Header.Set("Content-Type", "application/json")
		approveRec := httptest.NewRecorder()
		svc.HandleConsent(approveRec, approveReq, reqID)
		require.Equal(t, http.StatusOK, approveRec.Code)
		var resp mcpoauth.ConsentDecisionResponse
		require.NoError(t, json.Unmarshal(approveRec.Body.Bytes(), &resp))
		u, err := url.Parse(resp.RedirectURL)
		require.NoError(t, err)
		return u.Query().Get("code"), verifier
	}

	// 0. Narrow static client whose AllowedScopes omit mcp:artifact:invoke cannot obtain it.
	narrowQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {"narrow-static-client"},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {"mcp:artifact:read mcp:artifact:invoke"},
		"state":                 {"s-narrow"},
	}
	narrowRec := httptest.NewRecorder()
	svc.HandleAuthorize(narrowRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+narrowQ.Encode(), nil))
	require.Equal(t, http.StatusFound, narrowRec.Code)
	narrowRedir, err := url.Parse(narrowRec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "invalid_scope", narrowRedir.Query().Get("error"))

	// 1. Disabling hub.artifacts_apps between consent and code exchange refuses exchange with invalid_scope.
	code1, verifier1 := runAuthorizeAndConsent("mcp:artifact:read mcp:artifact:invoke")
	deps.exps[experiments.ArtifactsApps] = false
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code1},
		"client_id":     {"app-client"},
		"redirect_uri":  {"http://127.0.0.1:44444/callback"},
		"code_verifier": {verifier1},
		"resource":      {"https://mcp.example.com/mcp"},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	svc.HandleToken(tokRec, tokReq)
	assert.Equal(t, http.StatusBadRequest, tokRec.Code)
	var errBody map[string]string
	require.NoError(t, json.Unmarshal(tokRec.Body.Bytes(), &errBody))
	assert.Equal(t, "invalid_scope", errBody["error"])

	// 2. Re-enable Apps, mint a multi-scope token (messaging + artifact read + invoke), then disable Apps.
	deps.exps[experiments.ArtifactsApps] = true
	code2, verifier2 := runAuthorizeAndConsent("mcp:messaging mcp:artifact:read mcp:artifact:invoke")
	tokForm.Set("code", code2)
	tokForm.Set("code_verifier", verifier2)
	tokReq2 := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec2 := httptest.NewRecorder()
	svc.HandleToken(tokRec2, tokReq2)
	require.Equal(t, http.StatusOK, tokRec2.Code)
	var tokResp mcpoauth.TokenResponse
	require.NoError(t, json.Unmarshal(tokRec2.Body.Bytes(), &tokResp))
	assert.Equal(t, "mcp:messaging mcp:artifact:read mcp:artifact:invoke", tokResp.Scope)

	// Disable Apps: existing token retains messaging ceiling but loses artifact.read & artifact.app.invoke.
	deps.exps[experiments.ArtifactsApps] = false
	ident, err := svc.ValidateAccessToken(ctx, tokResp.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, []string{mcpoauth.ScopeMessaging}, ident.ScopedScopes())
	assert.True(t, ident.Ceiling().Allows("agent.message"))
	assert.False(t, ident.Ceiling().Allows("artifact.read"))
	assert.False(t, ident.Ceiling().Allows("artifact.app.invoke"))

	// Refresh omitting scope (which would carry Apps scopes) is rejected with invalid_scope while Apps is off.
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {"app-client"},
	}
	refReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec := httptest.NewRecorder()
	svc.HandleToken(refRec, refReq)
	assert.Equal(t, http.StatusBadRequest, refRec.Code)
	errBody = nil
	require.NoError(t, json.Unmarshal(refRec.Body.Bytes(), &errBody))
	assert.Equal(t, "invalid_scope", errBody["error"])

	// Explicit downscope refresh to valid remaining scope (mcp:messaging) succeeds while Apps is off.
	refForm.Set("scope", "mcp:messaging")
	refReq2 := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	refReq2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec2 := httptest.NewRecorder()
	svc.HandleToken(refRec2, refReq2)
	require.Equal(t, http.StatusOK, refRec2.Code)
	var refResp mcpoauth.TokenResponse
	require.NoError(t, json.Unmarshal(refRec2.Body.Bytes(), &refResp))
	assert.Equal(t, "mcp:messaging", refResp.Scope)
}

func TestValidateAccessTokenForDeferred(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	userID := uuid.NewString()
	projectID := uuid.NewString()
	otherProjectID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "viewer@example.com",
		DisplayName: "Viewer",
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
			ClientID:      "static-app-client",
			ClientName:    "Static App Client",
			RedirectURIs:  []string{"http://127.0.0.1/callback"},
			AllowedScopes: []string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke},
		}},
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "viewer@example.com", "Viewer", store.UserRoleMember, "session"),
		canAccessProj: true,
		now:           now,
	}
	svc := mcpoauth.New(deps)

	// Run full authorize -> consent -> token exchange.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {"static-app-client"},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {"mcp:artifact:read mcp:artifact:invoke"},
	}
	authRec := httptest.NewRecorder()
	svc.HandleAuthorize(authRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, http.StatusFound, authRec.Code)
	reqID := strings.TrimPrefix(authRec.Header().Get("Location"), "/oauth/consent/")

	approveBody, _ := json.Marshal(map[string]any{
		"decision":                "approve",
		"boundary_kind":           "project",
		"project_id":              projectID,
		"approve_artifact_invoke": true,
	})
	approveReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, bytes.NewReader(approveBody))
	approveReq.Header.Set("Content-Type", "application/json")
	approveRec := httptest.NewRecorder()
	svc.HandleConsent(approveRec, approveReq, reqID)
	require.Equal(t, http.StatusOK, approveRec.Code)
	var consentResp mcpoauth.ConsentDecisionResponse
	require.NoError(t, json.Unmarshal(approveRec.Body.Bytes(), &consentResp))
	u, err := url.Parse(consentResp.RedirectURL)
	require.NoError(t, err)
	code := u.Query().Get("code")

	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {"static-app-client"},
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

	liveIdent, err := svc.ValidateAccessToken(ctx, tokResp.AccessToken)
	require.NoError(t, err)
	grants, err := cs.ListMCPOAuthGrantsByUser(ctx, userID)
	require.NoError(t, err)
	require.Len(t, grants, 1)

	baseCheck := mcpoauth.DeferredAccessTokenCheck{
		AccessTokenID:       liveIdent.CredentialID(),
		GrantID:             grants[0].ID,
		UserID:              userID,
		ClientID:            "static-app-client",
		Audience:            "https://mcp.example.com/mcp",
		ProjectID:           projectID,
		RequiredScopes:      []string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke},
		RequiredPermissions: []string{"artifact.read", "artifact.app.invoke"},
	}

	// Happy path succeeds and reconstructs scoped OAuth principal.
	deferredIdent, err := svc.ValidateAccessTokenForDeferred(ctx, baseCheck)
	require.NoError(t, err)
	assert.Equal(t, principal.CredentialKindOAuth, deferredIdent.CredentialKind())
	assert.Equal(t, userID, deferredIdent.ID())
	assert.False(t, deferredIdent.Ceiling().Allows("agent.message"))
	assert.True(t, deferredIdent.Ceiling().Allows("artifact.app.invoke"))

	// Mismatched project boundary -> ErrInvalidToken.
	wrongProj := baseCheck
	wrongProj.ProjectID = otherProjectID
	_, err = svc.ValidateAccessTokenForDeferred(ctx, wrongProj)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)

	// Mismatched audience -> ErrInvalidToken.
	wrongAud := baseCheck
	wrongAud.Audience = "https://other.example.com/mcp"
	_, err = svc.ValidateAccessTokenForDeferred(ctx, wrongAud)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)

	// Narrowing static client allowed scopes drops invoke -> ErrInvalidToken.
	deps.staticClients[0].AllowedScopes = []string{mcpoauth.ScopeArtifactRead}
	_, err = svc.ValidateAccessTokenForDeferred(ctx, baseCheck)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)

	// Removing the static client entirely -> ErrInvalidToken.
	savedClients := deps.staticClients
	deps.staticClients = nil
	_, err = svc.ValidateAccessTokenForDeferred(ctx, baseCheck)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)
	deps.staticClients = savedClients
	deps.staticClients[0].AllowedScopes = []string{mcpoauth.ScopeArtifactRead, mcpoauth.ScopeArtifactInvoke}

	// Disabling hub.artifacts_apps -> ErrInvalidToken.
	deps.exps[experiments.ArtifactsApps] = false
	_, err = svc.ValidateAccessTokenForDeferred(ctx, baseCheck)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)
	deps.exps[experiments.ArtifactsApps] = true

	// Refreshing issues a NEW access token, but revoking the ORIGINAL access token still fails deferred check.
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {"static-app-client"},
	}
	refReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec := httptest.NewRecorder()
	svc.HandleToken(refRec, refReq)
	require.Equal(t, http.StatusOK, refRec.Code)

	require.NoError(t, cs.RevokeMCPOAuthAccessToken(ctx, baseCheck.AccessTokenID))
	_, err = svc.ValidateAccessTokenForDeferred(ctx, baseCheck)
	assert.ErrorIs(t, err, mcpoauth.ErrInvalidToken)
}

func TestDynamicArtifactInvokeConsent_CheckedUncheckedAndOldClient(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	userID := uuid.NewString()
	require.NoError(t, cs.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "consent-tester@example.com",
		DisplayName: "Consent Tester",
		Role:        store.UserRoleMember,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}))

	now := time.Now().UTC().Truncate(time.Microsecond)
	const cimdAllScopesURL = "https://apps-host.example.com/oauth/client.json"
	cimdAllDoc := `{"client_id":"` + cimdAllScopesURL + `","client_name":"CIMD All Scopes","redirect_uris":["http://127.0.0.1/callback"],"token_endpoint_auth_method":"none","scope":"mcp:messaging:read mcp:messaging mcp:artifact:read mcp:artifact:invoke"}`

	deps := &fakeDeps{
		st: cs,
		exps: map[string]bool{
			experiments.MCPServer:     true,
			experiments.MCPOAuth:      true,
			experiments.ArtifactsApps: true,
		},
		mcpPublicURL:  "https://mcp.example.com/mcp",
		mcpPath:       "/mcp",
		webPublicURL:  "https://hub.example.com",
		activeSession: true,
		caller:        principal.NewAuthenticatedUser(userID, "consent-tester@example.com", "Consent Tester", store.UserRoleMember, "session"),
		canAccessProj: true,
		now:           now,
	}
	rt := mcpoauth.NewRuntime(mcpoauth.WithCIMDTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(cimdAllDoc)),
		}, nil
	})))
	svc := mcpoauth.NewWithRuntime(deps, rt)

	registerDCR := func(ip, name, scope string) oauthex.ClientRegistrationResponse {
		t.Helper()
		payload := map[string]any{
			"client_name":   name,
			"redirect_uris": []string{"http://127.0.0.1/callback"},
		}
		if scope != "" {
			payload["scope"] = scope
		}
		raw, _ := json.Marshal(payload)
		rec := postDCR(svc, ip, "application/json", raw)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var resp oauthex.ClientRegistrationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	dcrAll := registerDCR("203.0.113.30", "DCR All 4", "mcp:messaging:read mcp:messaging mcp:artifact:read mcp:artifact:invoke")
	assert.Equal(t, "mcp:messaging:read mcp:messaging mcp:artifact:read mcp:artifact:invoke", dcrAll.Scope)

	dcrOmitted := registerDCR("203.0.113.31", "DCR Omitted Scope", "")
	assert.Equal(t, "", dcrOmitted.Scope)

	dcrMsgOnly := registerDCR("203.0.113.32", "DCR Legacy Messaging Only", "mcp:messaging")
	assert.Equal(t, "mcp:messaging", dcrMsgOnly.Scope)

	runFlow := func(clientID, requestedScope string, approveInvoke *bool) mcpoauth.TokenResponse {
		t.Helper()
		verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {clientID},
			"redirect_uri":          {"http://127.0.0.1:44444/callback"},
			"code_challenge":        {pkceS256(verifier)},
			"code_challenge_method": {"S256"},
			"resource":              {"https://mcp.example.com/mcp"},
			"state":                 {"st-1"},
		}
		if requestedScope != "" {
			q.Set("scope", requestedScope)
		}
		authRec := httptest.NewRecorder()
		svc.HandleAuthorize(authRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
		require.Equal(t, http.StatusFound, authRec.Code)
		loc := authRec.Header().Get("Location")
		require.True(t, strings.HasPrefix(loc, "/oauth/consent/"), "expected consent redirect, got %q", loc)
		reqID := strings.TrimPrefix(loc, "/oauth/consent/")

		bodyMap := map[string]any{
			"decision":      "approve",
			"boundary_kind": "hub",
		}
		if approveInvoke != nil {
			bodyMap["approve_artifact_invoke"] = *approveInvoke
		}
		bodyBytes, _ := json.Marshal(bodyMap)
		approveReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, bytes.NewReader(bodyBytes))
		approveReq.Header.Set("Content-Type", "application/json")
		approveRec := httptest.NewRecorder()
		svc.HandleConsent(approveRec, approveReq, reqID)
		require.Equal(t, http.StatusOK, approveRec.Code, approveRec.Body.String())

		var consentResp mcpoauth.ConsentDecisionResponse
		require.NoError(t, json.Unmarshal(approveRec.Body.Bytes(), &consentResp))
		u, err := url.Parse(consentResp.RedirectURL)
		require.NoError(t, err)
		code := u.Query().Get("code")
		require.NotEmpty(t, code)

		tokForm := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"client_id":     {clientID},
			"redirect_uri":  {"http://127.0.0.1:44444/callback"},
			"code_verifier": {verifier},
			"resource":      {"https://mcp.example.com/mcp"},
		}
		tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
		tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		tokRec := httptest.NewRecorder()
		svc.HandleToken(tokRec, tokReq)
		require.Equal(t, http.StatusOK, tokRec.Code, tokRec.Body.String())
		var tokResp mcpoauth.TokenResponse
		require.NoError(t, json.Unmarshal(tokRec.Body.Bytes(), &tokResp))
		return tokResp
	}

	const allFour = "mcp:messaging:read mcp:messaging mcp:artifact:read mcp:artifact:invoke"
	const withoutInvoke = "mcp:messaging:read mcp:messaging mcp:artifact:read"
	trueVal, falseVal := true, false

	for _, tc := range []struct {
		name     string
		clientID string
	}{
		{"DCR all 4 scopes", dcrAll.ClientID},
		{"DCR omitted scope", dcrOmitted.ClientID},
		{"CIMD all 4 scopes", cimdAllScopesURL},
	} {
		t.Run(tc.name+"/checked", func(t *testing.T) {
			tok := runFlow(tc.clientID, allFour, &trueVal)
			assert.Equal(t, allFour, tok.Scope)

			ident, err := svc.ValidateAccessToken(ctx, tok.AccessToken)
			require.NoError(t, err)
			assert.True(t, ident.Ceiling().Allows("artifact.read"))
			assert.True(t, ident.Ceiling().Allows("artifact.app.invoke"))

			// Refresh preserves all 4 scopes.
			refForm := url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {tok.RefreshToken},
				"client_id":     {tc.clientID},
			}
			refReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
			refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			refRec := httptest.NewRecorder()
			svc.HandleToken(refRec, refReq)
			require.Equal(t, http.StatusOK, refRec.Code, refRec.Body.String())
			var refResp mcpoauth.TokenResponse
			require.NoError(t, json.Unmarshal(refRec.Body.Bytes(), &refResp))
			assert.Equal(t, allFour, refResp.Scope)
		})

		t.Run(tc.name+"/unchecked", func(t *testing.T) {
			tok := runFlow(tc.clientID, allFour, &falseVal)
			assert.Equal(t, withoutInvoke, tok.Scope)

			ident, err := svc.ValidateAccessToken(ctx, tok.AccessToken)
			require.NoError(t, err)
			assert.True(t, ident.Ceiling().Allows("artifact.read"))
			assert.False(t, ident.Ceiling().Allows("artifact.app.invoke"))

			// Refresh omitting scope stays at 3 scopes (never re-adds invoke).
			refForm := url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {tok.RefreshToken},
				"client_id":     {tc.clientID},
			}
			refReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
			refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			refRec := httptest.NewRecorder()
			svc.HandleToken(refRec, refReq)
			require.Equal(t, http.StatusOK, refRec.Code, refRec.Body.String())
			var refResp mcpoauth.TokenResponse
			require.NoError(t, json.Unmarshal(refRec.Body.Bytes(), &refResp))
			assert.Equal(t, withoutInvoke, refResp.Scope)

			// Refresh attempting to re-add mcp:artifact:invoke is rejected (frozen ceiling).
			upForm := url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {refResp.RefreshToken},
				"client_id":     {tc.clientID},
				"scope":         {allFour},
			}
			upReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(upForm.Encode()))
			upReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			upRec := httptest.NewRecorder()
			svc.HandleToken(upRec, upReq)
			assert.Equal(t, http.StatusBadRequest, upRec.Code)
			var errBody map[string]string
			require.NoError(t, json.Unmarshal(upRec.Body.Bytes(), &errBody))
			assert.Equal(t, "invalid_scope", errBody["error"])
		})

		t.Run(tc.name+"/old_client_omits_choice", func(t *testing.T) {
			tok := runFlow(tc.clientID, allFour, nil)
			assert.Equal(t, withoutInvoke, tok.Scope, "missing approve_artifact_invoke must grant no invoke")
		})
	}

	// Attempt to add unrequested mcp:artifact:invoke at consent is rejected.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {dcrOmitted.ClientID},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {"mcp:messaging mcp:artifact:read"},
	}
	authRec := httptest.NewRecorder()
	svc.HandleAuthorize(authRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	require.Equal(t, http.StatusFound, authRec.Code)
	reqID := strings.TrimPrefix(authRec.Header().Get("Location"), "/oauth/consent/")

	addReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub","approve_artifact_invoke":true}`))
	addReq.Header.Set("Content-Type", "application/json")
	addRec := httptest.NewRecorder()
	svc.HandleConsent(addRec, addReq, reqID)
	assert.Equal(t, http.StatusBadRequest, addRec.Code)
	var addErr map[string]string
	require.NoError(t, json.Unmarshal(addRec.Body.Bytes(), &addErr))
	assert.Equal(t, "invalid_scope", addErr["error"])

	// Unknown fields (e.g. forged "scopes") in consent POST are rejected.
	forgedReq := httptest.NewRequest(http.MethodPost, "/api/v1/oauth/consent/"+reqID, strings.NewReader(`{"decision":"approve","boundary_kind":"hub","scopes":["mcp:artifact:invoke"]}`))
	forgedReq.Header.Set("Content-Type", "application/json")
	forgedRec := httptest.NewRecorder()
	svc.HandleConsent(forgedRec, forgedReq, reqID)
	assert.Equal(t, http.StatusBadRequest, forgedRec.Code)

	// Omitted authorize scope never requests invoke.
	omittedScopeTok := runFlow(dcrOmitted.ClientID, "", nil)
	assert.Equal(t, "mcp:messaging mcp:artifact:read", omittedScopeTok.Scope)

	// Old messaging-only DCR registration keeps working and cannot request invoke.
	msgTok := runFlow(dcrMsgOnly.ClientID, "mcp:messaging", nil)
	assert.Equal(t, "mcp:messaging", msgTok.Scope)
	msgInvokeQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {dcrMsgOnly.ClientID},
		"redirect_uri":          {"http://127.0.0.1:44444/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {"https://mcp.example.com/mcp"},
		"scope":                 {"mcp:messaging mcp:artifact:read mcp:artifact:invoke"},
	}
	msgInvokeRec := httptest.NewRecorder()
	svc.HandleAuthorize(msgInvokeRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+msgInvokeQ.Encode(), nil))
	require.Equal(t, http.StatusFound, msgInvokeRec.Code)
	msgInvokeURL, err := url.Parse(msgInvokeRec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "invalid_scope", msgInvokeURL.Query().Get("error"))
}
