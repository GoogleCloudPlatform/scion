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
	"encoding/json"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/avatars"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/multiidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// AgentKubernetesIdentityView carries the broker-reported Kubernetes pod
// identity from store.AgentEffectiveConfig for the single-agent GET response.
// Populated server-side for privileged viewers only (callers holding
// project.update on the agent's project: super-admin, hub-admin,
// project-owner, project-admin). Omitted for all other callers.
type AgentKubernetesIdentityView struct {
	Namespace          string `json:"namespace,omitempty"`
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
	GCPServiceAccount  string `json:"gcpServiceAccount,omitempty"`
	MetadataMode       string `json:"metadataMode,omitempty"`
}

// AgentEffectiveConfigView carries the broker-reported effective run limits
// (and, for privileged viewers of Kubernetes agents, the resolved Kubernetes
// pod identity) from store.AgentEffectiveConfig for the single-agent GET response.
type AgentEffectiveConfigView struct {
	MaxTurns           int                          `json:"maxTurns,omitempty"`
	MaxModelCalls      int                          `json:"maxModelCalls,omitempty"`
	MaxDuration        string                       `json:"maxDuration,omitempty"`
	LimitsClampedBy    []string                     `json:"limitsClampedBy,omitempty"`
	KubernetesIdentity *AgentKubernetesIdentityView `json:"kubernetesIdentity,omitempty"`
}

// AgentWithCapabilities wraps a store.Agent with capability annotations.
type AgentWithCapabilities struct {
	store.Agent
	Cap                 *Capabilities                    `json:"_capabilities,omitempty"`
	Messageability      interface{}                      `json:"_messageability,omitempty"`
	ResolvedHarness     string                           `json:"resolvedHarness,omitempty"`
	HarnessCapabilities *api.HarnessAdvancedCapabilities `json:"harnessCapabilities,omitempty"`
	CloudLogging        bool                             `json:"cloudLogging,omitempty"`
	// Harness is the resolved harness identifier (e.g. "claude", "gemini-cli",
	// or a custom harness name), used for custom harness badge lookup.
	Harness string `json:"harness,omitempty"`
	// HarnessVendor is the vendor of the agent's harness (harness.Vendor):
	// the model vendor for a single-vendor harness, the harness name for a
	// multi-vendor one, and omitted for a custom or unresolved harness.
	HarnessVendor string `json:"harnessVendor,omitempty"`
	// ModelSize is the model size alias the agent was created with
	// (AppliedConfig.ModelSize), omitted when it has none.
	ModelSize string `json:"modelSize,omitempty"`
	// Editability is set on the single-agent GET only.
	Editability *AgentEditability `json:"editability,omitempty"`
	// EffectiveNextRun is the agent's applied config with its pending
	// config applied (AppliedConfig ⊕ pendingConfig), set on the
	// single-agent GET with ?view=edit only.
	EffectiveNextRun *store.AgentAppliedConfig `json:"effectiveNextRun,omitempty"`
	// EffectiveConfig carries the broker-reported effective run limits for the
	// current run, set on the single-agent GET only when recorded.
	EffectiveConfig *AgentEffectiveConfigView `json:"effectiveConfig,omitempty"`
	// SSHHostKey is the authorized_keys line of the agent's SSH host key,
	// set on the single-agent GET only (agentSSHHostKey).
	SSHHostKey string `json:"sshHostKey,omitempty"`
	// ResolvedTimezone and TimezoneSource are the container TZ the agent's
	// next start gets and the rung that supplies it, as on the PATCH
	// response ("" with source "none" when no TZ is sent). Set on the
	// single-agent GET only, and only for a caller who may view the agent's
	// env, since the zone can come from a TZ env var (ptone/scion#2767).
	// Pointers, so "" still reaches the wire while unset means omitted.
	ResolvedTimezone *string `json:"resolvedTimezone,omitempty"`
	TimezoneSource   *string `json:"timezoneSource,omitempty"`
	// Authority is the agent's authority state (authz_agent_authority_state.go):
	// set on the single-agent GET, and on full-view list items when the
	// request carries include=authority; never for a request made with an
	// agent delegated credential.
	Authority *api.AgentAuthority `json:"authority,omitempty"`
	// Decisions summarizes the agent's active pending-question (decision) state
	// ("open" or "answered"): set on full-view list items when the request
	// carries include=decisions and web.decisions is enabled.
	Decisions *api.AgentDecisionSummary `json:"decisions,omitempty"`
	// WithheldScopes lists ceiling-optional role scopes that the agent's role
	// grants but its delegation chain ceiling currently withholds from minted
	// tokens. Read-only, set on the single-agent GET only (omitted when empty
	// or for a request made with an agent delegated credential).
	WithheldScopes []string `json:"withheldScopes,omitempty"`
	// ActivitySince is when the agent's current activity began while running
	// (nil when not running or unset). Set on the single-agent GET only.
	ActivitySince *time.Time `json:"activitySince,omitempty"`
	// IdleSuspendAt is the hub-computed earliest instant the agent becomes due
	// for idle auto-suspend, or nil when ineligible/blocked/disabled. Set on
	// the single-agent GET only.
	IdleSuspendAt *time.Time `json:"idleSuspendAt,omitempty"`
	// LastReincarnatedAt is when the agent's most recent reincarnation
	// completed (nil if never). Set on single-agent GET and full-view list responses.
	LastReincarnatedAt *time.Time `json:"lastReincarnatedAt,omitempty"`
	// TrajectoryCapture reports the effective Track 2 capture policy for the
	// agent's project and whether the Hub opt-out lock enforces it. Set on the
	// single-agent GET only when experiment tokenomics.trajectory_capture is on.
	TrajectoryCapture *telemetrycontract.TrajectoryCapturePolicyStatus `json:"trajectory_capture,omitempty"`
}

