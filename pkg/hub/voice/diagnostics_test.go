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
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

var (
	reConnRef  = regexp.MustCompile(`^vref-[0-9a-hjkmnp-tv-z]{26}$`)
	reTurnRef  = regexp.MustCompile(`^vt-[0-9a-hjkmnp-tv-z]{26}$`)
	reReplyRef = regexp.MustCompile(`^vr-[0-9a-hjkmnp-tv-z]{26}$`)
	rePlayRef  = regexp.MustCompile(`^vp-[0-9a-hjkmnp-tv-z]{26}$`)
)

type diagLogRecord map[string]any

func newJSONLogDeps(t *testing.T) (*fakeDeps, *syncLogBuffer) {
	t.Helper()
	buf := &syncLogBuffer{}
	deps := newFakeDeps()
	deps.logger = slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return deps, buf
}

func parseDiagLogs(t *testing.T, buf *syncLogBuffer) []diagLogRecord {
	t.Helper()
	raw := buf.String()
	var records []diagLogRecord
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec diagLogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("failed to parse JSON log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func waitForDiagRecord(t *testing.T, buf *syncLogBuffer, msg, connRef string) diagLogRecord {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, rec := range parseDiagLogs(t, buf) {
			if rec["msg"] != msg {
				continue
			}
			if connRef != "" && rec["conn_ref"] != connRef {
				continue
			}
			return rec
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for log msg=%q conn_ref=%q; captured logs:\n%s", msg, connRef, buf.String())
	return nil
}

func assertDiagBaseFields(t *testing.T, rec diagLogRecord, wantConnRef string) {
	t.Helper()
	if got, _ := rec["schema_version"].(float64); got != 1 {
		t.Errorf("schema_version = %v, want 1", rec["schema_version"])
	}
	if rec["source"] != "hub" {
		t.Errorf("source = %v, want hub", rec["source"])
	}
	if rec["component"] != "voice.handler" {
		t.Errorf("component = %v, want voice.handler", rec["component"])
	}
	if seq, _ := rec["seq"].(float64); seq < 1 {
		t.Errorf("seq = %v, want >= 1", rec["seq"])
	}
	connRef, _ := rec["conn_ref"].(string)
	if !reConnRef.MatchString(connRef) {
		t.Errorf("conn_ref = %q, want vref-<26 crockford>", connRef)
	}
	if wantConnRef != "" && connRef != wantConnRef {
		t.Errorf("conn_ref = %q, want %q", connRef, wantConnRef)
	}
	tsUTC, _ := rec["ts_utc"].(string)
	if _, err := time.Parse(time.RFC3339Nano, tsUTC); err != nil {
		t.Errorf("ts_utc = %q invalid RFC3339Nano: %v", tsUTC, err)
	}
	if _, ok := rec["elapsed_ms"].(float64); !ok {
		t.Errorf("elapsed_ms missing or non-numeric: %v", rec["elapsed_ms"])
	}
	if b, _ := rec["build"].(string); b == "" {
		t.Errorf("build is empty")
	}
}

func readRawErrorAndClose(t *testing.T, conn *websocket.Conn) (voiceproto.SessionErrorMessage, []byte, int, string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var gotErr voiceproto.SessionErrorMessage
	var rawErr []byte
	var hasErr bool
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) {
				if !hasErr {
					t.Fatalf("expected session.error before WS close %d (%q)", ce.Code, ce.Text)
				}
				return gotErr, rawErr, ce.Code, ce.Text
			}
			t.Fatalf("expected CloseError, got %v", err)
		}
		if mt == websocket.TextMessage {
			msg, uerr := voiceproto.UnmarshalMessage(data)
			if uerr != nil {
				t.Fatalf("UnmarshalMessage(%s): %v", string(data), uerr)
			}
			if se, ok := msg.(voiceproto.SessionErrorMessage); ok {
				gotErr = se
				rawErr = append([]byte(nil), data...)
				hasErr = true
			}
		}
	}
}

func readErrorAndClose(t *testing.T, conn *websocket.Conn) (voiceproto.SessionErrorMessage, int, string) {
	t.Helper()
	se, _, code, text := readRawErrorAndClose(t, conn)
	return se, code, text
}

func TestDiagnosticsOpaqueRefsAndEnums(t *testing.T) {
	seen := make(map[string]struct{}, 256)
	for range 256 {
		cr := newConnRef()
		if !reConnRef.MatchString(cr) {
			t.Fatalf("newConnRef() = %q does not match %s", cr, reConnRef)
		}
		if _, dup := seen[cr]; dup {
			t.Fatalf("duplicate conn_ref %q", cr)
		}
		seen[cr] = struct{}{}
	}
	if got := newTurnRef(); !reTurnRef.MatchString(got) {
		t.Fatalf("newTurnRef() = %q", got)
	}
	if got := newReplyRef(); !reReplyRef.MatchString(got) {
		t.Fatalf("newReplyRef() = %q", got)
	}
	if got := newPlayRef(); !rePlayRef.MatchString(got) {
		t.Fatalf("newPlayRef() = %q", got)
	}

	// ExternalCloseReason privacy invariant for 4401 standing reasons.
	for _, r := range []CloseReason{CloseReasonExpired, CloseReasonRevoked, CloseReasonVerificationUnavailable} {
		if got := ExternalCloseReason(r); got != "unauthorized" {
			t.Errorf("ExternalCloseReason(%q) = %q, want unauthorized", r, got)
		}
	}
	if got := SanitizeCloseReason(CloseReason("SENTINEL_RAW_ERR_TEXT_998")); got != CloseReasonUnknown {
		t.Errorf("SanitizeCloseReason(raw) = %q, want unknown", got)
	}
	if got := ExternalCloseReason(CloseReason("SENTINEL_RAW_ERR_TEXT_998")); got != "unknown" {
		t.Errorf("ExternalCloseReason(raw) = %q, want unknown", got)
	}
	if got := SanitizeInitiatingSide(InitiatingSide("arbitrary")); got != InitiatingSideUnknown {
		t.Errorf("SanitizeInitiatingSide(raw) = %q, want unknown", got)
	}
	if got := SanitizeDiagStage(DiagStage("arbitrary")); got != DiagStageUnknown {
		t.Errorf("SanitizeDiagStage(raw) = %q, want unknown", got)
	}
	if got := SanitizeSpeechFailedReason(SpeechFailedReason("arbitrary")); got != SpeechFailedUnknown {
		t.Errorf("SanitizeSpeechFailedReason(raw) = %q, want unknown", got)
	}
}

