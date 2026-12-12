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
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"gopkg.in/yaml.v3"
)

type HarnessConfigUpgradeOptions struct {
	DryRun         bool
	ActivateScript bool
	Force          bool
	Now            func() time.Time
	HarnessesFS    fs.FS
}

type HarnessConfigUpgradePlan struct {
	Name    string                       `json:"name"`
	Path    string                       `json:"path"`
	Harness string                       `json:"harness"`
	DryRun  bool                         `json:"dry_run"`
	Changed bool                         `json:"changed"`
	Actions []HarnessConfigUpgradeAction `json:"actions,omitempty"`
	Backups []string                     `json:"backups,omitempty"`
}

type HarnessConfigUpgradeAction struct {
	Type   string `json:"type"`
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// ErrHarnessConfigNotBundled is returned by UpgradeHarnessConfig when the
// harness type has no bundled harness-config to upgrade from (neither
// compiled-in embeds nor a harnesses/<type> directory in HarnessesFS).
var ErrHarnessConfigNotBundled = errors.New("harness type has no bundled harness-config")

// hasBundledHarnessConfig reports whether an upgrade source exists for h.
func hasBundledHarnessConfig(h api.Harness, harnessesFS fs.FS) bool {
	if _, basePath := h.GetHarnessEmbedsFS(); basePath != "" {
		return true
	}
	if harnessesFS == nil {
		return false
	}
	_, err := fs.Stat(harnessesFS, h.Name()+"/config.yaml")
	return err == nil
}

// declaredHarnessType returns the harness type declared in the config.yaml at
// dir, falling back to h.Name(). An unknown declared type resolves to the
// generic harness, so h.Name() alone would report "generic" instead of the
// type the user configured.
func declaredHarnessType(dir string, h api.Harness) string {
	if hcDir, err := LoadHarnessConfigDir(dir); err == nil && hcDir.Config.Harness != "" {
		return hcDir.Config.Harness
	}
	return h.Name()
}

func UpgradeHarnessConfig(targetDir string, h api.Harness, opts HarnessConfigUpgradeOptions) (*HarnessConfigUpgradePlan, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}

	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return nil, fmt.Errorf("resolve harness-config path: %w", err)
	}

	plan := &HarnessConfigUpgradePlan{
		Name:    filepath.Base(absTarget),
		Path:    absTarget,
		Harness: h.Name(),
		DryRun:  opts.DryRun,
	}

	// Without a bundled source there is nothing to merge from or reset to;
	// say so rather than returning an empty plan (also under Force, which
	// would otherwise report a reset that never happens).
	if !hasBundledHarnessConfig(h, opts.HarnessesFS) {
		return nil, fmt.Errorf("%w: %q (upgrade applies only to bundled harness types)", ErrHarnessConfigNotBundled, declaredHarnessType(absTarget, h))
	}

	if opts.Force {
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type:   "reset",
			Path:   absTarget,
			Detail: "reset harness-config to embedded defaults",
		})
		plan.Changed = true
		if !opts.DryRun {
			// Try compiled-in embeds first, then fall through to harnesses/ FS.
			if _, basePath := h.GetHarnessEmbedsFS(); basePath != "" {
				if err := SeedHarnessConfig(absTarget, h, true); err != nil {
					return plan, err
				}
			} else if opts.HarnessesFS != nil {
				if err := SeedHarnessConfigFromDir(absTarget, opts.HarnessesFS, h.Name(), true); err != nil {
					return plan, err
				}
			}
		}
		return plan, nil
	}

	// Provisioner scripts are refreshed only when the target is the bundled
	// harness-config itself (its directory name matches the bundled harness).
	// A custom-named config that reuses a bundled harness type (for example
	// "install --name my-claude" with harness: claude) may carry its own
	// provisioner, so its scripts are left alone and only missing files are
	// added.
	refreshScripts := filepath.Base(absTarget) == h.Name()

	embedsFS, basePath := h.GetHarnessEmbedsFS()
	if basePath == "" {
		if opts.HarnessesFS != nil {
			return upgradeFromHarnessesFS(absTarget, plan, h.Name(), refreshScripts, opts)
		}
		return plan, nil
	}

	hcDir, err := scionfs.Open(absTarget, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return nil, fmt.Errorf("open harness-config directory: %w", err)
	}
	defer func() { _ = hcDir.Close() }()

	configDir := h.DefaultConfigDir()
	configPath := filepath.Join(absTarget, "config.yaml")
	defaultConfigData, err := embedsFS.ReadFile(filepath.Join(basePath, "config.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read embedded config.yaml: %w", err)
	}
	currentConfigData, err := hcDir.ReadFile("config.yaml")
	if err != nil {
		return nil, fmt.Errorf("read harness-config config.yaml: %w", err)
	}

	mergedConfigData, changedConfig, fields, err := mergeHarnessConfigYAML(currentConfigData, defaultConfigData)
	if err != nil {
		return nil, err
	}
	for _, field := range fields {
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type:   "merge_config_field",
			Path:   "config.yaml",
			Detail: field,
		})
	}

	if opts.ActivateScript {
		hasScript := fileExists(filepath.Join(absTarget, "provision.py")) || embeddedFileExists(embedsFS, basePath, "provision.py")
		if !hasScript {
			return plan, fmt.Errorf("cannot activate script for %q: no provision.py found in existing or embedded harness-config", plan.Name)
		}
		var activated bool
		mergedConfigData, activated, err = activateContainerScriptProvisioner(mergedConfigData)
		if err != nil {
			return nil, err
		}
		if activated {
			changedConfig = true
			plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
				Type:   "activate_script",
				Path:   "config.yaml",
				Detail: "set provisioner.type to container-script",
			})
		}
	}

	if changedConfig {
		plan.Changed = true
		if !opts.DryRun {
			backupPath, err := backupFile(configPath, opts.Now())
			if err != nil {
				return plan, err
			}
			plan.Backups = append(plan.Backups, backupPath)
			if err := hcDir.WriteFileAtomic("config.yaml", mergedConfigData, 0o644); err != nil {
				return plan, fmt.Errorf("write merged config.yaml: %w", err)
			}
		}
	}

	if err := syncHarnessConfigSupportFiles(plan, absTarget, embedsFS, basePath, configDir, refreshScripts, opts); err != nil {
		return plan, err
	}

	sort.SliceStable(plan.Actions, func(i, j int) bool {
		if plan.Actions[i].Type == plan.Actions[j].Type {
			return plan.Actions[i].Path < plan.Actions[j].Path
		}
		return plan.Actions[i].Type < plan.Actions[j].Type
	})

	return plan, nil
}

