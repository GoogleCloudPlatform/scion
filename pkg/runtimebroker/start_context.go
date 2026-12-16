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

package runtimebroker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appcache"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/google/uuid"
)

// startContext holds all the resolved state needed to start an agent.
// It is built by buildStartContext from the various handler-specific inputs,
// unifying project path resolution, env merging, template hydration, and
// manager selection into a single code path.
type startContext struct {
	Opts         api.StartOptions
	TemplateSlug string
	Manager      agent.Manager

	// ownedStart is the flat instance's ownership mirror installed for
	// Opts.RunID (installOwnedStart), or nil when none was installed.
	ownedStart *ownedStart

	// RuntimeType is the runtime type this dispatch resolved to through
	// resolveExistingAgentManager (dispatchRuntimeType; pinned to the
	// found-on runtime on restart), which can differ from the broker's
	// default runtime. The create path reports it to the hub.
	RuntimeType string

	// Resolution is the full runtime resolution behind Manager and
	// RuntimeType (the same resolveExistingAgentManager call), with How
	// settled for the operation (forCreate / forExistingAgent). The create
	// path resolves its Kubernetes placement from it.
	Resolution runtimeResolution

	// EnvClassifications is the merged provenance map: what the hub sent,
	// plus the broker-written keys classified in buildStartContext. Nil means
	// the hub sent none — see api.EnvKind's three-state contract. No consumer
	// yet (GoogleCloudPlatform/scion#127 P3b); this exists so the broker's
	// own classifications survive the function that computes them.
	EnvClassifications map[string]api.EnvKind

	// ProvisionedWorktreeRepoRoot is the shared-base repo root when
	// tryProvisionWorktree provisioned a broker-managed worktree for this
	// dispatch, or "" otherwise. It never crosses the wire — it is broker-local
	// state, discovered only as a side effect of buildStartContext's own
	// provisioning work. The caller threads it onto ctx via
	// api.ContextWithProvisionedWorktreeRepoRoot before calling
	// Manager.Start/Provision, exactly like withHubAgentDefaults threads
	// req.Config's agent_defaults.
	ProvisionedWorktreeRepoRoot string

	// AssignSelection is the profile and runtime entry a GCP identity
	// "assign" dispatch on Kubernetes read its ServiceAccount mapping and
	// namespace from, or nil when no ServiceAccount was resolved. The start
	// and restart handlers compare it with their own later resolution.
	AssignSelection *dispatchProfileSelection

	// BlockSelection is the profile and runtime entry a GCP identity
	// "block" dispatch on Kubernetes read its block ServiceAccount from, or
	// nil when the dispatch is not one. Compared the same way as
	// AssignSelection.
	BlockSelection *dispatchProfileSelection

	// CloudRunSelection is the profile and runtime entry a Cloud Run
	// dispatch with the hub.cloudrun_native_identity experiment read its
	// allow-list from, or nil when no Cloud Run identity was resolved.
	// Compared the same way as AssignSelection
	// (rejectCloudRunIdentityRuntimeChange).
	CloudRunSelection *dispatchProfileSelection

	// Warnings holds client-safe broker warnings produced while building the
	// start context (such as a dropped non-hub-issued SCION_AUTH_TOKEN).
	// Callers append these to AgentResponse.Warnings.
	Warnings []string
}

const (
	hubVersionSkewAuthTokenMessage = "Hub did not send env classifications (version skew); upgrade Hub to a version that classifies SCION_AUTH_TOKEN"
	ignoredNonHubAuthTokenWarning  = "Ignored non-hub-issued SCION_AUTH_TOKEN from agent config environment"
)

// startContextInputs captures the handler-specific fields that vary across
// createAgent, startAgent, and restartAgent. Each handler populates this from
// its own request structure, then calls buildStartContext. A finalize-env
// dispatch reaches the broker as a full create request (see
// DispatchFinalizeEnv on the Hub side), so it takes the createAgent path.
type startContextInputs struct {
	// Agent identity
	Name    string
	AgentID string // Hub UUID (for env injection and logging)
	// OwnershipAgentID is the Hub agent ID a flat instance records
	// ownership under when AgentID is not set for the operation (restart
	// carries it only in the Hub-injected resolved env).
	OwnershipAgentID string
	Slug             string

	// SharedWorkspace is the shared-workspace flag for a start/restart that
	// carries no Config (restart): it selects the agents root the agent's
	// broker-side state is read from, the same one Start uses. A Config's
	// own SharedWorkspace is used as well when present.
	SharedWorkspace bool

	// HubProfile is the profile a start or restart request carries (wire
	// key profile; nil when an older Hub sent none). It is used only for
	// an agent without an image provenance record (hubSentProfile).
	HubProfile *string

	// Project
	ProjectPath string
	ProjectSlug string
	ProjectID   string
	// PreviousProjectIDs are the Hub's earlier IDs of this project, for a
	// git project's re-link (relinkSharedProjectIdentity).
	PreviousProjectIDs []string
	// ProjectPathFromContainer is set when ProjectPath was recovered from
	// the agent's listed container rather than sent by the caller. That
	// value is the resolved .scion directory the container recorded, not a
	// project root, so it is used for settings and saved-profile resolution
	// only: the hub-managed marker block and host-side worktree provisioning,
	// which treat ProjectPath as a project root, skip it.
	ProjectPathFromContainer bool
	// HubGlobalProject is set when the hub marked this dispatch as its
	// global project by sending the global slug alongside ProjectPath (see
	// splitHubGlobalSlug). ProjectSlug is then left empty, so the path
	// alone resolves the project, as for any dispatch with a path.
	HubGlobalProject bool

	// Config from CreateAgentConfig (nil for startAgent/restartAgent)
	Config *CreateAgentConfig

	// AppSnapshot carries the bound Scion Application snapshot to mount
	// read-only into the agent container (ptone/scion#11027).
	AppSnapshot *api.AppSnapshotMount

	// Persistence is the hub's stamped persistence for this dispatch
	// (StartOptions.Persistence); see ephemeralPersistenceRefusal.
	Persistence api.Persistence

	// TelemetryPolicy is the project's enforced telemetry on/off sent on a
	// start or restart body (create carries it as Config.TelemetryPolicy).
	// See resolveTelemetryOverride.
	TelemetryPolicy *bool

	// InitFirewall is the hub's operator-authoritative egress firewall policy
	// parsed and normalized from the top-level initFirewall wire field (never
	// from Config, InlineConfig, or env). buildStartContext unions it with
	// s.config.InitFirewall before placing it on StartOptions.InitFirewall.
	InitFirewall firewallpolicy.Policy

	// InlineConfig for provisioning
	InlineConfig *api.ScionConfig

	// SharedDirs from project
	SharedDirs []api.SharedDir

	// Hub auth
	HubEndpoint string
	AgentToken  string
	CreatorName string

	// Env
	ResolvedEnv        map[string]string
	EnvClassifications map[string]api.EnvKind
	ResolvedSecrets    []api.ResolvedSecret

	// Hub peer identity / capabilities (additive; empty from older Hubs).
	HubVersion      string
	HubCapabilities []string

	// Behavior
	NoAuth bool
	Attach bool

	// WorkspaceMode is the resolved workspace sharing mode for the project
	// (e.g. "worktree-per-agent"). Threaded from CreateAgentRequest so the
	// broker can branch dispatch without re-deriving from labels.
	WorkspaceMode string

	// WorkspaceStoragePath is the create request's GCS bootstrap path. The
	// workspace is downloaded after buildStartContext (createAgent /
	// runLaunch), so it is threaded here only so the workspace-source
	// checks see it as the explicit source it is.
	WorkspaceStoragePath string
	// RunID is the hub-minted per-run identity for this dispatch
	// (ptone/scion#2550), passed to StartOptions.RunID. Empty from an older
	// hub; pkg/agent then mints one itself.
	RunID string
	// TemplateName is the agent's template slug as sent on start and
	// restart. It is used for naming only (StartOptions.TemplateName) and
	// never to locate or load a template; a create's Config.Template slug
	// takes precedence. A content hash is ignored.
	TemplateName string
	// TemplateID and TemplateHash are the agent's Hub template identity as
	// sent on start and restart (ptone/scion#2157). They are used only when
	// the agent has to be provisioned again because its broker-side state
	// did not survive the stop: the template is then hydrated from them,
	// as create hydrates it. See applyStartTemplateIdentity.
	TemplateID   string
	TemplateHash string

	// HTTP request (for hub connection resolution)
	HTTPRequest *http.Request

	// Operation identifies which dispatch path is calling buildStartContext,
	// so the hub endpoint resolver is chosen explicitly by the caller rather
	// than inferred from request shape (see resolveEffectiveHubEndpoint).
	// Required: buildStartContext rejects the zero value.
	Operation startOperation

	// PolicyPreflight, set by createAgent when the harness-config policy can
	// refuse, runs agent.PreflightResolve (with the policy hook attached to
	// ctx by the caller) right after hydration and before any workspace
	// step, so a refusal happens before a worktree, agent directory, staged
	// bundle or container exists. Hub-managed project path initialization
	// and hydration precede it, since resolution reads their results.
	PolicyPreflight bool

	// PinnedRuntime is the runtime a restart found the agent's container
	// on. With no saved or provisioned profile, the runtime selection uses
	// it instead of the project's active profile, so the start lands on
	// the runtime the stop acts on. Zero value: no pin.
	PinnedRuntime pinnedRuntime

	// Prehydrated carries hydration results createAgent's preflights
	// already obtained, so launch provisions the same bundle they evaluated
	// instead of hydrating again. Zero value (startAgent, restartAgent):
	// hydrate here as usual.
	Prehydrated prehydratedBundle

	// OwnedAbandon, set by createAgent on a flat instance, receives the
	// create's reservation (ptone/scion#5768): it is filled when the run is
	// reserved, so a failure response can release it. Nil for start and
	// restart, whose runs are never released this way.
	OwnedAbandon *ownedCreateAbandon

	// HomeFiles are create-only files written under .scion/ in the agent home
	// directory during fresh provisioning.
	HomeFiles []api.HomeFile

	// GitHubTokenInstallationOnly instructs the broker and agent env builder to
	// refuse host-env passthrough and non-Hub config/bundle injection for
	// blocked GitHub token keys (Stage 2 §5.1a, ptone/scion#8058).
	GitHubTokenInstallationOnly bool

	// GitSSH carries the project's verified SSH private key and pinned
	// known_hosts lines for an SSH project remote (design §3.9.3, P7b).
	// Held in memory only.
	GitSSH *api.ProvisionGitSSH
}

// prehydratedBundle records hub hydration already performed for a dispatch.
// A Done flag means hydration completed without error; its Path may be empty
// (unstamped, hash-only, or no resolver), which still means "do not hydrate
// again".
type prehydratedBundle struct {
	TemplateDone      bool
	TemplatePath      string
	HarnessConfigDone bool
	HarnessConfigPath string
}

