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

// Goal: Lock down OCI image support at both configuration and launch time.
// Why: Non-bind runtimes skip legacy mounts, but may not silently skip OCI.
// Invariants: Fail before runtime I/O, without requiring live backends.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// Goal: Require typed failures across runtime names and aliases.
// Why: Unsupported OCI volumes must never become host or workspace sources.
// Invariants: Leave legacy non-bind behavior intact even with incomplete fields.
func TestOCIImageVolumeGuard_NonKubernetes(t *testing.T) {
	for _, kind := range []string{"cloudrun", "cloudrun-instances", "cloudrun-sandbox", "substrate", " CloudRun ", "docker", "podman", "docker-sandbox", "container", "apple-container", "local", "auto", "", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			legacy := []api.VolumeMount{{Type: "gcs", Target: "/data"}}
			if err := CheckVolumeSourcesWithPolicy(legacy, kind, true); err != nil {
				t.Fatalf("legacy volume refused: %v", err)
			}
			for _, typ := range []string{"image", "IMAGE", "  Image  "} {
				v := api.VolumeMount{Type: typ, Source: "registry.example.org/cli:v1", Target: "/tools", ReadOnly: true}
				err := CheckVolumeSourcesWithPolicy(append(legacy, v), kind, true)
				var unsupported *UnsupportedVolumeTypeError
				if !errors.Is(err, ErrUnsupportedVolumeType) || !errors.As(err, &unsupported) || unsupported.Index != 1 || unsupported.Runtime != strings.TrimSpace(kind) {
					t.Fatalf("CheckVolumeSourcesWithPolicy(%q) = %v, want unsupported volume 1 on %q", typ, err, kind)
				}
				v.Target = "/workspace"
				if err := CheckWorkspaceVolumeSourcesForRuntime([]api.VolumeMount{v}, kind); !errors.Is(err, ErrUnsupportedVolumeType) {
					t.Fatalf("workspace %q: got %v, want unsupported volume type", typ, err)
				}
			}
		})
	}
}

// Goal: Validate the merged image volume before filtering or provisioning.
// Why: OCI aliases and cross-type pull policies bypass some schema checks.
// Invariants: Accept valid mounts and retain the failing volume index for logs.
func TestOCIImageVolumeGuard_InvalidConfiguration(t *testing.T) {
	valid := api.VolumeMount{Type: " Image ", Source: "example.org/cli:v1", Target: "/tools", ReadOnly: true}
	for _, kind := range []string{"kubernetes", " K8S ", "remote"} {
		if err := CheckVolumeSourcesWithPolicy([]api.VolumeMount{valid}, kind, true); err != nil {
			t.Fatalf("%s refused a valid image: %v", kind, err)
		}
		for _, bad := range []api.VolumeMount{
			{Type: valid.Type, Target: valid.Target, ReadOnly: true},
			{Type: valid.Type, Source: valid.Source, Target: valid.Target},
			{Type: valid.Type, Source: valid.Source, Target: "/workspace", ReadOnly: true},
			{Type: valid.Type, Source: valid.Source, Target: "/workspace/.", ReadOnly: true},
			{Type: valid.Type, Source: valid.Source, Target: valid.Target, ReadOnly: true, PullPolicy: "sometimes"},
			{Type: "gcs", Bucket: "data", Target: "/data", PullPolicy: "Always"},
		} {
			err := CheckVolumeSourcesWithPolicy([]api.VolumeMount{valid, bad}, kind, false)
			if !errors.Is(err, ErrInvalidVolumeConfig) || !strings.Contains(err.Error(), "volumes[1]") {
				t.Fatalf("%s with %+v: got %v, want invalid configuration at index 1", kind, bad, err)
			}
		}
	}
}

// Goal: Exercise the wire default at the configuration and launch boundaries.
// Why: A plain Go bool loses the distinction between omitted and explicit false.
// Invariants: Omission is read-only, and an explicit writable request fails.
func TestOCIImageVolumeGuard_WireReadOnly(t *testing.T) {
	for _, tc := range []struct {
		payload string
		wantErr error
	}{
		{`{"type":"image","source":"example.org/cli:v1","target":"/tools"}`, nil},
		{`{"type":"image","source":"example.org/cli:v1","target":"/tools","read_only":true}`, nil},
		{`{"type":"image","source":"example.org/cli:v1","target":"/tools","read_only":false}`, ErrInvalidVolumeConfig},
	} {
		var mount api.VolumeMount
		if err := json.Unmarshal([]byte(tc.payload), &mount); err != nil {
			t.Fatalf("decode %s: %v", tc.payload, err)
		}
		vols := []api.VolumeMount{mount}
		if err := CheckVolumeSourcesWithPolicy(vols, "kubernetes", false); !errors.Is(err, tc.wantErr) {
			t.Fatalf("preflight %s: got %v, want %v", tc.payload, err, tc.wantErr)
		}
		if err := checkImageVolumeLaunch(vols, "kubernetes"); !errors.Is(err, tc.wantErr) {
			t.Fatalf("launch %s: got %v, want %v", tc.payload, err, tc.wantErr)
		}
	}
}

// Goal: Refuse invalid volumes before any backend access, even on direct Run.
// Why: RuntimeName is caller-controlled; only the actual backend determines support.
// Invariants: Uninitialized backends and a cancelled context must never be used.
func TestOCIImageVolumeGuard_DirectRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, rt := range []Runtime{&DockerRuntime{}, &PodmanRuntime{}, &DockerSandboxRuntime{}, &AppleContainerRuntime{}, &CloudRunRuntime{}, &CloudRunSandboxRuntime{}, &SubstrateRuntime{}} {
		t.Run(rt.Name(), func(t *testing.T) {
			for _, tc := range []struct {
				vol   api.VolumeMount
				cause error
				code  string
			}{
				{api.VolumeMount{Type: "image", Source: "example.org/cli:v1", Target: "/tools", ReadOnly: true}, ErrUnsupportedVolumeType, api.LaunchCodeUnsupportedVolumeType},
				{api.VolumeMount{Type: " Image ", Source: "example.org/cli:v1", Target: "/tools", ReadOnly: true}, ErrUnsupportedVolumeType, api.LaunchCodeUnsupportedVolumeType},
				{api.VolumeMount{Type: "gcs", Bucket: "data", Target: "/data", PullPolicy: "Always"}, ErrInvalidVolumeConfig, api.LaunchCodeContainerConfig},
			} {
				cfg := RunConfig{RuntimeName: "kubernetes", Volumes: []api.VolumeMount{tc.vol}}
				id, err := rt.Run(ctx, cfg)
				if tc.cause == ErrUnsupportedVolumeType {
					var unsupported *UnsupportedVolumeTypeError
					if !errors.As(err, &unsupported) || unsupported.Type != strings.TrimSpace(tc.vol.Type) || unsupported.Runtime != rt.Name() {
						t.Fatalf("Run(%q): got %v, want type and actual runtime %s", tc.vol.Type, err, rt.Name())
					}
				}
				var lf *LaunchFailure
				if id != "" || !errors.Is(err, tc.cause) || !errors.As(err, &lf) || lf.Code != tc.code || lf.Step != api.LaunchStepLaunching {
					t.Fatalf("Run(%q) = %q, %v, want no id and launch failure %q wrapping %v", tc.vol.Type, id, err, tc.code, tc.cause)
				}
			}
		})
	}
}
