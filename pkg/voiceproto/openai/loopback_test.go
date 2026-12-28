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

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type scriptedWS struct {
	srv         *httptest.Server
	url         string
	mu          sync.Mutex
	conns       int
	clientMsgs  int
	betaHeaders []string
}

func startScriptedWS(t *testing.T, handler func(connNum int, conn *websocket.Conn)) *scriptedWS {
	t.Helper()
	sw := &scriptedWS{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	sw.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw.mu.Lock()
		sw.conns++
		n := sw.conns
		if b := r.Header.Get("OpenAI-Beta"); b != "" {
			sw.betaHeaders = append(sw.betaHeaders, b)
		}
		sw.mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		handler(n, conn)
	}))
	t.Cleanup(sw.srv.Close)
	sw.url = "ws" + strings.TrimPrefix(sw.srv.URL, "http")
	return sw
}

func doGAHandshake(conn *websocket.Conn) (isToolFree bool, err error) {
	if err := conn.WriteJSON(map[string]any{
		"type":    "session.created",
		"session": map[string]any{"type": "realtime"},
	}); err != nil {
		return false, err
	}
	var su struct {
		Type    string `json:"type"`
		Session struct {
			Tools []any `json:"tools"`
		} `json:"session"`
	}
	if err := conn.ReadJSON(&su); err != nil {
		return false, err
	}
	if su.Type != "session.update" {
		return false, fmt.Errorf("expected session.update, got %q", su.Type)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "session.updated",
		"session": map[string]any{
			"type": "realtime",
			"audio": map[string]any{
				"input": map[string]any{
					"format":         map[string]any{"type": "audio/pcm", "rate": 24000},
					"turn_detection": nil,
				},
			},
		},
	}); err != nil {
		return false, err
	}
	return len(su.Session.Tools) == 0, nil
}

func readSynthesisTextUntilResponseCreate(conn *websocket.Conn) (string, error) {
	var text string
	for {
		var msg map[string]any
		if err := conn.ReadJSON(&msg); err != nil {
			return "", err
		}
		if msg["type"] == "conversation.item.create" {
			if item, ok := msg["item"].(map[string]any); ok {
				if content, ok := item["content"].([]any); ok {
					for _, rawPart := range content {
						if part, ok := rawPart.(map[string]any); ok {
							if s, ok := part["text"].(string); ok && s != "" {
								text = s
							}
						}
					}
				}
			}
			continue
		}
		if msg["type"] == "response.create" {
			return text, nil
		}
	}
}

func readUntilResponseCreate(conn *websocket.Conn) (map[string]any, error) {
	for {
		var msg map[string]any
		if err := conn.ReadJSON(&msg); err != nil {
			return nil, err
		}
		if msg["type"] == "input_audio_buffer.commit" {
			_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed"})
			continue
		}
		if msg["type"] == "response.create" {
			return msg, nil
		}
	}
}

func newLoopbackSession(t *testing.T, adapter *Adapter, dir []voiceproto.DirectoryAgent) (*voiceproto.Session, *voiceproto.SimDispatcher, uint64) {
	t.Helper()
	disp := voiceproto.NewSimDispatcher(dir)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
		SessionID: "vs_openai_loopback",
		Clock:     func() time.Time { return now },
	})
	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return sess, disp, ready.Epoch
}

func commitTurn(t *testing.T, sess *voiceproto.Session, epoch uint64, uttID, reqID, transcript string, streamID uint32) error {
	t.Helper()
	if err := sess.HandleInputStart(voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	}, reqID, transcript); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	return sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})
}

func TestConfigValidation_FailClosed(t *testing.T) {
	// Missing CredentialLookup fails closed with ErrMissingCredentials.
	if _, err := NewAdapter(Config{}); !errors.Is(err, voiceproto.ErrMissingCredentials) {
		t.Fatalf("nil CredentialLookup: got %v, want ErrMissingCredentials", err)
	}

	// Bad endpoints.
	badEndpoints := []struct {
		url        string
		requireTLS bool
	}{
		{"http://api.openai.com/v1/realtime", false},
		{"ws://api.openai.com/v1/realtime", false},
		{"ws://127.0.0.1:8080/v1/realtime", true},
		{"wss://localhost:8443/v1/realtime", true},
		{"wss://127.0.0.1:8443/v1/realtime", true},
		{"wss://169.254.169.254/v1/realtime", true},
		{"wss://user:pass@api.openai.com/v1/realtime", true},
		{"wss://api.openai.com/v1/realtime?api_key=sk-123", true},
		{"wss://api.openai.com/v1/realtime?key=sk-123", true},
		{"wss://api.openai.com/v1/realtime?authorization=Bearer+sk", true},
	}
	for _, tc := range badEndpoints {
		_, err := NewAdapter(Config{
			EndpointURL:      tc.url,
			RequireTLS:       tc.requireTLS,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if !errors.Is(err, voiceproto.ErrInvalidConfig) {
			t.Errorf("endpoint %q (RequireTLS=%v): got %v, want ErrInvalidConfig", tc.url, tc.requireTLS, err)
		}
	}

	// Bad model / voice.
	if _, err := NewAdapter(Config{Model: "bad model/name", CredentialLookup: StaticCredentialLookup("k")}); !errors.Is(err, voiceproto.ErrInvalidConfig) {
		t.Errorf("bad model: got %v, want ErrInvalidConfig", err)
	}
	if _, err := NewAdapter(Config{VoiceName: "bad voice!", CredentialLookup: StaticCredentialLookup("k")}); !errors.Is(err, voiceproto.ErrInvalidConfig) {
		t.Errorf("bad voice: got %v, want ErrInvalidConfig", err)
	}

	// Server enabling turn_detection in session.updated fails closed before any audio.
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		_ = conn.WriteJSON(map[string]any{"type": "session.created"})
		var msg map[string]any
		_ = conn.ReadJSON(&msg)
		_ = conn.WriteJSON(map[string]any{
			"type": "session.updated",
			"session": map[string]any{
				"audio": map[string]any{
					"input": map[string]any{
						"turn_detection": map[string]any{"type": "server_vad"},
					},
				},
			},
		})
	})
	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("k"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()
	if err := adapter.Connect(context.Background()); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Fatalf("Connect with server_vad: got %v, want ErrInvalidProviderResponse", err)
	}
}

func TestLoopback_P56_Negative1_And_2_PreToolCallPreambleSuppressed(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
		{AgentID: "release-green", Project: "green", DisplayName: "Release Green", Role: "release", Allowed: false},
	}

	cases := []struct {
		name        string
		target      string
		project     string
		wantOutcome voiceproto.ToolOutcome
		receiptText string
	}{
		{
			name:        "P56_A1_accepted_preamble_suppressed",
			target:      "build-red",
			project:     "red",
			wantOutcome: voiceproto.ToolOutcomeAccepted,
			receiptText: "Okay, I sent that to build-red in red.",
		},
		{
			name:        "P56_A4_denied_preamble_suppressed",
			target:      "release-green",
			project:     "green",
			wantOutcome: voiceproto.ToolOutcomeDenied,
			receiptText: "Cannot send to release-green: permission denied.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
				if _, err := doGAHandshake(conn); err != nil {
					return
				}
				if _, err := readUntilResponseCreate(conn); err != nil {
					return
				}
				// Simulate P56 failure: model emits premature audio & audio transcript BEFORE tool call.
				prematurePCM := makeDeterministicPCM(0xBAD00001, voiceproto.DefaultAudioFormat(), 2)
				argsJSON := fmt.Sprintf(`{"target_hint":%q,"project_hint":%q,"body":"check status"}`, tc.target, tc.project)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_plan"}})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_plan", "delta": base64.StdEncoding.EncodeToString(prematurePCM)})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": "resp_plan", "delta": "Sure, I am sending that right now."})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.function_call_arguments.done",
					"response_id": "resp_plan",
					"item_id":     "item_1",
					"call_id":     "call_p56",
					"name":        sendAgentMessageToolName,
					"arguments":   argsJSON,
				})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_plan", "status": "completed"}})

				// Receipt follow-up.
				if _, err := readUntilResponseCreate(conn); err != nil {
					return
				}
				receiptPCM := makeDeterministicPCM(0xCAFE0002, voiceproto.DefaultAudioFormat(), 2)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_rcpt"}})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_rcpt", "delta": base64.StdEncoding.EncodeToString(receiptPCM)})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_rcpt", "transcript": tc.receiptText})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_rcpt", "status": "completed"}})
			})

			adapter, err := NewAdapter(Config{
				EndpointURL:      sw.url,
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        dir,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			sess, _, epoch := newLoopbackSession(t, adapter, dir)
			if err := commitTurn(t, sess, epoch, "u1", "req_1", "ask "+tc.target, 1); err != nil {
				t.Fatalf("commitTurn: %v", err)
			}

			if got := adapter.Metrics().SuppressedPreambles; got < 1 {
				t.Fatalf("SuppressedPreambles = %d, want >= 1", got)
			}

			// Verify tool.result precedes any playback.start or caption.update, and no premature text leaked.
			sawToolResult := false
			sawPlayback := false
			for _, m := range sess.OutboundMessages() {
				switch msg := m.(type) {
				case voiceproto.ToolResultMessage:
					if msg.Outcome != tc.wantOutcome {
						t.Fatalf("tool.result outcome = %q, want %q", msg.Outcome, tc.wantOutcome)
					}
					sawToolResult = true
				case voiceproto.PlaybackStartMessage:
					if !sawToolResult {
						t.Fatalf("playback.start emitted BEFORE tool.result: %+v", msg)
					}
					sawPlayback = true
				case voiceproto.CaptionUpdateMessage:
					if strings.Contains(strings.ToLower(msg.Text), "sending that right now") {
						t.Fatalf("premature preamble leaked to caption: %q", msg.Text)
					}
				}
			}
			if !sawToolResult || !sawPlayback {
				t.Fatalf("sawToolResult=%v sawPlayback=%v, want both true", sawToolResult, sawPlayback)
			}
		})
	}
}