// MarshalJSON implements custom marshaling to avoid shadowing of fields by the embedded store.Agent.
func (a AgentWithCapabilities) MarshalJSON() ([]byte, error) {
	type AgentAlias store.Agent
	return json.Marshal(&struct {
		AgentAlias
		Cap                 *Capabilities                                    `json:"_capabilities,omitempty"`
		Messageability      interface{}                                      `json:"_messageability,omitempty"`
		ResolvedHarness     string                                           `json:"resolvedHarness,omitempty"`
		HarnessCapabilities *api.HarnessAdvancedCapabilities                 `json:"harnessCapabilities,omitempty"`
		CloudLogging        bool                                             `json:"cloudLogging,omitempty"`
		Harness             string                                           `json:"harness,omitempty"`
		HarnessVendor       string                                           `json:"harnessVendor,omitempty"`
		ModelSize           string                                           `json:"modelSize,omitempty"`
		Editability         *AgentEditability                                `json:"editability,omitempty"`
		EffectiveNextRun    *store.AgentAppliedConfig                        `json:"effectiveNextRun,omitempty"`
		EffectiveConfig     *AgentEffectiveConfigView                        `json:"effectiveConfig,omitempty"`
		SSHHostKey          string                                           `json:"sshHostKey,omitempty"`
		ResolvedTimezone    *string                                          `json:"resolvedTimezone,omitempty"`
		TimezoneSource      *string                                          `json:"timezoneSource,omitempty"`
		Authority           *api.AgentAuthority                              `json:"authority,omitempty"`
		Decisions           *api.AgentDecisionSummary                        `json:"decisions,omitempty"`
		WithheldScopes      []string                                         `json:"withheldScopes,omitempty"`
		ActivitySince       *time.Time                                       `json:"activitySince,omitempty"`
		IdleSuspendAt       *time.Time                                       `json:"idleSuspendAt,omitempty"`
		LastReincarnatedAt  *time.Time                                       `json:"lastReincarnatedAt,omitempty"`
		TrajectoryCapture   *telemetrycontract.TrajectoryCapturePolicyStatus `json:"trajectory_capture,omitempty"`
	}{
		AgentAlias:          AgentAlias(a.Agent),
		Cap:                 a.Cap,
		Messageability:      a.Messageability,
		ResolvedHarness:     a.ResolvedHarness,
		HarnessCapabilities: a.HarnessCapabilities,
		CloudLogging:        a.CloudLogging,
		Harness:             a.Harness,
		HarnessVendor:       a.HarnessVendor,
		ModelSize:           a.ModelSize,
		Editability:         a.Editability,
		EffectiveNextRun:    a.EffectiveNextRun,
		EffectiveConfig:     a.EffectiveConfig,
		SSHHostKey:          a.SSHHostKey,
		ResolvedTimezone:    a.ResolvedTimezone,
		TimezoneSource:      a.TimezoneSource,
		Authority:           a.Authority,
		Decisions:           a.Decisions,
		WithheldScopes:      a.WithheldScopes,
		ActivitySince:       a.ActivitySince,
		IdleSuspendAt:       a.IdleSuspendAt,
		LastReincarnatedAt:  a.LastReincarnatedAt,
		TrajectoryCapture:   a.TrajectoryCapture,
	})
}

