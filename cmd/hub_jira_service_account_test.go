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
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sampleJiraASA() hubclient.JiraServiceAccount {
	now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	mcpOK := true
	return hubclient.JiraServiceAccount{
		ID:                   "11111111-2222-3333-4444-555555555555",
		Name:                 "eng-agents",
		ClientID:             "cid-eng",
		AccountID:            "712020:asa-eng-1",
		DisplayName:          "Scion Eng ASA",
		GrantedScopes:        []string{"read:jira-work", "write:jira-work"},
		MCPKeyPresent:        true,
		MCPKeySetAt:          &now,
		Status:               hubclient.JiraServiceAccountStatus{State: "ok", CheckedAt: &now, MCPOK: &mcpOK},
		AssignedProjectCount: 0,
		AssignedProjects:     []string{},
		Created:              now,
		Updated:              now,
	}
}

func TestHubJiraServiceAccount_ListAndShow(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()

	sa := sampleJiraASA()
	svc := &stubJiraService{
		listASAResp: &hubclient.ListJiraServiceAccountsResponse{
			ServiceAccounts: []hubclient.JiraServiceAccount{sa},
			Total:           1,
		},
	}

	// List text
	outputFormat = ""
	var out bytes.Buffer
	require.NoError(t, runHubJiraServiceAccountList(context.Background(), svc, &out))
	assert.Contains(t, out.String(), "eng-agents")
	assert.Contains(t, out.String(), "712020:asa-eng-1")
	assert.Contains(t, out.String(), "rw")

	// List JSON
	outputFormat = "json"
	out.Reset()
	require.NoError(t, runHubJiraServiceAccountList(context.Background(), svc, &out))
	var listResp hubclient.ListJiraServiceAccountsResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &listResp))
	assert.Equal(t, 1, listResp.Total)
	require.Len(t, listResp.ServiceAccounts, 1)
	assert.Equal(t, "eng-agents", listResp.ServiceAccounts[0].Name)

	// Show text
	outputFormat = ""
	out.Reset()
	require.NoError(t, runHubJiraServiceAccountShow(context.Background(), svc, "eng-agents", &out))
	assert.Contains(t, out.String(), "cid-eng")
	assert.Contains(t, out.String(), "read:jira-work, write:jira-work")
	assert.Contains(t, out.String(), "probe=ok")

	// Show JSON
	outputFormat = "json"
	out.Reset()
	require.NoError(t, runHubJiraServiceAccountShow(context.Background(), svc, "eng-agents", &out))
	var shown hubclient.JiraServiceAccount
	require.NoError(t, json.Unmarshal(out.Bytes(), &shown))
	assert.Equal(t, sa.ID, shown.ID)

	// Show unknown name fails cleanly
	err := runHubJiraServiceAccountShow(context.Background(), svc, "missing", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")

	// Show omits MCP Error Code when no present key is failing, and prints it when one is failing.
	stale := sa
	stale.Status.MCPErrorCode = "mcp_api_token_auth_disabled"
	out.Reset()
	printJiraServiceAccountDetail(&out, &stale)
	assert.NotContains(t, out.String(), "MCP Error Code:", "must not print stale mcp_error_code when present keys are ok")

	failing := sa
	mcpFail := false
	failing.Status.MCPOK = &mcpFail
	failing.Status.MCPErrorCode = "mcp_api_token_auth_disabled"
	out.Reset()
	printJiraServiceAccountDetail(&out, &failing)
	assert.Contains(t, out.String(), "MCP Error Code:   mcp_api_token_auth_disabled")
}

func TestHubJiraServiceAccount_AddReadsFilesAndStdinAndNeverPrintsSecrets(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()
	outputFormat = ""

	dir := t.TempDir()
	const (
		clientSecret = "super-secret-oauth-client-secret-999"
		mcpKey       = "super-secret-mcp-rw-key-888"
		mcpReadKey   = "super-secret-mcp-ro-key-777"
	)
	mcpFile := filepath.Join(dir, "mcp.key")
	mcpReadFile := filepath.Join(dir, "mcp-read.key")
	require.NoError(t, os.WriteFile(mcpFile, []byte(mcpKey+"\r\n"), 0o600))
	require.NoError(t, os.WriteFile(mcpReadFile, []byte(mcpReadKey+"\n"), 0o600))

	cmd := &cobra.Command{Use: "add"}
	f := cmd.Flags()
	f.StringVar(&hubJiraASAAddClientID, "client-id", "", "")
	f.StringVar(&hubJiraASAAddClientSecretFile, "client-secret-file", "", "")
	f.StringVar(&hubJiraASAAddMCPAPIKeyFile, "mcp-api-key-file", "", "")
	f.StringVar(&hubJiraASAAddMCPReadAPIKeyFile, "mcp-read-api-key-file", "", "")
	cmd.SetIn(strings.NewReader(clientSecret + "\n"))

	require.NoError(t, cmd.ParseFlags([]string{
		"--client-id", "cid-eng",
		"--client-secret-file", "-",
		"--mcp-api-key-file", mcpFile,
		"--mcp-read-api-key-file", mcpReadFile,
	}))

	req, err := buildHubJiraASAAddRequest(cmd, "eng-agents")
	require.NoError(t, err)
	assert.Equal(t, "eng-agents", req.Name)
	assert.Equal(t, "cid-eng", req.ClientID)
	assert.Equal(t, clientSecret, req.ClientSecret)
	assert.Equal(t, mcpKey, req.MCPAPIKey)
	assert.Equal(t, mcpReadKey, req.MCPReadAPIKey)

	sa := sampleJiraASA()
	svc := &stubJiraService{createASAResp: &sa}
	var out bytes.Buffer
	require.NoError(t, runHubJiraServiceAccountAdd(context.Background(), svc, req, &out))
	assert.Equal(t, req, svc.lastCreateASA)
	for _, secret := range []string{clientSecret, mcpKey, mcpReadKey} {
		assert.NotContains(t, out.String(), secret, "add output must never contain secret")
	}

	// Two stdin '-' flags must be rejected.
	require.NoError(t, cmd.ParseFlags([]string{
		"--client-id", "cid-eng",
		"--client-secret-file", "-",
		"--mcp-api-key-file", "-",
	}))
	_, err = buildHubJiraASAAddRequest(cmd, "eng-agents")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only one secret flag")
}

