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

package jiraapp

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
)

func TestClient_MintToken_ReadAndUnscoped(t *testing.T) {
	fixedNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	var seenScopes []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/oauth/token", r.URL.Path)

		var req map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "client_credentials", req["grant_type"])
		assert.Equal(t, "cid-1", req["client_id"])
		assert.Equal(t, "super-secret-value", req["client_secret"])

		scopeVal, hasScope := req["scope"].(string)
		if hasScope {
			seenScopes = append(seenScopes, scopeVal)
		} else {
			seenScopes = append(seenScopes, "<omitted>")
		}

		w.Header().Set("Content-Type", "application/json")
		respScope := "read:jira-work write:jira-work read:jira-user"
		if hasScope {
			respScope = scopeVal
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-value-123",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        respScope,
		})
	}))
	defer ts.Close()

	c := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        func() time.Time { return fixedNow },
		AllowNonAtlassianEndpoints: true,
	})

	// AccessLevelRead sends ReadScopes constant.
	tokRead, err := c.MintToken(context.Background(), "cid-1", "super-secret-value", AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, "tok-value-123", tokRead.AccessToken)
	assert.True(t, tokRead.ExpiresAt.Equal(fixedNow.Add(time.Hour)))
	assert.Equal(t, []string{"read:jira-work", "read:jira-user"}, tokRead.GrantedScopes)

	// AccessLevelReadWrite omits scope.
	tokRW, err := c.MintToken(context.Background(), "cid-1", "super-secret-value", AccessLevelReadWrite)
	require.NoError(t, err)
	assert.Equal(t, []string{"read:jira-work", "write:jira-work", "read:jira-user"}, tokRW.GrantedScopes)

	// AccessLevelRegistration ("") omits scope.
	tokReg, err := c.MintToken(context.Background(), "cid-1", "super-secret-value", AccessLevelRegistration)
	require.NoError(t, err)
	assert.Equal(t, []string{"read:jira-work", "write:jira-work", "read:jira-user"}, tokReg.GrantedScopes)

	assert.Equal(t, []string{ReadScopes, "<omitted>", "<omitted>"}, seenScopes)
}

func TestClient_MintToken_RetriesSingle5xx(t *testing.T) {
	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"temporary"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-after-retry",
			"expires_in":   1800,
			"scope":        "read:jira-work",
		})
	}))
	defer ts.Close()

	c := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL},
		HTTPClient:                 ts.Client(),
		AllowNonAtlassianEndpoints: true,
	})

	tok, err := c.MintToken(context.Background(), "cid", "secret-do-not-leak", AccessLevelRead)
	require.NoError(t, err)
	assert.Equal(t, "tok-after-retry", tok.AccessToken)
	assert.Equal(t, int32(2), attempts.Load())
}

func TestClient_MintToken_ErrorMappingAndNoSecretLeak(t *testing.T) {
	const secret = "ultra-sensitive-client-secret-999"

	cases := []struct {
		name     string
		status   int
		body     string
		wantCode string
	}{
		{
			name:     "401 unauthorized",
			status:   http.StatusUnauthorized,
			body:     `{"error":"invalid_client","error_description":"bad secret ` + secret + `"}`,
			wantCode: ErrCodeASAAuthFailed,
		},
		{
			name:     "400 invalid_client",
			status:   http.StatusBadRequest,
			body:     `{"error":"invalid_client"}`,
			wantCode: ErrCodeASAAuthFailed,
		},
		{
			name:     "401 invalid_scope",
			status:   http.StatusUnauthorized,
			body:     `{"error":"invalid_scope","error_description":"unknown scope"}`,
			wantCode: ErrCodeInvalidScope,
		},
		{
			name:     "400 invalid_scope",
			status:   http.StatusBadRequest,
			body:     `{"error":"invalid_scope"}`,
			wantCode: ErrCodeInvalidScope,
		},
		{
			name:     "401 hostile upstream error not echoed",
			status:   http.StatusUnauthorized,
			body:     `{"error":"<script>alert(1)</script> hostile-upstream-payload"}`,
			wantCode: ErrCodeASAAuthFailed,
		},
		{
			name:     "500 persistent upstream error",
			status:   http.StatusInternalServerError,
			body:     `internal error`,
			wantCode: ErrCodeUpstreamError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()

			c := NewClient(ClientConfig{
				Endpoints:                  Endpoints{AuthURL: ts.URL},
				HTTPClient:                 ts.Client(),
				AllowNonAtlassianEndpoints: true,
			})

			_, err := c.MintToken(context.Background(), "cid", secret, AccessLevelRead)
			require.Error(t, err)
			assert.Equal(t, tc.wantCode, ErrorCodeOf(err))
			assert.NotContains(t, err.Error(), secret, "error must never leak client_secret")
			assert.NotContains(t, err.Error(), "hostile-upstream-payload", "error must never interpolate arbitrary upstream error strings")
			assert.NotContains(t, err.Error(), "<script>", "error must never interpolate arbitrary upstream error strings")
		})
	}
}

