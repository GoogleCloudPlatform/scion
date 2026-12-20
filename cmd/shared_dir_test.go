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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveSharedDirItems_ContainerWithHubAndMountedVolumes(t *testing.T) {
	tmp := t.TempDir()
	volRoot := filepath.Join(tmp, "scion-volumes")
	wsRoot := filepath.Join(tmp, "workspace")
	wsVolRoot := filepath.Join(wsRoot, ".scion-volumes")

	for _, dir := range []string{
		filepath.Join(volRoot, "scratchpad"),
		filepath.Join(volRoot, "contrib-repo"),
		filepath.Join(volRoot, "gocache"),
		filepath.Join(volRoot, "ro-cache"),
		filepath.Join(volRoot, "my-app"),
		filepath.Join(volRoot, ".hidden"),
		filepath.Join(wsVolRoot, "ws-vol"),
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(volRoot, "not-a-dir.txt"), []byte("x"), 0o644))

	procMounts := filepath.Join(tmp, "proc_mounts")
	mountsContent := "" +
		"10.0.0.1:/shared/scratchpad " + filepath.Join(volRoot, "scratchpad") + " nfs4 rw,relatime 0 0\n" +
		"/dev/root " + filepath.Join(volRoot, "gocache") + " ext4 rw,relatime 0 0\n" +
		"/dev/root " + filepath.Join(volRoot, "ro-cache") + " ext4 ro,relatime 0 0\n"
	require.NoError(t, os.WriteFile(procMounts, []byte(mountsContent), 0o644))

	env := sharedDirResolveEnv{
		inContainer:    true,
		volumesRoot:    volRoot,
		workspaceRoots: []string{wsRoot},
		appDir:         filepath.Join(volRoot, "my-app"),
		procMountsPath: procMounts,
		fetchHubDirs: func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error) {
			return []hubclient.SharedDirEntry{
				{Name: "scratchpad", Target: filepath.Join(volRoot, "scratchpad")},
				{Name: "contrib-repo", Target: filepath.Join(volRoot, "contrib-repo")},
				{Name: "unmounted-docs", ReadOnly: true, Target: filepath.Join(volRoot, "unmounted-docs")},
			}, true, nil
		},
		loadLocalDirs: func() ([]config.SharedDirInfo, error) {
			return nil, nil
		},
	}

	items, err := resolveSharedDirItems(context.Background(), env)
	require.NoError(t, err)

	byName := make(map[string]sharedDirListItem, len(items))
	var names []string
	for _, it := range items {
		byName[it.Name] = it
		names = append(names, it.Name)
	}
	assert.Equal(t, []string{"contrib-repo", "gocache", "my-app", "ro-cache", "scratchpad", "unmounted-docs", "ws-vol"}, names)

	assert.Equal(t, sharedDirListItem{
		Name: "scratchpad", Kind: sharedDirKindProject, ReadOnly: false, InWorkspace: false,
		Mount: filepath.Join(volRoot, "scratchpad"), Exists: true, provisionedKnown: true,
	}, byName["scratchpad"])

	assert.Equal(t, sharedDirListItem{
		Name: "contrib-repo", Kind: sharedDirKindProject, ReadOnly: false, InWorkspace: false,
		Mount: filepath.Join(volRoot, "contrib-repo"), Exists: true, provisionedKnown: true,
	}, byName["contrib-repo"])

	assert.Equal(t, sharedDirListItem{
		Name: "unmounted-docs", Kind: sharedDirKindProject, ReadOnly: true, InWorkspace: false,
		Mount: filepath.Join(volRoot, "unmounted-docs"), Exists: false, provisionedKnown: true,
	}, byName["unmounted-docs"])

	assert.Equal(t, sharedDirListItem{
		Name: "gocache", Kind: sharedDirKindVolume, ReadOnly: false, InWorkspace: false,
		Mount: filepath.Join(volRoot, "gocache"), Exists: true, provisionedKnown: true,
	}, byName["gocache"])

	assert.Equal(t, sharedDirListItem{
		Name: "ro-cache", Kind: sharedDirKindVolume, ReadOnly: true, InWorkspace: false,
		Mount: filepath.Join(volRoot, "ro-cache"), Exists: true, provisionedKnown: true,
	}, byName["ro-cache"])

	assert.Equal(t, sharedDirListItem{
		Name: "my-app", Kind: sharedDirKindApplication, ReadOnly: true, InWorkspace: false,
		Mount: filepath.Join(volRoot, "my-app"), Exists: true, provisionedKnown: true,
	}, byName["my-app"])

	assert.Equal(t, sharedDirListItem{
		Name: "ws-vol", Kind: sharedDirKindVolume, ReadOnly: false, InWorkspace: true,
		Mount: filepath.Join(wsVolRoot, "ws-vol"), Exists: true, provisionedKnown: true,
	}, byName["ws-vol"])
}

