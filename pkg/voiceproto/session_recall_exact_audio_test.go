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

// Exact quote readback audio is released only after the provider reports a
// transcript of the synthesized audio that passes speech.VerifyExactTranscript
// against the authorized wording. Missing, unchecked, mismatched or
// relaxed-only transcripts keep the authorized caption with an
// "Audio unavailable." status and release no frames or playback.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

const exactAudioLead = "The build-red agent said "

const exactAudioUnverifiedReason = "recall_exact_transcript_unverified"

// exactTranscriptProvider is an explicit transcript-capable test double: it
// reports the transcript the test scripts for every synthesis. It never
// derives the transcript from the text it is asked to speak.
type exactTranscriptProvider struct {
	*SimProvider
	mu         sync.Mutex
	transcript string
	withTrCall int
	plainCall  int
	onSynth    func()
}

func (p *exactTranscriptProvider) hook() {
	p.mu.Lock()
	h := p.onSynth
	p.onSynth = nil
	p.mu.Unlock()
	if h != nil {
		h()
	}
}

func (p *exactTranscriptProvider) SynthesizeSpeech(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, error) {
	p.mu.Lock()
	p.plainCall++
	p.mu.Unlock()
	p.hook()
	return p.SimProvider.SynthesizeSpeech(ctx, refID, text, f, n)
}

func (p *exactTranscriptProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, string, error) {
	p.mu.Lock()
	p.withTrCall++
	tr := p.transcript
	p.mu.Unlock()
	p.hook()
	frames, err := p.SimProvider.SynthesizeSpeech(ctx, refID, text, f, n)
	return frames, tr, err
}

// noTranscriptProvider has no TranscriptSynthesizer, so no transcript can be
// checked.
type noTranscriptProvider struct {
	*SimProvider
}

type exactAudioResult struct {
	state       AnswerSourceState
	captions    []string
	frames      int
	starts      int
	wire        []string
	withTrCalls int
	plainCalls  int
	timeline    []TimelineEvent
	diagnostics string
}

func (r exactAudioResult) wireContains(sub string) bool {
	for _, raw := range r.wire {
		if strings.Contains(raw, sub) {
			return true
		}
	}
	return false
}

func (r exactAudioResult) hasTimelineDetail(detail string) bool {
	for _, ev := range r.timeline {
		if ev.Detail == detail {
			return true
		}
	}
	return false
}

func (r exactAudioResult) timelineContains(sub string) bool {
	for _, ev := range r.timeline {
		if strings.Contains(ev.Detail, sub) || strings.Contains(ev.MessageID, sub) {
			return true
		}
	}
	return false
}

type exactAudioTurn struct {
	utterance string
	exact     bool
	answer    string
}

func explicitExactTurn(quote string) exactAudioTurn {
	return exactAudioTurn{utterance: "What did build-red say exactly?", exact: true, answer: exactAudioLead + quote}
}

func runExactAudioTurn(t *testing.T, quote string, turn exactAudioTurn, prov Provider, sim *SimProvider, setup func(s *Session, rec *s5TestRecaller, epoch uint64)) exactAudioResult {
	t.Helper()
	rec := &s5TestRecaller{
		defaultList: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
			RecordedAt: time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC),
			QuotedText: quote, Verified: true,
			MessageID: "msg-exact-audio-1", AgentID: "agent-red",
		}},
		revoked: map[string]bool{}, revokedAtCB: map[string]bool{},
	}
	route := strings.ToLower(strings.TrimSuffix(turn.utterance, "?"))
	sim.RegisterReadRoute(route, ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 1, Exact: turn.exact}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			// Real adapters report the read answer's provider transcript as
			// the spoken text.
			return SpokenResponse{Text: turn.answer, RawProviderTranscript: turn.answer, FrameCount: 3}, nil
		},
	})
	s := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_exact_audio", FeedCorrelation: true})
	s.SetRecall(rec, true)
	s.SetRecallTuning(time.Second, time.Minute, 20)
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	s.DrainOutbound()
	if setup != nil {
		setup(s, rec, ready.Epoch)
	}
	utt, req := "u_exact_audio_1", "r_exact_audio_1"
	if err := s.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: utt, StreamID: 41, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, req, turn.utterance); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	_ = s.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: utt, StreamID: 41, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	})
	msgs, frames := s.DrainOutbound()
	var r exactAudioResult
	r.frames = len(frames)
	for _, m := range msgs {
		switch v := m.(type) {
		case AnswerSourceMessage:
			r.state = v.State
		case CaptionUpdateMessage:
			if v.Speaker == CaptionSpeakerAssistant {
				r.captions = append(r.captions, v.Text)
			}
		case PlaybackStartMessage:
			r.starts++
		}
		raw, err := MarshalMessage(m)
		if err != nil {
			t.Fatalf("MarshalMessage(%T): %v", m, err)
		}
		r.wire = append(r.wire, string(raw))
	}
	r.timeline = s.Timeline()
	diag, err := json.Marshal(s.CatalogDiagnostics())
	if err != nil {
		t.Fatalf("marshal diagnostics: %v", err)
	}
	r.diagnostics = string(diag)
	if tp, ok := prov.(*exactTranscriptProvider); ok {
		tp.mu.Lock()
		r.withTrCalls, r.plainCalls = tp.withTrCall, tp.plainCall
		tp.mu.Unlock()
	}
	return r
}

