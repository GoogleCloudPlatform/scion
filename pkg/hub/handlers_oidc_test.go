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

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testOIDCServer creates a Server with an OIDCKeyManager configured for testing.
// The key manager is set after server creation, so routes are NOT registered
// via the mux. Use this for direct handler tests.
func testOIDCServer(t *testing.T) *Server {
	t.Helper()
	srv, _ := testServer(t)
	installTestOIDCKeyManager(t, srv)
	return srv
}

// TestNewServer_AgentEndpointDoesNotAffectOIDCIssuerDefault proves that the
// agent-endpoint override — used only for the SCION_HUB_ENDPOINT value
// injected into agents — has no effect on the OIDC issuer default, which
// must keep falling back to the Hub's regular endpoint when oidc.issuer_url
// is not set explicitly.
func TestNewServer_AgentEndpointDoesNotAffectOIDCIssuerDefault(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}

	cfg := DefaultServerConfig()
	cfg.DevAuthToken = testDevToken
	cfg.HubEndpoint = testOIDCIssuerURL
	cfg.AgentEndpoint = "http://192.0.2.10:8080"
	cfg.OIDCConfig = config.OIDCProviderConfig{Enabled: true} // IssuerURL left empty on purpose

	srv, err := newTestHubServer(t, cfg, s)
	if err != nil {
		t.Fatalf("New() with OIDC failed: %v", err)
	}

	if srv.oidcIssuerURL != testOIDCIssuerURL {
		t.Errorf("oidcIssuerURL = %q, want it to default to HubEndpoint (%q), not AgentEndpoint", srv.oidcIssuerURL, testOIDCIssuerURL)
	}
}

func TestHandleOIDCDiscovery(t *testing.T) {
	tests := []struct {
		name           string
		method         string
		oidcEnabled    bool
		wantStatus     int
		checkBody      bool
		checkCacheCtrl string
	}{
		{
			name:           "GET returns valid discovery document",
			method:         http.MethodGet,
			oidcEnabled:    true,
			wantStatus:     http.StatusOK,
			checkBody:      true,
			checkCacheCtrl: "public, max-age=3600",
		},
		{
			name:        "POST returns 405",
			method:      http.MethodPost,
			oidcEnabled: true,
			wantStatus:  http.StatusMethodNotAllowed,
		},
		{
			name:        "PUT returns 405",
			method:      http.MethodPut,
			oidcEnabled: true,
			wantStatus:  http.StatusMethodNotAllowed,
		},
		{
			name:        "DELETE returns 405",
			method:      http.MethodDelete,
			oidcEnabled: true,
			wantStatus:  http.StatusMethodNotAllowed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := testOIDCServer(t)

			req := httptest.NewRequest(tc.method, "/.well-known/openid-configuration", nil)
			w := httptest.NewRecorder()

			srv.oidcArea().HandleOIDCDiscovery(w, req)

			assert.Equal(t, tc.wantStatus, w.Code)

			if tc.checkBody {
				assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
				assert.Equal(t, tc.checkCacheCtrl, w.Header().Get("Cache-Control"))

				var doc oidcDiscoveryDocument
				err := json.Unmarshal(w.Body.Bytes(), &doc)
				require.NoError(t, err, "response should be valid JSON")

				assert.Equal(t, testOIDCIssuerURL, doc.Issuer)
				assert.Equal(t, testOIDCIssuerURL+"/.well-known/jwks.json", doc.JWKSURI)
				assert.Equal(t, []string{"id_token"}, doc.ResponseTypesSupported)
				assert.Equal(t, []string{"public"}, doc.SubjectTypesSupported)
				assert.Equal(t, []string{"RS256"}, doc.IDTokenSigningAlgValuesSupported)
				assert.Equal(t, []string{"openid"}, doc.ScopesSupported)

				// Verify all required claims are present.
				expectedClaims := []string{
					"iss", "sub", "aud", "iat", "exp", "nbf", "jti",
					"project_id", "agent_name", "ancestry", "root_user",
					"run_id", "template", "role", "broker",
					"email", "email_verified", "name", "scion_token_kind",
				}
				assert.Equal(t, expectedClaims, doc.ClaimsSupported)
			}
		})
	}
}

