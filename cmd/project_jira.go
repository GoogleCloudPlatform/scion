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
	"time"

	"github.com/spf13/cobra"
)

// resolveProjectForJira returns the Hub client and resolved project ID for
// 'scion project jira' subcommands. Overridden in tests.
var resolveProjectForJira = resolveLinkedProjectForSA

var projectJiraCmd = &cobra.Command{
	Use:   "jira",
	Short: "Inspect and manage the project's Jira Cloud integration",
	Long: `Inspect and manage the Jira Cloud link, bindings, and verification status
for the current project on the Hub. Running without a subcommand displays status.

Examples:
  scion project jira
  scion project jira status
  scion project jira bind ENG
  scion project jira unbind ENG
  scion project jira verify`,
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

func init() {
	projectCmd.AddCommand(projectJiraCmd)
	projectJiraCmd.AddCommand(projectJiraStatusCmd)
	projectJiraCmd.AddCommand(projectJiraBindCmd)
	projectJiraCmd.AddCommand(projectJiraUnbindCmd)
	projectJiraCmd.AddCommand(projectJiraVerifyCmd)
}
