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
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Session-level turn-budget exhaustion wiring, all synthetic and offline. The
// budget error is the one a host limiter returns, wrapped the way a real
// adapter may wrap it.

func budgetErr() error { return fmt.Errorf("limiter: %w", ErrTurnBudgetExhausted) }

func capTexts(msgs []Message) (texts []string, playbackIDs []string) {
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok && c.Speaker == CaptionSpeakerAssistant {
			texts = append(texts, c.Text)
			if c.PlaybackID != "" {
				playbackIDs = append(playbackIDs, c.PlaybackID)
			}
		}
	}
	return
}

func sessionErrors(msgs []Message) (out []SessionErrorMessage) {
	for _, m := range msgs {
		if e, ok := m.(SessionErrorMessage); ok {
			out = append(out, e)
		}
	}
	return
}

func eqStrings(a, b []string) bool {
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

// assertBudgetQuiet checks no audio, playback, playback ID or session.error.
func assertBudgetQuiet(t *testing.T, msgs []Message, frames []AudioFrame) {
	t.Helper()
	if len(frames) != 0 {
		t.Fatalf("frames = %d, want 0", len(frames))
	}
	for _, m := range msgs {
		if _, ok := m.(PlaybackStartMessage); ok {
			t.Fatalf("playback started: %+v", m)
		}
	}
	if _, ids := capTexts(msgs); len(ids) != 0 {
		t.Fatalf("captions carry playback IDs %v, want none", ids)
	}
	if errs := sessionErrors(msgs); len(errs) != 0 {
		t.Fatalf("session errors = %+v, want none", errs)
	}
}

// --- recall synthesis refusal and access recheck ---

func budgetRefuseSynthesis(r *recoveryRig) {
	failVerifiedSynthesis(r, nil)
	r.prov.transcriptFn = func(context.Context, string, string) (string, error) { return "", budgetErr() }
}

func TestBudgetWiring_RecallSynthesisRefusalShowsNoticeAnswerStatus(t *testing.T) {
	// Differential oracle for the authorized answer caption: a generic failure.
	base := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
	failVerifiedSynthesis(base, nil)
	baseCaps, _ := capTexts(base.ask(t))
	if len(baseCaps) != 2 || baseCaps[1] != AudioUnavailableText {
		t.Fatalf("baseline captions = %q", baseCaps)
	}
	answer := baseCaps[0]

	r := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
	budgetRefuseSynthesis(r)
	msgs, frames := r.sess.DrainOutbound() // clear
	_ = msgs
	_ = frames
	got := r.ask(t)
	caps, _ := capTexts(got)
	if !eqStrings(caps, []string{BudgetSpeechRefusedText, answer, AudioUnavailableText}) {
		t.Fatalf("captions = %q, want notice, %q, status", caps, answer)
	}
	assertBudgetQuiet(t, got, nil)
	if srcs := answerSources(got); len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
		t.Fatalf("answer.source = %+v, want one verified", srcs)
	}
	for _, va := range r.sess.VisibleAnswers() {
		if va.Text == AudioUnavailableText || va.Text == BudgetSpeechRefusedText || va.PlaybackID != "" || va.Delivery != VisibleDeliveryEmittedCaptionOnly {
			t.Fatalf("notice/status must not be an answer or played: %+v", va)
		}
	}
	if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("reply acks = %+v, want none", acks)
	}
	r.assertNoSends(t, got)
}

// errAccessRecaller fails every access recheck.
type errAccessRecaller struct{ *fakeRecaller }

func (errAccessRecaller) CheckAccess(context.Context, []recall.Fact) (bool, error) {
	return false, errors.New("synthetic access check failure")
}