func TestHandleOIDCDiscovery_PublicIngress(t *testing.T) {
	const (
		hubOrigin    = "https://hub.example.com"
		publicOrigin = "https://public.example.com"
	)

	setExperiment := func(t *testing.T, srv *Server, enabled bool) {
		t.Helper()
		var active []experiments.Experiment
		for _, e := range srv.experimentRegistry().All() {
			if e.Name == experiments.HubPublicIngress {
				e.Default = enabled
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, nil)
		require.NoError(t, err)
		srv.experiments = reg
	}

	tests := []struct {
		name               string
		experimentOn       bool
		issuerURL          string
		publicIngressURL   string
		disabledCategories []string
		wantIssuer         string
		wantJWKSURI        string
	}{
		{
			name:             "public ingress unset keeps jwks_uri on issuer",
			experimentOn:     false,
			issuerURL:        hubOrigin,
			publicIngressURL: "",
			wantIssuer:       hubOrigin,
			wantJWKSURI:      hubOrigin + "/.well-known/jwks.json",
		},
		{
			name:             "experiment off keeps jwks_uri on issuer",
			experimentOn:     false,
			issuerURL:        hubOrigin,
			publicIngressURL: publicOrigin,
			wantIssuer:       hubOrigin,
			wantJWKSURI:      hubOrigin + "/.well-known/jwks.json",
		},
		{
			name:             "active public ingress advertises public jwks_uri and keeps issuer",
			experimentOn:     true,
			issuerURL:        hubOrigin,
			publicIngressURL: publicOrigin,
			wantIssuer:       hubOrigin,
			wantJWKSURI:      publicOrigin + "/.well-known/jwks.json",
		},
		{
			name:             "strict RP setup with explicit issuer_url matching public ingress",
			experimentOn:     true,
			issuerURL:        publicOrigin,
			publicIngressURL: publicOrigin,
			wantIssuer:       publicOrigin,
			wantJWKSURI:      publicOrigin + "/.well-known/jwks.json",
		},
		{
			name:               "oidc category disabled falls back to issuer jwks_uri",
			experimentOn:       true,
			issuerURL:          hubOrigin,
			publicIngressURL:   publicOrigin,
			disabledCategories: []string{config.PublicIngressCategoryOIDC},
			wantIssuer:         hubOrigin,
			wantJWKSURI:        hubOrigin + "/.well-known/jwks.json",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := testOIDCServer(t)
			srv.oidcIssuerURL = tc.issuerURL
			srv.config.HubEndpoints = &HubEndpoints{Operator: hubOrigin, Public: hubOrigin}
			srv.config.PublicIngress = config.PublicIngressConfig{
				URL:                tc.publicIngressURL,
				DisabledCategories: tc.disabledCategories,
			}
			setExperiment(t, srv, tc.experimentOn)

			req := httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil)
			w := httptest.NewRecorder()
			srv.oidcArea().HandleOIDCDiscovery(w, req)

			require.Equal(t, http.StatusOK, w.Code)
			var doc oidcDiscoveryDocument
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &doc))
			assert.Equal(t, tc.wantIssuer, doc.Issuer)
			assert.Equal(t, tc.wantJWKSURI, doc.JWKSURI)
		})
	}
}

