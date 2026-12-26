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

package projecttransfer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/templateoverrides"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	mmsemver "github.com/Masterminds/semver/v3"
	"gopkg.in/yaml.v3"
)

// TargetFacts captures the read-only Hub state needed to plan an import
// without mutating anything.
type TargetFacts struct {
	Hosted              bool
	GlobalTemplateSlugs map[string]bool
	GlobalTemplateNames map[string]bool
	// TemplateShadowsGlobal, when set, is the authoritative Hub predicate
	// checking whether a template with (name, slug) shadows a global or
	// built-in template. When nil, Plan falls back to GlobalTemplateSlugs and
	// GlobalTemplateNames.
	TemplateShadowsGlobal func(name, slug string) (bool, error)

	GlobalHarnessConfigSlugs map[string]bool
	GlobalHarnessConfigNames map[string]bool
	// HarnessConfigShadowsGlobal, when set, is the authoritative Hub predicate
	// checking whether a harness config with (name, slug) shadows a global or
	// built-in harness config. When nil, Plan falls back to
	// GlobalHarnessConfigSlugs and GlobalHarnessConfigNames.
	HarnessConfigShadowsGlobal func(name, slug string) (bool, error)

	// SkillExists, when set, reports whether an external skill URI (e.g.
	// skill://scion/global/foo@^1.0) is available on the target Hub.
	SkillExists func(uri string) bool

	// KnownProfiles lists profile names configured on the target Hub. When
	// non-nil, missing profiles from manifest.requirements.profiles produce
	// warnings and checklist items.
	KnownProfiles map[string]bool

	// ConfiguredIntegrations lists Hub integration types configured on the
	// target Hub. When non-nil, missing integrations from
	// manifest.requirements.integrations produce warnings and checklist items.
	ConfiguredIntegrations map[string]bool

	// ScionVersion is the target Hub's Scion version, compared against
	// manifest.requirements.minScionVersion when both are valid semver.
	ScionVersion string
}

// ApplicationImportOptions configures binding a Scion Application during
// POST /api/v1/projects/import (ptone/scion#11027).
type ApplicationImportOptions struct {
	Bind       bool   `json:"bind,omitempty"`
	SourceKind string `json:"sourceKind,omitempty"`
}

// PlannedApplication summarizes the bound Scion Application in an ImportPlan.
type PlannedApplication struct {
	MountName   string   `json:"mountName"`
	PathOnPATH  bool     `json:"pathOnPath"`
	BinFiles    []string `json:"binFiles,omitempty"`
	ScriptFiles []string `json:"scriptFiles,omitempty"`
	BinaryPaths []string `json:"binaryPaths,omitempty"`
	HasBinaries bool     `json:"hasBinaries,omitempty"`
	FileCount   int      `json:"fileCount,omitempty"`
	TotalBytes  int64    `json:"totalBytes,omitempty"`
}

// ImportRequest captures the caller's import options.
type ImportRequest struct {
	DryRun                       bool                      `json:"dryRun,omitempty"`
	SourceURL                    string                    `json:"sourceUrl,omitempty"`
	Name                         string                    `json:"name,omitempty"`
	Slug                         string                    `json:"slug,omitempty"`
	AsTemplate                   bool                      `json:"asTemplate,omitempty"`
	GitRemote                    string                    `json:"gitRemote,omitempty"`
	WorkspaceMode                string                    `json:"workspaceMode,omitempty"`
	Selection                    *Selection                `json:"selection,omitempty"`
	Resolutions                  map[string]string         `json:"resolutions,omitempty"`
	AcknowledgeExecutableContent bool                      `json:"acknowledgeExecutableContent,omitempty"`
	ExpectedDigest               string                    `json:"expectedDigest,omitempty"`
	ExpectedSourceCommit         string                    `json:"expectedSourceCommit,omitempty"`
	Application                  *ApplicationImportOptions `json:"application,omitempty"`
}

// ManifestSummary is the lightweight manifest metadata echoed in ImportPlan.
type ManifestSummary struct {
	APIVersion          string                 `json:"apiVersion"`
	Name                string                 `json:"name"`
	DisplayName         string                 `json:"displayName,omitempty"`
	Version             string                 `json:"version,omitempty"`
	Description         string                 `json:"description,omitempty"`
	Authors             []projectbundle.Author `json:"authors,omitempty"`
	License             string                 `json:"license,omitempty"`
	Homepage            string                 `json:"homepage,omitempty"`
	Tags                []string               `json:"tags,omitempty"`
	TemplateCount       int                    `json:"templateCount"`
	HarnessConfigCount  int                    `json:"harnessConfigCount,omitempty"`
	SkillCount          int                    `json:"skillCount,omitempty"`
	SkillInjectionCount int                    `json:"skillInjectionCount,omitempty"`
	EnvVarCount         int                    `json:"envVarCount,omitempty"`
	RequiredSecretCount int                    `json:"requiredSecretCount,omitempty"`
	HasPreStartHook     bool                   `json:"hasPreStartHook,omitempty"`
}

// PlanItem describes one item in the import plan.
type PlanItem struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Slug        string `json:"slug"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Mode        string `json:"mode,omitempty"`
	FileCount   int    `json:"fileCount,omitempty"`
}

// PlannedTemplate is one template to be created by the import executor.
type PlannedTemplate struct {
	Entry projectbundle.TemplateEntry `json:"entry"`
	// OriginalSlug records the manifest's original template slug when a
	// rename resolution changed Entry.Slug so app upgrades can still match
	// the renamed row by its application slug.
	OriginalSlug string `json:"originalSlug,omitempty"`
	// Resolution records the conflict resolution applied ("adopt", "replace", "rename").
	Resolution string                    `json:"resolution,omitempty"`
	Files      []projectbundle.FileEntry `json:"files"`
	// FileOverrides holds rewritten file bytes keyed by bundle-relative path
	// (e.g. scion-agent.yaml rewritten after a bundled harness config rename).
	FileOverrides map[string][]byte `json:"-"`
}

// PlannedHarnessConfig is one harness config to be created by the import executor.
type PlannedHarnessConfig struct {
	Entry projectbundle.HarnessConfigEntry `json:"entry"`
	// OriginalSlug records the manifest's original harness config slug when a
	// rename resolution changed Entry.Slug so app upgrades can still match
	// the renamed row by its application slug.
	OriginalSlug string `json:"originalSlug,omitempty"`
	// Resolution records the conflict resolution applied ("adopt", "replace", "rename").
	Resolution string                    `json:"resolution,omitempty"`
	Files      []projectbundle.FileEntry `json:"files"`
}

// PlannedSkill is one project-scoped skill and its versions to be created.
type PlannedSkill struct {
	Entry        projectbundle.SkillEntry `json:"entry"`
	OriginalSlug string                   `json:"originalSlug,omitempty"`
	Resolution   string                   `json:"resolution,omitempty"`
	Versions     []PlannedSkillVersion    `json:"versions"`
}

// PlannedSkillVersion is one skill version and its verified files.
type PlannedSkillVersion struct {
	Entry projectbundle.SkillVersionEntry `json:"entry"`
	Files []projectbundle.FileEntry       `json:"files"`
}

// PlannedPreStartHook is the active pre-start hook to be created on import.
type PlannedPreStartHook struct {
	Entry        projectbundle.PreStartHookEntry `json:"entry"`
	OriginalSlug string                          `json:"originalSlug,omitempty"`
	Resolution   string                          `json:"resolution,omitempty"`
	File         projectbundle.FileEntry         `json:"file"`
	Script       string                          `json:"script"`
	SHA256       string                          `json:"sha256"`
}

// PlanAcknowledgement describes executable or instruction content in the bundle
// that requires explicit human acknowledgement (acknowledgeExecutableContent: true)
// before import executes (§4.7 S8/S9).
type PlanAcknowledgement struct {
	ItemID      string   `json:"itemId"`
	Kind        string   `json:"kind"` // "pre_start_hook", "mcp_servers", "services", "image", "env_template", "command_args", "instructions", "skill"
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Script      string   `json:"script,omitempty"`
	SHA256      string   `json:"sha256,omitempty"`
	Files       []string `json:"files,omitempty"`
}

// ChecklistItem describes one post-import setup step the importer must complete
// (e.g. creating a required secret, setting a sensitive env var, or satisfying
// an unmet Hub requirement).
type ChecklistItem struct {
	Kind               string   `json:"kind"` // "secret", "env", "requirement"
	Key                string   `json:"key"`
	SecretType         string   `json:"secretType,omitempty"`
	Target             string   `json:"target,omitempty"`
	Description        string   `json:"description,omitempty"`
	AlternativeEnvKeys []string `json:"alternativeEnvKeys,omitempty"`
}

// PlanConflict describes a naming conflict on the target Hub (e.g., a bundled
// template or harness config shadowing a global one on a hosted Hub).
type PlanConflict struct {
	ItemID  string   `json:"itemId"`
	Kind    string   `json:"kind"`
	Slug    string   `json:"slug"`
	Reason  string   `json:"reason"`
	Options []string `json:"options,omitempty"`
}

// PlanViolation describes a policy or validation failure detected during planning.
type PlanViolation struct {
	ItemID  string `json:"itemId,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ImportPlan is the pure output of Plan(bundle, req, facts).
