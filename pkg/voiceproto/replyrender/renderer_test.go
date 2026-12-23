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
