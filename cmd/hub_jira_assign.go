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

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	hubJiraAssignSA     string
	hubJiraAssignAccess string
)

var hubJiraAssignCmd = &cobra.Command{
	Use:   "assign <project>",
	Short: "Assign a Hub-pool Atlassian service account to a Scion project",
	Long: `Assign or reassign a registered Atlassian service account (ASA) and access
level (read or read-write) to a Scion project.

<project> may be a project ID, slug, or exact name.

This command uses last-writer-wins semantics: it omits the optimistic-concurrency
'updated' timestamp on PUT, so the Hub applies the assignment against the current
link row.`,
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
		return runHubJiraAssign(ctx, client.Projects(), client.Jira(), args[0], hubJiraAssignSA, hubJiraAssignAccess, cmd.OutOrStdout())
	},
}

func init() {
	hubJiraCmd.AddCommand(hubJiraAssignCmd)
	f := hubJiraAssignCmd.Flags()
	f.StringVar(&hubJiraAssignSA, "service-account", "", "Name of the Hub-pool Atlassian service account (required)")
	f.StringVar(&hubJiraAssignAccess, "access", "read", "Access level: read or read-write")
	_ = hubJiraAssignCmd.MarkFlagRequired("service-account")
}

func normalizeJiraAccessLevelFlag(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "read":
		return "read", nil
	case "read-write", "read_write":
		return "read_write", nil
	default:
		return "", fmt.Errorf("invalid --access %q: must be \"read\" or \"read-write\"", raw)
	}
}

func resolveHubProjectRef(ctx context.Context, projects hubclient.ProjectService, ref string) (string, string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", fmt.Errorf("project reference is required")
	}
	if p, err := projects.Get(ctx, ref); err == nil && p != nil {
		name := p.Name
		if name == "" {
			name = p.ID
		}
		return p.ID, name, nil
	} else if err != nil && !apiclient.IsNotFoundError(err) {
		return "", "", wrapHubError(err)
	}
	resp, err := projects.List(ctx, &hubclient.ListProjectsOptions{Name: ref})
	if err != nil {
		return "", "", wrapHubError(err)
	}
	if resp != nil {
		for _, p := range resp.Projects {
			if p.ID == ref || p.Slug == ref || p.Name == ref {
				name := p.Name
				if name == "" {
					name = p.ID
				}
				return p.ID, name, nil
			}
		}
	}
	respAll, err := projects.List(ctx, nil)
	if err != nil {
		return "", "", wrapHubError(err)
	}
	var matches []hubclient.Project
	for _, p := range respAll.Projects {
		if p.ID == ref || p.Slug == ref || strings.EqualFold(p.Name, ref) {
			matches = append(matches, p)
		}
	}
	if len(matches) == 1 {
		name := matches[0].Name
		if name == "" {
			name = matches[0].ID
		}
		return matches[0].ID, name, nil
	}
	if len(matches) > 1 {
		return "", "", fmt.Errorf("multiple projects match %q; specify the project ID or slug", ref)
	}
	return "", "", fmt.Errorf("project %q not found", ref)
}

func runHubJiraAssign(
	ctx context.Context,
	projects hubclient.ProjectService,
	svc hubclient.JiraService,
	projectRef, asaName, accessFlag string,
	out io.Writer,
) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	accessLevel, err := normalizeJiraAccessLevelFlag(accessFlag)
	if err != nil {
		return err
	}
	projectID, projectName, err := resolveHubProjectRef(ctx, projects, projectRef)
	if err != nil {
		return err
	}
	asa, err := findJiraServiceAccountByName(ctx, svc, asaName)
	if err != nil {
		return err
	}

	// Last-writer-wins: omit req.Updated so the Hub defaults OCC to the loaded row
	// rather than pre-fetching a timestamp immediately before PUT.
	req := &hubclient.AssignProjectJiraRequest{
		ServiceAccountID: asa.ID,
		AccessLevel:      accessLevel,
	}

	status, err := svc.AssignProjectJira(ctx, projectID, req)
	if err != nil {
		return wrapHubError(err)
	}
	if format != "" {
		return writeStructured(out, format, status)
	}
	_, _ = fmt.Fprintf(out, "Assigned Atlassian service account %q to project %s (access: %s).\n",
		singleLine(asa.Name), singleLine(projectName), singleLine(status.AccessLevel))
	if status.Status != nil && status.Status.State != "" && status.Status.State != "ok" {
		_, _ = fmt.Fprintf(out, "Link status: %s\n", singleLine(status.Status.State))
	}
	for _, b := range status.Bindings {
		state := jiraBindingState(b)
		errCode := jiraBindingError(b)
		if state != "ok" || errCode != "" {
			if errCode != "" {
				_, _ = fmt.Fprintf(out, "  Warning: binding %s (%s) [%s]: %s\n",
					singleLine(b.JiraProjectKey), singleLine(b.JiraProjectID), singleLine(state), singleLine(errCode))
			} else {
				_, _ = fmt.Fprintf(out, "  Warning: binding %s (%s) [%s]\n",
					singleLine(b.JiraProjectKey), singleLine(b.JiraProjectID), singleLine(state))
			}
		}
	}
	return nil
}
