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
	"strings"
	"time"
)

// Defaults for the per-session committed-turn queue. A negotiated
// auto_turns session may queue several turns; any other session keeps a
// single pending slot behind the running turn.
const (
	DefaultMaxQueuedTurns      = 4
	DefaultMaxQueuedTurnBytes  = 2 * DefaultMaxUtteranceBytes
	legacyMaxQueuedTurns       = 1
	completedTurnKeysRetained  = 16
	defaultTurnNotExecutedText = "voice turn was not executed"
)

// ErrTurnNotExecuted is returned by RunCommittedTurn when an execution-time
// check denied an already admitted turn.
var ErrTurnNotExecuted = errors.New("voice turn was not executed")

// AdmitOutcome classifies what AdmitCommit did with an input.end.
type AdmitOutcome string

const (
	// AdmitAdmitted: the capture was detached into an owned queued turn.
	AdmitAdmitted AdmitOutcome = "admitted"
	// AdmitDiscarded: a discard disposition dropped the matching open capture.
	AdmitDiscarded AdmitOutcome = "discarded"
	// AdmitDuplicateIgnored: the same (epoch, utterance, stream) was already
	// admitted; nothing changed.
	AdmitDuplicateIgnored AdmitOutcome = "duplicate_ignored"
	// AdmitRejectedBusy: the queue bound (count or bytes) was exceeded; the
	// capture was zeroed and nothing was queued.
	AdmitRejectedBusy AdmitOutcome = "rejected_busy"
)

// AdmitResult is returned by AdmitCommit.
type AdmitResult struct {
	Outcome     AdmitOutcome
	UtteranceID string
	RequestID   string
}

// CommittedTurn is an immutable, queue-owned snapshot of one committed
// utterance. Its PCM is moved (never aliased) out of the active capture at
// commit time so a later input.start cannot touch it.
type CommittedTurn struct {
	Epoch       uint64
	UtteranceID string
	StreamID    uint32
	RequestID   string
	TurnID      uint64
	Trigger     InputTrigger
	Reason      InputEndReason
	Transcript  string
	AudioFormat AudioFormat
	PCM         []byte
	AdmittedAt  time.Time
	// InputStartedAt is when the Hub accepted this turn's input.start.
	InputStartedAt time.Time
	// SpokenCapture is the authorized capture identity recorded when this
	// turn's input stream was admitted (see spokenBindInputStartLocked).
	SpokenCapture SpokenCaptureBinding
}

// ExecGate is consulted by RunCommittedTurn before planning and immediately
// before dispatch. A non-nil error drops the turn without executing it.
type ExecGate func(ctx context.Context, t *CommittedTurn) error

type turnKey struct {
	epoch       uint64
	utteranceID string
	streamID    uint32
}

// QueuedTurnCount reports how many admitted turns are waiting to run.
func (s *Session) QueuedTurnCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.turnQueue)
}

// QueuedTurnBytes reports the PCM bytes held by queued (not running) turns.
func (s *Session) QueuedTurnBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queuedBytes
}

// TurnReady returns a capacity-1 channel signalled whenever a turn is
// admitted. Signals coalesce; consumers must drain with RunQueuedTurns.
func (s *Session) TurnReady() <-chan struct{} {
	return s.turnNotify
}

// AutoTurnsNegotiated reports whether the current epoch negotiated auto_turns.
func (s *Session) AutoTurnsNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.autoTurns
}

// SetAutoTurnsAllowed records whether the Hub may grant the auto_turns
// capability to the next session.hello (experiment gate).
func (s *Session) SetAutoTurnsAllowed(allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoTurnsAllowed = allowed
}

func (s *Session) maxQueuedTurnsLocked() int {
	if !s.autoTurns {
		return legacyMaxQueuedTurns
	}
	if s.maxQueuedTurns > 0 {
		return s.maxQueuedTurns
	}
	return DefaultMaxQueuedTurns
}

func (s *Session) maxQueuedBytesLocked() int64 {
	if s.maxQueuedBytes > 0 {
		return s.maxQueuedBytes
	}
	return DefaultMaxQueuedTurnBytes
}

