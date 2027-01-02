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

package harness

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
)

// ContainerScriptHarness is a thin api.Harness implementation that stages a
// harness-config bundle into the agent home and defers harness-native file
// rewrites to a provisioning script that runs inside the agent container.
//
// Host or broker code never invokes the script. Provision() copies the script,
// the manifest, staged inputs, candidate secrets, and a trusted lifecycle hook
// wrapper under agent_home/.scion/. sciontool init runs the wrapper inside the
// container during the pre-start lifecycle hook.
type ContainerScriptHarness struct {
	// entry is the resolved harness-config entry from config.yaml plus any
	// settings overrides.
	entry config.HarnessConfigEntry

	// configDirPath is the absolute path to the on-disk harness-config dir
	// (e.g. ~/.scion/harness-configs/<name>/). Empty for synthetic configs.
	configDirPath string

	// agentHome is captured during Provision() so that GetCommand() can read
	// the staged system prompt file without changing the Harness interface.
	agentHome string

	// recordedSecrets names the secret files the control plane restored into
	// .scion/harness/secrets/ from its broker-side record before
	// ApplyAuthSettings (SetRecordedSecrets). Only these are carried into
	// auth-candidates.json besides the secrets staged from the current
	// resolution.
	recordedSecrets map[string]bool

	// stagedSecretNames lists the secret files under
	// .scion/harness/secrets/ that the last ApplyAuthSettings referenced
	// (staged from the resolution or carried from the record), for the
	// control plane to record (StagedSecretNames).
	stagedSecretNames []string

	// freshResolutionSatisfiedAuth reports whether the last ApplyAuthSettings'
	// own resolution, before recorded secrets were merged, satisfied the
	// selected auth type (FreshResolutionSatisfiedAuth).
	freshResolutionSatisfiedAuth bool

	// preserveIfNewerFiles lists file-secret names that the broker marked
	// PreserveIfNewer for this resume dispatch. Written into
	// auth-candidates.json when non-empty so container-side provisioners
	// gate local-mode mtime preservation on the same flag.
	preserveIfNewerFiles []string
}

