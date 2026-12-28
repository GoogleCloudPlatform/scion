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
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Offline synthetic contract tests for ptone/scion#12597 D1(b) + D2:
//   - Current zero-event baseline for ordinary no-plan turns at session.go:2315
//     (kept explicit; does NOT pretend production already emits D1(b) events).
//   - Shared speech helper (synthesizeVerifiedLocked) has no debug hook.
//   - Target D1(b) status-only fixture contract and CaptureGen attribution.
//   - D2 zero-event exclusions: guarded send, agent-offer follow-up, both
//     budget refusal paths, stale/superseded turns, and capture lifecycle
//     (pre-Start, stale, revoked, expired, replaced), paired with a working
//     positive control.

// genEnforcingDebugSink is a minimal offline DebugTranscriptSink +
// DebugGenerationReporter that mirrors DebugCaptureStore's generation fence so
// Session-level CaptureGen attribution can be verified directly in voiceproto.
type genEnforcingDebugSink struct {
	mu      sync.Mutex
	active  bool
	gen     uint64
	events  []TurnCaptureEvent
	updates map[string]PlaybackStatus
}

func newGenEnforcingDebugSink(active bool, gen uint64) *genEnforcingDebugSink {
	return &genEnforcingDebugSink{
		active:  active,
		gen:     gen,
		updates: make(map[string]PlaybackStatus),
	}
}

func (s *genEnforcingDebugSink) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *genEnforcingDebugSink) CaptureGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return 0
	}
	return s.gen
}

func (s *genEnforcingDebugSink) RecordTurn(ev TurnCaptureEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || ev.CaptureGen == 0 || ev.CaptureGen != s.gen {
		return
	}
	s.events = append(s.events, ev)
}

func (s *genEnforcingDebugSink) UpdatePlaybackStatus(id string, st PlaybackStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || id == "" {
		return
	}
	s.updates[id] = st
}

func (s *genEnforcingDebugSink) setState(active bool, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = active
	s.gen = gen
}

func (s *genEnforcingDebugSink) snapshot() []TurnCaptureEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TurnCaptureEvent, len(s.events))
	copy(out, s.events)
	return out
}

