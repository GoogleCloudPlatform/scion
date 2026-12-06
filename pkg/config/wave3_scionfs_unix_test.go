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
	"syscall"
	"testing"
	"time"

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

func TestPaths_LeftoverRegularDotScionFileFallsThroughToBrokerWorkspaceConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	const (
		slug      = "demo-proj"
		projectID = "12345678-1234-4123-8123-1234567890ab"
	)

	wsDir := filepath.Join(home, GlobalDir, ProjectsDir, slug)
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Plant a leftover regular .scion file inside the hub-managed workspace.
	if err := os.WriteFile(filepath.Join(wsDir, DotScion), []byte("project_id: "+projectID+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Record broker-private workspace mapping and create the external config dir.
	recordPath, err := BrokerWorkspaceRecordPath(slug)
	if err != nil {
		t.Fatalf("BrokerWorkspaceRecordPath: %v", err)
	}
	if err := WriteWorkspaceRecord(recordPath, projectID); err != nil {
		t.Fatalf("WriteWorkspaceRecord: %v", err)
	}
	wantExtDir, err := (ProjectMarker{ProjectID: projectID, ProjectSlug: slug}).ExternalProjectPath()
	if err != nil {
		t.Fatalf("ExternalProjectPath: %v", err)
	}
	if err := os.MkdirAll(wantExtDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Under D1 = "remove" (ptone/scion#11151, ptone/scion#11165), a leftover
	// regular-file .scion marker fails fast with ErrRetiredProjectMarker until
	// brokerlayout removes it.
	if _, _, err := ResolveProjectPath(wsDir); !errors.Is(err, ErrRetiredProjectMarker) {
		t.Fatalf("ResolveProjectPath(wsDir) with retired marker = %v, want ErrRetiredProjectMarker", err)
	}
	if _, _, err := RequireProjectPath(wsDir); !errors.Is(err, ErrRetiredProjectMarker) {
		t.Fatalf("RequireProjectPath(wsDir) with retired marker = %v, want ErrRetiredProjectMarker", err)
	}

	// Once the retired marker is removed, resolution uses the broker-workspaces record.
	if err := os.Remove(filepath.Join(wsDir, DotScion)); err != nil {
		t.Fatal(err)
	}
	got, isGlobal, err := ResolveProjectPath(wsDir)
	if err != nil {
		t.Fatalf("ResolveProjectPath(wsDir) after marker removal error: %v", err)
	}
	if isGlobal || got != wantExtDir {
		t.Fatalf("ResolveProjectPath(wsDir) = (%q, %v), want (%q, false)", got, isGlobal, wantExtDir)
	}

	got, isGlobal, err = RequireProjectPath(wsDir)
	if err != nil {
		t.Fatalf("RequireProjectPath(wsDir) after marker removal error: %v", err)
	}
	if isGlobal || got != wantExtDir {
		t.Fatalf("RequireProjectPath(wsDir) = (%q, %v), want (%q, false)", got, isGlobal, wantExtDir)
	}
}

func TestProjectOwnSettingsRaw_RefusesSymlinkAndHardlink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	content := []byte("schema_version: \"1\"\nruntimes:\n  cr:\n    type: cloudrun\n    cloudrun:\n      assignable_service_accounts:\n        - sa@example.iam.gserviceaccount.com\n")
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "settings.yaml")
	if err := os.WriteFile(outsideFile, content, 0o644); err != nil {
		t.Fatal(err)
	}

	// Control: regular project settings file is read.
	regularProject := filepath.Join(t.TempDir(), DotScion)
	if err := os.MkdirAll(regularProject, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regularProject, "settings.yaml"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	if !ProjectSettingsHasCloudRunAssignableServiceAccounts(regularProject, "cr") {
		t.Fatal("control: expected regular project settings.yaml to report assignable_service_accounts")
	}

	// Symlinked project settings file must be refused (returns false).
	symlinkProject := filepath.Join(t.TempDir(), DotScion)
	if err := os.MkdirAll(symlinkProject, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(symlinkProject, "settings.yaml")); err != nil {
		t.Fatal(err)
	}
	if ProjectSettingsHasCloudRunAssignableServiceAccounts(symlinkProject, "cr") {
		t.Fatal("expected symlinked project settings.yaml to be refused")
	}

	// Hard-linked project settings file must be refused (returns false).
	hardlinkProject := filepath.Join(t.TempDir(), DotScion)
	if err := os.MkdirAll(hardlinkProject, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outsideFile, filepath.Join(hardlinkProject, "settings.yaml")); err != nil {
		t.Fatal(err)
	}
	if ProjectSettingsHasCloudRunAssignableServiceAccounts(hardlinkProject, "cr") {
		t.Fatal("expected hard-linked project settings.yaml to be refused")
	}
}

func TestUnsetSetting_ProjectTierAliasFallbackAndSymlinkRefusal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	aliasYAML := []byte("schema_version: \"1\"\ndefault_template: &tpl claude\nhub:\n  endpoint: https://hub.example.com\n  project_id: *tpl\n")

	// Control: regular project settings file with YAML alias unsets cleanly.
	regularProject := filepath.Join(t.TempDir(), DotScion)
	if err := os.MkdirAll(regularProject, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regularProject, "settings.yaml"), aliasYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := UnsetSetting(regularProject, "hub.project_id", false)
	if err != nil {
		t.Fatalf("UnsetSetting(regular with alias) error: %v", err)
	}
	if !res.Removed {
		t.Fatal("expected hub.project_id to be removed")
	}

	// Symlinked project settings file must be refused.
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "settings.yaml")
	if err := os.WriteFile(outsideFile, aliasYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkProject := filepath.Join(t.TempDir(), DotScion)
	if err := os.MkdirAll(symlinkProject, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(symlinkProject, "settings.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := UnsetSetting(symlinkProject, "hub.project_id", false); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("UnsetSetting(symlink project settings) = %v, want ErrSymlink", err)
	}
}

func TestUpdateSetting_RefusesSymlinkedProjectSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	const original = "schema_version: \"1\"\ndefault_template: keep-me\n"
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "settings.yaml")
	if err := os.WriteFile(outsideFile, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	projectDir := filepath.Join(t.TempDir(), DotScion)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(projectDir, "settings.yaml")); err != nil {
		t.Fatal(err)
	}

	if err := UpdateSetting(projectDir, "default_template", "overwritten", false); !errors.Is(err, scionfs.ErrSymlink) {
		t.Fatalf("UpdateSetting(symlink project settings) = %v, want ErrSymlink", err)
	}
	got, err := os.ReadFile(outsideFile)
	if err != nil || string(got) != original {
		t.Fatalf("symlink target was modified: %q, %v", got, err)
	}
}