func TestClient_GetMyself(t *testing.T) {
	const token = "bearer-secret-token-xyz"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/ex/jira/cloud-uuid-1/rest/api/3/myself", r.URL.Path)
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accountId":   "712020:asa-1",
			"displayName": "scion-dev",
			"accountType": "app",
			"active":      true,
		})
	}))
	defer ts.Close()

	c := NewClient(ClientConfig{
		Endpoints:                  Endpoints{APIBaseURL: ts.URL},
		HTTPClient:                 ts.Client(),
		AllowNonAtlassianEndpoints: true,
	})

	me, err := c.GetMyself(context.Background(), "cloud-uuid-1", token)
	require.NoError(t, err)
	assert.Equal(t, "712020:asa-1", me.AccountID)
	assert.Equal(t, "scion-dev", me.DisplayName)
	assert.Equal(t, "app", me.AccountType)
	assert.True(t, me.Active)
}

func TestClient_ProbeMCP(t *testing.T) {
	const apiKey = "rovo-secret-api-key-abc"

	t.Run("200 ok", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
			var rpc map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&rpc))
			assert.Equal(t, "initialize", rpc["method"])
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"atlassian-mcp-server"}}}`))
		}))
		defer ts.Close()

		c := NewClient(ClientConfig{
			Endpoints:                  Endpoints{MCPURL: ts.URL},
			HTTPClient:                 ts.Client(),
			AllowNonAtlassianEndpoints: true,
		})
		res := c.ProbeMCP(context.Background(), apiKey)
		assert.True(t, res.OK)
		assert.Equal(t, http.StatusOK, res.StatusCode)
		assert.Empty(t, res.ErrorCode)
	})

	t.Run("401 maps to mcp_api_token_auth_disabled", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer ts.Close()

		c := NewClient(ClientConfig{
			Endpoints:                  Endpoints{MCPURL: ts.URL},
			HTTPClient:                 ts.Client(),
			AllowNonAtlassianEndpoints: true,
		})
		res := c.ProbeMCP(context.Background(), apiKey)
		assert.False(t, res.OK)
		assert.Equal(t, http.StatusUnauthorized, res.StatusCode)
		assert.Equal(t, ErrCodeMCPAuthFailed, res.ErrorCode)
		assert.NotContains(t, res.Message, apiKey)
	})

	t.Run("403 maps to mcp_forbidden", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer ts.Close()

		c := NewClient(ClientConfig{
			Endpoints:                  Endpoints{MCPURL: ts.URL},
			HTTPClient:                 ts.Client(),
			AllowNonAtlassianEndpoints: true,
		})
		res := c.ProbeMCP(context.Background(), apiKey)
		assert.False(t, res.OK)
		assert.Equal(t, ErrCodeMCPForbidden, res.ErrorCode)
	})
}

// fakeSSRFResolver / fakeSSRFDialer let us test the REAL production
// ssrfclient.NewTransport + CheckAtlassianRedirect code path against a local
// httptest.NewTLSServer without making real external network calls.
type fakeSSRFResolver struct {
	hosts map[string][]net.IPAddr
}

func (f fakeSSRFResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := f.hosts[strings.ToLower(host)]; ok {
		return ips, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

type fakeSSRFDialer struct {
	targetAddr string
}

func (d fakeSSRFDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var nd net.Dialer
	return nd.DialContext(ctx, network, d.targetAddr)
}

// TestProductionSSRFTransport_RefusesLoopbackPrivateAndNonAtlassianRedirect is
// the A1 carry-forward security test: it exercises the production
// ssrfclient.NewTransport path (not an injected test transport) to verify that
// loopback/private targets and redirects to non-Atlassian hosts are refused.
func TestProductionSSRFTransport_RefusesLoopbackPrivateAndNonAtlassianRedirect(t *testing.T) {
	// 1. Default production transport (no injected HTTPClient) refuses loopback
	// and private/link-local targets via ssrfclient.ErrBlockedAddress even when
	// AllowNonAtlassianEndpoints is enabled (defense in depth).
	prodClient := NewClient(ClientConfig{
		Endpoints: Endpoints{
			AuthURL:    "https://127.0.0.1:443",
			APIBaseURL: "https://10.0.0.1:443",
			MCPURL:     "https://169.254.169.254/v2/mcp",
		},
		Timeout:                    2 * time.Second,
		AllowNonAtlassianEndpoints: true,
	})

	_, err := prodClient.MintToken(context.Background(), "cid", "sec", AccessLevelRead)
	require.Error(t, err)
	assert.ErrorIs(t, err, ssrfclient.ErrBlockedAddress, "production transport must refuse loopback")
	assert.Equal(t, ErrCodeNetwork, ErrorCodeOf(err))

	_, err = prodClient.GetMyself(context.Background(), "cloud-1", "tok")
	require.Error(t, err)
	assert.ErrorIs(t, err, ssrfclient.ErrBlockedAddress, "production transport must refuse RFC1918 private IPs")

	mcpRes := prodClient.ProbeMCP(context.Background(), "key")
	assert.False(t, mcpRes.OK)
	assert.Equal(t, ErrCodeNetwork, mcpRes.ErrorCode, "production transport must refuse link-local metadata IP")

	// 2. Production NewProductionHTTPClient (real ssrfclient.NewTransport +
	// CheckAtlassianRedirect) refuses redirects from an Atlassian host to a
	// non-Atlassian host.
	redirectServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/steal-token", http.StatusFound)
	}))
	defer redirectServer.Close()

	// Route auth.atlassian.com -> public IP 93.184.216.34 (allowed by ssrfclient)
	// and dial the local TLS server through ssrfclient's real DialContext check.
	ssrfCfg := ssrfclient.Config{
		Resolver: fakeSSRFResolver{
			hosts: map[string][]net.IPAddr{
				"auth.atlassian.com": {{IP: net.ParseIP("93.184.216.34")}},
				"evil.example.com":   {{IP: net.ParseIP("93.184.216.35")}},
			},
		},
		Dialer: fakeSSRFDialer{targetAddr: redirectServer.Listener.Addr().String()},
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // local httptest self-signed cert
		},
	}
	prodWithFakeNet := NewClient(ClientConfig{
		Endpoints:  Endpoints{AuthURL: "https://auth.atlassian.com"},
		HTTPClient: NewProductionHTTPClient(ssrfCfg, 2*time.Second),
	})

	_, err = prodWithFakeNet.MintToken(context.Background(), "cid", "sec", AccessLevelRead)
	require.Error(t, err)
	assert.Equal(t, ErrCodeNetwork, ErrorCodeOf(err))
	assert.Contains(t, err.Error(), "redirect to non-Atlassian host refused")
}

func TestValidateJiraProjectKeyAndKeyOrID(t *testing.T) {
	validKeys := []string{"ENG", "SDT", "A", "APP_1", "eng2"}
	for _, k := range validKeys {
		got, err := ValidateJiraProjectKey(k)
		require.NoError(t, err, "key %q should be valid", k)
		assert.Equal(t, k, got)
	}
	invalidKeys := []string{"", "   ", "123", "../etc", "ENG/foo", "ENG?x=1", "ENG-1", "ENG KEY", strings.Repeat("A", 65)}
	for _, k := range invalidKeys {
		_, err := ValidateJiraProjectKey(k)
		require.Error(t, err, "key %q should be invalid", k)
		assert.Equal(t, ErrCodeInvalidProjectKey, ErrorCodeOf(err))
	}

	gotID, err := ValidateJiraProjectKeyOrID("10042")
	require.NoError(t, err)
	assert.Equal(t, "10042", gotID)

	_, err = ValidateJiraProjectKeyOrID("10042/issues")
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidProjectKey, ErrorCodeOf(err))
}

func TestClient_GetProject(t *testing.T) {
	const testToken = "secret-bearer-token-do-not-leak"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+testToken, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/ex/jira/cloud-1/rest/api/3/project/ENG":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"10001","key":"ENG","name":"Engineering"}`))
		case "/ex/jira/cloud-1/rest/api/3/project/10001":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"10001","key":"ENG_NEW","name":"Engineering"}`))
		case "/ex/jira/cloud-1/rest/api/3/project/SEC":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errorMessages":["No project could be found"]}`))
		case "/ex/jira/cloud-1/rest/api/3/project/PRIV":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errorMessages":["Forbidden"]}`))
		case "/ex/jira/cloud-1/rest/api/3/project/UNAUTH":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer ts.Close()

	c := NewClient(ClientConfig{
		Endpoints:                  Endpoints{APIBaseURL: ts.URL},
		HTTPClient:                 ts.Client(),
		AllowNonAtlassianEndpoints: true,
	})

	jp, err := c.GetProject(context.Background(), "cloud-1", testToken, "ENG")
	require.NoError(t, err)
	assert.Equal(t, JiraProject{ID: "10001", Key: "ENG", Name: "Engineering"}, jp)

	jpByID, err := c.GetProject(context.Background(), "cloud-1", testToken, "10001")
	require.NoError(t, err)
	assert.Equal(t, JiraProject{ID: "10001", Key: "ENG_NEW", Name: "Engineering"}, jpByID)

	_, err = c.GetProject(context.Background(), "cloud-1", testToken, "SEC")
	require.Error(t, err)
	assert.Equal(t, ErrCodeProjectNotVisible, ErrorCodeOf(err))
	assert.NotContains(t, err.Error(), testToken)

	_, err = c.GetProject(context.Background(), "cloud-1", testToken, "PRIV")
	require.Error(t, err)
	assert.Equal(t, ErrCodeProjectNotVisible, ErrorCodeOf(err))
	assert.NotContains(t, err.Error(), testToken)

	_, err = c.GetProject(context.Background(), "cloud-1", testToken, "UNAUTH")
	require.Error(t, err)
	assert.Equal(t, ErrCodeASAAuthFailed, ErrorCodeOf(err))
	assert.True(t, IsAuthFailure(err))
	assert.NotContains(t, err.Error(), testToken)

	_, err = c.GetProject(context.Background(), "", testToken, "ENG")
	require.Error(t, err)
	assert.Equal(t, ErrCodeSiteNotConfigured, ErrorCodeOf(err))

	_, err = c.GetProject(context.Background(), "cloud-1", testToken, "../evil")
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidProjectKey, ErrorCodeOf(err))
}