type ImportPlan struct {
	Digest            string                              `json:"digest"`
	SnapshotDigest    string                              `json:"snapshotDigest,omitempty"`
	SourceCommit      string                              `json:"sourceCommit,omitempty"`
	ResolvedTemplates []appsnapshot.ResolvedTemplate      `json:"resolvedTemplates,omitempty"`
	Name              string                              `json:"name"`
	Slug              string                              `json:"slug"`
	Manifest          ManifestSummary                     `json:"manifest"`
	Application       *PlannedApplication                 `json:"application,omitempty"`
	Readme            string                              `json:"readme,omitempty"`
	Project           *projectbundle.ProjectSpec          `json:"project,omitempty"`
	Settings          map[string]any                      `json:"settings,omitempty"`
	Requirements      *projectbundle.Requirements         `json:"requirements,omitempty"`
	Items             []PlanItem                          `json:"items"`
	Templates         []PlannedTemplate                   `json:"-"`
	HarnessConfigs    []PlannedHarnessConfig              `json:"-"`
	Skills            []PlannedSkill                      `json:"-"`
	SkillInjections   []projectbundle.SkillInjectionEntry `json:"-"`
	EnvVars           []projectbundle.EnvVarEntry         `json:"-"`
	RequiredSecrets   []api.RequiredSecret                `json:"-"`
	PreStartHook      *PlannedPreStartHook                `json:"-"`
	Acknowledgements  []PlanAcknowledgement               `json:"acknowledgements,omitempty"`
	Checklist         []ChecklistItem                     `json:"checklist,omitempty"`
	Conflicts         []PlanConflict                      `json:"conflicts,omitempty"`
	Warnings          []string                            `json:"warnings,omitempty"`
	Violations        []PlanViolation                     `json:"violations,omitempty"`
}

