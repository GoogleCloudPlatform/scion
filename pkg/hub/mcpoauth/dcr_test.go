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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/mcpoauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newDCRTestHarness(t *testing.T, opts ...mcpoauth.RuntimeOption) (*mcpoauth.Service, *fakeDeps, store.Store) {
	t.Helper()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	deps := &fakeDeps{
		st:           cs,
		exps:         map[string]bool{experiments.MCPServer: true, experiments.MCPOAuth: true},
		mcpPublicURL: "https://mcp.example.com/mcp",
		mcpPath:      "/mcp",
		webPublicURL: "https://hub.example.com",
		now:          time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
	}
	svc := mcpoauth.NewWithRuntime(deps, mcpoauth.NewRuntime(opts...))
	return svc, deps, cs
}

func postDCR(svc *mcpoauth.Service, ip string, contentType string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp-oauth/register", bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if ip != "" {
		req.RemoteAddr = ip + ":44321"
	}
	rec := httptest.NewRecorder()
	svc.HandleRegister(rec, req)
	return rec
}

func TestDCR_HappyPathAndASMetadata(t *testing.T) {
	svc, deps, cs := newDCRTestHarness(t)

	// RFC 8414 AS Metadata must advertise CIMD + registration_endpoint.
	metaRec := httptest.NewRecorder()
	svc.HandleAuthorizationServerMetadata(metaRec, httptest.NewRequest(http.MethodGet, "/api/v1/mcp-oauth/authorization-server-metadata", nil))
	require.Equal(t, http.StatusOK, metaRec.Code)
	var meta oauthex.AuthServerMeta
	require.NoError(t, json.Unmarshal(metaRec.Body.Bytes(), &meta))
	assert.True(t, meta.ClientIDMetadataDocumentSupported)
	assert.Equal(t, "https://mcp.example.com/oauth/register", meta.RegistrationEndpoint)

	// Register a public client via RFC 7591 DCR.
	payload, _ := json.Marshal(map[string]any{
		"client_name":   "Claude Code CLI",
		"redirect_uris": []string{"http://127.0.0.1/callback", "https://app.example.com/cb"},
		"grant_types":   []string{"authorization_code", "refresh_token"},
	})
	rec := postDCR(svc, "203.0.113.10", "application/json", payload)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-cache", rec.Header().Get("Pragma"))

	var resp oauthex.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, strings.HasPrefix(resp.ClientID, store.MCPOAuthDCRClientPrefix))
	assert.Equal(t, "Claude Code CLI", resp.ClientName)
	assert.Equal(t, "none", resp.TokenEndpointAuthMethod)
	assert.Equal(t, []string{"authorization_code", "refresh_token"}, resp.GrantTypes)
	assert.Equal(t, []string{"code"}, resp.ResponseTypes)
	assert.Equal(t, []string{"http://127.0.0.1/callback", "https://app.example.com/cb"}, resp.RedirectURIs)
	assert.Empty(t, resp.ClientSecret)
	assert.Equal(t, deps.now.Unix(), resp.ClientIDIssuedAt.Unix())

	// Verify persisted row has hashed IP (never raw IP) and 30d expiry.
	stored, err := cs.GetMCPOAuthClientByClientID(context.Background(), resp.ClientID)
	require.NoError(t, err)
	assert.NotEmpty(t, stored.RegistrationIPHash)
	assert.NotContains(t, stored.RegistrationIPHash, "203.0.113.10")
	require.NotNil(t, stored.ExpiresAt)
	assert.Equal(t, deps.now.Add(30*24*time.Hour), *stored.ExpiresAt)
	assert.Contains(t, deps.auditEvents, "mcp_oauth.dcr_client_registered")

	// Resolving the DCR client later extends expires_at and updates last_used_at.
	deps.now = deps.now.Add(48 * time.Hour)
	resolved, ok := svc.ResolveClient(context.Background(), resp.ClientID)
	require.True(t, ok)
	assert.Equal(t, store.MCPOAuthClientKindDCR, resolved.ClientKind)
	assert.Equal(t, "Claude Code CLI", resolved.ClientName)

	storedAfter, err := cs.GetMCPOAuthClientByClientID(context.Background(), resp.ClientID)
	require.NoError(t, err)
	require.NotNil(t, storedAfter.LastUsedAt)
	assert.Equal(t, deps.now, *storedAfter.LastUsedAt)
	require.NotNil(t, storedAfter.ExpiresAt)
	assert.Equal(t, deps.now.Add(30*24*time.Hour), *storedAfter.ExpiresAt)
}

