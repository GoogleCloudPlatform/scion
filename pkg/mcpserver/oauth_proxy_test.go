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

package mcpserver

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

type failingTokenSource struct {
	err error
}

func (f failingTokenSource) Token() (string, error) {
	return "", f.err
}

func (f failingTokenSource) Expiry() time.Time {
	return time.Time{}
}

func (f failingTokenSource) SetToken(string, time.Time) {}

type staticTestTokenSource struct {
	tok string
}

func (s staticTestTokenSource) Token() (string, error) {
	return s.tok, nil
}

func (s staticTestTokenSource) Expiry() time.Time {
	return time.Now().Add(time.Hour)
}

func (s staticTestTokenSource) SetToken(string, time.Time) {}

// TestOAuthProxy_EmbeddedAndStandaloneRoutes verifies that all non-browser
// OAuth 2.1 endpoints (/.well-known/oauth-protected-resource, path-scoped PRM,
// /.well-known/oauth-authorization-server, /oauth/token, /oauth/register,
// /oauth/revoke) proxy cleanly over both InProcessTransport (embedded) and
// network transportauth (standalone IAP & Cloud Run invoker) without requiring
// client IAP credentials, while stripping untrusted caller headers and
// preserving Cache-Control: no-store, Pragma: no-cache, and RFC 6749 JSON.
func TestOAuthProxy_EmbeddedAndStandaloneRoutes(t *testing.T) {
	const transportTok = "eyJhbGciOiJSUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.bridge-sig"

	type routeCase struct {
		name        string
		method      string
		clientPath  string
		wantHubPath string
		contentType string
		reqBody     string
		hubStatus   int
		hubRespBody string
		hubHeaders  map[string]string
	}

	routes := []routeCase{
		{
			name:        "prm_root",
			method:      http.MethodGet,
			clientPath:  "/.well-known/oauth-protected-resource",
			wantHubPath: "/api/v1/mcp-oauth/protected-resource-metadata",
			hubStatus:   http.StatusOK,
			hubRespBody: `{"resource":"https://mcp.example.com/custom-mcp","authorization_servers":["https://mcp.example.com"]}`,
			hubHeaders:  map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache"},
		},
		{
			name:        "prm_path_scoped",
			method:      http.MethodGet,
			clientPath:  "/.well-known/oauth-protected-resource/custom-mcp",
			wantHubPath: "/api/v1/mcp-oauth/protected-resource-metadata",
			hubStatus:   http.StatusOK,
			hubRespBody: `{"resource":"https://mcp.example.com/custom-mcp","authorization_servers":["https://mcp.example.com"]}`,
			hubHeaders:  map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache"},
		},
		{
			name:        "as_metadata",
			method:      http.MethodGet,
			clientPath:  "/.well-known/oauth-authorization-server",
			wantHubPath: "/api/v1/mcp-oauth/authorization-server-metadata",
			hubStatus:   http.StatusOK,
			hubRespBody: `{"issuer":"https://mcp.example.com","token_endpoint":"https://mcp.example.com/oauth/token"}`,
			hubHeaders:  map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache"},
		},
		{
			name:        "token_success",
			method:      http.MethodPost,
			clientPath:  "/oauth/token",
			wantHubPath: "/api/v1/mcp-oauth/token",
			contentType: "application/x-www-form-urlencoded",
			reqBody:     "grant_type=authorization_code&code=abc&code_verifier=xyz",
			hubStatus:   http.StatusOK,
			hubRespBody: `{"access_token":"scion_oat_test","token_type":"Bearer","expires_in":3600}`,
			hubHeaders:  map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache"},
		},
		{
			name:        "token_overrides_weak_upstream_cache_headers",
			method:      http.MethodPost,
			clientPath:  "/oauth/token",
			wantHubPath: "/api/v1/mcp-oauth/token",
			contentType: "application/x-www-form-urlencoded",
			reqBody:     "grant_type=authorization_code&code=abc&code_verifier=xyz",
			hubStatus:   http.StatusOK,
			hubRespBody: `{"access_token":"scion_oat_test","token_type":"Bearer","expires_in":3600}`,
			hubHeaders:  map[string]string{"Cache-Control": "public, max-age=3600", "Pragma": "cache"},
		},
		{
			name:        "token_rfc6749_400_error",
			method:      http.MethodPost,
			clientPath:  "/oauth/token",
			wantHubPath: "/api/v1/mcp-oauth/token",
			contentType: "application/x-www-form-urlencoded",
			reqBody:     "grant_type=authorization_code&code=bad",
			hubStatus:   http.StatusBadRequest,
			hubRespBody: `{"error":"invalid_grant","error_description":"authorization code is invalid or expired"}`,
			hubHeaders:  map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache"},
		},
		{
			name:        "token_rfc6749_401_json_passes_through",
			method:      http.MethodPost,
			clientPath:  "/oauth/token",
			wantHubPath: "/api/v1/mcp-oauth/token",
			contentType: "application/x-www-form-urlencoded",
			reqBody:     "grant_type=authorization_code&client_id=bad",
			hubStatus:   http.StatusUnauthorized,
			hubRespBody: `{"error":"invalid_client","error_description":"unknown client_id"}`,
			hubHeaders:  map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache"},
		},
		{
			name:        "register_dcr",
			method:      http.MethodPost,
			clientPath:  "/oauth/register",
			wantHubPath: "/api/v1/mcp-oauth/register",
			contentType: "application/json",
			reqBody:     `{"client_name":"Claude","redirect_uris":["https://claude.ai/api/mcp/auth_callback"],"token_endpoint_auth_method":"none"}`,
			hubStatus:   http.StatusCreated,
			hubRespBody: `{"client_id":"scion_dcr_123","token_endpoint_auth_method":"none"}`,
			hubHeaders:  map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache"},
		},
		{
			name:        "register_rate_limit_preserves_retry_after",
			method:      http.MethodPost,
			clientPath:  "/oauth/register",
			wantHubPath: "/api/v1/mcp-oauth/register",
			contentType: "application/json",
			reqBody:     `{"client_name":"Spam"}`,
			hubStatus:   http.StatusTooManyRequests,
			hubRespBody: `{"error":"invalid_request","error_description":"rate limit exceeded"}`,
			hubHeaders:  map[string]string{"Retry-After": "42"},
		},
		{
			name:        "revoke_rfc7009",
			method:      http.MethodPost,
			clientPath:  "/oauth/revoke",
			wantHubPath: "/api/v1/mcp-oauth/revoke",
			contentType: "application/x-www-form-urlencoded",
			reqBody:     "token=scion_ort_abc&client_id=scion-test",
			hubStatus:   http.StatusOK,
			hubRespBody: `{}`,
			hubHeaders:  map[string]string{"Cache-Control": "no-store", "Pragma": "no-cache"},
		},
	}

	modes := []struct {
		name              string
		embedded          bool
		transportAuthMode transportauth.HeaderMode
		wantAuthHeader    string
	}{
		{
			name:     "embedded_inprocess",
			embedded: true,
		},
		{
			name:              "standalone_iap",
			embedded:          false,
			transportAuthMode: transportauth.HeaderProxyAuthorization,
			wantAuthHeader:    "Proxy-Authorization",
		},
		{
			name:              "standalone_cloudrun_invoker",
			embedded:          false,
			transportAuthMode: transportauth.HeaderServerlessAuthorization,
			wantAuthHeader:    "X-Serverless-Authorization",
		},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range routes {
				t.Run(tc.name, func(t *testing.T) {
					var mu sync.Mutex
					var gotMethod, gotPath, gotBody string
					var gotHeaders http.Header

					hubHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, _ := io.ReadAll(r.Body)
						mu.Lock()
						gotMethod = r.Method
						gotPath = r.URL.Path
						gotBody = string(body)
						gotHeaders = r.Header.Clone()
						mu.Unlock()

						// Simulate an IAP-protected Hub rejecting requests without the bridge transport header.
						if mode.wantAuthHeader != "" && r.Header.Get(mode.wantAuthHeader) != "Bearer "+transportTok {
							w.Header().Set("Content-Type", "text/html; charset=utf-8")
							w.WriteHeader(http.StatusUnauthorized)
							_, _ = io.WriteString(w, "<html><body>IAP credentials required</body></html>")
							return
						}

						w.Header().Set("Content-Type", "application/json")
						for k, v := range tc.hubHeaders {
							w.Header().Set(k, v)
						}
						w.WriteHeader(tc.hubStatus)
						_, _ = io.WriteString(w, tc.hubRespBody)
					})

					var backendOpts BackendOptions
					if mode.embedded {
						backendOpts = BackendOptions{
							Transport:            &InProcessTransport{Handler: hubHandler},
							DisableTransportAuth: true,
						}
					} else {
						fakeHub := httptest.NewServer(hubHandler)
						defer fakeHub.Close()
						backendOpts = BackendOptions{
							HubBaseURL:           fakeHub.URL,
							Transport:            fakeHub.Client().Transport,
							DisableTransportAuth: false,
							TransportAuthSource:  staticTestTokenSource{tok: transportTok},
							TransportAuthMode:    mode.transportAuthMode,
						}
					}

					srv, err := New(Options{
						Path:    "/custom-mcp",
						Backend: NewBackend(backendOpts),
					})
					if err != nil {
						t.Fatalf("New: %v", err)
					}
					mcpTS := httptest.NewServer(srv.Handler())
					defer mcpTS.Close()

					req, err := http.NewRequest(tc.method, mcpTS.URL+tc.clientPath, strings.NewReader(tc.reqBody))
					if err != nil {
						t.Fatalf("NewRequest: %v", err)
					}
					if tc.contentType != "" {
						req.Header.Set("Content-Type", tc.contentType)
					}
					req.Header.Set("Accept", "application/json")
					// Untrusted caller headers that must never reach the Hub.
					req.Header.Set("Cookie", "scion_sess=caller-secret")
					req.Header.Set("Authorization", "Bearer caller-should-not-leak")
					req.Header.Set("X-Goog-Iap-Jwt-Assertion", "eyJ.caller-iap.sig")
					req.Header.Set("Proxy-Authorization", "Bearer caller-proxy-auth")
					req.Header.Set("X-Serverless-Authorization", "Bearer caller-run-auth")
					req.Header.Set("X-Custom-Untrusted", "drop-me")

					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatalf("Do: %v", err)
					}
					respBody, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()

					if resp.StatusCode != tc.hubStatus {
						t.Fatalf("status = %d (%s), want %d", resp.StatusCode, string(respBody), tc.hubStatus)
					}
					if strings.TrimSpace(string(respBody)) != tc.hubRespBody {
						t.Fatalf("body = %q, want %q", string(respBody), tc.hubRespBody)
					}
					if gotCC := resp.Header.Get("Cache-Control"); gotCC != "no-store" {
						t.Errorf("Cache-Control = %q, want no-store", gotCC)
					}
					if gotPragma := resp.Header.Get("Pragma"); gotPragma != "no-cache" {
						t.Errorf("Pragma = %q, want no-cache", gotPragma)
					}
					if wantRA, ok := tc.hubHeaders["Retry-After"]; ok {
						if gotRA := resp.Header.Get("Retry-After"); gotRA != wantRA {
							t.Errorf("Retry-After = %q, want %q", gotRA, wantRA)
						}
					}

					mu.Lock()
					defer mu.Unlock()
					if gotMethod != tc.method {
						t.Errorf("Hub method = %q, want %q", gotMethod, tc.method)
					}
					if gotPath != tc.wantHubPath {
						t.Errorf("Hub path = %q, want %q", gotPath, tc.wantHubPath)
					}
					if gotBody != tc.reqBody {
						t.Errorf("Hub body = %q, want %q", gotBody, tc.reqBody)
					}
					if gotHeaders.Get(HeaderScionClient) != ClientHeaderValue {
						t.Errorf("Hub %s = %q, want %q", HeaderScionClient, gotHeaders.Get(HeaderScionClient), ClientHeaderValue)
					}
					if gotHeaders.Get("Cookie") != "" {
						t.Errorf("Cookie leaked to Hub: %q", gotHeaders.Get("Cookie"))
					}
					if gotHeaders.Get("Authorization") != "" {
						t.Errorf("caller Authorization leaked to Hub: %q", gotHeaders.Get("Authorization"))
					}
					if gotHeaders.Get("X-Goog-Iap-Jwt-Assertion") != "" {
						t.Errorf("X-Goog-Iap-Jwt-Assertion leaked to Hub: %q", gotHeaders.Get("X-Goog-Iap-Jwt-Assertion"))
					}
					if gotHeaders.Get("X-Custom-Untrusted") != "" {
						t.Errorf("X-Custom-Untrusted leaked to Hub: %q", gotHeaders.Get("X-Custom-Untrusted"))
					}
					if mode.wantAuthHeader != "" {
						if got := gotHeaders.Get(mode.wantAuthHeader); got != "Bearer "+transportTok {
							t.Errorf("Hub %s = %q, want %q", mode.wantAuthHeader, got, "Bearer "+transportTok)
						}
					} else {
						if gotHeaders.Get("Proxy-Authorization") != "" {
							t.Errorf("Proxy-Authorization leaked in embedded mode: %q", gotHeaders.Get("Proxy-Authorization"))
						}
						if gotHeaders.Get("X-Serverless-Authorization") != "" {
							t.Errorf("X-Serverless-Authorization leaked in embedded mode: %q", gotHeaders.Get("X-Serverless-Authorization"))
						}
					}
				})
			}
		})
	}
}

