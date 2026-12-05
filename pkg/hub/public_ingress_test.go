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

package hub

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func enablePublicIngressExperimentForTest(t *testing.T, srv *Server, enabled bool) {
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

// TestPublicIngressRoutes_MetadataAlignment verifies every entry in
// publicIngressRoutes matches an entry in routeMetadataTable classified as
// RoutePublic or RouteWebhook (design note §2.2).
func TestPublicIngressRoutes_MetadataAlignment(t *testing.T) {
	byRouteID := make(map[string]RouteMetadata, len(routeMetadataTable))
	for _, meta := range routeMetadataTable {
		byRouteID[meta.RouteID] = meta
	}
	require.NotEmpty(t, publicIngressRoutes)
	for _, rt := range publicIngressRoutes {
		meta, ok := byRouteID[rt.RouteID]
		require.True(t, ok, "publicIngressRoutes entry %q references unknown RouteID %q", rt.Name, rt.RouteID)
		assert.True(t,
			meta.Classification == RoutePublic || meta.Classification == RouteWebhook,
			"publicIngressRoutes entry %q (RouteID %q) has classification %q; want RoutePublic or RouteWebhook",
			rt.Name, rt.RouteID, meta.Classification,
		)
	}
}

func TestPublicIngress_FrontProxyIdentityHeadersIncludesCloudflare(t *testing.T) {
	srv := &Server{}
	h := http.Header{}
	h.Set("Cf-Access-Jwt-Assertion", "eyJhbGciOiJSUzI1NiJ9.fake.sig")
	h.Set("Cf-Access-Authenticated-User-Email", "alice@example.com")
	h.Set("X-Goog-IAP-JWT-Assertion", "eyJhbGciOiJFUzI1NiJ9.fake.sig")
	h.Set("X-Goog-Authenticated-User-Email", "accounts.google.com:alice@example.com")
	h.Set("X-Auth-Proxy-JWT", "eyJhbGciOiJSUzI1NiJ9.fake.sig")
	h.Set("X-Benign", "keep-me")

	srv.stripFrontProxyIdentityHeaders(h)

	assert.Empty(t, h.Get("Cf-Access-Jwt-Assertion"))
	assert.Empty(t, h.Get("Cf-Access-Authenticated-User-Email"))
	assert.Empty(t, h.Get("X-Goog-IAP-JWT-Assertion"))
	assert.Empty(t, h.Get("X-Goog-Authenticated-User-Email"))
	assert.Empty(t, h.Get("X-Auth-Proxy-JWT"))
	assert.Equal(t, "keep-me", h.Get("X-Benign"))
}

func TestPublicIngress_HeaderStripping(t *testing.T) {
	srv := &Server{}
	srv.config.HubEndpoints = &HubEndpoints{Public: "https://hub.example.com"}
	srv.config.PublicIngress = config.PublicIngressConfig{URL: "https://public.example.com"}
	enablePublicIngressExperimentForTest(t, srv, true)

	t.Run("trigger webhook preserves only allowed X-Scion webhook headers", func(t *testing.T) {
		var gotHeaders http.Header
		var marked bool
		guarded := srv.HostRoleGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			marked = IsPublicIngressRequest(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://public.example.com/api/v1/hooks/11111111-1111-4111-8111-111111111111", nil)
		req.Host = "public.example.com"
		req.Header.Set("Cookie", "scion_session=forged")
		req.Header.Set("Authorization", "Bearer scion_pat_forged")
		req.Header.Set("X-Goog-IAP-JWT-Assertion", "forged-iap")
		req.Header.Set("Cf-Access-Jwt-Assertion", "forged-cf")
		req.Header.Set("Cf-Access-Authenticated-User-Email", "admin@example.com")
		req.Header.Set("X-Forwarded-User-Email", "admin@example.com")
		req.Header.Set("X-Scion-Agent-Token", "forged-agent")
		req.Header.Set("X-Scion-Broker-ID", "broker-1")
		req.Header.Set("X-Scion-Broker-Signature", "forged-sig")
		req.Header.Set("X-Scion-Signature", "t=123,v1=abc")
		req.Header.Set("X-Scion-Delivery", "deliv-1")
		req.Header.Set("X-Scion-Event", "push")
		req.Header.Set("X-Scion-Subject", "repo")

		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, marked)

		assert.Empty(t, gotHeaders.Get("Cookie"))
		assert.Empty(t, gotHeaders.Get("Authorization"))
		assert.Empty(t, gotHeaders.Get("X-Goog-IAP-JWT-Assertion"))
		assert.Empty(t, gotHeaders.Get("Cf-Access-Jwt-Assertion"))
		assert.Empty(t, gotHeaders.Get("Cf-Access-Authenticated-User-Email"))
		assert.Empty(t, gotHeaders.Get("X-Forwarded-User-Email"))
		assert.Empty(t, gotHeaders.Get("X-Scion-Agent-Token"))
		assert.Empty(t, gotHeaders.Get("X-Scion-Broker-ID"))
		assert.Empty(t, gotHeaders.Get("X-Scion-Broker-Signature"))

		assert.Equal(t, "t=123,v1=abc", gotHeaders.Get("X-Scion-Signature"))
		assert.Equal(t, "deliv-1", gotHeaders.Get("X-Scion-Delivery"))
		assert.Equal(t, "push", gotHeaders.Get("X-Scion-Event"))
		assert.Equal(t, "repo", gotHeaders.Get("X-Scion-Subject"))

		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
		assert.Empty(t, rec.Header().Get("Cache-Control"))
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("github webhook strips X-Scion-Signature", func(t *testing.T) {
		var gotHeaders http.Header
		guarded := srv.HostRoleGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://public.example.com/api/v1/webhooks/github", nil)
		req.Host = "public.example.com"
		req.Header.Set("X-Scion-Signature", "should-be-stripped")
		req.Header.Set("X-Hub-Signature-256", "sha256=keep")

		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, gotHeaders.Get("X-Scion-Signature"))
		assert.Equal(t, "sha256=keep", gotHeaders.Get("X-Hub-Signature-256"))
	})

	t.Run("non-canonical map keys are stripped while allowed webhook headers survive", func(t *testing.T) {
		srvWithAuth := &Server{}
		srvWithAuth.config.HubEndpoints = &HubEndpoints{Public: "https://hub.example.com"}
		srvWithAuth.config.PublicIngress = config.PublicIngressConfig{URL: "https://public.example.com"}
		srvWithAuth.authConfig.ProxyAuthenticator = panicProxyAuth{}
		enablePublicIngressExperimentForTest(t, srvWithAuth, true)

		var gotHeaders http.Header
		guarded := srvWithAuth.HostRoleGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://public.example.com/api/v1/hooks/11111111-1111-4111-8111-111111111111", nil)
		req.Host = "public.example.com"
		// Insert non-canonical keys directly into the header map.
		rawReq := map[string][]string(req.Header)
		rawReq["cookie"] = []string{"scion_session=forged"}
		rawReq["authorization"] = []string{"Bearer scion_pat_forged"}
		rawReq["x-scion-agent-token"] = []string{"forged-agent"}
		rawReq["X-SCION-BROKER-ID"] = []string{"broker-1"}
		rawReq["x-forwarded-user-email"] = []string{"admin@example.com"}
		rawReq["x-goog-iap-jwt-assertion"] = []string{"forged-iap"}
		rawReq["cf-access-jwt-assertion"] = []string{"forged-cf"}
		rawReq["cf-access-authenticated-user-email"] = []string{"admin@example.com"}
		rawReq["x-test-proxy-jwt"] = []string{"forged-custom-proxy"}
		rawReq["x-scion-signature"] = []string{"t=123,v1=abc"}
		rawReq["x-scion-delivery"] = []string{"deliv-1"}

		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		rawGot := map[string][]string(gotHeaders)
		for _, k := range []string{
			"cookie",
			"authorization",
			"x-scion-agent-token",
			"X-SCION-BROKER-ID",
			"x-forwarded-user-email",
			"x-goog-iap-jwt-assertion",
			"cf-access-jwt-assertion",
			"cf-access-authenticated-user-email",
			"x-test-proxy-jwt",
		} {
			assert.Empty(t, rawGot[k], "non-canonical header %q must be stripped", k)
		}
		assert.Equal(t, []string{"t=123,v1=abc"}, rawGot["x-scion-signature"])
		assert.Equal(t, []string{"deliv-1"}, rawGot["x-scion-delivery"])

		// Also verify stripContentHostCredentials deletes non-canonical keys.
		ch := http.Header(map[string][]string{
			"x-scion-agent-token":      {"forged"},
			"x-forwarded-user-email":   {"admin@example.com"},
			"x-goog-iap-jwt-assertion": {"forged-iap"},
			"cf-access-jwt-assertion":  {"forged-cf"},
			"x-benign":                 {"keep"},
		})
		srvWithAuth.stripContentHostCredentials(ch)
		rawCH := map[string][]string(ch)
		assert.Empty(t, rawCH["x-scion-agent-token"])
		assert.Empty(t, rawCH["x-forwarded-user-email"])
		assert.Empty(t, rawCH["x-goog-iap-jwt-assertion"])
		assert.Empty(t, rawCH["cf-access-jwt-assertion"])
		assert.Equal(t, []string{"keep"}, rawCH["x-benign"])
	})
}

type panicProxyAuth struct{}

func (panicProxyAuth) Authenticate(*http.Request) (*ProxyUserInfo, error) {
	panic("ProxyAuthenticator.Authenticate must not be called on public_ingress requests")
}
func (panicProxyAuth) Name() string               { return "panic-proxy" }
func (panicProxyAuth) AssertionHeaders() []string { return []string{"X-Test-Proxy-JWT"} }

// TestPublicIngress_Layer4AuthHardStops verifies that UnifiedAuthMiddleware,
// proxyAuthMiddleware, BrokerAuthMiddleware, and AuditableBrokerAuthMiddleware
// refuse to execute any authentication when IsPublicIngressRequest(ctx) is true.
func TestPublicIngress_Layer4AuthHardStops(t *testing.T) {
	t.Run("UnifiedAuthMiddleware rejects protected path without running authenticators", func(t *testing.T) {
		innerCalled := false
		mw := UnifiedAuthMiddleware(AuthConfig{
			ProxyAuthenticator: panicProxyAuth{},
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			innerCalled = true
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "https://public.example.com/api/v1/agents", nil)
		req = req.WithContext(withPublicIngressContext(req.Context()))
		req.Header.Set("Authorization", "Bearer scion_dev_fake")
		req.Header.Set("X-Test-Proxy-JWT", "forged")
		req.Header.Set("X-Scion-Agent-Token", "forged")
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.False(t, innerCalled)
	})

	t.Run("UnifiedAuthMiddleware passes POST /api/v1/hooks/{id} with AuthTypeSignedURL and zero identity", func(t *testing.T) {
		var gotIdentity Identity
		var gotAuthType string
		mw := UnifiedAuthMiddleware(AuthConfig{
			ProxyAuthenticator: panicProxyAuth{},
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotIdentity = GetIdentityFromContext(r.Context())
			gotAuthType = requestAuthType(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://public.example.com/api/v1/hooks/11111111-1111-4111-8111-111111111111", nil)
		req = req.WithContext(withPublicIngressContext(req.Context()))
		req.Header.Set("Authorization", "Bearer scion_pat_should_not_run")
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Nil(t, gotIdentity)
		assert.Equal(t, AuthTypeSignedURL, gotAuthType)
	})

	t.Run("proxyAuthMiddleware skips proxy auth and session lookup", func(t *testing.T) {
		ws := &WebServer{
			config: WebServerConfig{
				AuthMode:           "proxy",
				ProxyAuthenticator: panicProxyAuth{},
			},
		}
		var sawUser *webSessionUser
		mw := ws.proxyAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawUser = getWebSessionUser(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "https://public.example.com/projects", nil)
		req = req.WithContext(withPublicIngressContext(req.Context()))
		req.Header.Set("X-Test-Proxy-JWT", "forged")
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Nil(t, sawUser)
	})

	t.Run("BrokerAuthMiddleware and AuditableBrokerAuthMiddleware skip HMAC auth", func(t *testing.T) {
		svc := &BrokerAuthService{config: BrokerAuthConfig{Enabled: true}}
		for _, tc := range []struct {
			name string
			mw   func(http.Handler) http.Handler
		}{
			{"BrokerAuthMiddleware", BrokerAuthMiddleware(svc)},
			{"AuditableBrokerAuthMiddleware", AuditableBrokerAuthMiddleware(svc, nil, nil)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var sawBroker BrokerIdentity
				h := tc.mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					sawBroker = GetBrokerIdentityFromContext(r.Context())
					w.WriteHeader(http.StatusOK)
				}))
				req := httptest.NewRequest(http.MethodPost, "https://public.example.com/api/v1/hooks/11111111-1111-4111-8111-111111111111", nil)
				req = req.WithContext(withPublicIngressContext(req.Context()))
				req.Header.Set(HeaderBrokerID, "broker-1")
				req.Header.Set(HeaderSignature, "forged")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				assert.Equal(t, http.StatusOK, rec.Code)
				assert.Nil(t, sawBroker)
			})
		}
	})
}

// TestPublicIngress_Option4D_DeniedResponses verifies all 6 normative rules
// of Option 4D (design note §2.4) and Acceptance Criterion 4.
func TestPublicIngress_Option4D_DeniedResponses(t *testing.T) {
	srv := &Server{}
	srv.config.HubEndpoints = &HubEndpoints{Public: "https://hub.example.com"}
	srv.config.PublicIngress = config.PublicIngressConfig{URL: "https://public.example.com"}
	enablePublicIngressExperimentForTest(t, srv, true)

	guarded := srv.HostRoleGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))

	hrefRe := regexp.MustCompile(`<a\s+href="([^"]+)"[^>]*>`)

	t.Run("browser GET to denied path with query drops query and shows single link", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://public.example.com/projects/abc?token=secret", nil)
		req.Host = "public.example.com"
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Empty(t, rec.Header().Get("Location"))
		assert.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"))
		assert.Equal(t, publicIngressDeniedCSP, rec.Header().Get("Content-Security-Policy"))
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

		body := rec.Body.String()
		assert.NotContains(t, body, "token=secret")
		assert.NotContains(t, strings.ToLower(body), "<script")
		assert.NotContains(t, strings.ToLower(body), "http-equiv")
		assert.Contains(t, body, `rel="noopener noreferrer"`)

		matches := hrefRe.FindAllStringSubmatch(body, -1)
		require.Len(t, matches, 1)
		assert.Equal(t, "https://hub.example.com/projects/abc", matches[0][1])
	})

	t.Run("browser HEAD returns 404 HTML headers with empty body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "https://public.example.com/projects/abc", nil)
		req.Host = "public.example.com"
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"))
		assert.Equal(t, publicIngressDeniedCSP, rec.Header().Get("Content-Security-Policy"))
		assert.Empty(t, rec.Body.String())
	})

	t.Run("hostile paths never change link host", func(t *testing.T) {
		longPath := "/" + strings.Repeat("a", 600)
		cases := []struct {
			name string
			path string
		}{
			{"double slash", "//evil.example/x"},
			{"backslash", `/\evil.example`},
			{"encoded double slash", "/%2F%2Fevil.example"},
			{"dotdot traversal", "/..%2f.."},
			{"encoded CRLF", "/%0d%0aSet-Cookie:x=1"},
			{"control char", "/foo%00bar"},
			{"over 512 bytes", longPath},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "https://public.example.com"+tc.path, nil)
				req.Host = "public.example.com"
				req.Header.Set("Accept", "text/html")
				rec := httptest.NewRecorder()
				guarded.ServeHTTP(rec, req)

				assert.Equal(t, http.StatusNotFound, rec.Code)
				matches := hrefRe.FindAllStringSubmatch(rec.Body.String(), -1)
				require.Len(t, matches, 1)
				parsed, err := url.Parse(matches[0][1])
				require.NoError(t, err)
				assert.Equal(t, "https", parsed.Scheme)
				assert.Equal(t, "hub.example.com", parsed.Host)
			})
		}
	})

	t.Run("XSS payload in path is escaped in href and visible text", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://public.example.com/", nil)
		req.URL.Path = `/foo"><script>alert(1)</script>`
		req.Host = "public.example.com"
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		body := rec.Body.String()
		assert.NotContains(t, body, "<script>")
		assert.NotContains(t, body, `"><script>`)
	})

	t.Run("unset public_url renders page without a link", func(t *testing.T) {
		srvNoPub := &Server{}
		srvNoPub.config.HubEndpoints = &HubEndpoints{}
		srvNoPub.config.PublicIngress = config.PublicIngressConfig{URL: "https://public.example.com"}
		enablePublicIngressExperimentForTest(t, srvNoPub, true)

		g := srvNoPub.HostRoleGuard(http.NotFoundHandler())
		req := httptest.NewRequest(http.MethodGet, "https://public.example.com/projects/abc", nil)
		req.Host = "public.example.com"
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.NotContains(t, rec.Body.String(), "<a ")
	})

	t.Run("non-loopback http public_url omits link", func(t *testing.T) {
		srvHTTP := &Server{}
		srvHTTP.config.HubEndpoints = &HubEndpoints{Public: "http://hub.example.com"}
		srvHTTP.config.PublicIngress = config.PublicIngressConfig{URL: "https://public.example.com"}
		enablePublicIngressExperimentForTest(t, srvHTTP, true)

		g := srvHTTP.HostRoleGuard(http.NotFoundHandler())
		req := httptest.NewRequest(http.MethodGet, "https://public.example.com/projects/abc", nil)
		req.Host = "public.example.com"
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.NotContains(t, rec.Body.String(), "<a ")
	})

	t.Run("loopback http public_url renders link", func(t *testing.T) {
		srvLoopback := &Server{}
		srvLoopback.config.HubEndpoints = &HubEndpoints{Public: "http://127.0.0.1:8080"}
		srvLoopback.config.PublicIngress = config.PublicIngressConfig{URL: "https://public.example.com"}
		enablePublicIngressExperimentForTest(t, srvLoopback, true)

		g := srvLoopback.HostRoleGuard(http.NotFoundHandler())
		req := httptest.NewRequest(http.MethodGet, "https://public.example.com/projects/abc?token=secret", nil)
		req.Host = "public.example.com"
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		matches := hrefRe.FindAllStringSubmatch(rec.Body.String(), -1)
		require.Len(t, matches, 1)
		assert.Equal(t, "http://127.0.0.1:8080/projects/abc", matches[0][1])
	})

	t.Run("non-browser and non-GET requests get 404 JSON", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			method string
			accept string
		}{
			{"json accept", http.MethodGet, "application/json"},
			{"empty accept", http.MethodGet, ""},
			{"POST with html accept", http.MethodPost, "text/html"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(tc.method, "https://public.example.com/api/v1/agents", nil)
				req.Host = "public.example.com"
				if tc.accept != "" {
					req.Header.Set("Accept", tc.accept)
				}
				rec := httptest.NewRecorder()
				guarded.ServeHTTP(rec, req)

				assert.Equal(t, http.StatusNotFound, rec.Code)
				assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
				assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
				assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
				assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
				var payload map[string]string
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
				assert.Equal(t, "not_found", payload["error"])
			})
		}
	})
}

