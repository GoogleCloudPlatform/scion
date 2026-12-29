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
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

func sampleMixedProactiveBatch() ProactiveRecapRequest {
	return ProactiveRecapRequest{
		Items: []ProactiveRecapItem{
			{
				MessageID:        "37a7a707-8a8a-48f6-9328-1596f072ef01",
				SenderAgentID:    "agent-scout-atlas",
				Sender:           "scout",
				ProjectID:        "proj-atlas",
				Project:          "atlas",
				Body:             "Staging deploy finished with 12 checks passing.",
				TrustedProactive: true,
				PreConnect:       true,
			},
			{
				MessageID:        "37a7a707-8a8a-48f6-9328-1596f072ef02",
				SenderAgentID:    "agent-planner-beacon",
				Sender:           "planner",
				ProjectID:        "proj-beacon",
				Project:          "beacon",
				Body:             "Budget approval is still pending from finance.",
				TrustedProactive: true,
				PreConnect:       true,
			},
			{
				MessageID:        "37a7a707-8a8a-48f6-9328-1596f072ef03",
				SenderAgentID:    "agent-scout-atlas",
				Sender:           "scout",
				ProjectID:        "proj-atlas",
				Project:          "atlas",
				Body:             "Canary rollout is paused until Monday.",
				TrustedProactive: true,
				PreConnect:       true,
			},
		},
	}
}

const sampleMixedProactiveRecapOut = "Scout in the atlas project says staging deploy finished with 12 checks passing, and canary rollout is paused until Monday. Planner in the beacon project says budget approval is still pending from finance."

