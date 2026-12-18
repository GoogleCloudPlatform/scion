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
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var harnessConfigCmd = &cobra.Command{
	Use:     "harness-config",
	Aliases: []string{"hc"},
	Short:   "Manage harness configurations",
	Long:    `List and manage harness-config directories that define runtime settings for each harness type.`,
}

var harnessConfigListCmd = &cobra.Command{
	Use:   "list",
	Short: "List available harness configurations",
	RunE: func(cmd *cobra.Command, args []string) error {
		gp := localProjectDir()

		configs, err := config.ListHarnessConfigDirs(gp)
		if err != nil {
			return fmt.Errorf("failed to list harness configs: %w", err)
		}

		// Check for --hub flag
		showHub, _ := cmd.Flags().GetBool("hub")
		includeHub := showHub || config.IsHubContext()

		type hcEntry struct {
			Name    string `json:"name"`
			Harness string `json:"harness"`
			Image   string `json:"image,omitempty"`
			Path    string `json:"path,omitempty"`
			Source  string `json:"source"` // "local" or "hub"
			ID      string `json:"id,omitempty"`
			Status  string `json:"status,omitempty"`
		}

		entries := make([]hcEntry, 0, len(configs))
		for _, hc := range configs {
			entries = append(entries, hcEntry{
				Name:    hc.Name,
				Harness: hc.Config.Harness,
				Image:   hc.Config.Image,
				Path:    hc.Path,
				Source:  "local",
			})
		}

		// Include Hub results if requested or when running in hub context (agent containers)
		if includeHub {
			hubCtx, err := requireHubForUpload(projectPath)
			if err == nil {
				hubResp, err := hubCtx.Client.HarnessConfigs().List(context.Background(), &hubclient.ListHarnessConfigsOptions{
					Status: "active",
				})
				if err == nil {
					// Merge Hub results (avoid duplicates by name)
					localNames := make(map[string]bool)
					for _, e := range entries {
						localNames[e.Name] = true
					}
					for _, hc := range hubResp.HarnessConfigs {
						if !localNames[hc.Name] {
							entries = append(entries, hcEntry{
								Name:    hc.Name,
								Harness: hc.Harness,
								Source:  "hub",
								ID:      hc.ID,
								Status:  hc.Status,
							})
						}
					}
				}
			}
		}

		if len(entries) == 0 {
			fmt.Println("No harness configurations found.")
			fmt.Println("Run 'scion init --machine' to seed default harness configurations.")
			return nil
		}

		if isJSONOutput() {
			return outputJSON(entries)
		}

		if includeHub {
			fmt.Printf("%-20s %-12s %-8s %s\n", "NAME", "HARNESS", "SOURCE", "IMAGE")
			for _, e := range entries {
				image := e.Image
				if len(image) > 50 {
					image = "..." + image[len(image)-47:]
				}
				fmt.Printf("%-20s %-12s %-8s %s\n", e.Name, e.Harness, e.Source, image)
			}
		} else {
			fmt.Printf("%-20s %-12s %s\n", "NAME", "HARNESS", "IMAGE")
			for _, e := range entries {
				image := e.Image
				if len(image) > 60 {
					image = "..." + image[len(image)-57:]
				}
				fmt.Printf("%-20s %-12s %s\n", e.Name, e.Harness, image)
			}
		}
		return nil
	},
}

