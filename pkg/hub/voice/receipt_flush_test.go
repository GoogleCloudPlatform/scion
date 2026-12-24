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
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

type blockingReceiptProvider struct {
	planGate       chan struct{}
	receiptEntered chan struct{}
	receiptRelease chan struct{}
	receiptDone    chan struct{}

	enterOnce sync.Once
	doneOnce  sync.Once
}

func newBlockingReceiptProvider() *blockingReceiptProvider {
	return &blockingReceiptProvider{
		planGate:       make(chan struct{}),
		receiptEntered: make(chan struct{}),
		receiptRelease: make(chan struct{}),
		receiptDone:    make(chan struct{}),
	}
}

func (p *blockingReceiptProvider) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	select {
	case <-p.planGate:
	case <-ctx.Done():
		return voiceproto.ProviderPlan{}, ctx.Err()
	}
	reqID := req.RequestID
	if reqID == "" {
		reqID = "req_receipt_flush_1"
	}
	return voiceproto.ProviderPlan{
		ToolCall: &voiceproto.ProviderToolCall{
			ProviderToolCallID: "ptc_receipt_flush_1",
			RequestID:          reqID,
			TargetHint:         "agent-alpha",
			ProjectHint:        "proj-alpha",
			Body:               "check status",
		},
	}, nil
}

func (p *blockingReceiptProvider) RespondToReceipt(ctx context.Context, _ string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	p.enterOnce.Do(func() { close(p.receiptEntered) })
	defer p.doneOnce.Do(func() { close(p.receiptDone) })
	select {
	case <-p.receiptRelease:
		return voiceproto.SpokenResponse{
			Text:       "Delivered to " + receipt.Recipient + ".",
			FrameCount: 2,
		}, nil
	case <-ctx.Done():
		return voiceproto.SpokenResponse{}, ctx.Err()
	}
}

func (p *blockingReceiptProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	if frameCount <= 0 {
		frameCount = 2
	}
	frameBytes := format.BytesPerFrame()
	if frameBytes <= 0 {
		frameBytes = 640
	}
	frames := make([][]byte, frameCount)
	for i := range frames {
		buf := make([]byte, frameBytes)
		buf[0] = byte(i + 1)
		frames[i] = buf
	}
	return frames, nil
}

type stubReceiptDispatcher struct{}

func (d *stubReceiptDispatcher) ResolveTarget(_ context.Context, _ voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied, Reason: "not implemented"}, nil
}

func (d *stubReceiptDispatcher) Dispatch(_ context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{
		RequestID: req.RequestID,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: "msg_receipt_flush_1",
		Recipient: req.TargetHint,
		Project:   req.ProjectHint,
	}, nil
}

func (d *stubReceiptDispatcher) Reconcile(_ context.Context, requestID string) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{
		RequestID: requestID,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: "msg_receipt_flush_1",
		Recipient: "agent-alpha",
		Project:   "proj-alpha",
	}, nil
}

func startBlockedReceiptTurn(t *testing.T, conn *websocket.Conn, epoch uint64, prov *blockingReceiptProvider) {
	t.Helper()
	writeControl(t, conn, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       epoch,
		UtteranceID: "utt-receipt-1",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame())
	bin, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version:  voiceproto.ProtocolVersion,
		Kind:     voiceproto.FrameKindInput,
		StreamID: 1,
		Epoch:    epoch,
		Sequence: 0,
		Payload:  pcm,
	})
	if err != nil {
		t.Fatalf("EncodeAudioFrame: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, bin); err != nil {
		t.Fatalf("WriteMessage(binary): %v", err)
	}
	writeControl(t, conn, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: "utt-receipt-1",
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})
	// Send activity.update as the final inbound frame; no further inbound frames
	// are sent after this point.
	writeControl(t, conn, voiceproto.ActivityUpdateMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeActivityUpdate,
		Epoch:    epoch,
		Presence: voiceproto.PresenceActive,
	})
	// Allow the read loop to process activity.update and run its flushOutbound
	// while PlanUtterance is still gated, ensuring activity.update cannot mask
	// missing mid-turn tool.result flushing.
	time.Sleep(30 * time.Millisecond)
	close(prov.planGate)

	select {
	case <-prov.receiptEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for provider.RespondToReceipt to be entered")
	}
}

func dialBlockedReceiptSession(t *testing.T, cfg Config, prov *blockingReceiptProvider) (*websocket.Conn, voiceproto.SessionReadyMessage) {
	t.Helper()
	deps := newFakeDeps()
	cfg.EnforcePreSendGround = false // stub blockingReceiptProvider exercises RespondToReceipt flush
	cfg.SessionFactory = func(sessionID string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
		sessCfg.SessionID = sessionID
		return voiceproto.NewSession(prov, &stubReceiptDispatcher{}, sessCfg)
	}
	ts, _ := startTestServer(t, deps, cfg)

	dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1}}
	conn, resp, err := dialer.Dial(wsURL(ts), http.Header{
		"Authorization": []string{"Bearer user:alice"},
	})
	if err != nil {
		t.Fatalf("Dial failed: %v (resp=%v)", err, resp)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:                     voiceproto.ProtocolVersion,
		Type:                  voiceproto.TypeSessionHello,
		ClientKind:            voiceproto.ClientKindCLI,
		Audio:                 voiceproto.DefaultAudioFormat(),
		RequestedCreditWindow: 12,
	})
	ready, ok := readControl(t, conn).(voiceproto.SessionReadyMessage)
	if !ok {
		t.Fatalf("expected SessionReadyMessage")
	}
	return conn, ready
}

