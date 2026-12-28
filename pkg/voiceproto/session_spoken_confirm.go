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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

// Hub-authored spoken phrases for the spoken confirmation flow
// (ptone/scion#12763). None of them embeds model text, transcript text or a
// name the user is not authorized to see.
const (
	SpokenInstructionsText        = "Say send it or confirm send to send, or cancel or stop to cancel."
	SpokenRestrictionText         = "This Hub requires confirmation before sending."
	SpokenCancelledText           = "Okay, I didn't send it."
	SpokenNotConfirmedText        = "I didn't send that. Nothing was sent."
	SpokenUnsupportedText         = "This app version can't confirm spoken sends. Please update the app. I didn't send anything."
	SpokenReadbackUnavailableText = "I couldn't read that back reliably, so I didn't send anything. Please ask again."
	SpokenOverlapText             = "I may have heard my own voice while you were speaking, so I didn't send anything. Please ask again."
	SpokenUnverifiedText          = "I can't verify spoken sends in this session. I didn't send anything."
	SpokenNothingPendingText      = "There's nothing waiting to send. I didn't send anything this time."
	SpokenDeliveryUnknownText     = "I can't confirm delivery. Check the conversation before trying again."
	SpokenSendFailedText          = "I couldn't send that."

	// SpokenAudioUnavailableCaption is appended to the caption of a refusal or
	// limitation that no selected provider could speak safely. A caption is
	// never labelled played.
	SpokenAudioUnavailableCaption = "Audio unavailable."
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
	// maxStreamID is the highest input stream number seen; a window only
	// accepts a stream numbered above the value at its opening.
	maxStreamID uint32
	// audibleUntil is an upper bound on when assistant audio last stopped
	// sounding (frames are assumed to play in real time from emission).
	audibleUntil time.Time
	counters     SpokenCounters
	// staleNext is set when a pending request was just dropped (consumed,
	// invalidated or cleared on reconnect). The next turn may then treat a bare
	// stale "yes"/"no" as aimed at that request. It is cleared by every turn.
	staleNext bool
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
	sp.staleNext = true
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
	w, err := sp.fence.OpenWindow(s.sessionID, s.spokenStream(), sp.maxStreamID, sp.lastTurn, now)
	if err != nil {
		s.spokenInvalidateLocked("window")
		return
	}
	p.Window = &w
	sp.counters.WindowsOpened++
}

// spokenStream is the input stream namespace (session and epoch). The
// individual stream number comes from the admitted capture.
func (s *Session) spokenStream() string {
	return fmt.Sprintf("%s/input/%d", s.sessionID, s.epoch)
}

// SpokenCaptureBinding is the authorized capture identity recorded when an
// input stream is admitted, so confirmation evidence is taken from what was
// actually captured rather than supplied by the consumer.
type SpokenCaptureBinding struct {
	Challenge string
	Device    string
	Stream    string
	StreamID  uint32
	Seq       uint64
}

// spokenBindInputStartLocked records, at input.start, whether a confirmation
// window was open and the highest input stream seen. Caller holds s.mu.
func (s *Session) spokenBindInputStartLocked(in *activeInputState) {
	sp := s.spokenConfirm
	if sp == nil || in == nil {
		return
	}
	if in.StreamID > sp.maxStreamID {
		sp.maxStreamID = in.StreamID
	}
	if sp.pending != nil && sp.pending.Window != nil && !s.clock().After(sp.pending.Expires) {
		in.WindowChallenge = sp.pending.Window.Challenge
	}
}

