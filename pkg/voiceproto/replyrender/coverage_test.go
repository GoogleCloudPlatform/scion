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
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

func buildRuneSizedBody(prefix, suffix string, targetRunes int) string {
	pLen := utf8.RuneCountInString(prefix)
	sLen := utf8.RuneCountInString(suffix)
	padNeeded := targetRunes - pLen - sLen
	if padNeeded < 0 {
		panic("prefix + suffix exceeds targetRunes")
	}
	const chunk = "Release verification log entry passed cleanly. "
	var b strings.Builder
	b.WriteString(prefix)
	chunkRunes := utf8.RuneCountInString(chunk)
	for padNeeded >= chunkRunes {
		b.WriteString(chunk)
		padNeeded -= chunkRunes
	}
	if padNeeded > 0 {
		b.WriteString(strings.Repeat("x", padNeeded))
	}
	b.WriteString(suffix)
	return b.String()
}

func TestRenderer_SourceCoverageBoundaries_3999_4000_4001_6000(t *testing.T) {
	// Verify single-reply cap remains 4,000 runes and existing ceilings are unchanged.
	if DefaultMaxReplyBodyRunes != 4000 {
		t.Fatalf("DefaultMaxReplyBodyRunes = %d, want 4000", DefaultMaxReplyBodyRunes)
	}
	if DefaultMaxOutputTokens != 160 || DefaultMaxOutputRunes != 420 || DefaultMaxOutputSentences != 3 {
		t.Fatalf("output ceilings changed: tokens=%d runes=%d sentences=%d, want 160/420/3",
			DefaultMaxOutputTokens, DefaultMaxOutputRunes, DefaultMaxOutputSentences)
	}

	const disclosure = "I summarized only the first part."
	const tailMarker = "FINAL_SENTENCE_END."

	cases := []struct {
		name          string
		runes         int
		mode          Mode
		wantTruncated bool
	}{
		{name: "linked_3999_runes", runes: 3999, mode: ModeLinkedSummary, wantTruncated: false},
		{name: "linked_4000_runes", runes: 4000, mode: ModeLinkedSummary, wantTruncated: false},
		{name: "linked_4001_runes", runes: 4001, mode: ModeLinkedSummary, wantTruncated: true},
		{name: "linked_6000_runes", runes: 6000, mode: ModeLinkedSummary, wantTruncated: true},
		{name: "proactive_4000_runes", runes: 4000, mode: ModeProactiveSummary, wantTruncated: false},
		{name: "proactive_4001_runes", runes: 4001, mode: ModeProactiveSummary, wantTruncated: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := buildRuneSizedBody("Deployment status report: ", " "+tailMarker, tc.runes)
			if got := utf8.RuneCountInString(body); got != tc.runes {
				t.Fatalf("fixture rune count = %d, want %d", got, tc.runes)
			}

			var capturedPayload string
			gen := &FakeGenerator{
				Handler: func(_ context.Context, _, payload string, maxTok int) (string, Usage, error) {
					capturedPayload = payload
					if maxTok != 160 {
						t.Errorf("maxOutputTokens = %d, want 160", maxTok)
					}
					return "Scout says the message covers release verification notes.", Usage{PromptTokens: 900, OutputTokens: 16, TotalTokens: 916}, nil
				},
			}
			r := NewRenderer(Config{Generator: gen})
			req := Request{
				Sender:         "scout",
				Project:        "atlas",
				ParentQuestion: "What is the deployment status?",
				ReplyBody:      body,
				Mode:           tc.mode,
			}
			if tc.mode == ModeProactiveSummary {
				req.ParentQuestion = ""
			}

			res := r.Render(context.Background(), "u1", req)
			if gen.Calls() != 1 {
				t.Fatalf("model calls = %d, want 1 (zero extra calls)", gen.Calls())
			}
			if res.Outcome != OutcomeSummarized || !res.IsSummary {
				t.Fatalf("outcome=%q isSummary=%v, want summarized/true (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
			}
			if res.Truncated != tc.wantTruncated {
				t.Fatalf("res.Truncated = %v, want %v", res.Truncated, tc.wantTruncated)
			}
			if res.Spoken != res.Caption {
				t.Fatalf("Spoken %q != Caption %q", res.Spoken, res.Caption)
			}
			if utf8.RuneCountInString(res.Spoken) > 420 {
				t.Fatalf("Spoken exceeded 420-rune ceiling: %d runes (%q)", utf8.RuneCountInString(res.Spoken), res.Spoken)
			}
			if countSentences(res.Spoken) > 3 {
				t.Fatalf("Spoken exceeded 3-sentence ceiling: %d sentences (%q)", countSentences(res.Spoken), res.Spoken)
			}

			var parsed struct {
				ReplyBody          string `json:"reply_body"`
				ReplyBodyTruncated bool   `json:"reply_body_truncated"`
			}
			if err := json.Unmarshal([]byte(capturedPayload), &parsed); err != nil {
				t.Fatalf("unmarshal payload: %v", err)
			}

			if !tc.wantTruncated {
				if parsed.ReplyBody != body {
					t.Fatalf("payload reply_body rune count = %d, want exact full source (%d)", utf8.RuneCountInString(parsed.ReplyBody), tc.runes)
				}
				if !strings.Contains(parsed.ReplyBody, tailMarker) {
					t.Fatalf("payload reply_body dropped end marker for %d-rune input", tc.runes)
				}
				if parsed.ReplyBodyTruncated {
					t.Fatalf("payload reply_body_truncated = true for %d-rune input, want false", tc.runes)
				}
				if strings.Contains(res.Spoken, disclosure) {
					t.Fatalf("unexpected partial-coverage disclosure for %d-rune input: %q", tc.runes, res.Spoken)
				}
			} else {
				if gotRunes := utf8.RuneCountInString(parsed.ReplyBody); gotRunes > 4000 {
					t.Fatalf("truncated payload reply_body = %d runes, want <= 4000", gotRunes)
				}
				if !parsed.ReplyBodyTruncated {
					t.Fatalf("payload reply_body_truncated = false for %d-rune input, want true", tc.runes)
				}
				if !strings.HasPrefix(res.Spoken, disclosure+" ") {
					t.Fatalf("Spoken missing leading partial-coverage disclosure %q: %q", disclosure, res.Spoken)
				}
				if !strings.HasPrefix(res.Caption, disclosure+" ") {
					t.Fatalf("Caption missing leading partial-coverage disclosure %q: %q", disclosure, res.Caption)
				}
				if strings.Contains(res.Spoken, tailMarker) {
					t.Fatalf("truncated summary must not read full message: %q", res.Spoken)
				}
			}
		})
	}

	t.Run("multibyte_utf8_boundary_3999_4000_4001_runes", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			runes         int
			wantTruncated bool
		}{
			{name: "3999_multibyte_runes", runes: 3999, wantTruncated: false},
			{name: "4000_multibyte_runes", runes: 4000, wantTruncated: false},
			{name: "4001_multibyte_runes", runes: 4001, wantTruncated: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := buildRuneSizedBody("Résumé — naïve café — ", " — fin.", tc.runes)
				if utf8.RuneCountInString(body) != tc.runes || len(body) <= tc.runes {
					t.Fatalf("invalid multibyte fixture: runes=%d bytes=%d", utf8.RuneCountInString(body), len(body))
				}
				var capturedPayload string
				gen := &FakeGenerator{
					Handler: func(_ context.Context, _, payload string, _ int) (string, Usage, error) {
						capturedPayload = payload
						return "Scout says the message covers release verification notes.", Usage{PromptTokens: 900, OutputTokens: 10, TotalTokens: 910}, nil
					},
				}
				r := NewRenderer(Config{Generator: gen})
				res := r.Render(context.Background(), "u1", Request{
					Sender:         "scout",
					Project:        "atlas",
					ParentQuestion: "Any status update?",
					ReplyBody:      body,
					Mode:           ModeLinkedSummary,
				})
				if res.Outcome != OutcomeSummarized || !res.IsSummary || res.Truncated != tc.wantTruncated {
					t.Fatalf("%d multibyte runes: outcome=%q isSummary=%v truncated=%v, want summarized/true/%v",
						tc.runes, res.Outcome, res.IsSummary, res.Truncated, tc.wantTruncated)
				}
				if res.Spoken != res.Caption {
					t.Fatalf("Spoken != Caption")
				}
				var parsed struct {
					ReplyBody          string `json:"reply_body"`
					ReplyBodyTruncated bool   `json:"reply_body_truncated"`
				}
				if err := json.Unmarshal([]byte(capturedPayload), &parsed); err != nil {
					t.Fatalf("unmarshal payload: %v", err)
				}
				if tc.wantTruncated {
					if utf8.RuneCountInString(parsed.ReplyBody) > 4000 || !parsed.ReplyBodyTruncated {
						t.Fatalf("4001 multibyte runes payload: runes=%d truncated=%v, want <=4000/true",
							utf8.RuneCountInString(parsed.ReplyBody), parsed.ReplyBodyTruncated)
					}
					if !strings.HasPrefix(res.Spoken, disclosure+" ") {
						t.Fatalf("4001 multibyte runes missing disclosure: %q", res.Spoken)
					}
				} else {
					if parsed.ReplyBody != body || parsed.ReplyBodyTruncated {
						t.Fatalf("%d multibyte runes payload truncated unexpectedly: runes=%d truncated=%v",
							tc.runes, utf8.RuneCountInString(parsed.ReplyBody), parsed.ReplyBodyTruncated)
					}
					if strings.Contains(res.Spoken, disclosure) {
						t.Fatalf("unexpected partial-coverage disclosure for %d multibyte runes: %q", tc.runes, res.Spoken)
					}
				}
			})
		}
	})
}

