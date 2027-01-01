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
)

// PendingReplyPlay is a bounded single-slot request admitted from
// AdmitDelayedReply for asynchronous speech synthesis and playback.
type PendingReplyPlay struct {
	Epoch     uint64
	MessageID string
	CueRefID  string
}

// ReplyPlayGate is consulted by RunPendingReplyPlay before synthesizing an
// admitted delayed reply (for example standing and reply-access rechecks).
// Returning a non-nil error skips synthesis for the reply and holds it for
// explicit selection so later eligible replies can still drain.
type ReplyPlayGate func(ctx context.Context, p *PendingReplyPlay) error

// ReplyPlayReady returns a capacity-1 channel signalled whenever an automatic
// delayed-reply playback is admitted into the single-slot worker queue. Signals
// coalesce; consumers must drain with RunPendingReplyPlay.
func (s *Session) ReplyPlayReady() <-chan struct{} {
	return s.replyPlayNotify
}

// autoReplyDeferredLocked reports whether automatic delayed-reply speech must
// wait because another playback, synthesis, card play, human turn (in-flight
// or queued), or open confirmation window is active.
// Caller holds s.mu.
func (s *Session) autoReplyDeferredLocked() bool {
	return s.activePlayback != nil ||
		s.inFlightTurnID != 0 ||
		len(s.turnQueue) > 0 ||
		s.activeSynthID != 0 ||
		s.pendingCardPlay != nil ||
		s.activeCardPlay != nil ||
		s.hasActiveConfirmationLocked()
}

// AdmitDelayedReply synchronously validates, deduplicates, registers, and
// enqueues the visible reply.card for an asynchronous delayed reply without
// ever invoking the speech provider or playback gate. When admitted is true, a
// PendingReplyPlay has been queued and ReplyPlayReady() signalled for
// RunPendingReplyPlay.
func (s *Session) AdmitDelayedReply(reply IncomingReply) (admitted bool, err error) {
	return s.admitDelayedReply(reply, true)
}