// UnmarshalJSON implements custom unmarshaling to handle the embedded store.Agent.
func (a *AgentWithCapabilities) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &a.Agent); err != nil {
		return err
	}
	type WrapperFields struct {
		Cap                 *Capabilities                                    `json:"_capabilities,omitempty"`
		Messageability      *AgentMessageabilityDetail                       `json:"_messageability,omitempty"`
		ResolvedHarness     string                                           `json:"resolvedHarness,omitempty"`
		HarnessCapabilities *api.HarnessAdvancedCapabilities                 `json:"harnessCapabilities,omitempty"`
		CloudLogging        bool                                             `json:"cloudLogging,omitempty"`
		Harness             string                                           `json:"harness,omitempty"`
		HarnessVendor       string                                           `json:"harnessVendor,omitempty"`
		ModelSize           string                                           `json:"modelSize,omitempty"`
		Editability         *AgentEditability                                `json:"editability,omitempty"`
		EffectiveNextRun    *store.AgentAppliedConfig                        `json:"effectiveNextRun,omitempty"`
		EffectiveConfig     *AgentEffectiveConfigView                        `json:"effectiveConfig,omitempty"`
		SSHHostKey          string                                           `json:"sshHostKey,omitempty"`
		ResolvedTimezone    *string                                          `json:"resolvedTimezone,omitempty"`
		TimezoneSource      *string                                          `json:"timezoneSource,omitempty"`
		Authority           *api.AgentAuthority                              `json:"authority,omitempty"`
		Decisions           *api.AgentDecisionSummary                        `json:"decisions,omitempty"`
		WithheldScopes      []string                                         `json:"withheldScopes,omitempty"`
		ActivitySince       *time.Time                                       `json:"activitySince,omitempty"`
		IdleSuspendAt       *time.Time                                       `json:"idleSuspendAt,omitempty"`
		LastReincarnatedAt  *time.Time                                       `json:"lastReincarnatedAt,omitempty"`
		TrajectoryCapture   *telemetrycontract.TrajectoryCapturePolicyStatus `json:"trajectory_capture,omitempty"`
	}
	var wrapper WrapperFields
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return err
	}
	a.Cap = wrapper.Cap
	a.Messageability = wrapper.Messageability
	a.ResolvedHarness = wrapper.ResolvedHarness
	a.HarnessCapabilities = wrapper.HarnessCapabilities
	a.CloudLogging = wrapper.CloudLogging
	a.Harness = wrapper.Harness
	a.HarnessVendor = wrapper.HarnessVendor
	a.ModelSize = wrapper.ModelSize
	a.Editability = wrapper.Editability
	a.EffectiveNextRun = wrapper.EffectiveNextRun
	a.EffectiveConfig = wrapper.EffectiveConfig
	a.SSHHostKey = wrapper.SSHHostKey
	a.ResolvedTimezone = wrapper.ResolvedTimezone
	a.TimezoneSource = wrapper.TimezoneSource
	a.Authority = wrapper.Authority
	a.Decisions = wrapper.Decisions
	a.WithheldScopes = wrapper.WithheldScopes
	a.ActivitySince = wrapper.ActivitySince
	a.IdleSuspendAt = wrapper.IdleSuspendAt
	a.LastReincarnatedAt = wrapper.LastReincarnatedAt
	a.TrajectoryCapture = wrapper.TrajectoryCapture
	return nil
}

// ProjectWithCapabilities wraps a store.Project with capability annotations.
type ProjectWithCapabilities struct {
	store.Project
	Cap          *Capabilities `json:"_capabilities,omitempty"`
	CloudLogging bool          `json:"cloudLogging,omitempty"`
}

// MarshalJSON implements custom marshaling to avoid shadowing of fields by the embedded store.Project.
func (p ProjectWithCapabilities) MarshalJSON() ([]byte, error) {
	type ProjectAlias store.Project
	return json.Marshal(&struct {
		ProjectAlias
		Cap          *Capabilities `json:"_capabilities,omitempty"`
		CloudLogging bool          `json:"cloudLogging,omitempty"`
	}{
		ProjectAlias: ProjectAlias(p.Project),
		Cap:          p.Cap,
		CloudLogging: p.CloudLogging,
	})
}