func TestResolveSharedDirItems_ContainerHubUnreachableFallback(t *testing.T) {
	tmp := t.TempDir()
	volRoot := filepath.Join(tmp, "scion-volumes")
	require.NoError(t, os.MkdirAll(filepath.Join(volRoot, "notes"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(volRoot, "scratchpad"), 0o755))

	env := sharedDirResolveEnv{
		inContainer:       true,
		volumesRoot:       volRoot,
		sharedDirPathsEnv: "notes=" + filepath.Join(volRoot, "notes"),
		fetchHubDirs: func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error) {
			return nil, false, errors.New("hub unreachable")
		},
		loadLocalDirs: func() ([]config.SharedDirInfo, error) {
			return nil, errors.New("no local project")
		},
	}

	items, err := resolveSharedDirItems(context.Background(), env)
	require.NoError(t, err)
	require.Len(t, items, 2)

	assert.Equal(t, "notes", items[0].Name)
	assert.Equal(t, sharedDirKindProject, items[0].Kind)
	assert.True(t, items[0].Exists)

	assert.Equal(t, "scratchpad", items[1].Name)
	assert.Equal(t, sharedDirKindVolume, items[1].Kind)
	assert.True(t, items[1].Exists)
}

func TestResolveSharedDirItems_ContainerCrossProjectSkipsLocalMounts(t *testing.T) {
	tmp := t.TempDir()
	volRoot := filepath.Join(tmp, "scion-volumes")
	require.NoError(t, os.MkdirAll(filepath.Join(volRoot, "gocache"), 0o755))

	env := sharedDirResolveEnv{
		inContainer:  true,
		crossProject: true,
		volumesRoot:  volRoot,
		fetchHubDirs: func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error) {
			return []hubclient.SharedDirEntry{
				{Name: "other-shared", Target: "/scion-volumes/other-shared"},
			}, true, nil
		},
	}

	items, err := resolveSharedDirItems(context.Background(), env)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "other-shared", items[0].Name)
	assert.Equal(t, sharedDirKindProject, items[0].Kind)
	assert.False(t, items[0].provisionedKnown)
}

func TestResolveSharedDirItems_HostLocalSettingsOnly(t *testing.T) {
	env := sharedDirResolveEnv{
		inContainer: false,
		fetchHubDirs: func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error) {
			return nil, false, errHubNotConfigured
		},
		loadLocalDirs: func() ([]config.SharedDirInfo, error) {
			return []config.SharedDirInfo{
				{
					Name:        "cache",
					ReadOnly:    true,
					InWorkspace: true,
					HostPath:    "/host/project-configs/p/shared-dirs/cache",
					Exists:      true,
				},
			}, nil
		},
	}

	items, err := resolveSharedDirItems(context.Background(), env)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, sharedDirListItem{
		Name:             "cache",
		Kind:             sharedDirKindProject,
		ReadOnly:         true,
		InWorkspace:      true,
		Mount:            "/workspace/.scion-volumes/cache",
		HostPath:         "/host/project-configs/p/shared-dirs/cache",
		Exists:           true,
		provisionedKnown: true,
	}, items[0])
}

func TestResolveSharedDirItems_HostHubEnrichedWithLocalHostPath(t *testing.T) {
	env := sharedDirResolveEnv{
		inContainer: false,
		fetchHubDirs: func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error) {
			return []hubclient.SharedDirEntry{
				{Name: "scratchpad", Target: "/scion-volumes/scratchpad"},
			}, true, nil
		},
		loadLocalDirs: func() ([]config.SharedDirInfo, error) {
			return []config.SharedDirInfo{
				{
					Name:     "scratchpad",
					HostPath: "/host/shared-dirs/scratchpad",
					Exists:   true,
				},
			}, nil
		},
	}

	items, err := resolveSharedDirItems(context.Background(), env)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "/host/shared-dirs/scratchpad", items[0].HostPath)
	assert.True(t, items[0].Exists)
	assert.True(t, items[0].provisionedKnown)
}

