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
	"strings"
	"time"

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
	// NoDispatchNoAnswer is the neutral diagnostic for words that matched no
	// known limitation and are not a bare fragment: the session asserts neither
	// understanding nor a missing capability.
	NoDispatchNoAnswer NoDispatchCategory = "no_answer"
	// NoDispatchRecipientVerification: the recipient could not be verified, so
	// nothing was sent.
	NoDispatchRecipientVerification NoDispatchCategory = "recipient_verification"
)

const (
	// NoDispatchUnclearIntentText is spoken and captioned for unclear intent.
	NoDispatchUnclearIntentText = "I’m not sure what you’d like me to do. Nothing sent. Could you rephrase, or would you like me to ask an agent?"
	// NoDispatchUnsupportedText is spoken and captioned for a request that
	// produced no usable answer and matches no more specific limitation. It
	// claims only that the session cannot help directly.
	NoDispatchUnsupportedText = "I can’t help with that directly. Would you like me to ask an agent?"
	// NoDispatchTemporaryFailureText is spoken and captioned for a temporary
	// failure.
	NoDispatchTemporaryFailureText = "I couldn’t finish that just now, and nothing was sent. Please try again, or I can ask an agent."
	// NoDispatchRetryText is spoken when the turn failed and a spoken reply
	// could not be recognized (no transcript and no final evidence), so it
	// offers nothing it could not answer.
	NoDispatchRetryText = "I couldn’t finish that just now, and nothing was sent. Please try again."
	// NoDispatchRecipientVerificationText is spoken and captioned when the
	// recipient could not be verified. It asks for a complete restatement
	// because nothing from this turn is kept.
	NoDispatchRecipientVerificationText = "I couldn’t verify who that was for, so nothing was sent. Please say the whole request again, with the agent’s name."
	// NoDispatchBodyPromptText keeps the specific body prompt and asks for the
	// whole request, since nothing from this turn is kept.
	NoDispatchBodyPromptText = "What should the message say? Please say the whole request again."
	// NoDispatchOfferAskText answers an accepted agent offer. It asks for the
	// recipient and wording only and sends nothing.
	NoDispatchOfferAskText = "Nothing was sent. Who should I ask, and what should the message say?"
	// NoDispatchOfferDeclinedText answers a declined agent offer.
	NoDispatchOfferDeclinedText = "Okay, I won’t."

	// noDispatchOfferTTL bounds how long an agent offer stays answerable.
	noDispatchOfferTTL = 60 * time.Second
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
	if cat == NoDispatchUnsupported {
		switch {
		case isProjectCountQuery(transcript):
			return ProjectCountUnavailableText
		case isExplicitAssistantPriorAnswerQuery(transcript), isAmbiguousPriorAnswerQuery(transcript):
			return NoPriorAnswerText
		}
	}
	return NoDispatchUnsupportedText
}

// classifyNoPlanTurn categorizes a committed turn that ended with neither a
// tool call nor a direct outcome, from what was observed. text is the
// transcript, or the final sealed evidence text for audio-only turns.
//
//   - words that match a known limitation: unsupported, with its specific line
//   - a bare hesitation ("um uh"): unclear intent
//   - any other words: no_answer, the neutral "cannot help directly" line, which
//     neither guesses comprehension nor names a missing capability
//   - no words and final evidence with no words (unintelligible input): unclear
//   - no words and no final evidence (unavailable, conflicting, canceled or
//     absent): temporary failure (missing input)
func classifyNoPlanTurn(text string, ev *SealedEvidence) NoDispatchCategory {
	if strings.TrimSpace(text) != "" {
		switch {
		case isProjectCountQuery(text), isExplicitAssistantPriorAnswerQuery(text), isAmbiguousPriorAnswerQuery(text):
			return NoDispatchUnsupported
		case isFillerFragment(text):
			return NoDispatchUnclearIntent
		}
		return NoDispatchNoAnswer
	}
	if ev != nil && ev.Final && !ev.Unavailable && !ev.Conflicting && !ev.Canceled {
		return NoDispatchUnclearIntent
	}
	return NoDispatchTemporaryFailure
}

var fillerWords = map[string]bool{"um": true, "umm": true, "uh": true, "uhh": true, "er": true, "erm": true, "ah": true, "hm": true, "hmm": true, "mm": true, "mhm": true, "huh": true}

// isFillerFragment reports a bare hesitation such as "um uh": every word is a
// filler. Nothing else is guessed from the words.
func isFillerFragment(text string) bool {
	words := strings.Fields(normalizeOfferReply(text))
	if len(words) == 0 {
		return false
	}
	for _, w := range words {
		if !fillerWords[w] {
			return false
		}
	}
	return true
}

// repliesRecognizable reports whether the session has seen this turn that it
// can recognize a spoken reply: it has the user's words (typed or final
// evidence) or final evidence for the turn. Without it an offer could not be
// answered.
func repliesRecognizable(words string, ev *SealedEvidence) bool {
	return strings.TrimSpace(words) != "" || (ev != nil && ev.Final)
}

