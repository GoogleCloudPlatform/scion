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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var projectJiraUnbindCmd = &cobra.Command{
	Use:   "unbind <KEY>",
	Short: "Remove a Jira Cloud project binding from the current Scion project",
	Long: `Remove a bound Jira Cloud project from the current Scion project.
<KEY> is resolved to its Jira project ID from the project's current bindings
(a numeric Jira project ID is also accepted).`,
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
		return runProjectJiraUnbind(ctx, client.Jira(), projectID, args[0], cmd.OutOrStdout())
	},
}

func runProjectJiraUnbind(ctx context.Context, svc hubclient.JiraService, projectID, keyOrID string, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	keyOrID = strings.TrimSpace(keyOrID)
	if keyOrID == "" {
		return fmt.Errorf("jira project key is required")
	}

	info, err := svc.GetProjectJira(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}
	var matched *hubclient.JiraProjectBinding
	for i := range info.Bindings {
		b := &info.Bindings[i]
		if strings.EqualFold(b.JiraProjectKey, keyOrID) || b.JiraProjectID == keyOrID {
			matched = b
			break
		}
	}
	if matched == nil {
		return fmt.Errorf("jira project binding %q not found on this project", keyOrID)
	}

	if err := svc.UnbindProjectJira(ctx, projectID, matched.JiraProjectID); err != nil {
		return wrapHubError(err)
	}
	if format != "" {
		return writeStructured(out, format, map[string]any{
			"jira_project_id":  matched.JiraProjectID,
			"jira_project_key": matched.JiraProjectKey,
			"unbound":          true,
		})
	}
	_, _ = fmt.Fprintf(out, "Unbound Jira project %s (id: %s).\n",
		singleLine(matched.JiraProjectKey),
		singleLine(matched.JiraProjectID),
	)
	return nil
}
