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
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

type catchupFakeDeps struct {
	*fakeDeps

	replyMu        sync.Mutex
	pendingReplies []ResolvedReply
	resolvedByID   map[string]ResolvedReply
	wakeCh         chan ReplyWake
}

func newCatchupFakeDeps(initial []ResolvedReply) *catchupFakeDeps {
	byID := make(map[string]ResolvedReply, len(initial))
	for _, r := range initial {
		byID[r.ReplyID] = r
	}
	return &catchupFakeDeps{
		fakeDeps:       newFakeDeps(),
		pendingReplies: slices.Clone(initial),
		resolvedByID:   byID,
		wakeCh:         make(chan ReplyWake, 8),
	}
}

func (d *catchupFakeDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return d.wakeCh, func() {}
}

func (d *catchupFakeDeps) SubscribeReplyStateChanges(_ string) (<-chan ReplyStateChanged, func()) {
	return nil, func() {}
}

func (d *catchupFakeDeps) ListPendingReplies(_ context.Context, _ AuthSnapshot) ([]ResolvedReply, error) {
	d.replyMu.Lock()
	defer d.replyMu.Unlock()
	return slices.Clone(d.pendingReplies), nil
}

func (d *catchupFakeDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	d.replyMu.Lock()
	defer d.replyMu.Unlock()
	r, ok := d.resolvedByID[replyID]
	if !ok {
		return nil, false, nil
	}
	cp := r
	return &cp, true, nil
}

func (d *catchupFakeDeps) PushLiveReply(r ResolvedReply) {
	d.replyMu.Lock()
	d.resolvedByID[r.ReplyID] = r
	d.replyMu.Unlock()
	d.wakeCh <- ReplyWake{
		ReplyID:       r.ReplyID,
		MessageID:     r.Incoming.MessageID,
		SenderAgentID: r.SenderAgentID,
	}
}

type catchupMockProvider struct {
	mu            sync.Mutex
	planCalls     int
	capturedBytes []int
	synthCalls    []string

	// Optional delay applied to SynthesizeSpeech calls matching delayPrefix
	// (empty delayPrefix matches all calls when synthDelay > 0).
	synthDelay  time.Duration
	delayPrefix string

	// Optional gate for deterministic slow-synthesis tests.
	blockPrefix  string
	blockOnce    atomic.Bool
	synthEntered chan string
	synthRelease chan struct{}
	ignoreCtx    bool
}

func (p *catchupMockProvider) PlanUtterance(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	p.mu.Lock()
	p.planCalls++
	p.capturedBytes = append(p.capturedBytes, len(req.AudioPCM16))
	p.mu.Unlock()
	return voiceproto.ProviderPlan{DirectReply: "Turn acknowledged."}, nil
}

func (p *catchupMockProvider) RespondToReceipt(_ context.Context, _ string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "Sent to " + receipt.Recipient + ".", FrameCount: 2}, nil
}

