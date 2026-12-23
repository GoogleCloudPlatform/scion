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
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func TestRecallFocusWire_CapabilityAdvertisedOnlyWhenRecallNegotiated(t *testing.T) {
	// 1. Recall enabled + SubprotocolV1Recall + client requests recall_focus_v1 -> echoes recall_focus_v1.
	wOn := newRecallWire(t, true, "The designer said I expect it by three.")
	connOn := wOn.dial(t, SubprotocolV1Recall, SubprotocolV1)
	writeControl(t, connOn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityRecallFocusV1},
	})
	readyOn := readControl(t, connOn).(voiceproto.SessionReadyMessage)
	if !readyOn.HasCapability(voiceproto.CapabilityRecallFocusV1) {
		t.Fatalf("recall subprotocol + hello cap: session.ready.capabilities = %v, want %q", readyOn.Capabilities, voiceproto.CapabilityRecallFocusV1)
	}

	// 2. Recall enabled + SubprotocolV1Recall + client did NOT request recall_focus_v1 -> MUST NOT echo recall_focus_v1.
	connNoReq := wOn.dial(t, SubprotocolV1Recall, SubprotocolV1)
	writeControl(t, connNoReq, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	readyNoReq := readControl(t, connNoReq).(voiceproto.SessionReadyMessage)
	if readyNoReq.HasCapability(voiceproto.CapabilityRecallFocusV1) {
		t.Fatalf("without hello request: session.ready.capabilities = %v, must NOT contain %q", readyNoReq.Capabilities, voiceproto.CapabilityRecallFocusV1)
	}

	// 3. Recall enabled + SubprotocolV1Ext with CapabilityRecall + CapabilityRecallFocusV1 -> echoes recall_focus_v1.
	connExt := wOn.dial(t, SubprotocolV1Ext, SubprotocolV1)
	writeControl(t, connExt, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityRecall, voiceproto.CapabilityRecallFocusV1},
	})
	readyExt := readControl(t, connExt).(voiceproto.SessionReadyMessage)
	if !readyExt.HasCapability(voiceproto.CapabilityRecallFocusV1) {
		t.Fatalf("ext+recall+focus: session.ready.capabilities = %v, want %q", readyExt.Capabilities, voiceproto.CapabilityRecallFocusV1)
	}

	// 4. Recall disabled even when client requests recall_focus_v1 -> MUST NOT echo recall_focus_v1.
	wOff := newRecallWire(t, false, "The designer said I expect it by three.")
	connOff := wOff.dial(t, SubprotocolV1Recall, SubprotocolV1)
	writeControl(t, connOff, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityRecallFocusV1},
	})
	readyOff := readControl(t, connOff).(voiceproto.SessionReadyMessage)
	if readyOff.HasCapability(voiceproto.CapabilityRecallFocusV1) {
		t.Fatalf("recall disabled: session.ready.capabilities = %v, must NOT contain %q", readyOff.Capabilities, voiceproto.CapabilityRecallFocusV1)
	}
}

// TestRecallFocusWire_PreS5UnknownCardActionReproCloses1002 reproduces the
// pre-S5 failure mode offline: when a Hub's CardActionMessage.Validate() does
// not recognize a card.action kind (as pre-S5 Hubs did for focus/clear_focus),
// DecodeClientMessage fails and the WS handler closes the connection with
// 1002 Protocol Error. S5 avoids this by advertising CapabilityRecallFocus and
// handling focus/clear_focus natively.
func TestRecallFocusWire_PreS5UnknownCardActionReproCloses1002(t *testing.T) {
	w := newRecallWire(t, true, "The designer said I expect it by three.")
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1)
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

	// Send an unrecognized card.action to reproduce the pre-S5 decoder path.
	raw := []byte(`{"v":1,"type":"card.action","epoch":1,"message_id":"msg-9","action":"pre_s5_unrecognized_action"}`)
	if ready.Epoch != 1 {
		t.Fatalf("unexpected epoch %d", ready.Epoch)
	}
	if err := conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	saw1002 := false
	for range 4 {
		_, _, err := conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) && ce.Code == websocket.CloseProtocolError {
				saw1002 = true
			}
			break
		}
	}
	if !saw1002 {
		t.Fatal("expected unrecognized card.action to close WS with 1002 Protocol Error (pre-S5 repro)")
	}
}