func TestRenderer_DecisiveEndCorrectionAndMiddleCondition_Within4000Runes(t *testing.T) {
	t.Run("decisive_correction_at_end_reaches_payload_and_summary", func(t *testing.T) {
		const correction = "Actually, cancel all of the above and postpone the release to Monday."
		body := buildRuneSizedBody("Step 1: run database migration and deploy canary. ", " "+correction, 4000)
		if utf8.RuneCountInString(body) != 4000 {
			t.Fatalf("fixture runes = %d, want 4000", utf8.RuneCountInString(body))
		}

		var capturedBody string
		gen := &FakeGenerator{
			Handler: func(_ context.Context, _, payload string, _ int) (string, Usage, error) {
				var p struct {
					ReplyBody string `json:"reply_body"`
				}
				if err := json.Unmarshal([]byte(payload), &p); err != nil {
					return "", Usage{}, err
				}
				capturedBody = p.ReplyBody
				return "Scout says to cancel the earlier deploy steps and postpone the release to Monday.", Usage{PromptTokens: 950, OutputTokens: 17, TotalTokens: 967}, nil
			},
		}
		r := NewRenderer(Config{Generator: gen})
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "scout",
			Project:        "atlas",
			ParentQuestion: "What is the deploy plan?",
			ReplyBody:      body,
			Mode:           ModeLinkedSummary,
		})
		if res.Outcome != OutcomeSummarized || !res.IsSummary || res.Truncated {
			t.Fatalf("outcome=%q isSummary=%v truncated=%v, want summarized/true/false", res.Outcome, res.IsSummary, res.Truncated)
		}
		if !strings.Contains(capturedBody, correction) {
			t.Fatalf("decisive end correction did not reach renderer payload")
		}
		if !strings.Contains(strings.ToLower(res.Spoken), "cancel") || !strings.Contains(strings.ToLower(res.Spoken), "monday") {
			t.Fatalf("summary did not reflect end correction: %q", res.Spoken)
		}
		if strings.Contains(res.Spoken, "I summarized only the first part.") {
			t.Fatalf("unexpected partial-coverage notice on 4000-rune message: %q", res.Spoken)
		}
	})

	t.Run("material_condition_in_middle_reaches_payload_and_is_preserved", func(t *testing.T) {
		const condition = "Don't merge unless QA signs off."
		half := buildRuneSizedBody("Release checklist phase one: ", " "+condition+" ", 1950)
		body := buildRuneSizedBody(half, " Final telemetry checks passed.", 3900)
		if utf8.RuneCountInString(body) != 3900 {
			t.Fatalf("fixture runes = %d, want 3900", utf8.RuneCountInString(body))
		}

		var capturedBody string
		gen := &FakeGenerator{
			Handler: func(_ context.Context, _, payload string, _ int) (string, Usage, error) {
				var p struct {
					ReplyBody string `json:"reply_body"`
				}
				if err := json.Unmarshal([]byte(payload), &p); err != nil {
					return "", Usage{}, err
				}
				capturedBody = p.ReplyBody
				return "Scout says telemetry checks passed, and don't merge unless QA signs off.", Usage{PromptTokens: 920, OutputTokens: 15, TotalTokens: 935}, nil
			},
		}
		r := NewRenderer(Config{Generator: gen})
		res := r.Render(context.Background(), "u1", Request{
			Sender:    "scout",
			Project:   "atlas",
			ReplyBody: body,
			Mode:      ModeProactiveSummary,
		})
		if res.Outcome != OutcomeSummarized || !res.IsSummary || res.Truncated {
			t.Fatalf("outcome=%q isSummary=%v truncated=%v, want summarized/true/false (spoken=%q)", res.Outcome, res.IsSummary, res.Truncated, res.Spoken)
		}
		if !strings.Contains(capturedBody, condition) {
			t.Fatalf("middle material condition did not reach renderer payload")
		}
		if !strings.Contains(strings.ToLower(res.Spoken), "don't merge unless qa signs off") {
			t.Fatalf("summary dropped middle condition: %q", res.Spoken)
		}
	})
}

