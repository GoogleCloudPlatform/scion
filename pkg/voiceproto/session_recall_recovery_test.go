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
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// recoveryRig drives one recall turn through a provider whose transcript
// verification behavior the test controls. All data is synthetic.
type recoveryRig struct {
	sess      *Session
	rec       *fakeRecaller
	prov      *offerTestProvider
	disp      *SimDispatcher
	asked     []AudioFrame
	askedMsgs []Message
	epoch     uint64
	n         int
}

// recoveryModelTranscript is a sentinel the scripted model reports as its own
// audio transcript; it must never reach debug records of local playback.
const recoveryModelTranscript = "SENTINEL model transcript"

func newRecoveryRig(t *testing.T, facts recall.Facts, answer string, caps ...string) *recoveryRig {
	t.Helper()
	sim := NewSimProvider()
	sim.RegisterReadRoute("what did the designer say", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: answer, FrameCount: 4, RawProviderTranscript: recoveryModelTranscript}, nil
		},
	})
	prov := &offerTestProvider{SimProvider: sim}
	disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_recovery_0001", FeedCorrelation: true})
	rec := &fakeRecaller{facts: facts, allow: true}
	sess.SetRecall(rec, true)
	sess.SetRecallTuning(0, time.Hour, 0)
	sess.SetDebugTranscriptAllowed(true)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		Capabilities: caps,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	return &recoveryRig{sess: sess, rec: rec, prov: prov, disp: disp, epoch: ready.Epoch}
}

func (r *recoveryRig) ask(t *testing.T) []Message {
	t.Helper()
	rr := &recallRig{sess: r.sess, rec: r.rec, epoch: r.epoch, n: r.n}
	msgs, frames := rr.ask(t, "what did the designer say")
	r.n = rr.n
	r.asked, r.askedMsgs = frames, msgs
	return msgs
}

func (r *recoveryRig) assertNoSends(t *testing.T, msgs []Message) {
	t.Helper()
	assertNoSendArtifacts(t, &recallRig{disp: r.disp}, msgs)
}

func (r *recoveryRig) setPresence(t *testing.T, p PresenceState) {
	t.Helper()
	if err := r.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: r.epoch, Presence: p,
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *recoveryRig) ack(t *testing.T, pb PlaybackStartMessage, status PlaybackAckStatus, seq int64) {
	t.Helper()
	if err := r.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: r.epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: seq, Status: status,
	}); err != nil {
		t.Fatalf("ack %s: %v", status, err)
	}
}

// playOut delivers every frame of pb, acknowledging progress so the credit
// window advances, then acknowledges completion of the final frame.
func (r *recoveryRig) playOut(t *testing.T, pb PlaybackStartMessage) {
	t.Helper()
	last := int64(-1)
	ended := false
	for _, m := range r.askedMsgs {
		if e, ok := m.(PlaybackEndMessage); ok && e.PlaybackID == pb.PlaybackID {
			ended = true
		}
	}
	for _, f := range r.asked {
		if f.StreamID == pb.StreamID && int64(f.Sequence) > last {
			last = int64(f.Sequence)
		}
	}
	for range 400 {
		msgs, frames := r.sess.DrainOutbound()
		for _, f := range frames {
			if f.StreamID == pb.StreamID && int64(f.Sequence) > last {
				last = int64(f.Sequence)
			}
		}
		for _, m := range msgs {
			if e, ok := m.(PlaybackEndMessage); ok && e.PlaybackID == pb.PlaybackID {
				ended = true
			}
		}
		if ended {
			break
		}
		if last >= 0 {
			r.ack(t, pb, PlaybackAckProgress, last)
		}
	}
	if !ended || last != int64(pb.TotalFrames-1) {
		t.Fatalf("stream not fully delivered: ended=%v last=%d total=%d", ended, last, pb.TotalFrames)
	}
	r.ack(t, pb, PlaybackAckCompleted, last)
}

