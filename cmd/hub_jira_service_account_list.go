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

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var hubJiraServiceAccountListCmd = &cobra.Command{
	Use:   "list",
	Short: "List registered Jira Atlassian service accounts",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, ctx, cancel, err := hubJiraClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubJiraServiceAccountList(ctx, svc, cmd.OutOrStdout())
	},
}

func init() {
	hubJiraServiceAccountCmd.AddCommand(hubJiraServiceAccountListCmd)
}

func runHubJiraServiceAccountList(ctx context.Context, svc hubclient.JiraService, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	resp, err := svc.ListServiceAccounts(ctx)
	if err != nil {
		return err
	}
	if format != "" {
		return writeStructured(out, format, resp)
	}
	printJiraServiceAccountList(out, resp)
	return nil
}
