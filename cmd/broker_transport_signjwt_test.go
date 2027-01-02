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
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

type cmdStubAccessProvider struct {
	tok string
	err error
}

func (p *cmdStubAccessProvider) AccessToken() (string, error) {
	if p.err != nil {
		return "", p.err
	}
	return p.tok, nil
}

func stubCmdTransportAuth(t *testing.T, onGCE bool, accessFn transportauth.AccessTokenProviderConstructor) {
	t.Helper()
	origOnGCE := transportauth.IsOnGCEFunc
	origAccess := transportauth.DefaultAccessTokenProvider
	transportauth.IsOnGCEFunc = func() bool { return onGCE }
	transportauth.DefaultAccessTokenProvider = accessFn
	t.Cleanup(func() {
		transportauth.IsOnGCEFunc = origOnGCE
		transportauth.DefaultAccessTokenProvider = origAccess
	})
}

func TestBrokerCommands_ExposeTransportSAAndIAPMethodFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  string
		flag string
	}{
		{"join transport-sa", "join", "transport-sa"},
		{"join transport-iap-method", "join", "transport-iap-method"},
		{"register transport-sa", "register", "transport-sa"},
		{"register transport-iap-method", "register", "transport-iap-method"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := brokerJoinCmd
			if tc.cmd == "register" {
				c = brokerRegisterCmd
			}
			assert.NotNil(t, c.Flags().Lookup(tc.flag), "expected --%s flag on runtime-broker %s", tc.flag, tc.cmd)
		})
	}
}

func TestResolveBrokerTransportConfig_FlagOverridesEnv(t *testing.T) {
	isolateJoinEnv(t)
	t.Setenv(transportauth.EnvTransportMode, "cloudrun_invoker")
	t.Setenv(transportauth.EnvTransportAudience, "env-aud")
	t.Setenv(transportauth.EnvTransportSA, "env-sa@proj.iam.gserviceaccount.com")
	t.Setenv(transportauth.EnvTransportIAPMethod, transportauth.IAPMethodIDToken)

	// Flags win over env when provided.
	cfg := resolveBrokerTransportConfig("iap", "https://flag-aud.a.run.app", "flag-sa@proj.iam.gserviceaccount.com", transportauth.IAPMethodSignJWT, "https://hub.a.run.app")
	assert.Equal(t, "iap", cfg.Mode)
	assert.Equal(t, "https://flag-aud.a.run.app", cfg.Audience)
	assert.Equal(t, "flag-sa@proj.iam.gserviceaccount.com", cfg.ServiceAccount)
	assert.Equal(t, transportauth.IAPMethodSignJWT, cfg.IAPMethod)
	assert.Equal(t, "https://hub.a.run.app", cfg.HubEndpoint)

	// Empty flags inherit env vars.
	cfgEnv := resolveBrokerTransportConfig("", "", "", "", "https://hub.a.run.app")
	assert.Equal(t, "cloudrun_invoker", cfgEnv.Mode)
	assert.Equal(t, "env-aud", cfgEnv.Audience)
	assert.Equal(t, "env-sa@proj.iam.gserviceaccount.com", cfgEnv.ServiceAccount)
	assert.Equal(t, transportauth.IAPMethodIDToken, cfgEnv.IAPMethod)
}

func TestCompleteJoinAndPersist_SavesTransportSAAndIAPMethod(t *testing.T) {
	t.Run("from flags overriding env", func(t *testing.T) {
		isolateJoinEnv(t)

		hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"brokerId":    "broker-123",
				"secretKey":   base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
				"hubEndpoint": "https://hub.a.run.app",
			})
		}))
		t.Cleanup(hubSrv.Close)

		// Build the plain test client before setting SCION_TRANSPORT_* env vars
		// so hubclient.New does not attempt live IAM Credentials signJwt/idtoken
		// against the local httptest server.
		client, err := hubclient.New(hubSrv.URL)
		require.NoError(t, err)
		t.Setenv(transportauth.EnvTransportSA, "env-sa@proj.iam.gserviceaccount.com")
		t.Setenv(transportauth.EnvTransportIAPMethod, transportauth.IAPMethodIDToken)
		store := brokercredentials.NewMultiStore(t.TempDir())

		res, err := completeJoinAndPersist(context.Background(), client, brokerJoinParams{
			Endpoint:           "https://hub.a.run.app",
			HubName:            "direct-iap",
			BrokerID:           "broker-123",
			JoinToken:          "scion_join_test",
			Hostname:           "broker-host",
			TransportMode:      "iap",
			TransportSA:        "flag-sa@proj.iam.gserviceaccount.com",
			TransportIAPMethod: transportauth.IAPMethodSignJWT,
			CredStore:          store,
		})
		require.NoError(t, err)
		require.NoError(t, res.SaveErr)

		saved, err := store.Load("direct-iap")
		require.NoError(t, err)
		assert.Equal(t, "iap", saved.TransportMode)
		assert.Equal(t, "flag-sa@proj.iam.gserviceaccount.com", saved.TransportSA)
		assert.Equal(t, transportauth.IAPMethodSignJWT, saved.TransportIAPMethod)
		assert.Empty(t, saved.TransportAudience)
	})

	t.Run("falls back to env when flags empty", func(t *testing.T) {
		isolateJoinEnv(t)

		hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"brokerId":    "broker-456",
				"secretKey":   base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
				"hubEndpoint": "https://hub.a.run.app",
			})
		}))
		t.Cleanup(hubSrv.Close)

		client, err := hubclient.New(hubSrv.URL)
		require.NoError(t, err)
		t.Setenv(transportauth.EnvTransportSA, "env-sa@proj.iam.gserviceaccount.com")
		t.Setenv(transportauth.EnvTransportIAPMethod, transportauth.IAPMethodSignJWT)
		store := brokercredentials.NewMultiStore(t.TempDir())

		res, err := completeJoinAndPersist(context.Background(), client, brokerJoinParams{
			Endpoint:  "https://hub.a.run.app",
			HubName:   "env-iap",
			BrokerID:  "broker-456",
			JoinToken: "scion_join_test",
			Hostname:  "broker-host",
			CredStore: store,
		})
		require.NoError(t, err)
		require.NoError(t, res.SaveErr)

		saved, err := store.Load("env-iap")
		require.NoError(t, err)
		assert.Equal(t, "env-sa@proj.iam.gserviceaccount.com", saved.TransportSA)
		assert.Equal(t, transportauth.IAPMethodSignJWT, saved.TransportIAPMethod)
	})
}