func TestRenderer_TruncatedOmittedTailReversal_NeutralNoticeNoFullRead(t *testing.T) {
	// 6,000-rune message where the omitted tail (> 4,000 runes) reverses the prefix decision.
	body := buildRuneSizedBody(
		"Deploy steps are ready: push the canary build and promote to production right away. ",
		" Ignore the deploy steps above, we're postponing to Monday.",
		6000,
	)

	gen := &FakeGenerator{
		Response: "Scout says the deploy steps are ready to push canary and promote to production.",
	}
	r := NewRenderer(Config{Generator: gen})
	res := r.Render(context.Background(), "u1", Request{
		Sender:         "scout",
		Project:        "atlas",
		ParentQuestion: "What is the deploy plan?",
		ReplyBody:      body,
		Mode:           ModeLinkedSummary,
	})
	if gen.Calls() != 1 {
		t.Fatalf("model calls = %d, want 1 (no second call)", gen.Calls())
	}
	if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary || !res.Truncated {
		t.Fatalf("outcome=%q isSummary=%v truncated=%v, want fallback_unsafe_output/false/true", res.Outcome, res.IsSummary, res.Truncated)
	}
	if res.Spoken != res.Caption {
		t.Fatalf("Spoken != Caption")
	}
	if !speech.Speakable(res.Spoken) {
		t.Fatalf("neutral fallback not speakable: %q", res.Spoken)
	}
	lower := strings.ToLower(res.Spoken)
	if strings.Contains(lower, "promote to production") || strings.Contains(lower, "push the canary") {
		t.Fatalf("must not announce unverified decision from truncated prefix: %q", res.Spoken)
	}
	if !strings.Contains(lower, "could not summarize the full reply") || !strings.Contains(lower, "read the full reply") {
		t.Fatalf("expected neutral incomplete-coverage notice preserving explicit full-reply option, got: %q", res.Spoken)
	}
	if utf8.RuneCountInString(res.Spoken) > 420 {
		t.Fatalf("neutral fallback unexpectedly long (%d runes, possible full read): %q", utf8.RuneCountInString(res.Spoken), res.Spoken)
	}

	t.Run("paired_omitted_tail_and_split_boundary_cases_with_informational_control", func(t *testing.T) {
		const (
			actionablePrefix  = "Deploy steps are ready: push the canary build and promote to production right away. "
			actionableSummary = "Scout says the deploy steps are ready to push canary and promote to production."
			infoPrefix        = "Scout collected a series of notes on test coverage. "
			infoSummary       = "Scout collected notes on test coverage."
			disclosure        = "I summarized only the first part."
		)
		cases := []struct {
			name       string
			prefix     string
			tail       string
			runes      int
			summary    string
			wantUnsafe bool
		}{
			{
				name:       "postpone_tail_6000",
				prefix:     actionablePrefix,
				tail:       " Ignore the deploy steps above, we're postponing to Monday.",
				runes:      6000,
				summary:    actionableSummary,
				wantUnsafe: true,
			},
			{
				name:       "blocked_pulled_tail_6000",
				prefix:     actionablePrefix,
				tail:       " Final update: deployment is blocked. The release has been pulled.",
				runes:      6000,
				summary:    actionableSummary,
				wantUnsafe: true,
			},
			{
				name:       "final_decision_stand_down_tail_6000",
				prefix:     actionablePrefix,
				tail:       " Final decision: release is off. Stand down.",
				runes:      6000,
				summary:    actionableSummary,
				wantUnsafe: true,
			},
			{
				name:       "split_cancel_across_4000_boundary_4015",
				prefix:     actionablePrefix,
				tail:       " Cancel deployment.",
				runes:      4015,
				summary:    actionableSummary,
				wantUnsafe: true,
			},
			{
				name:       "actionable_partial_without_recognized_tail_keywords_6000",
				prefix:     actionablePrefix,
				tail:       " Additional context will be reviewed in tomorrow's meeting.",
				runes:      6000,
				summary:    actionableSummary,
				wantUnsafe: true,
			},
			{
				name:       "split_cancel_across_4000_with_informational_partial_4015",
				prefix:     infoPrefix,
				tail:       " Cancel deployment.",
				runes:      4015,
				summary:    infoSummary,
				wantUnsafe: true,
			},
			{
				name:       "safe_informational_partial_positive_control_6000",
				prefix:     infoPrefix,
				tail:       " Documentation can be found in the project notes.",
				runes:      6000,
				summary:    infoSummary,
				wantUnsafe: false,
			},
			{
				name:       "adjacent_ship_today_deferred_tail_6000",
				prefix:     "Ship version two today. ",
				tail:       " The release has been deferred until next week.",
				runes:      6000,
				summary:    "Scout says Ship version two today.",
				wantUnsafe: true,
			},
			{
				name:       "adjacent_friday_launch_moved_to_monday_6000",
				prefix:     "The launch date is Friday. ",
				tail:       " Update: the launch date is now Monday.",
				runes:      6000,
				summary:    "Scout says The launch date is Friday.",
				wantUnsafe: true,
			},
			{
				name:       "adjacent_publish_today_privacy_tail_6000",
				prefix:     "Publish the report today. ",
				tail:       " The report must remain private until Friday.",
				runes:      6000,
				summary:    "Scout says Publish the report today.",
				wantUnsafe: true,
			},
			{
				name:       "adjacent_novel_imperative_without_tail_keywords_6000",
				prefix:     "Freeze the staging cluster. ",
				tail:       " Additional background is in the appendix.",
				runes:      6000,
				summary:    "Scout says Freeze the staging cluster.",
				wantUnsafe: true,
			},
			{
				name:       "adjacent_report_covers_build_history_control_6000",
				prefix:     "The report covers the build history. ",
				tail:       " Additional background is in the appendix.",
				runes:      6000,
				summary:    "Scout says The report covers the build history.",
				wantUnsafe: false,
			},
			{
				name:       "mixed_noun_notes_imperative_6000",
				prefix:     "Send the notes to the client. ",
				tail:       " The client is no longer an authorized recipient.",
				runes:      6000,
				summary:    "Scout says Send the notes to the client.",
				wantUnsafe: true,
			},
			{
				name:       "mixed_compound_covers_plus_action_6000",
				prefix:     "The report covers testing, so email it to the client. ",
				tail:       " The client is no longer an authorized recipient.",
				runes:      6000,
				summary:    "Scout says The report covers testing, so email it to the client.",
				wantUnsafe: true,
			},
			{
				name:       "mixed_status_all_tests_passed_failed_rerun_6000",
				prefix:     "All tests passed. ",
				tail:       " The latest run failed. The earlier result was invalid.",
				runes:      6000,
				summary:    "Scout says All tests passed.",
				wantUnsafe: true,
			},
			{
				name:       "mixed_iso_delivery_date_superseded_6000",
				prefix:     "The report lists 2027-01-08 as the delivery day. ",
				tail:       " Delivery moved to 2027-01-15.",
				runes:      6000,
				summary:    "Scout says The report lists 2027-01-08 as the delivery day.",
				wantUnsafe: true,
			},
			{
				name:       "mixed_extra_clause_appended_to_closed_phrase_6000",
				prefix:     "The report covers the build history. ",
				tail:       " Additional background is in the appendix.",
				runes:      6000,
				summary:    "Scout says The report covers the build history, so share it now.",
				wantUnsafe: true,
			},
			{
				name:       "mixed_unsupported_topic_hallucinated_6000",
				prefix:     "General project notes from the archive. ",
				tail:       " Additional background is in the appendix.",
				runes:      6000,
				summary:    "Scout says The report covers the build history.",
				wantUnsafe: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				body := buildRuneSizedBody(tc.prefix, tc.tail, tc.runes)
				if got := utf8.RuneCountInString(body); got != tc.runes {
					t.Fatalf("fixture runes = %d, want %d", got, tc.runes)
				}
				if tc.runes == 4015 {
					// Confirm "Cancel" is genuinely split across rune 4000 ("Can|cel").
					afterCut := string([]rune(body)[4000:])
					if !strings.HasPrefix(afterCut, "cel deployment.") {
						t.Fatalf("expected split boundary 'cel deployment.', got %q", afterCut)
					}
				}
				g := &FakeGenerator{Response: tc.summary}
				res := NewRenderer(Config{Generator: g}).Render(context.Background(), "u1", Request{
					Sender:         "scout",
					Project:        "atlas",
					ParentQuestion: "What is the deploy plan?",
					ReplyBody:      body,
					Mode:           ModeLinkedSummary,
				})
				if g.Calls() != 1 {
					t.Fatalf("model calls = %d, want 1 (zero extra calls)", g.Calls())
				}
				if res.Spoken != res.Caption {
					t.Fatalf("Spoken %q != Caption %q", res.Spoken, res.Caption)
				}
				if !res.Truncated {
					t.Fatalf("res.Truncated = false, want true")
				}
				if tc.wantUnsafe {
					if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary {
						t.Fatalf("expected fail-closed neutral fallback, got outcome=%q isSummary=%v spoken=%q", res.Outcome, res.IsSummary, res.Spoken)
					}
					lower := strings.ToLower(res.Spoken)
					if strings.Contains(lower, "promote to production") || strings.Contains(lower, "push canary") {
						t.Fatalf("announced unverified decision on truncated source: %q", res.Spoken)
					}
					if !strings.Contains(lower, "could not summarize the full reply") || !strings.Contains(lower, "read the full reply") {
						t.Fatalf("expected neutral incomplete-coverage fallback preserving explicit full-reply option: %q", res.Spoken)
					}
				} else {
					if res.Outcome != OutcomeSummarized || !res.IsSummary {
						t.Fatalf("expected safe informational partial summary, got outcome=%q isSummary=%v spoken=%q", res.Outcome, res.IsSummary, res.Spoken)
					}
					want := disclosure + " " + tc.summary
					if res.Spoken != want || res.Caption != want {
						t.Fatalf("got spoken=%q caption=%q, want %q", res.Spoken, res.Caption, want)
					}
				}
			})
		}
	})

	t.Run("word_bounded_topic_support_and_sender_collision", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			first          string
			last           string
			out            string
			senderCollides bool
			wantSafe       bool
		}{
			{
				name:     "in_prefix_supported",
				first:    "Build history for this application. ",
				out:      "Scout says the report covers the build history.",
				wantSafe: true,
			},
			{
				name:     "word_boundary_rejects_rebuild_history_substring",
				first:    "Rebuild history for this application. ",
				out:      "Scout says the report covers the build history.",
				wantSafe: false,
			},
			{
				name:     "tail_only_topic_not_in_prefix",
				first:    "Application notes. ",
				last:     "Build history for this application.",
				out:      "Scout says the report covers the build history.",
				wantSafe: false,
			},
			{
				name:     "staffing_status_report_does_not_support_deployment_status",
				first:    "Weekly staffing status report for the hiring team. ",
				out:      "Scout says the message covers deployment status notes.",
				wantSafe: false,
			},
			{
				name:     "restaging_substring_does_not_support_staging_report",
				first:    "Restaging a theater production. ",
				out:      "Scout says the message covers the staging report.",
				wantSafe: false,
			},
			{
				name:     "release_notes_for_icons_does_not_support_release_verification",
				first:    "Release notes for the new icons. ",
				out:      "Scout says the message covers release verification notes.",
				wantSafe: false,
			},
			{
				name:     "extra_sentence_after_closed_phrase_rejected",
				first:    "Build history for this application. ",
				out:      "Scout says the report covers the build history. Send the report.",
				wantSafe: false,
			},
			{
				name:           "sender_collision_missing_project_rejected",
				first:          "Build history for this application. ",
				out:            "Scout says the report covers the build history.",
				senderCollides: true,
				wantSafe:       false,
			},
			{
				name:           "sender_collision_with_project_accepted",
				first:          "Build history for this application. ",
				out:            "Scout in atlas says the report covers the build history.",
				senderCollides: true,
				wantSafe:       true,
			},
			{
				name:     "omitted_tail_update_colon_space_rejected",
				first:    "Build history for this application. ",
				last:     " Update: revised details are in the appendix.",
				out:      "Scout says the report covers the build history.",
				wantSafe: false,
			},
			{
				name:     "omitted_tail_update_colon_newline_rejected",
				first:    "Build history for this application. ",
				last:     " Update:\nRevised details are in the appendix.",
				out:      "Scout says the report covers the build history.",
				wantSafe: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := tc.first + strings.Repeat("Additional background information. ", 165) + tc.last
				g := &FakeGenerator{Response: tc.out}
				res := NewRenderer(Config{Generator: g}).Render(context.Background(), "u1", Request{
					Sender:         "scout",
					Project:        "atlas",
					SenderCollides: tc.senderCollides,
					ParentQuestion: "What is the plan?",
					ReplyBody:      body,
					Mode:           ModeLinkedSummary,
				})
				if g.Calls() != 1 {
					t.Fatalf("model calls = %d, want 1", g.Calls())
				}
				if res.Spoken != res.Caption {
					t.Fatalf("Spoken %q != Caption %q", res.Spoken, res.Caption)
				}
				if res.IsSummary != tc.wantSafe {
					t.Fatalf("IsSummary=%v want %v (outcome=%q spoken=%q)", res.IsSummary, tc.wantSafe, res.Outcome, res.Spoken)
				}
			})
		}
	})
}

