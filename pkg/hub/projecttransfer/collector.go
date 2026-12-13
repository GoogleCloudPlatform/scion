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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/templateoverrides"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/urlredact"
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

const (
	// AppModeReference exports a bound project as a v1alpha2 reference bundle
	// carrying application.source and excluding app-managed rows (design-app.md §4.9).
	AppModeReference = "reference"

	// AppModeInline exports all rows (including app-managed rows) as an ordinary
	// v1alpha1 snapshot bundle with no application binding.
	AppModeInline = "inline"
)

// Collector gathers a project's portable resources into a bundle manifest and
// file list across all v1 resource kinds (§5.1).
type Collector struct {
	ScionVersion string
	Now          func() time.Time
	// FilterLabels, when set, filters project labels to the portable custom
	// subset (shared with project_clone.go's filterPortableProjectLabels).
	// When nil, defaultFilterPortableLabels is used.
	FilterLabels func(map[string]string) map[string]string
	// AppBinding and AppMode configure reference vs inline export for projects
	// bound to a Scion Application (design-app.md §4.9).
	AppBinding *store.ProjectAppBinding
	AppMode    string
}

// Collect reads the source project and all portable v1 resources via src.
func (c *Collector) Collect(ctx context.Context, src ExportSource, projectID string, meta *ExportMetadataOverride) (*CollectResult, error) {
	return c.CollectWithSelection(ctx, src, projectID, meta, nil)
}

// CollectWithSelection reads the source project and collects the selected
// portable v1 resources via src. If sel explicitly includes an excluded-mode
// item or references an unknown item ID, CollectWithSelection returns a
// *SelectionError.
func (c *Collector) CollectWithSelection(ctx context.Context, src ExportSource, projectID string, meta *ExportMetadataOverride, sel *Selection) (*CollectResult, error) {
	eval, err := c.evaluateExport(ctx, src, projectID, meta, sel, true)
	if err != nil {
		return nil, err
	}
	return eval.result, nil
}

type exportEvaluation struct {
	inventory *ExportInventory
	result    *CollectResult
}

