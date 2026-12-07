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

//go:build unix

package templateimport

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestCopyScionTemplate_RefusesSymlinkInSource(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "secret.txt")
	if err := os.WriteFile(outside, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(base, "src-tpl")
	if err := os.MkdirAll(filepath.Join(srcDir, "home"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "scion-agent.yaml"), []byte("schema_version: \"1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(srcDir, "home", "leak.txt")); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(base, "templates", "dst-tpl")
	_, err := CopyScionTemplate(srcDir, destDir, false)
	if !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("CopyScionTemplate(symlink in src) err = %v, want scionfs.ErrSymlink", err)
	}
	if _, statErr := os.Lstat(destDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("partial destination should be cleaned up, Lstat err = %v", statErr)
	}
}

func TestCopyScionTemplate_RefusesHardlinkInSource(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("outside-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(base, "src-tpl")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "scion-agent.yaml"), []byte("schema_version: \"1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(srcDir, "linked.txt")); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(base, "templates", "dst-tpl")
	_, err := CopyScionTemplate(srcDir, destDir, false)
	if !errors.Is(err, scionfs.ErrHardLinked) {
		t.Fatalf("CopyScionTemplate(hardlink in src) err = %v, want scionfs.ErrHardLinked", err)
	}
	if _, statErr := os.Lstat(destDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("partial destination should be cleaned up, Lstat err = %v", statErr)
	}
}

func TestCopyScionTemplate_ForceOverwritePreservesExternalCanary(t *testing.T) {
	base := t.TempDir()
	canaryDir := filepath.Join(base, "canary-dir")
	if err := os.MkdirAll(canaryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canaryFile := filepath.Join(canaryDir, "keep.txt")
	if err := os.WriteFile(canaryFile, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(base, "src-tpl")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "scion-agent.yaml"), []byte("schema_version: \"1\"\nmodel: new\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	templatesDir := filepath.Join(base, "templates")
	if err := os.MkdirAll(templatesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(templatesDir, "victim")
	if err := os.Symlink(canaryDir, destDir); err != nil {
		t.Fatal(err)
	}

	got, err := CopyScionTemplate(srcDir, destDir, true)
	if err != nil {
		t.Fatalf("CopyScionTemplate(force over symlink) err = %v, want nil", err)
	}
	if got != destDir {
		t.Fatalf("CopyScionTemplate returned %q, want %q", got, destDir)
	}

	// The external canary directory and its file must remain completely untouched.
	canaryData, err := os.ReadFile(canaryFile)
	if err != nil {
		t.Fatalf("external canary was deleted or damaged: %v", err)
	}
	if string(canaryData) != "precious" {
		t.Fatalf("external canary content = %q, want %q", canaryData, "precious")
	}

	// Destination is now a real directory containing the copied template.
	info, err := os.Lstat(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		t.Fatalf("destDir should be a real directory, mode = %v", info.Mode())
	}
	copied, err := os.ReadFile(filepath.Join(destDir, "scion-agent.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(copied) != "schema_version: \"1\"\nmodel: new\n" {
		t.Fatalf("copied scion-agent.yaml = %q", copied)
	}
}