// UnmarshalJSON implements custom unmarshaling to handle the embedded store.Project.
func (p *ProjectWithCapabilities) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &p.Project); err != nil {
		return err
	}
	type WrapperFields struct {
		Cap          *Capabilities `json:"_capabilities,omitempty"`
		CloudLogging bool          `json:"cloudLogging,omitempty"`
	}
	var wrapper WrapperFields
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return err
	}
	p.Cap = wrapper.Cap
	p.CloudLogging = wrapper.CloudLogging
	return nil
}

// TemplateWithCapabilities wraps a store.Template with capability annotations.
type TemplateWithCapabilities struct {
	store.Template
	Cap           *Capabilities                  `json:"_capabilities,omitempty"`
	AvatarPreview *avatars.TemplateAvatarPreview `json:"avatarPreview,omitempty"`
}

// HarnessConfigWithCapabilities wraps a store.HarnessConfig with capability annotations.
// Unlike the other With-Capabilities wrapper types, this one has no field naming
// conflicts, so the embedded struct's default JSON marshaling is sufficient.
type HarnessConfigWithCapabilities struct {
	store.HarnessConfig
	Cap *Capabilities `json:"_capabilities,omitempty"`
}

// MarshalJSON implements custom marshaling to avoid shadowing of fields by the embedded store.Template.
func (t TemplateWithCapabilities) MarshalJSON() ([]byte, error) {
	type TemplateAlias store.Template
	return json.Marshal(&struct {
		TemplateAlias
		Cap           *Capabilities                  `json:"_capabilities,omitempty"`
		AvatarPreview *avatars.TemplateAvatarPreview `json:"avatarPreview,omitempty"`
	}{
		TemplateAlias: TemplateAlias(t.Template),
		Cap:           t.Cap,
		AvatarPreview: t.AvatarPreview,
	})
}

