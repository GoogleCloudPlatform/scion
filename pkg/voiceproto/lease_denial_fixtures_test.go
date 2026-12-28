// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package voiceproto

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Lease-denial regression fixtures (Part of ptone/scion#13056, S3/S5).
//
// The playback gate (Session.SetPlaybackGate) is the audio lease check: when it
// denies, synthesizeVerifiedLocked returns errPlaybackSuperseded before the
// provider is called. These fixtures pin what the session does today on main
// for a gate denial on an otherwise eligible turn, and the invariants that must
// hold in every case: no audio, no false speech credit, no unverified send, and
// no misleading "Audio unavailable." status when audio was never eligible.
//
// Today a gate denial is indistinguishable from a genuine supersession and the
// spoken-confirm path stays silent. Target (S3, per #13056): for an otherwise
// eligible turn whose lease is denied, the session shows the truthful
// accepted-send, no-send or authorized recall caption plus "Audio unavailable."
// exactly once; a deliberate away or interruption omits that status. Assertions
// below that describe today's silent behavior are labelled "current" so the S3
// change updates exactly those lines. The session has no mute concept on main,
// so away stands in for the user-disabled-audio case.

type gateCounter struct {
	allow atomic.Bool
	calls atomic.Int32
}

func newGate(allow bool) *gateCounter {
	g := &gateCounter{}
	g.allow.Store(allow)
	return g
}

func (g *gateCounter) fn(context.Context) bool {
	g.calls.Add(1)
	return g.allow.Load()
}

func countPlaybackStarts(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		if _, ok := m.(PlaybackStartMessage); ok {
			n++
		}
	}
	return n
}

func hasText(texts []string, sub string) bool {
	for _, t := range texts {
		if strings.Contains(t, sub) {
			return true
		}
	}
	return false
}

func TestLeaseDenial_SpokenConfirm_Off_GateDeniedAcceptedSendIsNotAudioUnavailable(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOff)
	gate := newGate(false)
	h.sess.SetPlaybackGate(gate.fn)

	h.prov.push(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	h.turn()

	msgs, frames := h.sess.DrainOutbound()
	caps := assistantCaptions(msgs)

	// Invariants (current and target).
	if h.sent() != 1 {
		t.Fatalf("dispatches = %d, want exactly 1 for a verified single-turn send", h.sent())
	}
	if gate.calls.Load() == 0 {
		t.Fatal("playback gate was never consulted")
	}
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("gate-denied synthesis emitted audio: frames=%d starts=%d", len(frames), countPlaybackStarts(msgs))
	}
	if got := h.prov.synthCalls(); got != 0 {
		t.Fatalf("provider synthesized %d times after the gate denied", got)
	}
	if hasText(caps, AudioUnavailableText) {
		t.Fatalf("captions %q must not claim audio was unavailable", caps)
	}
	if c := h.sess.SpokenCounters(); c.ImmediateSends != 1 {
		t.Fatalf("counters = %+v, want one immediate send", c)
	}

	// Current (main): the provider receipt response is captioned text-only and
	// the gate-denied spoken receipt is dropped as a quiet supersession, with
	// no "Audio unavailable." status.
	// Target (S3): the truthful accepted-send caption plus "Audio unavailable."
	// once (this lease denial is not a deliberate away or interruption).
	if len(caps) != 1 || caps[0] != "Okay, I sent it." {
		t.Fatalf("current behavior changed: captions = %q (update this fixture with the S3 change)", caps)
	}
}

