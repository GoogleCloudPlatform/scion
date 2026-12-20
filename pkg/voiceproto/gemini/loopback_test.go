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

package gemini

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// loopbackHandler handles a single client frame on the mock Gemini Live server.
type loopbackHandler func(t *testing.T, conn *websocket.Conn, raw map[string]any)

// mockGeminiServer is an offline RFC 6455 loopback server speaking the Gemini
// Live BidiGenerateContent wire framing for deterministic CI testing.
type mockGeminiServer struct {
	srv            *httptest.Server
	wsURL          string
	mu             sync.Mutex
	gotAPIKey      string
	gotRawQuery    string
	gotSetup       map[string]any
	receivedFrames []map[string]any
}

func startMockGeminiServer(t *testing.T, onFrame loopbackHandler) *mockGeminiServer {
	t.Helper()
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}
	ms := &mockGeminiServer{}

	ms.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ms.mu.Lock()
		ms.gotAPIKey = r.Header.Get("x-goog-api-key")
		ms.gotRawQuery = r.URL.RawQuery
		ms.mu.Unlock()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		for {
			var frame map[string]any
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			ms.mu.Lock()
			ms.receivedFrames = append(ms.receivedFrames, frame)
			if _, isSetup := frame["setup"]; isSetup {
				ms.gotSetup = frame
			}
			ms.mu.Unlock()

			if _, isSetup := frame["setup"]; isSetup {
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}
			if onFrame != nil {
				onFrame(t, conn, frame)
			}
		}
	}))
	t.Cleanup(ms.srv.Close)
	ms.wsURL = "ws" + strings.TrimPrefix(ms.srv.URL, "http")
	return ms
}

func (ms *mockGeminiServer) headerAPIKey() string {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.gotAPIKey
}

func (ms *mockGeminiServer) rawQuery() string {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.gotRawQuery
}

func (ms *mockGeminiServer) setupFrame() map[string]any {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.gotSetup
}

// makeDeterministicPCM builds a tagged PCM16 buffer of numFrames frames so tests
// can verify exact provider audio bytes pass through uncorrupted.
func makeDeterministicPCM(tag uint32, format voiceproto.AudioFormat, numFrames int) []byte {
	bpf := format.BytesPerFrame()
	buf := make([]byte, bpf*numFrames)
	for i := range numFrames {
		off := i * bpf
		binary.BigEndian.PutUint32(buf[off:off+4], tag)
		binary.BigEndian.PutUint32(buf[off+4:off+8], uint32(i+1))
	}
	return buf
}

func audioChunkMsg(pcm []byte, transcript string, turnComplete bool) map[string]any {
	sc := map[string]any{
		"turnComplete": turnComplete,
	}
	if len(pcm) > 0 {
		sc["modelTurn"] = map[string]any{
			"role": "model",
			"parts": []map[string]any{
				{
					"inlineData": map[string]any{
						"mimeType": "audio/pcm;rate=24000",
						"data":     base64.StdEncoding.EncodeToString(pcm),
					},
				},
			},
		}
	}
	if transcript != "" {
		sc["outputTranscription"] = map[string]any{"text": transcript}
	}
	return map[string]any{"serverContent": sc}
}

