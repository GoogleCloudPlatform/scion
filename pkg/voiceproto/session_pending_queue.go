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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
)

// NoPendingRepliesText is the spoken answer to a plural pending-messages ask
// when no authorized agent reply is pending.
const NoPendingRepliesText = "You have no pending agent replies."

// Closed, content-free timeline details for the pending-queue ask.
const (
	pendingQueueDetailNoTool     = "pending_queue_no_tool"
	pendingQueueDetailRecap      = "pending_queue_recap"
	pendingQueueDetailOverview   = "pending_queue_overview"
	pendingQueueDetailNone       = "pending_queue_none"
	pendingQueueDetailClarify    = "pending_queue_clarify"
	pendingQueueDetailSuperseded = "pending_queue_superseded"
)

// pendingQueueAskLocked classifies a committed turn that asked about the
// pending agent reply queue as a whole. It reports the ask only when the
// session can answer it: a session catalog that disables both Voice reply
// tasks leaves the turn to the normal path.
func (s *Session) pendingQueueAskLocked(in *CommittedTurn, plan ProviderPlan) catalog.PendingQueueAsk {
	if s.hasCatalog {
		snap := s.effectiveCatalogLocked()
		if !snap.AllowsTask(catalog.TaskVoicePending) && !snap.AllowsTask(catalog.TaskAgentReply) {
			return catalog.PendingQueueNone
		}
	}
	return catalog.ClassifyPendingQueueAsk(utteranceTextForTurn(in, plan))
}

// authorizedPendingRecordsLocked returns the pending replies whose sender is
// still authorized, in arrival order. A configured access checker fails closed
// for a reply without a sender agent id. It may release s.mu while checking.
func (s *Session) authorizedPendingRecordsLocked(ctx context.Context) []*ReplyRecord {
	var pending []*ReplyRecord
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			pending = append(pending, rec)
		}
	}
	if s.accessChecker == nil {
		return pending
	}
	verdict := make(map[string]bool)
	out := pending[:0:0]
	for _, rec := range pending {
		allowed, seen := verdict[rec.SenderAgentID]
		if !seen {
			allowed = s.accessAllowedWithUnlockLocked(ctx, rec.SenderAgentID)
			verdict[rec.SenderAgentID] = allowed
		}
		if allowed {
			out = append(out, rec)
		}
	}
	// Replies that completed or were dismissed while s.mu was released are not
	// pending any more.
	return slicesDeleteSettled(out)
}

func slicesDeleteSettled(recs []*ReplyRecord) []*ReplyRecord {
	out := recs[:0]
	for _, rec := range recs {
		if !rec.Completed && !rec.Dismissed {
			out = append(out, rec)
		}
	}
	return out
}

// recapCoversQueue reports whether the grouped recap would speak the entire
// authorized pending queue: at least two items and no authorized pending reply
// left out (unlinked, already recapped, or past the recap cap). Otherwise the
// complete count overview is spoken instead of a partial recap.
func recapCoversQueue(eligible, pending []*ReplyRecord) bool {
	if len(eligible) < 2 || len(eligible) != len(pending) {
		return false
	}
	in := make(map[string]bool, len(eligible))
	for _, rec := range eligible {
		in[rec.MessageID] = true
	}
	for _, rec := range pending {
		if !in[rec.MessageID] {
			return false
		}
	}
	return true
}

// handlePendingQueueAskLocked answers a plural or bare pending ask aloud. It
// never reads a source, never dispatches and never marks a reply heard: a
// grouped recap settles through its own playback acknowledgement, and the count
// overview and the clarification are fixed Hub wording that names no reply
// body. wrongTool is true when the model proposed a read that is discarded; its
// terminal answer.source is then emitted. Entered with s.mu held; releases it.
func (s *Session) handlePendingQueueAskLocked(
	turnCtx context.Context,
	provider Provider,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	reqID string,
	ask catalog.PendingQueueAsk,
	wrongTool bool,
) error {
	finish := func() {
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
	}

	var updatesMayExist bool
	if ask == catalog.PendingQueueMessages && s.proactiveNegotiated {
		updates, updatesOK := s.countUnreadUpdatesWithUnlockLocked(turnCtx)
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", pendingQueueDetailSuperseded)
			finish()
			return nil
		}
		updatesMayExist = !updatesOK || !updates.Complete || updates.Count > 0
	}

	pending := s.authorizedPendingRecordsLocked(turnCtx)
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", pendingQueueDetailSuperseded)
		finish()
		return nil
	}

	var (
		text   string
		kind   = DirectOutcomeAnswer
		state  = AnswerSourceUnavailableHere
		detail string
	)
	switch {
	case ask == catalog.PendingQueueMessages && (len(pending) == 0 || updatesMayExist):
		s.spokenPresented = spokenPresentation{Epoch: s.epoch, Fenced: true}
		text, kind, state, detail = catalog.CanonicalMessagesClarifyText, DirectOutcomeClarification, AnswerSourceAmbiguous, pendingQueueDetailClarify
	case ask == catalog.PendingQueueMessages:
		// Clear Live context: answer existence/count only and reserve content
		// recap for explicit recap requests.
		req, ids, _ := s.buildCatchupRecapRequestLocked(pending)
		text, detail = formatCountLead(req.Groups, len(ids))+".", pendingQueueDetailOverview
	case len(pending) == 0 && ask == catalog.PendingQueueBare:
		text, kind, state, detail = catalog.CanonicalPendingClarifyText, DirectOutcomeClarification, AnswerSourceAmbiguous, pendingQueueDetailClarify
	case len(pending) == 0:
		text, detail = NoPendingRepliesText, pendingQueueDetailNone
	default:
		if s.catchupRecapV1 && s.canEmitAudioLocked() && s.activePlayback == nil && s.activeSynthID == 0 &&
			recapCoversQueue(s.eligibleCatchupRecapRecordsLocked(), pending) {
			// Speak the grouped Live recap: no read, no send.
			s.recordTimelineLocked(TimelineSourceMismatch, s.generation, "", "", pendingQueueDetailRecap)
			if s.inFlightTurnID == turnID {
				s.inFlightTurnID = 0
				s.inFlightCancel = nil
			}
			s.startForegroundGroupedCatchupLocked(turnCtx)
			finish()
			return nil
		}
		req, ids, _ := s.buildCatchupRecapRequestLocked(pending)
		text, detail = formatCountLead(req.Groups, len(ids))+".", pendingQueueDetailOverview
	}
	s.recordTimelineLocked(TimelineSourceMismatch, s.generation, "", "", detail)
	if wrongTool {
		s.emitAnswerSourceLocked(in.UtteranceID, reqID, recallOutcome{state: state, text: text, asOf: s.clock().UTC()})
	}
	// Capture the hook while s.mu is held: emitLocalDirectOutcomeLocked
	// releases it, and the hook is re-registered on reconnect.
	notify := s.onOutboundReady
	// emitLocalDirectOutcomeLocked releases s.mu.
	err := s.emitLocalDirectOutcomeLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcome{Kind: kind, Text: text}, true)
	if notify != nil {
		notify()
	}
	return err
}
