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
	"errors"
	"fmt"
)

// debugPlaybackMeta carries optional turn-specific capture metadata into
// startPlaybackWithDebugLocked without altering public Session method
// signatures.
type debugPlaybackMeta struct {
	entryKind             DebugEntryKind
	turnID                uint64
	rawProviderTranscript string
	invariantOverridden   bool
	hasRawTranscript      bool
	// captureGen is the capture generation in force when the playback
	// operation started (used when the event has no turn).
	captureGen uint64
}

// SetDebugTranscriptAllowed controls whether HandleHello may negotiate the
// additive debug_transcript_v1 capability. Callers should pass the result of
// experiments.VoiceDebugTranscriptGateEnabled(voiceMode, voiceDebugTranscript).
// Defaults to false (default-off).
func (s *Session) SetDebugTranscriptAllowed(allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.debugTranscriptAllowed = allowed
}

// DebugTranscriptNegotiated reports whether the current session epoch
// negotiated the additive debug_transcript_v1 capability.
func (s *Session) DebugTranscriptNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.debugTranscriptNegotiated
}

// maxDebugAttemptSeqEntries bounds the number of distinct turn group keys
// retained in Session.debugAttemptSeq so a long-lived session with repeated
// capture windows cannot grow the map without bound.
const maxDebugAttemptSeqEntries = 1024

// SetDebugTranscriptSink attaches (or clears, when nil) the opt-in debug
// transcript capture sink and optional #12589 correlation ref resolver.
// When sink is nil or sink.Active() is false, Session performs zero capture.
// Clearing the sink also clears retained per-group attempt counters.
func (s *Session) SetDebugTranscriptSink(sink DebugTranscriptSink, resolver DebugTranscriptRefResolver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.debugSink = sink
	s.debugRefResolver = resolver
	if sink == nil {
		clear(s.debugAttemptSeq)
		clear(s.debugTurnGen)
		clear(s.debugPlaybackGen)
	}
}

// EmitDebugTranscriptState emits a Hub-authoritative debug.transcript.state
// frame if and only if debug_transcript_v1 was negotiated on this session
// epoch. For unnegotiated peers, this is a no-op so DisallowUnknownFields()
// compatibility is strictly preserved.
func (s *Session) EmitDebugTranscriptState(active bool, captureExpiresAt, expiresAt string, stopReason DebugTranscriptStopReason) error {
	_, err := s.EmitDebugTranscriptStateAtEpoch(0, active, captureExpiresAt, expiresAt, stopReason)
	return err
}

// EmitDebugTranscriptStateAtEpoch is EmitDebugTranscriptState with the
// expected epoch checked atomically under the session lock: a non-zero
// wantEpoch that no longer matches the session's current epoch emits nothing
// and reports false, so an emitter that outlived its connection can never
// publish into a successor epoch. It reports true when a frame was queued.
func (s *Session) EmitDebugTranscriptStateAtEpoch(wantEpoch uint64, active bool, captureExpiresAt, expiresAt string, stopReason DebugTranscriptStopReason) (bool, error) {
	s.mu.Lock()
	if !s.debugTranscriptNegotiated || !s.connected || !s.reconciled || (wantEpoch != 0 && wantEpoch != s.epoch) {
		s.mu.Unlock()
		return false, nil
	}
	msg := DebugTranscriptStateMessage{
		V:                ProtocolVersion,
		Type:             TypeDebugTranscriptState,
		Epoch:            s.epoch,
		Active:           active,
		CaptureExpiresAt: captureExpiresAt,
		ExpiresAt:        expiresAt,
		StopReason:       stopReason,
	}
	err := s.emitMessageLocked(msg)
	// Frames emitted outside a client-driven call (capture start/stop/expiry)
	// need the connection to flush them; the callback runs unlocked.
	notify := s.onOutboundReady
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	if notify != nil {
		notify()
	}
	return true, nil
}

