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
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// The health summary's status and attention policy. deriveHealthSummaryStatus
// is the only place that decides the overall status and the "Needs
// attention" list; the handler only gathers data. Every message is a fixed
// template filled with server-side identifiers and counts, never raw error
// text.

// agentErrorDegradedRatio is the share of considered agents in error or
// crashed at which the overall status turns degraded. A constant, not
// configuration. Compared with integers (see agentErrorRatioReached), so
// exactly 5% counts.
const agentErrorDegradedRatio = 0.05

// agentErrorRatioDenominator is 1 / agentErrorDegradedRatio, for the integer
// comparison errored * 20 >= considered.
const agentErrorRatioDenominator = 20

// Attention item severities.
const (
	HealthAttentionCritical = "critical"
	HealthAttentionWarning  = "warning"
)

// Attention item kinds.
const (
	HealthAttentionHubCheck       = "hub_check"
	HealthAttentionHubInstance    = "hub_instance"
	HealthAttentionBrokerOffline  = "broker_offline"
	HealthAttentionBrokerDegraded = "broker_degraded"
	HealthAttentionBrokerNFS      = "broker_nfs"
	HealthAttentionIntegration    = "integration"
	HealthAttentionDispatch       = "dispatch"
	HealthAttentionAgents         = "agents"
	HealthAttentionSchedule       = "schedule"
	HealthAttentionTrigger        = "trigger"
)

// HealthAttentionBrokerHostIdentity is the attention item kind for a
// co-located broker whose configured GCP host service account differs from,
// or is missing on, the host.
const HealthAttentionBrokerHostIdentity = "broker_host_identity"

// HealthAttentionBrokerCommandPath is the attention item kind for an online
// runtime broker that reports it cannot receive commands: its
// control_channel check is unhealthy (ptone/scion#6880). Online comes from
// heartbeats, which do not use the command path.
const HealthAttentionBrokerCommandPath = "broker_command_path"

// HealthAttentionBrokerVersionMismatch is the attention item kind for an
// online runtime broker whose version differs from the hub's
// (ptone/scion#5972). Mirrored as hubclient.HealthAttentionBrokerVersionMismatch.
const HealthAttentionBrokerVersionMismatch = "broker_version_mismatch"

// HealthAttentionBrokerVersionUnknown is the attention item kind for an
// online runtime broker that reports no usable version (empty or "unknown")
// while the hub fleet has a single known version (ptone/scion#7430). Mirrored
// as hubclient.HealthAttentionBrokerVersionUnknown.
const HealthAttentionBrokerVersionUnknown = "broker_version_unknown"

// HealthAttentionIntegrationVersionIncompatible is the attention item kind for
// a live-reported broker plugin whose MinScionVersion exceeds the hub's version
// (ptone/scion#9453). Mirrored as hubclient.HealthAttentionIntegrationVersionIncompatible.
const HealthAttentionIntegrationVersionIncompatible = "integration_version_incompatible"

// HealthAttentionAgentReadiness is the attention item kind for an active
// running agent with repeated consecutive not_ready delivery failures
// (ptone/scion#11451). Mirrored as hubclient.HealthAttentionAgentReadiness.
const HealthAttentionAgentReadiness = "agent_readiness"

// HealthAttentionAgentImageSkew is the attention item kind for an active
// running agent whose reported image or sciontool build differs from the
// expected hub or broker build (ptone/scion#6858). Mirrored as
// hubclient.HealthAttentionAgentImageSkew.
const HealthAttentionAgentImageSkew = "agent_image_version_mismatch"

// HealthAttentionAgentAuthority is the kind of a warning about a running
// agent that lost authority because its delegation chain is broken. It is
// caller-scoped and never degrades the overall status.
const HealthAttentionAgentAuthority = "agent_authority"

// Attention subject types.
const (
	HealthSubjectHub         = "hub"
	HealthSubjectBroker      = "runtime_broker"
	HealthSubjectIntegration = "integration"
	HealthSubjectDispatch    = "dispatch"
	HealthSubjectAgent       = "agent"
	HealthSubjectAgents      = "agents"
	HealthSubjectSchedule    = "schedule"
	HealthSubjectSchedules   = "schedules"
	HealthSubjectTrigger     = "trigger"
	HealthSubjectTriggers    = "triggers"
)

