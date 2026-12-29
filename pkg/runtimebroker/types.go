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
	"encoding/json"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// ============================================================================
// Health & Info Types
// ============================================================================

// HealthResponse is the response for health check endpoints.
type HealthResponse struct {
	Status  string            `json:"status"`
	Version string            `json:"version"`
	Uptime  string            `json:"uptime"`
	Checks  map[string]string `json:"checks,omitempty"`
}

// HealthStatus returns the status string from the health response.
// This enables interface-based status checking from the web handler.
func (h *HealthResponse) HealthStatus() string {
	return h.Status
}

// BrokerInfoResponse is the response for the /api/v1/info endpoint.
type BrokerInfoResponse struct {
	BrokerID     string              `json:"brokerId"`
	Name         string              `json:"name,omitempty"`
	Version      string              `json:"version"`
	Capabilities *BrokerCapabilities `json:"capabilities,omitempty"`
	Profiles     []BrokerProfile     `json:"profiles,omitempty"`
	Projects     []ProjectInfo       `json:"projects,omitempty"`
	// WorkspaceStorage is the broker's workspace storage descriptor, the
	// same value it reports to the hub on every heartbeat.
	WorkspaceStorage *api.BrokerWorkspaceStorage `json:"workspaceStorage,omitempty"`
}

