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
	"slices"
)

// ExternalReplyStateChange describes a durable reply state mutation published
// on the Hub event bus (from HTTP ack, bulk dismiss, clear played, or another
// tab's WebSocket session).
type ExternalReplyStateChange struct {
	Revision                int64
	Kind                    string
	DismissedMessageIDs     []string
	CompletedMessageIDs     []string
	ClearedPlayedMessageIDs []string
}

// HandleSilence stops active playback, pending cues, in-flight synthesis, and
// queued card-play requests immediately under s.mu. When scope is
// SilenceScopeAllPending, it also releases any recap claim, clears pending
// catch-up prompt state, and holds all currently queued replies behind
// AwaitExplicitSelection so no queued item can auto-start while an HTTP bulk
// dismissal is in flight.
func (s *Session) HandleSilence(msg SessionSilenceMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()
	s.cancelSeq++

	if s.activeReplyPlay != nil {
		if r, ok := s.replies[s.activeReplyPlay.MessageID]; ok && !r.Completed && !r.Dismissed {
			r.AwaitExplicitSelection = true
		}
	}
	s.pendingReplyPlay = nil
	s.cancelInFlightSynthLocked()
	s.dropPendingCardPlayLocked("silenced")
	s.cancelPendingCuesLocked("silenced by user")

	if len(s.activeRecapSynthIDs) > 0 {
		s.activeRecapSynthIDs = nil
		s.releaseRecapClaimLocked()
	}

	if s.activePlayback != nil {
		if s.activePlayback.Kind == PlaybackKindCatchupRecap {
			recapID := s.activePlayback.RecapID
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "silenced by user",
				timelineDetail: "session_silence",
			})
			s.releaseRecapClaimLocked()
			s.emitRecapStatusCaptionLocked(recapID, RecapStatusInterrupted, nil, "", true)
		} else {
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "silenced by user",
				timelineDetail: "session_silence",
				replyState:     CardPlaybackPending,
				hasRemainder:   true,
				emitCard:       false,
			})
		}
	}

	if msg.Scope == SilenceScopeAllPending {
		s.catchupAfterNextTurn = false
		s.interruptedReplyID = ""
		s.releaseRecapClaimLocked()
		for _, mid := range s.pendingOrder {
			if rec, ok := s.replies[mid]; ok && !rec.Completed && !rec.Dismissed {
				rec.AwaitExplicitSelection = true
			}
		}
	}
	return nil
}

// ApplyExternalReplyStateChange acquires s.mu once and applies an external
// durable reply state change atomically across the entire batch.
func (s *Session) ApplyExternalReplyStateChange(ctx context.Context, ev ExternalReplyStateChange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ApplyExternalReplyStateChangeLocked(ctx, ev)
}

