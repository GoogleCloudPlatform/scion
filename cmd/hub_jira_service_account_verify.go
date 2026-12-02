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

var hubJiraServiceAccountVerifyCmd = &cobra.Command{
	Use:   "verify <name>",
	Short: "Re-verify a Jira Atlassian service account against Atlassian Cloud",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, ctx, cancel, err := hubJiraClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubJiraServiceAccountVerify(ctx, svc, args[0], cmd.OutOrStdout())
	},
}

func init() {
	hubJiraServiceAccountCmd.AddCommand(hubJiraServiceAccountVerifyCmd)
}

func runHubJiraServiceAccountVerify(ctx context.Context, svc hubclient.JiraService, name string, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	existing, err := findJiraServiceAccountByName(ctx, svc, name)
	if err != nil {
		return err
	}
	sa, err := svc.VerifyServiceAccount(ctx, existing.ID)
	if err != nil {
		return err
	}
	if format != "" {
		return writeStructured(out, format, sa)
	}
	printJiraServiceAccountDetail(out, sa)
	return nil
}
