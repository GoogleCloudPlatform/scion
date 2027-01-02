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

package hub

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/agentauthority"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/analyticsexport"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// healthSummaryBrokerLimit caps the runtime broker rows returned by the
// health summary. The total is still reported so the dashboard can show
// that the list was truncated. A variable so tests can lower it.
var healthSummaryBrokerLimit = 100

// healthSummaryBrokerPageSize is the store page size used while listing
// runtime broker records for the health summary. A variable so tests can
// lower it.
var healthSummaryBrokerPageSize = 500

// HealthSummaryResponse is the composite health summary returned by
// GET /api/v1/admin/health/summary. It aggregates all subsystem health
// into a single response for the health dashboard.
type HealthSummaryResponse struct {
	// Status is healthy, degraded or unhealthy; see deriveHealthSummaryStatus.
	Status string `json:"status"`
	// GeneratedAt is when this hub instance built the summary (UTC).
	GeneratedAt time.Time `json:"generated_at"`
	// Attention is the ranked "Needs attention" list; never nil. See
	// deriveHealthSummaryStatus.
	Attention []HealthAttentionItem `json:"attention"`
	Hub       HealthSummaryHub      `json:"hub"`
	Brokers   HealthSummaryBrokers  `json:"runtime_brokers"`
	Agents    *HealthSummaryAgents  `json:"agents"` // nil when the agent aggregate is unavailable
	// Dispatch is nil when a dispatch store count failed.
	Dispatch *HealthSummaryDispatch `json:"dispatch"`

	// Integrations lists chat and messaging plugins; never nil. It is
	// empty unless IntegrationsDetail is true. See
	// health_summary_integrations.go.
	Integrations []HealthSummaryIntegration `json:"integrations"`
	// IntegrationsDetail is true when the caller holds
	// hub.integrations.read, so Integrations and the integration attention
	// items carry integration identity. Without it they are aggregate only.
	IntegrationsDetail bool `json:"integrations_detail"`
	// IntegrationCounts is the non-identifying aggregate of the
	// integrations, returned to every caller.
	IntegrationCounts HealthSummaryIntegrationCounts `json:"integration_counts"`

	// ServiceAccountCheck is set while the service account assignment check
	// cannot run on a live hub instance because the hub's identity lacks
	// the access it needs. Built from the registry rows.
	ServiceAccountCheck *HealthSummarySACheck `json:"service_account_check,omitempty"`
	// HubInstances lists the hub instances (processes) from the
	// hub-instance registry, read from the database only. Nil when the
	// registry could not be read ("not reported"). See
	// health_summary_hub_instances.go.
	HubInstances *HealthSummaryHubInstances `json:"hub_instances"`

	// Schedules lists the failing and hub-paused schedules the caller may
	// read; nil when they could not be listed. See
	// health_summary_schedules.go.
	Schedules *HealthSummarySchedules `json:"schedules"`

	// Triggers lists failing and hub-paused triggers the caller may read
	// when hub.triggers is enabled; omitted when the experiment is off. See
	// health_summary_triggers.go.
	Triggers *HealthSummaryTriggers `json:"triggers,omitempty"`

	// ReadinessStreaks lists active running agents with repeated not_ready
	// delivery failures the caller may read; nil when they could not be
	// listed. See health_summary_readiness.go.
	ReadinessStreaks *HealthSummaryReadinessStreaks `json:"readiness_streaks"`

	// AgentVersionSkew lists active running agents whose reported image or
	// sciontool build mismatches the fleet hub version (or their broker's
	// version) when hub.agent_version_skew_visibility is enabled; omitted
	// when the experiment is off. See pkg/hub/versionskew/health_summary.go.
	AgentVersionSkew *HealthSummaryAgentVersionSkew `json:"agent_version_skew,omitempty"`

	// AgentAuthority lists running agents that lost authority (orphaned or
	// revoked) among agents the caller may read. It is warning-only. See
	// pkg/hub/agentauthority/health_summary.go.
	AgentAuthority *HealthSummaryAgentAuthority `json:"agent_authority,omitempty"`

	// Links holds operator-configured links for the Health page. It is
	// omitted when no link is configured. The route requires
	// hub.health.read, so only those callers receive it.
	Links *HealthSummaryLinks `json:"links,omitempty"`
}

// HealthSummaryAgentVersionSkew aliases versionskew.HealthSummaryAgentVersionSkew
// for the health summary wire response.
type HealthSummaryAgentVersionSkew = versionskew.HealthSummaryAgentVersionSkew

// HealthAgentVersionSkew aliases versionskew.HealthAgentVersionSkew for one
// skewed running agent in the health summary.
type HealthAgentVersionSkew = versionskew.HealthAgentVersionSkew

// HealthSummaryAgentAuthority aliases agentauthority.HealthSummary for the
// health summary wire response.
type HealthSummaryAgentAuthority = agentauthority.HealthSummary

// HealthSummaryLinks holds the operator-configured Health page links.
type HealthSummaryLinks struct {
	// MonitoringDashboard is server.hub.monitoring_dashboard_url, an
	// absolute http(s) URL; omitted when unset.
	MonitoringDashboard string `json:"monitoring_dashboard,omitempty"`
}

