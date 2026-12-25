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
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// createCmd represents the create command
var createCmd = &cobra.Command{
	Use:   "create <agent-name> [task...]",
	Short: "Provision a new scion agent without starting it",
	Long: `Provision a new isolated LLM agent directory to perform a specific task.
The agent will be created from a template.

The agent-name is required as the first argument. All subsequent arguments
form the task prompt, which will be written to prompt.md. For longer prompts,
markdown files, or piped input, use --task-file <path> (or --task-file - to
read from stdin, up to 96 KiB). If no task is provided, an empty prompt.md
is created for later editing.

The agent is provisioned but not started, even when a task is given. Run
'scion start <agent-name>' to start it.`,
	Example: `  # Provision an agent with an inline task
  scion create my-agent "Fix the failing unit tests in pkg/api"

  # Provision an agent using a markdown prompt file
  scion create my-agent --task-file ./tasks/refactor.md

  # Pipe a task from stdin
  cat brief.md | scion create my-agent --task-file -`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		task := strings.TrimSpace(strings.Join(args[1:], " "))

		// A target-hub profile refuses the flags that need local state
		// before anything else (ptone/scion#4240).
		if err := checkProfileAgentFlags(cmd); err != nil {
			return err
		}

		agentName, err := validateCreateAgentName(args[0])
		if err != nil {
			return asUsageError(err)
		}

		if _, err := parseCreateLabels(labelFlags); err != nil {
			return asUsageError(err)
		}

		if err := validateHarnessAuthFlag(harnessAuthFlag); err != nil {
			return asUsageError(err)
		}

		if err := validateTaskFileStdin(); err != nil {
			return err
		}
		task, err = applyTaskFile(task, taskFilePath, os.Stdin)
		if err != nil {
			return asUsageError(err)
		}

		// Validate --template-scope with the other flag checks, before any
		// hub work (ResolveTemplateForHub keeps its own check as a guard).
		if err := validateTemplateScope(templateScope); err != nil {
			return asUsageError(err)
		}

		// Load inline config if --config was specified, with --model and
		// --thinking-level on top, before any hub work so a bad flag value
		// fails as a usage error first (as in scion start).
		inlineCfg, err := loadCreateInlineConfig(cmd)
		if err != nil {
			return err
		}

		// Load create-time secrets from --secrets-file before any hub work.
		createSecrets, err := loadSecretsFile(secretsFilePath, os.Stderr)
		if err != nil {
			return asUsageError(err)
		}

		hubCtx, err := requireHub(projectPath)
		if err != nil {
			return err
		}

		return createAgentViaHubWithSecrets(hubCtx, agentName, task, inlineCfg, createSecrets)
	},
}

// scion create provisions an agent and never starts it; scion start launches
// it. The helpers below make every create output say so and name the
// follow-up command.

// createStartCommand returns the command that launches an agent made by
// scion create. When projectSlug is non-empty, it qualifies the command with
// --project <slug> so it works from outside the project directory
// (ptone/scion#3083).
func createStartCommand(agentName, projectSlug string) string {
	if projectSlug != "" {
		return fmt.Sprintf("scion start %s --project %s", agentName, projectSlug)
	}
	return "scion start " + agentName
}

// createNotStartedHint is the line that tells the user the agent was
// provisioned but not started, and how to start it.
func createNotStartedHint(agentName, projectSlug string) string {
	return fmt.Sprintf("Agent '%s' is provisioned but not started. Run '%s' to start it.", agentName, createStartCommand(agentName, projectSlug))
}

// createNotProvisionedHint is the line printed instead of
// createNotStartedHint when the Hub kept the agent record but the runtime
// broker could not provision it.
func createNotProvisionedHint(agentName, projectSlug string) string {
	return fmt.Sprintf("Agent '%s' was not fully provisioned (see the warning). Run '%s' to retry provisioning and start it.", agentName, createStartCommand(agentName, projectSlug))
}

// createHint returns the closing line of a scion create output.
func createHint(agentName, projectSlug string, provisioned bool) string {
	if provisioned {
		return createNotStartedHint(agentName, projectSlug)
	}
	return createNotProvisionedHint(agentName, projectSlug)
}

