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
	"reflect"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestPromoteReadySpecForSessionStall_AllTwelveHarnesses(t *testing.T) {
	classA := map[string]bool{
		"claude":     true,
		"gemini-cli": true,
		"grok-build": true,
		"pi":         true,
	}
	classB := map[string]bool{
		"codex":       true,
		"antigravity": true,
		"opencode":    true,
		"muse-code":   true,
	}
	classC := map[string]bool{
		"copilot": true,
		"hermes":  true,
		"generic": true,
		"shell":   true,
	}

	allNames := append(AllHarnessNames(), "generic", config.ShellHarnessConfigName)
	if len(allNames) < 12 {
		t.Fatalf("registered harnesses = %v, want at least 12", allNames)
	}
	for _, name := range allNames {
		if !classA[name] && !classB[name] && !classC[name] {
			t.Fatalf("harness %q is not classified into Class A, B, or C", name)
		}
	}

	hookDefault := config.DefaultReadySpec(config.ReadyStrategyHook)
	delayDefault := config.DefaultReadySpec(config.ReadyStrategyDelay)
	idleDefault := config.DefaultReadySpec(config.ReadyStrategyIdle)

	for _, name := range allNames {
		t.Run(name, func(t *testing.T) {
			h := New(name)
			base := h.ReadySpec()

			// Experiment OFF: exact existing spec preserved for every harness.
			gotOff := PromoteReadySpecForSessionStall(name, base, false)
			if !reflect.DeepEqual(gotOff, base) {
				t.Fatalf("OFF: got %+v, want unchanged %+v", gotOff, base)
			}

			// Experiment ON:
			gotOn := PromoteReadySpecForSessionStall(name, base, true)
			switch {
			case classA[name]:
				if IsSessionStallPromotableHarness(name) {
					t.Errorf("Class A harness %q must not be marked promotable", name)
				}
				if !reflect.DeepEqual(gotOn, hookDefault) {
					t.Errorf("Class A ON: got %+v, want %+v", gotOn, hookDefault)
				}
			case classB[name]:
				if !IsSessionStallPromotableHarness(name) {
					t.Errorf("Class B harness %q must be marked promotable", name)
				}
				// Verify OFF stays on delay (8s).
				wantOff := delayDefault
				if name == "antigravity" {
					wantOff.PanePattern = config.AntigravityReadyPanePattern
					wantOff.PaneDiagnostics = []api.PaneDiagnostic{
						{
							Code:    config.AntigravityComposerExtraLinesCode,
							Pattern: config.AntigravityComposerExtraLinesPattern,
							Clear:   true,
						},
					}
				}
				if !reflect.DeepEqual(gotOff, wantOff) {
					t.Errorf("Class B OFF: got %+v, want %+v", gotOff, wantOff)
				}

				// Verify ON promotes to hook (1.5s settle, 90s timeout) while
				// preserving pane_pattern and pane_diagnostics.
				wantOn := hookDefault
				wantOn.PanePattern = wantOff.PanePattern
				wantOn.PaneDiagnostics = wantOff.PaneDiagnostics
				if !reflect.DeepEqual(gotOn, wantOn) {
					t.Errorf("Class B ON: got %+v, want %+v", gotOn, wantOn)
				}
				if name == "antigravity" {
					if gotOn.PanePattern != config.AntigravityReadyPanePattern {
						t.Errorf("antigravity PanePattern lost: got %q", gotOn.PanePattern)
					}
					if len(gotOn.PaneDiagnostics) != 1 || gotOn.PaneDiagnostics[0].Code != config.AntigravityComposerExtraLinesCode {
						t.Errorf("antigravity PaneDiagnostics lost: got %+v", gotOn.PaneDiagnostics)
					}
					if ds := h.DeliverySpec(); ds.Verify != state.DeliveryVerifyHook {
						t.Errorf("antigravity DeliverySpec().Verify = %q, want %q", ds.Verify, state.DeliveryVerifyHook)
					}
				}
			case classC[name]:
				if IsSessionStallPromotableHarness(name) {
					t.Errorf("Class C harness %q must not be marked promotable", name)
				}
				want := delayDefault
				if name == config.ShellHarnessConfigName {
					want = idleDefault
				}
				if !reflect.DeepEqual(gotOn, want) {
					t.Errorf("Class C ON: got %+v, want %+v", gotOn, want)
				}
			}
		})
	}
}

