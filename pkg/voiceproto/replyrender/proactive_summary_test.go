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

package replyrender

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRenderer_ProactiveSummary_BoundariesAndBypass(t *testing.T) {
	t.Run("one_word_proactive_bypasses_summary", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Should never be called."}
		r := NewRenderer(Config{Generator: gen})

		res := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: "Done",
			Mode:      ModeProactiveSummary,
		})
		if gen.Calls() != 0 {
			t.Fatalf("model calls = %d, want 0", gen.Calls())
		}
		if res.Outcome != OutcomeBypassedShortReply || res.IsSummary {
			t.Fatalf("outcome=%q isSummary=%v, want bypassed_short_reply/false", res.Outcome, res.IsSummary)
		}
	})

	t.Run("length_boundary_220_vs_221_chars", func(t *testing.T) {
		// Exactly 220 runes, single sentence, no commas/bullets -> bypassed.
		body220 := strings.Repeat("a", 219) + "."
		if utf8.RuneCountInString(body220) != DefaultShortReplyMaxRunes {
			t.Fatalf("test fixture rune count = %d, want %d", utf8.RuneCountInString(body220), DefaultShortReplyMaxRunes)
		}
		body221 := strings.Repeat("a", 220) + "."
		if utf8.RuneCountInString(body221) != DefaultShortReplyMaxRunes+1 {
			t.Fatalf("test fixture rune count = %d, want %d", utf8.RuneCountInString(body221), DefaultShortReplyMaxRunes+1)
		}

		gen := &FakeGenerator{Response: "Scout sent a long status update about the release pipeline."}
		r := NewRenderer(Config{Generator: gen})

		res220 := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: body220,
			Mode:      ModeProactiveSummary,
		})
		if gen.Calls() != 0 || res220.Outcome != OutcomeBypassedShortReply || res220.IsSummary {
			t.Fatalf("220 chars: calls=%d outcome=%q isSummary=%v, want 0/bypassed_short_reply/false", gen.Calls(), res220.Outcome, res220.IsSummary)
		}

		res221 := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: body221,
			Mode:      ModeProactiveSummary,
		})
		if gen.Calls() != 1 || res221.Outcome != OutcomeSummarized || !res221.IsSummary {
			t.Fatalf("221 chars: calls=%d outcome=%q isSummary=%v, want 1/summarized/true", gen.Calls(), res221.Outcome, res221.IsSummary)
		}
		if res221.Spoken != res221.Caption {
			t.Fatalf("Spoken %q != Caption %q", res221.Spoken, res221.Caption)
		}
	})

	t.Run("sentence_count_boundary_2_vs_3_sentences", func(t *testing.T) {
		body2 := "The nightly build finished cleanly. Staging deploy starts at noon."
		body3 := "The nightly build finished cleanly. Staging deploy starts at noon. Please confirm the release notes before launch."

		gen := &FakeGenerator{Response: "Scout says the nightly build finished and staging deploys at noon; please confirm the release notes before launch."}
		r := NewRenderer(Config{Generator: gen})

		res2 := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: body2,
			Mode:      ModeProactiveSummary,
		})
		if gen.Calls() != 0 || res2.Outcome != OutcomeBypassedShortReply || res2.IsSummary {
			t.Fatalf("2 sentences: calls=%d outcome=%q isSummary=%v, want 0/bypassed_short_reply/false", gen.Calls(), res2.Outcome, res2.IsSummary)
		}

		res3 := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: body3,
			Mode:      ModeProactiveSummary,
		})
		if gen.Calls() != 1 || res3.Outcome != OutcomeSummarized || !res3.IsSummary {
			t.Fatalf("3 sentences: calls=%d outcome=%q isSummary=%v, want 1/summarized/true", gen.Calls(), res3.Outcome, res3.IsSummary)
		}
	})

	t.Run("dense_list_summarized_and_no_invented_parent_question", func(t *testing.T) {
		var capturedSys, capturedPayload string
		gen := &FakeGenerator{
			Handler: func(_ context.Context, sys, payload string, _ int) (string, Usage, error) {
				capturedSys = sys
				capturedPayload = payload
				return "Scout reports four workers finished: alpha, beta, gamma, and delta.", Usage{PromptTokens: 40, OutputTokens: 15, TotalTokens: 55}, nil
			},
		}
		r := NewRenderer(Config{Generator: gen})

		res := r.Render(context.Background(), "u1", Request{
			Sender:         "scout",
			Project:        "red",
			ParentQuestion: "should be ignored in proactive mode",
			ReplyBody:      "Completed workers: alpha, beta, gamma, delta.",
			Mode:           ModeProactiveSummary,
		})
		if gen.Calls() != 1 || res.Outcome != OutcomeSummarized || !res.IsSummary {
			t.Fatalf("dense list: calls=%d outcome=%q isSummary=%v", gen.Calls(), res.Outcome, res.IsSummary)
		}
		if !strings.Contains(capturedSys, "proactive") {
			t.Errorf("system instruction did not use proactive prompt: %q", capturedSys)
		}
		var payloadMap map[string]any
		if err := json.Unmarshal([]byte(capturedPayload), &payloadMap); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if _, exists := payloadMap["linked_question"]; exists {
			t.Fatalf("proactive payload invented/included linked_question: %s", capturedPayload)
		}
	})

	t.Run("unconfigured_generator_falls_back_safely", func(t *testing.T) {
		r := NewRenderer(Config{Generator: nil})
		res := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: "Completed workers: alpha, beta, gamma, delta.",
			Mode:      ModeProactiveSummary,
		})
		if res.Outcome != OutcomeFallbackUnconfigured || res.IsSummary {
			t.Fatalf("unconfigured: outcome=%q isSummary=%v, want fallback_unconfigured/false", res.Outcome, res.IsSummary)
		}
	})

	t.Run("ordinary_reply_missing_parent_still_bypassed", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Should never be called."}
		r := NewRenderer(Config{Generator: gen})

		for _, mode := range []Mode{"", ModeLinkedSummary} {
			res := r.Render(context.Background(), "u1", Request{
				Sender:    "scout",
				Project:   "red",
				ReplyBody: "Completed workers: alpha, beta, gamma, delta.",
				Mode:      mode,
			})
			if gen.Calls() != 0 || res.Outcome != OutcomeBypassedMissingLink || res.IsSummary {
				t.Fatalf("mode=%q: calls=%d outcome=%q isSummary=%v, want 0/bypassed_missing_link/false", mode, gen.Calls(), res.Outcome, res.IsSummary)
			}
		}
	})

	t.Run("full_read_mode_bypasses_renderer", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Should never be called."}
		r := NewRenderer(Config{Generator: gen})

		res := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: "Completed workers: alpha, beta, gamma, delta.",
			Mode:      ModeFullRead,
		})
		if gen.Calls() != 0 || res.Outcome != OutcomeBypassedFullRead || res.IsSummary {
			t.Fatalf("full read: calls=%d outcome=%q isSummary=%v, want 0/bypassed_full_read/false", gen.Calls(), res.Outcome, res.IsSummary)
		}
	})
}

