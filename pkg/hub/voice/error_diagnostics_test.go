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
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/gorilla/websocket"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stubDiagnosticProvider struct {
	planFn    func(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error)
	respondFn func(ctx context.Context, callID string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error)
	synthFn   func(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error)
}

func (p *stubDiagnosticProvider) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	if p.planFn != nil {
		return p.planFn(ctx, req)
	}
	return voiceproto.ProviderPlan{}, nil
}

func (p *stubDiagnosticProvider) RespondToReceipt(ctx context.Context, callID string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	if p.respondFn != nil {
		return p.respondFn(ctx, callID, receipt)
	}
	return voiceproto.SpokenResponse{Text: "Sent to build-agent.", FrameCount: 1}, nil
}

func (p *stubDiagnosticProvider) SynthesizeSpeech(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	if p.synthFn != nil {
		return p.synthFn(ctx, refID, text, format, frameCount)
	}
	return [][]byte{make([]byte, format.BytesPerFrame())}, nil
}

type stubDiagnosticDispatcher struct {
	receipt voiceproto.DispatchReceipt
	err     error
}

func (d *stubDiagnosticDispatcher) ResolveTarget(_ context.Context, _ voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied, Reason: "not implemented"}, nil
}

func (d *stubDiagnosticDispatcher) Dispatch(_ context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	rec := d.receipt
	if rec.RequestID == "" {
		rec.RequestID = req.RequestID
	}
	return rec, d.err
}

func (d *stubDiagnosticDispatcher) Reconcile(_ context.Context, requestID string) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{RequestID: requestID, Outcome: voiceproto.ToolOutcomeUnknown}, nil
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

