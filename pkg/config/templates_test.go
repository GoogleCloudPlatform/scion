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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

func TestCreateTemplate(t *testing.T) {
	// Setup a temporary directory for the test
	tmpDir, err := os.MkdirTemp("", "scion-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Override home dir for global templates
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Create a mock project structure
	projectDir := filepath.Join(tmpDir, "project", DotScion)
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Helper to change current working directory
	origWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(filepath.Dir(projectDir)); err != nil {
		t.Fatal(err)
	}

	// Test creating a project template
	tplName := "test-tpl"

	err = CreateTemplate(tplName, false)
	if err != nil {
		t.Fatalf("failed to create project template: %v", err)
	}

	expectedPath := filepath.Join(projectDir, "templates", tplName)
	if _, err := os.Stat(expectedPath); os.IsNotExist(err) {
		t.Errorf("expected template directory %s to exist", expectedPath)
	}

	// Verify key agnostic template files exist
	files := []string{
		"scion-agent.yaml",
		"agents.md",
	}
	for _, f := range files {
		if _, err := os.Stat(filepath.Join(expectedPath, f)); os.IsNotExist(err) {
			t.Errorf("expected file %s to exist in template", f)
		}
	}
	if _, err := os.Stat(filepath.Join(expectedPath, "system-prompt.md")); err == nil {
		t.Error("expected system-prompt.md not to exist in newly created template, but it does")
	} else if !os.IsNotExist(err) {
		t.Errorf("unexpected error checking system-prompt.md: %v", err)
	}

	// Test creating a global template
	globalTplName := "global-tpl"
	err = CreateTemplate(globalTplName, true)
	if err != nil {
		t.Fatalf("failed to create global template: %v", err)
	}

	globalExpectedPath := filepath.Join(tmpDir, GlobalDir, "templates", globalTplName)
	if _, err := os.Stat(globalExpectedPath); os.IsNotExist(err) {
		t.Errorf("expected global template directory %s to exist", globalExpectedPath)
	}

	// Test duplicate template creation fails
	err = CreateTemplate(tplName, false)
	if err == nil {
		t.Error("expected error when creating duplicate template, got nil")
	}
}

func TestDeleteTemplate(t *testing.T) {
	// Setup a temporary directory for the test
	tmpDir, err := os.MkdirTemp("", "scion-test-delete-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Override home dir for global templates
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Create a mock project structure
	projectDir := filepath.Join(tmpDir, "project", DotScion)
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Helper to change current working directory
	origWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(filepath.Dir(projectDir)); err != nil {
		t.Fatal(err)
	}

	// Create templates to delete
	tplName := "test-tpl-delete"

	if err := CreateTemplate(tplName, false); err != nil {
		t.Fatal(err)
	}
	globalTplName := "global-tpl-delete"
	if err := CreateTemplate(globalTplName, true); err != nil {
		t.Fatal(err)
	}

	// Test deleting project template
	if err := DeleteTemplate(tplName, false); err != nil {
		t.Fatalf("failed to delete project template: %v", err)
	}
	expectedPath := filepath.Join(projectDir, "templates", tplName)
	if _, err := os.Stat(expectedPath); !os.IsNotExist(err) {
		t.Errorf("expected template directory %s to be gone", expectedPath)
	}

	// Test deleting global template
	if err := DeleteTemplate(globalTplName, true); err != nil {
		t.Fatalf("failed to delete global template: %v", err)
	}
	globalExpectedPath := filepath.Join(tmpDir, GlobalDir, "templates", globalTplName)
	if _, err := os.Stat(globalExpectedPath); !os.IsNotExist(err) {
		t.Errorf("expected global template directory %s to be gone", globalExpectedPath)
	}

	// Test deleting "gemini" fails
	if err := DeleteTemplate("gemini", false); err == nil {
		t.Error("expected error when deleting gemini template, got nil")
	}

	// Test deleting non-existent template fails
	if err := DeleteTemplate("no-such-template", false); err == nil {
		t.Error("expected error when deleting non-existent template, got nil")
	}
}

func TestUpdateDefaultTemplates(t *testing.T) {
	// Setup a temporary directory for the test
	tmpDir, err := os.MkdirTemp("", "scion-test-update-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Override home dir so global dir resolves to tmpDir
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	globalDefaultDir := filepath.Join(tmpDir, DotScion, "templates", "default")
	defaultScionYAML := filepath.Join(globalDefaultDir, "scion-agent.yaml")

	// First call: no existing default template, should succeed without force
	if err := UpdateDefaultTemplates(false, GetMockHarnesses()); err != nil {
		t.Fatalf("expected first update to succeed, got: %v", err)
	}

	// Verify the default agnostic template was created
	data, err := os.ReadFile(defaultScionYAML)
	if err != nil {
		t.Fatalf("expected scion-agent.yaml to exist after update: %v", err)
	}
	originalContent := string(data)
	if originalContent == "" {
		t.Fatal("expected scion-agent.yaml to have content")
	}

	// Second call without force: should fail because default already exists
	err = UpdateDefaultTemplates(false, GetMockHarnesses())
	if err == nil {
		t.Fatal("expected error when updating existing default without force, got nil")
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("expected error to mention --force, got: %v", err)
	}

	// Corrupt the file to verify force actually overwrites
	corruptContent := "CORRUPT"
	if err := os.WriteFile(defaultScionYAML, []byte(corruptContent), 0644); err != nil {
		t.Fatal(err)
	}

	// Third call with force: should succeed and overwrite
	if err := UpdateDefaultTemplates(true, GetMockHarnesses()); err != nil {
		t.Fatalf("expected force update to succeed, got: %v", err)
	}

	// Verify the default agnostic template was restored
	data, err = os.ReadFile(defaultScionYAML)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) == corruptContent {
		t.Error("expected scion-agent.yaml to be overwritten, but it still contains corrupt content")
	}
}

func TestMergeScionConfig(t *testing.T) {
	trueVal := true
	falseVal := false

	tests := []struct {
		name      string
		base      *api.ScionConfig
		override  *api.ScionConfig
		wantPhase string
	}{
		{
			name:      "override phase",
			base:      &api.ScionConfig{Info: &api.AgentInfo{Phase: "created"}},
			override:  &api.ScionConfig{Info: &api.AgentInfo{Phase: "running"}},
			wantPhase: "running",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MergeScionConfig(tt.base, tt.override)
			if got.Info == nil || got.Info.Phase != tt.wantPhase {
				t.Errorf("MergeScionConfig() Phase = %v, want %v", got.Info.Phase, tt.wantPhase)
			}
		})
	}

	t.Run("model merge", func(t *testing.T) {
		base := &api.ScionConfig{Model: "flash"}
		override := &api.ScionConfig{Model: "pro"}
		got := MergeScionConfig(base, override)
		if got.Model != "pro" {
			t.Errorf("expected model to be pro, got %v", got.Model)
		}
	})

	t.Run("detached merge", func(t *testing.T) {
		base := &api.ScionConfig{Detached: &trueVal}
		override := &api.ScionConfig{Detached: &falseVal}
		got := MergeScionConfig(base, override)
		if got.Detached == nil || *got.Detached != false {
			t.Errorf("expected detached to be false, got %v", got.Detached)
		}
	})

	t.Run("max_turns override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{MaxTurns: api.IntPtr(10)}
		override := &api.ScionConfig{MaxTurns: api.IntPtr(50)}
		got := MergeScionConfig(base, override)
		if !api.IntPtrEqual(got.MaxTurns, api.IntPtr(50)) {
			t.Errorf("expected MaxTurns=50, got %s", api.FormatCountLimit(got.MaxTurns))
		}
	})

	t.Run("max_turns zero override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{MaxTurns: api.IntPtr(10)}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if !api.IntPtrEqual(got.MaxTurns, api.IntPtr(10)) {
			t.Errorf("expected MaxTurns=10, got %s", api.FormatCountLimit(got.MaxTurns))
		}
	})

	t.Run("max_duration override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{MaxDuration: "1h"}
		override := &api.ScionConfig{MaxDuration: "2h"}
		got := MergeScionConfig(base, override)
		if got.MaxDuration != "2h" {
			t.Errorf("expected MaxDuration=2h, got %s", got.MaxDuration)
		}
	})

	t.Run("max_duration empty override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{MaxDuration: "1h"}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.MaxDuration != "1h" {
			t.Errorf("expected MaxDuration=1h, got %s", got.MaxDuration)
		}
	})
}

func TestCloneTemplate(t *testing.T) {
	// Setup a temporary directory for the test
	tmpDir, err := os.MkdirTemp("", "scion-test-clone-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Override home dir for global templates
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Create a mock project structure
	projectDir := filepath.Join(tmpDir, "project", DotScion)
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Helper to change current working directory
	origWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(filepath.Dir(projectDir)); err != nil {
		t.Fatal(err)
	}

	// Create a source template
	srcName := "src-tpl"

	if err := CreateTemplate(srcName, false); err != nil {
		t.Fatal(err)
	}

	// Test cloning to project
	destName := "dest-tpl"
	if err := CloneTemplate(srcName, destName, false); err != nil {
		t.Fatalf("failed to clone template: %v", err)
	}

	expectedPath := filepath.Join(projectDir, "templates", destName)
	if _, err := os.Stat(expectedPath); os.IsNotExist(err) {
		t.Errorf("expected cloned template directory %s to exist", expectedPath)
	}

	// Verify key agnostic template files exist in destination
	files := []string{
		"scion-agent.yaml",
		"agents.md",
	}
	for _, f := range files {
		if _, err := os.Stat(filepath.Join(expectedPath, f)); os.IsNotExist(err) {
			t.Errorf("expected file %s to exist in cloned template", f)
		}
	}
	if _, err := os.Stat(filepath.Join(expectedPath, "system-prompt.md")); err == nil {
		t.Error("expected system-prompt.md not to exist in cloned template, but it does")
	} else if !os.IsNotExist(err) {
		t.Errorf("unexpected error checking system-prompt.md: %v", err)
	}

	// Test cloning to global
	globalDestName := "global-dest-tpl"
	if err := CloneTemplate(srcName, globalDestName, true); err != nil {
		t.Fatalf("failed to clone template to global: %v", err)
	}

	globalExpectedPath := filepath.Join(tmpDir, GlobalDir, "templates", globalDestName)
	if _, err := os.Stat(globalExpectedPath); os.IsNotExist(err) {
		t.Errorf("expected global cloned template directory %s to exist", globalExpectedPath)
	}

	// Test cloning non-existent template fails
	if err := CloneTemplate("no-such-template", "should-fail", false); err == nil {
		t.Error("expected error when cloning non-existent template, got nil")
	}

	// Test cloning to existing destination fails
	if err := CloneTemplate(srcName, destName, false); err == nil {
		t.Error("expected error when cloning to existing destination, got nil")
	}
}

func TestLoadConfigInvalidVolumes(t *testing.T) {
	t.Run("volumes as object instead of array", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-invalid-volumes-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		// Write a config where volumes is an object instead of an array
		configContent := `{
			"harness": "gemini",
			"volumes": {"source": "/foo", "target": "/bar"}
		}`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.json"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		_, err = tpl.LoadConfig()
		if err == nil {
			t.Fatal("LoadConfig() expected error for volumes as object, got nil")
		}
		// Should fail at JSON parse level since volumes expects an array
		t.Logf("Got expected error: %v", err)
	})

	t.Run("volume missing target", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-invalid-volumes-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		configContent := `{
			"harness": "gemini",
			"volumes": [{"source": "/foo"}]
		}`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.json"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		_, err = tpl.LoadConfig()
		if err == nil {
			t.Fatal("LoadConfig() expected error for volume missing target, got nil")
		}
		if !strings.Contains(err.Error(), "missing required field: target") {
			t.Errorf("LoadConfig() error = %q, want containing 'missing required field: target'", err.Error())
		}
	})

	t.Run("valid nfs volume", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-nfs-volumes-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		configContent := `{
			"harness": "gemini",
			"volumes": [{"source": "/scion-workspaces", "target": "/workspace", "type": "nfs", "server": "10.0.0.2"}]
		}`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.json"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		cfg, err := tpl.LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() unexpected error for valid nfs volume: %v", err)
		}
		if len(cfg.Volumes) != 1 {
			t.Fatalf("LoadConfig() expected 1 volume, got %d", len(cfg.Volumes))
		}
		if cfg.Volumes[0].Type != "nfs" {
			t.Errorf("Volume type = %q, want %q", cfg.Volumes[0].Type, "nfs")
		}
		if cfg.Volumes[0].Server != "10.0.0.2" {
			t.Errorf("Volume server = %q, want %q", cfg.Volumes[0].Server, "10.0.0.2")
		}
	})

	t.Run("volume with invalid type", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-invalid-volumes-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		configContent := `{
			"harness": "gemini",
			"volumes": [{"source": "/foo", "target": "/bar", "type": "bogus"}]
		}`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.json"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		_, err = tpl.LoadConfig()
		if err == nil {
			t.Fatal("LoadConfig() expected error for invalid volume type, got nil")
		}
		if !strings.Contains(err.Error(), "invalid type") {
			t.Errorf("LoadConfig() error = %q, want containing 'invalid type'", err.Error())
		}
	})
}