// requireWithheld asserts the authorized caption plus an audio-unavailable
// status, zero frames and playback, and no transcript or quote content in the
// timeline or diagnostics.
func requireWithheld(t *testing.T, r exactAudioResult, approved, transcript string) {
	t.Helper()
	if r.state != AnswerSourceVerified {
		t.Fatalf("exact text must still validate: state=%s", r.state)
	}
	if r.frames != 0 || r.starts != 0 {
		t.Fatalf("audio released: frames=%d playback.start=%d", r.frames, r.starts)
	}
	want := []string{approved, AudioUnavailableText}
	if len(r.captions) != len(want) || r.captions[0] != want[0] || r.captions[1] != want[1] {
		t.Fatalf("captions = %q, want %q", r.captions, want)
	}
	if !r.hasTimelineDetail(exactAudioUnverifiedReason) {
		t.Fatalf("timeline lacks %q", exactAudioUnverifiedReason)
	}
	for _, content := range []string{approved, transcript} {
		if strings.TrimSpace(content) == "" {
			continue
		}
		if r.timelineContains(content) {
			t.Fatalf("timeline carries content %q", content)
		}
		if strings.Contains(r.diagnostics, content) {
			t.Fatalf("diagnostics carry content %q", content)
		}
	}
	if transcript != "" && transcript != approved && r.wireContains(transcript) {
		t.Fatalf("unverified transcript reached the wire: %q", transcript)
	}
}

// Expected outcomes are spec literals: release only when the transcript is an
// exact match under VerifyExactTranscript (which folds case, whitespace,
// spoken numbers and the spoken "percent", but not meridiem spellings).
func TestExactRecallAudio_TranscriptGate(t *testing.T) {
	cases := []struct {
		name, quote, trQuote string
		wantRelease          bool
	}{
		{"verbatim_3pm", "Deploy finished at 3pm.", "Deploy finished at 3pm.", true},
		{"spoken_digit_5_vs_five", "Ship 5 builds.", "Ship five builds.", true},
		{"percent_75_vs_75_percent", "Coverage is 75%.", "Coverage is 75 percent.", true},
		{"relaxed_only_3pm_vs_three_p_m", "Deploy finished at 3pm.", "Deploy finished at three p m.", false},
		{"relaxed_only_3pm_vs_3_PM", "Deploy finished at 3pm.", "Deploy finished at 3 PM.", false},
		{"mismatch_decimal_2_5_vs_two_point_five", "Use version 2.5 now.", "Use version two point five now.", false},
		{"mismatch_clock_3_00pm_vs_three_pm", "Meet at 3:00pm.", "Meet at three pm.", false},
		{"mismatch_altered_digit", "Ship 5 builds.", "Ship 6 builds.", false},
		{"mismatch_altered_sign", "It is -5 degrees.", "It is 5 degrees.", false},
		{"mismatch_altered_word", "Deploy finished at 3pm.", "Deploy failed at 3pm.", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sim := NewSimProvider()
			transcript := exactAudioLead + c.trQuote
			prov := &exactTranscriptProvider{SimProvider: sim, transcript: transcript}
			r := runExactAudioTurn(t, c.quote, explicitExactTurn(c.quote), prov, sim, nil)
			approved := exactAudioLead + c.quote
			if r.withTrCalls != 1 || r.plainCalls != 0 {
				t.Fatalf("exact readback must request a transcript: transcript calls=%d plain calls=%d", r.withTrCalls, r.plainCalls)
			}
			if !c.wantRelease {
				requireWithheld(t, r, approved, transcript)
				return
			}
			if r.state != AnswerSourceVerified || r.frames == 0 || r.starts != 1 {
				t.Fatalf("exact-verified quote withheld: state=%s frames=%d starts=%d", r.state, r.frames, r.starts)
			}
			if len(r.captions) == 0 || r.captions[0] != approved {
				t.Fatalf("captions = %q, want first %q", r.captions, approved)
			}
			for _, c := range r.captions {
				if c == AudioUnavailableText {
					t.Fatalf("released audio also showed %q", AudioUnavailableText)
				}
			}
			if r.hasTimelineDetail(exactAudioUnverifiedReason) {
				t.Fatalf("released audio recorded %q", exactAudioUnverifiedReason)
			}
		})
	}
}

