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

package runtime

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// assertNoDuplicatePodClaims is a pod-spec invariant guard:
//  1. No two pod.Spec.Volumes entries may reference the same PVC ClaimName
//     (kubelet keys in-tree NFS volumes by <podUID>-<PV name> and hangs in
//     ContainerCreating if two volumes point to the same PVC).
//  2. No two inline NFS volumes may reference the same (Server, Path).
//  3. Every VolumeMount across init and main containers must reference a
//     volume declared in pod.Spec.Volumes.
func assertNoDuplicatePodClaims(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	require.NotNil(t, pod)

	volNames := make(map[string]bool, len(pod.Spec.Volumes))
	seenClaims := make(map[string]string)
	seenInlineNFS := make(map[string]string)

	for _, v := range pod.Spec.Volumes {
		assert.False(t, volNames[v.Name], "duplicate pod volume name %q", v.Name)
		volNames[v.Name] = true

		if v.PersistentVolumeClaim != nil {
			claim := v.PersistentVolumeClaim.ClaimName
			if prev, dup := seenClaims[claim]; dup {
				t.Errorf("duplicate PVC claim %q in pod.Spec.Volumes: both %q and %q reference it", claim, prev, v.Name)
			}
			seenClaims[claim] = v.Name
		}
		if v.NFS != nil {
			key := v.NFS.Server + ":" + v.NFS.Path
			if prev, dup := seenInlineNFS[key]; dup {
				t.Errorf("duplicate inline NFS volume %q in pod.Spec.Volumes: both %q and %q reference it", key, prev, v.Name)
			}
			seenInlineNFS[key] = v.Name
		}
	}

	checkMounts := func(kind string, containers []corev1.Container) {
		for _, c := range containers {
			for _, m := range c.VolumeMounts {
				assert.True(t, volNames[m.Name], "%s container %q mounts %q at %q, which is not in pod.Spec.Volumes", kind, c.Name, m.Name, m.MountPath)
			}
		}
	}
	checkMounts("init", pod.Spec.InitContainers)
	checkMounts("main", pod.Spec.Containers)
}

func findVolumeMountByPath(container *corev1.Container, mountPath string) *corev1.VolumeMount {
	for i := range container.VolumeMounts {
		if container.VolumeMounts[i].MountPath == mountPath {
			return &container.VolumeMounts[i]
		}
	}
	return nil
}

func countClaimVolumes(pod *corev1.Pod, claimName string) int {
	n := 0
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claimName {
			n++
		}
	}
	return n
}

