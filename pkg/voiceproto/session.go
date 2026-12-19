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
	"sync"
	"time"
)

// TimelineEventKind classifies structured events recorded by a Session for
// deterministic verification and 1D delayed-reply timeline audits.
type TimelineEventKind string

const (
	TimelineArrival            TimelineEventKind = "arrival"
	TimelineCardEmitted        TimelineEventKind = "card_emitted"
	TimelineCueEmitted         TimelineEventKind = "cue_emitted"
	TimelineFirstPlayableAudio TimelineEventKind = "first_playable_audio"
	TimelineStop               TimelineEventKind = "stop"
	TimelineCompletion         TimelineEventKind = "completion"
	TimelineToolResult         TimelineEventKind = "tool_result"
	TimelineSpeechFailed       TimelineEventKind = "speech_failed"
	TimelineStaleRejected      TimelineEventKind = "stale_rejected"
	TimelineReconciled         TimelineEventKind = "reconciled"
	TimelineSessionClosed      TimelineEventKind = "session_closed"
)

// TimelineEvent is a single structured log entry in a session's timeline.
type TimelineEvent struct {
	At         time.Time         `json:"at"`
	OffsetMs   int64             `json:"offset_ms"`
	Kind       TimelineEventKind `json:"kind"`
	Epoch      uint64            `json:"epoch"`
	Generation uint64            `json:"generation,omitempty"`
	MessageID  string            `json:"message_id,omitempty"`
	PlaybackID string            `json:"playback_id,omitempty"`
	Detail     string            `json:"detail,omitempty"`
}

// IncomingReply represents a delayed agent reply arriving at the Hub for a user's
// voice session.
type IncomingReply struct {
	MessageID  string
	Sender     string
	Project    string
	Summary    string
	Link       string
	FrameCount int
}

// ReplyRecord tracks the durable state of a reply within the session.
type ReplyRecord struct {
	IncomingReply
	ArrivalSeq             uint64
	PlaybackState          CardPlaybackState
	CardDisplayed          bool
	CardPreserved          bool
	HasRemainder           bool
	AwaitExplicitSelection bool
	Completed              bool
	Dismissed              bool
}

// SessionConfig configures a deterministic Hub Voice Session.
type SessionConfig struct {
	SessionID          string
	CreditWindowFrames int
	IdleTimeout        time.Duration
	Clock              func() time.Time
}

type activeInputState struct {
	UtteranceID string
	StreamID    uint32
	Trigger     InputTrigger
	Transcript  string
	RequestID   string
}

type activePlaybackState struct {
	PlaybackID    string
	StreamID      uint32
	Generation    uint64
	Kind          PlaybackKind
	MessageIDs    []string
	Frames        [][]byte
	StartSeq      int64
	LastSentSeq   int64
	LastAckedSeq  int64
	GeneratedSent bool
	FirstAudioLog bool
	CaptionText   string
}

// Session implements the Hub-side v1 voice session state machine, enforcing
// epoch/generation fencing, reconnect reconciliation, bounded credit pacing,
// idle timeout, receipt ordering, and the 1D delayed-reply matrix.
//
// Transport & Presence Transition Map:
//   - disconnected -> BeginTransportConnect -> connected(reconciled=false), resetting
//     lastActivity so a fresh transport gets a full bounded idleTimeout before hello.
//   - connected(reconciled=false) -> HandleHello -> connected(reconciled=true, epoch++),
//     re-emitting pending cards and invoking handleReturnIfPendingLocked when not resuming.
//   - connected -> Disconnect / HandleClose / CheckIdleTimeout -> disconnected(reconciled=false),
//     preserving unfinished replies and setting returnedWithPending when pending > 0.
//   - PresenceAway holds all pending/new replies (AwaitExplicitSelection=true) and sets
//     returnedWithPending=true. PresenceBackground alone does not establish active presence.
//   - Return handling is driven strictly by returnedWithPending through the single shared
//     helper handleReturnIfPendingLocked across HandleHello, HandleActivityUpdate, and
//     HandleInputEnd (never keyed on prev==PresenceAway), restoring cards, chiming once
//     when safe (never over active input or twice on repeated activity), prioritizing the
//     user's request, and leaving catch-up available afterward.
type Session struct {
	mu                 sync.Mutex
	sessionID          string
	provider           Provider
	dispatcher         Dispatcher
	clock              func() time.Time
	startedAt          time.Time
	lastActivity       time.Time
	idleTimeout        time.Duration
	creditWindowFrames int
	audioFormat        AudioFormat

	epoch          uint64
	generation     uint64
	nextStreamID   uint32
	nextPlaybackID uint64
	nextArrivalSeq uint64
	nextCaptionSeq uint64

	connected  bool
	reconciled bool
	presence   PresenceState
	activeView string

	activeInput    *activeInputState
	activePlayback *activePlaybackState
	// unackedPlayback retains an active playback across disconnect until the
	// client reconciles or completes it.
	unackedPlayback *activePlaybackState

	replies                map[string]*ReplyRecord
	pendingOrder           []string
	interruptedReplyID     string
	returnedWithPending    bool
	catchupAfterNextTurn   bool
	catchupOffered         bool
	inFlightReceiptRequest string

	outboundMessages []Message
	outboundFrames   []AudioFrame
	timeline         []TimelineEvent
}

// NewSession constructs a Hub voice session wired to a Provider and Dispatcher.
func NewSession(provider Provider, dispatcher Dispatcher, cfg SessionConfig) *Session {
	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}
	sid := cfg.SessionID
	if sid == "" {
		sid = "vs_sim_0001"
	}
	cw := cfg.CreditWindowFrames
	if cw <= 0 {
		cw = DefaultCreditWindowFrames
	}
	if cw > MaxCreditWindowFrames {
		cw = MaxCreditWindowFrames
	}
	idle := cfg.IdleTimeout
	if idle <= 0 {
		idle = time.Duration(DefaultIdleTimeoutMs) * time.Millisecond
	}
	now := clk()
	return &Session{
		sessionID:          sid,
		provider:           provider,
		dispatcher:         dispatcher,
		clock:              clk,
		startedAt:          now,
		lastActivity:       now,
		idleTimeout:        idle,
		creditWindowFrames: cw,
		audioFormat:        DefaultAudioFormat(),
		presence:           PresenceActive,
		replies:            make(map[string]*ReplyRecord),
	}
}

