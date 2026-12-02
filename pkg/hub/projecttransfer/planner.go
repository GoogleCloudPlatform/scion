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
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	mmsemver "github.com/Masterminds/semver/v3"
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
}

// ImportRequest captures the caller's import options.
type ImportRequest struct {
	DryRun                       bool   `json:"dryRun,omitempty"`
	Name                         string `json:"name,omitempty"`
	Slug                         string `json:"slug,omitempty"`
	AsTemplate                   bool   `json:"asTemplate,omitempty"`
	GitRemote                    string `json:"gitRemote,omitempty"`
	WorkspaceMode                string `json:"workspaceMode,omitempty"`
	AcknowledgeExecutableContent bool   `json:"acknowledgeExecutableContent,omitempty"`
	ExpectedDigest               string `json:"expectedDigest,omitempty"`
}

// ManifestSummary is the lightweight manifest metadata echoed in ImportPlan.
type ManifestSummary struct {
	APIVersion          string `json:"apiVersion"`
	Name                string `json:"name"`
	DisplayName         string `json:"displayName,omitempty"`
	Version             string `json:"version,omitempty"`
	Description         string `json:"description,omitempty"`
	TemplateCount       int    `json:"templateCount"`
	HarnessConfigCount  int    `json:"harnessConfigCount,omitempty"`
	SkillCount          int    `json:"skillCount,omitempty"`
	SkillInjectionCount int    `json:"skillInjectionCount,omitempty"`
	EnvVarCount         int    `json:"envVarCount,omitempty"`
	RequiredSecretCount int    `json:"requiredSecretCount,omitempty"`
	HasPreStartHook     bool   `json:"hasPreStartHook,omitempty"`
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
	Files []projectbundle.FileEntry   `json:"files"`
}

// PlannedHarnessConfig is one harness config to be created by the import executor.
type PlannedHarnessConfig struct {
	Entry projectbundle.HarnessConfigEntry `json:"entry"`
	Files []projectbundle.FileEntry        `json:"files"`
}

// PlannedSkill is one project-scoped skill and its versions to be created.
type PlannedSkill struct {
	Entry    projectbundle.SkillEntry `json:"entry"`
	Versions []PlannedSkillVersion    `json:"versions"`
}

// PlannedSkillVersion is one skill version and its verified files.
type PlannedSkillVersion struct {
	Entry projectbundle.SkillVersionEntry `json:"entry"`
	Files []projectbundle.FileEntry       `json:"files"`
}

// PlannedPreStartHook is the active pre-start hook to be created on import.
type PlannedPreStartHook struct {
	Entry  projectbundle.PreStartHookEntry `json:"entry"`
	File   projectbundle.FileEntry         `json:"file"`
	Script string                          `json:"script"`
	SHA256 string                          `json:"sha256"`
}

