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
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubprofile"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

func TestHubIAPCmdHelperProcess(t *testing.T) {
	if os.Getenv("SCION_TEST_CMD_IAP_HELPER") != "1" {
		return
	}
	_, _ = fmt.Fprintln(os.Stdout, "cli-helper-iap-token")
	os.Exit(0)
}

type cmdStaticAccessProvider struct{ tok string }

func (p cmdStaticAccessProvider) AccessToken() (string, error) { return p.tok, nil }

func stubCmdDefaultAccessProvider(t *testing.T, tok string) {
	t.Helper()
	orig := transportauth.DefaultAccessTokenProvider
	transportauth.DefaultAccessTokenProvider = func() (transportauth.AccessTokenProvider, error) {
		return cmdStaticAccessProvider{tok: tok}, nil
	}
	t.Cleanup(func() { transportauth.DefaultAccessTokenProvider = orig })
}

func resetHubAddTransportFlags(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		hubAddTransport = ""
		hubAddTransportSA = ""
		hubAddTransportAudience = ""
		hubAddIAPMethod = ""
		hubAddTokenCmd = ""
		hubAddUse = false
	})
}

func resetHubProfileAddIAPFlags(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		hubProfileAddEndpoint = ""
		hubProfileAddTransport = hubprofile.TransportIAP
		hubProfileAddIAPMethod = ""
		hubProfileAddIAPAudience = ""
		hubProfileAddSA = ""
		hubProfileAddTokenCmd = ""
		hubProfileAddIssuerSA = ""
		hubProfileAddAdminSA = ""
		hubProfileAddUATSA = ""
		hubProfileAddDelegations = nil
		hubProfileAddReplace = false
	})
}

