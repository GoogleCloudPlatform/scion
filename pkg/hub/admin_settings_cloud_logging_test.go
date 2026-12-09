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

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ptone/scion#5664 (interim): telemetry.cloud.cloud_logging is read only at
// startup, so a database-backed server-config PUT refuses a changed value
// with a structured 422 and writes nothing, while an unchanged echo of GET
// is accepted and not written.

const storedTelemetryCloudLogging = `{"enabled":true,"cloud":{"enabled":true,"endpoint":"otel.example.com:4317","cloud_logging":true}}`

// cloudLoggingRefusal decodes the structured 422 of a refused write.
func cloudLoggingRefusal(t *testing.T, rr *httptest.ResponseRecorder) (code string, keys []string) {
	t.Helper()
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details struct {
				Keys []string `json:"keys"`
			} `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body), rr.Body.String())
	assert.NotEmpty(t, body.Error.Message)
	settingsErrorEntries(t, rr)
	return body.Error.Code, body.Error.Details.Keys
}

func writeGlobalSettingsYAML(t *testing.T, home, content string) {
	t.Helper()
	dir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o600))
}

func newCloudLoggingDBServer(t *testing.T) (*Server, *fakeHubSettingStore, *OperationalSettings) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(logging.EnvCloudLogging, "")
	writeGlobalSettingsYAML(t, home, "schema_version: \"1\"\ntelemetry:\n  cloud:\n    cloud_logging: true\n")
	srv, fake, ops := newTestDBServer(t)
	fake.seedWithOrigin("telemetry", json.RawMessage(storedTelemetryCloudLogging), "managed")
	_, err := ops.Refresh(context.Background())
	require.NoError(t, err)
	return srv, fake, ops
}

func TestPutServerConfigDB_CloudLoggingChangeRefused(t *testing.T) {
	for name, body := range map[string]string{
		"changed":         `{"telemetry":{"cloud":{"cloud_logging":false}}}`,
		"null clears":     `{"telemetry":{"cloud":{"cloud_logging":null}}}`,
		"flat dotted":     `{"telemetry.cloud.cloud_logging":false}`,
		"partly dotted":   `{"telemetry.cloud":{"cloud_logging":false}}`,
		"case folded":     `{"Telemetry":{"CLOUD":{"Cloud_Logging":false}}}`,
		"with other keys": `{"default_model":"m1","telemetry":{"enabled":true,"cloud":{"cloud_logging":false}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, fake, ops := newCloudLoggingDBServer(t)
			before := storedRow(fake, "telemetry").Revision
			rr := putServerConfigDB(t, srv, ops, body)
			code, keys := cloudLoggingRefusal(t, rr)
			assert.Equal(t, startupOnlyKeyRejectedCode, code)
			assert.Equal(t, []string{telemetryCloudLoggingKey}, keys)
			row := storedRow(fake, "telemetry")
			assert.Equal(t, before, row.Revision, "a refused PUT writes no telemetry row")
			assert.JSONEq(t, storedTelemetryCloudLogging, string(row.Value))
			assert.Nil(t, storedRow(fake, "general"), "a refused PUT writes no other row")
		})
	}
}