func TestResolveSharedDirItems_HostHubOnlyNoLocalProject(t *testing.T) {
	env := sharedDirResolveEnv{
		inContainer: false,
		fetchHubDirs: func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error) {
			return []hubclient.SharedDirEntry{
				{Name: "scratchpad", Target: "/scion-volumes/scratchpad"},
			}, true, nil
		},
		loadLocalDirs: func() ([]config.SharedDirInfo, error) {
			return nil, errors.New("no local project")
		},
	}

	items, err := resolveSharedDirItems(context.Background(), env)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.False(t, items[0].provisionedKnown)

	var buf bytes.Buffer
	require.NoError(t, formatSharedDirList(&buf, items, false))
	assert.Contains(t, buf.String(), "NAME")
	assert.Contains(t, buf.String(), "KIND")
	assert.Contains(t, buf.String(), "scratchpad")
	assert.Contains(t, buf.String(), "project")
	assert.Contains(t, buf.String(), "-")
}

func TestResolveSharedDirItems_HostNoHubLocalErrorPropagates(t *testing.T) {
	wantErr := errors.New("failed to resolve project")
	env := sharedDirResolveEnv{
		inContainer: false,
		fetchHubDirs: func(ctx context.Context) ([]hubclient.SharedDirEntry, bool, error) {
			return nil, false, errHubNotConfigured
		},
		loadLocalDirs: func() ([]config.SharedDirInfo, error) {
			return nil, wantErr
		},
	}

	_, err := resolveSharedDirItems(context.Background(), env)
	require.ErrorIs(t, err, wantErr)
}

func TestFormatSharedDirList_AndInfo(t *testing.T) {
	t.Run("empty text and json", func(t *testing.T) {
		var textBuf bytes.Buffer
		require.NoError(t, formatSharedDirList(&textBuf, nil, false))
		assert.Equal(t, "No shared directories configured.\n", textBuf.String())

		var jsonBuf bytes.Buffer
		require.NoError(t, formatSharedDirList(&jsonBuf, nil, true))
		assert.Equal(t, "[]\n", jsonBuf.String())
	})

	t.Run("populated text and json", func(t *testing.T) {
		items := []sharedDirListItem{
			{
				Name:             "gocache",
				Kind:             sharedDirKindVolume,
				ReadOnly:         false,
				Mount:            "/scion-volumes/gocache",
				Exists:           true,
				provisionedKnown: true,
			},
			{
				Name:             "scratchpad",
				Kind:             sharedDirKindProject,
				ReadOnly:         false,
				Mount:            "/scion-volumes/scratchpad",
				HostPath:         "/host/scratchpad",
				Exists:           true,
				provisionedKnown: true,
			},
		}

		var textBuf bytes.Buffer
		require.NoError(t, formatSharedDirList(&textBuf, items, false))
		out := textBuf.String()
		assert.Contains(t, out, "NAME")
		assert.Contains(t, out, "KIND")
		assert.Contains(t, out, "MODE")
		assert.Contains(t, out, "MOUNT")
		assert.Contains(t, out, "PROVISIONED")
		assert.Contains(t, out, "gocache")
		assert.Contains(t, out, "volume")
		assert.Contains(t, out, "scratchpad")
		assert.Contains(t, out, "project")

		var jsonBuf bytes.Buffer
		require.NoError(t, formatSharedDirList(&jsonBuf, items, true))
		var decoded []map[string]any
		require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &decoded))
		require.Len(t, decoded, 2)
		assert.Equal(t, "volume", decoded[0]["kind"])
		_, hasHostPath := decoded[0]["host_path"]
		assert.False(t, hasHostPath, "empty host_path should be omitted in JSON")
		assert.Equal(t, "project", decoded[1]["kind"])
		assert.Equal(t, "/host/scratchpad", decoded[1]["host_path"])

		var infoBuf bytes.Buffer
		require.NoError(t, formatSharedDirInfo(&infoBuf, items[0], false))
		assert.Contains(t, infoBuf.String(), "Name:         gocache")
		assert.Contains(t, infoBuf.String(), "Kind:         volume")
		assert.Contains(t, infoBuf.String(), "Mount:        /scion-volumes/gocache")
		assert.NotContains(t, infoBuf.String(), "Host path:")
		assert.Contains(t, infoBuf.String(), "Provisioned:  yes")
	})
}

func TestReadMountReadOnlyMap(t *testing.T) {
	tmp := t.TempDir()
	p := filepath.Join(tmp, "mounts")
	content := "" +
		"/dev/root /scion-volumes/gocache ext4 rw,relatime 0 0\n" +
		"/dev/root /scion-volumes/my\\040ro ext4 ro,nosuid 0 0\n" +
		"malformed line\n"
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))

	m := readMountReadOnlyMap(p)
	assert.False(t, m["/scion-volumes/gocache"])
	assert.True(t, m["/scion-volumes/my ro"])
	assert.Nil(t, readMountReadOnlyMap(filepath.Join(tmp, "does-not-exist")))
}