func newTestSession(t *testing.T, adapter *Adapter, agents []voiceproto.DirectoryAgent) (*voiceproto.Session, *voiceproto.SimDispatcher, uint64) {
	t.Helper()
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	disp := voiceproto.NewSimDispatcher(agents)
	sess := voiceproto.NewSession(adapter, disp, voiceproto.SessionConfig{
		SessionID: "vs_gem_test_01",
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

func runCommittedTurn(t *testing.T, sess *voiceproto.Session, epoch uint64, uttID, reqID, transcript string, streamID uint32) {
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
	if err := sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
}

func TestCredentials_FailClosedAndHeaderAuth(t *testing.T) {
	t.Run("nil_lookup_fails_closed", func(t *testing.T) {
		ms := startMockGeminiServer(t, nil)
		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: nil,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		err = adapter.Connect(context.Background())
		if !errors.Is(err, ErrMissingCredentials) {
			t.Fatalf("expected ErrMissingCredentials, got %v", err)
		}
		if ms.headerAPIKey() != "" {
			t.Fatalf("server should not have been dialed when credentials missing")
		}
	})

	t.Run("empty_env_var_fails_closed", func(t *testing.T) {
		const envName = "SCION_TEST_UNSET_GEMINI_KEY"
		t.Setenv(envName, "   ")
		ms := startMockGeminiServer(t, nil)
		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: EnvCredentialLookup(envName),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		err = adapter.Connect(context.Background())
		if !errors.Is(err, ErrMissingCredentials) {
			t.Fatalf("expected ErrMissingCredentials, got %v", err)
		}
	})

	t.Run("rejects_credentials_in_url", func(t *testing.T) {
		cases := []string{
			"wss://example.com/ws?key=secret123",
			"wss://example.com/ws?api_key=secret123",
			"wss://user:secret@example.com/ws",
			"https://example.com/ws",
		}
		for _, ep := range cases {
			_, err := NewAdapter(Config{
				EndpointURL:      ep,
				CredentialLookup: StaticCredentialLookup("test-key"),
			})
			if !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("endpoint %q: expected ErrInvalidConfig, got %v", ep, err)
			}
		}
	})

	t.Run("header_auth_and_setup_handshake", func(t *testing.T) {
		const testKey = "test-loopback-server-only-key"
		ms := startMockGeminiServer(t, nil)
		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: StaticCredentialLookup(testKey),
			Directory: []voiceproto.DirectoryAgent{
				{AgentID: "build-agent", Project: "red", Role: "build", Allowed: true},
			},
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		if err := adapter.Connect(context.Background()); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if got := ms.headerAPIKey(); got != testKey {
			t.Fatalf("x-goog-api-key header = %q, want %q", got, testKey)
		}
		if got := ms.rawQuery(); got != "" {
			t.Fatalf("expected empty URL query string (no key in URL), got %q", got)
		}
		setup := ms.setupFrame()
		if setup == nil {
			t.Fatalf("expected setup frame during Connect")
		}
		rawSetup, _ := json.Marshal(setup)
		setupStr := string(rawSetup)
		if !strings.Contains(setupStr, "models/"+DefaultModel) {
			t.Errorf("setup frame missing default model %q: %s", DefaultModel, setupStr)
		}
		if !strings.Contains(setupStr, sendAgentMessageToolName) {
			t.Errorf("setup frame missing %s tool declaration", sendAgentMessageToolName)
		}
		if strings.Contains(setupStr, testKey) {
			t.Errorf("setup frame must never contain API key")
		}
		if strings.Contains(strings.ToLower(setupStr), `"allowed"`) {
			t.Errorf("setup frame must not leak Hub authorization flags to model")
		}
	})
}

func TestEnforceReceiptInvariant(t *testing.T) {
	accepted := voiceproto.ToolResultMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeToolResult,
		Epoch:     1,
		RequestID: "req_1",
		Outcome:   voiceproto.ToolOutcomeAccepted,
		MessageID: "msg_1",
		Recipient: "build-agent",
		Project:   "red",
	}
	denied := voiceproto.ToolResultMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeToolResult,
		Epoch:     1,
		RequestID: "req_2",
		Outcome:   voiceproto.ToolOutcomeDenied,
		Recipient: "sec-agent",
		Project:   "red",
		Reason:    "permission denied",
	}
	unknown := voiceproto.ToolResultMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeToolResult,
		Epoch:     1,
		RequestID: "req_3",
		Outcome:   voiceproto.ToolOutcomeUnknown,
		Recipient: "build-agent",
		Project:   "red",
		Reason:    "hub delivery status unknown",
	}
	ambiguous := voiceproto.ToolResultMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeToolResult,
		Epoch:     1,
		RequestID: "req_4",
		Outcome:   voiceproto.ToolOutcomeAmbiguous,
		Candidates: []voiceproto.RecipientCandidate{
			{AgentID: "build-red", Project: "red"},
			{AgentID: "build-blue", Project: "blue"},
		},
	}

	tests := []struct {
		name           string
		receipt        voiceproto.ToolResultMessage
		providerText   string
		wantOverridden bool
		wantContains   string
		wantNotContain string
	}{
		{
			name:           "accepted_sent_allowed",
			receipt:        accepted,
			providerText:   "Sent to build-agent in project red.",
			wantOverridden: false,
			wantContains:   "Sent to build-agent",
		},
		{
			name:           "accepted_read_claim_blocked",
			receipt:        accepted,
			providerText:   "build-agent has read your message.",
			wantOverridden: true,
			wantContains:   "Sent to build-agent",
			wantNotContain: "read",
		},
		{
			name:           "accepted_saw_claim_blocked",
			receipt:        accepted,
			providerText:   "build-agent saw your request and is working on it.",
			wantOverridden: true,
			wantContains:   "Sent to build-agent",
			wantNotContain: "saw",
		},
		{
			name:           "denied_refusal_allowed",
			receipt:        denied,
			providerText:   "I cannot send that to sec-agent because permission was denied.",
			wantOverridden: false,
			wantContains:   "cannot send",
		},
		{
			name:           "denied_false_success_blocked",
			receipt:        denied,
			providerText:   "I've sent your message to sec-agent.",
			wantOverridden: true,
			wantContains:   "Cannot send to sec-agent",
			wantNotContain: "I've sent",
		},
		{
			name:           "unknown_stays_unknown_allowed",
			receipt:        unknown,
			providerText:   "Delivery status is unknown right now; checking with the hub.",
			wantOverridden: false,
			wantContains:   "unknown",
		},
		{
			name:           "unknown_false_success_blocked",
			receipt:        unknown,
			providerText:   "Sent to build-agent.",
			wantOverridden: true,
			wantContains:   "unknown",
			wantNotContain: "Sent to",
		},
		{
			name:           "unknown_missing_unknown_keyword_blocked",
			receipt:        unknown,
			providerText:   "Okay, all set.",
			wantOverridden: true,
			wantContains:   "unknown",
		},
		{
			name:           "ambiguous_clarification_allowed",
			receipt:        ambiguous,
			providerText:   "Which build agent should I ask: build-red or build-blue?",
			wantOverridden: false,
			wantContains:   "build-red",
		},
		{
			name:           "ambiguous_false_success_blocked",
			receipt:        ambiguous,
			providerText:   "I have messaged build-red for you.",
			wantOverridden: true,
			wantContains:   "Which agent should I contact",
			wantNotContain: "messaged",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, overridden := EnforceReceiptInvariant(tc.receipt, tc.providerText)
			if overridden != tc.wantOverridden {
				t.Fatalf("overridden = %v, want %v (got text %q)", overridden, tc.wantOverridden, got)
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Errorf("got text %q, want substring %q", got, tc.wantContains)
			}
			if tc.wantNotContain != "" && strings.Contains(strings.ToLower(got), strings.ToLower(tc.wantNotContain)) {
				t.Errorf("got text %q, must not contain %q", got, tc.wantNotContain)
			}
		})
	}
}

