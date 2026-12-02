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

var projectJiraUnbindProjectID string

var projectJiraUnbindCmd = &cobra.Command{
	Use:   "unbind [KEY]",
	Short: "Remove a Jira Cloud project binding from the current Scion project",
	Long: `Remove a bound Jira Cloud project from the current Scion project.
<KEY> is matched exactly against the project's current bindings (a numeric Jira
project ID is also accepted as the argument, or via --jira-project-id to
disambiguate when multiple bindings share the same key across Jira sites).`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := settingsOutputFormat(); err != nil {
			return err
		}
		var keyOrID string
		if len(args) == 1 {
			keyOrID = args[0]
		}
		if strings.TrimSpace(keyOrID) == "" && strings.TrimSpace(projectJiraUnbindProjectID) == "" {
			return fmt.Errorf("a Jira project key/ID argument or --jira-project-id is required")
		}
		client, projectID, err := resolveProjectForJira()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectJiraUnbind(ctx, client.Jira(), projectID, keyOrID, projectJiraUnbindProjectID, cmd.OutOrStdout())
	},
}

func init() {
	projectJiraUnbindCmd.Flags().StringVar(&projectJiraUnbindProjectID, "jira-project-id", "", "Numeric Jira project ID to unbind (disambiguates duplicate keys)")
}

func runProjectJiraUnbind(ctx context.Context, svc hubclient.JiraService, projectID, keyOrID, jiraProjectIDFlag string, out io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	keyOrID = strings.TrimSpace(keyOrID)
	jiraProjectIDFlag = strings.TrimSpace(jiraProjectIDFlag)
	if keyOrID == "" && jiraProjectIDFlag == "" {
		return fmt.Errorf("jira project key or --jira-project-id is required")
	}

	info, err := svc.GetProjectJira(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}
	var matched *hubclient.JiraProjectBinding
	if jiraProjectIDFlag != "" {
		for i := range info.Bindings {
			b := &info.Bindings[i]
			if b.JiraProjectID != jiraProjectIDFlag {
				continue
			}
			if keyOrID != "" && b.JiraProjectKey != keyOrID && b.JiraProjectID != keyOrID {
				continue
			}
			matched = b
			break
		}
		if matched == nil {
			if keyOrID != "" {
				return fmt.Errorf("jira project binding %q with --jira-project-id %q not found on this project", keyOrID, jiraProjectIDFlag)
			}
			return fmt.Errorf("jira project binding with --jira-project-id %q not found on this project", jiraProjectIDFlag)
		}
	} else {
		// Direct numeric jira_project_id match is unique per project link.
		for i := range info.Bindings {
			b := &info.Bindings[i]
			if b.JiraProjectID == keyOrID {
				matched = b
				break
			}
		}
		if matched == nil {
			// Exact Jira project key match; error if ambiguous (e.g. old + new cloud after site change).
			var keyMatches []*hubclient.JiraProjectBinding
			for i := range info.Bindings {
				b := &info.Bindings[i]
				if b.JiraProjectKey == keyOrID {
					keyMatches = append(keyMatches, b)
				}
			}
			switch len(keyMatches) {
			case 0:
				return fmt.Errorf("jira project binding %q not found on this project", keyOrID)
			case 1:
				matched = keyMatches[0]
			default:
				ids := make([]string, 0, len(keyMatches))
				for _, b := range keyMatches {
					if b.CloudID != "" {
						ids = append(ids, fmt.Sprintf("%s (cloud: %s)", b.JiraProjectID, b.CloudID))
					} else {
						ids = append(ids, b.JiraProjectID)
					}
				}
				return fmt.Errorf("multiple Jira bindings match key %q (jira_project_ids: %s); re-run with --jira-project-id <id> or pass the numeric Jira project ID directly",
					keyOrID, strings.Join(ids, ", "))
			}
		}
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