// Epoch returns the current server-issued session/ownership epoch.
func (s *Session) Epoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// Generation returns the latest playback generation fence.
func (s *Session) Generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

// OutboundMessages returns a snapshot of all control messages emitted by the Hub.
func (s *Session) OutboundMessages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, len(s.outboundMessages))
	copy(out, s.outboundMessages)
	return out
}

// OutboundFrames returns a snapshot of all binary audio frames emitted by the Hub.
func (s *Session) OutboundFrames() []AudioFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AudioFrame, len(s.outboundFrames))
	copy(out, s.outboundFrames)
	return out
}

// Timeline returns a snapshot of the session's structured timeline log.
func (s *Session) Timeline() []TimelineEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TimelineEvent, len(s.timeline))
	copy(out, s.timeline)
	return out
}

// Reply returns a copy of the tracked ReplyRecord for messageID, if present.
func (s *Session) Reply(messageID string) (ReplyRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.replies[messageID]
	if !ok {
		return ReplyRecord{}, false
	}
	return *rec, true
}

// PendingReplyIDs returns the current uncompleted, undismissed reply IDs in arrival order.
func (s *Session) PendingReplyIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.pendingOrder))
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			out = append(out, id)
		}
	}
	return out
}

// BeginTransportConnect simulates accepting a new WebSocket connection prior to
// receiving session.hello. Outbound audio is strictly gated until HandleHello reconciles,
// and lastActivity is reset so the new transport gets a full bounded idleTimeout window.
func (s *Session) BeginTransportConnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activePlayback != nil {
		s.unackedPlayback = s.activePlayback
		s.activePlayback = nil
	}
	s.connected = true
	s.reconciled = false
	s.lastActivity = s.clock()
}

// Disconnect simulates an abrupt transport drop before playback completion.
// Outbound audio is suppressed immediately and any unacked playback is retained
// for reconnect reconciliation.
func (s *Session) Disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activePlayback != nil {
		s.recordTimelineLocked(TimelineStop, s.activePlayback.Generation, firstID(s.activePlayback.MessageIDs), s.activePlayback.PlaybackID, "transport_disconnect")
		s.unackedPlayback = s.activePlayback
		s.activePlayback = nil
	}
	s.activeInput = nil
	s.connected = false
	s.reconciled = false
}