func TestHandleJWKS(t *testing.T) {
	tests := []struct {
		name           string
		method         string
		wantStatus     int
		checkBody      bool
		checkCacheCtrl string
	}{
		{
			name:           "GET returns valid JWKS",
			method:         http.MethodGet,
			wantStatus:     http.StatusOK,
			checkBody:      true,
			checkCacheCtrl: "public, max-age=300",
		},
		{
			name:       "POST returns 405",
			method:     http.MethodPost,
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:       "PUT returns 405",
			method:     http.MethodPut,
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:       "DELETE returns 405",
			method:     http.MethodDelete,
			wantStatus: http.StatusMethodNotAllowed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := testOIDCServer(t)

			req := httptest.NewRequest(tc.method, "/.well-known/jwks.json", nil)
			w := httptest.NewRecorder()

			srv.oidcArea().HandleJWKS(w, req)

			assert.Equal(t, tc.wantStatus, w.Code)

			if tc.checkBody {
				assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
				assert.Equal(t, tc.checkCacheCtrl, w.Header().Get("Cache-Control"))

				// Parse the JWKS response.
				var jwks struct {
					Keys []map[string]interface{} `json:"keys"`
				}
				err := json.Unmarshal(w.Body.Bytes(), &jwks)
				require.NoError(t, err, "response should be valid JSON")

				require.NotEmpty(t, jwks.Keys, "JWKS should contain at least one key")

				key := jwks.Keys[0]

				// Verify required JWK fields are present.
				assert.Equal(t, "RSA", key["kty"], "key type should be RSA")
				assert.NotEmpty(t, key["kid"], "kid should be present")
				assert.Equal(t, "sig", key["use"], "use should be sig")
				assert.Equal(t, "RS256", key["alg"], "alg should be RS256")
				assert.NotEmpty(t, key["n"], "RSA modulus (n) should be present")
				assert.NotEmpty(t, key["e"], "RSA exponent (e) should be present")

				// Verify no private key material is exposed.
				privateFields := []string{"d", "p", "q", "dp", "dq", "qi"}
				for _, f := range privateFields {
					assert.Nil(t, key[f], "private key field %q must not be present in JWKS", f)
				}
			}
		})
	}
}

func TestOIDCEndpoints_Unauthenticated(t *testing.T) {
	srv := testOIDCServerWithRoutes(t)

	// These requests do NOT include any auth headers.
	// wantKey must be in the routed JSON body and notKey must not, which pins
	// each route to its own handler (discovery document vs key set).
	tests := []struct {
		name    string
		path    string
		wantKey string
		notKey  string
	}{
		{name: "discovery endpoint", path: "/.well-known/openid-configuration", wantKey: "jwks_uri", notKey: "keys"},
		{name: "JWKS endpoint", path: "/.well-known/jwks.json", wantKey: "keys", notKey: "jwks_uri"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Verify isUnauthenticatedEndpoint returns true.
			assert.True(t, isUnauthenticatedEndpoint(tc.path),
				"%s should be unauthenticated", tc.path)

			// Also verify the handler responds to unauthenticated requests.
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()

			// Route through the server mux to exercise registration.
			srv.mux.ServeHTTP(w, req)

			assert.Equal(t, http.StatusOK, w.Code,
				"%s should return 200 without auth", tc.path)

			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), "%s body: %s", tc.path, w.Body.String())
			assert.Contains(t, body, tc.wantKey, "%s should serve its own document", tc.path)
			assert.NotContains(t, body, tc.notKey, "%s should not serve the other OIDC document", tc.path)
		})
	}
}

func TestOIDCEndpoints_DisabledWhenKeyManagerNil(t *testing.T) {
	// Create a server WITHOUT an OIDCKeyManager — routes should not be registered.
	srv, _ := testServer(t)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	tests := []struct {
		name string
		path string
	}{
		{name: "discovery endpoint disabled", path: "/.well-known/openid-configuration"},
		{name: "JWKS endpoint disabled", path: "/.well-known/jwks.json"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()

			srv.mux.ServeHTTP(w, req)

			// When OIDC is disabled, these paths are not registered and the mux
			// returns 404 (or the catch-all handler's status).
			assert.NotEqual(t, http.StatusOK, w.Code,
				"%s should not return 200 when OIDC is disabled", tc.path)
		})
	}
}

// ---------------------------------------------------------------------------
// Identity Token Endpoint Tests
// ---------------------------------------------------------------------------

// testOIDCIdentityServer creates a Server with OIDC fully configured for
// identity token tests: key manager, rate limiter, token lifetime, and a
// test agent + project in the store.
func testOIDCIdentityServer(t *testing.T) (*Server, store.Store, *AgentTokenClaims) {
	t.Helper()
	srv := testOIDCServer(t)

	// Set up token lifetime and rate limiter.
	srv.oidcTokenLifetime = 15 * time.Minute
	srv.oidcTokenRateLimiter = NewGCPTokenRateLimiter(0.5, 30)

	// Get the underlying store.
	s := srv.store

	// Create a project via the HTTP handler to get proper OwnerID etc.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", map[string]string{
		"name": "test-oidc-project",
	})
	require.Equal(t, http.StatusCreated, rec.Code, "create project: %s", rec.Body.String())
	var project store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

	// Create an agent in the store.
	agentID := uuid.New().String()
	agent := &store.Agent{
		ID:        agentID,
		Slug:      "test-agent",
		Name:      "Test Agent",
		ProjectID: project.ID,
	}
	err := s.CreateAgent(context.Background(), agent)
	require.NoError(t, err)

	// Build agent token claims with identity token scope.
	rootUserID := uuid.New().String()
	parentAgentID := uuid.New().String()
	claims := &AgentTokenClaims{
		Claims: jwt.Claims{
			Subject: agentID,
		},
		ProjectID: project.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate, ScopeIdentityToken},
		Ancestry:  []string{rootUserID, parentAgentID},
	}

	return srv, s, claims
}

