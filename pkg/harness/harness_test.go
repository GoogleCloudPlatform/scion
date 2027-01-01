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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew_EmbedFSHarnesses(t *testing.T) {
	h := New("claude")
	assert.Equal(t, "claude", h.Name())

	h = New("gemini-cli")
	assert.Equal(t, "gemini-cli", h.Name())
}

func TestNew_UnknownFallsToGeneric(t *testing.T) {
	h := New("unknown-harness")
	assert.Equal(t, "generic", h.Name())
}

func TestLookup_KnownAndUnknown(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantName string
		wantOK   bool
	}{
		{name: "embedded claude", input: "claude", wantName: "claude", wantOK: true},
		{name: "embedded gemini-cli", input: "gemini-cli", wantName: "gemini-cli", wantOK: true},
		{name: "legacy alias gemini", input: "gemini", wantName: "gemini-cli", wantOK: true},
		{name: "mixed case", input: "Claude", wantName: "claude", wantOK: true},
		{name: "builtin generic", input: "generic", wantName: "generic", wantOK: true},
		{name: "builtin shell", input: config.ShellHarnessConfigName, wantName: config.ShellHarnessConfigName, wantOK: true},
		{name: "unknown custom config name", input: "my-custom-claude-config", wantName: "generic", wantOK: false},
		{name: "empty name", input: "", wantName: "generic", wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, ok := Lookup(tc.input)
			require.NotNil(t, h)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantName, h.Name())
		})
	}
}

func TestEmbedOnlyHarnesses_ReturnsEmpty(t *testing.T) {
	all := EmbedOnlyHarnesses()
	assert.Empty(t, all)
}

// TestDefaultModelAliases_KnownHarnessReturnsBuiltInTable is a regression
// test for the ptone/scion#1869 fallback: the built-in alias table read from
// the embedded harnesses/claude/config.yaml must be non-empty and contain
// the "large" size alias, since resume/restart paths depend on it when no
// project- or hub-stored harness-config carries model_aliases.
func TestDefaultModelAliases_KnownHarnessReturnsBuiltInTable(t *testing.T) {
	aliases := DefaultModelAliases("claude")
	assert.NotEmpty(t, aliases)
	assert.Contains(t, aliases, "large")
	// Each alias must resolve to a concrete model. Model strings are not
	// pinned here because they are bumped intentionally in config.yaml.
	for alias, model := range aliases {
		assert.NotEmpty(t, model, "alias %q", alias)
		assert.NotEqual(t, alias, model, "alias %q resolves to itself", alias)
		// A model that is itself an alias key would make resolution
		// transitive or circular; aliases must map to concrete models.
		assert.NotContains(t, aliases, model,
			"alias %q resolves to another alias %q", alias, model)
	}
}

func TestClaudeDefaultModelAliases_SonnetAndOpus56(t *testing.T) {
	aliases := DefaultModelAliases("claude")
	assert.Equal(t, "claude-sonnet-5-6", aliases["medium"])
	assert.Equal(t, "claude-opus-5-6", aliases["large"])
	assert.Equal(t, "claude-sonnet-5-6", config.ResolveModelAlias("auto", aliases))
	assert.Equal(t, "claude-sonnet-5-6", config.ResolveModelAlias("medium", aliases))
	assert.Equal(t, "claude-opus-5-6", config.ResolveModelAlias("large", aliases))
}

// TestGeminiCLIDefaultModel_ResolvesThroughAliases guards ptone/scion#2674:
// the embedded gemini-cli config.yaml declares "auto" as the default model and
// maps it to native "auto" in model_aliases so Gemini CLI's built-in automatic
// model router runs without an image-pinned model.
func TestGeminiCLIDefaultModel_ResolvesThroughAliases(t *testing.T) {
	data, err := fs.ReadFile(HarnessesFS(), "gemini-cli/config.yaml")
	require.NoError(t, err)
	entry, err := config.ParseHarnessConfigYAML(data)
	require.NoError(t, err)
	assert.Equal(t, "auto", entry.Model)
	resolved := config.ResolveModelAlias(entry.Model, entry.ModelAliases)
	assert.Equal(t, "auto", resolved)
	assert.Equal(t, "auto", entry.ModelAliases["auto"])
}

// TestCopilotDefaultModel_ResolvesToNativeAuto ensures the embedded copilot
// config.yaml declares "auto" and explicitly maps auto -> auto so the broker
// passes --model auto (omitting --model defaults to static claude-sonnet-5.5).
func TestCopilotDefaultModel_ResolvesToNativeAuto(t *testing.T) {
	data, err := fs.ReadFile(HarnessesFS(), "copilot/config.yaml")
	require.NoError(t, err)
	entry, err := config.ParseHarnessConfigYAML(data)
	require.NoError(t, err)
	assert.Equal(t, "auto", entry.Model)
	assert.Equal(t, "auto", entry.ModelAliases["auto"])
	assert.Equal(t, "auto", config.ResolveModelAlias(entry.Model, entry.ModelAliases))
}

