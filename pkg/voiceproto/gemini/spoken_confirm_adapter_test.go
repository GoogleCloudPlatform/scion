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

package gemini

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

type geminiFixedAuthority struct{ t spoken.Triple }

func (a geminiFixedAuthority) ReadTriple(context.Context, string) (spoken.Triple, error) {
	return a.t, nil
}

// Through the real Gemini adapter (scripted Live WebSocket with a model tool
// call for a clear request): Gemini cannot independently verify spoken input,
// so neither confirmation mode ever dispatches, offers a readback or leaves a
// pending request, and the user is told nothing was sent.
func TestGeminiSpokenConfirm_FailsClosedInBothModes(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true}}
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		t.Run(string(mode), func(t *testing.T) {
			_, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
				Text: "Tell Build in Atlas the test passed", Mode: providertest.EvidenceBeforeTool,
			}, "build", "atlas", "the test passed")
			adapter, err := NewAdapter(Config{EndpointURL: wsURL, CredentialLookup: StaticCredentialLookup("test-key"), Directory: dir})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			t.Cleanup(func() { _ = adapter.Close() })
			disp := voiceproto.NewSimDispatcher(dir)
			sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
				SessionID: "vs_gemini_spoken", UserID: "u1", Directory: dir,
				SpokenConfirm: &voiceproto.SpokenConfirmConfig{Authority: geminiFixedAuthority{spoken.Triple{Mode: mode, PrefRev: 1, PolicyRev: 1}}},
			})
			ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
				Audio: voiceproto.DefaultAudioFormat(), Capabilities: []string{voiceproto.CapabilitySpokenConfirmV1},
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			if err := sess.HandleInputStart(voiceproto.InputStartMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
				UtteranceID: "u_g", StreamID: 1, Trigger: voiceproto.TriggerToggle, Audio: voiceproto.DefaultAudioFormat(),
			}, "req_g", ""); err != nil {
				t.Fatalf("HandleInputStart: %v", err)
			}
			pcm := makeDeterministicPCM(0xAABBCCDD, voiceproto.DefaultAudioFormat(), 3)
			bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
			for i := range 3 {
				if err := sess.HandleInputFrame(voiceproto.AudioFrame{
					Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput, StreamID: 1,
					Epoch: ready.Epoch, Sequence: uint64(i + 1), Payload: pcm[i*bpf : (i+1)*bpf],
				}); err != nil {
					t.Fatalf("HandleInputFrame: %v", err)
				}
			}
			if _, err := sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
				UtteranceID: "u_g", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndEOF,
			}); err != nil {
				t.Fatalf("AdmitCommit: %v", err)
			}
			sess.RunQueuedTurns(context.Background(), nil, nil)
			if n := len(disp.SentDMs()); n != 0 {
				t.Fatalf("dispatches = %d, want 0", n)
			}
			if sess.SpokenPending() {
				t.Fatal("no request may be pending")
			}
			// The refusal is bundled local audio with a matching caption: played
			// once, never through a second provider call.
			starts, told := 0, false
			var start voiceproto.PlaybackStartMessage
			for _, m := range sess.OutboundMessages() {
				switch v := m.(type) {
				case voiceproto.DraftUpdateMessage:
					t.Fatalf("draft.update emitted: %+v", v)
				case voiceproto.PlaybackStartMessage:
					starts++
					start = v
				case voiceproto.CaptionUpdateMessage:
					if v.Text == voiceproto.SpokenUnverifiedText {
						told = true
					}
				}
			}
			if starts != 1 || !told {
				t.Fatalf("playbacks=%d caption=%v, want one bundled refusal with its caption", starts, told)
			}
			frames := sess.OutboundFrames()
			if len(frames) == 0 || start.TotalFrames <= 0 {
				t.Fatalf("no local audio frames observed (frames=%d total=%d)", len(frames), start.TotalFrames)
			}
			for i, f := range frames {
				if len(f.Payload) == 0 {
					t.Fatalf("frame %d is empty", i)
				}
			}
		})
	}
}
