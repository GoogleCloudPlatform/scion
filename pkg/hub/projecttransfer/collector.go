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
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	mmsemver "github.com/Masterminds/semver/v3"
	"golang.org/x/mod/semver"
)

// ExportSource is the read-only port through which Collector reads a project's
// exportable resources.
type ExportSource interface {
	GetProject(ctx context.Context, projectID string) (*store.Project, error)
	ListProjectTemplates(ctx context.Context, projectID string) ([]store.Template, error)
	ReadTemplateFiles(ctx context.Context, tmpl *store.Template) ([]projectbundle.FileContent, error)
	ListProjectHarnessConfigs(ctx context.Context, projectID string) ([]store.HarnessConfig, error)
	ReadHarnessConfigFiles(ctx context.Context, hc *store.HarnessConfig) ([]projectbundle.FileContent, error)
	ListProjectSkills(ctx context.Context, projectID string) ([]store.Skill, error)
	ListSkillVersions(ctx context.Context, skillID string) ([]store.SkillVersion, error)
	ReadSkillVersionFiles(ctx context.Context, skill *store.Skill, ver *store.SkillVersion) ([]projectbundle.FileContent, error)
	ListProjectSkillInjections(ctx context.Context, projectID string) ([]store.SkillInjection, error)
	ListProjectEnvVars(ctx context.Context, projectID string) ([]store.EnvVar, error)
	ListProjectSecrets(ctx context.Context, projectID string) ([]store.Secret, error)
	GetActiveProjectPreStartHook(ctx context.Context, projectID string) (*store.ProjectPreStartHook, error)
}

// ExportMetadataOverride holds optional caller-supplied manifest metadata.
type ExportMetadataOverride struct {
	Name         string                 `json:"name,omitempty"`
	DisplayName  string                 `json:"displayName,omitempty"`
	Version      string                 `json:"version,omitempty"`
	Description  string                 `json:"description,omitempty"`
	Authors      []projectbundle.Author `json:"authors,omitempty"`
	License      string                 `json:"license,omitempty"`
	Homepage     string                 `json:"homepage,omitempty"`
	Tags         []string               `json:"tags,omitempty"`
	Integrations []string               `json:"integrations,omitempty"`
}

// CollectResult holds the assembled manifest and files ready for
// projectbundle.Write.
type CollectResult struct {
	Manifest *projectbundle.Manifest
	Files    []projectbundle.FileContent
	Warnings []string
}

// Collector gathers a project's portable resources into a bundle manifest and
// file list across all v1 resource kinds (§5.1).
type Collector struct {
	ScionVersion string
	Now          func() time.Time
	// FilterLabels, when set, filters project labels to the portable custom
	// subset (shared with project_clone.go's filterPortableProjectLabels).
	// When nil, defaultFilterPortableLabels is used.
	FilterLabels func(map[string]string) map[string]string
}

// Collect reads the source project and all portable v1 resources via src.
func (c *Collector) Collect(ctx context.Context, src ExportSource, projectID string, meta *ExportMetadataOverride) (*CollectResult, error) {
	return c.CollectWithSelection(ctx, src, projectID, meta, nil)
}

