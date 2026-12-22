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
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

// Safe deterministic captions emitted by Session.guardedSend when pre-send
// grounding blocks or clarifies a proposed speech send. None of these strings
// ever includes a model-only recipient guess or transcript text.
const (
	AskRecipientText        = "Who should I ask?"
	AskBodyText             = "What should the message say?"
	NoticeNothingSentText   = "I didn't catch that. Nothing sent."
	LegacyDraftGuidanceText = "Needs confirmation. Nothing sent. Reload the page to update Voice."
)

// maxWithdrawnTurns bounds the per-session withdrawn-turn set retained for
// same-turn cancel / withdrawal checks (ptone/scion#12459 hook).
const maxWithdrawnTurns = 256

// DraftRef identifies a consumed draft revision for OriginDraftConfirmed sends.
type DraftRef struct {
	DraftID  string
	Revision int
}

// DraftProposal is the server-authoritative draft payload handed to DraftSink
// when Session.guardedSend produces a ground.VerdictDraft for a grounded speech
// turn. Transcript text is never included; Body is strictly the exact byte
// slice returned by ground.Verdict.DraftBody.
type DraftProposal struct {
	SessionID   string
	TurnKey     EvidenceTurnKey
	RequestID   string
	UtteranceID string
	ActionID    string
	Target      ResolvedTarget
	Body        string
	Reason      ground.Reason
	CreatedAt   time.Time
}

// DraftSink is the narrow seam implemented by slice G3b (draft store + wire
// protocol) to receive grounded Draft verdicts from Session.guardedSend.
// Under draft-confirm-only (vm-pg design amendment 1), speech verdicts never
// auto-dispatch and always route through DraftSink (or emit safe no-send
// guidance when DraftSink is nil).
type DraftSink interface {
	CreateDraft(ctx context.Context, proposal DraftProposal) (draftID string, err error)
}

// SendInput describes a proposed message send routed through the single choke
// point Session.guardedSend (origins: speech, ui_gesture, draft_confirmed).
type SendInput struct {
	Origin ground.Origin

	// TurnEpoch pins the session epoch expected for this send. When zero on
	// non-speech origins, the session's current epoch is used.
	TurnEpoch uint64
	// TurnID, when non-zero, requires the committed turn to remain current
	// (checked via isTurnCurrentLocked) immediately before dispatch.
	TurnID uint64
	// TurnKey correlates the send with per-turn evidence and withdrawal hooks.
	TurnKey EvidenceTurnKey

	// RequestID is the server-assigned stable request identifier (required).
	RequestID string
	// UtteranceID correlates speech-origin captions and receipts.
	UtteranceID string
	// ActionID is an optional client-supplied action identifier echoed on
	// tool.result so concurrent actions settle strictly on their own IDs (D3).
	ActionID string

	// Call carries the proposed target/project hints and message body.
	Call ground.ProposedCall

	// PinnedAgentID and PinnedFingerprint, when PinnedAgentID is non-empty,
	// verify a previously pinned destination rather than re-resolving by hints.
	// Fail closed: PinnedAgentID with an empty PinnedFingerprint is rejected.
	PinnedAgentID     string
	PinnedFingerprint string

	// DraftRef identifies the consumed draft revision for OriginDraftConfirmed.
	DraftRef *DraftRef

	// Evidence is the sealed per-turn input evidence (speech origin only).
	Evidence *SealedEvidence

	// DeliberateCommit indicates an explicit user commit (PTT/Finish/Stop) so
	// no-intent speech turns emit NoticeNothingSent rather than Quiet.
	DeliberateCommit bool

	// ExecGate, when non-nil, is invoked immediately before dispatch.
	ExecGate func(context.Context) error
}

// SendOutcomeKind classifies the result of Session.guardedSend.
type SendOutcomeKind string

const (
	SendOutcomeDispatched        SendOutcomeKind = "dispatched"
	SendOutcomeDrafted           SendOutcomeKind = "drafted"
	SendOutcomeClarifyRecipient  SendOutcomeKind = "clarify_recipient"
	SendOutcomeClarifyBody       SendOutcomeKind = "clarify_body"
	SendOutcomeQuiet             SendOutcomeKind = "quiet"
	SendOutcomeNoticeNothingSent SendOutcomeKind = "notice_nothing_sent"
	SendOutcomeBlocked           SendOutcomeKind = "blocked"
)

