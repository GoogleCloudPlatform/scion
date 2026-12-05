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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// templatesCmd represents the templates command
var templatesCmd = &cobra.Command{
	Use:   "templates",
	Short: "Manage agent templates",
	Long:  `List and inspect templates used to provision new agents.`,
}

var templatesListCmd = &cobra.Command{
	Use:   "list",
	Short: "List available templates",
	RunE:  runTemplateList,
}

func registerTemplateListFlags(c *cobra.Command) {
	c.Flags().Bool("local", false, "Only list local filesystem templates")
	c.Flags().Int("limit", 50, "Maximum number of hub templates to show per scope")
	c.Flags().Bool("all", false, "Return all hub templates without a limit")
}

func runTemplateList(cmd *cobra.Command, args []string) error {
	// Get local templates grouped by scope
	localGlobal, localProject, err := config.ListTemplatesGrouped()
	if err != nil {
		return err
	}

	// --local lists the filesystem templates only and makes no hub call
	// (D5: the offline template views stay). Otherwise hub errors are
	// returned: there is no silent fallback to a filesystem-only list.
	var localOnly bool
	limit := 50
	all := false
	if cmd != nil {
		localOnly, _ = cmd.Flags().GetBool("local")
		if cmd.Flags().Lookup("limit") != nil {
			limit, _ = cmd.Flags().GetInt("limit")
		}
		if cmd.Flags().Lookup("all") != nil {
			all, _ = cmd.Flags().GetBool("all")
		}
	}
	if err := validateListLimitFlags(cmd, limit, all, "limit", "all"); err != nil {
		return err
	}

	var (
		hubGlobal, hubProject, hubUser []hubclient.Template
		globalRes, projectRes, userRes listPageResult[hubclient.Template]
	)
	if !localOnly {
		hubCtx, err := requireHubWith(projectPath, globalMode)
		if err != nil {
			return err
		}
		ctx, cancel := listRequestContext(cmdContext(cmd), all)
		defer cancel()

		// Get project ID for filtering project-scoped templates. Under
		// --global, no project is read or looked up (ptone/scion#8001).
		var projectID string
		if !globalMode {
			projectID, _ = GetProjectID(hubCtx)
		}

		// Fetch global templates from Hub. A failure here is returned: the
		// hub answered requireHub, so an empty hub section would hide a
		// real error (no silent fallback, D5).
		// Hub's authorizedList enforces a max page size of 100.
		globalRes, err = fetchListPages(ctx, limit, all, 100, func(ctx context.Context, pageLimit int, cursor string) ([]hubclient.Template, string, int, error) {
			resp, err := hubCtx.Client.Templates().List(ctx, &hubclient.ListTemplatesOptions{
				Scope:  "global",
				Status: "active",
				Page: apiclient.PageOptions{
					Limit:  pageLimit,
					Cursor: cursor,
				},
			})
			if err != nil {
				return nil, "", 0, err
			}
			return resp.Templates, resp.Page.NextCursor, resp.Page.TotalCount, nil
		})
		if err != nil {
			return wrapHubError(fmt.Errorf("failed to list hub templates: %w", err))
		}
		hubGlobal = globalRes.Items

		// Fetch project templates from Hub (if we have a project ID)
		if projectID != "" {
			projectRes, err = fetchListPages(ctx, limit, all, 100, func(ctx context.Context, pageLimit int, cursor string) ([]hubclient.Template, string, int, error) {
				resp, err := hubCtx.Client.Templates().List(ctx, &hubclient.ListTemplatesOptions{
					Scope:     "project",
					ProjectID: projectID,
					Status:    "active",
					Page: apiclient.PageOptions{
						Limit:  pageLimit,
						Cursor: cursor,
					},
				})
				if err != nil {
					return nil, "", 0, err
				}
				return resp.Templates, resp.Page.NextCursor, resp.Page.TotalCount, nil
			})
			if err != nil {
				// The global list worked, so show it and say what is missing.
				warnTemplateScopeListFailed("project", err)
			} else {
				hubProject = projectRes.Items
			}
		}

		// Fetch user-scoped templates from Hub unless running as an agent
		// identity, which has no caller user ID and would receive 401
		// Unauthorized (ptone/scion#8001).
		if resolveMode() != ModeAgent && hubCtx.CredentialKind != hubsync.CredentialKindAgentToken {
			userRes, err = fetchListPages(ctx, limit, all, 100, func(ctx context.Context, pageLimit int, cursor string) ([]hubclient.Template, string, int, error) {
				resp, err := hubCtx.Client.Templates().List(ctx, &hubclient.ListTemplatesOptions{
					Scope:  "user",
					Status: "active",
					Page: apiclient.PageOptions{
						Limit:  pageLimit,
						Cursor: cursor,
					},
				})
				if err != nil {
					return nil, "", 0, err
				}
				return resp.Templates, resp.Page.NextCursor, resp.Page.TotalCount, nil
			})
			if err != nil {
				warnTemplateScopeListFailed("user", err)
			} else {
				hubUser = userRes.Items
			}
		}

		// Sort hub templates by name for consistent output
		sort.Slice(hubGlobal, func(i, j int) bool {
			return hubGlobal[i].Name < hubGlobal[j].Name
		})
		sort.Slice(hubProject, func(i, j int) bool {
			return hubProject[i].Name < hubProject[j].Name
		})
		sort.Slice(hubUser, func(i, j int) bool {
			return hubUser[i].Name < hubUser[j].Name
		})
	}

	emitNotices := func() {
		if localOnly {
			return
		}
		printListTruncationNotice(os.Stderr, len(globalRes.Items), globalRes.TotalCount, globalRes.Truncated, "global templates", "limit", "all")
		printListTruncationNotice(os.Stderr, len(projectRes.Items), projectRes.TotalCount, projectRes.Truncated, "project templates", "limit", "all")
		printListTruncationNotice(os.Stderr, len(userRes.Items), userRes.TotalCount, userRes.Truncated, "user templates", "limit", "all")
	}

	if isJSONOutput() {
		type templateEntry struct {
			Name         string `json:"name"`
			Path         string `json:"path,omitempty"`
			ID           string `json:"id,omitempty"`
			ContentHash  string `json:"contentHash,omitempty"`
			SourceURL    string `json:"sourceUrl,omitempty"`
			SourceCommit string `json:"sourceCommit,omitempty"`
		}
		output := map[string]interface{}{}

		localSection := map[string][]templateEntry{}
		if len(localGlobal) > 0 {
			entries := make([]templateEntry, len(localGlobal))
			for i, t := range localGlobal {
				entries[i] = templateEntry{Name: t.Name, Path: t.Path}
			}
			localSection["global"] = entries
		}
		if len(localProject) > 0 {
			entries := make([]templateEntry, len(localProject))
			for i, t := range localProject {
				entries[i] = templateEntry{Name: t.Name, Path: t.Path}
			}
			localSection["project"] = entries
		}
		if len(localSection) > 0 {
			output["local"] = localSection
		}

		if !localOnly {
			toHubEntry := func(t hubclient.Template) templateEntry {
				e := templateEntry{
					Name:         t.Name,
					ID:           t.ID,
					ContentHash:  t.ContentHash,
					SourceCommit: t.SourceCommit,
				}
				if t.SourceURL != "" {
					e.SourceURL = displaySourceURL(t.SourceURL)
				}
				return e
			}
			hubSection := map[string][]templateEntry{}
			if len(hubGlobal) > 0 {
				entries := make([]templateEntry, len(hubGlobal))
				for i, t := range hubGlobal {
					entries[i] = toHubEntry(t)
				}
				hubSection["global"] = entries
			}
			if len(hubProject) > 0 {
				entries := make([]templateEntry, len(hubProject))
				for i, t := range hubProject {
					entries[i] = toHubEntry(t)
				}
				hubSection["project"] = entries
			}
			if len(hubUser) > 0 {
				entries := make([]templateEntry, len(hubUser))
				for i, t := range hubUser {
					entries[i] = toHubEntry(t)
				}
				hubSection["user"] = entries
			}
			if len(hubSection) > 0 {
				output["hub"] = hubSection
			}
			output["truncated"] = globalRes.Truncated || projectRes.Truncated || userRes.Truncated
		}

		if err := outputJSON(output); err != nil {
			return err
		}
		emitNotices()
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)

	if localOnly {
		// Filesystem only: group by global/project
		printLocalTemplateList(w, localGlobal, localProject)
	} else {
		// Group by local/hub, then by global/project/user
		printTemplateListHubMode(w, localGlobal, localProject, hubGlobal, hubProject, hubUser)
	}

	_ = w.Flush()
	emitNotices()
	return nil
}

// warnTemplateScopeListFailed reports on stderr that the hub templates of
// one scope could not be listed, so 'templates list' does not show that
// section as empty without saying so.
func warnTemplateScopeListFailed(scope string, err error) {
	fmt.Fprintf(os.Stderr, "Warning: could not list %s templates on the hub: %v\n", scope, err)
}

