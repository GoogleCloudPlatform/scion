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
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
)

// TestKubernetesBuildPod_AC10_M2AndUnsupported verifies AC-10 for Kubernetes:
//   - k8s + NFS (PVC claim and inline NFS) mounts the M2 snapshot tree read-only
//     at /scion-volumes/<mountName> by subPath (or inline NFS server path).
//   - k8s on the local backend refuses with typed LaunchCodeAppMountUnsupported,
//     naming runtime and backend.
func TestKubernetesBuildPod_AC10_M2AndUnsupported(t *testing.T) {
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	appSnap := &api.AppSnapshotMount{
		Name:       "my-app",
		Version:    "1.0.0",
		Commit:     "deadbeef",
		MountName:  "my-app",
		Digest:     digest,
		PathOnPATH: true,
	}

	rt := &KubernetesRuntime{
		DefaultNamespace: "default",
	}

	t.Run("k8s NFS PVC subPath mount RO", func(t *testing.T) {
		cfg := RunConfig{
			Name:        "agent-1",
			Image:       "scion-agent:latest",
			AppSnapshot: appSnap,
			AppSnapshotStorage: &SharedDirRealization{
				Backend:     string(projectfs.BackendNFS),
				PVClaimName: "scion-nfs-pvc",
				SubPathRoot: "projects",
			},
		}
		pod, err := rt.buildPod("default", cfg)
		if err != nil {
			t.Fatalf("buildPod(k8s+NFS PVC): %v", err)
		}
		var foundVol bool
		for _, v := range pod.Spec.Volumes {
			if v.Name == "app-snapshot" {
				foundVol = true
				if v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "scion-nfs-pvc" {
					t.Fatalf("unexpected PVC volume: %+v", v)
				}
			}
		}
		if !foundVol {
			t.Fatal("app-snapshot volume not added to pod")
		}
		wantSubPath := "projects/apps/sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		var foundMount bool
		for _, vm := range pod.Spec.Containers[0].VolumeMounts {
			if vm.Name == "app-snapshot" {
				foundMount = true
				if vm.MountPath != "/scion-volumes/my-app" || vm.SubPath != wantSubPath || !vm.ReadOnly {
					t.Fatalf("unexpected volume mount: %+v (want subPath=%s)", vm, wantSubPath)
				}
			}
		}
		if !foundMount {
			t.Fatal("app-snapshot volume mount not added to container")
		}
	})

	t.Run("k8s NFS PVC reuses shared claim volume with workspace", func(t *testing.T) {
		cfg := RunConfig{
			Name:                 "agent-1b",
			Image:                "scion-agent:latest",
			ProjectID:            "proj-1",
			WorkspaceBackendName: string(projectfs.BackendNFS),
			NFSPVClaimName:       "scion-nfs-pvc",
			NFSSubPathRoot:       "projects",
			NFSSubPath:           "projects/proj-1/workspace",
			AppSnapshot:          appSnap,
			AppSnapshotStorage: &SharedDirRealization{
				Backend:     string(projectfs.BackendNFS),
				PVClaimName: "scion-nfs-pvc",
				SubPathRoot: "projects",
			},
		}
		pod, err := rt.buildPod("default", cfg)
		if err != nil {
			t.Fatalf("buildPod(k8s+shared PVC): %v", err)
		}
		var pvcCount int
		var claimVolName string
		for _, v := range pod.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "scion-nfs-pvc" {
				pvcCount++
				claimVolName = v.Name
			}
		}
		if pvcCount != 1 {
			t.Fatalf("expected 1 pod volume for claim scion-nfs-pvc, got %d (%+v)", pvcCount, pod.Spec.Volumes)
		}
		wantSubPath := "projects/apps/sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		var foundMount bool
		for _, vm := range pod.Spec.Containers[0].VolumeMounts {
			if vm.MountPath == "/scion-volumes/my-app" {
				foundMount = true
				if vm.Name != claimVolName || vm.SubPath != wantSubPath || !vm.ReadOnly {
					t.Fatalf("unexpected app volume mount: %+v (want name=%s subPath=%s ro=true)", vm, claimVolName, wantSubPath)
				}
			}
		}
		if !foundMount {
			t.Fatal("app-snapshot volume mount not added to container")
		}
	})

	t.Run("k8s inline NFS mount RO", func(t *testing.T) {
		cfg := RunConfig{
			Name:        "agent-2",
			Image:       "scion-agent:latest",
			AppSnapshot: appSnap,
			AppSnapshotStorage: &SharedDirRealization{
				Backend:     string(projectfs.BackendNFS),
				Server:      "10.0.0.5",
				Export:      "/exports/scion",
				SubPathRoot: "projects",
			},
		}
		pod, err := rt.buildPod("default", cfg)
		if err != nil {
			t.Fatalf("buildPod(k8s+inline NFS): %v", err)
		}
		wantServerPath := "/exports/scion/projects/apps/sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		var foundVol bool
		for _, v := range pod.Spec.Volumes {
			if v.Name == "app-snapshot" {
				foundVol = true
				if v.NFS == nil || v.NFS.Server != "10.0.0.5" || v.NFS.Path != wantServerPath || !v.NFS.ReadOnly {
					t.Fatalf("unexpected inline NFS volume: %+v", v)
				}
			}
		}
		if !foundVol {
			t.Fatal("app-snapshot inline NFS volume not added to pod")
		}
	})

	t.Run("k8s local backend refuses with app_mount_unsupported", func(t *testing.T) {
		cfg := RunConfig{
			Name:        "agent-3",
			Image:       "scion-agent:latest",
			AppSnapshot: appSnap,
			// Nil AppSnapshotStorage / SharedDirStorage represents local backend.
		}
		_, err := rt.buildPod("default", cfg)
		var lf *LaunchFailure
		if !errors.As(err, &lf) || lf.Code != api.LaunchCodeAppMountUnsupported {
			t.Fatalf("expected LaunchFailure(%s), got %v", api.LaunchCodeAppMountUnsupported, err)
		}
		if !strings.Contains(lf.Err.Error(), "kubernetes") || !strings.Contains(lf.Err.Error(), "local") {
			t.Fatalf("expected error to name runtime and backend, got %q", lf.Err.Error())
		}
	})
}

