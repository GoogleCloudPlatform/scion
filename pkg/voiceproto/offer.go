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
	"fmt"
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

func formatCatchupOfferText(count int) string {
	if count == 1 {
		return "You have 1 reply waiting. Select a reply to play it."
	}
	return fmt.Sprintf("You have %d replies waiting. Select a reply to play it.", count)
}

func formatRemainderOfferText(rec *ReplyRecord) string {
	if rec != nil {
		if sender := spokenName(rec.Sender); sender != "" {
			return "Playback paused. Select Play to hear the reply from " + sender + " again."
		}
	}
	return "Playback paused. Select Play to hear the reply again."
}

// awaitingSelectionCountLocked counts live pending replies waiting for
// explicit user selection (older backlog or interrupted replies).
func (s *Session) awaitingSelectionCountLocked() int {
	n := 0
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed && rec.AwaitExplicitSelection {
			n++
		}
	}
	return n
}

// filterLiveOfferIDsLocked retains only offered reply IDs that are still
// pending, undismissed, and awaiting explicit selection.
func (s *Session) filterLiveOfferIDsLocked(messageIDs []string) []string {
	live := make([]string, 0, len(messageIDs))
	for _, id := range messageIDs {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed && rec.AwaitExplicitSelection {
			live = append(live, id)
		}
	}
	return live
}

// emitOfferFallbackCaptionLocked emits a quiet inline caption for a suppressed
// or failed offer (zero playback.start, zero audio frames, zero session.error,
// zero reply.card mutation).
func (s *Session) emitOfferFallbackCaptionLocked(kind PlaybackKind, liveIDs []string, text string) {
	s.nextCaptionSeq++
	captionMsg := CaptionUpdateMessage{
		V:       ProtocolVersion,
		Type:    TypeCaptionUpdate,
		Epoch:   s.epoch,
		Speaker: CaptionSpeakerAssistant,
		SpanID:  fmt.Sprintf("cap_%04d", s.nextCaptionSeq),
		Seq:     s.nextCaptionSeq,
		Text:    text,
		Final:   true,
	}
	if s.offerStatusV1 {
		captionMsg.OfferKind = kind
		captionMsg.MessageIDs = slices.Clone(liveIDs)
	}
	_ = s.emitMessageLocked(captionMsg)
}

// startOfferLocked synthesizes and verifies an offer prompt fail-closed.
// Zero audio frames are released on provider error, unverified provider
// (checked == false), transcript verification failure, or mid-synthesis count
// shrinkage; a quiet inline fallback caption is emitted for live offered IDs
// and eligible fresh replies are drained afterward.
func (s *Session) startOfferLocked(ctx context.Context, kind PlaybackKind, messageIDs []string, refID, text string, frameCount int) {
	if !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 || len(messageIDs) == 0 {
		return
	}
	opGen := s.debugGenerationLocked() // bound at operation start, before synthesis
	offerCtx := WithSynthesisPurpose(ctx, SynthesisPurposeOffer)
	frames, transcript, checked, err := s.synthesizeVerifiedLocked(offerCtx, refID, text, frameCount, true)
	if errors.Is(err, errPlaybackSuperseded) {
		return
	}

	liveIDs := s.filterLiveOfferIDsLocked(messageIDs)
	if len(liveIDs) == 0 {
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}

	countShrank := kind == PlaybackKindCatchupOffer && len(liveIDs) != len(messageIDs)
	fallbackText := text
	if countShrank {
		fallbackText = formatCatchupOfferText(len(liveIDs))
	}

	if err != nil {
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(liveIDs), "", "offer_speech_synthesis_failed")
		s.recordDebugOfferOutcomeLocked(kind, firstID(liveIDs), text, "", false, VerifyOutcomeUnavailable, PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonSynthesisFailed}, "", 0, opGen)
		s.emitOfferFallbackCaptionLocked(kind, liveIDs, fallbackText)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	if !checked {
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(liveIDs), "", "offer_transcript_unverified")
		s.recordDebugOfferOutcomeLocked(kind, firstID(liveIDs), text, "", false, VerifyOutcomeUnavailable, PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonVerifyRejected}, "", 0, opGen)
		s.emitOfferFallbackCaptionLocked(kind, liveIDs, fallbackText)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	if reason := speech.VerifyOfferTranscript(text, transcript); reason != speech.VerifyOK {
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(liveIDs), "", "offer_"+string(reason))
		s.recordDebugOfferOutcomeLocked(kind, firstID(liveIDs), text, transcript, true, VerifyOutcomeFromReason(reason), PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonVerifyRejected}, "", 0, opGen)
		s.emitOfferFallbackCaptionLocked(kind, liveIDs, fallbackText)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	if countShrank {
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(liveIDs), "", "offer_stale_count")
		s.recordDebugOfferOutcomeLocked(kind, firstID(liveIDs), text, transcript, true, VerifyOutcomeOK, PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonSuperseded}, "", 0, opGen)
		s.emitOfferFallbackCaptionLocked(kind, liveIDs, fallbackText)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	if err := s.beginPlaybackWithFramesLocked(kind, liveIDs, text, frames, captionCorrelation{}); err != nil {
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, firstID(liveIDs), "", "offer_playback_start_failed")
		s.recordDebugOfferOutcomeLocked(kind, firstID(liveIDs), text, transcript, true, VerifyOutcomeOK, PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonPlaybackStartFailed}, "", 0, opGen)
		s.emitOfferFallbackCaptionLocked(kind, liveIDs, fallbackText)
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	var pbID string
	var gen uint64
	if s.activePlayback != nil {
		pbID = s.activePlayback.PlaybackID
		gen = s.activePlayback.Generation
	}
	s.recordDebugOfferOutcomeLocked(kind, firstID(liveIDs), text, transcript, true, VerifyOutcomeOK, PlaybackOutcome{Status: PlaybackStatusOK, Reason: DebugReasonPendingAck}, pbID, gen, opGen)
}