// buildStartContext unifies the common startup logic shared by createAgent,
// startAgent, and restartAgent:
//   - Hub-managed project path resolution (ProjectSlug → ~/.scion.projects/<slug>/)
//   - Merged env assembly (resolved env + config env + auth + hub endpoint + broker identity)
//   - Template hydration
//   - Git-clone env injection
//   - Telemetry override translation
//   - Resolved secrets passthrough
//   - Manager resolution
//
// The caller may further customize the returned startContext before calling
// mgr.Start or mgr.Provision.
func (s *Server) buildStartContext(ctx context.Context, in startContextInputs) (_ *startContext, retErr error) {
	var appLeaseOwner string
	defer func() {
		if retErr != nil && appLeaseOwner != "" {
			s.releaseAppSnapshotLease(appLeaseOwner)
		}
	}()
	// The caller must name its operation explicitly: resolveEffectiveHubEndpoint's
	// ranking depends on it, and there is no safe default to infer from
	// request shape. Checked first, before any directory or file side effect.
	if !in.Operation.valid() {
		return nil, &startContextError{
			Status:  http.StatusInternalServerError,
			Message: fmt.Sprintf("buildStartContext: Operation not set or unrecognized: %q", in.Operation),
		}
	}
	// A flat cloudrun instance checks its GCP identity decision here, ahead
	// of every side effect below: the ownership record, the project files
	// and the identity resolution (E-10, ptone/scion#8182).
	if _, sce := s.flatCloudRunIdentityDecision(in); sce != nil {
		return nil, sce
	}
	// A flat cloudrun instance likewise refuses worktree-per-agent ahead of
	// every ownership, project-file or worktree side effect (ptone/scion#7865).
	if sce := s.flatCloudRunWorktreePerAgentRefusal(in); sce != nil {
		return nil, sce
	}
	// A flat local-container instance on shared (NFS) project storage likewise
	// refuses worktree-per-agent ahead of any side effect (ptone/scion#8646).
	if sce := s.flatLocalContainerNFSWorktreePerAgentRefusal(in); sce != nil {
		return nil, sce
	}
	// An ephemeral start is refused, before any side effect, unless the hub
	// sent its experiment with this dispatch.
	if sce := ephemeralPersistenceRefusal(ctx, in); sce != nil {
		return nil, sce
	}
	// Re-check broker on-disk layout (private-state permissions and retired
	// project markers) before any directory or file side effect; when
	// repairable findings exist and the dispatch carries broker.layout_repair,
	// repair once under lock before resolving the project path.
	var hubDefaults *api.HubAgentDefaults
	if in.Config != nil {
		hubDefaults = in.Config.HubAgentDefaults
	}
	layoutAgentName := in.Slug
	if layoutAgentName == "" {
		layoutAgentName = api.Slugify(in.Name)
	}
	isCheck := in.Config != nil && in.Config.DockerCheck
	if !isCheck {
		if sce := s.checkAndRepairBrokerLayout(ctx, layoutProjectSlug(in.ProjectSlug, in.ProjectPath), layoutAgentName, hubDefaults); sce != nil {
			return nil, sce
		}
	}

	ctx, span := tracer.Start(ctx, "broker.agent.provision")
	defer span.End()
	span.SetAttributes(attribute.String("scion.agent.name", in.Name))

	// A flat instance records the run in its durable ownership record
	// before any agent file or runtime object exists (ptone/scion#3274).
	// On a shared-workspace start, a project re-link first carries this
	// instance's active ownership record from the earlier project ID to the
	// current one before beginOwnedRunInfo checks it (ptone/scion#4764,
	// ptone/scion#4765); an unowned !create is refused here before any
	// workspace path or lock is touched.
	sharedWorkspace := in.SharedWorkspace || (in.Config != nil && in.Config.SharedWorkspace)
	var ownedProjectID, ownedAgentID, ownedSlug, candidateAgentID string
	var ownedKey ownedRunKey
	var runHold *ownedHold
	ownedSuccess := false
	defer func() {
		if !ownedSuccess && in.Operation != opCreate && ownedKey.runID != "" {
			s.retireEmptyOwnedRun(ownedKey, runHold)
		}
	}()
	var recordOwnedRun func() *startContextError
	if s.ownership != nil {
		if in.RunID == "" {
			in.RunID = uuid.NewString()
		}
		ownedSlug = in.Slug
		if ownedSlug == "" {
			ownedSlug = api.Slugify(in.Name)
		}
		candidateAgentID = in.AgentID
		if candidateAgentID == "" {
			candidateAgentID = in.OwnershipAgentID
		}
		recorded := false
		recordOwnedRun = func() *startContextError {
			if recorded {
				return nil
			}
			ab := in.OwnedAbandon
			if in.Operation != opCreate {
				ab = nil
			}
			key := ownedRunKey{projectID: in.ProjectID, agentID: candidateAgentID, runID: in.RunID}
			var hold *ownedHold
			if ab != nil || in.Operation != opCreate {
				hold = s.holdOwnedRun(key)
			}
			began, err := s.beginOwnedRunInfo(in.ProjectID, candidateAgentID, ownedSlug, in.RunID, in.Operation == opCreate)
			if err != nil {
				hold.release()
				span.SetStatus(codes.Error, err.Error())
				return s.ownershipStartContextError(err, ownedSlug)
			}
			if ab != nil {
				*ab = ownedCreateAbandon{armed: true, key: key, slug: ownedSlug, name: in.Name,
					projectPath: in.ProjectPath, hubProjectID: in.ProjectID, began: began, hold: hold}
			}
			ownedProjectID, ownedAgentID = in.ProjectID, candidateAgentID
			ownedKey, runHold = key, hold
			recorded = true
			return nil
		}
		switch {
		case !sharedWorkspace:
			if sce := recordOwnedRun(); sce != nil {
				return nil, sce
			}
		case in.ProjectID == "" || candidateAgentID == "":
			if sce := recordOwnedRun(); sce != nil {
				return nil, sce
			}
		case in.Operation != opCreate:
			if has, err := s.ownership.HasActiveAgent(candidateAgentID); err != nil || !has {
				if sce := recordOwnedRun(); sce != nil {
					return nil, sce
				}
			}
		}
	}

	// --- Hub-managed project path resolution ---
	defer func() {
		// The release proof looks for the agent's files where this
		// dispatch puts them.
		if in.OwnedAbandon != nil && in.OwnedAbandon.armed {
			in.OwnedAbandon.projectPath = in.ProjectPath
		}
	}()
	// On a shared storage backend: the Layout's project root
	// (sharedHubProjectPath), checked, never written.
	if in.ProjectSlug != "" && in.ProjectPath == "" {
		sharedPath, shared, sce := s.sharedHubProjectPath(ctx, in.ProjectID)
		if sce != nil {
			span.SetStatus(codes.Error, startContextSpanText(sce))
			return nil, sce
		}
		if shared {
			in.ProjectPath = sharedPath
		}
	}
	if in.ProjectSlug != "" && in.ProjectPath == "" {
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			return nil, &startContextError{Status: http.StatusInternalServerError, Message: "Failed to resolve the global config directory", OriginalErr: err}
		}
		// The same helper decides the path the hub's built-in profile
		// reference count reads agent-info.json from (ptone/scion#5113).
		in.ProjectPath = config.BrokerProjectPath(globalDir, "", in.ProjectSlug)
		if s.config.Debug {
			s.agentLifecycleLog.Debug("Resolved hub-managed project path from slug",
				"agent_id", in.AgentID, "slug", in.ProjectSlug, "path", in.ProjectPath)
		}
	}

	// The broker's global directory belongs to the global project. A
	// dispatch that names another project with that path must fail before
	// the marker block below, which would otherwise rewrite the global
	// marker and create project-configs entries for that project.
	if in.ProjectPath != "" && !in.ProjectPathFromContainer {
		if msg := globalDirProjectConflict(in.ProjectPath, in.ProjectID, in.HubGlobalProject); msg != "" {
			span.SetStatus(codes.Error, msg)
			return nil, &startContextError{Status: http.StatusConflict, Message: msg}
		}
	}

	// A hub-managed workspace's .scion entry must be in the state the
	// broker recorded for it before anything is read through it (see
	// checkWorkspaceConfigRecord); recordHubProjectFiles records the state
	// it leaves.
	if in.ProjectPath != "" && !in.ProjectPathFromContainer {
		var checkErr error
		if err := s.withWorkspaceLock(ctx, func() { checkErr = checkWorkspaceConfigRecord(in.ProjectPath, in.ProjectID) }, in.ProjectPath); err != nil {
			return nil, fmt.Errorf("project workspace lock: %w", err)
		}
		if checkErr != nil {
			span.SetStatus(codes.Error, "hub-managed workspace configuration check failed")
			return nil, s.workspaceConfigStartContextError(checkErr, in.Name)
		}
	}

	// Shared-workspace dispatch verifies the project identity before loading
	// project settings, before the marker handling below and before the
	// recorded profile is computed (ptone/scion#1799): see
	// verifySharedProjectIdentity.
	if sharedWorkspace {
		// A marker naming an earlier ID of the same project (a re-link) is
		// carried over to the current ID first (ptone/scion#4440), moving this
		// flat instance's ownership record before beginOwnedRunInfo checks it
		// (ptone/scion#4764, ptone/scion#4765).
		lockErr, checkErr, err := s.relinkSharedProjectIdentityCheckedWithOwnership(ctx, in.ProjectPath, in.ProjectSlug, in.ProjectID, in.Name, in.PreviousProjectIDs, s.unrecordedRelinkAllowed(ctx, in.HTTPRequest), relinkOwnership{
			agentID:      candidateAgentID,
			slug:         ownedSlug,
			requireOwned: in.Operation != opCreate,
			enabled:      s.ownership != nil,
		})
		if lockErr != nil {
			return nil, fmt.Errorf("project workspace lock: %w", lockErr)
		}
		if checkErr != nil {
			if err != nil {
				s.agentLifecycleLog.Warn("project re-link: the re-link also failed; returning the workspace record conflict", "agent", in.Name, "relink_error", err.Error())
			}
			span.SetStatus(codes.Error, "hub-managed workspace configuration check failed")
			return nil, s.workspaceConfigStartContextError(checkErr, in.Name)
		}
		if err != nil {
			span.SetStatus(codes.Error, "shared-workspace project re-link failed")
			return nil, projectRelinkStartContextError(err)
		}
		if recordOwnedRun != nil {
			if sce := recordOwnedRun(); sce != nil {
				return nil, sce
			}
		}
		if err := verifySharedProjectIdentity(in.ProjectPath, in.ProjectID); err != nil {
			span.SetStatus(codes.Error, "shared-workspace project identity check failed")
			return nil, s.projectIdentityStartContextError(err, in.Name)
		}
	}

	// Ensure hub-managed projects have a .scion marker with project-id for
	// external split storage. When the hub dispatches to a broker without a
	// LocalPath (e.g. auto-provided embedded broker for a linked project), the
	// broker creates the workspace at ~/.scion.projects/<slug>/. Without a
	// project-id, agents are provisioned inside that workspace directory.
	// Writing the hub's project ID enables split storage so agent homes go to
	// ~/.scion.project-configs/<slug>__<uuid>/.scion/agents/ instead.
	//
	// The .scion path may be a marker file (hub-managed/workspace marker) or
	// a directory (git project). This block handles both forms.
	//
	// This block also handles the case where the createAgent handler already
	// resolved ProjectPath (for env-gather) before calling buildStartContext,
	// which would skip the resolution block above.
	//
	// A path recovered from the agent's container is already a .scion
	// directory; it is not a project root to initialize, so it skips this
	// block (see ProjectPathFromContainer).
	if !isCheck && in.ProjectPath != "" && !in.ProjectPathFromContainer && (in.ProjectSlug != "" || in.ProjectID != "") {
		// The project's identity files and directories are written under
		// the process-wide workspace lock on the project, so two Runtime
		// Broker instances never write them concurrently. It is released
		// before worktree provisioning takes it again.
		var recordErr error
		if err := s.withWorkspaceLock(ctx, func() { recordErr = s.recordHubProjectFilesChecked(ctx, in) }, in.ProjectPath); err != nil {
			return nil, fmt.Errorf("project workspace lock: %w", err)
		}
		if recordErr != nil {
			span.SetStatus(codes.Error, "hub-managed workspace configuration check failed")
			return nil, s.workspaceConfigStartContextError(recordErr, in.Name)
		}
	}

	// --- GCP identity mode: resolve and reject "block" on Kubernetes before
	// any pod or env is built. ---
	//
	// This runs after the project-directory/marker resolution above (needed
	// so settings and the saved profile below are read from the final,
	// post-update location — a fresh hub-managed project or a stale-marker
	// rewrite would otherwise resolve against the pre-update location) and
	// before any env or pod work, which starts immediately below. Its inputs
	// are in.Config.GCPIdentity, in.ResolvedEnv, in.Config.Env, and the
	// resolved runtime, read directly here rather than from the merged `env`
	// map, which does not exist yet.
	//
	// The runtime that matters is the one THIS dispatch actually uses, not
	// the broker's default: a broker can register more than one profile
	// (e.g. both a "docker" and a "kubernetes" profile), and a dispatch's
	// profile selects which one it runs on. mgr and dispatchRuntimeType are
	// resolved exactly once here, via resolveExistingAgentManager
	// (handlers.go; pinned to the found-on runtime on restart) — the same
	// function that ultimately selects the manager this function returns — and reused below instead of re-resolving, so within this one
	// buildStartContext call the GCP check and the manager it returns cannot
	// disagree, and settings are loaded only once per call. (start/restart
	// perform their own, later, second resolution after this function
	// returns — see the Manager resolution comment near the end of this
	// function for why that one can still differ from this one.)
	//
	// The profile fed into that resolution must match opts.Profile below
	// exactly (opts.Profile = in.Config.Profile, unconditionally) on create:
	// a create/re-provision does not fall back to the agent's saved profile
	// anywhere else in this function (ProvisionAgent, image resolution, the
	// saved profile written back by provision.go all key off opts.Profile),
	// so resolving the manager here from a different, saved-profile-derived
	// value would let a create run on one runtime while everything else
	// about it — including the GCP identity classification above — is
	// computed for another. Only start/restart use the existing agent's
	// profile instead (classificationProfile): their Config carries none,
	// and handlers.go's startAgent/restartAgent resolve the same profile
	// themselves, re-running this same check after their own, later
	// resolution.
	//
	// Start/restart classify the runtime with the provisioned profile
	// recorded in broker-side image provenance when the agent has it, else
	// with the Hub-sent profile (in.HubProfile); agent-info.json is never
	// read for it. This classification picks the default GCP metadata mode
	// when the hub sends none, the Kubernetes assign mapping, the hub
	// endpoint and extra hosts (ptone/scion#1799). An unusable provenance
	// file fails closed (409, re-provision), and so does an agent without
	// one when the Hub sent no profile (*profileRecordMissingError).
	gcpIdentityProfile := ""
	if in.Config != nil {
		gcpIdentityProfile = in.Config.Profile
	}
	profileMode := profileLenient
	// A flat instance does no profile-based runtime classification here: it
	// serves exactly one runtime target (resolveManagerForOptsStrict bypasses
	// profile resolution for it), so profileMode stays lenient. The start and
	// restart handlers' image-provenance integrity read
	// (runtimeSelectionOpts) still runs for it.
	if in.Operation == opCreate && !s.isFlat() {
		profileMode = profileCreate
	} else if gcpIdentityProfile == "" && in.Operation != opCreate && !s.isFlat() {
		profile, provisioned, err := classificationProfile(in)
		if err != nil {
			var pe *agent.ImageProvenanceError
			if errors.As(err, &pe) {
				var errText string
				if pe.Err != nil {
					errText = sanitizeFailureCause(pe.Err.Error())
				}
				s.agentLifecycleLog.Warn("image provenance unusable", "agent", in.Name, "path", pe.Path, "error", errText)
				return nil, &startContextError{
					Status:      http.StatusConflict,
					Message:     "the agent's image provenance record is unusable; re-provision the agent (scion reincarnate, or delete and re-create it)",
					OriginalErr: err,
				}
			}
			var de *agent.AgentStateDirError
			if errors.As(err, &de) {
				var errText string
				if de.Err != nil {
					errText = sanitizeFailureCause(de.Err.Error())
				}
				s.agentLifecycleLog.Warn("agent state directory unavailable", "agent", in.Name, "path", de.Path, "error", errText)
				return nil, &startContextError{
					Status:      http.StatusConflict,
					Message:     "the agent's broker-side state directory is unavailable; re-provision the agent (scion reincarnate, or delete and re-create it)",
					OriginalErr: err,
				}
			}
			var me *profileRecordMissingError
			if errors.As(err, &me) {
				s.agentLifecycleLog.Warn("agent profile unknown", "agent", in.Name, "error", err)
				return nil, &startContextError{Status: http.StatusConflict, Message: me.Error(), OriginalErr: err}
			}
			s.agentLifecycleLog.Warn("classification profile lookup failed", "agent", in.Name, "error", sanitizeFailureCause(err.Error()))
			return nil, &startContextError{
				Status:      http.StatusConflict,
				Message:     "unable to resolve the agent's settings profile; re-provision the agent (scion reincarnate, or delete and re-create it)",
				OriginalErr: err,
			}
		}
		gcpIdentityProfile = profile
		profileMode = existingAgentProfileResolution(gcpIdentityProfile, provisioned)
	}
	// A saved profile that no longer resolves fails here, with the same
	// 503 as start/restart's own later resolution, rather than classifying
	// the dispatch against the default runtime first (ptone/scion#2709).
	// Create/provision/reprovision (profileCreate, ptone/scion#3817) and
	// co-located stored-profile dispatches refuse unresolvable profiles
	// (errProfileUnresolved / errDefaultProfileUnresolved /
	// errProfileRuntimeUnresolved); a zero-profile create or a start without a
	// saved profile stays non-strict.
	res, err := s.resolveExistingAgentManager(api.StartOptions{
		Name:        in.Name,
		ProjectPath: in.ProjectPath,
		Profile:     gcpIdentityProfile,
	}, profileMode, in.PinnedRuntime)
	mgr, dispatchRuntimeType := res.Manager, res.RuntimeType
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	if in.Operation == opCreate {
		res = res.forCreate(in.Name)
	} else {
		res = res.forExistingAgent(in.Name)
	}
	check, refusal := s.dockerCheckStart(in, res)
	if refusal != nil {
		return nil, refusal
	}
	if isCloudRunRuntimeName(dispatchRuntimeType) && effectiveWorktreePerAgentDispatch(in.WorkspaceMode, in.ResolvedEnv, in.Config) {
		return nil, cloudRunWorktreePerAgentRefusalError(in.Name)
	}
	if isLocalContainerRuntimeName(dispatchRuntimeType) &&
		effectiveWorktreePerAgentDispatch(in.WorkspaceMode, in.ResolvedEnv, in.Config) &&
		s.isNFSProjectStorage(in.ProjectPath) {
		return nil, localContainerNFSWorktreePerAgentRefusalError(in.Name)
	}
	// Ephemeral persistence on the runtime this dispatch resolved (the
	// profile's, not only the broker default the capability describes),
	// refused before any agent file is provisioned.
	if sce := persistenceRuntimeRefusal(in.Name, in.Persistence, res.Runtime); sce != nil {
		return nil, sce
	}
	isKubernetes := isKubernetesRuntimeName(dispatchRuntimeType)

	// Default when no GCP identity config is provided at all: "block" on
	// every runtime except Kubernetes, so agents cannot access the underlying
	// compute identity via the GCE metadata server unless the hub explicitly
	// sets "passthrough" or "assign". An unconfigured Kubernetes dispatch
	// defaults to "passthrough" instead (ptone/scion#2328 phase 1; block on
	// Kubernetes must be chosen explicitly) — the Hub's own resolution ladder
	// leaves the mode unset (rather than writing an explicit "block") for
	// exactly this case, precisely so the runtime-appropriate default can be
	// applied here. Shared with the auth preflight's own GCP-credential
	// check (handlers.go's extractRequiredEnvKeys), via effectiveGCPMetadataMode,
	// so the two agree on whether GCP credentials will be available.
	gcpMetadataMode := effectiveGCPMetadataMode(isKubernetes, in.Config, in.ResolvedEnv)
	// "block" on the Kubernetes runtime (ptone/scion#4034) runs the pod as a
	// zero-privilege ServiceAccount: the operator's block ServiceAccount, or
	// the namespace's default one when none is configured, with the API
	// token not mounted and a node selector for Workload Identity nodes. It
	// applies to any "block" that actually resolved — an explicit
	// agent-level request, a project or hub default that arrives via
	// resolvedEnv, or an existing agent's own stored GCPIdentity. It is
	// never downgraded to passthrough. The block env below (the in-pod
	// metadata emulator in block mode) is kept as a second layer for
	// clients that honour it.
	blockIdentity, sce := s.resolveKubernetesBlockIdentity(in, isKubernetes, gcpMetadataMode, gcpIdentityProfile)
	if sce != nil {
		return nil, sce
	}

	// GCP identity mode "assign" on the Kubernetes runtime uses Workload
	// Identity instead of the sciontool metadata emulator: the pod runs as a
	// Kubernetes ServiceAccount (KSA) bound to the requested GSA via Workload
	// Identity (from kubernetes_service_account_mappings, annotation
	// discovery, or — when runtimes.<entry>.create_service_accounts and the
	// Hub's per-dispatch CreateKSA flag are both on — opt-in creation of the
	// conventional <gsa-account-id> KSA; see docs-site/.../ha/setup-gcp.md).
	// Resolved here, alongside the block rejection above and before any env
	// or pod work, for the same reason: it can reject the dispatch outright.
	// It rewrites gcpMetadataMode to "passthrough" so the env-emission switch
	// below sets SCION_METADATA_MODE with no new switch arm;
	// assignIdentity.SAEmail/ProjectID carry the SA email and
	// project ID forward to that switch, which sets them as informational
	// env, since the passthrough case does not set them on its own.
	assignIdentity, sce := s.resolveKubernetesAssignIdentity(ctx, in, mgr, isKubernetes, gcpMetadataMode, gcpIdentityProfile)
	if sce != nil {
		return nil, sce
	}
	resolvedKSAName := assignIdentity.KSAName
	if resolvedKSAName != "" {
		gcpMetadataMode = store.GCPMetadataModePassthrough
	}

	// Cloud Run Instances with the hub.cloudrun_native_identity experiment
	// on: the instance itself runs as the identity (gcp_identity_cloudrun.go),
	// or the dispatch is refused here, before any provisioning. "assign"
	// uses the instance's own metadata server instead of the sciontool
	// metadata emulator, so, as for Kubernetes Workload Identity above, the
	// mode is rewritten to "passthrough" and the account and project are
	// set as informational env in the passthrough arm below. "block" keeps
	// the emulator in block mode as a second layer: the mode is set to
	// "block", which also covers a hub-default or confined project-default
	// passthrough the resolver mapped to block. The emulator and its env
	// plumbing stay in place for every other dispatch.
	// requireLocalRuntime marks a passthrough granted by the hub's default
	// rung or a confined project-default grant. hubDefaultPassthrough is its
	// only reading (the create request's GCPIdentity, else the resolved env
	// overlaid by the config env); the Cloud Run resolver and the env
	// re-stamp below both use this value.
	requireLocalRuntime := hubDefaultPassthrough(in)
	crIdentity, sce := s.resolveCloudRunIdentity(ctx, in, dispatchRuntimeType, gcpMetadataMode, gcpIdentityProfile, requireLocalRuntime)
	if sce != nil {
		return nil, sce
	}
	if crIdentity.Identity != nil {
		switch crIdentity.Identity.Mode {
		case store.GCPMetadataModeAssign, store.GCPMetadataModePassthrough:
			gcpMetadataMode = store.GCPMetadataModePassthrough
		case store.GCPMetadataModeBlock:
			gcpMetadataMode = store.GCPMetadataModeBlock
		}
	}

	// --- Build merged environment ---
	env := make(map[string]string)

	// Inherit hub-side classifications (nil-safe: old hubs send nothing).
	// Broker-set keys are classified below. The three-state semantics of
	// the nil map are preserved: if in.EnvClassifications is nil (old hub),
	// envCls stays nil and the caller can distinguish "unavailable" from
	// "all classified" (#127, P3a).
	var envCls map[string]api.EnvKind
	if in.EnvClassifications != nil {
		envCls = make(map[string]api.EnvKind, len(in.EnvClassifications))
		for k, v := range in.EnvClassifications {
			envCls[k] = v
		}
	}

	// classifyBrokerEnv sets a classification for a broker-written key.
	// If the hub didn't send classifications (nil map), the broker must
	// also leave them nil — creating a non-nil map here would collapse
	// state 3 (unavailable) into state 2 (all classified), producing the
	// version-skew outage the three-state design prevents.
	classifyBrokerEnv := func(key string, kind api.EnvKind) {
		if envCls == nil {
			return
		}
		envCls[key] = kind
	}

	// 1. Resolved env from Hub
	for k, v := range in.ResolvedEnv {
		env[k] = v
	}
	// An agent without credentials: the hub leaves secret material out, and
	// this is the broker's own check. An entry the hub classified
	// secret-fetchable (a value from the secret store or a stored setting
	// marked secret) is not copied, except the git token. Without
	// classifications (an older hub, which never sends the intent on start
	// or restart) secret entries cannot be told apart, and the env is
	// copied as sent.
	if in.NoAuth {
		if envCls != nil {
			for k := range env {
				if envCls[k] == api.EnvKindSecretFetchable && k != noAuthGitTokenEnvKey {
					delete(env, k)
					delete(envCls, k)
				}
			}
		} else if len(env) > 0 {
			s.agentLifecycleLog.Info("no-credential start without env classifications; resolved env copied as sent", "agent_id", in.AgentID, "count", len(env))
		}
	}

	// 2. Config.Env (takes precedence). The native Cloud Run marker is never
	// taken from it: only the hub sets that key (cloudRunNativeMarked). When
	// GitHubTokenInstallationOnly is set, blocked GitHub token keys are also
	// ignored here so only the Hub-minted token in ResolvedEnv can supply
	// GITHUB_TOKEN.
	if in.Config != nil {
		for _, e := range in.Config.Env {
			parts := strings.SplitN(e, "=", 2)
			if len(parts) == 2 && parts[0] == cloudRunNativeMarkerEnv {
				continue
			}
			if len(parts) == 2 && in.GitHubTokenInstallationOnly && api.IsBlockedInstallationGitHubEnvKey(parts[0]) {
				continue
			}
			if len(parts) == 2 {
				env[parts[0]] = parts[1]
				classifyBrokerEnv(parts[0], api.EnvKindPlain)
			}
		}
	}

	// The git token remote is set only from the hub's GitClone (below), never
	// from the request's env, so an env entry cannot bind the git token to
	// another remote. Likewise the in-container clone URL and depth are set
	// only from GitClone (after refusedCloneURL for the URL), so an env entry
	// cannot start an unchecked clone or leak SCION_GIT_DEPTH into a non-clone
	// workspace. Broker capability and version env vars are broker-owned and
	// stripped here before broker injection so caller/template/Hub env cannot
	// spoof an older or newer broker to bypass fail-closed reconciliation.
	// Their classifications go too: a value set below is classified again
	// there, and one that is not set leaves no stale entry.
	for _, key := range []string{
		api.EnvGitTokenRemote,
		api.EnvBrokerCapabilities,
		api.EnvBrokerVersion,
		"SCION_GIT_CLONE_URL",
		"SCION_GIT_DEPTH",
	} {
		delete(env, key)
		delete(envCls, key)
	}
	// SCION_INIT_FIREWALL_* keys (e.g. ALLOW_DOMAINS, ALLOW_SSH) are
	// operator-owned and passed exclusively through the typed
	// StartOptions.InitFirewall field, never through agent env. Bare
	// SCION_INIT_FIREWALL (no trailing underscore) stays user-settable.
	for key := range env {
		if strings.HasPrefix(key, firewallpolicy.EnvPrefix) {
			delete(env, key)
			delete(envCls, key)
		}
	}

	// 3. Hub auth token. The agent's hub credential is only the token the
	// hub issued for this start (opts.HubIssuedToken below):
	//   - in.AgentToken, the dedicated field of a create request; or
	//   - on start and restart, the resolved env SCION_AUTH_TOKEN, but only
	//     when the hub classified it secret-bootstrap, which the hub does
	//     only for the token it issued (setStartEnvToken). The resolved env
	//     also carries the agent's config env (AppliedConfig.Env), so an
	//     unclassified value there is not hub-issued.
	// A SCION_AUTH_TOKEN from any other source (Config.Env, a config env
	// value in the resolved env) is dropped from env and never reaches the
	// agent. This process's own SCION_AUTH_TOKEN is never given to an agent,
	// co-located hub or not. A hub-dispatched start without a hub-issued
	// token fails in the agent manager with agent.ErrNoHubToken
	// (pkg/agent/run.go), relayed to the hub as the start's error message.
	hubIssuedToken := in.AgentToken
	if hubIssuedToken == "" && in.EnvClassifications["SCION_AUTH_TOKEN"] == api.EnvKindSecretBootstrap {
		hubIssuedToken = in.ResolvedEnv["SCION_AUTH_TOKEN"]
	}
	if hubIssuedToken == "" && !in.NoAuth && in.EnvClassifications == nil &&
		!api.HasCapability(in.HubCapabilities, api.HubCapEnvClassifications) &&
		in.ResolvedEnv["SCION_AUTH_TOKEN"] != "" {
		// Names no token value.
		s.agentLifecycleLog.Warn("Refusing start due to hub version skew: SCION_AUTH_TOKEN arrived without env classifications",
			"agent_id", in.AgentID, "hub_version", in.HubVersion)
		span.SetStatus(codes.Error, "hub version skew: missing env classifications for SCION_AUTH_TOKEN")
		return nil, &startContextError{
			Status:  http.StatusPreconditionFailed,
			Code:    ErrCodeHubVersionSkew,
			Message: hubVersionSkewAuthTokenMessage,
		}
	}
	var startWarnings []string
	if v, ok := env["SCION_AUTH_TOKEN"]; ok && v != hubIssuedToken {
		// Names no value.
		s.agentLifecycleLog.Warn("SCION_AUTH_TOKEN in the start env is not the hub-issued token; dropped", "agent_id", in.AgentID)
		startWarnings = append(startWarnings, ignoredNonHubAuthTokenWarning)
	}
	delete(env, "SCION_AUTH_TOKEN")
	if envCls != nil {
		delete(envCls, "SCION_AUTH_TOKEN")
	}
	if hubIssuedToken != "" && s.config.Debug {
		s.agentLifecycleLog.Debug("hub-issued agent token present", "agent_id", in.AgentID, "length", len(hubIssuedToken))
	}

	// 4. Hub endpoint
	// The hub endpoint (its container-bridge rewrite and the cloudrun-family
	// overrides) and the colocated extra hosts all depend on where this
	// agent runs, so they key off the runtime this dispatch resolved to
	// (dispatchRuntimeType, above), not the broker's default runtime: a
	// docker-default broker can dispatch an agent to a kubernetes profile,
	// and that pod must not receive a docker-bridge hub URL or docker
	// --add-host entries.
	runtimeName := dispatchRuntimeType

	// Resolve hub connection early — needed for colocated detection and
	// template hydration below. The connection-endpoint header applies to
	// any HTTP request tunneled through a remote control channel, not just
	// create, so it is resolved once here and fed into every HTTP operation.
	var hubConn *HubConnection
	var connectionHubEndpoint string
	if in.HTTPRequest != nil {
		hubConn = s.resolveHubConnection(in.HTTPRequest)
		connectionHubEndpoint = s.resolveHubEndpointFromRequest(in.HTTPRequest)
	}

	hubEndpoint, hubEndpointTrusted, err := resolveEffectiveHubEndpoint(ctx, hubEndpointInputs{
		Op:                             in.Operation,
		ReqHubEndpoint:                 in.HubEndpoint,
		ConnectionHubEndpoint:          connectionHubEndpoint,
		BrokerHubEndpoint:              s.config.HubEndpoint,
		ResolvedEnv:                    in.ResolvedEnv,
		ProjectPath:                    in.ProjectPath,
		ContainerHubEndpoint:           s.config.ContainerHubEndpoint,
		ContainerHubEndpointConfigured: s.config.ContainerHubEndpointConfigured,
		ColocatedPublicHubEndpoint:     s.config.ColocatedPublicHubEndpoint,
		ColocatedRuntimeHubEndpoints:   s.config.ColocatedRuntimeHubEndpoints,
		RuntimeName:                    runtimeName,
		HubListenPort:                  s.config.HubListenPort,
		FlatCloudRun:                   s.flatCloudRunTarget(),
	})
	if err != nil {
		return nil, &startContextError{
			Status:      http.StatusInternalServerError,
			Message:     "Failed to resolve the hub endpoint",
			OriginalErr: err,
		}
	}
	if hubEndpoint != "" {
		env["SCION_HUB_ENDPOINT"] = hubEndpoint
		classifyBrokerEnv("SCION_HUB_ENDPOINT", api.EnvKindPlain)
		env["SCION_HUB_URL"] = hubEndpoint // legacy compat
		classifyBrokerEnv("SCION_HUB_URL", api.EnvKindPlain)
		if s.config.Debug {
			s.agentLifecycleLog.Debug("SCION_HUB_ENDPOINT set", "agent_id", in.AgentID, "endpoint", hubEndpoint)
		}
	}
	// trustedHubEndpoint feeds api.StartOptions.TrustedHubEndpoint below —
	// the one hub value Substrate's egress allowlist may trust
	// (pkg/agent/run.go, pkg/runtime/substrate_egress.go). It is the SAME
	// value delivered into the agent's own SCION_HUB_ENDPOINT env above when
	// hubEndpointTrusted is true, and empty (fail closed) when it is false —
	// never a value read back out of env, which by this point may already
	// carry a creator-controlled ResolvedEnv/Config.Env value.
	var trustedHubEndpoint string
	if hubEndpointTrusted {
		trustedHubEndpoint = hubEndpoint
	}

	// Colocated bridge override: when the hub and broker are on the same
	// machine, Docker bridge containers cannot reach the hub's public domain
	// via hairpin NAT (e.g. on GCE). Map the domain to host-gateway so the
	// container routes through the Docker bridge.
	isColocated := hubConn != nil && hubConn.IsColocated
	extraHosts := colocatedExtraHosts(hubEndpoint, isColocated, runtimeName)

	// 5. Agent identity env
	if in.Slug != "" {
		env["SCION_AGENT_SLUG"] = in.Slug
		classifyBrokerEnv("SCION_AGENT_SLUG", api.EnvKindPlain)
	}
	if in.AgentID != "" {
		env["SCION_AGENT_ID"] = in.AgentID
		classifyBrokerEnv("SCION_AGENT_ID", api.EnvKindPlain)
	}
	// SCION_LAUNCH_ID is broker-owned: Manager.Start sets it from the run
	// ID it labels the container with, so a resolved-env value is never
	// passed through.
	delete(env, "SCION_LAUNCH_ID")
	delete(envCls, "SCION_LAUNCH_ID")
	if in.ProjectID != "" {
		env["SCION_PROJECT_ID"] = in.ProjectID
		classifyBrokerEnv("SCION_PROJECT_ID", api.EnvKindPlain)
	}
	if in.ProjectPath != "" {
		env["SCION_PROJECT_PATH"] = in.ProjectPath
		classifyBrokerEnv("SCION_PROJECT_PATH", api.EnvKindPlain)
	}

	// Emit canonical workspace sharing mode.
	// On the create path, in.WorkspaceMode carries the wire label and we
	// resolve it to the canonical value here. On start/restart paths,
	// in.WorkspaceMode is empty but the hub pre-resolves the canonical value
	// into resolvedEnv["SCION_WORKSPACE_MODE"] (see httpdispatcher.go); it was
	// already merged into env in step 1 above, so the var is already present.
	// Either way, we ensure a guaranteed non-empty value with a safe default.
	if in.WorkspaceMode != "" {
		env["SCION_WORKSPACE_MODE"] = string(store.ResolveWorkspaceSharingMode(in.WorkspaceMode))
		classifyBrokerEnv("SCION_WORKSPACE_MODE", api.EnvKindPlain)
	}
	if env["SCION_WORKSPACE_MODE"] == "" {
		// Empty or unrecognized — default to shared-plain for backward compatibility.
		env["SCION_WORKSPACE_MODE"] = string(store.SharingModeSharedPlain)
		classifyBrokerEnv("SCION_WORKSPACE_MODE", api.EnvKindPlain)
	}

	// 6. Broker identity
	if s.config.BrokerName != "" {
		env["SCION_BROKER_NAME"] = s.config.BrokerName
		classifyBrokerEnv("SCION_BROKER_NAME", api.EnvKindPlain)
	}
	if s.config.BrokerID != "" {
		env["SCION_BROKER_ID"] = s.config.BrokerID
		classifyBrokerEnv("SCION_BROKER_ID", api.EnvKindPlain)
	}
	if in.CreatorName != "" {
		env["SCION_CREATOR"] = in.CreatorName
		classifyBrokerEnv("SCION_CREATOR", api.EnvKindPlain)
	}

	// 7. Debug: the broker's own debug setting is not propagated into agent
	// environments (ptone/scion#4098). To debug an agent, set SCION_LOG_LEVEL
	// explicitly (scion start --agent-log-level, hub env at user or project
	// scope, or the agent's config env); it arrives through the request env
	// merged above.

	// 8. GCP identity metadata server configuration: write env vars for the
	// mode resolved and validated earlier in this function, after the
	// project-marker/directory resolution block and before any env or pod
	// work — see the comment there for why the Kubernetes/"block" check
	// runs where it does.
	//
	// gcpMetadataMode itself was already resolved earlier in this function
	// (effectiveGCPMetadataMode) and validated against the Kubernetes/"block"
	// check above. requireLocalRuntime (set above, from hubDefaultPassthrough)
	// follows the identical struct-or-env precedence — see
	// downgradeUnverifiedHubDefaultPassthrough's doc comment for what it means
	// and how it's used below and in recheckHubDefaultPassthrough.
	// Allow-list, not a deny-list. The previous form tested for the two modes
	// that need the redirect and let everything else fall through untouched,
	// which meant an unrecognised mode — a typo, a value from a newer hub, an
	// empty MetadataMode on a non-nil GCPIdentity — silently left
	// GCE_METADATA_HOST unset and the container talking to the real GCE
	// metadata server. That is the fail-open direction on the exact control
	// this block exists to enforce, so unknown modes now fail the start.
	switch gcpMetadataMode {
	case store.GCPMetadataModeAssign, store.GCPMetadataModeBlock:
		env["SCION_METADATA_MODE"] = gcpMetadataMode
		classifyBrokerEnv("SCION_METADATA_MODE", api.EnvKindPlain)
		env["SCION_METADATA_PORT"] = "18380"
		classifyBrokerEnv("SCION_METADATA_PORT", api.EnvKindPlain)
		if gcpMetadataMode == store.GCPMetadataModeAssign && in.Config != nil && in.Config.GCPIdentity != nil {
			env["SCION_METADATA_SA_EMAIL"] = in.Config.GCPIdentity.SAEmail
			classifyBrokerEnv("SCION_METADATA_SA_EMAIL", api.EnvKindPlain)
			env["SCION_METADATA_PROJECT_ID"] = in.Config.GCPIdentity.ProjectID
			classifyBrokerEnv("SCION_METADATA_PROJECT_ID", api.EnvKindPlain)
		}
		// The metadata emulator runs inside the sandbox (started by
		// sciontool init), so localhost is correct — the emulator and the
		// harness share the same network namespace.
		env["GCE_METADATA_HOST"] = "localhost:18380"
		classifyBrokerEnv("GCE_METADATA_HOST", api.EnvKindPlain)
		// gcloud CLI uses GCE_METADATA_ROOT (not GCE_METADATA_HOST) to locate
		// the metadata server during its initial configuration detection.
		// Both must point at the same address.
		env["GCE_METADATA_ROOT"] = "localhost:18380"
		classifyBrokerEnv("GCE_METADATA_ROOT", api.EnvKindPlain)
	case store.GCPMetadataModePassthrough:
		// Deliberately no redirect: passthrough means the agent is meant to
		// reach the real GCE metadata server. Listed explicitly so it is a
		// recognised mode rather than an unhandled one — the distinction is
		// the whole point of the default arm below.
		//
		// Still record the mode itself (without the redirect). It is the only
		// channel through which "a GCP SA is reachable via passthrough"
		// crosses into pkg/agent's Start(), which has no structured
		// GCPIdentity of its own — auth-type auto-detection (e.g. selecting
		// vertex-ai for antigravity) depends on this env var actually being
		// present on the create path, not just on start/restart where the
		// hub separately injects it via resolvedEnv. See ptone/scion#1873.
		env["SCION_METADATA_MODE"] = gcpMetadataMode
		classifyBrokerEnv("SCION_METADATA_MODE", api.EnvKindPlain)
		// resolvedKSAName is only non-empty when a Kubernetes "assign"
		// dispatch rewrote gcpMetadataMode to "passthrough" above (see that
		// block's comment). The hub's start/restart path already injects
		// SCION_METADATA_SA_EMAIL/PROJECT_ID into resolvedEnv unconditionally
		// for assign, and at least one harness (harnesses/grok-build)
		// consumes SCION_METADATA_PROJECT_ID directly for Vertex AI
		// autodetection and project fallback, independent of the metadata
		// emulator. Setting them here too, from the same values that block
		// already resolved, makes create produce the same env as
		// start/restart instead of differing by dispatch path. A genuine
		// (non-rewritten) passthrough dispatch never reaches this branch, so
		// it is unaffected.
		if resolvedKSAName != "" {
			env["SCION_METADATA_SA_EMAIL"] = assignIdentity.SAEmail
			classifyBrokerEnv("SCION_METADATA_SA_EMAIL", api.EnvKindPlain)
			env["SCION_METADATA_PROJECT_ID"] = assignIdentity.ProjectID
			classifyBrokerEnv("SCION_METADATA_PROJECT_ID", api.EnvKindPlain)
		}
		// The same informational env for a Cloud Run "assign" dispatch that
		// was rewritten to passthrough above.
		if crIdentity.SAEmail != "" {
			env["SCION_METADATA_SA_EMAIL"] = crIdentity.SAEmail
			classifyBrokerEnv("SCION_METADATA_SA_EMAIL", api.EnvKindPlain)
			env["SCION_METADATA_PROJECT_ID"] = crIdentity.ProjectID
			classifyBrokerEnv("SCION_METADATA_PROJECT_ID", api.EnvKindPlain)
		}
	default:
		return nil, &startContextError{
			Status: http.StatusBadRequest,
			Message: fmt.Sprintf("Invalid GCP metadata mode %q: must be one of %q, %q, %q",
				gcpMetadataMode,
				store.GCPMetadataModeAssign, store.GCPMetadataModeBlock, store.GCPMetadataModePassthrough),
		}
	}
	// Re-stamp into env (absent when false) for recheckHubDefaultPassthrough
	// to read back later on the start/restart paths — see its doc comment.
	if requireLocalRuntime {
		env["SCION_METADATA_REQUIRE_LOCAL_RUNTIME"] = "true"
		classifyBrokerEnv("SCION_METADATA_REQUIRE_LOCAL_RUNTIME", api.EnvKindPlain)
	}

	// The init firewall on a native Cloud Run "assign" dispatch, an
	// unsupported combination, checked on the merged env: the hub's
	// resolved env and the config env (steps 1 and 2) are both in it, and
	// the identity above is resolved. No later step writes
	// SCION_INIT_FIREWALL. The settings, harness-config and harness env
	// sources are refused by the Cloud Run runtime check
	// (checkCloudRunInitFirewall).
	if refusal := refuseCloudRunInitFirewall(in.Name, crIdentity.Identity, env); refusal != nil {
		return nil, refusal
	}

	// Debug log final env
	if s.config.Debug {
		s.agentLifecycleLog.Debug("Final environment count", "agent_id", in.AgentID, "count", len(env))
		for k, v := range env {
			s.agentLifecycleLog.Debug("  ENV", "agent_id", in.AgentID, "key", k, "value", redactEnvValueForLog(k, v))
		}
	}

	effectiveInitFirewall, fwErr := firewallpolicy.Union(in.InitFirewall, s.config.InitFirewall)
	if fwErr != nil {
		return nil, &startContextError{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "invalid initFirewall: " + fwErr.Error(),
		}
	}

	// --- Build StartOptions ---
	opts := api.StartOptions{
		DockerCheck:        check,
		Name:               in.Name,
		Persistence:        in.Persistence,
		BrokerMode:         true,
		HostedMode:         !s.config.WorkstationMode,
		ProjectPath:        in.ProjectPath,
		NoAuth:             in.NoAuth,
		TrustedHubEndpoint: trustedHubEndpoint,
		InitFirewall:       effectiveInitFirewall,
		HubIssuedToken:     hubIssuedToken,
		// FreshProvision is true only for a create dispatch: GetAgent wipes
		// and re-clones an existing populated workspace only in that case,
		// never on start or restart (GoogleCloudPlatform/scion#1931).
		FreshProvision:              in.Operation == opCreate,
		RunID:                       in.RunID,
		GitHubTokenInstallationOnly: in.GitHubTokenInstallationOnly,
		GitSSH:                      in.GitSSH,
	}
	if in.Operation == opCreate && len(in.HomeFiles) > 0 {
		opts.HomeFiles = api.CloneHomeFiles(in.HomeFiles)
	}

	if in.Attach {
		opts.Detached = boolPtr(false)
	} else {
		opts.Detached = boolPtr(true)
	}

	if in.Config != nil {
		opts.Template = in.Config.Template
		opts.TemplateContentHash = in.Config.TemplateHash
		opts.Image = in.Config.Image
		opts.HarnessConfig = in.Config.HarnessConfig
		opts.HarnessConfigContentHash = in.Config.HarnessConfigHash
		opts.HarnessAuth = in.Config.HarnessAuth
		opts.Task = in.Config.Task
		opts.Workspace = in.Config.Workspace
		opts.Profile = in.Config.Profile
		opts.Branch = in.Config.Branch
		opts.SharedWorkspace = in.Config.SharedWorkspace
		opts.ProjectPreStartHookScript = in.Config.ProjectPreStartHookScript
	}
	if opts.TemplateContentHash == "" && in.TemplateHash != "" {
		opts.TemplateContentHash = in.TemplateHash
	}
	// The Hub-supplied project ID locates a shared-workspace project's
	// broker-side external agents root; the project-id marker inside the
	// workspace does not affect it.
	opts.HubProjectID = in.ProjectID
	if in.SharedWorkspace {
		opts.SharedWorkspace = true
	}

	if in.InlineConfig != nil {
		if in.GitHubTokenInstallationOnly && len(in.InlineConfig.Env) > 0 {
			copied := *in.InlineConfig
			filtered := make(map[string]string, len(in.InlineConfig.Env))
			for k, v := range in.InlineConfig.Env {
				if api.IsBlockedInstallationGitHubEnvKey(k) {
					continue
				}
				filtered[k] = v
			}
			if len(filtered) == 0 {
				filtered = nil
			}
			copied.Env = filtered
			opts.InlineConfig = &copied
		} else {
			opts.InlineConfig = in.InlineConfig
		}
	}

	// ResolvedKubernetesServiceAccountName (not InlineConfig) is how the
	// mapped KSA reaches the pod: for an existing agent, GetAgent
	// (pkg/agent/provision.go) builds its config from the template chain
	// plus the persisted scion-agent.json and never consults InlineConfig,
	// so a value injected only into opts.InlineConfig would silently not
	// apply on start/restart of an agent that already has a persisted
	// config. This field is read directly in pkg/agent/run.go's Kubernetes
	// RunConfig builder, after GetAgent, so it applies on create and on
	// start/restart alike. It is never persisted (not part of ScionConfig),
	// so it is recomputed fresh on every dispatch, the same way
	// SCION_METADATA_MODE itself is — a later mapping change takes effect on
	// the next start without touching scion-agent.json.
	opts.ResolvedKubernetesServiceAccountName = resolvedKSAName
	// Recomputed on every dispatch and never persisted, like the field
	// above; see api.StartOptions.KubernetesBlockIdentity.
	opts.KubernetesBlockIdentity = blockIdentity.Identity
	// Recomputed on every dispatch and never persisted; see
	// api.StartOptions.CloudRunIdentity.
	opts.CloudRunIdentity = crIdentity.Identity

	if len(in.SharedDirs) > 0 {
		opts.SharedDirs = in.SharedDirs
	}
	if in.AppSnapshot != nil {
		if isKubernetesRuntimeName(dispatchRuntimeType) || isCloudRunRuntimeName(dispatchRuntimeType) {
			// Mode M2 (Hub-materialized shared-backend mount) or unsupported:
			// k8s and Cloud Run mount the Hub's shared-root snapshot tree directly
			// (or refuse with app_mount_unsupported) rather than hydrating into
			// broker-local appcache.
			opts.AppSnapshot = in.AppSnapshot
		} else {
			leaseOwner := in.AgentID
			if leaseOwner == "" {
				leaseOwner = in.Slug
			}
			if leaseOwner == "" {
				leaseOwner = in.Name
			}
			snapHostDir, err := s.hydrateAppSnapshot(ctx, in.AppSnapshot, leaseOwner, hubConn)
			if err != nil {
				if errors.Is(err, appcache.ErrCacheFull) {
					return nil, &startContextError{
						Status:  http.StatusInsufficientStorage,
						Code:    api.LaunchCodeAppCacheFull,
						Message: launchFailureText[api.LaunchCodeAppCacheFull],
						OriginalErr: &runtime.LaunchFailure{
							Code: api.LaunchCodeAppCacheFull,
							Step: api.LaunchStepLaunching,
							Err:  err,
						},
					}
				}
				return nil, &startContextError{
					Status:      http.StatusInternalServerError,
					Code:        ErrCodeRuntimeError,
					Message:     "Failed to hydrate application snapshot",
					OriginalErr: err,
				}
			}
			opts.AppSnapshot = in.AppSnapshot
			opts.AppSnapshotHostDir = snapHostDir
			appLeaseOwner = leaseOwner
		}
	}

	if len(extraHosts) > 0 {
		opts.ExtraHosts = extraHosts
	}

	// Save template slug before hydration may replace opts.Template
	templateSlug := ""
	if in.Config != nil {
		templateSlug = in.Config.Template
	}

	// --- Template hydration ---
	if check != nil {
		// "default" is an inert client placeholder. Do not load a template
		// from the project, the Hub or a remote source.
		opts.Template, templateSlug = "", ""
	} else if in.Prehydrated.TemplateDone {
		if in.Prehydrated.TemplatePath != "" {
			opts.Template = in.Prehydrated.TemplatePath
		}
	} else if hubConn != nil && in.Config != nil {
		templatePath, err := s.hydrateTemplate(hubclient.WithTemplateAgentID(ctx, in.AgentID), in.Config, hubConn)
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			return nil, &startContextError{
				Status:      http.StatusInternalServerError,
				Message:     "Failed to hydrate template",
				IsHubError:  true,
				OriginalErr: err,
			}
		}
		if templatePath != "" {
			opts.Template = templatePath
			if s.config.Debug {
				s.agentLifecycleLog.Debug("Using hydrated template", "agent_id", in.AgentID, "path", templatePath)
			}
		}
	}

	// --- Harness-config hydration ---
	// Resolve a Hub-managed harness-config to a local directory so provisioning
	// can use it even on a broker that lacks the config on its local filesystem.
	if in.Prehydrated.HarnessConfigDone {
		if in.Prehydrated.HarnessConfigPath != "" {
			opts.HarnessConfigPath = in.Prehydrated.HarnessConfigPath
			if in.Config != nil {
				opts.HarnessConfigID = in.Config.HarnessConfigID
			}
		}
	} else if hubConn != nil && in.Config != nil {
		hcPath, err := s.hydrateHarnessConfig(hubclient.WithHarnessConfigAgentID(ctx, in.AgentID), in.Config, hubConn)
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			return nil, &startContextError{
				Status:      http.StatusInternalServerError,
				Message:     "Failed to hydrate harness-config",
				IsHubError:  true,
				OriginalErr: err,
			}
		}
		if hcPath != "" {
			opts.HarnessConfigPath = hcPath
			opts.HarnessConfigID = in.Config.HarnessConfigID
			if s.config.Debug {
				s.agentLifecycleLog.Debug("Using hydrated harness-config", "agent_id", in.AgentID, "path", hcPath)
			}
		}
	}
	// Drift visibility: WARN when a broker-local copy of the same name
	// differs from the hub copy this launch uses (ptone/scion#611).
	if check != nil {
		if !s.dispatchFromColocatedHub(ctx, in.HTTPRequest, hubConn) || opts.HarnessConfigPath == "" || opts.HarnessConfigContentHash != check.HarnessConfigHash {
			return nil, &startContextError{Status: http.StatusBadRequest, Message: "Docker check requires a colocated, pinned harness-config"}
		}
		if refusal := verifyDockerCheckHarness(opts.HarnessConfigPath, check.HarnessConfigHash); refusal != nil {
			return nil, refusal
		}
	} else if opts.HarnessConfigPath != "" && in.Config != nil {
		s.warnHarnessConfigDrift(in.AgentID, in.Config.HarnessConfig, opts.HarnessConfigPath, in.ProjectPath, in.Config.HarnessConfigHash)
	}

	// --- Harness-config policy at create admission ---
	// Same template and harness-config resolution as Provision, side-effect
	// free. Only a policy refusal is acted on here; any other resolution
	// error is left to Provision/Start, which report it as before.
	if in.PolicyPreflight && check == nil {
		if err := agent.PreflightResolve(ctx, opts); err != nil {
			if _, refused := harnessPolicyRefusalFrom(err); refused {
				span.SetStatus(codes.Error, err.Error())
				return nil, err
			}
		}
	}

	if templateSlug == "" && !transfer.IsContentHash(in.TemplateName) {
		templateSlug = in.TemplateName
	}
	if templateSlug != "" {
		opts.TemplateName = templateSlug
	}

	// --- Template identity on start and restart ---
	if in.Operation != opCreate && opts.Template == "" {
		if err := s.applyStartTemplateIdentity(ctx, in, &opts, hubConn, templateSlug); err != nil {
			span.SetStatus(codes.Error, err.Error())
			return nil, err
		}
	}

	// --- Template env source on start and restart (ptone/scion#4524) ---
	if in.Operation != opCreate && opts.Template == "" {
		s.applyStartTemplateEnvSource(ctx, in, &opts, hubConn, templateSlug)
	}

	// --- Shared workspace mode (git-workspace hybrid) ---
	// The agent learns its workspace mode from SCION_WORKSPACE_MODE and
	// SCION_WORKSPACE_GIT; the legacy SCION_SHARED_WORKSPACE var is no longer
	// emitted (ptone/scion#575).
	if in.Config != nil && in.Config.SharedWorkspace {
		if s.config.Debug {
			s.agentLifecycleLog.Debug("Shared workspace mode enabled", "agent_id", in.AgentID)
		}
		// The shared workspace's clone settings only reach the runtime as
		// the Kubernetes init container's clone settings (GitCloneForInit).
		// They never set GitClone, so the workspace is still mounted, not
		// cloned per agent. Ignored when GitClone is set: that request asks
		// for a per-agent clone instead.
		if gc := in.Config.SharedWorkspaceClone; gc != nil && gc.URL != "" && in.Config.GitClone == nil {
			// A clone URL that provisioning refuses fails the dispatch, as on
			// every other path that clones the project's URL.
			if sce := refusedCloneURL(in.AgentID, "shared-workspace", gc.URL); sce != nil {
				span.SetStatus(codes.Error, sce.Message)
				return nil, sce
			}
			gcCopy := *gc
			opts.SharedWorkspaceClone = &gcCopy
			// The project's recorded remote, as the hub sent it: the agent's
			// git credential helper is scoped to its host (sciontool init,
			// configureSharedWorkspaceGit), never to the clone URL's.
			if gc.TokenRemote != "" {
				env[api.EnvGitTokenRemote] = gc.TokenRemote
				classifyBrokerEnv(api.EnvGitTokenRemote, api.EnvKindPlain)
			}
		}
	}

	// --- Project clone URL check ---
	// A clone URL that provisioning refuses fails the dispatch before any
	// route that uses it: the linked-checkout decision, the broker's
	// host-side worktree-per-agent clone and the in-container clone all
	// come after this. There is no fallback to another workspace mode.
	if in.Config != nil && in.Config.GitClone != nil {
		mode := "clone-per-agent"
		if in.WorkspaceMode == store.WorkspaceModeWorktreePerAgent {
			mode = "worktree-per-agent"
		}
		if sce := refusedCloneURL(in.AgentID, mode, in.Config.GitClone.URL); sce != nil {
			span.SetStatus(codes.Error, sce.Message)
			return nil, sce
		}
	}

	// --- Worktree-per-agent mode, linked checkout on the workstation ---
	// A worktree-per-agent dispatch for a linked project, sent by the
	// co-located hub to a non-Kubernetes runtime, gets a worktree of the
	// project's own checkout from ProvisionAgent's local worktree engine
	// (<repo>/.scion/agents/<slug>/workspace): no clone, no base clone, and
	// the user's local commits and branches are visible. GitClone and
	// Workspace stay empty so ProvisionAgent takes that path. If the
	// checkout fails verification the dispatch is refused rather than falling
	// back to a clone; see resolveLinkedCheckout. Start and restart re-send
	// the same workspace inputs and are routed the same way, so
	// ProvisionAgent reuses the agent's worktree by branch; an agent whose
	// workspace is a broker-managed worktree (its own or joined) or a clone
	// keeps it (existingNonLocalWorkspace). Only workstation-mode servers
	// route.
	linkedCheckout := false
	if in.Config != nil && in.Config.GitClone != nil && in.WorkspaceMode == store.WorkspaceModeWorktreePerAgent {
		decision := resolveLinkedCheckout(linkedCheckoutInput{
			WorkspaceMode:                in.WorkspaceMode,
			GitClone:                     in.Config.GitClone,
			ProjectPath:                  in.ProjectPath,
			ProjectPathFromContainer:     in.ProjectPathFromContainer,
			HubGlobalProject:             in.HubGlobalProject,
			Colocated:                    s.dispatchFromColocatedHub(ctx, in.HTTPRequest, hubConn),
			RuntimeName:                  dispatchRuntimeType,
			HasExistingNonLocalWorkspace: in.Operation != opCreate && existingNonLocalWorkspace(in),
			WorkstationMode:              s.config.WorkstationMode,
		})
		switch {
		case decision.Refusal != "":
			span.SetStatus(codes.Error, decision.Refusal)
			return nil, &startContextError{
				Status:  http.StatusConflict,
				Message: decision.Refusal,
				Code:    ErrCodeLocalWorktreeRefused,
				Details: map[string]interface{}{api.BrokerErrDetailReason: decision.Refusal},
			}
		case decision.Route:
			linkedCheckout = true
			opts.Workspace = ""
			// Capture the recorded origin (the hub project's repository) from the
			// requested clone config, so worktree creation can pin the git-lfs
			// endpoint from it rather than the live, agent-writable
			// remote.origin.url. opts.GitClone is not populated until later in this
			// function, so read the source (in.Config.GitClone) here.
			if in.Config != nil && in.Config.GitClone != nil {
				opts.RecordedOriginURL = in.Config.GitClone.URL
			}
			opts.GitClone = nil
			s.agentLifecycleLog.Info("Worktree-per-agent: using a local worktree of the linked checkout",
				"agent_id", in.AgentID, "repo_root", decision.RepoRoot)
		default:
			if s.config.Debug {
				s.agentLifecycleLog.Debug("Worktree-per-agent: linked checkout not used",
					"agent_id", in.AgentID, "reason", decision.Reason)
			}
		}
	}

	// --- Worktree-per-agent mode ---
	// When the hub sets WorkspaceMode to worktree-per-agent and the project
	// is git-backed, provision a shared base clone + per-agent worktree on
	// the host BEFORE the container starts, then dual-mount it. This avoids
	// the full in-container clone. Falls through to clone-per-agent on error
	// or if git is too old (< 2.48) — but only when this call has not yet
	// created the agent's own worktree, and never when provisioning refuses
	// the clone URL; see tryProvisionWorktree. (A refused URL is normally
	// refused before this, by the project clone URL check above.)
	worktreeProvisioned := false
	var provisionedWorktreeRoot string
	if !linkedCheckout && in.Config != nil && in.Config.GitClone != nil && in.WorkspaceMode == store.WorkspaceModeWorktreePerAgent {
		var err error
		in.OwnedAbandon.markWriting()
		worktreeProvisioned, provisionedWorktreeRoot, err = s.tryProvisionWorktree(ctx, in, &opts, env, dispatchRuntimeType)
		if err != nil {
			sanitizedErr := sanitizeCloneErrorText(err.Error(), in.Config.GitClone.URL)
			span.SetStatus(codes.Error, sanitizedErr)
			return nil, &startContextError{
				Status:      http.StatusInternalServerError,
				Message:     sanitizedErr,
				OriginalErr: errors.New(sanitizedErr),
			}
		}
	}

	// --- Shared-plain provisioning backstop (shared storage) ---
	// A git project's shared workspace on the broker's shared Layout is
	// provisioned by the broker before a local container starts (reuse when
	// already provisioned, clone otherwise), and the in-container clone is
	// then not requested (provisionSharedPlainWorkspace).
	sharedPlainProvisioned := false
	if !worktreeProvisioned && !linkedCheckout && in.Config != nil && in.Config.GitClone != nil &&
		(in.Config.SharedWorkspace || in.WorkspaceMode == store.WorkspaceModeShared) && localContainerRuntime(dispatchRuntimeType) {
		provisioned, err := s.provisionSharedPlainWorkspace(ctx, in, env)
		if err != nil {
			s.agentLifecycleLog.Error("Shared workspace provisioning failed", "agent_id", in.AgentID, "project_id", in.ProjectID,
				"error", sanitizeCloneErrorText(err.Error(), in.Config.GitClone.URL))
			span.SetStatus(codes.Error, "shared workspace provisioning failed")
			return nil, &startContextError{Status: http.StatusInternalServerError, Message: "the project's shared workspace could not be provisioned"}
		}
		sharedPlainProvisioned = provisioned
	}

	// --- Git clone mode ---
	if !worktreeProvisioned && !linkedCheckout && !sharedPlainProvisioned && in.Config != nil && in.Config.GitClone != nil {
		gc := in.Config.GitClone
		// The clone URL passed the project clone URL check above, before the
		// worktree and linked-checkout routes.
		env["SCION_GIT_CLONE_URL"] = gc.URL
		// Clone URL may embed credentials — the original #127 bug.
		classifyBrokerEnv("SCION_GIT_CLONE_URL", api.EnvKindSecretInjected)
		if gc.Branch != "" {
			env["SCION_GIT_BRANCH"] = gc.Branch
			classifyBrokerEnv("SCION_GIT_BRANCH", api.EnvKindPlain)
		}
		depth := 1
		if gc.Depth != nil {
			depth = *gc.Depth
		}
		env["SCION_GIT_DEPTH"] = strconv.Itoa(depth)
		classifyBrokerEnv("SCION_GIT_DEPTH", api.EnvKindPlain)
		// The project's recorded remote, as the hub sent it: sciontool init
		// offers the git token to the clone only when the clone URL names it.
		// Relayed unchanged; without it the clone gets no token.
		if gc.TokenRemote != "" {
			env[api.EnvGitTokenRemote] = gc.TokenRemote
			classifyBrokerEnv(api.EnvGitTokenRemote, api.EnvKindPlain)
		}
		if in.Config.Branch != "" {
			env["SCION_AGENT_BRANCH"] = in.Config.Branch
			classifyBrokerEnv("SCION_AGENT_BRANCH", api.EnvKindPlain)
		}
		// A worktree-per-agent dispatch to a local container runtime that
		// fell back here gets a clone-per-agent workspace (an in-container
		// clone, possibly shallow), so it is labelled as one: guidance keyed
		// on the mode would otherwise promise worktree semantics and full
		// history (ptone/scion#7906). Kubernetes keeps the label here:
		// pkg/agent Start selects an NFS worktree from it
		// (nfsWorktreeSelection) and relabels the start clone-per-agent
		// when there is none (k8sWorktreeCloneFallback). Cloud Run keeps
		// it too (ptone/scion#7865). substrate and cloudrun-sandbox always
		// get this clone (hostWorkspaceUnmountedRuntimeName), so they are
		// labelled like a local container runtime (ptone/scion#7913).
		if in.WorkspaceMode == store.WorkspaceModeWorktreePerAgent &&
			(localContainerRuntime(dispatchRuntimeType) || hostWorkspaceUnmountedRuntimeName(dispatchRuntimeType)) {
			env["SCION_WORKSPACE_MODE"] = string(store.SharingModeClonePerAgent)
			classifyBrokerEnv("SCION_WORKSPACE_MODE", api.EnvKindPlain)
		}
		opts.Workspace = ""
		// Keep opts.ProjectPath so that ProvisionAgent can resolve the correct
		// agent directory (e.g. ~/.scion.projects/<slug>/) instead of falling
		// back to the global project. The git-clone check in ProvisionAgent
		// runs before the worktree logic, so no worktree will be created.
		opts.GitClone = gc
		if s.config.Debug {
			s.agentLifecycleLog.Debug("Git clone mode enabled", "agent_id", in.AgentID,
				"cloneURL", redactCloneURL(gc.URL), "branch", gc.Branch, "depth", gc.Depth)
		}
	}

	// --- Broker-owned capability & version env vars (Hop B: Broker -> Image) ---
	// Caller-supplied values were stripped at the security choke point above.
	// Advertise git-token-remote only when the Hub itself was capable (or sent
	// a non-empty TokenRemote) or on local non-Hub starts, so an older Hub
	// omitting both HubCapGitTokenRemote and TokenRemote does not cause
	// sciontool to strip existing working git credentials.
	isLocalNonHub := hubEndpoint == "" && hubConn == nil
	hubSentTokenRemote := env[api.EnvGitTokenRemote] != "" ||
		(in.Config != nil && in.Config.GitClone != nil && in.Config.GitClone.TokenRemote != "") ||
		(in.Config != nil && in.Config.SharedWorkspaceClone != nil && in.Config.SharedWorkspaceClone.TokenRemote != "")
	brokerCaps := make([]string, 0, 2)
	if isLocalNonHub || api.HasCapability(in.HubCapabilities, api.HubCapGitTokenRemote) || hubSentTokenRemote {
		brokerCaps = append(brokerCaps, api.BrokerImageCapGitTokenRemote)
	}
	brokerCaps = append(brokerCaps, api.BrokerImageCapNetnsSetup)
	env[api.EnvBrokerCapabilities] = strings.Join(brokerCaps, ",")
	classifyBrokerEnv(api.EnvBrokerCapabilities, api.EnvKindPlain)
	if v := version.Short(); v != "" {
		env[api.EnvBrokerVersion] = v
		classifyBrokerEnv(api.EnvBrokerVersion, api.EnvKindPlain)
	}

	// --- Empty-per-agent mode (design #2703) ---
	// The hub sends the canonical "empty-per-agent" on create and start (or
	// pre-resolves it into resolvedEnv, already merged into env above). The
	// agent gets a private, initially empty, non-git directory at
	// <projectDir>/agents/<slug>/workspace; any other workspace source in the
	// same request is contradictory and refused rather than guessed at.
	emptyPerAgent := store.SharingModeEmptyPerAgent == store.WorkspaceSharingMode(env["SCION_WORKSPACE_MODE"])
	if emptyPerAgent {
		if msg := emptyPerAgentConflict(in); msg != "" {
			span.SetStatus(codes.Error, msg)
			return nil, &startContextError{Status: http.StatusBadRequest, Message: msg}
		}
		opts.EmptyPerAgentWorkspace = true
	} else if msg := ambiguousNonGitWorkspace(in, worktreeProvisioned); msg != "" {
		span.SetStatus(codes.Error, msg)
		return nil, &startContextError{Status: http.StatusBadRequest, Message: msg}
	}

	// --- SCION_WORKSPACE_GIT ---
	// Emit when the workspace is (or will be) a git repository. Mode alone is
	// insufficient because shared-plain may or may not be git-backed.
	//
	// Priority:
	//  1. worktreeProvisioned or linkedCheckout: host-side worktree was (or
	//     will be) set up — always git.
	//  2. opts.GitClone != nil: in-container clone configured — always git.
	//  3. opts.Workspace on disk: shared-plain git workspace (check .git).
	//  4. in.ResolvedEnv fallback: hub-injected on start/restart paths before
	//     the on-disk workspace exists (e.g. clone-per-agent pre-clone).
	isGitWorkspace := worktreeProvisioned || linkedCheckout || opts.GitClone != nil
	if !isGitWorkspace && opts.Workspace != "" {
		isGitWorkspace = util.IsGitRepoDir(opts.Workspace)
	}
	if !isGitWorkspace {
		// Parsed like sciontool init does (util.ParseBool), so both agree.
		isGitWorkspace, _ = util.ParseBool(in.ResolvedEnv["SCION_WORKSPACE_GIT"])
	}
	if emptyPerAgent {
		// Never git, whatever a stale resolvedEnv claims.
		isGitWorkspace = false
	}
	// The broker owns this key: a value from the hub's resolved env (project
	// env included), the request's env or anywhere else is replaced by the
	// value computed here. The Kubernetes runtime's shared-repository guard
	// trusts it, and pkg/agent keeps it as computed here (Manager.Start).
	delete(env, "SCION_WORKSPACE_GIT")
	delete(envCls, "SCION_WORKSPACE_GIT")
	switch {
	case isGitWorkspace:
		env["SCION_WORKSPACE_GIT"] = "true"
		classifyBrokerEnv("SCION_WORKSPACE_GIT", api.EnvKindPlain)
	case !emptyPerAgent && s.sharedWorkspaceKnownNotGit(ctx, in, &opts, worktreeProvisioned, linkedCheckout):
		// Explicit only when the broker positively knows the shared
		// workspace is not a git repository (sharedWorkspaceKnownNotGit).
		env["SCION_WORKSPACE_GIT"] = "false"
		classifyBrokerEnv("SCION_WORKSPACE_GIT", api.EnvKindPlain)
	}
	// Otherwise absent: git-ness is not known, and readers treat absent as
	// "not git" except the Kubernetes guard, which then refuses (fail
	// closed). An empty-per-agent workspace is never git and stays absent.

	// --- Env + telemetry + secrets ---
	opts.Env = env

	opts.TelemetryOverride = resolveTelemetryOverride(in.telemetryPolicy(), env)

	if in.NoAuth {
		opts.ResolvedSecrets = nil
	} else if len(in.ResolvedSecrets) > 0 {
		// Defense in depth for rows that predate the hub's create/patch
		// reserved-target check and dispatch-time drop, or that reached this
		// call through some other path: never attach an environment-type
		// secret whose target is reserved for scion's own control-plane env
		// vars to the runtime config.
		opts.ResolvedSecrets = make([]api.ResolvedSecret, 0, len(in.ResolvedSecrets))
		for _, rs := range in.ResolvedSecrets {
			if (rs.Type == "environment" || rs.Type == "") && secret.IsReservedEnvTarget(rs.Target) {
				if s.config.Debug {
					s.envSecretLog.Debug("Dropping reserved-target resolved secret", "name", rs.Name, "target", rs.Target)
				}
				continue
			}
			opts.ResolvedSecrets = append(opts.ResolvedSecrets, rs)
		}
		if s.config.Debug {
			s.envSecretLog.Debug("Received resolved secrets", "count", len(in.ResolvedSecrets))
		}
	}

	// In co-located workstation hub mode, auto-inject the host ADC file as a
	// gcloud-adc file secret so agents can authenticate with GCP without requiring
	// the user to manually upload the credential file.
	// Only inject if the user has explicitly opted in via settings.
	// Never in hosted mode (like host credential files, whatever the setting
	// says), and never for an agent without credentials.
	if check == nil && s.config.WorkstationMode && isColocated && !in.NoAuth {
		if adcGlobalDir, gErr := config.GetGlobalDir(); gErr == nil {
			if vs, loadErr := config.LoadSingleFileVersioned(adcGlobalDir); loadErr == nil &&
				vs != nil && vs.AutoInjectGcloudADC {
				home, _ := os.UserHomeDir()
				adcPath := filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
				if data, err := os.ReadFile(adcPath); err == nil {
					alreadyHave := false
					for _, s := range opts.ResolvedSecrets {
						if s.Name == "gcloud-adc" {
							alreadyHave = true
							break
						}
					}
					if !alreadyHave {
						opts.ResolvedSecrets = append(opts.ResolvedSecrets, api.ResolvedSecret{
							Name:   "gcloud-adc",
							Type:   "file",
							Target: "/home/scion/.config/gcloud/application_default_credentials.json",
							Value:  string(data),
							Source: "runtime_broker",
						})
					}
				}
			}
		}
	}

	// Host credential files (workstation parity with local mode): decided
	// here, per start, and gathered by the agent manager once the harness
	// auth metadata is known (pkg/agent/run.go). Never persisted.
	if check == nil {
		opts.HostCredentialFiles = s.colocatedHostCredentials(ctx, in.HTTPRequest, hubConn)
	} else {
		opts.Env, opts.ResolvedSecrets, opts.HubIssuedToken = nil, nil, ""
	}

	// --- Manager resolution ---
	// mgr and dispatchRuntimeType were already resolved once, above, for the
	// GCP identity check — reused here rather than calling
	// resolveManagerForOpts a second time. sc.Manager, returned below, is
	// only read by the create path (createAgent, handlers.go): start and
	// restart discard it and perform their own, later resolution instead
	// (opts.Profile is "" here on those two paths — their Config is nil —
	// while the GCP check above used the dispatch's profile, Config.Profile
	// on create or the agent's saved profile otherwise, so this resolution
	// and theirs can legitimately see different profiles; see the
	// downgradeUnverifiedHubDefaultPassthrough comment just below).

	// See downgradeUnverifiedHubDefaultPassthrough's doc comment: on the
	// create path this is the only, authoritative resolution; start/restart
	// re-run this same check after their own, later resolution.
	downgradeUnverifiedHubDefaultPassthrough(env, envCls, gcpMetadataMode, requireLocalRuntime, dispatchRuntimeType)

	var owned *ownedStart
	if s.ownership != nil {
		// Mirror every runtime object the start creates into the record;
		// a mirroring failure stops further creates (Checkpoint) and is
		// checked again when Start returns (completeOwnedStart).
		owned = s.installOwnedStart(&opts, ownedProjectID, ownedAgentID)
		if owned != nil {
			if in.OwnedAbandon != nil && in.OwnedAbandon.armed {
				// An async launch takes the create's hold over with the mirror.
				owned.hold = in.OwnedAbandon.hold
			} else if in.Operation != opCreate {
				owned.hold = runHold
			}
			ownedSuccess = true
		}
	}
	sc := &startContext{
		Opts:                        opts,
		TemplateSlug:                templateSlug,
		Manager:                     mgr,
		Resolution:                  res,
		ownedStart:                  owned,
		RuntimeType:                 dispatchRuntimeType,
		EnvClassifications:          envCls,
		ProvisionedWorktreeRepoRoot: provisionedWorktreeRoot,
		Warnings:                    startWarnings,
	}
	if resolvedKSAName != "" {
		sel := assignIdentity.Selection
		sc.AssignSelection = &sel
	}
	if blockIdentity.Identity != nil {
		sel := blockIdentity.Selection
		sc.BlockSelection = &sel
	}
	if crIdentity.Identity != nil {
		sel := crIdentity.Selection
		sc.CloudRunSelection = &sel
	}
	return sc, nil
}