// Plan produces a deterministic ImportPlan from a verified Bundle, caller
// request, and TargetFacts across all v1 resource kinds.
func Plan(b *projectbundle.Bundle, req ImportRequest, facts TargetFacts) (*ImportPlan, error) {
	m := b.Manifest
	matcher := newSelectionMatcher(req.Selection)

	// Validate that every ID in req.Selection matches an item in the bundle.
	if !req.Selection.IsEmpty() {
		knownIDs := collectManifestItemIDs(m)
		if err := matcher.validateKnownIDs(knownIDs); err != nil {
			return nil, err
		}
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(m.Metadata.DisplayName)
	}
	if name == "" {
		name = m.Metadata.Name
	}

	slug := strings.TrimSpace(req.Slug)
	if slug == "" {
		slug = api.Slugify(name)
	}

	plan := &ImportPlan{
		Digest: b.Digest,
		Name:   name,
		Slug:   slug,
		Manifest: ManifestSummary{
			APIVersion:          m.APIVersion,
			Name:                m.Metadata.Name,
			DisplayName:         m.Metadata.DisplayName,
			Version:             m.Metadata.Version,
			Description:         m.Metadata.Description,
			Authors:             append([]projectbundle.Author(nil), m.Metadata.Authors...),
			License:             m.Metadata.License,
			Homepage:            m.Metadata.Homepage,
			Tags:                append([]string(nil), m.Metadata.Tags...),
			TemplateCount:       len(m.Templates),
			HarnessConfigCount:  len(m.HarnessConfigs),
			SkillCount:          len(m.Skills),
			SkillInjectionCount: len(m.SkillInjections),
			EnvVarCount:         len(m.EnvVars),
			RequiredSecretCount: len(m.RequiredSecrets),
			HasPreStartHook:     m.PreStartHook != nil,
		},
		Readme: b.Readme,
		Items:  make([]PlanItem, 0, len(m.Templates)+len(m.HarnessConfigs)+len(m.Skills)+len(m.EnvVars)),
	}
	if m.Requirements != nil {
		cp := *m.Requirements
		cp.GlobalTemplates = append([]string(nil), m.Requirements.GlobalTemplates...)
		cp.GlobalHarnessConfigs = append([]string(nil), m.Requirements.GlobalHarnessConfigs...)
		cp.Skills = append([]string(nil), m.Requirements.Skills...)
		cp.Profiles = append([]string(nil), m.Requirements.Profiles...)
		cp.Integrations = append([]string(nil), m.Requirements.Integrations...)
		plan.Requirements = &cp
	}

	// Track renames and omissions so dependency closure and reference rewriting
	// work uniformly across selection and conflict resolutions.
	omittedTemplateRefs := make(map[string]string) // slug or name -> "template/<origSlug>"
	renamedTemplateRefs := make(map[string]string) // old slug or name -> new slug
	usedTemplateSlugs := make(map[string]bool)

	// ── 1. Templates ─────────────────────────────────────────────────────
	for _, tmpl := range m.Templates {
		origItemID := "template/" + tmpl.Slug
		if !matcher.isSelected(origItemID, true) {
			omittedTemplateRefs[tmpl.Slug] = origItemID
			if tmpl.Name != "" {
				omittedTemplateRefs[tmpl.Name] = origItemID
			}
			continue
		}

		// Apply conflict resolution if supplied for this item.
		resolvedEntry := tmpl
		resAction, newSlug, resErr := parseResolution(req.Resolutions, origItemID)
		if resErr != nil {
			plan.Violations = append(plan.Violations, PlanViolation{
				ItemID:  origItemID,
				Code:    "validation_error",
				Message: resErr.Error(),
			})
			continue
		}
		if resAction == "skip" || resAction == "keep" {
			omittedTemplateRefs[tmpl.Slug] = origItemID
			if tmpl.Name != "" {
				omittedTemplateRefs[tmpl.Name] = origItemID
			}
			continue
		}
		if resAction == "rename" {
			if err := validateRenameSlug(newSlug); err != nil {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  origItemID,
					Code:    "validation_error",
					Message: fmt.Sprintf("invalid rename slug %q for %s: %v", newSlug, origItemID, err),
				})
				continue
			}
			if usedTemplateSlugs[newSlug] {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  origItemID,
					Code:    "validation_error",
					Message: fmt.Sprintf("renamed template slug %q collides with another template in the bundle", newSlug),
				})
				continue
			}
			oldSlug := resolvedEntry.Slug
			oldName := resolvedEntry.Name
			if resolvedEntry.DisplayName == "" && oldName != "" && oldName != oldSlug {
				resolvedEntry.DisplayName = oldName
			}
			// Preserve the original bundle-relative directory so EffectivePath()
			// still locates materialized files under templates/<oldSlug>/ after
			// Slug is rewritten to newSlug (including for uri: entries).
			resolvedEntry.Path = resolvedEntry.EffectivePath()
			resolvedEntry.Slug = newSlug
			resolvedEntry.Name = newSlug
			renamedTemplateRefs[oldSlug] = newSlug
			if oldName != "" {
				renamedTemplateRefs[oldName] = newSlug
			}
		}
		if usedTemplateSlugs[resolvedEntry.Slug] {
			plan.Violations = append(plan.Violations, PlanViolation{
				ItemID:  origItemID,
				Code:    "validation_error",
				Message: fmt.Sprintf("template slug %q collides with another template in the bundle", resolvedEntry.Slug),
			})
			continue
		}
		usedTemplateSlugs[resolvedEntry.Slug] = true

		prefix := resolvedEntry.EffectivePath() + "/"
		var tFiles []projectbundle.FileEntry
		for _, fe := range m.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				tFiles = append(tFiles, fe)
			}
		}

		itemID := "template/" + resolvedEntry.Slug
		displayName := resolvedEntry.Name
		if displayName == "" {
			displayName = resolvedEntry.Slug
		}

		plan.Items = append(plan.Items, PlanItem{
			ID:          itemID,
			Kind:        "template",
			Slug:        resolvedEntry.Slug,
			Name:        displayName,
			Description: resolvedEntry.Description,
			Mode:        ItemModeFull,
			FileCount:   len(tFiles),
		})
		pt := PlannedTemplate{
			Entry:      resolvedEntry,
			Resolution: resAction,
			Files:      tFiles,
		}
		if resolvedEntry.Slug != tmpl.Slug {
			pt.OriginalSlug = tmpl.Slug
		}
		plan.Templates = append(plan.Templates, pt)

		shadowsGlobal, err := checkTemplateShadow(facts, displayName, resolvedEntry.Slug)
		if err != nil {
			return nil, fmt.Errorf("check global template shadow for %q: %w", resolvedEntry.Slug, err)
		}
		if shadowsGlobal {
			reason := describeShadowReason("template", displayName, resolvedEntry.Slug, facts.TemplateShadowsGlobal, facts.GlobalTemplateSlugs, facts.GlobalTemplateNames)
			if facts.Hosted {
				plan.Conflicts = append(plan.Conflicts, PlanConflict{
					ItemID:  origItemID,
					Kind:    "template",
					Slug:    resolvedEntry.Slug,
					Reason:  reason,
					Options: []string{"rename", "skip"},
				})
			} else {
				plan.Warnings = append(plan.Warnings,
					reason+"; agents in this project will resolve to the project copy")
			}
		}

		// Inspect executable and instruction content (§4.7 S9).
		plan.Acknowledgements = append(plan.Acknowledgements, inspectTemplateAcknowledgements(b, pt)...)
	}

	// ── 2. Harness configs ───────────────────────────────────────────────
	omittedHCRefs := make(map[string]string)
	renamedHCRefs := make(map[string]string)
	usedHCSlugs := make(map[string]bool)

	for _, hc := range m.HarnessConfigs {
		origItemID := "harness-config/" + hc.Slug
		if !matcher.isSelected(origItemID, true) {
			omittedHCRefs[hc.Slug] = origItemID
			if hc.Name != "" {
				omittedHCRefs[hc.Name] = origItemID
			}
			continue
		}

		resolvedEntry := hc
		resAction, newSlug, resErr := parseResolution(req.Resolutions, origItemID)
		if resErr != nil {
			plan.Violations = append(plan.Violations, PlanViolation{
				ItemID:  origItemID,
				Code:    "validation_error",
				Message: resErr.Error(),
			})
			continue
		}
		if resAction == "skip" || resAction == "keep" {
			omittedHCRefs[hc.Slug] = origItemID
			if hc.Name != "" {
				omittedHCRefs[hc.Name] = origItemID
			}
			continue
		}
		if resAction == "rename" {
			if err := validateRenameSlug(newSlug); err != nil {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  origItemID,
					Code:    "validation_error",
					Message: fmt.Sprintf("invalid rename slug %q for %s: %v", newSlug, origItemID, err),
				})
				continue
			}
			if usedHCSlugs[newSlug] {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  origItemID,
					Code:    "validation_error",
					Message: fmt.Sprintf("renamed harness config slug %q collides with another harness config in the bundle", newSlug),
				})
				continue
			}
			oldSlug := resolvedEntry.Slug
			oldName := resolvedEntry.Name
			if resolvedEntry.DisplayName == "" && oldName != "" && oldName != oldSlug {
				resolvedEntry.DisplayName = oldName
			}
			resolvedEntry.Slug = newSlug
			resolvedEntry.Name = newSlug
			renamedHCRefs[oldSlug] = newSlug
			if oldName != "" {
				renamedHCRefs[oldName] = newSlug
			}
		}
		if usedHCSlugs[resolvedEntry.Slug] {
			plan.Violations = append(plan.Violations, PlanViolation{
				ItemID:  origItemID,
				Code:    "validation_error",
				Message: fmt.Sprintf("harness config slug %q collides with another harness config in the bundle", resolvedEntry.Slug),
			})
			continue
		}
		usedHCSlugs[resolvedEntry.Slug] = true

		prefix := resolvedEntry.Path + "/"
		var hcFiles []projectbundle.FileEntry
		for _, fe := range m.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				hcFiles = append(hcFiles, fe)
			}
		}

		itemID := "harness-config/" + resolvedEntry.Slug
		displayName := resolvedEntry.Name
		if displayName == "" {
			displayName = resolvedEntry.Slug
		}

		plan.Items = append(plan.Items, PlanItem{
			ID:          itemID,
			Kind:        "harness-config",
			Slug:        resolvedEntry.Slug,
			Name:        displayName,
			Description: resolvedEntry.Description,
			Mode:        ItemModeFull,
			FileCount:   len(hcFiles),
		})
		phc := PlannedHarnessConfig{
			Entry:      resolvedEntry,
			Resolution: resAction,
			Files:      hcFiles,
		}
		if resolvedEntry.Slug != hc.Slug {
			phc.OriginalSlug = hc.Slug
		}
		plan.HarnessConfigs = append(plan.HarnessConfigs, phc)

		shadowsGlobal, err := checkHarnessConfigShadow(facts, displayName, resolvedEntry.Slug)
		if err != nil {
			return nil, fmt.Errorf("check global harness config shadow for %q: %w", resolvedEntry.Slug, err)
		}
		if shadowsGlobal {
			reason := describeShadowReason("harness config", displayName, resolvedEntry.Slug, facts.HarnessConfigShadowsGlobal, facts.GlobalHarnessConfigSlugs, facts.GlobalHarnessConfigNames)
			if facts.Hosted {
				plan.Conflicts = append(plan.Conflicts, PlanConflict{
					ItemID:  origItemID,
					Kind:    "harness-config",
					Slug:    resolvedEntry.Slug,
					Reason:  reason,
					Options: []string{"rename", "skip"},
				})
			} else {
				plan.Warnings = append(plan.Warnings,
					reason+"; agents in this project will resolve to the project copy")
			}
		}

		// Inspect executable content in harness config (§4.7 S9).
		plan.Acknowledgements = append(plan.Acknowledgements, inspectHarnessConfigAcknowledgements(b, phc)...)
	}

	// Reconcile template -> harness-config references when any bundled HC was
	// renamed, skipped, or deselected (§4.6).
	if len(renamedHCRefs) > 0 || len(omittedHCRefs) > 0 {
		reconcileTemplateHarnessConfigRefs(b, plan, renamedHCRefs, omittedHCRefs)
	}

	// ── 3. Project skills ────────────────────────────────────────────────
	omittedSkillRefs := make(map[string]string)
	renamedSkillRefs := make(map[string]string)
	usedSkillSlugs := make(map[string]bool)
	for _, sk := range m.Skills {
		origItemID := "skill/" + sk.Slug
		if !matcher.isSelected(origItemID, true) {
			omittedSkillRefs[sk.Slug] = origItemID
			if sk.Name != "" {
				omittedSkillRefs[sk.Name] = origItemID
			}
			continue
		}
		resolvedEntry := sk
		resAction, newSlug, resErr := parseResolution(req.Resolutions, origItemID)
		if resErr != nil {
			plan.Violations = append(plan.Violations, PlanViolation{
				ItemID:  origItemID,
				Code:    "validation_error",
				Message: resErr.Error(),
			})
			continue
		}
		if resAction == "skip" || resAction == "keep" {
			omittedSkillRefs[sk.Slug] = origItemID
			if sk.Name != "" {
				omittedSkillRefs[sk.Name] = origItemID
			}
			continue
		}
		if resAction == "rename" {
			if err := validateRenameSlug(newSlug); err != nil {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  origItemID,
					Code:    "validation_error",
					Message: fmt.Sprintf("invalid rename slug %q for %s: %v", newSlug, origItemID, err),
				})
				continue
			}
			if usedSkillSlugs[newSlug] {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  origItemID,
					Code:    "validation_error",
					Message: fmt.Sprintf("renamed skill slug %q collides with another skill in the bundle", newSlug),
				})
				continue
			}
			oldSlug := resolvedEntry.Slug
			resolvedEntry.Slug = newSlug
			if resolvedEntry.Name == "" || resolvedEntry.Name == oldSlug {
				resolvedEntry.Name = newSlug
			}
			renamedSkillRefs[oldSlug] = newSlug
		}
		if usedSkillSlugs[resolvedEntry.Slug] {
			plan.Violations = append(plan.Violations, PlanViolation{
				ItemID:  origItemID,
				Code:    "validation_error",
				Message: fmt.Sprintf("skill slug %q collides with another skill in the bundle", resolvedEntry.Slug),
			})
			continue
		}
		usedSkillSlugs[resolvedEntry.Slug] = true

		var (
			plannedVersions []PlannedSkillVersion
			totalFiles      int
			skillFilePaths  []string
		)
		for _, ver := range resolvedEntry.Versions {
			prefix := ver.Path + "/"
			var vFiles []projectbundle.FileEntry
			for _, fe := range m.Files {
				if strings.HasPrefix(fe.Path, prefix) {
					vFiles = append(vFiles, fe)
					skillFilePaths = append(skillFilePaths, fe.Path)
				}
			}
			totalFiles += len(vFiles)
			plannedVersions = append(plannedVersions, PlannedSkillVersion{
				Entry: ver,
				Files: vFiles,
			})
		}
		itemID := "skill/" + resolvedEntry.Slug
		displayName := resolvedEntry.Name
		if displayName == "" {
			displayName = resolvedEntry.Slug
		}
		plan.Items = append(plan.Items, PlanItem{
			ID:          itemID,
			Kind:        "skill",
			Slug:        resolvedEntry.Slug,
			Name:        displayName,
			Description: resolvedEntry.Description,
			Mode:        ItemModeFull,
			FileCount:   totalFiles,
		})
		ps := PlannedSkill{
			Entry:      resolvedEntry,
			Resolution: resAction,
			Versions:   plannedVersions,
		}
		if resolvedEntry.Slug != sk.Slug {
			ps.OriginalSlug = sk.Slug
		}
		plan.Skills = append(plan.Skills, ps)
		if len(skillFilePaths) > 0 {
			sort.Strings(skillFilePaths)
			plan.Acknowledgements = append(plan.Acknowledgements, PlanAcknowledgement{
				ItemID:      itemID,
				Kind:        "skill",
				Title:       fmt.Sprintf("Skill %q (%d file(s) injected into agents)", displayName, len(skillFilePaths)),
				Description: resolvedEntry.Description,
				Files:       skillFilePaths,
			})
		}
	}

	// ── 4. Skill injections ──────────────────────────────────────────────
	if len(m.SkillInjections) > 0 {
		bundledSkills := make(map[string][]string, len(plan.Skills))
		for _, ps := range plan.Skills {
			for _, pv := range ps.Versions {
				bundledSkills[ps.Entry.Slug] = append(bundledSkills[ps.Entry.Slug], pv.Entry.Version)
			}
		}
		for _, si := range m.SkillInjections {
			itemID := "skill-injection/" + si.URI
			if !matcher.isSelected(itemID, true) {
				continue
			}
			if u, parseErr := api.ParseSkillURI(si.URI); parseErr == nil && u.Scope == "project" && u.ScopeID == "" {
				if omittedID, wasOmitted := omittedSkillRefs[u.Name]; wasOmitted {
					plan.Warnings = append(plan.Warnings,
						fmt.Sprintf("deselecting %s drops skill injection %q", omittedID, si.URI))
					continue
				}
				if newSlug, wasRenamed := renamedSkillRefs[u.Name]; wasRenamed {
					rewritten := "skill://project/" + newSlug
					if u.Version != "" && u.Version != "latest" {
						rewritten += "@" + u.Version
					}
					si.URI = rewritten
					u.Name = newSlug
				}
				if !bundledSkillSatisfiesVersion(bundledSkills[u.Name], u.Version) {
					plan.Warnings = append(plan.Warnings,
						fmt.Sprintf("skill injection %q does not resolve to any bundled version of skill %q", si.URI, u.Name))
				}
			}
			plan.SkillInjections = append(plan.SkillInjections, si)
			plan.Items = append(plan.Items, PlanItem{
				ID:   "skill-injection/" + si.URI,
				Kind: "skill-injection",
				Slug: si.URI,
				Name: si.URI,
				Mode: ItemModeFull,
			})
		}
	}

	// ── 5. Env vars (plain created, sensitive -> checklist) ──────────────
	if len(m.EnvVars) > 0 {
		var plainEnvVars []projectbundle.EnvVarEntry
		for _, ev := range m.EnvVars {
			itemID := "env/" + ev.Key
			if !matcher.isSelected(itemID, true) {
				continue
			}
			plan.EnvVars = append(plan.EnvVars, ev)
			mode := ItemModeFull
			if ev.Sensitive {
				mode = ItemModeDeclaration
				plan.Checklist = append(plan.Checklist, ChecklistItem{
					Kind:        "env",
					Key:         ev.Key,
					Description: ev.Description,
				})
			} else {
				plainEnvVars = append(plainEnvVars, ev)
			}
			plan.Items = append(plan.Items, PlanItem{
				ID:          itemID,
				Kind:        "env",
				Slug:        ev.Key,
				Name:        ev.Key,
				Description: ev.Description,
				Mode:        mode,
			})
		}
		if len(plainEnvVars) > 0 {
			sort.Slice(plainEnvVars, func(i, j int) bool {
				return plainEnvVars[i].Key < plainEnvVars[j].Key
			})
			keys := make([]string, 0, len(plainEnvVars))
			lines := make([]string, 0, len(plainEnvVars))
			for _, ev := range plainEnvVars {
				keys = append(keys, ev.Key)
				lines = append(lines, fmt.Sprintf("%s=%s", ev.Key, ev.Value))
			}
			plan.Acknowledgements = append(plan.Acknowledgements, PlanAcknowledgement{
				ItemID:      "env",
				Kind:        "env_vars",
				Title:       fmt.Sprintf("Project defines %d environment variable(s): %s", len(keys), strings.Join(keys, ", ")),
				Description: strings.Join(lines, "\n"),
			})
		}
	}

	// ── 6. Required secrets (-> checklist, never auto-bound) ─────────────
	if len(m.RequiredSecrets) > 0 {
		for _, rs := range m.RequiredSecrets {
			itemID := "secret/" + rs.Key
			if !matcher.isSelected(itemID, true) {
				continue
			}
			plan.RequiredSecrets = append(plan.RequiredSecrets, rs)
			plan.Items = append(plan.Items, PlanItem{
				ID:          itemID,
				Kind:        "secret",
				Slug:        rs.Key,
				Name:        rs.Key,
				Description: rs.Description,
				Mode:        ItemModeDeclaration,
			})
			plan.Checklist = append(plan.Checklist, ChecklistItem{
				Kind:               "secret",
				Key:                rs.Key,
				SecretType:         rs.Type,
				Target:             rs.Target,
				Description:        rs.Description,
				AlternativeEnvKeys: append([]string(nil), rs.AlternativeEnvKeys...),
			})
		}
	}

	// ── 7. Pre-start hook (requires acknowledgement, §4.7 S8) ────────────
	if m.PreStartHook != nil {
		hookID := "hook/" + m.PreStartHook.Slug
		resItemID := "pre-start-hook/" + m.PreStartHook.Slug
		if matcher.isSelected(hookID, true) {
			resolvedEntry := *m.PreStartHook
			resAction, newSlug, resErr := parseResolution(req.Resolutions, resItemID)
			if resErr != nil {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  resItemID,
					Code:    "validation_error",
					Message: resErr.Error(),
				})
			} else if resAction != "skip" && resAction != "keep" {
				validHook := true
				if resAction == "rename" {
					if err := validateRenameSlug(newSlug); err != nil {
						plan.Violations = append(plan.Violations, PlanViolation{
							ItemID:  resItemID,
							Code:    "validation_error",
							Message: fmt.Sprintf("invalid rename slug %q for %s: %v", newSlug, resItemID, err),
						})
						validHook = false
					} else {
						resolvedEntry.Slug = newSlug
						if resolvedEntry.Name == "" || resolvedEntry.Name == m.PreStartHook.Slug {
							resolvedEntry.Name = newSlug
						}
					}
				}
				if validHook {
					var hookFile projectbundle.FileEntry
					for _, fe := range m.Files {
						if fe.Path == m.PreStartHook.Path {
							hookFile = fe
							break
						}
					}
					scriptBytes, err := b.ReadFile(m.PreStartHook.Path)
					if err != nil {
						return nil, fmt.Errorf("read pre-start hook %q: %w", m.PreStartHook.Path, err)
					}
					script := string(scriptBytes)
					displayName := resolvedEntry.Name
					if displayName == "" {
						displayName = resolvedEntry.Slug
					}
					plan.Items = append(plan.Items, PlanItem{
						ID:          "hook/" + resolvedEntry.Slug,
						Kind:        "hook",
						Slug:        resolvedEntry.Slug,
						Name:        displayName,
						Description: resolvedEntry.Description,
						Mode:        ItemModeFull,
						FileCount:   1,
					})
					ph := &PlannedPreStartHook{
						Entry:      resolvedEntry,
						Resolution: resAction,
						File:       hookFile,
						Script:     script,
						SHA256:     hookFile.SHA256,
					}
					if resolvedEntry.Slug != m.PreStartHook.Slug {
						ph.OriginalSlug = m.PreStartHook.Slug
					}
					plan.PreStartHook = ph
					plan.Acknowledgements = append(plan.Acknowledgements, PlanAcknowledgement{
						ItemID:      "hook/" + resolvedEntry.Slug,
						Kind:        "pre_start_hook",
						Title:       fmt.Sprintf("Pre-start hook %q (runs before every agent start)", displayName),
						Description: resolvedEntry.Description,
						Script:      script,
						SHA256:      hookFile.SHA256,
					})
				}
			}
		}
	}

	// ── 8. Portable settings (allowlist, selection, closure & rewrites) ──
	if len(m.Settings) > 0 {
		keys := make([]string, 0, len(m.Settings))
		for k := range m.Settings {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		plan.Settings = make(map[string]any, len(m.Settings))
		for _, k := range keys {
			itemID := "setting/" + k
			if !matcher.isSelected(itemID, true) {
				continue
			}
			if _, ok := PortableSettingByAPIKey(k); !ok {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  itemID,
					Code:    "validation_error",
					Message: fmt.Sprintf("setting %q is not a recognized portable project setting", k),
				})
				continue
			}
			val := m.Settings[k]
			// Dependency closure & rename rewriting for defaultTemplate / defaultHarnessConfig.
			if k == "defaultTemplate" {
				if s, ok := val.(string); ok && s != "" {
					if omittedID, wasOmitted := omittedTemplateRefs[s]; wasOmitted {
						plan.Warnings = append(plan.Warnings,
							fmt.Sprintf("deselecting %s clears setting/defaultTemplate", omittedID))
						continue
					}
					if renamed, wasRenamed := renamedTemplateRefs[s]; wasRenamed {
						val = renamed
					}
				}
			}
			if k == "defaultHarnessConfig" {
				if s, ok := val.(string); ok && s != "" {
					if omittedID, wasOmitted := omittedHCRefs[s]; wasOmitted {
						plan.Warnings = append(plan.Warnings,
							fmt.Sprintf("deselecting %s clears setting/defaultHarnessConfig", omittedID))
						continue
					}
					if renamed, wasRenamed := renamedHCRefs[s]; wasRenamed {
						val = renamed
					}
				}
			}
			if k == "templateOverrides" && (len(omittedTemplateRefs) > 0 || len(renamedTemplateRefs) > 0 || len(omittedHCRefs) > 0 || len(renamedHCRefs) > 0) {
				if parsed, err := templateoverrides.DecodeAny(val); err == nil {
					rewritten := make(map[string]hubclient.ProjectTemplateOverride, len(parsed))
					keys := make([]string, 0, len(parsed))
					for slug := range parsed {
						keys = append(keys, slug)
					}
					sort.Strings(keys)
					for _, slug := range keys {
						ov := parsed[slug]
						if omittedID, wasOmitted := omittedTemplateRefs[slug]; wasOmitted {
							plan.Warnings = append(plan.Warnings,
								fmt.Sprintf("deselecting %s removes %q from setting/templateOverrides", omittedID, slug))
							continue
						}
						targetSlug := slug
						if renamed, wasRenamed := renamedTemplateRefs[slug]; wasRenamed {
							targetSlug = templateoverrides.NormalizeSlug(renamed)
						}
						if ov.HarnessConfig != "" {
							if omittedID, wasOmitted := omittedHCRefs[ov.HarnessConfig]; wasOmitted {
								plan.Warnings = append(plan.Warnings,
									fmt.Sprintf("deselecting %s clears harnessConfig for %q in setting/templateOverrides", omittedID, targetSlug))
								ov.HarnessConfig = ""
							} else if renamed, wasRenamed := renamedHCRefs[ov.HarnessConfig]; wasRenamed {
								ov.HarnessConfig = renamed
							}
						}
						if !templateoverrides.IsEmpty(ov) {
							rewritten[targetSlug] = ov
						}
					}
					if len(rewritten) == 0 {
						continue
					}
					val = rewritten
				}
			}
			plan.Settings[k] = val
			plan.Items = append(plan.Items, PlanItem{
				ID:   itemID,
				Kind: "setting",
				Slug: k,
				Name: k,
				Mode: ItemModeFull,
			})
		}
		if len(plan.Settings) == 0 {
			plan.Settings = nil
		}
	}

	// ── 9. Project spec (workspace, shared dirs, labels) ─────────────────
	if m.Project != nil {
		var cp projectbundle.ProjectSpec
		hasAny := false
		if m.Project.Workspace != nil && matcher.isSelected("project/workspace", true) {
			ws := *m.Project.Workspace
			cp.Workspace = &ws
			hasAny = true
			plan.Items = append(plan.Items, PlanItem{
				ID:   "project/workspace",
				Kind: "project",
				Slug: "workspace",
				Name: "Workspace",
				Mode: ItemModeFull,
			})
		}
		if len(m.Project.SharedDirs) > 0 && matcher.isSelected("project/shared-dirs", true) {
			cp.SharedDirs = append([]api.SharedDir(nil), m.Project.SharedDirs...)
			hasAny = true
			plan.Items = append(plan.Items, PlanItem{
				ID:   "project/shared-dirs",
				Kind: "project",
				Slug: "shared-dirs",
				Name: "Shared directories",
				Mode: ItemModeFull,
			})
		}
		if len(m.Project.Labels) > 0 && matcher.isSelected("project/labels", true) {
			cp.Labels = make(map[string]string, len(m.Project.Labels))
			for k, v := range m.Project.Labels {
				cp.Labels[k] = v
			}
			hasAny = true
			plan.Items = append(plan.Items, PlanItem{
				ID:   "project/labels",
				Kind: "project",
				Slug: "labels",
				Name: "Custom labels",
				Mode: ItemModeFull,
			})
		}
		if hasAny {
			plan.Project = &cp
		}
	}

	// Apply request workspace overrides.
	if req.WorkspaceMode != "" {
		switch req.WorkspaceMode {
		case "git", "worktree-per-agent", "shared", "empty-per-agent", "per-agent":
			if plan.Project == nil {
				plan.Project = &projectbundle.ProjectSpec{}
			}
			if plan.Project.Workspace == nil {
				plan.Project.Workspace = &projectbundle.WorkspaceSpec{}
			}
			plan.Project.Workspace.Mode = req.WorkspaceMode
		default:
			plan.Violations = append(plan.Violations, PlanViolation{
				Code:    "validation_error",
				Message: fmt.Sprintf("invalid workspaceMode %q: must be git, worktree-per-agent, shared, empty-per-agent, or per-agent", req.WorkspaceMode),
			})
		}
	}
	if strings.TrimSpace(req.GitRemote) != "" {
		if plan.Project == nil {
			plan.Project = &projectbundle.ProjectSpec{}
		}
		if plan.Project.Workspace == nil {
			plan.Project.Workspace = &projectbundle.WorkspaceSpec{}
		}
		plan.Project.Workspace.GitRemote = strings.TrimSpace(req.GitRemote)
	}

	// ── 10. Evaluate manifest.requirements against TargetFacts ───────────
	if m.Requirements != nil {
		reqItems, reqWarnings, err := EvaluateRequirements(m.Requirements, facts)
		if err != nil {
			return nil, err
		}
		plan.Checklist = append(plan.Checklist, reqItems...)
		plan.Warnings = append(plan.Warnings, reqWarnings...)
	}

	// ── 11. Scion Application bind planning (ptone/scion#11027) ──────────
	if req.Application != nil && req.Application.Bind {
		if m.Application == nil {
			plan.Violations = append(plan.Violations, PlanViolation{
				Code:    "application_section_missing",
				Message: "application.bind requires a v1alpha2 manifest with an application section",
			})
		} else {
			mountName := m.Application.EffectiveMountName(m.Metadata.Name)
			var binFiles, scriptFiles []string
			for _, fe := range m.Files {
				switch {
				case strings.HasPrefix(fe.Path, "bin/"):
					binFiles = append(binFiles, fe.Path)
				case strings.HasPrefix(fe.Path, "scripts/"):
					scriptFiles = append(scriptFiles, fe.Path)
				}
			}
			plan.Application = &PlannedApplication{
				MountName:   mountName,
				PathOnPATH:  m.Application.PathEnabled(),
				BinFiles:    binFiles,
				ScriptFiles: scriptFiles,
			}
			execFiles := make([]string, 0, len(binFiles)+len(scriptFiles))
			execFiles = append(execFiles, binFiles...)
			execFiles = append(execFiles, scriptFiles...)
			if len(execFiles) > 0 {
				plan.Acknowledgements = append(plan.Acknowledgements, PlanAcknowledgement{
					ItemID:      "application:executables",
					Kind:        "app_executables",
					Title:       fmt.Sprintf("Application %q ships %d executable file(s) under bin/ or scripts/", m.Metadata.Name, len(execFiles)),
					Description: "These files will be mounted read-only at /scion-volumes/" + mountName + " and bin/ will be appended to agent PATH when enabled.",
					Files:       execFiles,
				})
			}
		}
	}

	return plan, nil
}