// SendOutcome reports the authoritative outcome of Session.guardedSend.
type SendOutcome struct {
	Kind        SendOutcomeKind
	RequestID   string
	ActionID    string
	Verdict     ground.Verdict
	Receipt     *DispatchReceipt
	ToolResult  *ToolResultMessage
	Draft       *DraftProposal
	DraftID     string
	ClarifyText string
	Withdrawn   bool
	Stale       bool
}

// WithdrawTurn marks key as withdrawn so any in-flight guardedSend for that
// turn aborts before marking/dispatching. This is the stub hook consumed by
// same-turn cancel (ptone/scion#12459) once that slice lands.
func (s *Session) WithdrawTurn(key EvidenceTurnKey) {
	if key == (EvidenceTurnKey{}) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.withdrawnTurns == nil {
		s.withdrawnTurns = make(map[EvidenceTurnKey]struct{})
	}
	if _, exists := s.withdrawnTurns[key]; exists {
		return
	}
	if len(s.withdrawnOrder) >= maxWithdrawnTurns {
		oldest := s.withdrawnOrder[0]
		s.withdrawnOrder = s.withdrawnOrder[1:]
		delete(s.withdrawnTurns, oldest)
	}
	s.withdrawnTurns[key] = struct{}{}
	s.withdrawnOrder = append(s.withdrawnOrder, key)
}

func (s *Session) isTurnWithdrawnLocked(key EvidenceTurnKey) bool {
	if key == (EvidenceTurnKey{}) || len(s.withdrawnTurns) == 0 {
		return false
	}
	_, ok := s.withdrawnTurns[key]
	return ok
}

// GuardedSend is the exported entry point for non-speech Hub callers (recall
// S6 ui_gesture actions and G3b draft_confirmed actions). It delegates directly
// to the single internal choke point Session.guardedSend.
func (s *Session) GuardedSend(ctx context.Context, in SendInput) (SendOutcome, error) {
	return s.guardedSend(ctx, in)
}

