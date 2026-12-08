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

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockHubAuthService struct {
	providersResp         *hubclient.AuthProvidersResponse
	providersErr          error
	requestDeviceCodeFunc func(ctx context.Context, provider string) (*hubclient.DeviceCodeResponse, error)
	pollDeviceTokenFunc   func(ctx context.Context, deviceCode, provider string) (*hubclient.DeviceTokenPollResponse, error)
	requestedProviders    []string
	polledProviders       []string
	federationTokenResp   *hubclient.FederationTokenResponse
	federationTokenErr    error
	federationTokenReqs   []hubclient.FederationTokenRequest
}

type mockHubAuthNotImplementedError struct{}

func (mockHubAuthNotImplementedError) Error() string {
	return "not implemented"
}

func (m *mockHubAuthService) Login(ctx context.Context, req *hubclient.LoginRequest) (*hubclient.LoginResponse, error) {
	return nil, mockHubAuthNotImplementedError{}
}
func (m *mockHubAuthService) Logout(ctx context.Context) error {
	return mockHubAuthNotImplementedError{}
}
func (m *mockHubAuthService) Refresh(ctx context.Context, refreshToken string) (*hubclient.TokenResponse, error) {
	return nil, mockHubAuthNotImplementedError{}
}
func (m *mockHubAuthService) FederationToken(ctx context.Context, req *hubclient.FederationTokenRequest) (*hubclient.FederationTokenResponse, error) {
	m.federationTokenReqs = append(m.federationTokenReqs, *req)
	if m.federationTokenResp == nil && m.federationTokenErr == nil {
		return nil, mockHubAuthNotImplementedError{}
	}
	return m.federationTokenResp, m.federationTokenErr
}
func (m *mockHubAuthService) Me(ctx context.Context) (*hubclient.User, error) {
	return nil, mockHubAuthNotImplementedError{}
}
func (m *mockHubAuthService) GetAuthProviders(ctx context.Context, clientType string) (*hubclient.AuthProvidersResponse, error) {
	return m.providersResp, m.providersErr
}
func (m *mockHubAuthService) GetAuthURL(ctx context.Context, callbackURL, state, provider string) (*hubclient.AuthURLResponse, error) {
	return nil, mockHubAuthNotImplementedError{}
}
func (m *mockHubAuthService) ExchangeCode(ctx context.Context, code, callbackURL, provider string) (*hubclient.CLITokenResponse, error) {
	return nil, mockHubAuthNotImplementedError{}
}
func (m *mockHubAuthService) RequestDeviceCode(ctx context.Context, provider string) (*hubclient.DeviceCodeResponse, error) {
	m.requestedProviders = append(m.requestedProviders, provider)
	if m.requestDeviceCodeFunc != nil {
		return m.requestDeviceCodeFunc(ctx, provider)
	}
	return nil, mockHubAuthNotImplementedError{}
}
func (m *mockHubAuthService) PollDeviceToken(ctx context.Context, deviceCode, provider string) (*hubclient.DeviceTokenPollResponse, error) {
	m.polledProviders = append(m.polledProviders, provider)
	if m.pollDeviceTokenFunc != nil {
		return m.pollDeviceTokenFunc(ctx, deviceCode, provider)
	}
	return nil, mockHubAuthNotImplementedError{}
}

func TestResolveHubAuthProvider_ExplicitProvider(t *testing.T) {
	t.Parallel()

	authSvc := &mockHubAuthService{}
	got, err := resolveHubAuthProvider(context.Background(), authSvc, hubclient.OAuthClientTypeDevice, "GitHub")
	if err != nil {
		t.Fatalf("resolveHubAuthProvider returned error: %v", err)
	}
	if got != "github" {
		t.Fatalf("resolveHubAuthProvider = %q, want github", got)
	}
}

