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
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

const longSyntheticReply = "No agents are pending cleanup. Historical agents from earlier runs: " +
	"`garden-planner` (2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78, /workspace/runs/2026-12-20/log.txt), " +
	"`patio-scheduler` (commit a8b4c9d), and `border-helper`. " +
	"Note: `patio-scheduler` still needs a manual log check before Friday."

func TestRenderer_PreRouterBypassesModel(t *testing.T) {
	fake := &FakeGenerator{
		Response: "Should never be called.",
	}
	r := NewRenderer(Config{Generator: fake})

	t.Run("full_read_mode", func(t *testing.T) {
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "Anything pending cleanup?",
			ReplyBody:      longSyntheticReply,
			Mode:           ModeFullRead,
		})
		if res.Outcome != OutcomeBypassedFullRead || res.IsSummary {
			t.Fatalf("got outcome=%q isSummary=%v, want bypassed_full_read/false", res.Outcome, res.IsSummary)
		}
		if fake.Calls() != 0 {
			t.Fatalf("model calls = %d, want 0", fake.Calls())
		}
		if res.Spoken != res.Caption {
			t.Fatalf("Spoken != Caption")
		}
		if !res.TechnicalOmitted {
			t.Fatalf("TechnicalOmitted = false, want true")
		}
	})

	t.Run("missing_link", func(t *testing.T) {
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "",
			ReplyBody:      longSyntheticReply,
			Mode:           ModeLinkedSummary,
		})
		if res.Outcome != OutcomeBypassedMissingLink || res.IsSummary {
			t.Fatalf("got outcome=%q isSummary=%v, want bypassed_missing_link/false", res.Outcome, res.IsSummary)
		}
		if fake.Calls() != 0 {
			t.Fatalf("model calls = %d, want 0", fake.Calls())
		}
	})

	t.Run("verbatim_and_joke_asks", func(t *testing.T) {
		for _, q := range []string{
			"Read it all please.",
			"Tell me a joke about gardens.",
			"Quote their exact answer.",
			"Read the full reply word for word.",
		} {
			res := r.Render(context.Background(), "u1", Request{
				Sender:         "coordinator",
				Project:        "scion",
				ParentQuestion: q,
				ReplyBody:      "Why did the scarecrow win an award? Because he was outstanding in his field! Here are extra details so this exceeds the short reply threshold easily: the autumn harvest festival had over twenty entries from nearby farms and every single judge agreed on the winner.",
				Mode:           ModeLinkedSummary,
			})
			if res.Outcome != OutcomeBypassedVerbatimAsk || res.IsSummary {
				t.Errorf("q=%q: got outcome=%q isSummary=%v, want bypassed_verbatim_ask/false", q, res.Outcome, res.IsSummary)
			}
		}
		if fake.Calls() != 0 {
			t.Fatalf("model calls = %d, want 0", fake.Calls())
		}
	})

	t.Run("short_reply_bypass", func(t *testing.T) {
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "Anything pending cleanup?",
			ReplyBody:      "No agents are pending cleanup. Everything is tidy.",
			Mode:           ModeLinkedSummary,
		})
		if res.Outcome != OutcomeBypassedShortReply || res.IsSummary {
			t.Fatalf("got outcome=%q isSummary=%v, want bypassed_short_reply/false", res.Outcome, res.IsSummary)
		}
		if fake.Calls() != 0 {
			t.Fatalf("model calls = %d, want 0", fake.Calls())
		}
	})
}

func TestRenderer_UnconfiguredFallsBackFailClosed(t *testing.T) {
	r := NewRenderer(Config{Generator: nil})
	res := r.Render(context.Background(), "u1", Request{
		Sender:         "coordinator",
		Project:        "scion",
		ParentQuestion: "Anything pending cleanup?",
		ReplyBody:      longSyntheticReply,
		Mode:           ModeLinkedSummary,
	})
	if res.Outcome != OutcomeFallbackUnconfigured || res.IsSummary {
		t.Fatalf("got outcome=%q isSummary=%v, want fallback_unconfigured/false", res.Outcome, res.IsSummary)
	}
	if !speech.Speakable(res.Spoken) {
		t.Fatalf("fallback not speakable: %q", res.Spoken)
	}
}

