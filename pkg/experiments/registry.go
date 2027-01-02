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

// Package experiments declares the hub-wide experiments (feature flags)
// registry. It has no dependency on pkg/hub, so a future broker or CLI
// design can import it directly.
package experiments

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"sync"
	"time"
)

// Layer identifies which part of the system an experiment gates.
type Layer string

const (
	// LayerWeb gates web UI code via isFeatureEnabled().
	LayerWeb Layer = "web"
	// LayerServer gates hub server code via Server.experimentEnabled().
	LayerServer Layer = "server"
)

// Stage is a cosmetic lifecycle badge shown in the Experiments tab. It has
// no behavioural effect.
type Stage string

const (
	StageAlpha Stage = "alpha"
	StageBeta  Stage = "beta"
)

// validStages is the exhaustive set of Stage values NewRegistry accepts.
var validStages = map[Stage]bool{StageAlpha: true, StageBeta: true}

// NamePattern is the required shape of an experiment name, e.g.
// "web.agent_edit" or "hub.foo.bar". pkg/config/opsettings uses the
// same pattern in its JSON schema for the "experiments" section, and pkg/hub
// uses ValidName to apply the identical rule to admin PUT payloads.
const NamePattern = `^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`

var namePatternRe = regexp.MustCompile(NamePattern)

// ValidName reports whether name matches NamePattern.
func ValidName(name string) bool { return namePatternRe.MatchString(name) }

// reviewByLayout is the required YYYY-MM-DD shape of Experiment.ReviewBy.
const reviewByLayout = "2006-01-02"

// Experiment describes one hub-wide feature flag.
type Experiment struct {
	// Name is the stable identifier, e.g. "web.agent_edit". It must
	// match NamePattern. "web." is the convention for UI-only gates, "hub."
	// for anything that gates server behaviour (Layers is the source of
	// truth; the prefix is only a readability aid).
	Name string
	// Title is a short UI label, e.g. "Edit agent".
	Title string
	// Description is one or two sentences shown in the Experiments tab.
	Description string
	// Default is the value used when no admin override exists.
	Default bool
	// Layers lists which parts of the system this experiment gates.
	Layers []Layer
	// Stage is a cosmetic lifecycle badge; not behavioural.
	Stage Stage
	// Issue is the tracking issue, e.g. "ptone/scion#1662".
	Issue string
	// Owner is the team or handle responsible for graduating or removing it.
	Owner string
	// ReviewBy is a YYYY-MM-DD date; after it passes the tab shows "review
	// overdue".
	ReviewBy string
}

// HasLayer reports whether the experiment gates the given layer.
func (e Experiment) HasLayer(l Layer) bool {
	for _, layer := range e.Layers {
		if layer == l {
			return true
		}
	}
	return false
}

// ReviewOverdue reports whether now is strictly after the ReviewBy day: the
// tab shows "review overdue" starting the day after ReviewBy, not during
// ReviewBy itself. ReviewBy's layout is validated by NewRegistry; an
// unparsable value (only reachable by bypassing that validation) is treated
// as not overdue rather than panicking.
//
// The day boundary is UTC midnight regardless of now's Location: time.Parse
// yields ReviewBy at 00:00 UTC and the comparison is between instants, so
// the result depends only on the instant and hub replicas with different
// TZ settings agree.
func (e Experiment) ReviewOverdue(now time.Time) bool {
	t, err := time.Parse(reviewByLayout, e.ReviewBy)
	if err != nil {
		return false
	}
	return !now.Before(t.AddDate(0, 0, 1))
}

// K8sNFSHome gates the persistent NFS agent home on the Kubernetes runtime.
// The hub resolves it at each agent dispatch and sends it to the broker,
// which uses an NFS home only when it is on.
const K8sNFSHome = "hub.k8s_nfs_home"

// CloudRunNativeIdentity gates running each Cloud Run instance as the GCP
// identity the hub resolved for its agent, instead of the runtime's one
// configured service account. The hub resolves it at each agent dispatch
// and sends it to the broker, which reads it only from the dispatch
// (HubAgentDefaults). While it is off, Cloud Run instances are created
// exactly as before.
const CloudRunNativeIdentity = "hub.cloudrun_native_identity"

// CloudRunEphemeralAgents gates ephemeral persistence for Cloud Run agents
// (ptone/scion#7780): the hub refuses an ephemeral create while it is off,
// and sends its state with each dispatch so the broker refuses an ephemeral
// start while it is off. Persistent agents are unchanged either way.
const CloudRunEphemeralAgents = "hub.cloudrun_ephemeral_agents"

// BrokerLayoutRepair gates automatic launch-time repair of Runtime Broker
// on-disk layout state (ptone/scion#11151, ptone/scion#11152): tightening
// proven user-private group-writable private-state directories (g-w) and
// migrating retired regular-file .scion project markers to broker-workspaces
// records. Default on; the hub includes it in HubAgentDefaults.Experiments
// when enabled. While off, brokers remain read-only and refuse launches on
// affected projects with a message naming this experiment.
const BrokerLayoutRepair = "broker.layout_repair"

// UATSecretReadSelector gates the opt-in project:secret_read UAT selector
// (ptone/scion#11442): while enabled, project owners/admins can mint
// project-bounded UATs carrying project:secret_read so those tokens can create
// and reincarnate full agents. While off, minting project:secret_read is
// refused as an invalid scope, /api/v1/auth/scopes omits it, and ValidateToken
// strips project.secret_read from live token ceilings. Turning it off does not
// retroactively strip delegation edges of agents already created while it was on.
const UATSecretReadSelector = "hub.uat_secret_read_selector"

// DockerSandboxRuntime gates the docker-sandbox runtime
// (GoogleCloudPlatform/scion#6699): agents run in Docker Sandboxes microVMs
// through the local sbx CLI. Default off; the hub sends its state with each
// dispatch, and a Runtime Broker refuses to start an agent on a
// docker-sandbox runtime while it is off.
const DockerSandboxRuntime = "broker.docker_sandbox_runtime"

// K8sOCIImageVolumes gates operator-supplied OCI mounts on each agent start.
const K8sOCIImageVolumes = "broker.k8s_oci_image_volumes"

// K8sWorkloadIdentitySetup gates the hub's Workload Identity setup for the
// GCP service accounts it mints (ptone/scion#3329 phase 5): at mint, the hub
// grants roles/iam.workloadIdentityUser on the new account to the
// conventional Kubernetes ServiceAccount of every Kubernetes runtime target
// that reports a Workload Identity pool. The hub checks it; Runtime Brokers
// report their pools whether it is on or off. While it is off, minting is
// exactly as before.
const K8sWorkloadIdentitySetup = "hub.k8s_workload_identity_setup"

// FlatCloudRunTarget gates the flat Cloud Run runtime target (runtime target
// type "cloudrun"): with it off, the hub refuses a new flat registration whose
// target type is cloudrun and agent create on a flat Runtime Broker whose
// stored target type is cloudrun
// (.design/flat-runtime-brokers/p5-cloudrun-amendment.md, CR5). An existing
// cloudrun row still re-registers, so turning it off stops new agents
// without stranding the row. It is enforced in hub server code and is not
// dispatched to agents. It may not leave alpha or become default-on until
// agent secrets are delivered by a means other than plain Cloud Run
// instance environment variables (ptone/scion#7309).
const FlatCloudRunTarget = "hub.flat_cloudrun_target"

// ConduitDeliver gates message delivery over an agent's Conduit session (the
// deliver-message control route; ptone/scion#7353,
// .design/conduit/v2.22-deliver-message.md). It requires hub.conduit: the
// hub enforces both, on its broker-facing /deliver endpoint and when it
// tells brokers and agents at launch. An agent launched with it registers
// the route; its broker then sends that agent's deliveries through the hub
// instead of runtime exec (Cloud Run agents in this phase). An agent started
// before it was turned on keeps using exec until it restarts.
const ConduitDeliver = "hub.conduit_deliver"

// ExecSchedules gates exec-only schedules (ptone/scion#7818, design D8): a
// scheduled command run in the target agent's container over its Conduit
// session (the exec-start and exec-status control routes,
// .design/conduit/exec-control-routes.md). It requires hub.conduit: the hub
// sends it to agents at launch only while conduit is served, and an agent
// launched with it registers the two routes. The hub checks both flags when
// an exec schedule or event is created, updated or resumed and again when it
// fires (a fire with either off is skipped); turning either off stops new
// runs but not the outcome recovery of runs already started (ptone/scion#7883),
// and the web UI shows the exec authoring option only while it is on.
const ExecSchedules = "hub.exec_schedules"

// ExecContainers gates user-specified execution containers (ptone/scion#8812):
// creating shell-harness agents and registering/reading a user's default
// execution container. While it is off, shell-agent creation returns 400
// (experiment_disabled), GET/PUT /api/v1/users/me/exec-container return 404,
// and ResolveExecContainer returns unconfigured. DELETE stays ungated so a
// user can always clear their registration, and the reserved "shell" harness
// config name and shell-agent security protections apply unconditionally.
const ExecContainers = "hub.exec_containers"

// CommandRequests gates human-approved command execution on a user's execution
// container (ptone/scion#9278). Requires hub.exec_containers and hub.conduit:
// the hub sends it to agents at launch only while conduit is served, and
// shell-harness containers launched with it register the exec-start and
// exec-status control routes (LLM agents never gain exec routes from this
// flag). While it is off, command-request send, card, approval, and agent
// routes are refused or answer 404, and new command-run dispatches are
// refused; in-flight runs and the sweeper continue recording outcomes.
const CommandRequests = "hub.command_requests"

// AgentPolicyLimitCeilings gates Hub-level run-limit ceilings (ptone/scion#9371):
// Hub agent_limits operational settings enforcement, fail-fast validation on
// Hub creates, wire LimitCeilings on agent dispatches, broker clamping, and
// effective-limit echo. While it is off, ceilings are not enforced and
// LimitCeilings is omitted from dispatches.
const AgentPolicyLimitCeilings = "agent_policy.limit_ceilings"

// AgentPolicyDurationBackstop gates the broker-side max_duration backstop
// (ptone/scion#9372): stamping an immutable run deadline (scion.dev/run-deadline)
// on launched runtimes (plus spec.activeDeadlineSeconds on Kubernetes) and
// echoing RunDeadline in EffectiveConfig when an agent has a positive effective
// max_duration. While it is off, new launches are not stamped; the broker's
// periodic sweeper still enforces any already-stamped run so active deadlines
// survive broker restarts and flag toggles.
const AgentPolicyDurationBackstop = "agent_policy.duration_backstop"

// ViewAsMember gates the "View as member" session toggle for hub admins
// (ptone/scion#8648). The hub checks it when a session enters the mode;
// existing sessions in the mode remain honoured and exit stays available
// even while it is off.
const ViewAsMember = "hub.view_as_member"

// AgentPolicyTelemetryEnforcement gates Hub-level operator telemetry
// enforcement (telemetry.enforced in opsettings; ptone/scion#9370). While off,
// setting telemetry.enforced=true is refused and telemetry dispatch and
// project settings behave identically to when enforcement is not configured.
const AgentPolicyTelemetryEnforcement = "agent_policy.telemetry_enforcement"

// Desktops gates Project Desktops (ptone/scion#12795): project-scoped Linux
// desktops with authenticated Hub viewer streams, flat Runtime Broker workload
// opt-in, and server-side exclusive operator handoff. Default off.
const Desktops = "hub.desktops"

// DesktopsBrokerBudget gates ledger-backed shared CPU/memory admission for
// desktops on a mixed Runtime Broker (one with a desktopBudget broker
// setting; ptone/scion#12807). Default off. While off, a broker with a
// configured desktopBudget refuses new desktop placement (503
// desktop_budget_admission_disabled) rather than admitting desktops next to
// agents that are not yet charged against the same budget; brokers without
// a desktopBudget keep their slot-count admission either way.
const DesktopsBrokerBudget = "hub.desktops_broker_budget"

// ProjectSSHKey gates project-scoped SSH git keys: the project SSH key and
// known_hosts management API endpoints (/api/v1/projects/{id}/git/ssh-key,
// /git/ssh-known-hosts, /git/ssh-known-hosts/scan) and Hub-side SSH git
// operations using a project key (ptone/scion#1421). While off, the new
// endpoints answer 404 and SSH remotes remain refused.
const ProjectSSHKey = "git.project_ssh_key"

// ProjectTemplateBundles gates portable project template bundle export and
// import (ptone/scion#1174): while it is off, the project export and import
// endpoints answer 404 (experiment_disabled).
const ProjectTemplateBundles = "project.template_bundles"

// ProjectTemplateOverrides gates project-level per-template overrides for
// harnessConfig, model, and thinkingLevel (ptone/scion#7880). While off,
// project settings responses omit templateOverrides, PUT refuses changes to
// templateOverrides with 412 experiment_disabled, and deriveAgentConfig skips
// the per-template override rung.
const ProjectTemplateOverrides = "hub.project_template_overrides"

// ProjectApplications gates Scion Applications (ptone/scion#11027, P8 follow-on
// to ptone/scion#1174): binding a project to a git-versioned application with
// read-only snapshot mounts and app-managed resources. Handlers also require
// project.template_bundles. While off, app endpoints answer 404 and agent
// dispatch sends no app snapshot; turning it off after use leaves existing
// bindings and managed_by markers inert until re-enabled.
const ProjectApplications = "project.applications"

// WorkspaceMigration gates in-place migration of a hub-managed shared-workspace
// project to clone-per-agent (ptone/scion#10857): while it is off, the
// workspace-migration routes answer 404 (experiment_disabled) and the web UI
// hides the migration entry point.
const WorkspaceMigration = "hub.workspace_migration"

// AttachmentArtifacts gates storing web-chat attachments as message-scoped
// artifacts (ptone/scion#4595): while it is on, POST /api/v1/chat/attachments
// stores each file through the artifact service, which must be installed
// with its settings section enabled. The hub
// checks it on every upload. Attachments stored while it was on stay
// readable after it is turned off. Its compiled default is on; uploads
// still require the artifact service to be ready (attachmentArtifactsReady).
const AttachmentArtifacts = "hub.attachment_artifacts"

// LargeUploads gates resumable chunked web uploads (ptone/scion#8654) for chat
// attachments and project workspace / shared-dir files: the .../uploads routes
// answer 404 experiment_disabled while off, and the web UI keeps single-request
// uploads. Sessions in flight when it is turned off stop at their next request
// and are swept; files already completed are unaffected.
const LargeUploads = "hub.large_uploads"

// Decisions gates agent decision prompts, cards, routes, pages, CLI listing
// and coalesced bell notifications (ptone/scion#7514, ptone/scion#8223):
// agent sends carrying decisions (refused with experiment_disabled while off),
// the hub's decision, answer, agent, project and profile decision routes (404
// while off), the decision fields of chat history, the coalesced
// decisions_waiting bell notification, and the decision cards, Decisions pages
// and preference card in the web UI. Stored decisions and answers are kept
// while it is off, and the markdown fallback in each prompt's text stays
// readable.
const Decisions = "web.decisions"

// InboxDashboard gates the top-level Inbox dashboard (ptone/scion#8962):
// GET /api/v1/users/me/inbox/summary (404 while off) and user.*.inbox SSE
// invalidation hints (LayerServer), plus the Profile Inbox page, nav badges,
// and bell discovery link in the web UI (LayerWeb).
const InboxDashboard = "web.inbox_dashboard"

// ChatRetention gates hub-wide chat message retention: the
// chat_retention operational-settings section and its admin API (404 while
// off), the chat-retention sweeper, which purges nothing while it is off,
// and the history "retention" marker. It has both layers: the hub checks it
// in the settings handlers, the sweeper and the history handler; the web
// layer only shows the settings panel and the history divider. When no
// chat_retention section is stored, it defaults to enabled with a 90-day
// message window and 30-day deleted-conversation grace; deployments can
// override the window or disable the sweep via PUT /api/v1/admin/chat-retention.
const ChatRetention = "hub.chat_retention"

