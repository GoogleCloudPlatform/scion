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
	"net/url"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
	"github.com/spf13/cobra"
)

var templatesUpdateCmd = &cobra.Command{
	Use:   "update [name]",
	Short: "Refresh a Hub template from its source URL",
	Long: `Refreshes a Hub template from its stored source URL, replacing its files with
the latest version of the source.

Only templates imported from a supported SCM repository URL (such as GitHub or
GitLab) can be refreshed. Built-in templates and templates created without a
source URL are skipped.

If --url is provided, it overrides (and updates) the stored source URL.
Use --all to refresh every template that has a refreshable source URL.
In agent mode, --scope defaults to project and --url is not allowed.

Examples:
  scion templates update my-template
  scion templates update my-template --url https://github.com/org/repo/tree/main/.scion/templates/my-template
  scion templates update --all`,
	Args: cobra.MaximumNArgs(1),
	RunE: runTemplatesUpdate,
}

func runTemplatesUpdate(cmd *cobra.Command, args []string) error {
	urlOverride, _ := cmd.Flags().GetString("url")
	all, _ := cmd.Flags().GetBool("all")
	scope, _ := cmd.Flags().GetString("scope")

	if len(args) == 0 && !all {
		return newUsageError("specify a template name or use --all")
	}
	if all && len(args) > 0 {
		return newUsageError("specify a template name or --all, not both")
	}
	if all && urlOverride != "" {
		return newUsageError("--all and --url cannot be used together")
	}
	switch scope {
	case "", "global", "project", "user":
	default:
		return newUsageError("--scope must be global, project or user")
	}

	agentMode := resolveMode() == ModeAgent
	if agentMode && strings.TrimSpace(urlOverride) != "" {
		return newUsageError("--url is not allowed in agent mode; agents can refresh a template only from its stored source URL")
	}

	// The root --global flag selects the global scope (ptone/scion#1713).
	if globalMode {
		switch scope {
		case "":
			scope = "global"
		case "global":
		default:
			return newUsageError("--global conflicts with --scope %s", scope)
		}
	}

	// In agent mode, omitted --scope defaults to project so agents do not
	// attempt global template refreshes that the Hub refuses with 401.
	if scope == "" && agentMode {
		scope = "project"
	}

	// A global-scope or user-scope refresh reads no project, so, as
	// requireHubForUpload does for --global, it neither links nor looks up
	// one: a hub token without project:read can refresh global or user
	// templates (ptone/scion#1713, ptone/scion#8643).
	hubCtx, err := requireHubWith(projectPath, scope == "global" || scope == "user")
	if err != nil {
		return err
	}
	PrintUsingHub(hubCtx.Endpoint)

	// Project templates are limited to the current project when one is
	// resolved (from --project or the working directory). Without a project
	// context, project templates from every project the caller can see are
	// considered. A global-scope or user-scope refresh considers no project
	// templates.
	var currentProject string
	if scope != "global" && scope != "user" {
		currentProject, _ = GetProjectID(hubCtx)
	}

	if all {
		// Each template gets its own deadline, so one slow source does not
		// use up the time of the templates after it.
		return updateAllTemplates(cmd.Context(), hubCtx.Client.Templates(), scope, currentProject, templateUpdateTimeout)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), templateUpdateTimeout)
	defer cancel()
	return updateSingleTemplate(ctx, hubCtx.Client.Templates(), args[0], urlOverride, scope, currentProject)
}

// templateUpdateTimeout bounds one template refresh (and, with --all, each
// template's refresh separately).
const templateUpdateTimeout = 5 * time.Minute

// templateListTimeout bounds each page of the template list.
const templateListTimeout = time.Minute

// templateSourceRefreshable reports whether a stored template source URL is
// one the Hub can refresh from: an https URL on a registered SCM web host
// (such as github.com or gitlab.com) with no username or password and not a
// raw archive URL. The Hub applies the full check.
func templateSourceRefreshable(sourceURL string) bool {
	trimmed := strings.TrimSpace(sourceURL)
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if u.Port() != "" && u.Port() != "443" {
		return false
	}
	return config.DetectRemoteType(trimmed) == config.RemoteTypeSCM
}

// displaySourceURL returns sourceURL for printing. The display never shows
// credentials embedded in a source string: http(s) and builtin:// URLs are
// shown without any username, password, query or fragment
// (urlredact.HostAndPath), and any other source, or one holding an '@' the
// shared user info rule cannot place, is shown as a fixed label.
func displaySourceURL(sourceURL string) string {
	u, ok := urlredact.HostAndPath(strings.TrimSpace(sourceURL))
	if !ok || u.Opaque != "" || u.Host == "" {
		return "(non-web source)"
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "builtin":
	default:
		return "(non-web source)"
	}
	return u.String()
}