// upgradeFromHarnessesFS handles upgrade using the embedded harnesses/ FS as
// the source of truth. Reads config.yaml from the harnesses/ FS to get the
// default configuration, merges missing fields, and adds missing support files.
func upgradeFromHarnessesFS(absTarget string, plan *HarnessConfigUpgradePlan, harnessName string, refreshScripts bool, opts HarnessConfigUpgradeOptions) (*HarnessConfigUpgradePlan, error) {
	sourcePath := harnessName
	configPath := filepath.Join(absTarget, "config.yaml")

	hcDir, err := scionfs.Open(absTarget, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return plan, nil
	}
	defer func() { _ = hcDir.Close() }()

	defaultConfigData, err := fs.ReadFile(opts.HarnessesFS, filepath.ToSlash(filepath.Join(sourcePath, "config.yaml")))
	if err != nil {
		return plan, nil
	}

	currentConfigData, err := hcDir.ReadFile("config.yaml")
	if err != nil {
		return plan, nil
	}

	var defaultEntry HarnessConfigEntry
	if err := yaml.Unmarshal(defaultConfigData, &defaultEntry); err != nil {
		return plan, fmt.Errorf("parse embedded config.yaml: %w", err)
	}
	configDir := defaultEntry.ConfigDir

	mergedConfigData, changedConfig, fields, err := mergeHarnessConfigYAML(currentConfigData, defaultConfigData)
	if err != nil {
		return plan, err
	}
	for _, field := range fields {
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type:   "merge_config_field",
			Path:   "config.yaml",
			Detail: field,
		})
	}

	if opts.ActivateScript {
		hasScript := fileExists(filepath.Join(absTarget, "provision.py")) || embeddedFileExists(opts.HarnessesFS, sourcePath, "provision.py")
		if !hasScript {
			return plan, fmt.Errorf("cannot activate script for %q: no provision.py found", plan.Name)
		}
		var activated bool
		mergedConfigData, activated, err = activateContainerScriptProvisioner(mergedConfigData)
		if err != nil {
			return plan, err
		}
		if activated {
			changedConfig = true
			plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
				Type:   "activate_script",
				Path:   "config.yaml",
				Detail: "set provisioner.type to container-script",
			})
		}
	}

	if changedConfig {
		plan.Changed = true
		if !opts.DryRun {
			backupPath, err := backupFile(configPath, opts.Now())
			if err != nil {
				return plan, err
			}
			plan.Backups = append(plan.Backups, backupPath)
			if err := hcDir.WriteFileAtomic("config.yaml", mergedConfigData, 0o644); err != nil {
				return plan, fmt.Errorf("write merged config.yaml: %w", err)
			}
		}
	}

	subFS, err := fs.Sub(opts.HarnessesFS, sourcePath)
	if err != nil {
		return plan, err
	}
	if err := syncHarnessConfigSupportFiles(plan, absTarget, subFS, ".", configDir, refreshScripts, opts); err != nil {
		return plan, err
	}

	sort.SliceStable(plan.Actions, func(i, j int) bool {
		if plan.Actions[i].Type == plan.Actions[j].Type {
			return plan.Actions[i].Path < plan.Actions[j].Path
		}
		return plan.Actions[i].Type < plan.Actions[j].Type
	})

	return plan, nil
}

