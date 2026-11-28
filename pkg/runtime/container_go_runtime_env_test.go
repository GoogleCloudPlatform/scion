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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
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