// inCurrentProject reports whether t should be considered for the current
// project: global and user templates always are; project templates only when
// they belong to currentProject (or when no project context is resolved).
func inCurrentProject(t *hubclient.Template, currentProject string) bool {
	if t.Scope != "project" || currentProject == "" {
		return true
	}
	return t.ScopeID == currentProject || t.ProjectID == currentProject
}

func reimportNotRefreshedReason(res *hubclient.ReimportTemplateResponse) string {
	if res == nil {
		return "not refreshed (rate limited)"
	}
	if res.Reason != "" {
		return res.Reason
	}
	if len(res.KeptCommit) >= 7 {
		return fmt.Sprintf("not refreshed, keeping %s", res.KeptCommit[:7])
	}
	if res.KeptCommit != "" {
		return fmt.Sprintf("not refreshed, keeping %s", res.KeptCommit)
	}
	return "not refreshed (rate limited)"
}

func updateSingleTemplate(ctx context.Context, svc hubclient.TemplateService, name, urlOverride, scope, currentProject string) error {
	var matches []*hubclient.Template
	opts := &hubclient.ListTemplatesOptions{Name: name, Scope: scope, Status: "active"}
	for {
		resp, err := svc.List(ctx, opts)
		if err != nil {
			return fmt.Errorf("failed to search Hub: %w", err)
		}
		for i := range resp.Templates {
			t := &resp.Templates[i]
			if (t.Name == name || t.Slug == name) && inCurrentProject(t, currentProject) {
				matches = append(matches, t)
			}
		}
		if resp.Page.NextCursor == "" {
			break
		}
		opts.Page.Cursor = resp.Page.NextCursor
	}
	if len(matches) == 0 {
		return fmt.Errorf("template %q not found on Hub", name)
	}
	if len(matches) > 1 {
		scopes := make([]string, len(matches))
		sameScope := true
		for i, m := range matches {
			scopes[i] = m.Scope
			if m.Scope != matches[0].Scope {
				sameScope = false
			}
		}
		if sameScope && matches[0].Scope == "project" {
			return fmt.Errorf("template %q exists in several projects, use --project to choose one", name)
		}
		if sameScope {
			return fmt.Errorf("template %q matches several %s templates and cannot be chosen by name; refresh it from the Web UI",
				name, matches[0].Scope)
		}
		return fmt.Errorf("template %q exists in several scopes (%s), use --scope to choose one",
			name, strings.Join(scopes, ", "))
	}
	match := matches[0]

	if urlOverride == "" {
		if match.SourceURL == "" {
			return fmt.Errorf("template %q has no stored source URL, use --url to specify one", name)
		}
		if !templateSourceRefreshable(match.SourceURL) {
			return fmt.Errorf("template %q was not imported from a supported SCM repository URL and cannot be refreshed from source, use --url to specify one", name)
		}
	}

	if !isJSONOutput() {
		shown := match.SourceURL
		if urlOverride != "" {
			// Show the override the way the Hub will read it (a URL without
			// a scheme gets https://); the display still drops credentials.
			shown = config.NormalizeTemplateSourceURL(urlOverride)
		}
		fmt.Printf("Updating %q from %s...\n", name, displaySourceURL(shown))
	}

	result, err := svc.Reimport(ctx, match.ID, urlOverride)
	if err != nil {
		return fmt.Errorf("reimport failed: %w", err)
	}

	if result.NotRefreshed() {
		reason := reimportNotRefreshedReason(result)
		if isJSONOutput() {
			details := map[string]interface{}{
				"name":     name,
				"imported": result.Templates,
				"count":    result.Count,
				"status":   result.Status,
				"reason":   reason,
			}
			if result.KeptCommit != "" {
				details["keptCommit"] = result.KeptCommit
			}
			if result.RetryAfterSeconds > 0 {
				details["retryAfterSeconds"] = result.RetryAfterSeconds
			}
			return outputJSON(ActionResult{
				Status:  "warn",
				Command: "templates update",
				Message: reason,
				Details: details,
			})
		}
		fmt.Printf("Template %q: %s\n", name, reason)
		return nil
	}

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "templates update",
			Message: fmt.Sprintf("Updated %d template(s)", result.Count),
			Details: map[string]interface{}{
				"name":     name,
				"imported": result.Templates,
				"count":    result.Count,
			},
		})
	}

	fmt.Printf("Updated %d template(s): %v\n", result.Count, result.Templates)
	return nil
}