func TestLeaseDenial_SpokenConfirm_On_GateDeniedReadbackNeverArmsOrSends(t *testing.T) {
	h := newSpokenHarness(t, true, spoken.ModeOn)
	gate := newGate(false)
	h.sess.SetPlaybackGate(gate.fn)

	h.prov.push(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
	h.turn()

	msgs, frames := h.sess.DrainOutbound()
	caps := assistantCaptions(msgs)

	if h.sent() != 0 {
		t.Fatalf("dispatches = %d, want 0 without a spoken confirmation", h.sent())
	}
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("gate-denied readback emitted audio: frames=%d starts=%d", len(frames), countPlaybackStarts(msgs))
	}
	if h.sess.SpokenPending() {
		t.Fatal("a readback that was never heard must not leave a pending confirmation")
	}
	if hasText(caps, AudioUnavailableText) {
		t.Fatalf("captions %q must not claim audio was unavailable", caps)
	}

	// Current (main): readback is invalidated quietly as superseded, so there
	// is no caption and no send. Target (S3): zero sends, no pending request,
	// and the no-send readback limitation caption plus "Audio unavailable."
	// once.
	if len(caps) != 0 {
		t.Fatalf("current behavior changed: captions = %q (update this fixture with the S3 change)", caps)
	}

	// A valid whole-final confirmation afterwards, with the gate restored,
	// never completes a send: no readback was heard and nothing is pending.
	if gate.calls.Load() == 0 {
		t.Fatal("playback gate was never consulted for the denied readback")
	}
	if got := h.prov.synthCalls(); got != 0 {
		t.Fatalf("provider synthesized %d times after the gate denied", got)
	}
	gate.allow.Store(true)
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	if h.sent() != 0 || h.sess.SpokenPending() {
		t.Fatalf("confirmation without a heard readback: sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
	}
}

func TestLeaseDenial_SpokenConfirm_PositiveControlGateAllowsEmission(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOff)
		gate := newGate(true)
		h.sess.SetPlaybackGate(gate.fn)
		h.say(spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed"))
		if h.sent() != 1 {
			t.Fatalf("dispatches = %d, want 1", h.sent())
		}
		if gate.calls.Load() == 0 {
			t.Fatal("playback gate was never consulted")
		}
		if got := h.playOut(); got != "Okay, I sent it." {
			t.Fatalf("receipt caption = %q", got)
		}
	})
	t.Run("on", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		gate := newGate(true)
		h.sess.SetPlaybackGate(gate.fn)
		requestAndReadback(t, h)
		if gate.calls.Load() == 0 {
			t.Fatal("playback gate was never consulted")
		}
		if !h.sess.SpokenPending() {
			t.Fatal("a heard readback must leave the request pending")
		}
	})
}

func TestLeaseDenial_SpokenConfirm_AwayNeverConsultsGateOrCreditsSpeech(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOff, spoken.ModeOn} {
		t.Run(string(mode), func(t *testing.T) {
			h := newSpokenHarness(t, true, mode)
			gate := newGate(true)
			h.sess.SetPlaybackGate(gate.fn)
			// input.start marks the user present, so the user goes away while
			// the turn is being planned, before any synthesis is attempted.
			plan := spokenSendPlan(sayTellScout, true, "scout", "atlas", "the build passed")
			h.say(func() ProviderPlan {
				if err := h.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: h.epoch, Presence: PresenceAway,
				}); err != nil {
					t.Error(err)
				}
				return plan()
			})
			msgs, frames := h.sess.DrainOutbound()
			if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
				t.Fatalf("away session emitted audio: frames=%d", len(frames))
			}
			if gate.calls.Load() != 0 {
				t.Fatalf("gate consulted %d times for an ineligible (away) turn", gate.calls.Load())
			}
			caps := assistantCaptions(msgs)
			if mode == spoken.ModeOff {
				if hasText(caps, AudioUnavailableText) {
					t.Fatalf("captions %q must not claim audio was unavailable", caps)
				}
				return
			}
			if h.sent() != 0 || h.sess.SpokenPending() {
				t.Fatalf("away readback armed or sent: sent=%d pending=%v", h.sent(), h.sess.SpokenPending())
			}
			// Current (main), known defect: S3 removes the suffix; update this
			// line. A deliberate away must show the no-send limitation without
			// "Audio unavailable.".
			if want := SpokenReadbackUnavailableText + " " + SpokenAudioUnavailableCaption; len(caps) != 1 || caps[0] != want {
				t.Fatalf("current behavior changed: captions = %q, want [%q]", caps, want)
			}
		})
	}
}

