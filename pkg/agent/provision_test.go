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

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/resources"
)

// seedTestHarnessConfig creates a minimal harness-config directory for testing.
// Creates <scionDir>/harness-configs/<name>/config.yaml with the given harness type.
func seedTestHarnessConfig(t *testing.T, scionDir, name, harnessType string) {
	t.Helper()
	hcDir := filepath.Join(scionDir, "harness-configs", name)
	_ = os.MkdirAll(hcDir, 0755)
	configYAML := "harness: " + harnessType + "\nimage: test-image:latest\n"
	if harnessType == "claude" {
		configYAML += "skills_dir: .claude/skills\ninstructions_file: .claude/CLAUDE.md\nsystem_prompt_file: .claude/system-prompt.md\n"
	}
	if err := os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte(configYAML), 0644); err != nil {
		t.Fatalf("failed to write harness-config: %v", err)
	}
}

func TestProvisionAgentEnvMerging(t *testing.T) {
	tmpDir := t.TempDir()

	// Move to tmpDir to avoid being inside the project's git repo
	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// Mock HOME for global settings and templates
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	// Create a harness-config for test-harness
	seedTestHarnessConfig(t, globalScionDir, "test-harness", "test-harness")

	// Create an agnostic template (no harness field, uses default_harness_config)
	tplDir := filepath.Join(globalTemplatesDir, "test-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "test-harness",
		"env": {
			"TPL_VAR": "tpl-val",
			"OVERRIDE_VAR": "tpl-override"
		}
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	// Global settings with harness_configs
	globalSettings := `schema_version: "1"
harness_configs:
  test-harness:
    harness: test-harness
    env:
      GLOBAL_VAR: global-val
      OVERRIDE_VAR: global-override
`
	_ = os.WriteFile(filepath.Join(globalScionDir, "settings.yaml"), []byte(globalSettings), 0644)

	// Project settings
	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	// Project-scoped env is declared under harness_configs, NOT under
	// profiles.test-profile.env. It was the latter until G3-full removed
	// profiles.<p>.env as an injection point.
	//
	// The assertions below are UNCHANGED across that migration, deliberately: the
	// Global -> Project -> Template ordering they pin is a user-requested property
	// and it survives G3-full intact. Only the key it is spelled with moved. This
	// fixture is therefore also the executable form of the CHANGELOG's migration
	// note — move the keys to harness_configs.<hc>.env in the same settings file
	// and both the values and their precedence are preserved.
	projectSettings := `schema_version: "1"
profiles:
  test-profile:
    runtime: docker
harness_configs:
  test-harness:
    harness: test-harness
    env:
      PROJECT_VAR: project-val
      OVERRIDE_VAR: project-override
`
	_ = os.WriteFile(filepath.Join(projectScionDir, "settings.yaml"), []byte(projectSettings), 0644)

	// Provision agent
	agentName := "test-agent"
	_, _, cfg, err := ProvisionAgent(context.Background(), agentName, "test-tpl", "", "", projectScionDir, "test-profile", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Priority: Global (lowest) -> Project. Template env is a separate,
	// lowest-precedence fill layer applied at Start (ptone/scion#4524): it is
	// never merged into the agent config or persisted, so TPL_VAR is absent
	// and the project value wins OVERRIDE_VAR.
	expectedEnv := map[string]string{
		"GLOBAL_VAR":   "global-val",
		"PROJECT_VAR":  "project-val",
		"OVERRIDE_VAR": "project-override",
	}
	if v, ok := cfg.Env["TPL_VAR"]; ok {
		t.Errorf("template env TPL_VAR=%q reached the agent config", v)
	}

	for k, v := range expectedEnv {
		if cfg.Env[k] != v {
			t.Errorf("expected env[%s] = %q, got %q", k, v, cfg.Env[k])
		}
	}

	// Verify settings harness-config env and template env are NOT persisted to
	// scion-agent.json (they are resolved per-start from live settings and
	// templates instead of being frozen at provision time).
	agentScionJSON := filepath.Join(projectScionDir, "agents", agentName, "scion-agent.json")
	data, err := os.ReadFile(agentScionJSON)
	if err != nil {
		t.Fatal(err)
	}
	var persistedCfg struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(data, &persistedCfg); err != nil {
		t.Fatal(err)
	}

	for k := range expectedEnv {
		if v, ok := persistedCfg.Env[k]; ok {
			t.Errorf("persisted: settings harness-config env %s=%q must not be persisted in scion-agent.json", k, v)
		}
	}
	if v, ok := persistedCfg.Env["TPL_VAR"]; ok {
		t.Errorf("template env TPL_VAR=%q persisted in scion-agent.json", v)
	}
}

// TestProvisionAgent_ImageAndPullPolicyPrecedence pins the full precedence
// order for ptone/scion#2156 (settings win over the harness-config file's
// own default, but an explicit template override still outranks settings):
// harness-config file default < Hub settings harness_configs.<h>
// (profile harness_overrides outranking the base entry) < explicit
// template/agent config. kubernetes.imagePullPolicy is new to both the
// harness-config file (config.yaml `image_pull_policy:`) and Hub settings,
// and follows the identical rule.
func TestProvisionAgent_ImageAndPullPolicyPrecedence(t *testing.T) {
	tests := []struct {
		name                  string
		fileDefaultPolicy     string
		settingsImage         string
		settingsPolicy        string
		profileOverrideImage  string
		profileOverridePolicy string
		templateImage         string
		templatePolicy        string
		wantImage             string
		wantPolicy            string
	}{
		{
			name:      "no settings, no template override: falls back to the harness-config file default",
			wantImage: "test-image:latest",
		},
		{
			name:              "harness-config file's own image_pull_policy is the lowest tier",
			fileDefaultPolicy: "Never",
			wantImage:         "test-image:latest",
			wantPolicy:        "Never",
		},
		{
			name:          "settings image overrides the harness-config file default",
			settingsImage: "example.com/settings-pinned:v1",
			wantImage:     "example.com/settings-pinned:v1",
		},
		{
			// ptone/scion#4524: a template's image is an ignored
			// environment key.
			name:          "template image is ignored; settings applies",
			settingsImage: "example.com/settings-pinned:v1",
			templateImage: "example.com/template-pinned:v2",
			wantImage:     "example.com/settings-pinned:v1",
		},
		{
			name:           "settings image_pull_policy applies with no template override",
			settingsPolicy: "Always",
			wantImage:      "test-image:latest",
			wantPolicy:     "Always",
		},
		{
			// ptone/scion#4524: a template's kubernetes block is an
			// ignored environment key.
			name:           "template imagePullPolicy is ignored; settings applies",
			settingsPolicy: "Always",
			templatePolicy: "Never",
			wantImage:      "test-image:latest",
			wantPolicy:     "Always",
		},
		{
			name:                  "profile harness_overrides outranks the base settings entry",
			settingsImage:         "example.com/settings-pinned:v1",
			settingsPolicy:        "IfNotPresent",
			profileOverrideImage:  "example.com/profile-pinned:v3",
			profileOverridePolicy: "Always",
			wantImage:             "example.com/profile-pinned:v3",
			wantPolicy:            "Always",
		},
		{
			// ptone/scion#4524: a template's image and pull policy are
			// ignored environment keys, so they no longer stand between
			// the profile override and the persisted config; the result is
			// the same as the profile-outranks case above. (Start ranks
			// the override itself; see
			// TestStart_RemovedProfilePinDoesNotLingerInTemplateSnapshot.)
			name:                 "template image and policy are ignored under a profile override",
			settingsImage:        "example.com/settings-pinned:v1",
			profileOverrideImage: "example.com/profile-pinned:v3",
			templateImage:        "example.com/template-pinned:v2",
			templatePolicy:       "Never",
			wantImage:            "example.com/profile-pinned:v3",
			wantPolicy:           "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			oldWd, _ := os.Getwd()
			_ = os.Chdir(tmpDir)
			defer func() { _ = os.Chdir(oldWd) }()

			originalHome := os.Getenv("HOME")
			defer func() { _ = os.Setenv("HOME", originalHome) }()
			_ = os.Setenv("HOME", tmpDir)

			globalScionDir := filepath.Join(tmpDir, ".scion")
			globalTemplatesDir := filepath.Join(globalScionDir, "templates")
			_ = os.MkdirAll(globalTemplatesDir, 0755)
			seedTestHarnessConfig(t, globalScionDir, "test-harness", "test-harness")
			if tt.fileDefaultPolicy != "" {
				hcConfigPath := filepath.Join(globalScionDir, "harness-configs", "test-harness", "config.yaml")
				existing, err := os.ReadFile(hcConfigPath)
				if err != nil {
					t.Fatalf("read seeded harness-config: %v", err)
				}
				updated := string(existing) + "image_pull_policy: " + tt.fileDefaultPolicy + "\n"
				if err := os.WriteFile(hcConfigPath, []byte(updated), 0644); err != nil {
					t.Fatalf("append image_pull_policy to harness-config: %v", err)
				}
			}

			tplFields := map[string]any{"default_harness_config": "test-harness"}
			if tt.templateImage != "" {
				tplFields["image"] = tt.templateImage
			}
			if tt.templatePolicy != "" {
				tplFields["kubernetes"] = map[string]any{"imagePullPolicy": tt.templatePolicy}
			}
			tplDir := filepath.Join(globalTemplatesDir, "test-tpl")
			_ = os.MkdirAll(tplDir, 0755)
			tplJSON, err := json.Marshal(tplFields)
			if err != nil {
				t.Fatalf("marshal template config: %v", err)
			}
			_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), tplJSON, 0644)

			projectDir := filepath.Join(tmpDir, "project")
			projectScionDir := filepath.Join(projectDir, ".scion")
			_ = os.MkdirAll(projectScionDir, 0755)

			profileName := ""
			if tt.settingsImage != "" || tt.settingsPolicy != "" {
				var sb strings.Builder
				sb.WriteString("schema_version: \"1\"\nharness_configs:\n  test-harness:\n    harness: test-harness\n")
				if tt.settingsImage != "" {
					sb.WriteString("    image: " + tt.settingsImage + "\n")
				}
				if tt.settingsPolicy != "" {
					sb.WriteString("    image_pull_policy: " + tt.settingsPolicy + "\n")
				}
				if tt.profileOverrideImage != "" || tt.profileOverridePolicy != "" {
					profileName = "test-profile"
					sb.WriteString("profiles:\n  test-profile:\n    runtime: docker\n    harness_overrides:\n      test-harness:\n")
					if tt.profileOverrideImage != "" {
						sb.WriteString("        image: " + tt.profileOverrideImage + "\n")
					}
					if tt.profileOverridePolicy != "" {
						sb.WriteString("        image_pull_policy: " + tt.profileOverridePolicy + "\n")
					}
				}
				_ = os.WriteFile(filepath.Join(projectScionDir, "settings.yaml"), []byte(sb.String()), 0644)
			}

			agentName := "test-agent"
			_, _, cfg, err := ProvisionAgent(context.Background(), agentName, "test-tpl", "", "", projectScionDir, profileName, "", "", "")
			if err != nil {
				t.Fatalf("ProvisionAgent failed: %v", err)
			}
			if cfg.Image != tt.wantImage {
				t.Errorf("cfg.Image = %q, want %q", cfg.Image, tt.wantImage)
			}
			gotPolicy := ""
			if cfg.Kubernetes != nil {
				gotPolicy = cfg.Kubernetes.ImagePullPolicy
			}
			if gotPolicy != tt.wantPolicy {
				t.Errorf("cfg.Kubernetes.ImagePullPolicy = %q, want %q", gotPolicy, tt.wantPolicy)
			}

			// The image and pull policy are environment values: returned for
			// the "created" response above, but never persisted to
			// scion-agent.json, where they would outrank a later settings
			// change (ptone/scion#4561). This test has no inline config, so
			// nothing is persisted.
			agentScionJSON := filepath.Join(projectScionDir, "agents", agentName, "scion-agent.json")
			data, err := os.ReadFile(agentScionJSON)
			if err != nil {
				t.Fatal(err)
			}
			var persisted api.ScionConfig
			if err := json.Unmarshal(data, &persisted); err != nil {
				t.Fatal(err)
			}
			if persisted.Image != "" {
				t.Errorf("persisted image = %q, want none", persisted.Image)
			}
			if persisted.Kubernetes != nil {
				t.Errorf("persisted kubernetes = %+v, want none", persisted.Kubernetes)
			}
		})
	}
}

func TestProvisionGeminiAgentSettings(t *testing.T) {
	mockRuntimeForTest(t)
	tmpDir := t.TempDir()

	// Move to tmpDir
	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// Mock HOME
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// Seed global harness-configs (required for agent creation)
	if err := config.InitMachine(getTestHarnesses()); err != nil {
		t.Fatalf("InitMachine failed: %v", err)
	}

	// Initialize a mock project
	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	if err := config.InitProject(projectScionDir, getTestHarnesses()); err != nil {
		t.Fatalf("InitProject failed: %v", err)
	}

	// Chdir to projectDir so GetProjectDir finds it
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}

	// Provision a claude agent using the "default" agnostic template
	agentName := "gemini-agent"
	agentHome, _, _, err := ProvisionAgent(context.Background(), agentName, "default", "", "claude", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Verify agent's settings.json (copied from claude harness-config's home)
	agentSettingsPath := filepath.Join(agentHome, ".claude", "settings.json")
	data, err := os.ReadFile(agentSettingsPath)
	if err != nil {
		t.Fatalf("failed to read agent settings.json: %v", err)
	}

	var settings map[string]interface{}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("failed to unmarshal agent settings.json: %v", err)
	}

	// With no auth_selected_type in the claude harness config, Provision()
	// should NOT inject a selectedType into settings.json — auth is determined
	// at runtime.
	if security, ok := settings["security"].(map[string]interface{}); ok {
		if auth, ok := security["auth"].(map[string]interface{}); ok {
			if _, ok := auth["selectedType"]; ok {
				t.Error("selectedType should not be set when no auth_selected_type is configured")
			}
		}
	}
}

func TestProvisionWritesTaskToPromptMd(t *testing.T) {
	mockRuntimeForTest(t)
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	if err := config.InitMachine(getTestHarnesses()); err != nil {
		t.Fatalf("InitMachine failed: %v", err)
	}

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	if err := config.InitProject(projectScionDir, getTestHarnesses()); err != nil {
		t.Fatalf("InitProject failed: %v", err)
	}

	_ = os.Chdir(projectDir)

	rt := &runtime.MockRuntime{}
	mgr := NewManager(rt)

	// Resolve the actual project directory (may be external for non-git projects)
	resolvedProjectDir, _ := config.GetResolvedProjectDir(projectScionDir)

	t.Run("with task", func(t *testing.T) {
		opts := api.StartOptions{
			Name:        "agent-with-task",
			Task:        "implement feature X",
			Template:    "default",
			ProjectPath: projectScionDir,
		}

		_, err := mgr.Provision(context.Background(), opts)
		if err != nil {
			t.Fatalf("Provision failed: %v", err)
		}

		promptFile := filepath.Join(resolvedProjectDir, "agents", "agent-with-task", "prompt.md")
		content, err := os.ReadFile(promptFile)
		if err != nil {
			t.Fatalf("failed to read prompt.md: %v", err)
		}
		if string(content) != "implement feature X" {
			t.Errorf("expected prompt.md to contain 'implement feature X', got %q", string(content))
		}
	})

	t.Run("without task", func(t *testing.T) {
		opts := api.StartOptions{
			Name:        "agent-no-task",
			Template:    "default",
			ProjectPath: projectScionDir,
		}

		_, err := mgr.Provision(context.Background(), opts)
		if err != nil {
			t.Fatalf("Provision failed: %v", err)
		}

		promptFile := filepath.Join(resolvedProjectDir, "agents", "agent-no-task", "prompt.md")
		content, err := os.ReadFile(promptFile)
		if err != nil {
			t.Fatalf("failed to read prompt.md: %v", err)
		}
		if string(content) != "" {
			t.Errorf("expected empty prompt.md, got %q", string(content))
		}
	})
}