func updateAllTemplates(ctx context.Context, svc hubclient.TemplateService, scope, currentProject string, perTemplate time.Duration) error {
	var templates []hubclient.Template
	opts := &hubclient.ListTemplatesOptions{Scope: scope, Status: "active"}
	for {
		listCtx, cancel := context.WithTimeout(ctx, templateListTimeout)
		resp, err := svc.List(listCtx, opts)
		cancel()
		if err != nil {
			return fmt.Errorf("failed to list templates: %w", err)
		}
		for i := range resp.Templates {
			if inCurrentProject(&resp.Templates[i], currentProject) {
				templates = append(templates, resp.Templates[i])
			}
		}
		if resp.Page.NextCursor == "" {
			break
		}
		opts.Page.Cursor = resp.Page.NextCursor
	}

	var updated, notRefreshed, skipped, failed int
	failures := []map[string]string{}
	notRefreshedItems := []map[string]interface{}{}
	jsonOut := isJSONOutput()
	for _, t := range templates {
		if !templateSourceRefreshable(t.SourceURL) {
			skipped++
			continue
		}
		if !jsonOut {
			fmt.Printf("Updating %q (%s) from %s...\n", t.Name, t.Scope, displaySourceURL(t.SourceURL))
		}
		tctx, cancel := context.WithTimeout(ctx, perTemplate)
		res, err := svc.Reimport(tctx, t.ID, "")
		cancel()
		if err != nil {
			var apiErr *apiclient.APIError
			if errors.As(err, &apiErr) && apiErr.Code == "unsupported_source" {
				if _, prov := config.DetectRemoteSource(t.SourceURL); prov != scm.GitHub {
					if !jsonOut {
						fmt.Printf("  Skipped (%s).\n", apiErr.Message)
					}
					skipped++
					continue
				}
			}
			if !jsonOut {
				fmt.Printf("  Failed: %s\n", err)
			}
			failures = append(failures, map[string]string{
				"id": t.ID, "name": t.Name, "scope": t.Scope, "reason": err.Error(),
			})
			failed++
			continue
		}
		if res.NotRefreshed() {
			reason := reimportNotRefreshedReason(res)
			if !jsonOut {
				fmt.Printf("  %s\n", reason)
			}
			entry := map[string]interface{}{
				"id": t.ID, "name": t.Name, "scope": t.Scope, "reason": reason,
			}
			if res.KeptCommit != "" {
				entry["keptCommit"] = res.KeptCommit
			}
			if res.RetryAfterSeconds > 0 {
				entry["retryAfterSeconds"] = res.RetryAfterSeconds
			}
			notRefreshedItems = append(notRefreshedItems, entry)
			notRefreshed++
			continue
		}
		if !jsonOut {
			fmt.Printf("  Done.\n")
		}
		updated++
	}

	var msg string
	if notRefreshed > 0 {
		msg = fmt.Sprintf("Updated %d, not refreshed %d (rate limited), skipped %d (no refreshable source URL), failed %d",
			updated, notRefreshed, skipped, failed)
	} else {
		msg = fmt.Sprintf("Updated %d, skipped %d (no refreshable source URL), failed %d", updated, skipped, failed)
	}
	if jsonOut {
		status := "success"
		if failed > 0 || notRefreshed > 0 {
			status = "warn"
		}
		details := map[string]interface{}{
			"updated": updated, "skipped": skipped, "failed": failed, "failures": failures,
		}
		if notRefreshed > 0 {
			details["notRefreshed"] = notRefreshed
			details["notRefreshedItems"] = notRefreshedItems
		}
		if err := outputJSON(ActionResult{
			Status:  status,
			Command: "templates update --all",
			Message: msg,
			Details: details,
		}); err != nil {
			return err
		}
		if failed > 0 {
			return fmt.Errorf("%d template(s) failed to update", failed)
		}
		return nil
	}

	fmt.Printf("\n%s\n", msg)
	if failed > 0 {
		return fmt.Errorf("%d template(s) failed to update", failed)
	}
	return nil
}

func registerTemplatesUpdateFlags(cmd *cobra.Command) {
	cmd.Flags().String("url", "", "Override (and store) the template's source URL")
	cmd.Flags().Bool("all", false, "Update all templates that have a refreshable source URL")
	cmd.Flags().String("scope", "", "Only consider templates in this scope (global, project, user)")
}

func init() {
	templatesCmd.AddCommand(templatesUpdateCmd)
	registerTemplatesUpdateFlags(templatesUpdateCmd)
}