// CollectWithSelection reads the source project and collects the selected
// portable v1 resources via src. If sel explicitly includes an excluded-mode
// item, CollectWithSelection returns a *SelectionError.
func (c *Collector) CollectWithSelection(ctx context.Context, src ExportSource, projectID string, meta *ExportMetadataOverride, sel *Selection) (*CollectResult, error) {
	project, err := src.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	matcher := newSelectionMatcher(sel)
	excludedReasons := make(map[string]string)

	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC().Truncate(time.Second)

	name := api.Slugify(project.Slug)
	if name == "" {
		name = api.Slugify(project.Name)
	}
	if name == "" {
		name = "project"
	}
	displayName := project.Name

	m := &projectbundle.Manifest{
		APIVersion: projectbundle.APIVersionV1Alpha1,
		Kind:       projectbundle.KindProjectTemplateBundle,
		Metadata: projectbundle.Metadata{
			Name:        name,
			DisplayName: displayName,
			ExportedAt:  &now,
		},
		Generator: &projectbundle.Generator{
			ScionVersion: c.ScionVersion,
		},
	}

	var (
		files        []projectbundle.FileContent
		warnings     []string
		reqTemplates = make(map[string]bool)
		reqHCs       = make(map[string]bool)
		reqSkills    = make(map[string]bool)
		reqProfiles  = make(map[string]bool)
		reqIntegs    = make(map[string]bool)
		secretMap    = make(map[string]api.RequiredSecret)
	)

	mergeSecret := func(rs api.RequiredSecret) {
		mergeRequiredSecret(secretMap, rs)
	}

	if meta != nil {
		if strings.TrimSpace(meta.Name) != "" {
			m.Metadata.Name = strings.TrimSpace(meta.Name)
		}
		if strings.TrimSpace(meta.DisplayName) != "" {
			m.Metadata.DisplayName = strings.TrimSpace(meta.DisplayName)
		}
		if strings.TrimSpace(meta.Version) != "" {
			m.Metadata.Version = strings.TrimSpace(meta.Version)
		}
		if strings.TrimSpace(meta.Description) != "" {
			m.Metadata.Description = strings.TrimSpace(meta.Description)
		}
		if len(meta.Authors) > 0 {
			m.Metadata.Authors = append([]projectbundle.Author(nil), meta.Authors...)
		}
		if strings.TrimSpace(meta.License) != "" {
			m.Metadata.License = strings.TrimSpace(meta.License)
		}
		if strings.TrimSpace(meta.Homepage) != "" {
			m.Metadata.Homepage = strings.TrimSpace(meta.Homepage)
		}
		if len(meta.Tags) > 0 {
			m.Metadata.Tags = append([]string(nil), meta.Tags...)
		}
		for _, integ := range meta.Integrations {
			if s := strings.TrimSpace(integ); s != "" {
				reqIntegs[s] = true
			}
		}
	}

	// ── 1. Project spec: workspace, shared dirs, custom labels ───────────
	if projSpec := collectProjectSpec(project, c.FilterLabels); projSpec != nil {
		var filtered projectbundle.ProjectSpec
		hasAny := false
		if projSpec.Workspace != nil && matcher.isSelected("project/workspace", true) {
			filtered.Workspace = projSpec.Workspace
			hasAny = true
		}
		if len(projSpec.SharedDirs) > 0 && matcher.isSelected("project/shared-dirs", true) {
			filtered.SharedDirs = projSpec.SharedDirs
			hasAny = true
		}
		if len(projSpec.Labels) > 0 && matcher.isSelected("project/labels", true) {
			filtered.Labels = projSpec.Labels
			hasAny = true
		}
		if hasAny {
			m.Project = &filtered
		}
	}
	if project.DefaultRuntimeBrokerID != "" {
		excludedReasons["project/default-runtime-broker"] = "Runtime Broker bindings are specific to this Hub"
	}
	if project.GitHubInstallationID != nil {
		excludedReasons["project/github-installation"] = "GitHub App installation bindings are specific to this Hub"
	}
	if project.GitIdentity != nil {
		excludedReasons["project/git-identity"] = "Personal Git identity is not exported"
	}

	// ── 2. Templates (project scope) ─────────────────────────────────────
	projectTemplateRef := make(map[string]string)
	bundledTemplates := make(map[string]bool)
	templates, err := src.ListProjectTemplates(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project templates: %w", err)
	}
	sort.Slice(templates, func(i, j int) bool {
		return templates[i].Slug < templates[j].Slug
	})
	for i := range templates {
		tmpl := &templates[i]
		itemID := "template/" + tmpl.Slug
		if tmpl.Status != store.TemplateStatusActive {
			excludedReasons[itemID] = fmt.Sprintf("template status is %q", tmpl.Status)
			warnings = append(warnings, fmt.Sprintf("template %q has status %q and was omitted from the bundle", tmpl.Slug, tmpl.Status))
			continue
		}
		projectTemplateRef[tmpl.Slug] = itemID
		if tmpl.Name != "" {
			projectTemplateRef[tmpl.Name] = itemID
		}
		if !matcher.isSelected(itemID, true) {
			continue
		}
		tmplFiles, err := src.ReadTemplateFiles(ctx, tmpl)
		if err != nil {
			return nil, fmt.Errorf("read template %q files: %w", tmpl.Slug, err)
		}
		if len(tmplFiles) == 0 {
			excludedReasons[itemID] = "template has no files"
			warnings = append(warnings, fmt.Sprintf("template %q has no files and was omitted from the bundle", tmpl.Slug))
			continue
		}
		basePath := "templates/" + tmpl.Slug
		m.Templates = append(m.Templates, projectbundle.TemplateEntry{
			Slug:        tmpl.Slug,
			Name:        tmpl.Name,
			DisplayName: tmpl.DisplayName,
			Description: tmpl.Description,
			Path:        basePath,
		})
		bundledTemplates[tmpl.Slug] = true
		if tmpl.Name != "" {
			bundledTemplates[tmpl.Name] = true
		}
		if tmpl.AgentConfig != nil {
			for _, rs := range tmpl.AgentConfig.Secrets {
				mergeSecret(rs)
			}
		}
		for _, f := range tmplFiles {
			rel := strings.TrimPrefix(f.Path, "/")
			files = append(files, projectbundle.FileContent{
				Path: basePath + "/" + rel,
				Data: f.Data,
				Mode: f.Mode,
			})
			if rel == "scion-agent.yaml" || rel == "scion-agent.yml" || rel == "scion-agent.json" {
				if cfg, parseErr := config.ParseScionAgentConfig(rel, f.Data); parseErr == nil && cfg != nil {
					for _, rs := range cfg.Secrets {
						mergeSecret(rs)
					}
				}
			}
		}
	}

	// ── 3. Harness configs (project scope) ───────────────────────────────
	projectHCRef := make(map[string]string)
	bundledHCs := make(map[string]bool)
	hcs, err := src.ListProjectHarnessConfigs(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project harness configs: %w", err)
	}
	sort.Slice(hcs, func(i, j int) bool {
		return hcs[i].Slug < hcs[j].Slug
	})
	for i := range hcs {
		hc := &hcs[i]
		itemID := "harness-config/" + hc.Slug
		if hc.Status != store.HarnessConfigStatusActive {
			excludedReasons[itemID] = fmt.Sprintf("harness config status is %q", hc.Status)
			warnings = append(warnings, fmt.Sprintf("harness config %q has status %q and was omitted from the bundle", hc.Slug, hc.Status))
			continue
		}
		projectHCRef[hc.Slug] = itemID
		if hc.Name != "" {
			projectHCRef[hc.Name] = itemID
		}
		if !matcher.isSelected(itemID, true) {
			continue
		}
		hcFiles, err := src.ReadHarnessConfigFiles(ctx, hc)
		if err != nil {
			return nil, fmt.Errorf("read harness config %q files: %w", hc.Slug, err)
		}
		if len(hcFiles) == 0 {
			excludedReasons[itemID] = "harness config has no files"
			warnings = append(warnings, fmt.Sprintf("harness config %q has no files and was omitted from the bundle", hc.Slug))
			continue
		}
		basePath := "harness-configs/" + hc.Slug
		m.HarnessConfigs = append(m.HarnessConfigs, projectbundle.HarnessConfigEntry{
			Slug:        hc.Slug,
			Name:        hc.Name,
			DisplayName: hc.DisplayName,
			Description: hc.Description,
			Path:        basePath,
		})
		bundledHCs[hc.Slug] = true
		if hc.Name != "" {
			bundledHCs[hc.Name] = true
		}
		if hc.Config != nil {
			for _, rs := range hc.Config.Secrets {
				mergeSecret(rs)
			}
		}
		for _, f := range hcFiles {
			rel := strings.TrimPrefix(f.Path, "/")
			files = append(files, projectbundle.FileContent{
				Path: basePath + "/" + rel,
				Data: f.Data,
				Mode: f.Mode,
			})
		}
	}

	// ── 4. List skill injections early so pinned own-project versions are ─
	//       included alongside the latest published version.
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

	type pinnedInjection struct {
		uri     string
		version string
	}
	pinnedBySkill := make(map[string][]pinnedInjection)
	var rewrittenInjections []struct {
		entry    projectbundle.SkillInjectionEntry
		ownSkill string
		ownVer   string
		external bool
	}
	excludedInjSeq := 0
	for _, si := range injections {
		rewritten, external, warn := rewriteSkillInjectionForExport(si.SkillURI, project)
		if warn != "" {
			excludedInjSeq++
			excludedReasons["skill-injection/"+sanitizeExcludedInjectionSlug(si.SkillURI, excludedInjSeq)] = warn
			warnings = append(warnings, warn)
			continue
		}
		itemID := "skill-injection/" + rewritten
		if !matcher.isSelected(itemID, true) {
			continue
		}
		var ownSkill, ownVer string
		if !external {
			if u, parseErr := api.ParseSkillURI(rewritten); parseErr == nil && u.Scope == "project" {
				ownSkill = u.Name
				ownVer = u.Version
				pinnedBySkill[u.Name] = append(pinnedBySkill[u.Name], pinnedInjection{
					uri:     rewritten,
					version: u.Version,
				})
			}
		}
		rewrittenInjections = append(rewrittenInjections, struct {
			entry    projectbundle.SkillInjectionEntry
			ownSkill string
			ownVer   string
			external bool
		}{
			entry: projectbundle.SkillInjectionEntry{
				URI:       rewritten,
				As:        si.SkillAs,
				Optional:  si.Optional,
				SortOrder: si.SortOrder,
			},
			ownSkill: ownSkill,
			ownVer:   ownVer,
			external: external,
		})
	}

	// ── 5. Project skills + latest published non-deprecated version + pins ─
	skills, err := src.ListProjectSkills(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project skills: %w", err)
	}
	sort.Slice(skills, func(i, j int) bool {
		return skills[i].Slug < skills[j].Slug
	})
	projectSkillRef := make(map[string]string)
	exportedSkillVersions := make(map[string]map[string]bool)
	for i := range skills {
		sk := &skills[i]
		itemID := "skill/" + sk.Slug
		versions, err := src.ListSkillVersions(ctx, sk.ID)
		if err != nil {
			return nil, fmt.Errorf("list versions for skill %q: %w", sk.Slug, err)
		}
		latest := selectLatestPublishedSkillVersion(versions)
		if latest == nil {
			excludedReasons[itemID] = "skill has no published non-deprecated version"
			warnings = append(warnings, fmt.Sprintf("skill %q has no published non-deprecated version and was omitted from the bundle", sk.Slug))
			continue
		}
		projectSkillRef[sk.Slug] = itemID
		if sk.Name != "" {
			projectSkillRef[sk.Name] = itemID
		}
		if !matcher.isSelected(itemID, true) {
			continue
		}

		// Collect the default latest version plus any published non-deprecated
		// versions pinned by own-project skill injections.
		selectedByVer := map[string]*store.SkillVersion{
			latest.Version: latest,
		}
		pins := pinnedBySkill[sk.Slug]
		if sk.Name != "" && sk.Name != sk.Slug {
			pins = append(pins, pinnedBySkill[sk.Name]...)
		}
		for _, pin := range pins {
			if pin.version == "" || pin.version == "latest" {
				continue
			}
			matched := selectMatchingPublishedSkillVersion(versions, pin.version)
			if matched == nil {
				warnings = append(warnings, fmt.Sprintf("skill injection %q pins version %q of skill %q, which has no matching published non-deprecated version", pin.uri, pin.version, sk.Slug))
				continue
			}
			selectedByVer[matched.Version] = matched
		}

		verKeys := make([]string, 0, len(selectedByVer))
		for v := range selectedByVer {
			verKeys = append(verKeys, v)
		}
		sort.Strings(verKeys)

		var versionEntries []projectbundle.SkillVersionEntry
		for _, vk := range verKeys {
			sv := selectedByVer[vk]
			svFiles, err := src.ReadSkillVersionFiles(ctx, sk, sv)
			if err != nil {
				return nil, fmt.Errorf("read skill %q version %q files: %w", sk.Slug, sv.Version, err)
			}
			if len(svFiles) == 0 {
				warnings = append(warnings, fmt.Sprintf("skill %q version %q has no files and was omitted from the bundle", sk.Slug, sv.Version))
				continue
			}
			verPath := "skills/" + sk.Slug + "/" + sv.Version
			versionEntries = append(versionEntries, projectbundle.SkillVersionEntry{
				Version: sv.Version,
				Path:    verPath,
			})
			if exportedSkillVersions[sk.Slug] == nil {
				exportedSkillVersions[sk.Slug] = make(map[string]bool)
			}
			exportedSkillVersions[sk.Slug][sv.Version] = true
			if sk.Name != "" && sk.Name != sk.Slug {
				if exportedSkillVersions[sk.Name] == nil {
					exportedSkillVersions[sk.Name] = make(map[string]bool)
				}
				exportedSkillVersions[sk.Name][sv.Version] = true
			}
			for _, f := range svFiles {
				rel := strings.TrimPrefix(f.Path, "/")
				files = append(files, projectbundle.FileContent{
					Path: verPath + "/" + rel,
					Data: f.Data,
					Mode: f.Mode,
				})
			}
		}
		if len(versionEntries) == 0 {
			continue
		}
		m.Skills = append(m.Skills, projectbundle.SkillEntry{
			Slug:        sk.Slug,
			Name:        sk.Name,
			Description: sk.Description,
			Tags:        append([]string(nil), sk.Tags...),
			Versions:    versionEntries,
		})
	}

	// Emit rewritten skill injections; drop own-project injections whose
	// bundled skill was deselected (dependency closure, §4.4).
	for _, ri := range rewrittenInjections {
		if !ri.external && ri.ownSkill != "" {
			if len(exportedSkillVersions[ri.ownSkill]) == 0 {
				if depID, wasSelectable := projectSkillRef[ri.ownSkill]; wasSelectable {
					warnings = append(warnings, fmt.Sprintf("deselecting %s drops skill injection %q", depID, ri.entry.URI))
					continue
				}
				warnings = append(warnings, fmt.Sprintf("skill injection %q references project skill %q which has no exported published version", ri.entry.URI, ri.ownSkill))
			}
		}
		m.SkillInjections = append(m.SkillInjections, ri.entry)
		if ri.external {
			reqSkills[ri.entry.URI] = true
		}
	}

	// ── 6. Env vars (plain, sensitive decl-only, secret -> requiredSecrets)
	envVars, err := src.ListProjectEnvVars(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project env vars: %w", err)
	}
	sort.Slice(envVars, func(i, j int) bool {
		return envVars[i].Key < envVars[j].Key
	})
	for _, ev := range envVars {
		itemID := "env/" + ev.Key
		if isReservedEnvKey(ev.Key) {
			excludedReasons[itemID] = "reserved scion control-plane variable"
			warnings = append(warnings, fmt.Sprintf("reserved env var %q was omitted from the bundle", ev.Key))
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
			excludedReasons[itemID] = "key is incompatible with portable bundles"
			warnings = append(warnings, fmt.Sprintf("env var %q has a key incompatible with portable bundles and was omitted", ev.Key))
			continue
		}
		if !matcher.isSelected(itemID, true) {
			continue
		}
		entry := projectbundle.EnvVarEntry{
			Key:           ev.Key,
			Description:   ev.Description,
			InjectionMode: ev.InjectionMode,
		}
		if ev.Sensitive {
			entry.Sensitive = true
			// Value intentionally dropped (declaration-only, OQ-2).
		} else {
			entry.Value = ev.Value
		}
		m.EnvVars = append(m.EnvVars, entry)
	}

	// ── 7. Project secrets (metadata only, omit internal) ────────────────
	secrets, err := src.ListProjectSecrets(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project secrets: %w", err)
	}
	for _, sec := range secrets {
		if sec.SecretType == store.SecretTypeInternal {
			excludedReasons["secret/"+sec.Key] = "internal Hub secret is never exported"
			continue
		}
		secType := sec.SecretType
		if secType == "" {
			secType = store.SecretTypeEnvironment
		}
		// Never copy EncryptedValue, SecretRef, Version, or InjectionMode.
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
		m.RequiredSecrets = make([]api.RequiredSecret, 0, len(keys))
		for _, k := range keys {
			rs := secretMap[k]
			itemID := "secret/" + rs.Key
			if reason := invalidRequiredSecretReason(rs); reason != "" {
				excludedReasons[itemID] = reason
				warnings = append(warnings, fmt.Sprintf("required secret %q was omitted: %s", rs.Key, reason))
				continue
			}
			if !matcher.isSelected(itemID, true) {
				continue
			}
			m.RequiredSecrets = append(m.RequiredSecrets, rs)
		}
		if len(m.RequiredSecrets) == 0 {
			m.RequiredSecrets = nil
		}
	}

	// ── 8. Pre-start hook (active only) ──────────────────────────────────
	hook, err := src.GetActiveProjectPreStartHook(ctx, project.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("get active pre-start hook: %w", err)
	}
	if hook != nil && hook.Status == store.ProjectPreStartHookStatusActive {
		hookSlug := resolveHookSlug(hook)
		if matcher.isSelected("hook/"+hookSlug, true) {
			hookPath := "hooks/pre-start/" + hookSlug + ".sh"
			m.PreStartHook = &projectbundle.PreStartHookEntry{
				Slug:        hookSlug,
				Name:        hook.Name,
				Description: hook.Description,
				Path:        hookPath,
			}
			files = append(files, projectbundle.FileContent{
				Path: hookPath,
				Data: []byte(hook.Script),
				Mode: 0o755,
			})
		}
	}

	// ── 9. Portable project settings (§5.2 allowlist) ────────────────────
	if len(project.Annotations) > 0 {
		annKeys := make([]string, 0, len(ProjectSettingPortability))
		for k := range ProjectSettingPortability {
			annKeys = append(annKeys, k)
		}
		sort.Strings(annKeys)

		settings := make(map[string]any)
		for _, annKey := range annKeys {
			sp := ProjectSettingPortability[annKey]
			raw, ok := project.Annotations[annKey]
			if !ok || raw == "" {
				continue
			}
			if !sp.Portable {
				slug := annKey
				if _, after, ok := strings.Cut(annKey, "/"); ok {
					slug = after
				}
				excludedReasons["setting/"+slug] = sp.Reason
				continue
			}
			typedVal, ok := parsePortableSettingAnnotation(sp, raw)
			if !ok {
				continue
			}
			if !matcher.isSelected("setting/"+sp.APIKey, true) {
				continue
			}
			// Dependency closure: deselecting a referenced project template or
			// harness config clears the default setting with a warning (§4.4).
			if sp.APIKey == "defaultTemplate" {
				if s, ok := typedVal.(string); ok && s != "" {
					if depID, isProjectTmpl := projectTemplateRef[s]; isProjectTmpl && !bundledTemplates[s] {
						warnings = append(warnings, fmt.Sprintf("deselecting %s clears setting/defaultTemplate", depID))
						continue
					}
					if !bundledTemplates[s] {
						reqTemplates[s] = true
					}
				}
			}
			if sp.APIKey == "defaultHarnessConfig" {
				if s, ok := typedVal.(string); ok && s != "" {
					if depID, isProjectHC := projectHCRef[s]; isProjectHC && !bundledHCs[s] {
						warnings = append(warnings, fmt.Sprintf("deselecting %s clears setting/defaultHarnessConfig", depID))
						continue
					}
					if !bundledHCs[s] {
						reqHCs[s] = true
					}
				}
			}
			settings[sp.APIKey] = typedVal
			if sp.AddsProfileRequirement {
				if s, ok := typedVal.(string); ok && s != "" {
					reqProfiles[s] = true
				}
			}
		}
		if len(settings) > 0 {
			m.Settings = settings
		}
	}

	// Validate that no excluded-mode item was explicitly requested.
	if err := matcher.validateNotExcluded(excludedReasons); err != nil {
		return nil, err
	}

	// ── 10. Requirements ─────────────────────────────────────────────────
	reqs := &projectbundle.Requirements{
		GlobalTemplates:      sortedKeys(reqTemplates),
		GlobalHarnessConfigs: sortedKeys(reqHCs),
		Skills:               sortedKeys(reqSkills),
		Profiles:             sortedKeys(reqProfiles),
		Integrations:         sortedKeys(reqIntegs),
	}
	if len(reqs.GlobalTemplates) > 0 || len(reqs.GlobalHarnessConfigs) > 0 ||
		len(reqs.Skills) > 0 || len(reqs.Profiles) > 0 || len(reqs.Integrations) > 0 {
		m.Requirements = reqs
	}

	return &CollectResult{
		Manifest: m,
		Files:    files,
		Warnings: warnings,
	}, nil
}