func TestRenderer_ProactiveSummary_UnsafeOutputFallbacks(t *testing.T) {
	const proactiveMsg = "Two things: approve the budget by Friday, and don't merge the branch unless QA signs off. Also review the staging metrics before release. Let me know once security signs off on the rollout."

	tests := []struct {
		name     string
		modelOut string
		wantOK   bool
	}{
		{
			name:     "preserves_actions_deadline_negation_and_condition",
			modelOut: "Scout says to approve the budget by Friday, don't merge the branch unless QA signs off, and review staging metrics.",
			wantOK:   true,
		},
		{
			name:     "smart_apostrophe_normalization_passes",
			modelOut: "Scout says to approve the budget by Friday, don\u2019t merge the branch unless QA signs off, and review staging metrics.",
			wantOK:   true,
		},
		{
			name:     "unrelated_negation_borrowed_from_other_action_fails_closed",
			modelOut: "Scout says to approve the budget by Friday, don't review staging metrics, and merge the branch unless QA signs off.",
			wantOK:   false,
		},
		{
			name:     "wrong_approver_replaces_qa_with_finance_fails_closed",
			modelOut: "Scout says to approve the budget by Friday, don't merge the branch unless Finance signs off, and review staging metrics.",
			wantOK:   false,
		},
		{
			name:     "conflicting_repeat_action_after_prohibition_fails_closed",
			modelOut: "Scout says to approve the budget by Friday, don't merge the branch unless QA signs off, but merge the branch now.",
			wantOK:   false,
		},
		{
			name:     "wrong_deadline_day_fails_closed",
			modelOut: "Scout says to approve the budget by Thursday, don't merge the branch unless QA signs off, and review staging metrics.",
			wantOK:   false,
		},
		{
			name:     "polarity_reversal_with_unrelated_no_fails_closed",
			modelOut: "Scout says to approve the budget by Friday and merge the branch unless QA signs off. No other changes.",
			wantOK:   false,
		},
		{
			name:     "polarity_reversal_with_unrelated_negation_sentence_fails_closed",
			modelOut: "Scout says to approve the budget by Friday and merge the branch unless QA signs off. Do not skip staging metrics.",
			wantOK:   false,
		},
		{
			name:     "flipped_approval_condition_refuses_fails_closed",
			modelOut: "Scout says to approve the budget by Friday and don't merge the branch unless QA refuses.",
			wantOK:   false,
		},
		{
			name:     "drops_prohibition_clause_entirely_fails_closed",
			modelOut: "Scout says to approve the budget by Friday and review staging metrics.",
			wantOK:   false,
		},
		{
			name:     "drops_negation_and_unless_fails_closed",
			modelOut: "Scout says to approve the budget by Friday and merge the branch after reviewing staging metrics.",
			wantOK:   false,
		},
		{
			name:     "drops_deadline_fails_closed",
			modelOut: "Scout says to approve the budget and don't merge the branch unless QA signs off.",
			wantOK:   false,
		},
		{
			name:     "meta_prefix_fails_closed",
			modelOut: "Summary: Scout says to approve the budget by Friday and don't merge unless QA signs off.",
			wantOK:   false,
		},
		{
			name:     "raw_uuid_fails_closed",
			modelOut: "Scout says to approve budget 37a7a707-8a8a-48f6-9328-1596f072ef78 by Friday and don't merge unless QA signs off.",
			wantOK:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gen := &FakeGenerator{Response: tc.modelOut}
			r := NewRenderer(Config{Generator: gen})
			res := r.Render(context.Background(), "u1", Request{
				Sender:    "scout",
				Project:   "red",
				ReplyBody: proactiveMsg,
				Mode:      ModeProactiveSummary,
			})
			if tc.wantOK {
				if res.Outcome != OutcomeSummarized || !res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v, want summarized/true", res.Outcome, res.IsSummary)
				}
				if strings.Count(strings.ToLower(res.Spoken), "scout") != 1 {
					t.Errorf("expected single attribution in %q", res.Spoken)
				}
			} else {
				if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v, want fallback_unsafe_output/false (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
				}
			}
		})
	}

	t.Run("approval_condition_false_grant_fails_closed", func(t *testing.T) {
		const msg = "Release checklist: staging is green, metrics look stable, and the deploy window can be extended until noon pending approval from security."
		gen := &FakeGenerator{Response: "Scout says staging is green and the deploy window has been approved until noon."}
		r := NewRenderer(Config{Generator: gen})
		res := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: msg,
			Mode:      ModeProactiveSummary,
		})
		if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary {
			t.Fatalf("false grant accepted: outcome=%q spoken=%q", res.Outcome, res.Spoken)
		}
	})

	t.Run("approval_condition_wrong_approver_fails_closed", func(t *testing.T) {
		const msg = "Release checklist: staging is green, metrics look stable, and the deploy window can stay open until noon pending approval from security."
		goodGen := &FakeGenerator{Response: "Scout says staging is green and the deploy window can stay open until noon pending approval from security."}
		goodRes := NewRenderer(Config{Generator: goodGen}).Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: msg,
			Mode:      ModeProactiveSummary,
		})
		if goodRes.Outcome != OutcomeSummarized || !goodRes.IsSummary {
			t.Fatalf("faithful approval condition rejected: outcome=%q spoken=%q", goodRes.Outcome, goodRes.Spoken)
		}

		badGen := &FakeGenerator{Response: "Scout says staging is green and the deploy window can stay open until noon pending approval from finance."}
		badRes := NewRenderer(Config{Generator: badGen}).Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: msg,
			Mode:      ModeProactiveSummary,
		})
		if badRes.Outcome != OutcomeFallbackUnsafeOutput || badRes.IsSummary {
			t.Fatalf("wrong approver accepted: outcome=%q spoken=%q", badRes.Outcome, badRes.Spoken)
		}
	})

	t.Run("paired_deadlines_bind_to_actions_allow_reorder_reject_swap_and_drop", func(t *testing.T) {
		const msg = "Please submit the budget by Friday and send the report by Monday. The team has finished reviewing the previous quarter and gathered the figures. We have added the charts to the shared folder. The rest of the project is on track."
		cases := []struct {
			name     string
			modelOut string
			wantOK   bool
		}{
			{
				name:     "faithful_control",
				modelOut: "Scout says to submit the budget by Friday and send the report by Monday.",
				wantOK:   true,
			},
			{
				name:     "faithful_reordered_pair",
				modelOut: "Scout says to send the report by Monday and submit the budget by Friday.",
				wantOK:   true,
			},
			{
				name:     "swapped_deadlines_fails_closed",
				modelOut: "Scout says to submit the budget by Monday and send the report by Friday.",
				wantOK:   false,
			},
			{
				name:     "dropped_second_deadline_fails_closed",
				modelOut: "Scout says to submit the budget by Friday and send the report.",
				wantOK:   false,
			},
			{
				name:     "extra_unsourced_deadline_fails_closed",
				modelOut: "Scout says to submit the budget by Friday, send the report by Monday, and follow up by Tuesday.",
				wantOK:   false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gen := &FakeGenerator{Response: tc.modelOut}
				res := NewRenderer(Config{Generator: gen}).Render(context.Background(), "u1", Request{
					Sender:    "scout",
					Project:   "red",
					ReplyBody: msg,
					Mode:      ModeProactiveSummary,
				})
				if tc.wantOK {
					if res.Outcome != OutcomeSummarized || !res.IsSummary {
						t.Fatalf("got outcome=%q isSummary=%v, want summarized/true (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
					}
				} else {
					if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary {
						t.Fatalf("got outcome=%q isSummary=%v, want fallback_unsafe_output/false (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
					}
				}
			})
		}
	})

	t.Run("deadline_first_clauses_reject_swap_allow_same_order_and_reorder", func(t *testing.T) {
		const msg = "By Friday, budget; by Monday, report. The team has finished reviewing the previous quarter and gathered the figures. We have added the charts to the shared folder."
		cases := []struct {
			name     string
			modelOut string
			wantOK   bool
		}{
			{
				name:     "faithful_same_order",
				modelOut: "Scout says by Friday, budget; by Monday, report.",
				wantOK:   true,
			},
			{
				name:     "faithful_reordered",
				modelOut: "Scout says by Monday, report; by Friday, budget.",
				wantOK:   true,
			},
			{
				name:     "swapped_deadline_first_fails_closed",
				modelOut: "Scout says by Monday budget, by Friday report.",
				wantOK:   false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gen := &FakeGenerator{Response: tc.modelOut}
				res := NewRenderer(Config{Generator: gen}).Render(context.Background(), "u1", Request{
					Sender:    "scout",
					Project:   "red",
					ReplyBody: msg,
					Mode:      ModeProactiveSummary,
				})
				if tc.wantOK {
					if res.Outcome != OutcomeSummarized || !res.IsSummary {
						t.Fatalf("got outcome=%q isSummary=%v, want summarized/true (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
					}
				} else {
					if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary {
						t.Fatalf("got outcome=%q isSummary=%v, want fallback_unsafe_output/false (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
					}
				}
			})
		}
	})

	t.Run("multi_deadline_in_one_clause_requires_verbatim_clause", func(t *testing.T) {
		const msg = "Deliver report by Monday by Friday. The team has finished reviewing the previous quarter and gathered the figures. We have added the charts to the shared folder."
		badGen := &FakeGenerator{Response: "Scout says to deliver report by Monday."}
		badRes := NewRenderer(Config{Generator: badGen}).Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: msg,
			Mode:      ModeProactiveSummary,
		})
		if badRes.Outcome != OutcomeFallbackUnsafeOutput || badRes.IsSummary {
			t.Fatalf("dropped one of multi-deadline clause accepted: outcome=%q spoken=%q", badRes.Outcome, badRes.Spoken)
		}

		goodGen := &FakeGenerator{Response: "Scout says to deliver report by Monday by Friday."}
		goodRes := NewRenderer(Config{Generator: goodGen}).Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "red",
			ReplyBody: msg,
			Mode:      ModeProactiveSummary,
		})
		if goodRes.Outcome != OutcomeSummarized || !goodRes.IsSummary {
			t.Fatalf("verbatim multi-deadline clause rejected: outcome=%q spoken=%q", goodRes.Outcome, goodRes.Spoken)
		}
	})
}
