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

var projectJiraStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the project's Jira Cloud link, bindings, and status",
	Long: `Display the project's assigned Atlassian service account, access level,
sharing projects, bound Jira Cloud projects, and readiness status.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if _, err := settingsOutputFormat(); err != nil {
			return err
		}
		client, projectID, err := resolveProjectForJira()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectJiraStatus(ctx, client.Jira(), projectID, cmd.OutOrStdout())
	},
}

func runProjectJiraStatus(ctx context.Context, svc hubclient.JiraService, projectID string, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	info, err := svc.GetProjectJira(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}
	if format != "" {
		return writeStructured(out, format, info)
	}
	printProjectJiraStatus(out, info)
	return nil
}

func printProjectJiraStatus(out io.Writer, info *hubclient.ProjectJiraStatus) {
	if !info.SiteConfigured {
		_, _ = fmt.Fprintln(out, "Jira Site:         not configured")
		return
	}
	_, _ = fmt.Fprintf(out, "Jira Site:         %s\n", singleLine(orDash(info.SiteURL)))
	if info.CloudIDResolved {
		_, _ = fmt.Fprintf(out, "Cloud ID:          %s\n", singleLine(info.CloudID))
	} else {
		_, _ = fmt.Fprintln(out, "Cloud ID:          (unresolved)")
	}

	if !info.Linked || info.ServiceAccount == nil {
		_, _ = fmt.Fprintln(out, "Linked:            no (no Atlassian service account assigned)")
		return
	}

	saLabel := singleLine(info.ServiceAccount.Name)
	if info.ServiceAccount.DisplayName != "" {
		saLabel += " (" + singleLine(info.ServiceAccount.DisplayName) + ")"
	}
	_, _ = fmt.Fprintf(out, "Service Account:   %s\n", saLabel)
	_, _ = fmt.Fprintf(out, "Account ID:        %s\n", singleLine(orDash(info.ServiceAccount.AccountID)))
	_, _ = fmt.Fprintf(out, "ASA Status:        %s\n", singleLine(orDash(info.ServiceAccount.Status.State)))
	_, _ = fmt.Fprintf(out, "Access Level:      %s\n", singleLine(orDash(info.AccessLevel)))
	_, _ = fmt.Fprintf(out, "MCP Available:     %v\n", info.MCPAvailable)
	_, _ = fmt.Fprintf(out, "Triggers Enabled:  %v\n", info.TriggersEnabled)
	if info.Status != nil {
		_, _ = fmt.Fprintf(out, "Link Status:       %s\n", singleLine(orDash(info.Status.State)))
		if info.Status.CheckedAt != nil {
			_, _ = fmt.Fprintf(out, "Last Checked:      %s\n", info.Status.CheckedAt.UTC().Format(time.RFC3339))
		}
	}
	_, _ = fmt.Fprintf(out, "Effective Ready:   %v\n", info.EffectiveReady)

	if len(info.SharedWith) > 0 || info.SharedWithHiddenCount > 0 {
		parts := make([]string, 0, len(info.SharedWith))
		for _, n := range info.SharedWith {
			parts = append(parts, singleLine(n))
		}
		sharedLine := strings.Join(parts, ", ")
		if info.SharedWithHiddenCount > 0 {
			more := fmt.Sprintf("+%d more", info.SharedWithHiddenCount)
			if sharedLine != "" {
				sharedLine += " (" + more + ")"
			} else {
				sharedLine = more
			}
		}
		_, _ = fmt.Fprintf(out, "Shared With:       %s\n", sharedLine)
	}

	_, _ = fmt.Fprintln(out)
	if len(info.Bindings) == 0 {
		_, _ = fmt.Fprintln(out, "Bindings:          (none)")
		return
	}
	_, _ = fmt.Fprintln(out, "Bindings:")
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KEY\tJIRA PROJECT ID\tSTATE\tVERIFIED AT\tERROR")
	for _, b := range info.Bindings {
		verified := "-"
		if !b.VerifiedAt.IsZero() {
			verified = b.VerifiedAt.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			singleLine(b.JiraProjectKey),
			singleLine(b.JiraProjectID),
			singleLine(jiraBindingState(b)),
			verified,
			singleLine(orDash(jiraBindingError(b))),
		)
	}
	_ = tw.Flush()
}

// jiraBindingState returns the derived per-binding state for CLI display,
// falling back to legacy alias fields when connecting to an older Hub.
func jiraBindingState(b hubclient.JiraProjectBinding) string {
	if b.State != "" {
		return b.State
	}
	if b.SiteMismatch {
		return "site_mismatch"
	}
	if jiraBindingError(b) != "" {
		return "proof_failed"
	}
	return "ok"
}

// jiraBindingError returns the binding's error code, preferring the canonical
// last_error_code field over the legacy error_code alias.
func jiraBindingError(b hubclient.JiraProjectBinding) string {
	if b.LastErrorCode != "" {
		return b.LastErrorCode
	}
	return b.ErrorCode
}
