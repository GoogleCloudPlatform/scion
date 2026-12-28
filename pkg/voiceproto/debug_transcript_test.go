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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// recordingDebugSink is an in-memory, stop-enforcing DebugTranscriptSink for
// offline synthetic tests.
type recordingDebugSink struct {
	mu      sync.Mutex
	active  bool
	stopped bool
	events  []TurnCaptureEvent
	updates map[string][]PlaybackStatus
}

func newRecordingDebugSink() *recordingDebugSink {
	return &recordingDebugSink{
		active:  true,
		updates: make(map[string][]PlaybackStatus),
	}
}

func (s *recordingDebugSink) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active && !s.stopped
}

func (s *recordingDebugSink) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = false
	s.stopped = true
}

func (s *recordingDebugSink) RecordTurn(ev TurnCaptureEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.stopped {
		return
	}
	s.events = append(s.events, ev)
}

func (s *recordingDebugSink) UpdatePlaybackStatus(playbackID string, status PlaybackStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.stopped {
		return
	}
	s.updates[playbackID] = append(s.updates[playbackID], status)
	for i := len(s.events) - 1; i >= 0; i-- {
		if s.events[i].PlaybackID == playbackID {
			if status.CuePlayback.Status != "" && status.CuePlayback.Status != PlaybackStatusUnavailable {
				s.events[i].BrowserPlaybackStatus.CuePlayback = status.CuePlayback
			}
			if status.SpeechPlayback.Status != "" && status.SpeechPlayback.Status != PlaybackStatusUnavailable {
				s.events[i].BrowserPlaybackStatus.SpeechPlayback = status.SpeechPlayback
			}
			if status.PlaybackAckReceived {
				s.events[i].BrowserPlaybackStatus.PlaybackAckReceived = true
			}
			break
		}
	}
}

func (s *recordingDebugSink) snapshot() []TurnCaptureEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TurnCaptureEvent, len(s.events))
	copy(out, s.events)
	return out
}

type syncedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Scenario (a): Offer/question answered instead of read aloud using the
// transcriptProvider fake, covering both cue-emitted and no-cue (play retry)
// paths plus zero caption inference.
func TestDebugTranscript_ScenarioA_OfferAnsweredInsteadOfReadAloud(t *testing.T) {
	const (
		intended = "Want to hear 2 more replies?"
		spoken   = "Sure, go ahead."
	)
	sess, _ := newTranscriptSession(t, func(string) string { return spoken })
	sink := newRecordingDebugSink()
	sess.SetDebugTranscriptSink(sink, func(reqID, msgID string) DebugTranscriptRefs {
		return DebugTranscriptRefs{
			ConnRef:  "vref-0123456789abcdefghjkmnpq",
			ReplyRef: "vr-0123456789abcdefghjkmnpq",
			PlayRef:  "vp-0123456789abcdefghjkmnpq",
		}
	})

	// 1. Initial delayed reply delivery (cue emitted -> cue_playback == ok).
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_offer_a", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}

	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("captured %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.EntryKind != DebugEntryDelayedReply {
		t.Errorf("EntryKind = %q, want %q", ev.EntryKind, DebugEntryDelayedReply)
	}
	if ev.AttemptSeq != 1 {
		t.Errorf("AttemptSeq = %d, want 1", ev.AttemptSeq)
	}
	if ev.IntendedSpeech.Status != TaggedStatusOK || ev.IntendedSpeech.Text == nil || !strings.Contains(*ev.IntendedSpeech.Text, intended) {
		t.Errorf("IntendedSpeech = %+v, want ok containing %q", ev.IntendedSpeech, intended)
	}
	if ev.IntendedSpeech.Source != IntendedSourceSynthesisInput {
		t.Errorf("IntendedSpeech.Source = %q, want %q", ev.IntendedSpeech.Source, IntendedSourceSynthesisInput)
	}
	if ev.ProviderOutputTranscript.Status != TaggedStatusOK || ev.ProviderOutputTranscript.Text == nil || *ev.ProviderOutputTranscript.Text != spoken {
		t.Errorf("ProviderOutputTranscript = %+v, want ok text %q", ev.ProviderOutputTranscript, spoken)
	}
	if ev.ProviderOutputTranscript.VerifyOutcome != VerifyOutcomeMismatch {
		t.Errorf("VerifyOutcome = %q, want %q", ev.ProviderOutputTranscript.VerifyOutcome, VerifyOutcomeMismatch)
	}
	if ev.BrowserPlaybackStatus.CuePlayback.Status != PlaybackStatusOK {
		t.Errorf("CuePlayback = %+v, want ok", ev.BrowserPlaybackStatus.CuePlayback)
	}
	if ev.BrowserPlaybackStatus.SpeechPlayback.Status != PlaybackStatusSkipped || ev.BrowserPlaybackStatus.SpeechPlayback.Reason != DebugReasonVerifyRejected {
		t.Errorf("SpeechPlayback = %+v, want skipped (verify_rejected)", ev.BrowserPlaybackStatus.SpeechPlayback)
	}
	if ev.UserInputTranscription.Status != TaggedStatusSkipped || ev.UserInputTranscription.Reason != DebugReasonNotApplicable {
		t.Errorf("UserInputTranscription = %+v, want skipped (not_applicable)", ev.UserInputTranscription)
	}
	if ev.Translation.Status != TaggedStatusUnavailable || ev.Translation.Reason != DebugReasonNotSupported {
		t.Errorf("Translation = %+v, want unavailable (not_supported)", ev.Translation)
	}
	if ev.ConnRef == "" || ev.ReplyRef == "" || ev.PlayRef == "" {
		t.Errorf("expected non-bearer correlation refs, got conn=%q reply=%q play=%q", ev.ConnRef, ev.ReplyRef, ev.PlayRef)
	}

	// 2. Explicit Play retry (no cue -> cue_playback == skipped, attempt_seq == 2).
	if err := sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: sess.Epoch(),
		MessageID: "msg_offer_a", Action: CardActionSelected,
	}); err != nil {
		t.Fatalf("HandleCardAction(selected): %v", err)
	}
	events = sink.snapshot()
	if len(events) != 2 {
		t.Fatalf("captured %d events after retry, want 2", len(events))
	}
	retry := events[1]
	if retry.EntryKind != DebugEntryPlayRetry {
		t.Errorf("retry.EntryKind = %q, want %q", retry.EntryKind, DebugEntryPlayRetry)
	}
	if retry.AttemptSeq != 2 {
		t.Errorf("retry.AttemptSeq = %d, want 2", retry.AttemptSeq)
	}
	if retry.TurnGroupKey != ev.TurnGroupKey {
		t.Errorf("retry.TurnGroupKey = %q, want %q", retry.TurnGroupKey, ev.TurnGroupKey)
	}
	if retry.BrowserPlaybackStatus.CuePlayback.Status != PlaybackStatusSkipped {
		t.Errorf("retry.CuePlayback = %+v, want skipped", retry.BrowserPlaybackStatus.CuePlayback)
	}
	if retry.BrowserPlaybackStatus.SpeechPlayback.Status != PlaybackStatusSkipped || retry.BrowserPlaybackStatus.SpeechPlayback.Reason != DebugReasonVerifyRejected {
		t.Errorf("retry.SpeechPlayback = %+v, want skipped (verify_rejected)", retry.BrowserPlaybackStatus.SpeechPlayback)
	}
}

