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

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/util/fsutil"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/providers/rawbytes"
	"github.com/knadh/koanf/v2"
	yamlv3 "gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ResolveHarnessConfig looks up a named harness config and merges profile-level overrides.
// If profileName is empty, ActiveProfile is used. If the config name is not found in the
// settings map, an empty HarnessConfigEntry is used as the base (profile overrides still apply).
//
// On a flat instance view (ForFlatInstance) the instance's agent_defaults
// take the profile's place: its volumes and its harness_overrides.<hc> are
// applied over the same harness_configs.<hc> base, and profileName is not
// used.
func (vs *VersionedSettings) ResolveHarnessConfig(profileName, harnessConfigName string) (HarnessConfigEntry, error) {
	// The reserved built-in "shell" execution container ignores all settings
	// and profile overlays (harness_configs.shell.*, profiles.*.harness_overrides.shell.*,
	// and profile volumes) so nothing can shadow or inject into it
	// (ptone/scion#8812 §3.2, §14).
	if harnessConfigName == ShellHarnessConfigName {
		return HarnessConfigEntry{}, fmt.Errorf("harness-config %q is reserved and ignores settings/profile overlays", ShellHarnessConfigName)
	}
	if vs != nil && vs.flat != nil {
		result := vs.HarnessConfigs[harnessConfigName]
		d := vs.flat.Defaults
		if d.Volumes != nil {
			result.Volumes = append(result.Volumes, d.Volumes...)
		}
		if override, ok := d.HarnessOverrides[harnessConfigName]; ok {
			result = applyHarnessOverride(result, override)
		}
		return result, nil
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}

	baseConfig := vs.HarnessConfigs[harnessConfigName]

	profile, ok := vs.Profiles[profileName]
	if !ok {
		return baseConfig, nil
	}

	result := baseConfig

	// profiles.<name>.env is deliberately NOT merged here. It was removed in
	// Gap 3 ("G3-full") as a breaking change, on this rationale from the
	// product owner:
	//
	//	"settings schema has gotten pretty rich, need to pare down the number
	//	 of control and injection points, profiles are already a bit
	//	 problematic in other ways in the architecture."
	//
	// This is the ONLY statement of intent for the removal, which is why it
	// is recorded here and not only in the CHANGELOG. Do not restore the
	// merge because a caller appears to want profile env: the removal is the
	// feature, not an oversight.
	//
	// Note what this does NOT remove. profiles.<name>.harness_overrides.<hc>.env
	// below is a different key with a different blast radius and is still
	// merged. Volumes are also untouched.
	//
	// Pinned by TestResolveHarnessConfig_ProfileEnvNotMerged (pkg/config) and
	// TestResolveAuthEnvOverlay_ProfileEnvNoLongerArrivesViaHarnessConfig
	// (pkg/agent). Both leave harness_overrides UNSET for the key under test:
	// this removes a rank that is not the top of its ladder, and a middle-rank
	// removal is invisible whenever a higher rank is populated.

	// Merge profile-level volumes
	if profile.Volumes != nil {
		result.Volumes = append(result.Volumes, profile.Volumes...)
	}

	// Apply harness overrides from the profile
	if profile.HarnessOverrides != nil {
		if override, ok := profile.HarnessOverrides[harnessConfigName]; ok {
			result = applyHarnessOverride(result, override)
		}
	}

	return result, nil
}

// applyHarnessOverride returns result with one harness override applied:
// a profile's harness_overrides.<hc>, or on a flat instance its
// agent_defaults.harness_overrides.<hc>. override is only read.
func applyHarnessOverride(result HarnessConfigEntry, override V1HarnessOverride) HarnessConfigEntry {
	if override.Image != "" {
		result.Image = override.Image
	}
	if override.ImagePullPolicy != "" {
		result.ImagePullPolicy = override.ImagePullPolicy
	}
	if override.User != "" {
		result.User = override.User
	}
	if override.AuthSelectedType != "" {
		result.AuthSelectedType = override.AuthSelectedType
	}
	// profiles.<name>.harness_overrides.<hc>.env SURVIVES G3-full, which
	// removed profiles.<name>.env (see ResolveHarnessConfig) but deliberately
	// stopped here.
	//
	// This is now the only profiles-scoped env injection point left, and it
	// is the TOP-RANKED env source in ResolveHarnessConfig — merged after the
	// base, so it outranks harness_configs.<hc>.env. Removing it too was ruled
	// against on reversibility: retiring this rank later is additive, while
	// restoring it after shipping would be a revert of a documented breaking
	// change. A flat instance's agent_defaults.harness_overrides.<hc>.env
	// takes the same rank.
	//
	// It is NOT the migration path for the removed profiles.<name>.env.
	// That is harness_configs.<hc>.env, a different, top-level key, which
	// survives independently of this one.
	if override.Env != nil {
		result.Env = mergeMaps(result.Env, override.Env)
	}
	if override.Volumes != nil {
		result.Volumes = append(result.Volumes, override.Volumes...)
	}
	return result
}

// ResolveRuntime resolves the runtime config for a profile.
// Returns the runtime config, the effective runtime type, and any error.
// If profileName is empty, ActiveProfile is used; when the hub settings
// overlay replaced the profiles map and ActiveProfile is not one of them,
// the only stored profile is used when there is exactly one (the overlay
// sets ActiveProfile to it); with zero or several, the error is an
// *ActiveProfileError naming the configured value and the stored profiles.
// A named profile missing
// from an overlaid map gives a *StoredProfileNotFoundError naming it and
// the stored profiles. When the overlay supplied the profiles and the
// resolved profile names a runtime the runtimes do not define, the error
// is a *StoredProfileRuntimeNotFoundError (ptone/scion#4889).
// The runtime type is V1RuntimeConfig.Type if set, otherwise the map key name.
func (vs *VersionedSettings) ResolveRuntime(profileName string) (V1RuntimeConfig, string, error) {
	if profileName == "" {
		if vs.activeProfileErr != nil {
			return V1RuntimeConfig{}, "", vs.activeProfileErr
		}
		profileName = vs.ActiveProfile
	}
	profile, ok := vs.Profiles[profileName]
	if !ok {
		if vs.storedProfileNames != nil {
			return V1RuntimeConfig{}, "", &StoredProfileNotFoundError{Requested: profileName, Available: vs.storedProfileNames, Retained: vs.retainedProfileNames}
		}
		return V1RuntimeConfig{}, "", fmt.Errorf("profile %q not found", profileName)
	}
	rtConfig, ok := vs.Runtimes[profile.Runtime]
	if !ok {
		if vs.storedProfileNames != nil {
			return V1RuntimeConfig{}, "", &StoredProfileRuntimeNotFoundError{Profile: profileName, Runtime: profile.Runtime, Available: sortedNames(vs.Runtimes)}
		}
		return V1RuntimeConfig{}, "", fmt.Errorf("runtime %q not found for profile %q", profile.Runtime, profileName)
	}

	// Resolve the effective runtime type: explicit Type field, or map key name
	runtimeType := rtConfig.Type
	if runtimeType == "" {
		runtimeType = profile.Runtime
	}

	return rtConfig, runtimeType, nil
}

// missingSchemaVersionWarning is emitted when a settings file is loaded as v1
// only because its runtime entries use v1-only keys (v1RuntimeIndicatorKeys).
var missingSchemaVersionWarning = `settings.yaml contains v1 runtime fields (` + strings.Join(v1RuntimeIndicatorKeys, ", ") + `) but is missing 'schema_version: "1"'; add it as the first line to silence this warning`

// ResolveSharedDirDefaults returns the settings-level Kubernetes shared-dir
// PVC defaults (storage class and size) for a profile. Each field is
// resolved independently: the profile's value wins, otherwise the value on
// the profile's runtime entry is used. Empty means "not set in settings".
// If profileName is empty, ActiveProfile is used. An unknown profile
// yields empty values; a profile naming a missing runtime entry yields the
// profile's own values only.
//
// These are defaults only. A template's or agent's kubernetes block
// (api.KubernetesConfig.SharedDirStorageClass / SharedDirSize) wins over
// both; see ApplySharedDirDefaults.
func (vs *VersionedSettings) ResolveSharedDirDefaults(profileName string) (storageClass, size string) {
	storageClass, size, _ = vs.ResolveSharedDirDefaultsWithSource(profileName)
	return storageClass, size
}

// ResolveSharedDirDefaultsWithSource is ResolveSharedDirDefaults that also
// returns the settings key the size came from
// ("profiles.NAME.shared_dir_size" or "runtimes.NAME.shared_dir_size"), so
// an error about the value can name where it is set. sizeKey is empty when
// size is empty. On a flat instance view (ForFlatInstance) the values come
// from the instance's runtime_target instead, and sizeKey is
// "server.broker.instances[KEY].runtime_target.shared_dir_size".
func (vs *VersionedSettings) ResolveSharedDirDefaultsWithSource(profileName string) (storageClass, size, sizeKey string) {
	if vs == nil {
		return "", "", ""
	}
	if vs.flat != nil {
		// Flat instance: the instance's runtime_target takes the profile
		// and runtime-entry rung; no profile is consulted. There is no
		// lower settings rung, so unset means the runtime default.
		t := vs.flat.Target
		if t.SharedDirSize != "" {
			sizeKey = vs.flat.path("runtime_target.shared_dir_size")
		}
		return t.SharedDirStorageClass, t.SharedDirSize, sizeKey
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	profile, ok := vs.Profiles[profileName]
	if !ok {
		return "", "", ""
	}
	storageClass, size = profile.SharedDirStorageClass, profile.SharedDirSize
	if size != "" {
		sizeKey = "profiles." + profileName + ".shared_dir_size"
	}
	if rt, ok := vs.Runtimes[profile.Runtime]; ok {
		if storageClass == "" {
			storageClass = rt.SharedDirStorageClass
		}
		if size == "" && rt.SharedDirSize != "" {
			size = rt.SharedDirSize
			sizeKey = "runtimes." + profile.Runtime + ".shared_dir_size"
		}
	}
	return storageClass, size, sizeKey
}

// ResolveProfileValue returns a per-profile setting with the standard
// precedence used by per-profile overrides: the profile's own value, else
// the value on the profile's runtime entry. The zero value of T means
// "not set" at that level. key is the settings key name used to build the
// returned source ("profiles.NAME.KEY" or "runtimes.NAME.KEY"). If
// profileName is empty, vs.ActiveProfile is used. A nil vs, an unknown
// profile, or a profile and runtime entry that both leave the value unset
// yield the zero value and an empty source, meaning the caller's global
// value applies. Because the zero value means "not set", a bool or numeric
// key cannot express an explicit false or 0 override with T = bool or
// int; for such keys use a pointer type (for example T = *bool), so nil
// means unset.
//
// Example, for a string key:
//
//	v, src := ResolveProfileValue(vs, profile, "shared_dir_storage_backend",
//		func(p V1ProfileConfig) string { return p.SharedDirStorageBackend },
//		func(r V1RuntimeConfig) string { return r.SharedDirStorageBackend })
//
// Call it on settings whose source matches the key's scope: keys that a
// project must not set should be read from LoadGlobalSettings or
// LoadGlobalSettingsWithOverlay, not from project-merged settings.
func ResolveProfileValue[T comparable](vs *VersionedSettings, profileName, key string,
	fromProfile func(V1ProfileConfig) T, fromRuntime func(V1RuntimeConfig) T) (value T, source string) {
	var zero T
	if vs == nil {
		return zero, ""
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	profile, ok := vs.Profiles[profileName]
	if !ok {
		return zero, ""
	}
	if v := fromProfile(profile); v != zero {
		return v, "profiles." + profileName + "." + key
	}
	if rt, ok := vs.Runtimes[profile.Runtime]; ok {
		if v := fromRuntime(rt); v != zero {
			return v, "runtimes." + profile.Runtime + "." + key
		}
	}
	return zero, ""
}

// ResolveProfileSetting is ResolveProfileValue for string settings, where
// "" means not set.
func (vs *VersionedSettings) ResolveProfileSetting(profileName, key string,
	fromProfile func(V1ProfileConfig) string, fromRuntime func(V1RuntimeConfig) string) (value, source string) {
	return ResolveProfileValue(vs, profileName, key, fromProfile, fromRuntime)
}

// SharedDirNamePattern is the shared dir name rule of api.ValidateSharedDirs
// as a regular expression, for the settings schemas.
const SharedDirNamePattern = `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`

// ValidateSharedDirSize checks that a shared_dir_size value parses as a
// positive Kubernetes resource quantity (for example 10Gi or 1Ti). Empty is
// valid and means "not set".
func ValidateSharedDirSize(size string) error {
	if size == "" {
		return nil
	}
	q, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("invalid shared_dir_size %q: must be a Kubernetes quantity such as 10Gi or 1Ti", size)
	}
	if q.Sign() <= 0 {
		return fmt.Errorf("invalid shared_dir_size %q: must be a positive Kubernetes quantity such as 10Gi or 1Ti", size)
	}
	return nil
}

// ResolveKubernetesServiceAccountMapping returns the Kubernetes ServiceAccount
// (KSA) name mapped to gsaEmail for profileName's runtime, and whether a
// mapping was found. gsaEmail is lower-cased before lookup — GCP service
// account emails are lowercase, and ValidateKubernetesServiceAccountMappings
// rejects any settings entry whose key is not, so both sides of the lookup
// are guaranteed lowercase and a caller does not need to normalize first.
//
// A profile-level entry for gsaEmail takes precedence over a runtime-level
// entry for the same gsaEmail — the same profile-overrides precedence
// SettingsImageRegistry already applies, here evaluated per map key instead of
// as a whole-value override, since this setting is a map rather than a
// scalar. A profile with no entry for gsaEmail (including an empty-string
// value, treated as unset) falls through to the runtime-level entry, rather
// than that GSA having no mapping at all. profileName "" resolves to
// vs.ActiveProfile, matching ResolveRuntime and SettingsImageRegistry. If
// ResolveRuntime cannot resolve profileName's runtime (unknown profile or
// runtime), this returns false, the same as no mapping being found — callers
// that need to distinguish "no mapping" from "settings error" should call
// ResolveRuntime themselves first.
//
// Scion never creates, annotates, or binds a KSA returned from
// kubernetes_service_account_mappings: an explicit mapping must already exist
// and already be bound to gsaEmail via Workload Identity, out of band, by the
// operator (see docs-site/.../ha/setup-gcp.md). Opt-in broker KSA creation
// (CreateServiceAccounts) applies only to the conventional <gsa-account-id>
// KSA when neither a mapping nor annotation discovery matches.
//
// This is the profileName-only convenience form: it resolves profileName's
// own runtime entry name internally (via ResolveRuntime) before delegating
// to ResolveKubernetesServiceAccountMappingForSelection. A caller that
// already knows both the effective profile name AND the runtime entry name a
// dispatch resolved to — e.g. the broker, which gets both from one shared
// resolver so this lookup cannot use a different profile/runtime than the
// rest of the dispatch did — should call
// ResolveKubernetesServiceAccountMappingForSelection directly instead,
// because a ForceRuntime-selected dispatch has a runtime entry but no
// profile at all, which this form cannot express.
func (vs *VersionedSettings) ResolveKubernetesServiceAccountMapping(profileName, gsaEmail string) (string, bool) {
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	runtimeEntryName := ""
	if profile, ok := vs.Profiles[profileName]; ok {
		runtimeEntryName = profile.Runtime
	}
	return vs.ResolveKubernetesServiceAccountMappingForSelection(profileName, runtimeEntryName, gsaEmail)
}

// ResolveKubernetesServiceAccountMappingForSelection resolves the KSA mapped
// to gsaEmail for an explicit runtime selection: profileName (if non-empty)
// is checked first, at the profile level; runtimeEntryName (if non-empty) is
// checked next, at the runtime level (the `runtimes:` map key — not the
// runtime type). Either may be empty independently: a ForceRuntime-selected
// dispatch has a runtime entry but no profile at all, and this function
// still resolves correctly from the runtime entry alone in that case.
// Returns false if neither argument is non-empty, or if neither lookup finds
// a non-empty entry for gsaEmail (which is lower-cased before matching, the
// same as ResolveKubernetesServiceAccountMapping).
//
// An empty-string value at the profile level is treated as no entry and
// falls through to the runtime level, rather than as a mapping to an empty
// KSA name: the JSON schema (settings-v1.schema.json) already rejects an
// empty value for any mapping written through a schema-validated path (the
// Admin server-config API, `scion config validate`), so this fall-through
// only matters for a hand-edited file written outside that path. Treating
// it as "unset" there — instead of returning ("", true) and letting an
// empty KSA name reach dispatch — keeps a stray blank entry from silently
// becoming a different failure mode (an empty ServiceAccountName on the pod
// spec) than the one an operator gets from every other malformed entry
// (ValidateKubernetesServiceAccountMappings's actionable error at the point
// of use).
func (vs *VersionedSettings) ResolveKubernetesServiceAccountMappingForSelection(profileName, runtimeEntryName, gsaEmail string) (string, bool) {
	gsaEmail = strings.ToLower(gsaEmail)
	if profileName != "" {
		if profile, ok := vs.Profiles[profileName]; ok {
			if ksa, ok := profile.KubernetesServiceAccountMappings[gsaEmail]; ok && ksa != "" {
				return ksa, true
			}
		}
	}
	if runtimeEntryName != "" {
		if rtConfig, ok := vs.Runtimes[runtimeEntryName]; ok {
			if ksa, ok := rtConfig.KubernetesServiceAccountMappings[gsaEmail]; ok && ksa != "" {
				return ksa, true
			}
		}
	}
	return "", false
}

// KubernetesServiceAccountMappingGSAs returns, sorted, every GSA email that
// ResolveKubernetesServiceAccountMappingForSelection(profileName,
// runtimeEntryName, gsa) resolves to a KSA: the union of the profile-level
// and runtime-entry-level kubernetes_service_account_mappings keys with a
// non-empty value. Keys that are not lowercase are left out, since the
// resolver lowercases the GSA before the lookup and so never matches them.
// The result is nil when nothing is mapped.
//
// A broker reports this set per profile to the Hub (BrokerProfile
// ServiceAccountMappings), which uses it to warn about registered GSAs no
// profile maps (ptone/scion#3329 phase 2).
func (vs *VersionedSettings) KubernetesServiceAccountMappingGSAs(profileName, runtimeEntryName string) []string {
	if vs == nil {
		return nil
	}
	seen := map[string]bool{}
	add := func(m map[string]string) {
		for gsa, ksa := range m {
			if ksa != "" && gsa == strings.ToLower(gsa) {
				seen[gsa] = true
			}
		}
	}
	if profileName != "" {
		if profile, ok := vs.Profiles[profileName]; ok {
			add(profile.KubernetesServiceAccountMappings)
		}
	}
	if runtimeEntryName != "" {
		if rtConfig, ok := vs.Runtimes[runtimeEntryName]; ok {
			add(rtConfig.KubernetesServiceAccountMappings)
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for gsa := range seen {
		out = append(out, gsa)
	}
	sort.Strings(out)
	return out
}

// ProfileRuntimeType returns the runtime entry key profileName references
// and that entry's resolved runtime type: the entry's explicit Type, else
// the key itself (the same rule as ResolveRuntime, but a key with no
// matching entry still resolves to the key rather than failing). ok is
// false when the profile is not in these settings or names no runtime.
func (vs *VersionedSettings) ProfileRuntimeType(profileName string) (runtimeKey, runtimeType string, ok bool) {
	if vs == nil {
		return "", "", false
	}
	profile, found := vs.Profiles[profileName]
	if !found || profile.Runtime == "" {
		return "", "", false
	}
	runtimeType = profile.Runtime
	if rt, found := vs.Runtimes[profile.Runtime]; found && rt.Type != "" {
		runtimeType = rt.Type
	}
	return profile.Runtime, runtimeType, true
}

// ProfileKubernetesSAMappings describes profileName for the GSA-mapping
// early warning (ptone/scion#3329 phase 2): the GSAs it maps to a KSA
// (KubernetesServiceAccountMappingGSAs over the profile and the runtime
// entry it selects), and whether its runtime is Kubernetes. The runtime type
// is the entry's Type, or the entry key when Type is unset, so a custom key
// such as "gke" with type kubernetes counts. known is false when the
// profile is not in these settings (for example a broker's synthetic
// "default" profile) or names no runtime entry, and the other results are
// then empty.
func (vs *VersionedSettings) ProfileKubernetesSAMappings(profileName string) (gsas []string, isKubernetes, known bool) {
	if vs == nil {
		return nil, false, false
	}
	profile, ok := vs.Profiles[profileName]
	if !ok || profile.Runtime == "" {
		// A profile without a runtime entry cannot be resolved here; the
		// caller treats it as unknown.
		return nil, false, false
	}
	runtimeType := profile.Runtime
	if rt, ok := vs.Runtimes[profile.Runtime]; ok && rt.Type != "" {
		runtimeType = rt.Type
	}
	switch runtimeType {
	// The same names the Hub treats as Kubernetes (isKubernetesRuntimeType).
	case "kubernetes", "k8s", "remote":
		return vs.KubernetesServiceAccountMappingGSAs(profileName, profile.Runtime), true, true
	default:
		return nil, false, true
	}
}

// ResolveKubernetesBlockServiceAccountForSelection returns the Kubernetes
// ServiceAccount a GCP identity "block" pod runs as for an explicit runtime
// selection, and whether one is configured. profileName (if non-empty) is
// checked first, then runtimeEntryName (the `runtimes:` map key), the same
// order as ResolveKubernetesServiceAccountMappingForSelection. An empty
// value is treated as unset. When this returns false, the pod runs as the
// namespace's default ServiceAccount.
func (vs *VersionedSettings) ResolveKubernetesBlockServiceAccountForSelection(profileName, runtimeEntryName string) (string, bool) {
	if vs == nil {
		return "", false
	}
	if profileName != "" {
		if profile, ok := vs.Profiles[profileName]; ok && profile.KubernetesBlockServiceAccount != "" {
			return profile.KubernetesBlockServiceAccount, true
		}
	}
	if runtimeEntryName != "" {
		if rtConfig, ok := vs.Runtimes[runtimeEntryName]; ok && rtConfig.KubernetesBlockServiceAccount != "" {
			return rtConfig.KubernetesBlockServiceAccount, true
		}
	}
	return "", false
}

// KubernetesProfilesWithoutBlockServiceAccount returns, sorted, the names of
// the profiles whose runtime entry is Kubernetes and for which
// ResolveKubernetesBlockServiceAccountForSelection finds no block
// ServiceAccount. A GCP identity "block" pod under such a profile runs as
// the namespace's default ServiceAccount. The runtime type is the entry's
// Type, or the entry key when Type is unset, as in
// ProfileKubernetesSAMappings.
func (vs *VersionedSettings) KubernetesProfilesWithoutBlockServiceAccount() []string {
	if vs == nil {
		return nil
	}
	var out []string
	for name, profile := range vs.Profiles {
		if profile.Runtime == "" {
			continue
		}
		runtimeType := profile.Runtime
		if rt, ok := vs.Runtimes[profile.Runtime]; ok && rt.Type != "" {
			runtimeType = rt.Type
		}
		switch runtimeType {
		case "kubernetes", "k8s", "remote":
		default:
			continue
		}
		if _, ok := vs.ResolveKubernetesBlockServiceAccountForSelection(name, profile.Runtime); !ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// ValidateKubernetesBlockServiceAccount checks that name is a valid
// Kubernetes ServiceAccount name (a DNS-1123 subdomain). The schema enforces
// the same pattern; this is the point-of-use check for settings that did not
// pass through the schema validator, such as a hand-edited settings.yaml.
func ValidateKubernetesBlockServiceAccount(name string) error {
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return fmt.Errorf("kubernetes_block_service_account: %q is not a valid Kubernetes ServiceAccount name: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// WorkloadIdentityPoolSuffix ends every GKE Workload Identity pool name.
const WorkloadIdentityPoolSuffix = ".svc.id.goog"

// workloadIdentityPoolProject matches a GCP project ID: 6-30 characters,
// lowercase letters, digits and hyphens, starting with a letter and not
// ending with a hyphen. A domain-scoped project ("example.com:my-project")
// has its own pool form and is not accepted.
var workloadIdentityPoolProject = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// WorkloadIdentityPoolPattern is ValidateWorkloadIdentityPool as a JSON
// schema pattern (the empty string allowed), shared by
// settings-v1.schema.json and the admin settings registry.
const WorkloadIdentityPoolPattern = `^$|^[a-z][a-z0-9-]{4,28}[a-z0-9]\.svc\.id\.goog$`

// ValidateWorkloadIdentityPool checks that pool is a GKE Workload Identity
// pool name, "<project-id>.svc.id.goog". An empty pool is valid (unset).
func ValidateWorkloadIdentityPool(pool string) error {
	if pool == "" {
		return nil
	}
	project, ok := strings.CutSuffix(pool, WorkloadIdentityPoolSuffix)
	if !ok || !workloadIdentityPoolProject.MatchString(project) {
		return fmt.Errorf("workload_identity_pool: %q is not a Workload Identity pool; use <cluster-project-id>%s", pool, WorkloadIdentityPoolSuffix)
	}
	return nil
}

// ResolveKubernetesNamespace returns the namespace configured on the
// runtimeEntryName entry of the runtimes: map, and whether one is set.
// Profiles carry no namespace of their own: a profile that needs a
// different namespace selects a runtime entry that sets it. When this
// returns false, the Kubernetes runtime's own default namespace applies.
//
// GCP identity mode "assign" on Kubernetes resolves the Workload Identity
// principal as the (namespace, KSA) pair, so the namespace is read from the
// same operator settings as the KSA mapping rather than from a request- or
// template-supplied field.
func (vs *VersionedSettings) ResolveKubernetesNamespace(runtimeEntryName string) (string, bool) {
	if runtimeEntryName != "" {
		if rtConfig, ok := vs.Runtimes[runtimeEntryName]; ok && rtConfig.Namespace != "" {
			return rtConfig.Namespace, true
		}
	}
	return "", false
}

// ProjectSettingsHasKubernetesServiceAccountMappings reports whether a
// project's OWN settings.yaml — read directly, never merged with the
// broker's global settings the way LoadEffectiveSettings/LoadVersionedSettings
// merge them for every other lookup — sets
// kubernetes_service_account_mappings on the named profile or runtime entry.
// This exists only to let a caller warn an operator that the setting there
// has no effect: ResolveKubernetesServiceAccountMappingForSelection reads
// this mapping only from the broker's own global settings, by design, and a
// project-level entry for the same runtime/profile name is invisible to it —
// not merely overridden. A plain LoadEffectiveSettings(projectPath) call
// cannot detect this on its own: koanf layers the project file on top of the
// already-loaded global one, so a key the project file never mentions still
// reads back from the global layer underneath it, indistinguishable from the
// project having set the same value itself.
//
// Best-effort: a missing or unreadable project settings file, or one in a
// split-storage external location this does not resolve, returns false, not
// an error — this exists only to produce an operator-facing warning, not to
// change any dispatch outcome.
func ProjectSettingsHasKubernetesServiceAccountMappings(projectPath, runtimeEntryName, profileName string) bool {
	raw, ok := readProjectOwnSettings(projectPath)
	if !ok {
		return false
	}
	var probe struct {
		Profiles map[string]struct {
			KubernetesServiceAccountMappings map[string]string `yaml:"kubernetes_service_account_mappings" json:"kubernetes_service_account_mappings"`
		} `yaml:"profiles" json:"profiles"`
		Runtimes map[string]struct {
			KubernetesServiceAccountMappings map[string]string `yaml:"kubernetes_service_account_mappings" json:"kubernetes_service_account_mappings"`
		} `yaml:"runtimes" json:"runtimes"`
	}
	if err := unmarshalSettingsYAML(raw, &probe); err != nil {
		return false
	}
	if profileName != "" {
		if p, ok := probe.Profiles[profileName]; ok && len(p.KubernetesServiceAccountMappings) > 0 {
			return true
		}
	}
	if runtimeEntryName != "" {
		if rt, ok := probe.Runtimes[runtimeEntryName]; ok && len(rt.KubernetesServiceAccountMappings) > 0 {
			return true
		}
	}
	return false
}

// ProjectSettingsHasWorkloadIdentityPool reports whether a project's OWN
// settings.yaml sets workload_identity_pool on the named runtime entry.
// Like ProjectSettingsHasKubernetesServiceAccountMappings it exists only so
// a caller can warn that the setting has no effect there: the pool is read
// only from the broker's global settings. Best-effort: an unreadable file
// returns false.
func ProjectSettingsHasWorkloadIdentityPool(projectPath, runtimeEntryName string) bool {
	if runtimeEntryName == "" {
		return false
	}
	raw, ok := readProjectOwnSettings(projectPath)
	if !ok {
		return false
	}
	var probe struct {
		Runtimes map[string]struct {
			WorkloadIdentityPool string `yaml:"workload_identity_pool" json:"workload_identity_pool"`
		} `yaml:"runtimes" json:"runtimes"`
	}
	if err := unmarshalSettingsYAML(raw, &probe); err != nil {
		return false
	}
	return probe.Runtimes[runtimeEntryName].WorkloadIdentityPool != ""
}

// ProjectSettingsHasCreateServiceAccounts reports whether a project's OWN
// settings.yaml sets create_service_accounts (true or false) on the named
// runtime entry. Like ProjectSettingsHasWorkloadIdentityPool it exists only so
// a caller can warn that the setting has no effect there: KSA creation is read
// only from the broker's global settings (with the hub settings overlay on a
// co-located server), never from a project's settings. Best-effort: an
// unreadable file returns false.
func ProjectSettingsHasCreateServiceAccounts(projectPath, runtimeEntryName string) bool {
	if runtimeEntryName == "" {
		return false
	}
	raw, ok := readProjectOwnSettings(projectPath)
	if !ok {
		return false
	}
	var probe struct {
		Runtimes map[string]struct {
			CreateServiceAccounts *bool `yaml:"create_service_accounts" json:"create_service_accounts"`
		} `yaml:"runtimes" json:"runtimes"`
	}
	if err := unmarshalSettingsYAML(raw, &probe); err != nil {
		return false
	}
	return probe.Runtimes[runtimeEntryName].CreateServiceAccounts != nil
}

// readProjectOwnSettings returns the bytes of a project's OWN settings file,
// never merged with the global settings, or false when projectPath is the
// global directory or the file cannot be found or read. Best-effort, for
// the operator warnings of ProjectSettingsHasKubernetesServiceAccountMappings
// and ProjectSettingsHasCloudRunAssignableServiceAccounts.
func readProjectOwnSettings(projectPath string) ([]byte, bool) {
	// projectPath may be a project root (not yet resolved to its .scion
	// directory) — GetResolvedProjectDir is the same first step every other
	// caller in this codebase takes before LoadEffectiveSettings/
	// LoadVersionedSettings (e.g. resolveDispatchProfileSelection in
	// pkg/runtimebroker). resolveEffectiveProjectPath on its own does not do
	// this: called with a non-empty, non-"global"/"home" path, it only
	// applies the external-split-storage redirect (GetProjectConfigDir) on
	// top of whatever was passed in, assuming it already points at a .scion
	// directory.
	resolvedProjectDir, err := GetResolvedProjectDir(projectPath)
	if err != nil || resolvedProjectDir == "" {
		return nil, false
	}
	globalDir, _ := GetGlobalDir()
	if resolvedProjectDir == globalDir {
		return nil, false
	}
	effectiveProjectPath := resolveEffectiveProjectPath(resolvedProjectDir)
	if effectiveProjectPath == "" || effectiveProjectPath == globalDir {
		return nil, false
	}
	settingsPath := GetSettingsPath(effectiveProjectPath)
	if settingsPath == "" {
		return nil, false
	}
	raw, err := readSettingsFileSafe(effectiveProjectPath, settingsPath)
	if err != nil {
		return nil, false
	}
	return raw, true
}

// ProjectSettingsHasCloudRunAssignableServiceAccounts reports whether a
// project's OWN settings.yaml sets cloudrun.assignable_service_accounts on
// the named runtime entry. Like
// ProjectSettingsHasKubernetesServiceAccountMappings it exists only so a
// caller can warn that the setting has no effect there: the allow-list is
// read only from the broker's global settings. Best-effort: an unreadable
// file returns false.
func ProjectSettingsHasCloudRunAssignableServiceAccounts(projectPath, runtimeEntryName string) bool {
	cr := projectOwnCloudRunBlock(projectPath, runtimeEntryName)
	return cr != nil && len(cr.AssignableServiceAccounts) > 0
}

// ProjectSettingsHasCloudRunBlockServiceAccount reports whether a project's
// OWN settings.yaml sets cloudrun.block_service_account on the named
// runtime entry. Like ProjectSettingsHasCloudRunAssignableServiceAccounts it
// exists only so a caller can warn that the setting has no effect there:
// the block account is read only from the broker's global settings.
// Best-effort: an unreadable file returns false.
func ProjectSettingsHasCloudRunBlockServiceAccount(projectPath, runtimeEntryName string) bool {
	cr := projectOwnCloudRunBlock(projectPath, runtimeEntryName)
	return cr != nil && strings.TrimSpace(cr.BlockServiceAccount) != ""
}

// projectCloudRunProbe is the part of a runtime entry's cloudrun block that
// the project-level probes read.
type projectCloudRunProbe struct {
	AssignableServiceAccounts []string `yaml:"assignable_service_accounts" json:"assignable_service_accounts"`
	BlockServiceAccount       string   `yaml:"block_service_account" json:"block_service_account"`
}

// projectOwnCloudRunBlock returns the cloudrun block of the named runtime
// entry in a project's OWN settings file (readProjectOwnSettings), or nil
// when there is none or the file cannot be read or parsed.
func projectOwnCloudRunBlock(projectPath, runtimeEntryName string) *projectCloudRunProbe {
	if runtimeEntryName == "" {
		return nil
	}
	raw, ok := readProjectOwnSettings(projectPath)
	if !ok {
		return nil
	}
	var probe struct {
		Runtimes map[string]struct {
			CloudRun *projectCloudRunProbe `yaml:"cloudrun" json:"cloudrun"`
		} `yaml:"runtimes" json:"runtimes"`
	}
	if err := unmarshalSettingsYAML(raw, &probe); err != nil {
		return nil
	}
	return probe.Runtimes[runtimeEntryName].CloudRun
}

// CloudRunAssignableServiceAccountWarnings returns a warning for each entry
// of runtimes.<runtimeEntryName>.cloudrun.assignable_service_accounts in vs
// that, lower-cased and trimmed, does not match gsaEmailPattern (a Cloud
// Run instance can only run as a service account), so a typo or a pasted
// user email is reported where the list is read. Such an entry still
// matches an equal assigned value at the broker; the instance create then
// fails. Each warning names the entry's position, never its value.
// Entries are compared case-insensitively and trimmed where they are used.
func CloudRunAssignableServiceAccountWarnings(vs *VersionedSettings, runtimeEntryName string) []string {
	if vs == nil {
		return nil
	}
	entry, ok := vs.Runtimes[runtimeEntryName]
	if !ok || entry.CloudRun == nil {
		return nil
	}
	var warnings []string
	for i, listed := range entry.CloudRun.AssignableServiceAccounts {
		if !gsaEmailPattern.MatchString(strings.ToLower(strings.TrimSpace(listed))) {
			warnings = append(warnings, fmt.Sprintf(
				"runtimes.%s.cloudrun.assignable_service_accounts[%d] is not a service account email; a Cloud Run instance cannot run as it",
				runtimeEntryName, i))
		}
	}
	return warnings
}

// CloudRunBlockServiceAccountWarnings returns a warning when
// runtimes.<runtimeEntryName>.cloudrun.block_service_account in vs is set
// but, lower-cased and trimmed, does not match gsaEmailPattern. The warning
// names the setting only, never its value.
func CloudRunBlockServiceAccountWarnings(vs *VersionedSettings, runtimeEntryName string) []string {
	if vs == nil {
		return nil
	}
	entry, ok := vs.Runtimes[runtimeEntryName]
	if !ok || entry.CloudRun == nil {
		return nil
	}
	v := strings.ToLower(strings.TrimSpace(entry.CloudRun.BlockServiceAccount))
	if v == "" || gsaEmailPattern.MatchString(v) {
		return nil
	}
	return []string{fmt.Sprintf(
		"runtimes.%s.cloudrun.block_service_account is not a service account email; a Cloud Run instance cannot run as it",
		runtimeEntryName)}
}

// gsaEmailPattern matches a syntactically well-formed, lowercase GCP service
// account email: a non-empty local part and one or more non-empty
// hyphen-delimited domain labels ending in "gserviceaccount.com". GCP issues
// service account emails in lowercase only, so uppercase is rejected here
// rather than silently accepted and then never matching a lookup (which
// lower-cases gsaEmail — see ResolveKubernetesServiceAccountMapping). This
// deliberately accepts every lowercase GSA shape GCP issues, not only
// user-managed accounts:
//
//	name@project.iam.gserviceaccount.com   (user-managed)
//	project@appspot.gserviceaccount.com    (App Engine default)
//	number-compute@developer.gserviceaccount.com (Compute Engine default)
var gsaEmailPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?@([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+gserviceaccount\.com$`)

// ValidateKubernetesServiceAccountMappings checks that every key in mappings
// is a well-formed, lowercase GCP service account email and every value is a
// valid Kubernetes ServiceAccount name (a DNS-1123 subdomain, per the
// Kubernetes ServiceAccount object's own name validation — up to 253
// characters, dot-separated labels — not the shorter DNS-1123 label format
// some other Kubernetes names use).
//
// This is called at the point each mapping is actually used, in
// pkg/runtimebroker/gcp_identity_assign.go, on the single resolved (gsaEmail,
// ksaName) pair for that dispatch — never on an empty-string ksaName,
// because ResolveKubernetesServiceAccountMappingForSelection already treats
// an empty value as no mapping before returning one. It is not called by the
// JSON schema validator (ValidateSettings): the schema enforces the same two
// patterns independently (see settings-v1.schema.json's
// kubernetes_service_account_mappings propertyNames/additionalProperties),
// so settings.yaml written through a schema-validated path (the Admin
// server-config API, `scion config validate`) is already checked before
// this function ever runs. This function exists as a second, narrower
// check for settings loaded without going through that validator — e.g. a
// hand-edited settings.yaml in file-only mode — so a malformed mapping is
// still caught before it reaches dispatch, with an error naming the
// specific mapping at fault rather than a whole-document schema failure.
func ValidateKubernetesServiceAccountMappings(mappings map[string]string) error {
	for gsaEmail, ksaName := range mappings {
		if !gsaEmailPattern.MatchString(gsaEmail) {
			return fmt.Errorf("kubernetes_service_account_mappings: %q is not a well-formed, lowercase GCP service account email", gsaEmail)
		}
		if errs := validation.IsDNS1123Subdomain(ksaName); len(errs) > 0 {
			return fmt.Errorf("kubernetes_service_account_mappings[%s]: %q is not a valid Kubernetes ServiceAccount name: %s", gsaEmail, ksaName, strings.Join(errs, "; "))
		}
	}
	return nil
}

// ValidateSharedDirSizes checks shared_dir_size on every runtime and
// profile entry. Each error's Path names the settings key
// ("runtimes.NAME.shared_dir_size" / "profiles.NAME.shared_dir_size").
// Results are sorted by path.
func ValidateSharedDirSizes(runtimes map[string]V1RuntimeConfig, profiles map[string]V1ProfileConfig) []ValidationError {
	var errs []ValidationError
	for name, rt := range runtimes {
		if err := ValidateSharedDirSize(rt.SharedDirSize); err != nil {
			errs = append(errs, ValidationError{Path: "runtimes." + name + ".shared_dir_size", Message: err.Error()})
		}
	}
	for name, p := range profiles {
		if err := ValidateSharedDirSize(p.SharedDirSize); err != nil {
			errs = append(errs, ValidationError{Path: "profiles." + name + ".shared_dir_size", Message: err.Error()})
		}
	}
	sort.Slice(errs, func(i, j int) bool { return errs[i].Path < errs[j].Path })
	return errs
}

// ApplySharedDirDefaults returns base with SharedDirStorageClass and
// SharedDirSize filled from the given settings defaults where base leaves
// them empty, so a template's or agent's explicit value always wins. base
// is never modified; a copy is returned. When both defaults are empty,
// base is returned unchanged (including nil).
func ApplySharedDirDefaults(base *api.KubernetesConfig, storageClass, size string) *api.KubernetesConfig {
	if storageClass == "" && size == "" {
		return base
	}
	out := &api.KubernetesConfig{}
	if base != nil {
		cpy := *base
		out = &cpy
	}
	if out.SharedDirStorageClass == "" {
		out.SharedDirStorageClass = storageClass
	}
	if out.SharedDirSize == "" {
		out.SharedDirSize = size
	}
	return out
}

// ResolveSafeToEvict returns the settings-level safe_to_evict default for a
// profile: the profile's value if set, otherwise the value on the profile's
// runtime entry. Nil means "not set in settings". If profileName is empty,
// ActiveProfile is used; an unknown profile yields nil.
//
// This is a default only. A template's or agent's kubernetes.safeToEvict
// wins over it; see ApplySafeToEvictDefault.
//
// This follows the ResolveSharedDirDefaults pattern; it can move onto a
// generic per-profile resolver once one exists.
func (vs *VersionedSettings) ResolveSafeToEvict(profileName string) *bool {
	v, _ := vs.ResolveSafeToEvictWithSource(profileName)
	return v
}

// ResolveSafeToEvictWithSource is ResolveSafeToEvict that also returns the
// settings key the value came from ("profiles.NAME.safe_to_evict" or
// "runtimes.NAME.safe_to_evict"). source is empty when the value is nil.
// The returned pointer is a fresh copy, never one held by vs. On a flat
// instance view the value is the instance's runtime_target.safe_to_evict,
// with source "server.broker.instances[KEY].runtime_target.safe_to_evict".
func (vs *VersionedSettings) ResolveSafeToEvictWithSource(profileName string) (value *bool, source string) {
	if vs == nil {
		return nil, ""
	}
	if vs.flat != nil {
		// Flat instance: the instance's runtime_target takes the profile
		// and runtime-entry rung, false and true as written. There is no
		// lower settings rung, so nil stays nil.
		if v := vs.flat.Target.SafeToEvict; v != nil {
			return copyBoolPtr(v), vs.flat.path("runtime_target.safe_to_evict")
		}
		return nil, ""
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	profile, ok := vs.Profiles[profileName]
	if !ok {
		return nil, ""
	}
	if profile.SafeToEvict != nil {
		v := *profile.SafeToEvict
		return &v, "profiles." + profileName + ".safe_to_evict"
	}
	if rt, ok := vs.Runtimes[profile.Runtime]; ok && rt.SafeToEvict != nil {
		v := *rt.SafeToEvict
		return &v, "runtimes." + profile.Runtime + ".safe_to_evict"
	}
	return nil, ""
}

// ResolveCloneDepthWithSource returns the profile's clone_depth and the
// settings key it came from ("profiles.NAME.clone_depth"). If profileName
// is empty, ActiveProfile is used. An unknown profile, or a profile
// without clone_depth, yields an empty value and source.
//
// This is a default only: a template's or agent's clone_depth wins over
// it. The value is returned as written; callers validate it with
// api.CloneDepth.GitDepth so the error can name its source.
//
// On a flat instance view (ForFlatInstance) the value is the instance's
// agent_defaults.clone_depth, with source
// "server.broker.instances[KEY].agent_defaults.clone_depth". There is no
// lower settings rung, so unset means the default shallow clone.
func (vs *VersionedSettings) ResolveCloneDepthWithSource(profileName string) (value api.CloneDepth, source string) {
	if vs == nil {
		return "", ""
	}
	if vs.flat != nil {
		if d := vs.flat.Defaults.CloneDepth; d != "" {
			return d, vs.flat.path("agent_defaults.clone_depth")
		}
		return "", ""
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	profile, ok := vs.Profiles[profileName]
	if !ok || profile.CloneDepth == "" {
		return "", ""
	}
	return profile.CloneDepth, "profiles." + profileName + ".clone_depth"
}

// ResolveSubstrateSourceTag resolves the effective settings-tier Substrate
// source_tag for profileName: profile's substrate_source_tag wins over the
// runtime entry's substrate.source_tag. Template/agent config and explicit
// StartOptions.SourceTag are layered above this by the caller.
func (vs *VersionedSettings) ResolveSubstrateSourceTag(profileName string) string {
	if vs == nil {
		return ""
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	profile, ok := vs.Profiles[profileName]
	if ok {
		if profile.SubstrateSourceTag != "" {
			return profile.SubstrateSourceTag
		}
		if rt, ok := vs.Runtimes[profile.Runtime]; ok && rt.Substrate != nil && rt.Substrate.SourceTag != "" {
			return rt.Substrate.SourceTag
		}
	}
	return ""
}

// ResolveSparsePathsWithSource returns the profile's sparse_paths and the
// settings key it came from ("profiles.NAME.sparse_paths"). If profileName
// is empty, ActiveProfile is used. An unknown profile, or a profile without
// sparse_paths, yields nil and an empty source.
//
// This is a default only: a template's or agent's sparse_paths wins over it.
// Values are returned as written (cloned); callers validate with
// api.NormalizeSparsePaths so errors can name their source.
//
// On a flat instance view (ForFlatInstance) the value is the instance's
// agent_defaults.sparse_paths, with source
// "server.broker.instances[KEY].agent_defaults.sparse_paths".
func (vs *VersionedSettings) ResolveSparsePathsWithSource(profileName string) (paths []string, source string) {
	if vs == nil {
		return nil, ""
	}
	if vs.flat != nil {
		if sp := vs.flat.Defaults.SparsePaths; len(sp) > 0 {
			return append([]string(nil), sp...), vs.flat.path("agent_defaults.sparse_paths")
		}
		return nil, ""
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	profile, ok := vs.Profiles[profileName]
	if !ok || len(profile.SparsePaths) == 0 {
		return nil, ""
	}
	return append([]string(nil), profile.SparsePaths...), "profiles." + profileName + ".sparse_paths"
}

// ApplySafeToEvictDefault returns base with SafeToEvict filled from the
// settings default when base leaves it unset, so a template's or agent's
// explicit value (true or false) always wins. base is never modified; a
// copy is returned. When def is nil, base is returned unchanged (including
// nil).
func ApplySafeToEvictDefault(base *api.KubernetesConfig, def *bool) *api.KubernetesConfig {
	if def == nil {
		return base
	}
	out := &api.KubernetesConfig{}
	if base != nil {
		cpy := *base
		out = &cpy
	}
	if out.SafeToEvict == nil {
		v := *def
		out.SafeToEvict = &v
	}
	return out
}

// SafeToEvictIgnoredWarnings returns a warning for every runtime entry that
// sets safe_to_evict but is not a Kubernetes runtime, and for every profile
// that sets it while pointing at such an entry. The setting is accepted and
// ignored there. Results are sorted.
func SafeToEvictIgnoredWarnings(runtimes map[string]V1RuntimeConfig, profiles map[string]V1ProfileConfig) []string {
	var warnings []string
	for name, rt := range runtimes {
		if rt.SafeToEvict != nil && !isKubernetesRuntimeEntry(name, rt) {
			warnings = append(warnings, fmt.Sprintf("runtimes.%s.safe_to_evict is set but runtime %q is not a Kubernetes runtime; it is ignored", name, name))
		}
	}
	for name, p := range profiles {
		if p.SafeToEvict == nil {
			continue
		}
		rt, ok := runtimes[p.Runtime]
		if ok && !isKubernetesRuntimeEntry(p.Runtime, rt) {
			warnings = append(warnings, fmt.Sprintf("profiles.%s.safe_to_evict is set but its runtime %q is not a Kubernetes runtime; it is ignored", name, p.Runtime))
		}
	}
	sort.Strings(warnings)
	return warnings
}

// isKubernetesRuntimeEntry reports whether a runtime entry targets
// Kubernetes: an explicit type of "kubernetes" (or "k8s"), or no type and
// the entry name itself is one of those.
func isKubernetesRuntimeEntry(name string, rt V1RuntimeConfig) bool {
	t := rt.Type
	if t == "" {
		t = name
	}
	// "remote" is normalised to the Kubernetes runtime by the runtime factory.
	return t == "kubernetes" || t == "k8s" || t == "remote"
}

// HarnessHonoursSettingsArgs reports whether settings.yaml's
// harness_configs.<name>.args field is applied for the given harness type.
// Only the "generic" harness honours settings-level harness args; other
// harnesses ignore the field (ptone/scion#5082, ptone/scion#8490).
func HarnessHonoursSettingsArgs(harnessName string) bool {
	return harnessName == "generic"
}

// HarnessArgsIgnoredWarnings returns a warning for every harness_configs entry
// that sets args for a harness type that ignores settings-level args. Only the
// "generic" harness honours harness_configs.<name>.args; for other harnesses
// the field is accepted and ignored. Results are sorted.
func HarnessArgsIgnoredWarnings(harnessConfigs map[string]HarnessConfigEntry) []string {
	var warnings []string
	for name, hc := range harnessConfigs {
		if len(hc.Args) == 0 {
			continue
		}
		harnessName := hc.Harness
		if harnessName == "" {
			harnessName = name
		}
		if !HarnessHonoursSettingsArgs(harnessName) {
			warnings = append(warnings, fmt.Sprintf(
				"harness_configs.%s.args is set but harness %q ignores settings-level args; it is ignored (only the \"generic\" harness honours harness_configs.<name>.args)",
				name, harnessName,
			))
		}
	}
	sort.Strings(warnings)
	return warnings
}

// ShellHarnessIgnoredWarnings returns a warning when settings define
// harness_configs.shell or any profiles.<name>.harness_overrides.shell entry.
// The built-in "shell" harness config ignores all settings and profile
// overlays by design (ptone/scion#8812). Results are sorted.
func ShellHarnessIgnoredWarnings(harnessConfigs map[string]HarnessConfigEntry, profiles map[string]V1ProfileConfig) []string {
	var warnings []string
	if _, ok := harnessConfigs[ShellHarnessConfigName]; ok {
		warnings = append(warnings, fmt.Sprintf(
			"harness_configs.%s is set but the built-in %q harness config ignores settings and profile overlays by design; it is ignored",
			ShellHarnessConfigName, ShellHarnessConfigName,
		))
	}
	for name, p := range profiles {
		if _, ok := p.HarnessOverrides[ShellHarnessConfigName]; ok {
			warnings = append(warnings, fmt.Sprintf(
				"profiles.%s.harness_overrides.%s is set but the built-in %q harness config ignores settings and profile overlays by design; it is ignored",
				name, ShellHarnessConfigName, ShellHarnessConfigName,
			))
		}
	}
	sort.Strings(warnings)
	return warnings
}

// GetHubEndpoint returns the Hub endpoint from settings, or empty string if not configured.
func (vs *VersionedSettings) GetHubEndpoint() string {
	if vs.Hub != nil {
		return vs.Hub.Endpoint
	}
	return ""
}

// IsHubConfigured returns true if Hub settings are configured.
func (vs *VersionedSettings) IsHubConfigured() bool {
	return vs.Hub != nil && vs.Hub.Endpoint != ""
}

// IsHubEnabled returns true if Hub integration is explicitly enabled.
func (vs *VersionedSettings) IsHubEnabled() bool {
	return vs.Hub != nil && vs.Hub.Enabled != nil && *vs.Hub.Enabled
}

// IsHubLinked returns true if this project has been explicitly linked to the Hub.
func (vs *VersionedSettings) IsHubLinked() bool {
	return vs.Hub != nil && vs.Hub.Linked != nil && *vs.Hub.Linked
}

// IsHubExplicitlyDisabled returns true if Hub integration is explicitly disabled.
func (vs *VersionedSettings) IsHubExplicitlyDisabled() bool {
	return vs.Hub != nil && vs.Hub.Enabled != nil && !*vs.Hub.Enabled
}

// The Tier* accessors read the Runtime Broker Profile tier for the callers
// that used to index Profiles directly. In legacy resolution each runs the
// former call site's profile lookup, including its guard (an empty name,
// after the active profile fallback, finds nothing). On a flat instance
// view (ForFlatInstance) each reads the instance's agent_defaults instead,
// whatever the name, so a flat request (whose profile name is always
// empty) gets the instance's value at the profile's rung
// (.design/flat-runtime-brokers/contract-appendix-p3.md FC5). The returned
// values may share memory with the settings or the policy and must not be
// modified. source names where the values are set ("" when none are).

// TierResources returns the tier's resources and its
// harness_overrides.<harnessConfigName>.resources (either may be nil), and
// the settings path of the block holding them. An empty profileName means
// the active profile. The legacy lookup has no empty-name guard, as the
// former resolveEnvironmentResources lookup had none.
func (vs *VersionedSettings) TierResources(profileName, harnessConfigName string) (resources, harnessOverrideResources *api.ResourceSpec, source string) {
	if vs == nil {
		return nil, nil, ""
	}
	if vs.flat != nil {
		d := vs.flat.Defaults
		resources = d.Resources
		if harnessConfigName != ShellHarnessConfigName {
			harnessOverrideResources = d.HarnessOverrides[harnessConfigName].Resources
		}
		if resources == nil && harnessOverrideResources == nil {
			return nil, nil, ""
		}
		return resources, harnessOverrideResources, vs.flat.path("agent_defaults")
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	p, ok := vs.Profiles[profileName]
	if !ok {
		return nil, nil, ""
	}
	if harnessConfigName != ShellHarnessConfigName {
		harnessOverrideResources = p.HarnessOverrides[harnessConfigName].Resources
	}
	return p.Resources, harnessOverrideResources, "profiles." + profileName
}

// TierSecrets returns the tier's secret declarations (required-env step
// 3c, between the settings harness_configs secrets and the template's) and
// their settings path. An empty profileName means the active profile.
func (vs *VersionedSettings) TierSecrets(profileName string) ([]api.RequiredSecret, string) {
	if vs == nil {
		return nil, ""
	}
	if vs.flat != nil {
		if s := vs.flat.Defaults.Secrets; len(s) > 0 {
			return s, vs.flat.path("agent_defaults.secrets")
		}
		return nil, ""
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	if profileName == "" || vs.Profiles == nil {
		return nil, ""
	}
	p, ok := vs.Profiles[profileName]
	if !ok || len(p.Secrets) == 0 {
		return nil, ""
	}
	return p.Secrets, "profiles." + profileName + ".secrets"
}

// TierHarnessOverride returns the tier's harness_overrides.<harnessConfigName>,
// whether it is set, and its settings path. An empty profileName means the
// active profile.
func (vs *VersionedSettings) TierHarnessOverride(profileName, harnessConfigName string) (V1HarnessOverride, bool, string) {
	if vs == nil || harnessConfigName == ShellHarnessConfigName {
		return V1HarnessOverride{}, false, ""
	}
	if vs.flat != nil {
		o, ok := vs.flat.Defaults.HarnessOverrides[harnessConfigName]
		if !ok {
			return V1HarnessOverride{}, false, ""
		}
		return o, true, vs.flat.path("agent_defaults.harness_overrides." + harnessConfigName)
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	if profileName == "" {
		return V1HarnessOverride{}, false, ""
	}
	p, ok := vs.Profiles[profileName]
	if !ok {
		return V1HarnessOverride{}, false, ""
	}
	o, ok := p.HarnessOverrides[harnessConfigName]
	if !ok {
		return V1HarnessOverride{}, false, ""
	}
	return o, true, "profiles." + profileName + ".harness_overrides." + harnessConfigName
}

// TierAllHarnessOverrideEnvKeys returns the env keys that any of the tier's
// harness overrides (not only the active harness config's) sets to an
// empty value, which required-env extraction asks the user to supply, and
// the settings path of those overrides. An empty profileName means the
// active profile. The returned set is never shared.
func (vs *VersionedSettings) TierAllHarnessOverrideEnvKeys(profileName string) (map[string]struct{}, string) {
	if vs == nil {
		return nil, ""
	}
	if vs.flat != nil {
		keys := emptyHarnessOverrideEnvKeys(vs.flat.Defaults.HarnessOverrides)
		if len(keys) == 0 {
			return nil, ""
		}
		return keys, vs.flat.path("agent_defaults.harness_overrides")
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	if profileName == "" || vs.Profiles == nil {
		return nil, ""
	}
	p, ok := vs.Profiles[profileName]
	if !ok {
		return nil, ""
	}
	keys := emptyHarnessOverrideEnvKeys(p.HarnessOverrides)
	if len(keys) == 0 {
		return nil, ""
	}
	return keys, "profiles." + profileName + ".harness_overrides"
}

// emptyHarnessOverrideEnvKeys returns the env keys any of overrides sets to
// an empty value.
func emptyHarnessOverrideEnvKeys(overrides map[string]V1HarnessOverride) map[string]struct{} {
	keys := map[string]struct{}{}
	for _, override := range overrides {
		for k, v := range override.Env {
			if v == "" {
				keys[k] = struct{}{}
			}
		}
	}
	return keys
}

// TierDefaultHarnessConfig returns the tier's default_harness_config (rung
// 6 of ResolveHarnessConfigName, above the top-level
// default_harness_config) and a label naming where it is set: in legacy
// resolution "profile-NAME", the label rung 6 has always logged; on a flat
// instance "server.broker.instances[KEY].agent_defaults.default_harness_config".
// An empty profileName means the active profile. Unset returns "", so the
// top-level default still applies.
func (vs *VersionedSettings) TierDefaultHarnessConfig(profileName string) (string, string) {
	if vs == nil {
		return "", ""
	}
	if vs.flat != nil {
		if hc := vs.flat.Defaults.DefaultHarnessConfig; hc != "" {
			return hc, vs.flat.path("agent_defaults.default_harness_config")
		}
		return "", ""
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	if profileName == "" {
		return "", ""
	}
	if p, ok := vs.Profiles[profileName]; ok && p.DefaultHarnessConfig != "" {
		return p.DefaultHarnessConfig, "profile-" + profileName
	}
	return "", ""
}

// RewriteImageRegistry replaces the registry prefix of a container image reference
// with newRegistry for any short-form (non-fully-qualified) image.
// If newRegistry is empty, the original image is returned unchanged.
func RewriteImageRegistry(fullImage, newRegistry string) string {
	if newRegistry == "" || fullImage == "" {
		return fullImage
	}

	// Extract the basename (last path component, e.g. "scion-claude:latest")
	lastSlash := strings.LastIndex(fullImage, "/")
	var basename string
	if lastSlash >= 0 {
		basename = fullImage[lastSlash+1:]
	} else {
		basename = fullImage
	}

	// If the image already has an explicit registry hostname
	// (first path component contains "." or ":"), don't rewrite it.
	// A fully qualified reference like ghcr.io/org/scion-foo:v1
	// means the author chose that registry deliberately.
	if firstSlash := strings.Index(fullImage, "/"); firstSlash >= 0 {
		firstComponent := fullImage[:firstSlash]
		if strings.ContainsAny(firstComponent, ".:") {
			return fullImage
		}
	}

	// Strip trailing slash from registry
	registry := strings.TrimRight(newRegistry, "/")
	return registry + "/" + basename
}

// PrintDeprecationWarnings prints deprecation warnings to stderr.
func PrintDeprecationWarnings(warnings []string) {
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
	}
}

// VersionedSettings is the root configuration struct for versioned settings (v1+).
type VersionedSettings struct {
	SchemaVersion        string                        `json:"schema_version" yaml:"schema_version" koanf:"schema_version"`
	ProjectType          string                        `json:"project_type,omitempty" yaml:"project_type,omitempty" koanf:"project_type"`
	ActiveProfile        string                        `json:"active_profile,omitempty" yaml:"active_profile,omitempty" koanf:"active_profile"`
	DefaultTemplate      string                        `json:"default_template,omitempty" yaml:"default_template,omitempty" koanf:"default_template"`
	DefaultHarnessConfig string                        `json:"default_harness_config,omitempty" yaml:"default_harness_config,omitempty" koanf:"default_harness_config"`
	Server               *V1ServerConfig               `json:"server,omitempty" yaml:"server,omitempty" koanf:"server"`
	Hub                  *V1HubClientConfig            `json:"hub,omitempty" yaml:"hub,omitempty" koanf:"hub"`
	CLI                  *V1CLIConfig                  `json:"cli,omitempty" yaml:"cli,omitempty" koanf:"cli"`
	Telemetry            *V1TelemetryConfig            `json:"telemetry,omitempty" yaml:"telemetry,omitempty" koanf:"telemetry"`
	Runtimes             map[string]V1RuntimeConfig    `json:"runtimes,omitempty" yaml:"runtimes,omitempty" koanf:"runtimes"`
	Runtime              *V1RuntimeDefaultsConfig      `json:"runtime,omitempty" yaml:"runtime,omitempty" koanf:"runtime"`
	ImageRegistry        string                        `json:"image_registry,omitempty" yaml:"image_registry,omitempty" koanf:"image_registry"`
	ImageTag             string                        `json:"image_tag,omitempty" yaml:"image_tag,omitempty" koanf:"image_tag"`
	WorkspacePath        string                        `json:"workspace_path,omitempty" yaml:"workspace_path,omitempty" koanf:"workspace_path"`
	HarnessConfigs       map[string]HarnessConfigEntry `json:"harness_configs,omitempty" yaml:"harness_configs,omitempty" koanf:"harness_configs"`
	Profiles             map[string]V1ProfileConfig    `json:"profiles,omitempty" yaml:"profiles,omitempty" koanf:"profiles"`
	SharedDirs           []api.SharedDir               `json:"shared_dirs,omitempty" yaml:"shared_dirs,omitempty" koanf:"shared_dirs"`
	ManagedAgents        *V1ManagedAgentsConfig        `json:"managed_agents,omitempty" yaml:"managed_agents,omitempty" koanf:"managed_agents"`

	// LocalExperiments enables experiments for solo/local (non-broker)
	// provisioning, where no hub decides. Only experiments the local
	// provisioning path consults take effect (hub.agent_plugins); a broker
	// never reads it. Unknown names are logged once and ignored.
	LocalExperiments []string `json:"local_experiments,omitempty" yaml:"local_experiments,omitempty" koanf:"local_experiments"`

	// AgentPolicy is the operator's agent policy (V1AgentPolicy). Only the
	// global settings file's value is ever used (LoadAgentPolicy); a value
	// in a project's settings is ignored.
	AgentPolicy *V1AgentPolicy `json:"agent_policy,omitempty" yaml:"agent_policy,omitempty" koanf:"agent_policy"`

	// activeProfileErr is set by the hub settings overlay when it replaced
	// Profiles, ActiveProfile is not one of them, and there is not exactly
	// one stored profile to use instead (see resolveOverlaidActiveProfile).
	// It is not serialized.
	activeProfileErr *ActiveProfileError
	// activeProfileFallbackFrom is the configured ActiveProfile the hub
	// settings overlay replaced with the only stored profile (see
	// resolveOverlaidActiveProfile); nil when no fallback applied. It is not
	// serialized; ConfiguredActiveProfile reads it.
	activeProfileFallbackFrom *string
	// storedProfileNames is the sorted list of profile names when the hub
	// settings overlay replaced Profiles (non-nil exactly then); nil
	// otherwise. It is not serialized.
	storedProfileNames []string
	// retainedProfileNames is the sorted list of built-in default profiles
	// the hub settings overlay retained beside the stored ones because they
	// are referenced (ptone/scion#5113); nil when none were. Disjoint from
	// storedProfileNames. It is not serialized.
	retainedProfileNames []string
	// retainedRuntimeNames is the sorted list of built-in runtimes the
	// overlay retained because an effective profile names them and the
	// non-empty stored runtimes lack them (ptone/scion#5113); nil when none
	// were. It is not serialized.
	retainedRuntimeNames []string
	// imageRegistryHub is the co-located hub's image_registry layers
	// (managed database values, file tier, profile catalog), set by the
	// settings overlay; nil elsewhere. It is not serialized; see
	// ImageRegistryLayers.
	imageRegistryHub *ImageRegistryHubInputs
	// placementErrors are the Kubernetes placement findings of the Hub's
	// stored runtimes and profiles, copied by the settings overlay's Apply
	// together with the maps it applied (one lock, one snapshot); nil
	// elsewhere. It is not serialized; see PlacementErrors.
	placementErrors []string

	// Default agent limits (applied when no explicit value is set)
	DefaultMaxTurns      int               `json:"default_max_turns,omitempty" yaml:"default_max_turns,omitempty" koanf:"default_max_turns"`
	DefaultMaxModelCalls int               `json:"default_max_model_calls,omitempty" yaml:"default_max_model_calls,omitempty" koanf:"default_max_model_calls"`
	DefaultMaxDuration   string            `json:"default_max_duration,omitempty" yaml:"default_max_duration,omitempty" koanf:"default_max_duration"`
	DefaultResources     *api.ResourceSpec `json:"default_resources,omitempty" yaml:"default_resources,omitempty" koanf:"default_resources"`

	// Default agent model settings
	DefaultModel         string `json:"default_model,omitempty" yaml:"default_model,omitempty" koanf:"default_model"`
	DefaultThinkingLevel *int   `json:"default_thinking_level,omitempty" yaml:"default_thinking_level,omitempty" koanf:"default_thinking_level"`

	// Default agent authorization
	DefaultMaxAgentRole          string `json:"default_max_agent_role,omitempty" yaml:"default_max_agent_role,omitempty" koanf:"default_max_agent_role"`
	DefaultAgentRole             string `json:"default_agent_role,omitempty" yaml:"default_agent_role,omitempty" koanf:"default_agent_role"`
	DefaultInstallationAgentRole string `json:"default_installation_agent_role,omitempty" yaml:"default_installation_agent_role,omitempty" koanf:"default_installation_agent_role"`

	// Default runtime broker (hub-level)
	DefaultRuntimeBroker string `json:"default_runtime_broker,omitempty" yaml:"default_runtime_broker,omitempty" koanf:"default_runtime_broker"`

	// DefaultTimezone is the hub-level IANA timezone fallback (e.g.
	// "America/Los_Angeles") for agent containers: applied as TZ when the
	// agent has no pinned timezone and no storage-scope TZ environment
	// variable applies. This is the settings.yaml form of
	// agent_defaults.default_timezone.
	DefaultTimezone string `json:"default_timezone,omitempty" yaml:"default_timezone,omitempty" koanf:"default_timezone"`

	// DefaultGCPIdentityMode is the hub-level default GCP metadata mode
	// ("block", "passthrough", "assign") applied to new agents whose project
	// has no default of its own. Empty means no hub default (block).
	DefaultGCPIdentityMode string `json:"default_gcp_identity_mode,omitempty" yaml:"default_gcp_identity_mode,omitempty" koanf:"default_gcp_identity_mode"`

	// DefaultGCPIdentityServiceAccountID is the hub-scoped service account
	// assigned when DefaultGCPIdentityMode is "assign".
	DefaultGCPIdentityServiceAccountID string `json:"default_gcp_identity_service_account_id,omitempty" yaml:"default_gcp_identity_service_account_id,omitempty" koanf:"default_gcp_identity_service_account_id"`

	// AutoInjectGcloudADC controls whether the host's gcloud Application Default
	// Credentials file is automatically injected into agent containers in
	// co-located (workstation) mode.
	AutoInjectGcloudADC bool `json:"auto_inject_gcloud_adc,omitempty" yaml:"auto_inject_gcloud_adc,omitempty" koanf:"auto_inject_gcloud_adc"`

	// UseHostCredentials controls whether agents on a co-located workstation
	// broker (hub on loopback with dev auth) receive the host's
	// harness-declared credential files (for example OAuth login files) as
	// file secrets. Unset means true in workstation mode; ignored (always off)
	// in hosted mode. Hub secrets of the same name or target take precedence.
	// See HostCredentialsPolicy.
	UseHostCredentials *bool `json:"use_host_credentials,omitempty" yaml:"use_host_credentials,omitempty" koanf:"use_host_credentials"`

	// AutoExposePorts controls whether ports are automatically exposed in agent containers.
	AutoExposePorts *AutoExposePortsSettings `json:"auto_expose_ports,omitempty" yaml:"auto_expose_ports,omitempty" koanf:"auto_expose_ports"`

	// ProjectDefaults controls hub-level defaults applied at project creation time.
	ProjectDefaults *ProjectDefaultsSettings `json:"project_defaults,omitempty" yaml:"project_defaults,omitempty" koanf:"project_defaults"`

	// Quotas controls hub-level quota enforcement toggles.
	Quotas *QuotaSettings `json:"quotas,omitempty" yaml:"quotas,omitempty" koanf:"quotas"`

	// AgentSecrets controls hub-level policy for secrets written by agents.
	AgentSecrets *AgentSecretsSettings `json:"agent_secrets,omitempty" yaml:"agent_secrets,omitempty" koanf:"agent_secrets"`

	// BrokerPolicy controls hub-level policy for Runtime Brokers.
	BrokerPolicy *BrokerPolicySettings `json:"broker_policy,omitempty" yaml:"broker_policy,omitempty" koanf:"broker_policy"`

	// ProjectID is the top-level project ID of a migrated legacy settings
	// file, kept verbatim. hub.project_id is the canonical v1 key and takes
	// precedence when set.
	ProjectID string `json:"project_id,omitempty" yaml:"project_id,omitempty" koanf:"project_id"`
	// HubConnections holds named Hub connections for a Runtime Broker.
	HubConnections map[string]V1HubConnectionConfig `json:"hub_connections,omitempty" yaml:"hub_connections,omitempty" koanf:"hub_connections"`

	// flat is the flat Runtime Broker instance policy of a view returned by
	// ForFlatInstance; nil on loaded settings. The resolvers' flat branches
	// read it in place of the profile and runtime-entry tier. It is never
	// serialized.
	flat *FlatInstancePolicy
}

// AutoExposePortsSettings holds the auto-expose ports configuration.
type AutoExposePortsSettings struct {
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
}

// QuotaSettings holds the quota enforcement configuration in settings.yaml.
type QuotaSettings struct {
	// EnforceBrokerQuotas controls whether max_agents_per_broker is enforced
	// on create. Default true (fail-safe) when absent.
	EnforceBrokerQuotas *bool `json:"enforce_broker_quotas,omitempty" yaml:"enforce_broker_quotas,omitempty" koanf:"enforce_broker_quotas"`
}

// AgentSecretsSettings holds the hub-level policy for secrets written by
// agents in settings.yaml.
type AgentSecretsSettings struct {
	// UserScopeOnly, when true, restricts agents to writing user (profile)
	// scope secrets only. Default false (nil is false): agents may write
	// project scope as they do today.
	UserScopeOnly *bool `json:"user_scope_only,omitempty" yaml:"user_scope_only,omitempty" koanf:"user_scope_only"`
}

// BrokerPolicySettings holds the hub-level policy for Runtime Brokers in
// settings.yaml (ptone/scion#7829).
type BrokerPolicySettings struct {
	// AdminManagedOnly, when true (and experiment hub.admin_managed_brokers is
	// enabled), restricts Runtime Broker registration, attachment, placement,
	// and agent starts to admin-managed brokers. Default false (nil is false).
	AdminManagedOnly *bool `json:"admin_managed_only,omitempty" yaml:"admin_managed_only,omitempty" koanf:"admin_managed_only"`
}

// ProjectDefaultsSettings holds project creation defaults in settings.yaml.
type ProjectDefaultsSettings struct {
	DefaultScratchpad *bool `json:"default_scratchpad,omitempty" yaml:"default_scratchpad,omitempty" koanf:"default_scratchpad"`
}

// V1MaintenanceConfig holds maintenance/update configuration under server.maintenance
// in settings.yaml. Controls the deployment tier, release channel, update policy,
// and related settings for the binary auto-update feature.
type V1MaintenanceConfig struct {
	DeploymentTier     string `json:"deployment_tier,omitempty" yaml:"deployment_tier,omitempty" koanf:"deployment_tier"`
	ReleaseChannel     string `json:"release_channel,omitempty" yaml:"release_channel,omitempty" koanf:"release_channel"`
	UpdatePolicy       string `json:"update_policy,omitempty" yaml:"update_policy,omitempty" koanf:"update_policy"`
	CheckIntervalHours int    `json:"check_interval_hours,omitempty" yaml:"check_interval_hours,omitempty" koanf:"check_interval_hours"`
	GitHubRepo         string `json:"github_repo,omitempty" yaml:"github_repo,omitempty" koanf:"github_repo"`
	// InstallRoot is the hub's versioned install root (releases/, current,
	// previous) used by release self-update; see MaintenanceInstallRoot.
	InstallRoot string `json:"install_root,omitempty" yaml:"install_root,omitempty" koanf:"install_root"`
}

// EnvMaintenanceInstallRoot overrides server.maintenance.install_root.
const EnvMaintenanceInstallRoot = "SCION_MAINTENANCE_INSTALL_ROOT"

// DefaultMaintenanceInstallRoot is the install root when neither the env
// override nor server.maintenance.install_root is set.
const DefaultMaintenanceInstallRoot = "/opt/scion"

// MaintenanceInstallRoot resolves the install root: $SCION_MAINTENANCE_INSTALL_ROOT,
// else m.InstallRoot, else DefaultMaintenanceInstallRoot. m may be nil. A
// relative value is ignored with a warning (it would resolve against the
// hub's working directory) and the next source is used.
func MaintenanceInstallRoot(m *V1MaintenanceConfig) string {
	candidates := []struct{ source, value string }{
		{EnvMaintenanceInstallRoot, os.Getenv(EnvMaintenanceInstallRoot)},
	}
	if m != nil {
		candidates = append(candidates, struct{ source, value string }{"server.maintenance.install_root", m.InstallRoot})
	}
	for _, c := range candidates {
		v := strings.TrimSpace(c.value)
		if v == "" {
			continue
		}
		if !filepath.IsAbs(v) {
			slog.Warn("Ignoring relative maintenance install root; it must be an absolute path", "source", c.source, "value", v)
			continue
		}
		return filepath.Clean(v)
	}
	return DefaultMaintenanceInstallRoot
}

// V1ServerConfig holds server-side configuration in the versioned settings format.
// This mirrors GlobalConfig but uses snake_case koanf/yaml tags.
// Only valid at the global level (~/.scion/settings.yaml), never in project-level settings.
type V1ServerConfig struct {
	// Mode selects the server operating mode: "workstation" (default) or "hosted".
	// When set to "hosted", the server behaves as if --hosted were passed.
	// The legacy value "production" is also accepted for backward compatibility.
	Mode     string               `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`
	Env      string               `json:"env,omitempty" yaml:"env,omitempty" koanf:"env"`
	Hub      *V1ServerHubConfig   `json:"hub,omitempty" yaml:"hub,omitempty" koanf:"hub"`
	Relay    *V1ServerRelayConfig `json:"relay,omitempty" yaml:"relay,omitempty" koanf:"relay"`
	MCP      *V1ServerMCPConfig   `json:"mcp,omitempty" yaml:"mcp,omitempty" koanf:"mcp"`
	Broker   *V1BrokerConfig      `json:"broker,omitempty" yaml:"broker,omitempty" koanf:"broker"`
	Database *V1DatabaseConfig    `json:"database,omitempty" yaml:"database,omitempty" koanf:"database"`
	Auth     *V1AuthConfig        `json:"auth,omitempty" yaml:"auth,omitempty" koanf:"auth"`
	OAuth    *V1OAuthConfig       `json:"oauth,omitempty" yaml:"oauth,omitempty" koanf:"oauth"`
	Storage  *V1StorageConfig     `json:"storage,omitempty" yaml:"storage,omitempty" koanf:"storage"`
	// ProjectStorage is the one storage block (design fs-cleanup §P2):
	// it replaces WorkspaceStorage, SharedDirStorage and HomeStorage,
	// which are synthesized into it while they remain
	// (ResolveProjectStorage). See V1ProjectStorageConfig.
	ProjectStorage *V1ProjectStorageConfig `json:"project_storage,omitempty" yaml:"project_storage,omitempty" koanf:"project_storage"`
	// WorkspaceStorage is deprecated: see ProjectStorage.
	WorkspaceStorage *V1WorkspaceStorageConfig `json:"workspace_storage,omitempty" yaml:"workspace_storage,omitempty" koanf:"workspace_storage"`
	// SharedDirStorage selects the storage backend for project shared
	// directories, independent of WorkspaceStorage (design
	// deploy-config-explore §3.2). See V1SharedDirStorageConfig.
	SharedDirStorage *V1SharedDirStorageConfig `json:"shared_dir_storage,omitempty" yaml:"shared_dir_storage,omitempty" koanf:"shared_dir_storage"`
	// HomeStorage selects where the agent home of Kubernetes agents lives.
	// See V1HomeStorageConfig.
	HomeStorage *V1HomeStorageConfig `json:"home_storage,omitempty" yaml:"home_storage,omitempty" koanf:"home_storage"`
	Secrets     *V1SecretsConfig     `json:"secrets,omitempty" yaml:"secrets,omitempty" koanf:"secrets"`
	LogLevel    string               `json:"log_level,omitempty" yaml:"log_level,omitempty" koanf:"log_level"`
	// LogFormat is accepted so existing settings files still load, but nothing
	// reads it (ptone/scion#4103). It is not carried into GlobalConfig.
	LogFormat string `json:"log_format,omitempty" yaml:"log_format,omitempty" koanf:"log_format"`
	// KeyringFile is the path of the server keyring file
	// (server.keyring_file, KeyringFileKey). See GlobalConfig.KeyringFile.
	KeyringFile string `json:"keyring_file,omitempty" yaml:"keyring_file,omitempty" koanf:"keyring_file"`
	// KeyringFileAllowWorldReadable is the operator override that admits a
	// world-readable keyring file (server.keyring_file_allow_world_readable).
	// See GlobalConfig.KeyringFileAllowWorldReadable.
	KeyringFileAllowWorldReadable bool `json:"keyring_file_allow_world_readable,omitempty" yaml:"keyring_file_allow_world_readable,omitempty" koanf:"keyring_file_allow_world_readable"`
	// TrustedProxies lists the TLS-terminating proxies whose
	// X-Forwarded-Proto the hub trusts for its hub-broker transport check
	// (server.trusted_proxies, TrustedProxiesKey). See GlobalConfig.TrustedProxies.
	// A pointer, so that "not set" (nil: a proxy on this host is trusted)
	// and an explicit empty list (trust no proxy) both survive a struct
	// round trip: omitempty drops only nil, and a non-nil empty list is
	// written as trusted_proxies: []. A null value decodes as nil (not set).
	TrustedProxies *[]string `json:"trusted_proxies,omitempty" yaml:"trusted_proxies,omitempty" koanf:"trusted_proxies"`

	// Maintenance holds binary auto-update and deployment tier settings.
	Maintenance *V1MaintenanceConfig `json:"maintenance,omitempty" yaml:"maintenance,omitempty" koanf:"maintenance"`

	// NotificationChannels configures external notification delivery channels.
	// In DB-backed hubs, sensitive params (webhook URLs, tokens, passwords,
	// auth headers) are stored in the Hub secret store rather than hub_settings.
	NotificationChannels []V1NotificationChannelConfig `json:"notification_channels,omitempty" yaml:"notification_channels,omitempty" koanf:"notification_channels"`

	// MessageBroker configures the message broker for pub/sub message routing.
	// When enabled, messages are routed through the broker instead of direct dispatch,
	// enabling topic-based subscriptions and broadcast fan-out at the Hub level.
	MessageBroker *V1MessageBrokerConfig `json:"message_broker,omitempty" yaml:"message_broker,omitempty" koanf:"message_broker"`

	// NativeChat controls the built-in chat feature (web chat UI and the
	// /api/v1/chat/* endpoints). Absent means enabled — chat shipped default-on.
	NativeChat *V1NativeChatConfig `json:"native_chat,omitempty" yaml:"native_chat,omitempty" koanf:"native_chat"`

	// Plugins configures external plugin loading for message brokers.
	// Plugins run as separate processes using hashicorp/go-plugin.
	Plugins *V1PluginsConfig `json:"plugins,omitempty" yaml:"plugins,omitempty" koanf:"plugins"`

	// GitHubApp configures the Hub's GitHub App integration for agent git authentication.
	GitHubApp *V1GitHubAppConfig `json:"github_app,omitempty" yaml:"github_app,omitempty" koanf:"github_app"`

	// Jira configures the Hub's Jira Cloud site integration.
	Jira *V1JiraConfig `json:"jira,omitempty" yaml:"jira,omitempty" koanf:"jira"`

	// SCIM configures the Hub's SCIM 2.0 provisioning settings.
	SCIM *V1SCIMConfig `json:"scim,omitempty" yaml:"scim,omitempty" koanf:"scim"`

	// Scheduler configures the Hub background task scheduler.
	Scheduler *V1SchedulerConfig `json:"scheduler,omitempty" yaml:"scheduler,omitempty" koanf:"scheduler"`

	// Reincarnate configures Hub-side reincarnation settings (including move_bundle limits).
	Reincarnate *V1ReincarnateConfig `json:"reincarnate,omitempty" yaml:"reincarnate,omitempty" koanf:"reincarnate"`

	// OIDCLogin configures an external OIDC provider for web login
	// (the Hub as Relying Party, not as IdP).
	OIDCLogin *V1OIDCLoginConfig `json:"oidc_login,omitempty" yaml:"oidc_login,omitempty" koanf:"oidc_login"`

	// OIDC configures the OIDC Identity Provider feature.
	OIDC *OIDCProviderConfig `json:"oidc,omitempty" yaml:"oidc,omitempty" koanf:"oidc"`

	// Federation configures hub-hub federation authentication.
	Federation *V1FederationConfig `json:"federation,omitempty" yaml:"federation,omitempty" koanf:"federation"`
}

// V1GitHubAppConfig holds the GitHub App configuration in settings.yaml format.
type V1GitHubAppConfig struct {
	AppID                 int64    `json:"app_id,omitempty" yaml:"app_id,omitempty" koanf:"app_id"`
	PrivateKeyPath        string   `json:"private_key_path,omitempty" yaml:"private_key_path,omitempty" koanf:"private_key_path"`
	PrivateKey            string   `json:"private_key,omitempty" yaml:"private_key,omitempty" koanf:"private_key"`
	WebhookSecret         string   `json:"webhook_secret,omitempty" yaml:"webhook_secret,omitempty" koanf:"webhook_secret"`
	APIBaseURL            string   `json:"api_base_url,omitempty" yaml:"api_base_url,omitempty" koanf:"api_base_url"`
	WebhooksEnabled       bool     `json:"webhooks_enabled,omitempty" yaml:"webhooks_enabled,omitempty" koanf:"webhooks_enabled"`
	InstallationURL       string   `json:"installation_url,omitempty" yaml:"installation_url,omitempty" koanf:"installation_url"`
	AppSlug               string   `json:"app_slug,omitempty" yaml:"app_slug,omitempty" koanf:"app_slug"`
	CommandMentionAliases []string `json:"command_mention_aliases,omitempty" yaml:"command_mention_aliases,omitempty" koanf:"command_mention_aliases"`
	ExtraReposPolicy      string   `json:"extra_repos_policy,omitempty" yaml:"extra_repos_policy,omitempty" koanf:"extra_repos_policy"`
}

// V1JiraConfig holds the Jira Cloud site configuration in settings.yaml format.
// Secret material (webhook secret, service account credentials) is never stored here.
type V1JiraConfig struct {
	SiteURL                    string `json:"site_url,omitempty" yaml:"site_url,omitempty" koanf:"site_url"`
	CloudID                    string `json:"cloud_id,omitempty" yaml:"cloud_id,omitempty" koanf:"cloud_id"`
	WebhooksEnabled            bool   `json:"webhooks_enabled,omitempty" yaml:"webhooks_enabled,omitempty" koanf:"webhooks_enabled"`
	MCPEnabled                 bool   `json:"mcp_enabled,omitempty" yaml:"mcp_enabled,omitempty" koanf:"mcp_enabled"`
	MCPURL                     string `json:"mcp_url,omitempty" yaml:"mcp_url,omitempty" koanf:"mcp_url"`
	APIBaseURL                 string `json:"api_base_url,omitempty" yaml:"api_base_url,omitempty" koanf:"api_base_url"`
	AuthURL                    string `json:"auth_url,omitempty" yaml:"auth_url,omitempty" koanf:"auth_url"`
	AllowNonAtlassianEndpoints bool   `json:"allow_non_atlassian_endpoints,omitempty" yaml:"allow_non_atlassian_endpoints,omitempty" koanf:"allow_non_atlassian_endpoints"`
}

// V1SCIMConfig holds non-secret SCIM 2.0 provisioning configuration in settings.yaml format.
// Bearer tokens are never stored here — they live in the scim_tokens table as SHA-256 hashes.
type V1SCIMConfig struct {
	Enabled            bool   `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	MaxTokens          *int   `json:"max_tokens,omitempty" yaml:"max_tokens,omitempty" koanf:"max_tokens"`
	TokenMaxExpiryDays *int   `json:"token_max_expiry_days,omitempty" yaml:"token_max_expiry_days,omitempty" koanf:"token_max_expiry_days"`
	RateLimitPerMinute *int   `json:"rate_limit_per_minute,omitempty" yaml:"rate_limit_per_minute,omitempty" koanf:"rate_limit_per_minute"`
	DeleteMode         string `json:"delete_mode,omitempty" yaml:"delete_mode,omitempty" koanf:"delete_mode"`
}

// V1SchedulerConfig holds configuration for the Hub background task scheduler.
// Controls the tick interval and concurrency of recurring maintenance tasks
// to allow operators to tune scheduler load to match DB capacity.
type V1SchedulerConfig struct {
	// IntervalSeconds is the root ticker interval in seconds. All recurring
	// handlers fire at multiples of this interval. Default: 60 (1 minute).
	// Increasing this value reduces DB connection pressure on small deployments.
	IntervalSeconds int `json:"interval_seconds,omitempty" yaml:"interval_seconds,omitempty" koanf:"interval_seconds"`
	// MaxConcurrency limits the number of recurring handlers that may run
	// simultaneously in a single tick. When nil (unset), the scheduler uses
	// its built-in default of 2, so the fix for issue #367 (DB connection
	// pool saturation) is active out-of-the-box. Set to 0 for unlimited
	// (pre-fix behavior), or a higher value for larger deployments.
	MaxConcurrency *int `json:"max_concurrency,omitempty" yaml:"max_concurrency,omitempty" koanf:"max_concurrency"`
}

// V1ReincarnateConfig holds Hub-side reincarnation settings in settings.yaml format.
type V1ReincarnateConfig struct {
	MoveBundle *V1MoveBundleConfig `json:"move_bundle,omitempty" yaml:"move_bundle,omitempty" koanf:"move_bundle"`
}

// V1MoveBundleConfig holds Hub-configured bounds and timeouts for cross-broker
// bundle moves (server.reincarnate.move_bundle, design §3.7).
type V1MoveBundleConfig struct {
	WorkspaceMaxBytes   int64  `json:"workspace_max_bytes,omitempty" yaml:"workspace_max_bytes,omitempty" koanf:"workspace_max_bytes"`
	WorkspaceMaxEntries int64  `json:"workspace_max_entries,omitempty" yaml:"workspace_max_entries,omitempty" koanf:"workspace_max_entries"`
	HomeMaxBytes        int64  `json:"home_max_bytes,omitempty" yaml:"home_max_bytes,omitempty" koanf:"home_max_bytes"`
	HomeMaxEntries      int64  `json:"home_max_entries,omitempty" yaml:"home_max_entries,omitempty" koanf:"home_max_entries"`
	MaxDepth            int    `json:"max_depth,omitempty" yaml:"max_depth,omitempty" koanf:"max_depth"`
	MaxPathLen          int    `json:"max_path_len,omitempty" yaml:"max_path_len,omitempty" koanf:"max_path_len"`
	PartSize            int64  `json:"part_size,omitempty" yaml:"part_size,omitempty" koanf:"part_size"`
	ExportTimeout       string `json:"export_timeout,omitempty" yaml:"export_timeout,omitempty" koanf:"export_timeout"`
	ImportTimeout       string `json:"import_timeout,omitempty" yaml:"import_timeout,omitempty" koanf:"import_timeout"`
	PartStallTimeout    string `json:"part_stall_timeout,omitempty" yaml:"part_stall_timeout,omitempty" koanf:"part_stall_timeout"`
}

// V1OIDCLoginConfig holds configuration for an external OIDC login provider
// in the versioned settings format (snake_case).
type V1OIDCLoginConfig struct {
	Enabled      *bool    `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	DisplayName  string   `json:"display_name,omitempty" yaml:"display_name,omitempty" koanf:"display_name"`
	IssuerURL    string   `json:"issuer_url,omitempty" yaml:"issuer_url,omitempty" koanf:"issuer_url"`
	ClientID     string   `json:"client_id,omitempty" yaml:"client_id,omitempty" koanf:"client_id"`
	ClientSecret string   `json:"client_secret,omitempty" yaml:"client_secret,omitempty" koanf:"client_secret"`
	Scopes       []string `json:"scopes,omitempty" yaml:"scopes,omitempty" koanf:"scopes"`
}

// V1FederationConfig is the admin API wire format for federation settings.
type V1FederationConfig struct {
	Enabled          *bool                   `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	TrustedIssuers   []V1TrustedIssuerConfig `json:"trusted_issuers,omitempty" yaml:"trusted_issuers,omitempty" koanf:"trusted_issuers"`
	Algorithms       []string                `json:"algorithms,omitempty" yaml:"algorithms,omitempty" koanf:"algorithms"`
	RefreshInterval  string                  `json:"refresh_interval,omitempty" yaml:"refresh_interval,omitempty" koanf:"refresh_interval"`
	DebounceInterval string                  `json:"debounce_interval,omitempty" yaml:"debounce_interval,omitempty" koanf:"debounce_interval"`
}

// V1TrustedIssuerConfig is the admin API wire format for a single trusted issuer.
type V1TrustedIssuerConfig struct {
	IssuerURL        string   `json:"issuer_url" yaml:"issuer_url" koanf:"issuer_url"`
	JWKSURL          string   `json:"jwks_url,omitempty" yaml:"jwks_url,omitempty" koanf:"jwks_url"`
	ExpectedAudience string   `json:"expected_audience,omitempty" yaml:"expected_audience,omitempty" koanf:"expected_audience"`
	AllowedProjects  []string `json:"allowed_projects,omitempty" yaml:"allowed_projects,omitempty" koanf:"allowed_projects"`
	AllowedRootUsers []string `json:"allowed_root_users,omitempty" yaml:"allowed_root_users,omitempty" koanf:"allowed_root_users"`
	DefaultScopes    []string `json:"default_scopes,omitempty" yaml:"default_scopes,omitempty" koanf:"default_scopes"`
	IssuerType       string   `json:"issuer_type,omitempty" yaml:"issuer_type,omitempty" koanf:"issuer_type"`
	DefaultRole      string   `json:"default_role,omitempty" yaml:"default_role,omitempty" koanf:"default_role"`
	AllowedEmails    []string `json:"allowed_emails,omitempty" yaml:"allowed_emails,omitempty" koanf:"allowed_emails"`
	// AllowedGCPProjects, AllowedDomains, AcceptUserTokens and
	// AllowVisitorGrants must stay the last four fields, in the same
	// position and order as on TrustedIssuerConfig (federation_config.go):
	// this file's own GlobalConfig<->V1Settings conversions do a direct
	// struct type conversion between the two (TrustedIssuerConfig(vi) and
	// V1TrustedIssuerConfig(ti), below), which requires identical field
	// name/type/order (struct tags aside).
	AllowedGCPProjects []string `json:"allowed_gcp_projects,omitempty" yaml:"allowed_gcp_projects,omitempty" koanf:"allowed_gcp_projects"`
	AllowedDomains     []string `json:"allowed_domains,omitempty" yaml:"allowed_domains,omitempty" koanf:"allowed_domains"`
	AcceptUserTokens   bool     `json:"accept_user_tokens,omitempty" yaml:"accept_user_tokens,omitempty" koanf:"accept_user_tokens"`
	AllowVisitorGrants bool     `json:"allow_visitor_grants,omitempty" yaml:"allow_visitor_grants,omitempty" koanf:"allow_visitor_grants"`
}

// V1NotificationChannelConfig holds configuration for an external notification channel.
type V1NotificationChannelConfig struct {
	ID               string            `json:"id,omitempty" yaml:"id,omitempty" koanf:"id"`
	Type             string            `json:"type" yaml:"type" koanf:"type"`
	Params           map[string]string `json:"params,omitempty" yaml:"params,omitempty" koanf:"params"`
	FilterTypes      []string          `json:"filter_types,omitempty" yaml:"filter_types,omitempty" koanf:"filter_types"`
	FilterUrgentOnly bool              `json:"filter_urgent_only,omitempty" yaml:"filter_urgent_only,omitempty" koanf:"filter_urgent_only"`
}

// V1MessageBrokerConfig configures the message broker adapter.
type V1MessageBrokerConfig struct {
	// Enabled controls whether the message broker is active. Default false.
	Enabled bool `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	// Type selects the broker adapter: "inprocess" (default). Future: "nats", "redis".
	Type string `json:"type,omitempty" yaml:"type,omitempty" koanf:"type"`
	// Types lists multiple broker plugin names for fan-out mode.
	// When non-empty, all listed plugins run concurrently via FanOutBroker.
	// Falls back to Type (singular) for backward compatibility.
	Types []string `json:"types,omitempty" yaml:"types,omitempty" koanf:"types"`
}

// V1NativeChatConfig configures the built-in native chat feature.
type V1NativeChatConfig struct {
	// Enabled controls whether the chat UI and the /api/v1/chat/* endpoints
	// are available. Nil (absent) means enabled: chat shipped default-on, so
	// an operator must opt out explicitly. A pointer is required to tell
	// "absent" apart from an explicit false — see EnabledSetting.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
}

// EnabledSetting returns the tri-state toggle: nil when the operator expressed
// no preference (callers must read that as enabled — chat is default-on),
// otherwise the explicit setting. Safe to call on a nil config.
func (nc *V1NativeChatConfig) EnabledSetting() *bool {
	if nc == nil {
		return nil
	}
	return nc.Enabled
}

// V1PluginsConfig configures external plugin loading for message brokers.
type V1PluginsConfig struct {
	// Broker maps plugin names to their configuration for message broker plugins.
	Broker map[string]V1PluginEntry `json:"broker,omitempty" yaml:"broker,omitempty" koanf:"broker"`
}

// V1PluginEntry holds configuration for a single plugin.
type V1PluginEntry struct {
	// Path is the explicit filesystem path to the plugin binary.
	// If empty, discovery will attempt to find it automatically.
	// Ignored when SelfManaged is true.
	Path string `json:"path,omitempty" yaml:"path,omitempty" koanf:"path"`
	// Config is an opaque key-value map passed to the plugin via Configure().
	Config map[string]string `json:"config,omitempty" yaml:"config,omitempty" koanf:"config"`
	// ConfigFile is the path to a standalone YAML config file for this plugin.
	// When set, the hub reads non-sensitive settings from this file and merges
	// them into the Config map. Secrets are loaded separately via SecretBackend.
	// If empty, the inline Config map is used as-is (backward compatible).
	ConfigFile string `json:"config_file,omitempty" yaml:"config_file,omitempty" koanf:"config_file"`
	// SelfManaged indicates the plugin manages its own process lifecycle.
	// The Hub connects to the plugin's RPC server rather than starting it.
	SelfManaged bool `json:"self_managed,omitempty" yaml:"self_managed,omitempty" koanf:"self_managed"`
	// Address is the network address for self-managed or gRPC plugins.
	// Required when SelfManaged is true or Mode is "grpc".
	Address string `json:"address,omitempty" yaml:"address,omitempty" koanf:"address"`
	// Mode selects the plugin communication mode: "" or "plugin" (default go-plugin
	// subprocess), "grpc" (standalone gRPC broker), "self-managed" (go-plugin RPC to
	// an externally-managed process). When empty, falls back to SelfManaged for
	// backward compatibility.
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`
	// TLSCertFile is the path to the client TLS certificate for mTLS.
	TLSCertFile string `json:"tls_cert_file,omitempty" yaml:"tls_cert_file,omitempty" koanf:"tls_cert_file"`
	// TLSKeyFile is the path to the client TLS private key for mTLS.
	TLSKeyFile string `json:"tls_key_file,omitempty" yaml:"tls_key_file,omitempty" koanf:"tls_key_file"`
	// TLSCAFile is the path to the CA certificate for verifying the server.
	TLSCAFile string `json:"tls_ca_file,omitempty" yaml:"tls_ca_file,omitempty" koanf:"tls_ca_file"`
	// TLSSkipVerify disables TLS certificate verification (for development).
	TLSSkipVerify bool `json:"tls_skip_verify,omitempty" yaml:"tls_skip_verify,omitempty" koanf:"tls_skip_verify"`

	// AuthType selects the per-RPC authentication mode for gRPC connections.
	// Supported values: "" or "none" (no auth), "google_id_token" (Google OIDC
	// ID token via metadata server or ADC). Required for authenticated remote
	// gRPC transport (Cloud Run, Kubernetes).
	AuthType string `json:"auth_type,omitempty" yaml:"auth_type,omitempty" koanf:"auth_type"`

	// AuthAudience is the target audience for ID tokens when AuthType is
	// "google_id_token". For Cloud Run, this is the service URL. For
	// Kubernetes, this is the bridge's expected audience claim.
	AuthAudience string `json:"auth_audience,omitempty" yaml:"auth_audience,omitempty" koanf:"auth_audience"`

	// Surface is the optional conversation surface this broker plugin binds to
	// (e.g. "slack", "discord", "telegram", "gchat", "teams", "native").
	// When set, channel→surface resolution uses this value for this plugin
	// instance before falling back to name-based mapping, allowing custom-named
	// instances (such as "slack-eu") to bind to their surface.
	Surface string `json:"surface,omitempty" yaml:"surface,omitempty" koanf:"surface"`

	// Disabled marks the plugin as administratively disabled. When true, the
	// Hub keeps the plugin's configuration and secrets intact but does not
	// start or wire the plugin into the event bus until re-enabled.
	Disabled bool `json:"disabled,omitempty" yaml:"disabled,omitempty" koanf:"disabled"`

	// EnvAllowlist lists additional Hub process environment variable names
	// (names only, never values) passed through to a hub-managed plugin
	// subprocess on top of the minimal base environment.
	EnvAllowlist []string `json:"env_allowlist,omitempty" yaml:"env_allowlist,omitempty" koanf:"env_allowlist"`
}

// V1TestIdentitiesConfig is server.hub.test_identities in the versioned
// settings layout.
type V1TestIdentitiesConfig struct {
	WorkloadIssuers []V1TestIdentityWorkloadIssuer `json:"workload_issuers,omitempty" yaml:"workload_issuers,omitempty" koanf:"workload_issuers"`
	// AdminWebSessions is server.hub.test_identities.admin_web_sessions
	// (see TestIdentitiesConfig.AdminWebSessions).
	AdminWebSessions string `json:"admin_web_sessions,omitempty" yaml:"admin_web_sessions,omitempty" koanf:"admin_web_sessions"`
	// OfflineAdminDelegations is
	// server.hub.test_identities.offline_admin_delegations (see
	// TestIdentitiesConfig.OfflineAdminDelegations).
	OfflineAdminDelegations string `json:"offline_admin_delegations,omitempty" yaml:"offline_admin_delegations,omitempty" koanf:"offline_admin_delegations"`
}

// V1TestIdentityWorkloadIssuer is one server.hub.test_identities.workload_issuers
// entry.
type V1TestIdentityWorkloadIssuer struct {
	Sub     string `json:"sub" yaml:"sub" koanf:"sub"`
	MaxTier string `json:"max_tier" yaml:"max_tier" koanf:"max_tier"`
}

// V1ServerHubConfig holds the Hub API server settings (when running scion-server).
type V1ServerHubConfig struct {
	Port      int    `json:"port,omitempty" yaml:"port,omitempty" koanf:"port"`
	Host      string `json:"host,omitempty" yaml:"host,omitempty" koanf:"host"`
	HubID     string `json:"hub_id,omitempty" yaml:"hub_id,omitempty" koanf:"hub_id"`
	HubName   string `json:"hub_name,omitempty" yaml:"hub_name,omitempty" koanf:"hub_name"`
	PublicURL string `json:"public_url,omitempty" yaml:"public_url,omitempty" koanf:"public_url"`
	// ContentURL is server.hub.content_url (ContentURLKey), the hub's content
	// host: a second public origin, apart from PublicURL, on which shared
	// artifacts are served. Empty, the default, serves them on PublicURL.
	// See ValidateContentURL.
	ContentURL string `json:"content_url,omitempty" yaml:"content_url,omitempty" koanf:"content_url"`
	// ContentURLAllowSameSite is server.hub.content_url_allow_same_site
	// (ContentURLAllowSameSiteKey): the override that lets ContentURL be on
	// PublicURL's registrable domain, which is refused without it. See
	// ContentURLHubConflict.
	ContentURLAllowSameSite *bool `json:"content_url_allow_same_site,omitempty" yaml:"content_url_allow_same_site,omitempty" koanf:"content_url_allow_same_site"`
	// HubClass is server.hub.class (see HubServerConfig.HubClass). It is
	// file/env only: the server-config API refuses it in every mode.
	HubClass string `json:"class,omitempty" yaml:"class,omitempty" koanf:"class"`
	// HA is server.hub.ha (see HubServerConfig.HA). It is file/env only:
	// the server-config API refuses it in every mode.
	HA bool `json:"ha,omitempty" yaml:"ha,omitempty" koanf:"ha"`
	// TestIdentities is server.hub.test_identities (see
	// HubServerConfig.TestIdentities). It is file/env only: the
	// server-config API refuses it in every mode.
	TestIdentities *V1TestIdentitiesConfig `json:"test_identities,omitempty" yaml:"test_identities,omitempty" koanf:"test_identities"`
	// GCPProjectID is server.hub.gcp_project_id (see
	// HubServerConfig.GCPProjectID): the hub's own GCP project, used for
	// service-account minting, the Policy Troubleshooter quota project and
	// the hub's metrics and trace export. Read once at startup. It is
	// file/env only: the server-config API refuses it in every mode and GET
	// leaves it out (HubGCPProjectIDKey).
	GCPProjectID string `json:"gcp_project_id,omitempty" yaml:"gcp_project_id,omitempty" koanf:"gcp_project_id"`
	// GCPAmbientIdentity is server.hub.gcp_ambient_identity (see
	// HubServerConfig.GCPAmbientIdentity): controls whether the Hub probes
	// ambient GCP Application Default Credentials at startup for GCP agent
	// identity features. Nil means mode-dependent default (off on workstation
	// and test-class hubs, on for other hosted hubs). File/env only: the
	// server-config API refuses it in every mode and GET leaves it out
	// (HubGCPAmbientIdentityKey).
	GCPAmbientIdentity *bool `json:"gcp_ambient_identity,omitempty" yaml:"gcp_ambient_identity,omitempty" koanf:"gcp_ambient_identity"`
	// AgentEndpoint optionally overrides the Hub URL injected into agents as
	// SCION_HUB_ENDPOINT, without changing PublicURL's other uses (invite
	// links, chat-bridge links, the OIDC issuer default, the cloudrun_invoker
	// audience default). Must be scheme://host[:port] only when set — see
	// config.ValidateAgentEndpoint for the exact rules and the normalized
	// form this field should hold.
	AgentEndpoint string `json:"agent_endpoint,omitempty" yaml:"agent_endpoint,omitempty" koanf:"agent_endpoint"`
	// InternalURL optionally sets the Hub URL hub-managed broker plugins
	// call the Hub API on (their hub_url); see HubServerConfig.InternalURL.
	// public_url stays the public URL of record. File/env only: the
	// server-config API refuses it in every mode (HubInternalURLKey).
	InternalURL string `json:"internal_url,omitempty" yaml:"internal_url,omitempty" koanf:"internal_url"`
	// PublicIngress configures server.hub.public_ingress (ptone/scion#11037).
	// Operator-only (file/env): the server-config API refuses writes in every
	// mode and blanks it on GET (HubPublicIngressKey).
	PublicIngress *V1ServerHubPublicIngressConfig `json:"public_ingress,omitempty" yaml:"public_ingress,omitempty" koanf:"public_ingress"`
	// MonitoringDashboardURL is an optional absolute http(s) URL of an
	// external monitoring dashboard; the Health page links to it when set.
	// See ValidateMonitoringDashboardURL.
	MonitoringDashboardURL string        `json:"monitoring_dashboard_url,omitempty" yaml:"monitoring_dashboard_url,omitempty" koanf:"monitoring_dashboard_url"`
	ReadTimeout            string        `json:"read_timeout,omitempty" yaml:"read_timeout,omitempty" koanf:"read_timeout"`
	WriteTimeout           string        `json:"write_timeout,omitempty" yaml:"write_timeout,omitempty" koanf:"write_timeout"`
	CORS                   *V1CORSConfig `json:"cors,omitempty" yaml:"cors,omitempty" koanf:"cors"`
	AdminEmails            []string      `json:"admin_emails,omitempty" yaml:"admin_emails,omitempty" koanf:"admin_emails"`
	// AllowedImportSources is server.hub.allowed_import_sources (see
	// HubServerConfig.AllowedImportSources). It is settings-file only (no env):
	// the server-config API refuses it in every mode (AllowedImportSourcesKey).
	AllowedImportSources []string `json:"allowed_import_sources,omitempty" yaml:"allowed_import_sources,omitempty" koanf:"allowed_import_sources"`
	// AllowedCloneHosts is server.hub.allowed_clone_hosts (see
	// HubServerConfig.AllowedCloneHosts). It is settings-file only (no env):
	// the server-config API refuses it in every mode (AllowedCloneHostsKey).
	AllowedCloneHosts []string `json:"allowed_clone_hosts,omitempty" yaml:"allowed_clone_hosts,omitempty" koanf:"allowed_clone_hosts"`
	// ImportFetchMaxConcurrent is server.hub.import_fetch_max_concurrent (see
	// HubServerConfig.ImportFetchMaxConcurrent). Zero or unset uses the hub
	// default.
	ImportFetchMaxConcurrent *int `json:"import_fetch_max_concurrent,omitempty" yaml:"import_fetch_max_concurrent,omitempty" koanf:"import_fetch_max_concurrent"`
	// Experiments seeds initial hub-wide experiment overrides into the Hub
	// database at startup (server.hub.experiments). Applied only when no
	// admin-managed overrides exist in the database; persisted admin overrides
	// always win. Env override: SCION_SEED_SERVER_HUB_EXPERIMENTS.
	Experiments map[string]bool `json:"experiments,omitempty" yaml:"experiments,omitempty" koanf:"experiments"`

	// SoftDeleteRetention is how long soft-deleted agents are retained (e.g., "72h").
	SoftDeleteRetention string `json:"soft_delete_retention,omitempty" yaml:"soft_delete_retention,omitempty" koanf:"soft_delete_retention"`
	// SoftDeleteRetainFiles controls whether workspace files are preserved during soft-delete.
	SoftDeleteRetainFiles *bool `json:"soft_delete_retain_files,omitempty" yaml:"soft_delete_retain_files,omitempty" koanf:"soft_delete_retain_files"`
	// AuditRetentionDays is the number of days to retain mutation audit records
	// in the Hub database (default 90; 0 disables cleanup; negative rejected).
	AuditRetentionDays *int `json:"audit_retention_days,omitempty" yaml:"audit_retention_days,omitempty" koanf:"audit_retention_days"`
	// Chat holds web chat server limits (server.hub.chat).
	Chat *V1ServerHubChatConfig `json:"chat,omitempty" yaml:"chat,omitempty" koanf:"chat"`
	// Uploads holds web upload limits (server.hub.uploads).
	Uploads *V1ServerHubUploadsConfig `json:"uploads,omitempty" yaml:"uploads,omitempty" koanf:"uploads"`
	// APIRateLimits holds Hub-wide and default per-project HTTP API rate limits
	// (server.hub.api_rate_limits, ptone/scion#302).
	APIRateLimits *V1ServerHubAPIRateLimitsConfig `json:"api_rate_limits,omitempty" yaml:"api_rate_limits,omitempty" koanf:"api_rate_limits"`
	// GCPIAMCheckMode controls whether IAM actAs permission is checked when
	// binding a GCP service account to an agent.
	// "off" (default) or "enforce".
	GCPIAMCheckMode string `json:"gcp_iam_check_mode,omitempty" yaml:"gcp_iam_check_mode,omitempty" koanf:"gcp_iam_check_mode"`
	// GCPIAMDenyUnknownPolicy controls behavior when deny policies cannot be
	// evaluated. "fail-open" (default) or "fail-closed".
	GCPIAMDenyUnknownPolicy string `json:"gcp_iam_deny_unknown_policy,omitempty" yaml:"gcp_iam_deny_unknown_policy,omitempty" koanf:"gcp_iam_deny_unknown_policy"`
	// AutoSuspendStalled controls whether stalled agents are automatically suspended.
	AutoSuspendStalled *bool `json:"auto_suspend_stalled,omitempty" yaml:"auto_suspend_stalled,omitempty" koanf:"auto_suspend_stalled"`
	// StalledThreshold is how long before an agent is marked stalled (e.g., "5m", "10m").
	StalledThreshold string `json:"stalled_threshold,omitempty" yaml:"stalled_threshold,omitempty" koanf:"stalled_threshold"`
	// AutoSuspendIdle controls whether idle, completed, and harness-error agents are automatically suspended.
	AutoSuspendIdle *bool `json:"auto_suspend_idle,omitempty" yaml:"auto_suspend_idle,omitempty" koanf:"auto_suspend_idle"`
	// IdleSuspendAfter is how long an agent must hold a suspend-eligible activity before idle auto-suspend applies (default "15m", minimum "5m").
	IdleSuspendAfter string `json:"idle_suspend_after,omitempty" yaml:"idle_suspend_after,omitempty" koanf:"idle_suspend_after"`
	// BackgroundLivenessCapLocal caps how long a low-CPU background process keeps a local-runtime agent from auto-suspending (default "2h", "0s" disables).
	BackgroundLivenessCapLocal string `json:"background_liveness_cap_local,omitempty" yaml:"background_liveness_cap_local,omitempty" koanf:"background_liveness_cap_local"`
	// BackgroundLivenessCapReserved caps how long a low-CPU background process keeps a reserving-runtime agent (kubernetes, cloudrun, substrate) from auto-suspending (default "30m", "0s" disables).
	BackgroundLivenessCapReserved string `json:"background_liveness_cap_reserved,omitempty" yaml:"background_liveness_cap_reserved,omitempty" koanf:"background_liveness_cap_reserved"`
	// MissingAgentGrace is how long a running agent must be absent from its
	// runtime broker's complete heartbeat inventory before the Hub marks it
	// as having no container (e.g., "3m"; minimum "1m").
	MissingAgentGrace string `json:"missing_agent_grace,omitempty" yaml:"missing_agent_grace,omitempty" koanf:"missing_agent_grace"`
	// MessageReadyHold bounds how long a message held awaiting agent harness
	// readiness (hold_kind=ready) waits before expiring to failed (default "5m").
	MessageReadyHold string `json:"message_ready_hold,omitempty" yaml:"message_ready_hold,omitempty" koanf:"message_ready_hold"`
	// StartClaimLeaseTTL is the lease of a start claim; the holder renews it
	// every third of this (e.g., "90s"; 30s to 5m).
	StartClaimLeaseTTL string `json:"start_claim_lease_ttl,omitempty" yaml:"start_claim_lease_ttl,omitempty" koanf:"start_claim_lease_ttl"`
	// StartMaxDuration is the hard deadline on any agent start, including a
	// wait for another hub node (e.g., "12m"; minimum 11m).
	StartMaxDuration string `json:"start_max_duration,omitempty" yaml:"start_max_duration,omitempty" koanf:"start_max_duration"`
	// StartUnconfirmedHold is the longest a start whose outcome is unknown
	// blocks other starts of the agent (e.g., "17m"; minimum 16m).
	StartUnconfirmedHold string `json:"start_unconfirmed_hold,omitempty" yaml:"start_unconfirmed_hold,omitempty" koanf:"start_unconfirmed_hold"`
	// StartCreateUnconfirmedHold is StartUnconfirmedHold for a new agent's
	// create-and-start (e.g., "16m"; 16m up to StartUnconfirmedHold).
	StartCreateUnconfirmedHold string `json:"start_create_unconfirmed_hold,omitempty" yaml:"start_create_unconfirmed_hold,omitempty" koanf:"start_create_unconfirmed_hold"`
	// DisableLegacyStorageFallback disables legacy un-namespaced storage path fallback.
	DisableLegacyStorageFallback *bool `json:"disable_legacy_storage_fallback,omitempty" yaml:"disable_legacy_storage_fallback,omitempty" koanf:"disable_legacy_storage_fallback"`
	// PerfTrace turns on per-request performance tracing. Off by default.
	PerfTrace *bool `json:"perf_trace,omitempty" yaml:"perf_trace,omitempty" koanf:"perf_trace"`
	// CSPReportRawSamples adds browser policy report samples to the log.
	// Off by default.
	CSPReportRawSamples *bool `json:"csp_report_raw_samples,omitempty" yaml:"csp_report_raw_samples,omitempty" koanf:"csp_report_raw_samples"`
	// MembershipSweepReportOnly makes the membership-standing sweep log and
	// audit the agents it would hold, without holding or stopping them.
	// Off by default.
	MembershipSweepReportOnly *bool `json:"membership_sweep_report_only,omitempty" yaml:"membership_sweep_report_only,omitempty" koanf:"membership_sweep_report_only"`
	// LaunchTimeout is the whole-launch budget for an opted-in launch (e.g., "5m").
	LaunchTimeout string `json:"launch_timeout,omitempty" yaml:"launch_timeout,omitempty" koanf:"launch_timeout"`
	// LaunchKeepaliveSeconds is the broker keepalive interval, in seconds.
	// It is sent to the broker with each asynchronous create and sets the
	// reaper's staleness window (8x this value).
	LaunchKeepaliveSeconds *int `json:"launch_keepalive_seconds,omitempty" yaml:"launch_keepalive_seconds,omitempty" koanf:"launch_keepalive_seconds"`
	// Conduit holds the conduit relay and grant settings (hub.conduit
	// experiment). Read at startup; changes need a restart.
	Conduit *V1ServerHubConduitConfig `json:"conduit,omitempty" yaml:"conduit,omitempty" koanf:"conduit"`
	// PortProxy holds the agent port proxy settings. Read at startup;
	// changes need a restart.
	PortProxy *V1ServerHubPortProxyConfig `json:"port_proxy,omitempty" yaml:"port_proxy,omitempty" koanf:"port_proxy"`
	// SSE holds the browser events stream settings. Read at startup;
	// restart required to change.
	SSE *V1ServerHubSSEConfig `json:"sse,omitempty" yaml:"sse,omitempty" koanf:"sse"`
	// PlatformRequestTimeout is the request timeout of the platform in
	// front of the hub (e.g. "900s"; no default, 150s-24h). When set, the
	// events stream maximum age and the conduit session lifetime cap are
	// clamped to 0.8 of it. Read at startup.
	PlatformRequestTimeout string `json:"platform_request_timeout,omitempty" yaml:"platform_request_timeout,omitempty" koanf:"platform_request_timeout"`
	// Observability holds the hub's own metrics and trace export switches
	// (server.hub.observability). Read at startup; changes need a restart.
	Observability *V1ServerHubObservabilityConfig `json:"observability,omitempty" yaml:"observability,omitempty" koanf:"observability"`
	// SystemOne holds Hub-wide System One rule evaluation settings
	// (server.hub.system_one).
	SystemOne *V1ServerHubSystemOneConfig `json:"system_one,omitempty" yaml:"system_one,omitempty" koanf:"system_one"`
	// Branding holds Hub-wide UI branding settings (server.hub.branding).
	Branding *BrandingConfig `json:"branding,omitempty" yaml:"branding,omitempty" koanf:"branding"`
	// Schedules holds the limits on recurring schedules
	// (server.hub.schedules). Read at startup.
	Schedules *V1ServerHubSchedulesConfig `json:"schedules,omitempty" yaml:"schedules,omitempty" koanf:"schedules"`
	// ProjectBundles holds Hub-configurable size, count, and timeout limits
	// for project template bundle export and import (server.hub.project_bundles).
	// Read at startup.
	ProjectBundles *V1ServerHubProjectBundlesConfig `json:"project_bundles,omitempty" yaml:"project_bundles,omitempty" koanf:"project_bundles"`
	// DefaultMessageMode is the message mode of a new agent when neither the
	// create request, its template nor its parent agent sets one ("" =
	// "project"; one of none, lineage, branch, project). Read at startup.
	DefaultMessageMode string `json:"default_message_mode,omitempty" yaml:"default_message_mode,omitempty" koanf:"default_message_mode"`
	// ImageDigestsFile is server.hub.image_digests_file (HubImageDigestsFileKey):
	// path to a deploy-time JSON manifest of pinned bundled scion-* image
	// digests (ptone/scion#6858 Phase 4). Overridden by SCION_IMAGE_DIGESTS_FILE.
	// Operator-only (file/env): read once at startup and never API-writable.
	ImageDigestsFile string `json:"image_digests_file,omitempty" yaml:"image_digests_file,omitempty" koanf:"image_digests_file"`
	// InitFirewall configures the hub-wide operator-authoritative egress
	// firewall policy sent on every broker dispatch and unioned with the
	// broker's own policy when an agent opts into SCION_INIT_FIREWALL. Read
	// at startup.
	InitFirewall *V1InitFirewallConfig `json:"init_firewall,omitempty" yaml:"init_firewall,omitempty" koanf:"init_firewall"`
}

// V1ServerHubSchedulesConfig holds the limits on recurring schedules
// (server.hub.schedules).
type V1ServerHubSchedulesConfig struct {
	// MinInterval is the shortest interval a recurring schedule may fire at
	// (e.g. "5m"; default "5m", "0s" turns the check off, at most "24h").
	MinInterval string `json:"min_interval,omitempty" yaml:"min_interval,omitempty" koanf:"min_interval"`
	// MaxActivePerProject caps the active recurring schedules of one
	// project (default 100; 0 = no cap).
	MaxActivePerProject *int `json:"max_active_per_project,omitempty" yaml:"max_active_per_project,omitempty" koanf:"max_active_per_project"`
}

// V1ServerHubProjectBundlesConfig holds Hub-configurable limits for project
// template bundle export and import (server.hub.project_bundles).
type V1ServerHubProjectBundlesConfig struct {
	MaxCompressedBytes        int64  `json:"max_compressed_bytes,omitempty" yaml:"max_compressed_bytes,omitempty" koanf:"max_compressed_bytes"`
	MaxUnpackedBytes          int64  `json:"max_unpacked_bytes,omitempty" yaml:"max_unpacked_bytes,omitempty" koanf:"max_unpacked_bytes"`
	MaxFiles                  int    `json:"max_files,omitempty" yaml:"max_files,omitempty" koanf:"max_files"`
	MaxPathBytes              int    `json:"max_path_bytes,omitempty" yaml:"max_path_bytes,omitempty" koanf:"max_path_bytes"`
	MaxManifestBytes          int64  `json:"max_manifest_bytes,omitempty" yaml:"max_manifest_bytes,omitempty" koanf:"max_manifest_bytes"`
	MaxYAMLNodes              int    `json:"max_yaml_nodes,omitempty" yaml:"max_yaml_nodes,omitempty" koanf:"max_yaml_nodes"`
	MaxYAMLDepth              int    `json:"max_yaml_depth,omitempty" yaml:"max_yaml_depth,omitempty" koanf:"max_yaml_depth"`
	MaxTemplateFileBytes      int64  `json:"max_template_file_bytes,omitempty" yaml:"max_template_file_bytes,omitempty" koanf:"max_template_file_bytes"`
	MaxHarnessConfigFileBytes int64  `json:"max_harness_config_file_bytes,omitempty" yaml:"max_harness_config_file_bytes,omitempty" koanf:"max_harness_config_file_bytes"`
	MaxSkillFileBytes         int64  `json:"max_skill_file_bytes,omitempty" yaml:"max_skill_file_bytes,omitempty" koanf:"max_skill_file_bytes"`
	MaxHookFileBytes          int64  `json:"max_hook_file_bytes,omitempty" yaml:"max_hook_file_bytes,omitempty" koanf:"max_hook_file_bytes"`
	MaxReadmeBytes            int64  `json:"max_readme_bytes,omitempty" yaml:"max_readme_bytes,omitempty" koanf:"max_readme_bytes"`
	MaxTemplates              int    `json:"max_templates,omitempty" yaml:"max_templates,omitempty" koanf:"max_templates"`
	MaxHarnessConfigs         int    `json:"max_harness_configs,omitempty" yaml:"max_harness_configs,omitempty" koanf:"max_harness_configs"`
	MaxSkills                 int    `json:"max_skills,omitempty" yaml:"max_skills,omitempty" koanf:"max_skills"`
	MaxEnvVars                int    `json:"max_env_vars,omitempty" yaml:"max_env_vars,omitempty" koanf:"max_env_vars"`
	ImportTimeout             string `json:"import_timeout,omitempty" yaml:"import_timeout,omitempty" koanf:"import_timeout"`
}

// V1ServerHubSystemOneConfig holds Hub-wide System One rule evaluation
// settings (server.hub.system_one). Concurrency and rate limits apply per Hub
// replica.
type V1ServerHubSystemOneConfig struct {
	// MaxEvalTime bounds wall-clock evaluation of System One rules on a
	// single message (e.g. "3s"; default "3s", hard max "30s").
	MaxEvalTime string `json:"max_eval_time,omitempty" yaml:"max_eval_time,omitempty" koanf:"max_eval_time"`
	// MaxInFlightPerProject caps concurrent in-flight System One evaluations
	// per project per Hub replica (default 4; 0 = unlimited).
	MaxInFlightPerProject *int `json:"max_in_flight_per_project,omitempty" yaml:"max_in_flight_per_project,omitempty" koanf:"max_in_flight_per_project"`
	// AdmissionWait bounds how long an evaluation waits for per-project and
	// per-instance admission permits before returning capacity (e.g. "100ms";
	// default "100ms", hard max "30s").
	AdmissionWait string `json:"admission_wait,omitempty" yaml:"admission_wait,omitempty" koanf:"admission_wait"`
	// SecretNames maps System One adapter IDs to extra permitted named-secret
	// keys (server.hub.system_one.secret_names). Startup/operator-only: never
	// writable or echoed through the server-config API.
	SecretNames map[string][]string `json:"secret_names,omitempty" yaml:"secret_names,omitempty" koanf:"secret_names"`
}

// V1ServerHubObservabilityConfig holds the switches for the hub's own
// metrics and trace export (server.hub.observability). A nil switch is
// unset: the hub then keeps the rule that applied before the switch existed
// (see HubObservabilityConfig).
type V1ServerHubObservabilityConfig struct {
	// MetricsEnabled turns the hub metrics exporter on or off.
	MetricsEnabled *bool `json:"metrics_enabled,omitempty" yaml:"metrics_enabled,omitempty" koanf:"metrics_enabled"`
	// TracingEnabled turns the hub trace exporter on or off.
	TracingEnabled *bool `json:"tracing_enabled,omitempty" yaml:"tracing_enabled,omitempty" koanf:"tracing_enabled"`
}

// V1ServerHubSSEConfig holds the browser events stream settings of the hub
// server (server.hub.sse). Validated at startup (HubSSEConfig.Validate); an
// invalid value is a startup error.
type V1ServerHubSSEConfig struct {
	// MaxConnectionAge is the maximum age of an events stream before the
	// hub sends a reconnect hint and closes it (e.g. "10m"; default "10m",
	// 1m-24h). Jittered by +/-20% per stream; clamped to 0.8 of
	// platform_request_timeout when that is set.
	MaxConnectionAge string `json:"max_connection_age,omitempty" yaml:"max_connection_age,omitempty" koanf:"max_connection_age"`
	// HeartbeatInterval is the interval between events stream heartbeats
	// (e.g. "30s"; default "30s", 5s-1m).
	HeartbeatInterval string `json:"heartbeat_interval,omitempty" yaml:"heartbeat_interval,omitempty" koanf:"heartbeat_interval"`
	// MaxStreamsPerUser is the maximum concurrent events streams one user
	// may hold on a single hub instance (default 8, 1-1000).
	MaxStreamsPerUser int `json:"max_streams_per_user,omitempty" yaml:"max_streams_per_user,omitempty" koanf:"max_streams_per_user"`
}

// V1ServerHubPortProxyConfig holds the agent port proxy settings of the
// hub server (server.hub.port_proxy). Validated at startup
// (HubPortProxyConfig.Validate); an invalid value is a startup error.
type V1ServerHubPortProxyConfig struct {
	// ResponseHeaderTimeout bounds the wait for an agent port's response
	// headers, the WebSocket handshake included (e.g. "60s"; default
	// "60s", between "5s" and "10m"). The body is not time-limited.
	ResponseHeaderTimeout string `json:"response_header_timeout,omitempty" yaml:"response_header_timeout,omitempty" koanf:"response_header_timeout"`
	// ViewTTL is how long a page view link stays valid (experiment
	// hub.port_view; e.g. "2h"; default "2h", between "15m" and "24h").
	ViewTTL string `json:"view_ttl,omitempty" yaml:"view_ttl,omitempty" koanf:"view_ttl"`
}

// V1ServerHubConduitConfig holds the conduit settings of the hub server
// (design v2.4 §3.9, §3.10). All values are validated at startup
// (HubConduitConfig.Validate); an invalid value is a startup error.
type V1ServerHubConduitConfig struct {
	// GrantKeyActivation is the publish-before-sign delay of a new grant
	// key (e.g. "15m"; minimum "1m").
	GrantKeyActivation string `json:"grant_key_activation,omitempty" yaml:"grant_key_activation,omitempty" koanf:"grant_key_activation"`
	// TCPAllowedPorts lists additional agent-local ports a TCP stream
	// grant may target besides the agent's exposed ports. The reserved
	// ports (9810, 18380, 18381) are always refused. Empty: exposed ports only.
	TCPAllowedPorts []int `json:"tcp_allowed_ports,omitempty" yaml:"tcp_allowed_ports,omitempty" koanf:"tcp_allowed_ports"`
	// DisableSSH turns off the agents' SSH server; other streams still work.
	DisableSSH bool `json:"disable_ssh,omitempty" yaml:"disable_ssh,omitempty" koanf:"disable_ssh"`
	// DenyPorts are agent-local ports no tunnel may reach, even if allowed.
	DenyPorts []int `json:"deny_ports,omitempty" yaml:"deny_ports,omitempty" koanf:"deny_ports"`
	// DisableSSHSocketForwarding refuses SSH Unix socket forwarding.
	DisableSSHSocketForwarding bool `json:"disable_ssh_socket_forwarding,omitempty" yaml:"disable_ssh_socket_forwarding,omitempty" koanf:"disable_ssh_socket_forwarding"`
	// InternalListen is the host:port of the internal relay API listener.
	// It must be reachable only inside the cluster/VPC. Without
	// InternalTLSCertFile it must be a loopback address.
	InternalListen string `json:"internal_listen,omitempty" yaml:"internal_listen,omitempty" koanf:"internal_listen"`
	// InternalAdvertise is the base URL other hub nodes use to reach this
	// node's internal listener (default: derived from POD_IP or the listen
	// host).
	InternalAdvertise string `json:"internal_advertise,omitempty" yaml:"internal_advertise,omitempty" koanf:"internal_advertise"`
	// InternalTLSCertFile and InternalTLSKeyFile are the PEM certificate
	// chain and private key the internal listener serves TLS with (both
	// or neither). Without them internal_listen must be loopback.
	InternalTLSCertFile string `json:"internal_tls_cert_file,omitempty" yaml:"internal_tls_cert_file,omitempty" koanf:"internal_tls_cert_file"`
	InternalTLSKeyFile  string `json:"internal_tls_key_file,omitempty" yaml:"internal_tls_key_file,omitempty" koanf:"internal_tls_key_file"`
	// InternalTLSCAFile is the PEM CA bundle internal hop clients verify
	// peers with; it replaces the system roots. A private or internal CA
	// requires it.
	InternalTLSCAFile string `json:"internal_tls_ca_file,omitempty" yaml:"internal_tls_ca_file,omitempty" koanf:"internal_tls_ca_file"`
	// InternalTLSServerName is the name internal hop clients verify in
	// the peer certificate instead of the dialed host.
	InternalTLSServerName string `json:"internal_tls_server_name,omitempty" yaml:"internal_tls_server_name,omitempty" koanf:"internal_tls_server_name"`
	// PeerAuth selects relay-peer authentication. Requests are always
	// HMAC-signed with a key derived from the hub signing secret; "oidc"
	// also requires an OIDC ID token, "auto" (default) adds it on GCP, and
	// "hmac" uses the signature alone.
	PeerAuth string `json:"peer_auth,omitempty" yaml:"peer_auth,omitempty" koanf:"peer_auth"`
	// PeerServiceAccounts is the OIDC allow-list of caller service-account
	// emails (default: this node's own service account).
	PeerServiceAccounts []string `json:"peer_service_accounts,omitempty" yaml:"peer_service_accounts,omitempty" koanf:"peer_service_accounts"`
	// PeerAudience is the OIDC ID token audience (default
	// "scion-conduit-relay-peer"); it must be identical on every node.
	PeerAudience string `json:"peer_audience,omitempty" yaml:"peer_audience,omitempty" koanf:"peer_audience"`
	// ReconnectWindow is the jitter window a planned close (GoAway) gives
	// targets to redial in (e.g. "5s"; default "5s", 0s-5m).
	ReconnectWindow string `json:"reconnect_window,omitempty" yaml:"reconnect_window,omitempty" koanf:"reconnect_window"`
	// InstanceID is this node's relay instance id; it must be unique among
	// live hub processes (default: POD_NAME, else the host name plus a
	// random per-process suffix).
	InstanceID string `json:"instance_id,omitempty" yaml:"instance_id,omitempty" koanf:"instance_id"`
	// AuthzRecheckInterval is the period of the re-check sweep of open
	// user streams (e.g. "60s"; default "60s", 1s-10m).
	AuthzRecheckInterval string `json:"authz_recheck_interval,omitempty" yaml:"authz_recheck_interval,omitempty" koanf:"authz_recheck_interval"`
	// LifetimeCap is the platform lifetime cap of a conduit session
	// (e.g. "3500s"; default "3500s", 90s-24h). The relay sends GoAway
	// 60s before it.
	LifetimeCap string `json:"lifetime_cap,omitempty" yaml:"lifetime_cap,omitempty" koanf:"lifetime_cap"`
	// ShutdownGrace is the time the platform allows between SIGTERM and
	// killing the process (e.g. "10s"; no default, greater than 0 when
	// set). When set, the SIGTERM GoAway drain deadline is cut to
	// shutdown_grace - 2s (1ms at or below 2s); unset, it stays 30s.
	// Read at startup.
	ShutdownGrace string `json:"shutdown_grace,omitempty" yaml:"shutdown_grace,omitempty" koanf:"shutdown_grace"`
	// ShutdownLameDuck is how long the hub keeps its HTTP listeners open
	// after marking itself shutting down (/healthz and /readyz return 503;
	// new non-broker requests get retryable 503 + Retry-After) before
	// closing listeners for HTTP drain (e.g. "6s", "0s" to disable). Read
	// at startup.
	ShutdownLameDuck string `json:"shutdown_lame_duck,omitempty" yaml:"shutdown_lame_duck,omitempty" koanf:"shutdown_lame_duck"`
	// ProxySessionMaxAge bounds how long a user conduit session admitted
	// through trusted-proxy authentication may open new tunnels, counted
	// from admission (e.g. "30m"; default "1h", 5m-1h).
	ProxySessionMaxAge string `json:"proxy_session_max_age,omitempty" yaml:"proxy_session_max_age,omitempty" koanf:"proxy_session_max_age"`
	// StreamAuthzMax is the authorization interval of open streams per
	// originating principal kind: when a stream reaches it, the hub
	// re-checks the principal and renews or closes the stream (defaults
	// "8h" for user, "24h" for broker and agent; each 1m-168h).
	StreamAuthzMax *V1ServerHubConduitStreamAuthzMax `json:"stream_authz_max,omitempty" yaml:"stream_authz_max,omitempty" koanf:"stream_authz_max"`
	// RelayMode is "in_process" (default: every hub process runs a relay)
	// or "external" (the hub runs no relay; separate relay processes,
	// scion server --role relay, hold the conduit sessions). Read at
	// startup.
	RelayMode string `json:"relay_mode,omitempty" yaml:"relay_mode,omitempty" koanf:"relay_mode"`
	// Ingress is "proxy" (default: the hub reverse-proxies each conduit
	// dial to the chosen relay) or "redirect" (the hub answers with the
	// relay's public URL), in external relay mode. Read at startup.
	Ingress string `json:"ingress,omitempty" yaml:"ingress,omitempty" koanf:"ingress"`
	// TargetStreamDeadlines is "off" (default) or "enforce": whether
	// targets enforce user streams' authorization deadlines locally
	// (design §3.5, Target-side deadlines). The value is published to
	// targets with the grant keys. The hub renews hub-held user streams
	// to renewal-capable targets in both modes; with enforce, an open it
	// cannot keep renewed is refused (503 unavailable,
	// stream_renewal_unavailable). Requires the hub.conduit experiment.
	TargetStreamDeadlines string `json:"target_stream_deadlines,omitempty" yaml:"target_stream_deadlines,omitempty" koanf:"target_stream_deadlines"`
	// PeerSecret is the dedicated relay-peer secret: raw octets (one
	// trailing newline removed), at least 32 of them, 16 distinct:
	// the HMAC key of every relay-peer call is derived from it wherever a
	// separate relay runs. Required in external mode and on --role relay;
	// it must differ from the session secret. Never stored in the
	// database, returned by the server-config API or logged. Read at
	// startup.
	PeerSecret string `json:"peer_secret,omitempty" yaml:"peer_secret,omitempty" koanf:"peer_secret"`
	// PeerKeyFile is this node's relay-peer private key file (PEM PKCS #8
	// Ed25519). When set, the node signs relay-peer calls with it; its
	// instance_id must be set and listed in peers with the matching public
	// key. Read at startup.
	PeerKeyFile string `json:"peer_key_file,omitempty" yaml:"peer_key_file,omitempty" koanf:"peer_key_file"`
	// Peers lists the relay peers enrolled with their own keys. Read at
	// startup.
	Peers []V1ServerHubConduitPeer `json:"peers,omitempty" yaml:"peers,omitempty" koanf:"peers"`
}

// V1ServerHubConduitPeer is one enrolled relay peer
// (server.hub.conduit.peers).
type V1ServerHubConduitPeer struct {
	ID   string                      `json:"id,omitempty" yaml:"id,omitempty" koanf:"id"`
	Role string                      `json:"role,omitempty" yaml:"role,omitempty" koanf:"role"`
	Keys []V1ServerHubConduitPeerKey `json:"keys,omitempty" yaml:"keys,omitempty" koanf:"keys"`
}

// V1ServerHubConduitPeerKey is one enrolled public key of a relay peer.
type V1ServerHubConduitPeerKey struct {
	KeyID     string `json:"key_id,omitempty" yaml:"key_id,omitempty" koanf:"key_id"`
	PublicKey string `json:"public_key,omitempty" yaml:"public_key,omitempty" koanf:"public_key"`
}

// conduitPeersFromV1 converts server.hub.conduit.peers to HubConduitPeer.
func conduitPeersFromV1(in []V1ServerHubConduitPeer) []HubConduitPeer {
	if len(in) == 0 {
		return nil
	}
	out := make([]HubConduitPeer, 0, len(in))
	for _, p := range in {
		hp := HubConduitPeer{ID: p.ID, Role: p.Role}
		for _, k := range p.Keys {
			hp.Keys = append(hp.Keys, HubConduitPeerKey(k))
		}
		out = append(out, hp)
	}
	return out
}

// conduitPeersToV1 converts HubConduitPeer to server.hub.conduit.peers.
func conduitPeersToV1(in []HubConduitPeer) []V1ServerHubConduitPeer {
	if len(in) == 0 {
		return nil
	}
	out := make([]V1ServerHubConduitPeer, 0, len(in))
	for _, p := range in {
		vp := V1ServerHubConduitPeer{ID: p.ID, Role: p.Role}
		for _, k := range p.Keys {
			vp.Keys = append(vp.Keys, V1ServerHubConduitPeerKey(k))
		}
		out = append(out, vp)
	}
	return out
}

// V1ServerRelayConfig holds the settings of a separate relay process,
// scion server --role relay (server.relay; design §3.9 "Separate relay").
// Settings it shares with the hub's relay stay under server.hub.conduit.
type V1ServerRelayConfig struct {
	// HubInternalURL is the base URL of the hub internal API the relay
	// calls for admission, RPCs and re-checks (any hub replica serves it).
	HubInternalURL string `json:"hub_internal_url,omitempty" yaml:"hub_internal_url,omitempty" koanf:"hub_internal_url"`
	// PublicURL is the relay's own public URL, recorded as its
	// relay_instances.public_endpoint.
	PublicURL string `json:"public_url,omitempty" yaml:"public_url,omitempty" koanf:"public_url"`
	// Singleton asserts a non-HA singleton relay (required on Cloud Run).
	Singleton bool `json:"singleton,omitempty" yaml:"singleton,omitempty" koanf:"singleton"`
}

// V1ServerMCPOAuthStaticClientConfig configures a preregistered public OAuth
// 2.1 client for the MCP Authorization Server (server.mcp.oauth.static_clients).
type V1ServerMCPOAuthStaticClientConfig struct {
	ClientID      string   `json:"client_id,omitempty" yaml:"client_id,omitempty" koanf:"client_id"`
	ClientName    string   `json:"client_name,omitempty" yaml:"client_name,omitempty" koanf:"client_name"`
	RedirectURIs  []string `json:"redirect_uris,omitempty" yaml:"redirect_uris,omitempty" koanf:"redirect_uris"`
	AllowedScopes []string `json:"allowed_scopes,omitempty" yaml:"allowed_scopes,omitempty" koanf:"allowed_scopes"`
}

// V1ServerMCPOAuthConfig holds MCP OAuth 2.1 Authorization Server settings
// under server.mcp.oauth.
type V1ServerMCPOAuthConfig struct {
	StaticClients []V1ServerMCPOAuthStaticClientConfig `json:"static_clients,omitempty" yaml:"static_clients,omitempty" koanf:"static_clients"`
}

// V1ServerMCPConfig holds the MCP server listener settings in settings.yaml
// format (server.mcp; ptone/scion#8137).
type V1ServerMCPConfig struct {
	Enabled                bool                    `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	Host                   string                  `json:"host,omitempty" yaml:"host,omitempty" koanf:"host"`
	Port                   int                     `json:"port,omitempty" yaml:"port,omitempty" koanf:"port"`
	Path                   string                  `json:"path,omitempty" yaml:"path,omitempty" koanf:"path"`
	PublicURL              string                  `json:"public_url,omitempty" yaml:"public_url,omitempty" koanf:"public_url"`
	HubEndpoint            string                  `json:"hub_endpoint,omitempty" yaml:"hub_endpoint,omitempty" koanf:"hub_endpoint"`
	AllowedOrigins         []string                `json:"allowed_origins,omitempty" yaml:"allowed_origins,omitempty" koanf:"allowed_origins"`
	MaxStreamsPerPrincipal int                     `json:"max_streams_per_principal,omitempty" yaml:"max_streams_per_principal,omitempty" koanf:"max_streams_per_principal"`
	StreamWait             string                  `json:"stream_wait,omitempty" yaml:"stream_wait,omitempty" koanf:"stream_wait"`
	OAuth                  *V1ServerMCPOAuthConfig `json:"oauth,omitempty" yaml:"oauth,omitempty" koanf:"oauth"`
}

// V1ServerHubConduitStreamAuthzMax holds
// server.hub.conduit.stream_authz_max.
type V1ServerHubConduitStreamAuthzMax struct {
	User   string `json:"user,omitempty" yaml:"user,omitempty" koanf:"user"`
	Broker string `json:"broker,omitempty" yaml:"broker,omitempty" koanf:"broker"`
	Agent  string `json:"agent,omitempty" yaml:"agent,omitempty" koanf:"agent"`
}

// V1BrokerConfig holds Runtime Broker configuration.
// Includes broker identity fields previously in hub client config.
type V1BrokerConfig struct {
	Enabled              bool          `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	Port                 int           `json:"port,omitempty" yaml:"port,omitempty" koanf:"port"`
	Host                 string        `json:"host,omitempty" yaml:"host,omitempty" koanf:"host"`
	ReadTimeout          string        `json:"read_timeout,omitempty" yaml:"read_timeout,omitempty" koanf:"read_timeout"`
	WriteTimeout         string        `json:"write_timeout,omitempty" yaml:"write_timeout,omitempty" koanf:"write_timeout"`
	HubEndpoint          string        `json:"hub_endpoint,omitempty" yaml:"hub_endpoint,omitempty" koanf:"hub_endpoint"`
	ContainerHubEndpoint string        `json:"container_hub_endpoint,omitempty" yaml:"container_hub_endpoint,omitempty" koanf:"container_hub_endpoint"`
	BrokerID             string        `json:"broker_id,omitempty" yaml:"broker_id,omitempty" koanf:"broker_id"`
	BrokerName           string        `json:"broker_name,omitempty" yaml:"broker_name,omitempty" koanf:"broker_name"`
	BrokerNickname       string        `json:"broker_nickname,omitempty" yaml:"broker_nickname,omitempty" koanf:"broker_nickname"`
	BrokerToken          string        `json:"broker_token,omitempty" yaml:"broker_token,omitempty" koanf:"broker_token"`
	AutoProvide          *bool         `json:"auto_provide,omitempty" yaml:"auto_provide,omitempty" koanf:"auto_provide"`
	CORS                 *V1CORSConfig `json:"cors,omitempty" yaml:"cors,omitempty" koanf:"cors"`
	// AllowContainerScriptHarnesses controls whether this broker will
	// dispatch agents whose harness-config declares container-script
	// provisioning. Defaults to true; set false to block container-script dispatches.
	AllowContainerScriptHarnesses *bool `json:"allow_container_script_harnesses,omitempty" yaml:"allow_container_script_harnesses,omitempty" koanf:"allow_container_script_harnesses"`
	// StateDir is the base directory of this broker's runtime state (launch
	// journal, dispatch attempts, pending env-gather); the broker uses
	// <state_dir>/<broker-id>. Empty means ~/.scion/runtime-broker-state.
	// Must be absolute or start with ~/. Flat Runtime Broker instances do
	// not use it. Read at startup.
	StateDir string `json:"state_dir,omitempty" yaml:"state_dir,omitempty" koanf:"state_dir"`
	// InitFirewall configures the operator-authoritative egress firewall
	// policy applied when an agent opts into SCION_INIT_FIREWALL.
	InitFirewall *V1InitFirewallConfig `json:"init_firewall,omitempty" yaml:"init_firewall,omitempty" koanf:"init_firewall"`
	// ConduitDeliverRuntimes lists the runtime names whose agents may deliver
	// messages over Conduit when the hub enables hub.conduit_deliver. When
	// unset (nil), defaults to [cloudrun, kubernetes, docker]; an explicit
	// empty list (&[]string{}) disables Conduit delivery on all runtimes.
	// Brokers connected to several hubs always use exec regardless of this
	// setting.
	ConduitDeliverRuntimes *[]string `json:"conduit_deliver_runtimes,omitempty" yaml:"conduit_deliver_runtimes,omitempty" koanf:"conduit_deliver_runtimes"`
	// Instances declares the flat (single-target) Runtime Broker instances
	// this process hosts (.design/flat-runtime-brokers-contract.md section 2).
	// Empty or absent means legacy hosting. Each key must be unique; there is
	// no limit on the number of entries. Without the Hub in the same process
	// the host needs a validated remote activation
	// (CheckRuntimeBrokerInstanceHosting).
	// Read only through LoadGlobalConfig / LoadRuntimeBrokerInstances; project
	// settings never configure instances.
	Instances []V1RuntimeBrokerInstanceConfig `json:"instances,omitempty" yaml:"instances,omitempty" koanf:"instances"`
}

// V1InitFirewallConfig holds an operator-authoritative egress firewall
// policy (server.broker.init_firewall and server.hub.init_firewall).
type V1InitFirewallConfig struct {
	AllowDomains []string `json:"allow_domains,omitempty" yaml:"allow_domains,omitempty" koanf:"allow_domains"`
	AllowSSH     bool     `json:"allow_ssh,omitempty" yaml:"allow_ssh,omitempty" koanf:"allow_ssh"`
}

// V1RuntimeBrokerInstanceConfig is one flat Runtime Broker instance.
type V1RuntimeBrokerInstanceConfig struct {
	// Key is the immutable local instance key; it names the instance's state
	// directory. Changing it means a different instance.
	Key string `json:"key" yaml:"key" koanf:"key"`
	// Name is the Runtime Broker name registered with the Hub (a mutable
	// label, not identity). Required.
	Name string `json:"name" yaml:"name" koanf:"name"`
	// RuntimeTarget declares the instance's single runtime target.
	RuntimeTarget *V1RuntimeTargetConfig `json:"runtime_target,omitempty" yaml:"runtime_target,omitempty" koanf:"runtime_target"`
	// AgentDefaults are the workload defaults of the agents this instance
	// runs. Local operator policy, read from the global settings file only.
	AgentDefaults *V1InstanceAgentDefaults `json:"agent_defaults,omitempty" yaml:"agent_defaults,omitempty" koanf:"agent_defaults"`
	// SupportedWorkloads declares the workload classes this flat instance's
	// target technically supports ("agents", "desktops"). Unspecified defaults
	// to ["agents"].
	SupportedWorkloads []string `json:"supported_workloads,omitempty" yaml:"supported_workloads,omitempty" koanf:"supported_workloads"`
	// EnabledWorkloads declares the administrator's local opt-in workload
	// classes ("agents", "desktops"). Unspecified (nil) defaults to ["agents"];
	// an explicit empty slice enables no workloads.
	EnabledWorkloads []string `json:"enabled_workloads,omitempty" yaml:"enabled_workloads,omitempty" koanf:"enabled_workloads"`
}

// V1InstanceAgentDefaults are a flat Runtime Broker instance's workload
// defaults (.design/flat-runtime-brokers/contract-appendix-p3.md FC1, FC5).
// Field names and types are exactly those of the V1ProfileConfig fields
// they replace, so a profile's workload block converts by copy. Each value
// takes the rung the profile's value took in that field's own precedence
// chain: a template, the agent's own config or a request still wins
// wherever it won over the profile, and an unset value falls through to the
// same lower settings rungs.
type V1InstanceAgentDefaults struct {
	DefaultHarnessConfig string                       `json:"default_harness_config,omitempty" yaml:"default_harness_config,omitempty" koanf:"default_harness_config"`
	ImageRegistry        string                       `json:"image_registry,omitempty" yaml:"image_registry,omitempty" koanf:"image_registry"`
	Volumes              []api.VolumeMount            `json:"volumes,omitempty" yaml:"volumes,omitempty" koanf:"volumes"`
	Resources            *api.ResourceSpec            `json:"resources,omitempty" yaml:"resources,omitempty" koanf:"resources"`
	HarnessOverrides     map[string]V1HarnessOverride `json:"harness_overrides,omitempty" yaml:"harness_overrides,omitempty" koanf:"harness_overrides"`
	Secrets              []api.RequiredSecret         `json:"secrets,omitempty" yaml:"secrets,omitempty" koanf:"secrets"`
	CloneDepth           api.CloneDepth               `json:"clone_depth,omitempty" yaml:"clone_depth,omitempty" koanf:"clone_depth"`
	SparsePaths          []string                     `json:"sparse_paths,omitempty" yaml:"sparse_paths,omitempty" koanf:"sparse_paths"`
}

// V1RuntimeTargetConfig declares a flat Runtime Broker's runtime target.
// Context, Namespace and Kubeconfig are Kubernetes-only. Kubeconfig is an
// optional absolute path to this instance's own kubeconfig file; it stays
// local (never sent to the Hub, never identity).
type V1RuntimeTargetConfig struct {
	Type        string `json:"type" yaml:"type" koanf:"type"`
	DisplayName string `json:"display_name,omitempty" yaml:"display_name,omitempty" koanf:"display_name"`
	// Hardened opts a Docker Runtime Broker instance into hardened Docker
	// mode: agent containers run with --security-opt no-new-privileges,
	// --cap-drop ALL plus only the minimal capabilities sciontool init needs
	// before dropping privileges, GCS FUSE mounts are refused, and
	// SCION_HARDENED=1 instructs init to remove /etc/sudoers.d grants, strip
	// sudo's setuid bit, and fail closed if a root container cannot drop to a
	// non-zero UID/GID. Default false (existing behavior unchanged). Local
	// operator policy: never part of the runtime target descriptor, persisted
	// target identity, or presentation. Docker only.
	Hardened   bool   `json:"hardened,omitempty" yaml:"hardened,omitempty" koanf:"hardened"`
	Context    string `json:"context,omitempty" yaml:"context,omitempty" koanf:"context"`
	Namespace  string `json:"namespace,omitempty" yaml:"namespace,omitempty" koanf:"namespace"`
	Kubeconfig string `json:"kubeconfig,omitempty" yaml:"kubeconfig,omitempty" koanf:"kubeconfig"`
	// KubernetesBlockServiceAccount and KubernetesServiceAccountMappings are
	// this Kubernetes instance's own GCP identity policy (the "block"
	// ServiceAccount and the "assign" GSA-to-KSA mapping), the flat
	// counterparts of the runtime entry settings of the same name. They are
	// local operator policy: never part of the Hub's runtime target
	// descriptor or the persisted target identity. Kubernetes only.
	KubernetesBlockServiceAccount    string            `json:"kubernetes_block_service_account,omitempty" yaml:"kubernetes_block_service_account,omitempty" koanf:"kubernetes_block_service_account"`
	KubernetesServiceAccountMappings map[string]string `json:"kubernetes_service_account_mappings,omitempty" yaml:"kubernetes_service_account_mappings,omitempty" koanf:"kubernetes_service_account_mappings"`
	// WorkloadIdentityPool is the flat counterpart of the runtime entry
	// setting of the same name (V1RuntimeConfig.WorkloadIdentityPool).
	// Local operator policy: never part of the runtime target descriptor,
	// the persisted target identity or the presentation. Kubernetes only.
	WorkloadIdentityPool string `json:"workload_identity_pool,omitempty" yaml:"workload_identity_pool,omitempty" koanf:"workload_identity_pool"`
	// CreateServiceAccounts opts this flat Kubernetes instance into creating
	// (or reusing a Scion-labeled) conventional Kubernetes ServiceAccount
	// (<gsa-account-id>) via a single Get-by-name in the instance namespace
	// when kubernetes_service_account_mappings misses and the Hub authorizes
	// creation (ptone/scion#7967). Default false. Local operator policy:
	// never part of the runtime target descriptor, the persisted target
	// identity or the presentation. Kubernetes only.
	CreateServiceAccounts bool `json:"create_service_accounts,omitempty" yaml:"create_service_accounts,omitempty" koanf:"create_service_accounts"`
	// GCPServiceAccount is the optional user-managed Google Service Account
	// email (<name>@<project>.iam.gserviceaccount.com) bound via Workload
	// Identity to this Kubernetes instance's default agent ServiceAccount
	// (the identity agent pods assume in GCP identity passthrough mode).
	// Default Compute Engine and App Engine service accounts and
	// Google-managed service agents are refused. Local operator policy:
	// never part of the runtime target descriptor, the persisted target
	// identity or the presentation. Kubernetes only.
	GCPServiceAccount string `json:"gcp_service_account,omitempty" yaml:"gcp_service_account,omitempty" koanf:"gcp_service_account"`
	// SharedDirStorageClass and SharedDirSize are this Kubernetes
	// instance's defaults for the ReadWriteMany PVCs backing project shared
	// dirs: the flat counterparts of the runtime entry and profile settings
	// of the same name, at the same rung (the agent's own kubernetes
	// block wins over them). Local operator policy: never part
	// of the persisted target identity. Kubernetes only.
	SharedDirStorageClass string `json:"shared_dir_storage_class,omitempty" yaml:"shared_dir_storage_class,omitempty" koanf:"shared_dir_storage_class"`
	SharedDirSize         string `json:"shared_dir_size,omitempty" yaml:"shared_dir_size,omitempty" koanf:"shared_dir_size"`
	// GKE forces GKE mode on this Kubernetes instance's runtime; false
	// means auto-detect, as for the runtime entry's gke. PriorityClassName
	// is the instance's default pod spec.priorityClassName, below the
	// agent's own (inline or persisted) kubernetes.priorityClassName.
	// Kubernetes only.
	GKE               bool   `json:"gke,omitempty" yaml:"gke,omitempty" koanf:"gke"`
	PriorityClassName string `json:"priority_class_name,omitempty" yaml:"priority_class_name,omitempty" koanf:"priority_class_name"`
	// SafeToEvict is the instance's safe_to_evict default: nil is unset,
	// and an explicit false or true is kept as written. The agent's own
	// kubernetes.safeToEvict wins over it. Kubernetes only.
	SafeToEvict *bool `json:"safe_to_evict,omitempty" yaml:"safe_to_evict,omitempty" koanf:"safe_to_evict"`
	// NodeSelector, Tolerations and RuntimeClassName are this Kubernetes
	// instance's pod placement: the flat counterpart of the runtime entry
	// fields of the same names. Unlike the defaults above, the operator owns
	// them: an agent may add node selector keys, but it cannot change a key
	// set here or the runtime class, and its tolerations must be among
	// these, so none are allowed when none are set here
	// (config.ApplyOperatorPlacement).
	// Read from the activated
	// instance policy on every start; a change takes effect on restart.
	// Kubernetes only.
	NodeSelector     map[string]string   `json:"node_selector,omitempty" yaml:"node_selector,omitempty" koanf:"node_selector"`
	Tolerations      []api.K8sToleration `json:"tolerations,omitempty" yaml:"tolerations,omitempty" koanf:"tolerations"`
	RuntimeClassName string              `json:"runtime_class_name,omitempty" yaml:"runtime_class_name,omitempty" koanf:"runtime_class_name"`
	// SharedDirStorageBackend, SharedDirStorageBackends, HomeStorageBackend
	// and HomeStorageLeaf are removed per-instance storage overrides
	// (design: no per-runtime storage overrides): server.project_storage places every agent's storage.
	// They still parse so that validation can reject them by name
	// (RemovedStorageOverrideErrors); nothing reads them.
	SharedDirStorageBackend  string            `json:"shared_dir_storage_backend,omitempty" yaml:"shared_dir_storage_backend,omitempty" koanf:"shared_dir_storage_backend"`
	SharedDirStorageBackends map[string]string `json:"shared_dir_storage_backends,omitempty" yaml:"shared_dir_storage_backends,omitempty" koanf:"shared_dir_storage_backends"`
	HomeStorageBackend       string            `json:"home_storage_backend,omitempty" yaml:"home_storage_backend,omitempty" koanf:"home_storage_backend"`
	HomeStorageLeaf          string            `json:"home_storage_leaf,omitempty" yaml:"home_storage_leaf,omitempty" koanf:"home_storage_leaf"`
	// ProjectID, Region, ServiceAccount, BlockServiceAccount,
	// AssignableServiceAccounts, Network, Subnetwork and CredentialsFile are a
	// Cloud Run instance's target (contract amendment P5-CR, CR1; Identity Part
	// B). ProjectID selects the GCP project, whose probed project number plus
	// Region is the target's identity. ServiceAccount (the default passthrough
	// identity), BlockServiceAccount (the required no-role identity agents with
	// no GCP identity run as), AssignableServiceAccounts (the allow-list of
	// user-managed service accounts agents may be assigned), Network and
	// Subnetwork (the VPC agents reach the NFS share over) are local operator
	// policy. CredentialsFile is the absolute path of this instance's own GCP
	// credentials file, its only credential source. None of them (except Region)
	// is sent to the Hub. Cloud Run only.
	ProjectID                 string   `json:"project_id,omitempty" yaml:"project_id,omitempty" koanf:"project_id"`
	Region                    string   `json:"region,omitempty" yaml:"region,omitempty" koanf:"region"`
	ServiceAccount            string   `json:"service_account,omitempty" yaml:"service_account,omitempty" koanf:"service_account"`
	BlockServiceAccount       string   `json:"block_service_account,omitempty" yaml:"block_service_account,omitempty" koanf:"block_service_account"`
	AssignableServiceAccounts []string `json:"assignable_service_accounts,omitempty" yaml:"assignable_service_accounts,omitempty" koanf:"assignable_service_accounts"`
	Network                   string   `json:"network,omitempty" yaml:"network,omitempty" koanf:"network"`
	Subnetwork                string   `json:"subnetwork,omitempty" yaml:"subnetwork,omitempty" koanf:"subnetwork"`
	CredentialsFile           string   `json:"credentials_file,omitempty" yaml:"credentials_file,omitempty" koanf:"credentials_file"`
}

// KubernetesRuntimeConfig returns the runtime entry form of a Kubernetes
// target, which a flat instance's runtime is built from: its context,
// namespace, GKE mode and default priority class. ListAllNamespaces stays
// false, because an instance is one cluster and namespace.
func (t *V1RuntimeTargetConfig) KubernetesRuntimeConfig() V1RuntimeConfig {
	return V1RuntimeConfig{Type: RuntimeTargetTypeKubernetes, Context: t.Context, Namespace: t.Namespace,
		GKE: t.GKE, PriorityClassName: t.PriorityClassName}
}

// V1DatabaseConfig holds database settings.
type V1DatabaseConfig struct {
	Driver             string `json:"driver,omitempty" yaml:"driver,omitempty" koanf:"driver"`
	URL                string `json:"url,omitempty" yaml:"url,omitempty" koanf:"url"`
	MaxOpenConns       int    `json:"max_open_conns,omitempty" yaml:"max_open_conns,omitempty" koanf:"max_open_conns"`
	MaxIdleConns       int    `json:"max_idle_conns,omitempty" yaml:"max_idle_conns,omitempty" koanf:"max_idle_conns"`
	EventPoolMaxConns  int    `json:"event_pool_max_conns,omitempty" yaml:"event_pool_max_conns,omitempty" koanf:"event_pool_max_conns"`
	CommandBusMaxConns int    `json:"command_bus_max_conns,omitempty" yaml:"command_bus_max_conns,omitempty" koanf:"command_bus_max_conns"`
	PluginMaxOpenConns int    `json:"plugin_max_open_conns,omitempty" yaml:"plugin_max_open_conns,omitempty" koanf:"plugin_max_open_conns"`
	ConnMaxLifetime    string `json:"conn_max_lifetime,omitempty" yaml:"conn_max_lifetime,omitempty" koanf:"conn_max_lifetime"`
	ConnMaxIdleTime    string `json:"conn_max_idle_time,omitempty" yaml:"conn_max_idle_time,omitempty" koanf:"conn_max_idle_time"`
	// AllowShadowedSchema lets the hub start (and the maintenance commands
	// that migrate its database run) on PostgreSQL when the migration would
	// create a new table set that hides existing hub tables
	// later on the search_path. See DatabaseConfig.AllowShadowedSchema.
	AllowShadowedSchema bool `json:"allow_shadowed_schema,omitempty" yaml:"allow_shadowed_schema,omitempty" koanf:"allow_shadowed_schema"`
	// RelayRole is an optional PostgreSQL role granted the minimum privileges
	// needed by `scion server --role relay` after schema migration runs. See
	// DatabaseConfig.RelayRole.
	RelayRole string `json:"relay_role,omitempty" yaml:"relay_role,omitempty" koanf:"relay_role"`
	// TxDiagnostics configures transaction-hold and lock-wait diagnostics.
	// See TxDiagnosticsConfig.
	TxDiagnostics *TxDiagnosticsConfig `json:"tx_diagnostics,omitempty" yaml:"tx_diagnostics,omitempty" koanf:"tx_diagnostics"`
}

// V1AuthConfig holds authentication settings.
type V1AuthConfig struct {
	// Mode selects the human auth mode. "proxy" is the only value the code
	// checks: the server then uses the proxy authenticator configured under
	// Proxy and offers no OAuth providers. Any other value, including ""
	// (the default), "oauth" and "dev", leaves the hub handling
	// authentication itself. Dev auth is enabled by the --dev-auth flag or
	// the server.auth.dev_mode setting (DevMode), not by Mode.
	Mode                  string   `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`
	DevMode               bool     `json:"dev_mode,omitempty" yaml:"dev_mode,omitempty" koanf:"dev_mode"`
	DevToken              string   `json:"dev_token,omitempty" yaml:"dev_token,omitempty" koanf:"dev_token"`
	DevTokenFile          string   `json:"dev_token_file,omitempty" yaml:"dev_token_file,omitempty" koanf:"dev_token_file"`
	AuthorizedDomains     []string `json:"authorized_domains,omitempty" yaml:"authorized_domains,omitempty" koanf:"authorized_domains"`
	UserAccessMode        string   `json:"user_access_mode,omitempty" yaml:"user_access_mode,omitempty" koanf:"user_access_mode"`
	DefaultUserRole       string   `json:"default_user_role,omitempty" yaml:"default_user_role,omitempty" koanf:"default_user_role"`
	AllowSelfServiceMerge *bool    `json:"allow_self_service_merge,omitempty" yaml:"allow_self_service_merge,omitempty" koanf:"allow_self_service_merge"`
	// AgentRunScope selects how the hub treats the run an agent token was
	// issued for: "off" (default) or "observe".
	AgentRunScope string `json:"agent_run_scope,omitempty" yaml:"agent_run_scope,omitempty" koanf:"agent_run_scope"`
	// AgentRunScopeLegacyUntil (RFC 3339) is when tokens issued without a
	// run stop being accepted by run-scope checks.
	AgentRunScopeLegacyUntil string             `json:"agent_run_scope_legacy_until,omitempty" yaml:"agent_run_scope_legacy_until,omitempty" koanf:"agent_run_scope_legacy_until"`
	Proxy                    *V1ProxyConfig     `json:"proxy,omitempty" yaml:"proxy,omitempty" koanf:"proxy"`
	Transport                *V1TransportConfig `json:"transport,omitempty" yaml:"transport,omitempty" koanf:"transport"`
	Username                 string             `json:"username,omitempty" yaml:"username,omitempty" koanf:"username"`
	DisplayName              string             `json:"display_name,omitempty" yaml:"display_name,omitempty" koanf:"display_name"`
	Email                    string             `json:"email,omitempty" yaml:"email,omitempty" koanf:"email"`
}

// V1TransportConfig holds transport-layer auth settings for agent outbound requests.
type V1TransportConfig struct {
	// Mode selects the transport auth mode: "none" (default), "cloudrun_invoker", or "iap".
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`
	// OIDCAudience is the OIDC audience for transport tokens.
	OIDCAudience string `json:"oidc_audience,omitempty" yaml:"oidc_audience,omitempty" koanf:"oidc_audience"`
	// PlatformAuthSA is the dedicated SA email used for transport-layer auth.
	PlatformAuthSA string `json:"platform_auth_sa,omitempty" yaml:"platform_auth_sa,omitempty" koanf:"platform_auth_sa"`
}

// V1ProxyConfig holds proxy authentication settings (consulted when auth.mode == "proxy").
type V1ProxyConfig struct {
	// Provider selects the proxy auth provider: "iap" or "jwt".
	Provider string `json:"provider,omitempty" yaml:"provider,omitempty" koanf:"provider"`
	// IAP holds Google IAP-specific settings.
	IAP *V1IAPConfig `json:"iap,omitempty" yaml:"iap,omitempty" koanf:"iap"`
	// JWT holds settings for the generic JWT proxy auth provider.
	JWT *V1JWTAuthConfig `json:"jwt,omitempty" yaml:"jwt,omitempty" koanf:"jwt"`
	// RequireTrustedProxyIP enables defense-in-depth IP allowlisting.
	RequireTrustedProxyIP bool `json:"require_trusted_proxy_ip,omitempty" yaml:"require_trusted_proxy_ip,omitempty" koanf:"require_trusted_proxy_ip"`
	// DriverPrincipals lists the exact emails of the browser drivers that
	// may carry test identity web sessions through the proxy
	// (ProxyDriverPrincipalsKey). Startup config only; never API-writable.
	DriverPrincipals []string `json:"driver_principals,omitempty" yaml:"driver_principals,omitempty" koanf:"driver_principals"`
	// DriverTokenAudience is the audience (the IAP OAuth client ID) of a
	// driver's Google ID token (ProxyDriverTokenAudienceKey). Startup config
	// only; never API-writable.
	DriverTokenAudience string `json:"driver_token_audience,omitempty" yaml:"driver_token_audience,omitempty" koanf:"driver_token_audience"`
}

// V1IAPConfig holds Google IAP-specific settings.
type V1IAPConfig struct {
	// Audience is the expected audience claim — MANDATORY for IAP.
	Audience string `json:"audience,omitempty" yaml:"audience,omitempty" koanf:"audience"`
	// Issuer overrides the default IAP issuer (for testing).
	Issuer string `json:"issuer,omitempty" yaml:"issuer,omitempty" koanf:"issuer"`
	// JWKSURL overrides the default IAP JWKS URL (for testing).
	JWKSURL string `json:"jwks_url,omitempty" yaml:"jwks_url,omitempty" koanf:"jwks_url"`
}

// V1JWTAuthConfig holds settings for the generic JWT proxy auth provider
// (V1/snake_case settings.yaml equivalent of JWTAuthConfig).
type V1JWTAuthConfig struct {
	Header          string             `json:"header,omitempty" yaml:"header,omitempty" koanf:"header"`
	IdentityHeaders []string           `json:"identity_headers,omitempty" yaml:"identity_headers,omitempty" koanf:"identity_headers"`
	Algorithm       string             `json:"algorithm,omitempty" yaml:"algorithm,omitempty" koanf:"algorithm"`
	Issuer          string             `json:"issuer,omitempty" yaml:"issuer,omitempty" koanf:"issuer"`
	Audience        string             `json:"audience,omitempty" yaml:"audience,omitempty" koanf:"audience"`
	JWKSURL         string             `json:"jwks_url,omitempty" yaml:"jwks_url,omitempty" koanf:"jwks_url"`
	JWKSFile        string             `json:"jwks_file,omitempty" yaml:"jwks_file,omitempty" koanf:"jwks_file"`
	PublicKeyFile   string             `json:"public_key_file,omitempty" yaml:"public_key_file,omitempty" koanf:"public_key_file"`
	Claims          *V1JWTClaimsConfig `json:"claims,omitempty" yaml:"claims,omitempty" koanf:"claims"`
}

// V1JWTClaimsConfig maps JWT claim names to identity fields (V1/snake_case
// settings.yaml equivalent of JWTClaimsConfig).
type V1JWTClaimsConfig struct {
	Email       string `json:"email,omitempty" yaml:"email,omitempty" koanf:"email"`
	Subject     string `json:"subject,omitempty" yaml:"subject,omitempty" koanf:"subject"`
	DisplayName string `json:"display_name,omitempty" yaml:"display_name,omitempty" koanf:"display_name"`
	Domain      string `json:"domain,omitempty" yaml:"domain,omitempty" koanf:"domain"`
}

// V1OAuthConfig holds OAuth provider configurations.
type V1OAuthConfig struct {
	Web    *V1OAuthClientConfig `json:"web,omitempty" yaml:"web,omitempty" koanf:"web"`
	CLI    *V1OAuthClientConfig `json:"cli,omitempty" yaml:"cli,omitempty" koanf:"cli"`
	Device *V1OAuthClientConfig `json:"device,omitempty" yaml:"device,omitempty" koanf:"device"`
}

// V1OAuthClientConfig holds OAuth provider settings for a specific client type.
type V1OAuthClientConfig struct {
	Google *V1OAuthProviderConfig `json:"google,omitempty" yaml:"google,omitempty" koanf:"google"`
	GitHub *V1OAuthProviderConfig `json:"github,omitempty" yaml:"github,omitempty" koanf:"github"`
}

// V1OAuthProviderConfig holds OAuth credentials for a single provider.
type V1OAuthProviderConfig struct {
	ClientID     string `json:"client_id,omitempty" yaml:"client_id,omitempty" koanf:"client_id"`
	ClientSecret string `json:"client_secret,omitempty" yaml:"client_secret,omitempty" koanf:"client_secret"`
}

// V1StorageConfig holds storage settings.
type V1StorageConfig struct {
	Provider       string `json:"provider,omitempty" yaml:"provider,omitempty" koanf:"provider"`
	Bucket         string `json:"bucket,omitempty" yaml:"bucket,omitempty" koanf:"bucket"`
	LocalPath      string `json:"local_path,omitempty" yaml:"local_path,omitempty" koanf:"local_path"`
	Region         string `json:"region,omitempty" yaml:"region,omitempty" koanf:"region"`
	Endpoint       string `json:"endpoint,omitempty" yaml:"endpoint,omitempty" koanf:"endpoint"`
	ForcePathStyle bool   `json:"force_path_style,omitempty" yaml:"force_path_style,omitempty" koanf:"force_path_style"`
}

// V1WorkspaceStorageConfig selects the workspace storage backend.
// Backend defaults to "local" (today's node-local behavior). When set to "nfs",
// the NFS sub-block configures shared network-attached workspace storage.
// "cloudrun-volume" and "gke-shared-volume" select vendor-managed volume backends.
type V1WorkspaceStorageConfig struct {
	Backend         string                   `json:"backend,omitempty" yaml:"backend,omitempty" koanf:"backend"` // "local" | "nfs" | "cloudrun-volume" | "gke-shared-volume"
	NFS             *V1NFSConfig             `json:"nfs,omitempty" yaml:"nfs,omitempty" koanf:"nfs"`
	CloudRunVolume  *V1CloudRunVolumeConfig  `json:"cloudrun_volume,omitempty" yaml:"cloudrun_volume,omitempty" koanf:"cloudrun_volume"`
	GKESharedVolume *V1GKESharedVolumeConfig `json:"gke_shared_volume,omitempty" yaml:"gke_shared_volume,omitempty" koanf:"gke_shared_volume"`
}

// V1NFSConfig holds NFS workspace storage settings.
type V1NFSConfig struct {
	// MountRoot is the local base under which each share is mounted at <MountRoot>/<share.ID>.
	MountRoot string `json:"mount_root,omitempty" yaml:"mount_root,omitempty" koanf:"mount_root"`
	// MountOptions are passed to mount.nfs. Default "vers=3,hard,nconnect=4,_netdev".
	// NFSv4.1 requires Filestore Enterprise/zonal or self-hosted NFS; basic/HDD
	// (BASIC_HDD) supports NFSv3 only. We use Postgres advisory locks, not NFS
	// flock, so v3 is fine for correctness.
	MountOptions string       `json:"mount_options,omitempty" yaml:"mount_options,omitempty" koanf:"mount_options"`
	Shares       []V1NFSShare `json:"shares,omitempty" yaml:"shares,omitempty" koanf:"shares"`

	// AutoMount lets a Runtime Broker mount each share itself, at
	// <MountRoot>/<share.ID>, in the background at startup and again before
	// each NFS-backed dispatch to a local-container runtime (dispatches to
	// Kubernetes or Cloud Run never mount). A broker whose default runtime
	// is Kubernetes or Cloud Run never mounts, even with AutoMount on; it
	// only verifies. Default false: the operator (or the kubelet, on
	// Kubernetes) provides the mounts, and the broker only checks them
	// read-only for /healthz and scion doctor. Mounting requires the broker
	// to run as root (mount.nfs checks uid 0). Only server.workspace_storage
	// reads this field; shared_dir_storage ignores it.
	AutoMount bool `json:"auto_mount,omitempty" yaml:"auto_mount,omitempty" koanf:"auto_mount"`

	// Stable, node-independent ownership for NFS-backed trees.
	// Default 1000:1000 to converge with the K8s pod UID/GID.
	UID int `json:"uid,omitempty" yaml:"uid,omitempty" koanf:"uid"` // default 1000
	GID int `json:"gid,omitempty" yaml:"gid,omitempty" koanf:"gid"` // default 1000

	// Kubernetes realization
	StorageClass string `json:"storage_class,omitempty" yaml:"storage_class,omitempty" koanf:"storage_class"`
	SubPathRoot  string `json:"subpath_root,omitempty" yaml:"subpath_root,omitempty" koanf:"subpath_root"` // default "projects"
}

// V1NFSShare identifies a single NFS export that may be mounted by a Runtime Broker.
type V1NFSShare struct {
	ID     string `json:"id,omitempty" yaml:"id,omitempty" koanf:"id"`                // stable share id → mount dir + (K8s) PV name
	Server string `json:"server,omitempty" yaml:"server,omitempty" koanf:"server"`    // e.g. 10.0.0.2 or Filestore IP
	Export string `json:"export,omitempty" yaml:"export,omitempty" koanf:"export"`    // server export path, e.g. /scion-workspaces
	PVName string `json:"pv_name,omitempty" yaml:"pv_name,omitempty" koanf:"pv_name"` // K8s static PV+subPath strategy
}

// V1CloudRunVolumeConfig holds Cloud Run managed volume settings.
// Cloud Run volumes are declared in the service spec and mounted by the
// platform — no host path or NFS server is needed.
type V1CloudRunVolumeConfig struct {
	// VolumeName is the Cloud Run volume resource name declared in the service YAML.
	VolumeName string `json:"volume_name,omitempty" yaml:"volume_name,omitempty" koanf:"volume_name"`
	// SubPathRoot is the sub-directory prefix within the volume. Default "projects".
	SubPathRoot string `json:"subpath_root,omitempty" yaml:"subpath_root,omitempty" koanf:"subpath_root"`
}

// V1GKESharedVolumeConfig holds GKE-provided shared volume settings
// (e.g. a Filestore CSI-backed PVC that GKE manages).
type V1GKESharedVolumeConfig struct {
	// VolumeName is the K8s volume name referencing the PVC.
	VolumeName string `json:"volume_name,omitempty" yaml:"volume_name,omitempty" koanf:"volume_name"`
	// PVClaimName is the PVC name bound to the GKE-managed shared storage.
	PVClaimName string `json:"pv_claim_name,omitempty" yaml:"pv_claim_name,omitempty" koanf:"pv_claim_name"`
	// SubPathRoot is the sub-directory prefix within the volume. Default "projects".
	SubPathRoot string `json:"subpath_root,omitempty" yaml:"subpath_root,omitempty" koanf:"subpath_root"`
}

// DefaultWorkspaceSubPathRoot is the subpath_root used by every storage
// backend (workspace_storage nfs, cloudrun_volume and gke_shared_volume, and
// shared_dir_storage nfs) when none is configured. It is the single source of
// that default: code that needs the effective value must call
// SubPathRootOrDefault or ResolveSubPathRoot rather than repeat the literal.
const DefaultWorkspaceSubPathRoot = "projects"

// SubPathRootOrDefault returns subPathRoot, or DefaultWorkspaceSubPathRoot
// when it is empty. It does not validate; see ResolveSubPathRoot.
func SubPathRootOrDefault(subPathRoot string) string {
	if subPathRoot == "" {
		return DefaultWorkspaceSubPathRoot
	}
	return subPathRoot
}

// ResolveSubPathRoot returns the effective subpath_root (the default when
// subPathRoot is empty) after checking it with ValidateSubPathRoot. Callers
// that build filesystem or export paths from a subpath_root must use this, so
// no path is ever built from an unvalidated value.
func ResolveSubPathRoot(subPathRoot string) (string, error) {
	root := SubPathRootOrDefault(subPathRoot)
	if err := ValidateSubPathRoot(root); err != nil {
		return "", fmt.Errorf("subpath_root %w", err)
	}
	return root, nil
}

// ApplyNFSDefaults fills default values for NFS sub-fields when Backend is "nfs".
// When Backend is empty or "local", the NFS block is left as-is (no materialization).
// This is idempotent and safe to call multiple times.
func (ws *V1WorkspaceStorageConfig) ApplyNFSDefaults() {
	if ws == nil || ws.Backend != WorkspaceStorageBackendNFS {
		return
	}
	if ws.NFS == nil {
		ws.NFS = &V1NFSConfig{}
	}
	if ws.NFS.MountOptions == "" {
		ws.NFS.MountOptions = "vers=3,hard,nconnect=4,_netdev"
	}
	if ws.NFS.UID == 0 {
		ws.NFS.UID = 1000
	}
	if ws.NFS.GID == 0 {
		ws.NFS.GID = 1000
	}
	if ws.NFS.SubPathRoot == "" {
		ws.NFS.SubPathRoot = DefaultWorkspaceSubPathRoot
	}
}

// Full settings keys for the NFS owner ids, used in error messages so a
// broker warning or a failed agent start names the exact setting.
const (
	NFSUIDKey = "server.workspace_storage.nfs.uid"
	NFSGIDKey = "server.workspace_storage.nfs.gid"
)

// ValidateNFS returns an error if Backend is "nfs" but the NFS block is
// misconfigured: no shares defined, or a uid or gid outside
// [0, fsutil.MaxOwnerID]. Call after ApplyNFSDefaults.
func (ws *V1WorkspaceStorageConfig) ValidateNFS() error {
	return ws.validateNFS("workspace_storage", NFSUIDKey, NFSGIDKey)
}

// validateNFS implements ValidateNFS with the block's key (key) and the
// full uid and gid keys named in error messages, so server.project_storage
// reports its own keys.
func (ws *V1WorkspaceStorageConfig) validateNFS(key, uidKey, gidKey string) error {
	if ws == nil || ws.Backend != WorkspaceStorageBackendNFS {
		return nil
	}
	if ws.NFS == nil || len(ws.NFS.Shares) == 0 {
		return fmt.Errorf("%s.backend is \"nfs\" but no NFS shares are defined; "+
			"add at least one entry under %s.nfs.shares", key, key)
	}
	// An unset (0) uid/gid has become the default 1000 in ApplyNFSDefaults.
	if err := fsutil.ValidateOwnerID(uidKey, ws.NFS.UID); err != nil {
		return err
	}
	if err := fsutil.ValidateOwnerID(gidKey, ws.NFS.GID); err != nil {
		return err
	}
	return nil
}

// Workspace storage backend names accepted in workspace_storage.backend.
// An empty backend means "local".
const (
	WorkspaceStorageBackendLocal           = "local"
	WorkspaceStorageBackendNFS             = "nfs"
	WorkspaceStorageBackendCloudRunVolume  = "cloudrun-volume"
	WorkspaceStorageBackendGKESharedVolume = "gke-shared-volume"
)

// ApplyWorkspaceStorageDefaults fills default values for the block selected
// by Backend: ApplyNFSDefaults for "nfs", and the subpath_root default for
// "cloudrun-volume" and "gke-shared-volume" when their block is present (a
// missing volume block is left nil for ValidateWorkspaceStorage to report).
// Other backends, including unknown ones, are left as-is. Idempotent.
func (ws *V1WorkspaceStorageConfig) ApplyWorkspaceStorageDefaults() {
	if ws == nil {
		return
	}
	switch ws.Backend {
	case WorkspaceStorageBackendNFS:
		ws.ApplyNFSDefaults()
	case WorkspaceStorageBackendCloudRunVolume:
		if ws.CloudRunVolume != nil {
			ws.CloudRunVolume.SubPathRoot = SubPathRootOrDefault(ws.CloudRunVolume.SubPathRoot)
		}
	case WorkspaceStorageBackendGKESharedVolume:
		if ws.GKESharedVolume != nil {
			ws.GKESharedVolume.SubPathRoot = SubPathRootOrDefault(ws.GKESharedVolume.SubPathRoot)
		}
	}
}

// ValidateWorkspaceStorage returns an error if the workspace storage config
// cannot be used: an unknown backend name, an "nfs" backend without shares
// (ValidateNFS), a volume backend without its block or without a
// volume_name, or a subpath_root that ValidateSubPathRoot rejects. A nil
// config, an empty backend and "local" are valid. Call after
// ApplyWorkspaceStorageDefaults.
//
// Backend names are matched exactly (case-sensitive), as in every consumer
// (ApplyNFSDefaults and ValidateNFS included): a backend like "NFS" was
// previously treated as local by the hub and the runtimes.
func (ws *V1WorkspaceStorageConfig) ValidateWorkspaceStorage() error {
	return ws.validateWorkspaceStorage("workspace_storage", NFSUIDKey, NFSGIDKey)
}

// validateWorkspaceStorage implements ValidateWorkspaceStorage, naming key
// (the block's settings key) and uidKey/gidKey in its errors.
func (ws *V1WorkspaceStorageConfig) validateWorkspaceStorage(key, uidKey, gidKey string) error {
	if ws == nil {
		return nil
	}

	switch ws.Backend {
	case "", WorkspaceStorageBackendLocal:
		return nil
	case WorkspaceStorageBackendNFS:
		if err := ws.validateNFS(key, uidKey, gidKey); err != nil {
			return err
		}
	case WorkspaceStorageBackendCloudRunVolume:
		if ws.CloudRunVolume == nil || ws.CloudRunVolume.VolumeName == "" {
			return fmt.Errorf("%s.backend is %q but %s.cloudrun_volume.volume_name is not set; "+
				"set it to the name of the volume declared in the Cloud Run service", key, ws.Backend, key)
		}
	case WorkspaceStorageBackendGKESharedVolume:
		if ws.GKESharedVolume == nil || ws.GKESharedVolume.VolumeName == "" {
			return fmt.Errorf("%s.backend is %q but %s.gke_shared_volume.volume_name is not set; "+
				"set it to the pod volume that mounts the shared PVC at /mnt/<volume_name>", key, ws.Backend, key)
		}
	default:
		return fmt.Errorf("%s.backend %q is not supported; use one of %q, %q, %q or %q",
			key, ws.Backend, WorkspaceStorageBackendLocal, WorkspaceStorageBackendNFS,
			WorkspaceStorageBackendCloudRunVolume, WorkspaceStorageBackendGKESharedVolume)
	}

	return ws.validateSelectedSubPathRoot(key)
}

// ValidateSelectedSubPathRoot checks, with ValidateSubPathRoot, the
// subpath_root of the block Backend selects (an empty value is the default
// and valid). It returns nil for a backend without a subpath_root, an
// unknown backend, or a missing block; ValidateWorkspaceStorage reports
// those. It is the part of ValidateWorkspaceStorage a Runtime Broker also
// runs at startup: the runtime workspace backends reject an invalid
// subpath_root on every agent start, so the broker warns about it early.
func (ws *V1WorkspaceStorageConfig) ValidateSelectedSubPathRoot() error {
	return ws.validateSelectedSubPathRoot("workspace_storage")
}

func (ws *V1WorkspaceStorageConfig) validateSelectedSubPathRoot(key string) error {
	if ws == nil {
		return nil
	}
	var subPathRoot, block string
	switch {
	case ws.Backend == WorkspaceStorageBackendNFS && ws.NFS != nil:
		subPathRoot, block = ws.NFS.SubPathRoot, "nfs"
	case ws.Backend == WorkspaceStorageBackendCloudRunVolume && ws.CloudRunVolume != nil:
		subPathRoot, block = ws.CloudRunVolume.SubPathRoot, "cloudrun_volume"
	case ws.Backend == WorkspaceStorageBackendGKESharedVolume && ws.GKESharedVolume != nil:
		subPathRoot, block = ws.GKESharedVolume.SubPathRoot, "gke_shared_volume"
	default:
		return nil
	}
	if err := ValidateSubPathRoot(SubPathRootOrDefault(subPathRoot)); err != nil {
		return fmt.Errorf("%s.%s.subpath_root %w", key, block, err)
	}
	return nil
}

// V1SharedDirStorageConfig selects the storage backend for a project's
// shared directories (design deploy-config-explore §3.2), decoupled from
// V1WorkspaceStorageConfig. Backend defaults to "local" (today's behavior:
// shared dirs live next to the project's local config, resolved by
// GetSharedDirsBasePath). When set to "nfs", the reused V1NFSConfig block
// configures the shared NFS export that both Docker/Podman/Apple and
// Kubernetes runtimes resolve into the same layout:
//
//	<nfs.mount_root>/<nfs.shares[0].id>/<nfs.subpath_root>/<projectID>/shared-dirs/<name>
//
// shared_dir_storage is Layer-0 (see opsettings/koanf.go layer0Prefixes):
// never written to the DB, requires a restart to take effect, and — per
// design §3.2.1 "global-only" and AC5 — read from each broker process's
// GLOBAL settings.yaml only. Callers must source this block via
// LoadGlobalSettings(), not from the project-merged VersionedSettings that
// LoadEffectiveSettings(dir) returns for a project directory, AND NOT via
// LoadEffectiveSettings("") — an empty path resolves a project from the
// current working directory (FindProjectRoot) and merges it on top of
// global, so it is not global-only either (round 2 review findings
// C1/T1/S-F2). A project's settings must not be able to redirect Docker
// bind-mount sources to an operator-unapproved host path.
//
// The workspace-storage-only fields on V1NFSConfig (UID, MountOptions,
// StorageClass, AutoMount) are not used by shared_dir_storage; see
// IgnoredNFSFields. GID is used: when non-zero it is the only leaf group id
// an agent may be given as a supplemental group (ptone/scion#3155, see
// pkg/agent.sharedDirLeafGroups).
type V1SharedDirStorageConfig struct {
	Backend string       `json:"backend,omitempty" yaml:"backend,omitempty" koanf:"backend"` // "" | "local" | "nfs"
	NFS     *V1NFSConfig `json:"nfs,omitempty" yaml:"nfs,omitempty" koanf:"nfs"`
}

// Validate returns an error unless Backend is exactly one of "", "local", or
// "nfs" — no trimming or case folding, so a typo such as "NFS " or "Nfs"
// fails closed rather than silently taking the local-layout branch (design
// G5) — and, when Backend is "nfs", unless the block is fully configured.
// Unlike V1WorkspaceStorageConfig.ValidateNFS, this requires MountRoot and
// the first share's ID to be non-empty: shared_dir_storage has no other
// source for the host mount point used by local-container bind mounts
// (design deploy-config-explore §3.2.1).
func (s *V1SharedDirStorageConfig) Validate() error {
	if s == nil {
		return nil
	}
	switch s.Backend {
	case "", "local":
		return nil
	case "nfs":
		// fall through to the nfs-specific checks below.
	default:
		return fmt.Errorf(
			"server.shared_dir_storage.backend must be \"\", \"local\", or \"nfs\" (got %q)", s.Backend)
	}
	if s.NFS == nil {
		return fmt.Errorf(
			"server.shared_dir_storage.backend is \"nfs\" but no nfs block is configured; add server.shared_dir_storage.nfs")
	}
	if len(s.NFS.Shares) == 0 {
		return fmt.Errorf(
			"server.shared_dir_storage.backend is \"nfs\" but no NFS shares are defined; " +
				"add at least one entry under server.shared_dir_storage.nfs.shares")
	}
	if s.NFS.MountRoot == "" {
		return fmt.Errorf("server.shared_dir_storage.backend is \"nfs\" but nfs.mount_root is empty")
	}
	if s.NFS.Shares[0].ID == "" {
		return fmt.Errorf("server.shared_dir_storage.backend is \"nfs\" but nfs.shares[0].id is empty")
	}
	if s.NFS.SubPathRoot != "" {
		if err := ValidateSubPathRoot(s.NFS.SubPathRoot); err != nil {
			return fmt.Errorf("server.shared_dir_storage.nfs.subpath_root %w", err)
		}
	}
	return nil
}

// ValidateSubPathRoot rejects a subpath_root that would produce a
// confusing error or an unsafe path-component chain once joined with the
// project ID and shared-dir name. An absolute
// value (e.g. "/projects") produces a leading empty path component when
// the resulting relative path is split on "/", which the component walk in
// pkg/agent/shared_dir_storage_unix.go then reports as a confusing
// low-level "mkdir path component \"\": no such file or directory" instead
// of a clear configuration error — it still fails closed either way, but
// this catches the operator mistake at config-validation time with an
// actionable message instead. "." and ".." components have no meaningful
// interpretation here either: subpath_root exists to name one literal,
// fixed subdirectory of the export, not to navigate the tree.
//
// It is the one subpath_root validator shared by every storage backend and
// by the runtimes that build paths from the value (see ResolveSubPathRoot).
// The value must already be clean (path.Clean of its slash form leaves it
// unchanged), so the configured string is exactly the path segment chain
// that gets joined; an unclean value is reported with its clean form.
func ValidateSubPathRoot(subPathRoot string) error {
	slashed := filepath.ToSlash(subPathRoot)
	if filepath.IsAbs(subPathRoot) || strings.HasPrefix(slashed, "/") {
		return fmt.Errorf("must be relative, not absolute (got %q)", subPathRoot)
	}
	// Compared in slash form with path.Clean, not filepath.Clean: on Windows
	// filepath.Clean("team/projects") is `team\projects`, which would reject
	// every valid multi-segment root. Checked before the component loop so
	// that an unclean value ("projects/", "./projects", "a//b") reports the
	// clean value to use instead. A value with a ".." component is rejected
	// for that first and gets no suggestion (cleaning "projects/../escape"
	// to "escape" is not what the operator meant); nor does one that cleans
	// to ".", which the component loop below reports.
	comps := strings.Split(slashed, "/")
	// ".." is reported first, whatever else is wrong with the value: it is
	// the component that would climb out of the export ("./a/../b" must name
	// "..", not ".").
	if slices.Contains(comps, "..") {
		return fmt.Errorf("must not contain a \"..\" path component (got %q)", subPathRoot)
	}
	if cleaned := path.Clean(slashed); cleaned != slashed && cleaned != "." {
		return fmt.Errorf("must be a clean path (got %q, use %q)", subPathRoot, cleaned)
	}
	for _, comp := range comps {
		switch comp {
		case "":
			return fmt.Errorf("must not contain an empty path component (got %q)", subPathRoot)
		case ".":
			return fmt.Errorf("must not contain a \".\" path component (got %q)", subPathRoot)
		}
	}
	return nil
}

// sharedDirStorageIgnoredNFSFields lists the V1NFSConfig fields that are
// meaningful for workspace_storage but never consulted by shared_dir_storage
// (design deploy-config-explore §3.2.1's "warned and ignored if set").
var sharedDirStorageIgnoredNFSFields = []struct {
	name string
	set  func(nfs *V1NFSConfig) bool
}{
	{"uid", func(nfs *V1NFSConfig) bool { return nfs.UID != 0 }},
	{"mount_options", func(nfs *V1NFSConfig) bool { return nfs.MountOptions != "" }},
	{"storage_class", func(nfs *V1NFSConfig) bool { return nfs.StorageClass != "" }},
	{"auto_mount", func(nfs *V1NFSConfig) bool { return nfs.AutoMount }},
}

// IgnoredNFSFields returns the names of the workspace-storage-only NFS
// fields (uid, mount_options, storage_class, auto_mount) that are set on s but
// never used by shared_dir_storage, for a one-time startup warning (Phase 2
// item 5, design §7 Phase 2: "startup validation warns about ignored
// fields"). Returns nil if s is nil, s.NFS is nil, or backend isn't "nfs" —
// there is nothing to warn about in any of those cases.
func (s *V1SharedDirStorageConfig) IgnoredNFSFields() []string {
	if s == nil || s.NFS == nil || s.Backend != "nfs" {
		return nil
	}
	var ignored []string
	for _, f := range sharedDirStorageIgnoredNFSFields {
		if f.set(s.NFS) {
			ignored = append(ignored, f.name)
		}
	}
	return ignored
}

// ResolvedLayoutSummary returns a one-line, human-readable summary of the
// resolved shared_dir_storage layout — backend, host base, subpath_root,
// pv_name — for the single startup log line design §7 Phase 2 calls for.
// Returns "" if s is nil, s.NFS is nil, or backend isn't "nfs" (nothing to
// log: the unset/local case is unchanged Phase 1 behavior, not a new
// resolved layout).
func (s *V1SharedDirStorageConfig) ResolvedLayoutSummary() string {
	if s == nil || s.NFS == nil || s.Backend != "nfs" {
		return ""
	}
	hostBase := ""
	pvName := ""
	if len(s.NFS.Shares) > 0 {
		hostBase = filepath.Join(s.NFS.MountRoot, s.NFS.Shares[0].ID)
		pvName = s.NFS.Shares[0].PVName
	}
	subPathRoot := SubPathRootOrDefault(s.NFS.SubPathRoot)
	return fmt.Sprintf("backend=nfs host_base=%s subpath_root=%s pv_name=%s", hostBase, subPathRoot, pvName)
}

// V1SecretsConfig holds secrets backend settings.
type V1SecretsConfig struct {
	Backend                 string   `json:"backend,omitempty" yaml:"backend,omitempty" koanf:"backend"`
	GCPProjectID            string   `json:"gcp_project_id,omitempty" yaml:"gcp_project_id,omitempty" koanf:"gcp_project_id"`
	GCPCredentials          string   `json:"gcp_credentials,omitempty" yaml:"gcp_credentials,omitempty" koanf:"gcp_credentials"`
	GCPReplicationLocations []string `json:"gcp_replication_locations,omitempty" yaml:"gcp_replication_locations,omitempty" koanf:"gcp_replication_locations"`
}

// V1ServerHubPublicIngressConfig represents server.hub.public_ingress in v1 settings.
type V1ServerHubPublicIngressConfig struct {
	URL                string   `json:"url,omitempty" yaml:"url,omitempty" koanf:"url"`
	DisabledCategories []string `json:"disabled_categories,omitempty" yaml:"disabled_categories,omitempty" koanf:"disabled_categories"`
}

// V1ServerHubChatConfig holds web chat server limits (server.hub.chat).
type V1ServerHubChatConfig struct {
	// Search bounds web chat search (server.hub.chat.search).
	Search *V1ServerHubChatSearchConfig `json:"search,omitempty" yaml:"search,omitempty" koanf:"search"`
}

// V1ServerHubChatSearchConfig bounds web chat search (ptone/scion#7586).
// These are operator limits, not user settings.
type V1ServerHubChatSearchConfig struct {
	// Timeout bounds one search (e.g. "3s"). Empty means the hub default, 3s.
	Timeout string `json:"timeout,omitempty" yaml:"timeout,omitempty" koanf:"timeout"`
	// MaxConcurrent caps the searches running hub-wide at once. Zero or unset
	// means the default, 2. On Postgres the hub clamps it to a quarter of the
	// main pool (at least 1).
	MaxConcurrent *int `json:"max_concurrent,omitempty" yaml:"max_concurrent,omitempty" koanf:"max_concurrent"`
}

// V1ServerHubUploadsConfig holds web upload limits and resumable chunked-upload
// settings (server.hub.uploads). Zero or unset means the compiled default.
type V1ServerHubUploadsConfig struct {
	// MaxAttachmentSize is the per-file limit of a chat attachment stored by
	// the hub's attachment store (default 10 MiB).
	MaxAttachmentSize int64 `json:"max_attachment_size,omitempty" yaml:"max_attachment_size,omitempty" koanf:"max_attachment_size"`
	// MaxWorkspaceFileSize is the per-file limit of a project workspace or
	// shared directory upload (default 50 MiB).
	MaxWorkspaceFileSize int64 `json:"max_workspace_file_size,omitempty" yaml:"max_workspace_file_size,omitempty" koanf:"max_workspace_file_size"`
	// ChunkBytes is the maximum size of a single resumable upload chunk (1–16 MiB, default 8 MiB).
	ChunkBytes *int64 `json:"chunk_bytes,omitempty" yaml:"chunk_bytes,omitempty" koanf:"chunk_bytes"`
	// SessionIdleTTL is the idle expiration duration for upload sessions (5m–24h, default 1h).
	SessionIdleTTL string `json:"session_idle_ttl,omitempty" yaml:"session_idle_ttl,omitempty" koanf:"session_idle_ttl"`
	// SessionMaxLifetime is the hard lifetime cap for upload sessions (>= session_idle_ttl, <= 7d, default 24h).
	SessionMaxLifetime string `json:"session_max_lifetime,omitempty" yaml:"session_max_lifetime,omitempty" koanf:"session_max_lifetime"`
	// MaxSessionsPerUser caps concurrent active upload sessions per user (1–64, default 4).
	MaxSessionsPerUser *int `json:"max_sessions_per_user,omitempty" yaml:"max_sessions_per_user,omitempty" koanf:"max_sessions_per_user"`
	// MaxPendingBytesPerUser caps total declared bytes across a user's active sessions (default 2 GiB).
	MaxPendingBytesPerUser *int64 `json:"max_pending_bytes_per_user,omitempty" yaml:"max_pending_bytes_per_user,omitempty" koanf:"max_pending_bytes_per_user"`
	// MaxPendingBytesHub caps total declared bytes across all sessions holding staging on the hub (default 16 GiB).
	MaxPendingBytesHub *int64 `json:"max_pending_bytes_hub,omitempty" yaml:"max_pending_bytes_hub,omitempty" koanf:"max_pending_bytes_hub"`
}

// V1ServerHubAPIRateLimitsConfig holds Hub-wide and default per-project HTTP
// API rate limits (server.hub.api_rate_limits, ptone/scion#302).
type V1ServerHubAPIRateLimitsConfig struct {
	HubRequestsPerMinute            *int `json:"hub_requests_per_minute,omitempty" yaml:"hub_requests_per_minute,omitempty" koanf:"hub_requests_per_minute"`
	HubBurst                        *int `json:"hub_burst,omitempty" yaml:"hub_burst,omitempty" koanf:"hub_burst"`
	DefaultProjectRequestsPerMinute *int `json:"default_project_requests_per_minute,omitempty" yaml:"default_project_requests_per_minute,omitempty" koanf:"default_project_requests_per_minute"`
	DefaultProjectBurst             *int `json:"default_project_burst,omitempty" yaml:"default_project_burst,omitempty" koanf:"default_project_burst"`
	MaxProjectRequestsPerMinute     *int `json:"max_project_requests_per_minute,omitempty" yaml:"max_project_requests_per_minute,omitempty" koanf:"max_project_requests_per_minute"`
}

// V1CORSConfig holds CORS settings for server endpoints.
type V1CORSConfig struct {
	Enabled        bool     `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	AllowedOrigins []string `json:"allowed_origins,omitempty" yaml:"allowed_origins,omitempty" koanf:"allowed_origins"`
	AllowedMethods []string `json:"allowed_methods,omitempty" yaml:"allowed_methods,omitempty" koanf:"allowed_methods"`
	AllowedHeaders []string `json:"allowed_headers,omitempty" yaml:"allowed_headers,omitempty" koanf:"allowed_headers"`
	MaxAge         int      `json:"max_age,omitempty" yaml:"max_age,omitempty" koanf:"max_age"`
}

// V1HubClientConfig defines hub client connection settings for versioned config.
// Legacy fields (Token, APIKey, BrokerID, BrokerToken, LastSyncedAt) are removed.
type V1HubClientConfig struct {
	Enabled   *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	Linked    *bool  `json:"linked,omitempty" yaml:"linked,omitempty" koanf:"linked"`
	Endpoint  string `json:"endpoint,omitempty" yaml:"endpoint,omitempty" koanf:"endpoint"`
	ProjectID string `json:"project_id,omitempty" yaml:"project_id,omitempty" koanf:"project_id"`
	LocalOnly *bool  `json:"local_only,omitempty" yaml:"local_only,omitempty" koanf:"local_only"`
	// Transport is the transport-layer auth for reaching a Hub behind a
	// platform guard (IAP, Cloud Run invoker IAM).
	Transport *V1HubTransportConfig `json:"transport,omitempty" yaml:"transport,omitempty" koanf:"transport"`
}

// V1HubTransportConfig is hub.transport in versioned settings (the legacy
// HubTransportConfig).
type V1HubTransportConfig struct {
	Mode     string `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`
	Audience string `json:"audience,omitempty" yaml:"audience,omitempty" koanf:"audience"`
}

// V1HubConnectionConfig is one entry of hub_connections in versioned
// settings (the legacy HubConnectionConfig).
type V1HubConnectionConfig struct {
	Endpoint string `json:"endpoint,omitempty" yaml:"endpoint,omitempty" koanf:"endpoint"`
}

// V1CLIConfig defines CLI behavior settings for versioned config.
type V1CLIConfig struct {
	AutoHelp            *bool              `json:"autohelp,omitempty" yaml:"autohelp,omitempty" koanf:"autohelp"`
	InteractiveDisabled *bool              `json:"interactive_disabled,omitempty" yaml:"interactive_disabled,omitempty" koanf:"interactive_disabled"`
	Mode                string             `json:"mode,omitempty" yaml:"mode,omitempty" koanf:"mode"`
	Update              *V1CLIUpdateConfig `json:"update,omitempty" yaml:"update,omitempty" koanf:"update"`
}

// V1CLIUpdateConfig defines CLI auto-update settings under global
// ~/.scion/settings.yaml. Global-only: project-level .scion/settings.yaml
// entries under cli.update are ignored and warned.
type V1CLIUpdateConfig struct {
	Source             string                      `json:"source,omitempty" yaml:"source,omitempty" koanf:"source"`
	Channel            string                      `json:"channel,omitempty" yaml:"channel,omitempty" koanf:"channel"`
	Pin                string                      `json:"pin,omitempty" yaml:"pin,omitempty" koanf:"pin"`
	AutoCheck          *bool                       `json:"auto_check,omitempty" yaml:"auto_check,omitempty" koanf:"auto_check"`
	AutoApply          *bool                       `json:"auto_apply,omitempty" yaml:"auto_apply,omitempty" koanf:"auto_apply"`
	CheckIntervalHours *int                        `json:"check_interval_hours,omitempty" yaml:"check_interval_hours,omitempty" koanf:"check_interval_hours"`
	GitHubRepo         string                      `json:"github_repo,omitempty" yaml:"github_repo,omitempty" koanf:"github_repo"`
	Hub                string                      `json:"hub,omitempty" yaml:"hub,omitempty" koanf:"hub"`
	CustomURL          *V1CLIUpdateCustomURLConfig `json:"custom_url,omitempty" yaml:"custom_url,omitempty" koanf:"custom_url"`
}

// V1CLIUpdateCustomURLConfig defines custom update source settings under
// cli.update.custom_url (used only when cli.update.source == "custom_url").
type V1CLIUpdateCustomURLConfig struct {
	BaseURL      string `json:"base_url,omitempty" yaml:"base_url,omitempty" koanf:"base_url"`
	AuthMode     string `json:"auth_mode,omitempty" yaml:"auth_mode,omitempty" koanf:"auth_mode"`
	AuthTokenEnv string `json:"auth_token_env,omitempty" yaml:"auth_token_env,omitempty" koanf:"auth_token_env"`
}

// V1TelemetryConfig holds telemetry/observability settings.
// Configurable at global or project scope in settings.yaml, and overridable per-template/agent
// in scion-agent.yaml. See design doc section 10.2 for the full reference.
type V1TelemetryConfig struct {
	Enabled   *bool                       `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	Cloud     *V1TelemetryCloudConfig     `json:"cloud,omitempty" yaml:"cloud,omitempty" koanf:"cloud"`
	Hub       *V1TelemetryHubConfig       `json:"hub,omitempty" yaml:"hub,omitempty" koanf:"hub"`
	Local     *V1TelemetryLocalConfig     `json:"local,omitempty" yaml:"local,omitempty" koanf:"local"`
	Filter    *V1TelemetryFilterConfig    `json:"filter,omitempty" yaml:"filter,omitempty" koanf:"filter"`
	Retention *V1TelemetryRetentionConfig `json:"retention,omitempty" yaml:"retention,omitempty" koanf:"retention"`
	Resource  map[string]string           `json:"resource,omitempty" yaml:"resource,omitempty" koanf:"resource"`
}

// V1TelemetryRetentionConfig holds Hub DB usage-ledger retention settings
// (Tokenomics design §4.2). Pointer *int fields distinguish unset (use default)
// from explicit 0 (opt-in unlimited retention). Hub-only.
type V1TelemetryRetentionConfig struct {
	UsageEventsDays   *int   `json:"usage_events_days,omitempty" yaml:"usage_events_days,omitempty" koanf:"usage_events_days"`
	HourlyRollupsDays *int   `json:"hourly_rollups_days,omitempty" yaml:"hourly_rollups_days,omitempty" koanf:"hourly_rollups_days"`
	DailyRollupsDays  *int   `json:"daily_rollups_days,omitempty" yaml:"daily_rollups_days,omitempty" koanf:"daily_rollups_days"`
	ScopeCountersDays *int   `json:"scope_counters_days,omitempty" yaml:"scope_counters_days,omitempty" koanf:"scope_counters_days"`
	GroupRollupsDays  *int   `json:"group_rollups_days,omitempty" yaml:"group_rollups_days,omitempty" koanf:"group_rollups_days"`
	BudgetStateDays   *int   `json:"budget_state_days,omitempty" yaml:"budget_state_days,omitempty" koanf:"budget_state_days"`
	MeterHealthDays   *int   `json:"meter_health_days,omitempty" yaml:"meter_health_days,omitempty" koanf:"meter_health_days"`
	SweepInterval     string `json:"sweep_interval,omitempty" yaml:"sweep_interval,omitempty" koanf:"sweep_interval"`
	BatchSize         *int   `json:"batch_size,omitempty" yaml:"batch_size,omitempty" koanf:"batch_size"`
}

// V1TelemetryCloudConfig holds cloud OTLP forwarding settings.
type V1TelemetryCloudConfig struct {
	Enabled      *bool                   `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	Endpoint     string                  `json:"endpoint,omitempty" yaml:"endpoint,omitempty" koanf:"endpoint"`
	Protocol     string                  `json:"protocol,omitempty" yaml:"protocol,omitempty" koanf:"protocol"`
	Headers      map[string]string       `json:"headers,omitempty" yaml:"headers,omitempty" koanf:"headers"`
	TLS          *V1TelemetryTLSConfig   `json:"tls,omitempty" yaml:"tls,omitempty" koanf:"tls"`
	Batch        *V1TelemetryBatchConfig `json:"batch,omitempty" yaml:"batch,omitempty" koanf:"batch"`
	Provider     string                  `json:"provider,omitempty" yaml:"provider,omitempty" koanf:"provider"`
	GCPProjectID *string                 `json:"gcp_project_id,omitempty" yaml:"gcp_project_id,omitempty" koanf:"gcp_project_id"`
	CloudLogging *bool                   `json:"cloud_logging,omitempty" yaml:"cloud_logging,omitempty" koanf:"cloud_logging"`
	// Logs is a log-only OTLP destination for the agents' logs, such as
	// Grafana Loki, which takes the logs in place of the destination above;
	// traces and metrics keep that one.
	Logs *V1TelemetryLogsConfig `json:"logs,omitempty" yaml:"logs,omitempty" koanf:"logs"`
}

// V1TelemetryLogsConfig is a log-only OTLP destination for the agents'
// logs. None of the cloud destination's headers or TLS settings apply to
// it.
type V1TelemetryLogsConfig struct {
	Endpoint string            `json:"endpoint,omitempty" yaml:"endpoint,omitempty" koanf:"endpoint"`
	Protocol string            `json:"protocol,omitempty" yaml:"protocol,omitempty" koanf:"protocol"`
	Headers  map[string]string `json:"headers,omitempty" yaml:"headers,omitempty" koanf:"headers"`
	Insecure *bool             `json:"insecure,omitempty" yaml:"insecure,omitempty" koanf:"insecure"`
}

// V1TelemetryTLSConfig holds TLS settings for cloud OTLP export.
type V1TelemetryTLSConfig struct {
	Enabled            *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	InsecureSkipVerify *bool  `json:"insecure_skip_verify,omitempty" yaml:"insecure_skip_verify,omitempty" koanf:"insecure_skip_verify"`
	CAFile             string `json:"ca_file,omitempty" yaml:"ca_file,omitempty" koanf:"ca_file"`
	// CertFile and KeyFile are paths, inside the agent container, to a
	// PEM-encoded client certificate and key for OTLP mTLS. Set both or neither.
	CertFile string `json:"cert_file,omitempty" yaml:"cert_file,omitempty" koanf:"cert_file"`
	KeyFile  string `json:"key_file,omitempty" yaml:"key_file,omitempty" koanf:"key_file"`
}

// V1TelemetryBatchConfig holds batch export settings.
type V1TelemetryBatchConfig struct {
	MaxSize int    `json:"max_size,omitempty" yaml:"max_size,omitempty" koanf:"max_size"`
	Timeout string `json:"timeout,omitempty" yaml:"timeout,omitempty" koanf:"timeout"`
}

// V1TelemetryHubConfig holds Hub telemetry reporting settings.
type V1TelemetryHubConfig struct {
	Enabled        *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	ReportInterval string `json:"report_interval,omitempty" yaml:"report_interval,omitempty" koanf:"report_interval"`
}

// V1TelemetryLocalConfig holds local debug telemetry output settings. The
// keys are accepted so existing settings files still load, but no component
// reads them (ptone/scion#4103).
type V1TelemetryLocalConfig struct {
	Enabled *bool  `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	File    string `json:"file,omitempty" yaml:"file,omitempty" koanf:"file"`
	Console *bool  `json:"console,omitempty" yaml:"console,omitempty" koanf:"console"`
}

// V1TelemetryFilterConfig holds event filtering and sampling settings.
// RespectDebugMode is accepted but not read (ptone/scion#4103).
type V1TelemetryFilterConfig struct {
	Enabled          *bool                        `json:"enabled,omitempty" yaml:"enabled,omitempty" koanf:"enabled"`
	RespectDebugMode *bool                        `json:"respect_debug_mode,omitempty" yaml:"respect_debug_mode,omitempty" koanf:"respect_debug_mode"`
	Events           *V1TelemetryEventsConfig     `json:"events,omitempty" yaml:"events,omitempty" koanf:"events"`
	Attributes       *V1TelemetryAttributesConfig `json:"attributes,omitempty" yaml:"attributes,omitempty" koanf:"attributes"`
	Sampling         *V1TelemetrySamplingConfig   `json:"sampling,omitempty" yaml:"sampling,omitempty" koanf:"sampling"`
}

// V1TelemetryEventsConfig holds event include/exclude lists.
type V1TelemetryEventsConfig struct {
	Include []string `json:"include,omitempty" yaml:"include,omitempty" koanf:"include"`
	Exclude []string `json:"exclude,omitempty" yaml:"exclude,omitempty" koanf:"exclude"`
}

// V1TelemetryAttributesConfig holds attribute redaction and hashing lists.
type V1TelemetryAttributesConfig struct {
	Redact []string `json:"redact,omitempty" yaml:"redact,omitempty" koanf:"redact"`
	Hash   []string `json:"hash,omitempty" yaml:"hash,omitempty" koanf:"hash"`
}

// V1TelemetrySamplingConfig holds sampling rate settings.
type V1TelemetrySamplingConfig struct {
	Default *float64           `json:"default,omitempty" yaml:"default,omitempty" koanf:"default"`
	Rates   map[string]float64 `json:"rates,omitempty" yaml:"rates,omitempty" koanf:"rates"`
}

// CloudRunConfig holds Cloud Run runtime settings.
type CloudRunConfig struct {
	ProjectID      string `json:"project_id,omitempty" yaml:"project_id,omitempty" koanf:"project_id"`
	Location       string `json:"location,omitempty" yaml:"location,omitempty" koanf:"location"`
	ServiceAccount string `json:"service_account,omitempty" yaml:"service_account,omitempty" koanf:"service_account"`
	Network        string `json:"network,omitempty" yaml:"network,omitempty" koanf:"network"`
	Subnetwork     string `json:"subnetwork,omitempty" yaml:"subnetwork,omitempty" koanf:"subnetwork"`
	NFSServer      string `json:"nfs_server,omitempty" yaml:"nfs_server,omitempty" koanf:"nfs_server"`
	NFSExport      string `json:"nfs_export,omitempty" yaml:"nfs_export,omitempty" koanf:"nfs_export"`

	// AssignableServiceAccounts lists the service accounts this Runtime
	// Broker may run a Cloud Run instance as for GCP identity mode "assign"
	// while the hub.cloudrun_native_identity experiment is on. It is read
	// from the broker's global settings only: the same key in a project's
	// own settings.yaml is ignored (see
	// ProjectSettingsHasCloudRunAssignableServiceAccounts). Empty or unset
	// means no account is attachable, so "assign" is refused.
	AssignableServiceAccounts []string `json:"assignable_service_accounts,omitempty" yaml:"assignable_service_accounts,omitempty" koanf:"assignable_service_accounts"`

	// BlockServiceAccount is the service account, holding no roles, that
	// this Runtime Broker runs a Cloud Run instance as for GCP identity mode
	// "block" (and for an unset mode, which is block on Cloud Run) while the
	// hub.cloudrun_native_identity experiment is on. It is read from the
	// broker's global settings only: the same key in a project's own
	// settings.yaml is ignored (see
	// ProjectSettingsHasCloudRunBlockServiceAccount). Empty or unset means
	// such a dispatch is refused; the runtime's own service_account is never
	// used in its place.
	BlockServiceAccount string `json:"block_service_account,omitempty" yaml:"block_service_account,omitempty" koanf:"block_service_account"`
}

// V1CloudRunInstancesConfig holds Cloud Run Instances runtime settings.
// This is the per-agent-instance variant of Cloud Run, where each agent
// gets its own Cloud Run service instance.
type V1CloudRunInstancesConfig struct {
	// ProjectID is the GCP project ID for Cloud Run Instances API calls.
	ProjectID string `json:"project_id,omitempty" yaml:"project_id,omitempty" koanf:"project_id"`
	// Region is the GCP region for Cloud Run instances (e.g. "us-central1").
	Region string `json:"region,omitempty" yaml:"region,omitempty" koanf:"region"`
}

// V1CloudRunSandboxConfig holds Cloud Run Sandbox runtime settings.
// The sandbox runtime runs agents as sandboxes inside a Cloud Run Instance.
type V1CloudRunSandboxConfig struct {
	// SandboxBin is the path to the sandbox CLI binary.
	// Defaults to /usr/local/gcp/bin/sandbox.
	SandboxBin string `json:"sandbox_bin,omitempty" yaml:"sandbox_bin,omitempty" koanf:"sandbox_bin"`
}

// Substrate bootstrap authentication modes for V1SubstrateConfig.BootstrapAuth.
const (
	// SubstrateBootstrapAuthActorJWT authenticates POST /scion/v1/bootstrap
	// with a short-lived actor JWT minted via ateapi's Control.MintActorJwt
	// RPC and verified in-actor against Substrate's OIDC JWKS and
	// atelet-projected actor metadata (substrate-runtime.md §5.2). This is the
	// default when BootstrapAuth is empty.
	SubstrateBootstrapAuthActorJWT = "actor_jwt"

	// SubstrateBootstrapAuthFirstWins selects the legacy first-bootstrap-wins
	// fallback (accepting any non-empty bearer token on the first bootstrap
	// call), for clusters where the broker does not hold ateapi's
	// egress_gateway role for MintActorJwt. Requires enforcing NetworkPolicies
	// restricting router ingress to the broker namespace.
	SubstrateBootstrapAuthFirstWins = "first_bootstrap_wins"
)

// V1SubstrateConfig holds Substrate runtime settings (substrate-runtime.md
// §2). Substrate is a Kubernetes-hosted actor
// runtime; scion agents run as Substrate "actors". Selection is explicit
// only — there is no auto-detect branch in factory.go.
type V1SubstrateConfig struct {
	// APIEndpoint is the ateapi Control gRPC endpoint, e.g.
	// "api.ate-system.svc:443".
	APIEndpoint string `json:"api_endpoint,omitempty" yaml:"api_endpoint,omitempty" koanf:"api_endpoint"`
	// RouterEndpoint is the atenet-router HTTPS endpoint the broker uses to
	// reach an actor's port 80 (the control server), e.g.
	// "https://atenet-router.ate-system.svc" (Service port 443). Used as a
	// base URL (scheme required), not a bare host:port. Substrate v1's
	// router serves only mTLS: see RouterCAFile, RouterClientCertFile and
	// RouterServerName. Other actor ports go through RouterConnectEndpoint.
	RouterEndpoint string `json:"router_endpoint,omitempty" yaml:"router_endpoint,omitempty" koanf:"router_endpoint"`
	// TokenAudience is the audience requested for the in-cluster
	// ServiceAccount TokenRequest used to authenticate to the ateapi
	// Control API. Defaults to "api.ate-system.svc" when empty.
	TokenAudience string `json:"token_audience,omitempty" yaml:"token_audience,omitempty" koanf:"token_audience"`
	// CAFile is a path to a PEM CA bundle used to verify the ateapi Control
	// gRPC server certificate (re-read when its content changes), and
	// atenet-router when RouterCAFile is unset. When both this and
	// ClusterTrustBundle are empty, the dialer pools live
	// servicedns.podcert.ate.dev/identity ClusterTrustBundles.
	CAFile string `json:"ca_file,omitempty" yaml:"ca_file,omitempty" koanf:"ca_file"`
	// ClusterTrustBundle names a Kubernetes ClusterTrustBundle object
	// (certificates.k8s.io/v1, falling back to v1beta1, refreshed
	// periodically) holding the CA used to verify ateapi (and atenet-router
	// when RouterCAFile is unset). When both this and CAFile are set, the
	// dialer prefers ClusterTrustBundle.
	ClusterTrustBundle string `json:"cluster_trust_bundle,omitempty" yaml:"cluster_trust_bundle,omitempty" koanf:"cluster_trust_bundle"`
	// SandboxClass is deprecated and rejected by validation: Substrate v1
	// takes the sandbox class from the WorkerPool's spec.sandboxClasses,
	// selected through WorkerSelector. Kept so an old settings file fails
	// with a message naming the replacement instead of a schema error.
	SandboxClass string `json:"sandbox_class,omitempty" yaml:"sandbox_class,omitempty" koanf:"sandbox_class"`
	// SandboxConfigName is deprecated and rejected by validation: Substrate
	// v1 takes the SandboxConfig from the WorkerPool's
	// spec.sandboxClasses[].configRef, selected through WorkerSelector.
	SandboxConfigName string `json:"sandbox_config_name,omitempty" yaml:"sandbox_config_name,omitempty" koanf:"sandbox_config_name"`
	// WorkerSelector is copied into the ActorTemplate's workerSelector, to
	// pin actors to a labeled WorkerPool.
	WorkerSelector map[string]string `json:"worker_selector,omitempty" yaml:"worker_selector,omitempty" koanf:"worker_selector"`
	// SnapshotStorage is the bucket/prefix sent as the ActorTemplate's
	// snapshot_config.storage_location, e.g. "gs://bucket/prefix/".
	// Substrate v1 accepts it only with its PerTemplateSnapshotLocation
	// preview gate on; leave it empty to use the ate-api server's
	// --snapshot-location.
	SnapshotStorage string `json:"snapshot_storage,omitempty" yaml:"snapshot_storage,omitempty" koanf:"snapshot_storage"`
	// EgressAllow lists additional hostnames allowed through the per-actor
	// EgressPolicy, beyond the hub/git/model/telemetry hosts the runtime
	// always adds. Despite the field's own shape (a bare string list), no
	// IP addresses or CIDRs are accepted here — see below.
	//
	// Only public FQDNs are accepted here — no IP addresses or CIDRs at
	// all (Substrate's own HostnameRule, which is where every entry ends
	// up, rejects IP addresses outright), and only a hostname whose
	// top-level domain is a real, ICANN-delegated one, with at least one
	// label beneath its actual matched suffix (which may be a private
	// multi-tenant-platform suffix like "googleapis.com"/"github.io", not
	// only an ICANN one). See pkg/runtime/substrate.ValidateEgressAllow's
	// doc comment for the exact rule set, which changes more often than
	// this comment would otherwise be kept in sync with.
	//
	// Residual risk this does not close: a validly-public hostname can
	// still be made to resolve to a private or in-cluster address (DNS
	// rebinding, or services like nip.io/sslip.io that do this by design).
	// Only a check by the egress proxy itself, after DNS resolution,
	// against the address actually connected to, can close that gap.
	//
	// Validated by pkg/runtime/substrate.Validate, which NewSubstrateRuntime
	// calls when the runtime is constructed, and Run calls again once at
	// its start — not at settings-load time or by `scion config validate`
	// (there is no generic settings-validation hook for this yet), and not
	// a second time inside Run's egress-policy step (r.cfg is immutable for
	// a single Run call, so one check per call is enough). Substrate's
	// egress default-deny plus the actor's EgressPolicy is what keeps an
	// actor off the atenet-router and other in-cluster services
	// (substrate-runtime.md §5.2); an entry that reaches either of those
	// would defeat it.
	EgressAllow []string `json:"egress_allow,omitempty" yaml:"egress_allow,omitempty" koanf:"egress_allow"`
	// EgressTrustBundle names a single Substrate trust bundle to project into
	// every actor as a system-info volume, so the actor can validate TLS
	// connections through the egress gateway (docs/guides/egress-trust-bundle.md
	// in agent-substrate/substrate). Mutually exclusive with EgressTrustBundles.
	//
	// Empty (the default) is off, and off is byte-identical to today: no
	// system-info volume, no mount, no env. Validated by
	// pkg/runtime/substrate.Validate against Substrate's built-in trust bundle
	// allowlist: "egress-mitm.ate.dev" (sdsmint MITM gateway CA) and
	// "system-roots.ate.dev" (public WebPKI roots). When set to
	// "egress-mitm.ate.dev" and the runtime mixes https and tls_passthrough
	// egress rules (via egress_default_protocol or egress_rules),
	// "system-roots.ate.dev" is automatically projected alongside it so
	// passthrough connections validate cleanly.
	EgressTrustBundle string `json:"egress_trust_bundle,omitempty" yaml:"egress_trust_bundle,omitempty" koanf:"egress_trust_bundle"`
	// EgressTrustBundles names one or more Substrate trust bundles to project
	// into every actor's system-info TrustBundleDataSource.Names (for example
	// ["egress-mitm.ate.dev", "system-roots.ate.dev"] when mixing https MITM
	// rules with tls_passthrough rules). Mutually exclusive with
	// EgressTrustBundle. Each entry must be in Substrate's built-in allowlist
	// ("egress-mitm.ate.dev", "system-roots.ate.dev") with no duplicates.
	EgressTrustBundles []string `json:"egress_trust_bundles,omitempty" yaml:"egress_trust_bundles,omitempty" koanf:"egress_trust_bundles"`
	// EgressDefaultProtocol selects the default TLS protocol for public hosts
	// (and https:// hub endpoints) not matched by an explicit egress_rules
	// entry: "https" (MITM-intercepted at atenet-egress; requires
	// "egress-mitm.ate.dev" in egress_trust_bundle or egress_trust_bundles) or
	// "tls_passthrough" (SNI-filtered without decryption). When empty, defaults
	// to "https" if "egress-mitm.ate.dev" is projected and "tls_passthrough"
	// otherwise.
	EgressDefaultProtocol string `json:"egress_default_protocol,omitempty" yaml:"egress_default_protocol,omitempty" koanf:"egress_default_protocol"`
	// EgressRules configures per-host protocol selection ("https" vs
	// "tls_passthrough"), optional explicit ports, and optional gateway-side
	// credential injection (replace_headers with ate-secret:// URIs or actor
	// JWTs) on Substrate actors. Every hostname is validated with the same
	// public-FQDN grammar as egress_allow, and rules override the default
	// protocol for matching (hostname, port) pairs without producing admission
	// ties.
	EgressRules []V1SubstrateEgressRule `json:"egress_rules,omitempty" yaml:"egress_rules,omitempty" koanf:"egress_rules"`
	// TemplateReadyTimeout bounds how long Run waits for a newly created
	// ActorTemplate to become ready (a Go duration string, e.g. "10m").
	// Defaults to 10 minutes when empty.
	TemplateReadyTimeout string `json:"template_ready_timeout,omitempty" yaml:"template_ready_timeout,omitempty" koanf:"template_ready_timeout"`
	// TemplateGCInterval sets how often the Runtime Broker sweeps unused
	// Scion-managed ActorTemplates (a Go duration string, e.g. "1h"). Empty
	// defaults to 1 hour; positive values must be at least 1m; "0s" disables
	// periodic template garbage collection.
	TemplateGCInterval string `json:"template_gc_interval,omitempty" yaml:"template_gc_interval,omitempty" koanf:"template_gc_interval"`
	// TemplateGCTTL sets how long an unreferenced Scion-managed ActorTemplate
	// must remain idle (since creation, update, or last observed use) before
	// periodic GC deletes it (a Go duration string, e.g. "24h"). Empty
	// defaults to 24 hours; "0s" disables TTL-based eviction (only
	// TemplateGCMaxCount, if positive, applies).
	TemplateGCTTL string `json:"template_gc_ttl,omitempty" yaml:"template_gc_ttl,omitempty" koanf:"template_gc_ttl"`
	// TemplateGCMaxCount caps how many Scion-managed ActorTemplates are
	// retained per atespace under LRU eviction. When an atespace holds more
	// than this many templates, periodic GC evicts the least-recently-used
	// unreferenced templates until the count is within the cap (referenced
	// templates are never evicted). 0 disables count-based LRU eviction.
	TemplateGCMaxCount int `json:"template_gc_max_count,omitempty" yaml:"template_gc_max_count,omitempty" koanf:"template_gc_max_count"`
	// RouterCAFile is a PEM CA bundle verifying the atenet-router serving
	// certificate. Empty uses the ateapi trust source (cluster_trust_bundle,
	// ca_file, or the servicedns ClusterTrustBundles).
	RouterCAFile string `json:"router_ca_file,omitempty" yaml:"router_ca_file,omitempty" koanf:"router_ca_file"`
	// RouterClientCertFile is the PEM credential bundle (certificate chain
	// and private key) presented to atenet-router for mTLS. Re-read on every
	// handshake. Defaults to
	// "/run/podidentity.podcert.ate.dev/credential-bundle.pem".
	RouterClientCertFile string `json:"router_client_cert_file,omitempty" yaml:"router_client_cert_file,omitempty" koanf:"router_client_cert_file"`
	// RouterServerName is the TLS server name verified on atenet-router.
	// Defaults to router_endpoint's host.
	RouterServerName string `json:"router_server_name,omitempty" yaml:"router_server_name,omitempty" koanf:"router_server_name"`
	// RouterConnectEndpoint is the atenet-router CONNECT-over-TLS
	// "host:port" used for actor ports other than 80. Defaults to
	// router_endpoint's host on port 8444.
	RouterConnectEndpoint string `json:"router_connect_endpoint,omitempty" yaml:"router_connect_endpoint,omitempty" koanf:"router_connect_endpoint"`
	// APIClientCertFile is an optional PEM credential bundle presented to
	// ateapi for mTLS. When ateapi accepts the client certificate, it
	// authenticates the broker by its SPIFFE pod identity instead of the
	// bearer token; TokenRequest RBAC remains required because substrate.Dial
	// still attaches per-RPC ServiceAccount token credentials alongside mTLS.
	// Required for bootstrap_auth="actor_jwt" (the default), because ateapi
	// grants MintActorJwt only to mTLS SPIFFE IDs configured in
	// ate-api-server's --egress-gateway-spiffe-id list.
	APIClientCertFile string `json:"api_client_cert_file,omitempty" yaml:"api_client_cert_file,omitempty" koanf:"api_client_cert_file"`
	// BootstrapAuth selects how POST /scion/v1/bootstrap is authenticated
	// (substrate-runtime.md §5.2): "actor_jwt" (default when empty) mints an
	// actor-scoped JWT via ateapi's MintActorJwt RPC and verifies its
	// signature, issuer, audience, and atelet-projected actor identity inside
	// the actor; "first_bootstrap_wins" explicitly selects the legacy fallback
	// for clusters where the broker cannot call MintActorJwt.
	BootstrapAuth string `json:"bootstrap_auth,omitempty" yaml:"bootstrap_auth,omitempty" koanf:"bootstrap_auth"`
	// ActorJWTIssuer overrides the OIDC issuer URL used to discover the
	// public JWKS verifying MintActorJwt tokens (for example
	// "https://idp.ate-system.svc" or a federated HTTPS issuer URL). When
	// empty under bootstrap_auth="actor_jwt", it is inferred as
	// "https://idp.<namespace>.svc" from api_endpoint ("api.<namespace>.svc").
	ActorJWTIssuer string `json:"actor_jwt_issuer,omitempty" yaml:"actor_jwt_issuer,omitempty" koanf:"actor_jwt_issuer"`
	// ImageDigestResolution controls how Substrate handles container image
	// references that are not already pinned by sha256 digest (@sha256:...).
	// Valid values are "" (defaults to "resolve"), "resolve" (resolve
	// registry-qualified tags to immutable sha256 digests via OCI Distribution
	// v2 before creating the ActorTemplate), and "strict" (refuse any image
	// that is not already digest-pinned without querying a registry).
	ImageDigestResolution string `json:"image_digest_resolution,omitempty" yaml:"image_digest_resolution,omitempty" koanf:"image_digest_resolution"`
	// ImageDigestAllowedRegistries optionally restricts automatic tag-to-digest
	// resolution to the listed public registry hostnames (exact host[:port],
	// e.g. "gcr.io", "ghcr.io", "us-central1-docker.pkg.dev", or single-label
	// wildcard such as "*.pkg.dev" or "*.gcr.io"). Empty permits any public
	// registry hostname passing SSRF validation (subject to
	// agent_policy.allowed_image_prefixes). Already digest-pinned images are
	// unaffected by this field.
	ImageDigestAllowedRegistries []string `json:"image_digest_allowed_registries,omitempty" yaml:"image_digest_allowed_registries,omitempty" koanf:"image_digest_allowed_registries"`
	// ImageDigestCacheTTL bounds how long resolved tag-to-digest mappings are
	// cached in memory (a Go duration string, e.g. "5m"). Empty defaults to
	// 5m; "0" or "0s" disables caching.
	ImageDigestCacheTTL string `json:"image_digest_cache_ttl,omitempty" yaml:"image_digest_cache_ttl,omitempty" koanf:"image_digest_cache_ttl"`
	// WebSocketEgress opts in to outbound WebSocket egress for Substrate
	// actors — enabling sciontool's Conduit agent session (TCP forwarding,
	// PTY, SSH, and control RPCs), legacy port-forward tunnel fallback, and
	// auto-expose port scanning.
	//
	// Defaults to false so actors running on Substrate v1.0.x (where
	// atenet-egress rejects WebSocket upgrades with HTTP 403) do not spin
	// retrying an outbound tunnel that can never connect. Set true only when
	// the target cluster runs Agent Substrate v1.1.0-rc.2 or newer (which
	// carries WebSocket over HTTP/1.1 through atenet-egress).
	//
	// Operator-only: enforced alongside the rest of V1SubstrateConfig by
	// ValidateOperatorOnlySubstrateProfile so project/repo settings cannot
	// override it.
	WebSocketEgress bool `json:"websocket_egress,omitempty" yaml:"websocket_egress,omitempty" koanf:"websocket_egress"`
	// StateNamespace is the Kubernetes namespace where the broker persists
	// per-actor state Secrets (agent metadata records, /exec control tokens,
	// and exec error redaction secrets) so broker restarts and multi-replica
	// deployments preserve actor control. Defaults to the broker pod's own
	// namespace (/var/run/secrets/kubernetes.io/serviceaccount/namespace)
	// when running in-cluster.
	StateNamespace string `json:"state_namespace,omitempty" yaml:"state_namespace,omitempty" koanf:"state_namespace"`
	// SourceTag names a default Substrate Tag ("<tag>" in the project's own
	// atespace or "<atespace>/<tag>" for a published cross-atespace tag) to
	// seed fresh actors from instead of the blank ActorTemplate golden
	// snapshot. Overridden by profile substrate_source_tag, template/agent
	// substrate.source_tag, or explicit StartOptions.SourceTag.
	SourceTag string `json:"source_tag,omitempty" yaml:"source_tag,omitempty" koanf:"source_tag"`
}

// V1SubstrateEgressRule configures per-host TLS protocol selection and optional
// gateway-side credential injection on a Substrate actor's EgressPolicy.
type V1SubstrateEgressRule struct {
	// Hostnames lists public FQDNs (optionally wildcarded as "*.example.com")
	// governed by this rule. Validated by the same public-FQDN grammar as
	// egress_allow.
	Hostnames []string `json:"hostnames,omitempty" yaml:"hostnames,omitempty" koanf:"hostnames"`
	// Protocol selects "https" (MITM-intercepted at atenet-egress) or
	// "tls_passthrough" (SNI-filtered without decryption). When omitted,
	// defaults to "https" if replace_headers is non-empty, otherwise the
	// runtime's effective default egress protocol.
	Protocol string `json:"protocol,omitempty" yaml:"protocol,omitempty" koanf:"protocol"`
	// Ports selects explicit TCP destination ports (1..65535, up to 16 unique
	// entries). Defaults to [443] when empty.
	Ports []int `json:"ports,omitempty" yaml:"ports,omitempty" koanf:"ports"`
	// ReplaceHeaders configures atenet-egress header replacement effects
	// (ate-secret:// credential URIs or actor JWTs) on matching HTTPS requests.
	// Rejected when the effective protocol is "tls_passthrough".
	ReplaceHeaders []V1SubstrateCredentialHeader `json:"replace_headers,omitempty" yaml:"replace_headers,omitempty" koanf:"replace_headers"`
}

// V1SubstrateCredentialHeader replaces an outbound HTTPS request header at
// atenet-egress so raw credentials stay outside the actor sandbox. Exactly one
// of CredentialURI or ActorJWT must be set.
type V1SubstrateCredentialHeader struct {
	// Header is the case-insensitive HTTP request header name to replace when
	// present on an outbound request (e.g. "Authorization", "x-api-key").
	Header string `json:"header,omitempty" yaml:"header,omitempty" koanf:"header"`
	// Prefix is prepended verbatim to the resolved credential value (for
	// example, "Bearer " including the trailing space).
	Prefix string `json:"prefix,omitempty" yaml:"prefix,omitempty" koanf:"prefix"`
	// CredentialURI references a secret resolved by a Substrate credential
	// provider ("ate-secret://<provider-class>/<provider-name>/<tail>").
	// Mutually exclusive with ActorJWT.
	CredentialURI string `json:"credential_uri,omitempty" yaml:"credential_uri,omitempty" koanf:"credential_uri"`
	// ActorJWT asks atenet-egress to mint and inject a Substrate actor identity
	// JWT for the requesting actor. Mutually exclusive with CredentialURI.
	ActorJWT *V1SubstrateActorJWTSource `json:"actor_jwt,omitempty" yaml:"actor_jwt,omitempty" koanf:"actor_jwt"`
	// PlaceholderEnv optionally names an actor environment variable (such as
	// "ANTHROPIC_API_KEY" or "OPENAI_API_KEY") whose real value is suppressed
	// from /scion/v1/bootstrap and replaced with a non-secret placeholder so
	// client SDKs emit the target header for atenet-egress to replace while raw
	// secret material never enters actor memory.
	PlaceholderEnv string `json:"placeholder_env,omitempty" yaml:"placeholder_env,omitempty" koanf:"placeholder_env"`
	// PlaceholderValue optionally overrides the non-secret placeholder written
	// to PlaceholderEnv (defaults to "scion-egress-injected" when
	// PlaceholderEnv is set and PlaceholderValue is empty). Rejected when
	// PlaceholderEnv is empty.
	PlaceholderValue string `json:"placeholder_value,omitempty" yaml:"placeholder_value,omitempty" koanf:"placeholder_value"`
}

// V1SubstrateActorJWTSource configures gateway-minted actor JWT injection for
// a V1SubstrateCredentialHeader.
type V1SubstrateActorJWTSource struct {
	// Audiences populate the JWT's aud claim (1..16 distinct non-empty strings,
	// each up to 512 characters).
	Audiences []string `json:"audiences,omitempty" yaml:"audiences,omitempty" koanf:"audiences"`
	// ExpirationSeconds is the minted JWT's lifetime in seconds (300..3600).
	ExpirationSeconds int64 `json:"expiration_seconds,omitempty" yaml:"expiration_seconds,omitempty" koanf:"expiration_seconds"`
}

// V1RuntimeConfig extends RuntimeConfig with a Type field.
//
// Env is parsed and round-tripped but not applied to agent containers; no
// code reads it.
type V1RuntimeConfig struct {
	Type string `json:"type,omitempty" yaml:"type,omitempty" koanf:"type"`
	Host string `json:"host,omitempty" yaml:"host,omitempty" koanf:"host"`
	// Hardened opts a local Docker runtime entry into hardened Docker mode:
	// agent containers run with --security-opt no-new-privileges, --cap-drop ALL
	// plus only the minimal capabilities sciontool init needs before dropping
	// privileges, and SCION_HARDENED=1 so init removes /etc/sudoers.d grants and
	// strips sudo's setuid bit. Default false (existing behavior unchanged).
	// Operator-only: read from global settings, never from a project's
	// .scion/settings.yaml. Hosted Runtime Brokers configure
	// server.broker.instances[].runtime_target.hardened instead.
	Hardened          bool              `json:"hardened,omitempty" yaml:"hardened,omitempty" koanf:"hardened"`
	Context           string            `json:"context,omitempty" yaml:"context,omitempty" koanf:"context"`
	Namespace         string            `json:"namespace,omitempty" yaml:"namespace,omitempty" koanf:"namespace"`
	Env               map[string]string `json:"env,omitempty" yaml:"env,omitempty" koanf:"env"`
	Sync              string            `json:"sync,omitempty" yaml:"sync,omitempty" koanf:"sync"`
	GKE               bool              `json:"gke,omitempty" yaml:"gke,omitempty" koanf:"gke"`
	ListAllNamespaces bool              `json:"list_all_namespaces,omitempty" yaml:"list_all_namespaces,omitempty" koanf:"list_all_namespaces"`
	// AllowedNamespaces is the Kubernetes-runtime-only opt-in allowlist of
	// additional namespaces (DNS-1123 labels) that per-agent kubernetes.namespace
	// overrides or scion.namespace/namespace labels may target. The runtime's
	// own effective default namespace is always allowed; any other namespace is
	// rejected (fail closed) unless listed here.
	AllowedNamespaces []string `json:"allowed_namespaces,omitempty" yaml:"allowed_namespaces,omitempty" koanf:"allowed_namespaces"`
	// PriorityClassName is the Kubernetes-runtime-only default
	// spec.priorityClassName for agent pods using this runtime entry. Must
	// name a PriorityClass that already exists on the cluster — Scion does
	// not create one. Validated as a DNS-1123 subdomain. An explicit
	// template/agent-config kubernetes.priorityClassName outranks this.
	PriorityClassName string `json:"priority_class_name,omitempty" yaml:"priority_class_name,omitempty" koanf:"priority_class_name"`
	// SharedDirStorageClass and SharedDirSize are Kubernetes-only defaults
	// for the ReadWriteMany PVCs backing project shared dirs. They are the
	// lowest settings tier: a profile's values win over them, and a
	// template's or agent's kubernetes block wins over both. See
	// ResolveSharedDirDefaults.
	SharedDirStorageClass string `json:"shared_dir_storage_class,omitempty" yaml:"shared_dir_storage_class,omitempty" koanf:"shared_dir_storage_class"`
	SharedDirSize         string `json:"shared_dir_size,omitempty" yaml:"shared_dir_size,omitempty" koanf:"shared_dir_size"`
	// SafeToEvict is the Kubernetes-only default for the
	// cluster-autoscaler.kubernetes.io/safe-to-evict pod annotation. Only an
	// explicit false has an effect (the pod is annotated "false"); true is
	// accepted and adds nothing. It is the lowest tier: a profile's
	// safe_to_evict wins over it, and a template's or agent's
	// kubernetes.safeToEvict wins over both. See ResolveSafeToEvict.
	SafeToEvict *bool `json:"safe_to_evict,omitempty" yaml:"safe_to_evict,omitempty" koanf:"safe_to_evict"`
	// NodeSelector, Tolerations and RuntimeClassName are Kubernetes-only
	// placement defaults for agent pods started on the runtime this entry
	// describes (matched by cluster identity and namespace, not by name).
	// A profile on this entry adds to them: its selector keys win, its
	// tolerations are combined with these, and its runtime class wins when
	// set. Read from the global settings only. See resolvePlacement in
	// pkg/runtimebroker and config.ApplyPlacement.
	NodeSelector     map[string]string   `json:"node_selector,omitempty" yaml:"node_selector,omitempty" koanf:"node_selector"`
	Tolerations      []api.K8sToleration `json:"tolerations,omitempty" yaml:"tolerations,omitempty" koanf:"tolerations"`
	RuntimeClassName string              `json:"runtime_class_name,omitempty" yaml:"runtime_class_name,omitempty" koanf:"runtime_class_name"`
	// SharedDirStorageBackend, SharedDirStorageBackends, HomeStorageBackend
	// and HomeStorageLeaf are removed per-runtime storage overrides
	// (design: no per-runtime storage overrides): server.project_storage places every agent's storage.
	// They still parse so that validation can reject them by name
	// (RemovedStorageOverrideErrors); nothing reads them.
	SharedDirStorageBackend  string            `json:"shared_dir_storage_backend,omitempty" yaml:"shared_dir_storage_backend,omitempty" koanf:"shared_dir_storage_backend"`
	SharedDirStorageBackends map[string]string `json:"shared_dir_storage_backends,omitempty" yaml:"shared_dir_storage_backends,omitempty" koanf:"shared_dir_storage_backends"`
	HomeStorageBackend       string            `json:"home_storage_backend,omitempty" yaml:"home_storage_backend,omitempty" koanf:"home_storage_backend"`
	HomeStorageLeaf          string            `json:"home_storage_leaf,omitempty" yaml:"home_storage_leaf,omitempty" koanf:"home_storage_leaf"`
	// CloudRun holds Cloud Run-specific settings when Type is "cloudrun".
	CloudRun *CloudRunConfig `json:"cloudrun,omitempty" yaml:"cloudrun,omitempty" koanf:"cloudrun"`
	// CloudRunInstances holds Cloud Run Instances-specific settings when Type is "cloudrun-instances".
	CloudRunInstances *V1CloudRunInstancesConfig `json:"cloudrun_instances,omitempty" yaml:"cloudrun_instances,omitempty" koanf:"cloudrun_instances"`
	// CloudRunSandbox holds Cloud Run Sandbox-specific settings when Type is "cloudrun-sandbox".
	CloudRunSandbox *V1CloudRunSandboxConfig `json:"cloudrun_sandbox,omitempty" yaml:"cloudrun_sandbox,omitempty" koanf:"cloudrun_sandbox"`
	// Substrate holds Substrate-specific settings when Type is "substrate".
	Substrate *V1SubstrateConfig `json:"substrate,omitempty" yaml:"substrate,omitempty" koanf:"substrate"`
	// KubernetesServiceAccountMappings maps a GCP service account (GSA) email
	// to the Kubernetes ServiceAccount (KSA) name it is bound to via Workload
	// Identity, when Type is "kubernetes". Used by GCP identity mode "assign"
	// dispatches on Kubernetes (ptone/scion#2328) to set the pod's
	// spec.serviceAccountName. Scion never creates or annotates KSAs listed in
	// these mappings — the operator must pre-provision each mapped KSA (exists,
	// annotated with iam.gke.io/gcp-service-account, and holds
	// roles/iam.workloadIdentityUser for the named GSA) out of band; for
	// Hub-minted GSAs, see WorkloadIdentityPool and CreateServiceAccounts. A
	// same-keyed entry in the active profile's own
	// KubernetesServiceAccountMappings overrides this one; see
	// VersionedSettings.ResolveKubernetesServiceAccountMapping.
	KubernetesServiceAccountMappings map[string]string `json:"kubernetes_service_account_mappings,omitempty" yaml:"kubernetes_service_account_mappings,omitempty" koanf:"kubernetes_service_account_mappings"`
	// KubernetesBlockServiceAccount names the Kubernetes ServiceAccount a
	// pod runs as when its GCP identity mode resolves to "block" on the
	// Kubernetes runtime (ptone/scion#4034). It must be a dedicated KSA the
	// operator provisions, with no Workload Identity annotation and no IAM
	// grants, so it is zero-privilege. Scion never creates or checks it.
	// When unset, a block pod runs as the namespace's default
	// ServiceAccount. A profile's own value wins over this one; see
	// VersionedSettings.ResolveKubernetesBlockServiceAccountForSelection.
	KubernetesBlockServiceAccount string `json:"kubernetes_block_service_account,omitempty" yaml:"kubernetes_block_service_account,omitempty" koanf:"kubernetes_block_service_account"`
	// WorkloadIdentityPool is the GKE Workload Identity pool of the cluster
	// this Kubernetes entry targets, "<cluster-project>.svc.id.goog"
	// (ptone/scion#3329 phase 5). The broker reports it, with the entry's
	// namespace, for each profile on this entry (heartbeat
	// workloadIdentityTargets), so the hub can grant
	// roles/iam.workloadIdentityUser on a GCP service account it mints to
	// the conventional Kubernetes ServiceAccount in that namespace. Read
	// only from the broker's own global settings (with the hub settings
	// overlay on a co-located server), never from a project's settings.
	// See ValidateWorkloadIdentityPool.
	WorkloadIdentityPool string `json:"workload_identity_pool,omitempty" yaml:"workload_identity_pool,omitempty" koanf:"workload_identity_pool"`
	// CreateServiceAccounts opts this Kubernetes runtime entry into creating
	// the conventional Kubernetes ServiceAccount (<gsa-account-id>) in the
	// agent namespace on GCP identity mode "assign" start when the Hub
	// authorizes creation (hub.k8s_workload_identity_setup enabled and a
	// Hub-minted GSA) and neither kubernetes_service_account_mappings nor
	// annotation discovery matched (ptone/scion#7966). Default false. Read
	// only from the broker's own global settings (with the hub settings
	// overlay on a co-located server), never from a project's settings.
	CreateServiceAccounts bool `json:"create_service_accounts,omitempty" yaml:"create_service_accounts,omitempty" koanf:"create_service_accounts"`
}

// V1RuntimeDefaultsConfig holds runtime-wide behaviour that is not specific to
// any single named entry in the `runtimes` map. It lives under the singular
// `runtime` key; `runtimes` (plural) remains the map of named runtime targets.
type V1RuntimeDefaultsConfig struct {
	// EnforceResourceDefaults controls whether the built-in resource defaults
	// (config.BuiltinDefaultResources) are applied to agents that have no
	// resource limits from any other tier.
	//
	// Nil means enabled: the fail-safe direction is to apply a CPU limit.
	// Set to false to restore the pre-2026-07 behaviour of running Docker and
	// Podman containers with no cgroup limits at all.
	EnforceResourceDefaults *bool `json:"enforce_resource_defaults,omitempty" yaml:"enforce_resource_defaults,omitempty" koanf:"enforce_resource_defaults"`
}

// HarnessConfigEntry defines a harness configuration entry in versioned settings.
// The Harness field is required and specifies the harness type this config applies to.
//
// ImagePullPolicy is a Kubernetes-runtime-only default (Always, IfNotPresent,
// or Never). It is ignored by non-Kubernetes runtimes. See ResolveHarnessConfig
// and provision.go for its precedence relative to the on-disk harness-config
// file default and an explicit template/agent kubernetes.imagePullPolicy
// override.
type HarnessConfigEntry struct {
	Name             string               `json:"name,omitempty" yaml:"name,omitempty" koanf:"name"`
	Harness          string               `json:"harness" yaml:"harness" koanf:"harness"`
	Logo             string               `json:"logo,omitempty" yaml:"logo,omitempty" koanf:"logo"`
	Image            string               `json:"image,omitempty" yaml:"image,omitempty" koanf:"image"`
	ImagePullPolicy  string               `json:"image_pull_policy,omitempty" yaml:"image_pull_policy,omitempty" koanf:"image_pull_policy"`
	User             string               `json:"user,omitempty" yaml:"user,omitempty" koanf:"user"`
	Model            string               `json:"model,omitempty" yaml:"model,omitempty" koanf:"model"`
	TaskFlag         string               `json:"task_flag,omitempty" yaml:"task_flag,omitempty" koanf:"task_flag"`
	Args             []string             `json:"args,omitempty" yaml:"args,omitempty" koanf:"args"`
	Env              map[string]string    `json:"env,omitempty" yaml:"env,omitempty" koanf:"env"`
	Volumes          []api.VolumeMount    `json:"volumes,omitempty" yaml:"volumes,omitempty" koanf:"volumes"`
	AuthSelectedType string               `json:"auth_selected_type,omitempty" yaml:"auth_selected_type,omitempty" koanf:"auth_selected_type"`
	Secrets          []api.RequiredSecret `json:"secrets,omitempty" yaml:"secrets,omitempty" koanf:"secrets"`

	// ModelAliases maps abstract size aliases (e.g. "small", "medium", "large")
	// to concrete, harness-specific model names. Templates use the alias in their
	// model field; the alias is resolved to the concrete name at provision time.
	ModelAliases map[string]string `json:"model_aliases,omitempty" yaml:"model_aliases,omitempty" koanf:"model_aliases"`

	// Thinking maps the canonical 0-100 thinking level to harness-native values.
	// Applied in-container by scion_harness.resolve_thinking.
	Thinking *HarnessThinkingConfig `json:"thinking,omitempty" yaml:"thinking,omitempty" koanf:"thinking"`

	Provisioner       *HarnessProvisionerConfig        `json:"provisioner,omitempty" yaml:"provisioner,omitempty" koanf:"provisioner"`
	ConfigDir         string                           `json:"config_dir,omitempty" yaml:"config_dir,omitempty" koanf:"config_dir"`
	SkillsDir         string                           `json:"skills_dir,omitempty" yaml:"skills_dir,omitempty" koanf:"skills_dir"`
	InterruptKey      string                           `json:"interrupt_key,omitempty" yaml:"interrupt_key,omitempty" koanf:"interrupt_key"`
	InterruptSequence []string                         `json:"interrupt_sequence,omitempty" yaml:"interrupt_sequence,omitempty" koanf:"interrupt_sequence"`
	InterruptSignal   string                           `json:"interrupt_signal,omitempty" yaml:"interrupt_signal,omitempty" koanf:"interrupt_signal"`
	Ready             *HarnessReadyConfig              `json:"ready,omitempty" yaml:"ready,omitempty" koanf:"ready"`
	Delivery          *HarnessDeliveryConfig           `json:"delivery,omitempty" yaml:"delivery,omitempty" koanf:"delivery"`
	InstructionsFile  string                           `json:"instructions_file,omitempty" yaml:"instructions_file,omitempty" koanf:"instructions_file"`
	SystemPromptFile  string                           `json:"system_prompt_file,omitempty" yaml:"system_prompt_file,omitempty" koanf:"system_prompt_file"`
	SystemPromptMode  string                           `json:"system_prompt_mode,omitempty" yaml:"system_prompt_mode,omitempty" koanf:"system_prompt_mode"`
	Command           *HarnessCommandConfig            `json:"command,omitempty" yaml:"command,omitempty" koanf:"command"`
	EnvTemplate       map[string]string                `json:"env_template,omitempty" yaml:"env_template,omitempty" koanf:"env_template"`
	Capabilities      *api.HarnessAdvancedCapabilities `json:"capabilities,omitempty" yaml:"capabilities,omitempty" koanf:"capabilities"`
	Auth              *HarnessAuthMetadata             `json:"auth,omitempty" yaml:"auth,omitempty" koanf:"auth"`
	NoAuthConfig      *HarnessNoAuthConfig             `json:"no_auth,omitempty" yaml:"no_auth,omitempty" koanf:"no_auth"`
	MCP               *HarnessMCPConfig                `json:"mcp,omitempty" yaml:"mcp,omitempty" koanf:"mcp"`
	Dialect           map[string]interface{}           `json:"dialect,omitempty" yaml:"dialect,omitempty" koanf:"dialect"`

	// AgentPluginsSidecar is the agent_plugins capability read from the
	// bundle's agent-plugins.yaml (AgentPluginsSidecarFile), nil when the
	// bundle has none. It is not part of config.yaml. Read the effective value
	// with AgentPluginsCapability.
	AgentPluginsSidecar *api.CapabilityField `json:"-" yaml:"-" koanf:"-"`

	// UsageSidecar is the usage metering capability read from the bundle's
	// usage.yaml (UsageSidecarFile), nil when the bundle has none or the file
	// could not be parsed. It is not part of config.yaml.
	UsageSidecar *api.HarnessUsageCapabilities `json:"-" yaml:"-" koanf:"-"`

	// ModelAliasThinkingLevels maps canonical size aliases (small, medium,
	// large, extra-large) to canonical 0-100 thinking levels, read from the
	// bundle's model-alias-thinking-levels.yaml sidecar
	// (ModelAliasThinkingLevelsSidecarFile). Nil when the bundle has none or
	// the file could not be parsed. It is not part of config.yaml.
	ModelAliasThinkingLevels map[string]int `json:"-" yaml:"-" koanf:"-"`
}

// HarnessThinkingConfig maps the canonical 0-100 thinking level
// (SCION_THINKING_LEVEL) to harness-native values. A level L maps to the Value
// of the first entry in Levels whose Max >= L. Default is emitted when the
// level is unset or invalid; when empty, nothing is emitted and the harness
// CLI's own default applies. The mapping is resolved in-container by
// scion_harness.resolve_thinking; Go only carries and validates it.
type HarnessThinkingConfig struct {
	Levels  []HarnessThinkingLevel `json:"levels" yaml:"levels" koanf:"levels"`
	Default string                 `json:"default,omitempty" yaml:"default,omitempty" koanf:"default"`
}

// HarnessThinkingLevel is one entry of a HarnessThinkingConfig: Max is the
// inclusive upper bound (0-100) of the level range that maps to Value.
type HarnessThinkingLevel struct {
	Max   int    `json:"max" yaml:"max" koanf:"max"` // no omitempty: 0 is meaningful
	Value string `json:"value" yaml:"value" koanf:"value"`
}

// Validate checks the ordering rules the JSON schema cannot express: Levels
// must be non-empty, each Max must be strictly greater than the previous one,
// and the last Max must be 100 so every clamped level maps to a value.
func (t *HarnessThinkingConfig) Validate() error {
	if t == nil {
		return nil
	}
	if len(t.Levels) == 0 {
		return fmt.Errorf("thinking.levels must not be empty")
	}
	for i, lvl := range t.Levels {
		if lvl.Max < 0 || lvl.Max > 100 {
			return fmt.Errorf("thinking.levels[%d].max must be between 0 and 100, got %d", i, lvl.Max)
		}
		if lvl.Value == "" {
			return fmt.Errorf("thinking.levels[%d].value must not be empty", i)
		}
		if i > 0 && lvl.Max <= t.Levels[i-1].Max {
			return fmt.Errorf("thinking.levels[%d].max (%d) must be greater than thinking.levels[%d].max (%d)", i, lvl.Max, i-1, t.Levels[i-1].Max)
		}
	}
	if last := t.Levels[len(t.Levels)-1].Max; last != 100 {
		return fmt.Errorf("thinking.levels last max must be 100, got %d", last)
	}
	return nil
}

// Ready strategies for HarnessReadyConfig.Strategy, shared with the
// readiness readers in pkg/agent/state.
const (
	// ReadyStrategyHook means the harness is ready once the ready marker for
	// the current run is written (by a session-start hook) plus the settle.
	ReadyStrategyHook = state.ReadyStrategyHook
	// ReadyStrategyDelay means the harness is ready once its tmux session has
	// existed for the settle period.
	ReadyStrategyDelay = state.ReadyStrategyDelay
	// ReadyStrategyIdle means the harness settles into idle rather than working
	// (used by the built-in execution container).
	ReadyStrategyIdle = state.ReadyStrategyIdle
)

// Ready and delivery limits and delivery defaults. The ready defaults are
// state.DefaultReadySpec and the ready limits are pkg/agent/state's, the
// same values the readiness readers fall back to and check. The delivery
// defaults reproduce the historical hard-coded delivery: Enter, then two
// more Enters 300ms apart.
const (
	maxReadySettle            = state.MaxReadySettle
	minReadyTimeout           = state.MinReadyTimeout
	maxReadyTimeout           = state.MaxReadyTimeout
	defaultDeliverySubmitKey  = "Enter"
	defaultDeliveryExtras     = 2
	defaultDeliveryExtraDelay = 300 * time.Millisecond
	maxDeliverySubmitKeys     = 4
	maxDeliverySubmitKeyBytes = 32
	maxDeliveryExtraSubmits   = 5
	maxDeliveryExtraDelay     = 5 * time.Second
)

// ReadySpec and DeliverySpec are the resolved, defaults-applied forms of the
// ready and delivery blocks. They are defined in pkg/api so api.Harness can
// return them without an import cycle.
type ReadySpec = api.ReadySpec

type PaneDiagnostic = api.PaneDiagnostic

type DeliverySpec = api.DeliverySpec

// HarnessReadyConfig declares how a harness's readiness for a pasted message
// is decided. The rule is: ready = signal time + settle. Durations are Go
// duration strings. All fields are optional; see ResolvedReady for defaults.
type HarnessReadyConfig struct {
	// Strategy is "hook" or "delay" (the default).
	Strategy string `json:"strategy,omitempty" yaml:"strategy,omitempty" koanf:"strategy"`
	// Settle is the wait after the signal, 0 to 60s. Defaults to 8s for
	// delay and 1.5s for hook.
	Settle string `json:"settle,omitempty" yaml:"settle,omitempty" koanf:"settle"`
	// Timeout is the deadline from launch for the hook strategy, 10s to
	// 10m, default 90s. It is rejected for the delay strategy.
	Timeout string `json:"timeout,omitempty" yaml:"timeout,omitempty" koanf:"timeout"`
	// PanePattern is an optional Go RE2 regex that `tmux capture-pane` must
	// match before the harness counts as ready (AND-ed with Strategy).
	PanePattern string `json:"pane_pattern,omitempty" yaml:"pane_pattern,omitempty" koanf:"pane_pattern"`
	// PaneDiagnostics are optional harness-declared regex patterns evaluated
	// in declared order when PanePattern does not match.
	PaneDiagnostics []PaneDiagnostic `json:"pane_diagnostics,omitempty" yaml:"pane_diagnostics,omitempty" koanf:"pane_diagnostics"`
}

// HarnessDeliveryConfig declares how a message is submitted after it is
// pasted into the harness's terminal. All fields are optional; see
// ResolvedDelivery for defaults.
type HarnessDeliveryConfig struct {
	// SubmitKeys are tmux key names sent after the paste, one send-keys call
	// each. 1 to 4 entries; default [Enter].
	SubmitKeys []string `json:"submit_keys,omitempty" yaml:"submit_keys,omitempty" koanf:"submit_keys"`
	// ExtraSubmits is how many more times SubmitKeys is sent after the first
	// submit, 0 to 5, default 2. A pointer so an explicit 0 differs from
	// unset.
	ExtraSubmits *int `json:"extra_submits,omitempty" yaml:"extra_submits,omitempty" koanf:"extra_submits"`
	// ExtraSubmitDelay is the wait before each extra submit, 0 to 5s,
	// default 300ms.
	ExtraSubmitDelay string `json:"extra_submit_delay,omitempty" yaml:"extra_submit_delay,omitempty" koanf:"extra_submit_delay"`
	// EscapeJSONSlashCommands, when true, escapes whitespace-preceded
	// slash-plus-letter tokens as "\/" inside JSON message envelopes before
	// pasting into the harness terminal, preventing TUI inline slash-command
	// expansion while keeping the JSON valid. A pointer so an explicit false
	// differs from unset; defaults to true for the "antigravity" harness and
	// false for all others.
	EscapeJSONSlashCommands *bool `json:"escape_json_slash_commands,omitempty" yaml:"escape_json_slash_commands,omitempty" koanf:"escape_json_slash_commands"`
	// Verify controls post-paste delivery confirmation: "none" (default) or
	// "hook" (confirm via /tmp/scion-prompt-events).
	Verify string `json:"verify,omitempty" yaml:"verify,omitempty" koanf:"verify"`
	// VerifyEvents lists the normalised hook events that confirm delivery when
	// Verify is "hook" ("prompt-submit", "model-start").
	VerifyEvents []string `json:"verify_events,omitempty" yaml:"verify_events,omitempty" koanf:"verify_events"`
	// VerifyTimeout bounds the wait for a confirmation hook event, 1s to 60s.
	// Default 10s.
	VerifyTimeout string `json:"verify_timeout,omitempty" yaml:"verify_timeout,omitempty" koanf:"verify_timeout"`
	// Retries is the maximum number of re-paste retries when unconfirmed and
	// the harness stayed idle, 0 to 3. Default 1. A pointer so an explicit 0
	// differs from unset.
	Retries *int `json:"retries,omitempty" yaml:"retries,omitempty" koanf:"retries"`
}

// DefaultReadySpec returns the ready spec used for strategy when no value is
// configured. An unknown strategy gets the delay defaults. It is
// state.DefaultReadySpec.
func DefaultReadySpec(strategy string) ReadySpec {
	return state.DefaultReadySpec(strategy)
}

// DefaultDeliverySpec returns the delivery spec used when no value is
// configured. Each call returns a fresh SubmitKeys slice.
func DefaultDeliverySpec() DeliverySpec {
	return DeliverySpec{
		SubmitKeys:       []string{defaultDeliverySubmitKey},
		ExtraSubmits:     defaultDeliveryExtras,
		ExtraSubmitDelay: defaultDeliveryExtraDelay,
	}
}

// parseBoundedDuration parses a Go duration string and checks it lies in
// [lo, hi].
func parseBoundedDuration(field, value string, lo, hi time.Duration) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q: %w", field, value, err)
	}
	if d < lo || d > hi {
		return 0, fmt.Errorf("%s must be between %s and %s, got %s", field, lo, hi, value)
	}
	return d, nil
}

func (r *HarnessReadyConfig) strategy() (string, error) {
	switch r.Strategy {
	case "":
		return ReadyStrategyDelay, nil
	case ReadyStrategyHook, ReadyStrategyDelay:
		return r.Strategy, nil
	}
	return ReadyStrategyDelay, fmt.Errorf("ready.strategy must be %q or %q, got %q", ReadyStrategyHook, ReadyStrategyDelay, r.Strategy)
}

func (r *HarnessReadyConfig) settle(strategy string) (time.Duration, error) {
	if r.Settle == "" {
		return DefaultReadySpec(strategy).Settle, nil
	}
	d, err := parseBoundedDuration("ready.settle", r.Settle, 0, maxReadySettle)
	if err != nil {
		return DefaultReadySpec(strategy).Settle, err
	}
	return d, nil
}

func (r *HarnessReadyConfig) timeout(strategy string) (time.Duration, error) {
	def := DefaultReadySpec(strategy).Timeout
	if r.Timeout == "" {
		return def, nil
	}
	if strategy == ReadyStrategyDelay {
		return def, fmt.Errorf("ready.timeout is not allowed with strategy %q", ReadyStrategyDelay)
	}
	d, err := parseBoundedDuration("ready.timeout", r.Timeout, minReadyTimeout, maxReadyTimeout)
	if err != nil {
		return def, err
	}
	return d, nil
}

func (r *HarnessReadyConfig) panePattern() (string, error) {
	if r.PanePattern == "" {
		return "", nil
	}
	if len(r.PanePattern) > state.MaxReadyPanePatternBytes {
		return "", fmt.Errorf("ready.pane_pattern must be at most %d bytes, got %d", state.MaxReadyPanePatternBytes, len(r.PanePattern))
	}
	if _, err := regexp.Compile(r.PanePattern); err != nil {
		return "", fmt.Errorf("ready.pane_pattern is not a valid regex: %w", err)
	}
	return r.PanePattern, nil
}

func (r *HarnessReadyConfig) paneDiagnostics() ([]PaneDiagnostic, error) {
	if len(r.PaneDiagnostics) == 0 {
		return nil, nil
	}
	if err := state.CheckReadyPaneDiagnostics(r.PaneDiagnostics); err != nil {
		return nil, err
	}
	return slices.Clone(r.PaneDiagnostics), nil
}

// Validate checks the rules the JSON schema cannot express: duration ranges,
// regex syntax for pane_pattern and pane_diagnostics, and that timeout is not
// set for the delay strategy. A nil block is valid.
func (r *HarnessReadyConfig) Validate() error {
	if r == nil {
		return nil
	}
	strategy, err := r.strategy()
	if err != nil {
		return err
	}
	if _, err := r.settle(strategy); err != nil {
		return err
	}
	if _, err := r.timeout(strategy); err != nil {
		return err
	}
	if _, err := r.panePattern(); err != nil {
		return err
	}
	if _, err := r.paneDiagnostics(); err != nil {
		return err
	}
	return nil
}

func (d *HarnessDeliveryConfig) submitKeys() ([]string, error) {
	if len(d.SubmitKeys) == 0 {
		return DefaultDeliverySpec().SubmitKeys, nil
	}
	if len(d.SubmitKeys) > maxDeliverySubmitKeys {
		return DefaultDeliverySpec().SubmitKeys, fmt.Errorf("delivery.submit_keys must have 1 to %d entries, got %d", maxDeliverySubmitKeys, len(d.SubmitKeys))
	}
	for i, key := range d.SubmitKeys {
		if err := validateSubmitKey(key); err != nil {
			return DefaultDeliverySpec().SubmitKeys, fmt.Errorf("delivery.submit_keys[%d]: %w", i, err)
		}
	}
	return slices.Clone(d.SubmitKeys), nil
}

// validateSubmitKey checks one tmux key name: 1 to 32 bytes with no
// whitespace or control characters, no leading "-" and no trailing ";", so it
// is passed to send-keys as exactly one key. tmux would parse a leading "-"
// as a send-keys option, and it strips a trailing ";" from an argument and
// treats it as a command separator, so the key would be cut short or lost.
func validateSubmitKey(key string) error {
	if key == "" || len(key) > maxDeliverySubmitKeyBytes {
		return fmt.Errorf("key must be 1 to %d bytes, got %d", maxDeliverySubmitKeyBytes, len(key))
	}
	if strings.HasPrefix(key, "-") {
		return fmt.Errorf("key %q must not start with \"-\"", key)
	}
	if strings.HasSuffix(key, ";") {
		return fmt.Errorf("key %q must not end with \";\"", key)
	}
	for _, r := range key {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("key %q must not contain whitespace or control characters", key)
		}
	}
	return nil
}

func (d *HarnessDeliveryConfig) extraSubmits() (int, error) {
	if d.ExtraSubmits == nil {
		return defaultDeliveryExtras, nil
	}
	if n := *d.ExtraSubmits; n < 0 || n > maxDeliveryExtraSubmits {
		return defaultDeliveryExtras, fmt.Errorf("delivery.extra_submits must be between 0 and %d, got %d", maxDeliveryExtraSubmits, n)
	}
	return *d.ExtraSubmits, nil
}

func (d *HarnessDeliveryConfig) extraSubmitDelay() (time.Duration, error) {
	if d.ExtraSubmitDelay == "" {
		return defaultDeliveryExtraDelay, nil
	}
	v, err := parseBoundedDuration("delivery.extra_submit_delay", d.ExtraSubmitDelay, 0, maxDeliveryExtraDelay)
	if err != nil {
		return defaultDeliveryExtraDelay, err
	}
	return v, nil
}

func (d *HarnessDeliveryConfig) verify() (string, error) {
	switch d.Verify {
	case "":
		return "", nil
	case state.DeliveryVerifyNone, state.DeliveryVerifyHook:
		return d.Verify, nil
	default:
		return "", fmt.Errorf("delivery.verify must be %q or %q, got %q", state.DeliveryVerifyNone, state.DeliveryVerifyHook, d.Verify)
	}
}

func (d *HarnessDeliveryConfig) verifyEvents() ([]string, error) {
	if len(d.VerifyEvents) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(d.VerifyEvents))
	out := make([]string, 0, len(d.VerifyEvents))
	for i, ev := range d.VerifyEvents {
		switch ev {
		case state.DeliveryVerifyEventPromptSubmit, state.DeliveryVerifyEventModelStart:
			if !seen[ev] {
				seen[ev] = true
				out = append(out, ev)
			}
		default:
			return nil, fmt.Errorf("delivery.verify_events[%d]: unknown event %q (expected %q or %q)", i, ev, state.DeliveryVerifyEventPromptSubmit, state.DeliveryVerifyEventModelStart)
		}
	}
	return out, nil
}

func (d *HarnessDeliveryConfig) verifyTimeout() (time.Duration, error) {
	if d.VerifyTimeout == "" {
		return state.DefaultDeliveryVerifyTimeout, nil
	}
	v, err := parseBoundedDuration("delivery.verify_timeout", d.VerifyTimeout, state.MinDeliveryVerifyTimeout, state.MaxDeliveryVerifyTimeout)
	if err != nil {
		return state.DefaultDeliveryVerifyTimeout, err
	}
	return v, nil
}

func (d *HarnessDeliveryConfig) retries() (int, error) {
	if d.Retries == nil {
		return state.DefaultDeliveryRetries, nil
	}
	if n := *d.Retries; n < 0 || n > state.MaxDeliveryRetries {
		return state.DefaultDeliveryRetries, fmt.Errorf("delivery.retries must be between 0 and %d, got %d", state.MaxDeliveryRetries, n)
	}
	return *d.Retries, nil
}

// Validate checks the rules the JSON schema cannot express: key contents and
// duration ranges. A nil block is valid. On load paths the schema runs first
// and is the stricter gate for an empty submit_keys list and for a bare "0"
// duration, both of which Validate treats as acceptable. Validate is the
// stricter gate for key length, which it counts in bytes where the schema
// counts code points, and for non-ASCII whitespace and control characters,
// which the schema's ASCII-only character classes let through.
func (d *HarnessDeliveryConfig) Validate() error {
	if d == nil {
		return nil
	}
	if _, err := d.submitKeys(); err != nil {
		return err
	}
	if _, err := d.extraSubmits(); err != nil {
		return err
	}
	if _, err := d.extraSubmitDelay(); err != nil {
		return err
	}
	if _, err := d.verify(); err != nil {
		return err
	}
	if _, err := d.verifyEvents(); err != nil {
		return err
	}
	if _, err := d.verifyTimeout(); err != nil {
		return err
	}
	if _, err := d.retries(); err != nil {
		return err
	}
	return nil
}

// resolveWarned records which invalid harness-config fields have already been
// logged by ResolvedReady and ResolvedDelivery, so each is warned once per
// process.
var resolveWarned sync.Map

func warnResolveFallback(harness string, err error) {
	key := harness + "\x00" + err.Error()
	if _, loaded := resolveWarned.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	slog.Warn("Invalid harness-config value; using the default", "harness", harness, "error", err)
}

// AntigravityReadyPanePattern is the built-in ready.pane_pattern for the
// Antigravity harness (P0 live probe: matches the horizontal-rule-bounded
// input box on fresh boot, idle, -continue resume, and busy states, while
// never matching the "Signing in..." splash screen).
const AntigravityReadyPanePattern = `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}`

// AntigravityComposerExtraLinesCode and AntigravityComposerExtraLinesPattern
// identify the Antigravity composer state where leftover blank lines between
// the horizontal rules prevent AntigravityReadyPanePattern from matching
// (design §4.2.1, ptone/scion#11423).
const (
	AntigravityComposerExtraLinesCode    = "composer_extra_lines"
	AntigravityComposerExtraLinesPattern = `(?m)^─{10,}\r?\n>(?P<clear>[ \t]*(?:\r?\n[ \t]*)+)\r?\n─{10,}`
)

// harnessDeliveryDefaults holds built-in per-harness delivery and readiness
// defaults that live in code rather than bundled config.yaml files so those
// files stay compatible with the pre-#3698 settings schema
// (TestHarnessConfigs_ValidateAgainstPre3698Schema).
type harnessDeliveryDefaults struct {
	escapeJSONSlashCommands bool
	verify                  string
	verifyEvents            []string
	panePattern             string
	paneDiagnostics         []PaneDiagnostic
}

var builtinHarnessDeliveryDefaults = map[string]harnessDeliveryDefaults{
	"claude": {
		verify:       state.DeliveryVerifyHook,
		verifyEvents: []string{state.DeliveryVerifyEventPromptSubmit},
	},
	"antigravity": {
		escapeJSONSlashCommands: true,
		verify:                  state.DeliveryVerifyHook,
		verifyEvents:            []string{state.DeliveryVerifyEventModelStart},
		panePattern:             AntigravityReadyPanePattern,
		paneDiagnostics: []PaneDiagnostic{
			{
				Code:    AntigravityComposerExtraLinesCode,
				Pattern: AntigravityComposerExtraLinesPattern,
				Clear:   true,
			},
		},
	},
}

// ResolvedReady returns the ready spec with defaults applied. It never fails:
// a field that is invalid (for example from a path that skips Validate) falls
// back to its default, and a warning is logged once.
func (e *HarnessConfigEntry) ResolvedReady() ReadySpec {
	if e == nil {
		return DefaultReadySpec(ReadyStrategyDelay)
	}
	def := builtinHarnessDeliveryDefaults[e.Harness]
	if e.Ready == nil {
		spec := DefaultReadySpec(ReadyStrategyDelay)
		spec.PanePattern = def.panePattern
		spec.PaneDiagnostics = slices.Clone(def.paneDiagnostics)
		return spec
	}
	r := e.Ready
	strategy, strategyErr := r.strategy()
	if strategyErr != nil {
		warnResolveFallback(e.Harness, strategyErr)
	}
	spec := DefaultReadySpec(strategy)
	var err error
	if spec.Settle, err = r.settle(strategy); err != nil {
		warnResolveFallback(e.Harness, err)
	}
	// After a strategy fallback the timeout check would describe a strategy
	// the author never wrote, so keep the fallback's default timeout and rely
	// on the strategy warning alone.
	if strategyErr == nil {
		if spec.Timeout, err = r.timeout(strategy); err != nil {
			warnResolveFallback(e.Harness, err)
		}
	}
	if r.PanePattern != "" {
		if spec.PanePattern, err = r.panePattern(); err != nil {
			warnResolveFallback(e.Harness, err)
			spec.PanePattern = def.panePattern
		}
	} else {
		spec.PanePattern = def.panePattern
	}
	if r.PaneDiagnostics != nil {
		if spec.PaneDiagnostics, err = r.paneDiagnostics(); err != nil {
			warnResolveFallback(e.Harness, err)
			spec.PaneDiagnostics = slices.Clone(def.paneDiagnostics)
		}
	} else {
		spec.PaneDiagnostics = slices.Clone(def.paneDiagnostics)
	}
	return spec
}

// ResolvedDelivery returns the delivery spec with defaults applied. It never
// fails: a field that is invalid (for example from a path that skips Validate)
// falls back to its default, and a warning is logged once.
func (e *HarnessConfigEntry) ResolvedDelivery() DeliverySpec {
	if e == nil {
		return DefaultDeliverySpec()
	}
	def := builtinHarnessDeliveryDefaults[e.Harness]
	if e.Delivery == nil {
		spec := DefaultDeliverySpec()
		spec.EscapeJSONSlashCommands = def.escapeJSONSlashCommands
		applyDefaultDeliveryVerify(def, &spec)
		return spec
	}
	d := e.Delivery
	var spec DeliverySpec
	var err error
	if spec.SubmitKeys, err = d.submitKeys(); err != nil {
		warnResolveFallback(e.Harness, err)
	}
	if spec.ExtraSubmits, err = d.extraSubmits(); err != nil {
		warnResolveFallback(e.Harness, err)
	}
	if spec.ExtraSubmitDelay, err = d.extraSubmitDelay(); err != nil {
		warnResolveFallback(e.Harness, err)
	}
	if d.EscapeJSONSlashCommands != nil {
		spec.EscapeJSONSlashCommands = *d.EscapeJSONSlashCommands
	} else {
		spec.EscapeJSONSlashCommands = def.escapeJSONSlashCommands
	}
	verifyVal, verifyErr := d.verify()
	if verifyErr != nil {
		warnResolveFallback(e.Harness, verifyErr)
	}
	switch verifyVal {
	case "":
		applyDefaultDeliveryVerify(def, &spec)
	case state.DeliveryVerifyHook:
		spec.Verify = state.DeliveryVerifyHook
	}
	if spec.VerifyEvents, err = d.verifyEvents(); err != nil {
		warnResolveFallback(e.Harness, err)
	} else if len(spec.VerifyEvents) == 0 && spec.Verify == state.DeliveryVerifyHook && len(def.verifyEvents) > 0 {
		spec.VerifyEvents = slices.Clone(def.verifyEvents)
	}
	if d.VerifyTimeout != "" {
		if spec.VerifyTimeout, err = d.verifyTimeout(); err != nil {
			warnResolveFallback(e.Harness, err)
		}
	} else if spec.Verify == state.DeliveryVerifyHook {
		spec.VerifyTimeout = state.DefaultDeliveryVerifyTimeout
	}
	if d.Retries != nil {
		if spec.Retries, err = d.retries(); err != nil {
			warnResolveFallback(e.Harness, err)
		}
	} else if spec.Verify == state.DeliveryVerifyHook {
		spec.Retries = state.DefaultDeliveryRetries
	}
	return spec
}

// applyDefaultDeliveryVerify applies built-in harness verification defaults
// from builtinHarnessDeliveryDefaults when delivery.verify is unset.
func applyDefaultDeliveryVerify(def harnessDeliveryDefaults, spec *DeliverySpec) {
	if def.verify == state.DeliveryVerifyHook {
		spec.Verify = state.DeliveryVerifyHook
		spec.VerifyEvents = slices.Clone(def.verifyEvents)
		spec.VerifyTimeout = state.DefaultDeliveryVerifyTimeout
		spec.Retries = state.DefaultDeliveryRetries
	}
}

// HarnessProvisionerConfig declares how a harness-config is provisioned.
type HarnessProvisionerConfig struct {
	Type               string   `json:"type,omitempty" yaml:"type,omitempty" koanf:"type"`
	InterfaceVersion   int      `json:"interface_version,omitempty" yaml:"interface_version,omitempty" koanf:"interface_version"`
	Lib                string   `json:"lib,omitempty" yaml:"lib,omitempty" koanf:"lib"`
	Command            []string `json:"command,omitempty" yaml:"command,omitempty" koanf:"command"`
	Timeout            string   `json:"timeout,omitempty" yaml:"timeout,omitempty" koanf:"timeout"`
	LifecycleEvents    []string `json:"lifecycle_events,omitempty" yaml:"lifecycle_events,omitempty" koanf:"lifecycle_events"`
	RequiredImageTools []string `json:"required_image_tools,omitempty" yaml:"required_image_tools,omitempty" koanf:"required_image_tools"`
}

// HarnessCommandConfig describes harness CLI command construction.
type HarnessCommandConfig struct {
	Base             []string `json:"base,omitempty" yaml:"base,omitempty" koanf:"base"`
	ResumeFlag       string   `json:"resume_flag,omitempty" yaml:"resume_flag,omitempty" koanf:"resume_flag"`
	TaskFlag         string   `json:"task_flag,omitempty" yaml:"task_flag,omitempty" koanf:"task_flag"`
	TaskPosition     string   `json:"task_position,omitempty" yaml:"task_position,omitempty" koanf:"task_position"`
	SystemPromptFlag string   `json:"system_prompt_flag,omitempty" yaml:"system_prompt_flag,omitempty" koanf:"system_prompt_flag"`
}

// HarnessAuthMetadata is defined in pkg/api to avoid import cycles.
type HarnessAuthMetadata = api.HarnessAuthMetadata

type HarnessAuthTypeMetadata = api.HarnessAuthTypeMetadata

type HarnessAuthEnvRequirement = api.HarnessAuthEnvRequirement

type HarnessAuthFileRequirement = api.HarnessAuthFileRequirement

type HarnessAuthAutodetect = api.HarnessAuthAutodetect

// HarnessNoAuthConfig defines harness behavior when an agent starts without credentials.
type HarnessNoAuthConfig struct {
	Behavior string `json:"behavior,omitempty" yaml:"behavior,omitempty" koanf:"behavior"`
	Message  string `json:"message,omitempty" yaml:"message,omitempty" koanf:"message"`
	Command  string `json:"command,omitempty" yaml:"command,omitempty" koanf:"command"`
	// Env is read from the bundle's no-auth-env.yaml (NoAuthEnvSidecarFile),
	// not from config.yaml. It is added to the container env only when the
	// agent runs in no-auth mode; it never replaces env set by settings, the
	// agent or the hub, and keys reserved for scion are ignored (see
	// pkg/agent applyNoAuthEnv).
	Env map[string]string `json:"-" yaml:"-" koanf:"-"`
}

// HarnessMCPConfig is the declarative mapping that lets a harness's
// container-side provisioner translate the universal mcp_servers map into the
// harness's native MCP config without bespoke per-harness Python. Used by
// the scion_harness.apply_mcp_servers_simple helper. Harnesses whose native
// format does not fit the simple-merge pattern (e.g. OpenCode) leave this
// empty and translate themselves in provision.py.
type HarnessMCPConfig struct {
	// GlobalConfigFile is the agent-home-relative path to the file that holds
	// global-scope MCP entries (e.g. ".claude.json").
	GlobalConfigFile string `json:"global_config_file,omitempty" yaml:"global_config_file,omitempty" koanf:"global_config_file"`
	// GlobalConfigPath is the dotted JSON path inside GlobalConfigFile where
	// the per-name MCP map lives (e.g. "mcpServers").
	GlobalConfigPath string `json:"global_config_path,omitempty" yaml:"global_config_path,omitempty" koanf:"global_config_path"`
	// ProjectConfigFile and ProjectConfigPath are the same for project-scope
	// servers; the path may include "{workspace}" which is substituted with
	// the agent_workspace path.
	ProjectConfigFile string `json:"project_config_file,omitempty" yaml:"project_config_file,omitempty" koanf:"project_config_file"`
	ProjectConfigPath string `json:"project_config_path,omitempty" yaml:"project_config_path,omitempty" koanf:"project_config_path"`
	// TransportField is the field name in the native server object that holds
	// the transport identifier (e.g. "type" for Claude/Gemini).
	TransportField string `json:"transport_field,omitempty" yaml:"transport_field,omitempty" koanf:"transport_field"`
	// TransportMap maps universal transport values to the native value, e.g.
	//   stdio: stdio
	//   sse: sse
	//   streamable-http: streamable-http
	TransportMap map[string]string `json:"transport_map,omitempty" yaml:"transport_map,omitempty" koanf:"transport_map"`
}

// V1HarnessOverride defines a harness override entry in versioned settings.
// Uses snake_case tags, unlike the legacy HarnessOverride (which uses camelCase auth_selectedType).
type V1HarnessOverride struct {
	Image            string            `json:"image,omitempty" yaml:"image,omitempty" koanf:"image"`
	ImagePullPolicy  string            `json:"image_pull_policy,omitempty" yaml:"image_pull_policy,omitempty" koanf:"image_pull_policy"`
	User             string            `json:"user,omitempty" yaml:"user,omitempty" koanf:"user"`
	Env              map[string]string `json:"env,omitempty" yaml:"env,omitempty" koanf:"env"`
	Volumes          []api.VolumeMount `json:"volumes,omitempty" yaml:"volumes,omitempty" koanf:"volumes"`
	AuthSelectedType string            `json:"auth_selected_type,omitempty" yaml:"auth_selected_type,omitempty" koanf:"auth_selected_type"`
	Resources        *api.ResourceSpec `json:"resources,omitempty" yaml:"resources,omitempty" koanf:"resources"`
}

// V1ProfileConfig extends ProfileConfig with new fields for versioned settings.
type V1ProfileConfig struct {
	Runtime              string                       `json:"runtime" yaml:"runtime" koanf:"runtime"`
	DefaultTemplate      string                       `json:"default_template,omitempty" yaml:"default_template,omitempty" koanf:"default_template"`
	DefaultHarnessConfig string                       `json:"default_harness_config,omitempty" yaml:"default_harness_config,omitempty" koanf:"default_harness_config"`
	ImageRegistry        string                       `json:"image_registry,omitempty" yaml:"image_registry,omitempty" koanf:"image_registry"`
	ImageTag             string                       `json:"image_tag,omitempty" yaml:"image_tag,omitempty" koanf:"image_tag"`
	Volumes              []api.VolumeMount            `json:"volumes,omitempty" yaml:"volumes,omitempty" koanf:"volumes"`
	Resources            *api.ResourceSpec            `json:"resources,omitempty" yaml:"resources,omitempty" koanf:"resources"`
	HarnessOverrides     map[string]V1HarnessOverride `json:"harness_overrides,omitempty" yaml:"harness_overrides,omitempty" koanf:"harness_overrides"`
	Secrets              []api.RequiredSecret         `json:"secrets,omitempty" yaml:"secrets,omitempty" koanf:"secrets"`
	// SharedDirStorageClass and SharedDirSize are Kubernetes-only defaults
	// for shared-dir PVCs created by agents using this profile. They win
	// over the same keys on the profile's runtime entry and lose to a
	// template's or agent's kubernetes block. See ResolveSharedDirDefaults.
	SharedDirStorageClass string `json:"shared_dir_storage_class,omitempty" yaml:"shared_dir_storage_class,omitempty" koanf:"shared_dir_storage_class"`
	SharedDirSize         string `json:"shared_dir_size,omitempty" yaml:"shared_dir_size,omitempty" koanf:"shared_dir_size"`
	// SafeToEvict is the Kubernetes-only safe-to-evict default for agents
	// using this profile. It wins over the profile's runtime entry and
	// loses to a template's or agent's kubernetes.safeToEvict. Only false
	// has an effect. See ResolveSafeToEvict.
	SafeToEvict *bool `json:"safe_to_evict,omitempty" yaml:"safe_to_evict,omitempty" koanf:"safe_to_evict"`
	// NodeSelector, Tolerations and RuntimeClassName are Kubernetes-only
	// placement defaults for agents whose runtime choice used this profile.
	// They apply over the profile's runtime entry's values: selector keys
	// win per key, tolerations are combined, and the runtime class wins
	// when set. Read from the global settings only.
	NodeSelector     map[string]string   `json:"node_selector,omitempty" yaml:"node_selector,omitempty" koanf:"node_selector"`
	Tolerations      []api.K8sToleration `json:"tolerations,omitempty" yaml:"tolerations,omitempty" koanf:"tolerations"`
	RuntimeClassName string              `json:"runtime_class_name,omitempty" yaml:"runtime_class_name,omitempty" koanf:"runtime_class_name"`
	// CloneDepth is the git clone depth for agents using this profile:
	// "full" or a positive integer. A template's or agent's clone_depth
	// wins over it. Empty keeps the default shallow clone. See
	// ResolveCloneDepthWithSource.
	CloneDepth api.CloneDepth `json:"clone_depth,omitempty" yaml:"clone_depth,omitempty" koanf:"clone_depth"`
	// SparsePaths lists cone-mode git sparse-checkout directory paths for
	// clone-per-agent workspaces using this profile. A template's or agent's
	// sparse_paths wins over it. Empty keeps a full working tree. See
	// ResolveSparsePathsWithSource.
	SparsePaths []string `json:"sparse_paths,omitempty" yaml:"sparse_paths,omitempty" koanf:"sparse_paths"`
	// SharedDirStorageBackend, SharedDirStorageBackends, HomeStorageBackend
	// and HomeStorageLeaf are removed per-profile storage overrides
	// (design: no per-runtime storage overrides): server.project_storage places every agent's storage.
	// They still parse so that validation can reject them by name
	// (RemovedStorageOverrideErrors); nothing reads them.
	SharedDirStorageBackend  string            `json:"shared_dir_storage_backend,omitempty" yaml:"shared_dir_storage_backend,omitempty" koanf:"shared_dir_storage_backend"`
	SharedDirStorageBackends map[string]string `json:"shared_dir_storage_backends,omitempty" yaml:"shared_dir_storage_backends,omitempty" koanf:"shared_dir_storage_backends"`
	HomeStorageBackend       string            `json:"home_storage_backend,omitempty" yaml:"home_storage_backend,omitempty" koanf:"home_storage_backend"`
	HomeStorageLeaf          string            `json:"home_storage_leaf,omitempty" yaml:"home_storage_leaf,omitempty" koanf:"home_storage_leaf"`
	// KubernetesServiceAccountMappings overrides, per GSA email, the
	// runtime-level mapping of the same name for agents created under this
	// profile. See V1RuntimeConfig.KubernetesServiceAccountMappings and
	// VersionedSettings.ResolveKubernetesServiceAccountMapping for the
	// precedence and full contract.
	KubernetesServiceAccountMappings map[string]string `json:"kubernetes_service_account_mappings,omitempty" yaml:"kubernetes_service_account_mappings,omitempty" koanf:"kubernetes_service_account_mappings"`
	// KubernetesBlockServiceAccount overrides the runtime entry's value of
	// the same name for agents created under this profile. See
	// V1RuntimeConfig.KubernetesBlockServiceAccount.
	KubernetesBlockServiceAccount string `json:"kubernetes_block_service_account,omitempty" yaml:"kubernetes_block_service_account,omitempty" koanf:"kubernetes_block_service_account"`
	// SubstrateSourceTag is the Substrate-only default source_tag ("<tag>" or
	// "<atespace>/<tag>") for fresh actors started under this profile. Wins
	// over the runtime entry's substrate.source_tag and loses to a template or
	// agent config's substrate.source_tag or explicit StartOptions.SourceTag.
	SubstrateSourceTag string `json:"substrate_source_tag,omitempty" yaml:"substrate_source_tag,omitempty" koanf:"substrate_source_tag"`
}

// resolveEffectiveProjectPath resolves the effective project path for settings loading.
// Used by LoadVersionedSettings' layers (and so by LoadSettings and
// LoadEffectiveSettings).
// For git projects with split storage, this redirects to the external config dir
// so that settings are loaded from ~/.scion/project-configs/<slug>__<uuid>/.scion/.
func resolveEffectiveProjectPath(projectPath string) string {
	effectiveProjectPath := projectPath
	switch effectiveProjectPath {
	case "":
		if projectPath, ok := FindProjectRoot(); ok {
			effectiveProjectPath = projectPath
		}
	case "global", "home":
		effectiveProjectPath = ""
	}
	if effectiveProjectPath != "" {
		effectiveProjectPath = GetProjectConfigDir(effectiveProjectPath)
	}
	return effectiveProjectPath
}

// LoadVersionedSettings loads settings using Koanf into VersionedSettings.
// Provider priority:
// 1. Embedded defaults (YAML) with OS-specific runtime adjustment
// 2. Global settings file (~/.scion/settings.yaml or .json)
// 3. In-repo project settings file (.scion/settings.yaml or .json)
// 4. External project config settings (for git projects with split storage)
// 5. Environment variables (SCION_ prefix)
//
// A legacy-format file (no schema_version) is converted to the v1 shape at
// its own layer (loadLegacySettingsLayer), so every format loads through
// these layers; there is no separate legacy loader.
func LoadVersionedSettings(projectPath string) (*VersionedSettings, error) {
	vs, _, err := loadVersionedSettings(projectPath, versionedLoadOptions{withDefaults: true})
	return vs, err
}

// loadVersionedSettingsKoanf merges LoadVersionedSettings' layers into one
// koanf instance. withDefaults false leaves out layer 1 (the embedded
// defaults), so ProfileOrigins can tell settings that come from the files
// and environment from the built-in defaults with the same layer list.
func loadVersionedSettingsKoanf(projectPath string, withDefaults bool) (*koanf.Koanf, error) {
	res, err := loadVersionedLayers(projectPath, versionedLoadOptions{withDefaults: withDefaults})
	if err != nil {
		return nil, err
	}
	return res.k, nil
}

// loadVersionedLayers merges LoadVersionedSettings' layers into one koanf
// instance and returns it with what the load found on the way (see
// versionedLoadResult).
func loadVersionedLayers(projectPath string, opts versionedLoadOptions) (*versionedLoadResult, error) {
	k := koanf.New(".")
	res := &versionedLoadResult{k: k}
	legacy := &legacyLayerState{}
	// With trackSources, res.sources records the layer that set each key:
	// touched collects the keys each file sets, and setSource records them.
	var touched []string
	if opts.trackSources {
		res.sources = map[string]string{}
		legacy.touched = &touched
	}
	setSource := func(label string, keys []string) {
		if res.sources == nil {
			return
		}
		for _, key := range keys {
			res.sources[key] = label
		}
	}
	// fileLayer loads one settings file and records the keys it set as
	// coming from label and the file's path.
	fileLayer := func(label, dir string) (bool, error) {
		touched = touched[:0]
		// Only the project layer gates its settings file against a
		// symbolic link (loadSettingsFileConverting's projectTier).
		migrated, err := loadSettingsFileConverting(k, dir, legacy, label == "project")
		if err == nil {
			setSource(label+" "+GetSettingsPath(dir), touched)
		}
		return migrated, err
	}

	// 1. Load embedded defaults (YAML)
	if opts.withDefaults {
		if defaultData, err := GetDefaultSettingsDataYAML(); err == nil {
			_ = k.Load(rawbytes.Provider(defaultData), yaml.Parser())
			setSource("default", k.Keys())
		}
	}

	// 2. Load global settings (~/.scion/settings.yaml or .json)
	globalDir, _ := GetGlobalDir()
	var globalMigratedHub bool
	if globalDir != "" {
		var err error
		globalMigratedHub, err = fileLayer("global", globalDir)
		if err != nil {
			return nil, err
		}
	}
	// Captured once, right after the global layer loads: the precedence
	// check below always compares a project layer's newly migrated value
	// against the global value specifically, regardless of which layer
	// (in-repo or external) turns out to hold the project's own file — see
	// logHubProjectIDPrecedenceChange. A global value that was itself
	// migrated from hub.grove_id in this load is not a pre-existing
	// canonical value, so no precedence change is reported against it.
	globalHubProjectID := k.String(projectkeys.ConfigHubProjectIDKey)
	if globalMigratedHub {
		globalHubProjectID = ""
	}

	// 3. Load in-repo project settings (.scion/settings.yaml)
	effectiveProjectPath := resolveEffectiveProjectPath(projectPath)
	dropInheritedHubProjectID(k, projectPath, effectiveProjectPath, globalDir)
	if !k.Exists(projectkeys.ConfigHubProjectIDKey) {
		legacy.hubIDFromCamel = false
		delete(res.sources, projectkeys.ConfigHubProjectIDKey)
	}
	// A hub-managed workspace root without a .scion entry has no project
	// settings: its own settings file is workspace content.
	noProjectLayer := isHubWorkspaceRootWithoutScion(projectPath)
	// Project-tier settings files are deny-by-default: only the explicit
	// allow-list of top-level roots survives project layers. Snapshot every
	// non-allowed root from defaults+global now and restore them after steps
	// 3 and 4.
	projectGuard := guardProjectLayers(k, res.sources)
	var projectLayerDirs []string
	if projectPath != "" && projectPath != globalDir && !noProjectLayer {
		projectLayerDirs = append(projectLayerDirs, projectPath)
		migratedHub, err := fileLayer("project", projectPath)
		if err != nil {
			return nil, err
		}
		if migratedHub {
			logHubProjectIDPrecedenceChange(k, projectPath, globalHubProjectID)
		}
		warnIfInRepoHasGlobalKeys(projectPath, effectiveProjectPath)
	}

	// 4. Load external project config settings (overrides in-repo for split
	// storage). This is also where a plain (non-split-storage) project's own
	// settings.yaml is actually loaded when projectPath is "" and the
	// project is found via the current directory (resolveEffectiveProjectPath
	// -> FindProjectRoot): step 3 above never runs in that case, so the
	// precedence check must run here too, not only in step 3.
	if effectiveProjectPath != "" && effectiveProjectPath != globalDir && effectiveProjectPath != projectPath && !noProjectLayer {
		projectLayerDirs = append(projectLayerDirs, effectiveProjectPath)
		migratedHub, err := fileLayer("project", effectiveProjectPath)
		if err != nil {
			return nil, err
		}
		if migratedHub {
			logHubProjectIDPrecedenceChange(k, effectiveProjectPath, globalHubProjectID)
		}
	}

	if err := projectGuard.restore(k, res.sources, settingsHierarchySources(projectLayerDirs...)); err != nil {
		return nil, err
	}

	// The hub project ID of the settings files, before the environment
	// overlays it (for the precedence warning below).
	fileHubProjectID := k.String(projectkeys.ConfigHubProjectIDKey)
	res.fileHubProjectID = fileHubProjectID
	res.fileHubProjectIDFromCamel = legacy.hubIDFromCamel
	res.legacyWarnings = dedupeStrings(legacy.warnings)

	// Report keys of the settings files that no setting reads, before the
	// environment is loaded: SCION_* variables such as SCION_PROJECT or
	// SCION_CREATOR map to no setting and would be false positives.
	if opts.withDefaults {
		if unused, err := decodeCollectingUnused(k, settingsProbeStruct(true)); err == nil {
			warnUnusedKeysOnce("settings", settingsHierarchySources(globalDir, projectPath, effectiveProjectPath), unused)
		}
	}

	// 5. Load environment variables (SCION_ prefix)
	envNames := map[string]string{}
	ek := koanf.New(".")
	_ = ek.Load(env.ProviderWithValue("SCION_", ".", func(key, value string) (string, interface{}) {
		// An exported but empty variable is treated as unset, so it never
		// blanks a value from the settings files.
		if value == "" {
			return "", nil
		}
		// SCION_OTEL_INSECURE is applied below, inverted. Mapped here as
		// is, a value that is not a bool would stay on tls.enabled and
		// replace the configured value.
		if key == "SCION_OTEL_INSECURE" {
			return "", nil
		}
		if opts.ignoreEnvProjectID && (key == projectkeys.EnvProjectID || key == projectkeys.EnvHubProjectID) {
			return "", nil
		}
		if opts.skipEnv[key] {
			return "", nil
		}
		mapped := versionedEnvKeyMapper(key)
		if mapped != "" {
			envNames[mapped] = key
		}
		return mapped, value
	}), nil)
	_ = k.Merge(ek)
	for _, key := range ek.Keys() {
		if name, ok := envNames[key]; ok {
			setSource("env "+name, []string{key})
		}
	}
	splitKoanfListKeys(k, conduitV1EnvListKeys)
	// SCION_OTEL_INSECURE is a plaintext switch. Its value is the inverse of
	// telemetry.cloud.tls.enabled, so a key-only mapper cannot apply it.
	if raw, present := os.LookupEnv("SCION_OTEL_INSECURE"); present && raw != "" {
		if plaintext, err := strconv.ParseBool(raw); err != nil {
			warnUnparseableSettingOnce("SCION_OTEL_INSECURE",
				"settings: value does not parse; ignoring SCION_OTEL_INSECURE and using the configured telemetry.cloud.tls.enabled")
		} else {
			_ = k.Load(confmap.Provider(map[string]interface{}{"telemetry.cloud.tls.enabled": !plaintext}, "."), nil)
			setSource("env SCION_OTEL_INSECURE", []string{"telemetry.cloud.tls.enabled"})
		}
	}

	// For git projects, the project_id is stored in a project-id file inside the
	// .scion directory rather than in the settings file. Read it here so that
	// it overrides any hub.project_id inherited from global settings.
	//
	// SCION_HUB_PROJECT_ID (mapped to hub.project_id above) outranks both
	// the settings files and this file; a disagreement is logged once per
	// distinct pair of values. SCION_PROJECT_ID sets the top-level
	// project_id only and does not compete with them.
	hubEnv := envHubProjectID()
	if opts.ignoreEnvProjectID {
		hubEnv = ""
	}
	if hubEnv != "" {
		res.hubEnvProjectID = hubEnv
		warnProjectIDOverride(projectkeys.EnvHubProjectID, hubEnv, projectkeys.ConfigHubProjectIDKey, fileHubProjectID)
	}
	if projectPath != "" {
		globalDir, _ := GetGlobalDir()
		if projectPath != globalDir {
			if projectID, err := ReadProjectID(projectPath); err == nil && projectID != "" {
				if hubEnv != "" {
					warnProjectIDOverride(projectkeys.EnvHubProjectID, hubEnv, projectIDFileSource(projectPath), projectID)
				} else {
					res.idFileProjectID = projectID
					_ = k.Load(confmap.Provider(map[string]interface{}{
						projectkeys.ConfigHubProjectIDKey: projectID,
					}, "."), nil)
					setSource("project-id file "+projectIDFileSource(projectPath), []string{projectkeys.ConfigHubProjectIDKey})
				}
			}
		}
	}

	return res, nil
}

// warnUnknownLocalExperiments logs, once per name and process, each
// local_experiments entry that is not a registered experiment. Unknown names
// are never an error.
func warnUnknownLocalExperiments(names []string) {
	reg := experiments.Default()
	for _, n := range names {
		if _, ok := reg.Lookup(n); ok {
			continue
		}
		warnUnparseableSettingOnce("local_experiments."+n, "settings: local_experiments names an unknown experiment; ignoring it")
	}
}

// unmarshalVersionedSettings decodes k into settings after normalizing
// every profiles.NAME.clone_depth value with api.CloneDepthFromValue. The
// koanf decoder is weakly typed and would turn clone_depth: true into "1";
// normalizing first gives the settings loader the same value the schema
// validator and the template loader see (true stays "true", 5.0 is "5").
// A clone_depth value that cannot be normalized (a list, for example) is
// dropped with a warning, so the profile falls back to the default depth.
func unmarshalVersionedSettings(k *koanf.Koanf, settings *VersionedSettings) error {
	normalized := map[string]interface{}{}
	for _, key := range k.Keys() {
		parts := strings.Split(key, ".")
		if len(parts) != 3 || parts[0] != "profiles" || parts[2] != "clone_depth" {
			continue
		}
		cd, err := api.CloneDepthFromValue(k.Get(key))
		if err != nil {
			warnUnparseableSetting(key)
			k.Delete(key)
			continue
		}
		normalized[key] = string(cd)
	}
	if len(normalized) > 0 {
		if err := k.Load(confmap.Provider(normalized, "."), nil); err != nil {
			return err
		}
	}
	err := decodeSettings(k, settings, nil)
	if err != nil {
		err = unmarshalSkippingBadSettings(k, settings)
	}
	if err == nil {
		applyHarnessConfigMapAuthTypeDefaults(settings.HarnessConfigs)
		warnUnknownLocalExperiments(settings.LocalExperiments)
	}
	return err
}

// unmarshalSkippingBadSettings handles a decode failure in
// unmarshalVersionedSettings. One value that does not parse (for example
// SCION_SERVER_BROKER_PORT=abc) must not discard the whole settings struct:
// callers skip the entire section on error, which silently turns off hub
// features. Each key whose value does not decode on its own is reset to its
// embedded default, or dropped when there is none, with a warning that names
// the key. The value is never logged, since it may be a secret. The rest of
// the settings then decode as usual.
func unmarshalSkippingBadSettings(k *koanf.Koanf, settings *VersionedSettings) error {
	bad := undecodableSettingsKeys(k)
	if len(bad) == 0 {
		// The failure is not tied to a single key. The decoder's error
		// quotes the offending value, so it is not returned as is.
		return errSettingsDoNotDecode
	}

	defaults := koanf.New(".")
	if data, err := GetDefaultSettingsDataYAML(); err == nil {
		_ = defaults.Load(rawbytes.Provider(data), yaml.Parser())
	}
	for _, key := range bad {
		warnUnparseableSetting(key)
		// Delete resolves key through koanf's own key parts, so it removes
		// exactly the entry the probe found. Set splits key on ".", which
		// is safe here: the embedded defaults have no map keys with a dot,
		// so a key with a dot inside one part never exists in defaults.
		k.Delete(key)
		if defaults.Exists(key) {
			if err := k.Set(key, defaults.Get(key)); err != nil {
				return err
			}
		}
	}

	// The failed attempt may have partly filled settings. Decode again into
	// the same empty maps both callers start from.
	*settings = VersionedSettings{
		Runtimes:       make(map[string]V1RuntimeConfig),
		HarnessConfigs: make(map[string]HarnessConfigEntry),
		Profiles:       make(map[string]V1ProfileConfig),
	}
	if err := decodeSettings(k, settings, nil); err != nil {
		return errSettingsDoNotDecode
	}
	return nil
}

// errSettingsDoNotDecode reports a decode failure that no single setting
// explains. It names no values, since callers log it.
var errSettingsDoNotDecode = errors.New("settings: values do not decode into the settings structure")

// warnedUnparseableSettings records the settings keys already warned about
// in this process. Settings are loaded several times per CLI invocation and
// hub startup, so one bad value would otherwise be reported once per load.
var warnedUnparseableSettings sync.Map

// resetWarnedUnparseableSettingsCache clears the unparseable-setting warning
// dedup cache. Tests that assert whether this warning fires must call this
// first, so that an earlier test in the same process cannot suppress it.
func resetWarnedUnparseableSettingsCache() {
	warnedUnparseableSettings.Clear()
}

// warnUnparseableSetting logs, once per process, that the setting named by
// key has a value that does not parse and is ignored, so the field falls
// back to its embedded default or to unset. The value itself is never
// logged, since it may be a secret.
func warnUnparseableSetting(key string) {
	warnUnparseableSettingOnce(key, "settings: value does not parse; ignoring it and using the default for this setting")
}

// warnUnparseableSettingOnce logs msg with key the first time key is
// reported in this process.
func warnUnparseableSettingOnce(key, msg string) {
	if _, seen := warnedUnparseableSettings.LoadOrStore(key, struct{}{}); seen {
		return
	}
	slog.Warn(msg, "key", key)
}

// undecodableSettingsKeys returns the keys of k whose value fails to decode
// into VersionedSettings when decoded alone. Each probe is built from
// koanf's own key parts, not by splitting the flat key on ".", so a map
// entry whose key contains a dot (a service account email, for example)
// keeps its real shape.
func undecodableSettingsKeys(k *koanf.Koanf) []string {
	keyMap := k.KeyMap()
	var bad []string
	for _, key := range k.Keys() {
		parts, ok := keyMap[key]
		if !ok || len(parts) == 0 {
			continue // Every key from k.Keys() is in KeyMap; never re-split on ".".
		}
		nested := map[string]interface{}{parts[len(parts)-1]: k.Get(key)}
		for i := len(parts) - 2; i >= 0; i-- {
			nested = map[string]interface{}{parts[i]: nested}
		}
		probe := koanf.New(".")
		// An empty delimiter loads nested as is, with no unflattening.
		if err := probe.Load(confmap.Provider(nested, ""), nil); err != nil {
			bad = append(bad, key)
			continue
		}
		if err := decodeSettings(probe, &VersionedSettings{}, nil); err != nil {
			bad = append(bad, key)
		}
	}
	return bad
}

// settingsExcludedEnvVars lists SCION_* variables that are never settings
// overrides: they are consumed directly by another subsystem, and their
// generic mapped key happens to collide with a struct-typed settings field.
// Both the versioned and legacy env key mappers drop them via this list so
// that koanf's Unmarshal never fails just because one of them is present in
// the process environment.
//
// SCION_HUB is the exception to "consumed by another subsystem": nothing in
// scion reads a bare SCION_HUB, but left mapped it lands on the top-level
// key "hub" as a string and collides with the struct-typed hub settings.
// Hub settings come from the SCION_HUB_* variables (e.g.
// SCION_HUB_ENDPOINT), which are unaffected.
//
// SCION_HUB_PROFILE and SCION_HUB_RUN select a CLI target-hub profile and
// its run label (pkg/hubprofile, ptone/scion#4240). The CLI reads them
// directly; left mapped they would land on hub.profile and hub.run, which
// are not settings.
//
// SCION_IMAGE_REGISTRY is the node env layer of image_registry, which beats
// every settings value (ptone/scion#3916). Folded into the top-level
// image_registry it would rank below a profile value and could be written
// back into a settings file, so it is read only by ImageRegistryFromEnv.
// SCION_IMAGE_TAG is the env layer of image_tag, excluded for the same
// reason and read only by ImageTagFromEnv.
var settingsExcludedEnvVars = []string{
	"SCION_AUTO_EXPOSE_PORTS",
	"SCION_AUTO_EXPOSE_PORTS_LIST",
	"SCION_HUB",
	"SCION_HUB_PROFILE",
	"SCION_HUB_RUN",
	EnvImageRegistry,
	EnvImageTag,
	EnvImageDigestsFile,
}

// isSettingsExcludedEnv reports whether name is in settingsExcludedEnvVars.
func isSettingsExcludedEnv(name string) bool {
	for _, e := range settingsExcludedEnvVars {
		if e == name {
			return true
		}
	}
	return false
}

// agentContainerEnvVars lists SCION_* variables the runtime sets inside an
// agent container for sciontool and the harness: SCION_RUNTIME (for example
// substrate) and SCION_WORKSPACE_PATH (the workspace mount). Left mapped,
// they would land on the runtime and workspace_path settings of a CLI or
// broker started in that container. Inside a hub-managed agent
// (IsHubManagedAgent) versionedEnvKeyMapper drops them; outside one they
// map as before.
var agentContainerEnvVars = []string{
	"SCION_RUNTIME",
	"SCION_WORKSPACE_PATH",
}

// isAgentContainerEnv reports whether name is in agentContainerEnvVars and
// this process runs inside a hub-managed agent container.
func isAgentContainerEnv(name string) bool {
	for _, e := range agentContainerEnvVars {
		if e == name {
			return IsHubManagedAgent()
		}
	}
	return false
}

// versionedEnvKeyMapper maps SCION_* environment variables to versioned settings keys.
// All keys are snake_case so no camelCase conversion is needed.
func versionedEnvKeyMapper(s string) string {
	if mapped, ok := projectkeys.EnvProjectIDConfigKey(s, false); ok {
		return mapped
	}
	if isAgentContainerEnv(s) {
		// See agentContainerEnvVars: set by the runtime inside an agent
		// container, never a settings override there. Only this mapper
		// drops them; the process env and their direct readers are
		// unchanged.
		return ""
	}
	if isSettingsExcludedEnv(s) {
		// See settingsExcludedEnvVars for every excluded name and the reason.
		// SCION_AUTO_EXPOSE_PORTS and SCION_AUTO_EXPOSE_PORTS_LIST are
		// consumed directly by sciontool's auto-expose scanner
		// (pkg/sciontool/autoexpose), not read as settings overrides. Left
		// mapped, the bare key "auto_expose_ports" collides with the
		// struct-typed AutoExposePorts field and makes koanf's Unmarshal
		// fail outright whenever the process happens to have that variable
		// set (e.g. a broker started inside an agent container, which the
		// hub sets it in). Returning "" makes the env provider drop the
		// variable entirely, the same idiom used below for a removed
		// legacy env var and by the env callback for an empty value.
		return ""
	}
	if isRemovedLegacyEnv(s) {
		// SCION_HUB_GROVE_ID is no longer read, not even via the generic
		// "hub_" mapping below, which would otherwise land on the
		// unrecognised key hub.grove_id. Returning "" makes the env
		// provider drop the variable entirely, the same idiom the env
		// callback uses for an empty value. WarnRemovedLegacyEnv reports
		// it separately.
		return ""
	}
	key := strings.ToLower(strings.TrimPrefix(s, "SCION_"))

	// Handle nested hub keys (single level: hub.endpoint, hub.project_id, etc.)
	if strings.HasPrefix(key, "hub_") {
		return "hub." + strings.TrimPrefix(key, "hub_")
	}
	// Handle nested cli keys (single level: cli.autohelp, cli.interactive_disabled)
	if strings.HasPrefix(key, "cli_") {
		return "cli." + strings.TrimPrefix(key, "cli_")
	}
	// Server keys go through the env mapping table (server_env_table.go).
	if strings.HasPrefix(key, "server_") {
		return serverEnvToVersionedKey(s)
	}
	// Handle nested telemetry keys — deep nesting with compound field names
	if strings.HasPrefix(key, "telemetry_") {
		rest := strings.TrimPrefix(key, "telemetry_")
		return "telemetry." + mapTelemetryEnvKey(rest)
	}
	// Handle SCION_OTEL_* → telemetry.cloud.* mappings
	if strings.HasPrefix(key, "otel_") {
		return mapOtelEnvKey(strings.TrimPrefix(key, "otel_"))
	}

	return key
}

// conduitV1EnvListKeys are the v1 keys of the conduit list settings whose
// env vars hold comma-separated lists.
var conduitV1EnvListKeys = []string{
	"server.hub.conduit.peer_service_accounts",
	"server.hub.conduit.tcp_allowed_ports",
	"server.hub.conduit.deny_ports",
}

// serverEnvToVersionedKey maps a Layer-0 SCION_SERVER_* name to its
// VersionedSettings key through the env mapping table: a canonical name or an
// alias of a Layer-0 server setting lands on the setting's path. Layer-1
// operational settings are skipped (SCION_SERVER_* cannot set Layer-1 keys).
// A name the table does not hold resolves against V1ServerConfig by koanf tag
// (serverEnvResidue), else to server. plus its lower-case segments joined with
// ".", and is likewise dropped if it resolves to a Layer-1 path.
func serverEnvToVersionedKey(name string) string {
	if isServerEnvInert(name) {
		return ""
	}
	if e, _, ok := lookupServerEnv(name); ok {
		if isLayer1KeyForServerEnv(e.Path) {
			return ""
		}
		if !strings.HasPrefix(e.Path, "server.") {
			return ""
		}
		if e, ok := resolveServerEnv(name, false); ok {
			return e.Path
		}
		return "" // an alias the canonical name (or an earlier alias) overrides
	}
	if directServerEnvNames[strings.ToUpper(name)] {
		return "" // read directly with os.Getenv
	}
	if _, ok := lookupLayer1SeedExcludedEnv(strings.ToUpper(name)); ok {
		return ""
	}
	rest := strings.ToLower(name[len(serverEnvPrefix):])
	path := settingsEnvResidue(strings.Split(rest, "_"), true, false)
	if isLayer1KeyForServerEnv(path) {
		return ""
	}
	return path
}

// knownTelemetryCompoundFields lists multi-word snake_case field names used in telemetry config.
// Sorted longest-first so longer matches take priority.
var knownTelemetryCompoundFields = []string{
	"insecure_skip_verify",
	"respect_debug_mode",
	"report_interval",
	"cloud_logging",
	"max_size",
}

// telemetrySectionNames are sub-sections within the telemetry config tree.
var telemetrySectionNames = map[string]bool{
	"cloud": true, "logs": true, "hub": true, "local": true, "filter": true,
	"tls": true, "batch": true, "events": true, "attributes": true, "sampling": true,
}

// mapTelemetryEnvKey maps the portion after "telemetry_" to a dotted path.
// Examples:
//
//	"enabled" -> "enabled"
//	"cloud_enabled" -> "cloud.enabled"
//	"cloud_tls_insecure_skip_verify" -> "cloud.tls.insecure_skip_verify"
//	"filter_respect_debug_mode" -> "filter.respect_debug_mode"
//	"hub_report_interval" -> "hub.report_interval"
func mapTelemetryEnvKey(key string) string {
	if key == "" {
		return ""
	}

	// Check if the entire key is a known compound field
	for _, compound := range knownTelemetryCompoundFields {
		if key == compound {
			return key
		}
	}

	// Try splitting at underscores
	for i := 0; i < len(key); i++ {
		if key[i] == '_' {
			prefix := key[:i]
			rest := key[i+1:]

			// Check if the rest starts with a known compound field
			for _, compound := range knownTelemetryCompoundFields {
				if strings.HasPrefix(rest, compound) {
					if len(rest) == len(compound) {
						return prefix + "." + compound
					}
					if rest[len(compound)] == '_' {
						return prefix + "." + compound + "." + mapTelemetryEnvKey(rest[len(compound)+1:])
					}
				}
			}

			// If prefix is a known section, recurse on the rest
			if telemetrySectionNames[prefix] {
				return prefix + "." + mapTelemetryEnvKey(rest)
			}
		}
	}

	return key
}

// mapOtelEnvKey maps OTEL_* env keys to telemetry.cloud.* settings paths.
// Examples:
//
//	"endpoint" -> "telemetry.cloud.endpoint"
//	"protocol" -> "telemetry.cloud.protocol"
//	"headers" -> "telemetry.cloud.headers"
//	"insecure" -> "telemetry.cloud.tls.enabled" (value inverted after env load)
//	"skip_tls_verify" -> "telemetry.cloud.tls.insecure_skip_verify"
//	"ca_file" -> "telemetry.cloud.tls.ca_file"
//	"cert_file" -> "telemetry.cloud.tls.cert_file"
//	"key_file" -> "telemetry.cloud.tls.key_file"
//	"log_endpoint" -> "telemetry.cloud.logs.endpoint" (and log_protocol,
//	log_headers, log_insecure)
func mapOtelEnvKey(key string) string {
	switch key {
	case "endpoint":
		return "telemetry.cloud.endpoint"
	case "protocol":
		return "telemetry.cloud.protocol"
	case "headers":
		return "telemetry.cloud.headers"
	case "insecure":
		return "telemetry.cloud.tls.enabled"
	case "skip_tls_verify":
		return "telemetry.cloud.tls.insecure_skip_verify"
	case "ca_file":
		return "telemetry.cloud.tls.ca_file"
	case "cert_file":
		return "telemetry.cloud.tls.cert_file"
	case "key_file":
		return "telemetry.cloud.tls.key_file"
	case "log_endpoint", "log_protocol", "log_headers", "log_insecure":
		// The log-only destination (SCION_OTEL_LOG_*).
		return "telemetry.cloud.logs." + strings.TrimPrefix(key, "log_")
	default:
		return "telemetry.cloud." + key
	}
}

// ConvertV1ServerToGlobalConfig maps a V1ServerConfig (snake_case) to a GlobalConfig (camelCase).
// This allows server/broker commands to continue operating on GlobalConfig internally
// while loading from the versioned settings.yaml format.
func ConvertV1ServerToGlobalConfig(v1 *V1ServerConfig) *GlobalConfig {
	if v1 == nil {
		gc := DefaultGlobalConfig()
		return &gc
	}

	gc := DefaultGlobalConfig()

	// Mode
	if v1.Mode != "" {
		gc.Mode = v1.Mode
	}

	// Top-level fields
	if v1.LogLevel != "" {
		gc.LogLevel = v1.LogLevel
	}
	if v1.KeyringFile != "" {
		gc.KeyringFile = v1.KeyringFile
	}
	if v1.KeyringFileAllowWorldReadable {
		gc.KeyringFileAllowWorldReadable = true
	}
	if v1.TrustedProxies != nil {
		gc.TrustedProxies = append([]string(nil), (*v1.TrustedProxies)...)
		gc.TrustedProxiesSet = true
	}

	// Hub server config
	if v1.Hub != nil {
		if v1.Hub.Port != 0 {
			gc.Hub.Port = v1.Hub.Port
		}
		if v1.Hub.Host != "" {
			gc.Hub.Host = v1.Hub.Host
		}
		if v1.Hub.HubID != "" {
			gc.Hub.HubID = v1.Hub.HubID
		}
		if v1.Hub.HubName != "" {
			gc.Hub.HubName = v1.Hub.HubName
		}
		if v1.Hub.PublicURL != "" {
			gc.Hub.Endpoint = v1.Hub.PublicURL
		}
		if v1.Hub.ContentURL != "" {
			gc.Hub.ContentURL = v1.Hub.ContentURL
		}
		if v1.Hub.ContentURLAllowSameSite != nil {
			gc.Hub.ContentURLAllowSameSite = *v1.Hub.ContentURLAllowSameSite
		}
		if v1.Hub.AgentEndpoint != "" {
			gc.Hub.AgentEndpoint = v1.Hub.AgentEndpoint
		}
		if v1.Hub.InternalURL != "" {
			gc.Hub.InternalURL = v1.Hub.InternalURL
		}
		if v1.Hub.PublicIngress != nil {
			gc.Hub.PublicIngress.URL = v1.Hub.PublicIngress.URL
			if len(v1.Hub.PublicIngress.DisabledCategories) > 0 {
				gc.Hub.PublicIngress.DisabledCategories = append([]string(nil), v1.Hub.PublicIngress.DisabledCategories...)
			}
		}
		if v1.Hub.MonitoringDashboardURL != "" {
			gc.Hub.MonitoringDashboardURL = v1.Hub.MonitoringDashboardURL
		}
		if v1.Hub.HubClass != "" {
			gc.Hub.HubClass = v1.Hub.HubClass
		}
		if v1.Hub.HA {
			gc.Hub.HA = true
		}
		if v1.Hub.GCPProjectID != "" {
			gc.Hub.GCPProjectID = v1.Hub.GCPProjectID
		}
		if v1.Hub.GCPAmbientIdentity != nil {
			v := *v1.Hub.GCPAmbientIdentity
			gc.Hub.GCPAmbientIdentity = &v
		}
		if v1.Hub.TestIdentities != nil {
			ti := &TestIdentitiesConfig{
				AdminWebSessions:        v1.Hub.TestIdentities.AdminWebSessions,
				OfflineAdminDelegations: v1.Hub.TestIdentities.OfflineAdminDelegations,
			}
			for _, e := range v1.Hub.TestIdentities.WorkloadIssuers {
				ti.WorkloadIssuers = append(ti.WorkloadIssuers, TestIdentityWorkloadIssuer(e))
			}
			gc.Hub.TestIdentities = ti
		}
		if v1.Hub.ReadTimeout != "" {
			if d, err := time.ParseDuration(v1.Hub.ReadTimeout); err == nil {
				gc.Hub.ReadTimeout = d
			}
		}
		if v1.Hub.WriteTimeout != "" {
			if d, err := time.ParseDuration(v1.Hub.WriteTimeout); err == nil {
				gc.Hub.WriteTimeout = d
			}
		}
		if v1.Hub.CORS != nil {
			gc.Hub.CORSEnabled = v1.Hub.CORS.Enabled
			if v1.Hub.CORS.AllowedOrigins != nil {
				gc.Hub.CORSAllowedOrigins = v1.Hub.CORS.AllowedOrigins
			}
			if v1.Hub.CORS.AllowedMethods != nil {
				gc.Hub.CORSAllowedMethods = v1.Hub.CORS.AllowedMethods
			}
			if v1.Hub.CORS.AllowedHeaders != nil {
				gc.Hub.CORSAllowedHeaders = v1.Hub.CORS.AllowedHeaders
			}
			if v1.Hub.CORS.MaxAge != 0 {
				gc.Hub.CORSMaxAge = v1.Hub.CORS.MaxAge
			}
		}
		if v1.Hub.AdminEmails != nil {
			gc.Hub.AdminEmails = v1.Hub.AdminEmails
		}
		if v1.Hub.AllowedImportSources != nil {
			gc.Hub.AllowedImportSources = v1.Hub.AllowedImportSources
		}
		if v1.Hub.AllowedCloneHosts != nil {
			gc.Hub.AllowedCloneHosts = v1.Hub.AllowedCloneHosts
		}
		if v1.Hub.ImportFetchMaxConcurrent != nil && *v1.Hub.ImportFetchMaxConcurrent > 0 {
			gc.Hub.ImportFetchMaxConcurrent = *v1.Hub.ImportFetchMaxConcurrent
		}
		if len(v1.Hub.Experiments) > 0 {
			gc.Hub.Experiments = maps.Clone(v1.Hub.Experiments)
		}
		if v1.Hub.SoftDeleteRetention != "" {
			if d, err := time.ParseDuration(v1.Hub.SoftDeleteRetention); err == nil {
				gc.Hub.SoftDeleteRetention = d
			}
		}
		if v1.Hub.SoftDeleteRetainFiles != nil {
			gc.Hub.SoftDeleteRetainFiles = *v1.Hub.SoftDeleteRetainFiles
		}
		if v1.Hub.AuditRetentionDays != nil {
			v := *v1.Hub.AuditRetentionDays
			gc.Hub.AuditRetentionDays = &v
		}
		if v1.Hub.Chat != nil && v1.Hub.Chat.Search != nil {
			cs := v1.Hub.Chat.Search
			gc.Hub.Chat.Search.Timeout = cs.Timeout
			if cs.MaxConcurrent != nil && *cs.MaxConcurrent > 0 {
				gc.Hub.Chat.Search.MaxConcurrent = *cs.MaxConcurrent
			}
		}
		if u := v1.Hub.Uploads; u != nil {
			up := HubUploadsConfig{
				MaxAttachmentSize:    u.MaxAttachmentSize,
				MaxWorkspaceFileSize: u.MaxWorkspaceFileSize,
				SessionIdleTTL:       u.SessionIdleTTL,
				SessionMaxLifetime:   u.SessionMaxLifetime,
			}
			if u.ChunkBytes != nil {
				up.ChunkBytes = *u.ChunkBytes
			}
			if u.MaxSessionsPerUser != nil {
				up.MaxSessionsPerUser = *u.MaxSessionsPerUser
			}
			if u.MaxPendingBytesPerUser != nil {
				up.MaxPendingBytesPerUser = *u.MaxPendingBytesPerUser
			}
			if u.MaxPendingBytesHub != nil {
				up.MaxPendingBytesHub = *u.MaxPendingBytesHub
			}
			gc.Hub.Uploads = up
		}
		if rl := v1.Hub.APIRateLimits; rl != nil {
			var cfg HubAPIRateLimitsConfig
			if rl.HubRequestsPerMinute != nil {
				cfg.HubRequestsPerMinute = *rl.HubRequestsPerMinute
			}
			if rl.HubBurst != nil {
				cfg.HubBurst = *rl.HubBurst
			}
			if rl.DefaultProjectRequestsPerMinute != nil {
				cfg.DefaultProjectRequestsPerMinute = *rl.DefaultProjectRequestsPerMinute
			}
			if rl.DefaultProjectBurst != nil {
				cfg.DefaultProjectBurst = *rl.DefaultProjectBurst
			}
			if rl.MaxProjectRequestsPerMinute != nil {
				cfg.MaxProjectRequestsPerMinute = *rl.MaxProjectRequestsPerMinute
			}
			gc.Hub.APIRateLimits = cfg
		}
		if v1.Hub.GCPIAMCheckMode != "" {
			gc.Hub.GCPIAMCheckMode = v1.Hub.GCPIAMCheckMode
		}
		if v1.Hub.GCPIAMDenyUnknownPolicy != "" {
			gc.Hub.GCPIAMDenyUnknownPolicy = v1.Hub.GCPIAMDenyUnknownPolicy
		}
		if v1.Hub.AutoSuspendStalled != nil {
			gc.Hub.AutoSuspendStalled = *v1.Hub.AutoSuspendStalled
		}
		if v1.Hub.StalledThreshold != "" {
			if d, err := time.ParseDuration(v1.Hub.StalledThreshold); err == nil {
				gc.Hub.StalledThreshold = d
			}
		}
		if v1.Hub.AutoSuspendIdle != nil {
			gc.Hub.AutoSuspendIdle = *v1.Hub.AutoSuspendIdle
		}
		if v1.Hub.IdleSuspendAfter != "" {
			if d, err := time.ParseDuration(v1.Hub.IdleSuspendAfter); err == nil {
				gc.Hub.IdleSuspendAfter = d
			}
		}
		if v1.Hub.BackgroundLivenessCapLocal != "" {
			if d, err := time.ParseDuration(v1.Hub.BackgroundLivenessCapLocal); err == nil && d >= 0 {
				gc.Hub.BackgroundLivenessCapLocal = &d
			}
		}
		if v1.Hub.BackgroundLivenessCapReserved != "" {
			if d, err := time.ParseDuration(v1.Hub.BackgroundLivenessCapReserved); err == nil && d >= 0 {
				gc.Hub.BackgroundLivenessCapReserved = &d
			}
		}
		if v1.Hub.PerfTrace != nil {
			gc.Hub.PerfTrace = *v1.Hub.PerfTrace
		}
		if v1.Hub.CSPReportRawSamples != nil {
			gc.Hub.CSPReportRawSamples = *v1.Hub.CSPReportRawSamples
		}
		if v1.Hub.MembershipSweepReportOnly != nil {
			gc.Hub.MembershipSweepReportOnly = *v1.Hub.MembershipSweepReportOnly
		}
		if v1.Hub.LaunchTimeout != "" {
			if d, err := time.ParseDuration(v1.Hub.LaunchTimeout); err == nil {
				gc.Hub.LaunchTimeout = d
			}
		}
		if v1.Hub.LaunchKeepaliveSeconds != nil {
			gc.Hub.LaunchKeepaliveSeconds = *v1.Hub.LaunchKeepaliveSeconds
		}
		if v1.Hub.MissingAgentGrace != "" {
			if d, err := time.ParseDuration(v1.Hub.MissingAgentGrace); err == nil {
				gc.Hub.MissingAgentGrace = d
			}
		}
		if v1.Hub.MessageReadyHold != "" {
			if d, err := time.ParseDuration(v1.Hub.MessageReadyHold); err != nil {
				slog.Warn("ignoring invalid server.hub.message_ready_hold duration",
					"value", v1.Hub.MessageReadyHold, "error", err)
			} else {
				gc.Hub.MessageReadyHold = d
			}
		}
		for _, f := range []struct {
			v   string
			dst *time.Duration
		}{
			{v1.Hub.StartClaimLeaseTTL, &gc.Hub.StartClaimLeaseTTL},
			{v1.Hub.StartMaxDuration, &gc.Hub.StartMaxDuration},
			{v1.Hub.StartUnconfirmedHold, &gc.Hub.StartUnconfirmedHold},
			{v1.Hub.StartCreateUnconfirmedHold, &gc.Hub.StartCreateUnconfirmedHold},
		} {
			if f.v == "" {
				continue
			}
			if d, err := time.ParseDuration(f.v); err == nil {
				*f.dst = d
			}
		}
		if v1.Hub.DisableLegacyStorageFallback != nil {
			gc.Hub.DisableLegacyStorageFallback = *v1.Hub.DisableLegacyStorageFallback
		}
		if c := v1.Hub.Conduit; c != nil {
			gc.Hub.Conduit = HubConduitConfig{
				GrantKeyActivation:         c.GrantKeyActivation,
				TCPAllowedPorts:            append([]int(nil), c.TCPAllowedPorts...),
				DisableSSH:                 c.DisableSSH,
				DenyPorts:                  append([]int(nil), c.DenyPorts...),
				DisableSSHSocketForwarding: c.DisableSSHSocketForwarding,
				InternalListen:             c.InternalListen,
				InternalAdvertise:          c.InternalAdvertise,
				PeerAuth:                   c.PeerAuth,
				PeerServiceAccounts:        append([]string(nil), c.PeerServiceAccounts...),
				PeerAudience:               c.PeerAudience,
				ReconnectWindow:            c.ReconnectWindow,
				InstanceID:                 c.InstanceID,
				AuthzRecheckInterval:       c.AuthzRecheckInterval,
				LifetimeCap:                c.LifetimeCap,
				ShutdownGrace:              c.ShutdownGrace,
				ShutdownLameDuck:           c.ShutdownLameDuck,
				ProxySessionMaxAge:         c.ProxySessionMaxAge,
				RelayMode:                  c.RelayMode,
				Ingress:                    c.Ingress,
				TargetStreamDeadlines:      c.TargetStreamDeadlines,
				PeerSecret:                 c.PeerSecret,
				InternalTLSCertFile:        c.InternalTLSCertFile,
				InternalTLSKeyFile:         c.InternalTLSKeyFile,
				InternalTLSCAFile:          c.InternalTLSCAFile,
				InternalTLSServerName:      c.InternalTLSServerName,
				PeerKeyFile:                c.PeerKeyFile,
				Peers:                      conduitPeersFromV1(c.Peers),
			}
			if m := c.StreamAuthzMax; m != nil {
				gc.Hub.Conduit.StreamAuthzMax = HubConduitStreamAuthzMax{User: m.User, Broker: m.Broker, Agent: m.Agent}
			}
		}
		if p := v1.Hub.PortProxy; p != nil {
			gc.Hub.PortProxy = HubPortProxyConfig{ResponseHeaderTimeout: p.ResponseHeaderTimeout, ViewTTL: p.ViewTTL}
		}
		if c := v1.Hub.SSE; c != nil {
			gc.Hub.SSE = HubSSEConfig{
				MaxConnectionAge:  c.MaxConnectionAge,
				HeartbeatInterval: c.HeartbeatInterval,
				MaxStreamsPerUser: c.MaxStreamsPerUser,
			}
		}
		gc.Hub.PlatformRequestTimeout = v1.Hub.PlatformRequestTimeout
		if o := v1.Hub.Observability; o != nil {
			gc.Hub.Observability = HubObservabilityConfig{
				MetricsEnabled: copyBoolPtr(o.MetricsEnabled),
				TracingEnabled: copyBoolPtr(o.TracingEnabled),
			}
		}
		if so := v1.Hub.SystemOne; so != nil {
			gc.Hub.SystemOne = HubSystemOneConfig{
				MaxEvalTime:   so.MaxEvalTime,
				AdmissionWait: so.AdmissionWait,
				SecretNames:   cloneStringSliceMap(so.SecretNames),
			}
			if so.MaxInFlightPerProject != nil {
				n := *so.MaxInFlightPerProject
				gc.Hub.SystemOne.MaxInFlightPerProject = &n
			}
		}
		if b := v1.Hub.Branding; b != nil {
			gc.Hub.Branding = b.CloneValue()
		}
		if sc := v1.Hub.Schedules; sc != nil {
			gc.Hub.Schedules = HubSchedulesConfig{MinInterval: sc.MinInterval}
			if sc.MaxActivePerProject != nil {
				n := *sc.MaxActivePerProject
				gc.Hub.Schedules.MaxActivePerProject = &n
			}
		}
		if pb := v1.Hub.ProjectBundles; pb != nil {
			gc.Hub.ProjectBundles = HubProjectBundlesConfig{
				MaxCompressedBytes:        pb.MaxCompressedBytes,
				MaxUnpackedBytes:          pb.MaxUnpackedBytes,
				MaxFiles:                  pb.MaxFiles,
				MaxPathBytes:              pb.MaxPathBytes,
				MaxManifestBytes:          pb.MaxManifestBytes,
				MaxYAMLNodes:              pb.MaxYAMLNodes,
				MaxYAMLDepth:              pb.MaxYAMLDepth,
				MaxTemplateFileBytes:      pb.MaxTemplateFileBytes,
				MaxHarnessConfigFileBytes: pb.MaxHarnessConfigFileBytes,
				MaxSkillFileBytes:         pb.MaxSkillFileBytes,
				MaxHookFileBytes:          pb.MaxHookFileBytes,
				MaxReadmeBytes:            pb.MaxReadmeBytes,
				MaxTemplates:              pb.MaxTemplates,
				MaxHarnessConfigs:         pb.MaxHarnessConfigs,
				MaxSkills:                 pb.MaxSkills,
				MaxEnvVars:                pb.MaxEnvVars,
				ImportTimeout:             pb.ImportTimeout,
			}
		}
		gc.Hub.DefaultMessageMode = v1.Hub.DefaultMessageMode
		gc.Hub.ImageDigestsFile = v1.Hub.ImageDigestsFile
		if v1.Hub.InitFirewall != nil {
			gc.Hub.InitFirewall = &InitFirewallConfig{
				AllowDomains: append([]string(nil), v1.Hub.InitFirewall.AllowDomains...),
				AllowSSH:     v1.Hub.InitFirewall.AllowSSH,
			}
		}
	}

	if r := v1.Relay; r != nil {
		gc.Relay = RelayServerConfig{HubInternalURL: r.HubInternalURL, PublicURL: r.PublicURL, Singleton: r.Singleton}
	}

	if m := v1.MCP; m != nil {
		gc.MCP.Enabled = m.Enabled
		if m.Host != "" {
			gc.MCP.Host = m.Host
		}
		if m.Port != 0 {
			gc.MCP.Port = m.Port
		}
		if m.Path != "" {
			gc.MCP.Path = m.Path
		}
		if m.PublicURL != "" {
			gc.MCP.PublicURL = m.PublicURL
		}
		if m.HubEndpoint != "" {
			gc.MCP.HubEndpoint = m.HubEndpoint
		}
		if len(m.AllowedOrigins) > 0 {
			gc.MCP.AllowedOrigins = append([]string(nil), m.AllowedOrigins...)
		}
		if m.MaxStreamsPerPrincipal > 0 {
			gc.MCP.MaxStreamsPerPrincipal = m.MaxStreamsPerPrincipal
		}
		if m.StreamWait != "" {
			if d, err := time.ParseDuration(m.StreamWait); err == nil {
				gc.MCP.StreamWait = d
			}
		}
		if m.OAuth != nil && len(m.OAuth.StaticClients) > 0 {
			clients := make([]MCPOAuthStaticClientConfig, 0, len(m.OAuth.StaticClients))
			for _, sc := range m.OAuth.StaticClients {
				clients = append(clients, MCPOAuthStaticClientConfig{
					ClientID:      sc.ClientID,
					ClientName:    sc.ClientName,
					RedirectURIs:  append([]string(nil), sc.RedirectURIs...),
					AllowedScopes: append([]string(nil), sc.AllowedScopes...),
				})
			}
			gc.MCP.OAuth.StaticClients = clients
		}
	}

	// Broker config
	if v1.Broker != nil {
		gc.RuntimeBroker.Enabled = v1.Broker.Enabled
		if v1.Broker.Port != 0 {
			gc.RuntimeBroker.Port = v1.Broker.Port
		}
		if v1.Broker.Host != "" {
			gc.RuntimeBroker.Host = v1.Broker.Host
		}
		if v1.Broker.ReadTimeout != "" {
			if d, err := time.ParseDuration(v1.Broker.ReadTimeout); err == nil {
				gc.RuntimeBroker.ReadTimeout = d
			}
		}
		if v1.Broker.WriteTimeout != "" {
			if d, err := time.ParseDuration(v1.Broker.WriteTimeout); err == nil {
				gc.RuntimeBroker.WriteTimeout = d
			}
		}
		if v1.Broker.HubEndpoint != "" {
			gc.RuntimeBroker.HubEndpoint = v1.Broker.HubEndpoint
		}
		if v1.Broker.ContainerHubEndpoint != "" {
			gc.RuntimeBroker.ContainerHubEndpoint = v1.Broker.ContainerHubEndpoint
		}
		if v1.Broker.StateDir != "" {
			gc.RuntimeBroker.StateDir = v1.Broker.StateDir
		}
		if v1.Broker.BrokerID != "" {
			gc.RuntimeBroker.BrokerID = v1.Broker.BrokerID
		}
		// Map BrokerName and BrokerNickname to BrokerName in GlobalConfig
		if v1.Broker.BrokerName != "" {
			gc.RuntimeBroker.BrokerName = v1.Broker.BrokerName
		} else if v1.Broker.BrokerNickname != "" {
			gc.RuntimeBroker.BrokerName = v1.Broker.BrokerNickname
		}
		if v1.Broker.CORS != nil {
			gc.RuntimeBroker.CORSEnabled = v1.Broker.CORS.Enabled
			if v1.Broker.CORS.AllowedOrigins != nil {
				gc.RuntimeBroker.CORSAllowedOrigins = v1.Broker.CORS.AllowedOrigins
			}
			if v1.Broker.CORS.AllowedMethods != nil {
				gc.RuntimeBroker.CORSAllowedMethods = v1.Broker.CORS.AllowedMethods
			}
			if v1.Broker.CORS.AllowedHeaders != nil {
				gc.RuntimeBroker.CORSAllowedHeaders = v1.Broker.CORS.AllowedHeaders
			}
			if v1.Broker.CORS.MaxAge != 0 {
				gc.RuntimeBroker.CORSMaxAge = v1.Broker.CORS.MaxAge
			}
		}
		if v1.Broker.AllowContainerScriptHarnesses != nil {
			gc.RuntimeBroker.AllowContainerScriptHarnesses = *v1.Broker.AllowContainerScriptHarnesses
		} else {
			gc.RuntimeBroker.AllowContainerScriptHarnesses = true
		}
		if v1.Broker.InitFirewall != nil {
			gc.RuntimeBroker.InitFirewall = &InitFirewallConfig{
				AllowDomains: append([]string(nil), v1.Broker.InitFirewall.AllowDomains...),
				AllowSSH:     v1.Broker.InitFirewall.AllowSSH,
			}
		}
		if v1.Broker.ConduitDeliverRuntimes != nil {
			gc.RuntimeBroker.ConduitDeliverRuntimes = append([]string{}, (*v1.Broker.ConduitDeliverRuntimes)...)
		}
		gc.RuntimeBroker.Instances = v1InstancesToGlobal(v1.Broker.Instances)
	}

	// Database config
	if v1.Database != nil {
		if v1.Database.Driver != "" {
			gc.Database.Driver = v1.Database.Driver
		}
		if v1.Database.URL != "" {
			gc.Database.URL = v1.Database.URL
		}
		if v1.Database.MaxOpenConns != 0 {
			gc.Database.MaxOpenConns = v1.Database.MaxOpenConns
		}
		if v1.Database.MaxIdleConns != 0 {
			gc.Database.MaxIdleConns = v1.Database.MaxIdleConns
		}
		if v1.Database.EventPoolMaxConns != 0 {
			gc.Database.EventPoolMaxConns = v1.Database.EventPoolMaxConns
		}
		if v1.Database.CommandBusMaxConns != 0 {
			gc.Database.CommandBusMaxConns = v1.Database.CommandBusMaxConns
		}
		if v1.Database.PluginMaxOpenConns != 0 {
			gc.Database.PluginMaxOpenConns = v1.Database.PluginMaxOpenConns
		}
		if v1.Database.ConnMaxLifetime != "" {
			gc.Database.ConnMaxLifetime = v1.Database.ConnMaxLifetime
		}
		if v1.Database.ConnMaxIdleTime != "" {
			gc.Database.ConnMaxIdleTime = v1.Database.ConnMaxIdleTime
		}
		gc.Database.AllowShadowedSchema = v1.Database.AllowShadowedSchema
		if v1.Database.RelayRole != "" {
			gc.Database.RelayRole = v1.Database.RelayRole
		}
		if v1.Database.TxDiagnostics != nil {
			gc.Database.TxDiagnostics = *v1.Database.TxDiagnostics
		}
	}

	// Auth config
	if v1.Auth != nil {
		if v1.Auth.Mode != "" {
			gc.Auth.Mode = v1.Auth.Mode
		}
		gc.Auth.Enabled = v1.Auth.DevMode
		gc.Auth.Token = v1.Auth.DevToken
		gc.Auth.TokenFile = v1.Auth.DevTokenFile
		if v1.Auth.AuthorizedDomains != nil {
			gc.Auth.AuthorizedDomains = v1.Auth.AuthorizedDomains
		}
		if v1.Auth.UserAccessMode != "" {
			gc.Auth.UserAccessMode = v1.Auth.UserAccessMode
		}
		if v1.Auth.DefaultUserRole != "" {
			gc.Auth.DefaultUserRole = v1.Auth.DefaultUserRole
		}
		if v1.Auth.Proxy != nil {
			gc.Auth.Proxy = &ProxyAuthConfig{
				Provider:              v1.Auth.Proxy.Provider,
				RequireTrustedProxyIP: v1.Auth.Proxy.RequireTrustedProxyIP,
				DriverPrincipals:      v1.Auth.Proxy.DriverPrincipals,
				DriverTokenAudience:   v1.Auth.Proxy.DriverTokenAudience,
			}
			if v1.Auth.Proxy.IAP != nil {
				gc.Auth.Proxy.IAP = &IAPAuthConfig{
					Audience: v1.Auth.Proxy.IAP.Audience,
					Issuer:   v1.Auth.Proxy.IAP.Issuer,
					JWKSURL:  v1.Auth.Proxy.IAP.JWKSURL,
				}
			}
			if v1.Auth.Proxy.JWT != nil {
				gc.Auth.Proxy.JWT = &JWTAuthConfig{
					Header:          v1.Auth.Proxy.JWT.Header,
					IdentityHeaders: append([]string(nil), v1.Auth.Proxy.JWT.IdentityHeaders...),
					Algorithm:       v1.Auth.Proxy.JWT.Algorithm,
					Issuer:          v1.Auth.Proxy.JWT.Issuer,
					Audience:        v1.Auth.Proxy.JWT.Audience,
					JWKSURL:         v1.Auth.Proxy.JWT.JWKSURL,
					JWKSFile:        v1.Auth.Proxy.JWT.JWKSFile,
					PublicKeyFile:   v1.Auth.Proxy.JWT.PublicKeyFile,
				}
				if v1.Auth.Proxy.JWT.Claims != nil {
					gc.Auth.Proxy.JWT.Claims = &JWTClaimsConfig{
						Email:       v1.Auth.Proxy.JWT.Claims.Email,
						Subject:     v1.Auth.Proxy.JWT.Claims.Subject,
						DisplayName: v1.Auth.Proxy.JWT.Claims.DisplayName,
						Domain:      v1.Auth.Proxy.JWT.Claims.Domain,
					}
				}
			}
		}
		gc.Auth.AgentRunScope = v1.Auth.AgentRunScope
		gc.Auth.AgentRunScopeLegacyUntil = v1.Auth.AgentRunScopeLegacyUntil
		if v1.Auth.Transport != nil {
			gc.Auth.Transport = &TransportAuthConfig{
				Mode:           v1.Auth.Transport.Mode,
				OIDCAudience:   v1.Auth.Transport.OIDCAudience,
				PlatformAuthSA: v1.Auth.Transport.PlatformAuthSA,
			}
		}
		if v1.Auth.Username != "" {
			gc.Auth.Username = v1.Auth.Username
		}
		if v1.Auth.DisplayName != "" {
			gc.Auth.DisplayName = v1.Auth.DisplayName
		}
		if v1.Auth.Email != "" {
			gc.Auth.Email = v1.Auth.Email
		}
	}

	// OAuth config
	if v1.OAuth != nil {
		if v1.OAuth.Web != nil {
			if v1.OAuth.Web.Google != nil {
				gc.OAuth.Web.Google.ClientID = v1.OAuth.Web.Google.ClientID
				gc.OAuth.Web.Google.ClientSecret = v1.OAuth.Web.Google.ClientSecret
			}
			if v1.OAuth.Web.GitHub != nil {
				gc.OAuth.Web.GitHub.ClientID = v1.OAuth.Web.GitHub.ClientID
				gc.OAuth.Web.GitHub.ClientSecret = v1.OAuth.Web.GitHub.ClientSecret
			}
		}
		if v1.OAuth.CLI != nil {
			if v1.OAuth.CLI.Google != nil {
				gc.OAuth.CLI.Google.ClientID = v1.OAuth.CLI.Google.ClientID
				gc.OAuth.CLI.Google.ClientSecret = v1.OAuth.CLI.Google.ClientSecret
			}
			if v1.OAuth.CLI.GitHub != nil {
				gc.OAuth.CLI.GitHub.ClientID = v1.OAuth.CLI.GitHub.ClientID
				gc.OAuth.CLI.GitHub.ClientSecret = v1.OAuth.CLI.GitHub.ClientSecret
			}
		}
		if v1.OAuth.Device != nil {
			if v1.OAuth.Device.Google != nil {
				gc.OAuth.Device.Google.ClientID = v1.OAuth.Device.Google.ClientID
				gc.OAuth.Device.Google.ClientSecret = v1.OAuth.Device.Google.ClientSecret
			}
			if v1.OAuth.Device.GitHub != nil {
				gc.OAuth.Device.GitHub.ClientID = v1.OAuth.Device.GitHub.ClientID
				gc.OAuth.Device.GitHub.ClientSecret = v1.OAuth.Device.GitHub.ClientSecret
			}
		}
	}

	// Storage config
	if v1.Storage != nil {
		if v1.Storage.Provider != "" {
			gc.Storage.Provider = v1.Storage.Provider
		}
		if v1.Storage.Bucket != "" {
			gc.Storage.Bucket = v1.Storage.Bucket
		}
		if v1.Storage.LocalPath != "" {
			gc.Storage.LocalPath = v1.Storage.LocalPath
		}
		if v1.Storage.Region != "" {
			gc.Storage.Region = v1.Storage.Region
		}
		if v1.Storage.Endpoint != "" {
			gc.Storage.Endpoint = v1.Storage.Endpoint
		}
		if v1.Storage.ForcePathStyle {
			gc.Storage.ForcePathStyle = true
		}
	}

	// Secrets config
	if v1.Secrets != nil {
		if v1.Secrets.Backend != "" {
			gc.Secrets.Backend = v1.Secrets.Backend
		}
		if v1.Secrets.GCPProjectID != "" {
			gc.Secrets.GCPProjectID = v1.Secrets.GCPProjectID
		}
		if v1.Secrets.GCPCredentials != "" {
			gc.Secrets.GCPCredentials = v1.Secrets.GCPCredentials
		}
		if len(v1.Secrets.GCPReplicationLocations) > 0 {
			gc.Secrets.GCPReplicationLocations = v1.Secrets.GCPReplicationLocations
		}
	}

	// Workspace storage — thread into GlobalConfig so the hub can read it.
	if v1.WorkspaceStorage != nil {
		v1.WorkspaceStorage.ApplyWorkspaceStorageDefaults()
		gc.WorkspaceStorage = v1.WorkspaceStorage
	}

	// Project storage and the blocks it replaces (ResolveGlobalProjectStorage
	// synthesizes the one block after the env overlay).
	if v1.ProjectStorage != nil {
		gc.ProjectStorage = v1.ProjectStorage
	}
	if v1.SharedDirStorage != nil {
		gc.SharedDirStorage = v1.SharedDirStorage
	}
	if v1.HomeStorage != nil {
		gc.HomeStorage = v1.HomeStorage
	}

	// Native chat — thread into GlobalConfig so the hub can gate chat routes.
	if v1.NativeChat != nil {
		gc.NativeChat = v1.NativeChat
	}

	// GitHub App
	if v1.GitHubApp != nil {
		gc.GitHubApp.AppID = v1.GitHubApp.AppID
		gc.GitHubApp.PrivateKeyPath = v1.GitHubApp.PrivateKeyPath
		gc.GitHubApp.PrivateKey = v1.GitHubApp.PrivateKey
		gc.GitHubApp.WebhookSecret = v1.GitHubApp.WebhookSecret
		gc.GitHubApp.APIBaseURL = v1.GitHubApp.APIBaseURL
		gc.GitHubApp.WebhooksEnabled = v1.GitHubApp.WebhooksEnabled
		gc.GitHubApp.InstallationURL = v1.GitHubApp.InstallationURL
		gc.GitHubApp.AppSlug = v1.GitHubApp.AppSlug
		gc.GitHubApp.CommandMentionAliases = append([]string(nil), v1.GitHubApp.CommandMentionAliases...)
		gc.GitHubApp.ExtraReposPolicy = v1.GitHubApp.ExtraReposPolicy
	}

	// Jira
	if v1.Jira != nil {
		gc.Jira.SiteURL = v1.Jira.SiteURL
		gc.Jira.CloudID = v1.Jira.CloudID
		gc.Jira.WebhooksEnabled = v1.Jira.WebhooksEnabled
		gc.Jira.MCPEnabled = v1.Jira.MCPEnabled
		gc.Jira.MCPURL = v1.Jira.MCPURL
		gc.Jira.APIBaseURL = v1.Jira.APIBaseURL
		gc.Jira.AuthURL = v1.Jira.AuthURL
		gc.Jira.AllowNonAtlassianEndpoints = v1.Jira.AllowNonAtlassianEndpoints
	}

	// SCIM
	if v1.SCIM != nil {
		gc.SCIM.Enabled = v1.SCIM.Enabled
		if v1.SCIM.MaxTokens != nil {
			gc.SCIM.MaxTokens = *v1.SCIM.MaxTokens
		}
		if v1.SCIM.TokenMaxExpiryDays != nil {
			gc.SCIM.TokenMaxExpiryDays = *v1.SCIM.TokenMaxExpiryDays
		}
		if v1.SCIM.RateLimitPerMinute != nil {
			gc.SCIM.RateLimitPerMinute = *v1.SCIM.RateLimitPerMinute
		}
		gc.SCIM.DeleteMode = v1.SCIM.DeleteMode
	}

	// Scheduler
	if v1.Scheduler != nil {
		gc.Scheduler.IntervalSeconds = v1.Scheduler.IntervalSeconds
		gc.Scheduler.MaxConcurrency = v1.Scheduler.MaxConcurrency // both are *int; nil propagates
	}

	// Reincarnate
	if v1.Reincarnate != nil && v1.Reincarnate.MoveBundle != nil {
		mb := v1.Reincarnate.MoveBundle
		gc.Reincarnate.MoveBundle.WorkspaceMaxBytes = mb.WorkspaceMaxBytes
		gc.Reincarnate.MoveBundle.WorkspaceMaxEntries = mb.WorkspaceMaxEntries
		gc.Reincarnate.MoveBundle.HomeMaxBytes = mb.HomeMaxBytes
		gc.Reincarnate.MoveBundle.HomeMaxEntries = mb.HomeMaxEntries
		gc.Reincarnate.MoveBundle.MaxDepth = mb.MaxDepth
		gc.Reincarnate.MoveBundle.MaxPathLen = mb.MaxPathLen
		gc.Reincarnate.MoveBundle.PartSize = mb.PartSize
		if mb.ExportTimeout != "" {
			if d, err := time.ParseDuration(mb.ExportTimeout); err == nil {
				gc.Reincarnate.MoveBundle.ExportTimeout = d
			}
		}
		if mb.ImportTimeout != "" {
			if d, err := time.ParseDuration(mb.ImportTimeout); err == nil {
				gc.Reincarnate.MoveBundle.ImportTimeout = d
			}
		}
		if mb.PartStallTimeout != "" {
			if d, err := time.ParseDuration(mb.PartStallTimeout); err == nil {
				gc.Reincarnate.MoveBundle.PartStallTimeout = d
			}
		}
	}

	// OIDC Identity Provider
	if v1.OIDC != nil {
		gc.OIDC = *v1.OIDC
	}

	// OIDC Login (external OIDC provider for web login)
	if v1.OIDCLogin != nil {
		if v1.OIDCLogin.Enabled != nil {
			gc.OIDCLogin.Enabled = *v1.OIDCLogin.Enabled
		}
		gc.OIDCLogin.DisplayName = v1.OIDCLogin.DisplayName
		gc.OIDCLogin.IssuerURL = v1.OIDCLogin.IssuerURL
		gc.OIDCLogin.ClientID = v1.OIDCLogin.ClientID
		gc.OIDCLogin.ClientSecret = v1.OIDCLogin.ClientSecret
		if len(v1.OIDCLogin.Scopes) > 0 {
			gc.OIDCLogin.Scopes = v1.OIDCLogin.Scopes
		}
	}

	// Federation
	if v1.Federation != nil {
		if v1.Federation.Enabled != nil {
			gc.Federation.Enabled = *v1.Federation.Enabled
		}
		for _, vi := range v1.Federation.TrustedIssuers {
			gc.Federation.TrustedIssuers = append(gc.Federation.TrustedIssuers, TrustedIssuerConfig(vi))
		}
		gc.Federation.Algorithms = v1.Federation.Algorithms
		if v1.Federation.RefreshInterval != "" {
			if d, err := time.ParseDuration(v1.Federation.RefreshInterval); err == nil {
				gc.Federation.Cache.RefreshInterval = d
			}
		}
		if v1.Federation.DebounceInterval != "" {
			if d, err := time.ParseDuration(v1.Federation.DebounceInterval); err == nil {
				gc.Federation.Cache.DebounceInterval = d
			}
		}
	}

	return &gc
}

// ConvertGlobalToV1ServerConfig maps a GlobalConfig (camelCase) to a V1ServerConfig (snake_case).
// Used by AdaptLegacySettings and migration tooling.
func ConvertGlobalToV1ServerConfig(gc *GlobalConfig) *V1ServerConfig {
	if gc == nil {
		return &V1ServerConfig{}
	}

	v1 := &V1ServerConfig{
		Mode:        gc.Mode,
		LogLevel:    gc.LogLevel,
		KeyringFile: gc.KeyringFile,

		KeyringFileAllowWorldReadable: gc.KeyringFileAllowWorldReadable,
	}
	if gc.TrustedProxiesSet || len(gc.TrustedProxies) > 0 {
		// Non-nil even when empty, so an explicit [] is written back.
		list := append([]string{}, gc.TrustedProxies...)
		v1.TrustedProxies = &list
	}

	// Hub server config
	v1Hub := &V1ServerHubConfig{
		Port:                   gc.Hub.Port,
		Host:                   gc.Hub.Host,
		HubID:                  gc.Hub.HubID,
		HubName:                gc.Hub.HubName,
		PublicURL:              gc.Hub.Endpoint,
		ContentURL:             gc.Hub.ContentURL,
		AgentEndpoint:          gc.Hub.AgentEndpoint,
		InternalURL:            gc.Hub.InternalURL,
		MonitoringDashboardURL: gc.Hub.MonitoringDashboardURL,
		HubClass:               gc.Hub.HubClass,
		HA:                     gc.Hub.HA,
		GCPProjectID:           gc.Hub.GCPProjectID,
		ReadTimeout:            gc.Hub.ReadTimeout.String(),
		WriteTimeout:           gc.Hub.WriteTimeout.String(),
		AdminEmails:            gc.Hub.AdminEmails,
		AllowedImportSources:   gc.Hub.AllowedImportSources,
		AllowedCloneHosts:      gc.Hub.AllowedCloneHosts,
		Experiments:            maps.Clone(gc.Hub.Experiments),
		CORS: &V1CORSConfig{
			Enabled:        gc.Hub.CORSEnabled,
			AllowedOrigins: gc.Hub.CORSAllowedOrigins,
			AllowedMethods: gc.Hub.CORSAllowedMethods,
			AllowedHeaders: gc.Hub.CORSAllowedHeaders,
			MaxAge:         gc.Hub.CORSMaxAge,
		},
	}
	if gc.Hub.PublicIngress.URL != "" || len(gc.Hub.PublicIngress.DisabledCategories) > 0 {
		v1Hub.PublicIngress = &V1ServerHubPublicIngressConfig{
			URL:                gc.Hub.PublicIngress.URL,
			DisabledCategories: append([]string(nil), gc.Hub.PublicIngress.DisabledCategories...),
		}
	}
	if gc.Hub.ImportFetchMaxConcurrent > 0 {
		n := gc.Hub.ImportFetchMaxConcurrent
		v1Hub.ImportFetchMaxConcurrent = &n
	}
	if gc.Hub.TestIdentities != nil {
		ti := &V1TestIdentitiesConfig{
			AdminWebSessions:        gc.Hub.TestIdentities.AdminWebSessions,
			OfflineAdminDelegations: gc.Hub.TestIdentities.OfflineAdminDelegations,
		}
		for _, e := range gc.Hub.TestIdentities.WorkloadIssuers {
			ti.WorkloadIssuers = append(ti.WorkloadIssuers, V1TestIdentityWorkloadIssuer(e))
		}
		v1Hub.TestIdentities = ti
	}
	if gc.Hub.SoftDeleteRetention > 0 {
		v1Hub.SoftDeleteRetention = gc.Hub.SoftDeleteRetention.String()
	}
	if c := gc.Hub.Chat.Search; !c.IsZero() {
		cs := &V1ServerHubChatSearchConfig{Timeout: c.Timeout}
		if c.MaxConcurrent > 0 {
			n := c.MaxConcurrent
			cs.MaxConcurrent = &n
		}
		v1Hub.Chat = &V1ServerHubChatConfig{Search: cs}
	}
	if u := gc.Hub.Uploads; !u.IsZero() {
		v1Up := &V1ServerHubUploadsConfig{
			MaxAttachmentSize:    u.MaxAttachmentSize,
			MaxWorkspaceFileSize: u.MaxWorkspaceFileSize,
			SessionIdleTTL:       u.SessionIdleTTL,
			SessionMaxLifetime:   u.SessionMaxLifetime,
		}
		if u.ChunkBytes > 0 {
			v := u.ChunkBytes
			v1Up.ChunkBytes = &v
		}
		if u.MaxSessionsPerUser > 0 {
			v := u.MaxSessionsPerUser
			v1Up.MaxSessionsPerUser = &v
		}
		if u.MaxPendingBytesPerUser > 0 {
			v := u.MaxPendingBytesPerUser
			v1Up.MaxPendingBytesPerUser = &v
		}
		if u.MaxPendingBytesHub > 0 {
			v := u.MaxPendingBytesHub
			v1Up.MaxPendingBytesHub = &v
		}
		v1Hub.Uploads = v1Up
	}
	if rl := gc.Hub.APIRateLimits; !rl.IsZero() {
		v1RL := &V1ServerHubAPIRateLimitsConfig{}
		if rl.HubRequestsPerMinute > 0 {
			v := rl.HubRequestsPerMinute
			v1RL.HubRequestsPerMinute = &v
		}
		if rl.HubBurst > 0 {
			v := rl.HubBurst
			v1RL.HubBurst = &v
		}
		if rl.DefaultProjectRequestsPerMinute > 0 {
			v := rl.DefaultProjectRequestsPerMinute
			v1RL.DefaultProjectRequestsPerMinute = &v
		}
		if rl.DefaultProjectBurst > 0 {
			v := rl.DefaultProjectBurst
			v1RL.DefaultProjectBurst = &v
		}
		if rl.MaxProjectRequestsPerMinute > 0 {
			v := rl.MaxProjectRequestsPerMinute
			v1RL.MaxProjectRequestsPerMinute = &v
		}
		v1Hub.APIRateLimits = v1RL
	}
	if gc.Hub.StalledThreshold > 0 {
		v1Hub.StalledThreshold = gc.Hub.StalledThreshold.String()
	}
	if gc.Hub.AutoSuspendIdle {
		autoSuspendIdle := true
		v1Hub.AutoSuspendIdle = &autoSuspendIdle
	}
	if gc.Hub.IdleSuspendAfter > 0 {
		v1Hub.IdleSuspendAfter = gc.Hub.IdleSuspendAfter.String()
	}
	if gc.Hub.BackgroundLivenessCapLocal != nil {
		v1Hub.BackgroundLivenessCapLocal = gc.Hub.BackgroundLivenessCapLocal.String()
	}
	if gc.Hub.BackgroundLivenessCapReserved != nil {
		v1Hub.BackgroundLivenessCapReserved = gc.Hub.BackgroundLivenessCapReserved.String()
	}
	if gc.Hub.MissingAgentGrace > 0 {
		v1Hub.MissingAgentGrace = gc.Hub.MissingAgentGrace.String()
	}
	if gc.Hub.MessageReadyHold > 0 {
		v1Hub.MessageReadyHold = gc.Hub.MessageReadyHold.String()
	}
	if c := gc.Hub.Conduit; !c.IsZero() {
		v1Hub.Conduit = &V1ServerHubConduitConfig{
			GrantKeyActivation:         c.GrantKeyActivation,
			TCPAllowedPorts:            append([]int(nil), c.TCPAllowedPorts...),
			DisableSSH:                 c.DisableSSH,
			DenyPorts:                  append([]int(nil), c.DenyPorts...),
			DisableSSHSocketForwarding: c.DisableSSHSocketForwarding,
			InternalListen:             c.InternalListen,
			InternalAdvertise:          c.InternalAdvertise,
			PeerAuth:                   c.PeerAuth,
			PeerServiceAccounts:        append([]string(nil), c.PeerServiceAccounts...),
			PeerAudience:               c.PeerAudience,
			ReconnectWindow:            c.ReconnectWindow,
			InstanceID:                 c.InstanceID,
			AuthzRecheckInterval:       c.AuthzRecheckInterval,
			LifetimeCap:                c.LifetimeCap,
			ShutdownGrace:              c.ShutdownGrace,
			ShutdownLameDuck:           c.ShutdownLameDuck,
			ProxySessionMaxAge:         c.ProxySessionMaxAge,
			RelayMode:                  c.RelayMode,
			Ingress:                    c.Ingress,
			TargetStreamDeadlines:      c.TargetStreamDeadlines,
			PeerSecret:                 c.PeerSecret,
			InternalTLSCertFile:        c.InternalTLSCertFile,
			InternalTLSKeyFile:         c.InternalTLSKeyFile,
			InternalTLSCAFile:          c.InternalTLSCAFile,
			InternalTLSServerName:      c.InternalTLSServerName,
			PeerKeyFile:                c.PeerKeyFile,
			Peers:                      conduitPeersToV1(c.Peers),
		}
		if m := c.StreamAuthzMax; !m.IsZero() {
			v1Hub.Conduit.StreamAuthzMax = &V1ServerHubConduitStreamAuthzMax{User: m.User, Broker: m.Broker, Agent: m.Agent}
		}
	}
	if p := gc.Hub.PortProxy; !p.IsZero() {
		v1Hub.PortProxy = &V1ServerHubPortProxyConfig{ResponseHeaderTimeout: p.ResponseHeaderTimeout, ViewTTL: p.ViewTTL}
	}
	if c := gc.Hub.SSE; !c.IsZero() {
		v1Hub.SSE = &V1ServerHubSSEConfig{
			MaxConnectionAge:  c.MaxConnectionAge,
			HeartbeatInterval: c.HeartbeatInterval,
			MaxStreamsPerUser: c.MaxStreamsPerUser,
		}
	}
	v1Hub.PlatformRequestTimeout = gc.Hub.PlatformRequestTimeout
	if o := gc.Hub.Observability; !o.IsZero() {
		v1Hub.Observability = &V1ServerHubObservabilityConfig{
			MetricsEnabled: copyBoolPtr(o.MetricsEnabled),
			TracingEnabled: copyBoolPtr(o.TracingEnabled),
		}
	}
	if so := gc.Hub.SystemOne; !so.IsZero() {
		v1Hub.SystemOne = &V1ServerHubSystemOneConfig{
			MaxEvalTime:   so.MaxEvalTime,
			AdmissionWait: so.AdmissionWait,
			SecretNames:   so.CloneSecretNames(),
		}
		if so.MaxInFlightPerProject != nil {
			n := *so.MaxInFlightPerProject
			v1Hub.SystemOne.MaxInFlightPerProject = &n
		}
	}
	if b := gc.Hub.Branding; !b.IsZero() {
		v1Hub.Branding = b.Clone()
	}
	if sc := gc.Hub.Schedules; !sc.IsZero() {
		v1Hub.Schedules = &V1ServerHubSchedulesConfig{MinInterval: sc.MinInterval}
		if sc.MaxActivePerProject != nil {
			n := *sc.MaxActivePerProject
			v1Hub.Schedules.MaxActivePerProject = &n
		}
	}
	if pb := gc.Hub.ProjectBundles; !pb.IsZero() {
		v1Hub.ProjectBundles = &V1ServerHubProjectBundlesConfig{
			MaxCompressedBytes:        pb.MaxCompressedBytes,
			MaxUnpackedBytes:          pb.MaxUnpackedBytes,
			MaxFiles:                  pb.MaxFiles,
			MaxPathBytes:              pb.MaxPathBytes,
			MaxManifestBytes:          pb.MaxManifestBytes,
			MaxYAMLNodes:              pb.MaxYAMLNodes,
			MaxYAMLDepth:              pb.MaxYAMLDepth,
			MaxTemplateFileBytes:      pb.MaxTemplateFileBytes,
			MaxHarnessConfigFileBytes: pb.MaxHarnessConfigFileBytes,
			MaxSkillFileBytes:         pb.MaxSkillFileBytes,
			MaxHookFileBytes:          pb.MaxHookFileBytes,
			MaxReadmeBytes:            pb.MaxReadmeBytes,
			MaxTemplates:              pb.MaxTemplates,
			MaxHarnessConfigs:         pb.MaxHarnessConfigs,
			MaxSkills:                 pb.MaxSkills,
			MaxEnvVars:                pb.MaxEnvVars,
			ImportTimeout:             pb.ImportTimeout,
		}
	}
	v1Hub.DefaultMessageMode = gc.Hub.DefaultMessageMode
	v1Hub.ImageDigestsFile = gc.Hub.ImageDigestsFile
	if gc.Hub.InitFirewall != nil {
		v1Hub.InitFirewall = &V1InitFirewallConfig{
			AllowDomains: append([]string(nil), gc.Hub.InitFirewall.AllowDomains...),
			AllowSSH:     gc.Hub.InitFirewall.AllowSSH,
		}
	}
	if gc.Hub.StartClaimLeaseTTL > 0 {
		v1Hub.StartClaimLeaseTTL = gc.Hub.StartClaimLeaseTTL.String()
	}
	if gc.Hub.StartMaxDuration > 0 {
		v1Hub.StartMaxDuration = gc.Hub.StartMaxDuration.String()
	}
	if gc.Hub.StartUnconfirmedHold > 0 {
		v1Hub.StartUnconfirmedHold = gc.Hub.StartUnconfirmedHold.String()
	}
	if gc.Hub.StartCreateUnconfirmedHold > 0 {
		v1Hub.StartCreateUnconfirmedHold = gc.Hub.StartCreateUnconfirmedHold.String()
	}
	if gc.Hub.ContentURLAllowSameSite {
		allowSameSite := true
		v1Hub.ContentURLAllowSameSite = &allowSameSite
	}
	if gc.Hub.SoftDeleteRetainFiles {
		retainFiles := true
		v1Hub.SoftDeleteRetainFiles = &retainFiles
	}
	if gc.Hub.AuditRetentionDays != nil {
		days := *gc.Hub.AuditRetentionDays
		v1Hub.AuditRetentionDays = &days
	}
	if gc.Hub.GCPAmbientIdentity != nil {
		v := *gc.Hub.GCPAmbientIdentity
		v1Hub.GCPAmbientIdentity = &v
	}
	if gc.Hub.DisableLegacyStorageFallback {
		disableLegacy := true
		v1Hub.DisableLegacyStorageFallback = &disableLegacy
	}
	if gc.Hub.PerfTrace {
		perfTrace := true
		v1Hub.PerfTrace = &perfTrace
	}
	if gc.Hub.CSPReportRawSamples {
		rawSamples := true
		v1Hub.CSPReportRawSamples = &rawSamples
	}
	if gc.Hub.MembershipSweepReportOnly {
		reportOnly := true
		v1Hub.MembershipSweepReportOnly = &reportOnly
	}
	if gc.Hub.LaunchTimeout > 0 {
		v1Hub.LaunchTimeout = gc.Hub.LaunchTimeout.String()
	}
	if gc.Hub.LaunchKeepaliveSeconds > 0 {
		keepalive := gc.Hub.LaunchKeepaliveSeconds
		v1Hub.LaunchKeepaliveSeconds = &keepalive
	}
	v1.Hub = v1Hub
	if r := gc.Relay; !r.IsZero() {
		v1.Relay = &V1ServerRelayConfig{HubInternalURL: r.HubInternalURL, PublicURL: r.PublicURL, Singleton: r.Singleton}
	}
	if m := gc.MCP; !m.IsZero() {
		v1MCP := &V1ServerMCPConfig{
			Enabled:                m.Enabled,
			Host:                   m.Host,
			Port:                   m.Port,
			Path:                   m.Path,
			PublicURL:              m.PublicURL,
			HubEndpoint:            m.HubEndpoint,
			AllowedOrigins:         append([]string(nil), m.AllowedOrigins...),
			MaxStreamsPerPrincipal: m.MaxStreamsPerPrincipal,
		}
		if m.StreamWait > 0 {
			v1MCP.StreamWait = m.StreamWait.String()
		}
		if len(m.OAuth.StaticClients) > 0 {
			clients := make([]V1ServerMCPOAuthStaticClientConfig, 0, len(m.OAuth.StaticClients))
			for _, sc := range m.OAuth.StaticClients {
				clients = append(clients, V1ServerMCPOAuthStaticClientConfig{
					ClientID:      sc.ClientID,
					ClientName:    sc.ClientName,
					RedirectURIs:  append([]string(nil), sc.RedirectURIs...),
					AllowedScopes: append([]string(nil), sc.AllowedScopes...),
				})
			}
			v1MCP.OAuth = &V1ServerMCPOAuthConfig{StaticClients: clients}
		}
		v1.MCP = v1MCP
	}

	// Broker config
	v1.Broker = &V1BrokerConfig{
		Enabled:                       gc.RuntimeBroker.Enabled,
		Port:                          gc.RuntimeBroker.Port,
		Host:                          gc.RuntimeBroker.Host,
		ReadTimeout:                   gc.RuntimeBroker.ReadTimeout.String(),
		WriteTimeout:                  gc.RuntimeBroker.WriteTimeout.String(),
		HubEndpoint:                   gc.RuntimeBroker.HubEndpoint,
		ContainerHubEndpoint:          gc.RuntimeBroker.ContainerHubEndpoint,
		StateDir:                      gc.RuntimeBroker.StateDir,
		BrokerID:                      gc.RuntimeBroker.BrokerID,
		BrokerName:                    gc.RuntimeBroker.BrokerName,
		AllowContainerScriptHarnesses: &gc.RuntimeBroker.AllowContainerScriptHarnesses,
		CORS: &V1CORSConfig{
			Enabled:        gc.RuntimeBroker.CORSEnabled,
			AllowedOrigins: gc.RuntimeBroker.CORSAllowedOrigins,
			AllowedMethods: gc.RuntimeBroker.CORSAllowedMethods,
			AllowedHeaders: gc.RuntimeBroker.CORSAllowedHeaders,
			MaxAge:         gc.RuntimeBroker.CORSMaxAge,
		},
		Instances: globalInstancesToV1(gc.RuntimeBroker.Instances),
	}
	if gc.RuntimeBroker.InitFirewall != nil {
		v1.Broker.InitFirewall = &V1InitFirewallConfig{
			AllowDomains: append([]string(nil), gc.RuntimeBroker.InitFirewall.AllowDomains...),
			AllowSSH:     gc.RuntimeBroker.InitFirewall.AllowSSH,
		}
	}
	if gc.RuntimeBroker.ConduitDeliverRuntimes != nil {
		list := append([]string{}, gc.RuntimeBroker.ConduitDeliverRuntimes...)
		v1.Broker.ConduitDeliverRuntimes = &list
	}

	// Database config
	v1.Database = &V1DatabaseConfig{
		Driver:             gc.Database.Driver,
		URL:                gc.Database.URL,
		MaxOpenConns:       gc.Database.MaxOpenConns,
		MaxIdleConns:       gc.Database.MaxIdleConns,
		EventPoolMaxConns:  gc.Database.EventPoolMaxConns,
		CommandBusMaxConns: gc.Database.CommandBusMaxConns,
		PluginMaxOpenConns: gc.Database.PluginMaxOpenConns,
		ConnMaxLifetime:    gc.Database.ConnMaxLifetime,
		ConnMaxIdleTime:    gc.Database.ConnMaxIdleTime,

		AllowShadowedSchema: gc.Database.AllowShadowedSchema,
		RelayRole:           gc.Database.RelayRole,
	}
	if td := gc.Database.TxDiagnostics; td != (TxDiagnosticsConfig{}) {
		v1.Database.TxDiagnostics = &td
	}

	// Auth config
	v1.Auth = &V1AuthConfig{
		Mode:              gc.Auth.Mode,
		DevMode:           gc.Auth.Enabled,
		DevToken:          gc.Auth.Token,
		DevTokenFile:      gc.Auth.TokenFile,
		AuthorizedDomains: gc.Auth.AuthorizedDomains,
		UserAccessMode:    gc.Auth.UserAccessMode,
		DefaultUserRole:   gc.Auth.DefaultUserRole,
		Username:          gc.Auth.Username,
		DisplayName:       gc.Auth.DisplayName,
		Email:             gc.Auth.Email,
	}
	if gc.Auth.Proxy != nil {
		v1.Auth.Proxy = &V1ProxyConfig{
			Provider:              gc.Auth.Proxy.Provider,
			RequireTrustedProxyIP: gc.Auth.Proxy.RequireTrustedProxyIP,
			DriverPrincipals:      gc.Auth.Proxy.DriverPrincipals,
			DriverTokenAudience:   gc.Auth.Proxy.DriverTokenAudience,
		}
		if gc.Auth.Proxy.IAP != nil {
			v1.Auth.Proxy.IAP = &V1IAPConfig{
				Audience: gc.Auth.Proxy.IAP.Audience,
				Issuer:   gc.Auth.Proxy.IAP.Issuer,
				JWKSURL:  gc.Auth.Proxy.IAP.JWKSURL,
			}
		}
		if gc.Auth.Proxy.JWT != nil {
			v1.Auth.Proxy.JWT = &V1JWTAuthConfig{
				Header:          gc.Auth.Proxy.JWT.Header,
				IdentityHeaders: append([]string(nil), gc.Auth.Proxy.JWT.IdentityHeaders...),
				Algorithm:       gc.Auth.Proxy.JWT.Algorithm,
				Issuer:          gc.Auth.Proxy.JWT.Issuer,
				Audience:        gc.Auth.Proxy.JWT.Audience,
				JWKSURL:         gc.Auth.Proxy.JWT.JWKSURL,
				JWKSFile:        gc.Auth.Proxy.JWT.JWKSFile,
				PublicKeyFile:   gc.Auth.Proxy.JWT.PublicKeyFile,
			}
			if gc.Auth.Proxy.JWT.Claims != nil {
				v1.Auth.Proxy.JWT.Claims = &V1JWTClaimsConfig{
					Email:       gc.Auth.Proxy.JWT.Claims.Email,
					Subject:     gc.Auth.Proxy.JWT.Claims.Subject,
					DisplayName: gc.Auth.Proxy.JWT.Claims.DisplayName,
					Domain:      gc.Auth.Proxy.JWT.Claims.Domain,
				}
			}
		}
	}
	v1.Auth.AgentRunScope = gc.Auth.AgentRunScope
	v1.Auth.AgentRunScopeLegacyUntil = gc.Auth.AgentRunScopeLegacyUntil
	if gc.Auth.Transport != nil {
		v1.Auth.Transport = &V1TransportConfig{
			Mode:           gc.Auth.Transport.Mode,
			OIDCAudience:   gc.Auth.Transport.OIDCAudience,
			PlatformAuthSA: gc.Auth.Transport.PlatformAuthSA,
		}
	}

	// OAuth config
	v1.OAuth = &V1OAuthConfig{
		Web: &V1OAuthClientConfig{
			Google: &V1OAuthProviderConfig{ClientID: gc.OAuth.Web.Google.ClientID, ClientSecret: gc.OAuth.Web.Google.ClientSecret},
			GitHub: &V1OAuthProviderConfig{ClientID: gc.OAuth.Web.GitHub.ClientID, ClientSecret: gc.OAuth.Web.GitHub.ClientSecret},
		},
		CLI: &V1OAuthClientConfig{
			Google: &V1OAuthProviderConfig{ClientID: gc.OAuth.CLI.Google.ClientID, ClientSecret: gc.OAuth.CLI.Google.ClientSecret},
			GitHub: &V1OAuthProviderConfig{ClientID: gc.OAuth.CLI.GitHub.ClientID, ClientSecret: gc.OAuth.CLI.GitHub.ClientSecret},
		},
		Device: &V1OAuthClientConfig{
			Google: &V1OAuthProviderConfig{ClientID: gc.OAuth.Device.Google.ClientID, ClientSecret: gc.OAuth.Device.Google.ClientSecret},
			GitHub: &V1OAuthProviderConfig{ClientID: gc.OAuth.Device.GitHub.ClientID, ClientSecret: gc.OAuth.Device.GitHub.ClientSecret},
		},
	}

	// Storage config
	v1.Storage = &V1StorageConfig{
		Provider:       gc.Storage.Provider,
		Bucket:         gc.Storage.Bucket,
		LocalPath:      gc.Storage.LocalPath,
		Region:         gc.Storage.Region,
		Endpoint:       gc.Storage.Endpoint,
		ForcePathStyle: gc.Storage.ForcePathStyle,
	}

	// Secrets config
	v1.Secrets = &V1SecretsConfig{
		Backend:                 gc.Secrets.Backend,
		GCPProjectID:            gc.Secrets.GCPProjectID,
		GCPCredentials:          gc.Secrets.GCPCredentials,
		GCPReplicationLocations: gc.Secrets.GCPReplicationLocations,
	}

	// GitHub App config
	if gc.GitHubApp.AppID != 0 || gc.GitHubApp.AppSlug != "" || len(gc.GitHubApp.CommandMentionAliases) > 0 || gc.GitHubApp.ExtraReposPolicy != "" {
		v1.GitHubApp = &V1GitHubAppConfig{
			AppID:                 gc.GitHubApp.AppID,
			PrivateKeyPath:        gc.GitHubApp.PrivateKeyPath,
			PrivateKey:            gc.GitHubApp.PrivateKey,
			WebhookSecret:         gc.GitHubApp.WebhookSecret,
			APIBaseURL:            gc.GitHubApp.APIBaseURL,
			WebhooksEnabled:       gc.GitHubApp.WebhooksEnabled,
			InstallationURL:       gc.GitHubApp.InstallationURL,
			AppSlug:               gc.GitHubApp.AppSlug,
			CommandMentionAliases: append([]string(nil), gc.GitHubApp.CommandMentionAliases...),
			ExtraReposPolicy:      gc.GitHubApp.ExtraReposPolicy,
		}
	}

	// Jira config
	if gc.Jira.SiteURL != "" || gc.Jira.CloudID != "" || gc.Jira.WebhooksEnabled || gc.Jira.MCPEnabled || gc.Jira.MCPURL != "" || gc.Jira.APIBaseURL != "" || gc.Jira.AuthURL != "" || gc.Jira.AllowNonAtlassianEndpoints {
		v1.Jira = &V1JiraConfig{
			SiteURL:                    gc.Jira.SiteURL,
			CloudID:                    gc.Jira.CloudID,
			WebhooksEnabled:            gc.Jira.WebhooksEnabled,
			MCPEnabled:                 gc.Jira.MCPEnabled,
			MCPURL:                     gc.Jira.MCPURL,
			APIBaseURL:                 gc.Jira.APIBaseURL,
			AuthURL:                    gc.Jira.AuthURL,
			AllowNonAtlassianEndpoints: gc.Jira.AllowNonAtlassianEndpoints,
		}
	}

	// SCIM config
	if gc.SCIM.Enabled || gc.SCIM.MaxTokens != 0 || gc.SCIM.TokenMaxExpiryDays != 0 || gc.SCIM.RateLimitPerMinute != 0 || gc.SCIM.DeleteMode != "" {
		scimCfg := &V1SCIMConfig{
			Enabled:    gc.SCIM.Enabled,
			DeleteMode: gc.SCIM.DeleteMode,
		}
		if gc.SCIM.MaxTokens != 0 {
			v := gc.SCIM.MaxTokens
			scimCfg.MaxTokens = &v
		}
		if gc.SCIM.TokenMaxExpiryDays != 0 {
			v := gc.SCIM.TokenMaxExpiryDays
			scimCfg.TokenMaxExpiryDays = &v
		}
		if gc.SCIM.RateLimitPerMinute != 0 {
			v := gc.SCIM.RateLimitPerMinute
			scimCfg.RateLimitPerMinute = &v
		}
		v1.SCIM = scimCfg
	}

	// Scheduler config
	if gc.Scheduler.IntervalSeconds != 0 || gc.Scheduler.MaxConcurrency != nil {
		v1.Scheduler = &V1SchedulerConfig{
			IntervalSeconds: gc.Scheduler.IntervalSeconds,
			MaxConcurrency:  gc.Scheduler.MaxConcurrency,
		}
	}

	// Reincarnate config
	if !gc.Reincarnate.MoveBundle.IsZero() {
		mb := gc.Reincarnate.MoveBundle
		v1mb := &V1MoveBundleConfig{
			WorkspaceMaxBytes:   mb.WorkspaceMaxBytes,
			WorkspaceMaxEntries: mb.WorkspaceMaxEntries,
			HomeMaxBytes:        mb.HomeMaxBytes,
			HomeMaxEntries:      mb.HomeMaxEntries,
			MaxDepth:            mb.MaxDepth,
			MaxPathLen:          mb.MaxPathLen,
			PartSize:            mb.PartSize,
		}
		if mb.ExportTimeout > 0 {
			v1mb.ExportTimeout = mb.ExportTimeout.String()
		}
		if mb.ImportTimeout > 0 {
			v1mb.ImportTimeout = mb.ImportTimeout.String()
		}
		if mb.PartStallTimeout > 0 {
			v1mb.PartStallTimeout = mb.PartStallTimeout.String()
		}
		v1.Reincarnate = &V1ReincarnateConfig{MoveBundle: v1mb}
	}

	// OIDC Login config (external OIDC provider for web login)
	if gc.OIDCLogin.Enabled || gc.OIDCLogin.IssuerURL != "" {
		v1.OIDCLogin = &V1OIDCLoginConfig{
			Enabled:      &gc.OIDCLogin.Enabled,
			DisplayName:  gc.OIDCLogin.DisplayName,
			IssuerURL:    gc.OIDCLogin.IssuerURL,
			ClientID:     gc.OIDCLogin.ClientID,
			ClientSecret: gc.OIDCLogin.ClientSecret,
			Scopes:       gc.OIDCLogin.Scopes,
		}
	}

	// OIDC Identity Provider config
	if gc.OIDC.Enabled || gc.OIDC.IssuerURL != "" || len(gc.OIDC.UserTokenAudiences) > 0 || gc.OIDC.UserTokenLifetime != 0 || gc.OIDC.AgentIdentityTokens {
		oidc := gc.OIDC
		v1.OIDC = &oidc
	}

	// Federation
	if gc.Federation.Enabled || len(gc.Federation.TrustedIssuers) > 0 {
		v1.Federation = ConvertFederationToV1(&gc.Federation)
	}

	return v1
}

// ConvertFederationToV1 converts a federation configuration to the admin
// API wire format, whatever its content. ConvertGlobalToV1ServerConfig
// emits federation only when it is enabled or has trusted issuers; a
// caller that knows a federation section is stored (the database-mode
// server-config GET) uses this to report it in full.
func ConvertFederationToV1(fc *FederationConfig) *V1FederationConfig {
	out := &V1FederationConfig{
		Enabled:    &fc.Enabled,
		Algorithms: fc.Algorithms,
	}
	if fc.Cache.RefreshInterval > 0 {
		out.RefreshInterval = fc.Cache.RefreshInterval.String()
	}
	if fc.Cache.DebounceInterval > 0 {
		out.DebounceInterval = fc.Cache.DebounceInterval.String()
	}
	for _, ti := range fc.TrustedIssuers {
		out.TrustedIssuers = append(out.TrustedIssuers, V1TrustedIssuerConfig(ti))
	}
	return out
}

// AdaptLegacySettings converts a legacy Settings struct to VersionedSettings.
// Returns the adapted settings and a slice of deprecation warnings.
// This is a pure function with no I/O.
func AdaptLegacySettings(legacy *Settings) (*VersionedSettings, []string) {
	if legacy == nil {
		return &VersionedSettings{SchemaVersion: "1"}, nil
	}

	var warnings []string

	vs := &VersionedSettings{
		SchemaVersion:   "1",
		ActiveProfile:   legacy.ActiveProfile,
		DefaultTemplate: legacy.DefaultTemplate,
		WorkspacePath:   legacy.WorkspacePath,
		ProjectID:       legacy.ProjectID,
	}
	if legacy.HubConnections != nil {
		vs.HubConnections = make(map[string]V1HubConnectionConfig, len(legacy.HubConnections))
		for name, hc := range legacy.HubConnections {
			vs.HubConnections[name] = V1HubConnectionConfig(hc)
		}
	}

	// Adapt Hub config
	if legacy.Hub != nil {
		vs.Hub = &V1HubClientConfig{
			Enabled:   legacy.Hub.Enabled,
			Linked:    legacy.Hub.Linked,
			Endpoint:  legacy.Hub.Endpoint,
			ProjectID: legacy.Hub.ProjectID,
			LocalOnly: legacy.Hub.LocalOnly,
		}
		if legacy.Hub.Transport != nil {
			vs.Hub.Transport = &V1HubTransportConfig{
				Mode:     legacy.Hub.Transport.Mode,
				Audience: legacy.Hub.Transport.Audience,
			}
		}
		if legacy.Hub.Token != "" {
			warnings = append(warnings, "hub.token is deprecated; use server.auth.dev_token for dev mode authentication")
		}
		if legacy.Hub.APIKey != "" {
			warnings = append(warnings, "hub.apiKey is deprecated; API key authentication is no longer supported")
		}
		if legacy.Hub.BrokerID != "" || legacy.Hub.BrokerNickname != "" || legacy.Hub.BrokerToken != "" {
			if vs.Server == nil {
				vs.Server = &V1ServerConfig{}
			}
			if vs.Server.Broker == nil {
				vs.Server.Broker = &V1BrokerConfig{}
			}
			if legacy.Hub.BrokerID != "" {
				vs.Server.Broker.BrokerID = legacy.Hub.BrokerID
				warnings = append(warnings, "hub.brokerId is deprecated; moved to server.broker.broker_id")
			}
			if legacy.Hub.BrokerNickname != "" {
				vs.Server.Broker.BrokerNickname = legacy.Hub.BrokerNickname
				warnings = append(warnings, "hub.brokerNickname is deprecated; moved to server.broker.broker_nickname")
			}
			if legacy.Hub.BrokerToken != "" {
				vs.Server.Broker.BrokerToken = legacy.Hub.BrokerToken
				warnings = append(warnings, "hub.brokerToken is deprecated; moved to server.broker.broker_token")
			}
		}
		if legacy.Hub.LastSyncedAt != "" {
			warnings = append(warnings, "hub.lastSyncedAt is deprecated; moved to state.yaml")
		}
	}

	// Adapt CLI config
	if legacy.CLI != nil {
		vs.CLI = &V1CLIConfig{
			AutoHelp: legacy.CLI.AutoHelp,
			Mode:     legacy.CLI.Mode,
		}
	}

	// Adapt Runtimes — set Type from map key
	if legacy.Runtimes != nil {
		vs.Runtimes = make(map[string]V1RuntimeConfig, len(legacy.Runtimes))
		for name, rc := range legacy.Runtimes {
			vs.Runtimes[name] = V1RuntimeConfig{
				Type:      name,
				Host:      rc.Host,
				Context:   rc.Context,
				Namespace: rc.Namespace,
				Env:       rc.Env,
				Sync:      rc.Sync,
			}
		}
	}

	// Adapt Harnesses → HarnessConfigs — set Harness from map key
	if legacy.Harnesses != nil {
		vs.HarnessConfigs = make(map[string]HarnessConfigEntry, len(legacy.Harnesses))
		for name, hc := range legacy.Harnesses {
			vs.HarnessConfigs[name] = HarnessConfigEntry{
				Harness:          name,
				Image:            hc.Image,
				User:             hc.User,
				Env:              hc.Env,
				Volumes:          hc.Volumes,
				AuthSelectedType: hc.AuthSelectedType,
			}
		}
		warnings = append(warnings, "harnesses is deprecated; renamed to harness_configs with a required 'harness' field")
	}

	// Adapt Profiles
	if legacy.Profiles != nil {
		vs.Profiles = make(map[string]V1ProfileConfig, len(legacy.Profiles))
		for name, pc := range legacy.Profiles {
			profile := V1ProfileConfig{
				Runtime:   pc.Runtime,
				Volumes:   pc.Volumes,
				Resources: pc.Resources,
			}
			// Convert HarnessOverride → V1HarnessOverride (camelCase → snake_case
			// tags). Field-by-field, not a type conversion: the legacy struct has
			// no ImagePullPolicy (that field is versioned-settings-only), so the
			// two types no longer share an identical field set.
			if pc.HarnessOverrides != nil {
				profile.HarnessOverrides = make(map[string]V1HarnessOverride, len(pc.HarnessOverrides))
				for hk, ho := range pc.HarnessOverrides {
					profile.HarnessOverrides[hk] = V1HarnessOverride{
						Image:            ho.Image,
						User:             ho.User,
						Env:              ho.Env,
						Volumes:          ho.Volumes,
						AuthSelectedType: ho.AuthSelectedType,
						Resources:        ho.Resources,
					}
				}
			}
			vs.Profiles[name] = profile
		}
	}

	// Warn about Bucket config
	if legacy.Bucket != nil && (legacy.Bucket.Provider != "" || legacy.Bucket.Name != "" || legacy.Bucket.Prefix != "") {
		warnings = append(warnings, "bucket config is deprecated; will consolidate into server.storage")
	}

	return vs, warnings
}

// convertVersionedToLegacy maps VersionedSettings back to legacy Settings.
// settingsViewOf builds the LoadSettings view on it.
func convertVersionedToLegacy(vs *VersionedSettings) *Settings {
	if vs == nil {
		return &Settings{}
	}

	s := &Settings{
		ActiveProfile:   vs.ActiveProfile,
		DefaultTemplate: vs.DefaultTemplate,
		WorkspacePath:   vs.WorkspacePath,
	}

	// Convert Hub
	if vs.Hub != nil {
		s.Hub = &HubClientConfig{
			Enabled:   vs.Hub.Enabled,
			Linked:    vs.Hub.Linked,
			Endpoint:  vs.Hub.Endpoint,
			ProjectID: vs.Hub.ProjectID,
			LocalOnly: vs.Hub.LocalOnly,
		}
	}

	// Map broker identity fields from v1 Server.Broker back to legacy Hub
	if vs.Server != nil && vs.Server.Broker != nil {
		if s.Hub == nil {
			s.Hub = &HubClientConfig{}
		}
		if vs.Server.Broker.BrokerID != "" {
			s.Hub.BrokerID = vs.Server.Broker.BrokerID
		}
		if vs.Server.Broker.BrokerToken != "" {
			s.Hub.BrokerToken = vs.Server.Broker.BrokerToken
		}
		if vs.Server.Broker.BrokerNickname != "" {
			s.Hub.BrokerNickname = vs.Server.Broker.BrokerNickname
		}
	}

	// Convert CLI
	if vs.CLI != nil {
		s.CLI = &CLIConfig{
			AutoHelp: vs.CLI.AutoHelp,
		}
	}

	// Convert Runtimes — drop Type field
	if vs.Runtimes != nil {
		s.Runtimes = make(map[string]RuntimeConfig, len(vs.Runtimes))
		for name, rc := range vs.Runtimes {
			s.Runtimes[name] = RuntimeConfig{
				Host:      rc.Host,
				Context:   rc.Context,
				Namespace: rc.Namespace,
				Env:       rc.Env,
				Sync:      rc.Sync,
			}
		}
	}

	// Convert HarnessConfigs → Harnesses — drop new fields (Model, Args, Harness)
	if vs.HarnessConfigs != nil {
		s.Harnesses = make(map[string]HarnessConfig, len(vs.HarnessConfigs))
		for name, hc := range vs.HarnessConfigs {
			s.Harnesses[name] = HarnessConfig{
				Image:            hc.Image,
				User:             hc.User,
				Env:              hc.Env,
				Volumes:          hc.Volumes,
				AuthSelectedType: hc.AuthSelectedType,
			}
		}
	}

	// Convert Profiles — drop new fields (DefaultTemplate, DefaultHarnessConfig)
	// Convert V1HarnessOverride → HarnessOverride (snake_case → camelCase tags)
	if vs.Profiles != nil {
		s.Profiles = make(map[string]ProfileConfig, len(vs.Profiles))
		for name, pc := range vs.Profiles {
			profile := ProfileConfig{
				Runtime:   pc.Runtime,
				Volumes:   pc.Volumes,
				Resources: pc.Resources,
			}
			// Field-by-field, not a type conversion: V1HarnessOverride carries
			// ImagePullPolicy, which the legacy HarnessOverride has no room for
			// (and doesn't need — it's not part of the live resolution path).
			if pc.HarnessOverrides != nil {
				profile.HarnessOverrides = make(map[string]HarnessOverride, len(pc.HarnessOverrides))
				for hk, ho := range pc.HarnessOverrides {
					profile.HarnessOverrides[hk] = HarnessOverride{
						Image:            ho.Image,
						User:             ho.User,
						Env:              ho.Env,
						Volumes:          ho.Volumes,
						AuthSelectedType: ho.AuthSelectedType,
						Resources:        ho.Resources,
					}
				}
			}
			s.Profiles[name] = profile
		}
	}

	return s
}

// detectDirSettingsFormat checks a single directory's settings file (NOT the
// hierarchy — no project resolution, no walking up from anywhere) to
// determine whether it uses the versioned format. Returns (false, false) if
// dir is empty, has no settings file, or the file cannot be read.
//
// Extracted from detectHierarchyFormat (which uses this for both its global
// and project checks) so that a caller needing a strictly single-file,
// global-only answer — detectGlobalSettingsFormatOnly, round 6 addendum —
// can get one without going anywhere near resolveEffectiveProjectPath.
func detectDirSettingsFormat(dir string) (hasVersioned bool, missingSchemaVersion bool) {
	if dir == "" {
		return false, false
	}
	path := GetSettingsPath(dir)
	if path == "" {
		return false, false
	}
	data, err := readSettingsFileSafe(dir, path)
	if err != nil {
		return false, false
	}
	version, _ := DetectSettingsFormat(data)
	if version == "" {
		return false, false
	}
	var raw map[string]interface{}
	hasExplicitVersion := false
	if err := unmarshalSettingsYAML(data, &raw); err == nil && raw != nil {
		_, hasExplicitVersion = raw["schema_version"]
	}
	return true, !hasExplicitVersion
}

// detectHierarchyFormat checks settings files in the global and project directories
// to determine if any user file uses the versioned format.
// Returns:
//   - hasVersioned: true if any user file is versioned (has schema_version or v1 structural indicators)
//   - missingSchemaVersion: true if versioned was detected via v1 structural indicators only (schema_version absent)
func detectHierarchyFormat(projectPath string) (hasVersioned bool, missingSchemaVersion bool) {
	// Check global settings
	globalDir, _ := GetGlobalDir()
	if hv, missing := detectDirSettingsFormat(globalDir); hv {
		return true, missing
	}

	// Check project settings
	effectiveProjectPath := resolveEffectiveProjectPath(projectPath)
	if effectiveProjectPath != "" && effectiveProjectPath != globalDir {
		if hv, missing := detectDirSettingsFormat(effectiveProjectPath); hv {
			return true, missing
		}
	}

	return false, false
}

// settingsCandidateDirs returns the directories that may contain user settings
// files (global and project), used to scan for files missing schema_version.
func settingsCandidateDirs(projectPath string) []string {
	var dirs []string
	globalDir, _ := GetGlobalDir()
	if globalDir != "" {
		dirs = append(dirs, globalDir)
	}
	if effectiveProjectPath := resolveEffectiveProjectPath(projectPath); effectiveProjectPath != "" {
		// Avoid duplicates if project path == global dir.
		if effectiveProjectPath != globalDir {
			dirs = append(dirs, effectiveProjectPath)
		}
	}
	return dirs
}

// LoadEffectiveSettings loads the effective settings for projectPath through
// LoadVersionedSettings' layers, whatever the format of each file: a
// legacy-format file is converted to the v1 shape at its own layer (see
// loadLegacySettingsLayer). Returns (settings, deprecation_warnings, error):
// the warnings name a versioned file that lacks schema_version, a file with
// no recognized format, and every legacy key a converted file still uses.
func LoadEffectiveSettings(projectPath string) (*VersionedSettings, []string, error) {
	return loadEffectiveSettings(projectPath, true)
}

// loadEffectiveSettings is LoadEffectiveSettings; withGlobalOverlay false
// skips the installed global settings overlay, for a caller that applies a
// stored set of its own (ProfileCatalogView).
func loadEffectiveSettings(projectPath string, withGlobalOverlay bool) (*VersionedSettings, []string, error) {
	hasVersioned, missingSchemaVersion := detectHierarchyFormat(projectPath)
	vs, res, err := loadVersionedSettings(projectPath, versionedLoadOptions{withDefaults: true})
	if err != nil {
		return nil, nil, fmt.Errorf("loading versioned settings: %w", err)
	}

	var warnings []string
	if hasVersioned && missingSchemaVersion {
		warnings = append(warnings, missingSchemaVersionWarning)
	}
	if !hasVersioned {
		// A settings file with real content but no schema_version, no
		// harnesses key and no v1 runtime indicator may not load correctly
		// in future versions.
		warnings = append(warnings, unrecognizedSettingsFormatWarnings(projectPath)...)
	}
	warnings = append(warnings, res.legacyWarnings...)

	// Apply DB-backed settings overlay (co-located hub+broker mode).
	// DB values win over file values for runtimes, profiles, harness_configs.
	if o := globalOverlay; o != nil && withGlobalOverlay {
		o.Apply(vs)
	}
	warnings = append(warnings, HarnessArgsIgnoredWarnings(vs.HarnessConfigs)...)
	warnings = append(warnings, ShellHarnessIgnoredWarnings(vs.HarnessConfigs, vs.Profiles)...)
	return vs, warnings, nil
}

// unrecognizedSettingsFormatWarnings returns a warning for each settings
// file of projectPath's hierarchy that has real content but neither
// schema_version nor any recognized format indicator.
func unrecognizedSettingsFormatWarnings(projectPath string) []string {
	var warnings []string
	for _, dir := range settingsCandidateDirs(projectPath) {
		path := GetSettingsPath(dir)
		if path == "" {
			continue
		}
		data, err := readSettingsFileSafe(dir, path)
		if err != nil || len(data) == 0 {
			continue
		}
		version, isLegacy := DetectSettingsFormat(data)
		if version != "" || isLegacy {
			// File was recognized — not silently ignored.
			continue
		}
		// Parse to check for real keys.
		var raw map[string]interface{}
		if err := unmarshalSettingsYAML(data, &raw); err != nil || len(raw) == 0 {
			continue
		}
		warnings = append(warnings, fmt.Sprintf(
			"settings file %s has no schema_version field and no recognized format indicators. Add 'schema_version: \"1\"' as the first line for reliable versioned settings loading; without it, settings may not load correctly in future versions.",
			path,
		))
	}
	return warnings
}

// LoadGlobalSettings loads settings from the broker's global directory
// (~/.scion) ONLY — no project-level file is merged on top, regardless of
// the calling process's current working directory.
//
// This is deliberately NOT the same as LoadEffectiveSettings(""): an empty
// projectPath does not mean "global only". resolveEffectiveProjectPath("")
// calls FindProjectRoot(), which walks up from os.Getwd() and, if the
// process happens to be running inside a project checkout (the common case
// for `scion start` run from a repo, or a broker started from a project
// directory), merges that project's settings.yaml on top of global (design
// deploy-config-explore round 2 review findings C1/S-F2). Passing the
// global directory explicitly short-circuits that: with projectPath equal
// to the global directory, LoadVersionedSettings's project-layer steps are
// skipped entirely (they each check projectPath != globalDir).
//
// Use this for any Layer-0, global-only setting (see
// opsettings/koanf.go's layer0Prefixes) that must not be overridable by a
// project's settings.yaml — for example server.shared_dir_storage, which
// must not let a project (including in-repo settings.yaml content from a
// cloned repository) redirect where its shared directories are mounted.
//
// Round 6 addendum (nfs-gke UAT blocker, hy-em/hy-rev-6/hy-aud-6): this read
// is now a fully dedicated, standalone loader (loadGlobalSettingsOnly,
// below) rather than a call into LoadEffectiveSettings/LoadVersionedSettings,
// for two independent reasons found in the same round:
//
//  1. Env-free. Those functions all merge koanf's SCION_ environment
//     provider unconditionally. There is no env mapping for
//     server.shared_dir_storage itself, so an env-free read of the file is
//     semantically identical for this setting — but koanf's env provider
//     merges EVERY SCION_* variable present in the broker's process
//     environment, not just ones this setting cares about, and unmarshals
//     the merged result as a single struct. A broker env can contain
//     SCION_* variables with no business being here at all (the ii2 hub's
//     own 21-variable set, findings/ii2-hub-env-names.txt, or an
//     in-container helper var like SCION_AUTO_EXPOSE_PORTS) whose mapped
//     key happens to collide with a struct-typed field elsewhere in
//     VersionedSettings — e.g. SCION_AUTO_EXPOSE_PORTS maps to the bare key
//     "auto_expose_ports", and koanf's Unmarshal fails outright if that
//     collides with a nested map/struct. Before this fix, such a collision
//     made the ENTIRE global settings load fail to decode, and because
//     GlobalSettingsMentions found "shared_dir_storage" in the raw file
//     bytes (an unrelated part of the same file), every agent Start failed
//     closed — even though the operator's shared_dir_storage config was
//     never at risk and nothing about it depends on any environment
//     variable. This is not hypothetical: it reproduces in any shell/agent
//     container that happens to export SCION_AUTO_EXPOSE_PORTS or similar.
//  2. Global-only, for real this time. resolveEffectiveProjectPath, called
//     internally by LoadVersionedSettings and detectHierarchyFormat, treats WHATEVER path it is given as if it
//     might be a project directory: if ~/.scion itself contains a
//     project-id file (plausible — a broker's ~/.scion can
//     double as its own hub-side project identity), it resolves to
//     GetProjectConfigDir(globalDir), i.e.
//     ~/.scion/project-configs/<slug>__<id>/.scion — a completely
//     unrelated project's split-storage settings.yaml — and merges it on
//     top. That defeats the entire point of "global-only, a project's
//     settings.yaml cannot override this", which is this setting's core
//     security property (see the CWD-independence paragraph above).
//
// loadGlobalSettingsOnly therefore reads ONLY GetSettingsPath(GetGlobalDir())
// (plus embedded defaults): no resolveEffectiveProjectPath, no
// GetProjectConfigDir, no SCION_ environment provider, no DB-backed
// settings overlay. Every other property is unchanged: global-only (still
// via GetGlobalDir), CWD-independent, legacy-format detection (via
// GlobalSettingsIsLegacyFormat, itself rewritten the same way — see its doc
// comment), the 6' malformed-file substring heuristic, and
// v1-loader-authoritative behavior for a successfully-parsed file.
func LoadGlobalSettings() (*VersionedSettings, []string, error) {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return nil, nil, fmt.Errorf("resolving global settings directory: %w", err)
	}
	return loadGlobalSettingsOnly(globalDir)
}

// PlacementErrors returns a copy of the settings paths whose Kubernetes
// placement is malformed or invalid in the Hub-stored runtimes and profiles
// these settings were built from (SettingsOverlay.Apply): the findings
// always belong to the same applied maps. Nil when there are none or no
// overlay was applied.
func (vs *VersionedSettings) PlacementErrors() []string {
	if vs == nil {
		return nil
	}
	return slices.Clone(vs.placementErrors)
}

// LoadGlobalSettingsWithOverlay is LoadGlobalSettings plus the
// process-wide DB settings overlay (co-located hub and broker), which
// replaces the runtimes, profiles, harness_configs and image_registry
// sections with the hub's stored values. No project-level settings file is
// ever merged, so a project still cannot set a value read from here. The
// overlay is read on every call, so a change made through the hub settings
// API applies to the next call without a restart. The returned settings
// are a fresh copy; the overlay itself is never modified.
func LoadGlobalSettingsWithOverlay() (*VersionedSettings, []string, error) {
	vs, warnings, err := LoadGlobalSettings()
	if err != nil {
		return nil, warnings, err
	}
	if o := globalOverlay; o != nil && vs != nil {
		o.Apply(vs)
	}
	return vs, warnings, nil
}

// GlobalSettingsMentions reports whether the RAW bytes of the global
// settings file (read directly, without parsing) contain substr. Intended
// for a caller that has already failed to parse the global settings file
// via LoadGlobalSettings and needs to decide whether the operator likely
// intended to configure a specific Layer-0 setting — round 3 review
// disposition 6': failing closed on every malformed global settings file
// would regress every deployment with a default shared-dir scratchpad, even
// ones that never configured server.shared_dir_storage. Checking for the
// raw key name lets a caller fail closed only when the setting in question
// was plausibly in play, and otherwise degrade the way `main` already does.
//
// Returns false — "assume not configured" — if the global directory or its
// settings file cannot be resolved or read; a caller in that situation is
// already handling a read/parse error itself and should not additionally
// fail closed because of an unrelated problem finding the raw bytes.
func GlobalSettingsMentions(substr string) bool {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return false
	}
	path := GetSettingsPath(globalDir)
	if path == "" {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return strings.Contains(string(data), substr)
}

// GlobalSettingsIsLegacyFormat reports whether the global settings file was
// loaded via the legacy (pre-schema_version) format, as opposed to a
// well-formed versioned (schema_version: "1") file.
//
// Round 5 review finding C1=T1=S-L2: GlobalSettingsMentions' raw substring
// check is a deliberately crude heuristic, accepted ONLY for a global
// settings file that failed to parse at all (round 3 disposition 6' — see
// GlobalSettingsMentions' doc comment). It must not also be applied to a
// file that DID load successfully as a v1 file: a well-formed v1 file with,
// say, a commented-out "# shared_dir_storage:" block mentions the substring
// but was not configured, and the loader — not a substring match — is
// authoritative for what a successfully-parsed file means. Callers must
// gate any GlobalSettingsMentions-based fail-closed decision on this
// function returning true, so that a successfully-loaded v1 file's absence
// of a parsed block is trusted at face value, exactly like main.
//
// This calls detectDirSettingsFormat directly on GetGlobalDir(), NOT
// detectHierarchyFormat(globalDir) as an earlier version of this function
// did. Round 6 addendum (hy-aud-6): detectHierarchyFormat(globalDir) is NOT
// actually global-only — it calls resolveEffectiveProjectPath(globalDir)
// internally, which treats the global directory as if it might itself be a
// project directory and, if ~/.scion contains a project-id
// file, resolves to a completely unrelated project's split-storage
// settings.yaml under ~/.scion/project-configs/<slug>__<id>/.scion and
// merges its format in too. detectDirSettingsFormat never calls
// resolveEffectiveProjectPath or GetProjectConfigDir, so this function now
// keys the legacy-format decision off the global settings file alone, with
// no project layer involved at all — matching LoadGlobalSettings' own
// global-only, project-free read exactly (see loadGlobalSettingsOnly).
//
// Returns true — "treat as legacy" — if the global directory cannot be
// resolved at all, since there is then no versioned file to trust as
// authoritative and the caller's substring-based fallback is the only
// remaining signal.
func GlobalSettingsIsLegacyFormat() bool {
	globalDir, err := GetGlobalDir()
	if err != nil {
		return true
	}
	hasVersioned, _ := detectDirSettingsFormat(globalDir)
	return !hasVersioned
}

// loadGlobalSettingsOnly loads the broker's global settings file — and
// ONLY that file, GetSettingsPath(globalDir), plus embedded defaults — into
// a VersionedSettings struct. It is entirely independent of
// LoadVersionedSettings/LoadEffectiveSettings: no
// resolveEffectiveProjectPath, no GetProjectConfigDir, no SCION_
// environment provider, no DB-backed settings overlay. See
// LoadGlobalSettings' doc comment for why (round 6 addendum). A
// legacy-format file is converted at its own layer (loadLegacySettingsLayer);
// the missing-schema_version warning is decided by detectDirSettingsFormat
// on this same single file, matching GlobalSettingsIsLegacyFormat exactly.
func loadGlobalSettingsOnly(globalDir string) (*VersionedSettings, []string, error) {
	hasVersioned, missingSchemaVersion := detectDirSettingsFormat(globalDir)

	vs, legacyWarnings, err := loadVersionedSettingsFileOnly(globalDir)
	if err != nil {
		return nil, nil, fmt.Errorf("loading versioned settings: %w", err)
	}
	var warnings []string
	if hasVersioned && missingSchemaVersion {
		warnings = append(warnings, missingSchemaVersionWarning)
	}
	warnings = append(warnings, legacyWarnings...)
	return vs, warnings, nil
}

// loadVersionedSettingsFileOnly (the helper loadGlobalSettingsOnly calls)
// lives in koanf.go, next to loadSettingsFile.

// MigrationResult reports what happened during a migration.
type MigrationResult struct {
	Path             string   `json:"path"`               // settings file that was migrated
	BackupPath       string   `json:"backup_path"`        // path of backup file created
	Format           string   `json:"format"`             // "legacy" or "versioned" (already up-to-date)
	Warnings         []string `json:"warnings"`           // deprecation warnings from AdaptLegacySettings
	ServerMigrated   bool     `json:"server_migrated"`    // true if server.yaml was merged into settings
	ServerBackupPath string   `json:"server_backup_path"` // path of server.yaml backup created
	WasJSON          bool     `json:"was_json"`           // true if source was .json format
	Skipped          bool     `json:"skipped"`            // true if file was already versioned or missing
	SkipReason       string   `json:"skip_reason"`        // reason for skipping
}

// loadSingleFileVersioned loads a single settings file from dir into a VersionedSettings struct.
// Unlike LoadVersionedSettings, this does NOT merge defaults, global settings, or env vars.
// It reads only the file at the given directory, which is needed for UpdateVersionedSetting
// to avoid clobbering other layers.
func LoadSingleFileVersioned(dir string) (*VersionedSettings, error) {
	return loadSingleFileVersioned(nil, dir)
}

// loadSingleFileVersioned is LoadSingleFileVersioned; held is the settings
// lock for dir when the caller holds it (the legacy-key migration then
// writes under it), else nil.
func loadSingleFileVersioned(held *SettingsLock, dir string) (*VersionedSettings, error) {
	if err := checkProjectSettingsNoSymlink(dir); err != nil {
		return nil, err
	}
	settingsPath := GetSettingsPath(dir)
	if settingsPath == "" {
		// No file exists yet — return empty versioned settings
		return &VersionedSettings{SchemaVersion: "1"}, nil
	}

	// Migrate any legacy hub.grove_id key to hub.project_id in place before
	// reading, so the parse below sees the canonical key directly. override
	// covers the case where the rewrite could not happen (read-only
	// filesystem, not owner): the value to use in memory for this call.
	_, override := migrateProjectSettingsFileHeld(settingsPath, held)

	data, err := readSettingsFileSafe(dir, settingsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", settingsPath, err)
	}

	var vs VersionedSettings
	ext := filepath.Ext(settingsPath)
	if ext == ".json" {
		if err := json.Unmarshal(data, &vs); err != nil {
			return nil, fmt.Errorf("failed to parse JSON settings at %s: %w", settingsPath, err)
		}
	} else {
		if err := unmarshalSettingsYAML(data, &vs); err != nil {
			return nil, fmt.Errorf("failed to parse YAML settings at %s: %w", settingsPath, err)
		}
	}
	applyHarnessConfigMapAuthTypeDefaults(vs.HarnessConfigs)

	// Ensure schema_version is set
	if vs.SchemaVersion == "" {
		vs.SchemaVersion = "1"
	}

	if override != "" && (vs.Hub == nil || vs.Hub.ProjectID == "") {
		if vs.Hub == nil {
			vs.Hub = &V1HubClientConfig{}
		}
		vs.Hub.ProjectID = override
	}

	return &vs, nil
}

// UpdateVersionedSetting updates a specific setting key in a v1 versioned settings file.
// It edits only the single file at dir (not merged settings) and maps legacy key names
// to their v1 equivalents (hub.brokerId -> server.broker.broker_id, project_id ->
// hub.project_id, ...).
//
// A YAML file is edited in place: only the target key changes, so comments, key order,
// unknown keys and formatting elsewhere in the file survive. The file is not rewritten
// when the value is already set, and is otherwise replaced atomically. A JSON file goes
// through the struct round-trip in updateVersionedSettingStruct, which saves back to the
// same file name.
//
// Fallback cliff: if a node on the edited YAML path is an alias, carries an anchor, or
// is a mapping with a key the edit cannot match by name (a merge key, an alias key, a
// non-scalar key or a key that decodes to other text; see hasYAMLOpaqueKey), an
// in-place edit could change other keys or miss the decoded ones. The whole file is
// then rewritten from the struct instead, which loses comments and unknown keys and
// reorders keys (logged at debug level).
func UpdateVersionedSetting(dir string, key string, value string) error {
	// The layer-independent part of the write policy, before any read:
	// global=true skips the layer rule, which needs the scope only
	// UpdateSetting knows.
	if err := ValidateSettingWrite(key, true); err != nil {
		return err
	}

	// Held from the first read to the rename (see LockSettingsDir).
	lock, err := LockSettingsDir(dir)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	return updateVersionedSettingLocked(lock, dir, key, value)
}

// updateVersionedSettingLocked is UpdateVersionedSetting for a caller that
// already holds the settings lock for dir.
func updateVersionedSettingLocked(lock *SettingsLock, dir string, key string, value string) error {
	settingsPath := GetSettingsPath(dir)
	if filepath.Ext(settingsPath) == ".json" {
		return updateVersionedSettingStruct(lock, dir, key, value)
	}
	edit, err := versionedSettingEditFor(key, value)
	if err != nil {
		return err
	}
	err = updateVersionedSettingYAML(lock, dir, settingsPath, edit)
	if errors.Is(err, errYAMLEditThroughAlias) {
		slog.Debug("settings: alias, anchor or key the edit cannot match by name on the edited path; rewriting the whole file from the struct (comments and unknown keys are lost)",
			"path", settingsPath, "key", key)
		return updateVersionedSettingStruct(lock, dir, key, value)
	}
	return err
}

// versionedSettingEdit is the v1 YAML edit that UpdateVersionedSetting makes
// for one key: set path to value, or delete path when value is nil (an empty
// string for an omitempty field).
type versionedSettingEdit struct {
	path  []string
	value *yamlv3.Node
}

// versionedSettingKey describes where a settable key lives in the v1 file.
type versionedSettingKey struct {
	path   []string
	isBool bool
}

// versionedSettingKeys maps every key UpdateVersionedSetting accepts (other
// than the project ID aliases and hub_connections.*) to its v1 path. It must
// stay in step with the switch in updateVersionedSettingStruct; the
// TestUpdateVersionedSetting_MatchesStructPath table test enforces that.
var versionedSettingKeys = map[string]versionedSettingKey{
	"active_profile":           {path: []string{"active_profile"}},
	"default_template":         {path: []string{"default_template"}},
	"default_harness_config":   {path: []string{"default_harness_config"}},
	"workspace_path":           {path: []string{"workspace_path"}},
	"image_registry":           {path: []string{"image_registry"}},
	"image_tag":                {path: []string{"image_tag"}},
	"cli.autohelp":             {path: []string{"cli", "autohelp"}, isBool: true},
	"cli.mode":                 {path: []string{"cli", "mode"}},
	"cli.update.source":        {path: []string{"cli", "update", "source"}},
	"cli.update.channel":       {path: []string{"cli", "update", "channel"}},
	"cli.update.pin":           {path: []string{"cli", "update", "pin"}},
	"cli.update.auto_check":    {path: []string{"cli", "update", "auto_check"}, isBool: true},
	"cli.update.auto_apply":    {path: []string{"cli", "update", "auto_apply"}, isBool: true},
	"cli.update.github_repo":   {path: []string{"cli", "update", "github_repo"}},
	"cli.update.hub":           {path: []string{"cli", "update", "hub"}},
	"hub.enabled":              {path: []string{"hub", "enabled"}, isBool: true},
	"hub.linked":               {path: []string{"hub", "linked"}, isBool: true},
	"hub.endpoint":             {path: []string{"hub", "endpoint"}},
	"hub.local_only":           {path: []string{"hub", "local_only"}, isBool: true},
	"hub.brokerId":             {path: []string{"server", "broker", "broker_id"}},
	"hub.brokerToken":          {path: []string{"server", "broker", "broker_token"}},
	"hub.brokerNickname":       {path: []string{"server", "broker", "broker_nickname"}},
	"server.auth.display_name": {path: []string{"server", "auth", "display_name"}},
	"server.auth.email":        {path: []string{"server", "auth", "email"}},
	"server.auth.username":     {path: []string{"server", "auth", "username"}},
	"use_host_credentials":     {path: []string{"use_host_credentials"}, isBool: true},
}

// versionedSettingEditFor returns the edit UpdateVersionedSetting makes for
// key=value. Typing matches the struct path: booleans are true only for the
// exact string "true", and every string field is omitempty, so an empty
// string removes the key.
func versionedSettingEditFor(key, value string) (versionedSettingEdit, error) {
	var k versionedSettingKey
	switch {
	case projectkeys.IsProjectIDConfigKey(key) || projectkeys.IsHubProjectIDConfigKey(key):
		k = versionedSettingKey{path: []string{"hub", "project_id"}}
	default:
		var ok bool
		if k, ok = versionedSettingKeys[key]; !ok {
			return versionedSettingEdit{}, fmt.Errorf("unknown or complex setting key: %s (manual edit recommended for registries)", key)
		}
	}
	edit := versionedSettingEdit{path: k.path}
	switch {
	case k.isBool:
		edit.value = newYAMLBoolScalar(value == "true")
	case value != "":
		edit.value = newYAMLStringScalar(value)
	}
	return edit, nil
}

// updateVersionedSettingYAML applies edit to the YAML settings file at
// settingsPath (or creates dir/settings.yaml when settingsPath is empty).
func updateVersionedSettingYAML(lock *SettingsLock, dir, settingsPath string, edit versionedSettingEdit) error {
	if err := checkProjectSettingsNoSymlink(dir); err != nil {
		return err
	}
	targetPath := settingsPath
	var orig []byte
	var override string
	if targetPath == "" {
		if !isGlobalDirEntry(dir) {
			d, err := openCreateScionDir(dir, 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
			if err != nil {
				return fmt.Errorf("failed to create directory %s: %w", dir, err)
			}
			_ = d.Close()
		} else if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
		targetPath = newSettingsFilePath(dir)
	} else {
		// Same legacy hub.grove_id migration LoadSingleFileVersioned runs,
		// under the lock this write holds.
		_, override = migrateProjectSettingsFileHeld(targetPath, lock)
		var err error
		if orig, err = readSettingsFileSafe(dir, targetPath); err != nil {
			return fmt.Errorf("failed to read %s: %w", targetPath, err)
		}
	}

	doc, err := parseYAMLMappingDocument(orig)
	if err != nil {
		return fmt.Errorf("failed to parse YAML settings at %s: %w", targetPath, err)
	}
	// Refuse to edit a file the struct loader would reject, as before.
	var vs VersionedSettings
	if err := decodeSettingsYAMLNode(doc, &vs); err != nil {
		return fmt.Errorf("failed to parse YAML settings at %s: %w", targetPath, err)
	}
	root := doc.Content[0]
	indent := detectYAMLIndent(root)

	// fullEncode marks edits beyond the single key, which the byte-level
	// splice does not cover.
	fullEncode := len(orig) == 0
	if _, sv := findMapKey(root, "schema_version"); sv == nil || isYAMLNull(sv) || (sv.Kind == yamlv3.ScalarNode && sv.Value == "") {
		if sv != nil {
			deleteMapKey(root, "schema_version")
		}
		svKey := newYAMLStringScalar("schema_version")
		if len(root.Content) > 0 {
			// Keep a file's leading comment at the top of the file.
			svKey.HeadComment, root.Content[0].HeadComment = root.Content[0].HeadComment, ""
		}
		root.Content = append([]*yamlv3.Node{svKey, newYAMLStringScalar("1")}, root.Content...)
		fullEncode = true
	}
	if override != "" && (vs.Hub == nil || vs.Hub.ProjectID == "") {
		if _, err := setYAMLPath(root, []string{"hub", "project_id"}, newYAMLStringScalar(override)); err != nil {
			return err
		}
		fullEncode = true
	}

	var changed bool
	if edit.value == nil {
		changed, err = deleteYAMLPath(root, edit.path)
	} else {
		changed, err = setYAMLPath(root, edit.path, edit.value)
	}
	if err != nil {
		return fmt.Errorf("failed to update %s: %w", targetPath, err)
	}
	if !changed && !fullEncode {
		return nil
	}

	// Both candidate outputs must decode to exactly the edited tree's data.
	// Only the first YAML document is parsed, compared and re-encoded, so a
	// full re-encode drops any later documents, as the struct path always
	// did; loaders ignore them. A splice keeps them.
	var want interface{}
	if err := doc.Decode(&want); err != nil {
		return fmt.Errorf("failed to decode edited settings: %w", err)
	}
	out, err := encodeSettingsYAML(doc, indent)
	if err != nil {
		return fmt.Errorf("failed to marshal versioned settings: %w", err)
	}
	if !fullEncode {
		if spliced, ok := spliceVersionedSettingEdit(orig, edit, indent); ok && yamlDecodesTo(spliced, want) && decodeVersionedSettingsYAML(spliced) == nil {
			out = spliced
		}
	}
	if !yamlDecodesTo(out, want) {
		return fmt.Errorf("refusing to write %s: the re-encoded settings do not round-trip; change %s by editing the file", targetPath, strings.Join(edit.path, "."))
	}
	// Generic data equality is weaker than loadability (an alias key can
	// duplicate a struct field without a duplicate map key), so the output
	// must also decode into VersionedSettings without error, as the input did.
	if err := decodeVersionedSettingsYAML(out); err != nil {
		return fmt.Errorf("refusing to write %s: the updated settings would not load: %w; change %s by editing the file", targetPath, err, strings.Join(edit.path, "."))
	}
	if bytes.Equal(out, orig) {
		return nil
	}
	return writeSettingsFileAtomic(lock, targetPath, out)
}

// decodeVersionedSettingsYAML reports whether data decodes into a
// VersionedSettings, as LoadSingleFileVersioned decodes a YAML file.
func decodeVersionedSettingsYAML(data []byte) error {
	var vs VersionedSettings
	return unmarshalSettingsYAML(data, &vs)
}

// encodeSettingsYAML is encodeYAMLDocument. It is a variable so tests can
// reach the round-trip refusal in updateVersionedSettingYAML.
var encodeSettingsYAML = encodeYAMLDocument

// newSettingsFilePath returns the YAML file a settings write in dir targets
// when there is no readable settings file to write back to: settings.yaml if
// anything exists at that name (a file, or a link, possibly dangling, which
// the write follows), else a dangling settings.yml link whose target
// resolves (no loop, see resolveSettingsWriteTarget) into an existing
// directory the current user may write to (written through, keeping the
// link), else settings.yaml. Any other dangling .yml link is skipped, as
// the loaders skip it, and settings.yaml is written as before.
func newSettingsFilePath(dir string) string {
	return newSettingsFilePathWithout(dir, "")
}

// newSettingsFilePathWithout is newSettingsFilePath with the file at
// without (a path in dir, or "") treated as absent.
func newSettingsFilePathWithout(dir, without string) string {
	yamlPath := filepath.Join(dir, "settings.yaml")
	if _, err := os.Lstat(yamlPath); err == nil && yamlPath != without {
		return yamlPath
	}
	ymlPath := filepath.Join(dir, "settings.yml")
	if fi, err := os.Lstat(ymlPath); err == nil && ymlPath != without && fi.Mode()&os.ModeSymlink != 0 {
		if _, err := os.Stat(ymlPath); err != nil {
			if target, err := resolveSettingsWriteTarget(ymlPath); err == nil && dirWritable(filepath.Dir(target)) {
				return ymlPath
			}
		}
	}
	return yamlPath
}

// spliceVersionedSettingEdit applies edit to orig as a byte-level splice.
func spliceVersionedSettingEdit(orig []byte, edit versionedSettingEdit, indent int) ([]byte, bool) {
	var doc yamlv3.Node
	if err := yamlv3.Unmarshal(orig, &doc); err != nil || doc.Kind != yamlv3.DocumentNode || len(doc.Content) == 0 {
		return nil, false
	}
	if edit.value == nil {
		return spliceDeleteYAMLPath(orig, doc.Content[0], edit.path)
	}
	return spliceSetYAMLPath(orig, doc.Content[0], edit.path, edit.value, indent)
}

// writeSettingsFileAtomic atomically replaces the settings file at path. It
// is the writer for whole settings files (the exceptions are listed in
// settingsBypassAllowed in settings_bypass_guard_test.go): lock must be the
// held settings lock for the directory containing path (see
// LockSettingsDir), and the caller must have read the file it is replacing
// under that same lock.
// A symlinked settings file is followed (see resolveSettingsWriteTarget) so
// the link itself survives. If the directory refuses new files (no write
// permission, read-only mount) the file is written in place instead, as a
// plain os.WriteFile always did, so a writable file in a read-only
// directory can still be updated.
func writeSettingsFileAtomic(lock *SettingsLock, path string, data []byte) error {
	if err := lock.checkFor(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if !isGlobalDirEntry(dir) {
		d, err := openCreateScionDir(dir, 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly, ExplicitMode: true})
		if err != nil {
			return err
		}
		defer func() { _ = d.Close() }()

		leaf := filepath.Base(path)
		if err := guardSettingsFileWriteWithReader(data, func() []byte {
			if b, rerr := d.ReadFile(leaf); rerr == nil {
				return b
			}
			if alt := GetSettingsPath(dir); alt != "" && filepath.Base(alt) != leaf {
				if b, rerr := d.ReadFile(filepath.Base(alt)); rerr == nil {
					return b
				}
			}
			return nil
		}); err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if info, statErr := d.Lstat(leaf); statErr == nil {
			if scionfs.IsSymlinkOrReparse(info.Mode()) {
				return fmt.Errorf("%w: %s", scionfs.ErrSymlink, path)
			}
			if info.Mode().IsRegular() {
				mode = info.Mode().Perm()
			}
		}
		if beforeAtomicRename != nil {
			if err := beforeAtomicRename(path, path); err != nil {
				return fmt.Errorf("replace %s: %w", path, err)
			}
		}
		err = d.WriteFileAtomic(leaf, data, mode)
		if err != nil && (errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)) {
			// Preserve in-place write fallback for a writable regular single-link
			// settings file inside a read-only directory (never following links).
			if f, _, openErr := d.OpenRead(leaf); openErr == nil {
				_ = f.Close()
				if werr := os.WriteFile(path, data, mode); werr != nil {
					return fmt.Errorf("%w; in-place write also failed: %w", err, werr)
				}
				return nil
			}
		}
		return err
	}

	target, err := resolveSettingsWriteTarget(path)
	if err != nil {
		return err
	}
	if err := guardSettingsFileWriteWithReader(data, func() []byte {
		return readExistingSettingsForGuard(target)
	}); err != nil {
		return err
	}
	err = writeFileAtomic(target, data)
	if errors.Is(err, errAtomicTempCreate) && (errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)) {
		if werr := os.WriteFile(target, data, 0644); werr != nil {
			return fmt.Errorf("%w; in-place write also failed: %w", err, werr)
		}
		return nil
	}
	return err
}

// resolveSettingsWriteTarget returns the file a write to path should
// replace, following symlinks the way the kernel does so the write lands in
// the file that reads see. An existing target is resolved with
// filepath.EvalSymlinks. A dangling link is walked by hand to its final
// (missing) target, resolving each hop's parent directory physically before
// applying a relative link, so `..` in a link under a symlinked directory
// means what it means to the kernel. The write then creates that target and
// keeps the link, as os.WriteFile would. It is an error if the dangling
// target's directory does not exist.
func resolveSettingsWriteTarget(path string) (string, error) {
	if _, err := os.Stat(path); err == nil {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", fmt.Errorf("failed to resolve settings file %s: %w", path, err)
		}
		return resolved, nil
	}
	p := path
	for hops := 0; hops < 40; hops++ {
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			if p == path {
				return p, nil
			}
			physical, derr := physicalParentPath(p)
			if derr != nil {
				return "", fmt.Errorf("settings file %s is a dangling symlink to %s, which cannot be created: %w", path, p, derr)
			}
			return physical, nil
		}
		if err != nil {
			return "", fmt.Errorf("failed to inspect settings file %s: %w", p, err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			return p, nil
		}
		link, err := os.Readlink(p)
		if err != nil {
			return "", fmt.Errorf("failed to read symlink %s: %w", p, err)
		}
		if !filepath.IsAbs(link) {
			dir, _ := splitLastPathElem(p)
			parent, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return "", fmt.Errorf("failed to resolve the directory of symlink %s: %w", p, err)
			}
			// Not filepath.Join: that would clean `..` in link lexically.
			// Lstat lets the kernel resolve it, and the next hop resolves
			// the parent with EvalSymlinks.
			link = parent + string(filepath.Separator) + link
		}
		p = link
	}
	return "", fmt.Errorf("settings file %s: too many levels of symbolic links", path)
}

// splitLastPathElem splits p at its last separator without cleaning it
// (filepath.Dir would collapse `..` lexically).
func splitLastPathElem(p string) (dir, base string) {
	i := strings.LastIndex(p, string(filepath.Separator))
	if i < 0 {
		return ".", p
	}
	dir, base = p[:i], p[i+1:]
	if dir == "" {
		dir = string(filepath.Separator)
	}
	return dir, base
}

// physicalParentPath resolves the directory part of p (which may contain
// unresolved `..` after a symlink) with filepath.EvalSymlinks, which
// applies `..` to the resolved path, and rejoins the last element.
func physicalParentPath(p string) (string, error) {
	dir, base := splitLastPathElem(p)
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("%s does not name a file", p)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(resolved); err != nil {
		return "", err
	} else if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", resolved)
	}
	return filepath.Join(resolved, base), nil
}

// updateVersionedSettingStruct is the struct round-trip form of
// UpdateVersionedSetting: it loads the single file at dir into a
// VersionedSettings, sets the field and saves via saveVersionedSettingsInPlace.
// That drops comments and unknown keys, so it is only used for JSON files
// and YAML that cannot be edited in place (an alias, an anchor, or a key the
// edit cannot match by name; see hasYAMLOpaqueKey). A YAML file is
// saved back to the same path (settings.yml stays settings.yml).
func updateVersionedSettingStruct(lock *SettingsLock, dir string, key string, value string) error {
	vs, err := loadSingleFileVersioned(lock, dir)
	if err != nil {
		return err
	}

	if projectkeys.IsProjectIDConfigKey(key) || projectkeys.IsHubProjectIDConfigKey(key) {
		if vs.Hub == nil {
			vs.Hub = &V1HubClientConfig{}
		}
		vs.Hub.ProjectID = value
		return saveVersionedSettingsInPlace(lock, dir, vs)
	}

	switch key {
	// --- Direct mappings (same in both formats) ---
	case "active_profile":
		vs.ActiveProfile = value
	case "default_template":
		vs.DefaultTemplate = value
	case "default_harness_config":
		vs.DefaultHarnessConfig = value
	case "workspace_path":
		vs.WorkspacePath = value
	case "image_registry":
		vs.ImageRegistry = value
	case "image_tag":
		vs.ImageTag = value
	case "cli.autohelp":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		autohelp := value == "true"
		vs.CLI.AutoHelp = &autohelp
	case "cli.mode":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		vs.CLI.Mode = value
	case "cli.update.source":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		if vs.CLI.Update == nil {
			vs.CLI.Update = &V1CLIUpdateConfig{}
		}
		vs.CLI.Update.Source = value
	case "cli.update.channel":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		if vs.CLI.Update == nil {
			vs.CLI.Update = &V1CLIUpdateConfig{}
		}
		vs.CLI.Update.Channel = value
	case "cli.update.pin":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		if vs.CLI.Update == nil {
			vs.CLI.Update = &V1CLIUpdateConfig{}
		}
		vs.CLI.Update.Pin = value
	case "cli.update.auto_check":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		if vs.CLI.Update == nil {
			vs.CLI.Update = &V1CLIUpdateConfig{}
		}
		b := value == "true"
		vs.CLI.Update.AutoCheck = &b
	case "cli.update.auto_apply":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		if vs.CLI.Update == nil {
			vs.CLI.Update = &V1CLIUpdateConfig{}
		}
		b := value == "true"
		vs.CLI.Update.AutoApply = &b
	case "cli.update.github_repo":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		if vs.CLI.Update == nil {
			vs.CLI.Update = &V1CLIUpdateConfig{}
		}
		vs.CLI.Update.GitHubRepo = value
	case "cli.update.hub":
		if vs.CLI == nil {
			vs.CLI = &V1CLIConfig{}
		}
		if vs.CLI.Update == nil {
			vs.CLI.Update = &V1CLIUpdateConfig{}
		}
		vs.CLI.Update.Hub = value
	case "use_host_credentials":
		use := value == "true"
		vs.UseHostCredentials = &use

	// --- Hub client settings ---
	case "hub.enabled":
		if vs.Hub == nil {
			vs.Hub = &V1HubClientConfig{}
		}
		enabled := value == "true"
		vs.Hub.Enabled = &enabled
	case "hub.linked":
		if vs.Hub == nil {
			vs.Hub = &V1HubClientConfig{}
		}
		linked := value == "true"
		vs.Hub.Linked = &linked
	case "hub.endpoint":
		if vs.Hub == nil {
			vs.Hub = &V1HubClientConfig{}
		}
		vs.Hub.Endpoint = value
	case "hub.local_only":
		if vs.Hub == nil {
			vs.Hub = &V1HubClientConfig{}
		}
		localOnly := value == "true"
		vs.Hub.LocalOnly = &localOnly

	// --- Broker identity: legacy hub.broker* → v1 server.broker.* ---
	case "hub.brokerId":
		if vs.Server == nil {
			vs.Server = &V1ServerConfig{}
		}
		if vs.Server.Broker == nil {
			vs.Server.Broker = &V1BrokerConfig{}
		}
		vs.Server.Broker.BrokerID = value
	case "hub.brokerToken":
		if vs.Server == nil {
			vs.Server = &V1ServerConfig{}
		}
		if vs.Server.Broker == nil {
			vs.Server.Broker = &V1BrokerConfig{}
		}
		vs.Server.Broker.BrokerToken = value
	case "hub.brokerNickname":
		if vs.Server == nil {
			vs.Server = &V1ServerConfig{}
		}
		if vs.Server.Broker == nil {
			vs.Server.Broker = &V1BrokerConfig{}
		}
		vs.Server.Broker.BrokerNickname = value

	// --- Server auth identity ---
	case "server.auth.display_name":
		if vs.Server == nil {
			vs.Server = &V1ServerConfig{}
		}
		if vs.Server.Auth == nil {
			vs.Server.Auth = &V1AuthConfig{}
		}
		vs.Server.Auth.DisplayName = value
	case "server.auth.email":
		if vs.Server == nil {
			vs.Server = &V1ServerConfig{}
		}
		if vs.Server.Auth == nil {
			vs.Server.Auth = &V1AuthConfig{}
		}
		vs.Server.Auth.Email = value
	case "server.auth.username":
		if vs.Server == nil {
			vs.Server = &V1ServerConfig{}
		}
		if vs.Server.Auth == nil {
			vs.Server.Auth = &V1AuthConfig{}
		}
		vs.Server.Auth.Username = value

	default:
		return fmt.Errorf("unknown or complex setting key: %s (manual edit recommended for registries)", key)
	}

	return saveVersionedSettingsInPlace(lock, dir, vs)
}

// GetVersionedSettingValue retrieves a specific setting value from a VersionedSettings struct.
// It mirrors the keys supported by UpdateVersionedSetting for read access.
func GetVersionedSettingValue(vs *VersionedSettings, key string) (string, error) {
	if projectkeys.IsProjectIDConfigKey(key) || projectkeys.IsHubProjectIDConfigKey(key) {
		if vs.Hub != nil {
			return vs.Hub.ProjectID, nil
		}
		return "", nil
	}

	switch key {
	case "active_profile":
		return vs.ActiveProfile, nil
	case "default_template":
		return vs.DefaultTemplate, nil
	case "default_harness_config":
		return vs.DefaultHarnessConfig, nil
	case "workspace_path":
		return vs.WorkspacePath, nil
	case "image_registry":
		return vs.ImageRegistry, nil
	case "image_tag":
		return vs.ImageTag, nil
	case "cli.autohelp":
		if vs.CLI != nil && vs.CLI.AutoHelp != nil {
			if *vs.CLI.AutoHelp {
				return "true", nil
			}
			return "false", nil
		}
		return "", nil
	case "server.auth.display_name":
		if vs.Server != nil && vs.Server.Auth != nil {
			return vs.Server.Auth.DisplayName, nil
		}
		return "", nil
	case "server.auth.email":
		if vs.Server != nil && vs.Server.Auth != nil {
			return vs.Server.Auth.Email, nil
		}
		return "", nil
	case "server.auth.username":
		if vs.Server != nil && vs.Server.Auth != nil {
			return vs.Server.Auth.Username, nil
		}
		return "", nil
	case "cli.mode":
		if vs.CLI != nil {
			return vs.CLI.Mode, nil
		}
		return "", nil
	case "cli.update.source":
		if vs.CLI != nil && vs.CLI.Update != nil {
			return vs.CLI.Update.Source, nil
		}
		return "", nil
	case "cli.update.channel":
		if vs.CLI != nil && vs.CLI.Update != nil {
			return vs.CLI.Update.Channel, nil
		}
		return "", nil
	case "cli.update.pin":
		if vs.CLI != nil && vs.CLI.Update != nil {
			return vs.CLI.Update.Pin, nil
		}
		return "", nil
	case "cli.update.auto_check":
		if vs.CLI != nil && vs.CLI.Update != nil && vs.CLI.Update.AutoCheck != nil {
			if *vs.CLI.Update.AutoCheck {
				return "true", nil
			}
			return "false", nil
		}
		return "", nil
	case "cli.update.auto_apply":
		if vs.CLI != nil && vs.CLI.Update != nil && vs.CLI.Update.AutoApply != nil {
			if *vs.CLI.Update.AutoApply {
				return "true", nil
			}
			return "false", nil
		}
		return "", nil
	case "cli.update.github_repo":
		if vs.CLI != nil && vs.CLI.Update != nil {
			return vs.CLI.Update.GitHubRepo, nil
		}
		return "", nil
	case "cli.update.hub":
		if vs.CLI != nil && vs.CLI.Update != nil {
			return vs.CLI.Update.Hub, nil
		}
		return "", nil
	case "hub.transport.mode":
		if vs.Hub != nil && vs.Hub.Transport != nil {
			return vs.Hub.Transport.Mode, nil
		}
		return "", nil
	case "hub.transport.audience":
		if vs.Hub != nil && vs.Hub.Transport != nil {
			return vs.Hub.Transport.Audience, nil
		}
		return "", nil
	case "use_host_credentials":
		if vs.UseHostCredentials != nil {
			if *vs.UseHostCredentials {
				return "true", nil
			}
			return "false", nil
		}
		return "", nil
	case "hub.enabled":
		if vs.Hub != nil && vs.Hub.Enabled != nil {
			if *vs.Hub.Enabled {
				return "true", nil
			}
			return "false", nil
		}
		return "", nil
	case "hub.linked":
		if vs.Hub != nil && vs.Hub.Linked != nil {
			if *vs.Hub.Linked {
				return "true", nil
			}
			return "false", nil
		}
		return "", nil
	case "hub.endpoint":
		if vs.Hub != nil {
			return vs.Hub.Endpoint, nil
		}
		return "", nil
	case "hub.local_only":
		if vs.Hub != nil && vs.Hub.LocalOnly != nil {
			if *vs.Hub.LocalOnly {
				return "true", nil
			}
			return "false", nil
		}
		return "", nil
	case "hub.brokerId":
		if vs.Server != nil && vs.Server.Broker != nil {
			return vs.Server.Broker.BrokerID, nil
		}
		return "", nil
	case "hub.brokerToken":
		if vs.Server != nil && vs.Server.Broker != nil {
			return vs.Server.Broker.BrokerToken, nil
		}
		return "", nil
	case "hub.brokerNickname":
		if vs.Server != nil && vs.Server.Broker != nil {
			return vs.Server.Broker.BrokerNickname, nil
		}
		return "", nil
	}

	if name, ok := strings.CutPrefix(key, "hub_connections."); ok {
		if name, ok := strings.CutSuffix(name, ".endpoint"); ok && name != "" && !strings.Contains(name, ".") {
			if c, ok := vs.HubConnections[name]; ok {
				return c.Endpoint, nil
			}
			return "", nil
		}
	}

	if val, err, handled := getNestedMapSettingValue(vs, key); handled {
		return val, err
	}

	return "", fmt.Errorf("unknown or complex setting key: %s", key)
}

// getNestedMapSettingValue resolves dotted config-get keys of the form
// "<category>.<name>.<field>" that address a scalar field of a named entry
// inside the profiles or runtimes maps — e.g. "profiles.local.runtime" or
// "runtimes.kubernetes.namespace". handled is false when key does not match
// one of these known-category forms, in which case the caller falls back to
// its own "unknown key" error.
//
// harness_configs is deliberately not supported here even though
// VersionedSettings has a HarnessConfigs map of the same shape: harness
// configs are normally resolved from on-disk harness-config directories
// (LoadHarnessConfigDir / FindHarnessConfigDir, with template/project/global
// precedence), not merged into this map, so a settings.yaml-only lookup
// would silently miss the harness configs "scion harness-config" reports.
// Wiring config get through the same directory-aware resolution is a
// separate change; use "scion harness-config" to inspect harness configs.
//
// A nil vs returns handled=false rather than panicking on vs.Profiles or
// vs.Runtimes, so the caller's own "unknown key" error fires instead.
func getNestedMapSettingValue(vs *VersionedSettings, key string) (value string, err error, handled bool) {
	if vs == nil {
		return "", nil, false
	}
	parts := strings.SplitN(key, ".", 3)
	if len(parts) != 3 {
		return "", nil, false
	}
	name, field := parts[1], parts[2]

	switch parts[0] {
	case "profiles":
		return lookupMapEntryField(vs.Profiles, name, field, key, "profile")
	case "runtimes":
		return lookupMapEntryField(vs.Runtimes, name, field, key, "runtime")
	default:
		return "", nil, false
	}
}

// lookupMapEntryField looks up name in m and, if found, resolves field on
// the entry via lookupScalarField. label is the human-readable singular name
// of the map (e.g. "profile") used in error messages; key is the original
// dotted key, quoted back to the caller so error messages are unambiguous
// about which lookup failed.
func lookupMapEntryField[T any](m map[string]T, name, field, key, label string) (value string, err error, handled bool) {
	entry, ok := m[name]
	if !ok {
		return "", fmt.Errorf("unknown or complex setting key: %s (no %s named %q)", key, label, name), true
	}
	val, lookupErr := lookupScalarField(entry, field, key, label, name)
	return val, lookupErr, true
}

// credentialLikeFieldPattern matches koanf/yaml tag names that look like
// they hold credential material. lookupScalarField refuses any field whose
// tag matches, regardless of its Go kind, so that a future scalar field
// named e.g. "api_key" or "token" on V1ProfileConfig or V1RuntimeConfig is
// refused by name rather than rendered — see
// TestLookupScalarFieldRefusesCredentialLikeNames, which proves the refusal
// fires, and TestScalarFieldsExcludeCredentialLikeNames, a tripwire that
// fails if a matching scalar field is ever added, forcing a conscious
// decision about it rather than a silent pass-through.
//
// This is name-based coverage only: it protects fields whose tag matches
// the pattern, not the general case. A scalar field holding credential
// material under an unmatched name — e.g. "passphrase", "client_cert", or
// "signing_blob" — would still render in plaintext; nothing here can detect
// that.
var credentialLikeFieldPattern = regexp.MustCompile(`(?i)(token|secret|password|passwd|api_?key|credential|_pat$|^pat$|private_?key|ssh_?key|bearer|auth_?header)`)

// lookupScalarField finds the field on struct value v whose koanf (or yaml,
// as fallback) tag equals the first dot-separated segment of field, and
// renders it as a config-get string value.
//
// Only scalar fields (string, bool, integer, and pointers to those) are
// supported; structured fields (maps, slices, nested structs) return an
// error naming the key rather than being silently rendered or partially
// serialized, since config get has no established rendering for them. A
// field name matching credentialLikeFieldPattern is refused outright, even
// if it happens to be a plain scalar. A field parameter containing further
// dots (e.g. "cloudrun.region") means the caller asked for a path nested
// below what this lookup supports; that is reported as a "nested paths are
// not supported" error naming the first segment: as a missing field if it
// does not resolve, otherwise as a field that has no sub-fields or is not a
// scalar value.
func lookupScalarField(v interface{}, field, key, label, name string) (string, error) {
	head, nested := field, false
	if idx := strings.IndexByte(field, '.'); idx >= 0 {
		head, nested = field[:idx], true
	}

	fv, ok := findFieldByConfigTag(reflect.ValueOf(v), head)
	if !ok {
		if nested {
			return "", fmt.Errorf("unknown or complex setting key: %s (%s %q has no field %q; nested paths are not supported)", key, label, name, head)
		}
		return "", fmt.Errorf("unknown or complex setting key: %s (%s %q has no field %q)", key, label, name, head)
	}
	if credentialLikeFieldPattern.MatchString(head) {
		return "", fmt.Errorf("unknown or complex setting key: %s (field %q of %s %q looks like a credential and is not readable via config get)", key, head, label, name)
	}
	str, ok := scalarValueString(fv)
	if nested {
		if ok {
			return "", fmt.Errorf("unknown or complex setting key: %s (field %q of %s %q is a scalar value and has no sub-fields; nested paths are not supported)", key, head, label, name)
		}
		return "", fmt.Errorf("unknown or complex setting key: %s (field %q of %s %q is not a scalar value; nested paths are not supported)", key, head, label, name)
	}
	if !ok {
		return "", fmt.Errorf("unknown or complex setting key: %s (field %q of %s %q is not a scalar value)", key, field, label, name)
	}
	return str, nil
}

// configTagName returns the config-get field name for struct field f: its
// koanf tag, falling back to its yaml tag, with any trailing tag options
// (e.g. ",omitempty") stripped. It returns "" for a field with no koanf or
// yaml tag, and for one explicitly marked "-" (skip) in either tag — both of
// which are never valid config-get field names, since findFieldByConfigTag
// only matches a non-empty name.
//
// This is the single source of truth for how a struct field's tag maps to
// the field name config get resolves: findFieldByConfigTag uses it to find
// a field by name, and TestScalarFieldsExcludeCredentialLikeNames' tripwire
// uses it to enumerate the same names, so the two cannot silently diverge —
// e.g. if this function is later changed to also honor a "json" tag or an
// ",inline" option, both callers pick that up together.
// TestConfigTagName exercises the yaml fallback and the "-" skip directly,
// against a local struct, since no production field takes either path
// today.
func configTagName(f reflect.StructField) string {
	tag := f.Tag.Get("koanf")
	if tag == "" {
		tag = f.Tag.Get("yaml")
	}
	tag = strings.SplitN(tag, ",", 2)[0]
	if tag == "-" {
		return ""
	}
	return tag
}

// findFieldByConfigTag returns the value of the field in struct v whose
// configTagName (koanf tag, falling back to yaml) matches name exactly. v
// may be a struct or a (possibly nested) pointer to one; a nil pointer or a
// non-struct kind returns false rather than panicking, since
// reflect.Type.NumField panics for non-struct kinds.
//
// It does not recurse into anonymous (embedded) struct fields. Neither
// V1ProfileConfig nor V1RuntimeConfig — the only structs this is used
// against — embeds another struct today; if one of them gains an
// inline/squashed embedded field, that field's own fields become
// unreachable here and lookupScalarField reports "has no field" for them
// rather than resolving through the embed.
func findFieldByConfigTag(v reflect.Value, name string) (reflect.Value, bool) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		if tag := configTagName(t.Field(i)); tag != "" && tag == name {
			return v.Field(i), true
		}
	}
	return reflect.Value{}, false
}

// isScalarKind is the single source of truth for which Go kinds
// scalarValueString can render: string, bool, or an integer kind. Both
// branches of scalarValueString — the nil-pointer path and the concrete
// (non-nil) value path — gate on this function rather than each keeping its
// own kind list, and the test-only isScalarFieldType (classifying a static
// struct field type without a value to inspect) also calls it, so all three
// are provably in agreement: changing what counts as scalar means changing
// this one function. TestScalarKindAgreesWithScalarValueString checks that
// agreement for every reflect.Kind from Bool through UnsafePointer (except
// Pointer itself, which is exercised separately via pointer indirection),
// not just the ones currently in use, and asserts the expected scalar-ness
// of each kind independently rather than deriving it from this function.
func isScalarKind(k reflect.Kind) bool {
	switch k {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	default:
		return false
	}
}

// underlyingKind unwraps t through any levels of pointer indirection and
// returns the final (pointee) kind. Used to classify a nil pointer by its
// static type — via reflect.Type, which does not require a value to
// dereference — rather than by a reflect.Value, which cannot be dereferenced
// once nil.
func underlyingKind(t reflect.Type) reflect.Kind {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind()
}

// scalarValueString renders v as a config-get string if it is a scalar kind
// (string, bool, or integer) or a pointer to one; a nil pointer renders as
// an empty string only if it points to a scalar kind (e.g. a nil *bool).
// Maps, slices, and structs — including a nil pointer to a struct, such as
// an unset V1RuntimeConfig.CloudRun — are reported as not scalar via
// ok=false; classifying by the pointee's static type (rather than treating
// every nil pointer as scalar) means a field's scalar-ness does not depend
// on whether it happens to be set.
func scalarValueString(v reflect.Value) (s string, ok bool) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return "", isScalarKind(underlyingKind(v.Type()))
		}
		v = v.Elem()
	}
	if !isScalarKind(v.Kind()) {
		return "", false
	}
	switch v.Kind() {
	case reflect.String:
		return v.String(), true
	case reflect.Bool:
		return strconv.FormatBool(v.Bool()), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10), true
	default:
		// Unreachable: isScalarKind above already rejected every kind not
		// handled here.
		return "", false
	}
}

// SaveVersionedSettings writes a VersionedSettings struct as YAML to settings.yaml in dir
// (or through a dangling settings.yml link when settings.yaml is absent; see
// newSettingsFilePath). The file is replaced atomically, and left untouched when its
// bytes would not change.
//
// It is a blind replace: it takes the settings lock for the write only (see
// LockSettingsDir), so a caller that loaded vs from the file would lose a
// concurrent writer's change. Use LoadModifySaveVersionedSettings for a
// read-modify-write cycle.
func SaveVersionedSettings(dir string, vs *VersionedSettings) error {
	lock, err := LockSettingsDir(dir)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	return writeVersionedSettingsFile(lock, dir, newSettingsFilePath(dir), vs)
}

// saveVersionedSettingsInPlace saves vs back to the YAML settings file in
// dir it was loaded from (settings.yaml or settings.yml; the mode is kept).
// A JSON or missing file is saved like SaveVersionedSettings, to
// newSettingsFilePath(dir).
func saveVersionedSettingsInPlace(lock *SettingsLock, dir string, vs *VersionedSettings) error {
	if p := GetSettingsPath(dir); p != "" && filepath.Ext(p) != ".json" {
		return writeVersionedSettingsFile(lock, dir, p, vs)
	}
	// Not SaveVersionedSettings: callers already hold the settings lock.
	return writeVersionedSettingsFile(lock, dir, newSettingsFilePath(dir), vs)
}

// writeVersionedSettingsFile marshals vs to targetPath in dir.
func writeVersionedSettingsFile(lock *SettingsLock, dir, targetPath string, vs *VersionedSettings) error {
	if err := checkProjectSettingsNoSymlink(dir); err != nil {
		return err
	}
	if !isGlobalDirEntry(dir) {
		d, err := openCreateScionDir(dir, 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
		if err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
		_ = d.Close()
	} else if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	data, err := yamlv3.Marshal(vs)
	if err != nil {
		return fmt.Errorf("failed to marshal versioned settings: %w", err)
	}

	existing, err := readSettingsFileSafe(dir, targetPath)
	if err == nil && bytes.Equal(existing, data) {
		return nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeSettingsFileAtomic(lock, targetPath, data)
}

// storageFieldMigrationWarning is the migration warning for a project
// storage field that breaks a rule: the file is still converted, but
// `scion config validate` and a server start refuse it until it is fixed.
func storageFieldMigrationWarning(ve ValidationError) string {
	return fmt.Sprintf("%s; fix it before starting the server (scion config validate reports it, and a hub refuses to start)", ve.Error())
}

// MigrateSettingsFile migrates a single legacy settings file in dir to versioned format.
// If a server.yaml exists in the same directory, it is also merged into the settings
// under the "server" key and backed up.
// Top-level keys the legacy Settings struct does not decode (v1-only keys such
// as server and image_registry, or any unknown key) are carried into the
// migrated file unchanged; see legacyCarriedTopLevelKeys.
// If dryRun is true, no files are written.
// Returns MigrationResult describing what was (or would be) done.
func MigrateSettingsFile(dir string, dryRun bool) (*MigrationResult, error) {
	// Held from the first read to the final write, so the read, backup
	// and write are one step for every writer (see LockSettingsDir).
	lock, err := LockSettingsDir(dir)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	return migrateSettingsFileLocked(lock, dir, dryRun)
}

// migrateStepHook, when set by a test, is called at each step of a
// migration that changes files, so the test can check what a reader sees.
var migrateStepHook func(step string)

// migrateSettingsFileLocked is MigrateSettingsFile for a caller that already
// holds the settings lock for dir. Nothing below takes the lock again.
//
// The new file is written before the original is moved out of the way, so
// a reader (readers do not take the lock) always finds either the original
// or the migrated settings file, never none: the backup is a hard link to
// the original (a copy where links are not supported; a new link with the
// same target when the original is a symlink), the migrated file then
// atomically replaces the original or is written beside it, and only then
// is an original under another name removed.
func migrateSettingsFileLocked(lock *SettingsLock, dir string, dryRun bool) (*MigrationResult, error) {
	if err := checkProjectSettingsNoSymlink(dir); err != nil {
		return nil, err
	}
	result := &MigrationResult{}

	// 1. Find settings file
	settingsPath := GetSettingsPath(dir)
	if settingsPath == "" {
		result.Skipped = true
		result.SkipReason = "no settings file found"
		return result, nil
	}
	result.Path = settingsPath

	// 2. Read and detect format
	data, err := readSettingsFileSafe(dir, settingsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", settingsPath, err)
	}

	version, _ := DetectSettingsFormat(data)
	if version != "" {
		result.Skipped = true
		result.SkipReason = fmt.Sprintf("already versioned (schema_version: %s)", version)
		result.Format = "versioned"
		return result, nil
	}

	result.Format = "legacy"
	result.WasJSON = filepath.Ext(settingsPath) == ".json"

	// 3. Parse legacy settings
	var legacy Settings
	if result.WasJSON {
		if err := json.Unmarshal(data, &legacy); err != nil {
			return nil, fmt.Errorf("failed to parse JSON settings: %w", err)
		}
	} else {
		if err := unmarshalSettingsYAML(data, &legacy); err != nil {
			return nil, fmt.Errorf("failed to parse YAML settings: %w", err)
		}
	}

	// If file has no legacy indicators and is effectively empty, still migrate it
	// (add schema_version to make it versioned).
	// Both legacy and minimal/empty files fall through to conversion below.

	// 4. Convert via AdaptLegacySettings
	vs, warnings := AdaptLegacySettings(&legacy)
	result.Warnings = warnings

	// 4a. Top-level keys the legacy struct does not decode (v1-only keys
	// such as server and image_registry, ptone/scion#3497) are carried
	// through unchanged. Legacy keys are not: AdaptLegacySettings maps each
	// of them once (ptone/scion#3885).
	carried, err := legacyCarriedTopLevelKeys(data, result.WasJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to parse settings: %w", err)
	}

	// 4b. Check for server.yaml and merge if present
	serverPath := GetServerConfigPath(dir)
	if serverPath != "" {
		serverGC, err := loadServerConfigOnly(serverPath)
		if err != nil {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("failed to load %s: %v (skipping server migration)", serverPath, err))
		} else {
			v1Server := ConvertGlobalToV1ServerConfig(serverGC)
			// Merge: preserve broker identity from legacy hub settings if the
			// server.yaml doesn't already have them.
			legacyBroker := vs.Server
			vs.Server = v1Server
			if legacyBroker != nil && legacyBroker.Broker != nil {
				if vs.Server.Broker == nil {
					vs.Server.Broker = legacyBroker.Broker
				} else {
					if vs.Server.Broker.BrokerID == "" {
						vs.Server.Broker.BrokerID = legacyBroker.Broker.BrokerID
					}
					if vs.Server.Broker.BrokerNickname == "" {
						vs.Server.Broker.BrokerNickname = legacyBroker.Broker.BrokerNickname
					}
					if vs.Server.Broker.BrokerToken == "" {
						vs.Server.Broker.BrokerToken = legacyBroker.Broker.BrokerToken
					}
				}
			}
			result.ServerMigrated = true
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("server.yaml merged into settings.yaml under 'server' key (source: %s)", serverPath))
		}
	}

	// 6. Validate the output
	outputData, err := yamlv3.Marshal(vs)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal converted settings: %w", err)
	}

	validationErrors, err := ValidateSettings(outputData, "1")
	if err != nil {
		return nil, fmt.Errorf("validation error: %w", err)
	}
	var errMsgs []string
	for _, ve := range validationErrors {
		if ve.StorageField {
			// The file is converted anyway, so the operator has the file
			// to fix; validation and server start still refuse it.
			result.Warnings = append(result.Warnings, storageFieldMigrationWarning(ve))
			continue
		}
		errMsgs = append(errMsgs, ve.Error())
	}
	if len(errMsgs) > 0 {
		return nil, fmt.Errorf("migrated settings failed validation: %s", strings.Join(errMsgs, "; "))
	}

	// 6b. Merge the carried keys into the output. They are the file's own
	// data, so a value the loaders cannot decode (a wrong type, such as
	// "server: hello") fails the migration with the file untouched, while
	// any other schema mismatch (such as an unknown key) is a warning:
	// dropping such a key is the data loss this step prevents.
	if len(carried) > 0 {
		var dropped []string
		if outputData, dropped, err = marshalMigratedSettings(vs, carried); err != nil {
			return nil, fmt.Errorf("failed to marshal converted settings: %w", err)
		}
		for _, p := range dropped {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("kept setting %s dropped: it conflicts with the value converted from the legacy settings, which is used instead", p))
		}
		if err := checkCarriedSettingsDecode(vs, carried, outputData); err != nil {
			return nil, fmt.Errorf("cannot migrate %s (left unchanged): %w; fix or remove the key and retry", settingsPath, err)
		}
		carriedErrors, err := ValidateSettings(outputData, "1")
		if err != nil {
			return nil, fmt.Errorf("validation error: %w", err)
		}
		for _, ve := range carriedErrors {
			if ve.StorageField {
				result.Warnings = append(result.Warnings, storageFieldMigrationWarning(ve))
				continue
			}
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("kept setting does not match the v1 schema: %s", ve.Error()))
		}
	}

	// 7. If dryRun, return result without writing
	if dryRun {
		return result, nil
	}

	// 8. Back up the original settings file, leaving it in place.
	backupPath := getBackupPath(settingsPath)
	if err := backupSettingsFile(settingsPath, backupPath); err != nil {
		return nil, fmt.Errorf("failed to create backup %s: %w", backupPath, err)
	}
	result.BackupPath = backupPath
	if migrateStepHook != nil {
		migrateStepHook("backed-up")
	}

	// 9. Write versioned settings: to the file a write would target were
	// the original gone (as when the original was renamed away first),
	// replacing the original itself (not a symlink's target, which the
	// backup still names) when that is the same file name.
	targetPath := newSettingsFilePathWithout(dir, settingsPath)
	var werr error
	if targetPath == settingsPath {
		werr = replaceSettingsFileByName(lock, targetPath, outputData)
	} else {
		werr = writeSettingsFileAtomic(lock, targetPath, outputData)
	}
	if werr != nil {
		// The original was not touched; drop the backup.
		_ = os.Remove(backupPath)
		return nil, fmt.Errorf("failed to write versioned settings: %w", werr)
	}
	if migrateStepHook != nil {
		migrateStepHook("written")
	}
	if targetPath != settingsPath {
		if err := os.Remove(settingsPath); err != nil && !os.IsNotExist(err) {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("warning: failed to remove %s after migration (backup at %s): %v", settingsPath, backupPath, err))
		}
	}

	// 9b. Back up server.yaml if it was merged. The migrated settings
	// already carry its content under server.
	if result.ServerMigrated && serverPath != "" {
		serverBackup := getBackupPath(serverPath)
		if err := os.Rename(serverPath, serverBackup); err != nil {
			// Non-fatal: settings migration succeeded, server.yaml backup failed
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("warning: failed to back up %s: %v", serverPath, err))
		} else {
			result.ServerBackupPath = serverBackup
		}
	}

	return result, nil
}

// replaceSettingsFileByName atomically replaces the directory entry at path
// with a new regular file (mode 0644) holding data, without following a
// symlink at path: a symlinked settings file is replaced by a file, and the
// link's target is left as it was. lock is the settings lock for path's
// directory. The migration uses it after backing up the original, as it
// once renamed the original away before writing.
func replaceSettingsFileByName(lock *SettingsLock, path string, data []byte) error {
	if err := lock.checkFor(path); err != nil {
		return err
	}
	if err := guardSettingsFileWriteWithReader(data, func() []byte {
		return readExistingSettingsForGuard(path)
	}); err != nil {
		return err
	}
	return writeFileAtomicMode(path, data, 0644)
}

// backupSettingsFile makes backupPath a backup of the settings file at path
// without moving path: a symlink is copied as a new symlink with the same
// target (as renaming it would have kept it), and a regular file is hard
// linked, or copied where hard links are not supported: with its mode on
// unix, privately on Windows when the original is private (see
// copySettingsBackup).
func backupSettingsFile(path, backupPath string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(path)
		if err != nil {
			return err
		}
		return os.Symlink(link, backupPath)
	}
	if err := os.Link(path, backupPath); err == nil {
		return nil
	}
	return copySettingsBackup(path, backupPath, info)
}

// loadServerConfigOnly loads a GlobalConfig from a single server.yaml file
// without applying defaults or environment variable overrides.
func loadServerConfigOnly(path string) (*GlobalConfig, error) {
	k := koanf.New(".")
	if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
		return nil, fmt.Errorf("failed to load %s: %w", path, err)
	}
	var gc GlobalConfig
	if err := k.Unmarshal("", &gc); err != nil {
		return nil, fmt.Errorf("failed to unmarshal server config: %w", err)
	}
	// trustedProxies: [] is an explicit choice (trust no proxy), so the
	// migrated settings.yaml keeps it (ConvertGlobalToV1ServerConfig).
	// A YAML null is treated as unset, matching settings.yaml.
	gc.TrustedProxiesSet = k.Exists("trustedProxies") && k.Get("trustedProxies") != nil
	return &gc, nil
}

// V1ManagedAgentsConfig holds configuration for cloud-managed agent backends.
type V1ManagedAgentsConfig struct {
	Google *V1GoogleManagedAgentConfig `json:"google,omitempty" yaml:"google,omitempty" koanf:"google"`
}

// V1GoogleManagedAgentConfig holds Google-specific managed agent settings.
type V1GoogleManagedAgentConfig struct {
	APIKey    string `json:"api_key,omitempty" yaml:"api_key,omitempty" koanf:"api_key"`
	BaseAgent string `json:"base_agent,omitempty" yaml:"base_agent,omitempty" koanf:"base_agent"`
	Model     string `json:"model,omitempty" yaml:"model,omitempty" koanf:"model"`
}

// getBackupPath returns a backup file path that does not already exist.
// Uses <path>.bak, <path>.bak.1, <path>.bak.2, etc.
func getBackupPath(path string) string {
	backup := path + ".bak"
	if _, err := os.Stat(backup); os.IsNotExist(err) {
		return backup
	}
	for i := 1; ; i++ {
		numbered := fmt.Sprintf("%s.bak.%d", path, i)
		if _, err := os.Stat(numbered); os.IsNotExist(err) {
			return numbered
		}
	}
}
