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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPutServerConfigDB_AutoShutoffValidationAndLiveApply(t *testing.T) {
	refusedCases := []struct {
		name      string
		body      string
		wantField string
	}{
		{
			name:      "enabled_without_time_or_timezone",
			body:      `{"server":{"hub":{"auto_shutoff_enabled":true}}}`,
			wantField: "server.hub.auto_shutoff_time",
		},
		{
			name:      "enabled_without_timezone",
			body:      `{"server":{"hub":{"auto_shutoff_enabled":true,"auto_shutoff_time":"17:00"}}}`,
			wantField: "server.hub.auto_shutoff_timezone",
		},
		{
			name:      "invalid_time_format",
			body:      `{"server":{"hub":{"auto_shutoff_time":"5:00"}}}`,
			wantField: "server.hub.auto_shutoff_time",
		},
		{
			name:      "invalid_timezone_local",
			body:      `{"server":{"hub":{"auto_shutoff_timezone":"Local"}}}`,
			wantField: "server.hub.auto_shutoff_timezone",
		},
		{
			name:      "invalid_timezone_right_prefix",
			body:      `{"server":{"hub":{"auto_shutoff_timezone":"right/UTC"}}}`,
			wantField: "server.hub.auto_shutoff_timezone",
		},
		{
			name:      "empty_exempt_project_id",
			body:      `{"server":{"hub":{"auto_shutoff_exempt_projects":[""]}}}`,
			wantField: "server.hub.auto_shutoff_exempt_projects",
		},
		{
			name:      "whitespace_exempt_project_id",
			body:      `{"server":{"hub":{"auto_shutoff_exempt_projects":["proj-1","   "]}}}`,
			wantField: "server.hub.auto_shutoff_exempt_projects",
		},
	}

	for _, tc := range refusedCases {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv, fakeStore, ops := newTestDBServer(t)
			setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)

			rr := httptest.NewRecorder()
			srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", tc.body), ops)
			require.Equal(t, http.StatusUnprocessableEntity, rr.Code, "body=%s resp=%s", tc.body, rr.Body.String())

			entries := settingsErrorEntries(t, rr)
			require.NotEmpty(t, entries)
			found := false
			for _, e := range entries {
				if strings.HasPrefix(e.Field, tc.wantField) {
					found = true
					break
				}
			}
			assert.True(t, found, "expected error field with prefix %q, got %+v", tc.wantField, entries)
			assert.Nil(t, storedRow(fakeStore, "lifecycle"), "refused save must not persist lifecycle row")
		})
	}

	t.Run("accept_dedupe_live_apply_and_clear_guards", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv, fakeStore, ops := newTestDBServer(t)
		ops.server = srv
		setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)

		// Save valid config with duplicate exempt projects -> accepted, deduplicated, applied live.
		rr := httptest.NewRecorder()
		srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{
			"server": {
				"hub": {
					"auto_shutoff_enabled": true,
					"auto_shutoff_time": "17:00",
					"auto_shutoff_timezone": "America/Edmonton",
					"auto_shutoff_exempt_projects": ["proj-b", "proj-a", "proj-b"]
				}
			}
		}`), ops)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

		lc := lifecycleRow(t, fakeStore)
		require.NotNil(t, lc.AutoShutoffEnabled)
		assert.True(t, *lc.AutoShutoffEnabled)
		assert.Equal(t, "17:00", lc.AutoShutoffTime)
		assert.Equal(t, "America/Edmonton", lc.AutoShutoffTimezone)
		assert.Equal(t, []string{"proj-b", "proj-a"}, lc.AutoShutoffExemptProjects)

		srv.mu.RLock()
		assert.True(t, srv.config.AutoShutoffEnabled)
		assert.Equal(t, "17:00", srv.config.AutoShutoffTime)
		assert.Equal(t, "America/Edmonton", srv.config.AutoShutoffTimezone)
		assert.Equal(t, []string{"proj-b", "proj-a"}, srv.config.AutoShutoffExemptProjects)
		srv.mu.RUnlock()

		// GET reflects live values.
		getRR := httptest.NewRecorder()
		srv.handleGetServerConfigDB(getRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
		require.Equal(t, http.StatusOK, getRR.Code)
		var getResp ServerConfigResponse
		require.NoError(t, json.Unmarshal(getRR.Body.Bytes(), &getResp))
		require.NotNil(t, getResp.Server)
		require.NotNil(t, getResp.Server.Hub)
		require.NotNil(t, getResp.Server.Hub.AutoShutoffEnabled)
		assert.True(t, *getResp.Server.Hub.AutoShutoffEnabled)
		assert.Equal(t, "17:00", getResp.Server.Hub.AutoShutoffTime)
		assert.Equal(t, "America/Edmonton", getResp.Server.Hub.AutoShutoffTimezone)
		assert.Equal(t, []string{"proj-b", "proj-a"}, getResp.Server.Hub.AutoShutoffExemptProjects)

		// Clearing time while enabled remains true must be rejected (merged validation).
		clearTimeRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(clearTimeRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"server":{"hub":{"auto_shutoff_time":""}}}`), ops)
		assert.Equal(t, http.StatusUnprocessableEntity, clearTimeRR.Code)

		// Partial update changing only exempt projects to [] clears the list while preserving time/tz/enabled.
		clearExemptRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(clearExemptRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"server":{"hub":{"auto_shutoff_exempt_projects":[]}}}`), ops)
		require.Equal(t, http.StatusOK, clearExemptRR.Code, clearExemptRR.Body.String())

		lc = lifecycleRow(t, fakeStore)
		assert.Empty(t, lc.AutoShutoffExemptProjects)
		assert.Equal(t, "17:00", lc.AutoShutoffTime)
		srv.mu.RLock()
		assert.Empty(t, srv.config.AutoShutoffExemptProjects)
		srv.mu.RUnlock()

		// Disabling allows clearing time & timezone.
		disableRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(disableRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"server":{"hub":{"auto_shutoff_enabled":false,"auto_shutoff_time":"","auto_shutoff_timezone":""}}}`), ops)
		require.Equal(t, http.StatusOK, disableRR.Code, disableRR.Body.String())

		srv.mu.RLock()
		assert.False(t, srv.config.AutoShutoffEnabled)
		assert.Empty(t, srv.config.AutoShutoffTime)
		assert.Empty(t, srv.config.AutoShutoffTimezone)
		srv.mu.RUnlock()
	})
}