func TestLoopback_P56_Negative3_AudibleClarificationAndQuietUngrounded(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "Reporter", Role: "reporter", Allowed: true},
		{AgentID: "reporter-beta", Project: "beta", DisplayName: "Reporter", Role: "reporter", Allowed: true},
	}

	var synthConns atomic.Int32
	sw := startScriptedWS(t, func(connNum int, conn *websocket.Conn) {
		toolFree, err := doGAHandshake(conn)
		if err != nil {
			return
		}
		if toolFree {
			synthConns.Add(1)
			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			pcm := makeDeterministicPCM(0xCAFE0003, voiceproto.DefaultAudioFormat(), 2)
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_synth"}})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_synth", "delta": base64.StdEncoding.EncodeToString(pcm)})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_synth", "status": "completed"}})
			return
		}
		// Primary planning connection: Turn 1 returns grounded clarification; Turn 2 returns ungrounded text.
		for turn := 1; turn <= 2; turn++ {
			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			respID := fmt.Sprintf("resp_plan_%d", turn)
			text := "Which reporter should I ask, Alpha or Beta?"
			if turn == 2 {
				text = "I sent that to Gamma for you."
			}
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_text.delta", "response_id": respID, "delta": text})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
		}
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	sess, disp, epoch := newLoopbackSession(t, adapter, dir)

	// Turn 1: grounded clarification -> matching caption, 1 isolated tool-free synthesis, 0 dispatches.
	if err := commitTurn(t, sess, epoch, "u1", "req_1", "ask the reporter", 1); err != nil {
		t.Fatalf("commitTurn(u1): %v", err)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dispatches = %d, want 0", len(disp.SentDMs()))
	}
	if got := synthConns.Load(); got != 1 {
		t.Fatalf("isolated synthesis connections = %d, want 1", got)
	}
	sawClarificationCaption := false
	for _, m := range sess.OutboundMessages() {
		if capMsg, ok := m.(voiceproto.CaptionUpdateMessage); ok && capMsg.Text == "Which Reporter did you mean: alpha or beta?" {
			sawClarificationCaption = true
		}
	}
	if !sawClarificationCaption {
		t.Fatal("missing clarification caption")
	}

	// Turn 2: ungrounded/withdrawal audio-only turn -> quiet NoDispatchOutcomeText, 0 extra synthesis, 0 dispatches.
	if err := sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
		UtteranceID: "u2", StreamID: 2, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	}, "req_2", ""); err != nil {
		t.Fatalf("HandleInputStart(u2): %v", err)
	}
	if err := sess.HandleInputFrame(voiceproto.AudioFrame{
		Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
		StreamID: 2, Epoch: epoch, Sequence: 0,
		Payload: makeDeterministicPCM(0x11111111, voiceproto.DefaultAudioFormat(), 1),
	}); err != nil {
		t.Fatalf("HandleInputFrame(u2): %v", err)
	}
	if err := sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: epoch,
		UtteranceID: "u2", StreamID: 2, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd(u2): %v", err)
	}
	// The quiet turn ends with one spoken (provider-synthesized) no-dispatch
	// line: the clarification above plus this one.
	if got := synthConns.Load(); got != 2 {
		t.Fatalf("ungrounded turn synthesis: synthConns = %d, want 2 (clarification + no-dispatch line)", got)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dispatches = %d, want 0", len(disp.SentDMs()))
	}
}

func TestLoopback_P56_Negative4_SilentReceiptCompletion(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
	}

	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		if _, err := doGAHandshake(conn); err != nil {
			return
		}
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		argsJSON := `{"target_hint":"build-red","project_hint":"red","body":"status"}`
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.function_call_arguments.done", "response_id": "resp_1",
			"item_id": "item_1", "call_id": "call_silent", "name": sendAgentMessageToolName, "arguments": argsJSON,
		})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_1", "status": "completed"}})

		// Receipt response completes with ZERO audio bytes (P56 Gemini A1 failure mode).
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_2"}})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_2", "transcript": "Sent to build-red in project red."})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_2", "status": "completed"}})
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	sess, _, epoch := newLoopbackSession(t, adapter, dir)
	err = commitTurn(t, sess, epoch, "u1", "req_1", "ask build-red", 1)
	// Session handles ErrReceiptAudioMissing on ToolOutcomeAccepted with local fallback
	// and returns a Handled ProviderStageError wrapping ErrReceiptAudioMissing.
	var stageErr *voiceproto.ProviderStageError
	if !errors.As(err, &stageErr) || !stageErr.Handled || !errors.Is(err, voiceproto.ErrReceiptAudioMissing) {
		t.Fatalf("got err = %v, want Handled ProviderStageError wrapping ErrReceiptAudioMissing", err)
	}
}

func TestLoopback_DiscardedTurn_SendsZeroWSFrames(t *testing.T) {
	var sw *scriptedWS
	sw = startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		sw.mu.Lock()
		sw.clientMsgs++
		sw.mu.Unlock()
		_, _ = doGAHandshake(conn)
	})
	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if _, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		UtteranceID: "u_empty",
		RequestID:   "req_empty",
	}); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Fatalf("empty PlanUtterance: got %v, want ErrInvalidProviderResponse", err)
	}
	sw.mu.Lock()
	conns := sw.conns
	sw.mu.Unlock()
	if conns != 0 {
		t.Fatalf("WS connections opened for empty/discarded turn = %d, want 0", conns)
	}
}

func TestLoopback_LateEventsFromPriorResponseIgnored(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
		{AgentID: "build-blue", Project: "blue", DisplayName: "Build Blue", Role: "build", Allowed: true},
	}

	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		if _, err := doGAHandshake(conn); err != nil {
			return
		}
		// Turn 1: resp_1
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.function_call_arguments.done", "response_id": "resp_1",
			"item_id": "item_1", "call_id": "call_1", "name": sendAgentMessageToolName,
			"arguments": `{"target_hint":"build-red","project_hint":"red","body":"one"}`,
		})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_1", "status": "completed"}})

		// Receipt 1: resp_rcpt_1
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		pcm := makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 1)
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_rcpt_1"}})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_rcpt_1", "delta": base64.StdEncoding.EncodeToString(pcm)})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_rcpt_1", "transcript": "Sent to build-red."})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_rcpt_1", "status": "completed"}})

		// Turn 2: inject late duplicate events from resp_1 BEFORE resp_2!
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.function_call_arguments.done", "response_id": "resp_1",
			"item_id": "item_stale", "call_id": "call_stale", "name": sendAgentMessageToolName,
			"arguments": `{"target_hint":"build-red","project_hint":"red","body":"STALE"}`,
		})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_1", "status": "completed"}})

		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_2"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.function_call_arguments.done", "response_id": "resp_2",
			"item_id": "item_2", "call_id": "call_2", "name": sendAgentMessageToolName,
			"arguments": `{"target_hint":"build-blue","project_hint":"blue","body":"two"}`,
		})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_2", "status": "completed"}})
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// Turn 1.
	plan1, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		UtteranceID: "u1", RequestID: "req_1", Transcript: "ask build-red",
	})
	if err != nil || plan1.ToolCall == nil || plan1.ToolCall.TargetHint != "build-red" {
		t.Fatalf("plan1 = (%+v, %v), want build-red", plan1, err)
	}
	if _, err := adapter.RespondToReceipt(context.Background(), plan1.ToolCall.ProviderToolCallID, voiceproto.ToolResultMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
		RequestID: "req_1", Outcome: voiceproto.ToolOutcomeAccepted, MessageID: "m1", Recipient: "build-red", Project: "red",
	}); err != nil {
		t.Fatalf("RespondToReceipt(1): %v", err)
	}

	// Turn 2 must ignore late resp_1 events and cleanly return build-blue.
	plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		UtteranceID: "u2", RequestID: "req_2", Transcript: "ask build-blue",
	})
	if err != nil || plan2.ToolCall == nil || plan2.ToolCall.TargetHint != "build-blue" || plan2.ToolCall.Body != "two" {
		t.Fatalf("plan2 = (%+v, %v), want build-blue/two", plan2, err)
	}
}