func TestLoadEffectiveSettings_RefusesSymlinkAndFIFOWithoutBlocking(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Symlinked project settings.yaml must fail closed with ErrSettingsFileRefused.
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "settings.yaml")
	if err := os.WriteFile(outsideFile, []byte("schema_version: \"1\"\ndefault_template: leaked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkProject := filepath.Join(t.TempDir(), DotScion)
	if err := os.MkdirAll(symlinkProject, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(symlinkProject, "settings.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadEffectiveSettings(symlinkProject); !errors.Is(err, ErrSettingsFileRefused) {
		t.Fatalf("LoadEffectiveSettings(symlink) = %v, want ErrSettingsFileRefused", err)
	}

	// FIFO at project settings.yaml must fail closed immediately without blocking.
	fifoProject := filepath.Join(t.TempDir(), DotScion)
	if err := os.MkdirAll(fifoProject, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoProject, "settings.yaml"), 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := LoadEffectiveSettings(fifoProject)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrSettingsFileRefused) {
			t.Fatalf("LoadEffectiveSettings(fifo) = %v, want ErrSettingsFileRefused", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("LoadEffectiveSettings(fifo) blocked on FIFO")
	}
}

func TestPaths_RefusesRepoDotScionSymlinkPointingToGlobalDir(t *testing.T) {
	t.Run("real global dir target", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, GlobalDir)
		if err := os.MkdirAll(globalDir, 0o755); err != nil {
			t.Fatal(err)
		}

		repo := t.TempDir()
		repoDotScion := filepath.Join(repo, DotScion)
		if err := os.Symlink(globalDir, repoDotScion); err != nil {
			t.Fatal(err)
		}

		if _, _, err := ResolveProjectPath(repo); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("ResolveProjectPath(repo -> ~/.scion) = %v, want ErrSymlink", err)
		}
		if _, _, err := ResolveProjectPath(repoDotScion); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("ResolveProjectPath(repo/.scion -> ~/.scion) = %v, want ErrSymlink", err)
		}
		if _, _, err := RequireProjectPath(repo); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("RequireProjectPath(repo -> ~/.scion) = %v, want ErrSymlink", err)
		}
		if _, _, err := RequireProjectPath(repoDotScion); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("RequireProjectPath(repo/.scion -> ~/.scion) = %v, want ErrSymlink", err)
		}
	})

	t.Run("dotfile-symlinked global dir target", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dotfilesScion := filepath.Join(t.TempDir(), "dotfiles-scion")
		if err := os.MkdirAll(dotfilesScion, 0o755); err != nil {
			t.Fatal(err)
		}
		globalDir := filepath.Join(home, GlobalDir)
		if err := os.Symlink(dotfilesScion, globalDir); err != nil {
			t.Fatal(err)
		}

		// Control: global ~/.scion itself continues to resolve.
		if _, _, err := ResolveProjectPath(globalDir); err != nil {
			t.Fatalf("ResolveProjectPath(dotfile-managed ~/.scion) failed: %v", err)
		}

		// A repo .scion symlink pointing to ~/.scion (or its dotfiles target) must fail closed.
		repo := t.TempDir()
		repoDotScion := filepath.Join(repo, DotScion)
		if err := os.Symlink(globalDir, repoDotScion); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ResolveProjectPath(repo); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("ResolveProjectPath(repo -> dotfile ~/.scion) = %v, want ErrSymlink", err)
		}
		if _, _, err := RequireProjectPath(repoDotScion); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("RequireProjectPath(repo/.scion -> dotfile ~/.scion) = %v, want ErrSymlink", err)
		}
	})
}

