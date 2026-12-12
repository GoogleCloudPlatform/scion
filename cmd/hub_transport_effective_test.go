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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/hubprofile"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stubHubTransportADC(t *testing.T, fn transportauth.ADCSourceConstructor) {
	t.Helper()
	orig := hubsync.HubTransportADCSource
	hubsync.HubTransportADCSource = fn
	t.Cleanup(func() { hubsync.HubTransportADCSource = orig })
}

func clearEffectiveTransportTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, v := range []string{
		"SCION_AUTH_TOKEN", "SCION_HUB_TOKEN", "SCION_DEV_TOKEN", "SCION_DEV_TOKEN_FILE",
		"SCION_AGENT_ID", "SCION_LAUNCH_ID", "SCION_HOST_UID", "SCION_CLI_MODE",
		hubprofile.EnvHubProfile, "SCION_HUB_ENDPOINT", "SCION_HUB_URL",
		transportauth.EnvTransportMode, transportauth.EnvTransportToken,
		transportauth.EnvTransportTokenFile, transportauth.EnvTransportTokenCmd,
		transportauth.EnvTransportSA, transportauth.EnvTransportIAPMethod,
		transportauth.EnvTransportAudience, transportauth.EnvHubOIDCAudience,
		transportauth.EnvMetadataMode,
	} {
		t.Setenv(v, "")
	}
}

// TestHubClientAndAuthSourceForEndpoint_AppliesHubEntryTransport verifies that
// effective-hub REST clients honor hubs.<name>.transport in context.yaml,
// compose with Hub credentials, report hubAuthSourceTransport when no Hub
// credential is sent, and prefer ADC over GCE metadata on GCE.
func TestHubClientAndAuthSourceForEndpoint_AppliesHubEntryTransport(t *testing.T) {
	const endpoint = "https://iap-hub.example.test"

	t.Run("iap transport only reports transport auth source", func(t *testing.T) {
		stubNotOnGCE(t)
		clearEffectiveTransportTestEnv(t)
		stubHubTransportADC(t, func(audience string) (transportauth.TokenSource, error) {
			return staticTransportSource{token: audience + "-tok"}, nil
		})
		require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
			require.NoError(t, c.AddHub("prod", endpoint))
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "iap-aud"}
			c.CurrentHub = "prod"
			return nil
		}))

		rec := &headerRecorder{}
		orig := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = orig })

		c, source, err := hubClientAndAuthSourceForEndpoint(nil, endpoint)
		require.NoError(t, err)
		assert.Equal(t, hubAuthSourceTransport, source)
		_, err = c.Health(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "Bearer iap-aud-tok", rec.proxy)
		assert.Empty(t, rec.bearer)
	})

	t.Run("composes with stored OAuth login", func(t *testing.T) {
		stubNotOnGCE(t)
		clearEffectiveTransportTestEnv(t)
		stubHubTransportADC(t, func(audience string) (transportauth.TokenSource, error) {
			return staticTransportSource{token: audience + "-tok"}, nil
		})
		require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
			require.NoError(t, c.AddHub("prod", endpoint))
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "iap-aud"}
			c.CurrentHub = "prod"
			return nil
		}))
		require.NoError(t, credentials.Store(endpoint, &credentials.TokenResponse{AccessToken: "oauth-tok", ExpiresIn: time.Hour}))

		rec := &headerRecorder{}
		orig := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = orig })

		c, source, err := hubClientAndAuthSourceForEndpoint(nil, endpoint)
		require.NoError(t, err)
		assert.Equal(t, hubAuthSourceStoredLogin, source)
		_, err = c.Health(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "Bearer iap-aud-tok", rec.proxy)
		assert.Equal(t, "Bearer oauth-tok", rec.bearer)
	})

	t.Run("prefers ADC over GCE metadata on GCE", func(t *testing.T) {
		clearEffectiveTransportTestEnv(t)
		origGCE := transportauth.IsOnGCEFunc
		transportauth.IsOnGCEFunc = func() bool { return true }
		t.Cleanup(func() { transportauth.IsOnGCEFunc = origGCE })

		stubHubTransportADC(t, func(audience string) (transportauth.TokenSource, error) {
			return staticTransportSource{token: "human-adc-tok"}, nil
		})
		require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
			require.NoError(t, c.AddHub("prod", endpoint))
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "iap-aud"}
			c.CurrentHub = "prod"
			return nil
		}))

		rec := &headerRecorder{}
		orig := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = orig })

		c, _, err := hubClientAndAuthSourceForEndpoint(nil, endpoint)
		require.NoError(t, err)
		_, err = c.Health(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "Bearer human-adc-tok", rec.proxy)
	})
}

