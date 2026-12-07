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
	"fmt"
	"path"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// ResolveAppSnapshotMount validates that appSnap.MountName does not collide
// with any shared directory, builds the immutable read-only M1 VolumeMount at
// /scion-volumes/<mountName>, and returns the platform-set SCION_APP_* and
// SCION_APPEND_PATH environment variables (ptone/scion#11027, design §4.5).
func ResolveAppSnapshotMount(
	appSnap *api.AppSnapshotMount,
	snapshotHostDir string,
	sharedDirs []api.SharedDir,
	containerWorkspace string,
) (api.VolumeMount, map[string]string, error) {
	vol, _, env, err := ResolveAppSnapshotForRuntime(
		appSnap,
		snapshotHostDir,
		sharedDirs,
		projectfs.Layout{Backend: projectfs.BackendLocal},
		"docker",
		containerWorkspace,
	)
	if err != nil {
		return api.VolumeMount{}, nil, err
	}
	if vol == nil {
		return api.VolumeMount{}, env, nil
	}
	return *vol, env, nil
}

// ResolveAppSnapshotForRuntime chooses the application snapshot realization
// mode from the runtime and shared-dir storage backend (design §4.5):
//
//   - Mode M1 (Docker, Podman, Apple Container; any backend): returns a
//     read-only bind VolumeMount pointing at snapshotHostDir.
//   - Mode M2 (Kubernetes on nfs/gke-shared-volume/cloudrun-volume; Cloud Run
//     on nfs): returns a SharedDirRealization describing the shared backend so
//     the runtime mounts [<subPathRoot>/]apps/sha256-<hex> read-only.
//   - Unsupported (k8s-local, Cloud Run without NFS, other runtimes): refuses
//     start with typed LaunchCodeAppMountUnsupported naming runtime & backend.
func ResolveAppSnapshotForRuntime(
	appSnap *api.AppSnapshotMount,
	snapshotHostDir string,
	sharedDirs []api.SharedDir,
	sdLayout projectfs.Layout,
	runtimeName string,
	containerWorkspace string,
) (*api.VolumeMount, *runtime.SharedDirRealization, map[string]string, error) {
	if appSnap == nil {
		return nil, nil, nil, nil
	}
	if appSnap.MountName == "" {
		return nil, nil, nil, &runtime.LaunchFailure{
			Code: api.LaunchCodeContainerConfig,
			Step: api.LaunchStepLaunching,
			Err:  fmt.Errorf("app snapshot mountName is empty"),
		}
	}
	// AC-9: Broker-side mount-name collision guard (covers shared dirs configured
	// outside the Hub).
	for _, sd := range sharedDirs {
		if sd.Name == appSnap.MountName {
			return nil, nil, nil, &runtime.LaunchFailure{
				Code: api.LaunchCodeAppMountNameConflict,
				Step: api.LaunchStepLaunching,
				Err:  fmt.Errorf("application mountName %q collides with shared directory %q", appSnap.MountName, sd.Name),
			}
		}
	}

	// Target is always /scion-volumes/<mountName> (never inWorkspace).
	target := projectfs.SharedDirTarget(appSnap.MountName, false, containerWorkspace)
	env := map[string]string{
		"SCION_APP_DIR":    target,
		"SCION_APP_NAME":   appSnap.Name,
		"SCION_APP_DIGEST": appSnap.Digest,
	}
	if appSnap.Version != "" {
		env["SCION_APP_VERSION"] = appSnap.Version
	}
	if appSnap.Commit != "" {
		env["SCION_APP_COMMIT"] = appSnap.Commit
	}
	if appSnap.PathOnPATH {
		env["SCION_APPEND_PATH"] = path.Join(target, "bin")
	}

	backendName := string(sdLayout.Backend)
	if backendName == "" {
		backendName = string(projectfs.BackendLocal)
	}

	switch {
	case isLocalContainerRuntime(runtimeName):
		// Mode M1: broker-local cache bind mount (works on any backend).
		if snapshotHostDir == "" {
			return nil, nil, nil, &runtime.LaunchFailure{
				Code: api.LaunchCodeAppMountUnsupported,
				Step: api.LaunchStepLaunching,
				Err:  fmt.Errorf("application snapshot %s has no materialized host directory on runtime %q (backend %q)", appSnap.Digest, runtimeName, backendName),
			}
		}
		vol := &api.VolumeMount{
			Source:   snapshotHostDir,
			Target:   target,
			ReadOnly: true,
		}
		return vol, nil, env, nil

	case isKubernetesRuntime(runtimeName):
		// Mode M2: k8s requires a shared backend (nfs, gke-shared-volume, cloudrun-volume).
		if !sdLayout.Backend.Shared() {
			return nil, nil, nil, &runtime.LaunchFailure{
				Code: api.LaunchCodeAppMountUnsupported,
				Step: api.LaunchStepLaunching,
				Err:  fmt.Errorf("application snapshot mount unsupported on runtime %q with storage backend %q", runtimeName, backendName),
			}
		}
		realization := &runtime.SharedDirRealization{
			Backend:     string(sdLayout.Backend),
			PVClaimName: sdLayout.Share.PVName,
			Server:      sdLayout.Share.Server,
			Export:      sdLayout.Share.Export,
			SubPathRoot: sdLayout.SubPathRoot,
		}
		return nil, realization, env, nil

	case isCloudRunRuntime(runtimeName):
		// Mode M2: Cloud Run requires an NFS backend.
		if sdLayout.Backend != projectfs.BackendNFS {
			return nil, nil, nil, &runtime.LaunchFailure{
				Code: api.LaunchCodeAppMountUnsupported,
				Step: api.LaunchStepLaunching,
				Err:  fmt.Errorf("application snapshot mount unsupported on runtime %q with storage backend %q", runtimeName, backendName),
			}
		}
		realization := &runtime.SharedDirRealization{
			Backend:     string(sdLayout.Backend),
			PVClaimName: sdLayout.Share.PVName,
			Server:      sdLayout.Share.Server,
			Export:      sdLayout.Share.Export,
			SubPathRoot: sdLayout.SubPathRoot,
		}
		return nil, realization, env, nil

	default:
		if snapshotHostDir != "" && runtimeName != "cloudrun-sandbox" {
			vol := &api.VolumeMount{
				Source:   snapshotHostDir,
				Target:   target,
				ReadOnly: true,
			}
			return vol, nil, env, nil
		}
		return nil, nil, nil, &runtime.LaunchFailure{
			Code: api.LaunchCodeAppMountUnsupported,
			Step: api.LaunchStepLaunching,
			Err:  fmt.Errorf("application snapshot mount unsupported on runtime %q with storage backend %q", runtimeName, backendName),
		}
	}
}
