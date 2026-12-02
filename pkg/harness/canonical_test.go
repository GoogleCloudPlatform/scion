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

package harness

import (
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestCanonicalName_CoversEveryRegisteredHarness(t *testing.T) {
	registered := AllHarnessNames()
	if len(registered) == 0 {
		t.Fatal("AllHarnessNames() returned empty slice")
	}

	// Every registered harness in harnesses/ must map to itself, including
	// case-insensitive and whitespace-padded forms, through both
	// harness.CanonicalName and store.CanonicalHarnessName.
	for _, name := range registered {
		t.Run("registered/"+name, func(t *testing.T) {
			for _, variant := range []string{name, strings.ToUpper(name), "  " + name + "  "} {
				if got := CanonicalName(variant); got != name {
					t.Errorf("CanonicalName(%q) = %q, want %q", variant, got, name)
				}
				if got := store.CanonicalHarnessName(variant); got != name {
					t.Errorf("store.CanonicalHarnessName(%q) = %q, want %q", variant, got, name)
				}
			}
		})
	}

	// Non-embedded built-ins, aliases, and unknown fallbacks.
	cases := []struct {
		input string
		want  string
	}{
		{"generic", "generic"},
		{"GENERIC", "generic"},
		{config.ShellHarnessConfigName, config.ShellHarnessConfigName},
		{" SHELL ", config.ShellHarnessConfigName},
		{"gemini", "gemini-cli"},
		{" Gemini ", "gemini-cli"},
		{"", ""},
		{"   ", ""},
		{"unknown-harness", ""},
		{"my-custom-harness", ""},
	}
	for _, tc := range cases {
		t.Run("case/"+tc.input, func(t *testing.T) {
			if got := CanonicalName(tc.input); got != tc.want {
				t.Errorf("CanonicalName(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if got := store.CanonicalHarnessName(tc.input); got != tc.want {
				t.Errorf("store.CanonicalHarnessName(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// TestCanonicalName_StoreFallbackParity pins pkg/store's unregistered fallback
// (defaultCanonicalHarnessName) to harness.CanonicalName so a newly added
// embedded harness cannot silently lag in standalone pkg/store or entadapter
// binaries/tests that do not import pkg/harness.
func TestCanonicalName_StoreFallbackParity(t *testing.T) {
	store.RegisterCanonicalHarnessNameFunc(nil)
	defer store.RegisterCanonicalHarnessNameFunc(CanonicalName)

	inputs := append([]string{}, AllHarnessNames()...)
	inputs = append(inputs,
		"generic",
		config.ShellHarnessConfigName,
		"gemini",
		" GEMINI ",
		"",
		"unknown-harness",
	)
	for _, name := range inputs {
		want := CanonicalName(name)
		if got := store.CanonicalHarnessName(name); got != want {
			t.Errorf("store fallback CanonicalHarnessName(%q) = %q, want %q (from harness.CanonicalName)", name, got, want)
		}
	}
}
