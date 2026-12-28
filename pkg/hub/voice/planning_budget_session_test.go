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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// Session-level planning-budget baseline for the per-user provider turn
// limiter. A real voiceproto.Session runs over rateLimitedProvider wrapping the
// deterministic SimProvider, with a hand-advanced fake clock and a tiny budget
// (production limits are untouched). Nothing sleeps, calls a live provider, or
// sends.
//
// Exhaustion is shown as fixed captions plus one display-only "Audio
// unavailable." status: no audio, playback, bundled speech, generic
// session.error, offer, retry or send (ptone/scion#13032).

// budgetHelloAnswer is the SimProvider direct answer to "hello there".
const budgetHelloAnswer = "I can’t check that from here."

type budgetProbeProvider struct {
	*voiceproto.SimProvider
	plans, synths int
}

func (p *budgetProbeProvider) PlanUtterance(ctx context.Context, r voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	p.plans++
	return p.SimProvider.PlanUtterance(ctx, r)
}

func (p *budgetProbeProvider) SynthesizeSpeech(ctx context.Context, ref, text string, f voiceproto.AudioFormat, n int) ([][]byte, error) {
	p.synths++
	return p.SimProvider.SynthesizeSpeech(ctx, ref, text, f, n)
}

func (p *budgetProbeProvider) SynthesizeSpeechWithTranscript(ctx context.Context, ref, text string, f voiceproto.AudioFormat, n int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, ref, text, f, n)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

type budgetRig struct {
	clk   *limiterFakeClock
	inner *budgetProbeProvider
	rl    *rateLimitedProvider
	disp  *voiceproto.SimDispatcher
	sess  *voiceproto.Session
	epoch uint64
}

// newBudgetRig builds a session whose user has the given burst and the
// production refill rate (one token per 3 seconds).
func newBudgetRig(t *testing.T, burst float64) *budgetRig {
	t.Helper()
	clk := newLimiterClock()
	reg := NewSessionRegistry(Config{
		MaxProviderTurnsPerMinute:  20,
		MaxProviderTurnsBurst:      burst,
		MaxConcurrentProviderTurns: 2,
		Clock:                      clk.Now,
	})
	inner := &budgetProbeProvider{SimProvider: voiceproto.NewSimProvider()}
	rl := &rateLimitedProvider{inner: inner, registry: reg, userID: "budget-user"}
	disp := voiceproto.NewSimDispatcher(nil)
	sess := voiceproto.NewSession(rl, disp, voiceproto.SessionConfig{SessionID: "vs_budget", Clock: clk.Now})
	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	return &budgetRig{clk: clk, inner: inner, rl: rl, disp: disp, sess: sess, epoch: ready.Epoch}
}

type budgetObserved struct {
	err      error
	errs     []voiceproto.SessionErrorMessage
	captions []string // assistant caption texts, in order
	capIDs   []string // PlaybackID of each assistant caption, same order
	starts   int
	frames   int
}

// turn commits one utterance and reports what the client observed.
func (r *budgetRig) turn(t *testing.T, id, transcript string) budgetObserved {
	t.Helper()
	if err := r.sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: r.epoch,
		UtteranceID: id, StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	}, "req_"+id, transcript); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	var o budgetObserved
	o.err = r.sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: r.epoch,
		UtteranceID: id, StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	msgs, frames := r.sess.DrainOutbound()
	o.frames = len(frames)
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.SessionErrorMessage:
			o.errs = append(o.errs, v)
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				o.captions = append(o.captions, v.Text)
				o.capIDs = append(o.capIDs, v.PlaybackID)
			}
		case voiceproto.PlaybackStartMessage:
			o.starts++
		}
	}
	return o
}

