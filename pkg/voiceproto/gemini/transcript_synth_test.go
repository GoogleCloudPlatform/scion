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
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

var _ voiceproto.TranscriptSynthesizer = (*Adapter)(nil)

// synthServer is an offline Gemini Live server for isolated synthesis. Each
// connection reads one text turn and answers with PCM16 audio plus the
// transcript chosen by the test from the received text (nil: send none).
type synthServer struct {
	srv        *httptest.Server
	mu         sync.Mutex
	conns      int
	turns      []string
	transcript func(text string) *string
}

func newSynthServer(t *testing.T, transcript func(text string) *string) *synthServer {
	t.Helper()
	ss := &synthServer{transcript: transcript}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ss.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		ss.mu.Lock()
		ss.conns++
		ss.mu.Unlock()

		var setup map[string]any
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		var turn clientContentEnvelope
		if err := conn.ReadJSON(&turn); err != nil || len(turn.ClientContent.Turns) == 0 {
			return
		}
		text := turn.ClientContent.Turns[0].Parts[0].Text
		ss.mu.Lock()
		ss.turns = append(ss.turns, text)
		ss.mu.Unlock()

		pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
		for i := range pcm {
			pcm[i] = byte(i%250 + 1)
		}
		sc := map[string]any{
			"modelTurn": map[string]any{"parts": []map[string]any{
				{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
			}},
		}
		if tr := ss.transcript(text); tr != nil {
			sc["outputTranscription"] = map[string]any{"text": *tr}
		}
		_ = conn.WriteJSON(map[string]any{"serverContent": sc})
		_ = conn.WriteJSON(map[string]any{"serverContent": map[string]any{"turnComplete": true}})
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(ss.srv.Close)
	return ss
}

func (ss *synthServer) counts() (conns, turns int) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.conns, len(ss.turns)
}

func newSynthAdapter(t *testing.T, ss *synthServer) *Adapter {
	t.Helper()
	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(ss.srv.URL, "http"),
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	return adapter
}

func strPtr(s string) *string { return &s }

func TestAdapter_SynthesizeSpeechWithTranscript(t *testing.T) {
	tests := []struct {
		name string
		tr   func(string) *string
		want func(text string) string
	}{
		{"reported", func(string) *string { return strPtr("hello there") }, func(string) string { return "hello there" }},
		{"missing", func(string) *string { return nil }, func(string) string { return "" }},
		{"empty", func(string) *string { return strPtr("  ") }, func(string) string { return "" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ss := newSynthServer(t, tc.tr)
			adapter := newSynthAdapter(t, ss)
			const input = "Reply from a1: done"
			frames, transcript, err := adapter.SynthesizeSpeechWithTranscript(context.Background(), "ref_1", input, voiceproto.DefaultAudioFormat(), 3)
			if err != nil {
				t.Fatalf("SynthesizeSpeechWithTranscript: %v", err)
			}
			if len(frames) != 3 {
				t.Fatalf("frames = %d, want 3", len(frames))
			}
			if want := tc.want(input); transcript != want {
				t.Fatalf("transcript = %q, want %q", transcript, want)
			}
			if conns, turns := ss.counts(); conns != 1 || turns != 1 {
				t.Fatalf("conns=%d turns=%d, want one isolated synthesis", conns, turns)
			}
		})
	}
}

func TestAdapter_SynthesizeSpeechWithTranscriptLocalCueHasNoTranscript(t *testing.T) {
	ss := newSynthServer(t, func(string) *string { return strPtr("unused") })
	adapter := newSynthAdapter(t, ss)
	frames, transcript, err := adapter.SynthesizeSpeechWithTranscript(context.Background(), "cue_1", "cue", voiceproto.DefaultAudioFormat(), 1)
	if err != nil || len(frames) != 1 || transcript != "" {
		t.Fatalf("frames=%d transcript=%q err=%v", len(frames), transcript, err)
	}
	if conns, _ := ss.counts(); conns != 0 {
		t.Fatalf("cue opened %d connections, want 0", conns)
	}
}

