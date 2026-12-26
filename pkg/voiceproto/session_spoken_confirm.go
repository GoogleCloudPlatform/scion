// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Hub-authored spoken phrases for the spoken confirmation flow
// (ptone/scion#12763). None of them embeds model text, transcript text or a
// name the user is not authorized to see.
const (
	SpokenInstructionsText    = "Say send it or confirm send to send, or cancel or stop to cancel."
	SpokenRestrictionText     = "This Hub requires confirmation before sending."
	SpokenCancelledText       = "Okay, I didn't send it."
	SpokenNotConfirmedText    = "I didn't send that. Nothing was sent."
	SpokenUnsupportedText     = "This app version can't confirm spoken sends. Please update the app. I didn't send anything."
	SpokenUnverifiedText      = "I can't verify spoken sends in this session. I didn't send anything."
	SpokenNothingPendingText  = "There's nothing waiting to send. I didn't send anything."
	SpokenDeliveryUnknownText = "I can't confirm delivery. Check the conversation before trying again."
	SpokenSendFailedText      = "I couldn't send that."
)

// SpokenConfirmConfig enables the spoken confirmation flow on a Session.
type SpokenConfirmConfig struct {
	// Authority reads the effective-mode triple atomically. A nil Authority
	// blocks every speech send (unknown authority).
	Authority spoken.Authority
	// Fence holds the measured playback and echo thresholds.
	Fence spoken.Config
}

// SpokenCounters are separate server-authoritative counts for evidence.
type SpokenCounters struct {
	Readbacks        uint64
	WindowsOpened    uint64
	Confirmations    uint64
	Cancellations    uint64
	Invalidations    uint64
	Refusals         uint64
	ImmediateSends   uint64
	ConfirmedSends   uint64
	FinalCheckFailed uint64
}

type pendingSpoken struct {
	DraftID     string
	Triple      spoken.Triple
	Target      ResolvedTarget
	Body        string
	TurnID      uint64
	Epoch       uint64
	ReadbackGen uint64
	Window      *spoken.Window
	Expires     time.Time
}

type spokenConfirmState struct {
	authority spoken.Authority
	fence     *spoken.Fence
	pending   *pendingSpoken
	// armed names the pending draft whose readback playback is about to
	// begin, so the next playback created for it feeds the fence.
	armed    string
	lastTurn uint64
	counters SpokenCounters
	frameDur func(payload []byte) time.Duration
}

func newSpokenConfirmState(cfg SpokenConfirmConfig) *spokenConfirmState {
	return &spokenConfirmState{authority: cfg.Authority, fence: spoken.NewFence(cfg.Fence)}
}

// SpokenConfirmEnabled reports whether this session uses spoken confirmation.
func (s *Session) SpokenConfirmEnabled() bool { return s.spokenConfirm != nil }

