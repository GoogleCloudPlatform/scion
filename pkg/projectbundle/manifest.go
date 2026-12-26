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

// Package projectbundle implements the portable, versioned project template
// bundle format (.scion-project.tgz with scion-project.yaml manifest).
//
// This package is a leaf library: it has no dependency on pkg/hub, pkg/store,
// or authorization policy.
package projectbundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"gopkg.in/yaml.v3"
)

const (
	// APIVersionV1Alpha1 is the initial bundle manifest schema version.
	APIVersionV1Alpha1 = "scion.dev/v1alpha1"

	// APIVersionV1Alpha2 adds the optional application section for Scion Applications.
	APIVersionV1Alpha2 = "scion.dev/v1alpha2"

	// KindProjectTemplateBundle is the required manifest kind.
	KindProjectTemplateBundle = "ProjectTemplateBundle"

	// ManifestFilename is the required manifest filename at the bundle root.
	ManifestFilename = "scion-project.yaml"

	// ReadmeFilename is the optional README filename at the bundle root.
	ReadmeFilename = "README.md"

	// DefaultExtension is the default archive filename suffix.
	DefaultExtension = ".scion-project.tgz"

	// MediaType is the logical media type for project template bundles.
	MediaType = "application/vnd.scion.project-template+gzip"
)

// SupportedVersions lists every apiVersion this binary can read.
var SupportedVersions = []string{APIVersionV1Alpha1, APIVersionV1Alpha2}

// IsSupportedVersion reports whether apiVersion is supported by this binary.
func IsSupportedVersion(apiVersion string) bool {
	return slices.Contains(SupportedVersions, apiVersion)
}

// Manifest is the top-level scion-project.yaml document.
type Manifest struct {
	APIVersion      string                `yaml:"apiVersion" json:"apiVersion"`
	Kind            string                `yaml:"kind" json:"kind"`
	Metadata        Metadata              `yaml:"metadata" json:"metadata"`
	Application     *Application          `yaml:"application,omitempty" json:"application,omitempty"`
	Generator       *Generator            `yaml:"generator,omitempty" json:"generator,omitempty"`
	Requirements    *Requirements         `yaml:"requirements,omitempty" json:"requirements,omitempty"`
	Project         *ProjectSpec          `yaml:"project,omitempty" json:"project,omitempty"`
	Settings        map[string]any        `yaml:"settings,omitempty" json:"settings,omitempty"`
	Templates       []TemplateEntry       `yaml:"templates,omitempty" json:"templates,omitempty"`
	HarnessConfigs  []HarnessConfigEntry  `yaml:"harnessConfigs,omitempty" json:"harnessConfigs,omitempty"`
	Skills          []SkillEntry          `yaml:"skills,omitempty" json:"skills,omitempty"`
	SkillInjections []SkillInjectionEntry `yaml:"skillInjections,omitempty" json:"skillInjections,omitempty"`
	EnvVars         []EnvVarEntry         `yaml:"envVars,omitempty" json:"envVars,omitempty"`
	RequiredSecrets []api.RequiredSecret  `yaml:"requiredSecrets,omitempty" json:"requiredSecrets,omitempty"`
	PreStartHook    *PreStartHookEntry    `yaml:"preStartHook,omitempty" json:"preStartHook,omitempty"`
	Files           []FileEntry           `yaml:"files,omitempty" json:"files,omitempty"`
}

// Metadata identifies the bundle.
type Metadata struct {
	Name        string     `yaml:"name" json:"name"`
	DisplayName string     `yaml:"displayName,omitempty" json:"displayName,omitempty"`
	Version     string     `yaml:"version,omitempty" json:"version,omitempty"`
	Description string     `yaml:"description,omitempty" json:"description,omitempty"`
	Authors     []Author   `yaml:"authors,omitempty" json:"authors,omitempty"`
	License     string     `yaml:"license,omitempty" json:"license,omitempty"`
	Homepage    string     `yaml:"homepage,omitempty" json:"homepage,omitempty"`
	Tags        []string   `yaml:"tags,omitempty" json:"tags,omitempty"`
	ExportedAt  *time.Time `yaml:"exportedAt,omitempty" json:"exportedAt,omitempty"`
}

