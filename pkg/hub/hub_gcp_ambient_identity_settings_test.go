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

package hub

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// server.hub.gcp_ambient_identity controls whether the Hub adopts ambient GCP
// credentials at startup, so it is startup config only: every settings write
// path answers 422 for it (file, DB, and workstation mode), and GET leaves it
// out so an echo of GET is not refused.

var hubGCPAmbientIdentityBodies = map[string]string{
	"nested true":     `{"server":{"hub":{"gcp_ambient_identity":true}}}`,
	"nested false":    `{"server":{"hub":{"gcp_ambient_identity":false}}}`,
	"flat dotted":     `{"server.hub.gcp_ambient_identity":true}`,
	"partly dotted":   `{"server.hub":{"gcp_ambient_identity":true}}`,
	"case folded":     `{"Server":{"HUB":{"GCP_Ambient_Identity":true}}}`,
	"null value":      `{"server":{"hub":{"gcp_ambient_identity":null}}}`,
	"with other keys": `{"default_model":"m1","server":{"hub":{"gcp_ambient_identity":true,"auto_suspend_stalled":true}}}`,
}

func TestNeverAPIWritable_HubGCPAmbientIdentityRefusedInFileMode(t *testing.T) {
	for name, body := range hubGCPAmbientIdentityBodies {
		t.Run(name, func(t *testing.T) {
			srv := &Server{}
			rr, settingsPath := fileModePutServerConfig(t, srv, body)
			assert.Equal(t, []string{config.HubGCPAmbientIdentityKey}, tiaErrorKeys(t, rr))
			_, err := os.Stat(settingsPath)
			assert.True(t, os.IsNotExist(err), "a refused PUT writes no settings file")
		})
	}
}

func TestNeverAPIWritable_HubGCPAmbientIdentityRefusedInDBAndWorkstationMode(t *testing.T) {
	for _, workstation := range []bool{false, true} {
		for name, body := range hubGCPAmbientIdentityBodies {
			t.Run(map[bool]string{false: "db", true: "workstation"}[workstation]+"/"+name, func(t *testing.T) {
				settingsPath := workstationHome(t)
				srv, st, _ := newSQLiteHubInMode(t, workstation, nil)
				require.Equal(t, workstation, srv.layer0Editable())
				before := hubSettingRevisions(t, st)
				rr := putServerConfig(t, srv, body)
				assert.Equal(t, []string{config.HubGCPAmbientIdentityKey}, tiaErrorKeys(t, rr))
				data, err := os.ReadFile(settingsPath)
				require.NoError(t, err)
				assert.NotContains(t, string(data), "gcp_ambient_identity")
				assert.Equal(t, before, hubSettingRevisions(t, st), "a refused PUT writes no DB row")
			})
		}
	}
}

func TestNeverAPIWritable_HubGCPAmbientIdentityHasNoDBSection(t *testing.T) {
	layer1, layer0, _ := opsettings.ClassifyKeys([]string{config.HubGCPAmbientIdentityKey})
	assert.Empty(t, layer1, "no Layer-1 section can store server.hub.gcp_ambient_identity")
	assert.Equal(t, []string{config.HubGCPAmbientIdentityKey}, layer0)
}

func writeHubGCPAmbientIdentitySettings(t *testing.T) string {
	t.Helper()
	settingsPath := tempSettingsHome(t)
	yaml := "schema_version: \"1\"\nserver:\n  hub:\n    gcp_ambient_identity: true\n"
	require.NoError(t, os.WriteFile(settingsPath, []byte(yaml), 0o644))
	return settingsPath
}

func TestNeverAPIWritable_FileModeGetDoesNotEchoHubGCPAmbientIdentity(t *testing.T) {
	settingsPath := writeHubGCPAmbientIdentitySettings(t)
	srv := &Server{}
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfig(getRR)
	require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())
	assert.NotContains(t, getRR.Body.String(), "gcp_ambient_identity")

	echo := httptest.NewRecorder()
	srv.handleAdminServerConfig(echo, adminRequest(http.MethodPut, "/api/v1/admin/server-config", getRR.Body.String()))
	assert.Equal(t, http.StatusOK, echo.Code, echo.Body.String())

	after, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.Contains(t, string(after), "gcp_ambient_identity: true", "the file value is preserved")
}

func TestNeverAPIWritable_DBAndWorkstationGetDoesNotEchoHubGCPAmbientIdentity(t *testing.T) {
	for _, workstation := range []bool{false, true} {
		t.Run(map[bool]string{false: "db", true: "workstation"}[workstation], func(t *testing.T) {
			settingsPath := writeHubGCPAmbientIdentitySettings(t)
			srv, _, ops := newSQLiteHubInMode(t, workstation, nil)
			getRR := httptest.NewRecorder()
			srv.handleGetServerConfigDB(getRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
			require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())
			assert.NotContains(t, getRR.Body.String(), "gcp_ambient_identity")

			echo := putServerConfig(t, srv, getRR.Body.String())
			assert.NotContains(t, echo.Body.String(), config.HubGCPAmbientIdentityKey, echo.Body.String())
			data, err := os.ReadFile(settingsPath)
			require.NoError(t, err)
			assert.Contains(t, string(data), "gcp_ambient_identity: true", "the file value is preserved")
		})
	}
}

func TestNeverAPIWritable_EnvOverridesHideHubGCPAmbientIdentity(t *testing.T) {
	t.Setenv("SCION_SERVER_HUB_GCPAMBIENTIDENTITY", "true")
	t.Setenv("SCION_SERVER_LOGLEVEL", "warn")
	require.Contains(t, opsettings.DetectLayer0EnvOverrides(config.LoadEnvKoanf()), config.HubGCPAmbientIdentityKey,
		"control: the environment variable sets server.hub.gcp_ambient_identity")

	writeHubGCPAmbientIdentitySettings(t)
	srv := &Server{}
	fileRR := httptest.NewRecorder()
	srv.handleGetServerConfig(fileRR)
	require.Equal(t, http.StatusOK, fileRR.Code, fileRR.Body.String())
	assert.Contains(t, fileRR.Body.String(), "server.log_level", "control: env overrides are listed")
	assert.NotContains(t, fileRR.Body.String(), config.HubGCPAmbientIdentityKey)

	db, st, _ := newSQLiteHubInMode(t, false, nil)
	ops := NewOperationalSettings(st, emptyKoanf(), config.LoadEnvKoanf())
	_, err := ops.Refresh(t.Context())
	require.NoError(t, err)
	require.Contains(t, ops.EnvOverriddenKeys(), config.HubGCPAmbientIdentityKey,
		"control: the DB-mode settings see the environment variable")
	dbRR := httptest.NewRecorder()
	db.handleGetServerConfigDB(dbRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""), ops)
	require.Equal(t, http.StatusOK, dbRR.Code, dbRR.Body.String())
	assert.Contains(t, dbRR.Body.String(), `"server.log_level"`, "control: env overrides are listed")
	assert.NotContains(t, dbRR.Body.String(), config.HubGCPAmbientIdentityKey)
}