func TestBuildPod_NoDuplicatePVC_WorkspaceAndSharedDirs(t *testing.T) {
	rt := newNFSTestK8sRuntime()
	cfg := RunConfig{
		Name:                 "agent-shared",
		Image:                "test:latest",
		UnixUsername:         "scion",
		WorkspaceBackendName: "nfs",
		NFSPVClaimName:       "scion-workspaces",
		NFSSubPathRoot:       "projects",
		NFSSubPath:           "projects/proj-123/workspace",
		ProjectID:            "proj-123",
		Labels:               map[string]string{"scion.project": "myproj"},
		SharedDirs: []api.SharedDir{
			{Name: "ro-first", ReadOnly: true},
			{Name: "rw-second"},
			{Name: "nested-ro", ReadOnly: true, InWorkspace: true},
		},
		SharedDirStorage: sharedDirsOnClaim("nfs", "scion-workspaces", "projects/proj-123", "ro-first", "rw-second", "nested-ro"),
	}

	pod, err := rt.buildPod("default", cfg)
	require.NoError(t, err)
	assertNoDuplicatePodClaims(t, pod)

	assert.Equal(t, 1, countClaimVolumes(pod, "scion-workspaces"))
	wsVol := findVolume(pod, nfsVolWorkspace)
	require.NotNil(t, wsVol)
	require.NotNil(t, wsVol.PersistentVolumeClaim)
	assert.False(t, wsVol.PersistentVolumeClaim.ReadOnly, "shared claim volume source must remain writable; ReadOnly belongs on VolumeMount")

	// Main container mounts: workspace RW + three shared dirs with distinct SubPaths and ReadOnly flags.
	main := &pod.Spec.Containers[0]
	wsMount := findVolumeMountByPath(main, "/workspace")
	require.NotNil(t, wsMount)
	assert.Equal(t, nfsVolWorkspace, wsMount.Name)
	assert.Equal(t, "projects/proj-123/workspace", wsMount.SubPath)
	assert.False(t, wsMount.ReadOnly)

	for _, want := range []struct {
		path     string
		subPath  string
		readOnly bool
	}{
		{"/scion-volumes/ro-first", "projects/proj-123/shared-dirs/ro-first", true},
		{"/scion-volumes/rw-second", "projects/proj-123/shared-dirs/rw-second", false},
		{"/workspace/.scion-volumes/nested-ro", "projects/proj-123/shared-dirs/nested-ro", true},
	} {
		m := findVolumeMountByPath(main, want.path)
		require.NotNil(t, m, want.path)
		assert.Equal(t, nfsVolWorkspace, m.Name, want.path)
		assert.Equal(t, want.subPath, m.SubPath, want.path)
		assert.Equal(t, want.readOnly, m.ReadOnly, want.path)
	}

	// Init container mounts also point to "workspace" with the matching SubPaths.
	require.Len(t, pod.Spec.InitContainers, 1)
	initC := &pod.Spec.InitContainers[0]
	for _, want := range []struct {
		path    string
		subPath string
	}{
		{"/scion-volumes/ro-first", "projects/proj-123/shared-dirs/ro-first"},
		{"/scion-volumes/rw-second", "projects/proj-123/shared-dirs/rw-second"},
		{"/workspace/.scion-volumes/nested-ro", "projects/proj-123/shared-dirs/nested-ro"},
	} {
		m := findVolumeMountByPath(initC, want.path)
		require.NotNil(t, m, "init "+want.path)
		assert.Equal(t, nfsVolWorkspace, m.Name, "init "+want.path)
		assert.Equal(t, want.subPath, m.SubPath, "init "+want.path)
		assert.False(t, m.ReadOnly, "init container must mount shared dirs writable to provision")
	}
}

func TestBuildPod_NoDuplicatePVC_PostMigrationClonePerAgentWithOrigWorkspace(t *testing.T) {
	rt := newNFSTestK8sRuntime()
	cfg := nfsAgentDirConfig("agent-migrated")
	cfg.SharedDirs = []api.SharedDir{
		{Name: "orig-workspace"},
		{Name: "scratchpad", ReadOnly: true},
	}
	cfg.SharedDirStorage = sharedDirsOnClaim("nfs", cfg.NFSPVClaimName, "projects/proj-123", "orig-workspace", "scratchpad")

	pod, err := rt.buildPod("default", cfg)
	require.NoError(t, err)
	assertNoDuplicatePodClaims(t, pod)

	assert.Equal(t, 1, countClaimVolumes(pod, cfg.NFSPVClaimName))

	main := &pod.Spec.Containers[0]
	wsMount := findVolumeMountByPath(main, "/workspace")
	require.NotNil(t, wsMount)
	assert.Equal(t, nfsVolWorkspace, wsMount.Name)
	assert.Equal(t, "projects/proj-123/agents/agent-1/workspace", wsMount.SubPath)
	assert.False(t, wsMount.ReadOnly)

	origMount := findVolumeMountByPath(main, "/scion-volumes/orig-workspace")
	require.NotNil(t, origMount)
	assert.Equal(t, nfsVolWorkspace, origMount.Name)
	assert.Equal(t, "projects/proj-123/shared-dirs/orig-workspace", origMount.SubPath)
	assert.False(t, origMount.ReadOnly)

	scratchMount := findVolumeMountByPath(main, "/scion-volumes/scratchpad")
	require.NotNil(t, scratchMount)
	assert.Equal(t, nfsVolWorkspace, scratchMount.Name)
	assert.Equal(t, "projects/proj-123/shared-dirs/scratchpad", scratchMount.SubPath)
	assert.True(t, scratchMount.ReadOnly)

	require.Len(t, pod.Spec.InitContainers, 1)
	initOrig := findVolumeMountByPath(&pod.Spec.InitContainers[0], "/scion-volumes/orig-workspace")
	require.NotNil(t, initOrig)
	assert.Equal(t, nfsVolWorkspace, initOrig.Name)
	assert.Equal(t, "projects/proj-123/shared-dirs/orig-workspace", initOrig.SubPath)
}