// HandleDebugPlaybackStatus processes a content-free debug.playback.status
// frame sent by a debug_transcript_v1 client while opt-in capture is active.
// If debug_transcript_v1 was not negotiated, the frame is rejected. If capture
// is inactive or stopped, or if msg.PlaybackID is empty, the frame is silently
// dropped.
func (s *Session) HandleDebugPlaybackStatus(msg DebugPlaybackStatusMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	if !s.debugTranscriptNegotiated {
		return errors.New("debug_transcript_v1 capability was not negotiated")
	}
	if !s.debugCaptureActiveLocked() || msg.PlaybackID == "" {
		return nil
	}
	status := PlaybackStatus{}
	if msg.CuePlayback != "" {
		status.CuePlayback = PlaybackOutcome{Status: msg.CuePlayback, Reason: string(msg.Reason)}
	} else {
		status.CuePlayback = PlaybackOutcome{Status: PlaybackStatusUnavailable}
	}
	if msg.SpeechPlayback != "" {
		status.SpeechPlayback = PlaybackOutcome{Status: msg.SpeechPlayback, Reason: string(msg.Reason)}
	} else {
		status.SpeechPlayback = PlaybackOutcome{Status: PlaybackStatusUnavailable}
	}
	s.debugSink.UpdatePlaybackStatus(msg.PlaybackID, status)
	return nil
}

// debugGenerationLocked returns the sink's current capture generation, or 0
// when the sink does not report generations or capture is inactive.
func (s *Session) debugGenerationLocked() uint64 {
	if r, ok := s.debugSink.(DebugGenerationReporter); ok {
		return r.CaptureGeneration()
	}
	return 0
}

// stampDebugTurnLocked records gen, the capture generation in force when the
// turn's input.start was accepted, for turnID. Events for that turn are later attributed to this generation, so a
// capture started after admission never backfills it.
func (s *Session) stampDebugTurnLocked(turnID, gen uint64) {
	if s.debugSink == nil {
		return
	}
	if _, ok := s.debugSink.(DebugGenerationReporter); !ok {
		return
	}
	if s.debugTurnGen == nil {
		s.debugTurnGen = make(map[uint64]uint64)
	}
	if len(s.debugTurnGen) >= maxDebugAttemptSeqEntries {
		clear(s.debugTurnGen)
	}
	s.debugTurnGen[turnID] = gen
}

func (s *Session) debugCaptureActiveLocked() bool {
	return s.debugSink != nil && s.debugSink.Active()
}

func (s *Session) providerFamilyLocked() string {
	if r, ok := s.provider.(ProviderFamilyReporter); ok {
		if fam := r.ProviderFamily(); fam != "" {
			return fam
		}
	}
	return "unknown"
}

func (s *Session) providerSupportsTranscriptLocked() bool {
	_, ok := s.provider.(TranscriptSynthesizer)
	return ok
}

func (s *Session) resolveDebugRefsLocked(requestID, messageID string) DebugTranscriptRefs {
	if s.debugRefResolver == nil {
		return DebugTranscriptRefs{}
	}
	return s.debugRefResolver(requestID, messageID)
}

func (s *Session) nextDebugAttemptLocked(groupKey string) int {
	if s.debugAttemptSeq == nil {
		s.debugAttemptSeq = make(map[string]int)
	}
	if _, exists := s.debugAttemptSeq[groupKey]; !exists && len(s.debugAttemptSeq) >= maxDebugAttemptSeqEntries {
		clear(s.debugAttemptSeq)
	}
	s.debugAttemptSeq[groupKey]++
	return s.debugAttemptSeq[groupKey]
}

func debugGroupKey(refs DebugTranscriptRefs, requestID, messageID, utteranceID string, turnID uint64, entryKind DebugEntryKind) string {
	switch {
	case refs.ReplyRef != "":
		return refs.ReplyRef
	case refs.TurnRef != "":
		return refs.TurnRef
	case messageID != "":
		return messageID
	case requestID != "":
		return requestID
	case utteranceID != "":
		return utteranceID
	case turnID > 0:
		return fmt.Sprintf("turn_%d", turnID)
	default:
		return string(entryKind)
	}
}

func userInputFieldForEntryKind(kind DebugEntryKind) TaggedText {
	switch kind {
	case DebugEntryOrdinaryTurn, DebugEntryDirectClarification, DebugEntryRecallTurn:
		return DefaultUserInputTranscriptionV1()
	default:
		return NewTaggedTextSkipped(DebugReasonNotApplicable)
	}
}

