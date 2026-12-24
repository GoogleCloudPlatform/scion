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

package transfer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNewManifestBuilder(t *testing.T) {
	builder := NewManifestBuilder("/tmp/test")

	if builder.BasePath != "/tmp/test" {
		t.Errorf("unexpected BasePath: %s", builder.BasePath)
	}

	// Check default exclude patterns
	if len(builder.ExcludePatterns) != len(DefaultExcludePatterns) {
		t.Errorf("expected %d default exclude patterns, got %d",
			len(DefaultExcludePatterns), len(builder.ExcludePatterns))
	}
}

func TestManifestBuilder_WithExcludePatterns(t *testing.T) {
	builder := NewManifestBuilder("/tmp/test").
		WithExcludePatterns([]string{"*.log", "node_modules/**"})

	expectedCount := len(DefaultExcludePatterns) + 2
	if len(builder.ExcludePatterns) != expectedCount {
		t.Errorf("expected %d patterns, got %d", expectedCount, len(builder.ExcludePatterns))
	}
}

func TestManifestBuilder_Build(t *testing.T) {
	// Create a temporary directory structure
	dir := t.TempDir()

	// Create test files
	files := map[string]string{
		"file1.txt":     "content1",
		"dir/file2.txt": "content2",
		"dir/file3.txt": "content3",
	}

	for path, content := range files {
		fullPath := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			t.Fatalf("failed to create directory: %v", err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			t.Fatalf("failed to create file: %v", err)
		}
	}

	builder := NewManifestBuilder(dir)
	manifest, err := builder.Build()
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	if manifest.Version != "1.0" {
		t.Errorf("unexpected version: %s", manifest.Version)
	}

	if len(manifest.Files) != len(files) {
		t.Errorf("expected %d files, got %d", len(files), len(manifest.Files))
	}

	// Verify content hash is computed
	if manifest.ContentHash == "" {
		t.Error("expected ContentHash to be set")
	}

	// Verify files are sorted
	for i := 1; i < len(manifest.Files); i++ {
		if manifest.Files[i].Path < manifest.Files[i-1].Path {
			t.Error("files should be sorted by path")
		}
	}
}

func TestManifestBuilder_ExcludesGit(t *testing.T) {
	dir := t.TempDir()

	// Create .git directory with files
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0755); err != nil {
		t.Fatalf("failed to create .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("config"), 0644); err != nil {
		t.Fatalf("failed to create .git/config: %v", err)
	}

	// Create regular file
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0644); err != nil {
		t.Fatalf("failed to create main.go: %v", err)
	}

	builder := NewManifestBuilder(dir)
	manifest, err := builder.Build()
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// Should only have main.go
	if len(manifest.Files) != 1 {
		t.Errorf("expected 1 file, got %d", len(manifest.Files))
	}

	if manifest.Files[0].Path != "main.go" {
		t.Errorf("unexpected file: %s", manifest.Files[0].Path)
	}
}

func TestManifestBuilder_ExcludesDSStore(t *testing.T) {
	dir := t.TempDir()

	// Create .DS_Store files
	if err := os.WriteFile(filepath.Join(dir, ".DS_Store"), []byte("ds"), 0644); err != nil {
		t.Fatalf("failed to create .DS_Store: %v", err)
	}

	subdir := filepath.Join(dir, "subdir")
	if err := os.MkdirAll(subdir, 0755); err != nil {
		t.Fatalf("failed to create subdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subdir, ".DS_Store"), []byte("ds"), 0644); err != nil {
		t.Fatalf("failed to create subdir/.DS_Store: %v", err)
	}

	// Create regular file
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0644); err != nil {
		t.Fatalf("failed to create main.go: %v", err)
	}

	builder := NewManifestBuilder(dir)
	manifest, err := builder.Build()
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// Should only have main.go
	if len(manifest.Files) != 1 {
		t.Errorf("expected 1 file, got %d", len(manifest.Files))
	}

	for _, f := range manifest.Files {
		if strings.Contains(f.Path, ".DS_Store") {
			t.Errorf("should not include .DS_Store: %s", f.Path)
		}
	}
}

func TestCollectFiles(t *testing.T) {
	dir := t.TempDir()

	// Create test files
	if err := os.WriteFile(filepath.Join(dir, "file1.txt"), []byte("content1"), 0644); err != nil {
		t.Fatalf("failed to create file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file2.txt"), []byte("content2"), 0755); err != nil {
		t.Fatalf("failed to create file: %v", err)
	}

	files, err := CollectFiles(dir, nil)
	if err != nil {
		t.Fatalf("CollectFiles failed: %v", err)
	}

	if len(files) != 2 {
		t.Errorf("expected 2 files, got %d", len(files))
	}

	// Verify FullPath is set
	for _, f := range files {
		if f.FullPath == "" {
			t.Error("expected FullPath to be set")
		}
		if !filepath.IsAbs(f.FullPath) {
			t.Errorf("FullPath should be absolute: %s", f.FullPath)
		}
	}
}