func (s *Session) admitDelayedReply(reply IncomingReply, notifyWorker bool) (admitted bool, err error) {
	if reply.MessageID == "" || reply.Sender == "" || reply.Project == "" || reply.Summary == "" {
		return false, errors.New("incoming reply requires message_id, sender, project, and summary")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Redelivery of an existing message_id in the same session is idempotent for
	// active, pending, dismissed, and completed replies. Explicit replay is a
	// separate user action (card.action selected).
	if _, exists := s.replies[reply.MessageID]; exists {
		return false, nil
	}

	s.nextArrivalSeq++
	rec := &ReplyRecord{
		IncomingReply: reply,
		ArrivalSeq:    s.nextArrivalSeq,
		PlaybackState: CardPlaybackPending,
		CardPreserved: true,
	}
	s.replies[reply.MessageID] = rec
	s.pendingOrder = append(s.pendingOrder, reply.MessageID)
	s.pruneRetainedRepliesLocked()
	s.recordTimelineLocked(TimelineArrival, s.generation, reply.MessageID, "", fmt.Sprintf("sender=%s project=%s", reply.Sender, reply.Project))

	// Interrupted prior playback offers explicit "Play again" without surprise
	// automatic replay.
	if reply.ReplayOffered {
		rec.AwaitExplicitSelection = true
		s.returnedWithPending = true
		if s.connected && s.reconciled {
			s.emitReplyCardLocked(rec)
		}
		return false, nil
	}

	// Case 4: Away, disconnected, or not reconciled -> retain pending (held for
	// explicit selection / catch-up on return), emit ZERO audio. If connected and
	// reconciled while away, emit the card silently so the client can display it
	// without generating audio.
	// A reply arriving after the idle deadline is never presented on the
	// expiring session; it stays pending for the next authorized session.
	idleExpired := s.idleExpiredLocked(s.clock())
	if !s.connected || !s.reconciled || !s.userPresent || idleExpired {
		holdReason := "await_selection"
		if !s.userPresent {
			holdReason = "away"
		}
		if idleExpired {
			holdReason = "session_expiring"
		}
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:      "reply.queued_or_held",
			Outcome:    "ok",
			MessageID:  reply.MessageID,
			HoldReason: holdReason,
		})
		rec.AwaitExplicitSelection = true
		s.returnedWithPending = true
		if s.connected && s.reconciled && !s.userPresent && !idleExpired {
			s.emitReplyCardLocked(rec)
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:      "reply.card_enqueued",
				Outcome:    "ok",
				MessageID:  reply.MessageID,
				HoldReason: holdReason,
			})
		}
		return false, nil
	}

	// Past the hold cases the delivery is live and fresh; the first automatic
	// read may announce it as new.
	if !reply.PriorAttempt && !reply.Recapped && !rec.IsBacklog {
		rec.FreshProactive = true
	}

	// Case 2: User is talking or active capture is open -> emit card, preserve
	// turn, wait until safe (zero audio).
	if s.talking || s.activeInput != nil {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:      "reply.queued_or_held",
			Outcome:    "ok",
			MessageID:  reply.MessageID,
			HoldReason: "user_speaking",
		})
		s.emitReplyCardLocked(rec)
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:      "reply.card_enqueued",
			Outcome:    "ok",
			MessageID:  reply.MessageID,
			HoldReason: "user_speaking",
		})
		return false, nil
	}

	// Case 3: Another playback stream, in-flight synthesis, pending/active card
	// or reply play, queued/in-flight user turn, or open confirmation window is
	// active -> emit queued card, retain in arrival order in s.pendingOrder.
	if s.autoReplyDeferredLocked() ||
		s.pendingReplyPlay != nil || s.activeReplyPlay != nil {
		holdReason := "synth_active"
		if s.activePlayback != nil {
			holdReason = "playback_active"
		} else if s.inFlightTurnID != 0 || len(s.turnQueue) > 0 {
			holdReason = "turn_in_flight"
		} else if s.hasActiveConfirmationLocked() {
			holdReason = "confirmation_open"
		}
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:      "reply.queued_or_held",
			Outcome:    "ok",
			MessageID:  reply.MessageID,
			HoldReason: holdReason,
		})
		rec.PlaybackState = CardPlaybackQueued
		s.emitReplyCardLocked(rec)
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:      "reply.card_enqueued",
			Outcome:    "ok",
			MessageID:  reply.MessageID,
			HoldReason: holdReason,
		})
		return false, nil
	}

	// Case 1: Present + quiet + connected -> enqueue the written reply.card
	// immediately and admit one bounded PendingReplyPlay for asynchronous
	// synthesis and playback.
	s.emitReplyDiagLocked(ReplyDiagEvent{
		Stage:      "reply.queued_or_held",
		Outcome:    "ok",
		MessageID:  reply.MessageID,
		HoldReason: "none",
	})
	s.emitReplyCardLocked(rec)
	s.emitReplyDiagLocked(ReplyDiagEvent{
		Stage:      "reply.card_enqueued",
		Outcome:    "ok",
		MessageID:  reply.MessageID,
		HoldReason: "none",
	})
	s.pendingReplyPlay = &PendingReplyPlay{
		Epoch:     s.epoch,
		MessageID: reply.MessageID,
		CueRefID:  "arrival_cue_" + reply.MessageID,
	}
	if notifyWorker {
		select {
		case s.replyPlayNotify <- struct{}{}:
		default:
		}
	}
	return true, nil
}

// beginReplyPlayRunner claims the single serial reply-play runner for the
// current epoch. It returns a token, or 0 when another runner for this epoch is
// already draining.
func (s *Session) beginReplyPlayRunner() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replyPlayRunnerActive && s.replyPlayRunnerEpoch == s.epoch {
		return 0
	}
	s.replyPlayRunnerSeq++
	s.replyPlayRunnerActive = true
	s.replyPlayRunnerEpoch = s.epoch
	s.replyPlayRunnerToken = s.replyPlayRunnerSeq
	return s.replyPlayRunnerToken
}

