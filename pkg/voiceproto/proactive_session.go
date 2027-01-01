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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// ProactiveAckEvent reports a terminal playback outcome (completed or
// interrupted) for a spoken proactive update or digest offer so the Hub
// scheduler can settle the update and voice_playback_attempts rows outside
// Session's mutex.
type ProactiveAckEvent struct {
	UpdateID string
	Kind     PlaybackKind
	Status   PlaybackAckStatus
	Reason   string
}

// ProactiveForegroundState is a snapshot of the session's live foreground,
// visibility, audio-readiness, and hesitation state used by the Hub proactive
// speech scheduler to enforce the 1.5s post-foreground quiet gate.
type ProactiveForegroundState struct {
	Connected                    bool
	ProactiveGranted             bool
	ProactiveCatchupRecapGranted bool
	Epoch                        uint64
	Presence                     PresenceState
	Visible                      bool
	AudioReady                   bool
	UserHesitating               bool
	ForegroundBusy               bool
	NonProactiveForegroundBusy   bool
	ForegroundClearAt            time.Time
	LastActivity                 time.Time
	// ReadinessRequired is true when app_readiness_v1 is negotiated and the
	// client reports mic off: freshness then comes only from LastReadiness.
	ReadinessRequired bool
	// LastReadiness is the Hub receipt time of the latest valid positive
	// app.readiness for the current epoch (zero when none or invalidated).
	LastReadiness time.Time
}

// ProactiveSpeechOutcome classifies the outcome of attempting to synthesize
// and release a proactive update speech stream on a Session.
type ProactiveSpeechOutcome int

const (
	ProactiveSpeechStarted ProactiveSpeechOutcome = iota
	ProactiveSpeechSkippedBusy
	ProactiveSpeechInterrupted
	ProactiveSpeechInterruptedAfterClaim
	ProactiveSpeechSynthFailed
	ProactiveSpeechVerifyRejected
	ProactiveSpeechClaimRejected
)

// SetProactiveAllowed records whether the Hub permits granting the "proactive"
// capability on this session (gated behind hub.voice_mode via
// proactiveSpeechExperimentEnabled).
func (s *Session) SetProactiveAllowed(allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proactiveAllowed = allowed
}

// ProactiveNegotiated reports whether the "proactive" capability was granted
// for the current session epoch over SubprotocolV1Ext.
func (s *Session) ProactiveNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proactiveNegotiated
}

// AppReadinessNegotiated reports whether app_readiness_v1 was granted for the
// current session epoch.
func (s *Session) AppReadinessNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appReadinessV1
}

// AppReadinessAckNegotiated reports whether app_readiness_ack_v1 was granted
// for the current connected session epoch over SubprotocolV1Ext with
// CapabilityProactive and CapabilityAppReadinessV1 negotiated. Cleared on
// disconnect and renegotiated on every session.hello.
func (s *Session) AppReadinessAckNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && s.reconciled && s.appReadinessAckV1
}

// ProactiveCatchupRecapNegotiated reports whether proactive_catchup_recap_v1
// was granted for the current connected session epoch over SubprotocolV1Ext
// with CapabilityProactive negotiated. It is cleared on disconnect and
// renegotiated on every session.hello (no sticky grant across reconnect).
func (s *Session) ProactiveCatchupRecapNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && s.reconciled && s.proactiveCatchupRecapV1
}

// DrainProactiveAcks returns and clears pending proactive playback settlement
// events accumulated since the previous drain.
func (s *Session) DrainProactiveAcks() []ProactiveAckEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingProactiveAcks) == 0 {
		return nil
	}
	out := make([]ProactiveAckEvent, len(s.pendingProactiveAcks))
	copy(out, s.pendingProactiveAcks)
	s.pendingProactiveAcks = nil
	return out
}

// hasLiveDraftLocked reports whether the session holds an active, unexpired
// draft according to the authoritative session clock. It never mutates,
// cancels, or sends the draft.
func (s *Session) hasLiveDraftLocked() bool {
	if s.drafts == nil || s.drafts.activeID == "" {
		return false
	}
	d, ok := s.drafts.drafts[s.drafts.activeID]
	if !ok || d.State != DraftStateDraft {
		return false
	}
	return s.clock().Before(d.ExpiresAt)
}

// hasActiveConfirmationLocked reports whether any confirmation window
// (live send draft, pending spoken confirmation, or active Inbox read
// confirmation) is currently open on the session.
func (s *Session) hasActiveConfirmationLocked() bool {
	if s.hasLiveDraftLocked() {
		return true
	}
	if s.spokenConfirm != nil && s.spokenConfirm.pending != nil {
		return true
	}
	if s.hasActivePendingInboxConfirmLocked() {
		return true
	}
	if s.hasActiveSummaryClarifyLocked() {
		return true
	}
	return false
}