func playbackStarts(msgs []Message) (out []PlaybackStartMessage) {
	for _, m := range msgs {
		if ps, ok := m.(PlaybackStartMessage); ok {
			out = append(out, ps)
		}
	}
	return
}

func ambiguousFacts() recall.Facts {
	return recall.Facts{
		Status: recall.StatusAmbiguous,
		AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
		Candidates: []recall.Candidate{
			{Agent: "designer", Project: "alpha"},
			{Agent: "builder", Project: "beta"},
		},
	}
}

func needsTargetFacts() recall.Facts {
	return recall.Facts{Status: recall.StatusNeedsTarget, AsOf: time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC)}
}

type recoveryScenario struct {
	name   string
	facts  func() recall.Facts
	answer string
	kind   recallRecoveryKind
	// wantCaption is the authorized caption text (empty: any non-empty).
	wantCaption string
}

func recoveryScenarios() []recoveryScenario {
	return []recoveryScenario{
		{"ambiguous", ambiguousFacts, "Sure.", recallRecoveryClarify, "Which one do you mean: designer in alpha or builder in beta?"},
		{"needs_target", needsTargetFacts, "Sure.", recallRecoveryClarify, RecallNeedsTargetText},
		{"unverified_reply", etaFacts, "Yes, the designer finished it.", recallRecoveryUnverified, ""},
	}
}

// recoveryModes are the provider synthesis behaviors the Hub must survive.
// Verified provider audio of the Hub wording is spoken; anything else falls
// to caption-only with "Audio unavailable.", never to bundled speech or the model's audio.
func recoveryModes() []struct {
	name            string
	configure       func(p *offerTestProvider)
	wantUnavailable bool
} {
	return []struct {
		name            string
		configure       func(p *offerTestProvider)
		wantUnavailable bool
	}{
		{"verified_synthesis", func(*offerTestProvider) {}, false},
		{"synthesis_error", func(p *offerTestProvider) {
			p.transcriptFn = func(context.Context, string, string) (string, error) {
				return "", errors.New("synthetic synthesis failure")
			}
		}, true},
		{"transcript_mismatch", func(p *offerTestProvider) {
			p.transcriptFn = func(context.Context, string, string) (string, error) { return "Something unrelated.", nil }
		}, true},
		{"empty_transcript", func(p *offerTestProvider) {
			p.transcriptFn = func(context.Context, string, string) (string, error) { return "", nil }
		}, true},
	}
}