// HealthAttentionItem is one entry of the health summary's ranked "Needs
// attention" list.
type HealthAttentionItem struct {
	// Severity is critical or warning.
	Severity string `json:"severity"`
	// Kind is hub_check, hub_instance, broker_offline, broker_degraded,
	// broker_command_path, broker_nfs, broker_host_identity,
	// broker_version_mismatch, broker_version_unknown, integration,
	// integration_version_incompatible, dispatch, agents or schedule.
	Kind    string                 `json:"kind"`
	Subject HealthAttentionSubject `json:"subject"`
	// Message is a fixed, server-composed sentence.
	Message string `json:"message"`
}

// HealthAttentionSubject is what an attention item is about, so the
// dashboard can link to it. Fields that do not apply are omitted.
type HealthAttentionSubject struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
}

// deriveHealthSummaryStatus computes the overall status and the ranked
// attention list from an assembled summary. It is a pure function of resp.
//
// Status is the worst of:
//   - the fleet hub status (fleetHubStatus over the live hub instances);
//   - degraded when a runtime broker is not online, reports its own health
//     as degraded or unhealthy, reports an unhealthy NFS workspace share, or
//     has a host identity state of mismatch or pinned_absent;
//   - degraded when dispatch has stuck messages or stuck broker dispatches;
//   - degraded when a managed integration reports unhealthy or requires a
//     newer Scion version (MinScionVersion) than the hub runs;
//   - degraded when at least agentErrorDegradedRatio of the considered
//     agents are in error or crashed.
//
// The service account assignment check that cannot run on an instance is
// that instance's check saAssignCheckName, so it counts through the fleet
// rule like any other check.
//
// A section that could not be read (hub instances, agents or dispatch
// null, broker list not reported) adds a warning item and does not change
// the status. A stale hub instance is outside the fleet rule: it adds a
// warning for hubInstanceStoppedReportingWindow after its last write and
// does not change the status. A stopped hub instance adds nothing.
// Stalled agents are never counted. Offline agents, and error or crashed
// agents below the ratio, add warning items only. Failing and hub-paused
// schedules add warning items only (scheduleAttention): the schedules
// section holds only what the caller may read, so it must not change the
// status. An online runtime broker whose version differs from the hub's adds
// a broker_version_mismatch warning, and an online runtime broker reporting
// no usable version while the hub has a single known version adds a
// broker_version_unknown warning; either is last among that broker's items
// and does not change the status.
//
// Hub check items, one per non-healthy check per live hub instance, are
// critical only when the fleet status is unhealthy, otherwise warnings.
//
// Order: the fleet item ("N of M hub instances healthy", "No hub instance
// is reporting" or "Hub instance data not available"), hub check items
// (critical checks first), then broker warnings, "stopped reporting" hub instance warnings, integration
// and dispatch warnings, then the agent error ratio item, then agent items
// (errored, crashed, offline), then failing schedule items, then
// hub-paused schedule items.
func deriveHealthSummaryStatus(resp *HealthSummaryResponse) (string, []HealthAttentionItem) {
	status := HealthStatusHealthy
	degrade := func() { status = worseHealthStatus(status, HealthStatusDegraded) }
	items := []HealthAttentionItem{}

	// The fleet hub status counts only when the registry was read; a
	// failed read is "not reported" and changes nothing.
	if resp.HubInstances != nil && resp.Hub.Instances != nil {
		status = worseHealthStatus(status, fleetHubStatus(*resp.Hub.Instances))
	}
	items = append(items, hubFleetAttention(resp)...)

	// Runtime brokers.
	if resp.Brokers.NotReported {
		items = append(items, HealthAttentionItem{
			// The broker list could not be read from the store: a hub
			// problem, not a broker state, so it is a hub_check item
			// about this hub instance (it links nowhere broker-specific).
			Severity: HealthAttentionWarning, Kind: HealthAttentionHubCheck,
			Subject: HealthAttentionSubject{Type: HealthSubjectHub, ID: resp.Hub.InstanceID},
			Message: "Runtime broker data not available",
		})
	}
	for _, b := range resp.Brokers.Items {
		subject := HealthAttentionSubject{Type: HealthSubjectBroker, ID: b.ID, Name: b.Name}
		label := healthBrokerLabel(b)
		if healthSummaryBrokerStatusIsProblem(b.Status) {
			degrade()
			msg := "Runtime broker " + label + " is not online"
			if b.Status == store.BrokerStatusOffline {
				msg = "Runtime broker " + label + " is offline"
			}
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionBrokerOffline, Subject: subject, Message: msg,
			})
		}
		// A broker that is not online already degrades the status. Its
		// last self-report is stale, so it adds no further items.
		online := !healthSummaryBrokerStatusIsProblem(b.Status)
		if healthSummaryBrokerSelfIsProblem(b.Health) {
			degrade()
			// A broker that cannot receive commands gets its own item; the
			// generic one remains for any other failing check.
			cannotReceive := online && brokerCannotReceiveCommands(b.Health)
			if cannotReceive {
				items = append(items, HealthAttentionItem{
					Severity: HealthAttentionWarning, Kind: HealthAttentionBrokerCommandPath, Subject: subject,
					Message: "Runtime broker " + label + " is online but cannot receive commands: its control channel to the hub is not connected" +
						brokerCommandPathDetail(b.Health),
				})
			}
			if failing := brokerFailingChecksExcept(b.Health, cannotReceive); online && (!cannotReceive || failing != "") {
				items = append(items, HealthAttentionItem{
					Severity: HealthAttentionWarning, Kind: HealthAttentionBrokerDegraded, Subject: subject,
					Message: "Runtime broker " + label + " reports " + b.Health.Status + failing,
				})
			}
		}
		if ws := b.WorkspaceStorage; ws != nil && ws.NFSHealthy != nil && !*ws.NFSHealthy {
			degrade()
			if online {
				items = append(items, HealthAttentionItem{
					Severity: HealthAttentionWarning, Kind: HealthAttentionBrokerNFS, Subject: subject,
					Message: "Runtime broker " + label + " reports its NFS workspace storage unhealthy",
				})
			}
		}
		if hi := b.HostIdentity; hi != nil && hostIdentityIsProblem(hi.State) {
			degrade()
			msg := "Runtime broker " + label + ": the configured GCP host service account differs from the host's identity"
			if hi.State == HostIdentityPinnedAbsent {
				msg = "Runtime broker " + label + ": the configured GCP host service account is not present on the host"
			}
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionBrokerHostIdentity, Subject: subject, Message: msg,
			})
		}
		// Last for this broker: an online broker whose version differs
		// from the hub's, or reports no usable version while the hub's
		// version is a single known value. A warning only; it never
		// changes the status. Both versions are bounded
		// (brokerVersionToken, hubBuildToken).
		if healthSummaryBrokerVersionIsProblem(b) {
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionBrokerVersionMismatch, Subject: subject,
				Message: "Runtime broker " + label + " runs " + b.Version + "; the hub runs " + resp.Hub.Version,
			})
		} else if healthSummaryBrokerVersionIsUnknown(b, resp.Hub.Version) {
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionBrokerVersionUnknown, Subject: subject,
				Message: "Runtime broker " + label + " reports no version; cannot verify it matches the hub (" + resp.Hub.Version + ")",
			})
		}
	}

	// Stale hub instances, after the broker items.
	items = append(items, hubInstanceStoppedReportingAttention(resp.HubInstances)...)

	// Integrations, in list order (sorted by name). Only unhealthy or an
	// incompatible MinScionVersion changes the status; degraded is a warning;
	// unknown (not reported, not run by any live instance, or hub instance
	// data not available) is neutral.
	for _, it := range resp.Integrations {
		subject := HealthAttentionSubject{Type: HealthSubjectIntegration, ID: it.Name, Name: it.Name}
		switch it.Health {
		case HealthStatusUnhealthy:
			degrade()
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionIntegration, Subject: subject,
				Message: "Integration " + it.Name + " is unhealthy",
			})
		case HealthStatusDegraded:
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionIntegration, Subject: subject,
				Message: "Integration " + it.Name + " is degraded",
			})
		}
		if healthSummaryIntegrationVersionIsIncompatible(it) {
			degrade()
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionCritical, Kind: HealthAttentionIntegrationVersionIncompatible, Subject: subject,
				Message: "Integration " + it.Name + " requires Scion " + it.MinScionVersion + " or newer; the hub runs " + resp.Hub.Version,
			})
		}
	}

	// Dispatch.
	dispatchSubject := HealthAttentionSubject{Type: HealthSubjectDispatch}
	if d := resp.Dispatch; d == nil {
		items = append(items, HealthAttentionItem{
			Severity: HealthAttentionWarning, Kind: HealthAttentionDispatch, Subject: dispatchSubject,
			Message: "Dispatch data not available",
		})
	} else {
		if d.StuckMessages > 0 {
			degrade()
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionDispatch, Subject: dispatchSubject,
				Message: pluralCount(d.StuckMessages, "agent message", "agent messages") + " stuck pending delivery",
			})
		}
		if d.StuckBrokerDispatch > 0 {
			degrade()
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionDispatch, Subject: dispatchSubject,
				Message: pluralCount(d.StuckBrokerDispatch, "broker dispatch", "broker dispatches") + " stuck in progress",
			})
		}
	}

	// Agents.
	agentsSubject := HealthAttentionSubject{Type: HealthSubjectAgents}
	if a := resp.Agents; a == nil {
		items = append(items, HealthAttentionItem{
			Severity: HealthAttentionWarning, Kind: HealthAttentionAgents, Subject: agentsSubject,
			Message: "Agent data not available",
		})
	} else {
		if agentErrorRatioReached(a.Errored, a.Considered) {
			degrade()
			items = append(items, HealthAttentionItem{
				Severity: HealthAttentionWarning, Kind: HealthAttentionAgents, Subject: agentsSubject,
				Message: fmt.Sprintf("Error or crashed: %d of %d agents (%s%%)",
					a.Errored, a.Considered, formatPercent(a.Errored, a.Considered)),
			})
		}
		for _, g := range a.Problems {
			items = append(items, agentGroupAttention(g)...)
		}
	}

	items = append(items, readinessStreakAttention(resp.ReadinessStreaks)...)
	items = append(items, agentVersionSkewAttention(resp.AgentVersionSkew)...)
	items = append(items, agentAuthorityAttention(resp.AgentAuthority)...)
	items = append(items, scheduleAttention(resp.Schedules)...)
	items = append(items, triggerAttention(resp.Triggers)...)

	return status, items
}

