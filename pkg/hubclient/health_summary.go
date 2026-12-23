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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// healthSummaryPath is the admin health summary endpoint behind the
// health dashboard.
const healthSummaryPath = "/api/v1/admin/health/summary"

// HealthSummary is the response of GET /api/v1/admin/health/summary: the
// hub's composite health, with the overall status and the ranked "Needs
// attention" list computed by the hub. It mirrors the hub's wire JSON;
// the hub owns the meaning of every field, and clients render it without
// re-deriving status or attention.
//
// The route needs the hub.health.read permission and a user identity (an
// interactive session or a hub-boundary access token holding
// hub_health:read). Other callers get 403. A hub instance that cannot read
// its database answers 503 with a fixed message.
type HealthSummary struct {
	// Status is healthy, degraded or unhealthy.
	Status      string    `json:"status"`
	GeneratedAt time.Time `json:"generated_at"`
	// Attention is the ranked "Needs attention" list.
	Attention []HealthAttentionItem `json:"attention"`
	Hub       HealthSummaryHub      `json:"hub"`
	Brokers   HealthSummaryBrokers  `json:"runtime_brokers"`
	// Agents is nil when the hub could not read the agent aggregate.
	Agents *HealthSummaryAgents `json:"agents"`
	// Dispatch is nil when the hub could not count dispatch health.
	Dispatch *HealthSummaryDispatch `json:"dispatch"`
	// Integrations is empty unless IntegrationsDetail is true.
	Integrations       []HealthSummaryIntegration     `json:"integrations"`
	IntegrationsDetail bool                           `json:"integrations_detail"`
	IntegrationCounts  HealthSummaryIntegrationCounts `json:"integration_counts"`
	// ServiceAccountCheck is set only while the service account assignment
	// check cannot run on a live hub instance.
	ServiceAccountCheck *HealthSummarySACheck `json:"service_account_check,omitempty"`
	// HubInstances is nil when the hub-instance registry could not be read.
	HubInstances *HealthSummaryHubInstances `json:"hub_instances"`
	Links        *HealthSummaryLinks        `json:"links,omitempty"`
	// Schedules lists the failing schedules the caller may read; nil when
	// the hub could not list them.
	Schedules *HealthSummarySchedules `json:"schedules"`
	// Triggers lists failing and hub-paused triggers the caller may read
	// when hub.triggers is enabled; nil when the experiment is off.
	Triggers *HealthSummaryTriggers `json:"triggers,omitempty"`
	// ReadinessStreaks lists active running agents with repeated not_ready
	// delivery failures the caller may read; nil when the hub could not list
	// them or predates readiness streak reporting.
	ReadinessStreaks *HealthSummaryReadinessStreaks `json:"readiness_streaks"`
	// AgentVersionSkew lists active running agents whose reported image or
	// sciontool build mismatches the hub or broker version when
	// hub.agent_version_skew_visibility is enabled; nil when the experiment
	// is off or the hub predates version-skew visibility.
	AgentVersionSkew *HealthSummaryAgentVersionSkew `json:"agent_version_skew,omitempty"`

	// AgentAuthority lists running agents that lost authority (orphaned or
	// revoked) among agents the caller may read.
	AgentAuthority *HealthSummaryAgentAuthority `json:"agent_authority,omitempty"`

	// Raw is the response body exactly as the hub sent it, so callers can
	// pass the summary through without dropping fields this client does
	// not model.
	Raw json.RawMessage `json:"-"`
}

// HealthAttentionBrokerVersionMismatch is the attention item kind for an
// online runtime broker whose version differs from the hub's. It mirrors
// hub.HealthAttentionBrokerVersionMismatch. Kind is an open string: a
// client treats a kind it does not know as a plain item and shows its
// Message.
const HealthAttentionBrokerVersionMismatch = "broker_version_mismatch"

// HealthAttentionBrokerVersionUnknown is the attention item kind for an
// online runtime broker that reports no usable version while the hub has a
// single known version. It mirrors hub.HealthAttentionBrokerVersionUnknown.
const HealthAttentionBrokerVersionUnknown = "broker_version_unknown"