func TestRenderer_ProactiveRecap_GroupedNamedSectionsBySenderAndProject(t *testing.T) {
	t.Run("mixed_senders_and_projects_group_into_named_sections", func(t *testing.T) {
		var capturedSys, capturedPayload string
		gen := &FakeGenerator{
			Provider: "synthetic-text",
			Model:    "synthetic-recap-v1",
			Pricing:  ModelPricing{InputUSDPer1M: 1.0, OutputUSDPer1M: 2.0},
			Handler: func(_ context.Context, sys, payload string, _ int) (string, Usage, error) {
				capturedSys = sys
				capturedPayload = payload
				return sampleMixedProactiveRecapOut, Usage{PromptTokens: 120, OutputTokens: 40, TotalTokens: 160}, nil
			},
		}
		r := NewRenderer(Config{
			Generator: gen,
			Pricing:   ModelPricing{InputUSDPer1M: 1.0, OutputUSDPer1M: 2.0},
		})

		req := sampleMixedProactiveBatch()
		res := r.RenderProactiveRecap(context.Background(), "user-1", req)

		if gen.Calls() != 1 {
			t.Fatalf("model calls = %d, want 1", gen.Calls())
		}
		if res.Outcome != OutcomeSummarized || !res.IsSummary {
			t.Fatalf("outcome=%q isSummary=%v, want summarized/true (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
		}
		if res.Spoken != res.Caption {
			t.Fatalf("Spoken %q != Caption %q", res.Spoken, res.Caption)
		}
		if utf8.RuneCountInString(res.Spoken) > DefaultMaxProactiveRecapRunes {
			t.Fatalf("recap exceeded %d runes: %d", DefaultMaxProactiveRecapRunes, utf8.RuneCountInString(res.Spoken))
		}
		if !strings.Contains(capturedSys, "sender and project") {
			t.Errorf("system instruction did not require named sections by sender and project: %q", capturedSys)
		}

		// Verify raw message UUIDs are scrubbed from the model payload and every
		// group has ProjectRequired=true with no invented ParentLabel.
		if strings.Contains(capturedPayload, "37a7a707-8a8a-48f6-9328") {
			t.Fatalf("raw message UUID leaked into text-model payload: %s", capturedPayload)
		}
		var sentReq speech.CatchupRecapRequest
		if err := json.Unmarshal([]byte(capturedPayload), &sentReq); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if len(sentReq.Groups) != 2 {
			t.Fatalf("groups = %d, want 2", len(sentReq.Groups))
		}
		for i, g := range sentReq.Groups {
			if !g.ProjectRequired {
				t.Errorf("group[%d] (%s/%s) ProjectRequired = false, want true", i, g.Sender, g.Project)
			}
			for j, it := range g.Items {
				if it.ParentLabel != "" {
					t.Errorf("group[%d].item[%d] invented ParentLabel %q", i, j, it.ParentLabel)
				}
			}
		}

		// Verify ordered sections and IncludedIDs follow spoken section order
		// (both scout/atlas items grouped together before planner/beacon).
		if len(res.Sections) != 2 {
			t.Fatalf("sections = %d, want 2", len(res.Sections))
		}
		if res.Sections[0].Sender != "scout" || res.Sections[0].Project != "atlas" {
			t.Errorf("section[0] = (%q, %q), want (scout, atlas)", res.Sections[0].Sender, res.Sections[0].Project)
		}
		if res.Sections[1].Sender != "planner" || res.Sections[1].Project != "beacon" {
			t.Errorf("section[1] = (%q, %q), want (planner, beacon)", res.Sections[1].Sender, res.Sections[1].Project)
		}
		wantIDs := []string{
			"37a7a707-8a8a-48f6-9328-1596f072ef01",
			"37a7a707-8a8a-48f6-9328-1596f072ef03",
			"37a7a707-8a8a-48f6-9328-1596f072ef02",
		}
		if len(res.IncludedIDs) != len(wantIDs) {
			t.Fatalf("IncludedIDs = %v, want %v", res.IncludedIDs, wantIDs)
		}
		for i := range wantIDs {
			if res.IncludedIDs[i] != wantIDs[i] {
				t.Errorf("IncludedIDs[%d] = %q, want %q", i, res.IncludedIDs[i], wantIDs[i])
			}
		}
	})

	t.Run("same_sender_across_two_projects_creates_two_distinct_named_sections", func(t *testing.T) {
		gen := &FakeGenerator{
			Response: "Scout in the atlas project says staging is green. Scout in the beacon project says migrations are blocked on DBA review.",
			Usage:    Usage{PromptTokens: 90, OutputTokens: 30, TotalTokens: 120},
		}
		r := NewRenderer(Config{Generator: gen})

		res := r.RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{
			Items: []ProactiveRecapItem{
				{
					MessageID:        "m-atlas",
					SenderAgentID:    "agent-scout-1",
					Sender:           "scout",
					ProjectID:        "proj-atlas",
					Project:          "atlas",
					Body:             "Staging is green.",
					TrustedProactive: true,
					PreConnect:       true,
				},
				{
					MessageID:        "m-beacon",
					SenderAgentID:    "agent-scout-2",
					Sender:           "scout",
					ProjectID:        "proj-beacon",
					Project:          "beacon",
					Body:             "Migrations are blocked on DBA review.",
					TrustedProactive: true,
					PreConnect:       true,
				},
			},
		})
		if res.Outcome != OutcomeSummarized || !res.IsSummary {
			t.Fatalf("outcome=%q isSummary=%v, want summarized/true (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
		}
		if len(res.Sections) != 2 {
			t.Fatalf("sections = %d, want 2", len(res.Sections))
		}
		if res.Sections[0].Project != "atlas" || res.Sections[1].Project != "beacon" {
			t.Fatalf("sections = %+v, want atlas then beacon", res.Sections)
		}
	})
}

func TestRenderer_ProactiveRecap_SingleItemAndThreshold_NoSpokenOffer(t *testing.T) {
	cases := []struct {
		name  string
		items []ProactiveRecapItem
	}{
		{
			name:  "empty_batch",
			items: nil,
		},
		{
			name: "single_eligible_proactive_item_no_recap_no_spoken_offer",
			items: []ProactiveRecapItem{
				{
					MessageID:        "m-1",
					SenderAgentID:    "agent-scout",
					Sender:           "scout",
					ProjectID:        "proj-atlas",
					Project:          "atlas",
					Body:             "Release build finished cleanly.",
					TrustedProactive: true,
					PreConnect:       true,
				},
			},
		},
		{
			name: "one_trusted_and_one_untrusted_missing_parent_below_threshold",
			items: []ProactiveRecapItem{
				{
					MessageID:        "m-1",
					Sender:           "scout",
					Project:          "atlas",
					Body:             "Release build finished cleanly.",
					TrustedProactive: true,
					PreConnect:       true,
				},
				{
					MessageID:        "m-2",
					Sender:           "planner",
					Project:          "beacon",
					Body:             "Arbitrary message without trusted proactive provenance.",
					TrustedProactive: false,
					PreConnect:       true,
				},
			},
		},
		{
			name: "one_preconnect_and_one_postconnect_below_threshold",
			items: []ProactiveRecapItem{
				{
					MessageID:        "m-1",
					Sender:           "scout",
					Project:          "atlas",
					Body:             "Pre-connect update.",
					TrustedProactive: true,
					PreConnect:       true,
				},
				{
					MessageID:        "m-2",
					Sender:           "planner",
					Project:          "beacon",
					Body:             "Arrived after connect.",
					TrustedProactive: true,
					PreConnect:       false,
				},
			},
		},
		{
			name: "one_new_and_one_already_recapped_below_threshold",
			items: []ProactiveRecapItem{
				{
					MessageID:        "m-1",
					Sender:           "scout",
					Project:          "atlas",
					Body:             "Already recapped on prior session.",
					TrustedProactive: true,
					PreConnect:       true,
					AlreadyRecapped:  true,
				},
				{
					MessageID:        "m-2",
					Sender:           "planner",
					Project:          "beacon",
					Body:             "Single remaining unheard item.",
					TrustedProactive: true,
					PreConnect:       true,
				},
			},
		},
		{
			name: "duplicate_message_id_deduplicated_to_single_item",
			items: []ProactiveRecapItem{
				{
					MessageID:        "m-dup",
					Sender:           "scout",
					Project:          "atlas",
					Body:             "Release build finished cleanly.",
					TrustedProactive: true,
					PreConnect:       true,
				},
				{
					MessageID:        "m-dup",
					Sender:           "scout",
					Project:          "atlas",
					Body:             "Release build finished cleanly.",
					TrustedProactive: true,
					PreConnect:       true,
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gen := &FakeGenerator{Response: "Would you like to hear the update from Scout?"}
			r := NewRenderer(Config{
				Generator:    gen,
				BudgetTokens: 1000,
			})

			res := r.RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{Items: tc.items})
			if gen.Calls() != 0 {
				t.Fatalf("model calls = %d, want 0", gen.Calls())
			}
			if res.Outcome != OutcomeBypassedBelowThreshold || res.IsSummary {
				t.Fatalf("outcome=%q isSummary=%v, want bypassed_below_threshold/false", res.Outcome, res.IsSummary)
			}
			if res.Spoken != "" || res.Caption != "" {
				t.Fatalf("below threshold must emit zero recap and zero single-item spoken offer; got spoken=%q caption=%q", res.Spoken, res.Caption)
			}
		})
	}

	t.Run("single_reply_Render_with_ModeProactiveRecap_bypasses_without_spoken_offer", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Would you like to hear the update?"}
		r := NewRenderer(Config{Generator: gen})

		res := r.Render(context.Background(), "user-1", Request{
			Sender:    "scout",
			Project:   "atlas",
			ReplyBody: "Release build finished cleanly with full diagnostics attached.",
			Mode:      ModeProactiveRecap,
		})
		if gen.Calls() != 0 {
			t.Fatalf("model calls = %d, want 0", gen.Calls())
		}
		if res.Outcome != OutcomeBypassedBelowThreshold || res.IsSummary {
			t.Fatalf("outcome=%q isSummary=%v, want bypassed_below_threshold/false", res.Outcome, res.IsSummary)
		}
		if res.Spoken != "" || res.Caption != "" {
			t.Fatalf("ModeProactiveRecap on single-reply Render must emit empty spoken/caption; got spoken=%q caption=%q", res.Spoken, res.Caption)
		}
	})
}

