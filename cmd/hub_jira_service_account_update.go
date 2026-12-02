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
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	hubJiraASAUpdateName              string
	hubJiraASAUpdateClientID          string
	hubJiraASAUpdateClientSecretFile  string
	hubJiraASAUpdateMCPAPIKeyFile     string
	hubJiraASAUpdateMCPReadAPIKeyFile string
	hubJiraASAUpdateClearMCPKey       bool
	hubJiraASAUpdateClearMCPReadKey   bool
)

var hubJiraServiceAccountUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Update a Jira Atlassian service account name or rotate credentials",
	Long: `Rename a Hub-pool Atlassian service account, rotate its OAuth or Rovo MCP
credentials via secret files (or '-' for stdin), or clear optional MCP keys.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		req, err := buildHubJiraASAUpdateRequest(cmd)
		if err != nil {
			return err
		}
		svc, ctx, cancel, err := hubJiraClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubJiraServiceAccountUpdate(ctx, svc, args[0], req, cmd.OutOrStdout())
	},
}

func init() {
	hubJiraServiceAccountCmd.AddCommand(hubJiraServiceAccountUpdateCmd)
	f := hubJiraServiceAccountUpdateCmd.Flags()
	f.StringVar(&hubJiraASAUpdateName, "name", "", "New admin label for the Atlassian service account")
	f.StringVar(&hubJiraASAUpdateClientID, "client-id", "", "New Atlassian OAuth 2.0 client_id")
	f.StringVar(&hubJiraASAUpdateClientSecretFile, "client-secret-file", "", "Path to file containing the new OAuth client_secret, or '-' for stdin")
	f.StringVar(&hubJiraASAUpdateMCPAPIKeyFile, "mcp-api-key-file", "", "Path to file containing the new read-write Rovo MCP API key, or '-' for stdin")
	f.StringVar(&hubJiraASAUpdateMCPReadAPIKeyFile, "mcp-read-api-key-file", "", "Path to file containing the new read-only Rovo MCP API key, or '-' for stdin")
	f.BoolVar(&hubJiraASAUpdateClearMCPKey, "clear-mcp-api-key", false, "Remove the stored read-write Rovo MCP API key")
	f.BoolVar(&hubJiraASAUpdateClearMCPReadKey, "clear-mcp-read-api-key", false, "Remove the stored read-only Rovo MCP API key")
}

func buildHubJiraASAUpdateRequest(cmd *cobra.Command) (*hubclient.UpdateJiraServiceAccountRequest, error) {
	f := cmd.Flags()
	if f.Changed("mcp-api-key-file") && hubJiraASAUpdateClearMCPKey {
		return nil, fmt.Errorf("cannot specify both --mcp-api-key-file and --clear-mcp-api-key")
	}
	if f.Changed("mcp-read-api-key-file") && hubJiraASAUpdateClearMCPReadKey {
		return nil, fmt.Errorf("cannot specify both --mcp-read-api-key-file and --clear-mcp-read-api-key")
	}

	if err := checkSingleStdinFlag(
		[2]string{"client-secret-file", hubJiraASAUpdateClientSecretFile},
		[2]string{"mcp-api-key-file", hubJiraASAUpdateMCPAPIKeyFile},
		[2]string{"mcp-read-api-key-file", hubJiraASAUpdateMCPReadAPIKeyFile},
	); err != nil {
		return nil, err
	}

	req := &hubclient.UpdateJiraServiceAccountRequest{}
	anySet := false

	if f.Changed("name") {
		v := strings.TrimSpace(hubJiraASAUpdateName)
		if v == "" {
			return nil, fmt.Errorf("--name must not be empty")
		}
		req.Name = &v
		anySet = true
	}
	if f.Changed("client-id") {
		v := strings.TrimSpace(hubJiraASAUpdateClientID)
		if v == "" {
			return nil, fmt.Errorf("--client-id must not be empty")
		}
		req.ClientID = &v
		anySet = true
	}
	if f.Changed("client-secret-file") {
		v, err := readJiraSecretFile(cmd, "client-secret-file", hubJiraASAUpdateClientSecretFile)
		if err != nil {
			return nil, err
		}
		req.ClientSecret = &v
		anySet = true
	}
	if f.Changed("mcp-api-key-file") {
		v, err := readJiraSecretFile(cmd, "mcp-api-key-file", hubJiraASAUpdateMCPAPIKeyFile)
		if err != nil {
			return nil, err
		}
		req.MCPAPIKey = &v
		anySet = true
	}
	if f.Changed("mcp-read-api-key-file") {
		v, err := readJiraSecretFile(cmd, "mcp-read-api-key-file", hubJiraASAUpdateMCPReadAPIKeyFile)
		if err != nil {
			return nil, err
		}
		req.MCPReadAPIKey = &v
		anySet = true
	}
	if hubJiraASAUpdateClearMCPKey {
		req.ClearMCPAPIKey = true
		anySet = true
	}
	if hubJiraASAUpdateClearMCPReadKey {
		req.ClearMCPReadAPIKey = true
		anySet = true
	}

	if !anySet {
		return nil, fmt.Errorf("at least one update flag must be specified (--name, --client-id, --client-secret-file, --mcp-api-key-file, --mcp-read-api-key-file, --clear-mcp-api-key, or --clear-mcp-read-api-key)")
	}
	return req, nil
}

func runHubJiraServiceAccountUpdate(ctx context.Context, svc hubclient.JiraService, name string, req *hubclient.UpdateJiraServiceAccountRequest, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	existing, err := findJiraServiceAccountByName(ctx, svc, name)
	if err != nil {
		return err
	}
	if req.Updated == nil && !existing.Updated.IsZero() {
		u := existing.Updated
		req.Updated = &u
	}
	sa, err := svc.UpdateServiceAccount(ctx, existing.ID, req)
	if err != nil {
		return err
	}
	if format != "" {
		return writeStructured(out, format, sa)
	}
	printJiraServiceAccountDetail(out, sa)
	return nil
}
