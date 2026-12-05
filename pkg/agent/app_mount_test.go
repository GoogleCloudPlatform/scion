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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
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