// HandleHello processes client session.hello, issues a new monotonic epoch,
// negotiates format/credit window, reconciles playback cursors, and emits session.ready.
func (s *Session) HandleHello(ctx context.Context, hello SessionHelloMessage) (SessionReadyMessage, error) {
	if err := hello.Validate(); err != nil {
		return SessionReadyMessage{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// If a second session.hello arrives on a still-connected session without an
	// intervening Disconnect/BeginTransportConnect, transition any live playback
	// into unackedPlayback and clear activeInput so cursor reconciliation runs
	// cleanly instead of wedging the playback queue.
	if s.activePlayback != nil {
		s.recordTimelineLocked(TimelineStop, s.activePlayback.Generation, firstID(s.activePlayback.MessageIDs), s.activePlayback.PlaybackID, "session_takeover")
		s.unackedPlayback = s.activePlayback
		s.activePlayback = nil
	}
	s.activeInput = nil

	s.epoch++
	s.connected = true
	s.reconciled = true
	s.lastActivity = s.clock()
	s.audioFormat = hello.Audio
	if s.presence == PresenceTalking {
		s.presence = PresenceActive
	}

	if hello.RequestedCreditWindow > 0 {
		cw := hello.RequestedCreditWindow
		if cw > MaxCreditWindowFrames {
			cw = MaxCreditWindowFrames
		}
		s.creditWindowFrames = cw
	}

	var resumeFromSeq int64
	var playbackToResume *activePlaybackState

	if s.unackedPlayback != nil {
		upb := s.unackedPlayback
		s.unackedPlayback = nil

		if upb.Kind != PlaybackKindReply {
			// Offer/cue/receipt streams never consume underlying pending replies on reconnect.
			if s.pendingCountLocked() > 0 {
				s.returnedWithPending = true
			}
		} else if hello.Cursor != nil &&
			hello.Cursor.PlaybackID == upb.PlaybackID &&
			hello.Cursor.Generation == upb.Generation &&
			hello.Cursor.LastAckedSeq <= upb.LastSentSeq &&
			hello.Cursor.CommittedSeq <= upb.LastSentSeq &&
			hello.Cursor.BufferedSeq <= upb.LastSentSeq {
			lastFrameIdx := int64(len(upb.Frames) - 1)
			// Require explicit matching completion evidence (all reply IDs present in
			// CompletedIDs alongside a matching playback/generation and final-frame ack).
			// A progress ack at EOF alone does not prove completion.
			allCompletedInCursor := upb.GeneratedSent &&
				hello.Cursor.LastAckedSeq == lastFrameIdx &&
				len(upb.MessageIDs) > 0 &&
				len(hello.Cursor.CompletedIDs) > 0
			if allCompletedInCursor {
				for _, mid := range upb.MessageIDs {
					if !slices.Contains(hello.Cursor.CompletedIDs, mid) {
						allCompletedInCursor = false
						break
					}
				}
			}

			switch {
			case slices.Contains(hello.Cursor.SupersededIDs, upb.PlaybackID):
				// Explicitly superseded on client; keep reply recoverable and wait for explicit selection.
				s.stopIncompleteReplyPlaybackLocked(upb, false, false)
				s.returnedWithPending = true
			case allCompletedInCursor:
				for _, mid := range upb.MessageIDs {
					if rec, ok := s.replies[mid]; ok && !rec.Completed {
						rec.Completed = true
						rec.HasRemainder = false
						rec.AwaitExplicitSelection = false
						rec.PlaybackState = CardPlaybackCompleted
						s.removePendingLocked(mid)
						s.recordTimelineLocked(TimelineCompletion, upb.Generation, mid, upb.PlaybackID, "reconciled_via_hello_acked_eof")
					}
				}
			default:
				nextSeq := hello.Cursor.HighestKnownSeq() + 1
				if nextSeq < int64(len(upb.Frames)) {
					// Valid partial continuation where client buffer survives.
					resumeFromSeq = nextSeq
					playbackToResume = upb
				} else {
					// Final frame was buffered/committed or only progress-acked without
					// explicit completion evidence: retain recoverability and hold for
					// replay offer / explicit user selection.
					s.stopIncompleteReplyPlaybackLocked(upb, false, false)
					s.returnedWithPending = true
				}
			}
		} else {
			// Missing cursor, mismatched playback_id/generation, or out-of-range seq:
			// preserve recoverability and hold for replay offer / explicit selection.
			s.stopIncompleteReplyPlaybackLocked(upb, false, false)
			s.returnedWithPending = true
		}
	}

	pendingCount := s.pendingCountLocked()
	ready := SessionReadyMessage{
		V:                  ProtocolVersion,
		Type:               TypeSessionReady,
		SessionID:          s.sessionID,
		Epoch:              s.epoch,
		Audio:              s.audioFormat,
		CreditWindowFrames: s.creditWindowFrames,
		IdleTimeoutMs:      int(s.idleTimeout.Milliseconds()),
		PendingCount:       pendingCount,
		Reconciled:         true,
		ResumeFromSeq:      resumeFromSeq,
	}
	s.emitMessageLocked(ready)
	s.recordTimelineLocked(TimelineReconciled, s.generation, "", "", fmt.Sprintf("epoch=%d pending=%d resume_from=%d", s.epoch, pendingCount, resumeFromSeq))

	// Re-emit cards for all pending replies so reconnecting clients can render
	// and explicitly select recovered items.
	s.emitPendingCardsLocked()

	// Resume unacked playback under a fresh generation fence if needed.
	if playbackToResume != nil {
		s.resumePlaybackLocked(playbackToResume, resumeFromSeq)
	} else if s.returnedWithPending && pendingCount > 0 {
		s.presence = PresenceActive
		s.handleReturnIfPendingLocked(ctx, false)
	}

	return ready, nil
}

// HandleActivityUpdate updates client presence and mic state.
func (s *Session) HandleActivityUpdate(ctx context.Context, msg ActivityUpdateMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()
	prev := s.presence
	s.presence = msg.Presence
	if msg.ActiveView != "" {
		s.activeView = msg.ActiveView
	}

	if msg.Presence == PresenceAway {
		if s.activePlayback != nil {
			pb := s.activePlayback
			s.emitMessageLocked(PlaybackEndMessage{
				V:           ProtocolVersion,
				Type:        TypePlaybackEnd,
				Epoch:       s.epoch,
				PlaybackID:  pb.PlaybackID,
				Generation:  pb.Generation,
				Reason:      PlaybackEndCancelled,
				LastSentSeq: pb.LastSentSeq,
				Message:     "stopped because client presence became away",
			})
			s.recordTimelineLocked(TimelineStop, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, "presence_away")
			s.stopIncompleteReplyPlaybackLocked(pb, false, true)
			s.activePlayback = nil
			s.unackedPlayback = nil
		}
		if s.pendingCountLocked() > 0 {
			s.markPendingAwaitSelectionLocked()
			s.returnedWithPending = true
		}
		return nil
	}

	if msg.Presence == PresenceActive {
		if s.handleReturnIfPendingLocked(ctx, true) {
			return nil
		}
	}

	if prev == PresenceTalking && msg.Presence == PresenceActive && s.activeInput == nil && s.activePlayback == nil {
		s.maybeStartNextPendingReplyLocked(ctx)
	}

	return nil
}

// HandleInputStart starts an explicit user voice turn.
func (s *Session) HandleInputStart(msg InputStartMessage, requestID string, transcript string) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()
	s.presence = PresenceTalking
	s.activeInput = &activeInputState{
		UtteranceID: msg.UtteranceID,
		StreamID:    msg.StreamID,
		Trigger:     msg.Trigger,
		Transcript:  transcript,
		RequestID:   requestID,
	}
	return nil
}

// HandleInputEnd closes the active input turn with an explicit commit or discard.
func (s *Session) HandleInputEnd(ctx context.Context, msg InputEndMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()

	in := s.activeInput
	if in == nil || in.UtteranceID != msg.UtteranceID || in.StreamID != msg.StreamID {
		return errors.New("no matching active input utterance")
	}
	s.activeInput = nil
	s.presence = PresenceActive

	// If the user started speaking directly from away, run the shared return
	// transition now that active input has ended (safe to restore cards & chime
	// once without speaking over input, leaving catch-up available after the turn).
	s.handleReturnIfPendingLocked(ctx, true)

	if msg.Disposition == InputDispositionDiscard {
		// Explicitly discarded input: zero provider call, zero dispatch.
		if s.activePlayback == nil && !s.catchupAfterNextTurn {
			s.maybeStartNextPendingReplyLocked(ctx)
		}
		return nil
	}

	// Committed turn: run provider planning and Hub dispatch strictly before any
	// spoken confirmation.
	plan, err := s.provider.PlanUtterance(ctx, UtteranceRequest{
		SessionID:   s.sessionID,
		UtteranceID: in.UtteranceID,
		RequestID:   in.RequestID,
		Transcript:  in.Transcript,
		ActiveView:  s.activeView,
	})
	if err != nil {
		s.emitErrorLocked(ErrCodeProviderError, err.Error(), true, in.RequestID)
		return err
	}

	if plan.ToolCall != nil {
		tc := plan.ToolCall
		rec, err := s.dispatcher.Dispatch(ctx, DispatchRequest{
			RequestID:   tc.RequestID,
			TargetHint:  tc.TargetHint,
			ProjectHint: tc.ProjectHint,
			Body:        tc.Body,
		})
		if err != nil {
			s.emitErrorLocked(ErrCodeProviderError, err.Error(), true, tc.RequestID)
			return err
		}

		// Emit authoritative Hub tool.result BEFORE any spoken confirmation or caption.
		// ProviderToolCallID is intentionally kept internal to the Hub boundary.
		toolMsg := ToolResultMessage{
			V:           ProtocolVersion,
			Type:        TypeToolResult,
			Epoch:       s.epoch,
			RequestID:   rec.RequestID,
			UtteranceID: in.UtteranceID,
			Outcome:     rec.Outcome,
			MessageID:   rec.MessageID,
			Recipient:   rec.Recipient,
			Project:     rec.Project,
			Candidates:  rec.Candidates,
			Reason:      rec.Reason,
		}
		s.emitMessageLocked(toolMsg)
		s.recordTimelineLocked(TimelineToolResult, s.generation, rec.MessageID, "", string(rec.Outcome))

		spoken, err := s.provider.RespondToReceipt(ctx, tc.ProviderToolCallID, toolMsg)
		if err != nil {
			s.emitErrorLocked(ErrCodeProviderError, err.Error(), true, tc.RequestID)
			return err
		}

		kind := PlaybackKindReceipt
		if rec.Outcome == ToolOutcomeAmbiguous {
			kind = PlaybackKindClarification
		}
		s.inFlightReceiptRequest = tc.RequestID
		_ = s.startPlaybackLocked(ctx, kind, nil, tc.RequestID, spoken.Text, spoken.FrameCount)
		return nil
	}

	if plan.DirectReply != "" {
		_ = s.startPlaybackLocked(ctx, PlaybackKindReceipt, nil, in.UtteranceID, plan.DirectReply, 4)
		return nil
	}

	if s.activePlayback == nil {
		if s.catchupAfterNextTurn && s.pendingCountLocked() > 0 {
			s.startCatchupOfferLocked(ctx)
		} else {
			s.maybeStartNextPendingReplyLocked(ctx)
		}
	}
	return nil
}

// ReconcileUnknown reconciles a previously unknown delivery without blind retry
// and emits the updated tool.result to the client.
func (s *Session) ReconcileUnknown(ctx context.Context, requestID string) (ToolResultMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, err := s.dispatcher.Reconcile(ctx, requestID)
	if err != nil {
		return ToolResultMessage{}, err
	}
	toolMsg := ToolResultMessage{
		V:          ProtocolVersion,
		Type:       TypeToolResult,
		Epoch:      s.epoch,
		RequestID:  rec.RequestID,
		Outcome:    rec.Outcome,
		MessageID:  rec.MessageID,
		Recipient:  rec.Recipient,
		Project:    rec.Project,
		Candidates: rec.Candidates,
		Reason:     rec.Reason,
	}
	if s.connected && s.reconciled {
		s.emitMessageLocked(toolMsg)
		s.recordTimelineLocked(TimelineToolResult, s.generation, rec.MessageID, "", "reconciled:"+string(rec.Outcome))
	}
	return toolMsg, nil
}

// DeliverDelayedReply injects an asynchronous delayed reply from a project agent.
// Delayed replies never trigger new provider tool calls.
func (s *Session) DeliverDelayedReply(ctx context.Context, reply IncomingReply) error {
	if reply.MessageID == "" || reply.Sender == "" || reply.Project == "" || reply.Summary == "" {
		return errors.New("incoming reply requires message_id, sender, project, and summary")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Redelivery of an existing message_id in the same session is idempotent for
	// active, pending, dismissed, and completed replies. Explicit replay is a
	// separate user action (card.action selected).
	if _, exists := s.replies[reply.MessageID]; exists {
		return nil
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
	s.recordTimelineLocked(TimelineArrival, s.generation, reply.MessageID, "", fmt.Sprintf("sender=%s project=%s", reply.Sender, reply.Project))

	// Case 4: Away, disconnected, or not reconciled -> retain pending (held for
	// explicit selection / catch-up on return), emit ZERO audio. If connected and
	// reconciled while away, emit the card silently so the client can display/select
	// it without generating audio.
	if !s.connected || !s.reconciled || s.presence == PresenceAway {
		rec.AwaitExplicitSelection = true
		s.returnedWithPending = true
		if s.connected && s.reconciled && s.presence == PresenceAway {
			s.emitReplyCardLocked(rec)
		}
		return nil
	}

	// Case 2: User is talking -> emit card, preserve turn, wait until safe (zero audio).
	if s.presence == PresenceTalking || s.activeInput != nil {
		s.emitReplyCardLocked(rec)
		return nil
	}

	// Case 3: Another reply is playing -> emit queued card, queue in arrival order.
	if s.activePlayback != nil {
		rec.PlaybackState = CardPlaybackQueued
		s.emitReplyCardLocked(rec)
		return nil
	}

	// Case 1: Present + quiet + connected -> 1 card, 1 cue, 1 attributed summary
	// without requiring a new user turn or tool call.
	s.emitReplyCardLocked(rec)
	_ = s.emitCueLocked(ctx, "arrival_cue_"+reply.MessageID)
	s.playReplyLocked(ctx, rec)
	return nil
}

// HandleCardAction handles client card.action events (displayed, selected, dismissed).
func (s *Session) HandleCardAction(ctx context.Context, msg CardActionMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()

	rec, ok := s.replies[msg.MessageID]
	if !ok {
		return fmt.Errorf("unknown reply message_id %q", msg.MessageID)
	}

	switch msg.Action {
	case CardActionDisplayed:
		// Strict invariant: card.action(displayed) != playback.ack(completed).
		rec.CardDisplayed = true
		return nil

	case CardActionDismissed:
		rec.Dismissed = true
		s.removePendingLocked(msg.MessageID)
		return nil

	case CardActionSelected:
		if s.activePlayback != nil {
			// Stop active playback with generation fence and record remainder if it was a reply.
			prevPB := s.activePlayback
			s.emitMessageLocked(PlaybackEndMessage{
				V:           ProtocolVersion,
				Type:        TypePlaybackEnd,
				Epoch:       s.epoch,
				PlaybackID:  prevPB.PlaybackID,
				Generation:  prevPB.Generation,
				Reason:      PlaybackEndCancelled,
				LastSentSeq: prevPB.LastSentSeq,
				Message:     "superseded by user card selection",
			})
			s.recordTimelineLocked(TimelineStop, prevPB.Generation, firstID(prevPB.MessageIDs), prevPB.PlaybackID, "card_selected_interrupt")
			if prevPB.Kind == PlaybackKindReply && len(prevPB.MessageIDs) > 0 {
				interruptedID := prevPB.MessageIDs[0]
				if interruptedID != msg.MessageID {
					if intRec, exists := s.replies[interruptedID]; exists && !intRec.Completed {
						intRec.PlaybackState = CardPlaybackInterrupted
						intRec.HasRemainder = true
						s.interruptedReplyID = interruptedID
						s.emitReplyCardLocked(intRec)
					}
				}
			}
			s.activePlayback = nil
		}
		rec.AwaitExplicitSelection = false
		s.playReplyLocked(ctx, rec)
		return nil
	}
	return nil
}

// HandleSessionCancel stops active playback if epoch and generation match.
func (s *Session) HandleSessionCancel(msg SessionCancelMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()

	if s.activePlayback == nil {
		return nil
	}
	if msg.Generation != s.activePlayback.Generation {
		s.recordTimelineLocked(TimelineStaleRejected, msg.Generation, "", msg.PlaybackID, "stale_generation_cancel")
		s.emitErrorLocked(ErrCodeStaleGeneration, fmt.Sprintf("cancel generation %d does not match active %d", msg.Generation, s.activePlayback.Generation), true, "")
		return fmt.Errorf("stale generation %d", msg.Generation)
	}

	pb := s.activePlayback
	s.emitMessageLocked(PlaybackEndMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackEnd,
		Epoch:       s.epoch,
		PlaybackID:  pb.PlaybackID,
		Generation:  pb.Generation,
		Reason:      PlaybackEndCancelled,
		LastSentSeq: pb.LastSentSeq,
		Message:     msg.Reason,
	})
	s.recordTimelineLocked(TimelineStop, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, msg.Reason)
	s.stopIncompleteReplyPlaybackLocked(pb, true, true)
	s.activePlayback = nil
	return nil
}

// HandlePlaybackAck processes client playback progress/completion/interruption.
// Stale epoch or stale generation acknowledgments are rejected and cannot
// consume cards, advance cursors, or complete replies.
func (s *Session) HandlePlaybackAck(ctx context.Context, ack PlaybackAckMessage) error {
	if err := ack.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(ack.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()

	pb := s.activePlayback
	if pb == nil {
		s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, "", ack.PlaybackID, "no_active_playback")
		s.emitErrorLocked(ErrCodeStaleGeneration, "no active playback for ack", true, "")
		return errors.New("no active playback")
	}
	if ack.Generation != pb.Generation || ack.PlaybackID != pb.PlaybackID {
		s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, "", ack.PlaybackID, "stale_generation_ack")
		s.emitErrorLocked(ErrCodeStaleGeneration, fmt.Sprintf("ack generation %d does not match active %d", ack.Generation, pb.Generation), true, "")
		return fmt.Errorf("stale generation %d (active %d)", ack.Generation, pb.Generation)
	}

	if ack.Seq > pb.LastSentSeq {
		s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, firstID(pb.MessageIDs), ack.PlaybackID, fmt.Sprintf("ack_seq_%d_exceeds_sent_%d", ack.Seq, pb.LastSentSeq))
		s.emitErrorLocked(ErrCodeInvalidMessage, fmt.Sprintf("ack seq %d exceeds last sent seq %d", ack.Seq, pb.LastSentSeq), true, "")
		return fmt.Errorf("ack seq %d exceeds last sent seq %d", ack.Seq, pb.LastSentSeq)
	}

	switch ack.Status {
	case PlaybackAckProgress:
		if ack.Seq > pb.LastAckedSeq {
			pb.LastAckedSeq = ack.Seq
		}
		s.pumpPlaybackFramesLocked()
		return nil

	case PlaybackAckInterrupted:
		if ack.Seq > pb.LastAckedSeq {
			pb.LastAckedSeq = ack.Seq
		}
		s.recordTimelineLocked(TimelineStop, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, "client_interrupted")
		s.stopIncompleteReplyPlaybackLocked(pb, true, true)
		s.activePlayback = nil
		return nil

	case PlaybackAckCompleted:
		lastFrameIdx := int64(len(pb.Frames) - 1)
		if !pb.GeneratedSent || ack.Seq != lastFrameIdx {
			s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, firstID(pb.MessageIDs), ack.PlaybackID, fmt.Sprintf("early_completion_seq_%d_want_%d", ack.Seq, lastFrameIdx))
			s.emitErrorLocked(ErrCodeInvalidMessage, fmt.Sprintf("completed ack seq %d requires final emitted frame seq %d", ack.Seq, lastFrameIdx), true, "")
			return fmt.Errorf("completed ack seq %d requires final emitted frame seq %d (generated=%t)", ack.Seq, lastFrameIdx, pb.GeneratedSent)
		}
		if ack.Seq > pb.LastAckedSeq {
			pb.LastAckedSeq = ack.Seq
		}
		s.recordTimelineLocked(TimelineCompletion, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, "client_playback_completed")
		finishedKind := pb.Kind
		finishedMsgIDs := pb.MessageIDs
		s.activePlayback = nil

		// Only genuine completion of a reply's own playback consumes the reply card.
		// Offer/cue/receipt streams reference replies without marking them heard.
		if finishedKind == PlaybackKindReply {
			for _, mid := range finishedMsgIDs {
				if rec, ok := s.replies[mid]; ok {
					rec.Completed = true
					rec.HasRemainder = false
					rec.PlaybackState = CardPlaybackCompleted
					s.removePendingLocked(mid)
					s.emitReplyCardLocked(rec)
				}
			}
		}

		// After a selected reply completes, offer remainder of interrupted reply if any.
		if finishedKind == PlaybackKindReply && s.interruptedReplyID != "" {
			intID := s.interruptedReplyID
			s.interruptedReplyID = ""
			if intRec, ok := s.replies[intID]; ok && !intRec.Completed && !intRec.Dismissed {
				intRec.AwaitExplicitSelection = true
				offer := fmt.Sprintf("Would you like to hear the rest of the reply from %s in project %s?", intRec.Sender, intRec.Project)
				_ = s.startPlaybackLocked(ctx, PlaybackKindRemainderOffer, []string{intID}, "remainder_"+intID, offer, 4)
				return nil
			}
		}

		// After a new user request completes following return from away, offer catch-up.
		if finishedKind == PlaybackKindReceipt && s.catchupAfterNextTurn && s.pendingCountLocked() > 0 {
			s.startCatchupOfferLocked(ctx)
			return nil
		}

		// For offer playbacks, wait for explicit user action rather than auto-playing
		// queued items. Otherwise, play next queued reply if present and quiet.
		if finishedKind != PlaybackKindCatchupOffer && finishedKind != PlaybackKindRemainderOffer &&
			s.presence == PresenceActive && s.activeInput == nil {
			s.maybeStartNextPendingReplyLocked(ctx)
		}
		return nil
	}
	return nil
}

