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

package hubsync

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	sciontoolhub "github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"gopkg.in/yaml.v3"
)

// debugf prints a debug message if debug mode is enabled.
func debugf(format string, args ...interface{}) {
	util.DebugfTagged("hubsync", format, args...)
}

// warnOut is where warnf writes. When nil, warnf writes to the current
// os.Stderr. Tests set it to capture output.
var warnOut io.Writer

// warnf reports a best-effort hubsync step that failed but did not stop
// the command. Unlike debugf it is always shown, on stderr so it never
// mixes with structured stdout output.
func warnf(format string, args ...interface{}) {
	out := warnOut
	if out == nil {
		out = os.Stderr
	}
	// The message can quote an error carrying a hub URL; it is shown
	// without the URL's user info.
	_, _ = fmt.Fprintf(out, "Warning: %s\n", config.RedactURLsIn(fmt.Sprintf(format, args...)))
}

// AgentRef holds both name and ID for an agent.
// Name is used for display, ID is used for API calls.
type AgentRef struct {
	Name string
	ID   string
}

// SyncResult represents the result of comparing local and Hub agents.
type SyncResult struct {
	ToRegister []string   // Local agents to register on Hub
	ToRemove   []AgentRef // Hub agents (for this broker) to remove (with IDs for API)
	InSync     []string   // Agents already in sync
	Pending    []AgentRef // Hub agents in pending status (not yet started, no local artifacts expected)
	RemoteOnly []AgentRef // Hub agents created by other brokers after our last sync (no action needed)
	StaleLocal []string   // Local artifacts that are older than/equal to last sync (informational only)
	ServerTime time.Time  // Hub server time from the list response (for clock-skew-safe watermarks)
}

// IsInSync returns true if there are no agents to sync.
func (r *SyncResult) IsInSync() bool {
	return len(r.ToRegister) == 0 && len(r.ToRemove) == 0
}

// ExcludeAgent returns a new SyncResult with the specified agent excluded from
// ToRegister, ToRemove, and Pending lists. This is used when operating on a specific agent
// so that the sync check doesn't require syncing the target of the operation.
func (r *SyncResult) ExcludeAgent(agentName string) *SyncResult {
	return r.ExcludeAgents([]string{agentName})
}

// ExcludeAgents returns a new SyncResult with the specified agents excluded from
// all actionable and informational buckets. This is used when operating on one
// or more agents so sync gating does not block on the current targets.
func (r *SyncResult) ExcludeAgents(agentNames []string) *SyncResult {
	if len(agentNames) == 0 {
		return r
	}

	excluded := make(map[string]struct{}, len(agentNames))
	for _, name := range agentNames {
		if strings.TrimSpace(name) == "" {
			continue
		}
		excluded[name] = struct{}{}
	}
	if len(excluded) == 0 {
		return r
	}

	result := &SyncResult{
		InSync:     r.InSync,
		ServerTime: r.ServerTime,
	}

	for _, name := range r.ToRegister {
		if _, skip := excluded[name]; !skip {
			result.ToRegister = append(result.ToRegister, name)
		}
	}

	for _, ref := range r.ToRemove {
		if _, skip := excluded[ref.Name]; !skip {
			result.ToRemove = append(result.ToRemove, ref)
		}
	}

	for _, ref := range r.Pending {
		if _, skip := excluded[ref.Name]; !skip {
			result.Pending = append(result.Pending, ref)
		}
	}

	for _, ref := range r.RemoteOnly {
		if _, skip := excluded[ref.Name]; !skip {
			result.RemoteOnly = append(result.RemoteOnly, ref)
		}
	}

	for _, name := range r.StaleLocal {
		if _, skip := excluded[name]; !skip {
			result.StaleLocal = append(result.StaleLocal, name)
		}
	}

	return result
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
	// CredentialKind records which authentication mechanism createHubClient
	// selected for Client, so a caller that needs to know "is this actually
	// an agent token" — not just "is the CLI running in agent mode" — can
	// check it directly instead of inferring it from CLI mode
	// (ptone/scion#2146). It is purely observational: it
	// must never be used to change auth priority or behavior, only to let a
	// caller-side guard key on the credential that's actually in use.
	CredentialKind CredentialKind
}

// CredentialKind identifies which authentication mechanism createHubClient
// selected. See HubContext.CredentialKind.
type CredentialKind string

const (
	// CredentialKindUnknown is the zero value: no HubContext was built via a
	// path that records this (e.g. a test double), or the field predates
	// this HubContext.
	CredentialKindUnknown CredentialKind = ""
	// CredentialKindOAuth is a human (user) OAuth login
	// (`scion hub auth login`), via credentials.GetAccessToken.
	CredentialKindOAuth CredentialKind = "oauth"
	// CredentialKindAgentToken is an actual agent identity token — the
	// canonical token file, or the SCION_AUTH_TOKEN bootstrap env var.
	CredentialKindAgentToken CredentialKind = "agent_token"
	// CredentialKindHubToken is a bearer token from the SCION_HUB_TOKEN env
	// var — normally a user personal access token (`scion_pat_...`), or a
	// bootstrap bearer token; never an agent identity token (this matters
	// because the agent-mode --all guard's correctness rests on hub_token
	// being treated as a non-agent-token credential).
	CredentialKindHubToken CredentialKind = "hub_token"
	// CredentialKindDevAuto covers both dev-auth paths: the automatic
	// localhost dev-token override that takes priority over a non-dev agent
	// token for a non-hub-managed agent, and the final SCION_DEV_TOKEN/
	// ~/.scion/dev-token fallback when no other credential is configured.
	// Either way the effective caller is a dev-auth identity, not an agent
	// token.
	CredentialKindDevAuto CredentialKind = "dev_auto"
	// CredentialKindNone means no credential is sent: none is configured
	// for the hub, and it is not a loopback hub, the only kind a dev token
	// is sent to.
	CredentialKindNone CredentialKind = "none"
)

// EnsureHubReadyOptions configures the behavior of EnsureHubReady.
type EnsureHubReadyOptions struct {
	// AutoConfirm auto-confirms all prompts.
	AutoConfirm bool
	// NonInteractive (--non-interactive) makes prompts without a
	// deterministic answer, such as several matching Hub projects, return
	// an error instead of picking one.
	NonInteractive bool
	// EndpointOverride is the Hub endpoint the caller resolved. It takes
	// precedence over SCION_HUB_ENDPOINT and SCION_HUB_URL; settings are
	// never read for the endpoint.
	EndpointOverride string
	// ExplicitProject reports that projectPath came from the --project / -g
	// or --global flag. Only flag handling sets it: a caller passing a
	// directory it resolved itself is not an explicit target and keeps
	// SCION_PROJECT_ID in a hub-connected container (ptone/scion#3123).
	ExplicitProject bool
	// HubFromContext reports that the endpoint (EndpointOverride) is the hub
	// selected with 'scion use', not one given with --hub or found in
	// settings. For a project already linked to a hub (hub.projectId set)
	// but not known to this hub, EnsureHubReady then does not link or
	// register it: it returns the "project must be linked" error, so the
	// context's hub never rewrites the project's link.
	HubFromContext bool
	// RecordLink, when set, is called after EnsureHubReady registered or
	// linked the project at projectPath on the hub at endpoint, with the
	// ID the hub knows the project by. The CLI uses it to record the link
	// in its hub list when the hub came from its current context, so the
	// project keeps resolving to that hub after a hub switch.
	RecordLink func(endpoint, hubProjectID, projectPath string, isGlobal bool)
	// SkipProjectLink makes EnsureHubReady return a hub context without
	// binding the project to the hub: no project_id is generated, nothing is
	// linked or registered, and the broker's provider path is not updated.
	// The unlinked, linked-elsewhere and health checks still run. The
	// registration check, and with it the not-found refusal for a user
	// access token on a project that is not linked elsewhere, is skipped:
	// the hub authorizes a global-scope write itself. The returned context
	// has an empty ProjectID. The CLI sets it for global-scope uploads
	// (--global), which never read a project ID.
	SkipProjectLink bool
}

// ErrProjectUnlinked is returned by EnsureHubReady for a project whose
// settings say it was unlinked from the hub (hub.linked=false, written by
// 'scion hub unlink').
var ErrProjectUnlinked = errors.New("this project was unlinked from the Hub; run 'scion hub link' to re-link it, or manage its agents on the hub with --project <hub-slug>")

// HubNotConfiguredError is returned when a command needs a hub and no hub
// endpoint is configured (flag, environment or the hub list). It is a type
// rather than errors.New so the user-facing sentence can keep its capital
// letter and full stop. Migration is set for a project that still has
// agents from local-only mode and has never been linked: the message then
// explains that local-only mode was removed.
type HubNotConfiguredError struct {
	Migration bool
}

func (e *HubNotConfiguredError) Error() string {
	if e.Migration {
		return MigrationNotice
	}
	return "No hub selected. Add one with 'scion hub add <name> <url>', start a local hub with 'scion server start', or pick one with 'scion use --hub <name>'."
}

// ErrHubNotConfigured is the plain HubNotConfiguredError value. Match any
// HubNotConfiguredError with errors.As, or this value with errors.Is.
var ErrHubNotConfigured error = &HubNotConfiguredError{}

// Is makes errors.Is(err, ErrHubNotConfigured) true for every
// HubNotConfiguredError, with or without the migration text.
func (e *HubNotConfiguredError) Is(target error) bool {
	_, ok := target.(*HubNotConfiguredError)
	return ok
}

// MigrationNotice is shown in place of the plain not-configured error to a
// user whose project still has agents from local-only mode.
const MigrationNotice = "Local-only mode has been removed: scion now runs agents through a hub. " +
	"Run 'scion server start' (the first run opens setup), then rerun this command; " +
	"this project links automatically and existing agents are imported. " +
	"See " + LocalModeRemovalDocsURL + "."

// LocalModeRemovalDocsURL is the migration page for the local-only mode
// removal.
const LocalModeRemovalDocsURL = "https://googlecloudplatform.github.io/scion/reference/local-mode-removal/"

// LocalServerNotRunningError is returned when the configured endpoint is the
// local workstation hub and nothing answers there.
type LocalServerNotRunningError struct {
	Endpoint string
	Err      error
}

func (e *LocalServerNotRunningError) Error() string {
	return "Local scion server is not running. Start it with 'scion server start'."
}

func (e *LocalServerNotRunningError) Unwrap() error { return e.Err }

// notConfiguredError returns the HubNotConfiguredError for a project: the
// migration text when the project was never linked and still has agent
// directories from local-only mode, the plain one-liner otherwise.
func notConfiguredError(projectPath string, isGlobal bool) error {
	if projectPath != "" && ProjectLinkedSetting(projectPath, isGlobal) == nil {
		if agents, err := GetLocalAgents(projectPath); err == nil && len(agents) > 0 {
			return &HubNotConfiguredError{Migration: true}
		}
	}
	return &HubNotConfiguredError{}
}

// ProjectLinkedSetting returns the hub.linked value from the project's own
// settings, or nil when it is unset. It reads the location
// config.UpdateSetting writes ('scion hub link' and 'scion hub unlink' use
// it): the global directory for the global project, and for any other
// project the in-repo .scion directory and then config.GetProjectConfigDir,
// which is the external project-configs directory of a git project with
// split storage. A value in the external directory overrides the in-repo
// one. A settings file that cannot be read is skipped; the normal settings
// load reports such errors. The global settings are not merged in, so the
// global project's value does not leak into other projects.
func ProjectLinkedSetting(projectPath string, isGlobal bool) *bool {
	var linked *bool
	for _, dir := range projectSettingsDirs(projectPath, isGlobal) {
		own, err := loadOwnSettings(dir, isGlobal)
		if err != nil || own == nil || own.Hub == nil || own.Hub.Linked == nil {
			continue
		}
		linked = own.Hub.Linked
	}
	return linked
}

