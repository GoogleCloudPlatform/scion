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

package hubprofile

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hubprofile/hubprofiletest"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

func TestHubProfileIAPHelperProcess(t *testing.T) {
	if os.Getenv("SCION_TEST_HUBPROFILE_HELPER") != "1" {
		return
	}
	_, _ = fmt.Fprintln(os.Stdout, "helper-iap-opaque-token")
	os.Exit(0)
}

func TestProfileValidate_IAPModes(t *testing.T) {
	t.Run("signjwt via --sa without explicit audience defaults to endpoint", func(t *testing.T) {
		p := &Profile{
			Name:           "cloudrun",
			Endpoint:       "https://hub-proxy.a.run.app:443/",
			Transport:      TransportIAP,
			ServiceAccount: "scion-cli@proj.iam.gserviceaccount.com",
		}
		require.NoError(t, p.Validate())
		method, err := p.EffectiveIAPMethod()
		require.NoError(t, err)
		assert.Equal(t, transportauth.IAPMethodSignJWT, method)
		assert.Equal(t, "https://hub-proxy.a.run.app", p.EffectiveIAPAudience())
		assert.Equal(t, "scion-cli@proj.iam.gserviceaccount.com", p.EffectiveIAPServiceAccount())

		home := t.TempDir()
		require.NoError(t, Save(home, p, false))
		loaded, err := Load(home, "cloudrun")
		require.NoError(t, err)
		assert.Equal(t, p.ServiceAccount, loaded.ServiceAccount)
		assert.Equal(t, "https://hub-proxy.a.run.app", loaded.EffectiveIAPAudience())
	})

	t.Run("idtoken via --sa with OAuth client ID auto-infers idtoken", func(t *testing.T) {
		p := &Profile{
			Name:           "lb",
			Endpoint:       "https://hub.example.com",
			Transport:      TransportIAP,
			ServiceAccount: "scion-cli@proj.iam.gserviceaccount.com",
			IAPAudience:    "12345.apps.googleusercontent.com",
		}
		require.NoError(t, p.Validate())
		method, err := p.EffectiveIAPMethod()
		require.NoError(t, err)
		assert.Equal(t, transportauth.IAPMethodIDToken, method)
		assert.Equal(t, "12345.apps.googleusercontent.com", p.EffectiveIAPAudience())
	})

	t.Run("explicit idtoken without audience fails closed", func(t *testing.T) {
		p := &Profile{
			Name:           "lb-bad",
			Endpoint:       "https://hub.example.com",
			Transport:      TransportIAP,
			IAPMethod:      transportauth.IAPMethodIDToken,
			ServiceAccount: "scion-cli@proj.iam.gserviceaccount.com",
		}
		err := p.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--iap-audience")
	})

	t.Run("token command valid and roundtrips", func(t *testing.T) {
		p := &Profile{
			Name:             "cmdhelper",
			Endpoint:         "https://hub.example.com",
			Transport:        TransportIAP,
			TransportCommand: "gcloud auth print-identity-token --include-email",
		}
		require.NoError(t, p.Validate())
		home := t.TempDir()
		require.NoError(t, Save(home, p, false))
		loaded, err := Load(home, "cmdhelper")
		require.NoError(t, err)
		assert.Equal(t, p.TransportCommand, loaded.TransportCommand)
	})

	t.Run("fail-closed validation errors", func(t *testing.T) {
		cases := []struct {
			name string
			p    *Profile
			want string
		}{
			{
				name: "bad iap method",
				p: &Profile{
					Name: "p1", Endpoint: "https://hub.example.com", Transport: TransportIAP,
					ServiceAccount: "cli@proj.iam.gserviceaccount.com", IAPMethod: "bogus",
				},
				want: "invalid IAP method",
			},
			{
				name: "conflicting sa and uat-sa",
				p: &Profile{
					Name: "p2", Endpoint: "https://hub.example.com", Transport: TransportIAP,
					ServiceAccount: "a@proj.iam.gserviceaccount.com", UATServiceAccount: "b@proj.iam.gserviceaccount.com",
					IAPAudience: "1234.apps.googleusercontent.com",
				},
				want: "cannot set both --sa and --uat-sa",
			},
			{
				name: "token-cmd combined with sa",
				p: &Profile{
					Name: "p3", Endpoint: "https://hub.example.com", Transport: TransportIAP,
					ServiceAccount: "a@proj.iam.gserviceaccount.com", TransportCommand: "echo tok",
				},
				want: "--token-cmd cannot be combined",
			},
			{
				name: "invalid token-cmd syntax",
				p: &Profile{
					Name: "p4", Endpoint: "https://hub.example.com", Transport: TransportIAP,
					TransportCommand: `gcloud "unclosed`,
				},
				want: "invalid --token-cmd",
			},
			{
				name: "transport none with sa",
				p: &Profile{
					Name: "p5", Endpoint: "https://hub.example.com", Transport: TransportNone,
					ServiceAccount: "a@proj.iam.gserviceaccount.com",
				},
				want: "needs transport iap",
			},
			{
				name: "iap audience with whitespace",
				p: &Profile{
					Name: "p6", Endpoint: "https://hub.example.com", Transport: TransportIAP,
					ServiceAccount: "a@proj.iam.gserviceaccount.com", IAPAudience: "bad audience",
				},
				want: "invalid --iap-audience",
			},
			{
				name: "iap audience with control char",
				p: &Profile{
					Name: "p7", Endpoint: "https://hub.example.com", Transport: TransportIAP,
					ServiceAccount: "a@proj.iam.gserviceaccount.com", IAPAudience: "https://hub.a.run.app\nX",
				},
				want: "invalid --iap-audience",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.p.Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})
}

func TestSession_SignJWTTransportAndWorkstationADC(t *testing.T) {
	clk := hubprofiletest.NewClock()
	gcp := hubprofiletest.NewGCP(t, clk)

	var gotProxyAuth string
	var srvURL string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProxyAuth = r.Header.Get("Proxy-Authorization")
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"healthy","hub_id":"hub-signjwt"}`))
			return
		}
		if r.URL.Path == "/api/v1/test-infra/status" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"testIdentities":true,"testIssuerAudience":"` + testIssuerAud + `"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"identities":[]}`))
	}))
	t.Cleanup(targetSrv.Close)
	srvURL = targetSrv.URL

	// Workstation mode: SCION_METADATA_MODE is unset -> uses DefaultAccessTokenProvider!
	origDefault := transportauth.DefaultAccessTokenProvider
	transportauth.DefaultAccessTokenProvider = func() (transportauth.AccessTokenProvider, error) {
		return staticAccessProvider{tok: hubprofiletest.AccessToken}, nil
	}
	t.Cleanup(func() { transportauth.DefaultAccessTokenProvider = origDefault })

	p := &Profile{
		Name:                 "cloudrun-direct",
		Endpoint:             srvURL,
		Transport:            TransportIAP,
		ServiceAccount:       "cli-direct@proj.iam.gserviceaccount.com",
		IssuerServiceAccount: testIssuerSA,
		IssuerDelegations:    map[string]string{TierMember: testDelegation},
	}
	s, err := Open(Options{Home: t.TempDir(), Profile: p}, Deps{
		Getenv:            func(string) string { return "" },
		IAMCredentialsURL: gcp.IAM.URL,
		Now:               clk.Now,
	})
	require.NoError(t, err)

	client, err := s.Client()
	require.NoError(t, err)
	_, err = client.TestIdentities().List(context.Background(), nil)
	require.NoError(t, err)

	require.True(t, strings.HasPrefix(gotProxyAuth, "Bearer "))
	claims, err := transportauth.DecodeIDTokenClaims(strings.TrimPrefix(gotProxyAuth, "Bearer "))
	require.NoError(t, err)
	assert.Equal(t, "cli-direct@proj.iam.gserviceaccount.com", claims.Email)
	assert.Equal(t, "cli-direct@proj.iam.gserviceaccount.com", claims.Issuer)
	assert.Equal(t, "cli-direct@proj.iam.gserviceaccount.com", claims.Subject)
	assert.Equal(t, []string{srvURL}, claims.Audiences)
}