func TestFindTemplateInProjectPath(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "scion-test-project-path-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Override HOME for global templates
	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	// Set CWD to tmpDir so CWD-based resolution won't find any .scion
	origWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(origWd) }()
	_ = os.Chdir(tmpDir)

	// Create a global template
	globalTemplatesDir := filepath.Join(tmpDir, GlobalDir, "templates")
	globalTplDir := filepath.Join(globalTemplatesDir, "my-tpl")
	if err := os.MkdirAll(globalTplDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create a project with its own template
	projectPath := filepath.Join(tmpDir, "some-project", DotScion)
	projectTemplatesDir := filepath.Join(projectPath, "templates")
	projectTplDir := filepath.Join(projectTemplatesDir, "my-tpl")
	if err := os.MkdirAll(projectTplDir, 0755); err != nil {
		t.Fatal(err)
	}

	t.Run("project template found when projectPath is provided", func(t *testing.T) {
		tpl, err := FindTemplateInProjectPath(context.Background(), "my-tpl", projectPath)
		if err != nil {
			t.Fatalf("FindTemplateInProjectPath failed: %v", err)
		}
		if tpl.Path != projectTplDir {
			t.Errorf("expected path %q, got %q", projectTplDir, tpl.Path)
		}
		if tpl.Scope != "project" {
			t.Errorf("expected scope 'project', got %q", tpl.Scope)
		}
	})

	t.Run("falls back to global when project has no template", func(t *testing.T) {
		tpl, err := FindTemplateInProjectPath(context.Background(), "my-tpl", filepath.Join(tmpDir, "empty-project"))
		if err != nil {
			t.Fatalf("FindTemplateInProjectPath failed: %v", err)
		}
		if tpl.Path != globalTplDir {
			t.Errorf("expected path %q, got %q", globalTplDir, tpl.Path)
		}
		if tpl.Scope != "global" {
			t.Errorf("expected scope 'global', got %q", tpl.Scope)
		}
	})

	t.Run("falls back to FindTemplate when projectPath is empty", func(t *testing.T) {
		// With empty projectPath and CWD having no .scion, should fall back to global
		tpl, err := FindTemplateInProjectPath(context.Background(), "my-tpl", "")
		if err != nil {
			t.Fatalf("FindTemplateInProjectPath failed: %v", err)
		}
		if tpl.Path != globalTplDir {
			t.Errorf("expected path %q, got %q", globalTplDir, tpl.Path)
		}
	})

	t.Run("returns error when template not found anywhere", func(t *testing.T) {
		_, err := FindTemplateInProjectPath(context.Background(), "nonexistent", projectPath)
		if err == nil {
			t.Fatal("expected error for nonexistent template, got nil")
		}
		if !strings.Contains(err.Error(), "not found") {
			t.Errorf("expected error to contain 'not found', got: %v", err)
		}
		// ptone/scion#1316 fault 3: callers must be able to distinguish "this
		// named template does not exist" from any other failure via
		// errors.Is, so the runtime broker can report a 404 naming the
		// resource instead of folding it into a generic 5xx.
		if !errors.Is(err, ErrTemplateNotFound) {
			t.Errorf("expected errors.Is(err, ErrTemplateNotFound) to be true, got err: %v", err)
		}
	})

	t.Run("absolute path outside the hydration roots is refused", func(t *testing.T) {
		// A project-scoped lookup does not accept an arbitrary absolute
		// directory: the request's template value is never a host path.
		withHydrationRoots(t)
		if _, err := FindTemplateInProjectPath(context.Background(), globalTplDir, projectPath); !errors.Is(err, ErrTemplateRefNotAllowed) {
			t.Fatalf("FindTemplateInProjectPath(absolute, no roots) error = %v, want ErrTemplateRefNotAllowed", err)
		}
	})

	t.Run("absolute path below a hydration root bypasses project resolution", func(t *testing.T) {
		// Below a registered hydration root (the broker's template cache),
		// an absolute directory is the template, without project lookup.
		withHydrationRoots(t, filepath.Dir(globalTplDir))
		tpl, err := FindTemplateInProjectPath(context.Background(), globalTplDir, projectPath)
		if err != nil {
			t.Fatalf("FindTemplateInProjectPath failed: %v", err)
		}
		if tpl.Path != globalTplDir {
			t.Errorf("expected path %q, got %q", globalTplDir, tpl.Path)
		}
	})
}

func TestFindTemplateInProjectPath_GitProjectInRepoTemplates(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Simulate a git project: in-repo .scion/ with project-id and templates/ in-repo.
	// Templates live in-repo so they can be committed to the repository.
	projectDir := filepath.Join(t.TempDir(), "my-git-project", ".scion")
	_ = os.MkdirAll(projectDir, 0755)
	if err := WriteProjectID(projectDir, "550e8400-e29b-41d4-a716-446655440000"); err != nil {
		t.Fatal(err)
	}

	// Templates are stored in the in-repo .scion/templates/ directory
	inRepoTplDir := filepath.Join(projectDir, "templates", "my-tpl")
	if err := os.MkdirAll(inRepoTplDir, 0755); err != nil {
		t.Fatal(err)
	}

	tpl, err := FindTemplateInProjectPath(context.Background(), "my-tpl", projectDir)
	if err != nil {
		t.Fatalf("FindTemplateInProjectPath failed: %v", err)
	}
	if tpl.Path != inRepoTplDir {
		t.Errorf("expected template path %q, got %q", inRepoTplDir, tpl.Path)
	}
	if tpl.Scope != "project" {
		t.Errorf("expected scope 'project', got %q", tpl.Scope)
	}
}

func TestGetTemplateChainInProject(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "scion-test-chain-project-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	origWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(origWd) }()
	_ = os.Chdir(tmpDir)

	// Create project template
	projectPath := filepath.Join(tmpDir, "project", DotScion)
	projectTplDir := filepath.Join(projectPath, "templates", "test-tpl")
	if err := os.MkdirAll(projectTplDir, 0755); err != nil {
		t.Fatal(err)
	}

	// No default template exists on disk, so it is hydrated from the embedded
	// copy into the global templates dir and prepended to the chain.
	chain, err := GetTemplateChainInProject(context.Background(), "test-tpl", projectPath)
	if err != nil {
		t.Fatalf("GetTemplateChainInProject failed: %v", err)
	}
	if len(chain) != 2 {
		t.Fatalf("expected chain length 2, got %d", len(chain))
	}
	hydratedDefault := filepath.Join(tmpDir, GlobalDir, "templates", "default")
	if chain[0].Path != hydratedDefault {
		t.Errorf("expected chain[0] path %q, got %q", hydratedDefault, chain[0].Path)
	}
	if chain[1].Path != projectTplDir {
		t.Errorf("expected chain[1] path %q, got %q", projectTplDir, chain[1].Path)
	}
}

func TestGetTemplateChainInProjectWithDefault(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "scion-test-chain-default-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	origHome := os.Getenv("HOME")
	_ = os.Setenv("HOME", tmpDir)
	defer func() { _ = os.Setenv("HOME", origHome) }()

	origWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(origWd) }()
	_ = os.Chdir(tmpDir)

	projectPath := filepath.Join(tmpDir, "project", DotScion)

	// Create both default and custom templates in the project
	defaultTplDir := filepath.Join(projectPath, "templates", "default")
	customTplDir := filepath.Join(projectPath, "templates", "custom")
	if err := os.MkdirAll(defaultTplDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(customTplDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Non-default template should produce a 2-link chain: [default, custom]
	chain, err := GetTemplateChainInProject(context.Background(), "custom", projectPath)
	if err != nil {
		t.Fatalf("GetTemplateChainInProject failed: %v", err)
	}
	if len(chain) != 2 {
		t.Fatalf("expected chain length 2, got %d", len(chain))
	}
	if chain[0].Path != defaultTplDir {
		t.Errorf("expected chain[0] path %q, got %q", defaultTplDir, chain[0].Path)
	}
	if chain[1].Path != customTplDir {
		t.Errorf("expected chain[1] path %q, got %q", customTplDir, chain[1].Path)
	}

	// Default template itself should produce a 1-link chain: [default]
	chain, err = GetTemplateChainInProject(context.Background(), "default", projectPath)
	if err != nil {
		t.Fatalf("GetTemplateChainInProject for default failed: %v", err)
	}
	if len(chain) != 1 {
		t.Fatalf("expected chain length 1 for default, got %d", len(chain))
	}
	if chain[0].Path != defaultTplDir {
		t.Errorf("expected path %q, got %q", defaultTplDir, chain[0].Path)
	}
}

// Broker instances have no seeded ~/.scion/templates/default. The chain must still
// carry the default template — hydrated from the embedded copy — so that its home
// files (.tmux.conf, .zshrc, .gitconfig) reach provisioned agents.
func TestGetTemplateChainInProject_HydratesDefaultFromEmbedded(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Chdir(tmpDir)

	// Global templates dir holds a custom template but no default.
	customTplDir := filepath.Join(tmpDir, GlobalDir, "templates", "my-custom")
	if err := os.MkdirAll(filepath.Join(customTplDir, "home"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customTplDir, "home", "custom-file"), []byte("custom"), 0644); err != nil {
		t.Fatal(err)
	}

	chain, err := GetTemplateChainInProject(context.Background(), "my-custom", "")
	if err != nil {
		t.Fatalf("GetTemplateChainInProject failed: %v", err)
	}

	if len(chain) != 2 {
		t.Fatalf("expected 2 templates in chain, got %d", len(chain))
	}
	if chain[0].Name != "default" {
		t.Errorf("expected first template to be 'default', got %q", chain[0].Name)
	}
	if chain[1].Name != "my-custom" {
		t.Errorf("expected second template to be 'my-custom', got %q", chain[1].Name)
	}

	// The hydrated default must carry the common home files.
	tmuxPath := filepath.Join(chain[0].Path, "home", ".tmux.conf")
	if _, err := os.Stat(tmuxPath); err != nil {
		t.Errorf("hydrated default template is missing .tmux.conf: %v", err)
	}
}

func TestGetTemplateChainInProject_HydratesDefaultWhenPrimary(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Chdir(tmpDir)

	// No templates at all — default should be hydrated from the embedded copy.
	chain, err := GetTemplateChainInProject(context.Background(), "default", "")
	if err != nil {
		t.Fatalf("GetTemplateChainInProject failed: %v", err)
	}

	if len(chain) != 1 {
		t.Fatalf("expected 1 template in chain, got %d", len(chain))
	}
	if chain[0].Name != "default" {
		t.Errorf("expected template to be 'default', got %q", chain[0].Name)
	}
	tmuxPath := filepath.Join(chain[0].Path, "home", ".tmux.conf")
	if _, err := os.Stat(tmuxPath); err != nil {
		t.Errorf("hydrated default template is missing .tmux.conf: %v", err)
	}
}

// An existing default template short-circuits hydration entirely: the lookup fast
// path finds the directory, so seeding never runs and the user's tree is untouched.
func TestGetTemplateChainInProject_ExistingDefaultIsNotReseeded(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Chdir(tmpDir)

	defaultHome := filepath.Join(tmpDir, GlobalDir, "templates", "default", "home")
	if err := os.MkdirAll(defaultHome, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultHome, ".tmux.conf"), []byte("user-custom"), 0644); err != nil {
		t.Fatal(err)
	}

	chain, err := GetTemplateChainInProject(context.Background(), "default", "")
	if err != nil {
		t.Fatalf("GetTemplateChainInProject failed: %v", err)
	}
	if len(chain) != 1 {
		t.Fatalf("expected 1 template in chain, got %d", len(chain))
	}

	// Verify the user's .tmux.conf was not overwritten.
	data, err := os.ReadFile(filepath.Join(defaultHome, ".tmux.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "user-custom" {
		t.Errorf("existing .tmux.conf was overwritten, got %q", string(data))
	}

	// Verify seeding did NOT run — .zshrc should be absent because the fast path
	// found the directory and skipped hydration entirely.
	if _, err := os.Stat(filepath.Join(defaultHome, ".zshrc")); err == nil {
		t.Error(".zshrc exists — SeedAgnosticTemplate ran despite existing default template")
	}
}

// Hydration is published atomically, so concurrent callers must each receive a
// fully-seeded default template rather than one mid-write.
//
// The per-caller failure rate against the pre-fix implementation is only ~7%, so a
// single 16-way trial detects a regression roughly one run in five. Repeating the
// trial takes detection to reliable. The fresh HOME per trial is load-bearing:
// reusing one HOME yields exactly one hydration no matter how many trials run.
func TestGetTemplateChainInProject_ConcurrentHydration(t *testing.T) {
	const trials = 20
	for trial := 0; trial < trials; trial++ {
		t.Run(fmt.Sprintf("trial-%d", trial), func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Setenv("HOME", tmpDir)
			t.Chdir(tmpDir)

			const goroutines = 16
			var wg sync.WaitGroup
			var start sync.WaitGroup
			errs := make([]error, goroutines)
			chains := make([][]*Template, goroutines)
			// The template contents must be observed inside the goroutine, immediately
			// after the call returns: waiting until every goroutine has finished would
			// let the slowest seeder complete the tree and mask a torn read.
			statErrs := make([]error, goroutines)

			start.Add(1)
			wg.Add(goroutines)
			for i := 0; i < goroutines; i++ {
				go func(idx int) {
					defer wg.Done()
					start.Wait()
					chain, err := GetTemplateChainInProject(context.Background(), "default", "")
					errs[idx] = err
					chains[idx] = chain
					if err == nil && len(chain) == 1 {
						_, statErrs[idx] = os.Stat(filepath.Join(chain[0].Path, "home", ".tmux.conf"))
					}
				}(i)
			}
			start.Done()
			wg.Wait()

			for i := 0; i < goroutines; i++ {
				if errs[i] != nil {
					t.Errorf("goroutine %d: GetTemplateChainInProject failed: %v", i, errs[i])
					continue
				}
				if len(chains[i]) != 1 {
					t.Errorf("goroutine %d: expected 1 template, got %d", i, len(chains[i]))
					continue
				}
				if statErrs[i] != nil {
					t.Errorf("goroutine %d: hydrated default template missing .tmux.conf: %v", i, statErrs[i])
				}
			}
		})
	}
}