// projectExplicitlyUnlinked reports whether the project's own settings set
// hub.linked to false (see ProjectLinkedSetting). An unset value (never
// linked) is not unlinked.
func projectExplicitlyUnlinked(projectPath string, isGlobal bool) bool {
	linked := ProjectLinkedSetting(projectPath, isGlobal)
	return linked != nil && !*linked
}

// errProjectLinkedElsewhere is errProjectMustBeLinked for a project that was
// linked to a hub other than the one selected with 'scion use', with a hint
// to reach its own hub. A repository linked before link entries existed has
// no link entry naming its hub, so the hub from the context applies to it.
func errProjectLinkedElsewhere() error {
	return errors.New(errProjectMustBeLinked().Error() + "\n" +
		"If it is linked to another hub, pass --hub <name>, or run 'scion hub link --hub <name>' once so this directory stays on that hub.")
}

// projectWasLinked reports whether the project was linked to a hub: its own
// settings record hub.linked=true, or it carries an explicit hub project ID
// that differs from its local project ID (a link made before the link state
// was recorded). A non-empty hub project ID alone does not count: in the v1
// settings format a project's own local ID is stored as hub.project_id, so
// every initialised project has one, linked or not. A link made before the
// link state was recorded whose hub ID equals the local ID (hub.linked unset)
// cannot be told apart from a never-linked project, so it is auto-linked on
// the hub selected with 'scion use' like one.
func projectWasLinked(projectPath string, isGlobal bool, settings *config.Settings) bool {
	if linked := ProjectLinkedSetting(projectPath, isGlobal); linked != nil && *linked {
		return true
	}
	hubID := settings.GetHubProjectID()
	return hubID != "" && hubID != settings.ProjectID
}

// errProjectMustBeLinked is the error for a project that has to be linked to
// the hub before the operation.
func errProjectMustBeLinked() error {
	return errors.New("project must be linked to Hub to perform this operation\n\n" +
		"Link this project: scion hub link")
}

// EnsureHubReady performs all Hub pre-flight checks before agent operations.
// It never returns a nil HubContext without an error: every agent operation
// goes through a hub. It will:
//  1. Resolve a hub project reference (slug, name, UUID, git URL) on the hub
//  2. Refuse a project directory named with --project that does not
//     exist (outside a hub-connected context), before any write
//  3. Refuse a project the user unlinked (ErrProjectUnlinked)
//  4. Resolve the endpoint (override, then environment); with
//     none, return a HubNotConfiguredError
//  5. Ensure project_id exists (generate if missing; not with
//     SkipProjectLink)
//  6. Check Hub connectivity; a local workstation endpoint that does not
//     answer returns LocalServerNotRunningError
//  7. With SkipProjectLink, return here without a project ID, after
//     refusing a project linked to another hub (see skipProjectLink)
//  8. Check project registration: on the local workstation hub an
//     unregistered project with no name match is linked without a prompt;
//     otherwise the link prompt (or the matching-projects prompt) is shown.
//     A project linked here runs the one-release import of agents left
//     from local-only mode.
//
// There is no per-command agent reconcile.
func EnsureHubReady(projectPath string, opts EnsureHubReadyOptions) (*HubContext, error) {
	debugf("EnsureHubReady: projectPath=%s, opts=%+v", projectPath, opts)

	// Check if projectPath is a hub project reference (slug, name, UUID, or git URL)
	if projectPath != "" && IsHubProjectRef(projectPath) {
		return resolveHubProjectRef(projectPath, opts)
	}

	// Resolve project path
	resolvedPath, isGlobal, err := config.ResolveProjectPath(projectPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve project path: %w", err)
	}

	// A project directory named with --project must exist. Without this
	// check a missing directory is created below and registered as a new
	// project named after its parent directory (ptone/scion#5217). Inside a
	// hub-connected container nothing is written or registered, so the
	// check does not apply there.
	if err := checkExplicitProjectDir(projectPath, resolvedPath, isGlobal, opts.ExplicitProject); err != nil {
		return nil, err
	}

	// Clean up stale broker credentials from project settings.
	// These should only exist in global settings, not project-specific settings.
	// Earlier versions incorrectly wrote them to project settings.
	if !isGlobal {
		cleanupProjectBrokerCredentials(resolvedPath)
	}

	// An explicit --project / -g / --global target names the project to use,
	// so its ID must come from that project's own settings rather than from
	// SCION_PROJECT_ID in the environment of the agent container the CLI may
	// be running in (ptone/scion#3123). Precedence: flag, then the
	// environment (hub-connected containers only), then the project .scion,
	// then the global directory.
	explicitTarget := opts.ExplicitProject
	loadSettings := config.LoadSettings
	if explicitTarget {
		loadSettings = config.LoadSettingsIgnoringEnvProjectID
	}

	settings, err := loadSettings(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load settings: %w", err)
	}

	// Inside a hub-connected container (hub env vars such as
	// SCION_HUB_ENDPOINT are set) the CLI only queries the Hub API.
	hubContext := config.IsHubContext()

	// A project the user unlinked with 'scion hub unlink' stays unlinked:
	// agent commands refuse instead of using the hub, and the auto-link
	// below must not silently link it again. Only 'scion hub link' clears
	// this. The check reads the project's own settings where 'scion hub
	// unlink' writes them (including the external directory of a git project
	// with split storage), so a global project that was unlinked does not
	// mark other projects unlinked through the settings merge. It runs
	// before any hub call.
	if !hubContext && projectExplicitlyUnlinked(resolvedPath, isGlobal) {
		return nil, ErrProjectUnlinked
	}

	// From here on, any failure is an error (no silent fallback).
	endpoint := resolveEndpoint(opts)
	if endpoint == "" {
		return nil, notConfiguredError(resolvedPath, isGlobal)
	}

	// Ensure project_id exists.
	// In hub context, the env-provided project id takes priority over
	// settings.ProjectID because the dispatcher sets it to the authoritative
	// project for this agent. The workspace may contain a cloned repo whose
	// .scion/settings has a different project_id (e.g. template-sync from an
	// external repo). An explicit target skips this (see explicitTarget).
	var envProjectID string
	if hubContext && !explicitTarget {
		if hubEnv := os.Getenv(projectkeys.EnvHubProjectID); hubEnv != "" {
			envProjectID = hubEnv
		} else {
			envProjectID = projectkeys.ProjectIDFromEnv(os.Getenv)
		}
	}
	projectID := envProjectID
	if projectID == "" {
		projectID = settings.ProjectID
	}
	if projectID == "" && !opts.SkipProjectLink {
		if hubContext {
			// Inside a container without a project id env var — we can't
			// generate and persist a project ID. The Hub client can still be
			// constructed for cross-project operations like list --all.
			debugf("hub context without project_id — project-scoped operations may fail")
		} else {
			// Generate project_id for projects that don't have one
			projectID = config.GenerateProjectID()
			if err := config.UpdateSetting(resolvedPath, projectkeys.ConfigProjectIDKey, projectID, isGlobal); err != nil {
				return nil, fmt.Errorf("failed to save project_id: %w", err)
			}
			// Reload settings to get the updated project_id
			settings, err = loadSettings(resolvedPath)
			if err != nil {
				return nil, fmt.Errorf("failed to reload settings: %w", err)
			}
		}
	}

	// Create Hub client
	client, credentialKind, err := createHubClient(settings, endpoint)
	if err != nil {
		return nil, wrapHubError(endpoint, fmt.Errorf("failed to create Hub client: %w", err))
	}

	// Check health
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := client.Health(ctx); err != nil {
		return nil, hubUnreachableError(endpoint, err)
	}

	// An explicit global target (-g global, -g home, --global) inside a
	// hub-connected context has no local project ID to use: the global
	// directory there is not linked to a hub project. Resolve the hub's
	// Global project instead (ptone/scion#3124).
	if explicitTarget && isGlobal && hubContext && projectID == "" && settings.GetHubProjectID() == "" {
		globalID, err := resolveHubGlobalProjectID(ctx, client, endpoint)
		if err != nil {
			return nil, err
		}
		projectID = globalID
	}

	// Get broker ID
	brokerID := ""
	if settings.Hub != nil {
		brokerID = settings.Hub.BrokerID
	}

	// Prefer hub.projectId (explicit link to a hub project) over project_id
	// (deterministic local identity). For hub API calls, we need the ID
	// the hub knows the project by — except when the container environment
	// supplied the authoritative project ID for an implicit target, which
	// must not be overridden by a checked-out workspace's hub.project_id
	// (ptone/scion#8302).
	effectiveProjectID := projectID
	if envProjectID == "" {
		if hgid := settings.GetHubProjectID(); hgid != "" {
			effectiveProjectID = hgid
		}
	}

	hubCtx := &HubContext{
		Client:         client,
		Endpoint:       endpoint,
		Settings:       settings,
		ProjectID:      effectiveProjectID,
		BrokerID:       brokerID,
		ProjectPath:    resolvedPath,
		IsGlobal:       isGlobal,
		CredentialKind: credentialKind,
	}

	debugf("HubContext created: endpoint=%s, projectID=%s (local=%s), brokerID=%s, projectPath=%s, isGlobal=%v",
		endpoint, effectiveProjectID, projectID, brokerID, resolvedPath, isGlobal)

	// Inside a hub-connected container, skip project registration, provider path,
	// and sync checks — the container should only query the Hub API, not manage
	// project state. Return the context directly.
	if hubContext {
		return hubCtx, nil
	}

	if opts.SkipProjectLink {
		return skipProjectLink(ctx, hubCtx, opts, resolvedPath, isGlobal, settings)
	}

	// Check project registration
	registered, err := isProjectRegistered(ctx, hubCtx)
	if err != nil {
		return nil, wrapHubError(hubCtx.Endpoint, err)
	}

	linkedHere := false
	if !registered {
		// A user access token is scoped to one existing project and cannot
		// register projects, so a 404 here is not "unregistered": the token
		// most likely lacks project:read. Stop with a clear error instead of
		// offering to link or register (ptone/scion#3319).
		if UsesUserAccessToken(credentialKind) {
			return nil, ScopedTokenProjectNotFoundError(effectiveProjectID)
		}

		// A project linked to a hub must not be linked again, or registered,
		// on the hub selected with 'scion use': nothing below runs (no ID or
		// name match, no auto-link, no prompt, no registration). A project
		// that was never linked is not refused: it goes on to the local
		// auto-link like any other.
		if opts.HubFromContext && projectWasLinked(resolvedPath, isGlobal, settings) {
			return nil, errProjectLinkedElsewhere()
		}

		// Do not auto-link the global project from a git repository that
		// is not a scion project.
		if err := RefuseGlobalFallbackLink(isGlobal, explicitTarget); err != nil {
			return nil, err
		}

		// Get project name for the prompt
		projectName := getProjectName(resolvedPath, isGlobal)

		// Check for an exact ID match on the Hub first.
		// A project with the same UUID is definitively the same project,
		// regardless of name differences (e.g., when running inside a
		// container where the project name resolves to "workspace").
		idMatchProject := findProjectByID(ctx, hubCtx)

		if idMatchProject != nil {
			// Exact ID match found - this is the same project, no prompt needed
			debugf("Found project with exact matching ID on Hub: %s (name: %s)", idMatchProject.ID, idMatchProject.Name)
			_, _ = fmt.Fprintf(promptOut, "Linked to existing project: %s (ID: %s)\n", idMatchProject.Name, idMatchProject.ID)
		} else {
			// No ID match - fall back to name-based matching
			matches, err := findMatchingProjects(ctx, hubCtx, projectName)
			if err != nil {
				// The error already reads "failed to search for matching projects: ...".
				warnf("%v", err)
				// Continue with registration - the hub will handle matching
			}

			if len(matches) > 0 {
				// Check if any name-based match has the same ID as our local project.
				// This is a defensive check for cases where the ID-based lookup
				// above failed transiently but the list endpoint succeeded.
				idMatched := false
				for _, m := range matches {
					if m.ID == hubCtx.ProjectID {
						debugf("Found exact ID match in name-based results: %s", m.ID)
						_, _ = fmt.Fprintf(promptOut, "Linked to existing project: %s (ID: %s)\n", m.Name, m.ID)
						idMatched = true
						break
					}
				}

				if !idMatched {
					// No ID match - ask user what to do
					baseSlug := api.Slugify(projectName)
					nextSlug := NextSlugFromMatches(baseSlug, matches)
					choice, selectedID, err := ShowMatchingProjectsPrompt(projectName, matches, nextSlug, opts.AutoConfirm, opts.NonInteractive)
					if err != nil {
						return nil, err
					}
					switch choice {
					case ProjectChoiceCancel:
						return nil, fmt.Errorf("registration cancelled")
					case ProjectChoiceLink:
						// Store the hub project ID separately — don't overwrite
						// the local project_id.
						if err := config.UpdateSetting(resolvedPath, projectkeys.ConfigHubProjectIDKey, selectedID, isGlobal); err != nil {
							return nil, fmt.Errorf("failed to save hub project ID: %w", err)
						}
						hubCtx.ProjectID = selectedID
						debugf("Stored hub.projectId: %s", selectedID)
					case ProjectChoiceRegisterNew:
						// Register as new project with the existing local project_id.
						// The hub will assign its own ID if needed.
						debugf("Registering new project with existing project_id: %s", hubCtx.ProjectID)
					}
				}
			} else {
				// No matching projects. On the local workstation hub, link
				// without asking; otherwise ask for confirmation. Name
				// matches (above) keep the matching-projects prompt on
				// every hub: a silent pick could attach this directory to
				// another clone's project.
				if IsLocalWorkstationEndpoint(endpoint) {
					_, _ = fmt.Fprintf(promptOut, "Linking project '%s' to the local hub at %s\n", projectName, config.RedactURL(endpoint))
				} else if !ShowLinkPrompt(projectName, opts.AutoConfirm) {
					return nil, errProjectMustBeLinked()
				}
			}
		}

		// Register the project
		if err := registerProject(context.Background(), hubCtx, projectName, isGlobal); err != nil {
			return nil, wrapHubError(endpoint, fmt.Errorf("failed to register project: %w", err))
		}
		// Reload settings to get updated broker ID and hub.projectId
		settings, err = config.LoadSettings(resolvedPath)
		if err != nil {
			return nil, fmt.Errorf("failed to reload settings: %w", err)
		}
		hubCtx.Settings = settings
		// Prefer hub.projectId (explicit link) over project_id (deterministic local ID)
		if hgid := settings.GetHubProjectID(); hgid != "" {
			hubCtx.ProjectID = hgid
		} else {
			hubCtx.ProjectID = settings.ProjectID
		}
		if settings.Hub != nil {
			hubCtx.BrokerID = settings.Hub.BrokerID
		}
		if opts.RecordLink != nil && hubCtx.ProjectID != "" {
			opts.RecordLink(endpoint, hubCtx.ProjectID, resolvedPath, isGlobal)
		}
		linkedHere = true
	}

	// Ensure the local broker is registered as a provider with the correct local path.
	// Auto-provide may have linked the broker without a local_path, so we always
	// check and update if needed.
	if err := ensureProviderPath(context.Background(), hubCtx); err != nil {
		// Kept at debug: on broker hosts where provider listing is not
		// permitted this would otherwise print on every command.
		debugf("Warning: failed to ensure provider path: %v", err)
	}

	// A project whose link was never recorded (hub.linked unset) gets it
	// recorded now, after the one-release import of agents left from
	// local-only mode. A project that was registered before links were
	// recorded takes the same path; it normally has nothing to import. So
	// does a linked project whose own settings still turn the hub off (the
	// removed 'scion hub disable' wrote hub.enabled=false and kept
	// hub.linked=true): it may hold agents created while it was disabled.
	if linkedHere || ProjectLinkedSetting(resolvedPath, isGlobal) == nil || len(StaleModeKeys(resolvedPath, isGlobal)) > 0 {
		finishAutoLink(hubCtx, opts.AutoConfirm)
	}

	return hubCtx, nil
}

