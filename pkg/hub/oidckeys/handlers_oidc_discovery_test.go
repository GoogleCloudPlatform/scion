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

package oidckeys

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type discoveryTestDeps struct {
	issuerURL   string
	jwksBaseURL string
}

func (d discoveryTestDeps) KeyManager() *OIDCKeyManager       { return nil }
func (d discoveryTestDeps) IssuerURL() string                 { return d.issuerURL }
func (d discoveryTestDeps) JWKSBaseURL() string               { return d.jwksBaseURL }
func (d discoveryTestDeps) TokenLifetime() time.Duration      { return 5 * time.Minute }
func (d discoveryTestDeps) TokenRateLimiter() OIDCRateLimiter { return nil }
func (d discoveryTestDeps) Agents() OIDCAgentReader           { return nil }
func (d discoveryTestDeps) CallerAgent(context.Context) (OIDCCallerAgent, bool) {
	return OIDCCallerAgent{}, false
}
func (d discoveryTestDeps) AgentStandingForbidden(context.Context, http.ResponseWriter, string) bool {
	return false
}

func TestHandleOIDCDiscovery_JWKSBaseURL(t *testing.T) {
	tests := []struct {
		name        string
		issuerURL   string
		jwksBaseURL string
		wantIssuer  string
		wantJWKSURI string
	}{
		{
			name:        "unset jwksBaseURL falls back to issuer",
			issuerURL:   "https://hub.example.com",
			jwksBaseURL: "",
			wantIssuer:  "https://hub.example.com",
			wantJWKSURI: "https://hub.example.com/.well-known/jwks.json",
		},
		{
			name:        "public ingress jwksBaseURL overrides jwks_uri while keeping issuer",
			issuerURL:   "https://hub.example.com",
			jwksBaseURL: "https://public.example.com",
			wantIssuer:  "https://hub.example.com",
			wantJWKSURI: "https://public.example.com/.well-known/jwks.json",
		},
		{
			name:        "trailing slash on jwksBaseURL is trimmed",
			issuerURL:   "https://hub.example.com",
			jwksBaseURL: "https://public.example.com/",
			wantIssuer:  "https://hub.example.com",
			wantJWKSURI: "https://public.example.com/.well-known/jwks.json",
		},
		{
			name:        "whitespace-only jwksBaseURL falls back to issuer",
			issuerURL:   "https://hub.example.com",
			jwksBaseURL: "   \t ",
			wantIssuer:  "https://hub.example.com",
			wantJWKSURI: "https://hub.example.com/.well-known/jwks.json",
		},
		{
			name:        "strict RP setup with issuer_url set to public ingress",
			issuerURL:   "https://public.example.com",
			jwksBaseURL: "https://public.example.com",
			wantIssuer:  "https://public.example.com",
			wantJWKSURI: "https://public.example.com/.well-known/jwks.json",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := NewOIDCHandlers(discoveryTestDeps{
				issuerURL:   tc.issuerURL,
				jwksBaseURL: tc.jwksBaseURL,
			})
			req := httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil)
			rec := httptest.NewRecorder()
			h.HandleOIDCDiscovery(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			var doc OIDCDiscoveryDocument
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
			assert.Equal(t, tc.wantIssuer, doc.Issuer)
			assert.Equal(t, tc.wantJWKSURI, doc.JWKSURI)
		})
	}
}

func TestHandleOIDCDiscovery_ClaimsSupported(t *testing.T) {
	h := NewOIDCHandlers(discoveryTestDeps{
		issuerURL: "https://hub.example.com",
	})
	req := httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil)
	rec := httptest.NewRecorder()
	h.HandleOIDCDiscovery(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var doc OIDCDiscoveryDocument
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
	assert.Equal(t, []string{
		"iss", "sub", "aud", "iat", "exp", "nbf", "jti",
		"project_id", "agent_name", "ancestry", "root_user",
		"run_id", "template", "role", "broker",
		"email", "email_verified", "name", "scion_token_kind",
	}, doc.ClaimsSupported)
}
