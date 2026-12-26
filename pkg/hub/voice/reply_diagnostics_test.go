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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

// --- Offline reply diagnostics test deps & harnesses ---

type ackRecord struct {
	replyID string
	action  string
	reason  string
}

type replyDiagDeps struct {
	*fakeDeps

	rmu           sync.Mutex
	pending       []ResolvedReply
	byReplyID     map[string]ResolvedReply
	wakeCh        chan ReplyWake
	acks          []ackRecord
	dispatchCount atomic.Int32
	directory     []voiceproto.DirectoryAgent
}

func newReplyDiagDeps(t *testing.T) (*replyDiagDeps, *syncLogBuffer) {
	t.Helper()
	base, buf := newJSONLogDeps(t)
	return &replyDiagDeps{
		fakeDeps:  base,
		byReplyID: make(map[string]ResolvedReply),
		wakeCh:    make(chan ReplyWake, 32),
		directory: []voiceproto.DirectoryAgent{
			{AgentID: "build-bot", Project: "alpha", DisplayName: "Build Bot", Role: "build", Allowed: true},
		},
	}, buf
}

func (d *replyDiagDeps) addPending(r ResolvedReply) {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	d.pending = append(d.pending, r)
	d.byReplyID[r.ReplyID] = r
}

func (d *replyDiagDeps) registerAndWake(r ResolvedReply) {
	d.rmu.Lock()
	d.byReplyID[r.ReplyID] = r
	d.rmu.Unlock()
	d.wakeCh <- ReplyWake{
		ReplyID:       r.ReplyID,
		MessageID:     r.Incoming.MessageID,
		SenderAgentID: r.SenderAgentID,
	}
}

func (d *replyDiagDeps) presentedCount() int {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	n := 0
	for _, a := range d.acks {
		if a.action == "presented" {
			n++
		}
	}
	return n
}

func (d *replyDiagDeps) acknowledgedCount() int {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	n := 0
	for _, a := range d.acks {
		if a.action == "acknowledged" {
			n++
		}
	}
	return n
}

func (d *replyDiagDeps) ListAuthorizedDirectory(_ context.Context, _ AuthSnapshot) ([]voiceproto.DirectoryAgent, error) {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	return append([]voiceproto.DirectoryAgent(nil), d.directory...), nil
}

func (d *replyDiagDeps) ResolveDelegateTarget(_ context.Context, _ AuthSnapshot, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return voiceproto.ResolveTargetResult{
		Outcome: voiceproto.ResolveOutcomeResolved,
		Target: &voiceproto.ResolvedTarget{
			AgentID:     req.TargetHint,
			AgentSlug:   req.TargetHint,
			DisplayName: "Build Bot",
			ProjectID:   "alpha",
			ProjectSlug: "alpha",
			ProjectName: "alpha",
		},
	}, nil
}

func (d *replyDiagDeps) DispatchDelegate(_ context.Context, _ AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	n := d.dispatchCount.Add(1)
	return voiceproto.DispatchReceipt{
		RequestID: req.RequestID,
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: fmt.Sprintf("dm-%d", n),
		Recipient: req.TargetHint,
		Project:   "alpha",
	}, nil
}

func (d *replyDiagDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return d.wakeCh, func() {}
}

func (d *replyDiagDeps) SubscribeReplyStateChanges(_ string) (<-chan ReplyStateChanged, func()) {
	return nil, func() {}
}

func (d *replyDiagDeps) ListPendingReplies(_ context.Context, _ AuthSnapshot) ([]ResolvedReply, error) {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	return append([]ResolvedReply(nil), d.pending...), nil
}

func (d *replyDiagDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	r, ok := d.byReplyID[replyID]
	if !ok {
		return nil, false, nil
	}
	return &r, true, nil
}

func (d *replyDiagDeps) AckPendingReply(_ context.Context, _ AuthSnapshot, replyID, action, reason string) error {
	d.rmu.Lock()
	defer d.rmu.Unlock()
	d.acks = append(d.acks, ackRecord{replyID: replyID, action: action, reason: reason})
	return nil
}

// --- Deterministic barrier & scripted synthesis provider ---

type synthScript struct {
	fail       bool
	errText    string
	transcript string
	hold       chan struct{}
}

type scriptedReplyProvider struct {
	mu           sync.Mutex
	scripts      []synthScript
	replyCalls   int
	cueCalls     int
	planCalls    int
	planHolds    map[int]chan struct{}
	planEntered  chan int
	synthEntered chan int
}

func newScriptedReplyProvider() *scriptedReplyProvider {
	return &scriptedReplyProvider{
		planHolds:    make(map[int]chan struct{}),
		planEntered:  make(chan int, 16),
		synthEntered: make(chan int, 16),
	}
}

func (p *scriptedReplyProvider) enqueueScript(s synthScript) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scripts = append(p.scripts, s)
}

func (p *scriptedReplyProvider) replySynthCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.replyCalls
}

func (p *scriptedReplyProvider) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	p.mu.Lock()
	p.planCalls++
	n := p.planCalls
	hold := p.planHolds[n]
	p.mu.Unlock()
	select {
	case p.planEntered <- n:
	default:
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return voiceproto.ProviderPlan{}, ctx.Err()
		}
	}
	return voiceproto.ProviderPlan{ToolCall: &voiceproto.ProviderToolCall{
		ProviderToolCallID: fmt.Sprintf("tc-%d", n),
		TargetHint:         "build-bot",
		ProjectHint:        "alpha",
		Body:               fmt.Sprintf("check status %d", n),
	}}, nil
}

func (p *scriptedReplyProvider) RespondToReceipt(_ context.Context, _ string, _ voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "Sent to build bot.", FrameCount: 1}, nil
}

func (p *scriptedReplyProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	p.mu.Lock()
	p.cueCalls++
	p.mu.Unlock()
	if frameCount <= 0 {
		frameCount = 1
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, format.BytesPerFrame())
	}
	return out, nil
}