// DecisionRetention gates opt-in retention purge for settled decisions
// (ptone/scion#8984): the decision_retention operational-settings section and
// its admin API (404 while off), the decision-retention sweeper, which purges
// nothing while it is off, and the admin panel and Made retention notice in
// the web UI. Turning it on deletes nothing until an admin also enables the
// sweep and sets a retention window (minimum 30 days).
const DecisionRetention = "hub.decision_retention"

// ConversationWatch gates the long-poll conversation watch endpoint
// (GET /api/v1/conversations/{id}/watch; ptone/scion#8136). While off, the
// route answers 404; sequence allocation and backfill remain active.
const ConversationWatch = "hub.conversation_watch"

// ConversationLifecycle gates conversation delete, archive, unarchive, and
// bulk lifecycle cleanup (ptone/scion#9841). While off, lifecycle routes
// answer 404.
const ConversationLifecycle = "hub.conversation_lifecycle"

// ChatReactions gates semantic emoji reactions on native chat messages
// (ptone/scion#1039). It has both layers: the hub enforces it on the
// reaction routes, read enrichment, and agent notice minting; the web
// layer hides reaction chips and picker affordances while it is off.
const ChatReactions = "web.chat_reactions"

// SCMMultiProvider gates multi-provider SCM support (GitLab, Azure DevOps,
// Bitbucket) in the Hub (ptone/scion#1421): default-allowing their SaaS web
// hosts in CheckHubImportSource, routing their import URLs through the
// scmfetch.Registry with provider-scoped credentials, and resolving
// per-provider git HTTPS credentials (GITLAB_TOKEN, AZURE_DEVOPS_EXT_PAT,
// BITBUCKET_TOKEN, or provider convention keys) for Hub-side shared-workspace
// clone and pull. While on, a project GITHUB_TOKEN is not offered to non-GitHub
// remotes, self-hosted/non-SaaS hosts outside the built-in table (other than a
// configured GHES host) get no token, and in-container git still uses
// GITHUB_TOKEN. While off, only GitHub is default-allowed and routed through
// the SCM fetcher, and git credential resolution stays unchanged.
const SCMMultiProvider = "scm.multi_provider"

// PortView gates the page view mode of the agent port proxy
// (ptone/scion#5569): a user who opens an exposed port's link from the hub
// is sent to a short-lived page link under /api/v1/portview/, through
// which the page's relative scripts, styles, images, requests and
// WebSockets load. While it is off, the port link behaves as before and
// /api/v1/portview/ answers 404.
const PortView = "hub.port_view"

// AgentEdit gates what the web Edit agent page (/agents/{id}/edit) adds
// beyond the retired Configure page: the grouping of its fields by when an
// edit applies, and the summary strip counting them. The page itself, and
// the Edit button on the agent page, are always available. It is web-only:
// the hub's config PATCH accepts edits of agents with no container whether
// or not it is on.
const AgentEdit = "web.agent_edit"

// AgentEditHeld gates held config edits (ptone/scion#3976, #3978): while it is
// on, a config edit of an agent with a live or transitional container is kept
// as the agent's pending config and applied at its next start, a
// provision-rendered or principal (T2/T3) key is kept pending until
// reincarnation, an edit a start does not bring into effect (a clear or
// removal the broker does not apply at start, and the whole key of a
// collection edit with such a part) stays pending until reincarnation applies
// pending edits, and DELETE /api/v1/agents/{id}/pending-config discards
// pending edits. While it is off the hub refuses a config edit of such an
// agent, as before, applies no stored pending config and returns none, and
// clears it at the agent's next start, config edit, or reincarnation, so a
// stale pending value cannot later override a newer one. It has its own
// switch separate from the Edit page experiment (AgentEdit); the web layer
// only mirrors the hub's check.
const AgentEditHeld = "hub.agent_edit_held"

// AgentDelegation gates agent delegation (.design/agent-delegation.md §10):
// the grant issuance and credential exchange routes, the delegated
// credential middleware arm, and the delegated decision procedure. While it
// is off, issuance and exchange answer 404 and every delegated credential is
// refused. Turning it off suspends stored grants; it does not revoke them.
const AgentDelegation = "hub.agent_delegation"

// FederationProjectVisitors gates project access for users of trusted
// external issuers (ptone/scion#4603). It has both layers: the web layer
// shows the project Visitors tab and the per-issuer visitor access switch,
// and the server layer gates the hub behaviour below. While it is off, a
// verified federated user token always yields the same federated user identity as
// before; while it is on, a token whose (issuer, subject) is linked to an
// active federated account yields that account's visitor identity. It also
// gates POST /api/v1/auth/federation-token (404 while off), where this
// hub's own users obtain user access credentials for peer hubs, and the
// acceptance of user access credentials from peer hub issuers with
// accept_user_tokens (refused while off; agent tokens from those issuers are
// unaffected).
const FederationProjectVisitors = "federation.project_visitors"

// AgentPlugins gates native install of Agent Plugins 1.0.0 bundles declared
// in a template's agent_plugins. The hub sends it to the broker at each
// dispatch; outside broker mode the settings key local_experiments decides.
// It is checked at provisioning and at every start, so turning it off
// removes Scion-installed plugins at the next start.
const AgentPlugins = "hub.agent_plugins"

// MessageDeliveryStatus gates GET /api/v1/messages/{id}/delivery and
// `scion message status` (ptone/scion#10318, #4484).
const MessageDeliveryStatus = "hub.message_delivery_status"

// ProfileDisplayName gates the Display name field in Profile > Settings
// (ptone/scion#11176). It is web-only and presentation-only: Hub validation,
// auditing, and live-row freshness apply unconditionally.
const ProfileDisplayName = "web.profile_display_name"

// TerminalKeyBar gates the on-screen touch key bar below the terminal pane on
// touch-primary devices (ptone/scion#9338). It is web-only and
// presentation-only: the hub is unaffected whether or not it is on.
const TerminalKeyBar = "web.terminal_key_bar"

// SecretRotation gates opt-in Hub server keyring configuration
// (server.keyring_file, ptone/scion#1530): a hub configured with a keyring
// file refuses to start while it is off. For the keyring it is checked once
// at startup (the keyring is loaded once, before any listener opens);
// turning it off later changes nothing there until the next restart. The
// admin key status endpoint (GET /api/v1/admin/keys/status) checks it on
// every request (requireExperiment), so the endpoint answers 404 as soon as
// it is off. Readers of persisted
// keyring-format data must never depend on it. The design names it
// "server.secret-rotation"; NamePattern allows no hyphen.
const SecretRotation = "server.secret_rotation"

// ContentHashV2 gates the content hash the hub records for template and
// harness-config commits (ptone/scion#5658): while it is on (the default),
// commits record transfer.ComputeContentHashV2 (paths, normalised modes and
// file hashes); while it is off, transfer.ComputeContentHashV1 (file hashes
// only). The hub checks it at every commit, so toggling needs no restart. Rows
// keep the version they were last committed with, and the commit
// compare-and-swap is a strict equality on the stored value, so mixed rows are
// safe in both directions. Skill hashes do not follow it (see
// SkillContentHashV2). Brokers and CLIs do not read it: their cache keys and
// sync checks do not depend on the hash version.
// While it is off, a rename-only or chmod-only re-upload is not visible to
// the expected-hash check (the behaviour before ptone/scion#5658). Operators
// with CLIs or agent images older than the release that added it can disable
// this experiment until those clients are upgraded; ptone/scion#5995 removes
// the gate.
const ContentHashV2 = "hub.content_hash_v2"

// LifecycleEvents gates the agent lifecycle event pipeline (WP1): with it
// on, every authoritative agent-row write records versioned
// agent.lifecycle events in a transactional outbox, which the hub delivers
// to the Cloud Logging log scion-analytics. It takes effect only with a
// pinned hub ID and a configured sink; the state is exported as
// lifecycle_observer_state. Turning it off stops new events; pending rows
// are still delivered.
const LifecycleEvents = "hub.lifecycle_events"

// LifecycleTriggers gates the built-in agent_lifecycle trigger source
// (ptone/scion#8606). Requires hub.triggers and a stable hub ID (pinned
// server.hub.hub_id or single-process SQLite). With it on, the lifecycle
// outbox drainer tees staged transitions into the trigger event inbox (and
// runs with a discard sink when no telemetry sink is configured). Turning it
// off removes the tee on the next reconcile while pending rows still drain to
// any configured telemetry sink.
const LifecycleTriggers = "hub.lifecycle_triggers"

// SkillContentHashV2 gates the skill content hash v2 transition
// (ptone/scion#5935). Skill hash v2 is transfer.ComputeContentHashV2 over a
// skill's files (paths, normalised modes and per-file hashes); v1
// (transfer.ComputeContentHashV1, file hashes only) stays the recorded
// skill_versions.content_hash and the contentHash field of every response,
// because brokers before ptone/scion#5935 verify an installed bundle by
// recomputing v1 and existing registry pins hold v1. v2 is never stored: it
// is derived from a version's immutable file list. While it is on, the hub
// adds contentHashV2 to skill resolve and skill version responses, accepts a
// v2 value wherever it accepts a skill content hash ("@sha256:" version
// lookup and pinned-registry trust; v1 is tried first). For a federated
// skill, at every trust level, it recomputes v1 and v2 from the registry's
// file list (paths, per-file hashes, modes) and fails closed when the
// claimed contentHash or a claimed contentHashV2 disagrees, and it sends
// only its own recomputed v2. A pinned registry must list a hash for every
// file and its pin must equal the recomputed v1 or v2; a skill that has no
// contentHash and cannot be recomputed fails at every trust level; a
// trusted registry that lists no per-file hashes but does send a
// contentHash is accepted without contentHashV2 (the broker still verifies
// v1). While it is off the API is unchanged and a claimed v1 that
// disagrees with the files is only logged. Brokers verify contentHashV2 when a
// response carries it and do not read the experiment. ptone/scion#5995 makes
// it the default and removes the gate.
const SkillContentHashV2 = "hub.skill_content_hash_v2"

// TemplateConfigValidation gates schema validation of template agent config
// files (scion-agent.{yaml,yml,json}) on template commits and imports
// (ptone/scion#7579). While it is off, invalid agent configs are logged as
// warnings and still accepted (except the unconditional welcome auth_selectedType
// refusal). While it is on, commits introducing an invalid agent config are
// refused with HTTP 422 (code invalid_agent_config).
const TemplateConfigValidation = "hub.template_config_validation"

// TemplateDriftWarning gates the Hub-side template drift check at agent
// creation (ptone/scion#8495). While it is on, creating an agent from a
// GitHub-sourced template whose source repository matches the project's
// workspace repository compares the template folder's git tree SHA at the
// template's recorded source_commit against its source branch (cached, 2s
// budget, fail-open) and appends an advisory warning to CreateAgentResponse
// when the folder has changed. While it is off, no outbound GitHub calls are
// made from the agent-create path.
const TemplateDriftWarning = "hub.template_drift_warning"

// ArtifactManageAccess gates the Manage access button and dialog on the
// artifact page (ptone/scion#7107). It is web-only: the dialog calls the
// existing grant, link and expiry routes, which decide every change the
// same way whether or not it is on.
const ArtifactManageAccess = "web.artifact_manage_access"

// ArtifactArchive gates the zip download of an artifact version's files
// (ptone/scion#7106): GET|HEAD /api/v1/artifacts/{id}/versions/{seq}/archive
// and the archive field of a version response, which the Files tab's
// Download all button follows. The hub checks it in the artifact service
// through FeatureGate (artifacts.FeatureArchive); while it is off the route
// answers 404 and the field is left out.
const ArtifactArchive = "hub.artifact_archive"

// ArtifactsOpenReviewCheck gates the open-review check on artifact
// publishes (ptone/scion#6849): review tabs report that they are open, and
// a publish that would overtake an open review is refused with 409
// review_open unless it is forced. While it is off the review-session routes
// answer 404 and publishing behaves exactly as before.
const ArtifactsOpenReviewCheck = "hub.artifacts_open_review_check"

// ArtifactsReviewDrafts gates durable per-reviewer draft reviews on the hub
// (ptone/scion#7116, ptone/scion#8470, ptone/scion#8475): GET, PUT and DELETE
// /api/v1/artifacts/{id}/review-draft and the web editor's autosave and
// resume UI. While it is off the review-draft routes answer 404 and reviewing
// behaves as before; the 30-day TTL and lost-access/deleted-principal reapers
// still run.
const ArtifactsReviewDrafts = "hub.artifacts_review_drafts"

// ArtifactsTransfer gates steward transfer of artifact ownership to another
// agent (ptone/scion#9337): POST /api/v1/artifacts/{id}/transfer,
// GET /api/v1/artifacts/{id}/transfer-targets, and ArtifactResponse.canTransfer.
// While it is off, both routes answer 404 and canTransfer is false.
const ArtifactsTransfer = "hub.artifacts_transfer"

// ArtifactsReviewRequests gates durable artifact review requests
// (ptone/scion#9296, ptone/scion#9306): POST /api/v1/artifacts/{id}/review-requests,
// POST /api/v1/artifacts/{id}/review-request/dismiss, the reviewState.requestedOfMe
// response field, the reviewRequested list field, and the requested=1 /
// is:requested list filters. While it is off the review-request routes answer
// 404, request fields are absent, and the requested filters match nothing.
const ArtifactsReviewRequests = "hub.artifacts_review_requests"

// ArtifactsReviewMentions gates @mentions in artifact review comments
// (ptone/scion#5114): in-dialog mention autocomplete, comment-only mention
// extraction on review finalize, and mention notifications to readable users
// and agents. While it is off, mention autocomplete is hidden and finalize
// does not dispatch mention notifications.
const ArtifactsReviewMentions = "hub.artifacts_review_mentions"

// ArtifactsHTMLReviews gates interactive reviewer discussions on HTML
// artifacts (ptone/scion#11659): the /html-discussion API and SSE stream,
// the web HTML review shell and iframe bridge, owner notices, CLI --html
// comments/replies, and HTML review guidance in the scion-artifacts skill.
// Requires hub.artifacts. While it is off, HTML discussion routes answer 404,
// the web HTML review controls are hidden, and skill guides are omitted.
const ArtifactsHTMLReviews = "hub.artifacts_html_reviews"

// ArtifactsApps gates interactive artifact apps (ptone/scion#12159):
// explicit app opt-in on HTML artifact finalize, /api/v1/artifacts/{id}/app/*
// routes, private viewer-to-owner typed action requests and responses, and
// the web app shell. Independent of hub.artifacts_html_reviews. While it is
// off, app routes answer 404 and app execution/dispatch is disabled while
// expiry and retention sweeps continue running.
const ArtifactsApps = "hub.artifacts_apps"

// ArtifactBuildPacks gates dual-scope (Hub-wide and project-private) portable
// HTML artifact build-pack catalogs (ptone/scion#13231): admin validate,
// install, retire, and export routes, read-only project consumer list/source
// routes, admin UI, and read-only agent CLI commands. Independent of
// hub.artifacts_html_reviews and hub.artifacts_apps. While off, all build-pack
// routes answer 404 and UI surfaces are hidden while stored rows remain intact.
const ArtifactBuildPacks = "hub.artifact_build_packs"

// APIRateLimits gates synchronous Hub-wide and per-project HTTP API request
// rate limiting on /api/v1/* (ptone/scion#302, ptone/scion#13348). While off,
// the API rate-limit middleware is a single boolean no-op and all API
// responses remain byte-for-byte unchanged.
const APIRateLimits = "hub.api_rate_limits"

// ArtifactsLiveRefresh gates live version detection and safe in-place hot
// reload for versioned artifacts (ptone/scion#12794): GET
// /api/v1/artifacts/{id}/changes SSE stream and the web Live toggle. While it
// is off, the /changes route answers 404 and the web Live toggle is hidden.
const ArtifactsLiveRefresh = "hub.artifacts_live_refresh"