// assertCaptions checks the exact assistant captions and that no generic
// session.error, audio or playback was produced.
func (o budgetObserved) assertCaptions(t *testing.T, want ...string) {
	t.Helper()
	if !equalStrings(o.captions, want) {
		t.Fatalf("assistant captions = %q, want %q", o.captions, want)
	}
	for i, id := range o.capIDs {
		if id != "" {
			t.Fatalf("caption %q carries playback ID %q, want none", o.captions[i], id)
		}
	}
	if len(o.errs) != 0 {
		t.Fatalf("session errors = %+v, want none (no duplicate generic alert)", o.errs)
	}
	if o.frames != 0 || o.starts != 0 {
		t.Fatalf("frames=%d playbacks=%d, want no audio and no playback ID", o.frames, o.starts)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (r *budgetRig) assertNoSends(t *testing.T) {
	t.Helper()
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("sent %d DMs, want 0", n)
	}
}

// Burst 1: the plan takes the only token, so synthesis of the reply is the
// call that is refused. The answer text stays caption-only.
func TestPlanningBudget_SynthesisExhaustionShowsNoticeAnswerAndStatus(t *testing.T) {
	r := newBudgetRig(t, 1)
	o := r.turn(t, "u1", "hello there")
	if !errors.Is(o.err, errProviderTurnRateLimited) {
		t.Fatalf("turn error = %v, want errProviderTurnRateLimited", o.err)
	}
	var pse *voiceproto.ProviderStageError
	if !errors.As(o.err, &pse) || pse.Stage != voiceproto.ErrorStageSpeechSynthesis || !pse.Handled {
		t.Fatalf("turn error = %#v, want handled speech_synthesis stage error", o.err)
	}
	if r.inner.plans != 1 || r.inner.synths != 0 {
		t.Fatalf("upstream plans=%d synths=%d, want 1 and 0", r.inner.plans, r.inner.synths)
	}
	o.assertCaptions(t, voiceproto.BudgetSpeechRefusedText, budgetHelloAnswer, voiceproto.AudioUnavailableText)
	r.assertNoSends(t)
}

// Burst 1 already spent elsewhere: the planning step is refused before the
// upstream provider is reached.
func TestPlanningBudget_PlanningExhaustionShowsNoticeAndStatusOnly(t *testing.T) {
	r := newBudgetRig(t, 1)
	if err := limiterPlan(&rateLimitedProvider{inner: &countingProvider{}, registry: r.rl.registry, userID: r.rl.userID}); err != nil {
		t.Fatalf("drain: %v", err)
	}
	o := r.turn(t, "u1", "hello there")
	if !errors.Is(o.err, errProviderTurnRateLimited) {
		t.Fatalf("turn error = %v, want errProviderTurnRateLimited", o.err)
	}
	var pse *voiceproto.ProviderStageError
	if !errors.As(o.err, &pse) || pse.Stage != voiceproto.ErrorStagePlanning || !pse.Handled {
		t.Fatalf("turn error = %#v, want handled planning stage error", o.err)
	}
	if r.inner.plans != 0 || r.inner.synths != 0 {
		t.Fatalf("upstream plans=%d synths=%d, want 0 and 0", r.inner.plans, r.inner.synths)
	}
	o.assertCaptions(t, voiceproto.BudgetPlanningRefusedText, voiceproto.AudioUnavailableText)
	r.assertNoSends(t)
}

// No automatic retry: an exhausted turn does not consume further budget or
// call the provider even after the clock passes the refill boundary without a
// new user turn.
func TestPlanningBudget_ExhaustedTurnIsNotRetriedAutomatically(t *testing.T) {
	r := newBudgetRig(t, 1)
	r.turn(t, "u1", "hello there")
	plans, synths := r.inner.plans, r.inner.synths
	r.clk.Advance(30 * time.Second)
	msgs, frames := r.sess.DrainOutbound()
	if len(msgs) != 0 || len(frames) != 0 {
		t.Fatalf("unrequested output after refill: msgs=%d frames=%d", len(msgs), len(frames))
	}
	if r.inner.plans != plans || r.inner.synths != synths {
		t.Fatalf("provider called after refill without a new turn: plans %d->%d synths %d->%d", plans, r.inner.plans, synths, r.inner.synths)
	}
	r.assertNoSends(t)
}

// Recovery: after the refill boundary, a turn with enough budget plans and
// speaks normally. Burst 2 covers one plan plus one synthesis.
func TestPlanningBudget_RecoveryAfterRefillSpeaksNormally(t *testing.T) {
	r := newBudgetRig(t, 2)
	if o := r.turn(t, "u1", "first"); o.err != nil || o.frames == 0 {
		t.Fatalf("first turn: err=%v frames=%d, want normal speech", o.err, o.frames)
	}
	// Budget is spent: the next turn is refused at planning.
	o := r.turn(t, "u2", "second")
	if !errors.Is(o.err, errProviderTurnRateLimited) {
		t.Fatalf("exhausted turn: err=%v, want refusal", o.err)
	}
	o.assertCaptions(t, voiceproto.BudgetPlanningRefusedText, voiceproto.AudioUnavailableText)
	// Two refill boundaries (6s) restore the two tokens a plan plus a
	// synthesis need.
	r.clk.Advance(6 * time.Second)
	if o := r.turn(t, "u3", "third"); o.err != nil || o.frames == 0 || len(o.errs) != 0 {
		t.Fatalf("recovered turn: err=%v frames=%d errs=%+v, want normal speech", o.err, o.frames, o.errs)
	}
	r.assertNoSends(t)
}
