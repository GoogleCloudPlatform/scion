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

package mcpoauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleConnectionInfo_DisabledOmitsEndpoint(t *testing.T) {
	deps := &minimalDeps{
		exps: map[string]bool{
			experiments.MCPServer: false,
			experiments.MCPOAuth:  true,
		},
		mcpListenerEnabled: true,
		mcpPublicURL:       "https://mcp.example.com",
		mcpPath:            "/mcp",
		caller:             principal.NewAuthenticatedUser("user-1", "user@example.com", "User", "member", "session"),
	}
	svc := New(deps)

	rec := httptest.NewRecorder()
	svc.HandleConnectionInfo(rec, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/connection-info", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	var resp ConnectionInfoResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.Enabled)
	assert.False(t, resp.OAuthEnabled)
	assert.False(t, resp.ListenerEnabled)
	assert.Empty(t, resp.Endpoint)
}

func TestHandleConnectionInfo_EnabledWithOAuthAndEndpoint(t *testing.T) {
	deps := &minimalDeps{
		exps: map[string]bool{
			experiments.MCPServer: true,
			experiments.MCPOAuth:  true,
		},
		mcpListenerEnabled: true,
		mcpPublicURL:       "https://mcp.example.com",
		mcpPath:            "/mcp",
		caller:             principal.NewAuthenticatedUser("user-1", "user@example.com", "User", "member", "session"),
	}
	svc := New(deps)

	rec := httptest.NewRecorder()
	svc.HandleConnectionInfo(rec, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/connection-info", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var resp ConnectionInfoResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Enabled)
	assert.True(t, resp.OAuthEnabled)
	assert.True(t, resp.ListenerEnabled)
	assert.Equal(t, "https://mcp.example.com/mcp", resp.Endpoint)
}

func TestHandleConnectionInfo_EnabledOAuthDisabled(t *testing.T) {
	deps := &minimalDeps{
		exps: map[string]bool{
			experiments.MCPServer: true,
			experiments.MCPOAuth:  false,
		},
		mcpListenerEnabled: false,
		mcpPublicURL:       "https://mcp.example.com/custom",
		caller:             principal.NewAuthenticatedUser("user-1", "user@example.com", "User", "member", "session"),
	}
	svc := New(deps)

	rec := httptest.NewRecorder()
	svc.HandleConnectionInfo(rec, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/connection-info", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var resp ConnectionInfoResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Enabled)
	assert.False(t, resp.OAuthEnabled)
	assert.False(t, resp.ListenerEnabled)
	assert.Equal(t, "https://mcp.example.com/custom", resp.Endpoint)
}

func TestHandleConnectionInfo_EnabledPublicURLUnsetDoesNotFabricate(t *testing.T) {
	deps := &minimalDeps{
		exps: map[string]bool{
			experiments.MCPServer: true,
			experiments.MCPOAuth:  true,
		},
		mcpListenerEnabled: true,
		mcpPublicURL:       "",
		mcpPath:            "/mcp",
		caller:             principal.NewAuthenticatedUser("user-1", "user@example.com", "User", "member", "session"),
	}
	svc := New(deps)

	rec := httptest.NewRecorder()
	svc.HandleConnectionInfo(rec, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/connection-info", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var resp ConnectionInfoResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Enabled)
	assert.False(t, resp.OAuthEnabled, "OAuth fails closed when public_url is unset")
	assert.True(t, resp.ListenerEnabled)
	assert.Empty(t, resp.Endpoint)
}

func TestHandleConnectionInfo_RejectsUnauthenticatedAndWrongMethod(t *testing.T) {
	deps := &minimalDeps{
		exps:      map[string]bool{experiments.MCPServer: true},
		callerErr: ErrCallerUnauthenticated,
	}
	svc := New(deps)

	rec := httptest.NewRecorder()
	svc.HandleConnectionInfo(rec, httptest.NewRequest(http.MethodGet, "/api/v1/mcp/connection-info", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	recPost := httptest.NewRecorder()
	svc.HandleConnectionInfo(recPost, httptest.NewRequest(http.MethodPost, "/api/v1/mcp/connection-info", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, recPost.Code)
	assert.Equal(t, http.MethodGet, recPost.Header().Get("Allow"))
}