// SpokenCounters returns the spoken confirmation evidence counters.
func (s *Session) SpokenCounters() SpokenCounters {
	if s.spokenConfirm == nil {
		return SpokenCounters{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spokenConfirm.counters
}

// SpokenPending reports whether a spoken request is awaiting confirmation.
func (s *Session) SpokenPending() bool {
	if s.spokenConfirm == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spokenConfirm.pending != nil
}

func (s *Session) spokenFrameDurationLocked(payload []byte) time.Duration {
	f := s.audioFormat
	if f.SampleRateHz <= 0 || f.Channels <= 0 {
		return 0
	}
	samples := len(payload) / (2 * f.Channels)
	return time.Duration(samples) * time.Second / time.Duration(f.SampleRateHz)
}

// spokenInvalidateLocked drops the pending request and cancels its draft
// record without any wire emission. reason is for the timeline only.
func (s *Session) spokenInvalidateLocked(reason string) {
	sp := s.spokenConfirm
	if sp == nil || sp.pending == nil {
		return
	}
	p := sp.pending
	sp.pending = nil
	sp.armed = ""
	sp.fence.Invalidate()
	sp.counters.Invalidations++
	if s.drafts != nil {
		if d, ok := s.drafts.drafts[p.DraftID]; ok && d.State == DraftStateDraft {
			d.State = DraftStateCanceled
			d.CancelReason = DraftCancelSuperseded
			d.Token = ""
			if s.drafts.activeID == d.ID {
				s.drafts.activeID = ""
			}
			s.drafts.counters.DraftsCanceled++
		}
	}
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "spoken_invalidated_"+reason)
}

// spokenBeginReadbackPlaybackLocked marks the playback being created as the
// readback for the pending request and closes the fence before any output.
func (s *Session) spokenBeginReadbackPlaybackLocked(pb *activePlaybackState) {
	sp := s.spokenConfirm
	if sp == nil || sp.armed == "" || sp.pending == nil || sp.pending.DraftID != sp.armed {
		return
	}
	sp.armed = ""
	pb.SpokenReadback = true
	sp.pending.ReadbackGen = sp.fence.Begin()
	sp.pending.Window = nil
}

func (s *Session) spokenNoteFrameEmittedLocked(pb *activePlaybackState, seq int, final bool) {
	sp := s.spokenConfirm
	if sp == nil || !pb.SpokenReadback || sp.pending == nil {
		return
	}
	if seq < 0 || seq >= len(pb.Frames) {
		s.spokenInvalidateLocked("frame_index")
		return
	}
	dur := s.spokenFrameDurationLocked(pb.Frames[seq])
	if err := sp.fence.Emit(sp.pending.ReadbackGen, seq+1, dur, final, s.clock()); err != nil {
		s.spokenInvalidateLocked("emit_" + err.Error())
	}
}

func (s *Session) spokenNoteAckLocked(pb *activePlaybackState, seq int64, completed bool) {
	sp := s.spokenConfirm
	if sp == nil || !pb.SpokenReadback || sp.pending == nil {
		return
	}
	p := sp.pending
	now := s.clock()
	if err := sp.fence.Ack(p.ReadbackGen, int(seq)+1, now); err != nil {
		s.spokenInvalidateLocked("ack")
		return
	}
	if !completed {
		return
	}
	if err := sp.fence.Complete(p.ReadbackGen, now); err != nil {
		s.spokenInvalidateLocked("complete")
		return
	}
	w, err := sp.fence.OpenWindow(s.sessionID, s.spokenStream(), sp.lastTurn, now)
	if err != nil {
		s.spokenInvalidateLocked("window")
		return
	}
	p.Window = &w
	sp.counters.WindowsOpened++
}

func (s *Session) spokenStream() string { return s.sessionID + "/input" }

func (s *Session) spokenReadbackStoppedLocked(pb *activePlaybackState) {
	if s.spokenConfirm == nil || !pb.SpokenReadback {
		return
	}
	s.spokenInvalidateLocked("readback_interrupted")
}

func spokenReadbackText(t ResolvedTarget, body string, restricted bool) string {
	var b strings.Builder
	if restricted {
		b.WriteString(SpokenRestrictionText)
		b.WriteString(" ")
	}
	recipient := draftRecipientLabel(t)
	if project := draftProjectLabel(t); project != "" {
		fmt.Fprintf(&b, "To %s in %s. ", recipient, project)
	} else {
		fmt.Fprintf(&b, "To %s. ", recipient)
	}
	fmt.Fprintf(&b, "Message — %s. ", body)
	b.WriteString(SpokenInstructionsText)
	return b.String()
}

type spokenAction int

const (
	spokenActLegacy spokenAction = iota
	spokenActDone
	spokenActImmediate
)

func spokenRefusal(in SendInput, verdict ground.Verdict, text string) SendOutcome {
	return SendOutcome{
		Kind:       SendOutcomeBlocked,
		RequestID:  in.RequestID,
		ActionID:   in.ActionID,
		Verdict:    verdict,
		SpokenText: text,
	}
}

// spokenPrepare runs for speech-origin sends when spoken confirmation is on.
// It never dispatches. Result: done (outcome carries the readback or a spoken
// limitation), immediate (effective mode off: the caller continues to the
// guarded dispatch with the bound triple), or legacy (not a send decision).
func (s *Session) spokenPrepare(ctx context.Context, in SendInput, turnEpoch uint64, res ResolveTargetResult, verdict ground.Verdict) (spokenAction, spoken.Triple, SendOutcome, error) {
	sp := s.spokenConfirm
	ev := in.Evidence
	s.mu.Lock()
	negotiated := s.spokenNegotiated
	s.mu.Unlock()
	if !negotiated {
		// The client cannot run the spoken flow (for example an older app
		// build): nothing is offered or dispatched in either mode.
		s.mu.Lock()
		sp.counters.Refusals++
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "spoken_unsupported_client")
		s.mu.Unlock()
		return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenUnsupportedText), nil
	}
	// A confirmation phrase never starts a request on its own.
	if ev != nil && ev.Final && !ev.Unavailable && !ev.Conflicting && !ev.Canceled {
		if d := spoken.Match(ev.Text); d == spoken.DecisionConfirm || d == spoken.DecisionCancel {
			s.mu.Lock()
			sp.counters.Refusals++
			s.mu.Unlock()
			return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenNothingPendingText), nil
		}
	}
	if ev == nil || ev.Unavailable {
		s.mu.Lock()
		sp.counters.Refusals++
		s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "spoken_unverifiable_input")
		s.mu.Unlock()
		return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenUnverifiedText), nil
	}
	if verdict.Kind != ground.VerdictDraft {
		return spokenActLegacy, spoken.Triple{}, SendOutcome{}, nil
	}
	if res.Target == nil || strings.TrimSpace(res.Target.AgentID) == "" {
		out, err := s.handleSafeCaptionVerdict(in, turnEpoch, ground.Verdict{Kind: ground.VerdictAskRecipient, Reason: ground.ReasonRecipientNotGrounded}, SendOutcomeClarifyRecipient, AskRecipientText)
		return spokenActDone, spoken.Triple{}, out, err
	}
	if strings.TrimSpace(verdict.DraftBody) == "" {
		out, err := s.handleSafeCaptionVerdict(in, turnEpoch, ground.Verdict{Kind: ground.VerdictAskBody, Reason: ground.ReasonEmptyBody}, SendOutcomeClarifyBody, AskBodyText)
		return spokenActDone, spoken.Triple{}, out, err
	}

	triple, err := sp.authority.ReadTriple(ctx, s.userID)
	if err != nil || !triple.Valid() {
		s.mu.Lock()
		sp.counters.Refusals++
		s.mu.Unlock()
		return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenUnverifiedText), nil
	}
	if triple.Mode == spoken.ModeOff {
		return spokenActImmediate, triple, SendOutcome{}, nil
	}

	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != turnEpoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_pending")
		s.mu.Unlock()
		return spokenActDone, spoken.Triple{}, SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict, Stale: true}, nil
	}
	if s.isTurnWithdrawnLocked(in.TurnKey) {
		s.mu.Unlock()
		return spokenActDone, spoken.Triple{}, SendOutcome{Kind: SendOutcomeBlocked, RequestID: in.RequestID, ActionID: in.ActionID,
			Verdict: ground.Verdict{Kind: ground.VerdictQuiet, Reason: ground.ReasonWithdrawn}, Withdrawn: true}, nil
	}
	if !s.providerCanVerifySpokenAnswerLocked() {
		sp.counters.Refusals++
		s.mu.Unlock()
		return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenUnverifiedText), nil
	}
	// A new request supersedes any previous pending one.
	s.spokenInvalidateLocked("superseded")
	proposal := DraftProposal{
		SessionID: s.sessionID, TurnKey: in.TurnKey, RequestID: in.RequestID, UtteranceID: in.UtteranceID,
		ActionID: in.ActionID, Target: *res.Target, Body: verdict.DraftBody, Reason: verdict.Reason,
		CreatedAt: s.clock(), Spoken: true,
	}
	draftID, cerr := s.createSessionDraftLocked(proposal)
	if cerr != nil {
		s.mu.Unlock()
		return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenUnverifiedText), nil
	}
	ttl := s.draftTTL
	if ttl <= 0 {
		ttl = DefaultDraftTTL
	}
	sp.pending = &pendingSpoken{
		DraftID: draftID, Triple: triple, Target: *res.Target, Body: verdict.DraftBody,
		TurnID: in.TurnID, Epoch: turnEpoch, Expires: s.clock().Add(ttl),
	}
	sp.lastTurn = in.TurnID
	sp.counters.Readbacks++
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "spoken_readback_pending")
	s.mu.Unlock()
	return spokenActDone, triple, SendOutcome{
		Kind: SendOutcomeDrafted, RequestID: in.RequestID, ActionID: in.ActionID, Verdict: verdict,
		DraftID: draftID, SpokenText: spokenReadbackText(*res.Target, verdict.DraftBody, triple.HubRestricted),
		SpokenReadback: true,
	}, nil
}

