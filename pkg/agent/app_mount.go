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
// with any shared directory, builds the immutable read-only VolumeMount at
// /scion-volumes/<mountName>, and returns the platform-set SCION_APP_* and
// SCION_APPEND_PATH environment variables (ptone/scion#11027, design §4.5).
func ResolveAppSnapshotMount(
	appSnap *api.AppSnapshotMount,
	snapshotHostDir string,
	sharedDirs []api.SharedDir,
	containerWorkspace string,
) (api.VolumeMount, map[string]string, error) {
	if appSnap == nil {
		return api.VolumeMount{}, nil, nil
	}
	if appSnap.MountName == "" {
		return api.VolumeMount{}, nil, &runtime.LaunchFailure{
			Code: api.LaunchCodeContainerConfig,
			Step: api.LaunchStepLaunching,
			Err:  fmt.Errorf("app snapshot mountName is empty"),
		}
	}
	// AC-9: Broker-side mount-name collision guard (covers shared dirs configured
	// outside the Hub).
	for _, sd := range sharedDirs {
		if sd.Name == appSnap.MountName {
			return api.VolumeMount{}, nil, &runtime.LaunchFailure{
				Code: api.LaunchCodeAppMountNameConflict,
				Step: api.LaunchStepLaunching,
				Err:  fmt.Errorf("application mountName %q collides with shared directory %q", appSnap.MountName, sd.Name),
			}
		}
	}
	if snapshotHostDir == "" {
		return api.VolumeMount{}, nil, &runtime.LaunchFailure{
			Code: api.LaunchCodeAppMountUnsupported,
			Step: api.LaunchStepLaunching,
			Err:  fmt.Errorf("application snapshot %s has no materialized host directory", appSnap.Digest),
		}
	}

	// Target is always /scion-volumes/<mountName> (never inWorkspace).
	target := projectfs.SharedDirTarget(appSnap.MountName, false, containerWorkspace)
	vol := api.VolumeMount{
		Source:   snapshotHostDir,
		Target:   target,
		ReadOnly: true,
	}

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

	return vol, env, nil
}