// guardedSend is the sole production code path in Scion permitted to invoke
// Dispatcher.Dispatch (enforced by AST test TestGuardedSend_SoleDispatchCallSite).
//
// Sequence:
//  1. Current & not withdrawn (epoch, connection, isTurnCurrentLocked, withdrawnTurns).
//  2. Evidence sealed (speech origin only; adapted from canonical voiceproto.SealedEvidence).
//  3. Read-only target resolution via Dispatcher.ResolveTarget (s.mu released).
//  4. Pure grounding verdict via ground.Decide (draft-confirm-only: speech never auto-sends).
//  5. Re-check current & not withdrawn immediately before CAS request mark + auth mint.
//  6. Dispatch via Dispatcher.Dispatch (s.mu released), emit authoritative tool.result
//     with request_id and action_id echo.
func (s *Session) guardedSend(ctx context.Context, in SendInput) (SendOutcome, error) {
	s.mu.Lock()
	if strings.TrimSpace(in.RequestID) == "" {
		err := fmt.Errorf("%w: send missing request_id", ErrInvalidProviderResponse)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStagePlanning, "voice provider returned an invalid tool request", true, "")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, ActionID: in.ActionID}, &ProviderStageError{Stage: ErrorStagePlanning, Err: err}
	}
	if !isValidGroundOrigin(in.Origin) {
		s.mu.Unlock()
		return SendOutcome{
			Kind:      SendOutcomeQuiet,
			RequestID: in.RequestID,
			ActionID:  in.ActionID,
			Verdict:   ground.Verdict{Kind: ground.VerdictQuiet, Reason: ground.ReasonUnknownOrigin},
		}, nil
	}
	if s.dispatcher == nil {
		err := fmt.Errorf("%w: voice dispatcher is not configured", ErrProviderUnavailable)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "voice dispatcher is not configured", true, in.RequestID)
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID}, &ProviderStageError{Stage: ErrorStageDispatch, Err: err}
	}

	turnEpoch := in.TurnEpoch
	if turnEpoch == 0 {
		turnEpoch = s.epoch
	}
	if !s.connected || !s.reconciled || s.epoch == 0 || s.epoch != turnEpoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_guarded_send")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Stale: true}, nil
	}
	if in.TurnID != 0 && !s.isTurnCurrentLocked(turnEpoch, in.TurnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_guarded_send_turn")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Stale: true}, nil
	}
	if s.isTurnWithdrawnLocked(in.TurnKey) {
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", string(ground.ReasonWithdrawn))
		s.mu.Unlock()
		return SendOutcome{
			Kind:      SendOutcomeBlocked,
			RequestID: in.RequestID,
			ActionID:  in.ActionID,
			Verdict:   ground.Verdict{Kind: ground.VerdictQuiet, Reason: ground.ReasonWithdrawn},
			Withdrawn: true,
		}, nil
	}

	// Fail closed on pinned dispatch with an empty fingerprint (amendment 1).
	if strings.TrimSpace(in.PinnedAgentID) != "" && strings.TrimSpace(in.PinnedFingerprint) == "" {
		toolMsg, emitErr := s.emitGateToolResultLocked(in.RequestID, in.UtteranceID, in.ActionID, ToolOutcomeDenied, nil, "pinned destination missing fingerprint")
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		if emitErr != nil {
			return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID}, emitErr
		}
		return SendOutcome{
			Kind:       SendOutcomeBlocked,
			RequestID:  in.RequestID,
			ActionID:   in.ActionID,
			Verdict:    ground.Verdict{Kind: ground.VerdictAskRecipient, Reason: ground.ReasonRecipientDenied},
			ToolResult: &toolMsg,
		}, nil
	}

	dispatcher := s.dispatcher
	enforce := s.enforcePreSendGround
	draftSink := s.draftSink
	dir := slices.Clone(s.directory)
	s.mu.Unlock()

	// Prepare dispatch parameters; populated either by the staged non-enforcing
	// speech path (O2 staging while G3b + web composer land) or by the full
	// grounded path for non-speech origins.
	var (
		authKind          DispatchAuthorityKind
		pinnedAgentID     string
		pinnedFingerprint string
		verdict           ground.Verdict
	)

	if in.Origin == ground.OriginSpeech && !enforce {
		// Staged O2 non-enforcing path: production wiring in G3a keeps
		// EnforcePreSendGround=false until G3b (draft wire/store) and G6 (web
		// draft card + blank composer) land. Still routes through guardedSend
		// so withdrawal, epoch fencing, CAS, Authorization, and ActionID echo
		// are always active.
		authKind = AuthoritySpeech
		verdict = ground.Verdict{Kind: ground.VerdictSend, Reason: ground.ReasonGrounded}
	} else {
		// Full grounded path: always active for ui_gesture / draft_confirmed,
		// and active for speech whenever EnforcePreSendGround is true.
		var groundEv *ground.SealedEvidence
		skipResolve := false
		if in.Origin == ground.OriginSpeech {
			groundEv = toGroundSealedEvidence(in.Evidence)
			// When evidence is already missing, unavailable, canceled,
			// conflicting, or partial-only, ground.Decide fails closed without
			// consulting Resolved; skip ResolveTarget to avoid unnecessary
			// directory lookups on silence/noise turns.
			if groundEv == nil || groundEv.Canceled || groundEv.Conflicting || !groundEv.Final {
				skipResolve = true
			}
		}

		var res ResolveTargetResult
		if !skipResolve {
			var resolveErr error
			res, resolveErr = dispatcher.ResolveTarget(ctx, ResolveTargetRequest{
				TargetHint:        in.Call.TargetHint,
				ProjectHint:       in.Call.ProjectHint,
				PinnedAgentID:     in.PinnedAgentID,
				PinnedFingerprint: in.PinnedFingerprint,
			})
			if resolveErr != nil {
				s.mu.Lock()
				s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to resolve voice target", true, in.RequestID)
				s.mu.Unlock()
				return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID}, &ProviderStageError{Stage: ErrorStageDispatch, Err: resolveErr}
			}
		}

		verdict = ground.Decide(ground.Input{
			Evidence:         groundEv,
			Call:             in.Call,
			Resolved:         toGroundResolvedTarget(res, in.Origin),
			Directory:        toGroundDirectory(dir),
			Origin:           in.Origin,
			DeliberateCommit: in.DeliberateCommit,
		})

		// Binding design amendment 1 (DRAFT-CONFIRM ONLY): speech verdicts
		// never auto-dispatch when enforcement is enabled.
		if in.Origin == ground.OriginSpeech && verdict.Kind == ground.VerdictSend {
			verdict.Kind = ground.VerdictDraft
		}

		switch verdict.Kind {
		case ground.VerdictSend:
			// Only reachable for OriginUIGesture and OriginDraftConfirmed.
			if res.Target == nil || strings.TrimSpace(res.Target.AgentID) == "" || strings.TrimSpace(res.Target.Fingerprint) == "" {
				s.mu.Lock()
				toolMsg, emitErr := s.emitGateToolResultLocked(in.RequestID, in.UtteranceID, in.ActionID, ToolOutcomeDenied, nil, "no accessible agent matched request")
				notify := s.onOutboundReady
				s.mu.Unlock()
				if notify != nil {
					notify()
				}
				if emitErr != nil {
					return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID}, emitErr
				}
				return SendOutcome{
					Kind:       SendOutcomeBlocked,
					RequestID:  in.RequestID,
					ActionID:   in.ActionID,
					Verdict:    ground.Verdict{Kind: ground.VerdictAskRecipient, Reason: ground.ReasonRecipientDenied},
					ToolResult: &toolMsg,
				}, nil
			}
			pinnedAgentID = res.Target.AgentID
			pinnedFingerprint = res.Target.Fingerprint
			switch in.Origin {
			case ground.OriginUIGesture:
				authKind = AuthorityUIGesture
			case ground.OriginDraftConfirmed:
				authKind = AuthorityDraftConfirmed
			default:
				return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, nil
			}

		case ground.VerdictDraft:
			return s.handleDraftVerdict(ctx, in, turnEpoch, res, verdict, draftSink)

		case ground.VerdictAskRecipient:
			return s.handleAskRecipientVerdict(in, turnEpoch, res, verdict)

		case ground.VerdictAskBody:
			return s.handleSafeCaptionVerdict(in, turnEpoch, verdict, SendOutcomeClarifyBody, AskBodyText)

		case ground.VerdictNoticeNothingSent:
			return s.handleSafeCaptionVerdict(in, turnEpoch, verdict, SendOutcomeNoticeNothingSent, NoticeNothingSentText)

		default:
			// VerdictQuiet (and any unrecognized verdict): fail closed quietly
			// with zero dispatch, zero draft, and zero recipient names emitted.
			s.mu.Lock()
			if s.connected && s.reconciled && s.epoch == turnEpoch {
				s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", string(verdict.Reason))
			}
			s.mu.Unlock()
			return SendOutcome{
				Kind:      SendOutcomeQuiet,
				RequestID: in.RequestID,
				ActionID:  in.ActionID,
				Verdict:   verdict,
			}, nil
		}
	}

	// Pre-dispatch ExecGate (if supplied by RunCommittedTurn).
	if in.ExecGate != nil {
		if gerr := in.ExecGate(ctx); gerr != nil {
			return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, gerr
		}
	}

	// Step 5: Re-check currentness & withdrawal immediately before CAS state
	// mark and DispatchAuthorization minting (designer D3).
	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_pre_dispatch")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}
	if in.TurnID != 0 && !s.isTurnCurrentLocked(turnEpoch, in.TurnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_pre_dispatch_turn")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}
	if s.isTurnWithdrawnLocked(in.TurnKey) {
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", string(ground.ReasonWithdrawn))
		s.mu.Unlock()
		return SendOutcome{
			Kind:      SendOutcomeBlocked,
			RequestID: in.RequestID,
			ActionID:  in.ActionID,
			Verdict:   ground.Verdict{Kind: ground.VerdictQuiet, Reason: ground.ReasonWithdrawn},
			Withdrawn: true,
		}, nil
	}
	if s.sendingRequests == nil {
		s.sendingRequests = make(map[string]struct{})
	}
	if _, inFlight := s.sendingRequests[in.RequestID]; inFlight {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "duplicate_in_flight_request")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, nil
	}
	s.sendingRequests[in.RequestID] = struct{}{}
	auth, authErr := s.mintDispatchAuthorization(authKind, in.RequestID, pinnedAgentID)
	if authErr != nil {
		delete(s.sendingRequests, in.RequestID)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to authorize voice dispatch", true, in.RequestID)
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, &ProviderStageError{Stage: ErrorStageDispatch, Err: authErr}
	}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.sendingRequests, in.RequestID)
		s.mu.Unlock()
	}()

	// Step 6: Single production Dispatcher.Dispatch call site (s.mu released).
	rec, dispatchErr := dispatcher.Dispatch(ctx, DispatchRequest{
		RequestID:         in.RequestID,
		TargetHint:        in.Call.TargetHint,
		ProjectHint:       in.Call.ProjectHint,
		Body:              in.Call.Body,
		PinnedAgentID:     pinnedAgentID,
		PinnedFingerprint: pinnedFingerprint,
		Authorization:     auth,
	})
	if dispatchErr != nil {
		// When delivery status cannot be confirmed, emit a structured unknown
		// outcome keyed by the stable request_id without blind retry.
		rec = DispatchReceipt{
			RequestID: in.RequestID,
			Outcome:   ToolOutcomeUnknown,
			Recipient: in.Call.TargetHint,
			Project:   in.Call.ProjectHint,
			Reason:    "delivery status unknown; pending hub reconciliation",
		}
	} else if rec.RequestID == "" {
		rec.RequestID = in.RequestID
	}

	s.mu.Lock()
	// A late committed send stays reconcilable even if its audio turn was
	// cancelled; emit authoritative tool.result if still connected on the
	// same epoch.
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, rec.MessageID, "", "stale_dispatch_result")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeDispatched, RequestID: rec.RequestID, ActionID: in.ActionID, Verdict: verdict, Receipt: &rec, Stale: true}, nil
	}

	toolMsg := ToolResultMessage{
		V:           ProtocolVersion,
		Type:        TypeToolResult,
		Epoch:       s.epoch,
		RequestID:   rec.RequestID,
		UtteranceID: in.UtteranceID,
		ActionID:    in.ActionID,
		Outcome:     rec.Outcome,
		MessageID:   rec.MessageID,
		Recipient:   rec.Recipient,
		Project:     rec.Project,
		Candidates:  rec.Candidates,
		Reason:      rec.Reason,
	}
	if err := toolMsg.Validate(); err != nil {
		wrapped := fmt.Errorf("%w: invalid dispatcher receipt: %w", ErrInvalidProviderResponse, err)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "voice dispatcher returned an invalid receipt", true, in.RequestID)
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, &ProviderStageError{Stage: ErrorStageDispatch, Err: wrapped}
	}

	// Emit authoritative Hub tool.result BEFORE any spoken confirmation or caption.
	if err := s.emitMessageLocked(toolMsg); err != nil {
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to emit tool receipt", true, in.RequestID)
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, &ProviderStageError{Stage: ErrorStageDispatch, Err: err}
	}
	s.recordTimelineLocked(TimelineToolResult, s.generation, rec.MessageID, "", string(rec.Outcome))
	s.noteSentRequestLocked(rec, in.Call.Body)
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}

	return SendOutcome{
		Kind:       SendOutcomeDispatched,
		RequestID:  rec.RequestID,
		ActionID:   in.ActionID,
		Verdict:    verdict,
		Receipt:    &rec,
		ToolResult: &toolMsg,
	}, nil
}