func (s *Session) emitDebugEventLocked(ev TurnCaptureEvent) {
	if !s.debugCaptureActiveLocked() {
		return
	}
	if _, ok := s.debugSink.(DebugGenerationReporter); ok {
		switch {
		case ev.TurnID > 0:
			// Unknown turns (admitted before the sink attached) stay 0 and
			// are rejected by the sink.
			ev.CaptureGen = s.debugTurnGen[ev.TurnID]
		case ev.CaptureGen == 0 && ev.PlaybackID != "":
			// Resume of a playback: keep the generation it started under.
			ev.CaptureGen = s.debugPlaybackGen[ev.PlaybackID]
		}
		// Anything else without an operation-start generation stays 0 and is
		// dropped by the sink; the current capture is never assumed.
		if ev.PlaybackID != "" && ev.CaptureGen != 0 {
			if s.debugPlaybackGen == nil {
				s.debugPlaybackGen = make(map[string]uint64)
			}
			if len(s.debugPlaybackGen) >= maxDebugAttemptSeqEntries {
				clear(s.debugPlaybackGen)
			}
			s.debugPlaybackGen[ev.PlaybackID] = ev.CaptureGen
		}
	}
	if ev.CapturedAt.IsZero() {
		ev.CapturedAt = s.clock().UTC()
	}
	if ev.SessionID == "" {
		ev.SessionID = s.sessionID
	}
	if ev.Translation.Status == "" {
		ev.Translation = DefaultTranslationUnavailable()
	}
	if ev.UserInputTranscription.Status == "" {
		ev.UserInputTranscription = userInputFieldForEntryKind(ev.EntryKind)
	}
	if ev.TurnGroupKey == "" {
		refs := DebugTranscriptRefs{ConnRef: ev.ConnRef, TurnRef: ev.TurnRef, ReplyRef: ev.ReplyRef, PlayRef: ev.PlayRef}
		ev.TurnGroupKey = debugGroupKey(refs, ev.RequestID, ev.MessageID, ev.UtteranceID, ev.TurnID, ev.EntryKind)
	}
	if ev.AttemptSeq <= 0 {
		ev.AttemptSeq = s.nextDebugAttemptLocked(ev.TurnGroupKey)
	}
	s.debugSink.RecordTurn(ev)
}

func (s *Session) recordDebugReplyOutcomeLocked(
	entryKind DebugEntryKind,
	rec *ReplyRecord,
	summaryText string,
	rawTranscript string,
	hasTranscriptSupport bool,
	verifyOutcome VerifyOutcome,
	cueEmitted bool,
	speechStatus PlaybackOutcome,
	playbackID string,
	generation uint64,
	opGen uint64,
) {
	if !s.debugCaptureActiveLocked() {
		return
	}
	refs := s.resolveDebugRefsLocked("", rec.MessageID)
	cueOutcome := PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonNoCueEmitted}
	if cueEmitted {
		cueOutcome = PlaybackOutcome{Status: PlaybackStatusOK}
	}
	s.emitDebugEventLocked(TurnCaptureEvent{
		EntryKind:  entryKind,
		CaptureGen: opGen,
		MessageID:  rec.MessageID,
		PlaybackID: playbackID,
		Generation: generation,
		ConnRef:    refs.ConnRef,
		TurnRef:    refs.TurnRef,
		ReplyRef:   refs.ReplyRef,
		PlayRef:    refs.PlayRef,
		IntendedSpeech: IntendedSpeechField{
			TaggedText: NewTaggedTextOK(summaryText),
			Source:     IntendedSourceSynthesisInput,
		},
		ProviderOutputTranscript: BuildProviderOutputTranscript(
			rawTranscript,
			hasTranscriptSupport,
			verifyOutcome,
			InvariantOverrideNone,
			s.providerFamilyLocked(),
			DebugReasonProviderUnsupported,
		),
		BrowserPlaybackStatus: PlaybackStatus{
			CuePlayback:         cueOutcome,
			SpeechPlayback:      speechStatus,
			PlaybackAckReceived: false,
		},
	})
}

