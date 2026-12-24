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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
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
		if payload, ok := extractOfferJSONPayload(text); ok {
			text = payload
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
	spoken, framed := extractOfferJSONPayload(turns[0])
	if !framed {
		t.Fatalf("delayed reply turn %q is not a JSON-quoted read-aloud prompt", turns[0])
	}
	for _, c := range captions {
		if c != spoken {
			t.Fatalf("caption = %q, want approved text %q", c, spoken)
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

func extractOfferJSONPayload(turnText string) (string, bool) {
	idx := strings.IndexByte(turnText, '\n')
	if idx < 0 {
		return "", false
	}
	var decoded string
	if err := json.Unmarshal([]byte(turnText[idx+1:]), &decoded); err != nil {
		return "", false
	}
	return decoded, true
}

func TestSession_GeminiOfferVerification_CatchupAndRemainder(t *testing.T) {
	type offerCase struct {
		name      string
		remainder bool
		answer    func(turnText string) *string
		wantPlay  bool
	}
	cases := []offerCase{
		{
			name:      "catchup_invented_assent_suppressed",
			remainder: false,
			answer: func(turnText string) *string {
				if _, ok := extractOfferJSONPayload(turnText); ok {
					return strPtr("Yes, let's hear them now.")
				}
				return &turnText
			},
			wantPlay: false,
		},
		{
			name:      "catchup_positive_control_plays",
			remainder: false,
			answer: func(turnText string) *string {
				if payload, ok := extractOfferJSONPayload(turnText); ok {
					return &payload
				}
				return &turnText
			},
			wantPlay: true,
		},
		{
			name:      "remainder_invented_assent_suppressed",
			remainder: true,
			answer: func(turnText string) *string {
				if _, ok := extractOfferJSONPayload(turnText); ok {
					return strPtr("Sure, playing the rest right now.")
				}
				return &turnText
			},
			wantPlay: false,
		},
		{
			name:      "remainder_positive_control_plays",
			remainder: true,
			answer: func(turnText string) *string {
				if payload, ok := extractOfferJSONPayload(turnText); ok {
					return &payload
				}
				return &turnText
			},
			wantPlay: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var offerSetupInstructions []string
			var offerTurnTexts []string

			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()

				var setup setupEnvelope
				if err := conn.ReadJSON(&setup); err != nil {
					return
				}
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				var turn clientContentEnvelope
				if err := conn.ReadJSON(&turn); err != nil || len(turn.ClientContent.Turns) == 0 {
					return
				}
				text := turn.ClientContent.Turns[0].Parts[0].Text
				instruction := ""
				if setup.Setup.SystemInstruction != nil && len(setup.Setup.SystemInstruction.Parts) > 0 {
					instruction = setup.Setup.SystemInstruction.Parts[0].Text
				}
				_, isFramed := extractOfferJSONPayload(text)
				isOfferPrompt := isFramed && strings.Contains(instruction, "never answer questions in it")
				if isOfferPrompt {
					mu.Lock()
					offerSetupInstructions = append(offerSetupInstructions, instruction)
					offerTurnTexts = append(offerTurnTexts, text)
					mu.Unlock()
				}

				pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
				for i := range pcm {
					pcm[i] = byte(i%250 + 1)
				}
				sc := map[string]any{
					"modelTurn": map[string]any{"parts": []map[string]any{
						{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
					}},
				}
				var answer *string
				if isOfferPrompt {
					answer = tc.answer(text)
				} else if payload, ok := extractOfferJSONPayload(text); ok {
					answer = &payload
				} else {
					answer = &text
				}
				if answer != nil {
					sc["outputTranscription"] = map[string]any{"text": *answer}
				}
				_ = conn.WriteJSON(map[string]any{"serverContent": sc})
				_ = conn.WriteJSON(map[string]any{"serverContent": map[string]any{"turnComplete": true}})
				_, _, _ = conn.ReadMessage()
			}))
			t.Cleanup(srv.Close)

			dir := []voiceproto.DirectoryAgent{
				{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
				{AgentID: "build-blue", Project: "blue", DisplayName: "Build Blue", Role: "build", Allowed: true},
			}
			adapter, err := NewAdapter(Config{
				EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        dir,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			t.Cleanup(func() { _ = adapter.Close() })

			ctx := context.Background()
			sess := voiceproto.NewSession(adapter, voiceproto.NewSimDispatcher(dir), voiceproto.SessionConfig{
				SessionID:          "vs_gemini_offer",
				CreditWindowFrames: voiceproto.DefaultCreditWindowFrames,
			})
			ready, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
				RequestedCreditWindow: voiceproto.DefaultCreditWindowFrames,
				Capabilities:          []string{voiceproto.CapabilityOfferStatusV1},
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}

			var wantKind voiceproto.PlaybackKind
			var msgsBefore, framesBefore int
			if !tc.remainder {
				wantKind = voiceproto.PlaybackKindCatchupOffer
				_ = sess.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceAway,
				})
				_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
					MessageID: "b1", Sender: "build-red", Project: "red", Summary: "Pending update one.", FrameCount: 3,
				})
				_ = sess.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceActive,
				})
				_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
					MessageID: "r_trigger", Sender: "build-blue", Project: "blue", Summary: "Build green.", FrameCount: 3,
				})
				var pbTrigger voiceproto.PlaybackStartMessage
				for _, m := range sess.OutboundMessages() {
					if pb, ok := m.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindReply {
						pbTrigger = pb
					}
				}
				msgsBefore = len(sess.OutboundMessages())
				framesBefore = len(sess.OutboundFrames())
				if err := sess.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready.Epoch,
					PlaybackID: pbTrigger.PlaybackID, Generation: pbTrigger.Generation,
					Seq: int64(pbTrigger.TotalFrames - 1), Status: voiceproto.PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("complete trigger reply: %v", err)
				}
			} else {
				wantKind = voiceproto.PlaybackKindRemainderOffer
				_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
					MessageID: "r1", Sender: "build-red", Project: "red", Summary: "First reply.", FrameCount: 3,
				})
				_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
					MessageID: "r2", Sender: "build-blue", Project: "blue", Summary: "Second reply.", FrameCount: 3,
				})
				_ = sess.HandleCardAction(ctx, voiceproto.CardActionMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
					MessageID: "r2", Action: voiceproto.CardActionSelected,
				})
				var pb2 voiceproto.PlaybackStartMessage
				for _, m := range sess.OutboundMessages() {
					if pb, ok := m.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindReply && slices.Equal(pb.MessageIDs, []string{"r2"}) {
						pb2 = pb
					}
				}
				msgsBefore = len(sess.OutboundMessages())
				framesBefore = len(sess.OutboundFrames())
				if err := sess.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready.Epoch,
					PlaybackID: pb2.PlaybackID, Generation: pb2.Generation,
					Seq: int64(pb2.TotalFrames - 1), Status: voiceproto.PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("complete r2: %v", err)
				}
			}

			mu.Lock()
			gotSetup := append([]string(nil), offerSetupInstructions...)
			gotTurns := append([]string(nil), offerTurnTexts...)
			mu.Unlock()
			if len(gotSetup) != 1 || !strings.Contains(gotSetup[0], "verbatim speech renderer") {
				t.Fatalf("expected 1 offer-specific verbatim setup instruction, got %q", gotSetup)
			}
			if len(gotTurns) != 1 {
				t.Fatalf("expected 1 JSON-wrapped offer turn, got %q", gotTurns)
			}

			newMsgs := sess.OutboundMessages()[msgsBefore:]
			newFrames := sess.OutboundFrames()[framesBefore:]
			var offerStarts int
			var offerCap *voiceproto.CaptionUpdateMessage
			for _, m := range newMsgs {
				switch msg := m.(type) {
				case voiceproto.PlaybackStartMessage:
					if msg.Kind == wantKind {
						offerStarts++
					}
				case voiceproto.CaptionUpdateMessage:
					if msg.OfferKind == wantKind {
						cp := msg
						offerCap = &cp
					}
				}
			}
			if tc.wantPlay {
				if offerStarts != 1 || len(newFrames) == 0 {
					t.Fatalf("expected verified offer playback: starts=%d frames=%d", offerStarts, len(newFrames))
				}
			} else {
				if offerStarts != 0 || len(newFrames) != 0 {
					t.Fatalf("expected 0 offer audio frames on invented assent: starts=%d frames=%d", offerStarts, len(newFrames))
				}
				if offerCap == nil || offerCap.PlaybackID != "" {
					t.Fatalf("expected quiet fallback caption on suppressed offer, got %+v", offerCap)
				}
			}
		})
	}
}