// Scenario (b): Overlapping turns produce independent capture entries keyed by
// turn with zero cross-contamination.
func TestDebugTranscript_ScenarioB_OverlappingTurnsIsolated(t *testing.T) {
	prov := NewSimProvider()
	prov.RegisterUtteranceRoute("ping alpha", ProviderToolCall{
		ProviderToolCallID: "ptc_1", RequestID: "req_t1", TargetHint: "build-red", ProjectHint: "red", Body: "alpha",
	})
	prov.RegisterUtteranceRoute("ping beta", ProviderToolCall{
		ProviderToolCallID: "ptc_2", RequestID: "req_t2", TargetHint: "build-red", ProjectHint: "red", Body: "beta",
	})

	sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_overlap_01",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	sess.SetAutoTurnsAllowed(true)
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
		Capabilities: []string{CapabilityAutoTurns},
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: sess.Epoch(), Presence: PresenceActive,
	}); err != nil {
		t.Fatalf("HandleActivityUpdate: %v", err)
	}

	sink := newRecordingDebugSink()
	turnRefs := map[string]string{"req_t1": "vt-turn1ref0000000000000000", "req_t2": "vt-turn2ref0000000000000000"}
	sess.SetDebugTranscriptSink(sink, func(reqID, msgID string) DebugTranscriptRefs {
		return DebugTranscriptRefs{
			ConnRef: "vref-overlap00000000000000",
			TurnRef: turnRefs[reqID],
		}
	})

	// Admit turn 1 and turn 2 back-to-back before running them (overlapping queue).
	commitTurn := func(uttID, reqID, transcript string, streamID uint32) {
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: sess.Epoch(),
			UtteranceID: uttID, StreamID: streamID, Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
		}, reqID, transcript); err != nil {
			t.Fatalf("HandleInputStart(%s): %v", uttID, err)
		}
		res, err := sess.AdmitCommit(context.Background(), InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: sess.Epoch(),
			UtteranceID: uttID, StreamID: streamID,
			Disposition: InputDispositionCommit, Reason: InputEndStop,
		})
		if err != nil {
			t.Fatalf("AdmitCommit(%s): %v", uttID, err)
		}
		if res.Outcome != AdmitAdmitted {
			t.Fatalf("AdmitCommit(%s) outcome = %v, want AdmitAdmitted", uttID, res.Outcome)
		}
	}

	commitTurn("utt_1", "req_t1", "ping alpha", 1)
	commitTurn("utt_2", "req_t2", "ping beta", 2)

	sess.RunQueuedTurns(context.Background(), nil, func(turn *CommittedTurn, err error) {
		if err != nil {
			t.Errorf("RunQueuedTurns(%s): %v", turn.UtteranceID, err)
		}
	})

	events := sink.snapshot()
	if len(events) != 2 {
		t.Fatalf("captured %d events, want 2", len(events))
	}
	e1, e2 := events[0], events[1]
	if e1.RequestID != "req_t1" || e1.UtteranceID != "utt_1" || e1.TurnRef != turnRefs["req_t1"] {
		t.Errorf("event 1 identity mismatch: %+v", e1)
	}
	if e2.RequestID != "req_t2" || e2.UtteranceID != "utt_2" || e2.TurnRef != turnRefs["req_t2"] {
		t.Errorf("event 2 identity mismatch: %+v", e2)
	}
	if e1.TurnID == 0 || e2.TurnID == 0 || e1.TurnID == e2.TurnID {
		t.Errorf("expected distinct non-zero TurnIDs, got %d and %d", e1.TurnID, e2.TurnID)
	}
	if e1.TurnGroupKey == e2.TurnGroupKey {
		t.Errorf("expected distinct TurnGroupKeys, both %q", e1.TurnGroupKey)
	}
	// Turn 1 had turn 2 queued behind it, so speech was suppressed to text-only;
	// turn 2 had no turn behind it, so speech started.
	if e1.BrowserPlaybackStatus.SpeechPlayback.Status != PlaybackStatusSkipped {
		t.Errorf("e1 speech status = %+v, want skipped (text_only_fallback)", e1.BrowserPlaybackStatus.SpeechPlayback)
	}
	if e2.BrowserPlaybackStatus.SpeechPlayback.Status != PlaybackStatusOK {
		t.Errorf("e2 speech status = %+v, want ok", e2.BrowserPlaybackStatus.SpeechPlayback)
	}
	if e1.UserInputTranscription.Status != TaggedStatusUnavailable || e1.UserInputTranscription.Reason != DebugReasonNotEnabled {
		t.Errorf("e1 user input = %+v, want unavailable (not_enabled)", e1.UserInputTranscription)
	}
}