// printLocalTemplateList prints the filesystem templates for
// 'templates list --local', grouped by global/project.
func printLocalTemplateList(w *tabwriter.Writer, global, project []*config.Template) {
	hasGlobal := len(global) > 0
	hasProject := len(project) > 0

	if !hasGlobal && !hasProject {
		_, _ = fmt.Fprintln(w, "No templates found.")
		return
	}

	if hasGlobal {
		_, _ = fmt.Fprintln(w, "Global Templates:")
		_, _ = fmt.Fprintln(w, "  NAME\tPATH")
		for _, t := range global {
			_, _ = fmt.Fprintf(w, "  %s\t%s\n", t.Name, t.Path)
		}
	}

	if hasProject {
		if hasGlobal {
			_, _ = fmt.Fprintln(w)
		}
		_, _ = fmt.Fprintln(w, "Project Templates:")
		_, _ = fmt.Fprintln(w, "  NAME\tPATH")
		for _, t := range project {
			_, _ = fmt.Fprintf(w, "  %s\t%s\n", t.Name, t.Path)
		}
	}
}

func printTemplateListHubMode(w *tabwriter.Writer, localGlobal, localProject []*config.Template, hubGlobal, hubProject, hubUser []hubclient.Template) {
	hasLocalGlobal := len(localGlobal) > 0
	hasLocalProject := len(localProject) > 0
	hasHubGlobal := len(hubGlobal) > 0
	hasHubProject := len(hubProject) > 0
	hasHubUser := len(hubUser) > 0

	hasLocal := hasLocalGlobal || hasLocalProject
	hasHub := hasHubGlobal || hasHubProject || hasHubUser

	if !hasLocal && !hasHub {
		_, _ = fmt.Fprintln(w, "No templates found.")
		return
	}

	// Local section
	if hasLocal {
		_, _ = fmt.Fprintln(w, "Local Templates:")
		if hasLocalGlobal {
			_, _ = fmt.Fprintln(w, "  Global:")
			_, _ = fmt.Fprintln(w, "    NAME\tPATH")
			for _, t := range localGlobal {
				_, _ = fmt.Fprintf(w, "    %s\t%s\n", t.Name, t.Path)
			}
		}
		if hasLocalProject {
			if hasLocalGlobal {
				_, _ = fmt.Fprintln(w)
			}
			_, _ = fmt.Fprintln(w, "  Project:")
			_, _ = fmt.Fprintln(w, "    NAME\tPATH")
			for _, t := range localProject {
				_, _ = fmt.Fprintf(w, "    %s\t%s\n", t.Name, t.Path)
			}
		}
	}

	// Hub section
	if hasHub {
		if hasLocal {
			_, _ = fmt.Fprintln(w)
		}
		_, _ = fmt.Fprintln(w, "Hub Templates:")
		if hasHubGlobal {
			_, _ = fmt.Fprintln(w, "  Global:")
			_, _ = fmt.Fprintln(w, "    NAME\tID\tHASH\tCOMMIT")
			for _, t := range hubGlobal {
				_, _ = fmt.Fprintf(w, "    %s\t%s\t%s\t%s\n", t.Name, t.ID, truncateHash(t.ContentHash), shortCommit(t.SourceCommit))
			}
		}
		if hasHubProject {
			if hasHubGlobal {
				_, _ = fmt.Fprintln(w)
			}
			_, _ = fmt.Fprintln(w, "  Project:")
			_, _ = fmt.Fprintln(w, "    NAME\tID\tHASH\tCOMMIT")
			for _, t := range hubProject {
				_, _ = fmt.Fprintf(w, "    %s\t%s\t%s\t%s\n", t.Name, t.ID, truncateHash(t.ContentHash), shortCommit(t.SourceCommit))
			}
		}
		if hasHubUser {
			if hasHubGlobal || hasHubProject {
				_, _ = fmt.Fprintln(w)
			}
			_, _ = fmt.Fprintln(w, "  User:")
			_, _ = fmt.Fprintln(w, "    NAME\tID\tHASH\tCOMMIT")
			for _, t := range hubUser {
				_, _ = fmt.Fprintf(w, "    %s\t%s\t%s\t%s\n", t.Name, t.ID, truncateHash(t.ContentHash), shortCommit(t.SourceCommit))
			}
		}
	}
}

var templatesShowCmd = &cobra.Command{
	Use:   "show <name>",
	Short: "Show template configuration",
	Args:  cobra.ExactArgs(1),
	RunE:  runTemplateShow,
}

func runTemplateShow(cmd *cobra.Command, args []string) error {
	name := args[0]

	// Get flags - handle nil cmd for testing
	var localOnly, hubOnly bool
	if cmd != nil {
		localOnly, _ = cmd.Flags().GetBool("local")
		hubOnly, _ = cmd.Flags().GetBool("hub-only")
	}

	// Build resolution options
	opts := &ResolveOpts{
		LocalOnly:   localOnly,
		HubOnly:     hubOnly,
		ProjectOnly: false,
		GlobalOnly:  globalMode,
		AutoConfirm: autoConfirm,
	}

	// A hub error is returned (no silent fallback to the filesystem);
	// --local is the explicit filesystem-only view. Under --global no
	// project is read or linked (ptone/scion#8001).
	var hubCtx *HubContext
	if !localOnly {
		var err error
		hubCtx, err = requireHubWith(projectPath, globalMode)
		if err != nil {
			return err
		}
	}

	ctx := context.Background()
	match, err := ResolveTemplate(ctx, name, hubCtx, opts, "show")
	if err != nil {
		return err
	}

	// Display based on whether local or Hub template
	if match.IsLocal() {
		// Load and display local template
		tpl := &config.Template{Name: match.Name, Path: match.LocalPath}
		cfg, err := tpl.LoadConfig()
		if err != nil {
			return err
		}

		if isJSONOutput() {
			return outputJSON(map[string]interface{}{
				"name":     tpl.Name,
				"location": string(match.Location),
				"path":     tpl.Path,
				"config":   cfg,
			})
		}

		fmt.Printf("Template: %s\n", tpl.Name)
		fmt.Printf("Location: %s\n", match.DisplayLocation())
		fmt.Printf("Path:     %s\n", tpl.Path)
		fmt.Println("Configuration (scion-agent.json):")

		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(cfg)
	}

	// Hub template - display hub info
	return displayHubTemplateShow(match)
}

// shortCommit returns the first 7 characters of a commit SHA, or "-" when empty.
func shortCommit(commit string) string {
	if commit == "" {
		return "-"
	}
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

func displayHubTemplateShow(match *TemplateMatch) error {
	t := match.HubTemplate

	if isJSONOutput() {
		output := map[string]interface{}{
			"name":     t.Name,
			"location": string(match.Location),
			"id":       t.ID,
			"harness":  t.Harness,
			"scope":    t.Scope,
			"status":   t.Status,
			"created":  t.Created,
			"updated":  t.Updated,
		}
		if t.ContentHash != "" {
			output["contentHash"] = t.ContentHash
		}
		if t.Description != "" {
			output["description"] = t.Description
		}
		if t.SourceURL != "" {
			output["sourceUrl"] = displaySourceURL(t.SourceURL)
		}
		if t.SourceCommit != "" {
			output["sourceCommit"] = t.SourceCommit
		}
		return outputJSON(output)
	}

	fmt.Printf("Template: %s\n", t.Name)
	fmt.Printf("Location: %s\n", match.DisplayLocation())
	fmt.Printf("ID:       %s\n", t.ID)
	fmt.Printf("Harness:  %s\n", t.Harness)
	fmt.Printf("Scope:    %s\n", t.Scope)
	fmt.Printf("Status:   %s\n", t.Status)
	if t.ContentHash != "" {
		fmt.Printf("Hash:     %s\n", truncateHash(t.ContentHash))
	}
	if t.Description != "" {
		fmt.Printf("Description: %s\n", t.Description)
	}
	if t.SourceURL != "" {
		fmt.Printf("Source URL: %s\n", displaySourceURL(t.SourceURL))
	}
	if t.SourceCommit != "" {
		fmt.Printf("Source Commit: %s\n", shortCommit(t.SourceCommit))
	}
	fmt.Printf("Created:  %s\n", clitime.Format(t.Created, clitime.Full))
	fmt.Printf("Updated:  %s\n", clitime.Format(t.Updated, clitime.Full))

	return nil
}

var templatesCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a new template",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		global, _ := cmd.Flags().GetBool("global")

		err := config.CreateTemplate(name, global)
		if err != nil {
			return err
		}
		if isJSONOutput() {
			return outputJSON(ActionResult{
				Status:  "success",
				Command: "templates create",
				Message: fmt.Sprintf("Template %s created successfully.", name),
				Details: map[string]interface{}{
					"name":   name,
					"global": global,
				},
			})
		}
		fmt.Printf("Template %s created successfully.\n", name)
		return nil
	},
}

var templatesDeleteCmd = &cobra.Command{
	Use:     "delete <name>",
	Aliases: []string{"rm"},
	Short:   "Delete a template",
	Args:    cobra.ExactArgs(1),
	RunE:    runTemplateDelete,
}