// drainOrOfferCatchupLocked enforces fresh-reply priority over optional
// catch-up offers. If a fresh live reply (AwaitExplicitSelection == false) is
// eligible, it plays first while keeping catchupAfterNextTurn armed if older
// backlog remains. Once no fresh reply is eligible, any armed catch-up offer
// runs for awaiting-selection backlog items only.
func (s *Session) drainOrOfferCatchupLocked(ctx context.Context) {
	if !s.canEmitAudioLocked() || s.autoReplyDeferredLocked() ||
		s.pendingReplyPlay != nil || s.activeReplyPlay != nil {
		return
	}
	if s.nextPlayableReplyLocked() != nil {
		if s.catchupAfterNextTurn && s.awaitingSelectionCountLocked() == 0 {
			s.catchupAfterNextTurn = false
		}
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	if s.deferredGroupedCatchup && s.catchupRecapV1 {
		s.deferredGroupedCatchup = false
		s.startGroupedCatchupLocked(ctx)
		return
	}
	if s.catchupAfterNextTurn {
		if s.catchupRecapV1 && len(s.eligibleCatchupRecapRecordsLocked()) >= 2 {
			s.catchupAfterNextTurn = false
			s.startGroupedCatchupLocked(ctx)
			return
		}
		if s.awaitingSelectionCountLocked() > 0 {
			s.startCatchupOfferLocked(ctx)
			return
		}
		s.catchupAfterNextTurn = false
	}
	s.maybeStartNextPendingReplyLocked(ctx)
}

// maybeTriggerDeferredCatchupLocked runs an armed catch-up offer after a
// prioritized fresh reply ends in speech failure, preserving explicit user
// interruption, away state, and dismissal.
func (s *Session) maybeTriggerDeferredCatchupLocked(ctx context.Context) {
	if !s.catchupAfterNextTurn || s.interruptedReplyID != "" || !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 {
		return
	}
	if s.nextPlayableReplyLocked() != nil {
		return
	}
	if s.catchupRecapV1 && len(s.eligibleCatchupRecapRecordsLocked()) >= 2 {
		s.catchupAfterNextTurn = false
		s.startGroupedCatchupLocked(ctx)
		return
	}
	if s.awaitingSelectionCountLocked() > 0 {
		s.startCatchupOfferLocked(ctx)
		return
	}
	s.catchupAfterNextTurn = false
}

func (s *Session) startCatchupOfferLocked(ctx context.Context) {
	if !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 {
		return
	}
	s.catchupAfterNextTurn = false
	ids := make([]string, 0, len(s.pendingOrder))
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed && rec.AwaitExplicitSelection {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		s.maybeStartNextPendingReplyLocked(ctx)
		return
	}
	s.catchupOffered = true
	text := formatCatchupOfferText(len(ids))
	s.startOfferLocked(ctx, PlaybackKindCatchupOffer, ids, "catchup_offer", text, 4)
}
