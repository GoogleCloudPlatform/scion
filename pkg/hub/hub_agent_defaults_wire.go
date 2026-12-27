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
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// remoteHubAgentDefaults converts the hub's operational agent_defaults section
// into the wire form sent to a runtime broker. It returns nil only when none
// of its inputs is set: no limit/resource default, no auto-expose default, no
// enabled dispatch experiment and no telemetry default.
//
// Only the four limit/resource fields cross here. default_template and
// default_harness_config are resolved hub-side (they need ID/hash stamping) and
// travel on the AppliedConfig ladder instead — see design §3.2.2.
//
// 🔴 The nil-when-empty return is load-bearing for file-mode parity.
// BuildLayer1SnapshotFromFile deliberately leaves the agent-defaults fields
// zero (design §3.2.4), because in file mode a co-located broker reads the same
// settings.yaml and applies these values itself at the BOTTOM of its own chain.
// Sending them from the hub as well would promote them from that bottom tier to
// the hub tier and silently outrank broker profile resources and template
// limits in deployments that have always behaved the other way. Because the
// snapshot is empty in file mode, the four limit/resource fields are zero
// there, so the broker-side limit rung never fires — no file-mode branch
// needed anywhere. That is rejected alternative A7. With no auto-expose
// default, experiment or telemetry default either, this returns nil and the
// wire field is omitted.
//
// autoExposePorts is the hub's auto-expose-ports default. Unlike the four
// limit/resource fields it is sent in file mode too: no broker reads it from
// its own settings.yaml, so the hub is its only source, and it lands at the
// broker's lowest env tier (buildAgentEnv's defaultEnv) in every mode.
//
// experiments lists the enabled dispatch experiments (see
// HTTPAgentDispatcher.dispatchExperiments); like the auto-expose default it is
// sent in every mode, since the hub is the only place it is decided.
//
// telemetry is the hub telemetry default (telemetryDispatch.wireTelemetry),
// sent to every broker; a broker older than templateTiers ignores it
// (ptone/scion#4224). It is not a file-mode
// limit, so it is sent whenever it is set, even when nothing else is.
func remoteHubAgentDefaults(d opsettings.AgentDefaultsSettings, autoExposePorts *bool, experiments []string, telemetry *api.TelemetryConfig) *RemoteHubAgentDefaults {
	if d.DefaultMaxTurns == 0 && d.DefaultMaxModelCalls == 0 &&
		d.DefaultMaxDuration == "" && d.DefaultResources == nil && autoExposePorts == nil && len(experiments) == 0 &&
		telemetry == nil {
		return nil
	}
	out := &RemoteHubAgentDefaults{
		MaxTurns:        d.DefaultMaxTurns,
		MaxModelCalls:   d.DefaultMaxModelCalls,
		MaxDuration:     d.DefaultMaxDuration,
		AutoExposePorts: copyBoolPtr(autoExposePorts),
		Experiments:     slices.Clone(experiments),
	}
	if telemetry != nil {
		c := *telemetry
		out.Telemetry = &c
	}
	if d.DefaultResources != nil {
		// Copy the pointee: hubAgentDefaults() already returns a deep copy, but
		// a second alias to a caller-owned spec on a struct that outlives this
		// call is the kind of thing a later edit turns into a data race.
		rs := *d.DefaultResources
		out.Resources = &rs
	}
	return out
}

// startHubAgentDefaults is the hub-defaults wire value for a start or restart
// dispatch, built by remoteHubAgentDefaults like the create wire so the two
// cannot drift: start and restart carry the same hub defaults as create (the
// limits, resources, the auto-expose default, the dispatch experiments, and
// the hub telemetry default).
//
// The broker applies the limits and resources per start, below the agent's
// own (template or explicit) values, and does not persist them into the agent
// config (ptone/scion#4561, ptone/scion#623), so a change to the hub
// agent_defaults reaches an agent at its next start or restart.
//
// It returns nil when there is nothing to send.
func startHubAgentDefaults(d opsettings.AgentDefaultsSettings, autoExposePorts *bool, experiments []string, telemetry *api.TelemetryConfig) *RemoteHubAgentDefaults {
	return remoteHubAgentDefaults(d, autoExposePorts, experiments, telemetry)
}

