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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/GoogleCloudPlatform/scion/harnesses"
)

func TestLoadHarnessConfigDir(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a valid harness-config directory
	configDir := filepath.Join(tmpDir, "claude")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}

	configYAML := `harness: claude
image: scion-claude:latest
user: scion
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configYAML), 0644); err != nil {
		t.Fatal(err)
	}

	hc, err := LoadHarnessConfigDir(configDir)
	if err != nil {
		t.Fatalf("LoadHarnessConfigDir failed: %v", err)
	}

	if hc.Name != "claude" {
		t.Errorf("expected name 'claude', got %q", hc.Name)
	}
	if hc.Config.Harness != "claude" {
		t.Errorf("expected harness 'claude', got %q", hc.Config.Harness)
	}
	if hc.Config.Image != "scion-claude:latest" {
		t.Errorf("expected image to be set, got %q", hc.Config.Image)
	}
	if hc.Config.User != "scion" {
		t.Errorf("expected user 'scion', got %q", hc.Config.User)
	}
}

func TestLoadHarnessConfigDir_ExtendedFields(t *testing.T) {
	tmpDir := t.TempDir()
	configDir := filepath.Join(tmpDir, "claude")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	configYAML := `harness: claude
image: scion-claude:latest
user: scion
provisioner:
  type: builtin
  interface_version: 1
config_dir: .claude
skills_dir: .claude/skills
interrupt_key: Escape
command:
  base: ["claude"]
  resume_flag: "--continue"
capabilities:
  limits:
    max_turns: { support: "yes" }
auth:
  default_type: api-key
  types:
    api-key:
      required_env:
        - any_of: ["ANTHROPIC_API_KEY"]
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configYAML), 0644); err != nil {
		t.Fatal(err)
	}

	hc, err := LoadHarnessConfigDir(configDir)
	if err != nil {
		t.Fatalf("LoadHarnessConfigDir failed: %v", err)
	}
	if hc.Config.Provisioner == nil || hc.Config.Provisioner.Type != "builtin" {
		t.Fatalf("expected provisioner builtin, got %#v", hc.Config.Provisioner)
	}
	if hc.Config.Command == nil || len(hc.Config.Command.Base) != 1 || hc.Config.Command.Base[0] != "claude" {
		t.Fatalf("expected command metadata to load, got %#v", hc.Config.Command)
	}
	if hc.Config.Auth == nil || hc.Config.Auth.DefaultType != "api-key" {
		t.Fatalf("expected auth metadata to load, got %#v", hc.Config.Auth)
	}
}

func TestLoadHarnessConfigDir_InvalidUnknownField(t *testing.T) {
	tmpDir := t.TempDir()
	configDir := filepath.Join(tmpDir, "claude")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("harness: claude\nunknown: true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHarnessConfigDir(configDir); err == nil {
		t.Fatal("expected invalid harness config to fail validation")
	}
}

func TestLoadHarnessConfigDir_RejectsPathTraversalName(t *testing.T) {
	for _, bad := range []string{"../evil", "sub/dir", "etc/passwd", "..", "."} {
		tmpDir := t.TempDir()
		configDir := filepath.Join(tmpDir, "legit")
		if err := os.MkdirAll(configDir, 0755); err != nil {
			t.Fatal(err)
		}
		yaml := "harness: claude\nname: " + bad + "\n"
		if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(yaml), 0644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadHarnessConfigDir(configDir)
		if err == nil {
			t.Errorf("expected error for name %q, got nil", bad)
		}
	}
}

func TestLoadHarnessConfigDir_NotFound(t *testing.T) {
	_, err := LoadHarnessConfigDir("/nonexistent/path")
	if err == nil {
		t.Fatal("expected error for nonexistent directory")
	}
}

func TestLoadHarnessConfigDir_MissingConfigYAML(t *testing.T) {
	tmpDir := t.TempDir()
	configDir := filepath.Join(tmpDir, "empty")
	_ = os.MkdirAll(configDir, 0755)

	_, err := LoadHarnessConfigDir(configDir)
	if err == nil {
		t.Fatal("expected error for missing config.yaml")
	}
}

