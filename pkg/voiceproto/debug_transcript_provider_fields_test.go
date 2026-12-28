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
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Synthetic provider-field coverage for the opt-in debug transcript
// (ptone/scion#12597) with the Live exclusions (ptone/scion#12763) intact.
// Offline only: fake providers, no capture default changes, no live calls.

// providerFieldsJSON marshals v for substring checks.
func providerFieldsJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func TestDebugProviderFields_BuildStatusMatrix(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		support    bool
		verify     VerifyOutcome
		override   InvariantOverrideState
		wantStatus TaggedStatus
		wantReason string
		wantText   *string
		wantVerify VerifyOutcome
		wantOver   InvariantOverrideState
	}{
		{name: "faithful", raw: "  Tests passed.  ", support: true, verify: VerifyOutcomeOK,
			wantStatus: TaggedStatusOK, wantText: ptrString("Tests passed."), wantVerify: VerifyOutcomeOK, wantOver: InvariantOverrideNone},
		{name: "answered_instead_of_read", raw: "Sure, go ahead.", support: true, verify: VerifyOutcomeMismatch,
			wantStatus: TaggedStatusOK, wantText: ptrString("Sure, go ahead."), wantVerify: VerifyOutcomeMismatch, wantOver: InvariantOverrideNone},
		{name: "partial", raw: "Tests pa", support: true, verify: VerifyOutcomePartial,
			wantStatus: TaggedStatusPartial, wantReason: DebugReasonTranscriptPartial, wantText: ptrString("Tests pa"), wantVerify: VerifyOutcomePartial, wantOver: InvariantOverrideNone},
		{name: "empty_whitespace", raw: " \n\t", support: true, verify: VerifyOutcomeMissing,
			wantStatus: TaggedStatusEmpty, wantReason: DebugReasonProviderEmpty, wantVerify: VerifyOutcomeMissing, wantOver: InvariantOverrideNone},
		{name: "unsupported_ignores_raw", raw: "must not be recorded", support: false, verify: "",
			wantStatus: TaggedStatusUnavailable, wantReason: DebugReasonProviderUnsupported, wantVerify: VerifyOutcomeUnavailable, wantOver: InvariantOverrideNone},
		{name: "override_kept", raw: "provider raw", support: true, verify: VerifyOutcomeSkipped, override: InvariantOverrideOverridden,
			wantStatus: TaggedStatusOK, wantText: ptrString("provider raw"), wantVerify: VerifyOutcomeSkipped, wantOver: InvariantOverrideOverridden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := BuildProviderOutputTranscript(tc.raw, tc.support, tc.verify, tc.override, "openai", "")
			if f.Status != tc.wantStatus || f.Reason != tc.wantReason {
				t.Fatalf("status/reason = %q/%q, want %q/%q", f.Status, f.Reason, tc.wantStatus, tc.wantReason)
			}
			switch {
			case tc.wantText == nil && f.Text != nil:
				t.Fatalf("Text = %q, want nil", *f.Text)
			case tc.wantText != nil && (f.Text == nil || *f.Text != *tc.wantText):
				t.Fatalf("Text = %v, want %q", f.Text, *tc.wantText)
			}
			if f.VerifyOutcome != tc.wantVerify || f.InvariantOverride != tc.wantOver {
				t.Fatalf("verify/override = %q/%q, want %q/%q", f.VerifyOutcome, f.InvariantOverride, tc.wantVerify, tc.wantOver)
			}
			if f.ProviderFamily != "openai" {
				t.Fatalf("ProviderFamily = %q, want openai", f.ProviderFamily)
			}
			if tc.raw != "" && !tc.support && strings.Contains(providerFieldsJSON(t, f), tc.raw) {
				t.Fatalf("unsupported provider field leaked raw text: %s", providerFieldsJSON(t, f))
			}
		})
	}
}

func ptrString(s string) *string { return &s }