func TestHubAdd_PersistsIAPTransportConfig(t *testing.T) {
	setupRegistryTest(t)
	resetHubAddTransportFlags(t)
	stubCmdDefaultAccessProvider(t, "adc-access")

	origResponds := hubResponds
	hubResponds = func(string, bool) error { return nil }
	t.Cleanup(func() { hubResponds = origResponds })

	t.Run("cloud run direct IAP signjwt via --transport-sa", func(t *testing.T) {
		const ep = "https://scion-hub-prod-iap-proxy-xyz-uc.a.run.app"
		_, _, err := runScion(t, "hub", "add", "prod-cr", ep,
			"--transport", "iap",
			"--transport-sa", "scion-cli@proj.iam.gserviceaccount.com",
		)
		require.NoError(t, err)

		c := readTestContext(t)
		h := c.Hubs["prod-cr"]
		require.NotNil(t, h)
		require.NotNil(t, h.Transport)
		assert.Equal(t, "iap", h.Transport.Mode)
		assert.Equal(t, "scion-cli@proj.iam.gserviceaccount.com", h.Transport.ServiceAccount)
		assert.Empty(t, h.Transport.Audience)

		src, mode, err := resolveEffectiveHubTransport(ep)
		require.NoError(t, err)
		assert.Equal(t, transportauth.HeaderProxyAuthorization, mode)
		signSrc, ok := src.(*transportauth.IAMSignJWTSource)
		require.True(t, ok, "expected *transportauth.IAMSignJWTSource, got %T", src)
		assert.Equal(t, ep, signSrc.Audience())
		assert.Equal(t, "scion-cli@proj.iam.gserviceaccount.com", signSrc.TargetServiceAccount())

		// Fan-out transport also resolves signJwt from the hub entry alone.
		fanSrc, fanMode, err := fanOutTransport(ep)
		require.NoError(t, err)
		assert.Equal(t, transportauth.HeaderProxyAuthorization, fanMode)
		_, ok = fanSrc.(*transportauth.IAMSignJWTSource)
		assert.True(t, ok)
	})

	t.Run("load balancer IAP idtoken via --transport-sa + --transport-audience", func(t *testing.T) {
		const ep = "https://hub-lb.example.com"
		_, _, err := runScion(t, "hub", "add", "prod-lb", ep,
			"--transport", "iap",
			"--transport-sa", "scion-cli@proj.iam.gserviceaccount.com",
			"--transport-audience", "12345.apps.googleusercontent.com",
		)
		require.NoError(t, err)

		src, mode, err := resolveEffectiveHubTransport(ep)
		require.NoError(t, err)
		assert.Equal(t, transportauth.HeaderProxyAuthorization, mode)
		idSrc, ok := src.(*transportauth.IAMIDTokenSource)
		require.True(t, ok, "expected *transportauth.IAMIDTokenSource, got %T", src)
		assert.Equal(t, "12345.apps.googleusercontent.com", idSrc.Audience())
	})

	t.Run("credential helper via --token-cmd", func(t *testing.T) {
		t.Setenv("SCION_TEST_CMD_IAP_HELPER", "1")
		exe, err := os.Executable()
		require.NoError(t, err)
		const ep = "https://hub-helper.example.com"
		_, _, err = runScion(t, "hub", "add", "prod-cmd", ep,
			"--transport", "iap",
			"--token-cmd", fmt.Sprintf("%q -test.run=^TestHubIAPCmdHelperProcess$", exe),
		)
		require.NoError(t, err)

		src, mode, err := resolveEffectiveHubTransport(ep)
		require.NoError(t, err)
		assert.Equal(t, transportauth.HeaderProxyAuthorization, mode)
		cmdSrc, ok := src.(*transportauth.CommandSource)
		require.True(t, ok, "expected *transportauth.CommandSource, got %T", src)
		tok, err := cmdSrc.Token()
		require.NoError(t, err)
		assert.Equal(t, "cli-helper-iap-token", tok)
	})

	t.Run("invalid combinations fail closed", func(t *testing.T) {
		_, err := buildHubAddTransport("iap", "cli@proj.iam.gserviceaccount.com", "", "idtoken", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--transport-audience")

		_, err = buildHubAddTransport("iap", "cli@proj.iam.gserviceaccount.com", "", "", "echo tok")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--token-cmd cannot be combined")

		_, err = buildHubAddTransport("bogus", "", "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --transport")

		_, err = buildHubAddTransport("iap", "user@nodot", "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --transport-sa")

		_, err = buildHubAddTransport("iap", "cli@proj.iam.gserviceaccount.com", "bad audience\n", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --transport-audience")

		_, err = buildHubAddTransport("cloudrun_invoker", "cli@proj.iam.gserviceaccount.com", "https://hub.a.run.app", "signjwt", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signjwt")
	})
}

func TestHubProfileAdd_IAPModesRoundTrip(t *testing.T) {
	profileGateEnv(t, "")
	resetHubProfileAddIAPFlags(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	t.Run("signjwt profile via --sa", func(t *testing.T) {
		out, err := runProfileRoot(t, "hub", "profile", "add", "cr-direct",
			"--endpoint", "https://hub-proxy.a.run.app/",
			"--transport", "iap",
			"--sa", "scion-cli@proj.iam.gserviceaccount.com",
		)
		require.NoError(t, err)
		assert.Contains(t, out.stdout, `Saved hub profile "cr-direct"`)

		showOut, err := runProfileRoot(t, "hub", "profile", "show", "cr-direct")
		require.NoError(t, err)
		assert.Contains(t, showOut.stdout, "IAP method:         signjwt")
		assert.Contains(t, showOut.stdout, "IAP audience:       https://hub-proxy.a.run.app")
		assert.Contains(t, showOut.stdout, "IAP account:        scion-cli@proj.iam.gserviceaccount.com")
	})

	t.Run("idtoken profile via --sa and --iap-audience", func(t *testing.T) {
		hubProfileAddSA = ""
		hubProfileAddIAPAudience = ""
		hubProfileAddIAPMethod = ""
		hubProfileAddTokenCmd = ""

		out, err := runProfileRoot(t, "hub", "profile", "add", "lb-oauth",
			"--endpoint", "https://hub.example.com",
			"--transport", "iap",
			"--sa", "scion-cli@proj.iam.gserviceaccount.com",
			"--iap-audience", "1234.apps.googleusercontent.com",
		)
		require.NoError(t, err)
		assert.Contains(t, out.stdout, `Saved hub profile "lb-oauth"`)

		showOut, err := runProfileRoot(t, "hub", "profile", "show", "lb-oauth")
		require.NoError(t, err)
		assert.Contains(t, showOut.stdout, "IAP method:         idtoken")
		assert.Contains(t, showOut.stdout, "IAP audience:       1234.apps.googleusercontent.com")
	})

	t.Run("credential helper profile via --token-cmd", func(t *testing.T) {
		hubProfileAddSA = ""
		hubProfileAddIAPAudience = ""
		hubProfileAddIAPMethod = ""
		hubProfileAddTokenCmd = ""

		out, err := runProfileRoot(t, "hub", "profile", "add", "cmd-prof",
			"--endpoint", "https://hub-cmd.example.com",
			"--transport", "iap",
			"--token-cmd", "gcloud auth print-identity-token --include-email",
		)
		require.NoError(t, err)
		assert.Contains(t, out.stdout, `Saved hub profile "cmd-prof"`)

		showOut, err := runProfileRoot(t, "hub", "profile", "show", "cmd-prof")
		require.NoError(t, err)
		assert.Contains(t, showOut.stdout, "Token command:      gcloud auth print-identity-token --include-email")
	})
}

func TestResolveEffectiveHubTransport_EnvSAAndTokenCmd(t *testing.T) {
	stubNotOnGCE(t)
	clearEffectiveTransportTestEnv(t)
	stubCmdDefaultAccessProvider(t, "adc-access")

	const ep = "https://scion-hub-my-hub-iap-proxy-xyz-uc.a.run.app"
	t.Setenv(transportauth.EnvTransportMode, "iap")
	t.Setenv(transportauth.EnvTransportSA, "scion-cli@proj.iam.gserviceaccount.com")
	t.Setenv(transportauth.EnvTransportIAPMethod, "")
	t.Setenv(transportauth.EnvTransportTokenCmd, "")

	src, mode, err := resolveEffectiveHubTransport(ep)
	require.NoError(t, err)
	assert.Equal(t, transportauth.HeaderProxyAuthorization, mode)
	signSrc, ok := src.(*transportauth.IAMSignJWTSource)
	require.True(t, ok, "expected *transportauth.IAMSignJWTSource, got %T", src)
	assert.Equal(t, ep, signSrc.Audience())

	// Also verify noCredentialAuthInfo recognizes env-configured SA transport.
	info := noCredentialAuthInfo()
	assert.Equal(t, "proxy-auth", info.MethodType)
}

func TestFanOutTransport_ServiceAccountWithoutModeDefaultsToIAP(t *testing.T) {
	setupRegistryTest(t)
	stubCmdDefaultAccessProvider(t, "adc-access")

	const ep = "https://fanout-sa-nomode.a.run.app"
	require.NoError(t, config.UpdateCLIContext(func(c *config.CLIContext) error {
		require.NoError(t, c.AddHub("sa-only", ep))
		c.Hubs["sa-only"].Transport = &config.HubTransportConfig{
			ServiceAccount: "scion-cli@proj.iam.gserviceaccount.com",
		}
		return nil
	}))

	src, mode, err := fanOutTransport(ep)
	require.NoError(t, err)
	assert.Equal(t, transportauth.HeaderProxyAuthorization, mode, "omitted mode with service_account must default to Proxy-Authorization (iap)")
	signSrc, ok := src.(*transportauth.IAMSignJWTSource)
	require.True(t, ok, "expected *transportauth.IAMSignJWTSource, got %T", src)
	assert.Equal(t, ep, signSrc.Audience())
}
