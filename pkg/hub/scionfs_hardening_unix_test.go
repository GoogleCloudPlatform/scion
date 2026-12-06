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

package hub

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteRootFile_RefusesHardLink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("original\n"), 0o644))
	target := filepath.Join(dir, "project-slug")
	require.NoError(t, os.Link(outside, target))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	err = writeRootFile(root, "project-slug", "overwritten\n")
	require.Error(t, err)
	assert.ErrorIs(t, err, scionfs.ErrHardLinked)

	got, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, "original\n", string(got))
}

func TestCleanupUnselectedHarnessConfigs_RefusesSymlinkAndPreservesExternalTarget(t *testing.T) {
	t.Run("symlinked_harness_configs_dir_refused", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		globalDir := filepath.Join(home, ".scion")
		require.NoError(t, os.MkdirAll(globalDir, 0o700))

		outside := t.TempDir()
		unselectedOutside := filepath.Join(outside, "unselected-hc")
		require.NoError(t, os.MkdirAll(unselectedOutside, 0o755))
		canary := filepath.Join(unselectedOutside, "canary.txt")
		require.NoError(t, os.WriteFile(canary, []byte("keep"), 0o644))

		require.NoError(t, os.Symlink(outside, filepath.Join(globalDir, "harness-configs")))

		s := &Server{}
		s.cleanupUnselectedHarnessConfigs(context.Background(), []string{"selected-hc"})

		got, err := os.ReadFile(canary)
		require.NoError(t, err)
		assert.Equal(t, "keep", string(got), "symlinked harness-configs dir must not be traversed")
	})

	t.Run("nested_symlink_inside_unselected_dir_not_followed", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		hcRoot := filepath.Join(home, ".scion", "harness-configs")
		unselectedDir := filepath.Join(hcRoot, "old-hc")
		selectedDir := filepath.Join(hcRoot, "keep-hc")
		require.NoError(t, os.MkdirAll(unselectedDir, 0o755))
		require.NoError(t, os.MkdirAll(selectedDir, 0o755))

		outside := t.TempDir()
		canary := filepath.Join(outside, "canary.txt")
		require.NoError(t, os.WriteFile(canary, []byte("keep"), 0o644))
		require.NoError(t, os.Symlink(outside, filepath.Join(unselectedDir, "escape")))

		s := &Server{}
		s.cleanupUnselectedHarnessConfigs(context.Background(), []string{"keep-hc"})

		_, err := os.Lstat(unselectedDir)
		assert.True(t, os.IsNotExist(err), "unselected harness-config dir should be removed")
		_, err = os.Lstat(selectedDir)
		assert.NoError(t, err, "selected harness-config dir should remain")
		got, err := os.ReadFile(canary)
		require.NoError(t, err)
		assert.Equal(t, "keep", string(got), "external target of nested symlink must remain intact")
	})
}

func TestIntegrationConfigFiles_RefuseSymlinkHardLinkFIFO(t *testing.T) {
	t.Run("exists_refuses_symlink_and_fifo", func(t *testing.T) {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "secret.yaml")
		require.NoError(t, os.WriteFile(outside, []byte("secret"), 0o600))

		symPath := filepath.Join(dir, "scion-sym.yaml")
		require.NoError(t, os.Symlink(outside, symPath))
		exists, err := integrationConfigFileExists(symPath)
		assert.False(t, exists)
		assert.ErrorIs(t, err, scionfs.ErrSymlink)

		fifoPath := filepath.Join(dir, "scion-fifo.yaml")
		require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))
		exists, err = integrationConfigFileExists(fifoPath)
		assert.False(t, exists)
		assert.ErrorIs(t, err, scionfs.ErrNotRegular)
	})

	t.Run("write_refuses_symlink_hardlink_and_fifo", func(t *testing.T) {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.yaml")
		require.NoError(t, os.WriteFile(outside, []byte("keep"), 0o600))

		symPath := filepath.Join(dir, "scion-a2a-bridge-admin.yaml")
		require.NoError(t, os.Symlink(outside, symPath))
		err := createSelfManagedAdminConfig("a2a-bridge", symPath)
		require.Error(t, err)
		assert.ErrorIs(t, err, scionfs.ErrSymlink)

		hlPath := filepath.Join(dir, "scion-a2a-bridge.yaml")
		require.NoError(t, os.Link(outside, hlPath))
		err = createBridgeConfigTemplate("a2a-bridge", hlPath, "http://localhost:8080")
		require.Error(t, err)
		assert.ErrorIs(t, err, scionfs.ErrHardLinked)

		fifoPath := filepath.Join(dir, "scion-chat-app-admin.yaml")
		require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))
		err = createSelfManagedAdminConfig("chat-app", fifoPath)
		require.Error(t, err)
		assert.ErrorIs(t, err, scionfs.ErrNotRegular)

		got, err := os.ReadFile(outside)
		require.NoError(t, err)
		assert.Equal(t, "keep", string(got))
	})
}

func TestSeedHubProjectSettings_RefusesSymlinkDirAndFile(t *testing.T) {
	s := &Server{}
	proj := &store.Project{ID: "0b6f3e1a-2c4d-4e5f-8a9b-0c1d2e3f4a5b", Slug: "demo"}

	t.Run("symlinked_scion_dir", func(t *testing.T) {
		base := t.TempDir()
		outside := t.TempDir()
		symScion := filepath.Join(base, ".scion")
		require.NoError(t, os.Symlink(outside, symScion))

		err := s.seedHubProjectSettings(proj, symScion)
		require.Error(t, err)
		assert.ErrorIs(t, err, scionfs.ErrSymlink)
	})

	t.Run("symlinked_settings_file", func(t *testing.T) {
		scionDir := filepath.Join(t.TempDir(), ".scion")
		require.NoError(t, os.MkdirAll(scionDir, 0o755))
		outside := filepath.Join(t.TempDir(), "outside.yaml")
		require.NoError(t, os.WriteFile(outside, []byte("keep: true\n"), 0o644))
		require.NoError(t, os.Symlink(outside, filepath.Join(scionDir, "settings.yaml")))

		err := s.seedHubProjectSettings(proj, scionDir)
		require.Error(t, err)
		assert.ErrorIs(t, err, scionfs.ErrSymlink)

		got, err := os.ReadFile(outside)
		require.NoError(t, err)
		assert.Equal(t, "keep: true\n", string(got))
	})
}

func TestRemoveProjectDirUnderProjectsRoot_RefusesSymlinkProjectsRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o700))

	outside := t.TempDir()
	victimDir := filepath.Join(outside, "demo")
	require.NoError(t, os.MkdirAll(victimDir, 0o755))
	canary := filepath.Join(victimDir, "canary.txt")
	require.NoError(t, os.WriteFile(canary, []byte("keep"), 0o644))

	require.NoError(t, os.Symlink(outside, filepath.Join(globalDir, "projects")))

	s := &Server{}
	s.removeProjectDirUnderProjectsRoot("proj-1", filepath.Join(globalDir, "projects", "demo"))

	got, err := os.ReadFile(canary)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(got), "symlinked projects root must not be followed for deletion")
}