// CheckIdleTimeout enforces the bounded idle/session timeout, including stalled
// active playback or input streams that stop receiving client activity/acks.
// If idle duration >= idleTimeout, emits session.close(idle_timeout), disconnects,
// transitions any unfinished reply playback back to pending/recoverable, and
// suppresses further audio.
func (s *Session) CheckIdleTimeout() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.connected {
		return false
	}
	if s.clock().Sub(s.lastActivity) < s.idleTimeout {
		return false
	}

	if s.activePlayback != nil {
		pb := s.activePlayback
		s.recordTimelineLocked(TimelineStop, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, "idle_timeout")
		s.stopIncompleteReplyPlaybackLocked(pb, false, false)
		s.activePlayback = nil
		s.unackedPlayback = nil
	}
	s.activeInput = nil

	s.emitMessageLocked(SessionCloseMessage{
		V:      ProtocolVersion,
		Type:   TypeSessionClose,
		Epoch:  s.epoch,
		Code:   CloseCodeIdleTimeout,
		Reason: "session idle timeout exceeded",
	})
	s.recordTimelineLocked(TimelineSessionClosed, s.generation, "", "", string(CloseCodeIdleTimeout))
	s.connected = false
	s.reconciled = false
	s.returnedWithPending = s.pendingCountLocked() > 0
	return true
}