// Tagged field distinction, UTF-8 deterministic truncation, and anti-inference
// invariant tests.
func TestDebugTranscript_TaggedFieldsTruncationAndAntiInference(t *testing.T) {
	// 1. All 5 TaggedStatus values are distinct and valid.
	okField := NewTaggedTextOK("hello")
	partialField := NewTaggedTextPartial("hel", DebugReasonStreamInterrupted, false)
	emptyField := NewTaggedTextEmpty(DebugReasonProviderEmpty)
	skippedField := NewTaggedTextSkipped(DebugReasonTextOnlyFallback)
	unavailField := NewTaggedTextUnavailable(DebugReasonNotEnabled)

	for _, f := range []TaggedText{okField, partialField, emptyField, skippedField, unavailField} {
		if !f.Status.Valid() {
			t.Errorf("status %q reported invalid", f.Status)
		}
	}
	if emptyField.Text != nil || skippedField.Text != nil || unavailField.Text != nil {
		t.Error("non-observed tagged fields must carry nil Text (not empty string)")
	}

	// 2. Deterministic UTF-8 truncation never splits multi-byte runes.
	multiByte := "Hello 🌍世界!" // "Hello " (6) + "🌍" (4) + "世" (3) + "界" (3) + "!" (1) = 17 bytes
	trunc := ApplyMaxBytes(NewTaggedTextOK(multiByte), 11)
	if trunc.Status != TaggedStatusPartial || trunc.Reason != DebugReasonTruncatedMaxBytes || !trunc.Truncated {
		t.Fatalf("unexpected truncated field: %+v", trunc)
	}
	if trunc.Text == nil || !utf8.ValidString(*trunc.Text) {
		t.Fatalf("truncated text is not valid UTF-8: %v", trunc.Text)
	}
	if len(*trunc.Text) > 11 || *trunc.Text != "Hello 🌍" {
		t.Fatalf("truncated text = %q (len=%d), want %q", *trunc.Text, len(*trunc.Text), "Hello 🌍")
	}

	// 3. Anti-inference invariant: empty provider transcript NEVER falls back
	// to intended speech or caption text.
	const intended = "Want to hear 2 more replies?"
	sess, _ := newTranscriptSession(t, func(string) string { return "" })
	sink := newRecordingDebugSink()
	sess.SetDebugTranscriptSink(sink, nil)
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_empty_tr", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("captured %d events, want 1", len(events))
	}
	got := events[0].ProviderOutputTranscript
	if got.Status != TaggedStatusEmpty || got.Reason != DebugReasonProviderEmpty || got.Text != nil {
		t.Fatalf("ProviderOutputTranscript = %+v, want empty (provider_empty, nil text) with zero inference", got)
	}
	if got.VerifyOutcome != VerifyOutcomeMissing {
		t.Fatalf("VerifyOutcome = %q, want %q", got.VerifyOutcome, VerifyOutcomeMissing)
	}

	// 4. Provider without TranscriptSynthesizer -> unavailable (provider_unsupported).
	unavail := BuildProviderOutputTranscript("", false, VerifyOutcomeSkipped, InvariantOverrideNone, "simulator", "")
	if unavail.Status != TaggedStatusUnavailable || unavail.Reason != DebugReasonProviderUnsupported || unavail.Text != nil {
		t.Fatalf("unexpected unsupported provider transcript: %+v", unavail)
	}
}

// Synthetic user-input transcription fixtures exercising unavailable (v1
// default), ok, and partial through schema and JSON serialization.
func TestDebugTranscript_InputTranscriptSyntheticFixtures(t *testing.T) {
	fixtures := []struct {
		name   string
		field  TaggedText
		wantSt TaggedStatus
	}{
		{"v1_default_unavailable", DefaultUserInputTranscriptionV1(), TaggedStatusUnavailable},
		{"available_ok", NewTaggedTextOK("Please ask build-red if tests passed."), TaggedStatusOK},
		{"partial_truncated", ApplyMaxBytes(NewTaggedTextOK("Please ask build-red if tests passed."), 12), TaggedStatusPartial},
	}

	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			entry := VoiceDebugTranscriptEntry{
				EntryKind:              DebugEntryOrdinaryTurn,
				SessionID:              "vs_fixture_1",
				AttemptSeq:             1,
				CapturedAt:             time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC),
				UserInputTranscription: tc.field,
				Translation:            DefaultTranslationUnavailable(),
				IntendedSpeech: IntendedSpeechField{
					TaggedText: NewTaggedTextOK("Sent to build-red."),
					Source:     IntendedSourceSynthesisInput,
				},
				ProviderOutputTranscript: BuildProviderOutputTranscript("Sent to build-red.", true, VerifyOutcomeOK, InvariantOverrideNone, "gemini", ""),
				BrowserPlaybackStatus: PlaybackStatus{
					CuePlayback:         PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonNoCueEmitted},
					SpeechPlayback:      PlaybackOutcome{Status: PlaybackStatusOK},
					PlaybackAckReceived: true,
				},
			}
			raw, err := json.Marshal(entry)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			var decoded VoiceDebugTranscriptEntry
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			if decoded.UserInputTranscription.Status != tc.wantSt {
				t.Fatalf("decoded status = %q, want %q", decoded.UserInputTranscription.Status, tc.wantSt)
			}
			if tc.wantSt == TaggedStatusUnavailable && decoded.UserInputTranscription.Text != nil {
				t.Fatalf("unavailable fixture must serialize text as null, got %q", *decoded.UserInputTranscription.Text)
			}
			if tc.wantSt == TaggedStatusPartial && !decoded.UserInputTranscription.Truncated {
				t.Fatalf("partial fixture lost truncated=true")
			}
		})
	}
}