// withDispatchImageTag returns h with the hub-resolved image_tag set
// (ptone/scion#6625), allocating the wire value when the hub has no other
// default to send. An empty tag returns h unchanged, so when no tag
// applies (imageTagStateOf) the wire is byte-identical to the one without
// the tag. Create, start (resume included) and restart
// all send it, so the broker applies the tag on every path.
func withDispatchImageTag(h *RemoteHubAgentDefaults, tag string) *RemoteHubAgentDefaults {
	if tag == "" {
		return h
	}
	if h == nil {
		h = &RemoteHubAgentDefaults{}
	}
	h.ImageTag = tag
	return h
}

// withDispatchImageDigests returns h with the hub's deploy-time image digest
// map set (ptone/scion#6858 Phase 4), allocating the wire value when the hub
// has no other default to send. An empty map returns h unchanged, keeping
// file-mode and experiment-off wire payloads byte-identical.
func withDispatchImageDigests(h *RemoteHubAgentDefaults, digests map[string]string) *RemoteHubAgentDefaults {
	if len(digests) == 0 {
		return h
	}
	if h == nil {
		h = &RemoteHubAgentDefaults{}
	}
	h.ImageDigests = maps.Clone(digests)
	return h
}

// withDispatchCreateKSA returns h with CreateKSA set when createKSA is true
// (ptone/scion#7966), allocating the wire value when the hub has no other
// default to send. When createKSA is false it returns h unchanged, keeping
// file-mode parity intact.
func withDispatchCreateKSA(h *RemoteHubAgentDefaults, createKSA bool) *RemoteHubAgentDefaults {
	if !createKSA {
		return h
	}
	if h == nil {
		h = &RemoteHubAgentDefaults{}
	}
	h.CreateKSA = true
	return h
}

// withDispatchMappedKSA returns h with MappedKubernetesServiceAccount set when
// ksa is non-empty (ptone/scion#12041), allocating the wire value when the hub
// has no other default to send. When ksa is empty it returns h unchanged,
// keeping file-mode parity intact.
func withDispatchMappedKSA(h *RemoteHubAgentDefaults, ksa string) *RemoteHubAgentDefaults {
	if ksa == "" {
		return h
	}
	if h == nil {
		h = &RemoteHubAgentDefaults{}
	}
	h.MappedKubernetesServiceAccount = ksa
	return h
}

// withDispatchLimitCeilings returns h with LimitCeilings set when ceilings has
// at least one configured ceiling (ptone/scion#9371), allocating the wire
// value when the hub has no other default to send. When ceilings is empty
// (including when the agent_policy.limit_ceilings experiment is off), it
// returns h unchanged so the wire payload is byte-identical to pre-change
// behavior.
func withDispatchLimitCeilings(h *RemoteHubAgentDefaults, ceilings opsettings.AgentLimitsSettings) *RemoteHubAgentDefaults {
	wire := ceilings.ToAPI()
	if wire == nil {
		return h
	}
	if h == nil {
		h = &RemoteHubAgentDefaults{}
	}
	h.LimitCeilings = wire
	return h
}

// withDispatchResourceCeiling returns h with ResourceCeiling set when c is
// non-empty (ptone/scion#12807), allocating the wire value when the hub
// has no other default to send. A nil or empty ceiling (the agent is not
// charged against a shared budget) returns h unchanged, so the wire is
// byte-identical to the one without it.
func withDispatchResourceCeiling(h *RemoteHubAgentDefaults, c *api.ResourceCeiling) *RemoteHubAgentDefaults {
	if c.IsEmpty() {
		return h
	}
	if h == nil {
		h = &RemoteHubAgentDefaults{}
	}
	cp := *c
	h.ResourceCeiling = &cp
	return h
}