// checkExplicitProjectDir refuses a project directory named with --project
// (explicit is true) that does not exist. The global directory and
// hub-connected contexts are exempt. projectPath is the value as given and
// resolvedPath the directory it resolved to.
func checkExplicitProjectDir(projectPath, resolvedPath string, isGlobal, explicit bool) error {
	if !explicit || isGlobal || config.IsHubContext() {
		return nil
	}
	if info, err := os.Stat(resolvedPath); err == nil && info.IsDir() {
		return nil
	}
	return fmt.Errorf("project directory %q (from --project %q) does not exist; pass an existing project directory, or a hub project slug or ID", resolvedPath, projectPath)
}

// skipProjectLink finishes EnsureHubReady for SkipProjectLink: it returns
// hubCtx with an empty ProjectID, without linking or registering the
// project. A project linked to another hub is still refused on the hub
// selected with 'scion use', as in the link path below, so a refusal never
// becomes an upload to that hub.
func skipProjectLink(ctx context.Context, hubCtx *HubContext, opts EnsureHubReadyOptions, resolvedPath string, isGlobal bool, settings *config.Settings) (*HubContext, error) {
	if opts.HubFromContext && projectWasLinked(resolvedPath, isGlobal, settings) {
		registered := false
		if hubCtx.ProjectID != "" {
			var err error
			registered, err = isProjectRegistered(ctx, hubCtx)
			if err != nil {
				return nil, wrapHubError(hubCtx.Endpoint, err)
			}
		}
		if !registered {
			if UsesUserAccessToken(hubCtx.CredentialKind) {
				return nil, ScopedTokenProjectNotFoundError(hubCtx.ProjectID)
			}
			return nil, errProjectLinkedElsewhere()
		}
	}
	hubCtx.ProjectID = ""
	return hubCtx, nil
}

// hubUnreachableError is the error for a failed health check. For the local
// workstation endpoint it is LocalServerNotRunningError ("Local scion server
// is not running..."); for any other endpoint the error names the endpoint
// and carries the hub-check hint.
func hubUnreachableError(endpoint string, err error) error {
	if IsLocalWorkstationEndpoint(endpoint) && !config.IsHubManagedAgent() {
		return &LocalServerNotRunningError{Endpoint: endpoint, Err: err}
	}
	return wrapHubError(endpoint, fmt.Errorf("hub at %s is not responding: %w", config.RedactURL(endpoint), hubclient.HintProxyError(err)))
}

// LegacyModeIgnoredNotice is printed once, when the link is recorded, to a
// user whose own project settings still turn the hub off
// (hub.enabled=false or hub.local_only=true): local-only mode was removed
// and both are ignored.
const LegacyModeIgnoredNotice = "Local-only mode has been removed; hub.enabled=false / hub.local_only are ignored."

// projectSettingsDirs lists the directories holding the project's own
// settings, in the order 'scion hub link' and 'scion hub unlink' resolve
// them: the in-repo .scion directory, then the external project-configs
// directory of a git project with split storage, whose values win. For the
// global project it is the global directory only.
func projectSettingsDirs(projectPath string, isGlobal bool) []string {
	dirs := []string{projectPath}
	if !isGlobal {
		if ext := config.GetProjectConfigDir(projectPath); ext != "" && ext != projectPath {
			dirs = append(dirs, ext)
		}
	}
	return dirs
}

// StaleModeKeys returns the removed mode switches that the project's own
// settings still set to "off": "hub.enabled" when hub.enabled is false and
// "hub.local_only" when hub.local_only is true. Only the project's own
// settings are read (see projectSettingsDirs), so a value in the global
// settings does not mark other projects. Unreadable files are skipped.
func StaleModeKeys(projectPath string, isGlobal bool) []string {
	var enabled, localOnly *bool
	for _, dir := range projectSettingsDirs(projectPath, isGlobal) {
		own, err := loadOwnSettings(dir, isGlobal)
		if err != nil || own == nil || own.Hub == nil {
			continue
		}
		if own.Hub.Enabled != nil {
			enabled = own.Hub.Enabled
		}
		if own.Hub.LocalOnly != nil {
			localOnly = own.Hub.LocalOnly
		}
	}
	var keys []string
	if enabled != nil && !*enabled {
		keys = append(keys, "hub.enabled")
	}
	if localOnly != nil && *localOnly {
		keys = append(keys, "hub.local_only")
	}
	return keys
}

// ClearStaleModeSettings prints LegacyModeIgnoredNotice to out and clears the
// stale mode switches in the project's own settings when StaleModeKeys finds
// any; it reports whether it did. A cleared key is written as the "on"
// value (hub.enabled=true, hub.local_only=false) rather than deleted, so an
// older binary reading the same settings uses the hub too. Write failures
// are warnings.
func ClearStaleModeSettings(out io.Writer, projectPath string, isGlobal bool) bool {
	keys := StaleModeKeys(projectPath, isGlobal)
	if len(keys) == 0 {
		return false
	}
	_, _ = fmt.Fprintln(out, LegacyModeIgnoredNotice)
	for _, key := range keys {
		value := "true"
		if key == "hub.local_only" {
			value = "false"
		}
		if err := config.UpdateSetting(projectPath, key, value, isGlobal); err != nil {
			warnf("failed to clear %s: %v", key, err)
		}
	}
	return true
}