func TestLoopback_StrictToolValidationFailures(t *testing.T) {
	cases := []struct {
		name   string
		events []map[string]any
		close  bool
	}{
		{
			name:  "missing_response_done_eof",
			close: true,
			events: []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": "r1"}},
				{"type": "response.function_call_arguments.done", "response_id": "r1", "item_id": "i1", "call_id": "c1", "name": sendAgentMessageToolName, "arguments": `{"target_hint":"build-red","body":"hi"}`},
			},
		},
		{
			name: "non_completed_status_failed",
			events: []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": "r1"}},
				{"type": "response.function_call_arguments.done", "response_id": "r1", "item_id": "i1", "call_id": "c1", "name": sendAgentMessageToolName, "arguments": `{"target_hint":"build-red","body":"hi"}`},
				{"type": "response.done", "response": map[string]any{"id": "r1", "status": "failed"}},
			},
		},
		{
			name: "non_completed_status_incomplete",
			events: []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": "r1"}},
				{"type": "response.done", "response": map[string]any{"id": "r1", "status": "incomplete"}},
			},
		},
		{
			name: "malformed_json_arguments",
			events: []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": "r1"}},
				{"type": "response.function_call_arguments.done", "response_id": "r1", "item_id": "i1", "call_id": "c1", "name": sendAgentMessageToolName, "arguments": `{"target_hint":`},
				{"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"}},
			},
		},
		{
			name: "multiple_tool_calls_rejected",
			events: []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": "r1"}},
				{"type": "response.function_call_arguments.done", "response_id": "r1", "item_id": "i1", "call_id": "c1", "name": sendAgentMessageToolName, "arguments": `{"target_hint":"build-red","body":"hi"}`},
				{"type": "response.function_call_arguments.done", "response_id": "r1", "item_id": "i2", "call_id": "c2", "name": sendAgentMessageToolName, "arguments": `{"target_hint":"build-blue","body":"hi"}`},
				{"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"}},
			},
		},
		{
			name: "unknown_tool_name",
			events: []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": "r1"}},
				{"type": "response.function_call_arguments.done", "response_id": "r1", "item_id": "i1", "call_id": "c1", "name": "delete_everything", "arguments": `{"target_hint":"build-red","body":"hi"}`},
				{"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"}},
			},
		},
		{
			name: "missing_call_id",
			events: []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": "r1"}},
				{"type": "response.function_call_arguments.done", "response_id": "r1", "item_id": "i1", "call_id": "", "name": sendAgentMessageToolName, "arguments": `{"target_hint":"build-red","body":"hi"}`},
				{"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
				if _, err := doGAHandshake(conn); err != nil {
					return
				}
				if _, err := readUntilResponseCreate(conn); err != nil {
					return
				}
				for _, ev := range tc.events {
					_ = conn.WriteJSON(ev)
				}
				if tc.close {
					_ = conn.Close()
				}
			})
			adapter, err := NewAdapter(Config{
				EndpointURL:      sw.url,
				CredentialLookup: StaticCredentialLookup("test-key"),
				TurnTimeout:      2 * time.Second,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
				UtteranceID: "u1", RequestID: "req_1", Transcript: "ask build-red",
			})
			if err == nil || plan.ToolCall != nil {
				t.Fatalf("expected error and nil ToolCall, got plan=%+v err=%v", plan, err)
			}
			if !tc.close && !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
				t.Fatalf("got err = %v, want ErrInvalidProviderResponse", err)
			}
		})
	}
}

func TestLoopback_StaleCallID_And_ReceiptGapSafety(t *testing.T) {
	var synthConns atomic.Int32
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		toolFree, err := doGAHandshake(conn)
		if err != nil {
			return
		}
		if toolFree {
			synthConns.Add(1)
			return
		}
		for i := 1; i <= 3; i++ {
			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			callID := fmt.Sprintf("call_%d", i)
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": fmt.Sprintf("rp_%d", i)}})
			_ = conn.WriteJSON(map[string]any{
				"type": "response.function_call_arguments.done", "response_id": fmt.Sprintf("rp_%d", i),
				"item_id": "i", "call_id": callID, "name": sendAgentMessageToolName,
				"arguments": `{"target_hint":"build-red","project_hint":"red","body":"hi"}`,
			})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": fmt.Sprintf("rp_%d", i), "status": "completed"}})

			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			pcm := makeDeterministicPCM(uint32(0xCAFE0000+i), voiceproto.DefaultAudioFormat(), 2)
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": fmt.Sprintf("rr_%d", i)}})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": fmt.Sprintf("rr_%d", i), "delta": base64.StdEncoding.EncodeToString(pcm)})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": fmt.Sprintf("rr_%d", i), "transcript": "Sent to build-red."})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": fmt.Sprintf("rr_%d", i), "status": "completed"}})
		}
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:          sw.url,
		CredentialLookup:     StaticCredentialLookup("test-key"),
		MaxAudioCacheEntries: 1, // Force eviction on second receipt to test stale-receipt guard!
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// 1. Stale/mismatched call_id rejected.
	if _, err := adapter.RespondToReceipt(context.Background(), "call_wrong", voiceproto.ToolResultMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
		RequestID: "req_bad", Outcome: voiceproto.ToolOutcomeAccepted, MessageID: "m0", Recipient: "build-red",
	}); !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		t.Fatalf("stale call_id: got %v, want ErrInvalidProviderResponse", err)
	}

	// 2. Receipt 1 cached, then Receipt 2 evicts Receipt 1 (MaxAudioCacheEntries=1).
	runPlanAndReceipt := func(reqID string) {
		plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
			UtteranceID: "u_" + reqID, RequestID: reqID, Transcript: "ask build-red",
		})
		if err != nil || plan.ToolCall == nil {
			t.Fatalf("PlanUtterance(%s): plan=%+v err=%v", reqID, plan, err)
		}
		if _, err := adapter.RespondToReceipt(context.Background(), plan.ToolCall.ProviderToolCallID, voiceproto.ToolResultMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
			RequestID: reqID, Outcome: voiceproto.ToolOutcomeAccepted, MessageID: "m_" + reqID, Recipient: "build-red", Project: "red",
		}); err != nil {
			t.Fatalf("RespondToReceipt(%s): %v", reqID, err)
		}
	}

	runPlanAndReceipt("req_1")
	runPlanAndReceipt("req_2") // Evicts req_1 from audioCache, but req_1 stays in seenReceiptRefs!

	// Evicted req_1 MUST be handled locally as ErrSpeechUnavailable and NEVER fall through to remote synthesis.
	frames, handled, err := adapter.TryTakeLocalSpeech(context.Background(), "req_1", "Sent.", voiceproto.DefaultAudioFormat())
	if !handled || !errors.Is(err, voiceproto.ErrSpeechUnavailable) || len(frames) != 0 {
		t.Fatalf("evicted req_1: frames=%d handled=%v err=%v, want handled=true ErrSpeechUnavailable", len(frames), handled, err)
	}

	// Concurrent consumption of req_2: exactly one goroutine gets the audio frames, the other gets ErrSpeechUnavailable (zero remote calls!).
	var wg sync.WaitGroup
	var gotAudio, gotUnavailable atomic.Int32
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, h, e := adapter.TryTakeLocalSpeech(context.Background(), "req_2", "Sent.", voiceproto.DefaultAudioFormat())
			if !h {
				t.Errorf("expected handled=true for req_2")
				return
			}
			if e == nil && len(f) == 2 {
				gotAudio.Add(1)
			} else if errors.Is(e, voiceproto.ErrSpeechUnavailable) {
				gotUnavailable.Add(1)
			} else {
				t.Errorf("unexpected result: frames=%d err=%v", len(f), e)
			}
		}()
	}
	wg.Wait()
	if gotAudio.Load() != 1 || gotUnavailable.Load() != 1 {
		t.Fatalf("concurrent take: gotAudio=%d gotUnavailable=%d, want 1 and 1", gotAudio.Load(), gotUnavailable.Load())
	}

	// 3. Cancellation at SynthesizeSpeech entry evicts & zeroes cache without remote fallthrough.
	runPlanAndReceipt("req_3")
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := adapter.SynthesizeSpeech(cancelCtx, "req_3", "Sent.", voiceproto.DefaultAudioFormat(), 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled SynthesizeSpeech: got %v, want context.Canceled", err)
	}
	// Subsequent call for req_3 must NOT fall through to remote synthesis.
	if _, err := adapter.SynthesizeSpeech(context.Background(), "req_3", "Sent.", voiceproto.DefaultAudioFormat(), 2); !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
		t.Fatalf("post-cancel SynthesizeSpeech(req_3): got %v, want ErrSpeechUnavailable", err)
	}
	if synthConns.Load() != 0 {
		t.Fatalf("unexpected remote synthesis calls = %d, want 0", synthConns.Load())
	}
}

func TestLoopback_DisconnectAfterAcceptance_NeverDispatchesTwice(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
	}

	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		if _, err := doGAHandshake(conn); err != nil {
			return
		}
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "r1"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.function_call_arguments.done", "response_id": "r1",
			"item_id": "i1", "call_id": "call_disc", "name": sendAgentMessageToolName,
			"arguments": `{"target_hint":"build-red","project_hint":"red","body":"deploy?"}`,
		})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"}})
		// Drop WS immediately after planning completes, before receipt follow-up finishes.
		_ = conn.Close()
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	sess, disp, epoch := newLoopbackSession(t, adapter, dir)
	_ = commitTurn(t, sess, epoch, "u1", "req_disc", "ask build-red", 1)

	// Hub accepted and persisted exactly ONE DM — never resent on upstream disconnect.
	if dms := disp.SentDMs(); len(dms) != 1 {
		t.Fatalf("SentDMs = %d, want exactly 1", len(dms))
	}
	if calls := disp.DispatchCalls("req_disc"); calls != 1 {
		t.Fatalf("DispatchCalls = %d, want 1", calls)
	}
}