// hubCreateProvisioned reports whether a Hub create provisioned the agent.
// It prefers the structured Provisioned field when present and falls back to
// matching api.ProvisionFailedWarningPrefix in Warnings for older Hubs that
// omit it (ptone/scion#2876).
func hubCreateProvisioned(resp *hubclient.CreateAgentResponse) bool {
	if resp == nil {
		return true
	}
	if resp.Provisioned != nil {
		return *resp.Provisioned
	}
	for _, w := range resp.Warnings {
		if strings.HasPrefix(w, api.ProvisionFailedWarningPrefix) {
			return false
		}
	}
	return true
}

// hubCreateProjectSlug returns the project slug to qualify the start hint
// (ptone/scion#3083), preferring the Hub response's Agent.ProjectSlug and
// falling back to a CLI-resolved slug when the response omits it.
func hubCreateProjectSlug(resp *hubclient.CreateAgentResponse, fallbackSlug string) string {
	if resp != nil && resp.Agent != nil {
		if slug := strings.TrimSpace(resp.Agent.ProjectSlug); slug != "" {
			return slug
		}
	}
	return strings.TrimSpace(fallbackSlug)
}

// createFallbackProjectSlug returns a project slug resolved by the CLI when
// the Hub's create response omits Agent.ProjectSlug (older Hubs).
func createFallbackProjectSlug() string {
	if slug := strings.TrimSpace(contextProjectSlug); slug != "" {
		return slug
	}
	ref := strings.TrimSpace(projectPath)
	if ref != "" && hubsync.IsHubProjectRef(ref) && !util.IsGitURL(ref) {
		if _, err := uuid.Parse(ref); err != nil {
			return ref
		}
	}
	return ""
}

// addCreateNotStartedDetails records in JSON output details that the agent
// was not started, whether it was provisioned, and the command that starts
// it.
func addCreateNotStartedDetails(details map[string]interface{}, agentName, projectSlug string, provisioned bool) {
	details["started"] = false
	details["provisioned"] = provisioned
	details["startCommand"] = createStartCommand(agentName, projectSlug)
}

// hubCreateResult is the JSON result of a scion create through a Hub.
func hubCreateResult(agentName string, resp *hubclient.CreateAgentResponse, fallbackProjectSlug string) ActionResult {
	provisioned := hubCreateProvisioned(resp)
	projectSlug := hubCreateProjectSlug(resp, fallbackProjectSlug)
	result := ActionResult{
		Status:   "success",
		Command:  "create",
		Agent:    agentName,
		Message:  fmt.Sprintf("Agent '%s' created via Hub. ", agentName) + createHint(agentName, projectSlug, provisioned),
		Warnings: resp.Warnings,
		Details:  map[string]interface{}{},
	}
	addCreateNotStartedDetails(result.Details, agentName, projectSlug, provisioned)
	if resp.Agent != nil {
		result.Details["slug"] = resp.Agent.Slug
		phase, activity := hubAgentPhaseActivity(resp.Agent.Phase, resp.Agent.Activity, resp.Agent.Status)
		result.Details["phase"] = phase
		if activity != "" {
			result.Details["activity"] = activity
		}
		if resp.Agent.RuntimeBrokerID != "" {
			result.Details["runtimeBrokerId"] = resp.Agent.RuntimeBrokerID
		}
		if resp.Agent.RuntimeBrokerName != "" {
			result.Details["runtimeBrokerName"] = resp.Agent.RuntimeBrokerName
		}
	}
	if resp.BrokerSelectionTier != "" {
		result.Details["brokerSelectionTier"] = resp.BrokerSelectionTier
	}
	return result
}

// brokerSelectionTierLabel formats a BrokerSelectionTier value for human-readable
// parenthetical display in CLI output.
func brokerSelectionTierLabel(tier string) string {
	switch tier {
	case api.BrokerSelectionTierProjectDefault:
		return "project default"
	case api.BrokerSelectionTierHubDefault:
		return "hub default"
	case api.BrokerSelectionTierAuto:
		return "auto-selected"
	case api.BrokerSelectionTierExplicit:
		return "explicit"
	default:
		return ""
	}
}