// SetPreserveIfNewerFiles records the file-secret names opted into
// non-overwriting resume staging so ApplyAuthSettings can surface them in
// auth-candidates.json.
func (c *ContainerScriptHarness) SetPreserveIfNewerFiles(names []string) {
	if len(names) == 0 {
		c.preserveIfNewerFiles = nil
		return
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	sort.Strings(out)
	c.preserveIfNewerFiles = out
}

// SetRecordedSecrets tells ApplyAuthSettings which secret files the control
// plane restored into the staged secrets directory from its record. Any other
// file there is ignored.
func (c *ContainerScriptHarness) SetRecordedSecrets(names []string) {
	c.recordedSecrets = make(map[string]bool, len(names))
	for _, n := range names {
		c.recordedSecrets[n] = true
	}
}

// StagedSecretNames returns the secret files under .scion/harness/secrets/
// that the last ApplyAuthSettings referenced in auth-candidates.json, sorted.
func (c *ContainerScriptHarness) StagedSecretNames() []string {
	return append([]string(nil), c.stagedSecretNames...)
}

// FreshResolutionSatisfiedAuth reports whether the last ApplyAuthSettings'
// own resolution, before recorded secrets were merged, satisfied the selected
// auth type.
func (c *ContainerScriptHarness) FreshResolutionSatisfiedAuth() bool {
	return c.freshResolutionSatisfiedAuth
}

// NewContainerScriptHarness constructs a ContainerScriptHarness from a resolved
// harness-config directory. configDirPath is the absolute path to the
// harness-config directory; entry is the parsed config.yaml after settings
// overlay.
func NewContainerScriptHarness(configDirPath string, entry config.HarnessConfigEntry) (*ContainerScriptHarness, error) {
	if entry.Provisioner == nil {
		return nil, fmt.Errorf("container-script harness requires a provisioner block")
	}
	if entry.Harness == "" {
		return nil, fmt.Errorf("container-script harness requires harness name in config.yaml")
	}
	if configDirPath == "" {
		return nil, fmt.Errorf("container-script harness requires harness-config directory path")
	}
	return &ContainerScriptHarness{
		entry:         entry,
		configDirPath: configDirPath,
	}, nil
}

// Name returns the harness type from config.yaml.
func (c *ContainerScriptHarness) Name() string { return c.entry.Harness }

// AuthMetadata returns the harness config's declared auth metadata, or nil.
func (c *ContainerScriptHarness) AuthMetadata() *config.HarnessAuthMetadata { return c.entry.Auth }

// DefaultConfigDir returns the harness-native config directory (e.g. .claude).
func (c *ContainerScriptHarness) DefaultConfigDir() string { return c.entry.ConfigDir }

// SkillsDir returns the harness skills subdirectory (SkillsDirForEntry; the
// constructor guarantees a provisioner block, so this is entry.SkillsDir).
func (c *ContainerScriptHarness) SkillsDir() string { return SkillsDirForEntry(c.entry) }

// GetInterruptKey returns the configured interrupt key, defaulting to C-c.
func (c *ContainerScriptHarness) GetInterruptKey() string {
	if c.entry.InterruptKey == "" {
		return "C-c"
	}
	return c.entry.InterruptKey
}

// GetInterruptSequence returns the configured interrupt key sequence.
// When interrupt_signal is "sequence" or interrupt_sequence is populated,
// each entry is sent as a separate tmux send-keys call.
func (c *ContainerScriptHarness) GetInterruptSequence() []string {
	if c.entry.InterruptSignal == "sequence" || len(c.entry.InterruptSequence) > 0 {
		return c.entry.InterruptSequence
	}
	return nil
}

// DeliverySpec returns the config's delivery block with defaults applied.
func (c *ContainerScriptHarness) DeliverySpec() api.DeliverySpec {
	return c.entry.ResolvedDelivery()
}

// ReadySpec returns the config's ready block with defaults applied.
func (c *ContainerScriptHarness) ReadySpec() api.ReadySpec {
	return c.entry.ResolvedReady()
}

// GetHarnessEmbedsFS returns an empty FS — container-script harnesses do not
// own embedded files; their files live on disk in the harness-config dir.
func (c *ContainerScriptHarness) GetHarnessEmbedsFS() (embed.FS, string) {
	return embed.FS{}, ""
}

// HasSystemPrompt reports whether the harness has a native system prompt file
// staged in the agent home. Container-script harnesses always advertise the
// declared file path; the script writes the file during pre-start. The file
// is looked up inside the home only, without following a symbolic link
// (readHomeFile).
func (c *ContainerScriptHarness) HasSystemPrompt(agentHome string) bool {
	if c.entry.SystemPromptFile == "" {
		return false
	}
	_, ok := readHomeFile(agentHome, c.entry.SystemPromptFile)
	return ok
}

// AdvancedCapabilities returns the configured capability matrix from
// config.yaml, with agent_plugins from the bundle's agent-plugins.yaml
// sidecar when present (config.HarnessConfigEntry.AgentPluginsCapability).
func (c *ContainerScriptHarness) AdvancedCapabilities() api.HarnessAdvancedCapabilities {
	var caps api.HarnessAdvancedCapabilities
	if c.entry.Capabilities != nil {
		caps = *c.entry.Capabilities
	}
	caps.Harness = c.entry.Harness
	caps.AgentPlugins = c.entry.AgentPluginsCapability()
	return caps
}

// suspendResetNotice is included in resume instructions delivered after a
// suspended agent's container is recreated when both home and workspace
// persisted (ptone/scion#10922).
const suspendResetNotice = "The container root filesystem and /tmp were reset (home, workspace, and mounted volumes are preserved)."

// ResumePersistence describes which parts of an agent's state survived
// suspension and container recreation (ptone/scion#5456, ptone/scion#10922).
type ResumePersistence struct {
	HomePreserved      bool
	WorkspacePreserved bool
	// FreshClone is true when /workspace was freshly cloned from a git remote
	// on resume (so unpushed local commits and files were not preserved).
	FreshClone bool
}

// SuspendResetNotice returns a factually accurate reset notice describing
// which parts of the agent's container, home, and workspace were reset vs
// preserved on resume.
func SuspendResetNotice(p ResumePersistence) string {
	switch {
	case p.HomePreserved && p.WorkspacePreserved:
		return suspendResetNotice
	case !p.HomePreserved && p.WorkspacePreserved:
		return "The container root filesystem, /tmp, and $HOME (including prior harness session history) were reset; /workspace and mounted volumes were preserved."
	case p.HomePreserved && !p.WorkspacePreserved:
		if p.FreshClone {
			return "The container root filesystem, /tmp, and /workspace were reset (/workspace was freshly cloned from remote; unpushed local work was not preserved); $HOME and mounted volumes were preserved."
		}
		return "The container root filesystem, /tmp, and /workspace were reset (unpersisted workspace files were not preserved); $HOME and mounted volumes were preserved."
	default:
		if p.FreshClone {
			return "The container root filesystem, /tmp, $HOME (including prior harness session history), and /workspace were reset (/workspace was freshly cloned from remote; unpushed local work was not preserved); mounted shared volumes were preserved."
		}
		return "The container root filesystem, /tmp, $HOME (including prior harness session history), and /workspace were reset (unpersisted workspace files were not preserved); mounted shared volumes were preserved."
	}
}

// DefaultResumePrompt is the fallback synthetic prompt injected for
// task_flag harnesses when resuming from suspension without an explicit task
// or prior status (when both home and workspace persisted).
const DefaultResumePrompt = "Resumed session from suspension. " + suspendResetNotice + " Continue your previous task. Check for pending work or new messages."

// HasTaskFlag reports whether this harness declares a task_flag in its command
// spec (e.g. antigravity, gemini-cli, copilot, opencode).
func (c *ContainerScriptHarness) HasTaskFlag() bool {
	return c.entry.Command != nil && c.entry.Command.TaskFlag != ""
}

// formatPriorStatusClause formats the "Last reported status: ..." clause shared
// by standalone and wake-on-message resume instructions. It returns the clause
// and whether the prior activity was "completed", or ("", false) when prior is
// nil or has no activity.
func formatPriorStatusClause(prior *api.PriorStatus) (string, bool) {
	if prior == nil {
		return "", false
	}
	activity := strings.ToLower(strings.TrimSpace(prior.Activity))
	if activity == "" {
		return "", false
	}
	statusLabel := activity
	if activity == "completed" {
		statusLabel = "task_completed"
	}
	var b strings.Builder
	b.WriteString("Last reported status: ")
	b.WriteString(statusLabel)
	if !prior.At.IsZero() {
		b.WriteString(" at ")
		b.WriteString(prior.At.UTC().Format(time.RFC3339))
	}
	if summary := strings.TrimSpace(prior.Summary); summary != "" {
		b.WriteString(" (")
		b.WriteString(summary)
		b.WriteString(")")
	}
	return b.String(), activity == "completed"
}

// ResumePromptForPriorStatus returns a status-aware standalone resume prompt
// for a task_flag harness when resuming with no explicit task (ptone/scion#8900)
// and both home and workspace persisted.
// When prior is nil or has no activity, it returns DefaultResumePrompt.
func ResumePromptForPriorStatus(prior *api.PriorStatus) string {
	return ResumePromptFor(prior, ResumePersistence{HomePreserved: true, WorkspacePreserved: true})
}

// ResumePromptFor returns a status-aware standalone resume prompt for a
// task_flag harness parameterized by which parts of the agent's state
// persisted across suspension (ptone/scion#5456, ptone/scion#10922).
func ResumePromptFor(prior *api.PriorStatus, p ResumePersistence) string {
	notice := SuspendResetNotice(p)
	prefix := "Resumed session from suspension. "
	if !p.HomePreserved {
		prefix = "Resumed from suspension (fresh harness session). "
	}
	clause, completed := formatPriorStatusClause(prior)
	if clause == "" {
		return prefix + notice + " Continue your previous task. Check for pending work or new messages."
	}
	if completed {
		return prefix + notice + " " + clause + ". Check for new messages; do not repeat completed work."
	}
	return prefix + notice + " " + clause + ". Check for pending work or new messages."
}

// WakeResumeInstruction returns the resume instruction appended after the
// waking message(s) when a suspended agent is woken by an incoming message
// and both home and workspace persisted.
func WakeResumeInstruction(prior *api.PriorStatus) string {
	return WakeResumeInstructionFor(prior, ResumePersistence{HomePreserved: true, WorkspacePreserved: true})
}

// WakeResumeInstructionFor returns the resume instruction appended after the
// waking message(s) when a suspended agent is woken by an incoming message,
// parameterized by which parts of the agent's state persisted across
// suspension (ptone/scion#5456, ptone/scion#10922).
func WakeResumeInstructionFor(prior *api.PriorStatus, p ResumePersistence) string {
	notice := SuspendResetNotice(p)
	prefix := "Resumed session after suspension to handle the message above. "
	if !p.HomePreserved {
		prefix = "Resumed after suspension (fresh harness session) to handle the message above. "
	}
	clause, completed := formatPriorStatusClause(prior)
	if clause == "" {
		return prefix + notice + " Respond to the message first, then check for other pending work."
	}
	if completed {
		return prefix + notice + " " + clause + ". Respond to the message first; do not repeat completed work."
	}
	return prefix + notice + " " + clause + ". Respond to the message first, then check for other pending work."
}

// ErrHermesTaskStartUnsupported is returned when starting the Hermes harness
// with an initial task/prompt and no command.task_flag configured.
// hermes-agent 0.19.0's `hermes chat` has no interactive initial-prompt CLI
// flag or positional prompt argument (-q/--query is single-query
// non-interactive), so passing a task on argv would exit 2 with
// `unrecognized arguments`.
var ErrHermesTaskStartUnsupported = errors.New(
	"hermes harness does not support starting with an initial task (hermes chat 0.19.0 has no interactive prompt CLI flag); start without a task and send the prompt with 'scion message'",
)

// ErrHermesResumeWithTaskUnsupported is returned when resuming the Hermes
// harness with a prompt and no command.task_flag configured.
// hermes-agent 0.19.0's `hermes chat -c` treats a trailing positional token
// as a session name (or exits 2 after --model) rather than a prompt.
var ErrHermesResumeWithTaskUnsupported = errors.New(
	"hermes harness does not support resuming with a prompt (hermes chat 0.19.0 has no interactive prompt CLI flag); resume without a prompt and send follow-up instructions with 'scion message'",
)

// validateContainerScriptCommand validates start/resume inputs for a
// container-script harness config entry before container creation.
func validateContainerScriptCommand(entry config.HarnessConfigEntry, task string, resume bool) error {
	if task == "" {
		return nil
	}
	// Hard-coded for hermes until upstream hermes-agent gains an interactive
	// initial-prompt CLI flag (allowing command.task_flag to be set in
	// harnesses/hermes/config.yaml) or Scion adds a generic post-ready task
	// delivery mechanism (ptone/scion#10085); remove this branch once either
	// lands.
	if entry.Harness == "hermes" && (entry.Command == nil || strings.TrimSpace(entry.Command.TaskFlag) == "") {
		if resume {
			return ErrHermesResumeWithTaskUnsupported
		}
		return ErrHermesTaskStartUnsupported
	}
	return nil
}

func (c *ContainerScriptHarness) validateCommand(task string, resume bool, _ []string) error {
	return validateContainerScriptCommand(c.entry, task, resume)
}

func (c *ContainerScriptHarness) supportsModelFlag() bool {
	// OpenCode 2.x reads its model from opencode.json (written by provision.py
	// from SCION_MODEL) and rejects a top-level --model flag on the TUI CLI.
	return c.entry.Harness != "opencode"
}

// GetCommand builds the harness CLI invocation from the declarative
// command spec. Falls back to baseArgs alone if no command is declared.
//
// AgentManager.Start owns resume-prompt selection (including deferring the
// instruction on message-triggered wakes), so GetCommand does not inject a
// synthetic prompt when resume is true and task is empty.
//
// The resume_flag string is split on whitespace, so a multi-token flag like
// "resume --last" becomes two argv entries. Single-token flags like "--continue"
// are unaffected.
func (c *ContainerScriptHarness) GetCommand(task string, resume bool, baseArgs []string) []string {
	cmd := c.entry.Command
	if cmd == nil {
		args := append([]string{}, baseArgs...)
		if task != "" {
			args = append(args, task)
		}
		return args
	}

	resumeTokens := []string{}
	if resume && cmd.ResumeFlag != "" {
		resumeTokens = strings.Fields(cmd.ResumeFlag)
	}

	args := append([]string{}, cmd.Base...)
	args = append(args, resumeTokens...)
	args = append(args, baseArgs...)

	if task != "" {
		switch cmd.TaskPosition {
		case "before_base_args":
			// place task and flag before baseArgs (rebuild)
			pre := append([]string{}, cmd.Base...)
			pre = append(pre, resumeTokens...)
			if cmd.TaskFlag != "" {
				pre = append(pre, cmd.TaskFlag, task)
			} else {
				pre = append(pre, task)
			}
			args = append(pre, baseArgs...)
		default: // after_base_args (default) and "positional"
			if cmd.TaskFlag != "" {
				args = append(args, cmd.TaskFlag, task)
			} else {
				args = append(args, task)
			}
		}
	}

	if prompt := c.readSystemPrompt(); prompt != "" {
		args = append(args, cmd.SystemPromptFlag, prompt)
	}

	return args
}

// maxSystemPromptFileBytes bounds a system prompt file read from the agent
// home.
const maxSystemPromptFileBytes = 4 << 20

// readSystemPrompt returns the system prompt content if SystemPromptFlag is
// configured and a staged or native system prompt file exists on disk. Returns
// empty string if no system prompt is available (not an error — the agent may
// simply have no system prompt configured).
func (c *ContainerScriptHarness) readSystemPrompt() string {
	if c.entry.Command == nil || c.entry.Command.SystemPromptFlag == "" {
		return ""
	}
	if c.agentHome == "" {
		return ""
	}

	// Prefer the staged input written by InjectSystemPrompt; fall back to the
	// harness-native location (e.g. .claude/system-prompt.md) which may exist
	// on resume when the staged inputs directory has been cleaned up.
	//
	// The agent can change its home, so each file is read without following
	// a symbolic link at any component or at the file (agenthome.ReadFileAt);
	// a refused file is skipped with a warning naming its home-relative path.
	paths := []string{path.Join(inputsRel, "system-prompt.md")}
	if c.entry.SystemPromptFile != "" {
		paths = append(paths, c.entry.SystemPromptFile)
	}

	for _, p := range paths {
		data, err := agenthome.ReadFileAt(c.agentHome, p, maxSystemPromptFileBytes)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("Ignoring a system prompt file that is not a plain regular file inside the agent home (a symbolic link, hard link or special file is refused)", "file", p)
			}
			continue
		}
		// A placeholder-only file (the default template's, staged by an
		// agent provisioned before provisioning dropped it) is no prompt.
		// Inline content that is literally the placeholder is dropped here
		// too, an accepted edge.
		if config.IsPlaceholderSystemPrompt(data) {
			continue
		}
		return strings.TrimSpace(string(data))
	}
	return ""
}