func TestProjectSettings_RefusesDanglingSymlinksOnWrite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	for _, fileName := range []string{"settings.yaml", "settings.yml"} {
		t.Run(fileName, func(t *testing.T) {
			outside := t.TempDir()
			target := filepath.Join(outside, "created.yaml")

			projectDir := filepath.Join(t.TempDir(), DotScion)
			if err := os.MkdirAll(projectDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(projectDir, fileName)); err != nil {
				t.Fatal(err)
			}

			if err := UpdateSetting(projectDir, "default_template", "val", false); !errors.Is(err, scionfs.ErrSymlink) {
				t.Fatalf("UpdateSetting(dangling %s) = %v, want ErrSymlink", fileName, err)
			}
			if err := UpdateSettingInDir(projectDir, "default_template", "val"); !errors.Is(err, scionfs.ErrSymlink) {
				t.Fatalf("UpdateSettingInDir(dangling %s) = %v, want ErrSymlink", fileName, err)
			}
			if err := SaveVersionedSettings(projectDir, &VersionedSettings{SchemaVersion: "1", DefaultTemplate: "val"}); !errors.Is(err, scionfs.ErrSymlink) {
				t.Fatalf("SaveVersionedSettings(dangling %s) = %v, want ErrSymlink", fileName, err)
			}
			if _, err := os.Lstat(target); !os.IsNotExist(err) {
				t.Fatalf("dangling symlink target %s was unexpectedly created: %v", target, err)
			}
		})
	}
}