// doIdentityTokenRequest is a helper that makes a request to the identity token endpoint.
func doIdentityTokenRequest(t *testing.T, srv *Server, claims *AgentTokenClaims, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		require.NoError(t, err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/identity-token", bytes.NewReader(bodyBytes))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	// Inject agent claims into the context.
	if claims != nil {
		ctx := context.WithValue(req.Context(), agentContextKey{}, claims)
		req = req.WithContext(ctx)
	}

	w := httptest.NewRecorder()
	srv.oidcArea().HandleAgentIdentityToken(w, req)
	return w
}

func TestHandleAgentIdentityToken(t *testing.T) {
	tests := []struct {
		name          string
		claims        func(base *AgentTokenClaims) *AgentTokenClaims
		body          interface{}
		wantStatus    int
		wantErrCode   string
		checkToken    bool
		checkAudience string
	}{
		{
			name: "valid request returns RS256-signed JWT with correct claims",
			claims: func(base *AgentTokenClaims) *AgentTokenClaims {
				return base
			},
			body:          identityTokenRequest{Audience: "https://api.example.com"},
			wantStatus:    http.StatusOK,
			checkToken:    true,
			checkAudience: "https://api.example.com",
		},
		{
			name: "missing scope returns 403",
			claims: func(base *AgentTokenClaims) *AgentTokenClaims {
				c := *base
				c.Scopes = []AgentTokenScope{ScopeAgentStatusUpdate} // no ScopeIdentityToken
				return &c
			},
			body:        identityTokenRequest{Audience: "https://api.example.com"},
			wantStatus:  http.StatusForbidden,
			wantErrCode: ErrCodeForbidden,
		},
		{
			name: "missing audience returns 400",
			claims: func(base *AgentTokenClaims) *AgentTokenClaims {
				return base
			},
			body:        identityTokenRequest{Audience: ""},
			wantStatus:  http.StatusBadRequest,
			wantErrCode: ErrCodeInvalidRequest,
		},
		{
			name: "empty body returns 400",
			claims: func(base *AgentTokenClaims) *AgentTokenClaims {
				return base
			},
			body:        map[string]string{},
			wantStatus:  http.StatusBadRequest,
			wantErrCode: ErrCodeInvalidRequest,
		},
		{
			name:        "no agent context returns 401",
			claims:      func(_ *AgentTokenClaims) *AgentTokenClaims { return nil },
			body:        identityTokenRequest{Audience: "https://api.example.com"},
			wantStatus:  http.StatusUnauthorized,
			wantErrCode: ErrCodeUnauthorized,
		},
		{
			name: "agent not found in store returns 404",
			claims: func(base *AgentTokenClaims) *AgentTokenClaims {
				c := *base
				c.Subject = "nonexistent-agent-uuid"
				return &c
			},
			body:       identityTokenRequest{Audience: "https://api.example.com"},
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, baseClaims := testOIDCIdentityServer(t)

			claims := tc.claims(baseClaims)
			w := doIdentityTokenRequest(t, srv, claims, tc.body)

			assert.Equal(t, tc.wantStatus, w.Code, "body: %s", w.Body.String())

			if tc.wantErrCode != "" {
				var errResp ErrorResponse
				err := json.Unmarshal(w.Body.Bytes(), &errResp)
				require.NoError(t, err)
				assert.Equal(t, tc.wantErrCode, errResp.Error.Code)
			}

			if tc.checkToken {
				var resp identityTokenResponse
				err := json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err, "response should be valid JSON")
				assert.NotEmpty(t, resp.Token, "token should not be empty")
				assert.False(t, resp.ExpiresAt.IsZero(), "expires_at should be set")

				// Parse the token and verify claims.
				parsedToken, err := jwt.ParseSigned(resp.Token, []jose.SignatureAlgorithm{jose.RS256})
				require.NoError(t, err, "token should be parseable as a signed JWT")

				// Verify using the public key from the key manager.
				jwks := srv.oidcKeyManager.JWKS()
				require.NotEmpty(t, jwks.Keys, "JWKS should contain at least one key")

				var tokenClaims OIDCIdentityTokenClaims
				err = parsedToken.Claims(jwks.Keys[0].Key, &tokenClaims)
				require.NoError(t, err, "token should be verifiable with JWKS public key")

				// Verify iss
				assert.Equal(t, testOIDCIssuerURL, tokenClaims.Issuer, "iss should match issuer URL")

				// Verify aud
				assert.Equal(t, jwt.Audience{tc.checkAudience}, tokenClaims.Audience, "aud should match requested audience")

				// Verify sub
				assert.Equal(t, claims.Subject, tokenClaims.Subject, "sub should be the agent UUID")

				// Verify custom claims
				assert.Equal(t, claims.ProjectID, tokenClaims.ProjectID, "project_id should match")
				assert.Equal(t, "test-agent", tokenClaims.AgentName, "agent_name should be the agent slug")
				assert.Equal(t, claims.Ancestry, tokenClaims.Ancestry, "ancestry should match")
				assert.Equal(t, claims.Ancestry[0], tokenClaims.RootUser, "root_user should be ancestry[0]")
				assert.Equal(t, "agent", tokenClaims.TokenKind, "scion_token_kind should be agent")

				// Verify exp = now + token_lifetime (within 5 second tolerance)
				expectedExpiry := time.Now().Add(15 * time.Minute)
				tokenExpiry := tokenClaims.Expiry.Time()
				assert.WithinDuration(t, expectedExpiry, tokenExpiry, 5*time.Second,
					"exp should be approximately now + 15m")

				// Verify jti is non-empty
				assert.NotEmpty(t, tokenClaims.ID, "jti should be set")

				// Verify kid header matches JWKS active key
				headers := parsedToken.Headers
				require.NotEmpty(t, headers)
				assert.Equal(t, jwks.Keys[0].KeyID, headers[0].KeyID,
					"kid header should match JWKS active key")
			}
		})
	}
}