func TestFindHarnessConfigDir(t *testing.T) {
	tmpDir := t.TempDir()

	// Setup project-level harness-config
	projectPath := filepath.Join(tmpDir, "project")
	projectHCDir := filepath.Join(projectPath, harnessConfigsDirName, "claude")
	if err := os.MkdirAll(projectHCDir, 0755); err != nil {
		t.Fatal(err)
	}
	projectConfigYAML := `harness: claude
image: project-image:latest
user: scion
`
	if err := os.WriteFile(filepath.Join(projectHCDir, "config.yaml"), []byte(projectConfigYAML), 0644); err != nil {
		t.Fatal(err)
	}

	// Override HOME so GetGlobalDir resolves to our temp dir
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Test: project-level takes precedence
	hc, err := FindHarnessConfigDir("claude", projectPath)
	if err != nil {
		t.Fatalf("FindHarnessConfigDir failed: %v", err)
	}
	if hc.Config.Image != "project-image:latest" {
		t.Errorf("expected project-level image, got %q", hc.Config.Image)
	}

	// Setup global harness-config at ~/.scion/harness-configs/gemini/
	globalScionDir := filepath.Join(tmpDir, DotScion, harnessConfigsDirName, "gemini")
	if err := os.MkdirAll(globalScionDir, 0755); err != nil {
		t.Fatal(err)
	}
	geminiConfig := `harness: gemini
image: gemini-global:latest
user: scion
`
	if err := os.WriteFile(filepath.Join(globalScionDir, "config.yaml"), []byte(geminiConfig), 0644); err != nil {
		t.Fatal(err)
	}

	// Test: falls back to global when no project match
	hc, err = FindHarnessConfigDir("gemini", "")
	if err != nil {
		t.Fatalf("FindHarnessConfigDir for global gemini failed: %v", err)
	}
	if hc.Config.Image != "gemini-global:latest" {
		t.Errorf("expected global image, got %q", hc.Config.Image)
	}

	// Test: not found — error should include searched paths
	_, err = FindHarnessConfigDir("nonexistent", projectPath)
	if err == nil {
		t.Fatal("expected error for nonexistent harness-config")
	}
	errMsg := err.Error()
	if !strings.Contains(errMsg, "searched:") {
		t.Errorf("expected error to include searched paths, got: %s", errMsg)
	}
	if !strings.Contains(errMsg, filepath.Join(projectPath, harnessConfigsDirName, "nonexistent")) {
		t.Errorf("expected error to include project search path, got: %s", errMsg)
	}

	// Test: "generic" returns a synthetic entry even with no on-disk directory
	hc, err = FindHarnessConfigDir("generic", projectPath)
	if err != nil {
		t.Fatalf("FindHarnessConfigDir for generic should succeed: %v", err)
	}
	if hc.Name != "generic" {
		t.Errorf("expected name 'generic', got %q", hc.Name)
	}
	if hc.Config.Harness != "generic" {
		t.Errorf("expected harness 'generic', got %q", hc.Config.Harness)
	}
}

func TestFindHarnessConfigDir_TemplatePaths(t *testing.T) {
	tmpDir := t.TempDir()

	// Override HOME so global dir resolves to our temp dir
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Setup a template with a custom harness-config
	templateDir := filepath.Join(tmpDir, "templates", "web-dev")
	tplHCDir := filepath.Join(templateDir, harnessConfigsDirName, "claude-web")
	if err := os.MkdirAll(tplHCDir, 0755); err != nil {
		t.Fatal(err)
	}
	tplConfigYAML := `harness: claude
image: claude-web-image:latest
user: scion
`
	if err := os.WriteFile(filepath.Join(tplHCDir, "config.yaml"), []byte(tplConfigYAML), 0644); err != nil {
		t.Fatal(err)
	}

	// Test: template-only harness-config is found
	hc, err := FindHarnessConfigDir("claude-web", "", templateDir)
	if err != nil {
		t.Fatalf("FindHarnessConfigDir with template path failed: %v", err)
	}
	if hc.Name != "claude-web" {
		t.Errorf("expected name 'claude-web', got %q", hc.Name)
	}
	if hc.Config.Image != "claude-web-image:latest" {
		t.Errorf("expected template image, got %q", hc.Config.Image)
	}

	// Test: template harness-config takes precedence over global
	globalHCDir := filepath.Join(tmpDir, DotScion, harnessConfigsDirName, "claude-web")
	if err := os.MkdirAll(globalHCDir, 0755); err != nil {
		t.Fatal(err)
	}
	globalConfigYAML := `harness: claude
image: global-claude-web:latest
user: scion
`
	if err := os.WriteFile(filepath.Join(globalHCDir, "config.yaml"), []byte(globalConfigYAML), 0644); err != nil {
		t.Fatal(err)
	}

	hc, err = FindHarnessConfigDir("claude-web", "", templateDir)
	if err != nil {
		t.Fatalf("FindHarnessConfigDir with template+global failed: %v", err)
	}
	if hc.Config.Image != "claude-web-image:latest" {
		t.Errorf("expected template image to take precedence, got %q", hc.Config.Image)
	}

	// Test: template harness-config takes precedence over project-level too
	projectPath := filepath.Join(tmpDir, "project")
	projectHCDir := filepath.Join(projectPath, harnessConfigsDirName, "claude-web")
	if err := os.MkdirAll(projectHCDir, 0755); err != nil {
		t.Fatal(err)
	}
	projectConfigYAML := `harness: claude
image: project-claude-web:latest
user: scion
`
	if err := os.WriteFile(filepath.Join(projectHCDir, "config.yaml"), []byte(projectConfigYAML), 0644); err != nil {
		t.Fatal(err)
	}

	hc, err = FindHarnessConfigDir("claude-web", projectPath, templateDir)
	if err != nil {
		t.Fatalf("FindHarnessConfigDir with template+project+global failed: %v", err)
	}
	if hc.Config.Image != "claude-web-image:latest" {
		t.Errorf("expected template image to take precedence over project, got %q", hc.Config.Image)
	}

	// Test: without template paths, falls back to project then global
	hc, err = FindHarnessConfigDir("claude-web", projectPath)
	if err != nil {
		t.Fatalf("FindHarnessConfigDir without template path failed: %v", err)
	}
	if hc.Config.Image != "project-claude-web:latest" {
		t.Errorf("expected project image without template path, got %q", hc.Config.Image)
	}
}

