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

package hubclient

import (
	"encoding/json"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// Agent represents an agent from the Hub API.
type Agent struct {
	ID                  string                    `json:"id"`          // Hub UUID (database primary key)
	Slug                string                    `json:"slug"`        // URL-safe slug identifier (unique per project)
	ContainerID         string                    `json:"containerId"` // Runtime container ID (ephemeral)
	Name                string                    `json:"name"`
	Template            string                    `json:"template,omitempty"`
	HarnessConfig       string                    `json:"harnessConfig,omitempty"`
	HarnessAuth         string                    `json:"harnessAuth,omitempty"`
	ProjectID           string                    `json:"projectId,omitempty"`
	Project             string                    `json:"project,omitempty"`
	ProjectSlug         string                    `json:"projectSlug,omitempty"`
	Labels              map[string]string         `json:"labels,omitempty"`
	Annotations         map[string]string         `json:"annotations,omitempty"`
	Phase               string                    `json:"phase,omitempty"`    // Lifecycle phase (created, provisioning, running, stopped, error)
	Activity            string                    `json:"activity,omitempty"` // Runtime activity (working, thinking, executing, waiting_for_input, completed)
	Status              string                    `json:"status"`             // Legacy/fallback status field
	ConnectionState     string                    `json:"connectionState,omitempty"`
	ContainerStatus     string                    `json:"containerStatus,omitempty"`
	RuntimeState        string                    `json:"runtimeState,omitempty"`
	Image               string                    `json:"image,omitempty"`
	ReportedRuntime     *api.AgentReportedRuntime `json:"reportedRuntime,omitempty"`
	ReportedImageDigest string                    `json:"reportedImageDigest,omitempty"`
	StartupWarnings     []string                  `json:"startupWarnings,omitempty"`
	Generation          int                       `json:"generation,omitempty"`
	Detached            bool                      `json:"detached,omitempty"`
	Runtime             string                    `json:"runtime,omitempty"`
	RuntimeBrokerID     string                    `json:"runtimeBrokerId,omitempty"`
	RuntimeBrokerName   string                    `json:"runtimeBrokerName,omitempty"`
	RuntimeBrokerType   string                    `json:"runtimeBrokerType,omitempty"`
	WebPTYEnabled       bool                      `json:"webPtyEnabled,omitempty"`
	TaskSummary         string                    `json:"taskSummary,omitempty"`
	AppliedConfig       *AgentConfig              `json:"appliedConfig,omitempty"`
	DirectConnect       *DirectConnect            `json:"directConnect,omitempty"`
	Kubernetes          *KubernetesInfo           `json:"kubernetes,omitempty"`
	Created             time.Time                 `json:"created"`
	Updated             time.Time                 `json:"updated"`
	StartedAt           time.Time                 `json:"startedAt,omitempty"`
	LastSeen            time.Time                 `json:"lastSeen,omitempty"`
	LastActivityEvent   time.Time                 `json:"lastActivityEvent,omitempty"`
	ActivitySince       *time.Time                `json:"activitySince,omitempty"`
	IdleSuspendAt       *time.Time                `json:"idleSuspendAt,omitempty"`
	LastReincarnatedAt  *time.Time                `json:"lastReincarnatedAt,omitempty"`
	DeletedAt           time.Time                 `json:"deletedAt,omitempty"`
	CreatedBy           string                    `json:"createdBy,omitempty"`
	OwnerID             string                    `json:"ownerId,omitempty"`
	// Ancestry is the ordered chain of ancestor principal IDs (users and/or
	// agents) recorded at creation time, used for transitive relationship
	// queries such as `scion list --ancestors` (ptone/scion#2146).
	Ancestry     []string `json:"ancestry,omitempty"`
	MessageMode  string   `json:"messageMode,omitempty"`
	StateVersion int64    `json:"stateVersion,omitempty"`
	ExitCode     *int     `json:"exitCode,omitempty"`
	ExitReason   string   `json:"exitReason,omitempty"`
	// SuspendReason is why a suspended agent was suspended (user, self, idle,
	// stalled, budget_exhausted); empty otherwise, or when none was recorded.
	SuspendReason string `json:"suspendReason,omitempty"`
	// SuspendPolicy controls whether the agent is exempt from automatic
	// suspension ("auto" or "never").
	SuspendPolicy string `json:"suspendPolicy,omitempty"`
	// Deletion is the hub's view of an active or failed delete of this agent
	// (design ptone/scion#2483 §2.2). It is nil when no delete is active or
	// failed.
	Deletion *DeletionInfo `json:"deletion,omitempty"`
	// Message is the Hub's human-readable status message for the agent,
	// for example the reason a launch failed.
	Message string `json:"message,omitempty"`
	// Launch describes the agent's current or most recent launch. It is
	// absent when the Hub does not report launches or the agent has none.
	Launch *AgentLaunch `json:"launch,omitempty"`
	// StalledFromActivity is the activity the agent had when the Hub marked
	// it stalled; empty when it is not stalled.
	StalledFromActivity string `json:"stalledFromActivity,omitempty"`
	// StallReason records why the agent entered stalled (for example
	// "session_start_timeout"); nil when unset.
	StallReason *string `json:"stallReason,omitempty"`
	// ProvisionedOnly is true when the agent was provisioned but not
	// started (ptone/scion#2929). Absent from Hubs that predate it (decodes
	// as false). No omitempty: re-encoding keeps an explicit false so a
	// merging consumer clears a previously seen true.
	ProvisionedOnly bool `json:"provisionedOnly"`

	// PinnedRuntimeTarget is the agent's pinned placement on a flat Runtime
	// Broker (read-only; nil for an unpinned agent).
	PinnedRuntimeTarget *api.PinnedRuntimeTarget `json:"pinnedRuntimeTarget,omitempty"`

	// Authority is the agent's authority state as the Hub computed it at
	// read: always on a single-agent Get, and on listed agents only when
	// ListAgentsOptions.IncludeAuthority is set. Nil from Hubs that predate
	// it.
	Authority *api.AgentAuthority `json:"authority,omitempty"`

	// Decisions summarizes the agent's active pending-question (decision) state
	// ("open" or "answered"): set on full-view listed agents when
	// ListAgentsOptions.IncludeDecisions is set and web.decisions is enabled.
	// Nil when the agent has no open or answered decisions or from Hubs that
	// predate it.
	Decisions *api.AgentDecisionSummary `json:"decisions,omitempty"`

	// WithheldScopes lists ceiling-optional role scopes that the agent's role
	// grants but its delegation chain ceiling currently withholds from minted
	// tokens. Read-only, set on a single-agent Get only when non-empty.
	WithheldScopes []string `json:"withheldScopes,omitempty"`

	// ResolvedHarness is the underlying harness type the Hub resolved for
	// this agent (stamped harness first, then harness-config resolution):
	// always on a single-agent Get, and on listed agents when
	// ListAgentsOptions.IncludeCapabilities is set.
	ResolvedHarness string `json:"resolvedHarness,omitempty"`

	// HarnessCapabilities describes the feature matrix of ResolvedHarness
	// (including resume support, which reflects Hub suspend eligibility and
	// allows agents that name no harness): always on a single-agent Get, and
	// on full-view listed agents when ListAgentsOptions.IncludeCapabilities
	// is set.
	HarnessCapabilities *api.HarnessAdvancedCapabilities `json:"harnessCapabilities,omitempty"`

	// TrajectoryCapture reports the effective Track 2 trajectory capture policy
	// for the agent's project and whether the Hub opt-out lock enforces it.
	// Set on single-agent Get only when experiment tokenomics.trajectory_capture
	// is enabled on the Hub.
	TrajectoryCapture *telemetrycontract.TrajectoryCapturePolicyStatus `json:"trajectory_capture,omitempty"`
}

// AgentLaunch is the Hub's view of an agent's current or most recent launch.
type AgentLaunch = api.AgentLaunch

// AgentConfig represents agent configuration.
type AgentConfig struct {
	Image             string            `json:"image,omitempty"`
	Harness           string            `json:"harness,omitempty"`
	HarnessConfig     string            `json:"harnessConfig,omitempty"`
	HarnessAuth       string            `json:"harnessAuth,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	Model             string            `json:"model,omitempty"`
	Profile           string            `json:"profile,omitempty"`
	Task              string            `json:"task,omitempty"`
	TemplateHash      string            `json:"templateHash,omitempty"`
	HarnessConfigHash string            `json:"harnessConfigHash,omitempty"`
	// GCPIdentity is the GCP identity the Hub applied to the agent. Nil when
	// the Hub recorded none or predates the field.
	GCPIdentity *GCPIdentity `json:"gcpIdentity,omitempty"`
}

// GCPIdentity is the GCP identity applied to an agent, as recorded in its
// applied config (appliedConfig.gcpIdentity).
type GCPIdentity struct {
	// MetadataMode is "block", "passthrough" or "assign".
	MetadataMode string `json:"metadataMode"`
	// ServiceAccountID is the registered service account, set for "assign".
	ServiceAccountID string `json:"serviceAccountId,omitempty"`
	// ServiceAccountEmail is the service account email, set for "assign".
	ServiceAccountEmail string `json:"serviceAccountEmail,omitempty"`
	// ProjectID is the GCP project the service account lives in. It is not
	// a Scion project ID.
	ProjectID string `json:"projectId,omitempty"`
}

// DirectConnect contains direct connection info.
type DirectConnect struct {
	Enabled bool   `json:"enabled"`
	SSHHost string `json:"sshHost,omitempty"`
	SSHPort int    `json:"sshPort,omitempty"`
	SSHUser string `json:"sshUser,omitempty"`
}

// KubernetesInfo contains K8s-specific metadata.
type KubernetesInfo struct {
	Cluster   string `json:"cluster,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	PodName   string `json:"podName,omitempty"`
	SyncedAt  string `json:"syncedAt,omitempty"`
}

// GitHubAppProjectStatus reflects the health of a project's GitHub App
// installation association.
type GitHubAppProjectStatus struct {
	State         string     `json:"state"`
	ErrorCode     string     `json:"error_code,omitempty"`
	ErrorMessage  string     `json:"error_message,omitempty"`
	LastTokenMint *time.Time `json:"last_token_mint,omitempty"`
	LastError     *time.Time `json:"last_error,omitempty"`
	LastChecked   time.Time  `json:"last_checked"`
}

// Project represents a project from the Hub API.
type Project struct {
	ID                     string                  `json:"id"`
	Name                   string                  `json:"name"`
	Slug                   string                  `json:"slug"`
	GitRemote              string                  `json:"gitRemote,omitempty"`
	DefaultRuntimeBrokerID string                  `json:"defaultRuntimeBrokerId,omitempty"`
	Created                time.Time               `json:"created"`
	Updated                time.Time               `json:"updated"`
	CreatedBy              string                  `json:"createdBy,omitempty"`
	OwnerID                string                  `json:"ownerId,omitempty"`
	Labels                 map[string]string       `json:"labels,omitempty"`
	Annotations            map[string]string       `json:"annotations,omitempty"`
	GitHubInstallationID   *int64                  `json:"githubInstallationId,omitempty"`
	GitHubAppStatus        *GitHubAppProjectStatus `json:"githubAppStatus,omitempty"`
	Providers              []ProjectProvider       `json:"providers,omitempty"`
	AgentCount             int                     `json:"agentCount,omitempty"`
	ActiveBrokerCount      int                     `json:"activeBrokerCount,omitempty"`
	ProjectType            string                  `json:"projectType,omitempty"`
}

// MarshalJSON implements custom marshaling to also emit the canonical
// "projectId" alias for "id".
func (p Project) MarshalJSON() ([]byte, error) {
	type Alias Project
	return json.Marshal(&struct {
		Alias
		ProjectID string `json:"projectId,omitempty"`
	}{
		Alias:     Alias(p),
		ProjectID: p.ID,
	})
}

// ProjectProvider represents a broker providing runtime services to a project.
type ProjectProvider struct {
	BrokerID   string    `json:"brokerId"`
	BrokerName string    `json:"brokerName"`
	Status     string    `json:"status"`
	LastSeen   time.Time `json:"lastSeen,omitempty"`
	LocalPath  string    `json:"localPath,omitempty"`
	LinkedBy   string    `json:"linkedBy,omitempty"` // User ID who performed the link
	LinkedAt   time.Time `json:"linkedAt,omitempty"` // Timestamp when the link was created

	// AgentLimit is the broker's effective max_agents_per_broker ceiling
	// (ptone/scion#2161). Unset (nil) when the hub has no quota enforcement
	// configured, no max_agents_per_broker definition exists, resolution
	// failed for this provider, or the broker is unlimited. The field is
	// never 0: a non-positive effective limit means unlimited and is
	// omitted.
	AgentLimit *int64 `json:"agentLimit,omitempty"`
	// AgentCount is the number of active max_agents_per_broker reservations
	// on this broker (ptone/scion#2161) — broker-wide, across every project
	// linked to it, and distinct from a project's own agentCount (e.g.
	// Project.AgentCount). It is exact when the broker has a limit. When the
	// broker is unlimited, reservations are only backfilled by the periodic
	// broker-quota-reconcile job, so the value may lag by up to the reconcile
	// interval. Unset (nil) when the hub has no quota enforcement configured,
	// no max_agents_per_broker definition exists, or resolution failed for
	// this provider; a broker with no agents reports 0, not unset.
	AgentCount *int64 `json:"agentCount,omitempty"`
	// AdminManaged is the broker's stored admin_managed approval flag (ptone/scion#7829).
	AdminManaged bool `json:"adminManaged,omitempty"`
	// PolicyEligible reports whether this provider broker is eligible under
	// broker_policy.admin_managed_only (true when the policy is off). Nil when
	// omitted by an older Hub that does not report this field.
	PolicyEligible *bool `json:"policyEligible,omitempty"`
	// AgentLimitSource reports which precedence step produced AgentLimit
	// (ptone/scion#2061 P2, design.md §5.9): "broker", "entitlement",
	// "hub_default", "unlimited", or "not_enforced" (Amendment A1: the P1b
	// enforcement switch is off — AgentLimit is then informational only, not
	// enforced on create). Empty when resolution didn't run or failed, the
	// same conditions that leave AgentLimit and AgentCount unset.
	AgentLimitSource string `json:"agentLimitSource,omitempty"`
}

// ProjectSettings represents project configuration settings.
//
// bucket, runtimes, harnesses and profiles are not stored at the project
// layer: GET never returns them, and a PUT that sets any of them (to a
// non-null value) is refused with 400. They are configured in server or
// Runtime Broker settings, so this type has no fields for them
// (ptone/scion#5360).
type ProjectSettings struct {
	DefaultTemplate      string `json:"defaultTemplate,omitempty"`
	DefaultHarnessConfig string `json:"defaultHarnessConfig,omitempty"`
	DefaultHarnessAuth   string `json:"defaultHarnessAuth,omitempty"`
	DefaultModel         string `json:"defaultModel,omitempty"`
	DefaultThinkingLevel *int   `json:"defaultThinkingLevel,omitempty"`
	// TemplateOverrides maps a lowercase template slug to per-template
	// defaults (harnessConfig, model, thinkingLevel) evaluated between
	// explicit request inputs and project-wide defaults. On PUT, absent/null
	// preserves the stored map; {} clears all overrides. Because this field
	// carries omitempty, nil and empty maps are omitted on encode; use
	// UpdateSettingsFields with an explicit empty map to clear it.
	TemplateOverrides      map[string]ProjectTemplateOverride `json:"templateOverrides,omitempty"`
	TelemetryEnabled       *bool                              `json:"telemetryEnabled,omitempty"`
	TrajectoryCapture      string                             `json:"trajectoryCapture,omitempty"`
	AutoExposePortsEnabled *bool                              `json:"autoExposePortsEnabled,omitempty"`

	// Default agent limits
	// DefaultMaxTurns and DefaultMaxModelCalls: nil inherits (no project
	// value), 0 is an explicit "no limit" (Unlimited) and n >= 1 a limit.
	// On the settings PUT, null clears them (ptone/scion#3925).
	DefaultMaxTurns      *int                 `json:"defaultMaxTurns,omitempty"`
	DefaultMaxModelCalls *int                 `json:"defaultMaxModelCalls,omitempty"`
	DefaultMaxDuration   string               `json:"defaultMaxDuration,omitempty"`
	DefaultResources     *ProjectResourceSpec `json:"defaultResources,omitempty"`

	// Default GCP identity for new agents
	DefaultGCPIdentityMode             string `json:"defaultGCPIdentityMode,omitempty"`             // "block", "passthrough", or "assign"
	DefaultGCPIdentityServiceAccountID string `json:"defaultGCPIdentityServiceAccountID,omitempty"` // Required when mode is "assign"
	// DefaultGCPIdentityServiceAccountIDByBroker maps a Runtime Broker ID
	// to a registered GCP service account ID. When an agent is created with
	// no explicit GCP identity on that Runtime Broker, its entry assigns
	// that service account ahead of DefaultGCPIdentityMode and
	// DefaultGCPIdentityServiceAccountID. On PUT, absent/null keeps the stored
	// map and {} clears it. Because this field carries omitempty, nil and empty
	// maps are omitted on encode; use UpdateGCPIdentityDefaults or
	// UpdateSettingsFields to clear it.
	DefaultGCPIdentityServiceAccountIDByBroker map[string]string `json:"defaultGCPIdentityServiceAccountIDByBroker,omitempty"`

	// Agent authorization
	MaxAgentRole                 string `json:"maxAgentRole,omitempty"`
	DefaultAgentRole             string `json:"defaultAgentRole,omitempty"`
	DefaultInstallationAgentRole string `json:"defaultInstallationAgentRole,omitempty"`

	// Usage / token budget policy (gated by tokenomics.token_budgets).
	// UsageUnmeasuredPolicy controls admission when an active non-zero token
	// cap applies and the agent's harness does not report live token usage
	// (unmeasured, unknown, or calls_only per usage.yaml). Valid values:
	// "" / "allow" (default — launch proceeds with coverage warning) or "deny"
	// (launch refused with 403 budget_unmeasured).
	UsageUnmeasuredPolicy string `json:"usageUnmeasuredPolicy,omitempty"`

	// Standalone System One evaluation opt-in (ptone/scion#10138, design §4.6).
	// Editable only by project owner/admin or unscoped Hub admin with human
	// credentials (agents refused).
	// SystemOneEvaluation: "" / "off" (default), "users", or "users_and_agents".
	SystemOneEvaluation string `json:"systemOneEvaluation,omitempty"`
	// SystemOneEvaluationInstances is the project's approved evaluation subset
	// (must be ⊆ system_one_allowed_instances and hub-credentialed only).
	SystemOneEvaluationInstances []string `json:"systemOneEvaluationInstances,omitempty"`
	// SystemOneEvaluationDefaultInstance is an optional default instance name
	// that must be a member of SystemOneEvaluationInstances.
	SystemOneEvaluationDefaultInstance string `json:"systemOneEvaluationDefaultInstance,omitempty"`

	// API rate limiting overrides (gated by hub.api_rate_limits, ptone/scion#302).
	// APIRateLimitRequestsPerMinute and APIRateLimitBurst: nil inherits the
	// Hub default, 0 is explicit unlimited (refused with 400
	// limit_exceeds_hub_ceiling when Hub max_project_requests_per_minute > 0),
	// and n >= 1 sets a project-specific limit. On PUT, null clears to inherit.
	APIRateLimitRequestsPerMinute *int `json:"apiRateLimitRequestsPerMinute,omitempty"`
	APIRateLimitBurst             *int `json:"apiRateLimitBurst,omitempty"`
}

// ProjectTemplateOverride holds per-template default overrides for a project.
// Empty/nil fields inherit from lower precedence tiers (project-wide default,
// template, hub, broker).
type ProjectTemplateOverride struct {
	HarnessConfig string `json:"harnessConfig,omitempty" yaml:"harnessConfig,omitempty"`
	Model         string `json:"model,omitempty" yaml:"model,omitempty"`
	ThinkingLevel *int   `json:"thinkingLevel,omitempty" yaml:"thinkingLevel,omitempty"`
}

// ProjectGCPIdentityDefaultsUpdate is a partial project settings PUT body
// that carries only the default GCP identity fields. A nil field is left out
// of the body and keeps its stored value; a pointer to "" (or to an empty
// map) is sent and clears the field. ProjectSettings cannot express this,
// because its string fields drop "" (omitempty) and a full ProjectSettings
// round trip would resend every other setting.
type ProjectGCPIdentityDefaultsUpdate struct {
	Mode                     *string            `json:"defaultGCPIdentityMode,omitempty"`
	ServiceAccountID         *string            `json:"defaultGCPIdentityServiceAccountID,omitempty"`
	ServiceAccountIDByBroker *map[string]string `json:"defaultGCPIdentityServiceAccountIDByBroker,omitempty"`
}

// ResolvedHubDefault reports whether a hub-level default exists for a project
// setting, in the GET /api/v1/projects/{id}/settings/resolved response.
//
// Tri-state, not a bool: "unknown" means presence could not be determined
// (the hub source was unreachable, or it cannot distinguish an
// explicitly-zero value from an unset one) and must NOT be read as "no".
type ResolvedHubDefault string

const (
	// ResolvedHubDefaultPresent — a hub-level default was observed.
	ResolvedHubDefaultPresent ResolvedHubDefault = "present"
	// ResolvedHubDefaultAbsent — the hub source was consulted and carries no value.
	ResolvedHubDefaultAbsent ResolvedHubDefault = "absent"
	// ResolvedHubDefaultUnknown — presence could not be honestly determined.
	ResolvedHubDefaultUnknown ResolvedHubDefault = "unknown"
)

// ResolvedProjectSetting is one key's entry in the resolved-settings response.
//
// NOTE FOR ANYONE ADDING A FIELD HERE: this type deliberately carries no
// effective value and no winning source. The endpoint named "resolved" does not
// resolve, because resolution is the resolver's job: computing an effective
// value here would be a second implementation of the precedence order, and a
// second implementation can silently drift from the real one.
//
// HubValue is the raw hub-configured value for display purposes only. It does
// NOT represent the effective value: template and harness-config layers may sit
// between the hub default and what an agent actually receives. Clients must
// treat it as an informational hint, never as a precedence statement.
//
// The hub-side mirror of this type is guarded by an exact-set assertion over
// JSON tags, so adding a field here without adding it there fails the build.
type ResolvedProjectSetting struct {
	// ProjectSet reports whether the project annotation is present at all.
	ProjectSet bool `json:"projectSet"`
	// ProjectValue is the raw annotation string, or null when unset.
	ProjectValue *string `json:"projectValue"`
	// HubDefault reports the existence of a hub default — not its rank.
	HubDefault ResolvedHubDefault `json:"hubDefault"`
	// HubValue is the raw hub-configured value when HubDefault is "present",
	// null otherwise. Informational only — not an effective value.
	HubValue any `json:"hubValue"`
	// Ceiling is the active Hub run-limit ceiling for this setting when
	// configured and enabled, null otherwise.
	Ceiling any `json:"ceiling"`
	// LockedBy reports the layer locking this setting ("hub"), or null when unlocked.
	LockedBy *string `json:"lockedBy"`
	// Effective is the enforced value when LockedBy is non-null, null otherwise.
	Effective any `json:"effective"`
	// StoredValue is the shadowed project value when LockedBy is non-null, null otherwise.
	StoredValue any `json:"storedValue"`
}

// ResolvedProjectSettings is the GET /api/v1/projects/{id}/settings/resolved
// response body.
//
// Settings is keyed by raw annotation key (e.g. "scion.io/default-model"), and
// its key set is exactly the hub's authoritative project-settings registry.
//
// A consumer that needs an effective value must resolve it itself, against
// whatever precedence ladder exists at the time it asks. See ResolvedProjectSetting.
type ResolvedProjectSettings struct {
	// Project is the existing GET /settings payload, unchanged.
	Project *ProjectSettings `json:"project"`
	// Settings is keyed by annotation key.
	Settings map[string]ResolvedProjectSetting `json:"settings"`
	// Revision is the project's optimistic concurrency settings revision.
	Revision int64 `json:"revision"`
}

// ProjectResourceSpec defines default resource requirements at the project level.
type ProjectResourceSpec struct {
	Requests *ProjectResourceList `json:"requests,omitempty"`
	Limits   *ProjectResourceList `json:"limits,omitempty"`
	Disk     string               `json:"disk,omitempty"`
}

// ProjectResourceList is a set of resource name/quantity pairs.
type ProjectResourceList struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// RuntimeBroker represents a runtime broker from the Hub API.
type RuntimeBroker struct {
	ID              string              `json:"id"`
	Name            string              `json:"name"`
	Slug            string              `json:"slug"`
	Version         string              `json:"version"`
	HostOS          string              `json:"hostOs,omitempty"`
	Status          string              `json:"status"`
	ConnectionState string              `json:"connectionState"`
	LastHeartbeat   time.Time           `json:"lastHeartbeat,omitempty"`
	Capabilities    *BrokerCapabilities `json:"capabilities,omitempty"`
	Labels          map[string]string   `json:"labels,omitempty"`
	Annotations     map[string]string   `json:"annotations,omitempty"`
	Endpoint        string              `json:"endpoint,omitempty"`
	Projects        []BrokerProjectInfo `json:"projects,omitempty"`
	AutoProvide     bool                `json:"autoProvide,omitempty"` // Automatically add as provider for new projects
	AdminManaged    bool                `json:"adminManaged,omitempty"`
	PolicyEligible  *bool               `json:"policyEligible,omitempty"`
	Created         time.Time           `json:"created"`
	Updated         time.Time           `json:"updated"`
	CreatedBy       string              `json:"createdBy,omitempty"` // User ID who registered this broker
	// RuntimeTarget is the stored descriptor of a flat Runtime Broker's
	// single runtime target; nil for a profile-based Runtime Broker.
	RuntimeTarget *api.RuntimeTargetDescriptor `json:"runtimeTarget,omitempty"`
	// RuntimeTargetPresentation is the publishable configuration a flat
	// Runtime Broker instance last reported (FC4-a): its defaults for new
	// agents, not the configuration of any agent and not a check of
	// cluster permissions. Nil for a legacy Runtime Broker or when none
	// was reported. RuntimeTargetPresentationObservedAt is when the Hub
	// last saw it ("as reported at").
	RuntimeTargetPresentation           *api.RuntimeTargetPresentation `json:"runtimeTargetPresentation,omitempty"`
	RuntimeTargetPresentationObservedAt *time.Time                     `json:"runtimeTargetPresentationObservedAt,omitempty"`
	// VersionStatus compares Version with the fleet hub version: match,
	// mismatch or unknown. Empty for a plugin record, or from an older Hub.
	VersionStatus string `json:"versionStatus,omitempty"`
	// Health is the broker's last self-reported health as the Hub stored
	// it (fixed words only, api.NormalizeBrokerHealthReport); nil when the
	// broker never reported it. Its control_channel check says whether the
	// Hub can send the broker commands.
	Health *api.BrokerHealthReport `json:"health,omitempty"`
}

// BrokerCapabilities describes runtime broker capabilities.
type BrokerCapabilities struct {
	WebPTY bool `json:"webPty"`
	Sync   bool `json:"sync"`
	Attach bool `json:"attach"`
	// Reprovision indicates the broker supports the reincarnation
	// reprovision primitive (design §3.4; store.BrokerCapabilities.Reprovision
	// and runtimebroker.BrokerCapabilities.Reprovision are its counterparts).
	Reprovision bool `json:"reprovision"`
	// AsyncLaunch indicates the broker understands the non-blocking agent
	// create path and the launch-report protocol (design t1-async-create-v11.md
	// §3.2, §7 P1b-1).
	AsyncLaunch bool `json:"asyncLaunch"`
	// AsyncStart indicates the broker can run a start or restart of an
	// existing agent as an asynchronous launch (ptone/scion#4669). Brokers
	// that implement the async start (design wave 3, D2) set it in their
	// heartbeat and registration. Mirrors store.BrokerCapabilities.AsyncStart.
	AsyncStart bool `json:"asyncStart,omitempty"`
	// EmptyPerAgentWorkspace indicates the broker can provision the
	// empty-per-agent workspace sharing mode (design #2703;
	// store.BrokerCapabilities.EmptyPerAgentWorkspace is its counterpart).
	EmptyPerAgentWorkspace bool `json:"emptyPerAgentWorkspace"`
	// EphemeralPersistence indicates the broker's runtime can run an agent
	// with persistence: ephemeral (ptone/scion#7780; Cloud Run only). The
	// hub refuses an ephemeral create on a broker without it.
	EphemeralPersistence bool `json:"ephemeralPersistence,omitempty"`
	// AgentMove indicates the broker can take part in a cross-broker agent
	// move (store.BrokerCapabilities.AgentMove is its counterpart).
	AgentMove bool `json:"agentMove"`
	// AgentMoveRecreate indicates the broker can be the target of a forced
	// move (store.BrokerCapabilities.AgentMoveRecreate is its counterpart).
	AgentMoveRecreate bool `json:"agentMoveRecreate,omitempty"`
	// AgentMoveBundle indicates the broker implements the portable
	// workspace+$HOME bundle move endpoints (precheck, export, import) and
	// WorkspaceSource="move-bundle" provision
	// (store.BrokerCapabilities.AgentMoveBundle is its counterpart).
	AgentMoveBundle bool `json:"agentMoveBundle,omitempty"`
	// AttachmentDelivery indicates the broker can receive attachment
	// deliveries (ptone/scion#4596; store.BrokerCapabilities.AttachmentDelivery
	// is its counterpart).
	AttachmentDelivery bool `json:"attachmentDelivery"`
	// HomeFiles indicates the broker writes create-time HomeFiles entries into
	// the newly provisioned agent's home directory under .scion/ before
	// starting the harness (ptone/scion#8058; store.BrokerCapabilities.HomeFiles
	// is its counterpart).
	HomeFiles bool `json:"homeFiles,omitempty"`
	// GitHubTokenInstallationOnly indicates the broker honours the
	// githubTokenInstallationOnly dispatch flag (ptone/scion#8058;
	// store.BrokerCapabilities.GitHubTokenInstallationOnly is its counterpart).
	GitHubTokenInstallationOnly bool `json:"githubTokenInstallationOnly,omitempty"`
	// HubGHCredentialRef indicates the broker populates githubCredentialRef
	// on Hub-resolved gh:// skills for broker-side GH_* PAT download lookup
	// (ptone/scion#9549; store.BrokerCapabilities.HubGHCredentialRef is its
	// counterpart).
	HubGHCredentialRef bool `json:"hubGhCredentialRef,omitempty"`
	// AppSnapshots indicates the broker can realize immutable Scion Application
	// snapshot mounts and SCION_APP_* environment variables (ptone/scion#11027).
	AppSnapshots bool `json:"appSnapshots,omitempty"`
	// ArtifactAppReferenceV1 indicates the broker implements the typed
	// POST /api/v1/agents/{agent}/app-reference endpoint and Conduit-only
	// deliver-app-reference callback for interactive artifact apps
	// (ptone/scion#12159).
	ArtifactAppReferenceV1 bool `json:"artifact_app_reference_v1,omitempty"`
	// SCMSkillProviders lists the non-GitHub SCM providers whose skill refs
	// the broker resolves directly (ptone/scion#1421;
	// store.BrokerCapabilities.SCMSkillProviders is its counterpart).
	SCMSkillProviders []string `json:"scmSkillProviders,omitempty"`
	// ReprovisionEmptyPerAgent indicates the broker's reprovision reuses an
	// empty-per-agent workspace in place
	// (store.BrokerCapabilities.ReprovisionEmptyPerAgent is its counterpart).
	ReprovisionEmptyPerAgent bool `json:"reprovisionEmptyPerAgent,omitempty"`
	// ReprovisionResetHomeRuntimes lists the runtimes on which the broker's
	// reprovision can reset an agent home completely (ptone/scion#7757;
	// store.BrokerCapabilities.ReprovisionResetHomeRuntimes is its
	// counterpart).
	ReprovisionResetHomeRuntimes []string `json:"reprovisionResetHomeRuntimes,omitempty"`
	// RestartingRuntimes lists the runtimes on which the platform may
	// restart an exited agent container (ptone/scion#7928;
	// store.BrokerCapabilities.RestartingRuntimes is its counterpart).
	RestartingRuntimes []string `json:"restartingRuntimes,omitempty"`
	// ChangedFields indicates the broker re-renders, at start, the files
	// provisioning wrote for the provision-rendered keys the hub lists in
	// the inline config's changed_fields (ptone/scion#3982;
	// store.BrokerCapabilities.ChangedFields is its counterpart).
	ChangedFields bool `json:"changedFields,omitempty"`
	// ClearedFields indicates the broker applies the inline config's
	// cleared_fields at start (ptone/scion#3906, ptone/scion#4890;
	// store.BrokerCapabilities.ClearedFields is its counterpart).
	ClearedFields bool `json:"clearedFields,omitempty"`
	// UnlimitedCountLimits indicates the broker honours an explicit
	// max_turns or max_model_calls of 0 as "no limit" over an inherited one
	// (ptone/scion#5605; store.BrokerCapabilities.UnlimitedCountLimits is
	// its counterpart).
	UnlimitedCountLimits bool `json:"unlimitedCountLimits,omitempty"`
	// LimitCeilings indicates the broker enforces Hub-supplied LimitCeilings
	// (store.BrokerCapabilities.LimitCeilings is its counterpart).
	LimitCeilings bool `json:"limitCeilings,omitempty"`
	// ResourceCeiling indicates the broker refuses a start whose resolved
	// resource request exceeds the Hub-supplied shared-budget ceiling
	// (store.BrokerCapabilities.ResourceCeiling is its counterpart;
	// ptone/scion#12807).
	ResourceCeiling bool `json:"resourceCeiling,omitempty"`
	// ClearedResourceSubfields indicates the broker applies the resources
	// sub-field entries of cleared_fields at start (ptone/scion#5676;
	// store.BrokerCapabilities.ClearedResourceSubfields is its
	// counterpart).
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
	// WITargetsV1 indicates the broker reports its Workload Identity
	// targets in every heartbeat (BrokerHeartbeat.WorkloadIdentityTargets,
	// the wi_targets_v1 capability, ptone/scion#3329 phase 5), so an empty
	// list means no workload_identity_pool is configured rather than an
	// older broker. Sent only on the heartbeat
	// (store.BrokerCapabilities.WITargetsV1 is its counterpart).
	WITargetsV1 bool `json:"wiTargetsV1,omitempty"`
	// GitSSHKey indicates the broker supports ProvisionGitSSH over dispatch
	// (store.BrokerCapabilities.GitSSHKey is its counterpart).
	GitSSHKey bool `json:"gitSshKey,omitempty"`
	// CaptureHold indicates the broker honours the captureHold delete query
	// parameter and retains agent files with 409 capture_pending when
	// unshipped trajectory capture remains (ptone/scion#10610;
	// store.BrokerCapabilities.CaptureHold is its counterpart).
	CaptureHold bool `json:"captureHold,omitempty"`
	// StartEnvGather indicates the broker supports live env-gather evaluation
	// (gatherEnv, checkEnvOnly, availableAsNeededKeys) on POST /start and
	// POST /restart (ptone/scion#6101, ptone/scion#6109;
	// store.BrokerCapabilities.StartEnvGather is its counterpart).
	StartEnvGather bool `json:"startEnvGather,omitempty"`
	// NodeImageRegistry is the broker's SCION_IMAGE_REGISTRY, the node env
	// layer of image_registry that beats every settings value for agents
	// this broker runs (ptone/scion#3916). It is a node configuration value
	// carried with the capabilities, not a feature flag; empty means none
	// (store.BrokerCapabilities.NodeImageRegistry is its counterpart).
	NodeImageRegistry string `json:"nodeImageRegistry,omitempty"`
	// SupportedWorkloads lists the workload classes this broker target
	// technically supports ("agents", "desktops"). Unspecified defaults to
	// ["agents"] (store.BrokerCapabilities.SupportedWorkloads is its
	// counterpart).
	SupportedWorkloads []string `json:"supportedWorkloads"`
	// EnabledWorkloads lists the workload classes locally opted in on this
	// broker ("agents", "desktops"). Unspecified (nil) defaults to ["agents"];
	// an explicit empty list enables none (store.BrokerCapabilities.EnabledWorkloads
	// is its counterpart).
	EnabledWorkloads []string `json:"enabledWorkloads"`
}

// BrokerProfile describes a runtime profile available on a broker.
type BrokerProfile struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Available bool   `json:"available"`
	Context   string `json:"context,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	// Attach reports whether this profile's runtime supports interactive
	// attach, mirroring store.BrokerProfile.Attach. A pointer: nil means
	// the field was never reported (an older broker or profile record),
	// which must be read as supported, not as an explicit false.
	Attach *bool `json:"attach,omitempty"`
	// ServiceAccountMappings and MappingsReported mirror
	// store.BrokerProfile: the GCP service accounts this profile maps to a
	// Kubernetes ServiceAccount, and whether the list was reported at all.
	ServiceAccountMappings []BrokerProfileSAMapping `json:"serviceAccountMappings,omitempty"`
	MappingsReported       bool                     `json:"mappingsReported,omitempty"`
	// The remaining report fields mirror store.BrokerProfile.
	MappingsComplete         bool       `json:"mappingsComplete,omitempty"`
	MappingsIncompleteReason string     `json:"mappingsIncompleteReason,omitempty"`
	AmbiguousGSAs            []string   `json:"ambiguousGSAs,omitempty"`
	MappingsReportedAt       *time.Time `json:"mappingsReportedAt,omitempty"`
}

// BrokerProfileSAMapping mirrors store.BrokerProfileSAMapping.
type BrokerProfileSAMapping struct {
	GSA       string `json:"gsa"`
	KSA       string `json:"ksa,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Source    string `json:"source,omitempty"`
}

