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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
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

// clientContentText returns the text of the first clientContent turn part, so
// a fixture can report a faithful output transcript for synthesized speech.
func clientContentText(raw map[string]any) string {
	cc, _ := raw["clientContent"].(map[string]any)
	turns, _ := cc["turns"].([]any)
	if len(turns) == 0 {
		return ""
	}
	turn, _ := turns[0].(map[string]any)
	parts, _ := turn["parts"].([]any)
	if len(parts) == 0 {
		return ""
	}
	part, _ := parts[0].(map[string]any)
	text, _ := part["text"].(string)
	// Delayed replies carry the approved text as a JSON-quoted string; a
	// faithful provider speaks the decoded text.
	if payload, ok := extractOfferJSONPayload(text); ok {
		return payload
	}
	return text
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

// fallbackPCMBytes builds a test-only deterministic counter-frame buffer for
// asserting that production override paths never emit synthetic counter frames.
func fallbackPCMBytes(format voiceproto.AudioFormat, frameCount int) []byte {
	bpf := format.BytesPerFrame()
	if bpf <= 0 {
		bpf = voiceproto.DefaultAudioFormat().BytesPerFrame()
	}
	if frameCount <= 0 {
		frameCount = 4
	}
	out := make([]byte, bpf*frameCount)
	for i := range frameCount {
		off := i * bpf
		if bpf >= 4 {
			binary.BigEndian.PutUint32(out[off:off+4], uint32(i+1))
		}
	}
	return out
}

func runCommittedTurnErr(t *testing.T, sess *voiceproto.Session, epoch uint64, uttID, reqID, transcript string, streamID uint32) error {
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

func runCommittedTurn(t *testing.T, sess *voiceproto.Session, epoch uint64, uttID, reqID, transcript string, streamID uint32) {
	t.Helper()
	if err := runCommittedTurnErr(t, sess, epoch, uttID, reqID, transcript, streamID); err != nil && !errors.Is(err, ErrSpeechUnavailable) {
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
			name:           "accepted_already_looked_at_blocked",
			receipt:        accepted,
			providerText:   "Already looked at it by the agent.",
			wantOverridden: true,
			wantContains:   "Sent to build-agent",
			wantNotContain: "looked",
		},
		{
			name:           "accepted_wrong_recipient_blocked",
			receipt:        accepted,
			providerText:   "Sent to build-blue in project blue.",
			wantOverridden: true,
			wantContains:   "Sent to build-agent in project red",
			wantNotContain: "build-blue",
		},
		{
			name:           "accepted_with_appended_question_allowed",
			receipt:        accepted,
			providerText:   "Sent to build-agent in project red. Anything else?",
			wantOverridden: false,
			wantContains:   "Anything else",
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
			name:           "denied_paraphrase_passed_along_blocked",
			receipt:        denied,
			providerText:   "I've passed your request along to sec-agent.",
			wantOverridden: true,
			wantContains:   "Cannot send to sec-agent",
			wantNotContain: "passed",
		},
		{
			name:           "denied_it_went_through_blocked",
			receipt:        denied,
			providerText:   "It went through.",
			wantOverridden: true,
			wantContains:   "Cannot send to sec-agent",
			wantNotContain: "went through",
		},
		{
			name:           "denied_wrong_recipient_refusal_blocked",
			receipt:        denied,
			providerText:   "Cannot send to build-agent: permission denied.",
			wantOverridden: true,
			wantContains:   "Cannot send to sec-agent",
		},
		{
			name:           "unknown_stays_unconfirmed_allowed",
			receipt:        unknown,
			providerText:   "Delivery status for build-agent is unconfirmed. It may or may not have been sent.",
			wantOverridden: false,
			wantContains:   "unconfirmed",
		},
		{
			name:           "unknown_automatic_reconciliation_promise_blocked",
			receipt:        unknown,
			providerText:   "Delivery status is unknown right now; checking with the hub.",
			wantOverridden: true,
			wantContains:   "unconfirmed",
			wantNotContain: "checking with the hub",
		},
		{
			name:           "unknown_false_success_blocked",
			receipt:        unknown,
			providerText:   "Sent to build-agent.",
			wantOverridden: true,
			wantContains:   "unconfirmed",
			wantNotContain: "Sent to",
		},
		{
			name:           "unknown_they_got_it_unconfirmed_blocked",
			receipt:        unknown,
			providerText:   "They got it. Unconfirmed.",
			wantOverridden: true,
			wantContains:   "unconfirmed",
			wantNotContain: "got it",
		},
		{
			name:           "unknown_done_on_its_way_checking_blocked",
			receipt:        unknown,
			providerText:   "Done, your message is on its way. Checking.",
			wantOverridden: true,
			wantContains:   "unconfirmed",
			wantNotContain: "on its way",
		},
		{
			name:           "unknown_notified_unknown_blocked",
			receipt:        unknown,
			providerText:   "The agent has been notified; unknown.",
			wantOverridden: true,
			wantContains:   "unconfirmed",
			wantNotContain: "notified",
		},
		{
			name:           "unknown_missing_unknown_keyword_blocked",
			receipt:        unknown,
			providerText:   "Okay, all set.",
			wantOverridden: true,
			wantContains:   "unconfirmed",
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
		{
			name:           "ambiguous_claim_with_question_blocked",
			receipt:        ambiguous,
			providerText:   "I sent it to build-red, did you want build-blue too?",
			wantOverridden: true,
			wantContains:   "Which agent should I contact",
			wantNotContain: "sent",
		},
		{
			name:           "ambiguous_internal_question_smuggled_claim_blocked",
			receipt:        ambiguous,
			providerText:   "Did you mean build-red or build-blue? Bob received your message?",
			wantOverridden: true,
			wantContains:   "Which agent should I contact",
			wantNotContain: "received",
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
				// Emit canonical clarification across two chunks with turnComplete=true and NO toolCall.
				half := len(clarifyPCM) / 2
				_ = conn.WriteJSON(audioChunkMsg(clarifyPCM[:half], "Which agent should I contact:", false))
				_ = conn.WriteJSON(audioChunkMsg(clarifyPCM[half:], "build-red (red) or build-blue (blue)?", true))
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
		if gotCaption != "Which agent should I contact: build-red (red) or build-blue (blue)?" {
			t.Fatalf("expected Hub-rendered clarification caption, got %q", gotCaption)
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

	err = runCommittedTurnErr(t, sess, epoch, "utt_denied_1", "req_denied_1", "Ask sec-agent to share credentials", 1)
	var stageErr *voiceproto.ProviderStageError
	if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != voiceproto.ErrorStageSpeechSynthesis {
		t.Fatalf("expected handled speech_synthesis fallback error, got %v", err)
	}
	var invErr *voiceproto.ReceiptInvariantError
	if !errors.As(err, &invErr) || invErr.Reason != InvariantReasonDeniedNonCanonical {
		t.Fatalf("expected ReceiptInvariantError(denied_non_canonical), got %v", err)
	}

	if len(disp.SentDMs()) != 0 {
		t.Fatalf("denied request must not persist any DM")
	}
	if got := adapter.Stats().InvariantOverrides; got != 1 {
		t.Fatalf("InvariantOverrides = %d, want 1", got)
	}
	hallucinatedPCM := makeDeterministicPCM(0xBAD00002, format, 2)
	var sawDeniedTool bool
	var statusCount int
	var pbStart *voiceproto.PlaybackStartMessage
	var caption *voiceproto.CaptionUpdateMessage
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.ToolResultMessage:
			sawDeniedTool = true
			if msg.Outcome != voiceproto.ToolOutcomeDenied || msg.MessageID != "" {
				t.Fatalf("unexpected denied tool.result: %+v", msg)
			}
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error on suppressed denied receipt: %+v", msg)
		case voiceproto.PlaybackStartMessage:
			if msg.Kind == voiceproto.PlaybackKindReceipt {
				cp := msg
				pbStart = &cp
			}
		case voiceproto.CaptionUpdateMessage:
			if msg.Text == voiceproto.AudioUnavailableText {
				statusCount++
				continue
			}
			cp := msg
			caption = &cp
		}
	}
	if !sawDeniedTool || pbStart != nil {
		t.Fatalf("expected truthful denied tool.result (%v) and no playback (%v)", sawDeniedTool, pbStart != nil)
	}
	if caption == nil || caption.Text != voiceproto.DeniedReceiptFallbackSpokenText || caption.PlaybackID != "" || statusCount != 1 {
		t.Fatalf("caption = %+v status=%d, want %q with no playback and one status", caption, statusCount, voiceproto.DeniedReceiptFallbackSpokenText)
	}
	if len(sess.OutboundFrames()) != 0 {
		t.Fatalf("expected no audio frames, got %d", len(sess.OutboundFrames()))
	}
	for _, f := range sess.OutboundFrames() {
		if len(f.Payload) > 0 && bytes.Equal(f.Payload, hallucinatedPCM[:len(f.Payload)]) {
			t.Fatal("hallucinated provider PCM leaked into client playback")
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

	canonicalPCM := makeDeterministicPCM(0x5AFE0001, format, 2)
	adapter, err := NewAdapter(Config{
		EndpointURL:      ms.wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
		CanonicalSynthesizer: func(_ context.Context, text string, fmt voiceproto.AudioFormat) ([][]byte, error) {
			if strings.Contains(strings.ToLower(text), "read") {
				t.Errorf("canonical synthesizer received non-compliant text: %q", text)
			}
			return framePCM16(canonicalPCM, fmt)
		},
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
	frames := sess.OutboundFrames()
	if len(frames) != 2 || binary.BigEndian.Uint32(frames[0].Payload[:4]) != 0x5AFE0001 {
		t.Fatalf("expected canonical synthesizer speech frames, got count=%d", len(frames))
	}
	if gotRaw := append(append([]byte(nil), frames[0].Payload...), frames[1].Payload...); string(gotRaw) == string(fallbackPCMBytes(format, 2)) {
		t.Fatalf("override speech must not emit synthetic counter frames")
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

	err = runCommittedTurnErr(t, sess, epoch, "utt_unk_1", "req_unk_1", "Ask build-agent to check CI", 1)
	var stageErr *voiceproto.ProviderStageError
	if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != voiceproto.ErrorStageSpeechSynthesis {
		t.Fatalf("expected handled speech_synthesis fallback error when unknown receipt speech overridden, got %v", err)
	}
	var invErr *voiceproto.ReceiptInvariantError
	if !errors.As(err, &invErr) || invErr.Reason != InvariantReasonUnknownNonCanonical {
		t.Fatalf("expected ReceiptInvariantError(unknown_non_canonical), got %v", err)
	}

	if got := adapter.Stats().InvariantOverrides; got != 1 {
		t.Fatalf("InvariantOverrides = %d, want 1", got)
	}
	var sawUnknownTool bool
	var statusCount int
	var pbStart *voiceproto.PlaybackStartMessage
	var caption *voiceproto.CaptionUpdateMessage
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.ToolResultMessage:
			if msg.Outcome == voiceproto.ToolOutcomeUnknown && msg.MessageID == "" {
				sawUnknownTool = true
			}
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error on overridden unknown receipt: %+v", msg)
		case voiceproto.PlaybackStartMessage:
			if msg.Kind == voiceproto.PlaybackKindReceipt {
				cp := msg
				pbStart = &cp
			}
		case voiceproto.CaptionUpdateMessage:
			if msg.Text == voiceproto.AudioUnavailableText {
				statusCount++
				continue
			}
			cp := msg
			caption = &cp
		}
	}
	if !sawUnknownTool || pbStart != nil {
		t.Fatalf("expected unknown tool.result (%v) and no playback (%v)", sawUnknownTool, pbStart != nil)
	}
	if caption == nil || caption.Text != voiceproto.UnknownReceiptFallbackSpokenText || caption.PlaybackID != "" || statusCount != 1 {
		t.Fatalf("caption = %+v status=%d, want %q with no playback and one status", caption, statusCount, voiceproto.UnknownReceiptFallbackSpokenText)
	}
	if len(sess.OutboundFrames()) != 0 {
		t.Fatalf("expected no audio frames, got %d", len(sess.OutboundFrames()))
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
				_ = conn.WriteJSON(audioChunkMsg(replyPCM, clientContentText(raw), true))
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
				if strings.Contains(msg.Text, "build agent") && !strings.Contains(msg.Text, "Reply from") {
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

func TestSession_DirectReplyGating_SuppressesUnsupportedNoToolSpeech(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()

	cases := []struct {
		name        string
		spoken      string
		wantAllowed bool
		wantSpoken  bool
	}{
		{
			name:        "canonical_clarification_plays_once",
			spoken:      "Which agent should I contact: build-red (red) or build-blue (blue)?",
			wantAllowed: true,
			wantSpoken:  true,
		},
		{
			name:        "genuine_clarification_question",
			spoken:      "Which build agent should I ask?",
			wantAllowed: true,
			wantSpoken:  false,
		},
		{
			name:        "which_project_send_it_to",
			spoken:      "Which project should I send it to?",
			wantAllowed: true,
			wantSpoken:  false,
		},
		{
			name:        "known_project_choices",
			spoken:      "Red or blue?",
			wantAllowed: true,
			wantSpoken:  false,
		},
		{
			name:        "no_tool_false_send_claim",
			spoken:      "I sent your message to build-red.",
			wantAllowed: false,
		},
		{
			name:        "no_tool_future_contact_preamble",
			spoken:      "I'll contact them now.",
			wantAllowed: false,
		},
		{
			name:        "no_tool_unlisted_contact_verb_with_question",
			spoken:      "I've reached out to build-red, what else do you need?",
			wantAllowed: false,
		},
		{
			name:        "no_tool_unlisted_read_verb_with_question",
			spoken:      "They've seen your request, which task is next?",
			wantAllowed: false,
		},
		{
			name:        "no_tool_internal_question_mark_smuggled_claim",
			spoken:      "Which agent? Bob received your message?",
			wantAllowed: false,
		},
		{
			name:        "no_tool_internal_question_mark_already_has",
			spoken:      "Which agent? Bob already has the message?",
			wantAllowed: false,
		},
		{
			name:        "no_tool_internal_question_mark_approved",
			spoken:      "Which agent should I ask? Alice approved it?",
			wantAllowed: false,
		},
		{
			name:        "no_tool_internal_question_mark_done",
			spoken:      "Did you mean build-red? It is done?",
			wantAllowed: false,
		},
		{
			name:        "no_tool_send_claim_with_question_appended",
			spoken:      "I sent your message to build-red, anything else?",
			wantAllowed: false,
		},
		{
			name:        "no_tool_multi_sentence_smuggled_claim",
			spoken:      "It went through. Which project next?",
			wantAllowed: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var providerTurns atomic.Int32
			pcm := makeDeterministicPCM(0xD1EC0001, format, 2)
			ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
				if _, ok := raw["clientContent"]; ok {
					providerTurns.Add(1)
					_ = conn.WriteJSON(audioChunkMsg(pcm, tc.spoken, true))
				}
			})

			agents := []voiceproto.DirectoryAgent{
				{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
				{AgentID: "build-blue", Project: "blue", Role: "build", Allowed: true},
			}
			adapter, err := NewAdapter(Config{
				EndpointURL:      ms.wsURL,
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        agents,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			t.Cleanup(func() { _ = adapter.Close() })

			sess, disp, epoch := newTestSession(t, adapter, agents)

			if err := runCommittedTurnErr(t, sess, epoch, "utt_dr", "req_dr", "Ask build-red for status", 1); err != nil {
				t.Fatalf("runCommittedTurnErr: %v", err)
			}
			// One planning turn plus, for a turn that ends in a no-dispatch line,
			// one request for the selected provider to speak it: no retries.
			wantTurns := int32(2)
			if tc.wantAllowed {
				wantTurns = 1
			}
			if got := providerTurns.Load(); got != wantTurns {
				t.Fatalf("provider turns = %d, want %d (zero auto-retry)", got, wantTurns)
			}
			if len(disp.SentDMs()) != 0 {
				t.Fatalf("no-tool turn must send 0 DMs")
			}

			var sawSuppressedCaption bool
			var captions []voiceproto.CaptionUpdateMessage
			for _, m := range sess.OutboundMessages() {
				switch m := m.(type) {
				case voiceproto.ToolResultMessage:
					t.Fatalf("no-tool turn must not emit tool.result receipt: %+v", m)
				case voiceproto.SessionErrorMessage:
					t.Fatalf("no-tool turn must not emit session.error: %+v", m)
				case voiceproto.CaptionUpdateMessage:
					captions = append(captions, m)
					if strings.Contains(m.Text, tc.spoken) {
						sawSuppressedCaption = true
					}
				}
			}
			hasAudio := len(sess.OutboundFrames()) > 0

			if tc.wantAllowed {
				if tc.wantSpoken {
					if len(captions) != 1 || !strings.HasSuffix(captions[0].Text, "?") || !hasAudio {
						t.Fatalf("expected canonical clarification to emit caption (%+v) and audio (%v)", captions, hasAudio)
					}
				} else {
					if len(captions) != 2 || !strings.HasSuffix(captions[0].Text, "?") || captions[1].Text != voiceproto.AudioUnavailableText || captions[0].PlaybackID != "" || hasAudio {
						t.Fatalf("expected rewritten non-canonical clarification to withhold mismatched cached audio and show canonical caption + AudioUnavailableText, got captions=%+v audio=%v", captions, hasAudio)
					}
				}
			}
			if !tc.wantAllowed {
				if sawSuppressedCaption {
					t.Fatalf("unsupported no-tool output leaked to client: caption=%v", sawSuppressedCaption)
				}
				if len(captions) != 1 {
					t.Fatalf("expected 1 safe visible no-dispatch caption, got %d (%+v)", len(captions), captions)
				}
				// The provider's own prose never verifies against the fixed line, so
				// nothing is heard: the line is shown marked Audio unavailable and is
				// never bound to a playback.
				if hasAudio || captions[0].Text != voiceproto.NoDispatchUnsupportedText+voiceproto.NoDispatchAudioUnavailableSuffix || captions[0].PlaybackID != "" {
					t.Fatalf("expected the fixed line marked audio unavailable and no audio, got audio=%v caption=%+v", hasAudio, captions[0])
				}
				capMsg := captions[0]
				if capMsg.Speaker != voiceproto.CaptionSpeakerAssistant || !capMsg.Final {
					t.Fatalf("expected final assistant no-dispatch caption, got %+v", capMsg)
				}
				if strings.TrimSpace(capMsg.Text) == "" {
					t.Fatal("expected non-empty safe no-dispatch caption text")
				}
				if strings.Contains(strings.ToLower(capMsg.Text), "sent") {
					t.Fatalf("no-dispatch outcome must not contain 'sent' wording: %q", capMsg.Text)
				}
			}
		})
	}

	t.Run("empty_no_tool_turn_complete_emits_safe_no_dispatch_outcome", func(t *testing.T) {
		var providerTurns atomic.Int32
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				providerTurns.Add(1)
				_ = conn.WriteJSON(audioChunkMsg(nil, "", true))
			}
		})

		agents := []voiceproto.DirectoryAgent{
			{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
		}
		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        agents,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		sess, disp, epoch := newTestSession(t, adapter, agents)
		if err := runCommittedTurnErr(t, sess, epoch, "utt_empty", "req_empty", "Status?", 1); err != nil {
			t.Fatalf("runCommittedTurnErr: %v", err)
		}
		// One planning turn and one request for the selected provider to speak
		// the line; the provider returns no audio, so nothing is heard.
		if got := providerTurns.Load(); got != 2 {
			t.Fatalf("provider turns = %d, want 2 (plan + one speak request, no retry)", got)
		}
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("dispatched %d DMs, want 0", len(disp.SentDMs()))
		}
		if len(sess.OutboundFrames()) != 0 {
			t.Fatalf("absent provider output must stay silent, got %d frames", len(sess.OutboundFrames()))
		}

		var captions []voiceproto.CaptionUpdateMessage
		for _, m := range sess.OutboundMessages() {
			switch m := m.(type) {
			case voiceproto.ToolResultMessage:
				t.Fatalf("unexpected tool.result receipt: %+v", m)
			case voiceproto.SessionErrorMessage:
				t.Fatalf("unexpected session.error: %+v", m)
			case voiceproto.CaptionUpdateMessage:
				captions = append(captions, m)
			}
		}
		if len(captions) != 1 || strings.Contains(strings.ToLower(captions[0].Text), "sent") ||
			captions[0].Text != voiceproto.NoDispatchUnsupportedText+voiceproto.NoDispatchAudioUnavailableSuffix || captions[0].PlaybackID != "" {
			t.Fatalf("expected 1 safe no-dispatch caption marked audio unavailable, got %+v", captions)
		}
	})

	t.Run("user_discard_stays_quiet_with_zero_provider_or_dispatch", func(t *testing.T) {
		var providerTurns atomic.Int32
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				providerTurns.Add(1)
				_ = conn.WriteJSON(audioChunkMsg(nil, "I sent your message to build-red.", true))
			}
		})

		agents := []voiceproto.DirectoryAgent{
			{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
		}
		adapter, err := NewAdapter(Config{
			EndpointURL:      ms.wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        agents,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })

		sess, disp, epoch := newTestSession(t, adapter, agents)
		sess.DrainOutbound()
		if err := sess.HandleInputStart(voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       epoch,
			UtteranceID: "utt_discard",
			StreamID:    1,
			Trigger:     voiceproto.TriggerPTT,
			Audio:       format,
		}, "req_discard", "Never mind"); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}
		if err := sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputEnd,
			Epoch:       epoch,
			UtteranceID: "utt_discard",
			StreamID:    1,
			Disposition: voiceproto.InputDispositionDiscard,
			Reason:      voiceproto.InputEndCancel,
		}); err != nil {
			t.Fatalf("HandleInputEnd(discard): %v", err)
		}

		if got := providerTurns.Load(); got != 0 {
			t.Fatalf("provider turns = %d, want 0 on discard", got)
		}
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("dispatched %d DMs on discard, want 0", len(disp.SentDMs()))
		}
		if len(sess.OutboundFrames()) != 0 {
			t.Fatalf("emitted %d audio frames on discard, want 0", len(sess.OutboundFrames()))
		}
		if msgs := sess.OutboundMessages(); len(msgs) != 0 {
			t.Fatalf("expected 0 outbound messages on discard, got %+v", msgs)
		}
	})
}