func TestImageFieldLoadingAndMerging(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "scion-test-image-field")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// 1. Test LoadConfig
	configContent := `{
		"image": "custom-image:v1",
		"harness": "test-harness"
	}`
	configPath := filepath.Join(tmpDir, "scion-agent.json")
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	tpl := &Template{Path: tmpDir}
	cfg, err := tpl.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if cfg.Image != "custom-image:v1" {
		t.Errorf("expected Image to be 'custom-image:v1', got '%s'", cfg.Image)
	}

	// 2. Test MergeScionConfig
	base := &api.ScionConfig{
		Image: "base-image:v1",
	}
	override := &api.ScionConfig{
		Image: "override-image:v1",
	}

	result := MergeScionConfig(base, override)
	if result.Image != "override-image:v1" {
		t.Errorf("MergeScionConfig: expected 'override-image:v1', got '%s'", result.Image)
	}

	// Test merge with empty override
	overrideEmpty := &api.ScionConfig{}
	resultEmpty := MergeScionConfig(base, overrideEmpty)
	if resultEmpty.Image != "base-image:v1" {
		t.Errorf("MergeScionConfig (empty override): expected 'base-image:v1', got '%s'", resultEmpty.Image)
	}
}

func TestMergeScionConfigServices(t *testing.T) {
	t.Run("override replaces base services", func(t *testing.T) {
		base := &api.ScionConfig{
			Services: []api.ServiceSpec{
				{Name: "svc1", Command: []string{"cmd1"}},
			},
		}
		override := &api.ScionConfig{
			Services: []api.ServiceSpec{
				{Name: "svc2", Command: []string{"cmd2"}},
				{Name: "svc3", Command: []string{"cmd3"}},
			},
		}
		result := MergeScionConfig(base, override)
		if len(result.Services) != 2 {
			t.Fatalf("expected 2 services, got %d", len(result.Services))
		}
		if result.Services[0].Name != "svc2" || result.Services[1].Name != "svc3" {
			t.Errorf("expected services [svc2, svc3], got [%s, %s]", result.Services[0].Name, result.Services[1].Name)
		}
	})

	t.Run("nil override preserves base services", func(t *testing.T) {
		base := &api.ScionConfig{
			Services: []api.ServiceSpec{
				{Name: "svc1", Command: []string{"cmd1"}},
			},
		}
		override := &api.ScionConfig{}
		result := MergeScionConfig(base, override)
		if len(result.Services) != 1 || result.Services[0].Name != "svc1" {
			t.Errorf("expected base services preserved, got %v", result.Services)
		}
	})

	t.Run("override with empty slice clears services", func(t *testing.T) {
		base := &api.ScionConfig{
			Services: []api.ServiceSpec{
				{Name: "svc1", Command: []string{"cmd1"}},
			},
		}
		override := &api.ScionConfig{
			Services: []api.ServiceSpec{},
		}
		result := MergeScionConfig(base, override)
		if len(result.Services) != 0 {
			t.Errorf("expected empty services, got %v", result.Services)
		}
	})

	t.Run("no base services with override", func(t *testing.T) {
		base := &api.ScionConfig{}
		override := &api.ScionConfig{
			Services: []api.ServiceSpec{
				{Name: "svc1", Command: []string{"cmd1"}},
			},
		}
		result := MergeScionConfig(base, override)
		if len(result.Services) != 1 || result.Services[0].Name != "svc1" {
			t.Errorf("expected override services, got %v", result.Services)
		}
	})
}

func TestMergeScionConfigMCPServers(t *testing.T) {
	t.Run("override merges by key with base", func(t *testing.T) {
		base := &api.ScionConfig{
			MCPServers: map[string]api.MCPServerConfig{
				"a": {Transport: api.MCPTransportStdio, Command: "a-cmd"},
				"b": {Transport: api.MCPTransportStdio, Command: "b-cmd"},
			},
		}
		override := &api.ScionConfig{
			MCPServers: map[string]api.MCPServerConfig{
				"b": {Transport: api.MCPTransportStdio, Command: "b-override"},
				"c": {Transport: api.MCPTransportStdio, Command: "c-cmd"},
			},
		}
		result := MergeScionConfig(base, override)
		if len(result.MCPServers) != 3 {
			t.Fatalf("expected 3 entries, got %d", len(result.MCPServers))
		}
		if result.MCPServers["a"].Command != "a-cmd" {
			t.Errorf("expected base 'a' preserved, got %q", result.MCPServers["a"].Command)
		}
		if result.MCPServers["b"].Command != "b-override" {
			t.Errorf("expected override 'b', got %q", result.MCPServers["b"].Command)
		}
		if result.MCPServers["c"].Command != "c-cmd" {
			t.Errorf("expected override 'c', got %q", result.MCPServers["c"].Command)
		}
	})

	t.Run("nil override preserves base", func(t *testing.T) {
		base := &api.ScionConfig{
			MCPServers: map[string]api.MCPServerConfig{
				"a": {Transport: api.MCPTransportStdio, Command: "a-cmd"},
			},
		}
		override := &api.ScionConfig{}
		result := MergeScionConfig(base, override)
		if len(result.MCPServers) != 1 || result.MCPServers["a"].Command != "a-cmd" {
			t.Errorf("expected base preserved, got %v", result.MCPServers)
		}
	})

	t.Run("base nil, override sets", func(t *testing.T) {
		base := &api.ScionConfig{}
		override := &api.ScionConfig{
			MCPServers: map[string]api.MCPServerConfig{
				"a": {Transport: api.MCPTransportStdio, Command: "a-cmd"},
			},
		}
		result := MergeScionConfig(base, override)
		if len(result.MCPServers) != 1 || result.MCPServers["a"].Command != "a-cmd" {
			t.Errorf("expected override set, got %v", result.MCPServers)
		}
	})
}