var harnessConfigResetCmd = &cobra.Command{
	Use:   "reset <name>",
	Short: "Reset a harness configuration to its embedded defaults",
	Long: `Restores a harness-config directory to the embedded defaults.
This overwrites config.yaml and home directory files with the built-in versions.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		// Resolve the target directory (always global since that's where harness-configs live)
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			return fmt.Errorf("failed to resolve global directory: %w", err)
		}

		targetDir := filepath.Join(globalDir, "harness-configs", name)

		// Load existing config to determine harness type
		hcDir, err := config.LoadHarnessConfigDir(targetDir)
		if err != nil {
			return fmt.Errorf("harness-config %q not found at %s: %w", name, targetDir, err)
		}

		h := harness.New(hcDir.Config.Harness)

		if _, basePath := h.GetHarnessEmbedsFS(); basePath == "" {
			// No compiled-in embeds — try seeding from the harnesses/ embed FS.
			harnessesFS := harness.HarnessesFS()
			if err := config.SeedHarnessConfigFromDir(targetDir, harnessesFS, hcDir.Config.Harness, true); err != nil {
				return fmt.Errorf("failed to reset harness-config %q from embedded directory: %w", name, err)
			}
		} else {
			if err := config.SeedHarnessConfig(targetDir, h, true); err != nil {
				return fmt.Errorf("failed to reset harness-config %q: %w", name, err)
			}
		}

		if isJSONOutput() {
			return outputJSON(ActionResult{
				Status:  "success",
				Command: "harness-config reset",
				Message: fmt.Sprintf("Harness-config %q reset to defaults.", name),
				Details: map[string]interface{}{
					"name":    name,
					"harness": hcDir.Config.Harness,
				},
			})
		}

		fmt.Printf("Harness-config %q reset to defaults.\n", name)
		return nil
	},
}

var harnessConfigUpgradeCmd = &cobra.Command{
	Use:   "upgrade [name]",
	Short: "Additively upgrade local harness-config directories",
	Long: `Adds missing embedded support files and merges missing declarative metadata into
local harness-config config.yaml files without clobbering existing user values.

For a bundled harness-config (directory name matches the harness, e.g. "claude"),
the provisioner scripts (provision.py, scion_harness.py, capture_auth.py) are
replaced with the bundled copy when they differ; each replaced script is backed
up as <file>.bak.<timestamp> first. Custom-named harness-configs keep their
scripts, and symlinked scripts are treated as user-managed and left alone.
These protections apply without --force only: "upgrade --force", "reset" and
workstation-mode server start still replace the whole config, writing through
symlinks.

By default this does not activate container-script provisioning. Use
--activate-script with a named harness-config after reviewing the staged files.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		activateScript, _ := cmd.Flags().GetBool("activate-script")
		force, _ := cmd.Flags().GetBool("force")
		if activateScript && len(args) == 0 {
			return newUsageError("--activate-script requires a harness-config name")
		}

		globalDir, err := config.GetGlobalDir()
		if err != nil {
			return fmt.Errorf("failed to resolve global directory: %w", err)
		}
		parentDir := filepath.Join(globalDir, "harness-configs")

		var names []string
		if len(args) == 1 {
			names = []string{args[0]}
		} else {
			entries, err := os.ReadDir(parentDir)
			if err != nil {
				return fmt.Errorf("failed to read harness-configs directory: %w", err)
			}
			for _, entry := range entries {
				if entry.IsDir() {
					names = append(names, entry.Name())
				}
			}
			sort.Strings(names)
		}

		plans := make([]*config.HarnessConfigUpgradePlan, 0, len(names))
		var skipped []string
		for _, name := range names {
			targetDir := filepath.Join(parentDir, name)
			hcDir, err := config.LoadHarnessConfigDir(targetDir)
			if err != nil {
				return fmt.Errorf("failed to load harness-config %q: %w", name, err)
			}
			h := harness.New(hcDir.Config.Harness)
			plan, err := config.UpgradeHarnessConfig(targetDir, h, config.HarnessConfigUpgradeOptions{
				DryRun:         dryRun,
				ActivateScript: activateScript,
				Force:          force,
				HarnessesFS:    harness.HarnessesFS(),
			})
			if err != nil {
				// With no name given, a custom harness type with no
				// bundled source is skipped rather than aborting the loop.
				if len(args) == 0 && errors.Is(err, config.ErrHarnessConfigNotBundled) {
					skipped = append(skipped, name)
					continue
				}
				return fmt.Errorf("harness-config %q: %w", name, err)
			}
			plans = append(plans, plan)
		}

		if isJSONOutput() {
			return outputJSON(plans)
		}

		if len(plans) == 0 && len(skipped) == 0 {
			fmt.Println("No harness configurations found.")
			return nil
		}
		for _, plan := range plans {
			fmt.Println(config.SummarizeHarnessConfigUpgradePlan(plan))
			if len(plan.Backups) > 0 {
				for _, backup := range plan.Backups {
					fmt.Printf("  backup: %s\n", backup)
				}
			}
		}
		for _, name := range skipped {
			fmt.Printf("%s: skipped (not bundled)\n", name)
		}
		return nil
	},
}

