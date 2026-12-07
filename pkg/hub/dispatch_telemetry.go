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
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Telemetry delivery (ptone/scion#4222).
//
// The agent record holds only what the requester asked for: create no longer
// writes the hub telemetry default, the project telemetry policy or any
// template telemetry into InlineConfig. Each dispatch (create, provision,
// start, restart) builds the telemetry it sends from three live sources and
// the requester's original input:
//
//   - the hub telemetry default (settings telemetry, hubTelemetryProvider);
//   - the project policy (projectSettingTelemetryEnabled, projectTelemetryPolicy);
//   - the requester's telemetry, read from CreateInputs.InlineConfig (the
//     create request plus explicit edits), never from the stored
//     InlineConfig, which older hubs filled with a hub-default copy.
//
// Requester telemetry is on/off only, for every broker: its other fields
// are dropped with a create warning (warnRequesterTelemetryDropped). Every
// broker receives the same delivery, as separate tiers (ptone/scion#4224):
//
//   - the hub default in HubAgentDefaults.Telemetry (added by the
//     hub-defaults builder, see wireTelemetry);
//   - the policy in TelemetryPolicy;
//   - the requester's on/off as SCION_TELEMETRY_ENABLED (the requester flag
//     tier, below policy).
//
// InlineConfig.Telemetry is never sent. The ladder is broker settings < hub
// default < requester on/off < project policy. A broker older than the
// templateTiers capability (TS-2a) ignores the two unknown fields, so its
// agents get only the broker's own settings telemetry plus the requester's
// on/off (it maps SCION_TELEMETRY_ENABLED to its override); dispatch is not
// refused, and the heartbeat handler warns once per broker
// (warnBrokerWithoutTemplateTiers).
//
// Template telemetry reaches no broker by any hub path (ptone/scion#4524).

// envTelemetryEnabled is the requester's telemetry on/off flag.
const envTelemetryEnabled = "SCION_TELEMETRY_ENABLED"

// ErrCodeTelemetryEnforcedByHub is returned when a caller tries to disable
// telemetry while the hub operator has enforced telemetry fleet-wide.
const ErrCodeTelemetryEnforcedByHub = "telemetry_enforced_by_hub"

// configDisablesTelemetry reports whether cfg explicitly disables telemetry
// via config.telemetry.enabled=false or a non-truthy SCION_TELEMETRY_ENABLED
// env entry (matching the broker's resolveTelemetryOverride, which treats any
// value other than "true" or "1" as disabled).
func configDisablesTelemetry(cfg *api.ScionConfig) (string, bool) {
	if cfg == nil {
		return "", false
	}
	if cfg.Telemetry != nil && cfg.Telemetry.Enabled != nil && !*cfg.Telemetry.Enabled {
		return "config.telemetry.enabled", true
	}
	if cfg.Env != nil {
		if v, ok := cfg.Env[envTelemetryEnabled]; ok {
			trimmed := strings.TrimSpace(v)
			if trimmed != "true" && trimmed != "1" {
				return "config.env." + envTelemetryEnabled, true
			}
		}
	}
	return "", false
}

// agentHasStoredTelemetryFalse reports whether agent's requester-stored
// telemetry (CreateInputs.InlineConfig.Telemetry) is already explicitly
// disabled, so an unchanged PATCH resend is allowed (mirroring project
// settings PUT I1). Non-requester AppliedConfig.InlineConfig.Telemetry is
// intentionally ignored so a copied non-requester false cannot be echoed as
// requester intent while hub enforcement is active.
func agentHasStoredTelemetryFalse(agent *store.Agent) bool {
	if agent == nil || agent.AppliedConfig == nil {
		return false
	}
	if t := requesterTelemetry(agent.AppliedConfig); t != nil && t.Enabled != nil && !*t.Enabled {
		return true
	}
	return false
}

// writeTelemetryEnforcedRefusal writes a 400 telemetry_enforced_by_hub error
// when a caller tries to disable telemetry on an agent while hub enforcement
// is active.
func writeTelemetryEnforcedRefusal(w http.ResponseWriter, field string) {
	writeError(w, http.StatusBadRequest, ErrCodeTelemetryEnforcedByHub,
		"telemetry is enforced by the hub operator and cannot be disabled for this agent",
		map[string]interface{}{"field": field})
}

// telemetryEnforcementPrecheck refuses dispatch when hub-level telemetry
// enforcement is active and the target runtime broker does not report the
// templateTiers capability required to apply TelemetryPolicy.
func (d *HTTPAgentDispatcher) telemetryEnforcementPrecheck(ctx context.Context, agent *store.Agent) error {
	if d.telemetryEnforcedProvider == nil || !d.telemetryEnforcedProvider() {
		return nil
	}
	if agent == nil || agent.RuntimeBrokerID == "" || d.store == nil {
		return nil
	}
	broker, err := d.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("resolve runtime broker %s for telemetry enforcement check: %w", agent.RuntimeBrokerID, err)
	}
	if broker != nil && (broker.Capabilities == nil || !broker.Capabilities.TemplateTiers) {
		slog.Warn("Dispatch refused: runtime broker lacks templateTiers capability required for enforced telemetry",
			"agent_id", agent.ID,
			"broker_id", agent.RuntimeBrokerID,
			"code", api.LaunchCodeTelemetryEnforcementUnsupported)
		return &RuntimeTargetRefusal{
			Code:    api.LaunchCodeTelemetryEnforcementUnsupported,
			Status:  http.StatusPreconditionFailed,
			Message: "the runtime broker does not support enforced telemetry; upgrade the broker",
			Details: map[string]interface{}{
				"brokerId":   agent.RuntimeBrokerID,
				"capability": "templateTiers",
			},
		}
	}
	return nil
}

