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

package cmd

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHubEnabledForRole(t *testing.T) {
	assert.True(t, hubEnabledForRole(serverRoleHub, true))
	assert.False(t, hubEnabledForRole(serverRoleHub, false))
	assert.False(t, hubEnabledForRole(serverRoleRelay, true))
	assert.False(t, hubEnabledForRole(serverRoleRelay, false))
	assert.False(t, hubEnabledForRole("other", true))
}

func TestCheckLayer1ServerEnv_HubRefusesAllViolationKinds(t *testing.T) {
	environ := []string{
		"SCION_SERVER_HUB_ADMINEMAILS=admin@example.com",
		"SCION_SERVER_AUTH_AUTHORIZED_DOMAINS=example.com",
		"SCION_SERVER_PROFILES_DEV_RUNTIME=docker",
		"SCION_SERVER_TELEMETRY_ENFORCED=true",
		"SCION_SERVER_ADMIN_MODE=true",
		"SCION_SERVER_HUB_ENDPOINT=https://hub.example.com",
		// Layer-0 variables must not trigger violations.
		"SCION_SERVER_PORT=8080",
		"SCION_SERVER_BASE_URL=https://hub.example.com",
	}

	err := checkLayer1ServerEnv(slog.Default(), environ, serverRoleHub, true)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "hub startup refused:")
	assert.Contains(t, msg, "SCION_SERVER_HUB_ADMINEMAILS")
	assert.Contains(t, msg, "SCION_SEED_SERVER_HUB_ADMINEMAILS")
	assert.Contains(t, msg, "scion admin promote --email <you>")
	assert.Contains(t, msg, "SCION_SERVER_AUTH_AUTHORIZED_DOMAINS")
	assert.Contains(t, msg, "SCION_SEED_SERVER_AUTH_AUTHORIZEDDOMAINS")
	assert.NotContains(t, msg, "SCION_SERVER_PROFILES_DEV_RUNTIME")
	assert.Contains(t, msg, "SCION_SERVER_TELEMETRY_ENFORCED")
	assert.Contains(t, msg, "no seed equivalent; set it in the Web UI or Admin API")
	assert.Contains(t, msg, "SCION_SERVER_ADMIN_MODE")
	assert.Contains(t, msg, "Admin → Maintenance")
	assert.Contains(t, msg, "SCION_SERVER_HUB_ENDPOINT")
	assert.Contains(t, msg, "SCION_SEED_SERVER_HUB_ENDPOINT")
	assert.NotContains(t, msg, "SCION_SERVER_PORT")
	assert.NotContains(t, msg, "SCION_SERVER_BASE_URL")
}

func TestCheckLayer1ServerEnv_HubAcceptsLayer0Only(t *testing.T) {
	environ := []string{
		"SCION_SERVER_PORT=8080",
		"SCION_SERVER_BASE_URL=https://hub.example.com",
		"SCION_SEED_SERVER_HUB_ADMINEMAILS=admin@example.com",
	}
	require.NoError(t, checkLayer1ServerEnv(slog.Default(), environ, serverRoleHub, true))
}

func TestCheckLayer1ServerEnv_BrokerOnlyAcceptsHubEndpointAndWarnsOthers(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// Broker-only with SCION_SERVER_HUB_ENDPOINT alone: no error, no warning.
	err := checkLayer1ServerEnv(logger, []string{"SCION_SERVER_HUB_ENDPOINT=https://hub.example.com"}, serverRoleHub, false)
	require.NoError(t, err)
	assert.Empty(t, buf.String())

	// Broker-only with SCION_SERVER_HUB_ENDPOINT + another Layer-1 var: warns once on the other var only.
	err = checkLayer1ServerEnv(logger, []string{
		"SCION_SERVER_HUB_ENDPOINT=https://hub.example.com",
		"SCION_SERVER_HUB_ADMINEMAILS=admin@example.com",
	}, serverRoleHub, false)
	require.NoError(t, err)
	logOut := buf.String()
	assert.Equal(t, 1, strings.Count(logOut, "level=WARN"), "expected exactly one WARN record: %s", logOut)
	assert.Contains(t, logOut, "SCION_SERVER_HUB_ADMINEMAILS")
	assert.NotContains(t, logOut, "SCION_SERVER_HUB_ENDPOINT")

	// Standalone MCP (!hubEnabled) with SCION_SERVER_MCP_PUBLICURL alone: no error, no warning.
	buf.Reset()
	err = checkLayer1ServerEnv(logger, []string{"SCION_SERVER_MCP_PUBLICURL=https://mcp.example.com"}, serverRoleHub, false)
	require.NoError(t, err)
	assert.Empty(t, buf.String())

	// Hub-enabled process with SCION_SERVER_MCP_PUBLICURL: fails startup.
	err = checkLayer1ServerEnv(logger, []string{"SCION_SERVER_MCP_PUBLICURL=https://mcp.example.com"}, serverRoleHub, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SCION_SERVER_MCP_PUBLICURL")
}

func TestCheckLayer1ServerEnv_RelayWarnsAllIncludingHubEndpoint(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	err := checkLayer1ServerEnv(logger, []string{
		"SCION_SERVER_HUB_ENDPOINT=https://hub.example.com",
		"SCION_SERVER_HUB_ADMINEMAILS=admin@example.com",
	}, serverRoleRelay, false)
	require.NoError(t, err)
	logOut := buf.String()
	assert.Equal(t, 1, strings.Count(logOut, "level=WARN"), "expected exactly one WARN record: %s", logOut)
	assert.Contains(t, logOut, "SCION_SERVER_HUB_ENDPOINT")
	assert.Contains(t, logOut, "SCION_SERVER_HUB_ADMINEMAILS")
}

func TestLoadAndReconcileConfig_WorkstationRefusesLayer1Env(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_SERVER_HUB_ADMINEMAILS", "admin@example.com")

	savedRole := serverRole
	savedHosted := hostedMode
	savedHub := enableHub
	savedBroker := enableRuntimeBroker
	savedWeb := enableWeb
	savedDevAuth := enableDevAuth
	savedAutoProvide := serverAutoProvide
	savedHost := hubHost
	savedConfigPath := serverConfigPath
	t.Cleanup(func() {
		serverRole = savedRole
		hostedMode = savedHosted
		enableHub = savedHub
		enableRuntimeBroker = savedBroker
		enableWeb = savedWeb
		enableDevAuth = savedDevAuth
		serverAutoProvide = savedAutoProvide
		hubHost = savedHost
		serverConfigPath = savedConfigPath
	})

	serverRole = serverRoleHub
	hostedMode = false
	enableHub = false
	serverConfigPath = ""

	cmd := &cobra.Command{Use: "start"}
	cmd.Flags().Bool("hosted", false, "")
	cmd.Flags().Bool("production", false, "")
	cmd.Flags().Bool("enable-hub", false, "")
	cmd.Flags().Bool("enable-runtime-broker", false, "")
	cmd.Flags().Bool("enable-web", false, "")
	cmd.Flags().Bool("dev-auth", false, "")
	cmd.Flags().Bool("auto-provide", false, "")
	cmd.Flags().String("host", "", "")
	cmd.Flags().String("storage-bucket", "", "")

	_, err := loadAndReconcileConfig(cmd)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub startup refused:")
	assert.Contains(t, err.Error(), "SCION_SERVER_HUB_ADMINEMAILS")
	assert.Contains(t, err.Error(), "SCION_SEED_SERVER_HUB_ADMINEMAILS")
}
