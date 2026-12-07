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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// ── ptone/scion#3071: the file-tier PUT validates the effective GCP pair ──

// TestPutServerConfigFile_HubDefaultGCPIdentity_EnvModeDecides: Layer-1
// SCION_SERVER_DEFAULTGCPIDENTITYMODE is ignored by LoadEnvKoanf, so
// settings.yaml's stored mode (assign) decides and clearing the service
// account is refused with 422.
func TestPutServerConfigFile_HubDefaultGCPIdentity_EnvModeDecides(t *testing.T) {
	srv, s, settingsPath := fileModeGCPIdentityServer(t)
	setMode(srv, SAAssignCheckEnforce)
	sa := gcpIdentitySettingsSA(t, s, store.ScopeHub, "hub", true)
	put := func(body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		srv.handlePutServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
		return rr
	}
	rr := put(fmt.Sprintf(`{"default_gcp_identity_mode":"assign","default_gcp_identity_service_account_id":%q}`, sa.ID))
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	t.Setenv("SCION_SERVER_DEFAULTGCPIDENTITYMODE", "block")
	rr = put(`{"default_gcp_identity_service_account_id":""}`)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code,
		"Layer-1 env mode is ignored, so stored assign requires an account; body: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "requires a service account")
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "default_gcp_identity_mode: assign", "the stored mode is unchanged")
	require.NotContains(t, string(data), "block", "the environment value is not written")
}

// TestPutServerConfigFile_HubDefaultGCPIdentity_EnvAssignNeedsAccount: Layer-1
// SCION_SERVER_DEFAULTGCPIDENTITYMODE=assign is ignored by LoadEnvKoanf, so a
// PUT when settings.yaml has no mode is accepted without an account.
func TestPutServerConfigFile_HubDefaultGCPIdentity_EnvAssignNeedsAccount(t *testing.T) {
	srv, _, _ := fileModeGCPIdentityServer(t)
	setMode(srv, SAAssignCheckEnforce)
	put := func(body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		srv.handlePutServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
		return rr
	}
	t.Setenv("SCION_SERVER_DEFAULTGCPIDENTITYMODE", "assign")
	rr := put(`{"default_gcp_identity_service_account_id":""}`)
	require.Equal(t, http.StatusOK, rr.Code, "Layer-1 env mode is ignored; body: %s", rr.Body.String())
}

// TestEffectiveFileGCPIdentity: each key comes from the environment only
// when the environment sets it.
func TestEffectiveFileGCPIdentity(t *testing.T) {
	merged := map[string]any{"default_gcp_identity_mode": "assign", "default_gcp_identity_service_account_id": "file-sa"}
	got := effectiveFileGCPIdentity(newEnvKoanf(t, map[string]any{}), merged)
	require.Equal(t, "assign", got.DefaultGCPIdentityMode)
	require.Equal(t, "file-sa", got.DefaultGCPIdentityServiceAccountID)

	got = effectiveFileGCPIdentity(newEnvKoanf(t, map[string]any{"default_gcp_identity_mode": "block"}), merged)
	require.Equal(t, "block", got.DefaultGCPIdentityMode)
	require.Equal(t, "file-sa", got.DefaultGCPIdentityServiceAccountID)

	got = effectiveFileGCPIdentity(nil, merged)
	require.Equal(t, "assign", got.DefaultGCPIdentityMode)
}

// TestPutServerConfigFile_HubDefaultGCPIdentity_PinWarning: Layer-1
// SCION_SERVER_DEFAULTGCPIDENTITYMODE is ignored and cannot pin the mode, so
// clearing the service account while settings.yaml says assign is refused
// rather than accepted with a pin warning.
func TestPutServerConfigFile_HubDefaultGCPIdentity_PinWarning(t *testing.T) {
	srv, s, _ := fileModeGCPIdentityServer(t)
	setMode(srv, SAAssignCheckEnforce)
	sa := gcpIdentitySettingsSA(t, s, store.ScopeHub, "hub", true)
	put := func(body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		srv.handlePutServerConfig(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body))
		return rr
	}
	// Control: no env key; a valid pair gives no warning.
	rr := put(fmt.Sprintf(`{"default_gcp_identity_mode":"assign","default_gcp_identity_service_account_id":%q}`, sa.ID))
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	require.Empty(t, gcpPinWarnings(putWarnings(t, rr)))

	t.Setenv("SCION_SERVER_DEFAULTGCPIDENTITYMODE", "block")
	// Control: env set, but the stored pair (assign + account) is valid alone.
	rr = put(fmt.Sprintf(`{"default_gcp_identity_service_account_id":%q}`, sa.ID))
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	require.Empty(t, gcpPinWarnings(putWarnings(t, rr)))

	// Clearing the account leaves stored assign without one: refused because
	// Layer-1 env does not pin the mode.
	rr = put(`{"default_gcp_identity_service_account_id":""}`)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, "body: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "requires a service account")
}

// gcpPinWarnings filters warnings to the stored-pair pin warning.
func gcpPinWarnings(all []string) []string {
	var out []string
	for _, w := range all {
		if strings.Contains(w, "default GCP identity saved in settings.yaml is not valid on its own") {
			out = append(out, w)
		}
	}
	return out
}
