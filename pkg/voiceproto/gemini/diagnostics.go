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
	"errors"
	"io"
	"net"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// ErrConnectFailed is the sanitized cause for dial/setup failures that do not
// map onto a more specific typed cause. It carries no provider text.
var ErrConnectFailed = errors.New("gemini live: connection failed")

// sanitizedIOError keeps its (already secret-redacted) message for Error() but
// exposes only a closed, content-free typed cause through Unwrap, so callers
// can classify dial/setup failures without the raw provider error chain.
type sanitizedIOError struct {
	msg   string
	cause error
}

func (e *sanitizedIOError) Error() string { return e.msg }
func (e *sanitizedIOError) Unwrap() error { return e.cause }

func newSanitizedIOError(redactedMsg string, raw error) error {
	return &sanitizedIOError{msg: redactedMsg, cause: sanitizeCause(raw)}
}

// sanitizeCause maps err onto a closed set of typed causes that never carry
// provider-supplied text (websocket close errors keep only their code).
func sanitizeCause(err error) error {
	var closeErr *websocket.CloseError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.As(err, &netErr) && netErr.Timeout():
		return context.DeadlineExceeded
	case errors.As(err, &closeErr):
		return &websocket.CloseError{Code: closeErr.Code}
	case errors.Is(err, io.ErrUnexpectedEOF):
		return io.ErrUnexpectedEOF
	case errors.Is(err, io.EOF):
		return io.EOF
	case errors.Is(err, ErrMissingCredentials):
		return ErrMissingCredentials
	case errors.Is(err, ErrInvalidConfig):
		return ErrInvalidConfig
	}
	return ErrConnectFailed
}

// tagPlanPhase wraps err with its planning phase, the timeout source, and the
// effective deadline of the failing operation. Caller must hold a.turnMu.
func (a *Adapter) tagPlanPhase(ctx context.Context, phase voiceproto.PlanPhase, err error) error {
	pe := &voiceproto.PlanPhaseError{
		Phase:      phase,
		DeadlineMS: a.lastOpDeadline.Milliseconds(),
		Err:        err,
	}
	// Source is derived from the error itself; ctx only decides whether a
	// timeout came from the parent or the adapter's own operation deadline.
	var netErr net.Error
	isDeadline := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
	switch {
	case errors.Is(err, context.Canceled):
		pe.Source = voiceproto.TimeoutSourceParentCanceled
	case isDeadline && (a.lastOpFromCtx || errors.Is(ctx.Err(), context.DeadlineExceeded)):
		pe.Source = voiceproto.TimeoutSourceParentDeadline
	case isDeadline:
		pe.Source = voiceproto.TimeoutSourceOpDeadline
	}
	return pe
}