func collectProjectSpec(project *store.Project, filterLabels func(map[string]string) map[string]string) *projectbundle.ProjectSpec {
	var spec projectbundle.ProjectSpec
	hasAny := false

	// Workspace mode, sanitized git remote, and default branch.
	rawLabel := ""
	if project.Labels != nil {
		rawLabel = project.Labels[store.LabelWorkspaceMode]
	}
	gitRemote := sanitizeExportGitRemote(project.GitRemote)
	isGit := gitRemote != ""

	wsMode := ""
	switch {
	case rawLabel == "linked":
		wsMode = "unspecified"
	case rawLabel != "" || isGit:
		switch store.ResolveProjectSharingMode(rawLabel, isGit) {
		case store.SharingModeWorktreePerAgent:
			wsMode = "worktree-per-agent"
		case store.SharingModeClonePerAgent:
			wsMode = "git"
		case store.SharingModeEmptyPerAgent:
			wsMode = "empty-per-agent"
		case store.SharingModeSharedPlain:
			wsMode = "shared"
		default:
			wsMode = "unspecified"
		}
	}

	defaultBranch := ""
	if project.Labels != nil {
		defaultBranch = strings.TrimSpace(project.Labels[store.LabelDefaultBranch])
	}
	if wsMode != "" || gitRemote != "" || defaultBranch != "" {
		spec.Workspace = &projectbundle.WorkspaceSpec{
			Mode:          wsMode,
			GitRemote:     gitRemote,
			DefaultBranch: defaultBranch,
		}
		hasAny = true
	}

	// Shared-dir declarations (metadata only, OQ-4).
	if len(project.SharedDirs) > 0 {
		spec.SharedDirs = append([]api.SharedDir(nil), project.SharedDirs...)
		hasAny = true
	}

	// Custom labels (scion.io/* and derived scion.dev/* stripped).
	if filterLabels == nil {
		filterLabels = defaultFilterPortableLabels
	}
	if labels := filterLabels(project.Labels); len(labels) > 0 {
		spec.Labels = labels
		hasAny = true
	}

	if !hasAny {
		return nil
	}
	return &spec
}