func TestRecallFocusWire_RefusalReturnsFocusUnavailableAndKeepsWSOpen(t *testing.T) {
	w := newRecallWire(t, true, "The designer said I expect it by three.")
	w.deps.readRecall = func(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
		if q.SourceRef != nil && q.SourceRef.MessageID == "msg-9" {
			return recallETAFacts(), nil
		}
		return recall.Facts{Status: recall.StatusEmpty, AsOf: time.Now().UTC()}, nil
	}
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1)
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

	// Send card.action focus for an unknown/unauthorized message_id.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "msg-unknown-forged", Action: voiceproto.CardActionFocus,
	})
	errMsg, ok := readControl(t, conn).(voiceproto.SessionErrorMessage)
	if !ok {
		t.Fatalf("expected SessionErrorMessage for unknown focus")
	}
	if errMsg.Code != voiceproto.ErrCodeFocusUnavailable || !errMsg.Recoverable {
		t.Fatalf("got SessionErrorMessage %+v, want code=%q recoverable=true", errMsg, voiceproto.ErrCodeFocusUnavailable)
	}

	// WS MUST remain open and usable: send clear_focus and a valid focus + turn.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, Action: voiceproto.CardActionClearFocus,
	})
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "msg-9", Action: voiceproto.CardActionFocus,
	})
	// Prove WS is still alive by sending an activity update and a second unknown focus.
	writeControl(t, conn, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: ready.Epoch, Presence: voiceproto.PresenceActive,
	})
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "msg-still-unknown", Action: voiceproto.CardActionFocus,
	})
	errMsg2, ok := readControl(t, conn).(voiceproto.SessionErrorMessage)
	if !ok || errMsg2.Code != voiceproto.ErrCodeFocusUnavailable {
		t.Fatalf("WS did not remain usable after focus_unavailable: got %+v", errMsg2)
	}
	if len(w.disp.SentDMs()) != 0 {
		t.Fatalf("focus actions must cause 0 dispatches, got %d", len(w.disp.SentDMs()))
	}
}

func TestRecallFocusWire_OlderBrowserCompatAndFocusRoundTrip(t *testing.T) {
	var mu sync.Mutex
	var queries []recall.Query

	deps := newFakeDeps()
	deps.recallOn = true
	deps.readRecall = func(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
		mu.Lock()
		queries = append(queries, q)
		mu.Unlock()
		if q.SourceRef != nil && q.SourceRef.MessageID == "msg-9" {
			return recallETAFacts(), nil
		}
		return recall.Facts{Status: recall.StatusEmpty, AsOf: time.Now().UTC()}, nil
	}
	prov := voiceproto.NewSimProvider()
	prov.RegisterReadRoute("", voiceproto.ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1, Exact: true}}},
		Answer: func(recall.Facts) (voiceproto.SpokenResponse, error) {
			return voiceproto.SpokenResponse{Text: "The designer said I expect it by three.", FrameCount: 2}, nil
		},
	})
	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, disp, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	w := &recallWire{ts: ts, deps: deps, disp: disp, prov: prov}

	// Older browser dials SubprotocolV1Recall without requesting any hello capabilities.
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1)
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

	// Send focus for durable msg-9, then commit an un-hinted exact turn.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "msg-9", Action: voiceproto.CardActionFocus,
	})
	writeControl(t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_exact", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	writeControl(t, conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_exact", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var sawVerified bool
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		if as, ok := msg.(voiceproto.AnswerSourceMessage); ok && as.State == voiceproto.AnswerSourceVerified {
			sawVerified = true
		}
		if c, ok := msg.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
			break
		}
	}
	if !sawVerified {
		t.Fatal("expected verified answer.source bound to focused msg-9")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(queries) < 2 || queries[len(queries)-1].SourceRef == nil || queries[len(queries)-1].SourceRef.MessageID != "msg-9" {
		t.Fatalf("expected exact turn to bind to focused msg-9, queries=%+v", queries)
	}
	if len(w.disp.SentDMs()) != 0 {
		t.Fatalf("expected 0 dispatches, got %d", len(w.disp.SentDMs()))
	}
}
