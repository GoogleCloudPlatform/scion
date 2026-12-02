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
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

const jiraCLIMaxSecretBytes = 64 * 1024

var hubJiraServiceAccountCmd = &cobra.Command{
	Use:   "service-account",
	Short: "Manage Hub-pool Jira Atlassian service accounts",
	Long: `Manage the Hub's pool of Atlassian service accounts (ASAs) used for
Jira Cloud integration.

Credentials are always supplied via files or stdin ('-') and are never
accepted as direct flag values or returned by the Hub.`,
}

func init() {
	hubJiraCmd.AddCommand(hubJiraServiceAccountCmd)
}

// readJiraSecretFile reads a credential from a file path or '-' (stdin) and
// trims at most one trailing newline (\r\n or \n). It never echoes secret bytes
// in error messages.
func readJiraSecretFile(cmd *cobra.Command, flagName, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("--%s is required", flagName)
	}
	var raw []byte
	var err error
	if path == "-" {
		raw, err = readBoundedReader(cmd.InOrStdin(), jiraCLIMaxSecretBytes)
		if err != nil {
			return "", fmt.Errorf("read --%s from stdin: %w", flagName, err)
		}
	} else {
		raw, err = readBoundedFile(path, jiraCLIMaxSecretBytes)
		if err != nil {
			return "", fmt.Errorf("read --%s: %w", flagName, err)
		}
	}
	val := trimOneTrailingNewline(string(raw))
	if strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("--%s contains an empty secret", flagName)
	}
	return val, nil
}

func trimOneTrailingNewline(s string) string {
	if strings.HasSuffix(s, "\r\n") {
		return strings.TrimSuffix(s, "\r\n")
	}
	return strings.TrimSuffix(s, "\n")
}

func checkSingleStdinFlag(flagPaths ...[2]string) error {
	var stdinFlags []string
	for _, fp := range flagPaths {
		if strings.TrimSpace(fp[1]) == "-" {
			stdinFlags = append(stdinFlags, "--"+fp[0])
		}
	}
	if len(stdinFlags) > 1 {
		return fmt.Errorf("only one secret flag may read from stdin ('-'): got %s", strings.Join(stdinFlags, ", "))
	}
	return nil
}

func findJiraServiceAccountByName(ctx context.Context, svc hubclient.JiraService, name string) (*hubclient.JiraServiceAccount, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("jira Atlassian service account name is required")
	}
	resp, err := svc.ListServiceAccounts(ctx)
	if err != nil {
		return nil, err
	}
	for i := range resp.ServiceAccounts {
		if resp.ServiceAccounts[i].Name == name {
			return &resp.ServiceAccounts[i], nil
		}
	}
	return nil, fmt.Errorf("jira Atlassian service account %q not found", name)
}

func printJiraServiceAccountList(out io.Writer, resp *hubclient.ListJiraServiceAccountsResponse) {
	if resp == nil || len(resp.ServiceAccounts) == 0 {
		_, _ = fmt.Fprintln(out, "No Atlassian service accounts registered.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tDISPLAY NAME\tACCOUNT ID\tSTATUS\tMCP KEYS\tPROJECTS")
	for _, sa := range resp.ServiceAccounts {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n",
			sa.Name,
			orDash(sa.DisplayName),
			sa.AccountID,
			orDash(sa.Status.State),
			jiraASAMCPKeysSummary(&sa),
			sa.AssignedProjectCount,
		)
	}
	_ = tw.Flush()
}

func jiraASAMCPKeysSummary(sa *hubclient.JiraServiceAccount) string {
	var parts []string
	if sa.MCPKeyPresent {
		parts = append(parts, "rw")
	}
	if sa.MCPReadKeyPresent {
		parts = append(parts, "read")
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

func printJiraServiceAccountDetail(out io.Writer, sa *hubclient.JiraServiceAccount) {
	_, _ = fmt.Fprintf(out, "ID:               %s\n", sa.ID)
	_, _ = fmt.Fprintf(out, "Name:             %s\n", sa.Name)
	_, _ = fmt.Fprintf(out, "Display Name:     %s\n", orDash(sa.DisplayName))
	_, _ = fmt.Fprintf(out, "Account ID:       %s\n", sa.AccountID)
	_, _ = fmt.Fprintf(out, "Client ID:        %s\n", sa.ClientID)
	scopes := "-"
	if len(sa.GrantedScopes) > 0 {
		scopes = strings.Join(sa.GrantedScopes, ", ")
	}
	_, _ = fmt.Fprintf(out, "Granted Scopes:   %s\n", scopes)
	_, _ = fmt.Fprintf(out, "Status:           %s\n", orDash(sa.Status.State))
	if sa.Status.CheckedAt != nil {
		_, _ = fmt.Fprintf(out, "Last Checked:     %s\n", sa.Status.CheckedAt.UTC().Format(time.RFC3339))
	}
	if sa.Status.LastErrorCode != "" {
		_, _ = fmt.Fprintf(out, "Last Error Code:  %s\n", sa.Status.LastErrorCode)
	}
	_, _ = fmt.Fprintf(out, "MCP Key (RW):     %s\n", formatJiraASAMCPKeyLine(sa.MCPKeyPresent, sa.MCPKeySetAt, sa.Status.MCPOK))
	_, _ = fmt.Fprintf(out, "MCP Key (Read):   %s\n", formatJiraASAMCPKeyLine(sa.MCPReadKeyPresent, sa.MCPReadKeySetAt, sa.Status.MCPReadOK))
	if sa.Status.MCPErrorCode != "" && hasFailingJiraASAMCPKey(sa) {
		_, _ = fmt.Fprintf(out, "MCP Error Code:   %s\n", sa.Status.MCPErrorCode)
	}
	assigned := fmt.Sprintf("%d", sa.AssignedProjectCount)
	if len(sa.AssignedProjects) > 0 {
		assigned = fmt.Sprintf("%d (%s)", sa.AssignedProjectCount, strings.Join(sa.AssignedProjects, ", "))
	}
	_, _ = fmt.Fprintf(out, "Assigned Projects:%s\n", " "+assigned)
	_, _ = fmt.Fprintf(out, "Created:          %s\n", sa.Created.UTC().Format(time.RFC3339))
	_, _ = fmt.Fprintf(out, "Updated:          %s\n", sa.Updated.UTC().Format(time.RFC3339))
}

func hasFailingJiraASAMCPKey(sa *hubclient.JiraServiceAccount) bool {
	if sa.MCPKeyPresent && sa.Status.MCPOK != nil && !*sa.Status.MCPOK {
		return true
	}
	if sa.MCPReadKeyPresent && sa.Status.MCPReadOK != nil && !*sa.Status.MCPReadOK {
		return true
	}
	return false
}

func formatJiraASAMCPKeyLine(present bool, setAt *time.Time, probeOK *bool) string {
	if !present {
		return "not set"
	}
	parts := []string{"set"}
	if setAt != nil {
		parts = append(parts, "since "+setAt.UTC().Format(time.RFC3339))
	}
	if probeOK != nil {
		if *probeOK {
			parts = append(parts, "probe=ok")
		} else {
			parts = append(parts, "probe=failed")
		}
	}
	return strings.Join(parts, ", ")
}
