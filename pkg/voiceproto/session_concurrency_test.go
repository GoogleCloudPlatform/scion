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

package voiceproto

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type blockingProvider struct {
	mu             sync.Mutex
	planEntered    chan struct{}
	planRelease    chan struct{}
	planErr        error
	planResult     ProviderPlan
	capturedReqs   []UtteranceRequest
	receiptEntered chan struct{}
	receiptRelease chan struct{}
}

func (p *blockingProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	cp := req
	if len(req.AudioPCM16) > 0 {
		cp.AudioPCM16 = append([]byte(nil), req.AudioPCM16...)
	}
	p.mu.Lock()
	p.capturedReqs = append(p.capturedReqs, cp)
	p.mu.Unlock()

	if p.planEntered != nil {
		select {
		case p.planEntered <- struct{}{}:
		default:
		}
	}
	if p.planRelease != nil {
		select {
		case <-p.planRelease:
		case <-ctx.Done():
			return ProviderPlan{}, ctx.Err()
		}
	}
	if p.planErr != nil {
		return ProviderPlan{}, p.planErr
	}
	return p.planResult, nil
}

func (p *blockingProvider) RespondToReceipt(ctx context.Context, _ string, receipt ToolResultMessage) (SpokenResponse, error) {
	if p.receiptEntered != nil {
		select {
		case p.receiptEntered <- struct{}{}:
		default:
		}
	}
	if p.receiptRelease != nil {
		select {
		case <-p.receiptRelease:
		case <-ctx.Done():
			return SpokenResponse{}, ctx.Err()
		}
	}
	return SpokenResponse{Text: "Sent to " + receipt.Recipient + ".", FrameCount: 2}, nil
}

func (p *blockingProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format AudioFormat, frameCount int) ([][]byte, error) {
	if frameCount <= 0 {
		frameCount = 2
	}
	bpf := format.BytesPerFrame()
	if bpf <= 0 {
		bpf = DefaultAudioFormat().BytesPerFrame()
	}
	out := make([][]byte, frameCount)
	for i := range frameCount {
		out[i] = make([]byte, bpf)
	}
	return out, nil
}

func TestSession_PCM16BufferingCommitAndDiscard(t *testing.T) {
	ctx := context.Background()
	prov := &blockingProvider{
		planResult: ProviderPlan{DirectReply: "Which agent did you mean?"},
	}
	disp := NewSimDispatcher(nil)
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:         "vs_pcm_test",
		MaxUtteranceBytes: 1024,
	})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindCLI,
		Audio:      DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}

	// 1. Discard path: buffer frames then discard -> zero PlanUtterance calls.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_disc", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_disc", ""); err != nil {
		t.Fatalf("HandleInputStart(discard): %v", err)
	}
	if err := sess.HandleInputFrame(AudioFrame{
		Version: ProtocolVersion, Kind: FrameKindInput, StreamID: 1, Epoch: ready.Epoch, Sequence: 0,
		Payload: []byte{0x11, 0x22, 0x33, 0x44},
	}); err != nil {
		t.Fatalf("HandleInputFrame(discard): %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_disc", StreamID: 1, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
	}); err != nil {
		t.Fatalf("HandleInputEnd(discard): %v", err)
	}
	prov.mu.Lock()
	if len(prov.capturedReqs) != 0 {
		t.Fatalf("expected 0 PlanUtterance calls on discard, got %d", len(prov.capturedReqs))
	}
	prov.mu.Unlock()

	// 2. Commit path: two ordered frames arrive intact (first & last samples preserved).
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_comm", StreamID: 2, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_comm", ""); err != nil {
		t.Fatalf("HandleInputStart(commit): %v", err)
	}
	chunkA := []byte{0x01, 0x02, 0x03, 0x04}
	chunkB := []byte{0x05, 0x06, 0x07, 0x08}
	for seq, payload := range [][]byte{chunkA, chunkB} {
		if err := sess.HandleInputFrame(AudioFrame{
			Version: ProtocolVersion, Kind: FrameKindInput, StreamID: 2, Epoch: ready.Epoch, Sequence: uint64(seq),
			Payload: payload,
		}); err != nil {
			t.Fatalf("HandleInputFrame(%d): %v", seq, err)
		}
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_comm", StreamID: 2, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd(commit): %v", err)
	}
	prov.mu.Lock()
	if len(prov.capturedReqs) != 1 {
		t.Fatalf("expected 1 PlanUtterance call, got %d", len(prov.capturedReqs))
	}
	gotPCM := prov.capturedReqs[0].AudioPCM16
	prov.mu.Unlock()
	wantPCM := append(append([]byte(nil), chunkA...), chunkB...)
	if !bytes.Equal(gotPCM, wantPCM) {
		t.Fatalf("captured PCM16 = %x, want %x", gotPCM, wantPCM)
	}

	// 3. Exceeding MaxUtteranceBytes fails closed and clears activeInput.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_big", StreamID: 3, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_big", ""); err != nil {
		t.Fatalf("HandleInputStart(big): %v", err)
	}
	if err := sess.HandleInputFrame(AudioFrame{
		Version: ProtocolVersion, Kind: FrameKindInput, StreamID: 3, Epoch: ready.Epoch, Sequence: 0,
		Payload: make([]byte, 1025),
	}); err == nil {
		t.Fatal("expected error when utterance buffer exceeds MaxUtteranceBytes")
	}
	if sess.HasActiveInput() {
		t.Fatal("activeInput should be cleared after buffer limit violation")
	}
	// Verify talking state was also released so subsequent delayed replies are not blocked.
	_, _ = sess.DrainOutbound()
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg_after_overflow",
		Sender:    "build-red",
		Project:   "red",
		Summary:   "Build ready.",
	}); err != nil {
		t.Fatalf("DeliverDelayedReply after buffer overflow: %v", err)
	}
	afterMsgs, _ := sess.DrainOutbound()
	sawPlayback := false
	for _, m := range afterMsgs {
		if ps, ok := m.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindReply {
			sawPlayback = true
		}
	}
	if !sawPlayback {
		t.Fatal("expected delayed reply playback after utterance buffer overflow released talking state")
	}

	// 4. DiscardActiveInput zeroes and clears buffered PCM16 immediately.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_drop", StreamID: 4, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_drop", ""); err != nil {
		t.Fatalf("HandleInputStart(drop): %v", err)
	}
	if err := sess.HandleInputFrame(AudioFrame{
		Version: ProtocolVersion, Kind: FrameKindInput, StreamID: 4, Epoch: ready.Epoch, Sequence: 0,
		Payload: []byte{0x99, 0x88, 0x77, 0x66},
	}); err != nil {
		t.Fatalf("HandleInputFrame(drop): %v", err)
	}
	sess.DiscardActiveInput()
	if sess.HasActiveInput() {
		t.Fatal("activeInput should be cleared after DiscardActiveInput")
	}
}

