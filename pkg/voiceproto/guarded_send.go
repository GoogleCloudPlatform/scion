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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// ErrInvalidSendInput indicates a non-speech guarded send request is missing a
// mandatory pinned destination, fingerprint, body, or draft binding field.
var ErrInvalidSendInput = errors.New("invalid guarded send input")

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

// maxInFlightSendingRequests bounds concurrent in-flight dispatches tracked in
// Session.sendingRequests across speech, ui_gesture, and draft_confirmed callers.
const maxInFlightSendingRequests = 32

// DraftRef identifies a consumed draft revision for OriginDraftConfirmed sends.
// All fields are mandatory and validated against the session's DraftSink before
// dispatch.
type DraftRef struct {
	DraftID   string
	SessionID string
	RequestID string
	Revision  int
}

// IntentCommitter is an optional interface implemented by a Dispatcher to
// persist a pre-dispatch send-intent row for non-speech origins entering
// Session.guardedSend directly (ui_gesture, draft_confirmed) before
// ConsumeDraft/Dispatch and clean up pre-dispatch aborts (ptone/scion#12550).
type IntentCommitter interface {
	EnsureCommittedIntent(ctx context.Context, requestID, utteranceID string) error
	SettleAbortedIntent(ctx context.Context, requestID, reason string)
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
	// Spoken marks a spoken-confirmation pending request: it never emits
	// draft.update frames.
	Spoken bool
}

// ConsumedDraft is the authoritative, atomically consumed draft snapshot
// returned by DraftSink.ConsumeDraft. guardedSend dispatches ConsumedDraft.Body
// (never caller-supplied Body) and uses ConsumedDraft.RequestKey when non-empty
// so a consumed draft revision can never be replayed with a different body or
// second request ID.
type ConsumedDraft struct {
	DraftID           string
	Revision          int
	Body              string
	PinnedAgentID     string
	PinnedFingerprint string
	RequestKey        string
}

// DraftOutcome classifies the terminal post-consume settlement reported to
// DraftSink.SettleDraft after guardedSend finishes or aborts a consumed draft.
// A consumed draft always transitions to a terminal state and is never
// re-consumable.
type DraftOutcome string

const (
	DraftOutcomeAccepted            DraftOutcome = "accepted"
	DraftOutcomeDeliveryUnconfirmed DraftOutcome = "delivery_unconfirmed"
	DraftOutcomeFailed              DraftOutcome = "failed"
	DraftOutcomeAborted             DraftOutcome = "aborted"
)

// DraftSink is the narrow seam implemented by slice G3b (draft store + wire
// protocol) to receive grounded Draft verdicts from Session.guardedSend and
// atomically consume and settle confirmed drafts.
//
// Lock ordering: Session.guardedSend invokes CreateDraft, ConsumeDraft, and
// SettleDraft with s.mu released so session-scoped DraftSink implementations
// may synchronize safely.
type DraftSink interface {
	CreateDraft(ctx context.Context, proposal DraftProposal) (draftID string, err error)
	ConsumeDraft(ctx context.Context, sessionID, requestID string, ref DraftRef, pinnedAgentID, pinnedFingerprint, body string) (ConsumedDraft, error)
	SettleDraft(ctx context.Context, sessionID string, ref DraftRef, outcome DraftOutcome, receipt *DispatchReceipt, reason string)
}

// UIGestureSendRequest carries the mandatory fields for an explicit
// user-selected UI gesture send (such as recall S6 ask_update or the G3b
// user-initiated blank composer). Non-speech sends never resolve from hints.
type UIGestureSendRequest struct {
	TurnEpoch         uint64
	TurnKey           EvidenceTurnKey
	RequestID         string
	ActionID          string
	PinnedAgentID     string
	PinnedFingerprint string
	Body              string
	ExecGate          func(context.Context) error
}