// dispatchResourceCeiling is the shared-budget resource ceiling of a
// dispatch of agent (SetBudgetCeilingProvider); nil when no provider is
// wired or the agent is not charged against a shared budget. An error
// means the ceiling cannot be established and the dispatch must not be
// sent (errStartRequestNotSent: nothing reached the broker).
func (d *HTTPAgentDispatcher) dispatchResourceCeiling(ctx context.Context, agent *store.Agent) (*api.ResourceCeiling, error) {
	if d == nil || d.budgetCeilingProvider == nil {
		return nil, nil
	}
	c, err := d.budgetCeilingProvider(ctx, agent)
	if err != nil {
		return nil, fmt.Errorf("failed to establish the shared budget resource ceiling: %w (%w)", err, errStartRequestNotSent)
	}
	return c, nil
}

// resourceCeilingBrokerPrecheck refuses dispatch when the dispatch carries
// a shared-budget resource ceiling (the agent is charged against its
// Runtime Broker's desktopBudget) and the broker does not advertise
// Capabilities.ResourceCeiling: such a broker would resolve its own
// resource tiers above the charge unchecked (ptone/scion#12807). A ceiling
// that cannot be established refuses too.
func (d *HTTPAgentDispatcher) resourceCeilingBrokerPrecheck(ctx context.Context, agent *store.Agent) error {
	ceiling, err := d.dispatchResourceCeiling(ctx, agent)
	if err != nil {
		return err
	}
	if ceiling.IsEmpty() {
		return nil
	}
	if d.store == nil || agent == nil || agent.RuntimeBrokerID == "" {
		return &RuntimeTargetRefusal{
			Code:    api.LaunchCodeResourceCeilingUnsupported,
			Status:  http.StatusPreconditionFailed,
			Message: "the runtime broker does not enforce shared budget resource ceilings; upgrade the runtime broker",
		}
	}
	broker, err := d.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil {
		return fmt.Errorf("failed to load runtime broker for resource ceiling capability check: %w (%w)", err, errStartRequestNotSent)
	}
	if broker == nil || broker.Capabilities == nil || !broker.Capabilities.ResourceCeiling {
		name := agent.RuntimeBrokerID
		if broker != nil && broker.Name != "" {
			name = broker.Name
		}
		return &RuntimeTargetRefusal{
			Code:    api.LaunchCodeResourceCeilingUnsupported,
			Status:  http.StatusPreconditionFailed,
			Message: fmt.Sprintf("the runtime broker does not enforce shared budget resource ceilings (broker %s); upgrade the runtime broker", name),
			Details: map[string]interface{}{"brokerId": agent.RuntimeBrokerID},
		}
	}
	return nil
}

// withDispatchHomeStorage returns h with HomeStorage set when hs has at least
// one configured override field (ptone/scion#12085), allocating the wire value
// when the hub has no other default to send. When hs is empty it returns h
// unchanged so file-mode and unconfigured dispatches remain byte-identical.
func withDispatchHomeStorage(h *RemoteHubAgentDefaults, hs opsettings.HomeStorageSettings) *RemoteHubAgentDefaults {
	wire := hs.ToAPI()
	if wire == nil {
		return h
	}
	if h == nil {
		h = &RemoteHubAgentDefaults{}
	}
	h.HomeStorage = wire
	return h
}

// shouldCreateKSA reports whether the Hub authorizes opt-in broker KSA
// creation for agent's dispatch: hub.k8s_workload_identity_setup is enabled
// in enabledExperiments, the agent's GCP identity mode is "assign", and the
// assigned GCPServiceAccount row is Hub-minted (Managed == true).
func (d *HTTPAgentDispatcher) shouldCreateKSA(ctx context.Context, agent *store.Agent, enabledExperiments []string) bool {
	if d == nil || d.store == nil || agent == nil || agent.AppliedConfig == nil {
		return false
	}
	if !slices.Contains(enabledExperiments, experiments.K8sWorkloadIdentitySetup) {
		return false
	}
	gcpID := agent.AppliedConfig.GCPIdentity
	if gcpID == nil || gcpID.MetadataMode != store.GCPMetadataModeAssign || gcpID.ServiceAccountID == "" {
		return false
	}
	sa, err := d.store.GetGCPServiceAccount(ctx, gcpID.ServiceAccountID)
	if err != nil || sa == nil || !sa.Managed {
		return false
	}
	if gcpID.ServiceAccountEmail != "" && !strings.EqualFold(sa.Email, gcpID.ServiceAccountEmail) {
		return false
	}
	return true
}

