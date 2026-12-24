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
	"encoding/json"
	"errors"
	"io"
	"net"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/gorilla/websocket"
)

// ProviderErrorCause is a strictly allowlisted, sanitized cause category logged
// by the Hub when a post-ready provider_error occurs. Raw provider error text,
// payloads, audio, transcripts, and credentials are never logged.
type ProviderErrorCause string

const (
	ProviderCauseTimeout             ProviderErrorCause = "timeout"
	ProviderCauseCanceled            ProviderErrorCause = "canceled"
	ProviderCauseRateLimited         ProviderErrorCause = "rate_limited"
	ProviderCauseAuthFailed          ProviderErrorCause = "auth_failed"
	ProviderCauseProviderUnavailable ProviderErrorCause = "provider_unavailable"
	ProviderCauseInvalidResponse     ProviderErrorCause = "invalid_response"
	ProviderCauseReadDisabled        ProviderErrorCause = "read_disabled"
	ProviderCauseAudioMissing        ProviderErrorCause = "audio_missing"
	ProviderCauseInvariantSuppressed ProviderErrorCause = "invariant_suppressed"
	ProviderCauseUnexpectedToolCall  ProviderErrorCause = "unexpected_tool_call"
	ProviderCauseEmptyReceipt        ProviderErrorCause = "empty_receipt"
	ProviderCauseReadDisabled        ProviderErrorCause = "read_disabled"
	ProviderCauseUnknown             ProviderErrorCause = "unknown"
)

var errTurnBusy = errors.New("voice turn already in progress")

// Execution-time denials of an already admitted turn.
var (
	errTurnStandingDenied = errors.New("voice turn dropped: account standing no longer allows it")
	errTurnEpochChanged   = errors.New("voice turn dropped: session epoch changed")
)

func sanitizeProviderStage(stage voiceproto.ErrorStage) string {
	if stage.Valid() {
		return string(stage)
	}
	return "unknown"
}

// classifyProviderErrorCause maps an internal or upstream error onto the
// allowlisted ProviderErrorCause enum using typed sentinel/error inspection
// only, so raw provider text can never leak into Hub logs.
func classifyProviderErrorCause(err error) ProviderErrorCause {
	if err == nil {
		return ProviderCauseUnknown
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ProviderCauseTimeout
	}
	if errors.Is(err, context.Canceled) {
		return ProviderCauseCanceled
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ProviderCauseTimeout
	}
	if errors.Is(err, errProviderTurnRateLimited) || errors.Is(err, ErrConcurrencyLimit) || errors.Is(err, errTurnBusy) {
		return ProviderCauseRateLimited
	}
	if errors.Is(err, voiceproto.ErrMissingCredentials) {
		return ProviderCauseAuthFailed
	}
	// Specific, payload-free receipt/speech triggers precede the generic buckets.
	switch {
	case errors.Is(err, voiceproto.ErrReceiptInvariantSuppressed):
		return ProviderCauseInvariantSuppressed
	case errors.Is(err, voiceproto.ErrReceiptAudioMissing):
		return ProviderCauseAudioMissing
	case errors.Is(err, voiceproto.ErrUnexpectedToolCall):
		return ProviderCauseUnexpectedToolCall
	case errors.Is(err, voiceproto.ErrEmptyReceiptResponse):
		return ProviderCauseEmptyReceipt
	case errors.Is(err, recall.ErrReadDisabled):
		return ProviderCauseReadDisabled
	}
	// A read the session did not enable is not an invalid model response.
	if errors.Is(err, voiceproto.ErrReadDisabled) {
		return ProviderCauseReadDisabled
	}
	if errors.Is(err, voiceproto.ErrInvalidProviderResponse) {
		return ProviderCauseInvalidResponse
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return ProviderCauseInvalidResponse
	}
	if errors.Is(err, ErrProviderNotConfigured) ||
		errors.Is(err, voiceproto.ErrProviderUnavailable) ||
		errors.Is(err, voiceproto.ErrSpeechUnavailable) ||
		errors.Is(err, voiceproto.ErrInvalidConfig) ||
		errors.Is(err, voiceproto.ErrConnectFailed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return ProviderCauseProviderUnavailable
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		switch closeErr.Code {
		case websocket.ClosePolicyViolation:
			return ProviderCauseAuthFailed
		case websocket.CloseProtocolError, websocket.CloseUnsupportedData, websocket.CloseInvalidFramePayloadData:
			return ProviderCauseInvalidResponse
		case websocket.CloseGoingAway, websocket.CloseAbnormalClosure, websocket.CloseInternalServerErr, websocket.CloseServiceRestart, websocket.CloseTryAgainLater:
			return ProviderCauseProviderUnavailable
		}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return ProviderCauseProviderUnavailable
	}
	return ProviderCauseUnknown
}

