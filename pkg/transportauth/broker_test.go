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

package transportauth

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockADCSource implements TokenSource for testing.
type mockADCSource struct {
	audience string
	token    string
	expiry   time.Time
}

func (m *mockADCSource) Token() (string, error) {
	if m.token == "" {
		return "", fmt.Errorf("no token")
	}
	return m.token, nil
}

func (m *mockADCSource) SetToken(token string, expiry time.Time) {
	m.token = token
	m.expiry = expiry
}

func (m *mockADCSource) Expiry() time.Time {
	return m.expiry
}

func mockADCNew(audience string) (TokenSource, error) {
	return &mockADCSource{audience: audience, token: makeTestJWT(time.Now().Add(1 * time.Hour))}, nil
}

func mockADCNewFailing(audience string) (TokenSource, error) {
	return nil, fmt.Errorf("ADC not available")
}

func clearBrokerTransportEnv(t *testing.T) {
	t.Helper()
	t.Setenv(EnvTransportMode, "")
	t.Setenv(EnvTransportAudience, "")
	t.Setenv(EnvTransportSA, "")
	t.Setenv(EnvTransportIAPMethod, "")
	t.Setenv(EnvMetadataMode, "")
}

func stubBrokerAccessTokenProvider(t *testing.T, fn AccessTokenProviderConstructor) {
	t.Helper()
	orig := DefaultAccessTokenProvider
	DefaultAccessTokenProvider = fn
	t.Cleanup(func() { DefaultAccessTokenProvider = orig })
}

func TestResolveBrokerTransport_NoConfig(t *testing.T) {
	clearBrokerTransportEnv(t)

	src, mode, err := ResolveBrokerTransport("", "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if src != nil {
		t.Error("expected nil source when no config present")
	}
	if mode != HeaderAuthorization {
		t.Errorf("expected HeaderAuthorization, got %v", mode)
	}
}