// Current baseline for authorized ordinary no-plan turns at session.go:2315:
// production currently emits 0 debug events on all five spoken-unavailable
// paths (including playback gate denial) AND on the spoken happy path. A
// working positive control on the same sink proves capture is live.
func TestDebugNoDispatch_CurrentBaselineZeroEvents(t *testing.T) {
	unavailableCases := []struct {
		name      string
		prov      Provider
		denyGate  bool
		wantShown string
	}{
		{
			name:      "no_transcript",
			prov:      &fixedPlanProvider{plan: ProviderPlan{}},
			wantShown: AudioUnavailableText,
		},
		{
			name: "mismatched_ts",
			prov: &verifiedSpeechProvider{
				Provider:   &fixedPlanProvider{plan: ProviderPlan{}},
				transcript: func(string) string { return "Everything is fine." },
			},
			wantShown: AudioUnavailableText,
		},
		{
			name: "synthesis_error",
			prov: &verifiedSpeechProvider{
				Provider: &fixedPlanProvider{plan: ProviderPlan{}},
				err:      errors.New("upstream down"),
			},
			wantShown: AudioUnavailableText,
		},
		{
			name: "empty_ts",
			prov: &verifiedSpeechProvider{
				Provider:   &fixedPlanProvider{plan: ProviderPlan{}},
				transcript: func(string) string { return "" },
			},
			wantShown: AudioUnavailableText,
		},
		{
			name:      "playback_gate_denied",
			prov:      withVerifiedSpeech(&fixedPlanProvider{plan: ProviderPlan{}}),
			denyGate:  true,
			wantShown: AudioUnavailableText,
		},
	}

	for _, tc := range unavailableCases {
		t.Run("unavailable/"+tc.name, func(t *testing.T) {
			sess, _, ready := newDirectAnswersTestSessionRaw(t, tc.prov, true)
			sink := newRecordingDebugSink()
			sess.SetDebugTranscriptSink(sink, nil)
			if tc.denyGate {
				sess.SetPlaybackGate(func(context.Context) bool { return false })
			}

			commitDirectTurn(t, sess, ready.Epoch, "utt_nd_"+tc.name, "req_nd_"+tc.name, "What is the weather?")

			msgs, frames := sess.DrainOutbound()
			if len(frames) != 0 {
				t.Fatalf("emitted %d audio frames on unavailable path, want 0", len(frames))
			}
			shown := false
			for _, m := range msgs {
				if _, ok := m.(PlaybackStartMessage); ok {
					t.Fatalf("unexpected playback.start on unavailable path: %+v", m)
				}
				if c, ok := m.(CaptionUpdateMessage); ok && strings.Contains(c.Text, tc.wantShown) {
					shown = true
				}
			}
			if !shown {
				t.Fatalf("scenario did not show %q; test is vacuous", tc.wantShown)
			}
			if n := len(sink.snapshot()); n != 0 {
				t.Fatalf("current baseline recorded %d events on %s, want 0", n, tc.name)
			}
		})
	}

	t.Run("spoken_happy_path_baseline_zero_events_with_positive_control", func(t *testing.T) {
		prov := withVerifiedSpeech(&fixedPlanProvider{plan: ProviderPlan{}})
		sess, _, ready := newDirectAnswersTestSessionRaw(t, prov, true)
		sink := newRecordingDebugSink()
		sess.SetDebugTranscriptSink(sink, nil)

		commitDirectTurn(t, sess, ready.Epoch, "utt_nd_spoken", "req_nd_spoken", "What is the weather?")
		msgs, frames := sess.DrainOutbound()
		if len(frames) == 0 {
			t.Fatal("spoken no-dispatch happy path emitted 0 audio frames; test is vacuous")
		}
		var playbackID string
		var playbackGen uint64
		var sawCaption bool
		for _, m := range msgs {
			switch v := m.(type) {
			case PlaybackStartMessage:
				playbackID = v.PlaybackID
				playbackGen = v.Generation
			case CaptionUpdateMessage:
				if v.Speaker == CaptionSpeakerAssistant && v.Text == NoDispatchUnsupportedText {
					sawCaption = true
				}
			}
		}
		if playbackID == "" || playbackGen == 0 || !sawCaption {
			t.Fatalf("spoken happy path missing playback (%q gen=%d) or caption (%v)", playbackID, playbackGen, sawCaption)
		}
		if n := len(sink.snapshot()); n != 0 {
			t.Fatalf("current baseline recorded %d events on spoken no-dispatch, want 0", n)
		}

		// Finish playback so the session can deliver a positive-control reply.
		if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch, PlaybackID: playbackID, Generation: playbackGen, Status: PlaybackAckCompleted, Seq: int64(frames[len(frames)-1].Sequence),
		}); err != nil {
			t.Fatalf("HandlePlaybackAck: %v", err)
		}
		// Working positive control on the same Session + sink: proves the sink
		// is live and records eligible turns.
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_pos_ctrl", Sender: "build-red", Project: "red", Summary: "Build passed.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		if n := len(sink.snapshot()); n != 1 {
			t.Fatalf("positive control recorded %d events, want 1", n)
		}
	})
}

// The shared speech helper (synthesizeVerifiedLocked) must never hook debug
// capture directly: callers own whether and what to record.
func TestDebugNoDispatch_SharedSpeechHelperHasNoDebugHook(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prov    Provider
		wantErr bool
	}{
		{name: "verified_success", prov: withVerifiedSpeech(&fixedPlanProvider{}), wantErr: false},
		{name: "synthesis_error", prov: &verifiedSpeechProvider{Provider: &fixedPlanProvider{}, err: errors.New("upstream down")}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, _, _ := newDirectAnswersTestSessionRaw(t, tc.prov, true)
			sink := newRecordingDebugSink()
			sess.SetDebugTranscriptSink(sink, nil)

			sess.mu.Lock()
			_, _, _, err := sess.synthesizeVerifiedLocked(context.Background(), "ref_helper", "Hello.", 4, true)
			sess.mu.Unlock()
			if tc.wantErr && err == nil {
				t.Fatal("expected synthesis error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected synthesis error: %v", err)
			}
			if n := len(sink.snapshot()); n != 0 {
				t.Fatalf("synthesizeVerifiedLocked recorded %d debug events, want 0", n)
			}
		})
	}
}

