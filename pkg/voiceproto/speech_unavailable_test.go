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
	"testing"
)

// verifiedSpeechProvider is a selected provider whose synthesis reports the
// transcript of what it says: the text asked for (faithful), or transcript(text).
type verifiedSpeechProvider struct {
	Provider
	transcript func(text string) string
	err        error
	asked      []string
	// marker fills every synthesized frame so a test can tell whose audio it
	// heard (0 means leave the provider's own bytes).
	marker byte
}

func (p *verifiedSpeechProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, n int) ([][]byte, string, error) {
	p.asked = append(p.asked, text)
	if p.err != nil {
		return nil, "", p.err
	}
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, 3)
	if err != nil {
		return nil, "", err
	}
	if p.marker != 0 {
		for _, f := range frames {
			for i := range f {
				f[i] = p.marker
			}
		}
	}
	tr := text
	if p.transcript != nil {
		tr = p.transcript(text)
	}
	return frames, tr, nil
}

// withVerifiedSpeech makes prov a faithful selected speech provider.
func withVerifiedSpeech(prov Provider) *verifiedSpeechProvider {
	return &verifiedSpeechProvider{Provider: prov}
}

// speechUnavailableOutcome runs one no-answer turn on a session whose provider
// cannot safely speak and returns what the client observed.
func speechUnavailableOutcome(t *testing.T, speaker Provider) (noSilentOutcome, []SessionErrorMessage, *SimDispatcher, *Session) {
	t.Helper()
	sess, disp, ready := newDirectAnswersTestSessionRaw(t, speaker, true)
	commitDirectTurn(t, sess, ready.Epoch, "utt_unavail", "req_unavail", "What is the weather?")
	var o noSilentOutcome
	var errs []SessionErrorMessage
	msgs, frames := sess.DrainOutbound()
	o.frames = len(frames)
	for _, m := range msgs {
		switch v := m.(type) {
		case CaptionUpdateMessage:
			o.captions = append(o.captions, v)
		case PlaybackStartMessage:
			o.starts = append(o.starts, v)
		case SessionErrorMessage:
			errs = append(errs, v)
		case ToolResultMessage:
			t.Fatalf("unexpected tool.result: %+v", v)
		}
	}
	return o, errs, disp, sess
}

// Only the selected provider may speak: when it cannot (no transcript to
// verify, a different transcript, or a synthesis error) the line is a caption
// plus a speech-unavailable signal, with no audio from any other source and no
// send.
func TestNoSilentTurn_SelectedProviderCannotSpeak_CaptionAndSpeechUnavailable(t *testing.T) {
	cases := map[string]Provider{
		"no_transcript":       &fixedPlanProvider{plan: ProviderPlan{}},
		"mismatched_ts":       &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: ProviderPlan{}}, transcript: func(string) string { return "Everything is fine." }},
		"synthesis_error":     &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: ProviderPlan{}}, err: errors.New("upstream down")},
		"empty_transcript_ts": &verifiedSpeechProvider{Provider: &fixedPlanProvider{plan: ProviderPlan{}}, transcript: func(string) string { return "" }},
	}
	for name, prov := range cases {
		t.Run(name, func(t *testing.T) {
			o, errs, disp, sess := speechUnavailableOutcome(t, prov)
			if len(o.captions) != 1 || o.captions[0].Text != NoDispatchUnsupportedText+NoDispatchAudioUnavailableSuffix {
				t.Fatalf("captions = %+v, want exactly the truthful line marked Audio unavailable", o.captions)
			}
			if o.frames != 0 || len(o.starts) != 0 || o.captions[0].PlaybackID != "" {
				t.Fatalf("no audio may play when the selected provider cannot speak: frames=%d starts=%d", o.frames, len(o.starts))
			}
			if len(errs) != 0 {
				t.Fatalf("errors = %+v, want none: the caption status is the only signal (no extra alert or card failure)", errs)
			}
			if n := len(disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs, want 0", n)
			}
			found := false
			for _, ev := range sess.Timeline() {
				if ev.Kind == TimelineSpeechFailed {
					found = true
				}
			}
			if !found {
				t.Fatal("timeline lacks a speech_failed entry")
			}
		})
	}
}

