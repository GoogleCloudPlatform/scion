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
	"encoding/binary"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// geminiMarkerTag is the PCM marker the scripted Gemini Live server stamps on
// every frame of the speech it synthesizes for the selected adapter.
const geminiMarkerTag = 0xA11CE001

// runGeminiMarkerTurn drives one no-answer turn through the real Gemini adapter
// against a scripted Live server: the planning turn returns nothing, and the
// following speak request is answered with marker-tagged audio whose output
// transcript is transcript(text). It returns what the client observed.
func runGeminiMarkerTurn(t *testing.T, transcript func(text string) string) (captions []voiceproto.CaptionUpdateMessage, starts int, frames []voiceproto.AudioFrame, dms int, turns int32) {
	t.Helper()
	var providerTurns atomic.Int32
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["clientContent"]; !ok {
			return
		}
		if providerTurns.Add(1) == 1 {
			_ = conn.WriteJSON(audioChunkMsg(nil, "", true))
			return
		}
		text := clientContentText(raw)
		pcm := makeDeterministicPCM(geminiMarkerTag, voiceproto.DefaultAudioFormat(), 3)
		_ = conn.WriteJSON(audioChunkMsg(pcm, transcript(text), true))
	})
	agents := []voiceproto.DirectoryAgent{{AgentID: "build-red", Project: "red", Role: "build", Allowed: true}}
	adapter, err := NewAdapter(Config{EndpointURL: ms.wsURL, CredentialLookup: StaticCredentialLookup("test-key"), Directory: agents})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	sess, disp, epoch := newTestSession(t, adapter, agents)
	if err := runCommittedTurnErr(t, sess, epoch, "utt_marker", "req_marker", "Status?", 1); err != nil {
		t.Fatalf("runCommittedTurnErr: %v", err)
	}
	for _, m := range sess.OutboundMessages() {
		switch v := m.(type) {
		case voiceproto.CaptionUpdateMessage:
			captions = append(captions, v)
		case voiceproto.PlaybackStartMessage:
			starts++
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error: %+v", v)
		}
	}
	return captions, starts, sess.OutboundFrames(), len(disp.SentDMs()), providerTurns.Load()
}

// Through the real Gemini adapter and its scripted Live server: every frame the
// client hears carries the selected adapter's marker, in order, bound to one
// playback and the fixed no-dispatch caption. Gemini cannot verify spoken
// input today, so this covers provider speech only, not a spoken send.
func TestGeminiAdapterMarker_SelectedSpeechFramesCarryAdapterMarker(t *testing.T) {
	captions, starts, frames, dms, turns := runGeminiMarkerTurn(t, func(s string) string { return s })
	if turns != 2 || dms != 0 {
		t.Fatalf("provider turns=%d dms=%d, want 2 (plan + one speak) and 0", turns, dms)
	}
	if starts != 1 || len(captions) != 1 || captions[0].Text != voiceproto.NoDispatchUnsupportedText || captions[0].PlaybackID == "" {
		t.Fatalf("starts=%d captions=%+v, want one playback bound to the fixed line", starts, captions)
	}
	if len(frames) != 3 {
		t.Fatalf("frames = %d, want 3", len(frames))
	}
	for i, f := range frames {
		if len(f.Payload) < 8 || binary.BigEndian.Uint32(f.Payload[:4]) != geminiMarkerTag {
			t.Fatalf("frame %d does not carry the Gemini adapter marker", i)
		}
		if got := binary.BigEndian.Uint32(f.Payload[4:8]); got != uint32(i+1) {
			t.Fatalf("frame %d out of order (counter %d)", i, got)
		}
	}
}

// When the selected Gemini server's speech cannot be verified, nothing from any
// other source is heard: the truthful caption is marked once, with no playback
// ID, no playback and no frames, and the adapter is asked exactly once.
func TestGeminiAdapterMarker_UnverifiedSpeechIsCaptionOnlyWithNoFallback(t *testing.T) {
	for name, tr := range map[string]func(string) string{
		"absent_transcript":    func(string) string { return "" },
		"different_transcript": func(string) string { return "Everything is done." },
	} {
		t.Run(name, func(t *testing.T) {
			captions, starts, frames, dms, turns := runGeminiMarkerTurn(t, tr)
			if turns != 2 {
				t.Fatalf("provider turns = %d, want 2 (no retry, no second source)", turns)
			}
			if want := voiceproto.NoDispatchUnsupportedText + voiceproto.NoDispatchAudioUnavailableSuffix; len(captions) != 1 || captions[0].Text != want || captions[0].PlaybackID != "" {
				t.Fatalf("captions = %+v, want exactly one %q with no playback ID", captions, want)
			}
			if starts != 0 || len(frames) != 0 || dms != 0 {
				t.Fatalf("starts=%d frames=%d dms=%d, want all zero", starts, len(frames), dms)
			}
		})
	}
}