// HealthAttentionIntegrationVersionIncompatible is the attention item kind for
// a live-reported broker plugin whose MinScionVersion exceeds the hub's
// version. It mirrors hub.HealthAttentionIntegrationVersionIncompatible.
const HealthAttentionIntegrationVersionIncompatible = "integration_version_incompatible"

// HealthAttentionAgentReadiness is the attention item kind for an active
// running agent with repeated consecutive not_ready delivery failures.
// It mirrors hub.HealthAttentionAgentReadiness.
const HealthAttentionAgentReadiness = "agent_readiness"

// HealthAttentionAgentImageSkew is the attention item kind for an active
// running agent whose reported image or sciontool build differs from the
// expected hub or broker build. It mirrors hub.HealthAttentionAgentImageSkew.
const HealthAttentionAgentImageSkew = "agent_image_version_mismatch"

// HealthAttentionItem is one entry of the "Needs attention" list.
type HealthAttentionItem struct {
	// Severity is critical or warning.
	Severity string                 `json:"severity"`
	Kind     string                 `json:"kind"`
	Subject  HealthAttentionSubject `json:"subject"`
	// Message is a fixed sentence composed by the hub.
	Message string `json:"message"`
}

// HealthAttentionSubject is what an attention item is about.
type HealthAttentionSubject struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
}

// HealthSummaryHub is the hub fleet section of the health summary.
type HealthSummaryHub struct {
	Status           string `json:"status"`
	InstanceID       string `json:"instance_id"`
	Version          string `json:"version"`
	ConnectedBrokers int    `json:"connected_brokers"`
	ActiveAgents     int    `json:"active_agents"`
	Projects         int    `json:"projects"`
	// Instances is nil when the registry could not be read.
	Instances                       *HealthSummaryHubFleet  `json:"instances"`
	UnhealthyChecks                 []HealthSummaryHubCheck `json:"unhealthy_checks"`
	TestIdentitiesEnabled           bool                    `json:"test_identities_enabled"`
	TestAdminIdentitiesEnabled      bool                    `json:"test_admin_identities_enabled"`
	TestSuperAdminIdentitiesEnabled bool                    `json:"test_super_admin_identities_enabled"`
	// LiveTestAdminIdentities is nil when the count could not be read.
	LiveTestAdminIdentities        *int `json:"live_test_admin_identities"`
	TestIdentityWebSessionsEnabled bool `json:"test_identity_web_sessions_enabled"`
	// TestIdentityWebSessionsUnavailableReason names why test identity web
	// sessions are unavailable while the member tier is on, or "".
	TestIdentityWebSessionsUnavailableReason string `json:"test_identity_web_sessions_unavailable_reason"`
	// TestAdminWebSessionsEnabled is true when admin-kind test identities
	// may hold web sessions on the hub (phase WS4).
	TestAdminWebSessionsEnabled bool `json:"test_admin_web_sessions_enabled"`
	// TestMode is the hub's resolved --test-mode level (off, member, admin
	// or super-admin); empty from a hub that predates --test-mode.
	TestMode string `json:"test_mode"`
	// TestModePreconditions names the preconditions that admitted
	// TestMode; empty when the level is off.
	TestModePreconditions []string `json:"test_mode_preconditions"`
	// Storage describes the active object storage backend of the serving
	// hub instance; nil when unconfigured or omitted by an older hub.
	Storage *HealthSummaryStorage `json:"storage,omitempty"`
}