func TestFindHarnessConfigDir_NotFoundErrorIncludesSearchedPaths(t *testing.T) {
	tmpDir := t.TempDir()

	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	projectPath := filepath.Join(tmpDir, "project")
	templateDir := filepath.Join(tmpDir, "templates", "web-dev")

	_, err := FindHarnessConfigDir("missing-harness", projectPath, templateDir)
	if err == nil {
		t.Fatal("expected error for missing harness-config")
	}
	errMsg := err.Error()

	// Error should mention all three search locations
	expectedPaths := []string{
		filepath.Join(templateDir, harnessConfigsDirName, "missing-harness"),
		filepath.Join(projectPath, harnessConfigsDirName, "missing-harness"),
	}
	for _, p := range expectedPaths {
		if !strings.Contains(errMsg, p) {
			t.Errorf("expected error to include path %q, got: %s", p, errMsg)
		}
	}
	// Global dir should also be included — assert the exact path, not just the directory name
	globalExpected := filepath.Join(tmpDir, DotScion, harnessConfigsDirName, "missing-harness")
	if !strings.Contains(errMsg, globalExpected) {
		t.Errorf("expected error to include global search path %q, got: %s", globalExpected, errMsg)
	}
	if !strings.Contains(errMsg, "searched:") {
		t.Errorf("expected error to include 'searched:' prefix, got: %s", errMsg)
	}
}

// TestFindHarnessConfigDir_NotFoundWrapsSentinel proves the fix for
// ptone/scion#1316 fault 3: a caller must be able to distinguish "this named
// harness-config does not exist" from any other provisioning failure via
// errors.Is, so the runtime broker can report a 404 naming the resource
// instead of folding it into a generic 5xx.
func TestFindHarnessConfigDir_NotFoundWrapsSentinel(t *testing.T) {
	tmpDir := t.TempDir()

	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	_, err := FindHarnessConfigDir("missing-harness", "")
	if err == nil {
		t.Fatal("expected error for missing harness-config")
	}
	if !errors.Is(err, ErrHarnessConfigNotFound) {
		t.Errorf("expected errors.Is(err, ErrHarnessConfigNotFound) to be true, got err: %v", err)
	}
}

func TestFindHarnessConfigDir_NotFoundErrorNoProjectPath(t *testing.T) {
	tmpDir := t.TempDir()

	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// No project path, no template paths — only global is searched
	_, err := FindHarnessConfigDir("missing-harness", "")
	if err == nil {
		t.Fatal("expected error for missing harness-config")
	}
	errMsg := err.Error()

	// Should include the global search path
	globalDir := filepath.Join(tmpDir, DotScion, harnessConfigsDirName, "missing-harness")
	if !strings.Contains(errMsg, globalDir) {
		t.Errorf("expected error to include global search path %q, got: %s", globalDir, errMsg)
	}
	// Should NOT include a project search path since none was provided.
	// Avoid checking for the generic word "project" — it could appear in the
	// temp-dir path or error text.  Instead, verify that the specific
	// project-level search path pattern is absent.
	projectSearchPath := filepath.Join("harness-configs", "missing-harness")
	// Count how many times the harness-configs/missing-harness pattern appears.
	// With no project path, only the global path should be listed.
	occurrences := strings.Count(errMsg, projectSearchPath)
	if occurrences != 1 {
		t.Errorf("expected exactly 1 searched path (global only), found %d occurrences of %q in: %s",
			occurrences, projectSearchPath, errMsg)
	}
}

