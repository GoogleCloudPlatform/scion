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
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

// Per-turn, content-free diagnostics.
//
// A TurnDiagEvent carries only members of the closed enums below plus the
// session-local RequestID the Hub uses to look up the opaque turn_ref. It never
// carries audio, transcripts, prompts, message bodies, labels, identifiers
// other than that RequestID key, addresses, credentials, URLs, provider
// payloads or free-form error text. The Hub must not log RequestID.

// TurnDiagStage names the point in a turn at which an event is emitted.
type TurnDiagStage string

const (
	// TurnDiagStageProviderPlan is emitted once the provider returned its plan
	// (or failed to).
	TurnDiagStageProviderPlan TurnDiagStage = "provider_plan"
	// TurnDiagStageGrounding is emitted once pre-send grounding judged a
	// proposed send.
	TurnDiagStageGrounding TurnDiagStage = "grounding_verdict"
	// TurnDiagStageDispatch is emitted at most once per turn, only for turns
	// that attempted a dispatch.
	TurnDiagStageDispatch TurnDiagStage = "dispatch_outcome"
	// TurnDiagStageComplete is emitted exactly once per turn when it ends.
	TurnDiagStageComplete TurnDiagStage = "turn_complete"
)

// TurnDiagProvider is the bounded provider selected for the turn.
type TurnDiagProvider string

const (
	TurnDiagProviderOpenAI  TurnDiagProvider = "openai"
	TurnDiagProviderGemini  TurnDiagProvider = "gemini"
	TurnDiagProviderUnknown TurnDiagProvider = "unknown"
)

// SanitizeTurnDiagProvider maps any other value to "unknown".
func SanitizeTurnDiagProvider(p string) TurnDiagProvider {
	switch TurnDiagProvider(p) {
	case TurnDiagProviderOpenAI, TurnDiagProviderGemini:
		return TurnDiagProvider(p)
	}
	return TurnDiagProviderUnknown
}

// TurnOp is a bounded operation category. It is used for both the operation
// the provider proposed and the operation the Hub actually executed.
type TurnOp string

const (
	TurnOpNone          TurnOp = "none"
	TurnOpSend          TurnOp = "send"
	TurnOpDraft         TurnOp = "draft"
	TurnOpClarify       TurnOp = "clarify"
	TurnOpRead          TurnOp = "read"
	TurnOpPendingReply  TurnOp = "pending_reply"
	TurnOpHelp          TurnOp = "help"
	TurnOpMemoryPropose TurnOp = "memory_propose"
	TurnOpMemoryList    TurnOp = "memory_list"
	TurnOpSpokenPlay    TurnOp = "spoken_play"
	TurnOpDirectAnswer  TurnOp = "direct_answer"
)

// TurnInputCategory classifies the verified input of a turn without text.
type TurnInputCategory string

const (
	// TurnInputAbsent: no verified transcript exists (for example audio-only
	// with no transcription, or unavailable evidence).
	TurnInputAbsent TurnInputCategory = "absent"
	// TurnInputSendShaped: a verified transcript reads as an active send request.
	TurnInputSendShaped TurnInputCategory = "send_shaped"
	// TurnInputNeutral: a verified transcript that is not send-shaped.
	TurnInputNeutral TurnInputCategory = "neutral"
)

// GroundCheck is the bounded verdict of one grounding dimension.
type GroundCheck string

const (
	GroundCheckPass         GroundCheck = "pass"
	GroundCheckFail         GroundCheck = "fail"
	GroundCheckUnverified   GroundCheck = "unverified"
	GroundCheckNotEvaluated GroundCheck = "not_evaluated"
)

// GroundDenial is the bounded category of the grounding dimension that refused.
type GroundDenial string

const (
	GroundDenialNone      GroundDenial = "none"
	GroundDenialEvidence  GroundDenial = "evidence"
	GroundDenialIntent    GroundDenial = "intent"
	GroundDenialRecipient GroundDenial = "recipient"
	GroundDenialBody      GroundDenial = "body"
	GroundDenialOrigin    GroundDenial = "origin"
	GroundDenialUnknown   GroundDenial = "unknown"
)

// GroundingCategories is the content-free projection of a ground.Verdict.
type GroundingCategories struct {
	Intent    GroundCheck
	Recipient GroundCheck
	Body      GroundCheck
	Evidence  GroundCheck
	Denial    GroundDenial
}