// HealthSummaryStorage describes the active object storage backend of the
// serving hub instance.
type HealthSummaryStorage struct {
	Provider string `json:"provider"`
	Bucket   string `json:"bucket,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
}

// HealthSummaryHubFleet counts the live hub instances by status.
type HealthSummaryHubFleet struct {
	Live      int `json:"live"`
	Healthy   int `json:"healthy"`
	Degraded  int `json:"degraded"`
	Unhealthy int `json:"unhealthy"`
}

// HealthSummaryHubCheck is one non-healthy check of one live hub instance.
type HealthSummaryHubCheck struct {
	InstanceID    string `json:"instance_id"`
	InstanceLabel string `json:"instance_label"`
	Name          string `json:"name"`
	Value         string `json:"value"`
}

// HealthSummaryBrokers is the runtime broker section of the health summary.
type HealthSummaryBrokers struct {
	Items       []HealthSummaryBroker `json:"items"`
	Total       int                   `json:"total"`
	Truncated   bool                  `json:"truncated"`
	NotReported bool                  `json:"not_reported,omitempty"`
}

// HealthSummaryBroker is one runtime broker in the health summary.
type HealthSummaryBroker struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// HostOS is the broker's self-reported host operating system (runtime.GOOS),
	// normalised to a bounded lowercase ASCII token. Compatibility metadata only.
	HostOS string `json:"host_os,omitempty"`
	// VersionStatus compares Version with hub.version: match, mismatch or
	// unknown.
	VersionStatus string `json:"version_status"`
	// Status is broker liveness: online, offline or degraded.
	Status           string               `json:"status"`
	LastHeartbeat    *time.Time           `json:"last_heartbeat"`
	Runtime          *HealthBrokerRuntime `json:"runtime"`
	WorkspaceStorage *HealthBrokerStorage `json:"workspace_storage"`
	// Health is the broker's last self-reported health; nil when the
	// broker never reported it.
	Health *HealthBrokerSelf  `json:"health"`
	Agents HealthBrokerAgents `json:"agents"`
	// HostIdentity is a co-located broker's host identity state; nil while
	// unobserved.
	HostIdentity *HealthBrokerHostIdentity `json:"host_identity,omitempty"`
}

// HealthBrokerHostIdentity is a runtime broker's host identity state (for
// example match, mismatch or pinned_absent).
type HealthBrokerHostIdentity struct {
	State string `json:"state"`
}

// HealthBrokerSelf is a runtime broker's self-reported health.
type HealthBrokerSelf struct {
	Status string            `json:"status"`
	Checks map[string]string `json:"checks"`
}

// HealthBrokerAgents holds per-broker agent counts.
type HealthBrokerAgents struct {
	Running   int `json:"running"`
	Attention int `json:"attention"`
}

// HealthBrokerRuntime is the runtime a broker places agents on by default.
type HealthBrokerRuntime struct {
	Type    string `json:"type"`
	Profile string `json:"profile"`
}

// HealthBrokerStorage is a broker's reported workspace storage.
type HealthBrokerStorage struct {
	Backend    string `json:"backend"`
	NFSHealthy *bool  `json:"nfs_healthy,omitempty"`
	// LayoutMismatch lists how the broker's storage layout disagrees with
	// the hub's; the hub refuses shared-mode dispatches to such a broker.
	LayoutMismatch []string `json:"layout_mismatch,omitempty"`
}

// HealthSummaryAgents is the agents section of the health summary.
type HealthSummaryAgents struct {
	Total      int                `json:"total"`
	Active     int                `json:"active"`
	Errored    int                `json:"errored"`
	Considered int                `json:"considered"`
	ByPhase    []HealthPhaseCount `json:"by_phase"`
	Problems   []HealthAgentGroup `json:"problems"`
}

// HealthPhaseCount is the number of agents in one phase.
type HealthPhaseCount struct {
	Phase string `json:"phase"`
	Count int    `json:"count"`
}

// HealthAgentGroup is one kind of agent problem (errored, crashed or
// offline). Count is the true total; Items is capped by the hub.
type HealthAgentGroup struct {
	Kind  string           `json:"kind"`
	Count int              `json:"count"`
	Items []HealthAgentRef `json:"items"`
}

// HealthAgentRef identifies one agent in a problem group.
type HealthAgentRef struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ProjectID   string `json:"project_id"`
	ProjectSlug string `json:"project_slug"`
	BrokerID    string `json:"broker_id"`
}

// HealthSummaryDispatch holds dispatch pipeline counters.
type HealthSummaryDispatch struct {
	StuckMessages          int `json:"stuck_messages"`
	StuckBrokerDispatch    int `json:"stuck_broker_dispatch"`
	FailedBrokerDispatch1h int `json:"failed_broker_dispatch_1h"`
}

// HealthSummaryIntegration is one chat or messaging integration.
type HealthSummaryIntegration struct {
	Name            string     `json:"name"`
	Platform        string     `json:"platform"`
	Health          string     `json:"health"`
	Connected       bool       `json:"connected"`
	Version         string     `json:"version"`
	MinScionVersion string     `json:"min_scion_version,omitempty"`
	VersionStatus   string     `json:"version_status,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	ManagedBy       []string   `json:"managed_by,omitempty"`
	ReportedAt      *time.Time `json:"reported_at,omitempty"`
}

