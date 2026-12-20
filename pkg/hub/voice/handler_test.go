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
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

type fakeDeps struct {
	mu          sync.Mutex
	enabled     bool
	standing    map[string]StandingResult
	checkOrigin func(r *http.Request) bool
	admit       func(r *http.Request) AdmitResult
	logger      *slog.Logger
}

func newFakeDeps() *fakeDeps {
	return &fakeDeps{
		enabled:  true,
		standing: make(map[string]StandingResult),
	}
}

func (d *fakeDeps) ExperimentEnabled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.enabled
}

func (d *fakeDeps) SetEnabled(v bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.enabled = v
}

func (d *fakeDeps) SetStanding(userID string, res StandingResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.standing[userID] = res
}

func (d *fakeDeps) CheckOrigin(r *http.Request) bool {
	if d.checkOrigin != nil {
		return d.checkOrigin(r)
	}
	return defaultTestOriginCheck(r)
}

func (d *fakeDeps) AdmitRequest(r *http.Request) AdmitResult {
	if d.admit != nil {
		return d.admit(r)
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return AdmitResult{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "missing bearer"}
	}
	tok := strings.TrimPrefix(auth, "Bearer ")
	switch {
	case strings.HasPrefix(tok, "user:"):
		uid := strings.TrimPrefix(tok, "user:")
		return AdmitResult{
			Status: http.StatusOK,
			Snapshot: AuthSnapshot{
				UserID:   uid,
				Identity: map[string]string{"user_id": uid, "marker": "live-identity"},
			},
		}
	case tok == "agent-jwt", tok == "broker-hmac", tok == "delegated-agent", tok == "service-account", tok == "scoped-uat":
		return AdmitResult{Status: http.StatusForbidden, Code: "forbidden", Message: "non-human or scoped credential"}
	default:
		return AdmitResult{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "invalid token"}
	}
}

func (d *fakeDeps) RecheckStanding(_ context.Context, snap AuthSnapshot) StandingResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.enabled {
		return StandingExperimentDisabled
	}
	if res, ok := d.standing[snap.UserID]; ok {
		return res
	}
	return StandingAllowed
}

func (d *fakeDeps) Logger() *slog.Logger {
	if d.logger != nil {
		return d.logger
	}
	return slog.Default()
}

func (d *fakeDeps) ListAuthorizedDirectory(_ context.Context, _ AuthSnapshot) ([]voiceproto.DirectoryAgent, error) {
	return nil, nil
}

func (d *fakeDeps) DispatchDelegate(_ context.Context, _ AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeDenied, Reason: "no dispatcher"}, nil
}

func (d *fakeDeps) ReconcileDelegate(_ context.Context, _ AuthSnapshot, requestID string) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{RequestID: requestID, Outcome: voiceproto.ToolOutcomeUnknown}, nil
}

func (d *fakeDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return nil, func() {}
}

func (d *fakeDeps) ListPendingReplies(_ context.Context, _ AuthSnapshot) ([]ResolvedReply, error) {
	return nil, nil
}

func (d *fakeDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, _ string) (*ResolvedReply, bool, error) {
	return nil, false, nil
}

func (d *fakeDeps) CheckReplyAccess(_ context.Context, _ AuthSnapshot, _ string) bool {
	return true
}

func (d *fakeDeps) AckPendingReply(_ context.Context, _ AuthSnapshot, _, _, _ string) error {
	return nil
}

// defaultTestOriginCheck mirrors hub.checkVoiceOrigin for unit tests inside pkg/hub/voice.
func defaultTestOriginCheck(r *http.Request) bool {
	sfs := r.Header.Get("Sec-Fetch-Site")
	origin := r.Header.Get("Origin")
	switch sfs {
	case "cross-site":
		return false
	case "same-origin", "none":
	case "same-site":
		if !testOriginMatchesHost(origin, r.Host) {
			return false
		}
	case "":
		if origin != "" && !testOriginMatchesHost(origin, r.Host) {
			return false
		}
	default:
		return false
	}
	if origin != "" {
		return testOriginMatchesHost(origin, r.Host)
	}
	if sfs != "" || authctx.IsCookieBridged(r.Context()) {
		return false
	}
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func testOriginMatchesHost(origin, host string) bool {
	if origin == "" || host == "" || strings.EqualFold(origin, "null") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, host)
}

