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

package voiceproto

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cueCountingProvider fails every synthesis and counts calls, proving the cue
// never depends on (or reaches) the provider.
type cueCountingProvider struct {
	*SimProvider
	calls atomic.Int32
}

func (p *cueCountingProvider) SynthesizeSpeech(context.Context, string, string, AudioFormat, int) ([][]byte, error) {
	p.calls.Add(1)
	return nil, errors.New("tts unavailable")
}

func newProactiveCueSession(t *testing.T) (*Session, *cueCountingProvider, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	prov := &cueCountingProvider{SimProvider: NewSimProvider()}
	sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_cue_01",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        5 * time.Minute,
		Clock:              clk.Now,
	})
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	}); err != nil {
		t.Fatalf("hello: %v", err)
	}
	_, _ = sess.DrainOutbound()
	return sess, prov, clk
}

func okRevalidate(context.Context) error { return nil }

func cueStarts(sess *Session) int {
	n := 0
	for _, m := range sess.OutboundMessages() {
		if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCue {
			n++
		}
	}
	return n
}

func TestEmitProactiveArrivalCue_EmitsLocalCueWithoutProvider(t *testing.T) {
	sess, prov, _ := newProactiveCueSession(t)
	st := NewProactiveCueState()
	got, err := sess.EmitProactiveArrivalCue(context.Background(), st, "u1", okRevalidate)
	if err != nil || got != ProactiveCueEmitted {
		t.Fatalf("outcome=%v err=%v, want emitted", got, err)
	}
	if n := prov.calls.Load(); n != 0 {
		t.Fatalf("provider calls = %d, want 0 (even though TTS would fail)", n)
	}
	if cueStarts(sess) != 1 {
		t.Fatalf("cue streams = %d, want 1", cueStarts(sess))
	}
	var cueFrames int
	for _, f := range sess.OutboundFrames() {
		if f.Flags&FrameFlagCue == 0 {
			t.Fatalf("non-cue frame flags %#x", f.Flags)
		}
		cueFrames++
	}
	if cueFrames == 0 {
		t.Fatal("no cue frames")
	}
	if !IsCueRequest(proactiveArrivalCuePrefix+"u1", "") {
		t.Fatal("cue ref must match IsCueRequest")
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.activePlayback != nil || sess.micState != MicStateOff {
		t.Fatal("cue must not start speech playback or the mic")
	}
	if len(sess.replies) != 0 || len(sess.pendingReplyAcks) != 0 || len(sess.pendingProactiveAcks) != 0 {
		t.Fatal("cue-only delivery must record no heard marker or speech ack")
	}
}

func TestEmitProactiveArrivalCue_GateMatrix(t *testing.T) {
	cases := []struct {
		name string
		mut  func(s *Session)
		want ProactiveCueOutcome
	}{
		{"not_visible", func(s *Session) { s.visible = false }, ProactiveCueSkipped},
		{"audio_not_ready", func(s *Session) { s.audioReady = false }, ProactiveCueSkipped},
		{"away", func(s *Session) { s.userPresent = false }, ProactiveCueSkipped},
		{"background", func(s *Session) { s.inBackground = true }, ProactiveCueSkipped},
		{"disconnected", func(s *Session) { s.connected = false }, ProactiveCueSkipped},
		{"user_talking", func(s *Session) { s.talking = true }, ProactiveCueDeferred},
		{"active_input", func(s *Session) { s.activeInput = &activeInputState{} }, ProactiveCueDeferred},
		{"turn_in_flight", func(s *Session) { s.inFlightTurnID = 1 }, ProactiveCueDeferred},
		{"hesitating", func(s *Session) { s.userHesitating = true }, ProactiveCueDeferred},
		{"synth_active", func(s *Session) { s.activeSynthID = 7 }, ProactiveCueDeferred},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, prov, _ := newProactiveCueSession(t)
			sess.mu.Lock()
			tc.mut(sess)
			sess.mu.Unlock()
			st := NewProactiveCueState()
			got, err := sess.EmitProactiveArrivalCue(context.Background(), st, "u1", okRevalidate)
			if err != nil || got != tc.want {
				t.Fatalf("outcome=%v err=%v, want %v", got, err, tc.want)
			}
			if cueStarts(sess) != 0 || prov.calls.Load() != 0 {
				t.Fatal("no audio and no provider call expected")
			}
			// Nothing consumed: once clear, the same update chimes.
			sess.mu.Lock()
			sess.visible, sess.audioReady, sess.userPresent = true, true, true
			sess.inBackground, sess.connected, sess.talking = false, true, false
			sess.activeInput = nil
			sess.inFlightTurnID, sess.userHesitating, sess.activeSynthID = 0, false, 0
			sess.mu.Unlock()
			if got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "u1", okRevalidate); got != ProactiveCueEmitted {
				t.Fatalf("after clear outcome=%v, want emitted", got)
			}
		})
	}
}