// resolveHarnessConfigTargetScope validates an explicit --scope flag value
// against the harness-config sync scope vocabulary ("global", "project"),
// enforces that root --global does not conflict with a non-global --scope, and
// falls back to templateScopeFromGlobalFlag() when --scope is empty.
func resolveHarnessConfigTargetScope(rawScope string) (string, error) {
	switch rawScope {
	case "", "project", "global":
	default:
		return "", newUsageError("--scope must be global or project")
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

// harnessConfigSyncArgs validates arguments and --scope/--global conflicts for
// 'harness-config sync' and 'harness-config push' before root's
// PersistentPreRunE runs.
func harnessConfigSyncArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(1)(cmd, args); err != nil {
		return err
	}
	rawScope, _ := cmd.Flags().GetString("scope")
	_, err := resolveHarnessConfigTargetScope(rawScope)
	return err
}

// harnessConfigSyncPathSource reports whether arg names a harness-config
// directory by path rather than by bare name: "." or "..", an absolute path,
// or one containing a path separator such as ./name. For a path it loads and
// validates the directory with config.LoadHarnessConfigDir.
func harnessConfigSyncPathSource(arg string) (hcDir *config.HarnessConfigDir, isPath bool, err error) {
	if !isSyncPathArg(arg) {
		return nil, false, nil
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return nil, true, fmt.Errorf("cannot resolve harness-config path %q: %w", arg, err)
	}
	hcDir, err = config.LoadHarnessConfigDir(abs)
	if err != nil {
		return nil, true, err
	}
	return hcDir, true, nil
}

// checkDerivedHarnessConfigName refuses a Hub name derived from a
// harness-config directory that cannot serve as a harness-config name
// (empty or no usable characters).
func checkDerivedHarnessConfigName(hcDir *config.HarnessConfigDir) error {
	if hcDir.Name == "" || api.Slugify(hcDir.Name) == "" {
		return newUsageError("cannot derive a harness-config name from directory %s; set one with --name", hcDir.Path)
	}
	return nil
}

var harnessConfigSyncCmd = &cobra.Command{
	Use:   "sync <name-or-path>",
	Short: "Sync a local harness-config to the Hub",
	Long: `Uploads a local harness-config directory to the Hub for use by remote Runtime Brokers.

By default the config is synced to the current project's scope on the Hub.
Use --scope global to publish a local config (including a project-local one) to
the global scope (requires hub admin rights). Root --global both reads from the
global directory (~/.scion/harness-configs) and targets the global Hub scope;
--global conflicts with --scope project.
An existing config with the same name in the target scope is updated to mirror
the local directory: files deleted locally are removed from the Hub.

The harness-config may also be given as a directory path: . or .., an absolute
path, or one containing a path separator (such as ./name). The directory is
validated and synced as is, and the Hub name defaults to config.yaml's name
field or the directory's base name (--name overrides it). An argument containing
a separator is therefore read relative to the current directory, not looked up
in the harness-configs directories.

Examples:
  # Sync a local harness-config by name (project scope by default)
  scion harness-config sync my-claude

  # Sync a harness-config directory by path
  scion harness-config sync ./harness-configs/my-claude

  # Sync the harness-config in the current directory
  scion harness-config sync .

  # Sync with a different name on the Hub
  scion harness-config sync ./harness-configs/my-claude --name team-claude`,
	Args: harnessConfigSyncArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		rawScope, _ := cmd.Flags().GetString("scope")
		destScope, err := resolveHarnessConfigTargetScope(rawScope)
		if err != nil {
			return err
		}

		hubName, _ := cmd.Flags().GetString("name")

		// A directory path argument is resolved and validated before contacting
		// the Hub, so a bad path, invalid config.yaml, or unusable derived name
		// fails fast.
		hcDir, isPath, err := harnessConfigSyncPathSource(args[0])
		if err != nil {
			return err
		}
		if isPath {
			if hubName == "" {
				if err := checkDerivedHarnessConfigName(hcDir); err != nil {
					return err
				}
				hubName = hcDir.Name
			}
		} else {
			name := args[0]
			gp := localProjectDir()

			// Find the local harness-config
			hcDir, err = config.FindHarnessConfigDir(name, gp)
			if err != nil {
				return fmt.Errorf("harness-config %q not found: %w", name, err)
			}
			if hubName == "" {
				hubName = name
			}
		}

		hubCtx, err := requireHubWith(projectPath, destScope != "project")
		if err != nil {
			return err
		}
		PrintUsingHub(hubCtx.Endpoint)

		return syncLocalHarnessConfigToHubScope(hubCtx, hubName, hcDir.Path, hcDir.Config.Harness, destScope)
	},
}

var harnessConfigPushCmd = &cobra.Command{
	Use:   "push <name-or-path>",
	Short: "Push a local harness-config to the Hub (alias for sync)",
	Long: `Push a local harness-config to the Hub. This is an alias for 'sync'.

The harness-config may also be given as a directory path; see 'scion harness-config sync --help'.`,
	Args: harnessConfigSyncArgs,
	RunE: harnessConfigSyncCmd.RunE,
}

var harnessConfigPullCmd = &cobra.Command{
	Use:   "pull <name>",
	Short: "Download a harness-config from the Hub",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		hubCtx, err := requireHubForUpload(projectPath)
		if err != nil {
			return err
		}
		PrintUsingHub(hubCtx.Endpoint)

		// Find the harness-config on the Hub
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		resp, err := hubCtx.Client.HarnessConfigs().List(ctx, &hubclient.ListHarnessConfigsOptions{
			Name:   name,
			Status: "active",
		})
		if err != nil {
			return fmt.Errorf("failed to search Hub: %w", err)
		}

		var match *hubclient.HarnessConfig
		for i := range resp.HarnessConfigs {
			if resp.HarnessConfigs[i].Name == name || resp.HarnessConfigs[i].Slug == name {
				match = &resp.HarnessConfigs[i]
				break
			}
		}

		if match == nil {
			return fmt.Errorf("harness-config %q not found on Hub", name)
		}

		toPath, _ := cmd.Flags().GetString("to")
		return pullHarnessConfigFromHub(hubCtx, match, toPath)
	},
}