// spokenCaptureBindingLocked captures the identity of an admitted input
// stream. Caller holds s.mu.
func (s *Session) spokenCaptureBindingLocked(in *activeInputState) SpokenCaptureBinding {
	if s.spokenConfirm == nil || in == nil {
		return SpokenCaptureBinding{}
	}
	return SpokenCaptureBinding{
		Challenge: in.WindowChallenge, Device: s.sessionID, Stream: s.spokenStream(),
		StreamID: in.StreamID, Seq: in.FirstSeq,
	}
}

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
	embeddedNot := false
	if ev != nil && ev.Final && !ev.Unavailable && !ev.Conflicting && !ev.Canceled {
		// The conservative withdrawal veto applies to send authorization: any
		// withdrawal word refuses. The one exception is a "not" that is part of
		// the grounded message body ("... the build is not ready") and is the
		// only withdrawal word; that may start a request, but only through the
		// confirmed readback (never an immediate send, see below).
		d := spoken.Match(ev.Text)
		if d == spoken.DecisionConfirm || (d == spoken.DecisionCancel && !groundedNotOnly(ev.Text, verdict.DraftBody)) {
			s.mu.Lock()
			sp.counters.Refusals++
			s.mu.Unlock()
			return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenNothingPendingText), nil
		}
		embeddedNot = d == spoken.DecisionCancel
	}
	// A proposed send without usable final transcript evidence (absent, empty,
	// partial-only or conflicting) is refused aloud with the bundled line. A
	// canceled turn stays on the interruption path and is not narrated.
	if ev == nil || ev.Unavailable || (!ev.Canceled && (!ev.Final || ev.Conflicting || strings.TrimSpace(ev.Text) == "")) {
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
		if embeddedNot {
			// No readback follows an immediate send, so any withdrawal word
			// in the utterance refuses it.
			s.mu.Lock()
			sp.counters.Refusals++
			s.mu.Unlock()
			return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenNothingPendingText), nil
		}
		// Immediate sends get the same acoustic protection as confirmed ones:
		// capture that overlaps assistant audio or its echo tail never sends.
		s.mu.Lock()
		overlap := s.spokenCaptureOverlapsAudioLocked(in.CaptureStart)
		if overlap {
			sp.counters.Refusals++
			s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "spoken_capture_overlaps_audio")
		}
		s.mu.Unlock()
		if overlap {
			return spokenActDone, spoken.Triple{}, spokenRefusal(in, verdict, SpokenOverlapText), nil
		}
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
	err := s.emitSpokenSpeechLocked(turnCtx, provider, in, turnEpoch, turnID, text, kind, readback)
	if readback && sp != nil {
		s.mu.Lock()
		sp.armed = ""
		s.mu.Unlock()
	}
	return err
}

