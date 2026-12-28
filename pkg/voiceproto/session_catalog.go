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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// CatalogDiagnostics holds content-free counters separating disabled reads,
// rejected model responses, source mismatches, transient read errors, local
// help answers, and audio-only unverified source reads.
type CatalogDiagnostics struct {
	DisabledReads             int
	RejectedModelResponses    int
	SourceMismatchRejections  int
	TransientReadErrors       int
	LocalHelpAnswers          int
	AudioOnlyUnverifiedSource int
}

// CatalogDiagnostics returns a thread-safe snapshot of content-free catalog
// and outcome diagnostic counters for this session.
func (s *Session) CatalogDiagnostics() CatalogDiagnostics {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.catalogDiag
}

// CatalogSnapshot returns the current immutable session capability Snapshot.
func (s *Session) CatalogSnapshot() catalog.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveCatalogLocked()
}

// RefreshCatalog atomically updates the session's capability Snapshot if
// facts.Revision is strictly newer than the current revision. Returns true
// when applied. When connected with help_catalog_v1 negotiated, emits a
// session.help push frame and notifies the provider if it implements
// CatalogRefresher.
func (s *Session) RefreshCatalog(facts catalog.SessionFacts) bool {
	s.mu.Lock()
	if s.hasCatalog && facts.Revision <= s.catalog.Revision {
		s.mu.Unlock()
		return false
	}
	if facts.Revision == 0 {
		facts.Revision = s.catalog.Revision + 1
	}
	s.catalogFacts = facts
	s.hasCatalog = true
	snap := s.resolveCatalogLocked()
	var notify func()
	if s.connected && s.reconciled && s.helpCatalogV1 {
		_ = s.emitMessageLocked(SessionHelpMessage{
			V:     ProtocolVersion,
			Type:  TypeSessionHelp,
			Epoch: s.epoch,
			Help:  sessionHelpPayloadFromSnapshot(snap),
		})
		notify = s.onOutboundReady
	}
	prov := s.provider
	s.mu.Unlock()

	if cr, ok := prov.(CatalogRefresher); ok {
		cr.RefreshCatalog(snap)
	}
	if notify != nil {
		notify()
	}
	return true
}

func (s *Session) authorizedAgentCountLocked() int {
	n := 0
	for _, a := range s.directory {
		if a.Allowed {
			n++
		}
	}
	return n
}

func (s *Session) resolveCatalogLocked() catalog.Snapshot {
	facts := s.catalogFacts
	if !s.hasCatalog {
		facts = catalog.SessionFacts{
			Revision:                      1,
			RecallEnabled:                 s.recall.enabled || s.recallAllowed,
			ProjectCountReadAvailable:     s.recall.enabled || s.recallAllowed,
			MemoryEnabled:                 s.memoryAllowed,
			MemorySnapshotLoaded:          len(s.memorySnapshot.Entries) > 0,
			EnforcePreSendGround:          s.enforcePreSendGround,
			AuthorizedAgentCount:          s.authorizedAgentCountLocked(),
			ProviderSupportsRecall:        s.recall.enabled || s.recallAllowed,
			ProviderSupportsMemoryContext: s.memoryAllowed,
			ProviderSupportsListMemory:    s.memoryAllowed,
			ProviderSupportsProposeMemory: s.memoryAllowed,
			ClientSupportsDraft:           s.draftNegotiated,
			ClientSupportsRecall:          s.recall.enabled || s.recallNegotiated,
			ClientSupportsDirect:          s.directAnswers,
			ClientSupportsMemory:          s.memoryNegotiated,
			ClientSupportsHelpCatalog:     s.helpCatalogV1,
		}
	} else {
		// Intersect Hub facts with live session state on connect/reconnect.
		if s.connected {
			facts.ClientSupportsDraft = s.draftNegotiated
			facts.ClientSupportsRecall = s.recall.enabled || s.recallNegotiated
			facts.ClientSupportsDirect = s.directAnswers
			facts.ClientSupportsMemory = s.memoryNegotiated
			facts.ClientSupportsHelpCatalog = s.helpCatalogV1
		}
		if len(s.visibleAnswers) > 0 {
			facts.HasPreviousVisibleAnswer = true
		}
	}
	s.catalog = catalog.Resolve(facts)
	return s.catalog
}

func (s *Session) effectiveCatalogLocked() catalog.Snapshot {
	if s.hasCatalog {
		// Keep HasPreviousVisibleAnswer accurate as answers accumulate in session.
		if len(s.visibleAnswers) > 0 && !s.catalog.AllowsTask(catalog.TaskPreviousAnswer) {
			facts := s.catalogFacts
			facts.HasPreviousVisibleAnswer = true
			return catalog.Resolve(facts)
		}
		return s.catalog
	}
	return s.resolveCatalogLocked()
}

func sessionHelpPayloadFromSnapshot(snap catalog.Snapshot) SessionHelpPayload {
	webItems := snap.WebHelpItems()
	items := make([]SessionHelpItem, 0, len(webItems))
	for _, it := range webItems {
		items = append(items, SessionHelpItem{
			TaskID:     it.TaskID,
			Label:      it.Label,
			ExampleAsk: it.ExampleAsk,
		})
	}
	return SessionHelpPayload{
		Revision: snap.Revision,
		Status:   snap.WebHelpStatus(),
		Items:    items,
		Boundary: snap.WebHelpBoundary(),
	}
}

