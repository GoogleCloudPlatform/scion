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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// countingRecallDeps wraps fakeDeps so OpenAI recall handler tests can assert
// exact ReadRecall and DispatchDelegate counts (proving zero sends).
type countingRecallDeps struct {
	*fakeDeps
	dir        []voiceproto.DirectoryAgent
	dispatches atomic.Int32
}

func newCountingRecallDeps(recallOn bool) *countingRecallDeps {
	base := newFakeDeps()
	base.recallOn = recallOn
	base.readRecall = func(context.Context, AuthSnapshot, recall.Query) (recall.Facts, error) {
		return recallETAFacts(), nil
	}
	return &countingRecallDeps{
		fakeDeps: base,
		dir: []voiceproto.DirectoryAgent{
			{AgentID: "designer", Project: "alpha", DisplayName: "Designer", Allowed: true},
			{AgentID: "reporter", Project: "beta", DisplayName: "Reporter", Allowed: true},
		},
	}
}

func (d *countingRecallDeps) ListAuthorizedDirectory(_ context.Context, _ AuthSnapshot) ([]voiceproto.DirectoryAgent, error) {
	return d.dir, nil
}

func (d *countingRecallDeps) DispatchDelegate(ctx context.Context, snap AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.dispatches.Add(1)
	return d.fakeDeps.DispatchDelegate(ctx, snap, req)
}

func (d *countingRecallDeps) readCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.recallReads
}

// recallOpenAIMock is a local offline fake OpenAI Realtime GA WebSocket server
// that records declared tools on session.update and response.create, emits a
// read_context tool call when recall is declared, and verifies the answer turn
// runs with tools disabled.
type recallOpenAIMock struct {
	srv *httptest.Server

	mu                  sync.Mutex
	sessionUpdateTools  [][]string
	planCreateTools     [][]string
	answerCreateTools   [][]string
	answerCreateChoices []string
	functionOutputsSeen []string
	answerText          string
	noRecallClarifyText string
	nextRespID          atomic.Int64
	nextCallID          atomic.Int64
}