// hubDefaultPassthroughRuntimeTypes mirrors pkg/hub's map of the same name
// (default_gcp_identity.go): the runtime types the hub-default passthrough
// rung may apply to. Kept as the broker's own independent copy rather than a
// shared import — the hub and broker are separate deployables, and this is
// the broker's own second-line check on a value the hub already decided,
// not a re-import of that decision.
var hubDefaultPassthroughRuntimeTypes = map[string]bool{
	"docker": true,
	"podman": true,
}

// downgradeUnverifiedHubDefaultPassthrough re-checks a hub-default-granted
// GCP identity passthrough once the broker knows the runtime this agent will
// actually run under (resolvedRuntimeType, from resolveManagerForOpts), and
// rewrites env to the same "block" bundle buildStartContext's own block/
// assign case sets, if that runtime is not a local container runtime and not
// Kubernetes. A Kubernetes resolution is left exactly as granted
// (passthrough) instead, which is already the correct outcome by
// construction — it is the same value the runtime-aware default
// (effectiveGCPMetadataMode) would have produced had the hub left this
// agent's identity unset instead of granting an unverified passthrough.
// Rewriting it to "block" here would contradict that default, and would
// produce a block env without the Kubernetes block pod settings
// (resolveKubernetesBlockIdentity), which only buildStartContext's own
// resolution applies.
//
// The hub's hub-default rung resolves an agent's runtime from the broker's
// own registration-time data (RuntimeBroker.Profiles/DefaultProfile), which
// can disagree with what this broker resolves for the same dispatch against
// its own, current project-effective settings (in-repo overrides, a DB
// settings overlay, or just registration drift). requireLocalRuntime is the
// signal that a passthrough grant came from that rung (or the hub's
// project-default rung, which is confined the same way) —
// store.GCPIdentityConfig.RequireLocalRuntime on the create path, or the
// SCION_METADATA_REQUIRE_LOCAL_RUNTIME env var buildStartContext re-stamps
// for the start/restart paths, which never receive that struct at all (see
// its call sites for why each path needs its own call to this function).
// Explicit passthrough is never flagged, so this is a no-op for it by
// construction — this is strictly a second line of
// defense behind the hub-side gate (hubDefaultRuntimeAllowed,
// pkg/hub/default_gcp_identity.go), not a replacement for it.
//
// Called three times: once in buildStartContext, which is the only,
// authoritative resolution on the create path; and once each in startAgent
// and restartAgent (via the recheckHubDefaultPassthrough function), which
// re-resolve the manager a second time after a saved-profile lookup
// buildStartContext cannot see, making that second resolution the
// authoritative one on those two paths.
//
// env and envCls are mutated in place. envCls may be nil (the hub did not
// send classifications for this request); a nil map is left nil, matching
// classifyBrokerEnv's own rule elsewhere in this file. env itself is
// produced by buildStartContext as a non-nil map on every current call
// path: the direct call above assigns it from the same make() map just
// built; startAgent and restartAgent each take opts := sc.Opts from that
// same buildStartContext call and pass opts.Env on to
// recheckHubDefaultPassthrough without reassigning it, so they inherit the
// identical non-nil map by reference. A nil env is still handled: writing
// into a nil map would panic, so this returns without making any change —
// which, if that invariant were ever broken, is a fail-open outcome for a
// passthrough grant that should have been downgraded, not a fail-closed
// one. The Warn below exists so that break would be visible instead of
// silent.
func downgradeUnverifiedHubDefaultPassthrough(env map[string]string, envCls map[string]api.EnvKind, currentMetadataMode string, requireLocalRuntime bool, resolvedRuntimeType string) {
	if env == nil {
		slog.Warn("hub-default-passthrough-downgrade: nil env, returning without changes",
			"requireLocalRuntime", requireLocalRuntime, "resolvedRuntimeType", resolvedRuntimeType)
		return
	}
	if !requireLocalRuntime || currentMetadataMode != store.GCPMetadataModePassthrough {
		return
	}
	if hubDefaultPassthroughRuntimeTypes[resolvedRuntimeType] || isKubernetesRuntimeName(resolvedRuntimeType) {
		return
	}
	set := func(key, value string) {
		env[key] = value
		if envCls != nil {
			envCls[key] = api.EnvKindPlain
		}
	}
	set("SCION_METADATA_MODE", store.GCPMetadataModeBlock)
	set("SCION_METADATA_PORT", "18380")
	set("GCE_METADATA_HOST", "localhost:18380")
	set("GCE_METADATA_ROOT", "localhost:18380")
}

