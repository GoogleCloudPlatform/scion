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
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

func sampleLinkedRecapItems(t0 time.Time) []LinkedRecapItem {
	// Intentionally interleaved across two groups (yard, kitchen, yard) to verify
	// deterministic grouping order in both model payload and returned provenance.
	return []LinkedRecapItem{
		{
			MessageID:        "msg-uuid-1111",
			SourceKey:        "message:msg-uuid-1111",
			ReplyToMessageID: "req-uuid-aaaa",
			SenderAgentID:    "agent-planner-yard",
			Sender:           "planner",
			ProjectID:        "proj-yard",
			Project:          "yard",
			ProjectRequired:  true,
			ParentVerified:   true,
			ParentLabel:      "window",
			Body:             "Basil for the window.",
			CreatedAt:        t0.Add(-3 * time.Minute),
		},
		{
			MessageID:        "msg-uuid-3333",
			SourceKey:        "message:msg-uuid-3333",
			ReplyToMessageID: "req-uuid-cccc",
			SenderAgentID:    "agent-planner-kitchen",
			Sender:           "planner",
			ProjectID:        "proj-kitchen",
			Project:          "kitchen",
			ProjectRequired:  true,
			ParentVerified:   true,
			ParentLabel:      "counter",
			Body:             "Tile is ready.",
			CreatedAt:        t0.Add(-2 * time.Minute),
		},
		{
			MessageID:        "msg-uuid-2222",
			SourceKey:        "message:msg-uuid-2222",
			ReplyToMessageID: "req-uuid-bbbb",
			SenderAgentID:    "agent-planner-yard",
			Sender:           "planner",
			ProjectID:        "proj-yard",
			Project:          "yard",
			ProjectRequired:  true,
			ParentVerified:   true,
			ParentLabel:      "patio",
			Body:             "Mint for the patio.",
			CreatedAt:        t0.Add(-1 * time.Minute),
		},
	}
}

func TestRenderer_RenderLinkedRecap_FaithfulMultiItemAndProvenance(t *testing.T) {
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	items := sampleLinkedRecapItems(t0)
	origSnapshot := append([]LinkedRecapItem(nil), items...)

	wantSpoken := "Planner in the yard project picked basil for the window and mint for the patio. Planner in the kitchen project said tile is ready for the counter."

	gen := &FakeGenerator{
		Provider: "gemini",
		Model:    "gemini-2.5-flash-lite",
		Response: wantSpoken,
		Usage: Usage{
			PromptTokens: 120,
			OutputTokens: 32,
			TotalTokens:  152,
		},
	}
	r := NewRenderer(Config{
		Generator:    gen,
		BudgetTokens: 10000,
		Pricing:      ModelPricing{InputUSDPer1M: 0.10, OutputUSDPer1M: 0.40},
	})

	res := r.RenderLinkedRecap(context.Background(), "user-1", LinkedRecapRequest{Items: items})
	if res.Outcome != OutcomeSummarized || !res.IsSummary {
		t.Fatalf("expected OutcomeSummarized + IsSummary=true, got outcome=%s isSummary=%v", res.Outcome, res.IsSummary)
	}
	if res.Spoken != wantSpoken || res.Caption != wantSpoken {
		t.Fatalf("expected Spoken==Caption==%q, got spoken=%q caption=%q", wantSpoken, res.Spoken, res.Caption)
	}
	if utf8.RuneCountInString(res.Spoken) > DefaultMaxLinkedRecapRunes {
		t.Fatalf("spoken length %d exceeded cap %d", utf8.RuneCountInString(res.Spoken), DefaultMaxLinkedRecapRunes)
	}
	if gen.Calls() != 1 {
		t.Fatalf("expected 1 generator call, got %d", gen.Calls())
	}

	// Raw IDs, SourceKeys, ReplyToMessageIDs, agent/project IDs, and raw ISO
	// timestamps must never leak into the model payload.
	_, payload, _ := gen.LastRequest()
	for _, forbidden := range []string{
		"msg-uuid-1111", "msg-uuid-2222", "msg-uuid-3333",
		"message:msg-uuid-1111", "message:msg-uuid-2222", "message:msg-uuid-3333",
		"req-uuid-aaaa", "req-uuid-bbbb", "req-uuid-cccc",
		"agent-planner-yard", "agent-planner-kitchen",
		"proj-yard", "proj-kitchen",
		"2026-12-29",
	} {
		if strings.Contains(payload, forbidden) {
			t.Fatalf("raw identifier/timestamp %q leaked into model payload: %s", forbidden, payload)
		}
	}

	var sentReq speech.CatchupRecapRequest
	if err := json.Unmarshal([]byte(payload), &sentReq); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if len(sentReq.Groups) != 2 {
		t.Fatalf("payload groups = %d, want 2", len(sentReq.Groups))
	}
	if len(sentReq.Groups[0].Items) != 2 || len(sentReq.Groups[1].Items) != 1 {
		t.Fatalf("unexpected group item counts: g0=%d g1=%d", len(sentReq.Groups[0].Items), len(sentReq.Groups[1].Items))
	}

	// Linked provenance and IncludedIDs must follow spoken group order:
	// yard (1111, 2222) then kitchen (3333).
	wantOrder := []LinkedRecapItem{origSnapshot[0], origSnapshot[2], origSnapshot[1]}
	if len(res.Provenance) != len(wantOrder) || len(res.IncludedIDs) != len(wantOrder) {
		t.Fatalf("provenance=%d includedIDs=%d, want %d", len(res.Provenance), len(res.IncludedIDs), len(wantOrder))
	}
	for i, wantItem := range wantOrder {
		got := res.Provenance[i]
		if res.IncludedIDs[i] != wantItem.MessageID {
			t.Fatalf("IncludedIDs[%d] = %q, want %q", i, res.IncludedIDs[i], wantItem.MessageID)
		}
		if got.MessageID != wantItem.MessageID ||
			got.SourceKey != wantItem.SourceKey ||
			got.ReplyToMessageID != wantItem.ReplyToMessageID ||
			got.SenderAgentID != wantItem.SenderAgentID ||
			got.Sender != wantItem.Sender ||
			got.ProjectID != wantItem.ProjectID ||
			got.Project != wantItem.Project ||
			!got.CreatedAt.Equal(wantItem.CreatedAt) {
			t.Fatalf("provenance[%d] mismatch: got %+v, want from %+v", i, got, wantItem)
		}
	}

	// Authorized originals must remain completely untouched.
	for i := range origSnapshot {
		if items[i] != origSnapshot[i] {
			t.Fatalf("caller item[%d] mutated: got %+v, want %+v", i, items[i], origSnapshot[i])
		}
	}
}