// NewUIGestureSendInput validates req and returns a SendInput for
// ground.OriginUIGesture. Any missing request_id, pinned agent ID, pinned
// fingerprint, or body fails closed with ErrInvalidSendInput.
func NewUIGestureSendInput(req UIGestureSendRequest) (SendInput, error) {
	reqID := strings.TrimSpace(req.RequestID)
	pinnedID := strings.TrimSpace(req.PinnedAgentID)
	pinnedFP := strings.TrimSpace(req.PinnedFingerprint)
	if reqID == "" {
		return SendInput{}, fmt.Errorf("%w: request_id is required", ErrInvalidSendInput)
	}
	if pinnedID == "" {
		return SendInput{}, fmt.Errorf("%w: pinned_agent_id is required for ui_gesture", ErrInvalidSendInput)
	}
	if pinnedFP == "" {
		return SendInput{}, fmt.Errorf("%w: pinned_fingerprint is required for ui_gesture", ErrInvalidSendInput)
	}
	if strings.TrimSpace(req.Body) == "" {
		return SendInput{}, fmt.Errorf("%w: body is required for ui_gesture", ErrInvalidSendInput)
	}
	return SendInput{
		Origin:            ground.OriginUIGesture,
		TurnEpoch:         req.TurnEpoch,
		TurnKey:           req.TurnKey,
		RequestID:         reqID,
		ActionID:          strings.TrimSpace(req.ActionID),
		Call:              ground.ProposedCall{Body: req.Body},
		PinnedAgentID:     pinnedID,
		PinnedFingerprint: pinnedFP,
		ExecGate:          req.ExecGate,
	}, nil
}

// DraftConfirmedSendRequest carries the mandatory fields for confirming a
// previously drafted voice message (G3b draft.action send). Non-speech sends
// never resolve from hints.
type DraftConfirmedSendRequest struct {
	TurnEpoch         uint64
	TurnKey           EvidenceTurnKey
	RequestID         string
	ActionID          string
	DraftRef          DraftRef
	PinnedAgentID     string
	PinnedFingerprint string
	Body              string
	ExecGate          func(context.Context) error
}

// NewDraftConfirmedSendInput validates req and returns a SendInput for
// ground.OriginDraftConfirmed. Any missing request_id, DraftRef fields,
// pinned agent ID, pinned fingerprint, or body fails closed with
// ErrInvalidSendInput.
func NewDraftConfirmedSendInput(req DraftConfirmedSendRequest) (SendInput, error) {
	reqID := strings.TrimSpace(req.RequestID)
	pinnedID := strings.TrimSpace(req.PinnedAgentID)
	pinnedFP := strings.TrimSpace(req.PinnedFingerprint)
	draftID := strings.TrimSpace(req.DraftRef.DraftID)
	draftSession := strings.TrimSpace(req.DraftRef.SessionID)
	draftReq := strings.TrimSpace(req.DraftRef.RequestID)
	if reqID == "" {
		return SendInput{}, fmt.Errorf("%w: request_id is required", ErrInvalidSendInput)
	}
	if draftID == "" || draftSession == "" || draftReq == "" || req.DraftRef.Revision < 1 {
		return SendInput{}, fmt.Errorf("%w: valid draft_ref (draft_id, session_id, request_id, revision>=1) is required for draft_confirmed", ErrInvalidSendInput)
	}
	if draftReq != reqID {
		return SendInput{}, fmt.Errorf("%w: draft_ref.request_id must match request_id", ErrInvalidSendInput)
	}
	if pinnedID == "" {
		return SendInput{}, fmt.Errorf("%w: pinned_agent_id is required for draft_confirmed", ErrInvalidSendInput)
	}
	if pinnedFP == "" {
		return SendInput{}, fmt.Errorf("%w: pinned_fingerprint is required for draft_confirmed", ErrInvalidSendInput)
	}
	if strings.TrimSpace(req.Body) == "" {
		return SendInput{}, fmt.Errorf("%w: body is required for draft_confirmed", ErrInvalidSendInput)
	}
	ref := DraftRef{
		DraftID:   draftID,
		SessionID: draftSession,
		RequestID: draftReq,
		Revision:  req.DraftRef.Revision,
	}
	return SendInput{
		Origin:            ground.OriginDraftConfirmed,
		TurnEpoch:         req.TurnEpoch,
		TurnKey:           req.TurnKey,
		RequestID:         reqID,
		ActionID:          strings.TrimSpace(req.ActionID),
		Call:              ground.ProposedCall{Body: req.Body},
		PinnedAgentID:     pinnedID,
		PinnedFingerprint: pinnedFP,
		DraftRef:          &ref,
		ExecGate:          req.ExecGate,
	}, nil
}