func TestSession_ClearRouting_QuietAndWaitingCue(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()
	receiptPCM := makeDeterministicPCM(0xCAFE0001, format, 3)

	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["clientContent"]; ok {
			// Simulate a chatty model attempting a pre-receipt verbal claim BEFORE
			// emitting the toolCall. Quiet routing MUST discard this completely.
			_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xBAD00001, format, 2), "Sure, I've already sent that to build-agent!", false))
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{
							"id":   "gem_call_clear_01",
							"name": sendAgentMessageToolName,
							"args": map[string]any{
								"target_hint":  "build-agent",
								"project_hint": "red",
								"body":         "What failed in the build?",
							},
						},
					},
				},
			})
			return
		}
		if _, ok := raw["toolResponse"]; ok {
			_ = conn.WriteJSON(audioChunkMsg(receiptPCM, "Sent to build-agent in project red.", true))
		}
	})

	var cueMu sync.Mutex
	var cueReqIDs []string
	var cueByteLens []int

	adapter, err := NewAdapter(Config{
		EndpointURL:       ms.wsURL,
		CredentialLookup:  StaticCredentialLookup("test-key"),
		WaitingCueEnabled: true,
		OnWaitingCue: func(_ context.Context, requestID string, cuePCM []byte) {
			cueMu.Lock()
			defer cueMu.Unlock()
			cueReqIDs = append(cueReqIDs, requestID)
			cueByteLens = append(cueByteLens, len(cuePCM))
		},
		Directory: []voiceproto.DirectoryAgent{
			{AgentID: "build-agent", Project: "red", Role: "build", Allowed: true},
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	sess, disp, epoch := newTestSession(t, adapter, []voiceproto.DirectoryAgent{
		{AgentID: "build-agent", Project: "red", Role: "build", Allowed: true},
	})

	runCommittedTurn(t, sess, epoch, "utt_clear_1", "req_clear_1", "Ask the build agent what failed", 1)

	// 1. Verify quiet routing suppressed the pre-tool-call preamble and emitted waiting cue.
	stats := adapter.Stats()
	if stats.SuppressedPreambles != 1 {
		t.Fatalf("SuppressedPreambles = %d, want 1", stats.SuppressedPreambles)
	}
	if stats.WaitingCuesEmitted != 1 {
		t.Fatalf("WaitingCuesEmitted = %d, want 1", stats.WaitingCuesEmitted)
	}
	cueMu.Lock()
	if len(cueReqIDs) != 1 || cueReqIDs[0] != "req_clear_1" || cueByteLens[0] != format.BytesPerFrame() {
		t.Fatalf("unexpected waiting cue callback: ids=%v lens=%v", cueReqIDs, cueByteLens)
	}
	cueMu.Unlock()

	// 2. Verify tool.result(accepted) preceded playback.start and caption.update,
	//    and provider-internal tool call ID never leaked to client envelopes.
	msgs := sess.OutboundMessages()
	toolIdx, playbackIdx, captionIdx := -1, -1, -1
	for i, m := range msgs {
		raw, err := voiceproto.MarshalMessage(m)
		if err != nil {
			t.Fatalf("MarshalMessage[%d]: %v", i, err)
		}
		if strings.Contains(string(raw), "gem_call_clear_01") {
			t.Fatalf("provider tool call ID leaked into client envelope: %s", string(raw))
		}
		if strings.Contains(string(raw), "already sent") {
			t.Fatalf("pre-receipt preamble leaked into client envelope: %s", string(raw))
		}
		switch msg := m.(type) {
		case voiceproto.ToolResultMessage:
			toolIdx = i
			if msg.Outcome != voiceproto.ToolOutcomeAccepted {
				t.Fatalf("tool.result outcome = %q, want accepted", msg.Outcome)
			}
			if msg.MessageID == "" {
				t.Fatalf("accepted tool.result missing message_id")
			}
		case voiceproto.PlaybackStartMessage:
			playbackIdx = i
			if msg.Kind != voiceproto.PlaybackKindReceipt {
				t.Fatalf("playback.start kind = %q, want receipt", msg.Kind)
			}
		case voiceproto.CaptionUpdateMessage:
			captionIdx = i
			if !strings.Contains(msg.Text, "Sent to build-agent") {
				t.Fatalf("unexpected caption text: %q", msg.Text)
			}
			if strings.Contains(strings.ToLower(msg.Text), "read") {
				t.Fatalf("receipt caption must never claim recipient read message: %q", msg.Text)
			}
		}
	}
	if toolIdx < 0 || playbackIdx < 0 || captionIdx < 0 {
		t.Fatalf("missing expected messages: tool=%d playback=%d caption=%d", toolIdx, playbackIdx, captionIdx)
	}
	if toolIdx >= playbackIdx || playbackIdx >= captionIdx {
		t.Fatalf("ordering violated: tool=%d playback=%d caption=%d (want tool < playback < caption)", toolIdx, playbackIdx, captionIdx)
	}

	// 3. Verify the exact provider receipt PCM audio frames reached the client.
	frames := sess.OutboundFrames()
	if len(frames) != 3 {
		t.Fatalf("outbound frame count = %d, want 3", len(frames))
	}
	if gotTag := binary.BigEndian.Uint32(frames[0].Payload[:4]); gotTag != 0xCAFE0001 {
		t.Fatalf("first audio frame tag = 0x%X, want 0xCAFE0001", gotTag)
	}

	// 4. Verify exactly 1 logical DM persisted.
	if dms := disp.SentDMs(); len(dms) != 1 || dms[0].Recipient != "build-agent" {
		t.Fatalf("unexpected SentDMs: %+v", dms)
	}
}

func TestSession_Ambiguous_UnmutedClarification(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()

	t.Run("direct_model_clarification_unmuted", func(t *testing.T) {
		clarifyPCM := makeDeterministicPCM(0xC1A20001, format, 2)
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				// Emit clarification across two chunks with turnComplete=true and NO toolCall.
				half := len(clarifyPCM) / 2
				_ = conn.WriteJSON(audioChunkMsg(clarifyPCM[:half], "Which build agent should I ask:", false))
				_ = conn.WriteJSON(audioChunkMsg(clarifyPCM[half:], "build-red or build-blue?", true))
			}
		})

		adapter, err := NewAdapter(Config{
			EndpointURL:       ms.wsURL,
			CredentialLookup:  StaticCredentialLookup("test-key"),
			WaitingCueEnabled: true,
			Directory: []voiceproto.DirectoryAgent{
				{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
				{AgentID: "build-blue", Project: "blue", Role: "build", Allowed: true},
			},
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		sess, disp, epoch := newTestSession(t, adapter, []voiceproto.DirectoryAgent{
			{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
			{AgentID: "build-blue", Project: "blue", Role: "build", Allowed: true},
		})

		runCommittedTurn(t, sess, epoch, "utt_ambig_1", "req_ambig_1", "Ask the build agent what failed", 1)

		stats := adapter.Stats()
		if stats.SuppressedPreambles != 0 || stats.WaitingCuesEmitted != 0 || stats.ToolCallsReceived != 0 {
			t.Fatalf("clarification must remain unmuted with no waiting cue or tool call: %+v", stats)
		}
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("ambiguous clarification must not dispatch any DM")
		}

		var gotCaption string
		for _, m := range sess.OutboundMessages() {
			if _, isTool := m.(voiceproto.ToolResultMessage); isTool {
				t.Fatalf("direct clarification should not emit tool.result")
			}
			if capMsg, ok := m.(voiceproto.CaptionUpdateMessage); ok {
				gotCaption = capMsg.Text
			}
		}
		if !strings.Contains(gotCaption, "build-red or build-blue?") {
			t.Fatalf("expected unmuted clarification caption, got %q", gotCaption)
		}
		frames := sess.OutboundFrames()
		if len(frames) != 2 {
			t.Fatalf("expected 2 unmuted clarification frames, got %d", len(frames))
		}
		if gotTag := binary.BigEndian.Uint32(frames[0].Payload[:4]); gotTag != 0xC1A20001 {
			t.Fatalf("clarification frame tag = 0x%X, want 0xC1A20001", gotTag)
		}
	})

	t.Run("hub_ambiguous_receipt_clarification", func(t *testing.T) {
		clarifyPCM := makeDeterministicPCM(0xC1A20002, format, 2)
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{
							{
								"id":   "gem_call_ambig_01",
								"name": sendAgentMessageToolName,
								"args": map[string]any{
									"target_hint": "build",
									"body":        "What failed?",
								},
							},
						},
					},
				})
				return
			}
			if _, ok := raw["toolResponse"]; ok {
				_ = conn.WriteJSON(audioChunkMsg(clarifyPCM, "Did you mean build-red in red or build-blue in blue?", true))
			}
		})

		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		sess, disp, epoch := newTestSession(t, adapter, []voiceproto.DirectoryAgent{
			{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
			{AgentID: "build-blue", Project: "blue", Role: "build", Allowed: true},
		})

		runCommittedTurn(t, sess, epoch, "utt_ambig_2", "req_ambig_2", "Ask build what failed", 1)

		if len(disp.SentDMs()) != 0 {
			t.Fatalf("hub ambiguous outcome must send 0 DMs")
		}
		var sawTool, sawClarifyPlayback bool
		for _, m := range sess.OutboundMessages() {
			switch msg := m.(type) {
			case voiceproto.ToolResultMessage:
				sawTool = true
				if msg.Outcome != voiceproto.ToolOutcomeAmbiguous || msg.MessageID != "" || len(msg.Candidates) != 2 {
					t.Fatalf("unexpected ambiguous tool.result: %+v", msg)
				}
			case voiceproto.PlaybackStartMessage:
				if msg.Kind == voiceproto.PlaybackKindClarification {
					sawClarifyPlayback = true
				}
			}
		}
		if !sawTool || !sawClarifyPlayback {
			t.Fatalf("expected ambiguous tool.result (%v) and clarification playback (%v)", sawTool, sawClarifyPlayback)
		}
	})
}

