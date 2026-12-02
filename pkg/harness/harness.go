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
	"io/fs"
	"sort"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
)

func New(harnessName string) api.Harness {
	if harnessName == config.ShellHarnessConfigName {
		return &Shell{}
	}
	if h := newFromEmbedFS(harnessName); h != nil {
		return h
	}
	return &Generic{}
}

func newFromEmbedFS(name string) api.Harness {
	data, err := fs.ReadFile(harnessesEmbed.FS, name+"/config.yaml")
	if err != nil {
		return nil
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil {
		return nil
	}
	config.ApplyAgentPluginsSidecarFS(&entry, harnessesEmbed.FS, name)
	config.ApplyUsageSidecarFS(&entry, harnessesEmbed.FS, name)
	config.ApplyModelAliasThinkingLevelsSidecarFS(&entry, harnessesEmbed.FS, name)
	entry.Harness = name
	return NewDeclarativeGenericHarness(entry)
}

// embeddedReadyConfig returns a copy of the ready block of the embedded
// harnesses/<harnessName>/config.yaml, or nil if the harness has no bundle,
// the bundle does not parse, or it declares no ready block.
func embeddedReadyConfig(harnessName string) *config.HarnessReadyConfig {
	data, err := fs.ReadFile(harnessesEmbed.FS, harnessName+"/config.yaml")
	if err != nil {
		return nil
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil || entry.Ready == nil {
		return nil
	}
	ready := *entry.Ready
	return &ready
}

// DefaultModelAliases returns the built-in model_aliases map declared in the
// embedded harnesses/<name>/config.yaml, or nil if the harness is unknown or
// declares no aliases. This is the source of truth for a harness's size
// aliases (small/medium/large/extra-large) when no project- or hub-stored
// harness config is available to resolve them — e.g. for hub-dispatched
// agents resumed without a local template chain.
func DefaultModelAliases(harnessName string) map[string]string {
	data, err := fs.ReadFile(harnessesEmbed.FS, harnessName+"/config.yaml")
	if err != nil {
		return nil
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil {
		return nil
	}
	// entry is a config.HarnessConfigEntry value (not a pointer), so it can
	// never be nil here; empty or whitespace-only YAML just yields a
	// zero-value entry whose ModelAliases map is nil, which callers already
	// treat as "no aliases".
	return entry.ModelAliases
}

// DefaultModelAliasThinkingLevels returns the built-in per-alias thinking
// levels declared in the embedded
// harnesses/<name>/model-alias-thinking-levels.yaml sidecar, or nil if the
// harness is unknown or declares no alias levels.
func DefaultModelAliasThinkingLevels(harnessName string) map[string]int {
	var entry config.HarnessConfigEntry
	config.ApplyModelAliasThinkingLevelsSidecarFS(&entry, harnessesEmbed.FS, harnessName)
	return entry.ModelAliasThinkingLevels
}

// DefaultModel returns the built-in default model declared in the embedded
// harnesses/<name>/config.yaml, or "" if the harness is unknown or declares no
// default model.
func DefaultModel(harnessName string) string {
	data, err := fs.ReadFile(harnessesEmbed.FS, harnessName+"/config.yaml")
	if err != nil {
		return ""
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil {
		return ""
	}
	return entry.Model
}

// EmbedOnlyHarnesses returns harnesses that use compiled-in Go embeds for
// seeding. All harnesses have migrated to the harnesses/ directory, so this
// returns an empty slice.
func EmbedOnlyHarnesses() []api.Harness {
	return nil
}

// HarnessesFS returns the embedded harnesses/ filesystem.
func HarnessesFS() fs.FS {
	return harnessesEmbed.FS
}

// AllHarnessNames returns the list of harness names from the embedded
// harnesses/ filesystem.
func AllHarnessNames() []string {
	entries, _ := fs.ReadDir(harnessesEmbed.FS, ".")
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Skip directories without config.yaml — they are not harnesses
		// (e.g. gen/ is a code generator, not a harness definition).
		if _, err := fs.Stat(harnessesEmbed.FS, e.Name()+"/config.yaml"); err != nil {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}
