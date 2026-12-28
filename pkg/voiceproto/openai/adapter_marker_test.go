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

package openai

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Through the real OpenAI adapter and its scripted Realtime server: the
// no-dispatch line is heard as the selected adapter's own synthesis. Every
// frame carries that synthesis marker, in order, with no other source's audio.
func TestOpenAIAdapterMarker_SelectedSpeechFramesCarryAdapterMarker(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{{evidence: "What is the weather?"}}}
	r := newSpokenAdapterRig(t, spoken.ModeOff, m)
	r.speak()
	h := r.playOut()
	if h.caption != voiceproto.NoDispatchUnsupportedText {
		t.Fatalf("caption = %q, want the fixed no-dispatch line", h.caption)
	}
	text, tag := r.synth(1)
	if text != voiceproto.NoDispatchUnsupportedText {
		t.Fatalf("synthesis asked for %q, want the fixed line", text)
	}
	assertAudio(t, h, tag)
	if h.total != len(h.frames) {
		t.Fatalf("heard %d of %d frames", len(h.frames), h.total)
	}
	if n := r.synthCount(); n != 1 || len(r.disp.SentDMs()) != 0 {
		t.Fatalf("synthesis=%d dms=%d, want 1 and 0", n, len(r.disp.SentDMs()))
	}
}

// OpenAI verifies spoken input from final input-audio transcription, so a
// verified send is supported here (unlike Gemini): the readback and the
// receipt are each the adapter's own synthesis and carry distinct markers.
func TestOpenAIAdapterMarker_VerifiedSendReadbackAndReceiptMarkers(t *testing.T) {
	m := &spokenMock{turns: []spokenMockTurn{
		{evidence: adapterSpokenRequest, tool: adapterTool},
		{evidence: "send it"},
	}}
	r := newSpokenAdapterRig(t, spoken.ModeOn, m)
	r.speak()
	rb := r.playOut()
	_, rbTag := r.synth(1)
	assertAudio(t, rb, rbTag)
	r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
	r.speak()
	r.onlyTarget("the build passed")
	rc := r.playOut()
	_, rcTag := r.synth(2)
	assertAudio(t, rc, rcTag)
	if rbTag == rcTag {
		t.Fatal("readback and receipt must carry distinct markers")
	}
	if n := r.synthCount(); n != 2 {
		t.Fatalf("synthesis requests = %d, want 2 (no other source)", n)
	}
}

// When the selected OpenAI server's synthesis cannot be verified, nothing from
// any other source is heard: the truthful line is captioned once marked
// unavailable, with no playback ID, no playback and no frames.
func TestOpenAIAdapterMarker_UnverifiedSynthesisIsCaptionOnlyWithNoFallback(t *testing.T) {
	for name, tr := range map[string]func(string) string{
		"absent_transcript":    func(string) string { return "" },
		"different_transcript": func(string) string { return "Everything is done." },
	} {
		t.Run(name, func(t *testing.T) {
			m := &spokenMock{turns: []spokenMockTurn{{evidence: "What is the weather?"}}, synthTranscript: tr}
			r := newSpokenAdapterRig(t, spoken.ModeOff, m)
			r.speak()
			msgs, frames := r.sess.DrainOutbound()
			var captions []voiceproto.CaptionUpdateMessage
			for _, msg := range msgs {
				switch v := msg.(type) {
				case voiceproto.PlaybackStartMessage:
					t.Fatalf("unexpected playback start: %+v", v)
				case voiceproto.CaptionUpdateMessage:
					if v.Speaker == voiceproto.CaptionSpeakerAssistant {
						captions = append(captions, v)
					}
				case voiceproto.SessionErrorMessage:
					t.Fatalf("unexpected session.error: %+v", v)
				}
			}
			if want := voiceproto.NoDispatchUnsupportedText + voiceproto.NoDispatchAudioUnavailableSuffix; len(captions) != 1 || captions[0].Text != want || captions[0].PlaybackID != "" {
				t.Fatalf("captions = %+v, want exactly one %q with no playback ID", captions, want)
			}
			if len(frames) != 0 || len(r.disp.SentDMs()) != 0 {
				t.Fatalf("frames=%d dms=%d, want 0", len(frames), len(r.disp.SentDMs()))
			}
			if n := r.synthCount(); n != 1 {
				t.Fatalf("synthesis requests = %d, want exactly one (no retry, no second source)", n)
			}
		})
	}
}