func TestVoiceWS_ToolResultFlushedPromptlyWhileRespondToReceiptBlocked(t *testing.T) {
	prov := newBlockingReceiptProvider()
	defer func() {
		select {
		case <-prov.receiptRelease:
		default:
			close(prov.receiptRelease)
		}
	}()

	conn, ready := dialBlockedReceiptSession(t, DefaultConfig(), prov)
	startBlockedReceiptTurn(t, conn, ready.Epoch, prov)

	// RespondToReceipt is still blocked; tool.result must arrive promptly with
	// no further inbound frames after activity.update.
	_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("expected prompt tool.result while RespondToReceipt is blocked, got error: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text frame for tool.result, got frame type %d", mt)
	}
	msg, err := voiceproto.UnmarshalMessage(data)
	if err != nil {
		t.Fatalf("UnmarshalMessage: %v", err)
	}
	tr, ok := msg.(voiceproto.ToolResultMessage)
	if !ok {
		t.Fatalf("expected ToolResultMessage, got %T (%s)", msg, msg.MessageType())
	}
	if tr.Outcome != voiceproto.ToolOutcomeAccepted || tr.MessageID != "msg_receipt_flush_1" || tr.Recipient != "agent-alpha" {
		t.Fatalf("unexpected tool.result payload: %+v", tr)
	}

	// Confirm RespondToReceipt is still blocked after tool.result was received.
	select {
	case <-prov.receiptDone:
		t.Fatal("expected RespondToReceipt to still be blocked when tool.result arrived")
	default:
	}
}

func TestVoiceWS_ToolResultExactlyOnceAndOrderedOnLateRespondToReceipt(t *testing.T) {
	prov := newBlockingReceiptProvider()
	releaseOnce := sync.Once{}
	release := func() { releaseOnce.Do(func() { close(prov.receiptRelease) }) }
	defer release()

	conn, ready := dialBlockedReceiptSession(t, DefaultConfig(), prov)
	startBlockedReceiptTurn(t, conn, ready.Epoch, prov)

	// 1. tool.result arrives promptly while RespondToReceipt is still blocked.
	_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("expected prompt tool.result while RespondToReceipt is blocked, got error: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text frame, got %d", mt)
	}
	firstMsg, err := voiceproto.UnmarshalMessage(data)
	if err != nil {
		t.Fatalf("UnmarshalMessage: %v", err)
	}
	if _, ok := firstMsg.(voiceproto.ToolResultMessage); !ok {
		t.Fatalf("expected ToolResultMessage first, got %T", firstMsg)
	}

	// 2. Complete RespondToReceipt late and read all remaining turn output.
	release()

	var (
		order            []voiceproto.MessageType
		toolResultCount  = 1
		gotPlaybackStart *voiceproto.PlaybackStartMessage
		gotPlaybackEnd   bool
		binaryFrames     int
	)
	order = append(order, firstMsg.MessageType())

	for !gotPlaybackEnd || (gotPlaybackStart != nil && binaryFrames < gotPlaybackStart.TotalFrames) {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage after late RespondToReceipt: %v", err)
		}
		switch mt {
		case websocket.TextMessage:
			m, err := voiceproto.UnmarshalMessage(raw)
			if err != nil {
				t.Fatalf("UnmarshalMessage: %v", err)
			}
			order = append(order, m.MessageType())
			switch v := m.(type) {
			case voiceproto.ToolResultMessage:
				toolResultCount++
			case voiceproto.PlaybackStartMessage:
				cp := v
				gotPlaybackStart = &cp
			case voiceproto.PlaybackEndMessage:
				gotPlaybackEnd = true
			}
		case websocket.BinaryMessage:
			if gotPlaybackStart == nil {
				t.Fatal("received binary audio frame before playback.start")
			}
			binaryFrames++
		default:
			t.Fatalf("unexpected WebSocket frame type %d", mt)
		}
	}

	if toolResultCount != 1 {
		t.Fatalf("tool.result count = %d, want exactly 1 (order=%v)", toolResultCount, order)
	}
	wantOrder := []voiceproto.MessageType{
		voiceproto.TypeToolResult,
		voiceproto.TypePlaybackStart,
		voiceproto.TypeCaptionUpdate,
		voiceproto.TypePlaybackEnd,
	}
	if len(order) != len(wantOrder) {
		t.Fatalf("message order = %v, want %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("message order[%d] = %s, want %s (full order=%v)", i, order[i], wantOrder[i], order)
		}
	}
	if binaryFrames != 2 {
		t.Fatalf("binary playback frames = %d, want 2", binaryFrames)
	}
}