// TestAntigravityDefaultModelAlias_ResolvesToConcreteModel guards ptone/scion#9153
// and ptone/scion#9679: the embedded antigravity config.yaml declares "auto"
// which falls back through model_aliases["medium"] to a concrete, non-empty
// model ID so the broker passes --model <concrete> on argv.
func TestAntigravityDefaultModelAlias_ResolvesToConcreteModel(t *testing.T) {
	data, err := fs.ReadFile(HarnessesFS(), "antigravity/config.yaml")
	require.NoError(t, err)
	entry, err := config.ParseHarnessConfigYAML(data)
	require.NoError(t, err)
	assert.Equal(t, "auto", entry.Model)
	resolved := config.ResolveModelAlias(entry.Model, entry.ModelAliases)
	medium := entry.ModelAliases["medium"]
	assert.Equal(t, medium, resolved)
	assert.NotEmpty(t, medium)
	assert.NotEqual(t, "medium", medium)
	assert.NotContains(t, entry.ModelAliases, medium,
		"medium alias %q must map to a concrete model, not another alias", medium)
}

// TestAllEmbeddedHarnessesDefaultToAuto checks that every embedded harness
// config defaults to "auto", with gemini-cli and copilot using native "auto"
// routing and all other harnesses falling back to their medium model.
func TestAllEmbeddedHarnessesDefaultToAuto(t *testing.T) {
	nativeAuto := map[string]bool{"gemini-cli": true, "copilot": true}
	for _, name := range AllHarnessNames() {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, "auto", DefaultModel(name))
			aliases := DefaultModelAliases(name)
			require.NotEmpty(t, aliases)
			resolved := config.ResolveModelAlias("auto", aliases)
			if nativeAuto[name] {
				assert.Equal(t, "auto", resolved)
			} else {
				assert.NotContains(t, aliases, "auto")
				assert.Equal(t, aliases["medium"], resolved)
				assert.NotEmpty(t, resolved)
			}
		})
	}
}

// TestOpenCodeDefaultModelAliases_UseProviderModelForm guards ptone/scion#2706:
// opencode 1.x parses model IDs as provider/model, so every bundled size alias
// in harnesses/opencode/config.yaml must carry a non-empty provider and model.
func TestOpenCodeDefaultModelAliases_UseProviderModelForm(t *testing.T) {
	aliases := DefaultModelAliases("opencode")
	require.NotEmpty(t, aliases)
	for _, tier := range []string{"small", "medium", "large", "extra-large"} {
		model, ok := aliases[tier]
		require.True(t, ok, "missing opencode alias %q", tier)
		provider, id, hasSlash := strings.Cut(model, "/")
		assert.True(t, hasSlash, "opencode alias %q = %q must be in provider/model form", tier, model)
		assert.NotEmpty(t, provider, "opencode alias %q = %q has empty provider", tier, model)
		assert.NotEmpty(t, id, "opencode alias %q = %q has empty model ID", tier, model)
	}
}

// TestDefaultModelAliases_UnknownOrEmptyHarnessReturnsNil is the "nil/empty
// config" guard test for harness.go's DefaultModelAliases: a harness name
// with no embedded config.yaml (fs.ReadFile error) and one whose name is
// empty must both resolve to a nil map rather than panicking, exercising the
// same code path the gemini review on GoogleCloudPlatform/scion#1891 flagged
// for a defensive nil check around the parsed YAML entry.
func TestDefaultModelAliases_UnknownOrEmptyHarnessReturnsNil(t *testing.T) {
	assert.Nil(t, DefaultModelAliases("unknown-harness"))
	assert.Nil(t, DefaultModelAliases(""))
}

func TestAllHarnessNames_IncludesAll(t *testing.T) {
	names := AllHarnessNames()
	assert.Contains(t, names, "claude")
	assert.Contains(t, names, "gemini-cli")
	assert.Contains(t, names, "codex")
	assert.Contains(t, names, "opencode")
	assert.Contains(t, names, "antigravity")
	assert.Contains(t, names, "copilot")
	assert.Contains(t, names, "hermes")
}

// TestAllHarnessNames_MatchesDisk asserts that AllHarnessNames() (derived from
// the hand-maintained //go:embed directive in harnesses/embed.go) matches the
// real harnesses/ directory on disk. If a new harness directory is added under
// harnesses/ but not listed in the embed directive, this test fails and names
// the missing entry — making the embed line self-policing.
func TestAllHarnessNames_MatchesDisk(t *testing.T) {
	root, err := util.RepoRoot()
	if err != nil {
		t.Skipf("skipping: could not locate repo root: %v", err)
	}

	harnessesDir := filepath.Join(root, "harnesses")

	entries, err := os.ReadDir(harnessesDir)
	if err != nil {
		t.Fatalf("failed to read harnesses/ directory: %v", err)
	}

	// Collect directories that contain a config.yaml — these are real harness
	// bundles. Directories without config.yaml (e.g. gen/) are not harnesses.
	var diskNames []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		configPath := filepath.Join(harnessesDir, e.Name(), "config.yaml")
		if _, err := os.Stat(configPath); err == nil {
			diskNames = append(diskNames, e.Name())
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected error checking %s: %v", configPath, err)
		}
	}
	sort.Strings(diskNames)

	embedNames := AllHarnessNames()

	// Check for harnesses on disk but missing from the embed.
	for _, name := range diskNames {
		assert.Contains(t, embedNames, name,
			"harness %q exists on disk (harnesses/%s/config.yaml) but is missing from "+
				"AllHarnessNames(); add it to the //go:embed directive in harnesses/embed.go", name, name)
	}

	// Check for harnesses in the embed but missing from disk.
	for _, name := range embedNames {
		assert.Contains(t, diskNames, name,
			"harness %q is in AllHarnessNames() (via embed) but has no directory with "+
				"config.yaml under harnesses/", name)
	}
}