// Default-off and immediate Stop cutoff tests.
func TestDebugTranscript_DefaultOffAndImmediateStopCutoff(t *testing.T) {
	// 1. Default-off: nil sink and NoopDebugTranscriptSink capture nothing and
	//    debug_transcript_v1 is not negotiated unless explicitly allowed.
	sess, _ := newTranscriptSession(t, func(s string) string { return s })
	if sess.DebugTranscriptNegotiated() {
		t.Fatal("debug_transcript_v1 must default to false")
	}
	sess.SetDebugTranscriptSink(NoopDebugTranscriptSink{}, nil)
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_default_off", Sender: "build-red", Project: "red", Summary: "Build passed.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}

	// 2. Immediate Stop cutoff drops late callbacks (turns, acks, debug.playback.status).
	sess2, _ := newTranscriptSession(t, func(s string) string { return s })
	sess2.SetDebugTranscriptAllowed(true)
	ready, err := sess2.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
		Capabilities: []string{CapabilityDebugTranscriptV1},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if !ready.DebugTranscriptV1 || !sess2.DebugTranscriptNegotiated() {
		t.Fatalf("expected debug_transcript_v1 negotiated, got ready=%+v", ready)
	}

	sink := newRecordingDebugSink()
	sess2.SetDebugTranscriptSink(sink, nil)
	if err := sess2.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_before_stop", Sender: "build-red", Project: "red", Summary: "Build passed.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("events before stop = %d, want 1", got)
	}
	pbID := sink.snapshot()[0].PlaybackID

	// Stop capture immediately.
	sink.Stop()

	// Late playback status and late turn must be dropped.
	if err := sess2.HandleDebugPlaybackStatus(DebugPlaybackStatusMessage{
		V: ProtocolVersion, Type: TypeDebugPlaybackStatus, Epoch: sess2.Epoch(),
		PlaybackID: pbID, Generation: 1,
		SpeechPlayback: PlaybackStatusFailed, Reason: DebugPlaybackReasonAudioContextFailed,
	}); err != nil {
		t.Fatalf("HandleDebugPlaybackStatus after stop: %v", err)
	}
	if err := sess2.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_after_stop", Sender: "build-red", Project: "red", Summary: "Tests passed.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply after stop: %v", err)
	}
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("events after stop = %d, want 1 (late events must be dropped)", got)
	}
	if len(sink.updates[pbID]) != 0 {
		t.Fatalf("late playback status updates recorded after stop: %+v", sink.updates[pbID])
	}
}

// Old-peer DisallowUnknownFields() compatibility test and wire frame codec tests.
func TestDebugTranscript_OldPeerDisallowUnknownFieldsAndWireCodec(t *testing.T) {
	// Strict old-peer SessionReady schema without DebugTranscriptV1.
	type legacySessionReady struct {
		V                  int         `json:"v"`
		Type               MessageType `json:"type"`
		SessionID          string      `json:"session_id"`
		Epoch              uint64      `json:"epoch"`
		Audio              AudioFormat `json:"audio"`
		CreditWindowFrames int         `json:"credit_window_frames"`
		IdleTimeoutMs      int         `json:"idle_timeout_ms"`
		PendingCount       int         `json:"pending_count"`
		Reconciled         bool        `json:"reconciled"`
		ResumeFromSeq      int64       `json:"resume_from_seq,omitempty"`
		AutoTurns          bool        `json:"auto_turns,omitempty"`
	}

	sess := NewSession(NewSimProvider(), NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_old_peer",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	// Even when the Hub allows debug_transcript_v1, an old peer that does not
	// advertise it receives ZERO new fields or debug.transcript.state frames.
	sess.SetDebugTranscriptAllowed(true)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if ready.DebugTranscriptV1 {
		t.Fatal("DebugTranscriptV1 must not be set for unnegotiated peer")
	}
	rawReady, err := MarshalMessage(ready)
	if err != nil {
		t.Fatalf("MarshalMessage(ready): %v", err)
	}
	var legacy legacySessionReady
	dec := json.NewDecoder(bytes.NewReader(rawReady))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&legacy); err != nil {
		t.Fatalf("old peer failed DisallowUnknownFields decode: %v (raw=%s)", err, rawReady)
	}

	// Emitting debug.transcript.state to an unnegotiated peer is a no-op.
	if err := sess.EmitDebugTranscriptState(true, "2026-12-23T05:30:00Z", "2026-12-23T06:00:00Z", DebugStopReasonNone); err != nil {
		t.Fatalf("EmitDebugTranscriptState: %v", err)
	}
	for _, m := range sess.OutboundMessages() {
		if m.MessageType() == TypeDebugTranscriptState {
			t.Fatal("debug.transcript.state must never be emitted to an unnegotiated peer")
		}
	}
	// Unnegotiated peer sending debug.playback.status is rejected.
	if err := sess.HandleDebugPlaybackStatus(DebugPlaybackStatusMessage{
		V: ProtocolVersion, Type: TypeDebugPlaybackStatus, Epoch: sess.Epoch(),
		PlaybackID: "pb_1", SpeechPlayback: PlaybackStatusFailed, Reason: DebugPlaybackReasonWorkletFailed,
	}); err == nil {
		t.Fatal("expected error when unnegotiated peer sends debug.playback.status")
	}

	// Codec round-trip for debug.transcript.state and debug.playback.status.
	stateMsg := DebugTranscriptStateMessage{
		V: ProtocolVersion, Type: TypeDebugTranscriptState, Epoch: 1,
		Active: true, CaptureExpiresAt: "2026-12-23T05:30:00Z", ExpiresAt: "2026-12-23T06:00:00Z",
	}
	rawState, err := MarshalMessage(stateMsg)
	if err != nil {
		t.Fatalf("MarshalMessage(state): %v", err)
	}
	if _, err := UnmarshalMessage(rawState); err != nil {
		t.Fatalf("UnmarshalMessage(state): %v", err)
	}

	pbMsg := DebugPlaybackStatusMessage{
		V: ProtocolVersion, Type: TypeDebugPlaybackStatus, Epoch: 1,
		PlaybackID: "pb_0001", Generation: 1,
		CuePlayback: PlaybackStatusOK, SpeechPlayback: PlaybackStatusSkipped,
		Reason: DebugPlaybackReasonAwayWhileHidden,
	}
	rawPB, err := MarshalMessage(pbMsg)
	if err != nil {
		t.Fatalf("MarshalMessage(playback status): %v", err)
	}
	if _, err := UnmarshalMessage(rawPB); err != nil {
		t.Fatalf("UnmarshalMessage(playback status): %v", err)
	}

	// Reject arbitrary free-form content in debug.playback.status reason.
	badPB := `{"v":1,"type":"debug.playback.status","epoch":1,"speech_playback":"failed","reason":"SENTINEL_LEAK_TEXT"}`
	if _, err := UnmarshalMessage([]byte(badPB)); err == nil {
		t.Fatal("expected rejection of non-allowlisted debug.playback.status reason")
	}
}