func TestPromoteReadySpecForSessionStall_RespectsExplicitOverridesAndUnknowns(t *testing.T) {
	customDelay := api.ReadySpec{Strategy: config.ReadyStrategyDelay, Settle: 15 * time.Second}
	if got := PromoteReadySpecForSessionStall("codex", customDelay, true); !reflect.DeepEqual(got, customDelay) {
		t.Errorf("custom delay settle should not be promoted: got %+v, want %+v", got, customDelay)
	}

	shortDelay := api.ReadySpec{Strategy: config.ReadyStrategyDelay, Settle: 3 * time.Second}
	if got := PromoteReadySpecForSessionStall("antigravity", shortDelay, true); !reflect.DeepEqual(got, shortDelay) {
		t.Errorf("short custom delay settle should not be promoted: got %+v, want %+v", got, shortDelay)
	}

	customHook := api.ReadySpec{Strategy: config.ReadyStrategyHook, Settle: 3 * time.Second, Timeout: 45 * time.Second}
	if got := PromoteReadySpecForSessionStall("opencode", customHook, true); !reflect.DeepEqual(got, customHook) {
		t.Errorf("custom hook spec should not be overwritten: got %+v, want %+v", got, customHook)
	}

	idleSpec := config.DefaultReadySpec(config.ReadyStrategyIdle)
	if got := PromoteReadySpecForSessionStall("muse-code", idleSpec, true); !reflect.DeepEqual(got, idleSpec) {
		t.Errorf("idle strategy should not be promoted: got %+v, want %+v", got, idleSpec)
	}

	// Custom pane_pattern + pane_diagnostics on a Class B stock delay spec are preserved and cloned.
	stockWithCustomPane := config.DefaultReadySpec(config.ReadyStrategyDelay)
	stockWithCustomPane.PanePattern = `(?m)^> `
	stockWithCustomPane.PaneDiagnostics = []api.PaneDiagnostic{{Code: "custom_diag", Pattern: `foo`}}
	promoted := PromoteReadySpecForSessionStall(" Codex ", stockWithCustomPane, true)
	if promoted.Strategy != config.ReadyStrategyHook || promoted.Settle != 1500*time.Millisecond || promoted.Timeout != 90*time.Second {
		t.Fatalf("promoted = %+v, want hook 1.5s/90s", promoted)
	}
	if promoted.PanePattern != stockWithCustomPane.PanePattern || !reflect.DeepEqual(promoted.PaneDiagnostics, stockWithCustomPane.PaneDiagnostics) {
		t.Fatalf("promoted pane fields = (%q, %+v), want preserved", promoted.PanePattern, promoted.PaneDiagnostics)
	}
	// Mutating returned PaneDiagnostics must not alias the input slice.
	promoted.PaneDiagnostics[0].Code = "mutated"
	if stockWithCustomPane.PaneDiagnostics[0].Code != "custom_diag" {
		t.Errorf("PaneDiagnostics slice aliased input")
	}

	// Unknown/custom harness names and aliases.
	stockDelay := config.DefaultReadySpec(config.ReadyStrategyDelay)
	for _, unknown := range []string{"", "custom-tool", "gemini"} {
		if got := PromoteReadySpecForSessionStall(unknown, stockDelay, true); !reflect.DeepEqual(got, stockDelay) {
			t.Errorf("harness %q: got %+v, want unchanged %+v", unknown, got, stockDelay)
		}
	}
}