func TestEmitProactiveArrivalCue_FailClosedRevalidationAndLease(t *testing.T) {
	t.Run("nil_revalidate", func(t *testing.T) {
		sess, _, _ := newProactiveCueSession(t)
		if got, _ := sess.EmitProactiveArrivalCue(context.Background(), NewProactiveCueState(), "u1", nil); got != ProactiveCueSkipped {
			t.Fatalf("outcome=%v", got)
		}
	})
	t.Run("revalidate_error", func(t *testing.T) {
		sess, _, _ := newProactiveCueSession(t)
		boom := errors.New("revoked")
		got, err := sess.EmitProactiveArrivalCue(context.Background(), NewProactiveCueState(), "u1",
			func(context.Context) error { return boom })
		if got != ProactiveCueRejected || !errors.Is(err, boom) || cueStarts(sess) != 0 {
			t.Fatalf("outcome=%v err=%v starts=%d", got, err, cueStarts(sess))
		}
	})
	t.Run("lease_not_owned_competing_tab", func(t *testing.T) {
		sess, _, _ := newProactiveCueSession(t)
		sess.SetPlaybackGate(func(context.Context) bool { return false })
		if got, _ := sess.EmitProactiveArrivalCue(context.Background(), NewProactiveCueState(), "u1", okRevalidate); got != ProactiveCueRejected || cueStarts(sess) != 0 {
			t.Fatalf("outcome=%v starts=%d", got, cueStarts(sess))
		}
	})
	t.Run("revoked_while_revalidating", func(t *testing.T) {
		sess, _, _ := newProactiveCueSession(t)
		got, _ := sess.EmitProactiveArrivalCue(context.Background(), NewProactiveCueState(), "u1",
			func(context.Context) error {
				sess.mu.Lock()
				sess.visible = false
				sess.mu.Unlock()
				return nil
			})
		if got != ProactiveCueSkipped || cueStarts(sess) != 0 {
			t.Fatalf("outcome=%v starts=%d", got, cueStarts(sess))
		}
	})
}

func TestEmitProactiveArrivalCue_FakeClockBurstCoalescesAndDedupes(t *testing.T) {
	ctx := context.Background()
	sess, _, clk := newProactiveCueSession(t)
	st := NewProactiveCueState()

	want := []struct {
		id    string
		after time.Duration
		out   ProactiveCueOutcome
	}{
		{"a", 0, ProactiveCueEmitted},
		{"b", 1 * time.Second, ProactiveCueCoalesced},
		{"c", 3 * time.Second, ProactiveCueCoalesced},
		{"b", 0, ProactiveCueDuplicate},                      // retry/reconnect
		{"a", 0, ProactiveCueDuplicate},                      // retry of the cue owner
		{"d", 900 * time.Millisecond, ProactiveCueCoalesced}, // t=4.9s
	}
	for _, step := range want {
		clk.Advance(step.after)
		if got, err := sess.EmitProactiveArrivalCue(ctx, st, step.id, okRevalidate); err != nil || got != step.out {
			t.Fatalf("%s: outcome=%v err=%v, want %v", step.id, got, err, step.out)
		}
	}
	if cueStarts(sess) != 1 {
		t.Fatalf("cues in burst = %d, want 1", cueStarts(sess))
	}
	// After the window a new arrival chimes again; no catch-up burst for the
	// coalesced ones.
	clk.Advance(ProactiveCueCoalesceWindow)
	if got, _ := sess.EmitProactiveArrivalCue(ctx, st, "e", okRevalidate); got != ProactiveCueEmitted {
		t.Fatalf("post-window outcome=%v", got)
	}
	if cueStarts(sess) != 2 {
		t.Fatalf("cues = %d, want 2", cueStarts(sess))
	}
}