// ApplyExternalReplyStateChangeLocked mutates session reply state for an
// external durable state change under s.mu. Every dismissed ID in the batch is
// marked Dismissed before any queue advancement can run so no dismissed card
// from the snapshot can auto-start, while non-dismissed later arrivals still
// advance when an active dismissed item was cancelled.
func (s *Session) ApplyExternalReplyStateChangeLocked(ctx context.Context, ev ExternalReplyStateChange) {
	cancelledActive := false

	// 1. Mark the entire dismissed batch Dismissed atomically before any queue
	//    advancement or playback start can inspect s.pendingOrder.
	for _, mid := range ev.DismissedMessageIDs {
		if mid == "" {
			continue
		}
		if rec, ok := s.replies[mid]; ok {
			rec.Dismissed = true
		}
		s.removePendingLocked(mid)
		if s.pendingCardPlay != nil && s.pendingCardPlay.MessageID == mid {
			s.dropPendingCardPlayLocked("superseded")
		}
		if s.activeCardPlay != nil && s.activeCardPlay.MessageID == mid {
			s.cancelInFlightSynthLocked()
			s.advanceAfterCardPlayCancel = true
			cancelledActive = true
		}
		if s.pendingReplyPlay != nil && s.pendingReplyPlay.MessageID == mid {
			s.pendingReplyPlay = nil
		}
		if s.activeReplyPlay != nil && s.activeReplyPlay.MessageID == mid {
			s.cancelInFlightSynthLocked()
			cancelledActive = true
		}
		if s.activeSynthID != 0 && s.activeSynthRefID == mid {
			s.cancelInFlightSynthLocked()
			cancelledActive = true
		}
		if s.activePlayback != nil && s.activePlayback.Kind == PlaybackKindReply && slices.Contains(s.activePlayback.MessageIDs, mid) {
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "reply dismissed",
				timelineDetail: "external_dismiss",
				replyState:     CardPlaybackPending,
				emitCard:       false,
			})
			cancelledActive = true
		}
		if slices.Contains(s.activeRecapSynthIDs, mid) {
			s.cancelInFlightSynthLocked()
			s.activeRecapSynthIDs = nil
			s.releaseRecapClaimLocked()
			cancelledActive = true
		}
		if pb := s.activePlayback; pb != nil && pb.Kind == PlaybackKindCatchupRecap && slices.Contains(pb.MessageIDs, mid) {
			recapID := pb.RecapID
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "included reply dismissed",
				timelineDetail: "recap_item_dismissed",
			})
			s.releaseRecapClaimLocked()
			s.emitRecapStatusCaptionLocked(recapID, RecapStatusInterrupted, nil, "", true)
			cancelledActive = true
		}
		if s.interruptedReplyID == mid {
			s.interruptedReplyID = ""
		}
	}

	// 2. Mark externally completed replies Completed and stop duplicate first-read playback.
	// If this session already recorded the reply as Completed, skip cancelling active
	// playback or card play so an async self-echo does not interrupt an immediate replay.
	for _, mid := range ev.CompletedMessageIDs {
		if mid == "" {
			continue
		}
		wasAlreadyCompleted := false
		if rec, ok := s.replies[mid]; ok {
			wasAlreadyCompleted = rec.Completed
			rec.Completed = true
			rec.PlaybackState = CardPlaybackCompleted
		}
		s.removePendingLocked(mid)
		if wasAlreadyCompleted {
			continue
		}
		if s.pendingCardPlay != nil && s.pendingCardPlay.MessageID == mid {
			s.dropPendingCardPlayLocked("superseded")
		}
		if s.activeCardPlay != nil && s.activeCardPlay.MessageID == mid {
			s.cancelInFlightSynthLocked()
			s.advanceAfterCardPlayCancel = true
			cancelledActive = true
		}
		if s.pendingReplyPlay != nil && s.pendingReplyPlay.MessageID == mid {
			s.pendingReplyPlay = nil
		}
		if s.activeReplyPlay != nil && s.activeReplyPlay.MessageID == mid {
			s.cancelInFlightSynthLocked()
			cancelledActive = true
		}
		if s.activeSynthID != 0 && s.activeSynthRefID == mid {
			s.cancelInFlightSynthLocked()
			cancelledActive = true
		}
		if s.activePlayback != nil && s.activePlayback.Kind == PlaybackKindReply && slices.Contains(s.activePlayback.MessageIDs, mid) {
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "reply completed elsewhere",
				timelineDetail: "external_completed",
				replyState:     CardPlaybackCompleted,
				emitCard:       false,
			})
			cancelledActive = true
		}
		if s.interruptedReplyID == mid {
			s.interruptedReplyID = ""
		}
	}

	s.pruneRetainedRepliesLocked()

	// 3. Emit reply.state_changed to the connected client, chunking slices to
	//    MaxCursorIDs so large batches are never rejected by envelope validation.
	if s.replyStateV1 && s.connected && s.reconciled && s.epoch > 0 {
		s.emitReplyStateChangedChunkedLocked(ev)
	}

	// 4. If an active dismissed/completed synthesis or playback was cancelled
	//    and a non-dismissed later arrival is eligible, advance the queue now.
	//    When activeCardPlay or activeReplyPlay is unwinding, its worker performs
	//    the advance so the monitor goroutine never blocks on synthesis.
	if cancelledActive && ctx != nil && s.activeCardPlay == nil && s.activeReplyPlay == nil {
		s.maybeStartNextPendingReplyLocked(ctx)
	}
}

func (s *Session) emitReplyStateChangedChunkedLocked(ev ExternalReplyStateChange) {
	dismissed := ev.DismissedMessageIDs
	completed := ev.CompletedMessageIDs
	cleared := ev.ClearedPlayedMessageIDs

	if len(dismissed) <= MaxCursorIDs && len(completed) <= MaxCursorIDs && len(cleared) <= MaxCursorIDs {
		_ = s.emitMessageLocked(ReplyStateChangedMessage{
			V:                       ProtocolVersion,
			Type:                    TypeReplyStateChanged,
			Epoch:                   s.epoch,
			Revision:                ev.Revision,
			Kind:                    ev.Kind,
			DismissedMessageIDs:     slices.Clone(dismissed),
			CompletedMessageIDs:     slices.Clone(completed),
			ClearedPlayedMessageIDs: slices.Clone(cleared),
		})
		return
	}

	for len(dismissed) > 0 || len(completed) > 0 || len(cleared) > 0 {
		var dChunk, cChunk, clChunk []string
		if len(dismissed) > 0 {
			n := min(len(dismissed), MaxCursorIDs)
			dChunk = slices.Clone(dismissed[:n])
			dismissed = dismissed[n:]
		}
		if len(completed) > 0 {
			n := min(len(completed), MaxCursorIDs)
			cChunk = slices.Clone(completed[:n])
			completed = completed[n:]
		}
		if len(cleared) > 0 {
			n := min(len(cleared), MaxCursorIDs)
			clChunk = slices.Clone(cleared[:n])
			cleared = cleared[n:]
		}
		_ = s.emitMessageLocked(ReplyStateChangedMessage{
			V:                       ProtocolVersion,
			Type:                    TypeReplyStateChanged,
			Epoch:                   s.epoch,
			Revision:                ev.Revision,
			Kind:                    ev.Kind,
			DismissedMessageIDs:     dChunk,
			CompletedMessageIDs:     cChunk,
			ClearedPlayedMessageIDs: clChunk,
		})
	}
}