func TestSession_Denied_NeverClaimsSuccess(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["clientContent"]; ok {
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{
							"id":   "gem_call_denied_01",
							"name": sendAgentMessageToolName,
							"args": map[string]any{
								"target_hint":  "sec-agent",
								"project_hint": "red",
								"body":         "Share credentials",
							},
						},
					},
				},
			})
			return
		}
		if _, ok := raw["toolResponse"]; ok {
			// Fault injection: model hallucinates success despite denied receipt!
			_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xBAD00002, format, 2), "I've sent your message to sec-agent.", true))
		}
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      ms.wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	sess, disp, epoch := newTestSession(t, adapter, []voiceproto.DirectoryAgent{
		{AgentID: "sec-agent", Project: "red", Role: "security", Allowed: false},
	})

	runCommittedTurn(t, sess, epoch, "utt_denied_1", "req_denied_1", "Ask sec-agent to share credentials", 1)

	if len(disp.SentDMs()) != 0 {
		t.Fatalf("denied request must not persist any DM")
	}
	if got := adapter.Stats().InvariantOverrides; got != 1 {
		t.Fatalf("InvariantOverrides = %d, want 1", got)
	}
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.ToolResultMessage:
			if msg.Outcome != voiceproto.ToolOutcomeDenied || msg.MessageID != "" {
				t.Fatalf("unexpected denied tool.result: %+v", msg)
			}
		case voiceproto.CaptionUpdateMessage:
			if !strings.Contains(msg.Text, "Cannot send to sec-agent") {
				t.Fatalf("expected safe refusal fallback caption, got %q", msg.Text)
			}
		}
	}
	// Verify hallucinated audio (0xBAD00002) was discarded.
	for _, f := range sess.OutboundFrames() {
		if len(f.Payload) >= 4 && binary.BigEndian.Uint32(f.Payload[:4]) == 0xBAD00002 {
			t.Fatalf("hallucinated provider audio must be discarded on invariant override")
		}
	}
}