func TestResolveBrokerTransport_FromCredentials(t *testing.T) {
	cleanup := overrideGCPDetection(true)
	defer cleanup()

	clearBrokerTransportEnv(t)

	src, mode, err := ResolveBrokerTransport("iap", "test-audience.apps.googleusercontent.com", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if src == nil {
		t.Fatal("expected non-nil source")
	}
	if mode != HeaderProxyAuthorization {
		t.Errorf("expected HeaderProxyAuthorization, got %v", mode)
	}

	ms, ok := src.(*MetadataSource)
	if !ok {
		t.Fatalf("expected *MetadataSource, got %T", src)
	}
	if ms.Audience() != "test-audience.apps.googleusercontent.com" {
		t.Errorf("audience: expected %q, got %q", "test-audience.apps.googleusercontent.com", ms.Audience())
	}
}

func TestResolveBrokerTransport_EnvOverridesCreds(t *testing.T) {
	cleanup := overrideGCPDetection(true)
	defer cleanup()

	clearBrokerTransportEnv(t)
	t.Setenv(EnvTransportMode, "cloudrun_invoker")
	t.Setenv(EnvTransportAudience, "env-audience")

	src, mode, err := ResolveBrokerTransport("iap", "creds-audience", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if src == nil {
		t.Fatal("expected non-nil source")
	}
	if mode != HeaderServerlessAuthorization {
		t.Errorf("expected HeaderServerlessAuthorization, got %v", mode)
	}

	ms := src.(*MetadataSource)
	if ms.Audience() != "env-audience" {
		t.Errorf("audience: expected %q, got %q", "env-audience", ms.Audience())
	}
}

func TestResolveBrokerTransport_PartialEnvOverride(t *testing.T) {
	cleanup := overrideGCPDetection(true)
	defer cleanup()

	clearBrokerTransportEnv(t)
	t.Setenv(EnvTransportMode, "iap")

	src, mode, err := ResolveBrokerTransport("cloudrun_invoker", "creds-audience", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if src == nil {
		t.Fatal("expected non-nil source")
	}
	// Mode from env overrides creds
	if mode != HeaderProxyAuthorization {
		t.Errorf("expected HeaderProxyAuthorization, got %v", mode)
	}
	// Audience falls back to creds
	ms := src.(*MetadataSource)
	if ms.Audience() != "creds-audience" {
		t.Errorf("audience: expected %q, got %q", "creds-audience", ms.Audience())
	}
}

func TestResolveBrokerTransport_AudienceOnlyCreatesSource(t *testing.T) {
	cleanup := overrideGCPDetection(true)
	defer cleanup()

	clearBrokerTransportEnv(t)

	src, mode, err := ResolveBrokerTransport("", "audience-only", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if src == nil {
		t.Fatal("expected non-nil source when audience is set")
	}
	if mode != HeaderAuthorization {
		t.Errorf("expected HeaderAuthorization (default), got %v", mode)
	}
}

func TestResolveBrokerTransport_ModeWithoutAudience(t *testing.T) {
	clearBrokerTransportEnv(t)

	src, _, err := ResolveBrokerTransport("iap", "", nil)
	if err == nil {
		t.Fatal("expected error when mode is set but audience is empty")
	}
	if src != nil {
		t.Error("expected nil source on error")
	}
	if !strings.Contains(err.Error(), "audience is required") {
		t.Errorf("expected error to contain 'audience is required', got: %v", err)
	}
}

func TestResolveBrokerTransport_MetadataPrecedence(t *testing.T) {
	cleanup := overrideGCPDetection(true)
	defer cleanup()

	clearBrokerTransportEnv(t)
	t.Setenv(EnvTransportAudience, "https://audience.example.com")

	src, _, err := ResolveBrokerTransport("", "", mockADCNew)
	require.NoError(t, err)
	require.NotNil(t, src)
	_, ok := src.(*MetadataSource)
	assert.True(t, ok, "should return MetadataSource when on GCE")
}

func TestResolveBrokerTransport_ADCFallback(t *testing.T) {
	cleanup := overrideGCPDetection(false)
	defer cleanup()

	clearBrokerTransportEnv(t)
	t.Setenv(EnvTransportAudience, "https://audience.example.com")

	src, _, err := ResolveBrokerTransport("", "", mockADCNew)
	require.NoError(t, err)
	require.NotNil(t, src)
	_, ok := src.(*mockADCSource)
	assert.True(t, ok, "should fall back to ADC when not on GCE")
}

func TestResolveBrokerTransport_ADCFallbackWhenMetadataBlocked(t *testing.T) {
	cleanup := overrideGCPDetection(true)
	defer cleanup()

	clearBrokerTransportEnv(t)
	t.Setenv(EnvMetadataMode, "assign")
	t.Setenv(EnvTransportAudience, "https://audience.example.com")

	src, _, err := ResolveBrokerTransport("", "", mockADCNew)
	require.NoError(t, err)
	require.NotNil(t, src)
	_, ok := src.(*mockADCSource)
	assert.True(t, ok, "should fall back to ADC when SCION_METADATA_MODE is set")
}

// TestResolveBrokerTransport_MetadataModePassthrough is the broker-side twin
// of the FromEnv/FromSettings/configureOIDCTransport passthrough tests: even
// though SCION_METADATA_MODE is not normally present in the broker's own host
// environment, this function uses the same IsMetadataRedirected check as
// those agent-facing paths, so passthrough must behave like unset here too.
func TestResolveBrokerTransport_MetadataModePassthrough(t *testing.T) {
	cleanup := overrideGCPDetection(true)
	defer cleanup()

	clearBrokerTransportEnv(t)
	t.Setenv(EnvMetadataMode, "passthrough")
	t.Setenv(EnvTransportAudience, "https://audience.example.com")

	src, _, err := ResolveBrokerTransport("", "", mockADCNew)
	require.NoError(t, err)
	require.NotNil(t, src)
	_, ok := src.(*MetadataSource)
	assert.True(t, ok, "should use MetadataSource under passthrough, same as unset")
}

func TestResolveBrokerTransport_NilADCConstructor(t *testing.T) {
	cleanup := overrideGCPDetection(false)
	defer cleanup()

	clearBrokerTransportEnv(t)
	t.Setenv(EnvTransportAudience, "https://audience.example.com")

	src, _, err := ResolveBrokerTransport("", "", nil)
	require.NoError(t, err)
	assert.Nil(t, src, "should return nil when ADC constructor is nil and not on GCE")
}

func TestResolveBrokerTransport_ADCError(t *testing.T) {
	cleanup := overrideGCPDetection(false)
	defer cleanup()

	clearBrokerTransportEnv(t)
	t.Setenv(EnvTransportAudience, "https://audience.example.com")

	_, _, err := ResolveBrokerTransport("", "", mockADCNewFailing)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "ADC not available")
}

func TestResolveBrokerTransportConfig_SignJWTAndIDToken(t *testing.T) {
	okAccess := func() (AccessTokenProvider, error) {
		return &staticAccessTokenProvider{tok: "adc-access"}, nil
	}

	t.Run("SA defaults mode to iap and infers signjwt audience from HubEndpoint", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, mode, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			HubEndpoint:    "https://Hub-Proxy.A.Run.App:443/path/",
		}, mockADCNew)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		signSrc, ok := src.(*IAMSignJWTSource)
		require.True(t, ok, "expected *IAMSignJWTSource, got %T", src)
		assert.Equal(t, "broker@proj.iam.gserviceaccount.com", signSrc.TargetServiceAccount())
		assert.Equal(t, "https://hub-proxy.a.run.app/path", signSrc.Audience())
	})

	t.Run("SA with explicit signjwt and explicit audience uses audience", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, mode, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "iap",
			Audience:       "https://custom-aud.a.run.app",
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			IAPMethod:      IAPMethodSignJWT,
			HubEndpoint:    "https://other.a.run.app",
		}, mockADCNew)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		signSrc, ok := src.(*IAMSignJWTSource)
		require.True(t, ok, "expected *IAMSignJWTSource, got %T", src)
		assert.Equal(t, "https://custom-aud.a.run.app", signSrc.Audience())
	})

	t.Run("SA with OAuth client ID infers idtoken", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, mode, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "iap",
			Audience:       "12345-abc.apps.googleusercontent.com",
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			HubEndpoint:    "https://hub.example.com",
		}, mockADCNew)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		idSrc, ok := src.(*IAMIDTokenSource)
		require.True(t, ok, "expected *IAMIDTokenSource, got %T", src)
		assert.Equal(t, "broker@proj.iam.gserviceaccount.com", idSrc.TargetServiceAccount())
		assert.Equal(t, "12345-abc.apps.googleusercontent.com", idSrc.Audience())
	})

	t.Run("SA with cloudrun_invoker infers idtoken and Serverless header", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, mode, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "cloudrun_invoker",
			Audience:       "https://hub.a.run.app",
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
		}, mockADCNew)
		require.NoError(t, err)
		assert.Equal(t, HeaderServerlessAuthorization, mode)
		idSrc, ok := src.(*IAMIDTokenSource)
		require.True(t, ok, "expected *IAMIDTokenSource, got %T", src)
		assert.Equal(t, "https://hub.a.run.app", idSrc.Audience())
	})

	t.Run("env overrides persisted SA and IAPMethod", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)
		t.Setenv(EnvTransportSA, "env-broker@proj.iam.gserviceaccount.com")
		t.Setenv(EnvTransportIAPMethod, IAPMethodSignJWT)

		src, mode, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "iap",
			ServiceAccount: "creds-broker@proj.iam.gserviceaccount.com",
			IAPMethod:      IAPMethodIDToken,
			HubEndpoint:    "https://hub.a.run.app/",
		}, mockADCNew)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		signSrc, ok := src.(*IAMSignJWTSource)
		require.True(t, ok, "expected *IAMSignJWTSource, got %T", src)
		assert.Equal(t, "env-broker@proj.iam.gserviceaccount.com", signSrc.TargetServiceAccount())
		assert.Equal(t, "https://hub.a.run.app", signSrc.Audience())
	})

	t.Run("env SA works through two-arg ResolveBrokerTransport wrapper", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)
		t.Setenv(EnvTransportSA, "env-broker@proj.iam.gserviceaccount.com")
		t.Setenv(EnvTransportAudience, "https://hub.a.run.app")

		src, mode, err := ResolveBrokerTransport("", "", mockADCNew)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, mode)
		signSrc, ok := src.(*IAMSignJWTSource)
		require.True(t, ok, "expected *IAMSignJWTSource, got %T", src)
		assert.Equal(t, "env-broker@proj.iam.gserviceaccount.com", signSrc.TargetServiceAccount())
		assert.Equal(t, "https://hub.a.run.app", signSrc.Audience())
	})

	t.Run("fail closed on invalid IAP method (no fallback to MetadataSource)", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, _, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "iap",
			Audience:       "https://hub.a.run.app",
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			IAPMethod:      "bogus",
			HubEndpoint:    "https://hub.a.run.app",
		}, mockADCNew)
		require.Error(t, err)
		assert.Nil(t, src)
		assert.Contains(t, err.Error(), "invalid IAP method")
	})

	t.Run("fail closed on signjwt with cloudrun_invoker", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, _, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "cloudrun_invoker",
			Audience:       "https://hub.a.run.app",
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			IAPMethod:      IAPMethodSignJWT,
		}, mockADCNew)
		require.Error(t, err)
		assert.Nil(t, src)
		assert.Contains(t, err.Error(), "cloudrun_invoker")
	})

	t.Run("fail closed on idtoken without audience even when HubEndpoint set", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, _, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "iap",
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			IAPMethod:      IAPMethodIDToken,
			HubEndpoint:    "https://hub.a.run.app",
		}, mockADCNew)
		require.Error(t, err)
		assert.Nil(t, src)
		assert.Contains(t, err.Error(), "OAuth client ID audience")
	})

	t.Run("fail closed on signjwt with missing audience and missing HubEndpoint", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, _, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			IAPMethod:      IAPMethodSignJWT,
		}, mockADCNew)
		require.Error(t, err)
		assert.Nil(t, src)
		assert.Contains(t, err.Error(), "target service URL audience")
	})

	t.Run("fail closed on invalid SA email (no fallback to MetadataSource)", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, _, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "iap",
			Audience:       "https://hub.a.run.app",
			ServiceAccount: "not-an-email",
			HubEndpoint:    "https://hub.a.run.app",
		}, mockADCNew)
		require.Error(t, err)
		assert.Nil(t, src)
		assert.Contains(t, err.Error(), "invalid target service account")
	})

	t.Run("fail closed when DefaultAccessTokenProvider is nil on GCE", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, nil)

		src, _, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "iap",
			Audience:       "https://hub.a.run.app",
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			HubEndpoint:    "https://hub.a.run.app",
		}, mockADCNew)
		require.Error(t, err)
		assert.Nil(t, src)
		assert.Contains(t, err.Error(), "ADC access token provider")
	})

	t.Run("fail closed when DefaultAccessTokenProvider errors on GCE", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, func() (AccessTokenProvider, error) {
			return nil, fmt.Errorf("workload identity unavailable")
		})

		src, _, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:           "iap",
			Audience:       "https://hub.a.run.app",
			ServiceAccount: "broker@proj.iam.gserviceaccount.com",
			HubEndpoint:    "https://hub.a.run.app",
		}, mockADCNew)
		require.Error(t, err)
		assert.Nil(t, src)
		assert.Contains(t, err.Error(), "workload identity unavailable")
	})

	t.Run("fail closed when IAPMethod is set without SA", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		src, _, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:        "iap",
			Audience:    "https://hub.a.run.app",
			IAPMethod:   IAPMethodSignJWT,
			HubEndpoint: "https://hub.a.run.app",
		}, mockADCNew)
		require.Error(t, err)
		assert.Nil(t, src)
		assert.Contains(t, err.Error(), EnvTransportSA)
	})

	t.Run("multi-hub isolation between signjwt, metadata, and plain hubs", func(t *testing.T) {
		cleanup := overrideGCPDetection(true)
		defer cleanup()
		clearBrokerTransportEnv(t)
		stubBrokerAccessTokenProvider(t, okAccess)

		srcA, modeA, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			ServiceAccount: "broker-a@proj.iam.gserviceaccount.com",
			IAPMethod:      IAPMethodSignJWT,
			HubEndpoint:    "https://hub-a.a.run.app",
		}, mockADCNew)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, modeA)
		signA, ok := srcA.(*IAMSignJWTSource)
		require.True(t, ok)
		assert.Equal(t, "broker-a@proj.iam.gserviceaccount.com", signA.TargetServiceAccount())
		assert.Equal(t, "https://hub-a.a.run.app", signA.Audience())

		srcB, modeB, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			Mode:        "iap",
			Audience:    "98765.apps.googleusercontent.com",
			HubEndpoint: "https://hub-b.example.com",
		}, mockADCNew)
		require.NoError(t, err)
		assert.Equal(t, HeaderProxyAuthorization, modeB)
		metaB, ok := srcB.(*MetadataSource)
		require.True(t, ok)
		assert.Equal(t, "98765.apps.googleusercontent.com", metaB.Audience())

		srcC, modeC, err := ResolveBrokerTransportConfig(BrokerTransportConfig{
			HubEndpoint: "https://hub-c.example.com",
		}, mockADCNew)
		require.NoError(t, err)
		assert.Nil(t, srcC)
		assert.Equal(t, HeaderAuthorization, modeC)
	})
}