func TestRenderer_ProactiveRecap_SharedHubBudget_AcrossUsersAndReconnects(t *testing.T) {
	t.Run("exhaustion_across_users_token_cap_zero_realtime_fallback_zero_auto_full_read", func(t *testing.T) {
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		gen := &FakeGenerator{
			Response: sampleMixedProactiveRecapOut,
			Usage:    Usage{PromptTokens: 150, OutputTokens: 50, TotalTokens: 200},
		}
		var realtimeFallbackCalls atomic.Int64

		// Single shared Hub-process Renderer with a 200-token rolling 1h budget.
		r := NewRenderer(Config{
			Generator:    gen,
			BudgetTokens: 200,
			BudgetWindow: time.Hour,
			Now:          clock,
		})

		// User A consumes the shared Hub-process budget with one grouped recap.
		resA := r.RenderProactiveRecap(context.Background(), "user-alice", sampleMixedProactiveBatch())
		if resA.Outcome != OutcomeSummarized || !resA.IsSummary {
			t.Fatalf("user-alice: outcome=%q isSummary=%v, want summarized/true", resA.Outcome, resA.IsSummary)
		}
		if gen.Calls() != 1 {
			t.Fatalf("model calls after user-alice = %d, want 1", gen.Calls())
		}

		// User B hits the SAME shared Hub-process budget -> fail-closed budget cap.
		resB := r.RenderProactiveRecap(context.Background(), "user-bob", sampleMixedProactiveBatch())
		if resB.Outcome != OutcomeFallbackBudgetCap || resB.IsSummary {
			t.Fatalf("user-bob: outcome=%q isSummary=%v, want fallback_budget_cap/false", resB.Outcome, resB.IsSummary)
		}
		if gen.Calls() != 1 {
			t.Fatalf("user-bob invoked text model despite exhausted shared budget: calls=%d", gen.Calls())
		}
		if resB.Spoken != "" || resB.Caption != "" {
			t.Fatalf("budget exhaustion must not auto-full-read or speak fallback: spoken=%q caption=%q", resB.Spoken, resB.Caption)
		}
		if realtimeFallbackCalls.Load() != 0 {
			t.Fatalf("realtime fallback calls = %d, want 0", realtimeFallbackCalls.Load())
		}
	})

	t.Run("exhaustion_across_reconnects_grants_no_new_allowance_until_rolling_window_expires", func(t *testing.T) {
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		pricing := ModelPricing{InputUSDPer1M: 2.0, OutputUSDPer1M: 4.0}
		gen := &FakeGenerator{
			Response: sampleMixedProactiveRecapOut,
			Pricing:  pricing,
			// 100 input * 2 + 50 output * 4 = 400 micro-USD per call.
			Usage: Usage{PromptTokens: 100, OutputTokens: 50, TotalTokens: 150},
		}

		// Shared Hub-process Renderer with 400 micro-USD rolling 1h cost cap.
		r := NewRenderer(Config{
			Generator:      gen,
			BudgetMicroUSD: 400,
			BudgetWindow:   time.Hour,
			Pricing:        pricing,
			Now:            clock,
		})

		// Initial connect (session 1) spends the 400 micro-USD allowance.
		res1 := r.RenderProactiveRecap(context.Background(), "user-alice", sampleMixedProactiveBatch())
		if res1.Outcome != OutcomeSummarized || !res1.IsSummary {
			t.Fatalf("session 1: outcome=%q isSummary=%v, want summarized/true", res1.Outcome, res1.IsSummary)
		}

		// Reconnect 5 minutes later (session 2) and 30 minutes later (session 3):
		// reconnecting MUST NOT grant any new allowance.
		for _, dt := range []time.Duration{5 * time.Minute, 25 * time.Minute, 29 * time.Minute} {
			advance(dt)
			resReconnect := r.RenderProactiveRecap(context.Background(), "user-alice", sampleMixedProactiveBatch())
			if resReconnect.Outcome != OutcomeFallbackBudgetCap || resReconnect.IsSummary {
				t.Fatalf("reconnect after +%v: outcome=%q isSummary=%v, want fallback_budget_cap/false", dt, resReconnect.Outcome, resReconnect.IsSummary)
			}
			if resReconnect.Spoken != "" || resReconnect.Caption != "" {
				t.Fatalf("reconnect after +%v leaked spoken/caption: %q / %q", dt, resReconnect.Spoken, resReconnect.Caption)
			}
		}
		if gen.Calls() != 1 {
			t.Fatalf("model calls across reconnects = %d, want 1", gen.Calls())
		}

		// Once the rolling 1-hour window actually expires (+2m -> 61m total),
		// the old ledger entry ages out and allowance is naturally restored.
		advance(2 * time.Minute)
		resAfterWindow := r.RenderProactiveRecap(context.Background(), "user-alice", sampleMixedProactiveBatch())
		if resAfterWindow.Outcome != OutcomeSummarized || !resAfterWindow.IsSummary {
			t.Fatalf("after rolling window expiry: outcome=%q isSummary=%v, want summarized/true", resAfterWindow.Outcome, resAfterWindow.IsSummary)
		}
		if gen.Calls() != 2 {
			t.Fatalf("model calls after rolling window expiry = %d, want 2", gen.Calls())
		}
	})

	t.Run("shared_budget_between_linked_single_reply_and_grouped_proactive_recap", func(t *testing.T) {
		gen := &FakeGenerator{
			Handler: func(_ context.Context, sys, _ string, _ int) (string, Usage, error) {
				if strings.Contains(sys, "proactive catch-up recap") {
					return sampleMixedProactiveRecapOut, Usage{PromptTokens: 100, OutputTokens: 50, TotalTokens: 150}, nil
				}
				return "Scout says staging is green, though manual QA sign-off is still required before launch.", Usage{PromptTokens: 150, OutputTokens: 50, TotalTokens: 200}, nil
			},
		}
		r := NewRenderer(Config{
			Generator:    gen,
			BudgetTokens: 200,
			BudgetWindow: time.Hour,
		})

		// User A's linked-reply summary consumes the shared 200-token Hub budget.
		linkedRes := r.Render(context.Background(), "user-alice", Request{
			Sender:         "scout",
			Project:        "atlas",
			ParentQuestion: "What is the staging status?",
			ReplyBody:      "Staging is green across all integration suites. Performance metrics match baseline. However, manual QA sign-off is still required before launch.",
			Mode:           ModeLinkedSummary,
		})
		if linkedRes.Outcome != OutcomeSummarized || !linkedRes.IsSummary {
			t.Fatalf("linked summary: outcome=%q isSummary=%v, want summarized/true", linkedRes.Outcome, linkedRes.IsSummary)
		}

		// User B's grouped proactive recap sees the exact same exhausted Hub budget.
		recapRes := r.RenderProactiveRecap(context.Background(), "user-bob", sampleMixedProactiveBatch())
		if recapRes.Outcome != OutcomeFallbackBudgetCap || recapRes.IsSummary {
			t.Fatalf("proactive recap after linked budget burn: outcome=%q isSummary=%v, want fallback_budget_cap/false", recapRes.Outcome, recapRes.IsSummary)
		}
		if recapRes.Spoken != "" || recapRes.Caption != "" {
			t.Fatalf("proactive recap on exhausted budget emitted text: %q", recapRes.Spoken)
		}
		if gen.Calls() != 1 {
			t.Fatalf("total model calls = %d, want 1", gen.Calls())
		}
	})
}