// GetEnv returns the templated env for the harness.
func (c *ContainerScriptHarness) GetEnv(agentName, agentHome, unixUsername string) map[string]string {
	return buildHarnessTemplateEnv(c.entry.EnvTemplate, agentName, agentHome, unixUsername)
}

// buildHarnessTemplateEnv expands env_template entries while enforcing the
// harness-config SCION_* policy: reserved SCION_* keys are dropped, and
// grandfathered LegacyHarnessHints keys are rewritten to their HARNESS_HINT_*
// names unless the explicit hint key is already declared. SCION_AGENT_NAME is
// always set authoritatively by the harness.
func buildHarnessTemplateEnv(envTemplate map[string]string, agentName, agentHome, unixUsername string) map[string]string {
	out := map[string]string{
		"SCION_AGENT_NAME": agentName,
	}
	for k, v := range envTemplate {
		if !envpolicy.ValidEnvName(k) {
			continue
		}
		effectiveKey, disp := envpolicy.ClassifyHarnessConfigEnvKey(k)
		switch disp {
		case envpolicy.HarnessConfigKeyRefuse:
			if config.IsReservedLifecycleEnvKey(k) {
				slog.Warn("ignoring reserved lifecycle environment variable in harness-config", "key", k)
			}
			continue
		case envpolicy.HarnessConfigKeyRewrite:
			if _, explicit := envTemplate[effectiveKey]; explicit {
				continue
			}
			out[effectiveKey] = expandEnvTemplate(v, agentName, agentHome, unixUsername)
		default:
			out[effectiveKey] = expandEnvTemplate(v, agentName, agentHome, unixUsername)
		}
	}
	return out
}

// GetTelemetryEnv returns harness-specific telemetry env vars.
// Container-script harnesses do not currently configure native telemetry env
// from Go; the script writes telemetry files into the container.
func (c *ContainerScriptHarness) GetTelemetryEnv() map[string]string { return nil }

// InjectAgentInstructions stages instruction content under
// agent_home/.scion/harness/inputs/instructions.md. The container-side
// pre-start script copies it to the harness-native location declared in
// config.yaml (instructions_file).
func (c *ContainerScriptHarness) InjectAgentInstructions(agentHome string, content []byte) error {
	return stageInputFileInHome(agentHome, "instructions.md", content)
}

// InjectSystemPrompt stages system-prompt content under
// agent_home/.scion/harness/inputs/system-prompt.md. The container-side script
// honors system_prompt_mode (native | prepend_to_instructions | none).
func (c *ContainerScriptHarness) InjectSystemPrompt(agentHome string, content []byte) error {
	return stageInputFileInHome(agentHome, "system-prompt.md", content)
}

// adcContainerPath is where ResolveAuth maps the GCP ADC file
// (GOOGLE_APPLICATION_CREDENTIALS / AuthConfig.GoogleAppCredentials), and
// googleAppCredentialsField is the required_files field that names it.
const (
	adcContainerPath          = "~/.config/gcloud/application_default_credentials.json"
	googleAppCredentialsField = "GoogleAppCredentials"
)

// resolveAuthSynthesisedKeys lists the environment keys ResolveAuth itself
// synthesises into resolved.EnvVars (beyond auth.EnvVars). It must change
// together with ResolveAuth; TestResolveAuthSynthesisedKeysAreRestorable
// enforces that every key ResolveAuth produces is accepted by
// RestorableSecretName.
var resolveAuthSynthesisedKeys = []string{
	"SCION_HARNESS_SELECTED_AUTH",
	"GOOGLE_CLOUD_PROJECT",
	"GOOGLE_CLOUD_REGION",
	"GOOGLE_CLOUD_LOCATION",
}

// ResolveAuth returns a container-side auth plan: env candidates flow as files
// under .scion/harness/secrets/, and any harness-native file mappings declared
// in config_dir-bound auth metadata are surfaced to the runtime so the
// container can mount them. Final harness-native auth selection happens in the
// pre-start script.
func (c *ContainerScriptHarness) ResolveAuth(auth api.AuthConfig) (*api.ResolvedAuth, error) {
	resolved := &api.ResolvedAuth{
		Method:  "container-script",
		EnvVars: map[string]string{},
	}

	// Pass through non-secret discovery values so the script and broker can
	// use them. SCION_HARNESS_AUTH_CANDIDATES is a manifest-style hint.
	// The no-auth sentinel is not an auth type; never forward it.
	if auth.SelectedType != "" && !IsNoAuthType(auth.SelectedType) {
		resolved.EnvVars["SCION_HARNESS_SELECTED_AUTH"] = auth.SelectedType
	}

	// Forward GCP shared fields that have multi-source fallback resolution.
	if auth.GoogleCloudProject != "" {
		resolved.EnvVars["GOOGLE_CLOUD_PROJECT"] = auth.GoogleCloudProject
	}
	if auth.GoogleCloudRegion != "" {
		resolved.EnvVars["GOOGLE_CLOUD_REGION"] = auth.GoogleCloudRegion
		resolved.EnvVars["GOOGLE_CLOUD_LOCATION"] = auth.GoogleCloudRegion
	}

	// Forward all config-driven auth env vars gathered from harness config
	// metadata (auth.types[*].required_env).
	for k, v := range auth.EnvVars {
		if _, exists := resolved.EnvVars[k]; !exists {
			resolved.EnvVars[k] = v
		}
	}

	// GCP ADC file (first-class GCP shared field)
	if auth.GoogleAppCredentials != "" {
		resolved.Files = append(resolved.Files, api.FileMapping{
			SourcePath:    auth.GoogleAppCredentials,
			ContainerPath: adcContainerPath,
		})
	}

	// Forward config-driven file credentials. The Files map uses field names
	// as keys (e.g. "ClaudeAuthFile") and host paths as values. We map the
	// field names to their container target paths using the harness config's
	// required_files entries. A seen set keyed by Field prevents duplicate
	// mappings when the same field appears in multiple auth types.
	//
	// When a specific auth type is selected, only gather file mappings for
	// that type. In auto-detect mode (SelectedType empty), gather from all
	// types and let the provisioner script decide.
	if c.entry.Auth != nil {
		seenFields := make(map[string]struct{})
		typesToProcess := c.entry.Auth.Types
		if auth.SelectedType != "" {
			if selectedType, ok := c.entry.Auth.Types[auth.SelectedType]; ok {
				typesToProcess = map[string]config.HarnessAuthTypeMetadata{
					auth.SelectedType: selectedType,
				}
			}
			// If the selected type isn't in the map, typesToProcess stays as
			// all types (graceful fallback for unrecognized selections).
		}
		for _, authType := range typesToProcess {
			for _, rf := range authType.RequiredFiles {
				if rf.Field == "" || rf.TargetSuffix == "" {
					continue
				}
				if _, dup := seenFields[rf.Field]; dup {
					continue
				}
				seenFields[rf.Field] = struct{}{}
				hostPath := auth.Files[rf.Field]
				if hostPath == "" {
					continue
				}
				// Normalize TargetSuffix to ensure it starts with "/" before
				// prepending "~" (e.g. ".claude/foo" → "~/.claude/foo").
				suffix := rf.TargetSuffix
				if !strings.HasPrefix(suffix, "/") {
					suffix = "/" + suffix
				}
				containerPath := "~" + suffix
				resolved.Files = append(resolved.Files, api.FileMapping{
					SourcePath:    hostPath,
					ContainerPath: containerPath,
				})
			}
		}
	}

	// The auth_candidates manifest written during Provision() captures the full
	// candidate set for the script. ResolveAuth provides the env/file material
	// the runtime needs to project secrets into the container.
	return resolved, nil
}

