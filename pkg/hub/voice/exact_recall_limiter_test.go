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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// Exact quote readback through the Hub limiter over both scripted adapters.
// The limiter must hand the session the provider's cached audio together with
// its output transcript in one take, with no extra provider turn or turn
// budget charge. Faithful audio is released once; a mismatched transcript,
// missing audio, a cancelled take and a replay release nothing and never
// reach fresh synthesis.

const limitedExactQuote = "Deploy finished at 3pm."

const limitedExactApproved = "The build-red agent said " + limitedExactQuote

type limitedExactRecaller struct{}

func (limitedExactRecaller) Read(context.Context, recall.Query) (recall.Facts, error) {
	return recall.Facts{
		Status: recall.StatusOK,
		AsOf:   time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC),
		Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
			RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
			QuotedText: limitedExactQuote, Verified: true,
			MessageID: "msg-limited-exact", AgentID: "agent-build-red",
		}},
		KnownNames: []string{"build-red", "red"},
	}, nil
}

func (limitedExactRecaller) CheckAccess(context.Context, []recall.Fact) (bool, error) {
	return true, nil
}

// limitedExactUpstream is one scripted adapter behind its offline mock.
type limitedExactUpstream struct {
	provider   voiceproto.Provider
	setAnswer  func(text string)
	omitAudio  func()
	synthCalls func() int
}

func limitedExactReadRoute() (string, map[string]any) {
	return recall.ToolName, map[string]any{"facts": []any{map[string]any{
		"kind": string(recall.KindReplies), "target_hint": "build-red", "limit": float64(1), "exact": true,
	}}}
}

func newLimitedExactGemini(t *testing.T) limitedExactUpstream {
	t.Helper()
	mock := newMockGeminiServer(t)
	name, args := limitedExactReadRoute()
	mock.registerPCMRoute(providertest.UtteranceAudio(0xE8AC1001, 6), mockRoute{targetHint: "build-red", toolName: name, toolArgs: args})
	adapter, err := gemini.NewAdapter(gemini.Config{
		EndpointURL:      mock.wsURL(),
		CredentialLookup: gemini.StaticCredentialLookup("offline-test-key"),
		Directory:        providertest.Directory(),
		RecallEnabled:    true,
	})
	if err != nil {
		t.Fatalf("gemini.NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	return limitedExactUpstream{
		provider: adapter,
		setAnswer: func(text string) {
			mock.mu.Lock()
			mock.receiptTextOverride = func(map[string]any) string { return text }
			mock.mu.Unlock()
		},
		omitAudio: func() {
			mock.mu.Lock()
			mock.omitReceiptAudio = true
			mock.mu.Unlock()
		},
		synthCalls: func() int {
			mock.mu.Lock()
			defer mock.mu.Unlock()
			return mock.synthesisCalls
		},
	}
}

func newLimitedExactOpenAI(t *testing.T) limitedExactUpstream {
	t.Helper()
	mock := newMockOpenAIServer(t)
	name, args := limitedExactReadRoute()
	mock.defaultRoute = &mockOpenAIRoute{targetHint: "build-red", toolName: name, toolArgs: args}
	adapter, err := openai.NewAdapter(openai.Config{
		EndpointURL:      mock.wsURL(),
		CredentialLookup: openai.StaticCredentialLookup("offline-test-key"),
		Directory:        providertest.Directory(),
		RecallEnabled:    true,
	})
	if err != nil {
		t.Fatalf("openai.NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	return limitedExactUpstream{
		provider: adapter,
		setAnswer: func(text string) {
			mock.mu.Lock()
			mock.receiptTextOverride = func(map[string]any) string { return text }
			mock.mu.Unlock()
		},
		omitAudio: func() {
			mock.mu.Lock()
			mock.omitReceiptAudio = true
			mock.mu.Unlock()
		},
		synthCalls: func() int {
			_, _, synths := mock.counts()
			return synths
		},
	}
}

// newLimitedExactRegistry allows exactly two provider turns: the plan and the
// read answer. Any further charge is refused.
func newLimitedExactRegistry() *SessionRegistry {
	now := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	return NewSessionRegistry(Config{
		MaxProviderTurnsPerMinute: 60,
		MaxProviderTurnsBurst:     2,
		Clock:                     func() time.Time { return now },
	})
}

// requireLimitedBudgetSpent proves exactly two turns were charged: a third
// provider turn is refused before reaching the provider.
func requireLimitedBudgetSpent(t *testing.T, rl *rateLimitedProvider) {
	t.Helper()
	if _, err := rl.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		SessionID: "vs_limited_exact", UtteranceID: "u_budget", RequestID: "r_budget", Transcript: "budget probe",
	}); !errors.Is(err, errProviderTurnRateLimited) {
		t.Fatalf("third provider turn = %v, want errProviderTurnRateLimited (exactly two turns charged)", err)
	}
}