func startTestServer(t *testing.T, deps Deps, cfg Config) (*httptest.Server, *Handler) {
	t.Helper()
	if cfg.ProviderMode == ProviderModeUnconfigured && cfg.SessionFactory == nil {
		cfg.ProviderMode = ProviderModeSimulator
	}
	h := NewHandler(deps, cfg)
	// Wrap with a tiny test cookie-bridge simulator so Web cookie tests exercise authctx.WithCookieBridged.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/voice/ws", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			if c, err := r.Cookie("scion_session"); err == nil && c.Value != "" {
				r2 := r.Clone(authctx.WithCookieBridged(r.Context()))
				r2.Header.Set("Authorization", "Bearer "+c.Value)
				h.ServeHTTP(w, r2)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, h
}

func wsURL(ts *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/voice/ws"
}

func writeControl(t *testing.T, conn *websocket.Conn, msg voiceproto.Message) {
	t.Helper()
	data, err := voiceproto.MarshalMessage(msg)
	if err != nil {
		t.Fatalf("MarshalMessage: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		t.Fatalf("WriteMessage(text): %v", err)
	}
}

func readControl(t *testing.T, conn *websocket.Conn) voiceproto.Message {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text frame, got %d", mt)
	}
	msg, err := voiceproto.UnmarshalMessage(data)
	if err != nil {
		t.Fatalf("UnmarshalMessage: %v", err)
	}
	return msg
}

func expectCloseCode(t *testing.T, conn *websocket.Conn, wantCode int) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			ce, ok := err.(*websocket.CloseError)
			if !ok {
				t.Fatalf("expected *websocket.CloseError (code %d), got %T: %v", wantCode, err, err)
			}
			if ce.Code != wantCode {
				t.Fatalf("close code = %d, want %d (text=%q)", ce.Code, wantCode, ce.Text)
			}
			return
		}
	}
}