func TestDiagnosticsClassifyReadClose(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode int
		wantRsn  CloseReason
		wantSide InitiatingSide
	}{
		{"nil", nil, 0, CloseReasonUnknown, InitiatingSideUnknown},
		{"read_limit", websocket.ErrReadLimit, websocket.CloseMessageTooBig, CloseReasonMessageTooBig, InitiatingSideServer},
		{"client_1000", &websocket.CloseError{Code: websocket.CloseNormalClosure, Text: "SENTINEL_TRANSCRIPT_992"}, websocket.CloseNormalClosure, CloseReasonClientWSClose, InitiatingSideClient},
		{"client_1001", &websocket.CloseError{Code: websocket.CloseGoingAway, Text: "bye"}, websocket.CloseGoingAway, CloseReasonClientWSClose, InitiatingSideClient},
		{"abnormal_1006", &websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: "SENTINEL_RAW_ERR_TEXT_998"}, websocket.CloseAbnormalClosure, CloseReasonTransportEOF, InitiatingSideNetwork},
		{"io_eof", io.EOF, websocket.CloseAbnormalClosure, CloseReasonTransportEOF, InitiatingSideNetwork},
		{"unexpected_eof", io.ErrUnexpectedEOF, websocket.CloseAbnormalClosure, CloseReasonTransportEOF, InitiatingSideNetwork},
		{"net_err", &net.OpError{Op: "read", Net: "tcp", Err: errors.New("SENTINEL_RAW_ERR_TEXT_998")}, websocket.CloseAbnormalClosure, CloseReasonTransportError, InitiatingSideNetwork},
		{"unmapped", errors.New("SENTINEL_RAW_ERR_TEXT_998"), 0, CloseReasonUnknown, InitiatingSideUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, rsn, side := classifyReadClose(tc.err)
			if code != tc.wantCode || rsn != tc.wantRsn || side != tc.wantSide {
				t.Fatalf("classifyReadClose(%v) = (%d, %q, %q), want (%d, %q, %q)",
					tc.err, code, rsn, side, tc.wantCode, tc.wantRsn, tc.wantSide)
			}
		})
	}
}

func TestDiagnosticsPreUpgradeHTTPRejections(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(deps *fakeDeps, ts *httptest.Server) (*http.Request, func())
		wantStatus int
		wantReason CloseReason
		wantUser   string
	}{
		{
			name: "method_not_allowed",
			setup: func(_ *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/voice/ws", nil)
				return req, nil
			},
			wantStatus: http.StatusMethodNotAllowed,
			wantReason: CloseReasonHTTPMethodNotAllowed,
			wantUser:   "unauthenticated",
		},
		{
			name: "experiment_disabled",
			setup: func(deps *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				deps.SetEnabled(false)
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws", nil)
				return req, nil
			},
			wantStatus: http.StatusNotFound,
			wantReason: CloseReasonHTTPExperimentDisabled,
			wantUser:   "unauthenticated",
		},
		{
			name: "query_rejected",
			setup: func(_ *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws?token=abc", nil)
				return req, nil
			},
			wantStatus: http.StatusBadRequest,
			wantReason: CloseReasonHTTPQueryRejected,
			wantUser:   "unauthenticated",
		},
		{
			name: "origin_rejected",
			setup: func(_ *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws", nil)
				req.Header.Set("Origin", "https://evil.example.test")
				return req, nil
			},
			wantStatus: http.StatusForbidden,
			wantReason: CloseReasonHTTPOriginRejected,
			wantUser:   "unauthenticated",
		},
		{
			name: "unauthorized",
			setup: func(_ *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws", nil)
				req.Header.Set("Authorization", "Bearer invalid-token")
				return req, nil
			},
			wantStatus: http.StatusUnauthorized,
			wantReason: CloseReasonHTTPUnauthorized,
			wantUser:   "unauthenticated",
		},
		{
			name: "forbidden",
			setup: func(_ *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws", nil)
				req.Header.Set("Authorization", "Bearer agent-jwt")
				return req, nil
			},
			wantStatus: http.StatusForbidden,
			wantReason: CloseReasonHTTPForbidden,
			wantUser:   "unauthenticated",
		},
		{
			name: "upgrade_required",
			setup: func(_ *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws", nil)
				req.Header.Set("Authorization", "Bearer user:alice")
				return req, nil
			},
			wantStatus: http.StatusBadRequest,
			wantReason: CloseReasonHTTPUpgradeRequired,
			wantUser:   "alice",
		},
		{
			name: "subprotocol_unsupported",
			setup: func(_ *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws", nil)
				req.Header.Set("Authorization", "Bearer user:alice")
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				req.Header.Set("Sec-WebSocket-Version", "13")
				req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
				req.Header.Set("Sec-WebSocket-Protocol", "unknown.proto.v9")
				return req, nil
			},
			wantStatus: http.StatusBadRequest,
			wantReason: CloseReasonHTTPSubprotocolUnsupported,
			wantUser:   "alice",
		},
		{
			name: "concurrency_limit",
			setup: func(_ *fakeDeps, ts *httptest.Server) (*http.Request, func()) {
				// Hold the single allowed slot for alice.
				c, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
				if err != nil {
					t.Fatalf("first dial: %v", err)
				}
				req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws", nil)
				req.Header.Set("Authorization", "Bearer user:alice")
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				req.Header.Set("Sec-WebSocket-Version", "13")
				req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
				return req, func() { _ = c.Close() }
			},
			wantStatus: http.StatusTooManyRequests,
			wantReason: CloseReasonHTTPConcurrencyLimit,
			wantUser:   "alice",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, buf := newJSONLogDeps(t)
			cfg := DefaultConfig()
			cfg.MaxConcurrentConnsPerUser = 1
			ts, _ := startTestServer(t, deps, cfg)

			req, cleanup := tc.setup(deps, ts)
			if cleanup != nil {
				defer cleanup()
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			_ = resp.Body.Close()

			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			ref := resp.Header.Get(VoiceRefHeader)
			if !reConnRef.MatchString(ref) {
				t.Fatalf("%s header = %q, want vref-<26>", VoiceRefHeader, ref)
			}

			rec := waitForDiagRecord(t, buf, "voice.http.rejected", ref)
			assertDiagBaseFields(t, rec, ref)
			if rec["stage"] != string(DiagStageHTTPAdmit) {
				t.Errorf("stage = %v, want %q", rec["stage"], DiagStageHTTPAdmit)
			}
			if got, _ := rec["http_status"].(float64); int(got) != tc.wantStatus {
				t.Errorf("http_status = %v, want %d", rec["http_status"], tc.wantStatus)
			}
			if rec["close_reason"] != string(tc.wantReason) {
				t.Errorf("close_reason = %v, want %q", rec["close_reason"], tc.wantReason)
			}
			if rec["initiating_side"] != string(InitiatingSideServer) {
				t.Errorf("initiating_side = %v, want server", rec["initiating_side"])
			}
			if rec["user_id"] != tc.wantUser {
				t.Errorf("user_id = %v, want %q", rec["user_id"], tc.wantUser)
			}
		})
	}
}