func TestNoSilentTurn_SelectedProviderSpeaksWhenAvailable(t *testing.T) {
	prov := withVerifiedSpeech(&fixedPlanProvider{plan: ProviderPlan{}})
	o, errs, disp, _ := speechUnavailableOutcome(t, prov)
	if len(errs) != 0 || len(disp.SentDMs()) != 0 {
		t.Fatalf("errors=%+v sends=%d", errs, len(disp.SentDMs()))
	}
	if len(o.captions) != 1 || o.captions[0].Text != NoDispatchUnsupportedText || len(o.starts) != 1 || o.frames == 0 || o.captions[0].PlaybackID != o.starts[0].PlaybackID {
		t.Fatalf("selected provider did not speak the caption: %+v starts=%d frames=%d", o.captions, len(o.starts), o.frames)
	}
	if len(prov.asked) != 1 || prov.asked[0] != NoDispatchUnsupportedText {
		t.Fatalf("provider was asked to say %q, want exactly the caption", prov.asked)
	}
}

// The audio heard is the selected provider's own synthetic marker, nothing
// else, and the turn sends nothing.
func TestNoSilentTurn_OnlySelectedProviderAudioIsHeard(t *testing.T) {
	const marker = 0x5A
	prov := withVerifiedSpeech(&fixedPlanProvider{plan: ProviderPlan{}})
	prov.marker = marker
	sess, disp, ready := newDirectAnswersTestSessionRaw(t, prov, true)
	commitDirectTurn(t, sess, ready.Epoch, "utt_marker", "req_marker", "What is the weather?")
	_, frames := sess.DrainOutbound()
	if len(frames) == 0 {
		t.Fatal("selected provider did not speak")
	}
	for i, f := range frames {
		for _, b := range f.Payload {
			if b != marker {
				t.Fatalf("frame %d carries a byte that is not the selected provider's marker", i)
			}
		}
	}
	if len(prov.asked) != 1 || len(disp.SentDMs()) != 0 {
		t.Fatalf("provider calls=%d sends=%d, want 1 and 0", len(prov.asked), len(disp.SentDMs()))
	}
}

// A muted or away user gets the plain caption: deliberate silence is not
// reported as unavailable audio, and the provider is never asked to speak.
func TestNoSilentTurn_AwayCaptionIsNotMarkedAudioUnavailable(t *testing.T) {
	r := runNoSilentEvidenceTurn(t, &InputEvidence{Text: "what a nice day", Final: true, Source: "sim"}, func(sess *Session) {
		if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: sess.epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("away: %v", err)
		}
	})
	o := r.observe()
	if len(o.captions) != 1 || o.captions[0].Text != NoDispatchUnclearIntentText {
		t.Fatalf("captions = %+v, want the plain line without an audio-unavailable mark", o.captions)
	}
}

// A refused playback gate (for example a lost playback lease) means the
// selected provider cannot speak here: same single status, no session.error,
// no audio, no send.
func TestNoSilentTurn_PlaybackGateDenied_CaptionMarkedUnavailable(t *testing.T) {
	prov := withVerifiedSpeech(&fixedPlanProvider{plan: ProviderPlan{}})
	sess, disp, ready := newDirectAnswersTestSessionRaw(t, prov, true)
	sess.SetPlaybackGate(func(context.Context) bool { return false })
	commitDirectTurn(t, sess, ready.Epoch, "utt_gate", "req_gate", "What is the weather?")
	msgs, frames := sess.DrainOutbound()
	var caps []CaptionUpdateMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case CaptionUpdateMessage:
			caps = append(caps, v)
		case SessionErrorMessage:
			t.Fatalf("unexpected session.error: %+v", v)
		case PlaybackStartMessage:
			t.Fatalf("unexpected playback: %+v", v)
		}
	}
	want := NoDispatchUnsupportedText + NoDispatchAudioUnavailableSuffix
	if len(caps) != 1 || caps[0].Text != want || caps[0].PlaybackID != "" || len(frames) != 0 {
		t.Fatalf("captions=%+v frames=%d, want one caption %q and no audio", caps, len(frames), want)
	}
	if n := len(disp.SentDMs()); n != 0 {
		t.Fatalf("sent %d DMs, want 0", n)
	}
}