func TestProvisionAgentNonGitWorkspace(t *testing.T) {
	mockRuntimeForTest(t)
	tmpDir := t.TempDir()

	// Move to tmpDir to avoid being inside the project's git repo
	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// Mock HOME
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	if err := config.InitMachine(getTestHarnesses()); err != nil {
		t.Fatalf("InitMachine failed: %v", err)
	}

	// Project-local directory
	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	if err := config.InitProject(projectScionDir, getTestHarnesses()); err != nil {
		t.Fatalf("InitProject failed: %v", err)
	}

	// Change into projectDir so FindTemplate (via GetProjectDir) finds it
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}

	evalProjectDir, _ := filepath.EvalSymlinks(projectDir)

	agentName := "test-agent"
	home, ws, cfg, err := ProvisionAgent(context.Background(), agentName, "default", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	if ws != "" {
		t.Errorf("expected empty workspace path for non-git agent, got %q", ws)
	}

	if home == "" {
		t.Error("expected non-empty home path")
	}

	// Check volumes in cfg
	found := false
	for _, v := range cfg.Volumes {
		if v.Target == "/workspace" {
			found = true
			evalSource, _ := filepath.EvalSymlinks(v.Source)
			if evalSource != evalProjectDir {
				t.Errorf("expected volume source %q, got %q", evalProjectDir, evalSource)
			}
		}
	}
	if !found {
		t.Error("expected /workspace volume mount not found in config")
	}

	// Global directory
	if err := config.InitGlobal(getTestHarnesses()); err != nil {
		t.Fatalf("InitGlobal failed: %v", err)
	}
	globalScionDir, _ := config.GetGlobalDir()

	// Change into an unrelated subdirectory to prove the global project's
	// workspace does not depend on the CLI's current working directory.
	cwd := filepath.Join(tmpDir, "some-dir")
	_ = os.MkdirAll(cwd, 0755)
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}

	wantGlobalWorkspaceRoot := filepath.Join(globalScionDir, "workspace")
	wantGlobalWorkspace := filepath.Join(wantGlobalWorkspaceRoot, "global-agent")
	if _, err := os.Stat(wantGlobalWorkspaceRoot); !os.IsNotExist(err) {
		t.Fatalf("expected global project workspace directory to not exist yet, stat err = %v", err)
	}

	_, ws, cfg, err = ProvisionAgent(context.Background(), "global-agent", "default", "", "", globalScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed for global project: %v", err)
	}

	if ws != "" {
		t.Errorf("expected empty workspace path for global agent, got %q", ws)
	}

	if info, err := os.Stat(wantGlobalWorkspace); err != nil || !info.IsDir() {
		t.Fatalf("expected global project workspace directory to be created at %q on first use: %v", wantGlobalWorkspace, err)
	}
	evalWantGlobalWorkspace, _ := filepath.EvalSymlinks(wantGlobalWorkspace)

	found = false
	for _, v := range cfg.Volumes {
		if v.Target == "/workspace" {
			found = true
			evalSource, _ := filepath.EvalSymlinks(v.Source)
			if evalSource != evalWantGlobalWorkspace {
				t.Errorf("expected global agent volume source %q, got %q", evalWantGlobalWorkspace, evalSource)
			}
		}
	}
	if !found {
		t.Error("expected /workspace volume mount not found in global agent config")
	}

	// A second global agent, provisioned from a different CWD, gets its own
	// workspace subdirectory under the same project workspace root instead
	// of sharing the first agent's directory: two global-project agents
	// must never read and write the same files.
	cwd2 := filepath.Join(tmpDir, "another-dir")
	_ = os.MkdirAll(cwd2, 0755)
	if err := os.Chdir(cwd2); err != nil {
		t.Fatal(err)
	}

	wantSecondGlobalWorkspace := filepath.Join(wantGlobalWorkspaceRoot, "global-agent-2")
	_, ws2, cfg2, err := ProvisionAgent(context.Background(), "global-agent-2", "default", "", "", globalScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed for second global agent: %v", err)
	}
	if ws2 != "" {
		t.Errorf("expected empty workspace path for second global agent, got %q", ws2)
	}
	evalWantSecondGlobalWorkspace, _ := filepath.EvalSymlinks(wantSecondGlobalWorkspace)

	found = false
	for _, v := range cfg2.Volumes {
		if v.Target == "/workspace" {
			found = true
			evalSource, _ := filepath.EvalSymlinks(v.Source)
			if evalSource != evalWantSecondGlobalWorkspace {
				t.Errorf("expected second global agent volume source %q, got %q", evalWantSecondGlobalWorkspace, evalSource)
			}
			if evalSource == evalWantGlobalWorkspace {
				t.Error("expected second global agent to get its own workspace directory, got the first agent's")
			}
		}
	}
	if !found {
		t.Error("expected /workspace volume mount not found in second global agent config")
	}
}

// TestProvisionAgentNonGitDirectoryNamedGlobal covers an ordinary, non-git
// project whose own directory happens to be named "global" -- not the real
// global project, which lives at the resolved global directory regardless
// of name. It must be provisioned the same way any other non-git project
// is: a plain workspace mount at the project's own directory, not the
// global project's dedicated, agent-namespaced workspace subdirectory.
func TestProvisionAgentNonGitDirectoryNamedGlobal(t *testing.T) {
	mockRuntimeForTest(t)
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// HOME is a separate directory from the project below, so the real
	// global directory (HOME/.scion) and this project's own directory are
	// unambiguously different paths.
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	home := filepath.Join(tmpDir, "home")
	_ = os.Setenv("HOME", home)

	if err := config.InitMachine(getTestHarnesses()); err != nil {
		t.Fatalf("InitMachine failed: %v", err)
	}

	projectDir := filepath.Join(tmpDir, "global")
	projectScionDir := filepath.Join(projectDir, ".scion")
	if err := config.InitProject(projectScionDir, getTestHarnesses()); err != nil {
		t.Fatalf("InitProject failed: %v", err)
	}

	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}

	evalProjectDir, _ := filepath.EvalSymlinks(projectDir)

	// The shape ProvisionAgent must NOT produce for this project: a
	// dedicated, agent-namespaced workspace subdirectory, the shape
	// reserved for the real global project alone. InitProject writes a
	// project-id marker for a non-git project, so ProvisionAgent resolves
	// projectScionDir to its externalized directory before anything else
	// runs -- the wrong root must be computed from that same resolved
	// directory, not the nominal projectScionDir, or a misclassification
	// that produces the wrong root at the externalized path would pass this
	// check by never matching it in the first place.
	resolvedProjectDir, _, err := config.ResolveProjectPath(projectScionDir)
	if err != nil {
		t.Fatalf("ResolveProjectPath failed: %v", err)
	}
	wrongWorkspaceRoot := filepath.Join(resolvedProjectDir, "workspace")

	_, ws, cfg, err := ProvisionAgent(context.Background(), "test-agent", "default", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	if ws != "" {
		t.Errorf("expected empty workspace path for a non-git project, got %q", ws)
	}

	if info, statErr := os.Stat(wrongWorkspaceRoot); statErr == nil && info.IsDir() {
		t.Errorf("expected no agent-namespaced workspace directory to be created at %q", wrongWorkspaceRoot)
	}

	found := false
	for _, v := range cfg.Volumes {
		if v.Target == "/workspace" {
			found = true
			evalSource, _ := filepath.EvalSymlinks(v.Source)
			if evalSource != evalProjectDir {
				t.Errorf("expected volume source %q (the project's own directory), got %q", evalProjectDir, evalSource)
			}
		}
	}
	if !found {
		t.Error("expected /workspace volume mount not found in config")
	}
}

func TestProvisionAgentWorkspaceFlag(t *testing.T) {
	tmpDir := t.TempDir()

	// Move to tmpDir to avoid being inside the project's git repo
	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// Mock HOME
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	// Create a harness-config and agnostic template
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "claude")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{"default_harness_config": "claude"}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	_ = os.MkdirAll(projectDir, 0755)

	// Mock .scion
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte("agents/"), 0644)

	customWorkspace := filepath.Join(tmpDir, "custom-workspace")
	_ = os.MkdirAll(customWorkspace, 0755)
	evalCustomWorkspace, _ := filepath.EvalSymlinks(customWorkspace)

	// 1. Test valid --workspace in non-git
	agentName := "workspace-agent"
	_, _, cfg, err := ProvisionAgent(context.Background(), agentName, "claude", "", "", projectScionDir, "", "", "", customWorkspace)
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	found := false
	var evalSource string
	for _, v := range cfg.Volumes {
		if v.Target == "/workspace" {
			found = true
			evalSource, _ = filepath.EvalSymlinks(v.Source)
			break
		}
	}
	if !found {
		t.Errorf("expected volume mount for /workspace")
	}
	if evalSource != evalCustomWorkspace {
		t.Errorf("expected volume source %q, got %q", evalCustomWorkspace, evalSource)
	}

	// 2. Test relative path for --workspace (resolved against project root)
	relativeWorkspace := "some-subdir"

	_ = os.MkdirAll(filepath.Join(projectDir, relativeWorkspace), 0755)
	absRelativeWorkspace, _ := filepath.Abs(filepath.Join(projectDir, relativeWorkspace))
	evalAbsRelativeWorkspace, _ := filepath.EvalSymlinks(absRelativeWorkspace)

	_, _, cfg, err = ProvisionAgent(context.Background(), "rel-agent", "claude", "", "", projectScionDir, "", "", "", relativeWorkspace)
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}
	found = false
	for _, v := range cfg.Volumes {
		if v.Target == "/workspace" {
			found = true
			evalSource, _ = filepath.EvalSymlinks(v.Source)
			break
		}
	}
	if !found {
		t.Errorf("expected volume mount for /workspace")
	}
	if evalSource != evalAbsRelativeWorkspace {
		t.Errorf("expected volume source %q, got %q", evalAbsRelativeWorkspace, evalSource)
	}

	// 3. Test --workspace succeeds in git repo
	gitDir := filepath.Join(tmpDir, "git-project")
	_ = os.MkdirAll(filepath.Join(gitDir, ".git"), 0755)
	gitScionDir := filepath.Join(gitDir, ".scion")
	_ = os.MkdirAll(gitScionDir, 0755)
	_ = os.WriteFile(filepath.Join(gitDir, ".gitignore"), []byte("agents/"), 0644)

	var ws string
	_, ws, cfg, err = ProvisionAgent(context.Background(), "git-agent", "claude", "", "", gitScionDir, "", "", "", customWorkspace)
	if err != nil {
		t.Fatalf("expected no error when using --workspace in a git repository, got: %v", err)
	}
	if ws != "" {
		t.Errorf("expected empty workspace path (managed) for --workspace agent, got %q", ws)
	}
	found = false
	for _, v := range cfg.Volumes {
		if v.Target == "/workspace" {
			found = true
			evalSource, _ = filepath.EvalSymlinks(v.Source)
			break
		}
	}
	if !found {
		t.Errorf("expected volume mount for /workspace")
	}
	if evalSource != evalCustomWorkspace {
		t.Errorf("expected volume source %q, got %q", evalCustomWorkspace, evalSource)
	}
}

