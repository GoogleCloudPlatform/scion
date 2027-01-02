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
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// sessionStallPromotableHarnesses lists the Class B harnesses that emit a
// reliable startup SessionStart hook (registered in their dialect/provisioning)
// but ship with ready.strategy: delay (8s) in their bundled config.yaml while
// lifecycle.session_start_stall_detection is rolling out.
//
// Class A harnesses (claude, gemini-cli, grok-build, pi) already ship with
// ready.strategy: hook. Class C harnesses (antigravity, copilot, hermes,
// generic, shell) do not emit a reliable startup SessionStart hook (for
// example, antigravity only fires SessionStart once a first prompt starts a
// conversation, not on a promptless interactive boot) and must never be
// promoted.
var sessionStallPromotableHarnesses = map[string]bool{
	"codex":     true,
	"opencode":  true,
	"muse-code": true,
}

// IsSessionStallPromotableHarness reports whether harnessName (canonicalized)
// is a Class B harness eligible for promotion from stock delay readiness to
// hook readiness when lifecycle.session_start_stall_detection is enabled.
func IsSessionStallPromotableHarness(harnessName string) bool {
	return sessionStallPromotableHarnesses[CanonicalName(harnessName)]
}

// PromoteReadySpecForSessionStall promotes a Class B harness's stock delay
// readiness spec (strategy: delay, settle: 8s, timeout: 0) to hook readiness
// (strategy: hook, settle: 1.5s, timeout: 90s) when
// lifecycle.session_start_stall_detection is enabled.
//
// Existing PanePattern and PaneDiagnostics are preserved. Explicit user
// overrides (such as a custom delay settle != 8s, an explicit hook spec with
// custom settle/timeout, or strategy: idle) and all non-Class-B harnesses
// (Class A, Class C, unknown/custom) are returned unchanged.
func PromoteReadySpecForSessionStall(harnessName string, spec api.ReadySpec, stallDetectionEnabled bool) api.ReadySpec {
	if !stallDetectionEnabled || !IsSessionStallPromotableHarness(harnessName) {
		return spec
	}
	stockDelay := config.DefaultReadySpec(config.ReadyStrategyDelay)
	if spec.Strategy != stockDelay.Strategy || spec.Settle != stockDelay.Settle || spec.Timeout != stockDelay.Timeout {
		return spec
	}
	promoted := config.DefaultReadySpec(config.ReadyStrategyHook)
	promoted.PanePattern = spec.PanePattern
	promoted.PaneDiagnostics = slices.Clone(spec.PaneDiagnostics)
	return promoted
}
