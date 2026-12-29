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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// TestAdapter_ClarificationVerbatimFraming verifies that isolated synthesis for
// SynthesisPurposeClarification uses the strict verbatim JSON-string read-aloud
// setup envelope, stays tool-free, and never enables inputAudioTranscription.
func TestAdapter_ClarificationVerbatimFraming(t *testing.T) {
	const wantSpoken = voiceproto.InboxUnverifiedRequestText

	var (
		mu                 sync.Mutex
		sawInputTranscribe bool
		sawTools           bool
		instructions       []string
		turns              []string
	)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var rawSetup map[string]json.RawMessage
		if err := conn.ReadJSON(&rawSetup); err != nil {
			return
		}
		var setup setupEnvelope
		if raw, err := json.Marshal(rawSetup); err == nil {
			_ = json.Unmarshal(raw, &setup)
		}
		if setupRaw, ok := rawSetup["setup"]; ok {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(setupRaw, &fields); err == nil {
				if _, has := fields["inputAudioTranscription"]; has {
					mu.Lock()
					sawInputTranscribe = true
					mu.Unlock()
				}
			}
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})

		var turn clientContentEnvelope
		if err := conn.ReadJSON(&turn); err != nil || len(turn.ClientContent.Turns) == 0 {
			return
		}
		mu.Lock()
		if len(setup.Setup.Tools) > 0 {
			sawTools = true
		}
		if si := setup.Setup.SystemInstruction; si != nil && len(si.Parts) > 0 {
			instructions = append(instructions, si.Parts[0].Text)
		} else {
			instructions = append(instructions, "")
		}
		turns = append(turns, turn.ClientContent.Turns[0].Parts[0].Text)
		mu.Unlock()

		pcm := makeDeterministicPCM(0xCAFE1318, voiceproto.DefaultAudioFormat(), 3)
		_ = conn.WriteJSON(audioChunkMsg(pcm, wantSpoken, true))
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(srv.Close)

	a, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })

	ctx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeClarification)
	frames, transcript, err := a.SynthesizeSpeechWithTranscript(ctx, "", wantSpoken, voiceproto.DefaultAudioFormat(), 3)
	if err != nil {
		t.Fatalf("SynthesizeSpeechWithTranscript: %v", err)
	}
	if len(frames) == 0 {
		t.Fatal("expected non-empty speech frames")
	}
	if transcript != wantSpoken {
		t.Fatalf("transcript = %q, want %q", transcript, wantSpoken)
	}

	mu.Lock()
	defer mu.Unlock()
	if sawInputTranscribe {
		t.Fatal("Gemini clarification synthesis must not enable inputAudioTranscription")
	}
	if sawTools {
		t.Fatal("Gemini clarification synthesis must be tool-free")
	}
	if len(turns) != 1 || len(instructions) != 1 {
		t.Fatalf("turns=%d instructions=%d, want 1/1", len(turns), len(instructions))
	}
	spoken, framed := extractOfferJSONPayload(turns[0])
	if !framed || spoken != wantSpoken {
		t.Fatalf("clarification turn: framed=%v spoken=%q, want JSON-quoted %q (raw=%q)", framed, spoken, wantSpoken, turns[0])
	}
	if !strings.Contains(instructions[0], "verbatim speech renderer") || !strings.Contains(instructions[0], "word for word") {
		t.Fatalf("clarification instruction is not the verbatim read-aloud prompt: %q", instructions[0])
	}
	if strings.Contains(instructions[0], "concisely") {
		t.Fatalf("clarification instruction must not ask for concise speech: %q", instructions[0])
	}
}