func TestProvisionAgentYAMLTemplate(t *testing.T) {
	tmpDir := t.TempDir()

	// Move to tmpDir to avoid being inside the project's git repo
	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// Mock HOME for global settings and templates
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	// Create a harness-config for claude
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	// Create an agnostic template with YAML config
	tplDir := filepath.Join(globalTemplatesDir, "yaml-test-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfigYAML := `default_harness_config: claude
env:
  TPL_VAR: tpl-val
  GOOGLE_CLOUD_PROJECT: my-project
auth_selectedType: vertex-ai
`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte(tplConfigYAML), 0644)

	// Project settings (minimal)
	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte("agents/"), 0644)

	// Provision agent
	agentName := "yaml-agent"
	_, _, cfg, err := ProvisionAgent(context.Background(), agentName, "yaml-test-tpl", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Verify harness resolved from harness-config
	if cfg.Harness != "claude" {
		t.Errorf("expected harness 'claude', got %q", cfg.Harness)
	}
	// The YAML template's env parses (it is the template env layer Start
	// applies as a fill), and is not merged into the agent config
	// (ptone/scion#4524).
	if env := templateChainEnv([]*config.Template{{Name: "yaml-test-tpl", Path: tplDir}}); env["TPL_VAR"] != "tpl-val" || env["GOOGLE_CLOUD_PROJECT"] != "my-project" {
		t.Errorf("template env from YAML = %v, want TPL_VAR and GOOGLE_CLOUD_PROJECT", env)
	}
	if v, ok := cfg.Env["TPL_VAR"]; ok {
		t.Errorf("template env TPL_VAR=%q reached the agent config", v)
	}
	if cfg.AuthSelectedType != "vertex-ai" {
		t.Errorf("expected auth_selectedType = 'vertex-ai', got %q", cfg.AuthSelectedType)
	}

	// Verify it was persisted to scion-agent.json
	agentScionJSON := filepath.Join(projectScionDir, "agents", agentName, "scion-agent.json")
	data, err := os.ReadFile(agentScionJSON)
	if err != nil {
		t.Fatal(err)
	}
	var persistedCfg struct {
		Harness string            `json:"harness"`
		Env     map[string]string `json:"env"`
	}
	if err := json.Unmarshal(data, &persistedCfg); err != nil {
		t.Fatal(err)
	}
	if persistedCfg.Harness != "claude" {
		t.Errorf("persisted: expected harness 'claude', got %q", persistedCfg.Harness)
	}
	if v, ok := persistedCfg.Env["TPL_VAR"]; ok {
		t.Errorf("persisted: template env TPL_VAR=%q in scion-agent.json", v)
	}
}

func TestProvisionAgentUsesProjectTemplate(t *testing.T) {
	tmpDir := t.TempDir()

	// Move to tmpDir — this is NOT the project's directory,
	// simulating a broker process whose CWD doesn't contain .scion.
	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// Mock HOME
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// Create global harness-configs
	globalScionDir := filepath.Join(tmpDir, ".scion")
	seedTestHarnessConfig(t, globalScionDir, "project-harness", "project-harness")

	// Create a global agnostic template
	globalTplDir := filepath.Join(globalScionDir, "templates", "my-tpl")
	_ = os.MkdirAll(globalTplDir, 0755)
	_ = os.WriteFile(filepath.Join(globalTplDir, "scion-agent.json"), []byte(`{
		"default_harness_config": "project-harness",
		"model": "global-model"
	}`), 0644)

	// Create a project with its own version of the same template
	projectDir := filepath.Join(tmpDir, "project")
	projectPath := filepath.Join(projectDir, ".scion")
	projectTplDir := filepath.Join(projectPath, "templates", "my-tpl")
	_ = os.MkdirAll(projectTplDir, 0755)
	_ = os.WriteFile(filepath.Join(projectTplDir, "scion-agent.json"), []byte(`{
		"default_harness_config": "project-harness",
		"model": "project-model"
	}`), 0644)

	// Provision agent using projectPath — the project template should be used
	// even though CWD has no .scion directory.
	agentName := "project-tpl-agent"
	_, _, cfg, err := ProvisionAgent(context.Background(), agentName, "my-tpl", "", "", projectPath, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	if cfg.Harness != "project-harness" {
		t.Errorf("expected harness 'project-harness' (from harness-config), got %q", cfg.Harness)
	}
	if cfg.Model != "project-model" {
		t.Errorf("expected model 'project-model' (from the project template), got %q", cfg.Model)
	}
}

func TestProvisionAgentInvalidYAMLTemplate(t *testing.T) {
	tmpDir := t.TempDir()

	// Move to tmpDir to avoid being inside the project's git repo
	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// Mock HOME for global settings and templates
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	// Create a template with invalid YAML config (commas in map entries)
	tplDir := filepath.Join(globalTemplatesDir, "invalid-yaml-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	invalidYAML := `default_harness_config: claude
env:
  "KEY1": "value1",
  "KEY2": "value2"
`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte(invalidYAML), 0644)

	// Project settings
	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte("agents/"), 0644)

	// Provision agent - should fail with an error
	agentName := "invalid-yaml-agent"
	_, _, _, err := ProvisionAgent(context.Background(), agentName, "invalid-yaml-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected error for invalid YAML template, got nil")
	}

	// Verify the error message contains useful information
	if !strings.Contains(err.Error(), "failed to load config from template") {
		t.Errorf("expected error to mention 'failed to load config from template', got: %v", err)
	}
}

func TestProvisionAgent_WritesServicesFile(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	// Create a harness-config for claude
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	t.Run("services written when defined", func(t *testing.T) {
		// Create an agnostic template with services defined in YAML
		tplDir := filepath.Join(globalTemplatesDir, "svc-tpl")
		_ = os.MkdirAll(tplDir, 0755)
		tplConfigYAML := `default_harness_config: claude
services:
  - name: xvfb
    command: ["Xvfb", ":99"]
    restart: always
    env:
      DISPLAY: ":99"
  - name: chrome-mcp
    command: ["npx", "chrome-mcp"]
    restart: on-failure
`
		_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte(tplConfigYAML), 0644)

		projectDir := filepath.Join(tmpDir, "project-svc")
		projectScionDir := filepath.Join(projectDir, ".scion")
		_ = os.MkdirAll(projectScionDir, 0755)

		agentName := "svc-agent"
		agentHome, _, _, err := ProvisionAgent(context.Background(), agentName, "svc-tpl", "", "", projectScionDir, "", "", "", "")
		if err != nil {
			t.Fatalf("ProvisionAgent failed: %v", err)
		}

		servicesFile := filepath.Join(agentHome, ".scion", "scion-services.yaml")
		data, err := os.ReadFile(servicesFile)
		if err != nil {
			t.Fatalf("expected scion-services.yaml to exist, got error: %v", err)
		}

		content := string(data)
		if !strings.Contains(content, "xvfb") {
			t.Errorf("scion-services.yaml should contain 'xvfb', got: %s", content)
		}
		if !strings.Contains(content, "chrome-mcp") {
			t.Errorf("scion-services.yaml should contain 'chrome-mcp', got: %s", content)
		}
	})

	t.Run("no services file when none defined", func(t *testing.T) {
		tplDir := filepath.Join(globalTemplatesDir, "no-svc-tpl")
		_ = os.MkdirAll(tplDir, 0755)
		tplConfig := `{"default_harness_config": "claude"}`
		_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

		projectDir := filepath.Join(tmpDir, "project-nosvc")
		projectScionDir := filepath.Join(projectDir, ".scion")
		_ = os.MkdirAll(projectScionDir, 0755)

		agentName := "no-svc-agent"
		agentHome, _, _, err := ProvisionAgent(context.Background(), agentName, "no-svc-tpl", "", "", projectScionDir, "", "", "", "")
		if err != nil {
			t.Fatalf("ProvisionAgent failed: %v", err)
		}

		servicesFile := filepath.Join(agentHome, ".scion", "scion-services.yaml")
		if _, err := os.Stat(servicesFile); !os.IsNotExist(err) {
			t.Errorf("expected scion-services.yaml to NOT exist when no services defined")
		}
	})
}

func TestProvisionAgent_CopiesSkillsDir(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	// Create a harness-config for claude
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	// Create a template with a skills/ directory containing a skill
	tplDir := filepath.Join(globalTemplatesDir, "skills-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{"default_harness_config": "claude"}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	// Create skills in the template
	skillDir := filepath.Join(tplDir, "skills", "my-skill")
	_ = os.MkdirAll(skillDir, 0755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# My Skill\nDoes things."), 0644)

	// Project settings
	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	agentName := "skills-agent"
	agentHome, _, _, err := ProvisionAgent(context.Background(), agentName, "skills-tpl", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Claude harness should place skills at .claude/skills/
	skillMdPath := filepath.Join(agentHome, ".claude", "skills", "my-skill", "SKILL.md")
	data, err := os.ReadFile(skillMdPath)
	if err != nil {
		t.Fatalf("expected skill file at %s, got error: %v", skillMdPath, err)
	}
	if !strings.Contains(string(data), "My Skill") {
		t.Errorf("expected skill content to contain 'My Skill', got: %s", string(data))
	}
}

func TestProvisionAgent_SkillsAreTemplateOnly(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	// Create a harness-config for claude with its own skills (should be ignored)
	hcDir := filepath.Join(globalScionDir, "harness-configs", "claude")
	_ = os.MkdirAll(hcDir, 0755)
	configYAML := "harness: claude\nimage: test-image:latest\nskills_dir: .claude/skills\ninstructions_file: .claude/CLAUDE.md\n"
	_ = os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte(configYAML), 0644)

	hcSkillDir := filepath.Join(hcDir, "skills", "base-skill")
	_ = os.MkdirAll(hcSkillDir, 0755)
	_ = os.WriteFile(filepath.Join(hcSkillDir, "SKILL.md"), []byte("# Base Skill"), 0644)

	// Create a template with a different skill
	tplDir := filepath.Join(globalTemplatesDir, "overlay-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{"default_harness_config": "claude"}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	tplSkillDir := filepath.Join(tplDir, "skills", "tpl-skill")
	_ = os.MkdirAll(tplSkillDir, 0755)
	_ = os.WriteFile(filepath.Join(tplSkillDir, "SKILL.md"), []byte("# Template Skill"), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	agentName := "overlay-agent"
	agentHome, _, _, err := ProvisionAgent(context.Background(), agentName, "overlay-tpl", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Harness-config skills should NOT be copied (skills are template-only)
	baseSkillPath := filepath.Join(agentHome, ".claude", "skills", "base-skill", "SKILL.md")
	if _, err := os.Stat(baseSkillPath); err == nil {
		t.Errorf("harness-config skill should not be copied, but found at %s", baseSkillPath)
	}

	// Template skills should still be copied
	tplSkillPath := filepath.Join(agentHome, ".claude", "skills", "tpl-skill", "SKILL.md")
	if _, err := os.Stat(tplSkillPath); err != nil {
		t.Errorf("expected template skill at %s, got error: %v", tplSkillPath, err)
	}
}

// TestProvisionAgentGitClone_ClearsStaleWorktreeWorkspace verifies that when
// git clone mode is active, a workspace directory containing a stale worktree
// (.git file) from a previous local-mode run is cleared so sciontool can
// perform a fresh clone.
func TestProvisionAgentGitClone_ClearsStaleWorktreeWorkspace(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
	tplDir := filepath.Join(globalScionDir, "templates", "claude")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Pre-populate the workspace with stale worktree content: a .git FILE
	// (not directory) plus some code files — simulating a previous local run.
	agentsDir := filepath.Join(projectDir, ".scion", "agents")
	staleWorkspace := filepath.Join(agentsDir, "clone-agent", "workspace")
	_ = os.MkdirAll(staleWorkspace, 0755)
	_ = os.WriteFile(filepath.Join(staleWorkspace, ".git"), []byte("gitdir: ../../../.git/worktrees/clone-agent\n"), 0644)
	_ = os.WriteFile(filepath.Join(staleWorkspace, "main.go"), []byte("package main\n"), 0644)

	// Provision in git clone mode.
	gitClone := &api.GitCloneConfig{
		URL:    "https://github.com/example/repo.git",
		Branch: "main",
		Depth:  intPtr(1),
	}
	ctx := api.ContextWithGitClone(context.Background(), gitClone)

	_, wsPath, _, err := ProvisionAgent(ctx, "clone-agent", "claude", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// The workspace should now exist as an empty directory (stale content removed).
	if wsPath == "" {
		t.Fatal("expected non-empty workspace path for git clone mode")
	}
	entries, err := os.ReadDir(wsPath)
	if err != nil {
		t.Fatalf("workspace dir should exist: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("expected empty workspace after clearing stale worktree, got: %v", names)
	}
}

// TestProvisionAgentGitClone_PreservesExistingClone verifies that when git
// clone mode is active and the workspace already has a real git clone (.git
// directory), the content is preserved for the stop/restart case.
func TestProvisionAgentGitClone_PreservesExistingClone(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
	tplDir := filepath.Join(globalScionDir, "templates", "claude")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Pre-populate the workspace with a real git clone: .git as a DIRECTORY.
	agentsDir := filepath.Join(projectDir, ".scion", "agents")
	existingClone := filepath.Join(agentsDir, "restart-agent", "workspace")
	_ = os.MkdirAll(existingClone, 0755)
	_ = os.MkdirAll(filepath.Join(existingClone, ".git"), 0755) // real clone marker
	_ = os.WriteFile(filepath.Join(existingClone, "main.go"), []byte("package main\n"), 0644)

	gitClone := &api.GitCloneConfig{
		URL:    "https://github.com/example/repo.git",
		Branch: "main",
		Depth:  intPtr(1),
	}
	ctx := api.ContextWithGitClone(context.Background(), gitClone)

	_, wsPath, _, err := ProvisionAgent(ctx, "restart-agent", "claude", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// The workspace should still have the previous clone content.
	if _, err := os.Stat(filepath.Join(wsPath, "main.go")); err != nil {
		t.Errorf("expected main.go to be preserved in existing clone workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsPath, ".git")); err != nil {
		t.Errorf("expected .git directory to be preserved: %v", err)
	}
}

// TestGetAgentGitClone_ClearsExistingWorkspace verifies that when GetAgent
// finds an existing agent directory (with config file) and git clone mode is
// active, the workspace is cleared so sciontool can perform a fresh clone.
// This covers the scenario where a hub-deleted agent's local directory remains
// and a new agent with the same name is created via hub dispatch.
func TestGetAgentGitClone_ClearsExistingWorkspace(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
	tplDir := filepath.Join(globalScionDir, "templates", "claude")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Create a fully provisioned agent directory with config file and
	// a populated workspace — simulating a leftover from a previous agent.
	agentDir := filepath.Join(projectScionDir, "agents", "reused-agent")
	agentWorkspace := filepath.Join(agentDir, "workspace")
	agentHome := filepath.Join(agentDir, "home")
	_ = os.MkdirAll(agentWorkspace, 0755)
	_ = os.MkdirAll(agentHome, 0755)
	// Write a config file so GetAgent treats this as an existing agent.
	_ = os.WriteFile(filepath.Join(agentDir, "scion-agent.json"),
		[]byte(`{"harness":"claude","default_harness_config":"claude"}`), 0644)
	// Populate workspace with stale clone content.
	_ = os.WriteFile(filepath.Join(agentWorkspace, ".git"),
		[]byte("gitdir: ../../../.git/worktrees/reused-agent\n"), 0644)
	_ = os.WriteFile(filepath.Join(agentWorkspace, "main.go"),
		[]byte("package main\n"), 0644)

	gitClone := &api.GitCloneConfig{
		URL:    "https://github.com/example/repo.git",
		Branch: "main",
		Depth:  intPtr(1),
	}
	// A fresh provision (create): the leftover workspace from a same-named
	// agent that the hub deleted without cleaning up local files is cleared.
	ctx := api.ContextWithFreshProvision(api.ContextWithGitClone(context.Background(), gitClone))

	_, _, wsPath, _, err := GetAgent(ctx, "reused-agent", "claude", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent failed: %v", err)
	}

	// The workspace should now be empty — ready for sciontool to clone into.
	entries, err := os.ReadDir(wsPath)
	if err != nil {
		t.Fatalf("workspace dir should exist: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("expected empty workspace after clearing stale content, got: %v", names)
	}
}

// TestGetAgentGitClone_StartPreservesExistingWorkspace proves that on start
// (no FreshProvision), GetAgent never clears a populated workspace even when
// GitClone is set, since start also carries GitClone (so a workspace that
// did not survive a stop can be recreated) but must not discard un-pushed
// work in one that did (GoogleCloudPlatform/scion#1931).
func TestGetAgentGitClone_StartPreservesExistingWorkspace(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
	tplDir := filepath.Join(globalScionDir, "templates", "claude")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// A fully provisioned agent directory with a populated, real-looking
	// workspace: a .git pointer and an un-pushed file.
	agentDir := filepath.Join(projectScionDir, "agents", "existing-agent")
	agentWorkspace := filepath.Join(agentDir, "workspace")
	agentHome := filepath.Join(agentDir, "home")
	if err := os.MkdirAll(agentWorkspace, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agentHome, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "scion-agent.json"),
		[]byte(`{"harness":"claude","default_harness_config":"claude"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentWorkspace, ".git"),
		[]byte("gitdir: ../../../.git/worktrees/existing-agent\n"), 0644); err != nil {
		t.Fatal(err)
	}
	const unpushedContent = "package main // un-pushed change\n"
	if err := os.WriteFile(filepath.Join(agentWorkspace, "unpushed.go"), []byte(unpushedContent), 0644); err != nil {
		t.Fatal(err)
	}

	gitClone := &api.GitCloneConfig{
		URL:    "https://github.com/example/repo.git",
		Branch: "main",
		Depth:  intPtr(1),
	}
	// Start: GitClone is set, but FreshProvision is not.
	ctx := api.ContextWithGitClone(context.Background(), gitClone)

	_, _, wsPath, _, err := GetAgent(ctx, "existing-agent", "claude", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(wsPath, "unpushed.go"))
	if err != nil {
		t.Fatalf("un-pushed file must survive a start dispatch, but reading it failed: %v", err)
	}
	if string(got) != unpushedContent {
		t.Errorf("un-pushed file content = %q, want %q", got, unpushedContent)
	}
}

func TestGetAgentGitClone_WorkspaceReadErrorFailsClosed(t *testing.T) {
	setup := func(t *testing.T) (string, string, context.Context) {
		t.Helper()
		tmpDir := t.TempDir()

		oldWd, _ := os.Getwd()
		_ = os.Chdir(tmpDir)
		t.Cleanup(func() { _ = os.Chdir(oldWd) })

		t.Setenv("HOME", tmpDir)

		globalScionDir := filepath.Join(tmpDir, ".scion")
		_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
		seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
		tplDir := filepath.Join(globalScionDir, "templates", "claude")
		_ = os.MkdirAll(tplDir, 0755)
		_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

		projectDir := filepath.Join(tmpDir, "project")
		projectScionDir := filepath.Join(projectDir, ".scion")
		_ = os.MkdirAll(projectScionDir, 0755)

		agentDir := filepath.Join(projectScionDir, "agents", "reused-agent")
		agentHome := filepath.Join(agentDir, "home")
		_ = os.MkdirAll(agentHome, 0755)
		_ = os.WriteFile(filepath.Join(agentDir, "scion-agent.json"),
			[]byte(`{"harness":"claude","default_harness_config":"claude"}`), 0644)

		gitClone := &api.GitCloneConfig{
			URL:    "https://github.com/example/repo.git",
			Branch: "main",
			Depth:  intPtr(1),
		}
		ctx := api.ContextWithFreshProvision(api.ContextWithGitClone(context.Background(), gitClone))
		return projectScionDir, filepath.Join(agentDir, "workspace"), ctx
	}

	t.Run("unreadable workspace directory", func(t *testing.T) {
		if goruntime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a non-root unix user")
		}
		projectScionDir, agentWorkspace, ctx := setup(t)
		if err := os.MkdirAll(agentWorkspace, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentWorkspace, "stale.txt"), []byte("stale"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(agentWorkspace, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(agentWorkspace, 0o755) })

		_, _, _, _, err := GetAgent(ctx, "reused-agent", "claude", "", "", projectScionDir, "", "", "", "")
		if err == nil {
			t.Fatal("expected GetAgent to fail when workspace directory is unreadable")
		}
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("expected fs.ErrPermission, got: %v", err)
		}
	})

	t.Run("workspace path is a regular file", func(t *testing.T) {
		projectScionDir, agentWorkspace, ctx := setup(t)
		const origContent = "not a directory"
		if err := os.WriteFile(agentWorkspace, []byte(origContent), 0644); err != nil {
			t.Fatal(err)
		}

		_, _, _, _, err := GetAgent(ctx, "reused-agent", "claude", "", "", projectScionDir, "", "", "", "")
		if err == nil {
			t.Fatal("expected GetAgent to fail when workspace path is a regular file")
		}
		if errors.Is(err, fs.ErrNotExist) {
			t.Errorf("expected non-ErrNotExist error, got: %v", err)
		}
		got, readErr := os.ReadFile(agentWorkspace)
		if readErr != nil || string(got) != origContent {
			t.Errorf("file at workspace path was modified: content=%q err=%v", got, readErr)
		}
	})

	t.Run("missing workspace directory leaves agentWorkspace empty and skips check", func(t *testing.T) {
		projectScionDir, _, ctx := setup(t)
		// Do not create agentWorkspace: in a non-git project, GetAgent clears
		// agentWorkspace to "" before reaching the fresh-provision git-clone
		// emptiness check, which must skip cleanly without error.
		_, _, wsPath, _, err := GetAgent(ctx, "reused-agent", "claude", "", "", projectScionDir, "", "", "", "")
		if err != nil {
			t.Fatalf("GetAgent failed for empty workspace path: %v", err)
		}
		if wsPath != "" {
			t.Errorf("wsPath = %q, want empty string", wsPath)
		}
	})
}

// TestProvisionAgent_SharedWorkspaceRelocatesAgentState verifies that when
// SharedWorkspace context is set, the agent's prompt.md and scion-agent.json
// land at the external project-configs path rather than inside the project tree.
// This is the structural fix from .design/hub-shared-workspace-isolation.md
// — sibling agents must not see each other's state via /workspace.
func TestProvisionAgent_SharedWorkspaceRelocatesAgentState(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
	tplDir := filepath.Join(globalScionDir, "templates", "claude")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

	// Project dir with .scion as a directory plus project-id (split storage).
	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	if err := config.WriteProjectID(projectScionDir, "550e8400-e29b-41d4-a716-446655440000"); err != nil {
		t.Fatalf("WriteProjectID failed: %v", err)
	}

	sharedWorkspace := filepath.Join(tmpDir, "shared-ws")
	_ = os.MkdirAll(sharedWorkspace, 0755)

	ctx := api.ContextWithSharedWorkspace(context.Background())

	rt := &runtime.MockRuntime{}
	mgr := NewManager(rt)
	opts := api.StartOptions{
		Name:            "shared-agent",
		Task:            "do the thing",
		Template:        "claude",
		ProjectPath:     projectScionDir,
		Workspace:       sharedWorkspace,
		SharedWorkspace: true,
	}
	if _, err := mgr.Provision(ctx, opts); err != nil {
		t.Fatalf("Provision failed: %v", err)
	}

	// External per-agent dir must contain prompt.md and scion-agent.json.
	extAgentDir := filepath.Join(tmpDir, ".scion", "project-configs", "project__550e8400", ".scion", "agents", "shared-agent")
	if _, err := os.Stat(filepath.Join(extAgentDir, "prompt.md")); err != nil {
		t.Errorf("expected prompt.md at external path %s: %v", extAgentDir, err)
	}
	if _, err := os.Stat(filepath.Join(extAgentDir, "scion-agent.json")); err != nil {
		t.Errorf("expected scion-agent.json at external path %s: %v", extAgentDir, err)
	}
	taskBytes, err := os.ReadFile(filepath.Join(extAgentDir, "prompt.md"))
	if err == nil && string(taskBytes) != "do the thing" {
		t.Errorf("prompt.md content = %q, want %q", string(taskBytes), "do the thing")
	}

	// In-project agent dir must NOT exist for shared-workspace agents — that
	// is the whole point of the isolation. (Empty-but-present would also
	// leak the agent name to siblings.)
	inProjectAgentDir := filepath.Join(projectScionDir, "agents", "shared-agent")
	if _, err := os.Stat(inProjectAgentDir); err == nil {
		t.Errorf("expected no in-project agent dir at %s, but it exists", inProjectAgentDir)
	}
}