func TestRenderer_PostValidatorRejectsUnsafeOutputs(t *testing.T) {
	cases := []struct {
		name string
		out  string
	}{
		{"empty", "   "},
		{"raw_uuid", "The coordinator says no cleanup needed for 37a7a707-8a8a-48f6-9328-1596f072ef78, though patio scheduler needs a check."},
		{"meta_label", "Summary: The coordinator says no agents are pending cleanup, though patio scheduler needs a manual check."},
		{"repeated_placeholder", "The coordinator says a technical detail is pending, though patio scheduler still needs a check."},
		{"dropped_caveat", "The coordinator says no agents are pending cleanup."},
		{"too_many_sentences", "One. Two. Three. Four, though patio scheduler needs a check."},
		{"too_long", strings.Repeat("The coordinator says everything is fine though patio scheduler still needs a manual check. ", 6)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &FakeGenerator{Response: tc.out}
			r := NewRenderer(Config{Generator: fake})
			res := r.Render(context.Background(), "u1", Request{
				Sender:         "coordinator",
				Project:        "scion",
				ParentQuestion: "Anything pending cleanup?",
				ReplyBody:      longSyntheticReply,
				Mode:           ModeLinkedSummary,
			})
			if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary {
				t.Fatalf("case %s: got outcome=%q isSummary=%v spoken=%q", tc.name, res.Outcome, res.IsSummary, res.Spoken)
			}
			if !speech.Speakable(res.Spoken) {
				t.Fatalf("fallback not speakable: %q", res.Spoken)
			}
		})
	}
}

func TestRenderer_ConcurrencyRateBudgetAndTimeout(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		fake := &FakeGenerator{
			Delay:    200 * time.Millisecond,
			Response: "The coordinator says no agents are pending cleanup, though patio scheduler still needs a check.",
		}
		r := NewRenderer(Config{Generator: fake, Timeout: 30 * time.Millisecond})
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "Anything pending cleanup?",
			ReplyBody:      longSyntheticReply,
			Mode:           ModeLinkedSummary,
		})
		if res.Outcome != OutcomeFallbackTimeout || res.IsSummary {
			t.Fatalf("got outcome=%q isSummary=%v, want fallback_timeout/false", res.Outcome, res.IsSummary)
		}
	})

	t.Run("concurrency_cap", func(t *testing.T) {
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		fake := &FakeGenerator{
			Handler: func(ctx context.Context, _, _ string, _ int) (string, Usage, error) {
				started <- struct{}{}
				<-release
				return "The coordinator says no agents are pending cleanup, though patio scheduler still needs a manual check.", Usage{PromptTokens: 50, OutputTokens: 20}, nil
			},
		}
		r := NewRenderer(Config{Generator: fake, MaxConcurrent: 2, PerUserBurst: 10})
		req := Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "Anything pending cleanup?",
			ReplyBody:      longSyntheticReply,
			Mode:           ModeLinkedSummary,
		}

		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r.Render(context.Background(), "u1", req)
			}()
		}
		<-started
		<-started

		// 3rd concurrent call fails closed immediately without blocking.
		res3 := r.Render(context.Background(), "u1", req)
		if res3.Outcome != OutcomeFallbackRateLimited || res3.IsSummary {
			t.Fatalf("3rd concurrent call outcome=%q isSummary=%v, want fallback_rate_limited/false", res3.Outcome, res3.IsSummary)
		}
		close(release)
		wg.Wait()
	})

	t.Run("per_user_rate_limit", func(t *testing.T) {
		now := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC)
		fake := &FakeGenerator{
			Response: "The coordinator says no agents are pending cleanup, though patio scheduler still needs a manual check.",
		}
		r := NewRenderer(Config{
			Generator:        fake,
			PerUserPerMinute: 12,
			PerUserBurst:     2,
			Now:              func() time.Time { return now },
		})
		req := Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "Anything pending cleanup?",
			ReplyBody:      longSyntheticReply,
			Mode:           ModeLinkedSummary,
		}
		for i := 0; i < 2; i++ {
			if res := r.Render(context.Background(), "u1", req); res.Outcome != OutcomeSummarized {
				t.Fatalf("call %d outcome=%q, want summarized", i, res.Outcome)
			}
		}
		if res := r.Render(context.Background(), "u1", req); res.Outcome != OutcomeFallbackRateLimited {
			t.Fatalf("3rd call outcome=%q, want fallback_rate_limited", res.Outcome)
		}
		// Another user still has their own bucket.
		if res := r.Render(context.Background(), "u2", req); res.Outcome != OutcomeSummarized {
			t.Fatalf("u2 call outcome=%q, want summarized", res.Outcome)
		}
	})

	t.Run("rolling_cost_budget_cap", func(t *testing.T) {
		now := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC)
		fake := &FakeGenerator{
			Response: "The coordinator says no agents are pending cleanup, though patio scheduler still needs a manual check.",
			Usage:    Usage{PromptTokens: 100, OutputTokens: 50, EstimatedCostMicroUSD: 500},
		}
		r := NewRenderer(Config{
			Generator:      fake,
			BudgetMicroUSD: 500,
			Now:            func() time.Time { return now },
		})
		req := Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "Anything pending cleanup?",
			ReplyBody:      longSyntheticReply,
			Mode:           ModeLinkedSummary,
		}
		if res := r.Render(context.Background(), "u1", req); res.Outcome != OutcomeSummarized {
			t.Fatalf("1st call outcome=%q, want summarized", res.Outcome)
		}
		if res := r.Render(context.Background(), "u1", req); res.Outcome != OutcomeFallbackBudgetCap {
			t.Fatalf("2nd call outcome=%q, want fallback_budget_cap", res.Outcome)
		}
		if fake.Calls() != 1 {
			t.Fatalf("provider calls = %d, want 1", fake.Calls())
		}
	})

	t.Run("provider_error", func(t *testing.T) {
		fake := &FakeGenerator{Err: errors.New("boom")}
		r := NewRenderer(Config{Generator: fake})
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "Anything pending cleanup?",
			ReplyBody:      longSyntheticReply,
			Mode:           ModeLinkedSummary,
		})
		if res.Outcome != OutcomeFallbackProviderErr || res.IsSummary {
			t.Fatalf("got outcome=%q isSummary=%v, want fallback_provider_err/false", res.Outcome, res.IsSummary)
		}
	})
}