// speakSpoken speaks and captions one Hub-authored phrase. When readback is
// true the playback feeds the fence for the pending request. Caller holds s.mu;
// this releases it.
func (s *Session) speakSpokenLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, text string, kind DirectOutcomeKind, readback bool) error {
	sp := s.spokenConfirm
	if readback && sp != nil && sp.pending != nil {
		sp.armed = sp.pending.DraftID
	}
	err := s.emitInboxConfirmSpeechLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcome{Kind: kind, Text: text})
	if readback && sp != nil {
		s.mu.Lock()
		sp.armed = ""
		s.mu.Unlock()
	}
	return err
}

func spokenReceiptText(rec DispatchReceipt, p *pendingSpoken) string {
	switch rec.Outcome {
	case ToolOutcomeAccepted:
		// Speak the labels the user heard in the readback, never a raw ID.
		recipient, project := "", ""
		if p != nil {
			recipient, project = draftRecipientLabel(p.Target), draftProjectLabel(p.Target)
		}
		if recipient == "" {
			recipient, project = rec.Recipient, rec.Project
		}
		if recipient == "" {
			return "Sent."
		}
		if project != "" {
			return fmt.Sprintf("Sent to %s in %s.", recipient, project)
		}
		return fmt.Sprintf("Sent to %s.", recipient)
	case ToolOutcomeUnknown:
		return SpokenDeliveryUnknownText
	default:
		return SpokenSendFailedText
	}
}

