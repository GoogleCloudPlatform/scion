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

//go:build !no_sqlite

package voice

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestProactiveScheduler_PostGateRefusalReasons pins that each refusal after
// the pre-candidate gates passed records exactly one closed, content-free
// reason code, and emits nothing: zero provider calls, zero cue/playback
// starts and zero frames. Fully offline; only the in-process synthesis mock.
func TestProactiveScheduler_PostGateRefusalReasons(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name   string
		seed   bool
		setup  func(t *testing.T, h *parityHarness)
		reason ProactiveGateReason
		want   string
	}{
		{"no_candidates", false, func(t *testing.T, h *parityHarness) {}, GateReasonNoCandidates, "no_candidates"},
		{"suppressed_muted_sender", true, func(t *testing.T, h *parityHarness) {
			setPrefs(t, h, func(p *store.VoiceProactivePreferences) { p.MutedAgentIDs = []string{h.agentID} })
		}, GateReasonSuppressed, "suppressed"},
		{"category_policy", true, func(t *testing.T, h *parityHarness) {
			setPrefs(t, h, func(p *store.VoiceProactivePreferences) { p.AllowedCategories = []string{"__none__"} })
		}, GateReasonCategoryPolicy, "category_policy"},
		{"source_access_denied", true, func(t *testing.T, h *parityHarness) {
			h.sched.verifyAccess = func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: false}, nil
			}
		}, GateReasonSourceAccessDenied, "source_access_denied"},
		{"source_access_error", true, func(t *testing.T, h *parityHarness) {
			h.sched.verifyAccess = func(context.Context, AuthSnapshot, *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{}, errors.New("injected access-check failure")
			}
		}, GateReasonSourceAccessError, "source_access_error"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			h := newParityHarness(t, "gemini", false, "")
			if c.seed {
				h.seedUpdate("Build blocked", h.clock())
			}
			h.advance(2 * time.Second)
			c.setup(t, h)

			require.False(t, h.sched.EvaluateAndSpeak(ctx))
			require.Equal(t, map[string]int64{c.want: 1}, h.sched.GateReasonCounts(),
				"exactly the one distinct per-code counter increments")
			require.Equal(t, c.want, c.reason.String())
			requireNoSynthesis(t, h)
			requireNoEmission(t, h)
		})
	}

	t.Run("reason_names_are_content_free_and_distinct", func(t *testing.T) {
		seen := map[string]bool{}
		for r := GateReasonNoCandidates; r <= GateReasonSourceAccessError; r++ {
			n := r.String()
			require.Regexp(t, `^[a-z_]+$`, n)
			require.False(t, seen[n], "duplicate code %q", n)
			seen[n] = true
		}
		require.Len(t, seen, 5)
	})
}
