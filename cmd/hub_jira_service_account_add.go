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
	hubJiraASAAddClientID          string
	hubJiraASAAddClientSecretFile  string
	hubJiraASAAddMCPAPIKeyFile     string
	hubJiraASAAddMCPReadAPIKeyFile string
)

var hubJiraServiceAccountAddCmd = &cobra.Command{
	Use:   "add <name>",
	Short: "Register a Jira Atlassian service account in the Hub pool",
	Long: `Register a new Atlassian service account (ASA) in the Hub pool.

Secrets are read exclusively from files or stdin ('-') and are never accepted
as direct flag values. One trailing newline is trimmed from each secret file.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		req, err := buildHubJiraASAAddRequest(cmd, args[0])
		if err != nil {
			return err
		}
		svc, ctx, cancel, err := hubJiraClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubJiraServiceAccountAdd(ctx, svc, req, cmd.OutOrStdout())
	},
}

func init() {
	hubJiraServiceAccountCmd.AddCommand(hubJiraServiceAccountAddCmd)
	f := hubJiraServiceAccountAddCmd.Flags()
	f.StringVar(&hubJiraASAAddClientID, "client-id", "", "Atlassian OAuth 2.0 client_id (required)")
	f.StringVar(&hubJiraASAAddClientSecretFile, "client-secret-file", "", "Path to file containing the OAuth client_secret, or '-' for stdin (required)")
	f.StringVar(&hubJiraASAAddMCPAPIKeyFile, "mcp-api-key-file", "", "Path to file containing the optional read-write Rovo MCP API key, or '-' for stdin")
	f.StringVar(&hubJiraASAAddMCPReadAPIKeyFile, "mcp-read-api-key-file", "", "Path to file containing the optional read-only Rovo MCP API key, or '-' for stdin")
}

func buildHubJiraASAAddRequest(cmd *cobra.Command, name string) (*hubclient.CreateJiraServiceAccountRequest, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("jira Atlassian service account name is required")
	}
	clientID := strings.TrimSpace(hubJiraASAAddClientID)
	if clientID == "" {
		return nil, fmt.Errorf("--client-id is required")
	}
	if strings.TrimSpace(hubJiraASAAddClientSecretFile) == "" {
		return nil, fmt.Errorf("--client-secret-file is required")
	}
	if err := checkSingleStdinFlag(
		[2]string{"client-secret-file", hubJiraASAAddClientSecretFile},
		[2]string{"mcp-api-key-file", hubJiraASAAddMCPAPIKeyFile},
		[2]string{"mcp-read-api-key-file", hubJiraASAAddMCPReadAPIKeyFile},
	); err != nil {
		return nil, err
	}

	clientSecret, err := readJiraSecretFile(cmd, "client-secret-file", hubJiraASAAddClientSecretFile)
	if err != nil {
		return nil, err
	}

	var mcpKey, mcpReadKey string
	if strings.TrimSpace(hubJiraASAAddMCPAPIKeyFile) != "" {
		mcpKey, err = readJiraSecretFile(cmd, "mcp-api-key-file", hubJiraASAAddMCPAPIKeyFile)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(hubJiraASAAddMCPReadAPIKeyFile) != "" {
		mcpReadKey, err = readJiraSecretFile(cmd, "mcp-read-api-key-file", hubJiraASAAddMCPReadAPIKeyFile)
		if err != nil {
			return nil, err
		}
	}

	return &hubclient.CreateJiraServiceAccountRequest{
		Name:          name,
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		MCPAPIKey:     mcpKey,
		MCPReadAPIKey: mcpReadKey,
	}, nil
}

func runHubJiraServiceAccountAdd(ctx context.Context, svc hubclient.JiraService, req *hubclient.CreateJiraServiceAccountRequest, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	sa, err := svc.CreateServiceAccount(ctx, req)
	if err != nil {
		return err
	}
	if format != "" {
		return writeStructured(out, format, sa)
	}
	printJiraServiceAccountDetail(out, sa)
	return nil
}