func TestEmitProactiveArrivalCue_ConcurrentReevaluationEmitsOnce(t *testing.T) {
	sess, _, _ := newProactiveCueSession(t)
	st := NewProactiveCueState()
	var wg sync.WaitGroup
	var emitted atomic.Int32
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := string(rune('a' + i))
			if got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, id, okRevalidate); got == ProactiveCueEmitted {
				emitted.Add(1)
			}
		}()
	}
	wg.Wait()
	if emitted.Load() != 1 || cueStarts(sess) != 1 {
		t.Fatalf("emitted=%d streams=%d, want 1/1", emitted.Load(), cueStarts(sess))
	}
}

func TestEmitProactiveArrivalCue_ConcurrentInFlightDefersWithoutConsuming(t *testing.T) {
	sess, _, _ := newProactiveCueSession(t)
	st := NewProactiveCueState()
	inRevalidate, release := make(chan struct{}), make(chan struct{})
	done := make(chan ProactiveCueOutcome, 1)
	go func() {
		got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "a", func(context.Context) error {
			close(inRevalidate)
			<-release
			return nil
		})
		done <- got
	}()
	<-inRevalidate
	if got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "b", okRevalidate); got != ProactiveCueDeferred {
		t.Fatalf("concurrent outcome=%v, want deferred", got)
	}
	close(release)
	if got := <-done; got != ProactiveCueEmitted {
		t.Fatalf("owner outcome=%v", got)
	}
	// "b" was not consumed; it now coalesces into the emitted cue.
	if got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "b", okRevalidate); got != ProactiveCueCoalesced {
		t.Fatalf("retry outcome=%v, want coalesced", got)
	}
}

func TestEmitProactiveArrivalCue_FailedEmissionDoesNotOpenWindow(t *testing.T) {
	sess, _, _ := newProactiveCueSession(t)
	st := NewProactiveCueState()
	if got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "a",
		func(context.Context) error { return errors.New("no") }); got != ProactiveCueRejected {
		t.Fatalf("outcome=%v", got)
	}
	if got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "a", okRevalidate); got != ProactiveCueEmitted {
		t.Fatalf("retry outcome=%v, want emitted", got)
	}
}

func TestEmitProactiveArrivalCue_SpeechStillWorksAfterCue(t *testing.T) {
	clk := newFakeClock()
	prov := NewSimProvider()
	sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID: "vs_cue_02", CreditWindowFrames: DefaultCreditWindowFrames, IdleTimeout: 5 * time.Minute, Clock: clk.Now,
	})
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := sess.EmitProactiveArrivalCue(context.Background(), NewProactiveCueState(), "u1", okRevalidate); err != nil || got != ProactiveCueEmitted {
		t.Fatalf("cue outcome=%v err=%v", got, err)
	}
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m1", Sender: "build-red", Project: "red", Summary: "Tests passed.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	pb := lastPlaybackStart(t, sess.OutboundMessages())
	if pb.Kind != PlaybackKindReply {
		t.Fatalf("last playback kind = %q, want reply", pb.Kind)
	}
}