// popPendingReplyPlay removes the queued PendingReplyPlay (or promotes the next
// eligible queued reply in s.pendingOrder when idle) for the runner holding
// token. When no playable work remains it releases the runner in the same
// critical section so concurrent admissions never strand pending work.
func (s *Session) popPendingReplyPlay(ctx context.Context, token uint64) *PendingReplyPlay {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if token != s.replyPlayRunnerToken || !s.replyPlayRunnerActive || s.epoch != s.replyPlayRunnerEpoch {
			return nil
		}
		if ctx.Err() != nil {
			s.replyPlayRunnerActive = false
			return nil
		}
		if s.pendingReplyPlay != nil {
			p := s.pendingReplyPlay
			s.pendingReplyPlay = nil
			if !s.connected || !s.reconciled || p.Epoch != s.epoch {
				continue
			}
			rec, ok := s.replies[p.MessageID]
			if !ok || rec.Completed || rec.Dismissed || rec.AwaitExplicitSelection {
				continue
			}
			if !s.canEmitAudioLocked() {
				if !s.userPresent {
					rec.AwaitExplicitSelection = true
					s.returnedWithPending = true
				}
				s.replyPlayRunnerActive = false
				return nil
			}
			if s.autoReplyDeferredLocked() || s.activeReplyPlay != nil {
				if rec.PlaybackState == CardPlaybackPending {
					rec.PlaybackState = CardPlaybackQueued
					s.emitReplyCardLocked(rec)
				}
				s.replyPlayRunnerActive = false
				return nil
			}
			s.activeReplyPlay = p
			return p
		}
		// Drain any eligible queued reply retained in s.pendingOrder when no
		// playback, confirmation, queued turn, or other synthesis is active.
		if s.canEmitAudioLocked() && !s.autoReplyDeferredLocked() && s.activeReplyPlay == nil {
			if next := s.nextPlayableReplyLocked(); next != nil {
				p := &PendingReplyPlay{
					Epoch:     s.epoch,
					MessageID: next.MessageID,
					CueRefID:  "queued_cue_" + next.MessageID,
				}
				s.activeReplyPlay = p
				return p
			}
		}
		s.replyPlayRunnerActive = false
		return nil
	}
}

// replyPlayTokenCurrent reports whether token still owns the active runner on
// the same connected, reconciled epoch. A superseded worker must not invoke
// onResult or drain ACKs/output belonging to a successor connection.
func (s *Session) replyPlayTokenCurrent(token, epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && s.reconciled && s.epoch == epoch &&
		s.replyPlayRunnerActive && s.replyPlayRunnerToken == token && s.replyPlayRunnerEpoch == epoch
}

// RunPendingReplyPlay drains admitted and queued eligible delayed-reply
// playbacks serially until playback starts or no eligible work remains. A
// second concurrent call for the same epoch returns immediately while the
// active runner drains.
func (s *Session) RunPendingReplyPlay(ctx context.Context, gate ReplyPlayGate, onResult func(*PendingReplyPlay, error)) {
	token := s.beginReplyPlayRunner()
	if token == 0 {
		return
	}
	for {
		p := s.popPendingReplyPlay(ctx, token)
		if p == nil {
			return
		}
		err := s.runReplyPlay(ctx, p, gate)
		if onResult != nil && s.replyPlayTokenCurrent(token, p.Epoch) {
			onResult(p, err)
		}
	}
}