// TestHubAuthLoginFlow_AppliesHubEntryTransport verifies that
// 'scion hub auth login' (via hubAuthLoginFlow) sends the transport header
// configured in hubs.<name>.transport for the effective hub.
func TestHubAuthLoginFlow_AppliesHubEntryTransport(t *testing.T) {
	stubNotOnGCE(t)
	clearEffectiveTransportTestEnv(t)
	stubHubTransportADC(t, func(audience string) (transportauth.TokenSource, error) {
		return staticTransportSource{token: audience + "-login-tok"}, nil
	})

	var gotProxyHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProxyHeader = r.Header.Get("Proxy-Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		require.NoError(t, c.AddHub("local-iap", srv.URL))
		c.Hubs["local-iap"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "login-iap-aud"}
		c.CurrentHub = "local-iap"
		return nil
	}))

	cmd := &cobra.Command{}
	cmd.Flags().Bool("no-browser", true, "")
	require.NoError(t, cmd.Flags().Set("no-browser", "true"))
	cmd.SetContext(context.Background())

	// hubAuthLoginFlow will hit the device-flow endpoint and fail on 401,
	// which is enough to verify the transport header reached the server.
	_, err := hubAuthLoginFlow(cmd, srv.URL, "google")
	require.Error(t, err)
	assert.Equal(t, "Bearer login-iap-aud-login-tok", gotProxyHeader)
}

// TestUseLoginClientOptions_EffectiveHubAppliesEntryTransport verifies that
// useLoginClientOptions defers effective-hub transport resolution to
// hubAuthLoginFlow (avoiding duplicate resolution) and that passing those
// options to hubAuthLoginFlow sends hubs.<name>.transport.
func TestUseLoginClientOptions_EffectiveHubAppliesEntryTransport(t *testing.T) {
	setupRegistryTest(t)
	stubNotOnGCE(t)
	stubHubTransportADC(t, func(audience string) (transportauth.TokenSource, error) {
		return staticTransportSource{token: audience + "-use-tok"}, nil
	})

	var gotProxyHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProxyHeader = r.Header.Get("Proxy-Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		require.NoError(t, c.AddHub("prod", srv.URL))
		c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "use-iap-aud"}
		c.CurrentHub = "prod"
		return nil
	}))
	require.NoError(t, resolveInvocationTarget(findCommand(t, "use"), ModeHuman))

	opts, err := useLoginClientOptions(srv.URL)
	require.NoError(t, err)
	assert.Empty(t, opts, "effective hub should defer transport resolution to hubAuthLoginFlow")

	cmd := &cobra.Command{}
	cmd.Flags().Bool("no-browser", true, "")
	require.NoError(t, cmd.Flags().Set("no-browser", "true"))
	cmd.SetContext(context.Background())

	_, err = hubAuthLoginFlow(cmd, srv.URL, "google", opts...)
	require.Error(t, err)
	assert.Equal(t, "Bearer use-iap-aud-use-tok", gotProxyHeader)
}