func TestLoopback_DelayedReplyArrivingBeforeReceiptPlaybackFinishes(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
	}

	var synthConns atomic.Int32
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		toolFree, err := doGAHandshake(conn)
		if err != nil {
			return
		}
		if toolFree {
			synthConns.Add(1)
			spokenText, err := readSynthesisTextUntilResponseCreate(conn)
			if err != nil {
				return
			}
			pcm := makeDeterministicPCM(0xDEAD0001, voiceproto.DefaultAudioFormat(), 2)
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_reply"}})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_reply", "delta": base64.StdEncoding.EncodeToString(pcm)})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_reply", "transcript": spokenText})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_reply", "status": "completed"}})
			return
		}
		// Primary connection: plan + receipt.
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rp"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.function_call_arguments.done", "response_id": "rp",
			"item_id": "i1", "call_id": "call_r1", "name": sendAgentMessageToolName,
			"arguments": `{"target_hint":"build-red","project_hint":"red","body":"status"}`,
		})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rp", "status": "completed"}})

		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		pcm := makeDeterministicPCM(0xCAFE0099, voiceproto.DefaultAudioFormat(), 4)
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rr"}})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "rr", "delta": base64.StdEncoding.EncodeToString(pcm)})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "rr", "transcript": "Sent to build-red in project red."})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rr", "status": "completed"}})
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	sess, disp, epoch := newLoopbackSession(t, adapter, dir)
	if err := commitTurn(t, sess, epoch, "u1", "req_1", "ask build-red", 1); err != nil {
		t.Fatalf("commitTurn: %v", err)
	}
	dms := disp.SentDMs()
	if len(dms) != 1 {
		t.Fatalf("SentDMs = %d, want 1", len(dms))
	}

	// Receipt playback is now active (client has not acked completion yet).
	// Deliver a delayed reply BEFORE receipt playback finishes.
	if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID:  "msg_reply_1",
		Sender:     "build-red",
		Project:    "red",
		Summary:    "Build passed at https://ci.example.com/run/550e8400-e29b-41d4-a716-446655440000.",
		Link:       "/projects/red/dm/build-red#msg_reply_1",
		FrameCount: 2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}

	// Find active receipt playback ID and ack completion so the queued delayed reply plays.
	var receiptPlaybackID string
	var receiptGen uint64
	for _, m := range sess.OutboundMessages() {
		if ps, ok := m.(voiceproto.PlaybackStartMessage); ok && ps.Kind == voiceproto.PlaybackKindReceipt {
			receiptPlaybackID = ps.PlaybackID
			receiptGen = ps.Generation
		}
	}
	if receiptPlaybackID == "" {
		t.Fatal("missing receipt playback.start")
	}
	if err := sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: epoch,
		PlaybackID: receiptPlaybackID, Generation: receiptGen, Status: voiceproto.PlaybackAckCompleted,
		Seq: 3,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck: %v", err)
	}

	// Verify: isolated tool-free WS used for delayed reply, original card preserved untouched,
	// spoken caption redacted & attributed.
	if got := synthConns.Load(); got != 1 {
		t.Fatalf("isolated synthesis connections = %d, want 1", got)
	}
	sawCard := false
	sawReplyPlayback := false
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.ReplyCardMessage:
			if msg.MessageID == "msg_reply_1" && strings.Contains(msg.Summary, "https://ci.example.com") {
				sawCard = true
			}
		case voiceproto.PlaybackStartMessage:
			if msg.Kind == voiceproto.PlaybackKindReply {
				sawReplyPlayback = true
			}
		case voiceproto.CaptionUpdateMessage:
			if strings.Contains(msg.Text, "550e8400-e29b-41d4-a716-446655440000") {
				t.Fatalf("raw UUID leaked into spoken reply caption: %q", msg.Text)
			}
		}
	}
	if !sawCard {
		t.Fatal("original reply card not preserved untouched")
	}
	if !sawReplyPlayback {
		t.Fatal("delayed reply playback never started after receipt completed")
	}
}

func TestLoopback_Addendum1_FirstIDAfter129ReceiptsStaysLocal(t *testing.T) {
	var synthConns atomic.Int32
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		toolFree, err := doGAHandshake(conn)
		if err != nil {
			return
		}
		if toolFree {
			synthConns.Add(1)
		}
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// Simulate 130 distinct receipts so req_001 is evicted from BOTH audioCache
	// (capacity 16) and seenReceiptRefs (capacity 128).
	for i := 1; i <= 130; i++ {
		id := fmt.Sprintf("req_%03d", i)
		adapter.recordSeenReceiptRef(id)
		adapter.putCachedAudio(id, makeDeterministicPCM(uint32(i), voiceproto.DefaultAudioFormat(), 1))
	}

	// Verify req_001 is no longer in seenReceiptRefs (evicted after 129+ receipts).
	adapter.cacheMu.Lock()
	inFIFO := adapter.seenReceiptRefs["req_001"]
	adapter.cacheMu.Unlock()
	if inFIFO {
		t.Fatal("expected req_001 to have been evicted from 128-entry seenReceiptRefs FIFO")
	}

	// Even after FIFO eviction, receipt purpose MUST keep req_001 strictly local
	// with zero remote synthesis calls.
	receiptCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt)
	frames, handled, err := adapter.TryTakeLocalSpeech(receiptCtx, "req_001", "Sent to build-red.", voiceproto.DefaultAudioFormat())
	if !handled || !errors.Is(err, voiceproto.ErrSpeechUnavailable) || len(frames) != 0 {
		t.Fatalf("TryTakeLocalSpeech(req_001, receipt): frames=%d handled=%v err=%v, want handled=true ErrSpeechUnavailable", len(frames), handled, err)
	}
	if _, err := adapter.SynthesizeSpeech(receiptCtx, "req_001", "Sent to build-red.", voiceproto.DefaultAudioFormat(), 1); !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
		t.Fatalf("SynthesizeSpeech(req_001, receipt): got %v, want ErrSpeechUnavailable", err)
	}
	// Untagged context also fails closed on openai.Adapter.
	if _, err := adapter.SynthesizeSpeech(context.Background(), "req_001", "Sent to build-red.", voiceproto.DefaultAudioFormat(), 1); !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
		t.Fatalf("SynthesizeSpeech(req_001, unspecified): got %v, want ErrSpeechUnavailable", err)
	}
	if got := synthConns.Load(); got != 0 {
		t.Fatalf("remote synthesis connections after 129+ receipts = %d, want 0", got)
	}
}

type receiptHookProvider struct {
	*Adapter
	onReceiptReturned func(reqID string)
}

func (p *receiptHookProvider) RespondToReceipt(ctx context.Context, providerToolCallID string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	resp, err := p.Adapter.RespondToReceipt(ctx, providerToolCallID, receipt)
	if err == nil && p.onReceiptReturned != nil {
		p.onReceiptReturned(receipt.RequestID)
	}
	return resp, err
}

func (p *receiptHookProvider) DiscardLocalSpeech(refID string) {
	p.Adapter.DiscardLocalSpeech(refID)
}

