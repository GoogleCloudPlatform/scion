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
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/credentials"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	sciontoolhub "github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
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

// notConfiguredError returns a HubNotConfiguredError.
func notConfiguredError(_ string, _ bool) error {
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

	// Record hub.linked=true for a project whose link was never recorded.
	if linkedHere || ProjectLinkedSetting(resolvedPath, isGlobal) == nil {
		finishAutoLink(hubCtx)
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

// finishAutoLink records hub.linked=true for a project whose link was not
// recorded yet. Failures are warnings: the command itself goes on.
func finishAutoLink(hubCtx *HubContext) {
	if err := config.UpdateSetting(hubCtx.ProjectPath, "hub.linked", "true", hubCtx.IsGlobal); err != nil {
		warnf("failed to record the hub link: %v", err)
	}
}

// providerLocalPath returns the local_path to register for hubCtx's broker on
// hubCtx.ProjectID. When hubCtx.ProjectPath is the global scion directory (or
// the home directory whose .scion entry is that directory), it is registered
// only when the linked Hub project is the global project (slug "global");
// otherwise an empty string is returned so the broker resolves the project by
// slug rather than provisioning under ~/.scion/agents (ptone/scion#3009).
func providerLocalPath(ctx context.Context, hubCtx *HubContext) (string, error) {
	isGlobalPath := hubCtx.IsGlobal ||
		config.IsGlobalProjectDir(hubCtx.ProjectPath) ||
		config.IsGlobalProjectDir(filepath.Join(hubCtx.ProjectPath, config.DotScion))
	if !isGlobalPath {
		return hubCtx.ProjectPath, nil
	}

	ctxProject, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	project, err := hubCtx.Client.Projects().Get(ctxProject, hubCtx.ProjectID)
	if err != nil {
		return "", fmt.Errorf("failed to inspect project %s: %w", hubCtx.ProjectID, err)
	}
	if project == nil {
		return "", fmt.Errorf("failed to inspect project %s: project is nil", hubCtx.ProjectID)
	}
	if !config.IsGlobalProjectSlug(project.Slug) {
		debugf("Global directory %s is linked to non-global project %s (slug %q); omitting provider local_path",
			hubCtx.ProjectPath, hubCtx.ProjectID, project.Slug)
		return "", nil
	}
	return hubCtx.ProjectPath, nil
}

// ensureProviderPath checks if the local broker is a provider for the project
// and ensures its local_path is set. Auto-provide creates provider records without
// a local_path, which causes agents to be provisioned in the global project.
func ensureProviderPath(ctx context.Context, hubCtx *HubContext) error {
	if hubCtx.BrokerID == "" || hubCtx.ProjectID == "" || hubCtx.ProjectPath == "" {
		return nil
	}

	localPath, err := providerLocalPath(ctx, hubCtx)
	if err != nil {
		return err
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
			if p.LocalPath == localPath {
				// Already correct
				debugf("Provider path already set correctly: %q", p.LocalPath)
				return nil
			}
			// Path is missing or wrong — update it
			debugf("Updating provider path from %q to %q", p.LocalPath, localPath)
			break
		}
	}

	// Add/update the provider with the resolved local path
	ctxAdd, cancelAdd := context.WithTimeout(ctx, 10*time.Second)
	defer cancelAdd()

	_, err = hubCtx.Client.Projects().AddProvider(ctxAdd, hubCtx.ProjectID, &hubclient.AddProviderRequest{
		BrokerID:  hubCtx.BrokerID,
		LocalPath: localPath,
	})
	if err != nil {
		return fmt.Errorf("failed to update provider path: %w", err)
	}

	debugf("Provider path set to %q for broker %s", localPath, hubCtx.BrokerID)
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

// resolveHubGlobalProjectID returns the ID of the hub project with the
// reserved slug config.GlobalProjectSlug. Only the slug identifies the Global
// project; project names are client-settable, so there is no name fallback.
func resolveHubGlobalProjectID(ctx context.Context, client hubclient.Client, endpoint string) (string, error) {
	resp, err := client.Projects().List(ctx, &hubclient.ListProjectsOptions{Slug: config.GlobalProjectSlug})
	if err != nil {
		return "", wrapHubError(endpoint, fmt.Errorf("failed to look up the Global project on hub %s: %w", config.RedactURL(endpoint), err))
	}
	if len(resp.Projects) == 0 {
		return "", fmt.Errorf("no project with slug %q was found on hub %s, or you do not have access to it.\n\n"+
			"--global (-g global) targets the hub's Global project when no local global project is linked.\n"+
			"Ask a hub admin to create it or grant access, or pass --project <slug|id> to target another hub project", config.GlobalProjectSlug, config.RedactURL(endpoint))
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