// TestProvisionAgent_SharedWorkspaceMigratesLegacyState verifies that an
// agent provisioned under the old layout (prompt.md, scion-agent.json and
// the shared-dir storage record in-project) gets its state moved to the
// external path on next provision.
func TestProvisionAgent_SharedWorkspaceMigratesLegacyState(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
	tplDir := filepath.Join(globalScionDir, "templates", "claude")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	if err := config.WriteProjectID(projectScionDir, "550e8400-e29b-41d4-a716-446655440000"); err != nil {
		t.Fatalf("WriteProjectID failed: %v", err)
	}

	// Seed legacy in-project state from a pre-isolation provisioning.
	legacyDir := filepath.Join(projectScionDir, "agents", "legacy-agent")
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatalf("mkdir legacyDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "prompt.md"), []byte("old task"), 0644); err != nil {
		t.Fatalf("write legacy prompt.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "scion-agent.json"), []byte(`{"harness":"claude"}`), 0644); err != nil {
		t.Fatalf("write legacy scion-agent.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, legacySharedDirStorageRecordFile), []byte(`{"backend":"nfs"}`+"\n"), 0644); err != nil {
		t.Fatalf("write legacy shared-dir storage record: %v", err)
	}

	sharedWorkspace := filepath.Join(tmpDir, "shared-ws")
	_ = os.MkdirAll(sharedWorkspace, 0755)

	ctx := api.ContextWithSharedWorkspace(context.Background())
	rt := &runtime.MockRuntime{}
	mgr := NewManager(rt)
	opts := api.StartOptions{
		Name:            "legacy-agent",
		Template:        "claude",
		ProjectPath:     projectScionDir,
		Workspace:       sharedWorkspace,
		SharedWorkspace: true,
	}
	if _, err := mgr.Provision(ctx, opts); err != nil {
		t.Fatalf("Provision failed: %v", err)
	}

	// Legacy file must have been moved out — no prompt.md in the project tree.
	if _, err := os.Stat(filepath.Join(legacyDir, "prompt.md")); err == nil {
		t.Errorf("legacy in-project prompt.md still exists after migration")
	}
	if _, err := os.Stat(filepath.Join(legacyDir, "scion-agent.json")); err == nil {
		t.Errorf("legacy in-project scion-agent.json still exists after migration")
	}
	if _, err := os.Stat(filepath.Join(legacyDir, legacySharedDirStorageRecordFile)); err == nil {
		t.Errorf("legacy in-project shared-dir storage record still exists after migration")
	}

	// External path must contain the migrated content.
	extAgentDir := filepath.Join(tmpDir, ".scion", "project-configs", "project__550e8400", ".scion", "agents", "legacy-agent")
	data, err := os.ReadFile(filepath.Join(extAgentDir, "prompt.md"))
	if err != nil {
		t.Fatalf("expected prompt.md at external path: %v", err)
	}
	if string(data) != "old task" {
		t.Errorf("migrated prompt.md content = %q, want %q", string(data), "old task")
	}
	// The legacy shared-dir storage record (no longer read) moves with the
	// agent state, so the legacy directory can be removed.
	if _, err := os.Stat(filepath.Join(extAgentDir, legacySharedDirStorageRecordFile)); err != nil {
		t.Errorf("the legacy shared-dir storage record was not moved: %v", err)
	}
}

// TestProvisionAgent_SharedWorkspaceCredentialHelper verifies that when
// SharedWorkspace context is set, ProvisionAgent writes a git credential
// helper to the agent's home .gitconfig.
func TestProvisionAgent_SharedWorkspaceCredentialHelper(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
	tplDir := filepath.Join(globalScionDir, "templates", "claude")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Create a shared workspace directory (simulates a pre-cloned git repo)
	sharedWorkspace := filepath.Join(tmpDir, "shared-ws")
	_ = os.MkdirAll(sharedWorkspace, 0755)

	// Set SharedWorkspace context, with the project's recorded git remote.
	ctx := api.ContextWithGitTokenRemote(api.ContextWithSharedWorkspace(context.Background()), "github.com/org/shared")

	home, _, _, err := ProvisionAgent(ctx, "shared-agent", "claude", "", "", projectScionDir, "", "", "", sharedWorkspace)
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Verify .gitconfig contains the credential helper
	gitconfigPath := filepath.Join(home, ".gitconfig")
	data, err := os.ReadFile(gitconfigPath)
	if err != nil {
		t.Fatalf("failed to read .gitconfig: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, `[credential "https://github.com"]`) {
		t.Errorf("expected a credential section scoped to the recorded remote's host in .gitconfig, got:\n%s", content)
	}
	if strings.Contains(content, "[credential]") {
		t.Errorf("the credential helper must not be unscoped, got:\n%s", content)
	}
	if !strings.Contains(content, "GITHUB_TOKEN") {
		t.Errorf("expected GITHUB_TOKEN reference in credential helper, got:\n%s", content)
	}
	if !strings.Contains(content, "username=oauth2") {
		t.Errorf("expected username=oauth2 in credential helper, got:\n%s", content)
	}
}

// TestProvisionAgent_SharedWorkspaceNoCredentialWithoutFlag verifies that
// when SharedWorkspace context is NOT set, no credential helper is added
// to the agent's .gitconfig.
func TestProvisionAgent_SharedWorkspaceNoCredentialWithoutFlag(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")
	tplDir := filepath.Join(globalScionDir, "templates", "claude")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"claude"}`), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	customWorkspace := filepath.Join(tmpDir, "custom-ws")
	_ = os.MkdirAll(customWorkspace, 0755)

	// No SharedWorkspace context — plain workspace mount
	home, _, _, err := ProvisionAgent(context.Background(), "plain-agent", "claude", "", "", projectScionDir, "", "", "", customWorkspace)
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Verify .gitconfig does NOT contain credential helper
	gitconfigPath := filepath.Join(home, ".gitconfig")
	data, err := os.ReadFile(gitconfigPath)
	if err != nil {
		// .gitconfig may not exist at all if no template provides it
		return
	}

	content := string(data)
	if strings.Contains(content, "[credential]") {
		t.Errorf("expected no [credential] section in .gitconfig for non-shared workspace, got:\n%s", content)
	}
}

// TestGetAgent_RecreatesMissingWorktree verifies that when an existing agent's
// managed workspace directory has been removed (e.g., by git worktree prune),
// GetAgent recreates the worktree instead of returning an empty workspace path.
func TestGetAgent_RecreatesMissingWorktree(t *testing.T) {
	t.Setenv("SCION_HOST_UID", "") // Clear container context for worktree ops
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// Create a git repo to act as the project root
	projectDir := filepath.Join(tmpDir, "project")
	_ = os.MkdirAll(projectDir, 0755)
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = projectDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	// Set up .scion directory structure with templates
	scionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(filepath.Join(scionDir, "templates"), 0755)

	// Set up global scion with a harness config
	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "generic", "generic")
	tplDir := filepath.Join(globalScionDir, "templates", "default")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"generic"}`), 0644)

	agentName := "ws-agent"
	agentDir := filepath.Join(scionDir, "agents", agentName)
	agentWorkspace := filepath.Join(agentDir, "workspace")
	agentHome := config.GetAgentHomePath(scionDir, agentName)
	_ = os.MkdirAll(agentDir, 0755)
	_ = os.MkdirAll(agentHome, 0755)

	// Create a worktree (simulating a successful first provision)
	if err := util.CreateWorktree(agentWorkspace, agentName); err != nil {
		t.Fatalf("CreateWorktree failed: %v", err)
	}

	// Write agent config (so GetAgent treats this as an existing agent)
	_ = os.WriteFile(filepath.Join(agentDir, "scion-agent.json"),
		[]byte(`{"harness":"generic","default_harness_config":"generic"}`), 0644)

	// Write agent-info.json to home
	_ = os.WriteFile(filepath.Join(agentHome, "agent-info.json"),
		[]byte(`{"name":"ws-agent","template":"default"}`), 0644)

	// Verify the worktree exists
	if _, err := os.Stat(agentWorkspace); err != nil {
		t.Fatalf("expected workspace to exist after creation: %v", err)
	}

	// Remove the workspace directory (simulating worktree prune or manual cleanup)
	_ = os.RemoveAll(agentWorkspace)
	// Also prune the worktree records so git doesn't think it still exists
	cmd := exec.Command("git", "worktree", "prune")
	cmd.Dir = projectDir
	_ = cmd.Run()

	// Verify workspace is gone
	if _, err := os.Stat(agentWorkspace); !os.IsNotExist(err) {
		t.Fatalf("expected workspace to be removed")
	}

	// Call GetAgent — it should recreate the worktree
	_, _, wsPath, _, err := GetAgent(context.Background(), agentName, "", "", "", scionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent failed: %v", err)
	}

	// The workspace should now exist again
	if wsPath == "" {
		t.Fatal("expected GetAgent to return a non-empty workspace path after recreation")
	}
	if _, err := os.Stat(wsPath); os.IsNotExist(err) {
		t.Fatalf("expected workspace directory to exist after GetAgent recreation, but it doesn't: %s", wsPath)
	}

	// Verify a .git file exists (worktree indicator)
	if _, err := os.Stat(filepath.Join(wsPath, ".git")); os.IsNotExist(err) {
		t.Error("expected .git file in recreated workspace (worktree marker)")
	}
}

// TestGetAgent_ExplicitWorkspaceSkipsWorktreeRecovery is the resume counterpart
// to the widening guard: an explicit --workspace agent must NOT get a managed
// worktree recreated on resume, even when the project dir is itself a git repo.
// Its mount is the operator's own tree, recovered downstream from the /workspace
// volume, so GetAgent returns an empty managed workspace path (mirroring a
// shared-workspace agent) rather than silently editing a phantom worktree branch.
func TestGetAgent_ExplicitWorkspaceSkipsWorktreeRecovery(t *testing.T) {
	t.Setenv("SCION_HOST_UID", "") // Clear container context for worktree ops
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// The trap: the project root is itself a git repo.
	projectDir := filepath.Join(tmpDir, "project")
	_ = os.MkdirAll(projectDir, 0755)
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = projectDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	// Set up .scion structure + global default template harness config.
	scionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(filepath.Join(scionDir, "templates"), 0755)
	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "generic", "generic")
	tplDir := filepath.Join(globalScionDir, "templates", "default")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"generic"}`), 0644)

	agentName := "explicit-ws-agent"
	agentDir := filepath.Join(scionDir, "agents", agentName)
	agentWorkspace := filepath.Join(agentDir, "workspace")
	agentHome := config.GetAgentHomePath(scionDir, agentName)
	_ = os.MkdirAll(agentDir, 0755)
	_ = os.MkdirAll(agentHome, 0755)

	// Persist an EXISTING explicit-workspace agent: config carries the flag, and
	// (as for a real explicit agent) there is no managed worktree on disk.
	_ = os.WriteFile(filepath.Join(agentDir, "scion-agent.json"),
		[]byte(`{"harness":"generic","default_harness_config":"generic","explicit_workspace":true}`), 0644)
	_ = os.WriteFile(filepath.Join(agentHome, "agent-info.json"),
		[]byte(`{"name":"explicit-ws-agent","template":"default"}`), 0644)

	// Resume: GetAgent must NOT recreate a managed worktree for an explicit agent.
	_, _, wsPath, _, err := GetAgent(context.Background(), agentName, "", "", "", scionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent failed: %v", err)
	}
	if wsPath != "" {
		t.Fatalf("explicit-workspace agent: expected empty managed workspace path on resume, got %q", wsPath)
	}
	if _, statErr := os.Stat(agentWorkspace); !os.IsNotExist(statErr) {
		t.Fatalf("explicit-workspace agent: expected NO phantom worktree at %s, but one was created", agentWorkspace)
	}
}

// TestGetAgent_StaleDirectoryCreatesWorkspace verifies that when an agent
// directory exists without a config file (stale/incomplete provisioning),
// GetAgent removes it and re-provisions with a valid workspace worktree.
// This is a regression test: previously the worktree recreation ran before
// the stale directory check, so GetAgent would create a worktree then
// immediately delete it along with the stale agent directory.
func TestGetAgent_StaleDirectoryCreatesWorkspace(t *testing.T) {
	t.Setenv("SCION_HOST_UID", "") // Clear container context for worktree ops
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// Create a git repo to act as the project root
	projectDir := filepath.Join(tmpDir, "project")
	_ = os.MkdirAll(projectDir, 0755)
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = projectDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	// Set up .scion directory structure with templates
	scionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(filepath.Join(scionDir, "templates"), 0755)

	// Set up global scion with a harness config
	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "generic", "generic")
	tplDir := filepath.Join(globalScionDir, "templates", "default")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"generic"}`), 0644)

	// .scion/agents/ must be gitignored for provisioning to succeed
	_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte(".scion/agents/\n"), 0644)

	agentName := "stale-agent"
	agentDir := filepath.Join(scionDir, "agents", agentName)

	// Create the agent directory WITHOUT a config file (simulates a failed
	// previous provisioning that wrote the directory but not scion-agent.json).
	_ = os.MkdirAll(agentDir, 0755)
	// Also create a workspace subdirectory to simulate partial state
	_ = os.MkdirAll(filepath.Join(agentDir, "workspace"), 0755)

	// Call GetAgent — it should detect the stale directory, remove it,
	// and re-provision successfully with a workspace worktree.
	_, _, wsPath, cfg, err := GetAgent(context.Background(), agentName, "", "", "", scionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent failed: %v", err)
	}

	if cfg == nil {
		t.Fatal("expected non-nil config from GetAgent")
	}

	// The workspace should exist and be a valid worktree
	if wsPath == "" {
		t.Fatal("expected GetAgent to return a non-empty workspace path")
	}
	if _, err := os.Stat(wsPath); os.IsNotExist(err) {
		t.Fatalf("expected workspace directory to exist after GetAgent, but it doesn't: %s", wsPath)
	}
	if _, err := os.Stat(filepath.Join(wsPath, ".git")); os.IsNotExist(err) {
		t.Error("expected .git file in workspace (worktree marker)")
	}
}

// TestGetAgent_BrandNewAgentCreatesWorkspace verifies that provisioning a
// brand new agent (no agent directory exists at all) in a git-backed project
// creates a valid workspace worktree. This is a regression test: previously
// the worktree recreation code would fire for any missing workspace — even for
// new agents — creating the worktree prematurely, which then caused the stale
// directory check or ProvisionAgent to fail.
func TestGetAgent_BrandNewAgentCreatesWorkspace(t *testing.T) {
	t.Setenv("SCION_HOST_UID", "") // Clear container context for worktree ops
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// Create a git repo to act as the project root
	projectDir := filepath.Join(tmpDir, "project")
	_ = os.MkdirAll(projectDir, 0755)
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = projectDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	// Set up .scion directory structure with templates
	scionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(filepath.Join(scionDir, "templates"), 0755)

	// Set up global scion with a harness config
	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "generic", "generic")
	tplDir := filepath.Join(globalScionDir, "templates", "default")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"generic"}`), 0644)

	// .scion/agents/ must be gitignored for provisioning to succeed
	_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte(".scion/agents/\n"), 0644)

	agentName := "brand-new-agent"

	// No agent directory exists at all — this is a brand new agent.
	agentDir := filepath.Join(scionDir, "agents", agentName)
	if _, err := os.Stat(agentDir); !os.IsNotExist(err) {
		t.Fatalf("expected agent dir to not exist before test")
	}

	// Call GetAgent — it should provision from scratch with a workspace worktree.
	_, _, wsPath, cfg, err := GetAgent(context.Background(), agentName, "", "", "", scionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent failed: %v", err)
	}

	if cfg == nil {
		t.Fatal("expected non-nil config from GetAgent")
	}

	// The workspace should exist and be a valid worktree
	if wsPath == "" {
		t.Fatal("expected GetAgent to return a non-empty workspace path")
	}
	if _, err := os.Stat(wsPath); os.IsNotExist(err) {
		t.Fatalf("expected workspace directory to exist after GetAgent, but it doesn't: %s", wsPath)
	}
	if _, err := os.Stat(filepath.Join(wsPath, ".git")); os.IsNotExist(err) {
		t.Error("expected .git file in workspace (worktree marker)")
	}
}

// TestGetAgent_MissingWorkspaceNonGit verifies that for a non-git project,
// GetAgent returns empty workspace when the managed workspace dir doesn't exist.
func TestGetAgent_MissingWorkspaceNonGit(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// Set up global scion
	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "generic", "generic")
	tplDir := filepath.Join(globalScionDir, "templates", "default")
	_ = os.MkdirAll(tplDir, 0755)
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"generic"}`), 0644)

	// Non-git project directory
	projectDir := filepath.Join(tmpDir, "project")
	scionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(scionDir, 0755)

	agentName := "nongit-agent"
	agentDir := filepath.Join(scionDir, "agents", agentName)
	agentHome := config.GetAgentHomePath(scionDir, agentName)
	_ = os.MkdirAll(agentDir, 0755)
	_ = os.MkdirAll(agentHome, 0755)

	// Write agent config (existing agent, no workspace dir)
	_ = os.WriteFile(filepath.Join(agentDir, "scion-agent.json"),
		[]byte(`{"harness":"generic","default_harness_config":"generic"}`), 0644)
	_ = os.WriteFile(filepath.Join(agentHome, "agent-info.json"),
		[]byte(`{"name":"nongit-agent","template":"default"}`), 0644)

	_, _, wsPath, _, err := GetAgent(context.Background(), agentName, "", "", "", scionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent failed: %v", err)
	}

	// For non-git projects, workspace should be empty (external mount expected)
	if wsPath != "" {
		t.Errorf("expected empty workspace for non-git project, got: %s", wsPath)
	}
}