func TestHandleAgentIdentityToken_TokenVerifiableWithJWKS(t *testing.T) {
	srv, _, claims := testOIDCIdentityServer(t)

	w := doIdentityTokenRequest(t, srv, claims, identityTokenRequest{
		Audience: "https://verify.example.com",
	})
	require.Equal(t, http.StatusOK, w.Code)

	var resp identityTokenResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

	// Get JWKS and verify the token is valid.
	jwks := srv.oidcKeyManager.JWKS()
	require.NotEmpty(t, jwks.Keys)

	parsedToken, err := jwt.ParseSigned(resp.Token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)

	var tokenClaims OIDCIdentityTokenClaims
	err = parsedToken.Claims(jwks.Keys[0].Key, &tokenClaims)
	require.NoError(t, err, "token MUST be verifiable with the JWKS public key")

	// Validate standard claims.
	expected := jwt.Expected{
		Issuer:      testOIDCIssuerURL,
		AnyAudience: jwt.Audience{"https://verify.example.com"},
		Time:        time.Now(),
	}
	err = tokenClaims.Validate(expected)
	assert.NoError(t, err, "standard claims should validate successfully")
}

func TestHandleAgentIdentityToken_EmptyAncestry(t *testing.T) {
	srv, _, baseClaims := testOIDCIdentityServer(t)

	// Test with empty ancestry — root_user should be empty.
	claims := *baseClaims
	claims.Ancestry = nil

	w := doIdentityTokenRequest(t, srv, &claims, identityTokenRequest{
		Audience: "https://api.example.com",
	})
	require.Equal(t, http.StatusOK, w.Code)

	var resp identityTokenResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

	jwks := srv.oidcKeyManager.JWKS()
	parsedToken, err := jwt.ParseSigned(resp.Token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)

	var tokenClaims OIDCIdentityTokenClaims
	err = parsedToken.Claims(jwks.Keys[0].Key, &tokenClaims)
	require.NoError(t, err)

	assert.Empty(t, tokenClaims.RootUser, "root_user should be empty when ancestry is nil")
}

