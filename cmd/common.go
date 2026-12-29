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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/GoogleCloudPlatform/scion/pkg/labels"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

// readSecretFunc reads a password/secret from a file descriptor with echo disabled.
// It is a variable so tests can override it.
var readSecretFunc = func(fd int) ([]byte, error) {
	return term.ReadPassword(fd)
}

// isInteractiveTerminal reports whether the process is running in an
// interactive terminal. It is a variable so tests can override it.
var isInteractiveTerminal = func() bool {
	return util.IsTerminal()
}

var (
	templateName          string
	agentImage            string
	noAuth                bool
	attach                bool
	forceResume           bool
	branch                string
	workspace             string
	runtimeBrokerID       string
	managedAgentFlag      bool
	harnessConfigFlag     string
	harnessAuthFlag       string
	startNoNotify         bool
	startNotifyDeprecated bool
	enableTelemetry       bool
	disableTelemetry      bool
	inlineConfigPath      string
	labelFlags            []string
	skillFlags            []string
	modelFlag             string
	thinkingLevelFlag     string
	agentRoleFlag         string
	messageModeFlag       string
	neverSuspendFlag      bool
	sourceTagFlag         string
	serviceAccountFlag    string
	agentLogLevelFlag     string
	sendEnvFlag           bool
)

// sendEnvFlagName is the start/resume flag that allows a non-interactive
// CLI, which cannot show the confirmation prompt, to send values from its
// local environment to the hub when the hub asks for them.
const sendEnvFlagName = "send-env"

const sendEnvFlagUsage = "Allow sending values from the local environment that the Hub asks for to provision the agent (required when the confirmation prompt cannot be shown: no terminal, --non-interactive, or agent mode)"

// envSendNeedsOptIn reports whether sending local environment values
// requires the explicit --send-env opt-in: the CLI is non-interactive
// (no terminal, --non-interactive, cli.interactive_disabled or agent
// mode), so no confirmation prompt can be shown.
func envSendNeedsOptIn() bool {
	return nonInteractive || !isInteractiveTerminal()
}

// envSendOptInError names the keys (never their values) that the hub
// asked for and the flag that allows sending them.
func envSendOptInError(gathered map[string]string) error {
	sorted := slices.Sorted(maps.Keys(gathered))
	return fmt.Errorf("the Hub asked for %d environment value(s) found in the local environment (%s); a non-interactive start or resume sends local environment values only with --%s: rerun with --%s, or store them on the Hub with 'scion hub secret set' or 'scion hub env set'",
		len(sorted), strings.Join(sorted, ", "), sendEnvFlagName, sendEnvFlagName)
}

// envSendNamesLine names the keys (never their values), sorted, that the
// CLI sends to the hub.
func envSendNamesLine(gathered map[string]string) string {
	sorted := slices.Sorted(maps.Keys(gathered))
	return fmt.Sprintf("Sending %d environment value(s) to the Hub: %s", len(sorted), strings.Join(sorted, ", "))
}

// agentLogLevelFlagName is the start/resume flag that sets SCION_LOG_LEVEL
// in the agent's environment. Agents never inherit debug settings from the
// CLI or the server; this flag is the explicit per-agent opt-in.
const agentLogLevelFlagName = "agent-log-level"

const agentLogLevelFlagUsage = "Set SCION_LOG_LEVEL in the agent's environment, e.g. debug or info,hub=debug (scion commands and sciontool inside the agent use it)"

// validateAgentLogLevel checks a --agent-log-level value with the shared
// level-spec parser and returns the trimmed spec. set reports whether the
// flag was given; an explicitly empty value is rejected. When the flag is
// not given the result is "".
func validateAgentLogLevel(raw string, set bool) (string, error) {
	spec := strings.TrimSpace(raw)
	if strings.Trim(spec, ", \t") == "" {
		if set || raw != "" {
			return "", fmt.Errorf("invalid --%s value %q: must not be empty (want debug, info, warn or error, optionally followed by component=level entries)", agentLogLevelFlagName, raw)
		}
		return "", nil
	}
	if _, err := loglevel.ParseLevelSpec(spec); err != nil {
		return "", fmt.Errorf("invalid --%s value %q: %w", agentLogLevelFlagName, raw, err)
	}
	return spec, nil
}

// agentLogLevelEnvValue returns the SCION_LOG_LEVEL value requested with
// --agent-log-level, or "" when the flag was not given. RunAgent validates
// the flag before the hub start runs.
func agentLogLevelEnvValue() string {
	return strings.TrimSpace(agentLogLevelFlag)
}

func validateMessageMode(mode string) error {
	return api.ValidateMessageMode(mode)
}

func validateAgentRole(role string) error {
	if role == "" {
		return nil
	}
	switch role {
	case "none", "readonly", "baseline", "full":
		return nil
	default:
		return fmt.Errorf("invalid role %q: must be one of none, readonly, baseline, full", role)
	}
}

// validateHarnessAuthFlag checks a --harness-auth value. Empty is valid
// (no override).
func validateHarnessAuthFlag(v string) error {
	switch v {
	case "", "api-key", "oauth-token", "auth-file", "vertex-ai", "bedrock":
		return nil
	default:
		return fmt.Errorf("invalid --harness-auth value %q: must be one of api-key, oauth-token, auth-file, vertex-ai, bedrock", v)
	}
}

func parseLabels(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	m := make(map[string]string, len(raw))
	for _, s := range raw {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid label %q: must be key=value", s)
		}
		m[k] = v
	}
	if err := labels.Validate(m); err != nil {
		return nil, fmt.Errorf("invalid label: %w", err)
	}
	return m, nil
}

// parseCreateLabels parses --label flags for scion start and scion create.
// Unlike parseLabels (also used by scion list --label), it rejects empty or
// whitespace-only label values (e.g. "issue="), which are almost always
// accidental shell expansions and cannot be edited after creation.
func parseCreateLabels(raw []string) (map[string]string, error) {
	m, err := parseLabels(raw)
	if err != nil {
		return nil, err
	}
	for _, s := range raw {
		k, v, _ := strings.Cut(s, "=")
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("invalid label %q: value for key %q must not be empty", s, k)
		}
	}
	return m, nil
}

// validateCreateAgentName validates the raw <agent-name> argument for
// scion start and scion create and returns its canonical slug. It rejects
// whitespace and anything api.ValidateDisplayName rejects (empty names,
// names over 63 characters, unsupported characters, empty slugs, and
// reserved words) while still slugifying uppercase letters, underscores,
// and dots.
func validateCreateAgentName(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("agent name must not be empty")
	}
	for _, r := range raw {
		if unicode.IsSpace(r) {
			if hint := api.Slugify(raw); hint != "" {
				if _, err := api.ValidateDisplayName(hint); err == nil {
					return "", fmt.Errorf("invalid agent name %q: must not contain whitespace (use %q)", raw, hint)
				}
			}
			return "", fmt.Errorf("invalid agent name %q: must not contain whitespace", raw)
		}
	}
	slug, err := api.ValidateDisplayName(raw)
	if err != nil {
		msg := strings.Replace(err.Error(), "display name", "agent name", 1)
		msg = strings.Replace(msg, "space, ", "", 1)
		return "", fmt.Errorf("invalid agent name: %s", msg)
	}
	return slug, nil
}

// resolveBranch returns the branch for a new agent: the --branch flag if
// given, else the inline config's branch, else "" (the default). Local and
// Hub create and start all use it, so they apply the same precedence.
func resolveBranch(flag string, inlineCfg *api.ScionConfig) string {
	if flag != "" {
		return flag
	}
	if inlineCfg != nil {
		return inlineCfg.Branch
	}
	return ""
}

// resolveTask returns the task for a create or start request: the CLI task
// (from positional arguments and/or --task-file) if given, else the inline
// config's task, else "".
func resolveTask(cliTask string, inlineCfg *api.ScionConfig) string {
	if cliTask != "" {
		return cliTask
	}
	if inlineCfg != nil {
		return inlineCfg.Task
	}
	return ""
}

// loadInlineConfig loads a ScionConfig from the --config flag path.
// If path is "-", reads from stdin. Supports YAML and JSON formats.
// Returns (nil, nil) if no inline config path is set.
func loadInlineConfig(path string) (*api.ScionConfig, string, error) {
	if path == "" {
		return nil, "", nil
	}

	var data []byte
	var configDir string
	var err error

	if path == "-" {
		data, err = io.ReadAll(os.Stdin)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read config from stdin: %w", err)
		}
		// When reading from stdin, use CWD as the config dir for relative file:// URIs
		configDir, err = os.Getwd()
		if err != nil {
			return nil, "", fmt.Errorf("failed to determine working directory for stdin config: %w", err)
		}
	} else {
		absPath, err := filepath.Abs(path)
		if err != nil {
			return nil, "", fmt.Errorf("failed to resolve config path: %w", err)
		}
		data, err = os.ReadFile(absPath)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read config file %s: %w", absPath, err)
		}
		configDir = filepath.Dir(absPath)
	}

	if len(data) == 0 {
		return nil, "", fmt.Errorf("config file is empty")
	}

	var cfg api.ScionConfig

	// Try JSON first (if it starts with '{'), otherwise YAML
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, "", fmt.Errorf("failed to parse config as JSON: %w", err)
		}
	} else {
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, "", fmt.Errorf("failed to parse config as YAML: %w", err)
		}
	}

	// Store the config directory for file:// URI resolution
	cfg.ConfigDir = configDir

	return &cfg, configDir, nil
}

// resolveInlineConfigContent resolves file:// URIs in task, system_prompt,
// and agent_instructions fields of an inline config. The configDir is used
// as the base for relative file:// URIs.
func resolveInlineConfigContent(cfg *api.ScionConfig, configDir string) error {
	if cfg.Task != "" {
		resolved, err := resolveTaskContent(cfg.Task, configDir)
		if err != nil {
			return err
		}
		cfg.Task = resolved
	}
	if cfg.SystemPrompt != "" {
		resolved, err := api.ResolveContent(cfg.SystemPrompt, configDir)
		if err != nil {
			return fmt.Errorf("failed to resolve system_prompt: %w", err)
		}
		cfg.SystemPrompt = resolved
	}
	if cfg.AgentInstructions != "" {
		resolved, err := api.ResolveContent(cfg.AgentInstructions, configDir)
		if err != nil {
			return fmt.Errorf("failed to resolve agent_instructions: %w", err)
		}
		cfg.AgentInstructions = resolved
	}
	return nil
}

// HubContext holds the context for Hub operations.
type HubContext struct {
	Client      hubclient.Client
	Endpoint    string
	Settings    *config.Settings
	ProjectID   string
	BrokerID    string
	ProjectPath string
	IsGlobal    bool
	// CredentialKind mirrors hubsync.HubContext.CredentialKind — see its doc
	// for what it records and why (ptone/scion#2146). Zero value
	// (hubsync.CredentialKindUnknown) on any HubContext not built via
	// requireHub (e.g. a test double).
	CredentialKind hubsync.CredentialKind
	// TargetProfile names the target-hub profile this context was built
	// from (profileAgentHubContext), or is empty. A profile context has no
	// local project: commands using it touch no local project state.
	TargetProfile string
}

// getHubAccessToken returns an access token for authenticating to the Hub over
// WebSocket (attach, message streaming). It checks OAuth login credentials
// first, then a SCION_HUB_TOKEN bearer token, then the dev-auth token —
// mirroring the *bearer-token* order the REST hub client uses (getHubClient in
// hub.go). The REST path's agent-token sources (scion-token file,
// SCION_AUTH_TOKEN) are intentionally omitted here: an agent identity token
// cannot authenticate a human attach.
func getHubAccessToken(endpoint string) string {
	// Priority 1: OAuth credentials from scion hub auth login
	if token := credentials.GetAccessToken(endpoint); token != "" {
		return token
	}

	// Priority 2: SCION_HUB_TOKEN env — a user access token (scion_pat_…) or
	// bootstrap bearer token. The REST hub client already honors this; the
	// WebSocket auth paths (attach, message streaming) must too, or a
	// dev-auth-off hub driven purely by SCION_HUB_TOKEN answers REST calls but
	// rejects every attach with "no access token found for Hub".
	if token := os.Getenv("SCION_HUB_TOKEN"); token != "" {
		return token
	}

	// Priority 3: Dev auth token, for a loopback hub only (see scopeDevAuth)
	if !isLocalhostEndpoint(endpoint) {
		return ""
	}
	return apiclient.ResolveDevToken()
}