func TestSession_CommandSourceTransport(t *testing.T) {
	t.Setenv("SCION_TEST_HUBPROFILE_HELPER", "1")
	exe, err := os.Executable()
	require.NoError(t, err)

	var gotProxyAuth string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProxyAuth = r.Header.Get("Proxy-Authorization")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte(`{"status":"healthy"}`))
			return
		}
		_, _ = w.Write([]byte(`{"identities":[]}`))
	}))
	t.Cleanup(targetSrv.Close)

	clk := hubprofiletest.NewClock()
	gcp := hubprofiletest.NewGCP(t, clk)
	p := &Profile{
		Name:                 "helper-prof",
		Endpoint:             targetSrv.URL,
		Transport:            TransportIAP,
		TransportCommand:     fmt.Sprintf("%q -test.run=^TestHubProfileIAPHelperProcess$", exe),
		IssuerServiceAccount: testIssuerSA,
		IssuerDelegations:    map[string]string{TierMember: testDelegation},
	}
	s, err := Open(Options{Home: t.TempDir(), Profile: p}, testDeps(gcp, clk, nil))
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, targetSrv.URL+"/healthz", nil)
	require.NoError(t, err)
	resp, err := s.hc.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Equal(t, "Bearer helper-iap-opaque-token", gotProxyAuth)
}

type staticAccessProvider struct {
	tok string
}

func (s staticAccessProvider) AccessToken() (string, error) { return s.tok, nil }

func TestSession_AgentEnvNeverFallsBackToWorkstationADC(t *testing.T) {
	var adcCalled bool
	origDefault := transportauth.DefaultAccessTokenProvider
	transportauth.DefaultAccessTokenProvider = func() (transportauth.AccessTokenProvider, error) {
		adcCalled = true
		return staticAccessProvider{tok: hubprofiletest.AccessToken}, nil
	}
	t.Cleanup(func() { transportauth.DefaultAccessTokenProvider = origDefault })

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(targetSrv.Close)

	cases := []struct {
		name string
		env  map[string]string
	}{
		{"SCION_CLI_MODE=agent", map[string]string{"SCION_CLI_MODE": "agent"}},
		{"SCION_HOST_UID set", map[string]string{"SCION_HOST_UID": "1000"}},
		{"SCION_AGENT_ID set", map[string]string{"SCION_AGENT_ID": "agent-123"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adcCalled = false
			p := &Profile{
				Name:                 "agent-boundary",
				Endpoint:             targetSrv.URL,
				Transport:            TransportIAP,
				ServiceAccount:       "cli@proj.iam.gserviceaccount.com",
				IssuerServiceAccount: testIssuerSA,
				IssuerDelegations:    map[string]string{TierMember: testDelegation},
			}
			s, err := Open(Options{Home: t.TempDir(), Profile: p}, Deps{
				Getenv: func(k string) string { return tc.env[k] },
			})
			require.NoError(t, err)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, targetSrv.URL+"/healthz", nil)
			require.NoError(t, err)
			resp, err := s.hc.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, transportauth.ErrNotAssignMode)
			assert.False(t, adcCalled, "agent execution with empty SCION_METADATA_MODE must never call DefaultAccessTokenProvider")
		})
	}
}
