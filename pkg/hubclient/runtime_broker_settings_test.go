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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRuntimeBrokerGetSettings_GETOnly(t *testing.T) {
	var method, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"brokerId":"b-1","settings":{"maxAgents":10},` +
			`"effective":{"maxAgents":{"value":10,"source":"broker","count":2,` +
			`"inherited":{"value":25,"source":"default"}}},"revision":3}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	require.NoError(t, err)

	getter, ok := c.RuntimeBrokers().(RuntimeBrokerSettingsGetter)
	require.True(t, ok, "the package's RuntimeBrokerService implements RuntimeBrokerSettingsGetter")
	got, err := getter.GetSettings(context.Background(), "b-1")
	require.NoError(t, err)

	assert.Equal(t, http.MethodGet, method)
	assert.Equal(t, "/api/v1/runtime-brokers/b-1/settings", path)
	require.NotNil(t, got.Settings.MaxAgents)
	assert.Equal(t, int64(10), *got.Settings.MaxAgents)
	require.NotNil(t, got.Effective.MaxAgents.Count)
	assert.Equal(t, int64(2), *got.Effective.MaxAgents.Count)
	require.NotNil(t, got.Effective.MaxAgents.Inherited.Value)
	assert.Equal(t, int64(25), *got.Effective.MaxAgents.Inherited.Value)
	assert.Equal(t, "default", got.Effective.MaxAgents.Inherited.Source)
}

func TestRuntimeBrokerGetSettings_UnsetOverride(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"brokerId":"b-1","settings":{},"effective":{"maxAgents":{"value":0,"source":"unlimited","inherited":{"value":0,"source":"unlimited"}}},"revision":0}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	require.NoError(t, err)

	got, err := c.RuntimeBrokers().(RuntimeBrokerSettingsGetter).GetSettings(context.Background(), "b-1")
	require.NoError(t, err)
	assert.Nil(t, got.Settings.MaxAgents)
}

func TestRuntimeBrokerGetSettings_Forbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"no"}}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	require.NoError(t, err)

	_, err = c.RuntimeBrokers().(RuntimeBrokerSettingsGetter).GetSettings(context.Background(), "b-1")
	require.Error(t, err)
	assert.True(t, apiclient.IsForbiddenError(err))
}

func TestRuntimeBrokerPutMaxAgents_SendsValueAndRevision(t *testing.T) {
	var method, path string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"brokerId":"b-1","settings":{"maxAgents":0},"effective":{"maxAgents":{"value":0,"source":"broker","inherited":{"value":25,"source":"default"}}},"revision":4,"_capabilities":{"update":true}}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	require.NoError(t, err)

	putter, ok := c.RuntimeBrokers().(RuntimeBrokerSettingsPutter)
	require.True(t, ok, "the package's RuntimeBrokerService implements RuntimeBrokerSettingsPutter")
	zero := int64(0)
	got, err := putter.PutMaxAgents(context.Background(), "b-1", &zero, 3)
	require.NoError(t, err)

	assert.Equal(t, http.MethodPatch, method)
	assert.Equal(t, "/api/v1/runtime-brokers/b-1/settings", path)
	assert.Equal(t, map[string]any{"maxAgents": float64(0)}, body["settings"], "an explicit 0 is sent, not omitted")
	assert.Equal(t, float64(3), body["expectedRevision"])
	require.NotNil(t, got.Settings.MaxAgents)
	assert.Equal(t, int64(0), *got.Settings.MaxAgents)
	assert.True(t, got.Capabilities.Update)
	assert.Equal(t, int64(4), got.Revision)
}

func TestRuntimeBrokerGetSettings_WithKSAMappingsAndKeyCapabilities(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"brokerId":"b-k8s",
			"settings":{
				"maxAgents":10,
				"kubernetesServiceAccountMappings":{"worker@proj.iam.gserviceaccount.com":"worker-ksa"}
			},
			"effective":{"maxAgents":{"value":10,"source":"broker","inherited":{"value":25,"source":"default"}}},
			"revision":5,
			"_capabilities":{
				"update":false,
				"keys":{"maxAgents":false,"kubernetesServiceAccountMappings":true}
			}
		}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	require.NoError(t, err)

	got, err := c.RuntimeBrokers().(RuntimeBrokerSettingsGetter).GetSettings(context.Background(), "b-k8s")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"worker@proj.iam.gserviceaccount.com": "worker-ksa"}, got.Settings.KubernetesServiceAccountMappings)
	assert.False(t, got.Capabilities.Update)
	assert.Equal(t, map[string]bool{"maxAgents": false, "kubernetesServiceAccountMappings": true}, got.Capabilities.Keys)
}

func TestRuntimeBrokerPatchSettings_SendsPartialSettingsAndRevision(t *testing.T) {
	var method, path string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"brokerId":"b-k8s",
			"settings":{
				"maxAgents":10,
				"kubernetesServiceAccountMappings":{"worker@proj.iam.gserviceaccount.com":"worker-ksa"}
			},
			"effective":{"maxAgents":{"value":10,"source":"broker","inherited":{"value":25,"source":"default"}}},
			"revision":6,
			"_capabilities":{"update":false,"keys":{"maxAgents":false,"kubernetesServiceAccountMappings":true}}
		}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	require.NoError(t, err)

	patcher, ok := c.RuntimeBrokers().(RuntimeBrokerSettingsPatcher)
	require.True(t, ok, "the package's RuntimeBrokerService implements RuntimeBrokerSettingsPatcher")
	got, err := patcher.PatchSettings(context.Background(), "b-k8s", map[string]any{
		"kubernetesServiceAccountMappings": map[string]string{
			"worker@proj.iam.gserviceaccount.com": "worker-ksa",
		},
	}, 5)
	require.NoError(t, err)

	assert.Equal(t, http.MethodPatch, method)
	assert.Equal(t, "/api/v1/runtime-brokers/b-k8s/settings", path)
	assert.Equal(t, float64(5), body["expectedRevision"])
	settingsBody, ok := body["settings"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, settingsBody, "maxAgents", "omitted keys must not be sent on PATCH")
	assert.Equal(t, map[string]any{"worker@proj.iam.gserviceaccount.com": "worker-ksa"}, settingsBody["kubernetesServiceAccountMappings"])
	assert.Equal(t, int64(6), got.Revision)
	assert.Equal(t, map[string]string{"worker@proj.iam.gserviceaccount.com": "worker-ksa"}, got.Settings.KubernetesServiceAccountMappings)
}