func TestRecallRecovery_SpeaksAndCompletesWithoutHearingOriginal(t *testing.T) {
	for _, sc := range recoveryScenarios() {
		for _, mode := range recoveryModes() {
			t.Run(sc.name+"/"+mode.name, func(t *testing.T) {
				r := newRecoveryRig(t, sc.facts(), sc.answer)
				mode.configure(r.prov)
				msgs := r.ask(t)

				if n := len(r.rec.facts.Facts); n > 0 && r.rec.accessCalls == 0 {
					t.Fatal("cited sources must be rechecked before speaking")
				}
				r.assertNoSends(t, msgs)
				starts := playbackStarts(msgs)
				caps := assistantCaptions(msgs)
				for _, c := range caps {
					if c == sc.answer {
						t.Fatal("model prose must never be shown or spoken")
					}
				}
				if mode.wantUnavailable {
					// No selected provider could speak it: no audio at all, the
					// authorized text plus one display-only status.
					if len(starts) != 0 {
						t.Fatalf("playback starts = %d, want 0 (no bundled or local speech)", len(starts))
					}
					if len(caps) != 2 || caps[1] != AudioUnavailableText {
						t.Fatalf("captions = %q, want authorized text then %q", caps, AudioUnavailableText)
					}
					if sc.wantCaption != "" && caps[0] != sc.wantCaption {
						t.Fatalf("authorized caption = %q, want %q", caps[0], sc.wantCaption)
					}
					for _, va := range r.sess.VisibleAnswers() {
						if va.Text == AudioUnavailableText || va.PlaybackID != "" || va.Delivery != VisibleDeliveryEmittedCaptionOnly {
							t.Fatalf("status must not be an answer or played: %+v", va)
						}
					}
					if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
						t.Fatalf("reply acks = %+v, want none", acks)
					}
					if n := len(r.disp.SentDMs()); n != 0 {
						t.Fatalf("sent %d DMs, want 0", n)
					}
					return
				}
				if len(starts) != 1 {
					t.Fatalf("playback starts = %d, want exactly 1 (caption-only is the bug)", len(starts))
				}
				pb := starts[0]
				if pb.TotalFrames != 4 {
					t.Fatalf("total frames = %d, want verified Hub wording (4)", pb.TotalFrames)
				}
				if len(caps) != 1 {
					t.Fatalf("captions = %q, want 1", caps)
				}
				if sc.wantCaption != "" && caps[0] != sc.wantCaption {
					t.Fatalf("authorized caption = %q, want %q", caps[0], sc.wantCaption)
				}
				va := r.sess.VisibleAnswers()
				if len(va) != 1 || va[0].Delivery != VisibleDeliveryEmittedCaptionOnly || va[0].PlaybackID != pb.PlaybackID {
					t.Fatalf("before ack visible = %+v", va)
				}
				r.playOut(t, pb)
				got := r.sess.VisibleAnswers()
				if len(got) != 1 || got[0].Delivery != VisibleDeliveryPlaybackCompleted {
					t.Fatalf("after completion visible = %+v", got)
				}
				// A clarification never marks the original heard.
				if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
					t.Fatalf("reply acks = %+v, want none", acks)
				}
				if n := len(r.disp.SentDMs()); n != 0 {
					t.Fatalf("sent %d DMs, want 0", n)
				}
			})
		}
	}
}

func TestRecallRecovery_InterruptionIsNotCompletion(t *testing.T) {
	r := newRecoveryRig(t, ambiguousFacts(), "Sure.")
	msgs := r.ask(t)
	starts := playbackStarts(msgs)
	if len(starts) != 1 {
		t.Fatalf("playback starts = %d", len(starts))
	}
	r.ack(t, starts[0], PlaybackAckProgress, 0)
	r.ack(t, starts[0], PlaybackAckInterrupted, 0)
	got := r.sess.VisibleAnswers()
	if len(got) != 1 || got[0].Delivery != VisibleDeliveryInterrupted {
		t.Fatalf("visible = %+v, want one interrupted playback", got)
	}
	if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("reply acks = %+v", acks)
	}
	// No late duplicate of the recovery line after the interruption.
	r.sess.DrainOutbound()
	if again := playbackStarts(drainMessages(r.sess)); len(again) != 0 {
		t.Fatalf("late replay after interruption: %d starts", len(again))
	}
}