// HandleClose processes a client-initiated session.close, preserving any
// unfinished reply playback as pending/recoverable for the next reconnect.
func (s *Session) HandleClose(msg SessionCloseMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg.Epoch != 0 && s.connected && msg.Epoch != s.epoch {
		s.recordTimelineLocked(TimelineStaleRejected, 0, "", "", fmt.Sprintf("stale_epoch_close_%d_want_%d", msg.Epoch, s.epoch))
		s.emitErrorLocked(ErrCodeStaleEpoch, fmt.Sprintf("close epoch %d does not match active epoch %d", msg.Epoch, s.epoch), true, "")
		return fmt.Errorf("stale close epoch %d (active %d)", msg.Epoch, s.epoch)
	}
	if s.activePlayback != nil {
		pb := s.activePlayback
		s.recordTimelineLocked(TimelineStop, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, "session_close")
		s.stopIncompleteReplyPlaybackLocked(pb, false, false)
		s.activePlayback = nil
		s.unackedPlayback = nil
	}
	s.activeInput = nil
	s.connected = false
	s.reconciled = false
	s.returnedWithPending = s.pendingCountLocked() > 0
	s.recordTimelineLocked(TimelineSessionClosed, s.generation, "", "", string(msg.Code))
	return nil
}

// --- Internal helpers (caller must hold s.mu) ---