// finishAutoLink records hub.linked=true for a project whose link was not
// recorded yet (or whose own settings still turn the hub off), after
// importing the agents left in its .scion/agents from local-only mode. This
// is the one-release migration import: on the local workstation hub it runs
// without a prompt; on a remote hub the import plan is shown for
// confirmation. Only registrations are imported; hub agents missing locally
// are never removed here.
//
// Whenever the link is recorded, including after a declined import, the
// stale mode switches are cleared with a one-time notice
// (ClearStaleModeSettings) and hub.linked=true is written. When no broker
// is online, or the import fails, nothing is recorded, so the next command
// tries again. Failures are warnings: the command itself goes on.
func finishAutoLink(hubCtx *HubContext, autoConfirm bool) {
	record := func() {
		ClearStaleModeSettings(promptOut, hubCtx.ProjectPath, hubCtx.IsGlobal)
		if err := config.UpdateSetting(hubCtx.ProjectPath, "hub.linked", "true", hubCtx.IsGlobal); err != nil {
			warnf("failed to record the hub link: %v", err)
		}
	}

	local, err := GetLocalAgents(hubCtx.ProjectPath)
	if err != nil || len(local) == 0 {
		record()
		return
	}
	ctx := context.Background()
	compared, err := CompareAgents(ctx, hubCtx)
	if err != nil {
		warnf("could not check for agents to import: %v", err)
		return
	}
	if len(compared.ToRegister) == 0 {
		record()
		return
	}
	plan := &SyncResult{ToRegister: compared.ToRegister, ServerTime: compared.ServerTime}

	if online, err := checkBrokerAvailability(ctx, hubCtx); err == nil && !online {
		_, _ = fmt.Fprintln(promptOut, "Warning: no runtime broker is online for this project, so these agents were not imported yet:")
		for _, name := range plan.ToRegister {
			_, _ = fmt.Fprintf(promptOut, "  + %s\n", name)
		}
		_, _ = fmt.Fprintln(promptOut, "They are imported on the next command once a broker is online.")
		return
	}

	localHub := IsLocalWorkstationEndpoint(hubCtx.Endpoint)
	_, _ = fmt.Fprintln(promptOut, "Local-only mode has been removed: scion now runs agents through a hub.")
	if !localHub && !ShowSyncPlan(plan, autoConfirm) {
		_, _ = fmt.Fprintln(promptOut, "Agents not imported. Import them later with 'scion hub link'.")
		record()
		return
	}
	_, _ = fmt.Fprintf(promptOut, "Importing %d existing agent(s) (name, template and harness config; history is not imported):\n", len(plan.ToRegister))
	if err := ExecuteSync(ctx, hubCtx, plan, autoConfirm || localHub); err != nil {
		warnf("failed to import agents: %v", err)
		return
	}
	_, _ = fmt.Fprintln(promptOut, "Running agents were adopted in place by the broker. Other agents were imported as created, not started; "+
		"start them with 'scion start <name>' (a suspended agent's harness session is not resumed).")
	_, _ = fmt.Fprintf(promptOut, "See %s for details.\n", LocalModeRemovalDocsURL)
	record()
}

// checkBrokerAvailability checks if there are any online brokers for the project.
func checkBrokerAvailability(ctx context.Context, hubCtx *HubContext) (bool, error) {
	ctxTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resp, err := hubCtx.Client.Projects().ListProviders(ctxTimeout, hubCtx.ProjectID)
	if err != nil {
		return false, fmt.Errorf("failed to list project providers: %w", err)
	}

	for _, provider := range resp.Providers {
		if provider.Status == "online" {
			return true, nil
		}
	}

	return false, nil
}

// UpdateLastSyncedAt updates the lastSyncedAt watermark in state.yaml.
// Uses hubTime if non-zero (preferred), otherwise falls back to local time.
var lastSyncedAtMu sync.Mutex

func UpdateLastSyncedAt(projectPath string, hubTime time.Time) {
	if strings.TrimSpace(projectPath) == "" {
		debugf("Warning: skipping lastSyncedAt update: empty project path")
		return
	}

	var ts time.Time
	if !hubTime.IsZero() {
		ts = hubTime.UTC()
	} else {
		ts = time.Now().UTC()
	}

	lastSyncedAtMu.Lock()
	defer lastSyncedAtMu.Unlock()

	// Read, modify and write under the settings lock, so a concurrent
	// update from another process is not lost.
	err := config.UpdateProjectState(projectPath, func(currentState *config.ProjectState, loadErr error) error {
		if loadErr != nil {
			warnf("failed to load current state.yaml for watermark update: %v", loadErr)
		}

		if currentState.LastSyncedAt != "" {
			existingTS, parseErr := time.Parse(time.RFC3339Nano, currentState.LastSyncedAt)
			if parseErr != nil {
				warnf("failed to parse existing lastSyncedAt %q: %v", currentState.LastSyncedAt, parseErr)
			} else if existingTS.After(ts) {
				ts = existingTS
			}
		}

		currentState.LastSyncedAt = ts.UTC().Format(time.RFC3339Nano)
		return nil
	})
	if err != nil {
		warnf("failed to save lastSyncedAt to state.yaml: %v", err)
	}
}

// UpdateSyncedAgents records the set of agent names currently known to be
// synced with the hub. This is used to detect agents that were deleted from the
// hub: a local-only agent whose name appears in SyncedAgents was previously
// registered and has since been removed hub-side.
func UpdateSyncedAgents(projectPath string, agents []string) {
	if strings.TrimSpace(projectPath) == "" {
		return
	}

	lastSyncedAtMu.Lock()
	defer lastSyncedAtMu.Unlock()

	sorted := make([]string, len(agents))
	copy(sorted, agents)
	// Sort for deterministic output
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}

	err := config.UpdateProjectState(projectPath, func(currentState *config.ProjectState, loadErr error) error {
		if loadErr != nil {
			warnf("failed to load state.yaml for synced agents update: %v", loadErr)
		}
		currentState.SyncedAgents = sorted
		return nil
	})
	if err != nil {
		warnf("failed to save synced agents to state.yaml: %v", err)
	}
}

// AddSyncedAgent adds a single agent name to the synced agents list in state.yaml.
func AddSyncedAgent(projectPath, agentName string) {
	if strings.TrimSpace(projectPath) == "" || strings.TrimSpace(agentName) == "" {
		return
	}

	lastSyncedAtMu.Lock()
	defer lastSyncedAtMu.Unlock()

	err := config.UpdateProjectState(projectPath, func(currentState *config.ProjectState, _ error) error {
		for _, name := range currentState.SyncedAgents {
			if name == agentName {
				return config.ErrSkipSave // already present
			}
		}
		currentState.SyncedAgents = append(currentState.SyncedAgents, agentName)
		return nil
	})
	if err != nil {
		warnf("failed to add synced agent to state.yaml: %v", err)
	}
}

// RemoveSyncedAgent removes a single agent name from the synced agents list in state.yaml.
func RemoveSyncedAgent(projectPath, agentName string) {
	if strings.TrimSpace(projectPath) == "" || strings.TrimSpace(agentName) == "" {
		return
	}

	lastSyncedAtMu.Lock()
	defer lastSyncedAtMu.Unlock()

	err := config.UpdateProjectState(projectPath, func(currentState *config.ProjectState, loadErr error) error {
		if loadErr != nil {
			return config.ErrSkipSave
		}
		filtered := currentState.SyncedAgents[:0]
		for _, name := range currentState.SyncedAgents {
			if name != agentName {
				filtered = append(filtered, name)
			}
		}
		currentState.SyncedAgents = filtered
		return nil
	})
	if err != nil {
		warnf("failed to remove synced agent from state.yaml: %v", err)
	}
}

// CompareAgents compares local agents with all Hub agents in the project.
func CompareAgents(ctx context.Context, hubCtx *HubContext) (*SyncResult, error) {
	result := &SyncResult{}

	debugf("CompareAgents starting: projectID=%s, brokerID=%s, projectPath=%s",
		hubCtx.ProjectID, hubCtx.BrokerID, hubCtx.ProjectPath)

	// Get local agents
	localAgents, err := GetLocalAgents(hubCtx.ProjectPath)
	if err != nil {
		return nil, fmt.Errorf("failed to get local agents: %w", err)
	}
	debugf("Local agents found: %v", localAgents)

	// Get all Hub agents in the project (not filtered by broker ID).
	// We fetch all agents so that agents created from the Hub UI or assigned
	// to a different/stale broker identity are visible during comparison.
	ctxTimeout, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	opts := &hubclient.ListAgentsOptions{
		ProjectID: hubCtx.ProjectID,
	}

	resp, err := hubCtx.Client.ProjectAgents(hubCtx.ProjectID).List(ctxTimeout, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to list Hub agents: %w", err)
	}

	result.ServerTime = resp.ServerTime

	debugf("Hub agents found: %d total", len(resp.Agents))
	for _, a := range resp.Agents {
		debugf("  - Hub agent: name=%s, id=%s, status=%s, brokerID=%s",
			a.Name, a.ID, a.Status, a.RuntimeBrokerID)
	}

	// Build map of Hub agents
	hubAgentMap := make(map[string]bool)
	for _, a := range resp.Agents {
		hubAgentMap[a.Name] = true
	}

	// Build map of local agents
	localAgentMap := make(map[string]bool)
	for _, name := range localAgents {
		localAgentMap[name] = true
	}

	// Parse lastSyncedAt from state.yaml. A legacy settings file's
	// hub.lastSyncedAt is not read; migrating the file (scion config migrate,
	// or any settings write) moves it to state.yaml.
	var lastSyncedAt time.Time
	var lastSyncedAtStr string

	// Try state.yaml first
	projectState, err := config.LoadProjectState(hubCtx.ProjectPath)
	if err == nil && projectState.LastSyncedAt != "" {
		lastSyncedAtStr = projectState.LastSyncedAt
		debugf("lastSyncedAt from state.yaml: %s", lastSyncedAtStr)
	}

	// Build set of previously synced agents from state.yaml.
	// Agents in this set were registered on the hub during a prior sync cycle.
	// If they are local-only now, it means they were deleted from the hub.
	previouslySynced := make(map[string]bool, len(projectState.SyncedAgents))
	for _, name := range projectState.SyncedAgents {
		previouslySynced[name] = true
	}

	if lastSyncedAtStr != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, lastSyncedAtStr); err == nil {
			lastSyncedAt = parsed.UTC()
			debugf("lastSyncedAt: %s", lastSyncedAt.Format(time.RFC3339))
		} else {
			warnf("failed to parse lastSyncedAt %q: %v", lastSyncedAtStr, err)
		}
	}

	// Find local-only agents. Distinguish between genuinely new/updated local
	// changes and stale local artifacts left behind after earlier hub-side actions.
	for _, name := range localAgents {
		if hubAgentMap[name] {
			result.InSync = append(result.InSync, name)
			continue
		}

		// If the agent was previously synced with the hub but is no longer on the
		// hub, it was deleted hub-side. Mark it stale regardless of timestamps.
		if previouslySynced[name] {
			result.StaleLocal = append(result.StaleLocal, name)
			debugf("Agent %s local-only but previously synced (deleted from hub), marking StaleLocal", name)
			continue
		}

		localInfo := getLocalAgentInfo(hubCtx.ProjectPath, name)
		localTS := getLocalAgentTimestamp(localInfo)

		if lastSyncedAt.IsZero() || localTS.IsZero() || localTS.After(lastSyncedAt) {
			result.ToRegister = append(result.ToRegister, name)
			debugf("Agent %s local-only and newer than watermark/unknown timestamp, marking ToRegister", name)
			continue
		}

		result.StaleLocal = append(result.StaleLocal, name)
		debugf("Agent %s local-only but stale (local=%s, watermark=%s), marking StaleLocal",
			name, localTS.UTC().Format(time.RFC3339Nano), lastSyncedAt.Format(time.RFC3339Nano))
	}

	// Find agents on Hub but not locally present.
	// Use lastSyncedAt to distinguish between:
	// - Agents created by other brokers after our last sync → RemoteOnly (no action)
	// - Agents that existed at last sync but were deleted locally → ToRemove
	// - On first sync (no lastSyncedAt) → all hub-only agents are RemoteOnly (register-only mode)
	// Skip agents in "pending" status - these are created on Hub but not yet started.
	for _, a := range resp.Agents {
		if !localAgentMap[a.Name] {
			if a.Status == "pending" {
				result.Pending = append(result.Pending, AgentRef{Name: a.Name, ID: a.ID})
				debugf("Agent %s (id=%s) is pending, not requiring sync", a.Name, a.ID)
			} else if a.RuntimeBrokerID != hubCtx.BrokerID {
				// Agent belongs to a different broker — always treat as remote-only.
				result.RemoteOnly = append(result.RemoteOnly, AgentRef{Name: a.Name, ID: a.ID})
				debugf("Agent %s (id=%s) assigned to different broker %s, treating as remote-only",
					a.Name, a.ID, a.RuntimeBrokerID)
			} else if lastSyncedAt.IsZero() || !a.Created.Before(lastSyncedAt) {
				// First sync or agent created at/after our last sync — another broker
				// created it, or we just created it via Hub (watermark set to creation
				// time). Uses !Before instead of After to include agents created at
				// exactly the watermark time, which occurs when startAgentViaHub sets
				// the watermark to resp.Agent.Created.
				result.RemoteOnly = append(result.RemoteOnly, AgentRef{Name: a.Name, ID: a.ID})
				debugf("Agent %s (id=%s) created at/after last sync or first sync, treating as remote-only", a.Name, a.ID)
			} else {
				result.ToRemove = append(result.ToRemove, AgentRef{Name: a.Name, ID: a.ID})
				debugf("Agent %s (id=%s) existed at last sync but not local, marking for removal", a.Name, a.ID)
			}
		}
	}

	debugf("Sync result: toRegister=%v, staleLocal=%v, toRemove=%d, pending=%d, remoteOnly=%d, inSync=%d",
		result.ToRegister, result.StaleLocal, len(result.ToRemove), len(result.Pending), len(result.RemoteOnly), len(result.InSync))

	return result, nil
}