func TestHubJiraServiceAccount_UpdateVerifyRemove(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()
	outputFormat = ""

	dir := t.TempDir()
	const rotatedSecret = "rotated-oauth-secret-555"
	secretFile := filepath.Join(dir, "secret.txt")
	require.NoError(t, os.WriteFile(secretFile, []byte(rotatedSecret+"\n"), 0o600))

	cmd := &cobra.Command{Use: "update"}
	f := cmd.Flags()
	f.StringVar(&hubJiraASAUpdateName, "name", "", "")
	f.StringVar(&hubJiraASAUpdateClientID, "client-id", "", "")
	f.StringVar(&hubJiraASAUpdateClientSecretFile, "client-secret-file", "", "")
	f.StringVar(&hubJiraASAUpdateMCPAPIKeyFile, "mcp-api-key-file", "", "")
	f.StringVar(&hubJiraASAUpdateMCPReadAPIKeyFile, "mcp-read-api-key-file", "", "")
	f.BoolVar(&hubJiraASAUpdateClearMCPKey, "clear-mcp-api-key", false, "")
	f.BoolVar(&hubJiraASAUpdateClearMCPReadKey, "clear-mcp-read-api-key", false, "")

	require.NoError(t, cmd.ParseFlags([]string{
		"--name", "eng-v2",
		"--client-secret-file", secretFile,
		"--clear-mcp-read-api-key",
	}))

	req, err := buildHubJiraASAUpdateRequest(cmd)
	require.NoError(t, err)
	require.NotNil(t, req.Name)
	assert.Equal(t, "eng-v2", *req.Name)
	require.NotNil(t, req.ClientSecret)
	assert.Equal(t, rotatedSecret, *req.ClientSecret)
	assert.True(t, req.ClearMCPReadAPIKey)

	sa := sampleJiraASA()
	updatedSA := sa
	updatedSA.Name = "eng-v2"
	svc := &stubJiraService{
		listASAResp:   &hubclient.ListJiraServiceAccountsResponse{ServiceAccounts: []hubclient.JiraServiceAccount{sa}, Total: 1},
		updateASAResp: &updatedSA,
		verifyASAResp: &sa,
	}

	var out bytes.Buffer
	require.NoError(t, runHubJiraServiceAccountUpdate(context.Background(), svc, "eng-agents", req, &out))
	assert.Equal(t, sa.ID, svc.lastUpdateID)
	require.NotNil(t, svc.lastUpdateASA.Updated)
	assert.True(t, svc.lastUpdateASA.Updated.Equal(sa.Updated))
	assert.NotContains(t, out.String(), rotatedSecret)

	// Verify
	out.Reset()
	require.NoError(t, runHubJiraServiceAccountVerify(context.Background(), svc, "eng-agents", &out))
	assert.Equal(t, sa.ID, svc.lastVerifyID)
	assert.Contains(t, out.String(), "Status:           ok")

	// Remove with --force
	out.Reset()
	require.NoError(t, runHubJiraServiceAccountRemove(context.Background(), svc, "eng-agents", true, &out))
	assert.Equal(t, sa.ID, svc.lastDeleteID)
	require.NotNil(t, svc.lastDeleteOpts)
	assert.True(t, svc.lastDeleteOpts.Force)
	assert.Contains(t, out.String(), "Removed Atlassian service account")
}

func TestHubJiraServiceAccountCommands_ModeAndPlatformGates(t *testing.T) {
	for _, path := range []string{
		"hub.jira.service-account",
		"hub.jira.service-account.list",
		"hub.jira.service-account.show",
		"hub.jira.service-account.add",
		"hub.jira.service-account.update",
		"hub.jira.service-account.verify",
		"hub.jira.service-account.remove",
	} {
		assert.False(t, agentAllowed[path], "%q must not be allowed in agent mode", path)
		assert.True(t, windowsAllowed[path], "%q must be allowed on Windows (client-only Hub API)", path)
	}
}