func TestPublicIngress_ClassifyContentURLConflict(t *testing.T) {
	c := classifyContentURL(
		contentURLLiveState{URL: "https://public.example.com"},
		"https://hub.example.com",
		"",
		"https://public.example.com",
	)
	assert.Equal(t, ContentURLStatePublicIngressHost, c.state)

	// Different port on same host still conflicts.
	c2 := classifyContentURL(
		contentURLLiveState{URL: "https://public.example.com:8443"},
		"https://hub.example.com",
		"",
		"https://public.example.com",
	)
	assert.Equal(t, ContentURLStatePublicIngressHost, c2.state)
}

func TestPublicIngress_NeverAPIWritableAndHiddenOnGET(t *testing.T) {
	srv := &Server{}
	keys := srv.gateProtectedSettingsKeys([]byte(`{"server":{"hub":{"public_ingress":{"url":"https://public.example.com"}}}}`))
	assert.Contains(t, keys, config.HubPublicIngressKey)

	v1 := &config.V1ServerConfig{
		Hub: &config.V1ServerHubConfig{
			PublicIngress: &config.V1ServerHubPublicIngressConfig{
				URL:                "https://public.example.com",
				DisabledCategories: []string{"oidc"},
			},
		},
	}
	hideNeverShownServerKeys(v1)
	assert.Nil(t, v1.Hub.PublicIngress)
}