func deliverThroughSession(t *testing.T, adapter *Adapter, summary string) *voiceproto.Session {
	t.Helper()
	sess, _, _ := newTestSession(t, adapter, []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Agent (Red)", Role: "build", Allowed: true},
	})
	if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID: "msg_g1", Sender: "build-red", Project: "red", Summary: summary, FrameCount: 4,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	return sess
}

func sessionOutcome(sess *voiceproto.Session) (cues, replyStarts, replyFrames int, card voiceproto.ReplyCardMessage) {
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.PlaybackStartMessage:
			switch msg.Kind {
			case voiceproto.PlaybackKindCue:
				cues++
			case voiceproto.PlaybackKindReply:
				replyStarts++
			}
		case voiceproto.ReplyCardMessage:
			card = msg
		}
	}
	for _, f := range sess.OutboundFrames() {
		if f.Flags&voiceproto.FrameFlagCue == 0 {
			replyFrames++
		}
	}
	return
}

func TestSession_GeminiMatchingTranscriptReleasesBufferedAudio(t *testing.T) {
	const summary = "The build passed."
	// The server reports exactly the text it was asked to speak.
	ss := newSynthServer(t, func(text string) *string { return &text })
	adapter := newSynthAdapter(t, ss)
	sess := deliverThroughSession(t, adapter, summary)

	_, starts, frames, card := sessionOutcome(sess)
	if starts != 1 || frames == 0 {
		t.Fatalf("reply audio not released: starts=%d frames=%d", starts, frames)
	}
	if card.Summary != summary || card.PlaybackState != voiceproto.CardPlaybackPlaying {
		t.Fatalf("card = %+v", card)
	}
	// The caption equals the approved spoken text the server was asked to say.
	ss.mu.Lock()
	turns := append([]string(nil), ss.turns...)
	ss.mu.Unlock()
	if len(turns) != 1 || !strings.Contains(turns[0], summary) {
		t.Fatalf("synthesis turns = %q, want exactly one containing the approved text", turns)
	}
	var captions []string
	for _, m := range sess.OutboundMessages() {
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok {
			captions = append(captions, c.Text)
		}
	}
	if len(captions) == 0 {
		t.Fatal("no caption emitted for released reply")
	}
	for _, c := range captions {
		if c != turns[0] {
			t.Fatalf("caption = %q, want approved text %q", c, turns[0])
		}
	}
	if conns, n := ss.counts(); conns != 1 || n != 1 {
		t.Fatalf("conns=%d turns=%d, want 1/1", conns, n)
	}
}

func TestSession_GeminiUnverifiedTranscriptWithholdsAudio(t *testing.T) {
	const summary = "Commit a8b4c9d passed 47 of 48 tests. Review by 3:15 PM."
	tests := []struct {
		name string
		tr   func(string) *string
	}{
		{"missing", func(string) *string { return nil }},
		{"empty", func(string) *string { return strPtr("") }},
		{"mismatch", func(string) *string {
			return strPtr("Everything failed and the upload was deleted entirely.")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ss := newSynthServer(t, tc.tr)
			adapter := newSynthAdapter(t, ss)
			sess := deliverThroughSession(t, adapter, summary)

			cues, starts, frames, card := sessionOutcome(sess)
			if starts != 0 || frames != 0 {
				t.Errorf("unchecked audio released: starts=%d frames=%d", starts, frames)
			}
			if cues != 1 {
				t.Errorf("cues = %d, want 1 local cue", cues)
			}
			if card.Summary != summary || card.PlaybackState != voiceproto.CardPlaybackSpeechFailed {
				t.Errorf("card = %+v", card)
			}
			rec, _ := sess.Reply("msg_g1")
			if rec.Summary != summary || !rec.CardPreserved {
				t.Errorf("record not preserved: %+v", rec)
			}
			// Exactly one provider synthesis; no retry on later scheduling or replay.
			if conns, turns := ss.counts(); conns != 1 || turns != 1 {
				t.Errorf("conns=%d turns=%d, want exactly one synthesis", conns, turns)
			}
		})
	}
}
