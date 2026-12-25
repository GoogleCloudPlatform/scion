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

package voice

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// graceDeps feeds one scripted reply wake into the handler.
type graceDeps struct {
	*fakeDeps
	wakes chan ReplyWake
}

func (d *graceDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return d.wakes, func() {}
}

func (d *graceDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	return &ResolvedReply{
		ReplyID:       replyID,
		SenderAgentID: "build-red",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg_grace_auth", Sender: "build-red", Project: "red",
			Summary: "Synthetic update", FrameCount: 400,
		},
	}, true, nil
}

// Revocation during the idle grace period must end the session immediately
// as unauthorized; the grace never extends authorization.
func TestVoiceWS_IdleGraceDoesNotExtendRevocation(t *testing.T) {
	deps := &graceDeps{fakeDeps: newFakeDeps(), wakes: make(chan ReplyWake, 1)}
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.IdleTimeout = time.Second
	cfg.RecheckInterval = 25 * time.Millisecond
	ts, _ := startTestServer(t, deps, cfg)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
	_ = conn.SetReadDeadline(time.Time{})
	msgs := make(chan voiceproto.Message, 64)
	closeErr := make(chan error, 1)
	go func() {
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				closeErr <- err
				return
			}
			if mt != websocket.TextMessage {
				continue
			}
			if m, uerr := voiceproto.UnmarshalMessage(data); uerr == nil {
				msgs <- m
			}
		}
	}()

	// Start playback just before the idle deadline.
	time.Sleep(900 * time.Millisecond)
	deps.wakes <- ReplyWake{ReplyID: "r1", MessageID: "msg_grace_auth", SenderAgentID: "build-red"}
	started := time.After(2 * time.Second)
	for playing := false; !playing; {
		select {
		case m := <-msgs:
			if p, ok := m.(voiceproto.PlaybackStartMessage); ok && p.Kind == voiceproto.PlaybackKindReply {
				playing = true
			}
		case err := <-closeErr:
			t.Fatalf("closed before playback started: %v", err)
		case <-started:
			t.Fatal("expected reply playback to start before the idle deadline")
		}
	}

	// Past the idle deadline, inside the grace bound: revoke access.
	time.Sleep(300 * time.Millisecond)
	deps.SetStanding("alice", StandingRevoked)
	deadline := time.After(time.Second)
	for {
		select {
		case m := <-msgs:
			if cm, isClose := m.(voiceproto.SessionCloseMessage); isClose && cm.Code == voiceproto.CloseCodeIdleTimeout {
				t.Fatal("session ended as idle instead of unauthorized")
			}
		case err := <-closeErr:
			if !websocket.IsCloseError(err, WSCloseUnauthorized) {
				t.Fatalf("close = %v, want code %d", err, WSCloseUnauthorized)
			}
			return
		case <-deadline:
			t.Fatal("revocation during grace did not end the session promptly")
		}
	}
}