// HealthSummaryHub is the hub section of the health summary. It describes
// the whole fleet of hub instances, from the hub-instance registry rows
// only (see health_summary_fleet.go), so it is the same whichever replica
// serves the request. Per-instance figures (uptime, checks, database pool)
// are in the hub_instances section.
type HealthSummaryHub struct {
	// Status is the fleet status (see fleetHubStatus): healthy, degraded or
	// unhealthy; unknown when the registry could not be read.
	Status string `json:"status"`
	// InstanceID identifies the hub instance (process) that served this
	// summary. It is the only serving-specific field of the section.
	InstanceID string `json:"instance_id"`
	// Version is the version every live instance reports, "mixed" when
	// they differ, or empty when no instance is live or the registry could
	// not be read.
	Version          string `json:"version"`
	ConnectedBrokers int    `json:"connected_brokers"`
	ActiveAgents     int    `json:"active_agents"`
	Projects         int    `json:"projects"`
	// Instances counts the live instances by status. Null when the
	// registry could not be read.
	Instances *HealthSummaryHubFleet `json:"instances"`
	// UnhealthyChecks lists every non-healthy check of every live
	// instance, each tagged with its instance: critical checks first, then
	// by check name and instance label. Never null.
	UnhealthyChecks []HealthSummaryHubCheck `json:"unhealthy_checks"`
	// TestIdentitiesEnabled is true when this hub instance runs with
	// --test-mode=member or above (hub-issued test identities). Read-only:
	// it reports the startup setting and nothing can change it at runtime.
	TestIdentitiesEnabled bool `json:"test_identities_enabled"`
	// TestAdminIdentitiesEnabled is true when this hub instance runs with
	// the test admin tier on (--test-mode=admin, validated at startup).
	// Read-only, like TestIdentitiesEnabled.
	TestAdminIdentitiesEnabled bool `json:"test_admin_identities_enabled"`
	// TestSuperAdminIdentitiesEnabled is true when the test super-admin
	// kind is on (--test-mode=super-admin, which starts only when the
	// test-admin policy classification is complete). Read-only.
	TestSuperAdminIdentitiesEnabled bool `json:"test_super_admin_identities_enabled"`
	// TestMode is the resolved --test-mode level: off, member, admin or
	// super-admin. The three booleans above are derived from it.
	TestMode string `json:"test_mode"`
	// TestModePreconditions names the preconditions that admitted
	// TestMode. Empty (never null) when the level is off.
	TestModePreconditions []string `json:"test_mode_preconditions"`
	// LiveTestAdminIdentities is the number of live admin-kind test
	// identities. Null when the count could not be read.
	LiveTestAdminIdentities *int `json:"live_test_admin_identities"`
	// TestIdentityWebSessionsEnabled is true when test identity web
	// sessions are available on this instance (ptone/scion#4240, WS1; the
	// same value as testIdentityWebSessions in GET
	// /api/v1/test-infra/status). Read-only.
	TestIdentityWebSessionsEnabled bool `json:"test_identity_web_sessions_enabled"`
	// TestIdentityWebSessionsUnavailableReason names why test identity web
	// sessions are unavailable while the member tier is on (WS2; the same
	// value as testIdentityWebSessionsUnavailableReason in GET
	// /api/v1/test-infra/status), or "" when they are available or the
	// member tier is off. Read-only.
	TestIdentityWebSessionsUnavailableReason string `json:"test_identity_web_sessions_unavailable_reason"`
	// TestAdminWebSessionsEnabled is true when admin-kind test identities
	// may hold web sessions on this instance (ptone/scion#4240, WS4; the
	// same value as testAdminWebSessions in GET /api/v1/test-infra/status).
	// Read-only.
	TestAdminWebSessionsEnabled bool `json:"test_admin_web_sessions_enabled"`
	// Storage describes the active object storage backend of the serving
	// hub instance (provider, bucket, and hub-scoped prefix). Omitted when
	// no storage backend is configured.
	Storage *HealthSummaryStorage `json:"storage,omitempty"`
}