// BrokerProjectInfo describes a project from a broker's perspective.
type BrokerProjectInfo struct {
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
	GitRemote   string `json:"gitRemote,omitempty"`
	AgentCount  int    `json:"agentCount"`
	LocalPath   string `json:"localPath,omitempty"`
}

// Template represents a template from the Hub API.
type Template struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
	Harness     string `json:"harness"`
	ContentHash string `json:"contentHash,omitempty"`
	Image       string `json:"image,omitempty"`
	// AgentConfig is the read-only snapshot of the template's own
	// scion-agent.yaml that the Hub derives on commit (ptone/scion#4217).
	AgentConfig   *api.ScionConfig `json:"agentConfig,omitempty"`
	Scope         string           `json:"scope"`
	ScopeID       string           `json:"scopeId,omitempty"`
	ProjectID     string           `json:"projectId,omitempty"` // Deprecated: use ScopeID
	StorageURI    string           `json:"storageUri,omitempty"`
	StorageBucket string           `json:"storageBucket,omitempty"`
	StoragePath   string           `json:"storagePath,omitempty"`
	Files         []TemplateFile   `json:"files,omitempty"`
	BaseTemplate  string           `json:"baseTemplate,omitempty"`
	SourceURL     string           `json:"sourceUrl,omitempty"`
	SourceCommit  string           `json:"sourceCommit,omitempty"`
	Locked        bool             `json:"locked,omitempty"`
	Status        string           `json:"status"`
	OwnerID       string           `json:"ownerId,omitempty"`
	CreatedBy     string           `json:"createdBy,omitempty"`
	UpdatedBy     string           `json:"updatedBy,omitempty"`
	Created       time.Time        `json:"created"`
	Updated       time.Time        `json:"updated"`
}

