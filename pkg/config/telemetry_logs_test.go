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

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestTelemetryLogs_SettingsToEnv checks that telemetry.cloud.logs passes
// the settings schema and reaches the agent as the SCION_OTEL_LOG_*
// variables the agent's telemetry pipeline reads.
func TestTelemetryLogs_SettingsToEnv(t *testing.T) {
	data := []byte(`
schema_version: "1"
telemetry:
  cloud:
    provider: gcp
    logs:
      endpoint: "http://loki:3100/otlp"
      protocol: http
      headers:
        X-Scope-OrgID: "tenant-a"
      insecure: true
`)
	validationErrors, err := ValidateSettings(data, "1")
	require.NoError(t, err)
	assert.Empty(t, validationErrors)

	var vs VersionedSettings
	require.NoError(t, yaml.Unmarshal(data, &vs))
	env := TelemetryConfigToEnv(ConvertV1TelemetryToAPI(vs.Telemetry))
	assert.Equal(t, "http://loki:3100/otlp", env["SCION_OTEL_LOG_ENDPOINT"])
	assert.Equal(t, "http", env["SCION_OTEL_LOG_PROTOCOL"])
	assert.JSONEq(t, `{"X-Scope-OrgID":"tenant-a"}`, env["SCION_OTEL_LOG_HEADERS"])
	assert.Equal(t, "true", env["SCION_OTEL_LOG_INSECURE"])
	assert.Equal(t, "gcp", env["SCION_TELEMETRY_CLOUD_PROVIDER"], "the cloud destination keeps its settings")

	bad := []byte(`
schema_version: "1"
telemetry:
  cloud:
    logs:
      protocol: kafka
      tls: {}
`)
	validationErrors, err = ValidateSettings(bad, "1")
	require.NoError(t, err)
	assert.NotEmpty(t, validationErrors, "an unknown protocol and an unknown key should not validate")
}

// TestMergeTelemetryConfig_Logs checks that a later layer's log destination
// overrides the earlier one field by field, merges the headers, and leaves
// the base untouched.
func TestMergeTelemetryConfig_Logs(t *testing.T) {
	insecure, secure := true, false
	base := &api.TelemetryConfig{Cloud: &api.TelemetryCloudConfig{Logs: &api.TelemetryLogs{
		Endpoint: "http://loki-a:3100/otlp",
		Protocol: "http",
		Headers:  map[string]string{"X-Scope-OrgID": "tenant-a", "X-Base": "1"},
		Insecure: &insecure,
	}}}
	override := &api.TelemetryConfig{Cloud: &api.TelemetryCloudConfig{Logs: &api.TelemetryLogs{
		Endpoint: "https://loki-b/otlp",
		Headers:  map[string]string{"X-Scope-OrgID": "tenant-b"},
		Insecure: &secure,
	}}}

	merged := mergeTelemetryConfig(base, override)
	require.NotNil(t, merged.Cloud)
	require.NotNil(t, merged.Cloud.Logs)
	logs := merged.Cloud.Logs
	assert.Equal(t, "https://loki-b/otlp", logs.Endpoint)
	assert.Equal(t, "http", logs.Protocol, "an unset protocol keeps the base value")
	assert.Equal(t, map[string]string{"X-Scope-OrgID": "tenant-b", "X-Base": "1"}, logs.Headers)
	require.NotNil(t, logs.Insecure)
	assert.False(t, *logs.Insecure)

	assert.Equal(t, "http://loki-a:3100/otlp", base.Cloud.Logs.Endpoint, "the base is not modified")
	assert.Equal(t, "tenant-a", base.Cloud.Logs.Headers["X-Scope-OrgID"])
}

// TestLoadVersionedSettings_TelemetryLogsEnv checks that the SCION_OTEL_LOG_*
// variables set telemetry.cloud.logs, as SCION_OTEL_* set telemetry.cloud.
func TestLoadVersionedSettings_TelemetryLogsEnv(t *testing.T) {
	// An empty value counts as unset for the settings loader.
	for _, e := range os.Environ() {
		if key, _, _ := strings.Cut(e, "="); strings.HasPrefix(key, "SCION_") {
			t.Setenv(key, "")
		}
	}
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Chdir(tmpDir)
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".scion"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, ".scion", "settings.yaml"), []byte(`schema_version: "1"
telemetry:
  cloud:
    logs:
      endpoint: "http://yaml-loki:3100/otlp"
      protocol: grpc
`), 0o644))
	t.Setenv("SCION_OTEL_LOG_ENDPOINT", "http://env-loki:3100/otlp")
	t.Setenv("SCION_OTEL_LOG_PROTOCOL", "http")
	t.Setenv("SCION_OTEL_LOG_INSECURE", "true")

	vs, err := LoadVersionedSettings("")
	require.NoError(t, err)
	require.NotNil(t, vs.Telemetry)
	require.NotNil(t, vs.Telemetry.Cloud)
	require.NotNil(t, vs.Telemetry.Cloud.Logs)
	logs := vs.Telemetry.Cloud.Logs
	assert.Equal(t, "http://env-loki:3100/otlp", logs.Endpoint)
	assert.Equal(t, "http", logs.Protocol)
	require.NotNil(t, logs.Insecure)
	assert.True(t, *logs.Insecure)
}