// writeTelemetryEnforcementExperimentDisabled writes the 412 experiment_disabled
// refusal when saving telemetry.enforced=true while experiment
// agent_policy.telemetry_enforcement is off.
func writeTelemetryEnforcementExperimentDisabled(w http.ResponseWriter) {
	writeError(w, http.StatusPreconditionFailed, ErrCodeExperimentDisabled,
		"telemetry.enforced is not enabled on this Hub (experiment "+experiments.AgentPolicyTelemetryEnforcement+" is off)",
		map[string]interface{}{"experiment": experiments.AgentPolicyTelemetryEnforcement})
}

// telemetryGCPCredentialsSecretName is the well-known file secret name that
// delivers a GCP service account key for sciontool telemetry export.
const telemetryGCPCredentialsSecretName = "scion-telemetry-gcp-credentials"

// gcpTelemetryBlockedWithoutCredentialsWarning is surfaced on dispatch when
// GCP cloud telemetry is enabled for an agent in metadata mode block without
// the telemetry credentials secret.
const gcpTelemetryBlockedWithoutCredentialsWarning = "cloud telemetry is enabled for GCP, but this agent's metadata mode is block and the scion-telemetry-gcp-credentials secret is missing; cloud export will be disabled. Assign a service account (--service-account) or configure the scion-telemetry-gcp-credentials hub secret."

// telemetryDispatch is the telemetry one dispatch delivers.
type telemetryDispatch struct {
	// hubDefault is the hub's settings telemetry; nil when none.
	hubDefault *api.TelemetryConfig
	// policy is the project's telemetry on/off; nil when none.
	policy *bool
	// requester is the requester's original telemetry; nil when none.
	requester *api.TelemetryConfig
}

// projectTelemetryPolicy returns the project's projectSettingTelemetryEnabled
// annotation as a policy, or nil when it is unset or not a valid bool.
func projectTelemetryPolicy(project *store.Project) *bool {
	if project == nil || project.Annotations == nil {
		return nil
	}
	val, ok := project.Annotations[projectSettingTelemetryEnabled]
	if !ok {
		return nil
	}
	b, err := strconv.ParseBool(val)
	if err != nil {
		return nil
	}
	return &b
}

// requesterTelemetry returns the requester's own telemetry for ac: the
// create request's (or an explicit edit's) InlineConfig.Telemetry from
// CreateInputs. An agent with no CreateInputs has no trustworthy record of
// it (its stored InlineConfig.Telemetry may be a hub, project or template
// copy), so it has none.
func requesterTelemetry(ac *store.AgentAppliedConfig) *api.TelemetryConfig {
	if ac == nil || ac.CreateInputs == nil || ac.CreateInputs.InlineConfig == nil {
		return nil
	}
	return ac.CreateInputs.InlineConfig.Telemetry
}

// requesterTelemetryDroppedFields names the fields of a requester telemetry
// block, other than enabled, that no broker receives.
func requesterTelemetryDroppedFields(t *api.TelemetryConfig) []string {
	if t == nil {
		return nil
	}
	var out []string
	if t.Cloud != nil {
		out = append(out, "cloud")
	}
	if t.Hub != nil {
		out = append(out, "hub")
	}
	if t.Local != nil {
		out = append(out, "local")
	}
	if t.Filter != nil {
		out = append(out, "filter")
	}
	if len(t.Resource) > 0 {
		out = append(out, "resource")
	}
	sort.Strings(out)
	return out
}

// requesterTelemetryDroppedWarning is the create warning for requester
// telemetry fields other than enabled.
func requesterTelemetryDroppedWarning(fields []string) string {
	return fmt.Sprintf("telemetry %s in the agent config ignored: an agent sets telemetry on or off only (the rest comes from settings)",
		strings.Join(fields, ", "))
}