func TestCollectFiles_WithExcludePatterns(t *testing.T) {
	dir := t.TempDir()

	// Create test files
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("code"), 0644); err != nil {
		t.Fatalf("failed to create file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "debug.log"), []byte("logs"), 0644); err != nil {
		t.Fatalf("failed to create file: %v", err)
	}

	files, err := CollectFiles(dir, []string{"*.log"})
	if err != nil {
		t.Fatalf("CollectFiles failed: %v", err)
	}

	if len(files) != 1 {
		t.Errorf("expected 1 file (excluding .log), got %d", len(files))
	}

	if files[0].Path != "main.go" {
		t.Errorf("unexpected file: %s", files[0].Path)
	}
}

func TestManifestBuilder_RecursiveExcludePatternGlobs(t *testing.T) {
	cases := []struct {
		name     string
		pattern  string
		kept     []string
		excluded []string
	}{
		{
			name:    "directory suffix respects component boundaries",
			pattern: "**/cache",
			kept:    []string{"mycache/keep.txt", "nested/mycache/keep.txt"},
			excluded: []string{
				"cache/drop.txt",
				"nested/cache/drop.txt",
			},
		},
		{
			name:    "wildcard suffix matches root and nested files",
			pattern: "**/*.log",
			kept:    []string{"debug.log.txt", "nested/debug.log.txt"},
			excluded: []string{
				"debug.log",
				"nested/debug.log",
				"a/b/debug.log",
			},
		},
		{
			name:    "compound suffix glob stays within path components",
			pattern: "**/logs/*.json",
			kept: []string{
				"mylogs/data.json",
				"nested/logs/deep/data.json",
				"logs/data.json.txt",
			},
			excluded: []string{"logs/data.json", "a/b/logs/data.json"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range append(slices.Clone(tc.kept), tc.excluded...) {
				file := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(name), 0644); err != nil {
					t.Fatal(err)
				}
			}

			builder := NewManifestBuilder(dir).WithExcludePatterns([]string{tc.pattern})
			manifest, err := builder.Build()
			if err != nil {
				t.Fatal(err)
			}
			collected, err := CollectFiles(dir, []string{tc.pattern})
			if err != nil {
				t.Fatal(err)
			}

			want := slices.Clone(tc.kept)
			slices.Sort(want)
			for label, files := range map[string][]FileInfo{
				"Build":        manifest.Files,
				"CollectFiles": collected,
			} {
				got := make([]string, len(files))
				for i, file := range files {
					got[i] = file.Path
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s paths = %v, want %v", label, got, want)
				}
			}
		})
	}
}

func TestBuildManifest(t *testing.T) {
	files := []FileInfo{
		{Path: "b.txt", Size: 100, Hash: "sha256:bbb"},
		{Path: "a.txt", Size: 50, Hash: "sha256:aaa"},
	}

	manifest := BuildManifest(files)

	if manifest.Version != "1.0" {
		t.Errorf("unexpected version: %s", manifest.Version)
	}

	if manifest.ContentHash == "" {
		t.Error("expected ContentHash to be set")
	}

	if len(manifest.Files) != 2 {
		t.Errorf("expected 2 files, got %d", len(manifest.Files))
	}
}