func TestProjectSettings_EntryPointsRefuseSymlinkHardlinkAndFIFO(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	const validYAML = "schema_version: \"1\"\ndefault_template: keep\n"
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "settings.yaml")
	if err := os.WriteFile(outsideFile, []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  error
	}{
		{
			name: "live symlink",
			setup: func(t *testing.T, dir string) {
				if err := os.Symlink(outsideFile, filepath.Join(dir, "settings.yaml")); err != nil {
					t.Fatal(err)
				}
			},
			want: scionfs.ErrSymlink,
		},
		{
			name: "dangling symlink",
			setup: func(t *testing.T, dir string) {
				if err := os.Symlink(filepath.Join(outside, "missing.yaml"), filepath.Join(dir, "settings.yaml")); err != nil {
					t.Fatal(err)
				}
			},
			want: scionfs.ErrSymlink,
		},
		{
			name: "hard link",
			setup: func(t *testing.T, dir string) {
				if err := os.Link(outsideFile, filepath.Join(dir, "settings.yaml")); err != nil {
					t.Fatal(err)
				}
			},
			want: scionfs.ErrHardLinked,
		},
		{
			name: "fifo",
			setup: func(t *testing.T, dir string) {
				if err := syscall.Mkfifo(filepath.Join(dir, "settings.yaml"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: scionfs.ErrNotRegular,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectDir := filepath.Join(t.TempDir(), DotScion)
			if err := os.MkdirAll(projectDir, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, projectDir)

			runWithTimeout := func(label string, fn func() error) {
				t.Helper()
				done := make(chan error, 1)
				go func() { done <- fn() }()
				select {
				case err := <-done:
					if !errors.Is(err, tc.want) {
						t.Fatalf("%s(%s) = %v, want %v", label, tc.name, err, tc.want)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s(%s) blocked", label, tc.name)
				}
			}

			runWithTimeout("LoadSingleFileVersioned", func() error {
				_, err := LoadSingleFileVersioned(projectDir)
				return err
			})
			runWithTimeout("MigrateSettingsFile", func() error {
				_, err := MigrateSettingsFile(projectDir, false)
				return err
			})
			runWithTimeout("UpdateVersionedSetting", func() error {
				return UpdateVersionedSetting(projectDir, "default_template", "new")
			})
			runWithTimeout("SaveVersionedSettings", func() error {
				return SaveVersionedSettings(projectDir, &VersionedSettings{SchemaVersion: "1", DefaultTemplate: "new"})
			})
			runWithTimeout("LoadModifySaveVersionedSettings", func() error {
				return LoadModifySaveVersionedSettings(projectDir, func(vs *VersionedSettings) error {
					vs.DefaultTemplate = "new"
					return nil
				})
			})
		})
	}

	got, err := os.ReadFile(outsideFile)
	if err != nil || string(got) != validYAML {
		t.Fatalf("external target was modified: %q, %v", got, err)
	}
}

func TestSettingsLock_RefusesSymlinkedNonGlobalDirWithoutSideEffects(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	t.Run("live symlinked project .scion dir", func(t *testing.T) {
		outside := t.TempDir()
		repo := t.TempDir()
		symlinkDir := filepath.Join(repo, DotScion)
		if err := os.Symlink(outside, symlinkDir); err != nil {
			t.Fatal(err)
		}

		if err := UpdateSetting(symlinkDir, "default_template", "val", false); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("UpdateSetting(symlink dir) = %v, want ErrSymlink", err)
		}
		if err := SaveVersionedSettings(symlinkDir, &VersionedSettings{SchemaVersion: "1", DefaultTemplate: "val"}); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("SaveVersionedSettings(symlink dir) = %v, want ErrSymlink", err)
		}
		if lock, ok := tryLockSettingsDir(symlinkDir); ok {
			lock.Unlock()
			t.Fatal("tryLockSettingsDir(symlink dir) succeeded, want false")
		}

		entries, err := os.ReadDir(outside)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("external symlink target was modified with files: %v", names)
		}
	})

	t.Run("dangling symlinked project .scion dir", func(t *testing.T) {
		outside := t.TempDir()
		repo := t.TempDir()
		symlinkDir := filepath.Join(repo, DotScion)
		if err := os.Symlink(filepath.Join(outside, "missing"), symlinkDir); err != nil {
			t.Fatal(err)
		}

		if err := UpdateSetting(symlinkDir, "default_template", "val", false); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("UpdateSetting(dangling symlink dir) = %v, want ErrSymlink", err)
		}
		if err := SaveVersionedSettings(symlinkDir, &VersionedSettings{SchemaVersion: "1", DefaultTemplate: "val"}); !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("SaveVersionedSettings(dangling symlink dir) = %v, want ErrSymlink", err)
		}
		if _, err := os.Lstat(filepath.Join(outside, "missing")); !os.IsNotExist(err) {
			t.Fatalf("dangling symlink target was unexpectedly created: %v", err)
		}
	})
}