func TestLoadConfigMCPServers(t *testing.T) {
	tmp := t.TempDir()
	good := filepath.Join(tmp, "scion-agent.yaml")
	if err := os.WriteFile(good, []byte(`schema_version: "1"
mcp_servers:
  chrome-devtools:
    transport: stdio
    command: chrome-devtools-mcp
    args: ["--headless"]
  remote_api:
    transport: sse
    url: "http://localhost:8080/mcp/sse"
`), 0644); err != nil {
		t.Fatal(err)
	}
	tpl := &Template{Path: tmp}
	cfg, err := tpl.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.MCPServers["chrome-devtools"].Command != "chrome-devtools-mcp" {
		t.Errorf("expected chrome-devtools command, got %q", cfg.MCPServers["chrome-devtools"].Command)
	}
	if cfg.MCPServers["remote_api"].URL != "http://localhost:8080/mcp/sse" {
		t.Errorf("expected remote_api URL, got %q", cfg.MCPServers["remote_api"].URL)
	}

	bad := filepath.Join(tmp, "scion-agent.yaml")
	if err := os.WriteFile(bad, []byte(`schema_version: "1"
mcp_servers:
  bad:
    transport: stdio
`), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := tpl.LoadConfig(); err == nil || !strings.Contains(err.Error(), "requires command") {
		t.Errorf("expected stdio-without-command validation error, got: %v", err)
	}
}

func TestValidateAgnosticTemplate_RejectsHarnessField(t *testing.T) {
	cfg := &api.ScionConfig{Harness: "claude"}
	err := ValidateAgnosticTemplate(cfg)
	if err == nil {
		t.Fatal("expected error when harness field is set, got nil")
	}
	if !strings.Contains(err.Error(), "'harness' field is no longer supported") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestValidateAgnosticTemplate_ValidTemplate(t *testing.T) {
	cfg := &api.ScionConfig{
		DefaultHarnessConfig: "gemini",
		AgentInstructions:    "agents.md",
		SystemPrompt:         "system-prompt.md",
	}
	err := ValidateAgnosticTemplate(cfg)
	if err != nil {
		t.Fatalf("expected no error for valid agnostic template, got: %v", err)
	}
}

func TestValidateTemplatePreflightBytes_RejectsBrokerPreflightViolations(t *testing.T) {
	t.Run("top-level harness field in YAML", func(t *testing.T) {
		findings, err := ValidateTemplatePreflightBytes("scion-agent.yaml", []byte("harness: claude\n"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(findings) != 1 || findings[0].Path != "harness" || !strings.Contains(findings[0].Message, "'harness' field is no longer supported") {
			t.Fatalf("got findings %+v, want single 'harness' finding", findings)
		}
	})

	t.Run("top-level harness field in JSON", func(t *testing.T) {
		findings, err := ValidateTemplatePreflightBytes("scion-agent.json", []byte(`{"harness":"claude"}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(findings) != 1 || findings[0].Path != "harness" {
			t.Fatalf("got findings %+v, want single 'harness' finding", findings)
		}
	})

	t.Run("reserved shell default_harness_config", func(t *testing.T) {
		findings, err := ValidateTemplatePreflightBytes("scion-agent.yaml", []byte("default_harness_config: shell\n"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(findings) != 1 || findings[0].Path != "default_harness_config" {
			t.Fatalf("got findings %+v, want single 'default_harness_config' finding", findings)
		}
	})

	t.Run("invalid message_mode and clone_depth", func(t *testing.T) {
		findings, err := ValidateTemplatePreflightBytes("scion-agent.yaml", []byte("message_mode: bogus\nclone_depth: 0\n"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		paths := map[string]bool{}
		for _, f := range findings {
			paths[f.Path] = true
		}
		if !paths["message_mode"] || !paths["clone_depth"] {
			t.Fatalf("expected findings for message_mode and clone_depth, got %+v", findings)
		}
	})

	t.Run("ValidateTemplateAgentConfig includes preflight harness finding", func(t *testing.T) {
		findings, err := ValidateTemplateAgentConfig("scion-agent.yaml", []byte("harness: claude\n"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(findings) != 1 || findings[0].Path != "harness" {
			t.Fatalf("ValidateTemplateAgentConfig findings = %+v, want single 'harness' finding", findings)
		}
	})

	t.Run("ValidateAgnosticTemplate returns typed TemplatePreflightError", func(t *testing.T) {
		err := ValidateAgnosticTemplate(&api.ScionConfig{Harness: "claude"})
		var tpe *TemplatePreflightError
		if !errors.As(err, &tpe) {
			t.Fatalf("expected *TemplatePreflightError, got %T: %v", err, err)
		}
		if tpe.Field != "harness" || !strings.Contains(tpe.PublicMessage(), `"harness"`) {
			t.Errorf("TemplatePreflightError = %+v, PublicMessage = %q", tpe, tpe.PublicMessage())
		}
	})
}

func TestMergeScionConfig_NewFields(t *testing.T) {
	t.Run("kubernetes override merges all supported fields", func(t *testing.T) {
		base := &api.ScionConfig{
			Kubernetes: &api.KubernetesConfig{
				Context:            "base-ctx",
				Namespace:          "base-ns",
				RuntimeClassName:   "base-runtime",
				ServiceAccountName: "base-sa",
				PriorityClassName:  "base-priority",
				Resources: &api.K8sResources{
					Requests: map[string]string{"cpu": "250m"},
					Limits:   map[string]string{"memory": "512Mi"},
				},
				NodeSelector:          map[string]string{"base": "true"},
				Tolerations:           []api.K8sToleration{{Key: "base", Operator: "Exists"}},
				ImagePullPolicy:       "IfNotPresent",
				SharedDirStorageClass: "base-sc",
				SharedDirSize:         "10Gi",
			},
		}
		override := &api.ScionConfig{
			Kubernetes: &api.KubernetesConfig{
				Context:            "override-ctx",
				Namespace:          "override-ns",
				RuntimeClassName:   "override-runtime",
				ServiceAccountName: "override-sa",
				PriorityClassName:  "override-priority",
				Resources: &api.K8sResources{
					Requests: map[string]string{"memory": "1Gi"},
					Limits:   map[string]string{"cpu": "500m"},
				},
				NodeSelector:          map[string]string{"override": "true"},
				Tolerations:           []api.K8sToleration{{Key: "override", Operator: "Equal", Value: "true"}},
				ImagePullPolicy:       "Never",
				SharedDirStorageClass: "override-sc",
				SharedDirSize:         "20Gi",
			},
		}

		got := MergeScionConfig(base, override)
		if got.Kubernetes == nil {
			t.Fatal("expected Kubernetes config to be present")
		}
		if got.Kubernetes.Context != "override-ctx" {
			t.Errorf("expected Context override, got %q", got.Kubernetes.Context)
		}
		if got.Kubernetes.Namespace != "override-ns" {
			t.Errorf("expected Namespace override, got %q", got.Kubernetes.Namespace)
		}
		if got.Kubernetes.RuntimeClassName != "override-runtime" {
			t.Errorf("expected RuntimeClassName override, got %q", got.Kubernetes.RuntimeClassName)
		}
		if got.Kubernetes.ServiceAccountName != "override-sa" {
			t.Errorf("expected ServiceAccountName override, got %q", got.Kubernetes.ServiceAccountName)
		}
		if got.Kubernetes.PriorityClassName != "override-priority" {
			t.Errorf("expected PriorityClassName override, got %q", got.Kubernetes.PriorityClassName)
		}
		if got.Kubernetes.ImagePullPolicy != "Never" {
			t.Errorf("expected ImagePullPolicy override, got %q", got.Kubernetes.ImagePullPolicy)
		}
		if got.Kubernetes.SharedDirStorageClass != "override-sc" {
			t.Errorf("expected SharedDirStorageClass override, got %q", got.Kubernetes.SharedDirStorageClass)
		}
		if got.Kubernetes.SharedDirSize != "20Gi" {
			t.Errorf("expected SharedDirSize override, got %q", got.Kubernetes.SharedDirSize)
		}
		if got.Kubernetes.Resources == nil {
			t.Fatal("expected Resources override to be present")
		}
		if got.Kubernetes.Resources.Requests["cpu"] != "250m" || got.Kubernetes.Resources.Requests["memory"] != "1Gi" {
			t.Errorf("expected Requests maps merged, got %#v", got.Kubernetes.Resources.Requests)
		}
		if got.Kubernetes.Resources.Limits["memory"] != "512Mi" || got.Kubernetes.Resources.Limits["cpu"] != "500m" {
			t.Errorf("expected Limits maps merged, got %#v", got.Kubernetes.Resources.Limits)
		}
		if len(got.Kubernetes.NodeSelector) != 2 || got.Kubernetes.NodeSelector["base"] != "true" || got.Kubernetes.NodeSelector["override"] != "true" {
			t.Errorf("expected NodeSelector merged, got %#v", got.Kubernetes.NodeSelector)
		}
		if len(got.Kubernetes.Tolerations) != 1 || got.Kubernetes.Tolerations[0].Key != "override" {
			t.Errorf("expected Tolerations override, got %#v", got.Kubernetes.Tolerations)
		}
		if base.Kubernetes.ImagePullPolicy != "IfNotPresent" {
			t.Errorf("expected base Kubernetes config to remain unchanged, got %q", base.Kubernetes.ImagePullPolicy)
		}
	})

	t.Run("kubernetes empty override keeps base values", func(t *testing.T) {
		base := &api.ScionConfig{
			Kubernetes: &api.KubernetesConfig{
				ServiceAccountName:    "base-sa",
				ImagePullPolicy:       "Never",
				SharedDirStorageClass: "base-sc",
				SharedDirSize:         "10Gi",
			},
		}

		got := MergeScionConfig(base, &api.ScionConfig{Kubernetes: &api.KubernetesConfig{}})
		if got.Kubernetes == nil {
			t.Fatal("expected Kubernetes config to be preserved")
		}
		if got.Kubernetes.ServiceAccountName != "base-sa" {
			t.Errorf("expected ServiceAccountName preserved, got %q", got.Kubernetes.ServiceAccountName)
		}
		if got.Kubernetes.ImagePullPolicy != "Never" {
			t.Errorf("expected ImagePullPolicy preserved, got %q", got.Kubernetes.ImagePullPolicy)
		}
		if got.Kubernetes.SharedDirStorageClass != "base-sc" {
			t.Errorf("expected SharedDirStorageClass preserved, got %q", got.Kubernetes.SharedDirStorageClass)
		}
		if got.Kubernetes.SharedDirSize != "10Gi" {
			t.Errorf("expected SharedDirSize preserved, got %q", got.Kubernetes.SharedDirSize)
		}
	})

	t.Run("agent_instructions override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{AgentInstructions: "base-agents.md"}
		override := &api.ScionConfig{AgentInstructions: "override-agents.md"}
		got := MergeScionConfig(base, override)
		if got.AgentInstructions != "override-agents.md" {
			t.Errorf("expected AgentInstructions='override-agents.md', got %q", got.AgentInstructions)
		}
	})

	t.Run("agent_instructions empty override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{AgentInstructions: "base-agents.md"}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.AgentInstructions != "base-agents.md" {
			t.Errorf("expected AgentInstructions='base-agents.md', got %q", got.AgentInstructions)
		}
	})

	t.Run("system_prompt override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{SystemPrompt: "base-prompt.md"}
		override := &api.ScionConfig{SystemPrompt: "override-prompt.md"}
		got := MergeScionConfig(base, override)
		if got.SystemPrompt != "override-prompt.md" {
			t.Errorf("expected SystemPrompt='override-prompt.md', got %q", got.SystemPrompt)
		}
	})

	t.Run("system_prompt empty override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{SystemPrompt: "base-prompt.md"}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.SystemPrompt != "base-prompt.md" {
			t.Errorf("expected SystemPrompt='base-prompt.md', got %q", got.SystemPrompt)
		}
	})

	t.Run("default_harness_config override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{DefaultHarnessConfig: "gemini"}
		override := &api.ScionConfig{DefaultHarnessConfig: "claude"}
		got := MergeScionConfig(base, override)
		if got.DefaultHarnessConfig != "claude" {
			t.Errorf("expected DefaultHarnessConfig='claude', got %q", got.DefaultHarnessConfig)
		}
	})

	t.Run("default_harness_config empty override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{DefaultHarnessConfig: "gemini"}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.DefaultHarnessConfig != "gemini" {
			t.Errorf("expected DefaultHarnessConfig='gemini', got %q", got.DefaultHarnessConfig)
		}
	})

	t.Run("hub endpoint override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{Hub: &api.AgentHubConfig{Endpoint: "https://base-hub.example.com"}}
		override := &api.ScionConfig{Hub: &api.AgentHubConfig{Endpoint: "https://override-hub.example.com"}}
		got := MergeScionConfig(base, override)
		if got.Hub == nil || got.Hub.Endpoint != "https://override-hub.example.com" {
			t.Errorf("expected Hub.Endpoint='https://override-hub.example.com', got %v", got.Hub)
		}
	})

	t.Run("hub nil override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{Hub: &api.AgentHubConfig{Endpoint: "https://base-hub.example.com"}}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.Hub == nil || got.Hub.Endpoint != "https://base-hub.example.com" {
			t.Errorf("expected Hub.Endpoint='https://base-hub.example.com', got %v", got.Hub)
		}
	})

	t.Run("hub override on nil base", func(t *testing.T) {
		base := &api.ScionConfig{}
		override := &api.ScionConfig{Hub: &api.AgentHubConfig{Endpoint: "https://new-hub.example.com"}}
		got := MergeScionConfig(base, override)
		if got.Hub == nil || got.Hub.Endpoint != "https://new-hub.example.com" {
			t.Errorf("expected Hub.Endpoint='https://new-hub.example.com', got %v", got.Hub)
		}
	})
}

func TestMergeScionConfig_TaskFlag(t *testing.T) {
	t.Run("task_flag override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{TaskFlag: "--task"}
		override := &api.ScionConfig{TaskFlag: "--input"}
		got := MergeScionConfig(base, override)
		if got.TaskFlag != "--input" {
			t.Errorf("expected TaskFlag='--input', got %q", got.TaskFlag)
		}
	})

	t.Run("task_flag empty override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{TaskFlag: "--input"}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.TaskFlag != "--input" {
			t.Errorf("expected TaskFlag='--input', got %q", got.TaskFlag)
		}
	})

	t.Run("task_flag set on nil base", func(t *testing.T) {
		got := MergeScionConfig(nil, &api.ScionConfig{TaskFlag: "--input"})
		if got.TaskFlag != "--input" {
			t.Errorf("expected TaskFlag='--input', got %q", got.TaskFlag)
		}
	})
}

func TestMergeScionConfig_InlineConfigFields(t *testing.T) {
	t.Run("user override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{User: "root"}
		override := &api.ScionConfig{User: "scion"}
		got := MergeScionConfig(base, override)
		if got.User != "scion" {
			t.Errorf("expected User='scion', got %q", got.User)
		}
	})

	t.Run("user empty override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{User: "scion"}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.User != "scion" {
			t.Errorf("expected User='scion', got %q", got.User)
		}
	})

	t.Run("task override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{Task: "old task"}
		override := &api.ScionConfig{Task: "new task"}
		got := MergeScionConfig(base, override)
		if got.Task != "new task" {
			t.Errorf("expected Task='new task', got %q", got.Task)
		}
	})

	t.Run("task empty override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{Task: "existing task"}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.Task != "existing task" {
			t.Errorf("expected Task='existing task', got %q", got.Task)
		}
	})

	t.Run("branch override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{Branch: "main"}
		override := &api.ScionConfig{Branch: "feature-branch"}
		got := MergeScionConfig(base, override)
		if got.Branch != "feature-branch" {
			t.Errorf("expected Branch='feature-branch', got %q", got.Branch)
		}
	})

	t.Run("branch empty override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{Branch: "develop"}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.Branch != "develop" {
			t.Errorf("expected Branch='develop', got %q", got.Branch)
		}
	})

	t.Run("max_model_calls override replaces base", func(t *testing.T) {
		base := &api.ScionConfig{MaxModelCalls: api.IntPtr(100)}
		override := &api.ScionConfig{MaxModelCalls: api.IntPtr(200)}
		got := MergeScionConfig(base, override)
		if !api.IntPtrEqual(got.MaxModelCalls, api.IntPtr(200)) {
			t.Errorf("expected MaxModelCalls=200, got %s", api.FormatCountLimit(got.MaxModelCalls))
		}
	})

	t.Run("max_model_calls zero override keeps base", func(t *testing.T) {
		base := &api.ScionConfig{MaxModelCalls: api.IntPtr(150)}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if !api.IntPtrEqual(got.MaxModelCalls, api.IntPtr(150)) {
			t.Errorf("expected MaxModelCalls=150, got %s", api.FormatCountLimit(got.MaxModelCalls))
		}
	})

	t.Run("full inline config merge over template", func(t *testing.T) {
		template := &api.ScionConfig{
			Model:         "claude-sonnet-4-6",
			MaxTurns:      api.IntPtr(100),
			HarnessConfig: "claude-default",
			User:          "root",
		}
		inline := &api.ScionConfig{
			Model:  "claude-opus-4-6",
			Task:   "Review the code",
			Branch: "review-branch",
			User:   "scion",
		}
		got := MergeScionConfig(template, inline)
		if got.Model != "claude-opus-4-6" {
			t.Errorf("expected Model='claude-opus-4-6', got %q", got.Model)
		}
		if !api.IntPtrEqual(got.MaxTurns, api.IntPtr(100)) {
			t.Errorf("expected MaxTurns=100 (from template), got %s", api.FormatCountLimit(got.MaxTurns))
		}
		if got.HarnessConfig != "claude-default" {
			t.Errorf("expected HarnessConfig='claude-default' (from template), got %q", got.HarnessConfig)
		}
		if got.Task != "Review the code" {
			t.Errorf("expected Task='Review the code', got %q", got.Task)
		}
		if got.Branch != "review-branch" {
			t.Errorf("expected Branch='review-branch', got %q", got.Branch)
		}
		if got.User != "scion" {
			t.Errorf("expected User='scion', got %q", got.User)
		}
	})
}

func boolP(b bool) *bool          { return &b }
func float64P(f float64) *float64 { return &f }

func TestMergeScionConfigTelemetry(t *testing.T) {
	t.Run("override on nil base", func(t *testing.T) {
		base := &api.ScionConfig{}
		override := &api.ScionConfig{
			Telemetry: &api.TelemetryConfig{
				Enabled: boolP(false),
				Cloud: &api.TelemetryCloudConfig{
					Endpoint: "https://otel.example.com",
				},
			},
		}
		got := MergeScionConfig(base, override)
		if got.Telemetry == nil {
			t.Fatal("expected Telemetry to be set")
		}
		if got.Telemetry.Enabled == nil || *got.Telemetry.Enabled != false {
			t.Errorf("expected Telemetry.Enabled=false, got %v", got.Telemetry.Enabled)
		}
		if got.Telemetry.Cloud == nil || got.Telemetry.Cloud.Endpoint != "https://otel.example.com" {
			t.Errorf("expected Cloud.Endpoint, got %v", got.Telemetry.Cloud)
		}
	})

	t.Run("nil override preserves base", func(t *testing.T) {
		base := &api.ScionConfig{
			Telemetry: &api.TelemetryConfig{
				Enabled: boolP(true),
				Cloud: &api.TelemetryCloudConfig{
					Endpoint: "https://base.example.com",
					Protocol: "grpc",
				},
			},
		}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if got.Telemetry == nil {
			t.Fatal("expected Telemetry to be preserved")
		}
		if got.Telemetry.Cloud == nil || got.Telemetry.Cloud.Endpoint != "https://base.example.com" {
			t.Errorf("expected base endpoint preserved")
		}
	})

	t.Run("partial override merges fields", func(t *testing.T) {
		base := &api.ScionConfig{
			Telemetry: &api.TelemetryConfig{
				Enabled: boolP(true),
				Cloud: &api.TelemetryCloudConfig{
					Endpoint: "https://base.example.com",
					Protocol: "grpc",
					TLS: &api.TelemetryTLS{
						Enabled:            boolP(true),
						InsecureSkipVerify: boolP(false),
						CAFile:             "/etc/ssl/certs/base-root.pem",
						CertFile:           "/etc/ssl/certs/base-client.pem",
						KeyFile:            "/etc/ssl/private/base-client-key.pem",
					},
					Batch: &api.TelemetryBatch{
						MaxSize: 512,
						Timeout: "5s",
					},
				},
				Hub: &api.TelemetryHubConfig{
					Enabled:        boolP(true),
					ReportInterval: "30s",
				},
				Filter: &api.TelemetryFilterConfig{
					Events: &api.TelemetryEventsConfig{
						Exclude: []string{"agent.user.prompt"},
					},
					Attributes: &api.TelemetryAttributesConfig{
						Redact: []string{"prompt"},
						Hash:   []string{"session_id"},
					},
					Sampling: &api.TelemetrySamplingConfig{
						Default: float64P(1.0),
						Rates:   map[string]float64{"agent.tool.call": 0.5},
					},
				},
				Resource: map[string]string{
					"service.name": "base-agent",
				},
			},
		}
		override := &api.ScionConfig{
			Telemetry: &api.TelemetryConfig{
				Cloud: &api.TelemetryCloudConfig{
					Endpoint: "https://override.example.com",
					TLS: &api.TelemetryTLS{
						InsecureSkipVerify: boolP(true),
						CAFile:             "/etc/ssl/certs/override-root.pem",
						CertFile:           "/etc/ssl/certs/override-client.pem",
					},
					Batch: &api.TelemetryBatch{
						MaxSize: 256,
					},
				},
				Hub: &api.TelemetryHubConfig{
					Enabled: boolP(false),
				},
				Filter: &api.TelemetryFilterConfig{
					Events: &api.TelemetryEventsConfig{
						Exclude: []string{"agent.tool.output"},
					},
					Sampling: &api.TelemetrySamplingConfig{
						Default: float64P(0.5),
						Rates:   map[string]float64{"agent.cost": 0.1},
					},
				},
				Resource: map[string]string{
					"deployment.env": "production",
				},
			},
		}

		got := MergeScionConfig(base, override)
		if got.Telemetry == nil {
			t.Fatal("expected Telemetry")
		}

		// Enabled should come from base (not overridden)
		if got.Telemetry.Enabled == nil || *got.Telemetry.Enabled != true {
			t.Errorf("expected Enabled=true from base")
		}

		// Cloud endpoint overridden
		if got.Telemetry.Cloud.Endpoint != "https://override.example.com" {
			t.Errorf("expected overridden endpoint, got %s", got.Telemetry.Cloud.Endpoint)
		}
		// Cloud protocol preserved from base
		if got.Telemetry.Cloud.Protocol != "grpc" {
			t.Errorf("expected protocol preserved, got %s", got.Telemetry.Cloud.Protocol)
		}
		// TLS enabled preserved, insecure overridden
		if got.Telemetry.Cloud.TLS.Enabled == nil || *got.Telemetry.Cloud.TLS.Enabled != true {
			t.Errorf("expected TLS.Enabled=true preserved")
		}
		if got.Telemetry.Cloud.TLS.InsecureSkipVerify == nil || *got.Telemetry.Cloud.TLS.InsecureSkipVerify != true {
			t.Errorf("expected InsecureSkipVerify=true overridden")
		}
		if got.Telemetry.Cloud.TLS.CAFile != "/etc/ssl/certs/override-root.pem" {
			t.Errorf("expected CAFile override preserved, got %q", got.Telemetry.Cloud.TLS.CAFile)
		}
		if got.Telemetry.Cloud.TLS.CertFile != "/etc/ssl/certs/override-client.pem" {
			t.Errorf("expected CertFile override, got %q", got.Telemetry.Cloud.TLS.CertFile)
		}
		// cert_file and key_file merge as a pair: the override sets only
		// the certificate, so the base key is not carried over.
		if got.Telemetry.Cloud.TLS.KeyFile != "" {
			t.Errorf("expected KeyFile not mixed in from base, got %q", got.Telemetry.Cloud.TLS.KeyFile)
		}
		// Batch max_size overridden, timeout preserved
		if got.Telemetry.Cloud.Batch.MaxSize != 256 {
			t.Errorf("expected Batch.MaxSize=256, got %d", got.Telemetry.Cloud.Batch.MaxSize)
		}
		if got.Telemetry.Cloud.Batch.Timeout != "5s" {
			t.Errorf("expected Batch.Timeout='5s' preserved, got %s", got.Telemetry.Cloud.Batch.Timeout)
		}

		// Hub enabled overridden, report_interval preserved
		if got.Telemetry.Hub.Enabled == nil || *got.Telemetry.Hub.Enabled != false {
			t.Errorf("expected Hub.Enabled=false overridden")
		}
		if got.Telemetry.Hub.ReportInterval != "30s" {
			t.Errorf("expected Hub.ReportInterval='30s' preserved")
		}

		// Filter events overridden (last write wins for arrays)
		if len(got.Telemetry.Filter.Events.Exclude) != 1 || got.Telemetry.Filter.Events.Exclude[0] != "agent.tool.output" {
			t.Errorf("expected events.exclude overridden to [agent.tool.output], got %v", got.Telemetry.Filter.Events.Exclude)
		}
		// Filter attributes preserved (not overridden)
		if len(got.Telemetry.Filter.Attributes.Redact) != 1 || got.Telemetry.Filter.Attributes.Redact[0] != "prompt" {
			t.Errorf("expected attributes.redact preserved")
		}
		// Sampling default overridden
		if got.Telemetry.Filter.Sampling.Default == nil || *got.Telemetry.Filter.Sampling.Default != 0.5 {
			t.Errorf("expected sampling.default=0.5")
		}
		// Sampling rates merged (both keys present)
		if got.Telemetry.Filter.Sampling.Rates["agent.tool.call"] != 0.5 {
			t.Errorf("expected agent.tool.call rate preserved")
		}
		if got.Telemetry.Filter.Sampling.Rates["agent.cost"] != 0.1 {
			t.Errorf("expected agent.cost rate added")
		}

		// Resource merged
		if got.Telemetry.Resource["service.name"] != "base-agent" {
			t.Errorf("expected service.name preserved")
		}
		if got.Telemetry.Resource["deployment.env"] != "production" {
			t.Errorf("expected deployment.env added")
		}
	})
}

func TestLoadConfigYAMLKeyNormalization(t *testing.T) {
	t.Run("harness-config hyphen maps to harness_config", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-yaml-normalize-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		configContent := `harness-config: claude-web
`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.yaml"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		cfg, err := tpl.LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig failed: %v", err)
		}

		if cfg.HarnessConfig != "claude-web" {
			t.Errorf("expected HarnessConfig='claude-web', got %q", cfg.HarnessConfig)
		}
	})

	t.Run("default-harness-config hyphen maps to default_harness_config", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-yaml-normalize-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		configContent := `default-harness-config: gemini-experimental
`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.yaml"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		cfg, err := tpl.LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig failed: %v", err)
		}

		if cfg.DefaultHarnessConfig != "gemini-experimental" {
			t.Errorf("expected DefaultHarnessConfig='gemini-experimental', got %q", cfg.DefaultHarnessConfig)
		}
	})

	t.Run("underscore keys still work", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-yaml-normalize-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		configContent := `harness_config: claude-web
default_harness_config: gemini
command_args:
  - "--verbose"
`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.yaml"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		cfg, err := tpl.LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig failed: %v", err)
		}

		if cfg.HarnessConfig != "claude-web" {
			t.Errorf("expected HarnessConfig='claude-web', got %q", cfg.HarnessConfig)
		}
		if cfg.DefaultHarnessConfig != "gemini" {
			t.Errorf("expected DefaultHarnessConfig='gemini', got %q", cfg.DefaultHarnessConfig)
		}
		if len(cfg.CommandArgs) != 1 || cfg.CommandArgs[0] != "--verbose" {
			t.Errorf("expected CommandArgs=['--verbose'], got %v", cfg.CommandArgs)
		}
	})

	t.Run("env map keys are not normalized", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-yaml-normalize-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		configContent := `env:
  MY-CUSTOM-VAR: hello
  NORMAL_VAR: world
`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.yaml"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		cfg, err := tpl.LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig failed: %v", err)
		}

		// Top-level key "env" has no hyphens, so it stays as-is.
		// The nested map keys should NOT be normalized since normalizeYAMLMappingKeys
		// only processes the top level.
		if cfg.Env == nil {
			t.Fatal("expected Env to be non-nil")
		}
		if _, ok := cfg.Env["NORMAL_VAR"]; !ok {
			t.Error("expected NORMAL_VAR in env")
		}
	})

	t.Run("full template with mixed hyphen keys", func(t *testing.T) {
		tmpDir, err := os.MkdirTemp("", "scion-test-yaml-normalize-*")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		configContent := `harness-config: claude-web
image: us-central1-docker.pkg.dev/my-project/repo/image:latest
services:
  - name: chromium
    command:
      - "chromium"
      - "--headless"
`
		if err := os.WriteFile(filepath.Join(tmpDir, "scion-agent.yaml"), []byte(configContent), 0644); err != nil {
			t.Fatal(err)
		}

		tpl := &Template{Path: tmpDir}
		cfg, err := tpl.LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig failed: %v", err)
		}

		if cfg.HarnessConfig != "claude-web" {
			t.Errorf("expected HarnessConfig='claude-web', got %q", cfg.HarnessConfig)
		}
		// Image value should NOT be modified (hyphens in values are fine)
		if cfg.Image != "us-central1-docker.pkg.dev/my-project/repo/image:latest" {
			t.Errorf("expected Image value preserved with hyphens, got %q", cfg.Image)
		}
		if len(cfg.Services) != 1 || cfg.Services[0].Name != "chromium" {
			t.Errorf("expected 1 service named 'chromium', got %v", cfg.Services)
		}
	})
}

func TestNormalizeYAMLMappingKeys(t *testing.T) {
	t.Run("normalizes hyphens to underscores in mapping keys", func(t *testing.T) {
		input := `harness-config: claude-web
default-harness-config: gemini
command-args:
  - "--verbose"
`
		var cfg api.ScionConfig
		if err := unmarshalYAMLNormalized([]byte(input), &cfg); err != nil {
			t.Fatalf("unmarshalYAMLNormalized failed: %v", err)
		}

		if cfg.HarnessConfig != "claude-web" {
			t.Errorf("expected HarnessConfig='claude-web', got %q", cfg.HarnessConfig)
		}
		if cfg.DefaultHarnessConfig != "gemini" {
			t.Errorf("expected DefaultHarnessConfig='gemini', got %q", cfg.DefaultHarnessConfig)
		}
		if len(cfg.CommandArgs) != 1 || cfg.CommandArgs[0] != "--verbose" {
			t.Errorf("expected CommandArgs=['--verbose'], got %v", cfg.CommandArgs)
		}
	})

	t.Run("does not modify values", func(t *testing.T) {
		input := `image: my-registry/my-image:latest
model: gemini-pro
`
		var cfg api.ScionConfig
		if err := unmarshalYAMLNormalized([]byte(input), &cfg); err != nil {
			t.Fatalf("unmarshalYAMLNormalized failed: %v", err)
		}

		if cfg.Image != "my-registry/my-image:latest" {
			t.Errorf("expected Image value preserved, got %q", cfg.Image)
		}
		if cfg.Model != "gemini-pro" {
			t.Errorf("expected Model value preserved, got %q", cfg.Model)
		}
	})
}

func TestValidateAgentConfig_Telemetry(t *testing.T) {
	data := []byte(`
schema_version: "1"
telemetry:
  enabled: false
  cloud:
    endpoint: "https://agent-otel.example.com"
  filter:
    events:
      exclude:
        - "agent.user.prompt"
`)
	errors, err := ValidateAgentConfig(data, "1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(errors) > 0 {
		t.Errorf("expected no validation errors, got: %v", errors)
	}
}

func TestFriendlyTemplateName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"empty", "", ""},
		{"simple name", "claude", "claude"},
		{"simple name with dash", "my-template", "my-template"},
		{"absolute path", "/home/user/.scion/templates/cache/abc123", "abc123"},
		{"cache path", "/tmp/.scion_cache/templates/my-template", "my-template"},
		{"http URI", "https://example.com/my-template.tar.gz", "my-template"},
		{"github URI", "https://github.com/user/repo/tree/main/templates/claude", "claude"},
		{"rclone path", ":gcs:bucket/path/to/template", "template"},
		{"content-hash cache dir", "/var/scion/template-cache/sha256:" + strings.Repeat("0f", 32), ""},
		{"bare content hash", "sha256:" + strings.Repeat("0f", 32), ""},
		{"short sha256-prefixed name kept", "/t/sha256:abc", "sha256:abc"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := FriendlyTemplateName(tt.input)
			if result != tt.expected {
				t.Errorf("FriendlyTemplateName(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// templateHashPattern is the test-only reference regex matching a content hash
// in any ASCII letter case, with or without the "sha256:" prefix.
var templateHashPattern = regexp.MustCompile(`^(?:[sS][hH][aA]256:)?[0-9a-fA-F]{64}$`)

func TestIsTemplateHashName(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "simple name", in: "claude"},
		{name: "hyphenated name", in: "my-template"},
		{name: "bare digest", in: digest, want: true},
		{name: "uppercase digest", in: strings.ToUpper(digest), want: true},
		{name: "prefixed digest", in: "sha256:" + digest, want: true},
		{name: "case-insensitive ASCII prefix", in: "SHA256:" + digest, want: true},
		{name: "mixed-case ASCII prefix", in: "sHa256:" + digest, want: true},
		{name: "non-sha256 7-byte ASCII prefix", in: "sha512:" + digest},
		{name: "wrong separator in 7-byte ASCII prefix", in: "sha256-" + digest},
		{name: "Unicode long s is not an ASCII prefix", in: "ſha256:" + digest},
		{name: "prefixed invalid digest character", in: "sha256:" + strings.Repeat("a", 63) + "g"},
		{name: "uppercase prefixed invalid digest character", in: "SHA256:" + strings.Repeat("a", 63) + "g"},
		{name: "invalid digest character", in: strings.Repeat("a", 63) + "g"},
		{name: "hex boundary before 0", in: strings.Repeat("a", 63) + "/"},
		{name: "hex boundary after 9", in: strings.Repeat("a", 63) + ":"},
		{name: "hex boundary before A", in: strings.Repeat("a", 63) + "@"},
		{name: "hex boundary after F", in: strings.Repeat("a", 63) + "G"},
		{name: "hex boundary before a", in: strings.Repeat("a", 63) + "`"},
		{name: "hex boundary after f", in: strings.Repeat("a", 63) + "g"},
		{name: "wrong length", in: digest[:63]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isTemplateHashName(tt.in)
			if got != tt.want {
				t.Fatalf("isTemplateHashName(%q) = %v, want %v", tt.in, got, tt.want)
			}
			if wantRegex := templateHashPattern.MatchString(tt.in); got != wantRegex {
				t.Fatalf("isTemplateHashName(%q) = %v, regex says %v", tt.in, got, wantRegex)
			}
		})
	}
}

func FuzzIsTemplateHashName(f *testing.F) {
	digest := strings.Repeat("0f", 32)
	for _, seed := range []string{
		"",
		"claude",
		digest,
		"sha256:" + digest,
		"SHA256:" + strings.ToUpper(digest),
		"ſha256:" + digest,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got, want := isTemplateHashName(s), templateHashPattern.MatchString(s); got != want {
			t.Fatalf("isTemplateHashName(%q) = %v, regex says %v", s, got, want)
		}
	})
}

func BenchmarkIsTemplateHashName(b *testing.B) {
	digest := strings.Repeat("0f", 32)
	inputs := []struct {
		name  string
		value string
	}{
		{name: "simple-name", value: "my-template"},
		{name: "bare-hash", value: digest},
		{name: "prefixed", value: "sha256:" + digest},
		{name: "uppercase-prefixed", value: "SHA256:" + digest},
	}
	methods := []struct {
		name  string
		check func(string) bool
	}{
		{name: "optimized", check: isTemplateHashName},
		{name: "previous", check: func(s string) bool {
			return transfer.IsContentHash(s) || templateHashPattern.MatchString(s)
		}},
	}
	for _, input := range inputs {
		b.Run(input.name, func(b *testing.B) {
			for _, method := range methods {
				b.Run(method.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						_ = method.check(input.value)
					}
				})
			}
		})
	}
}

func TestResolveModelAlias(t *testing.T) {
	aliases := map[string]string{
		"small":       "haiku",
		"medium":      "sonnet",
		"large":       "opus",
		"extra-large": "opus-xl",
	}

	tests := []struct {
		name     string
		model    string
		aliases  map[string]string
		expected string
	}{
		{"alias resolves to concrete name", "large", aliases, "opus"},
		{"small alias", "small", aliases, "haiku"},
		{"medium alias", "medium", aliases, "sonnet"},
		{"extra-large alias resolves", "extra-large", aliases, "opus-xl"},
		{"xl shorthand resolves via normalization", "xl", aliases, "opus-xl"},
		{"uppercase XL resolves case-insensitively", "XL", aliases, "opus-xl"},
		{"uppercase LARGE resolves case-insensitively", "LARGE", aliases, "opus"},
		{"mixed-case Medium resolves case-insensitively", "Medium", aliases, "sonnet"},
		{"single-letter S resolves", "S", aliases, "haiku"},
		{"single-letter M resolves", "M", aliases, "sonnet"},
		{"single-letter L resolves", "L", aliases, "opus"},
		{"concrete model passes through", "gemini-pro", aliases, "gemini-pro"},
		{"mixed-case concrete model preserves case", "Gemini 4 Argon (Medium)", aliases, "Gemini 4 Argon (Medium)"},
		{"uppercase concrete model preserves case", "OpenAI/GPT-4o", aliases, "OpenAI/GPT-4o"},
		{"empty model passes through", "", aliases, ""},
		{"nil aliases passes through", "large", nil, "large"},
		{"unmapped alias passes through", "large", map[string]string{"small": "haiku"}, "large"},
		{"unmapped shorthand alias normalizes", "XL", map[string]string{"small": "haiku"}, "extra-large"},
		{"concrete model name with alias-like substring", "small-model", aliases, "small-model"},
		{"mixed-case concrete model with alias-like substring preserves case", "Small-Model-V2", aliases, "Small-Model-V2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveModelAlias(tt.model, tt.aliases)
			if got != tt.expected {
				t.Errorf("ResolveModelAlias(%q, ...) = %q, want %q", tt.model, got, tt.expected)
			}
		})
	}
}

func TestResolveModelAliasWithLevel(t *testing.T) {
	aliases := map[string]string{
		"small":       "gemini-helium",
		"medium":      "gemini-helium",
		"large":       "gemini-4-neon",
		"extra-large": "gemini-4-neon",
	}
	levels := map[string]int{
		"small":       25,
		"medium":      50,
		"large":       50,
		"extra-large": 75,
	}
	intPtr := func(v int) *int { return &v }

	tests := []struct {
		name      string
		model     string
		aliases   map[string]string
		levels    map[string]int
		wantModel string
		wantLevel *int
	}{
		{"alias with level", "extra-large", aliases, levels, "gemini-4-neon", intPtr(75)},
		{"shorthand xl resolves both", "xl", aliases, levels, "gemini-4-neon", intPtr(75)},
		{"uppercase S resolves both", "S", aliases, levels, "gemini-helium", intPtr(25)},
		{"alias without level entry", "large", aliases, map[string]int{"extra-large": 75}, "gemini-4-neon", nil},
		{"alias with nil levels", "large", aliases, nil, "gemini-4-neon", nil},
		{"concrete model ignores levels", "gemini-4-neon", aliases, levels, "gemini-4-neon", nil},
		{"empty model returns empty and nil", "", aliases, levels, "", nil},
		{"nil aliases with level still returns level", "xl", nil, levels, "xl", intPtr(75)},
		{"unmapped alias with level passes through normalized", "xl", map[string]string{"small": "s"}, levels, "extra-large", intPtr(75)},
		{"zero thinking level is preserved", "small", aliases, map[string]int{"small": 0}, "gemini-helium", intPtr(0)},
		{"nil maps", "large", nil, nil, "large", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveModelAliasWithLevel(tt.model, tt.aliases, tt.levels)
			if got.Model != tt.wantModel {
				t.Errorf("Model = %q, want %q", got.Model, tt.wantModel)
			}
			if tt.wantLevel == nil {
				if got.ThinkingLevel != nil {
					t.Errorf("ThinkingLevel = %d, want nil", *got.ThinkingLevel)
				}
			} else if got.ThinkingLevel == nil || *got.ThinkingLevel != *tt.wantLevel {
				t.Errorf("ThinkingLevel = %v, want %d", got.ThinkingLevel, *tt.wantLevel)
			}
		})
	}
}

func TestValidateModelAliasThinkingLevels(t *testing.T) {
	aliases := map[string]string{
		"small":       "m-s",
		"medium":      "m-m",
		"large":       "m-l",
		"extra-large": "m-xl",
	}

	t.Run("valid all aliases", func(t *testing.T) {
		warns, err := ValidateModelAliasThinkingLevels(map[string]int{"small": 0, "medium": 50, "extra-large": 100}, aliases)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(warns) != 0 {
			t.Errorf("expected no warnings, got %v", warns)
		}
	})

	t.Run("empty or nil is valid", func(t *testing.T) {
		warns, err := ValidateModelAliasThinkingLevels(nil, aliases)
		if err != nil || len(warns) != 0 {
			t.Fatalf("got warns=%v err=%v, want nil", warns, err)
		}
	})

	t.Run("unknown alias key rejected", func(t *testing.T) {
		_, err := ValidateModelAliasThinkingLevels(map[string]int{"xxl": 80}, aliases)
		if err == nil {
			t.Fatal("expected error for unknown alias key")
		}
	})

	t.Run("shorthand alias key rejected", func(t *testing.T) {
		_, err := ValidateModelAliasThinkingLevels(map[string]int{"xl": 75}, aliases)
		if err == nil {
			t.Fatal("expected error for non-canonical shorthand key")
		}
	})

	t.Run("negative level rejected", func(t *testing.T) {
		_, err := ValidateModelAliasThinkingLevels(map[string]int{"small": -1}, aliases)
		if err == nil {
			t.Fatal("expected error for negative level")
		}
	})

	t.Run("level above 100 rejected", func(t *testing.T) {
		_, err := ValidateModelAliasThinkingLevels(map[string]int{"large": 101}, aliases)
		if err == nil {
			t.Fatal("expected error for level > 100")
		}
	})

	t.Run("alias absent from model_aliases allowed with warning", func(t *testing.T) {
		warns, err := ValidateModelAliasThinkingLevels(map[string]int{"extra-large": 75}, map[string]string{"small": "m-s"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(warns) != 1 {
			t.Fatalf("expected 1 warning, got %v", warns)
		}
	})
}

func TestNormalizeModelAlias(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"xl", "extra-large"},
		{"XL", "extra-large"},
		{"Xl", "extra-large"},
		{"s", "small"},
		{"S", "small"},
		{"m", "medium"},
		{"M", "medium"},
		{"l", "large"},
		{"L", "large"},
		{"small", "small"},
		{"Small", "small"},
		{"medium", "medium"},
		{"MEDIUM", "medium"},
		{"large", "large"},
		{"LARGE", "large"},
		{"extra-large", "extra-large"},
		{"Extra-Large", "extra-large"},
		{"EXTRA-LARGE", "extra-large"},
		{"claude-opus-4-8", "claude-opus-4-8"},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := NormalizeModelAlias(tt.input)
			if got != tt.expected {
				t.Errorf("NormalizeModelAlias(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestWarnDeprecatedTemplateFields(t *testing.T) {
	t.Run("nil config returns nil", func(t *testing.T) {
		warnings := WarnDeprecatedTemplateFields(nil)
		if warnings != nil {
			t.Errorf("expected nil for nil config, got %v", warnings)
		}
	})

	t.Run("no warnings for clean template", func(t *testing.T) {
		cfg := &api.ScionConfig{
			AgentInstructions:    "agents.md",
			SystemPrompt:         "system-prompt.md",
			DefaultHarnessConfig: "gemini",
		}
		warnings := WarnDeprecatedTemplateFields(cfg)
		if len(warnings) != 0 {
			t.Errorf("expected no warnings, got %v", warnings)
		}
	})

	t.Run("no warning for size alias model", func(t *testing.T) {
		cfg := &api.ScionConfig{Model: "large"}
		warnings := WarnDeprecatedTemplateFields(cfg)
		if len(warnings) != 0 {
			t.Errorf("expected no warnings for model alias 'large', got %v", warnings)
		}
	})

	t.Run("no warning for xl shorthand", func(t *testing.T) {
		cfg := &api.ScionConfig{Model: "xl"}
		warnings := WarnDeprecatedTemplateFields(cfg)
		if len(warnings) != 0 {
			t.Errorf("expected no warnings for model alias 'xl', got %v", warnings)
		}
	})

	t.Run("no warning for uppercase alias", func(t *testing.T) {
		cfg := &api.ScionConfig{Model: "LARGE"}
		warnings := WarnDeprecatedTemplateFields(cfg)
		if len(warnings) != 0 {
			t.Errorf("expected no warnings for model alias 'LARGE', got %v", warnings)
		}
	})

	t.Run("warns about image", func(t *testing.T) {
		cfg := &api.ScionConfig{Image: "custom-image:v1"}
		warnings := WarnDeprecatedTemplateFields(cfg)
		if len(warnings) != 1 {
			t.Fatalf("expected 1 warning, got %d: %v", len(warnings), warnings)
		}
		if !strings.Contains(warnings[0], "image") {
			t.Errorf("expected warning about image, got %q", warnings[0])
		}
	})

	t.Run("warns about auth_selectedType", func(t *testing.T) {
		cfg := &api.ScionConfig{AuthSelectedType: "api-key"}
		warnings := WarnDeprecatedTemplateFields(cfg)
		if len(warnings) != 1 {
			t.Fatalf("expected 1 warning, got %d: %v", len(warnings), warnings)
		}
		if !strings.Contains(warnings[0], "auth_selectedType") {
			t.Errorf("expected warning about auth_selectedType, got %q", warnings[0])
		}
	})

	t.Run("warns about concrete model name", func(t *testing.T) {
		cfg := &api.ScionConfig{Model: "gemini-pro"}
		warnings := WarnDeprecatedTemplateFields(cfg)
		if len(warnings) != 1 {
			t.Fatalf("expected 1 warning, got %d: %v", len(warnings), warnings)
		}
		if !strings.Contains(warnings[0], "concrete model name") {
			t.Errorf("expected warning about concrete model, got %q", warnings[0])
		}
	})

	t.Run("multiple deprecated fields produce multiple warnings", func(t *testing.T) {
		cfg := &api.ScionConfig{
			Image:            "custom:v1",
			Model:            "gemini-pro",
			AuthSelectedType: "api-key",
		}
		warnings := WarnDeprecatedTemplateFields(cfg)
		if len(warnings) != 3 {
			t.Errorf("expected 3 warnings, got %d: %v", len(warnings), warnings)
		}
	})
}

func TestKnownModelAliases(t *testing.T) {
	expected := []string{"auto", "small", "medium", "large", "extra-large"}
	for _, alias := range expected {
		if !KnownModelAliases[alias] {
			t.Errorf("expected %q to be a known model alias", alias)
		}
	}

	notAliases := []string{"tiny", "gemini-pro", "opus", ""}
	for _, name := range notAliases {
		if KnownModelAliases[name] {
			t.Errorf("expected %q to NOT be a known model alias", name)
		}
	}
}

func TestResolveModelAlias_Auto(t *testing.T) {
	t.Run("explicit auto mapping wins", func(t *testing.T) {
		aliases := map[string]string{"auto": "auto", "medium": "gemini-3.6-flash"}
		if got := ResolveModelAlias("auto", aliases); got != "auto" {
			t.Errorf("ResolveModelAlias(auto) = %q, want %q", got, "auto")
		}
		if got := ResolveModelAlias("AUTO", aliases); got != "auto" {
			t.Errorf("ResolveModelAlias(AUTO) = %q, want %q", got, "auto")
		}
	})

	t.Run("falls back to medium when auto is unmapped", func(t *testing.T) {
		aliases := map[string]string{"medium": "claude-sonnet-5-5"}
		if got := ResolveModelAlias("auto", aliases); got != "claude-sonnet-5-5" {
			t.Errorf("ResolveModelAlias(auto) = %q, want %q", got, "claude-sonnet-5-5")
		}
		if got := ResolveModelAlias("AUTO", aliases); got != "claude-sonnet-5-5" {
			t.Errorf("ResolveModelAlias(AUTO) = %q, want %q", got, "claude-sonnet-5-5")
		}
	})

	t.Run("passes through normalized auto when neither auto nor medium mapped", func(t *testing.T) {
		aliases := map[string]string{"small": "haiku"}
		if got := ResolveModelAlias("AUTO", aliases); got != "auto" {
			t.Errorf("ResolveModelAlias(AUTO) = %q, want %q", got, "auto")
		}
	})

	t.Run("ResolveModelAliasWithLevel inherits medium level on auto fallback only", func(t *testing.T) {
		levels := map[string]int{"medium": 50}

		// Fallback to medium inherits medium thinking level.
		fallbackAliases := map[string]string{"medium": "gemini-helium"}
		res := ResolveModelAliasWithLevel("auto", fallbackAliases, levels)
		if res.Model != "gemini-helium" || res.ThinkingLevel == nil || *res.ThinkingLevel != 50 {
			t.Errorf("fallback got %+v, want Model=gemini-helium ThinkingLevel=50", res)
		}

		// Explicit auto mapping does NOT inherit medium thinking level.
		nativeAliases := map[string]string{"auto": "auto", "medium": "gemini-3.6-flash"}
		resNative := ResolveModelAliasWithLevel("auto", nativeAliases, levels)
		if resNative.Model != "auto" || resNative.ThinkingLevel != nil {
			t.Errorf("native got %+v, want Model=auto ThinkingLevel=nil", resNative)
		}

		// Explicit auto thinking level applies when declared.
		levelsWithAuto := map[string]int{"auto": 30, "medium": 50}
		resExplicit := ResolveModelAliasWithLevel("auto", nativeAliases, levelsWithAuto)
		if resExplicit.Model != "auto" || resExplicit.ThinkingLevel == nil || *resExplicit.ThinkingLevel != 30 {
			t.Errorf("explicit auto level got %+v, want Model=auto ThinkingLevel=30", resExplicit)
		}
	})

	t.Run("ModelSizeAlias recognizes auto case-insensitively", func(t *testing.T) {
		if got := ModelSizeAlias("auto"); got != "auto" {
			t.Errorf("ModelSizeAlias(auto) = %q, want auto", got)
		}
		if got := ModelSizeAlias("AUTO"); got != "auto" {
			t.Errorf("ModelSizeAlias(AUTO) = %q, want auto", got)
		}
	})

	t.Run("ResolveModelAliasWithLevelFromTables prefers explicit auto over stale medium", func(t *testing.T) {
		stale := ModelAliasTable{
			Aliases: map[string]string{"medium": "stale-medium"},
			Levels:  map[string]int{"medium": 40},
		}
		builtinNative := ModelAliasTable{
			Aliases: map[string]string{"auto": "auto", "medium": "builtin-medium"},
		}
		res := ResolveModelAliasWithLevelFromTables("auto", stale, builtinNative)
		if res.Model != "auto" || res.ThinkingLevel != nil {
			t.Errorf("stale + builtinNative got %+v, want Model=auto ThinkingLevel=nil", res)
		}

		builtinNoAuto := ModelAliasTable{
			Aliases: map[string]string{"medium": "builtin-medium"},
			Levels:  map[string]int{"medium": 50},
		}
		resFallback := ResolveModelAliasWithLevelFromTables("auto", stale, builtinNoAuto)
		if resFallback.Model != "stale-medium" || resFallback.ThinkingLevel == nil || *resFallback.ThinkingLevel != 40 {
			t.Errorf("stale + builtinNoAuto got %+v, want Model=stale-medium ThinkingLevel=40", resFallback)
		}

		explicitOverride := ModelAliasTable{
			Aliases: map[string]string{"auto": "custom-router", "medium": "stale-medium"},
		}
		resOverride := ResolveModelAliasWithLevelFromTables("auto", explicitOverride, builtinNative)
		if resOverride.Model != "custom-router" || resOverride.ThinkingLevel != nil {
			t.Errorf("explicitOverride + builtinNative got %+v, want Model=custom-router ThinkingLevel=nil", resOverride)
		}
	})
}

func TestResolveContentInChain(t *testing.T) {
	t.Run("file in parent template is found when missing from child", func(t *testing.T) {
		parentDir := t.TempDir()
		childDir := t.TempDir()

		expectedContent := "# Base agent instructions\nBe helpful."
		_ = os.WriteFile(filepath.Join(parentDir, "agents.md"), []byte(expectedContent), 0644)

		chain := []*Template{
			{Name: "default", Path: parentDir},
			{Name: "custom", Path: childDir},
		}

		content, err := ResolveContentInChain(chain, "agents.md")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(content) != expectedContent {
			t.Errorf("expected content from parent template, got %q", string(content))
		}
	})

	t.Run("file in child template takes precedence over parent", func(t *testing.T) {
		parentDir := t.TempDir()
		childDir := t.TempDir()

		_ = os.WriteFile(filepath.Join(parentDir, "agents.md"), []byte("parent content"), 0644)
		_ = os.WriteFile(filepath.Join(childDir, "agents.md"), []byte("child content"), 0644)

		chain := []*Template{
			{Name: "default", Path: parentDir},
			{Name: "custom", Path: childDir},
		}

		content, err := ResolveContentInChain(chain, "agents.md")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(content) != "child content" {
			t.Errorf("expected child content to take precedence, got %q", string(content))
		}
	})

	t.Run("inline content returned when no template has the file", func(t *testing.T) {
		dir1 := t.TempDir()
		dir2 := t.TempDir()

		chain := []*Template{
			{Name: "default", Path: dir1},
			{Name: "custom", Path: dir2},
		}

		content, err := ResolveContentInChain(chain, "You are a helpful assistant.")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(content) != "You are a helpful assistant." {
			t.Errorf("expected inline content, got %q", string(content))
		}
	})

	t.Run("empty field returns nil", func(t *testing.T) {
		chain := []*Template{{Name: "default", Path: t.TempDir()}}
		content, err := ResolveContentInChain(chain, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if content != nil {
			t.Errorf("expected nil for empty field, got %q", string(content))
		}
	})
}

func TestMergeScionConfig_Skills(t *testing.T) {
	t.Run("base has skills, override has none", func(t *testing.T) {
		base := &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "skill://scion/global/scion@^1.0"},
			},
		}
		override := &api.ScionConfig{}
		got := MergeScionConfig(base, override)
		if len(got.Skills) != 1 {
			t.Fatalf("expected 1 skill, got %d", len(got.Skills))
		}
		if got.Skills[0].URI != "skill://scion/global/scion@^1.0" {
			t.Errorf("expected base skill preserved, got %q", got.Skills[0].URI)
		}
	})

	t.Run("both have skills - concatenated", func(t *testing.T) {
		base := &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "skill://scion/global/scion@^1.0"},
			},
		}
		override := &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "skill://scion/global/security-audit@latest", Optional: true},
			},
		}
		got := MergeScionConfig(base, override)
		if len(got.Skills) != 2 {
			t.Fatalf("expected 2 skills, got %d", len(got.Skills))
		}
		if got.Skills[0].URI != "skill://scion/global/scion@^1.0" {
			t.Errorf("first skill = %q, want base skill", got.Skills[0].URI)
		}
		if got.Skills[1].URI != "skill://scion/global/security-audit@latest" {
			t.Errorf("second skill = %q, want override skill", got.Skills[1].URI)
		}
		if !got.Skills[1].Optional {
			t.Error("expected second skill to be optional")
		}
	})

	t.Run("base nil, override has skills", func(t *testing.T) {
		override := &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "scion", As: "my-scion"},
			},
		}
		got := MergeScionConfig(nil, override)
		if len(got.Skills) != 1 {
			t.Fatalf("expected 1 skill, got %d", len(got.Skills))
		}
		if got.Skills[0].As != "my-scion" {
			t.Errorf("expected As field preserved, got %q", got.Skills[0].As)
		}
	})

	t.Run("duplicate base URI in override replaces template entry", func(t *testing.T) {
		base := &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "gh://org/repo/review@v1", Scope: "template"},
				{URI: "skill://scion/global/other@1.0", Scope: "template"},
			},
		}
		override := &api.ScionConfig{
			Skills: []api.SkillReference{
				{URI: "gh://org/repo/review@v2", Optional: true},
			},
		}
		got := MergeScionConfig(base, override)
		if len(got.Skills) != 2 {
			t.Fatalf("expected 2 skills after dedupe, got %d: %+v", len(got.Skills), got.Skills)
		}
		if got.Skills[0].URI != "skill://scion/global/other@1.0" {
			t.Errorf("first skill = %q, want other@1.0", got.Skills[0].URI)
		}
		if got.Skills[1].URI != "gh://org/repo/review@v2" || !got.Skills[1].Optional || got.Skills[1].Scope != "template" {
			t.Errorf("second skill = %+v, want review@v2 optional template-scoped", got.Skills[1])
		}
	})
}