// evaluateExport runs the single authoritative export pass shared by Inventory
// (readBlobs=false) and CollectWithSelection (readBlobs=true).
func (c *Collector) evaluateExport(
	ctx context.Context,
	src ExportSource,
	projectID string,
	meta *ExportMetadataOverride,
	sel *Selection,
	readBlobs bool,
) (*exportEvaluation, error) {
	project, err := src.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	matcher := newSelectionMatcher(sel)
	knownIDs := make(map[string]bool)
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

	inv := &ExportInventory{
		Items: make([]InventoryItem, 0),
		MetadataDefaults: ExportMetadataDefaults{
			Name:        name,
			DisplayName: displayName,
		},
	}

	addItem := func(item InventoryItem) {
		knownIDs[item.ID] = true
		if item.Mode == ItemModeExcluded {
			excludedReasons[item.ID] = item.Reason
		}
		inv.Items = append(inv.Items, item)
	}

	isAppReference := c.AppBinding != nil && c.AppMode == AppModeReference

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
	if isAppReference {
		m.APIVersion = projectbundle.APIVersionV1Alpha2
		pathOnPATH := c.AppBinding.PathOnPATH
		m.Application = &projectbundle.Application{
			MountName: c.AppBinding.MountName,
			Path:      &pathOnPATH,
			Source: &projectbundle.ApplicationSource{
				URL:    c.AppBinding.SourceURL,
				Ref:    c.AppBinding.Ref,
				Commit: c.AppBinding.Commit,
				Digest: c.AppBinding.Digest,
			},
		}
	}

	var (
		files                []projectbundle.FileContent
		warnings             []string
		reqTemplates         = make(map[string]bool)
		reqHCs               = make(map[string]bool)
		reqSkills            = make(map[string]bool)
		reqProfiles          = make(map[string]bool)
		reqIntegs            = make(map[string]bool)
		secretMap            = make(map[string]api.RequiredSecret)
		secretDirect         = make(map[string]bool)
		secretParents        = make(map[string][]string)
		secretSelectedParent = make(map[string]bool)
	)

	mergeSecret := func(rs api.RequiredSecret, parentID string, parentSelected bool) {
		key := strings.TrimSpace(rs.Key)
		if key == "" {
			return
		}
		mergeRequiredSecret(secretMap, rs)
		if parentID == "" {
			secretDirect[key] = true
			return
		}
		if !containsString(secretParents[key], parentID) {
			secretParents[key] = append(secretParents[key], parentID)
		}
		if parentSelected {
			secretSelectedParent[key] = true
		}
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
		if projSpec.Workspace != nil {
			ws := *projSpec.Workspace
			if isAppReference {
				// AC-6 / X §5.1: workspace gitRemote and defaultBranch are
				// instance-only and never appear in a reference export. Git-only
				// workspace modes ("git", "worktree-per-agent") require a
				// gitRemote on import, so omit them along with gitRemote.
				ws.GitRemote = ""
				ws.DefaultBranch = ""
				if ws.Mode == "git" || ws.Mode == "worktree-per-agent" {
					ws.Mode = ""
				}
			}
			if ws.Mode == "" && ws.GitRemote == "" && ws.DefaultBranch == "" {
				addItem(InventoryItem{
					ID:     "project/workspace",
					Kind:   "project",
					Slug:   "workspace",
					Name:   "Workspace",
					Mode:   ItemModeExcluded,
					Reason: "workspace git remote and default branch are instance-only in reference exports",
				})
			} else {
				selected := matcher.isSelected("project/workspace", true)
				item := InventoryItem{
					ID:              "project/workspace",
					Kind:            "project",
					Slug:            "workspace",
					Name:            "Workspace",
					Mode:            ItemModeFull,
					DefaultSelected: true,
					Selected:        selected,
				}
				if project.Labels != nil && project.Labels[store.LabelWorkspaceMode] == "linked" {
					item.Warnings = append(item.Warnings, "linked workspace mode is exported as unspecified")
				}
				addItem(item)
				if selected {
					filtered.Workspace = &ws
					hasAny = true
				}
			}
		}
		if len(projSpec.SharedDirs) > 0 {
			selected := matcher.isSelected("project/shared-dirs", true)
			addItem(InventoryItem{
				ID:              "project/shared-dirs",
				Kind:            "project",
				Slug:            "shared-dirs",
				Name:            "Shared directories",
				Mode:            ItemModeFull,
				DefaultSelected: true,
				Selected:        selected,
			})
			if selected {
				filtered.SharedDirs = projSpec.SharedDirs
				hasAny = true
			}
		}
		if len(projSpec.Labels) > 0 {
			if isAppReference {
				// AC-6 / X §5.1 / Q12: custom labels are instance state and
				// never appear in a reference export.
				addItem(InventoryItem{
					ID:     "project/labels",
					Kind:   "project",
					Slug:   "labels",
					Name:   "Custom labels",
					Mode:   ItemModeExcluded,
					Reason: "custom labels are instance-only in reference exports",
				})
			} else {
				selected := matcher.isSelected("project/labels", true)
				addItem(InventoryItem{
					ID:              "project/labels",
					Kind:            "project",
					Slug:            "labels",
					Name:            "Custom labels",
					Mode:            ItemModeFull,
					DefaultSelected: true,
					Selected:        selected,
				})
				if selected {
					filtered.Labels = projSpec.Labels
					hasAny = true
				}
			}
		}
		if hasAny {
			m.Project = &filtered
		}
	}
	if project.DefaultRuntimeBrokerID != "" {
		addItem(InventoryItem{
			ID:     "project/default-runtime-broker",
			Kind:   "project",
			Slug:   "default-runtime-broker",
			Name:   "Default Runtime Broker",
			Mode:   ItemModeExcluded,
			Reason: "Runtime Broker bindings are specific to this Hub",
		})
	}
	if project.GitHubInstallationID != nil {
		addItem(InventoryItem{
			ID:     "project/github-installation",
			Kind:   "project",
			Slug:   "github-installation",
			Name:   "GitHub App installation",
			Mode:   ItemModeExcluded,
			Reason: "GitHub App installation bindings are specific to this Hub",
		})
	}
	if project.GitIdentity != nil {
		addItem(InventoryItem{
			ID:     "project/git-identity",
			Kind:   "project",
			Slug:   "git-identity",
			Name:   "Git identity",
			Mode:   ItemModeExcluded,
			Reason: "Personal Git identity is not exported",
		})
	}

	// ── 2. Templates (project scope; blob reads deferred until selection is validated) ─
	projectTemplateRef := make(map[string]string)
	bundledTemplates := make(map[string]bool)
	type pendingTemplate struct {
		tmpl        *store.Template
		invIdx      int
		cachedFiles []projectbundle.FileContent
		hcRefs      []string
	}
	var selectedTemplateWork []pendingTemplate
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
		tmplDisplay := tmpl.Name
		if tmplDisplay == "" {
			tmplDisplay = tmpl.Slug
		}
		if isAppReference && tmpl.ManagedBy == store.ManagedByApp {
			bundledTemplates[tmpl.Slug] = true
			if tmpl.Name != "" {
				bundledTemplates[tmpl.Name] = true
			}
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "template",
				Slug:        tmpl.Slug,
				Name:        tmplDisplay,
				Description: tmpl.Description,
				Mode:        ItemModeExcluded,
				Reason:      "managed by bound application (exported by reference)",
			})
			continue
		}
		if tmpl.Status != store.TemplateStatusActive {
			reason := fmt.Sprintf("template status is %q (only active templates are exported)", tmpl.Status)
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "template",
				Slug:        tmpl.Slug,
				Name:        tmplDisplay,
				Description: tmpl.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			warnings = append(warnings, fmt.Sprintf("template %q has status %q and was omitted from the bundle", tmpl.Slug, tmpl.Status))
			continue
		}

		// Determine file presence without downloading blobs for store-backed
		// rows that already carry tmpl.Files metadata.
		var cachedFiles []projectbundle.FileContent
		fileCount := len(tmpl.Files)
		if fileCount == 0 {
			cachedFiles, err = src.ReadTemplateFiles(ctx, tmpl)
			if err != nil {
				return nil, fmt.Errorf("read template %q files: %w", tmpl.Slug, err)
			}
			fileCount = len(cachedFiles)
		}
		if fileCount == 0 {
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "template",
				Slug:        tmpl.Slug,
				Name:        tmplDisplay,
				Description: tmpl.Description,
				Mode:        ItemModeExcluded,
				Reason:      "template has no files",
			})
			warnings = append(warnings, fmt.Sprintf("template %q has no files and was omitted from the bundle", tmpl.Slug))
			continue
		}

		projectTemplateRef[tmpl.Slug] = itemID
		if tmpl.Name != "" {
			projectTemplateRef[tmpl.Name] = itemID
		}
		selected := matcher.isSelected(itemID, true)
		invIdx := len(inv.Items)
		addItem(InventoryItem{
			ID:              itemID,
			Kind:            "template",
			Slug:            tmpl.Slug,
			Name:            tmplDisplay,
			Description:     tmpl.Description,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        selected,
			FileCount:       fileCount,
		})
		var hcRefs []string
		if tmpl.AgentConfig != nil {
			if r := strings.TrimSpace(tmpl.AgentConfig.HarnessConfig); r != "" {
				hcRefs = append(hcRefs, r)
			}
			if r := strings.TrimSpace(tmpl.AgentConfig.DefaultHarnessConfig); r != "" && r != strings.TrimSpace(tmpl.AgentConfig.HarnessConfig) {
				hcRefs = append(hcRefs, r)
			}
		}
		for _, f := range cachedFiles {
			rel := strings.TrimPrefix(f.Path, "/")
			if rel == "scion-agent.yaml" || rel == "scion-agent.yml" || rel == "scion-agent.json" {
				if cfg, parseErr := config.ParseScionAgentConfig(rel, f.Data); parseErr == nil && cfg != nil {
					if r := strings.TrimSpace(cfg.HarnessConfig); r != "" && !containsString(hcRefs, r) {
						hcRefs = append(hcRefs, r)
					}
					if r := strings.TrimSpace(cfg.DefaultHarnessConfig); r != "" && !containsString(hcRefs, r) {
						hcRefs = append(hcRefs, r)
					}
					for _, rs := range cfg.Secrets {
						mergeSecret(rs, itemID, selected)
					}
				}
			}
		}
		if tmpl.AgentConfig != nil {
			for _, rs := range tmpl.AgentConfig.Secrets {
				mergeSecret(rs, itemID, selected)
			}
		}
		selectedTemplateWork = append(selectedTemplateWork, pendingTemplate{
			tmpl:        tmpl,
			invIdx:      invIdx,
			cachedFiles: cachedFiles,
			hcRefs:      hcRefs,
		})
		if !selected {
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
	}

	// ── 3. Harness configs (project scope; blob reads deferred until selection is validated) ─
	projectHCRef := make(map[string]string)
	bundledHCs := make(map[string]bool)
	type pendingHC struct {
		hc          *store.HarnessConfig
		cachedFiles []projectbundle.FileContent
	}
	var selectedHCWork []pendingHC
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
		hcDisplay := hc.Name
		if hcDisplay == "" {
			hcDisplay = hc.Slug
		}
		if isAppReference && hc.ManagedBy == store.ManagedByApp {
			bundledHCs[hc.Slug] = true
			if hc.Name != "" {
				bundledHCs[hc.Name] = true
			}
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "harness-config",
				Slug:        hc.Slug,
				Name:        hcDisplay,
				Description: hc.Description,
				Mode:        ItemModeExcluded,
				Reason:      "managed by bound application (exported by reference)",
			})
			continue
		}
		if hc.Status != store.HarnessConfigStatusActive {
			reason := fmt.Sprintf("harness config status is %q (only active harness configs are exported)", hc.Status)
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "harness-config",
				Slug:        hc.Slug,
				Name:        hcDisplay,
				Description: hc.Description,
				Mode:        ItemModeExcluded,
				Reason:      reason,
			})
			warnings = append(warnings, fmt.Sprintf("harness config %q has status %q and was omitted from the bundle", hc.Slug, hc.Status))
			continue
		}

		var cachedFiles []projectbundle.FileContent
		fileCount := len(hc.Files)
		if fileCount == 0 {
			cachedFiles, err = src.ReadHarnessConfigFiles(ctx, hc)
			if err != nil {
				return nil, fmt.Errorf("read harness config %q files: %w", hc.Slug, err)
			}
			fileCount = len(cachedFiles)
		}
		if fileCount == 0 {
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "harness-config",
				Slug:        hc.Slug,
				Name:        hcDisplay,
				Description: hc.Description,
				Mode:        ItemModeExcluded,
				Reason:      "harness config has no files",
			})
			warnings = append(warnings, fmt.Sprintf("harness config %q has no files and was omitted from the bundle", hc.Slug))
			continue
		}

		projectHCRef[hc.Slug] = itemID
		if hc.Name != "" {
			projectHCRef[hc.Name] = itemID
		}
		selected := matcher.isSelected(itemID, true)
		addItem(InventoryItem{
			ID:              itemID,
			Kind:            "harness-config",
			Slug:            hc.Slug,
			Name:            hcDisplay,
			Description:     hc.Description,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        selected,
			FileCount:       fileCount,
		})
		if hc.Config != nil {
			for _, rs := range hc.Config.Secrets {
				mergeSecret(rs, itemID, selected)
			}
		}
		if !selected {
			continue
		}
		selectedHCWork = append(selectedHCWork, pendingHC{
			hc:          hc,
			cachedFiles: cachedFiles,
		})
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
	}

	// Populate template -> harness-config dependsOn and warn when a selected
	// template references a project harness config that was deselected.
	for _, tw := range selectedTemplateWork {
		for _, ref := range tw.hcRefs {
			depID, isProjectHC := projectHCRef[ref]
			if !isProjectHC {
				continue
			}
			if !containsString(inv.Items[tw.invIdx].DependsOn, depID) {
				inv.Items[tw.invIdx].DependsOn = append(inv.Items[tw.invIdx].DependsOn, depID)
			}
			if inv.Items[tw.invIdx].Selected && !bundledHCs[ref] {
				w := fmt.Sprintf("deselecting %s leaves template %q referencing harness config %q", depID, tw.tmpl.Slug, ref)
				inv.Items[tw.invIdx].Warnings = append(inv.Items[tw.invIdx].Warnings, w)
				warnings = append(warnings, w)
			}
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
	type candidateInjection struct {
		itemID   string
		selected bool
		entry    projectbundle.SkillInjectionEntry
		ownSkill string
		ownVer   string
		external bool
	}
	var candidateInjections []candidateInjection
	excludedInjSeq := 0
	for _, si := range injections {
		if isAppReference && si.ManagedBy == store.ManagedByApp {
			excludedInjSeq++
			addItem(InventoryItem{
				ID:     fmt.Sprintf("skill-injection/app-managed-%d", excludedInjSeq),
				Kind:   "skill-injection",
				Slug:   si.SkillURI,
				Name:   si.SkillURI,
				Mode:   ItemModeExcluded,
				Reason: "managed by bound application (exported by reference)",
			})
			continue
		}
		rewritten, external, warn := rewriteSkillInjectionForExport(si.SkillURI, project)
		if warn != "" {
			excludedInjSeq++
			safeSlug := sanitizeExcludedInjectionSlug(si.SkillURI, excludedInjSeq)
			addItem(InventoryItem{
				ID:     "skill-injection/" + safeSlug,
				Kind:   "skill-injection",
				Slug:   safeSlug,
				Name:   safeSlug,
				Mode:   ItemModeExcluded,
				Reason: warn,
			})
			warnings = append(warnings, warn)
			continue
		}
		itemID := "skill-injection/" + rewritten
		selected := matcher.isSelected(itemID, true)
		var ownSkill, ownVer string
		if !external {
			if u, parseErr := api.ParseSkillURI(rewritten); parseErr == nil && u.Scope == "project" {
				ownSkill = u.Name
				ownVer = u.Version
				if selected {
					pinnedBySkill[u.Name] = append(pinnedBySkill[u.Name], pinnedInjection{
						uri:     rewritten,
						version: u.Version,
					})
				}
			}
		}
		candidateInjections = append(candidateInjections, candidateInjection{
			itemID:   itemID,
			selected: selected,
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
	type pendingSkillVersion struct {
		sk          *store.Skill
		sv          *store.SkillVersion
		verPath     string
		cachedFiles []projectbundle.FileContent
	}
	var selectedSkillWork []pendingSkillVersion
	projectSkillRef := make(map[string]string)
	exportedSkillVersions := make(map[string]map[string]bool)
	for i := range skills {
		sk := &skills[i]
		itemID := "skill/" + sk.Slug
		skDisplay := sk.Name
		if skDisplay == "" {
			skDisplay = sk.Slug
		}
		if isAppReference && sk.ManagedBy == store.ManagedByApp {
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "skill",
				Slug:        sk.Slug,
				Name:        skDisplay,
				Description: sk.Description,
				Mode:        ItemModeExcluded,
				Reason:      "managed by bound application (exported by reference)",
			})
			continue
		}
		versions, err := src.ListSkillVersions(ctx, sk.ID)
		if err != nil {
			return nil, fmt.Errorf("list versions for skill %q: %w", sk.Slug, err)
		}
		latest := selectLatestPublishedSkillVersion(versions)
		if latest == nil {
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "skill",
				Slug:        sk.Slug,
				Name:        skDisplay,
				Description: sk.Description,
				Mode:        ItemModeExcluded,
				Reason:      "skill has no published non-deprecated version",
			})
			warnings = append(warnings, fmt.Sprintf("skill %q has no published non-deprecated version and was omitted from the bundle", sk.Slug))
			continue
		}

		// Collect the default latest version plus any published non-deprecated
		// versions pinned by selected own-project skill injections.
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

		selected := matcher.isSelected(itemID, true)
		var (
			versionEntries []projectbundle.SkillVersionEntry
			skillFileCount int
			pendingVers    []pendingSkillVersion
		)
		for _, vk := range verKeys {
			sv := selectedByVer[vk]
			var cachedFiles []projectbundle.FileContent
			fc := len(sv.Files)
			if fc == 0 {
				cachedFiles, err = src.ReadSkillVersionFiles(ctx, sk, sv)
				if err != nil {
					return nil, fmt.Errorf("read skill %q version %q files: %w", sk.Slug, sv.Version, err)
				}
				fc = len(cachedFiles)
			}
			if fc == 0 {
				warnings = append(warnings, fmt.Sprintf("skill %q version %q has no files and was omitted from the bundle", sk.Slug, sv.Version))
				continue
			}
			skillFileCount += fc
			verPath := "skills/" + sk.Slug + "/" + sv.Version
			versionEntries = append(versionEntries, projectbundle.SkillVersionEntry{
				Version: sv.Version,
				Path:    verPath,
			})
			if selected {
				pendingVers = append(pendingVers, pendingSkillVersion{
					sk:          sk,
					sv:          sv,
					verPath:     verPath,
					cachedFiles: cachedFiles,
				})
			}
		}

		if len(versionEntries) == 0 {
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "skill",
				Slug:        sk.Slug,
				Name:        skDisplay,
				Description: sk.Description,
				Mode:        ItemModeExcluded,
				Reason:      "skill has no published non-deprecated version with files",
			})
			continue
		}

		projectSkillRef[sk.Slug] = itemID
		if sk.Name != "" {
			projectSkillRef[sk.Name] = itemID
		}
		addItem(InventoryItem{
			ID:              itemID,
			Kind:            "skill",
			Slug:            sk.Slug,
			Name:            skDisplay,
			Description:     sk.Description,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        selected,
			FileCount:       skillFileCount,
		})
		if !selected {
			continue
		}
		for _, ve := range versionEntries {
			if exportedSkillVersions[sk.Slug] == nil {
				exportedSkillVersions[sk.Slug] = make(map[string]bool)
			}
			exportedSkillVersions[sk.Slug][ve.Version] = true
			if sk.Name != "" && sk.Name != sk.Slug {
				if exportedSkillVersions[sk.Name] == nil {
					exportedSkillVersions[sk.Name] = make(map[string]bool)
				}
				exportedSkillVersions[sk.Name][ve.Version] = true
			}
		}
		selectedSkillWork = append(selectedSkillWork, pendingVers...)
		m.Skills = append(m.Skills, projectbundle.SkillEntry{
			Slug:        sk.Slug,
			Name:        sk.Name,
			Description: sk.Description,
			Tags:        append([]string(nil), sk.Tags...),
			Versions:    versionEntries,
		})
	}

	// Emit candidate skill injections; drop own-project injections whose
	// bundled skill was deselected (dependency closure, §4.4).
	for _, ci := range candidateInjections {
		item := InventoryItem{
			ID:              ci.itemID,
			Kind:            "skill-injection",
			Slug:            ci.entry.URI,
			Name:            ci.entry.URI,
			Mode:            ItemModeFull,
			DefaultSelected: true,
			Selected:        ci.selected,
		}
		if !ci.external && ci.ownSkill != "" {
			if depID, wasSelectable := projectSkillRef[ci.ownSkill]; wasSelectable {
				item.DependsOn = []string{depID}
				if ci.selected && len(exportedSkillVersions[ci.ownSkill]) == 0 {
					item.Selected = false
					w := fmt.Sprintf("deselecting %s drops skill injection %q", depID, ci.entry.URI)
					item.Warnings = append(item.Warnings, w)
					warnings = append(warnings, w)
					addItem(item)
					continue
				}
			} else if ci.selected && len(exportedSkillVersions[ci.ownSkill]) == 0 {
				w := fmt.Sprintf("skill injection %q references project skill %q which has no exported published version", ci.entry.URI, ci.ownSkill)
				item.Warnings = append(item.Warnings, w)
				warnings = append(warnings, w)
			}
		}
		addItem(item)
		if !item.Selected {
			continue
		}
		m.SkillInjections = append(m.SkillInjections, ci.entry)
		if ci.external {
			reqSkills[ci.entry.URI] = true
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
		if isAppReference && ev.ManagedBy == store.ManagedByApp {
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "env",
				Slug:        ev.Key,
				Name:        ev.Key,
				Description: ev.Description,
				Mode:        ItemModeExcluded,
				Reason:      "managed by bound application (exported by reference)",
			})
			continue
		}
		if isReservedEnvKey(ev.Key) {
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "env",
				Slug:        ev.Key,
				Name:        ev.Key,
				Description: ev.Description,
				Mode:        ItemModeExcluded,
				Reason:      "reserved scion control-plane variable",
			})
			warnings = append(warnings, fmt.Sprintf("reserved env var %q was omitted from the bundle", ev.Key))
			continue
		}
		if ev.Secret {
			mergeSecret(api.RequiredSecret{
				Key:         ev.Key,
				Type:        store.SecretTypeEnvironment,
				Description: ev.Description,
			}, "", true)
			continue
		}
		if !projectbundle.IsValidEnvKey(ev.Key) {
			addItem(InventoryItem{
				ID:          itemID,
				Kind:        "env",
				Slug:        ev.Key,
				Name:        ev.Key,
				Description: ev.Description,
				Mode:        ItemModeExcluded,
				Reason:      "key is incompatible with portable bundles",
			})
			warnings = append(warnings, fmt.Sprintf("env var %q has a key incompatible with portable bundles and was omitted", ev.Key))
			continue
		}
		selected := matcher.isSelected(itemID, true)
		mode := ItemModeFull
		reason := ""
		if ev.Sensitive {
			mode = ItemModeDeclaration
			reason = "value not exported (sensitive)"
		}
		addItem(InventoryItem{
			ID:              itemID,
			Kind:            "env",
			Slug:            ev.Key,
			Name:            ev.Key,
			Description:     ev.Description,
			Mode:            mode,
			DefaultSelected: true,
			Selected:        selected,
			Reason:          reason,
		})
		if !selected {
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
	sort.Slice(secrets, func(i, j int) bool {
		return secrets[i].Key < secrets[j].Key
	})
	for _, sec := range secrets {
		if sec.SecretType == store.SecretTypeInternal {
			addItem(InventoryItem{
				ID:     "secret/" + sec.Key,
				Kind:   "secret",
				Slug:   sec.Key,
				Name:   sec.Key,
				Mode:   ItemModeExcluded,
				Reason: "internal Hub secret is never exported",
			})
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
		}, "", true)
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
				addItem(InventoryItem{
					ID:          itemID,
					Kind:        "secret",
					Slug:        rs.Key,
					Name:        rs.Key,
					Description: rs.Description,
					Mode:        ItemModeExcluded,
					Reason:      reason,
				})
				warnings = append(warnings, fmt.Sprintf("required secret %q was omitted: %s", rs.Key, reason))
				continue
			}
			var deps []string
			if len(secretParents[k]) > 0 {
				deps = append([]string(nil), secretParents[k]...)
				sort.Strings(deps)
			}
			selected := matcher.isSelected(itemID, true)
			var itemWarnings []string
			if !secretDirect[k] && len(deps) > 0 && !secretSelectedParent[k] {
				if selected {
					selected = false
					w := fmt.Sprintf("deselecting %s drops required secret %q", strings.Join(deps, ", "), rs.Key)
					itemWarnings = append(itemWarnings, w)
					warnings = append(warnings, w)
				}
			}
			addItem(InventoryItem{
				ID:              itemID,
				Kind:            "secret",
				Slug:            rs.Key,
				Name:            rs.Key,
				Description:     rs.Description,
				Mode:            ItemModeDeclaration,
				DefaultSelected: true,
				Selected:        selected,
				Reason:          "value not exported (declaration only)",
				DependsOn:       deps,
				Warnings:        itemWarnings,
			})
			if !selected {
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
		hookID := "hook/" + hookSlug
		hookDisplay := hook.Name
		if hookDisplay == "" {
			hookDisplay = hookSlug
		}
		if isAppReference && hook.ManagedBy == store.ManagedByApp {
			addItem(InventoryItem{
				ID:          hookID,
				Kind:        "hook",
				Slug:        hookSlug,
				Name:        hookDisplay,
				Description: hook.Description,
				Mode:        ItemModeExcluded,
				Reason:      "managed by bound application (exported by reference)",
			})
		} else {
			selected := matcher.isSelected(hookID, true)
			addItem(InventoryItem{
				ID:              hookID,
				Kind:            "hook",
				Slug:            hookSlug,
				Name:            hookDisplay,
				Description:     hook.Description,
				Mode:            ItemModeFull,
				DefaultSelected: true,
				Selected:        selected,
				FileCount:       1,
			})
			if selected {
				hookPath := "hooks/pre-start/" + hookSlug + ".sh"
				m.PreStartHook = &projectbundle.PreStartHookEntry{
					Slug:        hookSlug,
					Name:        hook.Name,
					Description: hook.Description,
					Path:        hookPath,
				}
				if readBlobs {
					files = append(files, projectbundle.FileContent{
						Path: hookPath,
						Data: []byte(hook.Script),
						Mode: 0o755,
					})
				}
			}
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
				addItem(InventoryItem{
					ID:     "setting/" + slug,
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
			itemID := "setting/" + sp.APIKey
			selected := matcher.isSelected(itemID, true)
			item := InventoryItem{
				ID:              itemID,
				Kind:            "setting",
				Slug:            sp.APIKey,
				Name:            sp.APIKey,
				Mode:            ItemModeFull,
				DefaultSelected: true,
				Selected:        selected,
			}
			// Dependency closure: deselecting a referenced project template or
			// harness config clears the default setting with a warning (§4.4).
			if sp.APIKey == "defaultTemplate" {
				if s, ok := typedVal.(string); ok && s != "" {
					if depID, isProjectTmpl := projectTemplateRef[s]; isProjectTmpl {
						item.DependsOn = []string{depID}
						if selected && !bundledTemplates[s] {
							item.Selected = false
							w := fmt.Sprintf("deselecting %s clears setting/defaultTemplate", depID)
							item.Warnings = append(item.Warnings, w)
							warnings = append(warnings, w)
							addItem(item)
							continue
						}
					} else if selected && !bundledTemplates[s] {
						reqTemplates[s] = true
					}
				}
			}
			if sp.APIKey == "defaultHarnessConfig" {
				if s, ok := typedVal.(string); ok && s != "" {
					if depID, isProjectHC := projectHCRef[s]; isProjectHC {
						item.DependsOn = []string{depID}
						if selected && !bundledHCs[s] {
							item.Selected = false
							w := fmt.Sprintf("deselecting %s clears setting/defaultHarnessConfig", depID)
							item.Warnings = append(item.Warnings, w)
							warnings = append(warnings, w)
							addItem(item)
							continue
						}
					} else if selected && !bundledHCs[s] {
						reqHCs[s] = true
					}
				}
			}
			if sp.APIKey == "templateOverrides" {
				if ovMap, ok := typedVal.(map[string]hubclient.ProjectTemplateOverride); ok {
					filtered := make(map[string]hubclient.ProjectTemplateOverride, len(ovMap))
					depSet := make(map[string]bool)
					for _, slug := range slices.Sorted(maps.Keys(ovMap)) {
						ov := ovMap[slug]
						if depID, isProjectTmpl := projectTemplateRef[slug]; isProjectTmpl {
							depSet[depID] = true
							if selected && !bundledTemplates[slug] {
								w := fmt.Sprintf("deselecting %s removes %q from setting/templateOverrides", depID, slug)
								item.Warnings = append(item.Warnings, w)
								warnings = append(warnings, w)
								continue
							}
						} else if selected && !bundledTemplates[slug] {
							reqTemplates[slug] = true
						}
						if ov.HarnessConfig != "" {
							if depID, isProjectHC := projectHCRef[ov.HarnessConfig]; isProjectHC {
								depSet[depID] = true
								if selected && !bundledHCs[ov.HarnessConfig] {
									w := fmt.Sprintf("deselecting %s clears harnessConfig for %q in setting/templateOverrides", depID, slug)
									item.Warnings = append(item.Warnings, w)
									warnings = append(warnings, w)
									ov.HarnessConfig = ""
								}
							} else if selected && !bundledHCs[ov.HarnessConfig] {
								reqHCs[ov.HarnessConfig] = true
							}
						}
						if !templateoverrides.IsEmpty(ov) {
							filtered[slug] = ov
						}
					}
					if len(depSet) > 0 {
						item.DependsOn = sortedKeys(depSet)
					}
					if selected && len(filtered) == 0 {
						item.Selected = false
						addItem(item)
						continue
					}
					typedVal = filtered
				}
			}
			addItem(item)
			if !item.Selected {
				continue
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

	// Validate selection BEFORE reading blobs so invalid/excluded selections
	// fail fast with 422 without downloading up to 128/512 MiB of storage.
	if err := matcher.validateNotExcluded(excludedReasons); err != nil {
		return nil, err
	}
	if err := matcher.validateKnownIDs(knownIDs); err != nil {
		return nil, err
	}

	// Read file blobs for selected templates, harness configs, and skill versions.
	if readBlobs {
		for _, tw := range selectedTemplateWork {
			if !inv.Items[tw.invIdx].Selected {
				continue
			}
			tmplFiles := tw.cachedFiles
			if len(tmplFiles) == 0 {
				tmplFiles, err = src.ReadTemplateFiles(ctx, tw.tmpl)
				if err != nil {
					return nil, fmt.Errorf("read template %q files: %w", tw.tmpl.Slug, err)
				}
			}
			basePath := "templates/" + tw.tmpl.Slug
			for _, f := range tmplFiles {
				rel := strings.TrimPrefix(f.Path, "/")
				files = append(files, projectbundle.FileContent{
					Path: basePath + "/" + rel,
					Data: f.Data,
					Mode: f.Mode,
				})
				if len(tw.cachedFiles) == 0 && (rel == "scion-agent.yaml" || rel == "scion-agent.yml" || rel == "scion-agent.json") {
					if cfg, parseErr := config.ParseScionAgentConfig(rel, f.Data); parseErr == nil && cfg != nil {
						for _, rs := range cfg.Secrets {
							if _, already := secretMap[strings.TrimSpace(rs.Key)]; !already {
								mergeSecret(rs, "template/"+tw.tmpl.Slug, true)
								if reason := invalidRequiredSecretReason(rs); reason == "" && matcher.isSelected("secret/"+strings.TrimSpace(rs.Key), true) {
									m.RequiredSecrets = append(m.RequiredSecrets, secretMap[strings.TrimSpace(rs.Key)])
								}
							}
						}
					}
				}
			}
		}
		if len(m.RequiredSecrets) > 1 {
			sort.Slice(m.RequiredSecrets, func(i, j int) bool {
				return m.RequiredSecrets[i].Key < m.RequiredSecrets[j].Key
			})
		}
		for _, hw := range selectedHCWork {
			hcFiles := hw.cachedFiles
			if len(hcFiles) == 0 {
				hcFiles, err = src.ReadHarnessConfigFiles(ctx, hw.hc)
				if err != nil {
					return nil, fmt.Errorf("read harness config %q files: %w", hw.hc.Slug, err)
				}
			}
			basePath := "harness-configs/" + hw.hc.Slug
			for _, f := range hcFiles {
				rel := strings.TrimPrefix(f.Path, "/")
				files = append(files, projectbundle.FileContent{
					Path: basePath + "/" + rel,
					Data: f.Data,
					Mode: f.Mode,
				})
			}
		}
		for _, sw := range selectedSkillWork {
			svFiles := sw.cachedFiles
			if len(svFiles) == 0 {
				svFiles, err = src.ReadSkillVersionFiles(ctx, sw.sk, sw.sv)
				if err != nil {
					return nil, fmt.Errorf("read skill %q version %q files: %w", sw.sk.Slug, sw.sv.Version, err)
				}
			}
			for _, f := range svFiles {
				rel := strings.TrimPrefix(f.Path, "/")
				files = append(files, projectbundle.FileContent{
					Path: sw.verPath + "/" + rel,
					Data: f.Data,
					Mode: f.Mode,
				})
			}
		}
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
		inv.Requirements = reqs
	}
	inv.Warnings = warnings

	return &exportEvaluation{
		inventory: inv,
		result: &CollectResult{
			Manifest: m,
			Files:    files,
			Warnings: warnings,
		},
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

// stripSkillURIUserinfo removes authority userinfo, query, and fragment from a
// skill:// or other URI using the shared urlredact.HostAndPath rule, while
// preserving a trailing @<version> suffix on the final path segment of a
// skill:// URI. Unparseable or ambiguous inputs fail closed to "".
func stripSkillURIUserinfo(raw string) string {
	if raw == "" {
		return ""
	}
	const skillScheme = "skill://"
	if len(raw) >= len(skillScheme) && strings.EqualFold(raw[:len(skillScheme)], skillScheme) {
		base := raw
		verSuffix := ""
		rest := raw[len(skillScheme):]
		if lastSlash := strings.LastIndexByte(rest, '/'); lastSlash >= 0 {
			lastSeg := rest[lastSlash+1:]
			if !strings.ContainsAny(lastSeg, "?#") {
				if atIdx := strings.IndexByte(lastSeg, '@'); atIdx > 0 && strings.LastIndexByte(lastSeg, '@') == atIdx {
					name := lastSeg[:atIdx]
					ver := lastSeg[atIdx+1:]
					if api.ValidateSkillName(name) == nil && isSkillVersionSuffix(ver) {
						cut := len(skillScheme) + lastSlash + 1 + atIdx
						base = raw[:cut]
						verSuffix = raw[cut:]
					}
				}
			}
		}
		u, ok := urlredact.HostAndPath(base)
		if !ok || (u.Host == "" && u.Path == "") {
			return ""
		}
		return u.String() + verSuffix
	}
	if strings.Contains(raw, "://") {
		u, ok := urlredact.HostAndPath(raw)
		if !ok || u.Host == "" {
			return ""
		}
		return u.String()
	}
	u, ok := urlredact.HostAndPath(raw)
	if !ok {
		return ""
	}
	return u.String()
}

// isSkillVersionSuffix reports whether v is "latest", a canonical content hash
// ("sha256:<64-hex>"), or a valid semver version/constraint suffix (e.g.
// "1.0.0", "^1.0", "~1.2", "v1.0.0").
func isSkillVersionSuffix(v string) bool {
	if v == "latest" || transfer.IsContentHash(v) {
		return true
	}
	if v == "" || strings.ContainsAny(v, "@:/?# \t\r\n") {
		return false
	}
	_, err := mmsemver.NewConstraint(v)
	return err == nil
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
	case SettingTypeObject:
		if sp.APIKey == "templateOverrides" {
			parsed, err := templateoverrides.ParseAnnotation(raw)
			if err != nil || len(parsed) == 0 {
				return nil, false
			}
			return parsed, true
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil || len(obj) == 0 {
			return nil, false
		}
		return obj, true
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

func containsString(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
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