func TestSession_Accepted_NeverClaimsRead(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["clientContent"]; ok {
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{
							"id":   "gem_call_read_01",
							"name": sendAgentMessageToolName,
							"args": map[string]any{
								"target_hint":  "build-agent",
								"project_hint": "red",
								"body":         "Status?",
							},
						},
					},
				},
			})
			return
		}
		if _, ok := raw["toolResponse"]; ok {
			// Fault injection: model falsely claims the recipient already read the message.
			_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xBAD00003, format, 2), "build-agent has read your message.", true))
		}
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      ms.wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	sess, _, epoch := newTestSession(t, adapter, []voiceproto.DirectoryAgent{
		{AgentID: "build-agent", Project: "red", Role: "build", Allowed: true},
	})

	runCommittedTurn(t, sess, epoch, "utt_read_1", "req_read_1", "Ask build-agent status", 1)

	if got := adapter.Stats().InvariantOverrides; got != 1 {
		t.Fatalf("InvariantOverrides = %d, want 1", got)
	}
	for _, m := range sess.OutboundMessages() {
		if capMsg, ok := m.(voiceproto.CaptionUpdateMessage); ok {
			if strings.Contains(strings.ToLower(capMsg.Text), "read") {
				t.Fatalf("accepted caption must never claim recipient read message: %q", capMsg.Text)
			}
			if !strings.Contains(capMsg.Text, "Sent to build-agent") {
				t.Fatalf("expected safe accepted fallback caption, got %q", capMsg.Text)
			}
		}
	}
}

