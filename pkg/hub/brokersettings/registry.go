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

// Package brokersettings is the key registry for the general per-broker
// settings mechanism (ptone/scion#2061 P2, ptone/scion#2177, design.md
// §5.1). Each field of store.BrokerSettings corresponds to exactly one
// KeyDef here, keyed by its JSON name. Adding a new per-broker setting is
// one new struct field on store.BrokerSettings plus one new KeyDef: the GET,
// PATCH, and PUT handlers (pkg/hub/broker_settings_handlers.go) work
// generically off this registry, rejecting any key not listed here with 400.
package brokersettings

import (
	"fmt"
	"maps"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop/budget"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Scope identifies the authorization target and credential policy for writing
// a broker-settings key.
type Scope string

const (
	// ScopeHubQuota targets the hub-scoped quota resource (quota.update,
	// session JWT or scoped UAT).
	ScopeHubQuota Scope = "hub_quota"
	// ScopeBroker targets the runtime broker resource itself (broker.update,
	// interactive session or dev credential only, subject to test-admin
	// containment).
	ScopeBroker Scope = "broker"
)

// MaxKubernetesServiceAccountMappings bounds the number of GSA -> KSA entries
// stored in a single broker's settings document.
const MaxKubernetesServiceAccountMappings = 256

// KeyDef describes one key in the broker settings document.
type KeyDef struct {
	// Name is the JSON key, exactly as it appears in the settings document
	// (design.md §5.4: `{"settings": {"<Name>": ...}}`).
	Name string
	// Description is shown in the web UI and API docs.
	Description string
	// Permission is the permission required to write this key (design.md
	// §5.3). Declared per key, rather than once for the whole endpoint, so
	// broker-scoped settings can use broker.update (editable by the broker's
	// own owner) while hub-quota settings require quota.update.
	Permission string
	// Scope identifies the authorization target and credential policy for
	// writing this key.
	Scope Scope
}

// MaxAgents is a per-broker override of the max_agents_per_broker quota. nil
// means "inherit" (fall through to the entitlement engine / hub-wide default);
// 0 means unlimited; a positive value may be lower than the hub-wide default
// or any system-scoped entitlement binding (design.md §5.2, P2-D3).
var MaxAgents = KeyDef{
	Name:        "maxAgents",
	Description: "Maximum concurrently live agents on this broker. 0 means unlimited; unset inherits the hub-wide default.",
	Permission:  "quota.update",
	Scope:       ScopeHubQuota,
}

// KubernetesServiceAccountMappings maps GCP service account emails (GSA) to
// Kubernetes ServiceAccount names (KSA) for GCP identity mode "assign" on
// Kubernetes Runtime Brokers (ptone/scion#12041).
var KubernetesServiceAccountMappings = KeyDef{
	Name:        "kubernetesServiceAccountMappings",
	Description: "Maps GCP service account emails (GSA) to Kubernetes ServiceAccount names (KSA) for GCP identity mode assign on Kubernetes Runtime Brokers.",
	Permission:  "broker.update",
	Scope:       ScopeBroker,
}

// DesktopDrain is the operator-set drain of a broker's desktop workload
// (ptone/scion#12807): while true, no new desktop is placed on the broker,
// explicit placement included; existing desktops keep streaming, control,
// cleanup and delete, and the broker's agent launches are unaffected. It is
// persisted in the settings document, which the broker heartbeat never
// writes, so a heartbeat cannot clear it.
var DesktopDrain = KeyDef{
	Name:        "desktopDrain",
	Description: "Drain the broker's desktop workload: refuse new desktop placement (explicit placement included) while keeping existing desktops running; agent launches are unaffected. Heartbeats never change it.",
	Permission:  "broker.update",
	Scope:       ScopeBroker,
}

// DesktopBudget is a broker's shared CPU/memory budget for desktops and
// agents (ptone/scion#12807, pkg/desktop/budget.BrokerBudget). Unset means
// no shared budget (legacy slot-count desktops and count-only agent quota).
var DesktopBudget = KeyDef{
	Name:        "desktopBudget",
	Description: "Shared CPU (millicores) and memory (MiB) budget for desktops and agents on this broker, with host headroom, per-class ceilings and workload default charges. Unset means no shared budget.",
	Permission:  "broker.update",
	Scope:       ScopeBroker,
}

// allKeys lists every registered key in deterministic order.
var allKeys = []KeyDef{
	MaxAgents,
	KubernetesServiceAccountMappings,
	DesktopDrain,
	DesktopBudget,
}

// registry indexes every known key by name, for the "unknown key -> 400"
// check in the PUT and PATCH handlers.
var registry = map[string]KeyDef{
	MaxAgents.Name:                        MaxAgents,
	KubernetesServiceAccountMappings.Name: KubernetesServiceAccountMappings,
	DesktopDrain.Name:                     DesktopDrain,
	DesktopBudget.Name:                    DesktopBudget,
}

// All returns every registered broker-settings key in deterministic order.
func All() []KeyDef {
	out := make([]KeyDef, len(allKeys))
	copy(out, allKeys)
	return out
}

// Lookup returns the KeyDef for name, or ok=false if name is not a known
// broker-settings key.
func Lookup(name string) (def KeyDef, ok bool) {
	def, ok = registry[name]
	return def, ok
}

// ValidateMaxAgents validates a decoded maxAgents value. nil (inherit) is
// always valid; otherwise it must be >= 0 (0 means unlimited).
func ValidateMaxAgents(value *int64) error {
	if value != nil && *value < 0 {
		return fmt.Errorf("maxAgents must be >= 0 (0 means unlimited)")
	}
	return nil
}

// NormalizeKubernetesServiceAccountMappings canonicalizes empty maps ({} or
// nil) to nil so JSON omitempty omits empty settings and diffing is
// deterministic. Non-empty maps are shallow-cloned.
func NormalizeKubernetesServiceAccountMappings(mappings map[string]string) map[string]string {
	if len(mappings) == 0 {
		return nil
	}
	return maps.Clone(mappings)
}

// ValidateKubernetesServiceAccountMappings enforces the entry cap and
// canonical GSA-email / KSA-name validation for kubernetesServiceAccountMappings.
// Empty/nil maps are always valid (they represent clearing the setting).
func ValidateKubernetesServiceAccountMappings(mappings map[string]string) error {
	if len(mappings) == 0 {
		return nil
	}
	if len(mappings) > MaxKubernetesServiceAccountMappings {
		return fmt.Errorf("kubernetesServiceAccountMappings cannot exceed %d entries (got %d)", MaxKubernetesServiceAccountMappings, len(mappings))
	}
	return config.ValidateKubernetesServiceAccountMappings(mappings)
}

// DesktopBudgetModel converts a settings-document budget to the admission
// model. nil in, nil out.
func DesktopBudgetModel(b *store.BrokerDesktopBudget) *budget.BrokerBudget {
	if b == nil {
		return nil
	}
	return &budget.BrokerBudget{
		AllocatableCPUMillis: b.AllocatableCPUMillis,
		AllocatableMemoryMiB: b.AllocatableMemoryMiB,
		HeadroomCPUMillis:    b.HeadroomCPUMillis,
		HeadroomMemoryMiB:    b.HeadroomMemoryMiB,
		DesktopDefault:       budget.Charge{CPUMillis: b.DesktopDefaultCPUMillis, MemoryMiB: b.DesktopDefaultMemoryMiB},
		AgentDefault:         budget.Charge{CPUMillis: b.AgentDefaultCPUMillis, MemoryMiB: b.AgentDefaultMemoryMiB},
		Desktops:             budget.ClassCeiling{MaxCount: b.MaxDesktops, MaxCPUMillis: b.MaxDesktopCPUMillis, MaxMemoryMiB: b.MaxDesktopMemoryMiB},
		Agents:               budget.ClassCeiling{MaxCount: b.MaxAgents, MaxCPUMillis: b.MaxAgentCPUMillis, MaxMemoryMiB: b.MaxAgentMemoryMiB},
	}
}

// ValidateDesktopBudget validates a decoded desktopBudget value. nil (no
// shared budget) is always valid; otherwise the budget must admit work
// (budget.BrokerBudget.Validate), so a document can never store a budget
// the ledger would refuse as unknown capacity.
func ValidateDesktopBudget(b *store.BrokerDesktopBudget) error {
	if b == nil {
		return nil
	}
	if err := DesktopBudgetModel(b).Validate(); err != nil {
		return fmt.Errorf("desktopBudget: %w", err)
	}
	return nil
}

// ChangedKeys returns the registry KeyDef for every field that differs between
// oldSettings and newSettings, in deterministic registry order.
func ChangedKeys(oldSettings, newSettings store.BrokerSettings) []KeyDef {
	var changed []KeyDef
	if !int64PtrEqual(oldSettings.MaxAgents, newSettings.MaxAgents) {
		changed = append(changed, MaxAgents)
	}
	if !maps.Equal(
		NormalizeKubernetesServiceAccountMappings(oldSettings.KubernetesServiceAccountMappings),
		NormalizeKubernetesServiceAccountMappings(newSettings.KubernetesServiceAccountMappings),
	) {
		changed = append(changed, KubernetesServiceAccountMappings)
	}
	if oldSettings.DesktopDrain != newSettings.DesktopDrain {
		changed = append(changed, DesktopDrain)
	}
	if !desktopBudgetEqual(oldSettings.DesktopBudget, newSettings.DesktopBudget) {
		changed = append(changed, DesktopBudget)
	}
	return changed
}

func desktopBudgetEqual(a, b *store.BrokerDesktopBudget) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