func TestVoiceWS_SimulatedRoundTrip_WebAndCLI(t *testing.T) {
	deps := newFakeDeps()
	ts, _ := startTestServer(t, deps, DefaultConfig())

	cases := []struct {
		name       string
		clientKind voiceproto.ClientKind
		headers    http.Header
		subprotos  []string
	}{
		{
			name:       "web_cookie_bridged_same_origin",
			clientKind: voiceproto.ClientKindWeb,
			headers: http.Header{
				"Cookie":         []string{"scion_session=user:alice"},
				"Origin":         []string{ts.URL},
				"Sec-Fetch-Site": []string{"same-origin"},
			},
			subprotos: []string{SubprotocolV1},
		},
		{
			name:       "cli_explicit_bearer_no_origin",
			clientKind: voiceproto.ClientKindCLI,
			headers: http.Header{
				"Authorization": []string{"Bearer user:bob"},
			},
			subprotos: []string{SubprotocolV1},
		},
		{
			name:       "cli_omitted_subprotocol_permitted",
			clientKind: voiceproto.ClientKindCLI,
			headers: http.Header{
				"Authorization": []string{"Bearer user:carol"},
			},
			subprotos: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dialer := websocket.Dialer{Subprotocols: tc.subprotos}
			conn, resp, err := dialer.Dial(wsURL(ts), tc.headers)
			if err != nil {
				t.Fatalf("Dial failed: %v (resp=%v)", err, resp)
			}
			defer func() { _ = conn.Close() }()

			if len(tc.subprotos) > 0 && conn.Subprotocol() != SubprotocolV1 {
				t.Fatalf("negotiated subprotocol = %q, want %q", conn.Subprotocol(), SubprotocolV1)
			}

			// 1. session.hello -> session.ready
			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V:                     voiceproto.ProtocolVersion,
				Type:                  voiceproto.TypeSessionHello,
				ClientKind:            tc.clientKind,
				Audio:                 voiceproto.DefaultAudioFormat(),
				RequestedCreditWindow: 12,
			})
			readyMsg, ok := readControl(t, conn).(voiceproto.SessionReadyMessage)
			if !ok {
				t.Fatalf("expected SessionReadyMessage")
			}
			if readyMsg.SessionID == "" || readyMsg.Epoch != 1 || !readyMsg.Reconciled {
				t.Fatalf("unexpected ready: %+v", readyMsg)
			}

			// 2. input.start -> binary PCM16 frames -> input.end(commit)
			writeControl(t, conn, voiceproto.InputStartMessage{
				V:           voiceproto.ProtocolVersion,
				Type:        voiceproto.TypeInputStart,
				Epoch:       readyMsg.Epoch,
				UtteranceID: "utt-1",
				StreamID:    1,
				Trigger:     voiceproto.TriggerPTT,
				Audio:       voiceproto.DefaultAudioFormat(),
			})

			pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame())
			for seq := uint64(0); seq < 3; seq++ {
				bin, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
					Version:  voiceproto.ProtocolVersion,
					Kind:     voiceproto.FrameKindInput,
					StreamID: 1,
					Epoch:    readyMsg.Epoch,
					Sequence: seq,
					Payload:  pcm,
				})
				if err != nil {
					t.Fatalf("EncodeAudioFrame: %v", err)
				}
				if err := conn.WriteMessage(websocket.BinaryMessage, bin); err != nil {
					t.Fatalf("WriteMessage(binary): %v", err)
				}
			}

			writeControl(t, conn, voiceproto.InputEndMessage{
				V:           voiceproto.ProtocolVersion,
				Type:        voiceproto.TypeInputEnd,
				Epoch:       readyMsg.Epoch,
				UtteranceID: "utt-1",
				StreamID:    1,
				Disposition: voiceproto.InputDispositionCommit,
				Reason:      voiceproto.InputEndRelease,
			})

			// 3. Receive tool.result, playback.start, caption.update, playback.end, and binary frames.
			var (
				gotToolResult    *voiceproto.ToolResultMessage
				gotPlaybackStart *voiceproto.PlaybackStartMessage
				gotCaption       *voiceproto.CaptionUpdateMessage
				gotPlaybackEnd   *voiceproto.PlaybackEndMessage
				playbackFrames   int
				lastFrameSeq     int64 = -1
			)
			for gotPlaybackEnd == nil || playbackFrames < gotPlaybackStart.TotalFrames {
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				mt, data, err := conn.ReadMessage()
				if err != nil {
					t.Fatalf("ReadMessage during playback: %v", err)
				}
				switch mt {
				case websocket.TextMessage:
					m, err := voiceproto.UnmarshalMessage(data)
					if err != nil {
						t.Fatalf("UnmarshalMessage: %v", err)
					}
					switch v := m.(type) {
					case voiceproto.ToolResultMessage:
						gotToolResult = &v
					case voiceproto.PlaybackStartMessage:
						gotPlaybackStart = &v
					case voiceproto.CaptionUpdateMessage:
						gotCaption = &v
					case voiceproto.PlaybackEndMessage:
						gotPlaybackEnd = &v
					}
				case websocket.BinaryMessage:
					f, err := voiceproto.DecodeAudioFrame(data)
					if err != nil {
						t.Fatalf("DecodeAudioFrame: %v", err)
					}
					if f.Kind != voiceproto.FrameKindPlayback || f.Generation == 0 {
						t.Fatalf("unexpected playback frame: %+v", f)
					}
					playbackFrames++
					lastFrameSeq = int64(f.Sequence)
				}
			}

			if gotToolResult == nil || gotToolResult.Outcome != voiceproto.ToolOutcomeAccepted ||
				gotToolResult.Recipient != DefaultSimAgentID || gotToolResult.Project != DefaultSimProject ||
				gotToolResult.MessageID == "" {
				t.Fatalf("unexpected tool.result: %+v", gotToolResult)
			}
			if gotCaption == nil || gotCaption.Text == "" {
				t.Fatalf("expected non-empty caption.update")
			}
			if gotPlaybackStart == nil || playbackFrames == 0 || gotPlaybackEnd.Reason != voiceproto.PlaybackEndGenerated {
				t.Fatalf("unexpected playback sequence: start=%+v frames=%d end=%+v", gotPlaybackStart, playbackFrames, gotPlaybackEnd)
			}

			// 4. playback.ack(completed) + session.close(client_exit)
			writeControl(t, conn, voiceproto.PlaybackAckMessage{
				V:           voiceproto.ProtocolVersion,
				Type:        voiceproto.TypePlaybackAck,
				Epoch:       readyMsg.Epoch,
				PlaybackID:  gotPlaybackStart.PlaybackID,
				Generation:  gotPlaybackStart.Generation,
				Seq:         lastFrameSeq,
				Status:      voiceproto.PlaybackAckCompleted,
				CreditGrant: 12,
			})
			writeControl(t, conn, voiceproto.SessionCloseMessage{
				V:      voiceproto.ProtocolVersion,
				Type:   voiceproto.TypeSessionClose,
				Epoch:  readyMsg.Epoch,
				Code:   voiceproto.CloseCodeClientExit,
				Reason: "done",
			})
			expectCloseCode(t, conn, websocket.CloseNormalClosure)
		})
	}
}