// Sentinel leak test: unique canary strings in intended speech, provider
// transcripts, and user input fixtures must NEVER appear in slog (at DEBUG),
// standard telemetry/timeline/wire fields, and TurnCaptureEvent must contain
// zero raw audio bytes.
func TestDebugTranscript_SentinelLeakAndZeroRawAudio(t *testing.T) {
	const (
		sentinelIntended  = "SENTINEL_INTENDED_SPEECH_12597_CANARY"
		sentinelProvider  = "SENTINEL_PROVIDER_TRANSCRIPT_12597_CANARY"
		sentinelUserInput = "SENTINEL_USER_INPUT_12597_CANARY"
	)

	// Capture slog at DEBUG level + standard log output safely.
	var logBuf syncedLogBuffer
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	origSlog := slog.Default()
	log.SetOutput(&logBuf)
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer func() {
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
		slog.SetDefault(origSlog)
	}()

	sess, _ := newTranscriptSession(t, func(string) string { return sentinelProvider })
	sess.SetDebugTranscriptAllowed(true)
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
		Capabilities: []string{CapabilityDebugTranscriptV1},
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sink := newRecordingDebugSink()
	sess.SetDebugTranscriptSink(sink, nil)

	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_sentinel", Sender: "build-red", Project: "red",
		Summary: sentinelIntended, FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	if err := sess.EmitDebugTranscriptState(true, "2026-12-23T05:30:00Z", "2026-12-23T06:00:00Z", DebugStopReasonNone); err != nil {
		t.Fatalf("EmitDebugTranscriptState: %v", err)
	}

	// Also exercise user input fixture serialization.
	userFixture := NewTaggedTextOK(sentinelUserInput)
	_ = ApplyMaxBytes(userFixture, 1024)

	// 1. Assert zero sentinels in slog / standard log output.
	logged := logBuf.String()
	for _, s := range []string{sentinelIntended, sentinelProvider, sentinelUserInput} {
		if strings.Contains(logged, s) {
			t.Errorf("sentinel %q leaked into slog/log output: %q", s, logged)
		}
	}

	// 2. Assert zero sentinels in TimelineEvents and debug.transcript.state / session.ready / session.error wire frames.
	for _, ev := range sess.Timeline() {
		for _, s := range []string{sentinelIntended, sentinelProvider, sentinelUserInput} {
			if strings.Contains(ev.Detail, s) {
				t.Errorf("sentinel %q leaked into TimelineEvent: %+v", s, ev)
			}
		}
	}
	for _, msg := range sess.OutboundMessages() {
		switch msg.MessageType() {
		case TypeSessionReady, TypeSessionError, TypeDebugTranscriptState:
			raw, _ := MarshalMessage(msg)
			for _, s := range []string{sentinelIntended, sentinelProvider, sentinelUserInput} {
				if strings.Contains(string(raw), s) {
					t.Errorf("sentinel %q leaked into %s frame: %s", s, msg.MessageType(), raw)
				}
			}
		}
	}

	// 3. Assert TurnCaptureEvent struct tree contains zero []byte fields (zero raw audio).
	var checkNoByteSlices func(reflect.Type, string)
	checkNoByteSlices = func(rt reflect.Type, path string) {
		if rt.Kind() == reflect.Pointer {
			rt = rt.Elem()
		}
		if rt.Kind() == reflect.Slice && rt.Elem().Kind() == reflect.Uint8 {
			t.Errorf("TurnCaptureEvent must not contain raw []byte field at %s", path)
			return
		}
		if rt.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			checkNoByteSlices(f.Type, path+"."+f.Name)
		}
	}
	checkNoByteSlices(reflect.TypeOf(TurnCaptureEvent{}), "TurnCaptureEvent")
}

// Verify HandleSessionCancel with debug transcript capture active: no-op
// without panic when no playback is active, and records client cancellation
// when an active playback is cancelled.
func TestDebugTranscript_SessionCancelWithAndWithoutActivePlayback(t *testing.T) {
	sess, _ := newTranscriptSession(t, func(s string) string { return s })
	sink := newRecordingDebugSink()
	sess.SetDebugTranscriptSink(sink, nil)

	// 1. No active playback: HandleSessionCancel must return nil without panic
	//    and emit zero spurious playback updates.
	if err := sess.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel,
		Epoch: sess.Epoch(), Generation: 1, Reason: "user_cancel_idle",
	}); err != nil {
		t.Fatalf("HandleSessionCancel with no active playback: %v", err)
	}
	if len(sink.snapshot()) != 0 || len(sink.updates) != 0 {
		t.Fatalf("unexpected capture on idle cancel: events=%d updates=%d", len(sink.snapshot()), len(sink.updates))
	}

	// 2. Active playback: HandleSessionCancel stops playback and updates sink
	//    with client_cancelled interruption status.
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_cancel_active", Sender: "build-red", Project: "red",
		Summary: "The build passed.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	events := sink.snapshot()
	if len(events) != 1 || events[0].PlaybackID == "" {
		t.Fatalf("expected 1 active playback event, got %+v", events)
	}
	pbID := events[0].PlaybackID
	gen := events[0].Generation
	if err := sess.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel,
		Epoch: sess.Epoch(), PlaybackID: pbID, Generation: gen, Reason: "user_cancel_active",
	}); err != nil {
		t.Fatalf("HandleSessionCancel with active playback: %v", err)
	}
	events = sink.snapshot()
	got := events[0].BrowserPlaybackStatus.SpeechPlayback
	if got.Status != PlaybackStatusInterrupted || got.Reason != DebugReasonClientCancelled {
		t.Fatalf("SpeechPlayback after cancel = %+v, want interrupted (%s)", got, DebugReasonClientCancelled)
	}
}

type directClarificationTranscriptProvider struct {
	*SimProvider
	family      string
	directReply string
}

func (p *directClarificationTranscriptProvider) ProviderFamily() string { return p.family }

func (p *directClarificationTranscriptProvider) PlanUtterance(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
	return ProviderPlan{DirectReply: p.directReply}, nil
}

func (p *directClarificationTranscriptProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, f, n)
	return frames, text, err
}

