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

// Private offline Hub WebSocket wire tests for ptone/scion#13330 (c669a4c1).
// Compiled into pkg/hub/voice only via `go test -overlay`; never committed.

import (
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestVM13330_Wire_CapabilityNegotiationAndPerEpochRenegotiation(t *testing.T) {
	deps := newFakeDeps()
	deps.recallOn = true
	cfg := DefaultConfig()
	ts, _ := startTestServer(t, deps, cfg)

	// 1. SubprotocolV1Ext + catchup_recap_v1 + recap_present_ack_v1 -> granted.
	dExt := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext}}
	conn, _, err := dExt.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial ext: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Visible: true, AudioReady: true,
		Capabilities: []string{voiceproto.CapabilityCatchupRecapV1, voiceproto.CapabilityRecapPresentAckV1},
	})
	ready1 := readControl(t, conn).(voiceproto.SessionReadyMessage)
	if !ready1.HasCapability(voiceproto.CapabilityRecapPresentAckV1) {
		t.Fatalf("expected recap_present_ack_v1 in epoch %d ready.capabilities, got %v", ready1.Epoch, ready1.Capabilities)
	}

	// 2. Reconnect on a new socket with the same SessionID omitting recap_present_ack_v1 -> dropped on new epoch.
	_ = conn.Close()
	conn2, _, err := dExt.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial ext reconnect: %v", err)
	}
	t.Cleanup(func() { _ = conn2.Close() })
	writeControl(t, conn2, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		SessionID: ready1.SessionID, Visible: true, AudioReady: true,
		Capabilities: []string{voiceproto.CapabilityCatchupRecapV1},
	})
	ready2 := readControl(t, conn2).(voiceproto.SessionReadyMessage)
	if ready2.Epoch <= ready1.Epoch {
		t.Fatalf("expected epoch to advance on reconnect hello: %d -> %d", ready1.Epoch, ready2.Epoch)
	}
	if ready2.HasCapability(voiceproto.CapabilityRecapPresentAckV1) {
		t.Fatalf("expected recap_present_ack_v1 dropped on epoch %d, got %v", ready2.Epoch, ready2.Capabilities)
	}

	// 3. Non-ext subprotocol -> never granted even if requested.
	dLegacy := websocket.Dialer{Subprotocols: []string{SubprotocolV1Recall}}
	connLegacy, _, err := dLegacy.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial legacy: %v", err)
	}
	t.Cleanup(func() { _ = connLegacy.Close() })
	writeControl(t, connLegacy, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityCatchupRecapV1, voiceproto.CapabilityRecapPresentAckV1},
	})
	readyLegacy := readControl(t, connLegacy).(voiceproto.SessionReadyMessage)
	if readyLegacy.HasCapability(voiceproto.CapabilityRecapPresentAckV1) {
		t.Fatalf("non-ext peer must not be granted recap_present_ack_v1: %v", readyLegacy.Capabilities)
	}
}

func TestVM13330_Wire_UnnegotiatedRecapPresentedClosesProtocolError(t *testing.T) {
	deps := newFakeDeps()
	deps.recallOn = true
	cfg := DefaultConfig()
	ts, _ := startTestServer(t, deps, cfg)

	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext}}
	conn, _, err := d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Visible: true, AudioReady: true,
		Capabilities: []string{voiceproto.CapabilityCatchupRecapV1},
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

	writeControl(t, conn, voiceproto.RecapPresentedMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeRecapPresented,
		Epoch: ready.Epoch, RecapID: "recap_0001", PlaybackID: "pb_0001", Generation: 1,
	})

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	gotErr := false
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if !gotErr {
				t.Fatalf("expected session.error(invalid_message) before close, got read err=%v", err)
			}
			break
		}
		msg, derr := voiceproto.UnmarshalMessage(data)
		if derr != nil {
			t.Fatalf("decode: %v", derr)
		}
		if em, ok := msg.(voiceproto.SessionErrorMessage); ok && em.Code == voiceproto.ErrCodeInvalidMessage {
			gotErr = true
		}
	}
}

func TestVM13330_Wire_AccountIsolation(t *testing.T) {
	deps := newFakeDeps()
	deps.recallOn = true
	cfg := DefaultConfig()
	ts, _ := startTestServer(t, deps, cfg)

	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext}}
	dialUser := func(token string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
		conn, _, err := d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer " + token}})
		if err != nil {
			t.Fatalf("Dial %s: %v", token, err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Visible: true, AudioReady: true,
			Capabilities: []string{voiceproto.CapabilityCatchupRecapV1, voiceproto.CapabilityRecapPresentAckV1},
		})
		return conn, readControl(t, conn).(voiceproto.SessionReadyMessage)
	}

	_, readyAlice := dialUser("user:alice")
	connBob, readyBob := dialUser("user:bob")

	if readyAlice.SessionID == readyBob.SessionID {
		t.Fatalf("distinct accounts must not share session ID: %q", readyAlice.SessionID)
	}

	// Bob sends a recap.presented with his own epoch and forged tuple -> silently rejected as stale, connection stays healthy.
	writeControl(t, connBob, voiceproto.RecapPresentedMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeRecapPresented,
		Epoch: readyBob.Epoch, RecapID: "recap_0001", PlaybackID: "pb_0001", Generation: 1,
	})
	// Confirm Bob's connection is still open and accepts a follow-up control frame.
	visTrue := true
	writeControl(t, connBob, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: readyBob.Epoch, Presence: voiceproto.PresenceActive, Visible: &visTrue,
	})
	// Reconnect Bob cleanly on a new socket to confirm session remained alive and epoch advances.
	_ = connBob.Close()
	_, readyBob2 := func() (*websocket.Conn, voiceproto.SessionReadyMessage) {
		c, _, derr := d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:bob"}})
		if derr != nil {
			t.Fatalf("Dial bob reconnect: %v", derr)
		}
		t.Cleanup(func() { _ = c.Close() })
		writeControl(t, c, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			SessionID: readyBob.SessionID, Visible: true, AudioReady: true,
			Capabilities: []string{voiceproto.CapabilityCatchupRecapV1, voiceproto.CapabilityRecapPresentAckV1},
		})
		return c, readControl(t, c).(voiceproto.SessionReadyMessage)
	}()
	if readyBob2.Epoch <= readyBob.Epoch {
		t.Fatalf("expected Bob's session to remain healthy and advance epoch: %d -> %d", readyBob.Epoch, readyBob2.Epoch)
	}
}
