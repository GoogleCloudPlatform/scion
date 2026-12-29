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
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// Deterministic spoken and captioned phrases for the absent-transcript Inbox
// confirmation guard.
const (
	InboxConfirmPromptText       = "Do you want me to read your Scion Inbox?"
	InboxConfirmDeclinedText     = "Okay, I won't read your Scion Inbox."
	InboxConfirmUnverifiableText = "I couldn’t confirm your answer, so I left your Inbox closed."
	InboxUnverifiedRequestText   = "I couldn’t verify an Inbox request, so I left your Inbox closed."
	// DefaultPendingInboxConfirmTTL bounds how long a pending Inbox read
	// confirmation remains valid before expiring automatically.
	DefaultPendingInboxConfirmTTL = 2 * time.Minute
)

// VerifiedSpeechInputReporter is an optional Provider interface reporting
// whether audio-only turns from this provider can carry independent verified
// speech input evidence (for example, OpenAI input audio transcription vs.
// Gemini Live without inputAudioTranscription).
type VerifiedSpeechInputReporter interface {
	HasVerifiedSpeechInput() bool
}

func (s *Session) providerCanVerifySpokenAnswerLocked() bool {
	if s.hasCatalog {
		return s.catalogFacts.ProviderHasVerifiedSpeechInput
	}
	if r, ok := s.provider.(VerifiedSpeechInputReporter); ok {
		return r.HasVerifiedSpeechInput()
	}
	return true
}

func (s *Session) callerCanOpenInboxLocked() bool {
	if !s.hasCatalog {
		return false
	}
	return s.catalogFacts.CallerCanOpenInbox
}

// spokenSendVerificationLocked returns the provider's verified-speech-input
// capability only when an authoritative source (catalog facts or an explicit
// reporter) exists; otherwise it returns nil (unknown).
func (s *Session) spokenSendVerificationLocked() *bool {
	var v bool
	if s.hasCatalog {
		v = s.catalogFacts.ProviderHasVerifiedSpeechInput
	} else if r, ok := s.provider.(VerifiedSpeechInputReporter); ok {
		v = r.HasVerifiedSpeechInput()
	} else {
		return nil
	}
	return &v
}

type pendingInboxConfirm struct {
	Epoch       uint64
	UtteranceID string
	AskedAt     time.Time
}

func (s *Session) clearPendingInboxConfirmLocked() {
	s.recall.pendingInboxConfirm = nil
}

func (s *Session) hasActivePendingInboxConfirmLocked() bool {
	p := s.recall.pendingInboxConfirm
	if p == nil {
		return false
	}
	if p.Epoch != s.epoch {
		s.recall.pendingInboxConfirm = nil
		return false
	}
	if !p.AskedAt.IsZero() && s.clock().UTC().Sub(p.AskedAt) > DefaultPendingInboxConfirmTTL {
		s.recall.pendingInboxConfirm = nil
		return false
	}
	return true
}