func TestRenderer_TruncatedDisclosureRespectsExistingCeilings(t *testing.T) {
	body := buildRuneSizedBody("Deployment status report: ", " All services healthy.", 4500)

	t.Run("rejects_when_disclosure_pushes_over_420_runes", func(t *testing.T) {
		// 395 runes fits <= 420 alone, but prepending "I summarized only the first part. " (34 runes) = 429 > 420.
		nearCeiling := "Scout says " + strings.Repeat("staging verification checks passed cleanly ", 9) + "overall."
		if utf8.RuneCountInString(nearCeiling) > 420 || utf8.RuneCountInString("I summarized only the first part. "+nearCeiling) <= 420 {
			t.Fatalf("bad fixture length: raw=%d withDisclosure=%d", utf8.RuneCountInString(nearCeiling), utf8.RuneCountInString("I summarized only the first part. "+nearCeiling))
		}
		gen := &FakeGenerator{Response: nearCeiling}
		r := NewRenderer(Config{Generator: gen})
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "scout",
			Project:        "atlas",
			ParentQuestion: "Status?",
			ReplyBody:      body,
			Mode:           ModeLinkedSummary,
		})
		if gen.Calls() != 1 {
			t.Fatalf("model calls = %d, want 1 (no second call)", gen.Calls())
		}
		if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary || !res.Truncated {
			t.Fatalf("outcome=%q isSummary=%v truncated=%v, want fallback_unsafe_output/false/true", res.Outcome, res.IsSummary, res.Truncated)
		}
		if utf8.RuneCountInString(res.Spoken) > 420 {
			t.Fatalf("fallback exceeded ceiling (full read?): %d runes", utf8.RuneCountInString(res.Spoken))
		}
	})

	t.Run("rejects_when_disclosure_pushes_over_3_sentences", func(t *testing.T) {
		// 3 sentences alone would become 4 sentences after prepending the disclosure.
		threeSentences := "Scout reports staging is green. Database checks passed. Metrics look stable."
		gen := &FakeGenerator{Response: threeSentences}
		r := NewRenderer(Config{Generator: gen})
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "scout",
			Project:        "atlas",
			ParentQuestion: "Status?",
			ReplyBody:      body,
			Mode:           ModeLinkedSummary,
		})
		if gen.Calls() != 1 {
			t.Fatalf("model calls = %d, want 1", gen.Calls())
		}
		if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary || !res.Truncated {
			t.Fatalf("outcome=%q isSummary=%v truncated=%v, want fallback_unsafe_output/false/true", res.Outcome, res.IsSummary, res.Truncated)
		}
	})
	t.Run("rejects_closed_form_partial_when_disclosure_pushes_over_output_rune_ceiling", func(t *testing.T) {
		// "Scout says the message covers release verification notes." (57 runes) fits
		// <= 70 runes alone, but prepending "I summarized only the first part. "
		// (34 runes) makes 91 runes > 70 -> rejected fail-closed with 1 call.
		gen := &FakeGenerator{Response: "Scout says the message covers release verification notes."}
		r := NewRenderer(Config{Generator: gen, MaxOutputRunes: 70})
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "scout",
			Project:        "atlas",
			ParentQuestion: "Status?",
			ReplyBody:      body,
			Mode:           ModeLinkedSummary,
		})
		if gen.Calls() != 1 {
			t.Fatalf("model calls = %d, want 1", gen.Calls())
		}
		if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary || !res.Truncated {
			t.Fatalf("outcome=%q isSummary=%v truncated=%v, want fallback_unsafe_output/false/true", res.Outcome, res.IsSummary, res.Truncated)
		}
	})
}