// Verify that a text-only clarification turn on a TranscriptSynthesizer
// provider where synthesis is bypassed tags provider_output_transcript as
// skipped (never empty/provider_empty).
func TestDebugTranscript_TextOnlyClarificationSkippedNotEmpty(t *testing.T) {
	prov := &directClarificationTranscriptProvider{
		SimProvider: NewSimProvider(),
		family:      "gemini",
		directReply: "Which agent should I message?",
	}
	sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_text_only_clarify",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}

	sink := newRecordingDebugSink()
	sess.SetDebugTranscriptSink(sink, nil)

	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: sess.Epoch(),
		UtteranceID: "utt_clarify_1", StreamID: 1, Trigger: TriggerToggle, Audio: DefaultAudioFormat(),
	}, "req_clarify_1", "send status"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	// Mark user away after commit admission so speech is gated off and the
	// clarification falls back to text-only without running audio synthesis.
	res, err := sess.AdmitCommit(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: sess.Epoch(),
		UtteranceID: "utt_clarify_1", StreamID: 1,
		Disposition: InputDispositionCommit, Reason: InputEndStop,
	})
	if err != nil || res.Outcome != AdmitAdmitted {
		t.Fatalf("AdmitCommit: outcome=%v err=%v", res.Outcome, err)
	}
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: sess.Epoch(), Presence: PresenceAway,
	}); err != nil {
		t.Fatalf("HandleActivityUpdate(away): %v", err)
	}

	sess.RunQueuedTurns(context.Background(), nil, func(turn *CommittedTurn, err error) {
		if err != nil {
			t.Errorf("RunQueuedTurns(%s): %v", turn.UtteranceID, err)
		}
	})

	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("captured %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.EntryKind != DebugEntryDirectClarification {
		t.Errorf("EntryKind = %q, want %q", ev.EntryKind, DebugEntryDirectClarification)
	}
	if ev.IntendedSpeech.Source != IntendedSourceCaptionOnly {
		t.Errorf("IntendedSpeech.Source = %q, want %q", ev.IntendedSpeech.Source, IntendedSourceCaptionOnly)
	}
	if ev.ProviderOutputTranscript.Status != TaggedStatusSkipped {
		t.Fatalf("ProviderOutputTranscript.Status = %q, want %q (must not be empty when synthesis was bypassed)", ev.ProviderOutputTranscript.Status, TaggedStatusSkipped)
	}
	if ev.ProviderOutputTranscript.Reason != DebugReasonTextOnlyFallback {
		t.Errorf("ProviderOutputTranscript.Reason = %q, want %q", ev.ProviderOutputTranscript.Reason, DebugReasonTextOnlyFallback)
	}
	if ev.ProviderOutputTranscript.Text != nil {
		t.Errorf("ProviderOutputTranscript.Text = %q, want nil", *ev.ProviderOutputTranscript.Text)
	}
	if ev.ProviderOutputTranscript.ProviderFamily != "gemini" {
		t.Errorf("ProviderOutputTranscript.ProviderFamily = %q, want gemini", ev.ProviderOutputTranscript.ProviderFamily)
	}
	if ev.BrowserPlaybackStatus.SpeechPlayback.Status != PlaybackStatusSkipped || ev.BrowserPlaybackStatus.SpeechPlayback.Reason != DebugReasonTextOnlyFallback {
		t.Errorf("SpeechPlayback = %+v, want skipped (%s)", ev.BrowserPlaybackStatus.SpeechPlayback, DebugReasonTextOnlyFallback)
	}
}

func TestDebugTranscript_AttemptSeqClearedAndBounded(t *testing.T) {
	t.Run("cleared_on_nil_sink", func(t *testing.T) {
		sess, _ := newTranscriptSession(t, func(s string) string { return s })
		sink := newRecordingDebugSink()
		sess.SetDebugTranscriptSink(sink, nil)

		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_clear_1", Sender: "build-red", Project: "red",
			Summary: "Build passed.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		events := sink.snapshot()
		if len(events) != 1 || events[0].AttemptSeq != 1 {
			t.Fatalf("initial event = %+v, want 1 event with AttemptSeq=1", events)
		}

		sess.SetDebugTranscriptSink(nil, nil)
		sess.mu.Lock()
		gotLen := len(sess.debugAttemptSeq)
		sess.mu.Unlock()
		if gotLen != 0 {
			t.Fatalf("len(debugAttemptSeq) after SetDebugTranscriptSink(nil, nil) = %d, want 0", gotLen)
		}

		// Re-attaching a sink starts attempt numbering fresh for the same key.
		sink2 := newRecordingDebugSink()
		sess.SetDebugTranscriptSink(sink2, nil)
		sess.mu.Lock()
		seq := sess.nextDebugAttemptLocked(events[0].TurnGroupKey)
		sess.mu.Unlock()
		if seq != 1 {
			t.Fatalf("nextDebugAttemptLocked after nil sink = %d, want 1", seq)
		}
	})

	t.Run("cleared_on_close", func(t *testing.T) {
		sess, _ := newTranscriptSession(t, func(s string) string { return s })
		sink := newRecordingDebugSink()
		sess.SetDebugTranscriptSink(sink, nil)

		if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_close_1", Sender: "build-red", Project: "red",
			Summary: "Build passed.", FrameCount: 4,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		sess.mu.Lock()
		before := len(sess.debugAttemptSeq)
		sess.mu.Unlock()
		if before == 0 {
			t.Fatal("expected non-empty debugAttemptSeq before Close")
		}

		sess.Close()
		sess.mu.Lock()
		after := len(sess.debugAttemptSeq)
		sess.mu.Unlock()
		if after != 0 {
			t.Fatalf("len(debugAttemptSeq) after Close() = %d, want 0", after)
		}
	})

	t.Run("bounded_growth", func(t *testing.T) {
		const maxExpected = 1024
		sess, _ := newTranscriptSession(t, func(s string) string { return s })
		sess.mu.Lock()
		defer sess.mu.Unlock()

		for i := 0; i < maxExpected+500; i++ {
			key := fmt.Sprintf("turn_group_%d", i)
			if got := sess.nextDebugAttemptLocked(key); got != 1 {
				t.Fatalf("first attempt for %s = %d, want 1", key, got)
			}
			if len(sess.debugAttemptSeq) > maxExpected {
				t.Fatalf("len(debugAttemptSeq) = %d after %d keys, exceeds cap %d", len(sess.debugAttemptSeq), i+1, maxExpected)
			}
		}

		// Fill to exact cap and verify incrementing an existing key does not clear the map.
		clear(sess.debugAttemptSeq)
		for i := 0; i < maxExpected; i++ {
			sess.nextDebugAttemptLocked(fmt.Sprintf("cap_key_%d", i))
		}
		if got := sess.nextDebugAttemptLocked("cap_key_0"); got != 2 {
			t.Fatalf("incrementing existing key at cap = %d, want 2", got)
		}
		if len(sess.debugAttemptSeq) != maxExpected {
			t.Fatalf("len(debugAttemptSeq) after existing-key increment at cap = %d, want %d", len(sess.debugAttemptSeq), maxExpected)
		}
		// Inserting one more distinct key prunes before inserting.
		if got := sess.nextDebugAttemptLocked("cap_overflow_key"); got != 1 {
			t.Fatalf("overflow key attempt = %d, want 1", got)
		}
		if len(sess.debugAttemptSeq) != 1 {
			t.Fatalf("len(debugAttemptSeq) after cap overflow = %d, want 1", len(sess.debugAttemptSeq))
		}
	})
}

