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
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

func TestAppendContainerGoRuntimeEnvArgs(t *testing.T) {
	const unset = "<unset>"
	tests := []struct {
		name         string
		resources    *api.ResourceSpec
		existingArgs []string
		wantMaxProcs string
		wantMemLimit string
	}{
		{
			name:         "CPU 2 and 8Gi memory limits",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{CPU: "2", Memory: "8Gi"}},
			wantMaxProcs: "2",
			wantMemLimit: "7372MiB",
		},
		{
			name:         "fractional CPU rounds up",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{CPU: "1500m"}},
			wantMaxProcs: "2",
			wantMemLimit: unset,
		},
		{
			name:         "sub-core CPU clamps to 1",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{CPU: "250m"}},
			wantMaxProcs: "1",
			wantMemLimit: unset,
		},
		{
			name:         "CPU-only limit sets only GOMAXPROCS",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{CPU: "4"}},
			wantMaxProcs: "4",
			wantMemLimit: unset,
		},
		{
			name:         "memory-only limit sets only GOMEMLIMIT",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{Memory: "2Gi"}},
			wantMaxProcs: unset,
			wantMemLimit: "1843MiB",
		},
		{
			name:         "requests without limits set neither",
			resources:    &api.ResourceSpec{Requests: api.ResourceList{CPU: "2", Memory: "4Gi"}},
			wantMaxProcs: unset,
			wantMemLimit: unset,
		},
		{
			name:         "nil resources set neither",
			resources:    nil,
			wantMaxProcs: unset,
			wantMemLimit: unset,
		},
		{
			name:         "explicit GOMAXPROCS in existingArgs wins",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{CPU: "4", Memory: "8Gi"}},
			existingArgs: []string{"-e", "GOMAXPROCS=8"},
			wantMaxProcs: unset,
			wantMemLimit: "7372MiB",
		},
		{
			name:         "explicit GOMEMLIMIT=off in existingArgs wins",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{CPU: "4", Memory: "8Gi"}},
			existingArgs: []string{"-e", "GOMEMLIMIT=off"},
			wantMaxProcs: "4",
			wantMemLimit: unset,
		},
		{
			name:         "bare -e GOMAXPROCS in existingArgs wins",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{CPU: "2"}},
			existingArgs: []string{"-e", "GOMAXPROCS"},
			wantMaxProcs: unset,
			wantMemLimit: unset,
		},
		{
			name:         "CPU above MaxInt32 sets nothing",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{CPU: "2147483648"}},
			wantMaxProcs: unset,
			wantMemLimit: unset,
		},
		{
			name:         "memory too small for 1 MiB sets nothing",
			resources:    &api.ResourceSpec{Limits: api.ResourceList{Memory: "1Mi"}},
			wantMaxProcs: unset,
			wantMemLimit: unset,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotArgs := appendContainerGoRuntimeEnvArgs([]string{"run", "-t"}, tt.resources, tt.existingArgs)

			getEnv := func(name string) string {
				t.Helper()
				val, count := unset, 0
				for i := 0; i < len(gotArgs)-1; i++ {
					if gotArgs[i] == "-e" {
						k, v, ok := strings.Cut(gotArgs[i+1], "=")
						if ok && k == name {
							count++
							val = v
						}
					}
				}
				if count > 1 {
					t.Errorf("%s appears %d times in args: %v", name, count, gotArgs)
				}
				return val
			}

			if got := getEnv("GOMAXPROCS"); got != tt.wantMaxProcs {
				t.Errorf("GOMAXPROCS = %q, want %q (args=%v)", got, tt.wantMaxProcs, gotArgs)
			}
			if got := getEnv("GOMEMLIMIT"); got != tt.wantMemLimit {
				t.Errorf("GOMEMLIMIT = %q, want %q (args=%v)", got, tt.wantMemLimit, gotArgs)
			}
		})
	}
}

