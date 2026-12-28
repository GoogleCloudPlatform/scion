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
	_ "embed"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// AudioUnavailableText is the display-only status shown beside an authorized
// outcome that no selected provider could speak. It is never synthesized,
// recorded as spoken or answered, or included in debug speech text.
const AudioUnavailableText = "Audio unavailable."

// recallRecoveryKind classifies a recall outcome that carries only Hub-authored
// wording and must still be heard rather than silently captioned.
type recallRecoveryKind int

const (
	recallRecoveryNone recallRecoveryKind = iota
	// recallRecoveryClarify is an ambiguous or needs-target recall: speak the
	// clarification question.
	recallRecoveryClarify
	// recallRecoveryUnverified is a found reply that cannot be repeated
	// reliably: speak the neutral disclosure, never the reply itself.
	recallRecoveryUnverified
)

// recallRecoveryFor reports whether out is a clarification or unverified
// fallback that is spoken as fixed Hub wording. A verified answer, an Inbox
// answer, a revoked source and every other terminal outcome are unchanged.
func recallRecoveryFor(out recallOutcome, facts recall.Facts) recallRecoveryKind {
	if out.speak || out.inbox != nil {
		return recallRecoveryNone
	}
	switch out.state {
	case AnswerSourceUnverifiedFallback:
		return recallRecoveryUnverified
	case AnswerSourceUnavailable, AnswerSourceAmbiguous:
		if facts.Status == recall.StatusAmbiguous || facts.Status == recall.StatusNeedsTarget ||
			out.fallbackReason == recall.FallbackReasonAmbiguousSource {
			return recallRecoveryClarify
		}
	}
	return recallRecoveryNone
}

// recallRecoveryVerified reports whether provider audio for approved text is
// verified by its own transcript. The reason is a closed content-free token.
func recallRecoveryVerified(approved, transcript string, checked bool) (bool, string) {
	if !checked {
		return false, "recall_recovery_unverified"
	}
	if reason := speech.VerifyExactTranscript(approved, transcript); reason != speech.VerifyOK {
		return false, "recall_recovery_" + string(reason)
	}
	return true, ""
}