// ApplicationSource records the pinned upstream source of a referenced Scion
// Application inside a reference-exported bundle (design-app.md §4.9).
type ApplicationSource struct {
	URL    string `yaml:"url" json:"url"`
	Ref    string `yaml:"ref,omitempty" json:"ref,omitempty"`
	Commit string `yaml:"commit" json:"commit"`
	Digest string `yaml:"digest" json:"digest"`
}

// Application declares Scion Application metadata on a v1alpha2 manifest.
type Application struct {
	// MountName is the slug mounted at /scion-volumes/<mountName>. Defaults to metadata.name.
	MountName string `yaml:"mountName,omitempty" json:"mountName,omitempty"`
	// Path controls whether <app>/bin is appended to PATH. Defaults to true.
	Path *bool `yaml:"path,omitempty" json:"path,omitempty"`
	// Platforms is an advisory list of target platforms (e.g. "linux/amd64").
	Platforms []string `yaml:"platforms,omitempty" json:"platforms,omitempty"`
	// Source is populated in reference-exported bundles (appMode=reference)
	// and points to the pinned upstream SCM application source (design-app.md §4.9).
	Source *ApplicationSource `yaml:"source,omitempty" json:"source,omitempty"`
}

// EffectiveMountName returns MountName if set, otherwise metadataName.
func (a *Application) EffectiveMountName(metadataName string) string {
	if a != nil && a.MountName != "" {
		return a.MountName
	}
	return metadataName
}

// PathEnabled reports whether bin/ should be appended to PATH (default true).
func (a *Application) PathEnabled() bool {
	if a == nil || a.Path == nil {
		return true
	}
	return *a.Path
}

// Author is free-text author attribution; never resolved to Hub users.
type Author struct {
	Name string `yaml:"name" json:"name"`
	URL  string `yaml:"url,omitempty" json:"url,omitempty"`
}

// Generator records the exporting Scion version.
type Generator struct {
	ScionVersion string `yaml:"scionVersion,omitempty" json:"scionVersion,omitempty"`
}

// Requirements lists advisory prerequisites checked at import time.
type Requirements struct {
	MinScionVersion      string   `yaml:"minScionVersion,omitempty" json:"minScionVersion,omitempty"`
	GlobalTemplates      []string `yaml:"globalTemplates,omitempty" json:"globalTemplates,omitempty"`
	GlobalHarnessConfigs []string `yaml:"globalHarnessConfigs,omitempty" json:"globalHarnessConfigs,omitempty"`
	Skills               []string `yaml:"skills,omitempty" json:"skills,omitempty"`
	Profiles             []string `yaml:"profiles,omitempty" json:"profiles,omitempty"`
	Integrations         []string `yaml:"integrations,omitempty" json:"integrations,omitempty"`
}

// ProjectSpec holds portable project-level configuration.
type ProjectSpec struct {
	Workspace  *WorkspaceSpec    `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	SharedDirs []api.SharedDir   `yaml:"sharedDirs,omitempty" json:"sharedDirs,omitempty"`
	Labels     map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
}

// WorkspaceSpec holds portable workspace configuration.
type WorkspaceSpec struct {
	Mode          string `yaml:"mode,omitempty" json:"mode,omitempty"`
	GitRemote     string `yaml:"gitRemote,omitempty" json:"gitRemote,omitempty"`
	DefaultBranch string `yaml:"defaultBranch,omitempty" json:"defaultBranch,omitempty"`
}

// TemplateEntry describes one bundled or external agent template.
// Exactly one of Path (bundle-local under templates/<slug>) or URI (external
// GitHub folder reference in v1alpha2 source mode) must be set.
type TemplateEntry struct {
	Slug        string `yaml:"slug" json:"slug"`
	Name        string `yaml:"name,omitempty" json:"name,omitempty"`
	DisplayName string `yaml:"displayName,omitempty" json:"displayName,omitempty"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Path        string `yaml:"path,omitempty" json:"path,omitempty"`
	URI         string `yaml:"uri,omitempty" json:"uri,omitempty"`
}