// explicitProjectTarget reports whether the user named the project with the
// --project / -g or --global flag. It reads the flag variables, not the
// path a caller passes on, so a caller that resolved the cwd project itself
// is not treated as explicit (ptone/scion#3123).
func explicitProjectTarget() bool {
	return projectPath != "" || globalMode
}

// explicitProjectTargetFor reports whether path is a project the user named
// with a flag. An empty path is never explicit: a caller that clears the
// path (a cross-project message send) resolves its own project from the
// environment.
func explicitProjectTargetFor(path string) bool {
	return path != "" && explicitProjectTarget()
}

// loadSettingsForTarget loads settings for resolvedPath. When the user named
// the project with a flag, SCION_PROJECT_ID in the environment does not
// override that project's own ID (ptone/scion#3123).
func loadSettingsForTarget(resolvedPath string) (*config.Settings, error) {
	if explicitProjectTarget() {
		return config.LoadSettingsIgnoringEnvProjectID(resolvedPath)
	}
	return config.LoadSettings(resolvedPath)
}

// targetProjectIDFromSettings returns the effective Hub project ID from
// settings loaded for the current CLI target (see loadSettingsForTarget).
// When no explicit --project / --global flag was given and the CLI runs in
// agent/container mode, SCION_HUB_PROJECT_ID / SCION_PROJECT_ID takes
// precedence over any workspace .scion/project-id or hub.project_id file
// (ptone/scion#8302). Otherwise hub.project_id (explicit Hub link) wins over
// ProjectID.
func targetProjectIDFromSettings(settings *config.Settings) string {
	if !explicitProjectTarget() {
		if envID := config.ContainerProjectIDFromEnv(); envID != "" {
			return envID
		}
	}
	if settings == nil {
		return ""
	}
	if hgid := settings.GetHubProjectID(); hgid != "" {
		return hgid
	}
	return settings.ProjectID
}

// requireHub returns a ready-to-use Hub context for projectPath. Every
// agent operation goes through a hub, so it never returns a nil HubContext
// without an error:
//   - no hub configured: errHubNotConfigured ("No hub selected. Add one with
//     'scion hub add <name> <url>' ..."), or the local-only mode migration
//     text for a project that still has local-mode agents;
//   - the local workstation endpoint does not answer: "Local scion server
//     is not running. Start it with 'scion server start'.";
//   - a remote hub is unreachable: the error with the hub-check hint;
//   - the project was unlinked (hub.linked=false): hubsync.ErrProjectUnlinked.
//
// A target-hub profile (--hub-profile) names the hub and, with --project,
// the project on it: no hub sync and no local project (ptone/scion#4240).
// On the local workstation hub an unregistered project is linked without a
// prompt (see hubsync.EnsureHubReady). There is no per-command agent
// reconcile.
func requireHub(projectPath string) (*HubContext, error) {
	return requireHubWith(projectPath, false)
}

// requireHubForUpload is requireHub for a command that uploads to, or reads
// from, the Hub in the scope templateScopeFromGlobalFlag picks. In the
// global scope (--global) no project ID is read, so the project is not
// linked to the Hub or registered (ptone/scion#5217); in the project scope
// it is requireHub.
func requireHubForUpload(projectPath string) (*HubContext, error) {
	return requireHubWith(projectPath, templateScopeFromGlobalFlag() == "global")
}

// requireHubWith is requireHub with skipProjectLink passed to
// hubsync.EnsureHubReady as SkipProjectLink. A hub profile is handled
// first, so its refusal of --global applies whatever skipProjectLink is.
func requireHubWith(projectPath string, skipProjectLink bool) (*HubContext, error) {
	if hubProfileSelected() {
		return profileAgentHubContext()
	}
	opts := hubsync.EnsureHubReadyOptions{
		SkipProjectLink:  skipProjectLink,
		AutoConfirm:      autoConfirm,
		NonInteractive:   nonInteractive,
		EndpointOverride: hubEndpoint,
		ExplicitProject:  explicitProjectTargetFor(projectPath),
		// The hub selected with 'scion use' never links or registers a
		// project that is already linked to a hub.
		HubFromContext: hubSource == targetSourceContext,
		// A project registered or linked on the hub selected with 'scion
		// use' gets a link entry, so it stays on that hub after a hub
		// switch. Both writers are stderr: this runs before commands that
		// print JSON on stdout. (The context hub always has an entry, so
		// no new-hub line is printed here.)
		RecordLink: contextLinkRecorder(os.Stderr, os.Stderr),
	}

	hubCtx, err := hubsync.EnsureHubReady(projectPath, opts)
	if err != nil {
		return nil, hubTransportRefusal(invocationHubEndpoint(), err)
	}

	// Convert hubsync.HubContext to cmd.HubContext
	return &HubContext{
		Client:         hubCtx.Client,
		Endpoint:       hubCtx.Endpoint,
		Settings:       hubCtx.Settings,
		ProjectID:      hubCtx.ProjectID,
		BrokerID:       hubCtx.BrokerID,
		ProjectPath:    hubCtx.ProjectPath,
		IsGlobal:       hubCtx.IsGlobal,
		CredentialKind: hubCtx.CredentialKind,
	}, nil
}

// errHubNotConfigured is returned by requireHub when no hub is selected
// (flag, environment or the hub list). It matches every
// hubsync.HubNotConfiguredError through errors.Is.
var errHubNotConfigured = hubsync.ErrHubNotConfigured

// detectCrossProjectTarget reports the target project when the caller is an
// agent that set --project to a DIFFERENT project than its own. Returns ""
// when the caller is not an agent, --project was not set, or --project
// names the agent's own project — i.e. whenever the send is same-project.
//
// Shared by `scion message` (which routes a non-empty result through
// sendCrossProjectMessage) and `scion keys` (which refuses a non-empty
// result outright — keys must not work as a cross-project command).
func detectCrossProjectTarget(cmd *cobra.Command) string {
	if os.Getenv("SCION_AGENT_NAME") == "" || !cmd.Flags().Changed("project") {
		return ""
	}
	ownProjectSlug := os.Getenv("SCION_PROJECT")
	ownProjectID := projectkeys.ProjectIDFromEnv(os.Getenv)
	isSameProject := (ownProjectSlug != "" && projectPath == ownProjectSlug) ||
		(ownProjectID != "" && projectPath == ownProjectID)
	if isSameProject {
		return ""
	}
	return projectPath
}

// localProjectDir returns the project directory whose local files (such as
// harness-configs) a command reads: the directory named with --project, or
// the one found from the working directory. A --project value that is a hub
// project reference names no local directory, so it returns "" and only
// the global directory is read; the hub call gets the reference itself
// (ptone/scion#5217).
func localProjectDir() string {
	if projectPath != "" && hubsync.IsHubProjectRef(projectPath) {
		return ""
	}
	dir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return ""
	}
	return dir
}

// CheckAgentsGitignore verifies that .scion/agents/ is listed in .gitignore
// when running inside a git repo with a project-local project directory.
// This runs once before any agent provisioning so the user gets a single
// clear error instead of one per agent.
func CheckAgentsGitignore(projectPath string) error {
	projectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return nil
	}

	if !util.IsGitRepoDir(projectDir) {
		return nil
	}

	if os.Getenv("SCION_HOST_UID") != "" {
		return nil
	}

	root, err := util.RepoRootDir(projectDir)
	if err != nil {
		return nil
	}

	rel, err := filepath.Rel(root, projectDir) //winsec:not-containment only RunAgent (start, create, resume) reaches it, and those are gated on Windows
	if err != nil || strings.HasPrefix(rel, "..") {
		return nil
	}

	agentsPath := filepath.ToSlash(filepath.Join(rel, "agents"))
	if !util.IsIgnored(root, agentsPath+"/") {
		return fmt.Errorf("security error: '%s/' must be in .gitignore when using a project-local project.\n\nRun 'scion init' to set up the project, or manually add '%s/' to your .gitignore", agentsPath, agentsPath)
	}

	return nil
}

// PrintUsingHub prints the informational message about using the Hub to stderr.
// It is suppressed entirely in JSON output mode to keep stdout clean.
func PrintUsingHub(endpoint string) {
	if isJSONOutput() {
		return
	}
	fmt.Fprintf(os.Stderr, "Using hub: %s\n", config.RedactURL(endpoint))
}

// hubCheckHint is appended to hub errors where the hub may be down or
// failing. For the local workstation endpoint it says how to check and start
// the local server; for any other endpoint it points at 'scion hub status'.
// The wording is shared with pkg/hubsync.
func hubCheckHint(endpoint string) string {
	return "\n\n" + hubsync.HubCheckHint(endpoint)
}

// hintHubEndpoint returns the hub endpoint hubCheckHint describes: the
// endpoint of the current invocation (see invocationHub). It is only called
// on an error path. Tests replace it.
var hintHubEndpoint = func() string {
	return invocationHubEndpoint()
}

// emptyResponseNote replaces the hub-check hint when the hub answered a call
// that needs a body with an empty response (apiclient.ErrNoContent). The hub
// was reachable, so telling the user to check it would be misleading.
const emptyResponseNote = "\n\nThe hub returned an empty response where a result was expected."

// hubError marks an error that has been through wrapHubError. Error() is the
// fully rendered message (including any hint); Unwrap exposes the original
// cause so callers can still use errors.Is / errors.As on it. Execute uses the
// marker to suppress the Usage block for hub failures, which are runtime
// errors rather than usage errors.
type hubError struct {
	msg string
	err error
}

func (e *hubError) Error() string { return e.msg }
func (e *hubError) Unwrap() error { return e.err }

// isHubFailure reports whether err came from talking to the Hub: it went
// through wrapHubError, it is a Hub launch outcome (launchFailedError,
// launchWaitTimeoutError, launchWaitInterruptedError), or it wraps a
// structured *apiclient.APIError.
func isHubFailure(err error) bool {
	var he *hubError
	if errors.As(err, &he) {
		return true
	}
	// Launch outcomes reported by the Hub (an incomplete or failed create,
	// a wait that timed out or was interrupted) are runtime results, not
	// usage errors, even though they do not wrap an APIError.
	var lf *launchFailedError
	var lt *launchWaitTimeoutError
	var li *launchWaitInterruptedError
	if errors.As(err, &lf) || errors.As(err, &lt) || errors.As(err, &li) {
		return true
	}
	var apiErr *apiclient.APIError
	return errors.As(err, &apiErr)
}