func TestResolveHubAuthProvider_InvalidExplicitProvider(t *testing.T) {
	t.Parallel()

	authSvc := &mockHubAuthService{}
	_, err := resolveHubAuthProvider(context.Background(), authSvc, hubclient.OAuthClientTypeCLI, "gitlab")
	if err == nil {
		t.Fatal("expected error for invalid provider")
	}
	if !strings.Contains(err.Error(), "must be one of google, github") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveHubAuthProvider_AutoSelectSingleProvider(t *testing.T) {
	t.Parallel()

	authSvc := &mockHubAuthService{
		providersResp: &hubclient.AuthProvidersResponse{
			ClientType: string(hubclient.OAuthClientTypeDevice),
			Providers:  []string{"github"},
		},
	}

	got, err := resolveHubAuthProvider(context.Background(), authSvc, hubclient.OAuthClientTypeDevice, "")
	if err != nil {
		t.Fatalf("resolveHubAuthProvider returned error: %v", err)
	}
	if got != "github" {
		t.Fatalf("resolveHubAuthProvider = %q, want github", got)
	}
}

func TestResolveHubAuthProvider_MultipleProviders(t *testing.T) {
	t.Parallel()

	authSvc := &mockHubAuthService{
		providersResp: &hubclient.AuthProvidersResponse{
			ClientType: string(hubclient.OAuthClientTypeCLI),
			Providers:  hubclient.OAuthProviderOrder(),
		},
	}

	_, err := resolveHubAuthProvider(context.Background(), authSvc, hubclient.OAuthClientTypeCLI, "")
	if err == nil {
		t.Fatal("expected error for multiple providers")
	}
	if !strings.Contains(err.Error(), "--provider") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveHubAuthProvider_NoProviders(t *testing.T) {
	t.Parallel()

	authSvc := &mockHubAuthService{
		providersResp: &hubclient.AuthProvidersResponse{
			ClientType: string(hubclient.OAuthClientTypeDevice),
			Providers:  []string{},
		},
	}

	_, err := resolveHubAuthProvider(context.Background(), authSvc, hubclient.OAuthClientTypeDevice, "")
	if err == nil {
		t.Fatal("expected error when no providers are configured")
	}
	if !strings.Contains(err.Error(), "no OAuth providers configured") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveExplicitDeviceFlowProvider_ImplicitProviderSkipsResolution(t *testing.T) {
	t.Parallel()

	authSvc := &mockHubAuthService{
		providersResp: &hubclient.AuthProvidersResponse{
			ClientType: string(hubclient.OAuthClientTypeDevice),
			Providers:  hubclient.OAuthProviderOrder(),
		},
	}

	got, err := resolveExplicitDeviceFlowProvider(context.Background(), authSvc, "")
	if err != nil {
		t.Fatalf("resolveExplicitDeviceFlowProvider returned error: %v", err)
	}
	if got != "" {
		t.Fatalf("resolveExplicitDeviceFlowProvider = %q, want empty string", got)
	}
}

func TestResolveExplicitDeviceFlowProvider_ExplicitProviderUsesValidation(t *testing.T) {
	t.Parallel()

	authSvc := &mockHubAuthService{}

	got, err := resolveExplicitDeviceFlowProvider(context.Background(), authSvc, "GitHub")
	if err != nil {
		t.Fatalf("resolveExplicitDeviceFlowProvider returned error: %v", err)
	}
	if got != "github" {
		t.Fatalf("resolveExplicitDeviceFlowProvider = %q, want github", got)
	}
}

func TestNewDeviceFlowAuth_ImplicitProviderUsesFallbackPath(t *testing.T) {
	t.Parallel()

	authSvc := &mockHubAuthService{
		requestDeviceCodeFunc: func(ctx context.Context, provider string) (*hubclient.DeviceCodeResponse, error) {
			if provider == "google" {
				return nil, &apiclient.APIError{
					StatusCode: 400,
					Code:       apiclient.ErrCodeValidationError,
					Message:    "OAuth provider not configured for device flow: google",
				}
			}
			if provider == "github" {
				return &hubclient.DeviceCodeResponse{
					DeviceCode:      "github-device-code",
					UserCode:        "GH-1234",
					VerificationURL: "https://github.com/login/device",
					ExpiresIn:       300,
					Interval:        1,
				}, nil
			}
			return nil, fmt.Errorf("unexpected provider: %s", provider)
		},
		pollDeviceTokenFunc: func(ctx context.Context, deviceCode, provider string) (*hubclient.DeviceTokenPollResponse, error) {
			if provider != "github" {
				return nil, fmt.Errorf("expected github provider during polling, got %s", provider)
			}
			return &hubclient.DeviceTokenPollResponse{
				AccessToken: "github-access-token",
				ExpiresIn:   3600,
			}, nil
		},
	}

	deviceAuth := newDeviceFlowAuth(authSvc, "")

	resp, err := deviceAuth.Authenticate(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.AccessToken != "github-access-token" {
		t.Fatalf("expected github access token, got %q", resp.AccessToken)
	}
	if got, want := len(authSvc.requestedProviders), 2; got != want {
		t.Fatalf("expected %d provider attempts, got %d (%v)", want, got, authSvc.requestedProviders)
	}
	if authSvc.requestedProviders[0] != "google" || authSvc.requestedProviders[1] != "github" {
		t.Fatalf("expected provider fallback google -> github, got %v", authSvc.requestedProviders)
	}
	if got, want := len(authSvc.polledProviders), 1; got != want {
		t.Fatalf("expected %d poll provider, got %d (%v)", want, got, authSvc.polledProviders)
	}
	if authSvc.polledProviders[0] != "github" {
		t.Fatalf("expected github polling provider, got %v", authSvc.polledProviders)
	}
}

// The login result goes to the writer given, the command's output, and the
// credential is stored.
func TestStoreTokenAndPrintResult_WritesToOut(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var out bytes.Buffer
	stdout, _ := captureStdoutStderr(t, func() {
		require.NoError(t, storeTokenAndPrintResult(&out, "https://hub.example.com", &hubclient.CLITokenResponse{
			AccessToken: "tok",
			ExpiresIn:   3600,
			User:        &hubclient.User{Email: "alice@example.com", DisplayName: "Alice", Role: "member"},
		}))
	})
	assert.Equal(t, "\nAuthentication successful!\nLogged in as: Alice (alice@example.com) [member]\n", out.String())
	assert.Empty(t, stdout, "nothing on the process's stdout")
	cred, err := credentials.Load("https://hub.example.com")
	require.NoError(t, err)
	assert.Equal(t, "tok", cred.AccessToken)
}

func TestFetchHubCallbackBranding(t *testing.T) {
	t.Run("fetches branded settings and resolves Hub-origin logo URLs", func(t *testing.T) {
		var srvURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/settings/public" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"branding": {
					"name": "Acme Cloud",
					"attribution": "shown",
					"corners": "square",
					"fontSans": "ibm-plex-sans",
					"logoLight": "/brand/logo-light?v=12345678",
					"logoDark": "%s/brand/logo-dark?v=87654321",
					"light": {"bg": "#fafaf9", "surface": "#ffffff", "text": "#292524", "text_muted": "#78716c", "border": "#e7e5e4", "primary": "#0f766e"},
					"dark": {"bg": "#0c0a09", "surface": "#1c1917", "text": "#f5f5f4", "text_muted": "#a8a29e", "border": "#44403c", "primary": "#2dd4bf"}
				}
			}`, srvURL)
		}))
		defer srv.Close()
		srvURL = srv.URL

		got := fetchHubCallbackBranding(context.Background(), srv.URL)
		require.NotNil(t, got)
		assert.Equal(t, "Acme Cloud", got.Name)
		assert.Equal(t, "shown", got.Attribution)
		assert.Equal(t, "square", got.Corners)
		assert.Equal(t, "ibm-plex-sans", got.FontSans)
		assert.Equal(t, srv.URL+"/brand/logo-light?v=12345678", got.LogoLight)
		assert.Equal(t, srv.URL+"/brand/logo-dark?v=87654321", got.LogoDark)
		assert.Equal(t, "#0f766e", got.Light.Accent)
		assert.Equal(t, "#2dd4bf", got.Dark.Accent)
	})

	t.Run("strips cross-origin logo URLs while preserving Hub branding", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"branding": {
					"name": "Acme Cloud",
					"logoLight": "https://cdn.example.com/light.svg",
					"logoDark": "//evil.example.com/dark.svg"
				}
			}`))
		}))
		defer srv.Close()

		got := fetchHubCallbackBranding(context.Background(), srv.URL)
		require.NotNil(t, got)
		assert.Equal(t, "Acme Cloud", got.Name)
		assert.Empty(t, got.LogoLight)
		assert.Empty(t, got.LogoDark)
	})

	t.Run("follows a single same-origin redirect and refuses a second redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/settings/public":
				http.Redirect(w, r, "/v2/settings/public", http.StatusFound)
			case "/v2/settings/public":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"branding": {"name": "Redirected Acme", "logoLight": "/brand/logo.svg"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		got := fetchHubCallbackBranding(context.Background(), srv.URL)
		require.NotNil(t, got)
		assert.Equal(t, "Redirected Acme", got.Name)
		assert.Equal(t, srv.URL+"/brand/logo.svg", got.LogoLight)

		twoHopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/settings/public":
				http.Redirect(w, r, "/hop1", http.StatusFound)
			case "/hop1":
				http.Redirect(w, r, "/hop2", http.StatusFound)
			case "/hop2":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"branding": {"name": "Too Many Hops"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer twoHopSrv.Close()

		assert.Nil(t, fetchHubCallbackBranding(context.Background(), twoHopSrv.URL))
	})

	t.Run("refuses cross-origin redirects and falls back to nil", func(t *testing.T) {
		var externalHits atomic.Int32
		externalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			externalHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"branding": {"name": "Evil Hub"}}`))
		}))
		defer externalSrv.Close()

		// Different port on the same loopback host is cross-origin.
		portRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, externalSrv.URL+"/api/v1/settings/public", http.StatusFound)
		}))
		defer portRedirectSrv.Close()

		assert.Nil(t, fetchHubCallbackBranding(context.Background(), portRedirectSrv.URL))
		assert.Zero(t, externalHits.Load(), "cross-origin redirect target must not be contacted")

		// Different host (127.0.0.1 -> localhost on same port) is cross-origin.
		var hostTargetHits atomic.Int32
		var hostRedirectSrv *httptest.Server
		hostRedirectSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/target" {
				hostTargetHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"branding": {"name": "Host Mismatch"}}`))
				return
			}
			u, err := url.Parse(hostRedirectSrv.URL)
			require.NoError(t, err)
			http.Redirect(w, r, fmt.Sprintf("http://localhost:%s/target", u.Port()), http.StatusFound)
		}))
		defer hostRedirectSrv.Close()

		assert.Nil(t, fetchHubCallbackBranding(context.Background(), hostRedirectSrv.URL))
		assert.Zero(t, hostTargetHits.Load(), "cross-host redirect target must not be contacted")

		// Scheme change (http -> https) is cross-origin.
		var schemeRedirectSrv *httptest.Server
		schemeRedirectSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, err := url.Parse(schemeRedirectSrv.URL)
			require.NoError(t, err)
			http.Redirect(w, r, fmt.Sprintf("https://%s/api/v1/settings/public", u.Host), http.StatusMovedPermanently)
		}))
		defer schemeRedirectSrv.Close()

		assert.Nil(t, fetchHubCallbackBranding(context.Background(), schemeRedirectSrv.URL))

		// Non-HTTP scheme redirect is refused.
		fileRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		}))
		defer fileRedirectSrv.Close()

		assert.Nil(t, fetchHubCallbackBranding(context.Background(), fileRedirectSrv.URL))
	})

	t.Run("returns nil for invalid or non-HTTP hub URLs", func(t *testing.T) {
		assert.Nil(t, fetchHubCallbackBranding(context.Background(), ""))
		assert.Nil(t, fetchHubCallbackBranding(context.Background(), "ftp://hub.example.com"))
		assert.Nil(t, fetchHubCallbackBranding(context.Background(), "://bad-url"))
	})

	t.Run("returns nil when branding is omitted or server errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"telemetryEnabled": false}`))
		}))
		defer srv.Close()
		assert.Nil(t, fetchHubCallbackBranding(context.Background(), srv.URL))

		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer errSrv.Close()
		assert.Nil(t, fetchHubCallbackBranding(context.Background(), errSrv.URL))
	})

	t.Run("falls back to nil on canceled context", func(t *testing.T) {
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer slowSrv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		assert.Nil(t, fetchHubCallbackBranding(ctx, slowSrv.URL))
	})
}