func TestRenderer_RenderLinkedRecap_SharedBudgetRateAndConcurrencyBucket(t *testing.T) {
	t.Run("shared_rolling_token_budget_across_all_three_scenarios", func(t *testing.T) {
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		gen := &FakeGenerator{
			Provider: "gemini",
			Model:    "gemini-2.5-flash-lite",
			Handler: func(_ context.Context, sys, _ string, _ int) (string, Usage, error) {
				switch {
				case strings.Contains(sys, "proactive catch-up recap"):
					return "Scout in the atlas project said deploy passed and tests are green.", Usage{PromptTokens: 100, OutputTokens: 20, TotalTokens: 120}, nil
				case strings.Contains(sys, "grouped catch-up recap"):
					return "Build bot said lint passed and unit tests are green.", Usage{PromptTokens: 100, OutputTokens: 20, TotalTokens: 120}, nil
				default:
					return "Build bot said the migration completed with two warnings.", Usage{PromptTokens: 100, OutputTokens: 20, TotalTokens: 120}, nil
				}
			},
		}

		// Shared rolling budget of 250 tokens across Render, RenderProactiveRecap,
		// and RenderLinkedRecap on one *Renderer.
		r := NewRenderer(Config{
			Generator:    gen,
			BudgetTokens: 250,
			Now:          func() time.Time { return now },
		})

		// 1. Single linked reply (120 tokens -> 120/250).
		singleRes := r.Render(context.Background(), "user-1", Request{
			Sender:         "build-bot",
			Project:        "core",
			ParentQuestion: "Did the migration finish?",
			ReplyBody:      strings.Repeat("The database migration finished after checking schema tables with two warnings remaining in the log output. ", 3),
			Mode:           ModeLinkedSummary,
		})
		if singleRes.Outcome != OutcomeSummarized {
			t.Fatalf("scenario 1 expected OutcomeSummarized, got %s", singleRes.Outcome)
		}

		// 2. Grouped proactive catch-up (120 tokens -> 240/250).
		proRes := r.RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{
			Items: []ProactiveRecapItem{
				{MessageID: "p1", SenderAgentID: "a1", Sender: "scout", ProjectID: "pr1", Project: "atlas", Body: "Deploy passed.", TrustedProactive: true, PreConnect: true},
				{MessageID: "p2", SenderAgentID: "a1", Sender: "scout", ProjectID: "pr1", Project: "atlas", Body: "Tests are green.", TrustedProactive: true, PreConnect: true},
			},
		})
		if proRes.Outcome != OutcomeSummarized {
			t.Fatalf("scenario 2 expected OutcomeSummarized, got %s", proRes.Outcome)
		}

		// 3. Grouped linked-reply catch-up (admitted while 240 < 250, records 120 -> 360/250).
		linkedItems := []LinkedRecapItem{
			{MessageID: "l1", SourceKey: "message:l1", SenderAgentID: "a2", Sender: "build-bot", ProjectID: "pr2", Project: "core", Body: "Lint passed.", ParentVerified: true},
			{MessageID: "l2", SourceKey: "message:l2", SenderAgentID: "a2", Sender: "build-bot", ProjectID: "pr2", Project: "core", Body: "Unit tests are green.", ParentVerified: true},
		}
		linkedRes1 := r.RenderLinkedRecap(context.Background(), "user-1", LinkedRecapRequest{Items: linkedItems})
		if linkedRes1.Outcome != OutcomeSummarized || !linkedRes1.IsSummary {
			t.Fatalf("scenario 3 first call expected OutcomeSummarized, got %+v", linkedRes1)
		}

		// 4. Subsequent RenderLinkedRecap MUST hit shared rolling budget cap with 0 extra calls.
		callsBefore := gen.Calls()
		linkedRes2 := r.RenderLinkedRecap(context.Background(), "user-1", LinkedRecapRequest{Items: linkedItems})
		if linkedRes2.Outcome != OutcomeFallbackBudgetCap || linkedRes2.IsSummary || linkedRes2.Spoken != "" || linkedRes2.Caption != "" {
			t.Fatalf("expected OutcomeFallbackBudgetCap fail-closed with empty Spoken/Caption, got %+v", linkedRes2)
		}
		if gen.Calls() != callsBefore {
			t.Fatalf("expected 0 extra generator calls after budget exhaustion, got %d -> %d", callsBefore, gen.Calls())
		}
	})

	t.Run("shared_rolling_cost_budget_cap", func(t *testing.T) {
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		pricing := ModelPricing{InputUSDPer1M: 10.0, OutputUSDPer1M: 20.0}
		gen := &FakeGenerator{
			Provider: "openai",
			Model:    "gpt-5-nano",
			Pricing:  pricing,
			Response: "Build bot said lint passed and unit tests are green.",
			Usage:    Usage{PromptTokens: 100, OutputTokens: 50, TotalTokens: 150, EstimatedCostMicroUSD: 2000},
		}
		r := NewRenderer(Config{
			Generator:      gen,
			BudgetMicroUSD: 1500,
			Pricing:        pricing,
			Now:            func() time.Time { return now },
		})

		items := []LinkedRecapItem{
			{MessageID: "l1", SourceKey: "message:l1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
			{MessageID: "l2", SourceKey: "message:l2", Sender: "build-bot", Project: "core", Body: "Unit tests are green.", ParentVerified: true},
		}
		res1 := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
		if res1.Outcome != OutcomeSummarized {
			t.Fatalf("first call expected OutcomeSummarized, got %+v", res1)
		}
		res2 := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
		if res2.Outcome != OutcomeFallbackBudgetCap || res2.IsSummary || res2.Spoken != "" || res2.Caption != "" {
			t.Fatalf("second call expected OutcomeFallbackBudgetCap fail-closed, got %+v", res2)
		}
		if gen.Calls() != 1 {
			t.Fatalf("expected 1 total generator call, got %d", gen.Calls())
		}
	})

	t.Run("shared_per_user_rate_limit_bucket", func(t *testing.T) {
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		gen := &FakeGenerator{
			Handler: func(_ context.Context, sys, _ string, _ int) (string, Usage, error) {
				if strings.Contains(sys, "grouped catch-up recap") {
					return "Build bot said lint passed and unit tests are green.", Usage{PromptTokens: 20, OutputTokens: 10, TotalTokens: 30}, nil
				}
				return "Build bot said the migration completed with two warnings.", Usage{PromptTokens: 20, OutputTokens: 10, TotalTokens: 30}, nil
			},
		}
		r := NewRenderer(Config{
			Generator:        gen,
			PerUserPerMinute: 1,
			PerUserBurst:     1,
			Now:              func() time.Time { return now },
		})

		// Consume the sole burst token via Render.
		singleRes := r.Render(context.Background(), "user-rate", Request{
			Sender:         "build-bot",
			Project:        "core",
			ParentQuestion: "Did the migration finish?",
			ReplyBody:      strings.Repeat("The database migration finished after checking schema tables with two warnings remaining in the log output. ", 3),
			Mode:           ModeLinkedSummary,
		})
		if singleRes.Outcome != OutcomeSummarized {
			t.Fatalf("expected Render to succeed, got %s", singleRes.Outcome)
		}

		// RenderLinkedRecap for the same user MUST hit the shared rate limit.
		items := []LinkedRecapItem{
			{MessageID: "l1", SourceKey: "message:l1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
			{MessageID: "l2", SourceKey: "message:l2", Sender: "build-bot", Project: "core", Body: "Unit tests are green.", ParentVerified: true},
		}
		res := r.RenderLinkedRecap(context.Background(), "user-rate", LinkedRecapRequest{Items: items})
		if res.Outcome != OutcomeFallbackRateLimited || res.IsSummary || res.Spoken != "" || res.Caption != "" {
			t.Fatalf("expected OutcomeFallbackRateLimited, got %+v", res)
		}
		if gen.Calls() != 1 {
			t.Fatalf("expected 0 extra generator calls on rate limit, got %d", gen.Calls())
		}
	})

	t.Run("shared_concurrency_semaphore", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		gen := &FakeGenerator{
			Handler: func(_ context.Context, sys, _ string, _ int) (string, Usage, error) {
				if strings.Contains(sys, "grouped catch-up recap") {
					close(started)
					<-release
					return "Build bot said lint passed and unit tests are green.", Usage{PromptTokens: 20, OutputTokens: 10, TotalTokens: 30}, nil
				}
				return "Scout in the atlas project said deploy passed and tests are green.", Usage{PromptTokens: 20, OutputTokens: 10, TotalTokens: 30}, nil
			},
		}
		r := NewRenderer(Config{
			Generator:     gen,
			MaxConcurrent: 1,
		})

		items := []LinkedRecapItem{
			{MessageID: "l1", SourceKey: "message:l1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
			{MessageID: "l2", SourceKey: "message:l2", Sender: "build-bot", Project: "core", Body: "Unit tests are green.", ParentVerified: true},
		}

		var linkedRes LinkedRecapResult
		done := make(chan struct{})
		go func() {
			linkedRes = r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
			close(done)
		}()

		<-started
		// While RenderLinkedRecap holds the single concurrency slot, RenderProactiveRecap
		// MUST be rate-limited on the shared semaphore.
		proRes := r.RenderProactiveRecap(context.Background(), "u2", ProactiveRecapRequest{
			Items: []ProactiveRecapItem{
				{MessageID: "p1", Sender: "scout", Project: "atlas", Body: "Deploy passed.", TrustedProactive: true, PreConnect: true},
				{MessageID: "p2", Sender: "scout", Project: "atlas", Body: "Tests are green.", TrustedProactive: true, PreConnect: true},
			},
		})
		if proRes.Outcome != OutcomeFallbackRateLimited || proRes.IsSummary || proRes.Spoken != "" {
			t.Fatalf("expected RenderProactiveRecap blocked on shared semaphore, got %+v", proRes)
		}

		close(release)
		<-done
		if linkedRes.Outcome != OutcomeSummarized || !linkedRes.IsSummary {
			t.Fatalf("expected RenderLinkedRecap to succeed, got %+v", linkedRes)
		}
	})

	t.Run("concurrent_race_contention_across_all_three_methods", func(t *testing.T) {
		var inFlight atomic.Int32
		var maxSeen atomic.Int32
		gen := &FakeGenerator{
			Handler: func(_ context.Context, sys, _ string, _ int) (string, Usage, error) {
				cur := inFlight.Add(1)
				defer inFlight.Add(-1)
				for {
					prev := maxSeen.Load()
					if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
				switch {
				case strings.Contains(sys, "proactive catch-up recap"):
					return "Scout in the atlas project said deploy passed and tests are green.", Usage{PromptTokens: 15, OutputTokens: 10, TotalTokens: 25}, nil
				case strings.Contains(sys, "grouped catch-up recap"):
					return "Build bot said lint passed and unit tests are green.", Usage{PromptTokens: 15, OutputTokens: 10, TotalTokens: 25}, nil
				default:
					return "Build bot said the migration completed with two warnings.", Usage{PromptTokens: 15, OutputTokens: 10, TotalTokens: 25}, nil
				}
			},
		}
		r := NewRenderer(Config{
			Generator:        gen,
			MaxConcurrent:    2,
			PerUserPerMinute: 60,
			PerUserBurst:     20,
			BudgetTokens:     400,
		})

		linkedItems := []LinkedRecapItem{
			{MessageID: "l1", SourceKey: "message:l1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
			{MessageID: "l2", SourceKey: "message:l2", Sender: "build-bot", Project: "core", Body: "Unit tests are green.", ParentVerified: true},
		}
		proItems := []ProactiveRecapItem{
			{MessageID: "p1", Sender: "scout", Project: "atlas", Body: "Deploy passed.", TrustedProactive: true, PreConnect: true},
			{MessageID: "p2", Sender: "scout", Project: "atlas", Body: "Tests are green.", TrustedProactive: true, PreConnect: true},
		}
		singleReq := Request{
			Sender:         "build-bot",
			Project:        "core",
			ParentQuestion: "Did the migration finish?",
			ReplyBody:      strings.Repeat("The database migration finished after checking schema tables with two warnings remaining in the log output. ", 3),
			Mode:           ModeLinkedSummary,
		}

		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				uid := fmt.Sprintf("user-%d", idx%3)
				switch idx % 3 {
				case 0:
					res := r.RenderLinkedRecap(context.Background(), uid, LinkedRecapRequest{Items: linkedItems})
					if res.Spoken != res.Caption {
						t.Errorf("Spoken != Caption: %q vs %q", res.Spoken, res.Caption)
					}
					if res.IsSummary != (res.Outcome == OutcomeSummarized) {
						t.Errorf("IsSummary=%v inconsistent with Outcome=%s", res.IsSummary, res.Outcome)
					}
					if !res.IsSummary && res.Spoken != "" {
						t.Errorf("non-summary emitted spoken text: %+v", res)
					}
				case 1:
					_ = r.RenderProactiveRecap(context.Background(), uid, ProactiveRecapRequest{Items: proItems})
				case 2:
					_ = r.Render(context.Background(), uid, singleReq)
				}
			}(i)
		}
		wg.Wait()

		if maxSeen.Load() > 2 {
			t.Fatalf("concurrency exceeded MaxConcurrent=2: saw %d", maxSeen.Load())
		}
	})
}

func TestRenderer_RenderLinkedRecap_ThresholdSensitiveAndProvenanceGuards(t *testing.T) {
	t.Run("empty_and_single_item_below_threshold", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Build bot said lint passed."}
		r := NewRenderer(Config{Generator: gen})

		emptyRes := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{})
		if emptyRes.Outcome != OutcomeBypassedBelowThreshold || emptyRes.IsSummary || emptyRes.Spoken != "" || len(emptyRes.IncludedIDs) != 0 || len(emptyRes.Provenance) != 0 {
			t.Fatalf("expected empty batch bypassed below threshold, got %+v", emptyRes)
		}

		singleRes := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
			Items: []LinkedRecapItem{
				{MessageID: "m1", SourceKey: "message:m1", SenderAgentID: "a1", Sender: "build-bot", ProjectID: "p1", Project: "core", Body: "Lint passed.", ParentVerified: true},
			},
		})
		if singleRes.Outcome != OutcomeBypassedBelowThreshold || singleRes.IsSummary || singleRes.Spoken != "" || len(singleRes.IncludedIDs) != 0 || gen.Calls() != 0 {
			t.Fatalf("expected OutcomeBypassedBelowThreshold with 0 calls, got %+v calls=%d", singleRes, gen.Calls())
		}
	})

	t.Run("duplicate_message_and_source_key_counts_as_one", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Build bot said lint passed."}
		r := NewRenderer(Config{Generator: gen})
		res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
			Items: []LinkedRecapItem{
				{MessageID: "m1", SourceKey: "message:m1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
				{MessageID: "m1", SourceKey: "message:m1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
			},
		})
		if res.Outcome != OutcomeBypassedBelowThreshold || gen.Calls() != 0 {
			t.Fatalf("expected duplicate item deduplicated to <2 with 0 calls, got %+v calls=%d", res, gen.Calls())
		}
	})

	t.Run("missing_source_key_rejected_with_zero_fallback_to_message_id", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Build bot said lint passed and unit tests are green."}
		r := NewRenderer(Config{Generator: gen})

		// 1 valid + 1 missing SourceKey -> < 2 eligible -> 0 model calls.
		belowRes := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
			Items: []LinkedRecapItem{
				{MessageID: "m1", SourceKey: "message:m1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
				{MessageID: "m2", SourceKey: "", Sender: "build-bot", Project: "core", Body: "Unit tests are green.", ParentVerified: true},
			},
		})
		if belowRes.Outcome != OutcomeBypassedBelowThreshold || gen.Calls() != 0 {
			t.Fatalf("expected missing SourceKey excluded leaving <2 and 0 calls, got %+v calls=%d", belowRes, gen.Calls())
		}

		// 2 valid + 1 whitespace SourceKey -> only the 2 valid items included,
		// and SourceKey is never synthesized from MessageID.
		filteredRes := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
			Items: []LinkedRecapItem{
				{MessageID: "m1", SourceKey: "message:m1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
				{MessageID: "m-bad", SourceKey: "   ", Sender: "build-bot", Project: "core", Body: "Dropped item.", ParentVerified: true},
				{MessageID: "m2", SourceKey: "message:m2", Sender: "build-bot", Project: "core", Body: "Unit tests are green.", ParentVerified: true},
			},
		})
		if filteredRes.Outcome != OutcomeSummarized || !filteredRes.IsSummary {
			t.Fatalf("expected 2 valid items summarized, got %+v", filteredRes)
		}
		if len(filteredRes.IncludedIDs) != 2 || filteredRes.IncludedIDs[0] != "m1" || filteredRes.IncludedIDs[1] != "m2" {
			t.Fatalf("expected IncludedIDs=[m1 m2], got %v", filteredRes.IncludedIDs)
		}
		for _, p := range filteredRes.Provenance {
			if p.SourceKey == "" || p.SourceKey == p.MessageID {
				t.Fatalf("invalid SourceKey provenance binding: %+v", p)
			}
		}
		_, payload, _ := gen.LastRequest()
		if strings.Contains(payload, "Dropped item") {
			t.Fatalf("missing-SourceKey item leaked into payload: %s", payload)
		}
	})

	t.Run("ambiguous_provenance_conflicting_message_id_and_source_key_rejected", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Build bot said lint passed and unit tests are green."}
		r := NewRenderer(Config{Generator: gen})

		// Same MessageID bound to two different SourceKeys.
		conflictMsgRes := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
			Items: []LinkedRecapItem{
				{MessageID: "m1", SourceKey: "message:a", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
				{MessageID: "m1", SourceKey: "message:b", Sender: "build-bot", Project: "core", Body: "Tests green.", ParentVerified: true},
				{MessageID: "m2", SourceKey: "message:c", Sender: "build-bot", Project: "core", Body: "Deploy ready.", ParentVerified: true},
			},
		})
		if conflictMsgRes.Outcome != OutcomeBypassedBelowThreshold || gen.Calls() != 0 {
			t.Fatalf("expected conflicting MessageID<->SourceKey excluded leaving <2 and 0 calls, got %+v calls=%d", conflictMsgRes, gen.Calls())
		}

		// Same SourceKey bound to two different MessageIDs.
		conflictSrcRes := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
			Items: []LinkedRecapItem{
				{MessageID: "m1", SourceKey: "message:shared", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
				{MessageID: "m2", SourceKey: "message:shared", Sender: "build-bot", Project: "core", Body: "Tests green.", ParentVerified: true},
				{MessageID: "m3", SourceKey: "message:unique", Sender: "build-bot", Project: "core", Body: "Deploy ready.", ParentVerified: true},
			},
		})
		if conflictSrcRes.Outcome != OutcomeBypassedBelowThreshold || gen.Calls() != 0 {
			t.Fatalf("expected conflicting SourceKey<->MessageID excluded leaving <2 and 0 calls, got %+v calls=%d", conflictSrcRes, gen.Calls())
		}
	})

	t.Run("sensitive_item_excluded_fail_closed", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Build bot said lint passed and unit tests are green."}
		r := NewRenderer(Config{Generator: gen})

		// 1 normal + 1 sensitive -> < 2 eligible -> 0 model calls.
		belowRes := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
			Items: []LinkedRecapItem{
				{MessageID: "m1", SourceKey: "message:m1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
				{MessageID: "m2", SourceKey: "message:m2", Sender: "build-bot", Project: "core", Body: "Top secret salary token.", ParentVerified: true, Sensitive: true},
			},
		})
		if belowRes.Outcome != OutcomeBypassedBelowThreshold || gen.Calls() != 0 {
			t.Fatalf("expected Sensitive item excluded leaving <2 and 0 calls, got %+v calls=%d", belowRes, gen.Calls())
		}

		// 2 normal + 1 sensitive -> 2 normal summarized, secret never enters payload.
		filteredRes := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
			Items: []LinkedRecapItem{
				{MessageID: "m1", SourceKey: "message:m1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
				{MessageID: "m-sec", SourceKey: "message:m-sec", Sender: "build-bot", Project: "core", Body: "Top secret salary token.", ParentVerified: true, Sensitive: true},
				{MessageID: "m2", SourceKey: "message:m2", Sender: "build-bot", Project: "core", Body: "Unit tests are green.", ParentVerified: true},
			},
		})
		if filteredRes.Outcome != OutcomeSummarized || !filteredRes.IsSummary {
			t.Fatalf("expected 2 non-sensitive items summarized, got %+v", filteredRes)
		}
		if len(filteredRes.IncludedIDs) != 2 || filteredRes.IncludedIDs[0] != "m1" || filteredRes.IncludedIDs[1] != "m2" {
			t.Fatalf("expected IncludedIDs=[m1 m2], got %v", filteredRes.IncludedIDs)
		}
		_, payload, _ := gen.LastRequest()
		if strings.Contains(payload, "salary") || strings.Contains(payload, "secret") {
			t.Fatalf("sensitive body leaked into payload: %s", payload)
		}
	})

	t.Run("unverified_parent_already_recapped_and_missing_attribution_excluded", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Build bot said lint passed."}
		r := NewRenderer(Config{Generator: gen})

		cases := []struct {
			name string
			bad  LinkedRecapItem
		}{
			{
				name: "unverified_parent",
				bad:  LinkedRecapItem{MessageID: "m2", SourceKey: "message:m2", Sender: "build-bot", Project: "core", Body: "Unverified note.", ParentVerified: false},
			},
			{
				name: "already_recapped",
				bad:  LinkedRecapItem{MessageID: "m2", SourceKey: "message:m2", Sender: "build-bot", Project: "core", Body: "Old note.", ParentVerified: true, AlreadyRecapped: true},
			},
			{
				name: "missing_message_id",
				bad:  LinkedRecapItem{MessageID: "   ", SourceKey: "message:m2", Sender: "build-bot", Project: "core", Body: "No ID.", ParentVerified: true},
			},
			{
				name: "missing_sender",
				bad:  LinkedRecapItem{MessageID: "m2", SourceKey: "message:m2", Sender: "", Project: "core", Body: "No sender.", ParentVerified: true},
			},
			{
				name: "unspeakable_uuid_sender",
				bad:  LinkedRecapItem{MessageID: "m2", SourceKey: "message:m2", Sender: "37a7a707-8a8a-48f6-9328-1596f072ef01", Project: "core", Body: "UUID sender.", ParentVerified: true},
			},
			{
				name: "missing_required_project",
				bad:  LinkedRecapItem{MessageID: "m2", SourceKey: "message:m2", Sender: "build-bot", Project: "", ProjectRequired: true, Body: "No project.", ParentVerified: true},
			},
			{
				name: "over_cap_body",
				bad:  LinkedRecapItem{MessageID: "m2", SourceKey: "message:m2", Sender: "build-bot", Project: "core", Body: strings.Repeat("word ", 120), ParentVerified: true},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{
					Items: []LinkedRecapItem{
						{MessageID: "m1", SourceKey: "message:m1", Sender: "build-bot", Project: "core", Body: "Lint passed.", ParentVerified: true},
						tc.bad,
					},
				})
				if res.Outcome != OutcomeBypassedBelowThreshold || res.IsSummary || res.Spoken != "" || gen.Calls() != 0 {
					t.Fatalf("case %s: expected bypassed below threshold with 0 calls, got %+v calls=%d", tc.name, res, gen.Calls())
				}
			})
		}
	})

	t.Run("max_items_cap_enforced", func(t *testing.T) {
		items := make([]LinkedRecapItem, 0, MaxLinkedRecapItems+3)
		for i := 0; i < MaxLinkedRecapItems+3; i++ {
			items = append(items, LinkedRecapItem{
				MessageID:      fmt.Sprintf("m%d", i+1),
				SourceKey:      fmt.Sprintf("message:m%d", i+1),
				Sender:         "build-bot",
				Project:        "core",
				Body:           fmt.Sprintf("Task %d passed.", i+1),
				ParentVerified: true,
			})
		}
		// Nil generator lets us inspect IncludedIDs/Provenance cap without needing a 12-clause string.
		r := NewRenderer(Config{Generator: nil})
		res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
		if res.Outcome != OutcomeFallbackUnconfigured {
			t.Fatalf("expected OutcomeFallbackUnconfigured, got %s", res.Outcome)
		}
		if len(res.IncludedIDs) != MaxLinkedRecapItems || len(res.Provenance) != MaxLinkedRecapItems {
			t.Fatalf("expected cap %d, got includedIDs=%d provenance=%d", MaxLinkedRecapItems, len(res.IncludedIDs), len(res.Provenance))
		}
	})
}