// wrapHubError annotates an error from a Hub operation with user guidance.
//
//   - 401: replaced with a "login with scion hub auth login" hint (or, inside a
//     hub-managed agent, a credentials-rejected message that keeps the cause).
//   - Connectivity failures (anything that is not an *apiclient.APIError,
//     other than the empty-response case below, e.g. a transport error or
//     timeout) and 5xx responses: the hubCheckHint for the current endpoint
//     is appended (check and start the local server, or 'scion hub status'),
//     since the hub may be down.
//   - A runtime broker failure relayed by the Hub ("runtime broker returned
//     error ..."): rendered as a short failure category with the broker's
//     code and the request ID, without the hub-check hint.
//   - Other API errors (4xx such as 400/403/404/409/422): returned as-is. The
//     hub answered and the message is about the request, so telling the user
//     to check the hub would be misleading noise.
//   - An empty response from a call that needs a body (an error wrapping
//     apiclient.ErrNoContent): the hub answered, so it gets a note saying so
//     instead of the hub-check hint.
//
// Inside a hub-managed agent the hub-check hint is never added: the agent
// cannot run those commands.
func wrapHubError(err error) error {
	if err == nil {
		return nil
	}
	var already *hubError
	if errors.As(err, &already) {
		// Already annotated further down the call chain; don't add a
		// second hint.
		return err
	}
	if errors.Is(err, apiclient.ErrNoContent) {
		return &hubError{msg: err.Error() + emptyResponseNote, err: err}
	}
	if apiclient.IsUnauthorizedError(err) {
		// `scion hub` is filtered out of the command tree in agent mode, so a
		// hub-managed agent cannot run `scion hub auth login` and must not be
		// told to. Keep the underlying error instead of discarding it.
		if config.IsHubManagedAgent() {
			return &hubError{msg: "hub rejected this agent's credentials: " + err.Error(), err: err}
		}
		return &hubError{msg: "authentication failed, login to hub with 'scion hub auth login'", err: err}
	}
	// A failure the Hub relays from the runtime broker: the Hub is up, so
	// checking it is no remedy; show a short category instead of the
	// broker's raw response (ptone/scion#3323).
	if msg, ok := renderBrokerFailure(err); ok {
		return &hubError{msg: msg, err: err}
	}
	// Typed budget/quota admission refusals (429 budget_exhausted with
	// blockers[] and hidden-blocker notice, or 403 budget_unmeasured).
	if msg, ok := renderBudgetRefusal(err); ok {
		return &hubError{msg: msg, err: err}
	}
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusForbidden && apiErr.Code == apiclient.ErrCodeMissingScope {
			return &hubError{
				msg: err.Error() + missingScopeHint(apiErr.Details),
				err: err,
			}
		}
	}
	if config.IsHubManagedAgent() || !shouldSuggestHubCheck(err) {
		return &hubError{msg: err.Error(), err: err}
	}
	return &hubError{msg: err.Error() + hubCheckHint(hintHubEndpoint()), err: err}
}

// missingScopeHint is the hint for a 403 missing_scope (ptone/scion#4571,
// ptone/scion#8324). It names every scope the hub reported: details.scopes,
// or the single details.scope an older hub sends. Any ceiling-optional role
// scope may be omitted from an agent's token when the creator's scope ceiling
// lacks its permission, so recreating the agent from the same parent does not
// help; a scope re-issue by a hub super-admin does, once the creator holds
// the scopes.
func missingScopeHint(details map[string]any) string {
	var scopes []string
	if list, ok := details["scopes"].([]any); ok {
		for _, v := range list {
			if s, ok := v.(string); ok && s != "" && !slices.Contains(scopes, s) {
				scopes = append(scopes, s)
			}
		}
	}
	if len(scopes) == 0 {
		if v, ok := details["scope"].(string); ok && v != "" {
			scopes = []string{v}
		}
	}
	what := "a required scope"
	switch len(scopes) {
	case 0:
	case 1:
		what = "the " + scopes[0] + " scope"
	default:
		what = "the " + strings.Join(scopes, " and ") + " scopes"
	}
	agent := os.Getenv("SCION_AGENT_SLUG")
	if agent == "" {
		agent = "<agent>"
	}
	return "\nThis agent's credential does not carry " + what + ". The usual cause is the scope ceiling of the " +
		"agent's creator; recreating the agent from the same parent gives it the same scopes. Ask the agent's user " +
		"to have a hub super-admin re-issue its scopes once its creator holds them: scion reset-auth " + agent +
		" --reissue-scopes (parents before children)."
}

// printDeleteInProgressWarnings writes each string in details.warnings of a
// 409 delete_in_progress hub error to w as a "Warning: ..." line. A 409
// delete_in_progress may carry details.warnings (set today on a synchronous
// create that lost to a delete; ptone/scion#3255 adds it to the start,
// restart and existing-agent answers) reporting the outcome of removing a
// container the broker had already started, so a failed removal must reach
// the user. The helper runs on every hub create and start error path, so
// it needs no change as the hub adds warnings to more answers. Any other
// error, a missing or malformed warnings list, and non-string entries print
// nothing. The error itself is left to the caller. Warnings go to w even in JSON output mode:
// a failed command prints no JSON result, and its error line also goes to
// stderr, so stdout stays clean.
func printDeleteInProgressWarnings(w io.Writer, err error) {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != apiclient.ErrCodeDeleteInProgress {
		return
	}
	warnings, _ := apiErr.Details["warnings"].([]interface{})
	for _, raw := range warnings {
		if msg, ok := raw.(string); ok {
			_, _ = fmt.Fprintf(w, "Warning: %s\n", msg)
		}
	}
}

// shouldSuggestHubCheck reports whether the hub-check hint is relevant for
// err: true for connectivity failures (no structured API response) and 5xx,
// except a reload_unconfirmed answer, where the hub answered normally and
// only the running agent did not confirm a credential reload.
func shouldSuggestHubCheck(err error) bool {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	if apiErr.Code == api.BrokerErrCodeReloadUnconfirmed {
		return false
	}
	return apiErr.IsServerError()
}

// GetProjectID looks up the project ID from HubContext or settings.
// Priority:
//  1. ProjectID field in HubContext (set by EnsureHubReady)
//  2. Local project_id from settings (for non-git projects or explicit configuration)
//  3. Git remote lookup via Hub API
//
// Returns the project ID if found, or an error if the project is not registered.
//
// When several projects share the same git remote, this silently picks the
// first one (resp.Projects[0]) — a pre-existing, deliberately unchanged
// behavior for every caller of this function except the keys command (see
// getProjectIDForKeys below: ambiguous resolution must fail rather than
// guess for the keys path specifically). Widening that fail-closed behavior
// to every command here would be a much larger, separately-scoped change.
func GetProjectID(hubCtx *HubContext) (string, error) {
	return resolveProjectIDByGitRemote(hubCtx, false)
}

// getProjectIDForKeys is GetProjectID's keys-path variant, scoped to the
// keys CLI path only (ptone/scion#2200 contract C§3: "ambiguous resolution
// fails rather than guessing"). It shares every step of GetProjectID's resolution order
// except the final git-remote-ambiguity case, where it fails closed with a
// message naming --project instead of silently picking the first match.
func getProjectIDForKeys(hubCtx *HubContext) (string, error) {
	return resolveProjectIDByGitRemote(hubCtx, true)
}