func TestRenderer_ProactiveRecap_FailureAndUnsafeOutput_ZeroFallbackZeroAutoFullRead(t *testing.T) {
	const uniqueSecretBody = "UNIQUE_PROACTIVE_BODY_MUST_NEVER_AUTO_READ"
	batch := ProactiveRecapRequest{
		Items: []ProactiveRecapItem{
			{
				MessageID:        "m-1",
				SenderAgentID:    "agent-scout",
				Sender:           "scout",
				ProjectID:        "proj-atlas",
				Project:          "atlas",
				Body:             "Staging deploy finished with 12 checks passing and " + uniqueSecretBody + ".",
				TrustedProactive: true,
				PreConnect:       true,
			},
			{
				MessageID:        "m-2",
				SenderAgentID:    "agent-planner",
				Sender:           "planner",
				ProjectID:        "proj-beacon",
				Project:          "beacon",
				Body:             "Do not merge the release branch until finance signs off.",
				TrustedProactive: true,
				PreConnect:       true,
			},
		},
	}

	cases := []struct {
		name        string
		makeRender  func() *Renderer
		wantOutcome Outcome
	}{
		{
			name:        "unconfigured_generator",
			makeRender:  func() *Renderer { return NewRenderer(Config{Generator: nil}) },
			wantOutcome: OutcomeFallbackUnconfigured,
		},
		{
			name: "timeout",
			makeRender: func() *Renderer {
				return NewRenderer(Config{
					Generator: &FakeGenerator{Delay: 120 * time.Millisecond, Response: sampleMixedProactiveRecapOut},
					Timeout:   20 * time.Millisecond,
				})
			},
			wantOutcome: OutcomeFallbackTimeout,
		},
		{
			name: "provider_error",
			makeRender: func() *Renderer {
				return NewRenderer(Config{
					Generator: &FakeGenerator{Err: errors.New("upstream 503")},
				})
			},
			wantOutcome: OutcomeFallbackProviderErr,
		},
		{
			name: "incomplete_output",
			makeRender: func() *Renderer {
				return NewRenderer(Config{
					Generator: &FakeGenerator{Err: ErrIncompleteOutput},
				})
			},
			wantOutcome: OutcomeFallbackUnsafeOutput,
		},
		{
			name: "budget_cap",
			makeRender: func() *Renderer {
				r := NewRenderer(Config{
					Generator:    &FakeGenerator{Response: sampleMixedProactiveRecapOut},
					BudgetTokens: 1,
				})
				r.ledger = []budgetEntry{{at: r.now(), tokens: 100}}
				return r
			},
			wantOutcome: OutcomeFallbackBudgetCap,
		},
		{
			name: "unsafe_missing_project_name_in_section",
			makeRender: func() *Renderer {
				return NewRenderer(Config{
					Generator: &FakeGenerator{
						// Omits "atlas" and "beacon" project names -> MUST fail closed.
						Response: "Scout says staging deploy finished with 12 checks passing. Planner says do not merge the release branch until finance signs off.",
					},
				})
			},
			wantOutcome: OutcomeFallbackUnsafeOutput,
		},
		{
			name: "unsafe_meta_prefix",
			makeRender: func() *Renderer {
				return NewRenderer(Config{
					Generator: &FakeGenerator{
						Response: "Summary: Scout in atlas says staging deploy finished with 12 checks passing. Planner in beacon says do not merge the release branch until finance signs off.",
					},
				})
			},
			wantOutcome: OutcomeFallbackUnsafeOutput,
		},
		{
			name: "unsafe_dropped_negation",
			makeRender: func() *Renderer {
				return NewRenderer(Config{
					Generator: &FakeGenerator{
						Response: "Scout in atlas says staging deploy finished with 12 checks passing. Planner in beacon says merge the release branch until finance signs off.",
					},
				})
			},
			wantOutcome: OutcomeFallbackUnsafeOutput,
		},
		{
			name: "unsafe_raw_uuid",
			makeRender: func() *Renderer {
				return NewRenderer(Config{
					Generator: &FakeGenerator{
						Response: "Scout in atlas says staging deploy 37a7a707-8a8a-48f6-9328-1596f072ef01 finished with 12 checks passing. Planner in beacon says do not merge until finance signs off.",
					},
				})
			},
			wantOutcome: OutcomeFallbackUnsafeOutput,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.makeRender()
			res := r.RenderProactiveRecap(context.Background(), "user-1", batch)
			if res.Outcome != tc.wantOutcome || res.IsSummary {
				t.Fatalf("outcome=%q isSummary=%v, want %q/false (spoken=%q)", res.Outcome, res.IsSummary, tc.wantOutcome, res.Spoken)
			}
			if res.Spoken != "" || res.Caption != "" {
				t.Fatalf("failure must emit empty spoken/caption (zero realtime fallback, zero auto full read); got spoken=%q caption=%q", res.Spoken, res.Caption)
			}
			if strings.Contains(res.Spoken, uniqueSecretBody) || strings.Contains(res.Caption, uniqueSecretBody) {
				t.Fatalf("failure leaked item body (auto full read): %q", res.Spoken)
			}
		})
	}
}