// agentErrorRatioReached reports whether errored / considered is at least
// agentErrorDegradedRatio. Zero considered agents never reach it.
func agentErrorRatioReached(errored, considered int) bool {
	return considered > 0 && errored*agentErrorRatioDenominator >= considered
}

// formatPercent formats n / d as a percentage with at most one decimal,
// rounded down so a share below the threshold never reads as reaching it.
func formatPercent(n, d int) string {
	if d <= 0 {
		return "0"
	}
	tenths := n * 1000 / d
	s := strconv.Itoa(tenths / 10)
	if r := tenths % 10; r != 0 {
		s += "." + strconv.Itoa(r)
	}
	return s
}

// hubFleetAttention returns the hub items: one fleet item, then one item
// per non-healthy check per live hub instance (subject = that instance),
// in the order of hub.unhealthy_checks (critical checks first). Check
// items are critical only when the fleet status is unhealthy. A live
// instance that reports a non-healthy status without a non-healthy check
// still gets one item, so its status is always explained.
//
// The fleet item is "Hub instance data not available" (warning) when the
// registry could not be read, "No hub instance is reporting" (critical)
// when no instance is live, and "N of M hub instances healthy" (critical
// when the fleet is unhealthy, else a warning) when the fleet is not
// healthy.
func hubFleetAttention(resp *HealthSummaryResponse) []HealthAttentionItem {
	fleetSubject := HealthAttentionSubject{Type: HealthSubjectHub}
	if resp.HubInstances == nil || resp.Hub.Instances == nil {
		return []HealthAttentionItem{{
			Severity: HealthAttentionWarning, Kind: HealthAttentionHubInstance, Subject: fleetSubject,
			Message: "Hub instance data not available",
		}}
	}
	fleet := *resp.Hub.Instances
	fleetStatus := fleetHubStatus(fleet)
	sev := HealthAttentionWarning
	if fleetStatus == HealthStatusUnhealthy {
		sev = HealthAttentionCritical
	}
	var out []HealthAttentionItem
	switch {
	case fleet.Live == 0:
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionCritical, Kind: HealthAttentionHubInstance, Subject: fleetSubject,
			Message: "No hub instance is reporting",
		})
	case fleetStatus != HealthStatusHealthy:
		out = append(out, HealthAttentionItem{
			Severity: sev, Kind: HealthAttentionHubInstance, Subject: fleetSubject,
			Message: fmt.Sprintf("%d of %d hub instances healthy", fleet.Healthy, fleet.Live),
		})
	}

	explained := map[string]bool{}
	for _, c := range resp.Hub.UnhealthyChecks {
		explained[c.InstanceID] = true
		msg := "Hub check " + c.Name + " is not healthy on instance " + c.InstanceLabel
		switch c.Name {
		case saAssignCheckName:
			msg = "Service account assignment check cannot run on instance " + c.InstanceLabel
		case transportProxyHealthCheck:
			msg = "Runtime brokers cannot connect through the local proxy on instance " + c.InstanceLabel +
				": set " + config.TrustedProxiesKey + " (see the hub log)"
		}
		out = append(out, HealthAttentionItem{
			Severity: sev, Kind: HealthAttentionHubCheck,
			Subject: HealthAttentionSubject{Type: HealthSubjectHub, ID: c.InstanceID, Name: c.InstanceLabel},
			Message: msg,
		})
	}
	for _, it := range resp.HubInstances.Items {
		if it.State != HubInstanceStateLive || explained[it.ID] || healthStatusRank(it.Status) == 0 {
			continue
		}
		label := hubInstanceDisplayLabel(it.Label, it.ID)
		out = append(out, HealthAttentionItem{
			Severity: sev, Kind: HealthAttentionHubCheck,
			Subject: HealthAttentionSubject{Type: HealthSubjectHub, ID: it.ID, Name: label},
			Message: "Hub instance " + label + " is not healthy",
		})
	}
	return out
}