// TemplateFile represents a file within a template.
type TemplateFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Hash string `json:"hash"`
	Mode string `json:"mode,omitempty"`
}

// User represents a user from the Hub API.
type User struct {
	ID              string           `json:"id"`
	Email           string           `json:"email"`
	DisplayName     string           `json:"displayName"`
	AvatarURL       string           `json:"avatarUrl,omitempty"`
	Role            string           `json:"role"`
	Status          string           `json:"status"`
	PrincipalKind   string           `json:"principalKind,omitempty"`
	CredentialKind  string           `json:"credentialKind,omitempty"`
	CredentialScope string           `json:"credentialScope,omitempty"`
	HubPublicURL    string           `json:"hubPublicUrl,omitempty"`
	OAuthResource   string           `json:"oauth_resource,omitempty"`
	OAuthScopes     []string         `json:"oauth_scopes,omitempty"`
	Preferences     *UserPreferences `json:"preferences,omitempty"`
	Created         time.Time        `json:"created"`
	LastLogin       time.Time        `json:"lastLogin,omitzero"`
}

// UserPreferences holds user preferences.
type UserPreferences struct {
	DefaultTemplate string `json:"defaultTemplate,omitempty"`
	Theme           string `json:"theme,omitempty"`
	Timezone        string `json:"timezone,omitempty"`
	// PreselectRecommendedChoices makes multi-decision choices cards start
	// with recommended choices selected.
	PreselectRecommendedChoices bool `json:"preselectRecommendedChoices,omitempty"`
	// VoiceMode selects the user's preferred Voice Mode activation behavior.
	VoiceMode string `json:"voiceMode,omitempty"`
	// VoiceHotwordPhrases stores the user's bounded list of hotword phrases.
	VoiceHotwordPhrases []string `json:"voiceHotwordPhrases,omitempty"`
	// VoiceTurnDetection selects manual or auto (hands-free) turn detection.
	VoiceTurnDetection string `json:"voiceTurnDetection,omitempty"`
	// VoicePresets maps voice provider IDs to the user's preferred preset voice ID.
	VoicePresets map[string]string `json:"voicePresets,omitempty"`
}