// resolveProjectIDByGitRemote implements GetProjectID's resolution order.
// failOnAmbiguousGitRemote selects between the two callers' divergent
// behavior for exactly one case: more than one project sharing the queried
// git remote. Every other branch (context/settings short-circuit, missing
// remote, zero matches) is identical for both callers.
func resolveProjectIDByGitRemote(hubCtx *HubContext, failOnAmbiguousGitRemote bool) (string, error) {
	// First, check if ProjectID is already set in the context
	if hubCtx.ProjectID != "" {
		return hubCtx.ProjectID, nil
	}

	// Check if there's a hub project ID or local project_id in settings
	if hubCtx.Settings != nil {
		if id := targetProjectIDFromSettings(hubCtx.Settings); id != "" {
			return id, nil
		}
	}

	// Fall back to git remote lookup
	gitRemote := util.GetGitRemote()
	if gitRemote == "" && hubCtx.IsGlobal {
		// Falling back to the local global directory with no project ID
		// (ptone/scion#3124): say how to reach a hub project instead of
		// pointing at a git remote the global directory never has.
		return "", errors.New("the local global project is not linked to a hub project.\n\n" +
			"Link it with 'scion hub link', or pass --project <slug|id> to target a hub project")
	}
	if gitRemote == "" {
		return "", errors.New("no git origin remote found for this project.\n\nThe Hub uses the origin remote URL to identify projects.\nRun 'scion hub link' to link this project with the Hub")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Look up projects by git remote
	resp, err := hubCtx.Client.Projects().List(ctx, &hubclient.ListProjectsOptions{
		GitRemote: util.NormalizeGitRemote(gitRemote),
	})
	if err != nil {
		return "", fmt.Errorf("failed to look up project by git remote: %w", err)
	}

	if len(resp.Projects) == 0 {
		// Under a user access token the hub lists nothing without
		// project:list, whether or not the project exists: name the
		// likely missing scopes (ptone/scion#7068).
		redactedRemote := config.RedactURL(gitRemote)
		if hubsync.UsesUserAccessToken(hubCtx.CredentialKind) {
			return "", hubsync.ScopedTokenProjectLookupEmptyError(redactedRemote)
		}
		return "", fmt.Errorf("no project found for git remote: %s\n\nRun 'scion hub link' to link this project with the Hub", redactedRemote)
	}

	if failOnAmbiguousGitRemote && len(resp.Projects) > 1 {
		return "", fmt.Errorf("multiple projects match git remote %s; pass --project to disambiguate", config.RedactURL(gitRemote))
	}

	// Return the first matching project
	return resp.Projects[0].ID, nil
}

func RunAgent(cmd *cobra.Command, args []string, resume bool) error {
	task := strings.Join(args[1:], " ")

	// A target-hub profile refuses the flags that need local state before
	// anything else (ptone/scion#4240).
	if err := checkProfileAgentFlags(cmd); err != nil {
		return err
	}

	var agentName string
	if !resume {
		var err error
		agentName, err = validateCreateAgentName(args[0])
		if err != nil {
			return asUsageError(err)
		}
		if _, err := parseCreateLabels(labelFlags); err != nil {
			return asUsageError(err)
		}
	} else {
		agentName = api.Slugify(args[0])
	}

	// Reject --format json with --attach (mutually exclusive)
	if isJSONOutput() && attach {
		return newUsageError("--format json and --attach are mutually exclusive")
	}
	// Fail before creating or starting anything when --attach has no
	// terminal to attach (same check as scion attach).
	if attach {
		if err := requireAttachTerminal(); err != nil {
			return err
		}
	}

	// Reject --enable-telemetry with --disable-telemetry (mutually exclusive)
	if enableTelemetry && disableTelemetry {
		return newUsageError("--enable-telemetry and --disable-telemetry are mutually exclusive")
	}

	if err := validateLaunchWaitFlags(); err != nil {
		return asUsageError(err)
	}
	if err := validateWaitReadyFlags(); err != nil {
		return asUsageError(err)
	}

	// Validate --template-scope here with the other flag checks, so a bad
	// value is reported as a usage error before any hub work.
	// ResolveTemplateForHub keeps its own check as a guard.
	if err := validateTemplateScope(templateScope); err != nil {
		return asUsageError(err)
	}

	if err := validateHarnessAuthFlag(harnessAuthFlag); err != nil {
		return asUsageError(err)
	}

	if _, err := validateAgentLogLevel(agentLogLevelFlag, cmd.Flags().Changed(agentLogLevelFlagName)); err != nil {
		return asUsageError(err)
	}

	if err := validateTaskFileStdin(); err != nil {
		return err
	}
	task, err := applyTaskFile(task, taskFilePath, os.Stdin)
	if err != nil {
		return asUsageError(err)
	}

	// Pre-flight: verify .scion/agents/ is gitignored (once, before any
	// provisioning). A target-hub profile has no local project.
	if !hubProfileSelected() {
		if err := CheckAgentsGitignore(projectPath); err != nil {
			return err
		}
	}

	// Load inline config if --config was specified.
	var inlineCfg *api.ScionConfig
	var inlineConfigDir string
	if inlineConfigPath != "" {
		var err error
		inlineCfg, inlineConfigDir, err = loadInlineConfig(inlineConfigPath)
		if err != nil {
			return err
		}
		// Resolve file:// URIs in content fields
		if err := resolveInlineConfigContent(inlineCfg, inlineConfigDir); err != nil {
			return asUsageError(err)
		}
	}

	inlineCfg, err = applyModelFlags(cmd, inlineCfg)
	if err != nil {
		return err
	}
	inlineCfg, err = applySkillFlags(inlineCfg)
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

	return startAgentViaHubWithSecrets(cmd, hubCtx, agentName, task, resume, inlineCfg, createSecrets)
}

// applyModelFlags writes --model, --thinking-level, and --source-tag into the
// request's inline config, creating it when any flag is set, and returns it.
// They are explicit request values, the top of the hub's request > project >
// template > hub order. --model is sent alias-normalized; the hub resolves
// the alias. An explicitly set --thinking-level is always parsed, so an
// empty value fails (a usage error) instead of being treated as unset.
// Shared by scion start and scion create.
func applyModelFlags(cmd *cobra.Command, inlineCfg *api.ScionConfig) (*api.ScionConfig, error) {
	if modelFlag != "" {
		if inlineCfg == nil {
			inlineCfg = &api.ScionConfig{}
		}
		inlineCfg.Model = config.NormalizeModelAlias(modelFlag)
	}
	if thinkingLevelFlag != "" || (cmd != nil && cmd.Flags().Changed("thinking-level")) {
		val, err := parseThinkingLevel(thinkingLevelFlag)
		if err != nil {
			return nil, err
		}
		if inlineCfg == nil {
			inlineCfg = &api.ScionConfig{}
		}
		inlineCfg.ThinkingLevel = &val
	}
	if sourceTagFlag != "" {
		if err := api.ValidateSubstrateTagRef(sourceTagFlag); err != nil {
			return nil, asUsageError(fmt.Errorf("invalid --source-tag %q: %w", sourceTagFlag, err))
		}
		if inlineCfg == nil {
			inlineCfg = &api.ScionConfig{}
		}
		if inlineCfg.Substrate == nil {
			inlineCfg.Substrate = &api.SubstrateConfig{}
		}
		inlineCfg.Substrate.SourceTag = sourceTagFlag
	}
	return inlineCfg, nil
}

// applySkillFlags appends repeatable --skill flag values onto the request's
// inline config (creating it if needed). Values are trimmed and empty entries
// fail immediately with a usage error. Appending preserves any skills declared
// in --config. Shared by scion start and scion create.
func applySkillFlags(inlineCfg *api.ScionConfig) (*api.ScionConfig, error) {
	if len(skillFlags) == 0 {
		return inlineCfg, nil
	}
	for _, raw := range skillFlags {
		uri := strings.TrimSpace(raw)
		if uri == "" {
			return nil, asUsageError(fmt.Errorf("--skill URI must not be empty"))
		}
		if inlineCfg == nil {
			inlineCfg = &api.ScionConfig{}
		}
		inlineCfg.Skills = append(inlineCfg.Skills, api.SkillReference{URI: uri})
	}
	return inlineCfg, nil
}

// applyServiceAccountFlag wires the --service-account CLI flag into a
// CreateAgentRequest's GCP identity assignment.
func applyServiceAccountFlag(req *hubclient.CreateAgentRequest, saFlag string) {
	if saFlag != "" {
		req.GCPIdentity = &hubclient.GCPIdentityConfig{
			MetadataMode:     "assign",
			ServiceAccountID: saFlag,
		}
	}
}

// splitFilesIgnoredWarning reports whether warnings contain the Hub's
// api.WarningEmptyPerAgentWorkspaceFilesIgnored and returns the other
// warnings unchanged.
func splitFilesIgnoredWarning(warnings []string) (ignored bool, rest []string) {
	if !slices.Contains(warnings, api.WarningEmptyPerAgentWorkspaceFilesIgnored) {
		return false, warnings
	}
	// rest stays nil when the warning was the only entry, as before.
	for _, w := range warnings {
		if w != api.WarningEmptyPerAgentWorkspaceFilesIgnored {
			rest = append(rest, w)
		}
	}
	return true, rest
}

// workspaceFinalizeNotice returns the status lines to show after a
// workspace bootstrap finalize (sync-to/finalize). If the Hub ignored the
// uploaded files (empty-per-agent), its warning replaces "Workspace uploaded:
// N files"; any other warnings follow as "Warning: ..." lines.
func workspaceFinalizeNotice(filesApplied int, warnings []string) []string {
	ignored, rest := splitFilesIgnoredWarning(warnings)
	var lines []string
	if ignored {
		lines = append(lines, "Warning: "+api.WarningEmptyPerAgentWorkspaceFilesIgnored)
	} else {
		lines = append(lines, fmt.Sprintf("Workspace uploaded: %d files", filesApplied))
	}
	for _, w := range rest {
		lines = append(lines, "Warning: "+w)
	}
	return lines
}

// printHubWorkspaceSource prints where the hub gets the agent workspace from
// for a git-based project. It mirrors the hub's provisioning decision
// (pkg/hub/handlers_agent_create_helpers.go): shared-workspace projects mount
// the shared workspace and are not cloned; every other git project is cloned
// from the URL the hub resolves (same normalization, ptone/scion#1915).
func printHubWorkspaceSource(project *hubclient.Project) {
	if project.GitRemote == "" {
		return
	}
	if project.Labels[store.LabelWorkspaceMode] == store.WorkspaceModeShared {
		fmt.Fprintf(os.Stderr, "Using hub, shared workspace for repo %s\n", project.GitRemote)
		fmt.Fprintf(os.Stderr, "  (agents mount the project's shared workspace on the runtime broker; no per-agent clone)\n")
		return
	}
	if project.Labels[store.LabelWorkspaceMode] == store.WorkspaceModeWorktreePerAgent {
		fmt.Fprintf(os.Stderr, "Using hub, git worktree per agent for repo %s\n", project.GitRemote)
		fmt.Fprintf(os.Stderr, "  (for a checkout linked on this machine, each agent gets a worktree of it under .scion/agents/<name>/workspace; otherwise the runtime broker makes per-agent worktrees of its own clone)\n")
		return
	}
	cloneURL := util.ResolveCloneURL(project.Labels[store.LabelCloneURL], project.GitRemote)
	fmt.Fprintf(os.Stderr, "Using hub, cloning repo %s\n", cloneURL)
	fmt.Fprintf(os.Stderr, "  (%s; local worktrees are not used)\n", hubCloneTransportNote(cloneURL))
}

// hubCloneTransportNote describes how the hub clones cloneURL (as resolved by
// util.ResolveCloneURL), for the "Using hub, cloning repo" log line. The
// broker's git credential helper supplies GITHUB_TOKEN for HTTP(S) clones
// only.
func hubCloneTransportNote(cloneURL string) string {
	lower := strings.ToLower(cloneURL)
	switch {
	case strings.HasPrefix(lower, "https://"):
		return "the broker uses HTTPS clone with GITHUB_TOKEN"
	case strings.HasPrefix(lower, "http://"):
		return "the broker uses plain HTTP clone with GITHUB_TOKEN"
	case strings.HasPrefix(lower, "ssh://"), strings.HasPrefix(cloneURL, "git@"):
		return "the broker uses SSH clone; GITHUB_TOKEN is not used"
	case strings.HasPrefix(lower, "git://"):
		return "the broker uses unauthenticated git:// clone; GITHUB_TOKEN is not used"
	default:
		return "the runtime broker clones this path"
	}
}

// configFlagsNotAppliedToExistingAgent lists the resume flags that carry
// agent configuration. When the hub reuses an existing agent in place it
// applies only the task and --attach, so explicitly setting any of these has
// no effect.
var configFlagsNotAppliedToExistingAgent = []string{
	"type", "harness-config", "harness", "harness-auth", "image", "model",
	"thinking-level", "source-tag", "config", "broker", "label", "role", "message-mode",
	"branch", "workspace", "service-account", "enable-telemetry",
	"disable-telemetry", "no-auth", "managed-agent", agentLogLevelFlagName,
}

// warnFlagsIgnoredForExistingAgent prints one stderr warning naming the
// configuration flags the user explicitly set that the hub will not apply
// because the agent already exists and is being reused in place.
func warnFlagsIgnoredForExistingAgent(cmd *cobra.Command, agentName, phase string) {
	if cmd == nil {
		return
	}
	var ignored []string
	noAuthIgnored := false
	for _, name := range configFlagsNotAppliedToExistingAgent {
		// cmd.Flag also finds inherited persistent flags (--profile).
		f := cmd.Flag(name)
		if f == nil || !f.Changed {
			continue
		}
		ignored = append(ignored, "--"+name)
		if name == "no-auth" {
			noAuthIgnored = true
		}
	}
	if len(ignored) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "Warning: agent '%s' already exists (phase: %s) and is reused in place; these flags are not applied to an existing agent: %s\n",
		agentName, phase, strings.Join(ignored, ", "))
	if noAuthIgnored {
		fmt.Fprintf(os.Stderr, "  --no-auth is not applied when resuming or restarting an existing agent (see ptone/scion#1855); delete and re-create the agent to apply it.\n")
	}
}

// startAgentViaHub creates/starts (or resumes/restarts in place) an agent via
// the Hub. cmd is used only to detect which flags the user explicitly set (for
// the "not applied to an existing agent" warning); it may be nil.
func startAgentViaHub(cmd *cobra.Command, hubCtx *HubContext, agentName, task string, resume bool, inlineCfg *api.ScionConfig) error {
	var createSecrets []hubclient.AgentSecretInput
	if secretsFilePath != "" {
		var err error
		createSecrets, err = loadSecretsFile(secretsFilePath, os.Stderr)
		if err != nil {
			return asUsageError(err)
		}
	}
	return startAgentViaHubWithSecrets(cmd, hubCtx, agentName, task, resume, inlineCfg, createSecrets)
}

