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
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// TemplateLocation represents where a template was found.
type TemplateLocation string

const (
	LocationLocalProject TemplateLocation = "local-project"
	LocationLocalGlobal  TemplateLocation = "local-global"
	LocationHubProject   TemplateLocation = "hub-project"
	LocationHubGlobal    TemplateLocation = "hub-global"
	LocationHubUser      TemplateLocation = "hub-user"
)

// TemplateMatch represents a template found during resolution.
type TemplateMatch struct {
	Name        string
	Location    TemplateLocation
	LocalPath   string              // For local templates
	HubTemplate *hubclient.Template // For hub templates
}

// DisplayLocation returns a human-readable location string.
func (m *TemplateMatch) DisplayLocation() string {
	switch m.Location {
	case LocationLocalProject:
		return fmt.Sprintf("Local Project    (%s)", m.LocalPath)
	case LocationLocalGlobal:
		return fmt.Sprintf("Local Global   (%s)", m.LocalPath)
	case LocationHubProject:
		return fmt.Sprintf("Hub Project      (scope=project, ID: %s)", m.HubTemplate.ID)
	case LocationHubGlobal:
		return fmt.Sprintf("Hub Global     (scope=global, ID: %s)", m.HubTemplate.ID)
	case LocationHubUser:
		return fmt.Sprintf("Hub User       (scope=user, ID: %s)", m.HubTemplate.ID)
	default:
		return string(m.Location)
	}
}

// IsLocal returns true if this is a local template.
func (m *TemplateMatch) IsLocal() bool {
	return m.Location == LocationLocalProject || m.Location == LocationLocalGlobal
}

// IsHub returns true if this is a hub template.
func (m *TemplateMatch) IsHub() bool {
	return m.Location == LocationHubProject || m.Location == LocationHubGlobal || m.Location == LocationHubUser
}

// Scope returns the scope ("project", "global", or "user") of the template match.
func (m *TemplateMatch) Scope() string {
	switch m.Location {
	case LocationLocalProject, LocationHubProject:
		return "project"
	case LocationLocalGlobal, LocationHubGlobal:
		return "global"
	case LocationHubUser:
		return "user"
	default:
		if m.HubTemplate != nil && m.HubTemplate.Scope != "" {
			return m.HubTemplate.Scope
		}
		return string(m.Location)
	}
}

func distinctTemplateMatchScopes(matches []TemplateMatch) []string {
	var scopes []string
	seen := make(map[string]bool, len(matches))
	for i := range matches {
		s := matches[i].Scope()
		if !seen[s] {
			seen[s] = true
			scopes = append(scopes, s)
		}
	}
	return scopes
}

// ResolveOpts controls how template resolution behaves.
type ResolveOpts struct {
	LocalOnly   bool // --local flag: only search local filesystem
	HubOnly     bool // --hub flag: only search Hub
	ProjectOnly bool // --scope project: only search project scope
	GlobalOnly  bool // --global or --scope global: only search global scope
	UserOnly    bool // --scope user: only search user scope (Hub only)
	AutoConfirm bool // -y flag: use first match or error if multiple
}

// FindTemplateAllLocations searches all 5 locations (local project/global and
// Hub project/global/user) for a template by name.
// Returns all matches found. The caller should use PromptTemplateChoice if
// multiple matches are found.
func FindTemplateAllLocations(ctx context.Context, name string, hubCtx *HubContext, opts *ResolveOpts) ([]TemplateMatch, error) {
	if opts == nil {
		opts = &ResolveOpts{}
	}

	var matches []TemplateMatch

	// Search local templates unless HubOnly or UserOnly is set (local
	// filesystem has no user scope).
	if !opts.HubOnly && !opts.UserOnly {
		localMatches, err := findLocalTemplates(name, opts)
		if err != nil {
			return nil, err
		}
		matches = append(matches, localMatches...)
	}

	// Search hub templates unless LocalOnly is set or no hubCtx
	if !opts.LocalOnly && hubCtx != nil {
		hubMatches, err := findHubTemplates(ctx, name, hubCtx, opts)
		if err != nil {
			// Don't fail on hub errors if we have local matches
			if len(matches) == 0 {
				return nil, err
			}
			// Log warning but continue with local matches
			fmt.Fprintf(os.Stderr, "Warning: failed to search Hub: %v\n", err)
		}
		matches = append(matches, hubMatches...)
	}

	return matches, nil
}