func sanitizeExportGitRemote(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	stripped := util.StripGitURLCredentials(trimmed)
	if strings.Contains(stripped, "://") {
		if clean := util.SanitizeGitSourceURL(stripped); clean != "" {
			return clean
		}
	}
	return util.NormalizeGitRemote(stripped)
}

func defaultFilterPortableLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		if strings.HasPrefix(k, "scion.io/") {
			continue
		}
		switch k {
		case store.LabelWorkspaceMode, store.LabelProjectOrigin,
			store.LabelCloneURL, store.LabelSourceURL, store.LabelDefaultBranch:
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func selectLatestPublishedSkillVersion(versions []store.SkillVersion) *store.SkillVersion {
	var published []store.SkillVersion
	for _, v := range versions {
		if v.Status == store.SkillVersionStatusPublished {
			published = append(published, v)
		}
	}
	if len(published) == 0 {
		return nil
	}
	sort.Slice(published, func(i, j int) bool {
		vi := "v" + strings.TrimPrefix(published[i].Version, "v")
		vj := "v" + strings.TrimPrefix(published[j].Version, "v")
		iValid := semver.IsValid(vi)
		jValid := semver.IsValid(vj)
		if iValid && jValid {
			if cmp := semver.Compare(vi, vj); cmp != 0 {
				return cmp > 0
			}
		} else if iValid != jValid {
			return iValid
		}
		if !published[i].Created.Equal(published[j].Created) {
			return published[i].Created.After(published[j].Created)
		}
		return published[i].Version > published[j].Version
	})
	best := published[0]
	return &best
}

// selectMatchingPublishedSkillVersion returns the highest published,
// non-deprecated version matching verSpec (either an exact version string or a
// semver constraint such as "^1.0"), or nil when none matches.
func selectMatchingPublishedSkillVersion(versions []store.SkillVersion, verSpec string) *store.SkillVersion {
	// 1. Exact version match among published non-deprecated versions.
	for i := range versions {
		v := &versions[i]
		if v.Status == store.SkillVersionStatusPublished && v.Version == verSpec {
			cp := *v
			return &cp
		}
	}
	// 2. Semver constraint match (e.g. "^1.0", "~1.2").
	constraint, err := mmsemver.NewConstraint(verSpec)
	if err != nil {
		return nil
	}
	var matching []store.SkillVersion
	for _, v := range versions {
		if v.Status != store.SkillVersionStatusPublished {
			continue
		}
		parsed, pErr := mmsemver.NewVersion(v.Version)
		if pErr != nil {
			continue
		}
		if constraint.Check(parsed) {
			matching = append(matching, v)
		}
	}
	return selectLatestPublishedSkillVersion(matching)
}

func rewriteSkillInjectionForExport(rawURI string, project *store.Project) (rewritten string, external bool, warning string) {
	trimmed := strings.TrimSpace(rawURI)
	if trimmed == "" {
		return "", false, "empty skill injection URI was omitted"
	}
	// GitHub skill sources (gh:// and https://github.com/...) are not portable
	// in v1; omit with an accurate warning and never echo query tokens.
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "gh://") ||
		strings.HasPrefix(lower, "https://github.com/") ||
		strings.HasPrefix(lower, "http://github.com/") {
		return "", false, "GitHub skill source injection is not portable in v1 and was omitted"
	}
	// Strip any authority userinfo (skill://user:pass@host/...) before parsing
	// or exporting so embedded credentials can never leak into a bundle (S12).
	sanitized := stripSkillURIUserinfo(trimmed)
	normalized, err := api.NormalizeSkillURI(sanitized)
	if err != nil {
		return "", false, fmt.Sprintf("unsupported or unparseable skill injection URI was omitted: %v", err)
	}
	u, err := api.ParseSkillURI(normalized)
	if err != nil {
		return "", false, fmt.Sprintf("unparseable skill injection URI was omitted: %v", err)
	}
	switch u.Scope {
	case "user":
		return "", false, fmt.Sprintf("user-scoped skill injection %q is not portable and was omitted", normalized)
	case "project":
		ownProject := u.ScopeID == "" || u.ScopeID == project.ID || (project.Slug != "" && u.ScopeID == project.Slug)
		if !ownProject {
			return "", false, fmt.Sprintf("skill injection %q references another project and was omitted", normalized)
		}
		out := "skill://project/" + u.Name
		if u.Version != "" && u.Version != "latest" {
			out += "@" + u.Version
		}
		return out, false, ""
	default:
		// Global, registry, or search-order URIs are external and kept verbatim
		// (normalized, with any authority userinfo already stripped).
		return normalized, true, ""
	}
}

// stripSkillURIUserinfo removes userinfo (user:pass@) from the authority
// segment of a skill:// URI so credentials are never exported into a bundle.
func stripSkillURIUserinfo(raw string) string {
	const scheme = "skill://"
	if !strings.HasPrefix(raw, scheme) {
		return raw
	}
	rest := raw[len(scheme):]
	slashIdx := strings.IndexByte(rest, '/')
	authority := rest
	suffix := ""
	if slashIdx >= 0 {
		authority = rest[:slashIdx]
		suffix = rest[slashIdx:]
	}
	if atIdx := strings.LastIndexByte(authority, '@'); atIdx >= 0 {
		return scheme + authority[atIdx+1:] + suffix
	}
	return raw
}

func parsePortableSettingAnnotation(sp SettingPortability, raw string) (any, bool) {
	switch sp.EffectiveValueType() {
	case SettingTypeInt:
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return nil, false
		}
		return n, true
	case SettingTypeBool:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return nil, false
		}
		return b, true
	default:
		return raw, true
	}
}

func isReservedEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	for _, prefix := range api.ReservedEnvPrefixes() {
		if strings.HasPrefix(upper, strings.ToUpper(prefix)) {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