func normalizeInboxConfirmText(text string) string {
	trimmed := strings.TrimSpace(strings.ToLower(text))
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	lastSpace := false
	for _, r := range trimmed {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'':
			b.WriteRune(r)
			lastSpace = false
		case unicode.IsSpace(r) || r == ',' || r == ';' || r == ':':
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
		case r == '.' || r == '!' || r == '?':
			// Strip sentence punctuation.
		default:
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// isInboxConfirmAffirmative reports whether text is an explicit affirmative
// response to InboxConfirmPromptText. Send-shaped utterances and withdrawals
// never match.
func isInboxConfirmAffirmative(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	if ground.IsWithdrawal(text) || ground.HasSendShape(text) {
		return false
	}
	switch normalizeInboxConfirmText(text) {
	case "yes", "yeah", "yep", "yup", "sure", "okay", "ok", "please",
		"yes please", "yeah please", "sure please", "ok please", "okay please",
		"go ahead", "yes go ahead", "sure go ahead",
		"read it", "yes read it",
		"read my inbox", "yes read my inbox",
		"read my scion inbox", "yes read my scion inbox",
		"check my inbox", "yes check my inbox",
		"check my scion inbox", "yes check my scion inbox":
		return true
	}
	return false
}

// isInboxConfirmDecline reports whether text is an explicit decline or
// cancellation of InboxConfirmPromptText. Send-shaped utterances do not match
// so they clear the pending confirmation and flow as ordinary unrelated turns.
func isInboxConfirmDecline(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	if ground.HasSendShape(text) {
		return false
	}
	if ground.IsWithdrawal(text) {
		return true
	}
	switch normalizeInboxConfirmText(text) {
	case "no", "nope", "nah", "no thanks", "no thank you", "not now",
		"skip", "skip it", "decline", "no don't", "no do not",
		"don't read it", "do not read it",
		"don't read my inbox", "do not read my inbox",
		"don't read my scion inbox", "do not read my scion inbox":
		return true
	}
	return false
}

// emitInboxConfirmSpeechLocked discards any unused planning audio cached under
// in.UtteranceID and speaks/captions a Hub-authored confirmation, decline, or
// limitation phrase using fresh remote synthesis (empty refID avoids colliding
// with seenReceiptRefs[in.UtteranceID]). Caller holds s.mu; releases s.mu.
func (s *Session) emitInboxConfirmSpeechLocked(
	turnCtx context.Context,
	provider Provider,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	direct DirectOutcome,
) error {
	discardLocalSpeech(provider, in.UtteranceID)
	pbKind := PlaybackKindReceipt
	if direct.Kind == DirectOutcomeClarification {
		pbKind = PlaybackKindClarification
	}
	notify := s.onOutboundReady
	if !s.speechAllowedForTurnLocked() {
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), true)
		s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, "", false, DebugReasonTextOnlyFallback)
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	clarifyCtx := WithSynthesisPurpose(turnCtx, SynthesisPurposeClarification)
	verifyExact := requiresExactDirectVerification(direct.Kind)
	frames, directTranscript, checked, synthErr := s.synthesizeVerifiedLocked(clarifyCtx, "", direct.Text, 4, verifyExact)
	if synthErr != nil {
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_inbox_confirm_caption")
			s.mu.Unlock()
			return nil
		}
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), true)
		if verifyExact && (!errors.Is(synthErr, errPlaybackSuperseded) || errors.Is(synthErr, errPlaybackGateDenied)) && s.canEmitAudioLocked() && s.activePlayback == nil {
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "inbox_confirm_synthesis_failed")
			s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
		}
		s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, "", false, DebugReasonTextOnlyFallback)
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_inbox_confirm_synthesis")
		s.mu.Unlock()
		return nil
	}
	if !s.canEmitAudioLocked() || s.activePlayback != nil {
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), true)
		s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, directTranscript, false, DebugReasonTextOnlyFallback)
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	if verifyExact && (!checked || speech.VerifyExactTranscript(direct.Text, directTranscript) != speech.VerifyOK) {
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "inbox_confirm_speech_unverified")
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), true)
		s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
		s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, directTranscript, false, DebugReasonTextOnlyFallback)
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	directCorr := captionCorrelation{
		UtteranceID:       in.UtteranceID,
		OutcomeKind:       direct.Kind,
		SkipVisibleRecord: true,
	}
	if err := s.beginPlaybackWithFramesLocked(pbKind, nil, direct.Text, frames, directCorr); err != nil {
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), true)
		if verifyExact && s.canEmitAudioLocked() && s.activePlayback == nil {
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "inbox_confirm_playback_failed")
			s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
		}
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	directCorr.RequestID = in.RequestID
	s.recordDebugPlaybackStartedLocked(pbKind, nil, direct.Text, directTranscript, directCorr, debugPlaybackMeta{
		entryKind:             DebugEntryDirectClarification,
		turnID:                turnID,
		rawProviderTranscript: directTranscript,
		hasRawTranscript:      directTranscript != "",
	})
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return nil
}