func TestPutServerConfigFile_AutoShutoffValidation(t *testing.T) {
	refused := []struct {
		body      string
		wantField string
	}{
		{`{"server":{"hub":{"auto_shutoff_enabled":true}}}`, "server.hub.auto_shutoff_time"},
		{`{"server":{"hub":{"auto_shutoff_time":"25:00"}}}`, "server.hub.auto_shutoff_time"},
		{`{"server":{"hub":{"auto_shutoff_timezone":"Local"}}}`, "server.hub.auto_shutoff_timezone"},
		{`{"server":{"hub":{"auto_shutoff_exempt_projects":["  "]}}}`, "server.hub.auto_shutoff_exempt_projects"},
		// Mixed-case JSON keys must still trigger validation (encoding/json matches case-insensitively).
		{`{"SERVER":{"HUB":{"Auto_Shutoff_Enabled":true,"Auto_Shutoff_Time":"99:99"}}}`, "server.hub.auto_shutoff_time"},
		{`{"server":{"Hub":{"AUTO_SHUTOFF_TIMEZONE":"Local"}}}`, "server.hub.auto_shutoff_timezone"},
	}
	for _, tc := range refused {
		srv := &Server{maintenance: NewMaintenanceState(false, "")}
		setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
		rr, settingsPath := fileModePutServerConfig(t, srv, tc.body)
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, "body=%s resp=%s", tc.body, rr.Body.String())
		entries := settingsErrorEntries(t, rr)
		require.NotEmpty(t, entries)
		assert.True(t, strings.HasPrefix(entries[0].Field, tc.wantField),
			"body=%s: got field %q, want prefix %q", tc.body, entries[0].Field, tc.wantField)
		_, statErr := os.Stat(settingsPath)
		assert.True(t, os.IsNotExist(statErr), "refused file-mode PUT must not write settings.yaml")
	}

	srv := &Server{maintenance: NewMaintenanceState(false, "")}
	setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
	rr, settingsPath := fileModePutServerConfig(t, srv, `{
		"server":{"hub":{
			"auto_shutoff_enabled": true,
			"auto_shutoff_time": "17:00",
			"auto_shutoff_timezone": "America/Edmonton",
			"auto_shutoff_exempt_projects": ["proj-x", "proj-y", "proj-x"]
		}}
	}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	text := string(data)
	assert.Contains(t, text, "auto_shutoff_enabled: true")
	assert.Contains(t, text, "auto_shutoff_time: \"17:00\"")
	assert.Contains(t, text, "auto_shutoff_timezone: America/Edmonton")
	assert.Equal(t, 1, strings.Count(text, "proj-x"), "duplicate exempt project must be deduplicated in settings.yaml:\n%s", text)

	// Mixed-case valid payload must also normalize/deduplicate exempt projects.
	srvMixed := &Server{maintenance: NewMaintenanceState(false, "")}
	setServerExperimentDefault(t, srvMixed, experiments.AutoShutoff, true)
	rrMixed, settingsPathMixed := fileModePutServerConfig(t, srvMixed, `{
		"SERVER":{"HUB":{
			"Auto_Shutoff_Enabled": true,
			"Auto_Shutoff_Time": "18:30",
			"Auto_Shutoff_Timezone": "UTC",
			"Auto_Shutoff_Exempt_Projects": ["proj-m", "proj-n", "proj-m"]
		}}
	}`)
	require.Equal(t, http.StatusOK, rrMixed.Code, rrMixed.Body.String())
	dataMixed, err := os.ReadFile(settingsPathMixed)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(dataMixed), "proj-m"),
		"mixed-case file-mode PUT must deduplicate exempt projects:\n%s", string(dataMixed))
}

func TestPutServerConfigDB_AutoShutoffCarriedForwardDoesNotBlockUnrelatedLifecycleSave(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, fakeStore, ops := newTestDBServer(t)
	ops.server = srv

	// Pre-seed a lifecycle row holding invalid carried-forward auto_shutoff
	// settings (enabled without time + invalid timezone).
	fakeStore.mu.Lock()
	fakeStore.settings["lifecycle"] = &store.HubSetting{
		Section:  "lifecycle",
		Value:    json.RawMessage(`{"auto_shutoff_enabled":true,"auto_shutoff_timezone":"Not/A_Zone","stalled_threshold":"10m"}`),
		Origin:   "seeded",
		Revision: 1,
	}
	fakeStore.mu.Unlock()
	_, refreshErr := ops.Refresh(context.Background())
	require.NoError(t, refreshErr)

	// An admin saving an unrelated lifecycle field (stalled_threshold) must NOT
	// be blocked by the untouched invalid carried-forward auto_shutoff state.
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
		`{"server":{"hub":{"stalled_threshold":"15m"}}}`), ops)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	lc := lifecycleRow(t, fakeStore)
	assert.Equal(t, "15m", lc.StalledThreshold)
	assert.Equal(t, "Not/A_Zone", lc.AutoShutoffTimezone, "untouched carried-forward field stays intact")

	// Live config must still fail-safe with AutoShutoffEnabled=false.
	srv.mu.RLock()
	assert.False(t, srv.config.AutoShutoffEnabled, "ApplySnapshot must keep auto_shutoff disabled when stored fields are invalid")
	srv.mu.RUnlock()

	// Touching any auto_shutoff_* field while hub.auto_shutoff is enabled and
	// the merged row remains invalid must still be rejected with HTTP 422.
	setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
	rrTouched := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rrTouched, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
		`{"server":{"hub":{"auto_shutoff_exempt_projects":["proj-1"]}}}`), ops)
	assert.Equal(t, http.StatusUnprocessableEntity, rrTouched.Code, rrTouched.Body.String())
}

func TestPutServerConfig_AutoShutoffExperimentGating(t *testing.T) {
	assertExperimentDisabled := func(t *testing.T, rr *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
		var resp struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeExperimentDisabled, resp.Error.Code)
		assert.Contains(t, resp.Error.Message, experiments.AutoShutoff)
		assert.Equal(t, experiments.AutoShutoff, resp.Error.Details["experiment"])
	}

	t.Run("db_mode_gates_mutations_allows_echo_clear_and_unrelated", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv, fakeStore, ops := newTestDBServer(t)
		ops.server = srv

		// Default: hub.auto_shutoff is off.
		require.False(t, srv.experimentEnabled(experiments.AutoShutoff))

		for _, body := range []string{
			`{"server":{"hub":{"auto_shutoff_enabled":true,"auto_shutoff_time":"17:00","auto_shutoff_timezone":"UTC"}}}`,
			`{"server":{"hub":{"auto_shutoff_time":"17:00"}}}`,
			`{"server":{"hub":{"auto_shutoff_timezone":"America/Edmonton"}}}`,
			`{"server":{"hub":{"auto_shutoff_exempt_projects":["proj-1"]}}}`,
		} {
			rr := httptest.NewRecorder()
			srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body), ops)
			assertExperimentDisabled(t, rr)
			assert.Nil(t, storedRow(fakeStore, "lifecycle"), "refused save must not persist lifecycle row for %s", body)
		}

		// Enable experiment, save a valid schedule, then disable experiment again.
		setServerExperimentDefault(t, srv, experiments.AutoShutoff, true)
		saveRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(saveRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{
			"server":{"hub":{
				"auto_shutoff_enabled": true,
				"auto_shutoff_time": "17:00",
				"auto_shutoff_timezone": "America/Edmonton",
				"auto_shutoff_exempt_projects": ["proj-a"]
			}}
		}`), ops)
		require.Equal(t, http.StatusOK, saveRR.Code, saveRR.Body.String())

		setServerExperimentDefault(t, srv, experiments.AutoShutoff, false)

		// Unrelated lifecycle save succeeds while experiment is off.
		unrelatedRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(unrelatedRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"server":{"hub":{"stalled_threshold":"15m"}}}`), ops)
		require.Equal(t, http.StatusOK, unrelatedRR.Code, unrelatedRR.Body.String())

		// Echoing stored auto_shutoff_* values alongside another save succeeds.
		echoRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(echoRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{
			"server":{"hub":{
				"stalled_threshold": "12m",
				"auto_shutoff_enabled": true,
				"auto_shutoff_time": "17:00",
				"auto_shutoff_timezone": "America/Edmonton",
				"auto_shutoff_exempt_projects": ["proj-a"]
			}}
		}`), ops)
		require.Equal(t, http.StatusOK, echoRR.Code, echoRR.Body.String())

		// Unnormalized stored exempt projects (whitespace, duplicates, empty)
		// echoed back in normalized form (as GET returns) must not trigger 412.
		_, err := fakeStore.UpsertHubSetting(context.Background(), "lifecycle", json.RawMessage(`{
			"auto_shutoff_enabled": true,
			"auto_shutoff_time": "17:00",
			"auto_shutoff_timezone": "America/Edmonton",
			"auto_shutoff_exempt_projects": [" proj-a ", "proj-a", ""]
		}`), "seed", -1, "seeded")
		require.NoError(t, err)
		unnormEchoRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(unnormEchoRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{
			"server":{"hub":{
				"stalled_threshold": "7m",
				"auto_shutoff_enabled": true,
				"auto_shutoff_time": "17:00",
				"auto_shutoff_timezone": "America/Edmonton",
				"auto_shutoff_exempt_projects": ["proj-a"]
			}}
		}`), ops)
		require.Equal(t, http.StatusOK, unnormEchoRR.Code, unnormEchoRR.Body.String())

		// Changing a stored auto_shutoff_* value while experiment is off returns 412.
		changeRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(changeRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config",
			`{"server":{"hub":{"auto_shutoff_time":"18:00"}}}`), ops)
		assertExperimentDisabled(t, changeRR)

		// Disabling and clearing stored values while experiment is off succeeds.
		clearRR := httptest.NewRecorder()
		srv.handlePutServerConfigDB(clearRR, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{
			"server":{"hub":{
				"auto_shutoff_enabled": false,
				"auto_shutoff_time": "",
				"auto_shutoff_timezone": "",
				"auto_shutoff_exempt_projects": []
			}}
		}`), ops)
		require.Equal(t, http.StatusOK, clearRR.Code, clearRR.Body.String())

		lc := lifecycleRow(t, fakeStore)
		require.NotNil(t, lc.AutoShutoffEnabled)
		assert.False(t, *lc.AutoShutoffEnabled)
		assert.Empty(t, lc.AutoShutoffTime)
		assert.Empty(t, lc.AutoShutoffTimezone)
		assert.Empty(t, lc.AutoShutoffExemptProjects)
	})

	t.Run("file_mode_gates_mutations_allows_clear", func(t *testing.T) {
		srv := &Server{maintenance: NewMaintenanceState(false, "")}
		require.False(t, srv.experimentEnabled(experiments.AutoShutoff))

		rr, settingsPath := fileModePutServerConfig(t, srv, `{
			"server":{"hub":{
				"auto_shutoff_enabled": true,
				"auto_shutoff_time": "17:00",
				"auto_shutoff_timezone": "UTC"
			}}
		}`)
		assertExperimentDisabled(t, rr)
		_, statErr := os.Stat(settingsPath)
		assert.True(t, os.IsNotExist(statErr), "refused file-mode PUT must not write settings.yaml")

		// Explicitly disabling/clearing when experiment is off passes cleanly.
		srvClear := &Server{maintenance: NewMaintenanceState(false, "")}
		rrClear, _ := fileModePutServerConfig(t, srvClear, `{
			"server":{"hub":{
				"auto_shutoff_enabled": false,
				"auto_shutoff_time": "",
				"auto_shutoff_timezone": "",
				"auto_shutoff_exempt_projects": []
			}}
		}`)
		require.Equal(t, http.StatusOK, rrClear.Code, rrClear.Body.String())

		// Unnormalized stored exempt projects in settings.yaml echoed back in
		// normalized form while experiment is off must not fail with 412.
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		scionDir := filepath.Join(dir, ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0o755))
		settingsYAML := `schema_version: "1"
server:
  hub:
    auto_shutoff_enabled: true
    auto_shutoff_time: "17:00"
    auto_shutoff_timezone: "UTC"
    auto_shutoff_exempt_projects:
      - " proj-a "
      - "proj-a"
      - ""
`
		require.NoError(t, os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(settingsYAML), 0o600))
		srvEcho := &Server{maintenance: NewMaintenanceState(false, "")}
		rrEcho := httptest.NewRecorder()
		srvEcho.handlePutServerConfig(rrEcho, adminRequest(http.MethodPut, "/api/v1/admin/server-config", `{
			"server":{"hub":{
				"stalled_threshold": "8m",
				"auto_shutoff_enabled": true,
				"auto_shutoff_time": "17:00",
				"auto_shutoff_timezone": "UTC",
				"auto_shutoff_exempt_projects": ["proj-a"]
			}}
		}`))
		require.Equal(t, http.StatusOK, rrEcho.Code, rrEcho.Body.String())
	})
}