// Target D1(b) synthetic wire contract and original admission CaptureGen
// attribution via Session.stampDebugTurnLocked + emitDebugEventLocked.
func TestDebugNoDispatch_D1bSyntheticContractAndCaptureGen(t *testing.T) {
	type targetCase struct {
		name       string
		status     TaggedStatus
		reason     string
		verify     VerifyOutcome
		playbackID string
		speech     PlaybackOutcome
	}
	cases := []targetCase{
		{
			name:   "synthesis_failure",
			status: TaggedStatusUnavailable, reason: DebugReasonSynthesisFailed, verify: VerifyOutcomeSkipped,
			speech: PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonSynthesisFailed},
		},
		{
			name:   "no_transcript",
			status: TaggedStatusUnavailable, reason: DebugReasonProviderUnsupported, verify: VerifyOutcomeUnavailable,
			speech: PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonVerifyRejected},
		},
		{
			name:   "empty_transcript",
			status: TaggedStatusEmpty, reason: DebugReasonProviderEmpty, verify: VerifyOutcomeMissing,
			speech: PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonVerifyRejected},
		},
		{
			name:   "verification_mismatch",
			status: TaggedStatusSkipped, reason: DebugReasonVerifyRejected, verify: VerifyOutcomeMismatch,
			speech: PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonVerifyRejected},
		},
		{
			name:   "verified_speech_pending",
			status: TaggedStatusSkipped, reason: DebugReasonNotApplicable, verify: VerifyOutcomeOK,
			playbackID: "pb_nd_pending",
			speech:     PlaybackOutcome{Status: PlaybackStatusUnavailable, Reason: DebugReasonPendingAck},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, _, _ := newDirectAnswersTestSessionRaw(t, withVerifiedSpeech(&fixedPlanProvider{}), true)
			sink := newGenEnforcingDebugSink(true, 7)
			sess.SetDebugTranscriptSink(sink, nil)

			sess.mu.Lock()
			sess.stampDebugTurnLocked(42, sink.CaptureGeneration())
			sess.emitDebugEventLocked(TurnCaptureEvent{
				EntryKind:  DebugEntryOrdinaryTurn,
				TurnID:     42,
				PlaybackID: tc.playbackID,
				IntendedSpeech: IntendedSpeechField{
					TaggedText: NewTaggedTextSkipped(DebugReasonTextOnlyFallback),
					Source:     IntendedSourceCaptionOnly,
				},
				ProviderOutputTranscript: ProviderOutputTranscriptField{
					TaggedText:        TaggedText{Status: tc.status, Reason: tc.reason, Text: nil},
					VerifyOutcome:     tc.verify,
					InvariantOverride: InvariantOverrideNone,
					ProviderFamily:    "openai",
				},
				BrowserPlaybackStatus: PlaybackStatus{
					CuePlayback:         PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonNoCueEmitted},
					SpeechPlayback:      tc.speech,
					PlaybackAckReceived: false,
				},
			})
			sess.mu.Unlock()

			evs := sink.snapshot()
			if len(evs) != 1 {
				t.Fatalf("events = %d, want 1", len(evs))
			}
			ev := evs[0]
			if ev.CaptureGen != 7 {
				t.Fatalf("CaptureGen = %d, want original admission generation 7", ev.CaptureGen)
			}
			if ev.UserInputTranscription.Text != nil || ev.Translation.Text != nil ||
				ev.IntendedSpeech.Text != nil || ev.ProviderOutputTranscript.Text != nil {
				t.Fatalf("status-only D1(b) event must have nil text on all four fields: %+v", ev)
			}
			if ev.BrowserPlaybackStatus.SpeechPlayback.Status == PlaybackStatusOK || ev.BrowserPlaybackStatus.PlaybackAckReceived {
				t.Fatalf("status-only event must not claim playback ok/ack before browser evidence: %+v", ev.BrowserPlaybackStatus)
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			body := string(raw)
			if strings.Contains(body, AudioUnavailableText) || strings.Contains(body, "upstream down") {
				t.Fatalf("event leaked display suffix or raw error: %s", body)
			}
		})
	}
}