// The provider field serializes only the allowlisted keys: no raw wire
// payload, audio, or credential-shaped key can ride along.
func TestDebugProviderFields_WireShapeAllowlist(t *testing.T) {
	f := BuildProviderOutputTranscript("Sure, go ahead.", true, VerifyOutcomeMismatch, InvariantOverrideNone, "gemini", "")
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(providerFieldsJSON(t, f)), &m); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"status": true, "reason": true, "text": true, "truncated": true,
		"verify_outcome": true, "invariant_override": true, "provider_family": true}
	for k := range m {
		if !allowed[k] {
			t.Errorf("unexpected provider_output_transcript key %q", k)
		}
	}
	for _, k := range []string{"status", "text", "truncated", "verify_outcome", "invariant_override", "provider_family"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing provider_output_transcript key %q", k)
		}
	}
}

// The provider family comes from ProviderFamilyReporter and is recorded
// faithfully on the event alongside the faithful transcript.
func TestDebugProviderFields_ProviderFamilyRecorded(t *testing.T) {
	const intended = "Want to hear 2 more replies?"
	for _, tc := range []struct {
		name   string
		family string
		want   string
	}{{"reporter", "openai", "openai"}, {"sim_default", "", "simulator"}} {
		t.Run(tc.name, func(t *testing.T) {
			sess, tp := newTranscriptSession(t, func(text string) string { return text })
			fam := tc.family
			sink := newRecordingDebugSink()
			sess.SetDebugTranscriptSink(sink, nil)
			if fam != "" {
				sess.provider = &familyTranscriptProvider{transcriptProvider: tp, family: fam}
			}
			if err := sess.DeliverDelayedReply(t.Context(), IncomingReply{
				MessageID: "msg_family", Sender: "build-red", Project: "red", Summary: intended, FrameCount: 4,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			evs := sink.snapshot()
			if len(evs) != 1 {
				t.Fatalf("events = %d, want 1", len(evs))
			}
			pf := evs[0].ProviderOutputTranscript
			if pf.ProviderFamily != tc.want {
				t.Errorf("ProviderFamily = %q, want %q", pf.ProviderFamily, tc.want)
			}
			spoken := evs[0].IntendedSpeech.Text
			if pf.Status != TaggedStatusOK || pf.Text == nil || spoken == nil || *pf.Text != *spoken || !strings.Contains(*spoken, intended) {
				t.Errorf("provider field = %+v, want faithful ok copy of the synthesis input containing %q", pf, intended)
			}
			if pf.VerifyOutcome != VerifyOutcomeOK {
				t.Errorf("VerifyOutcome = %q, want ok", pf.VerifyOutcome)
			}
		})
	}
}

type familyTranscriptProvider struct {
	*transcriptProvider
	family string
}

func (p *familyTranscriptProvider) ProviderFamily() string { return p.family }

// The display-only "Audio unavailable." status and the fixed receipt caption
// are never recorded as intended speech or provider transcript, for every way
// the selected provider can fail to speak, and nothing is inferred from them.
func TestDebugProviderFields_AudioUnavailableNeverCaptured(t *testing.T) {
	cases := map[string]Provider{
		"no_transcript":   &fixedPlanProvider{plan: ProviderPlan{}},
		"mismatched_ts":   &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: ProviderPlan{}}, transcript: func(string) string { return "Everything is fine." }},
		"synthesis_error": &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: ProviderPlan{}}, err: errors.New("upstream down")},
		"empty_ts":        &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: ProviderPlan{}}, transcript: func(string) string { return "" }},
	}
	for name, prov := range cases {
		t.Run(name, func(t *testing.T) {
			sess, _, ready := newDirectAnswersTestSessionRaw(t, prov, true)
			sink := newRecordingDebugSink()
			sess.SetDebugTranscriptSink(sink, nil)
			commitDirectTurn(t, sess, ready.Epoch, "utt_pf", "req_pf", "What is the weather?")

			// Guard against a vacuous pass: the status really was shown.
			shown := false
			msgs, _ := sess.DrainOutbound()
			for _, m := range msgs {
				if c, ok := m.(CaptionUpdateMessage); ok && strings.Contains(c.Text, AudioUnavailableText) {
					shown = true
				}
			}
			if !shown {
				t.Fatalf("scenario did not show %q; test is vacuous", AudioUnavailableText)
			}

			// Known recording gap: the no-dispatch caption-only path records no
			// debug event at all, so the field assertions below never run
			// here. Pin that explicitly so a future recording change must
			// revisit this test instead of silently passing.
			if n := len(sink.snapshot()); n != 0 {
				t.Fatalf("no-dispatch caption-only path recorded %d events, want 0 (recording gap); extend the field assertions", n)
			}
		})
	}
}

