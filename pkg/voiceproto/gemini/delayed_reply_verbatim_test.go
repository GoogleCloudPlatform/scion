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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

// verbatimServer scripts one synthesis connection at a time: it records the
// system instruction and user turn it received and replies with the transcript
// deltas chosen by reply(connNumber).
type verbatimServer struct {
	srv          *httptest.Server
	mu           sync.Mutex
	instructions []string
	turns        []string
}

func newVerbatimServer(t *testing.T, reply func(conn int) []string) *verbatimServer {
	t.Helper()
	vs := &verbatimServer{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	vs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var setup setupEnvelope
		if conn.ReadJSON(&setup) != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		var turn clientContentEnvelope
		if conn.ReadJSON(&turn) != nil || len(turn.ClientContent.Turns) == 0 {
			return
		}
		vs.mu.Lock()
		if si := setup.Setup.SystemInstruction; si != nil && len(si.Parts) > 0 {
			vs.instructions = append(vs.instructions, si.Parts[0].Text)
		} else {
			vs.instructions = append(vs.instructions, "")
		}
		vs.turns = append(vs.turns, turn.ClientContent.Turns[0].Parts[0].Text)
		n := len(vs.turns)
		vs.mu.Unlock()

		pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*3)
		for i := range pcm {
			pcm[i] = byte(i%250 + 1)
		}
		_ = conn.WriteJSON(map[string]any{"serverContent": map[string]any{"modelTurn": map[string]any{"parts": []map[string]any{
			{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
		}}}})
		for _, d := range reply(n) {
			sendTr(conn, d)
		}
		_ = conn.WriteJSON(map[string]any{"serverContent": map[string]any{"turnComplete": true}})
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(vs.srv.Close)
	return vs
}

func (vs *verbatimServer) adapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(vs.srv.URL, "http"),
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func (vs *verbatimServer) request(i int) (instruction, spoken string, framed bool) {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	spoken, framed = extractOfferJSONPayload(vs.turns[i])
	return vs.instructions[i], spoken, framed
}

func assertVerbatimRequest(t *testing.T, vs *verbatimServer, i int, wantSpoken string) {
	t.Helper()
	instruction, spoken, framed := vs.request(i)
	if !framed || spoken != wantSpoken {
		t.Fatalf("request %d turn: framed=%v spoken=%q, want JSON-quoted %q", i, framed, spoken, wantSpoken)
	}
	if !strings.Contains(instruction, "verbatim speech renderer") || !strings.Contains(instruction, "word for word") {
		t.Fatalf("request %d instruction is not the verbatim read-aloud prompt: %q", i, instruction)
	}
	if strings.Contains(instruction, "concisely") {
		t.Fatalf("request %d instruction must not ask for concise speech: %q", i, instruction)
	}
}

func replyOutcome(sess *voiceproto.Session, id string) (state voiceproto.CardPlaybackState, replyStarts int) {
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.ReplyCardMessage:
			if msg.MessageID == id {
				state = msg.PlaybackState
			}
		case voiceproto.PlaybackStartMessage:
			if msg.Kind == voiceproto.PlaybackKindReply {
				replyStarts++
			}
		}
	}
	return
}

// Unlinked readback with the reply renderer unconfigured: the spoken text is
// the sender intro plus the compact body, with no model call. Automatic
// (live_wake) delivery and manual Play retry share the same framing.
func TestAdapter_DelayedReplyVerbatimFramingAutoAndManualPlay(t *testing.T) {
	const (
		autoApproved = "New message from scout. Red"
		approved     = "Here's what scout said. Red"
	)
	faithful := map[string][]string{
		"final":                {"Here's what scout said. Red."},
		"split_leading_spaces": {"Here's", " what", " scout", " said.", " Red."},
		"split_sentences":      {"Here's what scout said.", "Red."},
		"split_mid_word":       {"Here's what scout said. Re", "d."},
	}
	for name, deltas := range faithful {
		t.Run("faithful_"+name, func(t *testing.T) {
			// Auto attempt is rejected (changed color) so a manual retry is
			// admitted; the retry is faithful.
			vs := newVerbatimServer(t, func(conn int) []string {
				if conn == 1 {
					return []string{"New message from scout. Blue."}
				}
				return deltas
			})
			sess, _, epoch := newTestSession(t, vs.adapter(t), nil)
			if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
				MessageID: "msg_c1", Sender: "scout", Project: "red", Summary: "Red", FrameCount: 3,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			if state, starts := replyOutcome(sess, "msg_c1"); state != voiceproto.CardPlaybackSpeechFailed || starts != 0 {
				t.Fatalf("changed color on auto path: state=%q reply starts=%d, want speech_failed/0", state, starts)
			}
			if err := sess.HandleCardAction(context.Background(), voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: epoch,
				MessageID: "msg_c1", Action: voiceproto.CardActionSelected,
			}); err != nil {
				t.Fatalf("HandleCardAction: %v", err)
			}
			if state, starts := replyOutcome(sess, "msg_c1"); state != voiceproto.CardPlaybackPlaying || starts != 1 {
				t.Fatalf("faithful manual retry: state=%q reply starts=%d, want playing/1", state, starts)
			}
			assertVerbatimRequest(t, vs, 0, autoApproved)
			assertVerbatimRequest(t, vs, 1, approved)
		})
	}

	t.Run("auto_faithful_plays", func(t *testing.T) {
		vs := newVerbatimServer(t, func(conn int) []string {
			if conn == 1 {
				return []string{"New message from scout. Red."}
			}
			return []string{"Here's what scout said. Blue."}
		})
		sess, _, _ := newTestSession(t, vs.adapter(t), nil)
		if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
			MessageID: "msg_c2", Sender: "scout", Project: "red", Summary: "Red", FrameCount: 3,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		if state, starts := replyOutcome(sess, "msg_c2"); state != voiceproto.CardPlaybackPlaying || starts != 1 {
			t.Fatalf("faithful auto: state=%q reply starts=%d, want playing/1", state, starts)
		}
		assertVerbatimRequest(t, vs, 0, autoApproved)
	})

	t.Run("manual_changed_color_stays_blocked", func(t *testing.T) {
		vs := newVerbatimServer(t, func(int) []string { return []string{"Here's what scout said. Blue."} })
		sess, _, epoch := newTestSession(t, vs.adapter(t), nil)
		_ = sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
			MessageID: "msg_c3", Sender: "scout", Project: "red", Summary: "Red", FrameCount: 3,
		})
		if err := sess.HandleCardAction(context.Background(), voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: epoch,
			MessageID: "msg_c3", Action: voiceproto.CardActionSelected,
		}); err != nil {
			t.Fatalf("HandleCardAction: %v", err)
		}
		if state, starts := replyOutcome(sess, "msg_c3"); state != voiceproto.CardPlaybackSpeechFailed || starts != 0 {
			t.Fatalf("changed color: state=%q reply starts=%d, want speech_failed/0", state, starts)
		}
		assertVerbatimRequest(t, vs, 0, autoApproved)
		assertVerbatimRequest(t, vs, 1, approved)
	})
}