// HealthSummaryIntegrationCounts aggregates the integrations by health.
type HealthSummaryIntegrationCounts struct {
	Total     int `json:"total"`
	Healthy   int `json:"healthy"`
	Degraded  int `json:"degraded"`
	Unhealthy int `json:"unhealthy"`
	Unknown   int `json:"unknown"`
}

// HealthSummarySACheck reports that the service account assignment check
// cannot run on at least one live hub instance.
type HealthSummarySACheck struct {
	Status    string   `json:"status"`
	Cause     string   `json:"cause"`
	Remedy    string   `json:"remedy"`
	DocsURL   string   `json:"docs_url"`
	Instances []string `json:"instances"`
}

// HealthSummaryHubInstances lists the hub instances seen in the last hour.
type HealthSummaryHubInstances struct {
	AsOf      time.Time           `json:"as_of"`
	Items     []HealthHubInstance `json:"items"`
	Live      int                 `json:"live"`
	Total     int                 `json:"total"`
	Truncated bool                `json:"truncated"`
}

// HealthHubInstance is one hub instance (process).
type HealthHubInstance struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Version string `json:"version"`
	// State is live, stale or stopped.
	State                 string                         `json:"state"`
	Serving               bool                           `json:"serving"`
	StartedAt             time.Time                      `json:"started_at"`
	LastSeen              time.Time                      `json:"last_seen"`
	StoppedAt             *time.Time                     `json:"stopped_at"`
	Status                string                         `json:"status"`
	Checks                map[string]string              `json:"checks"`
	Database              *HealthHubInstanceDB           `json:"database"`
	IntegrationCounts     HealthSummaryIntegrationCounts `json:"integration_counts"`
	IntegrationsTruncated bool                           `json:"integrations_truncated,omitempty"`
	Integrations          []HealthHubInstanceIntegration `json:"integrations,omitempty"`
}

// HealthHubInstanceIntegration is one integration as one hub instance
// reported it.
type HealthHubInstanceIntegration struct {
	Name            string `json:"name"`
	Health          string `json:"health"`
	Connected       bool   `json:"connected"`
	Version         string `json:"version"`
	MinScionVersion string `json:"min_scion_version,omitempty"`
}

// HealthHubInstanceDB is one hub instance's database connection pool.
type HealthHubInstanceDB struct {
	PoolActive         int   `json:"pool_active"`
	PoolIdle           int   `json:"pool_idle"`
	PoolMax            int   `json:"pool_max"`
	PoolWaitCountTotal int64 `json:"pool_wait_count_total"`
}

// HealthSummarySchedules is the schedules section: active schedules whose
// last run failed, limited to projects where the caller holds
// scheduled_event.read.
type HealthSummarySchedules struct {
	Failing []HealthFailingSchedule `json:"failing"`
	// Total is a lower bound when ScanLimited is true.
	Total       int  `json:"total"`
	Truncated   bool `json:"truncated"`
	ScanLimited bool `json:"scan_limited"`
	// Paused lists schedules the hub paused itself, with their reason.
	// A schedule a user paused is not listed. Nil from an older hub.
	Paused []HealthPausedSchedule `json:"paused"`
	// PausedUnavailable is true when the hub could not list them; the
	// failing list is still reported.
	PausedUnavailable bool `json:"paused_unavailable"`
	// PausedTotal is a lower bound when PausedScanLimited is true.
	PausedTotal       int  `json:"paused_total"`
	PausedTruncated   bool `json:"paused_truncated"`
	PausedScanLimited bool `json:"paused_scan_limited"`
}

