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

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var hubJiraRotateWebhookSecretCmd = &cobra.Command{
	Use:   "rotate-webhook-secret",
	Short: "Generate and rotate the Hub's Jira webhook signing secret",
	Long: `Generate a new Jira webhook signing secret on the Hub and print it once to stdout.

If a secret was already set, the previous secret remains valid for 24 hours
so you can paste the new secret into Jira without dropping in-flight deliveries.
The secret is printed only once and cannot be retrieved again.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, ctx, cancel, err := hubJiraClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubJiraRotateWebhookSecret(ctx, svc, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

func init() {
	hubJiraCmd.AddCommand(hubJiraRotateWebhookSecretCmd)
}

func runHubJiraRotateWebhookSecret(ctx context.Context, svc hubclient.JiraService, out, _ io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	resp, err := svc.RotateWebhookSecret(ctx)
	if err != nil {
		return err
	}
	if format != "" {
		return writeStructured(out, format, resp)
	}
	// Print the secret once to stdout only; never write secret material to stderr or logs.
	_, err = fmt.Fprintln(out, resp.Secret)
	return err
}