func TestBudgetWiring_RecallRefusalThenAccessChangedShowsOnlyAccessChanged(t *testing.T) {
	for _, mode := range []string{"revoked", "recheck_error"} {
		t.Run(mode, func(t *testing.T) {
			r := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
			budgetRefuseSynthesis(r)
			if mode == "revoked" {
				r.rec.setAllow(false)
			} else {
				r.sess.SetRecall(errAccessRecaller{r.rec}, true)
			}
			msgs := r.ask(t)
			caps, _ := capTexts(msgs)
			if !eqStrings(caps, []string{RecallAccessChangedText}) {
				t.Fatalf("captions = %q, want only %q (no answer, notice or status)", caps, RecallAccessChangedText)
			}
			assertBudgetQuiet(t, msgs, nil)
			r.assertNoSends(t, msgs)
		})
	}
}

// --- budget-gated provider rigs ---

// budgetHookProvider is a deterministic provider whose plan and synthesis
// calls can run a hook after input admission and then report exhaustion.
type budgetHookProvider struct {
	*SimProvider
	planHook  func() error
	synthHook func() error
	plans     atomic.Int32
	synths    atomic.Int32
}

func (p *budgetHookProvider) PlanUtterance(ctx context.Context, r UtteranceRequest) (ProviderPlan, error) {
	p.plans.Add(1)
	if p.planHook != nil {
		if err := p.planHook(); err != nil {
			return ProviderPlan{}, err
		}
	}
	return p.SimProvider.PlanUtterance(ctx, r)
}

func (p *budgetHookProvider) SynthesizeSpeech(ctx context.Context, ref, text string, f AudioFormat, n int) ([][]byte, error) {
	p.synths.Add(1)
	if p.synthHook != nil {
		if err := p.synthHook(); err != nil {
			return nil, err
		}
	}
	return p.SimProvider.SynthesizeSpeech(ctx, ref, text, f, n)
}

func (p *budgetHookProvider) SynthesizeSpeechWithTranscript(ctx context.Context, ref, text string, f AudioFormat, n int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, ref, text, f, n)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

type hookRig struct {
	sess  *Session
	prov  *budgetHookProvider
	disp  *SimDispatcher
	epoch uint64
}

func newHookRig(t *testing.T) *hookRig {
	t.Helper()
	prov := &budgetHookProvider{SimProvider: NewSimProvider()}
	disp := NewSimDispatcher(nil)
	sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_budget_hook"})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	return &hookRig{sess: sess, prov: prov, disp: disp, epoch: ready.Epoch}
}

// turn commits one typed utterance, tolerating a handled stage error.
func (r *hookRig) turn(t *testing.T, id, words string, stream uint32) ([]Message, []AudioFrame) {
	t.Helper()
	if err := r.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: r.epoch, UtteranceID: id, StreamID: stream,
		Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+id, words); err != nil {
		t.Fatal(err)
	}
	if err := r.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: r.epoch, UtteranceID: id, StreamID: stream,
		Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		var se *ProviderStageError
		if !errors.As(err, &se) {
			t.Fatalf("HandleInputEnd: %v", err)
		}
	}
	return r.sess.DrainOutbound()
}

func (r *hookRig) away(t *testing.T) {
	t.Helper()
	if err := r.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: r.epoch, Presence: PresenceAway,
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *hookRig) interrupt(t *testing.T) {
	t.Helper()
	if err := r.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: r.epoch, UtteranceID: "utt_interrupt", StreamID: 99,
		Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_interrupt", ""); err != nil {
		t.Error(err)
	}
}

// Sanity: without a hook the rig produces the plain spoken answer, so the
// suppression cases below are not vacuous.
func TestBudgetWiring_HookRigBaselineSpeaks(t *testing.T) {
	r := newHookRig(t)
	msgs, frames := r.turn(t, "u1", "hello there", 1)
	if len(frames) == 0 {
		t.Fatalf("baseline produced no audio: %v", msgs)
	}
}