func TestVoiceWS_ExperimentGate_PreUpgradeAndMidSession(t *testing.T) {
	deps := newFakeDeps()
	deps.SetEnabled(false)
	cfg := DefaultConfig()
	cfg.RecheckInterval = 30 * time.Millisecond
	ts, _ := startTestServer(t, deps, cfg)

	// Disabled pre-upgrade -> 404 before upgrade.
	_, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err == nil {
		t.Fatal("expected dial to fail when experiment disabled")
	}
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %v, want 404", resp)
	}

	// Enable -> connect -> toggle off mid-session -> close 4404 promptly.
	deps.SetEnabled(true)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	_ = readControl(t, conn).(voiceproto.SessionReadyMessage)

	deps.SetEnabled(false)
	expectCloseCode(t, conn, WSCloseExperimentOff)
}

func TestVoiceWS_PrincipalAdmission(t *testing.T) {
	deps := newFakeDeps()
	ts, h := startTestServer(t, deps, DefaultConfig())

	// Non-GET -> 405
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/voice/ws", nil)
	req.Header.Set("Authorization", "Bearer user:alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", resp.StatusCode)
	}

	// Query params -> 400
	_, resp, err = websocket.DefaultDialer.Dial(wsURL(ts)+"?token=secret", http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("query param status = %v (err=%v), want 400", resp, err)
	}

	// Unsupported subprotocol -> 400
	d := websocket.Dialer{Subprotocols: []string{"scion.voice.v99"}}
	_, resp, err = d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad subprotocol status = %v (err=%v), want 400", resp, err)
	}

	// Plain HTTP GET (non-WS) -> 400
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws", nil)
	req.Header.Set("Authorization", "Bearer user:alice")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("plain GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain GET status = %d, want 400", resp.StatusCode)
	}

	// Unauthenticated -> 403/401 (note: missing Authorization fails origin check if neither cookie nor bearer;
	// test invalid bearer for 401 and non-human tokens for 403).
	_, resp, err = websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer invalid"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid bearer status = %v (err=%v), want 401", resp, err)
	}

	for _, tok := range []string{"agent-jwt", "broker-hmac", "delegated-agent", "service-account", "scoped-uat"} {
		_, resp, err = websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer " + tok}})
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("token %q status = %v (err=%v), want 403", tok, resp, err)
		}
	}

	// Live Identity preserved verbatim on SessionRecord.
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial alice: %v", err)
	}
	defer func() { _ = conn.Close() }()
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	id, ok := h.Registry().SessionIdentity(ready.SessionID)
	if !ok {
		t.Fatalf("SessionIdentity(%q) not found", ready.SessionID)
	}
	m, ok := id.(map[string]string)
	if !ok || m["user_id"] != "alice" || m["marker"] != "live-identity" {
		t.Fatalf("preserved identity = %#v, want live-identity map for alice", id)
	}
}

func TestVoiceWS_OriginValidationMatrix(t *testing.T) {
	deps := newFakeDeps()
	ts, _ := startTestServer(t, deps, DefaultConfig())

	cases := []struct {
		name    string
		headers http.Header
		wantOK  bool
	}{
		{
			name: "browser_same_origin_cookie",
			headers: http.Header{
				"Cookie":         []string{"scion_session=user:alice"},
				"Origin":         []string{ts.URL},
				"Sec-Fetch-Site": []string{"same-origin"},
			},
			wantOK: true,
		},
		{
			name: "cli_explicit_bearer_no_origin_no_sfs",
			headers: http.Header{
				"Authorization": []string{"Bearer user:alice"},
			},
			wantOK: true,
		},
		{
			name: "reject_cross_site",
			headers: http.Header{
				"Cookie":         []string{"scion_session=user:alice"},
				"Origin":         []string{"https://evil.example"},
				"Sec-Fetch-Site": []string{"cross-site"},
			},
			wantOK: false,
		},
		{
			name: "reject_unrecognized_sec_fetch_site",
			headers: http.Header{
				"Cookie":         []string{"scion_session=user:alice"},
				"Origin":         []string{ts.URL},
				"Sec-Fetch-Site": []string{"unknown-value"},
			},
			wantOK: false,
		},
		{
			name: "reject_null_origin",
			headers: http.Header{
				"Cookie":         []string{"scion_session=user:alice"},
				"Origin":         []string{"null"},
				"Sec-Fetch-Site": []string{"same-origin"},
			},
			wantOK: false,
		},
		{
			name: "reject_same_site_mismatched_origin",
			headers: http.Header{
				"Cookie":         []string{"scion_session=user:alice"},
				"Origin":         []string{"http://sibling.example:8080"},
				"Sec-Fetch-Site": []string{"same-site"},
			},
			wantOK: false,
		},
		{
			name: "reject_cookie_without_origin",
			headers: http.Header{
				"Cookie": []string{"scion_session=user:alice"},
			},
			wantOK: false,
		},
		{
			name: "reject_sfs_without_origin",
			headers: http.Header{
				"Authorization":  []string{"Bearer user:alice"},
				"Sec-Fetch-Site": []string{"same-origin"},
			},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), tc.headers)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("expected upgrade success, got err=%v resp=%v", err, resp)
				}
				_ = conn.Close()
				return
			}
			if err == nil {
				_ = conn.Close()
				t.Fatal("expected upgrade rejection, got success")
			}
			if resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %v, want 403", resp)
			}
		})
	}
}