// NotEvaluatedGrounding is reported when pre-send grounding did not run (the
// staged non-enforcing speech path).
func NotEvaluatedGrounding() GroundingCategories {
	return GroundingCategories{
		Intent: GroundCheckNotEvaluated, Recipient: GroundCheckNotEvaluated,
		Body: GroundCheckNotEvaluated, Evidence: GroundCheckNotEvaluated,
		Denial: GroundDenialNone,
	}
}

// GroundingCategoriesFor projects a verdict onto closed per-dimension
// categories. Unrecognized reasons map to not_evaluated with denial "unknown"
// so a new ground.Reason can never leak a free-form value.
func GroundingCategoriesFor(v ground.Verdict) GroundingCategories {
	ne := GroundCheckNotEvaluated
	pass, fail, unv := GroundCheckPass, GroundCheckFail, GroundCheckUnverified
	c := GroundingCategories{Intent: ne, Recipient: ne, Body: ne, Evidence: ne, Denial: GroundDenialNone}
	switch v.Reason {
	case ground.ReasonGrounded, ground.ReasonVerbatimMatch, ground.ReasonUIGesture, ground.ReasonDraftConfirmed:
		c.Intent, c.Recipient, c.Body, c.Evidence = pass, pass, pass, pass
	case ground.ReasonSelfCorrection, ground.ReasonWordingUncertain, ground.ReasonMaterialUncertain:
		c.Intent, c.Recipient, c.Body, c.Evidence = pass, pass, unv, pass
	case ground.ReasonSubstringMatchOnly:
		c.Intent, c.Recipient, c.Body, c.Evidence = pass, unv, pass, pass
	case ground.ReasonUnknownOrigin:
		c.Evidence, c.Denial = fail, GroundDenialOrigin
	case ground.ReasonMissingEvidence, ground.ReasonConflictingEvidence, ground.ReasonCanceledEvidence:
		c.Evidence, c.Denial = fail, GroundDenialEvidence
	case ground.ReasonPartialEvidence:
		c.Evidence, c.Denial = unv, GroundDenialEvidence
	case ground.ReasonNoIntent, ground.ReasonQuotedOrExample, ground.ReasonWithdrawn:
		c.Evidence, c.Intent, c.Denial = pass, fail, GroundDenialIntent
	case ground.ReasonRecipientNotGrounded, ground.ReasonRecipientInQuote, ground.ReasonRecipientAmbiguous,
		ground.ReasonRecipientDenied, ground.ReasonRecipientMismatch:
		c.Evidence, c.Intent, c.Recipient, c.Denial = pass, pass, fail, GroundDenialRecipient
	case ground.ReasonMaterialMismatch, ground.ReasonEmptyBody, ground.ReasonInputTooLong:
		c.Evidence, c.Intent, c.Recipient, c.Body, c.Denial = pass, pass, pass, fail, GroundDenialBody
	default:
		c.Denial = GroundDenialUnknown
		return c
	}
	// A verdict that still lets the turn proceed (send or draft) is not a denial.
	if v.Kind == ground.VerdictSend || v.Kind == ground.VerdictDraft {
		c.Denial = GroundDenialNone
	}
	return c
}

// TurnDispatchOutcome is the actual dispatch outcome of a turn that attempted a
// dispatch. It is distinct from settlement reasons such as "no_send_required".
type TurnDispatchOutcome string

const (
	TurnDispatchNone    TurnDispatchOutcome = ""
	TurnDispatchSent    TurnDispatchOutcome = "sent"
	TurnDispatchDenied  TurnDispatchOutcome = "denied"
	TurnDispatchClarify TurnDispatchOutcome = "clarify"
	TurnDispatchError   TurnDispatchOutcome = "error"
)

// TurnStatus is the ordinary status of the turn, recorded separately from any
// dispatch outcome (read-only turns and unrequested arrivals have a status and
// no dispatch outcome).
type TurnStatus string

const (
	TurnStatusCompleted     TurnStatus = "completed"
	TurnStatusPlanningError TurnStatus = "planning_error"
	TurnStatusStageError    TurnStatus = "stage_error"
	TurnStatusNotExecuted   TurnStatus = "not_executed"
)

// ReceiptClass names the receipt outcome that settled a dispatch.
type ReceiptClass string

const (
	ReceiptClassNone      ReceiptClass = ""
	ReceiptClassAccepted  ReceiptClass = "accepted"
	ReceiptClassDenied    ReceiptClass = "denied"
	ReceiptClassAmbiguous ReceiptClass = "ambiguous"
	ReceiptClassUnknown   ReceiptClass = "unknown"
)