// BrokerProfile describes a runtime profile available on a broker.
type BrokerProfile struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Available bool   `json:"available"`
	Context   string `json:"context,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	// Attach reports whether this profile's runtime supports interactive
	// attach (pkg/runtime.AttachCapableRuntime, via HasAttachSupport). A
	// pointer, not a plain bool: this broker can only answer for a profile
	// backed by a runtime instance it has already built (the default
	// runtime, or an auxiliary runtime some prior request already
	// constructed) — buildInfoProfiles never builds one just to answer this
	// field. nil means unknown (no live instance to ask), which every
	// consumer must read as supported, the same missing-capability default
	// HasAttachSupport itself uses for a runtime that doesn't implement the
	// interface.
	Attach *bool `json:"attach,omitempty"`
}

// BrokerCapabilities describes what this runtime broker can do.
type BrokerCapabilities struct {
	WebPTY bool `json:"webPty"`
	Sync   bool `json:"sync"`
	Attach bool `json:"attach"`
	Exec   bool `json:"exec"`
	// Reprovision indicates this broker supports the reincarnation reprovision
	// primitive (POST .../agents/{id} with provisionOnly+reprovision, design
	// §3.4). The hub gates `scion reincarnate` on this — see
	// store.BrokerCapabilities.Reprovision and its 412 gate in pkg/hub.
	Reprovision bool `json:"reprovision"`
	// AsyncLaunch indicates this broker understands CreateAgentRequest's
	// AsyncLaunch field and the launch-report protocol (design
	// t1-async-create-v11.md §3.2, §7 P1b-1). The hub uses it only to skip
	// BeginLaunch for a broker known to lack support; the create response's
	// LaunchPending echo is authoritative either way.
	AsyncLaunch bool `json:"asyncLaunch"`
	// AsyncStart indicates this broker runs a start of an existing agent
	// (the start request's asyncLaunch, launchId, launchTimeoutSeconds and
	// launchKeepaliveSeconds, with the agentId query parameter) as an async
	// launch (design wave 3 §2 D-f; ptone/scion#4669). As for AsyncLaunch,
	// the start response's LaunchPending echo is authoritative.
	AsyncStart bool `json:"asyncStart,omitempty"`
	// EmptyPerAgentWorkspace indicates this broker provisions the
	// empty-per-agent workspace sharing mode: a private, initially empty
	// directory at <projectDir>/agents/<slug>/workspace (design #2703). The
	// hub refuses to dispatch such agents to a broker without it (412).
	EmptyPerAgentWorkspace bool `json:"emptyPerAgentWorkspace"`
	// EphemeralPersistence indicates the broker's runtime can run an agent
	// with persistence: ephemeral (ptone/scion#7780; Cloud Run only). The
	// hub refuses an ephemeral create on a broker without it.
	EphemeralPersistence bool `json:"ephemeralPersistence,omitempty"`
	// AgentMove indicates this broker can take part in moving an agent to
	// or from another broker on the same workspace export (`scion
	// reincarnate --broker`). The hub refuses a move unless both brokers
	// report it (412).
	AgentMove bool `json:"agentMove"`
	// AgentMoveRecreate indicates this broker can be the target of a forced
	// move: it provisions the agent with a fresh workspace after confirming
	// it has no files for the agent.
	AgentMoveRecreate bool `json:"agentMoveRecreate,omitempty"`
	// AgentMoveBundle indicates this broker implements the portable
	// workspace+$HOME bundle move endpoints (precheck, export, import) and
	// WorkspaceSource="move-bundle" provision (ptone/scion#8960).
	AgentMoveBundle bool `json:"agentMoveBundle,omitempty"`
	// ReprovisionEmptyPerAgent indicates this broker's reprovision reuses an
	// empty-per-agent agent's private workspace in place (same-broker
	// `scion reincarnate`, miller79/scion#167). Set on every runtime: the
	// hub checks runtime suitability separately.
	ReprovisionEmptyPerAgent bool `json:"reprovisionEmptyPerAgent,omitempty"`
	// ReprovisionResetHomeRuntimes lists the runtimes on which this broker's
	// reprovision can reset an agent home completely (broker dir plus any
	// NFS leaf). The hub refuses a home-resetting reincarnation (412) for any
	// other runtime, before anything is stopped (ptone/scion#7757).
	ReprovisionResetHomeRuntimes []string `json:"reprovisionResetHomeRuntimes,omitempty"`
	// RestartingRuntimes lists the runtimes on which the platform may
	// restart an agent container that exited, so the hub stops a run that
	// reported limits_exceeded (ptone/scion#7928).
	RestartingRuntimes []string `json:"restartingRuntimes,omitempty"`
	// ChangedFields indicates this broker re-renders, at start, the files
	// provisioning wrote for the provision-rendered keys the hub lists in
	// the inline config's changed_fields (ptone/scion#3982).
	ChangedFields bool `json:"changedFields,omitempty"`
	// ClearedFields indicates this broker applies the inline config's
	// cleared_fields at start (ptone/scion#3906, ptone/scion#4890).
	ClearedFields bool `json:"clearedFields,omitempty"`
	// UnlimitedCountLimits indicates this broker honours an explicit
	// max_turns or max_model_calls of 0 as "no limit" over an inherited one
	// (ptone/scion#5605).
	UnlimitedCountLimits bool `json:"unlimitedCountLimits,omitempty"`
	// LimitCeilings indicates this broker enforces Hub-supplied LimitCeilings
	// on create, start and restart.
	LimitCeilings bool `json:"limitCeilings,omitempty"`
	// ResourceCeiling indicates this broker refuses a start whose resolved
	// resource request exceeds the Hub-supplied shared-budget ceiling
	// (api.HubAgentDefaults.ResourceCeiling) before anything runs
	// (ptone/scion#12807).
	ResourceCeiling bool `json:"resourceCeiling,omitempty"`
	// ClearedResourceSubfields indicates this broker applies the resources
	// sub-field entries of cleared_fields (api.ResourceSubPaths) at start
	// (ptone/scion#5676).
	ClearedResourceSubfields bool `json:"clearedResourceSubfields,omitempty"`
	// StartsInFlight indicates the broker reports the agent starts still
	// running on it in every heartbeat (BrokerHeartbeat.StartsInFlight). Only
	// then does the hub read a start's absence from that list as "no start
	// in flight".
	StartsInFlight bool `json:"startsInFlight,omitempty"`
	// TemplateTiers indicates the broker takes hub settings as separate
	// tiers (ptone/scion#4218): HubAgentDefaults.Telemetry as a default
	// below the agent's own config telemetry (requester inline telemetry
	// from older hubs, and the stored config), and TelemetryPolicy on
	// create/start/restart as policy above everything. A hub may stop writing those values into
	// InlineConfig only for a broker that reports this (ptone/scion#4222).
	TemplateTiers bool `json:"templateTiers,omitempty"`
	// HomeFiles indicates this broker writes create-time HomeFiles entries into
	// the newly provisioned agent's home directory under .scion/ before
	// starting the harness (ptone/scion#8058).
	HomeFiles bool `json:"homeFiles,omitempty"`
	// GitHubTokenInstallationOnly indicates this broker honours the
	// githubTokenInstallationOnly dispatch flag by refusing host-env
	// passthrough and non-Hub config/bundle injection for blocked GitHub token
	// keys (ptone/scion#8058).
	GitHubTokenInstallationOnly bool `json:"githubTokenInstallationOnly,omitempty"`
	// HubGHCredentialRef indicates this broker populates githubCredentialRef
	// on Hub-resolved gh:// skills so it resolves GH_* project PATs locally
	// when the Hub omits DownloadToken (ptone/scion#9549).
	HubGHCredentialRef bool `json:"hubGhCredentialRef,omitempty"`
	// AppSnapshots indicates this broker can realize immutable Scion Application
	// snapshot mounts and SCION_APP_* environment variables (ptone/scion#11027).
	AppSnapshots bool `json:"appSnapshots,omitempty"`
	// ArtifactAppReferenceV1 indicates this broker implements the typed
	// POST /api/v1/agents/{agent}/app-reference endpoint and Conduit-only
	// deliver-app-reference callback for interactive artifact apps
	// (ptone/scion#12159).
	ArtifactAppReferenceV1 bool `json:"artifact_app_reference_v1,omitempty"`
	// GitSSHKey indicates this broker accepts ProvisionGitSSH over dispatch
	// and clones SSH project remotes using the project key without host SSH
	// fallback (ptone/scion#1421).
	GitSSHKey bool `json:"gitSshKey,omitempty"`
	// SCMSkillProviders lists the non-GitHub SCM providers whose skill refs
	// this broker resolves directly via SCMSkillResolver (e.g. "gitlab",
	// "azuredevops", "bitbucket"; ptone/scion#1421). The hub refuses to
	// dispatch an agent with a matching skill ref to a broker that does not
	// advertise the provider.
	SCMSkillProviders []string `json:"scmSkillProviders,omitempty"`
	// CaptureHold indicates this broker honours the captureHold delete query
	// parameter and retains agent files with 409 capture_pending when
	// unshipped trajectory capture remains (ptone/scion#10610).
	CaptureHold bool `json:"captureHold,omitempty"`
	// StartEnvGather indicates this broker supports live env-gather evaluation
	// (gatherEnv, checkEnvOnly, availableAsNeededKeys) on POST /start and
	// POST /restart (ptone/scion#6101, ptone/scion#6109).
	StartEnvGather bool `json:"startEnvGather,omitempty"`
	// SupportedWorkloads lists the workload classes this broker target
	// technically supports ("agents", "desktops"). Unspecified defaults to
	// ["agents"].
	SupportedWorkloads []string `json:"supportedWorkloads"`
	// EnabledWorkloads lists the workload classes locally opted in on this
	// broker ("agents", "desktops"). Unspecified (nil) defaults to ["agents"];
	// an explicit empty list enables no workloads.
	EnabledWorkloads []string `json:"enabledWorkloads"`
}

// ProjectInfo is a summary of a project registered on this broker.
type ProjectInfo struct {
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
	GitRemote   string `json:"gitRemote,omitempty"`
	AgentCount  int    `json:"agentCount"`
}

// ============================================================================
// Hub Connection Status Types
// ============================================================================

// HubConnectionStatusResponse is the response for the /api/v1/hub-connections endpoint.
type HubConnectionStatusResponse struct {
	Connections []HubConnectionInfo `json:"connections"`
	Mode        string              `json:"mode"` // "single-hub" or "multi-hub"
}

// HubConnectionInfo describes the live status of a single hub connection.
type HubConnectionInfo struct {
	Name              string `json:"name"`
	HubEndpoint       string `json:"hubEndpoint"`
	BrokerID          string `json:"brokerId"`
	AuthMode          string `json:"authMode,omitempty"`
	Status            string `json:"status"` // "connected", "disconnected", "error"
	IsColocated       bool   `json:"isColocated,omitempty"`
	HasHeartbeat      bool   `json:"hasHeartbeat"`
	HasControlChannel bool   `json:"hasControlChannel"`
	// CommandPath is whether the hub can send commands over this
	// connection's control channel: healthy, unknown (starting or
	// reconnecting) or unhealthy (ControlChannelClient.CommandPathState).
	// Empty when the connection runs no control channel.
	CommandPath string `json:"commandPath,omitempty"`
	// TransportRefused reports that the hub's transport policy refused the
	// last dial of this connection's control channel or conduit (the hub
	// requires TLS or a proxy it trusts: server.trusted_proxies).
	TransportRefused bool `json:"transportRefused,omitempty"`
}

