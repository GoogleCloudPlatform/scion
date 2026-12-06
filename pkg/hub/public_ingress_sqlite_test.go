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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	piTestHubOrigin     = "https://hub.example.com"
	piTestHubHost       = "hub.example.com"
	piTestPublicOrigin  = "https://public.example.com"
	piTestPublicHost    = "public.example.com"
	piTestContentOrigin = "https://links.example.net"
	piTestContentHost   = "links.example.net"
)

func newPublicIngressTestServer(t *testing.T, contentURL string) (*Server, store.Store) {
	t.Helper()
	srv, s := testServer(t)
	srv.config.HubEndpoints = &HubEndpoints{Operator: piTestHubOrigin, Public: piTestHubOrigin}
	srv.config.PublicIngress = config.PublicIngressConfig{URL: piTestPublicOrigin}
	enablePublicIngressExperimentForTest(t, srv, true)
	if contentURL != "" {
		enableArtifactsForTest(t, srv)
		srv.SetOperationalSettings(artifactsOps(t, `{}`))
		ApplySnapshot(srv, Layer1Snapshot{ContentURL: contentURL})
	}
	return srv, s
}

// TestPublicIngressRoutes_DenyAllOthers asserts non-allowlisted RoutePublic
// endpoints and non-canonical paths return 404 on Host: <public_ingress_host>.
func TestPublicIngressRoutes_DenyAllOthers(t *testing.T) {
	srv, _ := newPublicIngressTestServer(t, "")
	h := srv.Handler()

	denied := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/metrics"},
		{http.MethodPost, "/api/v1/brokers/join"},
		{http.MethodPost, "/api/v1/auth/login"},
		{http.MethodGet, "/api/v1/settings/public"},
		{http.MethodGet, "/github-app/setup"},
		{http.MethodGet, "/login"},
		{http.MethodGet, "/api/v1/portview/somecap"},
		{http.MethodGet, "//healthz"},
		{http.MethodGet, "/%2ewell-known/jwks.json"},
		{http.MethodGet, "/.well-known/openid-configuration/extra"},
		{http.MethodPost, "/healthz"},
		{http.MethodGet, "/api/v1/webhooks/github"},
		{http.MethodGet, "/api/v1/webhooks/jira"},
		{http.MethodPost, "//api/v1/webhooks/jira"},
		{http.MethodPost, "/api/v1/webhooks/%6aira"},
		{http.MethodGet, "/api/v1/hooks/11111111-1111-4111-8111-111111111111"},
		{http.MethodPost, "/api/v1/hooks/not-a-uuid"},
	}

	for _, tc := range denied {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, piTestPublicOrigin+tc.target, nil)
			req.Host = piTestPublicHost
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusNotFound, rec.Code)
		})
	}
}

// TestPublicIngressRoutes_NoIdentityLeak sends forged identity and credential
// headers on every allowlisted route over Host: <public_ingress_host> and
// verifies zero identity is established, and that POST /api/v1/hooks/{id}
// with Bearer-only (no HMAC) is rejected with 401.
func TestPublicIngressRoutes_NoIdentityLeak(t *testing.T) {
	srv, s := newPublicIngressTestServer(t, "")
	enableTriggersExperimentForTest(t, srv, true)

	// Enable triggers + create a webhook endpoint via API so POST /api/v1/hooks/{id}
	// exercises the real webhook handler.
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "pi-proj", Slug: "pi-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	created := createPIWebhookEndpoint(t, srv, proj.ID, "pi-hook")
	epID := created.ID

	// Check every allowlisted route through HostRoleGuard directly to verify
	// zero identity headers reach the inner handler.
	forgedHeaders := map[string]string{
		"X-Goog-IAP-JWT-Assertion":           "forged-iap",
		"X-Goog-Authenticated-User-Email":    "admin@example.com",
		"X-Auth-Proxy-JWT":                   "forged-jwt",
		"Cf-Access-Jwt-Assertion":            "forged-cf",
		"Cf-Access-Authenticated-User-Email": "admin@example.com",
		"Cookie":                             "scion_session=forged",
		"Authorization":                      "Bearer " + testDevToken,
		"X-Scion-Agent-Token":                "forged-agent",
		HeaderBrokerID:                       "broker-1",
		HeaderTimestamp:                      "1700000000",
		HeaderNonce:                          "forged-nonce",
	}

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/readyz"},
		{http.MethodGet, "/.well-known/openid-configuration"},
		{http.MethodGet, "/.well-known/jwks.json"},
		{http.MethodPost, "/api/v1/hooks/" + epID},
		{http.MethodPost, "/api/v1/webhooks/github"},
		{http.MethodPost, "/api/v1/webhooks/jira"},
	}

	for _, rt := range routes {
		t.Run("strip_"+rt.method+"_"+rt.path, func(t *testing.T) {
			var sawIdentity Identity
			var sawHeaders http.Header
			guarded := srv.HostRoleGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sawIdentity = GetIdentityFromContext(r.Context())
				sawHeaders = r.Header.Clone()
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(rt.method, piTestPublicOrigin+rt.path, nil)
			req.Host = piTestPublicHost
			for k, v := range forgedHeaders {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			guarded.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Nil(t, sawIdentity)
			for k := range forgedHeaders {
				assert.Empty(t, sawHeaders.Get(k), "header %s must be stripped", k)
			}
		})
	}

	// End-to-end: POST /api/v1/hooks/{id} with valid dev Bearer token and NO
	// HMAC signature must be rejected (401) on Host: public.example.com.
	reqBearer := httptest.NewRequest(http.MethodPost, piTestPublicOrigin+"/api/v1/hooks/"+epID, strings.NewReader(`{"event":"ping"}`))
	reqBearer.Host = piTestPublicHost
	reqBearer.Header.Set("Authorization", "Bearer "+testDevToken)
	reqBearer.Header.Set("Content-Type", "application/json")
	recBearer := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBearer, reqBearer)
	assert.Equal(t, http.StatusUnauthorized, recBearer.Code, "Bearer-only webhook call must be rejected on public_ingress")
}