func TestBuildPod_NoDuplicatePVC_WorktreeAndGitAdminWithSharedDirs(t *testing.T) {
	rt := newNFSTestK8sRuntime()
	cfg := RunConfig{
		Name:                 "agent-wt",
		Image:                "test:latest",
		UnixUsername:         "scion",
		WorkspaceBackendName: "nfs",
		NFSPVClaimName:       "scion-workspaces",
		NFSSubPathRoot:       "projects",
		NFSSubPath:           "projects/proj-123/workspace",
		ProjectID:            "proj-123",
		NFSWorktreeName:      "agent-wt",
		GitCloneForInit:      &api.GitCloneConfig{URL: "https://example.com/repo.git", Branch: "main"},
		Labels:               map[string]string{"scion.project": "myproj"},
		SharedDirs: []api.SharedDir{
			{Name: "cache", ReadOnly: true},
			{Name: "artifacts"},
		},
		SharedDirStorage: sharedDirsOnClaim("nfs", "scion-workspaces", "projects/proj-123", "cache", "artifacts"),
	}

	pod, err := rt.buildPod("default", cfg)
	require.NoError(t, err)
	assertNoDuplicatePodClaims(t, pod)

	assert.Equal(t, 1, countClaimVolumes(pod, "scion-workspaces"))
	wsVol := findVolume(pod, nfsVolWorkspace)
	require.NotNil(t, wsVol)
	assert.False(t, wsVol.PersistentVolumeClaim.ReadOnly)

	main := &pod.Spec.Containers[0]
	gitMount := findVolumeMountByPath(main, "/repo-root/.git")
	require.NotNil(t, gitMount)
	assert.Equal(t, nfsVolWorkspace, gitMount.Name)

	wtMount := findVolumeMountByPath(main, NFSWorktreeContainerPath("agent-wt"))
	require.NotNil(t, wtMount)
	assert.Equal(t, nfsVolWorkspace, wtMount.Name)

	cacheMount := findVolumeMountByPath(main, "/scion-volumes/cache")
	require.NotNil(t, cacheMount)
	assert.Equal(t, nfsVolWorkspace, cacheMount.Name)
	assert.Equal(t, "projects/proj-123/shared-dirs/cache", cacheMount.SubPath)
	assert.True(t, cacheMount.ReadOnly)

	artMount := findVolumeMountByPath(main, "/scion-volumes/artifacts")
	require.NotNil(t, artMount)
	assert.Equal(t, nfsVolWorkspace, artMount.Name)
	assert.Equal(t, "projects/proj-123/shared-dirs/artifacts", artMount.SubPath)
	assert.False(t, artMount.ReadOnly)
}