func unavailableTextForKind(k recall.Kind) string {
	switch k {
	case recall.KindInbox:
		return catalog.CanonicalInboxUnavailableText
	case recall.KindProjects:
		return ProjectCountUnavailableText
	default:
		return DirectLimitationText
	}
}

// requiresExactDirectVerification reports whether a direct outcome is a
// clarification, refusal, or limitation line whose spoken audio must match its
// authorized caption verbatim before any frame is released. Ordinary answers
// (DirectOutcomeAnswer) are intentionally excluded so normal answer speech and
// cached provider audio are preserved unchanged.
func requiresExactDirectVerification(kind DirectOutcomeKind) bool {
	switch kind {
	case DirectOutcomeClarification,
		DirectOutcomeLimitation,
		DirectOutcomeUnsupported,
		DirectOutcomeUnavailable,
		DirectOutcomeUnverifiable:
		return true
	default:
		return false
	}
}

// emitLocalDirectOutcomeLocked emits a Hub-authored direct outcome (such as
// prepared spoken help or a rejected memory proposal) through the normal
// direct-answer speech/caption pipeline. Caller holds s.mu; releases s.mu
// before returning.
func (s *Session) emitLocalDirectOutcomeLocked(
	turnCtx context.Context,
	provider Provider,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	direct DirectOutcome,
	skipRecord bool,
) error {
	pbKind := PlaybackKindReceipt
	if direct.Kind == DirectOutcomeClarification {
		pbKind = PlaybackKindClarification
	}
	if !s.speechAllowedForTurnLocked() {
		discardLocalSpeech(provider, in.UtteranceID)
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
		s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, "", false, DebugReasonTextOnlyFallback)
		s.mu.Unlock()
		return nil
	}
	clarifyCtx := WithSynthesisPurpose(turnCtx, SynthesisPurposeClarification)
	verifyExact := requiresExactDirectVerification(direct.Kind)
	frames, directTranscript, checked, synthErr := s.synthesizeVerifiedLocked(clarifyCtx, in.UtteranceID, direct.Text, 4, verifyExact)
	if synthErr != nil {
		discardLocalSpeech(provider, in.UtteranceID)
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_local_direct_caption")
			s.mu.Unlock()
			return nil
		}
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
		if verifyExact && (!errors.Is(synthErr, errPlaybackSuperseded) || errors.Is(synthErr, errPlaybackGateDenied)) && s.canEmitAudioLocked() && s.activePlayback == nil {
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "local_direct_synthesis_failed")
			s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
		}
		s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, "", false, DebugReasonTextOnlyFallback)
		s.mu.Unlock()
		return nil
	}
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_local_direct_synthesis")
		s.mu.Unlock()
		return nil
	}
	if !s.canEmitAudioLocked() || s.activePlayback != nil {
		discardLocalSpeech(provider, in.UtteranceID)
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
		s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, directTranscript, false, DebugReasonTextOnlyFallback)
		s.mu.Unlock()
		return nil
	}
	if verifyExact && (!checked || speech.VerifyExactTranscript(direct.Text, directTranscript) != speech.VerifyOK) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "local_direct_speech_unverified")
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
		s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
		s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, directTranscript, false, DebugReasonTextOnlyFallback)
		s.mu.Unlock()
		return nil
	}
	directCorr := captionCorrelation{
		UtteranceID:       in.UtteranceID,
		OutcomeKind:       direct.Kind,
		SkipVisibleRecord: skipRecord,
	}
	if err := s.beginPlaybackWithFramesLocked(pbKind, nil, direct.Text, frames, directCorr); err != nil {
		discardLocalSpeech(provider, in.UtteranceID)
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
		if verifyExact && s.canEmitAudioLocked() && s.activePlayback == nil {
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "local_direct_playback_failed")
			s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
		}
		s.mu.Unlock()
		return nil
	}
	directCorr.RequestID = in.RequestID
	s.recordDebugPlaybackStartedLocked(pbKind, nil, direct.Text, directTranscript, directCorr, debugPlaybackMeta{
		entryKind:             DebugEntryDirectClarification,
		turnID:                turnID,
		rawProviderTranscript: directTranscript,
		hasRawTranscript:      directTranscript != "",
	})
	s.mu.Unlock()
	return nil
}

// handleHelpIntentLocked renders Hub-owned prepared help from s.catalog,
// records content-free diagnostics, and emits it with zero extra planning
// turns, zero reads, zero sends, and zero drafts. Caller holds s.mu and
// returns with s.mu released.
func (s *Session) handleHelpIntentLocked(
	turnCtx context.Context,
	provider Provider,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	negative bool,
) error {
	snap := s.effectiveCatalogLocked()
	text := catalog.RenderSpokenHelp(snap, negative)
	s.catalogDiag.LocalHelpAnswers++
	mode := "positive"
	if negative {
		mode = "negative"
	}
	s.recordTimelineLocked(TimelineHelpAnswered, s.generation, "", "", fmt.Sprintf("mode=%s rev=%d", mode, snap.Revision))
	return s.emitLocalDirectOutcomeLocked(
		turnCtx,
		provider,
		in,
		turnEpoch,
		turnID,
		DirectOutcome{Kind: DirectOutcomeAnswer, Text: text},
		true,
	)
}