// A recorded event on a turn that really showed "Audio unavailable.": the
// verified recall answer whose synthesis fails. The event is non-empty, the
// display-only status is excluded, and the provider transcript is never
// inferred from the caption or the intended speech.
func TestDebugProviderFields_RecordedEventExcludesAudioUnavailable(t *testing.T) {
	r := newRecoveryRig(t, etaFacts(), verifiedAnswerText, CapabilityDebugTranscriptV1)
	sink := failVerifiedSynthesis(r, nil)
	msgs := r.ask(t)

	caps := assistantCaptions(msgs)
	if len(caps) != 2 || caps[1] != AudioUnavailableText {
		t.Fatalf("captions = %q, want the answer then %q (non-vacuity)", caps, AudioUnavailableText)
	}
	events := sink.snapshot()
	if len(events) == 0 {
		t.Fatal("no debug event recorded for the caption-only recall turn")
	}
	for _, ev := range events {
		raw := providerFieldsJSON(t, ev)
		if strings.Contains(raw, AudioUnavailableText) {
			t.Errorf("event contains display-only %q: %s", AudioUnavailableText, raw)
		}
		pf := ev.ProviderOutputTranscript
		// Observation (not asserted as a defect): the event carries the
		// model's own raw output transcript (recoveryModelTranscript) even
		// though no audio played. It is the provider's text, never the
		// caption, the intended speech, or the status; verification is
		// "skipped", so it is not presented as verified speech.
		if pf.Text == nil || *pf.Text != recoveryModelTranscript {
			t.Errorf("provider transcript = %v, want the provider's own raw transcript %q", pf.Text, recoveryModelTranscript)
		}
		if ev.IntendedSpeech.Text != nil && pf.Text != nil && *pf.Text == *ev.IntendedSpeech.Text {
			t.Errorf("provider transcript copied from intended speech: %s", raw)
		}
		if pf.VerifyOutcome != VerifyOutcomeSkipped {
			t.Errorf("VerifyOutcome = %q, want skipped (no audio was verified)", pf.VerifyOutcome)
		}
		if ev.IntendedSpeech.Source == IntendedSourceCaptionOnly && pf.VerifyOutcome == VerifyOutcomeOK {
			t.Errorf("caption-only turn marked verified: %s", raw)
		}
		if ev.BrowserPlaybackStatus.SpeechPlayback.Status == PlaybackStatusOK && ev.BrowserPlaybackStatus.PlaybackAckReceived {
			t.Errorf("playback recorded as heard for a turn with no audio: %s", raw)
		}
	}
}

// Default-off: a session with no sink, or the noop sink, records nothing and
// the unavailable status path works unchanged.
func TestDebugProviderFields_DefaultOffRecordsNothing(t *testing.T) {
	sess, _ := newTranscriptSession(t, func(text string) string { return "SENTINEL_PROVIDER_DEFAULT_OFF" })
	if sess.debugSink != nil {
		t.Fatalf("new session has a debug sink by default: %T", sess.debugSink)
	}
	sess.SetDebugTranscriptSink(NoopDebugTranscriptSink{}, nil)
	if err := sess.DeliverDelayedReply(t.Context(), IncomingReply{
		MessageID: "msg_off", Sender: "build-red", Project: "red", Summary: "Tests passed.", FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	for _, ev := range sess.Timeline() {
		if strings.Contains(ev.Detail, "SENTINEL_PROVIDER_DEFAULT_OFF") {
			t.Errorf("provider transcript leaked into timeline: %+v", ev)
		}
	}
}