// dispatchMappedKSA resolves the Hub-managed Kubernetes ServiceAccount mapped
// to agent's assigned GCP service account on broker
// (broker_settings.kubernetesServiceAccountMappings; ptone/scion#12041).
//
// It short-circuits with "" (zero DB reads) unless agent has GCP identity mode
// "assign" with a non-empty service account email, and the broker has a
// Kubernetes RuntimeTarget. When broker is nil, it looks up agent's
// RuntimeBrokerID from the store only after the agent assign-mode guard
// passes. On store.ErrNotFound it returns ""; on transient DB errors it logs a
// warning and returns "" so the broker falls back to host-file mappings or
// fails closed with identity_not_mapped.
func (d *HTTPAgentDispatcher) dispatchMappedKSA(ctx context.Context, agent *store.Agent, broker *store.RuntimeBroker) string {
	if d == nil || d.store == nil || agent == nil || agent.AppliedConfig == nil {
		return ""
	}
	gcpID := agent.AppliedConfig.GCPIdentity
	if gcpID == nil || gcpID.MetadataMode != store.GCPMetadataModeAssign {
		return ""
	}
	saEmail := strings.ToLower(strings.TrimSpace(gcpID.ServiceAccountEmail))
	if saEmail == "" {
		return ""
	}
	if broker == nil {
		if agent.RuntimeBrokerID == "" {
			return ""
		}
		var err error
		broker, err = d.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) && d.log != nil {
				d.log.Warn("dispatchMappedKSA: failed to load runtime broker",
					"agent_id", agent.ID, "broker_id", agent.RuntimeBrokerID, "error", err)
			}
			return ""
		}
	}
	if broker == nil || broker.RuntimeTarget == nil || broker.RuntimeTarget.Type != config.RuntimeTargetTypeKubernetes {
		return ""
	}
	rec, err := d.store.GetBrokerSettings(ctx, broker.ID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && d.log != nil {
			d.log.Warn("dispatchMappedKSA: failed to load broker settings",
				"agent_id", agent.ID, "broker_id", broker.ID, "error", err)
		}
		return ""
	}
	if rec == nil || len(rec.Settings.KubernetesServiceAccountMappings) == 0 {
		return ""
	}
	return rec.Settings.KubernetesServiceAccountMappings[saEmail]
}

// dispatchImageTag is the image_tag for agent's broker and profile.
func (d *HTTPAgentDispatcher) dispatchImageTag(agent *store.Agent) string {
	return d.ImageTagFor(agentImageRegistryTarget(agent))
}

// dispatchImageDigests is the deploy-time image digest map for this dispatch.
func (d *HTTPAgentDispatcher) dispatchImageDigests() map[string]string {
	return d.ImageDigests()
}

// hubAgentDefaults returns the hub's operational agent_defaults, or the zero
// value when no provider is wired.
func (d *HTTPAgentDispatcher) hubAgentDefaults() opsettings.AgentDefaultsSettings {
	if d.hubAgentDefaultsProvider == nil {
		return opsettings.AgentDefaultsSettings{}
	}
	return d.hubAgentDefaultsProvider()
}

// agentLimitCeilings returns the hub's active agent_limits ceilings, or the
// zero value when no provider is wired or the experiment is off.
func (d *HTTPAgentDispatcher) agentLimitCeilings() opsettings.AgentLimitsSettings {
	if d.agentLimitsProvider == nil {
		return opsettings.AgentLimitsSettings{}
	}
	return d.agentLimitsProvider()
}

// homeStorageOverride returns the hub's active home_storage override, or the
// zero value when no provider is wired or no override is active.
func (d *HTTPAgentDispatcher) homeStorageOverride() opsettings.HomeStorageSettings {
	if d.homeStorageProvider == nil {
		return opsettings.HomeStorageSettings{}
	}
	return d.homeStorageProvider()
}

func copyBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}