func TestLoopback_Addendum2_SkippedReceiptInvalidatedBeforeEviction(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
	}

	t.Run("presence_away_gates_receipt", func(t *testing.T) {
		var synthConns atomic.Int32
		sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
			toolFree, err := doGAHandshake(conn)
			if err != nil {
				return
			}
			if toolFree {
				synthConns.Add(1)
				return
			}
			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rp"}})
			_ = conn.WriteJSON(map[string]any{
				"type": "response.function_call_arguments.done", "response_id": "rp",
				"item_id": "i1", "call_id": "call_skip", "name": sendAgentMessageToolName,
				"arguments": `{"target_hint":"build-red","project_hint":"red","body":"status"}`,
			})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rp", "status": "completed"}})

			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			pcm := makeDeterministicPCM(0xCAFE9999, voiceproto.DefaultAudioFormat(), 2)
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rr"}})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "rr", "delta": base64.StdEncoding.EncodeToString(pcm)})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "rr", "transcript": "Sent to build-red in project red."})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rr", "status": "completed"}})
		})

		adapter, err := NewAdapter(Config{
			EndpointURL:      sw.url,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		var sess *voiceproto.Session
		var epoch uint64
		var cachedAtReceiptReturn bool
		hooked := &receiptHookProvider{
			Adapter: adapter,
			onReceiptReturned: func(reqID string) {
				adapter.cacheMu.Lock()
				_, cachedAtReceiptReturn = adapter.audioCache[reqID]
				adapter.cacheMu.Unlock()
				// Gate speech via PresenceAway while RespondToReceipt is returning,
				// before Session checks speechAllowedForTurnLocked().
				if err := sess.HandleActivityUpdate(context.Background(), voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: epoch,
					Presence: voiceproto.PresenceAway,
				}); err != nil {
					t.Errorf("HandleActivityUpdate(away): %v", err)
				}
			},
		}

		disp := voiceproto.NewSimDispatcher(dir)
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		sess = voiceproto.NewSession(hooked, disp, voiceproto.SessionConfig{
			SessionID: "vs_openai_skip_away",
			Clock:     func() time.Time { return now },
		})
		ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		epoch = ready.Epoch

		if err := commitTurn(t, sess, epoch, "u_skip", "req_skip", "ask build-red", 1); err != nil {
			t.Fatalf("commitTurn: %v", err)
		}

		// Precondition: audio WAS cached when RespondToReceipt returned.
		if !cachedAtReceiptReturn {
			t.Fatal("precondition failed: audio was not cached when RespondToReceipt returned")
		}

		// Verify NO playback.start was emitted and a text receipt caption WAS emitted.
		sawTextReceipt := false
		for _, m := range sess.OutboundMessages() {
			switch msg := m.(type) {
			case voiceproto.PlaybackStartMessage:
				t.Fatalf("unexpected playback.start emitted on gated turn: %+v", msg)
			case voiceproto.CaptionUpdateMessage:
				if strings.Contains(msg.Text, "Sent to build-red") {
					sawTextReceipt = true
				}
			}
		}
		if !sawTextReceipt {
			t.Fatal("expected text receipt caption when playback was gated")
		}

		// Immediately (before any capacity eviction), req_skip MUST have been
		// invalidated from audioCache by Session's DiscardLocalSpeech call.
		adapter.cacheMu.Lock()
		_, stillCached := adapter.audioCache["req_skip"]
		adapter.cacheMu.Unlock()
		if stillCached {
			t.Fatal("skipped receipt audio was NOT invalidated from audioCache")
		}

		receiptCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt)
		frames, handled, err := adapter.TryTakeLocalSpeech(receiptCtx, "req_skip", "Sent.", voiceproto.DefaultAudioFormat())
		if !handled || !errors.Is(err, voiceproto.ErrSpeechUnavailable) || len(frames) != 0 {
			t.Fatalf("skipped req_skip TryTakeLocalSpeech: frames=%d handled=%v err=%v, want handled=true ErrSpeechUnavailable", len(frames), handled, err)
		}
		if _, err := adapter.SynthesizeSpeech(receiptCtx, "req_skip", "Sent.", voiceproto.DefaultAudioFormat(), 2); !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
			t.Fatalf("skipped req_skip SynthesizeSpeech: got %v, want ErrSpeechUnavailable", err)
		}
		if got := synthConns.Load(); got != 0 {
			t.Fatalf("skipped receipt triggered remote synthesis: synthConns = %d, want 0", got)
		}
	})

	t.Run("queued_turn_gates_receipt", func(t *testing.T) {
		var synthConns atomic.Int32
		sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
			toolFree, err := doGAHandshake(conn)
			if err != nil {
				return
			}
			if toolFree {
				synthConns.Add(1)
				return
			}
			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rp1"}})
			_ = conn.WriteJSON(map[string]any{
				"type": "response.function_call_arguments.done", "response_id": "rp1",
				"item_id": "i1", "call_id": "call_q1", "name": sendAgentMessageToolName,
				"arguments": `{"target_hint":"build-red","project_hint":"red","body":"first"}`,
			})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rp1", "status": "completed"}})

			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			pcm := makeDeterministicPCM(0xCAFE8888, voiceproto.DefaultAudioFormat(), 2)
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rr1"}})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "rr1", "delta": base64.StdEncoding.EncodeToString(pcm)})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "rr1", "transcript": "Sent to build-red in project red."})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rr1", "status": "completed"}})
		})

		adapter, err := NewAdapter(Config{
			EndpointURL:      sw.url,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		var sess *voiceproto.Session
		var epoch uint64
		var cachedAtReceiptReturn bool
		hooked := &receiptHookProvider{
			Adapter: adapter,
			onReceiptReturned: func(reqID string) {
				adapter.cacheMu.Lock()
				_, cachedAtReceiptReturn = adapter.audioCache[reqID]
				adapter.cacheMu.Unlock()
				// Admit a second turn into turnQueue before Session checks
				// speechAllowedForTurnLocked(), so turn 1 receipt speech is skipped.
				if err := sess.HandleInputStart(voiceproto.InputStartMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
					UtteranceID: "u_q2", StreamID: 2, Trigger: voiceproto.TriggerToggle, Audio: voiceproto.DefaultAudioFormat(),
				}, "req_q2", "second turn"); err != nil {
					t.Errorf("HandleInputStart(u_q2): %v", err)
					return
				}
				if _, err := sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: epoch,
					UtteranceID: "u_q2", StreamID: 2, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndEOF,
				}); err != nil {
					t.Errorf("AdmitCommit(u_q2): %v", err)
				}
			},
		}

		disp := voiceproto.NewSimDispatcher(dir)
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		sess = voiceproto.NewSession(hooked, disp, voiceproto.SessionConfig{
			SessionID: "vs_openai_skip_queue",
			Clock:     func() time.Time { return now },
		})
		sess.SetAutoTurnsAllowed(true)
		ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityAutoTurns},
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		epoch = ready.Epoch

		if err := commitTurn(t, sess, epoch, "u_q1", "req_q1", "ask build-red", 1); err != nil {
			t.Fatalf("commitTurn(u_q1): %v", err)
		}

		if !cachedAtReceiptReturn {
			t.Fatal("precondition failed: audio was not cached when RespondToReceipt returned")
		}
		for _, m := range sess.OutboundMessages() {
			if ps, ok := m.(voiceproto.PlaybackStartMessage); ok {
				t.Fatalf("unexpected playback.start emitted while turn 2 was queued: %+v", ps)
			}
		}
		adapter.cacheMu.Lock()
		_, stillCached := adapter.audioCache["req_q1"]
		adapter.cacheMu.Unlock()
		if stillCached {
			t.Fatal("queued-turn-gated receipt audio was NOT invalidated from audioCache")
		}
		receiptCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt)
		if _, handled, err := adapter.TryTakeLocalSpeech(receiptCtx, "req_q1", "Sent.", voiceproto.DefaultAudioFormat()); !handled || !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
			t.Fatalf("TryTakeLocalSpeech(req_q1): handled=%v err=%v, want handled=true ErrSpeechUnavailable", handled, err)
		}
		if got := synthConns.Load(); got != 0 {
			t.Fatalf("queued-turn-gated receipt triggered remote synthesis: %d", got)
		}
	})
}

func TestLoopback_DiscardLocalSpeech_DirectUnit(t *testing.T) {
	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws://127.0.0.1:1/unused",
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	adapter.putCachedAudio("req_direct", makeDeterministicPCM(0xCAFE1111, voiceproto.DefaultAudioFormat(), 1))
	adapter.DiscardLocalSpeech("req_direct")

	adapter.cacheMu.Lock()
	_, stillCached := adapter.audioCache["req_direct"]
	adapter.cacheMu.Unlock()
	if stillCached {
		t.Fatal("DiscardLocalSpeech left entry in audioCache")
	}
	receiptCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt)
	if _, handled, err := adapter.TryTakeLocalSpeech(receiptCtx, "req_direct", "Sent.", voiceproto.DefaultAudioFormat()); !handled || !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
		t.Fatalf("after DiscardLocalSpeech: handled=%v err=%v, want handled=true ErrSpeechUnavailable", handled, err)
	}
}

func TestLoopback_OversizedReceiptTranscriptRejected(t *testing.T) {
	cases := []struct {
		name      string
		eventType string
		field     string
	}{
		{"oversized_delta", "response.output_audio_transcript.delta", "delta"},
		{"oversized_done", "response.output_audio_transcript.done", "transcript"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
				if _, err := doGAHandshake(conn); err != nil {
					return
				}
				if _, err := readUntilResponseCreate(conn); err != nil {
					return
				}
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rp"}})
				_ = conn.WriteJSON(map[string]any{
					"type": "response.function_call_arguments.done", "response_id": "rp",
					"item_id": "i1", "call_id": "call_big", "name": sendAgentMessageToolName,
					"arguments": `{"target_hint":"build-red","project_hint":"red","body":"hi"}`,
				})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rp", "status": "completed"}})

				if _, err := readUntilResponseCreate(conn); err != nil {
					return
				}
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rr"}})
				_ = conn.WriteJSON(map[string]any{
					"type":        tc.eventType,
					"response_id": "rr",
					tc.field:      strings.Repeat("a", 256),
				})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rr", "status": "completed"}})
			})

			adapter, err := NewAdapter(Config{
				EndpointURL:      sw.url,
				CredentialLookup: StaticCredentialLookup("test-key"),
				MaxTextBytes:     64,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			plan, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
				UtteranceID: "u1", RequestID: "req_big", Transcript: "ask build-red",
			})
			if err != nil || plan.ToolCall == nil {
				t.Fatalf("PlanUtterance: plan=%+v err=%v", plan, err)
			}
			_, err = adapter.RespondToReceipt(context.Background(), plan.ToolCall.ProviderToolCallID, voiceproto.ToolResultMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeToolResult, Epoch: 1,
				RequestID: "req_big", Outcome: voiceproto.ToolOutcomeAccepted, MessageID: "m1", Recipient: "build-red", Project: "red",
			})
			if !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
				t.Fatalf("RespondToReceipt with oversized transcript: got %v, want ErrInvalidProviderResponse", err)
			}
		})
	}
}