func TestDebugTranscript_EmptyPlaybackIDIgnored(t *testing.T) {
	sess, _ := newTranscriptSession(t, func(string) string { return "completely different spoken text" })
	sess.SetDebugTranscriptAllowed(true)
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
		Capabilities: []string{CapabilityDebugTranscriptV1},
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sink := newRecordingDebugSink()
	sess.SetDebugTranscriptSink(sink, nil)

	// Trigger a verify-rejected delayed reply whose captured entry has PlaybackID == "".
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_empty_pb", Sender: "build-red", Project: "red",
		Summary: "The build passed with zero errors.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("captured %d events, want 1", len(events))
	}
	if events[0].PlaybackID != "" {
		t.Fatalf("expected empty PlaybackID on verify-rejected reply, got %q", events[0].PlaybackID)
	}
	if events[0].BrowserPlaybackStatus.SpeechPlayback.Status != PlaybackStatusSkipped ||
		events[0].BrowserPlaybackStatus.SpeechPlayback.Reason != DebugReasonVerifyRejected {
		t.Fatalf("initial SpeechPlayback = %+v, want skipped (%s)", events[0].BrowserPlaybackStatus.SpeechPlayback, DebugReasonVerifyRejected)
	}

	// Send debug.playback.status with empty PlaybackID; must be ignored without
	// invoking UpdatePlaybackStatus or overwriting the unrelated entry.
	if err := sess.HandleDebugPlaybackStatus(DebugPlaybackStatusMessage{
		V: ProtocolVersion, Type: TypeDebugPlaybackStatus, Epoch: sess.Epoch(),
		PlaybackID: "", Generation: 1,
		SpeechPlayback: PlaybackStatusFailed, Reason: DebugPlaybackReasonAudioContextFailed,
	}); err != nil {
		t.Fatalf("HandleDebugPlaybackStatus(empty playback_id): %v", err)
	}

	sink.mu.Lock()
	updateCount := len(sink.updates)
	sink.mu.Unlock()
	if updateCount != 0 {
		t.Fatalf("expected 0 UpdatePlaybackStatus calls for empty playback_id, got %d", updateCount)
	}
	after := sink.snapshot()[0].BrowserPlaybackStatus.SpeechPlayback
	if after.Status != PlaybackStatusSkipped || after.Reason != DebugReasonVerifyRejected {
		t.Fatalf("SpeechPlayback was overwritten to %+v, want skipped (%s)", after, DebugReasonVerifyRejected)
	}
}

type genDebugSink struct {
	*recordingDebugSink
	gen atomic.Uint64
}

func (g *genDebugSink) CaptureGeneration() uint64 { return g.gen.Load() }

func TestDebugTranscript_EventsCarryAdmissionCaptureGeneration(t *testing.T) {
	sess, _ := newTranscriptSession(t, func(s string) string { return s })
	sink := &genDebugSink{recordingDebugSink: newRecordingDebugSink()}
	sess.SetDebugTranscriptSink(sink, nil)

	emit := func(ev TurnCaptureEvent) {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		sess.emitDebugEventLocked(ev)
	}
	stamp := func(turnID, gen uint64) {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		sess.stampDebugTurnLocked(turnID, gen)
	}

	stamp(1, 0) // input.start accepted while no capture was active
	stamp(2, 3) // input.start accepted under capture generation 3
	sink.gen.Store(4)
	emit(TurnCaptureEvent{EntryKind: DebugEntryOrdinaryTurn, TurnID: 1})
	emit(TurnCaptureEvent{EntryKind: DebugEntryOrdinaryTurn, TurnID: 2})
	emit(TurnCaptureEvent{EntryKind: DebugEntryOrdinaryTurn, TurnID: 99}) // never admitted via this sink
	emit(TurnCaptureEvent{EntryKind: DebugEntryDelayedReply})             // no turn and no operation binding
	emit(TurnCaptureEvent{EntryKind: DebugEntryDelayedReply, CaptureGen: 3})

	got := sink.snapshot()
	want := []uint64{0, 3, 0, 0, 3}
	if len(got) != len(want) {
		t.Fatalf("events = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].CaptureGen != w {
			t.Errorf("event %d CaptureGen = %d, want %d", i, got[i].CaptureGen, w)
		}
	}
}

// A capture that starts, or is replaced, in the middle of an utterance must
// not claim that utterance: the generation is sampled at input.start.
func TestDebugTranscript_TurnBindsToInputStartGeneration(t *testing.T) {
	h := newQueueHarness(t, SessionConfig{}, []string{CapabilityAutoTurns})
	sink := &genDebugSink{recordingDebugSink: newRecordingDebugSink()}
	h.sess.SetDebugTranscriptSink(sink, nil)
	turnGen := func(turnID uint64) uint64 {
		h.sess.mu.Lock()
		defer h.sess.mu.Unlock()
		return h.sess.debugTurnGen[turnID]
	}

	// Ordering 1: started with capture off, capture B begins before input.end.
	h.capture(t, "u1", 1, 0x11, 8)
	sink.gen.Store(5)
	if r := h.commit(t, "u1", 1); r.Outcome != AdmitAdmitted {
		t.Fatalf("outcome = %s", r.Outcome)
	}
	if g := turnGen(1); g != 0 {
		t.Fatalf("turn begun before capture got generation %d, want 0 (no backfill)", g)
	}

	// Ordering 2: started under capture 5, replaced by capture 6 before input.end.
	h.capture(t, "u2", 2, 0x22, 8)
	sink.gen.Store(6)
	if r := h.commit(t, "u2", 2); r.Outcome != AdmitAdmitted {
		t.Fatalf("outcome = %s", r.Outcome)
	}
	if g := turnGen(2); g != 5 {
		t.Fatalf("turn got generation %d, want 5 (its input.start capture)", g)
	}

	// Positive control: started and ended under 6.
	h.capture(t, "u3", 3, 0x33, 8)
	if r := h.commit(t, "u3", 3); r.Outcome != AdmitAdmitted {
		t.Fatalf("outcome = %s", r.Outcome)
	}
	if g := turnGen(3); g != 6 {
		t.Fatalf("turn got generation %d, want 6", g)
	}
}