// A nonverbal cue is never a spoken answer. A real cue stream is issued and
// completed while the recovery answer is caption-only: the answer stays
// caption-only, no reply is acknowledged as heard, and nothing is sent. A
// verified spoken answer in the same rig does count, so the denial is specific.
func TestRecallRecovery_NonverbalCueNeverCountsAsCompletedSpeech(t *testing.T) {
	for _, sc := range recoveryScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			r := newRecoveryRig(t, sc.facts(), sc.answer)
			r.prov.transcriptFn = func(context.Context, string, string) (string, error) { return "", errors.New("synthetic") }
			msgs := r.ask(t)
			if n := len(playbackStarts(msgs)); n != 0 {
				t.Fatalf("playback starts = %d, want 0", n)
			}
			r.sess.mu.Lock()
			err := r.sess.emitCueFramesLocked("cue_ref", speechUnavailableCueFrames(r.sess.audioFormat))
			r.sess.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			cues := cueStreams(r.sess)
			if len(cues) != 1 || cues[0].start.Kind != PlaybackKindCue || len(cues[0].frames) == 0 {
				t.Fatalf("cue streams = %+v, want one real cue with frames", cues)
			}
			cs := cues[0]
			last := int64(cs.start.TotalFrames - 1)
			r.ack(t, cs.start, PlaybackAckProgress, 0)
			r.ack(t, cs.start, PlaybackAckCompleted, last)

			va := r.sess.VisibleAnswers()
			if len(va) == 0 {
				t.Fatal("no recovery answer recorded")
			}
			for _, a := range va {
				if a.Delivery != VisibleDeliveryEmittedCaptionOnly || a.PlaybackID != "" || a.Text == AudioUnavailableText {
					t.Fatalf("cue completion changed an answer: %+v", a)
				}
			}
			if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
				t.Fatalf("reply acks = %+v, want none", acks)
			}
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs, want 0", n)
			}
			// Only the cue produced audio frames, and they are all cue frames.
			for _, f := range r.sess.OutboundFrames() {
				if f.Flags&FrameFlagCue == 0 {
					t.Fatalf("non-cue audio frame sent: %+v", f)
				}
			}
		})
	}

	t.Run("verified_speech_does_count", func(t *testing.T) {
		r := newRecoveryRig(t, ambiguousFacts(), "Sure.")
		msgs := r.ask(t)
		starts := playbackStarts(msgs)
		if len(starts) != 1 || starts[0].Kind == PlaybackKindCue {
			t.Fatalf("starts = %+v, want one spoken playback", starts)
		}
		r.playOut(t, starts[0])
		va := r.sess.VisibleAnswers()
		if len(va) != 1 || va[0].Delivery != VisibleDeliveryPlaybackCompleted {
			t.Fatalf("verified speech visible = %+v, want completed", va)
		}
	})
}

func drainMessages(s *Session) []Message {
	msgs, _ := s.DrainOutbound()
	return msgs
}

func TestRecallRecovery_AwayDuringSynthesisStaysQuietAndCaptionOnly(t *testing.T) {
	for _, sc := range recoveryScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			r := newRecoveryRig(t, sc.facts(), sc.answer)
			// The user goes away (muted or left) while the provider is
			// synthesizing: no audio, no local line, no sends.
			r.prov.transcriptFn = func(context.Context, string, string) (string, error) {
				r.setPresence(t, PresenceAway)
				return "", errors.New("synthetic")
			}
			msgs := r.ask(t)
			if n := len(playbackStarts(msgs)); n != 0 {
				t.Fatalf("playback started after the user left: %d", n)
			}
			r.assertNoSends(t, msgs)
			for _, va := range r.sess.VisibleAnswers() {
				if va.Delivery != VisibleDeliveryEmittedCaptionOnly || va.PlaybackID != "" {
					t.Fatalf("caption-only turn recorded as %+v", va)
				}
			}
			if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
				t.Fatalf("reply acks = %+v", acks)
			}
		})
	}
}

func TestRecallRecovery_AwayDuringPlaybackIsNotCompletion(t *testing.T) {
	r := newRecoveryRig(t, ambiguousFacts(), "Sure.")
	msgs := r.ask(t)
	starts := playbackStarts(msgs)
	if len(starts) != 1 {
		t.Fatalf("playback starts = %d", len(starts))
	}
	r.ack(t, starts[0], PlaybackAckProgress, 0)
	r.setPresence(t, PresenceAway)
	for _, va := range r.sess.VisibleAnswers() {
		if va.Delivery == VisibleDeliveryPlaybackCompleted {
			t.Fatalf("away mid-playback recorded as completed: %+v", va)
		}
	}
	if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("reply acks = %+v", acks)
	}
}

func TestRecallRecovery_RevokedAccessIsNeutralAndSilent(t *testing.T) {
	r := newRecoveryRig(t, etaFacts(), "Yes, the designer finished it.")
	r.rec.setAllow(false)
	msgs := r.ask(t)
	if n := len(playbackStarts(msgs)); n != 0 {
		t.Fatalf("revoked source produced %d playback starts", n)
	}
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceAccessChanged || len(srcs[0].Sources) != 0 {
		t.Fatalf("answer.source = %+v", srcs)
	}
	if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != RecallAccessChangedText {
		t.Fatalf("captions = %q", caps)
	}
	r.assertNoSends(t, msgs)
}