func TestLoopback_Addendum3_LegitimateTextClarificationPositiveRemoteWork(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "Reporter", Role: "reporter", Allowed: true},
		{AgentID: "reporter-beta", Project: "beta", DisplayName: "Reporter", Role: "reporter", Allowed: true},
	}

	var synthConns atomic.Int32
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		toolFree, err := doGAHandshake(conn)
		if err != nil {
			return
		}
		if toolFree {
			synthConns.Add(1)
			if _, err := readUntilResponseCreate(conn); err != nil {
				return
			}
			pcm := makeDeterministicPCM(0xCAFE0077, voiceproto.DefaultAudioFormat(), 2)
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rs"}})
			_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "rs", "delta": base64.StdEncoding.EncodeToString(pcm)})
			_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rs", "status": "completed"}})
			return
		}
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rp"}})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_text.delta", "response_id": "rp", "delta": "Do you mean the reporter in Alpha or the reporter in Beta?"})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rp", "status": "completed"}})
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// Verify purpose distinction directly: clarification returns handled=false
	// (positive fresh remote work), whereas receipt returns handled=true + ErrSpeechUnavailable.
	clarifyCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeClarification)
	if _, handled, err := adapter.TryTakeLocalSpeech(clarifyCtx, "u_clarify", "Do you mean the reporter in Alpha or the reporter in Beta?", voiceproto.DefaultAudioFormat()); handled || err != nil {
		t.Fatalf("TryTakeLocalSpeech(clarification): handled=%v err=%v, want handled=false nil", handled, err)
	}
	receiptCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt)
	if _, handled, err := adapter.TryTakeLocalSpeech(receiptCtx, "u_clarify", "Do you mean the reporter in Alpha or the reporter in Beta?", voiceproto.DefaultAudioFormat()); !handled || !errors.Is(err, voiceproto.ErrSpeechUnavailable) {
		t.Fatalf("TryTakeLocalSpeech(receipt): handled=%v err=%v, want handled=true ErrSpeechUnavailable", handled, err)
	}

	// End-to-end through Session (even though Session uses PlaybackKindReceipt
	// for DirectReply, the trusted SynthesisPurposeClarification tag allows
	// exactly 1 isolated tool-free synthesis with matching caption and 0 dispatches).
	sess, disp, epoch := newLoopbackSession(t, adapter, dir)
	if err := commitTurn(t, sess, epoch, "u_clarify", "req_clarify", "ask the reporter", 1); err != nil {
		t.Fatalf("commitTurn: %v", err)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("dispatches = %d, want 0", len(disp.SentDMs()))
	}
	if got := synthConns.Load(); got != 1 {
		t.Fatalf("isolated synthesis connections = %d, want 1", got)
	}
	sawCaption := false
	for _, m := range sess.OutboundMessages() {
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Text == "Which Reporter did you mean: alpha or beta?" {
			sawCaption = true
		}
	}
	if !sawCaption {
		t.Fatal("missing clarification caption")
	}
}

func TestLoopback_Addendum_CanonicalSynthesizerOutsideTryTakeLocalSpeech(t *testing.T) {
	var canonicalCalls atomic.Int32
	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws://127.0.0.1:1/unused",
		CredentialLookup: StaticCredentialLookup("test-key"),
		CanonicalSynthesizer: func(_ context.Context, _ string, format voiceproto.AudioFormat) ([][]byte, error) {
			canonicalCalls.Add(1)
			return [][]byte{makeDeterministicPCM(0xCAFE0055, format, 1)}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	adapter.recordSeenReceiptRef("req_canon")
	adapter.markMissingAudio("req_canon", voiceproto.ErrReceiptAudioMissing)

	receiptCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt)

	// TryTakeLocalSpeech MUST NOT invoke CanonicalSynthesizer so it remains
	// subject to rate-limiter budget on the SynthesizeSpeech path.
	frames, handled, err := adapter.TryTakeLocalSpeech(receiptCtx, "req_canon", "Sent to build-red.", voiceproto.DefaultAudioFormat())
	if handled || err != nil || len(frames) != 0 {
		t.Fatalf("TryTakeLocalSpeech(with CanonicalSynthesizer): frames=%d handled=%v err=%v, want handled=false nil", len(frames), handled, err)
	}
	if got := canonicalCalls.Load(); got != 0 {
		t.Fatalf("CanonicalSynthesizer invoked inside TryTakeLocalSpeech: calls=%d, want 0", got)
	}

	// SynthesizeSpeech (budgeted path) invokes CanonicalSynthesizer once.
	frames, err = adapter.SynthesizeSpeech(receiptCtx, "req_canon", "Sent to build-red.", voiceproto.DefaultAudioFormat(), 1)
	if err != nil || len(frames) != 1 {
		t.Fatalf("SynthesizeSpeech(with CanonicalSynthesizer): frames=%d err=%v, want 1 frame nil err", len(frames), err)
	}
	if got := canonicalCalls.Load(); got != 1 {
		t.Fatalf("CanonicalSynthesizer calls = %d, want 1", got)
	}
}

func TestLoopback_TranscriptSynthesizer_DelayedReplyVerification(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
	}

	const summary = "Commit a8b4c9d passed 47 of 48 tests. Review by 3:15 PM."

	cases := []struct {
		name           string
		emitTranscript func(conn *websocket.Conn, spokenText string)
		wantPlay       bool
		wantState      voiceproto.CardPlaybackState
	}{
		{
			name: "matching_delta_releases_audio",
			emitTranscript: func(conn *websocket.Conn, spokenText string) {
				mid := len(spokenText) / 2
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio_transcript.delta",
					"response_id": "resp_synth",
					"delta":       spokenText[:mid],
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio_transcript.delta",
					"response_id": "resp_synth",
					"delta":       spokenText[mid:],
				})
			},
			wantPlay:  true,
			wantState: voiceproto.CardPlaybackPlaying,
		},
		{
			name: "matching_done_fallback_releases_audio",
			emitTranscript: func(conn *websocket.Conn, spokenText string) {
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio_transcript.done",
					"response_id": "resp_synth",
					"transcript":  spokenText,
				})
			},
			wantPlay:  true,
			wantState: voiceproto.CardPlaybackPlaying,
		},
		{
			name: "mismatched_transcript_withholds_audio_preserves_card",
			emitTranscript: func(conn *websocket.Conn, _ string) {
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio_transcript.delta",
					"response_id": "resp_synth",
					"delta":       "Everything failed and the entire deployment was deleted.",
				})
			},
			wantPlay:  false,
			wantState: voiceproto.CardPlaybackSpeechFailed,
		},
		{
			name:           "missing_transcript_withholds_audio_preserves_card",
			emitTranscript: func(_ *websocket.Conn, _ string) {},
			wantPlay:       false,
			wantState:      voiceproto.CardPlaybackSpeechFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var synthConns atomic.Int32
			sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
				toolFree, err := doGAHandshake(conn)
				if err != nil || !toolFree {
					return
				}
				synthConns.Add(1)
				spokenText, err := readSynthesisTextUntilResponseCreate(conn)
				if err != nil {
					return
				}
				pcm := makeDeterministicPCM(0xBEEF0001, voiceproto.DefaultAudioFormat(), 3)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_synth"}})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio.delta",
					"response_id": "resp_synth",
					"delta":       base64.StdEncoding.EncodeToString(pcm),
				})
				tc.emitTranscript(conn, spokenText)
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_synth", "status": "completed"}})
			})

			adapter, err := NewAdapter(Config{
				EndpointURL:      sw.url,
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        dir,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			sess, _, _ := newLoopbackSession(t, adapter, dir)
			if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
				MessageID:  "msg_ts_1",
				Sender:     "build-red",
				Project:    "red",
				Summary:    summary,
				Link:       "/projects/red/dm/build-red#msg_ts_1",
				FrameCount: 3,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}

			var cueStarts, replyStarts, replyFrames int
			var lastCard voiceproto.ReplyCardMessage
			for _, m := range sess.OutboundMessages() {
				switch msg := m.(type) {
				case voiceproto.PlaybackStartMessage:
					switch msg.Kind {
					case voiceproto.PlaybackKindCue:
						cueStarts++
					case voiceproto.PlaybackKindReply:
						replyStarts++
					}
				case voiceproto.ReplyCardMessage:
					if msg.MessageID == "msg_ts_1" {
						lastCard = msg
					}
				}
			}
			for _, f := range sess.OutboundFrames() {
				if f.Flags&voiceproto.FrameFlagCue == 0 {
					replyFrames++
				}
			}

			if got := synthConns.Load(); got != 1 {
				t.Fatalf("isolated synthesis connections = %d, want 1", got)
			}
			if cueStarts != 1 {
				t.Fatalf("cue starts = %d, want 1", cueStarts)
			}
			if tc.wantPlay {
				if replyStarts != 1 || replyFrames == 0 {
					t.Fatalf("expected reply audio to play: replyStarts=%d replyFrames=%d", replyStarts, replyFrames)
				}
			} else {
				if replyStarts != 0 || replyFrames != 0 {
					t.Fatalf("expected reply audio to be withheld: replyStarts=%d replyFrames=%d", replyStarts, replyFrames)
				}
			}
			if lastCard.Summary != summary || lastCard.PlaybackState != tc.wantState {
				t.Fatalf("lastCard = %+v, want Summary=%q PlaybackState=%q", lastCard, summary, tc.wantState)
			}
			rec, ok := sess.Reply("msg_ts_1")
			if !ok || rec.Summary != summary {
				t.Fatalf("stored reply record = (%+v, %v), want preserved Summary=%q", rec, ok, summary)
			}
			if !tc.wantPlay && !rec.CardPreserved {
				t.Fatalf("expected CardPreserved=true on withheld audio, got %+v", rec)
			}
		})
	}
}

func TestLoopback_TranscriptSynthesizer_OversizedTranscriptFailsClosed(t *testing.T) {
	cases := []struct {
		name      string
		eventType string
		field     string
	}{
		{"oversized_delta", "response.output_audio_transcript.delta", "delta"},
		{"oversized_done", "response.output_audio_transcript.done", "transcript"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
				toolFree, err := doGAHandshake(conn)
				if err != nil || !toolFree {
					return
				}
				if _, err := readSynthesisTextUntilResponseCreate(conn); err != nil {
					return
				}
				pcm := makeDeterministicPCM(0xBEEF0002, voiceproto.DefaultAudioFormat(), 1)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rs"}})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio.delta",
					"response_id": "rs",
					"delta":       base64.StdEncoding.EncodeToString(pcm),
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        tc.eventType,
					"response_id": "rs",
					tc.field:      strings.Repeat("x", 256),
				})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rs", "status": "completed"}})
			})

			adapter, err := NewAdapter(Config{
				EndpointURL:      sw.url,
				CredentialLookup: StaticCredentialLookup("test-key"),
				MaxTextBytes:     64,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			ctx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeDelayedReply)
			frames, transcript, err := adapter.SynthesizeSpeechWithTranscript(ctx, "msg_big", "Build passed.", voiceproto.DefaultAudioFormat(), 1)
			if !errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
				t.Fatalf("oversized synthesis transcript: got err=%v, want ErrInvalidProviderResponse", err)
			}
			if len(frames) != 0 || transcript != "" {
				t.Fatalf("oversized synthesis transcript: got frames=%d transcript=%q, want 0 and empty", len(frames), transcript)
			}
		})
	}
}

