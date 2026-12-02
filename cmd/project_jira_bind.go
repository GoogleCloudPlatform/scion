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
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var projectJiraBindCmd = &cobra.Command{
	Use:   "bind <KEY>",
	Short: "Bind a Jira Cloud project key to the current Scion project",
	Long: `Verify that the project's assigned Atlassian service account can access the
given Jira Cloud project key and bind it to this Scion project.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := settingsOutputFormat(); err != nil {
			return err
		}
		client, projectID, err := resolveProjectForJira()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectJiraBind(ctx, client.Jira(), projectID, args[0], cmd.OutOrStdout())
	},
}

func runProjectJiraBind(ctx context.Context, svc hubclient.JiraService, projectID, key string, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("jira project key is required")
	}
	resp, err := svc.BindProjectJira(ctx, projectID, &hubclient.BindProjectJiraRequest{
		JiraProjectKey: key,
	})
	if err != nil {
		var apiErr *apiclient.APIError
		if errors.As(err, &apiErr) && apiErr.Code == "previous_site_binding_conflict" {
			oldKey, _ := apiErr.Details["existing_jira_project_key"].(string)
			if oldKey == "" {
				oldKey, _ = apiErr.Details["jira_project_key"].(string)
			}
			oldCloud, _ := apiErr.Details["cloud_id"].(string)
			if oldKey != "" {
				return fmt.Errorf("jira project %s has the same project ID as %s, which was bound on the previous Jira site (%s); unbind %s first (scion project jira unbind %s), then bind %s",
					singleLine(key), singleLine(oldKey), singleLine(oldCloud), singleLine(oldKey), singleLine(oldKey), singleLine(key))
			}
		}
		return wrapHubError(err)
	}
	if format != "" {
		return writeStructured(out, format, resp)
	}
	verb := "Bound"
	if resp.Updated {
		verb = "Updated"
	} else if !resp.Created {
		verb = "Already bound"
	}
	_, _ = fmt.Fprintf(out, "%s Jira project %s (id: %s). Link status: %s.\n",
		verb,
		singleLine(resp.Binding.JiraProjectKey),
		singleLine(resp.Binding.JiraProjectID),
		singleLine(orDash(resp.Status.State)),
	)
	return nil
}