// HealthPausedSchedule is one schedule the hub paused, with its reason.
type HealthPausedSchedule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ProjectID   string `json:"project_id"`
	ProjectSlug string `json:"project_slug"`
	EventType   string `json:"event_type"`
	Target      string `json:"target"`
	// Reason is "creator_deleted", "cron_zone_unsupported" or "other";
	// a newer hub may add values.
	Reason    string     `json:"reason"`
	UpdatedAt *time.Time `json:"updated_at"`
}

// HealthFailingSchedule is one active schedule whose last run failed.
type HealthFailingSchedule struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	ProjectID     string     `json:"project_id"`
	ProjectSlug   string     `json:"project_slug"`
	EventType     string     `json:"event_type"`
	Target        string     `json:"target"`
	RunCount      int        `json:"run_count"`
	ErrorCount    int        `json:"error_count"`
	LastFailureAt *time.Time `json:"last_failure_at"`
	// LastError is stored error text, capped by the hub.
	LastError string `json:"last_error"`
}

// HealthSummaryLinks holds operator-configured Health page links.
type HealthSummaryLinks struct {
	MonitoringDashboard string `json:"monitoring_dashboard,omitempty"`
}

// HealthSummaryTriggers is the triggers section of the health summary: active
// triggers whose last fire failed or was refused, and triggers the hub paused
// itself with their normalized reason codes. Present when hub.triggers is on.
type HealthSummaryTriggers struct {
	Unavailable       bool                   `json:"unavailable,omitempty"`
	Failing           []HealthFailingTrigger `json:"failing"`
	Total             int                    `json:"total"`
	Truncated         bool                   `json:"truncated"`
	ScanLimited       bool                   `json:"scan_limited"`
	Paused            []HealthPausedTrigger  `json:"paused"`
	PausedByReason    map[string]int         `json:"paused_by_reason"`
	PausedUnavailable bool                   `json:"paused_unavailable"`
	PausedTotal       int                    `json:"paused_total"`
	PausedTruncated   bool                   `json:"paused_truncated"`
	PausedScanLimited bool                   `json:"paused_scan_limited"`
}

// HealthFailingTrigger is one active trigger whose last fire failed or was refused.
type HealthFailingTrigger struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	ProjectID      string     `json:"project_id"`
	ProjectSlug    string     `json:"project_slug"`
	SourceKind     string     `json:"source_kind"`
	ActionType     string     `json:"action_type"`
	LastFireStatus string     `json:"last_fire_status"`
	FireCount      int        `json:"fire_count"`
	ErrorCount     int        `json:"error_count"`
	LastFailureAt  *time.Time `json:"last_failure_at"`
	LastError      string     `json:"last_error"`
}

// HealthPausedTrigger is one trigger the hub paused itself, with its reason.
type HealthPausedTrigger struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	ProjectID   string     `json:"project_id"`
	ProjectSlug string     `json:"project_slug"`
	SourceKind  string     `json:"source_kind"`
	ActionType  string     `json:"action_type"`
	Reason      string     `json:"reason"`
	UpdatedAt   *time.Time `json:"updated_at"`
}

// HealthSummaryReadinessStreaks is the readiness streaks section: active
// running agents with repeated not_ready delivery failures visible to the
// caller.
type HealthSummaryReadinessStreaks struct {
	Threshold   int                     `json:"threshold"`
	Items       []HealthReadinessStreak `json:"items"`
	Total       int                     `json:"total"`
	Truncated   bool                    `json:"truncated"`
	ScanLimited bool                    `json:"scan_limited"`
}