func TestHandleAgentIdentityToken_RateLimiting(t *testing.T) {
	srv, _, claims := testOIDCIdentityServer(t)

	// Configure a tight rate limiter: burst of 2 only.
	srv.oidcTokenRateLimiter = NewGCPTokenRateLimiter(0.01, 2) // very low rate, burst 2

	body := identityTokenRequest{Audience: "https://api.example.com"}

	// First 2 requests should succeed (burst).
	for i := 0; i < 2; i++ {
		w := doIdentityTokenRequest(t, srv, claims, body)
		assert.Equal(t, http.StatusOK, w.Code, "request %d should succeed within burst", i+1)
	}

	// 3rd request should be rate limited.
	w := doIdentityTokenRequest(t, srv, claims, body)
	assert.Equal(t, http.StatusTooManyRequests, w.Code, "request exceeding burst should be rate limited")
}

// TestHandleAgentIdentityToken_NoRateLimiter checks that a server with no
// identity-token rate limiter still issues tokens: the OIDC adapter must
// return a nil limiter interface, never a typed nil.
func TestHandleAgentIdentityToken_NoRateLimiter(t *testing.T) {
	srv, _, claims := testOIDCIdentityServer(t)
	srv.oidcTokenRateLimiter = nil

	w := doIdentityTokenRequest(t, srv, claims, identityTokenRequest{Audience: "https://api.example.com"})
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

	var resp identityTokenResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.NotEmpty(t, resp.Token)
}

func TestHandleAgentIdentityToken_ForbiddenMessage(t *testing.T) {
	srv, _, baseClaims := testOIDCIdentityServer(t)

	claims := *baseClaims
	claims.Scopes = []AgentTokenScope{ScopeAgentStatusUpdate} // no identity token scope

	w := doIdentityTokenRequest(t, srv, &claims, identityTokenRequest{
		Audience: "https://api.example.com",
	})
	assert.Equal(t, http.StatusForbidden, w.Code)

	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
	assert.Contains(t, errResp.Error.Message, "agent not authorized to request identity tokens")
}