// D2 zero-event exclusions at the Session layer: guarded send, agent-offer
// follow-up, both budget refusal paths, stale/superseded turns, and capture
// lifecycle exclusions (pre-Start, stale, revoked, expired, replaced), paired
// with a working positive control.
func TestDebugNoDispatch_D2ZeroEventExclusions(t *testing.T) {
	t.Run("positive_control_records_eligible_turn", func(t *testing.T) {
		sess, _ := newTranscriptSession(t, func(text string) string { return text })
		sink := newRecordingDebugSink()
		sess.SetDebugTranscriptSink(sink, nil)
		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_d2_pos", Sender: "build-red", Project: "red", Summary: "Ready.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		if n := len(sink.snapshot()); n != 1 {
			t.Fatalf("positive control recorded %d events, want 1", n)
		}
	})

	t.Run("guarded_send_records_zero", func(t *testing.T) {
		cases := []struct {
			name string
			ev   *InputEvidence
			want NoDispatchCategory
		}{
			{"recipient_verification", &InputEvidence{Text: "Tell Build in Atlas", Final: false, Source: "sim"}, NoDispatchRecipientVerification},
			{"unclear_intent", &InputEvidence{Text: "what a nice day", Final: true, Source: "sim"}, NoDispatchUnclearIntent},
			{"temporary_failure", &InputEvidence{Text: "Tell Build in Atlas the test passed", Final: true, Unavailable: true, Source: "sim"}, NoDispatchTemporaryFailure},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sink := newRecordingDebugSink()
				r := runNoSilentEvidenceTurn(t, tc.ev, func(s *Session) {
					s.SetDebugTranscriptSink(sink, nil)
				})
				if n := len(r.disp.SentDMs()); n != 0 {
					t.Fatalf("guarded send dispatched %d DMs, want 0", n)
				}
				if !noSilentTimelineCategory(r.sess, tc.want) {
					t.Fatalf("timeline lacks %q; test is vacuous", tc.want)
				}
				if o := r.observe(); len(o.captions) != 1 {
					t.Fatalf("captions = %+v, want 1", o.captions)
				}
				if n := len(sink.snapshot()); n != 0 {
					t.Fatalf("guarded send (%s) recorded %d debug events, want 0", tc.name, n)
				}
			})
		}
	})

	t.Run("agent_offer_followup_records_zero", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			reply    string
			wantText string
		}{
			{"accept", "yes", NoDispatchOfferAskText},
			{"decline", "no", NoDispatchOfferDeclinedText},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newOfferRig(t, []ProviderPlan{{}, offerAdversarial}, nil, nil)
				sink := newRecordingDebugSink()
				r.sess.SetDebugTranscriptSink(sink, nil)

				// First turn arms the agent offer; second turn triggers
				// tryHandleAgentOfferAfterPlanLocked (no_silent_turn.go:301).
				_ = r.say("What is the weather?")
				out := r.say(tc.reply)
				if len(out.captions) != 1 || out.captions[0].Text != tc.wantText {
					t.Fatalf("offer follow-up captions = %+v, want %q", out.captions, tc.wantText)
				}
				if n := len(r.disp.SentDMs()); n != 0 {
					t.Fatalf("offer follow-up dispatched %d DMs, want 0", n)
				}
				if n := len(sink.snapshot()); n != 0 {
					t.Fatalf("agent-offer follow-up (%s) recorded %d debug events, want 0", tc.name, n)
				}
			})
		}
	})

	t.Run("budget_refusal_planning_records_zero", func(t *testing.T) {
		h := newSpokenHarness(t, true, spoken.ModeOn)
		sink := newRecordingDebugSink()
		h.sess.SetDebugTranscriptSink(sink, nil)

		gate := &gatedSpoken{scriptedSpokenProvider: h.prov}
		gate.exhausted.Store(true)
		h.sess.mu.Lock()
		h.sess.provider = gate
		h.sess.mu.Unlock()
		h.sess.DrainOutbound()

		h.utt++
		h.turnTolerant(uint32(h.utt))
		msgs, frames := h.sess.DrainOutbound()
		caps, _ := capTexts(msgs)
		if len(caps) < 2 || caps[0] != BudgetPlanningRefusedText || caps[1] != AudioUnavailableText {
			t.Fatalf("planning budget refusal captions = %q, want notice + %q", caps, AudioUnavailableText)
		}
		assertBudgetQuiet(t, msgs, frames)
		if n := len(sink.snapshot()); n != 0 {
			t.Fatalf("planning budget refusal recorded %d debug events, want 0", n)
		}
	})

	t.Run("budget_refusal_synthesis_records_zero", func(t *testing.T) {
		const answerText = "Yes, I'm here."
		prov := &verifiedSpeechProvider{
			Provider: &fixedPlanProvider{plan: ProviderPlan{Direct: &DirectOutcome{Kind: DirectOutcomeAnswer, Text: answerText}}},
			err:      budgetErr(),
		}
		sess, _, ready := newDirectAnswersTestSessionRaw(t, prov, true)
		sink := newRecordingDebugSink()
		sess.SetDebugTranscriptSink(sink, nil)

		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "utt_budget_synth", StreamID: 1, Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
		}, "req_budget_synth", "Are you there?"); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}
		err := sess.HandleInputEnd(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "utt_budget_synth", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndStop,
		})
		var se *ProviderStageError
		if !errors.As(err, &se) || !se.Handled || se.Stage != ErrorStageSpeechSynthesis || !errors.Is(err, ErrTurnBudgetExhausted) {
			t.Fatalf("HandleInputEnd = %v, want handled synthesis budget refusal", err)
		}
		msgs, frames := sess.DrainOutbound()
		caps, _ := capTexts(msgs)
		if !eqStrings(caps, []string{BudgetSpeechRefusedText, answerText, AudioUnavailableText}) {
			t.Fatalf("synthesis budget refusal captions = %q, want notice, %q, %q", caps, answerText, AudioUnavailableText)
		}
		assertBudgetQuiet(t, msgs, frames)
		if n := len(sink.snapshot()); n != 0 {
			t.Fatalf("synthesis budget refusal recorded %d debug events, want 0", n)
		}
	})

	t.Run("stale_superseded_nodispatch_records_zero", func(t *testing.T) {
		var sess *Session
		prov := &staleTriggerNoDispatchProvider{
			fixedPlanProvider: &fixedPlanProvider{plan: ProviderPlan{}},
			onSynth: func() {
				// Bump epoch mid-synthesis so isTurnCurrentLocked returns false.
				sess.mu.Lock()
				sess.epoch++
				sess.mu.Unlock()
			},
		}
		var ready SessionReadyMessage
		sess, _, ready = newDirectAnswersTestSessionRaw(t, prov, true)
		sink := newRecordingDebugSink()
		sess.SetDebugTranscriptSink(sink, nil)

		commitDirectTurn(t, sess, ready.Epoch, "utt_stale_nd", "req_stale_nd", "What is the weather?")
		msgs, frames := sess.DrainOutbound()
		if len(frames) != 0 {
			t.Fatalf("stale turn emitted %d frames, want 0", len(frames))
		}
		for _, m := range msgs {
			if _, ok := m.(CaptionUpdateMessage); ok {
				t.Fatalf("stale turn emitted caption: %+v", m)
			}
		}
		sawStale := false
		for _, ev := range sess.Timeline() {
			if ev.Kind == TimelineStaleRejected && ev.Detail == "stale_no_dispatch_speech" {
				sawStale = true
			}
		}
		if !sawStale {
			t.Fatalf("timeline did not record stale_no_dispatch_speech; test is vacuous")
		}
		if n := len(sink.snapshot()); n != 0 {
			t.Fatalf("stale no-dispatch turn recorded %d debug events, want 0", n)
		}
	})

	t.Run("capture_lifecycle_pre_start_stale_revoked_expired_replaced", func(t *testing.T) {
		sess, _, _ := newDirectAnswersTestSessionRaw(t, withVerifiedSpeech(&fixedPlanProvider{}), true)
		sink := newGenEnforcingDebugSink(false, 0)
		sess.SetDebugTranscriptSink(sink, nil)

		emitForTurn := func(turnID uint64) {
			sess.mu.Lock()
			sess.emitDebugEventLocked(TurnCaptureEvent{
				EntryKind: DebugEntryOrdinaryTurn,
				TurnID:    turnID,
				IntendedSpeech: IntendedSpeechField{
					TaggedText: NewTaggedTextSkipped(DebugReasonTextOnlyFallback),
					Source:     IntendedSourceCaptionOnly,
				},
				ProviderOutputTranscript: ProviderOutputTranscriptField{
					TaggedText:        TaggedText{Status: TaggedStatusUnavailable, Reason: DebugReasonSynthesisFailed},
					VerifyOutcome:     VerifyOutcomeSkipped,
					InvariantOverride: InvariantOverrideNone,
				},
				BrowserPlaybackStatus: PlaybackStatus{
					CuePlayback:    PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonNoCueEmitted},
					SpeechPlayback: PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonSynthesisFailed},
				},
			})
			sess.mu.Unlock()
		}

		// 1. Pre-Start: turn 1 admitted before Start (gen 0). Even after Start
		// (gen 1), emitting for turn 1 must record 0 events.
		sess.mu.Lock()
		sess.stampDebugTurnLocked(1, sink.CaptureGeneration())
		sess.mu.Unlock()
		sink.setState(true, 1)
		emitForTurn(1)
		if n := len(sink.snapshot()); n != 0 {
			t.Fatalf("pre-Start turn recorded %d events, want 0", n)
		}

		// 2. Replaced capture: turn 2 admitted under gen 1; capture stops and
		// restarts as gen 2 -> emitting for turn 2 must record 0 events.
		sess.mu.Lock()
		sess.stampDebugTurnLocked(2, sink.CaptureGeneration())
		sess.mu.Unlock()
		sink.setState(true, 2)
		emitForTurn(2)
		if n := len(sink.snapshot()); n != 0 {
			t.Fatalf("replaced-capture turn recorded %d events, want 0", n)
		}

		// 3. Revoked / expired: turn 3 admitted under gen 2; sink becomes
		// inactive -> emitting for turn 3 must record 0 events.
		sess.mu.Lock()
		sess.stampDebugTurnLocked(3, sink.CaptureGeneration())
		sess.mu.Unlock()
		sink.setState(false, 2)
		emitForTurn(3)
		if n := len(sink.snapshot()); n != 0 {
			t.Fatalf("revoked/expired turn recorded %d events, want 0", n)
		}

		// 4. Positive control: fresh active capture gen 3 records turn 4.
		sink.setState(true, 3)
		sess.mu.Lock()
		sess.stampDebugTurnLocked(4, sink.CaptureGeneration())
		sess.mu.Unlock()
		emitForTurn(4)
		evs := sink.snapshot()
		if len(evs) != 1 || evs[0].CaptureGen != 3 {
			t.Fatalf("positive control events = %+v, want 1 event with CaptureGen=3", evs)
		}
	})
}

type staleTriggerNoDispatchProvider struct {
	*fixedPlanProvider
	onSynth func()
}

func (p *staleTriggerNoDispatchProvider) SynthesizeSpeechWithTranscript(ctx context.Context, ref, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	if p.onSynth != nil {
		p.onSynth()
	}
	frames, err := p.SynthesizeSpeech(ctx, ref, text, format, frameCount)
	return frames, text, err
}
