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
	"io"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var projectJiraVerifyCmd = &cobra.Command{
	Use:   "verify",
	Short: "Re-verify all Jira Cloud project bindings for the current Scion project",
	Long: `Re-prove all bound Jira Cloud projects using this project's assigned
Atlassian service account and display the updated status.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if _, err := settingsOutputFormat(); err != nil {
			return err
		}
		client, projectID, err := resolveProjectForJira()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
		defer cancel()
		return runProjectJiraVerify(ctx, client.Jira(), projectID, cmd.OutOrStdout())
	},
}

func runProjectJiraVerify(ctx context.Context, svc hubclient.JiraService, projectID string, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	info, err := svc.VerifyProjectJira(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}
	if format != "" {
		return writeStructured(out, format, info)
	}
	printProjectJiraStatus(out, info)
	return nil
}
