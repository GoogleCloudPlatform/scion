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
	"context"
	_ "embed"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

// NoDispatchCategory classifies a completed turn that produced no usable
// answer and dispatched nothing. The four categories stay distinct in the
// spoken text, the caption and the content-free timeline detail, and none of
// them names a cause that was not observed.
type NoDispatchCategory string

const (
	// NoDispatchUnclearIntent: the request did not resolve to anything the
	// session could act on or answer.
	NoDispatchUnclearIntent NoDispatchCategory = "unclear_intent"
	// NoDispatchUnsupported: the request was understood but is not something
	// Voice Mode can do from here.
	NoDispatchUnsupported NoDispatchCategory = "unsupported"
	// NoDispatchTemporaryFailure: the turn could not be completed because the
	// evidence for it was unavailable or incomplete right now.
	NoDispatchTemporaryFailure NoDispatchCategory = "temporary_failure"
	// NoDispatchRecipientVerification: the recipient could not be verified, so
	// nothing was sent.
	NoDispatchRecipientVerification NoDispatchCategory = "recipient_verification"
)

const (
	// NoDispatchUnclearIntentText is spoken and captioned for unclear intent.
	NoDispatchUnclearIntentText = "I’m not sure what you’d like me to do. Nothing sent. Could you rephrase, or would you like me to ask an agent?"
	// NoDispatchUnsupportedText is spoken and captioned for an understood but
	// unsupported request: the existing truthful limitation, which adapters
	// and clients already depend on.
	NoDispatchUnsupportedText = DirectLimitationText
	// NoDispatchTemporaryFailureText is spoken and captioned for a temporary
	// failure.
	NoDispatchTemporaryFailureText = "I couldn’t finish that just now, and nothing was sent. Please try again, or I can ask an agent."
	// NoDispatchRecipientVerificationText is spoken and captioned when the
	// recipient could not be verified.
	NoDispatchRecipientVerificationText = "I couldn’t verify who that was for, so nothing was sent. Which agent did you mean?"
)

// noDispatchText returns the fixed Hub-authored line for a category. Known
// unsupported queries keep their specific truthful limitation.
func noDispatchText(cat NoDispatchCategory, transcript string) string {
	switch cat {
	case NoDispatchTemporaryFailure:
		return NoDispatchTemporaryFailureText
	case NoDispatchRecipientVerification:
		return NoDispatchRecipientVerificationText
	case NoDispatchUnclearIntent:
		return NoDispatchUnclearIntentText
	}
	switch {
	case isProjectCountQuery(transcript):
		return ProjectCountUnavailableText
	case isExplicitAssistantPriorAnswerQuery(transcript), isAmbiguousPriorAnswerQuery(transcript):
		return NoPriorAnswerText
	}
	return NoDispatchUnsupportedText
}

// classifyQuietVerdict maps a quiet guarded-send verdict reason to a spoken
// category. Reasons that are intentional silence (such as a withdrawal) return
// false and stay silent.
func classifyQuietVerdict(reason ground.Reason) (NoDispatchCategory, bool) {
	switch reason {
	case ground.ReasonRecipientNotGrounded, ground.ReasonRecipientInQuote,
		ground.ReasonRecipientAmbiguous, ground.ReasonRecipientDenied,
		ground.ReasonRecipientMismatch:
		return NoDispatchRecipientVerification, true
	case ground.ReasonMissingEvidence, ground.ReasonPartialEvidence,
		ground.ReasonConflictingEvidence, ground.ReasonCanceledEvidence,
		ground.ReasonUnknownOrigin:
		return NoDispatchTemporaryFailure, true
	case ground.ReasonNoIntent, ground.ReasonQuotedOrExample:
		return NoDispatchUnclearIntent, true
	}
	return "", false
}

// classifySendOutcome maps a guarded-send outcome that carries neither a
// receipt nor spoken text to a spoken category. A recipient clarification is a
// recipient verification failure; a body clarification or a nothing-sent
// notice is unclear intent; a quiet verdict follows classifyQuietVerdict.
// Drafts, stale turns and intentional silence stay as they are.
func classifySendOutcome(out SendOutcome) (NoDispatchCategory, bool) {
	if out.Stale {
		return "", false
	}
	switch out.Kind {
	case SendOutcomeClarifyRecipient:
		return NoDispatchRecipientVerification, true
	case SendOutcomeClarifyBody, SendOutcomeNoticeNothingSent:
		return NoDispatchUnclearIntent, true
	case SendOutcomeQuiet:
		return classifyQuietVerdict(out.Verdict.Reason)
	}
	return "", false
}

// emitNoDispatchLimitationLocked ends a turn that produced no usable answer
// and dispatched nothing with exactly one response: audible, with a caption
// that is the same fixed text, when playback is eligible (the speech is
// verified against that text before any frame is released), and caption only
// when muted, away, superseded or unverified. It never dispatches and the
// timeline detail carries only the utterance ID and the category. Caller holds
// s.mu; it is released before return.
func (s *Session) emitNoDispatchLimitationLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, cat NoDispatchCategory) error {
	text := noDispatchText(cat, in.Transcript)
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", in.UtteranceID+" category="+string(cat))
	return s.emitSpokenSpeechLocked(turnCtx, provider, in, turnEpoch, turnID, text, DirectOutcomeLimitation, false, noDispatchLocalSpeech(text), true)
}

//go:embed assets/no_dispatch_unclear_intent_24k.pcm
var noDispatchUnclearIntentPCM []byte

//go:embed assets/no_dispatch_temporary_failure_24k.pcm
var noDispatchTemporaryFailurePCM []byte

//go:embed assets/no_dispatch_recipient_verification_24k.pcm
var noDispatchRecipientVerificationPCM []byte

//go:embed assets/no_dispatch_cant_check_24k.pcm
var noDispatchCantCheckPCM []byte

//go:embed assets/no_dispatch_project_count_24k.pcm
var noDispatchProjectCountPCM []byte

//go:embed assets/no_dispatch_no_prior_answer_24k.pcm
var noDispatchNoPriorAnswerPCM []byte

// noDispatchLocalSpeech returns the bundled speech for a fixed no-dispatch
// line. The audio is the exact caption text, so playback needs no provider
// call and can never differ from its caption.
func noDispatchLocalSpeech(text string) *spokenLocalSpeech {
	var pcm []byte
	switch text {
	case NoDispatchUnclearIntentText:
		pcm = noDispatchUnclearIntentPCM
	case NoDispatchTemporaryFailureText:
		pcm = noDispatchTemporaryFailurePCM
	case NoDispatchRecipientVerificationText:
		pcm = noDispatchRecipientVerificationPCM
	case DirectLimitationText:
		pcm = noDispatchCantCheckPCM
	case ProjectCountUnavailableText:
		pcm = noDispatchProjectCountPCM
	case NoPriorAnswerText:
		pcm = noDispatchNoPriorAnswerPCM
	default:
		return nil
	}
	return &spokenLocalSpeech{Text: text, Frames: func(f AudioFormat) [][]byte {
		return pcmAssetFrames(pcm, receiptFallbackAssetRateHz, f)
	}}
}
