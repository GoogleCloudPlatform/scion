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

// Package projecttransfer implements portable project template bundle
// collection (export) and planning (import) as a pure Hub area with no
// dependency on pkg/hub.
package projecttransfer

import "sort"

// SettingValueType describes the typed representation of a portable setting
// in the bundle manifest's settings map.
type SettingValueType string

const (
	SettingTypeString SettingValueType = "string"
	SettingTypeInt    SettingValueType = "int"
	SettingTypeBool   SettingValueType = "bool"
	// SettingTypeObject represents a structured object setting in the bundle
	// manifest. Structured settings registered with SettingTypeObject must carry
	// yaml struct tags (not only json tags, since projectbundle.Write uses
	// gopkg.in/yaml.v3) and be covered end-to-end through Collector.Collect ->
	// projectbundle.Write -> projectbundle.Read -> Plan ->
	// validateAndPrepareImportedSettings.
	SettingTypeObject SettingValueType = "object"
)

// SettingPortability classifies one project setting annotation key for
// portable bundle export and import (design-1174.md §5.2).
type SettingPortability struct {
	// AnnotationKey is the store.Project.Annotations key (scion.io/*).
	AnnotationKey string
	// APIKey is the JSON/YAML key name used in the bundle manifest settings map.
	APIKey string
	// ValueType is the typed YAML/JSON representation for portable settings.
	ValueType SettingValueType
	// Portable reports whether this setting is exported and imported in bundles.
	Portable bool
	// ClampRole reports whether the setting is an agent authorization role that
	// must be clamped to the importing caller's grantable role on import.
	ClampRole bool
	// AddsProfileRequirement reports whether a non-empty value adds an entry to
	// requirements.profiles on export.
	AddsProfileRequirement bool
	// Reason explains why a non-portable setting is excluded from bundles.
	Reason string
}