func TestLeaseDenial_Recall_GateDeniedVerifiedAnswerIsSilentNotUnavailable(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	gate := newGate(false)
	r.sess.SetPlaybackGate(gate.fn)
	msgs, frames := r.ask(t, "what did the designer say about the report")

	assertNoSendArtifacts(t, r, msgs)
	if gate.calls.Load() == 0 {
		t.Fatal("playback gate was never consulted")
	}
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("gate-denied answer emitted audio: frames=%d", len(frames))
	}
	if hasText(assistantCaptions(msgs), AudioUnavailableText) {
		t.Fatalf("captions %q: a gate denial is not a provider failure", assistantCaptions(msgs))
	}
	// The verified answer still cites its source and is shown as text.
	if srcs := answerSources(msgs); len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
		t.Fatalf("answer.source = %+v, want one verified", srcs)
	}
	if got := assistantCaptions(msgs); len(got) != 1 || got[0] != "The designer said I expect it by three." {
		t.Fatalf("captions = %q, want the verified answer once", got)
	}
}

func TestLeaseDenial_Recall_PositiveControlGateAllowsEmission(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	gate := newGate(true)
	r.sess.SetPlaybackGate(gate.fn)
	msgs, frames := r.ask(t, "what did the designer say about the report")

	assertNoSendArtifacts(t, r, msgs)
	if gate.calls.Load() == 0 {
		t.Fatal("playback gate was never consulted")
	}
	if len(frames) == 0 {
		t.Fatal("eligible turn with an allowing gate must speak the answer")
	}
	if got := assistantCaptions(msgs); len(got) != 1 || got[0] != "The designer said I expect it by three." {
		t.Fatalf("captions = %q", got)
	}
}

func TestLeaseDenial_Recall_GateDeniedWithRevokedAccessLeaksNothing(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	gate := newGate(false)
	r.sess.SetPlaybackGate(gate.fn)
	r.rec.setAllow(false)
	msgs, frames := r.ask(t, "what did the designer say about the report")

	assertNoSendArtifacts(t, r, msgs)
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("revoked answer emitted audio: frames=%d", len(frames))
	}
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceAccessChanged || len(srcs[0].Sources) != 0 {
		t.Fatalf("answer.source = %+v, want access_changed without sources", srcs)
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 1 || caps[0] != RecallAccessChangedText {
		t.Fatalf("captions = %q, want only %q", caps, RecallAccessChangedText)
	}
	for _, m := range msgs {
		if raw, err := MarshalMessage(m); err == nil {
			for _, leak := range []string{"by three", "msg-9"} {
				if strings.Contains(string(raw), leak) {
					t.Fatalf("revoked detail %q leaked in %s", leak, raw)
				}
			}
		}
	}
}

// awayOnRead runs a hook in the middle of a Hub read.
type awayOnRead struct {
	*fakeRecaller
	away func()
}

func (a *awayOnRead) Read(ctx context.Context, q recall.Query) (recall.Facts, error) {
	a.away()
	return a.fakeRecaller.Read(ctx, q)
}

func TestLeaseDenial_Recall_AwayNeverConsultsGateOrClaimsAudioUnavailable(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	gate := newGate(true)
	r.sess.SetPlaybackGate(gate.fn)
	// input.start marks the user present, so the user goes away during the
	// Hub read, before any synthesis is attempted.
	r.sess.SetRecall(&awayOnRead{fakeRecaller: r.rec, away: func() {
		if err := r.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: r.epoch, Presence: PresenceAway,
		}); err != nil {
			t.Error(err)
		}
	}}, true)
	msgs, frames := r.ask(t, "what did the designer say about the report")

	assertNoSendArtifacts(t, r, msgs)
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("away session emitted audio: frames=%d", len(frames))
	}
	if gate.calls.Load() != 0 {
		t.Fatalf("gate consulted %d times for an ineligible turn", gate.calls.Load())
	}
	if hasText(assistantCaptions(msgs), AudioUnavailableText) {
		t.Fatalf("captions %q: ineligible audio is not 'unavailable'", assistantCaptions(msgs))
	}
}