func TestVoiceWS_SessionOwnershipAndReconnect(t *testing.T) {
	deps := newFakeDeps()
	ts, _ := startTestServer(t, deps, DefaultConfig())

	// Alice creates a session.
	alice1, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial alice1: %v", err)
	}
	defer func() { _ = alice1.Close() }()

	writeControl(t, alice1, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	ready1 := readControl(t, alice1).(voiceproto.SessionReadyMessage)

	// Bob tries to reconnect to Alice's session_id -> rejected with session_not_found + 1008.
	bob, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:bob"}})
	if err != nil {
		t.Fatalf("Dial bob: %v", err)
	}
	defer func() { _ = bob.Close() }()

	writeControl(t, bob, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		SessionID:  ready1.SessionID,
		ClientKind: voiceproto.ClientKindCLI,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	errMsg, ok := readControl(t, bob).(voiceproto.SessionErrorMessage)
	if !ok || errMsg.Code != voiceproto.ErrCodeSessionNotFound {
		t.Fatalf("expected session_not_found error, got %#v", errMsg)
	}
	expectCloseCode(t, bob, websocket.ClosePolicyViolation)

	// Alice sends card.action for an unknown message_id -> recoverable session.error.
	writeControl(t, alice1, voiceproto.CardActionMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeCardAction,
		Epoch:     ready1.Epoch,
		MessageID: "other-users-msg-1",
		Action:    voiceproto.CardActionDismissed,
	})
	cardErr, ok := readControl(t, alice1).(voiceproto.SessionErrorMessage)
	if !ok || !cardErr.Recoverable {
		t.Fatalf("expected recoverable session.error for unknown card.action, got %#v", cardErr)
	}

	// Same-user reconnect (alice2) supersedes alice1 (session.close superseded + 1000) and advances epoch.
	alice2, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial alice2: %v", err)
	}
	defer func() { _ = alice2.Close() }()

	writeControl(t, alice2, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		SessionID:  ready1.SessionID,
		ClientKind: voiceproto.ClientKindCLI,
		Audio:      voiceproto.DefaultAudioFormat(),
		Cursor: &voiceproto.PlaybackCursor{
			LastAckedSeq: -1,
			CommittedSeq: -1,
			BufferedSeq:  -1,
		},
	})
	ready2 := readControl(t, alice2).(voiceproto.SessionReadyMessage)
	if ready2.SessionID != ready1.SessionID || ready2.Epoch != ready1.Epoch+1 {
		t.Fatalf("reconnected ready2 = %+v, want session=%s epoch=%d", ready2, ready1.SessionID, ready1.Epoch+1)
	}

	// alice1 must receive session.close(superseded) and close code 1000.
	closeMsg, ok := readControl(t, alice1).(voiceproto.SessionCloseMessage)
	if !ok || closeMsg.Code != voiceproto.CloseCodeSuperseded {
		t.Fatalf("alice1 expected session.close(superseded), got %#v", closeMsg)
	}
	expectCloseCode(t, alice1, websocket.CloseNormalClosure)
}

func TestVoiceWS_MidStreamStandingRecheck(t *testing.T) {
	cases := []struct {
		name     string
		standing StandingResult
		wantCode int
		syncPath bool // true = triggered synchronously via input.start; false = periodic ticker
	}{
		{name: "periodic_suspended", standing: StandingForbidden, wantCode: WSCloseForbidden, syncPath: false},
		{name: "periodic_revoked", standing: StandingRevoked, wantCode: WSCloseUnauthorized, syncPath: false},
		{name: "periodic_token_expired", standing: StandingTokenExpired, wantCode: WSCloseUnauthorized, syncPath: false},
		{name: "periodic_store_fault", standing: StandingError, wantCode: WSCloseUnauthorized, syncPath: false},
		{name: "sync_input_start_suspended", standing: StandingForbidden, wantCode: WSCloseForbidden, syncPath: true},
		{name: "sync_input_start_revoked", standing: StandingRevoked, wantCode: WSCloseUnauthorized, syncPath: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := newFakeDeps()
			cfg := DefaultConfig()
			if tc.syncPath {
				cfg.RecheckInterval = 10 * time.Minute // ensure synchronous path triggers it
			} else {
				cfg.RecheckInterval = 25 * time.Millisecond
			}
			ts, _ := startTestServer(t, deps, cfg)

			conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer func() { _ = conn.Close() }()

			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V:          voiceproto.ProtocolVersion,
				Type:       voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindCLI,
				Audio:      voiceproto.DefaultAudioFormat(),
			})
			ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

			deps.SetStanding("alice", tc.standing)

			if tc.syncPath {
				writeControl(t, conn, voiceproto.InputStartMessage{
					V:           voiceproto.ProtocolVersion,
					Type:        voiceproto.TypeInputStart,
					Epoch:       ready.Epoch,
					UtteranceID: "utt-sync",
					StreamID:    1,
					Trigger:     voiceproto.TriggerPTT,
					Audio:       voiceproto.DefaultAudioFormat(),
				})
			}
			expectCloseCode(t, conn, tc.wantCode)
		})
	}
}