func TestRenderer_PreformattedEventTimesPassedToPayload(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	now := time.Date(2026, 12, 23, 19, 30, 0, 0, loc)
	eventAt := time.Date(2026, 12, 23, 19, 6, 0, 0, loc)
	sctx := speech.Context{Now: func() time.Time { return now }, Zone: loc}
	spokenTime, ok := sctx.EventTime(eventAt)
	if !ok {
		t.Fatalf("EventTime returned ok=false")
	}

	fake := &FakeGenerator{
		Response: "The coordinator says the build finished at " + spokenTime + ", though patio scheduler still needs a manual check.",
	}
	r := NewRenderer(Config{Generator: fake})
	res := r.Render(context.Background(), "u1", Request{
		Sender:                 "coordinator",
		Project:                "scion",
		ParentQuestion:         "When did the build finish?",
		ReplyBody:              longSyntheticReply,
		PreformattedEventTimes: []string{spokenTime},
		Mode:                   ModeLinkedSummary,
	})
	if res.Outcome != OutcomeSummarized {
		t.Fatalf("outcome=%q, want summarized", res.Outcome)
	}
	_, payload, _ := fake.LastRequest()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if !strings.Contains(payload, spokenTime) {
		t.Fatalf("payload missing Go-formatted event time %q: %s", spokenTime, payload)
	}
}