var harnessConfigShowCmd = &cobra.Command{
	Use:   "show <name>",
	Short: "Show details of a harness configuration",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		gp := localProjectDir()

		// Try local first
		hcDir, localErr := config.FindHarnessConfigDir(name, gp)
		if localErr == nil {
			caps := hcDir.Config.DeclaredCapabilities()
			if isJSONOutput() {
				out := map[string]interface{}{
					"source":  "local",
					"name":    hcDir.Name,
					"harness": hcDir.Config.Harness,
					"image":   hcDir.Config.Image,
					"path":    hcDir.Path,
				}
				if caps != nil {
					out["capabilities"] = caps
				}
				return outputJSON(out)
			}
			fmt.Printf("Name:    %s\n", hcDir.Name)
			fmt.Printf("Source:  local\n")
			fmt.Printf("Harness: %s\n", hcDir.Config.Harness)
			fmt.Printf("Image:   %s\n", hcDir.Config.Image)
			fmt.Printf("Path:    %s\n", hcDir.Path)
			printHarnessConfigCapabilities(os.Stdout, caps)
			return nil
		}

		// Try Hub
		hubCtx, err := requireHubForUpload(projectPath)
		if err != nil {
			return fmt.Errorf("harness-config %q not found locally and Hub unavailable: %w", name, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		resp, err := hubCtx.Client.HarnessConfigs().List(ctx, &hubclient.ListHarnessConfigsOptions{
			Name:   name,
			Status: "active",
		})
		if err == nil {
			for _, hc := range resp.HarnessConfigs {
				if hc.Name == name || hc.Slug == name {
					if full, getErr := hubCtx.Client.HarnessConfigs().Get(ctx, hc.ID); getErr == nil && full != nil {
						hc = *full
					}
					if isJSONOutput() {
						return outputJSON(hc)
					}
					fmt.Printf("Name:         %s\n", hc.Name)
					fmt.Printf("Source:       hub\n")
					fmt.Printf("ID:           %s\n", hc.ID)
					fmt.Printf("Harness:      %s\n", hc.Harness)
					fmt.Printf("Status:       %s\n", hc.Status)
					fmt.Printf("Content Hash: %s\n", truncateHash(hc.ContentHash))
					fmt.Printf("Scope:        %s\n", hc.Scope)
					fmt.Printf("Files:        %d\n", len(hc.Files))
					if hc.SourceURL != "" {
						fmt.Printf("Source URL:   %s\n", hc.SourceURL)
					}
					if hc.Config != nil {
						printHarnessConfigCapabilities(os.Stdout, hc.Config.Capabilities)
					}
					return nil
				}
			}
		}

		return fmt.Errorf("harness-config %q not found", name)
	},
}

func printHarnessConfigCapabilities(w io.Writer, caps *api.HarnessAdvancedCapabilities) {
	if caps == nil {
		return
	}
	type namedCap struct {
		key   string
		field api.CapabilityField
	}
	all := []namedCap{
		{"limits.max_turns", caps.Limits.MaxTurns},
		{"limits.max_model_calls", caps.Limits.MaxModelCalls},
		{"limits.max_duration", caps.Limits.MaxDuration},
		{"telemetry.enabled", caps.Telemetry.EnabledConfig},
		{"telemetry.native_emitter", caps.Telemetry.NativeEmitter},
		{"prompts.system_prompt", caps.Prompts.SystemPrompt},
		{"prompts.agent_instructions", caps.Prompts.AgentInstructions},
		{"auth.api_key", caps.Auth.APIKey},
		{"auth.auth_file", caps.Auth.AuthFile},
		{"auth.oauth_token", caps.Auth.OAuthToken},
		{"auth.vertex_ai", caps.Auth.VertexAI},
		{"auth.bedrock", caps.Auth.Bedrock},
		{"mcp.stdio", caps.MCP.Stdio},
		{"mcp.sse", caps.MCP.SSE},
		{"mcp.streamable_http", caps.MCP.StreamableHTTP},
		{"mcp.project_scope", caps.MCP.ProjectScope},
		{"resume", caps.Resume},
		{"agent_plugins", caps.AgentPlugins},
	}
	var declared []namedCap
	for _, item := range all {
		if item.field.Support != "" {
			declared = append(declared, item)
		}
	}
	if len(declared) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w, "Capabilities:")
	for _, item := range declared {
		val := string(item.field.Support)
		if item.field.Reason != "" {
			val += " (" + item.field.Reason + ")"
		}
		_, _ = fmt.Fprintf(w, "  %-27s %s\n", item.key+":", val)
	}
}

var harnessConfigDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a harness-config from the Hub",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		hubCtx, err := requireHubForUpload(projectPath)
		if err != nil {
			return err
		}
		PrintUsingHub(hubCtx.Endpoint)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// Find the harness-config on Hub
		resp, err := hubCtx.Client.HarnessConfigs().List(ctx, &hubclient.ListHarnessConfigsOptions{
			Name:   name,
			Status: "active",
		})
		if err != nil {
			return fmt.Errorf("failed to search Hub: %w", err)
		}

		var match *hubclient.HarnessConfig
		for i := range resp.HarnessConfigs {
			if resp.HarnessConfigs[i].Name == name || resp.HarnessConfigs[i].Slug == name {
				match = &resp.HarnessConfigs[i]
				break
			}
		}

		if match == nil {
			return fmt.Errorf("harness-config %q not found on Hub", name)
		}

		if err := hubCtx.Client.HarnessConfigs().Delete(ctx, match.ID); err != nil {
			return fmt.Errorf("failed to delete harness-config: %w", err)
		}

		if isJSONOutput() {
			return outputJSON(ActionResult{
				Status:  "success",
				Command: "harness-config delete",
				Message: fmt.Sprintf("Harness-config '%s' deleted from Hub.", name),
				Details: map[string]interface{}{
					"id":   match.ID,
					"name": name,
				},
			})
		}

		fmt.Printf("Harness-config '%s' deleted from Hub.\n", name)
		return nil
	},
}

// syncLocalHarnessConfigToHubScope implements 'harness-config sync/push' for an
// explicit target Hub scope ("project" or "global", defaulting via --global
// when empty) and creates or updates the named config there.
func syncLocalHarnessConfigToHubScope(hubCtx *HubContext, name, localPath, harnessType, targetScope string) error {
	scope, scopeID, err := harnessConfigHubScopeFor(hubCtx, targetScope)
	if err != nil {
		return fmt.Errorf("failed to resolve project for Hub harness-config (use --scope global or --global for the global scope): %w", err)
	}
	return syncHarnessConfigToHub(hubCtx, name, localPath, scope, scopeID, harnessType, "")
}

// harnessConfigHubScope picks the Hub scope for harness-config install, the
// same way templates do: the current project by default, or global with
// --global. For project scope it resolves the project ID.
func harnessConfigHubScope(hubCtx *HubContext) (scope, scopeID string, err error) {
	scope, scopeID, err = harnessConfigHubScopeFor(hubCtx, templateScopeFromGlobalFlag())
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve project for Hub harness-config (use --global for the global scope): %w", err)
	}
	return scope, scopeID, nil
}

// harnessConfigHubScopeFor resolves the (scope, scopeID) pair for targetScope
// ("global" or "project"; empty falls back to templateScopeFromGlobalFlag()).
func harnessConfigHubScopeFor(hubCtx *HubContext, targetScope string) (scope, scopeID string, err error) {
	if targetScope == "" {
		targetScope = templateScopeFromGlobalFlag()
	}
	if targetScope == "global" {
		return "global", "", nil
	}
	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return "", "", err
	}
	return targetScope, projectID, nil
}

// harnessConfigScopeLabel renders a Hub scope for user-facing output, e.g.
// "global" or "project (<id>)".
func harnessConfigScopeLabel(scope, scopeID string) string {
	if scope == "" {
		scope = "global"
	}
	if scopeID != "" {
		return fmt.Sprintf("%s (%s)", scope, scopeID)
	}
	return scope
}

// findHubHarnessConfig returns the active harness config named name in
// exactly the given scope, or nil if there is none. It is the single
// existence lookup shared by syncHarnessConfigToHub (create vs update) and
// installToHub (--force guard), so "exists" always means "sync would update
// it".
func findHubHarnessConfig(ctx context.Context, hubCtx *HubContext, name, scope, scopeID string) (*hubclient.HarnessConfig, error) {
	resp, err := hubCtx.Client.HarnessConfigs().List(ctx, &hubclient.ListHarnessConfigsOptions{
		Name:    name,
		Scope:   scope,
		ScopeID: scopeID,
		Status:  "active",
	})
	if err != nil {
		return nil, err
	}
	for i := range resp.HarnessConfigs {
		if resp.HarnessConfigs[i].Name == name {
			return &resp.HarnessConfigs[i], nil
		}
	}
	return nil, nil
}

