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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveProjectDirCandidate_RetiredMarkerFailFast(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	projRoot := filepath.Join(home, GlobalDir, ProjectsDir, "legacy-proj")
	if err := os.MkdirAll(projRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(projRoot, DotScion)
	if err := os.WriteFile(markerPath, []byte("project-id: 12345678-1234-1234-1234-1234567890ab\nproject-slug: legacy-proj\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Both project-root form and .scion form must fail fast with ErrRetiredProjectMarker.
	for _, input := range []string{projRoot, markerPath} {
		got, err := resolveProjectDirCandidate(input)
		if !errors.Is(err, ErrRetiredProjectMarker) {
			t.Fatalf("resolveProjectDirCandidate(%q) = (%q, %v), want ErrRetiredProjectMarker", input, got, err)
		}
		var rmErr *RetiredMarkerError
		if !errors.As(err, &rmErr) || rmErr.Path != markerPath {
			t.Fatalf("expected *RetiredMarkerError{Path: %q}, got %T (%v)", markerPath, err, err)
		}
		if !strings.Contains(err.Error(), "broker.layout_repair") || !strings.Contains(err.Error(), "scion doctor") {
			t.Fatalf("unexpected error text: %q", err.Error())
		}

		// ResolveProjectPath and RequireProjectPath must propagate ErrRetiredProjectMarker.
		if _, _, rErr := ResolveProjectPath(input); !errors.Is(rErr, ErrRetiredProjectMarker) {
			t.Fatalf("ResolveProjectPath(%q) = %v, want ErrRetiredProjectMarker", input, rErr)
		}
		if _, _, rErr := RequireProjectPath(input); !errors.Is(rErr, ErrRetiredProjectMarker) {
			t.Fatalf("RequireProjectPath(%q) = %v, want ErrRetiredProjectMarker", input, rErr)
		}
	}

	// ENOENT with no workspace record still falls back to bare abs path.
	plainDir := filepath.Join(t.TempDir(), "not-a-project")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := resolveProjectDirCandidate(plainDir)
	if err != nil {
		t.Fatalf("resolveProjectDirCandidate(ENOENT) unexpected error: %v", err)
	}
	if got != plainDir {
		t.Fatalf("resolveProjectDirCandidate(ENOENT) = %q, want %q", got, plainDir)
	}
}