// TurnDiagEvent is one strictly content-free per-turn diagnostic event. Fields
// not yet known at a stage hold their zero value.
type TurnDiagEvent struct {
	Stage TurnDiagStage
	// RequestID is the session-local key the Hub maps to the opaque turn_ref.
	// It must never be logged.
	RequestID string

	Provider      TurnDiagProvider
	InputCategory TurnInputCategory
	ProposedOp    TurnOp
	ExecutedOp    TurnOp

	// Grounding is set on grounding_verdict and turn_complete events when
	// grounding produced a verdict.
	Grounding *GroundingCategories

	DispatchOutcome TurnDispatchOutcome
	Receipt         ReceiptClass
	Status          TurnStatus
}

// SetOnTurnDiag registers an observational callback invoked synchronously, with
// no Session lock held, for each TurnDiagEvent. The callback must be fast and
// must not block on the Session. The returned func clears the hook only if no
// newer registration superseded it.
func (s *Session) SetOnTurnDiag(fn func(TurnDiagEvent)) func() {
	s.turnDiagMu.Lock()
	s.turnDiagHookID++
	id := s.turnDiagHookID
	s.onTurnDiag = fn
	s.turnDiagMu.Unlock()
	return func() {
		s.turnDiagMu.Lock()
		if s.turnDiagHookID == id {
			s.onTurnDiag = nil
		}
		s.turnDiagMu.Unlock()
	}
}

func (s *Session) emitTurnDiag(ev TurnDiagEvent) {
	s.turnDiagMu.RLock()
	fn := s.onTurnDiag
	s.turnDiagMu.RUnlock()
	if fn != nil {
		fn(ev)
	}
}

// turnDiag accumulates one turn's diagnostics. It is used by the single serial
// runner goroutine of that turn and so needs no lock of its own.
type turnDiag struct {
	s              *Session
	ev             TurnDiagEvent
	executedSet    bool
	readInvoked    bool
	dispatchLogged bool
	mu             sync.Mutex
}

func (s *Session) newTurnDiag(requestID string) *turnDiag {
	return &turnDiag{s: s, ev: TurnDiagEvent{
		RequestID:     requestID,
		Provider:      SanitizeTurnDiagProvider(s.diagProvider),
		InputCategory: TurnInputAbsent,
		ProposedOp:    TurnOpNone,
		ExecutedOp:    TurnOpNone,
	}}
}

type turnDiagCtxKey struct{}

func withTurnDiag(ctx context.Context, d *turnDiag) context.Context {
	return context.WithValue(ctx, turnDiagCtxKey{}, d)
}

// markReadInvoked records that the turn actually called the Hub read. It is a
// no-op for contexts that carry no turn diagnostics.
func markReadInvoked(ctx context.Context) {
	if d, ok := ctx.Value(turnDiagCtxKey{}).(*turnDiag); ok && d != nil {
		d.mu.Lock()
		d.readInvoked = true
		d.mu.Unlock()
	}
}

func (d *turnDiag) emit(stage TurnDiagStage) {
	d.mu.Lock()
	ev := d.ev
	ev.Stage = stage
	if d.ev.Grounding != nil {
		g := *d.ev.Grounding
		ev.Grounding = &g
	}
	d.mu.Unlock()
	d.s.emitTurnDiag(ev)
}

// fastPath records a Hub-local fast-path operation (no provider planning).
func (d *turnDiag) fastPath(op TurnOp, input TurnInputCategory) {
	d.mu.Lock()
	d.ev.ProposedOp, d.ev.InputCategory = op, input
	d.mu.Unlock()
}

func proposedOpFor(plan ProviderPlan) TurnOp {
	switch {
	case plan.ToolCall != nil:
		return TurnOpSend
	case plan.ReadCall != nil:
		return TurnOpRead
	case plan.PendingReplyCall != nil:
		return TurnOpPendingReply
	case plan.RequestHelpCall != nil:
		return TurnOpHelp
	case plan.ProposeMemoryCall != nil:
		return TurnOpMemoryPropose
	case plan.ListMemoryCall != nil:
		return TurnOpMemoryList
	case plan.Direct != nil || plan.DirectReply != "":
		return TurnOpDirectAnswer
	}
	return TurnOpNone
}

// inputCategoryFor classifies the verified input without retaining its text.
func inputCategoryFor(transcript string, ev *SealedEvidence) TurnInputCategory {
	if ev != nil && ev.Final && !ev.Unavailable && !ev.Conflicting && !ev.Canceled && ev.Text != "" {
		if ground.HasSendShape(ev.Text) {
			return TurnInputSendShaped
		}
		return TurnInputNeutral
	}
	if transcript != "" {
		if ground.HasSendShape(transcript) {
			return TurnInputSendShaped
		}
		return TurnInputNeutral
	}
	return TurnInputAbsent
}