func mergeHarnessConfigYAML(currentData, defaultData []byte) ([]byte, bool, []string, error) {
	var current map[string]interface{}
	if err := yaml.Unmarshal(currentData, &current); err != nil {
		return nil, false, nil, fmt.Errorf("parse current config.yaml: %w", err)
	}
	var defaults map[string]interface{}
	if err := yaml.Unmarshal(defaultData, &defaults); err != nil {
		return nil, false, nil, fmt.Errorf("parse embedded config.yaml: %w", err)
	}
	if current == nil {
		current = map[string]interface{}{}
	}

	var fields []string
	changed := mergeMissingMapValues(current, defaults, "", &fields)
	if !changed {
		return currentData, false, nil, nil
	}

	data, err := yaml.Marshal(current)
	if err != nil {
		return nil, false, nil, fmt.Errorf("marshal merged config.yaml: %w", err)
	}
	return data, true, fields, nil
}

func mergeMissingMapValues(dst, src map[string]interface{}, prefix string, fields *[]string) bool {
	changed := false
	keys := make([]string, 0, len(src))
	for k := range src {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		srcVal := src[k]
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}

		dstVal, exists := dst[k]
		if !exists || isEmptyYAMLValue(dstVal) {
			dst[k] = srcVal
			*fields = append(*fields, path)
			changed = true
			continue
		}

		dstMap, dstOK := dstVal.(map[string]interface{})
		srcMap, srcOK := srcVal.(map[string]interface{})
		if dstOK && srcOK {
			if mergeMissingMapValues(dstMap, srcMap, path, fields) {
				changed = true
			}
		}
	}
	return changed
}

func isEmptyYAMLValue(v interface{}) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.String, reflect.Slice, reflect.Map:
		return rv.Len() == 0
	default:
		return false
	}
}

