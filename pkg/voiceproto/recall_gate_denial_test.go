package voiceproto

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

const (
	gateDenialAnswer = "The designer said I expect it by three."
	gateDenialQuery  = "what did the designer say about the report"
)

func countText(texts []string, want string) int {
	n := 0
	for _, t := range texts {
		if t == want {
			n++
		}
	}
	return n
}

func TestRecallGateDenial_EligibleTurnShowsAnswerAndAudioUnavailableOnce(t *testing.T) {
	r := newRecallRig(t, etaFacts(), gateDenialAnswer, true)
	gate := newGate(false)
	r.sess.SetPlaybackGate(gate.fn)
	msgs, frames := r.ask(t, gateDenialQuery)

	assertNoSendArtifacts(t, r, msgs)
	if gate.calls.Load() == 0 {
		t.Fatal("playback gate was never consulted")
	}
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("gate-denied answer emitted audio: frames=%d", len(frames))
	}
	caps := assistantCaptions(msgs)
	if countText(caps, gateDenialAnswer) != 1 || countText(caps, AudioUnavailableText) != 1 || len(caps) != 2 {
		t.Fatalf("captions = %q, want the answer once and %q once", caps, AudioUnavailableText)
	}
	if srcs := answerSources(msgs); len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
		t.Fatalf("answer.source = %+v, want one verified", srcs)
	}
	// No resend: a later drain carries nothing further.
	more, moreFrames := r.sess.DrainOutbound()
	if len(moreFrames) != 0 || hasText(assistantCaptions(more), AudioUnavailableText) || hasText(assistantCaptions(more), gateDenialAnswer) {
		t.Fatalf("denied answer was resent: %v", more)
	}
}

func TestRecallGateDenial_PositiveControlGateAllowedSpeaks(t *testing.T) {
	r := newRecallRig(t, etaFacts(), gateDenialAnswer, true)
	gate := newGate(true)
	r.sess.SetPlaybackGate(gate.fn)
	msgs, frames := r.ask(t, gateDenialQuery)

	assertNoSendArtifacts(t, r, msgs)
	if len(frames) == 0 || countPlaybackStarts(msgs) == 0 {
		t.Fatalf("allowed gate must speak: frames=%d starts=%d", len(frames), countPlaybackStarts(msgs))
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 1 || caps[0] != gateDenialAnswer || hasText(caps, AudioUnavailableText) {
		t.Fatalf("captions = %q, want only the answer", caps)
	}
}

func TestRecallGateDenial_RevokedAccessHasNoAnswerOrStatus(t *testing.T) {
	r := newRecallRig(t, etaFacts(), gateDenialAnswer, true)
	r.sess.SetPlaybackGate(newGate(false).fn)
	r.rec.setAllow(false)
	msgs, frames := r.ask(t, gateDenialQuery)

	assertNoSendArtifacts(t, r, msgs)
	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("revoked answer emitted audio: frames=%d", len(frames))
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 1 || caps[0] != RecallAccessChangedText {
		t.Fatalf("captions = %q, want only %q", caps, RecallAccessChangedText)
	}
	for _, c := range caps {
		if strings.Contains(c, "by three") || c == AudioUnavailableText {
			t.Fatalf("revoked turn leaked %q", c)
		}
	}
}

func TestRecallGateDenial_AwayStaysQuiet(t *testing.T) {
	r := newRecallRig(t, etaFacts(), gateDenialAnswer, true)
	gate := newGate(false)
	r.sess.SetPlaybackGate(gate.fn)
	r.sess.SetRecall(&awayOnRead{fakeRecaller: r.rec, away: func() {
		if err := r.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: r.epoch, Presence: PresenceAway,
		}); err != nil {
			t.Error(err)
		}
	}}, true)
	msgs, frames := r.ask(t, gateDenialQuery)

	if len(frames) != 0 || countPlaybackStarts(msgs) != 0 {
		t.Fatalf("away session emitted audio: frames=%d", len(frames))
	}
	if hasText(assistantCaptions(msgs), AudioUnavailableText) {
		t.Fatalf("captions %q: away is not 'unavailable'", assistantCaptions(msgs))
	}
}

func TestRecallGateDenial_InterruptionStaysQuiet(t *testing.T) {
	_, _ = recallSuperseded(t, func(r *recallRig) { r.sess.InterruptActivePlayback("user_interrupt") })
}

func TestRecallGateDenial_StaleTurnStaysQuiet(t *testing.T) {
	_, msgs := recallSuperseded(t, func(r *recallRig) {
		r.sess.InvalidateMemory(4, MemoryInvalidatedForgotten, nil, memory.MemorySnapshot{State: memory.StateEmpty, Version: 4})
	})
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok && strings.Contains(c.Text, "by three") {
			t.Fatalf("stale answer leaked as caption: %q", c.Text)
		}
	}
}

func TestRecallGateDenial_RecoveryScenariosShowStatusOnce(t *testing.T) {
	for _, sc := range recoveryScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			r := newRecoveryRig(t, sc.facts(), sc.answer)
			gate := newGate(false)
			r.sess.SetPlaybackGate(gate.fn)
			msgs := r.ask(t)

			r.assertNoSends(t, msgs)
			if gate.calls.Load() == 0 {
				t.Fatal("playback gate was never consulted")
			}
			if n := len(playbackStarts(msgs)); n != 0 || len(r.asked) != 0 {
				t.Fatalf("gate-denied recovery emitted audio: starts=%d frames=%d", n, len(r.asked))
			}
			caps := assistantCaptions(msgs)
			if len(caps) != 2 || caps[1] != AudioUnavailableText {
				t.Fatalf("captions = %q, want authorized text then %q once", caps, AudioUnavailableText)
			}
			if caps[0] == sc.answer || (sc.wantCaption != "" && caps[0] != sc.wantCaption) {
				t.Fatalf("authorized caption = %q", caps[0])
			}
			for _, va := range r.sess.VisibleAnswers() {
				if va.Text == AudioUnavailableText || va.PlaybackID != "" {
					t.Fatalf("status must not be an answer or played: %+v", va)
				}
			}
			if acks := r.sess.DrainReplyAcks(); len(acks) != 0 {
				t.Fatalf("reply acks = %+v, want none", acks)
			}
		})
	}
}

func TestRecallGateDenial_RecoveryInterruptionStaysQuiet(t *testing.T) {
	for _, sc := range recoveryScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			r := newRecoveryRig(t, sc.facts(), sc.answer)
			r.sess.SetPlaybackGate(newGate(true).fn)
			r.prov.transcriptFn = func(context.Context, string, string) (string, error) {
				r.sess.InterruptActivePlayback("user_interrupt")
				return "", errors.New("synthetic")
			}
			msgs := r.ask(t)
			r.assertNoSends(t, msgs)
			if n := len(playbackStarts(msgs)); n != 0 {
				t.Fatalf("playback started after interruption: %d", n)
			}
		})
	}
}

func TestRecallGateDenial_RecoveryRevokedAccessLeaksNothing(t *testing.T) {
	r := newRecoveryRig(t, etaFacts(), "Yes, the designer finished it.")
	r.sess.SetPlaybackGate(newGate(false).fn)
	r.rec.setAllow(false)
	msgs := r.ask(t)
	r.assertNoSends(t, msgs)
	caps := assistantCaptions(msgs)
	if len(caps) != 1 || caps[0] != RecallAccessChangedText {
		t.Fatalf("captions = %q, want only %q", caps, RecallAccessChangedText)
	}
}