// findLocalTemplates searches local filesystem for templates.
func findLocalTemplates(name string, opts *ResolveOpts) ([]TemplateMatch, error) {
	var matches []TemplateMatch

	// Get templates directory paths
	globalDir, globalErr := config.GetGlobalTemplatesDir()
	_, projectErr := config.GetProjectTemplatesDir()

	// Search project (project) templates unless GlobalOnly is set
	if !opts.GlobalOnly && projectErr == nil {
		tpl := config.FindTemplateInScope(name, "project")
		if tpl != nil {
			matches = append(matches, TemplateMatch{
				Name:      tpl.Name,
				Location:  LocationLocalProject,
				LocalPath: tpl.Path,
			})
		}
	}

	// Search global templates unless ProjectOnly is set
	if !opts.ProjectOnly && globalErr == nil {
		tpl := config.FindTemplateInScope(name, "global")
		if tpl != nil {
			// Avoid duplicates if project and global point to same template
			// (this shouldn't happen, but be safe)
			isDuplicate := false
			for _, m := range matches {
				if m.LocalPath == globalDir+"/"+name {
					isDuplicate = true
					break
				}
			}
			if !isDuplicate {
				matches = append(matches, TemplateMatch{
					Name:      tpl.Name,
					Location:  LocationLocalGlobal,
					LocalPath: tpl.Path,
				})
			}
		}
	}

	return matches, nil
}

// findHubTemplates searches Hub for templates.
func findHubTemplates(ctx context.Context, name string, hubCtx *HubContext, opts *ResolveOpts) ([]TemplateMatch, error) {
	var matches []TemplateMatch

	listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Get project ID for project-scoped lookups. A global-only or user-only
	// search reads no project, so it does not look one up (ptone/scion#1713,
	// ptone/scion#8643).
	var projectID string
	if !opts.GlobalOnly && !opts.UserOnly {
		projectID, _ = GetProjectID(hubCtx)
	}

	// Search project scope unless GlobalOnly or UserOnly is set
	if !opts.GlobalOnly && !opts.UserOnly && projectID != "" {
		resp, err := hubCtx.Client.Templates().List(listCtx, &hubclient.ListTemplatesOptions{
			Name:      name,
			Scope:     "project",
			ProjectID: projectID,
			Status:    "active",
		})
		if err != nil {
			return nil, fmt.Errorf("failed to search Hub project templates: %w", err)
		}

		for i := range resp.Templates {
			t := &resp.Templates[i]
			if (t.Name == name || t.Slug == name) &&
				(t.Scope == "" || t.Scope == "project") &&
				(t.ScopeID == "" && t.ProjectID == "" || inCurrentProject(t, projectID)) {
				matches = append(matches, TemplateMatch{
					Name:        t.Name,
					Location:    LocationHubProject,
					HubTemplate: t,
				})
			}
		}
	}

	// Search global scope unless ProjectOnly or UserOnly is set
	if !opts.ProjectOnly && !opts.UserOnly {
		resp, err := hubCtx.Client.Templates().List(listCtx, &hubclient.ListTemplatesOptions{
			Name:   name,
			Scope:  "global",
			Status: "active",
		})
		if err != nil {
			return nil, fmt.Errorf("failed to search Hub global templates: %w", err)
		}

		for i := range resp.Templates {
			t := &resp.Templates[i]
			if (t.Name == name || t.Slug == name) && (t.Scope == "" || t.Scope == "global") {
				matches = append(matches, TemplateMatch{
					Name:        t.Name,
					Location:    LocationHubGlobal,
					HubTemplate: t,
				})
			}
		}
	}

	// Search user scope unless ProjectOnly or GlobalOnly is set
	if !opts.ProjectOnly && !opts.GlobalOnly {
		resp, err := hubCtx.Client.Templates().List(listCtx, &hubclient.ListTemplatesOptions{
			Name:   name,
			Scope:  "user",
			Status: "active",
		})
		if err != nil {
			// When user scope was explicitly requested (e.g. delete --scope user),
			// surface all errors including 401/403 (such as agent callers). For
			// unscoped lookups (show/pull/clone), ignore 401/403 on user scope so
			// callers without a user identity can still resolve project/global
			// templates.
			if opts.UserOnly || (!apiclient.IsUnauthorizedError(err) && !apiclient.IsForbiddenError(err)) {
				return nil, fmt.Errorf("failed to search Hub user templates: %w", err)
			}
		} else {
			for i := range resp.Templates {
				t := &resp.Templates[i]
				if (t.Name == name || t.Slug == name) && (t.Scope == "" || t.Scope == "user") {
					matches = append(matches, TemplateMatch{
						Name:        t.Name,
						Location:    LocationHubUser,
						HubTemplate: t,
					})
				}
			}
		}
	}

	return matches, nil
}