// TestOAuthProxy_UpstreamAuthFailedReturns503 verifies that non-JSON 401/403
// responses from an upstream proxy (IAP or Cloud Run invoker) as well as local
// bridge transport credential failures return 503 upstream_auth_failed with
// Cache-Control: no-store and without WWW-Authenticate.
func TestOAuthProxy_UpstreamAuthFailedReturns503(t *testing.T) {
	t.Run("upstream_iap_html_401", func(t *testing.T) {
		fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "<html><body>Invalid IAP credentials</body></html>")
		}))
		defer fakeHub.Close()

		srv, err := New(Options{
			Backend: NewBackend(BackendOptions{
				HubBaseURL:           fakeHub.URL,
				Transport:            fakeHub.Client().Transport,
				DisableTransportAuth: true,
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		mcpTS := httptest.NewServer(srv.Handler())
		defer mcpTS.Close()

		for _, path := range []string{
			"/.well-known/oauth-protected-resource",
			"/.well-known/oauth-authorization-server",
			"/oauth/token",
			"/oauth/register",
			"/oauth/revoke",
		} {
			method := http.MethodGet
			if strings.HasPrefix(path, "/oauth/") {
				method = http.MethodPost
			}
			req, _ := http.NewRequest(method, mcpTS.URL+path, nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			var errBody map[string]string
			_ = json.NewDecoder(resp.Body).Decode(&errBody)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("%s %s: status = %d, want 503", method, path, resp.StatusCode)
			}
			if errBody["error"] != "upstream_auth_failed" {
				t.Fatalf("%s %s: error = %q, want upstream_auth_failed", method, path, errBody["error"])
			}
			if resp.Header.Get("WWW-Authenticate") != "" {
				t.Fatalf("%s %s: unexpected WWW-Authenticate = %q", method, path, resp.Header.Get("WWW-Authenticate"))
			}
			if resp.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("%s %s: Cache-Control = %q, want no-store", method, path, resp.Header.Get("Cache-Control"))
			}
		}
	})

	t.Run("upstream_cloudrun_invoker_text_403", func(t *testing.T) {
		fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "Your client does not have permission to get URL /api/v1/mcp-oauth/token")
		}))
		defer fakeHub.Close()

		srv, err := New(Options{
			Backend: NewBackend(BackendOptions{
				HubBaseURL:           fakeHub.URL,
				Transport:            fakeHub.Client().Transport,
				DisableTransportAuth: true,
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		mcpTS := httptest.NewServer(srv.Handler())
		defer mcpTS.Close()

		resp, err := http.Post(mcpTS.URL+"/oauth/token", "application/x-www-form-urlencoded", strings.NewReader("grant_type=authorization_code"))
		if err != nil {
			t.Fatalf("POST /oauth/token: %v", err)
		}
		var errBody map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", resp.StatusCode)
		}
		if errBody["error"] != "upstream_auth_failed" {
			t.Fatalf("error = %q, want upstream_auth_failed", errBody["error"])
		}
		if resp.Header.Get("WWW-Authenticate") != "" {
			t.Fatalf("unexpected WWW-Authenticate = %q", resp.Header.Get("WWW-Authenticate"))
		}
	})

	t.Run("local_transport_token_source_failure", func(t *testing.T) {
		srv, err := New(Options{
			Backend: NewBackend(BackendOptions{
				HubBaseURL:           "http://127.0.0.1:1",
				DisableTransportAuth: false,
				TransportAuthSource:  failingTokenSource{err: errors.New("metadata server unreachable")},
				TransportAuthMode:    transportauth.HeaderProxyAuthorization,
			}),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		mcpTS := httptest.NewServer(srv.Handler())
		defer mcpTS.Close()

		resp, err := http.Post(mcpTS.URL+"/oauth/token", "application/x-www-form-urlencoded", strings.NewReader("grant_type=authorization_code"))
		if err != nil {
			t.Fatalf("POST /oauth/token: %v", err)
		}
		var errBody map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", resp.StatusCode)
		}
		if errBody["error"] != "upstream_auth_failed" {
			t.Fatalf("error = %q, want upstream_auth_failed", errBody["error"])
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
		}
	})
}

func TestStandaloneUnauthenticatedChallenge_IncludesResourceMetadataViaPRMProbe(t *testing.T) {
	for _, tc := range []struct {
		name             string
		prmStatus        int
		wantResourceMeta bool
	}{
		{name: "oauth_enabled_200", prmStatus: http.StatusOK, wantResourceMeta: true},
		{name: "oauth_disabled_404", prmStatus: http.StatusNotFound, wantResourceMeta: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/mcp-oauth/protected-resource-metadata" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.prmStatus)
					if tc.prmStatus == http.StatusOK {
						_, _ = w.Write([]byte(`{"resource":"https://mcp.example.com/mcp"}`))
					}
					return
				}
				http.NotFound(w, r)
			}))
			defer hubTS.Close()

			// Standalone backend (no ExpCheck): ExperimentEnabled fails closed on empty cred.
			backend := NewBackend(BackendOptions{
				HubBaseURL:           hubTS.URL,
				DisableTransportAuth: true,
			})
			srv, err := New(Options{
				Backend:   backend,
				Path:      "/mcp",
				PublicURL: "https://mcp.example.com/mcp",
			})
			if err != nil {
				t.Fatalf("mcpserver.New: %v", err)
			}
			mcpTS := httptest.NewServer(srv.Handler())
			defer mcpTS.Close()

			resp, err := http.Post(mcpTS.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			if err != nil {
				t.Fatalf("POST /mcp: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", resp.StatusCode)
			}
			wwwAuth := resp.Header.Get("WWW-Authenticate")
			wantSub := `resource_metadata="https://mcp.example.com/.well-known/oauth-protected-resource/mcp"`
			if tc.wantResourceMeta && !strings.Contains(wwwAuth, wantSub) {
				t.Fatalf("WWW-Authenticate = %q, want substring %q", wwwAuth, wantSub)
			}
			if !tc.wantResourceMeta && strings.Contains(wwwAuth, "resource_metadata=") {
				t.Fatalf("WWW-Authenticate = %q, must not include resource_metadata when disabled", wwwAuth)
			}
		})
	}
}