// isForegroundBusyLocked reports whether any foreground user exchange, capture,
// playback, synthesis, queued turn, pending confirmation/draft, or mid-sentence
// hesitation is currently active on the session.
func (s *Session) isForegroundBusyLocked() bool {
	if s.inFlightTurnID != 0 || len(s.turnQueue) > 0 || s.activeInput != nil {
		return true
	}
	if s.activePlayback != nil || s.activeSynthID != 0 || s.pendingCardPlay != nil || s.activeCardPlay != nil ||
		s.pendingReplyPlay != nil || s.activeReplyPlay != nil {
		return true
	}
	if s.talking || s.userHesitating {
		return true
	}
	if s.hasActiveConfirmationLocked() {
		return true
	}
	return false
}

// isNonProactiveForegroundBusyLocked reports whether any non-proactive
// foreground activity (user turn, capture, reply/receipt/card playback,
// non-proactive synthesis, talking, hesitation, or active confirmation/draft)
// is active. Used by explicit manual Play to allow superseding another
// proactive update or digest after validation without ever interrupting a
// foreground user turn.
func (s *Session) isNonProactiveForegroundBusyLocked() bool {
	if s.inFlightTurnID != 0 || len(s.turnQueue) > 0 || s.activeInput != nil {
		return true
	}
	if s.pendingCardPlay != nil || s.activeCardPlay != nil {
		return true
	}
	if s.activePlayback != nil &&
		s.activePlayback.Kind != PlaybackKindProactiveUpdate &&
		s.activePlayback.Kind != PlaybackKindProactiveDigest {
		return true
	}
	if s.activeSynthID != 0 && !s.activeProactiveSynth {
		return true
	}
	if s.talking || s.userHesitating {
		return true
	}
	if s.hasActiveConfirmationLocked() {
		return true
	}
	return false
}

func (s *Session) refreshForegroundClearLocked() {
	if !s.connected || !s.reconciled || !s.userPresent || s.inBackground || !s.visible || !s.audioReady || s.isForegroundBusyLocked() {
		s.foregroundClearAt = time.Time{}
		return
	}
	if s.foregroundClearAt.IsZero() {
		s.foregroundClearAt = s.clock()
	}
}

func (s *Session) presenceStateLocked() PresenceState {
	switch {
	case !s.userPresent:
		return PresenceAway
	case s.inBackground:
		return PresenceBackground
	case s.talking:
		return PresenceTalking
	default:
		return PresenceActive
	}
}

// ProactiveForegroundSnapshot returns a consistent snapshot of the session's
// foreground and readiness state for the proactive speech scheduler.
func (s *Session) ProactiveForegroundSnapshot() ProactiveForegroundState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshForegroundClearLocked()
	return ProactiveForegroundState{
		Connected:                    s.connected && s.reconciled,
		ProactiveGranted:             s.proactiveNegotiated,
		ProactiveCatchupRecapGranted: s.connected && s.reconciled && s.proactiveCatchupRecapV1,
		Epoch:                        s.epoch,
		Presence:                     s.presenceStateLocked(),
		Visible:                      s.visible,
		AudioReady:                   s.audioReady,
		UserHesitating:               s.userHesitating,
		ForegroundBusy:               s.isForegroundBusyLocked(),
		NonProactiveForegroundBusy:   s.isNonProactiveForegroundBusyLocked(),
		ForegroundClearAt:            s.foregroundClearAt,
		LastActivity:                 s.lastActivity,
		ReadinessRequired:            s.appReadinessV1 && s.micState == MicStateOff,
		LastReadiness:                s.lastReadiness,
	}
}

// EmitProactiveCard queues a proactive.card control frame when connected.
func (s *Session) EmitProactiveCard(card ProactiveCardMessage) error {
	s.mu.Lock()
	if !s.connected || !s.reconciled {
		s.mu.Unlock()
		return errors.New("session not connected")
	}
	card.V = ProtocolVersion
	card.Type = TypeProactiveCard
	card.Epoch = s.epoch
	err := s.emitMessageLocked(card)
	notify := s.onOutboundReady
	s.mu.Unlock()
	if err == nil && notify != nil {
		notify()
	}
	return err
}

// EmitProactiveDigest queues a proactive.digest control frame when connected.
func (s *Session) EmitProactiveDigest(digest ProactiveDigestMessage) error {
	s.mu.Lock()
	if !s.connected || !s.reconciled {
		s.mu.Unlock()
		return errors.New("session not connected")
	}
	digest.V = ProtocolVersion
	digest.Type = TypeProactiveDigest
	digest.Epoch = s.epoch
	err := s.emitMessageLocked(digest)
	notify := s.onOutboundReady
	s.mu.Unlock()
	if err == nil && notify != nil {
		notify()
	}
	return err
}

