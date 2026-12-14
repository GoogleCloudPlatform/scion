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
	"os"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
	"github.com/knadh/koanf/v2"
)

// Default onboarding image registry suggestions per release channel
// (ptone/scion#7707, Option D).
const (
	// DefaultPreviewImageRegistry is the public registry where preview and
	// release-candidate container images are published.
	DefaultPreviewImageRegistry = "ghcr.io/homebrew-scion"

	// DefaultStableImageRegistry is the public registry where stable container
	// images are published (Option A, GoogleCloudPlatform/scion#6947).
	DefaultStableImageRegistry = "ghcr.io/homebrew-scion"

	// DefaultDevImageRegistry is the registry suggested for development builds
	// (empty, "dev", or non-release commit builds).
	DefaultDevImageRegistry = "ghcr.io/homebrew-scion"
)

// DefaultImageRegistryForChannel returns the onboarding image registry
// suggestion for a release channel as returned by update.DetectChannel
// ("stable", "preview", "nightly", or "" for development builds).
//
// Official nightly releases do not publish container images, so "nightly"
// returns "" (no default suggestion). Unknown non-empty channel names also
// return "" so unrecognized channels never suggest a mismatched registry.
func DefaultImageRegistryForChannel(channel string) string {
	switch channel {
	case "stable":
		return DefaultStableImageRegistry
	case "preview":
		return DefaultPreviewImageRegistry
	case "nightly":
		return ""
	case "":
		return DefaultDevImageRegistry
	default:
		return ""
	}
}

// DefaultImageRegistryForVersion returns the onboarding image registry
// suggestion for the given binary version string (e.g. pkg/version.Version).
func DefaultImageRegistryForVersion(binaryVersion string) string {
	return DefaultImageRegistryForChannel(update.DetectChannel(binaryVersion))
}

// EnvImageRegistry is the node environment variable that overrides every
// other image_registry source for the process that runs an agent
// (ptone/scion#3916). It is not a settings override: it is excluded from
// the settings env mappers (settingsExcludedEnvVars) and read only by
// ImageRegistryFromEnv.
const EnvImageRegistry = "SCION_IMAGE_REGISTRY"

// EnvMaintenanceImageRegistry overrides the registry of maintenance image
// builds only. It is not an image_registry source for agents.
const EnvMaintenanceImageRegistry = "SCION_MAINTENANCE_IMAGE_REGISTRY"

// ImageRegistryFromEnv returns this process's SCION_IMAGE_REGISTRY. It is
// the only reader of that variable; process entry points call it once and
// pass the value on as the node env layer.
func ImageRegistryFromEnv() string {
	return strings.TrimSpace(os.Getenv(EnvImageRegistry))
}

// ImageRegistrySource names the layer an image_registry value came from.
type ImageRegistrySource string

// The image_registry layers, highest precedence first.
const (
	ImageRegistrySourceNodeEnv      ImageRegistrySource = "node_env"
	ImageRegistrySourceHubDBProfile ImageRegistrySource = "hub_db_profile"
	ImageRegistrySourceHubDB        ImageRegistrySource = "hub_db"
	ImageRegistrySourceFileProfile  ImageRegistrySource = "file_profile"
	ImageRegistrySourceFile         ImageRegistrySource = "file"
	ImageRegistrySourceDefault      ImageRegistrySource = "default"
)

// ImageRegistryLayers holds one value per image_registry layer. The order
// is by source first (node env, hub database, settings file, default) and,
// within a source, by scope (profile or flat instance before the top
// level):
//
//	node env > hub DB profile > hub DB top > file profile/instance > file top > default ("")
//
// A hub DB value is a value of a managed settings row only; a seeded row
// mirrors the startup values and counts as file.
type ImageRegistryLayers struct {
	NodeEnv      string
	HubDBProfile string
	HubDB        string
	FileProfile  string
	File         string
}

// ResolvedImageRegistry is the winning image_registry value and its layer.
type ResolvedImageRegistry struct {
	Value  string
	Source ImageRegistrySource
}

