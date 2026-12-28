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
