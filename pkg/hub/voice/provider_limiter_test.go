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

package voice

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
)

type countingProvider struct{ plans int }

func (p *countingProvider) PlanUtterance(context.Context, voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	p.plans++
	return voiceproto.ProviderPlan{DirectReply: "ok"}, nil
}

func (p *countingProvider) RespondToReceipt(context.Context, string, voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{}, nil
}

func (p *countingProvider) SynthesizeSpeech(context.Context, string, string, voiceproto.AudioFormat, int) ([][]byte, error) {
	return nil, nil
}

// Auto-detected commits above the per-user provider-turn budget fail at
// planning without reaching the provider, and the budget is shared by every
// socket of one user but not across users.
func TestProviderLimiter_OverBudgetPlansAreRefusedBeforeTheProvider(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	reg := NewSessionRegistry(Config{
		MaxProviderTurnsPerMinute: 60,
		MaxProviderTurnsBurst:     3,
		Clock:                     func() time.Time { return now },
	})
	inner := &countingProvider{}
	wrap := func(user string) *rateLimitedProvider {
		return &rateLimitedProvider{inner: inner, registry: reg, userID: user}
	}
	socketA, socketB := wrap("user-1"), wrap("user-1")
	plan := func(p *rateLimitedProvider) error {
		_, err := p.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{Transcript: "hi"})
		return err
	}

	for i, p := range []*rateLimitedProvider{socketA, socketB, socketA} {
		if err := plan(p); err != nil {
			t.Fatalf("plan %d within burst: %v", i, err)
		}
	}
	if err := plan(socketB); !errors.Is(err, errProviderTurnRateLimited) {
		t.Fatalf("plan over burst on a second socket of the same user = %v, want errProviderTurnRateLimited", err)
	}
	if inner.plans != 3 {
		t.Fatalf("provider planned %d times, want 3 (refused call must not reach it)", inner.plans)
	}
	if err := plan(wrap("user-2")); err != nil {
		t.Fatalf("another user must have its own budget: %v", err)
	}

	now = now.Add(time.Second) // 60/min refills one token per second
	if err := plan(socketA); err != nil {
		t.Fatalf("plan after refill: %v", err)
	}
}