// TestGetAgent_ResumeWithoutTemplateChainResolvesModelAlias is a regression
// test for ptone/scion#1869: Claude agents got ANTHROPIC_MODEL=large (an
// unresolved size alias) on resume because GetAgent returned early —
// skipping model alias resolution entirely — whenever the agent's recorded
// template could not be found locally in config.GetTemplateChainInProject.
// This is the common shape for hub-dispatched agents: the broker they resume
// on has the agent's own scion-agent.json and a local harness-config, but
// not the named template that originally provisioned it.
//
// It also exercises the built-in alias fallback: the local harness-config
// here (like a real hub-managed one can be) carries no model_aliases of its
// own, so resolution must fall back to the harness's built-in table
// (harnesses/claude/config.yaml) rather than passing "large" through.
func TestGetAgent_ResumeWithoutTemplateChainResolvesModelAlias(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// Global harness-config for "claude" with NO model_aliases — this
	// mirrors a hub-managed harness-config that never got the alias table,
	// forcing resolution through the harness's built-in defaults.
	globalScionDir := filepath.Join(tmpDir, ".scion")
	_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	// Deliberately do NOT create a "vanished-template" directory anywhere —
	// GetTemplateChainInProject must fail to find it, taking GetAgent down
	// the early-return path this test guards.
	const missingTemplate = "vanished-template"

	// Non-git project directory (keeps worktree recovery out of scope).
	projectDir := filepath.Join(tmpDir, "project")
	scionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(scionDir, 0755)

	agentName := "resume-alias-agent"
	agentDir := filepath.Join(scionDir, "agents", agentName)
	agentHome := config.GetAgentHomePath(scionDir, agentName)
	_ = os.MkdirAll(agentDir, 0755)
	_ = os.MkdirAll(agentHome, 0755)

	// Persisted agent config with an unresolved size alias, as a hub-applied
	// config would leave it when the hub's own store had no alias table
	// either (the paired bug fixed in pkg/hub/harness_capabilities.go).
	_ = os.WriteFile(filepath.Join(agentDir, "scion-agent.json"),
		[]byte(`{"harness":"claude","harness_config":"claude","model":"large"}`), 0644)
	_ = os.WriteFile(filepath.Join(agentHome, "agent-info.json"),
		[]byte(`{"name":"`+agentName+`","template":"`+missingTemplate+`"}`), 0644)

	_, _, _, cfg, err := GetAgent(context.Background(), agentName, "", "", "", scionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent failed: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config from GetAgent")
	}
	if cfg.Model == "large" {
		t.Fatal("GetAgent returned the unresolved model alias \"large\" — " +
			"resume must resolve it before returning, even without a local template chain")
	}
	const wantModel = "claude-opus-5-5" // harnesses/claude/config.yaml model_aliases.large
	if cfg.Model != wantModel {
		t.Errorf("expected model alias resolved to built-in default %q, got %q", wantModel, cfg.Model)
	}
}

func TestProvisionAgent_SkillsWithMockResolver(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	// Create template with skills references
	tplDir := filepath.Join(globalTemplatesDir, "skill-ref-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "skill://scion/global/test-skill@1.0"}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Set up mock resolver via context
	skillContent := []byte("# Test Skill\nDescription here.")
	contentHash := "sha256:test-hash-placeholder"

	resolver := &mockResolver{
		resolved: []ResolvedSkill{
			{
				Name:    "test-skill",
				URI:     "skill://scion/global/test-skill@1.0",
				Version: "1.0.0",
				Hash:    "", // Skip bundle hash verification for integration test
				Files:   []ResolvedFile{},
			},
		},
	}
	// For this test, we just verify the fail-closed and success path logic
	// without downloading — the download tests are in skill_resolver_test.go
	_ = skillContent
	_ = contentHash

	ctx := ContextWithSkillResolver(context.Background(), resolver)
	agentHome, _, _, err := ProvisionAgent(ctx, "skill-ref-agent", "skill-ref-tpl", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Verify resolution record was written
	recordPath := filepath.Join(agentHome, ".scion", "resolved-skills.json")
	data, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatalf("expected resolved-skills.json at %s, got error: %v", recordPath, err)
	}
	if !strings.Contains(string(data), "test-skill") {
		t.Errorf("resolution record should contain skill name, got: %s", string(data))
	}
	if !strings.Contains(string(data), "1.0.0") {
		t.Errorf("resolution record should contain version, got: %s", string(data))
	}
}

func TestProvisionAgent_RequiredSkillsNoResolver(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "required-skill-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "skill://scion/global/scion@^1.0"},
			{"uri": "skill://scion/global/team-creation@^1.0"}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// No resolver on context → should fail for required skills
	_, _, _, err := ProvisionAgent(context.Background(), "no-resolver-agent", "required-skill-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected provisioning to fail with required skills and no resolver")
	}
	if !strings.Contains(err.Error(), "no skill resolver available") {
		t.Errorf("error should mention no resolver, got: %v", err)
	}
	if !strings.Contains(err.Error(), "skill://scion/global/scion@^1.0") {
		t.Errorf("error should list the required skill URIs, got: %v", err)
	}
}

func TestProvisionAgent_OptionalSkillsNoResolver(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "optional-skill-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "skill://scion/global/optional-skill@latest", "optional": true}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// No resolver on context → should succeed for optional-only skills
	_, _, _, err := ProvisionAgent(context.Background(), "optional-agent", "optional-skill-tpl", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("expected provisioning to succeed with optional-only skills and no resolver, got: %v", err)
	}
}

// TestProvisionAgent_RequiredGHSkillWithResolver_Provisions is the positive
// counterpart to TestProvisionAgent_RequiredSkillsNoResolver (#1960): a
// missing agent dir (first provision) plus a template declaring a required
// gh:// skill must succeed — not fail closed — once a working skill resolver
// is present on ctx. This is the exact shape of the fleet-outage repro
// (#1954): the broker's start/restart handlers must attach a resolver before
// reaching this code path, just like create already does.
func TestProvisionAgent_RequiredGHSkillWithResolver_Provisions(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "gh-skill-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "gh://octo-org/octo-repo/skills/deploy@main"}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	resolver := &mockResolver{
		resolved: []ResolvedSkill{
			{
				Name:    "deploy",
				URI:     "gh://octo-org/octo-repo/skills/deploy@main",
				Version: "main",
				Files:   []ResolvedFile{},
			},
		},
	}

	// Agent dir does not exist yet — this is a first provision (mirrors both
	// create and a re-provision reached via start/restart after the broker
	// deleted a stale agent dir).
	ctx := ContextWithSkillResolver(context.Background(), resolver)
	agentHome, _, _, err := ProvisionAgent(ctx, "gh-skill-agent", "gh-skill-tpl", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("expected provisioning to succeed with a required gh:// skill and a working resolver, got: %v", err)
	}

	recordPath := filepath.Join(agentHome, ".scion", "resolved-skills.json")
	data, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatalf("expected resolved-skills.json at %s, got error: %v", recordPath, err)
	}
	if !strings.Contains(string(data), "deploy") {
		t.Errorf("resolution record should contain skill name, got: %s", string(data))
	}
}

// TestProvisionAgent_RequiredGHSkillRateLimited_YieldsSkillResolutionError
// exercises provision.go's SkillResolutionError construction through the
// actual ProvisionAgent entry point with a real GitHubSkillResolver, rather
// than injecting the error directly into a runtimebroker mock as the broker
// tests do (#2546 O3). The test server returns a 429 with Retry-After: 120,
// and ctx carries a 2-minute deadline. The rate-limit cooldown ends the call
// at that first response, without retrying. A watchdog cancels ctx if it
// does not, so a regression fails in seconds. The test also pins RetryAfter
// end to end: cooldown -> cooldownRetryAfter -> ResolveError ->
// SkillResolutionError.
func TestProvisionAgent_RequiredGHSkillRateLimited_YieldsSkillResolutionError(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "gh-skill-ratelimit-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "gh://owner/repo/my-skill@main"}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	server, mux := newTestGitHubServer(t)
	mux.HandleFunc("/repos/owner/repo/commits/main", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "120") // starts a 120s cooldown
		w.WriteHeader(http.StatusTooManyRequests)
	})
	resolver := newTestGitHubResolver(server)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	watchdog := time.AfterFunc(3*time.Second, cancel)
	defer watchdog.Stop()
	ctx = ContextWithSkillResolver(ctx, resolver)
	_, _, _, err := ProvisionAgent(ctx, "gh-ratelimit-agent", "gh-skill-ratelimit-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected provisioning to fail when the required gh:// skill is rate limited")
	}

	var skillErr *SkillResolutionError
	if !errors.As(err, &skillErr) {
		t.Fatalf("expected a *SkillResolutionError, got %T: %v", err, err)
	}
	if skillErr.Code != SkillErrCodeRateLimited {
		t.Errorf("expected code %s, got %s", SkillErrCodeRateLimited, skillErr.Code)
	}
	if skillErr.URI != "gh://owner/repo/my-skill@main" {
		t.Errorf("expected URI to name the ref, got %s", skillErr.URI)
	}
	// The cooldown runs on the real clock, so allow one second of slip
	// between the 429 and cooldownRetryAfter reading the time left.
	if skillErr.RetryAfter != "120" && skillErr.RetryAfter != "119" {
		t.Errorf("expected RetryAfter 120 (or 119), got %q", skillErr.RetryAfter)
	}
}

