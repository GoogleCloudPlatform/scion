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

package hub

// telemetry.cloud.logs.headers (the agents' log destination) is masked in
// the admin server-config GET and restored from a masked echo on PUT, by
// the same rules as telemetry.cloud.headers.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlv3 "gopkg.in/yaml.v3"
)

const storedTelemetryWithLogHeaders = `{"enabled":true,"cloud":{"endpoint":"otel.example.com:4317","headers":{"x-api-key":"real-key"},"logs":{"endpoint":"https://logs.example.com/otlp","protocol":"http","headers":{"Authorization":"Basic real-log-key","X-Scope-OrgID":"tenant-a"}}}}`

func TestGetServerConfigDB_MasksTelemetryLogHeaders(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, fake, ops := newTestDBServer(t)
	fake.seedWithOrigin("telemetry", json.RawMessage(storedTelemetryWithLogHeaders), "managed")
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	v, ok := valueAtPath(decodeJSONValue(t, rr.Body.Bytes()), []string{"telemetry", "cloud", "logs", "headers"})
	require.True(t, ok, "GET body has no telemetry.cloud.logs.headers: %s", rr.Body.String())
	assert.Equal(t, map[string]any{"Authorization": maskedValue, "X-Scope-OrgID": maskedValue}, v)
	endpoint, _ := valueAtPath(decodeJSONValue(t, rr.Body.Bytes()), []string{"telemetry", "cloud", "logs", "endpoint"})
	assert.Equal(t, "https://logs.example.com/otlp", endpoint)
	assert.NotContains(t, rr.Body.String(), "real-log-key")
	assert.NotContains(t, rr.Body.String(), "real-key")

	// The snapshot itself is not masked.
	assert.Equal(t, "Basic real-log-key", ops.Snapshot().TelemetryConfig.Cloud.Logs.Headers["Authorization"])
}

// A GET body echoed back keeps the stored log headers; a real value still
// replaces one.
func TestPutServerConfigDB_TelemetryMaskedLogHeadersEchoKeeps(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, fake, ops := newTestDBServer(t)
	fake.seedWithOrigin("telemetry", json.RawMessage(storedTelemetryWithLogHeaders), "managed")
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	tel, _ := valueAtPath(decodeJSONValue(t, rr.Body.Bytes()), []string{"telemetry"})
	echo, err := json.Marshal(map[string]any{"telemetry": tel})
	require.NoError(t, err)

	rr = putServerConfigDB(t, srv, ops, string(echo))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	stored := decodeJSONValue(t, storedRow(fake, "telemetry").Value)
	logHeaders, _ := valueAtPath(stored, []string{"cloud", "logs", "headers"})
	assert.Equal(t, map[string]any{"Authorization": "Basic real-log-key", "X-Scope-OrgID": "tenant-a"}, logHeaders)
	headers, _ := valueAtPath(stored, []string{"cloud", "headers"})
	assert.Equal(t, map[string]any{"x-api-key": "real-key"}, headers)

	rr = putServerConfigDB(t, srv, ops, `{"telemetry":{"cloud":{"logs":{"headers":{"Authorization":"********","X-Scope-OrgID":"tenant-b"}}}}}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	logHeaders, _ = valueAtPath(decodeJSONValue(t, storedRow(fake, "telemetry").Value), []string{"cloud", "logs", "headers"})
	assert.Equal(t, map[string]any{"Authorization": "Basic real-log-key", "X-Scope-OrgID": "tenant-b"}, logHeaders)
	assert.NotContains(t, string(storedRow(fake, "telemetry").Value), maskedValue)
}

// A masked log header is restored only into an unchanged telemetry.cloud
// block, log destination included, and only when a value is stored.
func TestPutServerConfigDB_TelemetryMaskedLogHeadersRejected(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"changed log endpoint", `{"telemetry":{"cloud":{"logs":{"endpoint":"https://evil.example.com/otlp","headers":{"Authorization":"********"}}}}}`},
		{"changed log protocol", `{"telemetry":{"cloud":{"logs":{"protocol":"grpc","headers":{"Authorization":"********"}}}}}`},
		{"changed cloud endpoint", `{"telemetry":{"cloud":{"endpoint":"other.example.com:4317","logs":{"headers":{"Authorization":"********"}}}}}`},
		{"no stored value", `{"telemetry":{"cloud":{"logs":{"headers":{"X-New":"********"}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv, fake, ops := newTestDBServer(t)
			fake.seedWithOrigin("telemetry", json.RawMessage(storedTelemetryWithLogHeaders), "managed")
			_, err := ops.Refresh(context.Background())
			require.NoError(t, err)

			rr := putServerConfigDB(t, srv, ops, tc.body)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), "telemetry.cloud.logs.headers.")
			assert.Equal(t, int64(1), storedRow(fake, "telemetry").Revision, "nothing is written")
		})
	}
}