// dispatchTelemetry resolves the telemetry for one dispatch of agent.
// policy is the project policy (projectDispatchInfo.telemetryPolicy).
func (d *HTTPAgentDispatcher) dispatchTelemetry(agent *store.Agent, policy *bool) telemetryDispatch {
	t := telemetryDispatch{
		policy:    policy,
		requester: requesterTelemetry(agent.AppliedConfig),
	}
	if d.telemetryEnforcedProvider != nil && d.telemetryEnforcedProvider() {
		enforced := true
		t.policy = &enforced
	}
	if d.hubTelemetryProvider != nil {
		t.hubDefault = d.hubTelemetryProvider()
	}
	return t
}

// inlineConfig returns the InlineConfig to send for stored (the agent's
// AppliedConfig.InlineConfig): a shallow copy with Telemetry cleared, since
// telemetry travels only as tiers. stored is never modified. Nil when stored
// is nil.
func (t telemetryDispatch) inlineConfig(stored *api.ScionConfig) *api.ScionConfig {
	if stored == nil {
		return nil
	}
	out := *stored
	out.Telemetry = nil
	return &out
}

// wireTelemetry is the hub telemetry default the hub-defaults builder
// (remoteHubAgentDefaults / startHubAgentDefaults) puts in
// HubAgentDefaults.Telemetry: a copy with Hub-only Retention cleared, nil when
// there is none.
func (t telemetryDispatch) wireTelemetry() *api.TelemetryConfig {
	if t.hubDefault == nil {
		return nil
	}
	c := *t.hubDefault
	c.Retention = nil
	return &c
}

// telemetryPolicy is the TelemetryPolicy wire value: a copy of the project
// policy, nil when there is none.
func (t telemetryDispatch) telemetryPolicy() *bool {
	if t.policy == nil {
		return nil
	}
	v := *t.policy
	return &v
}

// injectRequesterEnabled delivers the requester's telemetry on/off as
// SCION_TELEMETRY_ENABLED, unless env already sets the key (an explicit env
// flag from the requester). The broker ranks it below the project policy; a
// broker older than templateTiers maps it to its own telemetry override.
func (t telemetryDispatch) injectRequesterEnabled(env map[string]string, classifications *map[string]api.EnvKind) {
	if t.requester == nil || t.requester.Enabled == nil || env == nil {
		return
	}
	if _, ok := env[envTelemetryEnabled]; ok {
		return
	}
	env[envTelemetryEnabled] = strconv.FormatBool(*t.requester.Enabled)
	classifyEnv(classifications, envTelemetryEnabled, api.EnvKindPlain)
}

// hubTelemetryDefault returns a copy of the hub's settings telemetry config,
// or nil when there is none. It is the hub telemetry default dispatch sends
// (hubTelemetryProvider).
func (s *Server) hubTelemetryDefault() *api.TelemetryConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.config.TelemetryConfig == nil {
		return nil
	}
	c := *s.config.TelemetryConfig
	return &c
}

// telemetryEnforced reports whether hub-level telemetry enforcement is active:
// both experiment agent_policy.telemetry_enforcement and opsettings
// telemetry.enforced must be on. Single reader across the Hub.
func (s *Server) telemetryEnforced() bool {
	if !s.experimentEnabled(experiments.AgentPolicyTelemetryEnforcement) {
		return false
	}
	s.mu.RLock()
	enforced := s.config.TelemetryEnforced
	s.mu.RUnlock()
	return enforced
}

// warnRequesterTelemetryDropped adds a create warning when the requester's
// telemetry sets fields other than enabled: no broker receives them, only
// the on/off (injectRequesterEnabled).
func (s *Server) warnRequesterTelemetryDropped(ctx context.Context, agent *store.Agent) {
	if agent == nil {
		return
	}
	if fields := requesterTelemetryDroppedFields(requesterTelemetry(agent.AppliedConfig)); len(fields) > 0 {
		addDispatchWarnings(ctx, requesterTelemetryDroppedWarning(fields))
	}
}

// brokerWithoutTemplateTiersWarning is the WARN for a broker whose heartbeat
// capabilities lack templateTiers.
func brokerWithoutTemplateTiersWarning(name string) string {
	return fmt.Sprintf("runtime broker %s does not report the templateTiers capability; hub telemetry defaults and project telemetry policy are not applied to its agents. Upgrade the broker.", name)
}

