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
)

// PendingCardPlay is a bounded single-slot request admitted from a client's
// card.action("selected") envelope for asynchronous synthesis and playback.
type PendingCardPlay struct {
	Epoch     uint64
	MessageID string
	AttemptID string
	Rendition RenditionKind
}

// CardPlayGate is consulted by RunPendingCardPlay before synthesizing an
// admitted card-play request (for example standing and reply-access rechecks).
// Returning a non-nil error skips synthesis for the attempt.
type CardPlayGate func(ctx context.Context, p *PendingCardPlay) error

// PlayRetryNegotiated reports whether the current epoch negotiated
// play_retry_v1.
func (s *Session) PlayRetryNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playRetryV1
}

// ReplyStateNegotiated reports whether the current epoch negotiated
// reply_state_v1.
func (s *Session) ReplyStateNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replyStateV1
}

// CardPlayReady returns a capacity-1 channel signalled whenever a
// card.action("selected") request is admitted into the single-slot worker
// queue. Signals coalesce; consumers must drain with RunPendingCardPlay.
func (s *Session) CardPlayReady() <-chan struct{} {
	return s.cardPlayNotify
}

// AdmitCardAction synchronously validates and handles displayed/dismissed card
// actions, and performs non-blocking admission for card.action("selected").
// When admitted is true, a PendingCardPlay has been queued and CardPlayReady()
// signalled for RunPendingCardPlay.
func (s *Session) AdmitCardAction(msg CardActionMessage) (admitted bool, err error) {
	if err := msg.Validate(); err != nil {
		return false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		if msg.Action == CardActionSelected {
			refusal := "not_reconciled"
			if !s.connected {
				refusal = "disconnected"
			}
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_eligibility",
				Outcome:           "refused",
				MessageID:         msg.MessageID,
				PlayRefusalReason: refusal,
				ManualPlay:        true,
			})
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_terminal",
				Outcome:           "refused",
				MessageID:         msg.MessageID,
				PlayRefusalReason: refusal,
				ManualPlay:        true,
			})
		}
		return false, err
	}
	if msg.AttemptID != "" && !s.playRetryV1 {
		err := errors.New("attempt_id requires play_retry_v1 capability")
		s.emitErrorLocked(ErrCodeInvalidMessage, err.Error(), true, "")
		return false, err
	}
	if msg.Rendition != "" && !s.replyRendererV1 {
		err := errors.New("rendition requires negotiated reply_renderer_v1 capability")
		s.emitErrorLocked(ErrCodeInvalidMessage, err.Error(), true, "")
		return false, err
	}
	s.lastActivity = s.clock()

	rec, ok := s.replies[msg.MessageID]
	if !ok {
		if msg.Action == CardActionSelected {
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_eligibility",
				Outcome:           "refused",
				MessageID:         msg.MessageID,
				PlayRefusalReason: "reply_not_found",
				ManualPlay:        true,
			})
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_terminal",
				Outcome:           "refused",
				MessageID:         msg.MessageID,
				PlayRefusalReason: "reply_not_found",
				ManualPlay:        true,
			})
			s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayUnavailable, "unknown or unavailable reply card", msg.MessageID, msg.AttemptID)
		}
		return false, fmt.Errorf("unknown reply message_id %q", msg.MessageID)
	}

	switch msg.Action {
	case CardActionDisplayed:
		// Strict invariant: card.action(displayed) != playback.ack(completed).
		rec.CardDisplayed = true
		return false, nil

	case CardActionDismissed:
		rec.Dismissed = true
		s.removePendingLocked(msg.MessageID)
		if s.pendingCardPlay != nil && s.pendingCardPlay.MessageID == msg.MessageID {
			s.dropPendingCardPlayLocked("superseded")
		}
		if s.activeCardPlay != nil && s.activeCardPlay.MessageID == msg.MessageID {
			s.cancelInFlightSynthLocked()
		}
		if s.pendingReplyPlay != nil && s.pendingReplyPlay.MessageID == msg.MessageID {
			s.pendingReplyPlay = nil
		}
		if s.activeReplyPlay != nil && s.activeReplyPlay.MessageID == msg.MessageID {
			s.cancelInFlightSynthLocked()
		}
		if s.replyRendererAllowed && s.activeSynthMessageID == msg.MessageID {
			s.cancelInFlightSynthLocked()
		}
		if s.activePlayback != nil && s.activePlayback.Kind == PlaybackKindReply && slices.Contains(s.activePlayback.MessageIDs, msg.MessageID) {
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "reply card dismissed",
				timelineDetail: "card_dismissed",
				replyState:     CardPlaybackPending,
				emitCard:       false,
			})
		}
		// If a grouped catch-up recap covering this dismissed ID is
		// synthesizing or playing, immediately stop it, release the claim,
		// emit 0 further audio frames, and clear the stale combined recap text.
		if slices.Contains(s.activeRecapSynthIDs, msg.MessageID) {
			s.cancelInFlightSynthLocked()
			s.activeRecapSynthIDs = nil
			s.releaseRecapClaimLocked()
		}
		if pb := s.activePlayback; pb != nil && pb.Kind == PlaybackKindCatchupRecap && slices.Contains(pb.MessageIDs, msg.MessageID) {
			recapID := pb.RecapID
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "included reply dismissed",
				timelineDetail: "recap_item_dismissed",
			})
			s.releaseRecapClaimLocked()
			s.emitRecapStatusCaptionLocked(recapID, RecapStatusInterrupted, nil, "", true)
		}
		s.pendingReplyAcks = append(s.pendingReplyAcks, ReplyAckEvent{
			MessageID: msg.MessageID,
			Action:    ReplyAckDismissed,
		})
		s.pruneRetainedRepliesLocked()
		return false, nil

	case CardActionSelected:
		if rec.Dismissed {
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_eligibility",
				Outcome:           "refused",
				MessageID:         msg.MessageID,
				PlayRefusalReason: "reply_not_found",
				ManualPlay:        true,
			})
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_terminal",
				Outcome:           "refused",
				MessageID:         msg.MessageID,
				PlayRefusalReason: "reply_not_found",
				ManualPlay:        true,
			})
			err := fmt.Errorf("reply %q is no longer available to play", msg.MessageID)
			s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayUnavailable, err.Error(), msg.MessageID, msg.AttemptID)
			return false, err
		}

		// Explicit selection while away or during active capture must remain
		// silent, leave the card recoverable, and preserve any active utterance.
		if !s.canEmitAudioLocked() {
			refusal := "unknown"
			switch {
			case !s.connected:
				refusal = "disconnected"
			case !s.reconciled:
				refusal = "not_reconciled"
			case s.talking || s.activeInput != nil:
				refusal = "active_input"
			}
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_eligibility",
				Outcome:           "refused",
				MessageID:         msg.MessageID,
				PlayRefusalReason: refusal,
				ManualPlay:        true,
			})
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_terminal",
				Outcome:           "refused",
				MessageID:         msg.MessageID,
				PlayRefusalReason: refusal,
				ManualPlay:        true,
			})
			if s.talking || s.activeInput != nil {
				err := errors.New("cannot play selected card while input capture is active")
				s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayCaptureActive, err.Error(), msg.MessageID, msg.AttemptID)
				return false, err
			}
			err := errors.New("cannot play selected card while user is away")
			s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayAway, err.Error(), msg.MessageID, msg.AttemptID)
			return false, err
		}

		// Same-card duplicate-tap dedup: keep the in-flight or queued attempt
		// undisturbed when the requested rendition is unchanged (switching
		// summary <-> full supersedes the prior attempt).
		samePending := s.pendingCardPlay != nil && s.pendingCardPlay.MessageID == msg.MessageID && s.pendingCardPlay.Epoch == s.epoch &&
			(msg.Rendition == "" || msg.Rendition == s.pendingCardPlay.Rendition)
		sameActive := s.activeCardPlay != nil && s.activeCardPlay.MessageID == msg.MessageID && s.activeCardPlay.Epoch == s.epoch &&
			(msg.Rendition == "" || msg.Rendition == s.activeCardPlay.Rendition)
		if samePending || sameActive {
			if s.playRetryV1 {
				s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayBusy, "card playback already in progress", msg.MessageID, msg.AttemptID)
			}
			return false, nil
		}

		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:             "reply.play_eligibility",
			Outcome:           "ok",
			MessageID:         msg.MessageID,
			PlayRefusalReason: "none",
			ManualPlay:        true,
		})

		// Any previously queued pending card play for another card is
		// superseded before replacing the single pending slot.
		s.dropPendingCardPlayLocked("superseded")

		// Switching cards or starting a new play: cancel any prior synthesis
		// and route interruption of any live playback through the single stop
		// helper.
		s.cancelInFlightSynthLocked()
		s.stopActivePlaybackLocked(stopPlaybackOptions{
			emitCancel:        true,
			cancelMessage:     "superseded by user card selection",
			timelineDetail:    "card_selected_interrupt",
			replyState:        CardPlaybackInterrupted,
			hasRemainder:      true,
			emitCard:          true,
			skipMessageID:     msg.MessageID,
			recordInterrupted: true,
		})
		rec.AwaitExplicitSelection = false

		attemptID := ""
		if s.playRetryV1 {
			attemptID = msg.AttemptID
		}
		s.pendingCardPlay = &PendingCardPlay{
			Epoch:     s.epoch,
			MessageID: msg.MessageID,
			AttemptID: attemptID,
			Rendition: msg.Rendition,
		}
		select {
		case s.cardPlayNotify <- struct{}{}:
		default:
		}
		return true, nil
	}
	return false, nil
}