func TestBuildPod_NoDuplicatePVC_DistinctWorkspaceAndSharedDirClaims(t *testing.T) {
	rt := newNFSTestK8sRuntime()
	cfg := RunConfig{
		Name:                 "agent-split-claims",
		Image:                "test:latest",
		UnixUsername:         "scion",
		WorkspaceBackendName: "nfs",
		NFSPVClaimName:       "scion-workspaces",
		NFSSubPathRoot:       "projects",
		NFSSubPath:           "projects/proj-123/workspace",
		ProjectID:            "proj-123",
		Labels:               map[string]string{"scion.project": "myproj"},
		SharedDirs: []api.SharedDir{
			{Name: "ro-dir", ReadOnly: true},
			{Name: "rw-dir"},
		},
		SharedDirStorage: sharedDirsOnClaim("nfs", "scion-shared", "projects/proj-123", "ro-dir", "rw-dir"),
	}

	pod, err := rt.buildPod("default", cfg)
	require.NoError(t, err)
	assertNoDuplicatePodClaims(t, pod)

	// Distinct claims keep two separate volumes, and both shared dirs share
	// the single volume for scion-shared.
	assert.Equal(t, 1, countClaimVolumes(pod, "scion-workspaces"))
	assert.Equal(t, 1, countClaimVolumes(pod, "scion-shared"))

	wsVol := findVolume(pod, nfsVolWorkspace)
	require.NotNil(t, wsVol)
	assert.Equal(t, "scion-workspaces", wsVol.PersistentVolumeClaim.ClaimName)

	sdVol := findVolume(pod, "shared-dir-0")
	require.NotNil(t, sdVol)
	assert.Equal(t, "scion-shared", sdVol.PersistentVolumeClaim.ClaimName)
	assert.False(t, sdVol.PersistentVolumeClaim.ReadOnly, "shared-dir claim volume source must be writable even when first dir is read-only")
	assert.Nil(t, findVolume(pod, "shared-dir-1"), "second shared dir on the same claim must reuse shared-dir-0")

	main := &pod.Spec.Containers[0]
	roMount := findVolumeMountByPath(main, "/scion-volumes/ro-dir")
	require.NotNil(t, roMount)
	assert.Equal(t, "shared-dir-0", roMount.Name)
	assert.Equal(t, "projects/proj-123/shared-dirs/ro-dir", roMount.SubPath)
	assert.True(t, roMount.ReadOnly)

	rwMount := findVolumeMountByPath(main, "/scion-volumes/rw-dir")
	require.NotNil(t, rwMount)
	assert.Equal(t, "shared-dir-0", rwMount.Name)
	assert.Equal(t, "projects/proj-123/shared-dirs/rw-dir", rwMount.SubPath)
	assert.False(t, rwMount.ReadOnly)
}

func TestBuildPod_InlineNFS_SameServerPathDeduplicates(t *testing.T) {
	rt := newNFSTestK8sRuntime()
	cfg := RunConfig{
		Name:                 "agent-inline-dedup",
		Image:                "test:latest",
		UnixUsername:         "scion",
		WorkspaceBackendName: "nfs",
		NFSShareServer:       inlineTestServer,
		NFSShareExport:       inlineTestExport,
		NFSSubPathRoot:       "projects",
		NFSSubPath:           "projects/proj-123/workspace",
		ProjectID:            "proj-123",
		Labels:               map[string]string{"scion.project": "myproj"},
		SharedDirs: []api.SharedDir{
			{Name: "notes", ReadOnly: true},
			{Name: "notes", InWorkspace: true},
		},
		SharedDirStorage: &SharedDirRealization{
			Backend:     "nfs",
			ProjectID:   "proj-123",
			Server:      inlineTestServer,
			Export:      inlineTestExport,
			SubPathRoot: "projects",
			SubPaths: map[string]string{
				"notes": "projects/proj-123/shared-dirs/notes",
			},
		},
	}

	pod, err := rt.buildPod("default", cfg)
	require.NoError(t, err)
	assertNoDuplicatePodClaims(t, pod)

	sdVol := findVolume(pod, "shared-dir-0")
	require.NotNil(t, sdVol)
	require.NotNil(t, sdVol.NFS)
	assert.False(t, sdVol.NFS.ReadOnly, "reused inline volume must be writable when a second mount is read-write")
	assert.Nil(t, findVolume(pod, "shared-dir-1"))

	main := &pod.Spec.Containers[0]
	aMount := findVolumeMountByPath(main, "/scion-volumes/notes")
	require.NotNil(t, aMount)
	assert.Equal(t, "shared-dir-0", aMount.Name)
	assert.True(t, aMount.ReadOnly)

	bMount := findVolumeMountByPath(main, "/workspace/.scion-volumes/notes")
	require.NotNil(t, bMount)
	assert.Equal(t, "shared-dir-0", bMount.Name)
	assert.False(t, bMount.ReadOnly)
}