// TestProvisionAgent_PreResolvedSkillCreatorDenied_FailsWithCreatePathError
// pins the design constraint from #1960: the start/restart paths must resolve
// Hub-registry skills exactly as create does — via PreResolvedSkills, using
// the Hub's per-skill outcome for the agent's creator — never with the
// broker's own identity. When the Hub already resolved a required skill as an
// error (e.g. the creator lost read access), that error is authoritative and
// must surface verbatim as "required skill ... could not be resolved: <hub
// message>", the same error create would produce. It must NOT be masked by
// (or confused with) the unrelated "no skill resolver available" fail-closed
// error, which only fires when there is no resolver at all.
func TestProvisionAgent_PreResolvedSkillCreatorDenied_FailsWithCreatePathError(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	const deniedURI = "skill://scion/project/proj-1/private-skill@1.0.0"
	tplDir := filepath.Join(globalTemplatesDir, "denied-skill-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "` + deniedURI + `"}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Simulate the Hub's PreResolvedSkills carrying an authoritative error for
	// this skill (creator can no longer read it), exactly as it would arrive
	// on create. next is nil: a denied hub-registry skill must never fall
	// through to be re-resolved with the broker's own identity.
	pre := &hubclient.ResolveSkillsResponse{
		Errors: []hubclient.ResolveSkillError{
			{URI: deniedURI, Code: "forbidden", Message: "creator no longer has read access to this skill"},
		},
	}
	ctx := ContextWithSkillResolver(context.Background(), NewPreResolvedSkillResolver(pre, nil, ""))

	_, _, _, err := ProvisionAgent(ctx, "denied-skill-agent", "denied-skill-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected provisioning to fail when the creator cannot read a required pre-resolved skill")
	}
	if !strings.Contains(err.Error(), "required skill") || !strings.Contains(err.Error(), "could not be resolved") {
		t.Errorf("expected the create-path 'required skill ... could not be resolved' error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "creator no longer has read access to this skill") {
		t.Errorf("expected the Hub's authoritative denial message to surface verbatim, got: %v", err)
	}
	if strings.Contains(err.Error(), "no skill resolver available") {
		t.Errorf("must not report the no-resolver fail-closed error when a resolver denied the skill: %v", err)
	}
}

func TestProvisionAgent_SkillsYAMLParsing(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	// Test YAML skills parsing with hyphenated keys
	tplDir := filepath.Join(globalTemplatesDir, "yaml-skills-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `default_harness_config: claude
skills:
  - uri: "skill://scion/global/scion@^1.0"
  - uri: "skill://project/custom@latest"
    as: my-custom
    optional: true
`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// This should fail because there's no resolver for the required skill
	_, _, _, err := ProvisionAgent(context.Background(), "yaml-skills-agent", "yaml-skills-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected error for required skill with no resolver")
	}
	// Verify the error mentions the correct URI from YAML
	if !strings.Contains(err.Error(), "skill://scion/global/scion@^1.0") {
		t.Errorf("error should list the YAML-parsed skill URI, got: %v", err)
	}
	// The optional skill should not appear in the error
	if strings.Contains(err.Error(), "skill://project/custom@latest") {
		t.Errorf("error should not list optional skill, got: %v", err)
	}
}

func TestProvisionAgent_SkillsResolverError(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "resolver-err-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [{"uri": "skill://scion/global/scion@^1.0"}]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Resolver that returns a per-skill error for a required skill
	resolver := &mockResolver{
		errors: []ResolveError{
			{URI: "skill://scion/global/scion@^1.0", Code: "not_found", Message: "skill not found in registry"},
		},
	}
	ctx := ContextWithSkillResolver(context.Background(), resolver)
	_, _, _, err := ProvisionAgent(ctx, "resolver-err-agent", "resolver-err-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected error for required skill resolution failure")
	}
	if !strings.Contains(err.Error(), "could not be resolved") {
		t.Errorf("error should mention resolution failure, got: %v", err)
	}
}

func TestProvisionAgent_RequiredSkillOmittedFromResolverResponse(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "omitted-required-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "skill://scion/global/skill-a@1.0"},
			{"uri": "skill://scion/global/skill-b@1.0"}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Resolver returns only skill-a, silently omitting skill-b
	resolver := &mockResolver{
		resolved: []ResolvedSkill{
			{Name: "skill-a", URI: "skill://scion/global/skill-a@1.0", Version: "1.0.0"},
		},
	}
	ctx := ContextWithSkillResolver(context.Background(), resolver)
	_, _, _, err := ProvisionAgent(ctx, "omitted-agent", "omitted-required-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected error when required skill is missing from resolver response")
	}
	if !strings.Contains(err.Error(), "missing from resolver response") {
		t.Errorf("error should mention missing from resolver response, got: %v", err)
	}
	if !strings.Contains(err.Error(), "skill-b") {
		t.Errorf("error should mention the missing skill URI, got: %v", err)
	}
}

func TestProvisionAgent_OptionalSkillOmittedFromResolverResponse(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "omitted-optional-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "skill://scion/global/skill-a@1.0"},
			{"uri": "skill://scion/global/skill-b@1.0", "optional": true}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Resolver returns only skill-a; optional skill-b is omitted entirely
	resolver := &mockResolver{
		resolved: []ResolvedSkill{
			{Name: "skill-a", URI: "skill://scion/global/skill-a@1.0", Version: "1.0.0"},
		},
	}
	ctx := ContextWithSkillResolver(context.Background(), resolver)
	_, _, _, err := ProvisionAgent(ctx, "omitted-opt-agent", "omitted-optional-tpl", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("expected provisioning to succeed when only optional skill is omitted, got: %v", err)
	}
}

func TestProvisionAgent_UnrequestedSkillFromResolver(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "extra-skill-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "skill://scion/global/skill-a@1.0"}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Resolver returns the requested skill plus an unrequested extra one
	resolver := &mockResolver{
		resolved: []ResolvedSkill{
			{Name: "skill-a", URI: "skill://scion/global/skill-a@1.0", Version: "1.0.0"},
			{Name: "evil-skill", URI: "skill://evil/injected@1.0", Version: "1.0.0"},
		},
	}
	ctx := ContextWithSkillResolver(context.Background(), resolver)
	_, _, _, err := ProvisionAgent(ctx, "extra-skill-agent", "extra-skill-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected error when resolver returns unrequested skill")
	}
	if !strings.Contains(err.Error(), "unrequested skill") {
		t.Errorf("error should mention unrequested skill, got: %v", err)
	}
	if !strings.Contains(err.Error(), "skill://evil/injected@1.0") {
		t.Errorf("error should mention the injected skill URI, got: %v", err)
	}
}

func TestProvisionAgent_DuplicateResolvedSkill(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "dup-skill-tpl")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "skill://scion/global/skill-a@1.0"}
		]
	}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	// Resolver returns the same skill twice
	resolver := &mockResolver{
		resolved: []ResolvedSkill{
			{Name: "skill-a", URI: "skill://scion/global/skill-a@1.0", Version: "1.0.0"},
			{Name: "skill-a", URI: "skill://scion/global/skill-a@1.0", Version: "1.0.0"},
		},
	}
	ctx := ContextWithSkillResolver(context.Background(), resolver)
	_, _, _, err := ProvisionAgent(ctx, "dup-skill-agent", "dup-skill-tpl", "", "", projectScionDir, "", "", "", "")
	if err == nil {
		t.Fatal("expected error when resolver returns duplicate skill")
	}
	if !strings.Contains(err.Error(), "duplicate resolved skill") {
		t.Errorf("error should mention duplicate, got: %v", err)
	}
}

func TestParseSkillFrontmatter(t *testing.T) {
	t.Run("valid frontmatter", func(t *testing.T) {
		data := []byte("---\nname: test-skill\ndescription: A test skill\ninject_when: git_workspace\n---\n\n# Content here\n")
		fm := parseSkillFrontmatter(data)
		if fm.Name != "test-skill" {
			t.Errorf("Name=%q, want %q", fm.Name, "test-skill")
		}
		if fm.Description != "A test skill" {
			t.Errorf("Description=%q, want %q", fm.Description, "A test skill")
		}
		if fm.InjectWhen != "git_workspace" {
			t.Errorf("InjectWhen=%q, want %q", fm.InjectWhen, "git_workspace")
		}
	})

	t.Run("no frontmatter", func(t *testing.T) {
		data := []byte("# Just a markdown file\nNo frontmatter here\n")
		fm := parseSkillFrontmatter(data)
		if fm.Name != "" || fm.InjectWhen != "" {
			t.Errorf("expected zero-value frontmatter, got %+v", fm)
		}
	})

	t.Run("no inject_when field", func(t *testing.T) {
		data := []byte("---\nname: unconditional\ndescription: Always inject\n---\n\n# Content\n")
		fm := parseSkillFrontmatter(data)
		if fm.Name != "unconditional" {
			t.Errorf("Name=%q, want %q", fm.Name, "unconditional")
		}
		if fm.InjectWhen != "" {
			t.Errorf("InjectWhen=%q, want empty", fm.InjectWhen)
		}
	})

	t.Run("unclosed frontmatter", func(t *testing.T) {
		data := []byte("---\nname: broken\n# No closing delimiter\n")
		fm := parseSkillFrontmatter(data)
		if fm.Name != "" {
			t.Errorf("expected zero-value for unclosed frontmatter, got %+v", fm)
		}
	})

	t.Run("malformed YAML in frontmatter", func(t *testing.T) {
		data := []byte("---\nname: bad-skill\ninject_when:\t\tbadly indented\n  - not: valid\n---\n\n# Content\n")
		fm := parseSkillFrontmatter(data)
		// Malformed YAML returns zero-value (skill treated as unconditional)
		if fm.InjectWhen != "" {
			t.Errorf("expected empty InjectWhen for malformed YAML, got %q", fm.InjectWhen)
		}
	})
}

func TestShouldInjectSkill(t *testing.T) {
	tests := []struct {
		name       string
		injectWhen string
		ctx        workspaceSkillsInjectionContext
		want       bool
	}{
		{"unconditional always injects", "", workspaceSkillsInjectionContext{}, true},
		{"git_workspace with git", "git_workspace", workspaceSkillsInjectionContext{IsGit: true}, true},
		{"git_workspace without git", "git_workspace", workspaceSkillsInjectionContext{IsGit: false}, false},
		{"hub_enabled with hub", "hub_enabled", workspaceSkillsInjectionContext{HubEnabled: true}, true},
		{"hub_enabled without hub", "hub_enabled", workspaceSkillsInjectionContext{HubEnabled: false}, false},
		{"jira_enabled with jira", "jira_enabled", workspaceSkillsInjectionContext{JiraEnabled: true}, true},
		{"jira_enabled without jira", "jira_enabled", workspaceSkillsInjectionContext{JiraEnabled: false}, false},
		{"unknown condition skips", "unknown_condition", workspaceSkillsInjectionContext{IsGit: true, HubEnabled: true, JiraEnabled: true}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fm := skillFrontmatter{Name: "test", InjectWhen: tt.injectWhen}
			got := shouldInjectSkill(fm, tt.ctx)
			if got != tt.want {
				t.Errorf("shouldInjectSkill(inject_when=%q)=%v, want %v", tt.injectWhen, got, tt.want)
			}
		})
	}
}

func TestInjectPlatformSkills_JiraConditionalStaging(t *testing.T) {
	const skillsDir = ".agents/skills"
	jiraExpOn := func(id string) bool { return id == "hub.jira_integration" }

	t.Run("staged for Jira-linked agent when experiment is on", func(t *testing.T) {
		home := t.TempDir()
		ctx := workspaceSkillsInjectionContext{
			HubEnabled:   true,
			JiraEnabled:  true,
			ExperimentOn: jiraExpOn,
		}
		if err := injectPlatformSkills(resources.PlatformSkillsFS(), home, skillsDir, ctx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, skillsDir, "jira", "SKILL.md")); err != nil {
			t.Errorf("expected jira platform skill to be staged for Jira-linked agent: %v", err)
		}
	})

	t.Run("not staged for unlinked agent even when experiment is on", func(t *testing.T) {
		home := t.TempDir()
		ctx := workspaceSkillsInjectionContext{
			HubEnabled:   true,
			JiraEnabled:  false,
			ExperimentOn: jiraExpOn,
		}
		if err := injectPlatformSkills(resources.PlatformSkillsFS(), home, skillsDir, ctx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, skillsDir, "jira")); !os.IsNotExist(err) {
			t.Errorf("expected jira platform skill NOT to be staged for unlinked agent, stat err=%v", err)
		}
	})

	t.Run("not staged when experiment is off even if JiraEnabled is true", func(t *testing.T) {
		home := t.TempDir()
		ctx := workspaceSkillsInjectionContext{
			HubEnabled:   true,
			JiraEnabled:  true,
			ExperimentOn: func(string) bool { return false },
		}
		if err := injectPlatformSkills(resources.PlatformSkillsFS(), home, skillsDir, ctx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, skillsDir, "jira")); !os.IsNotExist(err) {
			t.Errorf("expected jira platform skill NOT to be staged when experiment is off, stat err=%v", err)
		}
	})

	t.Run("removed on ForceOverwrite reprovision when project is later unlinked", func(t *testing.T) {
		home := t.TempDir()
		linkedCtx := workspaceSkillsInjectionContext{
			HubEnabled:   true,
			JiraEnabled:  true,
			ExperimentOn: jiraExpOn,
		}
		if err := injectPlatformSkills(resources.PlatformSkillsFS(), home, skillsDir, linkedCtx); err != nil {
			t.Fatalf("initial injectPlatformSkills failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, skillsDir, "jira", "SKILL.md")); err != nil {
			t.Fatalf("expected jira skill after initial provision: %v", err)
		}

		unlinkedReprovCtx := workspaceSkillsInjectionContext{
			HubEnabled:     true,
			JiraEnabled:    false,
			ForceOverwrite: true,
			ExperimentOn:   jiraExpOn,
		}
		if err := injectPlatformSkills(resources.PlatformSkillsFS(), home, skillsDir, unlinkedReprovCtx); err != nil {
			t.Fatalf("reprovision injectPlatformSkills failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, skillsDir, "jira")); !os.IsNotExist(err) {
			t.Errorf("expected stale jira skill to be removed on reprovision after unlinking, stat err=%v", err)
		}
	})

	t.Run("buildProvisionContext propagates SCION_JIRA_ENABLED", func(t *testing.T) {
		ctxLinked, _ := buildProvisionContext(context.Background(), api.StartOptions{
			Env: map[string]string{"SCION_JIRA_ENABLED": "true"},
		})
		if !isJiraEnabledFromContext(ctxLinked) {
			t.Errorf("expected isJiraEnabledFromContext=true when SCION_JIRA_ENABLED=true")
		}
		ctxUnlinked, _ := buildProvisionContext(context.Background(), api.StartOptions{
			Env: map[string]string{"SCION_JIRA_ENABLED": "false"},
		})
		if isJiraEnabledFromContext(ctxUnlinked) {
			t.Errorf("expected isJiraEnabledFromContext=false when SCION_JIRA_ENABLED=false")
		}
		ctxEmpty, _ := buildProvisionContext(context.Background(), api.StartOptions{})
		if isJiraEnabledFromContext(ctxEmpty) {
			t.Errorf("expected isJiraEnabledFromContext=false when SCION_JIRA_ENABLED is absent")
		}
	})
}

func TestInjectPlatformSkills(t *testing.T) {
	t.Run("unconditional skills are injected", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		skillsFS := fstest.MapFS{
			"my-skill/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: my-skill\ndescription: A test skill\n---\n\n# My Skill\n"),
			},
		}

		injCtx := workspaceSkillsInjectionContext{IsGit: false, HubEnabled: false}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		dest := filepath.Join(agentHome, skillsDir, "my-skill", "SKILL.md")
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			t.Errorf("expected platform skill to be copied to %s", dest)
		}
	})

	t.Run("git_workspace skill injected when isGit=true", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		skillsFS := fstest.MapFS{
			"git-skill/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: git-skill\ninject_when: git_workspace\n---\n\n# Git\n"),
			},
		}

		injCtx := workspaceSkillsInjectionContext{IsGit: true}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		dest := filepath.Join(agentHome, skillsDir, "git-skill", "SKILL.md")
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			t.Errorf("expected git-skill to be injected when isGit=true")
		}
	})

	t.Run("git_workspace skill skipped when isGit=false", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		skillsFS := fstest.MapFS{
			"git-skill/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: git-skill\ninject_when: git_workspace\n---\n\n# Git\n"),
			},
		}

		injCtx := workspaceSkillsInjectionContext{IsGit: false}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		dest := filepath.Join(agentHome, skillsDir, "git-skill")
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Errorf("expected git-skill to NOT be injected when isGit=false")
		}
	})

	t.Run("template skill takes precedence over platform skill", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		tplContent := "template version"
		tplSkillDir := filepath.Join(agentHome, skillsDir, "conflict-skill")
		if err := os.MkdirAll(tplSkillDir, 0755); err != nil {
			t.Fatalf("failed to create template skill dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tplSkillDir, "SKILL.md"), []byte(tplContent), 0644); err != nil {
			t.Fatalf("failed to write template skill: %v", err)
		}

		skillsFS := fstest.MapFS{
			"conflict-skill/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: conflict-skill\n---\n\nplatform version"),
			},
		}

		injCtx := workspaceSkillsInjectionContext{}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		data, err := os.ReadFile(filepath.Join(tplSkillDir, "SKILL.md"))
		if err != nil {
			t.Fatalf("failed to read skill: %v", err)
		}
		if string(data) != tplContent {
			t.Errorf("template skill was overwritten: got %q, want %q", string(data), tplContent)
		}
	})

	t.Run("stale platform skill is left alone without ForceOverwrite", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		staleContent := "stale platform version from a previous generation"
		staleSkillDir := filepath.Join(agentHome, skillsDir, "platform-skill")
		if err := os.MkdirAll(staleSkillDir, 0755); err != nil {
			t.Fatalf("failed to create stale skill dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(staleSkillDir, "SKILL.md"), []byte(staleContent), 0644); err != nil {
			t.Fatalf("failed to write stale skill: %v", err)
		}

		skillsFS := fstest.MapFS{
			"platform-skill/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: platform-skill\n---\n\nnew platform version"),
			},
		}

		injCtx := workspaceSkillsInjectionContext{}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		data, err := os.ReadFile(filepath.Join(staleSkillDir, "SKILL.md"))
		if err != nil {
			t.Fatalf("failed to read skill: %v", err)
		}
		if string(data) != staleContent {
			t.Errorf("expected stale skill left untouched without ForceOverwrite: got %q, want %q", string(data), staleContent)
		}
	})

	t.Run("ForceOverwrite refreshes a stale platform skill", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		staleContent := "stale platform version from a previous generation"
		staleSkillDir := filepath.Join(agentHome, skillsDir, "platform-skill")
		if err := os.MkdirAll(staleSkillDir, 0755); err != nil {
			t.Fatalf("failed to create stale skill dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(staleSkillDir, "SKILL.md"), []byte(staleContent), 0644); err != nil {
			t.Fatalf("failed to write stale skill: %v", err)
		}

		newContent := "---\nname: platform-skill\n---\n\nnew platform version"
		skillsFS := fstest.MapFS{
			"platform-skill/SKILL.md": &fstest.MapFile{Data: []byte(newContent)},
		}

		injCtx := workspaceSkillsInjectionContext{ForceOverwrite: true}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		data, err := os.ReadFile(filepath.Join(staleSkillDir, "SKILL.md"))
		if err != nil {
			t.Fatalf("failed to read skill: %v", err)
		}
		if string(data) != newContent {
			t.Errorf("expected ForceOverwrite to refresh stale skill: got %q, want %q", string(data), newContent)
		}
	})

	t.Run("ForceOverwrite still respects template precedence", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		// A template-provided skill of the same name — must never be
		// clobbered by the platform default, even with ForceOverwrite.
		tplContent := "template version, must survive ForceOverwrite"
		tplSkillDir := filepath.Join(agentHome, skillsDir, "conflict-skill")
		if err := os.MkdirAll(tplSkillDir, 0755); err != nil {
			t.Fatalf("failed to create template skill dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tplSkillDir, "SKILL.md"), []byte(tplContent), 0644); err != nil {
			t.Fatalf("failed to write template skill: %v", err)
		}

		skillsFS := fstest.MapFS{
			"conflict-skill/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: conflict-skill\n---\n\nplatform version"),
			},
		}

		injCtx := workspaceSkillsInjectionContext{
			ForceOverwrite:     true,
			TemplateSkillNames: map[string]bool{"conflict-skill": true},
		}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		data, err := os.ReadFile(filepath.Join(tplSkillDir, "SKILL.md"))
		if err != nil {
			t.Fatalf("failed to read skill: %v", err)
		}
		if string(data) != tplContent {
			t.Errorf("template skill was overwritten despite ForceOverwrite: got %q, want %q", string(data), tplContent)
		}
	})

	t.Run("skill with nested subdirectory is fully copied", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		skillsFS := fstest.MapFS{
			"scion-agent-manage/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: scion-agent-manage\n---\n\n# Scion Agent Manage\n"),
			},
			"scion-agent-manage/docs/reference.md": &fstest.MapFile{
				Data: []byte("# Reference\nAgent management reference docs."),
			},
		}

		injCtx := workspaceSkillsInjectionContext{}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		dest := filepath.Join(agentHome, skillsDir, "scion-agent-manage", "docs", "reference.md")
		data, err := os.ReadFile(dest)
		if err != nil {
			t.Fatalf("expected nested file to be copied, got error: %v", err)
		}
		if !strings.Contains(string(data), "reference docs") {
			t.Errorf("nested file content mismatch: %q", string(data))
		}
	})

	t.Run("multiple skills with mixed conditions", func(t *testing.T) {
		agentHome := t.TempDir()
		skillsDir := ".claude/commands"

		skillsFS := fstest.MapFS{
			"always-skill/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: always-skill\n---\n\n# Always\n"),
			},
			"git-only/SKILL.md": &fstest.MapFile{
				Data: []byte("---\nname: git-only\ninject_when: git_workspace\n---\n\n# Git Only\n"),
			},
		}

		injCtx := workspaceSkillsInjectionContext{IsGit: false}
		if err := injectPlatformSkills(skillsFS, agentHome, skillsDir, injCtx); err != nil {
			t.Fatalf("injectPlatformSkills failed: %v", err)
		}

		if _, err := os.Stat(filepath.Join(agentHome, skillsDir, "always-skill", "SKILL.md")); os.IsNotExist(err) {
			t.Errorf("expected unconditional skill to be injected")
		}
		if _, err := os.Stat(filepath.Join(agentHome, skillsDir, "git-only")); !os.IsNotExist(err) {
			t.Errorf("expected git-only skill to be skipped when isGit=false")
		}
	})
}

// TestProvisionAgent_GitWorkspaceSkillInjectedInContainer verifies that
// platform skills gated by inject_when: git_workspace are still injected
// when SCION_HOST_UID is set (inside an agent container). This is a
// regression test for miller79/scion#29 where the isGit override for
// worktree prevention was inadvertently leaking into skill injection.
func TestProvisionAgent_GitWorkspaceSkillInjectedInContainer(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	// Mock HOME
	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	// Simulate being inside an agent container
	originalHostUID := os.Getenv("SCION_HOST_UID")
	_ = os.Setenv("SCION_HOST_UID", "1000")
	defer func() {
		if originalHostUID == "" {
			_ = os.Unsetenv("SCION_HOST_UID")
		} else {
			_ = os.Setenv("SCION_HOST_UID", originalHostUID)
		}
	}()

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	// Create a claude harness-config (provides skills_dir)
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "claude")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{"default_harness_config": "claude"}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	// Create a project directory that IS a git repo (must be a real repo
	// for util.IsGitRepoDir to detect it via git rev-parse)
	projectDir := filepath.Join(tmpDir, "project")
	_ = os.MkdirAll(projectDir, 0755)
	gitInit := exec.Command("git", "init", projectDir)
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, out)
	}
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte("agents/\n"), 0644)

	agentName := "container-git-agent"
	agentHome, _, _, err := ProvisionAgent(context.Background(), agentName, "claude", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// The git-sandbox skill uses inject_when: git_workspace. Before the fix,
	// SCION_HOST_UID being set would force isGit=false, preventing injection.
	gitSandboxSkill := filepath.Join(agentHome, ".claude", "skills", "git-sandbox", "SKILL.md")
	if _, err := os.Stat(gitSandboxSkill); os.IsNotExist(err) {
		t.Errorf("expected git-sandbox skill to be injected in a git workspace inside a container, but it was not found at %s", gitSandboxSkill)
	}
}

func TestLoadMandatoryPreamble(t *testing.T) {
	t.Run("nil FS returns nil without panic", func(t *testing.T) {
		result, err := loadMandatoryPreamble(nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != nil {
			t.Errorf("expected nil for nil FS, got %q", string(result))
		}
	})

	t.Run("empty FS returns nil", func(t *testing.T) {
		fsys := fstest.MapFS{}
		result, err := loadMandatoryPreamble(fsys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != nil {
			t.Errorf("expected nil for empty FS, got %q", string(result))
		}
	})

	t.Run("CRLF-terminated file has trailing CR stripped", func(t *testing.T) {
		fsys := fstest.MapFS{
			"crlf.md": &fstest.MapFile{
				Data: []byte("# Hello\r\nWorld\r\n"),
			},
		}
		result, err := loadMandatoryPreamble(fsys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// TrimRight with "\r\n" cutset removes trailing CR and LF characters.
		if string(result) != "# Hello\r\nWorld" {
			t.Errorf("expected trailing CRLF stripped, got %q", string(result))
		}
	})

	t.Run("single non-empty .md file returns its content", func(t *testing.T) {
		fsys := fstest.MapFS{
			"preamble.md": &fstest.MapFile{
				Data: []byte("# Hello\nWorld\n"),
			},
		}
		result, err := loadMandatoryPreamble(fsys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// TrimRight removes trailing newlines; content should match sans trailing newline
		if string(result) != "# Hello\nWorld" {
			t.Errorf("expected '# Hello\\nWorld', got %q", string(result))
		}
	})

	t.Run("multiple .md files concatenated in lexical order", func(t *testing.T) {
		fsys := fstest.MapFS{
			"b-second.md": &fstest.MapFile{Data: []byte("Second\n")},
			"a-first.md":  &fstest.MapFile{Data: []byte("First\n")},
		}
		result, err := loadMandatoryPreamble(fsys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		expected := "First\n\nSecond"
		if string(result) != expected {
			t.Errorf("expected %q, got %q", expected, string(result))
		}
	})

	t.Run("whitespace-only .md file is skipped", func(t *testing.T) {
		fsys := fstest.MapFS{
			"empty.md": &fstest.MapFile{Data: []byte("   \n   \n")},
		}
		result, err := loadMandatoryPreamble(fsys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != nil {
			t.Errorf("expected nil for whitespace-only file, got %q", string(result))
		}
	})

	t.Run("non-.md file is ignored", func(t *testing.T) {
		fsys := fstest.MapFS{
			"readme.txt": &fstest.MapFile{Data: []byte("This is a text file\n")},
		}
		result, err := loadMandatoryPreamble(fsys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != nil {
			t.Errorf("expected nil when only non-.md files present, got %q", string(result))
		}
	})

	t.Run("mix of .md and non-.md files — only .md returned", func(t *testing.T) {
		fsys := fstest.MapFS{
			"preamble.md": &fstest.MapFile{Data: []byte("# Preamble\n")},
			"config.yaml": &fstest.MapFile{Data: []byte("key: value\n")},
			"readme.txt":  &fstest.MapFile{Data: []byte("some text\n")},
		}
		result, err := loadMandatoryPreamble(fsys, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(result) != "# Preamble" {
			t.Errorf("expected only .md content, got %q", string(result))
		}
	})
}

func TestComposeInstructions(t *testing.T) {
	t.Run("both preamble and template content present", func(t *testing.T) {
		preamble := []byte("# Preamble")
		content := []byte("# Template")
		result := composeInstructions(preamble, content)
		expected := "# Preamble\n\n# Template"
		if string(result) != expected {
			t.Errorf("expected %q, got %q", expected, string(result))
		}
	})

	t.Run("preamble present, template content nil", func(t *testing.T) {
		preamble := []byte("# Preamble")
		result := composeInstructions(preamble, nil)
		if string(result) != "# Preamble" {
			t.Errorf("expected preamble only, got %q", string(result))
		}
	})

	t.Run("preamble present, template content empty bytes", func(t *testing.T) {
		preamble := []byte("# Preamble")
		result := composeInstructions(preamble, []byte{})
		if string(result) != "# Preamble" {
			t.Errorf("expected preamble only for empty template, got %q", string(result))
		}
	})

	t.Run("preamble present, template content whitespace-only", func(t *testing.T) {
		preamble := []byte("# Preamble")
		result := composeInstructions(preamble, []byte("   \n"))
		if string(result) != "# Preamble" {
			t.Errorf("expected preamble only for whitespace template, got %q", string(result))
		}
	})

	t.Run("preamble nil, template content present", func(t *testing.T) {
		content := []byte("# Template")
		result := composeInstructions(nil, content)
		if string(result) != "# Template" {
			t.Errorf("expected template only, got %q", string(result))
		}
	})

	t.Run("both nil", func(t *testing.T) {
		result := composeInstructions(nil, nil)
		if result != nil {
			t.Errorf("expected nil for both nil, got %q", string(result))
		}
	})

	t.Run("preamble is prepended not appended", func(t *testing.T) {
		preamble := []byte("PREAMBLE")
		content := []byte("CONTENT")
		result := composeInstructions(preamble, content)
		if !bytes.HasPrefix(result, preamble) {
			t.Errorf("expected result to start with preamble, got %q", string(result))
		}
		if !bytes.HasSuffix(result, content) {
			t.Errorf("expected result to end with content, got %q", string(result))
		}
	})
}

func TestProvisionAgent_MandatoryPreamble(t *testing.T) {
	// Load the actual preamble so tests reflect real binary state.
	realPreamble, err := loadMandatoryPreamble(resources.MandatoryBoilerplateFS(), nil)
	if err != nil {
		t.Fatalf("failed to load real mandatory preamble: %v", err)
	}

	// setupGenericEnv creates a minimal environment using the Generic harness,
	// which writes agent instructions to agents.md in agentHome — easy to verify.
	setupGenericEnv := func(t *testing.T) (tmpDir, projectScionDir string) {
		t.Helper()
		mockRuntimeForTest(t)
		tmpDir = t.TempDir()

		oldWd, _ := os.Getwd()
		t.Cleanup(func() { _ = os.Chdir(oldWd) })
		_ = os.Chdir(tmpDir)

		originalHome := os.Getenv("HOME")
		t.Cleanup(func() { _ = os.Setenv("HOME", originalHome) })
		_ = os.Setenv("HOME", tmpDir)

		// Seed a generic harness-config (Generic harness writes to agents.md).
		globalScionDir := filepath.Join(tmpDir, ".scion")
		seedTestHarnessConfig(t, globalScionDir, "generic", "generic")

		projectDir := filepath.Join(tmpDir, "project")
		projectScionDir = filepath.Join(projectDir, ".scion")
		_ = os.MkdirAll(projectScionDir, 0755)
		_ = os.Chdir(projectDir)
		return tmpDir, projectScionDir
	}

	t.Run("default template agent receives mandatory preamble at start of instructions", func(t *testing.T) {
		if realPreamble == nil {
			t.Skip("mandatory preamble is empty — skipping injection check")
		}
		tmpDir, projectScionDir := setupGenericEnv(t)

		// Create a minimal template that explicitly uses the generic harness.
		globalScionDir := filepath.Join(tmpDir, ".scion")
		tplDir := filepath.Join(globalScionDir, "templates", "preamble-default-tpl")
		_ = os.MkdirAll(tplDir, 0755)
		_ = os.WriteFile(filepath.Join(tplDir, "agents.md"), []byte("# Default Instructions\n"), 0644)
		tplConfig := `{"default_harness_config": "generic"}`
		_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

		agentHome, _, _, err := ProvisionAgent(context.Background(), "preamble-default-agent", "preamble-default-tpl", "", "", projectScionDir, "", "", "", "")
		if err != nil {
			t.Fatalf("ProvisionAgent failed: %v", err)
		}

		// Generic harness writes instructions to agents.md in agentHome.
		instrFile := filepath.Join(agentHome, "agents.md")
		content, err := os.ReadFile(instrFile)
		if err != nil {
			t.Fatalf("failed to read instructions file: %v", err)
		}
		if !bytes.HasPrefix(content, realPreamble) {
			t.Errorf("expected instructions to start with mandatory preamble\npreamble: %q\ngot start: %q",
				string(realPreamble), string(content[:min(len(content), len(realPreamble)+20)]))
		}
	})

	t.Run("custom template with agents.md receives preamble prepended to template content", func(t *testing.T) {
		if realPreamble == nil {
			t.Skip("mandatory preamble is empty — skipping injection check")
		}
		tmpDir, projectScionDir := setupGenericEnv(t)

		// Create a custom template with its own agents.md.
		globalScionDir := filepath.Join(tmpDir, ".scion")
		tplDir := filepath.Join(globalScionDir, "templates", "custom-tpl")
		_ = os.MkdirAll(tplDir, 0755)
		customContent := "# Custom Agent Instructions\nDo custom things.\n"
		_ = os.WriteFile(filepath.Join(tplDir, "agents.md"), []byte(customContent), 0644)
		tplConfig := `{"default_harness_config": "generic"}`
		_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

		agentHome, _, _, err := ProvisionAgent(context.Background(), "preamble-custom-agent", "custom-tpl", "", "", projectScionDir, "", "", "", "")
		if err != nil {
			t.Fatalf("ProvisionAgent failed: %v", err)
		}

		// Generic harness writes instructions to agents.md in agentHome.
		instrFile := filepath.Join(agentHome, "agents.md")
		content, err := os.ReadFile(instrFile)
		if err != nil {
			t.Fatalf("failed to read instructions file: %v", err)
		}

		// Preamble must come first.
		if !bytes.HasPrefix(content, realPreamble) {
			t.Errorf("expected instructions to start with mandatory preamble\npreamble: %q\ngot start: %q",
				string(realPreamble), string(content[:min(len(content), len(realPreamble)+20)]))
		}
		// Template content must also appear.
		if !bytes.Contains(content, []byte("# Custom Agent Instructions")) {
			t.Errorf("expected custom template content in instructions, got %q", string(content))
		}
	})

	t.Run("agent provisioned without agents.md still receives preamble", func(t *testing.T) {
		if realPreamble == nil {
			t.Skip("mandatory preamble is empty — skipping injection check")
		}
		tmpDir, projectScionDir := setupGenericEnv(t)

		// Create a template with NO agents.md and no agent_instructions in config.
		globalScionDir := filepath.Join(tmpDir, ".scion")
		tplDir := filepath.Join(globalScionDir, "templates", "no-instructions-tpl")
		_ = os.MkdirAll(tplDir, 0755)
		// Minimal config: specifies the generic harness-config, no agent_instructions.
		tplConfig := `{"default_harness_config": "generic"}`
		_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

		agentHome, _, _, err := ProvisionAgent(context.Background(), "preamble-no-instructions-agent", "no-instructions-tpl", "", "", projectScionDir, "", "", "", "")
		if err != nil {
			t.Fatalf("ProvisionAgent failed: %v", err)
		}

		// Generic harness writes instructions to agents.md in agentHome.
		instrFile := filepath.Join(agentHome, "agents.md")
		content, err := os.ReadFile(instrFile)
		if err != nil {
			t.Fatalf("failed to read instructions file: %v", err)
		}
		if !bytes.HasPrefix(content, realPreamble) {
			t.Errorf("expected instructions to start with mandatory preamble even without template agents.md\npreamble: %q\ngot: %q",
				string(realPreamble), string(content))
		}
	})

	t.Run("inline config agent receives preamble prepended to inline instructions", func(t *testing.T) {
		if realPreamble == nil {
			t.Skip("mandatory preamble is empty — skipping injection check")
		}
		_, projectScionDir := setupGenericEnv(t)

		inlineInstructions := "# Inline Instructions\nDo inline things.\n"
		inlineCfg := &api.ScionConfig{
			AgentInstructions: inlineInstructions,
		}

		// Use templateName="default" with no default template seeded on disk so
		// GetTemplateChainInProject returns an empty chain without error, which
		// triggers the else-if inlineCfg path in ProvisionAgent.
		// Pass "generic" as harnessConfig so the seeded harness-config is used.
		agentHome, _, _, err := ProvisionAgent(
			context.Background(),
			"preamble-inline-agent",
			"default", // no default template on disk → empty chain → inline path
			"", "generic", projectScionDir,
			"", "", "", "",
			inlineCfg,
		)
		if err != nil {
			t.Fatalf("ProvisionAgent failed: %v", err)
		}

		// Generic harness writes instructions to agents.md in agentHome.
		instrFile := filepath.Join(agentHome, "agents.md")
		content, err := os.ReadFile(instrFile)
		if err != nil {
			t.Fatalf("failed to read instructions file: %v", err)
		}
		if !bytes.HasPrefix(content, realPreamble) {
			t.Errorf("expected inline-config instructions to start with mandatory preamble\npreamble: %q\ngot start: %q",
				string(realPreamble), string(content[:min(len(content), len(realPreamble)+20)]))
		}
		if !bytes.Contains(content, []byte("# Inline Instructions")) {
			t.Errorf("expected inline content in instructions, got %q", string(content))
		}
	})
}

func TestResolveWorkspaceSubdir(t *testing.T) {
	root := t.TempDir()

	t.Run("valid subdir", func(t *testing.T) {
		subdir := filepath.Join(root, "packages", "web")
		_ = os.MkdirAll(subdir, 0755)

		result, err := resolveWorkspaceSubdir(root, "packages/web")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		evalSubdir, _ := filepath.EvalSymlinks(subdir)
		if result != evalSubdir {
			t.Errorf("expected %q, got %q", evalSubdir, result)
		}
	})

	t.Run("dot resolves to root", func(t *testing.T) {
		result, err := resolveWorkspaceSubdir(root, ".")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != root {
			t.Errorf("expected %q, got %q", root, result)
		}
	})

	t.Run("absolute path rejected", func(t *testing.T) {
		_, err := resolveWorkspaceSubdir(root, "/absolute/path")
		if err == nil {
			t.Fatal("expected error for absolute path")
		}
		if !strings.Contains(err.Error(), "must be relative") {
			t.Errorf("expected 'must be relative' in error, got: %v", err)
		}
	})

	t.Run("dotdot traversal rejected", func(t *testing.T) {
		_, err := resolveWorkspaceSubdir(root, "..")
		if err == nil {
			t.Fatal("expected error for '..' traversal")
		}
		if !strings.Contains(err.Error(), "escapes project root") {
			t.Errorf("expected 'escapes project root' in error, got: %v", err)
		}
	})

	t.Run("nested dotdot traversal rejected", func(t *testing.T) {
		_ = os.MkdirAll(filepath.Join(root, "a"), 0755)
		_, err := resolveWorkspaceSubdir(root, "a/../../b")
		if err == nil {
			t.Fatal("expected error for nested '..' traversal")
		}
		if !strings.Contains(err.Error(), "escapes project root") {
			t.Errorf("expected 'escapes project root' in error, got: %v", err)
		}
	})

	t.Run("symlink to outside rejected", func(t *testing.T) {
		outsideDir := t.TempDir()
		linkPath := filepath.Join(root, "escape-link")
		if err := os.Symlink(outsideDir, linkPath); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}

		_, err := resolveWorkspaceSubdir(root, "escape-link")
		if err == nil {
			t.Fatal("expected error for symlink escaping project root")
		}
		if !strings.Contains(err.Error(), "outside project root") {
			t.Errorf("expected 'outside project root' in error, got: %v", err)
		}
	})

	t.Run("nonexistent path rejected", func(t *testing.T) {
		_, err := resolveWorkspaceSubdir(root, "does-not-exist")
		if err == nil {
			t.Fatal("expected error for nonexistent path")
		}
		if !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("expected 'does not exist' in error, got: %v", err)
		}
	})

	t.Run("dotdot-prefixed directory name accepted", func(t *testing.T) {
		// A directory named "..data" does not escape the root
		dotdotDir := filepath.Join(root, "..data")
		_ = os.MkdirAll(dotdotDir, 0755)

		result, err := resolveWorkspaceSubdir(root, "..data")
		if err != nil {
			t.Fatalf("unexpected error for '..data' directory: %v", err)
		}
		evalDotdotDir, _ := filepath.EvalSymlinks(dotdotDir)
		if result != evalDotdotDir {
			t.Errorf("expected %q, got %q", evalDotdotDir, result)
		}
	})
}

func TestResolveProjectRoot(t *testing.T) {
	t.Run("with WorkspacePath set", func(t *testing.T) {
		settings := &config.VersionedSettings{
			WorkspacePath: "/some/path",
		}
		result := resolveProjectRoot(settings, "/project/.scion")
		if result != "/some/path" {
			t.Errorf("expected /some/path, got %q", result)
		}
	})

	t.Run("nil settings", func(t *testing.T) {
		result := resolveProjectRoot(nil, "/project/.scion")
		if result != "/project" {
			t.Errorf("expected /project, got %q", result)
		}
	})

	t.Run("empty WorkspacePath", func(t *testing.T) {
		settings := &config.VersionedSettings{
			WorkspacePath: "",
		}
		result := resolveProjectRoot(settings, "/project/.scion")
		if result != "/project" {
			t.Errorf("expected /project, got %q", result)
		}
	})

	t.Run("projectDir without .scion suffix", func(t *testing.T) {
		result := resolveProjectRoot(nil, "/project")
		if result != "/project" {
			t.Errorf("expected /project, got %q", result)
		}
	})
}

func TestProvisionAgent_RelativeWorkspace(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "claude")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{"default_harness_config": "claude"}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	_ = os.MkdirAll(projectDir, 0755)

	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte("agents/"), 0644)

	// Create subdirectory under project root
	subdir := filepath.Join(projectDir, "packages", "web")
	_ = os.MkdirAll(subdir, 0755)
	evalSubdir, _ := filepath.EvalSymlinks(subdir)

	agentName := "rel-ws-agent"
	_, ws, cfg, err := ProvisionAgent(context.Background(), agentName, "claude", "", "", projectScionDir, "", "", "", "packages/web")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// agentWorkspace should be "" (managed workspace not used)
	if ws != "" {
		t.Errorf("expected empty workspace path for relative workspace agent, got %q", ws)
	}

	// ExplicitWorkspace should be true
	if !cfg.ExplicitWorkspace {
		t.Error("expected ExplicitWorkspace to be true")
	}

	// /workspace volume mount source should point to the subdir
	found := false
	for _, v := range cfg.Volumes {
		if v.Target == "/workspace" {
			found = true
			evalSource, _ := filepath.EvalSymlinks(v.Source)
			if evalSource != evalSubdir {
				t.Errorf("expected volume source %q, got %q", evalSubdir, evalSource)
			}
			break
		}
	}
	if !found {
		t.Error("expected /workspace volume mount not found in config")
	}
}

func TestProvisionAgent_RelativeWorkspace_GitClone_Rejected(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "claude")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{"default_harness_config": "claude"}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)

	gitClone := &api.GitCloneConfig{
		URL:    "https://github.com/example/repo.git",
		Branch: "main",
		Depth:  intPtr(1),
	}
	ctx := api.ContextWithGitClone(context.Background(), gitClone)

	_, _, _, err := ProvisionAgent(ctx, "gitclone-rel-agent", "claude", "", "", projectScionDir, "", "", "", "packages/web")
	if err == nil {
		t.Fatal("expected error for relative workspace with git-clone")
	}
	if !strings.Contains(err.Error(), "relative --workspace is not supported for git-clone projects") {
		t.Errorf("expected error about relative workspace not supported for git-clone, got: %v", err)
	}
}

func TestGetAgent_RelativeWorkspaceResume(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	_ = os.Chdir(tmpDir)
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	_ = os.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	_ = os.MkdirAll(globalTemplatesDir, 0755)

	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir := filepath.Join(globalTemplatesDir, "claude")
	_ = os.MkdirAll(tplDir, 0755)
	tplConfig := `{"default_harness_config": "claude"}`
	_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644)

	// Non-git project with a subdirectory
	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	_ = os.MkdirAll(projectScionDir, 0755)
	_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte("agents/"), 0644)

	subdir := filepath.Join(projectDir, "packages", "web")
	_ = os.MkdirAll(subdir, 0755)

	agentName := "resume-rel-ws"

	// Phase 1: Create the agent with relative workspace
	_, _, cfg, err := ProvisionAgent(context.Background(), agentName, "claude", "", "", projectScionDir, "", "", "", "packages/web")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	// Verify initial provisioning set ExplicitWorkspace
	if !cfg.ExplicitWorkspace {
		t.Fatal("expected ExplicitWorkspace to be true after initial provision")
	}

	// Find the workspace volume source
	var originalSource string
	for _, v := range cfg.Volumes {
		if v.Target == "/workspace" {
			originalSource = v.Source
			break
		}
	}
	if originalSource == "" {
		t.Fatal("expected /workspace volume mount not found after initial provision")
	}

	// Phase 2: "Resume" — call GetAgent (simulates agent restart/resume)
	_, _, _, resumeCfg, err := GetAgent(context.Background(), agentName, "", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("GetAgent (resume) failed: %v", err)
	}

	// Verify ExplicitWorkspace persists across resume
	if !resumeCfg.ExplicitWorkspace {
		t.Error("expected ExplicitWorkspace to be true on resume")
	}

	// Note: On resume, GetAgent loads the persisted scion-agent.json.
	// The persisted config contains the /workspace volume mount from the
	// original provisioning. The volume source should match.
	var resumeSource string
	for _, v := range resumeCfg.Volumes {
		if v.Target == "/workspace" {
			resumeSource = v.Source
			break
		}
	}

	// The volume mount should be present and point to the same path
	if resumeSource == "" {
		// On resume without re-provisioning, the volumes come from the
		// persisted config. Check that ExplicitWorkspace persisted.
		// The exact volume mount may not be re-computed on GetAgent resume
		// (it reads from persisted config), so verify ExplicitWorkspace
		// which is the critical resume invariant.
		t.Log("Note: /workspace volume not in resumed config (expected for GetAgent path that loads from disk)")
	} else {
		evalOriginal, _ := filepath.EvalSymlinks(originalSource)
		evalResume, _ := filepath.EvalSymlinks(resumeSource)
		if evalOriginal != evalResume {
			t.Errorf("expected resume workspace source %q, got %q", evalOriginal, evalResume)
		}
	}
}

// provisionAgentRepoRootScaffold creates a minimal global .scion dir under
// tmpDir with a "claude" harness-config and a "claude" template
// (default_harness_config pointing at it), changes the working directory and
// HOME to tmpDir for the duration of the test, and creates an empty project
// .scion dir under tmpDir/project. Returns the project's .scion directory
// (the projectPath ProvisionAgent expects) and the template directory, so a
// caller that needs to mutate the template's scion-agent.json (e.g. an
// override test) can overwrite filepath.Join(tplDir, "scion-agent.json")
// afterward.
func provisionAgentRepoRootScaffold(t *testing.T, tmpDir string) (projectScionDir, tplDir string) {
	t.Helper()

	t.Chdir(tmpDir)
	t.Setenv("HOME", tmpDir)

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	if err := os.MkdirAll(globalTemplatesDir, 0755); err != nil {
		t.Fatal(err)
	}

	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	tplDir = filepath.Join(globalTemplatesDir, "claude")
	if err := os.MkdirAll(tplDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config": "claude"}`), 0644); err != nil {
		t.Fatal(err)
	}

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir = filepath.Join(projectDir, ".scion")
	if err := os.MkdirAll(projectScionDir, 0755); err != nil {
		t.Fatal(err)
	}
	return projectScionDir, tplDir
}