// PromptTemplateChoice presents an interactive selection when multiple matches are found.
// Returns the selected match, or an error if cancelled.
func PromptTemplateChoice(matches []TemplateMatch, action string) (*TemplateMatch, error) {
	if len(matches) == 0 {
		return nil, fmt.Errorf("no templates to choose from")
	}

	if len(matches) == 1 {
		return &matches[0], nil
	}

	// Check if we're in an interactive terminal
	if !util.IsTerminal() {
		return nil, fmt.Errorf("multiple templates found but running non-interactively; use --local, --hub-only, --project, or --global flags to specify")
	}

	fmt.Fprintf(os.Stderr, "\nTemplate '%s' found in multiple locations:\n", matches[0].Name)
	for i, m := range matches {
		fmt.Fprintf(os.Stderr, "  [%d] %s\n", i+1, m.DisplayLocation())
	}
	fmt.Fprintln(os.Stderr)

	reader := bufio.NewReader(os.Stdin)
	for {
		fmt.Fprintf(os.Stderr, "Select a template to %s (or 'c' to cancel): ", action)
		input, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("failed to read input: %w", err)
		}

		input = strings.TrimSpace(strings.ToLower(input))
		if input == "c" || input == "cancel" {
			return nil, fmt.Errorf("operation cancelled")
		}

		choice, err := strconv.Atoi(input)
		if err != nil || choice < 1 || choice > len(matches) {
			fmt.Fprintf(os.Stderr, "Invalid choice. Please enter 1-%d.\n", len(matches))
			continue
		}

		return &matches[choice-1], nil
	}
}