type limitedExactResult struct {
	state    voiceproto.AnswerSourceState
	captions []string
	frames   int
	starts   int
}

func runLimitedExactTurn(t *testing.T, rl *rateLimitedProvider) limitedExactResult {
	t.Helper()
	sess := voiceproto.NewSession(rl, voiceproto.NewSimDispatcher(providertest.Directory()), voiceproto.SessionConfig{
		SessionID: "vs_limited_exact", FeedCorrelation: true,
	})
	sess.SetAutoTurnsAllowed(true)
	sess.SetRecall(limitedExactRecaller{}, true)
	sess.SetRecallTuning(2*time.Second, time.Minute, 20)
	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
		Audio: voiceproto.DefaultAudioFormat(), Capabilities: []string{voiceproto.CapabilityAutoTurns},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	if err := sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_limited_exact", StreamID: 7, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	}, "r_limited_exact", "What did build-red say exactly?"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	pcm := providertest.UtteranceAudio(0xE8AC1001, 6)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
	for i := 0; i < len(pcm); i += bpf {
		if err := sess.HandleInputFrame(voiceproto.AudioFrame{
			Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
			StreamID: 7, Epoch: ready.Epoch, Sequence: uint64(i / bpf), Payload: pcm[i:min(i+bpf, len(pcm))],
		}); err != nil {
			t.Fatalf("HandleInputFrame: %v", err)
		}
	}
	res, err := sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_limited_exact", StreamID: 7, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	if err != nil || res.Outcome != voiceproto.AdmitAdmitted {
		t.Fatalf("AdmitCommit = (%q, %v), want admitted", res.Outcome, err)
	}
	sess.RunQueuedTurns(context.Background(), nil, nil)
	msgs, frames := sess.DrainOutbound()
	r := limitedExactResult{frames: len(frames)}
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.AnswerSourceMessage:
			r.state = v.State
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				r.captions = append(r.captions, v.Text)
			}
		case voiceproto.PlaybackStartMessage:
			r.starts++
		}
	}
	return r
}