func activateContainerScriptProvisioner(configData []byte) ([]byte, bool, error) {
	var cfg map[string]interface{}
	if err := yaml.Unmarshal(configData, &cfg); err != nil {
		return nil, false, fmt.Errorf("parse merged config.yaml: %w", err)
	}
	if cfg == nil {
		cfg = map[string]interface{}{}
	}
	provisioner, _ := cfg["provisioner"].(map[string]interface{})
	if provisioner == nil {
		provisioner = map[string]interface{}{}
		cfg["provisioner"] = provisioner
	}
	if provisioner["type"] == "container-script" {
		return configData, false, nil
	}
	provisioner["type"] = "container-script"
	if _, ok := provisioner["interface_version"]; !ok {
		provisioner["interface_version"] = 1
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, false, fmt.Errorf("marshal activated config.yaml: %w", err)
	}
	return data, true, nil
}

// syncHarnessConfigSupportFiles adds bundled support files that are missing
// from targetDir and records them in plan. Build-only and test files matched by
// IsHarnessConfigSeedSkipFile are skipped (matching seeding) and left alone if already
// present. When refreshScripts is set, it also refreshes provisioner-owned
// scripts whose content differs from the bundled copy (backing up each one
// first), and applies the 3-way seed manifest check to other bundled files
// (dialect.yaml, home/*) so unmodified or pre-manifest files refresh with a
// backup under .scion-upgrade-backups/ while locally modified files are
// preserved. Symlinks and non-regular files are treated as user-managed and
// skipped.
func syncHarnessConfigSupportFiles(plan *HarnessConfigUpgradePlan, targetDir string, embedsFS fs.FS, basePath, configDir string, refreshScripts bool, opts HarnessConfigUpgradeOptions) error {
	hcDir, err := scionfs.Open(targetDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly, ExplicitMode: true})
	if err != nil {
		return err
	}
	defer func() { _ = hcDir.Close() }()

	var manifest *harnessConfigManifestSession
	if refreshScripts {
		manifest = newHarnessConfigManifestSession(hcDir, targetDir, opts.Now(), false)
	}

	homeDir := filepath.Join(targetDir, "home")
	err = fs.WalkDir(embedsFS, basePath, func(embedPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		relPath, err := filepath.Rel(basePath, embedPath)
		if err != nil {
			return err
		}
		relPath = filepath.ToSlash(relPath)
		if relPath == "config.yaml" || relPath == "scion-agent.yaml" {
			return nil
		}
		if IsHarnessConfigSeedSkipFile(relPath) {
			return nil
		}
		targetPath := mapEmbedFileToHarnessConfigPath(targetDir, homeDir, configDir, relPath)
		if targetPath == "" {
			return nil
		}
		targetRel, err := filepath.Rel(targetDir, targetPath)
		if err != nil {
			return err
		}
		targetRel = filepath.ToSlash(targetRel)

		if refreshScripts && isProvisionerOwnedFile(targetRel) {
			data, err := fs.ReadFile(embedsFS, embedPath)
			if err != nil {
				return err
			}
			return refreshUpgradeProvisionerScript(plan, targetPath, targetRel, data, opts)
		}

		if refreshScripts {
			data, err := fs.ReadFile(embedsFS, embedPath)
			if err != nil {
				return err
			}
			return refreshUpgradeBundledFile(plan, manifest, targetRel, data, opts)
		}

		exists, err := hcDir.Exists(targetRel)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		plan.Changed = true
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type: "add_file",
			Path: targetRel,
		})
		if opts.DryRun {
			return nil
		}
		data, err := fs.ReadFile(embedsFS, embedPath)
		if err != nil {
			return err
		}
		if parentRel := path.Dir(targetRel); parentRel != "." {
			if err := hcDir.MkdirAll(parentRel, 0o755); err != nil {
				return err
			}
		}
		return hcDir.WriteFileAtomic(targetRel, data, 0o644)
	})
	if err != nil {
		return err
	}
	if manifest != nil && !opts.DryRun {
		return manifest.save()
	}
	return nil
}