func TestSession_TextOnlyAndMissingAudio_NoSyntheticCounterFrames(t *testing.T) {
	t.Run("text_only_receipt_fails_closed_with_visible_tool_result", func(t *testing.T) {
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{
							{
								"id":   "gem_call_textonly_1",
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
				// Canonical text but zero audio bytes.
				_ = conn.WriteJSON(audioChunkMsg(nil, "Sent to build-agent in project red.", true))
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

		err = runCommittedTurnErr(t, sess, epoch, "utt_to", "req_to", "Ask build-agent status", 1)
		assertHandledReceiptFallback(t, sess, err, ErrReceiptAudioMissing, ErrReceiptInvariantSuppressed)
		if len(disp.SentDMs()) != 1 {
			t.Fatalf("expected 1 persisted DM, got %d", len(disp.SentDMs()))
		}
	})

	t.Run("invariant_suppressed_accepted_receipt_falls_back", func(t *testing.T) {
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{
							{
								"id":   "gem_call_supp_01",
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
				// Paraphrased text with PCM: provider audio must be discarded.
				_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xBAD00003, voiceproto.DefaultAudioFormat(), 2), "Okay, I queued it for them.", true))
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
		err = runCommittedTurnErr(t, sess, epoch, "utt_sp", "req_sp", "Ask build-agent status", 1)
		assertHandledReceiptFallback(t, sess, err, ErrReceiptInvariantSuppressed, ErrReceiptAudioMissing)
		if len(disp.SentDMs()) != 1 {
			t.Fatalf("expected 1 persisted DM, got %d", len(disp.SentDMs()))
		}
		if got := adapter.Stats().InvariantOverrides; got != 1 {
			t.Fatalf("InvariantOverrides = %d, want 1", got)
		}
		// No provider retry: exactly one tool response and one user turn.
		ms.mu.Lock()
		toolResponses, turns := 0, 0
		for _, f := range ms.receivedFrames {
			if _, ok := f["toolResponse"]; ok {
				toolResponses++
			}
			if _, ok := f["clientContent"]; ok {
				turns++
			}
		}
		ms.mu.Unlock()
		if toolResponses != 1 || turns != 1 {
			t.Fatalf("provider frames: toolResponse=%d clientContent=%d, want 1/1 (no retry)", toolResponses, turns)
		}
	})

	t.Run("text_only_delayed_reply_preserves_card", func(t *testing.T) {
		ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
			if _, ok := raw["clientContent"]; ok {
				// Text-only / missing audio on delayed reply.
				_ = conn.WriteJSON(audioChunkMsg(nil, "Reply from build-agent in project red: Build green.", true))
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
			MessageID: "msg_delay_textonly",
			Sender:    "build-agent",
			Project:   "red",
			Summary:   "Build green.",
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		rec, ok := sess.Reply("msg_delay_textonly")
		if !ok {
			t.Fatalf("reply record missing")
		}
		if rec.PlaybackState != voiceproto.CardPlaybackSpeechFailed || !rec.CardPreserved {
			t.Fatalf("expected CardPlaybackSpeechFailed with CardPreserved=true, got %+v", rec)
		}
		// Only the local unavailable-speech cue (68 x 20 ms frames, all cue-flagged)
		// should exist; zero synthetic reply frames.
		frames := sess.OutboundFrames()
		if len(frames) != 68 {
			t.Fatalf("expected only the 68-frame fallback cue on missing delayed-reply audio, got %d frames", len(frames))
		}
		for i, f := range frames {
			if f.Flags&voiceproto.FrameFlagCue == 0 || f.Sequence != uint64(i) {
				t.Fatalf("frame %d: flags=%#x seq=%d, want cue-flagged in-order frame", i, f.Flags, f.Sequence)
			}
		}
	})
}

func TestSession_TurnBoundary_EmptyCompletionAfterToolCall(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()
	receiptPCM := makeDeterministicPCM(0xAAAA0001, format, 2)
	replyPCM := makeDeterministicPCM(0xBBBB0001, format, 2)

	var sentTool bool
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["toolResponse"]; ok {
			_ = conn.WriteJSON(audioChunkMsg(receiptPCM, "Sent to build-red in project red.", true))
			return
		}
		if sentTool {
			_ = conn.WriteJSON(audioChunkMsg(replyPCM, clientContentText(raw), true))
			return
		}
		sentTool = true
		_ = conn.WriteJSON(map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []map[string]any{
					{
						"id":   "gem_call_tb_1",
						"name": sendAgentMessageToolName,
						"args": map[string]any{
							"target_hint":  "build-red",
							"project_hint": "red",
							"body":         "status",
						},
					},
				},
			},
		})
		// Inject an extra empty serverContent.turnComplete immediately after toolCall.
		_ = conn.WriteJSON(audioChunkMsg(nil, "", true))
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
		{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
	})

	if err := runCommittedTurnErr(t, sess, epoch, "utt_tb", "req_tb", "Ask build-red for status", 1); err != nil {
		t.Fatalf("runCommittedTurnErr: %v", err)
	}

	var pb voiceproto.PlaybackStartMessage
	for _, m := range sess.OutboundMessages() {
		if x, ok := m.(voiceproto.PlaybackStartMessage); ok {
			pb = x
		}
	}
	if pb.PlaybackID == "" {
		t.Fatalf("expected receipt playback.start after absorbing trailing empty completion")
	}
	if err := sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypePlaybackAck,
		Epoch:      epoch,
		PlaybackID: pb.PlaybackID,
		Generation: pb.Generation,
		Seq:        int64(pb.TotalFrames) - 1,
		Status:     voiceproto.PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck: %v", err)
	}

	before := len(sess.OutboundFrames())
	if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID:  "reply-tb-1",
		Sender:     "build-red",
		Project:    "red",
		Summary:    "Build succeeded.",
		FrameCount: 2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}

	sawReplyAudio := false
	for _, f := range sess.OutboundFrames()[before:] {
		if len(f.Payload) >= 4 && binary.BigEndian.Uint32(f.Payload[:4]) == 0xAAAA0001 {
			t.Fatalf("receipt audio leaked into delayed reply turn")
		}
		if len(f.Payload) >= 4 && binary.BigEndian.Uint32(f.Payload[:4]) == 0xBBBB0001 {
			sawReplyAudio = true
		}
	}
	if !sawReplyAudio {
		t.Fatalf("missing expected delayed reply audio")
	}
}