// ============================================================================
// Agent Types
// ============================================================================

// AgentResponse represents an agent in API responses.
type AgentResponse struct {
	ID            string `json:"id,omitempty"`          // Hub UUID
	Slug          string `json:"slug"`                  // URL-safe identifier
	ContainerID   string `json:"containerId,omitempty"` // Runtime container ID
	Name          string `json:"name"`
	Template      string `json:"template,omitempty"`      // Template name used
	HarnessConfig string `json:"harnessConfig,omitempty"` // Resolved harness-config name
	// HarnessConfigRevision records the harness-config bundle revision (e.g.
	// the Hub artifact ContentHash) used to provision this agent. Empty for
	// built-in or local-only configs without a tracked revision.
	HarnessConfigRevision string `json:"harnessConfigRevision,omitempty"`
	// HarnessConfigSource mirrors api.AgentInfo.HarnessConfigSource: which
	// resolution branch supplied the harness-config (hub-hydrated,
	// template-bundled, broker-local, builtin, unresolved). Provenance only
	// (ptone/scion#620).
	HarnessConfigSource string            `json:"harnessConfigSource,omitempty"`
	HarnessAuth         string            `json:"harnessAuth,omitempty"` // Resolved harness auth method
	Image               string            `json:"image,omitempty"`       // Resolved container image
	RuntimeType         string            `json:"runtime,omitempty"`     // Runtime type (docker, kubernetes, apple)
	Profile             string            `json:"profile,omitempty"`     // Settings profile used
	ProjectID           string            `json:"projectId,omitempty"`
	UserID              string            `json:"userId,omitempty"`
	Status              string            `json:"status"`
	Phase               string            `json:"phase,omitempty"`
	Activity            string            `json:"activity,omitempty"`
	StatusReason        string            `json:"statusReason,omitempty"`
	Ready               bool              `json:"ready,omitempty"`
	ContainerStatus     string            `json:"containerStatus,omitempty"`
	RuntimeState        string            `json:"runtimeState,omitempty"`
	Config              *AgentConfig      `json:"config,omitempty"`
	Runtime             *AgentRuntime     `json:"runtimeInfo,omitempty"` // Renamed JSON tag to avoid conflict
	Labels              map[string]string `json:"labels,omitempty"`
	CreatedAt           time.Time         `json:"createdAt,omitempty"`
	UpdatedAt           time.Time         `json:"updatedAt,omitempty"`
	// Warnings carries only the hub-only env drop warnings (a broker-local
	// TZ value ignored for a hub-dispatched agent), so the hub can relay
	// them in its own create and start responses. Other broker-local start
	// warnings are deliberately not included.
	Warnings []string `json:"warnings,omitempty"`
	// RunID is the run identity the runtime entry carries (its scion.run_id
	// label). It usually echoes the runId the hub sent, but a start that
	// found the agent already running reports the existing run's ID, so
	// the hub can record the run that actually exists (ptone/scion#2550).
	RunID string `json:"runId,omitempty"`
	// WorkspacePlacement is where the start this response answers placed
	// the agent's workspace (api.WorkspacePlacementExport or
	// WorkspacePlacementLocal). Empty when no start resolved it.
	WorkspacePlacement string `json:"workspacePlacement,omitempty"`
	// ResolvedImageDigest is the sha256 image digest resolved or inspected by
	// the runtime when launching the agent (e.g. "sha256:..."). Empty when
	// unavailable or from older brokers.
	ResolvedImageDigest string `json:"resolvedImageDigest,omitempty"`

	// The broker's effective configuration of the start (WP1 slice 3
	// addendum v12 section 5): the template content hash, the harness and
	// the effective model Start resolved, and the broker build. Older
	// brokers omit them, and the hub then records nothing.
	TemplateHash       string                       `json:"templateHash,omitempty"`
	Harness            string                       `json:"harness,omitempty"`
	Model              string                       `json:"model,omitempty"`
	BrokerBuild        string                       `json:"brokerBuild,omitempty"`
	MaxTurns           int                          `json:"maxTurns,omitempty"`
	MaxModelCalls      int                          `json:"maxModelCalls,omitempty"`
	MaxDuration        string                       `json:"maxDuration,omitempty"`
	RunDeadline        string                       `json:"runDeadline,omitempty"`
	LimitsClampedBy    []string                     `json:"limitsClampedBy,omitempty"`
	KubernetesIdentity *api.AgentKubernetesIdentity `json:"kubernetesIdentity,omitempty"`
}

// AgentConfig contains agent configuration details.
type AgentConfig struct {
	Template  string                `json:"template,omitempty"`
	Image     string                `json:"image,omitempty"`
	HomeDir   string                `json:"homeDir,omitempty"`
	Workspace string                `json:"workspace,omitempty"`
	RepoRoot  string                `json:"repoRoot,omitempty"`
	Harness   string                `json:"harness,omitempty"`
	Env       []string              `json:"env,omitempty"`
	Volumes   []api.VolumeMount     `json:"volumes,omitempty"`
	Resources *api.K8sResources     `json:"resources,omitempty"`
	K8s       *api.KubernetesConfig `json:"kubernetes,omitempty"`
}

// AgentRuntime contains runtime information about the agent.
type AgentRuntime struct {
	ContainerID string    `json:"containerId,omitempty"`
	Node        string    `json:"node,omitempty"`
	StartedAt   time.Time `json:"startedAt,omitempty"`
	IPAddress   string    `json:"ipAddress,omitempty"`
}

// ListAgentsResponse is the response for listing agents.
type ListAgentsResponse struct {
	Agents     []AgentResponse `json:"agents"`
	NextCursor string          `json:"nextCursor,omitempty"`
	TotalCount int             `json:"totalCount"`
}