func newTestOpenAIAdapterForLimiter(t *testing.T, mock *mockOpenAIServer, canonical openai.CanonicalSynthesizer) *openai.Adapter {
	t.Helper()
	adapter, err := openai.NewAdapter(openai.Config{
		EndpointURL:          mock.wsURL(),
		CredentialLookup:     openai.StaticCredentialLookup("offline-test-key"),
		Directory:            []voiceproto.DirectoryAgent{{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "Reporter", Allowed: true}, {AgentID: "reporter-beta", Project: "beta", DisplayName: "Reporter", Allowed: true}},
		CanonicalSynthesizer: canonical,
	})
	if err != nil {
		t.Fatalf("openai.NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	return adapter
}

func makeAcceptedReceipt(reqID string) voiceproto.ToolResultMessage {
	return voiceproto.ToolResultMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeToolResult,
		Epoch:     1,
		RequestID: reqID,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: "msg_" + reqID,
		Recipient: "reporter-beta",
		Project:   "beta",
	}
}

// Local cache hit consumes 0 rate-limiter tokens & makes 0 upstream calls:
// 1 tool-call turn (PlanUtterance + RespondToReceipt + SynthesizeSpeech)
// consumes exactly 2 tokens total, not 3.
func TestProviderLimiter_LocalCacheHitConsumesZeroBudgetAndZeroUpstreamCalls(t *testing.T) {
	mock := newMockOpenAIServer(t)
	mock.defaultRoute = &mockOpenAIRoute{
		targetHint:  "Reporter",
		projectHint: "beta",
		body:        "check status",
	}
	adapter := newTestOpenAIAdapterForLimiter(t, mock, nil)

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	// Burst of exactly 2 tokens: enough for PlanUtterance (1) + RespondToReceipt (1),
	// with ZERO tokens left for SynthesizeSpeech.
	reg := NewSessionRegistry(Config{
		MaxProviderTurnsPerMinute: 60,
		MaxProviderTurnsBurst:     2,
		Clock:                     func() time.Time { return now },
	})
	rl := &rateLimitedProvider{inner: adapter, registry: reg, userID: "user-1"}

	ctx := context.Background()
	plan, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
		SessionID:   "vs_1",
		UtteranceID: "u_1",
		RequestID:   "req_1",
		Transcript:  "ask reporter in beta",
	})
	if err != nil || plan.ToolCall == nil {
		t.Fatalf("PlanUtterance = (%#v, %v), want tool call", plan, err)
	}

	receipt := makeAcceptedReceipt("req_1")
	spoken, err := rl.RespondToReceipt(ctx, plan.ToolCall.ProviderToolCallID, receipt)
	if err != nil {
		t.Fatalf("RespondToReceipt: %v", err)
	}

	// Budget is now 0! A local cached receipt playback MUST still succeed with
	// 0 rate-limiter tokens and 0 isolated synthesis calls.
	receiptCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurposeReceipt)
	frames, err := rl.SynthesizeSpeech(receiptCtx, "req_1", spoken.Text, voiceproto.DefaultAudioFormat(), spoken.FrameCount)
	if err != nil || len(frames) == 0 {
		t.Fatalf("SynthesizeSpeech(cached receipt) = (%d frames, %v), want frames with 0 budget", len(frames), err)
	}

	plans, receipts, synths := mock.counts()
	if plans != 1 || receipts != 1 || synths != 0 {
		t.Fatalf("upstream counts = (plans=%d, receipts=%d, synths=%d), want (1, 1, 0)", plans, receipts, synths)
	}

	// Confirm the 2-token burst was exhausted (a 3rd remote call is rate-limited).
	if _, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
		SessionID: "vs_1", UtteranceID: "u_2", RequestID: "req_2", Transcript: "second turn",
	}); !errors.Is(err, errProviderTurnRateLimited) {
		t.Fatalf("3rd remote call = %v, want errProviderTurnRateLimited (proving exactly 2 tokens used)", err)
	}
}