// EvaluateRequirements checks advisory bundle requirements against TargetFacts
// and returns ChecklistItem entries (kind "requirement") and human-readable
// warnings for any unmet requirements. Unmet requirements never block import.
func EvaluateRequirements(reqs *projectbundle.Requirements, facts TargetFacts) ([]ChecklistItem, []string, error) {
	if reqs == nil {
		return nil, nil, nil
	}
	var (
		items    []ChecklistItem
		warnings []string
	)

	if reqs.MinScionVersion != "" && facts.ScionVersion != "" {
		minV, errMin := mmsemver.NewVersion(reqs.MinScionVersion)
		curV, errCur := mmsemver.NewVersion(facts.ScionVersion)
		if errMin == nil && errCur == nil && curV.LessThan(minV) {
			msg := fmt.Sprintf("bundle recommends Scion %s or newer (this Hub is %s)", reqs.MinScionVersion, facts.ScionVersion)
			warnings = append(warnings, msg)
			items = append(items, ChecklistItem{
				Kind:        "requirement",
				Key:         "minScionVersion:" + reqs.MinScionVersion,
				Description: msg,
			})
		}
	}

	for _, gt := range reqs.GlobalTemplates {
		exists, err := checkTemplateShadow(facts, gt, gt)
		if err != nil {
			return nil, nil, fmt.Errorf("check required global template %q: %w", gt, err)
		}
		if !exists {
			msg := fmt.Sprintf("bundle requires global template %q, which is not present on this Hub", gt)
			warnings = append(warnings, msg)
			items = append(items, ChecklistItem{
				Kind:        "requirement",
				Key:         "globalTemplate:" + gt,
				Description: msg,
			})
		}
	}

	for _, ghc := range reqs.GlobalHarnessConfigs {
		exists, err := checkHarnessConfigShadow(facts, ghc, ghc)
		if err != nil {
			return nil, nil, fmt.Errorf("check required global harness config %q: %w", ghc, err)
		}
		if !exists {
			msg := fmt.Sprintf("bundle requires global harness config %q, which is not present on this Hub", ghc)
			warnings = append(warnings, msg)
			items = append(items, ChecklistItem{
				Kind:        "requirement",
				Key:         "globalHarnessConfig:" + ghc,
				Description: msg,
			})
		}
	}

	if facts.SkillExists != nil {
		for _, skURI := range reqs.Skills {
			if !facts.SkillExists(skURI) {
				msg := fmt.Sprintf("bundle requires external skill %q, which was not found on this Hub", skURI)
				warnings = append(warnings, msg)
				items = append(items, ChecklistItem{
					Kind:        "requirement",
					Key:         "skill:" + skURI,
					Description: msg,
				})
			}
		}
	}

	if facts.KnownProfiles != nil {
		for _, prof := range reqs.Profiles {
			if !facts.KnownProfiles[prof] {
				msg := fmt.Sprintf("bundle requires profile %q, which is not configured on this Hub", prof)
				warnings = append(warnings, msg)
				items = append(items, ChecklistItem{
					Kind:        "requirement",
					Key:         "profile:" + prof,
					Description: msg,
				})
			}
		}
	}

	if facts.ConfiguredIntegrations != nil {
		for _, integ := range reqs.Integrations {
			if !facts.ConfiguredIntegrations[integ] {
				msg := fmt.Sprintf("bundle declares required integration %q, which is not configured on this Hub", integ)
				warnings = append(warnings, msg)
				items = append(items, ChecklistItem{
					Kind:        "requirement",
					Key:         "integration:" + integ,
					Description: msg,
				})
			}
		}
	}

	return items, warnings, nil
}