// CreateAgentRequest is the request body for creating an agent.
// RemoteInitFirewall carries the hub's operator-authoritative egress firewall
// policy on create, start, and restart dispatches. It is read only from the
// top-level request field (never from Config, InlineConfig, or env),
// re-validated on receipt, and unioned with the broker's own policy.
type RemoteInitFirewall struct {
	AllowDomains []string `json:"allowDomains,omitempty"`
	AllowSSH     bool     `json:"allowSsh,omitempty"`
}

type CreateAgentRequest struct {
	// workspaceAbsentAtAdmission is set by createAgent when the hub-managed
	// project path ~/.scion/projects/<slug> did not exist when the request
	// arrived. It is never read from the wire.
	workspaceAbsentAtAdmission bool
	// workspaceAdmissionChecked is set by createAgent when it checked the
	// hub-managed project path at admission (the slug-dispatch case that
	// sets workspaceAbsentAtAdmission). Without the check, a workspace
	// bootstrap is never treated as finding an existing workspace.
	workspaceAdmissionChecked bool
	// workspaceHubConn names the Hub connection the create arrived on
	// (resolveHubNameForLaunch), which the signed-URL workspace download
	// asks for its URLs. It is never read from the wire.
	workspaceHubConn string

	RequestID   string             `json:"requestId,omitempty"`
	ID          string             `json:"id,omitempty"`   // Hub UUID for status reporting
	Slug        string             `json:"slug,omitempty"` // URL-safe identifier
	Name        string             `json:"name"`
	ProjectID   string             `json:"projectId,omitempty"`
	UserID      string             `json:"userId,omitempty"`
	Config      *CreateAgentConfig `json:"config,omitempty"`
	HubEndpoint string             `json:"hubEndpoint,omitempty"`
	AgentToken  string             `json:"agentToken,omitempty"`

	// ExpectedRuntimeTargetID is the runtime target the Hub pinned the agent
	// to (.design/flat-runtime-brokers-contract.md section 9). A flat
	// Runtime Broker instance requires it and refuses a different value; a
	// legacy Runtime Broker refuses any non-empty value. Checked before any
	// side effect.
	ExpectedRuntimeTargetID string `json:"expectedRuntimeTargetId,omitempty"`

	// Persistence is the agent's persistence as the hub stamped it at
	// create (ptone/scion#7780): ephemeral, or empty for persistent. The
	// hub sends it on every create, start and restart.
	Persistence api.Persistence `json:"persistence,omitempty"`

	// ResolvedEnv contains the fully merged environment variables and secrets
	// from all applicable scopes (user, project, runtime broker). These are resolved
	// by the Hub before dispatching the agent creation request.
	// The Runtime Broker should merge these with config.Env, with config.Env
	// taking precedence over ResolvedEnv.
	ResolvedEnv map[string]string `json:"resolvedEnv,omitempty"`

	// EnvClassifications records the classification (plain, secret-fetchable,
	// secret-injected) for each key in ResolvedEnv (#127, P3a). See
	// api.EnvKind for three-state semantics (present, absent, nil).
	EnvClassifications map[string]api.EnvKind `json:"envClassifications,omitempty"`

	// HubVersion carries the Hub's build version token (bounded
	// version.Short()) for skew observability.
	HubVersion string `json:"hubVersion,omitempty"`
	// HubCapabilities carries the sorted list of Hub -> Broker dispatch
	// capability tokens supported by the dispatching Hub.
	HubCapabilities []string `json:"hubCapabilities,omitempty"`

	// ResolvedSecrets contains type-aware secrets resolved by the Hub.
	// These are projected into the agent container based on their type
	// (environment variable or file).
	ResolvedSecrets []api.ResolvedSecret `json:"resolvedSecrets,omitempty"`

	// CreatorName is the human-readable identity of who created this agent.
	// Injected as the SCION_CREATOR environment variable in the agent container.
	CreatorName string `json:"creatorName,omitempty"`
	// NoAuth indicates the agent should start without any injected credentials.
	NoAuth bool `json:"noAuth,omitempty"`
	// Attach indicates the agent should start in interactive attach mode (not detached).
	Attach bool `json:"attach,omitempty"`
	// ProvisionOnly indicates the agent should be provisioned (dirs, worktree, templates)
	// but not started. The container will not be launched.
	ProvisionOnly bool `json:"provisionOnly,omitempty"`
	// Reprovision indicates this ProvisionOnly request targets an existing
	// agent whose on-disk config should be replaced from the current
	// template/harness-config catalog, for a `scion reincarnate` request
	// (design §3.4). The hub always sets ProvisionOnly alongside this. Unlike
	// a plain ProvisionOnly call (which reuses persisted config when the
	// agent directory already exists), Reprovision forces a fresh render
	// while preserving the agent's home directory and clone-per-agent
	// workspace. Ignored when ProvisionOnly is false.
	Reprovision bool `json:"reprovision,omitempty"`
	// ResetHome, on a ProvisionOnly+Reprovision request only (any other
	// request is refused with 400), resets the agent's home: after every
	// reprovision precondition has passed, the broker moves the existing
	// home aside and composes a fresh one, exactly as a create does (a
	// harness switch, ptone/scion#7757). ResetHomeID is required with it and
	// must be 1 to 64 characters of [A-Za-z0-9-]; the hub sends the
	// reincarnation ID.
	ResetHome   bool   `json:"resetHome,omitempty"`
	ResetHomeID string `json:"resetHomeId,omitempty"`
	// ExpectExistingNFSWorkspace is the moved-agent workspace expectation of
	// a ProvisionOnly request for an agent moved here from another broker
	// (the JSON key predates the third value). For a move on the same NFS
	// export, the broker first confirms through its own mount that the
	// workspace already exists ("agent-dir": <subPathRoot>/<projectID>/
	// agents/<name>/workspace; "project": <subPathRoot>/<projectID>/
	// workspace) and refuses with 409 when it does not, instead of
	// provisioning an empty workspace (design ptone/scion#2727 A9). For a
	// forced move ("fresh-agent-dir", ptone/scion#5441) the workspace is
	// recreated, and the broker refuses with 409 when it already has any
	// directory for the agent.
	ExpectExistingNFSWorkspace string `json:"expectExistingNfsWorkspace,omitempty"`
	// MoveReincarnationID, required with ExpectExistingNFSWorkspace
	// "fresh-agent-dir" and refused otherwise, is the forced move's
	// reincarnation ID: the provision writes it into the agent directory it
	// creates as the move marker (agent.MoveMarkerFile).
	MoveReincarnationID string `json:"moveReincarnationId,omitempty"`
	// WorkspaceSource, when set to api.WorkspaceSourceMoveBundle
	// ("move-bundle") on a ProvisionOnly fresh-agent-dir move provision,
	// leaves the workspace directory empty (no clone, no empty-repo init)
	// while rendering $HOME normally so move-bundle/import can populate it.
	WorkspaceSource string `json:"workspaceSource,omitempty"`
	// ProjectPath is the local filesystem path to the project on this runtime broker.
	// This is provided by the Hub from the project provider record.
	ProjectPath string `json:"projectPath,omitempty"`
	// WorkspaceStoragePath is the GCS storage path for bootstrapped workspaces.
	// When set, the broker downloads the workspace from GCS instead of using ProjectPath.
	WorkspaceStoragePath string `json:"workspaceStoragePath,omitempty"`
	// WorkspaceStorageBucket is the GCS bucket holding WorkspaceStoragePath,
	// sent by the hub that uploaded it. When empty the broker falls back to
	// its own StorageBucket setting (older hubs do not send it).
	WorkspaceStorageBucket string `json:"workspaceStorageBucket,omitempty"`
	// WorkspaceDownloadMode selects how a WorkspaceStoragePath upload is
	// downloaded: empty for the bucket download with this broker's
	// credentials, api.WorkspaceDownloadModeSignedURLs for the Hub's
	// signed-URL workspace download (no storage credential, no bucket
	// listing). Any other value is refused: the broker never falls back to
	// the bucket download for a mode it does not know.
	WorkspaceDownloadMode string `json:"workspaceDownloadMode,omitempty"`

	// ProjectSlug is the project slug for hub-managed projects.
	// When set, the broker creates the workspace at ~/.scion.projects/<slug>/
	// instead of the default worktree-based path.
	ProjectSlug string `json:"projectSlug,omitempty"`

	// InitFirewall carries the hub's operator-authoritative egress firewall
	// policy. Re-validated and unioned with the broker's own init_firewall
	// policy before rendering into netns-setup argv.
	InitFirewall *RemoteInitFirewall `json:"initFirewall,omitempty"`

	// GatherEnv indicates the broker should evaluate env completeness before starting.
	// If required keys are missing, the broker returns HTTP 202 with EnvRequirementsResponse
	// instead of starting the agent, allowing the caller to gather and submit the missing values.
	GatherEnv bool `json:"gatherEnv,omitempty"`

	// AvailableAsNeededKeys lists the target key names of as_needed
	// environment-type secrets that the Hub filtered out of ResolvedSecrets
	// but could resolve in a second pass if the broker reports them as needed.
	// This lets the broker's autodetect consider these keys when selecting
	// auth type, closing the chicken-and-egg gap where autodetect only sees
	// already-resolved keys.
	AvailableAsNeededKeys []string `json:"availableAsNeededKeys,omitempty"`

	// RequiredSecrets contains declared secrets from the template config.
	// Passed by the Hub so the broker can include them in env-gather requirements.
	RequiredSecrets []api.RequiredSecret `json:"requiredSecrets,omitempty"`

	// PreResolvedSkills carries the Hub-registry skills the Hub resolved at
	// dispatch as the agent's creator (#1784). Refs covered here are installed
	// from this payload; the broker's own resolver handles the rest. Nil when
	// the Hub predates this field or had nothing to resolve.
	PreResolvedSkills *hubclient.ResolveSkillsResponse `json:"preResolvedSkills,omitempty"`

	// InlineConfig carries the full ScionConfig provided via the Hub API.
	// When set, the broker applies this during agent provisioning, enabling
	// inline configuration without pre-existing templates on the broker.
	InlineConfig *api.ScionConfig `json:"inlineConfig,omitempty"`

	// SharedDirs contains project-level shared directory declarations.
	// Resolved by the Hub from the project record and passed to the broker
	// so it can provision host-side directories and inject volume mounts.
	SharedDirs []api.SharedDir `json:"sharedDirs,omitempty"`

	// AppSnapshot carries the bound Scion Application snapshot to mount
	// read-only into the agent container (ptone/scion#11027).
	AppSnapshot *api.AppSnapshotMount `json:"appSnapshot,omitempty"`

	// WorkspaceMode is the resolved workspace sharing mode for the project
	// (e.g. "shared", "per-agent", "worktree-per-agent"). Threaded from the
	// Hub so the broker can branch dispatch without re-deriving from labels.
	WorkspaceMode string `json:"workspaceMode,omitempty"`

	// PreviousProjectIDs are earlier IDs of the agent's project, sent by the
	// Hub, that a git project's agent may be carried over from after a
	// re-link (see relinkSharedProjectIdentity). An older Hub sends none.
	PreviousProjectIDs []string `json:"previousProjectIds,omitempty"`

	// ProvisionCredentials carries project-scope secrets for use by core provision
	// logic (skill resolution, URI variable substitution, credential helpers).
	// These are NEVER forwarded to the agent container environment or harness scripts.
	// Populated by the Hub from project-scope secrets at dispatch time.
	ProvisionCredentials map[string]string `json:"provisionCredentials,omitempty"`

	// AsyncLaunch requests the non-blocking create path (design
	// t1-async-create-v11.md §3.2, §7 P1b-1). With it absent or false,
	// createAgent's behavior is unchanged. ProvisionOnly and Reprovision
	// ignore it.
	AsyncLaunch bool `json:"asyncLaunch,omitempty"`
	// LaunchID is the Hub's launch identifier (BeginLaunch's return value),
	// echoed back on every report for this launch.
	LaunchID string `json:"launchId,omitempty"`
	// RunID is the Hub-minted identity of the run this create starts
	// (ptone/scion#2550), distinct from LaunchID. The broker labels the
	// runtime entry with it (api.LabelRunID) so a later delete carrying it
	// targets only this run. Empty from an older hub; pkg/agent then mints
	// one itself.
	RunID string `json:"runId,omitempty"`
	// LaunchTimeoutSeconds is the remaining launch budget at send time
	// (ceil(launch_deadline - send time)), not the Hub's configured
	// launchTimeout setting.
	LaunchTimeoutSeconds int `json:"launchTimeoutSeconds,omitempty"`
	// LaunchKeepaliveSeconds is the Hub's configured keepalive interval. The
	// broker defaults to 15 when absent (design §3.7).
	LaunchKeepaliveSeconds int `json:"launchKeepaliveSeconds,omitempty"`

	// HomeFiles carries small control-plane files the Hub asks the broker to
	// write under .scion/ in the newly provisioned agent's home directory on
	// create only (ptone/scion#8058). Content is base64-encoded on the wire.
	HomeFiles []api.HomeFile `json:"homeFiles,omitempty"`

	// GitHubTokenInstallationOnly instructs the broker to strip blocked GitHub
	// token env keys from broker host-env passthrough and non-Hub config layers
	// (Stage 2 §5.1a, ptone/scion#8058).
	GitHubTokenInstallationOnly bool `json:"githubTokenInstallationOnly,omitempty"`

	// GitHubInstallationID identifies the GitHub App installation that minted
	// ResolvedEnv["GITHUB_TOKEN"], so the broker can key skill rate-limit
	// cooldowns by installation across per-create token mints (ptone/scion#2664).
	GitHubInstallationID int64 `json:"githubInstallationId,omitempty"`

	// GitSSH carries the project's verified SSH private key and pinned
	// known_hosts lines for an SSH project remote (design §3.9.3, P7b).
	// Held in memory only and never logged.
	GitSSH *api.ProvisionGitSSH `json:"git_ssh,omitempty"`
}

