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
	"context"
	"encoding/base64"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

// Paired with the Gemini delayed-reply tests: the same unlinked readback
// (renderer unconfigured, approved text = sender intro + compact body) is
// delivered automatically and then retried manually through Play.
func TestLoopback_DelayedReplyUnlinkedReadbackAutoAndManualPlay(t *testing.T) {
	const (
		autoApproved = "New message from scout. Red"
		approved     = "Here's what scout said. Red"
	)

	type script struct {
		name string
		emit func(conn *websocket.Conn, text string)
	}
	delta := func(conn *websocket.Conn, d string) {
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": "resp_p", "delta": d})
	}
	// The first (automatic) attempt speaks the proactive intro; a manual retry
	// speaks the neutral intro.
	faithful := []script{
		{"final", func(c *websocket.Conn, text string) {
			_ = c.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_p", "transcript": text + "."})
		}},
		{"split", func(c *websocket.Conn, text string) {
			head, tail, _ := strings.Cut(text, "scout")
			delta(c, head+"scout")
			delta(c, tail+".")
		}},
		{"final_wins_over_split", func(c *websocket.Conn, text string) {
			head, tail, _ := strings.Cut(text, "scout")
			delta(c, head)
			delta(c, "scout"+tail+".")
			_ = c.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_p", "transcript": text + "."})
		}},
	}
	changed := script{"changed_color", func(c *websocket.Conn, text string) {
		delta(c, strings.TrimSuffix(text, "Red")+"Blue.")
	}}

	run := func(t *testing.T, auto, manual script, wantManualPlays bool) {
		var mu sync.Mutex
		var requests []string
		sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
			toolFree, err := doGAHandshake(conn)
			if err != nil || !toolFree {
				return
			}
			text, err := readSynthesisTextUntilResponseCreate(conn)
			if err != nil {
				return
			}
			mu.Lock()
			requests = append(requests, text)
			n := len(requests)
			mu.Unlock()
			pcm := makeDeterministicPCM(0xBEEF0002, voiceproto.DefaultAudioFormat(), 3)
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_p"}})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_p", "delta": base64.StdEncoding.EncodeToString(pcm)})
			if n == 1 {
				auto.emit(conn, text)
			} else {
				manual.emit(conn, text)
			}
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_p", "status": "completed"}})
		})
		adapter, err := NewAdapter(Config{EndpointURL: sw.url, CredentialLookup: StaticCredentialLookup("test-key")})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()
		sess, _, epoch := newLoopbackSession(t, adapter, nil)
		state := func() (voiceproto.CardPlaybackState, int) {
			var st voiceproto.CardPlaybackState
			var starts int
			for _, m := range sess.OutboundMessages() {
				switch msg := m.(type) {
				case voiceproto.ReplyCardMessage:
					st = msg.PlaybackState
				case voiceproto.PlaybackStartMessage:
					if msg.Kind == voiceproto.PlaybackKindReply {
						starts++
					}
				}
			}
			return st, starts
		}
		if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
			MessageID: "msg_p1", Sender: "scout", Project: "red", Summary: "Red", FrameCount: 3,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		autoState, autoStarts := state()
		if auto.name == "changed_color" {
			if autoState != voiceproto.CardPlaybackSpeechFailed || autoStarts != 0 {
				t.Fatalf("auto changed color: state=%q starts=%d", autoState, autoStarts)
			}
			if err := sess.HandleCardAction(context.Background(), voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: epoch,
				MessageID: "msg_p1", Action: voiceproto.CardActionSelected,
			}); err != nil {
				t.Fatalf("HandleCardAction: %v", err)
			}
			st, starts := state()
			if wantManualPlays != (st == voiceproto.CardPlaybackPlaying && starts == 1) {
				t.Fatalf("manual retry: state=%q starts=%d, wantPlays=%v", st, starts, wantManualPlays)
			}
		} else if autoState != voiceproto.CardPlaybackPlaying || autoStarts != 1 {
			t.Fatalf("auto faithful: state=%q starts=%d", autoState, autoStarts)
		}
		mu.Lock()
		defer mu.Unlock()
		for i, r := range requests {
			want := approved
			if i == 0 {
				want = autoApproved
			}
			if r != want {
				t.Fatalf("request %d text = %q, want approved %q", i, r, want)
			}
		}
	}

	for _, f := range faithful {
		t.Run("auto_blocked_then_manual_faithful_"+f.name, func(t *testing.T) { run(t, changed, f, true) })
		t.Run("auto_faithful_"+f.name, func(t *testing.T) { run(t, f, changed, false) })
	}
	t.Run("auto_and_manual_changed_color_blocked", func(t *testing.T) { run(t, changed, changed, false) })
}