func planIsEmpty(plan ProviderPlan) bool {
	return plan.ReadCall == nil && plan.ToolCall == nil && plan.PendingReplyCall == nil &&
		plan.RequestHelpCall == nil && plan.ProposeMemoryCall == nil && plan.ListMemoryCall == nil &&
		plan.Direct == nil && strings.TrimSpace(plan.DirectReply) == ""
}

// tryHandleSpokenConfirmAfterPlanLocked evaluates the turn that follows a
// readback. Every turn consumes the pending request (single use). Only the
// whole verified answer "send it" / "confirm send", captured inside the
// verified fresh window, can send. Caller holds s.mu; when handled is true
// s.mu has been released.
func (s *Session) tryHandleSpokenConfirmAfterPlanLocked(
	turnCtx context.Context,
	provider Provider,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	plan ProviderPlan,
	sealedEv *SealedEvidence,
) (bool, error) {
	sp := s.spokenConfirm
	if sp == nil || sp.pending == nil {
		return false, nil
	}
	p := sp.pending
	now := s.clock()
	expired := now.After(p.Expires) || p.Epoch != s.epoch
	d := (*DraftRecord)(nil)
	if s.drafts != nil {
		d = s.drafts.drafts[p.DraftID]
	}
	draftLive := d != nil && d.State == DraftStateDraft
	// Consume: after this point the pending request can never be confirmed.
	sp.pending = nil
	sp.armed = ""

	verified := sealedEv != nil && sealedEv.Final && !sealedEv.Unavailable && !sealedEv.Conflicting && !sealedEv.Canceled && strings.TrimSpace(sealedEv.Text) != ""
	decision := spoken.DecisionNone
	if verified {
		decision = spoken.Match(sealedEv.Text)
	}
	var consumeErr error
	if verified {
		consumeErr = sp.fence.Consume(spoken.Evidence{
			Challenge: windowChallenge(p), Device: s.sessionID, Stream: s.spokenStream(),
			Turn: in.TurnID, Seq: 1, CaptureStart: in.InputStartedAt, CaptureEnd: in.AdmittedAt,
		}, now)
	}
	cancelDraft := func(reason DraftCancelReason) {
		if draftLive {
			d.State = DraftStateCanceled
			d.CancelReason = reason
			d.Token = ""
			if s.drafts.activeID == d.ID {
				s.drafts.activeID = ""
			}
			s.drafts.counters.DraftsCanceled++
			if reason == DraftCancelUser {
				s.drafts.counters.DraftsCanceledUser++
			}
		}
	}
	say := func(text string, kind DirectOutcomeKind) (bool, error) {
		return true, s.speakSpokenLocked(turnCtx, provider, in, turnEpoch, turnID, text, kind, false)
	}

	switch {
	case decision == spoken.DecisionCancel:
		cancelDraft(DraftCancelUser)
		sp.counters.Cancellations++
		return say(SpokenCancelledText, DirectOutcomeAnswer)
	case expired || !draftLive:
		cancelDraft(DraftCancelSuperseded)
		sp.counters.Invalidations++
		return false, nil
	case !verified || consumeErr != nil:
		cancelDraft(DraftCancelSuperseded)
		sp.counters.Refusals++
		return say(SpokenUnverifiedText, DirectOutcomeLimitation)
	case decision != spoken.DecisionConfirm:
		cancelDraft(DraftCancelSuperseded)
		sp.counters.Invalidations++
		if planIsEmpty(plan) {
			return say(SpokenNotConfirmedText, DirectOutcomeAnswer)
		}
		return false, nil
	}

	// Verified whole-answer confirmation inside the fresh window.
	sp.counters.Confirmations++
	derivedReqID := DeriveDraftRequestID(d.UserID, d.ID, d.Revision)
	sendIn, inputErr := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
		TurnEpoch:         s.epoch,
		TurnKey:           d.TurnKey,
		RequestID:         derivedReqID,
		DraftRef:          DraftRef{DraftID: d.ID, SessionID: s.sessionID, RequestID: derivedReqID, Revision: d.Revision},
		PinnedAgentID:     d.Dest.AgentID,
		PinnedFingerprint: d.Dest.Fingerprint,
		Body:              d.Body,
	})
	if inputErr != nil {
		cancelDraft(DraftCancelSuperseded)
		return say(SpokenUnverifiedText, DirectOutcomeLimitation)
	}
	sendIn.UtteranceID = d.UtteranceID
	triple := p.Triple
	sendIn.SpokenTriple = &triple
	authority := sp.authority
	userID := s.userID
	s.mu.Unlock()

	// Claim-time recheck before the single-use consume.
	if err := spoken.Recheck(turnCtx, authority, userID, triple); err != nil {
		s.mu.Lock()
		if cur := s.drafts.drafts[p.DraftID]; cur != nil && cur.State == DraftStateDraft {
			cur.State = DraftStateCanceled
			cur.CancelReason = DraftCancelSuperseded
			cur.Token = ""
			s.drafts.counters.DraftsCanceled++
		}
		sp.counters.FinalCheckFailed++
		return say(SpokenUnverifiedText, DirectOutcomeLimitation)
	}

	outcome, sendErr := s.guardedSend(turnCtx, sendIn)
	if sendErr != nil {
		return true, sendErr
	}
	s.mu.Lock()
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		s.mu.Unlock()
		return true, nil
	}
	switch {
	case outcome.Kind == SendOutcomeDispatched && outcome.Receipt != nil:
		sp.counters.ConfirmedSends++
		return say(spokenReceiptText(*outcome.Receipt, p), DirectOutcomeAnswer)
	case outcome.SpokenText != "":
		return say(outcome.SpokenText, DirectOutcomeLimitation)
	default:
		// Lost the claim race, stale or withdrawn: nothing was sent here and
		// nothing is claimed about it.
		s.mu.Unlock()
		return true, nil
	}
}

func windowChallenge(p *pendingSpoken) string {
	if p == nil || p.Window == nil {
		return ""
	}
	return p.Window.Challenge
}
