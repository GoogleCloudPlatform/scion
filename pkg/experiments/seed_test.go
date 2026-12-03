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

package experiments

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestParseSeedOverrides(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    map[string]bool
		wantErr string
	}{
		{
			name: "empty",
			raw:  "",
			want: nil,
		},
		{
			name: "whitespace only",
			raw:  "   \t\n ",
			want: nil,
		},
		{
			name: "single true",
			raw:  "hub.artifacts=true",
			want: map[string]bool{"hub.artifacts": true},
		},
		{
			name: "multiple with whitespace and trailing comma",
			raw:  " hub.artifacts = true , web.agent_edit = false , hub.mcp_server = 1 , hub.conduit = 0 , ",
			want: map[string]bool{
				"hub.artifacts":  true,
				"web.agent_edit": false,
				"hub.mcp_server": true,
				"hub.conduit":    false,
			},
		},
		{
			name: "duplicate name last wins",
			raw:  "hub.artifacts=true,hub.artifacts=false",
			want: map[string]bool{"hub.artifacts": false},
		},
		{
			name:    "missing equals",
			raw:     "hub.artifacts",
			wantErr: "expected name=bool",
		},
		{
			name:    "empty name",
			raw:     "=true",
			wantErr: "invalid experiment name",
		},
		{
			name:    "invalid name pattern uppercase",
			raw:     "Hub.Artifacts=true",
			wantErr: "invalid experiment name",
		},
		{
			name:    "invalid name pattern single segment",
			raw:     "artifacts=true",
			wantErr: "invalid experiment name",
		},
		{
			name:    "invalid boolean",
			raw:     "hub.artifacts=yes",
			wantErr: "invalid boolean value",
		},
		{
			name:    "empty boolean",
			raw:     "hub.artifacts=",
			wantErr: "invalid boolean value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseSeedOverrides(tt.raw)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("ParseSeedOverrides(%q) = %v, nil; want error containing %q", tt.raw, got, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ParseSeedOverrides(%q) error = %q; want substring %q", tt.raw, err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSeedOverrides(%q) unexpected error: %v", tt.raw, err)
			}
			if !maps.Equal(got, tt.want) {
				t.Fatalf("ParseSeedOverrides(%q) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestValidateSeedOverrides(t *testing.T) {
	reg, err := NewRegistry([]Experiment{
		{
			Name:        "hub.alpha_one",
			Title:       "Alpha One",
			Description: "Test experiment one.",
			Default:     false,
			Layers:      []Layer{LayerServer},
			Stage:       StageAlpha,
			Issue:       "ptone/scion#2488",
			Owner:       "team",
			ReviewBy:    "2027-01-01",
		},
		{
			Name:        "web.beta_two",
			Title:       "Beta Two",
			Description: "Test experiment two.",
			Default:     true,
			Layers:      []Layer{LayerWeb},
			Stage:       StageBeta,
			Issue:       "ptone/scion#2488",
			Owner:       "team",
			ReviewBy:    "2027-01-01",
		},
	}, []string{"hub.retired_flag"})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	t.Run("empty input", func(t *testing.T) {
		valid, unknown, err := ValidateSeedOverrides(reg, nil)
		if err != nil || valid != nil || unknown != nil {
			t.Fatalf("got (%v, %v, %v), want (nil, nil, nil)", valid, unknown, err)
		}
	})

	t.Run("splits registered and unknown sorted", func(t *testing.T) {
		in := map[string]bool{
			"hub.alpha_one":    true,
			"web.beta_two":     false,
			"hub.z_unknown":    true,
			"hub.a_unknown":    false,
			"hub.retired_flag": true,
		}
		valid, unknown, err := ValidateSeedOverrides(reg, in)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantValid := map[string]bool{
			"hub.alpha_one": true,
			"web.beta_two":  false,
		}
		if !maps.Equal(valid, wantValid) {
			t.Fatalf("valid = %v, want %v", valid, wantValid)
		}
		wantUnknown := []string{"hub.a_unknown", "hub.retired_flag", "hub.z_unknown"}
		if !slices.Equal(unknown, wantUnknown) {
			t.Fatalf("unknown = %v, want %v", unknown, wantUnknown)
		}
	})

	t.Run("invalid name pattern fails", func(t *testing.T) {
		_, _, err := ValidateSeedOverrides(reg, map[string]bool{
			"hub.alpha_one": true,
			"NotValid":      true,
		})
		if err == nil || !strings.Contains(err.Error(), "invalid experiment name") {
			t.Fatalf("err = %v, want invalid experiment name error", err)
		}
	})

	t.Run("nil registry uses Default", func(t *testing.T) {
		valid, unknown, err := ValidateSeedOverrides(nil, map[string]bool{
			Artifacts:       true,
			"hub.not_there": true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !maps.Equal(valid, map[string]bool{Artifacts: true}) {
			t.Fatalf("valid = %v, want {%s: true}", valid, Artifacts)
		}
		if !slices.Equal(unknown, []string{"hub.not_there"}) {
			t.Fatalf("unknown = %v, want [hub.not_there]", unknown)
		}
	})
}

func TestMergeSeedOverrides(t *testing.T) {
	if got := MergeSeedOverrides(nil, nil); got != nil {
		t.Fatalf("MergeSeedOverrides(nil, nil) = %v, want nil", got)
	}
	yamlOv := map[string]bool{"hub.a": true, "hub.b": false}
	envOv := map[string]bool{"hub.b": true, "hub.c": false}
	got := MergeSeedOverrides(yamlOv, envOv)
	want := map[string]bool{"hub.a": true, "hub.b": true, "hub.c": false}
	if !maps.Equal(got, want) {
		t.Fatalf("MergeSeedOverrides = %v, want %v", got, want)
	}
	// Mutating result does not mutate inputs.
	got["hub.a"] = false
	if !yamlOv["hub.a"] {
		t.Fatal("MergeSeedOverrides aliased yamlOverrides")
	}
}