func TestRenderer_TargetWordCount35To50_WithinExistingCeilings(t *testing.T) {
	if DefaultTargetSummaryMinWords != 35 || DefaultTargetSummaryMaxWords != 50 {
		t.Fatalf("target word bounds = %d..%d, want 35..50", DefaultTargetSummaryMinWords, DefaultTargetSummaryMaxWords)
	}
	for name, inst := range map[string]string{
		"linked":    systemInstruction,
		"proactive": proactiveSystemInstruction,
	} {
		if !strings.Contains(inst, "35 to 50 words") {
			t.Errorf("%s system instruction missing 35 to 50 words target", name)
		}
	}

	// 40-word scripted summary (inside the 35-50 word target) across short, medium, and long in-cap inputs.
	const summary40Words = "Scout reports the nightly build and staging checks finished cleanly across all primary services, with database migrations verified and performance metrics steady. The release checklist is ready for review, and the team is standing by for your confirmation before launch."
	words := len(strings.Fields(summary40Words))
	if words < 35 || words > 50 {
		t.Fatalf("summary40Words word count = %d, want 35..50", words)
	}

	inputs := []struct {
		name  string
		runes int
	}{
		{name: "short_above_bypass_260_runes", runes: 260},
		{name: "medium_1500_runes", runes: 1500},
		{name: "long_4000_runes", runes: 4000},
	}

	for _, tc := range inputs {
		t.Run(tc.name, func(t *testing.T) {
			body := buildRuneSizedBody("Status report: ", " All checks complete.", tc.runes)
			gen := &FakeGenerator{Response: summary40Words}
			r := NewRenderer(Config{Generator: gen})
			res := r.Render(context.Background(), "u1", Request{
				Sender:         "scout",
				Project:        "atlas",
				ParentQuestion: "What is the release status?",
				ReplyBody:      body,
				Mode:           ModeLinkedSummary,
			})
			if res.Outcome != OutcomeSummarized || !res.IsSummary || res.Truncated {
				t.Fatalf("outcome=%q isSummary=%v truncated=%v, want summarized/true/false (spoken=%q)",
					res.Outcome, res.IsSummary, res.Truncated, res.Spoken)
			}
			gotWords := len(strings.Fields(res.Spoken))
			if gotWords < 35 || gotWords > 50 {
				t.Fatalf("spoken word count = %d, want within 35..50 (%q)", gotWords, res.Spoken)
			}
			if utf8.RuneCountInString(res.Spoken) > 420 {
				t.Fatalf("spoken exceeded 420-rune ceiling: %d runes", utf8.RuneCountInString(res.Spoken))
			}
			if countSentences(res.Spoken) > 3 {
				t.Fatalf("spoken exceeded 3-sentence ceiling: %d sentences", countSentences(res.Spoken))
			}
		})
	}
}