// UnmarshalJSON implements custom unmarshaling to handle embedded store.Template.
func (t *TemplateWithCapabilities) UnmarshalJSON(data []byte) error {
	// store.Template doesn't have UnmarshalJSON, but we call it anyway for consistency
	// and to handle future-proofing if it gets one.
	type TemplateAlias store.Template
	aux := &struct {
		*TemplateAlias
		Cap           *Capabilities                  `json:"_capabilities,omitempty"`
		AvatarPreview *avatars.TemplateAvatarPreview `json:"avatarPreview,omitempty"`
	}{
		TemplateAlias: (*TemplateAlias)(&t.Template),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	t.Cap = aux.Cap
	t.AvatarPreview = aux.AvatarPreview
	return nil
}

// GroupWithCapabilities wraps a store.Group with capability annotations.
type GroupWithCapabilities struct {
	store.Group
	// SCIMManaged is projected onto API responses only when SCIM provisioning
	// is enabled on the Hub and the underlying store.Group is SCIM-managed.
	// store.Group.SCIMExternalID remains json:"-" and is never exposed.
	SCIMManaged bool          `json:"scimManaged,omitempty"`
	Cap         *Capabilities `json:"_capabilities,omitempty"`
}

// MarshalJSON implements custom marshaling to avoid shadowing of fields by the embedded store.Group.
func (g GroupWithCapabilities) MarshalJSON() ([]byte, error) {
	type GroupAlias store.Group
	return json.Marshal(&struct {
		GroupAlias
		SCIMManaged bool          `json:"scimManaged,omitempty"`
		Cap         *Capabilities `json:"_capabilities,omitempty"`
	}{
		GroupAlias:  GroupAlias(g.Group),
		SCIMManaged: g.SCIMManaged,
		Cap:         g.Cap,
	})
}

// UnmarshalJSON implements custom unmarshaling to handle embedded store.Group.
func (g *GroupWithCapabilities) UnmarshalJSON(data []byte) error {
	type GroupAlias store.Group
	aux := &struct {
		*GroupAlias
		SCIMManaged bool          `json:"scimManaged,omitempty"`
		Cap         *Capabilities `json:"_capabilities,omitempty"`
	}{
		GroupAlias: (*GroupAlias)(&g.Group),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	g.SCIMManaged = aux.SCIMManaged
	g.Cap = aux.Cap
	return nil
}

// UserWithCapabilities wraps a store.User with capability annotations.
type UserWithCapabilities struct {
	store.User
	// SCIMManaged is projected onto API responses only when SCIM provisioning
	// is enabled on the Hub and the underlying store.User is SCIM-managed.
	// store.User.SCIMExternalID remains json:"-" and is never exposed.
	SCIMManaged bool `json:"scimManaged,omitempty"`
	// SCIMReactivateBlocked is true when SCIM provisioning is enabled, the user
	// is SCIM-managed and suspended, and local reactivation via PATCH
	// /api/v1/users/{id} would be rejected with 409 scim_managed (i.e. the user
	// is not privileged under isSCIMPrivilegedUser). Omitted when false.
	SCIMReactivateBlocked bool                         `json:"scimReactivateBlocked,omitempty"`
	LinkedIdentities      []multiidentity.IdentityView `json:"linkedIdentities,omitempty"`
	Cap                   *Capabilities                `json:"_capabilities,omitempty"`
}

// MarshalJSON implements custom marshaling to avoid shadowing of fields by the embedded store.User.
func (u UserWithCapabilities) MarshalJSON() ([]byte, error) {
	type UserAlias store.User
	return json.Marshal(&struct {
		UserAlias
		SCIMManaged           bool                         `json:"scimManaged,omitempty"`
		SCIMReactivateBlocked bool                         `json:"scimReactivateBlocked,omitempty"`
		LinkedIdentities      []multiidentity.IdentityView `json:"linkedIdentities,omitempty"`
		Cap                   *Capabilities                `json:"_capabilities,omitempty"`
	}{
		UserAlias:             UserAlias(u.User),
		SCIMManaged:           u.SCIMManaged,
		SCIMReactivateBlocked: u.SCIMReactivateBlocked,
		LinkedIdentities:      u.LinkedIdentities,
		Cap:                   u.Cap,
	})
}

// UnmarshalJSON implements custom unmarshaling to handle embedded store.User.
func (u *UserWithCapabilities) UnmarshalJSON(data []byte) error {
	type UserAlias store.User
	aux := &struct {
		*UserAlias
		SCIMManaged           bool                         `json:"scimManaged,omitempty"`
		SCIMReactivateBlocked bool                         `json:"scimReactivateBlocked,omitempty"`
		LinkedIdentities      []multiidentity.IdentityView `json:"linkedIdentities,omitempty"`
		Cap                   *Capabilities                `json:"_capabilities,omitempty"`
	}{
		UserAlias: (*UserAlias)(&u.User),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	u.SCIMManaged = aux.SCIMManaged
	u.SCIMReactivateBlocked = aux.SCIMReactivateBlocked
	u.LinkedIdentities = aux.LinkedIdentities
	u.Cap = aux.Cap
	return nil
}

// RuntimeBrokerWithCapabilities wraps a store.RuntimeBroker with capability
// annotations and its effective agent capacity (ptone/scion#2061 P2.2,
// design.md §5.6, §5.9). AgentLimit/AgentCount/AgentLimitSource mirror the
// providers listing's projectProviderView fields exactly (same semantics:
// nil limit = unlimited, handlers_env_secrets.go) — both are populated
// through the shared resolveBrokerCapacity/brokerCapacity read model, never
// a second one (AC-P2-10). They carry no additional visibility check beyond
// the existing per-broker ActionRead capability filter in
// listRuntimeBrokers: whoever can already see a broker row sees its
// capacity fields too, the same rule the providers listing uses.
type RuntimeBrokerWithCapabilities struct {
	store.RuntimeBroker
	Cap *Capabilities `json:"_capabilities,omitempty"`
	// AgentLimit is the effective max_agents_per_broker ceiling for this
	// broker. Unset (nil) when unlimited, or when resolution didn't run or
	// failed — see resolveBrokerCapacity.
	AgentLimit *int64 `json:"agentLimit,omitempty"`
	// AgentCount is the number of active max_agents_per_broker reservations
	// held by this broker. Unset (nil) only when resolution didn't run or
	// failed — see resolveBrokerCapacity. Unlike AgentLimit, it is still
	// present (and may be a real, non-zero value) when the broker is
	// unlimited, since AgentLimit's nil there means "no cap", not "no
	// count"; a zero count is reported as 0, not omitted.
	AgentCount *int64 `json:"agentCount,omitempty"`
	// AgentLimitSource is one of the BrokerLimitSource* constants
	// (broker_capacity.go): "broker" | "entitlement" | "hub_default" |
	// "unlimited" | "not_enforced". It is the precedence step that produced
	// the result, not a statement about whether that result is a cap: when
	// the effective limit is <= 0 (unlimited), AgentLimit is absent but
	// AgentLimitSource is still whichever step produced it — "broker" for a
	// settings.maxAgents=0 override, "entitlement" or "hub_default" for a 0
	// binding or default. "unlimited" itself is reserved for
	// effectiveBrokerLimit's other branch — no limit definition or no quota
	// service configured at all — in which case brokerCapacity returns
	// before counting and resolveBrokerCapacity omits all three fields, so
	// "unlimited" is never actually observed here in practice (present in
	// the source constants, not in this field's real values).
	//
	// "not_enforced" (design.md Amendment A1, ptone/scion#2270/P1b, not yet
	// wired as of this field) means the P1b enforcement switch is off.
	// AgentLimit keeps whatever the precedence steps resolved — a cap, or
	// absent when that resolves to unlimited, exactly as in every other
	// source above — but the value is informational only and is not
	// currently enforced by Reserve. Every caller that renders AgentLimit
	// must also render AgentLimitSource, and must show "not_enforced"
	// visibly (not tooltip-only), since a limit shown without that context
	// would look enforced when it is not.
	AgentLimitSource string `json:"agentLimitSource,omitempty"`
	// HostedByThisServer is true when the broker is an embedded broker of
	// the process answering the request: its co-located legacy broker or
	// one of its co-located flat instances. It is per process, so behind a
	// load balancer with several hub replicas it describes the replica
	// that answered. Read-only and display-only; omitted when false.
	HostedByThisServer bool `json:"hostedByThisServer,omitempty"`
	// VersionStatus compares the broker's version with the fleet hub
	// version: match, mismatch or unknown (see brokerVersionStatus).
	// Omitted for a plugin record.
	VersionStatus string `json:"versionStatus,omitempty"`
	// PolicyEligible reports whether this broker is eligible under
	// broker_policy.admin_managed_only (isAdminManagedBroker when the policy
	// is on, or true when the policy is off; ptone/scion#7829 §4.2).
	PolicyEligible bool `json:"policyEligible"`
}

// MarshalJSON implements custom marshaling to avoid shadowing of fields by the embedded store.RuntimeBroker.
func (b RuntimeBrokerWithCapabilities) MarshalJSON() ([]byte, error) {
	type BrokerAlias store.RuntimeBroker
	return json.Marshal(&struct {
		BrokerAlias
		Cap                *Capabilities `json:"_capabilities,omitempty"`
		AgentLimit         *int64        `json:"agentLimit,omitempty"`
		AgentCount         *int64        `json:"agentCount,omitempty"`
		AgentLimitSource   string        `json:"agentLimitSource,omitempty"`
		HostedByThisServer bool          `json:"hostedByThisServer,omitempty"`
		VersionStatus      string        `json:"versionStatus,omitempty"`
		PolicyEligible     bool          `json:"policyEligible"`
	}{
		BrokerAlias:        BrokerAlias(b.RuntimeBroker),
		Cap:                b.Cap,
		AgentLimit:         b.AgentLimit,
		AgentCount:         b.AgentCount,
		AgentLimitSource:   b.AgentLimitSource,
		HostedByThisServer: b.HostedByThisServer,
		VersionStatus:      b.VersionStatus,
		PolicyEligible:     b.PolicyEligible,
	})
}

// UnmarshalJSON implements custom unmarshaling to handle embedded store.RuntimeBroker.
func (b *RuntimeBrokerWithCapabilities) UnmarshalJSON(data []byte) error {
	type BrokerAlias store.RuntimeBroker
	aux := &struct {
		*BrokerAlias
		Cap                *Capabilities `json:"_capabilities,omitempty"`
		AgentLimit         *int64        `json:"agentLimit,omitempty"`
		AgentCount         *int64        `json:"agentCount,omitempty"`
		AgentLimitSource   string        `json:"agentLimitSource,omitempty"`
		HostedByThisServer bool          `json:"hostedByThisServer,omitempty"`
		VersionStatus      string        `json:"versionStatus,omitempty"`
		PolicyEligible     bool          `json:"policyEligible"`
	}{
		BrokerAlias: (*BrokerAlias)(&b.RuntimeBroker),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	b.Cap = aux.Cap
	b.AgentLimit = aux.AgentLimit
	b.AgentCount = aux.AgentCount
	b.AgentLimitSource = aux.AgentLimitSource
	b.HostedByThisServer = aux.HostedByThisServer
	b.VersionStatus = aux.VersionStatus
	b.PolicyEligible = aux.PolicyEligible
	return nil
}