// emitSpokenSpeechLocked speaks (and captions) text for the spoken-send flow.
// It deliberately bypasses the shared Inbox helper: the text can carry the
// recipient, project and message body, so nothing here reaches the debug
// capture, even when a debug session is opted in.
//
// A readback is only released when the provider reports a transcript that
// equals the whole authorized text. Any other outcome (no audio, no
// transcript, truncated, swapped, reordered or altered output, text-only
// delivery) invalidates the pending request before a single frame is emitted
// or the fence armed, and speaks one fixed limitation instead. A caption alone
// never arms confirmation. Caller holds s.mu; it is released before return.
func (s *Session) emitSpokenSpeechLocked(
	turnCtx context.Context,
	provider Provider,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	text string,
	kind DirectOutcomeKind,
	readback bool,
) error {
	discardLocalSpeech(provider, in.UtteranceID)
	notify := s.onOutboundReady
	pbKind := PlaybackKindReceipt
	if kind == DirectOutcomeClarification {
		pbKind = PlaybackKindClarification
	}
	caption := func(t string, k DirectOutcomeKind) {
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, t, k, visibleAnswerKindForOutcome(k), true)
	}
	// captionNoAudio shows an outcome that was eligible for speech but could
	// not be spoken by the selected provider, truthfully marked as unspoken.
	// A deliberately silent turn (away, muted, busy) uses caption instead and
	// never carries the status.
	captionNoAudio := func(t string, k DirectOutcomeKind) {
		caption(t+" "+SpokenAudioUnavailableCaption, k)
	}
	finish := func() error {
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}
	// failReadback withdraws the pending request and tells the user once,
	// with fixed text, that nothing was sent.
	failReadback := func(reason string) error {
		s.spokenInvalidateLocked(reason)
		if sp := s.spokenConfirm; sp != nil {
			sp.counters.Refusals++
		}
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return nil
		}
		return s.speakFixedLimitationLocked(turnCtx, provider, in, turnEpoch, turnID)
	}

	if !s.speechAllowedForTurnLocked() {
		if readback {
			s.spokenInvalidateLocked("readback_text_only")
			caption(SpokenReadbackUnavailableText, DirectOutcomeLimitation)
			return finish()
		}
		caption(text, kind)
		return finish()
	}
	// Every spoken-send utterance (readback, receipt, refusal) is verified
	// against its authorized text before any frame is released: an unverified
	// or contrary rendition is never played and never retried.
	frames, transcript, checked, synthErr := s.synthesizeVerifiedLocked(WithSynthesisPurpose(turnCtx, SynthesisPurposeClarification), "", text, 4, true)
	if synthErr == nil && !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_speech")
		s.mu.Unlock()
		return nil
	}
	if synthErr != nil {
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			if readback {
				s.spokenInvalidateLocked("readback_stale")
			}
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_speech")
			s.mu.Unlock()
			return nil
		}
		// A lease or gate denial on an otherwise eligible turn is a specific
		// kind of supersession: it is checked first so the user sees the
		// truthful outcome with the status once. Deliberate stale, away,
		// barge-in or revoked turns (output no longer eligible) stay quiet.
		if errors.Is(synthErr, errPlaybackGateDenied) && s.canEmitAudioLocked() {
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "spoken_playback_gate")
			if readback {
				s.spokenInvalidateLocked("readback_playback_gate")
				if sp := s.spokenConfirm; sp != nil {
					sp.counters.Refusals++
				}
				captionNoAudio(SpokenReadbackUnavailableText, DirectOutcomeLimitation)
				return finish()
			}
			captionNoAudio(text, kind)
			return finish()
		}
		if errors.Is(synthErr, errPlaybackSuperseded) {
			if readback {
				s.spokenInvalidateLocked("readback_superseded")
				s.mu.Unlock()
				return nil
			}
			caption(text, kind)
			return finish()
		}
		if readback {
			// Synthesis itself failed (error or exhausted budget): withdraw the
			// request and caption the no-send limitation once. No second
			// synthesis attempt is made.
			s.spokenInvalidateLocked("readback_synthesis_failed")
			if sp := s.spokenConfirm; sp != nil {
				sp.counters.Refusals++
			}
			captionNoAudio(SpokenReadbackUnavailableText, DirectOutcomeLimitation)
			return finish()
		}
		captionNoAudio(text, kind)
		return finish()
	}
	if !checked || speech.VerifyExactTranscript(text, transcript) != speech.VerifyOK {
		if readback {
			// Frames are dropped without ever being emitted.
			return failReadback("readback_unverified")
		}
		// Unverified provider audio is never played: the caption with the
		// display-only status.
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "spoken_speech_unverified")
		captionNoAudio(text, kind)
		return finish()
	}
	if !s.canEmitAudioLocked() || s.activePlayback != nil {
		if readback {
			s.spokenInvalidateLocked("readback_no_audio")
			caption(SpokenReadbackUnavailableText, DirectOutcomeLimitation)
			return finish()
		}
		caption(text, kind)
		return finish()
	}
	corr := captionCorrelation{UtteranceID: in.UtteranceID, OutcomeKind: kind, SkipVisibleRecord: true}
	if err := s.beginPlaybackWithFramesLocked(pbKind, nil, text, frames, corr); err != nil {
		if readback {
			s.spokenInvalidateLocked("readback_playback_failed")
			captionNoAudio(SpokenReadbackUnavailableText, DirectOutcomeLimitation)
			return finish()
		}
		captionNoAudio(text, kind)
		return finish()
	}
	return finish()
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
	if sp == nil {
		return false, nil
	}
	staleCtx := sp.staleNext
	sp.staleNext = false
	if sp.pending == nil {
		return s.refuseStaleSpokenLocked(turnCtx, provider, in, turnEpoch, turnID, sealedEv, staleCtx)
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
	sp.staleNext = true

	verified := sealedEv != nil && sealedEv.Final && !sealedEv.Unavailable && !sealedEv.Conflicting && !sealedEv.Canceled && strings.TrimSpace(sealedEv.Text) != ""
	decision := spoken.DecisionNone
	if verified {
		decision = spoken.Match(sealedEv.Text)
	}
	var consumeErr error
	if verified {
		consumeErr = sp.fence.Consume(spoken.Evidence{
			Challenge: in.SpokenCapture.Challenge, Device: in.SpokenCapture.Device,
			Stream: in.SpokenCapture.Stream, StreamID: in.SpokenCapture.StreamID,
			Turn: in.TurnID, Seq: in.SpokenCapture.Seq, CaptureStart: in.InputStartedAt, CaptureEnd: in.AdmittedAt,
		}, now)
	}
	if verified && consumeErr == nil && s.spokenCaptureOverlapsAudioLocked(in.InputStartedAt) {
		// Any assistant audio inside the window (replies, proactive updates,
		// offers) disqualifies the capture, not just the readback itself.
		consumeErr = spoken.ErrFenceOverlap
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

	sayReceipt := func(text string) (bool, error) {
		return true, s.speakSpokenLocked(turnCtx, provider, in, turnEpoch, turnID, text, DirectOutcomeAnswer, false)
	}
	switch {
	case expired || !draftLive:
		// Expiry is decided before cancellation: only a live request can be
		// cancelled by the user.
		cancelDraft(DraftCancelSuperseded)
		sp.counters.Invalidations++
		if verified && s.isStaleWholeReplyLocked(sealedEv.Text, true) {
			sp.staleNext = true
			return say(SpokenNothingPendingText, DirectOutcomeAnswer)
		}
		return false, nil
	case decision == spoken.DecisionCancel:
		cancelDraft(DraftCancelUser)
		sp.counters.Cancellations++
		return say(SpokenCancelledText, DirectOutcomeAnswer)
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
		return sayReceipt(spokenReceiptText(*outcome.Receipt, p))
	case outcome.SpokenText != "":
		return say(outcome.SpokenText, DirectOutcomeLimitation)
	default:
		// Lost the claim race, stale or withdrawn: nothing was sent here and
		// nothing is claimed about it.
		s.mu.Unlock()
		return true, nil
	}
}

// spokenWindowOpen reports whether the pending request has an open window.
func (s *Session) spokenWindowOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spokenConfirm != nil && s.spokenConfirm.pending != nil && s.spokenConfirm.pending.Window != nil
}