func (s *Session) recordDebugPlaybackStartedLocked(
	kind PlaybackKind,
	messageIDs []string,
	text string,
	transcript string,
	corr captionCorrelation,
	meta debugPlaybackMeta,
) {
	if !s.debugCaptureActiveLocked() {
		return
	}
	entryKind := meta.entryKind
	if entryKind == "" {
		switch kind {
		case PlaybackKindCatchupOffer:
			entryKind = DebugEntryCatchupOffer
		case PlaybackKindRemainderOffer:
			entryKind = DebugEntryRemainderOffer
		case PlaybackKindClarification:
			entryKind = DebugEntryDirectClarification
		default:
			entryKind = DebugEntryOrdinaryTurn
		}
	}
	msgID := firstID(messageIDs)
	refs := s.resolveDebugRefsLocked(corr.RequestID, msgID)

	rawTr := transcript
	hasSupport := s.providerSupportsTranscriptLocked()
	if meta.hasRawTranscript {
		rawTr = meta.rawProviderTranscript
		hasSupport = true
	} else if rawTr == "" && meta.rawProviderTranscript != "" {
		rawTr = meta.rawProviderTranscript
		hasSupport = true
	}
	override := InvariantOverrideNone
	if meta.invariantOverridden {
		override = InvariantOverrideOverridden
	}

	var pbID string
	var gen uint64
	if s.activePlayback != nil {
		pbID = s.activePlayback.PlaybackID
		gen = s.activePlayback.Generation
	}

	s.emitDebugEventLocked(TurnCaptureEvent{
		EntryKind:   entryKind,
		TurnID:      meta.turnID,
		CaptureGen:  meta.captureGen,
		MessageID:   msgID,
		RequestID:   corr.RequestID,
		UtteranceID: corr.UtteranceID,
		PlaybackID:  pbID,
		Generation:  gen,
		ConnRef:     refs.ConnRef,
		TurnRef:     refs.TurnRef,
		ReplyRef:    refs.ReplyRef,
		PlayRef:     refs.PlayRef,
		IntendedSpeech: IntendedSpeechField{
			TaggedText: NewTaggedTextOK(text),
			Source:     IntendedSourceSynthesisInput,
		},
		ProviderOutputTranscript: BuildProviderOutputTranscript(
			rawTr,
			hasSupport,
			VerifyOutcomeSkipped,
			override,
			s.providerFamilyLocked(),
			DebugReasonProviderUnsupported,
		),
		BrowserPlaybackStatus: PlaybackStatus{
			CuePlayback:         PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonNoCueEmitted},
			SpeechPlayback:      PlaybackOutcome{Status: PlaybackStatusOK, Reason: DebugReasonPendingAck},
			PlaybackAckReceived: false,
		},
	})
}

func (s *Session) recordDebugTextTurnLocked(
	entryKind DebugEntryKind,
	turnID uint64,
	requestID, utteranceID string,
	intendedText string,
	rawProviderTranscript string,
	invariantOverridden bool,
	speechSkipReason string,
) {
	if !s.debugCaptureActiveLocked() {
		return
	}
	refs := s.resolveDebugRefsLocked(requestID, "")
	override := InvariantOverrideNone
	if invariantOverridden {
		override = InvariantOverrideOverridden
	}
	var providerTranscript ProviderOutputTranscriptField
	if rawProviderTranscript == "" && !invariantOverridden {
		skipReason := speechSkipReason
		if skipReason == "" {
			skipReason = DebugReasonTextOnlyFallback
		}
		providerTranscript = ProviderOutputTranscriptField{
			TaggedText:        NewTaggedTextSkipped(skipReason),
			VerifyOutcome:     VerifyOutcomeSkipped,
			InvariantOverride: override,
			ProviderFamily:    s.providerFamilyLocked(),
		}
	} else {
		providerTranscript = BuildProviderOutputTranscript(
			rawProviderTranscript,
			true,
			VerifyOutcomeSkipped,
			override,
			s.providerFamilyLocked(),
			DebugReasonNoAudio,
		)
	}
	s.emitDebugEventLocked(TurnCaptureEvent{
		EntryKind:   entryKind,
		TurnID:      turnID,
		RequestID:   requestID,
		UtteranceID: utteranceID,
		ConnRef:     refs.ConnRef,
		TurnRef:     refs.TurnRef,
		ReplyRef:    refs.ReplyRef,
		PlayRef:     refs.PlayRef,
		IntendedSpeech: IntendedSpeechField{
			TaggedText: NewTaggedTextOK(intendedText),
			Source:     IntendedSourceCaptionOnly,
		},
		ProviderOutputTranscript: providerTranscript,
		BrowserPlaybackStatus: PlaybackStatus{
			CuePlayback:         PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonNoCueEmitted},
			SpeechPlayback:      PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: speechSkipReason},
			PlaybackAckReceived: false,
		},
	})
}