// syncHarnessConfigToHub creates or updates a harness config in the Hub.
// sourceURL, when non-empty, is recorded as the config's source URL
// (metadata) at finalize; when empty, the stored source URL is left as is.
func syncHarnessConfigToHub(hubCtx *HubContext, name, localPath, scope, scopeID, harnessType, sourceURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if scope == "" {
		scope = "global"
	}

	// Collect local files
	fmt.Printf("Scanning harness-config files in %s...\n", localPath)
	// Backups and atomic-write temp files are local-only and never uploaded.
	files, err := hubclient.CollectFiles(localPath, config.HarnessConfigTransientPatterns)
	if err != nil {
		return fmt.Errorf("failed to scan harness-config files: %w", err)
	}
	fmt.Printf("Found %d files\n", len(files))
	// Sync mirrors the local directory, so an empty one would mean deleting
	// every file from the Hub record, which the Hub rejects. Refuse up front.
	if len(files) == 0 {
		return fmt.Errorf("no files to sync in %s (backup and temp files are excluded); a harness-config needs at least one file", localPath)
	}
	// Uploads read through this root; see transfer.ReadCollectedFile.
	root, err := os.OpenRoot(localPath)
	if err != nil {
		return fmt.Errorf("failed to open harness-config directory %s: %w", localPath, err)
	}
	defer func() { _ = root.Close() }()

	fileReqs := make([]hubclient.FileUploadRequest, len(files))
	for i, f := range files {
		fileReqs[i] = hubclient.FileUploadRequest{
			Path: f.Path,
			Size: f.Size,
		}
	}

	// Check if it already exists (the same lookup installToHub's --force
	// guard uses, so the two cannot disagree).
	var hcID string
	existing, err := findHubHarnessConfig(ctx, hubCtx, name, scope, scopeID)
	if err != nil {
		return fmt.Errorf("failed to check for existing harness-config: %w", err)
	}

	localFileMap := make(map[string]*hubclient.FileInfo)
	for i := range files {
		localFileMap[files[i].Path] = &files[i]
	}

	var filesToUpload []hubclient.FileUploadRequest

	if existing != nil {
		hcID = existing.ID

		fmt.Printf("Checking for changes in harness-config '%s'...\n", name)
		downloadResp, err := hubCtx.Client.HarnessConfigs().RequestDownloadURLs(ctx, hcID)

		needsFullUpload := false
		if err != nil {
			if isHarnessConfigNoFilesError(err) {
				fmt.Printf("Harness-config '%s' exists but has no files. Uploading all files...\n", name)
				needsFullUpload = true
				filesToUpload = fileReqs
			} else {
				return fmt.Errorf("failed to get existing manifest: %w", err)
			}
		}

		if !needsFullUpload {
			remoteHashes := make(map[string]string)
			for _, f := range downloadResp.Files {
				remoteHashes[f.Path] = f.Hash
			}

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
			// in the local manifest (a file deleted locally, or a backup/temp
			// file uploaded before those were excluded) is dropped from the
			// Hub record by finalizing with the local manifest.
			var removed []string
			for remotePath := range remoteHashes {
				if _, local := localFileMap[remotePath]; !local {
					removed = append(removed, remotePath)
				}
			}
			sort.Strings(removed)

			// A new source URL still needs a finalize to record it, even
			// when no file changed.
			sourceChanged := sourceURL != "" && sourceURL != existing.SourceURL
			// A changed executable bit alone needs a finalize too: the
			// content hash does not cover modes (ptone/scion#5652).
			modeChanged := modeOnlyChanges(files, downloadResp.Files)
			if len(filesToUpload) == 0 && len(removed) == 0 && !sourceChanged && len(modeChanged) == 0 {
				fmt.Printf("Harness-config '%s' is already up to date.\n", name)
				fmt.Printf("  Scope: %s\n", harnessConfigScopeLabel(scope, scopeID))
				fmt.Printf("  ID: %s\n", hcID)
				fmt.Printf("  Content Hash: %s\n", truncateHash(existing.ContentHash))
				return nil
			}

			if len(removed) > 0 {
				fmt.Printf("Removing %d file(s) no longer present locally from the Hub:\n", len(removed))
				for _, p := range removed {
					fmt.Printf("  - %s\n", p)
				}
			}
			if len(filesToUpload) > 0 {
				fmt.Printf("Found %d changed file(s), updating...\n", len(filesToUpload))
			}
			if len(modeChanged) > 0 {
				fmt.Printf("Updating the executable bit of %d file(s):\n", len(modeChanged))
				for _, p := range modeChanged {
					fmt.Printf("  ~ %s\n", p)
				}
			}
		}
	} else {
		fmt.Printf("Creating harness-config '%s' in Hub scope %s...\n", name, harnessConfigScopeLabel(scope, scopeID))
		createReq := &hubclient.CreateHarnessConfigRequest{
			Name:    name,
			Harness: harnessType,
			Scope:   scope,
			ScopeID: scopeID,
		}

		resp, err := hubCtx.Client.HarnessConfigs().Create(ctx, createReq)
		if err != nil {
			return fmt.Errorf("failed to create harness-config: %w", err)
		}

		hcID = resp.HarnessConfig.ID
		fmt.Printf("Harness-config created with ID: %s\n", hcID)
		filesToUpload = fileReqs
	}

	// Request upload URLs and upload. Skipped when files are only being
	// dropped from the manifest: every file it lists is already stored, so
	// Finalize alone replaces the manifest. The upload URLs stage the files
	// under the response's upload ID, which the finalize sends back so the
	// Hub commits exactly this upload (ptone/scion#4219); a Hub that predates
	// upload IDs returns none and matches staged files by hash.
	uploadID := ""
	if len(filesToUpload) > 0 {
		fmt.Printf("Requesting upload URLs for %d file(s)...\n", len(filesToUpload))
		uploadResp, err := hubCtx.Client.HarnessConfigs().RequestUploadURLs(ctx, hcID, filesToUpload)
		if err != nil {
			return fmt.Errorf("failed to get upload URLs: %w", err)
		}

		fmt.Printf("Uploading %d file(s)...\n", len(uploadResp.UploadURLs))
		if err := uploadHarnessConfigFiles(ctx, hubCtx.Client.HarnessConfigs(), hcID, root, localFileMap, filesToUpload, uploadResp.UploadURLs); err != nil {
			return err
		}
		uploadID = uploadResp.UploadID
	}

	// Build manifest
	manifest := &hubclient.HarnessConfigManifest{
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

	// Finalize
	fmt.Println("Finalizing harness-config...")
	hc, err := hubCtx.Client.HarnessConfigs().Finalize(ctx, hcID, manifest, sourceURL, uploadID)
	if isHarnessConfigConflictError(err) {
		// Another commit changed the harness-config between the Hub's read
		// and its write (409 harness_config_conflict). The local directory
		// is the source of truth for a sync, so finalize once more against
		// the Hub's fresh row (ptone/scion#4219).
		fmt.Println("Harness-config was changed by another commit during finalize; retrying once...")
		hc, err = hubCtx.Client.HarnessConfigs().Finalize(ctx, hcID, manifest, sourceURL, uploadID)
	}
	if err != nil {
		if !isHarnessConfigMissingFileError(err) {
			return fmt.Errorf("failed to finalize: %w", err)
		}

		// Retry with all files
		fmt.Println("Some files missing from storage, re-uploading all files...")
		retryResp, retryErr := hubCtx.Client.HarnessConfigs().RequestUploadURLs(ctx, hcID, fileReqs)
		if retryErr != nil {
			return fmt.Errorf("failed to get upload URLs for retry: %w", retryErr)
		}
		if err := uploadHarnessConfigFilesBySignedURL(ctx, hubCtx.Client.HarnessConfigs(), root, localFileMap, retryResp.UploadURLs, "Re-uploaded", false); err != nil {
			return err
		}
		hc, err = hubCtx.Client.HarnessConfigs().Finalize(ctx, hcID, manifest, sourceURL, retryResp.UploadID)
		if err != nil {
			return fmt.Errorf("failed to finalize after retry: %w", err)
		}
	}

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "harness-config sync",
			Message: fmt.Sprintf("Harness-config '%s' synced successfully.", name),
			Details: map[string]interface{}{
				"id":            hc.ID,
				"name":          name,
				"status":        hc.Status,
				"contentHash":   hc.ContentHash,
				"scope":         scope,
				"scopeId":       scopeID,
				"filesUploaded": len(filesToUpload),
			},
		})
	}

	fmt.Printf("Harness-config '%s' synced successfully!\n", name)
	fmt.Printf("  Scope: %s\n", harnessConfigScopeLabel(scope, scopeID))
	fmt.Printf("  ID: %s\n", hc.ID)
	fmt.Printf("  Status: %s\n", hc.Status)
	fmt.Printf("  Content Hash: %s\n", truncateHash(hc.ContentHash))

	return nil
}