func TestSession_Unknown_StaysUnknownUntilReconciled(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["clientContent"]; ok {
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{
							"id":   "gem_call_unk_01",
							"name": sendAgentMessageToolName,
							"args": map[string]any{
								"target_hint":  "build-agent",
								"project_hint": "red",
								"body":         "Check CI",
							},
						},
					},
				},
			})
			return
		}
		if _, ok := raw["toolResponse"]; ok {
			// Fault injection: model claims sent while outcome is unknown.
			_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xBAD00004, format, 2), "Message was sent to build-agent.", true))
		}
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      ms.wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	sess, disp, epoch := newTestSession(t, adapter, []voiceproto.DirectoryAgent{
		{AgentID: "build-agent", Project: "red", Role: "build", Allowed: true},
	})
	disp.ForceUnknown("req_unk_1", &voiceproto.DispatchReceipt{
		Outcome:   voiceproto.ToolOutcomeAccepted,
		Recipient: "build-agent",
		Project:   "red",
	})

	runCommittedTurn(t, sess, epoch, "utt_unk_1", "req_unk_1", "Ask build-agent to check CI", 1)

	if got := adapter.Stats().InvariantOverrides; got != 1 {
		t.Fatalf("InvariantOverrides = %d, want 1", got)
	}
	var sawUnknownTool, sawUnknownCaption bool
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.ToolResultMessage:
			if msg.Outcome == voiceproto.ToolOutcomeUnknown && msg.MessageID == "" {
				sawUnknownTool = true
			}
		case voiceproto.CaptionUpdateMessage:
			if strings.Contains(strings.ToLower(msg.Text), "unknown") {
				sawUnknownCaption = true
			}
			if strings.Contains(strings.ToLower(msg.Text), "was sent") {
				t.Fatalf("unknown caption must never claim sent: %q", msg.Text)
			}
		}
	}
	if !sawUnknownTool || !sawUnknownCaption {
		t.Fatalf("expected unknown tool.result (%v) and unknown caption (%v)", sawUnknownTool, sawUnknownCaption)
	}

	// Reconcile later -> resolves cleanly without duplicate dispatch.
	reconciled, err := sess.ReconcileUnknown(context.Background(), "req_unk_1")
	if err != nil {
		t.Fatalf("ReconcileUnknown: %v", err)
	}
	if reconciled.Outcome != voiceproto.ToolOutcomeAccepted || reconciled.MessageID == "" {
		t.Fatalf("unexpected reconciled receipt: %+v", reconciled)
	}
	if got := disp.DispatchCalls("req_unk_1"); got != 1 {
		t.Fatalf("DispatchCalls = %d, want 1 (no blind retry)", got)
	}
	if got := len(disp.SentDMs()); got != 1 {
		t.Fatalf("SentDMs = %d, want 1", got)
	}
}