// DeclaredAuthEnvKeys returns every env key a harness-config's auth metadata
// lists, for any auth type: required_env any_of keys, required_files
// alternative_env_keys and autodetect env keys. Returns nil when authMeta is
// nil or declares no env keys.
func DeclaredAuthEnvKeys(authMeta *config.HarnessAuthMetadata) map[string]struct{} {
	if authMeta == nil {
		return nil
	}
	keys := make(map[string]struct{})
	for _, authType := range authMeta.Types {
		for _, req := range authType.RequiredEnv {
			for _, k := range req.AnyOf {
				keys[k] = struct{}{}
			}
		}
		for _, req := range authType.RequiredFiles {
			for _, k := range req.AlternativeEnvKeys {
				keys[k] = struct{}{}
			}
		}
	}
	for k := range authMeta.Autodetect.Env {
		keys[k] = struct{}{}
	}
	if len(keys) == 0 {
		return nil
	}
	return keys
}

// RestorableSecretName reports whether name is a secret this harness-config
// revision could itself stage, so a record from an earlier revision of the
// same config may restore it.
func (c *ContainerScriptHarness) RestorableSecretName(name string) bool {
	if c == nil || !isSafeEnvName(name) {
		return false
	}
	if slices.Contains(resolveAuthSynthesisedKeys, name) {
		return true
	}
	if c.entry.Auth == nil {
		return false
	}
	if c.isRequiredFileSecret(name) {
		return true
	}
	_, ok := DeclaredAuthEnvKeys(c.entry.Auth)[name]
	return ok
}

// ProvisionManifest is the JSON payload written to
// agent_home/.scion/harness/manifest.json and read by the container-side
// provisioner script.
type ProvisionManifest struct {
	SchemaVersion    int                       `json:"schema_version"`
	Command          string                    `json:"command"`
	AgentName        string                    `json:"agent_name"`
	AgentHome        string                    `json:"agent_home"`
	AgentWorkspace   string                    `json:"agent_workspace"`
	HarnessBundleDir string                    `json:"harness_bundle_dir"`
	HarnessConfig    config.HarnessConfigEntry `json:"harness_config"`
	Inputs           ProvisionInputs           `json:"inputs"`
	Outputs          ProvisionOutputs          `json:"outputs"`
	Platform         ProvisionPlatform         `json:"platform"`
}

type ProvisionInputs struct {
	Instructions   string `json:"instructions,omitempty"`
	SystemPrompt   string `json:"system_prompt,omitempty"`
	Telemetry      string `json:"telemetry,omitempty"`
	AuthCandidates string `json:"auth_candidates,omitempty"`
	MCPServers     string `json:"mcp_servers,omitempty"`
	ResolvedSkills string `json:"resolved_skills,omitempty"`
	// AgentPlugins is the staged Agent Plugins index (inputs/plugins.json),
	// present only when the control plane staged plugins for this start.
	AgentPlugins string `json:"agent_plugins,omitempty"`
}

type ProvisionOutputs struct {
	Env          string `json:"env"`
	ResolvedAuth string `json:"resolved_auth"`
	Status       string `json:"status,omitempty"`
}

type ProvisionPlatform struct {
	GOOS   string `json:"goos,omitempty"`
	GOARCH string `json:"goarch,omitempty"`
}

// Provision stages the container bundle into the agent home. It does not
// execute provision.py. The bundle layout matches the design doc:
//
//	agent_home/.scion/harness/
//	  config.yaml
//	  provision.py
//	  manifest.json
//	  inputs/...
//	  outputs/  (writable by the script)
//	  secrets/  (populated by runtime secret projection)
//	agent_home/.scion/hooks/pre-start.d/20-harness-provision  (trusted wrapper)
//
// Every write is confined to the agent home (pkg/agenthome), through one
// handle opened on the home: a link at a staged file is replaced, never
// written through, and a linked directory component is refused.
func (c *ContainerScriptHarness) Provision(ctx context.Context, agentName, agentDir, agentHome, agentWorkspace string) error {
	c.agentHome = agentHome
	bundleHostPath := filepath.Join(agentHome, ".scion", "harness")
	bundleContainerPath := containerBundlePath(agentHome)

	home, err := agenthome.OpenCreate(agentHome, 0755)
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()

	for _, sub := range []string{"", "inputs", "outputs", "secrets"} {
		if err := home.MkdirAll(path.Join(bundleRel, sub), 0755); err != nil {
			return fmt.Errorf("create bundle dir %q: %w", sub, err)
		}
	}

	// Every file below is read from the harness-config directory without
	// following a symbolic link (openHarnessConfigDir).
	cfgDir, err := openHarnessConfigDir(c.configDirPath)
	if err != nil {
		return err
	}
	defer func() { _ = cfgDir.Close() }()

	// Copy config.yaml from the harness-config root into the bundle.
	if found, err := copyHarnessConfigFile(cfgDir, "config.yaml", home, path.Join(bundleRel, "config.yaml"), 0644); err != nil || !found {
		if err == nil {
			err = errors.New("harness-config file config.yaml does not exist")
		}
		return fmt.Errorf("stage config.yaml: %w", err)
	}

	// Copy provision.py if present in the harness-config dir.
	if _, err := copyHarnessConfigFile(cfgDir, "provision.py", home, path.Join(bundleRel, "provision.py"), 0755); err != nil {
		return fmt.Errorf("stage provision.py: %w", err)
	}

	// Stage capture_auth.py and capture-auth-config.json into the bundle.
	if err := stageCaptureAuthAssets(home, cfgDir, c.entry.Auth); err != nil {
		return fmt.Errorf("stage capture-auth assets: %w", err)
	}

	// Copy dialect.yaml if present.
	if _, err := copyHarnessConfigFile(cfgDir, "dialect.yaml", home, path.Join(bundleRel, "dialect.yaml"), 0644); err != nil {
		return fmt.Errorf("stage dialect.yaml: %w", err)
	}

	// Stage scion_harness.py next to provision.py so the in-container script
	// can import it. The lib mode (vendored | injected) determines the source.
	if err := c.stageHarnessLib(home, cfgDir); err != nil {
		return err
	}

	manifest := ProvisionManifest{
		SchemaVersion:    1,
		Command:          "provision",
		AgentName:        agentName,
		AgentHome:        agentHome,
		AgentWorkspace:   agentWorkspace,
		HarnessBundleDir: bundleContainerPath,
		HarnessConfig:    c.entry,
		Inputs:           ProvisionInputs{},
		Outputs: ProvisionOutputs{
			Env:          filepath.Join(bundleContainerPath, "outputs", "env.json"),
			ResolvedAuth: filepath.Join(bundleContainerPath, "outputs", "resolved-auth.json"),
			Status:       filepath.Join(bundleContainerPath, "outputs", "status.json"),
		},
		Platform: ProvisionPlatform{GOOS: "linux", GOARCH: "amd64"},
	}

	// Reflect already-staged inputs in the manifest so the script can find them.
	if fileExistsHelper(filepath.Join(bundleHostPath, "inputs", "instructions.md")) {
		manifest.Inputs.Instructions = filepath.Join(bundleContainerPath, "inputs", "instructions.md")
	}
	if fileExistsHelper(filepath.Join(bundleHostPath, "inputs", "system-prompt.md")) {
		manifest.Inputs.SystemPrompt = filepath.Join(bundleContainerPath, "inputs", "system-prompt.md")
	}
	if fileExistsHelper(filepath.Join(bundleHostPath, "inputs", "telemetry.json")) {
		manifest.Inputs.Telemetry = filepath.Join(bundleContainerPath, "inputs", "telemetry.json")
	}
	if fileExistsHelper(filepath.Join(bundleHostPath, "inputs", "auth-candidates.json")) {
		manifest.Inputs.AuthCandidates = filepath.Join(bundleContainerPath, "inputs", "auth-candidates.json")
	}
	if fileExistsHelper(filepath.Join(bundleHostPath, "inputs", "mcp-servers.json")) {
		manifest.Inputs.MCPServers = filepath.Join(bundleContainerPath, "inputs", "mcp-servers.json")
	}
	if fileExistsHelper(filepath.Join(bundleHostPath, "inputs", "resolved-skills.json")) {
		manifest.Inputs.ResolvedSkills = filepath.Join(bundleContainerPath, "inputs", "resolved-skills.json")
	}
	if fileExistsHelper(filepath.Join(bundleHostPath, "inputs", "plugins.json")) {
		manifest.Inputs.AgentPlugins = filepath.Join(bundleContainerPath, "inputs", "plugins.json")
	}

	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal manifest: %w", err)
	}
	if err := home.WriteFile(manifestRel, manifestData, 0644); err != nil {
		return fmt.Errorf("write manifest.json: %w", err)
	}

	if err := writeHookWrapper(home, bundleContainerPath); err != nil {
		return fmt.Errorf("stage lifecycle hook wrapper: %w", err)
	}
	return nil
}