func TestVoiceWS_ToolResultExactlyOnceOnIdleTimeoutDuringBlockedRespondToReceipt(t *testing.T) {
	prov := newBlockingReceiptProvider()
	defer func() {
		select {
		case <-prov.receiptRelease:
		default:
			close(prov.receiptRelease)
		}
	}()

	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.IdleTimeout = time.Second
	cfg.Clock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	conn, ready := dialBlockedReceiptSession(t, cfg, prov)
	startBlockedReceiptTurn(t, conn, ready.Epoch, prov)

	// 1. tool.result must arrive promptly before IdleTimeout fires.
	_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("expected prompt tool.result before IdleTimeout, got error: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text frame, got %d", mt)
	}
	firstMsg, err := voiceproto.UnmarshalMessage(data)
	if err != nil {
		t.Fatalf("UnmarshalMessage: %v", err)
	}
	if _, ok := firstMsg.(voiceproto.ToolResultMessage); !ok {
		t.Fatalf("expected ToolResultMessage first, got %T", firstMsg)
	}

	// 2. Advance the fake clock past IdleTimeout while RespondToReceipt is still blocked.
	clockMu.Lock()
	now = now.Add(2 * time.Second)
	clockMu.Unlock()

	toolResultCount := 1
	gotIdleClose := false
	for {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) && ce.Code == websocket.CloseNormalClosure {
				break
			}
			t.Fatalf("unexpected read error waiting for idle timeout close: %v", err)
		}
		switch mt {
		case websocket.TextMessage:
			m, err := voiceproto.UnmarshalMessage(raw)
			if err != nil {
				t.Fatalf("UnmarshalMessage: %v", err)
			}
			switch v := m.(type) {
			case voiceproto.ToolResultMessage:
				toolResultCount++
			case voiceproto.SessionCloseMessage:
				if v.Code != voiceproto.CloseCodeIdleTimeout {
					t.Fatalf("session.close code = %s, want %s", v.Code, voiceproto.CloseCodeIdleTimeout)
				}
				gotIdleClose = true
			default:
				t.Fatalf("unexpected message before idle close: %T (%s)", m, m.MessageType())
			}
		case websocket.BinaryMessage:
			t.Fatal("unexpected binary audio frame while RespondToReceipt was blocked")
		}
	}

	if !gotIdleClose {
		t.Fatal("expected session.close(idle_timeout) before WebSocket close")
	}
	if toolResultCount != 1 {
		t.Fatalf("tool.result count = %d, want exactly 1", toolResultCount)
	}
}

// fallbackCueProvider returns an empty receipt response so the session emits its local fallback cue.
type fallbackCueProvider struct {
	*blockingReceiptProvider
}

func (p *fallbackCueProvider) RespondToReceipt(context.Context, string, voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "  "}, nil
}

func TestVoiceWS_SpokenFallbackAckProducesNoSessionError(t *testing.T) {
	prov := &fallbackCueProvider{newBlockingReceiptProvider()}
	deps := newFakeDeps()
	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // stub fallbackCueProvider exercises RespondToReceipt fallback ack
	cfg.SessionFactory = func(sessionID string, sessCfg voiceproto.SessionConfig) *voiceproto.Session {
		sessCfg.SessionID = sessionID
		return voiceproto.NewSession(prov, &stubReceiptDispatcher{}, sessCfg)
	}
	ts, _ := startTestServer(t, deps, cfg)
	dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1}}
	conn, resp, err := dialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial failed: %v (resp=%v)", err, resp)
	}
	t.Cleanup(func() { _ = conn.Close() })
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI, Audio: voiceproto.DefaultAudioFormat(), RequestedCreditWindow: 12,
	})
	ready, ok := readControl(t, conn).(voiceproto.SessionReadyMessage)
	if !ok {
		t.Fatalf("expected SessionReadyMessage")
	}
	// Reuse the turn driver; it waits for RespondToReceipt entry, so signal it.
	close(prov.receiptEntered)
	startBlockedReceiptTurn(t, conn, ready.Epoch, prov.blockingReceiptProvider)

	var cueStart *voiceproto.PlaybackStartMessage
	frames := 0
	for cueStart == nil || frames < min(cueStart.TotalFrames, 12) {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("reading cue stream: %v", err)
		}
		if mt == websocket.BinaryMessage {
			frames++
			continue
		}
		m, err := voiceproto.UnmarshalMessage(raw)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		switch v := m.(type) {
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error before ack: %+v", v)
		case voiceproto.PlaybackStartMessage:
			if v.Kind == voiceproto.PlaybackKindReceipt {
				cp := v
				cueStart = &cp
			}
		}
	}

	writeControl(t, conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready.Epoch,
		PlaybackID: cueStart.PlaybackID, Generation: cueStart.Generation, Seq: int64(frames - 1),
		Status: voiceproto.PlaybackAckProgress, CreditGrant: 1,
	})

	// No session.error may follow the ack.
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, raw, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if mt != websocket.TextMessage {
			continue
		}
		if m, err := voiceproto.UnmarshalMessage(raw); err == nil {
			if e, isErr := m.(voiceproto.SessionErrorMessage); isErr {
				t.Fatalf("session.error after valid cue ack: %+v", e)
			}
		}
	}
}
