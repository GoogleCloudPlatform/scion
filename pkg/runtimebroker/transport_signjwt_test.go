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

package runtimebroker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

type stubBrokerAccessProvider struct {
	tok string
	err error
}

func (p *stubBrokerAccessProvider) AccessToken() (string, error) {
	if p.err != nil {
		return "", p.err
	}
	return p.tok, nil
}

func stubTransportAuthSeams(t *testing.T, onGCE bool, accessFn transportauth.AccessTokenProviderConstructor) {
	t.Helper()
	origOnGCE := transportauth.IsOnGCEFunc
	origAccess := transportauth.DefaultAccessTokenProvider
	transportauth.IsOnGCEFunc = func() bool { return onGCE }
	transportauth.DefaultAccessTokenProvider = accessFn
	t.Cleanup(func() {
		transportauth.IsOnGCEFunc = origOnGCE
		transportauth.DefaultAccessTokenProvider = origAccess
	})
	for _, k := range []string{
		transportauth.EnvTransportMode,
		transportauth.EnvTransportAudience,
		transportauth.EnvTransportSA,
		transportauth.EnvTransportIAPMethod,
		transportauth.EnvMetadataMode,
	} {
		t.Setenv(k, "")
	}
}

func newTransportTestServer(credDir string) *Server {
	cfg := DefaultServerConfig()
	cfg.BrokerID = "broker-1"
	cfg.BrokerName = "test-broker"
	cfg.HeartbeatEnabled = false
	cfg.ControlChannelEnabled = false
	srv := New(cfg, &mockManager{}, &runtime.MockRuntime{NameFunc: func() string { return "docker" }}, config.RuntimeBuildRecord{})
	if credDir != "" {
		srv.multiCredStore = brokercredentials.NewMultiStore(credDir)
	}
	return srv
}

func TestCreateHubConnection_SignJWTDefaultsAndMultiHubIsolation(t *testing.T) {
	stubTransportAuthSeams(t, true, func() (transportauth.AccessTokenProvider, error) {
		return &stubBrokerAccessProvider{tok: "adc-access"}, nil
	})
	srv := newTransportTestServer("")

	// Hub A: TransportSA with empty mode and audience -> defaults to iap + signjwt + DefaultSignJWTAudience(hubEndpoint)
	credsA := makeTestCreds("hub-a", "broker-1", "https://Hub-A.A.Run.App:443/")
	credsA.TransportSA = "broker-a@proj.iam.gserviceaccount.com"

	connA, err := srv.createHubConnection("hub-a", credsA)
	require.NoError(t, err)
	assert.Equal(t, transportauth.HeaderProxyAuthorization, connA.TransportMode)
	signSrc, ok := connA.TransportSource.(*transportauth.IAMSignJWTSource)
	require.True(t, ok, "expected *IAMSignJWTSource for Hub A, got %T", connA.TransportSource)
	assert.Equal(t, "broker-a@proj.iam.gserviceaccount.com", signSrc.TargetServiceAccount())
	assert.Equal(t, "https://hub-a.a.run.app", signSrc.Audience())

	// Hub B: standard OIDC metadata source (no SA)
	credsB := makeTestCreds("hub-b", "broker-1", "https://hub-b.example.com")
	credsB.TransportMode = "iap"
	credsB.TransportAudience = "12345.apps.googleusercontent.com"

	connB, err := srv.createHubConnection("hub-b", credsB)
	require.NoError(t, err)
	assert.Equal(t, transportauth.HeaderProxyAuthorization, connB.TransportMode)
	metaSrc, ok := connB.TransportSource.(*transportauth.MetadataSource)
	require.True(t, ok, "expected *MetadataSource for Hub B, got %T", connB.TransportSource)
	assert.Equal(t, "12345.apps.googleusercontent.com", metaSrc.Audience())

	// Hub C: plain hub (no transport auth)
	credsC := makeTestCreds("hub-c", "broker-1", "https://hub-c.example.com")
	connC, err := srv.createHubConnection("hub-c", credsC)
	require.NoError(t, err)
	assert.Nil(t, connC.TransportSource)
}