func (s *Session) handleDraftVerdict(
	ctx context.Context,
	in SendInput,
	turnEpoch uint64,
	res ResolveTargetResult,
	verdict ground.Verdict,
	draftSink DraftSink,
) (SendOutcome, error) {
	// Draft requires a grounded, resolved target and a non-empty exact body.
	if res.Target == nil || strings.TrimSpace(res.Target.AgentID) == "" {
		return s.handleSafeCaptionVerdict(in, turnEpoch, ground.Verdict{Kind: ground.VerdictAskRecipient, Reason: ground.ReasonRecipientNotGrounded}, SendOutcomeClarifyRecipient, AskRecipientText)
	}
	if strings.TrimSpace(verdict.DraftBody) == "" {
		return s.handleSafeCaptionVerdict(in, turnEpoch, ground.Verdict{Kind: ground.VerdictAskBody, Reason: ground.ReasonEmptyBody}, SendOutcomeClarifyBody, AskBodyText)
	}

	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_draft")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}
	if in.TurnID != 0 && !s.isTurnCurrentLocked(turnEpoch, in.TurnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_draft_turn")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}
	if s.isTurnWithdrawnLocked(in.TurnKey) {
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", string(ground.ReasonWithdrawn))
		s.mu.Unlock()
		return SendOutcome{
			Kind:      SendOutcomeBlocked,
			RequestID: in.RequestID,
			ActionID:  in.ActionID,
			Verdict:   ground.Verdict{Kind: ground.VerdictQuiet, Reason: ground.ReasonWithdrawn},
			Withdrawn: true,
		}, nil
	}

	if draftSink == nil {
		// Older browser (no draft capability) or pre-G3b wiring: zero dispatch,
		// safe no-send caption using existing v1 message types (design §4.7).
		s.emitSafeCaptionLocked(in.RequestID, in.UtteranceID, LegacyDraftGuidanceText, "draft_unsupported_client")
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return SendOutcome{
			Kind:        SendOutcomeDrafted,
			RequestID:   in.RequestID,
			ActionID:    in.ActionID,
			Verdict:     verdict,
			ClarifyText: LegacyDraftGuidanceText,
		}, nil
	}

	proposal := DraftProposal{
		SessionID:   s.sessionID,
		TurnKey:     in.TurnKey,
		RequestID:   in.RequestID,
		UtteranceID: in.UtteranceID,
		ActionID:    in.ActionID,
		Target:      *res.Target,
		Body:        verdict.DraftBody,
		Reason:      verdict.Reason,
		CreatedAt:   s.clock(),
	}
	s.mu.Unlock()

	draftID, err := draftSink.CreateDraft(ctx, proposal)
	if err != nil {
		s.mu.Lock()
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to create voice draft", true, in.RequestID)
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, &ProviderStageError{Stage: ErrorStageDispatch, Err: err}
	}

	s.mu.Lock()
	if s.connected && s.reconciled && s.epoch == turnEpoch {
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "draft_created")
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}

	return SendOutcome{
		Kind:      SendOutcomeDrafted,
		RequestID: in.RequestID,
		ActionID:  in.ActionID,
		Verdict:   verdict,
		Draft:     &proposal,
		DraftID:   draftID,
	}, nil
}