func (s *Session) runReplyPlay(ctx context.Context, p *PendingReplyPlay, gate ReplyPlayGate) error {
	defer func() {
		s.mu.Lock()
		if s.activeReplyPlay == p {
			s.activeReplyPlay = nil
		}
		s.mu.Unlock()
	}()

	if gate != nil {
		if gerr := gate(ctx, p); gerr != nil {
			s.mu.Lock()
			if s.epoch == p.Epoch && s.activeReplyPlay == p {
				if rec, ok := s.replies[p.MessageID]; ok && !rec.Completed && !rec.Dismissed {
					rec.AwaitExplicitSelection = true
				}
			}
			s.mu.Unlock()
			return gerr
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.connected || !s.reconciled || s.epoch != p.Epoch || s.activeReplyPlay != p {
		return nil
	}
	rec, ok := s.replies[p.MessageID]
	if !ok || rec.Completed || rec.Dismissed || rec.AwaitExplicitSelection {
		return nil
	}
	if !s.canEmitAudioLocked() {
		if !s.userPresent {
			rec.AwaitExplicitSelection = true
			s.returnedWithPending = true
		}
		return nil
	}
	if s.autoReplyDeferredLocked() {
		if rec.PlaybackState == CardPlaybackPending {
			rec.PlaybackState = CardPlaybackQueued
			s.emitReplyCardLocked(rec)
		}
		return nil
	}
	if pgate, agate := s.playbackGate, s.autoPlaybackGate; pgate != nil || agate != nil {
		s.mu.Unlock()
		owned := (pgate == nil || pgate(ctx)) && (agate == nil || agate(ctx))
		s.mu.Lock()
		if s.epoch != p.Epoch || s.activeReplyPlay != p {
			return nil
		}
		if !owned {
			if !rec.Completed && !rec.Dismissed {
				rec.AwaitExplicitSelection = true
			}
			return nil
		}
		if rec.Completed || rec.Dismissed || rec.AwaitExplicitSelection || !s.canEmitAudioLocked() {
			return nil
		}
		if s.autoReplyDeferredLocked() {
			if rec.PlaybackState == CardPlaybackPending {
				rec.PlaybackState = CardPlaybackQueued
				s.emitReplyCardLocked(rec)
			}
			return nil
		}
	}
	s.playReplyWithCueLocked(ctx, rec, p.CueRefID, "", false)
	return nil
}

func (s *Session) clearReplyPlayLocked() {
	s.pendingReplyPlay = nil
	s.activeReplyPlay = nil
	s.replyPlayRunnerActive = false
	s.replyPlayRunnerToken = 0
}

// cancelReplyPlayForStopLocked fences any pending, queued, or in-flight
// automatic delayed-reply playback on an accepted unscoped Stop
// (session.cancel with empty playback_id). Pre-Stop pending/queued replies are
// held for explicit user selection (preserving their cards and explicit Play)
// and the active runner token is invalidated so unwinding or freshly started
// workers on a prior wake emit zero late frames and do not auto-promote
// pre-Stop queued replies. New arrivals after Stop play normally.
// Caller holds s.mu.
func (s *Session) cancelReplyPlayForStopLocked() {
	fenced := false
	if s.pendingReplyPlay != nil {
		if r, ok := s.replies[s.pendingReplyPlay.MessageID]; ok && !r.Completed && !r.Dismissed {
			r.AwaitExplicitSelection = true
		}
		s.pendingReplyPlay = nil
		fenced = true
	}
	if s.activeReplyPlay != nil {
		if r, ok := s.replies[s.activeReplyPlay.MessageID]; ok && !r.Completed && !r.Dismissed {
			r.AwaitExplicitSelection = true
		}
		s.activeReplyPlay = nil
		fenced = true
	}
	if fenced || s.activeSynthID != 0 || s.activePlayback != nil {
		for _, mid := range s.pendingOrder {
			if r, ok := s.replies[mid]; ok && !r.Completed && !r.Dismissed {
				r.AwaitExplicitSelection = true
				if r.PlaybackState == CardPlaybackQueued {
					r.PlaybackState = CardPlaybackPending
				}
			}
		}
		s.replyPlayRunnerActive = false
		s.replyPlayRunnerToken = 0
	}
}
