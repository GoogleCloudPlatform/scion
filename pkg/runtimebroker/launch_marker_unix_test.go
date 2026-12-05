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

package runtimebroker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestLaunchMarker_RefusesSymlinkAndHardLink(t *testing.T) {
	t.Run("symlinked launch-markers dir", func(t *testing.T) {
		root := t.TempDir()
		scionDir := filepath.Join(root, ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(outsideDir, "agent-1"), []byte("L-outside"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(scionDir, "launch-markers")); err != nil {
			t.Fatal(err)
		}

		if err := writeLaunchMarker(root, false, "agent-1", "L-new"); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("writeLaunchMarker err = %v; want scionfs.ErrSymlink", err)
		}
		if got := readLaunchMarker(root, false, "agent-1"); got != "" {
			t.Fatalf("readLaunchMarker = %q; want empty on symlinked dir", got)
		}
		removeLaunchMarkerIfMatches(root, false, "agent-1", "L-outside")
		data, err := os.ReadFile(filepath.Join(outsideDir, "agent-1"))
		if err != nil || string(data) != "L-outside" {
			t.Fatalf("outside file disturbed: %q, %v", data, err)
		}
	})

	t.Run("symlinked marker leaf", func(t *testing.T) {
		root := t.TempDir()
		markersDir := filepath.Join(root, ".scion", "launch-markers")
		if err := os.MkdirAll(markersDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "canary")
		if err := os.WriteFile(outside, []byte("L-canary"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(markersDir, "agent-1")); err != nil {
			t.Fatal(err)
		}

		if err := writeLaunchMarker(root, false, "agent-1", "L-new"); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("writeLaunchMarker err = %v; want scionfs.ErrSymlink", err)
		}
		if got := readLaunchMarker(root, false, "agent-1"); got != "" {
			t.Fatalf("readLaunchMarker = %q; want empty on symlinked leaf", got)
		}
		removeLaunchMarkerIfMatches(root, false, "agent-1", "L-canary")
		data, err := os.ReadFile(outside)
		if err != nil || string(data) != "L-canary" {
			t.Fatalf("outside canary modified: %q, %v", data, err)
		}
	})

	t.Run("hard-linked marker leaf", func(t *testing.T) {
		root := t.TempDir()
		markersDir := filepath.Join(root, ".scion", "launch-markers")
		if err := os.MkdirAll(markersDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "canary")
		if err := os.WriteFile(outside, []byte("L-hard"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, filepath.Join(markersDir, "agent-1")); err != nil {
			t.Fatal(err)
		}

		if err := writeLaunchMarker(root, false, "agent-1", "L-new"); !errors.Is(err, scionfs.ErrHardLinked) {
			t.Fatalf("writeLaunchMarker err = %v; want scionfs.ErrHardLinked", err)
		}
		if got := readLaunchMarker(root, false, "agent-1"); got != "" {
			t.Fatalf("readLaunchMarker = %q; want empty on hard-linked leaf", got)
		}
		data, err := os.ReadFile(outside)
		if err != nil || string(data) != "L-hard" {
			t.Fatalf("outside canary modified: %q, %v", data, err)
		}
	})
}

func TestLaunchMarker_SwappedPathRefused(t *testing.T) {
	t.Run("write swap before rename", func(t *testing.T) {
		root := t.TempDir()
		scionDir := filepath.Join(root, ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeLaunchMarker(root, false, "agent-swap", "L-init"); err != nil {
			t.Fatalf("initial writeLaunchMarker: %v", err)
		}
		outside := filepath.Join(t.TempDir(), "canary")
		if err := os.WriteFile(outside, []byte("untouched"), 0o644); err != nil {
			t.Fatal(err)
		}

		markerPath := filepath.Join(scionDir, "launch-markers", "agent-swap")
		swapped := false
		restore := scionfs.SetBeforeStepHookForTest(func(op, rel string) {
			if !swapped && op == "write_atomic_rename" && rel == "agent-swap" {
				swapped = true
				_ = os.Remove(markerPath)
				_ = os.Symlink(outside, markerPath)
			}
		})
		defer restore()

		err := writeLaunchMarker(root, false, "agent-swap", "L-new")
		if !swapped {
			t.Fatal("expected swap hook to fire")
		}
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("writeLaunchMarker after swap err = %v; want scionfs.ErrSymlink", err)
		}
		data, rErr := os.ReadFile(outside)
		if rErr != nil || string(data) != "untouched" {
			t.Fatalf("outside canary modified: %q, %v", data, rErr)
		}
		entries, err := os.ReadDir(filepath.Join(scionDir, "launch-markers"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "agent-swap" {
			t.Fatalf("expected no temp file leftovers, got %v", entries)
		}
	})

	t.Run("read swap before open", func(t *testing.T) {
		root := t.TempDir()
		scionDir := filepath.Join(root, ".scion")
		if err := os.MkdirAll(scionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeLaunchMarker(root, false, "agent-swap", "L-init"); err != nil {
			t.Fatalf("initial writeLaunchMarker: %v", err)
		}
		outside := filepath.Join(t.TempDir(), "canary")
		if err := os.WriteFile(outside, []byte("L-outside"), 0o644); err != nil {
			t.Fatal(err)
		}

		markerPath := filepath.Join(scionDir, "launch-markers", "agent-swap")
		swapped := false
		restore := scionfs.SetBeforeStepHookForTest(func(op, rel string) {
			if !swapped && op == "open_read" && rel == "agent-swap" {
				swapped = true
				_ = os.Remove(markerPath)
				_ = os.Symlink(outside, markerPath)
			}
		})
		defer restore()

		if got := readLaunchMarker(root, false, "agent-swap"); got != "" {
			t.Fatalf("readLaunchMarker after swap = %q; want empty", got)
		}
		if !swapped {
			t.Fatal("expected swap hook to fire")
		}
	})
}