// thinkingLevelPtr returns a pointer to i. api.ScionConfig.ThinkingLevel is a
// *int so that "unset" is distinguishable from an explicit 0.
func thinkingLevelPtr(i int) *int { return &i }

// TestMergeScionConfig_ThinkingLevel_ContributedFromOverride is the direct
// regression test for Gap 1B: before the ThinkingLevel merge case existed, a
// value in the override position was silently dropped by MergeScionConfig, so
// every override-position carrier (--config / API create, the web configure
// form, the managed runtime) lost it.
func TestMergeScionConfig_ThinkingLevel_ContributedFromOverride(t *testing.T) {
	base := &api.ScionConfig{}
	override := &api.ScionConfig{ThinkingLevel: thinkingLevelPtr(7)}

	got := MergeScionConfig(base, override)

	if got.ThinkingLevel == nil {
		t.Fatal("ThinkingLevel = nil, want 7 (override value dropped by merge)")
	}
	if *got.ThinkingLevel != 7 {
		t.Errorf("ThinkingLevel = %d, want 7", *got.ThinkingLevel)
	}
}

// TestMergeScionConfig_ThinkingLevel_NotWipedByEmptyOverride guards the
// base-inheritance half of the merge, which must not change: a nil override
// means "unset", not "clear". The three wipe sites (provision.go:787, :1115,
// run.go:310) merge an empty override over an arrived value and must not
// destroy it. Green before and after the Gap 1B change.
func TestMergeScionConfig_ThinkingLevel_NotWipedByEmptyOverride(t *testing.T) {
	base := &api.ScionConfig{ThinkingLevel: thinkingLevelPtr(7)}
	override := &api.ScionConfig{}

	got := MergeScionConfig(base, override)

	if got.ThinkingLevel == nil {
		t.Fatal("ThinkingLevel = nil, want 7 (empty override wiped the base value)")
	}
	if *got.ThinkingLevel != 7 {
		t.Errorf("ThinkingLevel = %d, want 7", *got.ThinkingLevel)
	}
}

