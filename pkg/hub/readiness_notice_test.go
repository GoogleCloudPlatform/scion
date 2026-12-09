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

package hub

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
)

func TestSanitizeReadyDiag(t *testing.T) {
	t.Run("nil_returns_empty", func(t *testing.T) {
		reason, detail := sanitizeReadyDiag(nil)
		assert.Empty(t, reason)
		assert.Empty(t, detail)
	})

	t.Run("valid_code_and_detail_sanitized", func(t *testing.T) {
		reason, detail := sanitizeReadyDiag(&tmuxdeliver.ReadyDiag{
			Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
			Detail: "line1\x1b[31m\x00\u202e\nline2\t\x7f",
		})
		assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, reason)
		assert.Equal(t, "line1[31m line2", detail)
	})

	t.Run("bad_code_with_empty_detail_dropped", func(t *testing.T) {
		badCodes := []string{
			"",
			"UPPERCASE",
			"1starts_with_digit",
			"has-hyphen",
			"has space",
			"has\nnewline",
			strings.Repeat("a", 49), // > 48 bytes
		}
		for _, code := range badCodes {
			reason, detail := sanitizeReadyDiag(&tmuxdeliver.ReadyDiag{Reason: code})
			assert.Empty(t, reason, "code=%q should be dropped", code)
			assert.Empty(t, detail)
		}
	})

	t.Run("bad_code_with_non_empty_detail_falls_back_to_pane_unmatched", func(t *testing.T) {
		reason, detail := sanitizeReadyDiag(&tmuxdeliver.ReadyDiag{
			Reason: "INVALID CODE!",
			Detail: "prompt >",
		})
		assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, reason)
		assert.Equal(t, "prompt >", detail)
	})

	t.Run("detail_capped_at_240_bytes_on_rune_boundary", func(t *testing.T) {
		// 1 ASCII + 80 * 3-byte '─' = 241 bytes -> must truncate to 1 + 79*3 = 238 bytes.
		reason, detail := sanitizeReadyDiag(&tmuxdeliver.ReadyDiag{
			Reason: tmuxdeliver.ReadyReasonPaneUnmatched,
			Detail: "a" + strings.Repeat("─", 80),
		})
		assert.Equal(t, tmuxdeliver.ReadyReasonPaneUnmatched, reason)
		assert.LessOrEqual(t, len(detail), tmuxdeliver.MaxReadyDetailBytes)
		assert.Equal(t, 238, len(detail))
		assert.True(t, utf8.ValidString(detail))
	})
}