func TestRenderer_RenderLinkedRecap_ConflictingIdentityPreflightSuppression(t *testing.T) {
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	conflictMutations := []struct {
		name   string
		mutate func(*LinkedRecapItem)
	}{
		{"sensitive", func(it *LinkedRecapItem) { it.Sensitive = true }},
		{"already_recapped", func(it *LinkedRecapItem) { it.AlreadyRecapped = true }},
		{"unverified_parent", func(it *LinkedRecapItem) { it.ParentVerified = false }},
		{"reply_to_message_id", func(it *LinkedRecapItem) { it.ReplyToMessageID = "req-uuid-different" }},
		{"sender", func(it *LinkedRecapItem) { it.Sender = "other-sender" }},
		{"sender_agent_id", func(it *LinkedRecapItem) { it.SenderAgentID = "agent-other" }},
		{"project", func(it *LinkedRecapItem) { it.Project = "other-project" }},
		{"project_id", func(it *LinkedRecapItem) { it.ProjectID = "proj-other" }},
		{"body", func(it *LinkedRecapItem) { it.Body = "Different body text." }},
		{"missing_source_key_on_copy", func(it *LinkedRecapItem) { it.SourceKey = "" }},
	}

	t.Run("both_orderings_suppress_conflicted_identity_leaving_below_threshold", func(t *testing.T) {
		base := sampleLinkedRecapItems(t0)
		for _, tc := range conflictMutations {
			for _, reverse := range []bool{false, true} {
				name := fmt.Sprintf("%s_reverse_%t", tc.name, reverse)
				t.Run(name, func(t *testing.T) {
					conflicted := base[0]
					tc.mutate(&conflicted)
					items := []LinkedRecapItem{base[0], conflicted, base[1]}
					if reverse {
						items[0], items[1] = items[1], items[0]
					}
					gen := &FakeGenerator{
						Response: "Planner in the yard project picked basil for the window. Planner in the kitchen project said tile is ready for the counter.",
					}
					r := NewRenderer(Config{Generator: gen})
					res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
					if res.Outcome != OutcomeBypassedBelowThreshold || res.IsSummary || res.Spoken != "" || res.Caption != "" {
						t.Fatalf("expected OutcomeBypassedBelowThreshold fail-closed, got %+v", res)
					}
					if len(res.IncludedIDs) != 0 || len(res.Provenance) != 0 || len(res.VerifyReq.Groups) != 0 {
						t.Fatalf("expected empty IncludedIDs/Provenance/VerifyReq, got ids=%v prov=%d groups=%d", res.IncludedIDs, len(res.Provenance), len(res.VerifyReq.Groups))
					}
					if gen.Calls() != 0 {
						t.Fatalf("expected 0 generator calls, got %d", gen.Calls())
					}
				})
			}
		}
	})

	t.Run("identical_duplicate_control_still_passes_both_orderings", func(t *testing.T) {
		base := sampleLinkedRecapItems(t0)
		wantSpoken := "Planner in the yard project picked basil for the window. Planner in the kitchen project said tile is ready for the counter."
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("reverse_%t", reverse), func(t *testing.T) {
				dup := base[0]
				items := []LinkedRecapItem{base[0], dup, base[1]}
				if reverse {
					items[0], items[1] = items[1], items[0]
				}
				gen := &FakeGenerator{Response: wantSpoken}
				r := NewRenderer(Config{Generator: gen})
				res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
				if res.Outcome != OutcomeSummarized || !res.IsSummary || res.Spoken != wantSpoken || res.Caption != wantSpoken {
					t.Fatalf("expected identical duplicate control to summarize cleanly, got %+v", res)
				}
				if gen.Calls() != 1 {
					t.Fatalf("expected 1 generator call, got %d", gen.Calls())
				}
				if len(res.IncludedIDs) != 2 || res.IncludedIDs[0] != base[0].MessageID || res.IncludedIDs[1] != base[1].MessageID {
					t.Fatalf("expected IncludedIDs=[%s %s], got %v", base[0].MessageID, base[1].MessageID, res.IncludedIDs)
				}
			})
		}
	})

	t.Run("two_surviving_clean_replies_exclude_conflicted_identity_everywhere", func(t *testing.T) {
		base := sampleLinkedRecapItems(t0)
		// base[0] and base[2] are clean surviving replies (yard: window + patio).
		// base[1] (kitchen: counter / "Tile is ready.") is duplicated with a conflict.
		wantSpoken := "Planner in the yard project picked basil for the window and mint for the patio."

		for _, tc := range conflictMutations {
			for _, reverse := range []bool{false, true} {
				name := fmt.Sprintf("%s_reverse_%t", tc.name, reverse)
				t.Run(name, func(t *testing.T) {
					conflicted := base[1]
					tc.mutate(&conflicted)
					items := []LinkedRecapItem{base[0], base[1], conflicted, base[2]}
					if reverse {
						items[1], items[2] = items[2], items[1]
					}
					gen := &FakeGenerator{Response: wantSpoken}
					r := NewRenderer(Config{Generator: gen})
					res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
					if res.Outcome != OutcomeSummarized || !res.IsSummary || res.Spoken != wantSpoken || res.Caption != wantSpoken {
						t.Fatalf("expected 2 clean replies summarized, got %+v", res)
					}
					if gen.Calls() != 1 {
						t.Fatalf("expected 1 generator call, got %d", gen.Calls())
					}

					// Zero conflicted content or IDs in prompt.
					_, payload, _ := gen.LastRequest()
					for _, forbidden := range []string{"Tile is ready", "Different body text", "counter", "kitchen", "other-project", "other-sender", base[1].MessageID, base[1].SourceKey} {
						if strings.Contains(payload, forbidden) {
							t.Fatalf("conflicted token %q leaked into model payload: %s", forbidden, payload)
						}
					}

					// Zero conflicted IDs in IncludedIDs and Provenance.
					if len(res.IncludedIDs) != 2 || res.IncludedIDs[0] != base[0].MessageID || res.IncludedIDs[1] != base[2].MessageID {
						t.Fatalf("expected IncludedIDs=[%s %s], got %v", base[0].MessageID, base[2].MessageID, res.IncludedIDs)
					}
					if len(res.Provenance) != 2 {
						t.Fatalf("expected 2 provenance entries, got %d", len(res.Provenance))
					}
					for _, p := range res.Provenance {
						if p.MessageID == base[1].MessageID || p.SourceKey == base[1].SourceKey {
							t.Fatalf("conflicted provenance leaked into result: %+v", p)
						}
					}

					// Zero conflicted items in VerifyReq.
					if len(res.VerifyReq.Groups) != 1 || len(res.VerifyReq.Groups[0].Items) != 2 {
						t.Fatalf("expected 1 clean group with 2 items in VerifyReq, got %+v", res.VerifyReq)
					}
					for _, vi := range res.VerifyReq.Groups[0].Items {
						if strings.Contains(vi.Body, "Tile") || strings.Contains(vi.Body, "Different body") {
							t.Fatalf("conflicted item leaked into VerifyReq: %+v", vi)
						}
					}
				})
			}
		}
	})

	t.Run("conflict_beyond_max_items_cap_still_suppresses_identity", func(t *testing.T) {
		items := make([]LinkedRecapItem, 0, MaxLinkedRecapItems+2)
		for i := 0; i < MaxLinkedRecapItems+1; i++ {
			items = append(items, LinkedRecapItem{
				MessageID:        fmt.Sprintf("m%d", i+1),
				SourceKey:        fmt.Sprintf("message:m%d", i+1),
				ReplyToMessageID: fmt.Sprintf("r%d", i+1),
				SenderAgentID:    "a1",
				Sender:           "build-bot",
				ProjectID:        "p1",
				Project:          "core",
				Body:             fmt.Sprintf("Task %d passed.", i+1),
				ParentVerified:   true,
				CreatedAt:        t0.Add(time.Duration(i) * time.Minute),
			})
		}
		// Place a Sensitive conflict for m1 BEYOND MaxLinkedRecapItems.
		beyondCapConflict := items[0]
		beyondCapConflict.Sensitive = true
		items = append(items, beyondCapConflict)

		// Nil generator lets us verify exact preflight-filtered IncludedIDs,
		// Provenance, and VerifyReq without synthesizing a 12-item sentence.
		r := NewRenderer(Config{Generator: nil})
		res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
		if res.Outcome != OutcomeFallbackUnconfigured {
			t.Fatalf("expected OutcomeFallbackUnconfigured, got %s", res.Outcome)
		}
		if len(res.IncludedIDs) != MaxLinkedRecapItems {
			t.Fatalf("expected %d surviving items (m2..m%d), got %d (%v)", MaxLinkedRecapItems, MaxLinkedRecapItems+1, len(res.IncludedIDs), res.IncludedIDs)
		}
		for _, id := range res.IncludedIDs {
			if id == "m1" {
				t.Fatalf("m1 must be suppressed by conflict beyond cap, got IncludedIDs=%v", res.IncludedIDs)
			}
		}
		for _, p := range res.Provenance {
			if p.MessageID == "m1" || p.SourceKey == "message:m1" {
				t.Fatalf("m1 provenance leaked despite beyond-cap conflict: %+v", p)
			}
		}
		for _, g := range res.VerifyReq.Groups {
			for _, vi := range g.Items {
				if strings.Contains(vi.Body, "Task 1 passed") {
					t.Fatalf("m1 body leaked into VerifyReq despite beyond-cap conflict: %+v", vi)
				}
			}
		}
	})
}

