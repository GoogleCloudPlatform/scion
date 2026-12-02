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

package store

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

func TestCanonicalHarnessName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"antigravity", "antigravity"},
		{" Antigravity ", "antigravity"},
		{"claude", "claude"},
		{"CLAUDE", "claude"},
		{"codex", "codex"},
		{"copilot", "copilot"},
		{"gemini", "gemini-cli"},
		{"GEMINI", "gemini-cli"},
		{"gemini-cli", "gemini-cli"},
		{"grok-build", "grok-build"},
		{"hermes", "hermes"},
		{"muse-code", "muse-code"},
		{"opencode", "opencode"},
		{"pi", "pi"},
		{" Pi ", "pi"},
		{"generic", "generic"},
		{"shell", "shell"},
		{"", ""},
		{"   ", ""},
		{"unknown-harness", ""},
		{"my-custom-harness", ""},
	}
	for _, tc := range tests {
		if got := CanonicalHarnessName(tc.input); got != tc.want {
			t.Errorf("CanonicalHarnessName(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestResolveRunAttributionHarness(t *testing.T) {
	tests := []struct {
		name string
		ac   *AgentAppliedConfig
		ec   *AgentEffectiveConfig
		want string
	}{
		{
			name: "applied config canonicalizes antigravity casing",
			ac:   &AgentAppliedConfig{Harness: " Antigravity "},
			want: "antigravity",
		},
		{
			name: "inline config canonicalizes gemini alias",
			ac:   &AgentAppliedConfig{InlineConfig: &api.ScionConfig{Harness: "GEMINI"}},
			want: "gemini-cli",
		},
		{
			name: "effective config fallback canonicalizes pi",
			ec:   &AgentEffectiveConfig{Harness: "PI"},
			want: "pi",
		},
		{
			name: "custom harness preserved trimmed",
			ac:   &AgentAppliedConfig{Harness: " my-custom "},
			want: "my-custom",
		},
		{
			name: "none set returns empty",
			ac:   &AgentAppliedConfig{HarnessConfig: "antigravity"},
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveRunAttributionHarness(tc.ac, tc.ec); got != tc.want {
				t.Errorf("ResolveRunAttributionHarness() = %q, want %q", got, tc.want)
			}
		})
	}
}