func TestRenderer_PrunesStaleUserBuckets(t *testing.T) {
	now := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC)
	fake := &FakeGenerator{
		Response: "The coordinator says no agents are pending cleanup, though patio scheduler still needs a manual check.",
	}
	r := NewRenderer(Config{
		Generator:    fake,
		PerUserBurst: 2,
		Now:          func() time.Time { return now },
	})
	req := Request{
		Sender:         "coordinator",
		Project:        "scion",
		ParentQuestion: "Anything pending cleanup?",
		ReplyBody:      longSyntheticReply,
		Mode:           ModeLinkedSummary,
	}
	for i := 0; i < userBucketPruneThresh+10; i++ {
		uid := "user-" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		if res := r.Render(context.Background(), uid, req); res.Outcome != OutcomeSummarized {
			t.Fatalf("user %s outcome=%q, want summarized", uid, res.Outcome)
		}
	}
	// Advance past stale cutoff and trigger one more call.
	now = now.Add(userBucketStaleAfter + time.Second)
	if res := r.Render(context.Background(), "fresh-user", req); res.Outcome != OutcomeSummarized {
		t.Fatalf("fresh-user outcome=%q, want summarized", res.Outcome)
	}
	r.mu.Lock()
	gotBuckets := len(r.userBuckets)
	gotLedger := len(r.ledger)
	r.mu.Unlock()
	if gotBuckets != 1 {
		t.Fatalf("userBuckets len = %d after stale prune, want 1", gotBuckets)
	}
	if gotLedger != 0 {
		t.Fatalf("ledger len = %d when budget caps disabled, want 0", gotLedger)
	}
}

func TestRenderer_AtomicInFlightBudgetReservation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fake := &FakeGenerator{
		Handler: func(ctx context.Context, _, _ string, _ int) (string, Usage, error) {
			close(started)
			<-release
			return "The coordinator says no agents are pending cleanup, though patio scheduler still needs a manual check.", Usage{PromptTokens: 200, OutputTokens: 30}, nil
		},
	}
	// Cap token budget just above one in-flight prompt reservation so a second
	// concurrent call sees the reservation atomically and falls back.
	r := NewRenderer(Config{
		Generator:     fake,
		MaxConcurrent: 4,
		PerUserBurst:  10,
		BudgetTokens:  250,
	})
	req := Request{
		Sender:         "coordinator",
		Project:        "scion",
		ParentQuestion: "Anything pending cleanup?",
		ReplyBody:      longSyntheticReply,
		Mode:           ModeLinkedSummary,
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = r.Render(context.Background(), "u1", req)
	}()
	<-started

	res2 := r.Render(context.Background(), "u2", req)
	if res2.Outcome != OutcomeFallbackBudgetCap {
		t.Fatalf("concurrent 2nd call outcome=%q, want fallback_budget_cap", res2.Outcome)
	}
	close(release)
	wg.Wait()
}