func (s *Session) requireEpochAndReconciledLocked(epoch uint64) error {
	if !s.connected || !s.reconciled {
		s.recordTimelineLocked(TimelineStaleRejected, 0, "", "", "not_reconciled")
		s.emitErrorLocked(ErrCodeNotReconciled, "session not reconciled; send session.hello first", true, "")
		return errors.New("session not reconciled")
	}
	if epoch != s.epoch {
		s.recordTimelineLocked(TimelineStaleRejected, 0, "", "", fmt.Sprintf("stale_epoch_%d_want_%d", epoch, s.epoch))
		s.emitErrorLocked(ErrCodeStaleEpoch, fmt.Sprintf("epoch %d does not match active epoch %d", epoch, s.epoch), true, "")
		return fmt.Errorf("stale epoch %d (active %d)", epoch, s.epoch)
	}
	return nil
}

func (s *Session) emitCueLocked(ctx context.Context, refID string) error {
	if !s.connected || !s.reconciled {
		return errors.New("not reconciled")
	}
	frames, err := s.provider.SynthesizeSpeech(ctx, refID, "cue", s.audioFormat, 1)
	if err != nil {
		return err
	}
	s.generation++
	s.nextStreamID++
	s.nextPlaybackID++
	pbID := fmt.Sprintf("pb_cue_%04d", s.nextPlaybackID)
	s.emitMessageLocked(PlaybackStartMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackStart,
		Epoch:       s.epoch,
		PlaybackID:  pbID,
		StreamID:    s.nextStreamID,
		Generation:  s.generation,
		Kind:        PlaybackKindCue,
		Audio:       s.audioFormat,
		TotalFrames: len(frames),
		StartSeq:    0,
	})
	f := AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		Flags:      FrameFlagCue | FrameFlagEndOfStream,
		StreamID:   s.nextStreamID,
		Epoch:      s.epoch,
		Generation: s.generation,
		Sequence:   0,
		Payload:    frames[0],
	}
	s.emitFrameLocked(f)
	s.emitMessageLocked(PlaybackEndMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackEnd,
		Epoch:       s.epoch,
		PlaybackID:  pbID,
		Generation:  s.generation,
		Reason:      PlaybackEndGenerated,
		LastSentSeq: 0,
	})
	s.recordTimelineLocked(TimelineCueEmitted, s.generation, "", pbID, refID)
	return nil
}

