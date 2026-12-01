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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var hubJiraUnassignCmd = &cobra.Command{
	Use:   "unassign <project>",
	Short: "Unlink a Scion project from Jira Cloud",
	Long: `Remove a Scion project's Jira link and all of its Jira project bindings.
The assigned Atlassian service account remains in the Hub pool.

<project> may be a project ID, slug, or exact name.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := settingsOutputFormat(); err != nil {
			return err
		}
		_, client, err := loadHubClient()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
		defer cancel()
		return runHubJiraUnassign(ctx, client.Projects(), client.Jira(), args[0], cmd.OutOrStdout())
	},
}

func init() {
	hubJiraCmd.AddCommand(hubJiraUnassignCmd)
}

func runHubJiraUnassign(
	ctx context.Context,
	projects hubclient.ProjectService,
	svc hubclient.JiraService,
	projectRef string,
	out io.Writer,
) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	projectID, projectName, err := resolveHubProjectRef(ctx, projects, projectRef)
	if err != nil {
		return err
	}
	if err := svc.UnassignProjectJira(ctx, projectID); err != nil {
		return wrapHubError(err)
	}
	if format != "" {
		return writeStructured(out, format, map[string]any{
			"project_id":   projectID,
			"project_name": projectName,
			"unassigned":   true,
		})
	}
	_, _ = fmt.Fprintf(out, "Unassigned Jira link from project %s.\n", singleLine(projectName))
	return nil
}