func TestRenderer_IntentPhrasesAndSummaryOverride(t *testing.T) {
	const replyWithSourceTraps = "First, designer asked for clarification on the banner spacing (corrected from header to hero banner). " +
		"Second, they noted an earlier joke and riddle from yesterday, plus a quoted command `scion list --all` and the phrase \"read it all\" inside the transcript. " +
		"Third, they picked teal as the final accent color, though contrast still needs a quick check."

	t.Run("exact_phrases_bypass_summarizer", func(t *testing.T) {
		fake := &FakeGenerator{Response: "Should never be called."}
		r := NewRenderer(Config{Generator: fake})

		for _, q := range []string{
			"Tell me what they said",
			"Tell me what they said about logistics",
			"Tell me what they said about registration",
			"What did they say about the registration exactly?",
			"What did they say exactly?",
			"What did they say?",
			"Read it all",
			"Tell me a riddle",
			"Write a poem about rain",
			"Write a haiku about gardens",
			"Tell me a joke",
		} {
			res := r.Render(context.Background(), "u1", Request{
				Sender:         "designer",
				Project:        "scion",
				ParentQuestion: q,
				ReplyBody:      replyWithSourceTraps,
				Mode:           ModeLinkedSummary,
			})
			if res.Outcome != OutcomeBypassedVerbatimAsk || res.IsSummary {
				t.Errorf("q=%q: got outcome=%q isSummary=%v, want bypassed_verbatim_ask/false", q, res.Outcome, res.IsSummary)
			}
		}
		if fake.Calls() != 0 {
			t.Fatalf("model calls = %d, want 0", fake.Calls())
		}
	})

	t.Run("explicit_summary_override_invokes_summarizer", func(t *testing.T) {
		fake := &FakeGenerator{
			Response: "Designer asked for hero banner clarification, recalled an earlier riddle, and picked teal, though contrast still needs a check.",
		}
		r := NewRenderer(Config{Generator: fake, PerUserBurst: 10})

		for _, q := range []string{
			"Tell me what they said in a nutshell",
			"What did they say in a nutshell?",
			"Just the summary of what they said",
			"Tell me what they said briefly",
			"What did they say? tldr",
			"Summarize what they said",
			"Give me the gist",
			"Tell me what they said, give me the gist",
		} {
			res := r.Render(context.Background(), "u1", Request{
				Sender:         "designer",
				Project:        "scion",
				ParentQuestion: q,
				ReplyBody:      replyWithSourceTraps,
				Mode:           ModeLinkedSummary,
			})
			if res.Outcome != OutcomeSummarized || !res.IsSummary {
				t.Errorf("q=%q: got outcome=%q isSummary=%v, want summarized/true", q, res.Outcome, res.IsSummary)
			}
		}
		if fake.Calls() != 8 {
			t.Fatalf("model calls = %d, want 8", fake.Calls())
		}
	})

	t.Run("tightened_joke_and_source_body_leakage_guard", func(t *testing.T) {
		fake := &FakeGenerator{
			Response: "Designer asked for hero banner clarification, noted an earlier joke and riddle, and picked teal, though contrast still needs a check.",
		}
		r := NewRenderer(Config{Generator: fake, PerUserBurst: 10})

		for _, q := range []string{
			"Recap the last 3 events, including whether they told a joke.",
			"Recap the reply that mentioned a joke",
			"Recap the last three updates.",
		} {
			res := r.Render(context.Background(), "u1", Request{
				Sender:         "designer",
				Project:        "scion",
				ParentQuestion: q,
				ReplyBody:      replyWithSourceTraps,
				Mode:           ModeLinkedSummary,
			})
			if res.Outcome != OutcomeSummarized || !res.IsSummary {
				t.Errorf("q=%q: got outcome=%q isSummary=%v, want summarized/true", q, res.Outcome, res.IsSummary)
			}
		}
		if fake.Calls() != 3 {
			t.Fatalf("model calls = %d, want 3", fake.Calls())
		}
	})

	t.Run("system_instruction_includes_recap_single_fact_and_source_guard", func(t *testing.T) {
		fake := &FakeGenerator{
			Response: "Teal, though designer says contrast still needs a quick check.",
		}
		r := NewRenderer(Config{Generator: fake})
		res := r.Render(context.Background(), "u1", Request{
			Sender:         "designer",
			Project:        "scion",
			ParentQuestion: "What color did they pick?",
			ReplyBody:      replyWithSourceTraps,
			Mode:           ModeLinkedSummary,
		})
		if res.Outcome != OutcomeSummarized {
			t.Fatalf("outcome=%q, want summarized", res.Outcome)
		}
		sys, _, _ := fake.LastRequest()
		for _, want := range []string{
			"requested count, order, names, material qualifications, and corrections",
			"single-fact question, lead directly with that fact",
			`mentions of past jokes, quoted commands, or phrases like "read it all"`,
		} {
			if !strings.Contains(sys, want) {
				t.Errorf("systemInstruction missing %q", want)
			}
		}
	})

	t.Run("named_speaker_exact_wording_patterns_and_precision_fact_negatives", func(t *testing.T) {
		positiveExact := []string{
			"what exactly did Holly say on the poll?",
			"what specifically did Holly say on the poll?",
			"what did Holly specifically say on the poll?",
			"tell me specifically what they said",
			"what specifically was said",
			"what did Holly say exactly on the poll?",
			"tell me exactly what Holly said",
		}
		fakeExact := &FakeGenerator{Response: "Should never be called."}
		rExact := NewRenderer(Config{Generator: fakeExact})
		for _, q := range positiveExact {
			res := rExact.Render(context.Background(), "u1", Request{
				Sender:         "holly",
				Project:        "scion",
				ParentQuestion: q,
				ReplyBody:      replyWithSourceTraps,
				Mode:           ModeLinkedSummary,
			})
			if res.Outcome != OutcomeBypassedVerbatimAsk || res.IsSummary {
				t.Errorf("positive q=%q: got outcome=%q isSummary=%v, want bypassed_verbatim_ask/false", q, res.Outcome, res.IsSummary)
			}
		}
		if fakeExact.Calls() != 0 {
			t.Fatalf("positive exact cases invoked model %d times, want 0", fakeExact.Calls())
		}

		negativeNonExact := []string{
			"How many votes exactly?",
			"what did Holly say on the poll?",
			"what specifically is blocked?",
			"tell me specifically what they said in a nutshell",
		}
		fakeSum := &FakeGenerator{
			Response: "Holly noted seven votes so far, though contrast still needs a quick check.",
		}
		rSum := NewRenderer(Config{Generator: fakeSum, PerUserBurst: 10})
		for _, q := range negativeNonExact {
			res := rSum.Render(context.Background(), "u1", Request{
				Sender:         "holly",
				Project:        "scion",
				ParentQuestion: q,
				ReplyBody:      replyWithSourceTraps,
				Mode:           ModeLinkedSummary,
			})
			if res.Outcome != OutcomeSummarized || !res.IsSummary {
				t.Errorf("negative q=%q: got outcome=%q isSummary=%v, want summarized/true", q, res.Outcome, res.IsSummary)
			}
		}
		if fakeSum.Calls() != int64(len(negativeNonExact)) {
			t.Fatalf("negative non-exact model calls = %d, want %d", fakeSum.Calls(), len(negativeNonExact))
		}
	})
}