// ExecuteSync performs the synchronization based on SyncResult.
func ExecuteSync(ctx context.Context, hubCtx *HubContext, result *SyncResult, autoConfirm bool) error {
	ctxTimeout, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	debugf("ExecuteSync starting: projectID=%s, brokerID=%s", hubCtx.ProjectID, hubCtx.BrokerID)

	// Register local agents on Hub
	// Note: We don't specify a runtime broker ID - the hub will resolve it based on
	// available project providers (single provider = auto-select, multiple = error)
	// Only an agent whose container is running is created and started (the
	// broker adopts the running container). Any other agent is provisioned
	// without starting, so the import does not start dormant agents or
	// re-send their task. The project's containers are listed once.
	var containers *importContainers
	if len(result.ToRegister) > 0 {
		containers = listImportContainers(ctxTimeout, hubCtx.ProjectPath)
		if containers.err != nil {
			warnf("could not check which agents are running (%v); importing agents without starting them", containers.err)
		}
	}
	for _, name := range result.ToRegister {
		cstate := containers.state(name)
		outcome := cstate.importOutcome()
		if cstate == containerExited {
			// An exited leftover container (a local suspend or stop) would
			// make the hub mark the provisioned agent as error from the
			// container's exit code, and then start and resume refuse it.
			// Remove it first, so the agent is imported with no container.
			// The home and workspace are mounted directories and stay.
			if err := containers.removeExited(ctxTimeout, name); err != nil {
				warnf("could not remove the exited container of agent '%s' (%v); run 'scion stop %s' before 'scion start %s'", name, err, name, name)
			} else {
				outcome = "imported as created, not started; its exited container was removed"
			}
		}
		debugf("Creating agent: name=%s, projectID=%s, container=%s (hub will resolve runtime broker)", name, hubCtx.ProjectID, cstate)
		req := &hubclient.CreateAgentRequest{
			Name:          name,
			ProjectID:     hubCtx.ProjectID,
			ProvisionOnly: cstate != containerRunning,
		}

		// Read local agent info to populate template and harness
		localInfo := getLocalAgentInfo(hubCtx.ProjectPath, name)
		if localInfo != nil {
			if localInfo.Template != "" {
				req.Template = localInfo.Template
			}
			if localInfo.HarnessConfig != "" {
				req.HarnessConfig = localInfo.HarnessConfig
			}
		}

		for {
			resp, err := hubCtx.Client.ProjectAgents(hubCtx.ProjectID).Create(ctxTimeout, req)
			if err == nil {
				debugf("Agent '%s' created with ID: %s", name, resp.Agent.ID)
				_, _ = fmt.Fprintf(promptOut, "+ %s (%s)\n", name, outcome)
				break
			}

			var apiErr *apiclient.APIError
			if !errors.As(err, &apiErr) || apiErr.Code != "no_runtime_broker" {
				debugf("Failed to register agent '%s': %v", name, err)
				return fmt.Errorf("failed to register agent '%s': %w", name, err)
			}

			// Handle ambiguous broker
			availableBrokers, ok := apiErr.Details["availableBrokers"].([]interface{})
			if !ok || len(availableBrokers) == 0 {
				return fmt.Errorf("failed to register agent '%s': %w", name, err)
			}

			// Only prompt if interactive and not auto-confirm
			if autoConfirm || !stdinIsTerminal() {
				return fmt.Errorf("failed to register agent '%s': multiple runtime brokers available, specify a broker with --broker <id>", name)
			}

			reader := bufio.NewReader(promptIn)

			if len(availableBrokers) == 1 {
				// Single broker available - simple confirmation
				brokerMap, _ := availableBrokers[0].(map[string]interface{})
				brokerName, _ := brokerMap["name"].(string)
				status, _ := brokerMap["status"].(string)
				isDefault, _ := brokerMap["isDefault"].(bool)

				defaultLabel := ""
				if isDefault {
					defaultLabel = " (default)"
				}
				_, _ = fmt.Fprintf(promptOut, "\nUse runtime broker %s (%s)%s for agent '%s'? [y/N]: ", brokerName, status, defaultLabel, name)
				input, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("failed to read input: %w", err)
				}
				input = strings.TrimSpace(strings.ToLower(input))
				if input != "y" && input != "yes" {
					return fmt.Errorf("registration cancelled")
				}
				req.RuntimeBrokerID, _ = brokerMap["id"].(string)
			} else {
				// Multiple brokers - selection prompt
				_, _ = fmt.Fprintf(promptOut, "\nMultiple runtime brokers available for project:\n")
				for i, h := range availableBrokers {
					brokerMap, _ := h.(map[string]interface{})
					brokerName, _ := brokerMap["name"].(string)
					status, _ := brokerMap["status"].(string)
					isDefault, _ := brokerMap["isDefault"].(bool)
					defaultLabel := ""
					if isDefault {
						defaultLabel = " (default)"
					}
					_, _ = fmt.Fprintf(promptOut, "  [%d] %s (%s)%s\n", i+1, brokerName, status, defaultLabel)
				}
				_, _ = fmt.Fprintln(promptOut)

				for {
					_, _ = fmt.Fprint(promptOut, "Select a broker for agent registration (or 'c' to cancel): ")
					input, err := reader.ReadString('\n')
					if err != nil {
						return fmt.Errorf("failed to read input: %w", err)
					}

					input = strings.TrimSpace(strings.ToLower(input))
					if input == "c" || input == "cancel" {
						return fmt.Errorf("registration cancelled")
					}

					var choice int
					if _, err := fmt.Sscanf(input, "%d", &choice); err != nil || choice < 1 || choice > len(availableBrokers) {
						_, _ = fmt.Fprintf(promptOut, "Invalid choice. Please enter 1-%d.\n", len(availableBrokers))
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

	// Remove Hub agents that are not on this broker
	for _, ref := range result.ToRemove {
		_, _ = fmt.Fprintf(promptOut, "Removing agent '%s' from Hub...\n", ref.Name)
		debugf("Deleting agent via project-scoped endpoint: name=%s, id=%s, projectID=%s",
			ref.Name, ref.ID, hubCtx.ProjectID)
		// Use project-scoped endpoint which supports both ID and slug lookup
		if err := hubCtx.Client.Projects().DeleteAgent(ctxTimeout, hubCtx.ProjectID, ref.ID, nil); err != nil {
			debugf("Failed to remove agent '%s' (id=%s): %v", ref.Name, ref.ID, err)
			return fmt.Errorf("failed to remove agent '%s': %w", ref.Name, err)
		}
		debugf("Agent '%s' removed successfully", ref.Name)
	}

	if len(result.ToRegister) > 0 || len(result.ToRemove) > 0 {
		_, _ = fmt.Fprintln(promptOut, "Agent synchronization complete.")
	}

	// Update lastSyncedAt watermark after successful sync
	UpdateLastSyncedAt(hubCtx.ProjectPath, result.ServerTime)

	// Record the set of agents now known to be on the hub for this broker.
	// After sync: InSync + newly registered + RemoteOnly + Pending are all on hub.
	UpdateSyncedAgents(hubCtx.ProjectPath, collectSyncedAgentNames(result))

	return nil
}

// containerState is what the import knows about an agent's local container.
type containerState int

const (
	// containerUnknown means the runtime could not be queried.
	containerUnknown containerState = iota
	// containerAbsent means no container exists for the agent.
	containerAbsent
	// containerExited means a container exists but is not running.
	containerExited
	// containerRunning means the agent's container is running.
	containerRunning
)

func (c containerState) String() string {
	switch c {
	case containerAbsent:
		return "absent"
	case containerExited:
		return "exited"
	case containerRunning:
		return "running"
	default:
		return "unknown"
	}
}

// importOutcome is the per-agent line the import prints for this state.
func (c containerState) importOutcome() string {
	switch c {
	case containerRunning:
		return "running, adopted"
	default:
		// Exited, absent or unknown: provisioned without starting. The hub
		// shows such an agent as created (not started); the import line
		// uses the same words.
		return "imported as created, not started"
	}
}

// importRuntime returns the runtime that the import queries for local
// containers. Tests replace it.
var importRuntime = func(projectPath string) runtime.Runtime {
	return runtime.GetRuntime(projectPath, "")
}

// importContainers is the import's view of the local scion containers that
// belong to one project, indexed by agent name.
type importContainers struct {
	byName     map[string][]api.AgentInfo
	err        error // the runtime could not be listed; every state is unknown
	rt         runtime.Runtime
	projectDir string
}

// listImportContainers lists the scion containers once (label
// scion.agent=true) and keeps those that belong to the project at
// projectPath (see containerInProject). It asks the runtime directly rather
// than reading agent-info.json, whose phase can be stale (a suspended agent
// reports "stopped").
func listImportContainers(ctx context.Context, projectPath string) *importContainers {
	ic := &importContainers{byName: map[string][]api.AgentInfo{}}
	rt := importRuntime(projectPath)
	if rt == nil {
		ic.err = errors.New("no container runtime available")
		return ic
	}
	agents, err := rt.List(ctx, map[string]string{"scion.agent": "true"})
	if err != nil {
		ic.err = err
		return ic
	}
	projectDir := projectPath
	if pd, err := config.GetResolvedProjectDir(projectPath); err == nil && pd != "" {
		projectDir = pd
	}
	ic.rt, ic.projectDir = rt, projectDir
	projectName := config.GetProjectName(projectDir)
	for _, a := range agents {
		if !containerInProject(a, projectDir, projectName) {
			continue
		}
		name := a.Labels["scion.name"]
		if name == "" {
			name = strings.TrimPrefix(a.Name, "/")
		}
		ic.byName[name] = append(ic.byName[name], a)
	}
	return ic
}

// containerInProject reports whether container a belongs to the project in
// projectDir. The project path label is authoritative when present (two
// clones can share a project name); otherwise the project name label must
// match. A container with neither label is not counted: treating a stranger
// as this project's running agent would start a dormant agent, the failure
// the import must avoid. The project ID label is not used, because the local
// project_id can differ from the ID the hub knows the project by.
func containerInProject(a api.AgentInfo, projectDir, projectName string) bool {
	path := a.ProjectPath
	if path == "" {
		path = projectkeys.ProjectPathFromLabels(a.Labels)
	}
	if path != "" {
		return filepath.Clean(path) == filepath.Clean(projectDir)
	}
	name := a.Project
	if name == "" {
		name = projectkeys.ProjectNameFromLabels(a.Labels)
	}
	return name != "" && name == projectName
}

// removeExited removes agent name's exited containers. It only removes a
// container whose phase is stopped (exited), that carries this agent's name
// label and this project's path label. It never removes a running
// container, a container in any other state (created, restarting or dead,
// which a concurrent start can produce), or one whose project is known only
// by name. It returns an error when such a container cannot be removed or
// no container qualifies.
func (ic *importContainers) removeExited(ctx context.Context, name string) error {
	if ic == nil || ic.err != nil || ic.rt == nil {
		return errors.New("container runtime not available")
	}
	removed := 0
	for _, a := range ic.byName[name] {
		if !strings.EqualFold(a.Phase, string(state.PhaseStopped)) {
			continue
		}
		if a.Labels["scion.name"] != name {
			continue
		}
		path := projectkeys.ProjectPathFromLabels(a.Labels)
		if path == "" {
			path = a.ProjectPath
		}
		if path == "" || filepath.Clean(path) != filepath.Clean(ic.projectDir) {
			continue
		}
		if a.ContainerID == "" {
			return fmt.Errorf("container of agent '%s' has no ID", name)
		}
		if err := ic.rt.Delete(ctx, runtime.RunRef{ID: a.ContainerID, RunID: a.RunID}); err != nil {
			return err
		}
		removed++
	}
	if removed == 0 {
		return errors.New("no exited container with this agent's name and project path labels")
	}
	return nil
}

// state returns what the import knows about agent name's container.
func (ic *importContainers) state(name string) containerState {
	if ic == nil || ic.err != nil {
		return containerUnknown
	}
	list := ic.byName[name]
	if len(list) == 0 {
		return containerAbsent
	}
	for _, a := range list {
		if strings.EqualFold(a.Phase, string(state.PhaseRunning)) {
			return containerRunning
		}
	}
	return containerExited
}

// collectSyncedAgentNames returns the names of all agents that should be
// remembered as "previously synced" in state.yaml. This includes agents
// currently on the hub (InSync, ToRegister, RemoteOnly, Pending) as well as
// StaleLocal agents — local artifacts whose hub record was deleted but whose
// local files have not yet been cleaned up. Keeping StaleLocal agents in the
// list prevents them from being misclassified as new local agents on the next
// sync check.
func collectSyncedAgentNames(result *SyncResult) []string {
	seen := make(map[string]bool)
	for _, name := range result.InSync {
		seen[name] = true
	}
	for _, name := range result.ToRegister {
		seen[name] = true
	}
	for _, ref := range result.RemoteOnly {
		seen[ref.Name] = true
	}
	for _, ref := range result.Pending {
		seen[ref.Name] = true
	}
	for _, name := range result.StaleLocal {
		seen[name] = true
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	return names
}

// GetLocalAgents returns agent names from .scion/agents/.
func GetLocalAgents(projectPath string) ([]string, error) {
	agentsDir := filepath.Join(projectPath, "agents")

	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}

	var agents []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		// Check if it has a scion-agent config file (YAML or JSON)
		yamlPath := filepath.Join(agentsDir, entry.Name(), "scion-agent.yaml")
		jsonPath := filepath.Join(agentsDir, entry.Name(), "scion-agent.json")
		if _, err := os.Stat(yamlPath); err == nil {
			agents = append(agents, entry.Name())
		} else if _, err := os.Stat(jsonPath); err == nil {
			agents = append(agents, entry.Name())
		}
	}

	return agents, nil
}

// getLocalAgentInfo reads local agent config files to extract template and harness info.
// Returns nil if the info cannot be read.
func getLocalAgentInfo(projectPath, agentName string) *api.AgentInfo {
	agentDir := filepath.Join(projectPath, "agents", agentName)

	// Try agent-info.json first (written by the container at runtime),
	// read confined to the agent home (agenthome.ReadAgentInfo).
	agentHome := filepath.Join(agentDir, "home")
	agentInfoPath := filepath.Join(agentHome, agenthome.AgentInfoFile)
	if data, err := agenthome.ReadAgentInfo(agentHome); err == nil {
		var info api.AgentInfo
		if err := json.Unmarshal(data, &info); err == nil {
			applyFileTimestampFallback(&info, agentInfoPath)
			return &info
		}
	}

	// Fallback to scion-agent.json (legacy)
	scionJSONPath := filepath.Join(agentDir, "scion-agent.json")
	if data, err := os.ReadFile(scionJSONPath); err == nil {
		var cfg api.ScionConfig
		if err := json.Unmarshal(data, &cfg); err == nil {
			// Build a minimal AgentInfo from ScionConfig
			info := &api.AgentInfo{
				HarnessConfig: cfg.HarnessConfig,
			}
			if info.HarnessConfig == "" {
				info.HarnessConfig = cfg.Harness
			}
			applyFileTimestampFallback(info, scionJSONPath)
			return info
		}
	}

	// Fallback to scion-agent.yaml
	scionYAMLPath := filepath.Join(agentDir, "scion-agent.yaml")
	if data, err := os.ReadFile(scionYAMLPath); err == nil {
		var cfg api.ScionConfig
		if err := yaml.Unmarshal(data, &cfg); err == nil {
			info := &api.AgentInfo{
				HarnessConfig: cfg.HarnessConfig,
			}
			if info.HarnessConfig == "" {
				info.HarnessConfig = cfg.Harness
			}
			applyFileTimestampFallback(info, scionYAMLPath)
			return info
		}
	}

	return nil
}

func getLocalAgentTimestamp(info *api.AgentInfo) time.Time {
	if info == nil {
		return time.Time{}
	}
	if !info.Updated.IsZero() {
		return info.Updated.UTC()
	}
	if !info.Created.IsZero() {
		return info.Created.UTC()
	}
	return time.Time{}
}

func applyFileTimestampFallback(info *api.AgentInfo, path string) {
	if info == nil {
		return
	}
	if !info.Updated.IsZero() || !info.Created.IsZero() {
		return
	}
	// Lstat: a link at path (for example swapped in after the confined
	// read) is not followed to another file's mtime.
	stat, err := os.Lstat(path)
	if err != nil {
		return
	}
	mtime := stat.ModTime().UTC()
	info.Updated = mtime
	info.Created = mtime
}

// isProjectRegistered checks if the project is registered with the Hub.
// ensureProviderPath checks if the local broker is a provider for the project
// and ensures its local_path is set. Auto-provide creates provider records without
// a local_path, which causes agents to be provisioned in the global project.
func ensureProviderPath(ctx context.Context, hubCtx *HubContext) error {
	if hubCtx.BrokerID == "" || hubCtx.ProjectID == "" || hubCtx.ProjectPath == "" {
		return nil
	}

	ctxTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Check existing providers to see if our broker already has the correct path
	providersResp, err := hubCtx.Client.Projects().ListProviders(ctxTimeout, hubCtx.ProjectID)
	if err != nil {
		return fmt.Errorf("failed to list providers: %w", err)
	}

	for _, p := range providersResp.Providers {
		if p.BrokerID == hubCtx.BrokerID {
			if p.LocalPath == hubCtx.ProjectPath {
				// Already correct
				debugf("Provider path already set correctly: %s", p.LocalPath)
				return nil
			}
			// Path is missing or wrong — update it
			debugf("Updating provider path from %q to %q", p.LocalPath, hubCtx.ProjectPath)
			break
		}
	}

	// Add/update the provider with the correct local path
	ctxAdd, cancelAdd := context.WithTimeout(ctx, 10*time.Second)
	defer cancelAdd()

	_, err = hubCtx.Client.Projects().AddProvider(ctxAdd, hubCtx.ProjectID, &hubclient.AddProviderRequest{
		BrokerID:  hubCtx.BrokerID,
		LocalPath: hubCtx.ProjectPath,
	})
	if err != nil {
		return fmt.Errorf("failed to update provider path: %w", err)
	}

	debugf("Provider path set to %s for broker %s", hubCtx.ProjectPath, hubCtx.BrokerID)
	return nil
}

func isProjectRegistered(ctx context.Context, hubCtx *HubContext) (bool, error) {
	ctxTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Try to get the project by ID
	_, err := hubCtx.Client.Projects().Get(ctxTimeout, hubCtx.ProjectID)
	if err != nil {
		if apiclient.IsNotFoundError(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to check project registration: %w", err)
	}

	return true, nil
}

// findProjectByID attempts to find a project on the Hub with the exact same ID
// as the local project. This check runs before name-based matching to handle
// cases where the project name differs (e.g., "workspace" inside a container)
// but the project_id is the same. Returns nil if no match is found.
func findProjectByID(ctx context.Context, hubCtx *HubContext) *hubclient.Project {
	ctxTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	project, err := hubCtx.Client.Projects().Get(ctxTimeout, hubCtx.ProjectID)
	if err != nil {
		debugf("findProjectByID: no project found with ID %s: %v", hubCtx.ProjectID, err)
		return nil
	}
	return project
}

// findMatchingProjects finds projects with the same name on the Hub.
func findMatchingProjects(ctx context.Context, hubCtx *HubContext, projectName string) ([]ProjectMatch, error) {
	ctxTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resp, err := hubCtx.Client.Projects().List(ctxTimeout, &hubclient.ListProjectsOptions{
		Name: projectName,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to search for matching projects: %w", err)
	}

	var matches []ProjectMatch
	for _, g := range resp.Projects {
		matches = append(matches, ProjectMatch{
			ID:        g.ID,
			Name:      g.Name,
			Slug:      g.Slug,
			GitRemote: g.GitRemote,
		})
	}

	return matches, nil
}

// registerProject registers the project with the Hub.
func registerProject(ctx context.Context, hubCtx *HubContext, projectName string, isGlobal bool) error {
	ctxTimeout, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Get git remote (optional)
	var gitRemote string
	if !isGlobal {
		gitRemote = util.GetGitRemote()
	}

	// The broker name: the configured name (see 'runtime-broker register
	// --broker-name'), else the hostname. The hub matches the embedded
	// broker by name, so this must not re-derive the hostname.
	brokerName := config.LocalBrokerName("local-broker")

	req := &hubclient.RegisterProjectRequest{
		ID:        hubCtx.ProjectID,
		Name:      projectName,
		GitRemote: util.NormalizeGitRemote(gitRemote),
		Path:      hubCtx.ProjectPath,
		Labels:    LinkedProjectLabels(hubCtx.Endpoint, gitRemote),
		Broker: &hubclient.BrokerInfo{
			ID:   hubCtx.BrokerID,
			Name: brokerName,
		},
	}

	resp, err := hubCtx.Client.Projects().Register(ctxTimeout, req)
	if err != nil {
		return err
	}

	// Save the broker token and ID to GLOBAL settings only.
	// These are broker-level credentials, not project-specific.
	globalDir, globalErr := config.GetGlobalDir()
	if globalErr != nil {
		_, _ = fmt.Fprintf(promptOut, "Warning: failed to get global directory: %v\n", globalErr)
	} else {
		// A broker ID that is not a single path element rejects the
		// response's broker settings as a whole: neither the token nor the
		// ID is saved.
		var brokerIDErr error
		if resp.Broker != nil && resp.Broker.ID != "" {
			brokerIDErr = brokercredentials.ValidateBrokerIDPathElement(resp.Broker.ID)
		}
		if brokerIDErr != nil {
			_, _ = fmt.Fprintf(promptOut, "Warning: not saving the broker token or broker ID: %v\n", brokerIDErr)
		} else {
			if resp.BrokerToken != "" {
				if err := config.UpdateSetting(globalDir, "hub.brokerToken", resp.BrokerToken, true); err != nil {
					_, _ = fmt.Fprintf(promptOut, "Warning: failed to save broker token: %v\n", err)
				}
			}
			if resp.Broker != nil && resp.Broker.ID != "" {
				if err := config.UpdateSetting(globalDir, "hub.brokerId", resp.Broker.ID, true); err != nil {
					_, _ = fmt.Fprintf(promptOut, "Warning: failed to save broker ID: %v\n", err)
				}
			}
		}
	}

	if resp.Created {
		_, _ = fmt.Fprintf(promptOut, "Created new project: %s (ID: %s)\n", resp.Project.Name, resp.Project.ID)
	} else {
		_, _ = fmt.Fprintf(promptOut, "Linked to existing project: %s (ID: %s)\n", resp.Project.Name, resp.Project.ID)
	}
	// Always store the hub project ID in the project's own settings, even
	// when it equals the local project_id, so the link never depends on a
	// value inherited from another settings file. Don't overwrite
	// project_id: changing it shifts the external config directory,
	// orphaning settings.
	if resp.Project.ID != "" {
		if err := config.UpdateSetting(hubCtx.ProjectPath, projectkeys.ConfigHubProjectIDKey, resp.Project.ID, isGlobal); err != nil {
			_, _ = fmt.Fprintf(promptOut, "Warning: failed to save hub project ID: %v\n", err)
		} else {
			hubCtx.ProjectID = resp.Project.ID
		}
	}
	// hub.linked is recorded by the caller (finishAutoLink) once the
	// one-release import of local-mode agents has run, so a deferred import
	// is retried on the next command.
	if resp.Broker != nil {
		_, _ = fmt.Fprintf(promptOut, "Broker registered: %s (ID: %s)\n", resp.Broker.Name, resp.Broker.ID)
	}

	return nil
}

// getProjectName returns a human-readable project name.
func getProjectName(projectPath string, isGlobal bool) string {
	if isGlobal {
		return "global"
	}
	gitRemote := util.GetGitRemote()
	if gitRemote != "" {
		return util.ExtractRepoName(gitRemote)
	}
	return config.GetProjectName(projectPath)
}

// resolveEndpoint returns the hub endpoint for EnsureHubReady and hub
// project references: the caller's EndpointOverride (the CLI's resolved
// hub: --hub, a link entry or the current context), else
// SCION_HUB_ENDPOINT, else SCION_HUB_URL (inside an agent container the
// broker sets these). Settings are not read: hub.endpoint is not hub
// configuration for the CLI.
func resolveEndpoint(opts EnsureHubReadyOptions) string {
	if opts.EndpointOverride != "" {
		return opts.EndpointOverride
	}
	if ep := os.Getenv("SCION_HUB_ENDPOINT"); ep != "" {
		return ep
	}
	return os.Getenv("SCION_HUB_URL")
}

// agentTokenFileRel is the agent token file's path relative to $HOME.
var agentTokenFileRel = filepath.Join(".scion", sciontoolhub.TokenFile)

// ReadAgentTokenFile reads the canonical agent token from
// $HOME/.scion/scion-token through the shared agent token file reader, the
// same implementation the agent-side hub client uses. The home directory
// itself is trusted (it may be reached through a linked prefix); below it,
// a symbolic link, special file, multi-link file or oversized file is
// refused. It returns "" when HOME is unset, the file is absent, or the
// file is refused. A refusal prints a warning (warnf) only when something
// exists at the token path, so a credential file that is present but
// unusable is not silently ignored, while a host with no token file (even
// one whose ~/.scion is a link) stays silent.
func ReadAgentTokenFile() string {
	home := os.Getenv("HOME")
	if home == "" {
		return ""
	}
	// Trusts HOME as set by the launching environment (the user on a host,
	// the launcher in an agent). The directories above HOME must not be
	// writable by this user or any less-trusted user, so HOME itself cannot be
	// replaced; HOME may be writable. Entries below HOME are opened without
	// following links.
	token, err := sciontoolhub.ReadTokenFileUnder(home, agentTokenFileRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		// A refusal on the way to the file (for example ~/.scion being a
		// link) reports ELOOP or ENOTDIR rather than ErrNotExist. Only warn
		// when something actually exists at the token path; Lstat reads
		// metadata only and cannot block on a special file. ENOTDIR from
		// Lstat means ~/.scion is not a directory, so no token can exist.
		if _, serr := os.Lstat(filepath.Join(home, agentTokenFileRel)); errors.Is(serr, fs.ErrNotExist) || errors.Is(serr, syscall.ENOTDIR) {
			return ""
		}
		warnf("ignoring agent token file: %v", err)
		return ""
	}
	return token
}

// AuthSource constants identify the exact credential source selected by
// SelectHubCredential (never the credential itself). They match the
// hub.auth.source values reported by "scion doctor".
const (
	AuthSourceStoredLogin    = "stored_login"
	AuthSourceAgentTokenFile = "agent_token_file"
	AuthSourceEnvAuthToken   = "env_auth_token"
	AuthSourceEnvHubToken    = "env_hub_token"
	AuthSourceDev            = "dev"
)

// CredentialSelection describes the Hub credential selected by
// SelectHubCredential for an endpoint.
type CredentialSelection struct {
	// Option attaches the selected Hub credential to a hubclient, or nil
	// when no Hub credential is configured for the endpoint.
	Option hubclient.Option
	// Kind is the coarse credential kind recorded on HubContext.CredentialKind.
	Kind CredentialKind
	// Source names the exact source of the credential that will actually be
	// sent (one of the AuthSource* constants), or "" when no Hub credential
	// will be sent (including loopback endpoints where no dev token exists).
	Source string
}

// createHubClient creates a new Hub client with proper authentication, and
// reports which credential it selected (ptone/scion#2146) so a caller like
// the CLI's --all guard can key on the credential actually in
// use rather than inferring it from CLI mode. Recording the kind is purely
// observational — it never changes auth priority or behavior.
//
// Auth priority is implemented once in SelectHubCredential and shared with
// cmd/hub.go's hubClientAndAuthSourceForEndpoint (ptone/scion#2213).
// Effective-hub transport auth (environment or hubs.<name>.transport in
// context.yaml) is applied via ResolveHubTransport (ptone/scion#9808).
func createHubClient(settings *config.Settings, endpoint string) (hubclient.Client, CredentialKind, error) {
	sel := SelectHubCredential(endpoint)
	// The broker-injected agent token to the broker-injected endpoint is
	// the only exception to the transport rule (NewInjectedAgentHubClient).
	if sel.Kind == CredentialKindAgentToken {
		if client, ok := NewInjectedAgentHubClient(endpoint, 30*time.Second); ok {
			return client, sel.Kind, nil
		}
	}
	// Apply the transport rule before resolving any transport-layer credential
	// (which may initialize ADC or hit the metadata server).
	if err := CheckUserHubTransport(endpoint); err != nil {
		return nil, sel.Kind, err
	}
	opts := []hubclient.Option{hubclient.WithTimeout(30 * time.Second)}
	if sel.Option != nil {
		opts = append(opts, sel.Option)
	}
	transportSrc, transportMode, err := ResolveHubTransport(settings, endpoint)
	if err != nil {
		return nil, sel.Kind, err
	}
	if transportSrc != nil {
		opts = append(opts, hubclient.WithTransportAuth(transportSrc, transportMode))
	}
	client, err := NewUserHubClient(endpoint, opts...)
	return client, sel.Kind, err
}

// SelectHubCredential picks the authentication option used for endpoint in
// the canonical CLI priority order and reports both its coarse CredentialKind
// and exact AuthSource. It makes no network calls.
//
// Note: hub.token and hub.apiKey are deprecated and no longer used for auth.
// Auth priority: OAuth credentials > scion-token file > SCION_AUTH_TOKEN env > SCION_HUB_TOKEN env >
// auto dev auth, which applies to a loopback hub only (IsLocalhostEndpoint).
// Exception: for localhost endpoints, dev auth takes priority over non-dev agent tokens
// to avoid stale scion-token files from previous remote hub connections. This exception
// is suppressed for hub-managed agents (config.IsHubManagedAgent(), i.e. SCION_AGENT_ID
// is set): inside a container the Runtime Broker started, the scion-token file is freshly
// minted for *this* Hub, not stale, and some Hub endpoints (e.g. an agent's own outbound
// message to a user) require the real per-agent identity that only that token carries —
// dev auth resolves to a superuser/dev identity, not any specific agent, so it 401s on
// self-only endpoints.
func SelectHubCredential(endpoint string) CredentialSelection {
	// 1. Check for OAuth credentials from scion hub auth login
	if accessToken := credentials.GetAccessToken(endpoint); accessToken != "" {
		return CredentialSelection{
			Option: hubclient.WithBearerToken(accessToken),
			Kind:   CredentialKindOAuth,
			Source: AuthSourceStoredLogin,
		}
	}

	// 2. Check for agent token from canonical token file, then bootstrap env var
	if token := ReadAgentTokenFile(); token != "" {
		if !apiclient.IsDevToken(token) && IsLocalhostEndpoint(endpoint) && !config.IsHubManagedAgent() {
			if devToken := apiclient.ResolveDevToken(); devToken != "" {
				return CredentialSelection{
					Option: hubclient.WithBearerToken(devToken),
					Kind:   CredentialKindDevAuto,
					Source: AuthSourceDev,
				}
			}
		}
		return CredentialSelection{
			Option: hubclient.WithAgentToken(token),
			Kind:   CredentialKindAgentToken,
			Source: AuthSourceAgentTokenFile,
		}
	} else if token := os.Getenv("SCION_AUTH_TOKEN"); token != "" {
		return CredentialSelection{
			Option: hubclient.WithAgentToken(token),
			Kind:   CredentialKindAgentToken,
			Source: AuthSourceEnvAuthToken,
		}
	}

	// 3. Check for hub-mode token (running inside a container)
	if token := os.Getenv("SCION_HUB_TOKEN"); token != "" {
		return CredentialSelection{
			Option: hubclient.WithBearerToken(token),
			Kind:   CredentialKindHubToken,
			Source: AuthSourceEnvHubToken,
		}
	}

	// 4. Fallback to auto dev auth, for a loopback hub only: a dev token
	// is valid only on the local workstation server that wrote it.
	if !IsLocalhostEndpoint(endpoint) {
		return CredentialSelection{Kind: CredentialKindNone}
	}
	source := ""
	if apiclient.ResolveDevToken() != "" {
		source = AuthSourceDev
	}
	return CredentialSelection{
		Option: hubclient.WithAutoDevAuth(),
		Kind:   CredentialKindDevAuto,
		Source: source,
	}
}

// LinkedProjectLabels returns the labels a CLI registration of a local
// project directory sends to the hub. A git project registered on the local
// workstation hub is labelled worktree-per-agent, so the co-located broker
// gives each new agent a git worktree of the user's own checkout instead of
// a clone. Any other registration (no git remote, or any other hub) sends
// no labels and keeps the hub's default.
//
// The hub stores the label only when the registration creates the project;
// it is ignored for a project that already exists, and it cannot be added
// later.
func LinkedProjectLabels(endpoint, gitRemote string) map[string]string {
	if gitRemote == "" || !IsLocalWorkstationEndpoint(endpoint) {
		return nil
	}
	return map[string]string{store.LabelWorkspaceMode: store.WorkspaceModeWorktreePerAgent}
}

// IsLocalWorkstationEndpoint reports whether endpoint is the local
// workstation hub: its host is a loopback address and the CLI authenticates
// to it with the dev token (SCION_DEV_TOKEN, SCION_DEV_TOKEN_FILE or
// ~/.scion/dev-token). A dev token only exists for a loopback workstation
// server, so a remote or tunnelled hub on localhost reached with a real
// credential (OAuth login, agent token, SCION_HUB_TOKEN) is not one.
// It makes no network calls.
func IsLocalWorkstationEndpoint(endpoint string) bool {
	if !IsLocalhostEndpoint(endpoint) {
		return false
	}
	if sel := SelectHubCredential(endpoint); sel.Kind != CredentialKindDevAuto {
		return false
	}
	return apiclient.ResolveDevToken() != ""
}

// UsesUserAccessToken reports whether kind is a SCION_HUB_TOKEN bearer token
// that is a user access token (UAT): a token scoped to a single project and
// a set of action scopes. See 'scion hub token'.
func UsesUserAccessToken(kind CredentialKind) bool {
	return kind == CredentialKindHubToken && IsUserAccessToken(os.Getenv("SCION_HUB_TOKEN"))
}

// IsUserAccessToken reports whether token is a user access token.
func IsUserAccessToken(token string) bool {
	return strings.HasPrefix(token, store.UATPrefix)
}

// ErrScopedTokenProjectNotFound marks the error returned when the project
// lookup answers 404 Not Found under a user access token.
var ErrScopedTokenProjectNotFound = errors.New("project not found under the user access token")

// ScopedTokenProjectNotFoundError explains a 404 on the project lookup under
// a user access token. The hub answers 404 rather than 403 when the token
// does not carry project:read, so the likely cause is a missing scope, not
// an unregistered project. projectID is the ID the CLI looked up.
func ScopedTokenProjectNotFoundError(projectID string) error {
	return fmt.Errorf("%w: the Hub returned 404 Not Found for project %s while using the user access token in SCION_HUB_TOKEN\n\n"+
		"The token most likely lacks the project:read scope, which the CLI needs to look up the project.\n"+
		"Create a token that includes it, for example:\n"+
		"  scion hub token create --project <project> --name <name> --scopes project:read,agent:list,agent:read\n\n"+
		"If the token already has project:read, check that this checkout is linked to the project the token is scoped to.\n"+
		"A user access token cannot register a new project, so the CLI does not try",
		ErrScopedTokenProjectNotFound, projectID)
}

// ScopedTokenProjectLookupEmptyError explains a project reference (slug,
// name or git URL) that matched nothing under a user access token. The hub
// lists projects to a token only with project:list (and reads them with
// project:read), so an empty result is most likely a missing scope. The
// message is the same whether or not the project exists. ref is the
// reference the CLI looked up.
func ScopedTokenProjectLookupEmptyError(ref string) error {
	return fmt.Errorf("%w: the Hub found no project matching '%s' while using the user access token in SCION_HUB_TOKEN\n\n"+
		"The token most likely lacks the project:read and project:list scopes, which the CLI needs to look up the project.\n"+
		"project:manage does not include them. Create a token that includes them, for example:\n"+
		"  scion hub token create --project <project> --name <name> --scopes project:read,project:list,agent:list,agent:read\n\n"+
		"If the token already has both, check that the reference names the project the token is scoped to",
		ErrScopedTokenProjectNotFound, ref)
}

// IsLocalhostEndpoint reports whether endpoint is a loopback hub: its host is
// localhost, 127.0.0.1 or ::1. It is the one rule for where a dev credential
// may go: the CLI reports one only for such a hub and sends one only to it.
func IsLocalhostEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// emptyResponseNote replaces the hub-check hint when the hub answered a call
// that needs a body with an empty response (apiclient.ErrNoContent). The hub
// was reachable, so telling the user to check it would be misleading. The
// wording matches the note used by the CLI command paths in cmd.
const emptyResponseNote = "\n\nThe hub returned an empty response where a result was expected."

// wrapHubError wraps a Hub error with guidance for the user:
//   - An empty response from a call that needs a body (an error wrapping
//     apiclient.ErrNoContent) gets a note saying so and no hub-check hint,
//     since the hub was reachable.
//   - A 401 asks the user to log in again, or, inside a hub-managed agent,
//     says the hub rejected the agent's credentials.
//   - Any other error gets the HubCheckHint for endpoint (check the local
//     server, or 'scion hub status' for any other hub). Inside a hub-managed
//     agent no hint is added: the agent cannot run those commands. With no
//     endpoint no hint is added either.
func wrapHubError(endpoint string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, apiclient.ErrNoContent) {
		return fmt.Errorf("%w%s", err, emptyResponseNote)
	}
	if apiclient.IsUnauthorizedError(err) {
		// `scion hub` is filtered out of the command tree in agent mode, so a
		// hub-managed agent cannot run `scion hub auth login` and must not be
		// told to. Keep the underlying error instead of discarding it.
		if config.IsHubManagedAgent() {
			return fmt.Errorf("hub rejected this agent's credentials: %w", err)
		}
		return fmt.Errorf("authentication failed, login to hub with 'scion hub auth login'")
	}
	// No hint without an endpoint: the error already says how to configure
	// one, and there is no hub to check. A transport refusal sent nothing,
	// and its text already names the fix.
	if config.IsHubManagedAgent() || endpoint == "" || errors.Is(err, config.ErrPlaintextNonLoopback) {
		return err
	}
	return fmt.Errorf("%w\n\n%s", err, HubCheckHint(endpoint))
}

// HubCheckHint is the remedy shown with a hub error when the hub may be
// down or failing. For the local workstation endpoint it points at the
// local server; for any other endpoint it points at 'scion hub status'.
func HubCheckHint(endpoint string) string {
	if IsLocalWorkstationEndpoint(endpoint) {
		return "Is the local server running? Check with 'scion server status'; start it with 'scion server start'."
	}
	return "Check the hub with 'scion hub status'."
}

// cleanupProjectBrokerCredentials removes stale broker credentials from project settings.
// These should only exist in global settings, not project-specific.
// Earlier versions of scion incorrectly wrote them to project settings.
//
// For legacy files: removes hub.brokerId and hub.brokerToken
// For v1 files: removes server.broker.broker_id and server.broker.broker_token
func cleanupProjectBrokerCredentials(projectPath string) {
	settingsPath := config.GetSettingsPath(projectPath)
	if settingsPath == "" {
		return
	}

	data, err := os.ReadFile(settingsPath)
	if err != nil {
		return
	}

	// Detect format
	version, _ := config.DetectSettingsFormat(data)

	if version != "" {
		// V1 versioned format: check for broker_id/broker_token under server.broker
		content := string(data)
		if !strings.Contains(content, "broker_id") && !strings.Contains(content, "broker_token") {
			return
		}

		// Load, modify and save under the settings-file lock.
		err := config.LoadModifySaveVersionedSettings(projectPath, func(vs *config.VersionedSettings) error {
			if vs.Server == nil || vs.Server.Broker == nil {
				return config.ErrSkipSave
			}
			modified := false
			if vs.Server.Broker.BrokerID != "" {
				vs.Server.Broker.BrokerID = ""
				modified = true
				debugf("Removed stale server.broker.broker_id from project settings")
			}
			if vs.Server.Broker.BrokerToken != "" {
				vs.Server.Broker.BrokerToken = ""
				modified = true
				debugf("Removed stale server.broker.broker_token from project settings")
			}
			if !modified {
				return config.ErrSkipSave
			}
			return nil
		})
		if err != nil {
			warnf("failed to clean v1 project settings: %v", err)
		}
		return
	}

	// Legacy format: check for brokerId/brokerToken under hub
	content := string(data)
	if !strings.Contains(content, "brokerId") && !strings.Contains(content, "brokerToken") {
		return
	}

	// Re-read, modify and write under the settings lock (the file may have
	// changed, or been migrated, since the read above).
	err = config.RewriteSettingsFile(projectPath, func(settingsPath string, data []byte) ([]byte, error) {
		if version, _ := config.DetectSettingsFormat(data); version != "" {
			return nil, config.ErrSkipSave
		}

		// Parse and check if hub section has these keys
		var settings map[string]interface{}
		ext := filepath.Ext(settingsPath)
		isYAML := ext == ".yaml" || ext == ".yml"

		if isYAML {
			if err := yaml.Unmarshal(data, &settings); err != nil {
				warnf("failed to parse project settings YAML: %v", err)
				return nil, config.ErrSkipSave
			}
		} else {
			if err := util.UnmarshalJSONC(data, &settings); err != nil {
				warnf("failed to parse project settings JSON: %v", err)
				return nil, config.ErrSkipSave
			}
		}

		hubSection, ok := settings["hub"].(map[string]interface{})
		if !ok {
			return nil, config.ErrSkipSave
		}

		modified := false
		if _, hasHostId := hubSection["brokerId"]; hasHostId {
			delete(hubSection, "brokerId")
			modified = true
			debugf("Removed stale hub.brokerId from project settings")
		}
		if _, hasHostToken := hubSection["brokerToken"]; hasHostToken {
			delete(hubSection, "brokerToken")
			modified = true
			debugf("Removed stale hub.brokerToken from project settings")
		}

		if !modified {
			return nil, config.ErrSkipSave
		}

		// Write back the cleaned settings in the same format
		if isYAML {
			newData, err := yaml.Marshal(settings)
			if err != nil {
				warnf("failed to marshal cleaned settings as YAML: %v", err)
				return nil, config.ErrSkipSave
			}
			return newData, nil
		}
		newData, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			warnf("failed to marshal cleaned settings as JSON: %v", err)
			return nil, config.ErrSkipSave
		}
		return newData, nil
	})
	if err != nil {
		warnf("failed to write cleaned settings: %v", err)
	}
}

// hubGlobalProjectSlug is the reserved slug of the hub's Global project
// (see pkg/hub/provider_localpath.go globalProjectSlug).
const hubGlobalProjectSlug = "global"

// resolveHubGlobalProjectID returns the ID of the hub project with the
// reserved slug "global". Only the slug identifies the Global project;
// project names are client-settable, so there is no name fallback.
func resolveHubGlobalProjectID(ctx context.Context, client hubclient.Client, endpoint string) (string, error) {
	resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{Slug: hubGlobalProjectSlug})
	if err != nil {
		return "", wrapHubError(endpoint, fmt.Errorf("failed to look up the Global project on hub %s: %w", config.RedactURL(endpoint), err))
	}
	if len(resp.Projects) == 0 {
		return "", fmt.Errorf("no project with slug %q was found on hub %s, or you do not have access to it.\n\n"+
			"--global (-g global) targets the hub's Global project when no local global project is linked.\n"+
			"Ask a hub admin to create it or grant access, or pass --project <slug|id> to target another hub project", hubGlobalProjectSlug, config.RedactURL(endpoint))
	}
	return resp.Projects[0].ID, nil
}

// loadOwnSettings loads one of projectSettingsDirs' directories: the global
// directory as the user's own (links allowed), a project directory as a
// project settings layer (config.LoadProjectSettingsFromDir).
func loadOwnSettings(dir string, isGlobal bool) (*config.Settings, error) {
	if isGlobal {
		return config.LoadSettingsFromDir(dir)
	}
	return config.LoadProjectSettingsFromDir(dir)
}