// beginCardPlayRunner claims the single serial card-play runner for the current
// epoch. It returns a token, or 0 when another runner for this epoch is already
// draining.
func (s *Session) beginCardPlayRunner() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cardPlayRunnerActive && s.cardPlayRunnerEpoch == s.epoch {
		return 0
	}
	s.cardPlayRunnerSeq++
	s.cardPlayRunnerActive = true
	s.cardPlayRunnerEpoch = s.epoch
	s.cardPlayRunnerToken = s.cardPlayRunnerSeq
	return s.cardPlayRunnerToken
}

// popPendingCardPlay removes the queued PendingCardPlay for the runner holding
// token. When empty (or superseded/cancelled) it releases the runner in the
// same critical section so concurrent admissions never strand a pending play.
func (s *Session) popPendingCardPlay(ctx context.Context, token uint64) *PendingCardPlay {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if token != s.cardPlayRunnerToken {
			return nil
		}
		if ctx.Err() != nil || s.pendingCardPlay == nil {
			s.cardPlayRunnerActive = false
			return nil
		}
		p := s.pendingCardPlay
		s.pendingCardPlay = nil
		if !s.connected || !s.reconciled || p.Epoch != s.epoch {
			outcome := "superseded"
			if !s.connected || !s.reconciled {
				outcome = "disconnected"
			}
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:      "reply.play_terminal",
				Outcome:    outcome,
				MessageID:  p.MessageID,
				ManualPlay: true,
			})
			continue
		}
		s.activeCardPlay = p
		return p
	}
}

