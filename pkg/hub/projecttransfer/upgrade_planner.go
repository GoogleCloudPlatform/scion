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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/templateoverrides"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
)

// ItemChangeOp values for ItemChange.Op.
const (
	ItemOpAdd       = "add"
	ItemOpUpdate    = "update"
	ItemOpRemove    = "remove"
	ItemOpUnchanged = "unchanged"
)

// SettingMergeOutcome values for SettingMerge.Outcome.
const (
	MergeOutcomeFollow       = "follow"
	MergeOutcomeKeepOverride = "keep-override"
	MergeOutcomeRemove       = "remove"
)

// SnapshotRef identifies a source or target application snapshot in an UpgradePlan.
type SnapshotRef struct {
	Digest  string `json:"digest"`
	Commit  string `json:"commit,omitempty"`
	Version string `json:"version,omitempty"`
}

// ItemChange describes one control-plane item diff between the old and new snapshots.
type ItemChange struct {
	Kind    string `json:"kind"` // "template", "harness-config", "skill", "skill-injection", "pre-start-hook", "env-var"
	Slug    string `json:"slug"`
	AppSlug string `json:"appSlug,omitempty"`
	Op      string `json:"op"` // "add", "update", "remove", "unchanged"
}

// ExecChange describes a change to executable content that requires explicit
// human acknowledgement (acknowledgeExecutableContent: true) on upgrade or rollback.
type ExecChange struct {
	Kind      string `json:"kind"` // "pre_start_hook", "harness_config", "template", "bin", "scripts"
	Target    string `json:"target"`
	Op        string `json:"op"` // "add", "update", "remove"
	Summary   string `json:"summary"`
	HasBinary bool   `json:"hasBinary,omitempty"`
}

// SettingMerge describes the three-way merge outcome for one portable setting
// or non-sensitive environment variable (design-app.md §4.4.1).
type SettingMerge struct {
	Key        string `json:"key"`
	OldDefault string `json:"oldDefault,omitempty"`
	NewDefault string `json:"newDefault,omitempty"`
	Current    string `json:"current,omitempty"`
	Outcome    string `json:"outcome"` // "follow", "keep-override", "remove"
	Effective  string `json:"effective,omitempty"`
}

// ExistingRow summarizes an existing project-scoped resource row for PlanUpgrade.
type ExistingRow struct {
	Slug      string
	AppSlug   string
	ManagedBy string
}

// ExistingEnvVar summarizes an existing project-scoped env var for PlanUpgrade.
type ExistingEnvVar struct {
	Value     string
	ManagedBy string
	Sensitive bool
}

// UpgradeFacts provides the current project instance state and Hub facts
// required by PlanUpgrade without coupling projecttransfer to pkg/hub or pkg/store.
type UpgradeFacts struct {
	TargetFacts TargetFacts

	From SnapshotRef
	To   SnapshotRef

	// HubMaxRole is the Hub's default max agent role ceiling ("none", "readonly",
	// "baseline", "full") used to re-clamp role settings during three-way merge.
	HubMaxRole string

	// CurrentSettings holds the project's current portable settings keyed by
	// APIKey (e.g. "defaultModel", "defaultMaxTurns") formatted as strings.
	CurrentSettings map[string]string

	// CurrentEnvVars holds the project's current env vars keyed by env var key.
	CurrentEnvVars map[string]ExistingEnvVar

	// Existing project-scoped rows (both app-managed and user-owned).
	ExistingTemplates      []ExistingRow
	ExistingHarnessConfigs []ExistingRow
	ExistingSkills         []ExistingRow
	ExistingPreStartHooks  []ExistingRow

	// SharedDirNames lists the project's configured shared directory names for
	// mount-name collision detection.
	SharedDirNames []string

	// AffectedAgents lists non-deleted agent IDs whose AppliedConfig.AppDigest
	// differs from To.Digest (design-app.md §4.6).
	AffectedAgents []string

	// Resolutions maps item IDs (e.g. "template/foo") to "rename:<new-slug>".
	Resolutions map[string]string

	// NewBinaryPaths lists snapshot-relative paths in the target snapshot that
	// sniffed as ELF or Mach-O binaries.
	NewBinaryPaths []string
}

// UpgradePlan is the pure diff and validation result returned by PlanUpgrade
// (design-app.md §4.4.1).
type UpgradePlan struct {
	From              SnapshotRef     `json:"from"`
	To                SnapshotRef     `json:"to"`
	Items             []ItemChange    `json:"items"`
	ExecutableChanges []ExecChange    `json:"executableChanges,omitempty"`
	Settings          []SettingMerge  `json:"settings,omitempty"`
	EnvValues         []SettingMerge  `json:"envValues,omitempty"`
	NewRequirements   []ChecklistItem `json:"newRequirements,omitempty"`
	Conflicts         []PlanConflict  `json:"conflicts,omitempty"`
	Violations        []PlanViolation `json:"violations,omitempty"`
	Warnings          []string        `json:"warnings,omitempty"`
	Shadowed          []string        `json:"shadowed,omitempty"`
	AffectedAgents    []string        `json:"affectedAgents,omitempty"`

	// ImportPlan holds the validated target bundle import plan used by the
	// upgrade executor to apply adds and updates.
	ImportPlan *ImportPlan `json:"-"`
}