// AdmitCommit validates an input.end and, for a commit, synchronously detaches
// an owned CommittedTurn from the active capture and appends it to the bounded
// FIFO queue. Duplicates are judged against admitted turns only (queued,
// running or recently completed); the active capture is never a duplicate
// merely because it is open. A stale or unmatched end returns
// ErrUnmatchedInputEnd without touching the capture or the queue.
func (s *Session) AdmitCommit(ctx context.Context, msg InputEndMessage) (AdmitResult, error) {
	if err := msg.Validate(); err != nil {
		return AdmitResult{}, err
	}
	res := AdmitResult{UtteranceID: msg.UtteranceID}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.refreshForegroundClearLocked()
	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return res, err
	}
	s.lastActivity = s.clock()

	key := turnKey{epoch: msg.Epoch, utteranceID: msg.UtteranceID, streamID: msg.StreamID}
	for _, k := range s.admittedKeys {
		if k == key {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "duplicate_input_end")
			res.Outcome = AdmitDuplicateIgnored
			return res, nil
		}
	}

	in := s.activeInput
	if in == nil || in.UtteranceID != msg.UtteranceID || in.StreamID != msg.StreamID {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "unmatched_input_end_"+string(msg.Disposition))
		return res, ErrUnmatchedInputEnd
	}
	res.RequestID = in.RequestID
	pcm := in.AudioBuf
	in.AudioBuf = nil
	s.activeInput = nil
	s.talking = false
	s.userHesitating = false

	// A user who started speaking from away has returned; run the shared
	// return transition now that the capture has ended.
	s.handleReturnIfPendingLocked(ctx, true)

	if msg.Disposition == InputDispositionDiscard {
		clear(pcm)
		if s.canEmitAudioLocked() && s.activePlayback == nil && !s.catchupAfterNextTurn {
			s.maybeStartNextPendingReplyLocked(ctx)
		}
		res.Outcome = AdmitDiscarded
		return res, nil
	}

	if len(s.turnQueue) >= s.maxQueuedTurnsLocked() || s.queuedBytes+int64(len(pcm)) > s.maxQueuedBytesLocked() {
		clear(pcm)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "turn_queue_full")
		res.Outcome = AdmitRejectedBusy
		return res, nil
	}

	s.turnSeq++
	s.stampDebugTurnLocked(s.turnSeq, in.CaptureGen)
	turn := &CommittedTurn{
		Epoch:       msg.Epoch,
		UtteranceID: in.UtteranceID,
		StreamID:    in.StreamID,
		RequestID:   in.RequestID,
		TurnID:      s.turnSeq,
		Trigger:     in.Trigger,
		Reason:      msg.Reason,
		Transcript:  in.Transcript,
		AudioFormat: in.AudioFormat,
		PCM:         pcm,
		AdmittedAt:  s.clock(),

		InputStartedAt: in.StartedAt,
		SpokenCapture:  s.spokenCaptureBindingLocked(in),
	}
	s.turnQueue = append(s.turnQueue, turn)
	s.queuedBytes += int64(len(pcm))
	s.admittedKeys = append(s.admittedKeys, key)
	select {
	case s.turnNotify <- struct{}{}:
	default:
	}
	res.Outcome = AdmitAdmitted
	return res, nil
}

// beginRunner claims the single turn runner for the current epoch. It returns
// a token, or 0 when another runner for this epoch is already draining.
func (s *Session) beginRunner() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginRunnerLocked()
}

// beginRunnerIfEpoch claims the single turn runner only while the session is
// still at epoch. If the session has moved to a newer epoch and turns are
// queued for it, TurnReady is re-signaled so the successor connection's worker
// drains them.
func (s *Session) beginRunnerIfEpoch(epoch uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch != epoch {
		if len(s.turnQueue) > 0 {
			select {
			case s.turnNotify <- struct{}{}:
			default:
			}
		}
		return 0
	}
	return s.beginRunnerLocked()
}

func (s *Session) beginRunnerLocked() uint64 {
	if s.runnerActive && s.runnerEpoch == s.epoch {
		return 0
	}
	s.runnerSeq++
	s.runnerActive = true
	s.runnerEpoch = s.epoch
	s.runnerToken = s.runnerSeq
	return s.runnerToken
}

// popTurn removes the next queued turn for the runner holding token. When the
// queue is empty (or the runner was superseded or cancelled) it releases the
// runner in the same critical section, so a concurrent admit either sees the
// turn popped here or sees the runner released and signals a new one.
func (s *Session) popTurn(ctx context.Context, token uint64) *CommittedTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token != s.runnerToken {
		return nil
	}
	if s.runnerEpoch != s.epoch {
		if len(s.turnQueue) > 0 {
			select {
			case s.turnNotify <- struct{}{}:
			default:
			}
		}
		return nil
	}
	if ctx.Err() != nil || len(s.turnQueue) == 0 {
		s.runnerActive = false
		return nil
	}
	t := s.turnQueue[0]
	s.turnQueue[0] = nil
	s.turnQueue = s.turnQueue[1:]
	s.queuedBytes -= int64(len(t.PCM))
	return t
}

// RunQueuedTurns runs admitted turns strictly in order until the queue is
// empty, so coalesced wakeups can never strand a turn. onResult, when non-nil,
// is called after each turn with its error. A second concurrent call for the
// same epoch returns immediately; the active runner drains the queue.
func (s *Session) RunQueuedTurns(ctx context.Context, gate ExecGate, onResult func(*CommittedTurn, error)) {
	token := s.beginRunner()
	if token == 0 {
		return
	}
	s.drainRunnerTurns(ctx, token, gate, onResult)
}

// RunQueuedTurnsIfEpoch runs admitted turns only while the session is still at
// epoch. If the session has moved to a newer epoch (a superseded connection's
// worker woke up on TurnReady), it re-signals TurnReady when turns are queued
// so the current connection's worker drains them, and returns false without
// claiming the runner or popping any turn.
func (s *Session) RunQueuedTurnsIfEpoch(ctx context.Context, epoch uint64, gate ExecGate, onResult func(*CommittedTurn, error)) bool {
	token := s.beginRunnerIfEpoch(epoch)
	if token == 0 {
		return false
	}
	s.drainRunnerTurns(ctx, token, gate, onResult)
	return true
}