func TestExactRecallAudio_MissingAndUncheckedTranscriptWithheld(t *testing.T) {
	const quote = "Deploy finished at 3pm."
	approved := exactAudioLead + quote
	t.Run("empty_transcript", func(t *testing.T) {
		sim := NewSimProvider()
		prov := &exactTranscriptProvider{SimProvider: sim, transcript: ""}
		r := runExactAudioTurn(t, quote, explicitExactTurn(quote), prov, sim, nil)
		if r.withTrCalls != 1 {
			t.Fatalf("transcript calls = %d, want 1", r.withTrCalls)
		}
		requireWithheld(t, r, approved, "")
	})
	t.Run("provider_without_transcript_capability", func(t *testing.T) {
		sim := NewSimProvider()
		r := runExactAudioTurn(t, quote, explicitExactTurn(quote), &noTranscriptProvider{SimProvider: sim}, sim, nil)
		requireWithheld(t, r, approved, "")
	})
}

// The simulator provider reports no transcript, so exact readback over it is
// caption-only while non-exact recall answers keep their audio.
func TestExactRecallAudio_SimProviderRegression(t *testing.T) {
	const quote = "Deploy finished at 3pm."
	t.Run("exact_is_caption_only", func(t *testing.T) {
		sim := NewSimProvider()
		r := runExactAudioTurn(t, quote, explicitExactTurn(quote), sim, sim, nil)
		requireWithheld(t, r, exactAudioLead+quote, "")
	})
	t.Run("non_exact_keeps_audio", func(t *testing.T) {
		sim := NewSimProvider()
		turn := exactAudioTurn{utterance: "What did build-red say?", answer: exactAudioLead + quote}
		r := runExactAudioTurn(t, quote, turn, sim, sim, nil)
		if r.state != AnswerSourceVerified || r.frames == 0 || r.starts != 1 {
			t.Fatalf("non-exact recall audio changed: state=%s frames=%d starts=%d captions=%q", r.state, r.frames, r.starts, r.captions)
		}
		if r.hasTimelineDetail(exactAudioUnverifiedReason) {
			t.Fatalf("non-exact turn recorded %q", exactAudioUnverifiedReason)
		}
	})
}

func TestExactRecallAudio_RevocationOverridesQuoteAndStatus(t *testing.T) {
	const quote = "Deploy finished at 3pm."
	for _, c := range []struct{ name, transcript string }{
		{"verified_transcript", exactAudioLead + quote},
		{"mismatched_transcript", exactAudioLead + "Deploy finished at 3 PM."},
	} {
		t.Run(c.name, func(t *testing.T) {
			sim := NewSimProvider()
			prov := &exactTranscriptProvider{SimProvider: sim, transcript: c.transcript}
			r := runExactAudioTurn(t, quote, explicitExactTurn(quote), prov, sim, func(_ *Session, rec *s5TestRecaller, _ uint64) {
				prov.onSynth = func() { rec.revokedAtCB["agent-red"] = true }
			})
			if r.withTrCalls != 1 {
				t.Fatalf("revocation hook did not run inside exact synthesis: transcript calls=%d", r.withTrCalls)
			}
			if r.state != AnswerSourceAccessChanged || r.frames != 0 || r.starts != 0 {
				t.Fatalf("revoked exact: state=%s frames=%d starts=%d", r.state, r.frames, r.starts)
			}
			if len(r.captions) != 1 || r.captions[0] != RecallAccessChangedText {
				t.Fatalf("captions = %q, want only %q", r.captions, RecallAccessChangedText)
			}
			if r.wireContains(quote) {
				t.Fatal("revoked quote reached the wire")
			}
		})
	}
}