type blockingSynthProvider struct {
	*transcriptProvider
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingSynthProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, string, error) {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.transcriptProvider.SynthesizeSpeechWithTranscript(ctx, refID, text, f, n)
}

// Reply outcomes have no turn: they bind to the capture in force when the
// reply operation started, not the one active when synthesis finishes.
func TestDebugTranscript_ReplyOutcomeBindsAtOperationStart(t *testing.T) {
	prov := &blockingSynthProvider{
		transcriptProvider: &transcriptProvider{SimProvider: NewSimProvider(), transcript: func(s string) string { return s }},
		entered:            make(chan struct{}),
		release:            make(chan struct{}),
	}
	sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID: "vs_opbind", CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout: 30 * time.Second, Clock: newFakeClock().Now,
	})
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sink := &genDebugSink{recordingDebugSink: newRecordingDebugSink()}
	sink.gen.Store(3) // capture A
	sess.SetDebugTranscriptSink(sink, nil)

	done := make(chan error, 1)
	go func() {
		done <- sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "msg_a", Sender: "build-red", Project: "red", Summary: "Build passed.", FrameCount: 4,
		})
	}()
	<-prov.entered
	sink.gen.Store(4) // A deleted, capture B started while synthesis is held
	close(prov.release)
	if err := <-done; err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	evs := sink.snapshot()
	if len(evs) == 0 {
		t.Fatal("expected a reply outcome event")
	}
	for _, ev := range evs {
		if ev.CaptureGen != 3 {
			t.Fatalf("held reply carried generation %d, want 3 (operation start); it must not be claimed by 4", ev.CaptureGen)
		}
	}
	pbID := evs[0].PlaybackID

	// Reconnect resume of that playback keeps its original generation, and a
	// playback this capture never recorded stays unbound.
	sess.mu.Lock()
	sess.recordDebugReconnectResumeLocked(&activePlaybackState{PlaybackID: pbID, Generation: 1, MessageIDs: []string{"msg_a"}})
	sess.recordDebugReconnectResumeLocked(&activePlaybackState{PlaybackID: "pb_unknown", Generation: 1, MessageIDs: []string{"msg_x"}})
	sess.mu.Unlock()
	evs = sink.snapshot()
	var resume []TurnCaptureEvent
	for _, ev := range evs {
		if ev.EntryKind == DebugEntryReconnectResume {
			resume = append(resume, ev)
		}
	}
	if len(resume) != 2 || pbID == "" {
		t.Fatalf("resume events = %d (pbID %q)", len(resume), pbID)
	}
	if resume[0].CaptureGen != 3 || resume[1].CaptureGen != 0 {
		t.Fatalf("resume generations = %d,%d want 3,0", resume[0].CaptureGen, resume[1].CaptureGen)
	}

	// Positive control: after the first playback completes, a fresh reply
	// started under B is bound to B.
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: sess.Epoch(), PlaybackID: pbID,
		Generation: evs[0].Generation, Seq: 3, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck: %v", err)
	}
	if err := sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "msg_b", Sender: "build-red", Project: "red", Summary: "Tests passed.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply (B): %v", err)
	}
	var sawB bool
	for _, ev := range sink.snapshot() {
		if ev.MessageID == "msg_b" {
			sawB = true
			if ev.CaptureGen != 4 {
				t.Fatalf("fresh reply generation = %d, want 4", ev.CaptureGen)
			}
		}
	}
	if !sawB {
		t.Fatal("fresh reply under B was not recorded")
	}
}

func TestEmitDebugTranscriptStateAtEpoch_RejectsStaleEpoch(t *testing.T) {
	sess := NewSession(NewSimProvider(), NewSimDispatcher(defaultTestAgents()), SessionConfig{
		SessionID:          "vs_epoch_fence",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              newFakeClock().Now,
	})
	sess.SetDebugTranscriptAllowed(true)
	hello := SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb,
		Audio: DefaultAudioFormat(), RequestedCreditWindow: DefaultCreditWindowFrames,
		Capabilities: []string{CapabilityDebugTranscriptV1},
	}
	ready1, err := sess.HandleHello(context.Background(), hello)
	if err != nil || !ready1.DebugTranscriptV1 {
		t.Fatalf("hello 1: %v negotiated=%v", err, ready1.DebugTranscriptV1)
	}
	oldEpoch := ready1.Epoch
	if ok, err := sess.EmitDebugTranscriptStateAtEpoch(oldEpoch, false, "", "", DebugStopReasonNone); err != nil || !ok {
		t.Fatalf("current epoch emit: ok=%v err=%v", ok, err)
	}
	sess.Disconnect()
	hello.SessionID = "vs_epoch_fence"
	ready2, err := sess.HandleHello(context.Background(), hello)
	if err != nil || ready2.Epoch == oldEpoch {
		t.Fatalf("hello 2: %v epoch %d vs %d", err, ready2.Epoch, oldEpoch)
	}
	ok, err := sess.EmitDebugTranscriptStateAtEpoch(oldEpoch, true, "2026-12-23T05:30:00Z", "", DebugStopReasonNone)
	if err != nil || ok {
		t.Fatalf("stale epoch emit: ok=%v err=%v, want ok=false", ok, err)
	}
	for _, m := range sess.OutboundMessages() {
		if st, isState := m.(DebugTranscriptStateMessage); isState && st.Epoch == ready2.Epoch {
			t.Fatal("stale-epoch emitter published into the new epoch")
		}
	}
	if ok, err := sess.EmitDebugTranscriptStateAtEpoch(ready2.Epoch, true, "2026-12-23T05:30:00Z", "", DebugStopReasonNone); err != nil || !ok {
		t.Fatalf("new epoch emit: ok=%v err=%v", ok, err)
	}
}