func TestResolveBrokerTransportExplicit_IgnoresEnvVars(t *testing.T) {
	cleanup := overrideGCPDetection(true)
	defer cleanup()
	clearBrokerTransportEnv(t)
	stubBrokerAccessTokenProvider(t, func() (AccessTokenProvider, error) {
		return &staticAccessTokenProvider{tok: "adc-access"}, nil
	})
	t.Setenv(EnvTransportSA, "env-sa@proj.iam.gserviceaccount.com")
	t.Setenv(EnvTransportIAPMethod, IAPMethodIDToken)

	src, mode, err := ResolveBrokerTransportExplicit(BrokerTransportConfig{
		ServiceAccount: "flag-sa@proj.iam.gserviceaccount.com",
		IAPMethod:      IAPMethodSignJWT,
		HubEndpoint:    "https://hub-flag.a.run.app/",
	}, mockADCNew)
	require.NoError(t, err)
	assert.Equal(t, HeaderProxyAuthorization, mode)
	signSrc, ok := src.(*IAMSignJWTSource)
	require.True(t, ok, "expected *IAMSignJWTSource, got %T", src)
	assert.Equal(t, "flag-sa@proj.iam.gserviceaccount.com", signSrc.TargetServiceAccount())
	assert.Equal(t, "https://hub-flag.a.run.app", signSrc.Audience())
}