// PromptTemplateChoiceWithAll is like PromptTemplateChoice but also offers an "all" option.
// Returns the selected matches (could be one or all), or an error if cancelled.
func PromptTemplateChoiceWithAll(matches []TemplateMatch, action string) ([]TemplateMatch, error) {
	if len(matches) == 0 {
		return nil, fmt.Errorf("no templates to choose from")
	}

	if len(matches) == 1 {
		return matches, nil
	}

	// Check if we're in an interactive terminal
	if !util.IsTerminal() {
		return nil, fmt.Errorf("multiple templates found but running non-interactively; use --local, --hub-only, --scope, or --global flags to specify")
	}

	fmt.Fprintf(os.Stderr, "\nTemplate '%s' found in multiple locations:\n", matches[0].Name)
	for i, m := range matches {
		fmt.Fprintf(os.Stderr, "  [%d] %s\n", i+1, m.DisplayLocation())
	}
	fmt.Fprintf(os.Stderr, "  [a] All of the above\n")
	fmt.Fprintln(os.Stderr)

	reader := bufio.NewReader(os.Stdin)
	for {
		fmt.Fprintf(os.Stderr, "Select template(s) to %s (or 'c' to cancel): ", action)
		input, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("failed to read input: %w", err)
		}

		input = strings.TrimSpace(strings.ToLower(input))
		if input == "c" || input == "cancel" {
			return nil, fmt.Errorf("operation cancelled")
		}

		if input == "a" || input == "all" {
			return matches, nil
		}

		choice, err := strconv.Atoi(input)
		if err != nil || choice < 1 || choice > len(matches) {
			fmt.Fprintf(os.Stderr, "Invalid choice. Please enter 1-%d or 'a' for all.\n", len(matches))
			continue
		}

		return []TemplateMatch{matches[choice-1]}, nil
	}
}

// ResolveTemplate combines search + prompt, returning a single match.
// If multiple matches are found, prompts the user to choose (unless AutoConfirm is set).
func ResolveTemplate(ctx context.Context, name string, hubCtx *HubContext, opts *ResolveOpts, action string) (*TemplateMatch, error) {
	if opts == nil {
		opts = &ResolveOpts{}
	}

	matches, err := FindTemplateAllLocations(ctx, name, hubCtx, opts)
	if err != nil {
		return nil, err
	}

	if len(matches) == 0 {
		return nil, fmt.Errorf("template '%s' not found", name)
	}

	if len(matches) == 1 {
		return &matches[0], nil
	}

	// Multiple matches found
	if opts.AutoConfirm {
		// In auto-confirm mode with multiple matches, we need a deterministic choice.
		// Use priority: local-project > local-global > hub-project > hub-user > hub-global
		// This matches the existing FindTemplate behavior.
		for _, loc := range []TemplateLocation{LocationLocalProject, LocationLocalGlobal, LocationHubProject, LocationHubUser, LocationHubGlobal} {
			for i := range matches {
				if matches[i].Location == loc {
					return &matches[i], nil
				}
			}
		}
		// Fallback to first match
		return &matches[0], nil
	}

	return PromptTemplateChoice(matches, action)
}

// ResolveTemplateForDelete combines search + prompt for delete operations.
// Returns all matches the user wants to delete.
func ResolveTemplateForDelete(ctx context.Context, name string, hubCtx *HubContext, opts *ResolveOpts) ([]TemplateMatch, error) {
	if opts == nil {
		opts = &ResolveOpts{}
	}

	matches, err := FindTemplateAllLocations(ctx, name, hubCtx, opts)
	if err != nil {
		return nil, err
	}

	if len(matches) == 0 {
		if opts.ProjectOnly {
			return nil, fmt.Errorf("template '%s' not found in project scope (use --scope global, --global, or --scope user for other scopes)", name)
		}
		if opts.GlobalOnly {
			return nil, fmt.Errorf("template '%s' not found in global scope", name)
		}
		if opts.UserOnly {
			return nil, fmt.Errorf("template '%s' not found in user scope", name)
		}
		return nil, fmt.Errorf("template '%s' not found", name)
	}

	if len(matches) == 1 {
		return matches, nil
	}

	// Multiple matches found
	if opts.AutoConfirm {
		// Refuse to auto-delete across multiple scopes (ptone/scion#8318);
		// matches within a single scope (e.g. local and Hub copies of a
		// global or project template) remain unambiguous in scope.
		scopes := distinctTemplateMatchScopes(matches)
		if len(scopes) > 1 {
			return nil, fmt.Errorf("template %q exists in several scopes (%s), use --scope to choose one",
				name, strings.Join(scopes, ", "))
		}
		return matches, nil
	}

	return PromptTemplateChoiceWithAll(matches, "delete")
}