// SendInput describes a proposed message send routed through the single choke
// point Session.guardedSend (origins: speech, ui_gesture, draft_confirmed).
type SendInput struct {
	Origin ground.Origin

	// SpeakSafeCaption makes the guarded send leave the user-facing line for a
	// clarify or nothing-sent verdict to the caller, which speaks it with a
	// matching caption. The verdict is still recorded content-free on the
	// timeline, and no caption is emitted here (so nothing is narrated twice).
	SpeakSafeCaption bool

	// TurnEpoch pins the session epoch expected for this send. When zero on
	// non-speech origins, the session's current epoch is used.
	TurnEpoch uint64
	// CaptureStart is when the authorized input stream behind a speech send
	// began; spoken sends are refused when it overlaps assistant audio.
	CaptureStart time.Time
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

	// ForcePreSendGround forces full #12555 pre-send grounding review
	// (draft.update requiring explicit confirmation) for this speech-origin
	// send even when SessionConfig.EnforcePreSendGround is false (used by
	// proactive update follow-up sends in ptone/scion#12549).
	ForcePreSendGround bool

	// ExecGate, when non-nil, is invoked immediately before dispatch.
	ExecGate func(context.Context) error

	// SpokenTriple, when non-nil, is the effective-mode triple bound to this
	// send; it is atomically re-read and compared immediately before
	// dispatch. A mismatch or unknown authority dispatches nothing.
	SpokenTriple *spoken.Triple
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

	// SpokenText is a Hub-authored phrase the caller speaks (a readback or a
	// truthful limitation). SpokenReadback marks it as the readback whose
	// playback feeds the confirmation fence.
	SpokenText     string
	SpokenReadback bool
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
	if s.drafts != nil && s.drafts.activeID != "" {
		if d, ok := s.drafts.drafts[s.drafts.activeID]; ok && d.TurnKey == key && d.State == DraftStateDraft {
			s.cancelActiveDraftWithdrawnLocked()
		}
	}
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

	// Fail closed on non-speech origin authority invariants: non-speech sends
	// never resolve a destination from hints. ui_gesture requires an explicit
	// pinned agent ID + fingerprint; draft_confirmed additionally requires a
	// valid DraftRef bound to this session and request plus a configured DraftSink.
	pinnedID := strings.TrimSpace(in.PinnedAgentID)
	pinnedFP := strings.TrimSpace(in.PinnedFingerprint)
	if in.Origin == ground.OriginUIGesture && s.spokenConfirm != nil {
		// Sending in Live is spoken only: no tap, button or card action may
		// dispatch, in either confirmation mode.
		s.spokenConfirm.counters.Refusals++
		return s.denyNonSpeechAndUnlockLocked(in, "ui gesture sends are not available when sending is spoken only")
	}
	if in.Origin == ground.OriginUIGesture || in.Origin == ground.OriginDraftConfirmed {
		if pinnedID == "" || pinnedFP == "" {
			return s.denyNonSpeechAndUnlockLocked(in, "pinned destination and fingerprint required")
		}
		if strings.TrimSpace(in.Call.Body) == "" {
			return s.denyNonSpeechAndUnlockLocked(in, "message body is required")
		}
		if in.Origin == ground.OriginDraftConfirmed {
			if in.DraftRef == nil ||
				strings.TrimSpace(in.DraftRef.DraftID) == "" ||
				in.DraftRef.Revision < 1 ||
				strings.TrimSpace(in.DraftRef.SessionID) != s.sessionID ||
				strings.TrimSpace(in.DraftRef.RequestID) != in.RequestID {
				return s.denyNonSpeechAndUnlockLocked(in, "invalid or unbound draft confirmation reference")
			}
			if s.draftSink == nil && !s.draftNegotiated && s.spokenConfirm == nil {
				return s.denyNonSpeechAndUnlockLocked(in, "draft confirmation unavailable on this session")
			}
		}
	} else if pinnedID != "" && pinnedFP == "" {
		// Fail closed on any pinned dispatch with an empty fingerprint.
		return s.denyNonSpeechAndUnlockLocked(in, "pinned destination missing fingerprint")
	}

	sessionID := s.sessionID
	dispatcher := s.dispatcher
	enforce := s.enforcePreSendGround || in.ForcePreSendGround
	draftSink := s.draftSink
	if draftSink == nil && (s.draftNegotiated || s.spokenConfirm != nil) {
		draftSink = &sessionDraftSink{s: s}
	}
	dir := slices.Clone(s.directory)
	s.mu.Unlock()

	// Prepare dispatch parameters; populated either by the staged non-enforcing
	// speech path (O2 staging while G3b + web composer land) or by the full
	// grounded path for non-speech origins.
	var (
		authKind          DispatchAuthorityKind
		pinnedAgentID     string
		pinnedFingerprint string
		dispatchBody      = in.Call.Body
		dispatchReqID     = in.RequestID
		verdict           ground.Verdict
		draftConsumed     bool
		draftSettled      bool
		spokenImmediate   bool
		intentCommitted   bool
		intentDispatched  bool
		committedReqID    string
	)
	intentCommitter, _ := dispatcher.(IntentCommitter)
	defer func() {
		if intentCommitted && !intentDispatched && intentCommitter != nil && committedReqID != "" {
			intentCommitter.SettleAbortedIntent(ctx, committedReqID, "guarded_send_aborted")
		}
	}()

	// settleConsumedDraft transitions a consumed draft to a terminal state once.
	// MUST be called with s.mu released.
	settleConsumedDraft := func(outcome DraftOutcome, rec *DispatchReceipt, reason string) {
		if !draftConsumed || draftSettled || draftSink == nil || in.DraftRef == nil {
			return
		}
		draftSettled = true
		draftSink.SettleDraft(ctx, sessionID, *in.DraftRef, outcome, rec, reason)
	}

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

		// For non-speech dispatch origins (draft_confirmed, ui_gesture),
		// persist the pre-dispatch send intent BEFORE ConsumeDraft so a
		// storage outage fails closed without burning an unsent draft.
		if (in.Origin == ground.OriginDraftConfirmed || in.Origin == ground.OriginUIGesture) && intentCommitter != nil {
			if err := intentCommitter.EnsureCommittedIntent(ctx, dispatchReqID, in.UtteranceID); err != nil {
				s.mu.Lock()
				errCode := ErrCodeProviderError
				errStage := ErrorStageDispatch
				if s.continuity {
					errCode = ErrCodeStorageUnavailable
					errStage = ErrorStageCommit
				}
				s.emitErrorWithStageLocked(errCode, errStage, "voice continuity storage is temporarily unavailable", true, in.RequestID)
				notify := s.onOutboundReady
				s.mu.Unlock()
				if notify != nil {
					notify()
				}
				return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID}, &ProviderStageError{Stage: errStage, Err: err}
			}
			intentCommitted = true
			committedReqID = dispatchReqID
		}

		// For draft_confirmed, atomically consume the DraftRef (single-use CAS
		// draft -> sending, bound to session, request, revision, pin, and exact
		// body) BEFORE resolving or minting DispatchAuthorization (s.mu released).
		if in.Origin == ground.OriginDraftConfirmed {
			consumeCtx := withDraftActionID(ctx, in.ActionID)
			consumed, consumeErr := draftSink.ConsumeDraft(consumeCtx, sessionID, in.RequestID, *in.DraftRef, pinnedID, pinnedFP, in.Call.Body)
			if consumeErr != nil {
				s.mu.Lock()
				if !s.connected || !s.reconciled || s.epoch != turnEpoch {
					s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_draft_consume")
					s.mu.Unlock()
					return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Stale: true}, nil
				}
				return s.denyNonSpeechAndUnlockLocked(in, "draft confirmation binding rejected")
			}
			draftConsumed = true
			// Defense-in-depth: verify the consumed draft matches the exact
			// caller ref (DraftID, Revision), body, and pin, and dispatch
			// strictly consumed.Body.
			if consumed.DraftID != in.DraftRef.DraftID ||
				consumed.Revision != in.DraftRef.Revision ||
				strings.TrimSpace(consumed.Body) == "" ||
				consumed.Body != in.Call.Body ||
				consumed.PinnedAgentID != pinnedID ||
				consumed.PinnedFingerprint != pinnedFP {
				settleConsumedDraft(DraftOutcomeAborted, nil, "consumed_draft_binding_mismatch")
				s.mu.Lock()
				if !s.connected || !s.reconciled || s.epoch != turnEpoch {
					s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_draft_binding")
					s.mu.Unlock()
					return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Stale: true}, nil
				}
				return s.denyNonSpeechAndUnlockLocked(in, "draft confirmation binding mismatch")
			}
			dispatchBody = consumed.Body
			if rk := strings.TrimSpace(consumed.RequestKey); rk != "" && rk != dispatchReqID {
				if intentCommitter != nil {
					if intentCommitted && committedReqID != "" {
						intentCommitter.SettleAbortedIntent(ctx, committedReqID, "draft_request_key_replaced")
						intentCommitted = false
						committedReqID = ""
					}
					if err := intentCommitter.EnsureCommittedIntent(ctx, rk, in.UtteranceID); err != nil {
						settleConsumedDraft(DraftOutcomeFailed, nil, "continuity_storage_unavailable")
						s.mu.Lock()
						errCode := ErrCodeProviderError
						errStage := ErrorStageDispatch
						if s.continuity {
							errCode = ErrCodeStorageUnavailable
							errStage = ErrorStageCommit
						}
						s.emitErrorWithStageLocked(errCode, errStage, "voice continuity storage is temporarily unavailable", true, in.RequestID)
						notify := s.onOutboundReady
						s.mu.Unlock()
						if notify != nil {
							notify()
						}
						return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID}, &ProviderStageError{Stage: errStage, Err: err}
					}
					intentCommitted = true
					committedReqID = rk
				}
				dispatchReqID = rk
			}
		}

		var res ResolveTargetResult
		if !skipResolve {
			resolveReq := ResolveTargetRequest{
				PinnedAgentID:     pinnedID,
				PinnedFingerprint: pinnedFP,
			}
			// Non-speech origins never resolve from hints; only speech passes hints.
			if in.Origin == ground.OriginSpeech {
				resolveReq.TargetHint = in.Call.TargetHint
				resolveReq.ProjectHint = in.Call.ProjectHint
			}
			var resolveErr error
			res, resolveErr = dispatcher.ResolveTarget(ctx, resolveReq)
			if resolveErr != nil {
				settleConsumedDraft(DraftOutcomeFailed, nil, "resolve_error")
				s.mu.Lock()
				s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to resolve voice target", true, in.RequestID)
				s.mu.Unlock()
				return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID}, &ProviderStageError{Stage: ErrorStageDispatch, Err: resolveErr}
			}
		}

		verdict = ground.Decide(ground.Input{
			Evidence:         groundEv,
			Call:             ground.ProposedCall{TargetHint: in.Call.TargetHint, ProjectHint: in.Call.ProjectHint, Body: dispatchBody},
			Resolved:         toGroundResolvedTarget(res, in.Origin),
			Directory:        toGroundDirectory(dir),
			Origin:           in.Origin,
			DeliberateCommit: in.DeliberateCommit,
		})

		// A model-rewritten body is never accepted as-is. When the only
		// defect is that rewrite, fall back to the user's own grounded words
		// (re-verified in full by the grounder) instead of asking again.
		if in.Origin == ground.OriginSpeech && verdict.Kind == ground.VerdictAskBody && verdict.Reason == ground.ReasonMaterialMismatch {
			if recovered, ok := ground.PreserveOriginalWording(ground.Input{
				Evidence:         groundEv,
				Call:             ground.ProposedCall{TargetHint: in.Call.TargetHint, ProjectHint: in.Call.ProjectHint, Body: dispatchBody},
				Resolved:         toGroundResolvedTarget(res, in.Origin),
				Directory:        toGroundDirectory(dir),
				Origin:           in.Origin,
				DeliberateCommit: in.DeliberateCommit,
			}); ok {
				verdict = recovered
			}
		}

		// Binding design amendment 1 (DRAFT-CONFIRM ONLY): speech verdicts
		// never auto-dispatch when enforcement is enabled.
		if in.Origin == ground.OriginSpeech && verdict.Kind == ground.VerdictSend {
			verdict.Kind = ground.VerdictDraft
		}

		// Spoken confirmation (ptone/scion#12763): replaces the draft card and
		// composer. Gemini-style unverifiable input fails closed here.
		if in.Origin == ground.OriginSpeech && s.spokenConfirm != nil {
			act, trip, out, perr := s.spokenPrepare(ctx, in, turnEpoch, res, verdict)
			switch act {
			case spokenActDone:
				return out, perr
			case spokenActImmediate:
				// Dispatch only the user's own grounded words, never the
				// model's rewrite of them.
				dispatchBody = verdict.DraftBody
				verdict.Kind = ground.VerdictSend
				spokenImmediate = true
				immTriple := trip
				in.SpokenTriple = &immTriple
			}
		}

		// Binding design amendment 1 (Gemini blank composer): when a provider
		// model proposes a send with unbound/unavailable evidence and the
		// client negotiated the "draft" capability, offer the user-initiated
		// blank composer via a strictly content-free draft.update(state="composer")
		// signal (no model-proposed name, project, or body). Silence/noise and
		// partial-only transcripts never enter this branch.
		if in.Origin == ground.OriginSpeech && in.Evidence != nil && in.Evidence.Unavailable {
			s.mu.Lock()
			if !s.connected || !s.reconciled || s.epoch != turnEpoch {
				s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_composer_offer")
				s.mu.Unlock()
				return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
			}
			if s.draftNegotiated {
				s.emitComposerOfferLocked(in.RequestID, "evidence_unavailable")
				s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "composer_offered")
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
			s.mu.Unlock()
		}

		switch verdict.Kind {
		case ground.VerdictSend:
			// Only reachable for OriginUIGesture and OriginDraftConfirmed.
			// Defense-in-depth: resolved target must match the exact requested pin.
			if res.Target == nil ||
				strings.TrimSpace(res.Target.AgentID) == "" ||
				strings.TrimSpace(res.Target.Fingerprint) == "" ||
				(in.Origin != ground.OriginSpeech && (res.Target.AgentID != pinnedID || res.Target.Fingerprint != pinnedFP)) {
				settleConsumedDraft(DraftOutcomeFailed, nil, "pinned_target_mismatch")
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
			case ground.OriginSpeech:
				if !spokenImmediate {
					settleConsumedDraft(DraftOutcomeAborted, nil, "unexpected_origin")
					return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, nil
				}
				authKind = AuthoritySpeech
			default:
				settleConsumedDraft(DraftOutcomeAborted, nil, "unexpected_origin")
				return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, nil
			}

		case ground.VerdictDraft:
			return s.handleDraftVerdict(ctx, in, turnEpoch, res, verdict, draftSink)

		case ground.VerdictAskRecipient:
			settleConsumedDraft(DraftOutcomeFailed, nil, string(verdict.Reason))
			return s.handleAskRecipientVerdict(in, turnEpoch, res, verdict)

		case ground.VerdictAskBody:
			settleConsumedDraft(DraftOutcomeFailed, nil, string(verdict.Reason))
			return s.handleSafeCaptionVerdict(in, turnEpoch, verdict, SendOutcomeClarifyBody, AskBodyText)

		case ground.VerdictNoticeNothingSent:
			settleConsumedDraft(DraftOutcomeFailed, nil, string(verdict.Reason))
			return s.handleSafeCaptionVerdict(in, turnEpoch, verdict, SendOutcomeNoticeNothingSent, NoticeNothingSentText)

		default:
			// VerdictQuiet (and any unrecognized verdict): fail closed quietly
			// with zero dispatch, zero draft, and zero recipient names emitted.
			// If sealed evidence carried a withdrawal phrase while an active
			// draft exists, cancel that active draft (design §4.4, O12).
			settleConsumedDraft(DraftOutcomeFailed, nil, string(verdict.Reason))
			s.mu.Lock()
			var notify func()
			if s.connected && s.reconciled && s.epoch == turnEpoch {
				if verdict.Reason == ground.ReasonWithdrawn && s.cancelActiveDraftWithdrawnLocked() {
					notify = s.onOutboundReady
				}
				s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", string(verdict.Reason))
			}
			s.mu.Unlock()
			if notify != nil {
				notify()
			}
			return SendOutcome{
				Kind:      SendOutcomeQuiet,
				RequestID: in.RequestID,
				ActionID:  in.ActionID,
				Verdict:   verdict,
			}, nil
		}
	}

	// Final atomic recheck of the bound (mode, preference revision, Hub policy
	// revision) triple immediately before dispatch. A failure after a claim
	// neither dispatches nor restores the claim.
	if in.SpokenTriple != nil && s.spokenConfirm != nil {
		if err := spoken.Recheck(ctx, s.spokenConfirm.authority, s.userID, *in.SpokenTriple); err != nil {
			settleConsumedDraft(DraftOutcomeAborted, nil, "spoken_authority_changed")
			s.mu.Lock()
			s.spokenConfirm.counters.FinalCheckFailed++
			s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "spoken_authority_changed")
			s.mu.Unlock()
			return spokenRefusal(in, verdict, SpokenUnverifiedText), nil
		}
	}

	// Pre-dispatch ExecGate (if supplied by RunCommittedTurn).
	if in.ExecGate != nil {
		if gerr := in.ExecGate(ctx); gerr != nil {
			settleConsumedDraft(DraftOutcomeAborted, nil, "exec_gate_rejected")
			return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, gerr
		}
	}

	// Step 5: Re-check currentness & withdrawal immediately before CAS state
	// mark and DispatchAuthorization minting (designer D3).
	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_pre_dispatch")
		s.mu.Unlock()
		settleConsumedDraft(DraftOutcomeAborted, nil, "stale_pre_dispatch")
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}
	if in.TurnID != 0 && !s.isTurnCurrentLocked(turnEpoch, in.TurnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_pre_dispatch_turn")
		s.mu.Unlock()
		settleConsumedDraft(DraftOutcomeAborted, nil, "stale_pre_dispatch_turn")
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}
	if s.isTurnWithdrawnLocked(in.TurnKey) {
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", string(ground.ReasonWithdrawn))
		s.mu.Unlock()
		settleConsumedDraft(DraftOutcomeAborted, nil, string(ground.ReasonWithdrawn))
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
	if _, inFlight := s.sendingRequests[dispatchReqID]; inFlight {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "duplicate_in_flight_request")
		s.mu.Unlock()
		settleConsumedDraft(DraftOutcomeAborted, nil, "duplicate_in_flight_request")
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, nil
	}
	if len(s.sendingRequests) >= maxInFlightSendingRequests {
		toolMsg, emitErr := s.emitGateToolResultLocked(in.RequestID, in.UtteranceID, in.ActionID, ToolOutcomeDenied, nil, string(DraftFailureRateLimited))
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "sending_requests_cap_exceeded")
		notify := s.onOutboundReady
		s.mu.Unlock()
		settleConsumedDraft(DraftOutcomeFailed, nil, string(DraftFailureRateLimited))
		if notify != nil {
			notify()
		}
		if emitErr != nil {
			return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, emitErr
		}
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, ToolResult: &toolMsg}, nil
	}
	s.sendingRequests[dispatchReqID] = struct{}{}
	auth, authErr := s.mintDispatchAuthorization(authKind, dispatchReqID, pinnedAgentID)
	if authErr != nil {
		delete(s.sendingRequests, dispatchReqID)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to authorize voice dispatch", true, in.RequestID)
		s.mu.Unlock()
		settleConsumedDraft(DraftOutcomeAborted, nil, "auth_mint_failed")
		return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, &ProviderStageError{Stage: ErrorStageDispatch, Err: authErr}
	}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.sendingRequests, dispatchReqID)
		s.mu.Unlock()
	}()

	// Last-moment triple check, after the DispatchAuthorization is minted and
	// with nothing but the dispatch call left. The remaining window between
	// this read and the delegate message commit cannot be closed from here;
	// it is bounded to the dispatcher call itself. A failure neither dispatches
	// nor restores the claim, and the committed intent is aborted.
	if in.SpokenTriple != nil && s.spokenConfirm != nil {
		if err := spoken.Recheck(ctx, s.spokenConfirm.authority, s.userID, *in.SpokenTriple); err != nil {
			settleConsumedDraft(DraftOutcomeAborted, nil, "spoken_authority_changed")
			s.mu.Lock()
			s.spokenConfirm.counters.FinalCheckFailed++
			s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "spoken_authority_changed")
			s.mu.Unlock()
			return spokenRefusal(in, verdict, SpokenUnverifiedText), nil
		}
	}

	// Step 6: Single production Dispatcher.Dispatch call site (s.mu released).
	intentDispatched = true
	dispatchTargetHint := in.Call.TargetHint
	dispatchProjectHint := in.Call.ProjectHint
	if in.Origin != ground.OriginSpeech {
		dispatchTargetHint = ""
		dispatchProjectHint = ""
	}
	s.mu.Lock()
	if s.drafts == nil {
		s.drafts = newDraftStore(s.clock())
	}
	s.drafts.counters.Dispatches++
	if spokenImmediate && s.spokenConfirm != nil {
		s.spokenConfirm.counters.ImmediateSends++
	}
	s.mu.Unlock()

	rec, dispatchErr := dispatcher.Dispatch(ctx, DispatchRequest{
		RequestID:         dispatchReqID,
		TargetHint:        dispatchTargetHint,
		ProjectHint:       dispatchProjectHint,
		Body:              dispatchBody,
		PinnedAgentID:     pinnedAgentID,
		PinnedFingerprint: pinnedFingerprint,
		Authorization:     auth,
	})
	if dispatchErr != nil {
		// When delivery status cannot be confirmed, emit a structured unknown
		// outcome keyed by the stable request_id without blind retry or any
		// promise of automatic reconciliation (design D4).
		rec = DispatchReceipt{
			RequestID: dispatchReqID,
			Outcome:   ToolOutcomeUnknown,
			Recipient: dispatchTargetHint,
			Project:   dispatchProjectHint,
			Reason:    "delivery unconfirmed",
		}
		settleConsumedDraft(DraftOutcomeDeliveryUnconfirmed, &rec, rec.Reason)
	} else {
		if rec.RequestID == "" {
			rec.RequestID = dispatchReqID
		}
		switch rec.Outcome {
		case ToolOutcomeAccepted:
			settleConsumedDraft(DraftOutcomeAccepted, &rec, "")
		case ToolOutcomeUnknown:
			settleConsumedDraft(DraftOutcomeDeliveryUnconfirmed, &rec, rec.Reason)
		default:
			settleConsumedDraft(DraftOutcomeFailed, &rec, rec.Reason)
		}
	}

	s.mu.Lock()
	// A late committed send stays reconcilable even if its audio turn was
	// cancelled; emit authoritative tool.result if still connected on the
	// same epoch.
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		switch rec.Outcome {
		case ToolOutcomeUnknown:
			s.recordUnknownSendLocked(rec, pinnedAgentID, dispatchBody, dispatchTargetHint, dispatchProjectHint)
		case ToolOutcomeAccepted:
			s.clearUnknownSendLocked(rec.RequestID)
		}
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
	s.noteSentRequestLocked(rec, dispatchBody)
	if rec.Outcome == ToolOutcomeAccepted {
		s.noteForegroundPrimaryFocusLocked(pinnedAgentID, firstNonEmpty(dispatchTargetHint, rec.Recipient), firstNonEmpty(rec.Project, dispatchProjectHint), "")
	}
	switch rec.Outcome {
	case ToolOutcomeUnknown:
		s.recordUnknownSendLocked(rec, pinnedAgentID, dispatchBody, dispatchTargetHint, dispatchProjectHint)
	case ToolOutcomeAccepted:
		s.clearUnknownSendLocked(rec.RequestID)
	}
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

	if draftSink == nil {
		if !s.draftNegotiated {
			// Older browser (no draft capability): zero dispatch, safe no-send
			// caption using existing v1 message types (design §4.7).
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

		draftID, err := s.createSessionDraftLocked(proposal)
		if err != nil {
			s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "failed to create voice draft", true, in.RequestID)
			s.mu.Unlock()
			return SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict}, &ProviderStageError{Stage: ErrorStageDispatch, Err: err}
		}
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "draft_created")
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

	if in.SpeakSafeCaption {
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", string(verdict.Reason))
	} else {
		s.emitSafeCaptionLocked(in.RequestID, in.UtteranceID, AskRecipientText, string(verdict.Reason))
	}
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
	if in.SpeakSafeCaption {
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", string(verdict.Reason))
	} else {
		s.emitSafeCaptionLocked(in.RequestID, in.UtteranceID, caption, string(verdict.Reason))
	}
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

func (s *Session) denyNonSpeechAndUnlockLocked(in SendInput, reason string) (SendOutcome, error) {
	toolMsg, emitErr := s.emitGateToolResultLocked(in.RequestID, in.UtteranceID, in.ActionID, ToolOutcomeDenied, nil, reason)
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