func isHarnessConfigNoFilesError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "harness config has no files")
}

// harnessConfigConflictErrorCode is the error code of a harness-config
// finalize that lost the Hub's compare-and-swap (ptone/scion#4219).
const harnessConfigConflictErrorCode = "harness_config_conflict"

// isHarnessConfigConflictError reports whether err is the Hub refusing a
// harness-config finalize with 409 harness_config_conflict.
func isHarnessConfigConflictError(err error) bool {
	var apiErr *apiclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict && apiErr.Code == harnessConfigConflictErrorCode
}

func isHarnessConfigMissingFileError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "file not found")
}

// pullHarnessConfigFromHub downloads a harness config from the Hub to local disk.
//
// Phase 3: each downloaded file is hashed and compared against the
// fileInfo.Hash announced by the Hub. A mismatch aborts the pull before any
// file is written, so a tampered or corrupted artifact never reaches an
// agent's harness-config dir. Files without a Hub-side hash are accepted
// (legacy artifacts pre-date file-level hashes); operators can detect those
// by inspecting the manifest's overall ContentHash, which is still printed
// after a successful sync.
func pullHarnessConfigFromHub(hubCtx *HubContext, hc *hubclient.HarnessConfig, toPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	name := hc.Name

	var parentDir string
	if toPath == "" {
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			return fmt.Errorf("failed to get global directory: %w", err)
		}
		parentDir = filepath.Join(globalDir, "harness-configs")
	}
	// The destination is opened (and created) before anything is fetched;
	// files are written through this os.Root so they stay inside it.
	root, destPath, err := openPullDestination(toPath, parentDir, name)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	fmt.Printf("Requesting download URLs for harness-config '%s'...\n", name)
	downloadResp, err := hubCtx.Client.HarnessConfigs().RequestDownloadURLs(ctx, hc.ID)
	if err != nil {
		return fmt.Errorf("failed to get download URLs: %w", err)
	}

	// Two-phase download: fetch + verify before writing anything to disk so
	// a hash mismatch never leaves a partially-installed harness-config.
	fmt.Printf("Downloading %d files to %s...\n", len(downloadResp.Files), destPath)
	useHubFileRead := hasLocalDownloadURLs(downloadResp.Files)
	type pendingFile struct {
		content []byte
		relPath string
		mode    string
	}
	// Every entry must be a canonical relative path before anything is fetched
	// or written.
	if err := validateDownloadEntries(downloadResp.Files); err != nil {
		return err
	}
	pending := make([]pendingFile, 0, len(downloadResp.Files))
	for _, fileInfo := range downloadResp.Files {
		content, err := downloadHarnessConfigContent(ctx, hubCtx.Client.HarnessConfigs(), hc.ID, fileInfo, useHubFileRead)
		if err != nil {
			return err
		}
		if err := verifyHarnessConfigArtifactHash(fileInfo, content); err != nil {
			return fmt.Errorf("harness-config %q: %w", name, err)
		}
		pending = append(pending, pendingFile{content: content, relPath: fileInfo.Path, mode: fileInfo.Mode})
	}

	for _, f := range pending {
		if err := writeHarnessConfigFile(root, f.relPath, f.content, f.mode); err != nil {
			return err
		}
		fmt.Printf("  Downloaded: %s\n", f.relPath)
	}

	if isJSONOutput() {
		return outputJSON(ActionResult{
			Status:  "success",
			Command: "harness-config pull",
			Message: fmt.Sprintf("Harness-config '%s' pulled successfully.", name),
			Details: map[string]interface{}{
				"name":        name,
				"id":          hc.ID,
				"destination": destPath,
				"filesCount":  len(downloadResp.Files),
			},
		})
	}

	fmt.Printf("Harness-config '%s' pulled successfully to %s\n", name, destPath)

	return nil
}