func (p *catchupMockProvider) SynthesizeSpeech(ctx context.Context, refID string, _ string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	p.mu.Lock()
	p.synthCalls = append(p.synthCalls, refID)
	p.mu.Unlock()

	if p.blockPrefix != "" && strings.HasPrefix(refID, p.blockPrefix) && p.blockOnce.CompareAndSwap(false, true) {
		if p.synthEntered != nil {
			select {
			case p.synthEntered <- refID:
			default:
			}
		}
		if p.synthRelease != nil {
			if p.ignoreCtx {
				<-p.synthRelease
			} else {
				select {
				case <-p.synthRelease:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}
	}

	if p.synthDelay > 0 && (p.delayPrefix == "" || strings.HasPrefix(refID, p.delayPrefix)) {
		timer := time.NewTimer(p.synthDelay)
		defer timer.Stop()
		if p.ignoreCtx {
			<-timer.C
		} else {
			select {
			case <-timer.C:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}

	if frameCount <= 0 {
		frameCount = 2
	}
	bpf := format.BytesPerFrame()
	if bpf <= 0 {
		bpf = voiceproto.DefaultAudioFormat().BytesPerFrame()
	}
	out := make([][]byte, frameCount)
	for i := range frameCount {
		out[i] = make([]byte, bpf)
	}
	return out, nil
}

func (p *catchupMockProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if err != nil {
		return nil, "", err
	}
	return frames, text, nil
}

func (p *catchupMockProvider) stats() (planCalls int, capturedBytes []int, synthCalls []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.planCalls, slices.Clone(p.capturedBytes), slices.Clone(p.synthCalls)
}

type wsEvent struct {
	at        time.Time
	isBinary  bool
	msg       voiceproto.Message
	frame     voiceproto.AudioFrame
	closeErr  error
	closeCode int
}

type wsReader struct {
	events chan wsEvent
	done   chan struct{}
}

func startWSReader(conn *websocket.Conn) *wsReader {
	r := &wsReader{
		events: make(chan wsEvent, 512),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(r.done)
		defer close(r.events)
		for {
			mt, data, err := conn.ReadMessage()
			now := time.Now()
			if err != nil {
				ev := wsEvent{at: now, closeErr: err}
				if ce, ok := err.(*websocket.CloseError); ok {
					ev.closeCode = ce.Code
				}
				r.events <- ev
				return
			}
			switch mt {
			case websocket.TextMessage:
				m, uerr := voiceproto.UnmarshalMessage(data)
				if uerr != nil {
					r.events <- wsEvent{at: now, closeErr: uerr}
					return
				}
				r.events <- wsEvent{at: now, msg: m}
			case websocket.BinaryMessage:
				f, derr := voiceproto.DecodeAudioFrame(data)
				if derr != nil {
					r.events <- wsEvent{at: now, closeErr: derr}
					return
				}
				r.events <- wsEvent{at: now, isBinary: true, frame: f}
			}
		}
	}()
	return r
}

func sendPacedTurn(
	t *testing.T,
	conn *websocket.Conn,
	epoch uint64,
	uttID string,
	streamID uint32,
	frameCount int,
	interval time.Duration,
	onFrame func(seq int),
) (captureStart time.Time, captureEnd time.Time) {
	t.Helper()
	audioFmt := voiceproto.DefaultAudioFormat()
	payload := make([]byte, audioFmt.BytesPerFrame())
	payload[0] = 0x42

	captureStart = time.Now()
	writeControl(t, conn, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       audioFmt,
	})

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for seq := range frameCount {
		if seq > 0 {
			<-ticker.C
		}
		raw, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version:  voiceproto.ProtocolVersion,
			Kind:     voiceproto.FrameKindInput,
			StreamID: streamID,
			Epoch:    epoch,
			Sequence: uint64(seq),
			Payload:  payload,
		})
		if err != nil {
			t.Fatalf("EncodeAudioFrame(%d): %v", seq, err)
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, raw); err != nil {
			t.Fatalf("WriteMessage(frame %d): %v", seq, err)
		}
		if onFrame != nil {
			onFrame(seq)
		}
	}

	captureEnd = time.Now()
	writeControl(t, conn, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})
	return captureStart, captureEnd
}

func dialAndHello(t *testing.T, ts *httptest.Server) (*websocket.Conn, *wsReader, voiceproto.SessionReadyMessage) {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{
		"Authorization": []string{"Bearer user:alice"},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI,
		Audio:      voiceproto.DefaultAudioFormat(),
	})

	reader := startWSReader(conn)
	select {
	case ev, ok := <-reader.events:
		if !ok || ev.closeErr != nil {
			t.Fatalf("connection closed waiting for session.ready: %v (code=%d)", ev.closeErr, ev.closeCode)
		}
		ready, ok := ev.msg.(voiceproto.SessionReadyMessage)
		if !ok {
			t.Fatalf("expected session.ready, got %#v", ev.msg)
		}
		return conn, reader, ready
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session.ready")
		return nil, nil, voiceproto.SessionReadyMessage{}
	}
}