func TestPutServerConfigDB_CloudLoggingEchoAccepted(t *testing.T) {
	srv, fake, ops := newCloudLoggingDBServer(t)
	// GET shows the stored value, so sending it back unchanged is a 200.
	got := getServerConfigDB(t, srv, ops)
	require.NotNil(t, got.Telemetry)
	require.NotNil(t, got.Telemetry.Cloud)
	require.NotNil(t, got.Telemetry.Cloud.CloudLogging)
	require.True(t, *got.Telemetry.Cloud.CloudLogging)

	before := storedRow(fake, "telemetry").Revision
	rr := putServerConfigDB(t, srv, ops, `{"telemetry":{"cloud":{"cloud_logging":true}}}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	row := storedRow(fake, "telemetry")
	assert.Equal(t, before, row.Revision, "an echo alone writes nothing")
	assert.JSONEq(t, storedTelemetryCloudLogging, string(row.Value))

	// An echo next to a real change: the change is saved, cloud_logging
	// stays as stored.
	rr = putServerConfigDB(t, srv, ops, `{"telemetry":{"cloud":{"endpoint":"other.example.com:4317","cloud_logging":true}}}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	cloud, _ := valueAtPath(decodeJSONValue(t, storedRow(fake, "telemetry").Value), []string{"cloud"})
	assert.Equal(t, "other.example.com:4317", cloud.(map[string]any)["endpoint"])
	assert.Equal(t, true, cloud.(map[string]any)["cloud_logging"])
}

// A whole GET body sent back is not refused for cloud_logging.
func TestPutServerConfigDB_CloudLoggingGetRoundTrip(t *testing.T) {
	srv, _, ops := newCloudLoggingDBServer(t)
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfigDB(getRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
	require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())
	rr := putServerConfigDB(t, srv, ops, getRR.Body.String())
	assert.NotContains(t, rr.Body.String(), startupOnlyKeyRejectedCode, rr.Body.String())
}

// Where GET shows no value, false and null are echoes of the omitted
// member; true is a change.
func TestPutServerConfigDB_CloudLoggingUnsetEchoes(t *testing.T) {
	for _, tc := range []struct {
		body     string
		wantCode int
	}{
		{`{"telemetry":{"cloud":{"cloud_logging":false}}}`, http.StatusOK},
		{`{"telemetry":{"cloud":{"cloud_logging":null}}}`, http.StatusOK},
		{`{"telemetry":{"cloud":{"cloud_logging":true}}}`, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.body, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv, fake, ops := newTestDBServer(t)
			rr := putServerConfigDB(t, srv, ops, tc.body)
			require.Equal(t, tc.wantCode, rr.Code, rr.Body.String())
			if row := storedRow(fake, "telemetry"); row != nil {
				assert.NotContains(t, string(row.Value), "cloud_logging", "nothing is stored for the key")
			}
		})
	}
}