// spokenNoteAudioEmittedLocked extends the audible bound for one emitted
// assistant frame under a real-time playback model.
func (s *Session) spokenNoteAudioEmittedLocked(pb *activePlaybackState, seq int) {
	sp := s.spokenConfirm
	if sp == nil || seq < 0 || seq >= len(pb.Frames) {
		return
	}
	base := s.clock()
	if sp.audibleUntil.After(base) {
		base = sp.audibleUntil
	}
	sp.audibleUntil = base.Add(s.spokenFrameDurationLocked(pb.Frames[seq]))
}

// spokenNotePlaybackStoppedLocked records that the client was told to stop, so
// nothing more is audible after now (the echo tail still applies).
func (s *Session) spokenNotePlaybackStoppedLocked() {
	sp := s.spokenConfirm
	if sp == nil {
		return
	}
	if now := s.clock(); sp.audibleUntil.After(now) {
		sp.audibleUntil = now
	}
}

// spokenCaptureOverlapsAudioLocked reports whether capture that began at
// start overlaps assistant playback or the echo tail after it. An unknown
// start fails closed.
func (s *Session) spokenCaptureOverlapsAudioLocked(start time.Time) bool {
	sp := s.spokenConfirm
	if sp == nil || start.IsZero() || s.activePlayback != nil {
		return true
	}
	return start.Before(sp.audibleUntil.Add(sp.fence.EchoTail()))
}

// speakFixedLimitationLocked speaks the fixed "could not read back" limitation
// through the selected provider only; with no verified provider speech it is
// captioned as unspoken. Caller holds s.mu; it is released before return.
func (s *Session) speakFixedLimitationLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64) error {
	return s.emitSpokenSpeechLocked(turnCtx, provider, in, turnEpoch, turnID, SpokenReadbackUnavailableText, DirectOutcomeLimitation, false)
}

// isStaleWholeReplyLocked reports whether text is a whole-utterance reply
// aimed at a request that no longer exists: "send it" / "confirm send", or (when
// staleCtx) a bare yes/no/cancel. A longer request that merely contains a
// withdrawal word is never a stale reply. A current agent offer or active Inbox
// confirmation keeps its own yes/no handling; an offer that cannot answer the
// reply (expired, or "send it") is discarded so it cannot be revived.
func (s *Session) isStaleWholeReplyLocked(text string, staleCtx bool) bool {
	reply := normalizeOfferReply(text)
	confirm := spoken.Match(text) == spoken.DecisionConfirm
	yesNo := staleCtx && (agentOfferYes[reply] || agentOfferNo[reply])
	if !confirm && !yesNo {
		return false
	}
	if yesNo {
		if o := s.agentOffer; o != nil && o.epoch == s.epoch && !s.clock().After(o.expires) {
			return false
		}
		if s.hasActivePendingInboxConfirmLocked() {
			return false
		}
	}
	s.agentOffer = nil
	return true
}

// refuseStaleSpokenLocked answers a confirmation that no longer has a pending
// request. Nothing is dispatched and no offer is armed. Caller holds s.mu;
// when handled is true s.mu has been released.
func (s *Session) refuseStaleSpokenLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, sealedEv *SealedEvidence, staleCtx bool) (bool, error) {
	sp := s.spokenConfirm
	if sealedEv == nil || !sealedEv.Final || sealedEv.Unavailable || sealedEv.Conflicting || sealedEv.Canceled {
		return false, nil
	}
	if !s.isStaleWholeReplyLocked(sealedEv.Text, staleCtx) {
		return false, nil
	}
	sp.counters.Refusals++
	sp.staleNext = true // repeated stale turns keep being refused
	return true, s.speakSpokenLocked(turnCtx, provider, in, turnEpoch, turnID, SpokenNothingPendingText, DirectOutcomeAnswer, false)
}

// groundedNotOnly reports whether "not" is the only withdrawal word in the
// utterance and also appears as a word of the grounded message body.
func groundedNotOnly(utterance, body string) bool {
	only := false
	for _, w := range strings.Fields(normalizeOfferReply(utterance)) {
		if spoken.IsWithdrawalWord(w) {
			if w != "not" {
				return false
			}
			only = true
		}
	}
	if !only {
		return false
	}
	for _, w := range strings.Fields(normalizeOfferReply(body)) {
		if w == "not" {
			return true
		}
	}
	return false
}