func TestRenderer_RenderLinkedRecap_ErrorTimeoutAndUnverifiedFailClosed(t *testing.T) {
	items := []LinkedRecapItem{
		{
			MessageID:        "m1",
			SourceKey:        "message:m1",
			ReplyToMessageID: "r1",
			SenderAgentID:    "a1",
			Sender:           "deploy-bot",
			ProjectID:        "p1",
			Project:          "prod",
			ProjectRequired:  true,
			Body:             "Staging is not ready and delta is -5 percent.",
			ParentVerified:   true,
		},
		{
			MessageID:        "m2",
			SourceKey:        "message:m2",
			ReplyToMessageID: "r2",
			SenderAgentID:    "a1",
			Sender:           "deploy-bot",
			ProjectID:        "p1",
			Project:          "prod",
			ProjectRequired:  true,
			Body:             "Canary is paused.",
			ParentVerified:   true,
		},
	}

	t.Run("unconfigured_nil_generator", func(t *testing.T) {
		r := NewRenderer(Config{Generator: nil})
		res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
		if res.Outcome != OutcomeFallbackUnconfigured || res.IsSummary || res.Spoken != "" || res.Caption != "" {
			t.Fatalf("expected OutcomeFallbackUnconfigured fail-closed, got %+v", res)
		}
		if len(res.IncludedIDs) != 2 || len(res.Provenance) != 2 {
			t.Fatalf("expected 2 bound provenance records on fallback, got ids=%v prov=%d", res.IncludedIDs, len(res.Provenance))
		}
	})

	t.Run("provider_error", func(t *testing.T) {
		gen := &FakeGenerator{Err: errors.New("upstream 503")}
		r := NewRenderer(Config{Generator: gen})
		res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
		if res.Outcome != OutcomeFallbackProviderErr || res.IsSummary || res.Spoken != "" || res.Caption != "" {
			t.Fatalf("expected OutcomeFallbackProviderErr fail-closed, got %+v", res)
		}
	})

	t.Run("incomplete_output_error", func(t *testing.T) {
		gen := &FakeGenerator{Err: ErrIncompleteOutput}
		r := NewRenderer(Config{Generator: gen})
		res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
		if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary || res.Spoken != "" || res.Caption != "" {
			t.Fatalf("expected OutcomeFallbackUnsafeOutput for ErrIncompleteOutput, got %+v", res)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		gen := &FakeGenerator{
			Delay:    200 * time.Millisecond,
			Response: "Deploy bot in the prod project said staging is not ready and delta is -5 percent, and canary is paused.",
		}
		r := NewRenderer(Config{Generator: gen, Timeout: 25 * time.Millisecond})
		res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
		if res.Outcome != OutcomeFallbackTimeout || res.IsSummary || res.Spoken != "" || res.Caption != "" {
			t.Fatalf("expected OutcomeFallbackTimeout fail-closed, got %+v", res)
		}
	})

	tamperedCases := []struct {
		name string
		out  string
	}{
		{"empty_output", "   "},
		{"flipped_negation", "Deploy bot in the prod project said staging is ready and delta is -5 percent, and canary is paused."},
		{"flipped_sign", "Deploy bot in the prod project said staging is not ready and delta is +5 percent, and canary is paused."},
		{"hallucinated_qualifier", "Deploy bot in the prod project said staging is not ready for production and delta is -5 percent, and canary is paused."},
		{"meta_prefix", "Summary: Deploy bot in the prod project said staging is not ready and delta is -5 percent, and canary is paused."},
		{"technical_detail_phrase", "Deploy bot in the prod project said a technical detail, staging is not ready and delta is -5 percent, and canary is paused."},
		{"missing_required_project", "Deploy bot said staging is not ready and delta is -5 percent, and canary is paused."},
		{"count_offer_bypass_attempt", "You have 2 replies waiting from deploy bot in the prod project. Select a reply to hear the details."},
		{"dense_url_leak", "Deploy bot in the prod project said staging is not ready at https://example.com and delta is -5 percent, and canary is paused."},
		{"over_length_cap", "Deploy bot in the prod project said staging is not ready and delta is -5 percent, and canary is paused. " + strings.Repeat("extra ", 80)},
	}
	for _, tc := range tamperedCases {
		t.Run("tampered_"+tc.name, func(t *testing.T) {
			gen := &FakeGenerator{Response: tc.out}
			r := NewRenderer(Config{Generator: gen})
			res := r.RenderLinkedRecap(context.Background(), "u1", LinkedRecapRequest{Items: items})
			if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary || res.Spoken != "" || res.Caption != "" {
				t.Fatalf("expected OutcomeFallbackUnsafeOutput fail-closed for %s, got %+v", tc.name, res)
			}
		})
	}
}