// HealthSummaryStorage describes the active object storage backend of the
// serving hub instance. It exposes only non-secret identity fields (provider,
// bucket, prefix) and never includes credentials, local filesystem paths,
// endpoints, or signed URLs.
type HealthSummaryStorage struct {
	Provider string `json:"provider"`
	Bucket   string `json:"bucket,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
}

func activeHealthSummaryStorage(s *Server) *HealthSummaryStorage {
	stor := s.GetStorage()
	if stor == nil {
		return nil
	}
	info := &HealthSummaryStorage{
		Provider: string(stor.Provider()),
		Bucket:   stor.Bucket(),
	}
	if hubID := s.HubID(); hubID != "" {
		info.Prefix = "hubs/" + hubID + "/"
	}
	return info
}

// HealthSummaryBrokers is the runtime broker section of the health
// summary. Plugin (message-broker) records are never included.
type HealthSummaryBrokers struct {
	Items []HealthSummaryBroker `json:"items"`
	// Total is the number of runtime brokers, excluding plugin records.
	Total int `json:"total"`
	// Truncated is true when Total exceeds len(Items).
	Truncated bool `json:"truncated"`
	// NotReported is true when the runtime brokers could not be listed;
	// Items is then empty and Total zero.
	NotReported bool `json:"not_reported,omitempty"`
}

// HealthSummaryBroker contains per-broker health information.
type HealthSummaryBroker struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// HostOS is the broker's self-reported host operating system (runtime.GOOS),
	// normalised to a bounded lowercase ASCII token. Compatibility metadata only.
	HostOS string `json:"host_os,omitempty"`
	// VersionStatus compares Version with hub.version: match, mismatch or
	// unknown (no version reported, or no single hub version).
	VersionStatus string `json:"version_status"`
	// Status is broker liveness: online, offline or degraded.
	Status string `json:"status"`
	// LastHeartbeat is null when the broker has never sent a heartbeat.
	LastHeartbeat *time.Time `json:"last_heartbeat"`
	// Runtime is null when the broker reported no usable profile.
	Runtime *HealthBrokerRuntime `json:"runtime"`
	// WorkspaceStorage is null when the broker never reported it.
	WorkspaceStorage *HealthBrokerStorage `json:"workspace_storage"`
	// Health is the broker's last self-reported health, or null when the
	// broker never reported it (an older broker). It is as fresh as
	// LastHeartbeat and never changes Status. For an offline broker it is
	// the last report before the broker went offline.
	Health *HealthBrokerSelf  `json:"health"`
	Agents HealthBrokerAgents `json:"agents"`
	// HostIdentity is the host identity state of a co-located broker
	// (see hostIdentityState); omitted while unobserved. It carries no
	// account names: the broker detail shows them to callers allowed to
	// update the broker.
	HostIdentity *HealthBrokerHostIdentity `json:"host_identity,omitempty"`
}

// HealthBrokerHostIdentity is a broker's host identity state.
type HealthBrokerHostIdentity struct {
	State string `json:"state"`
}

// HealthBrokerSelf is a runtime broker's self-reported health.
type HealthBrokerSelf struct {
	// Status is healthy, degraded or unhealthy.
	Status string `json:"status"`
	// Checks maps each check the broker ran to its result, for example
	// {"runtime": "unavailable"}. Values are fixed words only (see
	// api.NormalizeBrokerHealthReport), never free text.
	Checks map[string]string `json:"checks"`
}

// HealthBrokerAgents holds per-broker agent counts.
type HealthBrokerAgents struct {
	// Running is the number of agents on the broker in phase running.
	Running int `json:"running"`
	// Attention is the number of agents on the broker needing attention:
	// phase error, or activity crashed or offline outside phase stopped.
	// Stalled agents never count.
	Attention int `json:"attention"`
}

// HealthBrokerRuntime is the runtime a broker places agents on by default.
type HealthBrokerRuntime struct {
	Type    string `json:"type"`
	Profile string `json:"profile"`
}

// HealthBrokerStorage is the workspace storage a broker reports on each
// heartbeat.
type HealthBrokerStorage struct {
	// Backend is "local" or "nfs".
	Backend string `json:"backend"`
	// NFSHealthy is set only when Backend is "nfs".
	NFSHealthy *bool `json:"nfs_healthy,omitempty"`
	// LayoutMismatch lists how the broker's reported storage layout
	// disagrees with this hub's (projectfs.Layout.DescriptorIssues), when
	// the hub's layout is shared and they disagree. The hub refuses
	// shared-mode dispatches to such a broker. The values are shown to hub
	// admins only; other readers get the differing fields by name.
	LayoutMismatch []string `json:"layout_mismatch,omitempty"`
}

// HealthSummaryAgents is the agents section of the health summary. It
// carries no stall data: stalls are routine and are not a health signal.
type HealthSummaryAgents struct {
	// Total is the number of non-deleted agents.
	Total int `json:"total"`
	// Active is Total minus agents in phase stopped, error or halted.
	Active int `json:"active"`
	// Errored is the number of agents in phase error or halted, or with activity
	// crashed, each agent once, stopped agents excluded.
	Errored int `json:"errored"`
	// Considered is the number of non-deleted agents not in phase stopped.
	// Errored never exceeds it.
	Considered int `json:"considered"`
	// ByPhase lists the phases that have agents, in lifecycle order
	// (state.Phases()); phases outside that list follow, sorted by name.
	ByPhase []HealthPhaseCount `json:"by_phase"`
	// Problems has one group per problem kind (errored, crashed, offline),
	// in that order. Empty groups are omitted.
	Problems []HealthAgentGroup `json:"problems"`
}

// HealthPhaseCount is the number of agents in one phase.
type HealthPhaseCount struct {
	Phase string `json:"phase"`
	Count int    `json:"count"`
}

// Agent problem group kinds.
const (
	HealthAgentGroupErrored = "errored" // phase error
	HealthAgentGroupCrashed = "crashed" // activity crashed, not stopped
	HealthAgentGroupOffline = "offline" // activity offline, not stopped
)

// HealthAgentGroup is one kind of agent problem.
type HealthAgentGroup struct {
	Kind string `json:"kind"`
	// Count is the true number of agents of this kind; Items is capped at
	// store.AgentHealthRefCap.
	Count int              `json:"count"`
	Items []HealthAgentRef `json:"items"`
}

// HealthAgentRef identifies one agent in a problem group.
type HealthAgentRef struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ProjectID string `json:"project_id"`
	// ProjectSlug is empty when the project could not be resolved.
	ProjectSlug string `json:"project_slug"`
	// BrokerID is empty when the agent is not placed on a broker.
	BrokerID string `json:"broker_id"`
}

// healthDispatchFailedWindow is how far back the summary counts failed
// broker dispatches (failed_broker_dispatch_1h).
const healthDispatchFailedWindow = time.Hour

// HealthSummaryDispatch contains dispatch pipeline health, counted from the
// store (messages and broker_dispatch tables), so every hub replica reports
// the same numbers. Nil in HealthSummaryResponse only when a store count
// failed ("not reported").
type HealthSummaryDispatch struct {
	// StuckMessages: agent-addressed messages still pending after
	// stuckMessageThreshold (the stuck-message sweep's count).
	StuckMessages int `json:"stuck_messages"`
	// StuckBrokerDispatch: broker dispatches in_progress with no update for
	// dispatchStuckAge (the reaper's staleness threshold).
	StuckBrokerDispatch int `json:"stuck_broker_dispatch"`
	// FailedBrokerDispatch1h: broker dispatches that reached failed within
	// healthDispatchFailedWindow.
	FailedBrokerDispatch1h int `json:"failed_broker_dispatch_1h"`
}

// handleHealthSummary handles GET /api/v1/admin/health/summary.
// Returns a composite health summary aggregating all subsystems.
// Authorization: enforced by routeGuard via hub.health.read permission.
func (s *Server) handleHealthSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()
	now := time.Now().UTC()

	// The summary is a read of the database only: no store Ping, plugin
	// call or connection pool read. Each hub instance reports its own
	// checks, pool and plugins through its registry row (see
	// hub_instance_registry.go), and the hub section is computed from
	// those rows.

	// Use aggregate queries instead of fetching full agent records.
	// This avoids deserialising up to 10 000 structs on every 30 s poll.
	// A nil section means "not reported": the dashboard must not read a
	// failed aggregate as zero agents with nothing needing attention.
	var agentsSummary *HealthSummaryAgents
	agentAgg, agentErr := s.store.AggregateAgentHealth(ctx)
	if agentErr != nil {
		slog.Error("health summary: failed to aggregate agent health", "error", agentErr)
	} else {
		summary := s.healthSummaryAgents(ctx, agentAgg)
		agentsSummary = &summary
	}

	// Hub instances, from the registry table only, read once and before
	// the runtime brokers. A failed read leaves the section nil ("not
	// reported"). The same rows give the fleet hub section, the hub version
	// each runtime broker is compared with (so it is known before the
	// broker list is capped) and the integrations section: every hub
	// instance, this one included, reports its checks and its plugins'
	// health through its own row, so the summary runs no probe of its own.
	instanceRows, storeNow, instancesErr := s.store.ListHubInstances(ctx, hubInstanceDisplayWindow)
	if instancesErr != nil {
		slog.Error("health summary: failed to list hub instances", "error", instancesErr)
	}
	hubSummary := buildHealthSummaryFleetHub(instanceRows, storeNow, instancesErr == nil)

	// One pass over the runtime broker table gives both the runtime broker
	// rows and the plugin record names for the integrations section.
	brokerList, pluginRecordNames, brokerErr := s.healthSummaryBrokers(ctx, agentAgg, hubSummary.Version)
	if brokerErr != nil {
		slog.Error("health summary: failed to list runtime brokers", "error", brokerErr)
	}

	// Dispatch section, from the store. A failed count leaves it nil ("not
	// reported") rather than reading as zero.
	dispatchSummary, dispatchErr := s.healthSummaryDispatch(ctx, now)
	if dispatchErr != nil {
		slog.Error("health summary: failed to count dispatch health", "error", dispatchErr)
	}

	var hubInstances *HealthSummaryHubInstances
	if instancesErr == nil {
		hubInstances = buildHealthSummaryHubInstances(instanceRows, storeNow, s.InstanceID())
	}
	integrations := mergeHealthSummaryIntegrations(instanceRows, storeNow, instancesErr == nil, pluginRecordNames)
	applyHealthSummaryIntegrationVersionStatus(integrations, hubSummary.Version)

	// When no store read succeeded, the serving replica cannot read the
	// database at all: answer 503 with a fixed body and no partial data.
	if agentErr != nil && brokerErr != nil && dispatchErr != nil && instancesErr != nil {
		writeHealthSummaryUnavailable(w)
		return
	}

	hubSummary.InstanceID = s.InstanceID()
	hubSummary.Storage = activeHealthSummaryStorage(s)
	hubSummary.TestIdentitiesEnabled = s.testIdentities.enabled
	hubSummary.TestAdminIdentitiesEnabled = s.testAdminTierEnabled(testAdminKindHubAdmin)
	hubSummary.TestSuperAdminIdentitiesEnabled = s.testAdminTierEnabled(testAdminKindSuperAdmin)
	hubSummary.TestMode = string(s.TestModeLevel())
	hubSummary.TestModePreconditions = s.testModePreconditions()
	hubSummary.TestIdentityWebSessionsEnabled, _ = s.testIdentityWebSessionGate()
	hubSummary.TestIdentityWebSessionsUnavailableReason = s.testIdentityWebSessionsUnavailableReason()
	hubSummary.TestAdminWebSessionsEnabled = s.testAdminWebSessionsAvailable()
	if n, err := s.liveTestAdminIdentityCount(ctx); err != nil {
		slog.Error("health summary: failed to count live test admin identities", "error", err)
	} else {
		hubSummary.LiveTestAdminIdentities = &n
	}
	stats := s.healthStats(ctx)
	hubSummary.ConnectedBrokers = stats.ConnectedBrokers
	hubSummary.ActiveAgents = stats.ActiveAgents
	hubSummary.Projects = stats.Projects

	resp := HealthSummaryResponse{
		GeneratedAt:        now,
		Hub:                hubSummary,
		Brokers:            brokerList,
		Agents:             agentsSummary,
		Dispatch:           dispatchSummary,
		Integrations:       integrations,
		IntegrationsDetail: true,
		IntegrationCounts:  healthSummaryIntegrationCounts(integrations),

		ServiceAccountCheck: healthSummarySACheck(hubInstances),
		HubInstances:        hubInstances,
		Schedules:           s.healthSummaryScheduleSection(r),
		Triggers:            s.healthSummaryTriggerSection(r),
		ReadinessStreaks:    s.healthSummaryReadinessStreakSection(r),
		AgentVersionSkew:    healthSummaryAgentVersionSkewSection(s, r, hubSummary.Version, brokerList),
		AgentAuthority:      healthSummaryAgentAuthoritySection(s, r),
		Links:               s.healthSummaryLinks(),
	}
	// The policy sees the full integration list, so the status does not
	// depend on who asks. Identity is removed afterwards for callers
	// without hub.integrations.read.
	holdAttention := messageExportHoldAttention(ctx, s, now)
	resp.Status, resp.Attention = deriveHealthSummaryStatus(&resp)
	if holdAttention != nil {
		resp.Status = worseHealthStatus(resp.Status, HealthStatusDegraded)
		resp.Attention = append(resp.Attention, *holdAttention)
	}
	if !s.healthSummaryCanReadIntegrations(r) {
		omitHealthSummaryIntegrationDetail(&resp)
	}

	writeJSON(w, http.StatusOK, resp)
}

// messageExportHoldAttention returns a doctor attention item when
// tokenomics.analytics_export is enabled and expired messages are actively
// held past retention expiry behind the message_events export cursor (or an
// uninitialized cursor) for more than 1 hour.
func messageExportHoldAttention(ctx context.Context, s *Server, now time.Time) *HealthAttentionItem {
	if !s.experimentEnabled(experiments.TokenomicsAnalyticsExport) || s.store == nil {
		return nil
	}
	s.mu.Lock()
	stream := messageAnalyticsStreamLocked(s)
	s.mu.Unlock()
	if stream == nil {
		return nil
	}
	activeCutoff := activeMessageRetentionCutoff(s, now)
	if activeCutoff.IsZero() {
		return nil
	}
	return messageExportHoldAttentionForProvider(ctx, stream, activeCutoff, s.hubID)
}

func activeMessageRetentionCutoff(s *Server, now time.Time) time.Time {
	nowUTC := now.UTC()
	var newest time.Time
	if failedDays := s.failedMessageRetentionDays(); failedDays > 0 {
		newest = nowUTC.AddDate(0, 0, -failedDays)
	}
	if p := s.chatRetentionPolicyAt(nowUTC); p.Active {
		if !p.MainCutoff.IsZero() && (newest.IsZero() || p.MainCutoff.After(newest)) {
			newest = p.MainCutoff
		}
		if !p.GraceCutoff.IsZero() && (newest.IsZero() || p.GraceCutoff.After(newest)) {
			newest = p.GraceCutoff
		}
	}
	return newest
}

func messageExportHoldAttentionForProvider(
	ctx context.Context,
	provider analyticsexport.MessageExportCursorProvider,
	activeCutoff time.Time,
	instanceID string,
) *HealthAttentionItem {
	if provider == nil || activeCutoff.IsZero() {
		return nil
	}
	_, curErr := provider.MessageExportCursor(ctx)
	oldest, oldestErr := provider.OldestUnexportedMessageCreatedAt(ctx)

	if curErr != nil {
		msg := "message_events analytics export state could not be read (retention guard active up to 7d max-hold cap)"
		if oldestErr == nil && oldest != nil && oldest.UTC().Before(activeCutoff.UTC()) {
			holdAge := activeCutoff.UTC().Sub(oldest.UTC())
			heldRows, _ := provider.CountUnexportedMessagesBefore(ctx, activeCutoff.UTC())
			if holdAge > analyticsexport.DefaultMessageExportMaxHold {
				msg = fmt.Sprintf("message_events analytics export state unreadable and %d unexported message(s) older than the newest retention cutoff exceeded the 7d max-hold cap (oldest %s past cutoff; forced purge active)", heldRows, holdAge.Truncate(time.Minute))
			} else {
				msg = fmt.Sprintf("message_events analytics export state unreadable with %d unexported message(s) older than the newest retention cutoff (oldest %s past cutoff; retention hold active up to 7d cap)", heldRows, holdAge.Truncate(time.Minute))
			}
		}
		return &HealthAttentionItem{
			Severity: HealthAttentionWarning,
			Kind:     HealthAttentionHubCheck,
			Subject: HealthAttentionSubject{
				Type: HealthSubjectHub,
				ID:   instanceID,
				Name: "analytics_export:message_events",
			},
			Message: msg,
		}
	}

	if oldestErr != nil || oldest == nil || !oldest.UTC().Before(activeCutoff.UTC()) {
		return nil
	}
	holdAge := activeCutoff.UTC().Sub(oldest.UTC())
	if holdAge <= time.Hour {
		return nil
	}
	heldRows, _ := provider.CountUnexportedMessagesBefore(ctx, activeCutoff.UTC())
	stateDesc := "retention hold active up to 7d max-hold cap"
	if holdAge > analyticsexport.DefaultMessageExportMaxHold {
		stateDesc = "7d max-hold cap exceeded; per-row forced purge active"
	}
	return &HealthAttentionItem{
		Severity: HealthAttentionWarning,
		Kind:     HealthAttentionHubCheck,
		Subject: HealthAttentionSubject{
			Type: HealthSubjectHub,
			ID:   instanceID,
			Name: "analytics_export:message_events",
		},
		Message: fmt.Sprintf("message_events analytics export has %d unexported message(s) older than the newest retention cutoff (oldest %s past cutoff; %s)", heldRows, holdAge.Truncate(time.Minute), stateDesc),
	}
}

// healthSummaryDispatch builds the dispatch section from the store, reusing
// the sweep's and the reaper's stuck thresholds. It returns nil and the error
// if either count fails.
func (s *Server) healthSummaryDispatch(ctx context.Context, now time.Time) (*HealthSummaryDispatch, error) {
	stuckMessages, err := s.store.CountStuckPendingMessages(ctx, now.Add(-stuckMessageThreshold))
	if err != nil {
		return nil, fmt.Errorf("count stuck pending messages: %w", err)
	}
	stuck, failed, err := s.store.CountBrokerDispatchHealth(ctx, now.Add(-dispatchStuckAge), now.Add(-healthDispatchFailedWindow))
	if err != nil {
		return nil, fmt.Errorf("count broker dispatch health: %w", err)
	}
	return &HealthSummaryDispatch{
		StuckMessages:          stuckMessages,
		StuckBrokerDispatch:    stuck,
		FailedBrokerDispatch1h: failed,
	}, nil
}

// healthSummaryAgents builds the agents section from the store aggregate.
// Project slugs for the capped references are resolved with one batched
// project lookup; if it fails the slugs stay empty and the rest is kept.
func (s *Server) healthSummaryAgents(ctx context.Context, agg *store.AgentHealthAggregate) HealthSummaryAgents {
	out := HealthSummaryAgents{
		Total:      agg.Total,
		Active:     agg.Total - agg.ByPhase[string(state.PhaseStopped)] - agg.ByPhase[string(state.PhaseError)] - agg.ByPhase[string(state.PhaseHalted)],
		Errored:    agg.Errored,
		Considered: agg.Considered,
		ByPhase:    orderedPhaseCounts(agg.ByPhase),
		Problems:   []HealthAgentGroup{},
	}
	groups := []struct {
		kind  string
		group store.AgentProblemGroup
	}{
		{HealthAgentGroupErrored, agg.ErrorPhase},
		{HealthAgentGroupCrashed, agg.Crashed},
		{HealthAgentGroupOffline, agg.Offline},
	}
	var projectIDs []string
	seen := map[string]bool{}
	for _, g := range groups {
		for _, r := range g.group.Refs {
			if r.ProjectID != "" && !seen[r.ProjectID] {
				seen[r.ProjectID] = true
				projectIDs = append(projectIDs, r.ProjectID)
			}
		}
	}
	slugs := s.healthSummaryProjectSlugs(ctx, projectIDs)
	for _, g := range groups {
		if g.group.Count == 0 {
			continue
		}
		items := make([]HealthAgentRef, 0, len(g.group.Refs))
		for _, r := range g.group.Refs {
			items = append(items, HealthAgentRef{
				ID:          r.ID,
				Name:        r.Name,
				ProjectID:   r.ProjectID,
				ProjectSlug: slugs[r.ProjectID],
				BrokerID:    r.BrokerID,
			})
		}
		out.Problems = append(out.Problems, HealthAgentGroup{Kind: g.kind, Count: g.group.Count, Items: items})
	}
	return out
}

// healthSummaryProjectSlugs maps project IDs to slugs with one batched
// lookup. It returns an empty map when ids is empty or the lookup fails.
func (s *Server) healthSummaryProjectSlugs(ctx context.Context, ids []string) map[string]string {
	slugs := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return slugs
	}
	res, err := s.store.ListProjectSummaries(ctx, store.ProjectFilter{MemberProjectIDs: ids}, store.ListOptions{Limit: len(ids), SkipTotalCount: true})
	if err != nil {
		slog.Warn("health summary: failed to resolve project slugs", "error", err)
		return slugs
	}
	for _, p := range res.Items {
		slugs[p.ID] = p.Slug
	}
	return slugs
}

// orderedPhaseCounts returns the non-zero phase counts in lifecycle order
// (state.Phases()), followed by any phase outside that list sorted by name,
// so the order is stable across polls.
func orderedPhaseCounts(byPhase map[string]int) []HealthPhaseCount {
	out := make([]HealthPhaseCount, 0, len(byPhase))
	known := map[string]bool{}
	for _, p := range state.Phases() {
		known[string(p)] = true
		if n := byPhase[string(p)]; n > 0 {
			out = append(out, HealthPhaseCount{Phase: string(p), Count: n})
		}
	}
	var other []string
	for p, n := range byPhase {
		if !known[p] && n > 0 {
			other = append(other, p)
		}
	}
	sort.Strings(other)
	for _, p := range other {
		out = append(out, HealthPhaseCount{Phase: p, Count: byPhase[p]})
	}
	return out
}

// healthSummaryBrokers lists runtime brokers for the health summary,
// excluding plugin records. Each row's version_status is computed against
// hubVersion before the cap. Problem rows and online version mismatches (see
// healthSummaryBrokerKeepWhenCapped) are stably sorted ahead of the rest, so
// capping at healthSummaryBrokerLimit never hides them behind healthy ones;
// within each group store order is kept. Total is the full runtime broker
// count. The same pass returns the plugin names of the plugin records, for
// the integrations section. On a store error it returns an empty, non-nil
// list marked NotReported, the plugin names read so far, and the error.
func (s *Server) healthSummaryBrokers(ctx context.Context, agentAgg *store.AgentHealthAggregate, hubVersion string) (HealthSummaryBrokers, []string, error) {
	list := HealthSummaryBrokers{Items: []HealthSummaryBroker{}}
	var pluginNames []string
	opts := store.ListOptions{Limit: healthSummaryBrokerPageSize}
	hubLayout, layoutErr := s.projectStorageLayout()
	for {
		page, err := s.store.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, opts)
		if err != nil {
			return HealthSummaryBrokers{Items: []HealthSummaryBroker{}, NotReported: true}, pluginNames, err
		}
		for i := range page.Items {
			b := &page.Items[i]
			if isPluginBroker(b) {
				if name := pluginRecordName(b); name != "" {
					pluginNames = append(pluginNames, name)
				}
				continue
			}
			row := healthSummaryBroker(b, agentAgg, hubVersion)
			if layoutErr == nil && row.WorkspaceStorage != nil {
				row.WorkspaceStorage.LayoutMismatch = projectfs.RenderLayoutIssues(hubLayout.DescriptorIssues(b.WorkspaceStorage, ""), s.storageIssueView(ctx))
			}
			list.Items = append(list.Items, row)
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}
	sort.SliceStable(list.Items, func(i, j int) bool {
		return healthSummaryBrokerKeepWhenCapped(list.Items[i], hubVersion) && !healthSummaryBrokerKeepWhenCapped(list.Items[j], hubVersion)
	})
	list.Total = len(list.Items)
	if list.Total > healthSummaryBrokerLimit {
		list.Items = list.Items[:healthSummaryBrokerLimit]
		list.Truncated = true
	}
	return list, pluginNames, nil
}

// healthSummaryBrokerHasProblem reports whether a runtime broker row needs
// attention: it is not online, it reports itself degraded or unhealthy, its
// host identity state is mismatch or pinned_absent, or its NFS workspace
// share is unhealthy.
func healthSummaryBrokerHasProblem(b HealthSummaryBroker) bool {
	if healthSummaryBrokerStatusIsProblem(b.Status) || healthSummaryBrokerSelfIsProblem(b.Health) {
		return true
	}
	if b.HostIdentity != nil && hostIdentityIsProblem(b.HostIdentity.State) {
		return true
	}
	ws := b.WorkspaceStorage
	return ws != nil && ((ws.NFSHealthy != nil && !*ws.NFSHealthy) || len(ws.LayoutMismatch) > 0)
}

// healthSummaryBrokerKeepWhenCapped is the sort key that decides which
// runtime broker rows survive the healthSummaryBrokerLimit cap: problem rows
// (healthSummaryBrokerHasProblem), online rows whose version differs from the
// hub's, and online rows reporting no usable version when the hub has a single
// known version, so every broker_version_mismatch and broker_version_unknown
// item has its row. Neither version warning changes the overall status.
func healthSummaryBrokerKeepWhenCapped(b HealthSummaryBroker, hubVersion string) bool {
	return healthSummaryBrokerHasProblem(b) ||
		healthSummaryBrokerVersionIsProblem(b) ||
		healthSummaryBrokerVersionIsUnknown(b, hubVersion)
}

// healthSummaryBrokerVersionIsProblem reports whether a runtime broker row
// gets a broker_version_mismatch attention item: it is online and its
// version differs from the hub's.
func healthSummaryBrokerVersionIsProblem(b HealthSummaryBroker) bool {
	return !healthSummaryBrokerStatusIsProblem(b.Status) && b.VersionStatus == string(version.BuildMatchDifferent)
}

// hubVersionIsSingleKnown reports whether hubVersion is a single known build
// token (not empty, "mixed" during a rolling upgrade, or "unknown").
func hubVersionIsSingleKnown(hubVersion string) bool {
	return hubVersion != "" && hubVersion != HubVersionMixed && hubVersion != "unknown"
}

// healthSummaryBrokerVersionIsUnknown reports whether a runtime broker row
// gets a broker_version_unknown attention item: it is online, reports no
// usable version (empty or "unknown", giving version_status "unknown"), and
// the hub fleet has a single known version to compare against.
func healthSummaryBrokerVersionIsUnknown(b HealthSummaryBroker, hubVersion string) bool {
	if healthSummaryBrokerStatusIsProblem(b.Status) || !hubVersionIsSingleKnown(hubVersion) {
		return false
	}
	return b.VersionStatus == string(version.BuildMatchUnknown) && (b.Version == "" || b.Version == "unknown")
}

// healthSummaryBrokerStatusIsProblem reports whether a broker status needs
// attention. Anything but online counts, including an empty status: a new
// broker is stored as offline, so an empty status only comes from a
// heartbeat that did not state one, and an unknown status is not online.
// Both the problem-first ordering and the overall status use this check.
func healthSummaryBrokerStatusIsProblem(status string) bool {
	return status != store.BrokerStatusOnline
}

// healthSummaryBrokerSelfIsProblem reports whether a broker's self-reported
// health needs attention: degraded or unhealthy. A broker that never
// reported its health (nil) is not a problem; it is shown as not reported.
func healthSummaryBrokerSelfIsProblem(h *HealthBrokerSelf) bool {
	return h != nil && (h.Status == HealthStatusDegraded || h.Status == HealthStatusUnhealthy)
}

// healthSummaryBroker builds one runtime broker row of the health summary.
// hubVersion is the fleet hub version its version is compared with.
func healthSummaryBroker(b *store.RuntimeBroker, agentAgg *store.AgentHealthAggregate, hubVersion string) HealthSummaryBroker {
	row := HealthSummaryBroker{
		ID:   b.ID,
		Name: b.Name,
		// Bounded on read too, for rows stored before the bound existed.
		Version:          brokerVersionToken(b.Version),
		HostOS:           api.NormalizeBrokerHostOS(b.HostOS),
		VersionStatus:    brokerVersionStatus(hubVersion, b.Version),
		Status:           b.Status,
		Runtime:          brokerRuntimeSummary(b),
		WorkspaceStorage: brokerStorageSummary(b.WorkspaceStorage),
		Health:           brokerSelfHealthSummary(b.Health),
	}
	if state := hostIdentityState(b); state != HostIdentityUnobserved {
		row.HostIdentity = &HealthBrokerHostIdentity{State: state}
	}
	if !b.LastHeartbeat.IsZero() {
		hb := b.LastHeartbeat
		row.LastHeartbeat = &hb
	}
	if agentAgg != nil {
		if bucket, ok := agentAgg.ByBroker[b.ID]; ok {
			row.Agents = HealthBrokerAgents{Running: bucket.Running, Attention: bucket.Attention}
		}
	}
	return row
}

// brokerRuntimeSummary returns the runtime a broker serves, or nil if unset.
func brokerRuntimeSummary(b *store.RuntimeBroker) *HealthBrokerRuntime {
	if b != nil && b.RuntimeTarget != nil && b.RuntimeTarget.Type != "" {
		return &HealthBrokerRuntime{Type: b.RuntimeTarget.Type}
	}
	return nil
}

// brokerStorageSummary converts the workspace storage a broker reported on
// its last heartbeat. NFS health is reported only for the NFS backend; an
// NFS backend without a described share is reported as unhealthy.
func brokerStorageSummary(ws *api.BrokerWorkspaceStorage) *HealthBrokerStorage {
	if ws == nil || ws.Backend == "" {
		return nil
	}
	out := &HealthBrokerStorage{Backend: ws.Backend}
	if ws.Backend == api.WorkspaceStorageBackendNFS {
		healthy := ws.NFS != nil && ws.NFS.Healthy
		out.NFSHealthy = &healthy
	}
	return out
}

// brokerSelfHealthSummary converts the health a broker reported on its
// heartbeat, or returns nil when it never reported one. The stored report
// is normalised again (api.NormalizeBrokerHealthReport), so the response
// only ever holds fixed values, whatever the row contains. Checks is never
// null in the response.
func brokerSelfHealthSummary(stored *api.BrokerHealthReport) *HealthBrokerSelf {
	h := api.NormalizeBrokerHealthReport(stored)
	if h == nil {
		return nil
	}
	out := &HealthBrokerSelf{Status: h.Status, Checks: make(map[string]string, len(h.Checks))}
	for k, v := range h.Checks {
		out.Checks[k] = v
	}
	return out
}

// healthSummaryUnavailableMessage is the fixed body of the 503 the summary
// returns when the serving hub instance cannot read the database at all.
const healthSummaryUnavailableMessage = "Health data not available (database unreachable from this hub instance)"

// writeHealthSummaryUnavailable writes the summary's 503: a fixed message,
// never the store error.
func writeHealthSummaryUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, healthSummaryUnavailableMessage, nil)
}

// healthSummaryAgentVersionSkewSection builds the caller-scoped
// agent_version_skew section when hub.agent_version_skew_visibility is enabled.
// Returns nil when the experiment is off (omitted from JSON), or a section
// with Unavailable=true when enabled and the store read fails.
func healthSummaryAgentVersionSkewSection(s *Server, r *http.Request, hubVersion string, brokers HealthSummaryBrokers) *HealthSummaryAgentVersionSkew {
	if !s.experimentEnabled(experiments.AgentVersionSkewVisibility) {
		return nil
	}
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil || GetAgentIdentityFromContext(ctx) != nil || identity.Type() == "agent" {
		return &HealthSummaryAgentVersionSkew{Items: []HealthAgentVersionSkew{}}
	}
	brokerVersions := make(map[string]string, len(brokers.Items))
	for _, b := range brokers.Items {
		if b.ID != "" && b.Version != "" {
			brokerVersions[b.ID] = b.Version
		}
	}
	sec, err := versionskew.BuildHealthSummary(ctx, versionskew.HealthSummaryInput{
		HubVersion:     hubVersion,
		BrokerVersions: brokerVersions,
		ListRunningAgents: func(ctx context.Context, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
			return s.store.ListAgents(ctx, store.AgentFilter{Phase: string(state.PhaseRunning)}, opts)
		},
		FilterReadable: func(ctx context.Context, agents []store.Agent) ([]store.Agent, error) {
			return s.readableAgentRows(ctx, identity, agents)
		},
		ResolveProjectSlugs: func(ctx context.Context, projectIDs []string) map[string]string {
			return s.healthSummaryProjectSlugs(ctx, projectIDs)
		},
	})
	if err != nil {
		slog.Error("health summary: failed to list running agents for version skew", "error", err)
		return &HealthSummaryAgentVersionSkew{Unavailable: true}
	}
	return sec
}

// healthSummaryAgentAuthoritySection builds the caller-scoped agent_authority
// section: running agents the caller may read whose authority is orphaned or
// revoked. The ancestor a cause names is shown only to a caller who may read
// it (agentAuthorityReader.principalVisible).
func healthSummaryAgentAuthoritySection(s *Server, r *http.Request) *HealthSummaryAgentAuthority {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil || GetAgentIdentityFromContext(ctx) != nil || identity.Type() == "agent" || isDelegatedAgentIdentity(identity) {
		return &HealthSummaryAgentAuthority{Items: []agentauthority.HealthAgent{}}
	}
	reader := s.newAgentAuthorityReader(identity)
	sec, err := agentauthority.Build(ctx, agentauthority.Input{
		ListRunningAgents: func(ctx context.Context, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
			return s.store.ListAgents(ctx, store.AgentFilter{Phase: string(state.PhaseRunning)}, opts)
		},
		FilterReadable: func(ctx context.Context, agents []store.Agent) ([]store.Agent, error) {
			return s.readableAgentRows(ctx, identity, agents)
		},
		Authority: reader.authority,
		ResolveProjectSlugs: func(ctx context.Context, projectIDs []string) map[string]string {
			return s.healthSummaryProjectSlugs(ctx, projectIDs)
		},
	})
	if err != nil {
		slog.Error("health summary: failed to list running agents for agent authority", "error", err)
		return &HealthSummaryAgentAuthority{Unavailable: true}
	}
	return sec
}
