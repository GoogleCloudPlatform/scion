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

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveBrokerAgentHome_Kubernetes(t *testing.T) {
	const (
		projID  = "11111111-2222-3333-4444-555555555555"
		agentID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		slug    = "k8s-dev"
	)

	setup := func(t *testing.T, settingsYAML string, createMount bool) (projectPath, agentDir, shareDir string) {
		t.Helper()
		tmp := t.TempDir()
		t.Setenv("HOME", tmp)
		globalDir := filepath.Join(tmp, ".scion")
		t.Setenv("SCION_CONFIG_DIR", globalDir)

		mountRoot := filepath.Join(tmp, "nfs-mounts")
		shareDir = filepath.Join(mountRoot, "share-1")
		if createMount {
			require.NoError(t, os.MkdirAll(shareDir, 0o755))
		}
		require.NoError(t, os.MkdirAll(globalDir, 0o755))
		yaml := "schema_version: \"1\"\n" + settingsYAML
		yaml = strings.ReplaceAll(yaml, "__MOUNT_ROOT__", mountRoot)
		require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(yaml), 0o644))

		projectPath = filepath.Join(tmp, "project", config.DotScion)
		agentDir = filepath.Join(projectPath, "agents", slug)
		require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "home"), 0o755))
		return projectPath, agentDir, shareDir
	}

	t.Run("NFS home with local workspaces resolves NFS home leaf", func(t *testing.T) {
		settings := `server:
  workspace_storage:
    backend: local
  shared_dir_storage:
    backend: nfs
    nfs:
      mount_root: __MOUNT_ROOT__
      subpath_root: projects
      shares:
        - id: share-1
          server: 10.0.0.10
          export: /export
          pv_name: scion-pvc
  home_storage:
    backend: nfs
    leaf: broker
`
		projectPath, agentDir, shareDir := setup(t, settings, true)
		require.NoError(t, writeHomeStorageRecord(agentDir, homeStorageRecord{
			Backend:     config.HomeStorageBackendNFS,
			Leaf:        config.HomeStorageLeafBroker,
			ShareID:     "share-1",
			PVClaimName: "scion-pvc",
			SubPathRoot: "projects",
		}))

		got, ok, err := ResolveBrokerAgentHome(context.Background(), BrokerAgentHomeInput{
			RuntimeName: "kubernetes",
			AgentSlug:   slug,
			AgentID:     agentID,
			ProjectPath: projectPath,
			ProjectID:   projID,
			BrokerMode:  true,
		})
		require.NoError(t, err)
		require.True(t, ok)

		resolvedShareDir, err := filepath.EvalSymlinks(shareDir)
		require.NoError(t, err)
		_, homeRel, err := runtime.NFSHomeSubPaths("projects", projID, slug, agentID)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(resolvedShareDir, homeRel), got)
	})

	t.Run("local home-storage.json returns not readable", func(t *testing.T) {
		settings := `server:
  project_storage:
    backend: nfs
    homes: nfs
    nfs:
      mount_root: __MOUNT_ROOT__
      subpath_root: projects
      shares:
        - id: share-1
          server: 10.0.0.10
          export: /export
          pv_name: scion-pvc
`
		projectPath, agentDir, _ := setup(t, settings, true)
		require.NoError(t, writeHomeStorageRecord(agentDir, homeStorageRecord{
			Backend: config.HomeStorageBackendLocal,
		}))

		got, ok, err := ResolveBrokerAgentHome(context.Background(), BrokerAgentHomeInput{
			RuntimeName: "kubernetes",
			AgentSlug:   slug,
			AgentID:     agentID,
			ProjectPath: projectPath,
			ProjectID:   projID,
			BrokerMode:  true,
		})
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Empty(t, got)
	})

	t.Run("missing home-storage.json returns not readable", func(t *testing.T) {
		settings := `server:
  project_storage:
    backend: nfs
    homes: nfs
    nfs:
      mount_root: __MOUNT_ROOT__
      subpath_root: projects
      shares:
        - id: share-1
          server: 10.0.0.10
          export: /export
          pv_name: scion-pvc
`
		projectPath, _, _ := setup(t, settings, true)

		got, ok, err := ResolveBrokerAgentHome(context.Background(), BrokerAgentHomeInput{
			RuntimeName: "kubernetes",
			AgentSlug:   slug,
			AgentID:     agentID,
			ProjectPath: projectPath,
			ProjectID:   projID,
			BrokerMode:  true,
		})
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Empty(t, got)
	})

	t.Run("unmounted NFS share returns error and not readable", func(t *testing.T) {
		settings := `server:
  project_storage:
    backend: nfs
    homes: nfs
    nfs:
      mount_root: __MOUNT_ROOT__
      subpath_root: projects
      shares:
        - id: share-1
          server: 10.0.0.10
          export: /export
          pv_name: scion-pvc
`
		projectPath, agentDir, _ := setup(t, settings, false)
		require.NoError(t, writeHomeStorageRecord(agentDir, homeStorageRecord{
			Backend:     config.HomeStorageBackendNFS,
			Leaf:        config.HomeStorageLeafBroker,
			ShareID:     "share-1",
			PVClaimName: "scion-pvc",
			SubPathRoot: "projects",
		}))

		got, ok, err := ResolveBrokerAgentHome(context.Background(), BrokerAgentHomeInput{
			RuntimeName: "kubernetes",
			AgentSlug:   slug,
			AgentID:     agentID,
			ProjectPath: projectPath,
			ProjectID:   projID,
			BrokerMode:  true,
		})
		assert.Error(t, err)
		assert.False(t, ok)
		assert.Empty(t, got)
	})
}