func TestPublicIngress_DisabledCategoriesNarrowing(t *testing.T) {
	srv := &Server{}
	srv.config.HubEndpoints = &HubEndpoints{Public: "https://hub.example.com"}
	srv.config.PublicIngress = config.PublicIngressConfig{
		URL:                "https://public.example.com",
		DisabledCategories: []string{config.PublicIngressCategoryOIDC},
	}
	enablePublicIngressExperimentForTest(t, srv, true)

	guarded := srv.HostRoleGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Health still admitted.
	reqHealth := httptest.NewRequest(http.MethodGet, "https://public.example.com/healthz", nil)
	reqHealth.Host = "public.example.com"
	recHealth := httptest.NewRecorder()
	guarded.ServeHTTP(recHealth, reqHealth)
	assert.Equal(t, http.StatusOK, recHealth.Code)

	// OIDC disabled -> 404.
	reqOIDC := httptest.NewRequest(http.MethodGet, "https://public.example.com/.well-known/jwks.json", nil)
	reqOIDC.Host = "public.example.com"
	recOIDC := httptest.NewRecorder()
	guarded.ServeHTTP(recOIDC, reqOIDC)
	assert.Equal(t, http.StatusNotFound, recOIDC.Code)
}

func TestPublicIngress_ExperimentDisabledInactiveAndWarns(t *testing.T) {
	srv := &Server{}
	srv.config.HubEndpoints = &HubEndpoints{Public: "https://hub.example.com"}
	srv.config.PublicIngress = config.PublicIngressConfig{URL: "https://public.example.com"}
	enablePublicIngressExperimentForTest(t, srv, false)

	_, ok := srv.publicIngressRole("https://hub.example.com")
	assert.False(t, ok, "public_ingress role must be inactive when hub.public_ingress is disabled")

	var logBuf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer slog.SetDefault(old)

	srv.WarnPublicIngressNotInEffect()
	assert.Contains(t, logBuf.String(), config.HubPublicIngressURLKey)
	assert.Contains(t, logBuf.String(), experiments.HubPublicIngress)
}