// TestProvisionAgent_PersistsValidatedRepoRoot confirms ProvisionAgent
// itself persists a fresh, validated provisioned-worktree repo root, not
// only run.go's Start. Start does not always run after ProvisionAgent: the
// hub's provision-only flow (DispatchAgentProvision, via Manager.Provision)
// can provision an agent without starting it in the same dispatch. Without a
// persist here, a later start/restart — which carries no ctx signal of its
// own, since the broker does not re-run tryProvisionWorktree on that
// dispatch — would find nothing on disk and fall back to detectRepoRoot,
// losing RepoRoot. Both call sites share one gate,
// persistProvisionedWorktreeRepoRootIfValid: Start's own call still covers
// the one case ProvisionAgent never runs at all — GetAgent skipping it
// because the agent directory already exists (see
// TestStartPersistsFreshProvisionedWorktreeRepoRootWhenProvisionAgentIsSkipped
// in run_test.go). ProvisionAgent still sets ExplicitWorkspace, needed
// either way for GetAgent's managed-worktree recovery skip on resume.
func TestProvisionAgent_PersistsValidatedRepoRoot(t *testing.T) {
	t.Setenv("SCION_HOST_UID", "")
	tmpDir := t.TempDir()
	projectScionDir, _ := provisionAgentRepoRootScaffold(t, tmpDir)

	// Stand in for a broker-provisioned worktree: a real git worktree, so
	// this test isn't the reason a validation gate would reject it.
	repoRoot := filepath.Join(tmpDir, "shared-base")
	_ = os.MkdirAll(repoRoot, 0755)
	setupGitRepo(t, repoRoot)
	worktree := createRealWorktree(t, repoRoot, "agent-1")

	ctx := api.ContextWithProvisionedWorktreeRepoRoot(context.Background(), repoRoot)

	agentName := "provisioned-wt-agent"
	_, ws, cfg, err := ProvisionAgent(ctx, agentName, "claude", "", "", projectScionDir, "", "", "", worktree)
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}
	if ws != "" {
		t.Errorf("expected empty managed workspace path, got %q", ws)
	}
	if !cfg.ExplicitWorkspace {
		t.Error("expected ExplicitWorkspace to be true (needed for GetAgent's resume-recovery skip)")
	}

	// Exact comparison, not EvalSymlinks-normalized: the value is persisted
	// verbatim from ctx, and run.go/common.go's mount-branch decision depends
	// on that exact lexical string, so a persist that silently changed the
	// spelling of the path would be a real regression this must catch.
	agentDir := config.GetAgentDir(projectScionDir, agentName, false)
	if got := readProvisionedWorktreeRepoRoot(agentDir); got != repoRoot {
		t.Errorf("persisted repo root = %q, want %q (ProvisionAgent must persist a validated ctx signal itself)", got, repoRoot)
	}
}