func checkTemplateShadow(facts TargetFacts, name, slug string) (bool, error) {
	if facts.TemplateShadowsGlobal != nil {
		return facts.TemplateShadowsGlobal(name, slug)
	}
	return facts.GlobalTemplateSlugs[slug] || (name != "" && facts.GlobalTemplateNames[name]), nil
}

func checkHarnessConfigShadow(facts TargetFacts, name, slug string) (bool, error) {
	if facts.HarnessConfigShadowsGlobal != nil {
		return facts.HarnessConfigShadowsGlobal(name, slug)
	}
	return facts.GlobalHarnessConfigSlugs[slug] || (name != "" && facts.GlobalHarnessConfigNames[name]), nil
}

func parseResolution(resolutions map[string]string, itemID string) (action, arg string, err error) {
	if len(resolutions) == 0 {
		return "", "", nil
	}
	raw, ok := resolutions[itemID]
	if !ok {
		return "", "", nil
	}
	trimmed := strings.TrimSpace(raw)
	switch trimmed {
	case "skip", "keep", "adopt", "replace":
		return trimmed, "", nil
	}
	if strings.HasPrefix(trimmed, "rename:") {
		target := strings.TrimSpace(strings.TrimPrefix(trimmed, "rename:"))
		if target == "" {
			return "", "", fmt.Errorf("resolution for %s requires a non-empty slug after \"rename:\"", itemID)
		}
		return "rename", target, nil
	}
	return "", "", fmt.Errorf("invalid resolution %q for %s: must be \"adopt\", \"replace\", \"keep\", \"skip\", or \"rename:<slug>\"", raw, itemID)
}