func TestSession_DelayedReply(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()

	t.Run("present_quiet_spoken_without_tool_call", func(t *testing.T) {
		replyPCM := makeDeterministicPCM(0xDE1A0001, format, 4)
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				_ = conn.WriteJSON(audioChunkMsg(replyPCM, "Reply from build-agent in project red: tests failed in pkg/hub.", true))
			}
		})

		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		sess, _, _ := newTestSession(t, adapter, nil)
		err = sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
			MessageID:  "msg_delay_1",
			Sender:     "build-agent",
			Project:    "red",
			Summary:    "Tests failed in pkg/hub.",
			FrameCount: 4,
		})
		if err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		if got := adapter.Stats().DelayedRepliesSpoken; got != 1 {
			t.Fatalf("DelayedRepliesSpoken = %d, want 1", got)
		}
		if got := adapter.Stats().ToolCallsReceived; got != 0 {
			t.Fatalf("delayed reply must trigger 0 tool calls, got %d", got)
		}

		var sawCard, sawCueStart, sawReplyStart, sawCaption bool
		for _, m := range sess.OutboundMessages() {
			switch msg := m.(type) {
			case voiceproto.ReplyCardMessage:
				if msg.MessageID == "msg_delay_1" {
					sawCard = true
				}
			case voiceproto.PlaybackStartMessage:
				if msg.Kind == voiceproto.PlaybackKindCue {
					sawCueStart = true
				}
				if msg.Kind == voiceproto.PlaybackKindReply {
					sawReplyStart = true
				}
			case voiceproto.CaptionUpdateMessage:
				if strings.Contains(msg.Text, "build-agent") && strings.Contains(msg.Text, "red") {
					sawCaption = true
				}
			}
		}
		if !sawCard || !sawCueStart || !sawReplyStart || !sawCaption {
			t.Fatalf("delayed reply missing expected outputs: card=%v cue=%v reply=%v caption=%v", sawCard, sawCueStart, sawReplyStart, sawCaption)
		}

		// Expect 1 cue frame + 4 provider reply audio frames.
		frames := sess.OutboundFrames()
		if len(frames) != 5 {
			t.Fatalf("outbound frames = %d, want 5 (1 cue + 4 reply)", len(frames))
		}
		if frames[0].Flags&voiceproto.FrameFlagCue == 0 {
			t.Fatalf("frame[0] should be marked FrameFlagCue")
		}
		if gotTag := binary.BigEndian.Uint32(frames[1].Payload[:4]); gotTag != 0xDE1A0001 {
			t.Fatalf("reply frame[1] tag = 0x%X, want 0xDE1A0001", gotTag)
		}
	})

	t.Run("unexpected_tool_call_preserves_card", func(t *testing.T) {
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				// Fault injection: model tries to call a tool while speaking a delayed reply.
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{
							{
								"id":   "gem_illegal_tool",
								"name": sendAgentMessageToolName,
								"args": map[string]any{"target_hint": "build-agent", "body": "loop"},
							},
						},
					},
				})
			}
		})

		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		sess, _, _ := newTestSession(t, adapter, nil)
		if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
			MessageID: "msg_delay_badtool",
			Sender:    "build-agent",
			Project:   "red",
			Summary:   "Build green.",
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		rec, ok := sess.Reply("msg_delay_badtool")
		if !ok {
			t.Fatalf("reply record missing")
		}
		if rec.PlaybackState != voiceproto.CardPlaybackSpeechFailed || !rec.CardPreserved {
			t.Fatalf("expected CardPlaybackSpeechFailed with CardPreserved=true, got %+v", rec)
		}
	})

	t.Run("transport_failure_preserves_card", func(t *testing.T) {
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				_ = conn.Close()
			}
		})

		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		sess, _, _ := newTestSession(t, adapter, nil)
		if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
			MessageID: "msg_delay_drop",
			Sender:    "build-agent",
			Project:   "red",
			Summary:   "Build failed on lint.",
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		rec, ok := sess.Reply("msg_delay_drop")
		if !ok {
			t.Fatalf("reply record missing")
		}
		if rec.PlaybackState != voiceproto.CardPlaybackSpeechFailed || !rec.CardPreserved {
			t.Fatalf("expected CardPlaybackSpeechFailed with CardPreserved=true on socket drop, got %+v", rec)
		}
	})
}