// CreateAgentConfig contains configuration for agent creation.
type CreateAgentConfig struct {
	Template      string                `json:"template,omitempty"`
	Image         string                `json:"image,omitempty"`
	HomeDir       string                `json:"homeDir,omitempty"`
	Workspace     string                `json:"workspace,omitempty"`
	RepoRoot      string                `json:"repoRoot,omitempty"`
	Env           []string              `json:"env,omitempty"`
	Volumes       []api.VolumeMount     `json:"volumes,omitempty"`
	Labels        map[string]string     `json:"labels,omitempty"`
	Annotations   map[string]string     `json:"annotations,omitempty"`
	HarnessConfig string                `json:"harnessConfig,omitempty"`
	HarnessAuth   string                `json:"harnessAuth,omitempty"` // Late-binding override for auth_selected_type
	Task          string                `json:"task,omitempty"`
	CommandArgs   []string              `json:"commandArgs,omitempty"`
	Profile       string                `json:"profile,omitempty"` // Settings profile for the runtime broker
	Branch        string                `json:"branch,omitempty"`  // Git branch name (defaults to agent slug if empty)
	Kubernetes    *api.KubernetesConfig `json:"kubernetes,omitempty"`

	// TemplateID is the Hub template ID for cache lookup.
	// When provided, the Runtime Broker can use this to look up or fetch
	// the template from the Hub and cache it locally.
	TemplateID string `json:"templateId,omitempty"`

	// TemplateHash is the content hash of the template for cache validation.
	// If the cached template's hash matches, it can be used without re-downloading.
	TemplateHash string `json:"templateHash,omitempty"`

	// HarnessConfigID is the Hub harness-config ID for cache lookup/hydration.
	// When set, the broker fetches the harness-config from the Hub's storage
	// backend instead of requiring it on the broker's local filesystem.
	HarnessConfigID string `json:"harnessConfigId,omitempty"`

	// HarnessConfigHash is the content hash of the harness-config for cache
	// validation, mirroring TemplateHash.
	HarnessConfigHash string `json:"harnessConfigHash,omitempty"`

	// GitClone specifies git clone parameters for git-anchored projects.
	// When set, the broker skips workspace mounting and injects env vars
	// so sciontool can clone the repo inside the container.
	GitClone *api.GitCloneConfig `json:"gitClone,omitempty"`

	// SharedWorkspace indicates this agent should use a shared git clone
	// workspace (git-workspace hybrid mode). When true, the broker skips
	// worktree/clone creation and configures per-agent git credentials.
	SharedWorkspace bool `json:"sharedWorkspace,omitempty"`

	// SharedWorkspaceClone is a shared-plain git project's workspace clone
	// settings, sent by the Hub alongside SharedWorkspace. It never turns on
	// the per-agent clone mode GitClone does; it reaches the runtime only as
	// the clone settings of the Kubernetes workspace-provision init container
	// (api.StartOptions.SharedWorkspaceClone).
	SharedWorkspaceClone *api.GitCloneConfig `json:"sharedWorkspaceClone,omitempty"`

	// SharedDirs contains project-level shared directory declarations.
	SharedDirs []api.SharedDir `json:"sharedDirs,omitempty"`

	// GCPIdentity holds the GCP identity assignment for the agent.
	GCPIdentity *GCPIdentityConfig `json:"gcpIdentity,omitempty"`

	// ProjectPreStartHookScript is the active project pre-start hook script,
	// inlined at agent-create time. The broker writes it to
	// pre-start.d/30-project-custom before the agent container starts.
	ProjectPreStartHookScript string `json:"projectPreStartHookScript,omitempty"`

	// HubAgentDefaults carries the hub's operational agent_defaults
	// (limits/resources). Applied during provisioning at a tier BELOW the
	// template and inline config and ABOVE this broker's own settings.yaml
	// defaults — deliberately not merged into InlineConfig, which is a
	// top-of-chain slot. Nil when the hub sent none: local dispatch, a
	// file-mode hub, or a hub that predates the field. See design §3.2.3.
	HubAgentDefaults *api.HubAgentDefaults `json:"hubAgentDefaults,omitempty"`

	// TelemetryPolicy is the project's enforced telemetry on/off (a POLICY
	// tier, not a default). When set it becomes opts.TelemetryOverride,
	// applied last at Start, and beats both the agent's config and the
	// requester's SCION_TELEMETRY_ENABLED env flag (decision E6,
	// ptone/scion#4218). Nil = no policy.
	TelemetryPolicy *bool `json:"telemetryPolicy,omitempty"`
}