// EnvVar represents an environment variable from the Hub API.
type EnvVar struct {
	ID            string    `json:"id"`
	Key           string    `json:"key"`
	Value         string    `json:"value"`
	Scope         string    `json:"scope"`
	ScopeID       string    `json:"scopeId"`
	Description   string    `json:"description,omitempty"`
	Sensitive     bool      `json:"sensitive,omitempty"`
	InjectionMode string    `json:"injectionMode,omitempty"`
	Secret        bool      `json:"secret,omitempty"`
	Created       time.Time `json:"created"`
	Updated       time.Time `json:"updated"`
	CreatedBy     string    `json:"createdBy,omitempty"`
}

// Secret represents secret metadata from the Hub API.
// Note: Secret values are never returned by the API.
type Secret struct {
	ID               string    `json:"id"`
	Key              string    `json:"key"`
	SecretRef        string    `json:"secretRef,omitempty"`
	SecretType       string    `json:"type"`
	Target           string    `json:"target,omitempty"`
	Scope            string    `json:"scope"`
	ScopeID          string    `json:"scopeId"`
	Description      string    `json:"description,omitempty"`
	InjectionMode    string    `json:"injectionMode,omitempty"`
	AllowProgeny     bool      `json:"allowProgeny,omitempty"`
	AllowAuthRefresh bool      `json:"allowAuthRefresh,omitempty"`
	Version          int       `json:"version"`
	Created          time.Time `json:"created"`
	Updated          time.Time `json:"updated"`
	CreatedBy        string    `json:"createdBy,omitempty"`
	UpdatedBy        string    `json:"updatedBy,omitempty"`
}

