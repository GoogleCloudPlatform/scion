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

package hooks

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestLoadHarnessManifestRequirement_RefusesSymlinkHardLinkFIFO(t *testing.T) {
	const validManifest = `{"harness_config":{"harness":"claude","provisioner":{"type":"container-script"}}}`

	t.Run("symlinked_dot_scion_refused", func(t *testing.T) {
		home := t.TempDir()
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(outside, "harness"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "harness", "manifest.json"), []byte(validManifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(home, ".scion")); err != nil {
			t.Fatal(err)
		}
		_, err := LoadHarnessManifestRequirement(home)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
	})

	t.Run("symlinked_manifest_refused", func(t *testing.T) {
		home := t.TempDir()
		bundleDir := filepath.Join(home, ".scion", "harness")
		if err := os.MkdirAll(bundleDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "manifest.json")
		if err := os.WriteFile(outside, []byte(validManifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(bundleDir, "manifest.json")); err != nil {
			t.Fatal(err)
		}
		_, err := LoadHarnessManifestRequirement(home)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
	})

	t.Run("hard_linked_manifest_refused", func(t *testing.T) {
		home := t.TempDir()
		bundleDir := filepath.Join(home, ".scion", "harness")
		if err := os.MkdirAll(bundleDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "manifest.json")
		if err := os.WriteFile(outside, []byte(validManifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, filepath.Join(bundleDir, "manifest.json")); err != nil {
			t.Fatal(err)
		}
		_, err := LoadHarnessManifestRequirement(home)
		if !errors.Is(err, scionfs.ErrHardLinked) {
			t.Fatalf("expected ErrHardLinked, got %v", err)
		}
	})

	t.Run("fifo_manifest_refused_without_blocking", func(t *testing.T) {
		home := t.TempDir()
		bundleDir := filepath.Join(home, ".scion", "harness")
		if err := os.MkdirAll(bundleDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(bundleDir, "manifest.json"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadHarnessManifestRequirement(home)
		if !errors.Is(err, scionfs.ErrNotRegular) {
			t.Fatalf("expected ErrNotRegular, got %v", err)
		}
	})
}

func TestRunScriptHooks_RefusesSymlinkHardLinkFIFO(t *testing.T) {
	t.Run("symlinked_hooks_dir_refused", func(t *testing.T) {
		outside := t.TempDir()
		symDir := filepath.Join(t.TempDir(), "hooks")
		if err := os.Symlink(outside, symDir); err != nil {
			t.Fatal(err)
		}
		m := &LifecycleManager{HooksDirs: []string{symDir}, Handlers: map[string][]Handler{}}
		err := m.runScriptHooks(EventPreStart)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
	})

	t.Run("symlinked_event_d_dir_refused", func(t *testing.T) {
		hooksDir := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(hooksDir, "pre-start.d")); err != nil {
			t.Fatal(err)
		}
		m := &LifecycleManager{HooksDirs: []string{hooksDir}, Handlers: map[string][]Handler{}}
		err := m.runScriptHooks(EventPreStart)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
	})

	t.Run("symlinked_script_refused", func(t *testing.T) {
		hooksDir := t.TempDir()
		dDir := filepath.Join(hooksDir, "pre-start.d")
		if err := os.MkdirAll(dDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "evil.sh")
		if err := os.WriteFile(outside, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dDir, "10-sym")); err != nil {
			t.Fatal(err)
		}
		m := &LifecycleManager{HooksDirs: []string{hooksDir}, Handlers: map[string][]Handler{}}
		err := m.runScriptHooks(EventPreStart)
		if !errors.Is(err, ErrScriptRefused) {
			t.Fatalf("expected ErrScriptRefused, got %v", err)
		}
	})

	t.Run("hard_linked_script_refused", func(t *testing.T) {
		hooksDir := t.TempDir()
		dDir := filepath.Join(hooksDir, "pre-start.d")
		if err := os.MkdirAll(dDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "evil.sh")
		if err := os.WriteFile(outside, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, filepath.Join(dDir, "10-hl")); err != nil {
			t.Fatal(err)
		}
		m := &LifecycleManager{HooksDirs: []string{hooksDir}, Handlers: map[string][]Handler{}}
		err := m.runScriptHooks(EventPreStart)
		if !errors.Is(err, ErrScriptRefused) {
			t.Fatalf("expected ErrScriptRefused, got %v", err)
		}
	})

	t.Run("fifo_script_refused_without_blocking", func(t *testing.T) {
		hooksDir := t.TempDir()
		dDir := filepath.Join(hooksDir, "pre-start.d")
		if err := os.MkdirAll(dDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(dDir, "10-fifo"), 0o755); err != nil {
			t.Fatal(err)
		}
		m := &LifecycleManager{HooksDirs: []string{hooksDir}, Handlers: map[string][]Handler{}}
		err := m.runScriptHooks(EventPreStart)
		if !errors.Is(err, ErrScriptRefused) {
			t.Fatalf("expected ErrScriptRefused, got %v", err)
		}
	})
}