func TestFindHarnessConfigDir_FallsThrough_BrokenDirectory(t *testing.T) {
	tmpDir := t.TempDir()

	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Setup valid global harness-config
	globalHCDir := filepath.Join(tmpDir, DotScion, harnessConfigsDirName, "opencode")
	if err := os.MkdirAll(globalHCDir, 0755); err != nil {
		t.Fatal(err)
	}
	globalCfg := "harness: opencode\nimage: global-opencode:latest\nuser: scion\n"
	if err := os.WriteFile(filepath.Join(globalHCDir, "config.yaml"), []byte(globalCfg), 0644); err != nil {
		t.Fatal(err)
	}

	// Template has harness-configs/opencode/ directory but NO config.yaml
	templateDir := filepath.Join(tmpDir, "templates", "web-dev")
	brokenTplHCDir := filepath.Join(templateDir, harnessConfigsDirName, "opencode")
	if err := os.MkdirAll(brokenTplHCDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Should fall through broken template dir to global
	hc, err := FindHarnessConfigDir("opencode", "", templateDir)
	if err != nil {
		t.Fatalf("expected fallthrough to global, got error: %v", err)
	}
	if hc.Config.Image != "global-opencode:latest" {
		t.Errorf("expected global image, got %q", hc.Config.Image)
	}

	// Project has harness-configs/opencode/ directory but NO config.yaml
	projectPath := filepath.Join(tmpDir, "project")
	brokenProjectHCDir := filepath.Join(projectPath, harnessConfigsDirName, "opencode")
	if err := os.MkdirAll(brokenProjectHCDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Should fall through broken project dir to global
	hc, err = FindHarnessConfigDir("opencode", projectPath)
	if err != nil {
		t.Fatalf("expected fallthrough from broken project to global, got error: %v", err)
	}
	if hc.Config.Image != "global-opencode:latest" {
		t.Errorf("expected global image after project fallthrough, got %q", hc.Config.Image)
	}
}

func TestListHarnessConfigDirs(t *testing.T) {
	tmpDir := t.TempDir()

	// Override HOME
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Setup global harness-configs
	globalBase := filepath.Join(tmpDir, DotScion, harnessConfigsDirName)
	for _, name := range []string{"claude", "gemini"} {
		dir := filepath.Join(globalBase, name)
		_ = os.MkdirAll(dir, 0755)
		_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: "+name+"\n"), 0644)
	}

	// Setup project-level harness-config (overrides global claude, adds codex)
	projectPath := filepath.Join(tmpDir, "project")
	projectBase := filepath.Join(projectPath, harnessConfigsDirName)
	for _, name := range []string{"claude", "codex"} {
		dir := filepath.Join(projectBase, name)
		_ = os.MkdirAll(dir, 0755)
		_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: "+name+"\nimage: project-"+name+"\n"), 0644)
	}

	configs, err := ListHarnessConfigDirs(projectPath)
	if err != nil {
		t.Fatalf("ListHarnessConfigDirs failed: %v", err)
	}

	if len(configs) != 3 {
		t.Fatalf("expected 3 configs (claude, codex, gemini), got %d", len(configs))
	}

	// Should be sorted alphabetically
	names := make([]string, len(configs))
	for i, c := range configs {
		names[i] = c.Name
	}
	expected := []string{"claude", "codex", "gemini"}
	for i, name := range expected {
		if names[i] != name {
			t.Errorf("expected configs[%d].Name = %q, got %q", i, name, names[i])
		}
	}

	// Project claude should override global claude
	for _, c := range configs {
		if c.Name == "claude" && c.Config.Image != "project-claude" {
			t.Errorf("expected project-level claude image, got %q", c.Config.Image)
		}
	}
}

func TestSeedHarnessConfig_MockHarness(t *testing.T) {
	tmpDir := t.TempDir()

	// Mock harnesses return empty embed FS, so SeedHarnessConfig
	// should return nil without creating directories (no embeds to seed).
	harnesses := GetMockHarnesses()

	for _, h := range harnesses {
		hcDir := filepath.Join(tmpDir, "hc", h.Name())
		err := SeedHarnessConfig(hcDir, h, false)
		if err != nil {
			t.Errorf("SeedHarnessConfig(%s) failed: %v", h.Name(), err)
		}
	}
}

// TestMapEmbedFileToHomePath_OpenCode pins where the opencode config is
// placed: opencode 1.x reads opencode.json, not .opencode.json
// (ptone/scion#2679). Without a config dir the file is skipped rather than
// written to the home root, which is what the default branch would do.
func TestMapEmbedFileToHomePath_OpenCode(t *testing.T) {
	home := filepath.Join("h", "home")
	tests := []struct {
		configDir string
		want      string
	}{
		{configDir: filepath.Join(".config", "opencode"), want: filepath.Join(home, ".config", "opencode", "opencode.json")},
		{configDir: "", want: ""},
	}
	for _, tt := range tests {
		if got := mapEmbedFileToHomePath(home, tt.configDir, "opencode.json"); got != tt.want {
			t.Errorf("mapEmbedFileToHomePath(%q, %q, opencode.json) = %q, want %q", home, tt.configDir, got, tt.want)
		}
	}
}

func TestSeedHarnessConfig_AdditiveOnly(t *testing.T) {
	tmpDir := t.TempDir()
	hcBase := filepath.Join(tmpDir, "harness-configs")

	// Pre-create a legacy "opencode" harness-config dir with custom content.
	opencodeDir := filepath.Join(hcBase, "opencode")
	if err := os.MkdirAll(filepath.Join(opencodeDir, "home", ".config", "opencode"), 0755); err != nil {
		t.Fatal(err)
	}
	customConfig := "harness: opencode\nimage: my-custom-opencode:v2\nuser: scion\nprovisioner:\n  type: container-script\n  interface_version: 1\n"
	if err := os.WriteFile(filepath.Join(opencodeDir, "config.yaml"), []byte(customConfig), 0644); err != nil {
		t.Fatal(err)
	}
	customSettings := `{"custom": true}`
	settingsPath := filepath.Join(opencodeDir, "home", ".config", "opencode", "opencode.json")
	if err := os.WriteFile(settingsPath, []byte(customSettings), 0644); err != nil {
		t.Fatal(err)
	}
	customProvision := "#!/usr/bin/env python3\n# custom provisioner"
	if err := os.WriteFile(filepath.Join(opencodeDir, "provision.py"), []byte(customProvision), 0644); err != nil {
		t.Fatal(err)
	}

	// Seed only the default set (claude, gemini) — simulates what InitMachine does.
	for _, h := range GetMockHarnesses() {
		if err := SeedHarnessConfig(filepath.Join(hcBase, h.Name()), h, false); err != nil {
			t.Fatalf("SeedHarnessConfig(%s) failed: %v", h.Name(), err)
		}
	}

	// Verify the opencode directory and all its custom content survive.
	if _, err := os.Stat(opencodeDir); err != nil {
		t.Fatal("opencode harness-config dir should still exist after seeding defaults")
	}
	data, err := os.ReadFile(filepath.Join(opencodeDir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != customConfig {
		t.Errorf("opencode config.yaml was modified; got:\n%s", data)
	}
	data, err = os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != customSettings {
		t.Errorf("opencode opencode.json was modified; got: %s", data)
	}
	data, err = os.ReadFile(filepath.Join(opencodeDir, "provision.py"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != customProvision {
		t.Errorf("opencode provision.py was modified; got: %s", data)
	}
}

func TestSeedHarnessConfigFromFS(t *testing.T) {
	tmpDir := t.TempDir()

	// Use the default template's home directory as a source FS to test
	// SeedHarnessConfigFromFS mechanics (directory creation, file copying).
	targetDir := filepath.Join(tmpDir, "test-config")

	err := SeedHarnessConfigFromFS(targetDir, EmbedsFS, "embeds/templates/default/home", ".test-config", false)
	if err != nil {
		t.Fatalf("SeedHarnessConfigFromFS failed: %v", err)
	}

	// Verify directory structure was created
	if _, err := os.Stat(filepath.Join(targetDir, "home")); err != nil {
		t.Error("expected home directory to be created")
	}
	if _, err := os.Stat(filepath.Join(targetDir, "home", ".test-config")); err != nil {
		t.Error("expected config directory to be created")
	}
}

func TestComputeHarnessConfigRevision_SkipsNonRuntimeFiles(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: opencode\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "home", ".config"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "home", ".config", "settings.json"), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}

	baseRev := ComputeHarnessConfigRevision(dir)
	if baseRev == "" {
		t.Fatal("expected non-empty revision")
	}

	for _, skip := range []string{"cloudbuild.yaml", "README.md", ".gitkeep"} {
		if err := os.WriteFile(filepath.Join(dir, skip), []byte("should be ignored"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	afterSkipped := ComputeHarnessConfigRevision(dir)
	if afterSkipped != baseRev {
		t.Errorf("adding non-runtime files changed revision: %s -> %s", baseRev, afterSkipped)
	}

	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch"), 0644); err != nil {
		t.Fatal(err)
	}
	afterDockerfile := ComputeHarnessConfigRevision(dir)
	if afterDockerfile == afterSkipped {
		t.Error("adding Dockerfile should change revision")
	}

	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: opencode\nimage: new\n"), 0644); err != nil {
		t.Fatal(err)
	}
	afterConfig := ComputeHarnessConfigRevision(dir)
	if afterConfig == baseRev {
		t.Error("changing config.yaml should change revision")
	}
}

func TestSeedHarnessConfigFromDir(t *testing.T) {
	tmpDir := t.TempDir()

	sourceFS := fstest.MapFS{
		"myharness/config.yaml": &fstest.MapFile{
			Data: []byte("harness: myharness\nimage: img:latest\nuser: scion\nconfig_dir: .myh\n"),
		},
		"myharness/provision.py": &fstest.MapFile{
			Data: []byte("#!/usr/bin/env python3\nprint('provision')"),
		},
		"myharness/capture_auth.py": &fstest.MapFile{
			Data: []byte("#!/usr/bin/env python3\nprint('capture')"),
		},
		"myharness/home/.bashrc": &fstest.MapFile{
			Data: []byte("# bashrc"),
		},
		"myharness/home/.myh/settings.json": &fstest.MapFile{
			Data: []byte("{}"),
		},
		"myharness/Dockerfile": &fstest.MapFile{
			Data: []byte("FROM scratch"),
		},
		"myharness/cloudbuild.yaml": &fstest.MapFile{
			Data: []byte("steps: []"),
		},
		"myharness/README.md": &fstest.MapFile{
			Data: []byte("# readme"),
		},
		"myharness/.gitkeep": &fstest.MapFile{
			Data: []byte(""),
		},
		"myharness/provision_test.py": &fstest.MapFile{
			Data: []byte("# test"),
		},
		"myharness/init-firewall.sh": &fstest.MapFile{
			Data: []byte("#!/bin/bash"),
		},
	}

	targetDir := filepath.Join(tmpDir, "harness-configs", "myharness")
	err := SeedHarnessConfigFromDir(targetDir, sourceFS, "myharness", false)
	if err != nil {
		t.Fatalf("SeedHarnessConfigFromDir failed: %v", err)
	}

	// Verify files that SHOULD be seeded
	for _, want := range []string{
		"config.yaml",
		"provision.py",
		"capture_auth.py",
		"home/.bashrc",
		"home/.myh/settings.json",
	} {
		path := filepath.Join(targetDir, want)
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to be seeded, but not found", want)
		}
	}

	// Verify files that SHOULD NOT be seeded (skip list)
	for _, skip := range []string{
		"Dockerfile",
		"cloudbuild.yaml",
		"README.md",
		".gitkeep",
		"provision_test.py",
		"init-firewall.sh",
	} {
		path := filepath.Join(targetDir, skip)
		if _, err := os.Stat(path); err == nil {
			t.Errorf("expected %s to be skipped, but found at %s", skip, path)
		}
	}
}

func TestSeedHarnessConfigFromDir_PiSkipsBuildLockfiles(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "pi")
	if err := SeedHarnessConfigFromDir(targetDir, harnesses.FS, "pi", false); err != nil {
		t.Fatalf("SeedHarnessConfigFromDir(pi) failed: %v", err)
	}

	// Build-only npm manifest, lockfile, and test files must not be seeded into
	// the harness-config root or the agent's ~/.pi/agent directory.
	for _, forbidden := range []string{
		"package.json",
		"package-lock.json",
		"scion-bridge.test.mjs",
		"home/.pi/agent/package.json",
		"home/.pi/agent/package-lock.json",
		"home/.pi/agent/scion-bridge.test.mjs",
	} {
		path := filepath.Join(targetDir, filepath.FromSlash(forbidden))
		if _, err := os.Stat(path); err == nil {
			t.Errorf("expected build/test-only file %s to be skipped, but found at %s", forbidden, path)
		}
	}

	// Legitimate runtime extension is still seeded.
	if _, err := os.Stat(filepath.Join(targetDir, "home", ".pi", "agent", "extensions", "scion-bridge.js")); err != nil {
		t.Errorf("expected pi scion-bridge.js to be seeded, got: %v", err)
	}
}

func TestSeedHarnessConfigFromDir_HermesSkipsBuildCheckScript(t *testing.T) {
	targetDir := filepath.Join(t.TempDir(), "hermes")
	if err := SeedHarnessConfigFromDir(targetDir, harnesses.FS, "hermes", false); err != nil {
		t.Fatalf("SeedHarnessConfigFromDir(hermes) failed: %v", err)
	}

	// Walk the entire seeded tree (including home/.hermes/, where unskipped
	// non-root files are routed by mapEmbedFileToHarnessConfigPath) and verify
	// check_cli_flags.py does not appear anywhere.
	if err := filepath.WalkDir(targetDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == "check_cli_flags.py" {
			t.Errorf("expected build-only check_cli_flags.py to be skipped during seeding, found at %s", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkDir(%s) failed: %v", targetDir, err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "home", ".hermes", "check_cli_flags.py")); err == nil {
		t.Errorf("expected build-only check_cli_flags.py to be absent from home/.hermes/")
	}
	if _, err := os.Stat(filepath.Join(targetDir, "provision.py")); err != nil {
		t.Errorf("expected hermes provision.py to be seeded, got: %v", err)
	}
}

func TestSeedHarnessConfigFromDir_SkipsPatternMatchedFiles(t *testing.T) {
	t.Run("synthetic patterns", func(t *testing.T) {
		sourceFS := fstest.MapFS{
			"myh/config.yaml":                  &fstest.MapFile{Data: []byte("harness: myh\nimage: img:latest\nuser: scion\nconfig_dir: .myh\n")},
			"myh/provision.py":                 &fstest.MapFile{Data: []byte("# provision")},
			"myh/helper_test.py":               &fstest.MapFile{Data: []byte("# helper test")},
			"myh/__init__.py":                  &fstest.MapFile{Data: []byte("")},
			"myh/bridge.test.mjs":              &fstest.MapFile{Data: []byte("// root test")},
			"myh/home/.myh/plugins/bridge.js":  &fstest.MapFile{Data: []byte("// runtime plugin")},
			"myh/home/.myh/plugins/b.test.mjs": &fstest.MapFile{Data: []byte("// plugin test")},
		}

		targetDir := filepath.Join(t.TempDir(), "myh")
		if err := SeedHarnessConfigFromDir(targetDir, sourceFS, "myh", false); err != nil {
			t.Fatalf("SeedHarnessConfigFromDir failed: %v", err)
		}

		for _, want := range []string{
			"config.yaml",
			"provision.py",
			"home/.myh/plugins/bridge.js",
		} {
			if _, err := os.Stat(filepath.Join(targetDir, filepath.FromSlash(want))); err != nil {
				t.Errorf("expected %s to be seeded, got: %v", want, err)
			}
		}

		for _, forbidden := range []string{
			"helper_test.py",
			"home/.myh/helper_test.py",
			"__init__.py",
			"home/.myh/__init__.py",
			"bridge.test.mjs",
			"home/.myh/bridge.test.mjs",
			"home/.myh/plugins/b.test.mjs",
		} {
			if _, err := os.Stat(filepath.Join(targetDir, filepath.FromSlash(forbidden))); err == nil {
				t.Errorf("expected skipped file %s not to be seeded", forbidden)
			}
		}
	})

	t.Run("bundled opencode and antigravity", func(t *testing.T) {
		opencodeDir := filepath.Join(t.TempDir(), "opencode")
		if err := SeedHarnessConfigFromDir(opencodeDir, harnesses.FS, "opencode", false); err != nil {
			t.Fatalf("SeedHarnessConfigFromDir(opencode) failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(opencodeDir, "home", ".config", "opencode", "plugins", "scion-bridge.test.mjs")); err == nil {
			t.Error("expected opencode scion-bridge.test.mjs to be skipped")
		}
		if _, err := os.Stat(filepath.Join(opencodeDir, "home", ".config", "opencode", "plugins", "scion-bridge.js")); err != nil {
			t.Errorf("expected opencode scion-bridge.js to be seeded, got: %v", err)
		}

		antigravityDir := filepath.Join(t.TempDir(), "antigravity")
		if err := SeedHarnessConfigFromDir(antigravityDir, harnesses.FS, "antigravity", false); err != nil {
			t.Fatalf("SeedHarnessConfigFromDir(antigravity) failed: %v", err)
		}
		for _, forbidden := range []string{
			"__init__.py",
			"home/.gemini/antigravity-cli/__init__.py",
			"home/__init__.py",
		} {
			if _, err := os.Stat(filepath.Join(antigravityDir, filepath.FromSlash(forbidden))); err == nil {
				t.Errorf("expected antigravity %s to be skipped", forbidden)
			}
		}
		if _, err := os.Stat(filepath.Join(antigravityDir, "provision.py")); err != nil {
			t.Errorf("expected antigravity provision.py to be seeded, got: %v", err)
		}
	})
}

func TestShouldSkipSeedFile(t *testing.T) {
	cases := []struct {
		relPath string
		want    bool
	}{
		{"Dockerfile", true},
		{"nested/README.md", true},
		{"__init__.py", true},
		{"home/.gemini/antigravity-cli/__init__.py", true},
		{"scion-bridge.test.mjs", true},
		{"home/.config/opencode/plugins/scion-bridge.test.mjs", true},
		{"provision_test.py", true},
		{"sub/helper_test.py", true},
		{"package.json", true},
		{"package-lock.json", true},
		{"provision.py", false},
		{"scion_harness.py", false},
		{"home/.config/opencode/plugins/scion-bridge.js", false},
		{"home/.pi/agent/extensions/scion-bridge.js", false},
		{"home/.myh/test.mjs.bak", false},
		{"home/.myh/my_test_helper.py", false},
	}
	for _, tc := range cases {
		if got := IsHarnessConfigSeedSkipFile(tc.relPath); got != tc.want {
			t.Errorf("IsHarnessConfigSeedSkipFile(%q) = %v, want %v", tc.relPath, got, tc.want)
		}
	}
}

// TestSeedHarnessConfigFromDir_RefreshesProvisionerScriptsWithoutForce
// verifies that non-force seeding over an existing tracked harness-config
// refreshes config.yaml and the provisioner-owned scripts (provision.py,
// scion_harness.py, capture_auth.py) from the bundled copy, keeps the
// existing file mode, and preserves locally modified tracked bundled files and
// unrelated user files.
func TestSeedHarnessConfigFromDir_RefreshesProvisionerScriptsWithoutForce(t *testing.T) {
	tmpDir := t.TempDir()

	const (
		bundledConfig    = "harness: h\nimage: img:new\nuser: scion\n"
		bundledProvision = "# bundled provision v2"
		bundledLib       = "# bundled scion_harness v2"
		bundledCapture   = "# bundled capture_auth v2"
		bundledDialect   = "# bundled dialect v2"
		bundledBashrc    = "# bundled bashrc v2"
	)
	sourceV1 := fstest.MapFS{
		"h/config.yaml":      &fstest.MapFile{Data: []byte("harness: h\nimage: img:old\nuser: scion\n")},
		"h/provision.py":     &fstest.MapFile{Data: []byte("# stale provision v1")},
		"h/scion_harness.py": &fstest.MapFile{Data: []byte("# stale scion_harness v1")},
		"h/capture_auth.py":  &fstest.MapFile{Data: []byte("# stale capture_auth v1")},
		"h/dialect.yaml":     &fstest.MapFile{Data: []byte("# bundled dialect v1")},
		"h/home/.bashrc":     &fstest.MapFile{Data: []byte("# bundled bashrc v1")},
	}
	sourceFS := fstest.MapFS{
		"h/config.yaml":      &fstest.MapFile{Data: []byte(bundledConfig)},
		"h/provision.py":     &fstest.MapFile{Data: []byte(bundledProvision)},
		"h/scion_harness.py": &fstest.MapFile{Data: []byte(bundledLib)},
		"h/capture_auth.py":  &fstest.MapFile{Data: []byte(bundledCapture)},
		"h/dialect.yaml":     &fstest.MapFile{Data: []byte(bundledDialect)},
		"h/home/.bashrc":     &fstest.MapFile{Data: []byte(bundledBashrc)},
	}

	targetDir := filepath.Join(tmpDir, "h")
	if err := SeedHarnessConfigFromDir(targetDir, sourceV1, "h", false); err != nil {
		t.Fatalf("initial SeedHarnessConfigFromDir failed: %v", err)
	}

	// Simulate user edits to tracked bundled files plus an unrelated user file.
	userEdits := map[string]string{
		"dialect.yaml": "# user dialect",
		"home/.bashrc": "# user bashrc",
		"notes.txt":    "user notes",
	}
	for rel, content := range userEdits {
		p := filepath.Join(targetDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Chmod(filepath.Join(targetDir, "provision.py"), 0755); err != nil {
		t.Fatal(err)
	}

	if err := SeedHarnessConfigFromDir(targetDir, sourceFS, "h", false); err != nil {
		t.Fatalf("SeedHarnessConfigFromDir failed: %v", err)
	}

	if info, err := os.Stat(filepath.Join(targetDir, "provision.py")); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0755 {
		t.Errorf("provision.py mode = %v, want 0755 preserved", info.Mode().Perm())
	}

	want := map[string]string{
		// Bundle-owned: refreshed from the bundled copy.
		"config.yaml":      bundledConfig,
		"provision.py":     bundledProvision,
		"scion_harness.py": bundledLib,
		"capture_auth.py":  bundledCapture,
		// Locally modified tracked files and unrelated user files: preserved.
		"dialect.yaml": "# user dialect",
		"home/.bashrc": "# user bashrc",
		"notes.txt":    "user notes",
	}
	for rel, wantContent := range want {
		data, err := os.ReadFile(filepath.Join(targetDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if string(data) != wantContent {
			t.Errorf("%s = %q, want %q", rel, string(data), wantContent)
		}
	}
}

// TestSeedHarnessConfigFromDir_SkipsSymlinkedProvisionerScript verifies that
// non-force seeding neither writes through nor replaces a symlinked
// provisioner script; it is treated as user-managed.
func TestSeedHarnessConfigFromDir_SkipsSymlinkedProvisionerScript(t *testing.T) {
	tmpDir := t.TempDir()

	sourceFS := fstest.MapFS{
		"h/config.yaml":  &fstest.MapFile{Data: []byte("harness: h\nimage: img:new\nuser: scion\n")},
		"h/provision.py": &fstest.MapFile{Data: []byte("# bundled provision")},
	}

	targetDir := filepath.Join(tmpDir, "h")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	linkTarget := filepath.Join(tmpDir, "my-provision.py")
	if err := os.WriteFile(linkTarget, []byte("# my linked provision"), 0644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(targetDir, "provision.py")
	if err := os.Symlink(linkTarget, linkPath); err != nil {
		t.Fatal(err)
	}

	if err := SeedHarnessConfigFromDir(targetDir, sourceFS, "h", false); err != nil {
		t.Fatalf("SeedHarnessConfigFromDir failed: %v", err)
	}

	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("provision.py symlink was replaced")
	}
	data, err := os.ReadFile(linkTarget)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "# my linked provision" {
		t.Errorf("seeding wrote through the symlink: target = %q", string(data))
	}
}

// TestWriteFileAtomic_CreateTempFailureLeavesOriginal verifies that when the
// temporary file cannot be created, writeFileAtomic returns an error, leaves
// the original content in place, and leaves no temporary file behind.
func TestWriteFileAtomic_CreateTempFailureLeavesOriginal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "provision.py")
	if err := os.WriteFile(target, []byte("# original"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0755) })

	err := writeFileAtomic(target, []byte("# bundled"))
	if err == nil {
		t.Fatal("expected an error when the temp file cannot be created")
	}
	if !strings.Contains(err.Error(), "create temp file") {
		t.Errorf("error = %v, want a create temp file error", err)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "# original" {
		t.Errorf("original content changed: %q", string(data))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "provision.py" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("directory entries = %v, want only provision.py", names)
	}
}

// TestSeedHarnessConfigFile_BundleReadErrors verifies that a provisioner
// script missing from the bundle is skipped, while any other read error is
// returned instead of being silently ignored.
func TestSeedHarnessConfigFile_BundleReadErrors(t *testing.T) {
	targetDir := t.TempDir()
	targetPath := filepath.Join(targetDir, "provision.py")

	// Missing from the bundle: nothing to seed, no error, no file written.
	if err := seedHarnessConfigFile(fstest.MapFS{}, "h", "provision.py", targetPath, false); err != nil {
		t.Fatalf("missing bundled script should be skipped, got %v", err)
	}
	if _, err := os.Lstat(targetPath); !os.IsNotExist(err) {
		t.Errorf("no file should be written for a missing bundled script, stat err = %v", err)
	}

	// provision.py is a directory in the bundle, so reading it fails with an
	// error other than fs.ErrNotExist; that must be propagated.
	badFS := fstest.MapFS{
		"h/provision.py/nested": &fstest.MapFile{Data: []byte("x")},
	}
	err := seedHarnessConfigFile(badFS, "h", "provision.py", targetPath, false)
	if err == nil {
		t.Fatal("expected a non-not-exist bundle read error to be returned")
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error should not be fs.ErrNotExist: %v", err)
	}
}

func TestSeedAllHarnessConfigsFromEmbed(t *testing.T) {
	tmpDir := t.TempDir()

	sourceFS := fstest.MapFS{
		"alpha/config.yaml": &fstest.MapFile{
			Data: []byte("harness: alpha\nimage: img:latest\nuser: scion\n"),
		},
		"alpha/provision.py": &fstest.MapFile{
			Data: []byte("# alpha provision"),
		},
		"beta/config.yaml": &fstest.MapFile{
			Data: []byte("harness: beta\nimage: img:latest\nuser: scion\nconfig_dir: .beta\n"),
		},
		"beta/home/.bashrc": &fstest.MapFile{
			Data: []byte("# bashrc"),
		},
	}

	hcDir := filepath.Join(tmpDir, "harness-configs")
	if err := os.MkdirAll(hcDir, 0755); err != nil {
		t.Fatal(err)
	}

	if err := SeedAllHarnessConfigsFromEmbed(hcDir, sourceFS, false); err != nil {
		t.Fatalf("SeedAllHarnessConfigsFromEmbed failed: %v", err)
	}

	// Verify alpha was seeded
	if _, err := os.Stat(filepath.Join(hcDir, "alpha", "config.yaml")); err != nil {
		t.Error("expected alpha/config.yaml to be seeded")
	}
	if _, err := os.Stat(filepath.Join(hcDir, "alpha", "provision.py")); err != nil {
		t.Error("expected alpha/provision.py to be seeded")
	}

	// Verify beta was seeded
	if _, err := os.Stat(filepath.Join(hcDir, "beta", "config.yaml")); err != nil {
		t.Error("expected beta/config.yaml to be seeded")
	}
	if _, err := os.Stat(filepath.Join(hcDir, "beta", "home", ".bashrc")); err != nil {
		t.Error("expected beta/home/.bashrc to be seeded")
	}
}

func TestMapEmbedFileToHarnessConfigPath_RootSupportFiles(t *testing.T) {
	targetDir := "/tmp/hc"
	homeDir := filepath.Join(targetDir, "home")
	tests := map[string]string{
		"provision.py":                 filepath.Join(targetDir, "provision.py"),
		"dialect.yaml":                 filepath.Join(targetDir, "dialect.yaml"),
		"schema/manifest.json":         filepath.Join(targetDir, "schema", "manifest.json"),
		"examples/basic.json":          filepath.Join(targetDir, "examples", "basic.json"),
		"tests/fixtures/manifest.json": filepath.Join(targetDir, "tests", "fixtures", "manifest.json"),
		"home/.tool/settings.json":     filepath.Join(homeDir, ".tool", "settings.json"),
		"settings.json":                filepath.Join(homeDir, ".tool", "settings.json"),
	}
	for input, want := range tests {
		if got := mapEmbedFileToHarnessConfigPath(targetDir, homeDir, ".tool", input); got != want {
			t.Errorf("mapEmbedFileToHarnessConfigPath(%q) = %q, want %q", input, got, want)
		}
	}
}