// HealthReadinessStreak is one active running agent with repeated not_ready
// delivery failures.
type HealthReadinessStreak struct {
	AgentID        string     `json:"agent_id"`
	AgentName      string     `json:"agent_name"`
	AgentSlug      string     `json:"agent_slug"`
	ProjectID      string     `json:"project_id"`
	ProjectSlug    string     `json:"project_slug"`
	Consecutive    int        `json:"consecutive"`
	LastReason     string     `json:"last_reason"`
	LastReasonHint string     `json:"last_reason_hint,omitempty"`
	FirstFailureAt *time.Time `json:"first_failure_at"`
	LastFailureAt  *time.Time `json:"last_failure_at"`
	Remedy         string     `json:"remedy"`
}

// HealthSummaryAgentVersionSkew is the caller-scoped agent version skew
// section of the health summary: active running agents whose reported image
// or sciontool build differs from the expected hub or broker build.
type HealthSummaryAgentVersionSkew struct {
	Unavailable bool                     `json:"unavailable,omitempty"`
	Items       []HealthAgentVersionSkew `json:"items"`
	Total       int                      `json:"total"`
	Truncated   bool                     `json:"truncated"`
	ScanLimited bool                     `json:"scan_limited"`
}

// HealthAgentVersionSkew is one active running agent whose reported runtime
// build differs from the expected build.
type HealthAgentVersionSkew struct {
	AgentID          string   `json:"agent_id"`
	AgentName        string   `json:"agent_name"`
	AgentSlug        string   `json:"agent_slug"`
	ProjectID        string   `json:"project_id"`
	ProjectSlug      string   `json:"project_slug"`
	BrokerID         string   `json:"broker_id,omitempty"`
	ExpectedVersion  string   `json:"expected_version"`
	ExpectedSource   string   `json:"expected_source"`
	ImageVersion     string   `json:"image_version,omitempty"`
	ImageRevision    string   `json:"image_revision,omitempty"`
	SciontoolVersion string   `json:"sciontool_version,omitempty"`
	MismatchedFields []string `json:"mismatched_fields"`
}

// HealthSummaryAgentAuthority is the caller-scoped agent authority section
// of the health summary: running agents whose delegation chain is broken.
type HealthSummaryAgentAuthority struct {
	Unavailable bool                   `json:"unavailable,omitempty"`
	Items       []HealthAgentAuthority `json:"items"`
	Total       int                    `json:"total"`
	Truncated   bool                   `json:"truncated"`
	ScanLimited bool                   `json:"scan_limited"`
}

// HealthAgentAuthority is one running agent that lost authority. The
// ancestor fields are set only when the caller may read the ancestor.
type HealthAgentAuthority struct {
	AgentID         string `json:"agent_id"`
	AgentName       string `json:"agent_name"`
	AgentSlug       string `json:"agent_slug"`
	ProjectID       string `json:"project_id"`
	ProjectSlug     string `json:"project_slug"`
	State           string `json:"state"`
	Cause           string `json:"cause,omitempty"`
	AncestorKind    string `json:"ancestor_kind,omitempty"`
	AncestorID      string `json:"ancestor_id,omitempty"`
	AncestorSlug    string `json:"ancestor_slug,omitempty"`
	AncestorDeleted bool   `json:"ancestor_deleted,omitempty"`
}

// HealthSummary fetches GET /api/v1/admin/health/summary. A 403 (caller
// lacks hub.health.read or is not a user identity) and a 503 (the serving
// hub instance cannot read its database) are returned as *apiclient.APIError,
// so callers can tell them apart by status code.
func (c *client) HealthSummary(ctx context.Context) (*HealthSummary, error) {
	resp, err := c.get(ctx, healthSummaryPath, nil)
	if err != nil {
		return nil, err
	}
	raw, err := apiclient.DecodeRequired[json.RawMessage](resp)
	if err != nil {
		return nil, err
	}
	// A JSON null body decodes without error but carries no summary.
	if raw == nil || bytes.Equal(bytes.TrimSpace(*raw), []byte("null")) {
		return nil, errors.New("empty or null health summary response")
	}
	var summary HealthSummary
	if err := json.Unmarshal(*raw, &summary); err != nil {
		return nil, fmt.Errorf("failed to decode health summary: %w", err)
	}
	summary.Raw = *raw
	return &summary, nil
}
