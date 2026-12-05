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

package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestPaths_RefusesSymlinkedRepoDotScion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	outside := t.TempDir()
	repo := t.TempDir()
	dotScion := filepath.Join(repo, DotScion)
	if err := os.Symlink(outside, dotScion); err != nil {
		t.Fatal(err)
	}

	// ResolveProjectPath and RequireProjectPath must refuse repo .scion symlinks.
	if _, _, err := ResolveProjectPath(repo); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("ResolveProjectPath(repo with symlink .scion) = %v, want ErrSymlink", err)
	}
	if _, _, err := ResolveProjectPath(dotScion); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("ResolveProjectPath(symlink .scion) = %v, want ErrSymlink", err)
	}
	if _, _, err := RequireProjectPath(repo); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("RequireProjectPath(repo with symlink .scion) = %v, want ErrSymlink", err)
	}
	if _, _, err := RequireProjectPath(dotScion); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("RequireProjectPath(symlink .scion) = %v, want ErrSymlink", err)
	}

	// FindProjectRoot must not follow a symlinked repo .scion.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	if found, ok := FindProjectRoot(); ok {
		t.Fatalf("FindProjectRoot followed symlinked .scion and returned %q", found)
	}
}

func TestHarnessConfig_RefusesSymlinkAndHardlinkConfig(t *testing.T) {
	outside := t.TempDir()
	outsideCfg := filepath.Join(outside, "config.yaml")
	if err := os.WriteFile(outsideCfg, []byte("harness: claude\nimage: test:latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hcLinkDir := filepath.Join(t.TempDir(), "claude-link")
	if err := os.MkdirAll(hcLinkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideCfg, filepath.Join(hcLinkDir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHarnessConfigDir(hcLinkDir); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("LoadHarnessConfigDir(symlink config.yaml) = %v, want ErrSymlink", err)
	}

	hcHardDir := filepath.Join(t.TempDir(), "claude-hard")
	if err := os.MkdirAll(hcHardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outsideCfg, filepath.Join(hcHardDir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHarnessConfigDir(hcHardDir); !errors.Is(err, scionfs.ErrHardLinked) {
		t.Fatalf("LoadHarnessConfigDir(hardlink config.yaml) = %v, want ErrHardLinked", err)
	}
}

func TestSidecars_RefuseSymlinks(t *testing.T) {
	outside := t.TempDir()
	outsidePlugin := filepath.Join(outside, AgentPluginsSidecarFile)
	if err := os.WriteFile(outsidePlugin, []byte("support: yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(outsidePlugin, filepath.Join(dir, AgentPluginsSidecarFile)); err != nil {
		t.Fatal(err)
	}

	var entry HarnessConfigEntry
	ApplyAgentPluginsSidecarDir(&entry, dir)
	if entry.AgentPluginsSidecar == nil || entry.AgentPluginsSidecar.Support != api.SupportNo {
		t.Fatalf("expected symlinked sidecar to degrade to SupportNo, got %+v", entry.AgentPluginsSidecar)
	}
}

func TestSharedDirs_RemovePreservesExternalCanary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	canaryDir := t.TempDir()
	canaryFile := filepath.Join(canaryDir, "canary.txt")
	if err := os.WriteFile(canaryFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	projectDir := filepath.Join(home, ".scion", "project-configs", "demo__12345678", ".scion")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSharedDirs(projectDir, []api.SharedDir{{Name: "data"}}); err != nil {
		t.Fatalf("EnsureSharedDirs: %v", err)
	}
	sharedPath, err := GetSharedDirPath(projectDir, "data")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canaryDir, filepath.Join(sharedPath, "escape")); err != nil {
		t.Fatal(err)
	}

	if err := RemoveSharedDir(projectDir, "data"); err != nil {
		t.Fatalf("RemoveSharedDir: %v", err)
	}
	if _, err := os.Stat(canaryFile); err != nil {
		t.Fatalf("external canary was damaged by RemoveSharedDir: %v", err)
	}
}

func TestRemoveProjectConfig_PreservesExternalCanaryBehindNestedSymlink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	canaryDir := t.TempDir()
	canaryFile := filepath.Join(canaryDir, "canary.txt")
	if err := os.WriteFile(canaryFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgDir := filepath.Join(home, ".scion", ProjectConfigsDir, "demo__12345678", ".scion")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canaryDir, filepath.Join(cfgDir, "escape")); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProjectConfig(cfgDir); err != nil {
		t.Fatalf("RemoveProjectConfig: %v", err)
	}
	if _, err := os.Stat(canaryFile); err != nil {
		t.Fatalf("external canary was damaged by RemoveProjectConfig: %v", err)
	}
}

func TestKoanf_ProjectTierRefusesHardlinkedSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	outside := t.TempDir()
	outsideSettings := filepath.Join(outside, "settings.yaml")
	if err := os.WriteFile(outsideSettings, []byte("schema_version: '1'\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	projectDir := filepath.Join(t.TempDir(), ".scion")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outsideSettings, filepath.Join(projectDir, "settings.yaml")); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadSettings(projectDir); !errors.Is(err, ErrSettingsFileRefused) {
		t.Fatalf("LoadSettings(hardlinked project settings.yaml) = %v, want ErrSettingsFileRefused", err)
	}
}