func TestExactRecallThroughLimiter(t *testing.T) {
	upstreams := []struct {
		name string
		make func(*testing.T) limitedExactUpstream
	}{
		{"gemini", newLimitedExactGemini},
		{"openai", newLimitedExactOpenAI},
	}
	for _, up := range upstreams {
		t.Run(up.name, func(t *testing.T) {
			t.Run("faithful_audio_released_once_without_extra_turn", func(t *testing.T) {
				u := up.make(t)
				u.setAnswer(limitedExactApproved)
				rl := &rateLimitedProvider{inner: u.provider, registry: newLimitedExactRegistry(), userID: "user-exact"}
				r := runLimitedExactTurn(t, rl)
				if r.state != voiceproto.AnswerSourceVerified || r.frames == 0 || r.starts != 1 {
					t.Fatalf("faithful exact audio: state=%s frames=%d starts=%d captions=%q", r.state, r.frames, r.starts, r.captions)
				}
				if len(r.captions) == 0 || r.captions[0] != limitedExactApproved {
					t.Fatalf("captions = %q, want first %q", r.captions, limitedExactApproved)
				}
				if n := u.synthCalls(); n != 0 {
					t.Fatalf("upstream synthesis calls = %d, want 0", n)
				}
				requireLimitedBudgetSpent(t, rl)
			})
			t.Run("mismatched_transcript_withheld", func(t *testing.T) {
				u := up.make(t)
				u.setAnswer("The build-red agent said Deploy finished at 3 PM.")
				rl := &rateLimitedProvider{inner: u.provider, registry: newLimitedExactRegistry(), userID: "user-exact"}
				r := runLimitedExactTurn(t, rl)
				if r.frames != 0 || r.starts != 0 {
					t.Fatalf("mismatched transcript released frames=%d starts=%d", r.frames, r.starts)
				}
				if n := u.synthCalls(); n != 0 {
					t.Fatalf("upstream synthesis calls = %d, want 0", n)
				}
				requireLimitedBudgetSpent(t, rl)
			})
			t.Run("missing_audio_withheld_without_fresh_synthesis", func(t *testing.T) {
				u := up.make(t)
				u.setAnswer(limitedExactApproved)
				u.omitAudio()
				rl := &rateLimitedProvider{inner: u.provider, registry: newLimitedExactRegistry(), userID: "user-exact"}
				r := runLimitedExactTurn(t, rl)
				if r.frames != 0 || r.starts != 0 {
					t.Fatalf("missing audio released frames=%d starts=%d", r.frames, r.starts)
				}
				want := []string{limitedExactApproved, voiceproto.AudioUnavailableText}
				if len(r.captions) != 2 || r.captions[0] != want[0] || r.captions[1] != want[1] {
					t.Fatalf("captions = %q, want %q", r.captions, want)
				}
				if n := u.synthCalls(); n != 0 {
					t.Fatalf("upstream synthesis calls = %d, want 0", n)
				}
				requireLimitedBudgetSpent(t, rl)
			})
			t.Run("cancelled_take_and_replay_withheld", func(t *testing.T) {
				u := up.make(t)
				u.setAnswer(limitedExactApproved)
				rl := &rateLimitedProvider{inner: u.provider, registry: newLimitedExactRegistry(), userID: "user-exact"}
				ctx := context.Background()
				plan, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
					SessionID: "vs_limited_exact", UtteranceID: "u_take", RequestID: "r_take",
					Transcript: "What did build-red say exactly?", AudioPCM16: providertest.UtteranceAudio(0xE8AC1001, 6),
				})
				if err != nil || plan.ReadCall == nil {
					t.Fatalf("PlanUtterance = (%#v, %v), want a read call", plan, err)
				}
				callID := plan.ReadCall.ProviderToolCallID
				facts, _ := limitedExactRecaller{}.Read(ctx, recall.Query{})
				if _, err := rl.RespondToRead(ctx, callID, facts); err != nil {
					t.Fatalf("RespondToRead: %v", err)
				}
				exactCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurpose("exact_recall"))
				cancelled, cancel := context.WithCancel(exactCtx)
				cancel()
				if frames, tr, err := rl.SynthesizeSpeechWithTranscript(cancelled, callID, limitedExactApproved, voiceproto.DefaultAudioFormat(), 2); err == nil || len(frames) != 0 || tr != "" {
					t.Fatalf("cancelled take = (%d frames, %q, %v), want an error and nothing", len(frames), tr, err)
				}
				if frames, tr, err := rl.SynthesizeSpeechWithTranscript(exactCtx, callID, limitedExactApproved, voiceproto.DefaultAudioFormat(), 2); !errors.Is(err, voiceproto.ErrSpeechUnavailable) || len(frames) != 0 || tr != "" {
					t.Fatalf("take after cancel = (%d frames, %q, %v), want ErrSpeechUnavailable", len(frames), tr, err)
				}
				if n := u.synthCalls(); n != 0 {
					t.Fatalf("upstream synthesis calls = %d, want 0", n)
				}
				requireLimitedBudgetSpent(t, rl)
			})
			t.Run("replay_withheld", func(t *testing.T) {
				u := up.make(t)
				u.setAnswer(limitedExactApproved)
				rl := &rateLimitedProvider{inner: u.provider, registry: newLimitedExactRegistry(), userID: "user-exact"}
				ctx := context.Background()
				plan, err := rl.PlanUtterance(ctx, voiceproto.UtteranceRequest{
					SessionID: "vs_limited_exact", UtteranceID: "u_replay", RequestID: "r_replay",
					Transcript: "What did build-red say exactly?", AudioPCM16: providertest.UtteranceAudio(0xE8AC1001, 6),
				})
				if err != nil || plan.ReadCall == nil {
					t.Fatalf("PlanUtterance = (%#v, %v), want a read call", plan, err)
				}
				callID := plan.ReadCall.ProviderToolCallID
				facts, _ := limitedExactRecaller{}.Read(ctx, recall.Query{})
				spoken, err := rl.RespondToRead(ctx, callID, facts)
				if err != nil {
					t.Fatalf("RespondToRead: %v", err)
				}
				exactCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurpose("exact_recall"))
				frames, tr, err := rl.SynthesizeSpeechWithTranscript(exactCtx, callID, limitedExactApproved, voiceproto.DefaultAudioFormat(), 2)
				if err != nil || len(frames) == 0 || tr != spoken.Text || !strings.Contains(tr, limitedExactQuote) {
					t.Fatalf("first take = (%d frames, %q, %v), want cached audio with provider transcript %q", len(frames), tr, err, spoken.Text)
				}
				frames, tr, err = rl.SynthesizeSpeechWithTranscript(exactCtx, callID, limitedExactApproved, voiceproto.DefaultAudioFormat(), 2)
				if !errors.Is(err, voiceproto.ErrSpeechUnavailable) || len(frames) != 0 || tr != "" {
					t.Fatalf("replay = (%d frames, %q, %v), want ErrSpeechUnavailable", len(frames), tr, err)
				}
				if n := u.synthCalls(); n != 0 {
					t.Fatalf("upstream synthesis calls = %d, want 0", n)
				}
				requireLimitedBudgetSpent(t, rl)
			})
		})
	}
}