func TestRenderer_ApprovalConditionAndMissingReasonGuards(t *testing.T) {
	const pollReply = "Two people couldn't vote. I'd like to leave the poll open until noon if we get approval. " +
		"The voting link went out in the team channel this morning, the form is still collecting responses, " +
		"and no other deadline updates have been posted yet."

	t.Run("accepts_summary_preserving_approval_and_no_reason", func(t *testing.T) {
		positiveSummaries := []struct {
			name string
			out  string
		}{
			{"pending_approval", "Holly says two people couldn't vote, no reason was given, and she wants to leave the poll open until noon pending approval."},
			{"if_it_is_approved", "Holly wants the poll open until noon if it is approved, and no reason was given for the voting issue."},
			{"once_it_has_been_approved", "Holly wants to leave the poll open until noon once it has been approved."},
			{"if_they_approve", "Holly says two people couldn't vote and wants the poll open until noon if they approve."},
		}
		for _, tc := range positiveSummaries {
			t.Run(tc.name, func(t *testing.T) {
				fake := &FakeGenerator{Response: tc.out}
				r := NewRenderer(Config{Generator: fake})
				res := r.Render(context.Background(), "u1", Request{
					Sender:         "holly",
					Project:        "scion",
					ParentQuestion: "What's going on with the poll?",
					ReplyBody:      pollReply,
					Mode:           ModeLinkedSummary,
				})
				if res.Outcome != OutcomeSummarized || !res.IsSummary {
					t.Fatalf("case %s: got outcome=%q isSummary=%v, want summarized/true", tc.name, res.Outcome, res.IsSummary)
				}
				sys, _, _ := fake.LastRequest()
				for _, want := range []string{
					"pending approval condition",
					"Never imply an unapproved request or extension was granted",
					"state that no reason was given",
				} {
					if !strings.Contains(sys, want) {
						t.Errorf("systemInstruction missing %q", want)
					}
				}
			})
		}
	})

	t.Run("rejects_dropped_approval_or_false_grant", func(t *testing.T) {
		for _, tc := range []struct {
			name, out string
		}{
			{"dropped_approval", "Holly says two people couldn't vote and she is leaving the poll open until noon."},
			{"false_grant_extended", "Holly says two people couldn't vote, so the poll was extended until noon pending approval."},
			{"false_grant_approved", "Holly says two people couldn't vote and the noon extension was approved."},
			{"extended_with_unrelated_approval_mention", "Holly says the poll is extended until noon, no reason was given. Approval is mentioned."},
			{"extension_granted_with_trailing_pending", "Holly says extension granted until noon, pending."},
			{"got_approval_to_extend", "Holly got approval to extend the poll until noon."},
			{"stay_open_votes_pending", "Holly says the poll will stay open until noon, votes pending."},
			{"approved_to_stay_open", "Holly is approved to stay open until noon pending approval."},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fake := &FakeGenerator{Response: tc.out}
				r := NewRenderer(Config{Generator: fake})
				res := r.Render(context.Background(), "u1", Request{
					Sender:         "holly",
					Project:        "scion",
					ParentQuestion: "What's going on with the poll?",
					ReplyBody:      pollReply,
					Mode:           ModeLinkedSummary,
				})
				if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary {
					t.Fatalf("case %s: got outcome=%q isSummary=%v, want fallback_unsafe_output/false", tc.name, res.Outcome, res.IsSummary)
				}
			})
		}
	})

	t.Run("recap_may_omit_detail_but_not_mention_extension_without_approval", func(t *testing.T) {
		// High-level recap omitting both the extension and approval condition is allowed.
		fakeOK := &FakeGenerator{
			Response: "Holly moved the demo to Friday, flagged a problem with the poll, and asked for the final slides.",
		}
		rOK := NewRenderer(Config{Generator: fakeOK})
		resOK := rOK.Render(context.Background(), "u1", Request{
			Sender:         "holly",
			Project:        "scion",
			ParentQuestion: "Catch me up on Holly's last three messages.",
			ReplyBody:      pollReply,
			Mode:           ModeLinkedSummary,
		})
		if resOK.Outcome != OutcomeSummarized || !resOK.IsSummary {
			t.Fatalf("high-level recap outcome=%q isSummary=%v, want summarized/true", resOK.Outcome, resOK.IsSummary)
		}

		// Recap that mentions leaving the poll open until noon without approval is rejected.
		fakeBad := &FakeGenerator{
			Response: "Holly moved the demo to Friday, left the poll open until noon, and asked for the final slides.",
		}
		rBad := NewRenderer(Config{Generator: fakeBad})
		resBad := rBad.Render(context.Background(), "u1", Request{
			Sender:         "holly",
			Project:        "scion",
			ParentQuestion: "Catch me up on Holly's last three messages.",
			ReplyBody:      pollReply,
			Mode:           ModeLinkedSummary,
		})
		if resBad.Outcome != OutcomeFallbackUnsafeOutput || resBad.IsSummary {
			t.Fatalf("recap mentioning extension without approval outcome=%q isSummary=%v, want fallback_unsafe_output/false", resBad.Outcome, resBad.IsSummary)
		}
	})
}