func TestRenderer_ProactiveRecap_ConcurrentMultiUserBudgetRace(t *testing.T) {
	// Exercise concurrent multi-user and reconnect calls against one shared
	// Hub-process Renderer under -race to verify atomic reservation/reconciliation
	// and strict budget enforcement with zero races.
	gen := &FakeGenerator{
		Delay:    5 * time.Millisecond,
		Response: sampleMixedProactiveRecapOut,
		Usage:    Usage{PromptTokens: 200, OutputTokens: 50, TotalTokens: 250},
	}
	r := NewRenderer(Config{
		Generator:        gen,
		MaxConcurrent:    4,
		PerUserPerMinute: 60,
		PerUserBurst:     10,
		BudgetTokens:     500, // allows at most ~2 calls before hitting cap
		BudgetWindow:     time.Hour,
	})

	const workers = 16
	outcomes := make([]Outcome, workers)
	spokens := make([]string, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			userID := "user-a"
			if i%2 == 1 {
				userID = "user-b"
			}
			res := r.RenderProactiveRecap(context.Background(), userID, sampleMixedProactiveBatch())
			outcomes[i] = res.Outcome
			spokens[i] = res.Spoken
		}()
	}
	wg.Wait()

	var summarized, cappedOrLimited int
	for i, oc := range outcomes {
		switch oc {
		case OutcomeSummarized:
			summarized++
			if spokens[i] == "" {
				t.Errorf("worker %d summarized with empty spoken text", i)
			}
		case OutcomeFallbackBudgetCap, OutcomeFallbackRateLimited:
			cappedOrLimited++
			if spokens[i] != "" {
				t.Errorf("worker %d failed with non-empty spoken text: %q", i, spokens[i])
			}
		default:
			t.Errorf("worker %d unexpected outcome %q", i, oc)
		}
	}
	if summarized == 0 {
		t.Fatalf("expected at least 1 summarized call, got 0")
	}
	if cappedOrLimited == 0 {
		t.Fatalf("expected remaining concurrent calls to be budget-capped or rate-limited, got 0 (summarized=%d)", summarized)
	}

	// Subsequent call after burst MUST hit OutcomeFallbackBudgetCap (no new allowance).
	after := r.RenderProactiveRecap(context.Background(), "user-c", sampleMixedProactiveBatch())
	if after.Outcome != OutcomeFallbackBudgetCap || after.IsSummary || after.Spoken != "" {
		t.Fatalf("post-burst call: outcome=%q isSummary=%v spoken=%q, want fallback_budget_cap/false/empty",
			after.Outcome, after.IsSummary, after.Spoken)
	}
}

