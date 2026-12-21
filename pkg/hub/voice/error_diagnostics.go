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
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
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
	ProviderCauseUnknown             ProviderErrorCause = "unknown"
)

var errTurnBusy = errors.New("voice turn already in progress")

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
	if errors.Is(err, gemini.ErrMissingCredentials) {
		return ProviderCauseAuthFailed
	}
	if errors.Is(err, voiceproto.ErrInvalidProviderResponse) || errors.Is(err, gemini.ErrUnexpectedToolCall) {
		return ProviderCauseInvalidResponse
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return ProviderCauseInvalidResponse
	}
	if errors.Is(err, ErrProviderNotConfigured) ||
		errors.Is(err, voiceproto.ErrProviderUnavailable) ||
		errors.Is(err, gemini.ErrSpeechUnavailable) ||
		errors.Is(err, gemini.ErrInvalidConfig) ||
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
	h.logger().Warn("voice provider error",
		"session_id", sessionID,
		"user_id", userID,
		"epoch", epoch,
		"error_code", string(voiceproto.ErrCodeProviderError),
		"stage", sanitizeProviderStage(stage),
		"cause", string(classifyProviderErrorCause(err)),
	)
}