// askInboxConfirmLocked records a pending Inbox confirmation and speaks and
// captions InboxConfirmPromptText without invoking the recaller or any access
// check. When the session's provider cannot verify a spoken follow-up answer
// (e.g. ProviderHasVerifiedSpeechInput == false), it skips the unanswerable
// confirmation prompt, leaves pendingInboxConfirm nil, and speaks and captions
// InboxUnverifiedRequestText once. Caller holds s.mu; releases s.mu before
// returning.
func (s *Session) askInboxConfirmLocked(
	ctx context.Context,
	provider Provider,
	in *CommittedTurn,
	reqID string,
	turnEpoch, turnID uint64,
) error {
	now := s.clock().UTC()
	if !s.providerCanVerifySpokenAnswerLocked() {
		s.recall.pendingInboxConfirm = nil
		answerKind := AnswerKindRecall
		if s.inboxReadV1 && s.callerCanOpenInboxLocked() {
			answerKind = AnswerKindInbox
		}
		s.emitAnswerSourceLocked(in.UtteranceID, reqID, recallOutcome{
			state:      AnswerSourceAmbiguous,
			answerKind: answerKind,
			text:       InboxUnverifiedRequestText,
			asOf:       now,
		})
		return s.emitInboxConfirmSpeechLocked(
			ctx,
			provider,
			in,
			turnEpoch,
			turnID,
			DirectOutcome{Kind: DirectOutcomeLimitation, Text: InboxUnverifiedRequestText},
		)
	}
	s.recall.pendingInboxConfirm = &pendingInboxConfirm{
		Epoch:       turnEpoch,
		UtteranceID: in.UtteranceID,
		AskedAt:     now,
	}
	s.emitAnswerSourceLocked(in.UtteranceID, reqID, recallOutcome{
		state: AnswerSourceAmbiguous,
		text:  InboxConfirmPromptText,
		asOf:  now,
	})
	return s.emitInboxConfirmSpeechLocked(
		ctx,
		provider,
		in,
		turnEpoch,
		turnID,
		DirectOutcome{Kind: DirectOutcomeClarification, Text: InboxConfirmPromptText},
	)
}

// tryHandlePendingInboxConfirmFastPathLocked handles a trusted-transcript
// response to an active Inbox confirmation before provider planning. Any
// trusted-transcript turn consumes the pending confirmation: an explicit
// affirmative reads the Inbox, an explicit decline/cancel dismisses it without
// reading, and any unrelated turn clears it and falls through normally.
// Caller holds s.mu; when handled is true, s.mu has been released.
func (s *Session) tryHandlePendingInboxConfirmFastPathLocked(
	turnCtx context.Context,
	provider Provider,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	dg *turnDiag,
) (bool, error) {
	if !s.hasActivePendingInboxConfirmLocked() {
		return false, nil
	}
	if strings.TrimSpace(in.Transcript) == "" {
		// Audio-only turn: wait for provider input evidence after planning.
		return false, nil
	}
	s.recall.pendingInboxConfirm = nil

	if isInboxConfirmAffirmative(in.Transcript) {
		dg.fastPath(TurnOpRead, inputCategoryFor(in.Transcript, nil))
		return true, s.runConfirmedInboxReadLocked(withTurnDiag(turnCtx, dg), in, turnEpoch, turnID)
	}
	if isInboxConfirmDecline(in.Transcript) {
		dg.fastPath(TurnOpNone, inputCategoryFor(in.Transcript, nil))
		return true, s.emitInboxConfirmSpeechLocked(
			turnCtx,
			provider,
			in,
			turnEpoch,
			turnID,
			DirectOutcome{Kind: DirectOutcomeAnswer, Text: InboxConfirmDeclinedText},
		)
	}
	// Unrelated turn: confirmation is already cleared; let normal routing run.
	return false, nil
}