func TestDiagnosticsUpgradeFailureHeaderAndUnknownStatus(t *testing.T) {
	deps, buf := newJSONLogDeps(t)
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	h := NewHandler(deps, cfg)

	req := httptest.NewRequest(http.MethodGet, "http://localhost/api/v1/voice/ws", nil)
	req.Header.Set("Authorization", "Bearer user:alice")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "99")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	ref := rr.Header().Get(VoiceRefHeader)
	if !reConnRef.MatchString(ref) {
		t.Fatalf("%s header = %q, want vref-<26>", VoiceRefHeader, ref)
	}
	rec := waitForDiagRecord(t, buf, "voice.http.rejected", ref)
	assertDiagBaseFields(t, rec, ref)
	if rec["stage"] != string(DiagStageWSUpgrade) {
		t.Errorf("stage = %v, want %q", rec["stage"], DiagStageWSUpgrade)
	}
	if rec["close_reason"] != string(CloseReasonHTTPUpgradeFailed) {
		t.Errorf("close_reason = %v, want %q", rec["close_reason"], CloseReasonHTTPUpgradeFailed)
	}
	if rec["http_status"] != "unknown" {
		t.Errorf("http_status = %v, want unknown", rec["http_status"])
	}
	if rec["initiating_side"] != string(InitiatingSideServer) {
		t.Errorf("initiating_side = %v, want server", rec["initiating_side"])
	}
	if rec["user_id"] != "alice" {
		t.Errorf("user_id = %v, want alice", rec["user_id"])
	}
}