// SetManifestAgentWorkspace records containerWorkspace as agent_workspace in
// the manifest staged under agentHome. The provisioner runs inside the
// container, where the workspace is mounted at a container path (for example
// /repo-root/<relative path> for a worktree under the repo root) rather than
// at the host path Provision receives, so Start calls this once the
// container-side workspace is known. A missing manifest (no container-script
// bundle staged) is not an error. The manifest is read and rewritten
// confined to the agent home (pkg/agenthome): a link at the manifest or at a
// directory component is not followed.
func SetManifestAgentWorkspace(agentHome, containerWorkspace string) error {
	home, err := agenthome.Open(agentHome)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()
	data, err := home.ReadFile(manifestRel, maxManifestSize)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read manifest.json: %w", err)
	}
	var manifest ProvisionManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("parse manifest.json: %w", err)
	}
	manifest.AgentWorkspace = containerWorkspace
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal manifest: %w", err)
	}
	if err := home.WriteFile(manifestRel, manifestData, 0644); err != nil {
		return fmt.Errorf("write manifest.json: %w", err)
	}
	return nil
}

// ApplyAuthSettings stages resolved auth metadata into
// agent_home/.scion/harness/inputs/auth-candidates.json so the container-side
// script can finalize harness-native auth selection on every start/resume.
//
// For env-based credentials, the secret value is also written to
// agent_home/.scion/harness/secrets/<NAME> (mode 0600) and the path is recorded
// in the candidates file under env_secret_files. Scripts that need the actual
// value (e.g. Codex writes its API key into .codex/auth.json) read the file
// because sciontool harness provision strips secret env vars from the script's
// process environment for containment.
//
// For file-based credentials declared in required_files (e.g. auth-file mode),
// the file content is read from the host SourcePath and staged as a secret file
// under agent_home/.scion/harness/secrets/<NAME> (mode 0600). The path is
// recorded in file_secret_files in auth-candidates.json so the container-side
// script can write a fresh writable copy. The FileMapping is removed from
// resolved.Files so the runtime does not bind-mount the file read-only.
//
// Every write is confined to the agent home (pkg/agenthome), through one
// handle opened on the home: a link at a staged file is replaced, never
// written through, and a linked directory component is refused.
func (c *ContainerScriptHarness) ApplyAuthSettings(agentHome string, resolved *api.ResolvedAuth) error {
	c.freshResolutionSatisfiedAuth = false
	if resolved == nil {
		return nil
	}

	home, err := agenthome.OpenCreate(agentHome, 0755)
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()

	// Prefer the resolved auth's selected type (staged as
	// SCION_HARNESS_SELECTED_AUTH by ResolveAuth) over harness config
	// metadata (c.entry.AuthSelectedType). Compute this before staging env
	// secrets so non-secret AWS region env vars (AWS_REGION /
	// AWS_DEFAULT_REGION) are not staged as 0600 secret files when a
	// non-Bedrock auth method is active.
	explicitType := selectedAuthType(c.entry.AuthSelectedType, resolved)
	existingEnvSecrets, existingFileSecrets := c.recordedSecretFiles(agentHome)

	// Omit AWS_REGION / AWS_DEFAULT_REGION from 0600 secret staging unless
	// Bedrock is selected or could still be auto-detected from a present or
	// recorded AWS_BEARER_TOKEN_BEDROCK.
	bedrockActive := explicitType == "bedrock" ||
		(explicitType == "" && (resolved.EnvVars["AWS_BEARER_TOKEN_BEDROCK"] != "" || existingEnvSecrets["AWS_BEARER_TOKEN_BEDROCK"] != ""))
	stageableEnvVars := resolved.EnvVars
	if !bedrockActive && (resolved.EnvVars["AWS_REGION"] != "" || resolved.EnvVars["AWS_DEFAULT_REGION"] != "") {
		stageableEnvVars = make(map[string]string, len(resolved.EnvVars))
		for k, v := range resolved.EnvVars {
			if k == "AWS_REGION" || k == "AWS_DEFAULT_REGION" {
				continue
			}
			stageableEnvVars[k] = v
		}
	}

	envSecretFiles, err := c.stageEnvSecretFiles(home, stageableEnvVars)
	if err != nil {
		return err
	}

	fileSecretFiles, remainingFiles, err := c.stageFileSecretFiles(home, resolved.Files)
	if err != nil {
		return err
	}

	// Carry the secret files the control plane restored from its record
	// (SetRecordedSecrets); no other file in the secrets directory is
	// considered. Recorded file-type secrets (names matching the harness
	// config's required_files) are merged when not overridden by the new
	// resolution.
	//
	// Recorded env-type secrets are merged unless the new resolution on its
	// own already satisfies an auth type; then a credential rotated or
	// switched on the control plane is not shadowed by a stale recorded one.
	// So a restart whose resolution carries only ambient, non-credential env
	// (e.g. a region var) still references the recorded credential.
	//
	// The merge is a plain assignment: a key present in both maps has the
	// same value ("$HOME/.scion/harness/secrets/<NAME>"), and that file
	// already holds the new resolution's value because stageEnvSecretFiles
	// wrote it over the restored one, so the new value wins either way.
	c.freshResolutionSatisfiedAuth = c.resolutionSatisfiesAuthType(explicitType, stageableEnvVars, envSecretFiles, fileSecretFiles, resolved.Files)
	if !c.freshResolutionSatisfiedAuth {
		for k, v := range existingEnvSecrets {
			envSecretFiles[k] = v
		}
	}
	for k, v := range existingFileSecrets {
		if _, exists := fileSecretFiles[k]; !exists {
			fileSecretFiles[k] = v
		}
	}

	// Record which staged secret files auth-candidates.json references, for
	// the control plane's record.
	c.stagedSecretNames = c.stagedSecretNames[:0]
	for _, m := range []map[string]string{envSecretFiles, fileSecretFiles} {
		for name, p := range m {
			if p == "$HOME/.scion/harness/secrets/"+name {
				c.stagedSecretNames = append(c.stagedSecretNames, name)
			}
		}
	}
	sort.Strings(c.stagedSecretNames)

	// Remove staged-as-secret FileMappings from resolved so the runtime does
	// not also bind-mount them (which would create a read-only overlay that
	// prevents the container-side script from writing the file).
	resolved.Files = remainingFiles

	payload := map[string]interface{}{
		"schema_version":    1,
		"explicit_type":     explicitType,
		"resolved_method":   resolved.Method,
		"env_vars":          sortedKeys(stageableEnvVars),
		"env_secret_files":  envSecretFiles,
		"file_secret_files": fileSecretFiles,
		"files":             fileMappingsToJSON(resolved.Files),
	}
	if len(c.preserveIfNewerFiles) > 0 {
		payload["preserve_if_newer_files"] = c.preserveIfNewerFiles
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal auth candidates: %w", err)
	}
	return stageInputFile(home, "auth-candidates.json", data)
}

// selectedAuthType returns the explicitly selected auth type for
// auth-candidates.json: SCION_HARNESS_SELECTED_AUTH from the resolution when
// it is a real auth type, else the harness-config's AuthSelectedType, else "".
// Harness implementation names and the no-auth sentinel are never returned.
func selectedAuthType(configured string, resolved *api.ResolvedAuth) string {
	explicitType := configured
	if IsNoAuthType(explicitType) || IsHarnessImplementationName(explicitType) {
		explicitType = ""
	}
	if resolved != nil {
		if st := resolved.EnvVars["SCION_HARNESS_SELECTED_AUTH"]; st != "" && !IsHarnessImplementationName(st) && !IsNoAuthType(st) {
			explicitType = st
		}
	}
	return explicitType
}