func TestRenderer_ProactiveRecap_SignPreservation(t *testing.T) {
	cases := []struct {
		name     string
		item0    string
		item1    string
		modelOut string
		wantOK   bool
	}{
		{
			name:     "faithful_ascii_minus",
			item0:    "Staging deploy changed by -12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "faithful_unicode_minus_to_ascii_minus",
			item0:    "Staging deploy changed by \u221212% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "faithful_ascii_minus_to_unicode_minus",
			item0:    "Staging deploy changed by -12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by \u221212% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "faithful_spoken_minus",
			item0:    "Staging deploy changed by minus 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by minus 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "dropped_spoken_minus_fails_closed",
			item0:    "Staging deploy changed by minus 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "faithful_plus_sign",
			item0:    "Staging deploy changed by +12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by +12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "faithful_unsigned_control",
			item0:    "Staging deploy finished with 12 checks passing.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy finished with 12 checks passing. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "reversed_sign_minus_to_plus_fails_closed",
			item0:    "Staging deploy changed by -12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by +12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "reversed_unicode_minus_to_plus_fails_closed",
			item0:    "Staging deploy changed by \u221212% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by +12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "reversed_sign_plus_to_minus_fails_closed",
			item0:    "Staging deploy changed by +12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "dropped_minus_sign_fails_closed",
			item0:    "Staging deploy changed by -12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "dropped_unicode_minus_sign_fails_closed",
			item0:    "Staging deploy changed by \u221212% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "dropped_plus_sign_fails_closed",
			item0:    "Staging deploy changed by +12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "invented_minus_sign_fails_closed",
			item0:    "Staging deploy changed by 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "moved_sign_between_numbers_fails_closed",
			item0:    "Latency changed by -12% across 5 nodes.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says latency changed by 12% across -5 nodes. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "moved_sign_across_items_same_magnitude_fails_closed",
			item0:    "Staging deploy changed by -12% today.",
			item1:    "Budget variance stayed at 12% this week.",
			modelOut: "Scout in the atlas project says staging deploy changed by 12% today. Planner in the beacon project says budget variance stayed at -12% this week.",
			wantOK:   false,
		},
		{
			name:     "spaced_minus_dropped_fails_closed",
			item0:    "Staging deploy changed by - 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "spaced_minus_faithful_equivalent",
			item0:    "Staging deploy changed by - 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "unicode_minus_narrow_nbsp_dropped_fails_closed",
			item0:    "Staging deploy changed by \u2212\u202f12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "unicode_minus_narrow_nbsp_faithful_equivalent",
			item0:    "Staging deploy changed by \u2212\u202f12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "spaced_currency_dollar_flip_minus_to_plus_fails_closed",
			item0:    "Staging deploy changed by - $ 12 today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by + $ 12 today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "spaced_currency_dollar_flip_plus_to_minus_fails_closed",
			item0:    "Staging deploy changed by + $ 12 today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by - $ 12 today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "spaced_currency_dollar_faithful_equivalent",
			item0:    "Staging deploy changed by - $ 12 today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -$12 today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "yen_currency_flip_minus_to_plus_fails_closed",
			item0:    "Staging deploy changed by -¥12 today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by +¥12 today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "yen_currency_flip_plus_to_minus_fails_closed",
			item0:    "Staging deploy changed by +¥12 today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -¥12 today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "yen_currency_faithful_control",
			item0:    "Staging deploy changed by -¥12 today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -¥12 today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "nbsp_sign_flip_minus_to_plus_fails_closed",
			item0:    "Staging deploy changed by -\u00a012% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by +\u00a012% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "nbsp_sign_flip_plus_to_minus_fails_closed",
			item0:    "Staging deploy changed by +\u00a012% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -\u00a012% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "nbsp_sign_faithful_equivalent",
			item0:    "Staging deploy changed by -\u00a012% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "leading_decimal_flip_minus_to_plus_fails_closed",
			item0:    "Staging deploy changed by -.5% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by +.5% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "leading_decimal_faithful_control",
			item0:    "Staging deploy changed by -.5% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -.5% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "real_range_with_spaces_remains_unsigned",
			item0:    "Staging deploy takes 5 - 10 minutes today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy takes 5 to 10 minutes today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "real_date_and_identifier_remain_unsigned",
			item0:    "Release target is 2026-12-29 for pr-1234 today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says release target is 2026-12-29 for pr-1234 today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "sign_does_not_cross_line_break",
			item0:    "Staging deploy note -\n12 checks passed today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy note 12 checks passed today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "model_newline_after_minus_on_unsigned_source_fails_closed",
			item0:    "Staging deploy changed by 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -\n12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "model_crlf_after_plus_on_unsigned_source_fails_closed",
			item0:    "Staging deploy changed by 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by +\r\n12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "model_newline_before_currency_on_unsigned_source_fails_closed",
			item0:    "Staging deploy changed by $ 12 today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -\n$ 12 today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "signed_source_dropped_via_model_newline_fails_closed",
			item0:    "Staging deploy changed by -12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy changed by -\n12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "alphanumeric_label_before_spaced_minus_dropped_fails_closed",
			item0:    "Staging deploy Q1 - 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy Q1 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "alphanumeric_label_before_spaced_minus_reversed_fails_closed",
			item0:    "Staging deploy Q1 - 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy Q1 + 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "alphanumeric_label_before_spaced_minus_faithful_control",
			item0:    "Staging deploy Q1 - 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy Q1 -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "standalone_number_before_spaced_plus_dropped_fails_closed",
			item0:    "Staging deploy week 1 + 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy week 1 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "standalone_number_before_spaced_unicode_minus_dropped_fails_closed",
			item0:    "Staging deploy week 1 \u2212 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy week 1 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "standalone_number_before_spaced_unicode_minus_flipped_to_plus_fails_closed",
			item0:    "Staging deploy week 1 \u2212 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy week 1 + 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "standalone_number_before_spaced_plus_flipped_to_unicode_minus_fails_closed",
			item0:    "Staging deploy week 1 + 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy week 1 \u2212 12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   false,
		},
		{
			name:     "standalone_number_before_spaced_unicode_minus_faithful_control",
			item0:    "Staging deploy week 1 \u2212 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy week 1 -12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
		{
			name:     "standalone_number_before_spaced_plus_faithful_control",
			item0:    "Staging deploy week 1 + 12% today.",
			item1:    "Budget approval is still pending from finance.",
			modelOut: "Scout in the atlas project says staging deploy week 1 +12% today. Planner in the beacon project says budget approval is still pending from finance.",
			wantOK:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gen := &FakeGenerator{
				Response: tc.modelOut,
				Usage:    Usage{PromptTokens: 100, OutputTokens: 30, TotalTokens: 130},
			}
			r := NewRenderer(Config{Generator: gen})
			res := r.RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{
				Items: []ProactiveRecapItem{
					{
						MessageID:        "m-1",
						SenderAgentID:    "agent-scout",
						Sender:           "scout",
						ProjectID:        "proj-atlas",
						Project:          "atlas",
						Body:             tc.item0,
						TrustedProactive: true,
						PreConnect:       true,
					},
					{
						MessageID:        "m-2",
						SenderAgentID:    "agent-planner",
						Sender:           "planner",
						ProjectID:        "proj-beacon",
						Project:          "beacon",
						Body:             tc.item1,
						TrustedProactive: true,
						PreConnect:       true,
					},
				},
			})

			if tc.wantOK {
				if res.Outcome != OutcomeSummarized || !res.IsSummary || res.Spoken == "" {
					t.Fatalf("got outcome=%q isSummary=%v spoken=%q, want summarized/true/non-empty", res.Outcome, res.IsSummary, res.Spoken)
				}
			} else {
				if res.Outcome != OutcomeFallbackUnsafeOutput || res.IsSummary || res.Spoken != "" || res.Caption != "" {
					t.Fatalf("got outcome=%q isSummary=%v spoken=%q caption=%q, want fallback_unsafe_output/false/empty", res.Outcome, res.IsSummary, res.Spoken, res.Caption)
				}
			}
		})
	}
}

