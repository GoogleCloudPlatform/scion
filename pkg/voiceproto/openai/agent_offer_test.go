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

// Through the real OpenAI adapter with audio-only turns (no injected
// transcript): final input evidence supplies the words, so the offer is
// armed, a spoken "yes" reaches it even when the model answers with a send
// proposal, and nothing is sent in either confirmation mode.
func TestOpenAIAgentOffer_SpokenYesViaFinalEvidenceNeverSends(t *testing.T) {
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			m := &spokenMock{turns: []spokenMockTurn{
				{evidence: "What is the weather?"},
				{evidence: "yes", tool: adapterTool},
			}}
			r := newSpokenAdapterRig(t, mode, m)
			r.speak()
			first := r.playOut()
			if first.caption != voiceproto.NoDispatchUnsupportedText {
				t.Fatalf("first caption = %q, want the offer line", first.caption)
			}
			r.advance(spoken.DefaultConfig().EchoTail + 50*time.Millisecond)
			r.speak()
			second := r.playOut()
			if second.caption != voiceproto.NoDispatchOfferAskText {
				t.Fatalf("second caption = %q, want the recipient-and-wording prompt", second.caption)
			}
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs, want 0", n)
			}
			if r.sess.SpokenPending() {
				t.Fatal("a spoken send is pending, want none")
			}
		})
	}
}

// Through the real OpenAI adapter: when the selected provider's speech does
// not verify (no transcript, or a different one), the no-dispatch line is
// shown marked "Audio unavailable." with no playback and no audio from any
// other source, and nothing is sent.
func TestOpenAINoDispatch_UnverifiedSpeechIsCaptionMarkedAudioUnavailable(t *testing.T) {
	for name, tr := range map[string]func(string) string{
		"absent_transcript":    func(string) string { return "" },
		"different_transcript": func(string) string { return "Everything is done." },
	} {
		t.Run(name, func(t *testing.T) {
			m := &spokenMock{turns: []spokenMockTurn{{evidence: "What is the weather?"}}, synthTranscript: tr}
			r := newSpokenAdapterRig(t, spoken.ModeOff, m)
			r.speak()
			h, played := r.listen()
			if played || len(h.frames) != 0 {
				t.Fatalf("unverified provider speech reached the client: played=%v frames=%d", played, len(h.frames))
			}
			if want := voiceproto.NoDispatchUnsupportedText + voiceproto.NoDispatchAudioUnavailableSuffix; h.caption != want {
				t.Fatalf("caption = %q, want %q", h.caption, want)
			}
			if n := len(r.disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs, want 0", n)
			}
			if n := r.synthCount(); n != 1 {
				t.Fatalf("synthesis requests = %d, want exactly one (no retry, no second source)", n)
			}
		})
	}
}
