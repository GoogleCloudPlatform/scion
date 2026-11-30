/*
Copyright 2026 The Scion Authors.
*/

package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mergeKeyWithSequenceKeyYAML is a mapping with a "<<" merge key next to a
// non-scalar mapping key. The YAML decoder panics on it when decoding into
// a map.
const mergeKeyWithSequenceKeyYAML = "<<: {}\n? [a]\n: c\n"

func TestUnmarshalSettingsYAML_DecoderPanicIsError(t *testing.T) {
	var out map[string]interface{}
	var err error
	require.NotPanics(t, func() { err = unmarshalSettingsYAML([]byte(mergeKeyWithSequenceKeyYAML), &out) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid YAML")
	assert.NotContains(t, err.Error(), "goroutine", "the error must not carry a stack")
}

// writeMergeKeySettings writes a v1 settings file containing the merge-key
// shape under a temp HOME and returns the project .scion dir.
func writeMergeKeySettings(t *testing.T, global bool) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	projectDir := filepath.Join(home, "project", ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	dir := projectDir
	if global {
		dir = globalDir
	}
	content := "schema_version: \"1\"\n" + mergeKeyWithSequenceKeyYAML
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o644))
	return projectDir
}

func TestLoadSingleFileVersioned_MergeKeyPanicIsParseError(t *testing.T) {
	projectDir := writeMergeKeySettings(t, false)
	var err error
	require.NotPanics(t, func() { _, err = LoadSingleFileVersioned(projectDir) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse YAML settings at")
}

func TestUpdateVersionedSetting_MergeKeyPanicIsParseError(t *testing.T) {
	projectDir := writeMergeKeySettings(t, false)
	before, err := os.ReadFile(filepath.Join(projectDir, "settings.yaml"))
	require.NoError(t, err)
	require.NotPanics(t, func() { err = UpdateVersionedSetting(projectDir, "default_template", "x") })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse YAML settings at")
	after, err := os.ReadFile(filepath.Join(projectDir, "settings.yaml"))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "a file that does not parse is not rewritten")
}

// The layered loader reads files through the koanf parser, which reports
// this shape as an error; this pins that it never panics.
func TestLoadVersionedSettings_MergeKeyPanicIsError(t *testing.T) {
	for _, global := range []bool{false, true} {
		name := "project"
		if global {
			name = "global"
		}
		t.Run(name, func(t *testing.T) {
			projectDir := writeMergeKeySettings(t, global)
			var err error
			require.NotPanics(t, func() { _, err = LoadVersionedSettings(projectDir) })
			require.Error(t, err)
		})
	}
}

func TestDetectSettingsFormat_MergeKeyPanicIsUnparseable(t *testing.T) {
	data := []byte("schema_version: \"1\"\n" + mergeKeyWithSequenceKeyYAML)
	var version string
	var isLegacy bool
	require.NotPanics(t, func() { version, isLegacy = DetectSettingsFormat(data) })
	assert.Equal(t, "", version)
	assert.False(t, isLegacy)
}

func TestValidateSettings_MergeKeyPanicIsError(t *testing.T) {
	data := []byte("schema_version: \"1\"\n" + mergeKeyWithSequenceKeyYAML)
	var err error
	require.NotPanics(t, func() { _, err = ValidateSettings(data, "1") })
	require.Error(t, err)
}

func TestUpdateSettingGlobal_MergeKeyPanicIsError(t *testing.T) {
	writeMergeKeySettings(t, true)
	var err error
	require.NotPanics(t, func() { err = UpdateSetting("", "default_template", "x", true) })
	require.Error(t, err)
}

func TestMigrateSettingsFile_MergeKeyPanicIsError(t *testing.T) {
	projectDir := writeMergeKeySettings(t, false)
	var err error
	require.NotPanics(t, func() { _, err = MigrateSettingsFile(projectDir, true) })
	require.Error(t, err)
}

func TestValidateHarnessConfig_MergeKeyPanicIsError(t *testing.T) {
	data := []byte("harness: claude\n" + mergeKeyWithSequenceKeyYAML)
	var err error
	require.NotPanics(t, func() { _, err = ValidateHarnessConfig(data) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse harness config")
}

// TestNoBareSettingsYAMLUnmarshal guards against adding bare gopkg.in/yaml.v3
// Unmarshal calls on user-edited settings content in pkg/config. yaml.v3 can
// panic on malformed merge keys; settings readers must use
// unmarshalSettingsYAML instead (ptone/scion#6029).
func TestNoBareSettingsYAMLUnmarshal(t *testing.T) {
	// Explicit exemptions for non-settings files, embedded/re-marshaled YAML,
	// and yaml.Node parses (which do not expand merge keys into Go maps).
	allowed := map[string]string{
		"settings_yaml_safe.go:unmarshalSettingsYAML":                  "panic-safe wrapper itself",
		"agent_plugins_sidecar.go:ParseAgentPluginsSidecar":            "non-settings sidecar file",
		"cli_context.go:parseCLIContext":                               "non-settings CLI context into yaml.Node",
		"harness_config.go:ParseHarnessConfigYAML":                     "non-settings harness config.yaml",
		"harness_config.go:SeedHarnessConfigFromDir":                   "non-settings harness config.yaml",
		"harness_config.go:parseValidatedHarnessConfig":                "non-settings harness config.yaml",
		"harness_config_upgrade.go:activateContainerScriptProvisioner": "non-settings harness config.yaml",
		"harness_config_upgrade.go:mergeHarnessConfigYAML":             "non-settings harness config.yaml",
		"harness_config_upgrade.go:upgradeFromHarnessesFS":             "embedded default harness config.yaml",
		"hub_config.go:applyTopLevelSettingsSections":                  "re-marshaled telemetry section",
		"hub_config.go:decodeTopLevelSection":                          "re-marshaled top-level section",
		"hub_config.go:embeddedAgentDefaultsKoanfMap":                  "embedded default settings",
		"init.go:getDefaultSettingsDataForRuntime":                     "embedded default settings",
		"init.go:writeProjectSettings":                                 "embedded default settings",
		"legacy_grove_migration.go:parseLegacyKeyActions":              "parses into yaml.Node",
		"no_auth_env_sidecar.go:applyNoAuthEnvSidecar":                 "non-settings sidecar file",
		"project_marker.go:ReadProjectMarker":                          "non-settings project marker file",
		"settings_overlay_retain.go:defaultBuiltinCatalog":             "embedded default settings",
		"settings_path_edit.go:SettingsFileEffective":                  "re-marshaled server block",
		"settings_v1.go:spliceVersionedSettingEdit":                    "parses into yaml.Node",
		"settings_view.go:convertLegacySettingsLayer":                  "re-marshaled adapted legacy settings",
		"state.go:LoadProjectState":                                    "non-settings state.yaml",
		"templates.go:unmarshalYAMLNormalized":                         "non-settings template into yaml.Node",
		"usage_sidecar.go:ParseUsageSidecar":                           "non-settings sidecar file",
		"yaml_node_edit.go:parseYAMLMappingDocument":                   "parses into yaml.Node",
		"yaml_node_edit.go:yamlDecodesTo":                              "internal comparison of edited YAML",
	}

	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	fset := token.NewFileSet()
	seen := make(map[string]bool)

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)

		yamlIdents := make(map[string]bool)
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil || path != "gopkg.in/yaml.v3" {
				continue
			}
			ident := "yaml"
			if imp.Name != nil {
				ident = imp.Name.Name
			}
			yamlIdents[ident] = true
		}
		if len(yamlIdents) == 0 {
			continue
		}

		for _, decl := range file.Decls {
			fnName := "<package>"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				fnName = fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Unmarshal" {
					return true
				}
				pkgIdent, ok := sel.X.(*ast.Ident)
				if !ok || !yamlIdents[pkgIdent.Name] {
					return true
				}
				key := name + ":" + fnName
				seen[key] = true
				if _, ok := allowed[key]; !ok {
					pos := fset.Position(call.Pos())
					t.Errorf("%s: bare yaml.v3 Unmarshal in %s; use unmarshalSettingsYAML for settings content or add a documented exemption", pos, key)
				}
				return true
			})
		}
	}

	for key := range allowed {
		if !seen[key] {
			t.Errorf("stale exemption %q in TestNoBareSettingsYAMLUnmarshal (no bare yaml.v3 Unmarshal found there)", key)
		}
	}
}
