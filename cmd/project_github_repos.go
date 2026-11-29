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
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var cliGitHubExtraRepoNameRe = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

var projectGitHubReposCmd = &cobra.Command{
	Use:   "repos",
	Short: "Manage extra read-only GitHub repositories for the project",
	Long: `List, add, or remove extra read-only sibling repositories that agents in
this project may git clone/fetch and hub-side gh:// skills may resolve from.

Examples:
  scion project github repos list
  scion project github repos add acme/shared-lib
  scion project github repos add acme/shared-lib acme/protos
  scion project github repos remove acme/shared-lib`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		client, projectID, err := resolveProjectForGitHub()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectGitHubReposList(ctx, client.Projects(), projectID, cmd.OutOrStdout())
	},
}

var projectGitHubReposListCmd = &cobra.Command{
	Use:   "list",
	Short: "List extra read-only GitHub repositories configured for the project",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		client, projectID, err := resolveProjectForGitHub()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectGitHubReposList(ctx, client.Projects(), projectID, cmd.OutOrStdout())
	},
}

var projectGitHubReposAddCmd = &cobra.Command{
	Use:   "add <owner/repo>...",
	Short: "Add one or more extra read-only GitHub repositories to the project",
	Long: `Add one or more sibling repositories in the project's GitHub App
installation to the project's extra read-only repositories list.

Examples:
  scion project github repos add acme/shared-lib
  scion project github repos add acme/shared-lib acme/protos`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, projectID, err := resolveProjectForGitHub()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectGitHubReposAdd(ctx, client.Projects(), projectID, args, cmd.OutOrStdout())
	},
}

var projectGitHubReposRemoveCmd = &cobra.Command{
	Use:   "remove <owner/repo>...",
	Short: "Remove one or more extra read-only GitHub repositories from the project",
	Long: `Remove one or more repositories from the project's extra read-only
repositories list.

Examples:
  scion project github repos remove acme/shared-lib`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, projectID, err := resolveProjectForGitHub()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return runProjectGitHubReposRemove(ctx, client.Projects(), projectID, args, cmd.OutOrStdout())
	},
}

func init() {
	projectGitHubReposCmd.AddCommand(projectGitHubReposListCmd)
	projectGitHubReposCmd.AddCommand(projectGitHubReposAddCmd)
	projectGitHubReposCmd.AddCommand(projectGitHubReposRemoveCmd)
}

func runProjectGitHubReposList(ctx context.Context, projects hubclient.ProjectService, projectID string, out io.Writer) error {
	info, err := projects.GetGitHub(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}
	if info.ExtraRepos == nil {
		return fmt.Errorf("extra read-only repositories are not enabled on this Hub (hub.github_extra_repos experiment is off)")
	}
	if isJSONOutput() {
		return outputJSON(info.ExtraRepos)
	}
	return renderProjectGitHubExtraReposTable(out, info.ExtraRepos)
}

func runProjectGitHubReposAdd(ctx context.Context, projects hubclient.ProjectService, projectID string, rawRepos []string, out io.Writer) error {
	cleaned := make([]string, 0, len(rawRepos))
	seenArg := make(map[string]bool, len(rawRepos))
	for _, r := range rawRepos {
		repo := strings.TrimSpace(r)
		if !cliGitHubExtraRepoNameRe.MatchString(repo) {
			return fmt.Errorf("invalid repository %q: expected owner/name", repo)
		}
		lower := strings.ToLower(repo)
		if seenArg[lower] {
			return fmt.Errorf("duplicate repository %q in arguments", repo)
		}
		seenArg[lower] = true
		cleaned = append(cleaned, repo)
	}

	info, err := projects.GetGitHub(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}
	if info.ExtraRepos == nil {
		return fmt.Errorf("extra read-only repositories are not enabled on this Hub (hub.github_extra_repos experiment is off)")
	}

	existing := make([]string, 0, len(info.ExtraRepos.Repos)+len(cleaned))
	existingLower := make(map[string]bool, len(info.ExtraRepos.Repos))
	for _, entry := range info.ExtraRepos.Repos {
		existing = append(existing, entry.Repo)
		existingLower[strings.ToLower(entry.Repo)] = true
	}
	for _, repo := range cleaned {
		if existingLower[strings.ToLower(repo)] {
			return fmt.Errorf("repository %q is already in the project's extra repositories list", repo)
		}
		existing = append(existing, repo)
	}

	updated, err := projects.SetGitHubExtraRepos(ctx, projectID, existing, info.ExtraRepos.Version)
	if err != nil {
		return wrapHubError(err)
	}
	if isJSONOutput() {
		return outputJSON(updated)
	}
	_, _ = fmt.Fprintf(out, "Added %s to extra read-only repositories.\n\n", stripControlChars(strings.Join(cleaned, ", ")))
	return renderProjectGitHubExtraReposTable(out, updated)
}