// hubInstanceStoppedReportingAttention returns one warning per stale hub
// instance whose last write is within hubInstanceStoppedReportingWindow of
// the section's store clock, in list order. A stopped instance, or a stale
// one past the window, adds nothing.
func hubInstanceStoppedReportingAttention(list *HealthSummaryHubInstances) []HealthAttentionItem {
	if list == nil {
		return nil
	}
	var out []HealthAttentionItem
	for _, it := range list.Items {
		if it.State != HubInstanceStateStale || list.AsOf.Sub(it.LastSeen) > hubInstanceStoppedReportingWindow {
			continue
		}
		label := hubInstanceDisplayLabel(it.Label, it.ID)
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning, Kind: HealthAttentionHubInstance,
			Subject: HealthAttentionSubject{Type: HealthSubjectHub, ID: it.ID, Name: label},
			Message: "Hub instance " + label + " stopped reporting",
		})
	}
	return out
}

// brokerFailingChecks lists a broker's non-passing self-health checks as
// " (name: value, ...)", sorted, or "" when none. Values come from the
// fixed vocabulary of api.NormalizeBrokerHealthReport.
func brokerFailingChecks(h *HealthBrokerSelf) string {
	return brokerFailingChecksExcept(h, false)
}

// brokerFailingChecksExcept is brokerFailingChecks, leaving out the command
// path checks (control_channel and conduit) when skipCommandPath is set:
// the broker_command_path item reports them.
func brokerFailingChecksExcept(h *HealthBrokerSelf, skipCommandPath bool) string {
	var parts []string
	for k, v := range h.Checks {
		if skipCommandPath && (k == brokerCheckControlChannel || k == brokerCheckConduit) {
			continue
		}
		if v != HealthStatusHealthy && v != api.BrokerHealthAvailable && v != api.BrokerHealthOK && v != api.BrokerHealthUnknown {
			parts = append(parts, k+": "+v)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return " (" + strings.Join(parts, ", ") + ")"
}

// Broker self-health checks that report the command path (the broker's
// control channel and conduit to the hub).
const (
	brokerCheckControlChannel = "control_channel"
	brokerCheckConduit        = "conduit"
)

// brokerCannotReceiveCommands reports whether a broker's self-report says
// the hub cannot send it commands: control_channel is unhealthy. A missing
// check (an older broker, or none reported) or unknown (starting or
// reconnecting) is not.
func brokerCannotReceiveCommands(h *HealthBrokerSelf) bool {
	return h != nil && h.Checks[brokerCheckControlChannel] == api.BrokerHealthUnhealthy
}

// brokerCommandPathDetail adds that the conduit is refused too, when the
// broker reports it unhealthy: both are refused together by the hub's
// transport policy, whose own health check names the cause.
func brokerCommandPathDetail(h *HealthBrokerSelf) string {
	if h.Checks[brokerCheckConduit] == api.BrokerHealthUnhealthy {
		return " (conduit unhealthy too)"
	}
	return ""
}

// healthBrokerLabel is the name a message uses for a broker.
func healthBrokerLabel(b HealthSummaryBroker) string {
	if b.Name != "" {
		return b.Name
	}
	return b.ID
}

// agentGroupAttention returns one item per listed agent of a problem group,
// plus one item for agents beyond the reference cap.
func agentGroupAttention(g HealthAgentGroup) []HealthAttentionItem {
	var suffix, moreSuffix string
	switch g.Kind {
	case HealthAgentGroupErrored:
		suffix, moreSuffix = " is in the error phase", " in the error phase"
	case HealthAgentGroupCrashed:
		suffix, moreSuffix = " has crashed", " crashed"
	case HealthAgentGroupOffline:
		suffix, moreSuffix = " is offline", " offline"
	default:
		return nil
	}
	out := make([]HealthAttentionItem, 0, len(g.Items)+1)
	for _, ref := range g.Items {
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning, Kind: HealthAttentionAgents,
			Subject: HealthAttentionSubject{Type: HealthSubjectAgent, ID: ref.ID, Name: ref.Name, ProjectID: ref.ProjectID},
			Message: "Agent " + healthAgentLabel(ref) + suffix,
		})
	}
	if more := g.Count - len(g.Items); more > 0 {
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning, Kind: HealthAttentionAgents,
			Subject: HealthAttentionSubject{Type: HealthSubjectAgents},
			Message: pluralCount(more, "more agent", "more agents") + moreSuffix,
		})
	}
	return out
}