// startContextError is returned by buildStartContext for errors that need
// specific HTTP status codes or special handling (e.g. hub connectivity).
type startContextError struct {
	Status      int
	Message     string
	IsHubError  bool
	OriginalErr error
	// Code is the error code written for a 4xx Status; empty means
	// validation_error. Details, when set, go into the error body with it.
	// Both let a caller such as the hub recognise a specific refusal
	// without matching on Message.
	Code    string
	Details map[string]interface{}
}

func (e *startContextError) Error() string {
	return e.Message
}

// isKubernetesRuntimeName reports whether name is a recognized spelling for
// the Kubernetes runtime: "kubernetes", the "k8s" alias, or "remote" (a
// settings.yaml runtime-type alias that pkg/runtime.GetRuntime normalizes to
// "kubernetes" — see factory.go). resolveManagerForOpts (handlers.go)
// constructs a real runtime via that normalization, so it never actually
// returns "remote"; resolveRuntimeNameForOpts, its side-effect-free sibling,
// returns settings.yaml's raw, unnormalized value without constructing
// anything, so it can. "remote" is checked here explicitly for that case,
// and kept for the former even though it is currently unreachable there, so
// the two functions keep classifying identically if that ever changes.
func isKubernetesRuntimeName(name string) bool {
	return name == "kubernetes" || name == "k8s" || name == "remote"
}