// ResolveImageRegistryLayers returns the first non-blank layer in precedence
// order, or an empty value from the default layer when all are blank.
func ResolveImageRegistryLayers(l ImageRegistryLayers) ResolvedImageRegistry {
	for _, c := range []struct {
		v string
		s ImageRegistrySource
	}{
		{l.NodeEnv, ImageRegistrySourceNodeEnv},
		{l.HubDBProfile, ImageRegistrySourceHubDBProfile},
		{l.HubDB, ImageRegistrySourceHubDB},
		{l.FileProfile, ImageRegistrySourceFileProfile},
		{l.File, ImageRegistrySourceFile},
	} {
		if v := strings.TrimSpace(c.v); v != "" {
			return ResolvedImageRegistry{Value: v, Source: c.s}
		}
	}
	return ResolvedImageRegistry{Source: ImageRegistrySourceDefault}
}

// ImageRegistryFileTier is the settings-file tier of image_registry as a
// hub replica starts with it: its bootstrap merge (coded defaults <
// SCION_SEED_* < settings.yaml < SCION_SERVER_*). Top is never resolved
// through a profile.
type ImageRegistryFileTier struct {
	Top      string
	Profiles map[string]string
}

// ImageRegistryFileTierFromKoanf reads the file tier from a bootstrap koanf
// (top-level image_registry and profiles.<name>.image_registry). A nil
// koanf gives an empty tier.
func ImageRegistryFileTierFromKoanf(k *koanf.Koanf) ImageRegistryFileTier {
	return fileTierFromKoanf(k, "image_registry")
}

// fileTierFromKoanf reads the top-level key and profiles.<name>.<key> from a
// bootstrap koanf, trimmed; blank values are omitted.
func fileTierFromKoanf(k *koanf.Koanf, key string) ImageRegistryFileTier {
	t := ImageRegistryFileTier{}
	if k == nil {
		return t
	}
	t.Top = strings.TrimSpace(k.String(key))
	if profiles, ok := k.Get("profiles").(map[string]interface{}); ok {
		for name, raw := range profiles {
			p, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			if v, ok := p[key].(string); ok && strings.TrimSpace(v) != "" {
				if t.Profiles == nil {
					t.Profiles = map[string]string{}
				}
				t.Profiles[name] = strings.TrimSpace(v)
			}
		}
	}
	return t
}

// ProfileValue returns the file-tier image_registry of profile within the
// profile catalog in effect (catalog: the names the profiles map resolves
// against). A profile outside the catalog (a retained built-in profile, or
// a missing one) has none: built-in definitions carry no image_registry. A
// profile in the catalog takes the file value even when a managed
// profiles row holds its definition: such a row carries image_registry
// only when an admin set it, so a missing key inherits the file value.
func (t ImageRegistryFileTier) ProfileValue(profile string, catalog []string) string {
	if profile == "" || !containsString(catalog, profile) {
		return ""
	}
	return t.Profiles[profile]
}

// ImageRegistryHubInputs are the hub-side image_registry layers a
// co-located broker resolves with: the managed hub database values, the
// hub's file tier and the profile catalog in effect. The hub computes them
// with the same accessor it resolves dispatches with, so both sides agree.
type ImageRegistryHubInputs struct {
	// ManagedTop is the image_registry of a managed endpoints row.
	ManagedTop string
	// ManagedProfiles maps a profile to the image_registry of a managed
	// profiles row (non-empty values only).
	ManagedProfiles map[string]string
	// FileTier is the hub's settings-file tier.
	FileTier ImageRegistryFileTier
	// Catalog is the sorted list of profile names the profiles map
	// resolves against (the stored catalog, or the file's when none is
	// stored).
	Catalog []string
}

// Clone returns a deep copy of in.
func (in ImageRegistryHubInputs) Clone() ImageRegistryHubInputs {
	out := in
	out.ManagedProfiles = cloneStringMap(in.ManagedProfiles)
	out.FileTier.Profiles = cloneStringMap(in.FileTier.Profiles)
	out.Catalog = append([]string(nil), in.Catalog...)
	return out
}

// Layers returns the image_registry layers for profile (already resolved
// from "" by the caller) on a profile-based target.
func (in ImageRegistryHubInputs) Layers(profile, nodeEnv string) ImageRegistryLayers {
	return ImageRegistryLayers{
		NodeEnv:      nodeEnv,
		HubDBProfile: in.ManagedProfiles[profile],
		HubDB:        in.ManagedTop,
		FileProfile:  in.FileTier.ProfileValue(profile, in.Catalog),
		File:         in.FileTier.Top,
	}
}

// TopLayers returns the image_registry layers of a read with no profile
// (the hub scope): the profile layers are skipped.
func (in ImageRegistryHubInputs) TopLayers(nodeEnv string) ImageRegistryLayers {
	return ImageRegistryLayers{
		NodeEnv: nodeEnv,
		HubDB:   in.ManagedTop,
		File:    in.FileTier.Top,
	}
}

