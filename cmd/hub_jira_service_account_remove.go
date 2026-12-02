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

var hubJiraASARemoveForce bool

var hubJiraServiceAccountRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove a Jira Atlassian service account from the Hub pool",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, ctx, cancel, err := hubJiraClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubJiraServiceAccountRemove(ctx, svc, args[0], hubJiraASARemoveForce, cmd.OutOrStdout())
	},
}

func init() {
	hubJiraServiceAccountCmd.AddCommand(hubJiraServiceAccountRemoveCmd)
	hubJiraServiceAccountRemoveCmd.Flags().BoolVar(&hubJiraASARemoveForce, "force", false, "Force removal even when Scion projects are assigned")
}

func runHubJiraServiceAccountRemove(ctx context.Context, svc hubclient.JiraService, name string, force bool, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	existing, err := findJiraServiceAccountByName(ctx, svc, name)
	if err != nil {
		return err
	}
	var opts *hubclient.DeleteJiraServiceAccountOptions
	if force {
		opts = &hubclient.DeleteJiraServiceAccountOptions{Force: true}
	}
	if err := svc.DeleteServiceAccount(ctx, existing.ID, opts); err != nil {
		return err
	}
	if format != "" {
		return writeStructured(out, format, map[string]any{
			"removed": true,
			"id":      existing.ID,
			"name":    existing.Name,
		})
	}
	_, _ = fmt.Fprintf(out, "Removed Atlassian service account %q (%s).\n", existing.Name, existing.ID)
	return nil
}