func (s *Session) playReplyLocked(ctx context.Context, rec *ReplyRecord) {
	summaryText := fmt.Sprintf("Reply from %s in project %s: %s", rec.Sender, rec.Project, rec.Summary)
	frameCount := rec.FrameCount
	if frameCount <= 0 {
		frameCount = 16
	}
	if err := s.startPlaybackLocked(ctx, PlaybackKindReply, []string{rec.MessageID}, rec.MessageID, summaryText, frameCount); err != nil {
		// Card MUST be preserved if speech synthesis fails.
		rec.PlaybackState = CardPlaybackSpeechFailed
		rec.CardPreserved = true
		s.emitErrorLocked(ErrCodeSpeechFailed, fmt.Sprintf("speech synthesis failed for %s: %v", rec.MessageID, err), true, "")
		s.emitReplyCardLocked(rec)
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, rec.MessageID, "", err.Error())
		return
	}
	rec.PlaybackState = CardPlaybackPlaying
	s.emitReplyCardLocked(rec)
}

func (s *Session) startCatchupOfferLocked(ctx context.Context) {
	s.catchupAfterNextTurn = false
	s.catchupOffered = true
	pending := s.pendingCountLocked()
	if pending == 0 {
		return
	}
	ids := make([]string, 0, pending)
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			rec.AwaitExplicitSelection = true
			ids = append(ids, id)
		}
	}
	text := fmt.Sprintf("You have %d pending reply waiting. Would you like to hear it now?", pending)
	if pending > 1 {
		text = fmt.Sprintf("You have %d pending replies waiting. Would you like to catch up now?", pending)
	}
	_ = s.startPlaybackLocked(ctx, PlaybackKindCatchupOffer, ids, "catchup_offer", text, 4)
}

func (s *Session) maybeStartNextPendingReplyLocked(ctx context.Context) {
	if !s.connected || !s.reconciled || s.activePlayback != nil || s.activeInput != nil || s.presence != PresenceActive {
		return
	}
	for _, id := range s.pendingOrder {
		rec, ok := s.replies[id]
		if !ok || rec.Completed || rec.Dismissed || rec.AwaitExplicitSelection || rec.PlaybackState == CardPlaybackSpeechFailed {
			continue
		}
		_ = s.emitCueLocked(ctx, "queued_cue_"+rec.MessageID)
		s.playReplyLocked(ctx, rec)
		return
	}
}

func (s *Session) startPlaybackLocked(ctx context.Context, kind PlaybackKind, messageIDs []string, refID string, text string, frameCount int) error {
	if !s.connected || !s.reconciled {
		return errors.New("session not reconciled")
	}
	frames, err := s.provider.SynthesizeSpeech(ctx, refID, text, s.audioFormat, frameCount)
	if err != nil {
		return err
	}

	s.generation++
	s.nextStreamID++
	s.nextPlaybackID++
	pbID := fmt.Sprintf("pb_%04d", s.nextPlaybackID)

	pb := &activePlaybackState{
		PlaybackID:   pbID,
		StreamID:     s.nextStreamID,
		Generation:   s.generation,
		Kind:         kind,
		MessageIDs:   slices.Clone(messageIDs),
		Frames:       frames,
		StartSeq:     0,
		LastSentSeq:  -1,
		LastAckedSeq: -1,
		CaptionText:  text,
	}
	s.activePlayback = pb

	s.emitMessageLocked(PlaybackStartMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackStart,
		Epoch:       s.epoch,
		PlaybackID:  pb.PlaybackID,
		StreamID:    pb.StreamID,
		Generation:  pb.Generation,
		MessageIDs:  slices.Clone(pb.MessageIDs),
		Kind:        pb.Kind,
		Audio:       s.audioFormat,
		TotalFrames: len(pb.Frames),
		StartSeq:    0,
	})

	s.nextCaptionSeq++
	s.emitMessageLocked(CaptionUpdateMessage{
		V:          ProtocolVersion,
		Type:       TypeCaptionUpdate,
		Epoch:      s.epoch,
		Speaker:    CaptionSpeakerAssistant,
		SpanID:     fmt.Sprintf("cap_%04d", s.nextCaptionSeq),
		Seq:        s.nextCaptionSeq,
		Text:       text,
		Final:      true,
		PlaybackID: pb.PlaybackID,
		Generation: pb.Generation,
	})

	s.pumpPlaybackFramesLocked()
	return nil
}

func (s *Session) resumePlaybackLocked(prev *activePlaybackState, resumeFromSeq int64) {
	if !s.connected || !s.reconciled {
		return
	}
	s.generation++
	s.nextStreamID++
	pb := &activePlaybackState{
		PlaybackID:   prev.PlaybackID,
		StreamID:     s.nextStreamID,
		Generation:   s.generation,
		Kind:         prev.Kind,
		MessageIDs:   slices.Clone(prev.MessageIDs),
		Frames:       prev.Frames,
		StartSeq:     resumeFromSeq,
		LastSentSeq:  resumeFromSeq - 1,
		LastAckedSeq: resumeFromSeq - 1,
		CaptionText:  prev.CaptionText,
	}
	s.activePlayback = pb

	s.emitMessageLocked(PlaybackStartMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackStart,
		Epoch:       s.epoch,
		PlaybackID:  pb.PlaybackID,
		StreamID:    pb.StreamID,
		Generation:  pb.Generation,
		MessageIDs:  slices.Clone(pb.MessageIDs),
		Kind:        pb.Kind,
		Audio:       s.audioFormat,
		TotalFrames: len(pb.Frames),
		StartSeq:    resumeFromSeq,
	})
	s.pumpPlaybackFramesLocked()
}

