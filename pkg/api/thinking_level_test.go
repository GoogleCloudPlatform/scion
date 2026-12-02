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

package api

import (
	"strings"
	"testing"
)

func TestParseThinkingLevelName(t *testing.T) {
	valid := map[string]int{
		"low":      25,
		"medium":   50,
		"high":     75,
		"max":      100,
		"LOW":      25,
		"Medium":   50,
		"HiGh":     75,
		"MAX":      100,
		" high ":   75,
		"\tlow\n":  25,
		"  MAX  ":  100,
		" medium ": 50,
	}
	for in, want := range valid {
		got, ok := ParseThinkingLevelName(in)
		if !ok {
			t.Errorf("ParseThinkingLevelName(%q): expected ok=true", in)
			continue
		}
		if got != want {
			t.Errorf("ParseThinkingLevelName(%q) = %d, want %d", in, got, want)
		}
	}

	for _, in := range []string{"", " ", "0", "50", "100", "xhigh", "minimal", "ultra", "high!"} {
		if got, ok := ParseThinkingLevelName(in); ok {
			t.Errorf("ParseThinkingLevelName(%q) = (%d, true), want (_, false)", in, got)
		}
	}
}

func TestParseThinkingLevel(t *testing.T) {
	valid := map[string]int{
		"0": 0, "1": 1, "50": 50, "100": 100, " 42 ": 42,
		"low": 25, "medium": 50, "high": 75, "max": 100,
		"LOW": 25, "Medium": 50, "HiGh": 75, "MAX": 100, " high ": 75,
	}
	for in, want := range valid {
		got, err := ParseThinkingLevel(in)
		if err != nil {
			t.Errorf("ParseThinkingLevel(%q): unexpected error %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseThinkingLevel(%q) = %d, want %d", in, got, want)
		}
	}

	for _, in := range []string{"-1", "101", "1000", "xhigh", "minimal", "1.5", "abc", "", "high!"} {
		_, err := ParseThinkingLevel(in)
		if err == nil {
			t.Errorf("ParseThinkingLevel(%q): expected an error", in)
			continue
		}
		for _, name := range []string{"low", "medium", "high", "max"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("ParseThinkingLevel(%q): error %q does not list %q", in, err, name)
			}
		}
	}
}