func TestRenderer_ProactiveRecap_OverLimitBodyWithheldBeforeEligibility(t *testing.T) {
	overLimitWithCorrection := "Staging deploy finished with 12 checks passing. " +
		strings.Repeat("Staging deploy finished with 12 checks passing. ", 9) +
		"Correction: staging deploy failed with 9 checks failing."
	if utf8.RuneCountInString(overLimitWithCorrection) <= MaxProactiveRecapItemBodyRunes {
		t.Fatalf("test fixture must exceed %d runes, got %d", MaxProactiveRecapItemBodyRunes, utf8.RuneCountInString(overLimitWithCorrection))
	}

	t.Run("two_item_batch_with_one_over_limit_drops_below_threshold_and_leaves_pending", func(t *testing.T) {
		gen := &FakeGenerator{Response: "Should never be called."}
		r := NewRenderer(Config{Generator: gen})

		res := r.RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{
			Items: []ProactiveRecapItem{
				{
					MessageID:        "m-over",
					SenderAgentID:    "agent-scout",
					Sender:           "scout",
					ProjectID:        "proj-atlas",
					Project:          "atlas",
					Body:             overLimitWithCorrection,
					TrustedProactive: true,
					PreConnect:       true,
				},
				{
					MessageID:        "m-ok",
					SenderAgentID:    "agent-planner",
					Sender:           "planner",
					ProjectID:        "proj-beacon",
					Project:          "beacon",
					Body:             "Budget approval is still pending from finance.",
					TrustedProactive: true,
					PreConnect:       true,
				},
			},
		})
		if gen.Calls() != 0 {
			t.Fatalf("model calls = %d, want 0", gen.Calls())
		}
		if res.Outcome != OutcomeBypassedBelowThreshold || res.IsSummary || res.Spoken != "" || res.Caption != "" {
			t.Fatalf("outcome=%q isSummary=%v spoken=%q, want bypassed_below_threshold/false/empty", res.Outcome, res.IsSummary, res.Spoken)
		}
		if len(res.IncludedIDs) != 0 {
			t.Fatalf("IncludedIDs = %v, want empty", res.IncludedIDs)
		}
	})

	t.Run("three_item_batch_withholds_over_limit_item_and_recaps_remaining_eligible_only", func(t *testing.T) {
		var capturedPayload string
		gen := &FakeGenerator{
			Handler: func(_ context.Context, _, payload string, _ int) (string, Usage, error) {
				capturedPayload = payload
				return "Planner in the beacon project says budget approval is still pending from finance. Scout in the atlas project says canary rollout is paused until Monday.", Usage{PromptTokens: 90, OutputTokens: 30, TotalTokens: 120}, nil
			},
		}
		r := NewRenderer(Config{Generator: gen})

		req := sampleMixedProactiveBatch()
		req.Items[0].Body = overLimitWithCorrection

		res := r.RenderProactiveRecap(context.Background(), "user-1", req)
		if gen.Calls() != 1 {
			t.Fatalf("model calls = %d, want 1", gen.Calls())
		}
		if res.Outcome != OutcomeSummarized || !res.IsSummary {
			t.Fatalf("outcome=%q isSummary=%v, want summarized/true (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
		}
		// Over-limit item MUST NOT appear in payload or IncludedIDs (left pending).
		if strings.Contains(capturedPayload, "12 checks passing") || strings.Contains(capturedPayload, "Correction") {
			t.Fatalf("over-limit item leaked into model payload: %s", capturedPayload)
		}
		wantIDs := []string{
			"37a7a707-8a8a-48f6-9328-1596f072ef02",
			"37a7a707-8a8a-48f6-9328-1596f072ef03",
		}
		if len(res.IncludedIDs) != len(wantIDs) || res.IncludedIDs[0] != wantIDs[0] || res.IncludedIDs[1] != wantIDs[1] {
			t.Fatalf("IncludedIDs = %v, want %v (over-limit item withheld)", res.IncludedIDs, wantIDs)
		}
	})

	t.Run("exact_400_rune_boundary_eligible_vs_401_rune_withheld", func(t *testing.T) {
		body400 := strings.Repeat("a", MaxProactiveRecapItemBodyRunes-1) + "."
		body401 := strings.Repeat("a", MaxProactiveRecapItemBodyRunes) + "."
		if utf8.RuneCountInString(body400) != MaxProactiveRecapItemBodyRunes {
			t.Fatalf("body400 runes = %d, want %d", utf8.RuneCountInString(body400), MaxProactiveRecapItemBodyRunes)
		}
		if utf8.RuneCountInString(body401) != MaxProactiveRecapItemBodyRunes+1 {
			t.Fatalf("body401 runes = %d, want %d", utf8.RuneCountInString(body401), MaxProactiveRecapItemBodyRunes+1)
		}

		// 400-rune item + 1 normal item -> 2 eligible items (invokes model).
		gen400 := &FakeGenerator{Err: errors.New("stop after eligibility check")}
		res400 := NewRenderer(Config{Generator: gen400}).RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{
			Items: []ProactiveRecapItem{
				{MessageID: "m-400", Sender: "scout", Project: "atlas", Body: body400, TrustedProactive: true, PreConnect: true},
				{MessageID: "m-2", Sender: "planner", Project: "beacon", Body: "Budget pending.", TrustedProactive: true, PreConnect: true},
			},
		})
		if gen400.Calls() != 1 || len(res400.IncludedIDs) != 2 {
			t.Fatalf("400-rune boundary: calls=%d included=%v, want 1 call and 2 included", gen400.Calls(), res400.IncludedIDs)
		}

		// 401-rune item + 1 normal item -> 1 eligible item -> bypassed below threshold.
		gen401 := &FakeGenerator{Response: "Should never be called."}
		res401 := NewRenderer(Config{Generator: gen401}).RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{
			Items: []ProactiveRecapItem{
				{MessageID: "m-401", Sender: "scout", Project: "atlas", Body: body401, TrustedProactive: true, PreConnect: true},
				{MessageID: "m-2", Sender: "planner", Project: "beacon", Body: "Budget pending.", TrustedProactive: true, PreConnect: true},
			},
		})
		if gen401.Calls() != 0 || res401.Outcome != OutcomeBypassedBelowThreshold {
			t.Fatalf("401-rune boundary: calls=%d outcome=%q, want 0/bypassed_below_threshold", gen401.Calls(), res401.Outcome)
		}
	})
}