func TestClassifyProviderErrorCause(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want ProviderErrorCause
	}{
		{name: "nil", err: nil, want: ProviderCauseUnknown},
		{name: "deadline_exceeded", err: fmt.Errorf("raw secret: %w", context.DeadlineExceeded), want: ProviderCauseTimeout},
		{name: "net_timeout", err: fmt.Errorf("raw: %w", timeoutNetErr{}), want: ProviderCauseTimeout},
		{name: "canceled", err: fmt.Errorf("raw: %w", context.Canceled), want: ProviderCauseCanceled},
		{name: "rate_limited", err: errProviderTurnRateLimited, want: ProviderCauseRateLimited},
		{name: "turn_busy", err: errTurnBusy, want: ProviderCauseRateLimited},
		{name: "missing_credentials", err: fmt.Errorf("key=sk-123: %w", gemini.ErrMissingCredentials), want: ProviderCauseAuthFailed},
		{name: "ws_policy_violation", err: &websocket.CloseError{Code: websocket.ClosePolicyViolation, Text: "invalid api key"}, want: ProviderCauseAuthFailed},
		{name: "invalid_provider_response", err: fmt.Errorf("raw payload: %w", voiceproto.ErrInvalidProviderResponse), want: ProviderCauseInvalidResponse},
		{name: "unexpected_tool_call", err: fmt.Errorf("raw payload: %w", gemini.ErrUnexpectedToolCall), want: ProviderCauseUnexpectedToolCall},
		{name: "empty_receipt", err: fmt.Errorf("%w: %w: raw", voiceproto.ErrInvalidProviderResponse, voiceproto.ErrEmptyReceiptResponse), want: ProviderCauseEmptyReceipt},
		{name: "read_disabled", err: fmt.Errorf("%w: %w", voiceproto.ErrInvalidProviderResponse, voiceproto.ErrReadDisabled), want: ProviderCauseReadDisabled},
		{name: "audio_missing", err: fmt.Errorf("raw: %w", gemini.ErrReceiptAudioMissing), want: ProviderCauseAudioMissing},
		{name: "invariant_suppressed", err: fmt.Errorf("raw: %w: canonical synthesizer: x", gemini.ErrReceiptInvariantSuppressed), want: ProviderCauseInvariantSuppressed},
		{name: "json_syntax_error", err: &json.SyntaxError{Offset: 12}, want: ProviderCauseInvalidResponse},
		{name: "provider_unavailable", err: voiceproto.ErrProviderUnavailable, want: ProviderCauseProviderUnavailable},
		{name: "speech_unavailable", err: gemini.ErrSpeechUnavailable, want: ProviderCauseProviderUnavailable},
		{name: "eof", err: io.ErrUnexpectedEOF, want: ProviderCauseProviderUnavailable},
		{name: "ws_going_away", err: &websocket.CloseError{Code: websocket.CloseGoingAway, Text: "restarting"}, want: ProviderCauseProviderUnavailable},
		{name: "net_op_error", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, want: ProviderCauseProviderUnavailable},
		{name: "unclassified_raw_error", err: errors.New("secret-provider-body-should-not-leak"), want: ProviderCauseUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyProviderErrorCause(tc.err); got != tc.want {
				t.Fatalf("classifyProviderErrorCause(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestSanitizeProviderStage(t *testing.T) {
	for _, stage := range []voiceproto.ErrorStage{
		voiceproto.ErrorStagePlanning,
		voiceproto.ErrorStageDispatch,
		voiceproto.ErrorStageReceiptResponse,
		voiceproto.ErrorStageSpeechSynthesis,
		voiceproto.ErrorStageTurnBusy,
	} {
		if got := sanitizeProviderStage(stage); got != string(stage) {
			t.Fatalf("sanitizeProviderStage(%q) = %q, want %q", stage, got, stage)
		}
	}
	if got := sanitizeProviderStage(voiceproto.ErrorStage("raw-secret-stage")); got != "unknown" {
		t.Fatalf("sanitizeProviderStage(invalid) = %q, want %q", got, "unknown")
	}
}

func TestHandlerPostReadyProviderErrorStagesAndSanitizedLogging(t *testing.T) {
	const (
		rawSecret     = "sk-live-super-secret-999"
		rawTranscript = "deploy production database immediately"
		rawPayload    = "RAW_PROVIDER_JSON_PAYLOAD_XYZ"
		rawAudioTag   = "PCM16_AUDIO_BYTES_MARKER"
	)

	dialDiagWS := func(t *testing.T, ts *httptest.Server, token string) *websocket.Conn {
		t.Helper()
		hdr := http.Header{}
		hdr.Set("Origin", ts.URL)
		hdr.Set("Authorization", "Bearer "+token)
		hdr.Set("Sec-WebSocket-Protocol", SubprotocolV1)
		conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), hdr)
		if err != nil {
			t.Fatalf("dial voice ws: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}

	sendCommittedUtterance := func(t *testing.T, conn *websocket.Conn, epoch uint64, uttID string, streamID uint32) {
		t.Helper()
		writeControl(t, conn, voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       epoch,
			UtteranceID: uttID,
			StreamID:    streamID,
			Trigger:     voiceproto.TriggerPTT,
			Audio:       voiceproto.DefaultAudioFormat(),
		})
		writeControl(t, conn, voiceproto.InputEndMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputEnd,
			Epoch:       epoch,
			UtteranceID: uttID,
			StreamID:    streamID,
			Disposition: voiceproto.InputDispositionCommit,
			Reason:      voiceproto.InputEndRelease,
		})
	}

	assertNoRawLeak := func(t *testing.T, surface, content string) {
		t.Helper()
		for _, forbidden := range []string{rawSecret, rawTranscript, rawPayload, rawAudioTag} {
			if strings.Contains(content, forbidden) {
				t.Fatalf("%s leaked forbidden sensitive token %q:\n%s", surface, forbidden, content)
			}
		}
	}

	parseLogMsg := func(t *testing.T, logText, wantMsg string) map[string]any {
		t.Helper()
		for _, line := range strings.Split(strings.TrimSpace(logText), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				continue
			}
			if rec["msg"] == wantMsg {
				return rec
			}
		}
		t.Fatalf("expected %q log record, got:\n%s", wantMsg, logText)
		return nil
	}

	parseProviderErrorLog := func(t *testing.T, logText string) map[string]any {
		t.Helper()
		return parseLogMsg(t, logText, "voice provider error")
	}

	t.Run("planning_failure_vs_post_acceptance_speech_failure", func(t *testing.T) {
		// 1. Planning failure
		planLogs := &syncLogBuffer{}
		planDeps := newFakeDeps()
		planDeps.logger = slog.New(slog.NewJSONHandler(planLogs, nil))
		planProvider := &stubDiagnosticProvider{
			planFn: func(_ context.Context, _ voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
				return voiceproto.ProviderPlan{}, fmt.Errorf(
					"upstream failed secret=%s transcript=%q payload=%s audio=%s: %w",
					rawSecret, rawTranscript, rawPayload, rawAudioTag, context.DeadlineExceeded,
				)
			},
		}
		planSrv, _ := startTestServer(t, planDeps, Config{
			SessionFactory: func(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session {
				cfg.SessionID = sessionID
				return voiceproto.NewSession(planProvider, &stubDiagnosticDispatcher{}, cfg)
			},
		})

		planConn := dialDiagWS(t, planSrv, "user:alice")

		writeControl(t, planConn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		planReady := readControl(t, planConn).(voiceproto.SessionReadyMessage)
		sendCommittedUtterance(t, planConn, planReady.Epoch, "utt_plan_1", 1)

		planErrMsg, ok := readControl(t, planConn).(voiceproto.SessionErrorMessage)
		if !ok {
			t.Fatalf("expected SessionErrorMessage on planning failure")
		}
		if planErrMsg.Code != voiceproto.ErrCodeProviderError || planErrMsg.Stage != voiceproto.ErrorStagePlanning || !planErrMsg.Recoverable {
			t.Fatalf("planning SessionErrorMessage = %#v, want code=provider_error stage=planning recoverable=true", planErrMsg)
		}
		assertNoRawLeak(t, "planning session.error", planErrMsg.Message)

		planLogRec := parseProviderErrorLog(t, planLogs.String())
		if planLogRec["stage"] != string(voiceproto.ErrorStagePlanning) || planLogRec["cause"] != string(ProviderCauseTimeout) {
			t.Fatalf("planning log = %#v, want stage=planning cause=timeout", planLogRec)
		}
		assertNoRawLeak(t, "planning Hub logs", planLogs.String())

		// 2. Post-acceptance speech synthesis failure
		speechLogs := &syncLogBuffer{}
		speechDeps := newFakeDeps()
		speechDeps.logger = slog.New(slog.NewJSONHandler(speechLogs, nil))
		speechProvider := &stubDiagnosticProvider{
			planFn: func(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
				return voiceproto.ProviderPlan{
					ToolCall: &voiceproto.ProviderToolCall{
						ProviderToolCallID: "provider_call_42",
						RequestID:          req.RequestID,
						TargetHint:         "build-agent",
						ProjectHint:        "alpha",
						Body:               rawTranscript,
					},
				}, nil
			},
			respondFn: func(_ context.Context, _ string, _ voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
				return voiceproto.SpokenResponse{Text: "Sent to build-agent.", FrameCount: 2}, nil
			},
			synthFn: func(_ context.Context, _, _ string, _ voiceproto.AudioFormat, _ int) ([][]byte, error) {
				return nil, fmt.Errorf(
					"tts failed secret=%s transcript=%q payload=%s audio=%s: %w",
					rawSecret, rawTranscript, rawPayload, rawAudioTag,
					&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
				)
			},
		}
		speechDispatcher := &stubDiagnosticDispatcher{
			receipt: voiceproto.DispatchReceipt{
				Outcome:   voiceproto.ToolOutcomeAccepted,
				MessageID: "msg_committed_1",
				Recipient: "build-agent",
				Project:   "alpha",
			},
		}
		speechSrv, _ := startTestServer(t, speechDeps, Config{
			SessionFactory: func(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session {
				cfg.SessionID = sessionID
				return voiceproto.NewSession(speechProvider, speechDispatcher, cfg)
			},
		})

		speechConn := dialDiagWS(t, speechSrv, "user:alice")

		writeControl(t, speechConn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		speechReady := readControl(t, speechConn).(voiceproto.SessionReadyMessage)
		sendCommittedUtterance(t, speechConn, speechReady.Epoch, "utt_speech_1", 1)

		// Authoritative tool.result MUST arrive before the receipt captions.
		toolMsg, ok := readControl(t, speechConn).(voiceproto.ToolResultMessage)
		if !ok {
			t.Fatalf("expected ToolResultMessage before the receipt captions")
		}
		if toolMsg.Outcome != voiceproto.ToolOutcomeAccepted || toolMsg.MessageID != "msg_committed_1" || toolMsg.RequestID == "" {
			t.Fatalf("unexpected tool.result: %#v", toolMsg)
		}

		// The committed outcome stays visible with the display-only status;
		// no generic provider_error frame follows.
		speechCaps := readReceiptCaptions(t, speechConn)
		if len(speechCaps) != 2 || speechCaps[0] != voiceproto.ReceiptFallbackCaption || speechCaps[1] != voiceproto.AudioUnavailableText {
			t.Fatalf("captions = %q, want the accepted caption then the status", speechCaps)
		}

		speechLogRec := parseLogMsg(t, speechLogs.String(), "voice provider error handled with fallback")
		if speechLogRec["stage"] != string(voiceproto.ErrorStageSpeechSynthesis) || speechLogRec["cause"] != string(ProviderCauseProviderUnavailable) {
			t.Fatalf("speech log = %#v, want stage=speech_synthesis cause=provider_unavailable", speechLogRec)
		}
		assertNoRawLeak(t, "speech Hub logs", speechLogs.String())
	})

	t.Run("post_acceptance_receipt_response_transport_failure", func(t *testing.T) {
		logs := &syncLogBuffer{}
		deps := newFakeDeps()
		deps.logger = slog.New(slog.NewJSONHandler(logs, nil))
		prov := &stubDiagnosticProvider{
			planFn: func(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
				return voiceproto.ProviderPlan{
					ToolCall: &voiceproto.ProviderToolCall{
						ProviderToolCallID: "provider_call_99",
						RequestID:          req.RequestID,
						TargetHint:         "build-agent",
						ProjectHint:        "alpha",
						Body:               rawTranscript,
					},
				}, nil
			},
			respondFn: func(_ context.Context, _ string, _ voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
				return voiceproto.SpokenResponse{}, fmt.Errorf(
					"receipt response failed secret=%s payload=%s: %w",
					rawSecret, rawPayload, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")},
				)
			},
		}
		disp := &stubDiagnosticDispatcher{
			receipt: voiceproto.DispatchReceipt{
				Outcome:   voiceproto.ToolOutcomeAccepted,
				MessageID: "msg_committed_2",
				Recipient: "build-agent",
				Project:   "alpha",
			},
		}
		srv, _ := startTestServer(t, deps, Config{
			SessionFactory: func(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session {
				cfg.SessionID = sessionID
				return voiceproto.NewSession(prov, disp, cfg)
			},
		})

		conn := dialDiagWS(t, srv, "user:alice")

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
		sendCommittedUtterance(t, conn, ready.Epoch, "utt_receipt_1", 1)

		toolMsg := readControl(t, conn).(voiceproto.ToolResultMessage)
		caps := readReceiptCaptions(t, conn)
		if toolMsg.RequestID == "" || len(caps) != 2 || caps[0] != voiceproto.ReceiptFallbackCaption || caps[1] != voiceproto.AudioUnavailableText {
			t.Fatalf("captions = %q, want the accepted caption then the status", caps)
		}

		logRec := parseLogMsg(t, logs.String(), "voice provider error handled with fallback")
		if logRec["stage"] != string(voiceproto.ErrorStageReceiptResponse) || logRec["cause"] != string(ProviderCauseProviderUnavailable) {
			t.Fatalf("receipt_response log = %#v, want stage=receipt_response cause=provider_unavailable", logRec)
		}
		assertNoRawLeak(t, "receipt_response Hub logs", logs.String())
	})

	t.Run("turn_busy_stage_and_log", func(t *testing.T) {
		logs := &syncLogBuffer{}
		deps := newFakeDeps()
		deps.logger = slog.New(slog.NewJSONHandler(logs, nil))
		entered := make(chan struct{})
		release := make(chan struct{})
		defer close(release)

		var enteredOnce sync.Once
		prov := &stubDiagnosticProvider{
			planFn: func(_ context.Context, _ voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
				enteredOnce.Do(func() { close(entered) })
				<-release
				return voiceproto.ProviderPlan{}, nil
			},
		}
		srv, _ := startTestServer(t, deps, Config{
			SessionFactory: func(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session {
				cfg.SessionID = sessionID
				return voiceproto.NewSession(prov, &stubDiagnosticDispatcher{}, cfg)
			},
		})

		conn := dialDiagWS(t, srv, "user:alice")

		writeControl(t, conn, voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		})
		ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

		// Turn 1 enters the worker and blocks inside PlanUtterance.
		sendCommittedUtterance(t, conn, ready.Epoch, "utt_busy_1", 1)
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn 1 to enter PlanUtterance")
		}
		// Turn 2 fills the 1-deep commitCh buffer; Turn 3 triggers turn_busy.
		sendCommittedUtterance(t, conn, ready.Epoch, "utt_busy_2", 2)
		sendCommittedUtterance(t, conn, ready.Epoch, "utt_busy_3", 3)

		errMsg, ok := readControl(t, conn).(voiceproto.SessionErrorMessage)
		if !ok {
			t.Fatalf("expected SessionErrorMessage for turn_busy")
		}
		if errMsg.Code != voiceproto.ErrCodeProviderError || errMsg.Stage != voiceproto.ErrorStageTurnBusy {
			t.Fatalf("turn_busy SessionErrorMessage = %#v, want code=provider_error stage=turn_busy", errMsg)
		}

		logRec := parseProviderErrorLog(t, logs.String())
		if logRec["stage"] != string(voiceproto.ErrorStageTurnBusy) || logRec["cause"] != string(ProviderCauseRateLimited) {
			t.Fatalf("turn_busy log = %#v, want stage=turn_busy cause=rate_limited", logRec)
		}
	})
}

// TestHandlerHandledReceiptFallbacksLogDistinctSanitizedCause covers accepted
// receipts whose spoken confirmation is unavailable: the client gets a caption
// and the display-only status instead of provider_error, and the Hub still logs which trigger
// fired exactly once, without any provider text.
func TestHandlerHandledReceiptFallbacksLogDistinctSanitizedCause(t *testing.T) {
	const raw = "RAW_PROVIDER_TEXT_MARKER"
	cases := []struct {
		name      string
		stage     voiceproto.ErrorStage
		cause     ProviderErrorCause
		respond   func(context.Context, string, voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error)
		synthFail error
		reason    string
	}{
		{
			name: "invariant_suppressed_with_reason", stage: voiceproto.ErrorStageSpeechSynthesis, cause: ProviderCauseInvariantSuppressed,
			synthFail: fmt.Errorf("%s: %w", raw, &gemini.ReceiptInvariantError{Reason: gemini.InvariantReasonLabelSeparatorMismatch}),
			reason:    "label_separator_mismatch",
		},
		{
			name: "audio_missing", stage: voiceproto.ErrorStageSpeechSynthesis, cause: ProviderCauseAudioMissing,
			synthFail: fmt.Errorf("%s: %w", raw, gemini.ErrReceiptAudioMissing),
		},
		{
			name: "invariant_suppressed", stage: voiceproto.ErrorStageSpeechSynthesis, cause: ProviderCauseInvariantSuppressed,
			synthFail: fmt.Errorf("%s: %w", raw, gemini.ErrReceiptInvariantSuppressed),
		},
		{
			name: "unexpected_tool_call", stage: voiceproto.ErrorStageReceiptResponse, cause: ProviderCauseUnexpectedToolCall,
			respond: func(context.Context, string, voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
				return voiceproto.SpokenResponse{}, fmt.Errorf("%s: %w", raw, gemini.ErrUnexpectedToolCall)
			},
		},
		{
			name: "empty_receipt", stage: voiceproto.ErrorStageReceiptResponse, cause: ProviderCauseEmptyReceipt,
			respond: func(context.Context, string, voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
				return voiceproto.SpokenResponse{Text: " "}, nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncLogBuffer{}
			deps := newFakeDeps()
			deps.logger = slog.New(slog.NewJSONHandler(logs, nil))
			var dispatches atomic.Int32
			prov := &stubDiagnosticProvider{
				planFn: func(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
					return voiceproto.ProviderPlan{ToolCall: &voiceproto.ProviderToolCall{
						ProviderToolCallID: "provider_call_fb", RequestID: req.RequestID,
						TargetHint: "build-agent", ProjectHint: "alpha", Body: "status",
					}}, nil
				},
				respondFn: tc.respond,
				synthFn: func(_ context.Context, _, text string, format voiceproto.AudioFormat, _ int) ([][]byte, error) {
					if text != "cue" && tc.synthFail != nil {
						return nil, tc.synthFail
					}
					return [][]byte{make([]byte, format.BytesPerFrame())}, nil
				},
			}
			disp := &countingDiagnosticDispatcher{stubDiagnosticDispatcher: stubDiagnosticDispatcher{
				receipt: voiceproto.DispatchReceipt{
					Outcome: voiceproto.ToolOutcomeAccepted, MessageID: "msg_fb", Recipient: "build-agent", Project: "alpha",
				},
			}, calls: &dispatches}
			srv, _ := startTestServer(t, deps, Config{
				SessionFactory: func(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session {
					cfg.SessionID = sessionID
					return voiceproto.NewSession(prov, disp, cfg)
				},
			})
			hdr := http.Header{}
			hdr.Set("Origin", srv.URL)
			hdr.Set("Authorization", "Bearer user:alice")
			hdr.Set("Sec-WebSocket-Protocol", SubprotocolV1)
			conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), hdr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			})
			ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
			writeControl(t, conn, voiceproto.InputStartMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
				UtteranceID: "utt_fb", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
			})
			writeControl(t, conn, voiceproto.InputEndMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
				UtteranceID: "utt_fb", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
			})

			var sawTool, sawCaption, sawStatus bool
			for !sawStatus || !sawCaption {
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				mt, data, err := conn.ReadMessage()
				if err != nil {
					t.Fatalf("read: %v (tool=%v caption=%v)", err, sawTool, sawCaption)
				}
				if mt != websocket.TextMessage {
					continue
				}
				msg, err := voiceproto.UnmarshalMessage(data)
				if err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				switch m := msg.(type) {
				case voiceproto.ToolResultMessage:
					sawTool = true
				case voiceproto.CaptionUpdateMessage:
					sawCaption = sawCaption || m.Text == voiceproto.ReceiptFallbackCaption
					sawStatus = sawStatus || m.Text == voiceproto.AudioUnavailableText
				case voiceproto.PlaybackStartMessage:
					if m.Kind == voiceproto.PlaybackKindCue || m.Kind == voiceproto.PlaybackKindReceipt {
						t.Fatalf("fallback must not emit a cue or receipt playback: %#v", m)
					}
				case voiceproto.SessionErrorMessage:
					t.Fatalf("handled fallback must not emit provider_error: %#v", m)
				}
			}
			if !sawTool || !sawCaption {
				t.Fatalf("tool=%v caption=%v, want both", sawTool, sawCaption)
			}
			if n := dispatches.Load(); n != 1 {
				t.Fatalf("dispatch calls = %d, want 1", n)
			}

			deadline := time.Now().Add(5 * time.Second)
			var matches []map[string]any
			for time.Now().Before(deadline) {
				matches = nil
				for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
					var rec map[string]any
					if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "voice provider error handled with fallback" {
						matches = append(matches, rec)
					}
				}
				if len(matches) > 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if len(matches) != 1 {
				t.Fatalf("handled-fallback log records = %d, want 1:\n%s", len(matches), logs.String())
			}
			if matches[0]["stage"] != string(tc.stage) || matches[0]["cause"] != string(tc.cause) {
				t.Fatalf("log = %#v, want stage=%s cause=%s", matches[0], tc.stage, tc.cause)
			}
			if got, _ := matches[0]["invariant_reason"].(string); got != tc.reason {
				t.Fatalf("invariant_reason = %q, want %q", got, tc.reason)
			}
			if strings.Contains(logs.String(), raw) {
				t.Fatalf("Hub logs leaked provider text:\n%s", logs.String())
			}
		})
	}
}

func TestHandlerSuppressedDenialFallbackLogsInvariantReasonWithoutRecoverableError(t *testing.T) {
	const raw = "RAW_PROVIDER_DENIAL_PARAPHRASE"
	cases := []struct {
		name        string
		outcome     voiceproto.ToolOutcome
		candidates  []voiceproto.RecipientCandidate
		reason      voiceproto.InvariantReason
		wantCaption string
		wantKind    voiceproto.PlaybackKind
	}{
		{
			name:        "denied",
			outcome:     voiceproto.ToolOutcomeDenied,
			reason:      voiceproto.InvariantReasonDeniedNonCanonical,
			wantCaption: voiceproto.DeniedReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindReceipt,
		},
		{
			name:    "ambiguous",
			outcome: voiceproto.ToolOutcomeAmbiguous,
			candidates: []voiceproto.RecipientCandidate{
				{AgentID: "build-red", Project: "red"},
				{AgentID: "build-blue", Project: "blue"},
			},
			reason:      voiceproto.InvariantReasonAmbiguousNonCanonical,
			wantCaption: voiceproto.AmbiguousReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindClarification,
		},
		{
			name:        "unknown",
			outcome:     voiceproto.ToolOutcomeUnknown,
			reason:      voiceproto.InvariantReasonUnknownNonCanonical,
			wantCaption: voiceproto.UnknownReceiptFallbackSpokenText,
			wantKind:    voiceproto.PlaybackKindReceipt,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncLogBuffer{}
			deps := newFakeDeps()
			deps.logger = slog.New(slog.NewJSONHandler(logs, nil))
			prov := &stubDiagnosticProvider{
				planFn: func(_ context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
					return voiceproto.ProviderPlan{ToolCall: &voiceproto.ProviderToolCall{
						ProviderToolCallID: "provider_call_deny_" + tc.name, RequestID: req.RequestID,
						TargetHint: "build-agent", ProjectHint: "alpha", Body: "status",
					}}, nil
				},
				synthFn: func(_ context.Context, _, text string, format voiceproto.AudioFormat, _ int) ([][]byte, error) {
					if text != "cue" {
						return nil, fmt.Errorf("%s: %w", raw, &voiceproto.ReceiptInvariantError{Reason: tc.reason})
					}
					return [][]byte{make([]byte, format.BytesPerFrame())}, nil
				},
			}
			disp := &stubDiagnosticDispatcher{
				receipt: voiceproto.DispatchReceipt{
					Outcome: tc.outcome, Recipient: "build-agent", Project: "alpha",
					Reason: "not allowed", Candidates: tc.candidates,
				},
			}
			srv, _ := startTestServer(t, deps, Config{
				SessionFactory: func(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session {
					cfg.SessionID = sessionID
					return voiceproto.NewSession(prov, disp, cfg)
				},
			})
			hdr := http.Header{}
			hdr.Set("Origin", srv.URL)
			hdr.Set("Authorization", "Bearer user:alice")
			hdr.Set("Sec-WebSocket-Protocol", SubprotocolV1)
			conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), hdr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
			})
			ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
			writeControl(t, conn, voiceproto.InputStartMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
				UtteranceID: "utt_deny_" + tc.name, StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
			})
			writeControl(t, conn, voiceproto.InputEndMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
				UtteranceID: "utt_deny_" + tc.name, StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
			})

			var sawTool, sawCaption, sawStatus bool
			for !sawStatus || !sawCaption {
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				mt, data, err := conn.ReadMessage()
				if err != nil {
					t.Fatalf("read: %v (tool=%v caption=%v status=%v)", err, sawTool, sawCaption, sawStatus)
				}
				if mt != websocket.TextMessage {
					continue
				}
				msg, err := voiceproto.UnmarshalMessage(data)
				if err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				switch m := msg.(type) {
				case voiceproto.ToolResultMessage:
					sawTool = m.Outcome == tc.outcome
				case voiceproto.CaptionUpdateMessage:
					sawCaption = sawCaption || m.Text == tc.wantCaption
					sawStatus = sawStatus || m.Text == voiceproto.AudioUnavailableText
				case voiceproto.PlaybackStartMessage:
					if m.Kind == tc.wantKind {
						t.Fatalf("suppressed %s fallback must not play audio: %#v", tc.name, m)
					}
				case voiceproto.SessionErrorMessage:
					t.Fatalf("suppressed %s fallback must not emit session.error: %#v", tc.name, m)
				}
			}
			if !sawTool || !sawCaption || !sawStatus {
				t.Fatalf("tool=%v caption=%v status=%v, want all true", sawTool, sawCaption, sawStatus)
			}

			deadline := time.Now().Add(5 * time.Second)
			var matches []map[string]any
			for time.Now().Before(deadline) {
				matches = nil
				for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
					var rec map[string]any
					if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "voice provider error handled with fallback" {
						matches = append(matches, rec)
					}
				}
				if len(matches) > 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if len(matches) != 1 {
				t.Fatalf("handled-fallback log records = %d, want 1:\n%s", len(matches), logs.String())
			}
			if matches[0]["stage"] != string(voiceproto.ErrorStageSpeechSynthesis) ||
				matches[0]["cause"] != string(ProviderCauseInvariantSuppressed) ||
				matches[0]["invariant_reason"] != string(tc.reason) {
				t.Fatalf("log = %#v, want stage=speech_synthesis cause=invariant_suppressed invariant_reason=%s", matches[0], tc.reason)
			}
			if strings.Contains(logs.String(), string(DiagStageWSRecoverableError)) {
				t.Fatalf("unexpected ws.recoverable_error logged:\n%s", logs.String())
			}
			if strings.Contains(logs.String(), raw) {
				t.Fatalf("Hub logs leaked provider text:\n%s", logs.String())
			}
		})
	}
}

