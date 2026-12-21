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
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/spf13/cobra"
)

// startCmd represents the start command
var startCmd = &cobra.Command{
	Use:     "start <agent-name> [task...]",
	Aliases: []string{"run"},
	Short:   "Launch a new scion agent",
	Long: `Provision and launch a new isolated LLM agent.
The agent will be created from a template and run in a detached container.

The agent-name is required as the first argument. All subsequent arguments
form the task prompt. For longer prompts, markdown files, or piped input,
use --task-file <path> (or --task-file - to read from stdin, up to 96 KiB);
any positional task arguments are prepended ahead of the file content.
The task is optional — if none is given, the agent starts interactively or
uses its template's built-in prompt.

If an agent with that name already exists in a suspended, stopped, or halted
phase, start refuses to reuse it (409 agent_exists_resumable); run
'scion resume <agent-name>' instead, delete it, or use another name.
Agents in the created or provisioning phase (such as after 'scion create')
or with a launch already in flight continue to be started or followed.`,
	Example: `  # Start an agent with an inline task
  scion start my-agent "Fix the failing unit tests in pkg/api"

  # Start an agent from a markdown prompt file
  scion start my-agent --task-file ./tasks/brief.md

  # Pipe a task from stdin with a short inline prefix
  cat brief.md | scion start my-agent "Focus on security:" --task-file -`,
	Args:              cobra.MinimumNArgs(1),
	ValidArgsFunction: getAgentNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		return RunAgent(cmd, args, false)
	},
}

func init() {

	rootCmd.AddCommand(startCmd)

	startCmd.Flags().StringVarP(&templateName, "type", "t", "", "Template to use")

	startCmd.Flags().StringVarP(&agentImage, "image", "i", "", "Container image to use (overrides template)")

	startCmd.Flags().BoolVar(&noAuth, "no-auth", false, "Disable authentication propagation")

	startCmd.Flags().BoolVarP(&attach, "attach", "a", false, "Attach to the agent TTY after starting")

	startCmd.Flags().StringVarP(&branch, "branch", "b", "", "Git branch to use for the agent workspace")

	startCmd.Flags().StringVarP(&workspace, "workspace", "w", "", "Host path or project-relative subdirectory to mount as /workspace")

	startCmd.Flags().StringVar(&runtimeBrokerID, "broker", "", "Preferred runtime broker ID, name, slug, or unique prefix")
	startCmd.Flags().BoolVar(&managedAgentFlag, "managed-agent", false, "Run as a Hub-managed agent without a Runtime Broker")
	startCmd.Flags().StringVar(&harnessConfigFlag, "harness-config", "", "Named harness configuration to use")
	startCmd.Flags().StringVar(&harnessConfigFlag, "harness", "", "Named harness configuration to use (alias for --harness-config)")

	startCmd.Flags().StringVar(&harnessAuthFlag, "harness-auth", "", "Override auth method for the harness (api-key, oauth-token, auth-file, vertex-ai, bedrock)")

	// Notification flag — on by default; use --no-notify to opt out
	startCmd.Flags().BoolVar(&startNoNotify, "no-notify", false, "Do not subscribe to notifications for the spawned agent")

	// Back-compat: accept --notify without error (it's now the default)
	startCmd.Flags().BoolVar(&startNotifyDeprecated, "notify", false, "")
	_ = startCmd.Flags().MarkDeprecated("notify", "notifications are now enabled by default; remove --notify from your instructions")

	// Template resolution flags (Section 9.4)
	startCmd.Flags().BoolVar(&uploadTemplate, "upload-template", false, "Automatically upload local template to Hub if not found")
	startCmd.Flags().BoolVar(&noUpload, "no-upload", false, "Fail if template requires upload (never prompt)")
	startCmd.Flags().StringVar(&templateScope, "template-scope", "project", "Scope for uploaded template (global, project, user)")

	// Telemetry override flags
	startCmd.Flags().BoolVar(&enableTelemetry, "enable-telemetry", false, "Explicitly enable telemetry for this agent")
	startCmd.Flags().BoolVar(&disableTelemetry, "disable-telemetry", false, "Explicitly disable telemetry for this agent")

	// Explicit opt-in for agent log level (agents do not inherit --debug)
	startCmd.Flags().StringVar(&agentLogLevelFlag, agentLogLevelFlagName, "", agentLogLevelFlagUsage)

	// Inline config flag
	startCmd.Flags().StringVar(&inlineConfigPath, "config", "", "Path to inline agent config file (YAML/JSON), or '-' for stdin")
	startCmd.Flags().StringVar(&taskFilePath, "task-file", "", taskFileFlagUsage)
	startCmd.Flags().StringVar(&secretsFilePath, secretsFileFlagName, "", secretsFileFlagUsage)

	// Model flag
	startCmd.Flags().StringVar(&modelFlag, "model", "", "Model to use: alias (auto, small, medium, large, extra-large/xl) or explicit model ID")

	// Thinking level flag
	startCmd.Flags().StringVar(&thinkingLevelFlag, "thinking-level", "", thinkingLevelFlagUsage)

	// Label flags
	startCmd.Flags().StringArrayVar(&labelFlags, "label", nil, "Label in key=value format (repeatable)")

	// Skill flags
	startCmd.Flags().StringArrayVar(&skillFlags, "skill", nil, "Skill URI to add to the agent's template skills (repeatable)")

	// Agent role flag
	startCmd.Flags().StringVar(&agentRoleFlag, "role", "",
		"Agent role for Hub API access: none, readonly, baseline, full\n"+
			"Members can grant up to baseline; admins up to full.\n"+
			"Capped by project max_agent_role setting. Default: project ceiling.")

	// Agent message mode flag
	startCmd.Flags().StringVar(&messageModeFlag, "message-mode", "",
		"Agent message mode: none, owner, direct, tree, project, hub\n"+
			"Controls which agents and users this agent can message.\n"+
			"Default: the template's mode, else the parent agent's, else the Hub's default message mode (server.hub.default_message_mode, 'project' unless the operator sets it).")
	_ = startCmd.RegisterFlagCompletionFunc("message-mode", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return api.ValidMessageModes(), cobra.ShellCompDirectiveNoFileComp
	})

	// Never-suspend policy flag
	startCmd.Flags().BoolVar(&neverSuspendFlag, "never-suspend", false, "Exempt this agent from automatic idle and stalled suspension")

	// Substrate snapshot source tag flag
	startCmd.Flags().StringVar(&sourceTagFlag, "source-tag", "", "Substrate snapshot tag (<tag> or <atespace>/<tag>) to fork this agent from")

	// Hub launch wait flags
	startCmd.Flags().BoolVar(&startNoWait, "no-wait", false, "Return once the Hub accepts the agent, without waiting for it to be running")
	startCmd.Flags().DurationVar(&startWaitTimeout, "wait-timeout", 0, "How long to wait for the agent to be running (default: the Hub's remaining launch time plus 30s, or 5m when the Hub does not report it)")
	startCmd.Flags().BoolVar(&startWaitReady, "wait-ready", false, "After the agent is running, also wait until its harness accepts input (shown as \"starting\" until then). "+
		"--wait-timeout, if set, bounds the whole wait; otherwise the readiness wait is limited to 2m. Exits 3 if the agent is not ready in time (it is left running), 1 with the reason if it reports a harness error or stops")

	startCmd.Flags().BoolVar(&sendEnvFlag, sendEnvFlagName, false, sendEnvFlagUsage)

	// GCP service account assignment flag
	startCmd.Flags().StringVar(&serviceAccountFlag, "service-account", "", "GCP service account to assign to this agent: its id, email or display name")

}