// refreshUpgradeBundledFile applies the 3-way seed manifest decision table to
// one non-provisioner bundled file (such as dialect.yaml or home/*) during a
// non-force upgrade and records the outcome in plan.
func refreshUpgradeBundledFile(plan *HarnessConfigUpgradePlan, manifest *harnessConfigManifestSession, targetRel string, data []byte, opts HarnessConfigUpgradeOptions) error {
	insp, err := inspectBundledFile(manifest.hcDir, targetRel, data, manifest.state, manifest.initial)
	if err != nil {
		return err
	}

	switch insp.outcome {
	case bundledFileUnchanged:
		manifest.record(targetRel, insp.bundleHash)
		return nil
	case bundledFileCreated:
		plan.Changed = true
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type: "add_file",
			Path: targetRel,
		})
		if opts.DryRun {
			return nil
		}
		if parentRel := path.Dir(targetRel); parentRel != "." {
			if err := manifest.hcDir.MkdirAll(parentRel, 0o755); err != nil {
				return err
			}
		}
		if err := manifest.hcDir.WriteFileAtomic(targetRel, data, 0o644); err != nil {
			return err
		}
		manifest.record(targetRel, insp.bundleHash)
		return nil
	case bundledFileRefreshed, bundledFileColdStartRefreshed:
		plan.Changed = true
		detail := "replace bundled file with updated copy"
		if insp.outcome == bundledFileColdStartRefreshed {
			detail = "replace pre-manifest bundled file with updated copy"
		}
		action := HarnessConfigUpgradeAction{
			Type:   "refresh_file",
			Path:   targetRel,
			Detail: detail,
		}
		if opts.DryRun {
			plan.Actions = append(plan.Actions, action)
			return nil
		}
		backupRel, backupPath, err := backupHarnessConfigFile(manifest.hcDir, manifest.targetDir, targetRel, insp.currentData, manifest.runStamp)
		if err != nil {
			return err
		}
		plan.Backups = append(plan.Backups, backupPath)
		action.Detail += "; backup " + backupRel
		plan.Actions = append(plan.Actions, action)
		if err := manifest.hcDir.WriteFileAtomic(targetRel, data, insp.mode); err != nil {
			return err
		}
		manifest.record(targetRel, insp.bundleHash)
		return nil
	case bundledFileLocalEditPreserved:
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type:   "skip_file",
			Path:   targetRel,
			Detail: "local modifications detected; preserved",
		})
		manifest.record(targetRel, insp.prevHash)
		return nil
	case bundledFileUserCreatedPreserved:
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type:   "skip_file",
			Path:   targetRel,
			Detail: "user-created file not in seed manifest; preserved",
		})
		manifest.omit(targetRel)
		return nil
	case bundledFileCorruptManifestPreserved:
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type:   "skip_file",
			Path:   targetRel,
			Detail: "seed manifest unreadable or corrupt; preserved",
		})
		return nil
	case bundledFileUserManaged:
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type:   "skip_file",
			Path:   targetRel,
			Detail: "file is a symlink or non-regular file; treated as user-managed",
		})
		manifest.omit(targetRel)
		return nil
	}
	return nil
}