// hostWorkspaceUnmountedRuntimeName reports whether name identifies a
// runtime that cannot run an agent in a host-side worktree: substrate never
// mounts RunConfig.Workspace, and cloudrun-sandbox copies it into the
// sandbox, where the worktree's .git file names the shared base on the
// read-only rootfs. A worktree-per-agent dispatch there gets the in-container
// clone, labelled clone-per-agent (ptone/scion#7913).
func hostWorkspaceUnmountedRuntimeName(name string) bool {
	return name == "substrate" || name == "cloudrun-sandbox"
}

// isCloudRunRuntimeName reports whether name identifies the Cloud Run
// Instances runtime: "cloudrun" (CloudRunRuntime.Name()) or the
// "cloudrun-instances" settings.yaml runtime-type spelling that
// resolveRuntimeNameForOpts can return raw. "cloudrun-sandbox" is a separate
// local gVisor runtime and is not included.
func isCloudRunRuntimeName(name string) bool {
	return name == cloudRunRuntimeType || name == cloudRunInstancesRuntimeType
}

const cloudRunWorktreePerAgentRefusalText = `"Worktree per agent" (worktree-per-agent) workspaces are not supported on the Cloud Run runtime: ` +
	`Cloud Run supports "Clone per agent" (clone-per-agent) and "Shared workspace" (shared-plain) modes; ` +
	`recreate the project in one of those modes or pick a Docker, Podman or Apple broker`

func effectiveWorktreePerAgentDispatch(workspaceMode string, resolvedEnv map[string]string, cfg *CreateAgentConfig) bool {
	if workspaceMode != "" {
		return store.ResolveWorkspaceSharingMode(workspaceMode) == store.SharingModeWorktreePerAgent
	}
	raw := resolvedEnv["SCION_WORKSPACE_MODE"]
	if cfg != nil {
		for i := len(cfg.Env) - 1; i >= 0; i-- {
			k, v, ok := strings.Cut(cfg.Env[i], "=")
			if ok && k == "SCION_WORKSPACE_MODE" {
				raw = v
				break
			}
		}
	}
	return raw != "" && store.ResolveWorkspaceSharingMode(raw) == store.SharingModeWorktreePerAgent
}

func cloudRunWorktreePerAgentRefusalError(agentName string) *startContextError {
	return &startContextError{
		Status:  http.StatusPreconditionFailed,
		Code:    ErrCodeUnsupportedCapability,
		Message: fmt.Sprintf("agent %q: %s", agentName, cloudRunWorktreePerAgentRefusalText),
	}
}

func (s *Server) flatCloudRunWorktreePerAgentRefusal(in startContextInputs) *startContextError {
	if !s.flatCloudRunTarget() || !effectiveWorktreePerAgentDispatch(in.WorkspaceMode, in.ResolvedEnv, in.Config) {
		return nil
	}
	return cloudRunWorktreePerAgentRefusalError(in.Name)
}

func (s *Server) createCloudRunWorktreePerAgentRefusal(req CreateAgentRequest) *startContextError {
	if !effectiveWorktreePerAgentDispatch(req.WorkspaceMode, req.ResolvedEnv, req.Config) {
		return nil
	}
	rtName, perr := s.resolveRuntimeNameForOpts(api.StartOptions{
		Name:        req.Name,
		ProjectPath: req.ProjectPath,
		Profile:     createRequestProfile(req),
	})
	if perr == nil && isCloudRunRuntimeName(rtName) {
		return cloudRunWorktreePerAgentRefusalError(req.Name)
	}
	return nil
}

// isLocalContainerRuntimeName reports whether name identifies a local container
// runtime that bind-mounts host paths directly: Docker, Podman, or Apple
// `container` ("container" or "apple-container").
func isLocalContainerRuntimeName(name string) bool {
	return localContainerRuntime(name) || name == "apple-container"
}

func localContainerNFSWorktreePerAgentRefusalError(agentName string) *startContextError {
	return &startContextError{
		Status:  http.StatusPreconditionFailed,
		Code:    ErrCodeUnsupportedCapability,
		Message: fmt.Sprintf("agent %q: %s", agentName, agent.ErrLocalContainerNFSWorktreeUnsupported.Error()),
	}
}

// isNFSProjectStorage reports whether the broker's effective project/workspace
// storage backend is "nfs". It checks the broker's startup-resolved
// StorageLayout and WorkspaceStorageBackend first, falling back to effective
// settings for projectPath only when neither ServerConfig field is set.
func (s *Server) isNFSProjectStorage(projectPath string) bool {
	if s.config.StorageLayout.Backend == projectfs.BackendNFS || s.config.WorkspaceStorageBackend == "nfs" {
		return true
	}
	if s.config.StorageLayout.Backend != "" || s.config.WorkspaceStorageBackend != "" {
		return false
	}
	projectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return false
	}
	vs, _, err := config.LoadEffectiveSettings(projectDir)
	if err != nil || vs == nil || vs.Server == nil {
		return false
	}
	ws := vs.Server.EffectiveWorkspaceStorage()
	return ws != nil && ws.Backend == "nfs"
}

func (s *Server) flatLocalContainerTarget() bool {
	fi := s.config.FlatInstance
	if fi == nil {
		return false
	}
	if fi.Instance.RuntimeTarget != nil && isLocalContainerRuntimeName(string(fi.Instance.RuntimeTarget.Type)) {
		return true
	}
	return fi.Identity != nil && isLocalContainerRuntimeName(string(fi.Identity.RuntimeTarget.Type))
}

func (s *Server) flatLocalContainerNFSWorktreePerAgentRefusal(in startContextInputs) *startContextError {
	if !s.flatLocalContainerTarget() ||
		!effectiveWorktreePerAgentDispatch(in.WorkspaceMode, in.ResolvedEnv, in.Config) ||
		!s.isNFSProjectStorage(in.ProjectPath) {
		return nil
	}
	return localContainerNFSWorktreePerAgentRefusalError(in.Name)
}

func (s *Server) createLocalContainerNFSWorktreePerAgentRefusal(req CreateAgentRequest) *startContextError {
	if !effectiveWorktreePerAgentDispatch(req.WorkspaceMode, req.ResolvedEnv, req.Config) {
		return nil
	}
	if !s.isNFSProjectStorage(req.ProjectPath) {
		return nil
	}
	rtName, perr := s.resolveRuntimeNameForOpts(api.StartOptions{
		Name:        req.Name,
		ProjectPath: req.ProjectPath,
		Profile:     createRequestProfile(req),
	})
	if perr == nil && isLocalContainerRuntimeName(rtName) {
		return localContainerNFSWorktreePerAgentRefusalError(req.Name)
	}
	return nil
}