func TestResolveBrokerAgentHome_CloudRun(t *testing.T) {
	const (
		projID  = "22222222-3333-4444-5555-666666666666"
		agentID = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
		slug    = "cr-dev"
	)

	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	globalDir := filepath.Join(tmp, ".scion")
	t.Setenv("SCION_CONFIG_DIR", globalDir)

	mountRoot := filepath.Join(tmp, "nfs-mounts")
	shareDir := filepath.Join(mountRoot, "cr-share")
	require.NoError(t, os.MkdirAll(shareDir, 0o755))
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	settingsYAML := `schema_version: "1"
server:
  project_storage:
    backend: nfs
    nfs:
      mount_root: ` + mountRoot + `
      subpath_root: projects
      shares:
        - id: cr-share
          server: 10.1.0.10
          export: /filestore
`
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(settingsYAML), 0o644))

	resolvedShareDir, err := filepath.EvalSymlinks(shareDir)
	require.NoError(t, err)
	_, homeRel, err := runtime.NFSHomeSubPaths("projects", projID, slug, agentID)
	require.NoError(t, err)
	wantHome := filepath.Join(resolvedShareDir, homeRel)

	t.Run("empty ProjectPath resolves from global settings", func(t *testing.T) {
		got, ok, err := ResolveBrokerAgentHome(context.Background(), BrokerAgentHomeInput{
			RuntimeName: "cloudrun",
			AgentSlug:   slug,
			AgentID:     agentID,
			ProjectID:   projID,
			BrokerMode:  true,
		})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, wantHome, got)
	})

	t.Run("non-empty ProjectPath resolves NFS leaf rather than launch copy", func(t *testing.T) {
		projectPath := filepath.Join(tmp, "project", config.DotScion)
		require.NoError(t, os.MkdirAll(projectPath, 0o755))

		got, ok, err := ResolveBrokerAgentHome(context.Background(), BrokerAgentHomeInput{
			RuntimeName: "cloudrun",
			AgentSlug:   slug,
			AgentID:     agentID,
			ProjectPath: projectPath,
			ProjectID:   projID,
			BrokerMode:  true,
		})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, wantHome, got)
	})
}

func TestResolveBrokerAgentHome_LocalAndNonReadable(t *testing.T) {
	projectPath := filepath.Join(t.TempDir(), config.DotScion)

	got, ok, err := ResolveBrokerAgentHome(context.Background(), BrokerAgentHomeInput{
		RuntimeName: "docker",
		AgentSlug:   "dev",
		ProjectPath: projectPath,
		BrokerMode:  true,
	})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, config.GetAgentHomePath(projectPath, "dev"), got)

	for _, rt := range []string{"substrate", "cloudrun-sandbox"} {
		got, ok, err = ResolveBrokerAgentHome(context.Background(), BrokerAgentHomeInput{
			RuntimeName: rt,
			AgentSlug:   "dev",
			ProjectPath: projectPath,
			BrokerMode:  true,
		})
		require.NoError(t, err)
		assert.False(t, ok, rt)
		assert.Empty(t, got, rt)
	}
}