// TestSession_GeminiClarificationVerbatimVerification exercises an offline
// scripted Gemini Live session through the audio-only Inbox fail-closed
// clarification path (SynthesisPurposeClarification + VerifyExactTranscript).
// It verifies both:
//   - legitimate verbatim audio control passes VerifyExactTranscript and releases speech frames;
//   - paraphrased and empty-transcript controls are rejected cleanly by VerifyExactTranscript with zero released frames.
func TestSession_GeminiClarificationVerbatimVerification(t *testing.T) {
	type tc struct {
		name              string
		synthTranscript   string
		wantReleasedAudio bool
	}
	cases := []tc{
		{
			name:              "legitimate_verbatim_audio_control",
			synthTranscript:   voiceproto.InboxUnverifiedRequestText,
			wantReleasedAudio: true,
		},
		{
			name:              "paraphrased_audio_control",
			synthTranscript:   "I could not verify an Inbox request, so I left the inbox closed.",
			wantReleasedAudio: false,
		},
		{
			name:              "empty_transcript_audio_control",
			synthTranscript:   "",
			wantReleasedAudio: false,
		},
	}

	dir := []voiceproto.DirectoryAgent{{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: true}}
	inputPCM := makeDeterministicPCM(0x42421318, voiceproto.DefaultAudioFormat(), 2)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var (
				mu                 sync.Mutex
				sawInputTranscribe bool
				synthInstructions  []string
				synthTurns         []string
			)
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()

				var setup setupEnvelope
				var isSynthConn bool
				for {
					var raw map[string]json.RawMessage
					if err := conn.ReadJSON(&raw); err != nil {
						return
					}
					if setupRaw, ok := raw["setup"]; ok {
						var fields map[string]json.RawMessage
						if err := json.Unmarshal(setupRaw, &fields); err == nil {
							if _, has := fields["inputAudioTranscription"]; has {
								mu.Lock()
								sawInputTranscribe = true
								mu.Unlock()
							}
						}
						if full, err := json.Marshal(raw); err == nil {
							_ = json.Unmarshal(full, &setup)
						}
						isSynthConn = len(setup.Setup.Tools) == 0
						_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
						continue
					}
					if ccRaw, ok := raw["clientContent"]; ok && isSynthConn {
						var cc clientContentPayload
						if err := json.Unmarshal(ccRaw, &cc); err == nil && len(cc.Turns) > 0 && len(cc.Turns[0].Parts) > 0 {
							mu.Lock()
							if si := setup.Setup.SystemInstruction; si != nil && len(si.Parts) > 0 {
								synthInstructions = append(synthInstructions, si.Parts[0].Text)
							} else {
								synthInstructions = append(synthInstructions, "")
							}
							synthTurns = append(synthTurns, cc.Turns[0].Parts[0].Text)
							mu.Unlock()

							pcm := makeDeterministicPCM(0xCAFE0202, voiceproto.DefaultAudioFormat(), 3)
							_ = conn.WriteJSON(audioChunkMsg(pcm, c.synthTranscript, true))
						}
						continue
					}
					if rtRaw, ok := raw["realtimeInput"]; ok {
						var rt realtimeInputPayload
						if err := json.Unmarshal(rtRaw, &rt); err != nil {
							return
						}
						if rt.ActivityEnd != nil {
							_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
								"id":   "fc_gem_inbox",
								"name": recall.ToolName,
								"args": map[string]any{"facts": []map[string]any{{"kind": "inbox"}}},
							}}}})
						}
					}
				}
			}))
			t.Cleanup(srv.Close)

			adapter, err := NewAdapter(Config{
				EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        dir,
				RecallEnabled:    true,
				ReadKinds:        []recall.Kind{recall.KindInbox},
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			t.Cleanup(func() { _ = adapter.Close() })

			disp := voiceproto.NewSimDispatcher(dir)
			sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
				SessionID:            "vs_gem_clarify_" + c.name,
				DiagProvider:         "gemini",
				Directory:            dir,
				EnforcePreSendGround: true,
				FeedCorrelation:      true,
			})
			sess.SetExtSubprotocol(true)
			rec := &geminiInboxRecaller{facts: seededGeminiInboxFacts()}
			sess.SetRecall(rec, true)
			sess.SetReadKinds([]recall.Kind{recall.KindInbox})
			sess.SetRecallTuning(0, time.Hour, 0)

			ready, err := sess.HandleHello(t.Context(), voiceproto.SessionHelloMessage{
				V:            voiceproto.ProtocolVersion,
				Type:         voiceproto.TypeSessionHello,
				ClientKind:   voiceproto.ClientKindWeb,
				Audio:        voiceproto.DefaultAudioFormat(),
				Capabilities: []string{voiceproto.CapabilityRecall, voiceproto.CapabilityInboxReadV1, voiceproto.CapabilityDirectAnswers},
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			sess.DrainOutbound()

			if err := sess.HandleInputStart(voiceproto.InputStartMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
				UtteranceID: "u_clarify_1", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
			}, "req_clarify_1", ""); err != nil {
				t.Fatalf("HandleInputStart: %v", err)
			}
			for i := range 2 {
				if err := sess.HandleInputFrame(voiceproto.AudioFrame{
					Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
					StreamID: 1, Epoch: ready.Epoch, Sequence: uint64(i),
					Payload: inputPCM[i*bpf : (i+1)*bpf],
				}); err != nil {
					t.Fatalf("HandleInputFrame: %v", err)
				}
			}
			if err := sess.HandleInputEnd(t.Context(), voiceproto.InputEndMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
				UtteranceID: "u_clarify_1", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
			}); err != nil {
				t.Fatalf("HandleInputEnd: %v", err)
			}

			msgs, frames := sess.DrainOutbound()

			mu.Lock()
			gotInputTranscribe := sawInputTranscribe
			gotInstructions := append([]string(nil), synthInstructions...)
			gotTurns := append([]string(nil), synthTurns...)
			mu.Unlock()

			if gotInputTranscribe {
				t.Fatal("Gemini must not enable inputAudioTranscription")
			}
			if rec.reads != 0 || rec.accessCalls != 0 || len(disp.SentDMs()) != 0 {
				t.Fatalf("side effects: reads=%d access=%d dms=%d, want 0/0/0", rec.reads, rec.accessCalls, len(disp.SentDMs()))
			}
			if len(gotTurns) != 1 || len(gotInstructions) != 1 {
				t.Fatalf("synth calls: turns=%d instructions=%d, want 1/1", len(gotTurns), len(gotInstructions))
			}
			spoken, framed := extractOfferJSONPayload(gotTurns[0])
			if !framed || spoken != voiceproto.InboxUnverifiedRequestText {
				t.Fatalf("synth turn: framed=%v spoken=%q, want JSON-quoted %q (raw=%q)", framed, spoken, voiceproto.InboxUnverifiedRequestText, gotTurns[0])
			}
			if !strings.Contains(gotInstructions[0], "verbatim speech renderer") || !strings.Contains(gotInstructions[0], "word for word") {
				t.Fatalf("synth instruction is not verbatim read-aloud prompt: %q", gotInstructions[0])
			}
			if strings.Contains(gotInstructions[0], "concisely") {
				t.Fatalf("synth instruction must not ask for concise speech: %q", gotInstructions[0])
			}

			var captions []string
			var playbackStarts int
			for _, m := range msgs {
				switch msg := m.(type) {
				case voiceproto.CaptionUpdateMessage:
					if msg.Speaker == voiceproto.CaptionSpeakerAssistant {
						captions = append(captions, msg.Text)
					}
				case voiceproto.PlaybackStartMessage:
					playbackStarts++
				}
			}

			var speechFailedUnverified bool
			for _, ev := range sess.Timeline() {
				if ev.Kind == voiceproto.TimelineSpeechFailed && ev.Detail == "inbox_confirm_speech_unverified" {
					speechFailedUnverified = true
				}
			}

			if c.wantReleasedAudio {
				if playbackStarts != 1 || len(frames) == 0 {
					t.Fatalf("verbatim control: playbackStarts=%d frames=%d, want 1 and >0", playbackStarts, len(frames))
				}
				if len(captions) != 1 || captions[0] != voiceproto.InboxUnverifiedRequestText {
					t.Fatalf("verbatim control captions = %q, want [%q]", captions, voiceproto.InboxUnverifiedRequestText)
				}
				if speechFailedUnverified {
					t.Fatal("verbatim control must not record TimelineSpeechFailed(inbox_confirm_speech_unverified)")
				}
			} else {
				if playbackStarts != 0 || len(frames) != 0 {
					t.Fatalf("rejected control: playbackStarts=%d frames=%d, want 0/0", playbackStarts, len(frames))
				}
				if len(captions) != 2 || captions[0] != voiceproto.InboxUnverifiedRequestText || captions[1] != voiceproto.AudioUnavailableText {
					t.Fatalf("rejected control captions = %q, want [%q %q]", captions, voiceproto.InboxUnverifiedRequestText, voiceproto.AudioUnavailableText)
				}
				if !speechFailedUnverified {
					t.Fatalf("rejected control expected TimelineSpeechFailed(inbox_confirm_speech_unverified), got %+v", sess.Timeline())
				}
			}
		})
	}
}
