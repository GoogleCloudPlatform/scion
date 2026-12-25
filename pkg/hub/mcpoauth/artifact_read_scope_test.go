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
	assert.Equal(t, []string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead}, mcpoauth.SupportedScopesFor(true))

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

	// 2. Enable hub.artifacts_apps -> both discovery documents advertise mcp:artifact:read.
	deps.exps[experiments.ArtifactsApps] = true
	assertDiscoveryScopes([]string{mcpoauth.ScopeMessagingRead, mcpoauth.ScopeMessaging, mcpoauth.ScopeArtifactRead})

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
}