// TestMergeScionConfig_ThinkingLevel_NoAliasing pins the deep copy in the
// ThinkingLevel merge case. A bare pointer assignment would leave the merged
// result aliasing the caller-owned override struct (at provision.go:734 the
// override is opts.InlineConfig, reachable from the broker's request struct),
// so a later mutation through either handle would be visible in the other.
// Red if the deep copy is replaced with result.ThinkingLevel = override.ThinkingLevel.
func TestMergeScionConfig_ThinkingLevel_NoAliasing(t *testing.T) {
	base := &api.ScionConfig{}
	override := &api.ScionConfig{ThinkingLevel: thinkingLevelPtr(7)}

	got := MergeScionConfig(base, override)
	if got.ThinkingLevel == nil {
		t.Fatal("ThinkingLevel = nil, want 7")
	}

	*override.ThinkingLevel = 9

	if *got.ThinkingLevel != 7 {
		t.Errorf("ThinkingLevel = %d after mutating the override, want 7: "+
			"the merged result aliases the caller-owned override pointer", *got.ThinkingLevel)
	}
}

// TestFindTemplateContentHashDirHasNoName checks that a template found at a
// content-hash cache directory is not named after the hash, while an
// ordinary absolute template directory keeps its base name.
func TestFindTemplateContentHashDirHasNoName(t *testing.T) {
	root := t.TempDir()
	hashDir := filepath.Join(root, "sha256:"+strings.Repeat("ab", 32))
	plainDir := filepath.Join(root, "web-dev")
	for _, d := range []string{hashDir, plainDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	projectPath := filepath.Join(root, "project", ".scion")

	finders := map[string]func(string) (*Template, error){
		"FindTemplate": FindTemplate,
		"FindTemplateInProjectPath": func(name string) (*Template, error) {
			// root is a registered hydration root, as the broker's cache.
			withHydrationRoots(t, root)
			return FindTemplateInProjectPath(context.Background(), name, projectPath)
		},
	}
	for fname, find := range finders {
		t.Run(fname, func(t *testing.T) {
			tpl, err := find(hashDir)
			if err != nil {
				t.Fatalf("hash dir: %v", err)
			}
			if tpl.Name != "" || tpl.Path != hashDir {
				t.Errorf("hash dir: got Name=%q Path=%q, want empty name and Path=%q", tpl.Name, tpl.Path, hashDir)
			}
			tpl, err = find(plainDir)
			if err != nil {
				t.Fatalf("plain dir: %v", err)
			}
			if tpl.Name != "web-dev" {
				t.Errorf("plain dir: Name = %q, want %q", tpl.Name, "web-dev")
			}
		})
	}
}

func TestModelSizeAlias(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"small", "small"},
		{"medium", "medium"},
		{"large", "large"},
		{"extra-large", "extra-large"},
		{"s", "small"},
		{"m", "medium"},
		{"l", "large"},
		{"xl", "extra-large"},
		{"XL", "extra-large"},
		{"Large", "large"},
		{"claude-opus-4-8", ""},
		{"gpt-6.1-sol", ""},
		{"x-large", ""},
		{" large", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			if got := ModelSizeAlias(tt.input); got != tt.want {
				t.Errorf("ModelSizeAlias(%q) = %q, want %q", tt.input, got, tt.want)
			}
			// A size is recorded exactly when ResolveModelAlias treats the
			// value as an alias.
			resolved := ResolveModelAlias(tt.input, map[string]string{
				"small": "concrete-s", "medium": "concrete-m", "large": "concrete-l", "extra-large": "concrete-xl",
			})
			isAlias := resolved != tt.input && resolved != NormalizeModelAlias(tt.input)
			if isAlias != (ModelSizeAlias(tt.input) != "") {
				t.Errorf("ModelSizeAlias(%q) = %q disagrees with ResolveModelAlias -> %q", tt.input, ModelSizeAlias(tt.input), resolved)
			}
		})
	}
}