// RequiresAcknowledgement reports whether any executable content changed between
// From and To, requiring acknowledgeExecutableContent: true to apply.
func (p *UpgradePlan) RequiresAcknowledgement() bool {
	return len(p.ExecutableChanges) > 0
}

// HasBlockers reports whether the plan has unresolved conflicts or violations.
func (p *UpgradePlan) HasBlockers() bool {
	return len(p.Conflicts) > 0 || len(p.Violations) > 0
}

// ComputeDefaultsDigest returns a deterministic sha256 digest of a bundle's
// portable settings defaults and non-sensitive env var defaults.
func ComputeDefaultsDigest(m *projectbundle.Manifest) string {
	type defaultsPayload struct {
		Settings map[string]string `json:"settings"`
		EnvVars  map[string]string `json:"envVars"`
	}
	p := defaultsPayload{
		Settings: make(map[string]string),
		EnvVars:  make(map[string]string),
	}
	if m != nil {
		for k, v := range m.Settings {
			if _, ok := PortableSettingByAPIKey(k); ok {
				p.Settings[k] = formatSettingValueForKey(k, v)
			}
		}
		for _, ev := range m.EnvVars {
			if !ev.Sensitive {
				p.EnvVars[ev.Key] = ev.Value
			}
		}
	}
	data, _ := json.Marshal(p)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// PlanUpgrade computes a pure UpgradePlan diffing oldBundle/oldIdx against
// newBundle/newIdx in the context of the project's current UpgradeFacts
// (design-app.md §4.4.1). All S6/S7 validators from Plan run on newBundle.
func PlanUpgrade(
	oldBundle *projectbundle.Bundle,
	oldIdx projectbundle.Index,
	newBundle *projectbundle.Bundle,
	newIdx projectbundle.Index,
	facts UpgradeFacts,
) (*UpgradePlan, error) {
	if newBundle == nil || newBundle.Manifest == nil {
		return nil, fmt.Errorf("target bundle is nil")
	}

	// Preserve existing app-slug renames as implicit rename resolutions so
	// renamed app rows continue to map cleanly across upgrades.
	mergedResolutions := make(map[string]string, len(facts.Resolutions))
	for _, r := range facts.ExistingTemplates {
		if r.ManagedBy == "app" && r.AppSlug != "" && r.AppSlug != r.Slug {
			mergedResolutions["template/"+r.AppSlug] = "rename:" + r.Slug
		}
	}
	for _, r := range facts.ExistingHarnessConfigs {
		if r.ManagedBy == "app" && r.AppSlug != "" && r.AppSlug != r.Slug {
			mergedResolutions["harness-config/"+r.AppSlug] = "rename:" + r.Slug
		}
	}
	for k, v := range facts.Resolutions {
		mergedResolutions[k] = v
	}

	// Run full S6/S7 Plan validation on the target bundle.
	newPlan, err := Plan(newBundle, ImportRequest{
		Resolutions: mergedResolutions,
		Application: &ApplicationImportOptions{Bind: true},
	}, facts.TargetFacts)
	if err != nil {
		return nil, fmt.Errorf("plan target bundle: %w", err)
	}

	// Also build an ImportPlan for oldBundle (best-effort) using the same
	// mergedResolutions so renamed app templates/harness configs compare
	// cleanly across upgrades.
	var oldPlan *ImportPlan
	if oldBundle != nil && oldBundle.Manifest != nil {
		oldPlan, _ = Plan(oldBundle, ImportRequest{
			Resolutions: mergedResolutions,
			Application: &ApplicationImportOptions{Bind: true},
		}, TargetFacts{})
	}

	plan := &UpgradePlan{
		From:           facts.From,
		To:             facts.To,
		Items:          []ItemChange{},
		Conflicts:      append([]PlanConflict(nil), newPlan.Conflicts...),
		Violations:     append([]PlanViolation(nil), newPlan.Violations...),
		Warnings:       append([]string(nil), newPlan.Warnings...),
		AffectedAgents: append([]string(nil), facts.AffectedAgents...),
		ImportPlan:     newPlan,
	}

	// Mount-name collision check against project's shared directories.
	if newBundle.Manifest.Application != nil {
		mountName := newBundle.Manifest.Application.EffectiveMountName(newBundle.Manifest.Metadata.Name)
		for _, sd := range facts.SharedDirNames {
			if sd == mountName {
				plan.Violations = append(plan.Violations, PlanViolation{
					ItemID:  "application",
					Code:    "app_mount_name_conflict",
					Message: fmt.Sprintf("application mountName %q collides with an existing project shared directory", mountName),
				})
				break
			}
		}
	}

	// ── 1. Diff control-plane items & check user-row collisions ──────────
	oldFilesByPath := fileMapByPath(oldIdx.All)
	newFilesByPath := fileMapByPath(newIdx.All)

	// 1a. Harness configs
	removedHCSlugs := diffResourceKind(
		plan, "harness-config",
		facts.ExistingHarnessConfigs,
		oldHarnessConfigHashes(oldBundle, oldFilesByPath),
		newHarnessConfigItems(newPlan, newFilesByPath),
	)

	// 1b. Templates
	removedTemplateSlugs := diffResourceKind(
		plan, "template",
		facts.ExistingTemplates,
		oldTemplateHashes(oldBundle, oldFilesByPath),
		newTemplateItems(newPlan, newFilesByPath),
	)

	// 1c. Skills
	diffResourceKind(
		plan, "skill",
		facts.ExistingSkills,
		oldSkillHashes(oldBundle, oldFilesByPath),
		newSkillItems(newPlan, newFilesByPath),
	)

	// 1d. Skill injections
	diffSkillInjections(plan, oldBundle, newPlan)

	// 1e. Pre-start hook
	diffPreStartHook(plan, oldBundle, oldFilesByPath, newPlan, facts.ExistingPreStartHooks)

	// ── 2. Three-way portable settings merge ─────────────────────────────
	plan.Settings = mergePortableSettings(oldBundle, newBundle, newPlan, facts.CurrentSettings, facts.HubMaxRole, &plan.Warnings)

	// ── 3. Check removed defaultTemplate / defaultHarnessConfig post-merge ─
	effectiveSetting := func(apiKey string) string {
		for _, sm := range plan.Settings {
			if sm.Key == apiKey {
				return sm.Effective
			}
		}
		return facts.CurrentSettings[apiKey]
	}
	if effDefaultTmpl := effectiveSetting("defaultTemplate"); effDefaultTmpl != "" {
		if removedTemplateSlugs[effDefaultTmpl] {
			plan.Violations = append(plan.Violations, PlanViolation{
				ItemID:  "setting/defaultTemplate",
				Code:    "removed_default_template",
				Message: fmt.Sprintf("project setting defaultTemplate references app template %q which is removed by this upgrade", effDefaultTmpl),
			})
		}
	}
	if effDefaultHC := effectiveSetting("defaultHarnessConfig"); effDefaultHC != "" {
		if removedHCSlugs[effDefaultHC] {
			plan.Violations = append(plan.Violations, PlanViolation{
				ItemID:  "setting/defaultHarnessConfig",
				Code:    "removed_default_harness_config",
				Message: fmt.Sprintf("project setting defaultHarnessConfig references app harness config %q which is removed by this upgrade", effDefaultHC),
			})
		}
	}

	// ── 4. Three-way non-sensitive env var merge ─────────────────────────
	plan.EnvValues = mergeEnvVars(oldBundle, newBundle, facts.CurrentEnvVars)
	for _, evm := range plan.EnvValues {
		op := ItemOpUnchanged
		switch {
		case evm.Outcome == MergeOutcomeRemove:
			op = ItemOpRemove
		case evm.OldDefault == "" && evm.NewDefault != "":
			op = ItemOpAdd
		case evm.OldDefault != evm.NewDefault:
			op = ItemOpUpdate
		}
		plan.Items = append(plan.Items, ItemChange{
			Kind: "env-var",
			Slug: evm.Key,
			Op:   op,
		})
	}

	// ── 5. Executable changes (hook, harness config, template, bin/, scripts/) ─
	plan.ExecutableChanges = computeExecutableChanges(
		oldBundle, oldPlan, oldIdx,
		newBundle, newPlan, newIdx,
		facts.NewBinaryPaths,
	)

	// ── 6. New requirements ──────────────────────────────────────────────
	plan.NewRequirements = computeNewRequirements(oldBundle, newPlan.Checklist)

	// ── 7. Advisory PATH shadowing check for bin/ tools ──────────────────
	plan.Shadowed = detectShadowedBinNames(newIdx)

	return plan, nil
}

type targetItemInfo struct {
	slug    string
	appSlug string
	hash    string
}

func diffResourceKind(
	plan *UpgradePlan,
	kind string,
	existingRows []ExistingRow,
	oldHashes map[string]string,
	newItems []targetItemInfo,
) map[string]bool {
	appByAppSlug := make(map[string]ExistingRow)
	userBySlug := make(map[string]ExistingRow)
	for _, r := range existingRows {
		if r.ManagedBy == "app" {
			key := r.AppSlug
			if key == "" {
				key = r.Slug
			}
			appByAppSlug[key] = r
		} else {
			userBySlug[r.Slug] = r
		}
	}

	seenAppSlugs := make(map[string]bool, len(newItems))
	for _, ni := range newItems {
		origSlug := ni.appSlug
		if origSlug == "" {
			origSlug = ni.slug
		}
		seenAppSlugs[origSlug] = true

		// Check collision with user-owned row in the project.
		if _, collidesUser := userBySlug[ni.slug]; collidesUser {
			plan.Conflicts = append(plan.Conflicts, PlanConflict{
				ItemID:  kind + "/" + origSlug,
				Kind:    kind,
				Slug:    ni.slug,
				Reason:  fmt.Sprintf("%s %q already exists as a user-owned row in this project; resolve with rename:<new-slug>", kind, ni.slug),
				Options: []string{"rename"},
			})
		}

		if existingApp, ok := appByAppSlug[origSlug]; ok {
			oldHash := oldHashes[origSlug]
			op := ItemOpUpdate
			if oldHash != "" && oldHash == ni.hash {
				op = ItemOpUnchanged
			}
			plan.Items = append(plan.Items, ItemChange{
				Kind:    kind,
				Slug:    existingApp.Slug,
				AppSlug: origSlug,
				Op:      op,
			})
		} else {
			plan.Items = append(plan.Items, ItemChange{
				Kind:    kind,
				Slug:    ni.slug,
				AppSlug: origSlug,
				Op:      ItemOpAdd,
			})
		}
	}

	removedSlugs := make(map[string]bool)
	removedKeys := make([]string, 0)
	for appSlug := range appByAppSlug {
		if !seenAppSlugs[appSlug] {
			removedKeys = append(removedKeys, appSlug)
		}
	}
	sort.Strings(removedKeys)
	for _, appSlug := range removedKeys {
		row := appByAppSlug[appSlug]
		removedSlugs[row.Slug] = true
		plan.Items = append(plan.Items, ItemChange{
			Kind:    kind,
			Slug:    row.Slug,
			AppSlug: appSlug,
			Op:      ItemOpRemove,
		})
	}
	return removedSlugs
}

func fileMapByPath(files []projectbundle.FileEntry) map[string]projectbundle.FileEntry {
	m := make(map[string]projectbundle.FileEntry, len(files))
	for _, f := range files {
		m[f.Path] = f
	}
	return m
}

func dirContentHash(prefix string, files map[string]projectbundle.FileEntry) string {
	p := strings.TrimSuffix(prefix, "/") + "/"
	var paths []string
	for fp := range files {
		if strings.HasPrefix(fp, p) {
			paths = append(paths, fp)
		}
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, fp := range paths {
		fe := files[fp]
		_, _ = fmt.Fprintf(h, "%s:%s:%s\n", strings.TrimPrefix(fp, p), fe.Mode, fe.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func oldHarnessConfigHashes(oldBundle *projectbundle.Bundle, oldFiles map[string]projectbundle.FileEntry) map[string]string {
	res := make(map[string]string)
	if oldBundle == nil || oldBundle.Manifest == nil {
		return res
	}
	for _, hc := range oldBundle.Manifest.HarnessConfigs {
		res[hc.Slug] = dirContentHash(hc.Path, oldFiles)
	}
	return res
}

func newHarnessConfigItems(newPlan *ImportPlan, newFiles map[string]projectbundle.FileEntry) []targetItemInfo {
	out := make([]targetItemInfo, 0, len(newPlan.HarnessConfigs))
	for _, phc := range newPlan.HarnessConfigs {
		out = append(out, targetItemInfo{
			slug:    phc.Entry.Slug,
			appSlug: phc.OriginalSlug,
			hash:    dirContentHash(phc.Entry.Path, newFiles),
		})
	}
	return out
}

func oldTemplateHashes(oldBundle *projectbundle.Bundle, oldFiles map[string]projectbundle.FileEntry) map[string]string {
	res := make(map[string]string)
	if oldBundle == nil || oldBundle.Manifest == nil {
		return res
	}
	for _, t := range oldBundle.Manifest.Templates {
		res[t.Slug] = dirContentHash(t.Path, oldFiles)
	}
	return res
}

func newTemplateItems(newPlan *ImportPlan, newFiles map[string]projectbundle.FileEntry) []targetItemInfo {
	out := make([]targetItemInfo, 0, len(newPlan.Templates))
	for _, pt := range newPlan.Templates {
		out = append(out, targetItemInfo{
			slug:    pt.Entry.Slug,
			appSlug: pt.OriginalSlug,
			hash:    dirContentHash(pt.Entry.Path, newFiles),
		})
	}
	return out
}

func oldSkillHashes(oldBundle *projectbundle.Bundle, oldFiles map[string]projectbundle.FileEntry) map[string]string {
	res := make(map[string]string)
	if oldBundle == nil || oldBundle.Manifest == nil {
		return res
	}
	for _, sk := range oldBundle.Manifest.Skills {
		h := sha256.New()
		for _, v := range sk.Versions {
			_, _ = fmt.Fprintf(h, "%s:%s\n", v.Version, dirContentHash(v.Path, oldFiles))
		}
		res[sk.Slug] = hex.EncodeToString(h.Sum(nil))
	}
	return res
}

func newSkillItems(newPlan *ImportPlan, newFiles map[string]projectbundle.FileEntry) []targetItemInfo {
	out := make([]targetItemInfo, 0, len(newPlan.Skills))
	for _, ps := range newPlan.Skills {
		h := sha256.New()
		for _, v := range ps.Versions {
			_, _ = fmt.Fprintf(h, "%s:%s\n", v.Entry.Version, dirContentHash(v.Entry.Path, newFiles))
		}
		out = append(out, targetItemInfo{
			slug: ps.Entry.Slug,
			hash: hex.EncodeToString(h.Sum(nil)),
		})
	}
	return out
}

func diffSkillInjections(plan *UpgradePlan, oldBundle *projectbundle.Bundle, newPlan *ImportPlan) {
	oldMap := make(map[string]projectbundle.SkillInjectionEntry)
	if oldBundle != nil && oldBundle.Manifest != nil {
		for _, si := range oldBundle.Manifest.SkillInjections {
			oldMap[si.URI] = si
		}
	}
	newMap := make(map[string]projectbundle.SkillInjectionEntry)
	for _, si := range newPlan.SkillInjections {
		newMap[si.URI] = si
	}
	uris := make([]string, 0, len(oldMap)+len(newMap))
	seen := make(map[string]bool)
	for u := range oldMap {
		seen[u] = true
		uris = append(uris, u)
	}
	for u := range newMap {
		if !seen[u] {
			uris = append(uris, u)
		}
	}
	sort.Strings(uris)
	for _, u := range uris {
		o, inOld := oldMap[u]
		n, inNew := newMap[u]
		var op string
		switch {
		case !inOld && inNew:
			op = ItemOpAdd
		case inOld && !inNew:
			op = ItemOpRemove
		case o.As != n.As || o.Optional != n.Optional || o.SortOrder != n.SortOrder:
			op = ItemOpUpdate
		default:
			op = ItemOpUnchanged
		}
		plan.Items = append(plan.Items, ItemChange{
			Kind: "skill-injection",
			Slug: u,
			Op:   op,
		})
	}
}

func diffPreStartHook(
	plan *UpgradePlan,
	oldBundle *projectbundle.Bundle,
	oldFiles map[string]projectbundle.FileEntry,
	newPlan *ImportPlan,
	existingHooks []ExistingRow,
) {
	var oldSlug, oldSHA string
	if oldBundle != nil && oldBundle.Manifest != nil && oldBundle.Manifest.PreStartHook != nil {
		oldSlug = oldBundle.Manifest.PreStartHook.Slug
		if fe, ok := oldFiles[oldBundle.Manifest.PreStartHook.Path]; ok {
			oldSHA = fe.SHA256
		}
	}
	var newSlug, newSHA string
	if newPlan.PreStartHook != nil {
		newSlug = newPlan.PreStartHook.Entry.Slug
		newSHA = newPlan.PreStartHook.SHA256
	}

	// Check if a new app hook collides with a user-owned hook.
	if newSlug != "" {
		for _, h := range existingHooks {
			if h.ManagedBy != "app" && h.Slug == newSlug {
				plan.Conflicts = append(plan.Conflicts, PlanConflict{
					ItemID:  "pre-start-hook/" + newSlug,
					Kind:    "pre-start-hook",
					Slug:    newSlug,
					Reason:  fmt.Sprintf("pre-start hook %q already exists as a user-owned hook in this project", newSlug),
					Options: []string{"rename"},
				})
				break
			}
		}
	}

	switch {
	case oldSlug == "" && newSlug == "":
		return
	case oldSlug == "" && newSlug != "":
		plan.Items = append(plan.Items, ItemChange{Kind: "pre-start-hook", Slug: newSlug, Op: ItemOpAdd})
	case oldSlug != "" && newSlug == "":
		plan.Items = append(plan.Items, ItemChange{Kind: "pre-start-hook", Slug: oldSlug, Op: ItemOpRemove})
	case oldSlug == newSlug && oldSHA == newSHA:
		plan.Items = append(plan.Items, ItemChange{Kind: "pre-start-hook", Slug: newSlug, Op: ItemOpUnchanged})
	default:
		plan.Items = append(plan.Items, ItemChange{Kind: "pre-start-hook", Slug: newSlug, Op: ItemOpUpdate})
	}
}

func mergePortableSettings(
	oldBundle, newBundle *projectbundle.Bundle,
	newPlan *ImportPlan,
	currentSettings map[string]string,
	hubMaxRole string,
	warnings *[]string,
) []SettingMerge {
	oldSettings := make(map[string]string)
	if oldBundle != nil && oldBundle.Manifest != nil {
		for k, v := range oldBundle.Manifest.Settings {
			if _, ok := PortableSettingByAPIKey(k); ok {
				oldSettings[k] = formatSettingValueForKey(k, v)
			}
		}
	}
	newSettings := make(map[string]string)
	// Prefer newPlan.Settings (which already has rename rewrites applied for
	// defaultTemplate / defaultHarnessConfig).
	srcNew := newPlan.Settings
	if srcNew == nil && newBundle != nil && newBundle.Manifest != nil {
		srcNew = newBundle.Manifest.Settings
	}
	for k, v := range srcNew {
		if _, ok := PortableSettingByAPIKey(k); ok {
			newSettings[k] = formatSettingValueForKey(k, v)
		}
	}

	// Collect all keys mentioned in old or new defaults.
	keySet := make(map[string]bool)
	for k := range oldSettings {
		keySet[k] = true
	}
	for k := range newSettings {
		keySet[k] = true
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	merges := make([]SettingMerge, 0, len(keys))
	// First pass: merge each key using the three-way rule.
	mergedByKey := make(map[string]*SettingMerge, len(keys))
	for _, k := range keys {
		oldDef := oldSettings[k]
		newDef := newSettings[k]
		cur := currentSettings[k]

		sm := SettingMerge{
			Key:        k,
			OldDefault: oldDef,
			NewDefault: newDef,
			Current:    cur,
		}
		if cur == oldDef {
			sm.Outcome = MergeOutcomeFollow
			sm.Effective = newDef
		} else {
			sm.Outcome = MergeOutcomeKeepOverride
			sm.Effective = cur
		}
		merges = append(merges, sm)
		mergedByKey[k] = &merges[len(merges)-1]
	}

	// Second pass: re-clamp role keys (design-app.md §4.4.1, D AC-S4).
	effectiveCeiling := hubMaxRole
	if sm, ok := mergedByKey["maxAgentRole"]; ok && sm.Effective != "" {
		if clamped := clampRoleString(sm.Effective, hubMaxRole); clamped != sm.Effective {
			*warnings = append(*warnings, fmt.Sprintf("setting %q value %q was clamped to %q by Hub role ceiling", sm.Key, sm.Effective, clamped))
			sm.Effective = clamped
		}
		effectiveCeiling = minRoleString(effectiveCeiling, sm.Effective)
	} else if curMax := currentSettings["maxAgentRole"]; curMax != "" {
		effectiveCeiling = minRoleString(effectiveCeiling, curMax)
	}
	for _, rk := range []string{"defaultAgentRole", "defaultInstallationAgentRole"} {
		if sm, ok := mergedByKey[rk]; ok && sm.Effective != "" {
			if clamped := clampRoleString(sm.Effective, effectiveCeiling); clamped != sm.Effective {
				*warnings = append(*warnings, fmt.Sprintf("setting %q value %q was clamped to %q by role ceiling", sm.Key, sm.Effective, clamped))
				sm.Effective = clamped
			}
		}
	}

	return merges
}

func mergeEnvVars(
	oldBundle, newBundle *projectbundle.Bundle,
	currentEnvVars map[string]ExistingEnvVar,
) []SettingMerge {
	oldEnv := make(map[string]string)
	if oldBundle != nil && oldBundle.Manifest != nil {
		for _, ev := range oldBundle.Manifest.EnvVars {
			if !ev.Sensitive {
				oldEnv[ev.Key] = ev.Value
			}
		}
	}
	newEnv := make(map[string]string)
	if newBundle != nil && newBundle.Manifest != nil {
		for _, ev := range newBundle.Manifest.EnvVars {
			if !ev.Sensitive {
				newEnv[ev.Key] = ev.Value
			}
		}
	}

	keySet := make(map[string]bool)
	for k := range oldEnv {
		keySet[k] = true
	}
	for k := range newEnv {
		keySet[k] = true
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	merges := make([]SettingMerge, 0, len(keys))
	for _, k := range keys {
		oldDef, inOld := oldEnv[k]
		newDef, inNew := newEnv[k]
		cur, hasCur := currentEnvVars[k]

		sm := SettingMerge{
			Key:        k,
			OldDefault: oldDef,
			NewDefault: newDef,
			Current:    cur.Value,
		}

		switch {
		case !inOld && inNew:
			// Newly added env var in target app.
			if !hasCur {
				sm.Outcome = MergeOutcomeFollow
				sm.Effective = newDef
			} else if cur.ManagedBy == "app" && cur.Value == oldDef {
				sm.Outcome = MergeOutcomeFollow
				sm.Effective = newDef
			} else {
				// User already owns or set a value on this key; preserve it.
				sm.Outcome = MergeOutcomeKeepOverride
				sm.Effective = cur.Value
			}
		case inOld && !inNew:
			// Removed from target app: delete only if app-managed and not overridden.
			if hasCur && cur.ManagedBy == "app" && cur.Value == oldDef {
				sm.Outcome = MergeOutcomeRemove
				sm.Effective = ""
			} else if hasCur {
				sm.Outcome = MergeOutcomeKeepOverride
				sm.Effective = cur.Value
			} else {
				sm.Outcome = MergeOutcomeRemove
				sm.Effective = ""
			}
		default:
			// Present in both old and new.
			if !hasCur || cur.Value == oldDef {
				sm.Outcome = MergeOutcomeFollow
				sm.Effective = newDef
			} else {
				sm.Outcome = MergeOutcomeKeepOverride
				sm.Effective = cur.Value
			}
		}
		merges = append(merges, sm)
	}
	return merges
}

func computeExecutableChanges(
	oldBundle *projectbundle.Bundle,
	oldPlan *ImportPlan,
	oldIdx projectbundle.Index,
	newBundle *projectbundle.Bundle,
	newPlan *ImportPlan,
	newIdx projectbundle.Index,
	newBinaryPaths []string,
) []ExecChange {
	var changes []ExecChange

	// 1. Pre-start hook diff
	var oldHookSHA, oldHookSlug string
	if oldPlan != nil && oldPlan.PreStartHook != nil {
		oldHookSHA = oldPlan.PreStartHook.SHA256
		oldHookSlug = oldPlan.PreStartHook.Entry.Slug
	}
	var newHookSHA, newHookSlug string
	if newPlan != nil && newPlan.PreStartHook != nil {
		newHookSHA = newPlan.PreStartHook.SHA256
		newHookSlug = newPlan.PreStartHook.Entry.Slug
	}
	switch {
	case oldHookSHA == "" && newHookSHA != "":
		changes = append(changes, ExecChange{
			Kind:    "pre_start_hook",
			Target:  newHookSlug,
			Op:      ItemOpAdd,
			Summary: fmt.Sprintf("pre-start hook %q added (sha256:%s)", newHookSlug, shortSHA(newHookSHA)),
		})
	case oldHookSHA != "" && newHookSHA == "":
		changes = append(changes, ExecChange{
			Kind:    "pre_start_hook",
			Target:  oldHookSlug,
			Op:      ItemOpRemove,
			Summary: fmt.Sprintf("pre-start hook %q removed", oldHookSlug),
		})
	case oldHookSHA != newHookSHA:
		changes = append(changes, ExecChange{
			Kind:    "pre_start_hook",
			Target:  newHookSlug,
			Op:      ItemOpUpdate,
			Summary: fmt.Sprintf("pre-start hook %q script changed (%s -> %s)", newHookSlug, shortSHA(oldHookSHA), shortSHA(newHookSHA)),
		})
	}

	// 2. Harness-config, template, and skill executable acknowledgements diff
	oldAll := fileMapByPath(oldIdx.All)
	newAll := fileMapByPath(newIdx.All)
	oldAcks := ackSignatureMap(oldPlan, oldAll)
	newAcks := ackSignatureMap(newPlan, newAll)
	ackKeys := unionSliceKeys(oldAcks, newAcks)
	for _, key := range ackKeys {
		// Skip pre_start_hook and app_executables (handled specifically above/below),
		// and skip plain project env_vars (handled by three-way EnvValues merge,
		// not executable content per design-app.md §4.4.1).
		if strings.HasPrefix(key, "pre_start_hook:") ||
			strings.HasPrefix(key, "app_executables:") ||
			strings.HasPrefix(key, "env_vars:") {
			continue
		}
		oSigs, inOld := oldAcks[key]
		nSigs, inNew := newAcks[key]
		if inOld && inNew && slices.Equal(oSigs, nSigs) {
			continue
		}
		kind := "template"
		if strings.Contains(key, "harness-config/") {
			kind = "harness_config"
		} else if strings.Contains(key, "skill/") {
			kind = "skill"
		}
		op := ItemOpUpdate
		if !inOld {
			op = ItemOpAdd
		} else if !inNew {
			op = ItemOpRemove
		}
		changes = append(changes, ExecChange{
			Kind:    kind,
			Target:  key,
			Op:      op,
			Summary: fmt.Sprintf("%s executable config %s (%s)", kind, op, key),
		})
	}

	// 3. Data-plane bin/ and scripts/ file diff
	binarySet := make(map[string]bool, len(newBinaryPaths))
	for _, bp := range newBinaryPaths {
		binarySet[bp] = true
	}
	oldData := dataPlaneExecFiles(oldIdx.DataPlane)
	newData := dataPlaneExecFiles(newIdx.DataPlane)
	dataKeys := unionFileKeys(oldData, newData)
	for _, p := range dataKeys {
		oFE, inOld := oldData[p]
		nFE, inNew := newData[p]
		kind := "bin"
		if strings.HasPrefix(p, "scripts/") {
			kind = "scripts"
		}
		switch {
		case !inOld && inNew:
			changes = append(changes, ExecChange{
				Kind:      kind,
				Target:    p,
				Op:        ItemOpAdd,
				Summary:   fmt.Sprintf("%s added (%s)", p, shortSHA(nFE.SHA256)),
				HasBinary: binarySet[p],
			})
		case inOld && !inNew:
			changes = append(changes, ExecChange{
				Kind:    kind,
				Target:  p,
				Op:      ItemOpRemove,
				Summary: fmt.Sprintf("%s removed", p),
			})
		case oFE.SHA256 != nFE.SHA256 || oFE.Mode != nFE.Mode:
			changes = append(changes, ExecChange{
				Kind:      kind,
				Target:    p,
				Op:        ItemOpUpdate,
				Summary:   fmt.Sprintf("%s changed (%s -> %s)", p, shortSHA(oFE.SHA256), shortSHA(nFE.SHA256)),
				HasBinary: binarySet[p],
			})
		}
	}

	// 4. New or changed binaries outside bin/ and scripts/ (design §4.4.1).
	sortedBinaries := append([]string(nil), newBinaryPaths...)
	sort.Strings(sortedBinaries)
	for _, bp := range sortedBinaries {
		if strings.HasPrefix(bp, "bin/") || strings.HasPrefix(bp, "scripts/") {
			continue
		}
		oFE, inOld := oldAll[bp]
		nFE, inNew := newAll[bp]
		if !inNew {
			continue
		}
		switch {
		case !inOld:
			changes = append(changes, ExecChange{
				Kind:      "binary",
				Target:    bp,
				Op:        ItemOpAdd,
				Summary:   fmt.Sprintf("new binary %s added (%s)", bp, shortSHA(nFE.SHA256)),
				HasBinary: true,
			})
		case oFE.SHA256 != nFE.SHA256 || oFE.Mode != nFE.Mode:
			changes = append(changes, ExecChange{
				Kind:      "binary",
				Target:    bp,
				Op:        ItemOpUpdate,
				Summary:   fmt.Sprintf("binary %s changed (%s -> %s)", bp, shortSHA(oFE.SHA256), shortSHA(nFE.SHA256)),
				HasBinary: true,
			})
		}
	}

	return changes
}

func ackSignatureMap(p *ImportPlan, filesByPath map[string]projectbundle.FileEntry) map[string][]string {
	m := make(map[string][]string)
	if p == nil {
		return m
	}
	for _, a := range p.Acknowledgements {
		key := a.Kind + ":" + a.ItemID
		sortedFiles := append([]string(nil), a.Files...)
		sort.Strings(sortedFiles)
		fileSigs := make([]string, 0, len(sortedFiles))
		for _, fp := range sortedFiles {
			if fe, ok := filesByPath[fp]; ok {
				fileSigs = append(fileSigs, fmt.Sprintf("%s:%s:%s", fp, fe.Mode, fe.SHA256))
			} else {
				fileSigs = append(fileSigs, fp)
			}
		}
		sig := fmt.Sprintf("%s|%s|%s|%s", a.Title, a.Description, a.SHA256, strings.Join(fileSigs, ","))
		m[key] = append(m[key], sig)
	}
	for k := range m {
		sort.Strings(m[k])
	}
	return m
}

func dataPlaneExecFiles(files []projectbundle.FileEntry) map[string]projectbundle.FileEntry {
	m := make(map[string]projectbundle.FileEntry)
	for _, f := range files {
		if strings.HasPrefix(f.Path, "bin/") || strings.HasPrefix(f.Path, "scripts/") {
			m[f.Path] = f
		}
	}
	return m
}

func unionSliceKeys(a, b map[string][]string) []string {
	set := make(map[string]bool, len(a)+len(b))
	for k := range a {
		set[k] = true
	}
	for k := range b {
		set[k] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func unionFileKeys(a, b map[string]projectbundle.FileEntry) []string {
	set := make(map[string]bool, len(a)+len(b))
	for k := range a {
		set[k] = true
	}
	for k := range b {
		set[k] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func computeNewRequirements(oldBundle *projectbundle.Bundle, newChecklist []ChecklistItem) []ChecklistItem {
	oldKeys := make(map[string]bool)
	if oldBundle != nil && oldBundle.Manifest != nil {
		for _, ev := range oldBundle.Manifest.EnvVars {
			if ev.Sensitive {
				oldKeys["env:"+ev.Key] = true
			}
		}
		for _, sec := range oldBundle.Manifest.RequiredSecrets {
			oldKeys["secret:"+sec.Key] = true
		}
		if oldBundle.Manifest.Requirements != nil {
			for _, p := range oldBundle.Manifest.Requirements.Profiles {
				oldKeys["requirement:profile:"+p] = true
			}
		}
	}
	var out []ChecklistItem
	for _, ci := range newChecklist {
		if !oldKeys[ci.Kind+":"+ci.Key] {
			out = append(out, ci)
		}
	}
	return out
}

// commonSystemBinaries is the advisory set of standard image PATH tool names
// used to warn app authors/operators if bin/ ships a colliding name (design §4.4.1).
var commonSystemBinaries = map[string]bool{
	"sh": true, "bash": true, "git": true, "env": true, "python": true, "python3": true,
	"node": true, "npm": true, "go": true, "curl": true, "wget": true, "tar": true,
	"gzip": true, "ssh": true, "ls": true, "cat": true, "grep": true, "sed": true, "awk": true,
	"scion": true, "sciontool": true,
}

func detectShadowedBinNames(idx projectbundle.Index) []string {
	var shadowed []string
	seen := make(map[string]bool)
	for _, f := range idx.DataPlane {
		if !strings.HasPrefix(f.Path, "bin/") {
			continue
		}
		name := strings.TrimPrefix(f.Path, "bin/")
		if strings.Contains(name, "/") {
			continue
		}
		if commonSystemBinaries[name] && !seen[name] {
			seen[name] = true
			shadowed = append(shadowed, name)
		}
	}
	sort.Strings(shadowed)
	return shadowed
}

func formatSettingValueForKey(key string, v any) string {
	if key == "templateOverrides" && v != nil {
		if parsed, err := templateoverrides.DecodeAny(v); err == nil {
			if encoded, err := templateoverrides.MarshalAnnotation(parsed); err == nil {
				return encoded
			}
		}
	}
	return formatSettingValue(v)
}

func formatSettingValue(v any) string {
	switch tv := v.(type) {
	case nil:
		return ""
	case string:
		return tv
	case bool:
		return strconv.FormatBool(tv)
	case int:
		return strconv.Itoa(tv)
	case int64:
		return strconv.FormatInt(tv, 10)
	case float64:
		if tv == float64(int64(tv)) {
			return strconv.FormatInt(int64(tv), 10)
		}
		return strconv.FormatFloat(tv, 'f', -1, 64)
	case map[string]hubclient.ProjectTemplateOverride:
		encoded, err := templateoverrides.MarshalAnnotation(tv)
		if err != nil {
			return fmt.Sprintf("%v", tv)
		}
		return encoded
	case map[string]any:
		if len(tv) == 0 {
			return ""
		}
		if b, err := json.Marshal(tv); err == nil {
			return string(b)
		}
		return fmt.Sprintf("%v", tv)
	default:
		return fmt.Sprintf("%v", tv)
	}
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

var roleRank = map[string]int{
	"none":     0,
	"readonly": 1,
	"baseline": 2,
	"full":     3,
}

func clampRoleString(val, ceiling string) string {
	cRank, cOK := roleRank[ceiling]
	vRank, vOK := roleRank[val]
	if !cOK || !vOK {
		return val
	}
	if vRank > cRank {
		return ceiling
	}
	return val
}

func minRoleString(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return clampRoleString(b, a)
}