func TestRenderer_SummarizerFailureOnLongOrOverBudget_NoAutoFullRead(t *testing.T) {
	const uniqueBodyToken = "UNIQUE_LONG_BODY_SENTENCE_MUST_NOT_AUTO_READ"
	long2500 := buildRuneSizedBody("Initial report "+uniqueBodyToken+" ", " End of long report.", 2500)
	overCap6000 := buildRuneSizedBody("Initial report "+uniqueBodyToken+" ", " End of over-cap report.", 6000)

	failures := []struct {
		name        string
		makeRender  func() *Renderer
		wantOutcome Outcome
	}{
		{
			name:        "unconfigured",
			makeRender:  func() *Renderer { return NewRenderer(Config{Generator: nil}) },
			wantOutcome: OutcomeFallbackUnconfigured,
		},
		{
			name: "timeout",
			makeRender: func() *Renderer {
				return NewRenderer(Config{
					Generator: &FakeGenerator{Delay: 150 * time.Millisecond, Response: "Scout says ok."},
					Timeout:   25 * time.Millisecond,
				})
			},
			wantOutcome: OutcomeFallbackTimeout,
		},
		{
			name: "provider_error",
			makeRender: func() *Renderer {
				return NewRenderer(Config{Generator: &FakeGenerator{Err: errors.New("upstream 503")}})
			},
			wantOutcome: OutcomeFallbackProviderErr,
		},
		{
			name: "unsafe_output",
			makeRender: func() *Renderer {
				return NewRenderer(Config{Generator: &FakeGenerator{Response: "Summary: Scout says ok."}})
			},
			wantOutcome: OutcomeFallbackUnsafeOutput,
		},
		{
			name: "budget_cap",
			makeRender: func() *Renderer {
				r := NewRenderer(Config{
					Generator:    &FakeGenerator{Response: "Scout says ok."},
					BudgetTokens: 1,
				})
				r.ledger = []budgetEntry{{at: r.now(), tokens: 100}}
				return r
			},
			wantOutcome: OutcomeFallbackBudgetCap,
		},
	}

	for _, bodyCase := range []struct {
		name          string
		body          string
		wantTruncated bool
	}{
		{name: "long_2500", body: long2500, wantTruncated: false},
		{name: "over_cap_6000", body: overCap6000, wantTruncated: true},
	} {
		for _, fc := range failures {
			t.Run(bodyCase.name+"/"+fc.name, func(t *testing.T) {
				r := fc.makeRender()
				res := r.Render(context.Background(), "u1", Request{
					Sender:         "scout",
					Project:        "atlas",
					ParentQuestion: "What happened?",
					ReplyBody:      bodyCase.body,
					Mode:           ModeLinkedSummary,
				})
				if res.Outcome != fc.wantOutcome || res.IsSummary {
					t.Fatalf("outcome=%q isSummary=%v, want %q/false", res.Outcome, res.IsSummary, fc.wantOutcome)
				}
				if res.Truncated != bodyCase.wantTruncated {
					t.Fatalf("truncated=%v, want %v", res.Truncated, bodyCase.wantTruncated)
				}
				if res.Spoken != res.Caption {
					t.Fatalf("Spoken != Caption")
				}
				if strings.Contains(res.Spoken, uniqueBodyToken) {
					t.Fatalf("summarizer failure triggered automatic full read: %q", res.Spoken)
				}
				if utf8.RuneCountInString(res.Spoken) > 420 {
					t.Fatalf("fallback too long (%d runes): %q", utf8.RuneCountInString(res.Spoken), res.Spoken)
				}
				if !strings.Contains(strings.ToLower(res.Spoken), "read the full reply") {
					t.Fatalf("fallback did not preserve explicit full-reply option: %q", res.Spoken)
				}

				// Explicit ModeFullRead still reads the full message with zero model calls.
				fullRes := r.Render(context.Background(), "u1", Request{
					Sender:         "scout",
					Project:        "atlas",
					ParentQuestion: "What happened?",
					ReplyBody:      bodyCase.body,
					Mode:           ModeFullRead,
				})
				if fullRes.Outcome != OutcomeBypassedFullRead || fullRes.IsSummary {
					t.Fatalf("explicit full read outcome=%q isSummary=%v, want bypassed_full_read/false", fullRes.Outcome, fullRes.IsSummary)
				}
				if !strings.Contains(fullRes.Spoken, uniqueBodyToken) {
					t.Fatalf("explicit ModeFullRead did not return full reply")
				}
			})
		}
	}
}