func TestSession_SanitizesProviderErrorsInSessionError(t *testing.T) {
	ctx := context.Background()
	prov := &blockingProvider{
		planErr: errors.New("env GEMINI_API_KEY not set: secret-value-xyz"),
	}
	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{SessionID: "vs_err_sanitize"})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_ = sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_err", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_err", "hello")
	_ = sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_err", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	})

	msgs, _ := sess.DrainOutbound()
	foundErr := false
	for _, m := range msgs {
		if em, ok := m.(SessionErrorMessage); ok && em.Code == ErrCodeProviderError {
			foundErr = true
			if strings.Contains(em.Message, "GEMINI_API_KEY") || strings.Contains(em.Message, "secret-value-xyz") {
				t.Fatalf("raw internal error leaked to client session.error: %q", em.Message)
			}
		}
	}
	if !foundErr {
		t.Fatal("expected ErrCodeProviderError session.error message")
	}
}

func TestSession_UnlockedProviderIOAllowsConcurrentReplyAndCancel(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	clock := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}

	prov := &blockingProvider{
		planEntered: make(chan struct{}, 1),
		planRelease: make(chan struct{}),
		planResult:  ProviderPlan{DirectReply: "Late result that must be dropped"},
	}
	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{
		SessionID:   "vs_concurrent",
		IdleTimeout: 30 * time.Second,
		Clock:       clock,
	})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess.DrainOutbound()

	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_slow", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_slow", "slow utterance"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- sess.HandleInputEnd(ctx, InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u_slow", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		})
	}()

	select {
	case <-prov.planEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PlanUtterance to start")
	}

	// While PlanUtterance is blocked, DeliverDelayedReply must NOT block and must queue the card.
	replyDone := make(chan error, 1)
	go func() {
		replyDone <- sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_concurrent_1",
			Sender:    "build-red",
			Project:   "red",
			Summary:   "Build finished cleanly.",
		})
	}()
	select {
	case err := <-replyDone:
		if err != nil {
			t.Fatalf("DeliverDelayedReply during blocked provider: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("DeliverDelayedReply blocked behind slow PlanUtterance (mutex not released)")
	}

	// Advance clock past idle timeout; CheckIdleTimeout must NOT block and must cancel the in-flight turn.
	clkMu.Lock()
	now = now.Add(31 * time.Second)
	clkMu.Unlock()
	if !sess.CheckIdleTimeout() {
		t.Fatal("expected CheckIdleTimeout to fire while provider was blocked")
	}

	close(prov.planRelease)
	select {
	case err := <-doneCh:
		_ = err
	case <-time.After(2 * time.Second):
		t.Fatal("HandleInputEnd did not exit after idle-timeout cancellation")
	}

	// Stale result must not have started playback after idle close.
	msgs, _ := sess.DrainOutbound()
	for _, m := range msgs {
		if m.MessageType() == TypePlaybackStart {
			t.Fatalf("stale provider result unexpectedly emitted playback.start: %+v", m)
		}
	}
}

func TestSession_OnOutboundReadyFlushesToolResultBeforeRespondToReceipt(t *testing.T) {
	ctx := context.Background()
	prov := &blockingProvider{
		planResult: ProviderPlan{
			ToolCall: &ProviderToolCall{
				ProviderToolCallID: "ptc_1",
				RequestID:          "req_hook_1",
				TargetHint:         "build-red",
				ProjectHint:        "red",
				Body:               "ping",
			},
		},
		receiptEntered: make(chan struct{}, 1),
		receiptRelease: make(chan struct{}),
	}
	disp := NewSimDispatcher(nil)
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:   "vs_outbound_hook",
		IdleTimeout: 30 * time.Second,
	})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindCLI, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_, _ = sess.DrainOutbound()

	var (
		flushedMu     sync.Mutex
		flushed       []Message
		hook1Called   bool
		hook2Notified = make(chan struct{}, 4)
	)
	unregister1 := sess.SetOnOutboundReady(func() {
		flushedMu.Lock()
		hook1Called = true
		flushedMu.Unlock()
	})
	unregister2 := sess.SetOnOutboundReady(func() {
		// Calling DrainOutbound inside the hook verifies s.mu is NOT held.
		msgs, _ := sess.DrainOutbound()
		flushedMu.Lock()
		flushed = append(flushed, msgs...)
		flushedMu.Unlock()
		select {
		case hook2Notified <- struct{}{}:
		default:
		}
	})
	defer unregister2()

	// Unregistering the superseded hook must not clear the active hook.
	unregister1()

	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_hook", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_hook_1", "tell build-red ping"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- sess.HandleInputEnd(ctx, InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u_hook", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		})
	}()

	select {
	case <-hook2Notified:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SetOnOutboundReady callback")
	}
	select {
	case <-prov.receiptEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RespondToReceipt to start")
	}

	flushedMu.Lock()
	if hook1Called {
		flushedMu.Unlock()
		t.Fatal("superseded hook1 should not have been called")
	}
	if len(flushed) != 1 || flushed[0].MessageType() != TypeToolResult {
		flushedMu.Unlock()
		t.Fatalf("expected exactly 1 tool.result drained before RespondToReceipt, got %+v", flushed)
	}
	flushedMu.Unlock()

	close(prov.receiptRelease)
	if err := <-doneCh; err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}

	// Remaining outbound after RespondToReceipt must contain playback messages
	// and must NOT duplicate tool.result.
	rest, _ := sess.DrainOutbound()
	for _, m := range rest {
		if m.MessageType() == TypeToolResult {
			t.Fatalf("unexpected duplicate tool.result after RespondToReceipt: %+v", m)
		}
	}

	// ReconcileUnknown also triggers the hook when connected and reconciled.
	disp.ForceUnknown("req_reconcile_hook", &DispatchReceipt{
		RequestID: "req_reconcile_hook",
		Outcome:   ToolOutcomeAccepted,
		MessageID: "msg_reconcile_hook",
		Recipient: "build-red",
		Project:   "red",
	})
	if _, err := disp.Dispatch(ctx, DispatchRequest{
		RequestID: "req_reconcile_hook", TargetHint: "build-red", ProjectHint: "red", Body: "ping",
	}); err != nil {
		t.Fatalf("Dispatch(unknown): %v", err)
	}
	if _, err := sess.ReconcileUnknown(ctx, "req_reconcile_hook"); err != nil {
		t.Fatalf("ReconcileUnknown: %v", err)
	}
	select {
	case <-hook2Notified:
	case <-time.After(time.Second):
		t.Fatal("expected SetOnOutboundReady callback on ReconcileUnknown")
	}
	flushedMu.Lock()
	defer flushedMu.Unlock()
	if len(flushed) != 2 || flushed[1].MessageType() != TypeToolResult {
		t.Fatalf("expected reconciled tool.result to be flushed by hook, got %+v", flushed)
	}
}