type countingDiagnosticDispatcher struct {
	stubDiagnosticDispatcher
	calls *atomic.Int32
}

func (d *countingDiagnosticDispatcher) Dispatch(ctx context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.calls.Add(1)
	return d.stubDiagnosticDispatcher.Dispatch(ctx, req)
}

func TestSanitizeInvariantReason(t *testing.T) {
	if got := sanitizeInvariantReason(gemini.InvariantReasonFalseOutcomeClaim); got != "false_outcome_claim" {
		t.Fatalf("false outcome reason = %q", got)
	}
	if got := sanitizeInvariantReason(gemini.InvariantReasonProjectMismatch); got != "project_mismatch" {
		t.Fatalf("got %q", got)
	}
	if got := sanitizeInvariantReason("Sent to alice in project secret"); got != "unknown" {
		t.Fatalf("unlisted reason must collapse to unknown, got %q", got)
	}
}

func TestLogProviderStageError_PlanningDiagnosticsAreContentFree(t *testing.T) {
	const raw = "RAW_PROVIDER_TEXT_ZZZ sk-secret-777"
	logs := &syncLogBuffer{}
	deps := newFakeDeps()
	deps.logger = slog.New(slog.NewJSONHandler(logs, nil))
	h := &Handler{deps: deps}

	// The wrapped error text carries raw provider text; the logged fields must not.
	h.logProviderStageError("vs_1", "user_1", 3, &voiceproto.ProviderStageError{
		Stage: voiceproto.ErrorStagePlanning,
		Err: &voiceproto.PlanPhaseError{
			Phase:      voiceproto.PlanPhaseFirstRead,
			Source:     voiceproto.TimeoutSourceOpDeadline,
			DeadlineMS: 30000,
			Err:        fmt.Errorf("read plan response: %s: %w", raw, context.DeadlineExceeded),
		},
		ElapsedSinceInputEnd: 6700 * time.Millisecond,
		InputEndReason:       voiceproto.InputEndRelease,
	})
	// Unvalidated values collapse to allowlisted placeholders.
	h.logProviderStageError("vs_1", "user_1", 3, &voiceproto.ProviderStageError{
		Stage:          voiceproto.ErrorStagePlanning,
		Err:            &voiceproto.PlanPhaseError{Phase: voiceproto.PlanPhase(raw), Source: voiceproto.TimeoutSource(raw), Err: errors.New(raw)},
		InputEndReason: voiceproto.InputEndReason(raw),
	})

	text := logs.String()
	if strings.Contains(text, "RAW_PROVIDER_TEXT_ZZZ") || strings.Contains(text, "sk-secret-777") {
		t.Fatalf("diagnostics leaked raw text:\n%s", text)
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want 2:\n%s", len(lines), text)
	}
	var first, second map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"stage": "planning", "cause": "timeout", "phase": "first_read", "timeout_source": "op_deadline",
		"deadline_ms": float64(30000), "elapsed_ms": float64(6700), "input_end_reason": "release",
	}
	for k, v := range want {
		if first[k] != v {
			t.Errorf("first[%q] = %v, want %v", k, first[k], v)
		}
	}
	if second["phase"] != "unknown" || second["input_end_reason"] != "unknown" {
		t.Errorf("unvalidated values not sanitized: %v", second)
	}
	if _, ok := second["timeout_source"]; ok {
		t.Errorf("invalid timeout_source must be omitted: %v", second)
	}
}