// UserDeleteForceCascade gates the forced user delete (ptone/scion#2143):
// DELETE /api/v1/users/{id}?force=true, which revokes the user's authority,
// records a deletion tombstone and stops the user's agents, the GET
// /api/v1/users/{id}/deletion resource, and the hub's reconciler that
// completes such deletions. The hub checks it (the force parameter with
// experimentEnabled, the sub-route with requireExperiment); the web layer
// only mirrors it to show the force option.
const UserDeleteForceCascade = "hub.user_delete_force_cascade"

// ImageTagSetting gates the image_tag setting (ptone/scion#6625), which
// selects the tag of the bundled scion-* agent images ("version" for the
// hub binary's release version, latest for any non-release build, or a
// literal tag) instead of :latest. The hub checks it: while it is off,
// image_tag is ignored and every image reference is unchanged, a hub save
// that sets image_tag is refused (412 experiment_disabled), and a value
// from the environment or a settings file other than latest is reported
// with a startup warning (latest, the opt-out, is logged at Info). While it
// is on, the hub applies the tag to the images it sends and checks and
// sends it with each dispatch, so the Runtime Broker applies it to the
// images it resolves.
const ImageTagSetting = "hub.image_tag_setting"

// ImageDigestPinning gates deploy-time image digest pinning
// (ptone/scion#6858 Phase 4): when enabled and a valid digest manifest is
// loaded from SCION_IMAGE_DIGESTS_FILE or server.hub.image_digests_file, the
// Hub rewrites bundled scion-* image references whose tag is :latest or
// absent to <registry>/<repo>@sha256:<digest> and passes
// HubAgentDefaults.ImageDigests on create/start/restart dispatch so brokers
// apply the same pins to template and harness-config images. Explicit
// non-latest tags, user-supplied digests, and non-bundled images are left
// untouched. While off, no digest rewriting occurs and imageDigests is
// omitted from the wire.
const ImageDigestPinning = "hub.image_digest_pinning"

// ReincarnateHarnessSwitch gates `scion reincarnate --harness`
// (ptone/scion#7757): moving an agent to another harness config in place,
// with a full reset of its home. The hub checks it before anything else in
// a request that names a harness config; brokers act only on an explicit
// reset request, so they need no flag.
const ReincarnateHarnessSwitch = "hub.reincarnate_harness_switch"

// IdleSuspend gates the hub's idle lifecycle policy (ptone/scion#7826):
// auto-wake of an agent the hub suspended (suspend_reason idle or stalled)
// when a message, mention, notification or scheduled message arrives for
// it, and the idle auto-suspend sweep (server.hub.auto_suspend_idle,
// server.hub.idle_suspend_after). It is checked in hub server code.
// While it is off, suspend_reason is still recorded and shown, and nothing
// is idle-suspended or woken without an explicit wake.
const IdleSuspend = "lifecycle.idle_suspend"

// NativeSuspend gates native runtime suspend: while it is on, a user
// suspend and the hub's idle or stalled auto-suspend dispatch the Runtime
// Broker's POST /api/v1/agents/{id}/suspend route instead of /stop, so a
// runtime that can checkpoint an agent keeps it resumable. A broker whose
// runtime cannot suspend natively answers as for a stop. It is checked in
// hub server code. While it is off, every suspend dispatches /stop.
const NativeSuspend = "hub.native_suspend"

// SubstrateSnapshots gates Agent Substrate snapshot tagging, in-place revert,
// and launching agents from a Substrate source_tag (GoogleCloudPlatform/scion#7085).
// While it is off, snapshot-tag and revert routes answer 404 experiment_disabled
// and creating an agent with config.substrate.source_tag is refused with 412
// experiment_disabled.
const SubstrateSnapshots = "hub.substrate_snapshots"

// NeverSuspend gates per-agent suspend policy (suspend_policy: auto|never,
// ptone/scion#9178): exempting flagged agents from idle and stalled
// auto-suspend. It is independent of lifecycle.idle_suspend because stalled
// auto-suspend does not require that experiment. Server layer: while off,
// stored values are kept but ignored by sweeps and setting suspendPolicy on
// create or PATCH returns 400 experiment_disabled. Web layer: hides the
// never-suspend controls while off.
const NeverSuspend = "lifecycle.never_suspend"

// SessionStartStallDetection gates strict hook-based SessionStart readiness
// timeout detection (ptone/scion#13099). When on, hook-mode harnesses that
// do not reach SessionStart by ReadyDeadline report ReadinessFailed instead
// of falling through with "assuming ready", and the Hub transitions them to
// running/stalled (stalled_from_activity="initializing",
// stall_reason="session_start_timeout"). Default off.
const SessionStartStallDetection = "lifecycle.session_start_stall_detection"

// PreserveRefreshedAuthOnResume gates non-overwriting resume staging for
// refreshable OAuth file credentials (ptone/scion#13098). When on, resuming a
// non-shell agent marks file secrets with PreserveIfNewer so the broker and
// sciontool preserve a newer, valid in-container credential file for harnesses
// whose required_files entry is marked refreshable, while human rotation of
// the Hub secret (newer UpdatedAt) still overwrites stale in-container files.
// Default off.
const PreserveRefreshedAuthOnResume = "hub.preserve_refreshed_auth_on_resume"

// AuthSecretRefreshWriteback gates Layer 2 key-scoped CAS auth-refresh
// write-back (ptone/scion#13098): POST /api/v1/agents/{id}/auth-refresh/{key}
// and the sciontool watcher that writes refreshed OAuth credential files back
// to explicitly opted-in Hub secrets (allow_auth_refresh=true) using version
// compare-and-swap. Default off.
const AuthSecretRefreshWriteback = "hub.auth_secret_refresh_writeback"

// AgentVersionSkewVisibility gates projecting the caller-scoped
// agent_version_skew section and agent_image_version_mismatch attention items
// in GET /api/v1/admin/health/summary (and scion doctor; ptone/scion#6858).
// Ships default-on; turning it off omits agent_version_skew and its attention
// items without affecting agent startup reporting or persistence.
const AgentVersionSkewVisibility = "hub.agent_version_skew_visibility"

// UserPresence gates Scion-wide user presence endpoints
// (/api/v1/presence, /api/v1/presence/offline,
// /api/v1/projects/{projectId}/presence), Profile Settings presence visibility
// controls, and app-wide presence tracking (ptone/scion#12774). Default off:
// while off, presence endpoints return 404 (experiment_disabled) and the
// Profile Settings presence card is hidden.
const UserPresence = "hub.user_presence"

// PresenceTriggers gates the built-in user_presence trigger source kind,
// authoring triggers with source.kind=user_presence, and enqueuing debounced
// user_presence.online / user_presence.offline edge events (ptone/scion#12774).
// Requires hub.triggers and hub.user_presence. Default off; also serves as the
// Hub-admin global disable switch for user_presence triggers.
const PresenceTriggers = "hub.presence_triggers"

// VoiceMode gates the shared Hub WebSocket voice endpoint (/api/v1/voice/ws),
// personal live-agent delegate principal and delegate DM routing, hands-free
// automatic turn detection (auto_turns session capability), verified reply
// recall (scion.voice.v1.recall subprotocol, read-only read_context tool, and
// delegate source reads), optional single-reply spoken summary rendering
// (reply_renderer_v1 when explicitly configured with provider, model, and
// dedicated summary API key), sparse user-confirmed personal memory
// (/api/v1/voice/memory*, bounded startup hydration, cross-Hub invalidation,
// voice-confirmed proposals, and Profile -> Voice -> Memory), and Voice Mode
// web UI surfaces (ptone/scion#12179, ptone/scion#12181, ptone/scion#12199,
// ptone/scion#12447, ptone/scion#12464, ptone/scion#12544, ptone/scion#12551,
// ptone/scion#12668). Default off: while off, GET /api/v1/voice/ws returns 404
// before upgrade, active sessions close with 4404 if toggled off mid-stream,
// reply rendering never activates, memory endpoints return 404 without erasing
// stored records, and delegate, recall, and delegate DM routing endpoints fail
// closed.
const VoiceMode = "hub.voice_mode"

// VoiceDebugTranscript gates the opt-in, per-user, time-limited Voice Mode
// debug transcript log (ptone/scion#12597). Requires hub.voice_mode to be
// enabled as well (see Registry.VoiceDebugTranscriptEnabled). Default off and
// denied to test admins: while either flag is off, debug transcript capture,
// debug_transcript_v1 capability negotiation, and endpoints fail closed.
const VoiceDebugTranscript = "hub.voice_debug_transcript"

// LogQueryHTTP gates reading logs over the log query HTTP contract
// (GoogleCloudPlatform/scion#7833). While it is on and SCION_LOG_QUERY_URL
// names an adapter, the hub's log endpoints read from the adapter instead of
// Cloud Logging. While it is off they behave as if no adapter were
// configured. It does not affect log export.
const LogQueryHTTP = "hub.log_query_http"

// ImageTagVersionDefault gates the version default of image_tag
// (ptone/scion#6625): while it is on and image_tag is unset, a release
// build of the hub (vX.Y.Z, vX.Y.Z-preview.N or vX.Y.Z-rc.N) applies its
// own version as the tag of the bundled scion-* agent images, as if
// image_tag were "version"; any other build leaves images at :latest. It
// ships on. A set image_tag always wins, and suppresses the default even
// while hub.image_tag_setting is off. The hub checks it; while it is off,
// an unset image_tag leaves every image reference unchanged.
const ImageTagVersionDefault = "hub.image_tag_version_default"

// RuntimeOrphanReconcile gates the runtime orphan report
// (ptone/scion#7930): the hub classifies the broker heartbeat inventory
// entries no hub agent owns, records them in runtime_orphans, logs each new
// one, exports scion.hub.runtime_orphans and serves GET
// /api/v1/admin/runtime-orphans. Report only: nothing is stopped or
// deleted. While it is off the hub classifies and writes nothing, and the
// route answers 404.
const RuntimeOrphanReconcile = "hub.runtime_orphan_reconcile"

// ProjectSelfLeave gates project self-leave (ptone/scion#7494): POST
// /api/v1/projects/{id}/leave, with which a user removes their own direct
// project bindings, and the canLeave and leaveBlockedReason capabilities.
// The hub checks it on the route; while it is off the route answers 404
// and the capabilities are left out.
const ProjectSelfLeave = "hub.project_self_leave"

// WelcomeProject gates the welcome project (ptone/scion#7534): a one-time
// onboarding step that installs the latest agent-team templates, pinned to
// commit shas, into a "welcome" project and starts a coordinator that greets
// its owner. Server layer: the hub refuses the welcome preview, install and
// skip routes (404) while it is off. Web layer: shows the Welcome project
// step in the setup wizard.
const WelcomeProject = "hub.welcome_project"

// SystemOne gates Hub-scoped System One provider instance administration,
// allowlisting-project lookup, and probing (ptone/scion#8044):
// /api/v1/admin/system-one/instances[/{name}[/probe|/projects]],
// /api/v1/projects/{id}/system-one/instances[/{name}],
// GET /api/v1/projects/{id}/system-one/available-instances (also gated on
// hub.message_policies), and scion admin system-one instance
// create|list|delete|probe, with runtime probe evaluations bounded by
// server.hub.system_one.max_eval_time. While it is off, the System One admin
// and project routes answer 404 and stored provider instances are kept. The
// design names it "hub.system-one"; NamePattern allows no hyphen.
const SystemOne = "hub.system_one"

// SystemOneEvaluate gates standalone System One evaluation
// (POST /api/v1/projects/{id}/system-one/evaluations and
// scion system-one evaluate; ptone/scion#10138). Default off; requires
// hub.system_one to be enabled as well. While either flag is off, the
// standalone evaluation route answers 404.
const SystemOneEvaluate = "hub.system_one_evaluate"

// SystemOneBatching gates multi-question batching of reached System One
// judgment steps across compatible message policies on attested model
// configurations (ptone/scion#10061). Default off; server-only and checked
// dynamically via Engine.SetBatchingEnabled without restart.
const SystemOneBatching = "hub.system_one_batching"

// ChatTriggers gates the conversation `chat` trigger source: conversation
// bindings API/CLI, source.kind=chat authoring, and group conversation
// post-persist event emission (ptone/scion#10048). Requires hub.triggers to
// be enabled as well; while off, binding routes answer 404, source.kind=chat
// authoring is refused, and the chat post path performs zero binding lookups
// or event emissions.
const ChatTriggers = "hub.chat_triggers"

// ChatTriggersDirect gates project-wide direct-conversation (1:1 DM) chat
// trigger emission and fire-time authorization (ptone/scion#12066). Requires
// hub.triggers and hub.chat_triggers to be enabled as well; server-only.
const ChatTriggersDirect = "hub.chat_triggers_direct"

// GitHubTriggers gates routing GitHub App webhook deliveries into the trigger
// system, GitHub trigger presets, App readiness reporting, and repository
// primary-project routing (ptone/scion#836). Requires hub.triggers to be
// enabled as well; while off, content events remain ignored, GitHub trigger
// routes answer 404, and the web section is hidden.
const GitHubTriggers = "hub.github_triggers"

// HubPublicIngress gates the public_ingress role of the Hub's host-role guard
// on the shared :8080 listener (ptone/scion#11037). While off,
// server.hub.public_ingress.url is ignored (with a startup warning if set) and
// the public_ingress role is not activated.
const HubPublicIngress = "hub.public_ingress"

// HubMultiIdentity gates multi-identity user profiles (ptone/scion#12661):
// linking multiple Google identities to one Scion user profile, selecting a
// primary identity, and merging duplicate profiles. Default off.
const HubMultiIdentity = "hub.multi_identity"

// HubCLIReleases gates Hub-hosted CLI binary mirroring, admin upload, and
// authenticated client download endpoints (/api/v1/cli-releases/* and
// /api/v1/admin/maintenance/cli-releases/*; ptone/scion#12743). Default off:
// while off, all CLI release endpoints answer 404 and the cli-release-mirror
// background job performs no work.
const HubCLIReleases = "hub.cli_releases"

// GitHubExtraRepos gates project-configured extra read-only repositories for
// GitHub App tokens (ptone/scion#9334): PUT/DELETE
// /api/v1/projects/{id}/github-extra-repos (404 while off), extra_read token
// minting and refresh-token extra_read scope, the read-model extra_repos block,
// and the web UI surfaces.
const GitHubExtraRepos = "hub.github_extra_repos"

// JiraIntegration gates the Jira Cloud integration: Hub site configuration
// (/api/v1/jira, webhook secret rotation), Atlassian service account pool,
// project Jira links/bindings, agent credential/MCP delivery, and the Admin
// and Project Jira UI surfaces (ptone/scion#10054). While off, all Jira
// routes answer 404, dispatch injects nothing, and the web surfaces are hidden.
const JiraIntegration = "hub.jira_integration"

// JiraTriggers gates routing Jira Cloud webhook deliveries into the trigger
// system, Jira trigger authoring, presets, per-project Jira trigger settings,
// and the Triggers Jira source card (ptone/scion#10055). Requires hub.triggers
// and hub.jira_integration to be enabled as well.
const JiraTriggers = "hub.jira_triggers"

// SCIMProvisioning gates SCIM 2.0 user and group provisioning: Hub SCIM
// operational settings (/api/v1/admin/scim/config), SCIM bearer token
// management (/api/v1/admin/scim/tokens), SCIM protocol endpoints, and the
// Admin SCIM UI surfaces (GoogleCloudPlatform/scion#6159). While off, all SCIM
// admin and provisioning routes answer 404 and the web surfaces are hidden.
const SCIMProvisioning = "hub.scim_provisioning"

// Triggers gates Stage 1 event triggers and webhook endpoints
// (ptone/scion#7961): Server layer returns 404 on /api/v1/hooks/{id} and all
// /webhook-endpoints, /triggers and /trigger-events project routes and omits
// the trigger delivery drainer and fire-lease reaper while off; Web layer
// exposes the flag for UI presentation.
const Triggers = "hub.triggers"

