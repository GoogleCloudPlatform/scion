//go:build !no_sqlite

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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminServerConfig_MCP_PreconfigAndLiveReloadStaticClients(t *testing.T) {
	settingsPath := workstationHome(t)
	require.NoError(t, os.WriteFile(settingsPath, []byte(
		"schema_version: \"1\"\nserver:\n  mcp:\n    host: 127.0.0.1\n    port: 9821\n    hub_endpoint: https://internal-hub.example.com\n",
	), 0o644))

	srv, _, _ := newSQLiteHubInMode(t, false, nil)
	// Confirm both MCP experiments are disabled by default (pre-configuration allowed).
	require.False(t, srv.experimentEnabled(experiments.MCPServer))
	require.False(t, srv.experimentEnabled(experiments.MCPOAuth))

	// 1. Save oauth.static_clients only -> live-reloadable (requires_restart == false).
	putClientsBody := `{
		"server": {
			"mcp": {
				"oauth": {
					"static_clients": [
						{
							"client_id": "claude-desktop",
							"client_name": "Claude Desktop",
							"redirect_uris": ["http://127.0.0.1:8765/callback"],
							"allowed_scopes": ["mcp:messaging:read", "mcp:messaging"]
						}
					]
				}
			}
		}
	}`
	rr := putServerConfig(t, srv, putClientsBody)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var putResp struct {
		Reload struct {
			AppliedKeys    []string `json:"applied_keys"`
			PendingRestart []string `json:"pending_restart"`
		} `json:"reload"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &putResp))
	assert.Empty(t, putResp.Reload.PendingRestart, "oauth.static_clients alone must not require restart")
	assert.Contains(t, putResp.Reload.AppliedKeys, "server.mcp.oauth.static_clients")

	// Verify mcpOAuthDeps.StaticClients() immediately reflects the new client without restart.
	deps := mcpOAuthDeps{s: srv}
	clients := deps.StaticClients()
	require.Len(t, clients, 1)
	assert.Equal(t, "claude-desktop", clients[0].ClientID)
	assert.Equal(t, "Claude Desktop", clients[0].ClientName)
	assert.Equal(t, []string{"http://127.0.0.1:8765/callback"}, clients[0].RedirectURIs)
	assert.Equal(t, []string{"mcp:messaging:read", "mcp:messaging"}, clients[0].AllowedScopes)

	// 2. Save listener options -> requires_restart == true, preserves static_clients.
	putListenerBody := `{
		"server": {
			"mcp": {
				"enabled": true,
				"path": "/custom-mcp",
				"public_url": "https://mcp.example.com",
				"allowed_origins": ["https://app.example.com"],
				"max_streams_per_principal": 12,
				"stream_wait": "45s"
			}
		}
	}`
	rr = putServerConfig(t, srv, putListenerBody)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	putResp = struct {
		Reload struct {
			AppliedKeys    []string `json:"applied_keys"`
			PendingRestart []string `json:"pending_restart"`
		} `json:"reload"`
	}{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &putResp))
	assert.ElementsMatch(t, []string{
		"server.mcp.enabled",
		"server.mcp.path",
		"server.mcp.public_url",
		"server.mcp.allowed_origins",
		"server.mcp.max_streams_per_principal",
		"server.mcp.stream_wait",
	}, putResp.Reload.PendingRestart, "listener options must be reported as pending_restart")

	// Static clients preserved across partial PUT (bodyMergedSections).
	clients = deps.StaticClients()
	require.Len(t, clients, 1)
	assert.Equal(t, "claude-desktop", clients[0].ClientID)

	// 3. GET returns merged Layer-0 host/port + Layer-1 fields, and blanks hub_endpoint.
	getRR := httptest.NewRecorder()
	srv.handleAdminServerConfig(getRR, adminRequest(http.MethodGet, "/api/v1/admin/server-config", ""))
	require.Equal(t, http.StatusOK, getRR.Code, getRR.Body.String())
	assert.NotContains(t, getRR.Body.String(), "internal-hub.example.com")

	var got ServerConfigDBResponse
	require.NoError(t, json.Unmarshal(getRR.Body.Bytes(), &got))
	require.NotNil(t, got.Server)
	require.NotNil(t, got.Server.MCP)
	assert.Equal(t, "127.0.0.1", got.Server.MCP.Host)
	assert.Equal(t, 9821, got.Server.MCP.Port)
	assert.Empty(t, got.Server.MCP.HubEndpoint)
	assert.True(t, got.Server.MCP.Enabled)
	assert.Equal(t, "/custom-mcp", got.Server.MCP.Path)
	assert.Equal(t, "https://mcp.example.com", got.Server.MCP.PublicURL)
	assert.Equal(t, []string{"https://app.example.com"}, got.Server.MCP.AllowedOrigins)
	assert.Equal(t, 12, got.Server.MCP.MaxStreamsPerPrincipal)
	assert.Equal(t, "45s", got.Server.MCP.StreamWait)
	require.NotNil(t, got.Server.MCP.OAuth)
	require.Len(t, got.Server.MCP.OAuth.StaticClients, 1)
	assert.Equal(t, "claude-desktop", got.Server.MCP.OAuth.StaticClients[0].ClientID)

	// 4. Clearing static_clients to [] live-reloads to empty slice (not stale startup).
	rr = putServerConfig(t, srv, `{"server":{"mcp":{"oauth":{"static_clients":[]}}}}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Empty(t, deps.StaticClients())
}

func TestAdminServerConfig_MCP_RejectsLayer0AndInvalidValues(t *testing.T) {
	workstationHome(t)
	srv, _, _ := newSQLiteHubInMode(t, false, nil)

	// Hosted hub rejects Layer-0 host/port with 422.
	rr := putServerConfig(t, srv, `{"server":{"mcp":{"host":"0.0.0.0","port":9825}}}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	// Invalid stream_wait (>55s) rejected with 422 validation_error.
	rr = putServerConfig(t, srv, `{"server":{"mcp":{"stream_wait":"60s"}}}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	// Invalid public_url (plaintext non-loopback) rejected with 422 validation_error.
	rr = putServerConfig(t, srv, `{"server":{"mcp":{"public_url":"http://mcp.example.com"}}}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	// Invalid static client (duplicate client_id) rejected with 422 validation_error.
	rr = putServerConfig(t, srv, `{"server":{"mcp":{"oauth":{"static_clients":[{"client_id":"dup","redirect_uris":["https://a.example.com/cb"]},{"client_id":"dup","redirect_uris":["https://b.example.com/cb"]}]}}}}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())

	// Token write classification for mcp section is refused.
	assert.Equal(t, settingsTokenRefused, serverConfigTokenSections[opsettings.MCPSectionName])
	assert.Equal(t, settingsTokenRefused, serverConfigKeyTokenClass("server.mcp.public_url"))
	assert.Equal(t, settingsTokenRefused, serverConfigKeyTokenClass("server.mcp.oauth.static_clients"))

	// ApplyStartupMCPFromSnapshot sets startup URL/path once.
	ApplyStartupMCPFromSnapshot(srv, Layer1Snapshot{
		MCPPublicURL: "https://mcp.example.com",
		MCPPath:      "/mcp-v2",
		MCPOAuthStaticClients: []config.MCPOAuthStaticClientConfig{
			{ClientID: "boot-client", RedirectURIs: []string{"https://boot.example.com/cb"}},
		},
		MCPHasOAuthStaticClients: true,
	})
	assert.Equal(t, "https://mcp.example.com", srv.config.MCPPublicURL)
	assert.Equal(t, "/mcp-v2", srv.config.MCPPath)
}