func startAgentViaHubWithSecrets(cmd *cobra.Command, hubCtx *HubContext, agentName, task string, resume bool, inlineCfg *api.ScionConfig, createSecrets []hubclient.AgentSecretInput) error {
	PrintUsingHub(hubCtx.Endpoint)

	// On start (non-resume), fall back to --config task when no positional or
	// --task-file task was given, matching resolveBranch. On resume, --config
	// is not applied to an existing agent (configFlagsNotAppliedToExistingAgent).
	effectiveTask := task
	if !resume {
		effectiveTask = resolveTask(task, inlineCfg)
	}

	// Warn (without blocking) if a new start prompt references a local file
	// path that does not exist in the workspace (ptone/scion#10831).
	if !resume && strings.TrimSpace(effectiveTask) != "" {
		errOut := io.Writer(os.Stderr)
		if cmd != nil {
			errOut = cmd.ErrOrStderr()
		}
		warnMissingPromptPaths(errOut, effectiveTask, resolvePromptCheckScope(hubCtx, projectPath, workspace, runtimeBrokerID))
	}

	// Get the project ID for this project
	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return wrapHubError(err)
	}

	// Check if this is a git-based project. When hub is enabled, all git-based
	// projects use clone-based provisioning (HTTPS + GitHub token) rather than
	// local worktrees. Inform the user and validate early.
	projectIsGit := false
	if !isJSONOutput() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		project, projectErr := hubCtx.Client.Projects().Get(ctx, projectID)
		cancel()
		if projectErr == nil && project != nil {
			printHubWorkspaceSource(project)
			projectIsGit = project.GitRemote != ""
		}
	}

	// Resolve template if specified (Section 9.4 - Local Template Resolution)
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

	// Build create request (Hub creates and starts in one operation)
	req := &hubclient.CreateAgentRequest{
		Name:            agentName,
		ProjectID:       projectID,
		Template:        resolvedTemplate,
		HarnessConfig:   harnessConfigFlag,
		HarnessAuth:     harnessAuthFlag,
		RuntimeBrokerID: runtimeBrokerID,
		ManagedAgent:    managedAgentFlag,
		Task:            effectiveTask,
		Branch:          resolveBranch(branch, inlineCfg),
		Workspace:       workspace,
		Labels:          parsedLabels,
		Resume:          resume,
		ForceResume:     resume && forceResume,
		Attach:          attach,
		GatherEnv:       true, // Enable env-gather flow
		Notify:          !startNoNotify,
		AgentRole:       agentRoleFlag,
		MessageMode:     messageModeFlag,
		NoAuth:          noAuth,
		// Opt in to a non-blocking launch; the CLI waits for it below. A
		// Hub without async launch ignores this and answers synchronously.
		AcceptAsyncLaunch: true,
		Secrets:           createSecrets,
	}

	// With a target-hub profile, nothing is gathered from the local
	// environment for another hub: the env-gather flow is off
	// (ptone/scion#4240).
	if hubCtx.profileLocalOnly() {
		req.GatherEnv = false
	}

	// Wire --service-account flag into the GCP identity assignment.
	applyServiceAccountFlag(req, serviceAccountFlag)

	if neverSuspendFlag {
		req.SuspendPolicy = "never"
	}

	agentLogLevel := agentLogLevelEnvValue()

	// Thread inline config from --config flag into the Hub request.
	// The inline config is the base; CLI flags override specific fields.
	if inlineCfg != nil {
		req.Config = inlineCfg
		// CLI flags override inline config fields
		if agentImage != "" {
			req.Config.Image = agentImage
		}
	} else if agentImage != "" || agentLogLevel != "" || enableTelemetry || disableTelemetry {
		// Build config from CLI flags alone
		req.Config = &api.ScionConfig{
			Image: agentImage,
		}
	}

	// Add agent log level and telemetry env vars to config. The CLI's own
	// --debug is not forwarded to the agent (ptone/scion#4098).
	if req.Config != nil && (agentLogLevel != "" || enableTelemetry || disableTelemetry) {
		configEnv := req.Config.Env
		if configEnv == nil {
			configEnv = make(map[string]string)
		}
		if agentLogLevel != "" {
			configEnv[loglevel.EnvLogLevel] = agentLogLevel
		}
		if enableTelemetry {
			configEnv["SCION_TELEMETRY_ENABLED"] = "true"
		} else if disableTelemetry {
			var cmdCtx context.Context
			if cmd != nil {
				cmdCtx = cmd.Context()
			}
			if err := checkDisableTelemetryAllowed(cmdCtx, hubCtx.Client, projectID); err != nil {
				return err
			}
			configEnv["SCION_TELEMETRY_ENABLED"] = "false"
		}
		if len(configEnv) > 0 {
			req.Config.Env = configEnv
		}
	}

	// Debug: log the env vars being sent with the create request
	if debugMode {
		util.Debugf("[env-gather] startAgentViaHub: building create request for agent %q", agentName)
		util.Debugf("[env-gather] startAgentViaHub: template=%q, broker=%q", resolvedTemplate, runtimeBrokerID)
		if req.Config != nil && len(req.Config.Env) > 0 {
			util.Debugf("[env-gather] startAgentViaHub: CLI is sending %d env var(s) in request config:", len(req.Config.Env))
			for k := range req.Config.Env {
				util.Debugf("[env-gather]   config env key: %s", k)
			}
		} else {
			util.Debugf("[env-gather] startAgentViaHub: no env vars in request config (Hub/Broker must supply all)")
		}
		util.Debugf("[env-gather] startAgentViaHub: GatherEnv=true — broker will evaluate env completeness; CLI may be asked to supply missing keys")

		// Preview auth credentials visible from the CLI host
		localAuth := harness.GatherAuth()
		util.Debugf("[auth] CLI-side credential preview (what the broker will see via env/secrets):")
		util.Debugf("[auth]   hasGoogleAppCredentials=%t", localAuth.GoogleAppCredentials != "")
		util.Debugf("[auth]   cloudProject=%q, cloudRegion=%q", localAuth.GoogleCloudProject, localAuth.GoogleCloudRegion)
		util.Debugf("[auth]   envVarCount=%d, fileCount=%d", len(localAuth.EnvVars), len(localAuth.Files))
	}

	// Detect non-git workspace root for two-phase bootstrap without walking or
	// hashing any files up front. The Hub authoritatively decides whether the
	// selected broker needs an upload and responds with WorkspaceUploadRequired.
	// Never set WorkspaceBootstrapCapable (and never walk) for resume,
	// --managed-agent, empty task, --global, git repos, or hub-context containers.
	if !resume && !managedAgentFlag && hubCtx.ProjectPath != "" && !hubCtx.IsGlobal && !config.IsHubContext() {
		bootstrapDir, rootFound := hasBootstrapWorkspaceDir(hubCtx.ProjectPath, projectPath)
		if !rootFound && !projectIsGit && !isLocalWorkstationEndpoint(hubCtx.Endpoint) {
			statusln(noWorkspaceRootWarning)
		}
		if bootstrapDir != "" && effectiveTask != "" {
			req.WorkspaceBootstrapCapable = true
			if debugMode {
				util.Debugf("[workspace-scan] non-git project root at %s: deferred walk via two-phase bootstrap hint", bootstrapDir)
			}
		}
	} else if debugMode && config.IsHubContext() {
		util.Debugf("[workspace-scan] skipped: running in hub context (broker has workspace access)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Check whether the agent already exists on the hub (best-effort). This is
	// used for transport-error unknown-outcome reporting, workspace bootstrap
	// cleanup, and — on `scion resume` — the action verb and ignored-flags
	// warning. `scion start` never implies resume; the hub refuses resumable
	// existing agents with 409 agent_exists_resumable.
	existingCheckStart := time.Now()
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	existing, getErr := hubCtx.Client.ProjectAgents(projectID).Get(checkCtx, agentName)
	checkCancel()
	if debugMode {
		util.Debugf("[startup] existing-agent check completed in %s (err=%v)", time.Since(existingCheckStart), getErr)
	}
	// existingPhase is the phase the hub decides from: the resume memory of
	// a failed start (launch.resumePhase, ptone/scion#4669) when the hub
	// reports one, else the stored phase.
	// existingPhaseText is what the flags warning on `scion resume` shows.
	existingPhase, existingPhaseText := "", ""
	if getErr == nil && existing != nil {
		existingPhase, existingPhaseText = existing.Phase, existing.Phase
		if existing.Launch != nil && existing.Launch.ResumePhase != "" {
			existingPhase = existing.Launch.ResumePhase
			existingPhaseText = fmt.Sprintf("%s, resumes as %s", existing.Phase, existing.Launch.ResumePhase)
		}
	}

	action := "Starting"
	restarted := false
	if resume {
		switch {
		case existingPhase == string(state.PhaseStopped) || existingPhase == string(state.PhaseHalted):
			action = "Restarting"
			restarted = true
		case req.ForceResume:
			action = "Force-resuming"
		default:
			action = "Resuming"
		}
	}

	if !isJSONOutput() {
		fmt.Printf("%s agent '%s'...\n", action, agentName)
	}

	resp, err := createAgentWithBrokerResolution(ctx, hubCtx, projectID, req)
	if err != nil {
		if debugMode {
			util.Debugf("[env-gather] startAgentViaHub: create request failed: %v", err)
		}
		if apiErr, ok := asIncompleteCreate(err); ok {
			return incompleteCreateError(agentName, apiErr)
		}
		// A create that failed in transport (for example the client
		// timeout) may still be running on the Hub, which carries on
		// without the client: say so when the agent now exists
		// (ptone/scion#4007). Nothing is deleted here.
		if unknownErr := createOutcomeUnknownError(agentName, err, existingPhase != "", func(ctx context.Context) (*hubclient.Agent, error) {
			return hubCtx.Client.ProjectAgents(projectID).Get(ctx, agentName)
		}); unknownErr != nil {
			return wrapHubError(unknownErr)
		}
		printDeleteInProgressWarnings(os.Stderr, err)
		return wrapHubError(fmt.Errorf("failed to start agent via Hub: %w", err))
	}
	if resp == nil || (resp.EnvGather == nil && (resp.Agent == nil || (resp.Agent.ID == "" && resp.Agent.Slug == ""))) {
		return wrapHubError(fmt.Errorf("failed to start agent '%s': Hub returned an empty response with no agent created", agentName))
	}
	// On `scion resume`, warn about config flags the hub does not apply to an
	// existing agent reused in place (only once the hub has accepted the
	// request). Exclude provisioning + GatherEnv because the env-gather branch
	// deletes and recreates the agent, so creation flags do apply.
	if resume && existingPhase != "" && (!req.GatherEnv || existingPhase != string(state.PhaseProvisioning)) {
		warnFlagsIgnoredForExistingAgent(cmd, agentName, existingPhaseText)
	}

	// Debug: log the response from Hub
	if debugMode {
		util.Debugf("[env-gather] startAgentViaHub: Hub returned successfully")
		if resp.Agent != nil {
			util.Debugf("[env-gather]   agent id=%s slug=%s phase/status=%s", resp.Agent.ID, resp.Agent.Slug, resp.Agent.Status)
			if resp.Agent.RuntimeBrokerName != "" {
				util.Debugf("[env-gather]   broker=%s (id=%s)", resp.Agent.RuntimeBrokerName, resp.Agent.RuntimeBrokerID)
			}
		}
		if len(resp.Warnings) > 0 {
			util.Debugf("[env-gather]   warnings from Hub: %v", resp.Warnings)
		}
	}

	// Handle env-gather: if the Hub returned env requirements, gather from local env and submit
	if resp.EnvGather != nil {
		if debugMode {
			util.Debugf("[env-gather] startAgentViaHub: Hub returned 202 with env requirements")
			util.Debugf("[env-gather]   required: %v", resp.EnvGather.Required)
			util.Debugf("[env-gather]   needs: %v", resp.EnvGather.Needs)
		}

		// Resolve agent ID for cleanup in case env-gather is aborted.
		envGatherAgentID := ""
		if resp.Agent != nil {
			envGatherAgentID = resp.Agent.ID
		}
		if envGatherAgentID == "" && resp.EnvGather != nil {
			envGatherAgentID = resp.EnvGather.AgentID
		}

		// cleanupProvisioningAgent removes a partially-created agent from the
		// Hub. It runs only through cleanup, which skips it once the env has
		// been submitted: the submit is where the Hub launches the agent.
		cleanupProvisioningAgent := func() {
			if envGatherAgentID == "" {
				return
			}
			delCtx, delCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer delCancel()
			delErr := hubCtx.Client.ProjectAgents(projectID).Delete(delCtx, envGatherAgentID, &hubclient.DeleteAgentOptions{
				DeleteFiles: true,
			})
			if delErr != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to clean up provisioning agent %s: %v\n", envGatherAgentID, delErr)
			} else if debugMode {
				util.Debugf("[env-gather] cleaned up provisioning agent %s after env-gather failure", envGatherAgentID)
			}
		}

		cleanup := newEnvGatherCleanup(cleanupProvisioningAgent)

		// Install a signal handler so Ctrl+C during interactive prompting
		// still cleans up the provisioning agent instead of leaving it
		// orphaned. Once the env has been submitted the agent may be
		// starting, so it is left alone.
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

		// Watch for interrupt in the background; clean up and exit if triggered.
		envGatherDone := make(chan struct{})
		go func() {
			select {
			case <-sigCh:
				fmt.Fprintln(os.Stderr, "\nInterrupted.")
				if cleanup.cleanupIfUnsubmitted() {
					fmt.Fprintln(os.Stderr, "Cleaned up the provisioning agent.")
				} else {
					fmt.Fprintf(os.Stderr, "The env was already submitted; agent '%s' may be starting and was not deleted.\n", agentName)
				}
				os.Exit(130) // 128 + SIGINT(2)
			case <-envGatherDone:
				// Normal completion — goroutine exits.
			}
		}()

		submitResp, err := gatherAndSubmitEnvGuarded(ctx, hubCtx, projectID, resp, cleanup)

		// Stop the signal handler and goroutine now that env-gather is done.
		signal.Stop(sigCh)
		close(envGatherDone)

		if err != nil {
			// Delete only when nothing was submitted or the Hub definitely
			// refused the submit; otherwise the launch may be running on
			// the Hub, so report that instead (ptone/scion#4007).
			if !envGatherCleanupSafe(err) {
				return wrapHubError(envSubmitOutcomeUnknownError(agentName, err, func(ctx context.Context) (*hubclient.Agent, error) {
					return hubCtx.Client.ProjectAgents(projectID).Get(ctx, agentName)
				}))
			}
			// cleanupAfterFailure re-checks envGatherCleanupSafe so the
			// guard is safe on its own; the check is pure and cheap.
			cleanup.cleanupAfterFailure(err)
			return fmt.Errorf("env-gather failed: %w", err)
		}
		// Replace response with the finalized one, carrying forward any
		// advisory warnings from the initial 202 response (deduplicated).
		initialWarnings := resp.Warnings
		resp = submitResp
		if resp == nil || resp.Agent == nil || (resp.Agent.ID == "" && resp.Agent.Slug == "") {
			return wrapHubError(fmt.Errorf("failed to start agent '%s': Hub returned an empty response after env submit with no agent created", agentName))
		}
		if len(initialWarnings) > 0 {
			resp.Warnings = mergeUniqueWarnings(initialWarnings, resp.Warnings)
		}
	}

	// Print info line when broker was auto-resolved (not explicitly specified)
	if !isJSONOutput() {
		printAutoResolvedBroker(ctx, hubCtx, runtimeBrokerID, req.RuntimeBrokerID, resp)
	}

	// Workspace bootstrap: walk, sync-to, upload, and finalize only when the
	// Hub directs us to via WorkspaceUploadRequired.
	workspaceFinalized := false
	remainingWarnings := resp.Warnings
	if resp.WorkspaceUploadRequired {
		agentID := ""
		if resp.Agent != nil {
			agentID = resp.Agent.ID
		}
		if agentID == "" {
			return fmt.Errorf("failed to finalize workspace bootstrap: the hub returned no agent ID for '%s'", agentName)
		}
		// An agent this start created is removed when its workspace
		// bootstrap fails, so it is not left provisioning. An agent that
		// existed before the start (same ID) is left in place, and so is
		// one whose existence before the start could not be checked.
		createdByStart, existenceUnknown := false, false
		switch {
		case existing != nil:
			createdByStart = existing.ID != agentID
		case apiclient.IsNotFoundError(getErr):
			createdByStart = true
		default:
			existenceUnknown = true
		}
		removeProvisioningAgent := func() {
			if existenceUnknown {
				fmt.Fprintf(os.Stderr, "Warning: provisioning agent '%s' was not removed after the failed workspace bootstrap: could not check whether it existed before this start; if it is not wanted, remove it with 'scion delete %s'\n", agentName, agentName)
				return
			}
			if !createdByStart {
				return
			}
			delCtx, delCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer delCancel()
			if delErr := hubCtx.Client.ProjectAgents(projectID).Delete(delCtx, agentID, &hubclient.DeleteAgentOptions{DeleteFiles: true}); delErr != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to clean up provisioning agent '%s': %v\n", agentName, delErr)
				return
			}
			statusf("Removed provisioning agent '%s' after the failed workspace bootstrap.\n", agentName)
		}

		scanStart := time.Now()
		projectDir, workspaceFiles, _, err := collectBootstrapWorkspace(hubCtx.ProjectPath, projectPath)
		if err != nil {
			removeProvisioningAgent()
			return fmt.Errorf("failed to collect workspace files: %w", err)
		}
		if debugMode && projectDir != "" {
			util.Debugf("[workspace-scan] non-git project at %s: collected %d files in %s", projectDir, len(workspaceFiles), time.Since(scanStart))
		}
		if projectDir == "" || len(workspaceFiles) == 0 {
			removeProvisioningAgent()
			return fmt.Errorf("failed to collect workspace files: workspace directory has no files to upload")
		}

		workspaceRoot, err := os.OpenRoot(projectDir)
		if err != nil {
			removeProvisioningAgent()
			return fmt.Errorf("failed to open workspace directory %s: %w", projectDir, err)
		}
		defer func() { _ = workspaceRoot.Close() }()

		syncResp, err := hubCtx.Client.Workspace().SyncTo(ctx, agentID, workspaceFiles)
		if err != nil {
			removeProvisioningAgent()
			return fmt.Errorf("failed to initiate workspace bootstrap upload: %w", err)
		}

		if len(syncResp.UploadURLs) > 0 {
			statusf("Uploading workspace (%d files)...\n", len(syncResp.UploadURLs))
			tc := transfer.NewClient(nil)
			uploadErr := tc.UploadFiles(ctx, workspaceRoot, workspaceFiles, syncResp.UploadURLs, func(file transfer.FileInfo, bytesTransferred int64) error {
				if bytesTransferred == file.Size {
					statusf("  Uploaded: %s\n", file.Path)
				}
				return nil
			})
			if uploadErr != nil {
				removeProvisioningAgent()
				return fmt.Errorf("failed to upload workspace files: %w", uploadErr)
			}
		}

		// Finalize: triggers broker dispatch. The route takes the agent ID.
		manifest := transfer.BuildManifest(workspaceFiles)
		finalizeResp, err := hubCtx.Client.Workspace().FinalizeSyncTo(ctx, agentID, manifest)
		if err != nil {
			if apiErr, ok := asIncompleteCreate(err); ok {
				return incompleteCreateError(agentName, apiErr)
			}
			removeProvisioningAgent()
			return fmt.Errorf("failed to finalize workspace bootstrap: %w", err)
		}
		for _, line := range workspaceFinalizeNotice(finalizeResp.FilesApplied, finalizeResp.Warnings) {
			statusln(line)
		}
		workspaceFinalized = true
	}

	return finishHubStart(hubCtx, projectID, agentName, resume, restarted, resp, remainingWarnings, workspaceFinalized)
}