// refreshUpgradeProvisionerScript brings one provisioner-owned script in line
// with the bundled data during a non-force upgrade and records the outcome in
// plan.
func refreshUpgradeProvisionerScript(plan *HarnessConfigUpgradePlan, targetPath, targetRel string, data []byte, opts HarnessConfigUpgradeOptions) error {
	result, err := inspectProvisionerScript(targetPath, data)
	if err != nil {
		return err
	}
	switch result {
	case provisionerScriptUnchanged:
		return nil
	case provisionerScriptUserManaged:
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type:   "skip_file",
			Path:   targetRel,
			Detail: "provisioner script is a symlink or non-regular file; treated as user-managed",
		})
		return nil
	case provisionerScriptCreated:
		plan.Changed = true
		plan.Actions = append(plan.Actions, HarnessConfigUpgradeAction{
			Type: "add_file",
			Path: targetRel,
		})
		if opts.DryRun {
			return nil
		}
		parentDir := filepath.Dir(targetPath)
		leaf := filepath.Base(targetPath)
		d, err := openCreateScionDir(parentDir, 0o755, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly, ExplicitMode: true})
		if err != nil {
			return err
		}
		defer func() { _ = d.Close() }()
		mode := fs.FileMode(0o644)
		if info, statErr := d.Lstat(leaf); statErr == nil && info.Mode().IsRegular() {
			mode = info.Mode().Perm()
		}
		return d.WriteFileAtomic(leaf, data, mode)
	}

	// provisionerScriptReplaced
	plan.Changed = true
	action := HarnessConfigUpgradeAction{
		Type:   "refresh_file",
		Path:   targetRel,
		Detail: "replace provisioner script with bundled copy",
	}
	if opts.DryRun {
		plan.Actions = append(plan.Actions, action)
		return nil
	}
	backupPath, err := backupFile(targetPath, opts.Now())
	if err != nil {
		return err
	}
	plan.Backups = append(plan.Backups, backupPath)
	action.Detail += "; backup " + filepath.Base(backupPath)
	plan.Actions = append(plan.Actions, action)
	parentDir := filepath.Dir(targetPath)
	leaf := filepath.Base(targetPath)
	d, err := scionfs.Open(parentDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly, ExplicitMode: true})
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	mode := fs.FileMode(0o644)
	if info, statErr := d.Lstat(leaf); statErr == nil && info.Mode().IsRegular() {
		mode = info.Mode().Perm()
	}
	return d.WriteFileAtomic(leaf, data, mode)
}

func backupFile(targetPath string, now time.Time) (string, error) {
	parentDir := filepath.Dir(targetPath)
	leaf := filepath.Base(targetPath)
	d, err := scionfs.Open(parentDir, scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return "", fmt.Errorf("open parent for backup: %w", err)
	}
	defer func() { _ = d.Close() }()

	data, err := d.ReadFile(leaf)
	if err != nil {
		return "", fmt.Errorf("read file for backup: %w", err)
	}
	backupLeaf := fmt.Sprintf("%s.bak.%s", leaf, now.UTC().Format("20060102T150405Z"))
	if err := d.WriteFileAtomic(backupLeaf, data, 0o644); err != nil {
		return "", fmt.Errorf("write backup %s: %w", filepath.Join(parentDir, backupLeaf), err)
	}
	return filepath.Join(parentDir, backupLeaf), nil
}

func embeddedFileExists(fsys fs.FS, basePath, relPath string) bool {
	_, err := fs.Stat(fsys, filepath.ToSlash(filepath.Join(basePath, relPath)))
	return err == nil
}

func fileExists(targetPath string) bool {
	d, err := scionfs.Open(filepath.Dir(targetPath), scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return false
	}
	defer func() { _ = d.Close() }()
	ok, err := d.Exists(filepath.Base(targetPath))
	return err == nil && ok
}

func SummarizeHarnessConfigUpgradePlan(plan *HarnessConfigUpgradePlan) string {
	if plan == nil {
		return ""
	}
	if len(plan.Actions) == 0 {
		return fmt.Sprintf("%s: already up to date", plan.Name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d action(s)", plan.Name, len(plan.Actions))
	for _, action := range plan.Actions {
		if action.Detail != "" {
			fmt.Fprintf(&b, "\n  - %s %s (%s)", action.Type, action.Path, action.Detail)
		} else {
			fmt.Fprintf(&b, "\n  - %s %s", action.Type, action.Path)
		}
	}
	return b.String()
}