// TestCloudRunAppSnapshotVolume_AC10_NFSAndUnsupported verifies AC-10 for
// Cloud Run: NFS mounts read-only; without NFS refuses with app_mount_unsupported.
func TestCloudRunAppSnapshotVolume_AC10_NFSAndUnsupported(t *testing.T) {
	digest := "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	appSnap := &api.AppSnapshotMount{
		Name:       "cr-app",
		MountName:  "cr-app",
		Digest:     digest,
		PathOnPATH: true,
	}

	rt := &CloudRunRuntime{
		config: &config.CloudRunConfig{
			NFSServer: "10.1.2.3",
			NFSExport: "/srv/nfs",
		},
	}

	t.Run("Cloud Run with NFS mounts RO", func(t *testing.T) {
		cfg := RunConfig{
			Name:        "cr-agent-1",
			AppSnapshot: appSnap,
			AppSnapshotStorage: &SharedDirRealization{
				Backend:     string(projectfs.BackendNFS),
				Server:      "10.1.2.3",
				Export:      "/srv/nfs",
				SubPathRoot: "projects",
			},
		}
		vol, mount, err := rt.cloudRunAppSnapshotVolume(cfg)
		if err != nil {
			t.Fatalf("cloudRunAppSnapshotVolume(NFS): %v", err)
		}
		nfs := vol.GetNfs()
		wantPath := "/srv/nfs/projects/apps/sha256-fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		if nfs == nil || nfs.Server != "10.1.2.3" || nfs.Path != wantPath || !nfs.ReadOnly {
			t.Fatalf("unexpected Cloud Run NFS volume: %+v", nfs)
		}
		if mount.MountPath != "/scion-volumes/cr-app" {
			t.Fatalf("mount path = %q, want /scion-volumes/cr-app", mount.MountPath)
		}
	})

	t.Run("Cloud Run without NFS refuses with app_mount_unsupported", func(t *testing.T) {
		noNFSRT := &CloudRunRuntime{config: &config.CloudRunConfig{}}
		cfg := RunConfig{
			Name:        "cr-agent-2",
			AppSnapshot: appSnap,
			AppSnapshotStorage: &SharedDirRealization{
				Backend: string(projectfs.BackendLocal),
			},
		}
		_, _, err := noNFSRT.cloudRunAppSnapshotVolume(cfg)
		var lf *LaunchFailure
		if !errors.As(err, &lf) || lf.Code != api.LaunchCodeAppMountUnsupported {
			t.Fatalf("expected LaunchFailure(%s), got %v", api.LaunchCodeAppMountUnsupported, err)
		}
		if !strings.Contains(lf.Err.Error(), "cloudrun") || !strings.Contains(lf.Err.Error(), "local") {
			t.Fatalf("expected error to name runtime and backend, got %q", lf.Err.Error())
		}
	})
}