func (s *Session) drainRunnerTurns(ctx context.Context, token uint64, gate ExecGate, onResult func(*CommittedTurn, error)) {
	for {
		t := s.popTurn(ctx, token)
		if t == nil {
			return
		}
		err := s.RunCommittedTurn(ctx, t, gate)
		if onResult != nil {
			onResult(t, err)
		}
	}
}

// clearTurnQueueLocked zeroes every queued turn's PCM and empties the queue.
func (s *Session) clearTurnQueueLocked() {
	for i, t := range s.turnQueue {
		clear(t.PCM)
		t.PCM = nil
		s.turnQueue[i] = nil
	}
	s.turnQueue = nil
	s.queuedBytes = 0
}

// finishTurnKeyLocked trims the admitted-key history to the queued and
// running turns plus the most recent completed ones.
func (s *Session) trimAdmittedKeysLocked() {
	limit := s.maxQueuedTurnsLocked() + 1 + completedTurnKeysRetained
	if n := len(s.admittedKeys) - limit; n > 0 {
		s.admittedKeys = append([]turnKey(nil), s.admittedKeys[n:]...)
	}
}

// emitTurnErrorLocked emits a turn-scoped session.error. utterance_id is added
// only on sessions that negotiated auto_turns so strict legacy decoders never
// see the additive field.
func (s *Session) emitTurnErrorLocked(code ErrorCode, stage ErrorStage, message, requestID, utteranceID string) {
	if s.epoch == 0 {
		return
	}
	msg := SessionErrorMessage{
		V:           ProtocolVersion,
		Type:        TypeSessionError,
		Epoch:       s.epoch,
		Code:        code,
		Stage:       stage,
		Message:     message,
		Recoverable: true,
		RequestID:   requestID,
	}
	if s.autoTurns {
		msg.UtteranceID = utteranceID
	}
	_ = s.emitMessageLocked(msg)
}

// rejectTurnNotExecuted reports an admitted turn that an execution-time check
// refused. Nothing is planned or dispatched for it.
func (s *Session) rejectTurnNotExecuted(_ context.Context, t *CommittedTurn, cause error) error {
	s.mu.Lock()
	if s.connected && s.reconciled && s.epoch == t.Epoch {
		s.emitTurnErrorLocked(ErrCodeProviderError, ErrorStageTurnNotExecuted, defaultTurnNotExecutedText, t.RequestID, t.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "turn_not_executed")
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return errors.Join(ErrTurnNotExecuted, cause)
}

// emitTextReceiptLocked surfaces a turn outcome as a final assistant caption
// when speech is not allowed (user speaking, away, or another turn queued).
// It never queues audio, so no stale confirmation is replayed later.
func (s *Session) emitTextReceiptLocked(requestID, utteranceID, text string) {
	s.emitTextReceiptWithVisibleKindLocked(requestID, utteranceID, text, DirectOutcomeNone, VisibleAnswerReceipt)
}

func (s *Session) emitTextReceiptWithOutcomeLocked(requestID, utteranceID, text string, outcomeKind DirectOutcomeKind) {
	s.emitTextReceiptWithVisibleKindLocked(requestID, utteranceID, text, outcomeKind, visibleAnswerKindForOutcome(outcomeKind))
}

func (s *Session) emitTextReceiptWithVisibleKindLocked(requestID, utteranceID, text string, outcomeKind DirectOutcomeKind, visibleKind VisibleAnswerKind) {
	s.emitTextReceiptWithOptionsLocked(requestID, utteranceID, text, outcomeKind, visibleKind, false)
}

func (s *Session) emitTextReceiptWithOptionsLocked(requestID, utteranceID, text string, outcomeKind DirectOutcomeKind, visibleKind VisibleAnswerKind, skipRecord bool) {
	if !s.connected || !s.reconciled || strings.TrimSpace(text) == "" {
		return
	}
	s.nextCaptionSeq++
	msg := CaptionUpdateMessage{
		V:       ProtocolVersion,
		Type:    TypeCaptionUpdate,
		Epoch:   s.epoch,
		Speaker: CaptionSpeakerAssistant,
		SpanID:  fmt.Sprintf("cap_%04d", s.nextCaptionSeq),
		Seq:     s.nextCaptionSeq,
		Text:    text,
		Final:   true,
	}
	if s.feedCorrelation {
		msg.RequestID = requestID
		msg.UtteranceID = utteranceID
	}
	if s.directAnswers && outcomeKind != DirectOutcomeNone {
		msg.OutcomeKind = outcomeKind
	}
	if err := s.emitMessageLocked(msg); err == nil && !skipRecord {
		s.recordVisibleAnswerLocked(utteranceID, msg.SpanID, "", text, visibleKind)
	}
}

// speechAllowedForTurnLocked reports whether a finished turn may speak: output
// must be eligible and no later turn may be waiting behind it.
func (s *Session) speechAllowedForTurnLocked() bool {
	return s.canEmitAudioLocked() && len(s.turnQueue) == 0
}