func TestExactRecallAudio_StopAndReconnectDuringSynthesis(t *testing.T) {
	const quote = "Deploy finished at 3pm."
	t.Run("stop", func(t *testing.T) {
		sim := NewSimProvider()
		prov := &exactTranscriptProvider{SimProvider: sim, transcript: exactAudioLead + quote}
		r := runExactAudioTurn(t, quote, explicitExactTurn(quote), prov, sim, func(s *Session, _ *s5TestRecaller, epoch uint64) {
			prov.onSynth = func() {
				s.mu.Lock()
				gen := s.generation
				s.mu.Unlock()
				if gen < 1 {
					gen = 1
				}
				if err := s.HandleSessionCancel(SessionCancelMessage{V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch, Generation: gen, Reason: "user_stop"}); err != nil {
					t.Errorf("cancel: %v", err)
				}
			}
		})
		if r.withTrCalls != 1 {
			t.Fatalf("stop hook did not run inside exact synthesis: transcript calls=%d", r.withTrCalls)
		}
		if r.frames != 0 || r.starts != 0 {
			t.Fatalf("stop during exact synthesis released frames=%d starts=%d", r.frames, r.starts)
		}
	})
	t.Run("reconnect", func(t *testing.T) {
		sim := NewSimProvider()
		prov := &exactTranscriptProvider{SimProvider: sim, transcript: exactAudioLead + quote}
		r := runExactAudioTurn(t, quote, explicitExactTurn(quote), prov, sim, func(s *Session, _ *s5TestRecaller, _ uint64) {
			prov.onSynth = func() {
				if _, err := s.HandleHello(context.Background(), SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
				}); err != nil {
					t.Errorf("re-hello: %v", err)
				}
			}
		})
		if r.withTrCalls != 1 {
			t.Fatalf("reconnect hook did not run inside exact synthesis: transcript calls=%d", r.withTrCalls)
		}
		if r.frames != 0 || r.starts != 0 {
			t.Fatalf("reconnect during exact synthesis released frames=%d starts=%d", r.frames, r.starts)
		}
	})
}

// With opt-in debug capture on, a revocation during exact synthesis records
// only the generic access-changed wording and a skipped provider transcript:
// neither the synthesis transcript nor the read answer's raw provider
// transcript reaches the debug record, whether the synthesis transcript
// matched or not. Without a revocation the authorized transcript is recorded.
func TestExactRecallAudio_RevocationKeepsQuoteOutOfDebugCapture(t *testing.T) {
	const quote = "Deploy finished at 3pm."
	approved := exactAudioLead + quote
	for _, c := range []struct {
		name, transcript string
		revoke           bool
	}{
		{"revoked_matching_transcript", approved, true},
		{"revoked_mismatched_transcript", exactAudioLead + "Deploy finished at 3 PM.", true},
		{"authorized_control", approved, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			sim := NewSimProvider()
			prov := &exactTranscriptProvider{SimProvider: sim, transcript: c.transcript}
			sink := newRecordingDebugSink()
			r := runExactAudioTurn(t, quote, explicitExactTurn(quote), prov, sim, func(s *Session, rec *s5TestRecaller, _ uint64) {
				s.SetDebugTranscriptSink(sink, nil)
				if c.revoke {
					prov.onSynth = func() { rec.revokedAtCB["agent-red"] = true }
				}
			})
			sink.mu.Lock()
			events := append([]TurnCaptureEvent(nil), sink.events...)
			sink.mu.Unlock()
			var recallEvents []TurnCaptureEvent
			for _, ev := range events {
				if ev.EntryKind == DebugEntryRecallTurn {
					recallEvents = append(recallEvents, ev)
				}
			}
			if len(recallEvents) != 1 {
				t.Fatalf("recall debug events = %d, want 1 (capture must be active)", len(recallEvents))
			}
			ev := recallEvents[0]
			if !c.revoke {
				if r.state != AnswerSourceVerified || r.frames == 0 {
					t.Fatalf("authorized control: state=%s frames=%d", r.state, r.frames)
				}
				if tx := ev.ProviderOutputTranscript.TaggedText.Text; tx == nil || *tx != approved {
					t.Fatalf("authorized control provider transcript = %v, want %q", tx, approved)
				}
				return
			}
			if r.state != AnswerSourceAccessChanged || r.frames != 0 || r.starts != 0 {
				t.Fatalf("revoked exact: state=%s frames=%d starts=%d", r.state, r.frames, r.starts)
			}
			if tx := ev.IntendedSpeech.Text; tx == nil || *tx != RecallAccessChangedText {
				t.Fatalf("intended speech = %v, want %q", tx, RecallAccessChangedText)
			}
			if st := ev.ProviderOutputTranscript.TaggedText.Status; st != TaggedStatusSkipped || ev.ProviderOutputTranscript.TaggedText.Text != nil {
				t.Fatalf("provider transcript field = %+v, want skipped with no text", ev.ProviderOutputTranscript.TaggedText)
			}
			for _, e := range events {
				raw, err := json.Marshal(e)
				if err != nil {
					t.Fatalf("marshal debug event: %v", err)
				}
				for _, content := range []string{quote, "3 PM"} {
					if strings.Contains(string(raw), content) {
						t.Fatalf("debug event carries revoked content %q: %s", content, raw)
					}
				}
			}
		})
	}
}
