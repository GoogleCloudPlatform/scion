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

package harness

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// ResolveOptions selects how a harness is constructed.
//
// Production callers that already know the resolved harness-config name should
// pass it as Name. The resolver looks up the harness-config directory through
// the same precedence used by config.FindHarnessConfigDir (template, project,
// global) and merges any settings overrides via VersionedSettings.
//
// Legacy callers without harness-config context can use the harness.New shim.
type ResolveOptions struct {
	Name          string                    // harness-config name (e.g. "claude")
	ProjectPath   string                    // optional project path for resolution
	TemplatePaths []string                  // optional template dirs (highest priority)
	ProfileName   string                    // active profile (for settings overlay)
	Settings      *config.VersionedSettings // optional settings overlay
	ConfigDirPath string                    // explicit harness-config dir (Hub-hydrated path); takes priority over name-based lookup
}

// ResolvedHarness is the result of harness.Resolve. The selected
// implementation is captured in Implementation so callers and tests can
// distinguish the four supported paths.
type ResolvedHarness struct {
	Harness        api.Harness
	ConfigName     string
	ConfigDir      *config.HarnessConfigDir
	Config         config.HarnessConfigEntry
	Implementation string // container-script | generic
}

// Resolve constructs an api.Harness using the priority order from the design:
//
//  1. Container-script harness (provisioner block present)
//  2. Declarative generic harness (config.yaml only)
//
// For (1) the resolved harness-config dir must exist and contain provision.py.
// For (2) the harness-config dir is optional.
func Resolve(_ context.Context, opts ResolveOptions) (*ResolvedHarness, error) {
	if opts.Name == "" {
		return nil, fmt.Errorf("harness.Resolve requires a name")
	}

	hcDir, hcErr := config.ResolveHarnessConfigDir(opts.ConfigDirPath, opts.Name, opts.ProjectPath, opts.TemplatePaths...)

	// The reserved built-in "shell" harness config always resolves to Shell,
	// regardless of settings overlays or on-disk directories (ptone/scion#8812).
	if opts.Name == config.ShellHarnessConfigName {
		builtin := config.BuiltinShellHarnessConfigDir()
		entry := builtin.Config
		if hcDir != nil {
			entry = hcDir.Config
		}
		return &ResolvedHarness{
			Harness:        &Shell{},
			ConfigName:     opts.Name,
			ConfigDir:      hcDir,
			Config:         entry,
			Implementation: config.ShellHarnessConfigName,
		}, nil
	}

	declared := declaredConfig(opts.Name, hcDir, opts.Settings, opts.ProfileName)
	entry := withBundleReady(declared)
	// config.yaml's agent-home path fields are checked when it is parsed;
	// the merged entry (settings overlay applied) is checked again here so
	// a future overlay field cannot bypass that check.
	if err := config.ValidateHarnessHomePaths(entry); err != nil {
		return nil, fmt.Errorf("harness-config %q: %w", opts.Name, err)
	}
	// Only the reserved built-in "shell" config may resolve to the Shell
	// harness (ptone/scion#8812 §3.2): a non-reserved config declaring
	// harness: shell would bypass Hub-side shell-agent protections.
	if entry.Harness == config.ShellHarnessConfigName {
		return nil, fmt.Errorf("harness-config %q: harness %q is reserved for the built-in %q harness config",
			opts.Name, config.ShellHarnessConfigName, config.ShellHarnessConfigName)
	}

	// 1. Container-script harness (provisioner block present)
	if entry.Provisioner != nil {
		// A provisioner that cannot run (legacy "builtin", or no command)
		// would yield an agent without the provisioner's output; fail
		// resolution instead (ptone/scion#611).
		if ue := CheckProvisionerUsable(opts.Name, hcDir, entry); ue != nil {
			return nil, ue
		}
		if hcDir == nil || hcDir.Path == "" {
			return nil, fmt.Errorf("container-script harness %q requires an on-disk harness-config directory: %w", opts.Name, hcErr)
		}
		h, err := NewContainerScriptHarness(hcDir.Path, entry)
		if err != nil {
			return nil, err
		}
		return &ResolvedHarness{
			Harness:        h,
			ConfigName:     opts.Name,
			ConfigDir:      hcDir,
			Config:         entry,
			Implementation: "container-script",
		}, nil
	}

	if entry.Harness == "opencode" || entry.Harness == "codex" {
		if hcDir == nil {
			slog.Warn("harness is not installed; run: scion harness-config install harnesses/"+entry.Harness, "harness", entry.Harness)
		} else if entry.Provisioner == nil {
			hint := "run: scion harness-config install harnesses/" + entry.Harness
			slog.Warn("harness config has no provisioner; "+hint,
				"harness", entry.Harness, "config_dir", hcDir.Path)
		}
	}

	isBuiltin := hcDir != nil && hcDir.Source == config.HarnessConfigSourceBuiltin

	// 2. Declarative generic. If config.yaml has declarative metadata
	// (command/env_template/capabilities/ready/delivery), use the
	// declarative wrapper so callers get those fields. Otherwise fall back
	// to the legacy Generic. The check reads the declared entry: a ready
	// block filled in from the built-in bundle is not declared metadata.
	if hasDeclarativeMetadata(declared) {
		d := NewDeclarativeGenericHarness(entry)
		d.builtin = isBuiltin
		return &ResolvedHarness{
			Harness:        d,
			ConfigName:     opts.Name,
			ConfigDir:      hcDir,
			Config:         entry,
			Implementation: "generic",
		}, nil
	}

	// The plain Generic harness still carries the entry's ready spec (which
	// withBundleReady fills from the built-in bundle when the entry has no
	// block), so a built-in harness type keeps its readiness here too.
	ready := entry.ResolvedReady()
	return &ResolvedHarness{
		Harness:        &Generic{ready: &ready, builtin: isBuiltin},
		ConfigName:     opts.Name,
		ConfigDir:      hcDir,
		Config:         entry,
		Implementation: "generic",
	}, nil
}