// ResolvedSecret represents a secret that has been resolved from the Hub
// and is ready for projection into an agent container.
type ResolvedSecret struct {
	Name             string    `json:"name"`                       // Secret key name
	Type             string    `json:"type"`                       // environment, variable, file
	Target           string    `json:"target"`                     // Projection target (env var name, json key, or file path)
	Value            string    `json:"value"`                      // Decrypted secret value
	Source           string    `json:"source"`                     // Scope that provided this secret (user, project, runtime_broker)
	Ref              string    `json:"ref,omitempty"`              // External secret reference (e.g., "gcpsm:projects/123/secrets/name")
	UpdatedAt        time.Time `json:"updatedAt,omitzero"`         // Hub secret last-modified timestamp
	Version          int       `json:"version,omitempty"`          // Hub secret version
	RefreshWriteback bool      `json:"refreshWriteback,omitempty"` // Layer 2 key-scoped CAS auth-refresh write-back enabled
	PreserveIfNewer  bool      `json:"preserveIfNewer,omitempty"`  // Preserve newer valid in-container file on resume
}

// HarnessConfig represents a harness config from the Hub API.
type HarnessConfig struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	Slug          string             `json:"slug"`
	DisplayName   string             `json:"displayName,omitempty"`
	Description   string             `json:"description,omitempty"`
	Harness       string             `json:"harness"`
	ContentHash   string             `json:"contentHash,omitempty"`
	Config        *HarnessConfigData `json:"config,omitempty"`
	Scope         string             `json:"scope"`
	ScopeID       string             `json:"scopeId,omitempty"`
	StorageURI    string             `json:"storageUri,omitempty"`
	StorageBucket string             `json:"storageBucket,omitempty"`
	StoragePath   string             `json:"storagePath,omitempty"`
	Files         []TemplateFile     `json:"files,omitempty"`
	SourceURL     string             `json:"sourceUrl,omitempty"`
	SourceCommit  string             `json:"sourceCommit,omitempty"`
	Locked        bool               `json:"locked,omitempty"`
	Status        string             `json:"status"`
	OwnerID       string             `json:"ownerId,omitempty"`
	CreatedBy     string             `json:"createdBy,omitempty"`
	UpdatedBy     string             `json:"updatedBy,omitempty"`
	Created       time.Time          `json:"created"`
	Updated       time.Time          `json:"updated"`
}