// TestHandleAgentIdentityToken_DelegationStanding verifies that OIDC identity
// token minting enforces live agent delegation standing through the full HTTP
// stack, refusing agents whose delegating root user is suspended or removed
// from the project (even while the agent still holds an unexpired Hub JWT with
// no AgentHold), allowing active delegators, and matching the refusal status
// and body of the other token-minting endpoints.
func TestHandleAgentIdentityToken_DelegationStanding(t *testing.T) {
	newOIDCFixture := func(t *testing.T, name string) (*msFixture, string, string) {
		t.Helper()
		srv := testOIDCServerWithRoutes(t)
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
		f := newMSFixtureOn(t, name, srv, srv.store)
		scopes := append(append([]AgentTokenScope{}, ScopesForRole(AgentRoleFull)...), ScopeIdentityToken)
		return f, f.agentToken(f.agentA, scopes...), f.agentToken(f.childC, scopes...)
	}

	mintOIDC := func(t *testing.T, srv *Server, tok string) *httptest.ResponseRecorder {
		t.Helper()
		return doRequestWithAgentToken(t, srv, http.MethodPost, "/api/v1/agent/identity-token",
			map[string]string{"audience": "https://api.example.com"}, tok)
	}

	assertGenericForbidden := func(t *testing.T, rec *httptest.ResponseRecorder, label string) {
		t.Helper()
		require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", label, rec.Body.String())
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp), "%s: %s", label, rec.Body.String())
		assert.Equal(t, ErrCodeForbidden, errResp.Error.Code, label)
		assert.Equal(t, "Insufficient permissions", errResp.Error.Message, label)
	}

	t.Run("active delegator succeeds for direct and child agents", func(t *testing.T) {
		f, tokA, tokC := newOIDCFixture(t, "oidc-active")

		for _, tc := range []struct {
			label string
			agent *store.Agent
			tok   string
		}{
			{"direct agent", f.agentA, tokA},
			{"child agent", f.childC, tokC},
		} {
			rec := mintOIDC(t, f.srv, tc.tok)
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", tc.label, rec.Body.String())
			var resp identityTokenResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotEmpty(t, resp.Token)

			jwks := f.srv.oidcKeyManager.JWKS()
			parsed, err := jwt.ParseSigned(resp.Token, []jose.SignatureAlgorithm{jose.RS256})
			require.NoError(t, err)
			var claims OIDCIdentityTokenClaims
			require.NoError(t, parsed.Claims(jwks.Keys[0].Key, &claims))
			assert.Equal(t, tc.agent.ID, claims.Subject)
			assert.Equal(t, f.userID, claims.RootUser)
		}
	})

	t.Run("suspended delegator refused and matches other minting paths", func(t *testing.T) {
		f, tokA, tokC := newOIDCFixture(t, "oidc-suspended")
		ctx := context.Background()

		// Baseline: active delegator can mint.
		require.Equal(t, http.StatusOK, mintOIDC(t, f.srv, tokA).Code)

		// Suspend the delegating user without writing an AgentHold, so the
		// unexpired Hub JWT passes UnifiedAuthMiddleware and reaches the handler.
		u, err := f.s.GetUser(ctx, f.userID)
		require.NoError(t, err)
		u.Status = store.UserStatusSuspended
		require.NoError(t, f.s.UpdateUser(ctx, u))
		require.False(t, f.held(f.agentA.ID))
		requireStandingReason(t, f.srv.agentStanding(ctx, f.agentA.ID), standingReasonRootInactive)
		requireStandingReason(t, f.srv.agentStanding(ctx, f.childC.ID), standingReasonRootInactive)

		oidcRecA := mintOIDC(t, f.srv, tokA)
		assertGenericForbidden(t, oidcRecA, "oidc identity-token (direct)")
		assertGenericForbidden(t, mintOIDC(t, f.srv, tokC), "oidc identity-token (child)")

		// Parity with GCP access token, GCP identity token, GitHub App token
		// refresh, and Hub JWT refresh: all refuse with the same 403 body.
		for _, peer := range []struct {
			name string
			path string
			body interface{}
		}{
			{"gcp-token", "/api/v1/agent/gcp-token", map[string]interface{}{}},
			{"gcp-identity-token", "/api/v1/agent/gcp-identity-token", map[string]string{"audience": "https://api.example.com"}},
			{"github-refresh-token", "/api/v1/agents/" + f.agentA.ID + "/refresh-token", nil},
			{"hub-jwt-refresh", "/api/v1/agents/" + f.agentA.ID + "/token/refresh", nil},
		} {
			peerRec := doRequestWithAgentToken(t, f.srv, http.MethodPost, peer.path, peer.body, tokA)
			assert.Equal(t, oidcRecA.Code, peerRec.Code, peer.name)
			assert.Equal(t, oidcRecA.Body.String(), peerRec.Body.String(), peer.name)
		}
	})

	t.Run("removed delegator refused", func(t *testing.T) {
		f, tokA, tokC := newOIDCFixture(t, "oidc-removed")
		ctx := context.Background()

		f.dropBindings(f.userID)
		require.False(t, f.held(f.agentA.ID))
		requireStandingReason(t, f.srv.agentStanding(ctx, f.agentA.ID), standingReasonRootNotAdmitted)
		requireStandingReason(t, f.srv.agentStanding(ctx, f.childC.ID), standingReasonRootNotAdmitted)

		assertGenericForbidden(t, mintOIDC(t, f.srv, tokA), "oidc identity-token (direct)")
		assertGenericForbidden(t, mintOIDC(t, f.srv, tokC), "oidc identity-token (child)")
	})

	t.Run("standing lookup fault fails closed with 500", func(t *testing.T) {
		f, _, fault := newMSFixtureWithStoreFault(t, "oidc-fault", newProbeFaultStore)
		installTestOIDCKeyManager(t, f.srv)
		f.srv.oidcTokenLifetime = 15 * time.Minute

		claims := &AgentTokenClaims{
			Claims:    jwt.Claims{Subject: f.agentA.ID},
			ProjectID: f.projectID,
			Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate, ScopeIdentityToken},
			Ancestry:  f.agentA.Ancestry,
		}
		require.Equal(t, http.StatusOK, doIdentityTokenRequest(t, f.srv, claims, identityTokenRequest{Audience: "https://api.example.com"}).Code)

		fault.Arm()
		rec := doIdentityTokenRequest(t, f.srv, claims, identityTokenRequest{Audience: "https://api.example.com"})
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, ErrCodeInternalError, errResp.Error.Code)
	})
}

