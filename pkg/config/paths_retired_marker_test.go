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

func TestFindProjectRootWalkUp_RetiredMarkerFailFast(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SCION_HUB_ENDPOINT", "")

	globalDir := filepath.Join(home, GlobalDir)
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Place a real parent .scion directory above the retired-marker project
	// to prove the walk-up stops at the regular-file marker rather than climbing
	// to either a parent project or global.
	parentDir := filepath.Join(home, "parent")
	if err := os.MkdirAll(filepath.Join(parentDir, DotScion), 0o755); err != nil {
		t.Fatal(err)
	}
	projRoot := filepath.Join(parentDir, "legacy-proj")
	nestedDir := filepath.Join(projRoot, "a", "b")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(projRoot, DotScion)
	if err := os.WriteFile(markerPath, []byte("project-id: 12345678-1234-1234-1234-1234567890ab\nproject-slug: legacy-proj\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	for _, tc := range []struct {
		name        string
		cwd         string
		hubEndpoint string
	}{
		{name: "at_marker_root", cwd: projRoot},
		{name: "below_marker_root", cwd: nestedDir},
		{name: "below_marker_in_hub_context", cwd: nestedDir, hubEndpoint: "http://127.0.0.1:9999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SCION_HUB_ENDPOINT", tc.hubEndpoint)
			if err := os.Chdir(tc.cwd); err != nil {
				t.Fatal(err)
			}

			if p, ok := FindProjectRoot(); ok || p != "" {
				t.Fatalf("FindProjectRoot() = (%q, %v), want (\"\", false)", p, ok)
			}

			for _, fn := range []struct {
				name string
				call func(string) (string, bool, error)
			}{
				{"ResolveProjectPath", ResolveProjectPath},
				{"RequireProjectPath", RequireProjectPath},
			} {
				gotPath, isGlobal, gotErr := fn.call("")
				if !errors.Is(gotErr, ErrRetiredProjectMarker) {
					t.Fatalf("%s(\"\") = (%q, %v, %v), want ErrRetiredProjectMarker", fn.name, gotPath, isGlobal, gotErr)
				}
				var rmErr *RetiredMarkerError
				if !errors.As(gotErr, &rmErr) {
					t.Fatalf("%s(\"\") error %T does not unwrap to *RetiredMarkerError", fn.name, gotErr)
				}
				wantMarker, _ := filepath.EvalSymlinks(markerPath)
				gotMarker, _ := filepath.EvalSymlinks(rmErr.Path)
				if wantMarker != "" && gotMarker != "" && gotMarker != wantMarker {
					t.Fatalf("%s(\"\") RetiredMarkerError.Path = %q, want %q", fn.name, rmErr.Path, markerPath)
				}
			}
		})
	}

	// ENOENT (no .scion anywhere up the tree) preserves existing fallback behavior.
	plainDir := filepath.Join(t.TempDir(), "plain")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(plainDir); err != nil {
		t.Fatal(err)
	}

	t.Run("enoent_falls_back_to_global", func(t *testing.T) {
		t.Setenv("SCION_HUB_ENDPOINT", "")
		gotPath, isGlobal, gotErr := ResolveProjectPath("")
		if gotErr != nil || !isGlobal || gotPath != globalDir {
			t.Fatalf("ResolveProjectPath(\"\") = (%q, %v, %v), want (%q, true, nil)", gotPath, isGlobal, gotErr, globalDir)
		}
		if _, _, reqErr := RequireProjectPath(""); reqErr == nil || errors.Is(reqErr, ErrRetiredProjectMarker) {
			t.Fatalf("RequireProjectPath(\"\") = %v, want non-retired-marker error", reqErr)
		}
	})

	t.Run("enoent_hub_context_synthetic_path", func(t *testing.T) {
		t.Setenv("SCION_HUB_ENDPOINT", "http://127.0.0.1:9999")
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(wd, DotScion)
		gotPath, isGlobal, gotErr := ResolveProjectPath("")
		if gotErr != nil || isGlobal || gotPath != want {
			t.Fatalf("ResolveProjectPath(\"\") in hub context = (%q, %v, %v), want (%q, false, nil)", gotPath, isGlobal, gotErr, want)
		}
	})
}