// ptone/scion#5893 item 2: where GET omits telemetry.cloud.cloud_logging,
// non-boolean JSON zero values (0, "", {}, []) are not treated as an echo
// and are refused instead of dropped with 200.
func TestPutServerConfigDB_CloudLoggingNonBoolZeroNotEcho(t *testing.T) {
	for name, body := range map[string]string{
		"zero number":  `{"telemetry":{"cloud":{"cloud_logging":0}}}`,
		"empty string": `{"telemetry":{"cloud":{"cloud_logging":""}}}`,
		"empty object": `{"telemetry":{"cloud":{"cloud_logging":{}}}}`,
		"empty array":  `{"telemetry":{"cloud":{"cloud_logging":[]}}}`,
		"flat zero":    `{"telemetry.cloud.cloud_logging":0}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv, fake, ops := newTestDBServer(t)
			rr := putServerConfigDB(t, srv, ops, body)
			code, keys := cloudLoggingRefusal(t, rr)
			assert.Equal(t, startupOnlyKeyRejectedCode, code)
			assert.Equal(t, []string{telemetryCloudLoggingKey}, keys)
			assert.Nil(t, storedRow(fake, "telemetry"), "a refused PUT writes no telemetry row")
		})
	}
}

// ptone/scion#5893 item 1: pin the current refusal order in
// handlePutServerConfigDB — checkCloudLoggingDBWrite runs before
// writeTokenRefusedSettingsKeys, so a non-interactive user access token
// sending a changed cloud_logging alongside a token-refused key gets 422
// startup_only_key_rejected (not 403 forbidden). An unchanged echo drops
// cloud_logging and reaches the 403 token refusal.
func TestPutServerConfigDB_CloudLoggingRefusalPrecedesTokenRefusal(t *testing.T) {
	uatPut := func(srv *Server, ops *OperationalSettings, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, "/api/v1/admin/server-config", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		admin := NewAuthenticatedUser("u1", "admin@example.com", "Admin", "admin", "cli")
		ctx := contextWithCredentialContext(contextWithIdentity(r.Context(), admin), CredentialContext{Kind: CredentialKindUAT})
		rr := httptest.NewRecorder()
		srv.handlePutServerConfigDB(rr, r.WithContext(ctx), ops)
		return rr
	}

	t.Run("changed cloud_logging gets 422 before token refusal", func(t *testing.T) {
		srv, fake, ops := newCloudLoggingDBServer(t)
		before := storedRow(fake, "telemetry").Revision
		rr := uatPut(srv, ops, `{"server":{"hub":{"admin_emails":["x@example.com"]}},"telemetry":{"cloud":{"cloud_logging":false}}}`)
		code, keys := cloudLoggingRefusal(t, rr)
		assert.Equal(t, startupOnlyKeyRejectedCode, code)
		assert.Equal(t, []string{telemetryCloudLoggingKey}, keys)
		assert.Equal(t, before, storedRow(fake, "telemetry").Revision)
		assert.Nil(t, storedRow(fake, "access"))
	})

	t.Run("echoed cloud_logging drops key and reaches 403 token refusal", func(t *testing.T) {
		srv, fake, ops := newCloudLoggingDBServer(t)
		before := storedRow(fake, "telemetry").Revision
		rr := uatPut(srv, ops, `{"server":{"hub":{"admin_emails":["x@example.com"]}},"telemetry":{"cloud":{"cloud_logging":true}}}`)
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.Equal(t, before, storedRow(fake, "telemetry").Revision)
		assert.Nil(t, storedRow(fake, "access"))
	})
}

// ptone/scion#5894 item 2: pin current behaviour for ancestor nulls in
// checkCloudLoggingDBWrite — the walk descends only into non-empty objects on
// the key path, so neither {"telemetry":null} nor {"telemetry":{"cloud":null}}
// is refused by checkCloudLoggingDBWrite (refusing ancestor null stays with
// ptone/scion#5664). Through handlePutServerConfigDB, {"telemetry":{"cloud":null}}
// is accepted and clears the stored cloud_logging value, while {"telemetry":null}
// passes the cloud_logging check and is rejected downstream as
// unclassified_keys_rejected.
func TestPutServerConfigDB_CloudLoggingAncestorNullNotChecked(t *testing.T) {
	t.Run("telemetry.cloud null passes check and clears stored cloud_logging", func(t *testing.T) {
		srv, fake, ops := newCloudLoggingDBServer(t)
		const body = `{"telemetry":{"cloud":null}}`
		cl, err := srv.checkCloudLoggingDBWrite(context.Background(), ops, []byte(body))
		require.NoError(t, err)
		assert.False(t, cl.refused)
		assert.Equal(t, body, string(cl.body))

		rr := putServerConfigDB(t, srv, ops, body)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		row := storedRow(fake, "telemetry")
		require.NotNil(t, row)
		assert.NotContains(t, string(row.Value), "cloud_logging")
	})

	t.Run("telemetry null passes check and hits unclassified_keys_rejected downstream", func(t *testing.T) {
		srv, fake, ops := newCloudLoggingDBServer(t)
		const body = `{"telemetry":null}`
		cl, err := srv.checkCloudLoggingDBWrite(context.Background(), ops, []byte(body))
		require.NoError(t, err)
		assert.False(t, cl.refused)
		assert.Equal(t, body, string(cl.body))

		before := storedRow(fake, "telemetry").Revision
		rr := putServerConfigDB(t, srv, ops, body)
		code, keys := cloudLoggingRefusal(t, rr)
		assert.Equal(t, "unclassified_keys_rejected", code)
		assert.Equal(t, []string{"telemetry"}, keys)
		assert.Equal(t, before, storedRow(fake, "telemetry").Revision)
	})
}

// ptone/scion#5890: on a database-backed hub, GET /api/v1/admin/server-config
// reports the effective startup value of telemetry.cloud.cloud_logging
// (SCION_CLOUD_LOGGING, else settings.yaml), never a stale DB value.
func TestGetServerConfigDB_CloudLoggingEffectiveValue(t *testing.T) {
	t.Run("stale DB true with no env or file omits cloud_logging and preserves snapshot", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv(logging.EnvCloudLogging, "")
		srv, fake, ops := newTestDBServer(t)
		fake.seedWithOrigin("telemetry", json.RawMessage(storedTelemetryCloudLogging), "managed")
		_, err := ops.Refresh(context.Background())
		require.NoError(t, err)

		got := getServerConfigDB(t, srv, ops)
		require.NotNil(t, got.Telemetry)
		require.NotNil(t, got.Telemetry.Cloud)
		assert.Nil(t, got.Telemetry.Cloud.CloudLogging, "stale DB true must not be returned when env and file are unset")
		assert.Equal(t, "otel.example.com:4317", got.Telemetry.Cloud.Endpoint)

		// Snapshot must not be mutated by GET.
		snap := ops.Snapshot()
		require.NotNil(t, snap.TelemetryConfig)
		require.NotNil(t, snap.TelemetryConfig.Cloud)
		require.NotNil(t, snap.TelemetryConfig.Cloud.CloudLogging)
		assert.True(t, *snap.TelemetryConfig.Cloud.CloudLogging)
	})

	t.Run("stale DB true as only telemetry field omits empty cloud and telemetry", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv(logging.EnvCloudLogging, "")
		srv, fake, ops := newTestDBServer(t)
		fake.seedWithOrigin("telemetry", json.RawMessage(`{"cloud":{"cloud_logging":true}}`), "managed")
		_, err := ops.Refresh(context.Background())
		require.NoError(t, err)

		got := getServerConfigDB(t, srv, ops)
		assert.Nil(t, got.Telemetry)
	})

	t.Run("stale DB true with file false returns file false", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(logging.EnvCloudLogging, "")
		writeGlobalSettingsYAML(t, home, "schema_version: \"1\"\ntelemetry:\n  cloud:\n    cloud_logging: false\n")
		srv, fake, ops := newTestDBServer(t)
		fake.seedWithOrigin("telemetry", json.RawMessage(storedTelemetryCloudLogging), "managed")
		_, err := ops.Refresh(context.Background())
		require.NoError(t, err)

		got := getServerConfigDB(t, srv, ops)
		require.NotNil(t, got.Telemetry)
		require.NotNil(t, got.Telemetry.Cloud)
		require.NotNil(t, got.Telemetry.Cloud.CloudLogging)
		assert.False(t, *got.Telemetry.Cloud.CloudLogging)

		// Echo check uses the effective GET view: false is an echo (200), true is refused (422).
		rr := putServerConfigDB(t, srv, ops, `{"telemetry":{"cloud":{"cloud_logging":false}}}`)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		rr = putServerConfigDB(t, srv, ops, `{"telemetry":{"cloud":{"cloud_logging":true}}}`)
		code, keys := cloudLoggingRefusal(t, rr)
		assert.Equal(t, startupOnlyKeyRejectedCode, code)
		assert.Equal(t, []string{telemetryCloudLoggingKey}, keys)
	})

	t.Run("stale DB false with file true returns file true", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(logging.EnvCloudLogging, "")
		writeGlobalSettingsYAML(t, home, "schema_version: \"1\"\ntelemetry:\n  cloud:\n    cloud_logging: true\n")
		srv, fake, ops := newTestDBServer(t)
		fake.seedWithOrigin("telemetry", json.RawMessage(`{"enabled":true,"cloud":{"cloud_logging":false}}`), "managed")
		_, err := ops.Refresh(context.Background())
		require.NoError(t, err)

		got := getServerConfigDB(t, srv, ops)
		require.NotNil(t, got.Telemetry)
		require.NotNil(t, got.Telemetry.Cloud)
		require.NotNil(t, got.Telemetry.Cloud.CloudLogging)
		assert.True(t, *got.Telemetry.Cloud.CloudLogging)
	})

	t.Run("env true overrides file false and DB false", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(logging.EnvCloudLogging, "true")
		writeGlobalSettingsYAML(t, home, "schema_version: \"1\"\ntelemetry:\n  cloud:\n    cloud_logging: false\n")
		srv, fake, ops := newTestDBServer(t)
		fake.seedWithOrigin("telemetry", json.RawMessage(`{"enabled":true,"cloud":{"cloud_logging":false}}`), "managed")
		_, err := ops.Refresh(context.Background())
		require.NoError(t, err)

		got := getServerConfigDB(t, srv, ops)
		require.NotNil(t, got.Telemetry)
		require.NotNil(t, got.Telemetry.Cloud)
		require.NotNil(t, got.Telemetry.Cloud.CloudLogging)
		assert.True(t, *got.Telemetry.Cloud.CloudLogging)
	})

	t.Run("env false overrides file true and DB true", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(logging.EnvCloudLogging, "false")
		writeGlobalSettingsYAML(t, home, "schema_version: \"1\"\ntelemetry:\n  cloud:\n    cloud_logging: true\n")
		srv, fake, ops := newTestDBServer(t)
		fake.seedWithOrigin("telemetry", json.RawMessage(storedTelemetryCloudLogging), "managed")
		_, err := ops.Refresh(context.Background())
		require.NoError(t, err)

		got := getServerConfigDB(t, srv, ops)
		require.NotNil(t, got.Telemetry)
		require.NotNil(t, got.Telemetry.Cloud)
		require.NotNil(t, got.Telemetry.Cloud.CloudLogging)
		assert.False(t, *got.Telemetry.Cloud.CloudLogging)
	})

	t.Run("env true with no DB telemetry row reports cloud_logging true", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv(logging.EnvCloudLogging, "true")
		srv, _, ops := newTestDBServer(t)

		got := getServerConfigDB(t, srv, ops)
		require.NotNil(t, got.Telemetry)
		require.NotNil(t, got.Telemetry.Cloud)
		require.NotNil(t, got.Telemetry.Cloud.CloudLogging)
		assert.True(t, *got.Telemetry.Cloud.CloudLogging)
	})
}

// ptone/scion#5890: reporting the effective cloud_logging value must not add,
// remove, or rename any response field.
func TestGetServerConfigDB_CloudLoggingResponseKeysUnchanged(t *testing.T) {
	sortedKeys := func(m map[string]any) []string {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		return keys
	}

	getRaw := func(envVal, fileYAML string) map[string]any {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(logging.EnvCloudLogging, envVal)
		if fileYAML != "" {
			writeGlobalSettingsYAML(t, home, fileYAML)
		}
		srv, fake, ops := newTestDBServer(t)
		fake.seedWithOrigin("telemetry", json.RawMessage(storedTelemetryCloudLogging), "managed")
		_, err := ops.Refresh(context.Background())
		require.NoError(t, err)

		rr := httptest.NewRecorder()
		srv.handleGetServerConfigDB(rr, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var body map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
		return body
	}

	matching := getRaw("", "schema_version: \"1\"\ntelemetry:\n  cloud:\n    cloud_logging: true\n")
	overridden := getRaw("false", "schema_version: \"1\"\ntelemetry:\n  cloud:\n    cloud_logging: true\n")

	assert.Equal(t, sortedKeys(matching), sortedKeys(overridden), "top-level response keys must be unchanged")
	matchingCloud := matching["telemetry"].(map[string]any)["cloud"].(map[string]any)
	overriddenCloud := overridden["telemetry"].(map[string]any)["cloud"].(map[string]any)
	assert.Equal(t, sortedKeys(matchingCloud), sortedKeys(overriddenCloud), "telemetry.cloud keys must be unchanged")
	assert.Equal(t, false, overriddenCloud["cloud_logging"])
}

// ptone/scion#5890: file-based hubs (no OperationalSettings) keep their
// existing GET /api/v1/admin/server-config behaviour for cloud_logging.
func TestGetServerConfigFile_CloudLoggingUnchanged(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(logging.EnvCloudLogging, "false")
	writeGlobalSettingsYAML(t, home, "schema_version: \"1\"\ntelemetry:\n  cloud:\n    cloud_logging: true\n")

	srv := &Server{}
	rr := httptest.NewRecorder()
	srv.handleGetServerConfig(rr)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var resp ServerConfigResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, "file", resp.SettingsTier)
	require.NotNil(t, resp.Telemetry)
	require.NotNil(t, resp.Telemetry.Cloud)
	require.NotNil(t, resp.Telemetry.Cloud.CloudLogging)
	assert.True(t, *resp.Telemetry.Cloud.CloudLogging, "file-mode GET keeps returning settings.yaml directly")
}