// TestHubRespondsAndAccepts_EffectiveHubAppliesEntryTransport verifies that
// hubResponds(endpoint, false) and hubAccepts(endpoint, token, false) apply
// hubs.<name>.transport on the non-fan-out (effective-hub) branch.
func TestHubRespondsAndAccepts_EffectiveHubAppliesEntryTransport(t *testing.T) {
	const endpoint = "https://effective-health.example.test"

	t.Run("hubResponds", func(t *testing.T) {
		stubNotOnGCE(t)
		clearEffectiveTransportTestEnv(t)
		stubHubTransportADC(t, func(audience string) (transportauth.TokenSource, error) {
			return staticTransportSource{token: audience + "-health-tok"}, nil
		})
		require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
			require.NoError(t, c.AddHub("prod", endpoint))
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "health-aud"}
			c.CurrentHub = "prod"
			return nil
		}))

		rec := &headerRecorder{}
		orig := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = orig })

		require.NoError(t, hubResponds(endpoint, false))
		assert.Equal(t, "Bearer health-aud-health-tok", rec.proxy)
	})

	t.Run("hubAccepts", func(t *testing.T) {
		stubNotOnGCE(t)
		clearEffectiveTransportTestEnv(t)
		stubHubTransportADC(t, func(audience string) (transportauth.TokenSource, error) {
			return staticTransportSource{token: audience + "-accepts-tok"}, nil
		})
		require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
			require.NoError(t, c.AddHub("prod", endpoint))
			c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "accepts-aud"}
			c.CurrentHub = "prod"
			return nil
		}))

		rec := &headerRecorder{}
		orig := http.DefaultTransport
		http.DefaultTransport = rec
		t.Cleanup(func() { http.DefaultTransport = orig })

		accepted, ok := hubAccepts(endpoint, "user-tok", false)
		assert.True(t, ok)
		assert.True(t, accepted)
		assert.Equal(t, "Bearer accepts-aud-accepts-tok", rec.proxy)
		assert.Equal(t, "Bearer user-tok", rec.bearer)
	})
}

// TestFetchHubAgents_AppliesHubEntryTransport verifies that shell completion's
// fetchHubAgents attaches hubs.<name>.transport for the effective hub.
func TestFetchHubAgents_AppliesHubEntryTransport(t *testing.T) {
	stubNotOnGCE(t)
	clearEffectiveTransportTestEnv(t)
	stubHubTransportADC(t, func(audience string) (transportauth.TokenSource, error) {
		return staticTransportSource{token: audience + "-comp-tok"}, nil
	})

	const endpoint = "https://effective-comp.example.test"
	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		require.NoError(t, c.AddHub("prod", endpoint))
		c.Hubs["prod"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "comp-aud"}
		c.CurrentHub = "prod"
		return nil
	}))

	rec := &headerRecorder{}
	orig := http.DefaultTransport
	http.DefaultTransport = rec
	t.Cleanup(func() { http.DefaultTransport = orig })

	_, err := fetchHubAgents(context.Background(), endpoint, &config.Settings{})
	require.NoError(t, err)
	assert.Equal(t, "Bearer comp-aud-comp-tok", rec.proxy)
}

// TestFanOutTransport_PrefersADCOverMetadataOnGCE verifies that fanOutTransport
// prefers ADC over GCE metadata on GCE, and returns an actionable error rather
// than silently falling back to GCE metadata when ADC fails (e.g. authorized_user).
func TestFanOutTransport_PrefersADCOverMetadataOnGCE(t *testing.T) {
	setupRegistryTest(t)
	origGCE, origADC := transportauth.IsOnGCEFunc, fanOutADCSource
	t.Cleanup(func() { transportauth.IsOnGCEFunc, fanOutADCSource = origGCE, origADC })
	transportauth.IsOnGCEFunc = func() bool { return true }
	t.Setenv(transportauth.EnvMetadataMode, "")

	const endpoint = "https://fanout-iap.example.test"
	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		require.NoError(t, c.AddHub("iap", endpoint))
		c.Hubs["iap"].Transport = &config.HubTransportConfig{Mode: "iap", Audience: "fanout-aud"}
		return nil
	}))

	// ADC succeeds -> uses ADC, not MetadataSource.
	fanOutADCSource = func(audience string) (transportauth.TokenSource, error) {
		return staticTransportSource{token: "fanout-adc-tok"}, nil
	}
	src, mode, err := fanOutTransport(endpoint)
	require.NoError(t, err)
	assert.Equal(t, transportauth.HeaderProxyAuthorization, mode)
	tok, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, "fanout-adc-tok", tok)

	// ADC fails with authorized_user on GCE (metadata not redirected) ->
	// must NOT silently fall back to MetadataSource.
	fanOutADCSource = func(audience string) (transportauth.TokenSource, error) {
		return nil, fmt.Errorf(`ADC not available: idtoken: unsupported credentials type: "authorized_user"`)
	}
	src, _, err = fanOutTransport(endpoint)
	require.Error(t, err)
	assert.Nil(t, src, "must not silently fall back to MetadataSource on GCE when ADC fails")
	assert.Contains(t, err.Error(), "authorized_user")
	assert.Contains(t, err.Error(), "--impersonate-service-account")
}