func TestVoiceWS_LimitsAndBounds(t *testing.T) {
	t.Run("oversized_message_1009", func(t *testing.T) {
		deps := newFakeDeps()
		ts, _ := startTestServer(t, deps, DefaultConfig())
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		huge := bytes.Repeat([]byte("x"), 128*1024+1024)
		_ = conn.WriteMessage(websocket.BinaryMessage, huge)
		expectCloseCode(t, conn, websocket.CloseMessageTooBig)
	})

	t.Run("unknown_json_field_1002", func(t *testing.T) {
		deps := newFakeDeps()
		ts, _ := startTestServer(t, deps, DefaultConfig())
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		raw := `{"v":1,"type":"session.hello","client_kind":"cli","audio":{"encoding":"pcm16","sample_rate_hz":24000,"channels":1,"frame_duration_ms":20},"extra_evil":true}`
		_ = conn.WriteMessage(websocket.TextMessage, []byte(raw))
		expectCloseCode(t, conn, websocket.CloseProtocolError)
	})

	t.Run("first_message_not_hello_1002", func(t *testing.T) {
		deps := newFakeDeps()
		ts, _ := startTestServer(t, deps, DefaultConfig())
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		writeControl(t, conn, voiceproto.ActivityUpdateMessage{
			V:        voiceproto.ProtocolVersion,
			Type:     voiceproto.TypeActivityUpdate,
			Epoch:    1,
			Presence: voiceproto.PresenceActive,
		})
		expectCloseCode(t, conn, websocket.CloseProtocolError)
	})

	t.Run("hello_timeout_1000", func(t *testing.T) {
		deps := newFakeDeps()
		cfg := DefaultConfig()
		cfg.HelloTimeout = 60 * time.Millisecond
		ts, _ := startTestServer(t, deps, cfg)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		expectCloseCode(t, conn, websocket.CloseNormalClosure)
	})

	t.Run("per_user_concurrency_cap_429", func(t *testing.T) {
		deps := newFakeDeps()
		cfg := DefaultConfig()
		cfg.MaxConcurrentConnsPerUser = 3
		ts, _ := startTestServer(t, deps, cfg)

		var conns []*websocket.Conn
		for range 3 {
			c, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			conns = append(conns, c)
		}
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()

		_, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("4th concurrent conn status = %v (err=%v), want 429", resp, err)
		}
	})

	t.Run("utterance_byte_cap_1008", func(t *testing.T) {
		deps := newFakeDeps()
		cfg := DefaultConfig()
		cfg.MaxUtteranceBytes = 100
		ts, _ := startTestServer(t, deps, cfg)

		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindCLI,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

		writeControl(t, conn, voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       ready.Epoch,
			UtteranceID: "utt-big",
			StreamID:    1,
			Trigger:     voiceproto.TriggerPTT,
			Audio:       voiceproto.DefaultAudioFormat(),
		})

		bin, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version:  voiceproto.ProtocolVersion,
			Kind:     voiceproto.FrameKindInput,
			StreamID: 1,
			Epoch:    ready.Epoch,
			Sequence: 0,
			Payload:  make([]byte, 128),
		})
		_ = conn.WriteMessage(websocket.BinaryMessage, bin)
		expectCloseCode(t, conn, websocket.ClosePolicyViolation)
	})

	t.Run("mismatched_input_end_keeps_utterance_cap_armed", func(t *testing.T) {
		deps := newFakeDeps()
		cfg := DefaultConfig()
		cfg.MaxUtteranceBytes = 100
		ts, _ := startTestServer(t, deps, cfg)

		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindCLI,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

		writeControl(t, conn, voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       ready.Epoch,
			UtteranceID: "utt-real",
			StreamID:    1,
			Trigger:     voiceproto.TriggerPTT,
			Audio:       voiceproto.DefaultAudioFormat(),
		})

		// First 60 bytes are within the 100-byte cap.
		bin1, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version:  voiceproto.ProtocolVersion,
			Kind:     voiceproto.FrameKindInput,
			StreamID: 1,
			Epoch:    ready.Epoch,
			Sequence: 0,
			Payload:  make([]byte, 60),
		})
		if err := conn.WriteMessage(websocket.BinaryMessage, bin1); err != nil {
			t.Fatalf("WriteMessage(bin1): %v", err)
		}

		// Mismatched input.end must NOT reset utterance accounting while utt-real remains open.
		writeControl(t, conn, voiceproto.InputEndMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputEnd,
			Epoch:       ready.Epoch,
			UtteranceID: "utt-wrong",
			StreamID:    99,
			Disposition: voiceproto.InputDispositionDiscard,
			Reason:      voiceproto.InputEndCancel,
		})

		// Next 60 bytes on stream 1 push cumulative total to 120 > 100 -> must close 1008.
		bin2, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version:  voiceproto.ProtocolVersion,
			Kind:     voiceproto.FrameKindInput,
			StreamID: 1,
			Epoch:    ready.Epoch,
			Sequence: 1,
			Payload:  make([]byte, 60),
		})
		_ = conn.WriteMessage(websocket.BinaryMessage, bin2)
		expectCloseCode(t, conn, websocket.ClosePolicyViolation)
	})

	t.Run("control_rate_limit_1008", func(t *testing.T) {
		deps := newFakeDeps()
		cfg := DefaultConfig()
		cfg.MaxControlMessagesPerSecond = 1
		cfg.MaxControlMessagesBurst = 2
		ts, _ := startTestServer(t, deps, cfg)

		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindCLI,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

		for range 5 {
			data, _ := voiceproto.MarshalMessage(voiceproto.ActivityUpdateMessage{
				V:        voiceproto.ProtocolVersion,
				Type:     voiceproto.TypeActivityUpdate,
				Epoch:    ready.Epoch,
				Presence: voiceproto.PresenceActive,
			})
			if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
				break
			}
		}
		expectCloseCode(t, conn, websocket.ClosePolicyViolation)
	})

	t.Run("idle_timeout_1000", func(t *testing.T) {
		deps := newFakeDeps()
		var now atomic.Int64
		base := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
		now.Store(base.UnixNano())
		cfg := DefaultConfig()
		cfg.IdleTimeout = time.Second
		cfg.Clock = func() time.Time { return time.Unix(0, now.Load()) }
		ts, _ := startTestServer(t, deps, cfg)

		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindCLI,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		_ = readControl(t, conn).(voiceproto.SessionReadyMessage)

		// Advance clock past idle timeout (1s).
		now.Store(base.Add(2 * time.Second).UnixNano())
		closeMsg, ok := readControl(t, conn).(voiceproto.SessionCloseMessage)
		if !ok || closeMsg.Code != voiceproto.CloseCodeIdleTimeout {
			t.Fatalf("expected session.close(idle_timeout), got %#v", closeMsg)
		}
		expectCloseCode(t, conn, websocket.CloseNormalClosure)
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestVoiceWS_LogHygiene(t *testing.T) {
	var logBuf syncBuffer
	deps := newFakeDeps()
	deps.logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ts, _ := startTestServer(t, deps, DefaultConfig())

	const (
		secretBearer  = "eyJ.SENSITIVE-TOKEN-998877.sig"
		secretCookie  = "SECRET_COOKIE_VALUE_554433"
		audioSentinel = "SECRET_PCM_AUDIO_BYTES_XYZ123"
	)
	deps.admit = func(r *http.Request) AdmitResult {
		return AdmitResult{
			Status: http.StatusOK,
			Snapshot: AuthSnapshot{
				UserID:   "alice",
				Identity: "alice-live-identity",
			},
		}
	}

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{
		"Authorization": []string{"Bearer " + secretBearer},
		"Cookie":        []string{"scion_session=" + secretCookie},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

	writeControl(t, conn, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       ready.Epoch,
		UtteranceID: "utt-log",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	bin, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version:  voiceproto.ProtocolVersion,
		Kind:     voiceproto.FrameKindInput,
		StreamID: 1,
		Epoch:    ready.Epoch,
		Sequence: 0,
		Payload:  []byte(audioSentinel),
	})
	if err := conn.WriteMessage(websocket.BinaryMessage, bin); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	writeControl(t, conn, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       ready.Epoch,
		UtteranceID: "utt-log",
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})

	// Drain until playback.end then close.
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		if mt == websocket.TextMessage {
			var env struct {
				Type voiceproto.MessageType `json:"type"`
			}
			_ = json.Unmarshal(data, &env)
			if env.Type == voiceproto.TypePlaybackEnd {
				break
			}
		}
	}
	writeControl(t, conn, voiceproto.SessionCloseMessage{
		V:     voiceproto.ProtocolVersion,
		Type:  voiceproto.TypeSessionClose,
		Epoch: ready.Epoch,
		Code:  voiceproto.CloseCodeClientExit,
	})
	expectCloseCode(t, conn, websocket.CloseNormalClosure)

	logs := logBuf.String()
	for _, forbidden := range []string{
		secretBearer,
		"SENSITIVE-TOKEN-998877",
		secretCookie,
		audioSentinel,
		"Sent to sim-agent",
		DefaultSimPrompt,
	} {
		if strings.Contains(logs, forbidden) {
			t.Fatalf("log output leaked forbidden content %q:\n%s", forbidden, logs)
		}
	}
	if !strings.Contains(logs, "voice session ready") {
		t.Fatalf("expected non-sensitive metadata log 'voice session ready', got:\n%s", logs)
	}
}