func awaitReceiptAndPendingReply(
	t *testing.T,
	conn *websocket.Conn,
	reader *wsReader,
	epoch uint64,
	captureStart time.Time,
	captureEnd time.Time,
	expectReplyMsgID string,
) {
	t.Helper()

	var (
		sawReceiptStart   bool
		sawReceiptEnd     bool
		sawReplyCard      bool
		sawReplyStart     bool
		sawReplyEnd       bool
		activeReceiptPB   voiceproto.PlaybackStartMessage
		staleBinaryFrames int
		deadline          = time.After(8 * time.Second)
	)

	done := func() bool {
		if !sawReceiptEnd {
			return false
		}
		return expectReplyMsgID == "" || (sawReplyCard && sawReplyEnd)
	}

	for !done() {
		select {
		case ev, ok := <-reader.events:
			if !ok {
				t.Fatalf("websocket reader closed early (receiptEnd=%v replyCard=%v replyEnd=%v)", sawReceiptEnd, sawReplyCard, sawReplyEnd)
			}
			if ev.closeErr != nil {
				t.Fatalf("unexpected websocket close/error (code=%d): %v", ev.closeCode, ev.closeErr)
			}
			if ev.isBinary {
				if ev.at.After(captureStart) && ev.at.Before(captureEnd) {
					staleBinaryFrames++
				}
				continue
			}
			switch m := ev.msg.(type) {
			case voiceproto.SessionErrorMessage:
				t.Fatalf("unexpected session.error: code=%s msg=%q", m.Code, m.Message)
			case voiceproto.ReplyCardMessage:
				if expectReplyMsgID != "" && m.MessageID == expectReplyMsgID {
					sawReplyCard = true
				}
			case voiceproto.PlaybackStartMessage:
				switch m.Kind {
				case voiceproto.PlaybackKindReceipt:
					sawReceiptStart = true
					activeReceiptPB = m
				case voiceproto.PlaybackKindReply:
					if expectReplyMsgID != "" && slices.Contains(m.MessageIDs, expectReplyMsgID) {
						sawReplyStart = true
					}
				}
			case voiceproto.PlaybackEndMessage:
				if m.Reason == voiceproto.PlaybackEndGenerated {
					if sawReceiptStart && m.PlaybackID == activeReceiptPB.PlaybackID {
						sawReceiptEnd = true
						writeControl(t, conn, voiceproto.PlaybackAckMessage{
							V:          voiceproto.ProtocolVersion,
							Type:       voiceproto.TypePlaybackAck,
							Epoch:      epoch,
							PlaybackID: activeReceiptPB.PlaybackID,
							Generation: activeReceiptPB.Generation,
							Seq:        m.LastSentSeq,
							Status:     voiceproto.PlaybackAckCompleted,
						})
					} else if sawReplyStart {
						sawReplyEnd = true
					}
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn/reply completion (receiptStart=%v receiptEnd=%v replyCard=%v replyStart=%v replyEnd=%v)",
				sawReceiptStart, sawReceiptEnd, sawReplyCard, sawReplyStart, sawReplyEnd)
		}
	}

	if staleBinaryFrames > 0 {
		t.Fatalf("received %d stale binary playback frames during active capture", staleBinaryFrames)
	}
}

// Test 1: Control (no pending reply) — paced 20ms frames starting immediately
// on wire session.ready; first turn survives cleanly with zero close/error.
func TestVoiceWS_PacedInputAfterReady_ControlNoPendingReply(t *testing.T) {
	deps := newCatchupFakeDeps(nil)
	prov := &catchupMockProvider{}

	cfg := DefaultConfig()
	if cfg.MaxInputFramesPerSecond != 125 || cfg.MaxInputFramesBurst != 50 {
		t.Fatalf("unexpected default input rate limits: rate=%v burst=%v", cfg.MaxInputFramesPerSecond, cfg.MaxInputFramesBurst)
	}
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, reader, ready := dialAndHello(t, ts)

	const frameCount = 65 // > MaxInputFramesBurst (50), paced at 20ms (~1.3s)
	captureStart, captureEnd := sendPacedTurn(t, conn, ready.Epoch, "u_ctrl", 1, frameCount, 20*time.Millisecond, nil)
	awaitReceiptAndPendingReply(t, conn, reader, ready.Epoch, captureStart, captureEnd, "")

	planCalls, capturedBytes, _ := prov.stats()
	if planCalls != 1 {
		t.Fatalf("planCalls = %d, want 1", planCalls)
	}
	wantBytes := frameCount * voiceproto.DefaultAudioFormat().BytesPerFrame()
	if len(capturedBytes) != 1 || capturedBytes[0] != wantBytes {
		t.Fatalf("capturedBytes = %v, want [%d]", capturedBytes, wantBytes)
	}
}

// Test 2: Preexisting pending reply + delayed mock synthesis — paced 20ms
// frames starting on wire session.ready must not trigger burst-induced WS 1008,
// must deliver one intact committed turn, zero stale frames during capture, and
// recover/deliver the pending reply cleanly after the turn completes.
func TestVoiceWS_PacedInputAfterReady_PendingReplyDelayedSynthesis(t *testing.T) {
	pending := ResolvedReply{
		ReplyID:       "rep_catchup_1",
		SenderAgentID: "agent_red",
		Incoming: voiceproto.IncomingReply{
			MessageID:  "msg_catchup_1",
			Sender:     "build-red",
			Project:    "red",
			Summary:    "Build finished cleanly.",
			FrameCount: 2,
		},
	}
	deps := newCatchupFakeDeps([]ResolvedReply{pending})
	prov := &catchupMockProvider{
		synthDelay:  1500 * time.Millisecond,
		delayPrefix: "arrival_cue_",
	}

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, reader, ready := dialAndHello(t, ts)

	const frameCount = 65 // > MaxInputFramesBurst (50), paced at 20ms (~1.3s)
	captureStart, captureEnd := sendPacedTurn(t, conn, ready.Epoch, "u_catchup", 1, frameCount, 20*time.Millisecond, nil)
	awaitReceiptAndPendingReply(t, conn, reader, ready.Epoch, captureStart, captureEnd, "msg_catchup_1")

	planCalls, capturedBytes, _ := prov.stats()
	if planCalls != 1 {
		t.Fatalf("planCalls = %d, want 1", planCalls)
	}
	wantBytes := frameCount * voiceproto.DefaultAudioFormat().BytesPerFrame()
	if len(capturedBytes) != 1 || capturedBytes[0] != wantBytes {
		t.Fatalf("capturedBytes = %v, want [%d]", capturedBytes, wantBytes)
	}
}

// Test 3: Live reply arriving during ongoing input capture — synthesis defers
// cleanly until capture and the committed turn complete.
func TestVoiceWS_LiveReplyDuringActiveCapture_DefersSynthesis(t *testing.T) {
	deps := newCatchupFakeDeps(nil)
	prov := &catchupMockProvider{}

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, reader, ready := dialAndHello(t, ts)

	liveReply := ResolvedReply{
		ReplyID:       "rep_live_1",
		SenderAgentID: "agent_blue",
		Incoming: voiceproto.IncomingReply{
			MessageID:  "msg_live_1",
			Sender:     "deploy-blue",
			Project:    "blue",
			Summary:    "Deployment rolled out.",
			FrameCount: 2,
		},
	}

	const frameCount = 60
	var synthDuringCapture []string
	captureStart, captureEnd := sendPacedTurn(t, conn, ready.Epoch, "u_live", 1, frameCount, 20*time.Millisecond, func(seq int) {
		if seq == 10 {
			deps.PushLiveReply(liveReply)
		}
		if seq == frameCount-1 {
			_, _, synthDuringCapture = prov.stats()
		}
	})

	if len(synthDuringCapture) != 0 {
		t.Fatalf("expected zero SynthesizeSpeech calls during active capture, got %v", synthDuringCapture)
	}

	awaitReceiptAndPendingReply(t, conn, reader, ready.Epoch, captureStart, captureEnd, "msg_live_1")

	planCalls, capturedBytes, _ := prov.stats()
	if planCalls != 1 {
		t.Fatalf("planCalls = %d, want 1", planCalls)
	}
	wantBytes := frameCount * voiceproto.DefaultAudioFormat().BytesPerFrame()
	if len(capturedBytes) != 1 || capturedBytes[0] != wantBytes {
		t.Fatalf("capturedBytes = %v, want [%d]", capturedBytes, wantBytes)
	}
}

// Test 4: Slow synthesis already underway when input starts — no session lock
// blocks reads, zero stale playback frames after capture starts, one intact
// committed turn, pending card recoverable and delivered after turn completion,
// with normal rate limits strictly unchanged.
func TestVoiceWS_SlowSynthesisUnderwayWhenInputStarts(t *testing.T) {
	pending := ResolvedReply{
		ReplyID:       "rep_slow_1",
		SenderAgentID: "agent_green",
		Incoming: voiceproto.IncomingReply{
			MessageID:  "msg_slow_1",
			Sender:     "qa-green",
			Project:    "green",
			Summary:    "All integration tests passed.",
			FrameCount: 2,
		},
	}
	deps := newCatchupFakeDeps([]ResolvedReply{pending})
	prov := &catchupMockProvider{
		blockPrefix:  "msg_slow_1", // block on the reply synthesis AFTER cue synthesis finishes!
		synthEntered: make(chan string, 1),
		synthRelease: make(chan struct{}),
		ignoreCtx:    true, // worst-case: provider ignores ctx cancellation until released
	}
	var releaseOnce sync.Once
	releaseSynth := func() {
		releaseOnce.Do(func() {
			close(prov.synthRelease)
		})
	}
	defer releaseSynth()

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, reader, ready := dialAndHello(t, ts)

	// Wait until slow reply synthesis is confirmed underway BEFORE starting input capture.
	select {
	case ref := <-prov.synthEntered:
		if ref != "msg_slow_1" {
			t.Fatalf("unexpected synth ref %q", ref)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow reply synthesis to start")
	}

	// Send paced 20ms frames (> MaxInputFramesBurst) while slow synthesis is STILL blocked!
	const frameCount = 65
	captureStart, captureEnd := sendPacedTurn(t, conn, ready.Epoch, "u_slow_synth", 1, frameCount, 20*time.Millisecond, nil)

	// Unblock the slow synthesis now; its late result must be fenced as stale and
	// must NOT emit stale frames or mark the reply speech_failed.
	releaseSynth()

	awaitReceiptAndPendingReply(t, conn, reader, ready.Epoch, captureStart, captureEnd, "msg_slow_1")

	planCalls, capturedBytes, _ := prov.stats()
	if planCalls != 1 {
		t.Fatalf("planCalls = %d, want 1", planCalls)
	}
	wantBytes := frameCount * voiceproto.DefaultAudioFormat().BytesPerFrame()
	if len(capturedBytes) != 1 || capturedBytes[0] != wantBytes {
		t.Fatalf("capturedBytes = %v, want [%d]", capturedBytes, wantBytes)
	}
}