func TestLeaseDenial_Recall_GenuineSupersessionDuringSynthesisStaysQuiet(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	gate := newGate(true)
	r.sess.SetPlaybackGate(gate.fn)
	// The user goes away while synthesis is in flight (s.mu is released).
	r.prov.onSynth = func() {
		_ = r.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: r.epoch, Presence: PresenceAway,
		})
	}
	msgs, frames := r.ask(t, "what did the designer say about the report")

	assertNoSendArtifacts(t, r, msgs)
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("superseded synthesis emitted audio: frames=%d", len(frames))
	}
	if hasText(assistantCaptions(msgs), AudioUnavailableText) {
		t.Fatalf("captions %q: supersession is not a provider failure", assistantCaptions(msgs))
	}
}

// recallSuperseded runs the recall rig twice: first with an allowing gate and
// no disturbance (control: the answer is spoken), then with the disturbance
// installed during synthesis. The disturbed run must stay quiet: no audio, no
// "Audio unavailable.", no sends.
func recallSuperseded(t *testing.T, disturb func(r *recallRig)) (*recallRig, []Message) {
	t.Helper()
	const answer = "The designer said I expect it by three."
	ctl := newRecallRig(t, etaFacts(), answer, true)
	ctl.sess.SetPlaybackGate(newGate(true).fn)
	cmsgs, cframes := ctl.ask(t, "what did the designer say about the report")
	assertNoSendArtifacts(t, ctl, cmsgs)
	if len(cframes) == 0 {
		t.Fatal("control: eligible turn with an allowing gate must speak the answer")
	}

	r := newRecallRig(t, etaFacts(), answer, true)
	gate := newGate(true)
	r.sess.SetPlaybackGate(gate.fn)
	r.prov.onSynth = func() { disturb(r) }
	msgs, frames := r.ask(t, "what did the designer say about the report")
	if gate.calls.Load() == 0 {
		t.Fatal("playback gate was never consulted")
	}
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("superseded synthesis emitted audio: frames=%d", len(frames))
	}
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("recall sent %d DMs, want 0", n)
	}
	if hasText(assistantCaptions(msgs), AudioUnavailableText) {
		t.Fatalf("captions %q: supersession is not a provider failure", assistantCaptions(msgs))
	}
	return r, msgs
}

func TestLeaseDenial_Recall_InterruptionDuringSynthesisStaysQuiet(t *testing.T) {
	_, _ = recallSuperseded(t, func(r *recallRig) { r.sess.InterruptActivePlayback("user_interrupt") })
}

func TestLeaseDenial_Recall_StaleGenerationDuringSynthesisStaysQuiet(t *testing.T) {
	// A memory invalidation mid-synthesis makes the in-flight turn stale
	// (stale_recall_synthesis): nothing from the old answer is shown or spoken.
	r, msgs := recallSuperseded(t, func(r *recallRig) {
		r.sess.InvalidateMemory(4, MemoryInvalidatedForgotten, nil, memory.MemorySnapshot{State: memory.StateEmpty, Version: 4})
	})
	stale := false
	for _, ev := range r.sess.Timeline() {
		if ev.Kind == TimelineStaleRejected && ev.Detail == "stale_recall_synthesis" {
			stale = true
		}
	}
	if !stale {
		t.Fatal("expected a stale_recall_synthesis timeline event")
	}
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok && strings.Contains(c.Text, "by three") {
			t.Fatalf("stale answer leaked as caption: %q", c.Text)
		}
	}
}