// runTemplateDelete implements the delete command with confirmation prompts.
// Scope defaults to project (the narrowest scope); deleting a global or user
// template requires --scope global, the root --global flag, or --scope user.
func runTemplateDelete(cmd *cobra.Command, args []string) error {
	name := args[0]

	// Get flags - handle nil cmd for testing
	var localOnly, hubOnly bool
	var rawScope string
	if cmd != nil {
		localOnly, _ = cmd.Flags().GetBool("local")
		hubOnly, _ = cmd.Flags().GetBool("hub-only")
		rawScope, _ = cmd.Flags().GetString("scope")
	}

	// The root --global flag selects the global scope (ptone/scion#1713);
	// otherwise delete defaults to project scope so an unscoped delete never
	// widens to global or user templates (ptone/scion#8318, ptone/scion#8643).
	scope, err := resolveTemplateTargetScope(rawScope)
	if err != nil {
		return err
	}

	if localOnly && scope == "user" {
		return newUsageError("--local cannot be used with --scope user (user-scoped templates exist only on the Hub)")
	}

	// Build resolution options
	opts := &ResolveOpts{
		LocalOnly:   localOnly,
		HubOnly:     hubOnly,
		ProjectOnly: scope == "project",
		GlobalOnly:  scope == "global",
		UserOnly:    scope == "user",
		AutoConfirm: autoConfirm,
	}

	// A hub error is returned (no silent fallback to the filesystem);
	// --local is the explicit filesystem-only view. With --global,
	// --scope global, or --scope user no project is read, so the project is
	// not linked or looked up: a hub token without project:read can delete
	// global or user templates (ptone/scion#1713, ptone/scion#8318,
	// ptone/scion#8643).
	var hubCtx *HubContext
	if !localOnly {
		var err error
		hubCtx, err = requireHubWith(projectPath, scope != "project")
		if err != nil {
			return err
		}
	}

	ctx := context.Background()
	matches, err := ResolveTemplateForDelete(ctx, name, hubCtx, opts)
	if err != nil {
		return err
	}

	// Delete each selected template
	for _, match := range matches {
		if err := deleteTemplateMatch(ctx, &match, hubCtx); err != nil {
			return err
		}
	}

	return nil
}

func registerTemplateDeleteFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("local", false, "Only search local filesystem")
	cmd.Flags().Bool("hub-only", false, "Only search Hub")
	cmd.Flags().String("scope", "", "Target scope (project, global, user; defaults to project, or global with --global)")
}

// deleteTemplateMatch deletes a single template match after confirmation.
func deleteTemplateMatch(ctx context.Context, match *TemplateMatch, hubCtx *HubContext) error {
	// Confirm deletion
	prompt := fmt.Sprintf("Delete template '%s' from %s?", match.Name, match.DisplayLocation())
	if !hubsync.ConfirmAction(prompt, true, autoConfirm) {
		fmt.Println("Skipped.")
		return nil
	}

	if match.IsLocal() {
		// Delete local template
		isGlobal := match.Location == LocationLocalGlobal
		if err := config.DeleteTemplate(match.Name, isGlobal); err != nil {
			return fmt.Errorf("failed to delete local template: %w", err)
		}
		if isJSONOutput() {
			return outputJSON(ActionResult{
				Status:  "success",
				Command: "templates delete",
				Message: fmt.Sprintf("Local template '%s' deleted successfully.", match.Name),
				Details: map[string]interface{}{
					"name":     match.Name,
					"location": string(match.Location),
				},
			})
		}
		fmt.Printf("Local template '%s' deleted successfully.\n", match.Name)
	} else {
		// Delete hub template
		deleteCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := hubCtx.Client.Templates().Delete(deleteCtx, match.HubTemplate.ID); err != nil {
			return fmt.Errorf("failed to delete Hub template: %w", err)
		}
		if isJSONOutput() {
			return outputJSON(ActionResult{
				Status:  "success",
				Command: "templates delete",
				Message: fmt.Sprintf("Hub template '%s' deleted successfully.", match.Name),
				Details: map[string]interface{}{
					"name":     match.Name,
					"location": string(match.Location),
					"id":       match.HubTemplate.ID,
				},
			})
		}
		fmt.Printf("Hub template '%s' deleted successfully.\n", match.Name)
	}

	return nil
}

var templatesCloneCmd = &cobra.Command{
	Use:   "clone <src-name> <dest-name>",
	Short: "Clone an existing template",
	Args:  cobra.ExactArgs(2),
	RunE:  runTemplateClone,
}

func runTemplateClone(cmd *cobra.Command, args []string) error {
	srcName := args[0]
	destName := args[1]

	// Get flags - handle nil cmd for testing
	var localOnly, hubOnly bool
	if cmd != nil {
		localOnly, _ = cmd.Flags().GetBool("local")
		hubOnly, _ = cmd.Flags().GetBool("hub-only")
	}

	// Destination scope from root's --global flag
	destGlobal := globalMode

	// Build resolution options
	opts := &ResolveOpts{
		LocalOnly:   localOnly,
		HubOnly:     hubOnly,
		AutoConfirm: autoConfirm,
	}

	// A hub error is returned (no silent fallback to the filesystem);
	// --local is the explicit filesystem-only view. With --global (a
	// global destination) the project is not linked or looked up
	// (requireHubForUpload): a hub token without project:read can clone a
	// global template (ptone/scion#1713).
	var hubCtx *HubContext
	if !localOnly {
		var err error
		hubCtx, err = requireHubForUpload(projectPath)
		if err != nil {
			return err
		}
	}

	ctx := context.Background()
	match, err := ResolveTemplate(ctx, srcName, hubCtx, opts, "clone")
	if err != nil {
		return err
	}

	// If source is a Hub template, we need to pull it first then clone
	if match.IsHub() {
		// Pull the Hub template to a temp location, then clone
		return cloneFromHubTemplate(hubCtx, match, destName, destGlobal)
	}

	// Local source - use existing clone function with the resolved path
	// We need to use the resolved path directly
	if err := cloneLocalTemplate(match.LocalPath, destName, destGlobal); err != nil {
		return err
	}

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "templates clone",
			Message: fmt.Sprintf("Template '%s' cloned to '%s' successfully.", srcName, destName),
			Details: map[string]interface{}{
				"source":      srcName,
				"destination": destName,
				"global":      destGlobal,
			},
		})
	}
	fmt.Printf("Template '%s' cloned to '%s' successfully.\n", srcName, destName)
	return nil
}

// cloneLocalTemplate clones from a local path to a destination.
func cloneLocalTemplate(srcPath, destName string, destGlobal bool) error {
	var destTemplatesDir string
	var err error

	if destGlobal {
		destTemplatesDir, err = config.GetGlobalTemplatesDir()
	} else {
		destTemplatesDir, err = config.GetProjectTemplatesDir()
	}
	if err != nil {
		return err
	}

	return config.CopyTemplateDir(srcPath, destTemplatesDir, destName)
}

// cloneFromHubTemplate pulls a Hub template and clones it locally.
func cloneFromHubTemplate(hubCtx *HubContext, match *TemplateMatch, destName string, destGlobal bool) error {
	// Determine destination path
	var destTemplatesDir string
	var err error

	if destGlobal {
		destTemplatesDir, err = config.GetGlobalTemplatesDir()
	} else {
		destTemplatesDir, err = config.GetProjectTemplatesDir()
	}
	if err != nil {
		return err
	}

	destPath := filepath.Join(destTemplatesDir, destName)
	if dir, oErr := scionfs.Open(destTemplatesDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly}); oErr == nil {
		exists, eErr := dir.Exists(destName)
		_ = dir.Close()
		if eErr != nil {
			return eErr
		}
		if exists {
			return fmt.Errorf("template %s already exists at %s", destName, destPath)
		}
	} else if !errors.Is(oErr, fs.ErrNotExist) {
		return oErr
	}

	// Pull directly to destination path
	fmt.Printf("Cloning Hub template '%s' to local '%s'...\n", match.Name, destName)
	return pullTemplateFromHubMatch(hubCtx, match, destPath)
}