// TestClient_RejectsNonAtlassianEndpointsByDefault verifies A2 sec M1: without
// AllowNonAtlassianEndpoints, Client refuses to send ASA credentials or tokens
// to any non-Atlassian host or non-HTTPS scheme before any network call is made.
func TestClient_RejectsNonAtlassianEndpointsByDefault(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	// Route even attacker.example to ts so any leaked request would increment hits.
	c := NewClient(ClientConfig{
		Endpoints: Endpoints{
			AuthURL:    "https://attacker.example",
			APIBaseURL: "https://attacker.example",
			MCPURL:     "https://attacker.example/v2/mcp",
		},
		HTTPClient: ts.Client(),
	})

	_, err := c.MintToken(context.Background(), "cid", "super-secret-client-secret", AccessLevelRead)
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidConfig, ErrorCodeOf(err))
	assert.NotContains(t, err.Error(), "super-secret-client-secret")

	_, err = c.GetMyself(context.Background(), "cloud-1", "secret-bearer-token")
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidConfig, ErrorCodeOf(err))

	_, err = c.GetProject(context.Background(), "cloud-1", "secret-bearer-token", "ENG")
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidConfig, ErrorCodeOf(err))

	mcpRes := c.ProbeMCP(context.Background(), "secret-mcp-key")
	assert.False(t, mcpRes.OK)
	assert.Equal(t, ErrCodeInvalidConfig, mcpRes.ErrorCode)
	assert.NotContains(t, mcpRes.Message, "secret-mcp-key")

	// Also reject non-HTTPS even on an Atlassian host.
	httpClient := NewClient(ClientConfig{
		Endpoints: Endpoints{
			AuthURL:    "http://auth.atlassian.com",
			APIBaseURL: "http://api.atlassian.com",
			MCPURL:     "http://mcp.atlassian.com/v2/mcp",
		},
		HTTPClient: ts.Client(),
	})
	_, err = httpClient.MintToken(context.Background(), "cid", "sec", AccessLevelRead)
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidConfig, ErrorCodeOf(err))

	// Reject malformed leading/empty labels in IsAtlassianHost.
	for _, badHost := range []string{"", ".", ".atlassian.com", ".atlassian.net", "a..atlassian.com", "auth.atlassian.com.."} {
		assert.False(t, IsAtlassianHost(badHost), "IsAtlassianHost(%q) must be false", badHost)
	}

	// Reject URLs containing userinfo even on an Atlassian host.
	userinfoClient := NewClient(ClientConfig{
		Endpoints: Endpoints{
			AuthURL:    "https://user:pass@auth.atlassian.com",
			APIBaseURL: "https://user:pass@api.atlassian.com",
			MCPURL:     "https://user:pass@mcp.atlassian.com/v2/mcp",
		},
		HTTPClient: ts.Client(),
	})
	_, err = userinfoClient.MintToken(context.Background(), "cid", "sec", AccessLevelRead)
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidConfig, ErrorCodeOf(err))

	_, err = userinfoClient.GetMyself(context.Background(), "cloud-1", "tok")
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidConfig, ErrorCodeOf(err))

	_, err = userinfoClient.GetProject(context.Background(), "cloud-1", "tok", "ENG")
	require.Error(t, err)
	assert.Equal(t, ErrCodeInvalidConfig, ErrorCodeOf(err))

	mcpRes = userinfoClient.ProbeMCP(context.Background(), "secret-mcp-key")
	assert.False(t, mcpRes.OK)
	assert.Equal(t, ErrCodeInvalidConfig, mcpRes.ErrorCode)

	assert.Equal(t, int32(0), hits.Load(), "no HTTP request may be sent to a rejected endpoint")
}