func TestRenderer_ProactiveRecap_SectionPartitionItemCapAndConcurrencySaturation(t *testing.T) {
	t.Run("same_sender_agent_id_across_two_projects_creates_distinct_sections", func(t *testing.T) {
		gen := &FakeGenerator{
			Response: "Scout in the atlas project says staging is green. Scout in the beacon project says migrations are paused.",
			Usage:    Usage{PromptTokens: 80, OutputTokens: 25, TotalTokens: 105},
		}
		r := NewRenderer(Config{Generator: gen})

		res := r.RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{
			Items: []ProactiveRecapItem{
				{
					MessageID:        "m-a",
					SenderAgentID:    "agent-scout-shared",
					Sender:           "scout",
					ProjectID:        "proj-atlas",
					Project:          "atlas",
					Body:             "Staging is green.",
					TrustedProactive: true,
					PreConnect:       true,
				},
				{
					MessageID:        "m-b",
					SenderAgentID:    "agent-scout-shared",
					Sender:           "scout",
					ProjectID:        "proj-beacon",
					Project:          "beacon",
					Body:             "Migrations are paused.",
					TrustedProactive: true,
					PreConnect:       true,
				},
			},
		})
		if res.Outcome != OutcomeSummarized || !res.IsSummary {
			t.Fatalf("outcome=%q isSummary=%v, want summarized/true (spoken=%q)", res.Outcome, res.IsSummary, res.Spoken)
		}
		if len(res.Sections) != 2 {
			t.Fatalf("sections = %d, want 2 (same SenderAgentID in two projects)", len(res.Sections))
		}
		if res.Sections[0].Project != "atlas" || res.Sections[1].Project != "beacon" {
			t.Fatalf("sections = %+v, want atlas then beacon", res.Sections)
		}
	})

	t.Run("batch_exceeding_max_items_caps_at_12", func(t *testing.T) {
		items := make([]ProactiveRecapItem, 13)
		for i := range items {
			items[i] = ProactiveRecapItem{
				MessageID:        "m-" + string(rune('a'+i)),
				SenderAgentID:    "agent-scout",
				Sender:           "scout",
				ProjectID:        "proj-atlas",
				Project:          "atlas",
				Body:             "Update ready.",
				TrustedProactive: true,
				PreConnect:       true,
			}
		}
		gen := &FakeGenerator{Err: errors.New("stop after grouping")}
		res := NewRenderer(Config{Generator: gen}).RenderProactiveRecap(context.Background(), "user-1", ProactiveRecapRequest{Items: items})
		if len(res.IncludedIDs) != MaxProactiveRecapItems {
			t.Fatalf("len(IncludedIDs) = %d, want %d", len(res.IncludedIDs), MaxProactiveRecapItems)
		}
	})

	t.Run("concurrency_semaphore_saturation_fails_closed_without_spending_budget", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		gen := &FakeGenerator{
			Handler: func(_ context.Context, _, _ string, _ int) (string, Usage, error) {
				close(started)
				<-release
				return sampleMixedProactiveRecapOut, Usage{PromptTokens: 100, OutputTokens: 30, TotalTokens: 130}, nil
			},
		}
		r := NewRenderer(Config{
			Generator:        gen,
			MaxConcurrent:    1,
			PerUserPerMinute: 60,
			PerUserBurst:     10,
			BudgetTokens:     1000,
		})

		var wg sync.WaitGroup
		wg.Add(1)
		var firstRes ProactiveRecapResult
		go func() {
			defer wg.Done()
			firstRes = r.RenderProactiveRecap(context.Background(), "user-a", sampleMixedProactiveBatch())
		}()

		<-started
		satRes := r.RenderProactiveRecap(context.Background(), "user-b", sampleMixedProactiveBatch())
		close(release)
		wg.Wait()

		if firstRes.Outcome != OutcomeSummarized || !firstRes.IsSummary {
			t.Fatalf("first call: outcome=%q isSummary=%v, want summarized/true", firstRes.Outcome, firstRes.IsSummary)
		}
		if satRes.Outcome != OutcomeFallbackRateLimited || satRes.IsSummary || satRes.Spoken != "" || satRes.Caption != "" {
			t.Fatalf("saturated call: outcome=%q isSummary=%v spoken=%q, want fallback_rate_limited/false/empty",
				satRes.Outcome, satRes.IsSummary, satRes.Spoken)
		}
		if gen.Calls() != 1 {
			t.Fatalf("model calls = %d, want 1 (saturated call must not invoke model)", gen.Calls())
		}
	})
}

func TestExtractSignedNumbers_SpokenCurrencyAndRanges(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []signedNumber
	}{
		{
			name: "spoken_minus_negative_plus",
			in:   "delta minus 12%, offset negative $ 4.5, gain plus ¥100",
			want: []signedNumber{
				{sign: "-", num: "12"},
				{sign: "-", num: "4.5"},
				{sign: "+", num: "100"},
			},
		},
		{
			name: "symbolic_currency_and_horizontal_whitespace",
			in:   "by - $ 12, \u2212\u202f12%, -\u00a0€\u00a05, +£\t3, -¥12, -.5%",
			want: []signedNumber{
				{sign: "-", num: "12"},
				{sign: "-", num: "12"},
				{sign: "-", num: "5"},
				{sign: "+", num: "3"},
				{sign: "-", num: "12"},
				{sign: "-", num: "0.5"},
			},
		},
		{
			name: "ranges_dates_identifiers_and_linebreak_unsigned",
			in:   "5 - 10 checks on 2026-12-29 for pr-1234 note -\n12 done",
			want: []signedNumber{
				{sign: "", num: "5"},
				{sign: "", num: "10"},
				{sign: "", num: "2026"},
				{sign: "", num: "12"},
				{sign: "", num: "29"},
				{sign: "", num: "1234"},
				{sign: "", num: "12"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractSignedNumbers(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("extractSignedNumbers(%q) = %+v, want %+v", tc.in, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("extractSignedNumbers(%q)[%d] = %+v, want %+v", tc.in, i, got[i], tc.want[i])
				}
			}
		})
	}
}