// Eviction, concurrent consumption, cancellation, and skipped synthesis never
// turn a stale receipt into a fresh remote synthesis:
// (1) First ID after 129 receipts stays local with 0 budget & 0 remote synthesis;
// (2) Skipped receipt before eviction is invalidated through rateLimitedProvider.DiscardLocalSpeech;
// (3) Concurrent consumption delivers frames to at most one caller and never triggers remote synthesis;
// (4) Cancelled context at SynthesizeSpeech entry evicts cache and never triggers remote synthesis;
// (5) Legitimate text clarification acquires 1 budget token and runs 1 remote synthesis;
// (6) Network-capable CanonicalSynthesizer stays outside TryTakeLocalSpeech and acquires rate-limiter budget.
func TestProviderLimiter_AtomicLocalTakeEvictionDiscardClarificationAndCanonicalBudget(t *testing.T) {
	ctx := context.Background()
	format := voiceproto.DefaultAudioFormat()

	t.Run("eviction_129_receipts_stays_local_zero_budget_zero_remote", func(t *testing.T) {
		mock := newMockOpenAIServer(t)
		mock.defaultRoute = &mockOpenAIRoute{targetHint: "Reporter", projectHint: "beta", body: "ping"}
		adapter := newTestOpenAIAdapterForLimiter(t, mock, nil)

		// Produce 129 receipts directly through the adapter so req_001 is evicted
		// from both audioCache (cap 16) and seenReceiptRefs (cap 128).
		for i := 1; i <= 129; i++ {
			reqID := fmt.Sprintf("req_%03d", i)
			plan, err := adapter.PlanUtterance(ctx, voiceproto.UtteranceRequest{
				SessionID: "vs_evict", UtteranceID: fmt.Sprintf("u_%03d", i), RequestID: reqID, Transcript: "ping",
			})
			if err != nil || plan.ToolCall == nil {
				t.Fatalf("PlanUtterance(%s): plan=%#v err=%v", reqID, plan, err)
			}
			_, err = adapter.RespondToReceipt(ctx, plan.ToolCall.ProviderToolCallID, makeAcceptedReceipt(reqID))
			if err != nil {
				t.Fatalf("RespondToReceipt(%s): %v", reqID, err)
			}
		}

		// Wrap in a rateLimitedProvider with a 1-token burst, drain that 1 token,
		// so any remote synthesis attempt would fail with errProviderTurnRateLimited
		// (and would also increment mock.synthesisCalls).
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		reg := NewSessionRegistry(Config{
			MaxProviderTurnsPerMinute: 60,
			MaxProviderTurnsBurst:     1,
			Clock:                     func() time.Time { return now },
		})
		if !reg.AllowProviderTurn("user-evict") {
			t.Fatal("failed to drain single burst token")
		}
		rl := &rateLimitedProvider{inner: adapter, registry: reg, userID: "user-evict"}

		receiptCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurposeReceipt)
		_, err := rl.SynthesizeSpeech(receiptCtx, "req_001", "Sent to reporter-beta in project beta.", format, 1)
		if !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
			t.Fatalf("evicted req_001 SynthesizeSpeech = %v, want ErrSpeechUnavailable (not rate-limited or remote)", err)
		}
		if _, _, synths := mock.counts(); synths != 0 {
			t.Fatalf("evicted req_001 triggered %d remote synthesis calls, want 0", synths)
		}
	})

	t.Run("skipped_receipt_discarded_through_rateLimitedProvider", func(t *testing.T) {
		mock := newMockOpenAIServer(t)
		mock.defaultRoute = &mockOpenAIRoute{targetHint: "Reporter", projectHint: "beta", body: "ping"}
		adapter := newTestOpenAIAdapterForLimiter(t, mock, nil)

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		reg := NewSessionRegistry(Config{
			MaxProviderTurnsPerMinute: 60,
			MaxProviderTurnsBurst:     2,
			Clock:                     func() time.Time { return now },
		})
		rl := &rateLimitedProvider{inner: adapter, registry: reg, userID: "user-skip"}

		plan, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
			SessionID: "vs_skip", UtteranceID: "u_skip", RequestID: "req_skip", Transcript: "ping",
		})
		if err != nil || plan.ToolCall == nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		_, err = rl.RespondToReceipt(ctx, plan.ToolCall.ProviderToolCallID, makeAcceptedReceipt("req_skip"))
		if err != nil {
			t.Fatalf("RespondToReceipt: %v", err)
		}

		// Session skips playback and calls DiscardLocalSpeech through rateLimitedProvider.
		rl.DiscardLocalSpeech("req_skip")

		// Subsequent SynthesizeSpeech for the discarded receipt MUST stay local
		// (ErrSpeechUnavailable), consume 0 budget (burst already 0), and make 0 remote calls.
		receiptCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurposeReceipt)
		_, err = rl.SynthesizeSpeech(receiptCtx, "req_skip", "Sent to reporter-beta in project beta.", format, 1)
		if !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
			t.Fatalf("SynthesizeSpeech after DiscardLocalSpeech = %v, want ErrSpeechUnavailable", err)
		}
		if _, _, synths := mock.counts(); synths != 0 {
			t.Fatalf("discarded receipt triggered %d remote synthesis calls, want 0", synths)
		}
	})

	t.Run("concurrent_consumption_and_cancellation_never_fall_through_remote", func(t *testing.T) {
		mock := newMockOpenAIServer(t)
		mock.defaultRoute = &mockOpenAIRoute{targetHint: "Reporter", projectHint: "beta", body: "ping"}
		adapter := newTestOpenAIAdapterForLimiter(t, mock, nil)

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		reg := NewSessionRegistry(Config{
			MaxProviderTurnsPerMinute: 60,
			MaxProviderTurnsBurst:     10,
			Clock:                     func() time.Time { return now },
		})
		rl := &rateLimitedProvider{inner: adapter, registry: reg, userID: "user-conc"}

		// 1. Concurrent consumption of a single cached receipt.
		plan, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
			SessionID: "vs_conc", UtteranceID: "u_c1", RequestID: "req_conc", Transcript: "ping",
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if _, err := rl.RespondToReceipt(ctx, plan.ToolCall.ProviderToolCallID, makeAcceptedReceipt("req_conc")); err != nil {
			t.Fatalf("RespondToReceipt: %v", err)
		}

		receiptCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurposeReceipt)
		const racers = 8
		var wg sync.WaitGroup
		var successes, unavailable atomic.Int32
		start := make(chan struct{})
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				frames, sErr := rl.SynthesizeSpeech(receiptCtx, "req_conc", "Sent to reporter-beta in project beta.", format, 1)
				if sErr == nil && len(frames) > 0 {
					successes.Add(1)
				} else if errors.Is(sErr, voiceproto.ErrSpeechUnavailable) {
					unavailable.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if successes.Load() != 1 || unavailable.Load() != racers-1 {
			t.Fatalf("concurrent consumption: successes=%d unavailable=%d, want 1 and %d", successes.Load(), unavailable.Load(), racers-1)
		}
		if _, _, synths := mock.counts(); synths != 0 {
			t.Fatalf("concurrent consumption triggered %d remote synthesis calls, want 0", synths)
		}

		// 2. Cancelled context at SynthesizeSpeech entry evicts cached audio and never triggers remote synthesis.
		plan2, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
			SessionID: "vs_conc", UtteranceID: "u_c2", RequestID: "req_cancel", Transcript: "ping",
		})
		if err != nil {
			t.Fatalf("PlanUtterance(2): %v", err)
		}
		if _, err := rl.RespondToReceipt(ctx, plan2.ToolCall.ProviderToolCallID, makeAcceptedReceipt("req_cancel")); err != nil {
			t.Fatalf("RespondToReceipt(2): %v", err)
		}
		canceledCtx, cancel := context.WithCancel(receiptCtx)
		cancel()
		if _, err := rl.SynthesizeSpeech(canceledCtx, "req_cancel", "Sent to reporter-beta in project beta.", format, 1); !errors.Is(err, context.Canceled) {
			t.Fatalf("SynthesizeSpeech(canceled) = %v, want context.Canceled", err)
		}
		// Cache entry was evicted on cancellation, so a later non-cancelled call also stays local (ErrSpeechUnavailable).
		if _, err := rl.SynthesizeSpeech(receiptCtx, "req_cancel", "Sent to reporter-beta in project beta.", format, 1); !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
			t.Fatalf("post-cancel SynthesizeSpeech = %v, want ErrSpeechUnavailable", err)
		}
		if _, _, synths := mock.counts(); synths != 0 {
			t.Fatalf("cancelled receipt triggered %d remote synthesis calls, want 0", synths)
		}
	})

	t.Run("legitimate_text_clarification_acquires_1_token_and_runs_1_remote_synthesis", func(t *testing.T) {
		mock := newMockOpenAIServer(t)
		mock.defaultRoute = &mockOpenAIRoute{
			clarifyText: "Do you mean the reporter in Alpha or the reporter in Beta?",
		}
		adapter := newTestOpenAIAdapterForLimiter(t, mock, nil)

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		// Burst of 2: 1 for PlanUtterance, 1 for isolated clarification SynthesizeSpeech.
		reg := NewSessionRegistry(Config{
			MaxProviderTurnsPerMinute: 60,
			MaxProviderTurnsBurst:     2,
			Clock:                     func() time.Time { return now },
		})
		rl := &rateLimitedProvider{inner: adapter, registry: reg, userID: "user-clarify"}

		plan, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
			SessionID: "vs_cl", UtteranceID: "u_cl", RequestID: "req_cl", Transcript: "ask the reporter",
		})
		if err != nil || plan.DirectReply == "" {
			t.Fatalf("PlanUtterance(clarify) = (%#v, %v), want DirectReply", plan, err)
		}

		clarifyCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurposeClarification)
		frames, err := rl.SynthesizeSpeech(clarifyCtx, "u_cl", plan.DirectReply, format, 1)
		if err != nil || len(frames) == 0 {
			t.Fatalf("SynthesizeSpeech(clarification) = (%d frames, %v), want frames", len(frames), err)
		}
		if _, _, synths := mock.counts(); synths != 1 {
			t.Fatalf("clarification remote synthesis calls = %d, want 1", synths)
		}

		// Budget of 2 is now exhausted (1 plan + 1 clarification synthesis).
		if _, err := rl.SynthesizeSpeech(clarifyCtx, "u_cl_2", plan.DirectReply, format, 1); !errors.Is(err, errProviderTurnRateLimited) {
			t.Fatalf("second clarification over burst = %v, want errProviderTurnRateLimited", err)
		}
	})

	t.Run("canonical_synthesizer_stays_outside_TryTakeLocalSpeech_and_acquires_budget", func(t *testing.T) {
		mock := newMockOpenAIServer(t)
		mock.defaultRoute = &mockOpenAIRoute{targetHint: "Reporter", projectHint: "beta", body: "ping"}
		mock.omitReceiptAudio = true // triggers missingAudio marker

		var canonicalCalls atomic.Int32
		adapter := newTestOpenAIAdapterForLimiter(t, mock, func(_ context.Context, _ string, f voiceproto.AudioFormat) ([][]byte, error) {
			canonicalCalls.Add(1)
			return [][]byte{make([]byte, f.BytesPerFrame())}, nil
		})

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		// Burst of 2: exhausted by PlanUtterance + RespondToReceipt so CanonicalSynthesizer
		// MUST be refused with errProviderTurnRateLimited until a token refills.
		reg := NewSessionRegistry(Config{
			MaxProviderTurnsPerMinute: 60,
			MaxProviderTurnsBurst:     2,
			Clock:                     func() time.Time { return now },
		})
		rl := &rateLimitedProvider{inner: adapter, registry: reg, userID: "user-canon"}

		plan, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
			SessionID: "vs_cn", UtteranceID: "u_cn", RequestID: "req_cn", Transcript: "ping",
		})
		if err != nil {
			t.Fatalf("PlanUtterance: %v", err)
		}
		if _, err := rl.RespondToReceipt(ctx, plan.ToolCall.ProviderToolCallID, makeAcceptedReceipt("req_cn")); err != nil {
			t.Fatalf("RespondToReceipt: %v", err)
		}

		receiptCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurposeReceipt)
		// 0 tokens left -> CanonicalSynthesizer must NOT run inside TryTakeLocalSpeech.
		if _, err := rl.SynthesizeSpeech(receiptCtx, "req_cn", "Sent to reporter-beta in project beta.", format, 1); !errors.Is(err, errProviderTurnRateLimited) {
			t.Fatalf("SynthesizeSpeech(CanonicalSynthesizer, 0 budget) = %v, want errProviderTurnRateLimited", err)
		}
		if got := canonicalCalls.Load(); got != 0 {
			t.Fatalf("CanonicalSynthesizer called %d times when over budget, want 0", got)
		}

		// Refill 1 token -> now CanonicalSynthesizer acquires budget and runs once.
		now = now.Add(time.Second)
		frames, err := rl.SynthesizeSpeech(receiptCtx, "req_cn", "Sent to reporter-beta in project beta.", format, 1)
		if err != nil || len(frames) == 0 {
			t.Fatalf("SynthesizeSpeech(CanonicalSynthesizer, refilled) = (%d frames, %v), want frames", len(frames), err)
		}
		if got := canonicalCalls.Load(); got != 1 {
			t.Fatalf("CanonicalSynthesizer calls = %d, want 1", got)
		}
	})
}