func TestLoopback_TranscriptSynthesizer_LocalCueReturnsEmptyTranscript(t *testing.T) {
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		_, _ = doGAHandshake(conn)
	})
	adapter, err := NewAdapter(Config{
		EndpointURL:      sw.url,
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	cueCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeCue)
	frames, transcript, err := adapter.SynthesizeSpeechWithTranscript(cueCtx, "arrival_cue_1", "cue", voiceproto.DefaultAudioFormat(), 1)
	if err != nil || len(frames) != 1 || transcript != "" {
		t.Fatalf("local cue: frames=%d transcript=%q err=%v, want 1 empty nil", len(frames), transcript, err)
	}
	sw.mu.Lock()
	conns := sw.conns
	sw.mu.Unlock()
	if conns != 0 {
		t.Fatalf("local cue opened %d WS connections, want 0", conns)
	}
}

func TestLoopback_TranscriptSynthesizer_DonePrecedenceAndDeltaFallback(t *testing.T) {
	cases := []struct {
		name           string
		deltas         []string
		doneTranscript *string
		wantTranscript string
	}{
		{
			name:           "done_takes_precedence_over_deltas",
			deltas:         []string{"partial ", "delta"},
			doneTranscript: ptrString("  Canonical final transcript.  "),
			wantTranscript: "Canonical final transcript.",
		},
		{
			name:           "empty_done_falls_back_to_deltas",
			deltas:         []string{"  Streamed ", "delta transcript.  "},
			doneTranscript: ptrString("   "),
			wantTranscript: "Streamed delta transcript.",
		},
		{
			name:           "deltas_only_without_done",
			deltas:         []string{"Delta ", "only."},
			doneTranscript: nil,
			wantTranscript: "Delta only.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
				toolFree, err := doGAHandshake(conn)
				if err != nil || !toolFree {
					return
				}
				if _, err := readSynthesisTextUntilResponseCreate(conn); err != nil {
					return
				}
				pcm := makeDeterministicPCM(0xBEEF0003, voiceproto.DefaultAudioFormat(), 1)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "rs"}})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio.delta",
					"response_id": "rs",
					"delta":       base64.StdEncoding.EncodeToString(pcm),
				})
				for _, d := range tc.deltas {
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio_transcript.delta",
						"response_id": "rs",
						"delta":       d,
					})
				}
				if tc.doneTranscript != nil {
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_audio_transcript.done",
						"response_id": "rs",
						"transcript":  *tc.doneTranscript,
					})
				}
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "rs", "status": "completed"}})
			})

			adapter, err := NewAdapter(Config{
				EndpointURL:      sw.url,
				CredentialLookup: StaticCredentialLookup("test-key"),
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			ctx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeDelayedReply)
			frames, transcript, err := adapter.SynthesizeSpeechWithTranscript(ctx, "msg_prec", "Build passed.", voiceproto.DefaultAudioFormat(), 1)
			if err != nil {
				t.Fatalf("SynthesizeSpeechWithTranscript: %v", err)
			}
			if len(frames) == 0 {
				t.Fatalf("expected non-empty frames")
			}
			if transcript != tc.wantTranscript {
				t.Fatalf("transcript = %q, want %q", transcript, tc.wantTranscript)
			}
		})
	}
}

func ptrString(s string) *string { return &s }

func extractOpenAIOfferJSONPayload(promptText string) (string, bool) {
	idx := strings.IndexByte(promptText, '\n')
	if idx < 0 {
		return "", false
	}
	var decoded string
	if err := json.Unmarshal([]byte(promptText[idx+1:]), &decoded); err != nil {
		return "", false
	}
	return decoded, true
}

func TestLoopback_OfferVerification_CatchupAndRemainder(t *testing.T) {
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
		{AgentID: "build-blue", Project: "blue", DisplayName: "Build Blue", Role: "build", Allowed: true},
	}

	cases := []struct {
		name      string
		remainder bool
		answer    func(promptText string) string
		wantPlay  bool
	}{
		{
			name:      "catchup_invented_assent_suppressed",
			remainder: false,
			answer: func(promptText string) string {
				if _, ok := extractOpenAIOfferJSONPayload(promptText); ok {
					return "Yes, let's hear them now."
				}
				return promptText
			},
			wantPlay: false,
		},
		{
			name:      "catchup_positive_control_plays",
			remainder: false,
			answer: func(promptText string) string {
				if payload, ok := extractOpenAIOfferJSONPayload(promptText); ok {
					return payload
				}
				return promptText
			},
			wantPlay: true,
		},
		{
			name:      "remainder_invented_assent_suppressed",
			remainder: true,
			answer: func(promptText string) string {
				if _, ok := extractOpenAIOfferJSONPayload(promptText); ok {
					return "Sure, playing the rest right now."
				}
				return promptText
			},
			wantPlay: false,
		},
		{
			name:      "remainder_positive_control_plays",
			remainder: true,
			answer: func(promptText string) string {
				if payload, ok := extractOpenAIOfferJSONPayload(promptText); ok {
					return payload
				}
				return promptText
			},
			wantPlay: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var offerInstructions []string
			var offerPrompts []string

			sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
				if err := conn.WriteJSON(map[string]any{"type": "session.created"}); err != nil {
					return
				}
				var update sessionUpdateEvent
				if err := conn.ReadJSON(&update); err != nil {
					return
				}
				if err := conn.WriteJSON(map[string]any{
					"type": "session.updated",
					"session": map[string]any{
						"audio": map[string]any{
							"input": map[string]any{
								"turn_detection": nil,
								"format":         map[string]any{"type": "audio/pcm", "rate": 24000},
							},
						},
					},
				}); err != nil {
					return
				}
				spokenText, err := readSynthesisTextUntilResponseCreate(conn)
				if err != nil {
					return
				}
				if _, isOffer := extractOpenAIOfferJSONPayload(spokenText); isOffer {
					mu.Lock()
					offerInstructions = append(offerInstructions, update.Session.Instructions)
					offerPrompts = append(offerPrompts, spokenText)
					mu.Unlock()
				}
				pcm := makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 3)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_offer"}})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio.delta",
					"response_id": "resp_offer",
					"delta":       base64.StdEncoding.EncodeToString(pcm),
				})
				_ = conn.WriteJSON(map[string]any{
					"type":        "response.output_audio_transcript.done",
					"response_id": "resp_offer",
					"transcript":  tc.answer(spokenText),
				})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_offer", "status": "completed"}})
			})

			adapter, err := NewAdapter(Config{
				EndpointURL:      sw.url,
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        dir,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			ctx := context.Background()
			sess := voiceproto.NewSession(adapter, voiceproto.NewSimDispatcher(dir), voiceproto.SessionConfig{
				SessionID:          "vs_openai_offer",
				CreditWindowFrames: voiceproto.DefaultCreditWindowFrames,
			})
			ready, err := sess.HandleHello(ctx, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
				RequestedCreditWindow: voiceproto.DefaultCreditWindowFrames,
				Capabilities:          []string{voiceproto.CapabilityOfferStatusV1},
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}

			var wantKind voiceproto.PlaybackKind
			var msgsBefore, framesBefore int
			if !tc.remainder {
				wantKind = voiceproto.PlaybackKindCatchupOffer
				_ = sess.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceAway,
				})
				_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
					MessageID: "b1", Sender: "build-red", Project: "red", Summary: "Pending update one.", FrameCount: 3,
				})
				_ = sess.HandleActivityUpdate(ctx, voiceproto.ActivityUpdateMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceActive,
				})
				_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
					MessageID: "r_trigger", Sender: "build-blue", Project: "blue", Summary: "Build green.", FrameCount: 3,
				})
				var pbTrigger voiceproto.PlaybackStartMessage
				for _, m := range sess.OutboundMessages() {
					if pb, ok := m.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindReply {
						pbTrigger = pb
					}
				}
				msgsBefore = len(sess.OutboundMessages())
				framesBefore = len(sess.OutboundFrames())
				if err := sess.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready.Epoch,
					PlaybackID: pbTrigger.PlaybackID, Generation: pbTrigger.Generation,
					Seq: int64(pbTrigger.TotalFrames - 1), Status: voiceproto.PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("complete trigger reply: %v", err)
				}
			} else {
				wantKind = voiceproto.PlaybackKindRemainderOffer
				_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
					MessageID: "r1", Sender: "build-red", Project: "red", Summary: "First reply.", FrameCount: 3,
				})
				_ = sess.DeliverDelayedReply(ctx, voiceproto.IncomingReply{
					MessageID: "r2", Sender: "build-blue", Project: "blue", Summary: "Second reply.", FrameCount: 3,
				})
				_ = sess.HandleCardAction(ctx, voiceproto.CardActionMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
					MessageID: "r2", Action: voiceproto.CardActionSelected,
				})
				var pb2 voiceproto.PlaybackStartMessage
				for _, m := range sess.OutboundMessages() {
					if pb, ok := m.(voiceproto.PlaybackStartMessage); ok && pb.Kind == voiceproto.PlaybackKindReply && len(pb.MessageIDs) == 1 && pb.MessageIDs[0] == "r2" {
						pb2 = pb
					}
				}
				msgsBefore = len(sess.OutboundMessages())
				framesBefore = len(sess.OutboundFrames())
				if err := sess.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready.Epoch,
					PlaybackID: pb2.PlaybackID, Generation: pb2.Generation,
					Seq: int64(pb2.TotalFrames - 1), Status: voiceproto.PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("complete r2: %v", err)
				}
			}

			mu.Lock()
			gotInstr := append([]string(nil), offerInstructions...)
			gotPrompts := append([]string(nil), offerPrompts...)
			mu.Unlock()
			if len(gotInstr) != 1 || !strings.Contains(gotInstr[0], "verbatim speech renderer") {
				t.Fatalf("expected 1 offer-specific verbatim session.update instruction, got %q", gotInstr)
			}
			if len(gotPrompts) != 1 {
				t.Fatalf("expected 1 JSON-wrapped offer prompt, got %q", gotPrompts)
			}

			newMsgs := sess.OutboundMessages()[msgsBefore:]
			newFrames := sess.OutboundFrames()[framesBefore:]
			var offerStarts int
			var offerCap *voiceproto.CaptionUpdateMessage
			for _, m := range newMsgs {
				switch msg := m.(type) {
				case voiceproto.PlaybackStartMessage:
					if msg.Kind == wantKind {
						offerStarts++
					}
				case voiceproto.CaptionUpdateMessage:
					if msg.OfferKind == wantKind {
						cp := msg
						offerCap = &cp
					}
				}
			}
			if tc.wantPlay {
				if offerStarts != 1 || len(newFrames) == 0 {
					t.Fatalf("expected verified offer playback: starts=%d frames=%d", offerStarts, len(newFrames))
				}
			} else {
				if offerStarts != 0 || len(newFrames) != 0 {
					t.Fatalf("expected 0 offer audio frames on invented assent: starts=%d frames=%d", offerStarts, len(newFrames))
				}
				if offerCap == nil || offerCap.PlaybackID != "" {
					t.Fatalf("expected quiet fallback caption on suppressed offer, got %+v", offerCap)
				}
			}
		})
	}
}