// PlanAcknowledgement describes executable or instruction content in the bundle
// that requires explicit human acknowledgement (acknowledgeExecutableContent: true)
// before import executes (§4.7 S8/S9).
type PlanAcknowledgement struct {
	ItemID      string `json:"itemId"`
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Script      string `json:"script,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
}

// ChecklistItem describes one post-import setup step the importer must complete
// (e.g. creating a required secret or setting a sensitive env var).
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
	Digest           string                              `json:"digest"`
	Name             string                              `json:"name"`
	Slug             string                              `json:"slug"`
	Manifest         ManifestSummary                     `json:"manifest"`
	Readme           string                              `json:"readme,omitempty"`
	Items            []PlanItem                          `json:"items"`
	Templates        []PlannedTemplate                   `json:"-"`
	HarnessConfigs   []PlannedHarnessConfig              `json:"-"`
	Skills           []PlannedSkill                      `json:"-"`
	SkillInjections  []projectbundle.SkillInjectionEntry `json:"-"`
	EnvVars          []projectbundle.EnvVarEntry         `json:"-"`
	RequiredSecrets  []api.RequiredSecret                `json:"-"`
	PreStartHook     *PlannedPreStartHook                `json:"-"`
	Settings         map[string]any                      `json:"-"`
	Project          *projectbundle.ProjectSpec          `json:"-"`
	Acknowledgements []PlanAcknowledgement               `json:"acknowledgements,omitempty"`
	Checklist        []ChecklistItem                     `json:"checklist,omitempty"`
	Conflicts        []PlanConflict                      `json:"conflicts,omitempty"`
	Warnings         []string                            `json:"warnings,omitempty"`
	Violations       []PlanViolation                     `json:"violations,omitempty"`
}

// Plan produces a deterministic ImportPlan from a verified Bundle, caller
// request, and TargetFacts across all v1 resource kinds.
func Plan(b *projectbundle.Bundle, req ImportRequest, facts TargetFacts) (*ImportPlan, error) {
	m := b.Manifest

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

	// ── 1. Templates ─────────────────────────────────────────────────────
	for _, tmpl := range m.Templates {
		prefix := tmpl.Path + "/"
		var tFiles []projectbundle.FileEntry
		for _, fe := range m.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				tFiles = append(tFiles, fe)
			}
		}

		itemID := "template/" + tmpl.Slug
		displayName := tmpl.Name
		if displayName == "" {
			displayName = tmpl.Slug
		}

		plan.Items = append(plan.Items, PlanItem{
			ID:          itemID,
			Kind:        "template",
			Slug:        tmpl.Slug,
			Name:        displayName,
			Description: tmpl.Description,
			Mode:        "full",
			FileCount:   len(tFiles),
		})
		plan.Templates = append(plan.Templates, PlannedTemplate{
			Entry: tmpl,
			Files: tFiles,
		})

		var (
			shadowsGlobal bool
			err           error
		)
		if facts.TemplateShadowsGlobal != nil {
			shadowsGlobal, err = facts.TemplateShadowsGlobal(displayName, tmpl.Slug)
			if err != nil {
				return nil, fmt.Errorf("check global template shadow for %q: %w", tmpl.Slug, err)
			}
		} else {
			shadowsGlobal = facts.GlobalTemplateSlugs[tmpl.Slug] ||
				(tmpl.Name != "" && facts.GlobalTemplateNames[tmpl.Name])
		}
		if shadowsGlobal {
			if facts.Hosted {
				plan.Conflicts = append(plan.Conflicts, PlanConflict{
					ItemID:  itemID,
					Kind:    "template",
					Slug:    tmpl.Slug,
					Reason:  fmt.Sprintf("template %q shadows a global template on this Hub", tmpl.Slug),
					Options: []string{"rename", "skip"},
				})
			} else {
				plan.Warnings = append(plan.Warnings,
					fmt.Sprintf("template %q shadows a global template; agents in this project will resolve to the project copy", tmpl.Slug))
			}
		}
	}

	// ── 2. Harness configs ───────────────────────────────────────────────
	for _, hc := range m.HarnessConfigs {
		prefix := hc.Path + "/"
		var hcFiles []projectbundle.FileEntry
		for _, fe := range m.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				hcFiles = append(hcFiles, fe)
			}
		}

		itemID := "harness-config/" + hc.Slug
		displayName := hc.Name
		if displayName == "" {
			displayName = hc.Slug
		}

		plan.Items = append(plan.Items, PlanItem{
			ID:          itemID,
			Kind:        "harness-config",
			Slug:        hc.Slug,
			Name:        displayName,
			Description: hc.Description,
			Mode:        "full",
			FileCount:   len(hcFiles),
		})
		plan.HarnessConfigs = append(plan.HarnessConfigs, PlannedHarnessConfig{
			Entry: hc,
			Files: hcFiles,
		})

		var (
			shadowsGlobal bool
			err           error
		)
		if facts.HarnessConfigShadowsGlobal != nil {
			shadowsGlobal, err = facts.HarnessConfigShadowsGlobal(displayName, hc.Slug)
			if err != nil {
				return nil, fmt.Errorf("check global harness config shadow for %q: %w", hc.Slug, err)
			}
		} else {
			shadowsGlobal = facts.GlobalHarnessConfigSlugs[hc.Slug] ||
				(hc.Name != "" && facts.GlobalHarnessConfigNames[hc.Name])
		}
		if shadowsGlobal {
			if facts.Hosted {
				plan.Conflicts = append(plan.Conflicts, PlanConflict{
					ItemID:  itemID,
					Kind:    "harness-config",
					Slug:    hc.Slug,
					Reason:  fmt.Sprintf("harness config %q shadows a global harness config on this Hub", hc.Slug),
					Options: []string{"rename", "skip"},
				})
			} else {
				plan.Warnings = append(plan.Warnings,
					fmt.Sprintf("harness config %q shadows a global harness config; agents in this project will resolve to the project copy", hc.Slug))
			}
		}
	}

	// ── 3. Project skills ────────────────────────────────────────────────
	for _, sk := range m.Skills {
		var (
			plannedVersions []PlannedSkillVersion
			totalFiles      int
		)
		for _, ver := range sk.Versions {
			prefix := ver.Path + "/"
			var vFiles []projectbundle.FileEntry
			for _, fe := range m.Files {
				if strings.HasPrefix(fe.Path, prefix) {
					vFiles = append(vFiles, fe)
				}
			}
			totalFiles += len(vFiles)
			plannedVersions = append(plannedVersions, PlannedSkillVersion{
				Entry: ver,
				Files: vFiles,
			})
		}
		displayName := sk.Name
		if displayName == "" {
			displayName = sk.Slug
		}
		plan.Items = append(plan.Items, PlanItem{
			ID:          "skill/" + sk.Slug,
			Kind:        "skill",
			Slug:        sk.Slug,
			Name:        displayName,
			Description: sk.Description,
			Mode:        "full",
			FileCount:   totalFiles,
		})
		plan.Skills = append(plan.Skills, PlannedSkill{
			Entry:    sk,
			Versions: plannedVersions,
		})
	}

	// ── 4. Skill injections ──────────────────────────────────────────────
	if len(m.SkillInjections) > 0 {
		bundledSkills := make(map[string][]string, len(plan.Skills))
		for _, ps := range plan.Skills {
			for _, pv := range ps.Versions {
				bundledSkills[ps.Entry.Slug] = append(bundledSkills[ps.Entry.Slug], pv.Entry.Version)
			}
		}
		plan.SkillInjections = append([]projectbundle.SkillInjectionEntry(nil), m.SkillInjections...)
		for _, si := range m.SkillInjections {
			plan.Items = append(plan.Items, PlanItem{
				ID:   "skill-injection/" + si.URI,
				Kind: "skill-injection",
				Slug: si.URI,
				Name: si.URI,
				Mode: "full",
			})
			if !strings.HasPrefix(si.URI, api.PlatformSkillScheme+"://") {
				if u, parseErr := api.ParseSkillURI(si.URI); parseErr == nil && u.Scope == "project" && u.ScopeID == "" {
					if !bundledSkillSatisfiesVersion(bundledSkills[u.Name], u.Version) {
						plan.Warnings = append(plan.Warnings,
							fmt.Sprintf("skill injection %q does not resolve to any bundled version of skill %q", si.URI, u.Name))
					}
				}
			}
		}
	}

	// ── 5. Env vars (plain created, sensitive -> checklist) ──────────────
	if len(m.EnvVars) > 0 {
		plan.EnvVars = append([]projectbundle.EnvVarEntry(nil), m.EnvVars...)
		for _, ev := range m.EnvVars {
			mode := "full"
			if ev.Sensitive {
				mode = "declaration"
				plan.Checklist = append(plan.Checklist, ChecklistItem{
					Kind:        "env",
					Key:         ev.Key,
					Description: ev.Description,
				})
			}
			plan.Items = append(plan.Items, PlanItem{
				ID:          "env/" + ev.Key,
				Kind:        "env",
				Slug:        ev.Key,
				Name:        ev.Key,
				Description: ev.Description,
				Mode:        mode,
			})
		}
	}

	// ── 6. Required secrets (-> checklist, never auto-bound) ─────────────
	if len(m.RequiredSecrets) > 0 {
		plan.RequiredSecrets = append([]api.RequiredSecret(nil), m.RequiredSecrets...)
		for _, rs := range m.RequiredSecrets {
			plan.Items = append(plan.Items, PlanItem{
				ID:          "secret/" + rs.Key,
				Kind:        "secret",
				Slug:        rs.Key,
				Name:        rs.Key,
				Description: rs.Description,
				Mode:        "declaration",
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
		hookID := "hook/" + m.PreStartHook.Slug
		displayName := m.PreStartHook.Name
		if displayName == "" {
			displayName = m.PreStartHook.Slug
		}
		plan.Items = append(plan.Items, PlanItem{
			ID:          hookID,
			Kind:        "hook",
			Slug:        m.PreStartHook.Slug,
			Name:        displayName,
			Description: m.PreStartHook.Description,
			Mode:        "full",
			FileCount:   1,
		})
		plan.PreStartHook = &PlannedPreStartHook{
			Entry:  *m.PreStartHook,
			File:   hookFile,
			Script: script,
			SHA256: hookFile.SHA256,
		}
		plan.Acknowledgements = append(plan.Acknowledgements, PlanAcknowledgement{
			ItemID:      hookID,
			Kind:        "pre_start_hook",
			Title:       fmt.Sprintf("Pre-start hook %q (runs before every agent start)", displayName),
			Description: m.PreStartHook.Description,
			Script:      script,
			SHA256:      hookFile.SHA256,
		})
	}

	// ── 8. Portable settings (allowlist check) ───────────────────────────
	if len(m.Settings) > 0 {
		keys := make([]string, 0, len(m.Settings))
		for k := range m.Settings {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		plan.Settings = make(map[string]any, len(m.Settings))
		for _, k := range keys {
			if _, ok := PortableSettingByAPIKey(k); !ok {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  "setting/" + k,
					Code:    "validation_error",
					Message: fmt.Sprintf("setting %q is not a recognized portable project setting", k),
				})
				continue
			}
			plan.Settings[k] = m.Settings[k]
			plan.Items = append(plan.Items, PlanItem{
				ID:   "setting/" + k,
				Kind: "setting",
				Slug: k,
				Name: k,
				Mode: "full",
			})
		}
	}

	// ── 9. Project spec (workspace, shared dirs, labels) ─────────────────
	if m.Project != nil {
		cp := *m.Project
		if m.Project.Workspace != nil {
			ws := *m.Project.Workspace
			cp.Workspace = &ws
		}
		if len(m.Project.SharedDirs) > 0 {
			cp.SharedDirs = append([]api.SharedDir(nil), m.Project.SharedDirs...)
		}
		if len(m.Project.Labels) > 0 {
			cp.Labels = make(map[string]string, len(m.Project.Labels))
			for k, v := range m.Project.Labels {
				cp.Labels[k] = v
			}
		}
		plan.Project = &cp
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

	return plan, nil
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
