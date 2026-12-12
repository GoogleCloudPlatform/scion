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

package hubsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

type staticTransportTokenSource struct {
	token string
}

func (s staticTransportTokenSource) Token() (string, error)     { return s.token, nil }
func (s staticTransportTokenSource) SetToken(string, time.Time) {}
func (s staticTransportTokenSource) Expiry() time.Time          { return time.Time{} }

type recordingRoundTripper struct {
	authHeader       string
	proxyHeader      string
	serverlessHeader string
	agentHeader      string
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.authHeader = req.Header.Get("Authorization")
	r.proxyHeader = req.Header.Get("Proxy-Authorization")
	r.serverlessHeader = req.Header.Get("X-Serverless-Authorization")
	r.agentHeader = req.Header.Get("X-Scion-Agent-Token")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"status":"healthy"}`)),
		Request:    req,
	}, nil
}

func clearHubSyncAuthEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, v := range []string{
		"SCION_AUTH_TOKEN", "SCION_HUB_TOKEN", "SCION_DEV_TOKEN", "SCION_DEV_TOKEN_FILE",
		"SCION_AGENT_ID", "SCION_LAUNCH_ID", "SCION_HOST_UID", "SCION_CLI_MODE",
		"SCION_HUB_ENDPOINT", "SCION_HUB_URL",
		transportauth.EnvTransportMode, transportauth.EnvTransportToken,
		transportauth.EnvTransportTokenFile, transportauth.EnvTransportTokenCmd,
		transportauth.EnvTransportSA, transportauth.EnvTransportIAPMethod,
		transportauth.EnvTransportAudience, transportauth.EnvHubOIDCAudience,
		transportauth.EnvMetadataMode,
	} {
		t.Setenv(v, "")
	}
}

func TestCreateHubClient_AppliesHubEntryTransport(t *testing.T) {
	const endpoint = "https://hub.example.test"

	origGCE := transportauth.IsOnGCEFunc
	origADC := HubTransportADCSource
	t.Cleanup(func() {
		transportauth.IsOnGCEFunc = origGCE
		HubTransportADCSource = origADC
	})
	transportauth.IsOnGCEFunc = func() bool { return false }

	t.Run("iap mode attaches Proxy-Authorization and composes with OAuth", func(t *testing.T) {
		clearHubSyncAuthEnv(t)
		var gotAudience string
		HubTransportADCSource = func(audience string) (transportauth.TokenSource, error) {
			gotAudience = audience
			return staticTransportTokenSource{token: "adc-iap-tok"}, nil
		}
		if err := config.UpdateCLIContext(func(c *config.CLIContext) error {
			if err := c.AddHub("prod", endpoint); err != nil {
				return err
			}
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "iap-client-id"}
			c.CurrentHub = "prod"
			return nil
		}); err != nil {
			t.Fatalf("UpdateCLIContext: %v", err)
		}
		if err := credentials.Store(endpoint, &credentials.TokenResponse{AccessToken: "oauth-tok", ExpiresIn: time.Hour}); err != nil {
			t.Fatalf("credentials.Store: %v", err)
		}

		rec := &recordingRoundTripper{}
		origRT := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = origRT })

		c, kind, err := createHubClient(nil, endpoint)
		if err != nil {
			t.Fatalf("createHubClient: %v", err)
		}
		if kind != CredentialKindOAuth {
			t.Fatalf("kind = %q, want %q", kind, CredentialKindOAuth)
		}
		if _, err := c.Health(context.Background()); err != nil {
			t.Fatalf("Health: %v", err)
		}
		if gotAudience != "iap-client-id" {
			t.Errorf("ADC audience = %q, want %q", gotAudience, "iap-client-id")
		}
		if rec.proxyHeader != "Bearer adc-iap-tok" {
			t.Errorf("Proxy-Authorization = %q, want %q", rec.proxyHeader, "Bearer adc-iap-tok")
		}
		if rec.authHeader != "Bearer oauth-tok" {
			t.Errorf("Authorization = %q, want %q", rec.authHeader, "Bearer oauth-tok")
		}
	})

	t.Run("cloudrun_invoker mode attaches X-Serverless-Authorization", func(t *testing.T) {
		clearHubSyncAuthEnv(t)
		HubTransportADCSource = func(audience string) (transportauth.TokenSource, error) {
			return staticTransportTokenSource{token: "adc-cr-tok"}, nil
		}
		if err := config.UpdateCLIContext(func(c *config.CLIContext) error {
			if err := c.AddHub("run", endpoint); err != nil {
				return err
			}
			c.Hubs["run"].Transport = &config.HubTransportConfig{Mode: "cloudrun_invoker", Audience: endpoint}
			c.CurrentHub = "run"
			return nil
		}); err != nil {
			t.Fatalf("UpdateCLIContext: %v", err)
		}

		rec := &recordingRoundTripper{}
		origRT := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = origRT })

		c, kind, err := createHubClient(nil, endpoint)
		if err != nil {
			t.Fatalf("createHubClient: %v", err)
		}
		if kind != CredentialKindNone {
			t.Fatalf("kind = %q, want %q", kind, CredentialKindNone)
		}
		if _, err := c.Health(context.Background()); err != nil {
			t.Fatalf("Health: %v", err)
		}
		if rec.serverlessHeader != "Bearer adc-cr-tok" {
			t.Errorf("X-Serverless-Authorization = %q, want %q", rec.serverlessHeader, "Bearer adc-cr-tok")
		}
	})

	t.Run("env transport token takes precedence over context.yaml", func(t *testing.T) {
		clearHubSyncAuthEnv(t)
		adcCalled := false
		HubTransportADCSource = func(audience string) (transportauth.TokenSource, error) {
			adcCalled = true
			return staticTransportTokenSource{token: "adc-tok"}, nil
		}
		if err := config.UpdateCLIContext(func(c *config.CLIContext) error {
			if err := c.AddHub("prod", endpoint); err != nil {
				return err
			}
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "iap-client-id"}
			return nil
		}); err != nil {
			t.Fatalf("UpdateCLIContext: %v", err)
		}
		t.Setenv(transportauth.EnvTransportMode, "iap")
		t.Setenv(transportauth.EnvTransportToken, "env-tok")

		rec := &recordingRoundTripper{}
		origRT := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = origRT })

		c, _, err := createHubClient(nil, endpoint)
		if err != nil {
			t.Fatalf("createHubClient: %v", err)
		}
		if _, err := c.Health(context.Background()); err != nil {
			t.Fatalf("Health: %v", err)
		}
		if adcCalled {
			t.Error("ADC source should not be called when env transport token is set")
		}
		if rec.proxyHeader != "Bearer env-tok" {
			t.Errorf("Proxy-Authorization = %q, want %q", rec.proxyHeader, "Bearer env-tok")
		}
	})

	t.Run("agents ignore context.yaml transport", func(t *testing.T) {
		clearHubSyncAuthEnv(t)
		adcCalled := false
		HubTransportADCSource = func(audience string) (transportauth.TokenSource, error) {
			adcCalled = true
			return staticTransportTokenSource{token: "adc-tok"}, nil
		}
		if err := config.UpdateCLIContext(func(c *config.CLIContext) error {
			if err := c.AddHub("prod", endpoint); err != nil {
				return err
			}
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "iap-client-id"}
			return nil
		}); err != nil {
			t.Fatalf("UpdateCLIContext: %v", err)
		}
		t.Setenv("SCION_HOST_UID", "1000")

		rec := &recordingRoundTripper{}
		origRT := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = origRT })

		c, _, err := createHubClient(nil, endpoint)
		if err != nil {
			t.Fatalf("createHubClient: %v", err)
		}
		if _, err := c.Health(context.Background()); err != nil {
			t.Fatalf("Health: %v", err)
		}
		if adcCalled {
			t.Error("agent process must not read hubs.<name>.transport from context.yaml")
		}
		if rec.proxyHeader != "" {
			t.Errorf("Proxy-Authorization = %q, want empty", rec.proxyHeader)
		}
	})

	t.Run("plaintext non-loopback endpoint refuses before resolving ADC", func(t *testing.T) {
		clearHubSyncAuthEnv(t)
		adcCalled := false
		HubTransportADCSource = func(audience string) (transportauth.TokenSource, error) {
			adcCalled = true
			return staticTransportTokenSource{token: "adc-tok"}, nil
		}
		const plain = "http://hub.example.test"
		if err := config.UpdateCLIContext(func(c *config.CLIContext) error {
			if err := c.AddHub("plain", plain); err != nil {
				return err
			}
			c.Hubs["plain"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "iap-client-id"}
			return nil
		}); err != nil {
			t.Fatalf("UpdateCLIContext: %v", err)
		}

		_, _, err := createHubClient(nil, plain)
		if !errors.Is(err, config.ErrPlaintextNonLoopback) {
			t.Fatalf("error = %v, want ErrPlaintextNonLoopback", err)
		}
		if adcCalled {
			t.Error("ADC source must not be called for a refused plaintext non-loopback endpoint")
		}
	})

	t.Run("prefers ADC over GCE metadata on GCE and does not silently fall back on ADC error", func(t *testing.T) {
		clearHubSyncAuthEnv(t)
		transportauth.IsOnGCEFunc = func() bool { return true }
		if err := config.UpdateCLIContext(func(c *config.CLIContext) error {
			if err := c.AddHub("prod", endpoint); err != nil {
				return err
			}
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "iap-client-id"}
			return nil
		}); err != nil {
			t.Fatalf("UpdateCLIContext: %v", err)
		}

		// ADC succeeds -> uses ADC, not MetadataSource.
		HubTransportADCSource = func(audience string) (transportauth.TokenSource, error) {
			return staticTransportTokenSource{token: "user-adc-tok"}, nil
		}
		src, mode, err := ResolveHubTransport(nil, endpoint)
		if err != nil {
			t.Fatalf("ResolveHubTransport (ADC ok): %v", err)
		}
		if mode != transportauth.HeaderProxyAuthorization {
			t.Fatalf("mode = %v, want HeaderProxyAuthorization", mode)
		}
		tok, err := src.Token()
		if err != nil || tok != "user-adc-tok" {
			t.Fatalf("Token() = %q, %v; want user-adc-tok", tok, err)
		}

		// ADC fails with authorized_user on GCE (metadata not redirected) ->
		// returns error with remediation hint rather than silently falling back to MetadataSource.
		HubTransportADCSource = func(audience string) (transportauth.TokenSource, error) {
			return nil, fmt.Errorf(`ADC not available: idtoken: unsupported credentials type: "authorized_user"`)
		}
		src, _, err = ResolveHubTransport(nil, endpoint)
		if err == nil {
			t.Fatalf("ResolveHubTransport (authorized_user on GCE) succeeded with %T; want error", src)
		}
		if src != nil {
			t.Fatalf("src = %T, want nil on ADC error", src)
		}
		if !strings.Contains(err.Error(), "authorized_user") || !strings.Contains(err.Error(), "--impersonate-service-account") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestSelectHubCredential_PriorityOrderAndSources(t *testing.T) {
	const remote = "https://hub.example.test"
	const local = "http://localhost:8080"

	type setup struct {
		storedLogin, tokenFile, envAuth, envHub, dev, agentID bool
	}
	tests := []struct {
		name       string
		endpoint   string
		setup      setup
		wantKind   CredentialKind
		wantSource string
		wantOpt    bool
	}{
		{"stored login wins", remote, setup{true, true, true, true, true, false}, CredentialKindOAuth, AuthSourceStoredLogin, true},
		{"agent token file wins over env", remote, setup{false, true, true, true, true, false}, CredentialKindAgentToken, AuthSourceAgentTokenFile, true},
		{"SCION_AUTH_TOKEN wins over SCION_HUB_TOKEN", remote, setup{false, false, true, true, true, false}, CredentialKindAgentToken, AuthSourceEnvAuthToken, true},
		{"SCION_HUB_TOKEN wins over dev", remote, setup{false, false, false, true, true, false}, CredentialKindHubToken, AuthSourceEnvHubToken, true},
		{"localhost dev fallback with dev token", local, setup{false, false, false, false, true, false}, CredentialKindDevAuto, AuthSourceDev, true},
		{"localhost dev fallback without dev token", local, setup{}, CredentialKindDevAuto, "", true},
		{"remote without credential", remote, setup{false, false, false, false, true, false}, CredentialKindNone, "", false},
		{"localhost prefers dev over agent token file", local, setup{false, true, false, false, true, false}, CredentialKindDevAuto, AuthSourceDev, true},
		{"localhost hub-managed agent keeps agent token file", local, setup{false, true, false, false, true, true}, CredentialKindAgentToken, AuthSourceAgentTokenFile, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearHubSyncAuthEnv(t)
			home := os.Getenv("HOME")
			if tt.setup.storedLogin {
				if err := credentials.Store(tt.endpoint, &credentials.TokenResponse{AccessToken: "login-tok", ExpiresIn: time.Hour}); err != nil {
					t.Fatalf("credentials.Store: %v", err)
				}
			}
			if tt.setup.tokenFile {
				if err := os.MkdirAll(filepath.Join(home, ".scion"), 0o700); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				if err := os.WriteFile(filepath.Join(home, ".scion", "scion-token"), []byte("file-tok\n"), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			if tt.setup.envAuth {
				t.Setenv("SCION_AUTH_TOKEN", "env-auth-tok")
			}
			if tt.setup.envHub {
				t.Setenv("SCION_HUB_TOKEN", "env-hub-tok")
			}
			if tt.setup.dev {
				t.Setenv("SCION_DEV_TOKEN", "dev-tok")
			}
			if tt.setup.agentID {
				t.Setenv("SCION_AGENT_ID", "agent-1")
			}

			sel := SelectHubCredential(tt.endpoint)
			if sel.Kind != tt.wantKind {
				t.Errorf("Kind = %q, want %q", sel.Kind, tt.wantKind)
			}
			if sel.Source != tt.wantSource {
				t.Errorf("Source = %q, want %q", sel.Source, tt.wantSource)
			}
			if (sel.Option != nil) != tt.wantOpt {
				t.Errorf("Option != nil is %v, want %v", sel.Option != nil, tt.wantOpt)
			}
		})
	}
}

type hubSyncStaticAccess struct{ tok string }

func (a hubSyncStaticAccess) AccessToken() (string, error) { return a.tok, nil }

func TestResolveHubTransport_IAMSignJWTAndCommandHelper(t *testing.T) {
	origAccess := transportauth.DefaultAccessTokenProvider
	transportauth.DefaultAccessTokenProvider = func() (transportauth.AccessTokenProvider, error) {
		return hubSyncStaticAccess{tok: "adc-access"}, nil
	}
	t.Cleanup(func() { transportauth.DefaultAccessTokenProvider = origAccess })

	const endpoint = "https://scion-hub-my-hub-iap-proxy-xyz-uc.a.run.app"

	t.Run("env SCION_TRANSPORT_SA defaults signjwt audience to endpoint", func(t *testing.T) {
		clearHubSyncAuthEnv(t)
		t.Setenv(transportauth.EnvTransportMode, "iap")
		t.Setenv(transportauth.EnvTransportSA, "scion-cli@proj.iam.gserviceaccount.com")

		src, mode, err := ResolveHubTransport(nil, endpoint+"/")
		if err != nil {
			t.Fatalf("ResolveHubTransport: %v", err)
		}
		if mode != transportauth.HeaderProxyAuthorization {
			t.Fatalf("mode = %v, want HeaderProxyAuthorization", mode)
		}
		signSrc, ok := src.(*transportauth.IAMSignJWTSource)
		if !ok {
			t.Fatalf("src = %T, want *transportauth.IAMSignJWTSource", src)
		}
		if signSrc.Audience() != endpoint {
			t.Fatalf("Audience() = %q, want %q", signSrc.Audience(), endpoint)
		}
	})

	t.Run("context.yaml transport service_account and transport_command", func(t *testing.T) {
		clearHubSyncAuthEnv(t)
		if err := config.UpdateCLIContext(func(c *config.CLIContext) error {
			if err := c.AddHub("cr", endpoint); err != nil {
				return err
			}
			c.Hubs["cr"].Transport = &config.HubTransportConfig{
				Mode:           "iap",
				ServiceAccount: "scion-cli@proj.iam.gserviceaccount.com",
			}
			if err := c.AddHub("cmdhub", "https://cmd-hub.example.test"); err != nil {
				return err
			}
			c.Hubs["cmdhub"].Transport = &config.HubTransportConfig{
				Mode:             "iap",
				TransportCommand: "gcloud auth print-identity-token --include-email",
			}
			return nil
		}); err != nil {
			t.Fatalf("UpdateCLIContext: %v", err)
		}

		src, mode, err := ResolveHubTransport(nil, endpoint)
		if err != nil {
			t.Fatalf("ResolveHubTransport(cr): %v", err)
		}
		if mode != transportauth.HeaderProxyAuthorization {
			t.Fatalf("mode = %v, want HeaderProxyAuthorization", mode)
		}
		if _, ok := src.(*transportauth.IAMSignJWTSource); !ok {
			t.Fatalf("src = %T, want *transportauth.IAMSignJWTSource", src)
		}

		cmdSrc, cmdMode, err := ResolveHubTransport(nil, "https://cmd-hub.example.test")
		if err != nil {
			t.Fatalf("ResolveHubTransport(cmdhub): %v", err)
		}
		if cmdMode != transportauth.HeaderProxyAuthorization {
			t.Fatalf("cmdMode = %v, want HeaderProxyAuthorization", cmdMode)
		}
		if _, ok := cmdSrc.(*transportauth.CommandSource); !ok {
			t.Fatalf("cmdSrc = %T, want *transportauth.CommandSource", cmdSrc)
		}
	})
}