func TestDockerRuntime_Run_GoRuntimeEnvFromLimits(t *testing.T) {
	tmpDir := t.TempDir()
	mockDocker := filepath.Join(tmpDir, "mock-docker")
	if err := os.WriteFile(mockDocker, []byte("#!/bin/sh\necho \"$@\"\n"), 0o755); err != nil {
		t.Fatalf("failed to write mock docker: %v", err)
	}
	rt := &DockerRuntime{Command: mockDocker}

	t.Run("emits GOMAXPROCS and GOMEMLIMIT from limits", func(t *testing.T) {
		out, err := rt.Run(context.Background(), RunConfig{
			Harness:      &harness.Generic{},
			Name:         "test-agent",
			UnixUsername: "scion",
			Image:        "scion-agent:latest",
			Task:         "hello",
			Resources: &api.ResourceSpec{
				Limits: api.ResourceList{CPU: "2", Memory: "8Gi"},
			},
		})
		if err != nil {
			t.Fatalf("DockerRuntime.Run failed: %v", err)
		}
		if !strings.Contains(out, "-e GOMAXPROCS=2") {
			t.Errorf("expected '-e GOMAXPROCS=2' in docker run args, got %q", out)
		}
		if !strings.Contains(out, "-e GOMEMLIMIT=7372MiB") {
			t.Errorf("expected '-e GOMEMLIMIT=7372MiB' in docker run args, got %q", out)
		}
	})

	t.Run("explicit env overrides derived values", func(t *testing.T) {
		out, err := rt.Run(context.Background(), RunConfig{
			Harness:      &harness.Generic{},
			Name:         "test-agent",
			UnixUsername: "scion",
			Image:        "scion-agent:latest",
			Task:         "hello",
			Resources: &api.ResourceSpec{
				Limits: api.ResourceList{CPU: "2", Memory: "8Gi"},
			},
			Env: []string{"GOMAXPROCS=8", "GOMEMLIMIT=off"},
		})
		if err != nil {
			t.Fatalf("DockerRuntime.Run failed: %v", err)
		}
		if !strings.Contains(out, "-e GOMAXPROCS=8") {
			t.Errorf("expected '-e GOMAXPROCS=8' in docker run args, got %q", out)
		}
		if strings.Contains(out, "-e GOMAXPROCS=2") {
			t.Errorf("did not expect derived '-e GOMAXPROCS=2' when explicit GOMAXPROCS=8 is set, got %q", out)
		}
		if !strings.Contains(out, "-e GOMEMLIMIT=off") {
			t.Errorf("expected '-e GOMEMLIMIT=off' in docker run args, got %q", out)
		}
		if strings.Contains(out, "-e GOMEMLIMIT=7372MiB") {
			t.Errorf("did not expect derived '-e GOMEMLIMIT=7372MiB' when explicit GOMEMLIMIT=off is set, got %q", out)
		}
	})

	t.Run("template FallbackEnv overrides derived GOMAXPROCS", func(t *testing.T) {
		out, err := rt.Run(context.Background(), RunConfig{
			Harness:      &harness.Generic{},
			Name:         "test-agent",
			UnixUsername: "scion",
			Image:        "scion-agent:latest",
			Task:         "hello",
			Resources: &api.ResourceSpec{
				Limits: api.ResourceList{CPU: "2"},
			},
			FallbackEnv: map[string]string{"GOMAXPROCS": "6"},
		})
		if err != nil {
			t.Fatalf("DockerRuntime.Run failed: %v", err)
		}
		if !strings.Contains(out, "-e GOMAXPROCS=6") {
			t.Errorf("expected '-e GOMAXPROCS=6' in docker run args, got %q", out)
		}
		if strings.Contains(out, "-e GOMAXPROCS=2") {
			t.Errorf("did not expect derived '-e GOMAXPROCS=2' when FallbackEnv sets GOMAXPROCS=6, got %q", out)
		}
	})
}

func TestPodmanRuntime_Run_GoRuntimeEnvFromLimits(t *testing.T) {
	t.Run("emits GOMAXPROCS and GOMEMLIMIT from limits", func(t *testing.T) {
		out := runPodmanRecorded(t, false, RunConfig{
			Harness:      &harness.Generic{},
			Name:         "test-agent",
			UnixUsername: "scion",
			Image:        "scion-agent:latest",
			Task:         "hello",
			Resources: &api.ResourceSpec{
				Limits: api.ResourceList{CPU: "2", Memory: "8Gi"},
			},
		})
		if !strings.Contains(out, "-e GOMAXPROCS=2") {
			t.Errorf("expected '-e GOMAXPROCS=2' in podman run args, got %q", out)
		}
		if !strings.Contains(out, "-e GOMEMLIMIT=7372MiB") {
			t.Errorf("expected '-e GOMEMLIMIT=7372MiB' in podman run args, got %q", out)
		}
	})

	t.Run("explicit env overrides derived values", func(t *testing.T) {
		out := runPodmanRecorded(t, false, RunConfig{
			Harness:      &harness.Generic{},
			Name:         "test-agent",
			UnixUsername: "scion",
			Image:        "scion-agent:latest",
			Task:         "hello",
			Resources: &api.ResourceSpec{
				Limits: api.ResourceList{CPU: "2", Memory: "8Gi"},
			},
			Env: []string{"GOMAXPROCS=8", "GOMEMLIMIT=off"},
		})
		if !strings.Contains(out, "-e GOMAXPROCS=8") {
			t.Errorf("expected '-e GOMAXPROCS=8' in podman run args, got %q", out)
		}
		if strings.Contains(out, "-e GOMAXPROCS=2") {
			t.Errorf("did not expect derived '-e GOMAXPROCS=2' when explicit GOMAXPROCS=8 is set, got %q", out)
		}
		if !strings.Contains(out, "-e GOMEMLIMIT=off") {
			t.Errorf("expected '-e GOMEMLIMIT=off' in podman run args, got %q", out)
		}
		if strings.Contains(out, "-e GOMEMLIMIT=7372MiB") {
			t.Errorf("did not expect derived '-e GOMEMLIMIT=7372MiB' when explicit GOMEMLIMIT=off is set, got %q", out)
		}
	})
}