// tryHandlePendingInboxConfirmAfterPlanLocked handles an audio-only response to
// an active Inbox confirmation after provider planning produces any sealed
// input evidence. Every turn consumes the pending confirmation: an explicit
// affirmative reads the Inbox (and never sends), an explicit decline/cancel
// dismisses it without reading, and an unrelated or unverified turn clears it
// and proceeds normally. Caller holds s.mu; when handled is true, s.mu has
// been released.
func (s *Session) tryHandlePendingInboxConfirmAfterPlanLocked(
	turnCtx context.Context,
	provider Provider,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	plan ProviderPlan,
	dg *turnDiag,
) (bool, error) {
	if !s.hasActivePendingInboxConfirmLocked() {
		return false, nil
	}
	s.recall.pendingInboxConfirm = nil

	utterance := utteranceTextForTurn(in, plan)
	if isInboxConfirmAffirmative(utterance) {
		discardLocalSpeech(provider, in.UtteranceID)
		return true, s.runConfirmedInboxReadLocked(withTurnDiag(turnCtx, dg), in, turnEpoch, turnID)
	}
	if isInboxConfirmDecline(utterance) {
		return true, s.emitInboxConfirmSpeechLocked(
			turnCtx,
			provider,
			in,
			turnEpoch,
			turnID,
			DirectOutcome{Kind: DirectOutcomeAnswer, Text: InboxConfirmDeclinedText},
		)
	}
	// When no independent transcript/evidence is available on the confirmation
	// response turn, never loop back to another confirmation prompt and never
	// turn the unverified response into a send: clear pending state and speak
	// one truthful limitation while letting unrelated non-Inbox turns proceed.
	if strings.TrimSpace(utterance) == "" {
		isRepeatedInbox := plan.ReadCall != nil && isInboxCall(plan.ReadCall)
		isSendProposal := plan.ToolCall != nil
		isEmptyPlan := plan.ReadCall == nil && plan.ToolCall == nil &&
			plan.PendingReplyCall == nil && plan.RequestHelpCall == nil &&
			plan.ProposeMemoryCall == nil && plan.ListMemoryCall == nil &&
			plan.Direct == nil && strings.TrimSpace(plan.DirectReply) == ""
		if isRepeatedInbox || isSendProposal || isEmptyPlan {
			return true, s.emitInboxConfirmSpeechLocked(
				turnCtx,
				provider,
				in,
				turnEpoch,
				turnID,
				DirectOutcome{Kind: DirectOutcomeLimitation, Text: InboxConfirmUnverifiableText},
			)
		}
	}
	// Unrelated turn: confirmation is already cleared.
	return false, nil
}