// CloneProjectRequest is the request body for POST /api/v1/projects/{id}/clone.
type CloneProjectRequest struct {
	Name        string `json:"name"`                  // required
	Slug        string `json:"slug,omitempty"`        // optional explicit slug override
	AsTemplate  bool   `json:"asTemplate,omitempty"`  // mark clone as template
	GitRemote   string `json:"gitRemote,omitempty"`   // override source git remote
	GitHubToken string `json:"githubToken,omitempty"` // optional personal git token for an overridden remote
}

// HarnessConfigData holds harness-specific configuration.
type HarnessConfigData struct {
	Harness                  string                           `json:"harness,omitempty"`
	Image                    string                           `json:"image,omitempty"`
	User                     string                           `json:"user,omitempty"`
	Model                    string                           `json:"model,omitempty"`
	Args                     []string                         `json:"args,omitempty"`
	Env                      map[string]string                `json:"env,omitempty"`
	AuthSelectedType         string                           `json:"authSelectedType,omitempty"`
	ModelAliases             map[string]string                `json:"modelAliases,omitempty"`
	ModelAliasThinkingLevels map[string]int                   `json:"modelAliasThinkingLevels,omitempty"`
	NoAuthBehavior           string                           `json:"noAuthBehavior,omitempty"`
	Capabilities             *api.HarnessAdvancedCapabilities `json:"capabilities,omitempty"`
	Usage                    *api.HarnessUsageCapabilities    `json:"usage,omitempty"`
}
