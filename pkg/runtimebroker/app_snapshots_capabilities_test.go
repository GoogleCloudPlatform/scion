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

package runtimebroker

import (
	"slices"
	"testing"

	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func TestAppSnapshotsCapability_GatedByRuntime(t *testing.T) {
	cases := []struct {
		name string
		rt   scionrt.Runtime
		want bool
	}{
		{"docker", &scionrt.DockerRuntime{}, true},
		{"podman", &scionrt.PodmanRuntime{}, true},
		{"apple", &scionrt.AppleContainerRuntime{}, true},
		{"cloudrun-sandbox", &scionrt.CloudRunSandboxRuntime{}, false},
		{"kubernetes", &scionrt.KubernetesRuntime{}, false},
		{"cloudrun", &scionrt.CloudRunRuntime{}, false},
		{"error", &scionrt.ErrorRuntime{}, false},
		{"nil", nil, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caps := StaticCapabilities(tc.rt, "")
			if caps.AppSnapshots != tc.want {
				t.Fatalf("StaticCapabilities(%s).AppSnapshots = %v, want %v", tc.name, caps.AppSnapshots, tc.want)
			}
			names := StaticCapabilityNames(tc.rt)
			hasName := slices.Contains(names, "appSnapshots")
			if hasName != tc.want {
				t.Fatalf("StaticCapabilityNames(%s) contains appSnapshots = %v, want %v", tc.name, hasName, tc.want)
			}
		})
	}
}