// healthAgentLabel is "project / agent", or the agent name alone when the
// project slug could not be resolved.
func healthAgentLabel(ref HealthAgentRef) string {
	if ref.ProjectSlug != "" {
		return ref.ProjectSlug + " / " + ref.Name
	}
	return ref.Name
}

// plural formats "1 thing" or "N things".
func pluralCount(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// agentVersionSkewAttention returns warning attention items for running agents
// whose reported image or sciontool build differs from the expected hub or
// broker build when hub.agent_version_skew_visibility is enabled (sec != nil).
// The section is caller-scoped and warning-only: it never degrades overall
// health status.
func agentVersionSkewAttention(sec *HealthSummaryAgentVersionSkew) []HealthAttentionItem {
	if sec == nil {
		return nil
	}
	if sec.Unavailable {
		return []HealthAttentionItem{{
			Severity: HealthAttentionWarning,
			Kind:     HealthAttentionAgentImageSkew,
			Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
			Message:  "Agent version skew data not available",
		}}
	}
	out := make([]HealthAttentionItem, 0, len(sec.Items)+1)
	for _, it := range sec.Items {
		label := it.AgentSlug
		if label == "" {
			label = it.AgentName
		}
		if label == "" {
			label = it.AgentID
		}
		if it.ProjectSlug != "" {
			label = it.ProjectSlug + " / " + label
		}
		expectedSource := it.ExpectedSource
		if expectedSource == "" {
			expectedSource = versionskew.ExpectedSourceHub
		}
		reported := formatAgentSkewReported(it)
		msg := fmt.Sprintf("Agent %s runs %s (expected %s %s)", label, reported, expectedSource, it.ExpectedVersion)
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning,
			Kind:     HealthAttentionAgentImageSkew,
			Subject: HealthAttentionSubject{
				Type:      HealthSubjectAgent,
				ID:        it.AgentID,
				Name:      it.AgentName,
				ProjectID: it.ProjectID,
			},
			Message: msg,
		})
	}
	more := sec.Total - len(sec.Items)
	msg := ""
	switch {
	case more > 0 && sec.ScanLimited:
		msg = "At least " + pluralCount(more, "more agent has", "more agents have") + " an image or sciontool version mismatch"
	case more > 0:
		msg = pluralCount(more, "more agent has", "more agents have") + " an image or sciontool version mismatch"
	case sec.ScanLimited:
		msg = "More agents may have an image or sciontool version mismatch"
	}
	if msg != "" {
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning,
			Kind:     HealthAttentionAgentImageSkew,
			Subject:  HealthAttentionSubject{Type: HealthSubjectAgents},
			Message:  msg,
		})
	}
	return out
}