func TestApplySnapshot_AutoShutoffFailSafeOnInvalidOrIncomplete(t *testing.T) {
	srv := &Server{maintenance: NewMaintenanceState(false, "")}

	// Seed valid prior time/timezone while disabled.
	ApplySnapshot(srv, Layer1Snapshot{
		AutoShutoffEnabled:  false,
		AutoShutoffTime:     "17:00",
		AutoShutoffTimezone: "America/Edmonton",
	})
	srv.mu.RLock()
	require.False(t, srv.config.AutoShutoffEnabled)
	require.Equal(t, "17:00", srv.config.AutoShutoffTime)
	require.Equal(t, "America/Edmonton", srv.config.AutoShutoffTimezone)
	srv.mu.RUnlock()

	// Snapshot tries to enable shut-off with an invalid time ("99:99"):
	// must NOT enable shut-off against the stale "17:00" value!
	ApplySnapshot(srv, Layer1Snapshot{
		AutoShutoffEnabled:  true,
		AutoShutoffTime:     "99:99",
		AutoShutoffTimezone: "America/Edmonton",
	})
	srv.mu.RLock()
	assert.False(t, srv.config.AutoShutoffEnabled, "invalid time must force AutoShutoffEnabled=false instead of firing on stale time")
	assert.Equal(t, "17:00", srv.config.AutoShutoffTime)
	srv.mu.RUnlock()

	// Snapshot tries to enable shut-off with an invalid timezone ("Local"):
	// must force AutoShutoffEnabled=false.
	ApplySnapshot(srv, Layer1Snapshot{
		AutoShutoffEnabled:  true,
		AutoShutoffTime:     "18:00",
		AutoShutoffTimezone: "Local",
	})
	srv.mu.RLock()
	assert.False(t, srv.config.AutoShutoffEnabled, "invalid timezone must force AutoShutoffEnabled=false")
	srv.mu.RUnlock()

	// Snapshot tries to enable shut-off with missing time (""):
	// must force AutoShutoffEnabled=false.
	ApplySnapshot(srv, Layer1Snapshot{
		AutoShutoffEnabled:  true,
		AutoShutoffTime:     "",
		AutoShutoffTimezone: "UTC",
	})
	srv.mu.RLock()
	assert.False(t, srv.config.AutoShutoffEnabled, "missing time must force AutoShutoffEnabled=false")
	assert.Empty(t, srv.config.AutoShutoffTime)
	srv.mu.RUnlock()

	// Valid complete snapshot enables cleanly.
	ApplySnapshot(srv, Layer1Snapshot{
		AutoShutoffEnabled:        true,
		AutoShutoffTime:           "18:30",
		AutoShutoffTimezone:       "UTC",
		AutoShutoffExemptProjects: []string{" proj-a ", "proj-b", "proj-a"},
	})
	srv.mu.RLock()
	assert.True(t, srv.config.AutoShutoffEnabled)
	assert.Equal(t, "18:30", srv.config.AutoShutoffTime)
	assert.Equal(t, "UTC", srv.config.AutoShutoffTimezone)
	assert.Equal(t, []string{"proj-a", "proj-b"}, srv.config.AutoShutoffExemptProjects)
	srv.mu.RUnlock()
}

func TestNormalizeAutoShutoffExemptInRaw_NonStringElements(t *testing.T) {
	raw := map[string]any{
		"server": map[string]any{
			"hub": map[string]any{
				"auto_shutoff_exempt_projects": []any{"proj-a", 42, "42", nil, "proj-b"},
			},
		},
	}
	normalizeAutoShutoffExemptInRaw(raw)
	hub := raw["server"].(map[string]any)["hub"].(map[string]any)
	assert.Equal(t, []string{"proj-a", "42", "proj-b"}, hub["auto_shutoff_exempt_projects"])
}