func TestValidateBrokerTransportConfig(t *testing.T) {
	assert.NoError(t, ValidateBrokerTransportConfig(BrokerTransportConfig{}))
	assert.NoError(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		Mode:     "iap",
		Audience: "12345.apps.googleusercontent.com",
	}))
	assert.NoError(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		ServiceAccount: "broker@proj.iam.gserviceaccount.com",
		HubEndpoint:    "https://hub.a.run.app",
	}))
	assert.NoError(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		Mode:           "iap",
		Audience:       "12345.apps.googleusercontent.com",
		ServiceAccount: "broker@proj.iam.gserviceaccount.com",
		IAPMethod:      IAPMethodIDToken,
	}))
	assert.Error(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		ServiceAccount: "bad-sa",
		HubEndpoint:    "https://hub.a.run.app",
	}))
	assert.Error(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		IAPMethod:   IAPMethodSignJWT,
		HubEndpoint: "https://hub.a.run.app",
	}))
	assert.Error(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		ServiceAccount: "broker@proj.iam.gserviceaccount.com",
		IAPMethod:      "invalid",
		HubEndpoint:    "https://hub.a.run.app",
	}))
	assert.Error(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		Mode:           "cloudrun_invoker",
		ServiceAccount: "broker@proj.iam.gserviceaccount.com",
		IAPMethod:      IAPMethodSignJWT,
		HubEndpoint:    "https://hub.a.run.app",
	}))
	assert.Error(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		ServiceAccount: "broker@proj.iam.gserviceaccount.com",
		IAPMethod:      IAPMethodIDToken,
		HubEndpoint:    "https://hub.a.run.app",
	}))
	assert.Error(t, ValidateBrokerTransportConfig(BrokerTransportConfig{
		ServiceAccount: "broker@proj.iam.gserviceaccount.com",
		IAPMethod:      IAPMethodSignJWT,
	}))
}

func TestModeFromString(t *testing.T) {
	tests := []struct {
		input    string
		expected HeaderMode
	}{
		{"iap", HeaderProxyAuthorization},
		{"cloudrun_invoker", HeaderServerlessAuthorization},
		{"", HeaderAuthorization},
		{"unknown", HeaderAuthorization},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			result := ModeFromString(tc.input)
			if result != tc.expected {
				t.Errorf("ModeFromString(%q) = %v, want %v", tc.input, result, tc.expected)
			}
		})
	}
}