func (s *Session) recordDebugReconnectResumeLocked(pb *activePlaybackState) {
	if !s.debugCaptureActiveLocked() || pb == nil {
		return
	}
	msgID := firstID(pb.MessageIDs)
	refs := s.resolveDebugRefsLocked("", msgID)
	s.emitDebugEventLocked(TurnCaptureEvent{
		EntryKind:  DebugEntryReconnectResume,
		MessageID:  msgID,
		PlaybackID: pb.PlaybackID,
		Generation: pb.Generation,
		ConnRef:    refs.ConnRef,
		TurnRef:    refs.TurnRef,
		ReplyRef:   refs.ReplyRef,
		PlayRef:    refs.PlayRef,
		IntendedSpeech: IntendedSpeechField{
			TaggedText: NewTaggedTextOK(pb.CaptionText),
			Source:     IntendedSourceSynthesisInput,
		},
		ProviderOutputTranscript: BuildProviderOutputTranscript(
			"",
			false,
			VerifyOutcomeSkipped,
			InvariantOverrideNone,
			s.providerFamilyLocked(),
			DebugReasonNotApplicable,
		),
		BrowserPlaybackStatus: PlaybackStatus{
			CuePlayback:         PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonNoCueEmitted},
			SpeechPlayback:      PlaybackOutcome{Status: PlaybackStatusOK, Reason: DebugReasonPendingAck},
			PlaybackAckReceived: false,
		},
	})
}

func (s *Session) recordDebugPlaybackAckLocked(playbackID string, status PlaybackOutcomeStatus, reason string, ackReceived bool) {
	if !s.debugCaptureActiveLocked() || playbackID == "" {
		return
	}
	s.debugSink.UpdatePlaybackStatus(playbackID, PlaybackStatus{
		CuePlayback:         PlaybackOutcome{Status: PlaybackStatusUnavailable},
		SpeechPlayback:      PlaybackOutcome{Status: status, Reason: reason},
		PlaybackAckReceived: ackReceived,
	})
}

func (s *Session) recordDebugOfferOutcomeLocked(
	kind PlaybackKind,
	messageID string,
	intendedText string,
	rawTranscript string,
	hasTranscriptSupport bool,
	verifyOutcome VerifyOutcome,
	speechStatus PlaybackOutcome,
	playbackID string,
	generation uint64,
	opGen uint64,
) {
	if !s.debugCaptureActiveLocked() {
		return
	}
	entryKind := DebugEntryCatchupOffer
	if kind == PlaybackKindRemainderOffer {
		entryKind = DebugEntryRemainderOffer
	}
	refs := s.resolveDebugRefsLocked("", messageID)
	s.emitDebugEventLocked(TurnCaptureEvent{
		EntryKind:  entryKind,
		CaptureGen: opGen,
		MessageID:  messageID,
		PlaybackID: playbackID,
		Generation: generation,
		ConnRef:    refs.ConnRef,
		TurnRef:    refs.TurnRef,
		ReplyRef:   refs.ReplyRef,
		PlayRef:    refs.PlayRef,
		IntendedSpeech: IntendedSpeechField{
			TaggedText: NewTaggedTextOK(intendedText),
			Source:     IntendedSourceSynthesisInput,
		},
		ProviderOutputTranscript: BuildProviderOutputTranscript(
			rawTranscript,
			hasTranscriptSupport,
			verifyOutcome,
			InvariantOverrideNone,
			s.providerFamilyLocked(),
			DebugReasonProviderUnsupported,
		),
		BrowserPlaybackStatus: PlaybackStatus{
			CuePlayback:         PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonNoCueEmitted},
			SpeechPlayback:      speechStatus,
			PlaybackAckReceived: false,
		},
	})
}