func init() {
	rootCmd.AddCommand(harnessConfigCmd)
	harnessConfigCmd.AddCommand(harnessConfigListCmd)
	harnessConfigCmd.AddCommand(harnessConfigResetCmd)
	harnessConfigCmd.AddCommand(harnessConfigUpgradeCmd)
	harnessConfigCmd.AddCommand(harnessConfigSyncCmd)
	harnessConfigCmd.AddCommand(harnessConfigPushCmd)
	harnessConfigCmd.AddCommand(harnessConfigPullCmd)
	harnessConfigCmd.AddCommand(harnessConfigShowCmd)
	harnessConfigCmd.AddCommand(harnessConfigDeleteCmd)
	harnessConfigCmd.AddCommand(harnessConfigInstallCmd)
	harnessConfigCmd.AddCommand(harnessConfigUpdateCmd)

	// Flags for list command
	harnessConfigListCmd.Flags().Bool("hub", false, "Include Hub results")

	// Flags for upgrade command
	harnessConfigUpgradeCmd.Flags().Bool("dry-run", false, "Show planned changes without writing files")
	harnessConfigUpgradeCmd.Flags().Bool("activate-script", false, "Activate container-script provisioning for the named harness-config")
	harnessConfigUpgradeCmd.Flags().Bool("force", false, "Reset harness-configs to embedded defaults before future additive migration steps")

	// Flags for sync command
	harnessConfigSyncCmd.Flags().String("name", "", "Name for the harness-config on the Hub")
	harnessConfigSyncCmd.Flags().String("scope", "", "Target scope on the Hub (project, global; defaults to project, or global with --global)")

	// Flags for push command
	harnessConfigPushCmd.Flags().String("name", "", "Name for the harness-config on the Hub")
	harnessConfigPushCmd.Flags().String("scope", "", "Target scope on the Hub (project, global; defaults to project, or global with --global)")

	// Flags for pull command
	harnessConfigPullCmd.Flags().String("to", "", "Destination path for downloaded harness-config")
}