// writeHubCreateText prints the text result of a scion create through a
// Hub: the agent summary, any warnings, then the closing hint. agentDir is
// printed when not empty.
func writeHubCreateText(w io.Writer, agentName string, resp *hubclient.CreateAgentResponse, agentDir string, fallbackProjectSlug string) {
	var b strings.Builder
	if resp.Agent != nil {
		brokerInfo := ""
		if resp.Agent.RuntimeBrokerName != "" {
			brokerInfo = fmt.Sprintf(" on broker %s", resp.Agent.RuntimeBrokerName)
		} else if resp.Agent.RuntimeBrokerID != "" {
			brokerInfo = fmt.Sprintf(" on broker %s", resp.Agent.RuntimeBrokerID)
		}
		if brokerInfo != "" {
			if tierLabel := brokerSelectionTierLabel(resp.BrokerSelectionTier); tierLabel != "" {
				brokerInfo = fmt.Sprintf("%s (%s)", brokerInfo, tierLabel)
			}
		}
		fmt.Fprintf(&b, "Agent '%s' created via Hub%s.\n", agentName, brokerInfo)
		fmt.Fprintf(&b, "Agent Slug: %s\n", resp.Agent.Slug)
		phase, _ := hubAgentPhaseActivity(resp.Agent.Phase, resp.Agent.Activity, resp.Agent.Status)
		fmt.Fprintf(&b, "Phase: %s\n", provisionedPhaseLabel(phase, resp.Agent.ProvisionedOnly))
		if agentDir != "" {
			fmt.Fprintf(&b, "Agent directory: %s\n", agentDir)
		}
	} else {
		fmt.Fprintf(&b, "Agent '%s' created via Hub.\n", agentName)
	}
	for _, warning := range resp.Warnings {
		fmt.Fprintf(&b, "Warning: %s\n", warning)
	}
	projectSlug := hubCreateProjectSlug(resp, fallbackProjectSlug)
	fmt.Fprintf(&b, "%s\n", createHint(agentName, projectSlug, hubCreateProvisioned(resp)))
	_, _ = io.WriteString(w, b.String())
}

// loadCreateInlineConfig loads the --config file, if one was given, and
// resolves its file:// content fields, then applies --model, --thinking-level,
// --source-tag (applyModelFlags), and --skill (applySkillFlags). It returns nil
// when neither --config nor any of those flags is given.
func loadCreateInlineConfig(cmd *cobra.Command) (*api.ScionConfig, error) {
	var cfg *api.ScionConfig
	if inlineConfigPath != "" {
		var configDir string
		var err error
		cfg, configDir, err = loadInlineConfig(inlineConfigPath)
		if err != nil {
			return nil, err
		}
		if err := resolveInlineConfigContent(cfg, configDir); err != nil {
			return nil, asUsageError(err)
		}
	}
	cfg, err := applyModelFlags(cmd, cfg)
	if err != nil {
		return nil, err
	}
	return applySkillFlags(cfg)
}

// createAgentViaHub provisions the agent through the Hub. inlineCfg is the
// --config file's config (nil without --config); it is sent as the request
// config, as startAgentViaHub does, so the Hub stores it with the agent.
func createAgentViaHub(hubCtx *HubContext, agentName string, task string, inlineCfg *api.ScionConfig) error {
	var createSecrets []hubclient.AgentSecretInput
	if secretsFilePath != "" {
		var err error
		createSecrets, err = loadSecretsFile(secretsFilePath, os.Stderr)
		if err != nil {
			return asUsageError(err)
		}
	}
	return createAgentViaHubWithSecrets(hubCtx, agentName, task, inlineCfg, createSecrets)
}