// effectiveGCPMetadataMode resolves the GCP identity mode that applies for a
// dispatch, given whether it targets Kubernetes and its GCP identity inputs
// (an explicit cfg.GCPIdentity, or a mode carried via resolvedEnv/cfg.Env —
// the same two raw sources buildStartContext's own merged `env` map is later
// built from). It mirrors buildStartContext's resolution without
// buildStartContext's validation and Kubernetes identity resolution: callers
// that need the Kubernetes "block" or "assign" pod settings must still go
// through buildStartContext itself. This helper only answers "what mode
// would apply" — shared with the auth preflight's own GCP-credential check
// (handlers.go's extractRequiredEnvKeys), which needs to know whether GCP
// credentials will be available, not whether the dispatch is valid.
func effectiveGCPMetadataMode(isKubernetesDispatch bool, cfg *CreateAgentConfig, resolvedEnv map[string]string) string {
	mode := store.GCPMetadataModeBlock // secure default (non-Kubernetes)
	if isKubernetesDispatch {
		mode = store.GCPMetadataModePassthrough
	}
	if cfg != nil && cfg.GCPIdentity != nil {
		return cfg.GCPIdentity.MetadataMode
	}
	raw := resolvedEnv["SCION_METADATA_MODE"]
	source := resolvedEnv["SCION_METADATA_MODE_SOURCE"]
	if cfg != nil {
		for _, e := range cfg.Env {
			parts := strings.SplitN(e, "=", 2)
			if len(parts) != 2 {
				continue
			}
			switch parts[0] {
			case "SCION_METADATA_MODE":
				raw = parts[1]
			case "SCION_METADATA_MODE_SOURCE":
				source = parts[1]
			}
		}
	}
	if raw != "" {
		// The hub supplies SCION_METADATA_MODE (and SA details) via
		// resolvedEnv when dispatching a start for a provisioned agent. This
		// is also how a resolved project or hub default GCP identity mode
		// reaches the broker.
		//
		// The current hub always writes SCION_METADATA_MODE_SOURCE=hub
		// alongside its own authoritative mode (DispatchAgentStart,
		// DispatchAgentRestart, buildCreateRequest), and leaves the mode
		// itself absent when the agent has no GCP identity configured, so
		// that case reaches the runtime default below rather than this
		// branch. A hub that predates that still sends "block" here, which
		// Kubernetes runs as a block pod; it needs a hub upgrade to get the
		// runtime default instead. A hub old enough to
		// predate that write won't send the marker at all, and on such a hub
		// this value could be whatever a stray stored env var or secret
		// happened to contain rather than a real dispatch decision. Downgrade
		// an elevated (non-block) mode to the secure default in that case; an
		// already out-of-range mode still falls through to the allow-list
		// rejection elsewhere unchanged, marker or not.
		elevated := raw == store.GCPMetadataModeAssign || raw == store.GCPMetadataModePassthrough
		if elevated && source != "hub" {
			return store.GCPMetadataModeBlock
		}
		return raw
	}
	return mode
}

// redactCloneURL returns gc's clone URL with any userinfo removed, for
// logging. This covers both a user:pass URL and a username-only token URL
// (https://TOKEN@host) — net/url's Redacted() masks only a password, leaving
// a username-only token visible. A query string or fragment can carry a
// bare access token (e.g. "?access_token=...") the same way, so both are
// removed too. A URL that does not parse, or holds an '@' the shared user
// info rule cannot place (urlredact.HostAndPath), is never logged:
// "<unparseable>" is returned instead.
func redactCloneURL(rawURL string) string {
	u, ok := urlredact.HostAndPath(rawURL)
	if !ok {
		return unparseableCloneURL
	}
	return u.String()
}

// unparseableCloneURL is what redactCloneURL shows for a URL it cannot
// show any part of.
const unparseableCloneURL = "<unparseable>"

// noAuthGitTokenEnvKey is the one secret-store value an agent without
// credentials still receives: the git token (the hub's noAuthGitTokenKey).
const noAuthGitTokenEnvKey = "GITHUB_TOKEN"

// sanitizeCloneErrorText strips a clone URL's credentials, query string, and
// fragment from errText. provision.ProvisionShared's own clone errors embed
// the raw URL verbatim (e.g. "git clone <url>: ..."), and git's own stderr
// output can separately echo the query string or fragment even when it
// omits userinfo on its own — this covers both by replacing the exact raw
// URL wholesale, then removing the userinfo, query, and fragment
// substrings individually so a reformatted echo of the same URL is caught
// too (urlredact.RedactURLIn). Used to keep a raw clone URL (and any
// credential or token it carries) out of server-side logs, alongside the
// already-redacted `clone_url` attribute logged next to it.
func sanitizeCloneErrorText(errText, rawURL string) string {
	if rawURL == "" || errText == "" {
		return errText
	}
	return urlredact.RedactURLIn(errText, rawURL, redactCloneURL(rawURL), urlredact.Mask)
}

// isStrictWorktreeChild reports whether path is a real descendant of
// base's "worktrees" directory — never that directory itself, and never
// outside it. This is the only shape of path tryProvisionWorktree is ever
// allowed to pass to `git worktree remove` or os.RemoveAll: base's
// "worktrees" directory holds every agent's worktree for the project, so a
// resolver bug that ever produces that directory itself (or a path outside
// it) must never reach a removal call.
func isStrictWorktreeChild(base, path string) bool {
	if base == "" || path == "" {
		return false
	}
	worktreesDir := filepath.Clean(filepath.Join(base, "worktrees"))
	cleanPath := filepath.Clean(path)
	if cleanPath == worktreesDir {
		return false
	}
	rel, err := filepath.Rel(worktreesDir, cleanPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// shouldCleanupPartialWorktree reports whether tryProvisionWorktree's
// failure-cleanup path may remove worktreePath: never when it pre-existed
// (it may hold un-pushed work — the preExisted branch above already returns
// before reaching this call, but the check is repeated here so this
// function is correct on its own, independent of caller ordering), and only
// when the path is a real descendant of projectRoot's "worktrees" directory,
// never that directory itself. This is what a resolver bug producing an
// empty AgentID (GoogleCloudPlatform/scion#1931) must never be able to turn
// into a removal of every agent's worktree.
func shouldCleanupPartialWorktree(projectRoot, worktreePath string, preExisted bool) bool {
	if preExisted {
		return false
	}
	return worktreePath != "" && projectRoot != "" && isStrictWorktreeChild(projectRoot, worktreePath)
}

// cleanupPartialWorktree removes the partial worktree a failed
// provisioning left at worktreePath, and git's entry for it. It uses `git
// worktree remove --force` (via SafeGitCommand), so the worktree's admin
// metadata in the base's .git/worktrees/<id> is unregistered too: a bare
// os.RemoveAll would leave a stale registration that makes git refuse to
// recreate the worktree at that path on retry. If that fails, it removes the
// directory and then only that worktree's entry. It never runs a
// repository-wide prune, which would also drop the entries of other
// agents' worktrees that this process cannot see (ptone/scion#5071).
// Callers gate worktreePath with shouldCleanupPartialWorktree; the path check
// is repeated here.
func cleanupPartialWorktree(ctx context.Context, projectRoot, worktreePath, agentID string) {
	// Repeat the caller's gate here, so this function can only ever remove a
	// path strictly inside <projectRoot>/worktrees, never that directory
	// itself, the checkout, or anything outside it.
	if !isStrictWorktreeChild(projectRoot, worktreePath) {
		slog.Warn("worktree-per-agent: refusing to clean up a path that is not inside the shared checkout's worktrees directory",
			"agent_id", agentID, "path", worktreePath)
		return
	}
	// The agent files guard checks the real location too: the worktree
	// must really be inside the checkout, never the checkout itself. git
	// gets its own path (it looks the worktree up by the path it
	// registered); the directory fallback below removes the checked path.
	// A path that is not there has nothing on disk to check or remove;
	// only git's entry for it is cleaned up below. Any other Lstat result
	// (a permission or not-a-directory error) goes through the guard.
	if _, statErr := os.Lstat(worktreePath); !errors.Is(statErr, os.ErrNotExist) {
		if _, guardErr := agent.CheckAgentWorktreeRemoval(agentID, projectRoot, worktreePath); guardErr != nil {
			slog.Warn("worktree-per-agent: refusing to clean up the partial worktree",
				"agent_id", agentID, "path", worktreePath, "error", guardErr)
			return
		}
	}
	rm, rmCmdErr := provision.SafeGitCommand(ctx, projectRoot, "worktree", "remove", "--force", worktreePath)
	var out []byte
	var rmErr error
	if rmCmdErr != nil {
		rmErr = rmCmdErr
	} else {
		out, rmErr = rm.CombinedOutput()
	}
	if rmErr == nil {
		slog.Info("worktree-per-agent: cleaned up partial worktree and unregistered from git",
			"agent_id", agentID, "path", worktreePath)
		return
	}
	slog.Warn("worktree-per-agent: git worktree remove failed, removing the directory and its git entry",
		"agent_id", agentID, "path", worktreePath,
		"error", rmErr, "output", strings.TrimSpace(string(out)))
	if cleanErr := agent.RemoveAgentWorktreeDir(agentID, projectRoot, worktreePath); cleanErr != nil {
		// The directory is (partly) still there, so its entry is not
		// stale and is left in place; nothing else is touched.
		slog.Warn("worktree-per-agent: failed to remove the partial worktree's directory; its git entry is left in place",
			"agent_id", agentID, "path", worktreePath, "error", cleanErr)
		return
	}
	gitCmd := func(ctx context.Context, args ...string) (*exec.Cmd, error) {
		cmd, err := provision.SafeGitCommand(ctx, projectRoot, args...)
		if err != nil {
			return nil, err
		}
		return cmd.Cmd, nil
	}
	if err := util.RemoveWorktreeEntry(ctx, worktreePath, gitCmd); err != nil {
		slog.Warn("worktree-per-agent: could not remove the partial worktree's git entry",
			"agent_id", agentID, "path", worktreePath, "error", err)
	}
}

// validateMountedWorktree is the gate applied to the final resolved
// workspace path for a worktree-per-agent dispatch, right before it is set
// as opts.Workspace and mounted into the container. workspacePath itself —
// the exact string, not a resolved form of it — must already be the
// canonical "worktrees/<name>" path, and must also be, once symlinks are
// resolved, a direct child of base's own "worktrees" directory, and a real
// git worktree of base (provision.IsValidJoinWorktree, which also proves the
// admin-directory back-link rather than just a gitdir pointer shape). The
// "worktrees" directory itself is checked to confirm it is not a symlink;
// that check does not by itself say anything about workspacePath's own
// location.
func validateMountedWorktree(workspacePath, base string) error {
	worktreesDir := filepath.Join(base, "worktrees")
	wtInfo, err := os.Lstat(worktreesDir)
	if err != nil {
		return fmt.Errorf("%s: %w", worktreesDir, err)
	}
	if wtInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must not be a symlink", worktreesDir)
	}

	// The exact string is what is stored and mounted, and downstream
	// consumers clean it lexically rather than resolving symlinks, so it
	// must already be the canonical worktrees/<name> form.
	if filepath.Clean(workspacePath) != workspacePath || filepath.Dir(workspacePath) != worktreesDir {
		return fmt.Errorf("%s must be the literal, canonical form of a direct child of %s", workspacePath, worktreesDir)
	}

	resolvedWorktreesDir, err := filepath.EvalSymlinks(worktreesDir)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", worktreesDir, err)
	}

	if err := provision.IsValidJoinWorktree(base, workspacePath); err != nil {
		return fmt.Errorf("%s is not a git worktree of this checkout: %w", workspacePath, err)
	}

	resolvedWorkspace, err := filepath.EvalSymlinks(workspacePath)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", workspacePath, err)
	}
	// Only a direct child of resolvedWorktreesDir is accepted: workspacePath
	// itself, not any subdirectory of it, must sit beneath resolvedWorktreesDir.
	// This is deliberately stricter than "any descendant" — an agent's own
	// worktree and the shared .git are the only paths ever mounted read-write
	// into a container, and neither is a subdirectory of another worktree, so
	// a real worktree can never resolve to anything but a direct child here.
	if resolvedWorkspace == resolvedWorktreesDir || filepath.Dir(resolvedWorkspace) != resolvedWorktreesDir {
		return fmt.Errorf("%s must resolve to a direct child of %s", workspacePath, worktreesDir)
	}
	return nil
}

// worktreeBaseIsProvisioned reports whether the shared base clone for a
// worktree-per-agent project has already completed first-time provisioning:
// it returns true only when both the provisioning sentinel and the base's own
// .git are present, and false if either one is missing. It mirrors the check
// provision.ProvisionShared makes internally (its "sentinel exists" step). A
// caller that already knows a worktree it must not touch exists uses this to
// decide not to call ProvisionShared at all when either is missing —
// ProvisionShared clones whenever the sentinel is missing, which assumes no
// worktree can exist yet under the shared base.
//
// The sentinel is looked for in exactly the directories ProvisionShared
// checks (in.SentinelDirs: the sentinel directory alone, the base's parent
// by default), so the two never disagree.
func worktreeBaseIsProvisioned(in provision.ProvisionInput) bool {
	if !provision.SentinelPresent(in.SentinelDirs()...) {
		return false
	}
	if _, err := os.Stat(filepath.Join(in.Resolved.HostPath, ".git")); err != nil {
		return false
	}
	return true
}

// provisionSharedWorktree runs the broker's host-side shared-base
// provisioning (provision.ProvisionShared). A variable so tests can observe
// the input.
var provisionSharedWorktree = provision.ProvisionShared

// tryProvisionWorktree attempts to provision a per-agent worktree on the host
// for worktree-per-agent mode. On success it sets opts.Workspace to the
// worktree path and returns (true, repoRoot, nil), where repoRoot is the
// shared base clone's path — the git repo root that owns this worktree
// (opts.GitClone is NOT set, suppressing the in-container clone). On an
// ordinary fallback condition (git too old, no valid worktree-per-agent
// input) it logs a warning and returns (false, "", nil) so the caller falls
// through to clone-per-agent. On a condition that must not silently fall
// back (missing agent identity on a start dispatch, a pre-existing
// worktree this call must not touch or replace, or a clone URL that
// provisioning refuses), it returns a non-nil error instead so the caller
// fails the dispatch.
//
// The caller threads repoRoot onto ctx via
// api.ContextWithProvisionedWorktreeRepoRoot; see that function's doc for why.
//
// runtimeName is the runtime this dispatch resolved to (buildStartContext's
// dispatchRuntimeType), not the broker's default runtime: host-side
// provisioning is skipped for an agent dispatched to kubernetes even when the
// broker's default runtime is docker.
func (s *Server) tryProvisionWorktree(ctx context.Context, in startContextInputs, opts *api.StartOptions, env map[string]string, runtimeName string) (bool, string, error) {
	// A path recovered from the agent's container is a .scion directory,
	// not the project root a worktree base is created under; provisioning
	// sees no project path for it, as it did before that path was recovered
	// ahead of this call (see ProjectPathFromContainer).
	worktreeProjectPath := in.ProjectPath
	if in.ProjectPathFromContainer {
		worktreeProjectPath = ""
	}
	result := resolveWorktreeProvision(worktreeProvisionInput{
		WorkspaceMode: in.WorkspaceMode,
		GitClone:      in.Config.GitClone,
		ProjectPath:   worktreeProjectPath,
		ProjectID:     in.ProjectID,
		ProjectSlug:   in.ProjectSlug,
		AgentID:       in.AgentID,
		AgentName:     in.Name,
		Branch:        in.Config.Branch,
		RuntimeName:   runtimeName,
	})

	if !result.ShouldProvision {
		// A start dispatch (never a create) with no valid agent identity
		// fails closed instead of silently falling back to an in-container
		// clone: falling back would mount a fresh, empty workspace over
		// whatever this agent's real worktree holds, and there is no way to
		// tell from here whether one exists.
		if result.MissingIdentity && in.Operation != opCreate {
			return false, "", fmt.Errorf("worktree-per-agent: agent identity is not available for this start dispatch")
		}
		if result.Reason != "" {
			slog.Warn("worktree-per-agent: falling back to clone-per-agent",
				"agent_id", in.AgentID, "reason", result.Reason)
		}
		return false, "", nil
	}

	// Set Ctx from the buildStartContext context.
	result.ProvisionInput.Ctx = ctx

	// The sharer-registry key: the branch this agent's worktree is (or would
	// be) checked out on. Computed once, ahead of ProvisionShared, so the
	// same value can be used below both to detect a pre-existing JOIN target
	// and to resolve the authoritative workspace path afterward.
	branch := provision.WorktreeBranchName(result.ProvisionInput)

	// Serialize same-project provisioning with every Runtime Broker server
	// of this process (one host may run several instances) so concurrent
	// ProvisionShared calls never race on the shared base clone. The lock
	// is held through the partial-worktree cleanup below.
	unlock, err := s.lockProjectWorkspace(ctx, result.ProjectRoot, in.ProjectPath)
	if err != nil {
		return false, "", fmt.Errorf("worktree-per-agent: %w", err)
	}
	defer unlock()

	// The shared "worktrees" directory must be a real directory, not a
	// symlink, before any provisioning is attempted against it: git (and
	// the rest of this function) resolves through an intermediate symlink
	// like any other filesystem path, so a symlink here would silently
	// create or find worktrees somewhere other than under the base this
	// project owns. A missing "worktrees" directory is fine — it is created
	// fresh by ensureWorktree.
	worktreesDir := filepath.Join(result.ProjectRoot, "worktrees")
	if wtInfo, statErr := os.Lstat(worktreesDir); statErr == nil && wtInfo.Mode()&os.ModeSymlink != 0 {
		return false, "", fmt.Errorf("worktree-per-agent: %s must not be a symlink", worktreesDir)
	}

	// Record whether this agent's own worktree, or the worktree of another
	// agent it is about to JOIN (an existing sharer registration for the
	// same branch), already exists — checked under the same lock held below,
	// so a concurrent dispatch cannot create the worktree in the gap between
	// this check and ProvisionShared. Either kind of pre-existing worktree
	// may hold un-pushed work and must never be removed, or silently
	// abandoned for a fresh in-container clone, on a later failure.
	preExisted := false
	if result.WorktreePath != "" {
		if _, statErr := os.Lstat(result.WorktreePath); statErr == nil {
			preExisted = true
		}
	}
	if !preExisted {
		// ListSharersForJoin reports the registered path exactly as
		// ensureWorktree's JOIN check sees it, including a recorded path
		// that matches no scion-created worktree shape, so an existing entry
		// at that path is never treated as absent here.
		_, regPath, listErr := provision.ListSharersForJoin(result.ProjectRoot, branch)
		if listErr != nil {
			// The registry read boundary refused this branch's marker outright
			// (a non-canonical or symlink-crossing form, not merely a stale
			// or foreign value — see provision.readMarker) rather than
			// silently discarding it.
			// That is a deliberate signal, not an ordinary "nothing registered
			// yet" absence: surface it as a hard failure here too, the same as
			// ProvisionShared itself will if this call fell through instead.
			// Treating it as "preExisted stays false" would let the fallback
			// path below silently paper over a condition the registry layer
			// chose to refuse.
			return false, "", fmt.Errorf("worktree-per-agent: %w", listErr)
		}
		if regPath != "" {
			if _, statErr := os.Lstat(regPath); statErr == nil {
				preExisted = true
			}
		}
	}

	// When a worktree that must not be touched already exists, ProvisionShared
	// must never be allowed to re-run its clone step, which runs once the
	// provisioning sentinel is missing and assumes no worktree exists under
	// the shared base yet. Fail closed instead whenever
	// either the sentinel or the shared base's .git is missing, which is a
	// superset of that trigger condition.
	if preExisted && !worktreeBaseIsProvisioned(result.ProvisionInput) {
		return false, "", fmt.Errorf("worktree-per-agent: the existing worktree for agent %q is missing its provisioning marker or the shared base's .git; refusing to provision to avoid replacing it", in.AgentID)
	}

	if result.ProvisionInput.Resolved.Backend == "local" && in.ProjectPath != "" {
		if handled, err := config.EnsurePrivateStateDir(in.ProjectPath, 0o755); handled && err != nil {
			return false, "", fmt.Errorf("worktree-per-agent: failed to prepare project directory: %w", err)
		}
	}

	if err := provisionSharedWorktree(result.ProvisionInput); err != nil {
		// A clone URL that provisioning refuses fails the dispatch, with
		// the refusal as its error. It never falls back to the in-container
		// clone: the agent would start in another workspace mode than the
		// project's, from the same URL.
		if errors.Is(err, provision.ErrHostCloneURLRefused) {
			slog.Warn("worktree-per-agent: the project's clone URL is not accepted for a host-side clone; failing the dispatch",
				"agent_id", in.AgentID)
			return false, "", fmt.Errorf("worktree-per-agent: %w", provision.ErrHostCloneURLRefused)
		}
		cloneURL := ""
		rawCloneURL := ""
		if result.ProvisionInput.GitClone != nil {
			rawCloneURL = result.ProvisionInput.GitClone.URL
			cloneURL = redactCloneURL(rawCloneURL)
		}
		sanitizedErr := sanitizeCloneErrorText(err.Error(), rawCloneURL)
		if preExisted {
			// The agent's own worktree, or the JOIN target's worktree,
			// already existed: it may hold un-pushed work, so it is never
			// removed or cleaned up here. Fail the dispatch instead of
			// falling back to an in-container clone, which would otherwise
			// mount a fresh, empty workspace in place of the existing one.
			// The detailed error is sanitized before logging (it can
			// otherwise embed the clone URL via git's own error text) and
			// logged server-side only; the client sees a generic message.
			slog.Error("worktree-per-agent: provisioning failed for an existing worktree; refusing to remove it or fall back to a fresh clone",
				"agent_id", in.AgentID, "path", result.WorktreePath, "clone_url", cloneURL, "error", sanitizedErr)
			return false, "", fmt.Errorf("worktree-per-agent: provisioning failed for the existing worktree of agent %q; the existing workspace was left untouched", in.AgentID)
		}
		slog.Warn("worktree-per-agent: provisioning failed, falling back to clone-per-agent",
			"agent_id", in.AgentID, "clone_url", cloneURL, "error", sanitizedErr)
		// Clean up ONLY this agent's partial worktree — never result.ProjectRoot,
		// the shared base clone holding the common .git and every other agent's
		// worktree under worktrees/<agentID>. Removing the base would destroy the
		// workspaces of all other running agents for this project. A partial base
		// clone is self-healed by provision.gitCloneWorkspace on retry.
		//
		// Reached only when neither this agent's own worktree nor a JOIN
		// target existed before this call (preExisted is false), so there is
		// nothing but this call's own partial state at that path to clean up.
		// isStrictWorktreeChild additionally guards that the path is a real
		// descendant of <base>/worktrees and never that directory itself, so
		// a resolver bug can never turn this into a removal of every agent's
		// worktree.
		if shouldCleanupPartialWorktree(result.ProjectRoot, result.WorktreePath, preExisted) {
			cleanupPartialWorktree(ctx, result.ProjectRoot, result.WorktreePath, in.AgentID)
		}
		return false, "", nil
	}

	// Source the authoritative worktree path from the sharer registry.
	// For a JOIN, the agent shares an existing worktree rather than having
	// its own at WorktreePath(base, agentID).
	actualWorkspace := resolveActualWorkspace(result.ProjectRoot, branch, result.WorktreePath, in.AgentID)

	// The authoritative gate before mounting: whichever path actualWorkspace
	// turned out to be — this agent's own worktree, or a sharer-registry
	// JOIN target — it must be a real git worktree of this base, physically
	// located inside the base's own "worktrees" directory once symlinks are
	// resolved. Applied here, after both ProvisionShared and the
	// sharer-registry resolution have run, for both start and create, so it
	// covers every way actualWorkspace can be produced.
	if err := validateMountedWorktree(actualWorkspace, result.ProjectRoot); err != nil {
		slog.Error("worktree-per-agent: resolved workspace failed validation; refusing to mount it",
			"agent_id", in.AgentID, "path", actualWorkspace, "error", err)
		return false, "", fmt.Errorf("worktree-per-agent: the resolved workspace for agent %q failed validation", in.AgentID)
	}

	opts.Workspace = actualWorkspace
	if s.config.Debug {
		s.agentLifecycleLog.Debug("Worktree-per-agent mode enabled",
			"agent_id", in.AgentID,
			"repo_root", result.ProjectRoot,
			"workspace", actualWorkspace)
	}
	return true, result.ProjectRoot, nil
}