// pumpPlaybackFramesLocked emits outbound binary audio frames up to the bounded
// credit pacing window (default 12 frames ahead of LastAckedSeq).
func (s *Session) pumpPlaybackFramesLocked() {
	pb := s.activePlayback
	if pb == nil || !s.connected || !s.reconciled || s.presence == PresenceAway {
		return
	}

	maxAllowedSeq := pb.LastAckedSeq + int64(s.creditWindowFrames)
	lastFrameIdx := int64(len(pb.Frames) - 1)
	if maxAllowedSeq > lastFrameIdx {
		maxAllowedSeq = lastFrameIdx
	}

	for pb.LastSentSeq < maxAllowedSeq {
		nextSeq := pb.LastSentSeq + 1
		var flags FrameFlags
		if nextSeq == lastFrameIdx {
			flags |= FrameFlagEndOfStream
		}
		frame := AudioFrame{
			Version:    ProtocolVersion,
			Kind:       FrameKindPlayback,
			Flags:      flags,
			StreamID:   pb.StreamID,
			Epoch:      s.epoch,
			Generation: pb.Generation,
			Sequence:   uint64(nextSeq),
			Payload:    pb.Frames[nextSeq],
		}
		s.emitFrameLocked(frame)
		pb.LastSentSeq = nextSeq
		if !pb.FirstAudioLog {
			pb.FirstAudioLog = true
			s.recordTimelineLocked(TimelineFirstPlayableAudio, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, fmt.Sprintf("seq=%d", nextSeq))
		}
	}

	// Emit playback.end(generated) once all frames have been transmitted.
	// Strict invariant: this does NOT mark the reply completed!
	if pb.LastSentSeq == lastFrameIdx && !pb.GeneratedSent {
		pb.GeneratedSent = true
		s.emitMessageLocked(PlaybackEndMessage{
			V:           ProtocolVersion,
			Type:        TypePlaybackEnd,
			Epoch:       s.epoch,
			PlaybackID:  pb.PlaybackID,
			Generation:  pb.Generation,
			Reason:      PlaybackEndGenerated,
			LastSentSeq: pb.LastSentSeq,
		})
	}
}

func (s *Session) emitReplyCardLocked(rec *ReplyRecord) {
	s.emitMessageLocked(ReplyCardMessage{
		V:             ProtocolVersion,
		Type:          TypeReplyCard,
		Epoch:         s.epoch,
		MessageID:     rec.MessageID,
		Sender:        rec.Sender,
		Project:       rec.Project,
		Summary:       rec.Summary,
		Link:          rec.Link,
		ArrivalSeq:    rec.ArrivalSeq,
		PlaybackState: rec.PlaybackState,
		HasRemainder:  rec.HasRemainder,
	})
	s.recordTimelineLocked(TimelineCardEmitted, s.generation, rec.MessageID, "", string(rec.PlaybackState))
}

func (s *Session) emitPendingCardsLocked() {
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			s.emitReplyCardLocked(rec)
		}
	}
}

func (s *Session) emitErrorLocked(code ErrorCode, message string, recoverable bool, requestID string) {
	s.emitMessageLocked(SessionErrorMessage{
		V:           ProtocolVersion,
		Type:        TypeSessionError,
		Epoch:       s.epoch,
		Code:        code,
		Message:     message,
		Recoverable: recoverable,
		RequestID:   requestID,
	})
}

func (s *Session) emitMessageLocked(msg Message) {
	// Validate every emitted message through the strict v1 codec so invalid wire
	// envelopes cannot escape the session engine.
	if _, err := MarshalMessage(msg); err != nil {
		panic(fmt.Sprintf("voiceproto session emitted invalid %s message: %v", msg.MessageType(), err))
	}
	s.outboundMessages = append(s.outboundMessages, msg)
}

func (s *Session) emitFrameLocked(frame AudioFrame) {
	if _, err := EncodeAudioFrame(frame); err != nil {
		panic(fmt.Sprintf("voiceproto session emitted invalid binary frame: %v", err))
	}
	s.outboundFrames = append(s.outboundFrames, frame)
}

func (s *Session) recordTimelineLocked(kind TimelineEventKind, gen uint64, msgID, pbID, detail string) {
	now := s.clock()
	s.timeline = append(s.timeline, TimelineEvent{
		At:         now,
		OffsetMs:   now.Sub(s.startedAt).Milliseconds(),
		Kind:       kind,
		Epoch:      s.epoch,
		Generation: gen,
		MessageID:  msgID,
		PlaybackID: pbID,
		Detail:     detail,
	})
}

func (s *Session) pendingCountLocked() int {
	n := 0
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			n++
		}
	}
	return n
}

func (s *Session) removePendingLocked(messageID string) {
	s.pendingOrder = slices.DeleteFunc(s.pendingOrder, func(id string) bool {
		return id == messageID
	})
}

// stopIncompleteReplyPlaybackLocked transitions any reply referenced by an
// unfinished playback stream out of "playing" into a recoverable pending state
// held for explicit user selection, optionally marking HasRemainder and emitting
// an updated reply.card when connected and reconciled.
func (s *Session) stopIncompleteReplyPlaybackLocked(pb *activePlaybackState, hasRemainder bool, emitCard bool) {
	if pb == nil || pb.Kind != PlaybackKindReply {
		return
	}
	for _, mid := range pb.MessageIDs {
		if rec, ok := s.replies[mid]; ok && !rec.Completed && !rec.Dismissed {
			rec.PlaybackState = CardPlaybackPending
			rec.AwaitExplicitSelection = true
			if hasRemainder {
				rec.HasRemainder = true
			}
			if emitCard && s.connected && s.reconciled {
				s.emitReplyCardLocked(rec)
			}
		}
	}
}

func (s *Session) markPendingAwaitSelectionLocked() {
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			rec.AwaitExplicitSelection = true
		}
	}
}

// handleReturnIfPendingLocked is the single shared return-from-away/offline
// transition used by HandleHello, HandleActivityUpdate, and HandleInputEnd.
// It consumes returnedWithPending at most once (preventing duplicate cues on
// repeated activity updates), keeps backlog items held until explicit choice,
// optionally re-emits pending cards, chimes once when safe (no active input or
// playback), and arms catchupAfterNextTurn so the user's request goes first.
func (s *Session) handleReturnIfPendingLocked(ctx context.Context, reemitCards bool) bool {
	if !s.connected || !s.reconciled || !s.returnedWithPending || s.pendingCountLocked() == 0 {
		return false
	}
	if s.presence != PresenceActive || s.activeInput != nil {
		return false
	}
	s.markPendingAwaitSelectionLocked()
	s.returnedWithPending = false
	s.catchupAfterNextTurn = true
	if reemitCards {
		s.emitPendingCardsLocked()
	}
	if s.activePlayback == nil {
		_ = s.emitCueLocked(ctx, "return_catchup_cue")
	}
	return true
}

func firstID(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}