func (s *Session) handleAskRecipientVerdict(
	in SendInput,
	turnEpoch uint64,
	res ResolveTargetResult,
	verdict ground.Verdict,
) (SendOutcome, error) {
	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_ask_recipient")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}

	// Gate-level ambiguous / denied reuse the existing tool.result shape with
	// zero dispatch (design §1.3). Recipient is kept empty so no model-only
	// target name is ever leaked.
	if verdict.Reason == ground.ReasonRecipientAmbiguous && len(verdict.Candidates) >= 2 {
		cands := fromGroundCandidates(verdict.Candidates)
		reason := res.Reason
		if reason == "" {
			reason = "multiple accessible agents matched request"
		}
		toolMsg, emitErr := s.emitGateToolResultLocked(in.RequestID, in.UtteranceID, in.ActionID, ToolOutcomeAmbiguous, cands, reason)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		if emitErr != nil {
			return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, emitErr
		}
		return SendOutcome{
			Kind:       SendOutcomeClarifyRecipient,
			RequestID:  in.RequestID,
			ActionID:   in.ActionID,
			Verdict:    verdict,
			ToolResult: &toolMsg,
		}, nil
	}

	if verdict.Reason == ground.ReasonRecipientDenied {
		toolMsg, emitErr := s.emitGateToolResultLocked(in.RequestID, in.UtteranceID, in.ActionID, ToolOutcomeDenied, nil, "no accessible agent matched request")
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		if emitErr != nil {
			return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, emitErr
		}
		return SendOutcome{
			Kind:       SendOutcomeClarifyRecipient,
			RequestID:  in.RequestID,
			ActionID:   in.ActionID,
			Verdict:    verdict,
			ToolResult: &toolMsg,
		}, nil
	}

	s.emitSafeCaptionLocked(in.RequestID, in.UtteranceID, AskRecipientText, string(verdict.Reason))
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return SendOutcome{
		Kind:        SendOutcomeClarifyRecipient,
		RequestID:   in.RequestID,
		ActionID:    in.ActionID,
		Verdict:     verdict,
		ClarifyText: AskRecipientText,
	}, nil
}