func createAgentViaHubWithSecrets(hubCtx *HubContext, agentName string, task string, inlineCfg *api.ScionConfig, createSecrets []hubclient.AgentSecretInput) error {
	PrintUsingHub(hubCtx.Endpoint)

	// Get the project ID for this project
	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}

	// Resolve template if specified
	var resolvedTemplate string
	if templateName != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		result, err := ResolveTemplateForHub(ctx, hubCtx, templateName)
		if err != nil {
			return wrapHubError(fmt.Errorf("template resolution failed: %w", err))
		}

		// Use the template ID if available, otherwise fall back to name
		if result.TemplateID != "" {
			resolvedTemplate = result.TemplateID
		} else {
			resolvedTemplate = result.TemplateName
		}
	}

	parsedLabels, err := parseCreateLabels(labelFlags)
	if err != nil {
		return asUsageError(err)
	}

	// Validate --role flag if provided
	if err := validateAgentRole(agentRoleFlag); err != nil {
		return asUsageError(err)
	}

	// Validate --message-mode flag if provided
	if err := validateMessageMode(messageModeFlag); err != nil {
		return asUsageError(err)
	}

	// Build create request — always provision-only (create does not start the agent)
	req := &hubclient.CreateAgentRequest{
		Name:            agentName,
		ProjectID:       projectID,
		Template:        resolvedTemplate,
		HarnessConfig:   harnessConfigFlag,
		HarnessAuth:     harnessAuthFlag,
		RuntimeBrokerID: runtimeBrokerID,
		ManagedAgent:    managedAgentFlag,
		Task:            resolveTask(task, inlineCfg),
		Branch:          resolveBranch(branch, inlineCfg),
		Workspace:       workspace,
		Labels:          parsedLabels,
		ProvisionOnly:   true,
		AgentRole:       agentRoleFlag,
		MessageMode:     messageModeFlag,
		Secrets:         createSecrets,
	}

	// Wire --service-account flag into the GCP identity assignment.
	applyServiceAccountFlag(req, serviceAccountFlag)

	if neverSuspendFlag {
		req.SuspendPolicy = "never"
	}

	// The inline config from --config is the base; CLI flags override
	// specific fields (ptone/scion#4012).
	if inlineCfg != nil {
		req.Config = inlineCfg
		if agentImage != "" {
			req.Config.Image = agentImage
		}
	} else if agentImage != "" {
		req.Config = &api.ScionConfig{
			Image: agentImage,
		}
	}

	if debugMode {
		util.Debugf("[env-gather] createAgentViaHub: provision-only create for agent %q (template=%q, broker=%q)", agentName, resolvedTemplate, runtimeBrokerID)
		util.Debugf("[env-gather] createAgentViaHub: no env vars sent — create (provision-only) does not trigger env-gather flow")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	resp, err := createAgentWithBrokerResolution(ctx, hubCtx, projectID, req)
	if err != nil {
		printDeleteInProgressWarnings(os.Stderr, err)
		return wrapHubError(fmt.Errorf("failed to create agent via Hub: %w", err))
	}

	localCheckout := hasLocalProjectCheckout(hubCtx)

	// Print info line when broker was auto-resolved (not explicitly specified)
	printAutoResolvedBroker(ctx, hubCtx, runtimeBrokerID, req.RuntimeBrokerID, resp)

	fallbackSlug := createFallbackProjectSlug()

	if isJSONOutput() {
		return outputJSON(hubCreateResult(agentName, resp, fallbackSlug))
	}

	// For a local broker on a local checkout, print the agent directory path
	// so the user can inspect or tweak its files.
	agentDir := ""
	if localCheckout && resp.Agent != nil && hubCtx.BrokerID != "" {
		agentDir = filepath.Join(hubCtx.ProjectPath, "agents", agentName)
	}
	writeHubCreateText(os.Stderr, agentName, resp, agentDir, fallbackSlug)

	return nil
}

// hasLocalProjectCheckout reports whether hubCtx points at an existing local
// project checkout rather than a hub project reference (--project <slug|id>)
// or a synthetic non-existent path returned outside a project (ptone/scion#7823).
func hasLocalProjectCheckout(hubCtx *HubContext) bool {
	if hubCtx == nil || hubCtx.ProjectPath == "" {
		return false
	}
	if projectPath != "" && hubsync.IsHubProjectRef(projectPath) {
		return false
	}
	info, err := os.Stat(hubCtx.ProjectPath)
	return err == nil && info.IsDir()
}