// GCPIdentityConfig holds GCP identity configuration passed from Hub to Broker.
type GCPIdentityConfig struct {
	MetadataMode string `json:"metadata_mode"`        // "block", "passthrough", "assign"
	SAEmail      string `json:"sa_email,omitempty"`   // Service account email
	ProjectID    string `json:"project_id,omitempty"` // GCP project ID

	// RequireLocalRuntime marks a "passthrough" mode granted by the hub's
	// hub-default or project-default identity rung, which resolves the
	// runtime this agent will use from the broker's own registration data
	// rather than from project-effective settings at dispatch time. When
	// this is set, the broker re-checks the resolved runtime once it knows
	// it (after resolveManagerForOpts) and downgrades passthrough to block
	// itself if that runtime is not a local container runtime — see
	// buildStartContext. Explicit passthrough is never flagged, so its
	// behavior is unaffected. The JSON tag must match
	// hub.RemoteGCPIdentityConfig's field of the same name.
	RequireLocalRuntime bool `json:"require_local_runtime,omitempty"`

	// NativeCloudRun is set by the hub on a create when it decides that the
	// agent's Cloud Run instance runs natively as the assigned account
	// (hub.cloudrun_native_identity). With the experiment on, a Cloud Run
	// "assign" create without it is refused (cloudRunNativeMarked). It is
	// read only on a create: start and restart carry the same decision as
	// the resolved env key SCION_METADATA_NATIVE_CLOUDRUN. native_cloud_run
	// is its wire name in the create request.
	NativeCloudRun bool `json:"native_cloud_run,omitempty"`
}

