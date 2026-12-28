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
	"encoding/binary"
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
	const synthMarker = 0xBEEF0001
	for _, mode := range []spoken.Mode{spoken.ModeOn, spoken.ModeOff} {
		for _, silent := range []bool{false, true} {
			name := string(mode) + "/provider-speaks"
			if silent {
				name = string(mode) + "/provider-unverifiable"
			}
			t.Run(name, func(t *testing.T) {
				ms, wsURL := startEvidenceMockServer(t, providertest.EvidenceScript{
					Text: "Tell Build in Atlas the test passed", Mode: providertest.EvidenceBeforeTool,
				}, "build", "atlas", "the test passed")
				ms.synthTag, ms.synthSilent = synthMarker, silent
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
				// The refusal is spoken only by the selected provider, verified
				// against its authorized text, or captioned as unspoken.
				starts, told := 0, ""
				for _, m := range sess.OutboundMessages() {
					switch v := m.(type) {
					case voiceproto.DraftUpdateMessage:
						t.Fatalf("draft.update emitted: %+v", v)
					case voiceproto.PlaybackStartMessage:
						starts++
					case voiceproto.CaptionUpdateMessage:
						told = v.Text
					}
				}
				frames := sess.OutboundFrames()
				if silent {
					if starts != 0 || len(frames) != 0 {
						t.Fatalf("playbacks=%d frames=%d, want caption only", starts, len(frames))
					}
					if want := voiceproto.SpokenUnverifiedText + " " + voiceproto.SpokenAudioUnavailableCaption; told != want {
						t.Fatalf("caption = %q, want %q", told, want)
					}
					return
				}
				if starts != 1 || told != voiceproto.SpokenUnverifiedText || len(frames) == 0 {
					t.Fatalf("playbacks=%d caption=%q frames=%d, want one provider-spoken refusal", starts, told, len(frames))
				}
				for i, f := range frames {
					if len(f.Payload) < 4 || binary.BigEndian.Uint32(f.Payload[:4]) != synthMarker {
						t.Fatalf("frame %d is not the selected provider's audio", i)
					}
				}
			})
		}
	}
}