// TestPublicIngress_AllowlistPositivePaths verifies positive allowlist
// behavior end-to-end on Host: <public_ingress_host>.
func TestPublicIngress_AllowlistPositivePaths(t *testing.T) {
	srv, s := newPublicIngressTestServer(t, "")
	enableTriggersExperimentForTest(t, srv, true)
	h := srv.Handler()

	// 1. Health endpoints: GET returns 200; HEAD is admitted past the guard (not 404).
	for _, path := range []string{"/healthz", "/readyz"} {
		reqGet := httptest.NewRequest(http.MethodGet, piTestPublicOrigin+path, nil)
		reqGet.Host = piTestPublicHost
		recGet := httptest.NewRecorder()
		h.ServeHTTP(recGet, reqGet)
		assert.Equal(t, http.StatusOK, recGet.Code, "GET %s", path)
		assert.Equal(t, "nosniff", recGet.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "no-referrer", recGet.Header().Get("Referrer-Policy"))

		reqHead := httptest.NewRequest(http.MethodHead, piTestPublicOrigin+path, nil)
		reqHead.Host = piTestPublicHost
		recHead := httptest.NewRecorder()
		h.ServeHTTP(recHead, reqHead)
		assert.NotEqual(t, http.StatusNotFound, recHead.Code, "HEAD %s must be admitted by public_ingress", path)
		assert.Equal(t, "nosniff", recHead.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "no-referrer", recHead.Header().Get("Referrer-Policy"))
	}

	// 2. OIDC discovery and JWKS: GET returns 200 with nosniff + no-referrer,
	// without forcing Cache-Control: no-store or Access-Control-Allow-Origin: *.
	oidcSrv := testOIDCServerWithRoutes(t)
	oidcSrv.config.HubEndpoints = &HubEndpoints{Operator: piTestHubOrigin, Public: piTestHubOrigin}
	oidcSrv.config.PublicIngress = config.PublicIngressConfig{URL: piTestPublicOrigin}
	enablePublicIngressExperimentForTest(t, oidcSrv, true)
	oidcHandler := oidcSrv.Handler()
	for _, path := range []string{"/.well-known/openid-configuration", "/.well-known/jwks.json"} {
		req := httptest.NewRequest(http.MethodGet, piTestPublicOrigin+path, nil)
		req.Host = piTestPublicHost
		rec := httptest.NewRecorder()
		oidcHandler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code, "GET %s", path)
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
		assert.NotEqual(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.NotEqual(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
		if path == "/.well-known/openid-configuration" {
			var doc struct {
				Issuer  string `json:"issuer"`
				JWKSURI string `json:"jwks_uri"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &doc))
			assert.Equal(t, piTestPublicOrigin+"/.well-known/jwks.json", doc.JWKSURI)
		}
	}

	// 3. POST /api/v1/hooks/{id} with valid scion_v1 HMAC signature succeeds.
	ctx := context.Background()
	proj := &store.Project{ID: uuid.NewString(), Name: "pi-proj-2", Slug: "pi-proj-2"}
	require.NoError(t, s.CreateProject(ctx, proj))
	created := createPIWebhookEndpoint(t, srv, proj.ID, "pi-hmac-hook")
	payload := []byte(`{"hello":"world"}`)
	ts := time.Now().Unix()
	delivery := "delivery-123"
	sig := trigger.SignScionV1(created.Secret, ts, delivery, "", "", payload)

	reqHook := httptest.NewRequest(http.MethodPost, piTestPublicOrigin+"/api/v1/hooks/"+created.ID, bytes.NewReader(payload))
	reqHook.Host = piTestPublicHost
	reqHook.Header.Set("Content-Type", "application/json")
	reqHook.Header.Set(trigger.HeaderSignature, sig)
	reqHook.Header.Set(trigger.HeaderDelivery, delivery)
	recHook := httptest.NewRecorder()
	h.ServeHTTP(recHook, reqHook)
	// Endpoint exists and HMAC verifies (200 or 202 accepted).
	assert.True(t, recHook.Code == http.StatusOK || recHook.Code == http.StatusAccepted,
		"expected 200/202 for valid HMAC webhook, got %d: %s", recHook.Code, recHook.Body.String())

	// 4. POST /api/v1/webhooks/github with valid HMAC-SHA256 succeeds and
	// invalid/missing signature is rejected.
	t.Run("POST /api/v1/webhooks/github HMAC-SHA256", func(t *testing.T) {
		const ghSecret = "whsec-public-ingress-test"
		srv.mu.Lock()
		srv.config.GitHubAppConfig = GitHubAppServerConfig{
			WebhooksEnabled: true,
			WebhookSecret:   ghSecret,
		}
		srv.mu.Unlock()

		ghPayload := []byte(`{"zen":"Keep it logically awesome."}`)
		mac := hmac.New(sha256.New, []byte(ghSecret))
		mac.Write(ghPayload)
		validSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

		reqValid := httptest.NewRequest(http.MethodPost, piTestPublicOrigin+"/api/v1/webhooks/github", bytes.NewReader(ghPayload))
		reqValid.Host = piTestPublicHost
		reqValid.Header.Set("Content-Type", "application/json")
		reqValid.Header.Set("X-GitHub-Event", "ping")
		reqValid.Header.Set("X-GitHub-Delivery", "gh-deliv-1")
		reqValid.Header.Set("X-Hub-Signature-256", validSig)
		recValid := httptest.NewRecorder()
		h.ServeHTTP(recValid, reqValid)
		assert.True(t, recValid.Code == http.StatusOK || recValid.Code == http.StatusAccepted,
			"expected 200/202 for valid GitHub webhook, got %d: %s", recValid.Code, recValid.Body.String())
		assert.Equal(t, "nosniff", recValid.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "no-referrer", recValid.Header().Get("Referrer-Policy"))

		for _, tc := range []struct {
			name string
			sig  string
		}{
			{"missing signature", ""},
			{"invalid signature", "sha256=deadbeef"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reqBad := httptest.NewRequest(http.MethodPost, piTestPublicOrigin+"/api/v1/webhooks/github", bytes.NewReader(ghPayload))
				reqBad.Host = piTestPublicHost
				reqBad.Header.Set("Content-Type", "application/json")
				reqBad.Header.Set("X-GitHub-Event", "ping")
				reqBad.Header.Set("X-GitHub-Delivery", "gh-deliv-bad")
				if tc.sig != "" {
					reqBad.Header.Set("X-Hub-Signature-256", tc.sig)
				}
				recBad := httptest.NewRecorder()
				h.ServeHTTP(recBad, reqBad)
				assert.True(t, recBad.Code == http.StatusUnauthorized || recBad.Code == http.StatusForbidden,
					"expected 401/403 for %s, got %d: %s", tc.name, recBad.Code, recBad.Body.String())
			})
		}
	})

	// 5. POST /api/v1/webhooks/jira with valid X-Hub-Signature succeeds,
	// forged identity headers are stripped/ignored, invalid/missing signature
	// is rejected, and disabling the webhooks category returns 404.
	t.Run("POST /api/v1/webhooks/jira HMAC-SHA256", func(t *testing.T) {
		const jiraSecret = "jira-whsec-public-ingress-test"
		setExperimentOverrides(t, srv, map[string]bool{
			experiments.HubPublicIngress: true,
			experiments.Triggers:         true,
			experiments.JiraIntegration:  true,
		})
		srv.mu.Lock()
		srv.config.JiraConfig = JiraServerConfig{
			SiteURL:         "https://acme.atlassian.net",
			CloudID:         "11111111-2222-4333-8444-555555555555",
			WebhooksEnabled: true,
		}
		srv.mu.Unlock()
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, jiraSecret, "Jira webhook secret", "admin"))

		assert.Equal(t, piTestPublicOrigin+"/api/v1/webhooks/jira", srv.jiraWebhookURL())

		jiraPayload := []byte(`{"webhookEvent":"jira:issue_updated","timestamp":1700000000000,"issue":{"id":"10001","key":"PROJ-1"}}`)
		mac := hmac.New(sha256.New, []byte(jiraSecret))
		mac.Write(jiraPayload)
		validSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

		reqValid := httptest.NewRequest(http.MethodPost, piTestPublicOrigin+"/api/v1/webhooks/jira", bytes.NewReader(jiraPayload))
		reqValid.Host = piTestPublicHost
		reqValid.Header.Set("Content-Type", "application/json")
		reqValid.Header.Set("X-Hub-Signature", validSig)
		reqValid.Header.Set("X-Atlassian-Webhook-Identifier", "jira-deliv-1")
		reqValid.Header.Set("X-Goog-IAP-JWT-Assertion", "forged-iap")
		reqValid.Header.Set("Authorization", "Bearer "+testDevToken)
		reqValid.Header.Set("X-Scion-Signature", "should-be-stripped")
		recValid := httptest.NewRecorder()
		h.ServeHTTP(recValid, reqValid)
		assert.True(t, recValid.Code == http.StatusOK || recValid.Code == http.StatusAccepted,
			"expected 200/202 for valid Jira webhook, got %d: %s", recValid.Code, recValid.Body.String())
		assert.Equal(t, "nosniff", recValid.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "no-referrer", recValid.Header().Get("Referrer-Policy"))

		for _, tc := range []struct {
			name string
			sig  string
		}{
			{"missing signature", ""},
			{"invalid signature", "sha256=deadbeef"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reqBad := httptest.NewRequest(http.MethodPost, piTestPublicOrigin+"/api/v1/webhooks/jira", bytes.NewReader(jiraPayload))
				reqBad.Host = piTestPublicHost
				reqBad.Header.Set("Content-Type", "application/json")
				reqBad.Header.Set("X-Atlassian-Webhook-Identifier", "jira-deliv-bad")
				if tc.sig != "" {
					reqBad.Header.Set("X-Hub-Signature", tc.sig)
				}
				recBad := httptest.NewRecorder()
				h.ServeHTTP(recBad, reqBad)
				assert.True(t, recBad.Code == http.StatusUnauthorized || recBad.Code == http.StatusForbidden,
					"expected 401/403 for %s, got %d: %s", tc.name, recBad.Code, recBad.Body.String())
			})
		}

		// Disabling the webhooks category causes HostRoleGuard to return 404.
		srv.mu.Lock()
		srv.config.PublicIngress.DisabledCategories = []string{config.PublicIngressCategoryWebhooks}
		srv.mu.Unlock()
		t.Cleanup(func() {
			srv.mu.Lock()
			srv.config.PublicIngress.DisabledCategories = nil
			srv.mu.Unlock()
		})
		reqDisabled := httptest.NewRequest(http.MethodPost, piTestPublicOrigin+"/api/v1/webhooks/jira", bytes.NewReader(jiraPayload))
		reqDisabled.Host = piTestPublicHost
		reqDisabled.Header.Set("Content-Type", "application/json")
		reqDisabled.Header.Set("X-Hub-Signature", validSig)
		recDisabled := httptest.NewRecorder()
		h.ServeHTTP(recDisabled, reqDisabled)
		assert.Equal(t, http.StatusNotFound, recDisabled.Code)
	})
}

func createPIWebhookEndpoint(t *testing.T, srv *Server, projectID, name string) WebhookEndpointCreatedResponse {
	t.Helper()
	body, err := json.Marshal(CreateWebhookEndpointRequest{
		Name:        name,
		Description: "test endpoint " + name,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, piTestHubOrigin+"/api/v1/projects/"+projectID+"/webhook-endpoints", bytes.NewReader(body))
	req.Host = piTestHubHost
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)
	require.NotEmpty(t, created.Secret)
	return created
}

// TestPublicIngress_ContentHostCoexistenceAndLiveConflict verifies that
// content_url and public_ingress.url coexist cleanly on :8080, that live
// ApplySnapshot rejects colliding content_url while keeping the previous table
// intact, and that PUT /api/v1/admin/server-config rejects both
// server.hub.public_ingress writes and colliding server.hub.content_url writes.
func TestPublicIngress_ContentHostCoexistenceAndLiveConflict(t *testing.T) {
	srv, _ := newPublicIngressTestServer(t, piTestContentOrigin)
	h := srv.Handler()

	// Content host serves artifact routes, refuses /healthz.
	recContentHealth := hostRequest(srv, http.MethodGet, piTestContentHost, "/healthz", nil, nil)
	assert.Equal(t, http.StatusNotFound, recContentHealth.Code)

	// Public ingress serves /healthz, refuses artifact routes.
	recPIHealth := hostRequest(srv, http.MethodGet, piTestPublicHost, "/healthz", nil, nil)
	assert.Equal(t, http.StatusOK, recPIHealth.Code)
	recPIArt := hostRequest(srv, http.MethodGet, piTestPublicHost, artifacts.RouteShared+"tok", nil, nil)
	assert.Equal(t, http.StatusNotFound, recPIArt.Code)

	// Live ApplySnapshot attempting to move content_url onto public_ingress.url
	// must be rejected and keep the previous table (piTestContentHost + piTestPublicHost) intact.
	ApplySnapshot(srv, Layer1Snapshot{ContentURL: piTestPublicOrigin})
	assert.Equal(t, piTestContentOrigin, srv.contentURLLiveState().URL, "colliding live apply must keep previous content_url intact")

	// Still confined properly after rejected live apply.
	recContentStillConfined := hostRequest(srv, http.MethodGet, piTestContentHost, "/healthz", nil, nil)
	assert.Equal(t, http.StatusNotFound, recContentStillConfined.Code)
	recPIStillWorks := hostRequest(srv, http.MethodGet, piTestPublicHost, "/healthz", nil, nil)
	assert.Equal(t, http.StatusOK, recPIStillWorks.Code)

	// PUT /api/v1/admin/server-config rejecting server.hub.content_url colliding with public_ingress.url.
	recPutConflict := httptest.NewRecorder()
	reqPutConflict := httptest.NewRequest(http.MethodPut, piTestHubOrigin+"/api/v1/admin/server-config",
		strings.NewReader(`{"server":{"hub":{"content_url":"`+piTestPublicOrigin+`"}}}`))
	reqPutConflict.Host = piTestHubHost
	reqPutConflict.Header.Set("Authorization", "Bearer "+testDevToken)
	reqPutConflict.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(recPutConflict, reqPutConflict)
	assert.Equal(t, http.StatusUnprocessableEntity, recPutConflict.Code)
	assert.Contains(t, recPutConflict.Body.String(), config.ContentURLKey)

	// PUT /api/v1/admin/server-config rejecting operator-only server.hub.public_ingress.
	recPutPI := httptest.NewRecorder()
	reqPutPI := httptest.NewRequest(http.MethodPut, piTestHubOrigin+"/api/v1/admin/server-config",
		strings.NewReader(`{"server":{"hub":{"public_ingress":{"url":"https://evil.example.com"}}}}`))
	reqPutPI.Host = piTestHubHost
	reqPutPI.Header.Set("Authorization", "Bearer "+testDevToken)
	reqPutPI.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(recPutPI, reqPutPI)
	assert.Equal(t, http.StatusUnprocessableEntity, recPutPI.Code)
	assert.Contains(t, recPutPI.Body.String(), config.HubPublicIngressKey)

	// Verify hub.public_ingress experiment is denied to test admins.
	assert.Equal(t, testAdminPolicyDeny, testAdminExperimentPolicy[experiments.HubPublicIngress])

	// Verify GET /api/v1/admin/server-config does not expose server.hub.public_ingress.
	recGet := httptest.NewRecorder()
	reqGet := httptest.NewRequest(http.MethodGet, piTestHubOrigin+"/api/v1/admin/server-config", nil)
	reqGet.Host = piTestHubHost
	reqGet.Header.Set("Authorization", "Bearer "+testDevToken)
	h.ServeHTTP(recGet, reqGet)
	require.Equal(t, http.StatusOK, recGet.Code)
	var getBody map[string]any
	require.NoError(t, json.Unmarshal(recGet.Body.Bytes(), &getBody))
	if srvMap, ok := getBody["server"].(map[string]any); ok {
		if hubMap, ok := srvMap["hub"].(map[string]any); ok {
			_, hasPI := hubMap["public_ingress"]
			assert.False(t, hasPI, "GET /api/v1/admin/server-config must blank server.hub.public_ingress")
		}
	}
}