func TestDCR_ExperimentAndPublicURLGating(t *testing.T) {
	payload, _ := json.Marshal(map[string]any{
		"redirect_uris": []string{"https://app.example.com/cb"},
	})

	svc, deps, _ := newDCRTestHarness(t)
	deps.exps[experiments.MCPOAuth] = false
	rec := postDCR(svc, "203.0.113.10", "application/json", payload)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	deps.exps[experiments.MCPOAuth] = true
	deps.exps[experiments.MCPServer] = false
	rec = postDCR(svc, "203.0.113.10", "application/json", payload)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	deps.exps[experiments.MCPServer] = true
	deps.mcpPublicURL = ""
	rec = postDCR(svc, "203.0.113.10", "application/json", payload)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	deps.mcpPublicURL = "http://mcp.example.com/mcp" // non-HTTPS outside loopback
	rec = postDCR(svc, "203.0.113.10", "application/json", payload)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestDCR_ValidationRefusals(t *testing.T) {
	svc, _, _ := newDCRTestHarness(t)

	// Method not allowed
	getRec := httptest.NewRecorder()
	svc.HandleRegister(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/mcp-oauth/register", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, getRec.Code)
	assert.Equal(t, http.MethodPost, getRec.Header().Get("Allow"))

	// Non-JSON content-type
	rec := postDCR(svc, "203.0.113.11", "text/plain", []byte(`{"redirect_uris":["https://a.example/cb"]}`))
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	// Oversized body (> 16 KiB)
	oversized, _ := json.Marshal(map[string]any{
		"client_name":   strings.Repeat("x", 17<<10),
		"redirect_uris": []string{"https://app.example.com/cb"},
	})
	require.Greater(t, len(oversized), 16<<10)
	rec = postDCR(svc, "203.0.113.12", "application/json", oversized)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

	// Confidential token_endpoint_auth_method refused
	for _, method := range []string{"client_secret_basic", "client_secret_post", "private_key_jwt"} {
		body, _ := json.Marshal(map[string]any{
			"redirect_uris":              []string{"https://app.example.com/cb"},
			"token_endpoint_auth_method": method,
		})
		rec = postDCR(svc, "203.0.113.13", "application/json", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "method %q must be refused", method)
		assert.Contains(t, rec.Body.String(), "invalid_client_metadata")
	}

	// Invalid grant_types
	for _, grants := range [][]string{
		{"client_credentials"},
		{"implicit"},
		{"authorization_code", "password"},
	} {
		body, _ := json.Marshal(map[string]any{
			"redirect_uris": []string{"https://app.example.com/cb"},
			"grant_types":   grants,
		})
		rec = postDCR(svc, "203.0.113.14", "application/json", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "grant_types %v must be refused", grants)
		assert.Contains(t, rec.Body.String(), "invalid_client_metadata")
	}

	// Invalid response_types
	for _, rtypes := range [][]string{
		{"token"},
		{"code", "token"},
	} {
		body, _ := json.Marshal(map[string]any{
			"redirect_uris":  []string{"https://app.example.com/cb"},
			"response_types": rtypes,
		})
		rec = postDCR(svc, "203.0.113.15", "application/json", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "response_types %v must be refused", rtypes)
		assert.Contains(t, rec.Body.String(), "invalid_client_metadata")
	}

	// Invalid redirect_uris
	for _, uris := range [][]string{
		{},
		{"http://evil.example/cb"},
		{"https://app.example.com/cb#frag"},
		{"https://user@app.example.com/cb"},
	} {
		body, _ := json.Marshal(map[string]any{
			"redirect_uris": uris,
		})
		rec = postDCR(svc, "203.0.113.16", "application/json", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "redirect_uris %v must be refused", uris)
		assert.Contains(t, rec.Body.String(), "invalid_redirect_uri")
	}
}

func TestDCR_PerIPRateLimitAndBoundedMap(t *testing.T) {
	svc, deps, _ := newDCRTestHarness(t, mcpoauth.WithDCRRateLimit(10, 2, 3))
	payload, _ := json.Marshal(map[string]any{
		"redirect_uris": []string{"https://app.example.com/cb"},
	})

	// Burst of 2 succeeds for IP 1.
	assert.Equal(t, http.StatusCreated, postDCR(svc, "198.51.100.1", "application/json", payload).Code)
	assert.Equal(t, http.StatusCreated, postDCR(svc, "198.51.100.1", "application/json", payload).Code)
	// 3rd request immediately hits rate limit.
	rec := postDCR(svc, "198.51.100.1", "application/json", payload)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))

	// Distinct IPs still succeed (and exercise bounded map eviction past maxIPs=3).
	for i := 2; i <= 6; i++ {
		ip := fmt.Sprintf("198.51.100.%d", i)
		assert.Equal(t, http.StatusCreated, postDCR(svc, ip, "application/json", payload).Code)
	}

	// Refill tokens after 12s (10/min = 1 token per 6s).
	deps.now = deps.now.Add(12 * time.Second)
	assert.Equal(t, http.StatusCreated, postDCR(svc, "198.51.100.1", "application/json", payload).Code)
}

func TestDCR_GlobalActiveCapAndExpiry(t *testing.T) {
	svc, deps, _ := newDCRTestHarness(t, mcpoauth.WithMaxActiveDCRClients(2))
	payload, _ := json.Marshal(map[string]any{
		"redirect_uris": []string{"https://app.example.com/cb"},
	})

	rec1 := postDCR(svc, "198.51.100.20", "application/json", payload)
	require.Equal(t, http.StatusCreated, rec1.Code)
	var resp1 oauthex.ClientRegistrationResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))

	rec2 := postDCR(svc, "198.51.100.21", "application/json", payload)
	require.Equal(t, http.StatusCreated, rec2.Code)

	// 3rd active client hits global cap.
	rec3 := postDCR(svc, "198.51.100.22", "application/json", payload)
	assert.Equal(t, http.StatusTooManyRequests, rec3.Code)

	// Advance past 30d TTL: earlier clients are expired and refused on ResolveClient.
	deps.now = deps.now.Add(31 * 24 * time.Hour)
	resolved, ok := svc.ResolveClient(context.Background(), resp1.ClientID)
	assert.False(t, ok)
	assert.Nil(t, resolved)

	// Expired clients do not consume active cap, so new registration succeeds.
	rec4 := postDCR(svc, "198.51.100.23", "application/json", payload)
	assert.Equal(t, http.StatusCreated, rec4.Code)
}