func (s *Session) handleSafeCaptionVerdict(
	in SendInput,
	turnEpoch uint64,
	verdict ground.Verdict,
	kind SendOutcomeKind,
	caption string,
) (SendOutcome, error) {
	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_safe_caption")
		s.mu.Unlock()
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}
	s.emitSafeCaptionLocked(in.RequestID, in.UtteranceID, caption, string(verdict.Reason))
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return SendOutcome{
		Kind:        kind,
		RequestID:   in.RequestID,
		ActionID:    in.ActionID,
		Verdict:     verdict,
		ClarifyText: caption,
	}, nil
}

func (s *Session) emitSafeCaptionLocked(requestID, utteranceID, text, detail string) {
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
	if s.feedCorrelation {
		captionMsg.RequestID = requestID
		captionMsg.UtteranceID = utteranceID
	}
	_ = s.emitMessageLocked(captionMsg)
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", detail)
}

func (s *Session) emitGateToolResultLocked(
	requestID, utteranceID, actionID string,
	outcome ToolOutcome,
	candidates []RecipientCandidate,
	reason string,
) (ToolResultMessage, error) {
	toolMsg := ToolResultMessage{
		V:           ProtocolVersion,
		Type:        TypeToolResult,
		Epoch:       s.epoch,
		RequestID:   requestID,
		UtteranceID: utteranceID,
		ActionID:    actionID,
		Outcome:     outcome,
		Candidates:  candidates,
		Reason:      reason,
	}
	if err := toolMsg.Validate(); err != nil {
		wrapped := fmt.Errorf("%w: invalid gate tool.result: %w", ErrInvalidProviderResponse, err)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to emit tool receipt", true, requestID)
		return ToolResultMessage{}, &ProviderStageError{Stage: ErrorStageDispatch, Err: wrapped}
	}
	if err := s.emitMessageLocked(toolMsg); err != nil {
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to emit tool receipt", true, requestID)
		return ToolResultMessage{}, &ProviderStageError{Stage: ErrorStageDispatch, Err: err}
	}
	s.recordTimelineLocked(TimelineToolResult, s.generation, "", "", string(outcome))
	return toolMsg, nil
}