func TestRenderer_ExactTooLongTruthfulFallback(t *testing.T) {
	fake := &FakeGenerator{Response: "Should never be called."}
	r := NewRenderer(Config{Generator: fake, MaxExactSpeechRunes: 120})
	longBody := strings.Repeat("Two people couldn't vote and Holly asked to leave the poll open until noon if we get approval. ", 3)

	resVerbatim := r.Render(context.Background(), "u1", Request{
		Sender:         "holly",
		Project:        "scion",
		SenderCollides: true,
		ParentQuestion: "What exactly did she say?",
		ReplyBody:      longBody,
		Mode:           ModeLinkedSummary,
	})
	if resVerbatim.Outcome != OutcomeFallbackExactTooLong || resVerbatim.IsSummary {
		t.Fatalf("verbatim too-long outcome=%q isSummary=%v, want fallback_exact_too_long/false", resVerbatim.Outcome, resVerbatim.IsSummary)
	}
	if !strings.Contains(resVerbatim.Spoken, "holly in scion") || !strings.Contains(resVerbatim.Spoken, "too long to read aloud verbatim") {
		t.Errorf("unexpected colliding-sender disclosure: %q", resVerbatim.Spoken)
	}

	// Explicit ModeFullRead ("Read full reply") is not capped by MaxExactSpeechRunes.
	resFull := r.Render(context.Background(), "u1", Request{
		Sender:         "holly",
		Project:        "scion",
		ParentQuestion: "What's going on with the poll?",
		ReplyBody:      longBody,
		Mode:           ModeFullRead,
	})
	if resFull.Outcome != OutcomeBypassedFullRead || resFull.IsSummary {
		t.Fatalf("full-read outcome=%q isSummary=%v, want bypassed_full_read/false", resFull.Outcome, resFull.IsSummary)
	}
	if fake.Calls() != 0 {
		t.Fatalf("model calls = %d, want 0", fake.Calls())
	}
}
