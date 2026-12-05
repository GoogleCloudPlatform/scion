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
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/internal/testutil/wintest"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestTemplatesScionFS_SymlinkedTemplatesDirRefused(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))

	outsideTemplates := filepath.Join(base, "outside-templates")
	if err := os.MkdirAll(filepath.Join(outsideTemplates, "evil"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideTemplates, "evil", "scion-agent.yaml"), []byte("model: large\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	projectDir := filepath.Join(base, "project", DotScion)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wintest.MustSymlink(t, outsideTemplates, filepath.Join(projectDir, "templates"))

	if _, err := FindTemplateInProjectPath(context.Background(), "evil", projectDir); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("FindTemplateInProjectPath through symlinked templates dir = %v, want scionfs.ErrSymlink", err)
	}
	_, projectTpls, err := ListTemplatesGroupedForProject(projectDir)
	if err != nil {
		t.Fatalf("ListTemplatesGroupedForProject: %v", err)
	}
	if len(projectTpls) != 0 {
		t.Fatalf("ListTemplatesGroupedForProject returned %d templates from symlinked templates dir, want 0", len(projectTpls))
	}
}

func TestTemplatesScionFS_SymlinkedTemplateDirRefused(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	t.Setenv("HOME", home)

	outside := filepath.Join(base, "outside-tpl")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "scion-agent.yaml"), []byte("model: large\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	projectDir := filepath.Join(base, "project", DotScion)
	templatesDir := filepath.Join(projectDir, "templates")
	if err := os.MkdirAll(templatesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkedTpl := filepath.Join(templatesDir, "linked")
	wintest.MustSymlink(t, outside, linkedTpl)

	if _, err := FindTemplateInProjectPath(context.Background(), "linked", projectDir); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("FindTemplateInProjectPath(symlinked template) = %v, want scionfs.ErrSymlink", err)
	}
	if _, err := TemplateFromDir(linkedTpl); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("TemplateFromDir(symlinked template) = %v, want ErrSymlink", err)
	}
	_, projectTpls, err := ListTemplatesGroupedForProject(projectDir)
	if err != nil {
		t.Fatalf("ListTemplatesGroupedForProject: %v", err)
	}
	if len(projectTpls) != 0 {
		t.Fatalf("ListTemplatesGroupedForProject listed symlinked template: %+v", projectTpls)
	}

	// Global DeleteTemplate refuses symlinked template dir without touching outside.
	globalTemplatesDir := filepath.Join(home, DotScion, "templates")
	if err := os.MkdirAll(globalTemplatesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wintest.MustSymlink(t, outside, filepath.Join(globalTemplatesDir, "linked-global"))
	if err := DeleteTemplate("linked-global", true); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("DeleteTemplate(symlinked) = %v, want ErrSymlink", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "scion-agent.yaml")); err != nil {
		t.Fatalf("outside template dir was touched by DeleteTemplate: %v", err)
	}
}

func TestTemplatesScionFS_SymlinkedConfigAndHardLinkedPromptRefused(t *testing.T) {
	base := t.TempDir()
	outsideFile := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	tplDir := filepath.Join(base, "templates", "my-tpl")
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wintest.MustSymlink(t, outsideFile, filepath.Join(tplDir, "scion-agent.yaml"))
	if err := os.Link(outsideFile, filepath.Join(tplDir, "agents.md")); err != nil {
		t.Fatalf("os.Link: %v", err)
	}

	tpl := templateBelow("my-tpl", filepath.Join(base, "templates"), "my-tpl", "project")
	if _, err := tpl.LoadConfig(); !errors.Is(err, ErrAgentConfigRefused) {
		t.Fatalf("LoadConfig(symlinked scion-agent.yaml) = %v, want ErrAgentConfigRefused", err)
	}
	if _, err := tpl.ResolveContent("agents.md"); !errors.Is(err, ErrTemplateContentRefused) {
		t.Fatalf("ResolveContent(hard-linked agents.md) = %v, want ErrTemplateContentRefused", err)
	}

	// Symlinked agents.md also refused.
	if err := os.Remove(filepath.Join(tplDir, "agents.md")); err != nil {
		t.Fatal(err)
	}
	wintest.MustSymlink(t, outsideFile, filepath.Join(tplDir, "agents.md"))
	if _, err := tpl.ResolveContent("agents.md"); !errors.Is(err, ErrTemplateContentRefused) {
		t.Fatalf("ResolveContent(symlinked agents.md) = %v, want ErrTemplateContentRefused", err)
	}
}

func TestTemplatesScionFS_DeleteTemplateContainingSymlinkPreservesExternalDir(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	t.Setenv("HOME", home)

	outsideDir := filepath.Join(base, "external-keep")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(outsideDir, "canary.txt")
	if err := os.WriteFile(canary, []byte("must-survive"), 0o644); err != nil {
		t.Fatal(err)
	}

	globalTemplatesDir := filepath.Join(home, DotScion, "templates")
	tplDir := filepath.Join(globalTemplatesDir, "disposable")
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte("model: small\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wintest.MustSymlink(t, outsideDir, filepath.Join(tplDir, "escape-link"))

	if err := DeleteTemplate("disposable", true); err != nil {
		t.Fatalf("DeleteTemplate: %v", err)
	}
	if _, err := os.Lstat(tplDir); !os.IsNotExist(err) {
		t.Fatalf("template dir still exists after DeleteTemplate: %v", err)
	}
	got, err := os.ReadFile(canary)
	if err != nil || string(got) != "must-survive" {
		t.Fatalf("external canary was affected by DeleteTemplate: (%q, %v)", got, err)
	}
}

func TestTemplatesScionFS_CopyTemplateDirRefusesSymlinkAndCleansUp(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(base, "src-tpl")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "scion-agent.yaml"), []byte("model: small\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wintest.MustSymlink(t, outside, filepath.Join(src, "evil.md"))

	destTemplates := filepath.Join(base, "dest-templates")
	err := CopyTemplateDir(src, destTemplates, "cloned")
	if !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("CopyTemplateDir(with symlink) = %v, want ErrSymlink", err)
	}
	if _, statErr := os.Lstat(filepath.Join(destTemplates, "cloned")); !os.IsNotExist(statErr) {
		t.Fatalf("partial destination was not cleaned up: %v", statErr)
	}
}