func isValidGroundOrigin(o ground.Origin) bool {
	switch o {
	case ground.OriginSpeech, ground.OriginUIGesture, ground.OriginDraftConfirmed:
		return true
	default:
		return false
	}
}

// toGroundSealedEvidence adapts the canonical runtime voiceproto.SealedEvidence
// into ground.SealedEvidence at the guardedSend boundary.
//
// Canonical choice (ptone/scion#12555 G3a): voiceproto.EvidenceBucket /
// voiceproto.SealedEvidence is the single runtime evidence collector because
// provider adapters (OpenAI/Gemini) and the O4 harness require item binding,
// incremental-chunk accumulation, Unavailable window tracking, EmptyFinal drop
// accounting, and ProposalToFinalWait measurement. This boundary adapter
// translates the sealed runtime snapshot into the pure ground.SealedEvidence
// input without mutating G1 or ev packages, guaranteeing:
//   - nil or Unavailable -> nil (fails closed as ReasonMissingEvidence).
//   - Canceled / Conflicting -> empty Text, Final=false.
//   - Partial-only (!Final with non-empty Text) -> PartialOnly=true, Final=false,
//     Text="" (partial text is never promoted or exposed to the matcher).
func toGroundSealedEvidence(ev *SealedEvidence) *ground.SealedEvidence {
	if ev == nil || ev.Unavailable {
		return nil
	}
	out := &ground.SealedEvidence{
		TurnKey: ground.TurnKey{
			Epoch:       ev.TurnKey.Epoch,
			UtteranceID: ev.TurnKey.UtteranceID,
			StreamID:    ev.TurnKey.StreamID,
		},
		ItemID: ev.ItemID,
		Source: ground.EvidenceSource(ev.Source),
		Drops: ground.DropCounts{
			LateEvidence:     ev.Dropped.Late,
			WrongTurn:        ev.Dropped.WrongTurn,
			WrongItem:        ev.Dropped.WrongItem,
			AfterCancel:      ev.Dropped.AfterCancel,
			ConflictingFinal: ev.Dropped.Conflicting,
		},
	}
	switch {
	case ev.Canceled:
		out.Canceled = true
	case ev.Conflicting:
		out.Conflicting = true
	case ev.Final:
		out.Final = true
		out.Text = ev.Text
	case strings.TrimSpace(ev.Text) != "":
		out.PartialOnly = true
	}
	return out
}