func TestLogProviderStageError_EnvelopeDiagnosticsAreClosedAndContentFree(t *testing.T) {
	const raw = "RAW_ENVELOPE_KEY_ZZZ"
	logs := &syncLogBuffer{}
	deps := newFakeDeps()
	deps.logger = slog.New(slog.NewJSONHandler(logs, nil))
	h := &Handler{deps: deps}
	ms := int64(12)

	h.logProviderStageError("vs_1", "user_1", 3, &voiceproto.ProviderStageError{
		Stage: voiceproto.ErrorStagePlanning,
		Err: &voiceproto.PlanPhaseError{
			Phase: voiceproto.PlanPhaseLaterRead, Source: voiceproto.TimeoutSourceOpDeadline,
			Envelope: &voiceproto.EnvelopeDiagnostics{
				Count: 3, First: voiceproto.EnvelopeKindUsageMetadata, Last: voiceproto.EnvelopeKind(raw),
				FirstAfterActivityEndMS: &ms, SawModelContent: true,
			},
			Err: context.DeadlineExceeded,
		},
	})
	text := logs.String()
	if strings.Contains(text, raw) {
		t.Fatalf("unlisted kind leaked:\n%s", text)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &rec); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"envelope_count": float64(3), "first_envelope_kind": "usage_metadata", "last_envelope_kind": "unknown",
		"first_envelope_ms_after_activity_end": float64(12),
		"saw_model_content":                    true, "saw_interrupted": false, "saw_generation_complete": false,
		"phase": "later_read", "stage": "planning",
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v, want %v", k, rec[k], v)
		}
	}

	// Omitted when absent.
	logs2 := &syncLogBuffer{}
	deps.logger = slog.New(slog.NewJSONHandler(logs2, nil))
	h.logProviderStageError("vs_1", "user_1", 3, &voiceproto.ProviderStageError{
		Stage: voiceproto.ErrorStagePlanning,
		Err:   &voiceproto.PlanPhaseError{Phase: voiceproto.PlanPhaseFirstRead, Envelope: &voiceproto.EnvelopeDiagnostics{}, Err: context.DeadlineExceeded},
	})
	for _, k := range []string{"first_envelope_kind", "last_envelope_kind", "first_envelope_ms_after_activity_end"} {
		if strings.Contains(logs2.String(), k) {
			t.Errorf("%s should be omitted:\n%s", k, logs2.String())
		}
	}
}