// finishHubStart completes a Hub start after the create (and any workspace
// finalize): it waits for the launch when needed, reports the result, and
// attaches with --attach. restarted reports a stopped agent restarted in
// place, so the success line matches the "Restarting" action word.
// textWarnings are the create warnings still to print in text output (those
// not already shown as workspace notices); JSON output carries all of
// resp.Warnings.
func finishHubStart(hubCtx *HubContext, projectID, agentName string, resume, restarted bool, resp *hubclient.CreateAgentResponse, textWarnings []string, workspaceFinalized bool) error {
	if resp == nil || resp.Agent == nil || (resp.Agent.ID == "" && resp.Agent.Slug == "") {
		return wrapHubError(fmt.Errorf("failed to start agent '%s': Hub returned an empty response with no agent created", agentName))
	}

	// Decide whether to wait for the agent to reach running:
	//   - after a workspace finalize, which dispatches the start;
	//   - when the Hub accepted the create for an asynchronous launch;
	//   - with --attach, which needs a running agent.
	// A synchronous answer from a Hub without async launch needs no wait,
	// exactly as before. --no-wait returns once the Hub has accepted.
	needWait := workspaceFinalized || launchActive(resp.Agent) || (attach && !isJSONOutput())
	if startNoWait && !attach {
		needWait = false
	}
	// --wait-ready needs the agent running first.
	if startWaitReady {
		needWait = true
	}
	waitStart := time.Now()

	// When we are not polling for a launch, verify the create response itself
	// did not already report a failed agent or failed launch; otherwise
	// scion start would print success and exit 0.
	if !needWait && !workspaceFinalized {
		if done, err := launchOutcome(agentName, resp.Agent, ""); done && err != nil {
			for _, w := range textWarnings {
				fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
			}
			return err
		}
	}

	finalAgent := resp.Agent
	// notFollowed is set when the Hub accepted the launch but the wait could
	// not follow it to running (status not readable, or still launching at
	// the wait deadline). The start is then reported as accepted and exits
	// 0, so a caller does not retry a launch that is going on. --attach
	// needs a running agent, so it keeps the error.
	notFollowed := ""
	// launchReportable is false when finalAgent's launch is not the start
	// being reported (the create answer predates a workspace finalize).
	launchReportable := true
	// statusRead is false when the wait never read the agent, so only the
	// create answer is known.
	statusRead := true
	if needWait {
		statusf("Waiting for agent '%s' to start...\n", agentName)
		var progress io.Writer
		if !isJSONOutput() {
			progress = os.Stderr
		}
		// The create response's agent seeds the wait budget unless it was
		// superseded by a workspace finalize.
		budgetFrom := resp.Agent
		if workspaceFinalized {
			budgetFrom = nil
		}
		// The start was accepted when the create answer shows an active
		// launch or a finalize dispatched it. Only the former names the
		// launch: the create answer predates a finalize's start, and an
		// ended launch is an earlier one.
		launchID := ""
		if launchActive(resp.Agent) && !workspaceFinalized {
			launchID = resp.Agent.Launch.ID
		}
		// Ctrl-C (or SIGTERM) stops waiting only; the launch continues on
		// the Hub.
		accepted := launchActive(resp.Agent) || workspaceFinalized
		// A launch the create answer already shows ended is an earlier
		// attempt (a synchronous answer, or before a finalize's start):
		// its error must not end this wait.
		priorLaunchID := ""
		if resp.Agent != nil && resp.Agent.Launch != nil && !resp.Agent.Launch.Active {
			priorLaunchID = resp.Agent.Launch.ID
		}
		waited, err := waitForAgentLaunchWithSignals(launchWaitOptions{
			AgentName:     agentName,
			BudgetFrom:    budgetFrom,
			Accepted:      accepted,
			LaunchID:      launchID,
			PriorLaunchID: priorLaunchID,
			Get: func(ctx context.Context) (*hubclient.Agent, error) {
				return hubCtx.Client.ProjectAgents(projectID).Get(ctx, agentName)
			},
			Timeout:  startWaitTimeout,
			Progress: progress,
		})
		note, ok := acceptedLaunchNotFollowed(err)
		switch {
		case err == nil:
			finalAgent = waited
		case ok && accepted && !attach:
			notFollowed = note
			if waited != nil {
				finalAgent = waited
			} else {
				statusRead = false
				launchReportable = !workspaceFinalized
			}
		default:
			for _, w := range textWarnings {
				fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
			}
			return err
		}
	}

	// --wait-ready: once running, wait until the harness accepts input. A
	// launch the wait could not follow to running is not ready either.
	var readyErr error
	if startWaitReady {
		if notFollowed != "" {
			p := readyProbe{}
			if finalAgent != nil {
				p = hubReadyProbe(finalAgent)
			}
			readyErr = &waitReadyTimeoutError{Agent: agentName, Timeout: remainingWaitReadyTimeout(waitStart), Phase: p.Phase, Activity: p.Activity}
		} else {
			var progress io.Writer
			if !isJSONOutput() {
				progress = os.Stderr
			}
			var last *hubclient.Agent
			_, readyErr = waitForAgentAcceptsInput(context.Background(), waitReadyOptions{
				AgentName: agentName,
				Get: func(ctx context.Context) (readyProbe, error) {
					a, err := hubCtx.Client.ProjectAgents(projectID).Get(ctx, agentName)
					if err != nil || a == nil {
						return readyProbe{}, fmt.Errorf("fetching agent: %w", err)
					}
					last = a
					return hubReadyProbe(a), nil
				},
				Timeout:  remainingWaitReadyTimeout(waitStart),
				Progress: progress,
			})
			if last != nil {
				finalAgent = last
				statusRead = true
			}
		}
	}

	// A status that was never read leaves only the create answer, whose
	// phase predates the launch.
	phaseKnown := statusRead
	// After a finalize without waiting, the create answer predates the
	// dispatched start; report the agent's current state instead.
	if workspaceFinalized && !needWait {
		getCtx, getCancel := context.WithTimeout(context.Background(), launchFetchTimeout)
		current, getErr := hubCtx.Client.ProjectAgents(projectID).Get(getCtx, agentName)
		getCancel()
		if getErr == nil && current != nil {
			finalAgent = current
		} else {
			phaseKnown = false
		}
	}

	displayStatus := "started"
	switch {
	case restarted:
		displayStatus = "restarted"
	case resume:
		displayStatus = "resumed"
	}
	launching := !needWait && launchActive(finalAgent)
	if workspaceFinalized && !needWait && !agentIsRunning(finalAgent, phaseKnown) {
		launching = true
	}
	if notFollowed != "" {
		launching = true
	}
	message := fmt.Sprintf("Agent '%s' %s via Hub.", agentName, displayStatus)
	if resp.AlreadyRunning {
		message = fmt.Sprintf("Agent '%s' is already running.", agentName)
	} else if launching {
		message = fmt.Sprintf("Agent '%s' accepted by Hub and launching.", agentName)
	}

	// With --attach after a workspace upload, the session is attached
	// without a JSON document, as before.
	if isJSONOutput() && (!attach || !workspaceFinalized) {
		result := ActionResult{
			Status:   "success",
			Command:  "start",
			Agent:    agentName,
			Message:  message,
			Warnings: resp.Warnings,
			Details:  map[string]interface{}{},
		}
		if resp.AlreadyRunning {
			result.Details["alreadyRunning"] = true
		}
		if finalAgent != nil {
			result.Details["slug"] = finalAgent.Slug
			phase, activity := hubAgentPhaseActivity(finalAgent.Phase, finalAgent.Activity, finalAgent.Status)
			if phaseKnown {
				result.Details["phase"] = phase
				if activity != "" {
					result.Details["activity"] = activity
				}
			}
			if finalAgent.RuntimeBrokerID != "" {
				result.Details["runtimeBrokerId"] = finalAgent.RuntimeBrokerID
			}
			if notFollowed != "" {
				result.Details["launchNote"] = notFollowed
			}
			if startWaitReady {
				result.Details["ready"] = readyErr == nil
			}
			if launching && launchReportable && finalAgent.Launch != nil {
				result.Details["launchId"] = finalAgent.Launch.ID
				if finalAgent.Launch.Deadline != nil {
					result.Details["launchDeadline"] = finalAgent.Launch.Deadline.UTC().Format(time.RFC3339)
				}
			}
		}
		if err := outputJSON(result); err != nil {
			return err
		}
		return markWaitReadyReported(readyErr)
	}

	statusf("%s\n", message)
	if finalAgent != nil {
		statusf("Agent Slug: %s\n", finalAgent.Slug)
		if phaseKnown {
			phase, _ := hubAgentPhaseActivity(finalAgent.Phase, finalAgent.Activity, finalAgent.Status)
			statusf("Phase: %s\n", phase)
		}
	}
	switch {
	case notFollowed != "":
		statusf("%s\n", notFollowed)
		statusf("Check its status with: scion list\n")
	case launching:
		statusf("Follow the launch with: scion start %s (waits until it is running)\n", agentName)
	}
	for _, w := range textWarnings {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
	}
	if finalAgent != nil && finalAgent.TrajectoryCapture != nil {
		printTrajectoryCaptureNotice(finalAgent.TrajectoryCapture)
	} else if resp.TrajectoryCapture != nil {
		printTrajectoryCaptureNotice(resp.TrajectoryCapture)
	}
	printPendingSecretHint(context.Background(), os.Stderr, hubCtx.Client)
	if startWaitReady {
		if readyErr != nil {
			return readyErr
		}
		statusf("Agent '%s' is ready.\n", agentName)
	}

	if !attach {
		return nil
	}

	// Attach mode: the wait above returned a running agent.
	agentID := ""
	if resp.Agent != nil {
		agentID = resp.Agent.ID
	}
	// agentID keeps the create response's ID unless the fetch returned a
	// non-empty one. Whether the agent can be attached (a managed runtime
	// included) is the Hub preflight's decision, in attachHubSession.
	if finalAgent != nil && finalAgent.ID != "" {
		agentID = finalAgent.ID
	}
	if agentID == "" {
		agentID = agentName
	}

	attachCtx, attachCancel := context.WithTimeout(context.Background(), launchFetchTimeout)
	defer attachCancel()
	return attachHubSession(attachCtx, hubCtx, hubAttachTarget{
		Name: agentName,
		ID:   agentID,
	})
}

