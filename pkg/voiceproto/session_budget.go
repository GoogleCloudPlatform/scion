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

import "time"

const (
	// BudgetPlanningRefusedText is the caption when the turn budget refused
	// planning before any action: nothing was sent.
	BudgetPlanningRefusedText = "Voice is temporarily unavailable. Nothing was sent."
	// BudgetSpeechRefusedText is the caption when the turn budget refused the
	// speech for a read-only answer.
	BudgetSpeechRefusedText = "I can’t read that aloud right now."
)

// finishBudgetPlanningRefusalLocked ends a turn whose planning call was
// refused by the local turn budget. It shows the fixed caption and, when
// speech was eligible, the display-only "Audio unavailable." status once. It
// invalidates this session's pending spoken confirmation and agent offer so a
// later "yes" cannot act on them, and never speaks, offers, retries, sends, or
// emits a generic session.error. The returned error is Handled. s.mu is held on
// entry and released before return.
func (s *Session) finishBudgetPlanningRefusalLocked(in *CommittedTurn, cause error, elapsed time.Duration, reason InputEndReason) error {
	s.spokenInvalidateLocked("turn_budget_planning_refused")
	s.agentOffer = nil
	s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "turn_budget_planning_refused")
	eligible := s.receiptSpeechEligibleLocked()
	s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, BudgetPlanningRefusedText, DirectOutcomeLimitation, visibleAnswerKindForOutcome(DirectOutcomeLimitation), true)
	if eligible {
		s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return &ProviderStageError{Stage: ErrorStagePlanning, Err: cause, Handled: true, ElapsedSinceInputEnd: elapsed, InputEndReason: reason}
}

// finishBudgetSynthesisRefusalLocked ends a read-only direct answer whose
// speech was refused by the local turn budget: the fixed notice, the
// separately authorized answer text as a caption only, and the display-only
// status once. Nothing is played or marked heard. s.mu is held on entry and
// released before return.
func (s *Session) finishBudgetSynthesisRefusalLocked(in *CommittedTurn, citedRec *VisibleAnswerRecord, direct DirectOutcome, skipRecord bool, cause error) error {
	s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "turn_budget_synthesis_refused")
	s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, BudgetSpeechRefusedText, DirectOutcomeLimitation, visibleAnswerKindForOutcome(DirectOutcomeLimitation), true)
	s.emitAssistantAnswerSourceLocked(in.UtteranceID, in.RequestID, citedRec)
	s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
	s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return &ProviderStageError{Stage: ErrorStageSpeechSynthesis, Err: cause, Handled: true}
}