// EffectiveDefaultProfile returns the profile an agent with no profile
// resolves to against catalog: configured, unless the catalog is a single
// profile that is not configured, in which case that profile. It is the
// part of the settings overlay's default-profile rule that decides the
// image_registry profile (resolveOverlaidActiveProfile), shared so the hub
// and the co-located broker agree.
func EffectiveDefaultProfile(configured string, catalog []string) string {
	if len(catalog) == 1 && catalog[0] != configured {
		return catalog[0]
	}
	return configured
}

// ImageRegistryLayers returns the image_registry layers for profileName
// ("" = the active profile) with nodeEnv as the node env layer.
//
//   - A flat instance view has no profile layers: its
//     agent_defaults.image_registry is the file profile/instance layer.
//   - With hub inputs from the co-located hub's settings overlay, the hub
//     database and file layers come from those inputs.
//   - Otherwise (a remote broker, the CLI) there is no hub database layer
//     and the file layers are this settings' own values.
func (vs *VersionedSettings) ImageRegistryLayers(profileName, nodeEnv string) ImageRegistryLayers {
	l := ImageRegistryLayers{NodeEnv: nodeEnv}
	if vs == nil {
		return l
	}
	hub := vs.imageRegistryHub
	if vs.flat != nil {
		l.FileProfile = vs.flat.Defaults.ImageRegistry
		l.File = vs.ImageRegistry
		if hub != nil {
			l.HubDB = hub.ManagedTop
			l.File = hub.FileTier.Top
		}
		return l
	}
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	if hub != nil {
		return hub.Layers(profileName, nodeEnv)
	}
	if p, ok := vs.Profiles[profileName]; ok {
		l.FileProfile = p.ImageRegistry
	}
	l.File = vs.ImageRegistry
	return l
}

// SettingsImageRegistry returns the image_registry for profileName ("" =
// the active profile) from the settings layers only (hub database and
// settings file), WITHOUT the node env. It is not the agent image
// registry: a caller that runs or builds agent images resolves
// ImageRegistryLayers with ImageRegistryFromEnv instead.
func (vs *VersionedSettings) SettingsImageRegistry(profileName string) string {
	return ResolveImageRegistryLayers(vs.ImageRegistryLayers(profileName, "")).Value
}

// cloneStringMap returns a copy of m (nil for an empty map).
func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// RedactImageRegistry returns registry with any userinfo (user:password@)
// replaced by "***@", keeping the scheme, host and path. An image registry
// prefix never needs credentials, so a value carrying them is an operator
// mistake that must not be displayed or logged as is. The userinfo ends at
// the last "@" outside a trailing image digest, so a "/" inside a password
// is redacted too. A prefix is a scheme only when it is a valid scheme name
// followed by "://", and a trailing "@<alg>:<hex>" is a digest only when it
// follows a repository path (host[:port]/...); anything else is treated as
// userinfo, so an ambiguous value is over-redacted, never shown.
func RedactImageRegistry(registry string) string {
	rest := registry
	scheme := ""
	if m := imageRegistryScheme.FindString(rest); m != "" {
		scheme, rest = m, rest[len(m):]
	}
	digest := ""
	if m := imageDigestSuffix.FindStringIndex(rest); m != nil && followsRepositoryPath(rest[:m[0]]) {
		rest, digest = rest[:m[0]], rest[m[0]:]
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return registry
	}
	return scheme + "***@" + rest[at+1:] + digest
}

// followsRepositoryPath reports whether ref, the part before a digest, ends
// in a repository path: after its last "@", a host[:port] segment and a "/".
func followsRepositoryPath(ref string) bool {
	ref = ref[strings.LastIndex(ref, "@")+1:]
	host, _, ok := strings.Cut(ref, "/")
	return ok && imageRegistryHost.MatchString(host)
}

// imageRegistryScheme matches a leading URL scheme ("https://").
var imageRegistryScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// imageRegistryHost matches a registry host with an optional numeric port.
var imageRegistryHost = regexp.MustCompile(`^(?:\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+)(?::[0-9]+)?$`)

var imageDigestSuffix = regexp.MustCompile(`@[a-z0-9]+(?:[.+_-][a-z0-9]+)*:[0-9a-fA-F]{32,}$`)