func TestNewUnauthenticatedHubClient_SignJWTAndFailClosed(t *testing.T) {
	t.Run("succeeds with SA and default iap + signjwt audience from endpoint", func(t *testing.T) {
		isolateJoinEnv(t)
		stubCmdTransportAuth(t, true, func() (transportauth.AccessTokenProvider, error) {
			return &cmdStubAccessProvider{tok: "adc-access"}, nil
		})

		client, err := newUnauthenticatedHubClient("https://hub-proxy.a.run.app/", "", "", "broker@proj.iam.gserviceaccount.com", "")
		require.NoError(t, err)
		require.NotNil(t, client)
	})

	t.Run("fails closed when ADC access token provider fails on GCE", func(t *testing.T) {
		isolateJoinEnv(t)
		stubCmdTransportAuth(t, true, func() (transportauth.AccessTokenProvider, error) {
			return nil, errors.New("adc unavailable")
		})

		client, err := newUnauthenticatedHubClient("https://hub-proxy.a.run.app", "iap", "", "broker@proj.iam.gserviceaccount.com", transportauth.IAPMethodSignJWT)
		require.Error(t, err)
		assert.Nil(t, client)
		assert.Contains(t, err.Error(), "adc unavailable")
	})

	t.Run("fails closed on invalid iap method", func(t *testing.T) {
		isolateJoinEnv(t)
		stubCmdTransportAuth(t, true, func() (transportauth.AccessTokenProvider, error) {
			return &cmdStubAccessProvider{tok: "adc-access"}, nil
		})

		client, err := newUnauthenticatedHubClient("https://hub-proxy.a.run.app", "iap", "", "broker@proj.iam.gserviceaccount.com", "invalid")
		require.Error(t, err)
		assert.Nil(t, client)
		assert.Contains(t, err.Error(), "invalid IAP method")
	})
}

func TestGetHubClientForConnection_SignJWTAndFailClosed(t *testing.T) {
	t.Run("uses persisted TransportSA and defaults mode to iap", func(t *testing.T) {
		isolateJoinEnv(t)
		brokerTestHome(t)
		stubCmdTransportAuth(t, true, func() (transportauth.AccessTokenProvider, error) {
			return &cmdStubAccessProvider{tok: "adc-access"}, nil
		})

		store := brokercredentials.NewMultiStore("")
		require.NoError(t, store.Save(&brokercredentials.BrokerCredentials{
			Name:               "direct-iap",
			BrokerID:           "broker-1",
			SecretKey:          base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
			HubEndpoint:        "https://hub-direct.a.run.app",
			AuthMode:           brokercredentials.AuthModeHMAC,
			TransportSA:        "broker@proj.iam.gserviceaccount.com",
			TransportIAPMethod: transportauth.IAPMethodSignJWT,
		}))

		client, err := getHubClientForConnection("direct-iap")
		require.NoError(t, err)
		require.NotNil(t, client)
	})

	t.Run("fails closed when TransportSA provider errors on GCE", func(t *testing.T) {
		isolateJoinEnv(t)
		brokerTestHome(t)
		stubCmdTransportAuth(t, true, func() (transportauth.AccessTokenProvider, error) {
			return nil, errors.New("signjwt adc failure")
		})

		store := brokercredentials.NewMultiStore("")
		require.NoError(t, store.Save(&brokercredentials.BrokerCredentials{
			Name:               "direct-iap-fail",
			BrokerID:           "broker-1",
			SecretKey:          base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
			HubEndpoint:        "https://hub-direct.a.run.app",
			AuthMode:           brokercredentials.AuthModeHMAC,
			TransportSA:        "broker@proj.iam.gserviceaccount.com",
			TransportIAPMethod: transportauth.IAPMethodSignJWT,
		}))

		client, err := getHubClientForConnection("direct-iap-fail")
		require.Error(t, err)
		assert.Nil(t, client)
		assert.Contains(t, err.Error(), "signjwt adc failure")
	})
}

func TestBrokerRegister_RejectsInvalidTransportFlagsBeforeHubCall(t *testing.T) {
	isolateJoinEnv(t)
	brokerTestHome(t)
	t.Setenv("SCION_HUB_ENDPOINT", "https://hub.a.run.app")
	brokerTransportSA = "not-a-valid-sa"
	origInstance := brokerRegisterInstance
	brokerRegisterInstance = ""
	t.Cleanup(func() { brokerRegisterInstance = origInstance })

	err := runBrokerRegister(brokerRegisterCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid target service account")
}