// hubCreateRequestTimeout is the client timeout of the agent create request
// that scion start and scion create send, and of the env submit that
// carries the launch when the hub gathers env first. With async launch off,
// the hub answers only once the runtime has created the agent, which can
// take well over hubClientTimeout (a Cloud Run instance create, for
// example), so these requests get a longer timeout. Other hub requests keep
// theirs. It must outlast the hub's synchronous create: one dispatch of up
// to the hub-to-broker request limit (180s, ptone/scion#6829) plus the
// hub's 30s response write slack, about 210s.
var hubCreateRequestTimeout = 4 * time.Minute

func createAgentWithBrokerResolution(ctx context.Context, hubCtx *HubContext, projectID string, req *hubclient.CreateAgentRequest) (*hubclient.CreateAgentResponse, error) {
	createCtx := apiclient.WithRequestTimeout(ctx, hubCreateRequestTimeout)
	for {
		if debugMode {
			util.Debugf("[env-gather] createAgentWithBrokerResolution: sending create request to Hub (project=%s, agent=%s, broker=%s)", projectID, req.Name, req.RuntimeBrokerID)
			if req.Config != nil && len(req.Config.Env) > 0 {
				for k := range req.Config.Env {
					util.Debugf("[env-gather]   request env key: %s", k)
				}
			}
		}

		resp, err := hubCtx.Client.ProjectAgents(projectID).Create(createCtx, req)
		if err == nil {
			if debugMode {
				if resp.EnvGather != nil {
					util.Debugf("[env-gather] createAgentWithBrokerResolution: Hub returned 202 with env-gather requirements")
					util.Debugf("[env-gather]   required: %v", resp.EnvGather.Required)
					util.Debugf("[env-gather]   hubHas: %d keys", len(resp.EnvGather.HubHas))
					util.Debugf("[env-gather]   needs: %v", resp.EnvGather.Needs)
				} else {
					util.Debugf("[env-gather] createAgentWithBrokerResolution: Hub returned success — all env satisfied (no gather needed)")
				}
			}
			return resp, nil
		}

		var apiErr *apiclient.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "no_runtime_broker" {
			if debugMode {
				util.Debugf("[env-gather] createAgentWithBrokerResolution: Hub returned error: %v", err)
			}
			return nil, err
		}

		// Handle ambiguous broker
		availableBrokers, ok := apiErr.Details["availableBrokers"].([]interface{})
		if !ok || len(availableBrokers) == 0 {
			return nil, err
		}

		// Only prompt if interactive and not auto-confirm. Without a
		// terminal, stdin is never read (an idle open stdin would hang);
		// the error names --broker so the caller can pick one.
		if autoConfirm || !isInteractiveTerminal() {
			return nil, &hubError{msg: nonInteractiveBrokerMessage(apiErr.Message, availableBrokers), err: apiErr}
		}

		reader := bufio.NewReader(os.Stdin)

		if len(availableBrokers) == 1 {
			// Single broker available - simple confirmation
			brokerMap, _ := availableBrokers[0].(map[string]interface{})
			name, _ := brokerMap["name"].(string)
			status, _ := brokerMap["status"].(string)
			isDefault, _ := brokerMap["isDefault"].(bool)

			defaultLabel := ""
			if isDefault {
				defaultLabel = " (default)"
			}
			fmt.Fprintf(os.Stderr, "\nUse runtime broker %s (%s)%s? [y/N]: ", name, status, defaultLabel)
			input, err := reader.ReadString('\n')
			if err != nil {
				return nil, fmt.Errorf("failed to read input: %w", err)
			}
			input = strings.TrimSpace(strings.ToLower(input))
			if input != "y" && input != "yes" {
				return nil, fmt.Errorf("operation cancelled")
			}
			req.RuntimeBrokerID, _ = brokerMap["id"].(string)
		} else {
			// Multiple brokers - selection prompt
			fmt.Fprintf(os.Stderr, "\nMultiple runtime brokers available for project:\n")
			for i, h := range availableBrokers {
				brokerMap, _ := h.(map[string]interface{})
				name, _ := brokerMap["name"].(string)
				status, _ := brokerMap["status"].(string)
				isDefault, _ := brokerMap["isDefault"].(bool)
				defaultLabel := ""
				if isDefault {
					defaultLabel = " (default)"
				}
				fmt.Fprintf(os.Stderr, "  [%d] %s (%s)%s\n", i+1, name, status, defaultLabel)
			}
			fmt.Fprintln(os.Stderr)

			for {
				fmt.Fprint(os.Stderr, "Select a broker (or 'c' to cancel): ")
				input, err := reader.ReadString('\n')
				if err != nil {
					return nil, fmt.Errorf("failed to read input: %w", err)
				}

				input = strings.TrimSpace(strings.ToLower(input))
				if input == "c" || input == "cancel" {
					return nil, fmt.Errorf("operation cancelled")
				}

				var choice int
				if _, err := fmt.Sscanf(input, "%d", &choice); err != nil || choice < 1 || choice > len(availableBrokers) {
					fmt.Fprintf(os.Stderr, "Invalid choice. Please enter 1-%d.\n", len(availableBrokers))
					continue
				}

				selectedBroker, _ := availableBrokers[choice-1].(map[string]interface{})
				req.RuntimeBrokerID, _ = selectedBroker["id"].(string)
				break
			}
		}
		// Loop and retry with selected broker
	}
}

// nonInteractiveBrokerMessage renders the error for a no_runtime_broker 422
// when the CLI cannot prompt for a broker (--yes/--non-interactive or no
// TTY). hubMessage is the hub's own explanation (e.g. "Default runtime
// broker is unavailable; specify an alternative"); brokers is the hub's
// non-empty availableBrokers detail, the brokers the caller may use.
//
// The "multiple runtime brokers available" wording is used only when there
// really are several candidates (ptone/scion#2861). With exactly one, the
// hub's reason is kept and that broker is named as the --broker to retry
// with. Broker names are quoted, since a name may contain spaces.
func nonInteractiveBrokerMessage(hubMessage string, brokers []interface{}) string {
	names := make([]string, 0, len(brokers))
	for _, b := range brokers {
		m, ok := b.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		if name == "" {
			name, _ = m["id"].(string)
		}
		if name != "" {
			names = append(names, name)
		}
	}
	hubMessage = strings.TrimSpace(hubMessage)
	// The CLI appends its own --broker hint, so drop the hub's API-level
	// "specify an alternative" tail (pkg/hub resolveRuntimeBroker, "Default
	// runtime broker is unavailable; specify an alternative") rather than
	// stack two instructions.
	if strings.HasSuffix(strings.ToLower(hubMessage), hubSpecifyAlternativeSuffix) {
		hubMessage = strings.TrimSpace(hubMessage[:len(hubMessage)-len(hubSpecifyAlternativeSuffix)])
	}
	if hubMessage == "" {
		hubMessage = "no runtime broker selected"
	}

	if len(brokers) == 1 {
		if len(names) == 1 {
			return fmt.Sprintf("%s: runtime broker %q is available, retry with --broker %q", hubMessage, names[0], names[0])
		}
		return hubMessage + ": specify a broker with --broker <name>"
	}

	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = strconv.Quote(n)
	}
	hint := "multiple runtime brokers available"
	if len(quoted) > 1 {
		hint += " (" + strings.Join(quoted, ", ") + ")"
	}
	hint += ", specify a broker with --broker <name>"
	// hubMultipleBrokersReason matches the hub's generic reason for this
	// case (pkg/hub resolveRuntimeBroker, "Multiple runtime brokers
	// available for this project; specify runtimeBrokerId to select one"),
	// which says the same thing as the hint in API terms; any other reason
	// (e.g. the default broker is unavailable) is kept in front of the hint.
	if strings.HasPrefix(strings.ToLower(hubMessage), hubMultipleBrokersReason) {
		return hint
	}
	return hubMessage + ": " + hint
}

// Lower-cased fragments of pkg/hub resolveRuntimeBroker's no_runtime_broker
// messages that nonInteractiveBrokerMessage recognises. If the hub wording
// changes, the CLI degrades to printing the hub's message plus its own hint.
const (
	hubMultipleBrokersReason    = "multiple runtime brokers available"
	hubSpecifyAlternativeSuffix = "; specify an alternative"
)

// gatherAndSubmitEnv handles the env-gather flow: checks the local environment
// for missing keys and submits gathered values back to the Hub.
func gatherAndSubmitEnv(ctx context.Context, hubCtx *HubContext, projectID string, resp *hubclient.CreateAgentResponse) (*hubclient.CreateAgentResponse, error) {
	return gatherAndSubmitEnvGuarded(ctx, hubCtx, projectID, resp, nil)
}