// resolutionSatisfiesAuthType reports whether the current resolution alone
// (its env vars, the env/file secrets staged from it and its file mappings,
// before anything is carried from the control plane's record) satisfies an
// auth type declared in the harness-config: the explicitly selected type
// when there is one, else any declared type.
//
// A type is satisfied when it declares at least one requirement, every
// required_env group has a non-empty key in the resolution, and every
// required_files entry is covered by requiredFileResolved.
//
// skipped_when_gcp_service_account_assigned is not honoured: an attached
// service account (project and region, no credential file) is not treated
// as satisfying vertex-ai, so a recorded credential is still carried. This
// matches the first start, where the same inputs (the credential, which is
// why it was recorded, plus project and region) select the credential
// method in the provisioners' selection order.
func (c *ContainerScriptHarness) resolutionSatisfiesAuthType(selected string, envVars map[string]string, envSecretFiles, fileSecretFiles map[string]string, files []api.FileMapping) bool {
	if c.entry.Auth == nil || len(c.entry.Auth.Types) == 0 {
		return false
	}
	hasEnv := func(k string) bool {
		if _, ok := envSecretFiles[k]; ok {
			return true
		}
		return envVars[k] != ""
	}
	satisfied := func(t api.HarnessAuthTypeMetadata) bool {
		if len(t.RequiredEnv) == 0 && len(t.RequiredFiles) == 0 {
			return false
		}
		for _, group := range t.RequiredEnv {
			ok := false
			for _, k := range group.AnyOf {
				if hasEnv(k) {
					ok = true
					break
				}
			}
			if !ok {
				return false
			}
		}
		for _, rf := range t.RequiredFiles {
			if !requiredFileResolved(rf, fileSecretFiles, files, hasEnv) {
				return false
			}
		}
		return true
	}
	if selected != "" {
		t, ok := c.entry.Auth.Types[selected]
		return ok && satisfied(t)
	}
	for _, t := range c.entry.Auth.Types {
		if satisfied(t) {
			return true
		}
	}
	return false
}

// requiredFileResolved reports whether the resolution covers required file
// rf: it was staged as a file secret, one of the resolution's file mappings
// targets it (its target_suffix, or for the GoogleAppCredentials field the
// ADC path ResolveAuth maps GOOGLE_APPLICATION_CREDENTIALS to), or one of its
// alternative_env_keys is set.
func requiredFileResolved(rf api.HarnessAuthFileRequirement, fileSecretFiles map[string]string, files []api.FileMapping, hasEnv func(string) bool) bool {
	if _, ok := fileSecretFiles[rf.Name]; ok {
		return true
	}
	suffix := strings.TrimRight(rf.TargetSuffix, "/")
	if suffix != "" && !strings.HasPrefix(suffix, "/") {
		suffix = "/" + suffix
	}
	for _, f := range files {
		cp := strings.TrimRight(f.ContainerPath, "/")
		if suffix != "" && strings.HasSuffix(cp, suffix) {
			return true
		}
		if rf.Field == googleAppCredentialsField && cp == adcContainerPath {
			return true
		}
	}
	for _, k := range rf.AlternativeEnvKeys {
		if hasEnv(k) {
			return true
		}
	}
	return false
}

// IsHarnessImplementationName returns true if s is a known harness
// implementation or method name rather than a valid auth type. These
// values can leak into SCION_HARNESS_SELECTED_AUTH via data-corruption
// bugs and must never be used as an auth type or explicit_type.
//
// The list covers both Implementation values ("container-script",
// "generic") and Method values ("container-script", "passthrough"),
// plus the legacy "builtin" provisioner type.
func IsHarnessImplementationName(s string) bool {
	switch s {
	case "container-script", "generic", "builtin", "passthrough":
		return true
	}
	return false
}

// stageFileSecretFiles reads the content of each FileMapping whose ContainerPath
// matches a required_files declaration in the harness config, writes it to
// agent_home/.scion/harness/secrets/<NAME> (mode 0600), and returns:
//   - fileSecretFiles: map of name -> "$HOME/.scion/harness/secrets/<NAME>" for
//     the staged secrets (to be written into file_secret_files in auth-candidates.json)
//   - remainingFiles: the FileMappings that were NOT staged as secrets and should
//     still be passed to the runtime for bind-mounting
//
// This prevents read-only bind-mounts for credential files that the container-side
// provisioner script needs to write (e.g. Codex auth.json).
func (c *ContainerScriptHarness) stageFileSecretFiles(home *agenthome.Home, files []api.FileMapping) (map[string]string, []api.FileMapping, error) {
	fileSecretFiles := map[string]string{}
	if len(files) == 0 || c.entry.Auth == nil {
		return fileSecretFiles, files, nil
	}

	// Build a lookup from container path suffix → credential name using the
	// harness config's required_files declarations.
	type fileReq struct {
		name         string
		targetSuffix string
	}
	var reqs []fileReq
	for _, authType := range c.entry.Auth.Types {
		for _, rf := range authType.RequiredFiles {
			if rf.Name == "" || rf.TargetSuffix == "" {
				continue
			}
			reqs = append(reqs, fileReq{name: rf.Name, targetSuffix: rf.TargetSuffix})
		}
	}
	if len(reqs) == 0 {
		return fileSecretFiles, files, nil
	}

	// Normalize a container path by expanding ~ to $HOME and stripping trailing
	// slashes so comparison is consistent. Absolute paths (e.g.
	// /home/scion/.codex/auth.json) are returned unchanged; tilde paths are
	// expanded to $HOME/... form.
	normalize := func(p string) string {
		p = strings.TrimRight(p, "/")
		if strings.HasPrefix(p, "~/") {
			p = "$HOME/" + p[2:]
		}
		return p
	}

	dirCreated := false

	var remaining []api.FileMapping
	for _, f := range files {
		normCP := normalize(f.ContainerPath)

		// Find a matching required_file entry by container path suffix.
		// Use HasSuffix so that both tilde paths (~/.codex/auth.json →
		// $HOME/.codex/auth.json) and absolute paths
		// (/home/scion/.codex/auth.json) match the same suffix declaration.
		var matchedName string
		for _, req := range reqs {
			suffix := strings.TrimRight(req.targetSuffix, "/")
			if !strings.HasPrefix(suffix, "/") {
				suffix = "/" + suffix
			}
			if strings.HasSuffix(normCP, suffix) {
				matchedName = req.name
				break
			}
		}

		if matchedName == "" || !isSafeEnvName(matchedName) {
			// Not a declared file credential or unsafe name — keep as bind-mount.
			remaining = append(remaining, f)
			continue
		}

		if f.SourcePath == "" {
			// Broker mode: file content is staged via SCION_STAGED_SECRETS
			// (stagedsecrets.Write), so there is no host-side source path.
			// Record the container target path in file_secret_files so the
			// container-side provisioner script can locate the file.
			fileSecretFiles[matchedName] = normCP
			continue
		}

		content, err := os.ReadFile(f.SourcePath)
		if err != nil {
			return nil, nil, fmt.Errorf("read credential file %s (%s): %w", matchedName, f.SourcePath, err)
		}

		if !dirCreated {
			if err := home.MkdirAll(secretsRel, 0700); err != nil {
				return nil, nil, fmt.Errorf("create secrets dir: %w", err)
			}
			dirCreated = true
		}

		if err := home.WriteFile(path.Join(secretsRel, matchedName), content, 0600); err != nil {
			return nil, nil, fmt.Errorf("write file secret %s: %w", matchedName, err)
		}
		fileSecretFiles[matchedName] = "$HOME/.scion/harness/secrets/" + matchedName
		// Do NOT add to remaining — this file is now staged as a secret and
		// must not be bind-mounted.
	}

	return fileSecretFiles, remaining, nil
}

// stageEnvSecretFiles writes each non-empty env value to
// agent_home/.scion/harness/secrets/<NAME> with mode 0600 and returns a map
// of env-var name -> container-relative secret file path. The returned paths
// use the literal "$HOME/.scion/harness/secrets/<NAME>" form so they remain
// portable across host/container path layouts.
func (c *ContainerScriptHarness) stageEnvSecretFiles(home *agenthome.Home, envVars map[string]string) (map[string]string, error) {
	out := map[string]string{}
	if len(envVars) == 0 {
		return out, nil
	}
	if err := home.MkdirAll(secretsRel, 0700); err != nil {
		return nil, fmt.Errorf("create secrets dir: %w", err)
	}
	for _, name := range sortedKeys(envVars) {
		val := envVars[name]
		if val == "" {
			continue
		}
		// Defensive: only allow conventional env-var names so a hostile
		// caller cannot direct us to write outside the secrets dir.
		if !isSafeEnvName(name) {
			continue
		}
		if err := home.WriteFile(path.Join(secretsRel, name), []byte(val), 0600); err != nil {
			return nil, fmt.Errorf("write secret %s: %w", name, err)
		}
		out[name] = "$HOME/.scion/harness/secrets/" + name
	}
	return out, nil
}