// resolveActualWorkspace decides the actual host path to mount for a
// worktree-per-agent agent after ProvisionShared has run: the sharer
// registry's recorded path for branch if — and only if — it passes the full
// worktree relationship check (ValidateWorktreeForBase), otherwise
// fallbackWorktreePath (the agent's own freshly-provisioned path).
//
// The read boundary (pkg/provision.ListSharers -> readMarker) only proves the
// recorded path is in-tree-SHAPED (lexical); it may still be an in-tree decoy
// or a fake-back-link redirect (see pkg/provision/provision.go's JOIN path,
// which applies this identical full check to its own two JOIN sources). This
// is a second, independent read of the registry after ProvisionShared's own
// internal JOIN decision — a defensive re-check against a marker that could
// have been rewritten between the two reads — so it must not skip the full
// check just because ProvisionShared already validated once.
//
// Hub-managed worktree-per-agent bases always use the ProvisionShared
// (repoRoot/worktrees/<name>) layout, never ProvisionAgent's local shape, so
// "" is passed as ListSharers' projectDir — see WorktreePathIsScionCreated's
// doc comment for why that's the correct value for a caller with no
// ProvisionAgent-layout concept.
func resolveActualWorkspace(repoRoot, branch, fallbackWorktreePath, agentID string) string {
	_, regPath, err := provision.ListSharers(repoRoot, "", branch)
	if err != nil || regPath == "" {
		return fallbackWorktreePath
	}
	if valErr := provision.IsValidJoinWorktree(repoRoot, regPath); valErr != nil {
		slog.Warn("worktree-per-agent: registry worktree path failed relationship validation, using freshly provisioned path instead",
			"agent_id", agentID, "branch", branch, "path", regPath, "error", valErr)
		return fallbackWorktreePath
	}
	return regPath
}

// lockProjectWorkspace takes the process-wide workspace lock on a project's
// shared provisioning root (the worktree base and its base clone) and its
// project path, by canonical path (WorkspaceLocks).
func (s *Server) lockProjectWorkspace(ctx context.Context, projectRoot, projectPath string) (func(), error) {
	if projectRoot == "" && projectPath == "" {
		return func() {}, nil
	}
	return s.locks().Lock(ctx, projectRoot, projectPath)
}

// worktreeProvisionInput holds the fields needed to decide whether to
// provision a worktree and to build the ProvisionInput. Factored out
// for testability (no Server dependency).
type worktreeProvisionInput struct {
	WorkspaceMode string
	GitClone      *api.GitCloneConfig
	ProjectPath   string
	ProjectID     string
	ProjectSlug   string
	AgentID       string
	AgentName     string
	Branch        string

	// RuntimeName is the name of the container runtime ("kubernetes", "docker",
	// etc.) this dispatch resolved to. Used to reject host-side worktree provisioning
	// on Kubernetes where pods cannot bind-mount host worktrees — worktree-per-agent
	// on K8s requires the NFS backend (init-container path) — and on substrate
	// and cloudrun-sandbox, which never run the agent in a host worktree.
	RuntimeName string

	// eligibilityOverride, when non-nil, replaces the runtime.WorktreeModeEligible
	// check. Used in tests to simulate git-too-old without requiring a specific
	// git binary.
	eligibilityOverride func() (bool, string)
}

// worktreeProvisionResult holds the outcome of resolveWorktreeProvision.
type worktreeProvisionResult struct {
	ShouldProvision bool
	Reason          string
	ProvisionInput  provision.ProvisionInput
	WorktreePath    string
	ProjectRoot     string

	// MissingIdentity is true when ShouldProvision is false specifically
	// because AgentID or ProjectID was empty or not a valid single path
	// component — as opposed to any other ineligibility reason (git too
	// old, Kubernetes, wrong mode, non-git project). A start dispatch
	// (never a create) treats this case as fatal rather than falling back
	// to an in-container clone: see tryProvisionWorktree.
	MissingIdentity bool
}

// resolveWorktreeProvision is the pure decision function: given the dispatch
// inputs, it determines whether worktree provisioning should proceed and
// builds the ProvisionInput. It checks the git-version gate and resolves
// the workspace backend. No side effects — all provisioning happens in the
// caller.
func resolveWorktreeProvision(in worktreeProvisionInput) worktreeProvisionResult {
	if in.WorkspaceMode != store.WorkspaceModeWorktreePerAgent {
		return worktreeProvisionResult{Reason: "workspace mode is not worktree-per-agent"}
	}
	if in.GitClone == nil {
		return worktreeProvisionResult{Reason: "project is not git-backed"}
	}
	// AgentID and ProjectID are what keep this agent's worktree path
	// distinct from every other agent's, and from the shared "worktrees"
	// parent directory itself (provision.WorktreePath(base, "") resolves to
	// that parent when agentID is empty). Both must also be valid single
	// path components: neither one is decoded or otherwise interpreted
	// before being joined into a filesystem path, so a value containing a
	// separator, or equal to "." or "..", can otherwise place the resulting
	// path anywhere on the host — not just outside the intended worktree,
	// but potentially outside the project directory entirely. Refuse to
	// provision or touch anything on disk without both — skip to
	// clone-per-agent instead, the same as any other ineligibility reason
	// below (MissingIdentity distinguishes this case for the caller, which
	// treats it as fatal on a start dispatch instead of falling back).
	if !isSingleCleanPathElement(in.AgentID) || !isSingleCleanPathElement(in.ProjectID) {
		return worktreeProvisionResult{
			Reason:          "AgentID and ProjectID must both be present and valid for worktree-per-agent provisioning",
			MissingIdentity: true,
		}
	}

	eligCheck := runtime.WorktreeModeEligible
	if in.eligibilityOverride != nil {
		eligCheck = in.eligibilityOverride
	}
	eligible, reason := eligCheck()
	if !eligible {
		return worktreeProvisionResult{Reason: reason}
	}

	// On Kubernetes, host-side worktree provisioning does not work: pods
	// cannot bind-mount a host worktree. Worktree-per-agent on K8s is
	// supported only via the NFS backend (init-container path in
	// k8s_runtime.go). When the broker's host-side path is reached for a
	// K8s runtime, fall back to clone-per-agent.
	if isKubernetesRuntimeName(in.RuntimeName) {
		return worktreeProvisionResult{
			Reason: "worktree-per-agent on Kubernetes requires the NFS backend; " +
				"node-local host-side provisioning is not supported (pods cannot bind-mount host worktrees)",
		}
	}
	// substrate and cloudrun-sandbox cannot run the agent in a host
	// worktree either; they always get the in-container clone.
	if hostWorkspaceUnmountedRuntimeName(in.RuntimeName) {
		return worktreeProvisionResult{
			Reason: "worktree-per-agent on " + in.RuntimeName + " uses the in-container clone; " +
				"the runtime does not mount a host-side worktree",
		}
	}

	mode := store.SharingModeWorktreePerAgent
	backend := runtime.SelectWorkspaceBackend(nil, mode)
	resolved, err := backend.Resolve(runtime.ResolveInput{
		ProjectDir: in.ProjectPath,
		ProjectID:  in.ProjectID,
		AgentID:    in.AgentID,
		Mode:       mode,
	})
	if err != nil {
		return worktreeProvisionResult{Reason: "backend resolve failed: " + err.Error()}
	}

	agentName := in.AgentName
	if in.Branch != "" {
		agentName = in.Branch
	}
	if agentName == "" {
		agentName = in.AgentID
	}

	worktreePath := provision.WorktreePath(resolved.HostPath, in.AgentID)

	// Copy GitClone config so we don't mutate the shared pointer, and force a
	// full clone (Depth 0 = no --depth flag). The shared base needs full
	// history for coordinator merges, git log, and git blame (design §4.2a).
	fullCloneDepth := 0
	gcCopy := *in.GitClone
	gcCopy.Depth = &fullCloneDepth

	return worktreeProvisionResult{
		ShouldProvision: true,
		ProvisionInput: provision.ProvisionInput{
			Resolved:  resolved,
			Mode:      mode,
			GitClone:  &gcCopy,
			ProjectID: in.ProjectID,
			AgentID:   in.AgentID,
			AgentName: agentName,
			// The clone runs on the broker host from a project-supplied
			// URL: https, ssh and git transports only.
			HostGitHardened: true,
		},
		WorktreePath: worktreePath,
		ProjectRoot:  resolved.HostPath,
	}
}

// refusedCloneURL returns the dispatch failure for a project clone URL that
// provisioning refuses (provision.CheckDispatchCloneURL), or nil for an
// accepted or empty URL: HTTP 422 with the refusal's fixed text after mode, naming no
// URL, the same shape as the worktree-per-agent refusal. The dispatch does
// not fall back to another workspace mode.
func refusedCloneURL(agentID, mode, cloneURL string) *startContextError {
	if provision.CheckDispatchCloneURL(cloneURL) == nil {
		return nil
	}
	slog.Warn(mode+": the project's clone URL is not accepted; failing the dispatch", "agent_id", agentID)
	return &startContextError{
		Status:  http.StatusUnprocessableEntity,
		Message: fmt.Errorf("%s: %w", mode, provision.ErrHostCloneURLRefused).Error(),
	}
}

// splitHubGlobalSlug separates the hub's global-project mark from the slug.
// The hub sends the global slug together with a project path only for its
// global project; the path still resolves the project, so the slug is
// dropped (returned empty) and reported as the mark instead. Any other
// slug is returned unchanged.
func splitHubGlobalSlug(projectPath, projectSlug string) (slug string, hubGlobal bool) {
	if projectPath != "" && config.IsGlobalProjectSlug(projectSlug) {
		return "", true
	}
	return projectSlug, false
}

// globalDirProjectConflict returns a non-empty error message when
// projectPath is the broker's global scion directory (or a project root whose
// .scion entry is that directory) and the dispatch is not for the global
// project. The global project is the one the hub marks as global
// (hubGlobal), the "global" id, an empty id, or the hub id this broker has
// recorded for its global project (see isGlobalDirProjectID).
func globalDirProjectConflict(projectPath, projectID string, hubGlobal bool) string {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return ""
	}
	if !config.IsGlobalProjectDir(projectPath) && !config.IsGlobalProjectDir(filepath.Join(projectPath, config.DotScion)) {
		return ""
	}
	if hubGlobal || projectID == "" || config.IsGlobalProjectSlug(projectID) || isGlobalDirProjectID(globalDir, projectID) {
		return ""
	}
	return fmt.Sprintf("project path %q is this broker's global scion directory, which cannot hold project %s. "+
		"Re-register this broker as a provider without a local path (scion runtime-broker provide --project <project>) "+
		"or with the project's own directory (--path)", projectPath, projectID)
}

// globalProjectIDFile is the broker-private file inside ~/.scion that records
// the global project's hub ID when global settings do not record one.
const globalProjectIDFile = "global-project-id"

// isGlobalDirProjectID reports whether projectID is the hub id this broker
// has recorded for its global project. The global settings decide when they
// record an id; a global-project-id record that disagrees with them is ignored.
// Without a settings id, the global-project-id record is used.
func isGlobalDirProjectID(globalDir, projectID string) bool {
	if id := globalSettingsProjectID(globalDir); id != "" {
		return id == projectID
	}
	dir, err := scionfs.Open(globalDir, scionfs.Options{Policy: scionfs.PolicyPrivateState})
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	data, err := dir.ReadFile(globalProjectIDFile)
	if err != nil {
		return false
	}
	id := strings.TrimSpace(string(data))
	return id != "" && id == projectID
}

// writeGlobalDirIDRecord records projectID, the global project's hub id, in
// the broker-private global-project-id file at recordPath (inside ~/.scion).
func writeGlobalDirIDRecord(recordPath, projectID string) error {
	clean := filepath.Clean(recordPath)
	dir, err := scionfs.Open(filepath.Dir(clean), scionfs.Options{Policy: scionfs.PolicyPrivateState})
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.WriteFileAtomic(filepath.Base(clean), []byte(projectID+"\n"), 0o644)
}

// globalSettingsProjectID returns the hub project id recorded in the global
// settings, or "" when none is recorded.
func globalSettingsProjectID(globalDir string) string {
	settings, err := config.LoadSettings(globalDir)
	if err != nil {
		return ""
	}
	if id := settings.GetHubProjectID(); id != "" {
		return id
	}
	return settings.ProjectID
}

// isStaleExternalDir returns true if the external project config directory
// no longer exists on disk. This indicates the project was deleted (which
// cleans up external config) and recreated with a new ID
// (miller79/scion#28). An empty extDir is treated as stale.
func isStaleExternalDir(extDir string) bool {
	if extDir == "" {
		return true
	}
	dir, err := scionfs.Open(extDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	_ = dir.Close()
	return false
}

// mkdirUnderGlobalDir creates targetDir (which must live under ~/.scion) using
// scionfs.OpenCreate so no symlink below ~/.scion is ever followed.
func mkdirUnderGlobalDir(targetDir string) error {
	globalDir, err := config.GetGlobalDir()
	if err != nil || globalDir == "" {
		return err
	}
	cleanGlobal := filepath.Clean(globalDir)
	cleanTarget := filepath.Clean(targetDir)
	prefix := cleanGlobal + string(filepath.Separator)
	if !strings.HasPrefix(cleanTarget, prefix) {
		return fmt.Errorf("path %q is outside global scion directory", targetDir)
	}
	rel := strings.TrimPrefix(cleanTarget, prefix)
	dir, err := scionfs.OpenCreate(
		filepath.Dir(cleanGlobal),
		path.Join(filepath.Base(cleanGlobal), filepath.ToSlash(rel)),
		0o755,
		scionfs.Options{Policy: scionfs.PolicyPrivateState},
	)
	if err != nil {
		return err
	}
	return dir.Close()
}

// logMkdirUnderGlobalDirErr logs scionfs.ErrOwnership policy refusals from
// mkdirUnderGlobalDir at ERROR with actionable remediation so permission or
// ownership violations on private-state roots are never silently swallowed.
func logMkdirUnderGlobalDirErr(logger *slog.Logger, targetDir string, err error) {
	if err == nil {
		return
	}
	if !errors.Is(err, scionfs.ErrOwnership) {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	logger.Error("private-state directory failed ownership or permission policy check; run \"scion doctor\" on this host for remediation",
		"path", targetDir, "error", err)
}

// withHubAgentDefaults attaches the hub's operational agent_defaults from a
// create request to the provisioning context, so ProvisionAgent can apply them
// at its own low-precedence tier (below template and inline config, above this
// broker's settings.yaml defaults).
//
// The value rides the context rather than a new ProvisionAgent parameter,
// following ContextWithBrokerMode / ContextWithHarnessConfigPath /
// ContextWithGitClone — ProvisionAgent already takes eleven arguments.
//
// Returns ctx unchanged when the hub sent nothing, which is every local
// dispatch, every file-mode hub (design §3.2.4), and every hub that predates
// the wire field. An empty-but-non-nil value is treated as absent too, so a
// downstream nil check is the only gate needed.
func withHubAgentDefaults(ctx context.Context, cfg *CreateAgentConfig) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg == nil {
		return ctx
	}
	return withStartHubAgentDefaults(ctx, cfg.HubAgentDefaults)
}

// withStartHubAgentDefaults attaches hub defaults decoded from a start or
// restart request body (or a create request's config) to ctx, so
// Manager.Start applies them at their low-precedence tiers: the limits and
// resources below the agent's own values, and the env entries at
// buildAgentEnv's lowest tier.
// Returns ctx unchanged for a nil or empty value.
func withStartHubAgentDefaults(ctx context.Context, d *api.HubAgentDefaults) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if d.IsEmpty() {
		return ctx
	}
	return api.ContextWithHubAgentDefaults(ctx, d)
}