// warnBrokerWithoutTemplateTiers logs, at WARN and once per broker per
// process, that the broker's heartbeat capabilities lack templateTiers: such
// a broker (older than TS-2a) ignores the telemetry tiers every dispatch
// sends, and its agents get only its own settings telemetry. It is called
// from the heartbeat handler, where the evidence arrives (on a multi-replica
// hub, heartbeats and dispatches can reach different replicas). A heartbeat
// without capabilities says nothing and is not warned about; neither is
// registration, which never carries templateTiers. Dispatch is never refused
// (ptone/scion#4224).
func (s *Server) warnBrokerWithoutTemplateTiers(brokerID, brokerName string, caps *store.BrokerCapabilities) {
	if caps == nil || caps.TemplateTiers || brokerID == "" {
		return
	}
	if _, warned := s.brokerTemplateTiersWarned.LoadOrStore(brokerID, struct{}{}); warned {
		return
	}
	name := brokerName
	if name == "" {
		name = brokerID
	}
	s.agentLifecycleLog.Warn(brokerWithoutTemplateTiersWarning(name), "broker_id", brokerID)
}

// isGCPCloudEnabled reports whether this dispatch has telemetry enabled and
// configured for GCP-native cloud export.
func (t telemetryDispatch) isGCPCloudEnabled() bool {
	if t.hubDefault == nil || t.hubDefault.Cloud == nil {
		return false
	}
	if t.hubDefault.Cloud.Enabled != nil && !*t.hubDefault.Cloud.Enabled {
		return false
	}
	if t.hubDefault.Cloud.Provider != "gcp" {
		return false
	}
	if t.policy != nil {
		return *t.policy
	}
	if t.requester != nil && t.requester.Enabled != nil {
		return *t.requester.Enabled
	}
	if t.hubDefault.Enabled != nil {
		return *t.hubDefault.Enabled
	}
	return true
}

func hasTelemetryGCPCredentials(env map[string]string, secrets []ResolvedSecret) bool {
	if env != nil && strings.TrimSpace(env["SCION_OTEL_GCP_CREDENTIALS"]) != "" {
		return true
	}
	for _, s := range secrets {
		if s.Name == telemetryGCPCredentialsSecretName && s.Type == store.SecretTypeFile && s.Source == store.ScopeHub {
			return true
		}
	}
	return false
}

// dispatchRuntimeType returns the resolved runtime type for agent's dispatch
// target, using the broker's stored profile when available and falling back to
// agent.Runtime.
func (d *HTTPAgentDispatcher) dispatchRuntimeType(ctx context.Context, agent *store.Agent) string {
	if agent == nil {
		return ""
	}
	var profileName string
	if agent.AppliedConfig != nil {
		profileName = agent.AppliedConfig.Profile
	}
	if d.store != nil && agent.RuntimeBrokerID != "" {
		if broker, err := d.store.GetRuntimeBroker(ctx, agent.RuntimeBrokerID); err == nil && broker != nil {
			if _, typ, ok := resolveAgentRuntimeProfileType(broker, profileName); ok && typ != "" {
				return typ
			}
		}
	}
	return agent.Runtime
}

// effectiveDispatchGCPMetadataMode mirrors the broker's effectiveGCPMetadataMode
// resolution: nil or empty MetadataMode defaults to block on non-Kubernetes
// runtimes and passthrough on Kubernetes. A passthrough grant constrained by
// RequireLocalRuntime folds to block on non-local runtimes.
func (d *HTTPAgentDispatcher) effectiveDispatchGCPMetadataMode(ctx context.Context, agent *store.Agent) string {
	if agent == nil {
		return ""
	}
	runtimeType := d.dispatchRuntimeType(ctx, agent)
	var mode string
	var requireLocal bool
	if agent.AppliedConfig != nil && agent.AppliedConfig.GCPIdentity != nil {
		mode = agent.AppliedConfig.GCPIdentity.MetadataMode
		requireLocal = agent.AppliedConfig.GCPIdentity.RequireLocalRuntime
	}
	if mode == "" {
		if isKubernetesRuntimeType(runtimeType) {
			return store.GCPMetadataModePassthrough
		}
		return store.GCPMetadataModeBlock
	}
	if mode == store.GCPMetadataModePassthrough && requireLocal && runtimeType != "" && !gcp.LocalOnlyProfileTypes[runtimeType] {
		return store.GCPMetadataModeBlock
	}
	return mode
}

// warnGCPTelemetryBlockedWithoutCredentials adds a dispatch warning when GCP
// cloud telemetry is enabled for an agent whose effective metadata mode is
// block without the scion-telemetry-gcp-credentials secret.
func (d *HTTPAgentDispatcher) warnGCPTelemetryBlockedWithoutCredentials(ctx context.Context, agent *store.Agent, tel telemetryDispatch, env map[string]string, secrets []ResolvedSecret) {
	if agent == nil {
		return
	}
	if d.effectiveDispatchGCPMetadataMode(ctx, agent) != store.GCPMetadataModeBlock {
		return
	}
	if !tel.isGCPCloudEnabled() {
		return
	}
	if hasTelemetryGCPCredentials(env, secrets) {
		return
	}
	addDispatchWarnings(ctx, gcpTelemetryBlockedWithoutCredentialsWarning)
}
