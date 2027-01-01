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

// Package store provides the persistence layer for the Scion Hub.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/google/uuid"
)

// AgentReportedRuntime aliases api.AgentReportedRuntime so store, Ent schema,
// Hub, and API layers share one type without conversion boilerplate.
type AgentReportedRuntime = api.AgentReportedRuntime

// Agent represents an agent record in the Hub database.
// This is the persistence model - for API responses, use api.AgentInfo.
type Agent struct {
	// Identity
	ID       string `json:"id"`       // UUID primary key
	Slug     string `json:"slug"`     // URL-safe slug identifier (unique per project)
	Name     string `json:"name"`     // Human-friendly display name
	Template string `json:"template"` // Template used to create this agent

	// Project association
	ProjectID string `json:"projectId"` // FK to Project.ID

	// Fixture is the creation-time test-identity provenance stamp. It is
	// written only at create, from the hub's server-side resolution
	// (pkg/hub/fixture_provenance.go), and no update path can change it.
	// json:"-": no request decodes it and no response carries it.
	Fixture FixtureProvenance `json:"-"`

	// Metadata (stored as JSON)
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Status
	Phase           string `json:"phase,omitempty"`           // Lifecycle phase (from state.Phase)
	Activity        string `json:"activity,omitempty"`        // Runtime activity (from state.Activity)
	ToolName        string `json:"toolName,omitempty"`        // Tool name when activity=executing
	ConnectionState string `json:"connectionState,omitempty"` // connected, disconnected, unknown
	ContainerStatus string `json:"containerStatus,omitempty"` // Container-level status
	RuntimeState    string `json:"runtimeState,omitempty"`    // Low-level runtime state
	ExitCode        *int   `json:"exitCode,omitempty"`        // Structured exit code from runtime (nil = unknown)
	ExitReason      string `json:"exitReason,omitempty"`      // Terminal reason (see state.ExitReason), e.g. "crashed", "preempted", "oom_killed"; "signaled" is agent-reported

	// Limits tracking (updated by sciontool status reports)
	CurrentTurns      int       `json:"currentTurns,omitempty"`
	CurrentModelCalls int       `json:"currentModelCalls,omitempty"`
	StartedAt         time.Time `json:"startedAt,omitempty"`

	// Stalled detection
	StalledFromActivity string     `json:"stalledFromActivity,omitempty"` // Activity before stalled; empty when not stalled
	StallReason         *string    `json:"stallReason,omitempty"`         // Specific stall reason (e.g. "session_start_timeout"); nil when unset
	SessionConfirmedAt  *time.Time `json:"-"`                             // When Hub confirmed harness session start for the current run

	// PriorActivity is a transient, non-persisted carrier populated by bulk
	// status-transition store methods (such as MarkStaleAgentsOffline) with the
	// row's pre-transition activity so callers can pass it to event publishers
	// without extra reads or changing Store method signatures.
	PriorActivity string `json:"-"`

	// ActivitySince is when Activity last changed value; nil when phase is
	// not running. The store manages it: UpdateAgent and CreateAgent ignore
	// the caller's value. It is internal (the idle-suspend grace reads it)
	// and not part of the API response.
	ActivitySince *time.Time `json:"-"`

	// SuspendReason is why the agent is suspended (state.SuspendReason:
	// user, self, idle, stalled, budget_exhausted); empty when it is not
	// suspended, or was suspended without a recorded reason. Written only by
	// UpdateAgentStatus (AgentStatusUpdate.SuspendReason) with the
	// suspended phase; UpdateAgent never writes it, and any write of a phase
	// other than suspended or starting clears it.
	SuspendReason string `json:"suspendReason,omitempty"`

	// SuspendPolicy controls whether the agent is exempt from automatic
	// suspension ("auto" or "never"). Written only at create (CreateAgent)
	// and by dedicated policy setters; UpdateAgent never writes it.
	SuspendPolicy string `json:"suspendPolicy,omitempty"`

	// Runtime configuration
	Image           string        `json:"image,omitempty"`
	Detached        bool          `json:"detached"`
	Runtime         string        `json:"runtime,omitempty"`         // docker, kubernetes, apple
	RuntimeBrokerID string        `json:"runtimeBrokerId,omitempty"` // FK to RuntimeBroker.ID
	WebPTYEnabled   bool          `json:"webPtyEnabled,omitempty"`
	ExposedPorts    []ExposedPort `json:"exposedPorts,omitempty"`
	TaskSummary     string        `json:"taskSummary,omitempty"`
	Message         string        `json:"message,omitempty"`

	// WorkspacePlacement is where the agent's last start placed its
	// workspace, as its broker reported it: api.WorkspacePlacementExport
	// (the broker's shared NFS export) or api.WorkspacePlacementLocal. ""
	// means unknown. CreateAgent and UpdateAgent never write it; the only
	// writer is SetAgentWorkspacePlacement, so a whole-row write holding an
	// older copy cannot clobber a newer report.
	WorkspacePlacement string `json:"workspacePlacement,omitempty"`

	// ReportedRuntime carries build provenance and capability tokens reported
	// by sciontool on the current run's initial startup status update. Written
	// only by UpdateAgentStatus (when non-nil) and cleared on fresh run start;
	// UpdateAgent never writes it.
	ReportedRuntime *AgentReportedRuntime `json:"reportedRuntime,omitempty"`
	// ReportedImageDigest is the resolved sha256 image digest reported by the
	// Runtime Broker for the current run. Written only by
	// SetAgentReportedImageDigest (fenced on RunID) and cleared on fresh run
	// start; UpdateAgent never writes it.
	ReportedImageDigest string `json:"reportedImageDigest,omitempty"`
	// StartupWarnings holds non-fatal startup warnings reported by sciontool
	// for the current run. Written only by UpdateAgentStatus (when non-nil)
	// and cleared on fresh run start; UpdateAgent never writes it.
	StartupWarnings []string `json:"startupWarnings,omitempty"`

	// Pinned placement (flat Runtime Brokers; .design/flat-runtime-brokers-contract.md
	// section 8). Empty means unpinned. Written only by CreateAgent (when
	// set) and SetAgentPinnedRuntimeTarget, never by UpdateAgent; untagged
	// so an API PATCH cannot set them. The pin is valid only while
	// PinnedRuntimeBrokerID == RuntimeBrokerID (see PinValid).
	PinnedRuntimeBrokerID   string `json:"-"`
	PinnedRuntimeTargetID   string `json:"-"`
	PinnedRuntimeTargetType string `json:"-"`

	// PinnedRuntimeTarget is the read-only view of the pinned placement above
	// (contract name pinnedRuntimeTarget), computed by the Hub for
	// responses (ComputeAgentPinnedRuntimeTarget); never persisted or
	// applied from a request.
	PinnedRuntimeTarget *api.PinnedRuntimeTarget `json:"pinnedRuntimeTarget,omitempty"`

	// Avatar is the resolved Hub-managed agent avatar assignment populated on
	// API responses when Hub agent avatars are enabled; never persisted on the
	// agents table (stored separately in agent_avatars).
	Avatar *ResolvedAgentAvatar `json:"avatar,omitempty"`

	// Enriched fields (populated by Hub when returning data, not persisted)
	Project           string `json:"project,omitempty"`           // Project name (resolved from ProjectID)
	ProjectSlug       string `json:"projectSlug,omitempty"`       // Project slug (resolved from ProjectID)
	RuntimeBrokerName string `json:"runtimeBrokerName,omitempty"` // Broker name (resolved from RuntimeBrokerID)
	HarnessConfig     string `json:"harnessConfig,omitempty"`     // Harness config name (resolved from AppliedConfig.HarnessConfig)
	HarnessAuth       string `json:"harnessAuth,omitempty"`       // Harness auth method (resolved from AppliedConfig.HarnessAuth)

	// Applied configuration (stored as JSON)
	AppliedConfig *AgentAppliedConfig `json:"appliedConfig,omitempty"`
	// EffectiveConfig is the broker's verified effective configuration for
	// one run (AgentEffectiveConfig), or nil. Written only by
	// SetAgentEffectiveConfig; never by UpdateAgent.
	EffectiveConfig *AgentEffectiveConfig `json:"-"`

	// PendingConfig holds config edits the hub stored instead of applying
	// (see AgentPendingConfig); nil when there are none. UpdateAgent writes
	// it with the rest of the row; UpdateAgentConfig writes it with the
	// applied config alone.
	PendingConfig *AgentPendingConfig `json:"pendingConfig,omitempty"`

	// Timestamps
	Created           time.Time `json:"created"`
	Updated           time.Time `json:"updated"`
	LastSeen          time.Time `json:"lastSeen,omitempty"`
	LastActivityEvent time.Time `json:"lastActivityEvent,omitempty"`
	DeletedAt         time.Time `json:"deletedAt,omitempty"`

	// Live work (ptone/scion#7855): written only by UpdateAgentStatus from
	// the container's heartbeat (AgentStatusUpdate.LiveWork); nil until the
	// first report. LastLiveProcessAt is any live work and guards
	// auto-suspend (HasRecentLiveWork); LastLiveWorkAt is live work that
	// suppresses STALLED and is read by the stall sweep.
	LastLiveProcessAt *time.Time `json:"lastLiveProcessAt,omitempty"`
	LastLiveWorkAt    *time.Time `json:"lastLiveWorkAt,omitempty"`

	// Ownership
	CreatedBy   string `json:"createdBy,omitempty"`
	OwnerID     string `json:"ownerId,omitempty"`
	MessageMode string `json:"messageMode"` // none, owner, direct, tree, project, hub

	// Ancestry chain for transitive access control.
	// Ordered list of ancestor IDs: [root, ..., parent].
	// Denormalized at creation time; immutable after creation.
	Ancestry []string `json:"ancestry,omitempty"`

	// Optimistic locking
	StateVersion int64 `json:"stateVersion"`

	// Reincarnation (design: agent-reincarnate, ptone/scion#1821).
	// Generation counts completed `scion reincarnate` migrations; a
	// brand-new agent starts at 1. ReincarnationState tracks an in-flight
	// reincarnation ("" when none is in flight) and is deliberately kept
	// separate from Phase, so existing phase consumers are unaffected.
	Generation         int    `json:"generation"`
	ReincarnationState string `json:"reincarnationState,omitempty"`
	// ReincarnationUpdatedAt is bumped ONLY by reincarnation-owned writes
	// (the claim, each worker step, and every terminal write) — unlike
	// Updated, which every broker heartbeat's UpdateAgentStatus also bumps.
	// The replica-safe sweep's agent-state backstop (design §3.4 Amendment
	// A6.6) keys on this instead of Updated. Nil means no reincarnation has
	// ever touched this agent.
	ReincarnationUpdatedAt *time.Time `json:"reincarnationUpdatedAt,omitempty"`

	// --- Async agent create (design §3.3) ---
	// These are the persisted launch_* columns. They are internal bookkeeping,
	// not the client-facing shape — untagged (json:"-") so they never leak
	// directly onto the wire. See Launch/AgentLaunch below for the
	// client-facing computed view derived from these columns.
	//
	// UpdateAgent (the whole-row CAS writer) never sets any of these from the
	// caller's struct: they are absent from its Ent builder chain entirely.
	// The only writers are BeginLaunch, BeginStartLaunch, MarkLaunchAccepted,
	// EndLaunch, EndLaunchWithCode, ApplyLaunchReport and RunLaunchReaperTick,
	// plus the narrow "clear launch_error / end an active launch" rule inside
	// UpdateAgent and UpdateAgentStatus when the written phase is "running"
	// (§3.3).
	LaunchAsyncOptIn   bool      `json:"-"`
	LaunchID           string    `json:"-"`
	LaunchRunID        string    `json:"-"` // the run the launch dispatched (agents.launch_run_id); "" when unknown
	LaunchState        string    `json:"-"` // "" | "active" | "ended"
	LaunchEndReason    string    `json:"-"`
	LaunchKind         string    `json:"-"` // "create" | "start" | "restart"
	LaunchDeadline     time.Time `json:"-"`
	LaunchLastReportAt time.Time `json:"-"`
	LaunchOwner        string    `json:"-"`
	LaunchSeq          int64     `json:"-"`
	LaunchStep         string    `json:"-"`
	LaunchError        string    `json:"-"`
	// LaunchCause is the fixed runtime cause code (api.BrokerRuntimeCause*)
	// a failed launch report gave for LaunchError, or "" (ptone/scion#4666).
	LaunchCause string `json:"-"`
	// LaunchPriorPhase is the effective resting phase a start or restart
	// launch began from (BeginStartLaunch; "" for a create launch). A
	// failed start-kind launch reads it to choose its end phase
	// (ptone/scion#4669).
	LaunchPriorPhase string `json:"-"`
	// LaunchRevokeOnFail is the Hub's decision, taken when a start launch
	// began, whether a failed end revokes the start's credential.
	LaunchRevokeOnFail bool `json:"-"`
	// LaunchResumePhase is the resume memory of a failed start: the resting
	// phase a start-kind launch began from when its failure left the row in
	// phase error, or "". Read it through EffectiveRestingPhase. Written by
	// the launch-ending writes of start-kind launches, and cleared by the
	// store on any write of a phase other than starting or error
	// (entc.ClearLaunchResumePhaseHook).
	LaunchResumePhase string `json:"-"`

	// RunID is the identity of the agent's current or most recent run
	// (ptone/scion#2550), minted by the Hub per create/start/restart
	// dispatch and carried on the runtime entry as the scion.run_id label.
	// "" for a row not dispatched since run IDs existed. Like the launch
	// columns, UpdateAgent never writes it; the only writer is SetAgentRunID,
	// so a concurrent whole-row CAS write cannot clobber it.
	RunID string `json:"-"`

	// PreviousRunIDs are the runs, oldest first, whose runtime entries may
	// still exist besides RunID's (ptone/scion#3097): SetAgentRunID appends
	// the run it replaced (see AppendPreviousRunID),
	// CompareAndSwapAgentRunID, which settles the run, clears them, and
	// RevertAgentRunID leaves them (so the list may also hold RunID). A
	// delete names each of them other than RunID. Like RunID, UpdateAgent
	// never writes it.
	PreviousRunIDs []string `json:"-"`

	// RunIDUpdatedAt is when RunID last changed to a different value
	// (ptone/scion#3661): every run-ID write that changes it sets it in the
	// same write, and no other write does. nil for a row whose RunID has not
	// changed since the column was added. Like RunID, UpdateAgent never
	// writes it.
	RunIDUpdatedAt *time.Time `json:"-"`

	// SSHHostKey is the authorized_keys line of the agent's SSH host key
	// for the run SSHHostKeyRunID. The reported host key is bound to the
	// reporting agent's current run: the only writer is SetAgentSSHHostKey,
	// and readers use it only while SSHHostKeyRunID equals RunID. Like
	// RunID, UpdateAgent never writes them.
	SSHHostKey      string `json:"-"`
	SSHHostKeyRunID string `json:"-"`

	// RunIntent is whether the agent should be running ("running" or
	// "stopped"); "" means unknown (NULL). RunIntentAt is the store-clock
	// time of the last intent write. Internal bookkeeping, untagged like the
	// launch columns. UpdateAgent and CreateAgent never write them; the only
	// writers are SetRunIntent, RevertRunIntent and BackfillRunIntent.
	RunIntent   RunIntent  `json:"-"`
	RunIntentAt *time.Time `json:"-"`
	// RunIntentMarkedAt equals RunIntentAt when the intent was last written
	// by code that maintains start claims (see RunIntentWrittenWithClaims).
	RunIntentMarkedAt *time.Time `json:"-"`

	// Start claim (see start_claim.go). StartClaimID is "" when no claim is
	// held. Internal bookkeeping, untagged like the launch columns.
	// UpdateAgent and CreateAgent never write them; the only writers are the
	// AgentStore start-claim methods and a launch's terminal write.
	StartClaimID            string          `json:"-"`
	StartClaimKind          StartClaimKind  `json:"-"`
	StartClaimState         StartClaimState `json:"-"`
	StartClaimOwner         string          `json:"-"`
	StartClaimTarget        string          `json:"-"`
	StartClaimAt            *time.Time      `json:"-"`
	StartClaimLeaseUntil    *time.Time      `json:"-"`
	StartClaimUnconfirmedAt *time.Time      `json:"-"`
	StartClaimHoldUntil     *time.Time      `json:"-"`
	// StartClaimLaunchID is the launch a create claim is linked to ("" when
	// none): only that launch's end settles the claim.
	StartClaimLaunchID string `json:"-"`

	// Idle auto-suspend delivery handshake (see idle_suspend.go).
	// LastDeliveryAt is the store-clock time an inbound item was last handed
	// to a running/starting agent; LastAttachedAt is the store-clock time an
	// attached terminal was last reported on a running/idle shell execution
	// container; IdleSuspendClaimUntil is the lease expiry of an in-flight
	// idle auto-suspend. Internal bookkeeping, untagged like the
	// start_claim_* columns; UpdateAgent and CreateAgent never write them.
	LastDeliveryAt         *time.Time `json:"-"`
	LastAttachedAt         *time.Time `json:"-"`
	IdleSuspendClaimUntil  *time.Time `json:"-"`
	AutoSuspendClaimReason string     `json:"-"`
	// IdleSuspendClaimActive is true when MarkAgentDelivery observed an
	// unexpired IdleSuspendClaimUntil against the store clock (storeNow) on
	// this snapshot. Populated by MarkAgentDelivery so hub callers do not
	// compare store-clock leases against replica wall clocks.
	IdleSuspendClaimActive bool `json:"-"`
	// IdleSuspendClaimLeaseActive is the strict form: the lease itself is
	// unexpired on the store clock. Delivery paths use IdleSuspendClaimActive;
	// paths that may act on an agent whose idle stop never landed (the
	// intent-stop backstop) use this one.
	IdleSuspendClaimLeaseActive bool `json:"-"`

	// Launch is the computed, client-facing view of the launch_* columns
	// above (design §3.2; see launch_view.go). It is nil unless a
	// caller populates it (e.g. enrichAgent/enrichAgents in pkg/hub via
	// ComputeAgentLaunch) — store methods that return an *Agent do not
	// populate it themselves, so a snapshot always reflects the fields
	// present at the moment it was computed, not at load time.
	Launch *AgentLaunch `json:"launch,omitempty"`

	// ProvisionedOnly is a computed, read-only view (ptone/scion#2929):
	// true when the agent was provisioned but never asked to run (see
	// ComputeAgentProvisionedOnly). Like Launch, only the hub populates it,
	// at response time. No omitempty (as on the SSE status event): this
	// struct is the REST agent shape, and an explicit false lets the web's
	// partial seed merge clear a previously merged true.
	ProvisionedOnly bool `json:"provisionedOnly"`

	// --- Backend-driven agent delete (design ptone/scion#2483 §2.1) ---
	// The persisted deletion_* columns: a leased, sticky delete marker.
	// Internal bookkeeping, untagged (json:"-") like the launch_* columns.
	// UpdateAgent never writes them (they are absent from its Ent builder
	// chain); the only writer is UpdateAgentDeletion. See deletion_view.go
	// for the client-facing Deletion view and the predicates.
	DeletionState       string     `json:"-"` // "" | "deleting" | "finalizing" | "failed" | "held"
	DeletionClaim       int64      `json:"-"` // claim epoch, bumped on every successful claim
	DeletionLeaseAt     *time.Time `json:"-"` // lease expiry; renewed by the live engine
	DeletionStartedAt   *time.Time `json:"-"`
	DeletionFailedAt    *time.Time `json:"-"`
	DeletionCode        string     `json:"-"`
	DeletionError       string     `json:"-"`
	DeletionPrior       string     `json:"-"` // JSON DeletionPriorState
	DeletionRequest     string     `json:"-"` // JSON DeletionRequestInfo
	DeletionRetryCount  int        `json:"-"` // per-agent held-delete retry attempt count
	DeletionNextRetryAt *time.Time `json:"-"` // next backoff-scheduled retry time for held delete

	// SoftDeleteOpID is the operation ID of the soft delete that set
	// DeletedAt ("" when the agent is live or was soft-deleted before the
	// column existed). Restore reactivates only the delegation edges
	// deactivated under this ID. Only Store.SetAgentSoftDeleteOpID writes
	// it; UpdateAgent ignores this field. No authorization decision reads it.
	SoftDeleteOpID string `json:"-"`

	// Deletion is the computed, client-facing view of the deletion_* columns
	// (design §2.2; see ComputeAgentDeletion). Like Launch it is populated
	// only by the hub at response time. Unlike Launch it is always present
	// on the wire: an explicit null when no delete is active or failed, so
	// web delta merges clear it.
	Deletion *DeletionInfo `json:"deletion"`

	// Suspension is the computed, client-facing hold view
	// (ptone/scion#3433): set when the agent has an active hold. Like
	// Launch it is populated only by the hub at response time and never
	// stored. It carries no reason; reasons are kept in audit records.
	Suspension *AgentSuspension `json:"suspension,omitempty"`
}

// AgentSuspension is the client-facing view of an agent's active holds: the
// agent is held (it does not run, send messages, fire schedules or create
// agents until it is resumed; in this release a hub admin lifts the hold)
// since the oldest active hold.
type AgentSuspension struct {
	Held  bool      `json:"held"`
	Since time.Time `json:"since"`
}

// InFlightPhases are the agent phases considered "in flight" for a launch
// (design §3.3 in-flight predicate). Used by the store-side predicates
// (IsInFlight, IsIncompleteCreate).
var InFlightPhases = map[string]bool{
	"created":      true,
	"provisioning": true,
	"cloning":      true,
	"starting":     true,
}

// IsInFlight reports whether a matches the in-flight predicate (design
// §3.3): a launch is currently occupying the agent's pre-running phases.
func (a *Agent) IsInFlight() bool {
	return a.LaunchState == "active" && InFlightPhases[a.Phase] && a.DeletedAt.IsZero()
}

// IsIncompleteCreate reports whether a matches the incomplete-create
// predicate (design §3.3, §0c Option R): a create launch that ended (or is
// winding down) leaving the agent on a phase where it never ran. Only
// applicable when LaunchKind == "create" — start/restart launches (P6) are
// out of scope for P1a and never set this predicate true.
func (a *Agent) IsIncompleteCreate() bool {
	if a.LaunchKind != "create" || !a.DeletedAt.IsZero() {
		return false
	}
	switch a.Phase {
	case "suspended", "stopping", "stopped", "error", "halted":
	default:
		return false
	}
	return a.LaunchState == "active" || a.LaunchError != ""
}

// EffectiveRestingPhase returns the phase the Hub's branch selectors read
// to choose how to start agent a (ptone/scion#4669): the resume memory
// LaunchResumePhase when the stored phase is error, the memory is set and
// no launch is active on the row, and otherwise the stored phase. A failed
// async start from suspended, created, provisioning or halted leaves the row
// in error with the memory set, so a later plain start or resume behaves
// as it would have before the failed attempt. Callers keep the result in
// a local variable and never write it back to a.Phase, which whole-row
// UpdateAgent writes would persist.
func EffectiveRestingPhase(a *Agent) string {
	if a == nil {
		return ""
	}
	if a.Phase == "error" && a.LaunchResumePhase != "" && a.LaunchState != LaunchStateActive {
		return a.LaunchResumePhase
	}
	return a.Phase
}

// ReincarnationState values for Agent.ReincarnationState.
const (
	ReincarnationStateNone         = ""
	ReincarnationStatePending      = "pending"
	ReincarnationStateStopping     = "stopping"
	ReincarnationStateProvisioning = "provisioning"
	ReincarnationStateStarting     = "starting"
	ReincarnationStateFailed       = "failed"
)

// ReincarnationInFlight reports whether a reincarnation owns an agent with
// the given ReincarnationState: any state other than none or failed. It
// matches the hub's reincarnationInFlight (Guard 0b).
func ReincarnationInFlight(reincarnationState string) bool {
	switch reincarnationState {
	case ReincarnationStateNone, ReincarnationStateFailed:
		return false
	default:
		return true
	}
}

// ExposedPort is a Hub-registered local port that may be reached through an
// authenticated agent-held tunnel.
type ExposedPort struct {
	Port      int       `json:"port"`
	Label     string    `json:"label,omitempty"`
	Host      string    `json:"host,omitempty"`
	Mode      string    `json:"mode,omitempty"`
	ExposedAt time.Time `json:"exposedAt"`
	ExposedBy string    `json:"exposedBy"`
}

// RuntimeTargetPendingDefault is the AgentAppliedConfig.RuntimeTargetPending
// value that stands for the single runtime target of a flat Runtime Broker,
// recorded when no target was recorded before. It is not a valid target ID.
const RuntimeTargetPendingDefault = "@default"

// AgentAppliedConfig stores the effective configuration of an agent.
type AgentAppliedConfig struct {
	Image         string            `json:"image,omitempty"`
	HarnessConfig string            `json:"harnessConfig,omitempty"`
	HarnessAuth   string            `json:"harnessAuth,omitempty"` // Late-binding override for auth_selected_type
	Env           map[string]string `json:"env,omitempty"`
	Model         string            `json:"model,omitempty"`
	ThinkingLevel *int              `json:"thinkingLevel,omitempty"`
	// ModelThinkingLevel is the thinking level the model's size alias declares
	// (harness config model_alias_thinking_levels), recorded when the hub
	// resolved the alias. Nil for a concrete model or an alias with no level.
	ModelThinkingLevel *int `json:"modelThinkingLevel,omitempty"`
	// Deprecated: Historical read-only field retained so pre-migration agent
	// rows deserialize cleanly. Never populated on new creates or consulted
	// by dispatch or reincarnate.
	Profile string `json:"profile,omitempty"`
	// RuntimeTarget is the broker runtime target (runtime name, plus cluster
	// context and namespace for Kubernetes) whose listing reported the agent.
	// Recorded from heartbeats once two consecutive reports name the same
	// target (see RuntimeTargetCandidate) and cleared when a create, start or
	// restart is accepted; the missing-container reconcile only considers an
	// agent whose recorded target (or, on a flat Runtime Broker while none
	// is recorded, RuntimeTargetPending) a heartbeat lists as complete.
	RuntimeTarget string                 `json:"runtimeTarget,omitempty"`
	Task          string                 `json:"task,omitempty"`      // Initial task/prompt for the agent
	Attach        bool                   `json:"attach,omitempty"`    // If true, signals interactive attach mode to the broker/harness
	Branch        string                 `json:"branch,omitempty"`    // Git branch name (defaults to agent slug if empty)
	Workspace     string                 `json:"workspace,omitempty"` // Host path to mount as /workspace (overrides default project root)
	GitClone      *api.GitCloneConfig    `json:"gitClone,omitempty"`
	GitIdentity   *api.GitIdentityConfig `json:"gitIdentity,omitempty"`

	// Template info for Runtime Broker hydration and provenance
	TemplateID           string `json:"templateId,omitempty"`           // Hub template ID for fetching
	TemplateHash         string `json:"templateHash,omitempty"`         // Content hash for cache validation
	TemplateSourceURL    string `json:"templateSourceUrl,omitempty"`    // Template source URL at agent create time
	TemplateSourceCommit string `json:"templateSourceCommit,omitempty"` // Template source commit SHA at agent create time

	// AppDigest is the Scion Application snapshot digest last dispatched to this
	// agent on create/start/restart (ptone/scion#11027).
	AppDigest string `json:"appDigest,omitempty"`

	// RuntimeTargetCandidate is a target reported by one heartbeat that
	// differs from RuntimeTarget. It becomes RuntimeTarget only when the next
	// heartbeat reports the same target, so a single heartbeat built before a
	// start was accepted cannot record the agent's previous target. Cleared
	// together with RuntimeTarget.
	RuntimeTargetCandidate string `json:"runtimeTargetCandidate,omitempty"`

	// RuntimeTargetPending is the target the missing-container reconcile
	// falls back to while RuntimeTarget is empty after a create, start or
	// restart was accepted on a flat Runtime Broker (ptone/scion#7251).
	// ClearAgentRuntimeTarget, asked to record it, sets it to the target it
	// removes, else keeps an existing pending target, else sets
	// RuntimeTargetPendingDefault. Recording a RuntimeTarget removes it. It
	// is never recorded from a heartbeat.
	RuntimeTargetPending string `json:"runtimeTargetPending,omitempty"`

	// NativeCloudRun records the hub's own decision that a dispatch of this
	// agent runs it on Cloud Run Instances as its own identity
	// (hub.cloudrun_native_identity). The dispatcher sets it before the
	// broker call, and only the hub's confirmed stop or delete of the agent
	// removes it (Store.SetAgentNativeCloudRun). While it is set the hub
	// issues the agent no GCP token. It is never taken from a client.
	NativeCloudRun bool `json:"nativeCloudRun,omitempty"`

	// Harness-config info for Runtime Broker hydration. When set, the broker
	// fetches the harness-config from the Hub's storage backend instead of
	// requiring it to exist on the broker's local filesystem.
	HarnessConfigID   string `json:"harnessConfigId,omitempty"`   // Hub harness-config ID for fetching
	HarnessConfigHash string `json:"harnessConfigHash,omitempty"` // Content hash for cache validation
	// HarnessConfigSource is broker-reported provenance: which resolution
	// branch supplied the harness-config the agent last ran (hub-hydrated,
	// template-bundled, broker-local, builtin, unresolved; see
	// config.HarnessConfigSource). Only hub-hydrated means the record named
	// by HarnessConfigID was used. template-bundled may still be hub-managed
	// content (a harness-config inside a hydrated template). Empty from an
	// older broker, in which case the previously recorded value is kept.
	// Observability only; never read by a decision path (ptone/scion#620).
	HarnessConfigSource string `json:"harnessConfigSource,omitempty"`

	// Harness is the harness type the hub resolved for the agent at create
	// (for example "claude"; see resolveAgentHarnessType in pkg/hub), so
	// agent lists and events can derive the harness vendor without a
	// harness-config lookup per agent. Empty on agents created before it
	// was recorded, and when the harness did not resolve. Display only;
	// the harness is a fixed key, so it does not change after create.
	Harness string `json:"harness,omitempty"`
	// ModelSize is the model size alias (small, medium, large or
	// extra-large; short forms normalized) that Model held before the hub
	// resolved it to a concrete model ID, from whichever precedence layer
	// (request > project > template > hub) supplied it. Empty when the
	// model was an explicit ID or unset, and on agents created before it
	// was recorded. Display only.
	ModelSize string `json:"modelSize,omitempty"`

	// CreatorName is the human-readable identity of who created this agent.
	// For user-created agents, this is the user's email.
	// For agent-created sub-agents, this is the creating agent's name.
	CreatorName string `json:"creatorName,omitempty"`

	// Hub access scopes granted to the agent (from template HubAccess config)
	HubAccessScopes []string `json:"hubAccessScopes,omitempty"`

	// AgentRole is the effective authorization role resolved at creation time.
	// Determines which JWT scopes the agent receives. Immutable after creation.
	AgentRole string `json:"agentRole,omitempty"`

	// GitHubTokenPreference controls GitHub token delivery precedence for
	// trigger-dispatched agents (Stage 2 design §5.1a): "" or "user_preferred"
	// keeps the default user-PAT-over-App precedence; "installation" drops all
	// blocked GitHub token keys (GITHUB_TOKEN, GH_* aliases,
	// SCION_USER_GITHUB_TOKEN) from every scope (user, project, hub, broker) so
	// only the project's GitHub App installation token (or no GitHub token at
	// all when none is installed) is delivered. Immutable after creation and
	// preserved across reincarnation.
	GitHubTokenPreference string `json:"githubTokenPreference,omitempty"`

	// AgentRoleGrandfathered records that AgentRole was assigned by the
	// pre-role backfill, not by an explicit grant. It is provenance only.
	// No decision path may read this field to grant, widen, or exempt
	// anything. If the sponsor later authorizes an exemption policy, that
	// logic must read this at one named, tested gate — not as an ambient
	// check inside evaluation.
	AgentRoleGrandfathered bool `json:"agentRoleGrandfathered,omitempty"`

	// WorkspaceStoragePath is the GCS storage path for bootstrapped workspaces.
	// Set during workspace bootstrap for non-git projects.
	WorkspaceStoragePath string `json:"workspaceStoragePath,omitempty"`
	// WorkspaceStorageBucket is the GCS bucket the hub uploaded
	// WorkspaceStoragePath to. It is sent to the broker with the create so
	// a broker without its own bucket setting can download the workspace.
	WorkspaceStorageBucket string `json:"workspaceStorageBucket,omitempty"`

	// InlineConfig holds the full ScionConfig provided via the --config flag
	// or Hub API config field. When set, the dispatcher threads it through to the
	// broker so it can apply the full configuration during agent provisioning.
	InlineConfig *api.ScionConfig `json:"inlineConfig,omitempty"`

	// NoAuth indicates the agent should start with zero injected credentials.
	// Stored on the agent record so restarts preserve the intent.
	NoAuth bool `json:"noAuth,omitempty"`

	// GCPIdentity holds the GCP identity assignment for this agent.
	GCPIdentity *GCPIdentityConfig `json:"gcpIdentity,omitempty"`

	// ProjectPreStartHookID is the ID of the active pre-start hook for this
	// agent's project at creation time. Used for audit and lineage tracking.
	ProjectPreStartHookID string `json:"projectPreStartHookId,omitempty"`

	// ProjectPreStartHookScript is the script content of the active pre-start
	// hook, inlined at agent-create time for zero-latency delivery to the broker.
	// Bounded to 64 KB at the Hub API layer. When non-empty, the broker stages it
	// into $HOME/.scion/hooks/pre-start.d/30-project-custom before container start.
	ProjectPreStartHookScript string `json:"projectPreStartHookScript,omitempty"`

	// ExplicitTimezone is the agent's pinned container timezone (an IANA
	// name such as "Europe/Paris"). It is the first rung of the hub's agent
	// TZ chain (see resolveAgentTZ in pkg/hub) and outranks hub env-var
	// storage and agent_defaults.default_timezone. Empty means "not pinned".
	// It is written only by explicit acts: the create pipeline (a TZ from
	// the request config, the hub template or the hub harness config), the
	// agent PATCH's top-level explicitTimezone field, legacy adoption of a
	// TZ persisted in Env before this field existed, and the reincarnate
	// carry-forward. TZ never lives in Env or InlineConfig.Env once this
	// field is in use.
	ExplicitTimezone string `json:"explicitTimezone,omitempty"`

	// ExplicitTimezoneLegacy records that ExplicitTimezone was adopted from
	// a TZ persisted in Env (or InlineConfig.Env) by an older hub, rather
	// than set by an explicit act. It is provenance only: the resolver
	// reports such a pin with the source "legacy". Any PATCH of
	// explicitTimezone clears it.
	ExplicitTimezoneLegacy bool `json:"explicitTimezoneLegacy,omitempty"`

	// ExplicitTimezoneUnpinned records an explicit unpin (a PATCH with
	// explicitTimezone ""). It stops the create pipeline from re-pinning a
	// template or create-time TZ, including on reincarnate. A non-empty
	// explicitTimezone write clears it.
	ExplicitTimezoneUnpinned bool `json:"explicitTimezoneUnpinned,omitempty"`

	// CreateInputs snapshots the explicit request-level inputs: the ones
	// captured at create time, before any template/harness-config/hub-default
	// derivation ran, PLUS any later PATCH /api/v1/agents/{id} edit that
	// changed a field's live value (Option C, ptone/scion#2493; see
	// recordExplicitEdits in pkg/hub). An echoed PATCH value -- one that
	// merely reflects the live, derived config back unchanged, as the
	// configure page's Save and Start both do -- is never recorded here. See
	// AgentCreateInputs. Nil for agents created before this field existed
	// (falls back to a heuristic reconstruction at reincarnate time).
	CreateInputs *AgentCreateInputs `json:"createInputs,omitempty"`

	// GatheredAsNeededKeys records the key names (never values) of as_needed
	// env vars and environment secrets admitted by the agent's create or
	// reincarnation two-pass env-gather (ptone/scion#10706). Each entry maps a
	// stored key name (canonical or broker-accepted alternative) to the
	// canonical key name the broker asked for, matching reprovisionGatheredEnv.
	// Plain starts, resumes and restarts re-resolve those names live from Hub
	// storage through delivery authorization, without widening admission to
	// unrelated as_needed items. Replaced on reincarnation/reprovision. Never
	// emitted in API responses (MarshalJSON clears it unconditionally).
	GatheredAsNeededKeys map[string]string `json:"gatheredAsNeededKeys,omitempty"`

	// ProvisionFailed records that a provision-only create's broker provision
	// dispatch failed, leaving the agent in phase created with nothing
	// provisioned on the broker (ptone/scion#7546). While set on a created
	// agent, the edit classifier treats config edits as applying directly at
	// the first start (which provisions from scratch) instead of holding
	// provision-rendered keys for reincarnation. Cleared when a later
	// provision or start succeeds. Never emitted in API responses (MarshalJSON
	// clears it unconditionally).
	ProvisionFailed bool `json:"provisionFailed,omitempty"`

	// envResponseVisible gates whether MarshalJSON includes Env. It defaults
	// to false (unexported, zero value), which is the "never emit Env by
	// default" choke point: any code path that serializes an
	// AgentAppliedConfig without going through ResponseView first -- in
	// particular a future response handler that forgets to -- gets no Env in
	// the JSON output, regardless of what the struct actually holds. See
	// ResponseView and MarshalJSON below.
	//
	// encoding/json never marshals unexported fields, so this flag itself
	// never reaches a JSON document; it only steers what MarshalJSON does
	// with the exported Env field on its way out. It is likewise inert for
	// decoding: json.Unmarshal only ever touches exported fields, so a config
	// round-tripped through JSON (e.g. read back from the DB) always decodes
	// with the flag at its zero value, i.e. response-hidden by default until
	// something explicitly calls ResponseView again.
	//
	// Persistence (pkg/store/entadapter) is not a response surface and must
	// keep writing Env to the DB regardless of this flag; it does so by
	// aliasing this type to bypass MarshalJSON entirely rather than by
	// setting this field.
	envResponseVisible bool
}

// ResponseView returns a copy of ac suitable for embedding in an API response
// body. canAttach must already reflect an attach-equivalent authorization
// decision the caller has made for the current viewer against the owning
// agent -- ResponseView performs no authorization itself.
//
// GITHUB_TOKEN is withheld unconditionally, even when canAttach is true: it
// is never a legitimate value to keep surfacing from the durable config
// record, independent of who is asking.
//
// InlineConfig.Env and the Telemetry cloud-export header map get the same
// default-closed treatment as Env: both are cleared in the returned copy
// unless canAttach is true. This is done by deep-copying InlineConfig (see
// redactInlineConfigForResponse), never by mutating ac.InlineConfig or its
// nested Telemetry config in place -- both are shared pointers, and the
// caller's original agent object (which the persistence path may still
// write from) must come out of this call unmodified.
//
// Each InlineConfig.MCPServers entry's env and headers maps and each
// InlineConfig.Services entry's env map are cleared the same way (see
// redactMCPServersForResponse and redactServicesForResponse), matching env:
// the entries themselves stay in the response.
//
// GitHubTokenPreferenceInstallation is the AppliedConfig.GitHubTokenPreference
// value that restricts an agent to Hub-minted GitHub App installation tokens.
const GitHubTokenPreferenceInstallation = "installation"

// isRedactedResponseEnvKey reports whether key must be withheld from API
// response views of an agent's config env. GITHUB_TOKEN is always withheld;
// for installation-only agents, the full api.IsBlockedInstallationGitHubEnvKey
// set is withheld as well. Non-installation agents keep user-typed GH_* keys
// visible so edit-page echoes do not drop them.
func isRedactedResponseEnvKey(key string, installationOnly bool) bool {
	if installationOnly {
		return api.IsBlockedInstallationGitHubEnvKey(key)
	}
	return key == "GITHUB_TOKEN"
}

// stripBlockedInstallationGitHubEnv removes all
// api.IsBlockedInstallationGitHubEnvKey entries from cfg.Env in place. Called
// only on the freshly copied InlineConfig inside AgentAppliedConfig.ResponseView
// for installation-only agents so redactInlineConfigForResponse and
// redactCreateInputsForResponse keep their two-argument canAttach chain.
func stripBlockedInstallationGitHubEnv(cfg *api.ScionConfig) {
	if cfg == nil || len(cfg.Env) == 0 {
		return
	}
	for k := range cfg.Env {
		if api.IsBlockedInstallationGitHubEnvKey(k) {
			delete(cfg.Env, k)
		}
	}
	if len(cfg.Env) == 0 {
		cfg.Env = nil
	}
}

// ResponseView returns a copy of ac for an API response. canAttach must be
// the caller's attach-equivalent access to the agent: without it Env is
// omitted; with it GITHUB_TOKEN is stripped (and for installation-only agents,
// all api.IsBlockedInstallationGitHubEnvKey keys are stripped).
//
// CreateInputs.InlineConfig gets the same treatment as InlineConfig, through
// a deep copy of CreateInputs (see redactCreateInputsForResponse).
//
// Nothing else needs to call this to be safe: without it, MarshalJSON's
// default omits Env entirely (see the envResponseVisible field doc), so a
// response path that never calls ResponseView fails closed rather than open.
func (ac *AgentAppliedConfig) ResponseView(canAttach bool) *AgentAppliedConfig {
	if ac == nil {
		return nil
	}
	view := *ac
	view.envResponseVisible = canAttach
	view.GatheredAsNeededKeys = nil
	view.ProvisionFailed = false
	view.InlineConfig = redactInlineConfigForResponse(ac.InlineConfig, canAttach)
	view.CreateInputs = redactCreateInputsForResponse(ac.CreateInputs, canAttach)
	if ac.GitHubTokenPreference == GitHubTokenPreferenceInstallation {
		stripBlockedInstallationGitHubEnv(view.InlineConfig)
		if view.CreateInputs != nil {
			stripBlockedInstallationGitHubEnv(view.CreateInputs.InlineConfig)
		}
	}
	return &view
}

// redactCreateInputsForResponse returns a deep copy of ci suitable for a
// response body. CreateInputs.InlineConfig is the create request's explicit
// config, so it gets exactly the treatment ResponseView gives InlineConfig
// (see redactInlineConfigForResponse): Env and the Telemetry cloud-export
// header map are cleared unless canAttach is true, and GITHUB_TOKEN is always
// stripped. The remaining fields carry no env and are copied through. The
// input is never mutated.
func redactCreateInputsForResponse(ci *AgentCreateInputs, canAttach bool) *AgentCreateInputs {
	if ci == nil {
		return nil
	}
	copied := *ci
	copied.InlineConfig = redactInlineConfigForResponse(ci.InlineConfig, canAttach)
	if ci.ThinkingLevel != nil {
		level := *ci.ThinkingLevel
		copied.ThinkingLevel = &level
	}
	return &copied
}

// redactInlineConfigForResponse returns a deep copy of cfg suitable for a
// response body: Env, the Telemetry cloud-export header map, every MCP
// server's env and headers and every service's env are cleared unless
// canAttach is true, and
// GITHUB_TOKEN is stripped from Env
// unconditionally, mirroring AgentAppliedConfig's own top-level rule (see
// ResponseView/MarshalJSON above). ClearedFields and ChangedFields are
// dropped for every viewer: they are hub-internal bookkeeping
// (ptone/scion#3906, ptone/scion#3982), ClearedFields' env.<KEY>
// entries name env keys a viewer without attach access must not learn, and
// leaving it out means a GET echoed back into a PATCH never carries it. The
// input is never mutated.
//
// This redaction lives here, in the response-view copy, and deliberately
// not as a MarshalJSON method on api.ScionConfig or api.TelemetryConfig:
// marshalAppliedConfig's persistence path (pkg/store/entadapter) bypasses
// AgentAppliedConfig's own MarshalJSON via a local alias type, but that
// alias trick only defeats a MarshalJSON defined on AgentAppliedConfig
// itself -- encoding/json would still invoke a MarshalJSON defined on the
// *nested* ScionConfig/TelemetryConfig types when it reaches the
// InlineConfig field, alias or no alias, which would silently gate what
// gets written to the DB. Redacting in this copy instead of in a nested
// MarshalJSON keeps persistence and the response view fully decoupled: this
// function's caller (ResponseView) is only ever reached from response
// serialization code, never from marshalAppliedConfig.
func redactInlineConfigForResponse(cfg *api.ScionConfig, canAttach bool) *api.ScionConfig {
	if cfg == nil {
		return nil
	}
	copied := *cfg
	copied.ClearedFields = nil
	copied.ChangedFields = nil
	if !canAttach {
		copied.Env = nil
	} else if len(cfg.Env) > 0 {
		env := make(map[string]string, len(cfg.Env))
		for k, v := range cfg.Env {
			if k == "GITHUB_TOKEN" {
				continue
			}
			env[k] = v
		}
		if len(env) == 0 {
			env = nil
		}
		copied.Env = env
	}
	copied.Telemetry = redactTelemetryForResponse(cfg.Telemetry, canAttach)
	copied.MCPServers = redactMCPServersForResponse(cfg.MCPServers, canAttach)
	copied.Services = redactServicesForResponse(cfg.Services, canAttach)
	return &copied
}

// redactServicesForResponse returns a deep copy of services suitable for a
// response body. Each service's env map gets the same default-closed
// treatment as InlineConfig.Env: it is cleared unless canAttach is true.
// Every other field of an entry (name, command, restart, ready_check) is
// copied through, so the response still lists every service. canAttach is
// ResponseView's own parameter, passed through unchanged by
// redactInlineConfigForResponse. The input is never mutated.
func redactServicesForResponse(services []api.ServiceSpec, canAttach bool) []api.ServiceSpec {
	if services == nil {
		return nil
	}
	copied := make([]api.ServiceSpec, len(services))
	for i, svc := range services {
		svc.Command = slices.Clone(svc.Command)
		if svc.ReadyCheck != nil {
			rc := *svc.ReadyCheck
			svc.ReadyCheck = &rc
		}
		if canAttach {
			svc.Env = maps.Clone(svc.Env)
		} else {
			svc.Env = nil
		}
		copied[i] = svc
	}
	return copied
}

// redactMCPServersForResponse returns a deep copy of servers suitable for a
// response body. Each server's env and headers maps get the same
// default-closed treatment as InlineConfig.Env: they are cleared unless
// canAttach is true. Every other field of an entry (transport, command,
// args, url, scope) is copied through, so the response still lists every
// server. canAttach is ResponseView's own parameter, passed through
// unchanged by redactInlineConfigForResponse. The input is never mutated.
func redactMCPServersForResponse(servers map[string]api.MCPServerConfig, canAttach bool) map[string]api.MCPServerConfig {
	if servers == nil {
		return nil
	}
	copied := make(map[string]api.MCPServerConfig, len(servers))
	for name, srv := range servers {
		srv.Args = slices.Clone(srv.Args)
		if canAttach {
			srv.Env = maps.Clone(srv.Env)
			srv.Headers = maps.Clone(srv.Headers)
		} else {
			srv.Env = nil
			srv.Headers = nil
		}
		copied[name] = srv
	}
	return copied
}

// redactTelemetryForResponse returns a deep copy of cfg with the cloud-export
// header maps (telemetry.cloud.headers and telemetry.cloud.logs.headers,
// which routinely carry authorization values for the OTLP collector or the
// log backend) cleared unless canAttach is true. Every other field is
// copied through unchanged. The input is never mutated.
func redactTelemetryForResponse(cfg *api.TelemetryConfig, canAttach bool) *api.TelemetryConfig {
	if cfg == nil {
		return nil
	}
	copied := *cfg
	if cfg.Cloud != nil {
		cloud := *cfg.Cloud
		cloud.Headers = redactHeadersForResponse(cfg.Cloud.Headers, canAttach)
		if cfg.Cloud.Logs != nil {
			logs := *cfg.Cloud.Logs
			logs.Headers = redactHeadersForResponse(cfg.Cloud.Logs.Headers, canAttach)
			if cfg.Cloud.Logs.Insecure != nil {
				insecure := *cfg.Cloud.Logs.Insecure
				logs.Insecure = &insecure
			}
			cloud.Logs = &logs
		}
		copied.Cloud = &cloud
	}
	return &copied
}

// redactHeadersForResponse returns a copy of headers, or nil unless
// canAttach is true.
func redactHeadersForResponse(headers map[string]string, canAttach bool) map[string]string {
	if !canAttach || len(headers) == 0 {
		return nil
	}
	return maps.Clone(headers)
}

// MarshalJSON is the single choke point through which AppliedConfig.Env can
// reach a JSON encoding. By default (envResponseVisible false, the zero
// value) Env is omitted entirely; ResponseView is the only way to make it
// visible, and even then GITHUB_TOKEN is stripped. See the envResponseVisible
// field doc for why this is safe for both the DB-persistence and the
// decoding paths.
func (ac AgentAppliedConfig) MarshalJSON() ([]byte, error) {
	type Alias AgentAppliedConfig
	out := Alias(ac)
	out.GatheredAsNeededKeys = nil
	out.ProvisionFailed = false
	if !ac.envResponseVisible {
		out.Env = nil
	} else if len(out.Env) > 0 {
		installationOnly := ac.GitHubTokenPreference == GitHubTokenPreferenceInstallation
		filtered := make(map[string]string, len(out.Env))
		for k, v := range out.Env {
			if isRedactedResponseEnvKey(k, installationOnly) {
				continue
			}
			filtered[k] = v
		}
		if len(filtered) == 0 {
			filtered = nil
		}
		out.Env = filtered
	}
	return json.Marshal(out)
}

// AgentCreateInputs snapshots the explicit request-level inputs an agent was
// created with, independent of anything the template/harness-config/hub
// defaults later filled in on top of them -- PLUS any later PATCH
// /api/v1/agents/{id} edit that changed one of these fields' (or an Env
// key's) live value (Option C, ptone/scion#2493: see recordExplicitEdits in
// pkg/hub, called from applyAgentUpdate). Invariant E: a PATCH changes a
// field here if and only if it changed that field's live value, so a PATCH
// that only echoes the live, derived config back (as the configure page's
// Save and Start both do) never touches this struct. `scion reincarnate`
// (design /scion-volumes/scratchpad/projects/agent-migrate/design.md §3.3
// Amendment A1) replays these — plus its own request overrides — through the
// same derivation resolveDerivedConfig applies at create, against a freshly
// built AgentAppliedConfig. It must never call resolveDerivedConfig on the
// existing (already-derived, possibly stale) AppliedConfig: several fields
// (Image, Model, Env, HarnessAuth, Workspace, Branch) are dual-purpose —
// resolveDerivedConfig and populateAgentConfig only fill them in when empty,
// so a later read of AppliedConfig alone cannot tell "the requester set
// this" from "the template/hub defaulted it".
//
// Deliberately excludes Task: reincarnate's hub-built preamble plus handoff
// always replaces it, so the original create-time task is never replayed.
// recordExplicitEdits excludes it too, for the same reason, along with
// Harness/HarnessConfig/DefaultHarnessConfig (an unvalidated harness switch
// must not take effect only at reincarnate).
type AgentCreateInputs struct {
	// InlineConfig is a deep copy of the request's Config (ScionConfig) as
	// given at create time, before resolveDerivedConfig had a chance to stamp
	// hub-level defaults (e.g. telemetry, auto-expose-ports env) into it.
	InlineConfig *api.ScionConfig `json:"inlineConfig,omitempty"`

	// HarnessConfig is the harness-config name as it was at create time
	// (explicit request value, or whatever default resolution supplied it
	// before the template/harness-config default was resolved — for Phase 1
	// this is simply kept verbatim; see design §3.6a for the future
	// --harness override).
	HarnessConfig string `json:"harnessConfig,omitempty"`

	// HarnessAuth is the explicit auth-type request value, captured before
	// the auto-no-auth fallback (resolveDerivedConfig) may have overwritten
	// it with "none".
	HarnessAuth string `json:"harnessAuth,omitempty"`

	// Deprecated: Historical read-only field retained so pre-migration agent
	// rows deserialize cleanly. Never populated on new creates or consulted
	// by dispatch or reincarnate.
	Profile       string `json:"profile,omitempty"`
	ThinkingLevel *int   `json:"thinkingLevel,omitempty"`

	// NoAuth is the explicit no-credentials request, captured AFTER the
	// role=none -> req.NoAuth mapping (handlers_agents_core.go) so that a
	// role-derived NoAuth is preserved exactly like an explicitly-requested
	// one — role is itself a kept field, so its NoAuth consequence must be
	// too. Reincarnate ORs this with the auto-no-auth outcome
	// (HarnessAuth=="none") rather than overwriting it, so neither source can
	// clear the other; see buildFreshAppliedConfig.
	NoAuth bool `json:"noAuth,omitempty"`

	// Branch and Workspace are the raw request values (possibly empty),
	// captured before populateAgentConfig's project-derived defaulting
	// (hub-managed workspace path, shared-workspace default branch) ran.
	Branch    string `json:"branch,omitempty"`
	Workspace string `json:"workspace,omitempty"`

	// HomeFilesPending is true from agent row commit until the create dispatch
	// delivers the agent's required create-time HomeFiles (e.g. a trigger's
	// .scion/trigger-event.json). While true, generic start paths refuse to
	// launch the agent so a concurrent start can never start it without its
	// event file. Cleared once the create dispatch succeeds (or an accepted
	// async create launch reports succeeded).
	HomeFilesPending bool `json:"homeFilesPending,omitempty"`

	// GitHubTokenPreference records the headless create's GitHub token
	// delivery preference ("installation" | "user_preferred", or "" for
	// interactive creates) so reincarnation preserves it (Stage 2 §5.1a).
	GitHubTokenPreference string `json:"githubTokenPreference,omitempty"`
}

// Project type constants.
// Type reflects how the project was established on the Hub:
//   - "linked": A pre-existing local project linked to the Hub
//   - "hub-managed": Created via the Hub (web UI or API)
//
// Whether a project is git-backed is orthogonal and indicated by the GitRemote field.
const (
	ProjectTypeLinked     = "linked"      // Broker-linked project (local project linked to hub)
	ProjectTypeHubManaged = "hub-managed" // Hub-managed workspace
)

// Project classification labels.
const (
	// LabelTemplate marks a project as a project template.
	LabelTemplate = "scion.io/template"
	// LabelSystemProject and LabelGlobalProject mark the Hub's built-in
	// global project (value "true"), as the embedded registration creates it.
	LabelSystemProject = "scion.io/system"
	LabelGlobalProject = "scion.io/global"
	// LabelProjectOrigin records how a project came to exist. It is
	// server-owned: ProjectOriginLinked when the project is created by
	// registration from an existing checkout (registerProject),
	// ProjectOriginHub when it is created on the hub (create, clone).
	// Projects created before the label existed have none. Clients cannot
	// set, change or remove it. It distinguishes a linked project without a
	// git remote from a hub-managed one, which provider records cannot when
	// the only provider is a remote broker without a local path.
	LabelProjectOrigin  = "scion.dev/project-origin"
	ProjectOriginLinked = "linked"
	ProjectOriginHub    = "hub"
)

// IsLinkedOrigin reports whether the project was created by registration
// from an existing checkout (LabelProjectOrigin).
func (p *Project) IsLinkedOrigin() bool {
	return p != nil && p.Labels[LabelProjectOrigin] == ProjectOriginLinked
}

// Project members group marker annotations (ptone/scion#2556).
const (
	// AnnotationProjectMembersGroup marks a group as the hub-managed
	// project:<slug>:members group. It is the only key the hub writes and the
	// key project registration checks before adopting an existing group with
	// that slug. The hub (createProjectMembersGroup) and the store marker
	// backfill both write it.
	AnnotationProjectMembersGroup = "scion.io/project-members-group"

	// LegacyAnnotationProjectMembersGroup is the marker key the store marker
	// backfill wrote before ptone/scion#2556. The one-shot migration
	// MigrateLegacyProjectMembersGroupMarkers rewrites it to
	// AnnotationProjectMembersGroup. No current code sets it; the migration
	// only removes it. The group API marker guards and the owner-clearing
	// backfill still accept it, because an older binary may write it during
	// a rolling upgrade.
	LegacyAnnotationProjectMembersGroup = "scion.io/system-project-members-group"
)

// AnnotationProjectAgentsGroup marks a group as the hub-managed
// project:<slug>:agents group. The hub (createProjectGroup) writes it and
// checks it (isSystemProjectAgentsGroup) before adopting an existing group
// with that slug, and the store agents group marker backfill writes it on
// legitimate pre-upgrade groups.
const AnnotationProjectAgentsGroup = "scion.io/project-agents-group"

// AnnotationProjectActiveProfile is the project annotation that holds the
// project's activeProfile setting. The hub writes it as a project setting
// (pkg/hub keeps its own literal, projectSettingActiveProfile, which its
// settings registry guard requires, and a pkg/hub test pins that the two
// agree); readers outside pkg/hub, such as the rebuild preflight, use this
// one.
const AnnotationProjectActiveProfile = "scion.io/active-profile"

// AnnotationProjectDefaultGCPIdentitySAIDByProfile is the legacy project
// annotation mapping profile names to default GCP identity service account IDs,
// surfaced by pre-cutover migration readiness checks.
const AnnotationProjectDefaultGCPIdentitySAIDByProfile = "scion.io/default-gcp-identity-service-account-id-by-profile"

// AnnotationProjectTelemetryEnabled is the project annotation that holds the
// project's telemetryEnabled setting and keys its entry in GET /settings/resolved.
// pkg/hub keeps its own literal (projectSettingTelemetryEnabled) and pins that
// the two agree; readers outside pkg/hub, such as the CLI preflight, use this one.
const AnnotationProjectTelemetryEnabled = "scion.io/telemetry-enabled"

// IsProjectMembersGroup reports whether g is a system project members group:
// it belongs to a project and carries either members-group marker key with
// the value "true".
//
// Project members groups are system-managed. They cannot be the principal of
// a role binding or be nested as a child of another group; the store
// refuses both with ErrProjectMembersGroupPrincipal.
func IsProjectMembersGroup(g *Group) bool {
	if g == nil || g.ProjectID == "" || g.Annotations == nil {
		return false
	}
	return g.Annotations[AnnotationProjectMembersGroup] == "true" ||
		g.Annotations[LegacyAnnotationProjectMembersGroup] == "true"
}

// Git source labels for git-anchored projects. LabelCloneURL is the URL agents
// and shared-workspace init actually clone from (it takes precedence over
// Project.GitRemote), LabelSourceURL records the remote as the user entered it,
// and LabelDefaultBranch is the branch to clone.
const (
	LabelCloneURL      = "scion.dev/clone-url"
	LabelSourceURL     = "scion.dev/source-url"
	LabelDefaultBranch = "scion.dev/default-branch"
)

// Workspace mode constants for git projects.
// When a git project has the workspace mode label set to "shared", it uses a
// single shared clone mounted by all agents instead of per-agent clones.
const (
	LabelWorkspaceMode            = "scion.dev/workspace-mode"
	WorkspaceModeShared           = "shared"
	WorkspaceModePerAgent         = "per-agent"
	WorkspaceModeWorktreePerAgent = "worktree-per-agent"
)

// WorkspaceSharingMode is the canonical set of workspace sharing modes from the
// glossary. These three modes govern how workspaces are allocated to agents and
// determine which storage backend is used (NFS-shared vs node-local).
type WorkspaceSharingMode string

const (
	// SharingModeSharedPlain: one workspace directory mounted into every agent,
	// no per-agent isolation. Used for plain/non-git projects.
	// Maps from label value "shared".
	SharingModeSharedPlain WorkspaceSharingMode = "shared-plain"

	// SharingModeClonePerAgent: each agent gets its own full git clone.
	// Nothing is shared, so this stays on node-local storage (NOT NFS).
	// Maps from label value "per-agent".
	SharingModeClonePerAgent WorkspaceSharingMode = "clone-per-agent"

	// SharingModeWorktreePerAgent: each agent gets its own git worktree over
	// one shared checkout. Supported on Hub-managed git projects (Phase 1+).
	// On Docker/VM runtimes the shared base and worktrees live on node-local
	// storage; on Kubernetes the NFS backend is required (node-local worktrees
	// on K8s are not supported and fall back to clone-per-agent).
	// Maps from label value "worktree-per-agent".
	SharingModeWorktreePerAgent WorkspaceSharingMode = "worktree-per-agent"

	// SharingModeEmptyPerAgent: each agent gets its own private, initially
	// empty, non-git directory. Only valid for non-git (hub-managed) projects;
	// the hub derives it from the "per-agent" label on a project without a git
	// remote (see ResolveProjectSharingMode). It is the canonical value sent to
	// brokers and exported as SCION_WORKSPACE_MODE; the bare "per-agent" label
	// is never forwarded for such projects because label-only resolution maps
	// it to clone-per-agent.
	SharingModeEmptyPerAgent WorkspaceSharingMode = "empty-per-agent"
)

// ResolveWorkspaceSharingMode maps a workspace mode label value (wire format) to
// the canonical WorkspaceSharingMode, without knowing the project's git-ness
// (it is what brokers use on the dispatched value). Empty or unknown values
// default to SharingModeSharedPlain. The hub resolves projects with
// ResolveProjectSharingMode and sends a value that resolves here to the same
// mode (see dispatchWorkspaceMode in pkg/hub).
func ResolveWorkspaceSharingMode(label string) WorkspaceSharingMode {
	switch label {
	case WorkspaceModeShared, "shared-plain":
		return SharingModeSharedPlain
	case WorkspaceModePerAgent, "clone-per-agent":
		return SharingModeClonePerAgent
	case WorkspaceModeWorktreePerAgent:
		return SharingModeWorktreePerAgent
	case string(SharingModeEmptyPerAgent):
		return SharingModeEmptyPerAgent
	default:
		// Empty or unrecognized: default to shared-plain.
		return SharingModeSharedPlain
	}
}

// ResolveProjectSharingMode is the single source of truth mapping a project's
// workspace-mode label and git-ness to the canonical WorkspaceSharingMode.
// For git projects, "shared" resolves to SharingModeSharedPlain,
// "worktree-per-agent" to SharingModeWorktreePerAgent, and everything else,
// including no label, an unknown value (even "shared-plain") and a raw
// "empty-per-agent" (a non-git-only mode), to SharingModeClonePerAgent: agent
// create gives such projects a per-agent git clone (only the "shared" label
// selects the shared checkout, see Project.IsSharedWorkspace). For non-git
// projects, "per-agent" (or the canonical "empty-per-agent") resolves to
// SharingModeEmptyPerAgent and everything else to SharingModeSharedPlain.
func ResolveProjectSharingMode(label string, isGit bool) WorkspaceSharingMode {
	if isGit {
		switch label {
		case WorkspaceModeShared:
			return SharingModeSharedPlain
		case WorkspaceModeWorktreePerAgent:
			return SharingModeWorktreePerAgent
		default:
			return SharingModeClonePerAgent
		}
	}
	switch label {
	case WorkspaceModePerAgent, string(SharingModeEmptyPerAgent):
		return SharingModeEmptyPerAgent
	default:
		return SharingModeSharedPlain
	}
}

// ValidateWorkspaceMode reports whether a requested workspace mode (API/label
// value) is allowed for a project of the given git-ness. An empty mode is
// always valid (it means "no label"). worktree-per-agent requires a git
// remote; unknown values are rejected.
func ValidateWorkspaceMode(mode string, isGit bool) error {
	switch mode {
	case "", WorkspaceModeShared, WorkspaceModePerAgent:
		return nil
	case WorkspaceModeWorktreePerAgent:
		if !isGit {
			return fmt.Errorf("workspace mode %q requires a git remote", mode)
		}
		return nil
	default:
		return fmt.Errorf("invalid workspace mode %q: must be one of %q, %q, %q",
			mode, WorkspaceModeShared, WorkspaceModePerAgent, WorkspaceModeWorktreePerAgent)
	}
}

// Project represents a project/agent group in the Hub database.
type Project struct {
	// Identity
	ID   string `json:"id"`   // UUID primary key
	Name string `json:"name"` // Human-friendly display name
	Slug string `json:"slug"` // URL-safe identifier

	// Git integration
	GitRemote string `json:"gitRemote,omitempty"` // Normalized git remote URL (multiple projects may share the same remote)

	// Runtime broker configuration
	// DefaultRuntimeBrokerID is the runtime broker used when creating agents without
	// an explicit runtimeBrokerId. Set to the first broker that registers with this project.
	DefaultRuntimeBrokerID string `json:"defaultRuntimeBrokerId,omitempty"`

	// Metadata (stored as JSON)
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// Ownership
	CreatedBy string `json:"createdBy,omitempty"`
	OwnerID   string `json:"ownerId,omitempty"`

	// Configuration (stored as JSON)
	SharedDirs []api.SharedDir `json:"sharedDirs,omitempty"`

	// Fixture is the creation-time test-identity provenance stamp. It is
	// written only at create, from the hub's server-side resolution
	// (pkg/hub/fixture_provenance.go), and no update path can change it.
	// json:"-": no request decodes it and no response carries it.
	Fixture FixtureProvenance `json:"-"`

	// GitHub App integration
	GitHubInstallationID *int64                  `json:"githubInstallationId,omitempty"`
	GitHubPermissions    *GitHubTokenPermissions `json:"githubPermissions,omitempty"`
	GitHubAppStatus      *GitHubAppProjectStatus `json:"githubAppStatus,omitempty"`
	GitHubExtraRepos     []GitHubExtraRepo       `json:"githubExtraRepos,omitempty"`

	// Git commit attribution (used when GitHub App generates commits)
	GitIdentity *GitIdentityConfig `json:"gitIdentity,omitempty"`

	// Cross-project inbound messaging policy.
	// Controls which external agents may deliver messages to this project's agents.
	CrossProjectInbound         string `json:"crossProjectInbound,omitempty"`         // none, members, any
	CrossProjectInboundRevision int64  `json:"crossProjectInboundRevision,omitempty"` // optimistic concurrency revision

	// Optimistic concurrency revision for project settings (annotations).
	// json:"-": exposed by the project settings endpoints as "revision", not
	// on project resource payloads.
	SettingsRevision int64 `json:"-"`

	// Computed fields (not stored, populated on read)
	AgentCount        int    `json:"agentCount,omitempty"`
	ActiveBrokerCount int    `json:"activeBrokerCount,omitempty"`
	ProjectType       string `json:"projectType,omitempty"` // "linked" or "hub-managed"
	OwnerName         string `json:"ownerName,omitempty"`   // Enriched: resolved from OwnerID
}

// IsSharedWorkspace returns true if this is a git project configured to use a
// single shared workspace clone instead of per-agent clones.
func (p *Project) IsSharedWorkspace() bool {
	return p.GitRemote != "" && p.Labels[LabelWorkspaceMode] == WorkspaceModeShared
}

// IsWorktreePerAgent returns true if this is a git project configured to use
// per-agent git worktrees over a shared base clone.
func (p *Project) IsWorktreePerAgent() bool {
	return p.GitRemote != "" && p.Labels[LabelWorkspaceMode] == WorkspaceModeWorktreePerAgent
}

// SharingMode returns the canonical workspace sharing mode for this project,
// derived from its workspace-mode label and whether it has a git remote.
func (p *Project) SharingMode() WorkspaceSharingMode {
	return ResolveProjectSharingMode(p.Labels[LabelWorkspaceMode], p.GitRemote != "")
}

// IsEmptyPerAgent returns true if this is a non-git project configured so
// each agent gets its own empty, private workspace directory. It is defined
// via SharingMode so the two can never disagree.
func (p *Project) IsEmptyPerAgent() bool {
	return p != nil && p.SharingMode() == SharingModeEmptyPerAgent
}

// IsTemplate returns true if this project is marked as a project template.
func (p *Project) IsTemplate() bool {
	return p.Labels[LabelTemplate] == "true"
}

// RuntimeBrokerFieldUpdate describes a column-scoped update to a RuntimeBroker
// row for Store.PatchRuntimeBroker. Nil fields are left untouched on the stored
// row so concurrent writers (such as re-registrations or heartbeats) are never
// overwritten by a stale full-row snapshot (ptone/scion#5848).
type RuntimeBrokerFieldUpdate struct {
	Name            *string
	Slug            *string
	Version         *string
	Status          *string
	ConnectionState *string
	Capabilities    *BrokerCapabilities
	AutoProvide     *bool
	// MergeLabels, when non-nil, is invoked inside the CAS loop with a copy of
	// the freshly read stored labels and returns the replacement map to persist.
	MergeLabels func(current map[string]string) map[string]string
}

// RuntimeBroker represents a compute node in the Hub database.
type RuntimeBroker struct {
	// Identity
	ID   string `json:"id"`   // UUID primary key
	Name string `json:"name"` // Display name
	Slug string `json:"slug"` // URL-safe identifier

	// Configuration
	Version string `json:"version"` // Scion broker agent version
	// HostOS is the broker's self-reported host operating system (runtime.GOOS),
	// normalised to a bounded lowercase ASCII token (api.NormalizeBrokerHostOS).
	// It is compatibility metadata only and must never be used as a security,
	// isolation, or authorization boundary. Empty means unreported or unknown
	// (including older brokers), on which compatibility gates must fail closed.
	// Accepted only from broker-authenticated join and heartbeat calls.
	HostOS string `json:"hostOs,omitempty"`

	// Status
	Status          string    `json:"status"`          // online, offline, degraded
	ConnectionState string    `json:"connectionState"` // connected, disconnected
	LastHeartbeat   time.Time `json:"lastHeartbeat,omitempty"`

	// Capabilities (stored as JSON)
	Capabilities *BrokerCapabilities `json:"capabilities,omitempty"`

	// RuntimeTarget is the single runtime target served by this Runtime Broker.
	// Written only by CreateRuntimeBroker and SetRuntimeBrokerTarget;
	// UpdateRuntimeBroker never writes it.
	RuntimeTarget *api.RuntimeTargetDescriptor `json:"runtimeTarget,omitempty"`

	// WorkspaceStorage describes where the broker places agent workspaces,
	// reported at registration and refreshed on every heartbeat (stored as
	// JSON). Nil means the broker has never reported it (an older broker);
	// the hub refuses a cross-broker move involving such a broker.
	WorkspaceStorage *api.BrokerWorkspaceStorage `json:"workspaceStorage,omitempty"`

	// Health is the broker's last self-reported health (default runtime,
	// NFS mounts), refreshed from the heartbeat and written only when it
	// changes (stored as JSON), normalised to fixed values by
	// api.NormalizeBrokerHealthReport. Its freshness is LastHeartbeat. It is
	// separate from Status, which stays liveness only. Nil means the broker
	// has never reported it (an older broker).
	Health *api.BrokerHealthReport `json:"health,omitempty"`

	// WorkloadIdentityTargets are the Kubernetes runtime targets of the
	// broker that have a GKE Workload Identity pool configured, as the
	// broker last reported them in its heartbeat (ptone/scion#3329 phase
	// 5): one per profile for a legacy broker, at most one (with no
	// profile) for a flat instance. Written only when it changes (stored as
	// JSON). Nil means never reported (an older broker, or one that has not
	// sent the field); an empty list means the broker reports none.
	WorkloadIdentityTargets []WorkloadIdentityTarget `json:"workloadIdentityTargets,omitempty"`

	// RuntimeTargetPresentation is the publishable configuration a flat
	// Runtime Broker instance last reported
	// (.design/flat-runtime-brokers/contract-appendix-p3.md FC4-a;
	// ptone/scion#3282). It is display data only: never used for
	// placement, admission or dispatch. Nil means none was reported (a
	// legacy row, or an older broker binary). It and the five fields below
	// are written only by SetRuntimeBrokerPresentation and removed only by
	// deleting the row; CreateRuntimeBroker and UpdateRuntimeBroker never
	// write them.
	RuntimeTargetPresentation *api.RuntimeTargetPresentation `json:"runtimeTargetPresentation,omitempty"`
	// RuntimeTargetPresentationObservedAt is the Hub time the stored
	// presentation was last written or confirmed ("as reported at"),
	// refreshed at most every PresentationObservedRefresh while unchanged.
	RuntimeTargetPresentationObservedAt *time.Time `json:"runtimeTargetPresentationObservedAt,omitempty"`
	// RuntimeTargetPresentationHash is the Hub-computed hash of the stored
	// presentation. Never serialized.
	RuntimeTargetPresentationHash string `json:"-"`
	// PresentationEpoch and PresentationSeq are the fence of the last
	// accepted presentation write (the reporting process's start time in
	// Unix nanoseconds, and its heartbeat counter); PresentationFencedAt is
	// the Hub time of that write. Never serialized.
	PresentationEpoch    *int64     `json:"-"`
	PresentationSeq      *int64     `json:"-"`
	PresentationFencedAt *time.Time `json:"-"`

	// ConversionPlanPresentation is the publishable conversion plan a
	// legacy Runtime Broker last reported (api.ConversionPlanPresentation).
	// Display data only. Nil means none was reported. It and the two
	// fields below are written only by SetRuntimeBrokerConversionPlan and
	// removed only by deleting the row. They are never serialized with the
	// broker: GET /api/v1/runtime-brokers/{id}/conversion-plan is the one
	// reader.
	ConversionPlanPresentation *api.ConversionPlanPresentation `json:"-"`
	// ConversionPlanObservedAt is the Hub time the stored plan was last
	// written or confirmed, refreshed at most every
	// PresentationObservedRefresh while unchanged.
	ConversionPlanObservedAt *time.Time `json:"-"`
	// ConversionPlanHash is the Hub-computed hash of the stored plan.
	ConversionPlanHash string `json:"-"`

	// Metadata
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Affinity — which hub instance currently holds the control-channel socket
	ConnectedHubID     *string    `json:"connectedHubId,omitempty"`
	ConnectedSessionID *string    `json:"connectedSessionId,omitempty"`
	ConnectedAt        *time.Time `json:"connectedAt,omitempty"`

	// Network endpoint (for direct HTTP mode)
	Endpoint string `json:"endpoint,omitempty"`

	// Auto-provide configuration
	// When true, this broker is automatically added as a provider for new projects
	AutoProvide bool `json:"autoProvide,omitempty"`

	// AdminManaged records whether a hub administrator explicitly registered or
	// approved this broker as admin-managed (ptone/scion#7829).
	//
	// Written only by CreateRuntimeBroker and the dedicated
	// SetRuntimeBrokerAdminManaged store method. UpdateRuntimeBroker leaves the
	// stored value unchanged whatever this copy carries.
	AdminManaged bool `json:"adminManaged,omitempty"`

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// GCP host identity — the GCP service account that runs on this broker's
	// host machine. Set by the operator at registration/update time so the Hub
	// can gate passthrough mode on an actAs check against this identity.
	// Optional: brokers that never serve passthrough agents need not set them.
	//
	// The pair is written together, only by CreateRuntimeBroker and the
	// dedicated SetRuntimeBrokerGCPHost* store methods. UpdateRuntimeBroker
	// leaves the stored values unchanged whatever this copy carries.
	GCPHostServiceAccountEmail string `json:"gcp_host_service_account_email,omitempty"`
	GCPHostProjectID           string `json:"gcp_host_project_id,omitempty"`
	// GCPHostSource records how the GCP host pair was last set; see the
	// GCPHostSource* constants. Empty means not recorded. Not serialized.
	GCPHostSource string `json:"-"`
	// HostObservation is the last GCP identity a co-located server read
	// from the metadata server for its own broker; nil when never observed
	// (every remote broker). Written only by
	// RecordRuntimeBrokerHostObservation. It is not serialized: the Hub
	// shows the derived HostIdentity instead.
	HostObservation *HostIdentityObservation `json:"-"`
	// HostIdentity is the derived host identity state, filled in by the
	// Hub for display. It is never stored.
	HostIdentity *HostIdentityStatus `json:"hostIdentity,omitempty"`

	// Ownership - tracks who registered this broker
	CreatedBy     string `json:"createdBy,omitempty"`
	CreatedByName string `json:"createdByName,omitempty"` // Enriched: resolved from CreatedBy
}

// PresentationFenceRecovery is how long a flat Runtime Broker's stored
// presentation fence must have gone without a fence-advancing write before
// SetRuntimeBrokerPresentation accepts a write with a lower epoch. It is a
// Hub constant, 10 times the default 30s heartbeat interval, because the Hub
// does not know a remote broker's configured interval. A live process
// advances the fence on every heartbeat, so concurrent writers stay fenced;
// a new process whose epoch is behind a stored epoch (a host clock that ran
// ahead) takes over after this long.
const PresentationFenceRecovery = 5 * time.Minute

// PresentationObservedRefresh is how often a confirmed, unchanged
// presentation refreshes RuntimeTargetPresentationObservedAt.
const PresentationObservedRefresh = 5 * time.Minute

// PresentationOutcome is the result of SetRuntimeBrokerPresentation.
type PresentationOutcome string

const (
	// PresentationWritten: the hash differed; the presentation, hash,
	// fence and observed-at were written.
	PresentationWritten PresentationOutcome = "written"
	// PresentationConfirmed: the hash was unchanged; only the fence (and
	// observed-at, when older than PresentationObservedRefresh) was written.
	PresentationConfirmed PresentationOutcome = "confirmed"
	// PresentationStale: the fence did not advance; nothing was written.
	PresentationStale PresentationOutcome = "stale"
)

// Values of RuntimeBroker.GCPHostSource.
const (
	// GCPHostSourceRegistration: filled by a registration while unset.
	GCPHostSourceRegistration = "registration"
	// GCPHostSourceDetected: read by a co-located server from the GCE
	// metadata server.
	GCPHostSourceDetected = "detected"
	// GCPHostSourceAdmin: set or cleared through the update API. Registration
	// and detection leave the pair unchanged until the next update.
	GCPHostSourceAdmin = "admin"
)

// BrokerRoleLabel describes how a runtime broker is hosted:
// BrokerRoleEmbedded for the co-located broker, BrokerRoleRemote otherwise.
// BrokerTypeLabel is the broker type label (BrokerTypeHosted for co-located
// brokers, BrokerTypeExternal for remote brokers).
const (
	BrokerRoleLabel    = "scion.io/broker-role"
	BrokerRoleEmbedded = "embedded"
	BrokerRoleRemote   = "remote"
	BrokerTypeLabel    = "scion.io/broker-type"
	BrokerTypeHosted   = "hosted"
	BrokerTypeExternal = "external"
)

// Outcomes of a HostIdentityObservation.
const (
	// HostObservationPresent: the metadata server reported an account.
	HostObservationPresent = "present"
	// HostObservationAbsent: the metadata server is reachable but reports
	// no default account (or an empty email).
	HostObservationAbsent = "absent"
	// HostObservationUnavailable: not on GCE, or the metadata server could
	// not be read.
	HostObservationUnavailable = "unavailable"
)

// HostIdentityObservation is what a co-located server read from the GCE
// metadata server about its host's GCP identity.
type HostIdentityObservation struct {
	// Outcome is one of the HostObservation* constants.
	Outcome string
	// Email is the reported account (lowercased) when Outcome is present.
	Email string
	// ObservedAt is when the observation was made.
	ObservedAt time.Time
}

// HostIdentityStatus is the derived host identity state of a broker, for
// display. ObservedEmail and ObservedAt are set only for callers allowed to
// update the broker.
type HostIdentityStatus struct {
	State         string     `json:"state"`
	ObservedEmail string     `json:"observedEmail,omitempty"`
	ObservedAt    *time.Time `json:"observedAt,omitempty"`
}

// GCPHostSetting is a stored GCP host service account, project and source.
type GCPHostSetting struct {
	Email   string
	Project string
	Source  string
}

// BrokerCapabilities describes what a runtime broker can do.
type BrokerCapabilities struct {
	WebPTY bool `json:"webPty"`
	Sync   bool `json:"sync"`
	Attach bool `json:"attach"`
	// Reprovision indicates the broker supports the reincarnation reprovision
	// primitive. The hub gates `scion reincarnate` on this, returning 412 when
	// unset (design /scion-volumes/scratchpad/projects/agent-migrate/design.md
	// §5 "Broker/hub version skew").
	Reprovision bool `json:"reprovision"`
	// AsyncLaunch indicates the broker understands the non-blocking agent
	// create path and the launch-report protocol (design t1-async-create-v11.md
	// §3.2, §7 P1b-1).
	AsyncLaunch bool `json:"asyncLaunch"`
	// AsyncStart indicates the broker can run a start or restart of an
	// existing agent as an asynchronous launch (ptone/scion#4669). The hub
	// sends start launch fields only to a broker that is not known to lack
	// it.
	AsyncStart bool `json:"asyncStart,omitempty"`
	// EmptyPerAgentWorkspace indicates the broker can provision the
	// empty-per-agent workspace sharing mode (private empty directory per
	// agent on non-git projects). The hub refuses to dispatch such agents to
	// brokers without it, returning 412 (fail closed; design #2703 D3).
	EmptyPerAgentWorkspace bool `json:"emptyPerAgentWorkspace"`
	// EphemeralPersistence indicates the broker's runtime can run an agent
	// with persistence: ephemeral (ptone/scion#7780; Cloud Run only). The
	// hub refuses an ephemeral create on a broker without it.
	EphemeralPersistence bool `json:"ephemeralPersistence,omitempty"`
	// AgentMove indicates the broker can take part in moving an agent
	// between brokers that share a workspace export (`scion reincarnate
	// --broker`). The hub refuses a move unless both the source and the
	// target broker report it (412).
	AgentMove bool `json:"agentMove"`
	// AgentMoveRecreate indicates the broker can be the target of a forced
	// move (`scion reincarnate --broker --force`): it provisions the agent
	// with a fresh workspace after confirming it has no files for the agent.
	// The hub refuses a forced move onto a broker without it (412).
	AgentMoveRecreate bool `json:"agentMoveRecreate,omitempty"`
	// AgentMoveBundle indicates the broker implements the portable
	// workspace+$HOME bundle move endpoints (precheck, export, import) and
	// WorkspaceSource="move-bundle" provision (ptone/scion#8960).
	AgentMoveBundle bool `json:"agentMoveBundle,omitempty"`
	// AttachmentDelivery indicates the broker can receive attachment
	// deliveries: it redeems the capabilities of a message request's
	// attachments field and writes the files into the agent's home before
	// delivering the text (ptone/scion#4596). The hub issues capabilities
	// only to brokers that report it.
	AttachmentDelivery bool `json:"attachmentDelivery"`
	// HomeFiles indicates the broker writes create-time HomeFiles entries into
	// the newly provisioned agent's home directory under .scion/ before
	// starting the harness (ptone/scion#8058). The hub refuses to dispatch a
	// create carrying non-empty HomeFiles to a broker without it.
	HomeFiles bool `json:"homeFiles,omitempty"`
	// GitHubTokenInstallationOnly indicates the broker honours the
	// githubTokenInstallationOnly dispatch flag by refusing broker-side host
	// env passthrough and config/bundle injection for blocked GitHub token
	// keys (ptone/scion#8058). The hub refuses to dispatch installation-only
	// agents to a broker without it.
	GitHubTokenInstallationOnly bool `json:"githubTokenInstallationOnly,omitempty"`
	// HubGHCredentialRef indicates the broker populates githubCredentialRef
	// on Hub-resolved gh:// skills so it resolves GH_* project PATs locally
	// when the Hub omits DownloadToken (ptone/scion#9549).
	HubGHCredentialRef bool `json:"hubGhCredentialRef,omitempty"`
	// AppSnapshots indicates the broker can realize immutable Scion Application
	// snapshot mounts and SCION_APP_* environment variables (ptone/scion#11027).
	// The hub refuses to dispatch an app-bound project's agent to a broker
	// without it (412 app_broker_unsupported).
	AppSnapshots bool `json:"appSnapshots,omitempty"`
	// ArtifactAppReferenceV1 indicates the broker implements the typed
	// POST /api/v1/agents/{agent}/app-reference endpoint and Conduit-only
	// deliver-app-reference callback for interactive artifact apps
	// (ptone/scion#12159).
	ArtifactAppReferenceV1 bool `json:"artifact_app_reference_v1,omitempty"`
	// SCMSkillProviders lists the non-GitHub SCM providers whose skill refs
	// this broker resolves directly via SCMSkillResolver (e.g. "gitlab",
	// "azuredevops", "bitbucket"; ptone/scion#1421). When scm.multi_provider is
	// enabled, the hub refuses dispatch of an agent with a matching skill ref
	// to a broker that does not advertise the provider.
	SCMSkillProviders []string `json:"scmSkillProviders,omitempty"`
	// ReprovisionEmptyPerAgent indicates the broker's reprovision reuses an
	// empty-per-agent agent's private workspace in place (same-broker
	// `scion reincarnate`, miller79/scion#167). The hub refuses same-broker
	// empty-per-agent reincarnation without it (412), before the agent is
	// stopped. It says what the broker build can do; runtime suitability is
	// a separate hub check.
	ReprovisionEmptyPerAgent bool `json:"reprovisionEmptyPerAgent,omitempty"`
	// ReprovisionResetHomeRuntimes lists the runtimes on which this broker's
	// reprovision can reset an agent home completely (broker dir plus any
	// NFS leaf). The hub refuses a home-resetting reincarnation (412) for any
	// other runtime, before anything is stopped (ptone/scion#7757). An old
	// broker reports none, so it is refused everywhere.
	ReprovisionResetHomeRuntimes []string `json:"reprovisionResetHomeRuntimes,omitempty"`
	// RestartingRuntimes lists the runtimes on which the platform may
	// restart an agent container that exited. On those the hub stops a run
	// that reported limits_exceeded (ptone/scion#7928). An old broker
	// reports none, so it gets no such stop.
	RestartingRuntimes []string `json:"restartingRuntimes,omitempty"`
	// ChangedFields indicates the broker re-renders, at start, the files
	// provisioning wrote for the provision-rendered keys the hub lists in
	// the inline config's changed_fields (ptone/scion#3982). Only for such
	// a broker does the hub report an edit of those keys on a stopped,
	// created or suspended agent as applied at the next start rather than
	// held for a reincarnation.
	ChangedFields bool `json:"changedFields,omitempty"`
	// ClearedFields indicates the broker applies the inline config's
	// cleared_fields at start (ptone/scion#3906, ptone/scion#4890). Only
	// for such a broker does the hub report a clear of a key the broker
	// applies (api.ClearableConfigPath, and env key removals) as applied
	// at the next start rather than held for a reincarnation.
	ClearedFields bool `json:"clearedFields,omitempty"`
	// UnlimitedCountLimits indicates the broker honours an explicit
	// max_turns or max_model_calls of 0 as "no limit" over an inherited one
	// (ptone/scion#5605): its merge, default fill and launch keep it. Only
	// for such a broker does the hub accept a change of a count limit to
	// Unlimited; an older broker would keep the inherited limit.
	UnlimitedCountLimits bool `json:"unlimitedCountLimits,omitempty"`
	// LimitCeilings indicates the broker enforces Hub-supplied LimitCeilings
	// (config.ClampLimits) on create, start and restart and echoes effective
	// limits back to the Hub (ptone/scion#9371). When Hub agent_limits
	// ceilings are configured, the Hub refuses dispatch to brokers lacking it.
	LimitCeilings bool `json:"limitCeilings,omitempty"`
	// ResourceCeiling indicates the broker refuses a start whose resolved
	// resource request exceeds the Hub-supplied shared-budget ceiling
	// (api.HubAgentDefaults.ResourceCeiling) before anything runs
	// (ptone/scion#12807). The Hub refuses to dispatch a launch charged
	// against a shared budget to a broker lacking it.
	ResourceCeiling bool `json:"resourceCeiling,omitempty"`
	// ClearedResourceSubfields indicates the broker applies the resources
	// sub-field entries of cleared_fields (resources.requests.cpu and the
	// like, api.ResourceSubPaths) at start, so a resources edit that drops
	// one sub-field restores its inherited value while keeping the others
	// (ptone/scion#5676). Only for such a broker does the hub report that
	// drop as applied at the next start; an older broker ignores the
	// entries and keeps the previous value until a reincarnation.
	ClearedResourceSubfields bool `json:"clearedResourceSubfields,omitempty"`
	// StartsInFlight indicates the broker reports the agent starts still
	// running on it in every heartbeat (BrokerHeartbeat.StartsInFlight). Only
	// then does the hub read a start's absence from that list as "no start
	// in flight".
	StartsInFlight bool `json:"startsInFlight,omitempty"`
	// TemplateTiers indicates the broker takes hub settings as separate
	// tiers (ptone/scion#4218): the hub telemetry default in
	// HubAgentDefaults.Telemetry and the project telemetry policy in
	// TelemetryPolicy on create, start and restart. Only for such a broker
	// does the hub stop writing those values into InlineConfig
	// (ptone/scion#4222). Refreshed by every heartbeat.
	TemplateTiers bool `json:"templateTiers,omitempty"`
	// WITargetsV1 indicates the broker reports its Workload Identity
	// targets in every heartbeat (the wi_targets_v1 capability,
	// ptone/scion#3329 phase 5), so a broker that reports none has no
	// workload_identity_pool configured rather than being too old to report
	// one. Refreshed by every heartbeat.
	WITargetsV1 bool `json:"wiTargetsV1,omitempty"`
	// GitSSHKey indicates the broker supports receiving ProvisionGitSSH over
	// dispatch and using it for host-side SSH git clones without host SSH
	// fallback (design §3.9.3, ptone/scion#1421). The Hub refuses to dispatch
	// an SSH-remote project whose key would be sent to a broker lacking it.
	GitSSHKey bool `json:"gitSshKey,omitempty"`
	// CaptureHold indicates the broker honours the captureHold delete query
	// parameter (api.CaptureHoldQueryParam) by running pre-delete trajectory
	// harvest and returning 409 capture_pending while retaining agent files
	// when unshipped capture remains (ptone/scion#10610). The Hub refuses
	// non-forced captureHold deletes to a broker lacking it.
	CaptureHold bool `json:"captureHold,omitempty"`
	// StartEnvGather indicates the broker supports live env-gather evaluation
	// (gatherEnv, checkEnvOnly, availableAsNeededKeys) on POST /start and
	// POST /restart (ptone/scion#6101, ptone/scion#6109).
	StartEnvGather bool `json:"startEnvGather,omitempty"`
	// NodeImageRegistry is the broker's SCION_IMAGE_REGISTRY: the node env
	// layer the hub resolves this broker's dispatches with
	// (ptone/scion#3916). It is a node configuration value, not a feature
	// flag. Sent at registration and in every heartbeat with capabilities;
	// empty (an old broker, or none set) means no node env.
	NodeImageRegistry string `json:"nodeImageRegistry,omitempty"`
	// SupportedWorkloads lists the workload classes this broker target
	// technically supports ("agents", "desktops"). Unspecified (nil) defaults
	// to ["agents"] for legacy brokers.
	SupportedWorkloads []string `json:"supportedWorkloads"`
	// EnabledWorkloads lists the workload classes locally opted in on this
	// broker ("agents", "desktops"). Unspecified (nil) defaults to ["agents"]
	// for legacy brokers; an explicit empty slice enables no workloads.
	EnabledWorkloads []string `json:"enabledWorkloads"`
}

// Broker workload class names.
const (
	BrokerWorkloadAgents   = "agents"
	BrokerWorkloadDesktops = "desktops"
)

// EffectiveSupportedWorkloads returns the effective supported workload set,
// defaulting legacy/unspecified brokers (nil) to agent-only (["agents"]).
func (c *BrokerCapabilities) EffectiveSupportedWorkloads() []string {
	if c == nil || c.SupportedWorkloads == nil {
		return []string{BrokerWorkloadAgents}
	}
	out := make([]string, len(c.SupportedWorkloads))
	copy(out, c.SupportedWorkloads)
	return out
}

// EffectiveEnabledWorkloads returns the effective locally opted-in workload
// set, defaulting legacy/unspecified brokers (nil) to agent-only (["agents"]).
// An explicit empty slice stays empty.
func (c *BrokerCapabilities) EffectiveEnabledWorkloads() []string {
	if c == nil || c.EnabledWorkloads == nil {
		return []string{BrokerWorkloadAgents}
	}
	out := make([]string, len(c.EnabledWorkloads))
	copy(out, c.EnabledWorkloads)
	return out
}

// SupportsWorkload reports whether workload is in the effective supported set.
func (c *BrokerCapabilities) SupportsWorkload(workload string) bool {
	for _, w := range c.EffectiveSupportedWorkloads() {
		if w == workload {
			return true
		}
	}
	return false
}

// EnablesWorkload reports whether workload is in the effective enabled set.
func (c *BrokerCapabilities) EnablesWorkload(workload string) bool {
	for _, w := range c.EffectiveEnabledWorkloads() {
		if w == workload {
			return true
		}
	}
	return false
}

// WorkloadEligible reports whether workload is both technically supported and
// locally enabled (target support ∩ local opt-in).
func (c *BrokerCapabilities) WorkloadEligible(workload string) bool {
	return c.SupportsWorkload(workload) && c.EnablesWorkload(workload)
}

// WorkloadIdentityTarget is one Kubernetes runtime target of a broker with a
// GKE Workload Identity pool (hubclient.WorkloadIdentityTarget): where an
// agent of that target runs, so the hub can bind a GCP service account it
// mints to the conventional Kubernetes ServiceAccount there.
type WorkloadIdentityTarget struct {
	// Profile is the legacy broker profile; empty for a flat instance.
	Profile string `json:"profile,omitempty"`
	// Pool is the Workload Identity pool, "<project>.svc.id.goog".
	Pool string `json:"pool"`
	// Namespace is the namespace the broker runs the target's agents in.
	Namespace string `json:"namespace"`
	// KSACreation reports that the broker may create the conventional
	// Kubernetes ServiceAccount (create_service_accounts; ptone/scion#7966).
	KSACreation bool `json:"ksaCreation,omitempty"`
}

// BrokerProfile describes a runtime profile available on a broker.
type BrokerProfile struct {
	Name      string `json:"name"` // Profile name (e.g., "docker-default", "k8s-prod")
	Type      string `json:"type"` // docker, kubernetes, apple
	Available bool   `json:"available"`
	Context   string `json:"context,omitempty"`   // K8s context
	Namespace string `json:"namespace,omitempty"` // K8s namespace
	// Attach reports whether this profile's runtime supports interactive
	// attach, mirrored from pkg/runtimebroker.BrokerProfile.Attach. A
	// pointer, not a plain bool: a profile recorded from an older broker
	// that predates this field decodes with Attach == nil, and nil must
	// mean supported (the same missing-capability default
	// pkg/runtime.HasAttachSupport uses), not false. A plain bool could not
	// tell that "never reported" apart from an explicit false.
	Attach *bool `json:"attach,omitempty"`
	// ServiceAccountMappings lists the GCP service accounts this profile
	// can serve in GCP identity mode "assign" on Kubernetes, each with the
	// Kubernetes ServiceAccount it runs as and the namespace: explicit
	// kubernetes_service_account_mappings (broker global settings, profile
	// and runtime-entry level) plus ServiceAccounts found by annotation
	// discovery. Refreshed by heartbeat (ProfileSAMappings), only for
	// Kubernetes profiles (ptone/scion#3329 phases 2 and 4). An entry means
	// mapped, not ready: the broker cannot see the IAM binding.
	ServiceAccountMappings []BrokerProfileSAMapping `json:"serviceAccountMappings,omitempty"`
	// MappingsReported is true when the broker reported
	// ServiceAccountMappings for this profile, so an empty list means
	// "nothing mapped" rather than "unknown" (an older broker, or a broker
	// that could not read its settings).
	MappingsReported bool `json:"mappingsReported,omitempty"`
	// MappingsComplete is true when the stored report lists every GSA the
	// profile can serve (the explicit mappings plus a successful discovery
	// list). False, including for a report from a broker that predates the
	// field, means other GSAs may still be usable.
	MappingsComplete bool `json:"mappingsComplete,omitempty"`
	// MappingsIncompleteReason is the broker's fixed code for why the
	// report is incomplete (api.BrokerKSADiscovery* values). Empty when
	// complete or unknown.
	MappingsIncompleteReason string `json:"mappingsIncompleteReason,omitempty"`
	// AmbiguousGSAs lists the GSAs with no explicit mapping that more than
	// one ServiceAccount in the namespace is annotated with; the broker
	// refuses them at dispatch.
	AmbiguousGSAs []string `json:"ambiguousGSAs,omitempty"`
	// MappingsHash is the broker's hash of the stored report, compared with
	// the hash every heartbeat carries. Empty for a broker that sends none.
	MappingsHash string `json:"mappingsHash,omitempty"`
	// MappingsReportedAt is when the Hub last stored the report or
	// confirmed it current by its hash (confirmations are written at most
	// every few minutes). One timestamp for all entries: the report is
	// always sent whole. Nil when never reported.
	MappingsReportedAt *time.Time `json:"mappingsReportedAt,omitempty"`
	// MappingsReportVersion is the broker's report version
	// (api.BrokerSAReportVersion); zero from a broker that predates it.
	// The Hub refuses a Kubernetes dispatch from the report from version 2
	// (ptone/scion#3329 phase 4b), and uses a Cloud Run report from
	// version 3.
	MappingsReportVersion int `json:"mappingsReportVersion,omitempty"`
	// CloudRunNativeIdentity is true when the broker reports, for a Cloud
	// Run profile, that it can run an instance as the identity in its
	// dispatch (report version 3 or later). ServiceAccountMappings then
	// lists the accounts it may attach (Source
	// api.BrokerSASourceCloudRunAllowlist, GSA only).
	CloudRunNativeIdentity bool `json:"cloudRunNativeIdentity,omitempty"`
	// CloudRunBlockAccount is true when the broker reports a block service
	// account configured for this Cloud Run profile. Only presence is
	// reported, never the account.
	CloudRunBlockAccount bool `json:"cloudRunBlockAccount,omitempty"`
}

// BrokerProfileSAMapping is one GCP service account a broker profile can
// serve, with the Kubernetes ServiceAccount and namespace the agent pod
// would run in. KSA, Namespace and Source are empty in a report from a
// broker that predates them.
type BrokerProfileSAMapping struct {
	GSA       string `json:"gsa"`
	KSA       string `json:"ksa,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	// Source is api.BrokerKSASourceMapped or api.BrokerKSASourceDiscovered.
	Source string `json:"source,omitempty"`
}

// ProjectProvider links a runtime broker to a project.
type ProjectProvider struct {
	ProjectID  string    `json:"projectId"`
	BrokerID   string    `json:"brokerId"`
	BrokerName string    `json:"brokerName"`
	LocalPath  string    `json:"localPath,omitempty"` // Filesystem path to the project on this broker (e.g., ~/.scion or /path/to/project/.scion)
	Status     string    `json:"status"`              // online, offline
	LastSeen   time.Time `json:"lastSeen,omitempty"`

	// Ownership - tracks who linked this broker to the project
	LinkedBy string    `json:"linkedBy,omitempty"` // User ID who performed the link
	LinkedAt time.Time `json:"linkedAt,omitempty"` // Timestamp when the link was created
}

// Template represents an agent template in the Hub database.
type Template struct {
	// Identity
	ID          string `json:"id"`                    // UUID primary key
	Name        string `json:"name"`                  // Template name (e.g., "claude", "custom-gemini")
	Slug        string `json:"slug"`                  // URL-safe identifier
	DisplayName string `json:"displayName,omitempty"` // Human-friendly name
	Description string `json:"description,omitempty"` // Optional description

	// Configuration
	Harness              string `json:"harness"`                        // claude, gemini, opencode, codex, generic
	DefaultHarnessConfig string `json:"defaultHarnessConfig,omitempty"` // default_harness_config name from template config (e.g. "claude-web")

	// AgentConfig is a derived, read-only snapshot of the template's own
	// scion-agent.{yaml,yml,json}, with per-agent fields cleared. Only the
	// hub's template commit path sets it (ptone/scion#4217); create and PUT
	// bodies cannot write it. Nil when the template has no agent config file
	// or the file does not parse.
	AgentConfig *api.ScionConfig `json:"agentConfig,omitempty"`

	// Content tracking
	ContentHash string `json:"contentHash,omitempty"` // SHA-256 hash of template contents

	// Scope
	Scope     string `json:"scope"`               // global, project, user
	ScopeID   string `json:"scopeId,omitempty"`   // projectId or userId (null for global)
	ProjectID string `json:"projectId,omitempty"` // Project association (if scope=project) - deprecated, use ScopeID

	// Storage
	StorageURI    string `json:"storageUri,omitempty"`    // Full bucket URI (e.g., "gs://bucket/templates/path/")
	StorageBucket string `json:"storageBucket,omitempty"` // Bucket name
	StoragePath   string `json:"storagePath,omitempty"`   // Path within bucket

	// Layout is the storage layout of the template's files
	// (ptone/scion#4221): "" (legacy) stores each file at
	// <StoragePath>/<path>; TemplateLayoutBlobs stores each file once, by
	// content, at <StoragePath>.blobs/<sha256 hex>. Only the hub's template
	// commit path changes it; CreateTemplate and UpdateTemplateContent
	// write it and UpdateTemplate never does.
	Layout string `json:"layout,omitempty"`

	// File manifest
	Files []TemplateFile `json:"files,omitempty"` // Manifest of template files

	// Inheritance
	BaseTemplate string `json:"baseTemplate,omitempty"` // Parent template ID (for inheritance)

	Status string `json:"status"` // pending, active, archived

	// Ownership
	OwnerID      string `json:"ownerId,omitempty"`
	CreatedBy    string `json:"createdBy,omitempty"`
	UpdatedBy    string `json:"updatedBy,omitempty"`
	SourceURL    string `json:"sourceUrl,omitempty"`
	SourceCommit string `json:"sourceCommit,omitempty"`

	// Application management (ptone/scion#11027)
	ManagedBy string `json:"managedBy,omitempty"` // "app" when owned by a bound Scion Application; "" otherwise
	AppSlug   string `json:"appSlug,omitempty"`   // Original app slug when renamed at install

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// TemplateLayoutBlobs is the content-addressed template storage layout
// (Template.Layout): every file is stored once at
// <StoragePath>.blobs/<sha256 hex>, and objects are never overwritten with
// different content (ptone/scion#4221).
const TemplateLayoutBlobs = "blobs"

// TemplateFile represents a file within a template.
type TemplateFile struct {
	Path string `json:"path"`           // Relative path (e.g., "home/.bashrc")
	Size int64  `json:"size"`           // File size in bytes
	Hash string `json:"hash"`           // SHA-256 hash of file
	Mode string `json:"mode,omitempty"` // File permissions (e.g., "0644")
}

// TemplateStatus constants
const (
	TemplateStatusPending  = "pending"
	TemplateStatusActive   = "active"
	TemplateStatusArchived = "archived"
)

// TemplateScope constants
const (
	TemplateScopeGlobal  = "global"
	TemplateScopeProject = "project"
	TemplateScopeUser    = "user"
)

// HarnessConfig represents a harness configuration in the Hub database.
type HarnessConfig struct {
	// Identity
	ID          string `json:"id"`                    // UUID primary key
	Name        string `json:"name"`                  // Harness config name (e.g., "claude", "gemini-experimental")
	Slug        string `json:"slug"`                  // URL-safe identifier
	DisplayName string `json:"displayName,omitempty"` // Human-friendly name
	Description string `json:"description,omitempty"` // Optional description

	// Configuration
	Harness string             `json:"harness"` // claude, gemini, opencode, codex, generic
	Config  *HarnessConfigData `json:"config,omitempty"`

	// Content tracking
	ContentHash string `json:"contentHash,omitempty"` // SHA-256 hash of harness config contents

	// Scope
	Scope   string `json:"scope"`             // global, project, user
	ScopeID string `json:"scopeId,omitempty"` // projectId or userId (null for global)

	// Storage
	StorageURI    string `json:"storageUri,omitempty"`    // Full bucket URI (e.g., "gs://bucket/harness-configs/path/")
	StorageBucket string `json:"storageBucket,omitempty"` // Bucket name
	StoragePath   string `json:"storagePath,omitempty"`   // Path within bucket

	// Layout is the storage layout of the harness-config's files
	// (ptone/scion#4219): "" (legacy) stores each file at
	// <StoragePath>/<path>; HarnessConfigLayoutBlobs stores each file once,
	// by content, at <StoragePath>.blobs/<sha256 hex>. Only the hub's
	// harness-config commit path changes it; CreateHarnessConfig and
	// UpdateHarnessConfigContent write it and UpdateHarnessConfig never does.
	Layout string `json:"layout,omitempty"`

	// File manifest
	Files []TemplateFile `json:"files,omitempty"` // Manifest of harness config files (reuses TemplateFile)

	Status string `json:"status"` // pending, active, archived

	// Image status
	ImageStatus          string     `json:"imageStatus"`                    // unknown, valid, invalid, error
	ImageStatusCheckedAt *time.Time `json:"imageStatusCheckedAt,omitempty"` // last image check timestamp

	// BuiltImage is the image the hub's image-build executor last built for
	// this harness-config (ptone/scion#4219). It is operational state, not
	// derived from config.yaml: only UpdateHarnessConfigBuiltImage writes it
	// (CreateHarnessConfig stores it as given), and neither
	// UpdateHarnessConfig nor UpdateHarnessConfigContent touches it. Readers
	// that show or check "the image" prefer it over Config.Image.
	BuiltImage string `json:"builtImage,omitempty"`

	// Ownership
	OwnerID      string `json:"ownerId,omitempty"`
	CreatedBy    string `json:"createdBy,omitempty"`
	UpdatedBy    string `json:"updatedBy,omitempty"`
	SourceURL    string `json:"sourceUrl,omitempty"`
	SourceCommit string `json:"sourceCommit,omitempty"`

	// Application management (ptone/scion#11027)
	ManagedBy string `json:"managedBy,omitempty"` // "app" when owned by a bound Scion Application; "" otherwise
	AppSlug   string `json:"appSlug,omitempty"`   // Original app slug when renamed at install

	// Package-supplied badge logo (global scope only, derived on commit).
	BadgeLogoPath    string `json:"badgeLogoPath,omitempty"`
	BadgeLogoDataURI string `json:"-"`

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// HarnessConfigLayoutBlobs is the content-addressed harness-config storage
// layout (HarnessConfig.Layout). It is the same layout as
// TemplateLayoutBlobs: every file is stored once at
// <StoragePath>.blobs/<sha256 hex>, and objects are never overwritten with
// different content (ptone/scion#4219).
const HarnessConfigLayoutBlobs = TemplateLayoutBlobs

// HarnessConfigData holds the harness-specific configuration details.
type HarnessConfigData struct {
	Harness                  string                           `json:"harness,omitempty"`
	Image                    string                           `json:"image,omitempty"`
	User                     string                           `json:"user,omitempty"`
	Model                    string                           `json:"model,omitempty"`
	Args                     []string                         `json:"args,omitempty"`
	Env                      map[string]string                `json:"env,omitempty"`
	AuthSelectedType         string                           `json:"authSelectedType,omitempty"`
	Secrets                  []api.RequiredSecret             `json:"secrets,omitempty"`
	ModelAliases             map[string]string                `json:"modelAliases,omitempty"`
	ModelAliasThinkingLevels map[string]int                   `json:"modelAliasThinkingLevels,omitempty"`
	NoAuthBehavior           string                           `json:"noAuthBehavior,omitempty"`
	AuthMeta                 *api.HarnessAuthMetadata         `json:"authMeta,omitempty"`
	Capabilities             *api.HarnessAdvancedCapabilities `json:"capabilities,omitempty"`
	Usage                    *api.HarnessUsageCapabilities    `json:"usage,omitempty"`
}

// HarnessConfigStatus constants
const (
	HarnessConfigStatusPending  = "pending"
	HarnessConfigStatusActive   = "active"
	HarnessConfigStatusArchived = "archived"
)

// HarnessConfigImageStatus constants. For a registry-qualified image the stored
// status reflects registry validity only; finding the image in a local image
// store is reported to the caller but not persisted. A bare image name can only
// be verified locally, so its stored status may come from a broker or local
// runtime find.
const (
	HarnessConfigImageStatusUnknown = "unknown"
	HarnessConfigImageStatusValid   = "valid"
	HarnessConfigImageStatusInvalid = "invalid"
	HarnessConfigImageStatusError   = "error"
)

// HarnessConfigScope constants
const (
	HarnessConfigScopeGlobal  = "global"
	HarnessConfigScopeProject = "project"
	HarnessConfigScopeUser    = "user"
)

// User represents a registered user in the Hub database.
type User struct {
	// Identity
	ID          string `json:"id"` // UUID primary key
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	AvatarURL   string `json:"avatarUrl,omitempty"`

	// Access control
	Role   string `json:"role"`   // admin, member, viewer
	Status string `json:"status"` // active, suspended, invited

	// Invite provenance (populated for status=invited users)
	InvitedBy  *string `json:"invitedBy,omitempty"`  // ID or email of admin who invited this user
	InviteNote *string `json:"inviteNote,omitempty"` // Optional note from the inviting admin

	// Preferences (stored as JSON)
	Preferences *UserPreferences `json:"preferences,omitempty"`

	// Session revocation
	SessionGeneration int64 `json:"sessionGeneration,omitempty"`

	// Kind is UserKindHuman (the default; empty reads as human),
	// UserKindTestFixture, UserKindTestHubAdmin or UserKindTestSuperAdmin.
	// It is written only at create and never changes. Only
	// UserStore.CreateTestFixtureUser can write UserKindTestFixture, and
	// only Store.CreateTestAdminUser the two admin kinds. It is never bound
	// from a request body (json:"-").
	Kind string `json:"-"`
	// ExpiresAt, IssuedBy and Purpose are set only on test identity rows
	// (every kind other than human), at create, and never change. They are
	// never bound from a request body (json:"-").
	ExpiresAt *time.Time `json:"-"`
	IssuedBy  *string    `json:"-"`
	Purpose   *string    `json:"-"`
	// IssuanceID and IssuerCredentialID are set only on admin-kind test
	// identity rows, at create, and never change. IssuanceID identifies
	// the issuance (audit correlation); IssuerCredentialID is the ID of the
	// issuer's user access token when the issuer used one, and empty for a
	// session. Never bound from a request body (json:"-").
	IssuanceID         *string `json:"-"`
	IssuerCredentialID *string `json:"-"`
	// FederatedEmail and HomeIssuer are set only on UserKindFederated
	// rows, at create, and never change: the user's lower-cased email as
	// asserted by HomeIssuer, the canonical URL of the trusted issuer.
	// Such a row's Email is a synthetic address (FederatedSyntheticEmail).
	// Never bound from a request body (json:"-").
	FederatedEmail *string `json:"-"`
	HomeIssuer     *string `json:"-"`
	// IssuerDelegationID is set only on a test identity row (test fixture,
	// or an admin kind since phase X4) issued through a workload-bound
	// issuer delegation (TestIdentityDelegation), at create, and never
	// changes. Nil for session and PAT issuance.
	IssuerDelegationID *string `json:"-"`

	// SCIM 2.0 provisioning metadata. Store-internal: never serialized
	// (like IssuerDelegationID). Only human rows carry them.
	SCIMExternalID string `json:"-"`
	SCIMManaged    bool   `json:"-"`

	// Timestamps. Updated is the time of the latest store write; the store
	// sets it and ignores a caller's value, and it is never serialized.
	Created   time.Time  `json:"created"`
	Updated   *time.Time `json:"-"`
	LastLogin time.Time  `json:"lastLogin,omitzero"`
	LastSeen  time.Time  `json:"lastSeen,omitzero"`
}

// IsTestFixture reports whether u is a hub-issued member-tier test fixture
// (kind test_fixture). It is false for the admin kinds.
func (u *User) IsTestFixture() bool {
	return u != nil && u.Kind == UserKindTestFixture
}

// IsTestAdmin reports whether u is a hub-issued admin-kind test identity
// (test_hub_admin or test_super_admin).
func (u *User) IsTestAdmin() bool {
	return u != nil && IsTestAdminKind(u.Kind)
}

// IsHumanKind reports whether u is positively an ordinary (human) user:
// kind "" (the column default) or "human". It is false for every test
// identity kind and for any unrecognized kind, so code that admits only
// humans fails closed on kind skew. Use it, not !IsTestIdentity(), wherever
// a check must refuse anything that is not a known human row.
func (u *User) IsHumanKind() bool {
	return u != nil && (u.Kind == "" || u.Kind == UserKindHuman)
}

// IsFederated reports whether u is a federated account (kind federated).
func (u *User) IsFederated() bool {
	return u != nil && u.Kind == UserKindFederated
}

// AddressName returns the name of u in a "user:<name>" address: the account
// ID of a federated account (a project visitor's address is its account ID,
// never an email, which could name a local account), otherwise the account
// email, or the account ID when it has no email.
func (u *User) AddressName() string {
	if u.IsFederated() {
		return u.ID
	}
	if u.Email != "" {
		return u.Email
	}
	return u.ID
}

// IsFederatedWorkload reports whether u is a federated workload account
// (kind federated with a workload marker in FederatedEmail).
func (u *User) IsFederatedWorkload() bool {
	return u.IsFederated() && u.FederatedEmail != nil && IsFederatedWorkloadMarker(*u.FederatedEmail)
}

// IsTestIdentity reports whether u is any hub-issued test identity: every
// kind other than human. A row with an empty or unrecognized kind is not
// reported as a test identity here; authorization reads the kind through
// the hub's kindForPrincipal, which refuses an unrecognized kind.
func (u *User) IsTestIdentity() bool {
	return u != nil && (u.Kind == UserKindTestFixture || IsTestAdminKind(u.Kind))
}

// ExpiredTestFixtureQuery selects test fixture users by expiry for
// Store.ListExpiredTestFixtureUsers. A fixture row always has an expiry
// (the users_test_fixture_expiry_check CHECK), so every selected row has
// one.
type ExpiredTestFixtureQuery struct {
	// ExpiredAtOrBefore keeps rows with expires_at <= ExpiredAtOrBefore.
	// Required.
	ExpiredAtOrBefore time.Time
	// ExpiredAfter, when non-zero, keeps rows with expires_at >
	// ExpiredAfter.
	ExpiredAfter time.Time
	// AfterID, when non-empty, is a keyset cursor: only rows strictly after
	// (AfterExpiresAt, AfterID) in (expires_at, id) order are returned.
	AfterExpiresAt time.Time
	AfterID        string
	// Limit caps the rows returned when positive.
	Limit int
	// IncludeAdminKinds also selects the admin-kind test identities
	// (test_hub_admin, test_super_admin; admin tier A3), which always
	// carry an expiry as well. False selects test_fixture rows only.
	IncludeAdminKinds bool
}

// FixtureRootedResources is what Store.ListFixtureRootedResources found for
// one fixture root: every resource whose stamp names it.
type FixtureRootedResources struct {
	// Agents includes soft-deleted agents.
	Agents           []Agent
	Schedules        []Schedule
	Triggers         []Trigger
	WebhookEndpoints []WebhookEndpoint
	Groups           []Group
	Projects         []Project
	// Truncated is true when a kind had more rows than the limit.
	Truncated bool
}

// FixtureProvenance is the creation-time test-identity provenance stamp of
// an agent, project, schedule, trigger, webhook endpoint or group: the hub test identity at the root
// of the principal chain that created the row (RootID) and that identity's
// issued_by user (IssuerID). The zero value means the row was not created
// under a test identity, or predates the stamp.
//
// The store writes it only in the entity's create, and only when both IDs
// are set or neither is; the columns are Immutable, so no update path can
// change it. The hub sets it only from its server-side resolution
// (pkg/hub/fixture_provenance.go).
type FixtureProvenance struct {
	RootID   string
	IssuerID string
}

// IsZero reports whether p carries no stamp.
func (p FixtureProvenance) IsZero() bool {
	return p.RootID == "" && p.IssuerID == ""
}

// Valid reports whether p is either empty or complete. A half-set stamp is
// invalid and the store refuses to write it.
func (p FixtureProvenance) Valid() bool {
	return (p.RootID == "") == (p.IssuerID == "")
}

// Voice preference constants and bounds (ptone/scion#12328).
const (
	VoiceModePushToTalk = "push_to_talk"
	VoiceModeToggleTalk = "toggle_talk"
	VoiceModeHotword    = "hotword"

	VoiceTurnDetectionManual = "manual"
	VoiceTurnDetectionAuto   = "auto"

	VoiceMaxHotwordPhrases     = 16
	VoiceMaxHotwordPhraseRunes = 64
	VoiceMaxPresetProviders    = 8
)

// PresenceVisibility controls who can observe a user's Scion-wide coarse
// presence state (ptone/scion#12774).
type PresenceVisibility string

const (
	// PresenceVisibilitySharedProjects shares presence with human users and
	// authorized agents in shared projects (default when unset).
	PresenceVisibilitySharedProjects PresenceVisibility = "shared_projects"
	// PresenceVisibilityUsersOnly shares presence with human users in shared
	// projects only (no agent or trigger visibility).
	PresenceVisibilityUsersOnly PresenceVisibility = "users_only"
	// PresenceVisibilityHidden opts out of presence completely: no leases, no
	// heartbeats, no events; indistinguishable from offline to peers.
	PresenceVisibilityHidden PresenceVisibility = "hidden"
)

// ValidPresenceVisibility reports whether v is a recognized presence
// visibility setting.
func ValidPresenceVisibility(v PresenceVisibility) bool {
	switch v {
	case PresenceVisibilitySharedProjects, PresenceVisibilityUsersOnly, PresenceVisibilityHidden:
		return true
	default:
		return false
	}
}

// EffectivePresenceVisibility resolves the user's effective presence
// visibility, defaulting to shared_projects when unset.
func EffectivePresenceVisibility(prefs *UserPreferences) PresenceVisibility {
	if prefs != nil && prefs.Presence != nil && ValidPresenceVisibility(prefs.Presence.Visibility) {
		return prefs.Presence.Visibility
	}
	return PresenceVisibilitySharedProjects
}

// PresencePreference holds a user's Scion-wide presence visibility setting.
type PresencePreference struct {
	Visibility PresenceVisibility `json:"visibility,omitempty"`
}

// PresenceState is a canonical coarse user presence state.
type PresenceState string

const (
	PresenceStateActive  PresenceState = "active"
	PresenceStateAway    PresenceState = "away"
	PresenceStateOffline PresenceState = "offline"
)

// UserPresenceLease represents an active or away client lease row.
type UserPresenceLease struct {
	ID                string        `json:"id"`
	UserID            string        `json:"userId"`
	ClientID          string        `json:"clientId"`
	State             PresenceState `json:"state"`
	SessionGeneration int64         `json:"sessionGeneration"`
	UpdatedAt         time.Time     `json:"updatedAt"`
	ExpiresAt         time.Time     `json:"expiresAt"`
}

// UserPresenceState represents the materialized presence state for one user.
type UserPresenceState struct {
	UserID           string        `json:"userId"`
	State            PresenceState `json:"state"`
	StateChangedAt   time.Time     `json:"stateChangedAt"`
	DebouncedOnline  bool          `json:"debouncedOnline"`
	PendingOfflineAt *time.Time    `json:"pendingOfflineAt,omitempty"`
	EdgeSeq          int64         `json:"edgeSeq"`
	UpdatedAt        time.Time     `json:"updatedAt"`
}

// PresenceTriggerEdge represents one debounced user_presence.online or
// user_presence.offline trigger edge emitted by presence hysteresis.
type PresenceTriggerEdge struct {
	UserID     string    `json:"userId"`
	Edge       string    `json:"edge"` // "online" or "offline"
	EdgeSeq    int64     `json:"edgeSeq"`
	OccurredAt time.Time `json:"occurredAt"`
}

// PresenceTransition reports the result of a lease mutation or expiry sweep
// for a single user.
type PresenceTransition struct {
	UserID        string               `json:"userId"`
	PreviousState PresenceState        `json:"previousState"`
	CurrentState  PresenceState        `json:"currentState"`
	Changed       bool                 `json:"changed"`
	TriggerEdge   *PresenceTriggerEdge `json:"triggerEdge,omitempty"`
}

// UserPreferences holds user preferences.
type UserPreferences struct {
	DefaultTemplate string `json:"defaultTemplate,omitempty"`
	Theme           string `json:"theme,omitempty"`    // light, dark
	Timezone        string `json:"timezone,omitempty"` // IANA zone name; empty means Auto (browser zone)
	// PreselectRecommendedChoices makes a multi-decision choices card start
	// with each recommended choice selected. Off by default: recommended
	// choices are only outlined (ptone/scion#7842).
	PreselectRecommendedChoices bool `json:"preselectRecommendedChoices,omitempty"`
	// VoiceMode selects the user's preferred Voice Mode activation behavior:
	// "push_to_talk" (default when absent), "toggle_talk", or "hotword".
	VoiceMode string `json:"voiceMode,omitempty"`
	// VoiceHotwordPhrases stores the user's bounded list of hotword phrases
	// (preserved across mode changes; consumed by local hotword detection).
	VoiceHotwordPhrases []string `json:"voiceHotwordPhrases,omitempty"`
	// VoiceTurnDetection selects how toggle-talk turn boundaries are decided:
	// "manual" (default when absent) or "auto" (hands-free; only takes effect
	// while hub.voice_mode is enabled).
	VoiceTurnDetection string `json:"voiceTurnDetection,omitempty"`
	// VoicePresets maps a voice provider identifier (closed allowlist, e.g.
	// "gemini") to the user's preferred preset voice ID for that provider.
	// Absent key or empty string means "Use Hub default".
	VoicePresets map[string]string `json:"voicePresets,omitempty"`
	// Presence controls Scion-wide coarse presence visibility (ptone/scion#12774).
	Presence *PresencePreference `json:"presence,omitempty"`
	// VoiceConfirmBeforeSending is the nullable explicit opt-in/out for the
	// spoken readback-and-confirm step before Live sends a message. nil
	// (absent) means on. Only an explicit stored false means off. Self-only:
	// never exposed to other viewers (see EffectiveVoiceConfirmBeforeSending).
	VoiceConfirmBeforeSending *bool `json:"voiceConfirmBeforeSending,omitempty"`
	// VoicePrefRevision is the single per-user monotonic preference revision.
	// It increments on every committed preferences write (including unrelated
	// edits, repeated values and resets) and is never reset or reused.
	VoicePrefRevision int64 `json:"voicePrefRevision,omitempty"`
}

// EffectiveVoiceConfirmBeforeSending resolves the effective per-user
// confirmation preference. Anything other than an explicit stored false
// (nil prefs, nil value) resolves to true (confirm on).
func EffectiveVoiceConfirmBeforeSending(p *UserPreferences) bool {
	if p == nil || p.VoiceConfirmBeforeSending == nil {
		return true
	}
	return *p.VoiceConfirmBeforeSending
}

// UserRole constants
const (
	UserRoleAdmin  = "admin"
	UserRoleMember = "member"
	UserRoleViewer = "viewer"
)

// UserStatus constants
const (
	UserStatusActive    = "active"
	UserStatusSuspended = "suspended"
	UserStatusInvited   = "invited"
	// UserStatusPending is used only on UserKindFederated rows: the
	// account was recorded before the user's first verified request.
	UserStatusPending = "pending"
	// UserStatusDeleting is the status of a user whose forced deletion is
	// in progress (ptone/scion#2143; see UserDeletion). Only
	// UserStore.MarkUserDeleting writes it; UpdateUser refuses to write it
	// and refuses to change a row that has it (ErrUserDeleting), so the
	// status leaves deleting only when the deletion completes and the row
	// is removed. Every status check that requires active denies it.
	UserStatusDeleting = "deleting"
	// UserStatusMerged is the status of a duplicate human user whose profile
	// was consolidated into another surviving profile (ptone/scion#12661).
	// Only UserStore.MarkUserMerged writes it; CreateUser and UpdateUser
	// refuse to write or mutate a merged row (ErrUserMerged). Every status
	// check that requires active denies it.
	UserStatusMerged = "merged"
)

// User kind constants.
const (
	UserKindHuman       = "human"
	UserKindTestFixture = "test_fixture"
	// UserKindTestHubAdmin is a hub-issued test identity holding a real,
	// expiring system hub-admin binding (admin tier, ptone/scion#4240).
	UserKindTestHubAdmin = "test_hub_admin"
	// UserKindTestSuperAdmin is a hub-issued test identity holding a real,
	// expiring system super-admin binding. It is issued only on a hub
	// started with --test-mode=super-admin.
	UserKindTestSuperAdmin = "test_super_admin"
	// UserKindFederated is a local account for a user of a trusted
	// external issuer. Only Store.CreateFederatedUser writes it.
	UserKindFederated = "federated"
)

// IsTestAdminKind reports whether kind is one of the admin test identity
// kinds.
func IsTestAdminKind(kind string) bool {
	return kind == UserKindTestHubAdmin || kind == UserKindTestSuperAdmin
}

// TestIdentityIssuanceCreatedBy is the CreatedBy of the role bindings the
// test identity issuance paths create: the member tier's hub grants and the
// admin kinds' system binding. It is deliberately distinct from
// AdminAPICreatedBy, so super-admin reconciliation never counts such a
// binding as an intended administrator.
const TestIdentityIssuanceCreatedBy = "test-identity-issuance"

// Reserved email domains of the admin test identity kinds, one per kind,
// so a domain identifies the kind without a join. Like
// TestFixtureEmailDomain, only the issuance path creates a user in them.
const (
	TestHubAdminEmailDomain   = "scion-test-hub-admin.invalid"
	TestSuperAdminEmailDomain = "scion-test-super-admin.invalid"
)

// TestAdminEmailDomain returns the reserved email domain of an admin test
// identity kind, and "" for any other kind.
func TestAdminEmailDomain(kind string) string {
	switch kind {
	case UserKindTestHubAdmin:
		return TestHubAdminEmailDomain
	case UserKindTestSuperAdmin:
		return TestSuperAdminEmailDomain
	}
	return ""
}

// TestAdminRole returns the stored role of an admin test identity kind:
// member for test_hub_admin (as a real hub-admin), admin for
// test_super_admin (the legacy admin fast path reads the role). It
// returns "" for any other kind.
func TestAdminRole(kind string) string {
	switch kind {
	case UserKindTestHubAdmin:
		return UserRoleMember
	case UserKindTestSuperAdmin:
		return UserRoleAdmin
	}
	return ""
}

// emailInDomain reports whether email is in domain or one of its
// subdomains, trimming surrounding white space and ignoring case.
func emailInDomain(email, domain string) bool {
	e := strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndex(e, "@")
	if at < 0 {
		return false
	}
	d := strings.TrimSuffix(e[at+1:], ".")
	return d == domain || strings.HasSuffix(d, "."+domain)
}

// TestIdentityEmailKind returns the test identity kind whose reserved
// domain email is in, and "" when email is in none of them.
func TestIdentityEmailKind(email string) string {
	switch {
	case emailInDomain(email, TestFixtureEmailDomain):
		return UserKindTestFixture
	case emailInDomain(email, TestHubAdminEmailDomain):
		return UserKindTestHubAdmin
	case emailInDomain(email, TestSuperAdminEmailDomain):
		return UserKindTestSuperAdmin
	}
	return ""
}

// IsReservedTestIdentityEmail reports whether email is in any test identity
// domain: the member fixture domain or either admin kind domain. Every
// path that resolves or creates a user by email, other than issuance and
// the hub-issued JWT, refuses such an email.
func IsReservedTestIdentityEmail(email string) bool {
	return TestIdentityEmailKind(email) != ""
}

// TestIdentityDelegation is a workload-bound issuer delegation
// (ptone/scion#4240, phase X2): a human grantor delegates test identity
// issuance with one scope to one workload identity, pinned by its Google
// subject. It holds no secret. Only the dedicated delegation store methods
// write it; every field except RevokedAt and RevokedBy is immutable.
type TestIdentityDelegation struct {
	ID          string
	GrantorID   string
	WorkloadSub string
	// Scope is the single delegated scope: test_identity:issue, or
	// test_identity:issue_admin or test_identity:issue_super_admin (X4).
	Scope string
	// MemberCap is the number of live test identities the delegation may
	// hold at once: member and viewer identities for test_identity:issue,
	// identities of the scope's admin kind for an admin scope (the API
	// calls it adminCap there).
	MemberCap int
	Label     string
	Created   time.Time
	ExpiresAt time.Time
	RevokedAt *time.Time
	RevokedBy *string
	// GrantorKind is DelegationGrantorHuman (the API path) or
	// DelegationGrantorTestInfraOffline (phase DL: written only by the
	// offline host command; the member scope, or the hub-admin scope
	// behind the offline admin delegation setting). An empty value reads
	// as human (the column default).
	GrantorKind string
	// HubID is the hub id an offline delegation is bound to; empty for a
	// human grantor.
	HubID string
	// MarkerCreatedAt is the created_at of the test infrastructure marker
	// an offline delegation is bound to; nil for a human grantor.
	MarkerCreatedAt *time.Time
}

// Delegation grantor kinds (TestIdentityDelegation.GrantorKind). Every site
// that reads a grantor switches on these explicitly and denies any other
// value.
const (
	// DelegationGrantorHuman is a live human issuer who created the
	// delegation through the hub API.
	DelegationGrantorHuman = "human"
	// DelegationGrantorTestInfraOffline is the offline host command
	// `scion server test-infra delegate` (ptone/scion#4240, phase DL). It
	// is not a principal: the delegation's GrantorID is
	// TestInfraOfflineGrantorID(HubID), a reserved id that names no user.
	DelegationGrantorTestInfraOffline = "test_infra_offline"
)

// Bounds of an offline (DelegationGrantorTestInfraOffline) delegation
// (phase DL). The offline writer (`scion server test-infra delegate`) and the redeem gate
// (pkg/hub) both enforce them.
const (
	// TestInfraOfflineDelegationScope is the only scope an offline
	// delegation can hold: member and viewer test identity issuance.
	TestInfraOfflineDelegationScope = "test_identity:issue"
	// TestInfraOfflineDelegationMaxTTL is the longest lifetime of an
	// offline delegation (a human member delegation allows 7 days; with no
	// human grantor whose deactivation would end it, an offline one is
	// capped at three default 8 h test identity lifetimes).
	TestInfraOfflineDelegationMaxTTL = 24 * time.Hour
	// TestInfraOfflineDelegationDefaultTTL is the default lifetime.
	TestInfraOfflineDelegationDefaultTTL = 8 * time.Hour
	// TestInfraOfflineDelegationMinTTL is the shortest lifetime.
	TestInfraOfflineDelegationMinTTL = time.Minute
	// TestInfraOfflineDelegationMaxMemberCap is the largest per-delegation
	// identity cap (the member per-issuer cap; the hub-wide cap applies on
	// top).
	TestInfraOfflineDelegationMaxMemberCap = 5
	// TestInfraOfflineMaxLiveDelegations is the most live offline
	// delegations one hub may hold at once (4 x 5 = the hub-wide cap of 20).
	TestInfraOfflineMaxLiveDelegations = 4
)

// Bounds of an offline delegation of the hub-admin scope. The offline
// writer creates one only when the hub's configuration carries
// server.hub.test_identities.offline_admin_delegations for its hub id, and
// the hub honours it only while the running hub has that setting on at
// --test-mode=admin or above. The test super-admin scope is never
// delegable offline.
const (
	// TestInfraOfflineAdminDelegationScope is the hub-admin scope an
	// offline delegation may hold: test hub-admin issuance only.
	TestInfraOfflineAdminDelegationScope = "test_identity:issue_admin"
	// TestInfraOfflineAdminDelegationMaxTTL is the longest lifetime of an
	// offline hub-admin delegation (the hub-admin delegation maximum age).
	TestInfraOfflineAdminDelegationMaxTTL = 8 * time.Hour
	// TestInfraOfflineAdminDelegationDefaultTTL is the default lifetime.
	TestInfraOfflineAdminDelegationDefaultTTL = 4 * time.Hour
	// TestInfraOfflineAdminDelegationMaxAdminCap is the largest number of
	// live test hub-admins one offline hub-admin delegation may hold (the
	// hub-admin delegation maximum; the hub-wide admin cap applies on top).
	TestInfraOfflineAdminDelegationMaxAdminCap = 2
	// TestInfraOfflineAdminDelegationDefaultAdminCap is the default cap.
	TestInfraOfflineAdminDelegationDefaultAdminCap = 1
	// TestInfraOfflineMaxLiveAdminDelegations is the most live offline
	// hub-admin delegations one hub may hold at once. They count toward
	// TestInfraOfflineMaxLiveDelegations too.
	TestInfraOfflineMaxLiveAdminDelegations = 1
)

// IsSuperAdminIssueVariant reports whether s names test super-admin
// issuance in any spelling: the permission or the scope form (either
// separator), any letter case, surrounding whitespace, or "super-admin" /
// "superadmin". Every offline delegation check (the offline writer and the
// hub) refuses such a value before any other comparison; this is the one
// shared normaliser.
func IsSuperAdminIssueVariant(s string) bool {
	n := strings.ToLower(strings.TrimSpace(s))
	n = strings.NewReplacer("-", "", "_", "", ".", "", ":", "").Replace(n)
	return strings.Contains(n, "superadmin")
}

// testInfraOfflineGrantorNamespace is the UUID namespace of the reserved
// grantor id of an offline delegation (a fixed, random v4 UUID).
var testInfraOfflineGrantorNamespace = uuid.MustParse("6a0c55e2-3d5f-4c1b-9a47-0e8f2b7d91c4")

// TestInfraOfflineGrantorID returns the reserved grantor id of an offline
// delegation bound to hubID: a name-based (version 5) UUID of the hub id,
// or "" for an empty hub id. It is a UUID so the generic principal paths
// (group closure, binding lookup, kind read) treat it as an ordinary user id
// that names no row: user ids are server-generated random (version 4)
// UUIDs, so no user row can have it, and the offline redeem gate refuses a
// delegation whose reserved id ever resolves to a user row.
func TestInfraOfflineGrantorID(hubID string) string {
	if hubID == "" {
		return ""
	}
	return uuid.NewSHA1(testInfraOfflineGrantorNamespace, []byte("test-infra-offline:"+hubID)).String()
}

// EffectiveGrantorKind returns d's grantor kind, reading an empty value as
// DelegationGrantorHuman (the column default). Any other value is returned
// unchanged, so callers that switch on it deny an unknown kind.
func (d *TestIdentityDelegation) EffectiveGrantorKind() string {
	if d == nil {
		return ""
	}
	if d.GrantorKind == "" {
		return DelegationGrantorHuman
	}
	return d.GrantorKind
}

// TestInfraBinding is the read-only view of the test infrastructure
// marker that the offline delegation redeem gate reads live (phase DL): the
// hub id, class and creation time only. It never carries the marker's web
// session key or attested facts.
type TestInfraBinding struct {
	HubID     string
	Class     string
	CreatedAt time.Time
}

// LiveAt reports whether d is neither revoked nor expired at now.
func (d *TestIdentityDelegation) LiveAt(now time.Time) bool {
	return d != nil && d.RevokedAt == nil && now.Before(d.ExpiresAt)
}

// TestFixtureEmailDomain is the reserved email domain of hub-issued test
// fixture users. Only the issuance path creates a user in it; every other
// path that resolves or creates a user by email refuses it. It is distinct
// from the domain test-login callers use, which stays an ordinary domain.
const TestFixtureEmailDomain = "scion-fixture.invalid"

// IsTestFixtureEmail reports whether email is in TestFixtureEmailDomain.
// The comparison trims surrounding white space and ignores case. A
// subdomain of the reserved domain counts as reserved too.
func IsTestFixtureEmail(email string) bool {
	return emailInDomain(email, TestFixtureEmailDomain)
}

// ErrTestFixtureKindRefused is returned when a path other than
// UserStore.CreateTestFixtureUser tries to create a test-fixture user, or a
// user in TestFixtureEmailDomain.
var ErrTestFixtureKindRefused = errors.New("test fixture users can only be created by the test identity issuance path")

// TestIdentityLoginCode is a single-use web-login code for a test identity
// (ptone/scion#4240, phase WS1). Only the hash of the code is stored. A
// user holds at most one; see UserStore.ReplaceTestIdentityLoginCode.
type TestIdentityLoginCode struct {
	ID                 string
	UserID             string
	CodeHash           string
	IssuedBy           string
	IssuerCredentialID string
	ExpiresAt          time.Time
	ConsumedAt         *time.Time
	Created            time.Time
}

// Errors of UserStore.ConsumeTestIdentityLoginCode for a code hash that
// exists but cannot be redeemed. An unknown hash returns ErrNotFound.
var (
	ErrTestIdentityLoginCodeConsumed = errors.New("test identity login code already used")
	ErrTestIdentityLoginCodeExpired  = errors.New("test identity login code expired")
)

// Visibility constants - re-exported from api package for convenience.
// The api package is the canonical source for these values.
const (
	VisibilityPrivate = api.VisibilityPrivate
	VisibilityTeam    = api.VisibilityTeam
	VisibilityPublic  = api.VisibilityPublic
)

// MessageMode constants define the per-agent message mode that controls who
// can deliver messages to the agent. The mode is orthogonal to agent role
// (D5) and is read live from the agent record at delivery time (D10).
//
// See docs/messaging-authorization.md for the full decision table and
// piercing rules. See pkg/hub/authorize_message.go for the enforcement
// choke point.
const (
	MessageModeNone    = "none"    // Sealed: no message-plane delivery except super-admin (D6)
	MessageModeOwner   = "owner"   // Owner (origin user) + project owners only; zero agent-to-agent edges
	MessageModeDirect  = "direct"  // Direct plus owner: owner + direct parent/child agents (direct/tree)
	MessageModeTree    = "tree"    // Tree plus owner: owner + agents in the same creation tree
	MessageModeProject = "project" // Bidirectional with all agents and users in project (default)
	MessageModeHub     = "hub"     // Project messaging plus permitted agents in other projects on this Hub
)

var messageModes = []string{
	MessageModeNone,
	MessageModeOwner,
	MessageModeDirect,
	MessageModeTree,
	MessageModeProject,
	MessageModeHub,
}

// MessageModes returns a copy of all valid message modes in canonical order.
func MessageModes() []string {
	out := make([]string, len(messageModes))
	copy(out, messageModes)
	return out
}

// IsValidMessageMode returns true if mode is one of the six valid message modes.
func IsValidMessageMode(mode string) bool {
	return MessageModeRank(mode) >= 0
}

// MessageModeRank returns the canonical numeric rank of a message mode:
//
//	none(0) < owner(1) < direct(2) < tree(3) < project(4) < hub(5)
//
// Returns -1 for unknown or empty modes.
func MessageModeRank(mode string) int {
	switch mode {
	case MessageModeNone:
		return 0
	case MessageModeOwner:
		return 1
	case MessageModeDirect:
		return 2
	case MessageModeTree:
		return 3
	case MessageModeProject:
		return 4
	case MessageModeHub:
		return 5
	default:
		return -1
	}
}

// IsNarrowMessageMode returns true if mode is one of the narrow modes
// (owner, direct, tree) that admit only the origin owner on the user path
// and do not auto-join group conversations.
func IsNarrowMessageMode(mode string) bool {
	switch mode {
	case MessageModeOwner, MessageModeDirect, MessageModeTree:
		return true
	default:
		return false
	}
}

// Agent suspend policy values. Default is "auto".
const (
	SuspendPolicyAuto  = "auto"  // Default: eligible for idle and stalled auto-suspend
	SuspendPolicyNever = "never" // Exempt from idle and stalled auto-suspend
)

// IsValidSuspendPolicy returns true if policy is a recognized suspend policy value.
func IsValidSuspendPolicy(policy string) bool {
	switch policy {
	case SuspendPolicyAuto, SuspendPolicyNever:
		return true
	default:
		return false
	}
}

// RunningNeverSuspendCount is the per-(project, runtime broker) count of
// non-deleted running agents with suspend_policy = "never", reported by the
// scion.hub.never_suspend_agents gauge.
type RunningNeverSuspendCount struct {
	ProjectID       string
	RuntimeBrokerID string
	Count           int64
}

// NeverSuspendAgentSummary is the narrow row projection returned by
// ListNeverSuspendAgents for admin quota usage views.
type NeverSuspendAgentSummary struct {
	ID        string
	ProjectID string
	CreatedBy string
	Created   time.Time
}

// CrossProjectInbound policy values define which external agents may deliver
// messages to agents in this project. Default is "none".
const (
	CrossProjectInboundNone    = "none"    // Accept no external agent messages
	CrossProjectInboundMembers = "members" // Accept only from agents whose origin user is a member
	CrossProjectInboundAny     = "any"     // Accept from any eligible agent on this Hub
)

// IsValidCrossProjectInbound returns true if the value is a valid inbound policy.
func IsValidCrossProjectInbound(policy string) bool {
	switch policy {
	case CrossProjectInboundNone, CrossProjectInboundMembers, CrossProjectInboundAny:
		return true
	default:
		return false
	}
}

// =============================================================================
// Allow List (User Access Control)
// =============================================================================

// AllowListEntry represents an email address permitted to log in when invite_only mode is active.
type AllowListEntry struct {
	ID       string    `json:"id"`
	Email    string    `json:"email"`
	Note     string    `json:"note"`
	AddedBy  string    `json:"addedBy"`
	InviteID string    `json:"inviteId,omitempty"`
	Created  time.Time `json:"created"`
}

// AllowListEntryWithInvite enriches an AllowListEntry with associated invite code details.
type AllowListEntryWithInvite struct {
	AllowListEntry
	InviteCodePrefix string    `json:"inviteCodePrefix,omitempty"`
	InviteMaxUses    int       `json:"inviteMaxUses,omitempty"`
	InviteUseCount   int       `json:"inviteUseCount,omitempty"`
	InviteExpiresAt  time.Time `json:"inviteExpiresAt,omitempty"`
	InviteRevoked    bool      `json:"inviteRevoked,omitempty"`
	InviteExpired    bool      `json:"inviteExpired,omitempty"`
}

// =============================================================================
// Invite Codes
// =============================================================================

// InviteCode represents a time-limited, shareable token that allows a new user to join the hub.
type InviteCode struct {
	ID         string    `json:"id"`
	CodeHash   string    `json:"-"`
	CodePrefix string    `json:"codePrefix"`
	MaxUses    int       `json:"maxUses"`
	UseCount   int       `json:"useCount"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Revoked    bool      `json:"revoked"`
	CreatedBy  string    `json:"createdBy"`
	Note       string    `json:"note"`
	Created    time.Time `json:"created"`
	// IssuanceID is the issuance ID of the admin-kind test identity whose
	// request created the row (admin tier A3 grant shaping). The store sets
	// it only from the context's GrantShaping; a value supplied by the
	// caller is ignored.
	IssuanceID *string `json:"issuanceId,omitempty"`
}

// InviteCodePrefix distinguishes invite codes from other token types.
const InviteCodePrefix = "scion_inv_"

// InviteCodeRandomBytes is the number of random bytes in an invite code.
const InviteCodeRandomBytes = 24

// InviteCodeMaxExpiry is the maximum expiry duration for an invite code (5 days).
const InviteCodeMaxExpiry = 5 * 24 * time.Hour

// InviteCodePrefixLength is the length of the visible prefix for identification.
const InviteCodePrefixLength = 8

// InviteStats contains aggregate statistics about invite codes and the allow list.
type InviteStats struct {
	PendingInvites    int              `json:"pendingInvites"`
	TotalRedemptions  int              `json:"totalRedemptions"`
	AllowListCount    int              `json:"allowListCount"`
	RecentRedemptions []InviteCodeInfo `json:"recentRedemptions"`
}

// InviteCodeInfo is a lightweight representation of an invite code for stats.
type InviteCodeInfo struct {
	ID         string    `json:"id"`
	CodePrefix string    `json:"codePrefix"`
	UseCount   int       `json:"useCount"`
	MaxUses    int       `json:"maxUses"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Note       string    `json:"note"`
	Created    time.Time `json:"created"`
}

// =============================================================================
// Broker Authentication (Runtime Broker HMAC Authentication)
// =============================================================================

// BrokerSecret stores the HMAC shared secret for a Runtime Broker.
type BrokerSecret struct {
	BrokerID  string    `json:"brokerId"`
	SecretKey []byte    `json:"-"`         // Never serialize - stored encrypted at rest
	Algorithm string    `json:"algorithm"` // "hmac-sha256"
	CreatedAt time.Time `json:"createdAt"`
	RotatedAt time.Time `json:"rotatedAt,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
	Status    string    `json:"status"` // active, deprecated, revoked
}

// BrokerSecretStatus constants
const (
	BrokerSecretStatusActive     = "active"
	BrokerSecretStatusDeprecated = "deprecated"
	BrokerSecretStatusRevoked    = "revoked"
)

// BrokerSecretAlgorithm constants
const (
	BrokerSecretAlgorithmHMACSHA256 = "hmac-sha256"
)

// BrokerJoinToken is a short-lived token for broker registration.
type BrokerJoinToken struct {
	BrokerID  string    `json:"brokerId"`
	TokenHash string    `json:"-"` // SHA-256 hash of token (never exposed)
	ExpiresAt time.Time `json:"expiresAt"`
	CreatedAt time.Time `json:"createdAt"`
	CreatedBy string    `json:"createdBy"` // User ID who created the token
	// IssuanceID is the issuance ID of the admin-kind test identity whose
	// request created the row (admin tier A3 grant shaping). The store sets
	// it only from the context's GrantShaping; a value supplied by the
	// caller is ignored.
	IssuanceID *string `json:"issuanceId,omitempty"`
}

// BrokerStatus constants
const (
	BrokerStatusOnline   = "online"
	BrokerStatusOffline  = "offline"
	BrokerStatusDegraded = "degraded"
)

// BrokerDispatch is the durable intent for a lifecycle/create-time command
// targeted at a broker (design §5.2). The socket-holding node reconciles it:
// CAS-claim (pending->in_progress) → run the local tunnel op → mark done/failed.
type BrokerDispatch struct {
	ID         string     `json:"id"`
	BrokerID   string     `json:"brokerId"`
	AgentID    string     `json:"agentId,omitempty"` // empty for project-scoped ops
	AgentSlug  string     `json:"agentSlug,omitempty"`
	ProjectID  string     `json:"projectId,omitempty"` // empty if unknown/none
	Op         string     `json:"op"`                  // start|stop|restart|delete|finalize_env|check_prompt|create|message
	Args       string     `json:"args,omitempty"`      // JSON
	State      string     `json:"state"`               // pending|in_progress|done|failed
	Result     string     `json:"result,omitempty"`    // JSON
	ClaimedBy  string     `json:"claimedBy,omitempty"` // hub instanceID that reconciled it
	Attempts   int        `json:"attempts"`
	Error      string     `json:"error,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	DeadlineAt *time.Time `json:"deadlineAt,omitempty"`

	// Initiator attribution (E.2b, path F). Set once at insert
	// (deferredDataOpResult / deferredLifecycle) from the request context
	// that originated the cross-node op; never updated afterward. This is a
	// separate, smaller field set from InitiatorAttribution (no snapshot, no
	// version, no revision): a broker dispatch is a transport retry of an
	// already-authorized operation, not a re-evaluated authoring point.
	InitiatorPrincipalKind  string `json:"initiatorPrincipalKind,omitempty"`
	InitiatorPrincipalID    string `json:"initiatorPrincipalId,omitempty"`
	InitiatorCredentialKind string `json:"initiatorCredentialKind,omitempty"` // session|uat|agent|dev_local|legacy_unknown
	InitiatorCredentialID   string `json:"initiatorCredentialId,omitempty"`
	// CorrelationID ties this dispatch row back to the originating request's
	// log/audit trail (the same request ID plumbed through decision/mutation
	// audit).
	CorrelationID string `json:"correlationId,omitempty"`
}

// BrokerDispatch.State values.
const (
	DispatchStatePending    = "pending"
	DispatchStateInProgress = "in_progress"
	DispatchStateDone       = "done"
	DispatchStateFailed     = "failed"
)

// Message.DispatchState values (the message row is its own dispatch intent).
const (
	MessageDispatchPending    = "pending"
	MessageDispatchDispatched = "dispatched"
	MessageDispatchFailed     = "failed"
	// MessageDispatchDeferred marks a row persisted while the recipient was
	// mid-`scion reincarnate` (design agent-reincarnate §3.7, migration
	// gate): the message is saved to history for catch-up but was
	// deliberately never handed to a dispatcher. Distinct from "failed"
	// (dispatch was attempted and rejected) and "pending" (dispatch is
	// still outstanding) — deferred means dispatch was never attempted.
	MessageDispatchDeferred = "deferred"
	// MessageDispatchNoRecipient marks a group-thread message that resolved
	// no agent recipient (no default agent, no reply-to agent, no agent
	// @mention). It is saved to the thread but no agent was given it, so it
	// must not read as "dispatched". Terminal: nothing retries it.
	MessageDispatchNoRecipient = "no_recipient"
	// MessageDispatchNotApplicable marks a message row recorded in conversation
	// history that was intentionally never meant for live agent delivery (for
	// example a comment-free decision confirmation where the agent has already
	// acted on the answer). Terminal: nothing dispatches, delivers, or fails it.
	MessageDispatchNotApplicable = "not_applicable"
	// MessageDispatchDelivering marks a row bound to one deliver-message
	// flush over the recipient's conduit session (delivery_id), between
	// the hub's bind and the agent's answer (design
	// .design/conduit/v2.22-deliver-message.md §2.6).
	MessageDispatchDelivering = "delivering"
	// MessageDispatchDelivered: the bound flush was pasted and submitted.
	MessageDispatchDelivered = "delivered"
	// MessageDispatchPartial: the bound flush may have been pasted (a
	// partial answer, an ambiguous call, or a stale delivering row). It is
	// never re-driven.
	MessageDispatchPartial = "partial"
	// MessageDispatchAwaitingSession marks a row proved not to reach a
	// conduit-delivered agent because no conduit session was connected
	// (ptone/scion#7881), or queued behind earlier held rows on the same
	// agent. Re-driven in creation order once a session advertising
	// deliver-message connects, or failed on expiry/stop.
	MessageDispatchAwaitingSession = "awaiting_session"
)

// Message.NotReached proof values stamped by the hub's /deliver handler.
const (
	MessageNotReachedNoSession = "no_session"
)

// HoldQueueMode selects how PrepareOrHoldMessage queues behind an existing
// agent_delivery_holds marker.
type HoldQueueMode int

const (
	// HoldQueueModeAny (Conduit delivery path) queues behind any active hold
	// marker (session or ready), preserving the ready kind when ready rows are
	// held and otherwise recording a session hold (hold_kind IS NULL).
	HoldQueueModeAny HoldQueueMode = iota
	// HoldQueueModeReadyOnly (non-Conduit / exec delivery path) only queues
	// behind a ready hold or an active zero-count redrive drain (never behind
	// a session-only marker that exec redrive cannot claim), and always
	// records hold_kind="ready".
	HoldQueueModeReadyOnly
)

// PrepareOrHoldResult reports what PrepareOrHoldMessage recorded on a row
// before broker dispatch.
type PrepareOrHoldResult struct {
	Held         bool
	HoldUntil    *time.Time
	HoldLaunchID string
	HoldKind     string
}

// PrepareAppDispatchResult reports the atomic target-readiness and hold check
// performed by PrepareAppDispatch under lockAgentForHold -> lockHoldMarker
// without creating or modifying any chat messages or hold markers.
type PrepareAppDispatchResult struct {
	AgentID         string
	ProjectID       string
	RuntimeBrokerID string
	RunID           string
	Phase           string
	Running         bool
	Ready           bool
	Held            bool
	HoldReason      string
	HoldUntil       *time.Time
}

// MessageHoldKind values stored in messages.hold_kind (ptone/scion#10319,
// ptone/scion#8363, ptone/scion#9593). Empty (SQL NULL) represents the original
// Conduit session hold; "ready" holds a message until the agent's harness
// becomes ready (AcceptsInput); "suspended" queues a message for an
// auto-suspending or suspended agent until it resumes and becomes ready.
const (
	MessageHoldKindSession                = ""
	MessageHoldKindReady                  = "ready"
	MessageHoldKindSuspended              = "suspended"
	MessageHoldFailReasonReadyTimeout     = "agent did not become ready"
	MessageHoldFailReasonSuspendedTimeout = "agent remained suspended past message queue TTL"
)

// HoldMessageParams carries the inputs for HoldMessageAwaitingSession's
// atomic compare-and-set transition into awaiting_session.
type HoldMessageParams struct {
	MessageID   string
	AgentID     string
	MaxProofAge time.Duration
	HoldTTL     time.Duration
	MaxHeld     int
	// MaxBufferAge bounds the non-sliding episode age anchored to
	// agent_delivery_holds.created. When positive, enqueues after
	// marker.Created + MaxBufferAge fail with ErrMessageHoldAgeExceeded and
	// per-row/marker hold_until values are clamped to that episode deadline.
	MaxBufferAge time.Duration
	// HoldKind selects the hold reason: "" (MessageHoldKindSession, default)
	// requires a fresh no_session proof on a dispatched row; "ready"
	// (MessageHoldKindReady) holds a pending or dispatched row awaiting
	// harness readiness without requiring a Conduit no_session proof.
	HoldKind string
	// DeliveryOutcome, when non-empty, is persisted alongside the hold transition.
	DeliveryOutcome string
	// RebindLaunchID, when true (proof-free holds), refreshes hold_launch_id to
	// the agent's current RunID even if an earlier RunID was stamped before a
	// suspend/restart cycle (ptone/scion#9593).
	RebindLaunchID bool
}

// DeliveryOutcome is the parsed JSON stored in messages.delivery_outcome
// (design §3.3, §3.7).
type DeliveryOutcome struct {
	Outcome     string `json:"outcome,omitempty"`
	Stage       string `json:"stage,omitempty"`
	Verified    *bool  `json:"verified,omitempty"`
	Verify      string `json:"verify,omitempty"`
	Attempts    int    `json:"attempts,omitempty"`
	ReadyReason string `json:"ready_reason,omitempty"`
}

// ReadinessStreak tracks per-recipient consecutive not_ready delivery attempts
// across hub replicas and restarts (design §4.4, ptone/scion#11422).
type ReadinessStreak struct {
	AgentID        string    `json:"agentId"`
	RunID          string    `json:"runId,omitempty"`
	LastReason     string    `json:"lastReason,omitempty"`
	LastDetail     string    `json:"lastDetail,omitempty"`
	Consecutive    int       `json:"consecutive"`
	FirstFailureAt time.Time `json:"firstFailureAt"`
	LastFailureAt  time.Time `json:"lastFailureAt"`
}

// Derived coarse delivery status values (design §3.7, ptone/scion#10525).
const (
	DeliveryStatusAccepted      = "accepted"
	DeliveryStatusDelivered     = "delivered"
	DeliveryStatusUnconfirmed   = "unconfirmed"
	DeliveryStatusFailed        = "failed"
	DeliveryStatusDeferred      = "deferred"
	DeliveryStatusNotApplicable = "not_applicable"
)

// DeriveDeliveryStatus maps a stored dispatch_state to the coarse
// deliveryStatus vocabulary (design §3.7, ptone/scion#10525). Returns "" for
// empty or unknown dispatch_state.
func DeriveDeliveryStatus(dispatchState string) string {
	switch dispatchState {
	case MessageDispatchPending, MessageDispatchDispatched, MessageDispatchDelivering,
		MessageDispatchAwaitingSession:
		return DeliveryStatusAccepted
	case MessageDispatchDelivered:
		return DeliveryStatusDelivered
	case MessageDispatchPartial:
		return DeliveryStatusUnconfirmed
	case MessageDispatchFailed, MessageDispatchNoRecipient:
		return DeliveryStatusFailed
	case MessageDispatchDeferred:
		return DeliveryStatusDeferred
	case MessageDispatchNotApplicable:
		return DeliveryStatusNotApplicable
	default:
		return ""
	}
}

// DeriveMessageDeliveryStatus is DeriveDeliveryStatus for a stored message of
// msgType. A reaction history row has no recipient by construction
// (no_recipient), so it carries no delivery status instead of "failed".
func DeriveMessageDeliveryStatus(msgType, dispatchState string) string {
	if msgType == messages.TypeReaction && dispatchState == MessageDispatchNoRecipient {
		return ""
	}
	return DeriveDeliveryStatus(dispatchState)
}

// DeliveryOutcomeUnknownPartial is the delivery_outcome stored when a row
// bound to a conduit delivery ends without a known answer: the stale sweep,
// or a failure recorded while it was delivering. A same-id /deliver replays
// it.
const DeliveryOutcomeUnknownPartial = `{"outcome":"partial","stage":"unknown"}`

// ErrDeliveryContended: BindMessageDelivery kept losing its conditional
// update to concurrent writers although the rows read bindable. Nothing
// was bound; the hub answers "not reached", so the broker may retry.
var ErrDeliveryContended = errors.New("store: message delivery bind contended")

// DeliveryBindResult is how BindMessageDelivery treated a /deliver call.
type DeliveryBindResult int

const (
	// DeliveryBound: every row moved to delivering under the id.
	DeliveryBound DeliveryBindResult = iota
	// DeliveryInFlight: every row carries the same id and at least one is
	// still delivering (another may already have failed under it):
	// another call owns the delivery. The caller must not call the agent,
	// unbind or finish the rows.
	DeliveryInFlight
	// DeliveryReplay: every row is final (delivered, partial or failed)
	// under the same id; Outcome holds the stored answer and the agent is
	// not called.
	DeliveryReplay
	// DeliveryConflict: some row is bound to another delivery, past
	// delivering, or not in a bindable state; nothing changed.
	DeliveryConflict
)

// DeliveryBind is BindMessageDelivery's result.
type DeliveryBind struct {
	Result DeliveryBindResult
	// Outcome is the replayed outcome JSON, for DeliveryReplay: the rows'
	// common stored delivery_outcome, or partial/unknown when they differ
	// or one has none (never one row's outcome for the others).
	Outcome string
}

// MessageEnteredPendingLogMsg is the text of the one structured log line
// written whenever a message row is persisted in dispatch_state "pending"
// (ptone/scion#4827). The line carries message_id, sender, recipient, type
// (messages.LogType) and creation_path, and never the body. The hub call
// sites and the store-level default share this text so a row reported by
// the stuck-pending sweep can be traced to its writer with one search.
const MessageEnteredPendingLogMsg = "message dispatch: row entered pending"

// MessagePendingPathStoreDefault is the creation_path logged when a writer
// left Message.DispatchState empty and the store schema default ("pending")
// applied. No current hub writer should reach it.
const MessagePendingPathStoreDefault = "store_default"

// MessageExpiredStuckPendingReason is the exact DispatchFailureReason the
// stuck-message sweep (pkg/hub/sweep.go's brokerMessageSweepHandler) writes
// when ExpireStuckPendingMessages flips a stuck-pending row to "failed". The
// non-agent dispatch_state backfill (cmd/boot_non_agent_dispatch_state_backfill.go)
// matches this exact string to identify rows the sweep mislabeled rather than
// a genuine, differently-reasoned delivery failure. Both sites must use this
// single constant — two independent literals can drift, silently breaking
// the backfill's ability to find and repair swept rows.
//
// Do not change this value. Production messages.dispatch_failure_reason rows
// already carry this exact string, written before this constant existed;
// changing it would silently strand those rows outside the backfill's exact-
// match predicate. Pinned by TestMessageExpiredStuckPendingReason_Value in
// pkg/store/models_test.go — if this literal ever needs to change, that
// change must ship together with a data migration for existing rows.
const MessageExpiredStuckPendingReason = "expired: stuck in pending state beyond TTL"

// ExpiredPendingMessage names one message that
// ExpireAndListStuckPendingMessages moved from "pending" to "failed" at the
// stuck-pending TTL. It holds only identifiers and the routing target, never
// the body, so the sweep can log what it expired (ptone/scion#5211).
type ExpiredPendingMessage struct {
	ID        string    // message UUID
	Recipient string    // target, e.g. "agent:<slug>"
	CreatedAt time.Time // when the row was written; pending since then
}

// =============================================================================
// Notifications (Agent Status Notification System)
// =============================================================================

// SubscriberType constants define what kind of entity receives notifications.
const (
	SubscriberTypeAgent = "agent"
	SubscriberTypeUser  = "user"
)

// SubscriptionScope constants define what a subscription targets.
const (
	SubscriptionScopeAgent   = "agent"   // Watch a specific agent
	SubscriptionScopeProject = "project" // Watch all agents in a project
)

// NotificationSubscription represents a subscription to agent activity changes.
type NotificationSubscription struct {
	ID                string    `json:"id"`                  // UUID primary key
	Scope             string    `json:"scope"`               // "agent" or "project"
	AgentID           string    `json:"agentId,omitempty"`   // Required when Scope="agent", empty when Scope="project"
	AgentSlug         string    `json:"agentSlug,omitempty"` // Display-only: resolved agent slug (not persisted)
	SubscriberType    string    `json:"subscriberType"`      // "agent" or "user"
	SubscriberID      string    `json:"subscriberId"`        // Slug or ID of the subscriber
	ProjectID         string    `json:"projectId"`           // Always required (project context)
	TriggerActivities []string  `json:"triggerActivities"`   // e.g. ["COMPLETED", "WAITING_FOR_INPUT"]
	CreatedAt         time.Time `json:"createdAt"`
	CreatedBy         string    `json:"createdBy"`
}

// CreatorFallbackSubscriptionID is the nil UUID, the SubscriptionID of a
// notification that no subscription row produced; no subscription has it,
// and the column carries no foreign key. What it means depends on the
// subscriber:
//   - on an agent-subscriber row it is the HALTED notification a halted
//     agent's creator gets when none of the creator's subscriptions matched
//     (ptone/scion#4853); the retry sweep rebuilds such a notification's
//     subscriber from the notification itself;
//   - on a user-subscriber row (a schedule-blocked notice, a notification
//     with a Kind) it means only "no subscription". The dispatch sweep and
//     the stale-notification expiry read agent-subscriber rows only, so
//     they never act on these.
//
// A new kind of agent-subscriber row without a subscription goes through
// the HALTED rebuild path in the sweep and must be designed and tested
// against it.
const CreatorFallbackSubscriptionID = "00000000-0000-0000-0000-000000000000"

// Notification.Kind values. An empty Kind means not classified: every row
// stored before kinds were recorded, and every row from a writer that does
// not set one. An empty Kind does not mean the row is about an agent; code
// that selects notifications to delete keys on AgentID or SubscriberType,
// never on Kind.
const (
	// NotificationKindArtifactGrant: a user was given access to an
	// artifact and the granter asked for the user to be told
	// (ptone/scion#5145). ResourceType is NotificationResourceArtifact.
	NotificationKindArtifactGrant = "artifact_grant"
	// NotificationKindArtifactReviewRequest: a user was asked to review an
	// artifact, or a reviewer dismissed a review request (ptone/scion#9296).
	// ResourceType is NotificationResourceArtifact.
	NotificationKindArtifactReviewRequest = "artifact_review_request"
	// NotificationKindArtifactReviewSummary: a review of a user's artifact
	// was finalized by a reviewer other than the owner whom the finalize
	// request admitted to submit it (ptone/scion#6853). The artifact's owner is the only recipient.
	// ResourceType is NotificationResourceArtifact, and Excerpt holds the
	// cleaned start of the review's summary note, or is empty when the
	// review has none.
	NotificationKindArtifactReviewSummary = "artifact_review_summary"
	// NotificationKindArtifactReviewMention: a user with read access was
	// @-mentioned in a new or changed CriticMarkup comment on a finalized
	// review (ptone/scion#5114). ResourceType is NotificationResourceArtifact,
	// Excerpt holds the cleaned first comment mentioning the user, and
	// VersionSeq / CommentIndex identify the version and 1-based comment anchor.
	NotificationKindArtifactReviewMention = "artifact_review_mention"
	// NotificationKindSecretPending: an agent saved a user-scope secret
	// that waits for the owner's approval. The owner is the only
	// recipient; AgentID and ProjectID are the writing agent and its
	// project. ResourceType is NotificationResourcePendingSecret and
	// ResourceID the latest pending secret's id. One is stored per owner,
	// writing agent and clock hour and updated in place by each later write
	// in that hour, with the count of that agent's pending secrets; a write
	// that would replace an approved secret is announced separately, at
	// most once per owner, agent and key per hour. It never carries a
	// value.
	NotificationKindSecretPending = "secret_pending"
	// NotificationKindDecisionsWaiting: one coalesced per-user bell item
	// summarizing open decisions waiting on the subscriber across member
	// projects. AgentID and ProjectID are nil UUIDs; ResourceType is
	// NotificationResourceDecisions and ResourceID stores the previous
	// waiting count P as a decimal string ("0" when cleared).
	NotificationKindDecisionsWaiting = "decisions_waiting"
	// NotificationKindTriggerFireFailed: a trigger fire reached a failing
	// outcome (failed, refused, expired, or opt-in skipped / project cap)
	// and notified the definition's creator or delegating user (Stage 2 §10).
	// ResourceType is NotificationResourceTrigger and ResourceID is the
	// trigger UUID.
	NotificationKindTriggerFireFailed = "trigger_fire_failed"
	// NotificationKindBudgetThreshold: a raw-token usage budget crossed a soft
	// (50%, 80%) or hard (100%) threshold. ResourceType is
	// NotificationResourceBudget and ResourceID is the usage_budget_state UUID.
	NotificationKindBudgetThreshold = "budget_threshold"
	// NotificationKindScheduleWakeFailed: a capacity-blocked scheduled wake
	// reached final failure (30m retry window exhausted, queue drop, or
	// superseded by the next recurring tick; ptone/scion#12075). ResourceType
	// is NotificationResourceScheduledEvent and ResourceID is the
	// scheduled_events UUID.
	NotificationKindScheduleWakeFailed = "schedule_wake_failed"
)

// Notification.ResourceType values.
const (
	// NotificationResourceArtifact: ResourceID is an artifact id.
	NotificationResourceArtifact = "artifact"
	// NotificationResourcePendingSecret: ResourceID is a pending secret id.
	NotificationResourcePendingSecret = "pending_secret"
	// NotificationResourceDecisions: ResourceID is the coalesced waiting
	// decision count string for NotificationKindDecisionsWaiting.
	NotificationResourceDecisions = "decisions"
	// NotificationResourceTrigger: ResourceID is a trigger id.
	NotificationResourceTrigger = "trigger"
	// NotificationResourceBudget: ResourceID is a usage_budget_state UUID.
	NotificationResourceBudget = "usage_budget"
	// NotificationResourceScheduledEvent: ResourceID is a scheduled_events UUID.
	NotificationResourceScheduledEvent = "scheduled_event"
)

// Notification.Status values of NotificationKindArtifactGrant rows.
const (
	// NotificationStatusArtifactReviewRequested: the user was given review
	// access and asked to review the artifact.
	NotificationStatusArtifactReviewRequested = "ARTIFACT_REVIEW_REQUESTED"
	// NotificationStatusArtifactReviewDismissed: the requested reviewer
	// dismissed the review request (ptone/scion#9296).
	NotificationStatusArtifactReviewDismissed = "ARTIFACT_REVIEW_DISMISSED"
	// NotificationStatusArtifactShared: the user was given view, edit or
	// manage access to the artifact.
	NotificationStatusArtifactShared = "ARTIFACT_SHARED"
)

// NotificationStatusArtifactReviewSubmitted is the Status of a
// NotificationKindArtifactReviewSummary row: a reviewer finalized a review
// of the user's artifact.
const NotificationStatusArtifactReviewSubmitted = "ARTIFACT_REVIEW_SUBMITTED"

// NotificationStatusArtifactReviewMentioned is the Status of a
// NotificationKindArtifactReviewMention row: a reviewer @-mentioned the user
// in a finalized review comment.
const NotificationStatusArtifactReviewMentioned = "ARTIFACT_REVIEW_MENTIONED"

// NotificationStatusSecretPending is the Status of a
// NotificationKindSecretPending row.
const NotificationStatusSecretPending = "SECRET_PENDING"

// NotificationStatusDecisionsWaiting is the Status of a
// NotificationKindDecisionsWaiting row.
const NotificationStatusDecisionsWaiting = "DECISIONS_WAITING"

// NotificationStatusTriggerFireFailed is the Status of a
// NotificationKindTriggerFireFailed row (Stage 2 §10).
const NotificationStatusTriggerFireFailed = "TRIGGER_FIRE_FAILED"

// NotificationStatusScheduleWakeFailed is the Status of a
// NotificationKindScheduleWakeFailed row (ptone/scion#12075).
const NotificationStatusScheduleWakeFailed = "SCHEDULE_WAKE_FAILED"

// Notification.Status values of NotificationKindBudgetThreshold rows.
const (
	NotificationStatusBudgetWarn50    = "BUDGET_WARN_50"
	NotificationStatusBudgetWarn80    = "BUDGET_WARN_80"
	NotificationStatusBudgetExhausted = "BUDGET_EXHAUSTED"
)

// MatchesActivity returns true if the given activity matches any of the subscription's
// trigger activities. Comparison is case-insensitive.
func (s *NotificationSubscription) MatchesActivity(activity string) bool {
	normalized := strings.ToUpper(activity)
	for _, trigger := range s.TriggerActivities {
		if strings.ToUpper(trigger) == normalized {
			return true
		}
	}
	return false
}

// SubscriptionTemplate represents a pre-configured set of trigger activities
// that can be used as a shortcut when creating subscriptions.
type SubscriptionTemplate struct {
	ID                string   `json:"id"`                // UUID primary key
	Name              string   `json:"name"`              // Display name (e.g., "All Events", "Critical Only")
	Scope             string   `json:"scope"`             // Default scope: "agent" or "project"
	TriggerActivities []string `json:"triggerActivities"` // Pre-configured trigger set
	ProjectID         string   `json:"projectId"`         // Project scope (empty = global)
	CreatedBy         string   `json:"createdBy"`
}

// Notification represents a notification record generated from a subscription match.
type Notification struct {
	ID             string    `json:"id"`             // UUID primary key
	SubscriptionID string    `json:"subscriptionId"` // FK to NotificationSubscription
	AgentID        string    `json:"agentId"`        // Agent that triggered the notification
	ProjectID      string    `json:"projectId"`
	SubscriberType string    `json:"subscriberType"` // "agent" or "user"
	SubscriberID   string    `json:"subscriberId"`
	Status         string    `json:"status"` // Trigger status (UPPER CASE)
	Message        string    `json:"message"`
	Dispatched     bool      `json:"dispatched"`   // Whether dispatch was attempted
	Acknowledged   bool      `json:"acknowledged"` // Whether acknowledged (for human targets)
	CreatedAt      time.Time `json:"createdAt"`
	// DispatchAttempts counts delivery attempts to a subscriber agent. Rows
	// stored before attempts were recorded read 0.
	DispatchAttempts int `json:"dispatchAttempts"`
	// DispatchOutcome is NotificationOutcomeDelivered, NotificationOutcomeFailed,
	// or empty when no outcome is recorded (pending, in flight, or a row
	// stored before outcomes were recorded, whose Dispatched flag keeps its
	// old meaning).
	DispatchOutcome string `json:"dispatchOutcome"`
	// DispatchReason says why a NotificationOutcomeFailed outcome was
	// recorded (a NotificationReason* value). Empty for any other outcome
	// and for rows stored before reasons were recorded.
	DispatchReason string `json:"dispatchReason,omitempty"`
	// NextAttemptAt is the earliest time the dispatch sweep may claim the
	// notification again after a failed delivery; nil means at once.
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	// Kind says what produced the notification (a NotificationKind* value),
	// or is empty when it is not classified. See the NotificationKind*
	// constants.
	Kind string `json:"kind,omitempty"`
	// ResourceType and ResourceID name the thing the notification is about
	// (for example NotificationResourceArtifact and an artifact id). Both
	// are empty when it is not about a resource.
	ResourceType string `json:"resourceType,omitempty"`
	ResourceID   string `json:"resourceId,omitempty"`
	// Excerpt is text another principal wrote, kept apart from Message:
	// for NotificationKindArtifactReviewSummary or
	// NotificationKindArtifactReviewMention, the start of the review's
	// summary note or comment, cleaned when the row is built. Clients show it
	// as plain text, attributed by Message, and never derive a link or a
	// resource from it. Empty for every other kind.
	Excerpt string `json:"excerpt,omitempty"`
	// VersionSeq and CommentIndex identify an artifact version and 1-based
	// comment anchor for deep-linking (e.g. /v/{seq}#comment-{index}).
	// Nil when not applicable.
	VersionSeq   *int `json:"versionSeq,omitempty"`
	CommentIndex *int `json:"commentIndex,omitempty"`
	// ActivitySince anchors a per-period status notification to the watched
	// agent's ActivitySince timestamp for that period. Nil for non-per-period
	// notices and legacy rows.
	ActivitySince *time.Time `json:"activitySince,omitempty"`
}

// Notification.DispatchOutcome values.
const (
	// NotificationOutcomeDelivered: the notification was delivered to its
	// subscriber agent.
	NotificationOutcomeDelivered = "delivered"
	// NotificationOutcomeFailed: dispatch gave up without delivering, either
	// because retries were exhausted (notificationRetryMaxAge in pkg/hub) or
	// because the subscription, subscriber or watched agent is gone. The row
	// stays dispatched so the sweep does not retry it.
	NotificationOutcomeFailed = "failed"
)

// Notification.DispatchReason values, recorded with
// NotificationOutcomeFailed.
const (
	// NotificationReasonExpired: the notification was still undelivered
	// when it reached the maximum retry age, for example because its
	// subscriber stayed suspended or had no runtime broker.
	NotificationReasonExpired = "expired"
	// NotificationReasonSubscriptionGone: the subscription was deleted.
	NotificationReasonSubscriptionGone = "subscription_gone"
	// NotificationReasonSubscriberGone: the subscriber agent was deleted.
	NotificationReasonSubscriberGone = "subscriber_gone"
	// NotificationReasonWatchedAgentGone: the watched agent was deleted.
	NotificationReasonWatchedAgentGone = "watched_agent_gone"
	// NotificationReasonSubscriberHeld: the subscriber agent is held
	// (ptone/scion#7145); the notification was dropped, not delivered.
	NotificationReasonSubscriberHeld = "subscriber_held"
)

// ValidNotificationReason reports whether reason is a known
// NotificationReason* value.
func ValidNotificationReason(reason string) bool {
	switch reason {
	case NotificationReasonExpired, NotificationReasonSubscriptionGone,
		NotificationReasonSubscriberGone, NotificationReasonWatchedAgentGone,
		NotificationReasonSubscriberHeld:
		return true
	}
	return false
}

// Notification retry backoff bounds. The base equals the dispatch sweep
// cadence (a shorter delay would have no effect); the cap keeps a
// subscriber that recovers on its own reachable within an hour.
const (
	NotificationRetryBackoffBase = 5 * time.Minute
	NotificationRetryBackoffMax  = time.Hour
)

// NotificationRetryBackoff returns how long the dispatch sweep waits
// before retrying a notification whose latest delivery attempt failed.
// attempts is the number of delivery attempts made so far, including the
// failed one. The delay starts at NotificationRetryBackoffBase for the
// first attempt and doubles with each further attempt, up to
// NotificationRetryBackoffMax.
func NotificationRetryBackoff(attempts int) time.Duration {
	d := NotificationRetryBackoffBase
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= NotificationRetryBackoffMax {
			return NotificationRetryBackoffMax
		}
	}
	return d
}

// ListOptions provides pagination and filtering for list operations.
type ListOptions struct {
	Limit  int    // Maximum results
	Cursor string // Pagination cursor (opaque string)
	// SkipTotalCount avoids a full matching COUNT query when the caller only
	// needs a bounded page scan.
	SkipTotalCount bool
	// CursorBinding binds cursors to a caller-defined endpoint and filter.
	// Stores reject a cursor whose binding does not match.
	CursorBinding string
	Labels        map[string]string // Label selectors
	// SortBy and SortDir select the agent list's sorted mode: "created" or
	// "updated", with "asc" or "desc". Empty SortBy is the legacy path
	// (ORDER BY created DESC, id DESC), which AgentStore.ListAgents leaves
	// byte-identical to today. Unknown non-empty values fail closed with
	// ErrInvalidInput.
	SortBy  string // Sort field (interpretation is store-specific)
	SortDir string // Sort direction: "asc" or "desc" (default depends on field)
	// SortCursor is the decoded v2 sorted-mode position, consulted only
	// when SortBy is non-empty, in place of Cursor: the caller decodes and
	// validates the opaque cursor itself via store.DecodeAgentCursor before
	// any store call, so this carries the already-trusted position rather
	// than requiring the store to decode an opaque string a second time.
	// nil means page 0. A non-empty Cursor in sorted mode is rejected with
	// ErrInvalidInput. CursorBinding above is still consulted in sorted
	// mode, to mint NextCursor via store.EncodeAgentCursor.
	SortCursor *AgentCursor
}

// ListResult is a generic result container for list operations.
type ListResult[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"nextCursor,omitempty"`
	TotalCount int    `json:"totalCount,omitempty"`
}

// EnvVar represents an environment variable stored in the Hub database.
// Environment variables are scoped to users, projects, or runtime brokers.
type EnvVar struct {
	// Identity
	ID  string `json:"id"`  // UUID primary key
	Key string `json:"key"` // Variable name (e.g., "LOG_LEVEL")

	// Value
	Value string `json:"value"` // Variable value

	// Scope
	Scope   string `json:"scope"`   // user, project, runtime_broker
	ScopeID string `json:"scopeId"` // ID of the scoped entity

	// Metadata
	Description   string `json:"description,omitempty"`   // Optional description
	Sensitive     bool   `json:"sensitive,omitempty"`     // If true, value is masked in responses
	InjectionMode string `json:"injectionMode,omitempty"` // "always" or "as_needed" (default: "as_needed")
	Secret        bool   `json:"secret,omitempty"`        // If true, value is encrypted and never returned
	AllowProgeny  bool   `json:"allowProgeny,omitempty"`  // Progeny access opt-in (user scope, always mode only)

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// Ownership
	CreatedBy string `json:"createdBy,omitempty"`

	// Application management (ptone/scion#11027)
	ManagedBy string `json:"managedBy,omitempty"` // "app" when owned by a bound Scion Application; "" otherwise
	AppSlug   string `json:"appSlug,omitempty"`   // Original app key when renamed at install
}

// Secret represents a secret stored in the Hub database.
// Secret values are never returned in API responses - only metadata.
type Secret struct {
	// Identity
	ID  string `json:"id"`  // UUID primary key
	Key string `json:"key"` // Secret name (e.g., "API_KEY")

	// Value (stored encrypted, never returned in API responses)
	EncryptedValue string `json:"-"` // Encrypted value (never serialized)

	// External reference (e.g., "gcpsm:projects/123/secrets/name" for GCP SM backend)
	SecretRef string `json:"secretRef,omitempty"` // External secret reference

	// Type and Target
	SecretType string `json:"type"`             // environment, file, on_demand (default: environment)
	Target     string `json:"target,omitempty"` // Projection target: env var name or file path (omitted for on_demand)

	// Scope
	Scope   string `json:"scope"`   // user, project, runtime_broker
	ScopeID string `json:"scopeId"` // ID of the scoped entity

	// Metadata
	Description      string `json:"description,omitempty"`      // Optional description
	InjectionMode    string `json:"injectionMode,omitempty"`    // "always" or "as_needed" (default: as_needed)
	AllowProgeny     bool   `json:"allowProgeny,omitempty"`     // Progeny access opt-in (user scope only)
	AllowAuthRefresh bool   `json:"allowAuthRefresh,omitempty"` // Layer 2 key-scoped CAS auth-refresh write-back opt-in (default: false)
	Version          int    `json:"version"`                    // Incremented on each value update

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// Ownership
	CreatedBy string `json:"createdBy,omitempty"`
	UpdatedBy string `json:"updatedBy,omitempty"`
}

// SecretMetaUpdate contains fields for a metadata-only secret update.
// Only non-zero fields are applied. The encrypted value is never modified.
type SecretMetaUpdate struct {
	Description      *string // pointer: nil = no change, "" = clear
	InjectionMode    string  // "" = no change
	SecretType       string  // "" = no change
	Target           string  // "" = no change
	AllowProgeny     *bool   // pointer: nil = no change
	AllowAuthRefresh *bool   // pointer: nil = no change
	UpdatedBy        string
}

// SecretType constants define how a secret is projected into the agent container.
const (
	SecretTypeEnvironment = "environment" // Injected as environment variable (default)
	SecretTypeFile        = "file"        // Written to a file at the specified Target path
	SecretTypeOnDemand    = "on_demand"   // Never injected at start; read explicitly by agents via CLI/runtime API
	SecretTypeInternal    = "internal"    // Hub-internal infrastructure key; never projected into agent environments
)

// Scope constants for environment variables and secrets.
const (
	ScopeHub           = "hub"
	ScopeUser          = "user"
	ScopeProject       = "project"
	ScopeRuntimeBroker = "runtime_broker"
	ScopeAgent         = "agent"
)

// ScopeIDHub was previously a fixed sentinel "hub". It is now the hub's
// instance ID, resolved at startup from config or hostname hash.
// All call sites must pass the resolved hub ID instead of this constant.
// Removed to force compile-time breakage at all callers.

// InjectionMode constants for environment variables.
const (
	InjectionModeAlways   = "always"
	InjectionModeAsNeeded = "as_needed"
)

// =============================================================================
// Groups and Policies (Hub Permissions System)
// =============================================================================

// Group represents a user group in the Hub database.
// Groups support hierarchical membership through nested groups.
type Group struct {
	// Identity
	ID          string `json:"id"`   // UUID primary key
	Name        string `json:"name"` // Human-friendly display name
	Slug        string `json:"slug"` // URL-safe identifier
	Description string `json:"description,omitempty"`
	GroupType   string `json:"groupType,omitempty"` // "explicit" or "project_agents"
	ProjectID   string `json:"projectId,omitempty"` // FK to Project.ID (for project_agents groups)

	// Hierarchy
	ParentID string `json:"parentId,omitempty"` // Optional parent group for hierarchy

	// Metadata (stored as JSON)
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// Ownership
	CreatedBy string `json:"createdBy,omitempty"`
	OwnerID   string `json:"ownerId,omitempty"`

	// SCIM 2.0 provisioning metadata. Store-internal: never serialized.
	SCIMExternalID string `json:"-"`
	SCIMManaged    bool   `json:"-"`

	// Fixture is the creation-time test-identity provenance stamp. It is
	// written only at create, from the hub's server-side resolution
	// (pkg/hub/fixture_provenance.go), and no update path can change it.
	// json:"-": no request decodes it and no response carries it.
	Fixture FixtureProvenance `json:"-"`
}

// GroupMember represents membership in a group.
// Members can be users, other groups (for nested group support), or agents.
type GroupMember struct {
	GroupID    string    `json:"groupId"`    // The group this membership belongs to
	MemberType string    `json:"memberType"` // "user", "group", or "agent"
	MemberID   string    `json:"memberId"`   // User ID, Group ID, or Agent ID
	Role       string    `json:"role"`       // "member", "admin", "owner"
	AddedAt    time.Time `json:"addedAt"`
	AddedBy    string    `json:"addedBy,omitempty"`
	// ExpiresAt bounds the membership: past it the membership confers
	// nothing and is not read. Nil is unbounded. Grant shaping forces it
	// for a membership an admin-kind test identity adds.
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	// IssuanceID is the issuance ID of the admin-kind test identity whose
	// request created the row (admin tier A3 grant shaping). The store sets
	// it only from the context's GrantShaping; a value supplied by the
	// caller is ignored.
	IssuanceID *string `json:"issuanceId,omitempty"`
}

// GroupMemberType constants
const (
	GroupMemberTypeUser  = "user"
	GroupMemberTypeGroup = "group"
	GroupMemberTypeAgent = "agent"
)

// GroupType constants
const (
	GroupTypeExplicit      = "explicit"
	GroupTypeProjectAgents = "project_agents" // Watch all agents in a project
)

// PolicyPrincipalType agent constant
const (
	PolicyPrincipalTypeAgent = "agent"
)

// GroupMemberRole constants
const (
	GroupMemberRoleMember = "member"
	GroupMemberRoleAdmin  = "admin"
	GroupMemberRoleOwner  = "owner"
)

// Policy defines access control rules in the Hub.
// Policies specify what actions are allowed or denied on resources.
type Policy struct {
	// Identity
	ID          string `json:"id"`                    // UUID primary key
	Name        string `json:"name"`                  // Human-friendly name
	Description string `json:"description,omitempty"` // Detailed description

	// Scope
	ScopeType string `json:"scopeType"` // "hub", "project", "resource"
	ScopeID   string `json:"scopeId"`   // ID of the scoped entity (empty for hub scope)

	// Resource targeting
	ResourceType string `json:"resourceType"`         // "*" for all, or specific type (agent, project, etc.)
	ResourceID   string `json:"resourceId,omitempty"` // Specific resource ID (optional)

	// Permissions
	Actions []string `json:"actions"` // Actions like "read", "write", "delete", "*"
	Effect  string   `json:"effect"`  // "allow" or "deny"

	// Conditions (stored as JSON)
	Conditions *PolicyConditions `json:"conditions,omitempty"`

	// Priority for conflict resolution (higher = evaluated first)
	Priority int `json:"priority"`

	// Metadata (stored as JSON)
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// Ownership
	CreatedBy string `json:"createdBy,omitempty"`

	// Origin tracks how the policy was created.
	// "" (empty) = user-created (default), "seeded" = created by startup seeder.
	Origin string `json:"origin,omitempty"`

	// PolicyKind distinguishes user-created explicit policies from seeded defaults.
	// "explicit" = user-created policy (default), "default" = seeded system default.
	PolicyKind string `json:"policyKind,omitempty"`
}

// PolicyOrigin constants
const (
	PolicyOriginSeeded = "seeded"
)

// PolicyKind constants
const (
	PolicyKindExplicit = "explicit"
	PolicyKindDefault  = "default"
)

// DelegatedFromCondition specifies a delegation source for policy matching.
// When set on a policy, the policy applies to agents whose creator matches.
type DelegatedFromCondition struct {
	PrincipalType string `json:"principalType"` // "user"
	PrincipalID   string `json:"principalId"`   // User UUID
}

// PolicyConditions provides optional conditional logic for policies.
type PolicyConditions struct {
	Labels             map[string]string       `json:"labels,omitempty"`             // Resource must have these labels
	ValidFrom          *time.Time              `json:"validFrom,omitempty"`          // Policy valid from this time
	ValidUntil         *time.Time              `json:"validUntil,omitempty"`         // Policy valid until this time
	SourceIPs          []string                `json:"sourceIps,omitempty"`          // Allowed source IP ranges (CIDR)
	DelegatedFrom      *DelegatedFromCondition `json:"delegatedFrom,omitempty"`      // Match agents delegated from a specific principal
	DelegatedFromGroup string                  `json:"delegatedFromGroup,omitempty"` // Match agents whose creator is in this group
}

// PolicyEffect constants
const (
	PolicyEffectAllow = "allow"
	PolicyEffectDeny  = "deny"
)

// PolicyScopeType constants
const (
	PolicyScopeHub      = "hub"
	PolicyScopeProject  = "project"
	PolicyScopeResource = "resource"
)

// PolicyBinding links a principal (user or group) to a policy.
type PolicyBinding struct {
	PolicyID      string `json:"policyId"`
	PrincipalType string `json:"principalType"` // "user" or "group"
	PrincipalID   string `json:"principalId"`
}

// PolicyPrincipalType constants
const (
	PolicyPrincipalTypeUser  = "user"
	PolicyPrincipalTypeGroup = "group"
)

// =============================================================================
// Lifecycle Hooks (Configurable Agent Lifecycle Hooks)
// =============================================================================

// LifecycleHook is a Hub database record, authored by hub administrators, that
// fires an HTTP/webhook action when a matching agent crosses an authoritative
// phase transition (trigger). It is a sibling of Policy.
type LifecycleHook struct {
	// Identity
	ID   string `json:"id"`   // UUID primary key
	Name string `json:"name"` // Human-friendly label (not an identity)

	// Scope
	ScopeType string `json:"scopeType"`         // "hub" (v1); "project" reserved
	ScopeID   string `json:"scopeId,omitempty"` // Empty for hub scope

	// Selection: which agents this hook applies to (stored as JSON)
	Selector *LifecycleHookSelector `json:"selector,omitempty"`

	// Trigger: authoritative phase transition that fires the hook.
	Trigger string `json:"trigger"` // running | suspended | stopped | error

	// Action: HTTP/webhook request to perform (stored as JSON)
	Action *LifecycleHookAction `json:"action,omitempty"`

	// ExecutionIdentity references the managed GCP service account record ID
	// (UUID) the hook runs as.
	ExecutionIdentity string `json:"executionIdentity,omitempty"`

	// Enabled gates whether the hook fires.
	Enabled bool `json:"enabled"`

	// Timestamps
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// Authorship
	CreatedBy string `json:"createdBy,omitempty"`

	// Optimistic locking (existing pattern, mirrors Agent.StateVersion).
	StateVersion int64 `json:"stateVersion"`
}

// LifecycleHookSelector describes which agents a lifecycle hook applies to.
// Matching is performed against attributes persisted on the agent. v1 supports
// project_id and template; label-based selection is a future enhancement.
type LifecycleHookSelector struct {
	ProjectID string `json:"projectId,omitempty"`
	Template  string `json:"template,omitempty"`
}

// LifecycleHookAction describes the HTTP/webhook request a lifecycle hook
// performs when it fires.
type LifecycleHookAction struct {
	Type           string            `json:"type,omitempty"` // "http" | "webhook"
	Method         string            `json:"method,omitempty"`
	URL            string            `json:"url,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Body           string            `json:"body,omitempty"`
	OnError        string            `json:"onError,omitempty"`        // "log" (default) | "retry"
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"` // Per-action timeout in seconds

	// AllowedUntrustedVars is the admin-curated allow-list of untrusted
	// variable names that may appear in the action body. Untrusted variables
	// used anywhere in the action are rejected unless listed here, and even
	// allow-listed variables are permitted only in the body (never URL
	// host/path, query, or headers). The admin must consciously opt-in each
	// untrusted variable, preventing e.g. an agent-controlled callback_url
	// from being substituted under the service-account's authority.
	AllowedUntrustedVars []string `json:"allowedUntrustedVars,omitempty"`
}

// LifecycleHookScopeType constants
const (
	LifecycleHookScopeHub     = "hub"
	LifecycleHookScopeProject = "project"
)

// LifecycleHookTrigger constants (v1 authoritative phase transitions).
const (
	LifecycleHookTriggerRunning   = "running"
	LifecycleHookTriggerSuspended = "suspended"
	LifecycleHookTriggerStopped   = "stopped"
	LifecycleHookTriggerError     = "error"
	// LifecycleHookTriggerHalted fires when the platform halts an agent
	// (ptone/scion#4853).
	LifecycleHookTriggerHalted = "halted"
)

// LifecycleHookActionType constants (v1).
const (
	LifecycleHookActionHTTP    = "http"
	LifecycleHookActionWebhook = "webhook"
)

// LifecycleHookActionOnError constants
const (
	LifecycleHookOnErrorLog   = "log"
	LifecycleHookOnErrorRetry = "retry"
)

// =============================================================================
// User Access Tokens (UATs)
// =============================================================================

// UserAccessToken represents a scoped personal access token.
// UATs are opaque bearer tokens that carry project-scoped, action-limited permissions.
type UserAccessToken struct {
	ID      string `json:"id"`     // UUID
	UserID  string `json:"userId"` // FK to User.ID
	Name    string `json:"name"`   // User-provided label
	Prefix  string `json:"prefix"` // First N chars for identification
	KeyHash string `json:"-"`      // SHA-256 hash (never exposed)

	// Scoping
	//
	// BoundaryKind is the credential-side boundary this token was issued
	// under (permissions.BoundaryKind: "project" or "hub"). ProjectID is
	// set iff BoundaryKind == "project"; it is empty for a hub-boundary
	// token and must never be interpreted as hub — an empty or missing
	// ProjectID with a "project" BoundaryKind is invalid, not hub-scoped
	// (see ValidateBoundary).
	BoundaryKind string   `json:"boundaryKind"`
	ProjectID    string   `json:"projectId"` // set iff BoundaryKind == "project"; empty otherwise; never interpreted as hub
	Scopes       []string `json:"scopes"`    // Action scopes (resource:action pairs)

	// CeilingVersion and CeilingPermissionIDs hold the normalized, frozen
	// permission ceiling. CeilingVersionUnspecified (zero value) with
	// CeilingPermissionIDs == nil means no ceiling has been persisted for
	// this row yet: NormalizedCeiling recomputes it from Scopes via the
	// frozen legacy snapshot rather than trusting a zero value that could
	// equally mean "persisted, and resolves to nothing." Once
	// CeilingPermissionIDs is non-nil — backfilled, or set at mint for any
	// CeilingVersionV1+ row — it is the authoritative, already-resolved
	// value and Scopes is retained only for display/audit, never re-derived.
	// Excluded from JSON: the HTTP token response is a separate type, and
	// omitempty would collapse the nil-vs-empty-list distinction on a round
	// trip.
	CeilingVersion       permissions.CeilingVersion `json:"-"`
	CeilingPermissionIDs []string                   `json:"-"`

	// Lifecycle
	Revoked   bool       `json:"revoked"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"` // Required for UATs
	LastUsed  *time.Time `json:"lastUsed,omitempty"`
	Created   time.Time  `json:"created"`

	// E.1 descriptive credential metadata. Immutable after issuance: there
	// is no update path. nil/empty means no metadata was supplied (always
	// true for tokens created before E.1).
	Purpose *string           `json:"purpose,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
}

// NormalizedCeiling returns t's FrozenPermissionCeiling. A row that has never
// been normalized — CeilingVersion is CeilingVersionUnspecified and
// CeilingPermissionIDs is nil, meaning no value has been persisted, not even
// an explicit empty one — is normalized on the fly from the raw stored Scopes
// via permissions.NormalizeLegacyUATScopes, the frozen legacy snapshot. This
// never calls the live, mutable permissions.ResolveSelector, so a later
// Registry or alias change cannot retroactively change what an existing
// token means. Once CeilingPermissionIDs has been persisted
// (by the migration backfill, or because the token was minted under
// CeilingVersionV1+), that value is authoritative and is returned as-is,
// including when it is an explicit empty list — which denies, not
// "unrestricted."
func (t *UserAccessToken) NormalizedCeiling() permissions.FrozenPermissionCeiling {
	if t.CeilingVersion == permissions.CeilingVersionUnspecified && t.CeilingPermissionIDs == nil {
		return permissions.FrozenPermissionCeiling{
			Version:       permissions.CeilingVersionUnspecified,
			PermissionIDs: permissions.NormalizeLegacyUATScopes(t.Scopes),
		}
	}
	return permissions.FrozenPermissionCeiling{
		Version:       t.CeilingVersion,
		PermissionIDs: t.CeilingPermissionIDs,
	}
}

// ErrInvalidUATBoundary is returned when a UserAccessToken's BoundaryKind/
// ProjectID combination is invalid: an unrecognized kind, a "project"
// boundary with a missing, malformed or nil-UUID project ID, or a "hub" boundary
// carrying a project ID. A row that fails this must never authenticate: an
// empty or malformed ProjectID is never coerced into a hub boundary, and an
// invalid row is rejected rather than repaired or trusted.
var ErrInvalidUATBoundary = errors.New("invalid user access token boundary")

// ValidateBoundary reports whether t's BoundaryKind/ProjectID combination is
// well-formed. It shares its kind/project-id-presence rule with
// permissions.ValidBoundary — the same rule pkg/hub's TokenBoundary.Valid()
// calls — so store-layer and authorization-layer validation cannot drift.
// It additionally requires ProjectID to parse as a non-nil UUID when
// BoundaryKind is "project", since pkg/store owns the wire representation of
// that ID. The nil UUID is rejected because no project carries it: a stored
// empty project_id string scans back as the nil UUID, so accepting it would let a
// row with no project authenticate as a project token.
func (t *UserAccessToken) ValidateBoundary() error {
	kind := permissions.BoundaryKind(t.BoundaryKind)
	if !permissions.ValidBoundary(kind, t.ProjectID) {
		return fmt.Errorf("%w: kind=%q project_id_set=%v", ErrInvalidUATBoundary, t.BoundaryKind, t.ProjectID != "")
	}
	if kind == permissions.BoundaryKindProject {
		id, err := uuid.Parse(t.ProjectID)
		if err != nil {
			return fmt.Errorf("%w: project id is not a valid UUID", ErrInvalidUATBoundary)
		}
		if id == uuid.Nil {
			return fmt.Errorf("%w: project id is the nil UUID", ErrInvalidUATBoundary)
		}
	}
	return nil
}

// UATPrefix is the token prefix that distinguishes UATs from other token types.
const UATPrefix = "scion_pat_"

// SCIM bearer token constants.
const (
	// SCIMTokenPrefix distinguishes SCIM provisioning bearer tokens from PATs
	// and other credential kinds so UnifiedAuthMiddleware always isolates them.
	SCIMTokenPrefix = "scion_scim_"
	// SCIMTokenDefaultExpiry is the default SCIM token lifetime when omitted.
	SCIMTokenDefaultExpiry = 90 * 24 * time.Hour
)

// SCIMToken represents a bearer token issued for SCIM 2.0 identity provisioning.
// KeyHash holds the SHA-256 hex digest of the raw token and is tagged json:"-"
// so it is never exposed in serialized responses.
type SCIMToken struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Prefix    string     `json:"prefix"`
	KeyHash   string     `json:"-"`
	CreatedBy string     `json:"createdBy,omitempty"`
	Created   time.Time  `json:"created"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	LastUsed  *time.Time `json:"lastUsed,omitempty"`
	Revoked   bool       `json:"revoked"`
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
	RevokedBy string     `json:"revokedBy,omitempty"`
}

// UAT scope constants define the allowed capability scopes. Stale legacy
// constants are retained for old stored-token metadata, but UATValidScopes below
// is registry-derived and controls newly-created tokens.
const (
	UATScopeProjectRead         = permissions.ResourceProject + ":" + permissions.ActionRead
	UATScopeProjectUpdate       = permissions.ResourceProject + ":" + permissions.ActionUpdate
	UATScopeProjectSecretRead   = permissions.UATScopeProjectSecretRead
	UATScopeAgentCreate         = permissions.ResourceAgent + ":" + permissions.ActionCreate
	UATScopeAgentRead           = permissions.ResourceAgent + ":" + permissions.ActionRead
	UATScopeAgentList           = permissions.ResourceAgent + ":" + permissions.ActionList
	UATScopeAgentStart          = "agent:start"    // legacy stale scope; not valid for new tokens
	UATScopeAgentStop           = "agent:stop"     // legacy stale scope; not valid for new tokens
	UATScopeAgentMessage        = "agent:message"  // registry-backed scope (D2); valid for new tokens
	UATScopeAgentDispatch       = "agent:dispatch" // legacy stale scope; not valid for new tokens
	UATScopeAgentDelete         = permissions.ResourceAgent + ":" + permissions.ActionDelete
	UATScopeAgentAttach         = permissions.ResourceAgent + ":" + permissions.ActionAttach
	UATScopeAgentPortAccess     = permissions.ResourceAgent + ":" + permissions.ActionPortAccess
	UATScopeAgentManage         = permissions.UATScopeAgentManage         // Convenience alias
	UATScopeSkillManage         = permissions.UATScopeSkillManage         // Convenience alias
	UATScopeTemplateManage      = permissions.UATScopeTemplateManage      // Convenience alias
	UATScopeHarnessConfigManage = permissions.UATScopeHarnessConfigManage // Convenience alias
	UATScopeGroupManage         = permissions.UATScopeGroupManage         // Convenience alias
)

// UATValidScopes is the set of all valid UAT scope strings.
var UATValidScopes = permissions.UATValidScopes()

// UATManageScopes are the scopes expanded from the agent:manage alias.
var UATManageScopes = permissions.UATManageScopes()

// UATScopeToAction maps a UAT scope to its resource type and action.
func UATScopeToAction(scope string) (resourceType string, action string) {
	parts := strings.SplitN(scope, ":", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return parts[0], parts[1]
}

// UATMaxPerUser is the maximum number of tokens a user may hold.
const UATMaxPerUser = 50

// UATMaxExpiry is the maximum expiry duration for a UAT (1 year).
const UATMaxExpiry = 365 * 24 * time.Hour

// UATDefaultExpiry is the default expiry duration when not specified (90 days).
const UATDefaultExpiry = 90 * 24 * time.Hour

// =============================================================================
// GCP Service Accounts (GCP Identity for Agents)
// =============================================================================

// GCPServiceAccount represents a GCP service account registered for use by agents.
// No key material is stored — the Hub's own GCP identity impersonates the SA at
// token-generation time via the IAM Credentials API.
type GCPServiceAccount struct {
	ID                 string    `json:"id"`                      // UUID
	Scope              string    `json:"scope"`                   // "hub", "project", "user"
	ScopeID            string    `json:"scopeId"`                 // ID of the hub/project/user
	Email              string    `json:"email"`                   // e.g. "agent-worker@project.iam.gserviceaccount.com"
	ProjectID          string    `json:"projectId"`               // GCP project containing the SA
	DisplayName        string    `json:"displayName"`             // Human-friendly label
	DefaultScopes      []string  `json:"defaultScopes,omitempty"` // OAuth scopes (default: cloud-platform)
	Verified           bool      `json:"verified"`                // Hub confirmed it can impersonate this SA
	VerifiedAt         time.Time `json:"verifiedAt,omitempty"`
	VerificationStatus string    `json:"verificationStatus,omitempty"` // "unverified", "verified", "failed"
	VerificationError  string    `json:"verificationError,omitempty"`  // Error message when verification failed
	CreatedBy          string    `json:"createdBy"`                    // User who registered it
	CreatedAt          time.Time `json:"createdAt"`
	Managed            bool      `json:"managed"`             // true = created by Hub, false = BYOSA
	ManagedBy          string    `json:"managedBy,omitempty"` // Hub instance ID that minted this SA
}

// ReachableFromProject reports whether the service account may be addressed
// from within the given project.
//
// A project-scoped account is reachable only from the project it belongs to. A
// hub-scoped account is reachable from every project: that is what hub scope
// means, and an agent in any project may be assigned one. Every other scope --
// user scope today -- is not reachable from a project at all, which is the
// fail-closed default rather than an omission.
//
// This lives on the type because it is a statement about the type: the answer
// is a function of Scope and ScopeID and nothing else, with no request, store,
// or caller involved. It is a method for the same reason. Every place that
// needs to decide whether an account is usable from a project is asking this
// one question, and the question has exactly one correct answer, so there
// should be exactly one place it is written down. It was previously an
// unexported helper in the hub package, where packages that cannot import hub
// could not reach it and would have had to reimplement it -- which is the
// failure this placement removes rather than the reason for it.
//
// Note what it does NOT do. It answers reachability, not permission: an
// account that is reachable from a project must still pass the authorization
// check appropriate to its scope, and a hub-scoped account reachable from
// everywhere is precisely the case where those two answers differ. Keeping
// them separate is what stops "visible from this project" from silently
// becoming "manageable by this project's owner".
//
// It also deliberately does not compare ScopeID against a hub ID in the hub
// case. On a hub-scoped account ScopeID records which hub instance registered
// it and is provenance, never a predicate; the hub ID derives from config or a
// hostname hash and is not stable across a redeploy.
func (sa *GCPServiceAccount) ReachableFromProject(projectID string) bool {
	if sa == nil {
		return false
	}
	switch sa.Scope {
	case ScopeHub:
		return true
	case ScopeProject:
		return sa.ScopeID == projectID
	default:
		return false
	}
}

// GCPIdentityConfig holds the GCP identity assignment for an agent.
type GCPIdentityConfig struct {
	MetadataMode        string `json:"metadataMode"`                  // "block", "passthrough", "assign"
	ServiceAccountID    string `json:"serviceAccountId,omitempty"`    // FK to GCPServiceAccount (required for "assign")
	ServiceAccountEmail string `json:"serviceAccountEmail,omitempty"` // Denormalized for runtime use
	ProjectID           string `json:"projectId,omitempty"`           // Denormalized

	// RequireLocalRuntime marks a "passthrough" mode as granted by the
	// hub-default or project-default rung, both confined by
	// hubDefaultPassthroughAllowed (default_gcp_identity.go), never by an
	// explicit request. The hub resolves the runtime this agent will
	// dispatch under from the broker's own registration data, which can
	// differ from what the broker resolves at dispatch time against
	// project-effective settings. The broker re-checks this flag once it
	// knows the real resolved runtime, and downgrades to "block" itself if
	// that runtime turns out not to be a local container runtime — a second
	// line of defense behind the hub-side gate, not a replacement for it.
	RequireLocalRuntime bool `json:"requireLocalRuntime,omitempty"`
}

// GCPVerificationStatus constants describe the outcome of the Hub's last
// impersonation check against a service account. The Verified bool cannot
// distinguish "never checked" from "checked and rejected", so the status is
// persisted alongside it. Mirrors the GCPVerificationStatus union in
// web/src/shared/types.ts.
const (
	GCPVerificationUnverified = "unverified"
	GCPVerificationVerified   = "verified"
	GCPVerificationFailed     = "failed"
)

// GCPIdentity metadata mode constants.
const (
	GCPMetadataModeBlock       = "block"
	GCPMetadataModePassthrough = "passthrough"
	GCPMetadataModeAssign      = "assign"
)

// =============================================================================
// Conversion Functions: Store -> API
//
// These functions convert persistence models to API models for external use.
// Key ID semantics:
//   - store.Agent.ID   = UUID (database primary key, globally unique)
//   - store.Agent.Slug = URL-safe identifier (unique per project)
//   - api.AgentInfo.ID   = Hub UUID (same as store.Agent.ID)
//   - api.AgentInfo.Slug = URL-safe identifier (same as store.Agent.Slug)
//   - api.AgentInfo.ContainerID = Runtime container ID (ephemeral, runtime-assigned)
// =============================================================================

// =============================================================================
// Messages (Bidirectional Human-Agent Messaging)
// =============================================================================

// Message represents a persisted structured message between agents and humans.
type Message struct {
	ID          string `json:"id"`
	ProjectID   string `json:"projectId"`
	Sender      string `json:"sender"`    // "user:alice", "agent:code-reviewer"
	SenderID    string `json:"senderId"`  // UUID or identity key
	Recipient   string `json:"recipient"` // "user:alice", "agent:code-reviewer"
	RecipientID string `json:"recipientId"`
	Msg         string `json:"msg"`
	Type        string `json:"type"` // "instruction", "input-needed", "state-change"
	Urgent      bool   `json:"urgent,omitempty"`
	Broadcasted bool   `json:"broadcasted,omitempty"`
	Read        bool   `json:"read"` // Whether recipient has read/acknowledged
	// AgentID is a non-directional "involved agent" filter key: outbound and
	// agent-to-agent DM writers set it to the sender agent, whereas inbound and
	// user-to-agent writers set it to the recipient agent. Code that needs the
	// specific sender or recipient MUST read SenderID or RecipientID instead.
	AgentID        string    `json:"agentId"`
	GroupID        string    `json:"groupId,omitempty"`
	Channel        string    `json:"channel,omitempty"`
	ConversationID string    `json:"conversationId,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	// Cross-project provenance (Phase 2, D4).
	// Server-derived project IDs for the sender and recipient. Nullable for
	// humans and legacy records. Names are display metadata; IDs are authority.
	SenderProjectID    *string `json:"senderProjectId,omitempty"`
	RecipientProjectID *string `json:"recipientProjectId,omitempty"`

	// AuthorizingUserID and DelegationGrantID attribute a message sent
	// with an agent delegated credential (.design/agent-delegation.md
	// §14.5): the user who issued the grant and the grant. Sender and
	// SenderID name the actor agent, never the issuer. Empty for every
	// other message.
	AuthorizingUserID string `json:"authorizingUserId,omitempty"`
	DelegationGrantID string `json:"delegationGrantId,omitempty"`

	// DispatchState tracks cross-node delivery of the message to the broker:
	// pending|dispatched|failed. The message row is its own durable dispatch
	// intent (design §5.2/§6.1).
	DispatchState         string           `json:"dispatchState,omitempty"`
	DispatchedAt          *time.Time       `json:"dispatchedAt,omitempty"`
	DeliveredAt           *time.Time       `json:"deliveredAt,omitempty"`
	DeliveringAt          *time.Time       `json:"deliveringAt,omitempty"`
	DeliveryOutcome       *DeliveryOutcome `json:"deliveryOutcome,omitempty"`
	DeliveryStatus        string           `json:"deliveryStatus,omitempty"`
	DispatchFailureReason *string          `json:"dispatchFailureReason,omitempty"`

	// Hold-until-session re-drive fields (ptone/scion#7881, #10319). Internal
	// store fields only — never serialized to API, history, or SSE responses.
	HoldUntil          *time.Time `json:"-"`
	HoldLaunchID       string     `json:"-"`
	HoldKind           string     `json:"-"`
	NotReached         string     `json:"-"`
	NotReachedAt       *time.Time `json:"-"`
	ScheduledEventID   string     `json:"-"`
	TriggerFireID      string     `json:"-"`
	DelegateRequestKey string     `json:"-"`
	// OnBehalfOf is the Hub-stamped visible address ("user:<name>") of the
	// owning user of a personal-delegate send (ptone/scion#12514). Set only by
	// the delegate send service on new messages; empty on every other message
	// and on rows that predate it (never backfilled).
	OnBehalfOf string `json:"onBehalfOf,omitempty"`
	// ChatV2Origin records that the row was created by the chat-v2 send path
	// (sendAgentRouted) so held-message redrive can translate @mentions without
	// consulting ThreadID (ptone/scion#9633). Internal store field only.
	ChatV2Origin bool `json:"-"`

	// FanoutCopy marks TypeMention fan-out copies that share a conversation
	// with their primary message so conversation listings can exclude
	// duplicates while keeping sole-copy mention rows visible (ptone/scion#8303).
	// Internal store field only — never serialized.
	FanoutCopy bool `json:"-"`

	// FanoutPrimaryID links a FanoutCopy=true row to its primary message ID so
	// retention purges can promote a surviving copy (and reparent remaining
	// siblings) instead of stranding hidden copies (ptone/scion#10862).
	// Internal store field only — never serialized.
	FanoutPrimaryID string `json:"-"`

	// ReplyToMessageID records the authoritative parent message ID when this
	// message is an explicit reply (e.g. an agent reply to an outbound
	// personal-delegate dispatch; ptone/scion#12406). Empty when omitted.
	ReplyToMessageID string `json:"replyToMessageId,omitempty"`

	// SourceConversationID and SourceMessageID record a Hub-authorized
	// cross-conversation source reference for a Live message (ptone/scion#13359).
	// Distinct from same-conversation ReplyToMessageID: both are set together or
	// both are empty.
	SourceConversationID string `json:"sourceConversationId,omitempty"`
	SourceMessageID      string `json:"sourceMessageId,omitempty"`

	// ConversationSeq is the commit-ordered per-conversation sequence number
	// allocated in CreateMessage (ptone/scion#8136). Internal store field only;
	// API responses expose opaque cursors instead.
	ConversationSeq int64 `json:"-"`

	// SkipConversationActivity tells CreateMessage to allocate conversation_seq
	// without advancing conversations.last_activity_at or clearing archived_at
	// (ptone/scion#1039). Internal store field only — never serialized.
	SkipConversationActivity bool `json:"-"`

	// DeferredAttachments is never stored. For a deferred message, the
	// conversation messages route lists its attachments stored as
	// artifacts here, to a reader only, so catch-up can say they were not
	// delivered (ptone/scion#4596).
	DeferredAttachments []DeferredAttachment `json:"deferredAttachments,omitempty"`

	// Attachments lists the attachments of the message the caller may read,
	// filled on read routes only. Never persisted (ptone/scion#9579, #3672).
	Attachments []MessageAttachment `json:"attachments,omitempty"`

	// Reactions summarises reactions on the message (ptone/scion#1039).
	// Filled on read routes only. Never persisted.
	Reactions *MessageReactions `json:"reactions,omitempty"`

	// ReactionEvent describes a TypeReaction row (ptone/scion#1039).
	// Filled on read routes only. Never persisted.
	ReactionEvent *ReactionEventView `json:"reactionEvent,omitempty"`

	// EditedAt is the timestamp when the message was last edited (from
	// webchat_message_ext). Filled on canonical read routes only so callers
	// (including agents comparing reactedAt with editedAt, design §3.1 D6)
	// can tell whether a message was edited. Never persisted.
	EditedAt *time.Time `json:"editedAt,omitempty"`
}

// MessageReactions summarises reactions on a message (ptone/scion#1039).
type MessageReactions struct {
	Rev   int64             `json:"rev"`
	Items []ReactionSummary `json:"items"`
}

// ReactionSummary summarises one emoji's reactions on a message.
type ReactionSummary struct {
	Emoji  string              `json:"emoji"`
	Name   string              `json:"name"`
	Count  int                 `json:"count"`
	Mine   bool                `json:"mine,omitempty"`
	Actors []ReactionActorView `json:"actors"`
}

// ReactionActorView identifies one actor who reacted with a given emoji.
type ReactionActorView struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	ReactedAt time.Time `json:"reactedAt"`
	Source    string    `json:"source,omitempty"`
}

// ReactionEventView describes a hub-minted reaction history row.
type ReactionEventView struct {
	Op              string `json:"op"`
	Emoji           string `json:"emoji"`
	Name            string `json:"name"`
	TargetMessageID string `json:"targetMessageId"`
	TargetSender    string `json:"targetSender,omitempty"`
	// TargetSenderName is the display name of a user target sender; empty for
	// an agent sender (whose slug is its name) or an unresolvable user.
	TargetSenderName string `json:"targetSenderName,omitempty"`
	TargetExcerpt    string `json:"targetExcerpt,omitempty"`
}

// DeferredAttachment names one attachment of a deferred message: its
// reduced file name and size, and nothing else.
type DeferredAttachment struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// MessageAttachment describes one attachment of a message returned on
// message and conversation read routes (ptone/scion#9579, #3672).
type MessageAttachment struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Size        int64    `json:"size"`
	ContentType string   `json:"contentType"`
	SHA256      string   `json:"sha256,omitempty"`
	Ref         string   `json:"ref,omitempty"`
	Source      string   `json:"source,omitempty"`
	PublishedAs []string `json:"publishedAs,omitempty"`
}

// MessageFilter defines query parameters for listing messages.
type MessageFilter struct {
	ProjectID string // Filter by project
	// AgentID filters on the non-directional messages.agent_id column (the
	// single involved-agent key recorded at creation time, which is the sender
	// on agent-to-agent DMs). Callers needing messages where an agent is
	// specifically the sender, recipient, or either participant should use
	// SenderID, RecipientID, or ParticipantID instead.
	AgentID     string
	RecipientID string // Filter by recipient
	SenderID    string // Filter by sender
	// ParticipantID matches messages where the given ID is either the
	// recipient or the sender — i.e. "messages this user participated
	// in". Exactly what you want when rendering a bidirectional
	// conversation view. Combined with AgentID this returns both sides
	// of the chat between the user and an agent. Ignored when empty.
	// Evaluated independently of RecipientID/SenderID; callers
	// generally pick one approach or the other.
	ParticipantID string
	// Sender matches messages where the Sender text field equals the
	// given value (e.g. "agent:my-slug"). Unlike SenderID (which matches
	// the sender_id UUID column), this matches the human-readable
	// sender label. Useful for finding messages from agents that were
	// persisted before SenderID was reliably populated.
	Sender       string
	OnlyUnread   bool     // Only unread messages
	Type         string   // Filter by message type
	ExcludeTypes []string // Exclude message types (e.g. mention fan-out copies, reaction history rows)
	// ExcludeFanoutCopies hides TypeMention fan-out copies that share a
	// conversation with their primary message (fanout_copy = true), while
	// keeping sole-copy mention rows visible (ptone/scion#8303).
	ExcludeFanoutCopies bool
	Channel             string    // Filter by channel (e.g. "web", "discord")
	ConversationID      string    // Filter by conversation_id (S4 conversation model)
	Before              time.Time // Upper bound for created_at (exclusive)
	After               time.Time // Lower bound for created_at (exclusive)
}

// LatestMessageOptions narrows the per-conversation latest-message lookup
// (LatestMessagesByConversationIDs). Each field has the meaning of the
// MessageFilter field of the same name; empty fields do not filter.
type LatestMessageOptions struct {
	Channel      string   // Only messages on this channel
	ExcludeTypes []string // Ignore messages of these types
}

// ConversationFeedFilter selects which messages in a conversation a feed query returns.
type ConversationFeedFilter string

const (
	// ConversationFeedFilterOthers returns messages not sent by the caller.
	ConversationFeedFilterOthers ConversationFeedFilter = "others"
	// ConversationFeedFilterAll returns all messages, including the caller's own sends.
	ConversationFeedFilterAll ConversationFeedFilter = "all"
	// ConversationFeedFilterAddressed returns messages not sent by the caller
	// where the caller is a recipient or addressee.
	ConversationFeedFilterAddressed ConversationFeedFilter = "addressed"
)

// ConversationFeedQuery describes a feed read over a single conversation
// ordered by ascending conversation_seq (ptone/scion#8136).
type ConversationFeedQuery struct {
	ConversationID string
	AfterSeq       int64
	Limit          int
	Filter         ConversationFeedFilter
	PrincipalKind  string // "user" or "agent"
	PrincipalID    string // principal UUID
}

// ConversationFeedPage is the result of ListConversationFeed.
type ConversationFeedPage struct {
	Messages  []Message
	ScannedTo int64 // highest seq scanned (last returned seq when HasMore, else head)
	HasMore   bool  // more matching rows exist at or below head
	Truncated bool  // rows between AfterSeq and first surviving seq > AfterSeq were deleted
}

// =============================================================================
// Conversations (Multi-Party Messaging)
// =============================================================================

// Conversation represents a conversation container for a thread of messages.
// It may be a direct (1:1) or group conversation, and may originate from a
// native or external surface (Discord, Slack, etc.).
type Conversation struct {
	ID             string     `json:"id"`
	ProjectID      *string    `json:"projectId,omitempty"` // nil for direct conversations
	Kind           string     `json:"kind"`                // direct | group
	Surface        string     `json:"surface"`             // native | discord | slack | telegram | gchat | teams
	ExternalRef    string     `json:"externalRef,omitempty"`
	ParentRef      string     `json:"parentRef,omitempty"`
	DisplayName    string     `json:"displayName,omitempty"`
	DefaultAgentID *string    `json:"defaultAgentId,omitempty"` // MUST be a valid UUID; slugs rejected
	DriftState     string     `json:"driftState"`               // active | orphaned | unresolvable
	LastActivityAt time.Time  `json:"lastActivityAt"`
	CreatedAt      time.Time  `json:"createdAt"`
	ArchivedAt     *time.Time `json:"archivedAt,omitempty"`
	DeletedAt      *time.Time `json:"deletedAt,omitempty"`
}

// ConversationParticipant links a principal (user or agent) to a conversation.
type ConversationParticipant struct {
	ID             string     `json:"id"`
	ConversationID string     `json:"conversationId"`
	PrincipalKind  string     `json:"principalKind"` // user | agent
	PrincipalID    string     `json:"principalId"`
	Role           string     `json:"role"` // member | observer
	JoinedAt       time.Time  `json:"joinedAt"`
	LeftAt         *time.Time `json:"leftAt,omitempty"`
}

// MessageAddressee records one principal that a message is addressed to,
// how the addressing was resolved, and the current delivery state.
type MessageAddressee struct {
	ID            string  `json:"id"`
	MessageID     string  `json:"messageId"`
	PrincipalKind string  `json:"principalKind"` // user | agent
	PrincipalID   string  `json:"principalId"`
	Via           string  `json:"via"`           // explicit | body-mention | default-agent | direct
	DeliveryState string  `json:"deliveryState"` // pending | delivered | failed
	FailureReason *string `json:"failureReason,omitempty"`
}

// ArchivedFilter controls whether archived conversations are excluded,
// included, or exclusively returned by list queries.
type ArchivedFilter string

const (
	// ArchivedExclude omits archived conversations (the default when empty).
	ArchivedExclude ArchivedFilter = "exclude"
	// ArchivedInclude returns both active and archived conversations.
	ArchivedInclude ArchivedFilter = "include"
	// ArchivedOnly returns only archived conversations.
	ArchivedOnly ArchivedFilter = "only"
)

// ArchivePredicate carries optional row-level conditions evaluated inside
// SetConversationArchived's predicated UPDATE.
type ArchivePredicate struct {
	// InactiveBefore, when non-nil, requires last_activity_at < *InactiveBefore
	// so bulk archive does not archive a conversation that became active
	// concurrently.
	InactiveBefore *time.Time
}

// ConversationFilter defines query parameters for listing conversations.
type ConversationFilter struct {
	ProjectID  string
	Kind       string
	Surface    string
	DriftState string
	Archived   ArchivedFilter // "" or "exclude" (default) | "include" | "only"
}

// =============================================================================
// Initiator attribution (async work; tracker E.2b, ptone/scion#2127)
// =============================================================================

// InitiatorAttribution records the initiating principal/credential of an
// asynchronously authored or executed row. It is embedded identically in
// both ScheduledEvent and Schedule, via one ent mixin
// (pkg/ent/schema/mixin_initiator_attribution.go), so a recurring fire is a
// single struct assignment (event.InitiatorAttribution =
// schedule.InitiatorAttribution) and B.3 reads the same shape from either
// row (rulings "E.2b field names", "B.3 adoption" — names are committed and
// adopted verbatim; do not rename).
//
// A row written before E.2b (AttributionVersion NULL/0) reads with every
// field its zero value. Callers MUST treat that as legacy_unknown — never as
// an interactive credential (plan correction (c); use the scheduledInitiator
// read helper in pkg/hub rather than reading these fields directly).
//
// Attribution is not authority (cutover rule): E.2b records and exposes the
// initiator; it does not change who is authorized at fire time. B.3 owns the
// fire-time authority decision and its own ceiling column(s) on the same
// rows, updated in the same transaction as an attribution replacement.
type InitiatorAttribution struct {
	InitiatorPrincipalKind      string `json:"initiatorPrincipalKind,omitempty"`
	InitiatorPrincipalID        string `json:"initiatorPrincipalId,omitempty"`
	InitiatorCredentialKind     string `json:"initiatorCredentialKind,omitempty"` // session|uat|agent|dev_local|legacy_unknown
	InitiatorCredentialID       string `json:"initiatorCredentialId,omitempty"`
	InitiatorCredentialSnapshot string `json:"initiatorCredentialSnapshot,omitempty"` // bounded JSON: name, boundary, purpose, labels
	AttributionVersion          int    `json:"attributionVersion,omitempty"`          // 0/absent = legacy_unknown; 1 = written by E.2b
	// AuthorizationRevision is bumped atomically with each attribution
	// replacement (ruling Q2): a fully reauthorized mutation that changes
	// future dispatch replaces the attribution and this revision together.
	// Schedules own the counter; events copy the schedule's current value at
	// materialization and keep it unchanged afterward (already-materialized
	// events keep their revision snapshot). B.3's delegation edge reads it
	// back as a typed SourceAuthorizationRevision.
	AuthorizationRevision int `json:"authorizationRevision,omitempty"`
}

// InitiatorCredentialKind* are the values InitiatorAttribution.InitiatorCredentialKind
// may hold. This is a deliberately smaller, committed domain than
// hub.CredentialKind: async attribution only ever records one of these five
// values (rulings "E.2b field names"; dev_local added by ptone/scion#2342).
//
// InitiatorCredentialKindDevLocal is a narrow, server-attested exception:
// hub.captureInitiatorAttribution emits it only for the concrete trusted
// local-dev identity (hub.DevUser, produced solely by hub.NewDevUser /
// DevAuthMiddleware) and only when that identity's ID matches the
// well-known hub.DevUserID. It is never derived from an identity's
// self-reported Type(), from request input, or from any other identity
// implementation that merely looks like the dev user. Every other
// unrecognized or absent credential still maps to legacy_unknown. Like
// every other value in this domain, dev_local is attribution, not
// authority: it grants nothing by itself, and B.3 owns the fire-time
// authority decision built on top of it.
const (
	InitiatorCredentialKindSession       = "session"
	InitiatorCredentialKindUAT           = "uat"
	InitiatorCredentialKindAgent         = "agent"
	InitiatorCredentialKindDevLocal      = "dev_local"
	InitiatorCredentialKindLegacyUnknown = "legacy_unknown"
)

// ScheduleFieldMask marks which of Schedule's mutable metadata fields
// UpdateSchedule should write from the struct passed to it. A field left
// false is not referenced at all by the write — no Set, no Clear — so a
// struct built from a possibly-stale read can never revert a column the
// caller did not intend to change in this call.
type ScheduleFieldMask struct {
	Name      bool
	CronExpr  bool
	TimeZone  bool
	EventType bool
	Payload   bool
	Status    bool
	NextRunAt bool
}

// =============================================================================
// Scheduled Events (One-Shot Timers)
// =============================================================================

// ScheduledEvent represents a one-shot timer persisted in the database.
type ScheduledEvent struct {
	ID              string     `json:"id"`
	ProjectID       string     `json:"projectId"`
	Name            string     `json:"name,omitempty"`
	EventType       string     `json:"eventType"` // "message", "status_update"
	FireAt          time.Time  `json:"fireAt"`    // When to fire (UTC)
	Payload         string     `json:"payload"`   // JSON blob (handler-specific)
	Status          string     `json:"status"`    // pending, firing, waiting, fired, cancelled, expired, failed, skipped
	CreatedAt       time.Time  `json:"createdAt"`
	CreatedBy       string     `json:"createdBy"`
	FiredAt         *time.Time `json:"firedAt,omitempty"`
	Error           string     `json:"error,omitempty"`
	ScheduleID      string     `json:"scheduleId,omitempty"` // FK to schedules.id for recurring schedule fires
	Manual          bool       `json:"manual,omitempty"`     // True when triggered via "Run now" on a recurring schedule
	RetryCount      int        `json:"retryCount,omitempty"`
	NextRetryAt     *time.Time `json:"nextRetryAt,omitempty"`
	RetryDeadlineAt *time.Time `json:"retryDeadlineAt,omitempty"`
	FailureReason   string     `json:"failureReason,omitempty"`
	WaitingBrokerID string     `json:"-"`

	// InitiatorAttribution is set at authoring time (one-shot create) or
	// copied from the parent schedule at each recurrence (E.2b). See the
	// type doc above. json:"-": nothing in the brief or plan asks for wire
	// exposure, and a token's descriptive metadata (name, purpose, labels,
	// boundary) is otherwise shown only to its owner. Callers that need it
	// read the row from the store; B.3 and E.2b's own tests read the
	// embedded struct field directly.
	InitiatorAttribution `json:"-"`

	// AuthorityCeiling is the frozen effect ceiling of the authorization
	// revision this event runs under, copied from the schedule at
	// materialization (or recorded at authoring for a one-shot event). The
	// zero value is unrecorded.
	AuthorityCeiling EffectCeiling `json:"-"`
}

// ScheduledEventStatus constants
const (
	ScheduledEventPending   = "pending"
	ScheduledEventFiring    = "firing"  // Claimed/created for a wake fire whose outcome is not yet recorded
	ScheduledEventWaiting   = "waiting" // Deferred awaiting broker capacity (max_agents_per_broker)
	ScheduledEventFired     = "fired"
	ScheduledEventCancelled = "cancelled"
	ScheduledEventExpired   = "expired" // Loaded on startup past its fire time, or superseded
	ScheduledEventFailed    = "failed"
	// ScheduledEventSkipped: the fire ran nothing because a precondition
	// did not hold (target not running, no executor, experiment off,
	// capacity, missed window). It is not an error (ptone/scion#7883, D4).
	ScheduledEventSkipped = "skipped"
)

// ScheduledEventFailureReason constants classify structured failure/expiry reasons.
const (
	ScheduledEventFailureReasonBrokerCapacity = "broker_capacity"
	ScheduledEventFailureReasonSuperseded     = "superseded"
)

// ScheduledExecRun is the durable record of one admitted run of a scheduled
// exec event (ptone/scion#7883): one row per event, written before
// exec-start is sent. It never holds argv or command output. Every field but
// the outcome group (FinishedAt, Outcome, ExitCode, DurationMS, OutputBytes)
// is fixed at insert.
type ScheduledExecRun struct {
	EventID              string // non-empty for schedule-owned runs; empty for trigger-owned runs
	FireID               string // non-empty for trigger-owned runs; empty for schedule-owned runs
	ExpectedFireAttempts *int   `json:"-"` // optional attempt fence for trigger-owned firing->fired CAS (ptone/scion#10607)
	ScheduleID           string // empty for a one-shot event or a trigger-owned run
	OverlapKey           string // overlap scope ("schedule:<id>" or "trigger:<id>:<action_index>")
	ProjectID            string
	TargetAgentID        string

	InitiatorPrincipalKind  string
	InitiatorPrincipalID    string
	InitiatorCredentialKind string
	InitiatorCredentialID   string
	AuthorizationRevision   int

	ExecutorKind string
	ExecutorID   string

	CommandSHA256  string
	Argc           int
	TimeoutSeconds int

	StartedAt time.Time
	// NotAfter is the start-admission deadline sent with exec-start,
	// frozen at admission (zero: StartedAt).
	NotAfter   time.Time
	LeaseUntil time.Time
	FinishedAt *time.Time

	Outcome      string // ScheduledExecOutcome*
	ExitCode     *int
	DurationMS   *int64
	OutputBytes  *int64
	CaptureMode  string // "", "json", "tail" (immutable after insert)
	OutputStatus string // "", "captured", "truncated", "too_large", "invalid_json", "empty", "expired", "lost"

	Runtime  string
	LaunchID string

	// LastPolledAt is when the sweeper last claimed the run for a status
	// poll (StartedAt at insert).
	LastPolledAt time.Time
}

// RunID returns the stable exec run identifier sent as exec-start run_id:
// EventID for schedule-owned runs, FireID for trigger-owned runs.
func (r ScheduledExecRun) RunID() string {
	if r.EventID != "" {
		return r.EventID
	}
	return r.FireID
}

// IsTriggerOwned reports whether the run is owned by a trigger fire rather than
// a scheduled event.
func (r ScheduledExecRun) IsTriggerOwned() bool {
	return r.FireID != ""
}

// EffectiveOverlapKey returns the overlap scope key for the run: OverlapKey
// when set, or "schedule:"+ScheduleID for legacy schedule runs.
func (r ScheduledExecRun) EffectiveOverlapKey() string {
	if r.OverlapKey != "" {
		return r.OverlapKey
	}
	if r.ScheduleID != "" {
		return "schedule:" + r.ScheduleID
	}
	return ""
}

// Outcomes of a ScheduledExecRun. Starting and running are unfinished
// (FinishedAt nil); the others are final.
const (
	ScheduledExecOutcomeStarting  = "starting"
	ScheduledExecOutcomeRunning   = "running"
	ScheduledExecOutcomeOK        = "ok"
	ScheduledExecOutcomeNonzero   = "nonzero"
	ScheduledExecOutcomeTimeout   = "timeout"
	ScheduledExecOutcomeSkipped   = "skipped"
	ScheduledExecOutcomeError     = "error"
	ScheduledExecOutcomeAbandoned = "abandoned"
)

// MaxExecRunOutputBytes bounds the captured output persisted in exec_run_outputs.
const MaxExecRunOutputBytes = 64 * 1024

// ExecRunOutputOwnerScheduledExec is the owner_kind of scheduled exec runs in
// exec_run_outputs.
const ExecRunOutputOwnerScheduledExec = "scheduled_exec"

// ScheduledExecRunFinish is the final outcome FinishScheduledExecRun records
// on a run, and the status it records on the run's owner (scheduled_events or
// trigger_fires).
type ScheduledExecRunFinish struct {
	EventID      string
	FireID       string
	FinishedAt   time.Time
	Outcome      string // a final ScheduledExecOutcome*
	ExitCode     *int
	DurationMS   *int64
	OutputBytes  *int64
	OutputStatus string
	// Output, when non-empty, is inserted into exec_run_outputs inside the
	// same transaction only if the FinishScheduledExecRun CAS wins. Must not
	// exceed MaxExecRunOutputBytes.
	Output []byte
	// EventStatus, when not empty, is written to the run's scheduled event
	// (with EventError) in the same transaction, only while the event is still
	// fired or expired: a run's outcome never overwrites a recorded event
	// outcome.
	EventStatus string
	EventError  string
	// FireStatus, when not empty, is written to the run's trigger_fires row
	// (with FireError) in the same transaction, only while the fire is still
	// firing or fired, along with trigger counters and subject-claim release.
	FireStatus string
	FireError  string
	// ReleasedClaims, when non-nil, receives the number of active trigger
	// subject claims released by FinishScheduledExecRun when the CAS wins.
	ReleasedClaims *int
}

// ScheduledEventSort constants for ordering ListScheduledEvents results.
const (
	ScheduledEventSortCreatedDesc   = "created_desc"   // default: created DESC, id DESC
	ScheduledEventSortFireAtAsc     = "fire_at_asc"    // pending: fire_at ASC, id ASC
	ScheduledEventSortCompletedDesc = "completed_desc" // past: COALESCE(fired_at, created) DESC, id DESC
)

// ScheduledEventFilter for listing events.
type ScheduledEventFilter struct {
	ProjectID  string
	EventType  string
	Status     string
	Statuses   []string // When non-empty, matches status IN Statuses
	Sort       string   // "", "created_desc", "fire_at_asc", "completed_desc"
	ScheduleID string   // Filter events generated by a specific recurring schedule
	// InitiatorAgentID, when set, keeps only rows whose current initiator
	// principal is this agent with a recorded attribution (version 1 or
	// later, credential kind neither empty nor legacy_unknown). It matches
	// the hub's agent row decision, so an agent's list pages fill with the
	// rows it holds.
	InitiatorAgentID string
}

// =============================================================================
// Recurring Schedules (Cron-Based)
// =============================================================================

// Schedule represents a user-defined recurring schedule backed by a cron expression.
type Schedule struct {
	ID                        string     `json:"id"`
	ProjectID                 string     `json:"projectId"`
	Name                      string     `json:"name"`
	CronExpr                  string     `json:"cronExpr"`               // Standard 5-field cron expression, evaluated in TimeZone
	TimeZone                  string     `json:"timeZone,omitempty"`     // IANA time zone for CronExpr; empty means UTC
	EventType                 string     `json:"eventType"`              // "message", "dispatch_agent", "exec"
	Payload                   string     `json:"payload"`                // JSON: handler-specific configuration
	Status                    string     `json:"status"`                 // active, paused, deleted
	StatusReason              string     `json:"statusReason,omitempty"` // system pause reason (ScheduleStatusReason*); empty otherwise
	NextRunAt                 *time.Time `json:"nextRunAt,omitempty"`
	LastRunAt                 *time.Time `json:"lastRunAt,omitempty"`
	LastRunStatus             string     `json:"lastRunStatus,omitempty"` // success, error, skipped
	LastRunError              string     `json:"lastRunError,omitempty"`
	RunCount                  int        `json:"runCount"`
	ErrorCount                int        `json:"errorCount"`
	LastWakeFailureNotifiedAt *time.Time `json:"-"`
	CreatedAt                 time.Time  `json:"createdAt"`
	CreatedBy                 string     `json:"createdBy,omitempty"`
	UpdatedAt                 time.Time  `json:"updatedAt"`

	// InitiatorAttribution is set at authoring time and replaced atomically
	// (together with AuthorizationRevision) whenever a fully reauthorized
	// mutation changes future dispatch (E.2b, ruling Q2). CreatedBy is never
	// overwritten by a re-attribution. See the type doc above. json:"-": see
	// ScheduledEvent's field doc above for why.
	InitiatorAttribution `json:"-"`

	// AuthorityCeiling is the frozen effect ceiling of the current
	// authorization revision. It is written together with
	// InitiatorAttribution and AuthorizationRevision, and never on its own.
	// The zero value is unrecorded.
	AuthorityCeiling EffectCeiling `json:"-"`

	// Fixture is the creation-time test-identity provenance stamp. It is
	// written only at create, from the hub's server-side resolution
	// (pkg/hub/fixture_provenance.go), and no update path can change it.
	// json:"-": no request decodes it and no response carries it.
	Fixture FixtureProvenance `json:"-"`
}

// ScheduleStatus constants
const (
	ScheduleStatusActive  = "active"
	ScheduleStatusPaused  = "paused"
	ScheduleStatusDeleted = "deleted"
)

// ScheduleStatusReason* are the values Schedule.StatusReason may hold. Only
// a pause made by the system sets a reason; every status write made by a
// user (pause, resume, edit) clears it, so an empty reason on a paused
// schedule means a user paused it.
const (
	// ScheduleStatusReasonNone: active, or paused by a user.
	ScheduleStatusReasonNone = ""
	// ScheduleStatusReasonCreatorDeleted: paused because the agent the
	// schedule's authority resolves to was deleted. Resuming re-records the
	// authority to the resumer and clears the reason.
	ScheduleStatusReasonCreatorDeleted = "creator_deleted"
	// ScheduleStatusReasonCronZoneUnsupported: paused because the cron
	// expression carries a zone prefix (CRON_TZ= or TZ=), which is not
	// supported. The expression must be edited to UTC before resuming.
	ScheduleStatusReasonCronZoneUnsupported = "cron_zone_unsupported"
	// ScheduleStatusReasonTargetDeleted: paused because the target agent of an
	// exec or message schedule was deleted. Editing the schedule to name a live
	// target and resuming re-records the authority and clears the reason.
	ScheduleStatusReasonTargetDeleted = "target_deleted"
)

// ScheduleRunStatus constants
const (
	ScheduleRunSuccess = "success"
	ScheduleRunError   = "error"
	ScheduleRunSkipped = "skipped"
)

// ScheduleFilter for listing schedules.
type ScheduleFilter struct {
	ProjectID string
	Status    string
	EventType string
	Name      string
	// LastRunStatus, when set, keeps only schedules whose most recent run
	// ended with this status (ScheduleRunSuccess, ScheduleRunError, or ScheduleRunSkipped).
	LastRunStatus string
	// CreatedBy, when set, keeps only schedules whose CreatedBy matches this ID.
	CreatedBy string
	// InitiatorAgentID, when set, keeps only rows whose current initiator
	// principal is this agent with a recorded attribution (version 1 or
	// later, credential kind neither empty nor legacy_unknown). It matches
	// the hub's agent row decision, so an agent's list pages fill with the
	// rows it holds.
	InitiatorAgentID string
	// AuthorityPrincipal, when set, keeps only schedules whose recorded
	// authority (the current initiator principal, with a recorded
	// attribution as for InitiatorAgentID) is this principal. It matches the
	// principal the schedule fires under, never CreatedBy. Kind and ID must
	// both be set; one without the other is ErrInvalidInput.
	AuthorityPrincipal ScheduleAuthorityPrincipal
	// SystemPausedOnly, when true, keeps only paused schedules with a
	// non-empty StatusReason: schedules the hub paused itself. A schedule a
	// user paused (empty reason) is left out.
	SystemPausedOnly bool
}

// ScheduleAuthorityPrincipal names the principal a schedule's recorded
// authority resolves to: Kind is a DelegationPrincipal* value and ID the
// principal's ID. The zero value means no principal filter.
type ScheduleAuthorityPrincipal struct {
	Kind string
	ID   string
}

// IsZero reports whether p names no principal.
func (p ScheduleAuthorityPrincipal) IsZero() bool {
	return p.Kind == "" && p.ID == ""
}

// ToAPI converts a store.Agent to an api.AgentInfo for external consumption.
func (a *Agent) ToAPI() *api.AgentInfo {
	info := &api.AgentInfo{
		// Identity
		ID:       a.ID,
		Slug:     a.Slug,
		Name:     a.Name,
		Template: a.Template,

		// Project association - use the hosted format (uuid__slug)
		ProjectID: a.ProjectID,

		// Metadata
		Labels:      a.Labels,
		Annotations: a.Annotations,

		// Status
		Phase:           a.Phase,
		Activity:        a.Activity,
		ContainerStatus: a.ContainerStatus,
		RuntimeState:    a.RuntimeState,
		ExitCode:        a.ExitCode,
		ExitReason:      a.ExitReason,

		// Runtime configuration
		Image:           a.Image,
		Detached:        a.Detached,
		Runtime:         a.Runtime,
		RuntimeBrokerID: a.RuntimeBrokerID,
		WebPTYEnabled:   a.WebPTYEnabled,
		TaskSummary:     a.TaskSummary,

		// Timestamps
		Created:   a.Created,
		Updated:   a.Updated,
		LastSeen:  a.LastSeen,
		DeletedAt: a.DeletedAt,

		// Ownership
		CreatedBy: a.CreatedBy,
		OwnerID:   a.OwnerID,
		Ancestry:  a.Ancestry,

		// Optimistic locking
		StateVersion: a.StateVersion,
	}

	// Populate applied config fields if available
	if a.AppliedConfig != nil {
		if info.Image == "" {
			info.Image = a.AppliedConfig.Image
		}
		if info.HarnessConfig == "" && a.AppliedConfig.HarnessConfig != "" {
			info.HarnessConfig = a.AppliedConfig.HarnessConfig
		}
		if info.HarnessAuth == "" && a.AppliedConfig.HarnessAuth != "" {
			info.HarnessAuth = a.AppliedConfig.HarnessAuth
		}
	}

	// Populate detail when any detail fields are present
	if a.ToolName != "" || a.Message != "" || a.TaskSummary != "" {
		info.Detail = &api.AgentDetail{
			ToolName:    a.ToolName,
			Message:     a.Message,
			TaskSummary: a.TaskSummary,
		}
	}

	return info
}

// ToAPI converts a store.Project to an api.ProjectInfo for external consumption.
func (g *Project) ToAPI() *api.ProjectInfo {
	return &api.ProjectInfo{
		ID:   g.ID,
		Name: g.Name,
		Slug: g.Slug,

		// Timestamps
		Created: g.Created,
		Updated: g.Updated,

		// Ownership
		CreatedBy: g.CreatedBy,
		OwnerID:   g.OwnerID,

		// Metadata
		Labels:      g.Labels,
		Annotations: g.Annotations,

		// Statistics
		AgentCount: g.AgentCount,
	}
}

// =============================================================================
// GitHub App Integration
// =============================================================================

// GitHubTriggerRoute designates a primary project for GitHub App trigger
// webhook fan-out on one repository within an installation (§8.4).
type GitHubTriggerRoute struct {
	PrimaryProjectID string    `json:"primary_project_id"`
	SetBy            string    `json:"set_by,omitempty"`
	SetAt            time.Time `json:"set_at"`
}

// GitHubInstallation represents a GitHub App installation registered on the Hub.
type GitHubInstallation struct {
	InstallationID int64                         `json:"installation_id"`
	AccountLogin   string                        `json:"account_login"`
	AccountType    string                        `json:"account_type"` // "Organization" or "User"
	AppID          int64                         `json:"app_id"`
	Repositories   []string                      `json:"repositories,omitempty"`
	TriggerRouting map[string]GitHubTriggerRoute `json:"-"`
	Status         string                        `json:"status"` // "active", "suspended", "deleted"
	CreatedAt      time.Time                     `json:"created_at"`
	UpdatedAt      time.Time                     `json:"updated_at"`
}

// GitHub installation status constants.
const (
	GitHubInstallationStatusActive    = "active"
	GitHubInstallationStatusSuspended = "suspended"
	GitHubInstallationStatusDeleted   = "deleted"
)

// GitHubAppProjectStatus represents the health of the GitHub App integration for a project.
type GitHubAppProjectStatus struct {
	State         string     `json:"state"`
	ErrorCode     string     `json:"error_code,omitempty"`
	ErrorMessage  string     `json:"error_message,omitempty"`
	LastTokenMint *time.Time `json:"last_token_mint,omitempty"`
	LastError     *time.Time `json:"last_error,omitempty"`
	LastChecked   time.Time  `json:"last_checked"`
}

// GitHub App state constants.
const (
	GitHubAppStateOK        = "ok"
	GitHubAppStateDegraded  = "degraded"
	GitHubAppStateError     = "error"
	GitHubAppStateUnchecked = "unchecked"
)

// GitHubTokenPermissions specifies the permissions to request when minting
// installation tokens for a project.
type GitHubTokenPermissions struct {
	Contents     string `json:"contents,omitempty"`
	PullRequests string `json:"pull_requests,omitempty"`
	Issues       string `json:"issues,omitempty"`
	Metadata     string `json:"metadata,omitempty"`
	Checks       string `json:"checks,omitempty"`
	Actions      string `json:"actions,omitempty"`
	// Workflows is "write" or empty: GitHub has no "read" level for it.
	Workflows string `json:"workflows,omitempty"`
}

// GitIdentityConfig configures how agent commits are attributed.
type GitIdentityConfig = api.GitIdentityConfig

// =============================================================================
// Maintenance Operations (Admin Maintenance Panel)
// =============================================================================

// MaintenanceOperation represents a registered maintenance operation or migration.
type MaintenanceOperation struct {
	ID                string     `json:"id"`
	Key               string     `json:"key"`
	Title             string     `json:"title"`
	Description       string     `json:"description"`
	Category          string     `json:"category"` // "migration" or "operation"
	Status            string     `json:"status"`   // pending, running, completed, failed
	CreatedAt         time.Time  `json:"createdAt"`
	StartedAt         *time.Time `json:"startedAt,omitempty"`
	CompletedAt       *time.Time `json:"completedAt,omitempty"`
	StartedBy         string     `json:"startedBy,omitempty"`
	ClaimedByInstance string     `json:"claimedByInstance,omitempty"`
	Result            string     `json:"result,omitempty"`
	Metadata          string     `json:"metadata,omitempty"`
}

// MaintenanceOperationRun represents a single execution of a repeatable operation.
type MaintenanceOperationRun struct {
	ID                string     `json:"id"`
	OperationKey      string     `json:"operationKey"`
	Status            string     `json:"status"` // running, completed, failed
	StartedAt         time.Time  `json:"startedAt"`
	CompletedAt       *time.Time `json:"completedAt,omitempty"`
	StartedBy         string     `json:"startedBy,omitempty"`
	ClaimedByInstance string     `json:"claimedByInstance,omitempty"`
	Result            string     `json:"result,omitempty"`
	Log               string     `json:"log,omitempty"`
}

// MaintenanceAbortResult summarizes a liveness-aware sweep of stalled running
// maintenance operations and runs.
type MaintenanceAbortResult struct {
	Runs              int64
	Migrations        int64
	SkippedRuns       int64
	SkippedMigrations int64
	LiveOwners        []string
}

// Maintenance operation category constants.
const (
	MaintenanceCategoryMigration = "migration"
	MaintenanceCategoryOperation = "operation"
)

// Maintenance operation status constants.
const (
	MaintenanceStatusPending   = "pending"
	MaintenanceStatusRunning   = "running"
	MaintenanceStatusCompleted = "completed"
	MaintenanceStatusFailed    = "failed"
	// MaintenanceStatusRestarting marks an operation run (update-binary)
	// whose binary is installed and whose hub restart has been requested.
	// It is written before the restart; boot reconciliation completes it.
	// AbortRunningMaintenanceOps leaves it alone (it only aborts "running").
	MaintenanceStatusRestarting = "restarting"
)

// =============================================================================
// Project Sync State (Workspace Sync Metadata)
// =============================================================================

// ProjectSyncState tracks sync metadata per project (and optionally per broker).
type ProjectSyncState struct {
	ProjectID     string     `json:"projectId"`
	BrokerID      string     `json:"brokerId,omitempty"`
	LastSyncTime  *time.Time `json:"lastSyncTime,omitempty"`
	LastCommitSHA string     `json:"lastCommitSha,omitempty"`
	FileCount     int        `json:"fileCount"`
	TotalBytes    int64      `json:"totalBytes"`
}

// =============================================================================
// Skills (Skill Bank)
// =============================================================================

// Skill represents a skill record in the Hub database.
type Skill struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Slug          string    `json:"slug"`
	Description   string    `json:"description,omitempty"`
	Tags          []string  `json:"tags,omitempty"`
	Scope         string    `json:"scope"`
	ScopeID       string    `json:"scopeId,omitempty"`
	StorageURI    string    `json:"storageUri,omitempty"`
	StorageBucket string    `json:"storageBucket,omitempty"`
	StoragePath   string    `json:"storagePath,omitempty"`
	Status        string    `json:"status"`
	OwnerID       string    `json:"ownerId,omitempty"`
	CreatedBy     string    `json:"createdBy,omitempty"`
	UpdatedBy     string    `json:"updatedBy,omitempty"`
	ManagedBy     string    `json:"managedBy,omitempty"` // "app" when owned by a bound Scion Application; "" otherwise
	AppSlug       string    `json:"appSlug,omitempty"`   // Original app slug when renamed at install
	Created       time.Time `json:"created"`
	Updated       time.Time `json:"updated"`
}

// SkillVersion represents a published version of a skill.
type SkillVersion struct {
	ID                 string         `json:"id"`
	SkillID            string         `json:"skillId"`
	Version            string         `json:"version"`
	Status             string         `json:"status"`
	ContentHash        string         `json:"contentHash,omitempty"`
	ContentHashV2      string         `json:"contentHashV2,omitempty"` // skill content hash v2 (ptone/scion#5935): derived by the hub for responses while hub.skill_content_hash_v2 is on, never stored
	Files              []TemplateFile `json:"files,omitempty"`
	PublisherID        string         `json:"publisherId,omitempty"`
	DeprecationMessage string         `json:"deprecationMessage,omitempty"`
	ReplacementURI     string         `json:"replacementUri,omitempty"`
	DownloadCount      int64          `json:"downloadCount"`
	Created            time.Time      `json:"created"`
}

// SkillRegistry represents an external skill registry for federation.
type SkillRegistry struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Endpoint     string            `json:"endpoint"`
	Description  string            `json:"description,omitempty"`
	Type         string            `json:"type"`
	TrustLevel   string            `json:"trustLevel"`
	AuthToken    string            `json:"-"`
	ResolvePath  string            `json:"resolvePath,omitempty"`
	PinnedHashes map[string]string `json:"-"`
	Status       string            `json:"status"`
	CreatedBy    string            `json:"createdBy,omitempty"`
	Created      time.Time         `json:"created"`
	Updated      time.Time         `json:"updated"`
}

// SkillRegistryStatus constants
const (
	SkillRegistryStatusActive   = "active"
	SkillRegistryStatusDisabled = "disabled"
)

// SkillRegistryTrustLevel constants
const (
	SkillRegistryTrustTrusted = "trusted"
	SkillRegistryTrustPinned  = "pinned"
)

// =============================================================================
// Hub Settings (Two-Tier Settings Architecture)
// =============================================================================

// HubSetting represents an operational hub setting stored in the database.
// Each row corresponds to a section (e.g. "access", "telemetry") with a JSON
// value containing the section's configuration.
type HubSetting struct {
	ID        string          `json:"id"`
	Section   string          `json:"section"`
	Value     json.RawMessage `json:"value"`
	Revision  int64           `json:"revision"`
	UpdatedBy string          `json:"updatedBy,omitempty"`
	Origin    string          `json:"origin,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`

	// SettingsRevision is the operational-settings revision (see
	// HubSettingsRevisionSection) after the write that returned this row:
	// set by UpsertHubSetting for an operational section on a store that
	// keeps the revision, 0 otherwise.
	SettingsRevision int64 `json:"-"`
}

// =============================================================================
// Broker Settings (ptone/scion#2061 P2, ptone/scion#2177)
// =============================================================================

// BrokerSettings is the typed document stored per runtime broker. It is a
// general per-broker settings mechanism (design.md §5.1): each field is one
// key in the pkg/hub/brokersettings registry. maxAgents is the first key: a
// per-broker override of the max_agents_per_broker quota. nil means
// "inherit" (fall through to the entitlement engine / hub-wide default); 0
// means unlimited; a positive value is the cap, and may be lower than the
// hub-wide default or any system-scoped entitlement binding.
type BrokerSettings struct {
	MaxAgents                        *int64            `json:"maxAgents,omitempty"`
	KubernetesServiceAccountMappings map[string]string `json:"kubernetesServiceAccountMappings,omitempty"`
	// DesktopDrain is the operator-set drain of the broker's desktop
	// workload (ptone/scion#12807): while true, no new desktop is placed on
	// the broker (explicit placement included) and existing desktops are
	// untouched. It lives in the settings document, which heartbeats never
	// write, so a heartbeat cannot clear it.
	DesktopDrain bool `json:"desktopDrain,omitempty"`
	// DesktopBudget is the broker's shared CPU/memory budget for desktops
	// and agents (ptone/scion#12807). nil means the broker has no shared
	// budget: desktops use the broker-local slot count and agents the
	// count-only quota (legacy behavior).
	DesktopBudget *BrokerDesktopBudget `json:"desktopBudget,omitempty"`
}

// BrokerDesktopBudget is the settings-document form of a broker's shared
// budget (pkg/desktop/budget.BrokerBudget): CPU in millicores, memory in
// MiB. Zero desktop defaults mean the product default (1000m / 2048 MiB);
// zero class CPU/memory ceilings mean the whole usable budget; MaxAgents 0
// leaves the agent count to max_agents_per_broker. The agent defaults and
// MaxDesktops are required. Validation is budget.BrokerBudget.Validate via
// pkg/hub/brokersettings.
type BrokerDesktopBudget struct {
	AllocatableCPUMillis    int64 `json:"allocatableCpuMillis"`
	AllocatableMemoryMiB    int64 `json:"allocatableMemoryMib"`
	HeadroomCPUMillis       int64 `json:"headroomCpuMillis,omitempty"`
	HeadroomMemoryMiB       int64 `json:"headroomMemoryMib,omitempty"`
	DesktopDefaultCPUMillis int64 `json:"desktopDefaultCpuMillis,omitempty"`
	DesktopDefaultMemoryMiB int64 `json:"desktopDefaultMemoryMib,omitempty"`
	AgentDefaultCPUMillis   int64 `json:"agentDefaultCpuMillis"`
	AgentDefaultMemoryMiB   int64 `json:"agentDefaultMemoryMib"`
	MaxDesktops             int64 `json:"maxDesktops"`
	MaxDesktopCPUMillis     int64 `json:"maxDesktopCpuMillis,omitempty"`
	MaxDesktopMemoryMiB     int64 `json:"maxDesktopMemoryMib,omitempty"`
	MaxAgents               int64 `json:"maxAgents,omitempty"`
	MaxAgentCPUMillis       int64 `json:"maxAgentCpuMillis,omitempty"`
	MaxAgentMemoryMiB       int64 `json:"maxAgentMemoryMib,omitempty"`
}

// BrokerSettingsRecord is a BrokerSettings document plus the metadata needed
// for optimistic concurrency and attribution.
type BrokerSettingsRecord struct {
	BrokerID  string         `json:"brokerId"`
	Settings  BrokerSettings `json:"settings"`
	Revision  int64          `json:"revision"`
	UpdatedBy string         `json:"updatedBy,omitempty"`
	Updated   time.Time      `json:"updated"`
}

// SkillRegistryType constants
const (
	SkillRegistryTypeHub = "hub"
	SkillRegistryTypeGCP = "gcp"
)

// SkillScope constants
const (
	SkillScopeGlobal  = "global"
	SkillScopeProject = "project"
	SkillScopeUser    = "user"
)

// SkillVersionStatus constants
const (
	SkillVersionStatusDraft      = "draft"
	SkillVersionStatusPublished  = "published"
	SkillVersionStatusDeprecated = "deprecated"
	SkillVersionStatusArchived   = "archived"
)

// =============================================================================
// Skill Injections (Injected-Skills List)
// =============================================================================

// SkillInjection is one entry in a project's or user's injected-skills list.
type SkillInjection struct {
	ID           string    `json:"id"`
	Scope        string    `json:"scope"`
	ScopeID      string    `json:"scopeId"`
	SkillURI     string    `json:"skillUri"`
	SkillAs      string    `json:"skillAs,omitempty"`
	Optional     bool      `json:"optional"`
	AllowProgeny bool      `json:"allowProgeny,omitempty"` // Progeny access opt-in (user scope only)
	SortOrder    int       `json:"sortOrder"`
	CreatedAt    time.Time `json:"createdAt"`
	CreatedBy    string    `json:"createdBy,omitempty"`
	ManagedBy    string    `json:"managedBy,omitempty"` // "app" when owned by a bound Scion Application; "" otherwise
	AppSlug      string    `json:"appSlug,omitempty"`   // Original app slug when renamed at install
}

// ToSkillReference converts to the api.SkillReference wire type used by the provisioner.
func (si SkillInjection) ToSkillReference() api.SkillReference {
	return api.SkillReference{URI: si.SkillURI, As: si.SkillAs, Optional: si.Optional}
}

// SkillInjectionScope constants for skill injection scope values.
const (
	SkillInjectionScopeProject = "project"
	SkillInjectionScopeUser    = "user"
)

// =============================================================================
// Agent Session Metrics (Hub Metrics Reporting)
// =============================================================================

// AgentSessionMetrics represents a pre-aggregated session-level telemetry
// record reported by sciontool on session-end. Token accounting is owned by
// the Track 1 usage ledger and rollups; this record retains session metadata
// (turns, model, tool calls, languages, and duration).
type AgentSessionMetrics struct {
	ID          string         `json:"id"`
	AgentID     string         `json:"agentId"`
	ProjectID   string         `json:"projectId"`
	SessionID   string         `json:"sessionId"`
	StartedAt   time.Time      `json:"startedAt"`
	EndedAt     *time.Time     `json:"endedAt,omitempty"`
	Status      string         `json:"status,omitempty"`
	TurnCount   int            `json:"turnCount,omitempty"`
	Model       string         `json:"model,omitempty"`
	ToolCalls   map[string]any `json:"toolCalls,omitempty"`
	Languages   []string       `json:"languages,omitempty"`
	CreatedAt   time.Time      `json:"createdAt"`
	ConvertedAt *time.Time     `json:"convertedAt,omitempty"`
}

// AgentSessionMetricsAggregates holds SQL-level aggregation results for
// session metrics (COUNT, SUM). Fields that require per-row inspection (tool
// calls, model distribution) are not included — those are derived from list
// queries.
type AgentSessionMetricsAggregates struct {
	Count        int   `json:"count"`
	SumTurnCount int64 `json:"sumTurnCount"`
}

// =============================================================================
// Role Definitions and Bindings (Permissions Foundation Phase 1E)
// =============================================================================

// RoleDefinition represents a named collection of permissions.
type RoleDefinition struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"` // e.g. "super-admin", "hub-member", "project-owner"
	Description string    `json:"description"`
	ScopeType   string    `json:"scopeType"`   // "system", "project"
	Permissions []string  `json:"permissions"` // permission IDs from registry
	System      bool      `json:"system"`      // true = seeded, not user-modifiable
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	// ConfersMembership reports whether a binding of this role makes its
	// principal a project member. Every role confers membership except
	// the seeded project-visitor role. CreateRoleDefinition stores nil
	// as true. Read it through ConfersProjectMembership.
	ConfersMembership *bool `json:"confersMembership,omitempty"`
	// IssuanceID is the issuance ID of the admin-kind test identity whose
	// request created the row (admin tier A3 grant shaping). The store sets
	// it only from the context's GrantShaping; a value supplied by the
	// caller is ignored.
	IssuanceID *string `json:"issuanceId,omitempty"`
}

// ConfersProjectMembership reports whether a binding of rd makes its
// principal a project member. An unset ConfersMembership means true; a nil
// rd (an unresolved role definition) confers nothing.
func (rd *RoleDefinition) ConfersProjectMembership() bool {
	if rd == nil {
		return false
	}
	return rd.ConfersMembership == nil || *rd.ConfersMembership
}

// RoleBinding connects a principal to a role definition, optionally scoped.
type RoleBinding struct {
	ID               string     `json:"id"`
	RoleDefinitionID string     `json:"roleDefinitionId"`
	PrincipalType    string     `json:"principalType"` // "user", "agent", "group"
	PrincipalID      string     `json:"principalId"`
	ScopeType        string     `json:"scopeType"` // "system", "project"
	ScopeID          string     `json:"scopeId"`   // "" for system, project ID for project
	NotBefore        *time.Time `json:"notBefore"` // Binding is inactive before this time (kernel evaluates)
	ExpiresAt        *time.Time `json:"expiresAt"` // Binding is inactive after this time (kernel evaluates)
	CreatedBy        string     `json:"createdBy"`
	CreatedAt        time.Time  `json:"createdAt"`
	// SourceRuleID is set only on a project-visitor binding created by a
	// project visitor rule (ProjectVisitorRule.ID); removing the rule
	// deletes the binding. Only CreateVisitorRoleBinding sets it.
	SourceRuleID *string `json:"sourceRuleId,omitempty"`
	// IssuanceID is the issuance ID of the admin-kind test identity whose
	// request created the row (admin tier A3 grant shaping). The store sets
	// it only from the context's GrantShaping; a value supplied by the
	// caller is ignored.
	IssuanceID *string `json:"issuanceId,omitempty"`
	// EffectiveSince, when non-zero, carries forward the continuous effective
	// start instant from an active, membership-conferring RoleBinding being
	// atomically replaced in the same transaction (for example member -> admin
	// or ownership transfer). It is never JSON-serialized and is honored by
	// CreateRoleBinding only inside an atomic transaction when strictly earlier
	// than the current monotonic timestamp.
	EffectiveSince time.Time `json:"-"`
}

// EffectiveStart returns the UTC instant when rb became effective for
// membership continuity tracking: max(CreatedAt, NotBefore).
func (rb *RoleBinding) EffectiveStart() time.Time {
	if rb == nil {
		return time.Time{}
	}
	start := rb.CreatedAt.UTC()
	if rb.NotBefore != nil && rb.NotBefore.UTC().After(start) {
		start = rb.NotBefore.UTC()
	}
	return start
}

// ProjectMembership is a convenience view of role bindings scoped to a project.
// It is NOT a separate table -- project membership IS role bindings with scope_type="project".
// This type is used only for query results and API compatibility.
type ProjectMembership struct {
	ProjectID     string `json:"projectId"`
	UserID        string `json:"userId"`
	Role          string `json:"role"` // "project-owner", "project-admin", "project-member"
	RoleBindingID string `json:"roleBindingId"`
}

// RoleDefinition scope types
const (
	RoleScopeSystem  = "system"
	RoleScopeProject = "project"
)

// System role names
const (
	SystemRoleSuperAdmin          = "super-admin"
	SystemRoleHubAdmin            = "hub-admin"
	SystemRoleHubMember           = "hub-member"
	SystemRoleHubViewer           = "hub-viewer"
	SystemRoleGlobalCatalogAuthor = "global-catalog-author"
)

// Project role names
const (
	ProjectRoleOwner  = "project-owner"
	ProjectRoleAdmin  = "project-admin"
	ProjectRoleMember = "project-member"
	// ProjectRoleViewer is a built-in membership role (ptone/scion#5519):
	// it reads the project, its agents and its chat, and cannot post
	// messages, create agents or message them.
	ProjectRoleViewer = "project-viewer"
	// ProjectRoleVisitor is the seeded project role for a federated
	// account granted visitor access to a project. It does not confer
	// membership (RoleDefinition.ConfersMembership is false), and only
	// CreateVisitorRoleBinding binds it.
	ProjectRoleVisitor = "project-visitor"
)

// MembershipKindBuiltin is the value stored in the membership_kind column
// for built-in project membership roles (owner/admin/member). Custom
// project-scoped roles leave membership_kind NULL. A partial unique index
// on (principal_type, principal_id, scope_id) WHERE membership_kind IS NOT
// NULL AND scope_type = 'project' enforces the D4 invariant: at most one
// built-in membership role per principal per project.
//
// membership_kind is an enforcement-only persistence marker derived from
// the role definition name at write time. It is intentionally omitted from
// the domain/API RoleBinding model — callers never read or set it directly.
const MembershipKindBuiltin = "builtin"

// BuiltInProjectMembershipRoles is the set of role names that represent
// built-in project membership (exactly one allowed per principal per project).
//
// SYNC: This list must match BUILT_IN_PROJECT_MEMBERSHIP_ROLES in
// web/src/components/shared/role-binding-utils.ts. If a role is added or
// removed here, update the TypeScript counterpart (and vice versa).
var BuiltInProjectMembershipRoles = map[string]bool{
	ProjectRoleOwner:  true,
	ProjectRoleAdmin:  true,
	ProjectRoleMember: true,
	ProjectRoleViewer: true,
}

// IsBuiltInProjectMembershipRole reports whether the given role name is
// a built-in project membership role.
func IsBuiltInProjectMembershipRole(roleName string) bool {
	return BuiltInProjectMembershipRoles[roleName]
}

// IsBuiltInProjectMembershipRoleDef reports whether rd is a built-in project
// membership role: a system role definition with one of the built-in names.
// A custom (non-system) role that holds such a name is not one
// (ptone/scion#5519). Prefer it to IsBuiltInProjectMembershipRole wherever
// the definition is at hand.
func IsBuiltInProjectMembershipRoleDef(rd *RoleDefinition) bool {
	return rd != nil && rd.System && BuiltInProjectMembershipRoles[rd.Name]
}

// Agent role definition names (matching existing AgentRole constants)
const (
	AgentRoleDefNone     = "agent-role-none"
	AgentRoleDefReadonly = "agent-role-readonly"
	AgentRoleDefBaseline = "agent-role-baseline"
	AgentRoleDefFull     = "agent-role-full"
)

// RoleBinding principal types
const (
	RoleBindingPrincipalUser  = "user"
	RoleBindingPrincipalAgent = "agent"
	RoleBindingPrincipalGroup = "group"
)

// RoleBindingSortField enumerates allowed sort fields for listing role bindings.
type RoleBindingSortField string

const (
	RoleBindingSortPrincipal RoleBindingSortField = "principal"
	RoleBindingSortRole      RoleBindingSortField = "role"
	RoleBindingSortCreated   RoleBindingSortField = "created"
)

// ValidRoleBindingSortField reports whether s is a recognised sort field.
func ValidRoleBindingSortField(s string) bool {
	switch RoleBindingSortField(s) {
	case RoleBindingSortPrincipal, RoleBindingSortRole, RoleBindingSortCreated:
		return true
	}
	return false
}

// RoleBindingListOptions controls pagination and ordering for ListAllRoleBindings.
type RoleBindingListOptions struct {
	Limit     int                  // 0 → store default (100), max 1000
	Offset    int                  // 0-based
	SortBy    RoleBindingSortField // default: RoleBindingSortCreated
	SortOrder string               // "asc" or "desc" (default: "desc")
}

// =============================================================================
// Delegation Edges (Permissions Foundation Phase 1G)
// =============================================================================

// DelegationEdge represents an authority-delegating relationship between principals.
// Used by the live delegation ceiling to verify that every ancestor in an
// agent's delegation chain still holds the permissions being exercised.
type DelegationEdge struct {
	ID            string    `json:"id"`
	DelegatorType string    `json:"delegatorType"`
	DelegatorID   string    `json:"delegatorId"`
	DelegateType  string    `json:"delegateType"`
	DelegateID    string    `json:"delegateId"`
	ScopeType     string    `json:"scopeType"`
	ScopeID       string    `json:"scopeId"`
	Role          string    `json:"role"`
	Active        bool      `json:"active"`
	Grandfathered bool      `json:"grandfathered"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`

	// AuthorityProvenance, EffectCeiling and Deactivation are recorded at
	// write time and stay off public JSON. Their zero values mean
	// "unrecorded": an edge written without them never reads as principal.
	AuthorityProvenance
	EffectCeiling
	Deactivation
}

// EffectCeilingKind is the kind of a frozen effect ceiling.
type EffectCeilingKind string

const (
	// EffectCeilingUnrecorded is the zero value: provenance was not
	// recorded. It never carries permission IDs and is never read as
	// EffectCeilingPrincipal.
	EffectCeilingUnrecorded EffectCeilingKind = ""
	// EffectCeilingBounded carries a complete permission allow-list
	// interpreted under Version. An empty list allows nothing.
	EffectCeilingBounded EffectCeilingKind = "bounded"
	// EffectCeilingPrincipal carries no credential caveat: the live
	// principal's authority is the only bound.
	EffectCeilingPrincipal EffectCeilingKind = "principal"
)

// EffectCeiling is the frozen upper bound recorded with an
// authority-producing write. It is never recomputed after the write.
type EffectCeiling struct {
	Kind              EffectCeilingKind          `json:"-"`
	Version           permissions.CeilingVersion `json:"-"` // bounded only: copied unchanged from a UAT source, or V1 for coverage computed from an agent parent
	PermissionIDs     []string                   `json:"-"` // bounded only; sorted, de-duplicated
	BoundaryKind      string                     `json:"-"` // permissions.BoundaryKind of the source credential; "" for principal
	BoundaryProjectID string                     `json:"-"`
	SourceExpiresAt   *time.Time                 `json:"-"` // UAT expiry when the source credential is a UAT (descriptive only)
}

// Frozen returns the permission ceiling for a bounded ceiling. ok is false
// for principal and unrecorded; callers must branch on Kind and must never
// treat !ok as unrestricted.
func (c EffectCeiling) Frozen() (permissions.FrozenPermissionCeiling, bool) {
	if c.Kind != EffectCeilingBounded {
		return permissions.FrozenPermissionCeiling{}, false
	}
	ids := c.PermissionIDs
	if ids == nil {
		ids = []string{}
	}
	return permissions.FrozenPermissionCeiling{Version: c.Version, PermissionIDs: ids}, true
}

// SourceCredentialKind is the credential that authenticated the source of an
// authority-producing write.
type SourceCredentialKind string

const (
	SourceCredentialSession         SourceCredentialKind = "session"
	SourceCredentialDevLocal        SourceCredentialKind = "dev_local"
	SourceCredentialUAT             SourceCredentialKind = "uat"
	SourceCredentialAgent           SourceCredentialKind = "agent"
	SourceCredentialScheduler       SourceCredentialKind = "scheduler"
	SourceCredentialSystemMigration SourceCredentialKind = "system_migration"
)

// ProvenanceVersionV1 is the first recorded AuthorityProvenance layout.
// ProvenanceVersion 0 means provenance was not recorded.
const ProvenanceVersionV1 = 1

// AuthorityProvenance records who authorized an authority-producing write
// and with which credential. The Initiator* fields use the
// InitiatorAttribution names and value domain.
type AuthorityProvenance struct {
	ProvenanceVersion           int                  `json:"-"` // 0 = unrecorded, 1 = v1
	SourcePrincipalKind         string               `json:"-"` // "user" | "agent"
	SourcePrincipalID           string               `json:"-"`
	SourceCredentialKind        SourceCredentialKind `json:"-"`
	SourceCredentialID          string               `json:"-"` // UAT ID, agent credential JTI; "" for session and dev_local
	SourceEventID               string               `json:"-"` // scheduler: fired scheduled event ID (reference only)
	SourceScheduleID            string               `json:"-"` // scheduler: recurring schedule ID, may be empty
	SourceAuthorizationRevision int                  `json:"-"` // scheduler: revision the event snapshotted
	InitiatorPrincipalKind      string               `json:"-"`
	InitiatorPrincipalID        string               `json:"-"`
	InitiatorCredentialKind     string               `json:"-"` // InitiatorCredentialKind* domain
	InitiatorCredentialID       string               `json:"-"`
}

// EdgeDeactivationCause records why a delegation edge or assignment was
// deactivated. The empty value means active, or deactivated before causes
// were recorded.
type EdgeDeactivationCause string

const (
	EdgeDeactivationAgentSoftDelete EdgeDeactivationCause = "agent_soft_delete"
	EdgeDeactivationAgentHardDelete EdgeDeactivationCause = "agent_hard_delete"
	// EdgeDeactivationDelegatorDeleted is recorded by a user delete on the
	// edges where the deleted user is the delegator (ptone/scion#2143).
	// Agent deletes deactivate only the edges where the agent is the
	// delegate, and a project delete records agent_hard_delete on both
	// sides. ValidEdgeDeactivationCause accepts it.
	EdgeDeactivationDelegatorDeleted    EdgeDeactivationCause = "delegator_deleted"
	EdgeDeactivationCreateCompensation  EdgeDeactivationCause = "create_compensation"
	EdgeDeactivationReincarnateReplaced EdgeDeactivationCause = "reincarnate_replaced"
	// EdgeDeactivationProvenanceAdopted marks an unrecorded edge replaced by
	// a recorded edge under a delegation-provenance compatibility policy.
	// The row is kept as evidence and is what a revert reactivates.
	EdgeDeactivationProvenanceAdopted EdgeDeactivationCause = "provenance_adopted"
	// EdgeDeactivationAdoptionReverted marks an adopted edge deactivated by
	// an adoption revert.
	EdgeDeactivationAdoptionReverted EdgeDeactivationCause = "adoption_reverted"
	// EdgeDeactivationScopeReissueReplaced marks an edge replaced by an
	// operator scope re-issue (ptone/scion#3652). The row is kept as
	// evidence of the authority the agent held before.
	EdgeDeactivationScopeReissueReplaced EdgeDeactivationCause = "scope_reissue_replaced"
	// EdgeDeactivationUserDeleteCascade is recorded by a forced user
	// delete (ptone/scion#2143), under the deletion's operation ID, on the
	// edges where the user is the delegator and on the edges and
	// service-account assignments of every agent it stops. A restore
	// reactivates only agent_soft_delete rows, so it reactivates none of
	// these. ValidEdgeDeactivationCause and
	// ValidAssignmentDeactivationCause accept it.
	EdgeDeactivationUserDeleteCascade EdgeDeactivationCause = "user_delete_cascade"
)

// ValidEdgeDeactivationCause reports whether c is a cause that may be
// recorded on a delegation edge.
func ValidEdgeDeactivationCause(c EdgeDeactivationCause) bool {
	switch c {
	case EdgeDeactivationAgentSoftDelete,
		EdgeDeactivationAgentHardDelete,
		EdgeDeactivationDelegatorDeleted,
		EdgeDeactivationCreateCompensation,
		EdgeDeactivationReincarnateReplaced,
		EdgeDeactivationReincarnateFailed,
		EdgeDeactivationReincarnatePendingSwept,
		EdgeDeactivationReincarnateStaleSwept,
		EdgeDeactivationUserDeleteCascade:
		return true
	}
	return false
}

// Deactivation causes recorded on reincarnation failure rollback (both
// delegation edges and service-account assignments), plus assignment-only
// causes (sa_replaced, sa_cleared) which the edge store rejects.
const (
	// EdgeDeactivationSAReplaced marks an assignment replaced by a later
	// write that set a service account on the same agent. Assignment-only.
	EdgeDeactivationSAReplaced EdgeDeactivationCause = "sa_replaced"
	// EdgeDeactivationSACleared marks an assignment ended by a write that
	// removed the agent's assign-mode GCP identity. Assignment-only.
	EdgeDeactivationSACleared EdgeDeactivationCause = "sa_cleared"
	// EdgeDeactivationReincarnateFailed marks the delegation edge or
	// service-account assignment a reincarnation claim recorded for a
	// patched role or account, ended when the reincarnation failed and
	// the previous configuration was restored by the worker.
	EdgeDeactivationReincarnateFailed EdgeDeactivationCause = "reincarnate_failed"
	// EdgeDeactivationReincarnatePendingSwept is EdgeDeactivationReincarnateFailed
	// for a reincarnation the sweep failed because its worker never started.
	EdgeDeactivationReincarnatePendingSwept EdgeDeactivationCause = "reincarnate_pending_swept"
	// EdgeDeactivationReincarnateStaleSwept is EdgeDeactivationReincarnateFailed
	// for a reincarnation the sweep failed after its worker stopped
	// reporting progress.
	EdgeDeactivationReincarnateStaleSwept EdgeDeactivationCause = "reincarnate_stale_swept"
)

// ValidAssignmentDeactivationCause reports whether c is a cause that may be
// recorded on a service-account assignment.
func ValidAssignmentDeactivationCause(c EdgeDeactivationCause) bool {
	switch c {
	case EdgeDeactivationAgentSoftDelete,
		EdgeDeactivationAgentHardDelete,
		EdgeDeactivationCreateCompensation,
		EdgeDeactivationSAReplaced,
		EdgeDeactivationSACleared,
		// On an assignment, reincarnate_replaced marks the row a
		// reincarnation claim replaced with one for another account; the
		// claim's reincarnation ID is its operation ID.
		EdgeDeactivationReincarnateReplaced,
		EdgeDeactivationReincarnateFailed,
		EdgeDeactivationReincarnatePendingSwept,
		EdgeDeactivationReincarnateStaleSwept,
		EdgeDeactivationUserDeleteCascade:
		return true
	}
	return false
}

// Deactivation is the deactivation record of an edge or assignment.
type Deactivation struct {
	Cause EdgeDeactivationCause `json:"-"`
	At    *time.Time            `json:"-"`
	OpID  string                `json:"-"` // one ID per deactivating operation
}

// SAAssignmentOrigin names the write that recorded a service-account
// assignment. It is descriptive only and is never an authority input.
type SAAssignmentOrigin string

const (
	SAAssignmentOriginCreateExplicit                 SAAssignmentOrigin = "create_explicit"
	SAAssignmentOriginCreateProjectBrokerDefault     SAAssignmentOrigin = "create_project_broker_default"
	SAAssignmentOriginCreateProjectProfileDefault    SAAssignmentOrigin = "create_project_profile_default"
	SAAssignmentOriginCreateProjectDefault           SAAssignmentOrigin = "create_project_default"
	SAAssignmentOriginCreateHubDefault               SAAssignmentOrigin = "create_hub_default"
	SAAssignmentOriginUpdate                         SAAssignmentOrigin = "update"
	SAAssignmentOriginReincarnate                    SAAssignmentOrigin = "reincarnate"
	SAAssignmentOriginScheduledProjectBrokerDefault  SAAssignmentOrigin = "scheduled_project_broker_default"
	SAAssignmentOriginScheduledProjectProfileDefault SAAssignmentOrigin = "scheduled_project_profile_default"
	SAAssignmentOriginScheduledProjectDefault        SAAssignmentOrigin = "scheduled_project_default"
	SAAssignmentOriginScheduledHubDefault            SAAssignmentOrigin = "scheduled_hub_default"
	SAAssignmentOriginHostPassthroughTranslation     SAAssignmentOrigin = "host_passthrough_translation"
	// SAAssignmentOriginLegacyBackfill marks a row written by the boot
	// backfill for an agent created before assignment rows were recorded.
	SAAssignmentOriginLegacyBackfill SAAssignmentOrigin = "legacy_backfill"
)

// AgentServiceAccountAssignment records who authorized an agent's
// assign-mode GCP service account, and under which frozen effect ceiling.
// At most one row per agent is active. Rows have no foreign key to the
// agent, so the history survives a hard delete.
type AgentServiceAccountAssignment struct {
	ID               string             `json:"id"`
	AgentID          string             `json:"agentId"`
	ProjectID        string             `json:"projectId"`
	ServiceAccountID string             `json:"serviceAccountId"`
	Origin           SAAssignmentOrigin `json:"origin"`
	Active           bool               `json:"active"`
	CreatedAt        time.Time          `json:"createdAt"`

	// AuthorityProvenance, EffectCeiling and Deactivation stay off public
	// JSON. Their zero values mean "unrecorded".
	AuthorityProvenance
	EffectCeiling
	Deactivation
}

// Delegation edge principal types
const (
	DelegationPrincipalUser  = "user"
	DelegationPrincipalAgent = "agent"
)

// DelegationEdgeDeactivateGuard is the precondition of a guarded edge
// deactivation. The row must be active in every case. At most one of
// Unrecorded and Recorded may be set. The zero guard (neither set, no
// UpdatedAt) places no condition beyond the row being active, so it
// deactivates any active edge; callers that replace an edge by provenance
// set Unrecorded or Recorded, and the store rejects both set together with
// ErrInvalidInput.
type DelegationEdgeDeactivateGuard struct {
	// Unrecorded requires provenance version 0 and an unrecorded ceiling.
	Unrecorded bool
	// Recorded requires provenance version 1 and a bounded or principal
	// ceiling.
	Recorded bool
	// UpdatedAt, when non-nil, requires the row's updated time to be the
	// same instant (time.Time.Equal), whatever form the database stores it
	// in. The store guards the write with the exact stored value it read,
	// so a change after that read makes the deactivation affect no row.
	UpdatedAt *time.Time
}

// =============================================================================
// Delegation-provenance adoption records
// =============================================================================

// DelegationAdoptionStatus is the outcome recorded for one examined edge.
type DelegationAdoptionStatus string

const (
	// DelegationAdoptionPending: in the boot snapshot, not written.
	DelegationAdoptionPending DelegationAdoptionStatus = "pending"
	// DelegationAdoptionAdopted: the original edge was replaced by a
	// recorded edge (AdoptedEdgeID).
	DelegationAdoptionAdopted DelegationAdoptionStatus = "adopted"
	// DelegationAdoptionRecognized: the active edge already carries a
	// migration-recorded bounded ceiling; it is left as is.
	DelegationAdoptionRecognized DelegationAdoptionStatus = "recognized"
	// DelegationAdoptionRecognizedAbovePolicy: recognized, and its ceiling
	// is not a subset of the compatibility policy. Reported only.
	DelegationAdoptionRecognizedAbovePolicy DelegationAdoptionStatus = "recognized_above_policy"
	// DelegationAdoptionExcluded: never adopted automatically (Reason).
	DelegationAdoptionExcluded DelegationAdoptionStatus = "excluded"
	// DelegationAdoptionSkippedChanged: state changed after the snapshot.
	DelegationAdoptionSkippedChanged DelegationAdoptionStatus = "skipped_changed"
	// DelegationAdoptionReverted: the adoption was reverted.
	DelegationAdoptionReverted DelegationAdoptionStatus = "reverted"
)

// Delegation adoption origins.
const (
	DelegationAdoptionOriginBoot  = "boot_migration"
	DelegationAdoptionOriginAdmin = "admin_commit"
)

// DelegationAdoption is one examined edge of a delegation-provenance
// adoption (boot snapshot or admin commit). It is evidence only and is never
// read by authorization. Records are retained indefinitely and carry no
// foreign keys.
type DelegationAdoption struct {
	ID                string                   `json:"id"`
	CohortID          string                   `json:"cohortId"`
	Origin            string                   `json:"origin"`
	PolicyVersion     int                      `json:"policyVersion"`
	OriginalEdgeID    string                   `json:"originalEdgeId,omitempty"`
	AdoptedEdgeID     string                   `json:"adoptedEdgeId,omitempty"`
	DelegateID        string                   `json:"delegateId"`
	DelegatorType     string                   `json:"delegatorType,omitempty"`
	DelegatorID       string                   `json:"delegatorId,omitempty"`
	ScopeID           string                   `json:"scopeId,omitempty"`
	Role              string                   `json:"role,omitempty"`
	Depth             int                      `json:"depth"`
	Status            DelegationAdoptionStatus `json:"status"`
	Reason            string                   `json:"reason,omitempty"`
	BeforeFingerprint string                   `json:"beforeFingerprint,omitempty"`
	AfterSummary      string                   `json:"afterSummary,omitempty"`
	ActorKind         string                   `json:"actorKind,omitempty"`
	ActorID           string                   `json:"actorId,omitempty"`
	// RevertedBy* and RevertSummary are set by a revert. Actor* and
	// AfterSummary keep the adopter and the adopted edge's summary.
	RevertedByKind string     `json:"revertedByKind,omitempty"`
	RevertedByID   string     `json:"revertedById,omitempty"`
	RevertSummary  string     `json:"revertSummary,omitempty"`
	RevertedAt     *time.Time `json:"revertedAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

// DelegationAdoptionFilter selects adoption records. Empty fields do not
// filter. Limit 0 returns every match.
type DelegationAdoptionFilter struct {
	CohortID   string
	Origin     string
	Status     DelegationAdoptionStatus
	Reason     string
	ScopeID    string
	DelegateID string
	// AdoptedEdgeID selects the records that point at one recorded edge.
	AdoptedEdgeID string
	Limit         int
	Offset        int
}

// =============================================================================
// Delegation Descendants (read-only walk over delegation edges)
// =============================================================================

// Bounds of ListDelegationDescendants used when the query leaves them zero.
const (
	DefaultDescendantMaxDepth = 32
	DefaultDescendantMaxNodes = 5000
)

// ErrDescendantLimit is returned by ListDelegationDescendants, together with
// the descendants found so far, when the walk reaches DescendantQuery.MaxDepth
// or DescendantQuery.MaxNodes with descendants still unvisited. The returned
// set is then incomplete: callers must refuse to treat it as the full set of
// descendants.
var ErrDescendantLimit = errors.New("delegation descendant limit reached")

// DescendantLink is how a descendant was reached from its walk parent.
type DescendantLink string

const (
	// DescendantLinkEdge: a delegation edge from the parent to the agent.
	DescendantLinkEdge DescendantLink = "edge"
	// DescendantLinkOwner: the agent's owner_id is the parent.
	DescendantLinkOwner DescendantLink = "owner"
	// DescendantLinkCreatedBy: the agent has no owner_id and its
	// created_by is the parent.
	DescendantLinkCreatedBy DescendantLink = "created_by"
	// DescendantLinkAncestry: the agent has no owner_id and its ancestry
	// contains the root principal (direct children of the root only).
	DescendantLinkAncestry DescendantLink = "ancestry"
)

// DescendantQuery selects the agents reachable from a root principal inside
// one project.
type DescendantQuery struct {
	// RootType and RootID name the root principal (DelegationPrincipalUser
	// or DelegationPrincipalAgent). RootID must be a UUID.
	RootType string
	RootID   string
	// ProjectID restricts the walk to edges with scope (project, ProjectID)
	// and, for legacy links, to agents whose project_id is ProjectID.
	ProjectID string
	// IncludeSoftDeleted also returns soft-deleted agents. The walk expands
	// soft-deleted agents (and agents without a row) either way.
	IncludeSoftDeleted bool
	// LegacyLinks adds the owner_id / created_by / ancestry links to the
	// delegation edges (see DescendantLink).
	LegacyLinks bool
	// SkipHeldForRoot leaves out agents that already have an active
	// AgentHold whose root principal ID is RootID: they are still expanded
	// (their descendants are still reached) but are not returned and do not
	// count toward MaxNodes. A caller that holds the returned agents and
	// calls again therefore continues further into the tree. Hold roots
	// are users, so SkipHeldForRoot requires RootType
	// DelegationPrincipalUser; with an agent root the query returns
	// ErrInvalidInput.
	SkipHeldForRoot bool
	// MaxDepth bounds the walk depth (DefaultDescendantMaxDepth when zero).
	MaxDepth int
	// MaxNodes bounds the number of returned agents
	// (DefaultDescendantMaxNodes when zero).
	MaxNodes int
}

// DescendantRef is one agent reached by ListDelegationDescendants.
type DescendantRef struct {
	AgentID string
	// ViaID is the walk parent agent; empty when the agent was reached
	// directly from the root principal.
	ViaID string
	// Depth is 1 for a direct child of the root principal.
	Depth int
	Link  DescendantLink
	// EdgeActive and EdgeDeactivationCause describe the delegation edge
	// when Link is DescendantLinkEdge; both are zero for legacy links.
	EdgeActive            bool
	EdgeDeactivationCause EdgeDeactivationCause
}

// DescendantResult is the result of ListDelegationDescendants, in walk order
// (breadth-first; within a level, edge links before legacy links).
type DescendantResult struct {
	Agents []DescendantRef
}

// =============================================================================
// Agent Holds
// =============================================================================

// AgentHoldCause is why an agent is held.
type AgentHoldCause string

const (
	// AgentHoldCauseOwnerAccessEnded: the root principal's access to the
	// agent's project ended.
	AgentHoldCauseOwnerAccessEnded AgentHoldCause = "owner_access_ended"
)

// ValidAgentHoldCause reports whether c is a recognised hold cause.
func ValidAgentHoldCause(c AgentHoldCause) bool {
	return c == AgentHoldCauseOwnerAccessEnded
}

// MembershipLossTrigger is the event that asked for a membership
// re-evaluation; it is recorded on MembershipLossCheck rows and on the holds
// they produce.
type MembershipLossTrigger string

const (
	MembershipLossTriggerMemberRemove          MembershipLossTrigger = "member_remove"
	MembershipLossTriggerMemberRoleChange      MembershipLossTrigger = "member_role_change"
	MembershipLossTriggerMemberPrincipalDelete MembershipLossTrigger = "member_principal_delete"
	MembershipLossTriggerAdminBindingDelete    MembershipLossTrigger = "admin_binding_delete"
	MembershipLossTriggerOwnershipTransfer     MembershipLossTrigger = "ownership_transfer"
	MembershipLossTriggerGroupChange           MembershipLossTrigger = "group_change"
	MembershipLossTriggerBindingExpiry         MembershipLossTrigger = "binding_expiry"
	MembershipLossTriggerSystemScopeChange     MembershipLossTrigger = "system_scope_change"
	MembershipLossTriggerRestoreCheck          MembershipLossTrigger = "restore_check"
	MembershipLossTriggerReconcile             MembershipLossTrigger = "reconcile"
	// MembershipLossTriggerTestIdentityExpiry: a hub test identity
	// (ptone/scion#4240) passed its expiry, so it is no longer admitted
	// anywhere and its agents are held until the expiry reaper purges them.
	MembershipLossTriggerTestIdentityExpiry MembershipLossTrigger = "test_identity_expiry"
	// MembershipLossTriggerMemberLeave: the user left the project
	// (POST /api/v1/projects/{id}/leave, ptone/scion#7494).
	MembershipLossTriggerMemberLeave MembershipLossTrigger = "member_leave"
)

// ValidMembershipLossTrigger reports whether t is a recognised trigger.
func ValidMembershipLossTrigger(t MembershipLossTrigger) bool {
	switch t {
	case MembershipLossTriggerMemberRemove,
		MembershipLossTriggerMemberRoleChange,
		MembershipLossTriggerMemberPrincipalDelete,
		MembershipLossTriggerAdminBindingDelete,
		MembershipLossTriggerOwnershipTransfer,
		MembershipLossTriggerGroupChange,
		MembershipLossTriggerBindingExpiry,
		MembershipLossTriggerSystemScopeChange,
		MembershipLossTriggerRestoreCheck,
		MembershipLossTriggerReconcile,
		MembershipLossTriggerTestIdentityExpiry,
		MembershipLossTriggerMemberLeave:
		return true
	}
	return false
}

// AgentHold records that an agent is held because its root principal's
// access to the agent's project ended. An agent is held while it has at
// least one active hold (ClearedAt nil). There is at most one active hold
// per (AgentID, RootPrincipalID).
type AgentHold struct {
	ID                string                `json:"id"`
	AgentID           string                `json:"agentId"`
	ProjectID         string                `json:"projectId"`
	Cause             AgentHoldCause        `json:"cause"`
	RootPrincipalType string                `json:"rootPrincipalType"`
	RootPrincipalID   string                `json:"rootPrincipalId"`
	ViaAgentID        string                `json:"viaAgentId,omitempty"`
	Trigger           MembershipLossTrigger `json:"trigger"`
	ActorKind         string                `json:"actorKind"`
	ActorID           string                `json:"actorId"`
	CorrelationID     string                `json:"correlationId"`
	CreatedAt         time.Time             `json:"createdAt"`
	ClearedAt         *time.Time            `json:"clearedAt,omitempty"`
	ClearedByKind     string                `json:"clearedByKind,omitempty"`
	ClearedByID       string                `json:"clearedById,omitempty"`
	ClearReason       string                `json:"clearReason,omitempty"`
}

// AgentHoldRootUser is the only AgentHold.RootPrincipalType accepted.
const AgentHoldRootUser = "user"

// ClearActorUser is the only ClearActor kind ClearAgentHolds accepts.
const ClearActorUser = "user"

// ClearActor is the principal clearing agent holds.
type ClearActor struct {
	Kind string
	ID   string
}

// ErrInvalidActor is returned by ClearAgentHolds when the actor is not a
// user principal. It wraps ErrInvalidInput.
var ErrInvalidActor = fmt.Errorf("%w: agent holds can only be cleared by a user principal", ErrInvalidInput)

// =============================================================================
// Membership Loss Checks (durable re-evaluation work items)
// =============================================================================

// ErrClaimLost is returned by CompleteMembershipLossCheck and
// FailMembershipLossCheck when the check is no longer held by the caller's
// claim: it was claimed again after the lease expired, or it no longer
// exists.
var ErrClaimLost = errors.New("membership loss check claim lost")

// MembershipLossCheck asks the hub to re-evaluate UserID's access to
// ProjectID (every project where the user roots agents when ProjectID is
// empty) and the agents rooted at the user.
type MembershipLossCheck struct {
	ID            string                `json:"id"`
	UserID        string                `json:"userId"`
	ProjectID     string                `json:"projectId,omitempty"`
	Trigger       MembershipLossTrigger `json:"trigger"`
	ActorKind     string                `json:"actorKind"`
	ActorID       string                `json:"actorId"`
	CorrelationID string                `json:"correlationId"`
	CreatedAt     time.Time             `json:"createdAt"`
	Attempts      int                   `json:"attempts"`
	LastError     string                `json:"lastError,omitempty"`
	LeaseUntil    *time.Time            `json:"leaseUntil,omitempty"`
}

// =============================================================================
// Agent Credentials (Permissions Foundation Phase 1H)
// =============================================================================

// AgentCredential represents a tracked agent JWT token credential.
type AgentCredential struct {
	ID           string `json:"id"`
	AgentID      string `json:"agent_id"`
	ProjectID    string `json:"project_id"`
	TokenJTIHash string `json:"token_jti_hash"`
	// RunID is the agent run the token was issued for; empty for a token
	// issued without one.
	RunID        string     `json:"-"`
	IssuedAt     time.Time  `json:"issued_at"`
	ExpiresAt    time.Time  `json:"expires_at"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
	RevokedBy    *string    `json:"revoked_by,omitempty"`
	RevokeReason *string    `json:"revoke_reason,omitempty"`
	LastSeenAt   *time.Time `json:"last_seen_at,omitempty"`
}

// =============================================================================
// Agent Identity Keys (per-project display-name / slug uniqueness)
// =============================================================================

// AgentIdentityKey is one reserved identity key for an agent within a
// project. Each agent reserves a row for every distinct value in
// {slug, slugify(displayName)}; the store enforces UNIQUE(project_id, key)
// as a database invariant. Rows persist while the owning agent is
// soft-deleted and are removed only on hard delete.
type AgentIdentityKey struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Key       string `json:"key"`
	AgentID   string `json:"agent_id"`
}

// =============================================================================
// Decision Audit (Authorization Decision Audit Phase 1I)
// =============================================================================

// DecisionAuditRecord represents an authorization decision audit record.
type DecisionAuditRecord struct {
	ID             string
	Timestamp      time.Time
	PrincipalKind  string
	PrincipalID    string
	CredentialID   string
	CredentialType string
	Route          string
	ResourceType   string
	ResourceID     string
	Permission     string
	Result         string
	Reason         string
	MatchedPolicy  string
	MatchedGrant   string
	PolicyID       string
	CorrelationID  string
	Sampled        bool

	// E.2a additive fields (ptone/scion#2127, plan §3.2). All optional,
	// default "".

	// PermissionID is the exact canonical permission ID AuthzService.decideRequest
	// was given and evaluated (AuthzRequest.Permission after the request's
	// own permission resolution) — never independently re-derived from
	// ResourceType/Permission here (ruling Q7). Left empty for decisions that
	// fail before permission resolution (missing principal, unsupported
	// principal kind).
	PermissionID string
	// CredentialName/CredentialBoundaryKind/CredentialBoundaryProjectID/
	// CredentialLabels are E.1's descriptive credential decoration,
	// snapshotted at decision time (audits outlive tokens — see
	// useraccesstoken.go's delete). Empty for credentials E.1 does not
	// decorate (non-UAT).
	CredentialName              string
	CredentialBoundaryKind      string
	CredentialBoundaryProjectID string
	CredentialLabels            string // bounded JSON object, "" when absent
	// ExecutorKind/ExecutorID identify what is currently executing a
	// deferred-execution decision, as distinct from the initiating
	// principal/credential above (plan §3.5). Empty for an ordinary live
	// request — E.2a defines the accessor pair; E.2b's async entry points
	// are the ones that set it.
	ExecutorKind string
	ExecutorID   string
	// DeniedBy is the Decision's typed denial-source string (hub.DeniedBy),
	// recorded verbatim by Decide's single audit exit through
	// BuildDecisionAuditRecord, for example "delegation_ceiling". It is empty
	// on allow and on a deny not attributed to a named stage. The aggregated
	// list-filter record (G) leaves it empty by agreement.
	DeniedBy string

	// Resource scope evidence, copied verbatim from the evaluated
	// AuthzRequest.Resource by BuildDecisionAuditRecord (remaining-audit P1,
	// design C1.4). In-memory only: decision records have no table. The
	// decision-log adapter maps a record to the system-scoped
	// authorization/decide event only when all of these are empty/zero;
	// any containment or scope classification excludes it.
	ResourceParentType     string
	ResourceParentID       string
	ResourceAncestryLen    int
	ResourceScopeKind      string
	ResourceScopeUserIDSet bool

	// RecordKind is empty for an ordinary decision record. A non-empty
	// value names a record that summarizes more than one decision, for
	// example DecisionAuditRecordKindListFilter. In-memory only, like the
	// rest of the record: the decision-log adapter excludes every record
	// with a RecordKind until the typed audit schema carries it.
	RecordKind string
	// ListFilter is the summary of a list request's item filter. Set only
	// when RecordKind is DecisionAuditRecordKindListFilter.
	ListFilter *DecisionAuditListFilter
	// SessionMode marks a decision made while the caller's web session was
	// operating in a restricted session mode (e.g. "view_as_member",
	// ptone/scion#8648). Empty for ordinary sessions.
	SessionMode string
}

// DecisionAuditRecordKindListFilter is the RecordKind of the one aggregated
// item-filter record an agent delegated credential's list request writes.
const DecisionAuditRecordKindListFilter = "agent_delegation_list_filter"

// DecisionAuditListFilterMaxDeniedIDs bounds DecisionAuditListFilter.DeniedIDs.
const DecisionAuditListFilterMaxDeniedIDs = 50

// DecisionAuditListFilter summarizes the per-item decisions of one list
// request. Each distinct item is counted once, however many passes of the
// list examined it.
type DecisionAuditListFilter struct {
	// ItemPermission is the permission each item was decided for.
	ItemPermission string
	// Allowed, Denied and DroppedByAdmission count distinct items. An item
	// is dropped by admission when its project is outside the list's
	// project set, has no project, or does not admit the authorizing user.
	Allowed            int
	Denied             int
	DroppedByAdmission int
	// DeniedIDs holds up to DecisionAuditListFilterMaxDeniedIDs IDs of
	// denied or dropped items; Truncated reports that there were more.
	DeniedIDs []string
	Truncated bool
	// Incomplete reports that the request did not finish its list, for any
	// reason, after the list arm started: a panic, a cancelled request, an
	// invalid cursor or filter, or a server error.
	Incomplete bool
}

// =============================================================================
// Mutation Audit (Authorization Mutation Audit Phase 1I)
// =============================================================================

// MutationAuditRecord represents an authorization mutation audit record.
type MutationAuditRecord struct {
	ID                  string
	Timestamp           time.Time
	MutationType        string
	ActorPrincipalKind  string
	ActorPrincipalID    string
	ActorCredentialID   string
	ActorCredentialType string
	TargetType          string
	TargetID            string
	BeforeSummary       string
	AfterSummary        string
	CanDelegateResult   string
	CanDelegateReason   string

	// E.2a additive fields (ptone/scion#2127, plan §3.3). All optional,
	// default "". See AuditActor/ApplyActor (audit_actor.go), which populate
	// them for every mutation-audit writer.
	CredentialName              string
	CredentialBoundaryKind      string
	CredentialBoundaryProjectID string
	CredentialLabels            string // bounded JSON object, "" when absent
	// CorrelationID is the request ID shared with the request log and
	// decision audit for the same request (plan §3.2 "decision/mutation
	// agreement").
	CorrelationID string
	// ExecutorKind/ExecutorID identify what is currently executing, as
	// distinct from the initiating principal/credential above (plan §3.5).
	// Empty for an ordinary live request.
	ExecutorKind string
	ExecutorID   string

	// Agent delegation block (.design/agent-delegation.md §18.1). All
	// optional, default "", and written only by the agent delegation paths
	// (grant issuance, credential exchange, revocation). Every other writer
	// leaves them empty.
	//
	// ActorAgentID is the verified actor agent; AuthorizingUserID is the
	// grant issuer; SourceGrantID is the grant; ParentGrantID and
	// DelegationEdgeID are reserved and always empty in v1;
	// ExchangeAgentCredentialID is the agent credential verified at
	// exchange; ActorKind is "agent_delegated"; AgentDelegationCode is the
	// agent delegation code on a denial-related record.
	ActorAgentID              string
	AuthorizingUserID         string
	SourceGrantID             string
	ParentGrantID             string
	DelegationEdgeID          string
	ExchangeAgentCredentialID string
	ActorKind                 string
	AgentDelegationCode       string

	// ProvenanceBasis is the JSON provenance basis of a delete made by the
	// test identity purge (3b), the purge of admin kinds (A3) or the
	// issuer cleanup (3c, ptone/scion#4240): the creation-time stamp the
	// delete relied on and its run. Empty for every other record.
	ProvenanceBasis string

	// SessionMode marks a mutation performed while the caller's web session
	// was operating in a restricted session mode (e.g. "view_as_member",
	// ptone/scion#8648). Empty for ordinary sessions.
	SessionMode string
}

// MutationAuditFilter defines query parameters for listing mutation audit records.
type MutationAuditFilter struct {
	MutationType       string
	ActorPrincipalID   string
	ActorPrincipalKind string
	ActorCredentialID  string
	TargetType         string
	TargetID           string
	CorrelationID      string
	// ExecutorID, when set, keeps only records whose executor_id equals
	// it (for example a test identity purge's test_identity:<id>).
	ExecutorID string
	// SessionMode, when set, keeps only records whose session_mode equals it.
	SessionMode string
	Since       time.Time
	Until       time.Time
	Limit       int
	Offset      int
}

// =============================================================================
// Limit Definitions and Quota Bindings (Permissions Phase 2B)
// =============================================================================

// LimitDefinition represents a configurable resource limit.
type LimitDefinition struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`         // e.g. "max_agents_per_project"
	ResourceType string    `json:"resourceType"` // e.g. "agent", "project", "group"
	Unit         string    `json:"unit"`         // e.g. "count"
	Description  string    `json:"description"`
	DefaultValue int64     `json:"defaultValue"` // 0 = unlimited
	System       bool      `json:"system"`       // true = seeded; only default_value/description are editable, cannot be deleted
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// EntitlementBinding associates a limit with a subject (user, group, or system default).
type EntitlementBinding struct {
	ID                string    `json:"id"`
	LimitDefinitionID string    `json:"limitDefinitionId"`
	SubjectType       string    `json:"subjectType"` // "user", "group", "system_default"
	SubjectID         string    `json:"subjectId"`
	ScopeType         string    `json:"scopeType"` // "system" or "project"
	ScopeID           string    `json:"scopeId"`   // "" for system, project ID for project
	Value             int64     `json:"value"`
	TokenAction       *string   `json:"tokenAction,omitempty"` // NULL = "pause_new"; valid only for llm_tokens limits
	CreatedBy         string    `json:"createdBy"`
	CreatedAt         time.Time `json:"createdAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

// Token budget breach action values for EntitlementBinding.TokenAction
// (Tokenomics design §4.4). NULL is equivalent to TokenActionPauseNew.
const (
	TokenActionPauseNew        = "pause_new"
	TokenActionSuspendAndPause = "suspend_and_pause"
	TokenActionStopAndPause    = "stop_and_pause"
	TokenActionNotifyOnly      = "notify_only"
)

// ValidTokenAction reports whether action is a recognized token budget breach action.
func ValidTokenAction(action string) bool {
	switch action {
	case TokenActionPauseNew, TokenActionSuspendAndPause, TokenActionStopAndPause, TokenActionNotifyOnly:
		return true
	default:
		return false
	}
}

// IsBlockingTokenAction reports whether action blocks new launches when exhausted.
func IsBlockingTokenAction(action string) bool {
	switch action {
	case TokenActionPauseNew, TokenActionSuspendAndPause, TokenActionStopAndPause:
		return true
	default:
		return false
	}
}

// EffectiveTokenAction returns the effective breach action for a nullable
// TokenAction pointer, defaulting NULL or empty to TokenActionPauseNew.
func EffectiveTokenAction(action *string) string {
	if action == nil || *action == "" {
		return TokenActionPauseNew
	}
	return *action
}

// UsageReservation tracks a single unit of quota consumption.
type UsageReservation struct {
	ID                string     `json:"id"`
	LimitDefinitionID string     `json:"limitDefinitionId"`
	SubjectID         string     `json:"subjectId"`
	ScopeType         string     `json:"scopeType"` // "system" or "project"
	ScopeID           string     `json:"scopeId"`
	ResourceID        string     `json:"resourceId"`
	Reserved          int64      `json:"reserved"`
	CreatedAt         time.Time  `json:"createdAt"`
	ReleasedAt        *time.Time `json:"releasedAt,omitempty"`
}

// Entitlement binding subject types
const (
	EntitlementSubjectUser          = "user"
	EntitlementSubjectGroup         = "group"
	EntitlementSubjectSystemDefault = "system_default"
)

// Quota scope types
const (
	QuotaScopeSystem  = "system"
	QuotaScopeProject = "project"
	QuotaScopeGroup   = "group"
	// QuotaScopeBroker scopes a limit to a single runtime broker rather than a
	// user, project, or the whole Hub. See LimitMaxAgentsPerBroker: a broker is
	// where the resource-exhaustion risk actually lives (it is the process
	// that spawns agent containers on a specific host), so a safety ceiling
	// must be scoped to it — a per-user or per-project scope would not stop
	// one overloaded broker's host from being taken down by agents created by
	// many different users across many different projects that all happen to
	// dispatch to it, and a hub-wide scope would wrongly couple brokers with
	// different host capacity together.
	QuotaScopeBroker = "broker"
)

// System limit definition names
const (
	LimitMaxAgentsPerProject = "max_agents_per_project"
	// LimitMaxNeverSuspendAgentsPerProject caps non-deleted agents with
	// suspend_policy = "never" (in any phase) per project. Seeded unlimited
	// (0) like the other fairness quotas; enforced directly from agent rows
	// rather than usage reservations.
	LimitMaxNeverSuspendAgentsPerProject = "max_never_suspend_agents_per_project"
	LimitMaxProjectsPerUser              = "max_projects_per_user"
	LimitMaxMembersPerGroup              = "max_members_per_group"
	// LimitMaxAgentsPerBroker is the per-runtime-broker ceiling on
	// concurrently live agents (ptone/scion#1303). Unlike the other system
	// limits, which are opt-in fairness quotas seeded unlimited and scoped to
	// a user/project, this one is a crash-prevention safety gate scoped to
	// infrastructure (QuotaScopeBroker, scope_id=runtime broker ID): the
	// broker is the process that actually spawns agent containers on a given
	// host, so it is what can be OOM-killed or SIGBUS-crashed by too many of
	// them, regardless of which project or user created them. It is seeded
	// with a non-zero default rather than 0/unlimited. See seedLimitDefinitions.
	LimitMaxAgentsPerBroker = "max_agents_per_broker"

	// Raw-token budget limit definitions (Tokenomics P3, §4.4).
	// All use resource_type = "llm_tokens", unit = "tokens", DefaultValue = 0 (unlimited).
	LimitResourceTypeLLMTokens = "llm_tokens"
	LimitUnitTokens            = "tokens"

	LimitLLMTokensPerProjectDay       = "llm_tokens_per_project_day"
	LimitLLMTokensPerProjectWeek      = "llm_tokens_per_project_week"
	LimitLLMTokensPerProjectMonth     = "llm_tokens_per_project_month"
	LimitLLMTokensPerUserDay          = "llm_tokens_per_user_day"
	LimitLLMTokensPerUserWeek         = "llm_tokens_per_user_week"
	LimitLLMTokensPerUserMonth        = "llm_tokens_per_user_month"
	LimitLLMTokensPerUserProjectDay   = "llm_tokens_per_user_project_day"
	LimitLLMTokensPerUserProjectWeek  = "llm_tokens_per_user_project_week"
	LimitLLMTokensPerUserProjectMonth = "llm_tokens_per_user_project_month"
	LimitLLMTokensPerGroupDay         = "llm_tokens_per_group_day"
	LimitLLMTokensPerGroupWeek        = "llm_tokens_per_group_week"
	LimitLLMTokensPerGroupMonth       = "llm_tokens_per_group_month"

	// Estimated USD cost budget limit definitions (Tokenomics P9.2b, contract C4).
	// All use resource_type = "llm_cost", unit = "usd_micros", DefaultValue = 0 (unlimited).
	LimitResourceTypeLLMCost = "llm_cost"
	LimitUnitUSDMicros       = "usd_micros"

	LimitLLMCostUSDPerProjectDay       = "llm_cost_usd_per_project_day"
	LimitLLMCostUSDPerProjectWeek      = "llm_cost_usd_per_project_week"
	LimitLLMCostUSDPerProjectMonth     = "llm_cost_usd_per_project_month"
	LimitLLMCostUSDPerUserDay          = "llm_cost_usd_per_user_day"
	LimitLLMCostUSDPerUserWeek         = "llm_cost_usd_per_user_week"
	LimitLLMCostUSDPerUserMonth        = "llm_cost_usd_per_user_month"
	LimitLLMCostUSDPerUserProjectDay   = "llm_cost_usd_per_user_project_day"
	LimitLLMCostUSDPerUserProjectWeek  = "llm_cost_usd_per_user_project_week"
	LimitLLMCostUSDPerUserProjectMonth = "llm_cost_usd_per_user_project_month"
	LimitLLMCostUSDPerGroupDay         = "llm_cost_usd_per_group_day"
	LimitLLMCostUSDPerGroupWeek        = "llm_cost_usd_per_group_week"
	LimitLLMCostUSDPerGroupMonth       = "llm_cost_usd_per_group_month"

	// Operational weighted quota limit definitions (Track 1 Quota UX Redesign).
	// All use resource_type = "llm_units", unit = "quota_millis" (thousandths of
	// one quota unit), DefaultValue = 0 (unlimited).
	LimitResourceTypeLLMUnits = "llm_units"
	LimitUnitQuotaMillis      = "quota_millis"

	LimitLLMUnitsPerAgentDay         = "llm_units_per_agent_day"
	LimitLLMUnitsPerAgentWeek        = "llm_units_per_agent_week"
	LimitLLMUnitsPerAgentMonth       = "llm_units_per_agent_month"
	LimitLLMUnitsPerUserDay          = "llm_units_per_user_day"
	LimitLLMUnitsPerUserWeek         = "llm_units_per_user_week"
	LimitLLMUnitsPerUserMonth        = "llm_units_per_user_month"
	LimitLLMUnitsPerUserProjectDay   = "llm_units_per_user_project_day"
	LimitLLMUnitsPerUserProjectWeek  = "llm_units_per_user_project_week"
	LimitLLMUnitsPerUserProjectMonth = "llm_units_per_user_project_month"
	LimitLLMUnitsPerProjectDay       = "llm_units_per_project_day"
	LimitLLMUnitsPerProjectWeek      = "llm_units_per_project_week"
	LimitLLMUnitsPerProjectMonth     = "llm_units_per_project_month"
	LimitLLMUnitsPerGroupDay         = "llm_units_per_group_day"
	LimitLLMUnitsPerGroupWeek        = "llm_units_per_group_week"
	LimitLLMUnitsPerGroupMonth       = "llm_units_per_group_month"

	// Broker budget ledger limit definitions (ptone/scion#12807). Desktops
	// and agents on a mixed Runtime Broker are charged CPU millicores and
	// memory MiB against these two definitions, broker-scoped
	// (QuotaScopeBroker, scope_id = broker ID) with the amount in
	// UsageReservation.Reserved and a kind-prefixed resource ID
	// ("desktop:<id>" or "agent:<id>", pkg/desktop/budget.ResourceKey). The
	// capacity is configured per broker (budget.BrokerBudget), never read
	// from DefaultValue or entitlement bindings, and the names are distinct
	// from LimitMaxAgentsPerBroker so the agent reconcilers never touch
	// these rows and the legacy count-only quota is unchanged.
	LimitBrokerBudgetCPUMillis = "broker_budget_cpu_millis"
	LimitBrokerBudgetMemoryMiB = "broker_budget_memory_mib"
	// LimitResourceTypeBrokerBudget is the resource_type of both budget
	// definitions; LimitUnitCPUMillis and LimitUnitMemoryMiB their units.
	LimitResourceTypeBrokerBudget = "broker_budget"
	LimitUnitCPUMillis            = "millicores"
	LimitUnitMemoryMiB            = "mib"
)

// ReservationAggregate is the result of QuotaStore.AggregateActiveReservations:
// the number of active reservations matched and the sum of their Reserved
// amounts. Sum is 0 when Count is 0.
type ReservationAggregate struct {
	Count int64
	Sum   int64
}

// =============================================================================
// Access Constraints (AC1 — Operator Access Constraint Backend)
// =============================================================================

// AccessConstraint is a named maximum-permissions boundary. It can only
// reduce otherwise granted authority — it cannot create authority.
type AccessConstraint struct {
	ID                   string     `json:"id"`
	Name                 string     `json:"name"`
	SubjectKind          string     `json:"subjectKind"`          // "principal", "group_closure", "all_principals"
	SubjectPrincipalType *string    `json:"subjectPrincipalType"` // "user", "agent", "group" (when subjectKind=principal)
	SubjectPrincipalID   *string    `json:"subjectPrincipalId"`   // Principal ID (when subjectKind=principal)
	SubjectGroupID       *string    `json:"subjectGroupId"`       // Group ID (when subjectKind=group_closure)
	ScopeType            string     `json:"scopeType"`            // "system" or "project"
	ScopeID              string     `json:"scopeId"`              // "" for system, project ID for project
	MaximumPermissions   []string   `json:"maximumPermissions"`   // Allowlist of permission IDs
	NotBefore            *time.Time `json:"notBefore"`            // Constraint inactive before this time
	ExpiresAt            *time.Time `json:"expiresAt"`            // Constraint inactive after this time
	Disabled             bool       `json:"disabled"`             // True when deactivated by offline recovery
	Revision             int64      `json:"revision"`             // Monotonic revision counter for optimistic concurrency
	Purpose              string     `json:"purpose"`              // Human-readable description of why this constraint exists
	UpdatedBy            string     `json:"updatedBy,omitempty"`  // Principal who last modified
	CreatedBy            string     `json:"createdBy"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
}

// AccessConstraintHistory is the purpose-specific retained timeline for one
// live access constraint. It mirrors the typed access-boundary audit payload;
// it is not a generic serialized audit event.
type AccessConstraintHistory struct {
	EventID           string
	ConstraintID      string
	OccurredAt        time.Time
	Operation         string
	ActorKind         string
	ActorID           string
	CorrelationID     string
	BatchOperationID  string
	BeforeRevision    *int64
	AfterRevision     *int64
	Classification    string
	PreviewID         string
	DraftHash         string
	ImpactCountsJSON  string
	ChangedFieldsJSON string
}

// AccessConstraintListOptions defines filtering, sorting, and cursor-based
// pagination for ListAccessConstraintsFiltered.
type AccessConstraintListOptions struct {
	// Cursor-based pagination
	PageSize  int
	PageToken string // opaque cursor

	// Filters
	SubjectKind          string // "principal", "group_closure", "all_principals"
	SubjectPrincipalType string // "user", "agent", "group"
	ScopeType            string // "system", "project"
	ScopeID              string
	Status               string // derived: "active", "scheduled", "expired", "recovery_disabled"
	NameContains         string // case-insensitive search

	// Sort
	SortBy    string // "name", "created", "updated"
	SortOrder string // "asc", "desc"
}

// AccessConstraint subject kinds
const (
	ConstraintSubjectPrincipal     = "principal"
	ConstraintSubjectGroupClosure  = "group_closure"
	ConstraintSubjectAllPrincipals = "all_principals"
)

// AccessConstraint subject principal types.
// Groups are collection resources with no identity and cannot be targeted
// as individual principals — use group_closure instead. The "group" constant
// is retained solely for reading legacy rows.
const (
	ConstraintPrincipalTypeUser  = "user"
	ConstraintPrincipalTypeAgent = "agent"

	// Deprecated: ConstraintPrincipalTypeGroup is retained only for reading
	// legacy rows. New constraints must not use principal-kind subjects with
	// type "group". Legacy rows are marked Degraded and evaluated fail-closed.
	ConstraintPrincipalTypeGroup = "group"
)

// =============================================================================
// Agent delegation (.design/agent-delegation.md §18.1)
// =============================================================================

// AgentDelegationGrant is a durable record, created by an interactive user
// (the issuer), that binds one agent to a boundary, a frozen permission
// ceiling and an expiry. It confers nothing until the bound agent exchanges
// it for an AgentDelegatedCredential.
type AgentDelegationGrant struct {
	ID string
	// AgentID is the bound agent. AgentProjectID, AgentGeneration and
	// AgentStateVersion snapshot the agent row at issuance.
	AgentID           string
	AgentProjectID    string
	AgentGeneration   int
	AgentStateVersion int64
	// IssuedRunID is the agent's RunID at issuance, read under the agent row
	// lock; "" for a grant issued before the column existed or to an agent
	// not yet dispatched. A suspend that finds a newer run already started
	// keeps the grants keyed to that run (ptone/scion#6403).
	IssuedRunID string
	// IssuerUserID is the user who created the grant.
	IssuerUserID string
	// BoundaryKind is "project" or "hub"; BoundaryProjectID is set iff
	// the kind is "project".
	BoundaryKind      string
	BoundaryProjectID string
	// CeilingVersion is always >= 1; CeilingPermissionIDs are canonical
	// permission IDs.
	CeilingVersion       int
	CeilingPermissionIDs []string
	// Name, Purpose and Labels are issuer-supplied descriptive metadata.
	// They never affect a decision.
	Name    string
	Purpose string
	Labels  map[string]string
	// AllowSubdelegation, ParentGrantID and Depth are always false, "" and
	// 0 in v1.
	AllowSubdelegation      bool
	ParentGrantID           string
	Depth                   int
	MaxCredentialTTLSeconds int
	ExpiresAt               time.Time
	Created                 time.Time
	LastExchangedAt         *time.Time
	RevokedAt               *time.Time
	RevokedBy               string
	RevokeReason            string
	IssuanceAuditID         string
	RevocationAuditID       string
}

// AgentDelegatedCredential is a short-lived opaque bearer produced by
// exchanging one AgentDelegationGrant. Only KeyHash (the SHA-256 of the
// bearer) is stored; Prefix is the fixed credential marker.
type AgentDelegatedCredential struct {
	ID                        string
	GrantID                   string
	AgentID                   string
	KeyHash                   string
	Prefix                    string
	Audience                  string
	CeilingPermissionIDs      []string
	ExchangeAgentCredentialID string
	IssuedAt                  time.Time
	ExpiresAt                 time.Time
	RevokedAt                 *time.Time
	RevokeReason              string
	LastSeenAt                *time.Time
}

// ManagedByApp is the managed_by marker for rows owned by a bound Scion Application.
const ManagedByApp = "app"

// AppSourceKind values for ProjectAppBinding.SourceKind.
const (
	AppSourceKindSCM    = "scm"
	AppSourceKindUpload = "upload"
	AppSourceKindLocal  = "local"
)

// AppApplyState values for ProjectAppBinding.ApplyState.
const (
	AppApplyStateOK       = "ok"
	AppApplyStateApplying = "applying"
	AppApplyStateFailed   = "failed"
)

// AppSnapshot records metadata for an immutable, content-addressed Scion
// Application snapshot in Hub blob storage (ptone/scion#11027).
type AppSnapshot struct {
	Digest       string    `json:"digest"`
	Name         string    `json:"name"`
	Version      string    `json:"version,omitempty"`
	MountName    string    `json:"mountName"`
	TotalBytes   int64     `json:"totalBytes"`
	FileCount    int       `json:"fileCount"`
	HasBinaries  bool      `json:"hasBinaries"`
	SourceURL    string    `json:"sourceUrl,omitempty"`
	SourceCommit string    `json:"sourceCommit,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

// AppBindingHistoryEntry records one previous snapshot in a project app binding's history.
type AppBindingHistoryEntry struct {
	Digest  string    `json:"digest"`
	Commit  string    `json:"commit,omitempty"`
	Ref     string    `json:"ref,omitempty"`
	Version string    `json:"version,omitempty"`
	At      time.Time `json:"at"`
	By      string    `json:"by,omitempty"`
}

// ProjectAppBinding binds a project to one Scion Application at a pinned commit
// and snapshot digest (ptone/scion#11027).
type ProjectAppBinding struct {
	ID             string                   `json:"id"`
	ProjectID      string                   `json:"projectId"`
	SourceKind     string                   `json:"sourceKind"`
	SourceURL      string                   `json:"sourceUrl,omitempty"`
	Ref            string                   `json:"ref,omitempty"`
	Commit         string                   `json:"commit,omitempty"`
	Digest         string                   `json:"digest"`
	Name           string                   `json:"name"`
	Version        string                   `json:"version,omitempty"`
	MountName      string                   `json:"mountName"`
	PathOnPATH     bool                     `json:"pathOnPath"`
	DefaultsDigest string                   `json:"defaultsDigest,omitempty"`
	ApplyState     string                   `json:"applyState"`
	History        []AppBindingHistoryEntry `json:"history,omitempty"`
	Revision       int64                    `json:"revision"`
	CreatedAt      time.Time                `json:"createdAt"`
	UpdatedAt      time.Time                `json:"updatedAt"`
	UpdatedBy      string                   `json:"updatedBy,omitempty"`
}

// ErrAgentDelegationGrantInvalid is returned for an agent delegation grant
// whose boundary or ceiling is malformed.
var ErrAgentDelegationGrantInvalid = errors.New("invalid agent delegation grant")

// Validate checks the structural invariants every stored grant holds: a
// well-formed boundary (permissions.ValidBoundary), a ceiling version of at
// least 1 with at least one permission, and the v1 subdelegation shape (no
// subdelegation, no parent, depth 0).
func (g *AgentDelegationGrant) Validate() error {
	if g == nil {
		return fmt.Errorf("%w: missing grant", ErrAgentDelegationGrantInvalid)
	}
	if !permissions.ValidBoundary(permissions.BoundaryKind(g.BoundaryKind), g.BoundaryProjectID) {
		return fmt.Errorf("%w: boundary", ErrAgentDelegationGrantInvalid)
	}
	if g.CeilingVersion < 1 || len(g.CeilingPermissionIDs) == 0 {
		return fmt.Errorf("%w: ceiling", ErrAgentDelegationGrantInvalid)
	}
	if g.AllowSubdelegation || g.ParentGrantID != "" || g.Depth != 0 {
		return fmt.Errorf("%w: subdelegation", ErrAgentDelegationGrantInvalid)
	}
	return nil
}