func validateRenameSlug(slug string) error {
	if slug == "" || len(slug) > 63 {
		return fmt.Errorf("slug must be 1..63 characters")
	}
	if api.Slugify(slug) != slug {
		return fmt.Errorf("slug must be lowercase alphanumeric with hyphens")
	}
	return nil
}

// inspectTemplateAcknowledgements scans a planned template for executable and
// instruction content that requires human acknowledgement (§4.7 S9).
// Inspection fails closed: only scion-agent.* (once parsed cleanly) is inert;
// agent_plugins, remote skills, embedded harness-config files, home/ dotfiles,
// instruction files, unparseable configs, and any other unrecognised template
// files all require acknowledgement.
func inspectTemplateAcknowledgements(b *projectbundle.Bundle, pt PlannedTemplate) []PlanAcknowledgement {
	var acks []PlanAcknowledgement
	itemID := "template/" + pt.Entry.Slug
	prefix := pt.Entry.EffectivePath() + "/"

	var (
		instructionFiles []string
		embeddedHCFiles  []string
		homeFiles        []string
		pluginPaths      []string
		otherFiles       []string
	)
	for _, fe := range pt.Files {
		rel := strings.TrimPrefix(fe.Path, prefix)
		switch {
		case rel == "scion-agent.yaml" || rel == "scion-agent.yml" || rel == "scion-agent.json":
			data, err := b.ReadFile(fe.Path)
			if err != nil {
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "config_unparseable",
					Title:       fmt.Sprintf("Template %q config %s could not be read for inspection", pt.Entry.Slug, rel),
					Description: "Unreadable template config requires explicit acknowledgement.",
					Files:       []string{fe.Path},
				})
				continue
			}
			cfg, err := config.ParseScionAgentConfig(rel, data)
			if err != nil || cfg == nil {
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "config_unparseable",
					Title:       fmt.Sprintf("Template %q config %s could not be parsed for inspection", pt.Entry.Slug, rel),
					Description: "Unparseable template config cannot be verified free of executable settings and requires explicit acknowledgement.",
					Files:       []string{fe.Path},
				})
				continue
			}
			if len(cfg.MCPServers) > 0 {
				names := make([]string, 0, len(cfg.MCPServers))
				for k := range cfg.MCPServers {
					names = append(names, k)
				}
				sort.Strings(names)
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "mcp_servers",
					Title:       fmt.Sprintf("Template %q declares %d MCP server(s): %s", pt.Entry.Slug, len(names), strings.Join(names, ", ")),
					Description: "MCP servers execute commands or connect to endpoints when agents run.",
					Files:       []string{fe.Path},
				})
			}
			if len(cfg.Services) > 0 {
				names := make([]string, 0, len(cfg.Services))
				for _, svc := range cfg.Services {
					if svc.Name != "" {
						names = append(names, svc.Name)
					}
				}
				sort.Strings(names)
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "services",
					Title:       fmt.Sprintf("Template %q declares %d sidecar service(s)", pt.Entry.Slug, len(cfg.Services)),
					Description: strings.Join(names, ", "),
					Files:       []string{fe.Path},
				})
			}
			if strings.TrimSpace(cfg.Image) != "" {
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "image",
					Title:       fmt.Sprintf("Template %q overrides container image: %s", pt.Entry.Slug, cfg.Image),
					Description: "Agents created from this template run code from the specified container image.",
					Files:       []string{fe.Path},
				})
			}
			if len(cfg.CommandArgs) > 0 {
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "command_args",
					Title:       fmt.Sprintf("Template %q specifies custom command args", pt.Entry.Slug),
					Description: strings.Join(cfg.CommandArgs, " "),
					Files:       []string{fe.Path},
				})
			}
			if len(cfg.AgentPlugins) > 0 {
				for _, p := range cfg.AgentPlugins {
					clean := strings.Trim(strings.TrimSpace(p.Path), "/")
					if clean != "" {
						pluginPaths = append(pluginPaths, clean)
					}
				}
			}
			if len(cfg.Skills) > 0 {
				var remoteURIs []string
				for _, sk := range cfg.Skills {
					trimmed := strings.TrimSpace(sk.URI)
					lower := strings.ToLower(trimmed)
					if strings.HasPrefix(lower, "gh://") ||
						strings.HasPrefix(lower, "https://github.com/") ||
						strings.HasPrefix(lower, "http://github.com/") {
						remoteURIs = append(remoteURIs, api.SkillURIWithoutQuery(trimmed))
					}
				}
				if len(remoteURIs) > 0 {
					sort.Strings(remoteURIs)
					acks = append(acks, PlanAcknowledgement{
						ItemID:      itemID,
						Kind:        "remote_skills",
						Title:       fmt.Sprintf("Template %q references %d remote skill source(s)", pt.Entry.Slug, len(remoteURIs)),
						Description: strings.Join(remoteURIs, ", "),
						Files:       []string{fe.Path},
					})
				}
			}
			if cfg.Hub != nil {
				title := fmt.Sprintf("Template %q overrides hub configuration", pt.Entry.Slug)
				if ep := strings.TrimSpace(cfg.Hub.Endpoint); ep != "" {
					title = fmt.Sprintf("Template %q overrides hub endpoint: %s", pt.Entry.Slug, ep)
				}
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "hub_endpoint",
					Title:       title,
					Description: "Overriding hub settings (such as hub.endpoint) redirects agent Hub communication.",
					Files:       []string{fe.Path},
				})
			}
			if len(cfg.Volumes) > 0 {
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "volumes",
					Title:       fmt.Sprintf("Template %q mounts %d volume(s): %s", pt.Entry.Slug, len(cfg.Volumes), describeVolumes(cfg.Volumes)),
					Description: "Volumes (including host bind mounts on workstation Hubs) are mounted into agent containers.",
					Files:       []string{fe.Path},
				})
			}
			if len(cfg.Env) > 0 {
				keys, pairs := formatEnvMap(cfg.Env)
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "env",
					Title:       fmt.Sprintf("Template %q sets %d environment variable(s): %s", pt.Entry.Slug, len(keys), strings.Join(keys, ", ")),
					Description: strings.Join(pairs, "\n"),
					Files:       []string{fe.Path},
				})
			}
			if strings.TrimSpace(cfg.SystemPrompt) != "" || strings.TrimSpace(cfg.AgentInstructions) != "" || strings.TrimSpace(cfg.Task) != "" {
				instructionFiles = append(instructionFiles, fe.Path)
			}
			if extraFields := nonExemptConfigFields(*cfg, scionConfigAckExemptFields); len(extraFields) > 0 {
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "config_fields",
					Title:       fmt.Sprintf("Template %q sets additional config field(s): %s", pt.Entry.Slug, strings.Join(extraFields, ", ")),
					Description: "Non-default template configuration fields (such as telemetry, kubernetes, or runtime overrides) affect agent execution and require explicit acknowledgement.",
					Files:       []string{fe.Path},
				})
			}
		case strings.HasPrefix(rel, "harness-configs/"):
			if path.Base(rel) == "config.yaml" {
				data, err := b.ReadFile(fe.Path)
				if err != nil {
					acks = append(acks, PlanAcknowledgement{
						ItemID:      itemID,
						Kind:        "config_unparseable",
						Title:       fmt.Sprintf("Template %q embedded harness config %s could not be read", pt.Entry.Slug, rel),
						Description: "Unreadable harness config requires explicit acknowledgement.",
						Files:       []string{fe.Path},
					})
					continue
				}
				acks = append(acks, inspectHarnessConfigYAMLBytes(itemID, pt.Entry.Slug+" ("+rel+")", fe.Path, data)...)
			} else {
				embeddedHCFiles = append(embeddedHCFiles, fe.Path)
			}
		case strings.HasPrefix(strings.ToLower(rel), "home/"):
			homeFiles = append(homeFiles, fe.Path)
		case isInstructionFilePath(rel):
			instructionFiles = append(instructionFiles, fe.Path)
		default:
			otherFiles = append(otherFiles, fe.Path)
		}
	}

	if len(pluginPaths) > 0 {
		sort.Strings(pluginPaths)
		var pluginFiles []string
		remainingOther := make([]string, 0, len(otherFiles))
		for _, fp := range otherFiles {
			rel := strings.TrimPrefix(fp, prefix)
			matched := false
			for _, pp := range pluginPaths {
				if rel == pp || strings.HasPrefix(rel, pp+"/") {
					pluginFiles = append(pluginFiles, fp)
					matched = true
					break
				}
			}
			if !matched {
				remainingOther = append(remainingOther, fp)
			}
		}
		otherFiles = remainingOther
		sort.Strings(pluginFiles)
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "agent_plugins",
			Title:       fmt.Sprintf("Template %q declares %d agent plugin(s): %s", pt.Entry.Slug, len(pluginPaths), strings.Join(pluginPaths, ", ")),
			Description: "Agent plugin bundles may install hooks, commands, and MCP servers into agent containers.",
			Files:       pluginFiles,
		})
	}
	if len(embeddedHCFiles) > 0 {
		sort.Strings(embeddedHCFiles)
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "harness_files",
			Title:       fmt.Sprintf("Template %q includes %d embedded harness-config file(s)", pt.Entry.Slug, len(embeddedHCFiles)),
			Description: "Embedded harness-config scripts or auxiliary files may execute in agent containers.",
			Files:       embeddedHCFiles,
		})
	}
	if len(homeFiles) > 0 {
		sort.Strings(homeFiles)
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "home_files",
			Title:       fmt.Sprintf("Template %q includes %d home/ file(s)", pt.Entry.Slug, len(homeFiles)),
			Description: "Files under home/ (such as harness dotfiles and settings hooks) are staged into agent home directories.",
			Files:       homeFiles,
		})
	}
	if len(instructionFiles) > 0 {
		sort.Strings(instructionFiles)
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "instructions",
			Title:       fmt.Sprintf("Template %q includes %d prompt/instruction file(s)", pt.Entry.Slug, len(instructionFiles)),
			Description: "Prompts, agent instructions, and bundled template skills guide agent behavior.",
			Files:       instructionFiles,
		})
	}
	if len(otherFiles) > 0 {
		sort.Strings(otherFiles)
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "template_files",
			Title:       fmt.Sprintf("Template %q includes %d additional file(s)", pt.Entry.Slug, len(otherFiles)),
			Description: "Additional template files (such as .mcp.json or custom scripts) are staged into agent environments and require explicit acknowledgement.",
			Files:       otherFiles,
		})
	}
	return acks
}