func TestEmitProactiveArrivalCue_StaleOrCanceledDuringRevalidate(t *testing.T) {
	cases := []struct {
		name string
		mut  func(sess *Session, cancel context.CancelFunc)
	}{
		{"epoch_changed", func(s *Session, _ context.CancelFunc) { s.mu.Lock(); s.epoch++; s.mu.Unlock() }},
		{"fence_changed", func(s *Session, _ context.CancelFunc) { s.mu.Lock(); s.outputFence++; s.mu.Unlock() }},
		{"ctx_canceled", func(_ *Session, cancel context.CancelFunc) { cancel() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, _, _ := newProactiveCueSession(t)
			st := NewProactiveCueState()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			got, _ := sess.EmitProactiveArrivalCue(ctx, st, "u1", func(context.Context) error {
				tc.mut(sess, cancel)
				return nil
			})
			if got != ProactiveCueSkipped || cueStarts(sess) != 0 || len(sess.OutboundFrames()) != 0 {
				t.Fatalf("outcome=%v starts=%d, want skipped with zero frames", got, cueStarts(sess))
			}
			// Neither the id nor the window was consumed.
			if got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "u1", okRevalidate); got != ProactiveCueEmitted {
				t.Fatalf("fresh retry outcome=%v, want emitted", got)
			}
			if cueStarts(sess) != 1 {
				t.Fatalf("cue streams = %d, want 1", cueStarts(sess))
			}
		})
	}
}

func TestEmitProactiveArrivalCue_BusyStartsDuringRevalidateDefers(t *testing.T) {
	sess, _, _ := newProactiveCueSession(t)
	st := NewProactiveCueState()
	got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "u1", func(context.Context) error {
		sess.mu.Lock()
		sess.inFlightTurnID = 1
		sess.mu.Unlock()
		return nil
	})
	if got != ProactiveCueDeferred || cueStarts(sess) != 0 {
		t.Fatalf("outcome=%v starts=%d, want deferred/0", got, cueStarts(sess))
	}
	sess.mu.Lock()
	sess.inFlightTurnID = 0
	sess.mu.Unlock()
	if got, _ := sess.EmitProactiveArrivalCue(context.Background(), st, "u1", okRevalidate); got != ProactiveCueEmitted {
		t.Fatalf("retry outcome=%v, want emitted", got)
	}
}

func TestEmitProactiveArrivalCue_TalkingDefersThenRetriesOnceOrRevoked(t *testing.T) {
	ctx := context.Background()
	t.Run("quiet_retry_emits_once", func(t *testing.T) {
		sess, _, _ := newProactiveCueSession(t)
		st := NewProactiveCueState()
		sess.mu.Lock()
		sess.talking = true
		sess.mu.Unlock()
		if got, _ := sess.EmitProactiveArrivalCue(ctx, st, "u1", okRevalidate); got != ProactiveCueDeferred {
			t.Fatalf("outcome=%v, want deferred", got)
		}
		sess.mu.Lock()
		sess.talking = false
		sess.mu.Unlock()
		if got, _ := sess.EmitProactiveArrivalCue(ctx, st, "u1", okRevalidate); got != ProactiveCueEmitted {
			t.Fatalf("retry outcome=%v, want emitted", got)
		}
		if got, _ := sess.EmitProactiveArrivalCue(ctx, st, "u1", okRevalidate); got != ProactiveCueDuplicate || cueStarts(sess) != 1 {
			t.Fatalf("second retry outcome=%v starts=%d", got, cueStarts(sess))
		}
	})
	t.Run("revoked_while_deferred", func(t *testing.T) {
		sess, _, _ := newProactiveCueSession(t)
		st := NewProactiveCueState()
		sess.mu.Lock()
		sess.activeInput = &activeInputState{}
		sess.mu.Unlock()
		if got, _ := sess.EmitProactiveArrivalCue(ctx, st, "u1", okRevalidate); got != ProactiveCueDeferred {
			t.Fatalf("outcome=%v, want deferred", got)
		}
		sess.mu.Lock()
		sess.activeInput = nil
		sess.mu.Unlock()
		got, _ := sess.EmitProactiveArrivalCue(ctx, st, "u1", func(context.Context) error { return errors.New("revoked") })
		if got != ProactiveCueRejected || cueStarts(sess) != 0 {
			t.Fatalf("outcome=%v starts=%d, want rejected/0", got, cueStarts(sess))
		}
	})
}