// planned records the provider plan result and emits provider_plan.
func (d *turnDiag) planned(plan ProviderPlan, planErr error, transcript string, ev *SealedEvidence) {
	d.mu.Lock()
	d.ev.InputCategory = inputCategoryFor(transcript, ev)
	if planErr == nil {
		d.ev.ProposedOp = proposedOpFor(plan)
	}
	d.mu.Unlock()
	d.emit(TurnDiagStageProviderPlan)
}

// sendResolved records the result of a speech-origin guarded send: the
// grounding verdict (when one was reached) and the single dispatch outcome.
func (d *turnDiag) sendResolved(out SendOutcome, sendErr error, grounded bool) {
	if out.Verdict.Kind != "" {
		g := NotEvaluatedGrounding()
		if grounded {
			g = GroundingCategoriesFor(out.Verdict)
		}
		d.mu.Lock()
		d.ev.Grounding = &g
		d.mu.Unlock()
		d.emit(TurnDiagStageGrounding)
	}

	var (
		dispatch TurnDispatchOutcome
		executed = TurnOpNone
		receipt  ReceiptClass
	)
	switch {
	case sendErr != nil:
		dispatch = TurnDispatchError
	case out.Kind == SendOutcomeDispatched && out.Receipt != nil:
		switch out.Receipt.Outcome {
		case ToolOutcomeAccepted:
			dispatch, executed, receipt = TurnDispatchSent, TurnOpSend, ReceiptClassAccepted
		case ToolOutcomeDenied:
			dispatch, receipt = TurnDispatchDenied, ReceiptClassDenied
		case ToolOutcomeAmbiguous:
			dispatch, receipt = TurnDispatchClarify, ReceiptClassAmbiguous
		default:
			dispatch, receipt = TurnDispatchError, ReceiptClassUnknown
		}
	case out.Stale:
		// Nothing happened for the user's turn: no outcome is counted.
	case out.Kind == SendOutcomeDrafted:
		// A draft awaits explicit user confirmation, so the turn asked for a
		// decision rather than sending.
		dispatch, executed = TurnDispatchClarify, TurnOpDraft
	case out.Kind == SendOutcomeClarifyRecipient, out.Kind == SendOutcomeClarifyBody:
		dispatch, executed = TurnDispatchClarify, TurnOpClarify
	default:
		// Quiet, notice-nothing-sent and blocked results refused the send.
		dispatch = TurnDispatchDenied
	}
	d.mu.Lock()
	d.ev.ExecutedOp = executed
	d.executedSet = true
	d.ev.Receipt = receipt
	d.mu.Unlock()
	d.emitDispatch(dispatch)
}

func (d *turnDiag) emitDispatch(o TurnDispatchOutcome) {
	d.mu.Lock()
	if d.dispatchLogged || o == TurnDispatchNone {
		d.mu.Unlock()
		return
	}
	d.dispatchLogged = true
	d.ev.DispatchOutcome = o
	d.mu.Unlock()
	d.emit(TurnDiagStageDispatch)
}

// finish emits turn_complete once with the turn's ordinary status.
func (d *turnDiag) finish(err error) {
	status := TurnStatusCompleted
	if err != nil {
		var pse *ProviderStageError
		switch {
		case errors.Is(err, ErrTurnNotExecuted):
			status = TurnStatusNotExecuted
		case errors.As(err, &pse) && pse.Stage == ErrorStagePlanning:
			status = TurnStatusPlanningError
		default:
			status = TurnStatusStageError
		}
	}
	d.mu.Lock()
	d.ev.Status = status
	if !d.executedSet {
		d.ev.ExecutedOp = TurnOpNone
		switch {
		case d.ev.ProposedOp == TurnOpRead:
			// executed_op reports the observed recaller invocation, independent
			// of the final answer status: a read whose answer turn failed still
			// ran. A refused read (source mismatch, read disabled) never reached
			// the recaller, so nothing was executed.
			if d.readInvoked {
				d.ev.ExecutedOp = TurnOpRead
			}
		case status == TurnStatusCompleted && d.ev.ProposedOp != TurnOpSend:
			d.ev.ExecutedOp = d.ev.ProposedOp
		}
	}
	d.mu.Unlock()
	d.emit(TurnDiagStageComplete)
}