// TestTemplateFromDir: an existing directory yields a template named after
// its base name (empty for a content-hash directory); a missing path or a
// file is refused. FindTemplateWithContext resolves absolute paths with it.
func TestTemplateFromDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "planner")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	hashDir := filepath.Join(root, strings.Repeat("ab", 32))
	if err := os.MkdirAll(hashDir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	tpl, err := TemplateFromDir(dir)
	if err != nil {
		t.Fatalf("TemplateFromDir(%s): %v", dir, err)
	}
	if tpl.Name != "planner" || tpl.Path != dir {
		t.Errorf("TemplateFromDir(%s) = {%q, %q}, want {planner, %s}", dir, tpl.Name, tpl.Path, dir)
	}

	tpl, err = TemplateFromDir(hashDir)
	if err != nil {
		t.Fatalf("TemplateFromDir(hash dir): %v", err)
	}
	if tpl.Name != "" {
		t.Errorf("hash dir name = %q, want empty", tpl.Name)
	}

	for _, bad := range []string{filepath.Join(root, "missing"), file} {
		if _, err := TemplateFromDir(bad); err == nil || !strings.Contains(err.Error(), "not found or not a directory") {
			t.Errorf("TemplateFromDir(%s) err = %v, want not found or not a directory", bad, err)
		}
	}

	viaFind, err := FindTemplate(dir)
	if err != nil {
		t.Fatalf("FindTemplate(%s): %v", dir, err)
	}
	if viaFind.Name != "planner" || viaFind.Path != dir {
		t.Errorf("FindTemplate(%s) = {%q, %q}, want {planner, %s}", dir, viaFind.Name, viaFind.Path, dir)
	}
}

