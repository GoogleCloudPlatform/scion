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
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Inventory inspects the source project without downloading file blobs and
// returns every candidate item (full, declaration, and excluded with reasons),
// the dependency graph (dependsOn), computed requirements, metadata defaults,
// and dependency-closure warnings for sel.
//
// If sel explicitly includes an excluded-mode item, Inventory returns a
// *SelectionError.
func (c *Collector) Inventory(ctx context.Context, src ExportSource, projectID string, sel *Selection) (*ExportInventory, error) {
	project, err := src.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	matcher := newSelectionMatcher(sel)
	excludedReasons := make(map[string]string)

	name := api.Slugify(project.Slug)
	if name == "" {
		name = api.Slugify(project.Name)
	}
	if name == "" {
		name = "project"
	}

	inv := &ExportInventory{
		Items: make([]InventoryItem, 0),
		MetadataDefaults: ExportMetadataDefaults{
			Name:        name,
			DisplayName: project.Name,
		},
	}

	var (
		warnings     []string
		reqTemplates = make(map[string]bool)
		reqHCs       = make(map[string]bool)
		reqSkills    = make(map[string]bool)
		reqProfiles  = make(map[string]bool)
		secretMap    = make(map[string]api.RequiredSecret)
	)

	mergeSecret := func(rs api.RequiredSecret) {
		mergeRequiredSecret(secretMap, rs)
	}

	// ── 1. Project spec items & excluded Hub-specific bindings ──────────
	projSpec := collectProjectSpec(project, c.FilterLabels)
	if projSpec != nil {
		if projSpec.Workspace != nil {
			item := InventoryItem{
				ID:              "project/workspace",
				Kind:            "project",
				Slug:            "workspace",
				Name:            "Workspace",
				Mode:            ItemModeFull,
				DefaultSelected: true,
				Selected:        matcher.isSelected("project/workspace", true),
			}
			if project.Labels != nil && project.Labels[store.LabelWorkspaceMode] == "linked" {
				item.Warnings = append(item.Warnings, "linked workspace mode is exported as unspecified")
			}
			inv.Items = append(inv.Items, item)
		}
		if len(projSpec.SharedDirs) > 0 {
			inv.Items = append(inv.Items, InventoryItem{
				ID:              "project/shared-dirs",
				Kind:            "project",
				Slug:            "shared-dirs",
				Name:            "Shared directories",
				Mode:            ItemModeFull,
				DefaultSelected: true,
				Selected:        matcher.isSelected("project/shared-dirs", true),
			})
		}
		if len(projSpec.Labels) > 0 {
			inv.Items = append(inv.Items, InventoryItem{
				ID:              "project/labels",
				Kind:            "project",
				Slug:            "labels",
				Name:            "Custom labels",
				Mode:            ItemModeFull,
				DefaultSelected: true,
				Selected:        matcher.isSelected("project/labels", true),
			})
		}
	}
	if project.DefaultRuntimeBrokerID != "" {
		reason := "Runtime Broker bindings are specific to this Hub"
		excludedReasons["project/default-runtime-broker"] = reason
		inv.Items = append(inv.Items, InventoryItem{
			ID:     "project/default-runtime-broker",
			Kind:   "project",
			Slug:   "default-runtime-broker",
			Name:   "Default Runtime Broker",
			Mode:   ItemModeExcluded,
			Reason: reason,
		})
	}
	if project.GitHubInstallationID != nil {
		reason := "GitHub App installation bindings are specific to this Hub"
		excludedReasons["project/github-installation"] = reason
		inv.Items = append(inv.Items, InventoryItem{
			ID:     "project/github-installation",
			Kind:   "project",
			Slug:   "github-installation",
			Name:   "GitHub App installation",
			Mode:   ItemModeExcluded,
			Reason: reason,
		})
	}
	if project.GitIdentity != nil {
		reason := "Personal Git identity is not exported"
		excludedReasons["project/git-identity"] = reason
		inv.Items = append(inv.Items, InventoryItem{
			ID:     "project/git-identity",
			Kind:   "project",
			Slug:   "git-identity",
			Name:   "Git identity",
			Mode:   ItemModeExcluded,
			Reason: reason,
		})
	}

	// ── 2. Templates ────────────────────────────────────────────────────
	templates, err := src.ListProjectTemplates(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project templates: %w", err)
	}
	sort.Slice(templates, func(i, j int) bool {
		return templates[i].Slug < templates[j].Slug
	})
	// projectTemplateRef maps both slug and name -> itemID ("template/<slug>")
	projectTemplateRef := make(map[string]string)
	selectedTemplates := make(map[string]bool)
	for i := range templates {
		tmpl := &templates[i]
		id := "template/" + tmpl.Slug
		displayName := tmpl.Name
		if displayName == "" {
			displayName = tmpl.Slug
		}
		if tmpl.Status != store.TemplateStatusActive {
			reason := fmt.Sprintf("template status is %q (only active templates are exported)", tmpl.Status)
			excludedReasons[id] = reason
			inv.Items = append(inv.Items, InventoryItem{
				ID:          id,
				Kind:        "template",
				Slug:        tmpl.Slug,
				Name:        displayName,
				Description: tmpl.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			continue
		}
		if len(tmpl.Files) == 0 {
			reason := "template has no files"
			excludedReasons[id] = reason
			inv.Items = append(inv.Items, InventoryItem{
				ID:          id,
				Kind:        "template",
				Slug:        tmpl.Slug,
				Name:        displayName,
				Description: tmpl.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			continue
		}
		projectTemplateRef[tmpl.Slug] = id
		if tmpl.Name != "" {
			projectTemplateRef[tmpl.Name] = id
		}
		selected := matcher.isSelected(id, true)
		if selected {
			selectedTemplates[tmpl.Slug] = true
			if tmpl.Name != "" {
				selectedTemplates[tmpl.Name] = true
			}
			if tmpl.AgentConfig != nil {
				for _, rs := range tmpl.AgentConfig.Secrets {
					mergeSecret(rs)
				}
			}
		}
		inv.Items = append(inv.Items, InventoryItem{
			ID:              id,
			Kind:            "template",
			Slug:            tmpl.Slug,
			Name:            displayName,
			Description:     tmpl.Description,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        selected,
			FileCount:       len(tmpl.Files),
		})
	}

	// ── 3. Harness configs ──────────────────────────────────────────────
	hcs, err := src.ListProjectHarnessConfigs(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project harness configs: %w", err)
	}
	sort.Slice(hcs, func(i, j int) bool {
		return hcs[i].Slug < hcs[j].Slug
	})
	projectHCRef := make(map[string]string)
	selectedHCs := make(map[string]bool)
	for i := range hcs {
		hc := &hcs[i]
		id := "harness-config/" + hc.Slug
		displayName := hc.Name
		if displayName == "" {
			displayName = hc.Slug
		}
		if hc.Status != store.HarnessConfigStatusActive {
			reason := fmt.Sprintf("harness config status is %q (only active harness configs are exported)", hc.Status)
			excludedReasons[id] = reason
			inv.Items = append(inv.Items, InventoryItem{
				ID:          id,
				Kind:        "harness-config",
				Slug:        hc.Slug,
				Name:        displayName,
				Description: hc.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			continue
		}
		if len(hc.Files) == 0 {
			reason := "harness config has no files"
			excludedReasons[id] = reason
			inv.Items = append(inv.Items, InventoryItem{
				ID:          id,
				Kind:        "harness-config",
				Slug:        hc.Slug,
				Name:        displayName,
				Description: hc.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			continue
		}
		projectHCRef[hc.Slug] = id
		if hc.Name != "" {
			projectHCRef[hc.Name] = id
		}
		selected := matcher.isSelected(id, true)
		if selected {
			selectedHCs[hc.Slug] = true
			if hc.Name != "" {
				selectedHCs[hc.Name] = true
			}
			if hc.Config != nil {
				for _, rs := range hc.Config.Secrets {
					mergeSecret(rs)
				}
			}
		}
		inv.Items = append(inv.Items, InventoryItem{
			ID:              id,
			Kind:            "harness-config",
			Slug:            hc.Slug,
			Name:            displayName,
			Description:     hc.Description,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        selected,
			FileCount:       len(hc.Files),
		})
	}

	// ── 4. Skills ───────────────────────────────────────────────────────
	skills, err := src.ListProjectSkills(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project skills: %w", err)
	}
	sort.Slice(skills, func(i, j int) bool {
		return skills[i].Slug < skills[j].Slug
	})
	projectSkillRef := make(map[string]string)
	selectedSkills := make(map[string]bool)
	for i := range skills {
		sk := &skills[i]
		id := "skill/" + sk.Slug
		displayName := sk.Name
		if displayName == "" {
			displayName = sk.Slug
		}
		versions, err := src.ListSkillVersions(ctx, sk.ID)
		if err != nil {
			return nil, fmt.Errorf("list versions for skill %q: %w", sk.Slug, err)
		}
		latest := selectLatestPublishedSkillVersion(versions)
		if latest == nil || len(latest.Files) == 0 {
			reason := "skill has no published non-deprecated version with files"
			excludedReasons[id] = reason
			inv.Items = append(inv.Items, InventoryItem{
				ID:          id,
				Kind:        "skill",
				Slug:        sk.Slug,
				Name:        displayName,
				Description: sk.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			continue
		}
		projectSkillRef[sk.Slug] = id
		if sk.Name != "" {
			projectSkillRef[sk.Name] = id
		}
		selected := matcher.isSelected(id, true)
		if selected {
			selectedSkills[sk.Slug] = true
			if sk.Name != "" {
				selectedSkills[sk.Name] = true
			}
		}
		inv.Items = append(inv.Items, InventoryItem{
			ID:              id,
			Kind:            "skill",
			Slug:            sk.Slug,
			Name:            displayName,
			Description:     sk.Description,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        selected,
			FileCount:       len(latest.Files),
		})
	}

	// ── 5. Skill injections ─────────────────────────────────────────────
	injections, err := src.ListProjectSkillInjections(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project skill injections: %w", err)
	}
	sort.Slice(injections, func(i, j int) bool {
		if injections[i].SortOrder != injections[j].SortOrder {
			return injections[i].SortOrder < injections[j].SortOrder
		}
		return injections[i].SkillURI < injections[j].SkillURI
	})
	excludedInjSeq := 0
	for _, si := range injections {
		rewritten, external, warn := rewriteSkillInjectionForExport(si.SkillURI, project)
		if warn != "" {
			excludedInjSeq++
			safeSlug := sanitizeExcludedInjectionSlug(si.SkillURI, excludedInjSeq)
			id := "skill-injection/" + safeSlug
			excludedReasons[id] = warn
			inv.Items = append(inv.Items, InventoryItem{
				ID:     id,
				Kind:   "skill-injection",
				Slug:   safeSlug,
				Name:   safeSlug,
				Mode:   ItemModeExcluded,
				Reason: warn,
			})
			continue
		}
		id := "skill-injection/" + rewritten
		item := InventoryItem{
			ID:              id,
			Kind:            "skill-injection",
			Slug:            rewritten,
			Name:            rewritten,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        matcher.isSelected(id, true),
		}
		if !external {
			if u, parseErr := api.ParseSkillURI(rewritten); parseErr == nil && u.Scope == "project" {
				if depID, ok := projectSkillRef[u.Name]; ok {
					item.DependsOn = []string{depID}
					if item.Selected && !selectedSkills[u.Name] {
						item.Selected = false
						w := fmt.Sprintf("deselecting %s drops skill injection %q", depID, rewritten)
						item.Warnings = append(item.Warnings, w)
						warnings = append(warnings, w)
					}
				}
			}
		} else if item.Selected {
			reqSkills[rewritten] = true
		}
		inv.Items = append(inv.Items, item)
	}

	// ── 6. Env vars ─────────────────────────────────────────────────────
	envVars, err := src.ListProjectEnvVars(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project env vars: %w", err)
	}
	sort.Slice(envVars, func(i, j int) bool {
		return envVars[i].Key < envVars[j].Key
	})
	for _, ev := range envVars {
		id := "env/" + ev.Key
		if isReservedEnvKey(ev.Key) {
			reason := "reserved scion control-plane variable"
			excludedReasons[id] = reason
			inv.Items = append(inv.Items, InventoryItem{
				ID:          id,
				Kind:        "env",
				Slug:        ev.Key,
				Name:        ev.Key,
				Description: ev.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			continue
		}
		if ev.Secret {
			mergeSecret(api.RequiredSecret{
				Key:         ev.Key,
				Type:        store.SecretTypeEnvironment,
				Description: ev.Description,
			})
			continue
		}
		if !projectbundle.IsValidEnvKey(ev.Key) {
			reason := "key is incompatible with portable bundles"
			excludedReasons[id] = reason
			inv.Items = append(inv.Items, InventoryItem{
				ID:          id,
				Kind:        "env",
				Slug:        ev.Key,
				Name:        ev.Key,
				Description: ev.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			continue
		}
		mode := ItemModeFull
		reason := ""
		if ev.Sensitive {
			mode = ItemModeDeclaration
			reason = "value not exported (sensitive)"
		}
		inv.Items = append(inv.Items, InventoryItem{
			ID:              id,
			Kind:            "env",
			Slug:            ev.Key,
			Name:            ev.Key,
			Description:     ev.Description,
			Mode:            mode,
			DefaultSelected: true,
			Selected:        matcher.isSelected(id, true),
			Reason:          reason,
		})
	}

	// ── 7. Secrets (metadata declarations only; internal excluded) ──────
	secrets, err := src.ListProjectSecrets(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project secrets: %w", err)
	}
	sort.Slice(secrets, func(i, j int) bool {
		return secrets[i].Key < secrets[j].Key
	})
	for _, sec := range secrets {
		if sec.SecretType == store.SecretTypeInternal {
			id := "secret/" + sec.Key
			reason := "internal Hub secret is never exported"
			excludedReasons[id] = reason
			inv.Items = append(inv.Items, InventoryItem{
				ID:     id,
				Kind:   "secret",
				Slug:   sec.Key,
				Name:   sec.Key,
				Mode:   ItemModeExcluded,
				Reason: reason,
			})
			continue
		}
		secType := sec.SecretType
		if secType == "" {
			secType = store.SecretTypeEnvironment
		}
		mergeSecret(api.RequiredSecret{
			Key:         sec.Key,
			Type:        secType,
			Target:      sec.Target,
			Description: sec.Description,
		})
	}
	if len(secretMap) > 0 {
		keys := make([]string, 0, len(secretMap))
		for k := range secretMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			rs := secretMap[k]
			id := "secret/" + rs.Key
			if reason := invalidRequiredSecretReason(rs); reason != "" {
				excludedReasons[id] = reason
				inv.Items = append(inv.Items, InventoryItem{
					ID:          id,
					Kind:        "secret",
					Slug:        rs.Key,
					Name:        rs.Key,
					Description: rs.Description,
					Mode:        ItemModeExcluded,
					Reason:      reason,
				})
				continue
			}
			inv.Items = append(inv.Items, InventoryItem{
				ID:              id,
				Kind:            "secret",
				Slug:            rs.Key,
				Name:            rs.Key,
				Description:     rs.Description,
				Mode:            ItemModeDeclaration,
				DefaultSelected: true,
				Selected:        matcher.isSelected(id, true),
				Reason:          "value not exported (declaration only)",
			})
		}
	}

	// ── 8. Pre-start hook (active only) ─────────────────────────────────
	hook, err := src.GetActiveProjectPreStartHook(ctx, project.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("get active pre-start hook: %w", err)
	}
	if hook != nil && hook.Status == store.ProjectPreStartHookStatusActive {
		hookSlug := resolveHookSlug(hook)
		id := "hook/" + hookSlug
		displayName := hook.Name
		if displayName == "" {
			displayName = hookSlug
		}
		inv.Items = append(inv.Items, InventoryItem{
			ID:              id,
			Kind:            "hook",
			Slug:            hookSlug,
			Name:            displayName,
			Description:     hook.Description,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        matcher.isSelected(id, true),
			FileCount:       1,
		})
	}

	// ── 9. Settings (portable + excluded non-portable) ──────────────────
	if len(project.Annotations) > 0 {
		annKeys := make([]string, 0, len(ProjectSettingPortability))
		for k := range ProjectSettingPortability {
			annKeys = append(annKeys, k)
		}
		sort.Strings(annKeys)
		for _, annKey := range annKeys {
			raw, ok := project.Annotations[annKey]
			if !ok || raw == "" {
				continue
			}
			sp := ProjectSettingPortability[annKey]
			if !sp.Portable {
				slug := annKey
				if _, after, ok := strings.Cut(annKey, "/"); ok {
					slug = after
				}
				id := "setting/" + slug
				excludedReasons[id] = sp.Reason
				inv.Items = append(inv.Items, InventoryItem{
					ID:     id,
					Kind:   "setting",
					Slug:   slug,
					Name:   slug,
					Mode:   ItemModeExcluded,
					Reason: sp.Reason,
				})
				continue
			}
			typedVal, ok := parsePortableSettingAnnotation(sp, raw)
			if !ok {
				continue
			}
			id := "setting/" + sp.APIKey
			item := InventoryItem{
				ID:              id,
				Kind:            "setting",
				Slug:            sp.APIKey,
				Name:            sp.APIKey,
				Mode:            ItemModeFull,
				DefaultSelected: true,
				Selected:        matcher.isSelected(id, true),
			}
			if sp.APIKey == "defaultTemplate" {
				if s, ok := typedVal.(string); ok && s != "" {
					if depID, isProjectTmpl := projectTemplateRef[s]; isProjectTmpl {
						item.DependsOn = []string{depID}
						if item.Selected && !selectedTemplates[s] {
							item.Selected = false
							w := fmt.Sprintf("deselecting %s clears setting/defaultTemplate", depID)
							item.Warnings = append(item.Warnings, w)
							warnings = append(warnings, w)
						}
					} else if item.Selected {
						reqTemplates[s] = true
					}
				}
			}
			if sp.APIKey == "defaultHarnessConfig" {
				if s, ok := typedVal.(string); ok && s != "" {
					if depID, isProjectHC := projectHCRef[s]; isProjectHC {
						item.DependsOn = []string{depID}
						if item.Selected && !selectedHCs[s] {
							item.Selected = false
							w := fmt.Sprintf("deselecting %s clears setting/defaultHarnessConfig", depID)
							item.Warnings = append(item.Warnings, w)
							warnings = append(warnings, w)
						}
					} else if item.Selected {
						reqHCs[s] = true
					}
				}
			}
			if sp.AddsProfileRequirement && item.Selected {
				if s, ok := typedVal.(string); ok && s != "" {
					reqProfiles[s] = true
				}
			}
			inv.Items = append(inv.Items, item)
		}
	}

	if err := matcher.validateNotExcluded(excludedReasons); err != nil {
		return nil, err
	}

	reqs := &projectbundle.Requirements{
		GlobalTemplates:      sortedKeys(reqTemplates),
		GlobalHarnessConfigs: sortedKeys(reqHCs),
		Skills:               sortedKeys(reqSkills),
		Profiles:             sortedKeys(reqProfiles),
	}
	if len(reqs.GlobalTemplates) > 0 || len(reqs.GlobalHarnessConfigs) > 0 ||
		len(reqs.Skills) > 0 || len(reqs.Profiles) > 0 {
		inv.Requirements = reqs
	}
	inv.Warnings = warnings

	return inv, nil
}

func mergeRequiredSecret(secretMap map[string]api.RequiredSecret, rs api.RequiredSecret) {
	key := strings.TrimSpace(rs.Key)
	if key == "" {
		return
	}
	rs.Key = key
	if rs.Type == "" {
		rs.Type = store.SecretTypeEnvironment
	}
	if existing, ok := secretMap[key]; ok {
		if existing.Description == "" && rs.Description != "" {
			existing.Description = rs.Description
		}
		if existing.Target == "" && rs.Target != "" {
			existing.Target = rs.Target
		}
		if len(existing.AlternativeEnvKeys) == 0 && len(rs.AlternativeEnvKeys) > 0 {
			existing.AlternativeEnvKeys = append([]string(nil), rs.AlternativeEnvKeys...)
		}
		secretMap[key] = existing
		return
	}
	if len(rs.AlternativeEnvKeys) > 0 {
		rs.AlternativeEnvKeys = append([]string(nil), rs.AlternativeEnvKeys...)
	}
	secretMap[key] = rs
}

func invalidRequiredSecretReason(rs api.RequiredSecret) string {
	switch rs.Type {
	case "", store.SecretTypeEnvironment:
		eff := rs.Target
		if eff == "" {
			eff = rs.Key
		}
		if isReservedEnvKey(eff) {
			return fmt.Sprintf("reserved required secret %q is omitted", rs.Key)
		}
	case store.SecretTypeFile:
		if err := projectbundle.ValidateFileSecretTarget(rs.Target); err != nil {
			return fmt.Sprintf("invalid file target: %v", err)
		}
	case store.SecretTypeOnDemand:
		if rs.Target != "" && rs.Target != rs.Key {
			return "on_demand required secret has mismatched target"
		}
	default:
		return fmt.Sprintf("unsupported secret type %q", rs.Type)
	}
	return ""
}

func resolveHookSlug(hook *store.ProjectPreStartHook) string {
	hookSlug := api.Slugify(hook.Slug)
	if hookSlug == "" {
		hookSlug = api.Slugify(hook.Name)
	}
	if hookSlug == "" {
		hookSlug = "pre-start"
	}
	return hookSlug
}

// sanitizeExcludedInjectionSlug produces a safe, token-free slug for an
// excluded skill injection in ExportInventory.
func sanitizeExcludedInjectionSlug(rawURI string, seq int) string {
	trimmed := strings.TrimSpace(rawURI)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "gh://") ||
		strings.HasPrefix(lower, "https://github.com/") ||
		strings.HasPrefix(lower, "http://github.com/") {
		// Never echo query parameters (e.g. ?token=...).
		clean := api.SkillURIWithoutQuery(trimmed)
		if clean != "" {
			return clean
		}
		return fmt.Sprintf("github-source-%d", seq)
	}
	sanitized := stripSkillURIUserinfo(trimmed)
	if normalized, err := api.NormalizeSkillURI(sanitized); err == nil && normalized != "" {
		return normalized
	}
	return fmt.Sprintf("excluded-%d", seq)
}