func TestPublicIngress_HostRoleTableCachedPerSnapshot(t *testing.T) {
	srv := &Server{maintenance: NewMaintenanceState(false, "")}
	srv.config.HubEndpoints = &HubEndpoints{Operator: "https://hub.example.com", Public: "https://hub.example.com"}
	srv.config.PublicIngress = config.PublicIngressConfig{URL: "https://public.example.com"}
	enablePublicIngressExperimentForTest(t, srv, true)

	ApplySnapshot(srv, Layer1Snapshot{ContentURL: "https://links.example.net"})

	req := httptest.NewRequest(http.MethodGet, "https://public.example.com/healthz", nil)
	t1 := srv.hostRoleTableFor(req)
	require.NotNil(t, t1)
	t2 := srv.hostRoleTableFor(req)
	assert.Same(t, t1, t2, "consecutive requests with unchanged config and experiment state must reuse cached *hostguard.Table")

	// Updating content_url via ApplySnapshot rebuilds and replaces the cached table.
	ApplySnapshot(srv, Layer1Snapshot{ContentURL: "https://share.example.org"})
	t3 := srv.hostRoleTableFor(req)
	require.NotNil(t, t3)
	assert.NotSame(t, t1, t3, "ApplySnapshot updating content_url must rebuild *hostguard.Table")
	assert.Same(t, t3, srv.hostRoleTableFor(req), "subsequent requests reuse the updated *hostguard.Table")

	// Toggling hub.public_ingress rebuilds the cached table.
	enablePublicIngressExperimentForTest(t, srv, false)
	t4 := srv.hostRoleTableFor(req)
	require.NotNil(t, t4)
	assert.NotSame(t, t3, t4, "toggling hub.public_ingress must rebuild *hostguard.Table")
	_, ok := t4.Lookup("public.example.com")
	assert.False(t, ok, "public_ingress host must not match after experiment is disabled")
	assert.Same(t, t4, srv.hostRoleTableFor(req))
}