// CreateAgentResponse is the response for creating an agent.
type CreateAgentResponse struct {
	Agent   *AgentResponse `json:"agent"`
	Created bool           `json:"created"`

	// Reprovisioned is set true ONLY on the branch of handleCreateAgent that
	// actually ran Manager.Reprovision (design §3.4 Amendment A2.2(a)).
	// A broker that predates the reincarnate feature has no field named
	// "reprovision" in its request handling at all, so it silently runs a
	// plain Provision for a request that set Reprovision=true — the hub
	// treats an absent echo on a reprovision dispatch as a failure, which is
	// what keeps that failure mode closed instead of a silent no-op.
	Reprovisioned bool `json:"reprovisioned,omitempty"`

	// HomeReset is set true only when a reprovision that asked for
	// ResetHome succeeded, so the agent's previous home was moved aside and
	// a fresh one composed. A broker that predates the field never sets it.
	HomeReset bool `json:"homeReset,omitempty"`

	// LaunchPending is set true instead of running Manager.Start inline when
	// the broker accepted an async launch (design §3.2, §7 P1b-1): the Hub
	// writes MarkLaunchAccepted and the broker continues in runLaunch. Agent
	// is nil on this branch — the launch is not running yet.
	LaunchPending bool `json:"launchPending,omitempty"`
	// LaunchID echoes the request's LaunchID, so the sending Hub node can
	// confirm this is an answer to its own BeginLaunch before calling
	// MarkLaunchAccepted (design §3.4 dispatchLaunching).
	LaunchID string `json:"launchId,omitempty"`
	// LaunchInstanceID is this broker process's launch-owner identity,
	// generated once at broker start. The Hub stores it as launch_owner.
	LaunchInstanceID string `json:"launchInstanceId,omitempty"`
}

// EnvRequirementsResponse is returned by the broker when GatherEnv is true
// and the merged environment is missing required keys. The broker returns
// HTTP 202 with this payload instead of starting the agent.
type EnvRequirementsResponse struct {
	AgentID      string                       `json:"agentId"`
	Required     []string                     `json:"required"`
	HubHas       []string                     `json:"hubHas"`
	BrokerHas    []string                     `json:"brokerHas"` // Deprecated: always empty; kept for API compatibility
	Needs        []string                     `json:"needs"`
	SecretInfo   map[string]api.SecretKeyInfo `json:"secretInfo,omitempty"`
	Alternatives map[string][]string          `json:"alternatives,omitempty"` // Maps canonical key in Needs to alternative key names from the same any_of group
}

// ============================================================================
// Interaction Types
// ============================================================================

// MessageRequest is the request body for sending a message to an agent.
type MessageRequest struct {
	// Plain text message (legacy field, used for backwards compatibility).
	Message string `json:"message,omitempty"`

	// Structured message (new field, used by default).
	StructuredMessage *messages.StructuredMessage `json:"structured_message,omitempty"`

	// DeliveryText is the fully rendered agent-facing envelope, produced by
	// the hub (Phase 9b). When set, the broker delivers it verbatim and
	// performs no formatting. Takes precedence over StructuredMessage
	// rendering and Message. Phase 13 deletes this field.
	DeliveryText string `json:"delivery_text,omitempty"`

	// Interrupt the harness before sending.
	Interrupt bool `json:"interrupt,omitempty"`

	// ProjectID is the project ID for the target agent (used for message log labels).
	ProjectID string `json:"projectId,omitempty"`

	// MessageID is the hub's persisted message ID, when the hub wants to be
	// told about a buffered delivery that fails after acceptance (#1820).
	MessageID string `json:"message_id,omitempty"`

	// Attachments are the files the broker downloads, verifies and writes
	// into the agent's home before it delivers the text (ptone/scion#4596).
	// An entry without URL is reported to the agent as not delivered.
	Attachments []messages.WireAttachment `json:"attachments,omitempty"`

	// AttachmentRetentionDays is how long the agent's inbox keeps delivered
	// attachments (messaging.attachment_inbox_retention_days); the broker
	// prunes older ones after a write. 0 means the default.
	AttachmentRetentionDays int `json:"attachment_retention_days,omitempty"`
}

// UnmarshalJSON implements custom unmarshaling to support the legacy
// snake_case project_id field alongside the canonical projectId.
func (r *MessageRequest) UnmarshalJSON(data []byte) error {
	type Alias MessageRequest
	aux := &struct {
		LegacyProjID string `json:"project_id"`
		*Alias
	}{
		Alias: (*Alias)(r),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if r.ProjectID == "" && aux.LegacyProjID != "" {
		r.ProjectID = aux.LegacyProjID
	}
	return nil
}

// MarshalJSON implements custom marshaling to support the legacy snake_case
// project_id field alongside the canonical projectId.
func (r MessageRequest) MarshalJSON() ([]byte, error) {
	type Alias MessageRequest
	return json.Marshal(&struct {
		Alias
		LegacyProjID string `json:"project_id,omitempty"`
	}{
		Alias:        Alias(r),
		LegacyProjID: r.ProjectID,
	})
}

// ExecRequest is the request body for executing a command in an agent.
type ExecRequest struct {
	Command []string `json:"command"`
	Timeout int      `json:"timeout,omitempty"` // Timeout in seconds
}

// ResetAuthRequest is the request body for resetting auth on a running agent.
type ResetAuthRequest struct {
	Token string `json:"token"`
	// TransportToken, when set, is a fresh hub-minted transport token
	// (IAP / Cloud Run invoker). It is written to the agent's transport
	// token file alongside the agent token, so a reset also recovers an
	// agent whose transport token has expired.
	TransportToken string `json:"transportToken,omitempty"`
}

// ResetAuthResponse is the response for auth reset.
type ResetAuthResponse struct {
	Message string `json:"message"`
}

// ExecResponse is the response for command execution.
type ExecResponse struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exitCode"`
}