func TestRecallRecovery_VerifiedAnswerAndInboxUnchanged(t *testing.T) {
	r := newRecoveryRig(t, etaFacts(), "The designer said I expect it by three. Want me to check with them?")
	msgs := r.ask(t)
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
		t.Fatalf("answer.source = %+v", srcs)
	}
	if len(playbackStarts(msgs)) != 1 {
		t.Fatal("verified answer must still play once")
	}
}

func TestRecallRecoveryFor(t *testing.T) {
	cases := []struct {
		name  string
		out   recallOutcome
		facts recall.Facts
		want  recallRecoveryKind
	}{
		{"verified speaks already", recallOutcome{state: AnswerSourceVerified, speak: true}, recall.Facts{}, recallRecoveryNone},
		{"unverified", recallOutcome{state: AnswerSourceUnverifiedFallback}, recall.Facts{}, recallRecoveryUnverified},
		{"inbox unverified untouched", recallOutcome{state: AnswerSourceUnverifiedFallback, inbox: &recall.InboxSummary{}}, recall.Facts{}, recallRecoveryNone},
		{"ambiguous", recallOutcome{state: AnswerSourceUnavailable}, recall.Facts{Status: recall.StatusAmbiguous}, recallRecoveryClarify},
		{"needs target", recallOutcome{state: AnswerSourceAmbiguous}, recall.Facts{Status: recall.StatusNeedsTarget}, recallRecoveryClarify},
		{"exact multi-source", recallOutcome{state: AnswerSourceUnavailable, fallbackReason: recall.FallbackReasonAmbiguousSource}, recall.Facts{Status: recall.StatusOK}, recallRecoveryClarify},
		{"empty", recallOutcome{state: AnswerSourceUnavailable}, recall.Facts{Status: recall.StatusEmpty}, recallRecoveryNone},
		{"access changed", recallOutcome{state: AnswerSourceAccessChanged}, recall.Facts{Status: recall.StatusAmbiguous}, recallRecoveryNone},
		{"timeout", recallOutcome{state: AnswerSourceLookupTimeout}, recall.Facts{Status: recall.StatusTimeout}, recallRecoveryNone},
	}
	for _, c := range cases {
		if got := recallRecoveryFor(c.out, c.facts); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// With no speech, the debug record carries neither the model transcript nor the
// display-only status as speech text.
func TestRecallRecovery_UnavailableDebugRecordHasNoSpeechText(t *testing.T) {
	r := newRecoveryRig(t, ambiguousFacts(), "Sure.", CapabilityDebugTranscriptV1)
	sink := newRecordingDebugSink()
	r.sess.SetDebugTranscriptSink(sink, nil)
	r.prov.transcriptFn = func(context.Context, string, string) (string, error) { return "", errors.New("synthetic") }
	msgs := r.ask(t)
	if len(playbackStarts(msgs)) != 0 {
		t.Fatal("no speech source was available, but playback started")
	}
	events := sink.snapshot()
	if len(events) == 0 {
		t.Fatal("no debug record for the caption-only turn")
	}
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), recoveryModelTranscript) || strings.Contains(string(raw), AudioUnavailableText) {
			t.Fatalf("debug record carries model transcript or status text: %s", raw)
		}
	}
}

// failVerifiedSynthesis makes the selected provider fail every synthesis of
// the verified answer. The hook runs inside the provider call, before the
// failure is returned, so a test can change session state mid-synthesis. The
// debug sink makes the session synthesize with transcript capture, which is
// the call path the hook intercepts.
func failVerifiedSynthesis(r *recoveryRig, during func()) *recordingDebugSink {
	sink := newRecordingDebugSink()
	r.sess.SetDebugTranscriptSink(sink, nil)
	r.prov.transcriptFn = func(context.Context, string, string) (string, error) {
		if during != nil {
			during()
		}
		return "", errors.New("synthetic synthesis failure")
	}
	return sink
}

