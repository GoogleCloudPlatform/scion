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

//go:build !no_sqlite

package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/brokeridentity"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerregistration"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func TestCompleteJoinAndPersist_SendsHostOS(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const brokerID = "11111111-2222-3333-4444-555555555556"
	var sent hubclient.JoinBrokerRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/brokers/join" {
			_ = json.NewDecoder(r.Body).Decode(&sent)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"brokerId":  brokerID,
			"secretKey": base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
		})
	}))
	t.Cleanup(srv.Close)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	res, err := completeJoinAndPersist(context.Background(), client, brokerJoinParams{
		Endpoint: "https://hub.example.com", HubName: "hub-example-com", BrokerID: brokerID,
		JoinToken: "scion_join_x", Hostname: "h", CredStore: brokercredentials.NewMultiStore(t.TempDir()),
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, runtime.GOOS, sent.HostOS)
}

func TestBrokerRegisterInstance_SendsHostOS(t *testing.T) {
	setupRegisterInstanceTest(t, "https://hub.example:8080")
	brokerRegisterInstance = "remote-docker"
	orig := registerFlatInstance
	t.Cleanup(func() { registerFlatInstance = orig })
	var got *brokerregistration.Options
	registerFlatInstance = func(_ context.Context, _ hubclient.Client, _ config.V1RuntimeBrokerInstanceConfig, id *brokeridentity.Identity,
		_, _ string, o brokerregistration.Options) (*brokercredentials.BrokerCredentials, error) {
		got = &o
		return &brokercredentials.BrokerCredentials{BrokerID: id.RuntimeBrokerID, HubEndpoint: o.HubEndpoint}, nil
	}

	require.NoError(t, runBrokerRegister(brokerRegisterCmd, nil))
	require.NotNil(t, got, "registration was not called")
	assert.Equal(t, runtime.GOOS, got.HostOS)
}

func TestRegisterGlobalProjectAndBroker_WritesHostOS(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	settings := &config.Settings{}
	rt := &scionrt.MockRuntime{NameFunc: func() string { return "docker" }}
	brokerID := tid("broker-hostos-register")

	_, err := registerGlobalProjectAndBroker(ctx, s, brokerID, "hostos-register-broker", "http://localhost:9800", rt, true, settings, nil, nil)
	require.NoError(t, err)
	b, err := s.GetRuntimeBroker(ctx, brokerID)
	require.NoError(t, err)
	assert.Equal(t, api.NormalizeBrokerHostOS(runtime.GOOS), b.HostOS)

	b.HostOS = ""
	require.NoError(t, s.UpdateRuntimeBroker(ctx, b))
	_, err = registerGlobalProjectAndBroker(ctx, s, brokerID, "hostos-register-broker", "http://localhost:9800", rt, true, settings, nil, nil)
	require.NoError(t, err)
	b, err = s.GetRuntimeBroker(ctx, brokerID)
	require.NoError(t, err)
	assert.Equal(t, api.NormalizeBrokerHostOS(runtime.GOOS), b.HostOS)
}