// emptyPerAgentConflict returns a client-facing message when an
// empty-per-agent request (design #2703) also names another workspace
// source, or "" when it does not. The hub never sends these together; a
// request that does is refused rather than resolved in favour of either.
func emptyPerAgentConflict(in startContextInputs) string {
	if in.WorkspaceStoragePath != "" {
		return "empty-per-agent workspaces cannot be seeded from a workspace upload"
	}
	cfg := in.Config
	if cfg == nil {
		return ""
	}
	switch {
	case cfg.Workspace != "":
		return "empty-per-agent workspaces do not take a workspace path"
	case cfg.GitClone != nil:
		return "empty-per-agent workspaces cannot be combined with a git clone"
	case cfg.SharedWorkspace:
		return "empty-per-agent workspaces cannot be combined with a shared workspace"
	}
	return ""
}

// ambiguousNonGitWorkspace returns a client-facing message when a create for
// a hub-managed project (ProjectPath is ~/.scion/projects/<slug>) names no
// workspace source at all: no workspace mode, no workspace path, no GCS
// workspace upload, no git clone, no shared workspace and no worktree. A
// current hub always sends one of them (the hub-managed project path, or for
// a remote broker with hub storage the upload's workspaceStoragePath, for a
// shared non-git project; the empty-per-agent mode otherwise), so such a
// request means the mode was lost on the way (or the hub could not compute
// the project path, which also fails closed here).
// Provisioning would then fall back to the shared project directory, which
// for an empty-per-agent agent breaks isolation, so it is refused (design
// #2703 P2). Start and restart are not checked: they legitimately omit the
// config, and the hub re-sends the mode on them.
func ambiguousNonGitWorkspace(in startContextInputs, worktreeProvisioned bool) string {
	if in.Operation != opCreate || in.ProjectSlug == "" || in.WorkspaceMode != "" || worktreeProvisioned {
		return ""
	}
	// Only the conventional hub-managed path (which createAgent resolves
	// from the slug before buildStartContext) is checked; a linked
	// project's own ProjectPath keeps its existing resolution.
	globalDir, err := config.GetGlobalDir()
	hubManagedPath := err == nil && filepath.Clean(in.ProjectPath) == filepath.Join(globalDir, "projects", in.ProjectSlug)
	if !hubManagedPath && !isSharedHubProjectRoot(in.ProjectPath) {
		return ""
	}
	if in.WorkspaceStoragePath != "" {
		return ""
	}
	if in.Config != nil && (in.Config.Workspace != "" || in.Config.GitClone != nil || in.Config.SharedWorkspace) {
		return ""
	}
	return "ambiguous workspace for hub-managed project " + in.ProjectSlug +
		": the request has no workspace mode, workspace path or git clone; refusing to fall back to the shared project directory"
}

// recordHubProjectFiles records the hub project's identity in a hub-managed
// project directory and creates its split storage directories. The caller
// holds the workspace lock on in.ProjectPath.
func (s *Server) recordHubProjectFiles(ctx context.Context, in startContextInputs) {
	// A shared-backend project root's configuration is hub-seeded and
	// never written by a broker (sharedHubProjectPath checked it). Only the
	// broker-local external agents root is created.
	if isSharedHubProjectRoot(in.ProjectPath) {
		scionDir := filepath.Join(in.ProjectPath, config.DotScion)
		if root, err := config.AgentsRootForProject(scionDir, false, in.ProjectID); err == nil {
			logMkdirUnderGlobalDirErr(s.agentLifecycleLog, root, mkdirUnderGlobalDir(root))
		}
		return
	}
	// A broker copy of a hub workspace (~/.scion/projects/<slug>)
	// records the hub project ID as its identity; see
	// recordHubProjectIdentity. Done before the checks below, which
	// then find it matching.
	s.alignHubManagedProjectIdentity(ctx, in.AgentID, in.ProjectPath, in.ProjectSlug, in.ProjectID)

	// A linked project's path is often its own .scion config directory
	// (the provider path that linking records). That project already has
	// its config: there is no marker to write inside it, and no external
	// config dir to create for it. Treating the .scion directory as a
	// project root would write a stray <repo>/.scion/.scion marker and a
	// project-configs entry the project never uses.
	if isOwnProjectConfigDir(in.ProjectPath) {
		if s.config.Debug {
			s.agentLifecycleLog.Debug("Project path is the project's own .scion directory; not recording hub project files",
				"agent_id", in.AgentID, "project_id", in.ProjectID, "path", in.ProjectPath)
		}
		return
	}

	scionPath := filepath.Join(in.ProjectPath, config.DotScion)

	scionDirHandle, scionOpenErr := scionfs.OpenBelow(in.ProjectPath, config.DotScion, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if scionOpenErr == nil {
		_ = scionDirHandle.Close()
		// .scion is a directory — use file-based project-id
		if in.ProjectID != "" {
			existingID, readErr := config.ReadProjectID(scionPath)
			if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
				s.agentLifecycleLog.Warn("Skipping project-id write because the existing marker cannot be read",
					append([]any{"agent_id", in.AgentID, "project_id", in.ProjectID}, identityErrorAttrs(readErr)...)...)
				return
			}
			shouldWrite := errors.Is(readErr, fs.ErrNotExist) || existingID == ""
			if !shouldWrite && existingID != in.ProjectID {
				// Existing ID differs from hub's — overwrite only if the old
				// external config dir was cleaned up (project deleted and
				// recreated — miller79/scion#28). When the dir still exists
				// this is a first-link scenario; preserve the local ID.
				extDir, extErr := config.GetGitProjectExternalConfigDir(scionPath)
				shouldWrite = extErr != nil || extDir == "" || isStaleExternalDir(extDir)
			}
			if shouldWrite {
				oldID := existingID
				if wErr := config.WriteProjectID(scionPath, in.ProjectID); wErr != nil {
					s.agentLifecycleLog.Warn("Failed to write project-id for hub-managed project",
						"agent_id", in.AgentID, "project_id", in.ProjectID, "error", wErr)
				} else {
					if oldID != "" && oldID != in.ProjectID {
						s.agentLifecycleLog.Info("Updated stale project-id with current project ID",
							"agent_id", in.AgentID, "old_id", oldID, "new_id", in.ProjectID, "path", scionPath)
					}
					if extAgents, err := config.GetGitProjectExternalAgentsDir(scionPath); err == nil && extAgents != "" {
						logMkdirUnderGlobalDirErr(s.agentLifecycleLog, extAgents, mkdirUnderGlobalDir(extAgents))
					}
					if extConfig, err := config.GetGitProjectExternalConfigDir(scionPath); err == nil && extConfig != "" {
						logMkdirUnderGlobalDirErr(s.agentLifecycleLog, extConfig, mkdirUnderGlobalDir(extConfig))
					}
					if s.config.Debug {
						s.agentLifecycleLog.Debug("Initialized git project with split storage",
							"agent_id", in.AgentID, "slug", in.ProjectSlug, "project_id", in.ProjectID, "path", scionPath)
					}
				}
			}
		}
	} else if in.ProjectID != "" && errors.Is(scionOpenErr, fs.ErrNotExist) {
		// .scion directory does not exist. Never write a .scion regular-file
		// marker into the workspace. For the global directory, record the hub
		// project ID in ~/.scion/global-project-id. For a hub-managed project
		// with a slug, record it in broker-private ~/.scion/broker-workspaces/<slug>
		// and ensure ~/.scion/project-configs/<slug>__<id8>/.scion[/agents] exist.
		if in.ProjectSlug == "" && !config.IsGlobalProjectDir(in.ProjectPath) {
			s.agentLifecycleLog.Info("Hub-managed project dispatch has no project slug; not initializing split storage",
				"agent_id", in.AgentID, "project_id", in.ProjectID, "path", in.ProjectPath)
			return
		}
		var mkProjectErr error
		if handled, err := config.EnsurePrivateStateDir(in.ProjectPath, 0o755); handled {
			mkProjectErr = err
		} else {
			mkProjectErr = os.MkdirAll(in.ProjectPath, 0o755)
		}
		if mkProjectErr != nil {
			s.agentLifecycleLog.Warn("Failed to create project dir for hub-managed project",
				"agent_id", in.AgentID, "slug", in.ProjectSlug, "path", in.ProjectPath, "error", mkProjectErr)
		} else if in.ProjectSlug == "" && config.IsGlobalProjectDir(in.ProjectPath) {
			// The global project's dispatch carries no slug (see
			// splitHubGlobalSlug); globalDirProjectConflict has already
			// refused any other project at this path. Only write the
			// broker-private global-project-id record when no record exists yet
			// or the dispatch is explicitly authorized for the global project
			// (never overwrite with the sentinel "global").
			recordPath := filepath.Join(in.ProjectPath, globalProjectIDFile)
			shouldWrite := false
			if gDir, gErr := scionfs.Open(in.ProjectPath, scionfs.Options{Policy: scionfs.PolicyPrivateState}); gErr == nil {
				exists, eErr := gDir.Exists(globalProjectIDFile)
				_ = gDir.Close()
				shouldWrite = eErr == nil && !exists
			}
			if !shouldWrite && !config.IsGlobalProjectSlug(in.ProjectID) {
				if in.HubGlobalProject || globalSettingsProjectID(in.ProjectPath) == in.ProjectID {
					shouldWrite = true
				}
			}
			if shouldWrite && !config.IsGlobalProjectSlug(in.ProjectID) {
				if wErr := writeGlobalDirIDRecord(recordPath, in.ProjectID); wErr != nil {
					s.agentLifecycleLog.Warn("Failed to record the global project id",
						"agent_id", in.AgentID, "project_id", in.ProjectID, "error", wErr)
				}
			}
		} else if in.ProjectSlug != "" {
			if isHubManagedProjectPath(in.ProjectPath) && in.WorkspaceStoragePath == "" {
				if recordPath, rErr := config.BrokerWorkspaceRecordPath(in.ProjectSlug); rErr == nil {
					existingID, readErr := config.ReadWorkspaceRecord(recordPath)
					existingID = strings.TrimSpace(existingID)
					shouldWrite := readErr != nil || existingID == ""
					if !shouldWrite && existingID != in.ProjectID {
						oldExt, _ := (config.ProjectMarker{ProjectID: existingID, ProjectSlug: in.ProjectSlug}).ExternalProjectPath()
						shouldWrite = isStaleExternalDir(oldExt)
					}
					if shouldWrite {
						if wErr := config.WriteWorkspaceRecord(recordPath, in.ProjectID); wErr != nil {
							s.agentLifecycleLog.Warn("Failed to write broker workspace record for hub-managed project",
								append([]any{"agent_id", in.AgentID, "project_id", in.ProjectID}, identityErrorAttrs(wErr)...)...)
						}
					}
				}
			}
			ensureProjectExternalDirs(s.agentLifecycleLog, in.ProjectSlug, in.ProjectID)
			if s.config.Debug {
				s.agentLifecycleLog.Debug("Initialized hub-managed project with broker-private split storage",
					"agent_id", in.AgentID, "slug", in.ProjectSlug, "project_id", in.ProjectID, "path", in.ProjectPath)
			}
		}
	}
}

// ensureProjectExternalDirs creates the external split storage directories
// (<project-configs>/<slug>__<id>/.scion and its agents dir). A project
// without a slug gets none: "__<id>" names no project.
func ensureProjectExternalDirs(logger *slog.Logger, slug, projectID string) {
	if slug == "" || projectID == "" {
		return
	}
	marker := config.ProjectMarker{ProjectID: projectID, ProjectSlug: slug}
	if extPath, err := marker.ExternalProjectPath(); err == nil && extPath != "" {
		agentsDir := filepath.Join(extPath, "agents")
		logMkdirUnderGlobalDirErr(logger, agentsDir, mkdirUnderGlobalDir(agentsDir))
	}
}

// isOwnProjectConfigDir reports whether projectPath is itself an existing
// project's .scion config directory, such as a linked checkout's
// <repo>/.scion, rather than a project root that holds one. The broker's
// global directory is excluded: it is the global project's root, and its
// marker is handled by recordHubProjectFiles as before.
func isOwnProjectConfigDir(projectPath string) bool {
	if filepath.Base(filepath.Clean(projectPath)) != config.DotScion {
		return false
	}
	dir, err := scionfs.Open(projectPath, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return false
	}
	_ = dir.Close()
	return !config.IsGlobalProjectDir(projectPath)
}

// telemetryPolicy returns the telemetry policy for this dispatch: the start or
// restart body's field, else the create config's. Nil = no policy.
func (in startContextInputs) telemetryPolicy() *bool {
	if in.TelemetryPolicy != nil {
		return in.TelemetryPolicy
	}
	if in.Config != nil {
		return in.Config.TelemetryPolicy
	}
	return nil
}

// resolveTelemetryOverride computes opts.TelemetryOverride, which Start
// applies last, above every config tier. Precedence (decision E6,
// ptone/scion#4218): the project's telemetry policy > the requester's
// SCION_TELEMETRY_ENABLED env flag (--enable/--disable-telemetry in hosted
// mode) > config (nil override).
//
// When a policy is set and env carries a contrary SCION_TELEMETRY_ENABLED,
// the env entry is rewritten to the policy value too: Start only fills
// telemetry env keys that are absent, so the requester's flag would
// otherwise still reach sciontool in the container.
func resolveTelemetryOverride(policy *bool, env map[string]string) *bool {
	if policy != nil {
		v := *policy
		if _, ok := env["SCION_TELEMETRY_ENABLED"]; ok {
			env["SCION_TELEMETRY_ENABLED"] = strconv.FormatBool(v)
		}
		return &v
	}
	if v, ok := env["SCION_TELEMETRY_ENABLED"]; ok {
		enabled := v == "true" || v == "1"
		return &enabled
	}
	return nil
}

// colocatedHostCredentials reports whether this start may receive the host's
// harness-declared credential files. All of these must hold:
//   - the server is eligible (ServerConfig.HostCredentials: workstation mode
//     with dev auth);
//   - the request is bound to the hub co-located in this process, and that
//     binding is not just a guess: when HMAC auth identified the sending hub
//     it must be the co-located one, and with more than one hub connection
//     the X-Scion-Hub-Connection header must name it (so the unauthenticated
//     fallback in resolveHubConnection never picks it for a remote hub);
//   - as defence in depth, the co-located hub endpoint is on a loopback host;
//   - use_host_credentials, re-read from the global settings on every start
//     so turning it off applies to the next start, is on (fails closed).
func (s *Server) colocatedHostCredentials(ctx context.Context, r *http.Request, hubConn *HubConnection) bool {
	if !s.config.HostCredentials || !s.dispatchFromColocatedHub(ctx, r, hubConn) {
		return false
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return false
	}
	return config.UseHostCredentials(globalDir)
}

// dispatchFromColocatedHub reports whether this dispatch is bound to the hub
// co-located in this process, and that binding is not just a guess: when
// HMAC auth identified the sending hub it must be the co-located one, and
// with more than one hub connection the X-Scion-Hub-Connection header must
// name it (so the unauthenticated fallback in resolveHubConnection never
// picks it for a remote hub). As defence in depth, the co-located hub
// endpoint must also be on a loopback host.
func (s *Server) dispatchFromColocatedHub(ctx context.Context, r *http.Request, hubConn *HubConnection) bool {
	if hubConn == nil || !hubConn.IsColocated {
		return false
	}
	authName := authenticatingHubConnFromContext(ctx)
	if authName == "" && r != nil {
		authName = authenticatingHubConnFromContext(r.Context())
	}
	if authName != "" && authName != hubConn.Name {
		return false
	}
	headerName := ""
	if r != nil {
		headerName = r.Header.Get("X-Scion-Hub-Connection")
	}
	if headerName != hubConn.Name {
		s.hubMu.RLock()
		conns := len(s.hubConnections)
		s.hubMu.RUnlock()
		if conns != 1 {
			return false
		}
	}
	return isLoopbackEndpointURL(hubConn.HubEndpoint)
}

// isLoopbackEndpointURL reports whether endpoint is a URL whose host is
// localhost or a loopback IP. An empty or unparsable endpoint, or one with
// no host, is not loopback.
func isLoopbackEndpointURL(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Hostname() == "" {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

// applyStartTemplateEnvSource resolves the agent's Hub template on a start or
// restart that leaves opts.Template unset (the agent's state survived), and
// passes its local path in opts.TemplateEnvSource, which the agent manager
// uses only to compute the template env fallback (ptone/scion#4524).
//
// The template is resolved live, as create does (hydrateTemplate): the Hub's
// current content, reused from the cache when unchanged, so the template env
// follows template updates. The request's TemplateHash is the hash recorded
// at create, so a cache lookup by it would pin create-time content and make
// the result depend on cache state; it is not used to short-cut resolution.
//
// opts.Template is never set here, so image, harness-config and agent config
// resolution are unchanged. A hydration failure is logged and the start goes
// on without template env (the agent manager warns that the env fallback is
// not applied); it never fails the start.
//
// An older Hub sends no template identity: the template hash recorded at
// provision (broker-side provenance) is then looked up in the template cache,
// read-only, so such an agent gets the template version it was provisioned
// from. A hit sets the env source; a miss leaves it unset (the agent manager
// warns).
func (s *Server) applyStartTemplateEnvSource(ctx context.Context, in startContextInputs, opts *api.StartOptions, hubConn *HubConnection, templateSlug string) {
	if in.TemplateID == "" && in.TemplateHash == "" {
		if s.cache == nil {
			return
		}
		hash := agent.ProvisionedTemplateHash(opts.ProjectPath, opts.Name, opts.SharedWorkspace, opts.HubProjectID)
		if hash == "" {
			return
		}
		if path, ok := s.cache.Get(hash); ok {
			opts.TemplateEnvSource = path
		}
		return
	}
	if hubConn == nil {
		return
	}
	templatePath, err := s.hydrateTemplate(hubclient.WithTemplateAgentID(ctx, in.AgentID), &CreateAgentConfig{
		Template:     templateSlug,
		TemplateID:   in.TemplateID,
		TemplateHash: in.TemplateHash,
	}, hubConn)
	if err != nil {
		s.agentLifecycleLog.Warn("Start: could not resolve the agent's Hub template; its env fallback is not applied",
			"agent_id", in.AgentID, "template", templateSlug, "error", err)
		return
	}
	opts.TemplateEnvSource = templatePath
}

// applyStartTemplateIdentity applies the agent's template identity on a start
// or restart (ptone/scion#2157).
//
// Without a template identity (an older Hub, or an agent with no Hub
// template) it returns at once, without looking at the filesystem.
//
// When the agent's broker-side state survived the stop, it does nothing:
// nothing is hydrated and opts.Template stays unset (an explicit template
// path would change how an existing agent's image and harness-config are
// resolved), so the agent starts from its own state exactly as before.
//
// When the agent has to be provisioned again (its state directory is gone,
// as on a runtime or broker that keeps nothing across a stop), the template
// is hydrated the way create hydrates it, and opts.Template is set to the
// hydrated path, so the recreated agent gets its own template instead of the
// default one. A hydration failure fails the start with the same error create
// returns. Without a Hub connection the start is left as before.
func (s *Server) applyStartTemplateIdentity(ctx context.Context, in startContextInputs, opts *api.StartOptions, hubConn *HubConnection, templateSlug string) error {
	if in.TemplateID == "" && in.TemplateHash == "" {
		return nil
	}
	needsProvision, err := agent.AgentNeedsProvision(ctx, *opts)
	if err != nil {
		// Unknown: start from whatever state exists, as before.
		s.agentLifecycleLog.Debug("Start: could not tell whether the agent needs provisioning; template identity not applied",
			"agent_id", in.AgentID, "error", err)
		return nil
	}
	if !needsProvision || hubConn == nil {
		return nil
	}
	templatePath, err := s.hydrateTemplate(hubclient.WithTemplateAgentID(ctx, in.AgentID), &CreateAgentConfig{
		Template:     templateSlug,
		TemplateID:   in.TemplateID,
		TemplateHash: in.TemplateHash,
	}, hubConn)
	if err != nil {
		return &startContextError{
			Status:      http.StatusInternalServerError,
			Message:     "Failed to hydrate template",
			IsHubError:  true,
			OriginalErr: err,
		}
	}
	if templatePath != "" {
		opts.Template = templatePath
		s.agentLifecycleLog.Info("Start: agent state missing, provisioning from the agent's Hub template",
			"agent_id", in.AgentID, "template", templateSlug)
	}
	return nil
}