// isSafeEnvName accepts conventional POSIX env-var names: a letter or
// underscore, then letters, digits, or underscores.
func isSafeEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_':
		case r >= 'A' && r <= 'Z':
		case r >= 'a' && r <= 'z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// recordedSecretFiles returns the recorded secret files (SetRecordedSecrets)
// present in the staged secrets directory as non-empty regular files, split
// into env-type and file-type (isRequiredFileSecret) maps of name to
// container path. Files that are not recorded are never returned.
func (c *ContainerScriptHarness) recordedSecretFiles(agentHome string) (map[string]string, map[string]string) {
	envSecrets := map[string]string{}
	fileSecrets := map[string]string{}
	dir := filepath.Join(agentHome, ".scion", "harness", "secrets")
	for name := range c.recordedSecrets {
		if !isSafeEnvName(name) {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || info.Mode()&os.ModeType != 0 || info.Size() == 0 {
			continue
		}
		secretPath := "$HOME/.scion/harness/secrets/" + name
		if c.isRequiredFileSecret(name) {
			fileSecrets[name] = secretPath
		} else {
			envSecrets[name] = secretPath
		}
	}
	return envSecrets, fileSecrets
}

// isRequiredFileSecret returns true if name matches a required_files
// declaration in any auth type of the harness config. These are file-type
// secrets (e.g. CODEX_AUTH, CLAUDE_AUTH) as opposed to env-type secrets.
func (c *ContainerScriptHarness) isRequiredFileSecret(name string) bool {
	if c.entry.Auth == nil {
		return false
	}
	for _, authType := range c.entry.Auth.Types {
		for _, rf := range authType.RequiredFiles {
			if rf.Name == name {
				return true
			}
		}
	}
	return false
}

// ApplyMCPSettings stages the universal mcp_servers map into
// agent_home/.scion/harness/inputs/mcp-servers.json so the container-side
// provision.py can translate it into the harness's native MCP config. Disabled
// entries are filtered out. When the map is empty/nil or every entry is
// disabled, no new file is written and any previously staged mcp-servers.json
// is removed so stale servers are not re-staged on restart.
func (c *ContainerScriptHarness) ApplyMCPSettings(agentHome string, mcpServers map[string]api.MCPServerConfig) error {
	active := make(map[string]api.MCPServerConfig, len(mcpServers))
	for name, srv := range mcpServers {
		if srv.Disabled {
			continue
		}
		active[name] = srv
	}
	if len(active) == 0 {
		return removeInputFileInHome(agentHome, "mcp-servers.json")
	}
	payload := map[string]interface{}{
		"schema_version": 1,
		"mcp_servers":    active,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal mcp servers input: %w", err)
	}
	return stageInputFileInHome(agentHome, "mcp-servers.json", data)
}

// ApplyTelemetrySettings stages telemetry config into
// agent_home/.scion/harness/inputs/telemetry.json.
func (c *ContainerScriptHarness) ApplyTelemetrySettings(agentHome string, telemetry *api.TelemetryConfig, env map[string]string) error {
	payload := map[string]interface{}{
		"schema_version": 1,
		"telemetry":      telemetry,
		"env":            env,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal telemetry input: %w", err)
	}
	return stageInputFileInHome(agentHome, "telemetry.json", data)
}

// stageInputFileInHome opens the agent home at agentHome and stages content
// as inputs/<name> (stageInputFile).
func stageInputFileInHome(agentHome, name string, content []byte) error {
	home, err := agenthome.OpenCreate(agentHome, 0755)
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()
	return stageInputFile(home, name, content)
}

// removeInputFileInHome removes agent_home/.scion/harness/inputs/<name> if it
// exists, without creating agentHome or any subdirectories when absent.
func removeInputFileInHome(agentHome, name string) error {
	home, err := agenthome.Open(agentHome)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = home.Close() }()
	return home.Remove(path.Join(inputsRel, name))
}

// stageInputFile writes content under agent_home/.scion/harness/inputs/<name>,
// confined to the home. Inputs are not secrets; mode 0644 is fine.
func stageInputFile(home *agenthome.Home, name string, content []byte) error {
	if err := home.MkdirAll(inputsRel, 0755); err != nil {
		return fmt.Errorf("create inputs dir: %w", err)
	}
	return home.WriteFile(path.Join(inputsRel, name), content, 0644)
}

// containerBundlePath returns the path the script will see inside the
// container. The container always sees the bundle at $HOME/.scion/harness;
// agentHome on the host may be split storage. Use the trailing path so that
// inside the container, paths begin from the user's home directory.
func containerBundlePath(_ string) string {
	// The container-side $HOME differs from the host-side agentHome path.
	// Provisioner scripts read the manifest from $HOME/.scion/harness, so
	// we encode that path verbatim. The wrapper is responsible for setting
	// $HOME correctly.
	return "$HOME/.scion/harness"
}

// stageHarnessLib stages scion_harness.py into the bundle directory according
// to the provisioner.lib mode declared in config.yaml.
//
//   - vendored: copy from the installed harness-config directory; hard error if
//     the file is missing (packaging bug — the author declared vendored but
//     forgot to include the file).
//   - injected (or absent): write the binary-embedded copy (legacy behavior).
//
// Both modes log the staged source and LIB_VERSION for diagnostics.
func (c *ContainerScriptHarness) stageHarnessLib(home, cfgDir *agenthome.Home) error {
	dst := path.Join(bundleRel, "scion_harness.py")
	libMode := "injected"
	if c.entry.Provisioner != nil && c.entry.Provisioner.Lib != "" {
		libMode = c.entry.Provisioner.Lib
	}

	var stagedSource string
	var staged []byte
	switch libMode {
	case "vendored":
		data, found, err := readHarnessConfigFile(cfgDir, "scion_harness.py")
		if err == nil && !found {
			src := filepath.Join(c.configDirPath, "scion_harness.py")
			return fmt.Errorf("stage scion_harness.py: provisioner.lib is %q but %s does not exist — "+
				"run 'go generate ./harnesses/' or include scion_harness.py in the harness bundle", libMode, src)
		}
		if err == nil {
			err = home.WriteFile(dst, data, 0644)
		}
		if err != nil {
			return fmt.Errorf("stage scion_harness.py (vendored): %w", err)
		}
		staged, stagedSource = data, "vendored"
	default:
		if err := home.WriteFile(dst, SharedHarnessHelperSource(), 0644); err != nil {
			return fmt.Errorf("stage scion_harness.py (injected): %w", err)
		}
		staged, stagedSource = SharedHarnessHelperSource(), "injected"
	}

	slog.Info("staged scion_harness.py", "source", stagedSource, "lib_version", parseLibVersion(string(staged)))
	return nil
}

// parseLibVersion extracts the LIB_VERSION value from scion_harness.py source.
// Returns "unknown" if the marker is not found.
func parseLibVersion(src string) string {
	for _, line := range strings.Split(src, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "LIB_VERSION") && strings.Contains(line, "=") {
			parts := strings.SplitN(line, "=", 2)
			if len(parts) == 2 {
				v := strings.TrimSpace(parts[1])
				v = strings.Trim(v, "\"'")
				if v != "" {
					return v
				}
			}
		}
	}
	return "unknown"
}

// HarnessProvisionHookFilename is the fixed name this file always stages the
// wrapper under. pkg/sciontool/hooks recognizes this one script by this exact
// name (its own HarnessProvisionHookFilename, kept in sync with this constant
// by this package's TestHarnessProvisionHookFilenameMatchesWriter) to run it
// under the workload's own identity instead of root, even though the wrapper
// itself is trusted, broker-delivered, root-owned content: that trust proves
// the wrapper is genuine, not that what it execs is safe to run as root. Not
// imported directly from that package: pkg/harness's own test package
// already imports pkg/sciontool/hooks, so the reverse import would be a
// cycle — see that package's own copy of this name for the full reasoning.
const HarnessProvisionHookFilename = "20-harness-provision"

// Paths in the agent home, relative to the home, for pkg/agenthome.
const (
	// StagedBundleRel is the staged harness bundle directory, relative to the agent home.
	StagedBundleRel = ".scion/harness"
	bundleRel       = StagedBundleRel
	// inputsRel, secretsRel and manifestRel are in the bundle.
	inputsRel   = bundleRel + "/inputs"
	secretsRel  = bundleRel + "/secrets"
	manifestRel = bundleRel + "/manifest.json"
	// PreStartHookDirRel is the pre-start hook directory, relative to the agent home.
	PreStartHookDirRel = ".scion/hooks/pre-start.d"
	hookDirRel         = PreStartHookDirRel
	// provisionHookRel is the staged provisioner wrapper.
	provisionHookRel = hookDirRel + "/" + HarnessProvisionHookFilename
)