func TestManifestBuilder_IncludesDotfiles(t *testing.T) {
	dir := t.TempDir()

	// Create a home/.tmux.conf dotfile
	homeDir := filepath.Join(dir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatalf("failed to create home dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".tmux.conf"), []byte("set -g mouse on"), 0644); err != nil {
		t.Fatalf("failed to create .tmux.conf: %v", err)
	}

	// Create a regular file too
	if err := os.WriteFile(filepath.Join(dir, "scion-agent.yaml"), []byte("name: test"), 0644); err != nil {
		t.Fatalf("failed to create scion-agent.yaml: %v", err)
	}

	builder := NewManifestBuilder(dir)
	manifest, err := builder.Build()
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// Should include both files
	if len(manifest.Files) != 2 {
		t.Errorf("expected 2 files, got %d", len(manifest.Files))
	}

	// Verify home/.tmux.conf is in the manifest with the correct relative path
	found := false
	for _, f := range manifest.Files {
		if f.Path == "home/.tmux.conf" {
			found = true
			break
		}
	}
	if !found {
		paths := make([]string, len(manifest.Files))
		for i, f := range manifest.Files {
			paths[i] = f.Path
		}
		t.Errorf("expected manifest to include home/.tmux.conf, got: %v", paths)
	}
}

func TestCollectFiles_SkipsSymlinks(t *testing.T) {
	dir := t.TempDir()

	// Create a regular file
	if err := os.WriteFile(filepath.Join(dir, "real.txt"), []byte("content"), 0644); err != nil {
		t.Fatalf("failed to create file: %v", err)
	}

	// Create a valid symlink
	validTarget := filepath.Join(dir, "real.txt")
	if err := os.Symlink(validTarget, filepath.Join(dir, "valid-link")); err != nil {
		t.Fatalf("failed to create valid symlink: %v", err)
	}

	// Create a dangling symlink (like .claude/debug/latest)
	if err := os.Symlink("/nonexistent/path", filepath.Join(dir, "dangling-link")); err != nil {
		t.Fatalf("failed to create dangling symlink: %v", err)
	}

	files, err := CollectFiles(dir, nil)
	if err != nil {
		t.Fatalf("CollectFiles failed: %v", err)
	}

	// Should only include the real file, not any symlinks
	if len(files) != 1 {
		names := make([]string, len(files))
		for i, f := range files {
			names[i] = f.Path
		}
		t.Errorf("expected 1 file (skipping symlinks), got %d: %v", len(files), names)
	}

	if files[0].Path != "real.txt" {
		t.Errorf("expected real.txt, got %s", files[0].Path)
	}
}

func TestBuildManifest_Empty(t *testing.T) {
	manifest := BuildManifest([]FileInfo{})

	if manifest.Version != "1.0" {
		t.Errorf("unexpected version: %s", manifest.Version)
	}

	if len(manifest.Files) != 0 {
		t.Errorf("expected 0 files, got %d", len(manifest.Files))
	}
}

func TestManifestBuilder_MaxFiles_AbortsBeforeHashingExcess(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("file-%02d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("hello"), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	// Excluded entries must not count toward MaxFiles.
	if err := os.MkdirAll(filepath.Join(dir, ".scion"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".scion", "settings.yaml"), []byte("x: 1\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Run("exact limit succeeds", func(t *testing.T) {
		builder := NewManifestBuilder(dir)
		builder.MaxFiles = 10
		files, err := builder.CollectFiles()
		if err != nil {
			t.Fatalf("expected success at exact MaxFiles=10, got: %v", err)
		}
		if len(files) != 10 {
			t.Fatalf("expected 10 files, got %d", len(files))
		}
	})

	t.Run("over limit aborts before hashing excess files", func(t *testing.T) {
		hashCalls := 0
		builder := NewManifestBuilder(dir)
		builder.MaxFiles = 3
		builder.hashFileFn = func(p string) (string, error) {
			hashCalls++
			return HashFile(p)
		}
		files, err := builder.CollectFiles()
		if err == nil {
			t.Fatalf("expected error, got %d files", len(files))
		}
		if !errors.Is(err, ErrManifestLimitExceeded) {
			t.Fatalf("expected ErrManifestLimitExceeded, got: %v", err)
		}
		var limitErr *ManifestLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("expected *ManifestLimitError, got %T", err)
		}
		if limitErr.MaxFiles != 3 || limitErr.FilesSeen != 4 {
			t.Errorf("unexpected ManifestLimitError: %+v", limitErr)
		}
		if hashCalls != 3 {
			t.Errorf("expected exactly 3 files hashed before abort, got %d", hashCalls)
		}
	})
}

func TestManifestBuilder_MaxEstimatedManifestBytes_AbortsBeforeHashingExcess(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("file-%02d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("hello"), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	perFile := estimateFileInfoJSONBytes("file-00.txt", 5)
	// Allow wrapper + exactly 2 files, so the 3rd file trips the cap before hashing.
	limit := int64(manifestWrapperOverheadBytes) + 2*perFile

	hashCalls := 0
	builder := NewManifestBuilder(dir)
	builder.MaxEstimatedManifestBytes = limit
	builder.hashFileFn = func(p string) (string, error) {
		hashCalls++
		return HashFile(p)
	}

	files, err := builder.CollectFiles()
	if err == nil {
		t.Fatalf("expected error, got %d files", len(files))
	}
	if !errors.Is(err, ErrManifestLimitExceeded) {
		t.Fatalf("expected ErrManifestLimitExceeded, got: %v", err)
	}
	var limitErr *ManifestLimitError
	if !errors.As(err, &limitErr) {
		t.Fatalf("expected *ManifestLimitError, got %T", err)
	}
	if limitErr.MaxEstimatedManifestBytes != limit || limitErr.FilesSeen != 3 {
		t.Errorf("unexpected ManifestLimitError: %+v", limitErr)
	}
	if hashCalls != 2 {
		t.Errorf("expected exactly 2 files hashed before abort, got %d", hashCalls)
	}
}
