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

var hubJiraLinksCmd = &cobra.Command{
	Use:   "links",
	Short: "List all Jira-linked Scion projects (hub admin)",
	Long: `List every Scion project linked to Jira Cloud along with its assigned
Atlassian service account, access level, bound Jira project keys, and status.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		svc, ctx, cancel, err := hubJiraClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubJiraLinks(ctx, svc, cmd.OutOrStdout())
	},
}

func init() {
	hubJiraCmd.AddCommand(hubJiraLinksCmd)
}

func runHubJiraLinks(ctx context.Context, svc hubclient.JiraService, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	resp, err := svc.ListLinks(ctx)
	if err != nil {
		return wrapHubError(err)
	}
	if format != "" {
		return writeStructured(out, format, resp)
	}
	printJiraLinksTable(out, resp)
	return nil
}

func printJiraLinksTable(out io.Writer, resp *hubclient.ListJiraLinksResponse) {
	if resp == nil || len(resp.Links) == 0 {
		_, _ = fmt.Fprintln(out, "No Scion projects are linked to Jira.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PROJECT\tSERVICE ACCOUNT\tACCESS\tBINDINGS\tSTATUS\tCHECKED AT")
	for _, l := range resp.Links {
		proj := l.ProjectName
		if proj == "" {
			proj = l.ProjectID
		}
		asa := l.ServiceAccountName
		if asa == "" {
			asa = l.ServiceAccountID
		}
		keys := make([]string, 0, len(l.Bindings))
		for _, b := range l.Bindings {
			k := b.JiraProjectKey
			state := jiraBindingState(b)
			errCode := jiraBindingError(b)
			switch {
			case state != "ok" && errCode != "":
				k += " (" + state + ": " + errCode + ")"
			case state != "ok":
				k += " (" + state + ")"
			case errCode != "":
				k += " (" + errCode + ")"
			}
			keys = append(keys, k)
		}
		bindingsStr := "-"
		if len(keys) > 0 {
			bindingsStr = strings.Join(keys, ",")
		}
		checkedAt := "-"
		if l.Status.CheckedAt != nil {
			checkedAt = l.Status.CheckedAt.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			singleLine(proj),
			singleLine(asa),
			singleLine(l.AccessLevel),
			singleLine(bindingsStr),
			singleLine(orDash(l.Status.State)),
			checkedAt,
		)
	}
	_ = tw.Flush()
}