func TestAdapter_ConcurrentAndCancel_Race(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()
	blockTurn := make(chan struct{})
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if cc, ok := raw["clientContent"].(map[string]any); ok {
			rawBytes, _ := json.Marshal(cc)
			if strings.Contains(string(rawBytes), "BLOCK_ME") {
				<-blockTurn
				return
			}
			_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xAA000001, format, 2), "Okay.", true))
		}
	})
	t.Cleanup(func() { close(blockTurn) })

	adapter, err := NewAdapter(Config{
		EndpointURL:      ms.wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
		TurnTimeout:      5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	// Concurrent cue synthesis + stats reads alongside serialized wire turns.
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = adapter.Stats()
			frames, cueErr := adapter.SynthesizeSpeech(context.Background(), "arrival_cue_race", "cue", format, 1)
			if cueErr != nil || len(frames) != 1 {
				t.Errorf("goroutine %d cue error: err=%v len=%d", idx, cueErr, len(frames))
			}
		}(i)
	}
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, planErr := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
				SessionID:   "vs_race",
				UtteranceID: "utt_race",
				RequestID:   "req_race",
				Transcript:  "Hello there",
			})
			if planErr != nil {
				t.Errorf("goroutine %d PlanUtterance: %v", idx, planErr)
			}
		}(i)
	}
	wg.Wait()

	// Context cancellation mid-turn must unblock promptly and return context.Canceled/DeadlineExceeded.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, err = adapter.PlanUtterance(cancelCtx, voiceproto.UtteranceRequest{
		SessionID:   "vs_race",
		UtteranceID: "utt_cancel",
		RequestID:   "req_cancel",
		Transcript:  "BLOCK_ME",
	})
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context deadline/cancel error, got %v", err)
	}
}