func TestClassifyProviderErrorCause_OpenAIErrorClassesAndSanitizedLogs(t *testing.T) {
	const rawOpenAISecret = "sk-proj-openai-raw-secret-42"
	const rawOpenAIBody = "OPENAI_RAW_PROVIDER_BODY_XYZ"

	_, missingCredErr := openai.StaticCredentialLookup("")(context.Background())
	_, invalidCfgErr := openai.NewAdapter(openai.Config{
		EndpointURL:      "http://evil.example.com/v1/realtime",
		CredentialLookup: openai.StaticCredentialLookup("test-key"),
	})

	cases := []struct {
		name string
		err  error
		want ProviderErrorCause
	}{
		{name: "openai_missing_credentials", err: fmt.Errorf("%s: %w", rawOpenAISecret, missingCredErr), want: ProviderCauseAuthFailed},
		{name: "openai_invalid_config", err: fmt.Errorf("%s: %w", rawOpenAIBody, invalidCfgErr), want: ProviderCauseProviderUnavailable},
		{name: "openai_connect_failed", err: fmt.Errorf("%s: %w", rawOpenAIBody, voiceproto.ErrConnectFailed), want: ProviderCauseProviderUnavailable},
		{name: "openai_invariant_suppressed", err: fmt.Errorf("%s: %w", rawOpenAIBody, &voiceproto.ReceiptInvariantError{Reason: voiceproto.InvariantReasonRecipientMismatch}), want: ProviderCauseInvariantSuppressed},
		{name: "openai_audio_missing", err: fmt.Errorf("%s: %w", rawOpenAIBody, voiceproto.ErrReceiptAudioMissing), want: ProviderCauseAudioMissing},
		{name: "openai_unexpected_tool_call", err: fmt.Errorf("%s: %w", rawOpenAIBody, voiceproto.ErrUnexpectedToolCall), want: ProviderCauseUnexpectedToolCall},
		{name: "openai_invalid_response", err: fmt.Errorf("%s: %w", rawOpenAIBody, voiceproto.ErrInvalidProviderResponse), want: ProviderCauseInvalidResponse},
		{name: "openai_provider_unavailable", err: fmt.Errorf("%s: %w", rawOpenAIBody, voiceproto.ErrProviderUnavailable), want: ProviderCauseProviderUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyProviderErrorCause(tc.err); got != tc.want {
				t.Fatalf("classifyProviderErrorCause(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}

	// Verify logProviderStageError records invariant_reason and OpenAI GA envelope
	// kinds (input_committed, response_done, error) without leaking raw provider text.
	logs := &syncLogBuffer{}
	deps := newFakeDeps()
	deps.logger = slog.New(slog.NewJSONHandler(logs, nil))
	h := &Handler{deps: deps}

	h.logProviderStageError("vs_oa", "user_oa", 1, &voiceproto.ProviderStageError{
		Stage:   voiceproto.ErrorStageSpeechSynthesis,
		Handled: true,
		Err:     fmt.Errorf("%s %s: %w", rawOpenAISecret, rawOpenAIBody, &voiceproto.ReceiptInvariantError{Reason: voiceproto.InvariantReasonProjectMismatch}),
	})
	h.logProviderStageError("vs_oa", "user_oa", 1, &voiceproto.ProviderStageError{
		Stage: voiceproto.ErrorStagePlanning,
		Err: &voiceproto.PlanPhaseError{
			Phase:  voiceproto.PlanPhaseLaterRead,
			Source: voiceproto.TimeoutSourceOpDeadline,
			Envelope: &voiceproto.EnvelopeDiagnostics{
				Count:                 2,
				First:                 voiceproto.EnvelopeKindInputCommitted,
				Last:                  voiceproto.EnvelopeKindError,
				SawGenerationComplete: false,
			},
			Err: fmt.Errorf("%s: %w", rawOpenAIBody, voiceproto.ErrProviderUnavailable),
		},
	})

	text := logs.String()
	if strings.Contains(text, rawOpenAISecret) || strings.Contains(text, rawOpenAIBody) {
		t.Fatalf("OpenAI diagnostics leaked raw provider text:\n%s", text)
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want 2:\n%s", len(lines), text)
	}
	var invRec, envRec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &invRec); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &envRec); err != nil {
		t.Fatal(err)
	}
	if invRec["cause"] != string(ProviderCauseInvariantSuppressed) || invRec["invariant_reason"] != "project_mismatch" {
		t.Fatalf("invariant log = %#v, want cause=invariant_suppressed invariant_reason=project_mismatch", invRec)
	}
	if envRec["cause"] != string(ProviderCauseProviderUnavailable) ||
		envRec["first_envelope_kind"] != string(voiceproto.EnvelopeKindInputCommitted) ||
		envRec["last_envelope_kind"] != string(voiceproto.EnvelopeKindError) {
		t.Fatalf("envelope log = %#v, want cause=provider_unavailable first=input_committed last=error", envRec)
	}
}

// readReceiptCaptions reads assistant captions until the display-only status
// arrives, failing on any session.error.
func readReceiptCaptions(t *testing.T, conn *websocket.Conn) []string {
	t.Helper()
	var caps []string
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read: %v (captions=%q)", err, caps)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		switch m := msg.(type) {
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error: %#v", m)
		case voiceproto.CaptionUpdateMessage:
			caps = append(caps, m.Text)
			if m.Text == voiceproto.AudioUnavailableText {
				return caps
			}
		}
	}
}