func TestVoiceWS_ParentContextCancellationClosesConn(t *testing.T) {
	deps := newFakeDeps()
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	h := NewHandler(deps, cfg)

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()

	handlerDone := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		h.ServeHTTP(w, r.WithContext(reqCtx))
	}))
	defer ts.Close()

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{
		"Authorization": []string{"Bearer user:alice"},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	_ = readControl(t, conn).(voiceproto.SessionReadyMessage)

	// Cancel parent request context (e.g. graceful shutdown) while client is idle;
	// serveConn must unblock ReadMessage and exit promptly without waiting for PongWait.
	cancelReq()

	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeHTTP did not exit promptly after parent context cancellation")
	}
}

type blockingTestProvider struct {
	entered chan struct{}
	release chan struct{}
}

func (p *blockingTestProvider) PlanUtterance(_ context.Context, _ voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	select {
	case p.entered <- struct{}{}:
	default:
	}
	<-p.release
	return voiceproto.ProviderPlan{}, nil
}

func (p *blockingTestProvider) RespondToReceipt(_ context.Context, _ string, _ voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	return voiceproto.SpokenResponse{Text: "ok", FrameCount: 1}, nil
}

func (p *blockingTestProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format voiceproto.AudioFormat, _ int) ([][]byte, error) {
	return [][]byte{make([]byte, format.BytesPerFrame())}, nil
}