func TestBudgetWiring_DeliberateSuppressionShowsNoStatus(t *testing.T) {
	type tc struct {
		name  string
		setup func(t *testing.T, r *hookRig)
		// wantCaps are the exact assistant captions expected.
		wantCaps func(t *testing.T, caps []string)
	}
	noStatus := func(t *testing.T, caps []string) {
		t.Helper()
		for _, c := range caps {
			if c == AudioUnavailableText {
				t.Fatalf("suppressed turn showed %q: %q", c, caps)
			}
		}
	}
	for _, c := range []tc{
		{"planning_away", func(t *testing.T, r *hookRig) {
			r.prov.planHook = func() error { r.away(t); return budgetErr() }
		}, noStatus},
		// The user starts speaking: the turn is still current, so the notice is
		// shown as text only, never with the status.
		{"planning_interrupted", func(t *testing.T, r *hookRig) {
			r.prov.planHook = func() error { r.interrupt(t); return budgetErr() }
		}, noStatus},
		// The session disconnects: the turn is stale and emits nothing.
		{"planning_stale", func(t *testing.T, r *hookRig) {
			r.prov.planHook = func() error { r.sess.Disconnect(); return budgetErr() }
		}, func(t *testing.T, caps []string) {
			t.Helper()
			if len(caps) != 0 {
				t.Fatalf("stale planning refusal emitted %q", caps)
			}
		}},
		{"synthesis_away", func(t *testing.T, r *hookRig) {
			r.prov.synthHook = func() error { r.away(t); return budgetErr() }
		}, func(t *testing.T, caps []string) {
			t.Helper()
			noStatus(t, caps)
			for _, c := range caps {
				if c == BudgetSpeechRefusedText {
					t.Fatalf("superseded synthesis showed the budget notice: %q", caps)
				}
			}
		}},
		{"synthesis_interrupted", func(t *testing.T, r *hookRig) {
			r.prov.synthHook = func() error { r.interrupt(t); return budgetErr() }
		}, func(t *testing.T, caps []string) {
			t.Helper()
			noStatus(t, caps)
			for _, c := range caps {
				if c == BudgetSpeechRefusedText {
					t.Fatalf("superseded synthesis showed the budget notice: %q", caps)
				}
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newHookRig(t)
			c.setup(t, r)
			msgs, frames := r.turn(t, "u1", "hello there", 1)
			caps, _ := capTexts(msgs)
			c.wantCaps(t, caps)
			assertBudgetQuiet(t, msgs, frames)
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs", n)
			}
		})
	}
}

// --- planning refusal invalidates armed state ---

// gatedSpoken fails planning with budget exhaustion while exhausted is set.
type gatedSpoken struct {
	*scriptedSpokenProvider
	exhausted atomic.Bool
}

func (g *gatedSpoken) PlanUtterance(ctx context.Context, r UtteranceRequest) (ProviderPlan, error) {
	if g.exhausted.Load() {
		return ProviderPlan{}, budgetErr()
	}
	return g.scriptedSpokenProvider.PlanUtterance(ctx, r)
}

func (g *gatedSpoken) HasVerifiedSpeechInput() bool {
	return g.scriptedSpokenProvider.HasVerifiedSpeechInput()
}

