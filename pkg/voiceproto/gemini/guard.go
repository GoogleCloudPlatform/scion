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

import "github.com/GoogleCloudPlatform/scion/pkg/voiceproto"

// InvariantReason aliases the provider-neutral voiceproto.InvariantReason so
// existing callers and tests in pkg/voiceproto/gemini and pkg/hub/voice keep
// working unchanged.
type InvariantReason = voiceproto.InvariantReason

const (
	InvariantReasonEmptyTranscript        = voiceproto.InvariantReasonEmptyTranscript
	InvariantReasonRecipientMismatch      = voiceproto.InvariantReasonRecipientMismatch
	InvariantReasonProjectMismatch        = voiceproto.InvariantReasonProjectMismatch
	InvariantReasonLabelSeparatorMismatch = voiceproto.InvariantReasonLabelSeparatorMismatch
	InvariantReasonFalseOutcomeClaim      = voiceproto.InvariantReasonFalseOutcomeClaim
	InvariantReasonNonCanonicalText       = voiceproto.InvariantReasonNonCanonicalText
	InvariantReasonUnsupportedOutcome     = voiceproto.InvariantReasonUnsupportedOutcome
	InvariantReasonDeniedNonCanonical     = voiceproto.InvariantReasonDeniedNonCanonical
	InvariantReasonUnknownNonCanonical    = voiceproto.InvariantReasonUnknownNonCanonical
	InvariantReasonAmbiguousNonCanonical  = voiceproto.InvariantReasonAmbiguousNonCanonical
)

// IsAllowedDirectClarification delegates to the shared provider-neutral
// clarification check in pkg/voiceproto.
func IsAllowedDirectClarification(text string, directory []voiceproto.DirectoryAgent) bool {
	return voiceproto.IsAllowedDirectClarification(text, directory)
}

// ValidateDirectAnswer delegates to the shared provider-neutral direct-answer
// validator in pkg/voiceproto.
func ValidateDirectAnswer(text string, ctx voiceproto.DirectAnswerCheckContext) (voiceproto.DirectOutcome, bool) {
	return voiceproto.ValidateDirectAnswer(text, ctx)
}

// EnforceReceiptInvariant delegates to the shared provider-neutral receipt
// invariant check in pkg/voiceproto.
func EnforceReceiptInvariant(receipt voiceproto.ToolResultMessage, providerText string) (text string, overridden bool) {
	return voiceproto.EnforceReceiptInvariant(receipt, providerText)
}

// EnforceReceiptInvariantReason delegates to the shared provider-neutral
// receipt invariant check in pkg/voiceproto.
func EnforceReceiptInvariantReason(receipt voiceproto.ToolResultMessage, providerText string) (text string, reason InvariantReason) {
	return voiceproto.EnforceReceiptInvariantReason(receipt, providerText)
}

func enforceReceiptWithDirectory(receipt voiceproto.ToolResultMessage, providerText string, directory []voiceproto.DirectoryAgent) (string, InvariantReason) {
	return voiceproto.EnforceReceiptInvariantWithDirectory(receipt, providerText, directory)
}

func canonicalReceiptText(receipt voiceproto.ToolResultMessage) string {
	return voiceproto.CanonicalReceiptText(receipt)
}

// GenerateWaitingCuePCM delegates to voiceproto.GenerateWaitingCuePCM.
func GenerateWaitingCuePCM(format voiceproto.AudioFormat) []byte {
	return voiceproto.GenerateWaitingCuePCM(format)
}

func framePCM16(raw []byte, format voiceproto.AudioFormat) ([][]byte, error) {
	return voiceproto.FramePCM16(raw, format)
}