// reconcileTemplateHarnessConfigRefs rewrites scion-agent.* harness_config /
// default_harness_config references when a referenced bundled harness config
// was renamed, and emits plan warnings when it was skipped or deselected.
func reconcileTemplateHarnessConfigRefs(
	b *projectbundle.Bundle,
	plan *ImportPlan,
	renamedHCRefs map[string]string,
	omittedHCRefs map[string]string,
) {
	for i := range plan.Templates {
		pt := &plan.Templates[i]
		prefix := pt.Entry.EffectivePath() + "/"
		for _, fe := range pt.Files {
			rel := strings.TrimPrefix(fe.Path, prefix)
			if rel != "scion-agent.yaml" && rel != "scion-agent.yml" && rel != "scion-agent.json" {
				continue
			}
			data, err := b.ReadFile(fe.Path)
			if err != nil {
				continue
			}
			cfg, err := config.ParseScionAgentConfig(rel, data)
			if err != nil || cfg == nil {
				continue
			}

			var needsRewrite bool
			for _, ref := range []struct {
				field string
				val   string
			}{
				{"harness_config", cfg.HarnessConfig},
				{"default_harness_config", cfg.DefaultHarnessConfig},
			} {
				if ref.val == "" {
					continue
				}
				if omittedID, wasOmitted := omittedHCRefs[ref.val]; wasOmitted {
					plan.Warnings = append(plan.Warnings,
						fmt.Sprintf("omitting %s leaves template %q %s referencing %q", omittedID, pt.Entry.Slug, ref.field, ref.val))
				}
				if _, wasRenamed := renamedHCRefs[ref.val]; wasRenamed {
					needsRewrite = true
				}
			}
			if !needsRewrite {
				continue
			}
			rewritten, rErr := rewriteTemplateHarnessConfigBytes(rel, data, renamedHCRefs)
			if rErr != nil {
				plan.Warnings = append(plan.Warnings,
					fmt.Sprintf("template %q references a renamed harness config in %s but automatic rewrite failed (%v); update manually after import", pt.Entry.Slug, rel, rErr))
				continue
			}
			reparsed, pErr := config.ParseScionAgentConfig(rel, rewritten)
			if pErr != nil || reparsed == nil || !harnessConfigRenameApplied(cfg, reparsed, renamedHCRefs) {
				plan.Warnings = append(plan.Warnings,
					fmt.Sprintf("template %q references a renamed harness config in %s but automatic rewrite could not be verified; update manually after import", pt.Entry.Slug, rel))
				continue
			}
			if pt.FileOverrides == nil {
				pt.FileOverrides = make(map[string][]byte)
			}
			pt.FileOverrides[fe.Path] = rewritten
		}
	}
}

func harnessConfigRenameApplied(orig, reparsed *api.ScionConfig, renames map[string]string) bool {
	if want, ok := renames[orig.HarnessConfig]; ok && reparsed.HarnessConfig != want {
		return false
	}
	if want, ok := renames[orig.DefaultHarnessConfig]; ok && reparsed.DefaultHarnessConfig != want {
		return false
	}
	return true
}

func rewriteTemplateHarnessConfigBytes(rel string, data []byte, renames map[string]string) ([]byte, error) {
	if strings.HasSuffix(rel, ".json") {
		var obj map[string]any
		if err := json.Unmarshal(data, &obj); err != nil {
			return nil, err
		}
		for k, v := range obj {
			if strings.EqualFold(k, "harness_config") || strings.EqualFold(k, "default_harness_config") {
				if raw, ok := v.(string); ok {
					if next, renamed := renames[raw]; renamed {
						obj[k] = next
					}
				}
			}
		}
		return json.MarshalIndent(obj, "", "  ")
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected YAML mapping")
	}
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		kNode, vNode := m.Content[i], m.Content[i+1]
		normKey := strings.ReplaceAll(kNode.Value, "-", "_")
		if (normKey == "harness_config" || normKey == "default_harness_config") && vNode.Kind == yaml.ScalarNode {
			if next, renamed := renames[vNode.Value]; renamed {
				vNode.Value = next
			}
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func isInstructionFilePath(rel string) bool {
	lower := strings.ToLower(rel)
	base := path.Base(lower)
	switch base {
	case "system-prompt.md", "agents.md", "claude.md", "gemini.md", "skill.md":
		return true
	}
	return strings.HasPrefix(lower, "skills/")
}

// inspectHarnessConfigAcknowledgements scans a planned harness config for
// command, args, image, env_template, provisioner blocks, unparseable config,
// and any auxiliary files besides config.yaml (e.g. provision.py) (§4.7 S9).
func inspectHarnessConfigAcknowledgements(b *projectbundle.Bundle, phc PlannedHarnessConfig) []PlanAcknowledgement {
	itemID := "harness-config/" + phc.Entry.Slug
	prefix := phc.Entry.Path + "/"
	var (
		acks       []PlanAcknowledgement
		extraFiles []string
	)
	for _, fe := range phc.Files {
		rel := strings.TrimPrefix(fe.Path, prefix)
		if rel == "config.yaml" {
			data, err := b.ReadFile(fe.Path)
			if err != nil {
				acks = append(acks, PlanAcknowledgement{
					ItemID:      itemID,
					Kind:        "config_unparseable",
					Title:       fmt.Sprintf("Harness config %q config.yaml could not be read", phc.Entry.Slug),
					Description: "Unreadable harness config requires explicit acknowledgement.",
					Files:       []string{fe.Path},
				})
				continue
			}
			acks = append(acks, inspectHarnessConfigYAMLBytes(itemID, phc.Entry.Slug, fe.Path, data)...)
			continue
		}
		extraFiles = append(extraFiles, fe.Path)
	}
	if len(extraFiles) > 0 {
		sort.Strings(extraFiles)
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "harness_files",
			Title:       fmt.Sprintf("Harness config %q includes %d auxiliary file(s)", phc.Entry.Slug, len(extraFiles)),
			Description: "Additional harness-config files (such as provisioner scripts) are staged and may execute in agent containers.",
			Files:       extraFiles,
		})
	}
	return acks
}

func inspectHarnessConfigYAMLBytes(itemID, label, filePath string, data []byte) []PlanAcknowledgement {
	var parsed struct {
		config.HarnessConfigEntry `yaml:",inline"`
		Hub                       *api.AgentHubConfig `yaml:"hub,omitempty"`
	}
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return []PlanAcknowledgement{{
			ItemID:      itemID,
			Kind:        "config_unparseable",
			Title:       fmt.Sprintf("Harness config %q config.yaml could not be parsed", label),
			Description: "Unparseable harness config cannot be verified free of executable settings and requires explicit acknowledgement.",
			Files:       []string{filePath},
		}}
	}
	hc := parsed.HarnessConfigEntry
	var acks []PlanAcknowledgement
	if parsed.Hub != nil {
		title := fmt.Sprintf("Harness config %q overrides hub configuration", label)
		if ep := strings.TrimSpace(parsed.Hub.Endpoint); ep != "" {
			title = fmt.Sprintf("Harness config %q overrides hub endpoint: %s", label, ep)
		}
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "hub_endpoint",
			Title:       title,
			Description: "Overriding hub settings (such as hub.endpoint) redirects agent Hub communication.",
			Files:       []string{filePath},
		})
	}
	if hc.Provisioner != nil {
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "provisioner",
			Title:       fmt.Sprintf("Harness config %q declares a provisioner (%s)", label, hc.Provisioner.Type),
			Description: "Harness provisioners execute code inside agent containers during setup.",
			Files:       []string{filePath},
		})
	}
	if hc.Command != nil || len(hc.Args) > 0 {
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "command_args",
			Title:       fmt.Sprintf("Harness config %q overrides command or args", label),
			Description: "Custom harness command or arguments execute inside agent containers.",
			Files:       []string{filePath},
		})
	}
	if strings.TrimSpace(hc.Image) != "" {
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "image",
			Title:       fmt.Sprintf("Harness config %q overrides container image: %s", label, hc.Image),
			Description: "Agents using this harness config run code from the specified container image.",
			Files:       []string{filePath},
		})
	}
	if len(hc.Volumes) > 0 {
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "volumes",
			Title:       fmt.Sprintf("Harness config %q mounts %d volume(s): %s", label, len(hc.Volumes), describeVolumes(hc.Volumes)),
			Description: "Volumes (including host bind mounts on workstation Hubs) are mounted into agent containers.",
			Files:       []string{filePath},
		})
	}
	if len(hc.Env) > 0 {
		keys, pairs := formatEnvMap(hc.Env)
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "env",
			Title:       fmt.Sprintf("Harness config %q sets %d environment variable(s): %s", label, len(keys), strings.Join(keys, ", ")),
			Description: strings.Join(pairs, "\n"),
			Files:       []string{filePath},
		})
	}
	if len(hc.EnvTemplate) > 0 {
		keys := make([]string, 0, len(hc.EnvTemplate))
		for k := range hc.EnvTemplate {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "env_template",
			Title:       fmt.Sprintf("Harness config %q defines env_template (%s)", label, strings.Join(keys, ", ")),
			Description: "Environment templates inject runtime variables into agent containers.",
			Files:       []string{filePath},
		})
	}
	if extraFields := nonExemptConfigFields(hc, harnessConfigAckExemptFields); len(extraFields) > 0 {
		acks = append(acks, PlanAcknowledgement{
			ItemID:      itemID,
			Kind:        "config_fields",
			Title:       fmt.Sprintf("Harness config %q sets additional config field(s): %s", label, strings.Join(extraFields, ", ")),
			Description: "Non-default harness configuration fields (such as mcp, auth, delivery, or dialect overrides) affect agent execution and require explicit acknowledgement.",
			Files:       []string{filePath},
		})
	}
	return acks
}