var templatesUpdateDefaultCmd = &cobra.Command{
	Use:   "update-default",
	Short: "Update the global default template with the latest from the binary",
	Long: `Updates the default template in the global project (~/.scion/templates/default)
with the latest embedded defaults from the scion binary.

If the default template already exists, a warning is printed and no changes
are made. Use --force to overwrite the existing default template.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		force, _ := cmd.Flags().GetBool("force")
		err := config.UpdateDefaultTemplates(force, harness.EmbedOnlyHarnesses())
		if err != nil {
			return err
		}
		if isJSONOutput() {
			return outputJSON(ActionResult{
				Status:  "success",
				Command: "templates update-default",
				Message: "Default templates updated successfully.",
			})
		}
		fmt.Println("Default templates updated successfully.")
		return nil
	},
}

// templatesSyncCmd creates or updates a template in the Hub (upsert).
var templatesSyncCmd = &cobra.Command{
	Use:   "sync [template]",
	Short: "Create or update a template in the Hub (Hub only)",
	Long: `Sync a local template to the Hub. Creates the template if it doesn't exist,
or updates it with any changed files if it does. Syncing an existing template
mirrors the local directory: files deleted locally are removed from the Hub copy.

The harness type is automatically detected from the template's configuration file.
Use --scope <project|global|user> (or the root --global flag as shorthand for
--scope global) to choose the target scope on the Hub.

Use --all to sync all local templates to the Hub at once (reads project-local
templates inside a project, or global templates with --global or with --scope
global outside a project).

The template may also be given as a directory path: . or .., an absolute
path, or one containing a path separator (such as ./name). The directory is
synced as is, and the Hub name defaults to its base name (--name overrides it).
An argument containing a separator is therefore read relative to the current
directory, not looked up in the templates directories. Agents that share the
project workspace see the project's .scion directory read-only, so they edit a
template elsewhere in their checkout and sync it by path.

Examples:
  # Sync a local template to the Hub (project scope by default)
  scion templates sync custom-claude

  # Sync a template directory by path
  scion templates sync ./templates/planner

  # Sync the template in the current directory
  scion templates sync .

  # Sync all project templates to Hub
  scion templates sync --all

  # Sync with global scope
  scion --global templates sync custom-claude
  scion templates sync custom-claude --scope global

  # Sync to your user scope
  scion templates sync custom-claude --scope user

  # Sync with a different name on the Hub
  scion templates sync custom-claude --name my-team-claude`,
	Args: templateSyncArgs,
	RunE: runTemplateSync,
}

// templatesPushCmd is a semantic alias for sync.
var templatesPushCmd = &cobra.Command{
	Use:   "push [template]",
	Short: "Upload local template to Hub (alias for sync)",
	Long: `Push a local template to the Hub. This is a semantic alias for 'sync'.

The template may also be given as a directory path; see 'scion templates sync --help'.

Examples:
  # Push a local template to the Hub
  scion templates push custom-claude

  # Push a template directory by path
  scion templates push ./templates/planner --name planner

  # Push all project templates to Hub
  scion templates push --all

  # Push with global or user scope
  scion --global templates push custom-claude
  scion templates push custom-claude --scope user`,
	Args: templateSyncArgs,
	RunE: runTemplateSync,
}

// templateScopeFromGlobalFlag maps the root --global flag onto the TEMPLATE
// scope vocabulary, whose scopes are "global", "project" and "user".
//
// IT EXISTS TO BE THE COUNTERPART OF saScopeFromGlobalFlag, which maps the very
// same flag onto the SERVICE ACCOUNT vocabulary, whose scopes are "hub",
// "project" and "user". One presentation word, two domain words, and the two
// are deliberately not normalised to each other -- see the comment on
// saScopeFromGlobalFlag for why. Keeping each mapping in its own named function
// means the strings "global" and "hub" never appear together anywhere in the
// CLI except in the test that asserts they diverge.
func templateScopeFromGlobalFlag() string {
	if globalMode {
		return "global"
	}
	return "project"
}

// resolveTemplateTargetScope validates an explicit --scope flag value against
// the template scope vocabulary ("global", "project", "user"), enforces that
// root --global does not conflict with a non-global --scope, and falls back to
// templateScopeFromGlobalFlag() when --scope is empty.
func resolveTemplateTargetScope(rawScope string) (string, error) {
	switch rawScope {
	case "", "project", "global", "user":
	default:
		return "", newUsageError("--scope must be global, project, or user")
	}
	if globalMode {
		switch rawScope {
		case "", "global":
			return "global", nil
		default:
			return "", newUsageError("--global conflicts with --scope %s", rawScope)
		}
	}
	if rawScope == "" {
		return templateScopeFromGlobalFlag(), nil
	}
	return rawScope, nil
}

func registerTemplateSyncFlags(cmd *cobra.Command, verb string) {
	cmd.Flags().String("name", "", "Name for the template on the Hub (defaults to local template name)")
	cmd.Flags().Bool("all", false, fmt.Sprintf("%s all local templates to the Hub", verb))
	cmd.Flags().String("scope", "", "Target scope on the Hub (project, global, user; defaults to project, or global with --global)")
}

// templateSyncArgs is the Args validator for template sync/push: one
// template name or --all (not both), no --name with --all, valid --scope
// without --global conflict, and no --all with --scope user. Validating here,
// before root's PersistentPreRunE, keeps these reported as usage errors
// (ptone/scion#2859).
func templateSyncArgs(cmd *cobra.Command, args []string) error {
	if err := nameOrAllArgs("template")(cmd, args); err != nil {
		return err
	}
	all, _ := cmd.Flags().GetBool("all")
	hubName, _ := cmd.Flags().GetString("name")
	if all && hubName != "" {
		return fmt.Errorf("cannot use --name with --all")
	}
	rawScope, _ := cmd.Flags().GetString("scope")
	destScope, err := resolveTemplateTargetScope(rawScope)
	if err != nil {
		return err
	}
	if all && destScope == "user" {
		return newUsageError("cannot use --all with --scope user (local templates have no user scope)")
	}
	return nil
}

// runTemplateSync implements the shared logic for sync and push commands.
func runTemplateSync(cmd *cobra.Command, args []string) error {
	var hubName, rawScope string
	var syncAll bool
	if cmd != nil {
		hubName, _ = cmd.Flags().GetString("name")
		syncAll, _ = cmd.Flags().GetBool("all")
		rawScope, _ = cmd.Flags().GetString("scope")
	}

	destScope, err := resolveTemplateTargetScope(rawScope)
	if err != nil {
		return err
	}
	if syncAll && destScope == "user" {
		return newUsageError("cannot use --all with --scope user (local templates have no user scope)")
	}

	// Arguments and --all/--name were validated by templateSyncArgs; this
	// guard only protects args[0] below for a direct caller that skips it.
	if !syncAll && len(args) == 0 {
		return newUsageError("requires a template name argument or --all flag")
	}

	// A directory path argument is resolved before contacting the Hub, so a
	// bad path or an unusable derived name fails fast.
	var pathTpl *config.Template
	if !syncAll {
		tpl, isPath, err := templateSyncPathSource(args[0])
		if err != nil {
			return err
		}
		if isPath {
			if hubName == "" {
				if err := checkDerivedTemplateName(tpl); err != nil {
					return err
				}
				hubName = tpl.Name
			}
			pathTpl = tpl
		}
	}

	// Check Hub availability first (we need it for sync anyway). A --global,
	// --scope global, or --scope user sync does not link or look up the
	// project (ptone/scion#1713, ptone/scion#8643).
	hubCtx, err := requireHubWith(projectPath, destScope != "project")
	if err != nil {
		return err
	}
	PrintUsingHub(hubCtx.Endpoint)

	if syncAll {
		return syncAllTemplatesToHub(hubCtx, destScope)
	}

	tpl := pathTpl
	if tpl == nil {
		localTemplateName := args[0]

		// If no explicit Hub name, use the local template name
		if hubName == "" {
			hubName = localTemplateName
		}

		// Build resolution options - local only for source, since we're syncing TO hub
		opts := &ResolveOpts{
			LocalOnly:   true,
			AutoConfirm: autoConfirm,
		}

		ctx := context.Background()
		match, err := ResolveTemplate(ctx, localTemplateName, nil, opts, "sync")
		if err != nil {
			return fmt.Errorf("template '%s' not found locally: %w", localTemplateName, err)
		}

		if !match.IsLocal() {
			return fmt.Errorf("internal error: expected local template but got hub")
		}

		// Create template object for harness detection
		tpl = &config.Template{Name: match.Name, Path: match.LocalPath}
	}

	// Detect harness type from template config (optional - can be resolved during agent provisioning)
	harnessType, err := detectHarnessType(tpl)
	if err != nil {
		return fmt.Errorf("failed to read template config: %w", err)
	}

	// Warn if template uses deprecated hubAccess.scopes
	warnDeprecatedHubAccessScopes(tpl.Name, tpl.Path)

	return syncTemplateToHub(hubCtx, hubName, tpl.Path, destScope, harnessType)
}

// isSyncPathArg reports whether arg names a local directory by path rather
// than by bare resource name: "." or "..", an absolute path, or one
// containing a path separator (such as ./name).
func isSyncPathArg(arg string) bool {
	return arg == "." || arg == ".." || filepath.IsAbs(arg) ||
		strings.ContainsRune(arg, '/') || strings.ContainsRune(arg, filepath.Separator)
}

// templateSyncPathSource reports whether arg names a template directory by
// path rather than by template name: "." or "..", an absolute path, or one
// containing a path separator such as ./name (template names never do). For
// a path it returns the template in that directory, made absolute, or an
// error when it is not an existing directory. The template's name is derived
// as config.FindTemplateWithContext derives it for an absolute path.
func templateSyncPathSource(arg string) (tpl *config.Template, isPath bool, err error) {
	if !isSyncPathArg(arg) {
		return nil, false, nil
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return nil, true, fmt.Errorf("cannot resolve template path %q: %w", arg, err)
	}
	tpl, err = config.TemplateFromDir(abs)
	if err != nil {
		return nil, true, err
	}
	return tpl, true, nil
}

// checkDerivedTemplateName refuses a Hub name derived from a template
// directory that cannot serve as a template name: an empty one (the
// directory is named after a content hash) or one with no usable characters.
func checkDerivedTemplateName(tpl *config.Template) error {
	if tpl.Name == "" || api.Slugify(tpl.Name) == "" {
		return newUsageError("cannot derive a template name from directory %s; set one with --name", tpl.Path)
	}
	return nil
}

// syncAllTemplatesToHub syncs all local templates from the selected source
// directory (project-local inside a project, or global with --global or outside
// a project) to the Hub in the given target scope.
func syncAllTemplatesToHub(hubCtx *HubContext, scope string) error {
	// Source directory follows --global (globalMode) inside a project, and
	// falls back to global outside a project (e.g. 'templates sync --all
	// --scope global' run outside a project), independent of target --scope.
	// Respect --project via localProjectDir() so a local project path reads
	// that project's templates and a hub project reference never leaks CWD's
	// project-local templates into another project (ptone/scion#5217).
	gp := localProjectDir()
	if globalDir, err := config.GetGlobalDir(); err == nil && gp == globalDir {
		gp = "" // outside a project (or --project global): no project-local source
	}
	localGlobal, localProject, err := config.ListTemplatesGroupedForProject(gp)
	if err != nil {
		return fmt.Errorf("failed to list local templates: %w", err)
	}

	sourceScope := templateScopeFromGlobalFlag()
	if sourceScope != "global" && scope == "global" {
		if gp == "" {
			sourceScope = "global"
		}
	}
	var templates []*config.Template
	if sourceScope == "global" {
		templates = localGlobal
	} else {
		templates = localProject
	}

	if len(templates) == 0 {
		fmt.Printf("No local %s templates found to sync.\n", sourceScope)
		return nil
	}

	fmt.Printf("Syncing %d local %s template(s) to Hub (%s scope)...\n", len(templates), sourceScope, scope)

	var synced, failed int
	for _, tpl := range templates {
		harnessType, err := detectHarnessType(tpl)
		if err != nil {
			fmt.Printf("  %s: failed to detect harness type: %v\n", tpl.Name, err)
			failed++
			continue
		}

		// Warn if template uses deprecated hubAccess.scopes
		warnDeprecatedHubAccessScopes(tpl.Name, tpl.Path)

		err = syncTemplateToHub(hubCtx, tpl.Name, tpl.Path, scope, harnessType)
		if err != nil {
			fmt.Printf("  %s: failed: %v\n", tpl.Name, err)
			failed++
			continue
		}
		synced++
	}

	fmt.Printf("\n%d template(s) synced", synced)
	if failed > 0 {
		fmt.Printf(", %d failed", failed)
	}
	fmt.Println()

	return nil
}

// templatesPullCmd downloads a template from the Hub.
var templatesPullCmd = &cobra.Command{
	Use:   "pull <name>",
	Short: "Download a template from Hub to local cache (Hub only)",
	Long: `Pull a template from the Hub to the local filesystem.

Examples:
  # Pull a template from Hub
  scion template pull custom-claude

  # Pull to a specific location
  scion template pull custom-claude --to .scion/templates/custom`,
	Args: cobra.ExactArgs(1),
	RunE: runTemplatePull,
}

func runTemplatePull(cmd *cobra.Command, args []string) error {
	name := args[0]

	// Get flags - handle nil cmd for testing
	var toPath string
	if cmd != nil {
		toPath, _ = cmd.Flags().GetString("to")
	}

	// Check Hub availability. Under --global no project is read or linked
	// (ptone/scion#8001).
	hubCtx, err := requireHubWith(projectPath, globalMode)
	if err != nil {
		return err
	}
	PrintUsingHub(hubCtx.Endpoint)

	// Build resolution options - Hub only for pull
	opts := &ResolveOpts{
		HubOnly:     true,
		ProjectOnly: false,
		GlobalOnly:  globalMode,
		AutoConfirm: autoConfirm,
	}

	ctx := context.Background()
	match, err := ResolveTemplate(ctx, name, hubCtx, opts, "pull")
	if err != nil {
		return err
	}

	if !match.IsHub() {
		return fmt.Errorf("internal error: expected Hub template but got local")
	}

	return pullTemplateFromHubMatch(hubCtx, match, toPath)
}

// pullTemplateFromHubMatch downloads a template from a resolved Hub match.
func pullTemplateFromHubMatch(hubCtx *HubContext, match *TemplateMatch, toPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	template := match.HubTemplate
	name := template.Name

	// Determine the destination: --to, or the template's name below the
	// project templates directory. It is opened (and created) before
	// anything is fetched; files are written through this os.Root so they
	// stay inside it.
	var parentDir string
	if toPath == "" {
		projectTemplatesDir, err := config.GetProjectTemplatesDir()
		if err != nil {
			return fmt.Errorf("failed to get templates directory: %w", err)
		}
		parentDir = projectTemplatesDir
	}
	root, destPath, err := openPullDestination(toPath, parentDir, name)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	// Request download URLs
	fmt.Printf("Requesting download URLs for template '%s'...\n", name)
	downloadResp, err := hubCtx.Client.Templates().RequestDownloadURLs(ctx, template.ID)
	if err != nil {
		return fmt.Errorf("failed to get download URLs: %w", err)
	}

	// Every entry must be a canonical relative path before anything is written.
	if err := validateDownloadEntries(downloadResp.Files); err != nil {
		return err
	}

	// Download files
	fmt.Printf("Downloading %d files to %s...\n", len(downloadResp.Files), destPath)
	for _, fileInfo := range downloadResp.Files {
		// Download file content
		content, err := hubCtx.Client.Templates().DownloadFile(ctx, fileInfo.URL)
		if err != nil {
			return fmt.Errorf("failed to download %s: %w", fileInfo.Path, err)
		}

		// Write file, creating parent directories as needed, with the
		// executable bit the Hub recorded (ptone/scion#5652).
		if err := writePulledFile(root, fileInfo.Path, content, fileInfo.Mode); err != nil {
			return fmt.Errorf("failed to write %s: %w", fileInfo.Path, err)
		}
		fmt.Printf("  Downloaded: %s\n", fileInfo.Path)
	}

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "templates pull",
			Message: fmt.Sprintf("Template '%s' pulled successfully.", name),
			Details: map[string]interface{}{
				"name":        name,
				"id":          template.ID,
				"destination": destPath,
				"filesCount":  len(downloadResp.Files),
			},
		})
	}

	fmt.Printf("Template '%s' pulled successfully to %s\n", name, destPath)

	return nil
}

// isTemplateNoFilesError reports whether err is the Hub's download-URL
// rejection for a template record that has no files: a validation_error API
// error whose message contains "has no files". The Hub embeds the template
// name and ID in the message ("template NAME (ID) has no files ..."), so
// only the fixed part is matched.
func isTemplateNoFilesError(err error) bool {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Code == apiclient.ErrCodeValidationError && strings.Contains(apiErr.Message, "has no files")
}

// resyncTemplateAfterConflict handles a 409 template_conflict from finalize:
// another push changed the template on the Hub after this one diffed against
// it, and nothing was committed. It re-reads the template, re-diffs the
// local files against the Hub's current manifest, uploads what differs and
// finalizes once more against the new content hash. A second conflict fails
// with a clear message rather than looping.
//
// Sync mirrors the local directory, so a successful retry replaces the
// other push's version with this one (ptone/scion#4221).
func resyncTemplateAfterConflict(ctx context.Context, hubCtx *HubContext, name, templateID string, root *os.Root, files []hubclient.FileInfo, manifest *hubclient.TemplateManifest) (*hubclient.Template, error) {
	fmt.Printf("Template '%s' was changed on the Hub by another push during this sync; re-checking and retrying once...\n", name)

	current, err := hubCtx.Client.Templates().Get(ctx, templateID)
	if err != nil {
		return nil, fmt.Errorf("failed to re-read template after conflict: %w", err)
	}

	remoteHashes := make(map[string]string)
	downloadResp, err := hubCtx.Client.Templates().RequestDownloadURLs(ctx, templateID)
	switch {
	case err == nil:
		for _, f := range downloadResp.Files {
			remoteHashes[f.Path] = f.Hash
		}
	case isTemplateNoFilesError(err):
		// No files on the Hub: everything is uploaded.
	default:
		return nil, fmt.Errorf("failed to re-read template manifest after conflict: %w", err)
	}

	var toUpload []hubclient.FileUploadRequest
	for _, f := range files {
		if remoteHashes[f.Path] != f.Hash {
			toUpload = append(toUpload, hubclient.FileUploadRequest{Path: f.Path, Size: f.Size})
		}
	}
	uploadID, err := uploadTemplateFiles(ctx, hubCtx, templateID, root, toUpload, files, "Uploaded")
	if err != nil {
		return nil, err
	}

	template, err := hubCtx.Client.Templates().Finalize(ctx, templateID, manifest, current.ContentHash, uploadID)
	if hubclient.IsTemplateConflictError(err) {
		return nil, fmt.Errorf("template '%s' was changed on the Hub again while retrying; nothing from this sync was committed. Re-run the sync to push the local version", name)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to finalize template after conflict retry: %w", err)
	}
	return template, nil
}

// uploadTemplateFiles requests upload URLs for reqs and uploads the matching
// collected files, read through root, printing "  <verb>: <path>" for each.
// It returns the upload ID of the upload response, which the following
// finalize sends back (ptone/scion#4223); it is empty when reqs is empty or
// the Hub predates upload IDs.
func uploadTemplateFiles(ctx context.Context, hubCtx *HubContext, templateID string, root *os.Root, reqs []hubclient.FileUploadRequest, files []hubclient.FileInfo, verb string) (string, error) {
	if len(reqs) == 0 {
		return "", nil
	}
	uploadResp, err := hubCtx.Client.Templates().RequestUploadURLs(ctx, templateID, reqs)
	if err != nil {
		return "", fmt.Errorf("failed to get upload URLs: %w", err)
	}
	if err := uploadTemplateURLs(ctx, hubCtx.Client.Templates(), root, files, uploadResp.UploadURLs, verb); err != nil {
		return "", err
	}
	return uploadResp.UploadID, nil
}

// uploadTemplateURLs uploads the collected template files that have an
// upload URL. Each file is read through root, which must be opened at the
// collected template directory, and verified against its collected size and
// hash with transfer.ReadCollectedFile; a mismatch fails before any byte of
// that file is sent, and stops the upload. With a non-empty verb it prints
// "  <verb>: <path>" for each uploaded file and a warning for a URL with no
// matching file; with an empty verb it prints nothing.
func uploadTemplateURLs(ctx context.Context, up signedURLUploader, root *os.Root, files []hubclient.FileInfo, urls []hubclient.UploadURLInfo, verb string) error {
	var missing, sent func(string)
	if verb != "" {
		missing = func(path string) { fmt.Printf("  Warning: no matching file for %s\n", path) }
		sent = func(path string) { fmt.Printf("  %s: %s\n", verb, path) }
	}
	return uploadCollectedFiles(ctx, up, root, collectedByPath(files), urls, missing, sent)
}

// warnInvalidLocalTemplateAgentConfig validates the effective agent config file
// in root (scion-agent.yaml -> .yml -> .json) and prints a warning to stderr if
// it fails schema validation or fails to parse.
func warnInvalidLocalTemplateAgentConfig(root *os.Root, templateName string, files []hubclient.FileInfo) {
	present := make(map[string]bool, len(files))
	for _, f := range files {
		present[f.Path] = true
	}
	dir, err := scionfs.FromRoot(root, templateName, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return
	}
	defer func() { _ = dir.Close() }()
	for _, cfgName := range []string{"scion-agent.yaml", "scion-agent.yml", "scion-agent.json"} {
		if !present[cfgName] {
			continue
		}
		data, err := dir.ReadFile(cfgName)
		if err != nil {
			return
		}
		findings, err := config.ValidateTemplateAgentConfig(cfgName, data)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: template %s: agent config %s is invalid: %v\n", templateName, cfgName, err)
			return
		}
		if len(findings) > 0 {
			fmt.Fprintf(os.Stderr, "Warning: %s\n", config.FormatAgentConfigValidationError(templateName, cfgName, findings))
		}
		for _, w := range config.TemplateAgentConfigWarnings(cfgName, data) {
			fmt.Fprintf(os.Stderr, "Warning: template %s: agent config %s: %s\n", templateName, cfgName, w)
		}
		return
	}
}

// isDefinitivePendingSyncError reports whether err is a definitive Hub 4xx
// refusal from upload or finalize that guarantees the Hub did not commit the
// template. Ambiguous statuses (408 Request Timeout, 409 Conflict where
// another push may have committed, 5xx, and transport errors) return false so
// cleanup must verify status == "pending" via Get before deleting.
func isDefinitivePendingSyncError(err error) bool {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode < 400 || apiErr.StatusCode >= 500 {
		return false
	}
	return apiErr.StatusCode != http.StatusRequestTimeout && apiErr.StatusCode != http.StatusConflict
}

// cleanupPendingTemplate deletes a newly created pending template after a
// failed sync only when it is known to still be pending: either after a
// definitive 4xx refusal from upload or finalize (when no conflict resync took
// place), or after a Get confirms status == "pending". Ambiguous failures
// (transport errors, 5xx, conflicts, or a failed Get) leave an active template
// untouched.
func cleanupPendingTemplate(ctx context.Context, templates hubclient.TemplateService, templateID string, syncErr error, afterConflict bool) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	shouldDelete := !afterConflict && isDefinitivePendingSyncError(syncErr)
	if !shouldDelete {
		tpl, getErr := templates.Get(cleanupCtx, templateID)
		if getErr != nil || tpl == nil || tpl.Status != "pending" {
			return
		}
	}
	if delErr := templates.Delete(cleanupCtx, templateID); delErr != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to clean up pending template %s: %v\n", templateID, delErr)
	}
}

// syncTemplateToHub creates or updates a template in the Hub.
// If a template with the same name already exists, only changed files are uploaded.
func syncTemplateToHub(hubCtx *HubContext, name, localPath, scope, harnessType string) (retErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Default scope
	if scope == "" {
		scope = "project"
	}

	// Collect local files
	fmt.Printf("Scanning template files in %s...\n", localPath)
	files, err := hubclient.CollectFiles(localPath, nil)
	if err != nil {
		return fmt.Errorf("failed to scan template files: %w", err)
	}
	fmt.Printf("Found %d files\n", len(files))
	// Sync mirrors the local directory, so an empty one would mean deleting
	// every file from the Hub record, which the Hub rejects. Refuse up front.
	if len(files) == 0 {
		return fmt.Errorf("no files to sync in %s; a template needs at least one file", localPath)
	}
	// Uploads read through this root; see transfer.ReadCollectedFile.
	root, err := os.OpenRoot(localPath)
	if err != nil {
		return fmt.Errorf("failed to open template directory %s: %w", localPath, err)
	}
	defer func() { _ = root.Close() }()

	// Pre-check the effective agent config locally before creating or uploading
	// to the Hub (warns per D5; Hub remains the authority when enforcing).
	warnInvalidLocalTemplateAgentConfig(root, name, files)

	// Build file upload request
	fileReqs := make([]hubclient.FileUploadRequest, len(files))
	for i, f := range files {
		fileReqs[i] = hubclient.FileUploadRequest{
			Path: f.Path,
			Size: f.Size,
		}
	}

	// Get project ID for project scope
	var projectID string
	if scope == "project" {
		projectID, err = GetProjectID(hubCtx)
		if err != nil {
			return err
		}
	}

	// Check if a template with this name already exists in the same scope
	var templateID string
	existingResp, err := hubCtx.Client.Templates().List(ctx, &hubclient.ListTemplatesOptions{
		Name:      name,
		Scope:     scope,
		ProjectID: projectID,
		Status:    "active",
	})
	if err != nil {
		return fmt.Errorf("failed to check for existing template: %w", err)
	}

	// Find exact name match
	var existingTemplate *hubclient.Template
	for i := range existingResp.Templates {
		if existingResp.Templates[i].Name == name {
			existingTemplate = &existingResp.Templates[i]
			break
		}
	}

	// Build a map of local files by path for easy lookup
	localFileMap := make(map[string]*hubclient.FileInfo)
	for i := range files {
		localFileMap[files[i].Path] = &files[i]
	}

	// Track which files need to be uploaded
	var filesToUpload []hubclient.FileUploadRequest
	// expectedHash is the Hub content hash this sync diffs against. Finalize
	// sends it so the Hub refuses the commit (409) if another push lands
	// first (ptone/scion#4221).
	var expectedHash string

	// Track a newly created pending template so that if upload or finalize
	// fails (for example, Hub 422 invalid_agent_config), we clean it up and
	// retries do not collide with the unique (slug, scope, scope_id) index.
	// Delete only when known to still be pending so an ambiguous finalize
	// error cannot remove a template the Hub already activated.
	var createdPendingID string
	var resyncedAfterConflict bool
	defer func() {
		if createdPendingID != "" {
			cleanupPendingTemplate(ctx, hubCtx.Client.Templates(), createdPendingID, retErr, resyncedAfterConflict)
		}
	}()

	if existingTemplate != nil {
		templateID = existingTemplate.ID
		expectedHash = existingTemplate.ContentHash

		// Fetch existing file manifest to compare hashes
		fmt.Printf("Checking for changes in template '%s'...\n", name)
		downloadResp, err := hubCtx.Client.Templates().RequestDownloadURLs(ctx, templateID)

		// Check if the template exists but has no files (e.g., due to previous storage misconfiguration)
		// In this case, treat it like a new template that needs all files uploaded
		templateNeedsFullUpload := false
		if err != nil {
			// A "has no files" error means the template record exists but was
			// never finalized (e.g., storage was misconfigured during initial sync)
			if isTemplateNoFilesError(err) {
				fmt.Printf("Template '%s' exists but has no files (possibly from incomplete previous sync).\n", name)
				fmt.Printf("Uploading all files...\n")
				templateNeedsFullUpload = true
				filesToUpload = fileReqs
			} else {
				return fmt.Errorf("failed to get existing template manifest: %w", err)
			}
		}

		if !templateNeedsFullUpload {
			// Build map of remote file hashes
			remoteHashes := make(map[string]string)
			for _, f := range downloadResp.Files {
				remoteHashes[f.Path] = f.Hash
			}

			// Compare local vs remote - find changed/new files
			for _, localFile := range files {
				remoteHash, exists := remoteHashes[localFile.Path]
				if !exists || remoteHash != localFile.Hash {
					filesToUpload = append(filesToUpload, hubclient.FileUploadRequest{
						Path: localFile.Path,
						Size: localFile.Size,
					})
				}
			}

			// Sync mirrors the local directory: any remote path that is not
			// in the local manifest (a file deleted locally) is dropped from
			// the Hub record by finalizing with the local manifest.
			var removed []string
			for remotePath := range remoteHashes {
				if _, local := localFileMap[remotePath]; !local {
					removed = append(removed, remotePath)
				}
			}
			sort.Strings(removed)

			// A changed executable bit alone needs a finalize too: the
			// content hash does not cover modes (ptone/scion#5652).
			modeChanged := modeOnlyChanges(files, downloadResp.Files)

			// Check if anything changed
			if len(filesToUpload) == 0 && len(removed) == 0 && len(modeChanged) == 0 {
				fmt.Printf("Template '%s' is already up to date.\n", name)
				fmt.Printf("  ID: %s\n", templateID)
				fmt.Printf("  Content Hash: %s\n", truncateHash(existingTemplate.ContentHash))
				return nil
			}

			if len(removed) > 0 {
				fmt.Printf("Removing %d file(s) no longer present locally from the Hub:\n", len(removed))
				for _, p := range removed {
					fmt.Printf("  - %s\n", p)
				}
			}
			if len(filesToUpload) > 0 {
				fmt.Printf("Found %d changed file(s), updating template...\n", len(filesToUpload))
			}
			if len(modeChanged) > 0 {
				fmt.Printf("Updating the executable bit of %d file(s):\n", len(modeChanged))
				for _, p := range modeChanged {
					fmt.Printf("  ~ %s\n", p)
				}
			}
		}
	} else {
		// Create new template - upload all files
		fmt.Printf("Creating template '%s' in Hub...\n", name)
		createReq := &hubclient.CreateTemplateRequest{
			Name:      name,
			Harness:   harnessType,
			Scope:     scope,
			ProjectID: projectID,
		}

		resp, err := hubCtx.Client.Templates().Create(ctx, createReq)
		if err != nil {
			return fmt.Errorf("failed to create template: %w", err)
		}

		templateID = resp.Template.ID
		createdPendingID = templateID
		expectedHash = resp.Template.ContentHash
		fmt.Printf("Template created with ID: %s\n", templateID)

		// All files need to be uploaded for new templates
		filesToUpload = fileReqs
	}

	// Request upload URLs only for files that need uploading. Skipped when
	// files are only being dropped from the manifest: every file it lists is
	// already stored, so Finalize alone replaces the manifest.
	var uploadID string
	if len(filesToUpload) > 0 {
		fmt.Printf("Uploading %d file(s)...\n", len(filesToUpload))
		uploadID, err = uploadTemplateFiles(ctx, hubCtx, templateID, root, filesToUpload, files, "Uploaded")
		if err != nil {
			return err
		}
	}

	// Build manifest
	manifest := &hubclient.TemplateManifest{
		Version: "1.0",
		Harness: harnessType,
		Files:   make([]hubclient.TemplateFile, len(files)),
	}
	for i, f := range files {
		manifest.Files[i] = hubclient.TemplateFile{
			Path: f.Path,
			Size: f.Size,
			Hash: f.Hash,
			Mode: f.Mode,
		}
	}

	// Finalize template
	fmt.Println("Finalizing template...")
	template, err := hubCtx.Client.Templates().Finalize(ctx, templateID, manifest, expectedHash, uploadID)
	if hubclient.IsTemplateConflictError(err) {
		resyncedAfterConflict = true
		template, err = resyncTemplateAfterConflict(ctx, hubCtx, name, templateID, root, files, manifest)
		if err != nil {
			return err
		}
	} else if err != nil {
		// If finalize failed because files are missing from storage (e.g., stale
		// manifest from a previous incomplete sync or storage data loss), retry
		// by re-uploading all files.
		if !strings.Contains(err.Error(), "file not found") {
			return fmt.Errorf("failed to finalize template: %w", err)
		}

		fmt.Println("Some files missing from storage, re-uploading all files...")
		var retryUploadID string
		retryUploadID, err = uploadTemplateFiles(ctx, hubCtx, templateID, root, fileReqs, files, "Re-uploaded")
		if err != nil {
			return fmt.Errorf("re-upload for retry: %w", err)
		}
		template, err = hubCtx.Client.Templates().Finalize(ctx, templateID, manifest, expectedHash, retryUploadID)
		if hubclient.IsTemplateConflictError(err) {
			return fmt.Errorf("template '%s' was changed on the Hub by another push while re-uploading; nothing from this sync was committed. Re-run the sync to push the local version", name)
		}
		if err != nil {
			return fmt.Errorf("failed to finalize template after retry: %w", err)
		}
	}

	// Finalize succeeded; keep the template.
	createdPendingID = ""

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "templates sync",
			Message: fmt.Sprintf("Template '%s' synced successfully.", name),
			Details: map[string]interface{}{
				"id":            template.ID,
				"name":          name,
				"status":        template.Status,
				"contentHash":   template.ContentHash,
				"scope":         scope,
				"filesUploaded": len(filesToUpload),
			},
		})
	}

	fmt.Printf("Template '%s' synced successfully!\n", name)
	fmt.Printf("  ID: %s\n", template.ID)
	fmt.Printf("  Status: %s\n", template.Status)
	fmt.Printf("  Content Hash: %s\n", truncateHash(template.ContentHash))

	return nil
}

// templatesStatusCmd shows the sync state of templates between local and Hub.
var templatesStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show template sync status between local and Hub",
	Long: `Show the sync status of templates between the local filesystem and the Hub.

Compares local templates with Hub templates to determine which are synced,
out of date, or only present in one location.

Examples:
  # Show sync status for project templates
  scion templates status

  # Show sync status for global templates
  scion --global templates status`,
	RunE: runTemplateStatus,
}

func runTemplateStatus(cmd *cobra.Command, args []string) error {
	// Get local templates grouped by scope
	localGlobal, localProject, err := config.ListTemplatesGrouped()
	if err != nil {
		return fmt.Errorf("failed to list local templates: %w", err)
	}

	// Check Hub availability. Under --global no project is read or linked
	// (ptone/scion#8001).
	hubCtx, err := requireHubWith(projectPath, globalMode)
	if err != nil {
		return err
	}
	PrintUsingHub(hubCtx.Endpoint)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var projectID string
	if !globalMode {
		projectID, _ = GetProjectID(hubCtx)
	}

	// Fetch hub templates
	var hubProject, hubGlobal []hubclient.Template
	if projectID != "" {
		resp, err := hubCtx.Client.Templates().List(ctx, &hubclient.ListTemplatesOptions{
			Scope:     "project",
			ProjectID: projectID,
			Status:    "active",
		})
		if err == nil {
			hubProject = resp.Templates
		}
	}
	globalResp, err := hubCtx.Client.Templates().List(ctx, &hubclient.ListTemplatesOptions{
		Scope:  "global",
		Status: "active",
	})
	if err == nil {
		hubGlobal = globalResp.Templates
	}

	// Determine which scope to show
	var localTemplates []*config.Template
	var hubTemplates []hubclient.Template
	scopeLabel := "project"
	if globalMode {
		localTemplates = localGlobal
		hubTemplates = hubGlobal
		scopeLabel = "global"
	} else {
		localTemplates = localProject
		hubTemplates = hubProject
	}

	// Build status entries
	type statusEntry struct {
		Name      string `json:"name"`
		Local     bool   `json:"local"`
		Hub       bool   `json:"hub"`
		Status    string `json:"status"`
		LocalHash string `json:"localHash,omitempty"`
		HubHash   string `json:"hubHash,omitempty"`
	}

	// Build lookup maps
	localMap := make(map[string]*config.Template)
	for _, t := range localTemplates {
		localMap[t.Name] = t
	}
	hubMap := make(map[string]*hubclient.Template)
	for i := range hubTemplates {
		hubMap[hubTemplates[i].Name] = &hubTemplates[i]
	}

	// Collect all template names
	nameSet := make(map[string]bool)
	for _, t := range localTemplates {
		nameSet[t.Name] = true
	}
	for _, t := range hubTemplates {
		nameSet[t.Name] = true
	}

	var names []string
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)

	var entries []statusEntry
	for _, name := range names {
		local := localMap[name]
		hub := hubMap[name]

		entry := statusEntry{
			Name:  name,
			Local: local != nil,
			Hub:   hub != nil,
		}

		if local != nil && hub != nil {
			// Both exist - compare manifests (the hashes are reported
			// only; see localMatchesHub)
			files, err := hubclient.CollectFiles(local.Path, nil)
			if err == nil {
				entry.LocalHash = computeLocalContentHash(files)
				entry.HubHash = hub.ContentHash
				if localMatchesHub(files, hub.Files, hub.ContentHash) {
					entry.Status = "synced"
				} else {
					entry.Status = "out of date"
				}
			} else {
				entry.Status = "unknown (hash error)"
			}
		} else if local != nil {
			entry.Status = "local only"
		} else {
			entry.Status = "hub only"
		}

		entries = append(entries, entry)
	}

	if isJSONOutput() {
		return outputJSON(map[string]interface{}{
			"scope":     scopeLabel,
			"projectId": projectID,
			"templates": entries,
		})
	}

	projectName := ""
	if projectID != "" {
		projectName = projectID
	}
	fmt.Printf("Project: %s\n\n", projectName)

	if len(entries) == 0 {
		fmt.Println("No templates found.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "TEMPLATE\tLOCAL\tHUB\tSTATUS")
	for _, e := range entries {
		localStr := "no"
		if e.Local {
			localStr = "yes"
		}
		hubStr := "no"
		if e.Hub {
			hubStr = "yes"
		}
		status := e.Status
		switch e.Status {
		case "synced":
			status = "synced (hash match)"
		case "out of date":
			status = "out of date (local differs)"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", e.Name, localStr, hubStr, status)
	}
	_ = w.Flush()

	return nil
}

// warnDeprecatedHubAccessScopes checks a local template's config file for
// deprecated hubAccess.scopes and emits a warning to stderr. Agent authorization
// is now controlled by the --role flag; hubAccess.scopes are ignored at dispatch.
func warnDeprecatedHubAccessScopes(name, templatePath string) {
	dir, err := scionfs.Open(templatePath, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return
	}
	defer func() { _ = dir.Close() }()

	var (
		cfgName string
		data    []byte
	)
	for _, candidate := range []string{"scion-agent.yaml", "scion-agent.yml", "scion-agent.json"} {
		b, rErr := dir.ReadFile(candidate)
		if rErr == nil {
			cfgName = candidate
			data = b
			break
		}
		if !errors.Is(rErr, fs.ErrNotExist) {
			return
		}
	}
	if cfgName == "" {
		return
	}

	// Parse into a struct that only captures hubAccess.scopes, ignoring all
	// other fields. This works regardless of the Go ScionConfig struct shape.
	var raw struct {
		HubAccess *struct {
			Scopes []string `json:"scopes" yaml:"scopes"`
		} `json:"hubAccess" yaml:"hubAccess"`
	}
	ext := filepath.Ext(cfgName)
	if ext == ".yaml" || ext == ".yml" {
		if yamlErr := yaml.Unmarshal(data, &raw); yamlErr != nil {
			return
		}
	} else {
		if jsonErr := json.Unmarshal(data, &raw); jsonErr != nil {
			return
		}
	}
	if raw.HubAccess != nil && len(raw.HubAccess.Scopes) > 0 {
		fmt.Fprintf(os.Stderr, "Warning: template %q uses deprecated hubAccess.scopes; "+
			"agent authorization is now controlled by the --role flag. "+
			"hubAccess.scopes will be ignored at dispatch.\n", name)
	}
}

func init() {
	rootCmd.AddCommand(templatesCmd)
	templatesCmd.AddCommand(templatesListCmd)
	templatesCmd.AddCommand(templatesShowCmd)
	templatesCmd.AddCommand(templatesCreateCmd)
	templatesCmd.AddCommand(templatesCloneCmd)
	templatesCmd.AddCommand(templatesDeleteCmd)
	templatesCmd.AddCommand(templatesUpdateDefaultCmd)

	// Import command
	templatesCmd.AddCommand(templatesImportCmd)

	// Hub-only commands
	templatesCmd.AddCommand(templatesSyncCmd)
	templatesCmd.AddCommand(templatesPushCmd)
	templatesCmd.AddCommand(templatesPullCmd)
	templatesCmd.AddCommand(templatesStatusCmd)

	// Flags for update-default command
	templatesUpdateDefaultCmd.Flags().Bool("force", false, "Overwrite the existing default template")

	// Flags for list command
	registerTemplateListFlags(templatesListCmd)

	// Flags for show command
	templatesShowCmd.Flags().Bool("local", false, "Only search local filesystem")
	templatesShowCmd.Flags().Bool("hub-only", false, "Only search Hub")

	// Flags for delete command
	registerTemplateDeleteFlags(templatesDeleteCmd)

	// Flags for clone command
	templatesCloneCmd.Flags().Bool("local", false, "Only search local filesystem for source")
	templatesCloneCmd.Flags().Bool("hub-only", false, "Only search Hub for source")

	// Flags for import command
	templatesImportCmd.Flags().StringP("harness", "H", "", "Force harness type (claude, gemini)")
	templatesImportCmd.Flags().String("name", "", "Override template name")
	templatesImportCmd.Flags().Bool("force", false, "Overwrite existing templates")
	templatesImportCmd.Flags().Bool("dry-run", false, "Preview import without writing files")
	templatesImportCmd.Flags().Bool("all", false, "Import all discovered agents")

	// Flags for sync command (--global is inherited from root)
	registerTemplateSyncFlags(templatesSyncCmd, "Sync")

	// Flags for push command (same as sync, since push is an alias)
	registerTemplateSyncFlags(templatesPushCmd, "Push")

	// Flags for pull command
	templatesPullCmd.Flags().String("to", "", "Destination path for downloaded template")

	// Also add a 'template' alias (singular) for convenience
	templateCmd := &cobra.Command{
		Use:   "template",
		Short: "Manage agent templates (alias for 'templates')",
		Long:  `List and inspect templates used to provision new agents.`,
	}
	rootCmd.AddCommand(templateCmd)
	listAlias := &cobra.Command{
		Use:   "list",
		Short: "List available templates",
		RunE:  runTemplateList,
	}
	registerTemplateListFlags(listAlias)
	templateCmd.AddCommand(listAlias)
	showAlias := &cobra.Command{
		Use:   "show <name>",
		Short: "Show template configuration",
		Args:  cobra.ExactArgs(1),
		RunE:  runTemplateShow,
	}
	showAlias.Flags().Bool("local", false, "Only search local filesystem")
	showAlias.Flags().Bool("hub-only", false, "Only search Hub")
	templateCmd.AddCommand(showAlias)

	deleteAlias := &cobra.Command{
		Use:     "delete <name>",
		Aliases: []string{"rm"},
		Short:   "Delete a template",
		Args:    cobra.ExactArgs(1),
		RunE:    runTemplateDelete,
	}
	registerTemplateDeleteFlags(deleteAlias)
	templateCmd.AddCommand(deleteAlias)

	cloneAlias := &cobra.Command{
		Use:   "clone <src-name> <dest-name>",
		Short: "Clone an existing template",
		Args:  cobra.ExactArgs(2),
		RunE:  runTemplateClone,
	}
	cloneAlias.Flags().Bool("local", false, "Only search local filesystem for source")
	cloneAlias.Flags().Bool("hub-only", false, "Only search Hub for source")
	templateCmd.AddCommand(cloneAlias)

	// Add sync, push, pull, status to singular alias (--global is inherited from root)
	syncAlias := &cobra.Command{
		Use:   "sync [template]",
		Short: "Create or update a template in the Hub (Hub only)",
		Args:  templateSyncArgs,
		RunE:  runTemplateSync,
	}
	registerTemplateSyncFlags(syncAlias, "Sync")
	templateCmd.AddCommand(syncAlias)

	pushAlias := &cobra.Command{
		Use:   "push [template]",
		Short: "Upload local template to Hub (alias for sync)",
		Args:  templateSyncArgs,
		RunE:  runTemplateSync,
	}
	registerTemplateSyncFlags(pushAlias, "Push")
	templateCmd.AddCommand(pushAlias)

	statusAlias := &cobra.Command{
		Use:   "status",
		Short: "Show template sync status between local and Hub",
		RunE:  runTemplateStatus,
	}
	templateCmd.AddCommand(statusAlias)

	pullAlias := &cobra.Command{
		Use:   "pull <name>",
		Short: "Download a template from Hub to local cache (Hub only)",
		Args:  cobra.ExactArgs(1),
		RunE:  runTemplatePull,
	}
	pullAlias.Flags().String("to", "", "Destination path for downloaded template")
	templateCmd.AddCommand(pullAlias)

	importAlias := &cobra.Command{
		Use:   "import <source>",
		Short: "Import agent definitions as scion templates",
		Args:  cobra.ExactArgs(1),
		RunE:  runTemplateImport,
	}
	importAlias.Flags().StringP("harness", "H", "", "Force harness type (claude, gemini)")
	importAlias.Flags().String("name", "", "Override template name")
	importAlias.Flags().Bool("force", false, "Overwrite existing templates")
	importAlias.Flags().Bool("dry-run", false, "Preview import without writing files")
	importAlias.Flags().Bool("all", false, "Import all discovered agents")
	templateCmd.AddCommand(importAlias)

	updateAlias := &cobra.Command{
		Use:   "update [name]",
		Short: "Refresh a Hub template from its source URL",
		Args:  cobra.MaximumNArgs(1),
		RunE:  runTemplatesUpdate,
	}
	registerTemplatesUpdateFlags(updateAlias)
	templateCmd.AddCommand(updateAlias)

	importURLAlias := &cobra.Command{
		Use:   "import-url <github-url>",
		Short: "Import templates from a GitHub URL through the Hub",
		Args:  cobra.ExactArgs(1),
		RunE:  runTemplatesImportURL,
	}
	registerTemplatesImportURLFlags(importURLAlias)
	templateCmd.AddCommand(importURLAlias)
}