func toGroundResolvedTarget(res ResolveTargetResult, origin ground.Origin) ground.ResolvedTarget {
	switch res.Outcome {
	case ResolveOutcomeResolved:
		if res.Target == nil {
			return ground.ResolvedTarget{Status: ground.ResolutionNone}
		}
		return ground.ResolvedTarget{
			Status:      ground.ResolutionResolved,
			AgentID:     res.Target.AgentID,
			ProjectID:   res.Target.ProjectID,
			ProjectName: res.Target.ProjectName,
			DisplayName: res.Target.DisplayName,
			Slug:        res.Target.AgentSlug,
			MatchKind:   toGroundMatchKind(res.Target.MatchKind),
			Fingerprint: res.Target.Fingerprint,
		}
	case ResolveOutcomeSubstringOnly:
		// Non-speech origins require an exact/pinned resolution; substring-only
		// fails closed. Speech origins pass MatchSubstring to ground.Decide
		// (which can at most produce VerdictDraft if grounded, never auto-send).
		if origin != ground.OriginSpeech || res.Target == nil {
			return ground.ResolvedTarget{Status: ground.ResolutionDenied}
		}
		return ground.ResolvedTarget{
			Status:      ground.ResolutionResolved,
			AgentID:     res.Target.AgentID,
			ProjectID:   res.Target.ProjectID,
			ProjectName: res.Target.ProjectName,
			DisplayName: res.Target.DisplayName,
			Slug:        res.Target.AgentSlug,
			MatchKind:   ground.MatchSubstring,
			Fingerprint: res.Target.Fingerprint,
		}
	case ResolveOutcomeAmbiguous:
		cands := make([]ground.Candidate, 0, len(res.Candidates))
		for _, c := range res.Candidates {
			cands = append(cands, ground.Candidate{
				AgentID:     c.AgentID,
				ProjectID:   c.Project,
				ProjectName: c.Project,
				DisplayName: c.DisplayName,
				Slug:        c.AgentID,
			})
		}
		return ground.ResolvedTarget{
			Status:     ground.ResolutionAmbiguous,
			Candidates: cands,
		}
	case ResolveOutcomeDenied, ResolveOutcomeStaleDestination:
		return ground.ResolvedTarget{Status: ground.ResolutionDenied}
	default:
		return ground.ResolvedTarget{Status: ground.ResolutionNone}
	}
}

func toGroundMatchKind(m MatchKind) ground.MatchKind {
	switch m {
	case MatchKindExact:
		return ground.MatchExact
	case MatchKindToken:
		return ground.MatchToken
	case MatchKindSubstring:
		return ground.MatchSubstring
	default:
		return ground.MatchNone
	}
}

func toGroundDirectory(dir []DirectoryAgent) []ground.DirectoryEntry {
	if len(dir) == 0 {
		return nil
	}
	out := make([]ground.DirectoryEntry, 0, len(dir))
	for _, a := range dir {
		out = append(out, ground.DirectoryEntry{
			AgentID:     a.AgentID,
			ProjectID:   a.Project,
			ProjectName: a.Project,
			DisplayName: a.DisplayName,
			Slug:        a.AgentID,
			Role:        a.Role,
			Allowed:     a.Allowed,
		})
	}
	return out
}

func fromGroundCandidates(cands []ground.Candidate) []RecipientCandidate {
	if len(cands) == 0 {
		return nil
	}
	out := make([]RecipientCandidate, 0, len(cands))
	for _, c := range cands {
		proj := c.ProjectName
		if proj == "" {
			proj = c.ProjectID
		}
		out = append(out, RecipientCandidate{
			AgentID:     c.AgentID,
			Project:     proj,
			DisplayName: c.DisplayName,
		})
	}
	return out
}