// ProjectSettingPortability classifies every key in pkg/hub's
// projectSettingKeys. A hub-side exhaustiveness test fails if any key in
// projectSettingKeys is absent here or if any stale key remains.
var ProjectSettingPortability = map[string]SettingPortability{
	// Portable settings (22 keys).
	"scion.io/default-template": {
		AnnotationKey: "scion.io/default-template",
		APIKey:        "defaultTemplate",
		Portable:      true,
	},
	"scion.io/default-harness-config": {
		AnnotationKey: "scion.io/default-harness-config",
		APIKey:        "defaultHarnessConfig",
		Portable:      true,
	},
	"scion.io/default-harness-auth": {
		AnnotationKey: "scion.io/default-harness-auth",
		APIKey:        "defaultHarnessAuth",
		Portable:      true,
	},
	"scion.io/default-model": {
		AnnotationKey: "scion.io/default-model",
		APIKey:        "defaultModel",
		Portable:      true,
	},
	"scion.io/default-thinking-level": {
		AnnotationKey: "scion.io/default-thinking-level",
		APIKey:        "defaultThinkingLevel",
		ValueType:     SettingTypeInt,
		Portable:      true,
	},
	"scion.dev/template-overrides": {
		AnnotationKey: "scion.dev/template-overrides",
		APIKey:        "templateOverrides",
		ValueType:     SettingTypeObject,
		Portable:      true,
	},
	"scion.io/telemetry-enabled": {
		AnnotationKey: "scion.io/telemetry-enabled",
		APIKey:        "telemetryEnabled",
		ValueType:     SettingTypeBool,
		Portable:      true,
	},
	"scion.io/trajectory-capture": {
		AnnotationKey: "scion.io/trajectory-capture",
		APIKey:        "trajectoryCapture",
		Portable:      true,
	},
	"scion.io/auto-expose-ports-enabled": {
		AnnotationKey: "scion.io/auto-expose-ports-enabled",
		APIKey:        "autoExposePortsEnabled",
		ValueType:     SettingTypeBool,
		Portable:      true,
	},
	"scion.io/active-profile": {
		AnnotationKey:          "scion.io/active-profile",
		APIKey:                 "activeProfile",
		Portable:               true,
		AddsProfileRequirement: true,
	},
	"scion.io/default-max-turns": {
		AnnotationKey: "scion.io/default-max-turns",
		APIKey:        "defaultMaxTurns",
		ValueType:     SettingTypeInt,
		Portable:      true,
	},
	"scion.io/default-max-model-calls": {
		AnnotationKey: "scion.io/default-max-model-calls",
		APIKey:        "defaultMaxModelCalls",
		ValueType:     SettingTypeInt,
		Portable:      true,
	},
	"scion.io/default-max-duration": {
		AnnotationKey: "scion.io/default-max-duration",
		APIKey:        "defaultMaxDuration",
		Portable:      true,
	},
	"scion.io/default-resources-cpu-request": {
		AnnotationKey: "scion.io/default-resources-cpu-request",
		APIKey:        "defaultResourcesCpuRequest",
		Portable:      true,
	},
	"scion.io/default-resources-memory-request": {
		AnnotationKey: "scion.io/default-resources-memory-request",
		APIKey:        "defaultResourcesMemoryRequest",
		Portable:      true,
	},
	"scion.io/default-resources-cpu-limit": {
		AnnotationKey: "scion.io/default-resources-cpu-limit",
		APIKey:        "defaultResourcesCpuLimit",
		Portable:      true,
	},
	"scion.io/default-resources-memory-limit": {
		AnnotationKey: "scion.io/default-resources-memory-limit",
		APIKey:        "defaultResourcesMemoryLimit",
		Portable:      true,
	},
	"scion.io/default-resources-disk": {
		AnnotationKey: "scion.io/default-resources-disk",
		APIKey:        "defaultResourcesDisk",
		Portable:      true,
	},
	"scion.io/max-agent-role": {
		AnnotationKey: "scion.io/max-agent-role",
		APIKey:        "maxAgentRole",
		Portable:      true,
		ClampRole:     true,
	},
	"scion.io/default-agent-role": {
		AnnotationKey: "scion.io/default-agent-role",
		APIKey:        "defaultAgentRole",
		Portable:      true,
		ClampRole:     true,
	},
	"scion.io/default-installation-agent-role": {
		AnnotationKey: "scion.io/default-installation-agent-role",
		APIKey:        "defaultInstallationAgentRole",
		Portable:      true,
		ClampRole:     true,
	},
	"scion.io/usage-unmeasured-policy": {
		AnnotationKey: "scion.io/usage-unmeasured-policy",
		APIKey:        "usageUnmeasuredPolicy",
		Portable:      true,
	},

	// Non-portable settings (4 keys — Hub-specific GCP identity identifiers).
	"scion.io/default-gcp-identity-mode": {
		AnnotationKey: "scion.io/default-gcp-identity-mode",
		Portable:      false,
		Reason:        "Hub-specific GCP identity configuration",
	},
	"scion.io/default-gcp-identity-service-account-id": {
		AnnotationKey: "scion.io/default-gcp-identity-service-account-id",
		Portable:      false,
		Reason:        "Hub-specific GCP service account identifier",
	},
	"scion.io/default-gcp-identity-service-account-id-by-profile": {
		AnnotationKey: "scion.io/default-gcp-identity-service-account-id-by-profile",
		Portable:      false,
		Reason:        "Hub-specific GCP service account identifiers by profile",
	},
	"scion.io/default-gcp-identity-service-account-id-by-broker": {
		AnnotationKey: "scion.io/default-gcp-identity-service-account-id-by-broker",
		Portable:      false,
		Reason:        "Hub-specific Runtime Broker and GCP service account identifiers",
	},

	// Non-portable settings (3 keys — Hub-specific System One evaluation instances).
	"scion.io/system-one-evaluation": {
		AnnotationKey: "scion.io/system-one-evaluation",
		Portable:      false,
		Reason:        "Hub-specific System One evaluation configuration",
	},
	"scion.io/system-one-evaluation-instances": {
		AnnotationKey: "scion.io/system-one-evaluation-instances",
		Portable:      false,
		Reason:        "Hub-specific System One instance identifiers",
	},
	"scion.io/system-one-evaluation-default-instance": {
		AnnotationKey: "scion.io/system-one-evaluation-default-instance",
		Portable:      false,
		Reason:        "Hub-specific System One default instance identifier",
	},
}

// ClassifyProjectSetting looks up the portability classification of an
// annotation key.
func ClassifyProjectSetting(annotationKey string) (SettingPortability, bool) {
	p, ok := ProjectSettingPortability[annotationKey]
	return p, ok
}

// EffectiveValueType returns the setting's value type, defaulting to
// SettingTypeString when ValueType is empty.
func (sp SettingPortability) EffectiveValueType() SettingValueType {
	if sp.ValueType == "" {
		return SettingTypeString
	}
	return sp.ValueType
}

// PortableSettingByAPIKey looks up a portable setting classification by its
// manifest APIKey name (e.g. "defaultModel"). Returns false for unknown or
// non-portable keys.
func PortableSettingByAPIKey(apiKey string) (SettingPortability, bool) {
	for _, sp := range ProjectSettingPortability {
		if sp.Portable && sp.APIKey == apiKey {
			return sp, true
		}
	}
	return SettingPortability{}, false
}

// CheckAllProjectSettingKeysClassified compares authoritativeKeys (pkg/hub's
// projectSettingKeys) against ProjectSettingPortability and returns any
// unclassified keys and any stale keys no longer in authoritativeKeys.
func CheckAllProjectSettingKeysClassified(authoritativeKeys []string) (unclassified, stale []string) {
	authSet := make(map[string]bool, len(authoritativeKeys))
	for _, k := range authoritativeKeys {
		authSet[k] = true
		if _, ok := ProjectSettingPortability[k]; !ok {
			unclassified = append(unclassified, k)
		}
	}
	for k := range ProjectSettingPortability {
		if !authSet[k] {
			stale = append(stale, k)
		}
	}
	sort.Strings(unclassified)
	sort.Strings(stale)
	return unclassified, stale
}