func TestFormatNotReadyReason(t *testing.T) {
	t.Run("known_generic_code_with_inspect_hint", func(t *testing.T) {
		got := formatNotReadyReason(
			store.MessageHoldFailReasonReadyTimeout,
			&store.DeliveryOutcome{Outcome: "not_ready", Stage: "ready", ReadyReason: tmuxdeliver.ReadyReasonPaneUnmatched},
			nil,
			"repo-maintenance",
		)
		assert.Equal(t,
			"agent did not become ready — harness pane did not match ready prompt [pane_unmatched]. Inspect with `scion look repo-maintenance`.",
			got,
		)
	})

	t.Run("known_harness_diagnostic_codes_render_hints", func(t *testing.T) {
		gotComposer := formatNotReadyReason(
			store.MessageHoldFailReasonReadyTimeout,
			&store.DeliveryOutcome{Outcome: "not_ready", Stage: "ready", ReadyReason: "composer_extra_lines"},
			nil,
			"repo-maintenance",
		)
		assert.Equal(t,
			"agent did not become ready — composer has leftover blank lines [composer_extra_lines]. Inspect with `scion look repo-maintenance`.",
			gotComposer,
		)

		gotSurvey := formatNotReadyReason(
			store.MessageHoldFailReasonReadyTimeout,
			&store.DeliveryOutcome{Outcome: "not_ready", Stage: "ready", ReadyReason: "feedback_survey_prompt"},
			nil,
			"pkg-refactor-lead",
		)
		assert.Equal(t,
			"agent did not become ready — interactive feedback survey prompt blocking composer [feedback_survey_prompt]. Inspect with `scion look pkg-refactor-lead`.",
			gotSurvey,
		)
	})

	t.Run("unknown_harness_code_renders_bracketed_without_hint", func(t *testing.T) {
		got := formatNotReadyReason(
			store.MessageHoldFailReasonReadyTimeout,
			&store.DeliveryOutcome{Outcome: "not_ready", Stage: "ready", ReadyReason: "custom_harness_state"},
			nil,
			"worker-1",
		)
		assert.Equal(t,
			"agent did not become ready — [custom_harness_state]. Inspect with `scion look worker-1`.",
			got,
		)
	})

	t.Run("nil_or_empty_ready_reason_preserves_base_and_adds_inspect", func(t *testing.T) {
		got := formatNotReadyReason(store.MessageHoldFailReasonReadyTimeout, nil, nil, "worker-1")
		assert.Equal(t, "agent did not become ready. Inspect with `scion look worker-1`.", got)

		gotNoSlug := formatNotReadyReason(store.MessageHoldFailReasonReadyTimeout, &store.DeliveryOutcome{Outcome: "not_ready"}, nil, "")
		assert.Equal(t, "agent did not become ready", gotNoSlug)
	})

	t.Run("invalid_stored_ready_reason_is_dropped", func(t *testing.T) {
		got := formatNotReadyReason(
			store.MessageHoldFailReasonReadyTimeout,
			&store.DeliveryOutcome{Outcome: "not_ready", ReadyReason: "BAD\x1bCODE"},
			nil,
			"worker-1",
		)
		assert.Equal(t, "agent did not become ready. Inspect with `scion look worker-1`.", got)
	})

	t.Run("streak_omitted_when_consecutive_below_2", func(t *testing.T) {
		first := time.Date(2026, 12, 8, 22, 3, 11, 999999000, time.UTC)
		for _, n := range []int{0, 1} {
			got := formatNotReadyReason(
				store.MessageHoldFailReasonReadyTimeout,
				&store.DeliveryOutcome{Outcome: "not_ready", ReadyReason: tmuxdeliver.ReadyReasonPaneUnmatched},
				&store.ReadinessStreak{Consecutive: n, FirstFailureAt: first},
				"worker-1",
			)
			assert.NotContains(t, got, "consecutive not_ready failures", "consecutive=%d", n)
		}
	})

	t.Run("streak_rendered_when_consecutive_at_least_2_in_RFC3339_UTC_seconds", func(t *testing.T) {
		loc := time.FixedZone("UTC-5", -5*3600)
		first := time.Date(2026, 12, 8, 17, 3, 11, 987654321, loc) // == 2026-12-08T22:03:11.987654321Z
		got := formatNotReadyReason(
			store.MessageHoldFailReasonReadyTimeout,
			&store.DeliveryOutcome{Outcome: "not_ready", ReadyReason: tmuxdeliver.ReadyReasonPaneUnmatched},
			&store.ReadinessStreak{Consecutive: 9, FirstFailureAt: first},
			"repo-maintenance",
		)
		assert.Equal(t,
			"agent did not become ready — harness pane did not match ready prompt [pane_unmatched]; 9 consecutive not_ready failures since 2026-12-08T22:03:11Z. Inspect with `scion look repo-maintenance`.",
			got,
		)

		// Also works with nil outcome (older image paired with newer hub).
		gotNoOutcome := formatNotReadyReason(
			store.MessageHoldFailReasonReadyTimeout,
			nil,
			&store.ReadinessStreak{Consecutive: 2, FirstFailureAt: first},
			"repo-maintenance",
		)
		assert.Equal(t,
			"agent did not become ready; 2 consecutive not_ready failures since 2026-12-08T22:03:11Z. Inspect with `scion look repo-maintenance`.",
			gotNoOutcome,
		)
	})

	t.Run("detail_included_only_for_pane_unmatched_when_enabled", func(t *testing.T) {
		// Enabled + pane_unmatched -> includes labelled untrusted detail.
		got := formatNotReadyReasonParts(
			store.MessageHoldFailReasonReadyTimeout,
			&store.DeliveryOutcome{Outcome: "not_ready", ReadyReason: tmuxdeliver.ReadyReasonPaneUnmatched},
			nil,
			"worker-1",
			"line1 ⏎ ∅",
			true,
		)
		assert.Contains(t, got, `Inspect with `+"`scion look worker-1`"+`.`)
		assert.Contains(t, got, `Last pane lines (untrusted, from recipient): "line1 ⏎ ∅"`)

		// Enabled + other code (e.g. settling) -> detail omitted.
		gotOther := formatNotReadyReasonParts(
			store.MessageHoldFailReasonReadyTimeout,
			&store.DeliveryOutcome{Outcome: "not_ready", ReadyReason: tmuxdeliver.ReadyReasonSettling},
			nil,
			"worker-1",
			"should not appear",
			true,
		)
		assert.NotContains(t, gotOther, "should not appear")
		assert.NotContains(t, gotOther, "Last pane lines")
	})

	t.Run("byte_cap_truncation_drops_inspect_first_then_detail", func(t *testing.T) {
		// Build a long base so core + inspect + detail > 512,
		// while core + detail <= 512.
		// detailPart for 180 'x's is ~227 bytes ("Last pane lines (untrusted, from recipient): \"...\"").
		// core is base + " — harness pane did not match ready prompt [pane_unmatched]" (+60 bytes)
		// + "; 5 consecutive not_ready failures since 2026-12-08T22:03:11Z" (+61 bytes).
		// inspectPart is "Inspect with `scion look worker-1`." (35 bytes).
		streak := &store.ReadinessStreak{
			Consecutive:    5,
			FirstFailureAt: time.Date(2026, 12, 8, 22, 3, 11, 0, time.UTC),
		}
		base140 := strings.Repeat("b", 140)
		detail180 := strings.Repeat("x", 180)
		gotDropInspect := formatNotReadyReasonParts(
			base140,
			&store.DeliveryOutcome{Outcome: "not_ready", ReadyReason: tmuxdeliver.ReadyReasonPaneUnmatched},
			streak,
			"worker-1",
			detail180,
			true,
		)
		assert.LessOrEqual(t, len(gotDropInspect), maxFailureReasonBytes)
		assert.NotContains(t, gotDropInspect, "Inspect with")
		assert.Contains(t, gotDropInspect, "5 consecutive not_ready failures since 2026-12-08T22:03:11Z")
		assert.Contains(t, gotDropInspect, "Last pane lines (untrusted, from recipient):")

		// With base len 200: core ~ 321, detail ~ 227 -> core + detail ~ 550 > 512 -> drops both inspect and detail, keeps streak.
		base200 := strings.Repeat("b", 200)
		gotDropBoth := formatNotReadyReasonParts(
			base200,
			&store.DeliveryOutcome{Outcome: "not_ready", ReadyReason: tmuxdeliver.ReadyReasonPaneUnmatched},
			streak,
			"worker-1",
			detail180,
			true,
		)
		assert.LessOrEqual(t, len(gotDropBoth), maxFailureReasonBytes)
		assert.NotContains(t, gotDropBoth, "Inspect with")
		assert.NotContains(t, gotDropBoth, "Last pane lines")
		assert.Contains(t, gotDropBoth, "[pane_unmatched]")
		assert.Contains(t, gotDropBoth, "5 consecutive not_ready failures since 2026-12-08T22:03:11Z")
	})
}