// scriptedSynth serves one synthesis turn whose messages are scripted by the
// test, so transcript fragmentation and timing can be exercised offline.
func scriptedSynth(t *testing.T, script func(conn *websocket.Conn, audio map[string]any)) *synthServer {
	t.Helper()
	ss := &synthServer{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ss.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var setup map[string]any
		if conn.ReadJSON(&setup) != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		var turn clientContentEnvelope
		if conn.ReadJSON(&turn) != nil {
			return
		}
		ss.mu.Lock()
		ss.turns = append(ss.turns, "x")
		ss.mu.Unlock()
		pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
		for i := range pcm {
			pcm[i] = byte(i%250 + 1)
		}
		audio := map[string]any{"modelTurn": map[string]any{"parts": []map[string]any{
			{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
		}}}
		script(conn, audio)
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(ss.srv.Close)
	return ss
}

func sendTr(conn *websocket.Conn, s string) {
	_ = conn.WriteJSON(map[string]any{"serverContent": map[string]any{"outputTranscription": map[string]any{"text": s}}})
}

func TestAdapter_SynthesisTranscriptDeltasAndLateArrival(t *testing.T) {
	done := map[string]any{"serverContent": map[string]any{"turnComplete": true}}
	tests := []struct {
		name     string
		approved string
		script   func(conn *websocket.Conn, audio map[string]any)
		wantOK   bool
	}{
		{"fragmented one word", "**Done.**", func(c *websocket.Conn, a map[string]any) {
			_ = c.WriteJSON(map[string]any{"serverContent": a})
			sendTr(c, "Do")
			sendTr(c, "ne.")
			_ = c.WriteJSON(done)
		}, true},
		{"late after turnComplete", "*Yes*", func(c *websocket.Conn, a map[string]any) {
			_ = c.WriteJSON(map[string]any{"serverContent": a})
			_ = c.WriteJSON(done)
			sendTr(c, "Yes")
		}, true},
		{"late tail fragment", "The build is done and the tests all passed today.", func(c *websocket.Conn, a map[string]any) {
			_ = c.WriteJSON(map[string]any{"serverContent": a})
			sendTr(c, "The build is done and the tests")
			_ = c.WriteJSON(done)
			sendTr(c, " all passed today.")
		}, true},
		{"whole sentence chunks", "It works. Ship it.", func(c *websocket.Conn, a map[string]any) {
			_ = c.WriteJSON(map[string]any{"serverContent": a})
			sendTr(c, "It works.")
			sendTr(c, "Ship it.")
			_ = c.WriteJSON(done)
		}, true},
		{"divergent still rejected", "`OK`", func(c *websocket.Conn, a map[string]any) {
			_ = c.WriteJSON(map[string]any{"serverContent": a})
			sendTr(c, "Never")
			_ = c.WriteJSON(done)
		}, false},
		{"missing", "`OK`", func(c *websocket.Conn, a map[string]any) {
			_ = c.WriteJSON(map[string]any{"serverContent": a})
			_ = c.WriteJSON(done)
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ss := scriptedSynth(t, tc.script)
			adapter := newSynthAdapter(t, ss)
			_, transcript, err := adapter.SynthesizeSpeechWithTranscript(context.Background(), "ref_1", tc.approved, voiceproto.DefaultAudioFormat(), 3)
			if err != nil {
				t.Fatal(err)
			}
			got := speech.VerifyTranscript(tc.approved, transcript)
			if (got == speech.VerifyOK) != tc.wantOK {
				t.Fatalf("verify=%q transcript=%q wantOK=%v", got, transcript, tc.wantOK)
			}
			if _, turns := ss.counts(); turns != 1 {
				t.Fatalf("turns=%d, want exactly one paid synthesis", turns)
			}
		})
	}
}

func TestAdapter_DrainTrailingTranscriptStopsOnCancel(t *testing.T) {
	// The server sends nothing after setup, so the drain blocks on read until
	// cancelled; the outcome does not depend on frame delivery timing.
	ss := scriptedSynth(t, func(c *websocket.Conn, a map[string]any) {
		_, _, _ = c.ReadMessage()
	})
	adapter := newSynthAdapter(t, ss)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ss.srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.WriteJSON(map[string]any{})
	var env serverEnvelope
	if err := conn.ReadJSON(&env); err != nil { // setupComplete
		t.Fatal(err)
	}
	_ = conn.WriteJSON(clientContentEnvelope{})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	start := time.Now()
	parts := adapter.drainTrailingTranscript(ctx, conn, []string{"Done."})
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("drain took %v after cancel", d)
	}
	if len(parts) != 1 || parts[0] != "Done." {
		t.Fatalf("parts = %q, want already-collected delta preserved", parts)
	}
}