func TestBudgetWiring_PlanningRefusalInvalidatesPendingSpokenConfirmation(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	// A prior accepted receipt must survive the refused turn.
	requestAndReadback(t, h)
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 1 {
		t.Fatalf("prior send = %d, want 1", h.sent())
	}
	h.lastCaption()

	// Arm a second request and finish its readback.
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if !h.sess.SpokenPending() || h.sent() != 1 {
		t.Fatalf("second request: pending=%v sent=%d", h.sess.SpokenPending(), h.sent())
	}
	h.playOut()
	h.afterEchoGuard()
	gate := &gatedSpoken{scriptedSpokenProvider: h.prov}
	h.sess.mu.Lock()
	h.sess.provider = gate
	h.sess.mu.Unlock()

	h.sess.DrainOutbound()
	gate.exhausted.Store(true)
	h.utt++
	h.turnTolerant(uint32(h.utt))
	msgs, frames := h.sess.DrainOutbound()
	caps, _ := capTexts(msgs)
	if len(caps) == 0 || caps[0] != BudgetPlanningRefusedText {
		t.Fatalf("captions = %q, want the planning notice first", caps)
	}
	assertBudgetQuiet(t, msgs, frames)
	if h.sess.SpokenPending() {
		t.Fatal("pending spoken confirmation survived the refused planning turn")
	}

	// After refill a stale "send it" has no effect.
	gate.exhausted.Store(false)
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 1 {
		t.Fatalf("dispatches = %d after stale confirmation, want still 1", h.sent())
	}
	if h.sess.SpokenPending() {
		t.Fatal("stale confirmation revived a pending request")
	}
	h.lastCaption()

	// A new complete request follows normal policy.
	h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	if !h.sess.SpokenPending() || h.sent() != 1 {
		t.Fatalf("fresh request: pending=%v sent=%d, want pending and 1 sent", h.sess.SpokenPending(), h.sent())
	}
}

// turnTolerant is turnWith for a turn whose planning is expected to be
// refused (a handled stage error).
func (h *spokenHarness) turnTolerant(streamID uint32) {
	h.t.Helper()
	id := fmt.Sprintf("utt_budget_%d", streamID)
	if err := h.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: h.epoch, UtteranceID: id, StreamID: streamID,
		Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
	}, "req_"+id, ""); err != nil {
		h.t.Fatal(err)
	}
	h.clk.Advance(300 * time.Millisecond)
	err := h.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: h.epoch, UtteranceID: id, StreamID: streamID,
		Disposition: InputDispositionCommit, Reason: InputEndStop,
	})
	var se *ProviderStageError
	if !errors.As(err, &se) || !se.Handled || se.Stage != ErrorStagePlanning || !errors.Is(err, ErrTurnBudgetExhausted) {
		h.t.Fatalf("HandleInputEnd = %v, want handled planning budget refusal", err)
	}
}

// gatedOffer fails planning while exhausted is set.
type gatedOffer struct {
	*verifiedSpeechProvider
	exhausted atomic.Bool
}

func (g *gatedOffer) PlanUtterance(ctx context.Context, r UtteranceRequest) (ProviderPlan, error) {
	if g.exhausted.Load() {
		return ProviderPlan{}, budgetErr()
	}
	return g.verifiedSpeechProvider.PlanUtterance(ctx, r)
}

func TestBudgetWiring_PlanningRefusalInvalidatesAgentOffer(t *testing.T) {
	r := newOfferRig(t, []ProviderPlan{{}, offerDirectAnswer}, nil, nil)
	r.wantLine(r.say("What is the weather?"), NoDispatchUnsupportedText)
	if r.sess.agentOffer == nil {
		t.Fatal("offer not armed")
	}
	gate := &gatedOffer{verifiedSpeechProvider: r.sess.provider.(*verifiedSpeechProvider)}
	r.sess.mu.Lock()
	r.sess.provider = gate
	r.sess.mu.Unlock()

	gate.exhausted.Store(true)
	hr := &hookRig{sess: r.sess, disp: r.disp, epoch: r.epoch}
	msgs, frames := hr.turn(t, "u_refused", "yes", 50)
	caps, _ := capTexts(msgs)
	if len(caps) == 0 || caps[0] != BudgetPlanningRefusedText {
		t.Fatalf("captions = %q, want the planning notice first", caps)
	}
	assertBudgetQuiet(t, msgs, frames)
	if r.sess.agentOffer != nil {
		t.Fatal("agent offer survived the refused planning turn")
	}

	// After refill, "yes" is an ordinary turn: the old offer is not answered.
	gate.exhausted.Store(false)
	o := r.say("yes")
	for _, c := range o.captions {
		if c.Text == NoDispatchOfferAskText {
			t.Fatalf("stale offer answered after refill: %q", c.Text)
		}
	}
	r.wantZeroSends()
}