func TestCreateHubConnection_And_HubClientForCredentials_FailClosedWithTransportSA(t *testing.T) {
	stubTransportAuthSeams(t, true, func() (transportauth.AccessTokenProvider, error) {
		return nil, errors.New("workload identity provider error")
	})
	srv := newTransportTestServer("")

	creds := makeTestCreds("hub-fail", "broker-1", "https://hub-fail.a.run.app")
	creds.TransportSA = "broker@proj.iam.gserviceaccount.com"
	creds.TransportIAPMethod = transportauth.IAPMethodSignJWT

	// Must fail closed even on GCE (never silently fall back to MetadataSource).
	conn, err := srv.createHubConnection("hub-fail", creds)
	require.Error(t, err)
	assert.Nil(t, conn)
	assert.Contains(t, err.Error(), "workload identity provider error")

	client, err := HubClientForCredentials(creds)
	require.Error(t, err)
	assert.Nil(t, client)
	assert.Contains(t, err.Error(), "workload identity provider error")
}

func TestHubClientForCredentials_SignJWTSucceeds(t *testing.T) {
	stubTransportAuthSeams(t, false, func() (transportauth.AccessTokenProvider, error) {
		return &stubBrokerAccessProvider{tok: "adc-access"}, nil
	})

	creds := makeTestCreds("hub-flat", "broker-1", "https://hub-flat.a.run.app")
	creds.TransportSA = "broker@proj.iam.gserviceaccount.com"
	creds.TransportIAPMethod = transportauth.IAPMethodSignJWT

	client, err := HubClientForCredentials(creds)
	require.NoError(t, err)
	require.NotNil(t, client)
}

func TestCredentialReload_DetectsTransportSAChange(t *testing.T) {
	stubTransportAuthSeams(t, true, func() (transportauth.AccessTokenProvider, error) {
		return &stubBrokerAccessProvider{tok: "adc-access"}, nil
	})

	credDir := filepath.Join(t.TempDir(), "hub-credentials")
	require.NoError(t, os.MkdirAll(credDir, 0o700))

	const name = "hub-sa-reload"
	oldCreds := makeTestCreds(name, "broker-1", "https://hub-reload.a.run.app")
	oldCreds.TransportMode = "iap"
	oldCreds.TransportSA = "broker-old@proj.iam.gserviceaccount.com"
	oldCreds.TransportIAPMethod = transportauth.IAPMethodSignJWT

	writeCreds := func(c *brokercredentials.BrokerCredentials) {
		t.Helper()
		data, err := json.Marshal(c)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(credDir, name+".json"), data, 0o600))
	}
	writeCreds(oldCreds)

	srv := newTransportTestServer(credDir)
	conn, err := srv.createHubConnection(name, oldCreds)
	require.NoError(t, err)
	srv.hubMu.Lock()
	srv.hubConnections[name] = conn
	srv.hubMu.Unlock()

	// Update ONLY TransportSA (keep BrokerID, SecretKey, HubEndpoint unchanged).
	newCreds := *oldCreds
	newCreds.TransportSA = "broker-new@proj.iam.gserviceaccount.com"
	srv.credLastScan = time.Time{}
	writeCreds(&newCreds)

	require.NoError(t, srv.checkAndReloadCredentials(context.Background()))

	deadline := time.Now().Add(5 * time.Second)
	for {
		conn.mu.RLock()
		src := conn.TransportSource
		conn.mu.RUnlock()
		if signSrc, ok := src.(*transportauth.IAMSignJWTSource); ok && signSrc.TargetServiceAccount() == "broker-new@proj.iam.gserviceaccount.com" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected credential reload to reinitialize connection with new TransportSA, got %#v", src)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