const verifiedAnswerText = "The designer said I expect it by three. Want me to check with them?"

func TestRecallRecovery_VerifiedAnswerSynthesisFailureShowsStatusOnce(t *testing.T) {
	r := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
	sink := failVerifiedSynthesis(r, nil)
	msgs := r.ask(t)

	if srcs := answerSources(msgs); len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
		t.Fatalf("answer.source = %+v, want one verified", srcs)
	}
	if n := len(playbackStarts(msgs)); n != 0 {
		t.Fatalf("playback starts = %d, want 0", n)
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 2 || caps[0] == AudioUnavailableText || caps[1] != AudioUnavailableText {
		t.Fatalf("captions = %q, want the authorized answer then one %q", caps, AudioUnavailableText)
	}
	for _, va := range r.sess.VisibleAnswers() {
		if va.Text == AudioUnavailableText || va.PlaybackID != "" || va.Delivery != VisibleDeliveryEmittedCaptionOnly {
			t.Fatalf("status must not be an answer or played: %+v", va)
		}
	}
	if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("reply acks = %+v, want none (zero speech credit)", acks)
	}
	r.assertNoSends(t, msgs)
	events := sink.snapshot()
	if len(events) == 0 {
		t.Fatal("no debug record for the caption-only turn")
	}
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), AudioUnavailableText) {
			t.Fatalf("debug record carries the display-only status: %s", raw)
		}
	}
}

func TestRecallRecovery_VerifiedAnswerSynthesisFailureNeverShowsMisleadingStatus(t *testing.T) {
	assertQuiet := func(t *testing.T, r *recoveryRig, msgs []Message) {
		t.Helper()
		for _, c := range assistantCaptions(msgs) {
			if c == AudioUnavailableText {
				t.Fatalf("misleading %q emitted", AudioUnavailableText)
			}
		}
		for _, pb := range playbackStarts(msgs) {
			if pb.Kind != PlaybackKindCue {
				t.Fatalf("spoken playback started: %+v", pb)
			}
		}
		if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("reply acks = %+v", acks)
		}
		r.assertNoSends(t, msgs)
	}
	t.Run("mute_or_away_during_synthesis", func(t *testing.T) {
		r := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
		failVerifiedSynthesis(r, func() { r.setPresence(t, PresenceAway) })
		assertQuiet(t, r, r.ask(t))
	})
	t.Run("user_speaks_during_synthesis", func(t *testing.T) {
		r := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
		failVerifiedSynthesis(r, func() {
			if err := r.sess.HandleInputStart(InputStartMessage{
				V: ProtocolVersion, Type: TypeInputStart, Epoch: r.epoch, UtteranceID: "utt_barge_in",
				StreamID: 99, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
			}, "req_barge_in", ""); err != nil {
				t.Error(err)
			}
		})
		assertQuiet(t, r, r.ask(t))
	})
	t.Run("away_after_failed_synthesis_before_emit", func(t *testing.T) {
		// Pins the canEmitAudioLocked gate on the status line: the failure is
		// already recorded when the user leaves, in the source re-check window.
		r := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
		failVerifiedSynthesis(r, nil)
		r.rec.mu.Lock()
		r.rec.onAccess = func() { r.setPresence(t, PresenceAway) }
		r.rec.mu.Unlock()
		msgs := r.ask(t)
		assertQuiet(t, r, msgs)
		if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] == AudioUnavailableText {
			t.Fatalf("captions = %q, want only the authorized answer", caps)
		}
	})
	t.Run("revoked_access", func(t *testing.T) {
		r := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
		failVerifiedSynthesis(r, nil)
		r.rec.setAllow(false)
		msgs := r.ask(t)
		assertQuiet(t, r, msgs)
		if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != RecallAccessChangedText {
			t.Fatalf("captions = %q, want only %q", caps, RecallAccessChangedText)
		}
	})
}