func TestCallbackOriginAndLogoResolution(t *testing.T) {
	hubURL, err := url.Parse("https://hub.example.com")
	require.NoError(t, err)
	hubOrigin, ok := callbackOriginOf(hubURL)
	require.True(t, ok)

	originCases := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "exact match", raw: "https://hub.example.com/api/v1/settings/public", want: true},
		{name: "explicit default https port", raw: "https://hub.example.com:443/v2", want: true},
		{name: "case-insensitive scheme and host", raw: "HTTPS://HUB.EXAMPLE.COM:443/v2", want: true},
		{name: "scheme downgrade", raw: "http://hub.example.com/v2", want: false},
		{name: "http on port 443", raw: "http://hub.example.com:443/v2", want: false},
		{name: "different port", raw: "https://hub.example.com:8443/v2", want: false},
		{name: "different host", raw: "https://evil.example.com/v2", want: false},
		{name: "userinfo rejected", raw: "https://user@hub.example.com/v2", want: false},
		{name: "non-http scheme", raw: "ftp://hub.example.com/v2", want: false},
	}
	for _, tc := range originCases {
		t.Run("origin/"+tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.raw)
			require.NoError(t, err)
			assert.Equal(t, tc.want, sameCallbackOrigin(u, hubOrigin))
		})
	}

	httpURL, err := url.Parse("http://[::1]")
	require.NoError(t, err)
	httpOrigin, ok := callbackOriginOf(httpURL)
	require.True(t, ok)
	uIPv6Default, err := url.Parse("http://[::1]:80/brand/logo.svg")
	require.NoError(t, err)
	assert.True(t, sameCallbackOrigin(uIPv6Default, httpOrigin))

	logoCases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: ""},
		{name: "relative path", raw: "/brand/logo.svg?v=1", want: "https://hub.example.com/brand/logo.svg?v=1"},
		{name: "same-origin absolute", raw: "https://hub.example.com/brand/logo.svg", want: "https://hub.example.com/brand/logo.svg"},
		{name: "same-origin explicit default port", raw: "https://hub.example.com:443/brand/logo.svg", want: "https://hub.example.com:443/brand/logo.svg"},
		{name: "cross-origin host", raw: "https://cdn.example.com/logo.svg", want: ""},
		{name: "cross-origin port", raw: "https://hub.example.com:8443/logo.svg", want: ""},
		{name: "scheme downgrade", raw: "http://hub.example.com/logo.svg", want: ""},
		{name: "protocol-relative", raw: "//cdn.example.com/logo.svg", want: ""},
		{name: "userinfo", raw: "https://user@hub.example.com/logo.svg", want: ""},
		{name: "data URI", raw: "data:image/svg+xml;base64,PHN2Zz4=", want: ""},
	}
	for _, tc := range logoCases {
		t.Run("logo/"+tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveCallbackLogoURL("https://hub.example.com", hubOrigin, tc.raw))
		})
	}
}