func TestDiagnosticsPreHelloRefusalsAndEarlyLookup(t *testing.T) {
	cases := []struct {
		name       string
		cfgMod     func(*Config)
		depsMod    func(*fakeDeps)
		subprotos  []string
		clientFn   func(t *testing.T, conn *websocket.Conn)
		wantStage  DiagStage
		wantCode   int
		wantReason CloseReason
		wantSide   InitiatingSide
	}{
		{
			name:   "hello_timeout",
			cfgMod: func(c *Config) { c.HelloTimeout = 60 * time.Millisecond },
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				expectCloseCodeAndReason(t, conn, websocket.CloseNormalClosure, "hello_timeout")
			},
			wantStage:  DiagStageWSHelloRead,
			wantCode:   websocket.CloseNormalClosure,
			wantReason: CloseReasonHelloTimeout,
			wantSide:   InitiatingSideServer,
		},
		{
			name: "hello_read_limit",
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				huge := bytes.Repeat([]byte("a"), 128*1024+1024)
				_ = conn.WriteMessage(websocket.TextMessage, huge)
				expectCloseCode(t, conn, websocket.CloseMessageTooBig)
			},
			wantStage:  DiagStageWSHelloRead,
			wantCode:   websocket.CloseMessageTooBig,
			wantReason: CloseReasonMessageTooBig,
			wantSide:   InitiatingSideServer,
		},
		{
			name: "non_text_hello",
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				_ = conn.WriteMessage(websocket.BinaryMessage, []byte{1, 2, 3})
				expectCloseCode(t, conn, websocket.CloseProtocolError)
			},
			wantStage:  DiagStageWSHelloValidate,
			wantCode:   websocket.CloseProtocolError,
			wantReason: CloseReasonProtocolError,
			wantSide:   InitiatingSideServer,
		},
		{
			name: "invalid_hello_schema",
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"v":1,"type":"session.hello","bogus":true}`))
				expectCloseCode(t, conn, websocket.CloseProtocolError)
			},
			wantStage:  DiagStageWSHelloValidate,
			wantCode:   websocket.CloseProtocolError,
			wantReason: CloseReasonProtocolError,
			wantSide:   InitiatingSideServer,
		},
		{
			name: "first_message_not_hello",
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				writeControl(t, conn, voiceproto.SessionCloseMessage{
					V:    voiceproto.ProtocolVersion,
					Type: voiceproto.TypeSessionClose,
					Code: voiceproto.CloseCodeNormal,
				})
				expectCloseCode(t, conn, websocket.CloseProtocolError)
			},
			wantStage:  DiagStageWSHelloValidate,
			wantCode:   websocket.CloseProtocolError,
			wantReason: CloseReasonProtocolError,
			wantSide:   InitiatingSideServer,
		},
		{
			name:      "unnegotiated_time_zone",
			subprotos: []string{SubprotocolV1},
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				writeControl(t, conn, voiceproto.SessionHelloMessage{
					V:          voiceproto.ProtocolVersion,
					Type:       voiceproto.TypeSessionHello,
					ClientKind: voiceproto.ClientKindWeb,
					Audio:      voiceproto.DefaultAudioFormat(),
					TimeZone:   "America/Los_Angeles",
				})
				expectCloseCode(t, conn, websocket.CloseProtocolError)
			},
			wantStage:  DiagStageWSHelloValidate,
			wantCode:   websocket.CloseProtocolError,
			wantReason: CloseReasonProtocolError,
			wantSide:   InitiatingSideServer,
		},
		{
			name:    "pre_attach_standing_revoked",
			depsMod: func(d *fakeDeps) { d.SetStanding("alice", StandingRevoked) },
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				writeControl(t, conn, voiceproto.SessionHelloMessage{
					V:            voiceproto.ProtocolVersion,
					Type:         voiceproto.TypeSessionHello,
					ClientKind:   voiceproto.ClientKindWeb,
					Audio:        voiceproto.DefaultAudioFormat(),
					Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
				})
				se, code, reason := readErrorAndClose(t, conn)
				if code != WSCloseUnauthorized || reason != "unauthorized" || se.CloseReason != "unauthorized" {
					t.Fatalf("got err=%+v code=%d reason=%q", se, code, reason)
				}
			},
			wantStage:  DiagStageWSStandingCheck,
			wantCode:   WSCloseUnauthorized,
			wantReason: CloseReasonRevoked,
			wantSide:   InitiatingSideServer,
		},
		{
			name: "resume_missing",
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				writeControl(t, conn, voiceproto.SessionHelloMessage{
					V:            voiceproto.ProtocolVersion,
					Type:         voiceproto.TypeSessionHello,
					SessionID:    "vs_does_not_exist",
					ClientKind:   voiceproto.ClientKindWeb,
					Audio:        voiceproto.DefaultAudioFormat(),
					Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
				})
				expectCloseCodeAndReason(t, conn, websocket.ClosePolicyViolation, "session_not_found")
			},
			wantStage:  DiagStageWSSessionAttach,
			wantCode:   websocket.ClosePolicyViolation,
			wantReason: CloseReasonResumeMissing,
			wantSide:   InitiatingSideServer,
		},
		{
			name: "provider_unavailable",
			cfgMod: func(c *Config) {
				c.ProviderMode = ProviderModeGemini
				c.Gemini.CredentialLookup = nil
				c.SessionFactory = nil
			},
			clientFn: func(t *testing.T, conn *websocket.Conn) {
				writeControl(t, conn, voiceproto.SessionHelloMessage{
					V:            voiceproto.ProtocolVersion,
					Type:         voiceproto.TypeSessionHello,
					ClientKind:   voiceproto.ClientKindWeb,
					Audio:        voiceproto.DefaultAudioFormat(),
					Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
				})
				expectCloseCodeAndReason(t, conn, websocket.ClosePolicyViolation, "provider_error")
			},
			wantStage:  DiagStageWSSessionAttach,
			wantCode:   websocket.ClosePolicyViolation,
			wantReason: CloseReasonProviderUnavailable,
			wantSide:   InitiatingSideServer,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, buf := newJSONLogDeps(t)
			if tc.depsMod != nil {
				tc.depsMod(deps)
			}
			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeSimulator
			if tc.cfgMod != nil {
				tc.cfgMod(&cfg)
			}
			ts, _ := startTestServer(t, deps, cfg)

			dialer := websocket.Dialer{Subprotocols: tc.subprotos}
			conn, resp, err := dialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer func() { _ = conn.Close() }()

			ref := resp.Header.Get(VoiceRefHeader)
			if !reConnRef.MatchString(ref) {
				t.Fatalf("101 %s = %q, want vref-<26>", VoiceRefHeader, ref)
			}

			tc.clientFn(t, conn)

			rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
			assertDiagBaseFields(t, rec, ref)
			if rec["user_id"] != "alice" {
				t.Errorf("user_id = %v, want alice", rec["user_id"])
			}
			if rec["stage"] != string(tc.wantStage) {
				t.Errorf("stage = %v, want %q", rec["stage"], tc.wantStage)
			}
			if got, _ := rec["ws_close_code"].(float64); int(got) != tc.wantCode {
				t.Errorf("ws_close_code = %v, want %d", rec["ws_close_code"], tc.wantCode)
			}
			if rec["close_reason"] != string(tc.wantReason) {
				t.Errorf("close_reason = %v, want %q", rec["close_reason"], tc.wantReason)
			}
			if rec["initiating_side"] != string(tc.wantSide) {
				t.Errorf("initiating_side = %v, want %q", rec["initiating_side"], tc.wantSide)
			}
		})
	}
}

func TestDiagnosticsAllSix1008SplitReasons(t *testing.T) {
	t.Run("resume_missing", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		ts, _ := startTestServer(t, deps, DefaultConfig())
		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			SessionID:    "vs_missing_1008",
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		se, code, reason := readErrorAndClose(t, conn)
		if code != websocket.ClosePolicyViolation || reason != "session_not_found" {
			t.Fatalf("WS close = (%d, %q), want (1008, session_not_found)", code, reason)
		}
		if se.SupportRef != ref || se.CloseReason != string(CloseReasonResumeMissing) {
			t.Fatalf("session.error = %+v, want support_ref=%q close_reason=%q", se, ref, CloseReasonResumeMissing)
		}
		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["close_reason"] != string(CloseReasonResumeMissing) {
			t.Fatalf("log close_reason = %v, want %q", rec["close_reason"], CloseReasonResumeMissing)
		}
	})

	t.Run("provider_unavailable", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeGemini
		cfg.Gemini.CredentialLookup = nil
		ts, _ := startTestServer(t, deps, cfg)
		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		se, code, reason := readErrorAndClose(t, conn)
		if code != websocket.ClosePolicyViolation || reason != "provider_error" {
			t.Fatalf("WS close = (%d, %q), want (1008, provider_error)", code, reason)
		}
		if se.SupportRef != ref || se.CloseReason != string(CloseReasonProviderUnavailable) {
			t.Fatalf("session.error = %+v, want support_ref=%q close_reason=%q", se, ref, CloseReasonProviderUnavailable)
		}
		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["close_reason"] != string(CloseReasonProviderUnavailable) {
			t.Fatalf("log close_reason = %v, want %q", rec["close_reason"], CloseReasonProviderUnavailable)
		}
	})

	t.Run("input_rate_limit", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.MaxInputFramesPerSecond = 1
		cfg.MaxInputFramesBurst = 1
		fixedNow := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
		cfg.Clock = func() time.Time { return fixedNow }
		ts, _ := startTestServer(t, deps, cfg)

		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		writeControl(t, conn, voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       ready.Epoch,
			UtteranceID: "utt-rate",
			StreamID:    1,
			Trigger:     voiceproto.TriggerPTT,
			Audio:       voiceproto.DefaultAudioFormat(),
		})
		for seq := range uint64(3) {
			bin, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
				Version:  voiceproto.ProtocolVersion,
				Kind:     voiceproto.FrameKindInput,
				StreamID: 1,
				Epoch:    ready.Epoch,
				Sequence: seq,
				Payload:  make([]byte, 32),
			})
			_ = conn.WriteMessage(websocket.BinaryMessage, bin)
		}
		se, code, reason := readErrorAndClose(t, conn)
		if code != websocket.ClosePolicyViolation || reason != "policy_violation" {
			t.Fatalf("WS close = (%d, %q), want (1008, policy_violation)", code, reason)
		}
		if se.SupportRef != ref || se.CloseReason != string(CloseReasonInputRateLimit) {
			t.Fatalf("session.error = %+v, want close_reason=%q", se, CloseReasonInputRateLimit)
		}
		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["close_reason"] != string(CloseReasonInputRateLimit) {
			t.Fatalf("log close_reason = %v, want %q", rec["close_reason"], CloseReasonInputRateLimit)
		}
	})

	t.Run("control_rate_limit", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.MaxControlMessagesPerSecond = 1
		cfg.MaxControlMessagesBurst = 1
		fixedNow := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
		cfg.Clock = func() time.Time { return fixedNow }
		ts, _ := startTestServer(t, deps, cfg)

		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		for range 3 {
			writeControl(t, conn, voiceproto.ActivityUpdateMessage{
				V:        voiceproto.ProtocolVersion,
				Type:     voiceproto.TypeActivityUpdate,
				Epoch:    ready.Epoch,
				Presence: voiceproto.PresenceActive,
			})
		}
		se, code, reason := readErrorAndClose(t, conn)
		if code != websocket.ClosePolicyViolation || reason != "policy_violation" {
			t.Fatalf("WS close = (%d, %q), want (1008, policy_violation)", code, reason)
		}
		if se.SupportRef != ref || se.CloseReason != string(CloseReasonControlRateLimit) {
			t.Fatalf("session.error = %+v, want close_reason=%q", se, CloseReasonControlRateLimit)
		}
		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["close_reason"] != string(CloseReasonControlRateLimit) {
			t.Fatalf("log close_reason = %v, want %q", rec["close_reason"], CloseReasonControlRateLimit)
		}
	})

	t.Run("duration_limit_on_audio_frame", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.MaxUtteranceDuration = 100 * time.Millisecond
		var mu sync.Mutex
		now := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
		cfg.Clock = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		ts, _ := startTestServer(t, deps, cfg)

		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		writeControl(t, conn, voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       ready.Epoch,
			UtteranceID: "utt-dur",
			StreamID:    1,
			Trigger:     voiceproto.TriggerPTT,
			Audio:       voiceproto.DefaultAudioFormat(),
		})
		// Send one valid frame so input.start is processed before advancing clock.
		f0, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version:  voiceproto.ProtocolVersion,
			Kind:     voiceproto.FrameKindInput,
			StreamID: 1,
			Epoch:    ready.Epoch,
			Sequence: 0,
			Payload:  make([]byte, 32),
		})
		if err := conn.WriteMessage(websocket.BinaryMessage, f0); err != nil {
			t.Fatalf("write f0: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
		mu.Lock()
		now = now.Add(500 * time.Millisecond)
		mu.Unlock()
		f1, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version:  voiceproto.ProtocolVersion,
			Kind:     voiceproto.FrameKindInput,
			StreamID: 1,
			Epoch:    ready.Epoch,
			Sequence: 1,
			Payload:  make([]byte, 32),
		})
		_ = conn.WriteMessage(websocket.BinaryMessage, f1)

		se, code, reason := readErrorAndClose(t, conn)
		if code != websocket.ClosePolicyViolation || reason != "policy_violation" {
			t.Fatalf("WS close = (%d, %q), want (1008, policy_violation)", code, reason)
		}
		if se.SupportRef != ref || se.CloseReason != string(CloseReasonDurationLimit) {
			t.Fatalf("session.error = %+v, want close_reason=%q", se, CloseReasonDurationLimit)
		}
		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["close_reason"] != string(CloseReasonDurationLimit) {
			t.Fatalf("log close_reason = %v, want %q", rec["close_reason"], CloseReasonDurationLimit)
		}
	})

	t.Run("size_limit", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.MaxUtteranceBytes = 64
		ts, _ := startTestServer(t, deps, cfg)

		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		writeControl(t, conn, voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       ready.Epoch,
			UtteranceID: "utt-size",
			StreamID:    1,
			Trigger:     voiceproto.TriggerPTT,
			Audio:       voiceproto.DefaultAudioFormat(),
		})
		big, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version:  voiceproto.ProtocolVersion,
			Kind:     voiceproto.FrameKindInput,
			StreamID: 1,
			Epoch:    ready.Epoch,
			Sequence: 0,
			Payload:  make([]byte, 128),
		})
		_ = conn.WriteMessage(websocket.BinaryMessage, big)

		se, code, reason := readErrorAndClose(t, conn)
		if code != websocket.ClosePolicyViolation || reason != "policy_violation" {
			t.Fatalf("WS close = (%d, %q), want (1008, policy_violation)", code, reason)
		}
		if se.SupportRef != ref || se.CloseReason != string(CloseReasonSizeLimit) {
			t.Fatalf("session.error = %+v, want close_reason=%q", se, CloseReasonSizeLimit)
		}
		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["close_reason"] != string(CloseReasonSizeLimit) {
			t.Fatalf("log close_reason = %v, want %q", rec["close_reason"], CloseReasonSizeLimit)
		}
	})
}

func TestDiagnosticsAllThree4401StandingPrivacy(t *testing.T) {
	cases := []struct {
		name           string
		standing       StandingResult
		wantInternalCR CloseReason
	}{
		{"expired", StandingTokenExpired, CloseReasonExpired},
		{"revoked", StandingRevoked, CloseReasonRevoked},
		{"verification_unavailable", StandingError, CloseReasonVerificationUnavailable},
	}

	var diagWireErrors []voiceproto.SessionErrorMessage
	for _, tc := range cases {
		t.Run("diag_v1_"+tc.name, func(t *testing.T) {
			deps, buf := newJSONLogDeps(t)
			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeSimulator
			cfg.RecheckInterval = 20 * time.Millisecond
			ts, _ := startTestServer(t, deps, cfg)

			conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer func() { _ = conn.Close() }()
			ref := resp.Header.Get(VoiceRefHeader)

			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V:            voiceproto.ProtocolVersion,
				Type:         voiceproto.TypeSessionHello,
				ClientKind:   voiceproto.ClientKindWeb,
				Audio:        voiceproto.DefaultAudioFormat(),
				Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
			})
			_ = readControl(t, conn).(voiceproto.SessionReadyMessage)

			deps.SetStanding("alice", tc.standing)

			se, _, code, reason := readRawErrorAndClose(t, conn)
			if code != WSCloseUnauthorized {
				t.Fatalf("WS close code = %d, want %d", code, WSCloseUnauthorized)
			}
			if reason != "unauthorized" {
				t.Fatalf("WS close reason = %q, want unauthorized", reason)
			}
			if se.Code != voiceproto.ErrCodeUnauthorized {
				t.Fatalf("session.error code = %q, want unauthorized", se.Code)
			}
			if se.Message != "unauthorized" {
				t.Fatalf("session.error message = %q, want unauthorized", se.Message)
			}
			// Privacy invariant: wire close_reason MUST always be "unauthorized".
			if se.CloseReason != "unauthorized" {
				t.Fatalf("session.error close_reason = %q, want unauthorized (must not leak %q)", se.CloseReason, tc.wantInternalCR)
			}
			if se.SupportRef != ref {
				t.Fatalf("session.error support_ref = %q, want %q", se.SupportRef, ref)
			}
			diagWireErrors = append(diagWireErrors, se)

			rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
			if rec["close_reason"] != string(tc.wantInternalCR) {
				t.Fatalf("internal Hub log close_reason = %v, want %q", rec["close_reason"], tc.wantInternalCR)
			}
			if rec["initiating_side"] != string(InitiatingSideServer) {
				t.Fatalf("initiating_side = %v, want server", rec["initiating_side"])
			}
		})
	}

	// For diag_v1 peers, only support_ref may differ across the three 4401 outcomes.
	if len(diagWireErrors) == 3 {
		base := diagWireErrors[0]
		for i := 1; i < len(diagWireErrors); i++ {
			other := diagWireErrors[i]
			if other.Code != base.Code || other.Message != base.Message || other.CloseReason != base.CloseReason || other.Recoverable != base.Recoverable {
				t.Fatalf("diag_v1 4401 wire errors differ beyond support_ref: [0]=%+v [%d]=%+v", base, i, other)
			}
		}
	}

	// For unnegotiated peers, raw wire session.error frames MUST be byte-identical across all three 4401 outcomes.
	var unnegotiatedRaw [][]byte
	for _, tc := range cases {
		t.Run("legacy_identical_"+tc.name, func(t *testing.T) {
			deps, _ := newJSONLogDeps(t)
			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeSimulator
			cfg.RecheckInterval = 20 * time.Millisecond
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

			deps.SetStanding("alice", tc.standing)

			se, raw, code, reason := readRawErrorAndClose(t, conn)
			if code != WSCloseUnauthorized || reason != "unauthorized" || se.Message != "unauthorized" {
				t.Fatalf("got err=%+v code=%d reason=%q", se, code, reason)
			}
			unnegotiatedRaw = append(unnegotiatedRaw, raw)
		})
	}
	if len(unnegotiatedRaw) == 3 {
		for i := 1; i < len(unnegotiatedRaw); i++ {
			if !bytes.Equal(unnegotiatedRaw[0], unnegotiatedRaw[i]) {
				t.Fatalf("unnegotiated 4401 wire frames are not byte-identical:\n[0]=%s\n[%d]=%s", unnegotiatedRaw[0], i, unnegotiatedRaw[i])
			}
		}
	}
}

func TestDiagnosticsInitiatingSides(t *testing.T) {
	t.Run("client_session_close", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		ts, _ := startTestServer(t, deps, cfg)

		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		writeControl(t, conn, voiceproto.SessionCloseMessage{
			V:     voiceproto.ProtocolVersion,
			Type:  voiceproto.TypeSessionClose,
			Epoch: ready.Epoch,
			Code:  voiceproto.CloseCodeClientExit,
		})
		expectCloseCode(t, conn, websocket.CloseNormalClosure)

		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["initiating_side"] != string(InitiatingSideClient) {
			t.Fatalf("initiating_side = %v, want client", rec["initiating_side"])
		}
		if rec["close_reason"] != string(CloseReasonClientClose) {
			t.Fatalf("close_reason = %v, want client_close", rec["close_reason"])
		}
		if rec["clean_close"] != true || rec["closed_by_server"] != false {
			t.Fatalf("clean_close=%v closed_by_server=%v, want true/false", rec["clean_close"], rec["closed_by_server"])
		}
	})

	t.Run("client_ws_close_frame", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		ts, _ := startTestServer(t, deps, cfg)

		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		_ = readControl(t, conn).(voiceproto.SessionReadyMessage)

		// Send a raw WS close frame without session.close.
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, "client_navigated"),
			time.Now().Add(time.Second),
		)
		_ = conn.Close()

		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["initiating_side"] != string(InitiatingSideClient) {
			t.Fatalf("initiating_side = %v, want client", rec["initiating_side"])
		}
		if rec["close_reason"] != string(CloseReasonClientWSClose) {
			t.Fatalf("close_reason = %v, want client_ws_close", rec["close_reason"])
		}
		if got, _ := rec["ws_close_code"].(float64); int(got) != websocket.CloseNormalClosure {
			t.Fatalf("ws_close_code = %v, want 1000", rec["ws_close_code"])
		}
	})

	t.Run("network_abrupt_drop", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		ts, _ := startTestServer(t, deps, cfg)

		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		_ = readControl(t, conn).(voiceproto.SessionReadyMessage)

		// Abruptly close underlying TCP socket with no WS close frame.
		_ = conn.NetConn().Close()

		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["initiating_side"] != string(InitiatingSideNetwork) {
			t.Fatalf("initiating_side = %v, want network", rec["initiating_side"])
		}
		if rec["close_reason"] != string(CloseReasonTransportEOF) && rec["close_reason"] != string(CloseReasonTransportError) {
			t.Fatalf("close_reason = %v, want transport_eof or transport_error", rec["close_reason"])
		}
		if got, _ := rec["ws_close_code"].(float64); int(got) != websocket.CloseAbnormalClosure {
			t.Fatalf("ws_close_code = %v, want 1006", rec["ws_close_code"])
		}
	})

	t.Run("server_idle_timeout", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.IdleTimeout = 50 * time.Millisecond
		ts, _ := startTestServer(t, deps, cfg)

		conn, resp, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
		expectCloseCodeAndReason(t, conn, websocket.CloseNormalClosure, string(voiceproto.CloseCodeIdleTimeout))

		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["initiating_side"] != string(InitiatingSideServer) {
			t.Fatalf("initiating_side = %v, want server", rec["initiating_side"])
		}
		if rec["close_reason"] != string(CloseReasonIdleTimeout) {
			t.Fatalf("close_reason = %v, want idle_timeout", rec["close_reason"])
		}
		if rec["closed_by_server"] != true || rec["clean_close"] != false {
			t.Fatalf("closed_by_server=%v clean_close=%v, want true/false", rec["closed_by_server"], rec["clean_close"])
		}
	})

	t.Run("server_context_canceled", func(t *testing.T) {
		deps, buf := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		h := NewHandler(deps, cfg)

		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.ServeHTTP(w, r.WithContext(reqCtx))
		}))
		defer ts.Close()

		conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		ref := resp.Header.Get(VoiceRefHeader)

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		_ = readControl(t, conn).(voiceproto.SessionReadyMessage)

		// Cancel the Hub's request context while the connection is active.
		cancelReq()

		rec := waitForDiagRecord(t, buf, "voice.conn.closed", ref)
		if rec["initiating_side"] != string(InitiatingSideServer) {
			t.Fatalf("initiating_side = %v, want server", rec["initiating_side"])
		}
		if rec["close_reason"] != string(CloseReasonServerShutdown) {
			t.Fatalf("close_reason = %v, want server_shutdown", rec["close_reason"])
		}
		if rec["closed_by_server"] != true {
			t.Fatalf("closed_by_server = %v, want true", rec["closed_by_server"])
		}
		if got, _ := rec["ws_close_code"].(float64); int(got) != websocket.CloseGoingAway {
			t.Fatalf("ws_close_code = %v, want 1001", rec["ws_close_code"])
		}
	})

	t.Run("unknown_fallback", func(t *testing.T) {
		buf := &syncLogBuffer{}
		logger := slog.New(slog.NewJSONHandler(buf, nil))
		tracker := newConnDiagTracker(logger, time.Now)
		tracker.LogClose()
		rec := waitForDiagRecord(t, buf, "voice.conn.closed", tracker.ConnRef())
		if rec["initiating_side"] != string(InitiatingSideUnknown) || rec["close_reason"] != string(CloseReasonUnknown) {
			t.Fatalf("got side=%v reason=%v, want unknown/unknown", rec["initiating_side"], rec["close_reason"])
		}
	})
}

func TestDiagnosticsReconnectPriorConnRef(t *testing.T) {
	deps, buf := newJSONLogDeps(t)
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	ts, _ := startTestServer(t, deps, cfg)

	// Connection 1.
	c1, resp1, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	ref1 := resp1.Header.Get(VoiceRefHeader)
	writeControl(t, c1, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
	})
	ready1 := readControl(t, c1).(voiceproto.SessionReadyMessage)
	if !ready1.DiagV1 || ready1.SupportRef != ref1 {
		t.Fatalf("ready1 = %+v, want diag_v1=true support_ref=%q", ready1, ref1)
	}

	// Connection 2 resumes the same session (superseding c1).
	c2, resp2, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	defer func() { _ = c2.Close() }()
	ref2 := resp2.Header.Get(VoiceRefHeader)
	if ref1 == ref2 {
		t.Fatalf("expected distinct conn_ref on reconnect, both %q", ref1)
	}
	writeControl(t, c2, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		SessionID:    ready1.SessionID,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
	})
	ready2 := readControl(t, c2).(voiceproto.SessionReadyMessage)
	if !ready2.DiagV1 || ready2.SupportRef != ref2 {
		t.Fatalf("ready2 = %+v, want diag_v1=true support_ref=%q", ready2, ref2)
	}

	// Verify c1 logged superseded and c2 logged prior_conn_ref == ref1.
	closed1 := waitForDiagRecord(t, buf, "voice.conn.closed", ref1)
	if closed1["close_reason"] != string(CloseReasonSuperseded) {
		t.Fatalf("c1 close_reason = %v, want superseded", closed1["close_reason"])
	}
	readyRec2 := waitForDiagRecord(t, buf, "voice.conn.ready", ref2)
	if readyRec2["prior_conn_ref"] != ref1 {
		t.Fatalf("c2 ready prior_conn_ref = %v, want %q", readyRec2["prior_conn_ref"], ref1)
	}
	if readyRec2["resumed"] != true {
		t.Fatalf("c2 ready resumed = %v, want true", readyRec2["resumed"])
	}

	_ = c1.Close()
	_ = c2.NetConn().Close()
	closed2 := waitForDiagRecord(t, buf, "voice.conn.closed", ref2)
	if closed2["prior_conn_ref"] != ref1 {
		t.Fatalf("c2 closed prior_conn_ref = %v, want %q", closed2["prior_conn_ref"], ref1)
	}
}

func TestDiagnosticsOldPeerStrictDisallowUnknownFields(t *testing.T) {
	// Strict legacy schemas lacking diag_v1, support_ref, close_reason, speech_failed_reason.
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

	decodeStrict := func(t *testing.T, raw []byte, dst any) {
		t.Helper()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			t.Fatalf("strict legacy decode failed on %s: %v", string(raw), err)
		}
		for _, forbidden := range []string{"diag_v1", "support_ref", "close_reason", "speech_failed_reason"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("legacy envelope unexpectedly contained %q: %s", forbidden, string(raw))
			}
		}
	}

	t.Run("old_client_ready_and_4401_error", func(t *testing.T) {
		deps, _ := newJSONLogDeps(t)
		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.RecheckInterval = 20 * time.Millisecond
		ts, _ := startTestServer(t, deps, cfg)

		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		// Old client does NOT request diag_v1.
		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindCLI,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, rawReady, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ready: %v", err)
		}
		var lr legacySessionReady
		decodeStrict(t, rawReady, &lr)

		deps.SetStanding("alice", StandingRevoked)
		_, rawErr, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read error: %v", err)
		}
		var le legacySessionError
		decodeStrict(t, rawErr, &le)
	})

	t.Run("old_client_1008_error", func(t *testing.T) {
		deps, _ := newJSONLogDeps(t)
		ts, _ := startTestServer(t, deps, DefaultConfig())

		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			SessionID:  "vs_old_peer_missing",
			ClientKind: voiceproto.ClientKindCLI,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, rawErr, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read error: %v", err)
		}
		var le legacySessionError
		decodeStrict(t, rawErr, &le)
	})
}

func TestDiagnosticsSentinelLeakBoundary(t *testing.T) {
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

	deps, buf := newJSONLogDeps(t)
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.MaxUtteranceBytes = 16
	ts, _ := startTestServer(t, deps, cfg)

	// 1. Pre-upgrade rejection with sentinel in query and auth header.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/voice/ws?q=SENTINEL_PROMPT_993", nil)
	req.Header.Set("Authorization", "Bearer SENTINEL_API_KEY_996")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http query reject: %v", err)
	}
	_ = resp.Body.Close()

	// 2. Invalid hello containing sentinel device label.
	cInvalid, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("dial invalid hello: %v", err)
	}
	_ = cInvalid.WriteMessage(websocket.TextMessage, []byte(`{"v":1,"type":"session.hello","extra":"SENTINEL_DEVICE_LABEL_USB_MIC_995"}`))
	expectCloseCode(t, cInvalid, websocket.CloseProtocolError)
	_ = cInvalid.Close()

	// 3. Size-limit 1008 with sentinel audio PCM bytes (capture raw wire bytes).
	cAudio, respAudio, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("dial audio: %v", err)
	}
	writeControl(t, cAudio, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
	})
	ready := readControl(t, cAudio).(voiceproto.SessionReadyMessage)
	writeControl(t, cAudio, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       ready.Epoch,
		UtteranceID: "utt-sentinel",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	frameBytes, _ := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version:  voiceproto.ProtocolVersion,
		Kind:     voiceproto.FrameKindInput,
		StreamID: 1,
		Epoch:    ready.Epoch,
		Sequence: 0,
		Payload:  []byte("SENTINEL_AUDIO_PCM_991_extra_bytes"),
	})
	_ = cAudio.WriteMessage(websocket.BinaryMessage, frameBytes)
	se, rawWire1, _, closeText := readRawErrorAndClose(t, cAudio)
	_ = cAudio.Close()
	if se.CloseReason != string(CloseReasonSizeLimit) {
		t.Fatalf("audio size limit close_reason = %q, want %q", se.CloseReason, CloseReasonSizeLimit)
	}
	audioRec := waitForDiagRecord(t, buf, "voice.conn.closed", respAudio.Header.Get(VoiceRefHeader))
	if audioRec["close_reason"] != string(CloseReasonSizeLimit) {
		t.Fatalf("audio log close_reason = %v, want %q", audioRec["close_reason"], CloseReasonSizeLimit)
	}

	// 4. Client WS close frame containing sentinel transcript (flows through classifyReadClose).
	cClose, respClose, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("dial client close: %v", err)
	}
	writeControl(t, cClose, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	_ = readControl(t, cClose).(voiceproto.SessionReadyMessage)
	_ = cClose.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "SENTINEL_TRANSCRIPT_992"),
		time.Now().Add(time.Second),
	)
	_ = cClose.Close()
	closeRec := waitForDiagRecord(t, buf, "voice.conn.closed", respClose.Header.Get(VoiceRefHeader))
	if closeRec["close_reason"] != string(CloseReasonClientWSClose) {
		t.Fatalf("client close log close_reason = %v, want %q", closeRec["close_reason"], CloseReasonClientWSClose)
	}

	// 5. Internal AttachOrCreate error containing sentinel provider URL, reply body, and raw error text.
	depsErr, bufErr := newJSONLogDeps(t)
	cfgErr := DefaultConfig()
	cfgErr.ProviderMode = ProviderModeGemini
	cfgErr.Gemini.CredentialLookup = func(context.Context) (string, error) { return "SENTINEL_API_KEY_996", nil }
	cfgErr.Gemini.EndpointURL = "wss://SENTINEL_PROVIDER_URL_997.example.test/ws"
	depsErr.admit = nil
	dirErrDeps := &dirFaultDeps{
		fakeDeps: depsErr,
		dirErr:   errors.New("SENTINEL_RAW_ERR_TEXT_998 SENTINEL_REPLY_BODY_994 SENTINEL_PROVIDER_URL_997"),
	}
	tsErr, _ := startTestServer(t, dirErrDeps, cfgErr)
	cErr, respErr, err := websocket.DefaultDialer.Dial(wsURL(tsErr), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("dial internal err: %v", err)
	}
	writeControl(t, cErr, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
	})
	seErr, rawWire2, _, closeTextErr := readRawErrorAndClose(t, cErr)
	_ = cErr.Close()
	if seErr.CloseReason != string(CloseReasonInternalError) {
		t.Fatalf("internal err wire close_reason = %q, want %q", seErr.CloseReason, CloseReasonInternalError)
	}
	errRec := waitForDiagRecord(t, bufErr, "voice.conn.closed", respErr.Header.Get(VoiceRefHeader))
	if errRec["close_reason"] != string(CloseReasonInternalError) {
		t.Fatalf("internal err log close_reason = %v, want %q", errRec["close_reason"], CloseReasonInternalError)
	}

	// 6. Verify classifyReadClose directly on sentinel-bearing transport and unmapped errors.
	_, r1, _ := classifyReadClose(&net.OpError{Op: "read", Net: "tcp", Err: errors.New("SENTINEL_RAW_ERR_TEXT_998")})
	if r1 != CloseReasonTransportError {
		t.Fatalf("classifyReadClose(net.OpError) = %q, want %q", r1, CloseReasonTransportError)
	}
	_, r2, _ := classifyReadClose(errors.New("SENTINEL_RAW_ERR_TEXT_998"))
	if r2 != CloseReasonUnknown {
		t.Fatalf("classifyReadClose(unmapped) = %q, want %q", r2, CloseReasonUnknown)
	}

	combined := buf.String() + "\n" + bufErr.String() + "\n" +
		string(rawWire1) + "\n" + closeText + "\n" +
		string(rawWire2) + "\n" + closeTextErr + "\n" +
		string(r1) + "\n" + string(r2)

	for _, canary := range sentinels {
		if strings.Contains(combined, canary) {
			t.Fatalf("sentinel leak detected: %q appeared in Hub logs or raw wire frames", canary)
		}
	}
}

type dirFaultDeps struct {
	*fakeDeps
	dirErr error
}

func (d *dirFaultDeps) ListAuthorizedDirectory(_ context.Context, _ AuthSnapshot) ([]voiceproto.DirectoryAgent, error) {
	return nil, d.dirErr
}

// TestConnDiagTracker_ConcurrentEmittersKeepSeqOrder guards against seq being
// allocated before the log write is serialized: concurrent emitters must reach
// the logger in strictly increasing seq order.
func TestConnDiagTracker_ConcurrentEmittersKeepSeqOrder(t *testing.T) {
	buf := &syncLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(buf, nil))
	d := newConnDiagTracker(logger, nil)

	const workers, perWorker = 8, 200
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if i%2 == 0 {
					d.LogTurnAdmitted("turn")
				} else {
					d.LogReplyWakeReceived("reply")
				}
			}
		}()
	}
	wg.Wait()

	logs := parseDiagLogs(t, buf)
	if len(logs) != workers*perWorker {
		t.Fatalf("log count = %d, want %d", len(logs), workers*perWorker)
	}
	var prevSeq, prevElapsed float64
	for _, r := range logs {
		seq, _ := r["seq"].(float64)
		if seq <= prevSeq {
			t.Fatalf("non-monotonic seq: %v after %v", seq, prevSeq)
		}
		prevSeq = seq
		if el, _ := r["elapsed_ms"].(float64); el < prevElapsed {
			t.Fatalf("decreasing elapsed_ms: %v after %v", el, prevElapsed)
		} else {
			prevElapsed = el
		}
	}
}