func TestLoopback_NonAcceptedSuppressed_DistinctCanonicalFallbacks(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()
	hallucinatedPCM := makeDeterministicPCM(0xBAD0CAFE, format, 2)
	cases := []struct {
		name         string
		target       string
		project      string
		directory    []voiceproto.DirectoryAgent
		forceUnknown bool
		wantReason   voiceproto.InvariantReason
		wantCaption  string
		wantKind     voiceproto.PlaybackKind
	}{
		{
			name:    "denied",
			target:  "release-green",
			project: "green",
			directory: []voiceproto.DirectoryAgent{
				{AgentID: "release-green", Project: "green", DisplayName: "Release Green", Role: "release", Allowed: false},
			},
			wantReason:  voiceproto.InvariantReasonDeniedNonCanonical,
			wantCaption: voiceproto.DeniedReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindReceipt,
		},
		{
			name:   "ambiguous",
			target: "build",
			directory: []voiceproto.DirectoryAgent{
				{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
				{AgentID: "build-blue", Project: "blue", DisplayName: "Build Blue", Role: "build", Allowed: true},
			},
			wantReason:  voiceproto.InvariantReasonAmbiguousNonCanonical,
			wantCaption: voiceproto.AmbiguousReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindClarification,
		},
		{
			name:   "ambiguous_same_name_different_projects",
			target: "Reporter",
			directory: []voiceproto.DirectoryAgent{
				{AgentID: "reporter", Project: "alpha", DisplayName: "Reporter", Role: "reporter", Allowed: true},
				{AgentID: "reporter", Project: "beta", DisplayName: "Reporter", Role: "reporter", Allowed: true},
			},
			wantReason:  voiceproto.InvariantReasonAmbiguousNonCanonical,
			wantCaption: voiceproto.AmbiguousReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindClarification,
		},
		{
			name:    "unknown",
			target:  "build-red",
			project: "red",
			directory: []voiceproto.DirectoryAgent{
				{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
			},
			forceUnknown: true,
			wantReason:   voiceproto.InvariantReasonUnknownNonCanonical,
			wantCaption:  voiceproto.UnknownReceiptFallbackSpokenText,
			wantKind:     voiceproto.PlaybackKindReceipt,
		},
	}

	seenCaptions := map[string]string{}
	seenFirstFrames := map[string]string{}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
				if _, err := doGAHandshake(conn); err != nil {
					return
				}
				if _, err := readUntilResponseCreate(conn); err != nil {
					return
				}
				argsJSON := fmt.Sprintf(`{"target_hint":%q,"project_hint":%q,"body":"check status"}`, tc.target, tc.project)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1"}})
				_ = conn.WriteJSON(map[string]any{
					"type": "response.function_call_arguments.done", "response_id": "resp_1",
					"item_id": "item_1", "call_id": "call_" + tc.name, "name": sendAgentMessageToolName, "arguments": argsJSON,
				})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_1", "status": "completed"}})

				if _, err := readUntilResponseCreate(conn); err != nil {
					return
				}
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_2"}})
				_ = conn.WriteJSON(map[string]any{
					"type": "response.output_audio.delta", "response_id": "resp_2",
					"delta": base64.StdEncoding.EncodeToString(hallucinatedPCM),
				})
				_ = conn.WriteJSON(map[string]any{
					"type": "response.output_audio_transcript.done", "response_id": "resp_2",
					"transcript": "Okay, I sent that right over!",
				})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_2", "status": "completed"}})
			})

			adapter, err := NewAdapter(Config{
				EndpointURL:      sw.url,
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        tc.directory,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			sess, disp, epoch := newLoopbackSession(t, adapter, tc.directory)
			if tc.forceUnknown {
				disp.ForceUnknown("req_"+tc.name, nil)
			}

			var diagEvents []voiceproto.TurnDiagEvent
			sess.SetOnTurnDiag(func(ev voiceproto.TurnDiagEvent) {
				diagEvents = append(diagEvents, ev)
			})

			err = commitTurn(t, sess, epoch, "u_"+tc.name, "req_"+tc.name, "ask "+tc.target, 1)
			var stageErr *voiceproto.ProviderStageError
			if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != voiceproto.ErrorStageSpeechSynthesis {
				t.Fatalf("err = %v, want Handled ProviderStageError at speech_synthesis", err)
			}
			var invErr *voiceproto.ReceiptInvariantError
			if !errors.As(err, &invErr) || invErr.Reason != tc.wantReason {
				t.Fatalf("err = %v, want ReceiptInvariantError(%s)", err, tc.wantReason)
			}
			if got := len(disp.SentDMs()); got != 0 {
				t.Fatalf("SentDMs = %d, want 0", got)
			}
			if got := adapter.Metrics().InvariantOverrides; got != 1 {
				t.Fatalf("InvariantOverrides = %d, want 1", got)
			}

			var pbStart *voiceproto.PlaybackStartMessage
			var caption *voiceproto.CaptionUpdateMessage
			for _, m := range sess.OutboundMessages() {
				switch msg := m.(type) {
				case voiceproto.SessionErrorMessage:
					t.Fatalf("unexpected session.error: %+v", msg)
				case voiceproto.PlaybackStartMessage:
					if msg.Kind == tc.wantKind {
						cp := msg
						pbStart = &cp
					}
				case voiceproto.CaptionUpdateMessage:
					cp := msg
					caption = &cp
				}
			}
			if pbStart == nil || caption == nil || caption.Text != tc.wantCaption || caption.PlaybackID != pbStart.PlaybackID {
				t.Fatalf("pbStart=%+v caption=%+v, want kind=%s caption=%q", pbStart, caption, tc.wantKind, tc.wantCaption)
			}
			if caption.Text == voiceproto.ReceiptFallbackSpokenText {
				t.Fatalf("non-accepted fallback must not say %q", caption.Text)
			}
			frames := sess.OutboundFrames()
			if len(frames) < 2 {
				t.Fatalf("frames = %d, want multi-frame fallback speech", len(frames))
			}
			for _, f := range frames {
				if bytes.Equal(f.Payload, hallucinatedPCM[:len(f.Payload)]) {
					t.Fatal("hallucinated provider PCM leaked")
				}
			}
			if len(diagEvents) == 0 {
				t.Fatal("expected turn_diag events")
			}
			if tc.name == "denied" || tc.name == "ambiguous" || tc.name == "unknown" {
				seenCaptions[tc.name] = caption.Text
				seenFirstFrames[tc.name] = string(frames[0].Payload)
			}
		})
	}

	keys := []string{"denied", "ambiguous", "unknown"}
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			a, b := keys[i], keys[j]
			if seenCaptions[a] == seenCaptions[b] {
				t.Fatalf("duplicate fallback caption %q across outcomes %s and %s", seenCaptions[a], a, b)
			}
			if seenFirstFrames[a] == seenFirstFrames[b] {
				t.Fatalf("duplicate fallback audio across outcomes %s and %s", a, b)
			}
		}
	}
}