func TestListTemplatesGroupedForProject(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	// Create global template
	globalTplDir := filepath.Join(homeDir, GlobalDir, "templates", "global-base")
	if err := os.MkdirAll(globalTplDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create CWD project with its own template
	cwdProj := t.TempDir()
	cwdScionDir := filepath.Join(cwdProj, DotScion)
	if err := os.MkdirAll(filepath.Join(cwdScionDir, "templates", "cwd-only"), 0755); err != nil {
		t.Fatal(err)
	}

	// Create another project with its own templates
	otherProj := t.TempDir()
	otherScionDir := filepath.Join(otherProj, DotScion)
	for _, name := range []string{"zeta", "alpha"} {
		if err := os.MkdirAll(filepath.Join(otherScionDir, "templates", name), 0755); err != nil {
			t.Fatal(err)
		}
	}

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(cwdProj); err != nil {
		t.Fatal(err)
	}

	t.Run("explicit project dir reads that project instead of CWD", func(t *testing.T) {
		global, project, err := ListTemplatesGroupedForProject(otherScionDir)
		if err != nil {
			t.Fatalf("ListTemplatesGroupedForProject: %v", err)
		}
		if len(global) != 1 || global[0].Name != "global-base" {
			t.Errorf("global = %+v, want [global-base]", global)
		}
		if len(project) != 2 || project[0].Name != "alpha" || project[1].Name != "zeta" {
			t.Errorf("project = %+v, want sorted [alpha, zeta]", project)
		}
	})

	t.Run("empty project dir skips CWD project templates", func(t *testing.T) {
		global, project, err := ListTemplatesGroupedForProject("")
		if err != nil {
			t.Fatalf("ListTemplatesGroupedForProject(\"\"): %v", err)
		}
		if len(global) != 1 || global[0].Name != "global-base" {
			t.Errorf("global = %+v, want [global-base]", global)
		}
		if len(project) != 0 {
			t.Errorf("project = %+v, want empty when projectDir is empty", project)
		}
	})
}