// File mode: the GET masks the log headers, a masked echo keeps the stored
// value in settings.yaml, and a masked echo next to a changed log endpoint
// is rejected.
func TestServerConfig_FileMode_TelemetryMaskedLogHeaders(t *testing.T) {
	settingsPath := setTempScionHome(t)
	require.NoError(t, os.WriteFile(settingsPath, []byte(`schema_version: "1"
telemetry:
  cloud:
    logs:
      endpoint: https://logs.example.com/otlp
      protocol: http
      headers:
        Authorization: Basic real-log-key
`), 0600))
	srv := &Server{}
	readLogHeaders := func() map[string]string {
		data, err := os.ReadFile(settingsPath)
		require.NoError(t, err)
		var vs config.VersionedSettings
		require.NoError(t, yamlv3.Unmarshal(data, &vs))
		require.NotNil(t, vs.Telemetry)
		require.NotNil(t, vs.Telemetry.Cloud)
		require.NotNil(t, vs.Telemetry.Cloud.Logs)
		return vs.Telemetry.Cloud.Logs.Headers
	}

	rr := httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "real-log-key")

	rr = httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
		`{"telemetry":{"cloud":{"logs":{"endpoint":"https://evil.example.com/otlp","headers":{"Authorization":"********"}}}}}`))
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Equal(t, map[string]string{"Authorization": "Basic real-log-key"}, readLogHeaders())

	rr = httptest.NewRecorder()
	srv.handleAdminServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
		`{"telemetry":{"cloud":{"logs":{"endpoint":"https://logs.example.com/otlp","headers":{"Authorization":"********"}}}}}`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, map[string]string{"Authorization": "Basic real-log-key"}, readLogHeaders())
}

func TestMaskedTelemetry_LogHeadersDoNotModifyInput(t *testing.T) {
	in := &opsettings.TelemetrySettings{
		V1TelemetryConfig: config.V1TelemetryConfig{
			Cloud: &config.V1TelemetryCloudConfig{Logs: &config.V1TelemetryLogsConfig{
				Endpoint: "e",
				Headers:  map[string]string{"a": "secret", "empty": ""},
			}},
		},
	}
	out := maskedTelemetry(in)
	assert.Equal(t, map[string]string{"a": maskedValue, "empty": ""}, out.Cloud.Logs.Headers)
	assert.Equal(t, "e", out.Cloud.Logs.Endpoint)
	assert.Equal(t, "secret", in.Cloud.Logs.Headers["a"])
	assert.Nil(t, out.Cloud.Headers)
}

func TestTelemetryCloudUnchanged_LogHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, next, cur string
		want            bool
	}{
		{"equal apart from log headers", `{"cloud":{"logs":{"endpoint":"e","headers":{"a":"1"}}}}`, `{"cloud":{"logs":{"endpoint":"e","headers":{"a":"2"}}}}`, true},
		{"empty logs pruned", `{"cloud":{"logs":{"headers":{"a":"1"}}}}`, `{"cloud":{}}`, true},
		{"changed log endpoint", `{"cloud":{"logs":{"endpoint":"x"}}}`, `{"cloud":{"logs":{"endpoint":"e"}}}`, false},
		{"insecure false is a value", `{"cloud":{"logs":{"insecure":false}}}`, `{"cloud":{}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, telemetryCloudUnchanged(json.RawMessage(tc.next), json.RawMessage(tc.cur)))
		})
	}
}
