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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

type feedCompatDeps struct {
	*fakeDeps
	pending []ResolvedReply
}

func (d *feedCompatDeps) ListPendingReplies(_ context.Context, _ AuthSnapshot) ([]ResolvedReply, error) {
	return d.pending, nil
}

func TestHandler_SubprotocolFeedCorrelationNegotiationAndStrictV1Compat(t *testing.T) {
	pending := []ResolvedReply{
		{
			ReplyID:       "rep-row-1",
			DelegateID:    "del-1",
			SenderAgentID: "agent-1",
			Incoming: voiceproto.IncomingReply{
				MessageID:        "msg-reply-1",
				ReplyToMessageID: "msg-dispatch-1",
				Sender:           "builder",
				Project:          "alpha",
				Summary:          "Tests passed.",
				FrameCount:       2,
			},
		},
	}

	makeServer := func() *httptest.Server {
		base := newFakeDeps()
		base.checkOrigin = func(_ *http.Request) bool { return true }
		base.admit = func(_ *http.Request) AdmitResult {
			return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: "user-1"}}
		}
		deps := &feedCompatDeps{
			fakeDeps: base,
			pending:  pending,
		}
		h := NewHandler(deps, Config{
			ProviderMode: ProviderModeSimulator,
			HelloTimeout: 2 * time.Second,
		})
		return httptest.NewServer(h)
	}

	// Case 1: New client advertises ["scion.voice.v1.feed", "scion.voice.v1"].
	// Server negotiates scion.voice.v1.feed and emits reply_to_message_id.
	t.Run("feed_subprotocol_emits_correlation_fields", func(t *testing.T) {
		srv := makeServer()
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Feed, SubprotocolV1}}
		conn, _, err := dialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer func() { _ = conn.Close() }()

		if conn.Subprotocol() != SubprotocolV1Feed {
			t.Fatalf("subprotocol = %q, want %q", conn.Subprotocol(), SubprotocolV1Feed)
		}

		helloBytes, err := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("marshal hello: %v", err)
		}
		if err := conn.WriteMessage(websocket.TextMessage, helloBytes); err != nil {
			t.Fatalf("write hello: %v", err)
		}

		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var sawCard bool
		for range 10 {
			mt, raw, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("read failed: %v", err)
			}
			if mt != websocket.TextMessage {
				continue
			}
			msg, err := voiceproto.UnmarshalMessage(raw)
			if err != nil {
				t.Fatalf("UnmarshalMessage: %v", err)
			}
			if card, ok := msg.(voiceproto.ReplyCardMessage); ok {
				sawCard = true
				if card.ReplyToMessageID != "msg-dispatch-1" {
					t.Fatalf("reply_to_message_id = %q, want msg-dispatch-1", card.ReplyToMessageID)
				}
				break
			}
		}
		if !sawCard {
			t.Fatal("expected reply.card message")
		}
	})

	// Case 2: Strict legacy v1 client advertises only ["scion.voice.v1"].
	// Server negotiates scion.voice.v1 and omits reply_to_message_id so a
	// DisallowUnknownFields legacy decoder succeeds cleanly.
	t.Run("legacy_v1_subprotocol_omits_additive_fields", func(t *testing.T) {
		srv := makeServer()
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1}}
		conn, _, err := dialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer func() { _ = conn.Close() }()

		if conn.Subprotocol() != SubprotocolV1 {
			t.Fatalf("subprotocol = %q, want %q", conn.Subprotocol(), SubprotocolV1)
		}

		helloBytes, err := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("marshal hello: %v", err)
		}
		if err := conn.WriteMessage(websocket.TextMessage, helloBytes); err != nil {
			t.Fatalf("write hello: %v", err)
		}

		type legacyReplyCard struct {
			V             int                          `json:"v"`
			Type          voiceproto.MessageType       `json:"type"`
			Epoch         uint64                       `json:"epoch"`
			MessageID     string                       `json:"message_id"`
			Sender        string                       `json:"sender"`
			Project       string                       `json:"project"`
			Summary       string                       `json:"summary"`
			Link          string                       `json:"link,omitempty"`
			ArrivalSeq    uint64                       `json:"arrival_seq"`
			PlaybackState voiceproto.CardPlaybackState `json:"playback_state"`
			HasRemainder  bool                         `json:"has_remainder,omitempty"`
		}

		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var sawCard bool
		for range 10 {
			mt, raw, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("read failed: %v", err)
			}
			if mt != websocket.TextMessage {
				continue
			}
			var hdr voiceproto.EnvelopeHeader
			if err := json.Unmarshal(raw, &hdr); err != nil {
				t.Fatalf("unmarshal header: %v", err)
			}
			if hdr.Type == voiceproto.TypeReplyCard {
				sawCard = true
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				var card legacyReplyCard
				if err := dec.Decode(&card); err != nil {
					t.Fatalf("strict legacy v1 decoder rejected reply.card %s: %v", string(raw), err)
				}
				break
			}
		}
		if !sawCard {
			t.Fatal("expected reply.card message")
		}
	})
}