// runConfirmedInboxReadLocked performs a Hub-owned, read-only Scion Inbox read
// after the user explicitly confirmed InboxConfirmPromptText. It never calls
// the dispatcher and never requires a provider toolResponse round trip. Caller
// holds s.mu; releases s.mu before returning.
func (s *Session) runConfirmedInboxReadLocked(
	ctx context.Context,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
) error {
	reqID := in.RequestID
	recaller := s.recall.recaller
	enabled := s.recall.enabled
	allowedKinds := s.allowedReadKindsLocked()
	kindsOK := recall.HasKind(allowedKinds, recall.KindInbox)
	fallbackObserver := s.recall.fallbackObserver
	hasCatalog := s.hasCatalog
	catalogSnap := s.effectiveCatalogLocked()

	if hasCatalog {
		if err := (recall.FactRequest{Kind: recall.KindInbox}).ValidateForKinds(catalogSnap.AllowedReadKinds()); err != nil {
			s.catalogDiag.DisabledReads++
			s.recordTimelineLocked(TimelineReadDisabled, s.generation, "", "", string(recall.KindInbox))
			s.emitRecallTerminalLocked(in.UtteranceID, reqID, AnswerSourceUnavailableHere, unavailableTextForKind(recall.KindInbox), nil, s.clock().UTC())
			notify := s.onOutboundReady
			s.mu.Unlock()
			if notify != nil {
				notify()
			}
			return nil
		}
	}

	allowed := s.allowRecallReadLocked()
	if !allowed || !enabled {
		s.catalogDiag.DisabledReads++
		s.recordTimelineLocked(TimelineReadDisabled, s.generation, "", "", "recall_disabled_or_rate_limited")
	}
	readTimeout := s.recall.readTimeout
	if readTimeout <= 0 {
		readTimeout = DefaultRecallReadTimeout
	}
	checkingDelay := s.recall.checkingDelay
	if checkingDelay == 0 {
		checkingDelay = DefaultRecallCheckingDelay
	}
	s.mu.Unlock()

	query := recall.Query{Requests: []recall.FactRequest{{Kind: recall.KindInbox}}}
	facts := recall.Facts{Status: recall.StatusUnavailable, Reason: string(AnswerReasonReadFailed)}
	var transientReadErr bool
	switch {
	case !kindsOK:
		facts.Reason = string(AnswerReasonUnavailableHere)
	case recaller != nil && enabled && allowed:
		facts, _, _, _, transientReadErr = s.readWithChecking(ctx, recaller, false, query, in.UtteranceID, reqID, turnEpoch, turnID, readTimeout, checkingDelay)
	}
	if facts.AsOf.IsZero() {
		facts.AsOf = s.clock().UTC()
	}

	s.mu.Lock()
	if transientReadErr || facts.Status == recall.StatusTimeout {
		s.catalogDiag.TransientReadErrors++
		s.recordTimelineLocked(TimelineReadFailed, s.generation, "", "", string(facts.Status))
	}
	if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_confirmed_inbox_read")
		s.mu.Unlock()
		return nil
	}

	var spoken SpokenResponse
	if facts.Status == recall.StatusOK && facts.Inbox != nil && facts.Inbox.AnyOK() {
		spoken = SpokenResponse{Text: recall.InboxSpeech(facts.Inbox), FrameCount: 4}
	}
	out := s.legacyShapedOutcomeLocked(decideInboxOutcome(spoken, facts, false))

	var frames [][]byte
	var recallTranscript string
	if out.speak && s.speechAllowedForTurnLocked() {
		fc := out.frames
		if fc <= 0 {
			fc = 4
		}
		synthCtx := WithSynthesisPurpose(ctx, SynthesisPurposeClarification)
		f, tr, _, synthErr := s.synthesizeVerifiedLocked(synthCtx, "", out.text, fc, false)
		if synthErr == nil {
			frames = f
			recallTranscript = tr
		}
		if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_confirmed_inbox_synthesis")
			s.mu.Unlock()
			return nil
		}
	}
	s.mu.Unlock()

	if cites := recallAccessCites(out); len(cites) > 0 && recaller != nil {
		ok, accessErr := recaller.CheckAccess(ctx, cites)
		if accessErr != nil || !ok {
			out = recallOutcome{
				state:          AnswerSourceAccessChanged,
				text:           RecallAccessChangedText,
				asOf:           facts.AsOf,
				answerKind:     out.answerKind,
				fallbackReason: recall.FallbackReasonAccessRevoked,
			}
			frames = nil
		}
	}

	s.mu.Lock()
	if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_confirmed_inbox_emit")
		s.mu.Unlock()
		return nil
	}
	if out.state == AnswerSourceAccessChanged {
		s.recall.focus = nil
	}
	if s.activePlayback != nil {
		frames = nil
	}
	s.emitAnswerSourceLocked(in.UtteranceID, reqID, out)
	if len(frames) > 0 && s.canEmitAudioLocked() {
		if err := s.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, out.text, frames, captionCorrelation{
			UtteranceID: in.UtteranceID,
			VisibleKind: VisibleAnswerRecall,
		}); err == nil {
			s.recordDebugPlaybackStartedLocked(PlaybackKindReceipt, nil, out.text, recallTranscript, captionCorrelation{
				RequestID:   reqID,
				UtteranceID: in.UtteranceID,
			}, debugPlaybackMeta{
				entryKind:             DebugEntryRecallTurn,
				turnID:                turnID,
				rawProviderTranscript: recallTranscript,
				hasRawTranscript:      recallTranscript != "",
			})
			notify := s.onOutboundReady
			s.mu.Unlock()
			s.recordAndObserveRecallFallback(fallbackObserver, facts, out, !allowed)
			if notify != nil {
				notify()
			}
			return nil
		}
	}
	s.recordDebugTextTurnLocked(DebugEntryRecallTurn, turnID, reqID, in.UtteranceID, out.text, recallTranscript, false, DebugReasonTextOnlyFallback)
	s.emitTextReceiptWithVisibleKindLocked("", in.UtteranceID, out.text, DirectOutcomeNone, VisibleAnswerRecall)
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", in.UtteranceID)
	if s.inFlightTurnID == turnID {
		s.inFlightTurnID = 0
		s.inFlightCancel = nil
	}
	if s.canEmitAudioLocked() && s.activePlayback == nil {
		s.drainOrOfferCatchupLocked(ctx)
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	s.recordAndObserveRecallFallback(fallbackObserver, facts, out, !allowed)
	if notify != nil {
		notify()
	}
	return nil
}
