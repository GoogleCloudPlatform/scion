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
	"github.com/spf13/cobra"
)

// resumeCmd represents the resume command
var resumeCmd = &cobra.Command{
	Use:   "resume <agent-name> [task...]",
	Short: "Resume a suspended, stopped, or halted scion agent",
	Long: `Resume an existing suspended, stopped, or halted LLM agent.
For a suspended agent, the agent is re-launched with the harness-specific
resume flag, preserving its previous session. For a stopped or halted agent,
it is restarted in place with a fresh harness session.

The agent-name is required as the first argument. Subsequent arguments
are optional and form a task prompt to be added to the resumed session
(if supported by the harness). For longer follow-up prompts, markdown files,
or piped input, use --task-file <path> (or --task-file - to read from stdin,
up to 96 KiB); any positional task arguments are prepended ahead of the file
content.

An agent in the error phase (e.g. one whose host crashed mid-run) is refused
unless --force is given. --force is an error-phase recovery tool only: it acts
on one named agent at a time, has no effect on a cleanly stopped agent (which
always starts a fresh session), and never applies to a running agent, which
must not be recreated while it is live.`,
	Example: `  # Resume an agent and continue its previous session
  scion resume my-agent

  # Resume with a short follow-up prompt
  scion resume my-agent "Now add integration tests for the retry path"

  # Resume with a follow-up prompt from a markdown file
  scion resume my-agent --task-file ./tasks/follow-up.md

  # Pipe a follow-up prompt from stdin
  cat review-notes.md | scion resume my-agent --task-file -`,
	Args:              cobra.MinimumNArgs(1),
	ValidArgsFunction: getAgentNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		return RunAgent(cmd, args, true)
	},
}

func init() {
	rootCmd.AddCommand(resumeCmd)
	resumeCmd.Flags().StringVarP(&templateName, "type", "t", "", "Template to use")
	resumeCmd.Flags().StringVarP(&agentImage, "image", "i", "", "Container image to use (overrides template)")
	resumeCmd.Flags().BoolVar(&noAuth, "no-auth", false, "Disable authentication propagation")
	resumeCmd.Flags().BoolVarP(&attach, "attach", "a", false, "Attach to the agent TTY after starting")
	resumeCmd.Flags().BoolVar(&forceResume, "force", false, "Resume an agent in the error phase (e.g. after a host crash), continuing its previous session")

	resumeCmd.Flags().StringVar(&runtimeBrokerID, "broker", "", "Preferred runtime broker ID, name, slug, or unique prefix")

	// Template resolution flags (Section 9.4)
	resumeCmd.Flags().BoolVar(&uploadTemplate, "upload-template", false, "Automatically upload local template to Hub if not found")
	resumeCmd.Flags().BoolVar(&noUpload, "no-upload", false, "Fail if template requires upload (never prompt)")
	resumeCmd.Flags().StringVar(&templateScope, "template-scope", "project", "Scope for uploaded template (global, project, user)")

	// Telemetry override flags
	resumeCmd.Flags().BoolVar(&enableTelemetry, "enable-telemetry", false, "Explicitly enable telemetry for this agent")
	resumeCmd.Flags().BoolVar(&disableTelemetry, "disable-telemetry", false, "Explicitly disable telemetry for this agent")

	// Explicit opt-in for agent log level (agents do not inherit --debug)
	resumeCmd.Flags().StringVar(&agentLogLevelFlag, agentLogLevelFlagName, "", agentLogLevelFlagUsage)

	// Hub launch wait flags
	resumeCmd.Flags().BoolVar(&startNoWait, "no-wait", false, "Return once the Hub accepts the agent, without waiting for it to be running")
	resumeCmd.Flags().DurationVar(&startWaitTimeout, "wait-timeout", 0, "How long to wait for the agent to be running (default: the Hub's remaining launch time plus 30s, or 5m when the Hub does not report it)")

	// Inline config and task file flags
	resumeCmd.Flags().StringVar(&inlineConfigPath, "config", "", "Path to inline agent config file (YAML/JSON), or '-' for stdin")
	resumeCmd.Flags().StringVar(&taskFilePath, "task-file", "", taskFileFlagUsage)
	resumeCmd.Flags().BoolVar(&sendEnvFlag, sendEnvFlagName, false, sendEnvFlagUsage)

}