func (h *Handler) logProviderError(sessionID, userID string, epoch uint64, stage voiceproto.ErrorStage, err error) {
	h.logProviderStageError(sessionID, userID, epoch, &voiceproto.ProviderStageError{Stage: stage, Err: err})
}

// logProviderStageError logs a sanitized provider failure. Handled fallbacks
// (no provider_error frame sent to the client) are logged with a distinct
// message so operators can see which trigger fired.
func (h *Handler) logProviderStageError(sessionID, userID string, epoch uint64, e *voiceproto.ProviderStageError) {
	msg := "voice provider error"
	if e.Handled {
		msg = "voice provider error handled with fallback"
	}
	stage, err := e.Stage, e.Err
	attrs := []any{
		"session_id", sessionID,
		"user_id", userID,
		"epoch", epoch,
		"error_code", string(voiceproto.ErrCodeProviderError),
		"stage", sanitizeProviderStage(stage),
		"cause", string(classifyProviderErrorCause(err)),
	}
	if stage == voiceproto.ErrorStagePlanning {
		attrs = append(attrs, planningDiagnosticAttrs(e)...)
	}
	var invErr *voiceproto.ReceiptInvariantError
	if errors.As(err, &invErr) {
		attrs = append(attrs, "invariant_reason", sanitizeInvariantReason(invErr.Reason))
	}
	h.logger().Warn(msg, attrs...)
}

// sanitizeInvariantReason maps a receipt-invariant reason onto the closed
// allowlist; anything else is logged as "unknown".
func sanitizeInvariantReason(r voiceproto.InvariantReason) string {
	switch r {
	case voiceproto.InvariantReasonEmptyTranscript,
		voiceproto.InvariantReasonRecipientMismatch,
		voiceproto.InvariantReasonProjectMismatch,
		voiceproto.InvariantReasonLabelSeparatorMismatch,
		voiceproto.InvariantReasonFalseOutcomeClaim,
		voiceproto.InvariantReasonNonCanonicalText,
		voiceproto.InvariantReasonUnsupportedOutcome:
		return string(r)
	}
	return "unknown"
}

// planningDiagnosticAttrs returns content-free planning diagnostics: the
// allowlisted phase, timeout source, effective operation deadline, elapsed time
// since input.end, and the input.end reason. Values come only from closed enums
// and numbers; no provider text is ever included.
func planningDiagnosticAttrs(e *voiceproto.ProviderStageError) []any {
	attrs := []any{"elapsed_ms", e.ElapsedSinceInputEnd.Milliseconds()}
	if e.InputEndReason != "" {
		attrs = append(attrs, "input_end_reason", sanitizeInputEndReason(e.InputEndReason))
	}
	var pe *voiceproto.PlanPhaseError
	if errors.As(e.Err, &pe) {
		phase := string(pe.Phase)
		if !pe.Phase.Valid() {
			phase = "unknown"
		}
		attrs = append(attrs, "phase", phase, "deadline_ms", pe.DeadlineMS)
		if pe.Source != "" && pe.Source.Valid() {
			attrs = append(attrs, "timeout_source", string(pe.Source))
		}
		attrs = append(attrs, envelopeDiagnosticAttrs(pe)...)
	}
	return attrs
}

func sanitizeInputEndReason(r voiceproto.InputEndReason) string {
	switch r {
	case voiceproto.InputEndRelease, voiceproto.InputEndStop, voiceproto.InputEndCancel,
		voiceproto.InputEndFocusLost, voiceproto.InputEndEOF, voiceproto.InputEndTransportLost:
		return string(r)
	}
	return "unknown"
}

// envelopeDiagnosticAttrs returns closed-enum, count and boolean envelope
// telemetry. Kinds outside the allowlist are logged as "unknown".
func envelopeDiagnosticAttrs(pe *voiceproto.PlanPhaseError) []any {
	d := pe.Envelope
	if d == nil {
		return nil
	}
	kind := func(k voiceproto.EnvelopeKind) string {
		if !k.Valid() {
			return "unknown"
		}
		return string(k)
	}
	attrs := []any{"envelope_count", d.Count}
	if d.First != "" {
		attrs = append(attrs, "first_envelope_kind", kind(d.First))
	}
	if d.Last != "" {
		attrs = append(attrs, "last_envelope_kind", kind(d.Last))
	}
	if d.FirstAfterActivityEndMS != nil {
		attrs = append(attrs, "first_envelope_ms_after_activity_end", *d.FirstAfterActivityEndMS)
	}
	return append(attrs,
		"saw_model_content", d.SawModelContent,
		"saw_interrupted", d.SawInterrupted,
		"saw_generation_complete", d.SawGenerationComplete,
	)
}