// RuleProposals gates agent rule proposals and the human approval path
// (ptone/scion#10465): while off, agent trigger authoring behaves identically
// to before and /rule-proposals routes answer 404. While on, agent trigger
// create/update/delete/pause/resume requests outside the CEL-only
// message-to-self carve-out are stored as pending rule_proposals with a
// decision card for users holding trigger.create in the project.
const RuleProposals = "hub.rule_proposals"

// TriggerAutoPause gates automatic pausing of active triggers after repeated
// consecutive failed or refused fire outcomes within the rolling error window
// (ptone/scion#8587). Server-layer only, default off, and requires hub.triggers.
// Consecutive error counters are maintained regardless so enabling the flag
// acts on recent history immediately.
const TriggerAutoPause = "hub.trigger_auto_pause"

// TriggerFireReclaim enables pre-delivery marker reclaim of expired-lease
// offline-retry trigger fires (ptone/scion#10607). Server-layer only, default
// off; flip on only after all Hub replicas are upgraded, and disable before
// downgrading any Hub replica.
const TriggerFireReclaim = "hub.trigger_fire_reclaim"

// TriggersTargetAgentRead gates read-only trigger visibility (get and history)
// for an agent that is the target of a stored message action on a trigger in
// its own project, even when another principal holds the trigger (for example
// after rule-proposal approval) (ptone/scion#11609). Server-layer only, default
// off, and requires hub.triggers. While off, agent callers can only read
// triggers they hold.
const TriggersTargetAgentRead = "hub.triggers_target_agent_read"

// TriggerNoMatchTrace gates persisting a content-free no-match summary on
// trigger_events rows that matched no trigger, exposing it as noMatch on
// GET /api/v1/projects/{id}/trigger-events/{eventId} (filtered to readable
// triggers for agent callers), and printing it in `scion trigger event get`
// (ptone/scion#9780). Server-layer only, default off, and requires hub.triggers.
const TriggerNoMatchTrace = "hub.trigger_no_match_trace"

// MessagePolicies gates project-scoped message admission policies
// (ptone/scion#8047): /api/v1/projects/{id}/message-policies[/{policyId}[/test|/decisions]],
// scion message-policy create|update|list|get|delete|test|decisions, and the outbound
// agent message gate (agent_to_user, agent_to_conversation, agent_dm,
// mention_delivery; shadow and enforce modes). Server layer: while it is off,
// the message policy routes answer 404, the outbound gate evaluates and records
// nothing, and stored policies and decision records are kept. Web layer:
// exposes the flag for UI presentation.
const MessagePolicies = "hub.message_policies"

// EffectivePermissions gates the admin effective-permissions viewer
// (ptone/scion#8439): GET|HEAD /api/v1/admin/effective-permissions (404 while
// off) and the Effective permissions tab in the admin Users Roles dialog
// (while off, the dialog shows only the roles content without tabs).
const EffectivePermissions = "hub.effective_permissions"

// CustomDefaultUserRole gates setting server.auth.default_user_role to an
// eligible custom system-scope role definition (ptone/scion#8288). Server
// layer: while off, saving a non-built-in default_user_role returns 412
// experiment_disabled (echoes of an already-stored value and resets to
// member/viewer pass), and runtime resolution falls back to member with a
// warning. Web layer: shows eligible custom roles and fallback warnings in
// Admin > Server Config.
const CustomDefaultUserRole = "hub.custom_default_user_role"

// AgentSecrets gates agent-scoped secrets (ptone/scion#8742): secrets bound to
// a single agent, readable only by that agent's token, injected at start at
// highest scope precedence, and deleted when the agent is hard-deleted or
// purged. Server layer: while off, agent scope is rejected on every route (400
// invalid scope) and skipped by launch delivery. Web layer: hides the agent
// Secrets management and create-form tabs and secret-request UI while off.
const AgentSecrets = "hub.agent_secrets"

// CodeSpanMentions gates treating a standalone single-mention inline code span
// (such as `@coordinator` or `@user@example.com`) as a mention across both
// Hub dispatch/routing/translation and Web chat rendering/reply-all
// (ptone/scion#8783). Fenced code blocks, '>' blockquote lines, multi-token
// inline code, double-backtick literal-backtick wrappers, and slash-containing
// tokens (such as `@scope/name`) stay plain code. On the web, code-span
// mentions render as mention pills only when the token resolves to a known
// project agent or human member. Default off.
const CodeSpanMentions = "hub.code_span_mentions"

// SuspendScreen gates capturing and serving the last terminal screen of a
// suspended agent (ptone/scion#8530). It is on by default; turning it off
// skips pre-suspend screen capture, leaves existing rows alone, and makes
// GET /api/v1/agents/{id}/screen and its project-scoped alias answer 404.
const SuspendScreen = "hub.suspend_screen"

// AdminManagedBrokers gates the hub-level broker_policy.admin_managed_only
// setting and explicit admin-managed broker registration/approval
// (ptone/scion#7829). Server layer: while off, saving
// broker_policy.admin_managed_only=true or sending adminManaged on registration
// returns 412 experiment_disabled and enforcement is bypassed. Web layer: shows
// the Runtime Broker policy section in Admin > Server Config and warns when the
// stored value is true while the experiment is off.
const AdminManagedBrokers = "hub.admin_managed_brokers"

// AgentMoveBundle gates portable workspace + $HOME bundle transfer for
// cross-broker `scion reincarnate --broker` moves (ptone/scion#8960). Checked
// in the Hub during move eligibility evaluation (`bundle_experiment`). While
// off, cross-broker moves behave identically to before (export or --force
// recreate). The design names it "agent-move-bundle"; NamePattern requires a
// dot-separated snake_case name with no hyphens.
const AgentMoveBundle = "hub.agent_move_bundle"

// TokenomicsUsageLedger gates the Track 1 operational usage ledger
// (ptone/scion#9141, ptone/scion#9230): Hub usage event ingest, per-run
// attribution snapshots, meter health tracking, hourly/daily rollups, Hub
// OTel re-emission, the HubRollupSource metrics dashboard backend, and
// `scion usage`. Default off.
const TokenomicsUsageLedger = "tokenomics.usage_ledger"

// TokenomicsTokenBudgets gates raw-token quota and budget enforcement
// (ptone/scion#9141, ptone/scion#9230): raw-token LimitDefinition enforcement,
// pooled user-group budgets, admission gating (429), soft threshold alerts,
// and configurable breach actions. Default off.
const TokenomicsTokenBudgets = "tokenomics.token_budgets"

// TokenomicsTrajectoryCapture gates Track 2 harness trajectory capture
// (ptone/scion#9141, ptone/scion#9230): segment prepare/commit routes, shipper
// and bundle normalize.py execution, capture notices, broker harvest and
// deletion custody holds, project.trajectory.read, and ATIF export. Default off.
const TokenomicsTrajectoryCapture = "tokenomics.trajectory_capture"

// TokenomicsAnalyticsExport gates Hub-to-object-storage analytics export
// (ptone/scion#9262): periodic singleton batch export of operational analytics
// streams (starting with usage_events) as gzipped NDJSON objects under
// {hub_id}/analytics/v1/ and the usage_events retention export-cursor guard.
// Server-only; default off.
const TokenomicsAnalyticsExport = "tokenomics.analytics_export"

// TokenomicsCloudLoggingUsageForwarder gates the Hub's Cloud Logging
// agent.usage forwarder (ptone/scion#9262): a periodic singleton that tails
// committed usage_events rows and emits validated telemetrycontract.UsageEvent
// records to the shared Cloud Logging scion-analytics sink, with bounded
// backlog trimming and a usage_events retention cursor guard.
// Server-only; default off; requires Cloud Logging to be configured.
const TokenomicsCloudLoggingUsageForwarder = "tokenomics.cloud_logging_usage_forwarder"

// TokenomicsPricing gates Hub pricing configuration (admin overrides, aliases,
// catalog lookup, and quote endpoints), cost computation at ingest, and USD
// cost estimate fields in usage APIs and Web UI (ptone/scion#9266). Default off.
const TokenomicsPricing = "tokenomics.pricing"

// TokenomicsOperationalQuotas gates Track 1 operational weighted quotas
// (ptone/scion#13114): Hub-wide weight schedule (/api/v1/admin/quota-weights),
// ingest-time weighted charging (quota_usage_daily), weekly weighted quota
// enforcement (llm_units_per_user_week), and authorized personal pacing views.
// Requires tokenomics.usage_ledger and tokenomics.token_budgets. Default off.
const TokenomicsOperationalQuotas = "tokenomics.operational_quotas"

// AccessConstraints gates the access constraints management API and Web UI
// (ptone/scion#9080). Server layer: while off, /api/v1/admin/access-constraints*
// and /api/v1/admin/access-constraint-previews* answer 404. Stored access
// constraints remain unconditionally enforced in authorization evaluation and
// constraint-bearing group mutation guards even while this experiment is off
// (so turning it off never widens access), and a startup warning is logged if
// stored constraints exist while it is off. Offline recovery
// (scion server recover-authz) remains available regardless of this flag.
// Web layer: hides Access Constraints navigation, pages, and cross-links while
// off.
const AccessConstraints = "hub.access_constraints"

// MCPServer gates serving the MCP endpoint (messaging tools and MCP Events
// push) on the listener configured by server.mcp (ptone/scion#8137), enables
// Accept: text/event-stream SSE mode on GET /api/v1/conversations/{id}/watch,
// and enables the best-effort inbox-wide SSE stream GET /api/v1/users/me/messages/stream.
// While off, /mcp and GET /api/v1/users/me/messages/stream answer 404, /watch
// falls back to JSON long-poll, and visitors are not admitted to conversation
// messages and watch. The listener binds only when server.mcp.enabled is set.
const MCPServer = "hub.mcp_server"

// MCPClientAuth gates native MCP client OAuth login and verification flows
// under /api/v1/agents/{id}/mcp-auth (ptone/scion#10066). Server layer: while
// off, all /mcp-auth routes answer 404 and no private login sessions start;
// Web layer: exposes the flag for UI presentation.
const MCPClientAuth = "hub.mcp_client_auth"

// MCPOAuth gates the MCP OAuth 2.1 Authorization Server (Hub-as-AS), Protected
// Resource Metadata (RFC 9728), AS Metadata (RFC 8414), interactive consent,
// token issuance, and scion_oat_* access token validation (ptone/scion#11961).
// Requires hub.mcp_server to also be enabled; while off, all MCP OAuth
// endpoints answer 404, 401 challenges omit resource_metadata, and scion_oat_*
// tokens are rejected.
const MCPOAuth = "hub.mcp_oauth"