func TestAdapter_TurnBoundary_MissedReceiptResetsBeforeNextPlan(t *testing.T) {
	var mu sync.Mutex
	turnNum := 0
	ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
		if _, ok := raw["clientContent"]; !ok {
			return
		}
		mu.Lock()
		turnNum++
		cur := turnNum
		mu.Unlock()

		if cur == 1 {
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{
							"id":   "gem_call_missed_1",
							"name": sendAgentMessageToolName,
							"args": map[string]any{
								"target_hint": "build-red",
								"body":        "first turn",
							},
						},
					},
				},
			})
			// Trailing empty completion that would corrupt Turn 2 if not reset.
			_ = conn.WriteJSON(audioChunkMsg(nil, "", true))
			return
		}

		_ = conn.WriteJSON(map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []map[string]any{
					{
						"id":   "gem_call_missed_2",
						"name": sendAgentMessageToolName,
						"args": map[string]any{
							"target_hint": "build-blue",
							"body":        "second turn",
						},
					},
				},
			},
		})
	})

	adapter, err := NewAdapter(Config{
		EndpointURL:      ms.wsURL,
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	plan1, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		SessionID:   "vs_missed",
		UtteranceID: "utt_1",
		RequestID:   "req_1",
		Transcript:  "Ask build-red",
	})
	if err != nil {
		t.Fatalf("PlanUtterance #1: %v", err)
	}
	if plan1.ToolCall == nil || plan1.ToolCall.ProviderToolCallID != "gem_call_missed_1" {
		t.Fatalf("unexpected plan1: %+v", plan1)
	}

	// Intentionally skip RespondToReceipt and immediately issue PlanUtterance #2.
	plan2, err := adapter.PlanUtterance(context.Background(), voiceproto.UtteranceRequest{
		SessionID:   "vs_missed",
		UtteranceID: "utt_2",
		RequestID:   "req_2",
		Transcript:  "Ask build-blue",
	})
	if err != nil {
		t.Fatalf("PlanUtterance #2: %v", err)
	}
	if plan2.ToolCall == nil || plan2.ToolCall.ProviderToolCallID != "gem_call_missed_2" || plan2.ToolCall.TargetHint != "build-blue" {
		t.Fatalf("expected second turn tool call after missed receipt, got %+v", plan2)
	}
}