// noPlanTurnText returns the effective words of a no-plan turn.
func noPlanTurnText(transcript string, ev *SealedEvidence) string {
	if strings.TrimSpace(transcript) != "" {
		return transcript
	}
	if ev != nil && ev.Final && !ev.Unavailable && !ev.Conflicting && !ev.Canceled {
		return ev.Text
	}
	return ""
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
func classifySendOutcome(out SendOutcome) (NoDispatchCategory, string, bool) {
	if out.Stale {
		return "", "", false
	}
	switch out.Kind {
	case SendOutcomeClarifyRecipient:
		return NoDispatchRecipientVerification, "", true
	case SendOutcomeClarifyBody:
		// The specific body prompt stays; the category is unclear intent.
		return NoDispatchUnclearIntent, NoDispatchBodyPromptText, true
	case SendOutcomeNoticeNothingSent:
		return NoDispatchUnclearIntent, "", true
	case SendOutcomeQuiet:
		cat, ok := classifyQuietVerdict(out.Verdict.Reason)
		return cat, "", ok
	}
	return "", "", false
}

// emitNoDispatchLimitationLocked ends a turn that produced no usable answer
// and dispatched nothing with exactly one response: audible, with a caption
// that is the same fixed text, when playback is eligible (bundled speech, no
// provider call), and caption only when muted, away or superseded. text
// overrides the category's default line. It never dispatches and the timeline
// detail carries only the utterance ID and the category. A line that offers
// to ask an agent arms a bounded, single-use offer. Caller holds s.mu; it is
// released before return.
func (s *Session) emitNoDispatchLimitationLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, cat NoDispatchCategory, text, effectiveWords string, recognizable bool) error {
	if text == "" {
		text = noDispatchText(cat, effectiveWords)
	}
	if !recognizable && text == NoDispatchTemporaryFailureText {
		// A spoken reply could not be recognized this turn, so do not offer
		// something the next "yes" could not answer.
		text = NoDispatchRetryText
	}
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", in.UtteranceID+" category="+string(cat))
	if noDispatchOffersAgent(text) && s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		s.agentOffer = &agentOfferState{epoch: s.epoch, expires: s.clock().Add(noDispatchOfferTTL)}
	}
	return s.emitSpokenSpeechLocked(turnCtx, provider, in, turnEpoch, turnID, text, DirectOutcomeLimitation, false, noDispatchLocalSpeech(text), true)
}

// agentOfferState is the single-use, session- and epoch-bound answer window
// for a spoken "ask an agent?" offer. It holds no transcript, recipient or
// draft.
type agentOfferState struct {
	epoch   uint64
	expires time.Time
}

func noDispatchOffersAgent(text string) bool {
	switch text {
	case NoDispatchUnclearIntentText, NoDispatchUnsupportedText, NoDispatchTemporaryFailureText:
		return true
	}
	return false
}

var (
	agentOfferYes = map[string]bool{"yes": true, "yeah": true, "yep": true, "yes please": true, "sure": true, "ok": true, "okay": true, "please": true, "please do": true}
	agentOfferNo  = map[string]bool{"no": true, "nope": true, "no thanks": true, "no thank you": true, "stop": true, "cancel": true, "never mind": true, "nevermind": true, "forget it": true, "not now": true}
)

func normalizeOfferReply(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= 'a' && r <= 'z', r == ' ':
			b.WriteRune(r)
		case r == '\'' || r == '’':
		default:
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// tryHandleAgentOfferAfterPlanLocked answers an armed agent offer before any
// planned tool call can run. Every turn consumes the offer. A whole-utterance
// yes asks for the recipient and wording only; a whole-utterance no (or stop)
// declines; anything else proceeds as an ordinary turn. An offer from another
// epoch or past its expiry is discarded. Nothing here dispatches, drafts or
// retains anything. Caller holds s.mu; when handled is true s.mu is released.
func (s *Session) tryHandleAgentOfferAfterPlanLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, sealedEv *SealedEvidence) (bool, error) {
	offer := s.agentOffer
	if offer == nil {
		return false, nil
	}
	s.agentOffer = nil
	if offer.epoch != s.epoch || s.clock().After(offer.expires) {
		return false, nil
	}
	reply := normalizeOfferReply(noPlanTurnText(in.Transcript, sealedEv))
	var text, outcome string
	switch {
	case agentOfferYes[reply]:
		text, outcome = NoDispatchOfferAskText, "accepted"
	case agentOfferNo[reply]:
		text, outcome = NoDispatchOfferDeclinedText, "declined"
	default:
		return false, nil
	}
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", in.UtteranceID+" offer="+outcome)
	return true, s.emitSpokenSpeechLocked(turnCtx, provider, in, turnEpoch, turnID, text, DirectOutcomeLimitation, false, noDispatchLocalSpeech(text), true)
}

//go:embed assets/no_dispatch_unclear_intent_24k.pcm
var noDispatchUnclearIntentPCM []byte

//go:embed assets/no_dispatch_temporary_failure_24k.pcm
var noDispatchTemporaryFailurePCM []byte

//go:embed assets/no_dispatch_recipient_verification_24k.pcm
var noDispatchRecipientVerificationPCM []byte

//go:embed assets/no_dispatch_cant_help_directly_24k.pcm
var noDispatchCantHelpPCM []byte

//go:embed assets/no_dispatch_body_prompt_24k.pcm
var noDispatchBodyPromptPCM []byte

//go:embed assets/no_dispatch_retry_24k.pcm
var noDispatchRetryPCM []byte

//go:embed assets/no_dispatch_offer_ask_24k.pcm
var noDispatchOfferAskPCM []byte

//go:embed assets/no_dispatch_offer_declined_24k.pcm
var noDispatchOfferDeclinedPCM []byte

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
	case NoDispatchUnsupportedText:
		pcm = noDispatchCantHelpPCM
	case NoDispatchRetryText:
		pcm = noDispatchRetryPCM
	case NoDispatchBodyPromptText:
		pcm = noDispatchBodyPromptPCM
	case NoDispatchOfferAskText:
		pcm = noDispatchOfferAskPCM
	case NoDispatchOfferDeclinedText:
		pcm = noDispatchOfferDeclinedPCM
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