// compiled is the production experiment list. It is reachable only through
// Default(); there is no package-level Lookup/All, so hub code cannot bypass
// the Registry instance it was given (ptone/scion#2217).
var compiled = []Experiment{
	{
		Name:        GitHubExtraRepos,
		Title:       "GitHub extra read-only repositories",
		Description: "Allows projects associated with a GitHub App installation to list sibling repositories in the same installation for read-only token minting. While off, the extra-repos routes answer 404, extra_read minting is refused, and the UI surfaces are hidden.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9334",
		Owner:       "github-app",
		ReviewBy:    "2027-06-01",
	},
	{
		Name:        MCPServer,
		Title:       "MCP server",
		Description: "Serves the MCP endpoint (messaging tools and MCP Events push) on the listener configured by `server.mcp`, enables `Accept: text/event-stream` SSE mode on `GET /api/v1/conversations/{id}/watch`, and enables the best-effort inbox-wide SSE stream `GET /api/v1/users/me/messages/stream`. While off, `/mcp` and `GET /api/v1/users/me/messages/stream` answer 404, `/watch` falls back to JSON long-poll, and visitors are not admitted to conversation messages and watch. The listener binds only when `server.mcp.enabled` is set.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8137",
		Owner:       "mcp-server",
		ReviewBy:    "2027-01-08",
	},
	{
		Name:        MCPClientAuth,
		Title:       "MCP client auth",
		Description: "Enables native MCP client OAuth login and connection checks under `/api/v1/agents/{id}/mcp-auth` (ptone/scion#10066). While off, all MCP auth endpoints answer 404 and the UI hides the client auth flow.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10066",
		Owner:       "mcp",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        MCPOAuth,
		Title:       "MCP OAuth 2.1 Authorization Server",
		Description: "Enables Hub-as-AS OAuth 2.1 endpoints (RFC 9728 PRM, RFC 8414 AS metadata, `/oauth/authorize`, consent, `/oauth/token`) and opaque `scion_oat_*` access tokens for the MCP server. Requires `hub.mcp_server` and a valid `server.mcp.public_url`; while off, all MCP OAuth endpoints return 404 and `scion_oat_*` tokens are rejected.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#11961",
		Owner:       "mcp-server",
		ReviewBy:    "2027-06-15",
	},
	{
		Name:        NeverSuspend,
		Title:       "Never-suspend agents",
		Description: "Allows marking agents with suspend_policy=never so they are exempt from idle and stalled auto-suspend. Server layer: while off, stored values are kept but ignored by sweeps and create or PATCH requests specifying suspendPolicy return 400 experiment_disabled. Web layer: hides never-suspend controls while off.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9178",
		Owner:       "lifecycle",
		ReviewBy:    "2027-05-24",
	},
	{
		Name:        TokenomicsUsageLedger,
		Title:       "Tokenomics usage ledger",
		Description: "Enables the Track 1 operational usage ledger: Hub usage event ingest, per-run attribution snapshots, meter health tracking, hourly and daily rollups, Hub OTel re-emission, the HubRollupSource metrics dashboard backend, and `scion usage`.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9141",
		Owner:       "tokenomics",
		ReviewBy:    "2027-05-25",
	},
	{
		Name:        TokenomicsTokenBudgets,
		Title:       "Tokenomics token budgets",
		Description: "Enables raw-token budget enforcement: per-project, per-user, and pooled user-group token limits, admission gating (429), soft threshold alerts, and configurable breach actions.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9141",
		Owner:       "tokenomics",
		ReviewBy:    "2027-05-25",
	},
	{
		Name:        TokenomicsTrajectoryCapture,
		Title:       "Tokenomics trajectory capture",
		Description: "Enables Track 2 harness trajectory capture: segment prepare and commit routes, shipper and bundle normalize.py execution, capture notices, broker harvest and deletion custody holds, project.trajectory.read, and ATIF export.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9141",
		Owner:       "tokenomics",
		ReviewBy:    "2027-05-25",
	},
	{
		Name:        TokenomicsAnalyticsExport,
		Title:       "Tokenomics analytics export",
		Description: "Enables Hub-to-object-storage analytics export of operational tables (starting with usage_events) as gzipped NDJSON batches under {hub_id}/analytics/v1/, and guards usage_events retention so unexported rows are never swept.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9262",
		Owner:       "tokenomics",
		ReviewBy:    "2027-06-02",
	},
	{
		Name:        TokenomicsCloudLoggingUsageForwarder,
		Title:       "Tokenomics Cloud Logging usage forwarder",
		Description: "Enables the Hub Cloud Logging forwarder that emits committed usage_events rows as validated agent.usage events to the scion-analytics Cloud Logging sink, and participates in the usage_events retention export-cursor guard. Requires Cloud Logging to be configured.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9262",
		Owner:       "tokenomics",
		ReviewBy:    "2027-06-02",
	},
	{
		Name:        TokenomicsPricing,
		Title:       "Tokenomics pricing",
		Description: "Enables Hub pricing configuration (admin overrides, aliases, catalog lookup, and quote APIs), cost estimation at usage ingest, and USD cost estimate fields in usage APIs and Web UI.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9266",
		Owner:       "tokenomics",
		ReviewBy:    "2027-06-03",
	},
	{
		Name:        TokenomicsOperationalQuotas,
		Title:       "Tokenomics operational quotas",
		Description: "Enables Track 1 operational weighted quotas: editable Hub-wide weight schedule, ingest-time weighted charging, weekly personal quota enforcement, and pacing views. Requires tokenomics.usage_ledger and tokenomics.token_budgets.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#13114",
		Owner:       "tokenomics",
		ReviewBy:    "2027-06-28",
	},
	{
		Name:        TemplateDriftWarning,
		Title:       "Template drift warning",
		Description: "Checks at agent creation whether a same-repo GitHub-sourced template's folder has changed on its source branch since its recorded source commit (cached, 2 s budget, fail-open) and returns an advisory warning without blocking or failing agent creation.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8495",
		Owner:       "templates",
		ReviewBy:    "2027-05-24",
	},
	{
		Name:        AgentPolicyLimitCeilings,
		Title:       "Agent limit ceilings",
		Description: "Enables Hub-level run-limit ceilings (agent_limits): admin ceilings UI/API, resolved-settings ceiling hints, fail-fast validation on Hub creates, wire ceilings to brokers, broker clamping, and effective-limit echo.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9371",
		Owner:       "configuration",
		ReviewBy:    "2027-05-26",
	},
	{
		Name:        AgentPolicyDurationBackstop,
		Title:       "Broker max_duration backstop",
		Description: "Stamps an immutable run deadline (scion.dev/run-deadline, plus Kubernetes activeDeadlineSeconds) on launched runtimes when effective max_duration > 0 so the broker's 60s sweeper stops expired runs even if sciontool fails to exit. While off, new launches are not stamped; already-stamped runs continue to be enforced.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9372",
		Owner:       "configuration",
		ReviewBy:    "2027-05-26",
	},
	{
		Name:        AgentMoveBundle,
		Title:       "Cross-broker move bundle transfer",
		Description: "Enables portable workspace and $HOME bundle transfer through Hub object storage for `scion reincarnate --broker` when a shared NFS export is not available. While off, cross-broker moves fall back to the existing export or --force recreate behavior.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8960",
		Owner:       "lifecycle",
		ReviewBy:    "2027-05-23",
	},
	{
		Name:        AgentSecrets,
		Title:       "Agent-scoped secrets",
		Description: "Allows storing secrets bound to a single agent in the secret backend, readable only by that agent's token and delivered at start with highest scope precedence. Server layer: while off, agent scope is rejected on every route and skipped by launch delivery. Web layer: hides agent-secret management and request UI while off.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8742",
		Owner:       "auth",
		ReviewBy:    "2027-05-21",
	},
	{
		Name:        CodeSpanMentions,
		Title:       "Code-span mentions",
		Description: "Treats a standalone single-mention inline code span (such as `@coordinator`) on a prose line as a mention for both Hub notification dispatch/routing/translation and Web chat rendering/reply-all. Fenced code blocks, blockquote lines, multi-token inline code, escaped backticks, and slash-containing tokens stay plain code. Web rendering promotes a code-span mention only when it resolves to a known project agent or human member.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8783",
		Owner:       "native-chat",
		ReviewBy:    "2027-05-21",
	},
	{
		Name:        SuspendScreen,
		Title:       "Suspend last terminal screen",
		Description: "Captures a running agent's visible terminal pane just before a hub-initiated suspend (manual, stalled, or idle auto-suspend) and serves it via GET /api/v1/agents/{id}/screen (agent.attach) for scion look and the web agent page. On by default; turning it off skips capture and answers 404 on the screen endpoint.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8530",
		Owner:       "hub",
		ReviewBy:    "2027-05-21",
	},
	{
		Name:        AdminManagedBrokers,
		Title:       "Admin-managed Runtime Brokers only",
		Description: "Enables the hub-level broker_policy.admin_managed_only setting to restrict Runtime Broker registration, attachment, placement, and starts to approved admin-managed brokers. Server layer: while off, enabling the setting or passing adminManaged returns 412 experiment_disabled and enforcement is bypassed. Web layer: shows the Runtime Broker policy section in Admin > Server Config.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7829",
		Owner:       "auth",
		ReviewBy:    "2027-05-21",
	},
	{
		Name:        CustomDefaultUserRole,
		Title:       "Custom default user role",
		Description: "Allows setting server.auth.default_user_role to an eligible custom system-scope role definition instead of only the built-in member or viewer roles. Server layer: while off, saving a custom default_user_role returns 412 experiment_disabled and runtime resolution falls back to member with a warning. Web layer: shows eligible custom roles and fallback warnings in Admin > Server Config.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8288",
		Owner:       "auth",
		ReviewBy:    "2027-05-21",
	},
	{
		Name:        EffectivePermissions,
		Title:       "Effective permissions viewer",
		Description: "Adds an Effective permissions tab to the admin Users Roles dialog backed by GET /api/v1/admin/effective-permissions, showing resolved hub and per-project permissions, all contributing role bindings, and permissions removed by access constraints. Server layer: the endpoint answers 404 while it is off. Web layer: shows the two-tab Roles dialog; while off, the dialog shows roles content without tabs.",
		Default:     true,
		Layers:      []Layer{LayerWeb, LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8439",
		Owner:       "authz",
		ReviewBy:    "2027-05-20",
	},
	{
		Name:        ProjectSelfLeave,
		Title:       "Leave a project",
		Description: "Lets a user leave a project they were added to directly: POST /api/v1/projects/{id}/leave removes the caller's own direct project roles in one step, and revokes their access tokens limited to that project when they keep no other access. The last usable direct owner and a member only through a group are refused. The user's agents in the project are held by the existing membership check. While off, the route answers 404 and the leave capabilities are not reported.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7494",
		Owner:       "authz",
		ReviewBy:    "2027-02-05",
	},
	{
		Name:        WelcomeProject,
		Title:       "Welcome project",
		Description: "Adds a Welcome project step to the workstation setup wizard. It downloads the latest agent-team templates and the skills they use, pinned to commit shas and shown before install, installs them into a new \"welcome\" project and starts a coordinator agent that greets the owner once in chat. It runs at most once per hub: Skip, a failure or deleting the project never re-creates it. Server layer: the welcome preview, install and skip routes answer 404 while it is off. Web layer: shows the wizard step.",
		Default:     false,
		Layers:      []Layer{LayerWeb, LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7534",
		Owner:       "onboarding",
		ReviewBy:    "2027-05-08",
	},
	{
		Name:        LifecycleEvents,
		Title:       "Agent lifecycle events",
		Description: "Records a versioned agent.lifecycle event for every authoritative agent transition (create, launch, start, stop, delete and the rest) in the transaction that commits it, and delivers them to the Cloud Logging log scion-analytics. Takes effect only with a pinned hub ID (server.hub.hub_id) and server Cloud Logging enabled; lifecycle_observer_state reports why it is not in effect. Enable it on every replica together. Turning it off stops new events; events already recorded are still delivered.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#5900",
		Owner:       "telemetry",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        LifecycleTriggers,
		Title:       "Agent lifecycle trigger source",
		Description: "Enables the built-in agent_lifecycle trigger source kind, authoring triggers with source.kind=agent_lifecycle, and teeing staged agent lifecycle transitions from the lifecycle outbox into the trigger inbox. Requires hub.triggers and a stable hub ID (pinned server.hub.hub_id or single-process SQLite). Works with or without a telemetry sink. Turning it off removes the tee on the next reconcile while pending outbox rows still drain to any configured telemetry sink.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8606",
		Owner:       "triggers",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        MessageDeliveryStatus,
		Title:       "Message delivery status endpoint",
		Description: "Enables GET /api/v1/messages/{id}/delivery and `scion message status` so senders (users and agents), recipients, and conversation readers can query a body-free delivery status projection by bare message ID. While off, the endpoint answers 404.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10318",
		Owner:       "lifecycle",
		ReviewBy:    "2027-06-01",
	},
	{
		Name:        FederationProjectVisitors,
		Title:       "Project visitors from trusted issuers",
		Description: "Lets a user of a trusted external issuer who is linked to a local federated account act as that account (a project visitor), and lets this hub's users obtain short-lived user access credentials for the peer hubs in server.oidc.user_token_audiences, and accepts user access credentials from peer hub issuers that have accept_user_tokens. While off, federated user tokens behave exactly as before, no user access credentials are issued, no user access credentials are accepted from peer hubs, and stored accounts are kept. Web layer: shows the project Visitors tab and the visitor access switch on Admin > Federation. Server layer: the project visitor grant and rule routes (404 while off), visitor identities and user access credentials; the hub checks it on every request, whatever the UI shows.",
		Default:     true,
		Layers:      []Layer{LayerWeb, LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#4603",
		Owner:       "federation",
		ReviewBy:    "2027-01-12",
	},
	{
		Name:        AgentDelegation,
		Title:       "Agent delegation",
		Description: "Lets a user issue an agent delegation grant and lets the bound agent exchange it for a short-lived delegated credential. While off, issuance and exchange answer 404 and delegated credentials are refused; stored grants are kept.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#2131",
		Owner:       "authz",
		ReviewBy:    "2027-01-31",
	},
	{
		Name:        K8sNFSHome,
		Title:       "Persistent agent home on Kubernetes",
		Description: "Lets Kubernetes agents keep their home directory on the NFS export of their project storage, across stops and restarts. Takes effect only where server.project_storage.homes selects nfs. Agents keep the home storage they were created with.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#2615",
		Owner:       "k8s-runtime",
		ReviewBy:    "2027-01-04",
	},
	{
		Name:        CloudRunNativeIdentity,
		Title:       "Native agent identity on Cloud Run Instances",
		Description: "Runs each Cloud Run instance as the service account the hub assigned to its agent, taken from the dispatch and checked against the Runtime Broker's cloudrun.assignable_service_accounts list, instead of the runtime's configured account. Existing instances are recreated at their next start. Other identity modes are refused on Cloud Run while it is on.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7374",
		Owner:       "cloudrun-runtime",
		ReviewBy:    "2027-02-04",
	},
	{
		Name:        CloudRunEphemeralAgents,
		Title:       "Ephemeral Cloud Run agents",
		Description: "Lets an agent be created with persistence: ephemeral on a Cloud Run Runtime Broker. Its home and workspace live in the instance's memory and start fresh at every start: anything not pushed is lost when it stops. With it off, an ephemeral create is refused with experiment_disabled and the Runtime Broker refuses an ephemeral start; persistent agents are unchanged. On a flat Cloud Run Runtime Broker, hub.flat_cloudrun_target must be on too.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7780",
		Owner:       "cloudrun-runtime",
		ReviewBy:    "2027-02-12",
	},
	{
		Name:        K8sWorkloadIdentitySetup,
		Title:       "Workload Identity setup for minted service accounts",
		Description: "When the hub mints a GCP service account (project-scoped or hub-scoped), it also grants roles/iam.workloadIdentityUser on it to the Kubernetes ServiceAccount named after the account ID, in the namespace of every serving Kubernetes runtime target that sets workload_identity_pool (the project's Runtime Brokers for a project-scoped mint, every Runtime Broker on the hub for a hub-scoped mint). A failed grant never fails the mint: the response lists each target as bound, skipped or failed, with the gcloud command for any target not bound; the web layer shows these binding lines in the mint dialog.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#3329",
		Owner:       "k8s-runtime",
		ReviewBy:    "2027-02-14",
	},
	{
		Name:        FlatCloudRunTarget,
		Title:       "Flat Cloud Run runtime target",
		Description: "Lets a flat Runtime Broker serve a Cloud Run runtime target (target type cloudrun). With it off, the hub refuses a new flat registration whose target type is cloudrun, and agent create on a flat Runtime Broker whose target type is cloudrun, with experiment_disabled; an existing cloudrun Runtime Broker still re-registers, so its agents are not stranded. Docker and Kubernetes targets do not need it. GA gate: it stays alpha and off by default until agent secrets are delivered by a means other than plain Cloud Run instance environment variables (ptone/scion#7309).",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7308",
		Owner:       "runtime-broker",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        PortView,
		Title:       "Port page view",
		Description: "Opening an agent's exposed port from the hub serves the page through a short-lived page link, so its relative scripts (including modules), styles, images, same-app requests and WebSockets work. Pages opened this way can only use relative URLs: URLs that start with / do not work. Browser storage, cookies and web workers are not available to the page. The link lasts server.hub.port_proxy.view_ttl (default 2h); opening the port from the hub again gives a new one. It works over either port proxy transport; a page's WebSocket works only over Conduit. The page link grants access, so do not share it. Gates the hub's port link redirect and the /api/v1/portview/ route (LayerServer), which answers 404 while it is off. Keep it off on a hub behind an authenticating front proxy (for example IAP) until it has been verified with one (ptone/scion#5989).",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#5569",
		Owner:       "hub",
		ReviewBy:    "2027-01-20",
	},
	{
		Name:        AttachmentArtifacts,
		Title:       "Attachments as artifacts",
		Description: "Stores files uploaded in web chat in the artifact service as attachments of the message they are sent in: the stored file is readable exactly by the readers of that message, and is removed when the message is deleted. It is delivered into each recipient agent's inbox (~/.scion/inbox/<message-id>/<name>), with no copy in the project's scratchpad shared directory; sibling agents that may read the message can fetch it with `scion conversation get-message --save-attachments`. Gates the hub's attachment upload path (LayerServer; it also needs the artifact service with its settings section enabled) and is reserved for the web surfaces that follow (LayerWeb). Attachments stored while it was on stay readable after it is turned off.",
		Default:     true,
		Layers:      []Layer{LayerWeb, LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#4594",
		Owner:       "artifacts",
		ReviewBy:    "2027-01-12",
	},
	{
		Name:        "hub.conduit",
		Title:       "Conduit connection layer",
		Description: "Enables Conduit, the unified agent/broker connection layer: Ed25519 stream grants (GET /api/v1/conduit/grant-keys), the agent and broker Conduit session endpoint (GET /api/v1/conduit), the in-process relay, port proxy, PTY, tunnel and SSH over Conduit, broker dual-dial and broker RPC routing, and the agent control RPCs used together with hub.conduit_deliver, hub.exec_schedules and hub.command_requests. Read at startup: turning it on or off for the relay takes effect after a restart. Defaults on outside hosted HA; in hosted HA it defaults on when HA prerequisites are met (including an addressable internal listener and loadable internal TLS files for the in-process relay) and off (with the reason logged at startup) when a prerequisite is missing, while an explicit override to on keeps the strict HA startup checks.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#2774",
		Owner:       "conduit",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        ConduitDeliver,
		Title:       "Message delivery over Conduit",
		Description: "Delivers messages to agents over their Conduit session (the deliver-message control route) instead of through runtime exec, so no IAP exec connector is needed on Cloud Run. Requires hub.conduit. Covers Cloud Run, Kubernetes and Docker by default; other runtimes are opt-in per broker through server.broker.conduit_deliver_runtimes. Brokers connected to several hubs use exec. Agents started before it is turned on keep using exec until they restart. Text and interrupts only: messages with attachments, oversize text or delivery settings outside the route bounds use exec where the runtime has it. Before an agent's session is up, delivery retries, then uses exec or fails before anything is pasted.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7353",
		Owner:       "conduit",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        ExecSchedules,
		Title:       "Exec schedules",
		Description: "Exec-only schedules: run a command in an agent's container on a recurring schedule or as a one-shot event, over the agent's Conduit session, with no message and no LLM turn. Requires hub.conduit. Covers one-shot and recurring exec schedules (API: eventType exec on scheduled-events and schedules) and the web authoring option (LayerWeb); the creator needs attach permission on the target agent, checked at creation, dispatch-changing edits, and every fire. Command output is not stored, and the command is shown only to callers who may attach to the target. Agents launched while it is on advertise the exec-start and exec-status control routes; agents started before it was turned on do not until they restart, and their runs are skipped. While either flag is off, exec schedules and events are refused on creation, update, and resume, and skipped when they fire.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7818",
		Owner:       "@ptone",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        Decisions,
		Title:       "Decisions",
		Description: "Lets an agent ask a user to decide between concrete choices: a prompt carries one or more keyed decisions, which web chat shows as cards with one button per choice; clicking records the answer and sends it back to the agent, and each project and profile gets a Decisions page showing open prompts waiting on the viewer and the append-only log of decisions made, even after chat retention purges the originating messages, plus a coalesced Decisions waiting bell notification. Gates sending decisions (400 experiment_disabled while off), the hub's decision, answer, agent, project and profile decision routes (404 while off), the decision fields of chat history, and the bell notification (LayerServer), and the chat cards, project and profile Decisions pages, header/sidebar badges and Profile Settings card (LayerWeb). Every prompt also carries a markdown copy of its decisions, so other surfaces and clients with it off still show them. Stored decisions and answers are kept while it is off.",
		Default:     true,
		Layers:      []Layer{LayerWeb, LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7514",
		Owner:       "native-chat",
		ReviewBy:    "2027-02-13",
	},
	{
		Name:        InboxDashboard,
		Title:       "Inbox dashboard",
		Description: "Aggregates pending attention items across decisions, waiting agents, approvals, artifact reviews, and unread chat into GET /api/v1/users/me/inbox/summary and the Inbox dashboard view. Gates the summary endpoint (404 while off) and user.*.inbox invalidation hints (LayerServer), and the Profile Inbox page, badges, and navigation entries (LayerWeb).",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8962",
		Owner:       "notifications",
		ReviewBy:    "2027-02-21",
	},
	{
		Name:        ChatRetention,
		Title:       "Chat message retention",
		Description: "Lets a hub admin bound how long chat history is kept, with one hub-wide age window: a background sweep hard-deletes messages older than the window, with their mentions, stars, reply metadata and attachment links, in small paced batches. Gates the Chat retention settings section and its admin API (404 while off), the sweep and the history marker (LayerServer) and the settings panel and history divider (LayerWeb). Ships enabled by default with a 90-day window and 30-day deleted-conversation grace when unconfigured; deployments can override the window or set enabled=false via the admin API, and turning this experiment off stops the sweep.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#6596",
		Owner:       "native-chat",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        DecisionRetention,
		Title:       "Decision retention",
		Description: "Lets a hub admin bound how long settled decisions and their answers are kept: a background sweep hard-deletes settled decision prompts whose last activity is older than the configured window (minimum 30 days) and keeps facet summaries consistent. Gates the decision_retention settings section and its admin API (404 while off) and the decision-retention sweep (LayerServer), plus the admin panel and Made notice (LayerWeb). Turning it on deletes nothing until an admin also enables retention and sets a window.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8984",
		Owner:       "native-chat",
		ReviewBy:    "2027-05-25",
	},
	{
		Name:        AgentEdit,
		Title:       "Edit agent",
		Description: "On the Edit agent page, adds a view that groups the fields by when an edit applies (next start or resume, held, needs a reincarnation, immediately, fixed) and a summary strip counting them. The page and its by-function view are always available.",
		Default:     true,
		Layers:      []Layer{LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#3952",
		Owner:       "web",
		ReviewBy:    "2027-01-07",
	},
	{
		Name:        AgentEditHeld,
		Title:       "Held edits for running agents",
		Description: "Lets an agent config edit be saved while the agent is running or starting: the hub keeps it as the agent's pending config and applies it at the next start, restart or resume. System prompt, agent instructions, skills, services, secrets, role, and GCP identity edits are kept pending until reincarnation; when the agent's Runtime Broker re-renders at start (changedFields), all but secrets among the T2 config keys are applied like other edits. What a start does not bring into effect stays pending until reincarnation applies pending edits: clears and removals only a reincarnation applies, and the whole key of a collection edit that has such a part, including the parts a start could apply. Pending edits can be discarded. While off, a config edit of a running agent is refused as before; stored pending edits are not applied or shown, and are cleared at the agent's next start, config edit, or reincarnation.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#3952",
		Owner:       "web",
		ReviewBy:    "2027-01-20",
	},
	{
		Name:        ProfileDisplayName,
		Title:       "Editable profile display name",
		Description: "Shows the Display name field in Profile > Settings so users can edit their own display name. Web only; Hub validation, auditing, and live-row freshness apply unconditionally.",
		Default:     true,
		Layers:      []Layer{LayerWeb},
		Stage:       StageBeta,
		Issue:       "ptone/scion#11176",
		Owner:       "web",
		ReviewBy:    "2027-03-07",
	},
	{
		Name:        TerminalKeyBar,
		Title:       "Terminal touch key bar",
		Description: "Shows an on-screen key bar (Esc, Tab, sticky Ctrl/Alt, arrows, Home/End, PgUp/PgDn and common shell characters) below the terminal on touch-primary devices, with a collapse toggle inside the bar. Web only; the hub is unaffected.",
		Default:     true,
		Layers:      []Layer{LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9338",
		Owner:       "web",
		ReviewBy:    "2027-02-26",
	},
	{
		Name:        ArtifactManageAccess,
		Title:       "Manage access dialog",
		Description: "Replaces Share, Grant review access and Retention… on the artifact page with one Manage access button and dialog for review access, link sharing and retention. Web only; the hub decides every change the same way whether or not it is on.",
		Default:     true,
		Layers:      []Layer{LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7107",
		Owner:       "artifacts",
		ReviewBy:    "2027-02-01",
	},
	{
		Name:        ArtifactArchive,
		Title:       "Artifact zip download",
		Description: "Adds a Download all (.zip) button to an artifact's Files tab and the hub route behind it.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7106",
		Owner:       "artifacts",
		ReviewBy:    "2027-02-01",
	},
	{
		Name:        ArtifactsOpenReviewCheck,
		Title:       "Warn publishers about open reviews",
		Description: "Review mode on the artifact page reports that a review is open, and a publish that would overtake an open review of the current version is refused with 409 review_open, naming the reviewers and their last activity, until the publisher publishes anyway (force); sessions of principals who can no longer read the artifact are ignored. While off, the review-session routes answer 404, force is ignored and publishing behaves as before.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#6849",
		Owner:       "artifacts",
		ReviewBy:    "2027-02-04",
	},
	{
		Name:        ArtifactsReviewDrafts,
		Title:       "Durable artifact review drafts",
		Description: "Saves in-progress artifact reviews as private per-reviewer drafts on the hub so reviewers can resume across browser sessions or devices before submitting; a periodic reaper removes drafts after 30 days, when their author loses review access, or when their author is deleted. While off, the review-draft routes answer 404 and reviewing behaves as before.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7116",
		Owner:       "artifacts",
		ReviewBy:    "2027-02-19",
	},
	{
		Name:        ArtifactsTransfer,
		Title:       "Artifact ownership transfer",
		Description: "Lets a steward transfer ownership of an agent-owned artifact to another agent they control in the same project so the new agent can publish versions and receive review notices. While off, the transfer routes answer 404 and canTransfer is false.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9337",
		Owner:       "artifacts",
		ReviewBy:    "2027-03-01",
	},
	{
		Name:        ArtifactsReviewRequests,
		Title:       "Artifact review requests",
		Description: "Enables durable review requests on artifacts (requesting reviews from users, dismissing with a note, filtering by requested reviews, and review-request notifications). While off, the review-request routes answer 404, request fields are omitted, and requested filters match nothing.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9296",
		Owner:       "artifacts",
		ReviewBy:    "2027-05-25",
	},
	{
		Name:        ArtifactsReviewMentions,
		Title:       "Artifact review @mentions",
		Description: "Enables @mentions inside Markdown artifact review comments with in-dialog autocomplete and submit-time notifications to readable mentioned users and agents. While off, autocomplete is hidden and review finalize does not send mention notifications.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#5114",
		Owner:       "artifacts",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        ArtifactsHTMLReviews,
		Title:       "HTML artifact interactive reviews",
		Description: "Enables interactive comment threads on HTML artifacts without republishing (shared review shell, sandboxed iframe bridge, private pending comments, atomic submit, live SSE invalidation, owner notices, and CLI --html retrieval/reply). Requires artifacts. While off, HTML discussion routes answer 404 and the HTML review UI and skill guides are hidden.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#11659",
		Owner:       "artifacts",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        ArtifactsApps,
		Title:       "Interactive artifact apps",
		Description: "Enables interactive typed actions on opted-in HTML artifacts (manifest v1 validation on finalize, signed adapter bindings, private viewer-to-owner action requests and responses, and web app shell). Independent of HTML reviews. While off, app routes answer 404 and app execution is disabled while expiry and cleanup continue.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12159",
		Owner:       "artifacts",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        ArtifactBuildPacks,
		Title:       "HTML artifact build packs",
		Description: "Enables versioned portable HTML artifact build-pack catalogs at Hub-wide and project-private scopes (validate, install, retire, export, read-only consumer list/download, admin UI, and agent CLI). While off, routes answer 404 and UI is hidden while stored catalog rows are preserved.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#13231",
		Owner:       "artifacts",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        ArtifactsLiveRefresh,
		Title:       "Artifact live refresh",
		Description: "Enables live version detection and safe in-place hot reload for versioned artifacts via the GET /api/v1/artifacts/{id}/changes SSE stream and web Live toggle. While off, the /changes SSE route answers 404 and the web Live toggle is hidden.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12794",
		Owner:       "artifacts",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        UserDeleteForceCascade,
		Title:       "Force user delete",
		Description: "Lets an admin delete a user who has agents: DELETE /api/v1/users/{id}?force=true revokes the user's authority at once (status deleting, role bindings, access tokens, delegations), stops the user's agents through the agent delete, and removes the user once every agent is stopped or removed by an operator. Needs agent.delete on every one of those agents. While off, force is ignored (a user with agents is refused as before) and the deletion resource answers 404; a deletion accepted while it was on runs to completion.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#2143",
		Owner:       "authz",
		ReviewBy:    "2027-01-31",
	},
	{
		Name:        AgentPlugins,
		Title:       "Agent Plugins (native install)",
		Description: "Installs Agent Plugins 1.0.0 bundles declared in a template's agent_plugins into harnesses that support them natively (codex, copilot, muse-code, claude). While off, agent_plugins is ignored with a start warning and previously installed plugins are removed at the next start.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#4933",
		Owner:       "harness",
		ReviewBy:    "2027-01-13",
	},
	{
		Name:        SecretRotation,
		Title:       "Server keyring (session cookie pilot)",
		Description: "Lets a hub start with a versioned keyring file (server.keyring_file). In this release only web session cookies use it: several signing generations can be read at once, with deadlines, while every other purpose keeps the legacy server secret. The keyring file is checked at startup: a hub with a keyring file refuses to start while it is off. It also gates the admin key status endpoint (GET /api/v1/admin/keys/status), checked on every request, so turning it off hides that endpoint at once. Full server-secret rotation is not available yet.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#1530",
		Owner:       "secret-rotation",
		ReviewBy:    "2027-01-31",
	},
	{
		Name:        ContentHashV2,
		Title:       "Content hash v2 (paths and modes)",
		Description: "While on (the default), template and harness-config commits record a content hash that covers each file's path and executable bit as well as its content, so a rename-only or chmod-only commit changes the hash and a client that diffed against the earlier version gets 409 instead of overwriting it. While off, commits record the earlier hash, which covers file contents only: a rename-only or chmod-only re-upload is not visible to the hub's expected-hash check, as before. CLIs and agent images older than the release that added it compare their own contents-only hash with the hub's and prompt interactively or, without a terminal, fail scion start, resume and create with -t for a template they also have locally (unless --no-upload or --yes is passed); disable this experiment if older clients still talk to this hub. Skill hashes do not change either way.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#5658",
		Owner:       "templates",
		// ptone/scion#5995 removes the gate.
		ReviewBy: "2027-01-21",
	},
	{
		Name:        SkillContentHashV2,
		Title:       "Skill content hash v2 (paths and modes)",
		Description: "While on, skill resolve and skill version responses also carry contentHashV2, a skill content hash that covers each file's path and executable bit as well as its content, and the hub accepts either hash form for an @sha256: version and for a pinned registry hash, so a skill can be pinned by a hash that a rename-only or chmod-only change would break. A federated skill is also checked against the hashes the hub recomputes from the registry's file list, and fails if the registry's claimed hash disagrees; a pinned registry must list a hash for every file, and a skill that sends no content hash and lists no per-file hashes is rejected from any registry. contentHash stays the earlier hash (file contents only), which older brokers verify and existing pins hold. While off, responses are unchanged and pins match the earlier hash only. Brokers at or after this release verify contentHashV2 whenever a response carries it.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#5935",
		Owner:       "skills",
		// ptone/scion#5995 makes it the default and removes the gate.
		ReviewBy: "2027-01-24",
	},
	{
		Name:        ReincarnateHarnessSwitch,
		Title:       "Reincarnate harness switch",
		Description: "Lets scion reincarnate --harness <harness-config> move an agent to another harness config in place, keeping its identity, workspace, branch, conversations and history. The agent's home directory is deleted and rebuilt for the new harness config: the harness session and transcripts, memory edits, tools and caches installed in the home, shell history and dotfile edits are lost, and there is no rollback; the handoff is the only continuity. The dry run and the real request both show this warning. Supported on the runtimes the agent's Runtime Broker advertises for home reset. While it is off, a reincarnate request that names a harness config is refused with 400 experiment_disabled.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7757",
		Owner:       "lifecycle",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        ImageTagSetting,
		Title:       "Image tag setting",
		Description: "Lets the image_tag setting choose the tag of the bundled scion-* agent images whose tag is latest or absent: \"version\" selects the hub binary's release version (vX.Y.Z, vX.Y.Z-preview.N, vX.Y.Z-rc.N or nightly-YYYYMMDD; latest for any non-release build), any other value is a literal tag. Images with another tag, a digest, or a registry host are left alone, except exactly <image_registry>/scion-<name> (latest or untagged), the form the image_registry rewrite produces, which is retagged too. While it is off, image_tag is ignored and image references are unchanged; a hub save that sets image_tag is refused, and a settings-file or environment value is reported at startup. Maintenance builds and the system image build keep latest. Agents need images built for that tag (image-build/README.md, \"Build images for a release\").",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#6625",
		Owner:       "hub",
		ReviewBy:    "2027-02-05",
	},
	{
		Name:        ImageTagVersionDefault,
		Title:       "Image tag version default",
		Description: "When image_tag is unset, a release build of the hub (vX.Y.Z, vX.Y.Z-preview.N, vX.Y.Z-rc.N or nightly-YYYYMMDD) uses its own version as the tag of the bundled scion-* agent images whose tag is latest or absent, so agents run the images published for that release; development and other non-release builds keep latest. Any set image_tag wins (image_tag: latest opts out), even while hub.image_tag_setting is off. While it is off, an unset image_tag leaves image references unchanged.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#6625",
		Owner:       "hub",
		ReviewBy:    "2027-02-05",
	},
	{
		Name:        ImageDigestPinning,
		Title:       "Image digest pinning",
		Description: "Pins bundled scion-* agent images whose tag is latest or absent to immutable @sha256:<digest> references from a deploy-time manifest (SCION_IMAGE_DIGESTS_FILE or server.hub.image_digests_file) on create, start, and restart dispatch across all runtimes. Explicit non-latest tags, user-supplied digests, and non-bundled images are preserved untouched. While it is off, no digest rewriting occurs and imageDigests is omitted from broker dispatch payloads.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#6858",
		Owner:       "hub",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        RuntimeOrphanReconcile,
		Title:       "Runtime orphan report",
		Description: "Reports runtime objects (containers, pods, Cloud Run instances) that no Hub agent owns, from each Runtime Broker heartbeat's complete inventory: a warning log per new orphan, the scion.hub.runtime_orphans gauge and GET /api/v1/admin/runtime-orphans. Report only; nothing is stopped or deleted. While it is off, nothing is classified or recorded and the route answers 404.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7930",
		Owner:       "cloudrun-runtime",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        IdleSuspend,
		Title:       "Idle suspend and auto-wake",
		Description: "An agent the hub suspended (because it was idle or stalled) is resumed automatically when a direct message, mention, notification or scheduled message arrives for it, with no --wake needed; the sender only needs permission to message it. Also gates the idle auto-suspend sweep (server.hub.auto_suspend_idle and server.hub.idle_suspend_after) and converting a hub suspension to a user suspension via suspend. Agents a user suspended are never woken this way, and held agents never are. While it is off, nothing is idle-suspended or woken without an explicit wake. The web layer offers Keep suspended on an agent the hub suspended.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7826",
		Owner:       "lifecycle",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        SessionStartStallDetection,
		Title:       "Harness session-start stall detection",
		Description: "Detects agents whose hook-capable harness starts its container/tmux session but never reaches SessionStart within ReadyDeadline. While on, sciontool keeps local activity initializing and reports readiness failure instead of falling through with 'assuming ready', and the Hub transitions the agent to running/stalled (stalled_from_activity=initializing, stall_reason=session_start_timeout) with automatic retraction on late SessionStart. While off, legacy 'assuming ready' fallback and Hub behavior are unchanged.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#13099",
		Owner:       "lifecycle",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        PreserveRefreshedAuthOnResume,
		Title:       "Preserve refreshed harness auth files on resume",
		Description: "Preserves newer, valid in-container OAuth credential files across agent resume for harnesses with refreshable auth file secrets instead of unconditionally overwriting them with the Hub's stored copy. Rotating the secret on the Hub (newer UpdatedAt) still overwrites stale in-container files. While off, resume staging unconditionally overwrites target files as before.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#13098",
		Owner:       "auth",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        AuthSecretRefreshWriteback,
		Title:       "Key-scoped CAS auth-refresh secret write-back",
		Description: "Allows running non-shell agents to write back refreshed OAuth credential files to explicitly opted-in Hub secrets (allow_auth_refresh=true) via POST /api/v1/agents/{id}/auth-refresh/{key} using version compare-and-swap, keeping Hub secrets fresh for newly created agents without broad secret-write permissions. While off, the endpoint fails closed and the container watcher is disabled.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#13098",
		Owner:       "auth",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        NativeSuspend,
		Title:       "Native runtime suspend",
		Description: "A user suspend and the hub's idle or stalled auto-suspend dispatch the Runtime Broker's POST /api/v1/agents/{id}/suspend route instead of /stop. A runtime that supports native suspend checkpoints the agent and releases its compute, keeping it resumable; a broker whose runtime does not answers as for a stop, and the hub treats the suspend as a stop. While it is off, every suspend dispatches /stop.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "GoogleCloudPlatform/scion#5887",
		Owner:       "lifecycle",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        SubstrateSnapshots,
		Title:       "Substrate snapshot tagging and revert",
		Description: "Enables Agent Substrate snapshot tagging (POST /api/v1/agents/{id}/snapshot-tag), in-place rollback (POST /api/v1/agents/{id}/revert), and spawning agents from a Substrate source_tag (config.substrate.source_tag). While off, snapshot-tag and revert routes answer 404 experiment_disabled, and creating an agent with config.substrate.source_tag is refused with 412 experiment_disabled.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "GoogleCloudPlatform/scion#7085",
		Owner:       "lifecycle",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        SystemOne,
		Title:       "System One message guardrails",
		Description: "Enables Hub-scoped System One provider instance administration and probing (/api/v1/admin/system-one/instances[/{name}[/probe|/projects]], /api/v1/admin/system-one/adapters, /api/v1/projects/{id}/system-one/instances[/{name}], GET /api/v1/projects/{id}/system-one/available-instances when hub.message_policies is also on, admin web UI, and scion admin system-one instance create|list|delete|probe), with runtime probe evaluations bounded by server.hub.system_one.max_eval_time. While off, the System One admin and project routes answer 404, the admin web page is hidden, and stored provider instances are kept.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8044",
		Owner:       "system-one",
		ReviewBy:    "2027-02-15",
	},
	{
		Name:        SystemOneEvaluate,
		Title:       "Standalone System One evaluation",
		Description: "Enables project-scoped standalone System One evaluations (POST /api/v1/projects/{id}/system-one/evaluations and scion system-one evaluate) for opted-in projects using hub-credentialed instances. Default off; requires hub.system_one to be enabled as well. While either flag is off, the standalone evaluation route answers 404.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10138",
		Owner:       "system-one",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        SystemOneBatching,
		Title:       "System One multi-question batching",
		Description: "Enables fusing compatible reached System One judgment steps across message policies into single multi-question provider requests on attested model configurations. Default off; server-only and evaluated dynamically via Engine.SetBatchingEnabled without restart. While off, all judgment steps execute via singleton/group evaluation.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10061",
		Owner:       "system-one",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        ChatTriggers,
		Title:       "Conversation chat trigger source",
		Description: "Enables binding group/topic conversations as trigger sources, authoring triggers with source.kind=chat, and emitting typed chat.message.* events on group conversation posts. Requires hub.triggers to be enabled as well: the hub checks both flags server-side, while the web flag affects presentation only. While off, binding routes answer 404, chat triggers cannot be authored, the web editor hides the chat source kind and facts palette, and the group post path performs zero binding store reads or emissions.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10048",
		Owner:       "triggers",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        ChatTriggersDirect,
		Title:       "Direct conversation chat trigger source",
		Description: "Enables project-wide opt-in for native user-to-agent direct (1:1 DM) conversations to emit chat.message.text trigger events and authorize user-initiated react triggers on DMs. Requires hub.triggers and hub.chat_triggers to be enabled as well. Server-only; while off, direct conversations emit zero events and perform zero opt-in store reads.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12066",
		Owner:       "triggers",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        GitHubTriggers,
		Title:       "GitHub App events as triggers",
		Description: "Routes GitHub App webhook deliveries into the trigger system and enables GitHub trigger authoring, presets, App readiness reporting, and primary-project repository routing. Requires hub.triggers to be enabled as well: the hub checks both flags server-side, while the web flag affects presentation only. While off, the webhook route keeps returning ignored for content events, github triggers cannot be created, presets/status/settings/repo-routing routes answer 404, the web section is hidden, and existing github triggers and queued events wait.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#836",
		Owner:       "triggers",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        HubPublicIngress,
		Title:       "Public unauthenticated ingress behind IAP",
		Description: "Activates the public_ingress role of the Hub's shared host-role guard on :8080 when server.hub.public_ingress.url is configured, confining that hostname to an explicit allowlist of session-less endpoints (health, OIDC discovery/JWKS, and signed inbound webhooks) with credential stripping and auth-middleware hard-stops. While off, server.hub.public_ingress.url is not activated.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#11037",
		Owner:       "auth",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        JiraIntegration,
		Title:       "Jira Cloud integration",
		Description: "Enables Jira Cloud site configuration, webhook secret rotation, Atlassian service account pool management, project Jira links and bindings, agent credential and Rovo MCP delivery, and the Admin and Project Jira UI surfaces. Server layer: while off, all Jira routes answer 404 and agent dispatch injects nothing. Web layer: controls visibility of the Admin Jira tab and Project Settings Jira card.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10054",
		Owner:       "integrations",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        JiraTriggers,
		Title:       "Jira Cloud events as triggers",
		Description: "Routes Jira Cloud webhook deliveries into the trigger system and enables Jira trigger authoring, presets, and per-project Jira trigger settings. Requires hub.triggers and hub.jira_integration to be enabled as well: the hub checks all three flags server-side, while the web flag affects presentation only. While off, the webhook route verifies deliveries then returns ignored, jira triggers cannot be created, per-project Jira trigger settings answer 404, the web source card is hidden, and existing jira triggers and queued events wait.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10055",
		Owner:       "integrations",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        SCIMProvisioning,
		Title:       "SCIM 2.0 provisioning",
		Description: "Enables SCIM 2.0 user and group provisioning, SCIM operational configuration, SCIM bearer token management, and the Admin SCIM UI surfaces. Server layer: while off, all SCIM admin and provisioning routes answer 404. Web layer: controls visibility of the Admin SCIM management UI.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "GoogleCloudPlatform/scion#6159",
		Owner:       "identity",
		ReviewBy:    "2027-06-01",
	},
	{
		Name:        Triggers,
		Title:       "Triggers and webhook endpoints",
		Description: "Lets projects define webhook endpoints and event triggers that deliver messages to agents when matching signed webhooks arrive. Server layer: while off, /api/v1/hooks/{id} and all /webhook-endpoints, /triggers and /trigger-events routes answer 404, and the trigger delivery drainer and fire-lease reaper do not register. Web layer: exposes the flag for UI presentation.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7961",
		Owner:       "triggers",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        TriggerAutoPause,
		Title:       "Trigger repeated-error auto-pause",
		Description: "Automatically pauses an active trigger with status_reason=repeated_errors after consecutive failed or refused fire outcomes reach the threshold within the rolling error window. Per-event refusals (bot sender, stale replay) and Hub-reaped fires do not count. Server-layer only, default off, and requires hub.triggers. Consecutive error counters are maintained regardless so enabling the flag acts on recent history.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8587",
		Owner:       "triggers",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        TriggerFireReclaim,
		Title:       "Trigger fire pre-delivery reclaim",
		Description: "Reclaims expired-lease offline-retry trigger fires back to waiting when delivery_started_at is unset (or transitions TTL-elapsed ones to expired) instead of marking them failed. Server-layer only, default off, and requires hub.triggers. Enable only after all Hub replicas are upgraded to a version carrying this flag, and disable before downgrading any Hub replica.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10607",
		Owner:       "triggers",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        TriggersTargetAgentRead,
		Title:       "Target-agent read access to triggers",
		Description: "Allows an agent in the same project that is the stored AgentID target of a trigger's message action to call get and history on that trigger read-only, even when another principal holds the trigger (for example after rule-proposal approval). Server-layer only, default off, and requires hub.triggers. Mutations, list, render, simulate, and events remain unchanged. While off, agent callers can only read triggers they hold.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#11609",
		Owner:       "triggers",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        TriggerNoMatchTrace,
		Title:       "Trigger no-match event trace",
		Description: "Persists a content-free no-match summary on trigger events that match no trigger, surfaces it as noMatch on GET trigger-events/{id} (filtered to readable triggers for agent callers), and prints it in scion trigger event get. Server-layer only, default off, and requires hub.triggers.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9780",
		Owner:       "triggers",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        MessagePolicies,
		Title:       "Project message policies",
		Description: "Enables project-scoped message policies on outbound agent messages to users, conversations, choice prompts, agent-to-agent DMs, and mention deliveries (agent_to_user, agent_to_conversation, agent_dm, mention_delivery) (/api/v1/projects/{id}/message-policies[/{policyId}[/test|/decisions]] and scion message-policy), with shadow and enforce modes and content-free decision records. Uncovered agent paths (group_post, group_set, mention_fanout) are reported in coverage.uncovered_agent_paths. Server layer: while off, the routes answer 404, the gate evaluates nothing and stored policies and decisions are kept. Web layer: exposes the flag for UI presentation.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8047",
		Owner:       "system-one",
		ReviewBy:    "2027-02-15",
	},
	{
		Name:        TemplateConfigValidation,
		Title:       "Template agent config validation",
		Description: "Validates template agent config files (scion-agent.{yaml,yml,json}) against the agent v1 JSON schema on template commits and imports. While off, schema violations are logged as warnings and still accepted; while on, invalid agent configs are refused with HTTP 422 (invalid_agent_config).",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7579",
		Owner:       "templates",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        ExecContainers,
		Title:       "Execution containers",
		Description: "Lets users start execution containers (--harness shell) and register one in their profile as their default execution container. While off, creating execution containers is refused, GET/PUT /api/v1/users/me/exec-container answer 404, and existing execution containers keep all human-only protections.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8812",
		Owner:       "@ptone",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        CommandRequests,
		Title:       "Approved command execution",
		Description: "Lets agents propose commands for a named human to approve and run once in that human's execution container over Conduit. Requires hub.exec_containers and hub.conduit. While off, command-request routes answer 404 and new command-run dispatches are refused.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9278",
		Owner:       "@ptone",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        ConversationWatch,
		Title:       "Conversation watch",
		Description: "Long-poll conversation watch endpoint (GET /api/v1/conversations/{id}/watch) for receiving new conversation messages with low latency.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8136",
		Owner:       "hub",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        ViewAsMember,
		Title:       "View as member",
		Description: "Hub admins can switch their browser session to view the hub as a member: hub-level admin grants are dropped for that session (API and UI), project memberships are kept. Exiting is always possible.",
		Default:     true,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8648",
		Owner:       "@ptone",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        AccessConstraints,
		Title:       "Access constraints",
		Description: "Enables the access constraints management API (/api/v1/admin/access-constraints* and /api/v1/admin/access-constraint-previews*) and Web UI. Server layer: while off, management and preview routes answer 404, while any stored access constraints remain unconditionally enforced in authorization and group-mutation guards (never widening access). Web layer: hides Access Constraints navigation, pages, and cross-links while off.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9080",
		Owner:       "authz",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        AgentPolicyTelemetryEnforcement,
		Title:       "Hub-enforced telemetry",
		Description: "Lets a hub operator set telemetry.enforced in operational settings to make telemetry mandatory across all dispatched agents, overriding project and requester disable settings.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9370",
		Owner:       "@ptone",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        LogQueryHTTP,
		Title:       "Log query HTTP adapter",
		Description: "Reads the logs shown in the web UI (agent logs, message logs and Admin Diagnostics) from the log query adapter at SCION_LOG_QUERY_URL instead of Cloud Logging. While off, or without an adapter, logs are read from Cloud Logging as before.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "GoogleCloudPlatform/scion#7833",
		Owner:       "telemetry",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        LargeUploads,
		Title:       "Large file uploads",
		Description: "Enables HA-safe, resumable chunked web uploads up to 1 GiB for chat attachments and project workspace / shared-directory files. While off, upload-session routes answer 404 experiment_disabled and the web UI keeps single-request uploads.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#8654",
		Owner:       "uploads-owner",
		ReviewBy:    "2027-02-25",
	},
	{
		Name:        ConversationLifecycle,
		Title:       "Conversation lifecycle",
		Description: "Enables conversation delete, archive, unarchive, and bulk inactivity cleanup on /api/v1/conversations and web chat lifecycle menus/archived view (ptone/scion#9841). While off, lifecycle routes answer 404 and web affordances stay hidden.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#9841",
		Owner:       "native-chat",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        SCMMultiProvider,
		Title:       "Multi-provider SCM",
		Description: "Enables multi-provider SCM imports (GitLab, Azure DevOps, Bitbucket), GET /api/v1/scm/providers, multi-provider web UI presentation, and Hub-side per-provider git HTTPS clone/pull credentials (GITLAB_TOKEN, AZURE_DEVOPS_EXT_PAT, BITBUCKET_TOKEN, or convention keys; ptone/scion#1421). While on, GITHUB_TOKEN is no longer offered to non-GitHub or self-hosted/non-SaaS remotes on Hub-side git operations; in-container git still uses GITHUB_TOKEN until a follow-up. While off, only GitHub is default-allowed, GET /api/v1/scm/providers answers 404, web UI shows GitHub-only presentation, and git credential resolution is unchanged.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#1421",
		Owner:       "@ptone",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        ProjectSSHKey,
		Title:       "Project SSH git keys",
		Description: "Enables dedicated project-scoped SSH keys and pinned known_hosts management (/api/v1/projects/{id}/git/ssh-key and ssh-known-hosts) for SSH git remotes (ptone/scion#1421). While off, SSH key endpoints answer 404 and SSH remotes stay refused.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#1421",
		Owner:       "auth",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        ProjectTemplateBundles,
		Title:       "Project template bundles",
		Description: "Enables exporting projects as portable .scion-project.tgz template bundles and importing them as new projects or Hub project templates (ptone/scion#1174). Gates the project export wizard, new-project import inspection panel, and post-import checklist banner (LayerWeb) as well as export and import endpoints (LayerServer). While off, export and import endpoints answer 404.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#1174",
		Owner:       "@ptone",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        ProjectTemplateOverrides,
		Title:       "Project per-template overrides",
		Description: "Enables project-level per-template overrides (templateOverrides) for harnessConfig, model, and thinkingLevel without modifying templates (ptone/scion#7880). Gates the Project Settings editor and Create Agent inherited placeholders (LayerWeb) as well as settings API responses, PUT validation, and agent config derivation (LayerServer). While off, templateOverrides is omitted from settings responses, rejected on PUT, and skipped during agent config derivation.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#7880",
		Owner:       "@ptone",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        ProjectApplications,
		Title:       "Scion applications",
		Description: "Enables Scion Applications (ptone/scion#11027): binding a project to a git-versioned application with immutable read-only snapshot mounts, app-managed resources, and PATH tool delivery. Requires project.template_bundles. While off, app endpoints answer 404, dispatch sends no app snapshot, and existing bindings/managed_by markers stay inert until re-enabled.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#11027",
		Owner:       "@ptone",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        ChatReactions,
		Title:       "Native chat emoji reactions",
		Description: "Enables semantic, agent-readable emoji reactions on native chat messages (ptone/scion#1039). While off, reaction routes answer 404 experiment_disabled, read enrichment is omitted, and reaction UI stays hidden.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#1039",
		Owner:       "chat-reactions-owner",
		ReviewBy:    "2027-03-01",
	},
	{
		Name:        RuleProposals,
		Title:       "Agent rule proposals",
		Description: "Routes agent-authored trigger mutations outside the CEL-only message-to-self carve-out through pending rule proposals with human approval decision cards (ptone/scion#10465). While off, agent trigger authoring is unchanged and /rule-proposals routes answer 404.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10465",
		Owner:       "triggers",
		ReviewBy:    "2027-05-31",
	},
	{
		Name:        WorkspaceMigration,
		Title:       "Shared workspace migration",
		Description: "Enables in-place migration of hub-managed shared-workspace projects to clone-per-agent while preserving the previous workspace as a shared directory (ptone/scion#10857). While off, migration routes answer 404 and the migration UI is hidden.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#10857",
		Owner:       "workspace",
		ReviewBy:    "2027-03-04",
	},
	{
		Name:        K8sOCIImageVolumes,
		Title:       "Kubernetes OCI image volumes",
		Description: "Lets Kubernetes agents mount read-only OCI images as volumes. Requires node runtime support and cluster admission. When off, brokers refuse new starts and restarts requesting these volumes; running agents are unchanged.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "GoogleCloudPlatform/scion#7849",
		Owner:       "runtime-broker",
		ReviewBy:    "2027-03-24",
	},
	{
		Name:        DockerSandboxRuntime,
		Title:       "Docker Sandboxes runtime",
		Description: "Lets a Runtime Broker start agents on the docker-sandbox runtime, which runs each agent in a Docker Sandboxes microVM (its own kernel, deny-by-default egress) through the local sbx CLI, without root or sudo for the agent. A profile selects it with a runtime of type docker-sandbox; it is never auto-detected. While off, brokers refuse to start agents on it with experiment_disabled; agents already running are not stopped.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "GoogleCloudPlatform/scion#6699",
		Owner:       "runtime-broker",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        BrokerLayoutRepair,
		Title:       "Broker layout auto-repair",
		Description: "Allows Runtime Brokers to automatically repair proven user-private group-writable private-state directories and migrate retired regular-file .scion project markers at launch time (ptone/scion#11165). While off, brokers never mutate layout state and refuse affected launches.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageBeta,
		Issue:       "ptone/scion#11165",
		Owner:       "runtime-broker",
		ReviewBy:    "2027-06-01",
	},
	{
		Name:        UATSecretReadSelector,
		Title:       "UAT secret-read selector",
		Description: "Allow user access tokens to carry project:secret_read, so tokens can create and reincarnate full agents. Turning this off strips project.secret_read from live tokens and blocks new mints, but does not retroactively strip delegation edges of agents already created while it was on.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#11442",
		Owner:       "auth",
		ReviewBy:    "2027-03-09",
	},
	{
		Name:        AgentVersionSkewVisibility,
		Title:       "Agent version skew visibility",
		Description: "Surfaces active running agents whose reported image or sciontool build differs from the Hub or broker version in the health summary and scion doctor (ptone/scion#6858). While off, agent_version_skew and agent_image_version_mismatch attention items are omitted.",
		Default:     true,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#6858",
		Owner:       "version-skew-owner",
		ReviewBy:    "2027-06-14",
	},
	{
		Name:        VoiceMode,
		Title:       "Voice Mode",
		Description: "Enables the shared Hub WebSocket voice endpoint (/api/v1/voice/ws), user-owned personal live-agent delegate principal and delegate DM reply routing, hands-free automatic turn detection (auto_turns session capability), verified reply recall (scion.voice.v1.recall, read-only read_context tool, and delegate source reads), optional single-reply spoken summary rendering (reply_renderer_v1 when explicitly configured with provider, model, and dedicated summary API key), sparse user-confirmed personal memory (/api/v1/voice/memory*, bounded startup hydration, cross-Hub invalidation, and Profile -> Voice -> Memory), and Voice Mode UI surfaces (ptone/scion#12179, ptone/scion#12181, ptone/scion#12447, ptone/scion#12464, ptone/scion#12544, ptone/scion#12551, ptone/scion#12668). While off, voice, recall, reply rendering, personal memory, and delegate endpoints fail closed without erasing stored records or affecting ordinary Chat or agent DMs.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12179",
		Owner:       "voice-mode",
		ReviewBy:    "2027-06-19",
	},
	{
		Name:        VoiceDebugTranscript,
		Title:       "Voice Mode debug transcript log",
		Description: "Gates the opt-in, per-user, time-limited Voice Mode debug transcript log (ptone/scion#12597). Requires `hub.voice_mode`. Default off and denied to test admins: while either flag is off, debug transcript capture, wire capability negotiation, and endpoints fail closed.",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12597",
		Owner:       "voice-mode",
		ReviewBy:    "2027-06-23",
	},
	{
		Name:        HubMultiIdentity,
		Title:       "Multi-Identity User Profiles",
		Description: "Allow one Scion user profile to link multiple Google identities, choose a primary identity, and merge duplicate profiles (ptone/scion#12661).",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12661",
		Owner:       "hub-auth",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        HubCLIReleases,
		Title:       "Hub CLI Release Hosting",
		Description: "Host and mirror matching Scion CLI release archives on the Hub for authenticated user downloads and CLI auto-update (ptone/scion#12743).",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageBeta,
		Issue:       "ptone/scion#12743",
		Owner:       "distribution",
		ReviewBy:    "2027-03-31",
	},
	{
		Name:        UserPresence,
		Title:       "Scion-wide user presence",
		Description: "Enables Scion-wide coarse Active/Away user presence leases, project-scoped presence snapshots and SSE updates, and the Profile Settings presence visibility preference (ptone/scion#12774). While off, presence endpoints fail closed with 404 and the Profile presence card is hidden.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12774",
		Owner:       "presence",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        PresenceTriggers,
		Title:       "User presence trigger source",
		Description: "Enables the built-in user_presence trigger source kind, authoring non-dispatch message triggers with source.kind=user_presence, and enqueuing debounced user_presence.online / user_presence.offline edge events (ptone/scion#12774). Requires hub.triggers and hub.user_presence; also acts as the Hub-admin global disable switch.",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12774",
		Owner:       "presence",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        Desktops,
		Title:       "Project Desktops",
		Description: "Enable project-scoped Linux desktops with authenticated viewing, flat broker workload opt-in, and exclusive operator control handoff (ptone/scion#12795).",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12795",
		Owner:       "vdi-desktops",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        DesktopsBrokerBudget,
		Title:       "Desktop broker budget admission",
		Description: "Admit desktops on a mixed Runtime Broker against the broker's shared CPU/memory budget ledger (desktopBudget broker setting). While off, a broker with a configured budget refuses new desktop placement (ptone/scion#12807).",
		Default:     false,
		Layers:      []Layer{LayerServer},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#12807",
		Owner:       "vdi-desktops",
		ReviewBy:    "2027-06-30",
	},
	{
		Name:        APIRateLimits,
		Title:       "Hub API rate limiting",
		Description: "Enforce synchronous Hub-wide and per-project HTTP API request rate limits on /api/v1/* using per-replica in-memory token buckets configured via admin server-config api_rate_limits and per-project settings (ptone/scion#302, ptone/scion#13349).",
		Default:     false,
		Layers:      []Layer{LayerServer, LayerWeb},
		Stage:       StageAlpha,
		Issue:       "ptone/scion#13349",
		Owner:       "tokenomics",
		ReviewBy:    "2027-06-30",
	},
}

// compiledRetired lists names that PUT rejects true/false for, ignores and
// prunes if still stored, and that must never be reused.
//
// Retiring or graduating an experiment also requires removing its entry from
// testAdminExperimentPolicy in pkg/hub/test_admin_policy.go; otherwise the
// TestAdminPolicy classification check reports a stale entry and fails.
var compiledRetired = []string{
	"web.access_boundaries_read",
	"web.access_boundaries_authoring",
	// Graduated: the terminal workspace is always on (ptone/scion#4917).
	"web.terminal_workspace",
	// Graduated: project thread groups are always on (ptone/scion#5546).
	"hub.chat_thread_groups",
	// Replaced by web.decisions (ptone/scion#8223).
	"web.chat_choices",
	"web.project_decisions",
	// Graduated: unified filter query dialect is always on (ptone/scion#9034).
	"filters.query_dialect",
	// Graduated: authorization decision audit v2 is always on (ptone/scion#9483).
	"hub.authorization_decision_audit_v2",
	// Graduated: gs:// link previews are always on (ptone/scion#9482).
	"web.gcs_links",
	// Graduated: starred messages in native chat are always on (ptone/scion#9485).
	"web.chat_starred_messages",
	// Graduated: scheduled send in native chat is always on (ptone/scion#9484).
	"web.chat_scheduled_send",
	// Graduated: hidden-tab SSE stream close is always on (ptone/scion#11436).
	"web.sse_hidden_tab_close",
	// Graduated: asynchronous agent create is always on (ptone/scion#11436).
	"hub.async_agent_launch",
	// Graduated: asynchronous agent start is always on (ptone/scion#11436).
	"hub.async_agent_start",
	// Graduated: artifacts are always on (ptone/scion#11436, ptone/scion#11794).
	"hub.artifacts",
	// Graduated: automatic sponsor review grants for agent-owned artifacts are always on (ptone/scion#11436).
	"hub.artifact_sponsor_review_grant",
	// Graduated: flat Runtime Brokers are always on (ptone/scion#11760).
	"hub.flat_runtime_brokers",
	// Graduated: graphical artifact review editor is always on (ptone/scion#5920).
	"web.artifact_review_editor",
	// Graduated: agents list column picker is always on (ptone/scion#12178).
	"web.agents_column_picker",
	// Retired: replaced by the server.hub.branding.agent_badges Appearance setting (ptone/scion#12252).
	"web.agent_badges",
	// Retired: consolidated into hub.voice_mode (ptone/scion#12668).
	"hub.voice_auto_turn_detection",
	"hub.voice_recall",
	"hub.voice_reply_renderer",
	"hub.voice_memory",
}

// Registry is an immutable, validated set of experiments. It is the only way
// to read them: there are no package-level Lookup/All functions, so hub code
// cannot bypass the instance it was given, and tests using t.Parallel()
// cannot affect each other through a shared global.
type Registry struct {
	byName  map[string]Experiment
	ordered []Experiment
	retired map[string]bool
}

// NewRegistry validates active and retired together and returns an error on
// the first invariant violation:
//   - names are unique and match NamePattern
//   - no active name appears in the retired list
//   - every entry has a non-empty Title, Description, Issue and Owner, at
//     least one Layer, a ReviewBy matching YYYY-MM-DD, and a recognized Stage
//
// The returned Registry owns a private copy of each entry's Layers slice, so
// mutating a slice the caller passed in afterward cannot affect the Registry.
func NewRegistry(active []Experiment, retired []string) (*Registry, error) {
	retiredSet := make(map[string]bool, len(retired))
	for _, name := range retired {
		retiredSet[name] = true
	}

	byName := make(map[string]Experiment, len(active))
	ordered := make([]Experiment, 0, len(active))
	for _, e := range active {
		if !ValidName(e.Name) {
			return nil, fmt.Errorf("experiments: invalid name %q: must match %s", e.Name, NamePattern)
		}
		if _, dup := byName[e.Name]; dup {
			return nil, fmt.Errorf("experiments: duplicate name %q", e.Name)
		}
		if retiredSet[e.Name] {
			return nil, fmt.Errorf("experiments: %q is both active and retired", e.Name)
		}
		if e.Title == "" || e.Description == "" || e.Issue == "" || e.Owner == "" || e.ReviewBy == "" {
			return nil, fmt.Errorf("experiments: %q is missing a required field (title, description, issue, owner, review_by)", e.Name)
		}
		if len(e.Layers) == 0 {
			return nil, fmt.Errorf("experiments: %q has no layers", e.Name)
		}
		if _, err := time.Parse(reviewByLayout, e.ReviewBy); err != nil {
			return nil, fmt.Errorf("experiments: %q has an invalid review_by %q: must match YYYY-MM-DD", e.Name, e.ReviewBy)
		}
		if !validStages[e.Stage] {
			return nil, fmt.Errorf("experiments: %q has an invalid stage %q", e.Name, e.Stage)
		}
		e.Layers = slices.Clone(e.Layers)
		byName[e.Name] = e
		ordered = append(ordered, e)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })

	return &Registry{byName: byName, ordered: ordered, retired: retiredSet}, nil
}

// All returns every active experiment in stable order (by Name). The
// returned slice, and each entry's Layers slice, are copies: mutating either
// does not affect the Registry or any other caller's result.
func (r *Registry) All() []Experiment {
	out := slices.Clone(r.ordered)
	for i := range out {
		out[i].Layers = slices.Clone(out[i].Layers)
	}
	return out
}

// Lookup returns the named active experiment, or false if it is unknown or
// retired. The returned Experiment's Layers slice is a copy; mutating it
// does not affect the Registry or any other caller's result.
func (r *Registry) Lookup(name string) (Experiment, bool) {
	e, ok := r.byName[name]
	if ok {
		e.Layers = slices.Clone(e.Layers)
	}
	return e, ok
}

// IsRetired reports whether name was retired and must never resolve again.
func (r *Registry) IsRetired(name string) bool { return r.retired[name] }

// Resolve returns the effective value of the named experiment given the
// admin overrides and whether the overrides document is malformed: an
// unknown or retired name is off; a malformed document turns off every
// experiment with a server layer (fail closed); an override wins over the
// registry default. The hub and a separate relay both resolve through it.
func (r *Registry) Resolve(name string, overrides map[string]bool, malformed bool) bool {
	exp, ok := r.Lookup(name)
	if !ok {
		return false
	}
	if malformed && exp.HasLayer(LayerServer) {
		return false
	}
	if v, set := overrides[name]; set {
		return v
	}
	return exp.Default
}

// Retired returns every retired name in sorted order. The returned slice is
// a copy. Tests use it to check that a stored override for any retired name
// is ignored and pruned, without naming each retired experiment.
func (r *Registry) Retired() []string {
	out := make([]string, 0, len(r.retired))
	for name := range r.retired {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// defaultRegistry builds the production registry exactly once.
var defaultRegistry = sync.OnceValue(func() *Registry {
	r, err := NewRegistry(compiled, compiledRetired)
	if err != nil {
		// The invariant tests run this exact construction and fail first,
		// so an invalid compiled list never ships.
		panic(fmt.Sprintf("experiments: invalid compiled registry: %v", err))
	}
	return r
})

// Default returns the compiled production registry, built once. It panics if
// the compiled list is invalid.
func Default() *Registry { return defaultRegistry() }