func init() {
	rootCmd.AddCommand(createCmd)
	createCmd.Flags().StringVarP(&templateName, "type", "t", "", "Template to use")
	createCmd.Flags().StringVarP(&agentImage, "image", "i", "", "Container image to use (overrides template)")
	createCmd.Flags().StringVarP(&branch, "branch", "b", "", "Git branch to use for the agent workspace")
	createCmd.Flags().StringVarP(&workspace, "workspace", "w", "", "Host path or project-relative subdirectory to mount as /workspace")
	createCmd.Flags().StringVar(&runtimeBrokerID, "broker", "", "Preferred runtime broker ID, name, slug, or unique prefix")
	createCmd.Flags().BoolVar(&managedAgentFlag, "managed-agent", false, "Run as a Hub-managed agent without a Runtime Broker")
	createCmd.Flags().StringVar(&harnessConfigFlag, "harness-config", "", "Named harness configuration to use")
	createCmd.Flags().StringVar(&harnessConfigFlag, "harness", "", "Named harness configuration to use (alias for --harness-config)")

	// Model and thinking level (ptone/scion#378), as on scion start
	createCmd.Flags().StringVar(&modelFlag, "model", "", "Model to use: alias (auto, small, medium, large, extra-large/xl) or explicit model ID")
	createCmd.Flags().StringVar(&thinkingLevelFlag, "thinking-level", "", thinkingLevelFlagUsage)

	createCmd.Flags().StringVar(&harnessAuthFlag, "harness-auth", "", "Override auth method for the harness (api-key, oauth-token, auth-file, vertex-ai, bedrock)")

	// Template resolution flags (Section 9.4)
	createCmd.Flags().BoolVar(&uploadTemplate, "upload-template", false, "Automatically upload local template to Hub if not found")
	createCmd.Flags().BoolVar(&noUpload, "no-upload", false, "Fail if template requires upload (never prompt)")
	createCmd.Flags().StringVar(&templateScope, "template-scope", "project", "Scope for uploaded template (global, project, user)")

	// Inline config flag
	createCmd.Flags().StringVar(&inlineConfigPath, "config", "", "Path to inline agent config file (YAML/JSON), or '-' for stdin")
	createCmd.Flags().StringVar(&taskFilePath, "task-file", "", taskFileFlagUsage)
	createCmd.Flags().StringVar(&secretsFilePath, secretsFileFlagName, "", secretsFileFlagUsage)

	// Label flags
	createCmd.Flags().StringArrayVar(&labelFlags, "label", nil, "Label in key=value format (repeatable)")

	// Skill flags
	createCmd.Flags().StringArrayVar(&skillFlags, "skill", nil, "Skill URI to add to the agent's template skills (repeatable)")

	// Agent role flag
	createCmd.Flags().StringVar(&agentRoleFlag, "role", "",
		"Agent role for Hub API access: none, readonly, baseline, full")

	// Agent message mode flag
	createCmd.Flags().StringVar(&messageModeFlag, "message-mode", "",
		"Agent message mode: none, owner, direct, tree, project, hub\n"+
			"Default: the template's mode, else the parent agent's, else the Hub's default message mode (server.hub.default_message_mode, 'project' unless the operator sets it).")
	_ = createCmd.RegisterFlagCompletionFunc("message-mode", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return api.ValidMessageModes(), cobra.ShellCompDirectiveNoFileComp
	})

	// GCP service account assignment flag
	createCmd.Flags().StringVar(&serviceAccountFlag, "service-account", "", "GCP service account to assign to this agent: its id, email or display name")

	// Never-suspend policy flag
	createCmd.Flags().BoolVar(&neverSuspendFlag, "never-suspend", false, "Exempt this agent from automatic idle and stalled suspension")

	// Substrate snapshot source tag flag
	createCmd.Flags().StringVar(&sourceTagFlag, "source-tag", "", "Substrate snapshot tag (<tag> or <atespace>/<tag>) to fork this agent from")
}