// GenericSkillsDir is the skills directory of the generic harnesses
// (Generic, and DeclarativeGenericHarness when its entry names none).
const GenericSkillsDir = ".scion/skills"

// SkillsDirForEntry returns the skills directory of the harness Resolve
// builds from the effective harness-config entry, without constructing a
// harness. Resolve owns the rule; this function states it once so callers
// that only hold an entry (such as pkg/agent's harness-config switch) do not
// re-implement it:
//
//   - the reserved built-in "shell" harness has no skills directory ("");
//   - a provisioner block selects the container-script harness, which uses
//     entry.SkillsDir as is (possibly empty);
//   - otherwise a non-empty entry.SkillsDir selects the declarative generic
//     harness, which uses it;
//   - otherwise the generic harnesses use GenericSkillsDir.
//
// It does not check that the provisioner is usable: an entry whose
// provisioner Resolve would reject still yields entry.SkillsDir.
func SkillsDirForEntry(entry config.HarnessConfigEntry) string {
	if entry.Harness == config.ShellHarnessConfigName {
		return ""
	}
	if entry.Provisioner != nil || entry.SkillsDir != "" {
		return entry.SkillsDir
	}
	return GenericSkillsDir
}

// EffectiveConfig returns the harness-config entry a harness named name
// runs with: hcDir's config.yaml (or a bare entry when hcDir is nil) with the
// settings overlay for profile applied, and Harness defaulted to name. Resolve
// builds harnesses from this entry, and pkg/agent evaluates harness-config
// policy against it.
func EffectiveConfig(name string, hcDir *config.HarnessConfigDir, settings *config.VersionedSettings, profile string) config.HarnessConfigEntry {
	return withBundleReady(declaredConfig(name, hcDir, settings, profile))
}

// declaredConfig returns the entry EffectiveConfig starts from: hcDir's
// config.yaml (or a bare entry when hcDir is nil) with the settings overlay
// for profile applied and Harness defaulted to name, before any ready block
// is taken from the built-in bundle.
func declaredConfig(name string, hcDir *config.HarnessConfigDir, settings *config.VersionedSettings, profile string) config.HarnessConfigEntry {
	entry := config.HarnessConfigEntry{Harness: name}
	if hcDir != nil {
		entry = hcDir.Config
	}

	// Settings overlay: profile-level overrides on top of the dir entry.
	if settings != nil {
		settingsEntry, _ := settings.ResolveHarnessConfig(profile, name)
		entry = mergeHarnessConfigEntries(entry, settingsEntry)
	}

	if entry.Harness == "" {
		entry.Harness = name
	}
	config.ApplyHarnessAuthTypeDefaults(&entry)
	return entry
}

// withBundleReady returns entry with its ready block filled in from the
// built-in bundle when it has none.
func withBundleReady(entry config.HarnessConfigEntry) config.HarnessConfigEntry {
	// A harness-config written before the ready block existed has none.
	// Take the built-in bundle's block for the same harness, so the config
	// keeps the readiness it had when readiness was keyed on the harness
	// name. An explicit block, from the dir or an overlay, always wins; a
	// harness with no built-in bundle keeps the delay default.
	if entry.Ready == nil {
		entry.Ready = embeddedReadyConfig(entry.Harness)
	}
	return entry
}

// mergeHarnessConfigEntries overlays settings overrides on top of the
// harness-config dir entry. Only the fields the settings layer is expected to
// override are merged here; all other declarative metadata flows from the dir.
func mergeHarnessConfigEntries(base, overlay config.HarnessConfigEntry) config.HarnessConfigEntry {
	if overlay.Harness != "" {
		base.Harness = overlay.Harness
	}
	if overlay.Image != "" {
		base.Image = overlay.Image
	}
	if overlay.User != "" {
		base.User = overlay.User
	}
	if overlay.Model != "" {
		base.Model = overlay.Model
	}
	if overlay.TaskFlag != "" {
		base.TaskFlag = overlay.TaskFlag
	}
	if len(overlay.Args) > 0 {
		base.Args = overlay.Args
	}
	if overlay.Env != nil {
		if base.Env == nil {
			base.Env = map[string]string{}
		}
		for k, v := range overlay.Env {
			base.Env[k] = v
		}
	}
	if len(overlay.Volumes) > 0 {
		base.Volumes = append(base.Volumes, overlay.Volumes...)
	}
	if overlay.AuthSelectedType != "" {
		base.AuthSelectedType = overlay.AuthSelectedType
	}
	if len(overlay.Secrets) > 0 {
		base.Secrets = overlay.Secrets
	}
	// Ready and delivery are replaced as whole blocks, never merged field
	// by field: a half-merged readiness or delivery rule is confusing.
	if overlay.Ready != nil {
		base.Ready = overlay.Ready
	}
	if overlay.Delivery != nil {
		base.Delivery = overlay.Delivery
	}
	return base
}

func hasDeclarativeMetadata(entry config.HarnessConfigEntry) bool {
	if entry.Command != nil && len(entry.Command.Base) > 0 {
		return true
	}
	if entry.Capabilities != nil {
		return true
	}
	if len(entry.EnvTemplate) > 0 {
		return true
	}
	if entry.ConfigDir != "" || entry.SkillsDir != "" {
		return true
	}
	if entry.Ready != nil || entry.Delivery != nil {
		return true
	}
	return false
}
