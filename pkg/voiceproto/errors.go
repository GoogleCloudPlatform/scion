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

package voiceproto

import (
	"errors"
	"fmt"
)

var (
	// ErrMissingCredentials is returned (fail-closed) when server-side
	// provider credentials are not configured or resolve to an empty value.
	ErrMissingCredentials = errors.New("voice provider: server-side credentials are missing or empty")

	// ErrInvalidConfig is returned when a provider adapter configuration
	// fails validation.
	ErrInvalidConfig = errors.New("voice provider: invalid adapter configuration")

	// ErrConnectFailed is the sanitized cause for dial/setup failures that do
	// not map onto a more specific typed cause. It carries no provider text.
	ErrConnectFailed = errors.New("voice provider: connection failed")

	// ErrReceiptAudioMissing refines ErrSpeechUnavailable: the provider
	// returned text-only or empty PCM for a turn.
	ErrReceiptAudioMissing = fmt.Errorf("%w: provider audio missing", ErrSpeechUnavailable)

	// ErrReceiptInvariantSuppressed refines ErrSpeechUnavailable: provider PCM
	// was discarded because the spoken text violated the receipt invariant.
	ErrReceiptInvariantSuppressed = fmt.Errorf("%w: provider audio suppressed by receipt invariant", ErrSpeechUnavailable)
)

// InvariantReason is a closed, content-free category describing why
// EnforceReceiptInvariantReason rejected provider text. Values never carry
// transcript text, labels or identifiers and are safe to log.
type InvariantReason string

const (
	// InvariantReasonEmptyTranscript: the provider transcript was empty.
	InvariantReasonEmptyTranscript InvariantReason = "empty_transcript"
	// InvariantReasonRecipientMismatch: an accepted-receipt sentence named a
	// recipient other than the receipt recipient.
	InvariantReasonRecipientMismatch InvariantReason = "recipient_mismatch"
	// InvariantReasonProjectMismatch: the recipient matched but the project
	// clause was wrong, missing or unexpected.
	InvariantReasonProjectMismatch InvariantReason = "project_mismatch"
	// InvariantReasonLabelSeparatorMismatch: retained in the closed enum for
	// log compatibility; accepted receipts no longer produce it because
	// spoken labels are compared with separators folded to spaces.
	InvariantReasonLabelSeparatorMismatch InvariantReason = "label_separator_mismatch"
	// InvariantReasonFalseOutcomeClaim: an accepted-receipt sentence claimed
	// a different outcome (failed, not sent, queued, cancelled, recalled) or
	// one the receipt does not establish (read, seen).
	InvariantReasonFalseOutcomeClaim InvariantReason = "false_outcome_claim"
	// InvariantReasonNonCanonicalText: retained in the closed enum for log
	// compatibility; receipts now report the outcome-specific reasons below.
	InvariantReasonNonCanonicalText InvariantReason = "non_canonical_text"
	// InvariantReasonDeniedNonCanonical: the text is not one of the allowed
	// sentences for a denied receipt.
	InvariantReasonDeniedNonCanonical InvariantReason = "denied_non_canonical"
	// InvariantReasonUnknownNonCanonical: the text is not one of the allowed
	// sentences for an unknown (delivery unconfirmed) receipt.
	InvariantReasonUnknownNonCanonical InvariantReason = "unknown_non_canonical"
	// InvariantReasonAmbiguousNonCanonical: the text is not one of the allowed
	// sentences for an ambiguous receipt.
	InvariantReasonAmbiguousNonCanonical InvariantReason = "ambiguous_non_canonical"
	// InvariantReasonUnsupportedOutcome: the receipt outcome has no
	// allowlist.
	InvariantReasonUnsupportedOutcome InvariantReason = "unsupported_outcome"
)

// ReceiptInvariantError wraps ErrReceiptInvariantSuppressed with a closed,
// content-free Reason. It carries no transcript text or labels.
type ReceiptInvariantError struct {
	Reason InvariantReason
}

func (e *ReceiptInvariantError) Error() string {
	return fmt.Sprintf("%s (reason=%s)", ErrReceiptInvariantSuppressed.Error(), e.Reason)
}

func (e *ReceiptInvariantError) Unwrap() error { return ErrReceiptInvariantSuppressed }

// ErrTurnBudgetExhausted marks a provider call refused locally because the
// per-user provider turn budget is spent. Hosts wrap or alias it from their
// limiter; the session treats it as a confirmed local exhaustion only, never as
// an outage or account state.
var ErrTurnBudgetExhausted = errors.New("per-user voice provider turn rate limit exceeded")