// StatsResponse contains resource usage statistics for an agent.
type StatsResponse struct {
	CPUUsagePercent  float64 `json:"cpuUsagePercent"`
	MemoryUsageBytes int64   `json:"memoryUsageBytes"`
	MemoryLimitBytes int64   `json:"memoryLimitBytes,omitempty"`
	NetworkRxBytes   int64   `json:"networkRxBytes,omitempty"`
	NetworkTxBytes   int64   `json:"networkTxBytes,omitempty"`
}

// ============================================================================
// Conversion Functions
// ============================================================================

// effectiveBrokerBuild is the broker build echoed with info: this
// broker's version.Short() when the start that produced info resolved the
// agent's configuration (info.ConfigResolved, set only by agent Start's
// resolving return paths), else "". A start that found the agent already
// running, and every list or get entry, carry no brokerBuild and so no
// effective-only field: the hub records nothing for them (WP1 slice 3
// addendum v14 section 5).
func effectiveBrokerBuild(info api.AgentInfo) string {
	if !info.ConfigResolved {
		return ""
	}
	return version.Short()
}

// effectiveKubernetesIdentity echoes the resolved Kubernetes pod identity
// only when the start that produced info resolved the agent's configuration
// (matching effectiveBrokerBuild: omitted on already-running and list responses).
func effectiveKubernetesIdentity(info api.AgentInfo) *api.AgentKubernetesIdentity {
	if !info.ConfigResolved {
		return nil
	}
	return info.KubernetesIdentity.Clone()
}

// AgentInfoToResponse converts an api.AgentInfo to an AgentResponse.
func AgentInfoToResponse(info api.AgentInfo) AgentResponse {
	phase := info.Phase
	activity := info.Activity

	// When Phase/Activity are present (new structured path), derive status
	// via DisplayStatus for backward compatibility.
	// When absent (legacy), fall back to container-status-based mapping.
	var status string
	if phase != "" {
		as := state.AgentState{
			Phase:    state.Phase(phase),
			Activity: state.Activity(activity),
		}
		status = as.DisplayStatus()
	} else if info.Phase != "" {
		// Phase already set on info, use it
		phase = info.Phase
		status = info.Phase
	} else {
		// Legacy fallback: derive phase from ContainerStatus for runtimes
		// that don't populate Phase directly. All current runtimes populate
		// Phase as of #1257, but this remains for backward compatibility.
		switch {
		case info.ContainerStatus == "":
			phase = string(state.PhaseCreated)
			status = string(state.PhaseCreated)
		case containsAny(info.ContainerStatus, "up", "running"):
			phase = string(state.PhaseRunning)
			status = string(state.PhaseRunning)
		case containsAny(info.ContainerStatus, "created"):
			phase = string(state.PhaseProvisioning)
			status = string(state.PhaseProvisioning)
		case containsAny(info.ContainerStatus, "exited", "stopped"):
			phase = string(state.PhaseStopped)
			status = string(state.PhaseStopped)
		default:
			status = info.ContainerStatus
		}
	}

	resp := AgentResponse{
		ID:                    info.ID,
		Slug:                  info.Slug,
		ContainerID:           info.ContainerID,
		RunID:                 info.RunID,
		Name:                  info.Name,
		Template:              info.Template,
		HarnessConfig:         info.HarnessConfig,
		HarnessConfigRevision: info.HarnessConfigRevision,
		HarnessConfigSource:   info.HarnessConfigSource,
		HarnessAuth:           info.HarnessAuth,
		TemplateHash:          info.TemplateHash,
		Harness:               info.Harness,
		Model:                 info.Model,
		BrokerBuild:           effectiveBrokerBuild(info),
		MaxTurns:              info.EffectiveMaxTurns,
		MaxModelCalls:         info.EffectiveMaxModelCalls,
		MaxDuration:           info.EffectiveMaxDuration,
		RunDeadline:           info.EffectiveRunDeadline,
		LimitsClampedBy:       append([]string(nil), info.LimitsClampedBy...),
		KubernetesIdentity:    effectiveKubernetesIdentity(info),
		Image:                 info.Image,
		RuntimeType:           info.Runtime,
		Profile:               info.Profile,
		ProjectID:             info.ProjectID,
		Status:                status,
		Phase:                 phase,
		Activity:              activity,
		ContainerStatus:       info.ContainerStatus,
		RuntimeState:          info.RuntimeState,
		Labels:                info.Labels,
		CreatedAt:             info.Created,
		Ready:                 phase == string(state.PhaseRunning),
		WorkspacePlacement:    info.WorkspacePlacement,
		ResolvedImageDigest:   info.ResolvedImageDigest,
	}
	if len(info.HubOnlyEnvWarnings) > 0 || len(info.RelayedWarnings) > 0 {
		resp.Warnings = append(append([]string(nil), info.HubOnlyEnvWarnings...), info.RelayedWarnings...)
	}

	if info.Template != "" || info.Image != "" {
		resp.Config = &AgentConfig{
			Template: info.Template,
			Image:    info.Image,
		}
	}

	if info.ContainerID != "" {
		resp.Runtime = &AgentRuntime{
			ContainerID: info.ContainerID,
		}
	}

	return resp
}

// containsAny is used by the legacy ContainerStatus-to-Phase fallback.
// It checks if s contains any of the substrings (case-insensitive).
func containsAny(s string, substrs ...string) bool {
	s = strings.ToLower(s)
	for _, sub := range substrs {
		if strings.Contains(s, strings.ToLower(sub)) {
			return true
		}
	}
	return false
}
