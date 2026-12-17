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
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/spf13/cobra"
)

// hubMCPGrantsClientLoader is overridable in unit tests.
var hubMCPGrantsClientLoader = func() (hubclient.Client, error) {
	_, client, err := loadHubClient()
	return client, err
}

var hubMCPGrantsCmd = &cobra.Command{
	Use:   "mcp-grants",
	Short: "Manage connected MCP OAuth applications",
	Long: `Inspect and revoke OAuth 2.1 grants you have authorized for MCP clients.

Examples:
  scion hub mcp-grants list
  scion hub mcp-grants list --format json
  scion hub mcp-grants revoke <grant-id>`,
}

var hubMCPGrantsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List your authorized MCP OAuth grants",
	Args:  cobra.NoArgs,
	RunE:  runMCPGrantsList,
}

var hubMCPGrantsRevokeCmd = &cobra.Command{
	Use:   "revoke <grant-id>",
	Short: "Revoke an authorized MCP OAuth grant and its tokens",
	Args:  cobra.ExactArgs(1),
	RunE:  runMCPGrantsRevoke,
}

func init() {
	hubCmd.AddCommand(hubMCPGrantsCmd)
	hubMCPGrantsCmd.AddCommand(hubMCPGrantsListCmd)
	hubMCPGrantsCmd.AddCommand(hubMCPGrantsRevokeCmd)
}

func mcpGrantsCommandContext(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

func sanitizeMCPGrantCell(s string) string {
	return safeLine(util.StripControlChars(util.StripANSI(s)))
}

func runMCPGrantsList(cmd *cobra.Command, _ []string) error {
	client, err := hubMCPGrantsClientLoader()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(mcpGrantsCommandContext(cmd), 30*time.Second)
	defer cancel()

	resp, err := client.MCPGrants().List(ctx)
	if err != nil {
		return fmt.Errorf("failed to list MCP OAuth grants: %w", err)
	}

	out := cmd.OutOrStdout()
	if isJSONOutput() {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}

	printMCPGrantsTable(out, resp.Grants)
	return nil
}

func printMCPGrantsTable(out io.Writer, grants []hubclient.MCPGrantInfo) {
	if len(grants) == 0 {
		_, _ = fmt.Fprintln(out, "No connected MCP applications.")
		return
	}

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tCLIENT\tKIND\tBOUNDARY\tSCOPES\tCREATED\tLAST USED")
	for _, g := range grants {
		boundary := g.BoundaryKind
		if boundary == hubclient.BoundaryProject && g.ProjectID != "" {
			boundary = "project:" + g.ProjectID
		}
		lastUsed := "never"
		if g.LastUsedAt != nil {
			lastUsed = clitime.Format(*g.LastUsedAt, clitime.Full)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			sanitizeMCPGrantCell(g.ID),
			sanitizeMCPGrantCell(g.ClientName),
			sanitizeMCPGrantCell(g.ClientKind),
			sanitizeMCPGrantCell(boundary),
			sanitizeMCPGrantCell(strings.Join(g.Scopes, ",")),
			clitime.Format(g.CreatedAt, clitime.Full),
			lastUsed,
		)
	}
	_ = tw.Flush()
}

func runMCPGrantsRevoke(cmd *cobra.Command, args []string) error {
	grantID := strings.TrimSpace(args[0])
	if grantID == "" {
		return newUsageError("grant ID is required")
	}

	client, err := hubMCPGrantsClientLoader()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(mcpGrantsCommandContext(cmd), 30*time.Second)
	defer cancel()

	if err := client.MCPGrants().Revoke(ctx, grantID); err != nil {
		return fmt.Errorf("failed to revoke MCP OAuth grant %s: %w", grantID, err)
	}

	out := cmd.OutOrStdout()
	if isJSONOutput() {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]string{
			"status": "revoked",
			"id":     grantID,
		})
	}

	_, _ = fmt.Fprintf(out, "Revoked MCP OAuth grant %s.\n", grantID)
	return nil
}