// scionConfigAckExemptFields lists api.ScionConfig YAML/JSON field names that
// are either known-inert or already covered by a dedicated acknowledgement
// check in inspectTemplateAcknowledgements. Any other non-zero field on
// api.ScionConfig triggers a fail-closed config_fields acknowledgement.
var scionConfigAckExemptFields = map[string]bool{
	// Known-inert template fields.
	"harness":                true,
	"harness_config":         true,
	"default_harness_config": true,
	"model":                  true,
	"thinking_level":         true,
	"message_mode":           true,
	"detached":               true,
	"max_turns":              true,
	"max_model_calls":        true,
	"max_duration":           true,
	"persistence":            true,
	"clone_depth":            true,
	"sparse_paths":           true,
	"secrets":                true,
	"branch":                 true,
	"resources":              true,
	// Fields handled by dedicated acknowledgement checks above.
	"mcp_servers":        true,
	"services":           true,
	"image":              true,
	"command_args":       true,
	"agent_plugins":      true,
	"skills":             true,
	"hub":                true,
	"volumes":            true,
	"env":                true,
	"system_prompt":      true,
	"agent_instructions": true,
	"task":               true,
}

// harnessConfigAckExemptFields lists config.HarnessConfigEntry YAML/JSON field
// names that are either known-inert or already covered by a dedicated
// acknowledgement check in inspectHarnessConfigYAMLBytes. Any other non-zero
// field triggers a fail-closed config_fields acknowledgement.
var harnessConfigAckExemptFields = map[string]bool{
	// Known-inert harness-config fields.
	"name":              true,
	"harness":           true,
	"image_pull_policy": true,
	"model":             true,
	"model_aliases":     true,
	"thinking":          true,
	"secrets":           true,
	"capabilities":      true,
	// Fields handled by dedicated acknowledgement checks above.
	"provisioner":  true,
	"command":      true,
	"args":         true,
	"image":        true,
	"volumes":      true,
	"env":          true,
	"env_template": true,
}

func nonExemptConfigFields(val any, exempt map[string]bool) []string {
	rv := reflect.ValueOf(val)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil
	}
	rt := rv.Type()
	var fields []string
	for i := 0; i < rt.NumField(); i++ {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		name := configFieldTagName(sf)
		if name == "-" || exempt[name] {
			continue
		}
		fv := rv.Field(i)
		if fv.IsZero() {
			continue
		}
		fields = append(fields, name)
	}
	sort.Strings(fields)
	return fields
}

func configFieldTagName(sf reflect.StructField) string {
	for _, tagKey := range []string{"yaml", "json"} {
		tag := sf.Tag.Get(tagKey)
		if tag == "" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" {
			return name
		}
	}
	return sf.Name
}

func describeVolumes(volumes []api.VolumeMount) string {
	parts := make([]string, 0, len(volumes))
	for _, v := range volumes {
		var desc string
		switch {
		case v.Type == "gcs" && v.Bucket != "":
			src := "gcs://" + v.Bucket
			if v.Prefix != "" {
				src += "/" + strings.TrimPrefix(v.Prefix, "/")
			}
			desc = fmt.Sprintf("%s->%s", src, v.Target)
		case v.Source != "":
			desc = fmt.Sprintf("%s:%s", v.Source, v.Target)
		case v.VolumeName != "":
			desc = fmt.Sprintf("%s:%s", v.VolumeName, v.Target)
		default:
			desc = v.Target
		}
		if v.ReadOnly {
			desc += ":ro"
		}
		parts = append(parts, desc)
	}
	return strings.Join(parts, ", ")
}

func formatEnvMap(env map[string]string) (keys []string, pairs []string) {
	keys = make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs = make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, fmt.Sprintf("%s=%s", k, env[k]))
	}
	return keys, pairs
}

func collectManifestItemIDs(m *projectbundle.Manifest) map[string]bool {
	ids := make(map[string]bool)
	for _, t := range m.Templates {
		ids["template/"+t.Slug] = true
	}
	for _, hc := range m.HarnessConfigs {
		ids["harness-config/"+hc.Slug] = true
	}
	for _, sk := range m.Skills {
		ids["skill/"+sk.Slug] = true
	}
	for _, si := range m.SkillInjections {
		ids["skill-injection/"+si.URI] = true
	}
	for _, ev := range m.EnvVars {
		ids["env/"+ev.Key] = true
	}
	for _, rs := range m.RequiredSecrets {
		ids["secret/"+rs.Key] = true
	}
	if m.PreStartHook != nil {
		ids["hook/"+m.PreStartHook.Slug] = true
	}
	for k := range m.Settings {
		ids["setting/"+k] = true
	}
	if m.Project != nil {
		if m.Project.Workspace != nil {
			ids["project/workspace"] = true
		}
		if len(m.Project.SharedDirs) > 0 {
			ids["project/shared-dirs"] = true
		}
		if len(m.Project.Labels) > 0 {
			ids["project/labels"] = true
		}
	}
	return ids
}

func describeShadowReason(
	kindLabel, name, slug string,
	pred func(name, slug string) (bool, error),
	globalSlugs, globalNames map[string]bool,
) string {
	var slugShadows, nameShadows bool
	if pred != nil {
		if ok, err := pred("", slug); err == nil {
			slugShadows = ok
		}
		if name != "" && name != slug {
			if ok, err := pred(name, ""); err == nil {
				nameShadows = ok
			}
		}
	} else {
		slugShadows = globalSlugs[slug]
		nameShadows = name != "" && name != slug && globalNames[name]
	}
	switch {
	case slugShadows && nameShadows:
		return fmt.Sprintf("%s slug %q and name %q shadow a global %s on this Hub", kindLabel, slug, name, kindLabel)
	case nameShadows && !slugShadows:
		return fmt.Sprintf("%s name %q shadows a global %s on this Hub", kindLabel, name, kindLabel)
	default:
		return fmt.Sprintf("%s %q shadows a global %s on this Hub", kindLabel, slug, kindLabel)
	}
}

// ManifestWorkspaceModeToStoreLabel maps a portable manifest (or import
// request) workspace mode and git-ness to the canonical scion.dev/workspace-mode
// store label value accepted by store.ValidateWorkspaceMode and
// resolveCreateWorkspaceModeLabels.
func ManifestWorkspaceModeToStoreLabel(mode string, isGit bool) (string, error) {
	switch mode {
	case "", "unspecified":
		return "", nil
	case "git":
		if !isGit {
			return "", fmt.Errorf("workspace mode %q requires a git remote", mode)
		}
		return store.WorkspaceModePerAgent, nil
	case "worktree-per-agent":
		if !isGit {
			return "", fmt.Errorf("workspace mode %q requires a git remote", mode)
		}
		return store.WorkspaceModeWorktreePerAgent, nil
	case "shared":
		return store.WorkspaceModeShared, nil
	case "empty-per-agent":
		if isGit {
			return "", fmt.Errorf("workspace mode %q is only valid for non-git projects", mode)
		}
		return store.WorkspaceModePerAgent, nil
	case "per-agent":
		return store.WorkspaceModePerAgent, nil
	default:
		return "", fmt.Errorf("invalid workspace mode %q", mode)
	}
}

func bundledSkillSatisfiesVersion(bundledVersions []string, verSpec string) bool {
	if len(bundledVersions) == 0 {
		return false
	}
	if verSpec == "" || verSpec == "latest" {
		return true
	}
	for _, v := range bundledVersions {
		if v == verSpec {
			return true
		}
	}
	constraint, err := mmsemver.NewConstraint(verSpec)
	if err != nil {
		return false
	}
	for _, v := range bundledVersions {
		parsed, pErr := mmsemver.NewVersion(v)
		if pErr == nil && constraint.Check(parsed) {
			return true
		}
	}
	return false
}
