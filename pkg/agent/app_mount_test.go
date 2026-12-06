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
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func TestResolveAppSnapshotMount(t *testing.T) {
	appSnap := &api.AppSnapshotMount{
		Name:       "hello-app",
		Version:    "1.0.0",
		Commit:     "deadbeef",
		MountName:  "hello-app",
		Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PathOnPATH: true,
	}

	vol, env, err := ResolveAppSnapshotMount(appSnap, "/tmp/cache/apps/snapshots/sha256:0123", []api.SharedDir{{Name: "scratchpad"}}, "/workspace")
	if err != nil {
		t.Fatalf("ResolveAppSnapshotMount: %v", err)
	}
	if !vol.ReadOnly {
		t.Fatal("app snapshot volume MUST be ReadOnly")
	}
	if vol.Target != "/scion-volumes/hello-app" {
		t.Fatalf("vol.Target = %q, want /scion-volumes/hello-app", vol.Target)
	}
	if env["SCION_APP_DIR"] != "/scion-volumes/hello-app" {
		t.Fatalf("SCION_APP_DIR = %q", env["SCION_APP_DIR"])
	}
	if env["SCION_APPEND_PATH"] != "/scion-volumes/hello-app/bin" {
		t.Fatalf("SCION_APPEND_PATH = %q", env["SCION_APPEND_PATH"])
	}
	if env["SCION_APP_NAME"] != "hello-app" || env["SCION_APP_VERSION"] != "1.0.0" || env["SCION_APP_COMMIT"] != "deadbeef" || env["SCION_APP_DIGEST"] != appSnap.Digest {
		t.Fatalf("unexpected SCION_APP_* env: %+v", env)
	}

	// AC-9: Collision with shared dir returns typed app_mount_name_conflict.
	_, _, err = ResolveAppSnapshotMount(appSnap, "/tmp/cache/apps/snapshots/sha256:0123", []api.SharedDir{{Name: "hello-app"}}, "/workspace")
	var lf *runtime.LaunchFailure
	if !errors.As(err, &lf) || lf.Code != api.LaunchCodeAppMountNameConflict {
		t.Fatalf("expected LaunchFailure(%s), got %v", api.LaunchCodeAppMountNameConflict, err)
	}
}

func TestResolveAppSnapshotForRuntime_AC10_M2AndUnsupported(t *testing.T) {
	appSnap := &api.AppSnapshotMount{
		Name:       "hello-app",
		Version:    "1.0.0",
		Commit:     "deadbeef",
		MountName:  "hello-app",
		Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PathOnPATH: true,
	}

	t.Run("k8s with NFS returns M2 SharedDirRealization", func(t *testing.T) {
		layout := projectfs.Layout{
			Backend:     projectfs.BackendNFS,
			SubPathRoot: "projects",
			Share:       projectfs.Share{PVName: "nfs-pvc", Server: "10.0.0.1", Export: "/export"},
		}
		vol, storage, env, err := ResolveAppSnapshotForRuntime(appSnap, "", nil, layout, "kubernetes", "/workspace")
		if err != nil {
			t.Fatalf("ResolveAppSnapshotForRuntime(k8s+nfs): %v", err)
		}
		if vol != nil {
			t.Fatalf("expected nil bind VolumeMount for M2, got %+v", vol)
		}
		if storage == nil || storage.Backend != "nfs" || storage.PVClaimName != "nfs-pvc" {
			t.Fatalf("unexpected M2 SharedDirRealization: %+v", storage)
		}
		if env["SCION_APP_DIR"] != "/scion-volumes/hello-app" || env["SCION_APPEND_PATH"] != "/scion-volumes/hello-app/bin" {
			t.Fatalf("unexpected env: %+v", env)
		}
	})

	t.Run("k8s on local backend refuses with app_mount_unsupported", func(t *testing.T) {
		layout := projectfs.Layout{Backend: projectfs.BackendLocal}
		_, _, _, err := ResolveAppSnapshotForRuntime(appSnap, "", nil, layout, "kubernetes", "/workspace")
		var lf *runtime.LaunchFailure
		if !errors.As(err, &lf) || lf.Code != api.LaunchCodeAppMountUnsupported {
			t.Fatalf("expected LaunchFailure(%s), got %v", api.LaunchCodeAppMountUnsupported, err)
		}
		if !strings.Contains(lf.Err.Error(), "kubernetes") || !strings.Contains(lf.Err.Error(), "local") {
			t.Fatalf("error should name runtime and backend, got %q", lf.Err.Error())
		}
	})

	t.Run("cloudrun with NFS returns M2 SharedDirRealization", func(t *testing.T) {
		layout := projectfs.Layout{
			Backend:     projectfs.BackendNFS,
			SubPathRoot: "projects",
			Share:       projectfs.Share{Server: "10.0.0.2", Export: "/srv/nfs"},
		}
		_, storage, _, err := ResolveAppSnapshotForRuntime(appSnap, "", nil, layout, "cloudrun", "/workspace")
		if err != nil {
			t.Fatalf("ResolveAppSnapshotForRuntime(cloudrun+nfs): %v", err)
		}
		if storage == nil || storage.Backend != "nfs" || storage.Server != "10.0.0.2" {
			t.Fatalf("unexpected Cloud Run M2 storage: %+v", storage)
		}
	})

	t.Run("cloudrun without NFS refuses with app_mount_unsupported", func(t *testing.T) {
		layout := projectfs.Layout{Backend: projectfs.BackendLocal}
		_, _, _, err := ResolveAppSnapshotForRuntime(appSnap, "", nil, layout, "cloudrun", "/workspace")
		var lf *runtime.LaunchFailure
		if !errors.As(err, &lf) || lf.Code != api.LaunchCodeAppMountUnsupported {
			t.Fatalf("expected LaunchFailure(%s), got %v", api.LaunchCodeAppMountUnsupported, err)
		}
		if !strings.Contains(lf.Err.Error(), "cloudrun") || !strings.Contains(lf.Err.Error(), "local") {
			t.Fatalf("error should name runtime and backend, got %q", lf.Err.Error())
		}
	})
}