// Without attribution (bare approved text) the adapter frames the request the
// same way.
func TestAdapter_DelayedReplyVerbatimFramingBareText(t *testing.T) {
	vs := newVerbatimServer(t, func(int) []string { return []string{"Red."} })
	a := vs.adapter(t)
	ctx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeDelayedReply)
	_, transcript, err := a.SynthesizeSpeechWithTranscript(ctx, "ref_1", "Red.", voiceproto.DefaultAudioFormat(), 3)
	if err != nil || transcript != "Red." {
		t.Fatalf("transcript=%q err=%v", transcript, err)
	}
	assertVerbatimRequest(t, vs, 0, "Red.")
}

// The delta-shape diagnostic reports counts only and distinguishes glued
// whole-word deltas from provider wording, without altering the join.
func TestAdapter_DelayedReplyTranscriptShapeDiagnosticIsContentFree(t *testing.T) {
	tests := []struct {
		name   string
		deltas []string
		want   voiceproto.TranscriptShape
	}{
		{"glued whole words", []string{"Here's", "what", "scout", "said.", "Red."}, voiceproto.TranscriptShape{Deltas: 5, TightBoundaries: 3}},
		{"spaced whole words", []string{"Here's", " what", " scout", " said.", " Red."}, voiceproto.TranscriptShape{Deltas: 5, SpacedDeltas: 4}},
		{"provider changed the color", []string{"Here's what scout said. Blue."}, voiceproto.TranscriptShape{Deltas: 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vs := newVerbatimServer(t, func(int) []string { return tc.deltas })
			var shape voiceproto.TranscriptShape
			ctx := voiceproto.WithTranscriptShapeSink(
				voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeDelayedReply), &shape)
			_, transcript, err := vs.adapter(t).SynthesizeSpeechWithTranscript(ctx, "ref_1", "Here's what scout said. Red.", voiceproto.DefaultAudioFormat(), 3)
			if err != nil {
				t.Fatal(err)
			}
			if shape != tc.want {
				t.Fatalf("shape = %+v, want %+v", shape, tc.want)
			}
			// The join itself is unchanged: raw deltas, space only after sentence marks.
			if tc.name == "glued whole words" && !strings.HasPrefix(transcript, "Here'swhatscoutsaid.") {
				t.Fatalf("join changed: %q", transcript)
			}
		})
	}
}

// A rejected automatic or manual attempt reports the content-free delta shape
// on its verify-stage diagnostic event.
func TestSession_DelayedReplyVerifyDiagnosticCarriesTranscriptShape(t *testing.T) {
	vs := newVerbatimServer(t, func(int) []string {
		return []string{"Here's", "what", "scout", "said.", "Red."}
	})
	sess, _, epoch := newTestSession(t, vs.adapter(t), nil)
	var mu sync.Mutex
	var events []voiceproto.ReplyDiagEvent
	sess.SetOnReplyDiag(func(ev voiceproto.ReplyDiagEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	_ = sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID: "msg_d1", Sender: "scout", Project: "red", Summary: "Red", FrameCount: 3,
	})
	if err := sess.HandleCardAction(context.Background(), voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: epoch,
		MessageID: "msg_d1", Action: voiceproto.CardActionSelected,
	}); err != nil {
		t.Fatalf("HandleCardAction: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	seen := map[string]bool{}
	for _, ev := range events {
		if ev.Outcome != "failed" || ev.TranscriptShape == nil {
			continue
		}
		seen[ev.Stage] = true
		if want := (voiceproto.TranscriptShape{Deltas: 5, TightBoundaries: 3}); *ev.TranscriptShape != want {
			t.Fatalf("%s shape = %+v, want %+v", ev.Stage, *ev.TranscriptShape, want)
		}
	}
	if !seen["reply.transcript_verify"] || !seen["reply.play_verify"] {
		t.Fatalf("shape missing on verify stages: %v", seen)
	}
}
