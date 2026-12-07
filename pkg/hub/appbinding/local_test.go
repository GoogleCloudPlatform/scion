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

package appbinding

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveLocalSourceDir(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(filePath, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(dir, "app")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(dir, "app-link")
	if err := os.Symlink(subDir, symlinkDir); err != nil {
		t.Fatal(err)
	}

	got, err := ResolveLocalSourceDir(subDir)
	if err != nil {
		t.Fatalf("ResolveLocalSourceDir(%q) unexpected error: %v", subDir, err)
	}
	if got != subDir {
		t.Fatalf("got %q, want %q", got, subDir)
	}

	gotFileURI, err := ResolveLocalSourceDir("file://" + filepath.ToSlash(subDir))
	if err != nil {
		t.Fatalf("ResolveLocalSourceDir(file://) unexpected error: %v", err)
	}
	if gotFileURI != subDir {
		t.Fatalf("got %q, want %q", gotFileURI, subDir)
	}

	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"relative", "./my-app"},
		{"control char", subDir + "\x00"},
		{"percent-encoded NUL", "file://" + filepath.ToSlash(subDir) + "%00"},
		{"percent-encoded ESC", "file://" + filepath.ToSlash(subDir) + "%1b[31m"},
		{"percent-encoded C1", "file://" + filepath.ToSlash(subDir) + "%c2%85"},
		{"http uri", "https://github.com/org/repo"},
		{"remote file host", "file://evil.example" + filepath.ToSlash(subDir)},
		{"file uri query", "file://" + filepath.ToSlash(subDir) + "?x=1"},
		{"missing dir", filepath.Join(dir, "does-not-exist")},
		{"regular file", filePath},
		{"symlink root", symlinkDir},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveLocalSourceDir(tc.in)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tc.in)
			}
			if !errors.Is(err, ErrInvalidLocalSource) {
				t.Fatalf("expected ErrInvalidLocalSource, got %v", err)
			}
		})
	}
}