// RunPendingCardPlay drains any admitted PendingCardPlay requests serially
// until the single-slot queue is empty. A second concurrent call for the same
// epoch returns immediately while the active runner drains.
func (s *Session) RunPendingCardPlay(ctx context.Context, gate CardPlayGate, onResult func(*PendingCardPlay, error)) {
	token := s.beginCardPlayRunner()
	if token == 0 {
		return
	}
	for {
		p := s.popPendingCardPlay(ctx, token)
		if p == nil {
			return
		}
		err := s.runCardPlay(ctx, p, gate)
		if onResult != nil {
			onResult(p, err)
		}
	}
}

func (s *Session) runCardPlay(ctx context.Context, p *PendingCardPlay, gate CardPlayGate) error {
	defer func() {
		s.mu.Lock()
		shouldAdvance := false
		if s.activeCardPlay == p {
			s.activeCardPlay = nil
			if s.advanceAfterCardPlayCancel {
				s.advanceAfterCardPlayCancel = false
				shouldAdvance = true
			}
		}
		if shouldAdvance && ctx != nil && ctx.Err() == nil {
			s.maybeStartNextPendingReplyLocked(ctx)
		}
		s.mu.Unlock()
	}()

	if gate != nil {
		if gerr := gate(ctx, p); gerr != nil {
			return gerr
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.connected || !s.reconciled || s.epoch != p.Epoch {
		outcome := "superseded"
		if !s.connected || !s.reconciled {
			outcome = "disconnected"
		}
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:      "reply.play_terminal",
			Outcome:    outcome,
			MessageID:  p.MessageID,
			ManualPlay: true,
		})
		return nil
	}
	rec, ok := s.replies[p.MessageID]
	if !ok || rec.Dismissed {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:             "reply.play_terminal",
			Outcome:           "superseded",
			MessageID:         p.MessageID,
			PlayRefusalReason: "reply_not_found",
			ManualPlay:        true,
		})
		return nil
	}
	s.recordFocusedReplyLocked(rec)
	if !s.canEmitAudioLocked() {
		if s.talking || s.activeInput != nil {
			s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayCaptureActive, "cannot play selected card while input capture is active", p.MessageID, p.AttemptID)
		} else {
			s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayAway, "cannot play selected card while user is away", p.MessageID, p.AttemptID)
		}
	} else if s.activePlayback != nil || s.activeSynthID != 0 {
		s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayBusy, "card playback already in progress", p.MessageID, p.AttemptID)
	}
	s.playReplyWithOptionsLocked(ctx, rec, "", p.AttemptID, true, p.Rendition)
	return nil
}