// gatherAndSubmitEnvGuarded is gatherAndSubmitEnv that marks cleanup
// submitted just before the env submit is sent. A submit failure is
// returned as an *envSubmitError.
func gatherAndSubmitEnvGuarded(ctx context.Context, hubCtx *HubContext, projectID string, resp *hubclient.CreateAgentResponse, cleanup *envGatherCleanup) (*hubclient.CreateAgentResponse, error) {
	// With a target-hub profile the request asked for no env-gather; if
	// the target asks anyway, nothing is gathered from the local
	// environment.
	if hubCtx.profileLocalOnly() {
		return nil, fmt.Errorf("the target hub of profile %q asked for environment values (%s); with a hub profile nothing is gathered from the local environment: set them as secrets or env on the target hub", hubCtx.TargetProfile, strings.Join(resp.EnvGather.Needs, ", "))
	}
	gather := resp.EnvGather
	agentID := gather.AgentID
	if agentID == "" && resp.Agent != nil {
		agentID = resp.Agent.ID
	}

	// Display Hub warnings about resolution mismatches
	if len(gather.HubWarnings) > 0 {
		for _, w := range gather.HubWarnings {
			fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
		}
	}

	// Print summary of env status
	if len(gather.HubHas) > 0 {
		statusln("\nEnvironment variables already provided:")
		for _, src := range gather.HubHas {
			statusf("  %s — provided by Hub (%s)\n", src.Key, src.Scope)
		}
	}
	// Try to satisfy needed keys from local environment
	gatheredEnv := make(map[string]string)
	var missingKeys []string
	for _, key := range gather.Needs {
		if val := os.Getenv(key); val != "" {
			gatheredEnv[key] = val
		} else {
			missingKeys = append(missingKeys, key)
		}
	}

	if len(gatheredEnv) > 0 {
		statusln("\nRequired variables for this agent were not provided in the template, hub, or broker, but are available in our current environment:")
		for key := range gatheredEnv {
			statusf("  %s — found in local environment\n", key)
		}
	}

	// Categorize missing keys into promptable secrets, file secrets, and env-only
	var secretEligible []string // can prompt interactively
	var fileSecrets []string    // file-type secrets, guide to scion hub secret set --type file
	var envOnly []string        // not secret-eligible, must fail
	for _, key := range missingKeys {
		if gather.SecretInfo != nil {
			if info, ok := gather.SecretInfo[key]; ok {
				if info.Type == "file" {
					fileSecrets = append(fileSecrets, key)
				} else {
					secretEligible = append(secretEligible, key)
				}
				continue
			}
		}
		envOnly = append(envOnly, key)
	}

	// Interactive prompting for secret-eligible keys
	var promptedCount int
	if len(secretEligible) > 0 && isInteractiveTerminal() && !nonInteractive {
		statusln("\nThe following secrets are required and not in the local environment.")
		statusln("You can enter them now (input is hidden):")
		for _, key := range secretEligible {
			if gather.SecretInfo != nil {
				if info, ok := gather.SecretInfo[key]; ok && info.Description != "" {
					statusf("  %s: %s\n", key, info.Description)
				}
			}
			fmt.Fprintf(os.Stderr, "  Enter value for %s: ", key)
			secret, err := readSecretFunc(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr) // newline after hidden input
			if err != nil {
				return nil, fmt.Errorf("failed to read secret for %s: %w", key, err)
			}
			val := strings.TrimSpace(string(secret))
			if val == "" {
				// Empty input — will be handled below as unsatisfied
				continue
			}
			gatheredEnv[key] = val
			promptedCount++
		}
	}

	// Determine which keys remain unsatisfied after prompting
	var unsatisfied []string
	for _, key := range secretEligible {
		if _, ok := gatheredEnv[key]; !ok {
			unsatisfied = append(unsatisfied, key)
		}
	}

	// File-type secrets cannot be entered interactively
	if len(fileSecrets) > 0 && !isJSONOutput() {
		fmt.Fprintln(os.Stderr)
		for _, key := range fileSecrets {
			desc := ""
			if gather.SecretInfo != nil {
				if info, ok := gather.SecretInfo[key]; ok && info.Description != "" {
					desc = ": " + info.Description
				}
			}
			fmt.Fprintf(os.Stderr, "  %s — file-type secret, cannot be entered interactively%s\n", key, desc)
			fmt.Fprintf(os.Stderr, "    scion hub secret set --type file %s @./path/to/file\n", key)
		}
	}

	// Fail if there are any unsatisfied keys
	allUnsatisfied := append(append(envOnly, fileSecrets...), unsatisfied...)
	if len(allUnsatisfied) > 0 {
		if !isJSONOutput() {
			if len(envOnly) > 0 {
				fmt.Fprintln(os.Stderr)
				for _, key := range envOnly {
					fmt.Fprintf(os.Stderr, "  %s — MISSING (not in local environment)\n", key)
				}
			}
			if len(unsatisfied) > 0 {
				fmt.Fprintln(os.Stderr)
				for _, key := range unsatisfied {
					fmt.Fprintf(os.Stderr, "  %s — MISSING (secret not entered)\n", key)
				}
			}
			fmt.Fprintf(os.Stderr, "\nTo set missing variables on the Hub, use:\n")
			for _, key := range allUnsatisfied {
				if gather.SecretInfo != nil {
					if info, ok := gather.SecretInfo[key]; ok {
						if info.Type == "file" {
							fmt.Fprintf(os.Stderr, "  scion hub secret set --type file %s @./path/to/file\n", key)
						} else {
							fmt.Fprintf(os.Stderr, "  scion hub secret set %s <value>\n", key)
						}
						continue
					}
				}
				fmt.Fprintf(os.Stderr, "  scion hub env set %s <value>\n", key)
			}
			fmt.Fprintln(os.Stderr)
		}
		return nil, fmt.Errorf("cannot satisfy required environment variables: %v", allUnsatisfied)
	}

	if len(gatheredEnv) == 0 {
		// All keys were already satisfied by Hub/Broker — should not reach here
		return resp, nil
	}

	// A non-interactive CLI sends local environment values only with the
	// explicit --send-env opt-in; without it nothing is sent.
	if envSendNeedsOptIn() && !sendEnvFlag {
		return nil, envSendOptInError(gatheredEnv)
	}

	// In interactive mode, confirm before sending env vars
	prompted := isInteractiveTerminal() && !autoConfirm
	if prompted {
		reader := bufio.NewReader(os.Stdin)
		fmt.Fprintf(os.Stderr, "\nSend %d environment value(s) to use in provisioning this agent? (will not be stored) [Y/n]: ", len(gatheredEnv))
		input, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("failed to read input: %w", err)
		}
		input = strings.TrimSpace(strings.ToLower(input))
		if input == "n" || input == "no" {
			return nil, fmt.Errorf("env-gather cancelled by user")
		}
	}

	// The text-mode prompt follows the list of keys found locally. In
	// every other case (--yes, --format json, a non-interactive send
	// with --send-env) the keys are named here, on stderr only.
	if prompted && !isJSONOutput() {
		statusf("Submitting %d gathered environment value(s)...\n", len(gatheredEnv))
	} else {
		fmt.Fprintln(os.Stderr, envSendNamesLine(gatheredEnv))
	}

	// Submit gathered env to Hub. From here the Hub may launch the agent.
	// A context that already ended sends nothing: report it as a failure
	// before the submit, so the agent is cleaned up as before.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("env submit not sent: %w", err)
	}
	if !cleanup.markSubmitted() {
		return nil, errEnvGatherInterrupted
	}
	// The submit carries the launch, which the hub can run synchronously,
	// so it gets the create request's longer timeout.
	submitResp, err := hubCtx.Client.ProjectAgents(projectID).SubmitEnv(apiclient.WithRequestTimeout(ctx, hubCreateRequestTimeout), agentID, &hubclient.SubmitEnvRequest{
		Env: gatheredEnv,
	})
	if err != nil {
		return nil, &envSubmitError{err: err}
	}

	if debugMode {
		util.Debugf("[env-gather] gatherAndSubmitEnv: submitted %d env var(s), agent should now start", len(gatheredEnv))
	}

	// Show persistence tip if any secrets were entered interactively
	if promptedCount > 0 {
		statusln("\nTip: To avoid entering secrets each time, store them permanently:")
		for _, key := range secretEligible {
			if _, ok := gatheredEnv[key]; ok {
				statusf("  scion hub secret set %s <value>\n", key)
			}
		}
	}

	return submitResp, nil
}

// printAutoResolvedBroker prints an info line when the broker was auto-resolved
// (i.e., the user didn't explicitly pass --broker and didn't interactively select one).
// This covers the project default, hub default, and auto-selection tiers.
func printAutoResolvedBroker(ctx context.Context, hubCtx *HubContext, flagBrokerID, reqBrokerID string, resp *hubclient.CreateAgentResponse) {
	// Only print when the broker was auto-resolved (not explicitly specified or interactively selected)
	if flagBrokerID != "" || reqBrokerID != "" {
		return
	}
	if resp == nil || resp.Agent == nil || resp.Agent.RuntimeBrokerID == "" {
		return
	}
	if resp.BrokerSelectionTier == api.BrokerSelectionTierExplicit {
		return
	}

	brokerName := resp.Agent.RuntimeBrokerName
	if brokerName == "" && hubCtx != nil && hubCtx.Client != nil {
		// Fallback: fetch broker name from Hub
		if broker, err := hubCtx.Client.RuntimeBrokers().Get(ctx, resp.Agent.RuntimeBrokerID); err == nil {
			brokerName = broker.Name
		}
	}
	brokerLabel := brokerName
	if brokerLabel == "" {
		brokerLabel = resp.Agent.RuntimeBrokerID
	}

	switch resp.BrokerSelectionTier {
	case api.BrokerSelectionTierProjectDefault:
		statusf("Using project default broker %s\n", brokerLabel)
	case api.BrokerSelectionTierHubDefault:
		statusf("Using hub default broker %s\n", brokerLabel)
	case api.BrokerSelectionTierAuto:
		statusf("Auto-selected broker %s\n", brokerLabel)
	default:
		statusf("Using default broker %s\n", brokerLabel)
	}
}

// splitCommaList normalises a repeatable string-slice flag into a flat list of
// values. Each occurrence of the flag is additionally split on commas, so the
// historical comma-separated form and the repeatable form are both accepted and
// may be freely mixed:
//
//	--scopes a,b            -> ["a", "b"]
//	--scopes a --scopes b   -> ["a", "b"]
//	--scopes a,b --scopes c -> ["a", "b", "c"]
//
// Surrounding whitespace is trimmed and empty entries are dropped.
func splitCommaList(values []string) []string {
	var out []string
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// agentIsRunning reports whether a is known to be in the running phase.
func agentIsRunning(a *hubclient.Agent, phaseKnown bool) bool {
	if a == nil || !phaseKnown {
		return false
	}
	phase, _ := hubAgentPhaseActivity(a.Phase, a.Activity, a.Status)
	return phase == string(state.PhaseRunning)
}

// mergeUniqueWarnings concatenates two warning slices while preserving order
// and removing empty or duplicate entries.
func mergeUniqueWarnings(first, second []string) []string {
	seen := make(map[string]struct{}, len(first)+len(second))
	merged := make([]string, 0, len(first)+len(second))
	for _, list := range [][]string{first, second} {
		for _, w := range list {
			if w == "" {
				continue
			}
			if _, ok := seen[w]; ok {
				continue
			}
			seen[w] = struct{}{}
			merged = append(merged, w)
		}
	}
	return merged
}

// checkDisableTelemetryAllowed checks resolved project settings before sending
// --disable-telemetry to a Hub. If the Hub reports telemetry is locked by the
// hub operator, fail fast with a clear CLI message; if the endpoint is
// unavailable (e.g. older Hub), fall through to the Hub's create validation.
func checkDisableTelemetryAllowed(parentCtx context.Context, client hubclient.Client, projectID string) error {
	if client == nil || projectID == "" {
		return nil
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 5*time.Second)
	defer cancel()
	resolved, err := client.Projects().GetResolvedSettings(ctx, projectID)
	if err != nil || resolved == nil {
		return nil
	}
	if entry, ok := resolved.Settings[store.AnnotationProjectTelemetryEnabled]; ok && entry.LockedBy != nil && *entry.LockedBy == "hub" {
		return fmt.Errorf("cannot use --disable-telemetry: telemetry is enforced by the hub operator")
	}
	return nil
}