// agentAuthorityAttention returns warning attention items for running agents
// that lost authority. The section is caller-scoped and warning-only.
func agentAuthorityAttention(sec *HealthSummaryAgentAuthority) []HealthAttentionItem {
	if sec == nil {
		return nil
	}
	subjects := HealthAttentionSubject{Type: HealthSubjectAgents}
	if sec.Unavailable {
		return []HealthAttentionItem{{
			Severity: HealthAttentionWarning, Kind: HealthAttentionAgentAuthority, Subject: subjects,
			Message: "Agent authority data not available",
		}}
	}
	out := make([]HealthAttentionItem, 0, len(sec.Items)+1)
	for _, it := range sec.Items {
		label := it.AgentSlug
		if label == "" {
			label = it.AgentName
		}
		if label == "" {
			label = it.AgentID
		}
		if it.ProjectSlug != "" {
			label = it.ProjectSlug + " / " + label
		}
		detail := "delegation chain broken"
		if it.AncestorID != "" {
			who := it.AncestorKind + " " + it.AncestorID
			if it.AncestorSlug != "" {
				who = it.AncestorKind + " " + it.AncestorSlug + " (" + it.AncestorID + ")"
			}
			if it.AncestorDeleted {
				who += " deleted"
			}
			detail += ": " + who
		}
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning,
			Kind:     HealthAttentionAgentAuthority,
			Subject: HealthAttentionSubject{
				Type: HealthSubjectAgent, ID: it.AgentID, Name: it.AgentName, ProjectID: it.ProjectID,
			},
			Message: fmt.Sprintf("Agent %s lost authority (%s). Have an authorized user reincarnate it, or recreate it.", label, detail),
		})
	}
	more := sec.Total - len(sec.Items)
	msg := ""
	switch {
	case more > 0 && sec.ScanLimited:
		msg = "At least " + pluralCount(more, "more running agent has", "more running agents have") + " lost authority"
	case more > 0:
		msg = pluralCount(more, "more running agent has", "more running agents have") + " lost authority"
	case sec.ScanLimited:
		msg = "More running agents may have lost authority"
	}
	if msg != "" {
		out = append(out, HealthAttentionItem{
			Severity: HealthAttentionWarning, Kind: HealthAttentionAgentAuthority, Subject: subjects, Message: msg,
		})
	}
	return out
}

func formatAgentSkewReported(it HealthAgentVersionSkew) string {
	parts := make([]string, 0, len(it.MismatchedFields))
	for _, field := range it.MismatchedFields {
		switch field {
		case versionskew.MismatchFieldImageVersion:
			if it.ImageVersion != "" {
				parts = append(parts, "image "+it.ImageVersion)
			}
		case versionskew.MismatchFieldImageRevision:
			if it.ImageRevision != "" {
				rev := it.ImageRevision
				if len(rev) > 8 {
					rev = rev[:8]
				}
				parts = append(parts, "image revision "+rev)
			}
		case versionskew.MismatchFieldSciontoolVersion:
			if it.SciontoolVersion != "" {
				parts = append(parts, "sciontool "+it.SciontoolVersion)
			}
		}
	}
	if len(parts) == 0 {
		return "a mismatched build"
	}
	return strings.Join(parts, ", ")
}
