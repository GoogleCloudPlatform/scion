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

// finishLastReplyPlayback acks the most recent reply playback as completed.
func finishLastReplyPlayback(t *testing.T, sess *voiceproto.Session, epoch uint64) {
	t.Helper()
	var pb voiceproto.PlaybackStartMessage
	for _, m := range sess.OutboundMessages() {
		if p, ok := m.(voiceproto.PlaybackStartMessage); ok && p.Kind == voiceproto.PlaybackKindReply {
			pb = p
		}
	}
	if pb.PlaybackID == "" {
		t.Fatal("no reply playback started")
	}
	if err := sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: int64(pb.TotalFrames) - 1,
		Status: voiceproto.PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck: %v", err)
	}
}

// Automatic proactive reads with the renderer off: a fresh delivery says "New
// message from", an immediate same-sender same-project continuation says
// "<sender> says", and a project or sender change announces again. Manual Play
// never says "new". The caption carries the approved speech.
func TestLoopback_ProactiveIntroCopy(t *testing.T) {
	type reply struct {
		id, sender, project, body string
		linkedTo                  string
	}
	tests := []struct {
		name    string
		replies []reply
		replay  string // message ID replayed manually after the deliveries
		want    []string
	}{
		{"sender change", []reply{{"m1", "scout", "red", "Red", ""}, {"m2", "builder", "red", "Blue", ""}}, "",
			[]string{"New message from scout. Red", "New message from builder. Blue"}},
		{"same sender continues", []reply{{"m1", "scout", "red", "Red", ""}, {"m2", "scout", "red", "Blue", ""}}, "",
			[]string{"New message from scout. Red", "scout says Blue"}},
		{"project switch", []reply{{"m1", "scout", "red", "Red", ""}, {"m2", "scout", "green", "Blue", ""}}, "",
			[]string{"New message from scout. Red", "New message from scout in the green project. Blue"}},
		{"manual replay", []reply{{"m1", "scout", "red", "Red", ""}}, "m1",
			[]string{"New message from scout. Red", "Here's what scout said. Red"}},
		{"linked reply", []reply{{"m1", "scout", "red", "Red", "req_1"}}, "",
			[]string{"Here's what scout said. Red"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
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
				mu.Unlock()
				pcm := makeDeterministicPCM(0xBEEF0003, voiceproto.DefaultAudioFormat(), 3)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_i"}})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_i", "delta": base64.StdEncoding.EncodeToString(pcm)})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_i", "transcript": text + "."})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_i", "status": "completed"}})
			})
			adapter, err := NewAdapter(Config{EndpointURL: sw.url, CredentialLookup: StaticCredentialLookup("test-key")})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()
			sess, _, epoch := newLoopbackSession(t, adapter, nil)
			for _, r := range tc.replies {
				if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
					MessageID: r.id, ReplyToMessageID: r.linkedTo, Sender: r.sender, Project: r.project,
					Summary: r.body, FrameCount: 3,
				}); err != nil {
					t.Fatalf("DeliverDelayedReply %s: %v", r.id, err)
				}
				finishLastReplyPlayback(t, sess, epoch)
			}
			if tc.replay != "" {
				if err := sess.HandleCardAction(context.Background(), voiceproto.CardActionMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: epoch,
					MessageID: tc.replay, Action: voiceproto.CardActionSelected,
				}); err != nil {
					t.Fatalf("replay: %v", err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if strings.Join(requests, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("spoken requests = %q, want %q", requests, tc.want)
			}
			for _, want := range tc.want {
				var found bool
				for _, m := range sess.OutboundMessages() {
					if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && strings.TrimSuffix(c.Text, ".") == want {
						found = true
					}
				}
				if !found {
					t.Errorf("no caption matching approved speech %q", want)
				}
			}
		})
	}
}