// EmitProactiveAudioUnavailable emits a single display-only "Audio unavailable."
// status span with no playback ID when eligible proactive speech fails
// synthesis or transcript verification (#13056). When expectedEpoch > 0,
// emission is fenced to that originating session epoch so a reconnect before
// emission never leaks a stale status onto a newer epoch. Never mutates update
// status.
func (s *Session) EmitProactiveAudioUnavailable(expectedEpoch uint64) {
	s.mu.Lock()
	if !s.connected || !s.reconciled || (expectedEpoch > 0 && s.epoch != expectedEpoch) {
		s.mu.Unlock()
		return
	}
	s.emitAudioUnavailableStatusLocked("", "")
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// CancelProactiveSpeech cancels only an in-flight proactive synthesis or an
// active proactive playback stream (PlaybackKindProactiveUpdate /
// PlaybackKindProactiveDigest), leaving normal foreground replies, receipts,
// and cues untouched.
func (s *Session) CancelProactiveSpeech(reason string) {
	s.mu.Lock()
	isProactivePlayback := s.activePlayback != nil &&
		(s.activePlayback.Kind == PlaybackKindProactiveUpdate || s.activePlayback.Kind == PlaybackKindProactiveDigest)
	if !s.activeProactiveSynth && !isProactivePlayback {
		s.mu.Unlock()
		return
	}
	s.outputFence++
	if s.activeProactiveSynth {
		s.cancelInFlightSynthLocked()
	}
	if isProactivePlayback {
		s.stopActivePlaybackLocked(stopPlaybackOptions{
			emitCancel:     true,
			cancelMessage:  reason,
			timelineDetail: reason,
			replyState:     CardPlaybackInterrupted,
			hasRemainder:   false,
			emitCard:       false,
		})
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// SpeakProactiveUpdate runs the tool-free verified speech path for a single
// proactive update:
//  1. Synthesizes speech with SynthesisPurposeProactiveUpdate through
//     SynthesizeSpeechWithTranscript and verifies transcript fail-closed via
//     speech.VerifyTranscript (zero frames released on failure or rejection).
//  2. Re-verifies foreground clear & visibility, then invokes onBeforeFrames
//     (which atomically commits ClaimForSpeech: VerifyLeaseInTx + rate budget
//     + voice_playback_attempts + delivery_status='claiming' BEFORE any frames
//     are written).
//  3. Emits caption.update (Caption == Spoken), playback.start
//     (PlaybackKindProactiveUpdate), and pumps audio frames.
func (s *Session) SpeakProactiveUpdate(
	ctx context.Context,
	updateID string,
	rendition speech.Rendition,
	onBeforeFrames func(ctx context.Context) error,
) (ProactiveSpeechOutcome, error) {
	refID := "proactive_" + updateID

	s.mu.Lock()
	if !s.connected || !s.reconciled || !s.canEmitAudioLocked() || !s.visible || !s.audioReady || s.isForegroundBusyLocked() {
		s.mu.Unlock()
		return ProactiveSpeechSkippedBusy, nil
	}
	startEpoch := s.epoch
	startFence := s.outputFence
	s.activeProactiveSynth = true

	synthCtx := WithSynthesisPurpose(ctx, SynthesisPurposeProactiveUpdate)
	frames, transcript, checked, err := s.synthesizeVerifiedLocked(synthCtx, refID, rendition.Spoken, 3, true)
	s.activeProactiveSynth = false
	if errors.Is(err, errPlaybackSuperseded) {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechInterrupted, nil
	}
	if err != nil {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechSynthFailed, err
	}
	if !checked || speech.VerifyTranscript(rendition.Spoken, transcript) != speech.VerifyOK {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechVerifyRejected, nil
	}
	// Re-check foreground/visibility before committing the durable claim.
	if !s.connected || !s.reconciled || s.epoch != startEpoch || s.outputFence != startFence ||
		!s.canEmitAudioLocked() || !s.visible || !s.audioReady || s.isForegroundBusyLocked() {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechInterrupted, nil
	}
	provider := s.provider
	s.mu.Unlock()

	// Record before frames: atomic ClaimForSpeech + live source access check.
	if onBeforeFrames != nil {
		if err := onBeforeFrames(ctx); err != nil {
			discardLocalSpeech(provider, refID)
			return ProactiveSpeechClaimRejected, err
		}
	}

	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != startEpoch || s.outputFence != startFence ||
		!s.canEmitAudioLocked() || !s.visible || !s.audioReady || s.isForegroundBusyLocked() {
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechInterruptedAfterClaim, nil
	}

	captionText := speech.StripPrivate(rendition.Caption)
	if captionText == "" {
		captionText = speech.StripPrivate(rendition.Spoken)
	}
	if err := s.beginPlaybackWithFramesLocked(PlaybackKindProactiveUpdate, []string{updateID}, captionText, frames, captionCorrelation{}); err != nil {
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechInterruptedAfterClaim, err
	}
	s.refreshForegroundClearLocked()
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return ProactiveSpeechStarted, nil
}

// SpeakProactiveDigestOffer runs the tool-free verified speech path for a
// single grouped catch-up digest offer (ptone/scion#12549 §4.4):
//  1. Synthesizes speech.ProactiveDigestOffer(count, projectCount) with
//     SynthesisPurposeProactiveUpdate and verifies transcript fail-closed via
//     speech.VerifyTranscript (zero frames released on failure or rejection).
//  2. Re-verifies foreground clear & visibility, then invokes onBeforeFrames
//     (which atomically claims 1 digest_offer rate slot under #12550's lease
//     and records a voice_playback_attempts row BEFORE any frames are written).
//  3. Emits proactive.digest, caption.update (Caption == Spoken),
//     playback.start (PlaybackKindProactiveDigest), pumps audio frames, and
//     records activeDigestOffer with a bounded TTL on Session.
func (s *Session) SpeakProactiveDigestOffer(
	ctx context.Context,
	digest ProactiveDigestMessage,
	items []ProactiveUpdateRef,
	onBeforeFrames func(ctx context.Context) error,
) (ProactiveSpeechOutcome, error) {
	rendition := speech.ProactiveDigestOffer(digest.UpdateCount, digest.ProjectCount)
	refID := "proactive_digest_" + digest.DigestID

	s.mu.Lock()
	if !s.connected || !s.reconciled || !s.canEmitAudioLocked() || !s.visible || !s.audioReady || s.isForegroundBusyLocked() {
		s.mu.Unlock()
		return ProactiveSpeechSkippedBusy, nil
	}
	startEpoch := s.epoch
	startFence := s.outputFence
	s.activeProactiveSynth = true

	synthCtx := WithSynthesisPurpose(ctx, SynthesisPurposeProactiveUpdate)
	frames, transcript, checked, err := s.synthesizeVerifiedLocked(synthCtx, refID, rendition.Spoken, 3, true)
	s.activeProactiveSynth = false
	if errors.Is(err, errPlaybackSuperseded) {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechInterrupted, nil
	}
	if err != nil {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechSynthFailed, err
	}
	if !checked || speech.VerifyTranscript(rendition.Spoken, transcript) != speech.VerifyOK {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechVerifyRejected, nil
	}
	if !s.connected || !s.reconciled || s.epoch != startEpoch || s.outputFence != startFence ||
		!s.canEmitAudioLocked() || !s.visible || !s.audioReady || s.isForegroundBusyLocked() {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechInterrupted, nil
	}
	provider := s.provider
	s.mu.Unlock()

	if onBeforeFrames != nil {
		if err := onBeforeFrames(ctx); err != nil {
			discardLocalSpeech(provider, refID)
			return ProactiveSpeechClaimRejected, err
		}
	}

	s.mu.Lock()
	if !s.connected || !s.reconciled || s.epoch != startEpoch || s.outputFence != startFence ||
		!s.canEmitAudioLocked() || !s.visible || !s.audioReady || s.isForegroundBusyLocked() {
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechInterruptedAfterClaim, nil
	}

	captionText := speech.StripPrivate(rendition.Caption)
	if captionText == "" {
		captionText = speech.StripPrivate(rendition.Spoken)
	}
	digest.V = ProtocolVersion
	digest.Type = TypeProactiveDigest
	digest.Epoch = s.epoch
	digest.Prompt = captionText
	_ = s.emitMessageLocked(digest)

	if err := s.beginPlaybackWithFramesLocked(PlaybackKindProactiveDigest, []string{digest.DigestID}, captionText, frames, captionCorrelation{}); err != nil {
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return ProactiveSpeechInterruptedAfterClaim, nil
	}
	itemsCopy := make([]ProactiveUpdateRef, len(items))
	copy(itemsCopy, items)
	s.activeDigestOffer = &ProactiveDigestOfferRef{
		DigestID:  digest.DigestID,
		Items:     itemsCopy,
		OfferedAt: s.clock().UTC(),
	}
	s.refreshForegroundClearLocked()
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return ProactiveSpeechStarted, nil
}