// maxManifestSize bounds the staged manifest SetManifestAgentWorkspace reads
// back.
const maxManifestSize = 4 << 20

// HarnessProvisionHookPath is where a container-script harness stages its
// provisioner wrapper in an agent home.
func HarnessProvisionHookPath(agentHome string) string {
	return filepath.Join(agentHome, ".scion", "hooks", "pre-start.d", HarnessProvisionHookFilename)
}

// HarnessProvisionHookStaged reports whether agentHome holds a staged
// provisioner wrapper.
func HarnessProvisionHookStaged(agentHome string) bool {
	_, err := os.Lstat(HarnessProvisionHookPath(agentHome))
	return err == nil
}

// ClearStagedProvisioning removes, as one unit, the staged provisioning state
// in agentHome: the provisioner wrapper
// (.scion/hooks/pre-start.d/20-harness-provision) and the whole staged bundle
// (.scion/harness: manifest.json, the provisioner's env overlay and other
// outputs, config.yaml, provision.py, inputs, secrets). Callers run it
// before staging every harness, as WriteProjectPreStartHook clears
// 30-project-custom when no project hook applies; a container-script harness
// then restages its own bundle and wrapper, and the control plane restages
// its inputs and secrets. Without a manifest, sciontool init does not treat
// a launch as a container-script provision. Nothing staged is not an error.
//
// The removals are confined to the home (pkg/agenthome): a link at the hook
// or the bundle is removed itself, the bundle is removed without following
// a link inside it, and a linked directory component is refused.
func ClearStagedProvisioning(agentHome string) error {
	if agentHome == "" {
		return nil
	}
	home, err := agenthome.Open(agentHome)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()
	if err := home.Remove(provisionHookRel); err != nil {
		return fmt.Errorf("remove stale harness provisioner hook: %w", err)
	}
	if err := home.RemoveAll(bundleRel); err != nil {
		return fmt.Errorf("remove stale harness bundle: %w", err)
	}
	return nil
}

// writeHookWrapper stages the provisioner wrapper in the agent home,
// confined to the home.
func writeHookWrapper(home *agenthome.Home, bundleContainerPath string) error {
	if err := home.MkdirAll(hookDirRel, 0755); err != nil {
		return err
	}
	wrapper := fmt.Sprintf(`#!/bin/sh
# Generated by scion. Do not edit by hand.
set -eu
exec sciontool harness provision --manifest "%s/manifest.json"
`, bundleContainerPath)
	return home.WriteFile(provisionHookRel, []byte(wrapper), 0755)
}

// maxHarnessConfigFileBytes bounds a file read from the harness-config
// directory.
const maxHarnessConfigFileBytes = 4 << 20

// openHarnessConfigDir opens the harness-config directory configDirPath
// for reading, without following a symbolic link at the directory itself
// (agenthome.OpenBelow its parent). The error never names a host path.
func openHarnessConfigDir(configDirPath string) (*agenthome.Home, error) {
	clean := filepath.Clean(configDirPath)
	dir, err := agenthome.OpenBelow(filepath.Dir(clean), filepath.Base(clean))
	switch {
	case errors.Is(err, agenthome.ErrLinkComponent) || errors.Is(err, agenthome.ErrNotDirectory):
		return nil, errors.New("harness-config directory is a symbolic link or not a directory; replace the link with the directory itself")
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("harness-config directory does not exist: %w", fs.ErrNotExist)
	case err != nil:
		return nil, errors.New("harness-config directory cannot be opened")
	}
	return dir, nil
}

// readHarnessConfigFile reads the file name at the top of the
// harness-config directory cfgDir without following a symbolic link: a
// link, special file, hard-linked file or file over
// maxHarnessConfigFileBytes is refused with an error naming name, never a
// host path. found is false, with a nil error, when there is no entry.
func readHarnessConfigFile(cfgDir *agenthome.Home, name string) (data []byte, found bool, err error) {
	fi, err := cfgDir.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	case err != nil:
		return nil, true, fmt.Errorf("harness-config file %s cannot be inspected", name)
	case fi.Mode()&fs.ModeSymlink != 0:
		return nil, true, fmt.Errorf("harness-config file %s is a symbolic link; replace it with the file itself", name)
	}
	data, err = cfgDir.ReadFile(name, maxHarnessConfigFileBytes)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return nil, true, fmt.Errorf("harness-config file %s cannot be read (permission denied)", name)
	case err != nil:
		return nil, true, fmt.Errorf("harness-config file %s is not a plain regular file of at most 4 MiB (hard links and special files are refused)", name)
	}
	return data, true, nil
}

// copyHarnessConfigFile copies the file name of the harness-config
// directory cfgDir (readHarnessConfigFile) to dstRel in the agent home with
// mode, confined to the home. dstRel's parent must exist. found is false,
// and nothing is written, when the file does not exist.
func copyHarnessConfigFile(cfgDir *agenthome.Home, name string, home *agenthome.Home, dstRel string, mode os.FileMode) (found bool, err error) {
	data, found, err := readHarnessConfigFile(cfgDir, name)
	if err != nil || !found {
		return found, err
	}
	return true, home.WriteFile(dstRel, data, mode)
}

func fileExistsHelper(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// Sort for determinism so the staged file content is reproducible.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

func fileMappingsToJSON(files []api.FileMapping) []map[string]string {
	out := make([]map[string]string, 0, len(files))
	for _, f := range files {
		out = append(out, map[string]string{
			"container_path": f.ContainerPath,
		})
	}
	return out
}

// expandEnvTemplate expands the simple {{ .Field }} placeholders supported in
// env_template. We avoid pulling in text/template to keep the surface narrow
// and predictable; only the documented fields are honored.
func expandEnvTemplate(value, agentName, agentHome, unixUsername string) string {
	replacements := map[string]string{
		"{{ .AgentName }}":    agentName,
		"{{ .AgentHome }}":    agentHome,
		"{{ .UnixUsername }}": unixUsername,
	}
	out := value
	for placeholder, replacement := range replacements {
		out = strings.ReplaceAll(out, placeholder, replacement)
	}
	return out
}

// StageCaptureAuthAssets stages capture_auth.py and its config file into the
// harness bundle directory at agentHome/.scion/harness/.
//
// configDirPath is the harness-config directory containing capture_auth.py.
// authMeta provides the required_files declarations used to generate the
// capture-auth-config.json input.
func StageCaptureAuthAssets(agentHome, configDirPath string, authMeta *config.HarnessAuthMetadata) error {
	home, err := agenthome.OpenCreate(agentHome, 0755)
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()
	cfgDir, err := openHarnessConfigDir(configDirPath)
	if err != nil {
		return err
	}
	defer func() { _ = cfgDir.Close() }()
	return stageCaptureAuthAssets(home, cfgDir, authMeta)
}

// stageCaptureAuthAssets is StageCaptureAuthAssets on an open agent home
// and harness-config directory (openHarnessConfigDir); every write is
// confined to the home.
func stageCaptureAuthAssets(home, cfgDir *agenthome.Home, authMeta *config.HarnessAuthMetadata) error {
	for _, dir := range []string{bundleRel, inputsRel} {
		if err := home.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create dir %q: %w", dir, err)
		}
	}

	if _, err := copyHarnessConfigFile(cfgDir, "capture_auth.py", home, path.Join(bundleRel, "capture_auth.py"), 0755); err != nil {
		return fmt.Errorf("stage capture_auth.py: %w", err)
	}

	if authMeta == nil || len(authMeta.Types) == 0 {
		return nil
	}

	type credEntry struct {
		Key    string `json:"key"`
		Source string `json:"source"`
		Type   string `json:"type"`
		Target string `json:"target"`
	}

	var creds []credEntry
	for _, authType := range authMeta.Types {
		for _, rf := range authType.RequiredFiles {
			// Entries with empty TargetSuffix (e.g. gcloud-adc) are intentionally
			// excluded — these credentials come from well-known system paths and don't
			// use the suffix-based source derivation.
			if rf.Name == "" || rf.TargetSuffix == "" {
				continue
			}
			fileType := rf.Type
			if fileType == "" {
				fileType = "file"
			}
			suffix := rf.TargetSuffix
			if !strings.HasPrefix(suffix, "/") {
				suffix = "/" + suffix
			}
			source := "~" + suffix
			creds = append(creds, credEntry{
				Key:    rf.Name,
				Source: source,
				Type:   fileType,
				Target: source,
			})
		}
	}

	if len(creds) == 0 {
		return nil
	}

	sort.Slice(creds, func(i, j int) bool { return creds[i].Key < creds[j].Key })

	payload := map[string]interface{}{
		"schema_version": 1,
		"credentials":    creds,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal capture-auth config: %w", err)
	}
	return home.WriteFile(path.Join(inputsRel, "capture-auth-config.json"), data, 0644)
}