func (p *scriptedReplyProvider) SynthesizeSpeechWithTranscript(ctx context.Context, _ string, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	p.mu.Lock()
	p.replyCalls++
	n := p.replyCalls
	var sc synthScript
	if len(p.scripts) > 0 {
		sc = p.scripts[0]
		p.scripts = p.scripts[1:]
	} else {
		sc = synthScript{transcript: text}
	}
	p.mu.Unlock()

	select {
	case p.synthEntered <- n:
	default:
	}
	if sc.hold != nil {
		select {
		case <-sc.hold:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	if sc.fail {
		msg := sc.errText
		if msg == "" {
			msg = "synthetic provider failure"
		}
		return nil, "", errors.New(msg)
	}
	if frameCount <= 0 {
		frameCount = 2
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, format.BytesPerFrame())
	}
	return out, sc.transcript, nil
}

// --- Scripted offline loopback Gemini & OpenAI synthesis servers ---

type loopbackSynthBehavior struct {
	fail             bool
	transcriptChunks []string // nil = echo prompt; empty slice = omit transcript
}

type scriptedGeminiLoopback struct {
	srv      *httptest.Server
	mu       sync.Mutex
	behavior loopbackSynthBehavior
	calls    int
}

func newScriptedGeminiLoopback(t *testing.T) *scriptedGeminiLoopback {
	t.Helper()
	m := &scriptedGeminiLoopback{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup map[string]any
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})

		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			ccRaw, ok := raw["clientContent"]
			if !ok {
				continue
			}
			var cc struct {
				Turns []struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"turns"`
			}
			_ = json.Unmarshal(ccRaw, &cc)
			var prompt string
			if len(cc.Turns) > 0 && len(cc.Turns[0].Parts) > 0 {
				prompt = cc.Turns[0].Parts[0].Text
			}

			m.mu.Lock()
			m.calls++
			beh := m.behavior
			m.mu.Unlock()

			// Cue synthesis always succeeds so cue vs reply separation is testable.
			if strings.TrimSpace(prompt) == "cue" {
				pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame())
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"modelTurn": map[string]any{
							"parts": []map[string]any{
								{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
							},
						},
						"outputTranscription": map[string]any{"text": "cue"},
						"turnComplete":        true,
					},
				})
				continue
			}

			if beh.fail {
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{"turnComplete": true},
				})
				continue
			}

			pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
			chunks := beh.transcriptChunks
			if chunks == nil {
				chunks = []string{prompt}
			}
			if len(chunks) <= 1 {
				sc := map[string]any{
					"modelTurn": map[string]any{
						"parts": []map[string]any{
							{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
						},
					},
					"turnComplete": true,
				}
				if len(chunks) == 1 && chunks[0] != "" {
					sc["outputTranscription"] = map[string]any{"text": chunks[0]}
				}
				_ = conn.WriteJSON(map[string]any{"serverContent": sc})
				continue
			}
			// Stream multiple split transcript chunks before turnComplete.
			_ = conn.WriteJSON(map[string]any{
				"serverContent": map[string]any{
					"modelTurn": map[string]any{
						"parts": []map[string]any{
							{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
						},
					},
				},
			})
			for i, ch := range chunks {
				sc := map[string]any{
					"outputTranscription": map[string]any{"text": ch},
				}
				if i == len(chunks)-1 {
					sc["turnComplete"] = true
				}
				_ = conn.WriteJSON(map[string]any{"serverContent": sc})
			}
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *scriptedGeminiLoopback) wsURL() string {
	return "ws" + strings.TrimPrefix(m.srv.URL, "http")
}

func (m *scriptedGeminiLoopback) setBehavior(b loopbackSynthBehavior) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.behavior = b
}

type scriptedOpenAILoopback struct {
	srv      *httptest.Server
	mu       sync.Mutex
	behavior loopbackSynthBehavior
	calls    int
	nextResp atomic.Int64
}

func newScriptedOpenAILoopback(t *testing.T) *scriptedOpenAILoopback {
	t.Helper()
	m := &scriptedOpenAILoopback{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		_ = conn.WriteJSON(map[string]any{
			"type":    "session.created",
			"session": map[string]any{"id": "sess_mock", "type": "realtime"},
		})
		var upd map[string]any
		if err := conn.ReadJSON(&upd); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "session.updated",
			"session": map[string]any{
				"id":   "sess_mock",
				"type": "realtime",
				"audio": map[string]any{
					"input": map[string]any{
						"format":         map[string]any{"type": "audio/pcm", "rate": 24000},
						"turn_detection": nil,
					},
				},
			},
		})

		var pendingPrompt string
		for {
			var ev struct {
				Type string `json:"type"`
				Item *struct {
					Type    string `json:"type"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"item"`
			}
			if err := conn.ReadJSON(&ev); err != nil {
				return
			}
			switch ev.Type {
			case "conversation.item.create":
				if ev.Item != nil {
					for _, c := range ev.Item.Content {
						if c.Type == "input_text" && c.Text != "" {
							pendingPrompt = c.Text
							break
						}
					}
				}
			case "response.create":
				respID := fmt.Sprintf("resp_%d", m.nextResp.Add(1))
				prompt := pendingPrompt
				pendingPrompt = ""

				m.mu.Lock()
				m.calls++
				beh := m.behavior
				m.mu.Unlock()

				_ = conn.WriteJSON(map[string]any{
					"type":     "response.created",
					"response": map[string]any{"id": respID},
				})

				if strings.TrimSpace(prompt) == "cue" {
					pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame())
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio.delta",
						"response_id": respID,
						"delta":       base64.StdEncoding.EncodeToString(pcm),
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio_transcript.done",
						"response_id": respID,
						"transcript":  "cue",
					})
					_ = conn.WriteJSON(map[string]any{
						"type":     "response.done",
						"response": map[string]any{"id": respID, "status": "completed"},
					})
					continue
				}

				if !beh.fail {
					pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio.delta",
						"response_id": respID,
						"delta":       base64.StdEncoding.EncodeToString(pcm),
					})
					chunks := beh.transcriptChunks
					if chunks == nil {
						chunks = []string{prompt}
					}
					var joined strings.Builder
					for _, ch := range chunks {
						if ch == "" {
							continue
						}
						joined.WriteString(ch)
						_ = conn.WriteJSON(map[string]any{
							"type":        "response.output_audio_transcript.delta",
							"response_id": respID,
							"delta":       ch,
						})
					}
					if joined.Len() > 0 {
						_ = conn.WriteJSON(map[string]any{
							"type":        "response.output_audio_transcript.done",
							"response_id": respID,
							"transcript":  joined.String(),
						})
					}
				}
				_ = conn.WriteJSON(map[string]any{
					"type":     "response.done",
					"response": map[string]any{"id": respID, "status": "completed"},
				})
			}
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *scriptedOpenAILoopback) wsURL() string {
	return "ws" + strings.TrimPrefix(m.srv.URL, "http")
}

func (m *scriptedOpenAILoopback) setBehavior(b loopbackSynthBehavior) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.behavior = b
}

// --- Client reader helper ---

type diagClientReader struct {
	conn *websocket.Conn
	mu   sync.Mutex
	msgs []wireMsg
	bin  int
	done chan struct{}
}

func startDiagClientReader(conn *websocket.Conn) *diagClientReader {
	r := &diagClientReader{conn: conn, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			r.mu.Lock()
			if mt == websocket.BinaryMessage {
				r.bin++
			} else if m, uerr := voiceproto.UnmarshalMessage(data); uerr == nil {
				r.msgs = append(r.msgs, wireMsg{msg: m, raw: append([]byte(nil), data...)})
			}
			r.mu.Unlock()
		}
	}()
	return r
}

func (r *diagClientReader) snapshot() ([]wireMsg, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]wireMsg(nil), r.msgs...), r.bin
}

func (r *diagClientReader) waitFor(t *testing.T, desc string, pred func([]wireMsg) bool) []wireMsg {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := r.snapshot()
		if pred(msgs) {
			return msgs
		}
		time.Sleep(10 * time.Millisecond)
	}
	msgs, bin := r.snapshot()
	t.Fatalf("timed out waiting for %s (got %d msgs, %d binary frames)", desc, len(msgs), bin)
	return nil
}

func filterLogsByStage(records []diagLogRecord, stage string) []diagLogRecord {
	var out []diagLogRecord
	for _, r := range records {
		if r["stage"] == stage {
			out = append(out, r)
		}
	}
	return out
}

func waitForStageLog(t *testing.T, buf *syncLogBuffer, stage string, pred func(diagLogRecord) bool) diagLogRecord {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		for _, rec := range parseDiagLogs(t, buf) {
			if rec["stage"] != stage {
				continue
			}
			if pred == nil || pred(rec) {
				return rec
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for stage=%q; captured logs:\n%s", stage, buf.String())
	return nil
}

// =============================================================================
// 1. Deterministic Stalled-Synthesis Barrier Proof (Quiet Connection)
// =============================================================================

func TestReplyDiagnostics_StalledSynthesisBarrierProof(t *testing.T) {
	deps, buf := newReplyDiagDeps(t)
	prov := newScriptedReplyProvider()
	barrier := make(chan struct{})
	prov.enqueueScript(synthScript{
		hold:       barrier,
		transcript: "New message from build bot. Done.",
	})

	var sessMu sync.Mutex
	var sess *voiceproto.Session
	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		sessMu.Lock()
		defer sessMu.Unlock()
		sess = voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(deps.directory), sc)
		return sess
	}

	ts, _ := startTestServer(t, deps, cfg)
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	connRef := resp.Header.Get(VoiceRefHeader)
	if !reConnRef.MatchString(connRef) {
		t.Fatalf("connRef = %q", connRef)
	}

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	if !ready.DiagV1 || ready.SupportRef != connRef {
		t.Fatalf("ready = %+v, want diag_v1=true support_ref=%q", ready, connRef)
	}

	// Start client reader and keep connection completely quiet (zero traffic).
	reader := startDiagClientReader(conn)

	// Trigger live delayed reply wake.
	deps.registerAndWake(ResolvedReply{
		ReplyID:       "rep-barrier-1",
		SenderAgentID: "build-bot",
		Incoming: voiceproto.IncomingReply{
			MessageID:  "msg-barrier-1",
			Sender:     "build-bot",
			Project:    "alpha",
			Summary:    "Done.",
			FrameCount: 2,
		},
	})

	// Wait deterministically until delayed-reply TTS synthesis hits the barrier.
	select {
	case <-prov.synthEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for delayed-reply synthesis to enter barrier")
	}

	// Brief settling window while barrier is held on a quiet connection.
	time.Sleep(80 * time.Millisecond)

	// --- Assertions WHILE barrier is held (post-#7778 pre-synthesis card flush) ---
	// 1) reply.card_enqueued IS logged with hold_reason=none.
	enqueuedRec := waitForStageLog(t, buf, string(DiagStageReplyCardEnqueued), nil)
	if enqueuedRec["hold_reason"] != "none" {
		t.Errorf("reply.card_enqueued hold_reason = %v, want none", enqueuedRec["hold_reason"])
	}
	replyRef, _ := enqueuedRec["reply_ref"].(string)
	if !reReplyRef.MatchString(replyRef) {
		t.Errorf("reply_ref = %q, want 128-bit vr-...", replyRef)
	}
	if enqueuedRec["delivery_trigger"] != string(DeliveryTriggerLiveWake) {
		t.Errorf("delivery_trigger = %v, want live_wake", enqueuedRec["delivery_trigger"])
	}

	// 2) Pre-synthesis card flush (#7778): socket write and presented state write
	// occur while delayed-reply synthesis is still held at the barrier.
	waitForStageLog(t, buf, string(DiagStageReplyCardWritten), func(r diagLogRecord) bool {
		return r["reply_ref"] == replyRef && r["playback_state"] == "pending"
	})
	waitForStageLog(t, buf, string(DiagStageReplyPresentedWritten), func(r diagLogRecord) bool {
		return r["reply_ref"] == replyRef && r["outcome"] == "ok"
	})
	if deps.presentedCount() != 1 {
		t.Fatalf("while held: presented ack count = %d, want 1", deps.presentedCount())
	}

	// 3) Client receives the pending reply.card while synthesis is still held,
	// with zero spoken playback or binary audio frames emitted yet.
	heldMsgs := reader.waitFor(t, "pending reply.card while synthesis held", func(ms []wireMsg) bool {
		for _, m := range ms {
			if card, ok := m.msg.(voiceproto.ReplyCardMessage); ok && card.MessageID == "msg-barrier-1" && card.PlaybackState == voiceproto.CardPlaybackPending {
				return true
			}
		}
		return false
	})
	_, heldBin := reader.snapshot()
	if heldBin != 0 {
		t.Fatalf("while held: client received %d binary frames, want 0", heldBin)
	}
	for _, m := range heldMsgs {
		if pb, ok := m.msg.(voiceproto.PlaybackStartMessage); ok {
			t.Fatalf("while held: unexpected playback.start (%s) before synthesis completed", pb.Kind)
		}
	}

	// --- Release barrier ---
	close(barrier)

	// Wait for playback.start(kind=reply) and playing card update at the client.
	msgs := reader.waitFor(t, "reply.card(playing) after barrier release", func(ms []wireMsg) bool {
		for _, m := range ms {
			if card, ok := m.msg.(voiceproto.ReplyCardMessage); ok && card.MessageID == "msg-barrier-1" && card.PlaybackState == voiceproto.CardPlaybackPlaying {
				return true
			}
		}
		return false
	})

	// 1) reply.speech_synth, reply.first_frame_sent, and playing card write are logged.
	waitForStageLog(t, buf, string(DiagStageReplyCardWritten), func(r diagLogRecord) bool {
		return r["reply_ref"] == replyRef && r["playback_state"] == "playing"
	})
	waitForStageLog(t, buf, string(DiagStageReplyFirstFrameSent), func(r diagLogRecord) bool {
		return r["reply_ref"] == replyRef && r["playback_kind"] == "reply"
	})

	// 2) Card observed for exactly one unique message_id (no duplicate card).
	seenIDs := map[string]int{}
	pendingCount := 0
	playingCount := 0
	var replyPB voiceproto.PlaybackStartMessage
	for _, m := range msgs {
		if card, ok := m.msg.(voiceproto.ReplyCardMessage); ok {
			seenIDs[card.MessageID]++
			if card.PlaybackState == voiceproto.CardPlaybackPending {
				pendingCount++
			}
			if card.PlaybackState == voiceproto.CardPlaybackPlaying {
				playingCount++
			}
		}
		if pb, ok := m.msg.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindReply {
			replyPB = pb
		}
	}
	if len(seenIDs) != 1 || pendingCount != 1 || playingCount != 1 {
		t.Fatalf("unexpected card observations: ids=%v pending=%d playing=%d", seenIDs, pendingCount, playingCount)
	}

	// Complete playback and verify reply.acknowledged(reply_ack=ok).
	writeControl(t, conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: ready.Epoch, PlaybackID: replyPB.PlaybackID, Generation: replyPB.Generation,
		Seq: int64(replyPB.TotalFrames - 1), Status: voiceproto.PlaybackAckCompleted,
	})
	ackRec := waitForStageLog(t, buf, string(DiagStageReplyAcknowledged), func(r diagLogRecord) bool {
		return r["reply_ref"] == replyRef
	})
	if ackRec["reply_ack"] != "ok" {
		t.Errorf("reply.acknowledged reply_ack = %v, want ok", ackRec["reply_ack"])
	}
	if deps.acknowledgedCount() != 1 {
		t.Errorf("acknowledgedCount = %d, want 1", deps.acknowledgedCount())
	}
}

// =============================================================================
// 2. Paired Offline speech_failed Proof (Gemini + OpenAI, 1-word & 2-sentence)
// =============================================================================

func TestReplyDiagnostics_PairedSpeechFailedProof_GeminiAndOpenAI(t *testing.T) {
	const (
		oneWordSummary     = "Done."
		twoSentenceSummary = "The build finished cleanly. All unit tests passed."
		expectedIntro      = "New message from build bot. "
	)

	providers := []struct {
		name string
		mode ProviderMode
	}{
		{name: "gemini", mode: ProviderModeGemini},
		{name: "openai", mode: ProviderModeOpenAI},
	}

	replies := []struct {
		name    string
		summary string
	}{
		{name: "one_word", summary: oneWordSummary},
		{name: "two_sentence", summary: twoSentenceSummary},
	}

	type testCase struct {
		name             string
		behaviorFor      func(summary string) loopbackSynthBehavior
		failPlayback     bool
		wantSpeechFailed SpeechFailedReason // empty => VerifyOK + spoken playback
	}

	cases := []testCase{
		{
			name: "exact_match",
			behaviorFor: func(summary string) loopbackSynthBehavior {
				return loopbackSynthBehavior{transcriptChunks: []string{expectedIntro + summary}}
			},
		},
		{
			name: "omitted_intro",
			behaviorFor: func(summary string) loopbackSynthBehavior {
				return loopbackSynthBehavior{transcriptChunks: []string{summary}}
			},
			wantSpeechFailed: SpeechFailedTranscriptPartial,
		},
		{
			name: "split_transcript_match",
			behaviorFor: func(summary string) loopbackSynthBehavior {
				words := strings.Fields(expectedIntro + summary)
				cut1 := len(words) / 3
				cut2 := (2 * len(words)) / 3
				return loopbackSynthBehavior{transcriptChunks: []string{
					strings.Join(words[:cut1], " ") + " ",
					strings.Join(words[cut1:cut2], " ") + " ",
					strings.Join(words[cut2:], " "),
				}}
			},
		},
		{
			name: "split_transcript_partial",
			behaviorFor: func(_ string) loopbackSynthBehavior {
				return loopbackSynthBehavior{transcriptChunks: []string{"New message from ", "build bot"}}
			},
			wantSpeechFailed: SpeechFailedTranscriptPartial,
		},
		{
			name: "missing_transcript",
			behaviorFor: func(_ string) loopbackSynthBehavior {
				return loopbackSynthBehavior{transcriptChunks: []string{}}
			},
			wantSpeechFailed: SpeechFailedTranscriptMissing,
		},
		{
			name: "dense_transcript",
			behaviorFor: func(_ string) loopbackSynthBehavior {
				return loopbackSynthBehavior{transcriptChunks: []string{"https://example.invalid/a/b/c/d/e/f/g/h/i/j/k"}}
			},
			wantSpeechFailed: SpeechFailedTranscriptDense,
		},
		{
			name: "mismatch_transcript",
			behaviorFor: func(_ string) loopbackSynthBehavior {
				return loopbackSynthBehavior{transcriptChunks: []string{expectedIntro + "Failed with 42 errors."}}
			},
			wantSpeechFailed: SpeechFailedTranscriptMismatch,
		},
		{
			name: "synthesis_failed",
			behaviorFor: func(_ string) loopbackSynthBehavior {
				return loopbackSynthBehavior{fail: true}
			},
			wantSpeechFailed: SpeechFailedSynthesisFailed,
		},
		{
			name: "playback_start_failed",
			behaviorFor: func(summary string) loopbackSynthBehavior {
				return loopbackSynthBehavior{transcriptChunks: []string{expectedIntro + summary}}
			},
			failPlayback:     true,
			wantSpeechFailed: SpeechFailedPlaybackStartFailed,
		},
	}

	for _, prov := range providers {
		t.Run(prov.name, func(t *testing.T) {
			var gem *scriptedGeminiLoopback
			var oai *scriptedOpenAILoopback
			if prov.mode == ProviderModeGemini {
				gem = newScriptedGeminiLoopback(t)
			} else {
				oai = newScriptedOpenAILoopback(t)
			}

			for _, rep := range replies {
				t.Run(rep.name, func(t *testing.T) {
					for _, tc := range cases {
						t.Run(tc.name, func(t *testing.T) {
							deps, buf := newReplyDiagDeps(t)
							cfg := DefaultConfig()
							cfg.ProviderMode = prov.mode
							if prov.mode == ProviderModeGemini {
								gem.setBehavior(tc.behaviorFor(rep.summary))
								cfg.Gemini = GeminiProviderConfig{
									EndpointURL:             gem.wsURL(),
									Model:                   "gemini-live-test",
									VoiceName:               "Aoede",
									CredentialLookup:        func(context.Context) (string, error) { return "test-key", nil },
									AllowInsecureLoopbackWS: true,
									TurnTimeout:             5 * time.Second,
								}
							} else {
								oai.setBehavior(tc.behaviorFor(rep.summary))
								cfg.OpenAI = OpenAIProviderConfig{
									EndpointURL:             oai.wsURL(),
									Model:                   "gpt-realtime-test",
									VoiceName:               "marin",
									CredentialLookup:        func(context.Context) (string, error) { return "test-key", nil },
									AllowInsecureLoopbackWS: true,
									TurnTimeout:             5 * time.Second,
								}
							}

							ts, h := startTestServer(t, deps, cfg)
							conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
							if err != nil {
								t.Fatalf("Dial: %v", err)
							}
							t.Cleanup(func() { _ = conn.Close() })

							writeControl(t, conn, voiceproto.SessionHelloMessage{
								V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
								ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
								Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
							})
							ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

							if tc.failPlayback {
								h.Registry().mu.Lock()
								rec := h.Registry().bySessionID[ready.SessionID]
								h.Registry().mu.Unlock()
								if rec == nil {
									t.Fatal("missing session record")
								}
								rec.Session.SetPlaybackStartCheck(func(kind voiceproto.PlaybackKind, _ []string) error {
									if kind == voiceproto.PlaybackKindReply {
										return errors.New("injected playback start failure")
									}
									return nil
								})
							}

							reader := startDiagClientReader(conn)
							msgID := fmt.Sprintf("msg-%s-%s-%s", prov.name, rep.name, tc.name)
							deps.registerAndWake(ResolvedReply{
								ReplyID:       "rep-" + msgID,
								SenderAgentID: "build-bot",
								Incoming: voiceproto.IncomingReply{
									MessageID: msgID,
									Sender:    "build-bot",
									Project:   "alpha",
									Summary:   rep.summary,
								},
							})

							if tc.wantSpeechFailed == "" {
								msgs := reader.waitFor(t, "spoken reply playback", func(ms []wireMsg) bool {
									for _, m := range ms {
										if card, ok := m.msg.(voiceproto.ReplyCardMessage); ok && card.MessageID == msgID && card.PlaybackState == voiceproto.CardPlaybackPlaying {
											return true
										}
									}
									return false
								})
								var cueIdx, replyIdx = -1, -1
								var cueTotalFrames int
								for i, m := range msgs {
									if se, ok := m.msg.(voiceproto.SessionErrorMessage); ok {
										t.Errorf("unexpected session.error on accepted transcript: %+v", se)
									}
									if pb, ok := m.msg.(voiceproto.PlaybackStartMessage); ok {
										if pb.Kind == voiceproto.PlaybackKindCue && cueIdx < 0 {
											cueIdx = i
											cueTotalFrames = pb.TotalFrames
										}
										if pb.Kind == voiceproto.PlaybackKindReply && replyIdx < 0 {
											replyIdx = i
										}
									}
								}
								if cueIdx < 0 || replyIdx < 0 || cueIdx >= replyIdx || cueTotalFrames != 1 {
									t.Fatalf("expected 1-frame arrival cue before reply playback: cueIdx=%d replyIdx=%d cueFrames=%d", cueIdx, replyIdx, cueTotalFrames)
								}
								waitForStageLog(t, buf, string(DiagStageReplyFirstFrameSent), func(r diagLogRecord) bool {
									return r["playback_kind"] == "reply" && r["outcome"] == "ok"
								})
								return
							}

							// Failure cases: wait for reply.card(speech_failed).
							msgs := reader.waitFor(t, "speech_failed reply.card", func(ms []wireMsg) bool {
								for _, m := range ms {
									if card, ok := m.msg.(voiceproto.ReplyCardMessage); ok && card.MessageID == msgID && card.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
										return true
									}
								}
								return false
							})

							// Assert exactly one preserved speech_failed card, exact wire speech_failed_reason,
							// structured session.error(speech_failed), and failure cue vs arrival cue.
							sfCards := 0
							var sawCue, sawReply bool
							var cueTotalFrames int
							var gotErr *voiceproto.SessionErrorMessage
							for _, m := range msgs {
								if card, ok := m.msg.(voiceproto.ReplyCardMessage); ok && card.MessageID == msgID && card.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
									sfCards++
									if card.SpeechFailedReason != string(tc.wantSpeechFailed) {
										t.Errorf("wire reply.card speech_failed_reason = %q, want %q", card.SpeechFailedReason, tc.wantSpeechFailed)
									}
								}
								if se, ok := m.msg.(voiceproto.SessionErrorMessage); ok && se.Code == voiceproto.ErrCodeSpeechFailed {
									sec := se
									gotErr = &sec
								}
								if pb, ok := m.msg.(voiceproto.PlaybackStartMessage); ok {
									if pb.Kind == voiceproto.PlaybackKindCue {
										sawCue = true
										cueTotalFrames = pb.TotalFrames
									}
									if pb.Kind == voiceproto.PlaybackKindReply {
										sawReply = true
									}
								}
							}
							if sfCards != 1 {
								t.Fatalf("speech_failed reply.card count = %d, want 1", sfCards)
							}
							if gotErr == nil {
								t.Fatalf("expected session.error(speech_failed) on %s, got none", tc.wantSpeechFailed)
							}
							if !gotErr.Recoverable || gotErr.SpeechFailedReason != string(tc.wantSpeechFailed) || gotErr.SupportRef != ready.SupportRef {
								t.Errorf("session.error = %+v, want recoverable=true reason=%q support_ref=%q", gotErr, tc.wantSpeechFailed, ready.SupportRef)
							}
							if strings.Contains(gotErr.Message, rep.summary) {
								t.Errorf("session.error message leaked reply content: %q", gotErr.Message)
							}
							if !sawCue {
								t.Errorf("expected cue playback to be recorded separately")
							}
							if tc.wantSpeechFailed == SpeechFailedPlaybackStartFailed {
								if cueTotalFrames != 1 {
									t.Errorf("playback_start_failed cue total_frames = %d, want 1 (arrival cue after verify)", cueTotalFrames)
								}
							} else {
								if cueTotalFrames != 68 {
									t.Errorf("%s cue total_frames = %d, want 68 (local failure cue, no prior 1-frame arrival cue)", tc.wantSpeechFailed, cueTotalFrames)
								}
							}
							if sawReply {
								t.Errorf("spoken reply playback must NOT be emitted on %s", tc.wantSpeechFailed)
							}

							// Verify Session.Reply preserves the card.
							h.Registry().mu.Lock()
							sessRec := h.Registry().bySessionID[ready.SessionID]
							h.Registry().mu.Unlock()
							stored, ok := sessRec.Session.Reply(msgID)
							if !ok || !stored.CardPreserved || stored.PlaybackState != voiceproto.CardPlaybackSpeechFailed {
								t.Fatalf("stored reply = %+v (ok=%t), want CardPreserved=true speech_failed", stored, ok)
							}

							// Verify Hub slog preserves exact speech_failed_reason AND separates cue vs reply.
							waitForStageLog(t, buf, string(DiagStageReplyCardWritten), func(r diagLogRecord) bool {
								return r["playback_state"] == "speech_failed" && r["speech_failed_reason"] == string(tc.wantSpeechFailed)
							})
							waitForStageLog(t, buf, string(DiagStageWSRecoverableError), func(r diagLogRecord) bool {
								return r["error_code"] == string(voiceproto.ErrCodeSpeechFailed) && r["speech_failed_reason"] == string(tc.wantSpeechFailed)
							})
							logs := parseDiagLogs(t, buf)
							cueLogs := filterLogsByStage(logs, string(DiagStageReplyCueEmitted))
							if len(cueLogs) == 0 || cueLogs[0]["playback_kind"] != "cue" {
								t.Errorf("expected separate reply.cue_emitted(playback_kind=cue) log")
							}
							if strings.HasPrefix(string(tc.wantSpeechFailed), "transcript_") {
								verifyIdx, cueIdx := -1, -1
								for i, r := range logs {
									if r["stage"] == string(DiagStageReplyTranscriptVerify) && r["outcome"] == "failed" && verifyIdx < 0 {
										verifyIdx = i
									}
									if r["stage"] == string(DiagStageReplyCueEmitted) && cueIdx < 0 {
										cueIdx = i
									}
								}
								if verifyIdx < 0 || cueIdx < 0 || verifyIdx >= cueIdx {
									t.Errorf("expected reply.transcript_verify(failed) before reply.cue_emitted: verifyIdx=%d cueIdx=%d", verifyIdx, cueIdx)
								}
							}
							if firstFrame := filterLogsByStage(logs, string(DiagStageReplyFirstFrameSent)); len(firstFrame) != 0 {
								t.Errorf("unexpected reply.first_frame_sent on %s: %v", tc.wantSpeechFailed, firstFrame)
							}
						})
					}
				})
			}
		})
	}
}

// =============================================================================
// 3. Overlapping Turns + Out-of-Order Delayed Replies Proof
// =============================================================================

func TestReplyDiagnostics_OverlappingTurnsAndOutOfOrderReplies(t *testing.T) {
	deps, buf := newReplyDiagDeps(t)
	deps.autoTurns = true
	prov := newScriptedReplyProvider()
	plan1Hold := make(chan struct{})
	prov.planHolds[1] = plan1Hold

	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // scripted stub provider has no input transcription
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)

	h := http.Header{
		"Authorization":          []string{"Bearer user:alice"},
		"Sec-WebSocket-Protocol": []string{SubprotocolV1Feed},
	}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), h)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityAutoTurns, voiceproto.CapabilityDiagnosticsV1},
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	reader := startDiagClientReader(conn)

	sendTurn := func(uttID string, streamID uint32) {
		writeControl(t, conn, voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
			Epoch: ready.Epoch, UtteranceID: uttID, StreamID: streamID,
			Trigger: voiceproto.TriggerToggle, Audio: voiceproto.DefaultAudioFormat(),
		})
		frame, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
			StreamID: streamID, Epoch: ready.Epoch, Sequence: 0,
			Payload: make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
		})
		if err != nil {
			t.Fatalf("EncodeAudioFrame: %v", err)
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
			t.Fatalf("WriteMessage: %v", err)
		}
		writeControl(t, conn, voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
			Epoch: ready.Epoch, UtteranceID: uttID, StreamID: streamID,
			Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndStop,
		})
	}

	// Start turn 1, wait until planning starts (held), then overlap turn 2.
	sendTurn("utt-1", 1)
	select {
	case <-prov.planEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn 1 planning")
	}
	sendTurn("utt-2", 2)
	close(plan1Hold)

	// Wait for both tool.result(accepted) messages.
	msgs := reader.waitFor(t, "both accepted tool.results", func(ms []wireMsg) bool {
		accepted := 0
		for _, m := range ms {
			if tr, ok := m.msg.(voiceproto.ToolResultMessage); ok && tr.Outcome == voiceproto.ToolOutcomeAccepted {
				accepted++
			}
		}
		return accepted == 2
	})
	var dispatchMsgIDs []string
	for _, m := range msgs {
		if tr, ok := m.msg.(voiceproto.ToolResultMessage); ok && tr.Outcome == voiceproto.ToolOutcomeAccepted {
			dispatchMsgIDs = append(dispatchMsgIDs, tr.MessageID)
		}
	}
	if len(dispatchMsgIDs) != 2 || deps.dispatchCount.Load() != 2 {
		t.Fatalf("expected 2 dispatches, got ids=%v count=%d", dispatchMsgIDs, deps.dispatchCount.Load())
	}

	// Collect the two distinct 128-bit turn_refs.
	admitted := filterLogsByStage(parseDiagLogs(t, buf), string(DiagStageCaptureAdmitted))
	if len(admitted) != 2 {
		t.Fatalf("capture.admitted count = %d, want 2", len(admitted))
	}
	vt1, _ := admitted[0]["turn_ref"].(string)
	vt2, _ := admitted[1]["turn_ref"].(string)
	if !reTurnRef.MatchString(vt1) || !reTurnRef.MatchString(vt2) || vt1 == vt2 {
		t.Fatalf("invalid or duplicate turn_refs: vt1=%q vt2=%q", vt1, vt2)
	}

	// Deliver delayed replies OUT OF ORDER: reply 2 (for dispatch 2) arrives BEFORE reply 1 (for dispatch 1).
	deps.registerAndWake(ResolvedReply{
		ReplyID:       "rep-ooo-2",
		SenderAgentID: "build-bot",
		Incoming: voiceproto.IncomingReply{
			MessageID:        "msg-ooo-2",
			ReplyToMessageID: dispatchMsgIDs[1],
			Sender:           "build-bot",
			Project:          "alpha",
			Summary:          "Second request done.",
		},
	})
	reader.waitFor(t, "reply 2 card", func(ms []wireMsg) bool {
		for _, m := range ms {
			if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.MessageID == "msg-ooo-2" {
				return true
			}
		}
		return false
	})

	deps.registerAndWake(ResolvedReply{
		ReplyID:       "rep-ooo-1",
		SenderAgentID: "build-bot",
		Incoming: voiceproto.IncomingReply{
			MessageID:        "msg-ooo-1",
			ReplyToMessageID: dispatchMsgIDs[0],
			Sender:           "build-bot",
			Project:          "alpha",
			Summary:          "First request done.",
		},
	})
	reader.waitFor(t, "reply 1 card", func(ms []wireMsg) bool {
		for _, m := range ms {
			if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.MessageID == "msg-ooo-1" {
				return true
			}
		}
		return false
	})

	// Verify distinct reply_refs, exact linked_turn_refs, monotonic seq, and zero duplicate dispatches.
	logs := parseDiagLogs(t, buf)
	resolved := filterLogsByStage(logs, string(DiagStageReplyResolved))
	if len(resolved) != 2 {
		t.Fatalf("reply.resolved count = %d, want 2", len(resolved))
	}
	vr2, _ := resolved[0]["reply_ref"].(string)
	vr1, _ := resolved[1]["reply_ref"].(string)
	if !reReplyRef.MatchString(vr2) || !reReplyRef.MatchString(vr1) || vr1 == vr2 {
		t.Fatalf("invalid or duplicate reply_refs: vr2=%q vr1=%q", vr2, vr1)
	}
	if resolved[0]["linked_turn_ref"] != vt2 {
		t.Errorf("reply 2 linked_turn_ref = %v, want %q", resolved[0]["linked_turn_ref"], vt2)
	}
	if resolved[1]["linked_turn_ref"] != vt1 {
		t.Errorf("reply 1 linked_turn_ref = %v, want %q", resolved[1]["linked_turn_ref"], vt1)
	}
	if deps.dispatchCount.Load() != 2 {
		t.Errorf("dispatchCount = %d, want 2 (zero duplicate dispatches)", deps.dispatchCount.Load())
	}

	// Verify monotonic seq and non-decreasing elapsed_ms for this conn_ref.
	var prevSeq float64
	var prevElapsed float64
	for _, r := range logs {
		seq, ok := r["seq"].(float64)
		if !ok {
			continue
		}
		if seq <= prevSeq {
			t.Errorf("non-monotonic seq: %v after %v", seq, prevSeq)
		}
		prevSeq = seq
		if el, ok := r["elapsed_ms"].(float64); ok {
			if el < prevElapsed {
				t.Errorf("decreasing elapsed_ms: %v after %v", el, prevElapsed)
			}
			prevElapsed = el
		}
	}
}

type delegateTestDispatcher struct {
	deps *replyDiagDeps
}

func (d *delegateTestDispatcher) ResolveTarget(ctx context.Context, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return d.deps.ResolveDelegateTarget(ctx, AuthSnapshot{}, req)
}

func (d *delegateTestDispatcher) Dispatch(ctx context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	return d.deps.DispatchDelegate(ctx, AuthSnapshot{}, req)
}

func (d *delegateTestDispatcher) Reconcile(_ context.Context, requestID string) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{RequestID: requestID, Outcome: voiceproto.ToolOutcomeUnknown}, nil
}

// =============================================================================
// 4. Explicit Play-after-speech_failed Diagnostics & Offline Matrix
// =============================================================================

func TestReplyDiagnostics_PlayAfterSpeechFailedMatrix(t *testing.T) {
	t.Run("failed_to_failed_same_card", func(t *testing.T) {
		deps, buf := newReplyDiagDeps(t)
		prov := newScriptedReplyProvider()
		// Initial arrival fails synthesis; Play #1 fails transcript_partial; Play #2 fails synthesis.
		prov.enqueueScript(synthScript{fail: true, errText: "initial synth fail"})
		prov.enqueueScript(synthScript{transcript: "Done."}) // omitted intro -> transcript_partial
		prov.enqueueScript(synthScript{fail: true, errText: "second play synth fail"})

		cfg := DefaultConfig()
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
		}
		ts, _ := startTestServer(t, deps, cfg)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		reader := startDiagClientReader(conn)

		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-pff-1", SenderAgentID: "build-bot",
			Incoming: voiceproto.IncomingReply{MessageID: "msg-pff-1", Sender: "build-bot", Project: "alpha", Summary: "Done."},
		})
		reader.waitFor(t, "initial speech_failed", func(ms []wireMsg) bool {
			for _, m := range ms {
				if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
					return true
				}
			}
			return false
		})

		// Explicit Play #1 -> transcript_partial.
		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: ready.Epoch, MessageID: "msg-pff-1", Action: voiceproto.CardActionSelected,
		})
		waitForStageLog(t, buf, string(DiagStageReplyPlayTerminal), func(r diagLogRecord) bool {
			return r["speech_failed_reason"] == string(SpeechFailedTranscriptPartial)
		})

		// Explicit Play #2 -> synthesis_failed.
		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: ready.Epoch, MessageID: "msg-pff-1", Action: voiceproto.CardActionSelected,
		})
		waitForStageLog(t, buf, string(DiagStageReplyPlayTerminal), func(r diagLogRecord) bool {
			return r["speech_failed_reason"] == string(SpeechFailedSynthesisFailed)
		})

		logs := parseDiagLogs(t, buf)
		actions := filterLogsByStage(logs, string(DiagStageReplyPlayActionWritten))
		if len(actions) != 2 {
			t.Fatalf("reply.play_action_written count = %d, want 2", len(actions))
		}
		vp1, _ := actions[0]["play_ref"].(string)
		vp2, _ := actions[1]["play_ref"].(string)
		if !rePlayRef.MatchString(vp1) || !rePlayRef.MatchString(vp2) || vp1 == vp2 {
			t.Fatalf("expected two distinct 128-bit play_refs, got vp1=%q vp2=%q", vp1, vp2)
		}
		if actions[0]["reply_ref"] != actions[1]["reply_ref"] {
			t.Errorf("both Play attempts must share reply_ref: %v vs %v", actions[0]["reply_ref"], actions[1]["reply_ref"])
		}
		if deps.dispatchCount.Load() != 0 {
			t.Errorf("dispatchCount = %d, want 0 (zero resends)", deps.dispatchCount.Load())
		}
	})

	t.Run("failed_to_successful_same_card", func(t *testing.T) {
		deps, buf := newReplyDiagDeps(t)
		prov := newScriptedReplyProvider()
		prov.enqueueScript(synthScript{transcript: ""})                                  // initial -> transcript_missing
		prov.enqueueScript(synthScript{transcript: "Here's what build bot said. Done."}) // Play -> ok

		cfg := DefaultConfig()
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
		}
		ts, _ := startTestServer(t, deps, cfg)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		reader := startDiagClientReader(conn)

		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-pfs-1", SenderAgentID: "build-bot",
			Incoming: voiceproto.IncomingReply{MessageID: "msg-pfs-1", Sender: "build-bot", Project: "alpha", Summary: "Done."},
		})
		reader.waitFor(t, "initial speech_failed", func(ms []wireMsg) bool {
			for _, m := range ms {
				if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
					return true
				}
			}
			return false
		})

		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: ready.Epoch, MessageID: "msg-pfs-1", Action: voiceproto.CardActionSelected,
		})
		reader.waitFor(t, "spoken reply playback after Play", func(ms []wireMsg) bool {
			for _, m := range ms {
				if pb, ok := m.msg.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindReply {
					return true
				}
			}
			return false
		})

		term := waitForStageLog(t, buf, string(DiagStageReplyPlayTerminal), func(r diagLogRecord) bool {
			return r["outcome"] == "ok" && r["playback_kind"] == "reply"
		})
		if vp, _ := term["play_ref"].(string); !rePlayRef.MatchString(vp) {
			t.Errorf("play_ref = %q, want 128-bit vp-...", vp)
		}
		if deps.dispatchCount.Load() != 0 {
			t.Errorf("dispatchCount = %d, want 0", deps.dispatchCount.Load())
		}
	})

	t.Run("active_input_vs_idle_hands_free", func(t *testing.T) {
		deps, buf := newReplyDiagDeps(t)
		prov := newScriptedReplyProvider()
		prov.enqueueScript(synthScript{fail: true})                                      // initial -> speech_failed
		prov.enqueueScript(synthScript{transcript: "Here's what build bot said. Done."}) // idle Play -> ok

		cfg := DefaultConfig()
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
		}
		ts, _ := startTestServer(t, deps, cfg)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		reader := startDiagClientReader(conn)

		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-ai-1", SenderAgentID: "build-bot",
			Incoming: voiceproto.IncomingReply{MessageID: "msg-ai-1", Sender: "build-bot", Project: "alpha", Summary: "Done."},
		})
		reader.waitFor(t, "initial speech_failed", func(ms []wireMsg) bool {
			for _, m := range ms {
				if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
					return true
				}
			}
			return false
		})
		callsBeforeActivePlay := prov.replySynthCalls()

		// Open active input, then tap Play -> refused with play_refusal_reason=active_input.
		writeControl(t, conn, voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
			Epoch: ready.Epoch, UtteranceID: "utt-active", StreamID: 1,
			Trigger: voiceproto.TriggerToggle, Audio: voiceproto.DefaultAudioFormat(),
		})
		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: ready.Epoch, MessageID: "msg-ai-1", Action: voiceproto.CardActionSelected,
		})
		eligRefused := waitForStageLog(t, buf, string(DiagStageReplyPlayEligibility), func(r diagLogRecord) bool {
			return r["outcome"] == "refused"
		})
		if eligRefused["play_refusal_reason"] != string(PlayRefusalActiveInput) {
			t.Errorf("play_refusal_reason = %v, want active_input", eligRefused["play_refusal_reason"])
		}
		if prov.replySynthCalls() != callsBeforeActivePlay {
			t.Errorf("active input Play must not invoke synthesis")
		}

		// Close input and enter idle hands-free state -> Play is eligible and succeeds.
		writeControl(t, conn, voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
			Epoch: ready.Epoch, UtteranceID: "utt-active", StreamID: 1,
			Disposition: voiceproto.InputDispositionDiscard, Reason: voiceproto.InputEndCancel,
		})
		writeControl(t, conn, voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
			Epoch: ready.Epoch, Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
		})
		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: ready.Epoch, MessageID: "msg-ai-1", Action: voiceproto.CardActionSelected,
		})
		eligOK := waitForStageLog(t, buf, string(DiagStageReplyPlayEligibility), func(r diagLogRecord) bool {
			return r["outcome"] == "ok"
		})
		if eligOK["play_refusal_reason"] != string(PlayRefusalNone) {
			t.Errorf("idle hands-free play_refusal_reason = %v, want none", eligOK["play_refusal_reason"])
		}
		waitForStageLog(t, buf, string(DiagStageReplyPlayTerminal), func(r diagLogRecord) bool {
			return r["outcome"] == "ok" && r["playback_kind"] == "reply"
		})
		if deps.dispatchCount.Load() != 0 {
			t.Errorf("dispatchCount = %d, want 0", deps.dispatchCount.Load())
		}
	})

	t.Run("disconnect_during_play", func(t *testing.T) {
		deps, buf := newReplyDiagDeps(t)
		prov := newScriptedReplyProvider()
		playBarrier := make(chan struct{})
		prov.enqueueScript(synthScript{fail: true}) // initial -> speech_failed
		prov.enqueueScript(synthScript{hold: playBarrier, transcript: "Here's what build bot said. Done."})

		cfg := DefaultConfig()
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
		}
		ts, h := startTestServer(t, deps, cfg)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		reader := startDiagClientReader(conn)

		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-dc-1", SenderAgentID: "build-bot",
			Incoming: voiceproto.IncomingReply{MessageID: "msg-dc-1", Sender: "build-bot", Project: "alpha", Summary: "Done."},
		})
		reader.waitFor(t, "initial speech_failed", func(ms []wireMsg) bool {
			for _, m := range ms {
				if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
					return true
				}
			}
			return false
		})
		// Drain initial synthEntered notification.
		<-prov.synthEntered

		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: ready.Epoch, MessageID: "msg-dc-1", Action: voiceproto.CardActionSelected,
		})
		select {
		case <-prov.synthEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Play synthesis to start")
		}

		// Drop connection mid-Play (cancels connCtx while synthesis is in flight).
		_ = conn.Close()
		h.CloseAndEvictAll(websocket.CloseGoingAway, "server_shutdown", "connection dropped during play")

		term := waitForStageLog(t, buf, string(DiagStageReplyPlayTerminal), func(r diagLogRecord) bool {
			return r["outcome"] == string(DiagOutcomeDisconnected)
		})
		if term["reply_ack"] != string(ReplyAckOutcomeUnknown) {
			t.Errorf("disconnect during Play reply_ack = %v, want unknown", term["reply_ack"])
		}
		if deps.dispatchCount.Load() != 0 {
			t.Errorf("dispatchCount = %d, want 0", deps.dispatchCount.Load())
		}
	})
}

// =============================================================================
// 5. Synthetic 3-Pending-Replies Reconnect Proof + Recoverable session.error
// =============================================================================

func TestReplyDiagnostics_ThreePendingRepliesReconnectProof(t *testing.T) {
	deps, buf := newReplyDiagDeps(t)
	prov := newScriptedReplyProvider()
	for i := 1; i <= 3; i++ {
		prov.enqueueScript(synthScript{fail: true, errText: fmt.Sprintf("forced fail %d", i)})
		deps.addPending(ResolvedReply{
			ReplyID:       fmt.Sprintf("rep-cu-%d", i),
			SenderAgentID: "build-bot",
			Incoming: voiceproto.IncomingReply{
				MessageID: fmt.Sprintf("msg-cu-%d", i),
				Sender:    "build-bot",
				Project:   "alpha",
				Summary:   fmt.Sprintf("Pending reply %d.", i),
			},
		})
	}

	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // scripted stub provider has no input transcription
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	reader := startDiagClientReader(conn)

	// Wait for all 3 catch-up replies to fail synthesis and emit speech_failed cards.
	msgs := reader.waitFor(t, "all 3 catch-up speech_failed cards", func(ms []wireMsg) bool {
		seen := map[string]bool{}
		for _, m := range ms {
			if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
				seen[c.MessageID] = true
			}
		}
		return len(seen) == 3
	})

	// Exercise cue acknowledgments for every emitted cue stream.
	var lastCue voiceproto.PlaybackStartMessage
	for _, m := range msgs {
		if pb, ok := m.msg.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindCue {
			lastCue = pb
			writeControl(t, conn, voiceproto.PlaybackAckMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
				Epoch: ready.Epoch, PlaybackID: pb.PlaybackID, Generation: pb.Generation,
				Seq: 0, Status: voiceproto.PlaybackAckCompleted,
			})
		}
	}

	// Trigger distinct recoverable session.error codes while WS stays open (ws_closed=false):
	// 1) Duplicate cue ack -> stale_generation
	if lastCue.PlaybackID != "" {
		writeControl(t, conn, voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
			Epoch: ready.Epoch, PlaybackID: lastCue.PlaybackID, Generation: lastCue.Generation,
			Seq: 0, Status: voiceproto.PlaybackAckCompleted,
		})
	}
	// 2) Stale epoch ack -> stale_epoch
	writeControl(t, conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: ready.Epoch + 99, PlaybackID: "pb_stale", Generation: 1,
		Seq: 0, Status: voiceproto.PlaybackAckProgress,
	})
	// 3) Unknown card action -> invalid_message
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "msg-does-not-exist", Action: voiceproto.CardActionSelected,
	})

	// Confirm WS stays open and Hub logs every distinct recoverable error with ws_closed=false.
	for _, wantCode := range []string{
		string(voiceproto.ErrCodeSpeechFailed),
		string(voiceproto.ErrCodeStaleGeneration),
		string(voiceproto.ErrCodeStaleEpoch),
		string(voiceproto.ErrCodeInvalidMessage),
	} {
		rec := waitForStageLog(t, buf, string(DiagStageWSRecoverableError), func(r diagLogRecord) bool {
			return r["error_code"] == wantCode
		})
		if rec["ws_closed"] != false {
			t.Errorf("error_code=%s ws_closed=%v, want false", wantCode, rec["ws_closed"])
		}
		if rec["recoverable"] != true {
			t.Errorf("error_code=%s recoverable=%v, want true", wantCode, rec["recoverable"])
		}
		if wantCode != string(voiceproto.ErrCodeSpeechFailed) && rec["root_cause"] != "unknown" {
			t.Errorf("error_code=%s root_cause=%v, want explicit unknown", wantCode, rec["root_cause"])
		}
	}

	logs := parseDiagLogs(t, buf)
	// Zero user speech and zero dispatches.
	if capLogs := filterLogsByStage(logs, string(DiagStageCaptureAdmitted)); len(capLogs) != 0 {
		t.Errorf("expected zero capture.admitted logs, got %d", len(capLogs))
	}
	if deps.dispatchCount.Load() != 0 {
		t.Errorf("dispatchCount = %d, want 0", deps.dispatchCount.Load())
	}

	// Verify catchup_loaded logged pending_count=3 and catch-up replies used delivery_trigger=catchup.
	cuLog := waitForStageLog(t, buf, string(DiagStageReplyCatchupLoaded), nil)
	if cuLog["delivery_trigger"] != string(DeliveryTriggerCatchup) || cuLog["pending_count"] != float64(3) {
		t.Errorf("catchup_loaded = %v, want trigger=catchup pending_count=3", cuLog)
	}
	for _, r := range filterLogsByStage(logs, string(DiagStageReplyResolved)) {
		if r["delivery_trigger"] != string(DeliveryTriggerCatchup) {
			t.Errorf("catch-up reply.resolved delivery_trigger = %v, want catchup", r["delivery_trigger"])
		}
	}
	// Verify manual_play is distinguished cleanly (from the unknown card action above).
	playActions := filterLogsByStage(logs, string(DiagStageReplyPlayActionWritten))
	if len(playActions) != 1 || playActions[0]["delivery_trigger"] != string(DeliveryTriggerManualPlay) {
		t.Errorf("expected 1 manual_play action log, got %v", playActions)
	}
}

// =============================================================================
// 6. Sentinel Leak Test + Old-Peer DisallowUnknownFields() Compatibility Test
// =============================================================================

func TestReplyDiagnostics_SentinelLeakAndOldPeerCompat(t *testing.T) {
	sentinels := []string{
		"SENTINEL_AUDIO_PCM_991",
		"SENTINEL_TRANSCRIPT_992",
		"SENTINEL_PROMPT_993",
		"SENTINEL_REPLY_BODY_994",
		"SENTINEL_DEVICE_LABEL_USB_MIC_995",
		"SENTINEL_API_KEY_996",
		"SENTINEL_PROVIDER_URL_997",
		"SENTINEL_RAW_ERR_TEXT_998",
	}

	t.Run("sentinel_leak_zero_in_logs_and_wire_diag_fields", func(t *testing.T) {
		deps, buf := newReplyDiagDeps(t)
		prov := newScriptedReplyProvider()
		prov.enqueueScript(synthScript{
			fail:    true,
			errText: "SENTINEL_RAW_ERR_TEXT_998 SENTINEL_API_KEY_996 SENTINEL_PROVIDER_URL_997",
		})
		prov.enqueueScript(synthScript{
			transcript: "SENTINEL_TRANSCRIPT_992 SENTINEL_DEVICE_LABEL_USB_MIC_995",
		})

		cfg := DefaultConfig()
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
		}
		ts, _ := startTestServer(t, deps, cfg)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		reader := startDiagClientReader(conn)

		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-sent-1", SenderAgentID: "build-bot",
			Incoming: voiceproto.IncomingReply{
				MessageID: "msg-sent-1",
				Sender:    "build-bot",
				Project:   "alpha",
				Summary:   "SENTINEL_REPLY_BODY_994 SENTINEL_PROMPT_993 SENTINEL_AUDIO_PCM_991",
			},
		})
		reader.waitFor(t, "initial speech_failed", func(ms []wireMsg) bool {
			for _, m := range ms {
				if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
					return true
				}
			}
			return false
		})

		// Trigger Play-after-speech_failed with sentinel transcript (triggers transcript_mismatch).
		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: ready.Epoch, MessageID: "msg-sent-1", Action: voiceproto.CardActionSelected,
		})
		waitForStageLog(t, buf, string(DiagStageReplyPlayTerminal), func(r diagLogRecord) bool {
			return r["outcome"] == string(DiagOutcomeSpeechFailed)
		})

		// Trigger recoverable error on unknown card.
		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: ready.Epoch, MessageID: "msg-unknown-sent", Action: voiceproto.CardActionSelected,
		})
		waitForStageLog(t, buf, string(DiagStageWSRecoverableError), func(r diagLogRecord) bool {
			return r["error_code"] == string(voiceproto.ErrCodeInvalidMessage)
		})

		// 1) Zero sentinel leaks in Hub slog output.
		rawLogs := buf.String()
		for _, s := range sentinels {
			if strings.Contains(rawLogs, s) {
				t.Errorf("Hub slog leaked sentinel %q", s)
			}
		}

		// 2) Zero sentinel leaks in wire session.error frames and reply.card speech_failed_reason.
		msgs, _ := reader.snapshot()
		for _, m := range msgs {
			switch typed := m.msg.(type) {
			case voiceproto.SessionErrorMessage:
				for _, s := range sentinels {
					if bytes.Contains(m.raw, []byte(s)) {
						t.Errorf("wire session.error leaked sentinel %q: %s", s, string(m.raw))
					}
				}
			case voiceproto.ReplyCardMessage:
				for _, s := range sentinels {
					if strings.Contains(typed.SpeechFailedReason, s) {
						t.Errorf("wire reply.card speech_failed_reason leaked sentinel %q", s)
					}
				}
			}
		}
	})

	t.Run("old_peer_disallow_unknown_fields_compat", func(t *testing.T) {
		// Strict legacy v1 structs lacking diag_v1 / support_ref / close_reason / speech_failed_reason.
		type legacySessionReady struct {
			V                  int                    `json:"v"`
			Type               voiceproto.MessageType `json:"type"`
			SessionID          string                 `json:"session_id"`
			Epoch              uint64                 `json:"epoch"`
			Audio              voiceproto.AudioFormat `json:"audio"`
			CreditWindowFrames int                    `json:"credit_window_frames"`
			IdleTimeoutMs      int                    `json:"idle_timeout_ms"`
			PendingCount       int                    `json:"pending_count"`
			Reconciled         bool                   `json:"reconciled"`
			ResumeFromSeq      int64                  `json:"resume_from_seq,omitempty"`
			AutoTurns          bool                   `json:"auto_turns,omitempty"`
		}
		type legacyReplyCard struct {
			V                int                          `json:"v"`
			Type             voiceproto.MessageType       `json:"type"`
			Epoch            uint64                       `json:"epoch"`
			MessageID        string                       `json:"message_id"`
			ReplyToMessageID string                       `json:"reply_to_message_id,omitempty"`
			Sender           string                       `json:"sender"`
			Project          string                       `json:"project"`
			Summary          string                       `json:"summary"`
			Link             string                       `json:"link,omitempty"`
			ArrivalSeq       uint64                       `json:"arrival_seq"`
			PlaybackState    voiceproto.CardPlaybackState `json:"playback_state"`
			HasRemainder     bool                         `json:"has_remainder,omitempty"`
		}
		type legacySessionError struct {
			V           int                    `json:"v"`
			Type        voiceproto.MessageType `json:"type"`
			Epoch       uint64                 `json:"epoch,omitempty"`
			Code        voiceproto.ErrorCode   `json:"code"`
			Stage       voiceproto.ErrorStage  `json:"stage,omitempty"`
			Message     string                 `json:"message"`
			Recoverable bool                   `json:"recoverable"`
			RequestID   string                 `json:"request_id,omitempty"`
			UtteranceID string                 `json:"utterance_id,omitempty"`
		}

		decodeStrict := func(raw []byte, dst any) error {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			return dec.Decode(dst)
		}

		deps, buf := newReplyDiagDeps(t)
		prov := newScriptedReplyProvider()
		prov.enqueueScript(synthScript{fail: true})     // initial -> synthesis_failed (emits session.error + reply.card)
		prov.enqueueScript(synthScript{transcript: ""}) // Play -> transcript_missing (emits reply.card)

		cfg := DefaultConfig()
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
		}
		ts, _ := startTestServer(t, deps, cfg)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		// Old peer omits "diag_v1" from Capabilities.
		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		})
		_, rawReady, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage(ready): %v", err)
		}
		var lr legacySessionReady
		if err := decodeStrict(rawReady, &lr); err != nil {
			t.Fatalf("legacy decoder rejected session.ready: %v (raw=%s)", err, string(rawReady))
		}
		reader := startDiagClientReader(conn)

		deps.registerAndWake(ResolvedReply{
			ReplyID: "rep-old-1", SenderAgentID: "build-bot",
			Incoming: voiceproto.IncomingReply{MessageID: "msg-old-1", Sender: "build-bot", Project: "alpha", Summary: "Done."},
		})
		reader.waitFor(t, "initial speech_failed card", func(ms []wireMsg) bool {
			for _, m := range ms {
				if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
					return true
				}
			}
			return false
		})

		// Play -> transcript_missing.
		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: lr.Epoch, MessageID: "msg-old-1", Action: voiceproto.CardActionSelected,
		})
		waitForStageLog(t, buf, string(DiagStageReplyPlayTerminal), func(r diagLogRecord) bool {
			return r["speech_failed_reason"] == string(SpeechFailedTranscriptMissing)
		})

		// Recoverable error on unknown card.
		writeControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: lr.Epoch, MessageID: "msg-old-missing", Action: voiceproto.CardActionSelected,
		})
		reader.waitFor(t, "recoverable invalid_message error", func(ms []wireMsg) bool {
			for _, m := range ms {
				if se, ok := m.msg.(voiceproto.SessionErrorMessage); ok && se.Code == voiceproto.ErrCodeInvalidMessage {
					return true
				}
			}
			return false
		})

		msgs, _ := reader.snapshot()
		cardChecked := 0
		errChecked := 0
		for _, m := range msgs {
			switch m.msg.(type) {
			case voiceproto.ReplyCardMessage:
				var lc legacyReplyCard
				if err := decodeStrict(m.raw, &lc); err != nil {
					t.Errorf("legacy decoder rejected reply.card: %v (raw=%s)", err, string(m.raw))
				}
				cardChecked++
			case voiceproto.SessionErrorMessage:
				var le legacySessionError
				if err := decodeStrict(m.raw, &le); err != nil {
					t.Errorf("legacy decoder rejected session.error: %v (raw=%s)", err, string(m.raw))
				}
				errChecked++
			}
		}
		if cardChecked < 2 || errChecked < 2 {
			t.Fatalf("expected >=2 reply.cards and >=2 session.errors checked, got cards=%d errs=%d", cardChecked, errChecked)
		}
	})
}