// assertHandledReceiptFallback checks an accepted receipt whose speech was
// unavailable: handled stage error carrying want (and not other), the fixed
// caption, exactly one local cue frame, no provider_error, no provider PCM.
func assertHandledReceiptFallback(t *testing.T, sess *voiceproto.Session, err, want, other error) {
	t.Helper()
	var stageErr *voiceproto.ProviderStageError
	if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != voiceproto.ErrorStageSpeechSynthesis {
		t.Fatalf("err = %v, want handled speech_synthesis stage error", err)
	}
	if !errors.Is(err, want) || errors.Is(err, other) || !errors.Is(err, ErrSpeechUnavailable) {
		t.Fatalf("err = %v, want chain with %v (and ErrSpeechUnavailable) but not %v", err, want, other)
	}
	// No substitute speech: neither a cue nor any playback frame.
	if frames := sess.OutboundFrames(); len(frames) != 0 {
		t.Fatalf("frames = %d, want none", len(frames))
	}
	var sawAccepted, sawCaption bool
	statusCount := 0
	for _, m := range sess.OutboundMessages() {
		switch msg := m.(type) {
		case voiceproto.ToolResultMessage:
			sawAccepted = sawAccepted || (msg.Outcome == voiceproto.ToolOutcomeAccepted && msg.MessageID != "")
		case voiceproto.CaptionUpdateMessage:
			sawCaption = sawCaption || msg.Text == voiceproto.ReceiptFallbackCaption
			if msg.Text == voiceproto.AudioUnavailableText {
				statusCount++
			}
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error %+v for handled fallback", msg)
		}
	}
	if !sawAccepted || !sawCaption || statusCount != 1 {
		t.Fatalf("accepted tool.result=%v fallback caption=%v status=%d, want both and one status", sawAccepted, sawCaption, statusCount)
	}
}