func (s *Session) dropPendingCardPlayLocked(outcome string) {
	if s.pendingCardPlay == nil {
		return
	}
	dropped := s.pendingCardPlay
	s.pendingCardPlay = nil
	s.emitReplyDiagLocked(ReplyDiagEvent{
		Stage:      "reply.play_terminal",
		Outcome:    outcome,
		MessageID:  dropped.MessageID,
		ManualPlay: true,
	})
}

func (s *Session) clearCardPlayLocked(outcome string) {
	s.dropPendingCardPlayLocked(outcome)
	s.activeCardPlay = nil
}

// emitCardPlayErrorLocked emits a card-scoped session.error. Additive
// play_retry_v1 fields (MessageID, AttemptID, and card_play_* stages) are
// omitted when play_retry_v1 was not negotiated so strict v1 decoders never
// receive unknown fields or stages.
func (s *Session) emitCardPlayErrorLocked(code ErrorCode, stage ErrorStage, message, messageID, attemptID string) {
	if s.epoch == 0 {
		return
	}
	msg := SessionErrorMessage{
		V:           ProtocolVersion,
		Type:        TypeSessionError,
		Epoch:       s.epoch,
		Code:        code,
		Message:     message,
		Recoverable: true,
	}
	if s.playRetryV1 {
		msg.Stage = stage
		msg.MessageID = messageID
		msg.AttemptID = attemptID
	}
	_ = s.emitMessageLocked(msg)
}

// emitCardPlaySpeechFailedErrorLocked emits a card-scoped speech_failed error
// that preserves both diag_v1 (speech_failed_reason) and play_retry_v1
// (stage, message_id, attempt_id) capability gates independently.
func (s *Session) emitCardPlaySpeechFailedErrorLocked(message, speechFailedReason, messageID, attemptID string) {
	if s.epoch == 0 {
		return
	}
	msg := SessionErrorMessage{
		V:           ProtocolVersion,
		Type:        TypeSessionError,
		Epoch:       s.epoch,
		Code:        ErrCodeSpeechFailed,
		Message:     message,
		Recoverable: true,
	}
	if s.diagV1 {
		msg.SpeechFailedReason = speechFailedReason
	}
	if s.playRetryV1 {
		msg.Stage = ErrorStageSpeechSynthesis
		msg.MessageID = messageID
		msg.AttemptID = attemptID
	}
	_ = s.emitMessageLocked(msg)
}