func newRecallOpenAIMock(t *testing.T, answerText, noRecallClarifyText string) *recallOpenAIMock {
	t.Helper()
	m := &recallOpenAIMock{
		answerText:          answerText,
		noRecallClarifyText: noRecallClarifyText,
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		if err := conn.WriteJSON(map[string]any{
			"type":    "session.created",
			"session": map[string]any{"id": "sess_oa_recall", "type": "realtime"},
		}); err != nil {
			return
		}

		var upd struct {
			Type    string `json:"type"`
			Session struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"session"`
		}
		if err := conn.ReadJSON(&upd); err != nil || upd.Type != "session.update" {
			return
		}
		isSynthConn := len(upd.Session.Tools) == 0
		updNames := make([]string, 0, len(upd.Session.Tools))
		for _, tool := range upd.Session.Tools {
			updNames = append(updNames, tool.Name)
		}
		if !isSynthConn {
			m.mu.Lock()
			m.sessionUpdateTools = append(m.sessionUpdateTools, updNames)
			m.mu.Unlock()
		}

		if err := conn.WriteJSON(map[string]any{
			"type": "session.updated",
			"session": map[string]any{
				"id":   "sess_oa_recall",
				"type": "realtime",
				"audio": map[string]any{
					"input": map[string]any{
						"format":         map[string]any{"type": "audio/pcm", "rate": 24000},
						"turn_detection": nil,
					},
				},
			},
		}); err != nil {
			return
		}

		hasPendingOut := false
		pendingSynthText := ""
		for {
			var ev struct {
				Type string `json:"type"`
				Item *struct {
					Type    string `json:"type"`
					CallID  string `json:"call_id"`
					Output  string `json:"output"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"item"`
				Response *struct {
					ToolChoice string `json:"tool_choice"`
					Tools      []struct {
						Name string `json:"name"`
					} `json:"tools"`
				} `json:"response"`
			}
			if err := conn.ReadJSON(&ev); err != nil {
				return
			}
			switch ev.Type {
			case "input_audio_buffer.commit":
				_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed"})

			case "conversation.item.create":
				if ev.Item == nil {
					continue
				}
				switch ev.Item.Type {
				case "function_call_output":
					m.mu.Lock()
					m.functionOutputsSeen = append(m.functionOutputsSeen, ev.Item.Output)
					m.mu.Unlock()
					hasPendingOut = true
				case "message":
					for _, c := range ev.Item.Content {
						if c.Type == "input_text" && c.Text != "" {
							pendingSynthText = c.Text
							break
						}
					}
				}

			case "response.create":
				respID := fmt.Sprintf("resp_oa_rc_%d", m.nextRespID.Add(1))
				if isSynthConn {
					pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
					_ = conn.WriteJSON(map[string]any{
						"type":     "response.created",
						"response": map[string]any{"id": respID},
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio.delta",
						"response_id": respID,
						"delta":       base64.StdEncoding.EncodeToString(pcm),
					})
					if pendingSynthText != "" {
						_ = conn.WriteJSON(map[string]any{
							"type":        "response.output_audio_transcript.delta",
							"response_id": respID,
							"delta":       pendingSynthText,
						})
						_ = conn.WriteJSON(map[string]any{
							"type":        "response.output_audio_transcript.done",
							"response_id": respID,
							"transcript":  pendingSynthText,
						})
					}
					pendingSynthText = ""
					_ = conn.WriteJSON(map[string]any{
						"type":     "response.done",
						"response": map[string]any{"id": respID, "status": "completed"},
					})
					continue
				}
				var reqTools []string
				var toolChoice string
				if ev.Response != nil {
					toolChoice = ev.Response.ToolChoice
					for _, tool := range ev.Response.Tools {
						reqTools = append(reqTools, tool.Name)
					}
				}

				if hasPendingOut {
					hasPendingOut = false
					m.mu.Lock()
					m.answerCreateTools = append(m.answerCreateTools, reqTools)
					m.answerCreateChoices = append(m.answerCreateChoices, toolChoice)
					text := m.answerText
					m.mu.Unlock()

					pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
					_ = conn.WriteJSON(map[string]any{
						"type":     "response.created",
						"response": map[string]any{"id": respID},
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio.delta",
						"response_id": respID,
						"delta":       base64.StdEncoding.EncodeToString(pcm),
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio_transcript.delta",
						"response_id": respID,
						"delta":       text,
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio_transcript.done",
						"response_id": respID,
						"transcript":  text,
					})
					_ = conn.WriteJSON(map[string]any{
						"type":     "response.done",
						"response": map[string]any{"id": respID, "status": "completed"},
					})
					continue
				}

				m.mu.Lock()
				m.planCreateTools = append(m.planCreateTools, reqTools)
				clarify := m.noRecallClarifyText
				m.mu.Unlock()

				_ = conn.WriteJSON(map[string]any{
					"type":     "response.created",
					"response": map[string]any{"id": respID},
				})

				if slices.Contains(reqTools, recall.ToolName) {
					callID := fmt.Sprintf("call_oa_rc_%d", m.nextCallID.Add(1))
					argsBytes, _ := json.Marshal(map[string]any{
						"facts": []map[string]any{
							{"kind": string(recall.KindReplies), "target_hint": "designer", "limit": 3},
						},
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_item.added",
						"response_id": respID,
						"item": map[string]any{
							"id":      "item_" + callID,
							"type":    "function_call",
							"call_id": callID,
							"name":    recall.ToolName,
						},
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.function_call_arguments.delta",
						"response_id": respID,
						"item_id":     "item_" + callID,
						"call_id":     callID,
						"delta":       string(argsBytes),
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.function_call_arguments.done",
						"response_id": respID,
						"item_id":     "item_" + callID,
						"call_id":     callID,
						"name":        recall.ToolName,
						"arguments":   string(argsBytes),
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_item.done",
						"response_id": respID,
						"item": map[string]any{
							"id":        "item_" + callID,
							"type":      "function_call",
							"call_id":   callID,
							"name":      recall.ToolName,
							"arguments": string(argsBytes),
						},
					})
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id":     respID,
							"status": "completed",
							"output": []map[string]any{{
								"id":        "item_" + callID,
								"type":      "function_call",
								"call_id":   callID,
								"name":      recall.ToolName,
								"arguments": string(argsBytes),
							}},
						},
					})
					continue
				}

				// Recall not declared: emit a direct clarification (0 sends, 0 reads).
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_text.delta",
					"response_id": respID,
					"delta":       clarify,
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_text.done",
					"response_id": respID,
					"text":        clarify,
				})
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

func (m *recallOpenAIMock) wsURL() string {
	return "ws" + strings.TrimPrefix(m.srv.URL, "http")
}

func newOpenAIRecallTestServer(t *testing.T, deps Deps, mockURL string) (*httptest.Server, *Handler) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeOpenAI
	cfg.OpenAI = OpenAIProviderConfig{
		EndpointURL:             mockURL,
		Model:                   openai.DefaultModel,
		CredentialLookup:        openai.StaticCredentialLookup("offline-openai-test-key"),
		AllowInsecureLoopbackWS: true,
	}
	h := NewHandler(deps, cfg)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts, h
}

func dialRecallWS(t *testing.T, ts *httptest.Server, protos ...string) *websocket.Conn {
	t.Helper()
	d := websocket.Dialer{Subprotocols: protos}
	conn, _, err := d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// sendHelloAndCommitPCM completes session.hello -> session.ready, sends one
// committed PCM utterance, and collects control messages + binary frame count
// up to and including the first assistant caption.
func sendHelloAndCommitPCM(t *testing.T, conn *websocket.Conn, uttID string) ([]voiceproto.Message, int) {
	t.Helper()
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	readyMsg := readControl(t, conn)
	ready, ok := readyMsg.(voiceproto.SessionReadyMessage)
	if !ok {
		t.Fatalf("expected session.ready, got %T (%+v)", readyMsg, readyMsg)
	}
	writeControl(t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: uttID, StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	frameRaw, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
		StreamID: 1, Epoch: ready.Epoch, Sequence: 0,
		Payload: make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
	})
	if err != nil {
		t.Fatalf("EncodeAudioFrame: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, frameRaw); err != nil {
		t.Fatalf("WriteMessage binary: %v", err)
	}
	writeControl(t, conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: uttID, StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})

	var out []voiceproto.Message
	binFrames := 0
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage after %d messages (%d bin): %v", len(out), binFrames, err)
		}
		if mt == websocket.BinaryMessage {
			binFrames++
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		out = append(out, msg)
		if c, ok := msg.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
			return out, binFrames
		}
	}
}

// TestRecallGrantable_ProviderEligibility verifies the provider-mode
// eligibility semantics of recallGrantable and upgraderFor across all provider
// modes, including OpenAI (closing the prior dormancy coverage gap).
func TestRecallGrantable_ProviderEligibility(t *testing.T) {
	cases := []struct {
		name          string
		mode          ProviderMode
		recallEnabled bool
		withFactory   bool
		wantGrantable bool
	}{
		{name: "openai_flag_on", mode: ProviderModeOpenAI, recallEnabled: true, wantGrantable: true},
		{name: "openai_flag_off", mode: ProviderModeOpenAI, recallEnabled: false, wantGrantable: false},
		{name: "gemini_flag_on", mode: ProviderModeGemini, recallEnabled: true, wantGrantable: true},
		{name: "gemini_flag_off", mode: ProviderModeGemini, recallEnabled: false, wantGrantable: false},
		{name: "simulator_flag_on", mode: ProviderModeSimulator, recallEnabled: true, wantGrantable: true},
		{name: "simulator_flag_off", mode: ProviderModeSimulator, recallEnabled: false, wantGrantable: false},
		{name: "unconfigured_flag_on", mode: ProviderModeUnconfigured, recallEnabled: true, wantGrantable: false},
		{name: "unknown_vendor_flag_on", mode: ProviderMode("unknown-vendor"), recallEnabled: true, wantGrantable: false},
		{name: "factory_flag_on", mode: ProviderModeUnconfigured, recallEnabled: true, withFactory: true, wantGrantable: true},
		{name: "factory_flag_off", mode: ProviderModeUnconfigured, recallEnabled: false, withFactory: true, wantGrantable: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := newFakeDeps()
			deps.recallOn = tc.recallEnabled
			cfg := DefaultConfig()
			cfg.ProviderMode = tc.mode
			if tc.withFactory {
				cfg.SessionFactory = func(sessionID string, sc voiceproto.SessionConfig) *voiceproto.Session {
					return NewDefaultSimSession(sessionID, sc)
				}
			}
			h := NewHandler(deps, cfg)
			if got := h.recallGrantable(); got != tc.wantGrantable {
				t.Fatalf("recallGrantable() = %v, want %v", got, tc.wantGrantable)
			}
			offered := h.upgraderFor().Subprotocols
			hasRecall := slices.Contains(offered, SubprotocolV1Recall)
			if hasRecall != tc.wantGrantable {
				t.Fatalf("upgraderFor().Subprotocols = %v (contains recall=%v), want %v", offered, hasRecall, tc.wantGrantable)
			}
			if tc.wantGrantable && slices.Index(offered, SubprotocolV1Recall) > slices.Index(offered, SubprotocolV1FeedTimeZone) {
				t.Fatalf("upgraderFor().Subprotocols = %v, want %q ahead of %q", offered, SubprotocolV1Recall, SubprotocolV1FeedTimeZone)
			}
		})
	}
}

// TestRecallWire_OpenAI_HelloReadContextSourceCardZeroSends proves the full
// offline Handler -> buildSession(ProviderModeOpenAI) -> openai.Adapter ->
// ReadRecall -> answer.source path with zero sends.
func TestRecallWire_OpenAI_HelloReadContextSourceCardZeroSends(t *testing.T) {
	mock := newRecallOpenAIMock(t, "The designer said I expect it by three.", "Who would you like me to contact?")
	deps := newCountingRecallDeps(true)
	ts, _ := newOpenAIRecallTestServer(t, deps, mock.wsURL())

	conn := dialRecallWS(t, ts, SubprotocolV1Recall, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1)
	if conn.Subprotocol() != SubprotocolV1Recall {
		t.Fatalf("subprotocol = %q, want %q", conn.Subprotocol(), SubprotocolV1Recall)
	}

	msgs, _ := sendHelloAndCommitPCM(t, conn, "u_oa_recall")

	var src *voiceproto.AnswerSourceMessage
	var caption string
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.AnswerSourceMessage:
			src = &v
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				caption = v.Text
			}
		case voiceproto.ToolResultMessage:
			t.Fatalf("recall answer unexpectedly emitted tool.result: %+v", v)
		case voiceproto.ReplyCardMessage:
			t.Fatalf("recall answer unexpectedly emitted reply.card: %+v", v)
		}
	}
	if src == nil || src.State != voiceproto.AnswerSourceVerified || len(src.Sources) != 1 ||
		src.Sources[0].Mentions[0] != "by three" || src.Sources[0].CardRef.MessageID != "msg-9" {
		t.Fatalf("answer.source = %+v", src)
	}
	if src.UtteranceID != "u_oa_recall" {
		t.Fatalf("answer.source utterance_id = %q, want u_oa_recall", src.UtteranceID)
	}
	if caption != "The designer said I expect it by three." {
		t.Fatalf("assistant caption = %q, want grounded answer", caption)
	}
	if got := deps.dispatches.Load(); got != 0 {
		t.Fatalf("DispatchDelegate calls = %d, want 0", got)
	}
	if got := deps.readCount(); got != 1 {
		t.Fatalf("ReadRecall calls = %d, want 1", got)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.sessionUpdateTools) != 1 || !slices.Contains(mock.sessionUpdateTools[0], recall.ToolName) {
		t.Fatalf("session.update tools = %v, want %q declared", mock.sessionUpdateTools, recall.ToolName)
	}
	if len(mock.planCreateTools) != 1 || !slices.Contains(mock.planCreateTools[0], recall.ToolName) {
		t.Fatalf("planning response.create tools = %v, want %q declared", mock.planCreateTools, recall.ToolName)
	}
	if len(mock.answerCreateTools) != 1 || len(mock.answerCreateTools[0]) != 0 || mock.answerCreateChoices[0] != "none" {
		t.Fatalf("answer response.create tools=%v choice=%v, want empty tools and tool_choice=none", mock.answerCreateTools, mock.answerCreateChoices)
	}
}

// TestRecallWire_OpenAI_FlagOffNotGranted proves that with hub.voice_recall
// disabled, the OpenAI handler refuses SubprotocolV1Recall, omits read_context
// from OpenAI tool declarations, and performs zero reads and zero sends.
func TestRecallWire_OpenAI_FlagOffNotGranted(t *testing.T) {
	const wantClarify = "Designer in Alpha or Reporter in Beta?"
	mock := newRecallOpenAIMock(t, "should not be used", wantClarify)
	deps := newCountingRecallDeps(false)
	ts, _ := newOpenAIRecallTestServer(t, deps, mock.wsURL())

	conn := dialRecallWS(t, ts, SubprotocolV1Recall, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1)
	if conn.Subprotocol() == SubprotocolV1Recall {
		t.Fatal("recall subprotocol granted while hub.voice_recall is off")
	}
	if conn.Subprotocol() != SubprotocolV1FeedTimeZone {
		t.Fatalf("subprotocol = %q, want fallback %q", conn.Subprotocol(), SubprotocolV1FeedTimeZone)
	}

	msgs, _ := sendHelloAndCommitPCM(t, conn, "u_oa_flag_off")
	for _, m := range msgs {
		if _, ok := m.(voiceproto.AnswerSourceMessage); ok {
			t.Fatalf("answer.source emitted while hub.voice_recall is off: %+v", m)
		}
		if _, ok := m.(voiceproto.ToolResultMessage); ok {
			t.Fatalf("unexpected tool.result: %+v", m)
		}
	}
	if got := deps.readCount(); got != 0 {
		t.Fatalf("ReadRecall calls = %d, want 0", got)
	}
	if got := deps.dispatches.Load(); got != 0 {
		t.Fatalf("DispatchDelegate calls = %d, want 0", got)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.sessionUpdateTools) != 1 || slices.Contains(mock.sessionUpdateTools[0], recall.ToolName) {
		t.Fatalf("session.update tools = %v, must not declare %q when flag is off", mock.sessionUpdateTools, recall.ToolName)
	}
	if len(mock.planCreateTools) != 1 || slices.Contains(mock.planCreateTools[0], recall.ToolName) {
		t.Fatalf("planning response.create tools = %v, must not declare %q when flag is off", mock.planCreateTools, recall.ToolName)
	}
}

// TestRecallWire_OpenAI_OlderPeerNotGrantedUnchanged proves that an older peer
// that does not advertise scion.voice.v1.recall never gets recall granted or
// read_context declared on OpenAI even when hub.voice_recall is enabled, and
// retains existing direct-clarification behaviour with zero sends.
func TestRecallWire_OpenAI_OlderPeerNotGrantedUnchanged(t *testing.T) {
	const wantClarify = "Designer in Alpha or Reporter in Beta?"
	mock := newRecallOpenAIMock(t, "should not be used", wantClarify)
	deps := newCountingRecallDeps(true)
	ts, _ := newOpenAIRecallTestServer(t, deps, mock.wsURL())

	conn := dialRecallWS(t, ts, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1)
	if conn.Subprotocol() != SubprotocolV1FeedTimeZone {
		t.Fatalf("subprotocol = %q, want %q", conn.Subprotocol(), SubprotocolV1FeedTimeZone)
	}

	msgs, _ := sendHelloAndCommitPCM(t, conn, "u_oa_older_peer")
	var caption string
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.AnswerSourceMessage:
			t.Fatalf("answer.source sent to older peer without recall subprotocol: %+v", v)
		case voiceproto.ToolResultMessage:
			t.Fatalf("unexpected tool.result: %+v", v)
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				caption = v.Text
			}
		}
	}
	const wantCanonicalClarify = "Which agent should I contact: Designer (alpha) or Reporter (beta)?"
	if caption != wantCanonicalClarify {
		t.Fatalf("assistant caption = %q, want Hub-rendered canonical clarification %q", caption, wantCanonicalClarify)
	}
	if got := deps.readCount(); got != 0 {
		t.Fatalf("ReadRecall calls = %d, want 0", got)
	}
	if got := deps.dispatches.Load(); got != 0 {
		t.Fatalf("DispatchDelegate calls = %d, want 0", got)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.sessionUpdateTools) != 1 || slices.Contains(mock.sessionUpdateTools[0], recall.ToolName) {
		t.Fatalf("session.update tools = %v, must not declare %q for older peer", mock.sessionUpdateTools, recall.ToolName)
	}
	if len(mock.planCreateTools) != 1 || slices.Contains(mock.planCreateTools[0], recall.ToolName) {
		t.Fatalf("planning response.create tools = %v, must not declare %q for older peer", mock.planCreateTools, recall.ToolName)
	}
}

// TestRecallWire_DynamicProviderOverride_GeminiOpenAIGemini proves that a
// single Handler with a dynamic ProviderConfig override tracks recallGrantable
// and the WebSocket subprotocol offer across Gemini -> OpenAI -> Unconfigured
// -> Gemini transitions while hub.voice_recall is enabled.
func TestRecallWire_DynamicProviderOverride_GeminiOpenAIGemini(t *testing.T) {
	mockOA := newRecallOpenAIMock(t, "The designer said I expect it by three.", "Who would you like me to contact?")
	deps := newCountingRecallDeps(true)

	var modeMu sync.Mutex
	activeMode := ProviderModeGemini

	cfg := DefaultConfig()
	cfg.ProviderConfig = func() ProviderSelectionConfig {
		modeMu.Lock()
		mode := activeMode
		modeMu.Unlock()
		switch mode {
		case ProviderModeGemini:
			return ProviderSelectionConfig{
				Mode: ProviderModeGemini,
				Gemini: GeminiProviderConfig{
					EndpointURL:             "ws://127.0.0.1:1/unused-gemini",
					CredentialLookup:        gemini.StaticCredentialLookup("offline-gemini-key"),
					AllowInsecureLoopbackWS: true,
				},
			}
		case ProviderModeOpenAI:
			return ProviderSelectionConfig{
				Mode: ProviderModeOpenAI,
				OpenAI: OpenAIProviderConfig{
					EndpointURL:             mockOA.wsURL(),
					Model:                   openai.DefaultModel,
					CredentialLookup:        openai.StaticCredentialLookup("offline-openai-key"),
					AllowInsecureLoopbackWS: true,
				},
			}
		default:
			return ProviderSelectionConfig{Mode: mode}
		}
	}

	h := NewHandler(deps, cfg)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	setMode := func(m ProviderMode) {
		modeMu.Lock()
		activeMode = m
		modeMu.Unlock()
	}

	// closeAndDrain closes the client side and waits until the server handler
	// has released its per-user connection slot. Close returns before the
	// server observes it, so redialing immediately can hit the concurrent
	// connection limit (HTTP 429) under load.
	closeAndDrain := func(conn *websocket.Conn) {
		t.Helper()
		_ = conn.Close()
		deadline := time.Now().Add(5 * time.Second)
		for {
			reg := h.Registry()
			reg.mu.Lock()
			n := len(reg.activeConnsByUser)
			reg.mu.Unlock()
			if n == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("server did not release connection slots after client close (active users: %d)", n)
			}
			time.Sleep(time.Millisecond)
		}
	}

	checkOffer := func(step string, wantGrantable bool, wantSubproto string) *websocket.Conn {
		t.Helper()
		if got := h.recallGrantable(); got != wantGrantable {
			t.Fatalf("%s: recallGrantable() = %v, want %v", step, got, wantGrantable)
		}
		offered := h.upgraderFor().Subprotocols
		if slices.Contains(offered, SubprotocolV1Recall) != wantGrantable {
			t.Fatalf("%s: upgraderFor().Subprotocols = %v, want recall offered=%v", step, offered, wantGrantable)
		}
		conn := dialRecallWS(t, ts, SubprotocolV1Recall, SubprotocolV1FeedTimeZone, SubprotocolV1)
		if conn.Subprotocol() != wantSubproto {
			t.Fatalf("%s: negotiated subprotocol = %q, want %q", step, conn.Subprotocol(), wantSubproto)
		}
		return conn
	}

	// 1. Gemini -> recall grantable & offered.
	gemConn1 := checkOffer("step1_gemini", true, SubprotocolV1Recall)
	closeAndDrain(gemConn1)

	// 2. Switch dynamically to OpenAI -> recall grantable, offered, and runs read_context with 0 sends.
	setMode(ProviderModeOpenAI)
	oaConn := checkOffer("step2_openai", true, SubprotocolV1Recall)
	msgs, _ := sendHelloAndCommitPCM(t, oaConn, "u_dyn_oa")
	var sawVerified bool
	for _, m := range msgs {
		if a, ok := m.(voiceproto.AnswerSourceMessage); ok && a.State == voiceproto.AnswerSourceVerified {
			sawVerified = true
		}
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			t.Fatalf("step2_openai: unexpected tool.result: %+v", tr)
		}
	}
	if !sawVerified {
		t.Fatalf("step2_openai: expected verified answer.source, got %+v", msgs)
	}
	if got := deps.dispatches.Load(); got != 0 {
		t.Fatalf("step2_openai: DispatchDelegate calls = %d, want 0", got)
	}
	closeAndDrain(oaConn)

	// 3. Switch dynamically to Unconfigured -> recall not grantable & WS falls back.
	setMode(ProviderModeUnconfigured)
	unconfConn := checkOffer("step3_unconfigured", false, SubprotocolV1FeedTimeZone)
	closeAndDrain(unconfConn)

	// 4. Switch dynamically back to Gemini -> recall grantable & offered again.
	setMode(ProviderModeGemini)
	gemConn2 := checkOffer("step4_gemini_return", true, SubprotocolV1Recall)
	closeAndDrain(gemConn2)

	// 5. Switch to OpenAI with hub.voice_recall toggled off -> not grantable & WS falls back.
	setMode(ProviderModeOpenAI)
	deps.SetRecallEnabled(false)
	oaOffConn := checkOffer("step5_openai_flag_off", false, SubprotocolV1FeedTimeZone)
	closeAndDrain(oaOffConn)
}