func TestVoiceWS_FullCommitChannelDiscardsActiveInputBuffer(t *testing.T) {
	deps := newFakeDeps()
	prov := &blockingTestProvider{
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	defer close(prov.release)

	var createdSess *voiceproto.Session
	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		createdSess = voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), sc)
		return createdSess
	}
	ts, _ := startTestServer(t, deps, cfg)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{
		"Authorization": []string{"Bearer user:alice"},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

	sendTurn := func(uttID string, streamID uint32) {
		writeControl(t, conn, voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: uttID, StreamID: streamID, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		})
		rawFrame, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
			StreamID: streamID, Epoch: ready.Epoch, Sequence: 0, Payload: []byte{0x12, 0x34, 0x56, 0x78},
		})
		if err != nil {
			t.Fatalf("EncodeAudioFrame: %v", err)
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, rawFrame); err != nil {
			t.Fatalf("WriteMessage: %v", err)
		}
		writeControl(t, conn, voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: uttID, StreamID: streamID, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		})
	}

	// Turn 1 enters the worker and blocks inside PlanUtterance.
	sendTurn("u_1", 1)
	select {
	case <-prov.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for turn 1 to enter PlanUtterance")
	}

	// Turn 2 fills the 1-element commitCh buffer.
	sendTurn("u_2", 2)

	// Turn 3 hits the full commitCh rejection branch and must clear activeInput immediately.
	sendTurn("u_3", 3)

	msg := readControl(t, conn)
	errMsg, ok := msg.(voiceproto.SessionErrorMessage)
	if !ok || errMsg.Code != voiceproto.ErrCodeProviderError {
		t.Fatalf("expected provider_error on full commitCh, got %#v", msg)
	}
	if createdSess == nil || createdSess.HasActiveInput() {
		t.Fatal("expected active input buffer to be cleared when overlapping commit is rejected")
	}
}