func TestSession_NonAcceptedSuppressed_DistinctCanonicalFallbacks(t *testing.T) {
	format := voiceproto.DefaultAudioFormat()
	hallucinatedPCM := makeDeterministicPCM(0xBAD0BEEF, format, 2)
	cases := []struct {
		name         string
		target       string
		project      string
		directory    []voiceproto.DirectoryAgent
		forceUnknown bool
		wantOutcome  voiceproto.ToolOutcome
		wantReason   InvariantReason
		wantCaption  string
		wantKind     voiceproto.PlaybackKind
		wantDMs      int
	}{
		{
			name:    "denied",
			target:  "sec-agent",
			project: "red",
			directory: []voiceproto.DirectoryAgent{
				{AgentID: "sec-agent", Project: "red", Role: "security", Allowed: false},
			},
			wantOutcome: voiceproto.ToolOutcomeDenied,
			wantReason:  InvariantReasonDeniedNonCanonical,
			wantCaption: voiceproto.DeniedReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindReceipt,
			wantDMs:     0,
		},
		{
			name:   "ambiguous",
			target: "build",
			directory: []voiceproto.DirectoryAgent{
				{AgentID: "build-red", Project: "red", Role: "build", Allowed: true},
				{AgentID: "build-blue", Project: "blue", Role: "build", Allowed: true},
			},
			wantOutcome: voiceproto.ToolOutcomeAmbiguous,
			wantReason:  InvariantReasonAmbiguousNonCanonical,
			wantCaption: voiceproto.AmbiguousReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindClarification,
			wantDMs:     0,
		},
		{
			name:   "ambiguous_same_name_different_projects",
			target: "Reporter",
			directory: []voiceproto.DirectoryAgent{
				{AgentID: "reporter", DisplayName: "Reporter", Project: "alpha", Role: "reporter", Allowed: true},
				{AgentID: "reporter", DisplayName: "Reporter", Project: "beta", Role: "reporter", Allowed: true},
			},
			wantOutcome: voiceproto.ToolOutcomeAmbiguous,
			wantReason:  InvariantReasonAmbiguousNonCanonical,
			wantCaption: voiceproto.AmbiguousReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindClarification,
			wantDMs:     0,
		},
		{
			name:    "unknown",
			target:  "build-agent",
			project: "red",
			directory: []voiceproto.DirectoryAgent{
				{AgentID: "build-agent", Project: "red", Role: "build", Allowed: true},
			},
			forceUnknown: true,
			wantOutcome:  voiceproto.ToolOutcomeUnknown,
			wantReason:   InvariantReasonUnknownNonCanonical,
			wantCaption:  voiceproto.UnknownReceiptFallbackSpokenText,
			wantKind:     voiceproto.PlaybackKindReceipt,
			wantDMs:      0,
		},
	}

	seenCaptions := map[voiceproto.ToolOutcome]string{}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := startMockGeminiServer(t, func(t *testing.T, conn *websocket.Conn, raw map[string]any) {
				if _, ok := raw["clientContent"]; ok {
					args := map[string]any{
						"target_hint": tc.target,
						"body":        "Status?",
					}
					if tc.project != "" {
						args["project_hint"] = tc.project
					}
					_ = conn.WriteJSON(map[string]any{
						"toolCall": map[string]any{
							"functionCalls": []map[string]any{
								{
									"id":   "gem_call_" + tc.name,
									"name": sendAgentMessageToolName,
									"args": args,
								},
							},
						},
					})
					return
				}
				if _, ok := raw["toolResponse"]; ok {
					_ = conn.WriteJSON(audioChunkMsg(hallucinatedPCM, "All done, sent it!", true))
				}
			})
			adapter, err := NewAdapter(Config{
				EndpointURL:      ms.wsURL,
				CredentialLookup: StaticCredentialLookup("test-key"),
				Directory:        tc.directory,
			})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			t.Cleanup(func() { _ = adapter.Close() })

			sess, disp, epoch := newTestSession(t, adapter, tc.directory)
			if tc.forceUnknown {
				disp.ForceUnknown("req_"+tc.name, nil)
			}

			var diagEvents []voiceproto.TurnDiagEvent
			sess.SetOnTurnDiag(func(ev voiceproto.TurnDiagEvent) {
				diagEvents = append(diagEvents, ev)
			})

			err = runCommittedTurnErr(t, sess, epoch, "utt_"+tc.name, "req_"+tc.name, "Ask "+tc.target, 1)
			var stageErr *voiceproto.ProviderStageError
			if !errors.As(err, &stageErr) || !stageErr.Handled || stageErr.Stage != voiceproto.ErrorStageSpeechSynthesis {
				t.Fatalf("err = %v, want Handled ProviderStageError at speech_synthesis", err)
			}
			var invErr *voiceproto.ReceiptInvariantError
			if !errors.As(err, &invErr) || invErr.Reason != tc.wantReason {
				t.Fatalf("err = %v, want ReceiptInvariantError(%s)", err, tc.wantReason)
			}
			if got := len(disp.SentDMs()); got != tc.wantDMs {
				t.Fatalf("SentDMs = %d, want %d", got, tc.wantDMs)
			}
			if got := adapter.Stats().InvariantOverrides; got != 1 {
				t.Fatalf("InvariantOverrides = %d, want 1", got)
			}

			var pbStart *voiceproto.PlaybackStartMessage
			var caption *voiceproto.CaptionUpdateMessage
			statusCount := 0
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
					if msg.Text == voiceproto.AudioUnavailableText {
						statusCount++
						continue
					}
					cp := msg
					caption = &cp
				}
			}
			if pbStart != nil || caption == nil || caption.Text != tc.wantCaption || caption.PlaybackID != "" || statusCount != 1 {
				t.Fatalf("pbStart=%+v caption=%+v status=%d, want no playback, caption=%q and one status", pbStart, caption, statusCount, tc.wantCaption)
			}
			if caption.Text == voiceproto.ReceiptFallbackCaption {
				t.Fatalf("non-accepted fallback must not say %q", caption.Text)
			}
			if frames := sess.OutboundFrames(); len(frames) != 0 {
				t.Fatalf("frames = %d, want no audio (hallucinated provider PCM must not leak)", len(frames))
			}
			if len(diagEvents) == 0 {
				t.Fatal("expected turn_diag events")
			}
			if tc.name == string(tc.wantOutcome) {
				seenCaptions[tc.wantOutcome] = caption.Text
			}
		})
	}

	outcomes := []voiceproto.ToolOutcome{voiceproto.ToolOutcomeDenied, voiceproto.ToolOutcomeAmbiguous, voiceproto.ToolOutcomeUnknown}
	for i := 0; i < len(outcomes); i++ {
		for j := i + 1; j < len(outcomes); j++ {
			a, b := outcomes[i], outcomes[j]
			if seenCaptions[a] == seenCaptions[b] {
				t.Fatalf("duplicate fallback caption %q across outcomes %s and %s", seenCaptions[a], a, b)
			}
		}
	}
}