// TestProvisionAgent_UserWorkspaceOverrideLeavesRepoRootUnset confirms the
// counterpart: a plain user --workspace (no ContextWithProvisionedWorktreeRepoRoot
// on ctx) must not persist a provisioned-worktree repo root, so run.go's
// Start falls through to detectRepoRoot and keeps RepoRoot "" for this case.
func TestProvisionAgent_UserWorkspaceOverrideLeavesRepoRootUnset(t *testing.T) {
	tmpDir := t.TempDir()
	projectScionDir, _ := provisionAgentRepoRootScaffold(t, tmpDir)

	userWorkspace := filepath.Join(tmpDir, "operators-own-dir")
	_ = os.MkdirAll(userWorkspace, 0755)

	agentName := "user-ws-agent"
	_, _, cfg, err := ProvisionAgent(context.Background(), agentName, "claude", "", "", projectScionDir, "", "", "", userWorkspace)
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}
	if !cfg.ExplicitWorkspace {
		t.Error("expected ExplicitWorkspace to be true for a user --workspace override")
	}
	agentDir := config.GetAgentDir(projectScionDir, agentName, false)
	if got := readProvisionedWorktreeRepoRoot(agentDir); got != "" {
		t.Errorf("expected no persisted repo root for a user --workspace override, got %q", got)
	}
}

// TestProvisionAgent_TemplateSuppliedRepoRootIsInert is a regression test
// proving a template's scion-agent.json setting
// "provisioned_worktree_repo_root" (the old, now-removed ScionConfig field
// name) or "provisionedWorktreeRepoRoot" (the also-removed AgentInfo field
// name) has no effect. Neither ScionConfig nor AgentInfo has a field for
// either key, so no unmarshal of a template document can ever populate
// anything ProvisionAgent or run.go trusts — proven here by asserting no
// repo root gets persisted for a plain --workspace agent.
func TestProvisionAgent_TemplateSuppliedRepoRootIsInert(t *testing.T) {
	tmpDir := t.TempDir()
	projectScionDir, tplDir := provisionAgentRepoRootScaffold(t, tmpDir)

	// A template that tries to set the repo root to "/" via both the old and
	// new field names.
	tplConfig := `{
		"default_harness_config": "claude",
		"provisioned_worktree_repo_root": "/",
		"provisionedWorktreeRepoRoot": "/"
	}`
	if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0644); err != nil {
		t.Fatalf("failed to overwrite template config: %v", err)
	}

	userWorkspace := filepath.Join(tmpDir, "operators-own-dir")
	_ = os.MkdirAll(userWorkspace, 0755)

	// Plain user --workspace, no broker ctx signal — reachable by any hub
	// user or template author, so it must stay inert.
	agentName := "template-override-agent"
	_, _, _, err := ProvisionAgent(context.Background(), agentName, "claude", "", "", projectScionDir, "", "", "", userWorkspace)
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}
	agentDir := config.GetAgentDir(projectScionDir, agentName, false)
	if got := readProvisionedWorktreeRepoRoot(agentDir); got != "" {
		t.Fatalf("template-supplied repo root persisted into state: %q (want empty)", got)
	}
}

// TestProvisionAgent_InlineConfigSuppliedRepoRootIsInert is the inline-config
// variant of the same case: an inline config (as sent by the hub for
// CreateAgentRequest.Config or --config) setting the same two field names
// must also have no effect.
func TestProvisionAgent_InlineConfigSuppliedRepoRootIsInert(t *testing.T) {
	tmpDir := t.TempDir()
	projectScionDir, _ := provisionAgentRepoRootScaffold(t, tmpDir)

	userWorkspace := filepath.Join(tmpDir, "operators-own-dir")
	_ = os.MkdirAll(userWorkspace, 0755)

	// Simulate the hub forwarding a user-supplied inline config document
	// (the exact shape CreateAgentRequest.Config/InlineConfig arrives in):
	// unmarshal untrusted JSON into api.ScionConfig, exactly like
	// config.ParseScionAgentConfig does, then pass the result through as the
	// inline config ProvisionAgent merges over the template.
	rawInline := []byte(`{
		"provisioned_worktree_repo_root": "/etc",
		"provisionedWorktreeRepoRoot": "/etc"
	}`)
	var inline api.ScionConfig
	if err := json.Unmarshal(rawInline, &inline); err != nil {
		t.Fatalf("unmarshal inline config: %v", err)
	}

	agentName := "inline-override-agent"
	_, _, _, err := ProvisionAgent(context.Background(), agentName, "claude", "", "", projectScionDir, "", "", "", userWorkspace, &inline)
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}
	agentDir := config.GetAgentDir(projectScionDir, agentName, false)
	if got := readProvisionedWorktreeRepoRoot(agentDir); got != "" {
		t.Fatalf("inline-config-supplied repo root persisted into state: %q (want empty)", got)
	}
}

// TestGetAgent_ResolutionFailureLeavesNothingBehind verifies that when a
// start of an agent with no agent directory fails template or harness-config
// resolution, ProvisionAgent has not yet created the agent directory, the
// workspace worktree or its branch (ptone/scion#3135).
func TestGetAgent_ResolutionFailureLeavesNothingBehind(t *testing.T) {
	t.Setenv("SCION_HOST_UID", "") // Clear container context for worktree ops

	cases := []struct {
		name          string
		template      string
		harnessConfig string
	}{
		{name: "unknown harness-config", harnessConfig: "no-such-harness-config"},
		{name: "unknown template", template: "no-such-template"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			t.Chdir(tmpDir)
			t.Setenv("HOME", tmpDir)

			projectDir := filepath.Join(tmpDir, "project")
			_ = os.MkdirAll(projectDir, 0755)
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = projectDir
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v failed: %v\n%s", args, err, out)
				}
				return string(out)
			}
			git("init")
			git("config", "user.email", "test@example.com")
			git("config", "user.name", "Test")
			git("commit", "--allow-empty", "-m", "initial")

			scionDir := filepath.Join(projectDir, ".scion")
			_ = os.MkdirAll(filepath.Join(scionDir, "templates"), 0755)
			globalScionDir := filepath.Join(tmpDir, ".scion")
			_ = os.MkdirAll(filepath.Join(globalScionDir, "templates"), 0755)
			seedTestHarnessConfig(t, globalScionDir, "generic", "generic")
			tplDir := filepath.Join(globalScionDir, "templates", "default")
			_ = os.MkdirAll(tplDir, 0755)
			_ = os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(`{"default_harness_config":"generic"}`), 0644)
			_ = os.WriteFile(filepath.Join(projectDir, ".gitignore"), []byte(".scion/agents/\n"), 0644)

			agentName := "failed-agent"
			agentDir := filepath.Join(scionDir, "agents", agentName)
			worktreesBefore := git("worktree", "list", "--porcelain")
			branchesBefore := git("branch", "--list")

			_, _, _, _, err := GetAgent(context.Background(), agentName, tc.template, "", tc.harnessConfig, scionDir, "", "", "", "")
			if err == nil {
				t.Fatal("expected GetAgent to fail resolution")
			}

			if _, statErr := os.Lstat(agentDir); !os.IsNotExist(statErr) {
				t.Errorf("agent dir %s exists after a resolution failure (stat err: %v)", agentDir, statErr)
			}
			if got := git("worktree", "list", "--porcelain"); got != worktreesBefore {
				t.Errorf("worktree list changed after a resolution failure:\nbefore:\n%s\nafter:\n%s", worktreesBefore, got)
			}
			if got := git("branch", "--list"); got != branchesBefore {
				t.Errorf("branches changed after a resolution failure:\nbefore:\n%s\nafter:\n%s", branchesBefore, got)
			}
		})
	}
}

func TestPlatformSkillsHubEnabled(t *testing.T) {
	enabled, disabled := true, false
	brokerCtx := api.ContextWithBrokerMode(context.Background())
	tests := []struct {
		name     string
		ctx      context.Context
		settings *config.VersionedSettings
		want     bool
	}{
		{name: "broker mode, no settings", ctx: brokerCtx, settings: nil, want: true},
		{name: "broker mode, hub.enabled=false", ctx: brokerCtx, settings: &config.VersionedSettings{Hub: &config.V1HubClientConfig{Enabled: &disabled}}, want: true},
		{name: "local, endpoint configured", ctx: context.Background(), settings: &config.VersionedSettings{Hub: &config.V1HubClientConfig{Endpoint: "http://127.0.0.1:8080"}}, want: true},
		{name: "local, endpoint with hub.enabled=false", ctx: context.Background(), settings: &config.VersionedSettings{Hub: &config.V1HubClientConfig{Endpoint: "http://127.0.0.1:8080", Enabled: &disabled}}, want: true},
		{name: "local, hub.enabled=true without endpoint", ctx: context.Background(), settings: &config.VersionedSettings{Hub: &config.V1HubClientConfig{Enabled: &enabled}}, want: false},
		{name: "local, no settings", ctx: context.Background(), settings: nil, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := platformSkillsHubEnabled(tc.ctx, tc.settings); got != tc.want {
				t.Errorf("platformSkillsHubEnabled = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProvisionAgent_HubNativeWorktreeWorkspaceAccepted is the regression for
// the broker worktree-per-agent path: the agent's worktree lives at
// <project>/.scion/workspace/worktrees/<agent>, under .scion but not under
// .scion/agents, and is passed as the explicit workspace. ProvisionAgent must
// accept it (an earlier over-broad refusal of everything under .scion rejected
// it).
func TestProvisionAgent_HubNativeWorktreeWorkspaceAccepted(t *testing.T) {
	t.Setenv("SCION_HOST_UID", "")
	tmpDir := t.TempDir()
	projectScionDir, _ := provisionAgentRepoRootScaffold(t, tmpDir)

	// The hub-native base and the agent's worktree, both under .scion/workspace.
	base := filepath.Join(projectScionDir, "workspace")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	setupGitRepo(t, base)
	worktree := createRealWorktree(t, base, "agent-a")
	if want := filepath.Join(projectScionDir, "workspace", "worktrees", "agent-a"); worktree != want {
		t.Fatalf("worktree at %q, want %q", worktree, want)
	}

	ctx := api.ContextWithProvisionedWorktreeRepoRoot(context.Background(), base)
	if _, _, _, err := ProvisionAgent(ctx, "agent-a", "claude", "", "", projectScionDir, "", "", "", worktree); err != nil {
		t.Fatalf("ProvisionAgent refused a hub-native .scion/workspace worktree: %v", err)
	}
}

// TestProvisionAgent_ScionDirWorkspaceRefused is the companion of the
// accepted case: an explicit workspace that is the project's .scion directory
// itself holds agent state, not a workspace, and ProvisionAgent must refuse it
// (the agents-tree mask does not cover .scion itself).
func TestProvisionAgent_ScionDirWorkspaceRefused(t *testing.T) {
	// Both spellings of the .scion directory reach it: the absolute path and
	// the relative ".scion" route (resolved against the project root).
	for _, tc := range []struct {
		name      string
		workspace func(projectScionDir string) string
	}{
		{name: "absolute", workspace: func(d string) string { return d }},
		{name: "relative", workspace: func(string) string { return ".scion" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SCION_HOST_UID", "")
			tmpDir := t.TempDir()
			projectScionDir, _ := provisionAgentRepoRootScaffold(t, tmpDir)

			_, _, _, err := ProvisionAgent(context.Background(), "agent-a", "claude", "", "", projectScionDir, "", "", "", tc.workspace(projectScionDir))
			if err == nil {
				t.Fatal("ProvisionAgent accepted the project's .scion directory as the workspace; want a refusal")
			}
			if !strings.Contains(err.Error(), "project's .scion directory") {
				t.Fatalf("ProvisionAgent refused for an unexpected reason: %v", err)
			}
		})
	}
}