func runProjectGitHubReposRemove(ctx context.Context, projects hubclient.ProjectService, projectID string, rawRepos []string, out io.Writer) error {
	removeSet := make(map[string]string, len(rawRepos))
	cleaned := make([]string, 0, len(rawRepos))
	for _, r := range rawRepos {
		repo := strings.TrimSpace(r)
		if repo == "" {
			return fmt.Errorf("repository name cannot be empty")
		}
		lower := strings.ToLower(repo)
		if _, dup := removeSet[lower]; !dup {
			removeSet[lower] = repo
			cleaned = append(cleaned, repo)
		}
	}

	info, err := projects.GetGitHub(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}
	if info.ExtraRepos == nil {
		return fmt.Errorf("extra read-only repositories are not enabled on this Hub (hub.github_extra_repos experiment is off)")
	}

	matched := make(map[string]bool, len(removeSet))
	remaining := make([]string, 0, len(info.ExtraRepos.Repos))
	for _, entry := range info.ExtraRepos.Repos {
		lower := strings.ToLower(entry.Repo)
		if _, drop := removeSet[lower]; drop {
			matched[lower] = true
			continue
		}
		remaining = append(remaining, entry.Repo)
	}
	for _, repo := range cleaned {
		if !matched[strings.ToLower(repo)] {
			return fmt.Errorf("repository %q is not in the project's extra repositories list", repo)
		}
	}

	var updated *hubclient.ProjectGitHubExtraRepos
	if len(remaining) == 0 {
		updated, err = projects.ClearGitHubExtraRepos(ctx, projectID, info.ExtraRepos.Version)
	} else {
		updated, err = projects.SetGitHubExtraRepos(ctx, projectID, remaining, info.ExtraRepos.Version)
	}
	if err != nil {
		return wrapHubError(err)
	}
	if isJSONOutput() {
		return outputJSON(updated)
	}
	_, _ = fmt.Fprintf(out, "Removed %s from extra read-only repositories.\n\n", stripControlChars(strings.Join(cleaned, ", ")))
	return renderProjectGitHubExtraReposTable(out, updated)
}

func renderProjectGitHubExtraReposTable(out io.Writer, extra *hubclient.ProjectGitHubExtraRepos) error {
	_, _ = fmt.Fprintf(out, "Extra Read-Only Repositories (%d of %d, policy: %s)\n",
		len(extra.Repos), extra.Max, stripControlChars(extra.Policy))
	if len(extra.Repos) == 0 {
		_, _ = fmt.Fprintln(out, "No extra read-only repositories configured.")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "REPOSITORY\tSTATUS\tADDED")
	for _, entry := range extra.Repos {
		added := "-"
		if !entry.AddedAt.IsZero() {
			added = clitime.Format(entry.AddedAt, clitime.Minute)
		}
		if entry.AddedBy != "" {
			if added != "-" {
				added = stripControlChars(entry.AddedBy) + " · " + added
			} else {
				added = stripControlChars(entry.AddedBy)
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n",
			stripControlChars(entry.Repo),
			stripControlChars(entry.Status),
			added,
		)
	}
	return tw.Flush()
}