func TestHandleAgentIdentityToken_ClaimParityAndNoScopeLeakage(t *testing.T) {
	parseRawOIDCClaims := func(t *testing.T, srv *Server, rawTok string) (OIDCIdentityTokenClaims, map[string]any) {
		t.Helper()
		parsed, err := jwt.ParseSigned(rawTok, []jose.SignatureAlgorithm{jose.RS256})
		require.NoError(t, err)
		jwks := srv.oidcKeyManager.JWKS()
		require.NotEmpty(t, jwks.Keys)
		var typed OIDCIdentityTokenClaims
		require.NoError(t, parsed.Claims(jwks.Keys[0].Key, &typed))
		var raw map[string]any
		require.NoError(t, parsed.Claims(jwks.Keys[0].Key, &raw))
		return typed, raw
	}

	t.Run("emits run_id, template, role, broker and never leaks Hub-internal scopes", func(t *testing.T) {
		srv, st, baseClaims := testOIDCIdentityServer(t)

		ag, err := st.GetAgent(context.Background(), baseClaims.Subject)
		require.NoError(t, err)
		ag.Template = "deployer"
		ag.RuntimeBrokerID = "broker-uuid-99"
		ag.AppliedConfig = &store.AgentAppliedConfig{
			AgentRole: string(AgentRoleBaseline),
		}
		require.NoError(t, st.UpdateAgent(context.Background(), ag))

		caller := *baseClaims
		caller.RunID = "run-uuid-abc"
		caller.ScopeSchema = CurrentAgentScopeSchema

		w := doIdentityTokenRequest(t, srv, &caller, identityTokenRequest{Audience: "https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/scion"})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var resp identityTokenResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

		typed, raw := parseRawOIDCClaims(t, srv, resp.Token)
		assert.Equal(t, caller.Subject, typed.Subject)
		assert.Equal(t, caller.ProjectID, typed.ProjectID)
		assert.Equal(t, "test-agent", typed.AgentName)
		assert.Equal(t, caller.Ancestry, typed.Ancestry)
		assert.Equal(t, caller.Ancestry[0], typed.RootUser)
		assert.Equal(t, "agent", typed.TokenKind)
		assert.Equal(t, "run-uuid-abc", typed.RunID)
		assert.Equal(t, "deployer", typed.Template)
		assert.Equal(t, "baseline", typed.Role)
		assert.Equal(t, "broker-uuid-99", typed.Broker)

		assert.Equal(t, "run-uuid-abc", raw["run_id"])
		assert.Equal(t, "deployer", raw["template"])
		assert.Equal(t, "baseline", raw["role"])
		assert.Equal(t, "broker-uuid-99", raw["broker"])

		// Hub-internal authorization claims must never leak into external OIDC tokens.
		assert.NotContains(t, raw, "scopes")
		assert.NotContains(t, raw, "scope_schema")
	})

	t.Run("omits empty run_id, template, role, and broker on wire", func(t *testing.T) {
		srv, _, baseClaims := testOIDCIdentityServer(t)
		// baseClaims has RunID == ""; fixture agent has empty Template, nil AppliedConfig, empty RuntimeBrokerID.
		w := doIdentityTokenRequest(t, srv, baseClaims, identityTokenRequest{Audience: "https://vault.example.com"})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var resp identityTokenResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

		typed, raw := parseRawOIDCClaims(t, srv, resp.Token)
		assert.Empty(t, typed.RunID)
		assert.Empty(t, typed.Template)
		assert.Empty(t, typed.Role)
		assert.Empty(t, typed.Broker)
		for _, omitted := range []string{"run_id", "template", "role", "broker", "scopes", "scope_schema"} {
			assert.NotContains(t, raw, omitted, "%s must not be present on wire", omitted)
		}
	})
}