// EffectivePath returns the bundle-relative template directory ("templates/" + Slug)
// used for both local path: entries and materialized uri: entries.
func (t TemplateEntry) EffectivePath() string {
	if t.Path != "" {
		return t.Path
	}
	return "templates/" + t.Slug
}

// HarnessConfigEntry describes one bundled harness config under harness-configs/<slug>.
type HarnessConfigEntry struct {
	Slug        string `yaml:"slug" json:"slug"`
	Name        string `yaml:"name,omitempty" json:"name,omitempty"`
	DisplayName string `yaml:"displayName,omitempty" json:"displayName,omitempty"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Path        string `yaml:"path" json:"path"`
}

// SkillEntry describes one bundled project-scoped skill under skills/<slug>/<version>.
type SkillEntry struct {
	Slug        string              `yaml:"slug" json:"slug"`
	Name        string              `yaml:"name,omitempty" json:"name,omitempty"`
	Description string              `yaml:"description,omitempty" json:"description,omitempty"`
	Tags        []string            `yaml:"tags,omitempty" json:"tags,omitempty"`
	Versions    []SkillVersionEntry `yaml:"versions,omitempty" json:"versions,omitempty"`
}

// SkillVersionEntry describes one bundled version of a project-scoped skill.
type SkillVersionEntry struct {
	Version string `yaml:"version" json:"version"`
	Path    string `yaml:"path" json:"path"`
}

// SkillInjectionEntry describes one skill injection.
type SkillInjectionEntry struct {
	URI       string `yaml:"uri" json:"uri"`
	As        string `yaml:"as,omitempty" json:"as,omitempty"`
	Optional  bool   `yaml:"optional,omitempty" json:"optional,omitempty"`
	SortOrder int    `yaml:"sortOrder,omitempty" json:"sortOrder,omitempty"`
}

// EnvVarEntry describes one project environment variable (plain or declaration-only).
type EnvVarEntry struct {
	Key           string `yaml:"key" json:"key"`
	Value         string `yaml:"value,omitempty" json:"value,omitempty"`
	Sensitive     bool   `yaml:"sensitive,omitempty" json:"sensitive,omitempty"`
	Description   string `yaml:"description,omitempty" json:"description,omitempty"`
	InjectionMode string `yaml:"injectionMode,omitempty" json:"injectionMode,omitempty"`
}

// PreStartHookEntry describes the active pre-start hook script.
type PreStartHookEntry struct {
	Slug        string `yaml:"slug" json:"slug"`
	Name        string `yaml:"name,omitempty" json:"name,omitempty"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Path        string `yaml:"path" json:"path"`
}

// FileEntry is one entry in the manifest's files integrity index.
type FileEntry struct {
	Path   string `yaml:"path" json:"path"`
	SHA256 string `yaml:"sha256" json:"sha256"`
	Size   int64  `yaml:"size" json:"size"`
	Mode   string `yaml:"mode" json:"mode"`
}

// ComputeDigest computes the canonical sha256 content digest of m.
// metadata.exportedAt is cleared before hashing so exporting identical state
// at different times yields the same digest.
func ComputeDigest(m *Manifest) (string, error) {
	if m == nil {
		return "", newError(ErrCodeInvalidBundle, "", "manifest is nil", nil)
	}
	clone := *m
	clone.Metadata.ExportedAt = nil
	if len(m.Files) > 0 {
		clone.Files = slices.Clone(m.Files)
		sort.Slice(clone.Files, func(i, j int) bool {
			return clone.Files[i].Path < clone.Files[j].Path
		})
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&clone); err != nil {
		return "", fmt.Errorf("encode canonical manifest: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("close canonical manifest encoder: %w", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ShortDigest formats a digest as "sha256:<first 12 hex>" for display.
func ShortDigest(digest string) string {
	const prefix = "sha256:"
	if strings.HasPrefix(digest, prefix) && len(digest) > len(prefix)+12 {
		return digest[:len(prefix)+12]
	}
	return digest
}
