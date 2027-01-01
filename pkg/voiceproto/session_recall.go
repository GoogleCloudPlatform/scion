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
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// RecallProvider is the optional Provider capability for the read-only recall
// round trip. A provider that does not implement it is never given the
// read_context tool, so a Session never sees a ReadCall from it.
//
// RespondToRead returns the facts to the model as the tool response and
// collects the spoken answer. The answer turn runs with tools disabled: any
// tool call during it is ErrUnexpectedToolCall. Provider audio, when produced,
// is cached under providerToolCallID for SynthesizeSpeech.
type RecallProvider interface {
	Provider
	RespondToRead(ctx context.Context, providerToolCallID string, facts recall.Facts) (SpokenResponse, error)
}

// Recaller is the Hub-side read seam a Session uses for recall. Read builds
// facts from durable records, re-authorized per item. CheckAccess re-authorizes
// the cited sources immediately before playback. Neither method may write.
type Recaller interface {
	Read(ctx context.Context, q recall.Query) (recall.Facts, error)
	// CheckAccess reports whether every cited fact is still readable by the
	// caller. An error or false suppresses the answer.
	CheckAccess(ctx context.Context, facts []recall.Fact) (bool, error)
}

// MemoryAwareRecaller is an optional extension of Recaller implemented by Hub
// recallers that resolve personal memory aliases ahead of live directory
// lookup. It returns only the memory entries that actually participated in
// resolving the query (never preloaded-but-unused startup entries).
type MemoryAwareRecaller interface {
	ReadWithMemory(ctx context.Context, q recall.Query) (facts recall.Facts, used []memory.UsedRef, usedEntries []memory.HydratedEntry, memoryVersion int64, err error)
}

// Deterministic recall captions. They use only Hub data and never claim a send.
const (
	RecallUnavailableText   = "I couldn't check that right now."
	RecallEmptyText         = "I don't have a reply I can share for that."
	RecallTimeoutText       = "Couldn't check the Hub right now."
	RecallAccessChangedText = "That source is no longer available to you."
	RecallNeedsTargetText   = "Which agent do you mean?"
	// RecallIncompleteRecapText is the Hub-authored clarification spoken when
	// an interrupted catch-up recap was never confirmed presented and the user
	// refers to an item by ordinal or unqualified follow-up.
	RecallIncompleteRecapText = "The catch-up recap didn't finish, so I'm not sure which reply you mean. Which agent's reply would you like?"
	// IncompleteRecapClarifyReason marks a StatusNeedsTarget pre-resolved fact
	// produced for an unconfirmed interrupted catch-up recap.
	IncompleteRecapClarifyReason = "incomplete_recap"
)

// Recall defaults.
const (
	DefaultRecallReadTimeout   = 3 * time.Second
	DefaultRecallCheckingDelay = 300 * time.Millisecond
	// DefaultRecallReadsPerMinute bounds recall reads per session so a model
	// cannot be used to scrape history.
	DefaultRecallReadsPerMinute = 10
	// maxAnswerRecords bounds server-held ask_update destination records per
	// session.
	maxAnswerRecords = 32
)

type answerRecordState string

const (
	answerRecordIdle      answerRecordState = "idle"
	answerRecordSending   answerRecordState = "sending"
	answerRecordCompleted answerRecordState = "completed"
)

// answerRecord holds the server-authoritative destination and idempotency state
// for one answer.source ask_update action. Clients send only action_id; the
// Hub never accepts a destination or message_id from the client.
type answerRecord struct {
	ActionID         string
	UtteranceID      string
	RequestID        string
	AgentID          string
	Fingerprint      string
	Label            string
	State            answerRecordState
	ToolResult       *ToolResultMessage
	CaptionText      string
	LastEmittedEpoch uint64
}

type recallState struct {
	recaller Recaller
	enabled  bool
	// kinds is the explicit set of read kinds the Hub enabled for this
	// session; nil with enabled set means the four legacy kinds.
	kinds               []recall.Kind
	readTimeout         time.Duration
	checkingDelay       time.Duration
	readsPerMin         int
	reads               []time.Time
	nextActionSeq       uint64
	answers             map[string]*answerRecord
	answerOrder         []string
	focus               *focusedAnswer
	pendingInboxConfirm *pendingInboxConfirm
	fallbackObserver    func(recall.FallbackReason)
	fallbacks           recall.FallbackCounters
	// focusRefusedEpoch is the connection epoch in which an explicit focus
	// selection was last refused, or 0. See noteFocusRefusedLocked.
	focusRefusedEpoch uint64
	// incompleteRecapEpoch is the connection epoch in which a grouped catch-up
	// recap started playback without yet being confirmed presented, or 0.
	incompleteRecapEpoch uint64
}

// SetRecall installs the Hub read seam and records whether the connection
// negotiated SubprotocolV1Recall. Without negotiation a stray read_context call
// is answered with a deterministic unavailable caption and no read.
func (s *Session) SetRecall(r Recaller, negotiated bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recall.recaller = r
	s.recall.enabled = negotiated
}

// SetReadKinds records which read_context kinds the Hub enabled for this
// session. A nil set with recall negotiated means the four legacy kinds.
// KindInbox additionally needs the connection's inbox_read_v1 negotiation
// (see allowedReadKindsLocked), so a stale or hostile set can never enable an
// Inbox read for a client that did not ask for it.
func (s *Session) SetReadKinds(kinds []recall.Kind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recall.kinds = append([]recall.Kind(nil), kinds...)
}

// allowedReadKindsLocked is the live set of kinds this connection may read.
func (s *Session) allowedReadKindsLocked() []recall.Kind {
	kinds := recall.EffectiveKinds(s.recall.enabled, s.recall.kinds)
	if s.inboxReadV1 {
		return kinds
	}
	out := kinds[:0:0]
	for _, k := range kinds {
		if k != recall.KindInbox {
			out = append(out, k)
		}
	}
	return out
}

// InboxReadNegotiated reports whether this connection negotiated
// inbox_read_v1 and the Hub enabled the inbox kind.
func (s *Session) InboxReadNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return recall.HasKind(s.allowedReadKindsLocked(), recall.KindInbox)
}

// SetRecallTuning overrides the read timeout and the delay before a checking
// state is shown. Non-positive values keep the current setting, except that
// checkingDelay < 0 shows checking immediately.
func (s *Session) SetRecallTuning(readTimeout, checkingDelay time.Duration, readsPerMinute int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if readTimeout > 0 {
		s.recall.readTimeout = readTimeout
	}
	if checkingDelay != 0 {
		s.recall.checkingDelay = checkingDelay
	}
	if readsPerMinute > 0 {
		s.recall.readsPerMin = readsPerMinute
	}
}

func (s *Session) allowRecallReadLocked() bool {
	limit := s.recall.readsPerMin
	if limit <= 0 {
		limit = DefaultRecallReadsPerMinute
	}
	now := s.clock()
	cutoff := now.Add(-time.Minute)
	kept := s.recall.reads[:0]
	for _, t := range s.recall.reads {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	s.recall.reads = kept
	if len(kept) >= limit {
		return false
	}
	s.recall.reads = append(s.recall.reads, now)
	return true
}

// recallOutcome is the decided presentation of one recall turn.
type recallOutcome struct {
	state          AnswerSourceState
	answerKind     AnswerKind
	text           string
	speak          bool
	frames         int
	cites          []recall.Fact
	askUpdate      *AnswerAskUpdate
	memoryUsed     []memory.UsedRef
	asOf           time.Time
	fallbackReason recall.FallbackReason
	reason         AnswerReason
	inbox          *recall.InboxSummary
}

// runRecallTurnLocked runs one bounded read round trip. It is entered with s.mu
// held and releases it before returning. It never calls the dispatcher and
// never writes Hub state: a read cannot send, ack, mark played or retry.
func (s *Session) runRecallTurnLocked(ctx context.Context, in *CommittedTurn, turnEpoch, turnID uint64, turnMemoryVersion int64, turnMemorySnap memory.MemorySnapshot, plan ProviderPlan) error {
	call := plan.ReadCall
	reqID := call.RequestID
	if reqID == "" {
		reqID = in.RequestID
	}
	if plan.ToolCall != nil || strings.TrimSpace(call.ProviderToolCallID) == "" {
		err := fmt.Errorf("%w: read call is exclusive with a send and needs a call id", ErrInvalidProviderResponse)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStagePlanning, "voice provider returned an invalid read request", true, reqID)
		s.mu.Unlock()
		return &ProviderStageError{Stage: ErrorStagePlanning, Err: err}
	}
	rp, isRecallProvider := s.provider.(RecallProvider)
	if !isRecallProvider {
		err := fmt.Errorf("%w: provider does not support recall", ErrInvalidProviderResponse)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStagePlanning, "voice provider returned an invalid read request", true, reqID)
		s.mu.Unlock()
		return &ProviderStageError{Stage: ErrorStagePlanning, Err: err}
	}
	recaller := s.recall.recaller
	enabled := s.recall.enabled
	allowedKinds := s.allowedReadKindsLocked()
	isInbox := isInboxCall(call)
	kindsOK := true
	for _, fr := range call.Args.Facts {
		if !recall.HasKind(allowedKinds, fr.Kind) {
			kindsOK = false
		}
	}
	// A trusted transcript that names Voice replies must not be answered from
	// the Inbox. Audio-only turns have no trusted transcript, so this cannot
	// detect that case; the answer is then labelled with its actual source.
	mismatch := isInbox && recall.TranscriptNamesVoiceReplies(in.Transcript)
	dispatcher := s.dispatcher
	memNegotiated := s.memoryNegotiated
	fallbackObserver := s.recall.fallbackObserver
	hasCatalog := s.hasCatalog
	helpCatalogV1 := s.helpCatalogV1
	catalogSnap := s.effectiveCatalogLocked()
	utteranceText := utteranceTextForTurn(in, plan)

	// Cross-source mismatch guard (Inbox vs. Voice replies) before any read.
	pendingLive := s.pendingCountLocked()
	action, mismatchText := catalog.ClassifySourceMismatchWithPending(utteranceText, call.Args.Facts, catalogSnap, pendingLive)
	isPendingQueue := action == catalog.SourceMismatchPendingQueueRecap ||
		action == catalog.SourceMismatchPendingQueueBare ||
		action == catalog.SourceMismatchPendingQueueMessages
	if !hasCatalog && !isPendingQueue && action != catalog.SourceMismatchRoutePendingReplies && action != catalog.SourceMismatchRejectInboxForSend && (action != catalog.SourceMismatchClarifyAmbiguous || pendingLive == 0) {
		// Without a session catalog only the pending-reply guards apply.
		action = catalog.SourceMismatchNone
	}
	switch action {
	case catalog.SourceMismatchPendingQueueRecap, catalog.SourceMismatchPendingQueueBare, catalog.SourceMismatchPendingQueueMessages:
		// The model proposed a read for a whole-queue pending ask: discard it
		// and speak the queue recap, count overview, or clarification with zero
		// reads and sends.
		s.catalogDiag.SourceMismatchRejections++
		ask := catalog.PendingQueuePlural
		switch action {
		case catalog.SourceMismatchPendingQueueBare:
			ask = catalog.PendingQueueBare
		case catalog.SourceMismatchPendingQueueMessages:
			ask = catalog.PendingQueueMessages
		}
		return s.handlePendingQueueAskLocked(ctx, s.provider, in, turnEpoch, turnID, reqID, ask, true)
	case catalog.SourceMismatchRoutePendingReplies:
		s.catalogDiag.SourceMismatchRejections++
		s.recordTimelineLocked(TimelineSourceMismatch, s.generation, "", "", string(action))
		if s.inFlightTurnID == turnID {
			s.inFlightTurnID = 0
			s.inFlightCancel = nil
		}
		if s.catchupRecapV1 && s.canEmitAudioLocked() && s.activePlayback == nil && len(s.eligibleCatchupRecapRecordsLocked()) >= 2 {
			// Speak the grouped Live recap: no Inbox read, no send.
			s.startForegroundGroupedCatchupLocked(ctx)
		} else {
			s.emitRecallTerminalLocked(in.UtteranceID, reqID, AnswerSourceUnavailableHere, InboxReplyQueueText, nil, s.clock().UTC())
		}
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	case catalog.SourceMismatchRewriteInbox:
		s.catalogDiag.SourceMismatchRejections++
		s.recordTimelineLocked(TimelineSourceMismatch, s.generation, "", "", "rewrite_inbox")
		rewritten := *call
		rewritten.Args = recall.ReadArgs{
			Facts: []recall.FactRequest{{Kind: recall.KindInbox}},
		}
		call = &rewritten
		isInbox = true
		kindsOK = true
	case catalog.SourceMismatchInboxUnavailable, catalog.SourceMismatchRejectInboxForReplies, catalog.SourceMismatchRejectInboxForSend:
		s.catalogDiag.SourceMismatchRejections++
		s.recordTimelineLocked(TimelineSourceMismatch, s.generation, "", "", string(action))
		s.emitRecallTerminalLocked(in.UtteranceID, reqID, AnswerSourceUnavailableHere, mismatchText, nil, s.clock().UTC())
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	case catalog.SourceMismatchClarifyAmbiguous:
		s.catalogDiag.SourceMismatchRejections++
		s.recordTimelineLocked(TimelineSourceMismatch, s.generation, "", "", string(action))
		s.emitRecallTerminalLocked(in.UtteranceID, reqID, AnswerSourceAmbiguous, mismatchText, nil, s.clock().UTC())
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}

	if hasCatalog {
		// Authoritative per-kind execution gate against the live session catalog.
		allowedKinds := catalogSnap.AllowedReadKinds()
		for _, fr := range call.Args.Facts {
			if err := fr.ValidateForKinds(allowedKinds); errors.Is(err, recall.ErrKindDisabled) {
				s.catalogDiag.DisabledReads++
				s.recordTimelineLocked(TimelineReadDisabled, s.generation, "", "", string(fr.Kind))
				s.emitRecallTerminalLocked(in.UtteranceID, reqID, AnswerSourceUnavailableHere, unavailableTextForKind(fr.Kind), nil, s.clock().UTC())
				notify := s.onOutboundReady
				s.mu.Unlock()
				if notify != nil {
					notify()
				}
				return nil
			}
		}
	}

	// When the model proposes an Inbox read without independent evidence of
	// Inbox intent (e.g. absent input transcript), ask a short spoken
	// confirmation instead of reading or speaking any private Inbox data.
	if isInbox && enabled && kindsOK && strings.TrimSpace(utteranceText) == "" {
		return s.askInboxConfirmLocked(ctx, s.provider, in, reqID, turnEpoch, turnID)
	}

	if strings.TrimSpace(utteranceText) == "" {
		for _, fr := range call.Args.Facts {
			if fr.Kind == recall.KindReplies && strings.TrimSpace(fr.TargetHint) != "" {
				s.catalogDiag.AudioOnlyUnverifiedSource++
				break
			}
		}
	}

	var (
		exactTurn   bool
		readIntent  recall.ReadIntent
		query       recall.Query
		preResolved *recall.Facts
		preReason   recall.FallbackReason
		focusCands  []focusedSourceRef
	)
	if isInbox {
		// The Inbox read is solo and zero-argument: no exact/verbatim intent,
		// no focused-answer binding.
		query = recall.Query{Requests: call.Args.Facts}
	} else {
		exactTurn, readIntent = recall.ResolveTurnExact(utteranceText, call.Args.Facts)
		query, preResolved, preReason, focusCands = s.buildRecallQueryLocked(call, exactTurn, utteranceText)
	}
	allowed := s.allowRecallReadLocked()
	if !allowed || !enabled {
		s.catalogDiag.DisabledReads++
		s.recordTimelineLocked(TimelineReadDisabled, s.generation, "", "", "recall_disabled_or_rate_limited")
	}
	readTimeout := s.recall.readTimeout
	if readTimeout <= 0 {
		readTimeout = DefaultRecallReadTimeout
	}
	checkingDelay := s.recall.checkingDelay
	if checkingDelay == 0 {
		checkingDelay = DefaultRecallCheckingDelay
	}
	s.mu.Unlock()

	// 1. Read durable facts (and re-authorize multi-source focus candidates
	// before naming any candidate labels). The checking state is shown only if
	// a Hub read is still outstanding after checkingDelay.
	facts := recall.Facts{Status: recall.StatusUnavailable}
	var usedRefs []memory.UsedRef
	var usedEntries []memory.HydratedEntry
	var aliasMemVer int64
	var transientReadErr bool
	if isInbox {
		facts.Reason = string(AnswerReasonReadFailed)
	}
	switch {
	case isInbox && (!kindsOK || mismatch):
		facts.Reason = string(AnswerReasonUnavailableHere)
	case !kindsOK:
		// Never read a kind the connection did not enable.
	case isInbox:
		// The Inbox read never hydrates personal memory.
		if recaller != nil && enabled && allowed {
			facts, _, _, _, transientReadErr = s.readWithChecking(ctx, recaller, false, query, in.UtteranceID, reqID, turnEpoch, turnID, readTimeout, checkingDelay)
		}
	default:
		if !allowed || !enabled {
			preResolved = &facts
			preReason = recall.FallbackReasonLookupUnavailable
		} else if len(focusCands) > 1 {
			var live []focusedSourceRef
			revoked := make(map[string]bool)
			for _, src := range focusCands {
				if recaller == nil {
					revoked[src.AgentID] = true
					continue
				}
				if ok, accessErr := recaller.CheckAccess(ctx, []recall.Fact{{AgentID: src.AgentID}}); accessErr == nil && ok {
					live = append(live, src)
				} else {
					revoked[src.AgentID] = true
				}
			}
			if len(revoked) > 0 {
				s.mu.Lock()
				s.pruneFocusedAgentsLocked(turnEpoch, revoked)
				s.mu.Unlock()
			}
			now := s.clock().UTC()
			switch len(live) {
			case 0:
				facts = recall.Facts{Status: recall.StatusUnavailable, AsOf: now}
				preResolved = &facts
				preReason = recall.FallbackReasonAccessRevoked
			case 1:
				var pr *recall.Facts
				query, pr, preReason = bindSingleFocusedSource(query, live[0], now)
				if pr != nil {
					facts = *pr
					preResolved = pr
				} else if recaller != nil {
					facts, usedRefs, usedEntries, aliasMemVer, transientReadErr = s.readWithChecking(ctx, recaller, memNegotiated, query, in.UtteranceID, reqID, turnEpoch, turnID, readTimeout, checkingDelay)
				}
			default:
				facts = recall.Facts{
					Status:     recall.StatusAmbiguous,
					Candidates: candidatesFromFocusedSources(live),
					AsOf:       now,
				}
				preResolved = &facts
				preReason = recall.FallbackReasonAmbiguousSource
			}
		} else if preResolved != nil {
			facts = *preResolved
		} else if recaller != nil {
			facts, usedRefs, usedEntries, aliasMemVer, transientReadErr = s.readWithChecking(ctx, recaller, memNegotiated, query, in.UtteranceID, reqID, turnEpoch, turnID, readTimeout, checkingDelay)
		}
	}
	if facts.AsOf.IsZero() {
		facts.AsOf = s.clock().UTC()
	}

	s.mu.Lock()
	if transientReadErr || facts.Status == recall.StatusTimeout {
		s.catalogDiag.TransientReadErrors++
		s.recordTimelineLocked(TimelineReadFailed, s.generation, "", "", string(facts.Status))
	}
	if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_recall_read")
		s.mu.Unlock()
		return nil
	}
	if query.SourceRef != nil && facts.Status == recall.StatusEmpty {
		s.recall.focus = nil
	}
	var unknownCands []recall.Fact
	if preResolved == nil && query.SourceRef == nil {
		unknownCands = s.candidateUnknownSendsLocked(call, facts)
	}
	s.mu.Unlock()

	// Re-authorize each session-local unknown send per item BEFORE sending
	// facts to the provider, silently dropping unauthorized or deleted agents
	// so they remain indistinguishable from empty with zero body leakage.
	if len(unknownCands) > 0 && recaller != nil {
		var authorized []recall.Fact
		for _, cand := range unknownCands {
			if ok, accessErr := recaller.CheckAccess(ctx, []recall.Fact{cand}); accessErr == nil && ok {
				authorized = append(authorized, cand)
			}
		}
		facts = mergeAuthorizedUnknownSends(facts, authorized)
	}

	// 2. Return the facts to the model; the answer turn has tools disabled.
	spoken, err := rp.RespondToRead(ctx, call.ProviderToolCallID, facts)

	s.mu.Lock()
	if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_recall_answer")
		s.mu.Unlock()
		return nil
	}
	if err != nil {
		// A tool call, empty turn or transport error in the answer turn: say
		// nothing the model produced, report plainly, and stay read-only.
		s.emitRecallTerminalLocked(in.UtteranceID, reqID, AnswerSourceUnavailable, RecallUnavailableText, nil, facts.AsOf)
		notify := s.onOutboundReady
		s.mu.Unlock()
		s.emitRecallFallback(fallbackObserver, recall.FallbackReasonProviderError)
		if notify != nil {
			notify()
		}
		return &ProviderStageError{Stage: ErrorStageReceiptResponse, Err: err, Handled: true}
	}

	var out recallOutcome
	if isInbox {
		out = s.legacyShapedOutcomeLocked(decideInboxOutcome(spoken, facts, mismatch))
	} else {
		out = decideRecallOutcomeWithIntent(spoken, facts, exactTurn, readIntent, preReason)
	}
	if out.state == AnswerSourceUnverifiedFallback {
		s.catalogDiag.RejectedModelResponses++
		s.recordTimelineLocked(TimelineModelRejected, s.generation, "", "", "recall_ungrounded")
	}
	if helpCatalogV1 && !isInbox {
		switch {
		case transientReadErr && facts.Status != recall.StatusTimeout:
			out.state = AnswerSourceReadFailed
		case facts.Status == recall.StatusAmbiguous || facts.Status == recall.StatusNeedsTarget:
			out.state = AnswerSourceAmbiguous
		}
	}

	// 3. Synthesize audio (releases and retakes s.mu), then re-authorize the
	// cited sources immediately before anything is emitted, so a revocation
	// during synthesis suppresses source details, caption and audio.
	var frames [][]byte
	var recallTranscript string
	recovery := recallRecoveryFor(out, facts)
	audioUnavailable := false
	budgetRefused := false
	// playText is the caption of the audio actually played: the verified Hub
	// wording.
	playText := out.text
	if out.speak && s.speechAllowedForTurnLocked() {
		fc := out.frames
		if fc <= 0 {
			fc = 4
		}
		// An exact quote readback is spoken only when the provider reports a
		// transcript of the synthesized audio that exactly matches the
		// authorized wording. A missing, unchecked or mismatched transcript
		// keeps the authorized caption with an "Audio unavailable." status and
		// releases no frames: there is no fresh synthesis and no relaxed
		// fallback. Non-exact recall answers are unchanged.
		synthCtx := ctx
		if exactTurn {
			synthCtx = WithSynthesisPurpose(ctx, SynthesisPurposeExactRecall)
		}
		f, tr, checked, synthErr := s.synthesizeVerifiedLocked(synthCtx, call.ProviderToolCallID, out.text, fc, exactTurn)
		if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_recall_synthesis")
			s.mu.Unlock()
			return nil
		}
		if synthErr == nil {
			if exactTurn && (!checked || speech.VerifyExactTranscript(out.text, tr) != speech.VerifyOK) {
				// The reason is content-free: neither the transcript nor
				// the approved wording reaches the timeline or debug record.
				s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "recall_exact_transcript_unverified")
				audioUnavailable = true
			} else {
				frames = f
				recallTranscript = tr
			}
		}
		// A provider failure on an otherwise eligible turn keeps the authorized
		// answer and shows the display-only status. A playback-gate denial wraps
		// errPlaybackSuperseded, so it is checked first: the lease or gate
		// refused audio on a turn that is still current, which the user must
		// see. A genuinely superseded synthesis (user spoke, muted or playback
		// changed) stays quiet.
		if synthErr != nil && (errors.Is(synthErr, errPlaybackGateDenied) || !errors.Is(synthErr, errPlaybackSuperseded)) {
			budgetRefused = errors.Is(synthErr, ErrTurnBudgetExhausted)
			if budgetRefused {
				s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "recall_turn_budget_synthesis_refused")
			} else {
				s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "recall_synthesis_failed")
			}
			audioUnavailable = true
		}
	} else if recovery != recallRecoveryNone && s.speechAllowedForTurnLocked() {
		// Hub-authored clarification or neutral disclosure: speak it only
		// through verified synthesis from the selected provider. No bundled or
		// local speech and not the model's own audio is ever used; when the
		// provider cannot speak it, the authorized text is shown with an
		// "Audio unavailable." status. Nothing is spoken when speech is gated.
		discardLocalSpeech(rp, call.ProviderToolCallID)
		f, tr, checked, synthErr := s.synthesizeVerifiedLocked(WithSynthesisPurpose(ctx, SynthesisPurposeClarification), "", out.text, 4, true)
		if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_recall_synthesis")
			s.mu.Unlock()
			return nil
		}
		switch {
		case errors.Is(synthErr, errPlaybackSuperseded) && !errors.Is(synthErr, errPlaybackGateDenied):
			// The user spoke, muted or playback changed: stay quiet. A gate
			// denial wraps this error but is not a deliberate supersession, so
			// it falls through to the status below.
		case synthErr != nil:
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "recall_recovery_synthesis_failed")
			audioUnavailable = true
		default:
			if ok, reason := recallRecoveryVerified(out.text, tr, checked); ok {
				frames, recallTranscript = f, tr
			} else {
				s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", reason)
				audioUnavailable = true
			}
		}
	}
	s.mu.Unlock()

	// Only cited facts are re-authorized here. Candidate labels (ambiguous and
	// needs_target) and empty outcomes carry no reply content: just agent and
	// project names the caller was authorized to see at read time, moments ago.
	if cites := recallAccessCites(out); len(cites) > 0 && recaller != nil {
		ok, accessErr := recaller.CheckAccess(ctx, cites)
		if accessErr != nil || !ok {
			out = recallOutcome{
				state:          AnswerSourceAccessChanged,
				text:           RecallAccessChangedText,
				asOf:           facts.AsOf,
				answerKind:     out.answerKind,
				fallbackReason: recall.FallbackReasonAccessRevoked,
			}
			frames = nil
			recallTranscript = ""
			playText = out.text
			audioUnavailable = false
			budgetRefused = false
		}
	}

	// Layer 3 pre-emit DB memory_version and live authz recheck for both
	// startup-hydrated entries and any on-demand memory aliases used on this turn.
	if memNegotiated && (len(usedEntries) > 0 || (turnMemorySnap.State == memory.StateActive && len(turnMemorySnap.Entries) > 0)) {
		checkSnap := mergeMemoryEntriesForVerify(turnMemorySnap, usedEntries)
		checkVer := turnMemoryVersion
		if aliasMemVer > checkVer {
			checkVer = aliasMemVer
		}
		if !s.checkMemoryBeforeEmit(ctx, checkVer, checkSnap) {
			discardLocalSpeech(rp, call.ProviderToolCallID)
			return nil
		}
	}

	if memNegotiated && out.state.CarriesSources() && len(usedRefs) > 0 {
		out.memoryUsed = usedRefs
	}

	// Resolve a single unambiguous ask_update destination (with fingerprint)
	// while s.mu is released. If the cited facts lack a precomputed fingerprint
	// (e.g. simulator/test recallers), verify read-only through the dispatcher.
	askAgentID, askFP, askLabel, hasAsk := singleAskUpdateTarget(out)
	if hasAsk && askFP == "" && dispatcher != nil {
		res, rErr := dispatcher.ResolveTarget(ctx, ResolveTargetRequest{PinnedAgentID: askAgentID})
		if rErr == nil && res.Outcome == ResolveOutcomeResolved && res.Target != nil &&
			res.Target.AgentID == askAgentID && strings.TrimSpace(res.Target.Fingerprint) != "" {
			askFP = res.Target.Fingerprint
		} else {
			hasAsk = false
		}
	}
	s.mu.Lock()
	if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_recall_emit")
		s.mu.Unlock()
		return nil
	}
	// No tap-to-send action is issued while sending is spoken only.
	if hasAsk && askFP != "" && s.recall.enabled && s.spokenConfirm == nil {
		rec := s.recordAnswerLocked(in.UtteranceID, askAgentID, askFP, askLabel)
		out.askUpdate = &AnswerAskUpdate{ActionID: rec.ActionID, Label: rec.Label}
	}
	if out.state == AnswerSourceAccessChanged {
		s.recall.focus = nil
	}
	if out.state.CarriesSources() && len(out.cites) > 0 {
		s.recordFocusedSourcesLocked(in.UtteranceID, out.cites)
	}
	if s.activePlayback != nil {
		frames = nil
	}
	s.emitAnswerSourceLocked(in.UtteranceID, reqID, out)
	// A revoked answer keeps both provider transcripts out of the debug
	// record: only the generic access-changed wording is recorded, with the
	// provider transcript field skipped.
	rawRecallTr := recallTranscript
	if rawRecallTr == "" && recovery == recallRecoveryNone && out.state != AnswerSourceAccessChanged {
		rawRecallTr = spoken.RawProviderTranscript
	}
	if len(frames) > 0 && s.canEmitAudioLocked() {
		if err := s.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, playText, frames, captionCorrelation{
			UtteranceID: in.UtteranceID,
			VisibleKind: VisibleAnswerRecall,
		}); err == nil {
			s.bindRecallPlaybackAccessLocked(out, in.UtteranceID, reqID)
			s.recordDebugPlaybackStartedLocked(PlaybackKindReceipt, nil, playText, rawRecallTr, captionCorrelation{
				RequestID:   reqID,
				UtteranceID: in.UtteranceID,
			}, debugPlaybackMeta{
				entryKind:             DebugEntryRecallTurn,
				turnID:                turnID,
				rawProviderTranscript: rawRecallTr,
				hasRawTranscript:      rawRecallTr != "",
			})
			s.mu.Unlock()
			s.recordAndObserveRecallFallback(fallbackObserver, facts, out, !allowed)
			return nil
		}
	}
	s.recordDebugTextTurnLocked(DebugEntryRecallTurn, turnID, reqID, in.UtteranceID, out.text, rawRecallTr, false, DebugReasonTextOnlyFallback)
	if budgetRefused && s.canEmitAudioLocked() {
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, BudgetSpeechRefusedText, DirectOutcomeNone, VisibleAnswerRecall, true)
	}
	s.emitTextReceiptWithVisibleKindLocked("", in.UtteranceID, out.text, DirectOutcomeNone, VisibleAnswerRecall)
	if audioUnavailable && s.canEmitAudioLocked() {
		// Display status only: not synthesized, not a visible answer, and not
		// part of the debug record or any playback acknowledgment.
		s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, AudioUnavailableText, DirectOutcomeNone, VisibleAnswerRecall, true)
	}
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", in.UtteranceID)
	if s.inFlightTurnID == turnID {
		s.inFlightTurnID = 0
		s.inFlightCancel = nil
	}
	if s.canEmitAudioLocked() && s.activePlayback == nil {
		s.drainOrOfferCatchupLocked(ctx)
	}
	s.mu.Unlock()
	s.recordAndObserveRecallFallback(fallbackObserver, facts, out, !allowed)
	return nil
}

// readWithChecking calls the Hub read with a bounded timeout and emits a
// checking state only if it is still outstanding after checkingDelay.
func (s *Session) readWithChecking(ctx context.Context, r Recaller, memNegotiated bool, query recall.Query, utteranceID, reqID string, turnEpoch, turnID uint64, timeout, checkingDelay time.Duration) (recall.Facts, []memory.UsedRef, []memory.HydratedEntry, int64, bool) {
	done := false
	var timer *time.Timer
	var checkingKind AnswerKind
	if len(query.Requests) == 1 && query.Requests[0].Kind == recall.KindInbox {
		checkingKind = AnswerKindInbox
	}
	showChecking := func() {
		s.mu.Lock()
		if done || !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
			s.mu.Unlock()
			return
		}
		_ = s.emitMessageLocked(AnswerSourceMessage{
			V: ProtocolVersion, Type: TypeAnswerSource, Epoch: s.epoch,
			UtteranceID: utteranceID, RequestID: reqID, State: AnswerSourceChecking,
			AnswerKind: checkingKind,
		})
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
	}
	if checkingDelay < 0 {
		showChecking()
	} else {
		timer = time.AfterFunc(checkingDelay, showChecking)
	}

	markReadInvoked(ctx)
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	var (
		facts       recall.Facts
		usedRefs    []memory.UsedRef
		usedEntries []memory.HydratedEntry
		aliasMemVer int64
		err         error
	)
	if memNegotiated {
		if mar, ok := r.(MemoryAwareRecaller); ok {
			facts, usedRefs, usedEntries, aliasMemVer, err = mar.ReadWithMemory(readCtx, query)
		} else {
			facts, err = r.Read(readCtx, query)
		}
	} else {
		facts, err = r.Read(readCtx, query)
	}
	timedOut := errors.Is(readCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()

	s.mu.Lock()
	done = true
	s.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}

	switch {
	case timedOut:
		return recall.Facts{Status: recall.StatusTimeout, AsOf: s.clock().UTC()}, nil, nil, 0, true
	case err != nil:
		return recall.Facts{Status: recall.StatusUnavailable, AsOf: s.clock().UTC()}, nil, nil, 0, true
	}
	return facts, usedRefs, usedEntries, aliasMemVer, false
}

func mergeMemoryEntriesForVerify(turnSnap memory.MemorySnapshot, extra []memory.HydratedEntry) memory.MemorySnapshot {
	if len(extra) == 0 {
		return turnSnap
	}
	out := turnSnap.Clone()
	out.State = memory.StateActive
	seen := make(map[string]bool, len(out.Entries)+len(extra))
	for _, e := range out.Entries {
		if e.ID != "" {
			seen[e.ID] = true
		}
	}
	for _, e := range extra {
		if e.ID != "" && seen[e.ID] {
			continue
		}
		if e.ID != "" {
			seen[e.ID] = true
		}
		out.Entries = append(out.Entries, e)
	}
	return out
}

// decideRecallOutcome turns the model's spoken answer and the facts into what
// the user sees and hears. Model text is spoken only for a found reply, and only
// when the deterministic guard accepts it as an attributed quote of the whole
// reply. Empty, ambiguous, needs-target, timeout and unavailable results use
// fixed wording, and a reply that cannot be quoted whole gets the source-card
// offer, which asserts nothing.
func decideRecallOutcome(spoken SpokenResponse, facts recall.Facts) recallOutcome {
	text := strings.TrimSpace(spoken.Text)
	out := recallOutcome{asOf: facts.AsOf, frames: spoken.FrameCount, answerKind: s3AnswerKind(facts)}
	grounded := func() bool {
		return text != "" && len(recall.ValidateGrounded(text, facts, recall.GroundingContext{})) == 0
	}
	switch facts.Status {
	case recall.StatusTimeout:
		out.state, out.text = AnswerSourceLookupTimeout, RecallTimeoutText
	case recall.StatusUnavailable:
		out.state, out.text = AnswerSourceUnavailable, RecallUnavailableText
	case recall.StatusAmbiguous, recall.StatusNeedsTarget:
		out.state, out.text = AnswerSourceUnavailable, clarificationText(facts)
	case recall.StatusEmpty:
		out.state = AnswerSourceUnavailable
		for _, n := range facts.Notes {
			if n == recall.WindowLimitedNote || strings.HasPrefix(n, recall.WindowLimitedNote+":") {
				out.state = AnswerSourceVerified
			}
		}
		out.text = RecallEmptyText
	default:
		out.cites = facts.Facts
		if grounded() {
			out.state, out.text, out.speak = AnswerSourceVerified, text, true
		} else if facts.Projects != nil && len(facts.Facts) == 0 {
			out.state, out.text = AnswerSourceUnverifiedFallback, projectSummaryFallbackText(facts.Projects)
		} else {
			out.state, out.text = AnswerSourceUnverifiedFallback, fallbackText(facts)
		}
	}
	return out
}

// Deterministic Inbox captions.
const (
	InboxUnavailableHereText = "I can't access your Scion Inbox here."
	InboxReadFailedText      = "I couldn't load your Inbox just now."
	InboxReplyQueueText      = "I can't check unplayed Voice replies from here."
)

func isInboxCall(call *recall.ReadCall) bool {
	return call != nil && len(call.Args.Facts) == 1 && call.Args.Facts[0].Kind == recall.KindInbox
}

// recallAccessCites is what CheckAccess must re-authorize before playback: the
// cited facts, or for an Inbox answer the content-free FactInbox sentinel.
func recallAccessCites(out recallOutcome) []recall.Fact {
	if out.inbox != nil {
		return []recall.Fact{{Kind: recall.FactInbox}}
	}
	return out.cites
}

// decideInboxOutcome turns the model's spoken answer and the Inbox facts into
// what the user sees and hears. Counts are spoken only when the guard accepts
// the model text as the Hub-rendered summary; otherwise the same text is shown
// caption-only. Every non-ok result carries no counts.
func decideInboxOutcome(spoken SpokenResponse, facts recall.Facts, replyQueueMismatch bool) recallOutcome {
	out := recallOutcome{asOf: facts.AsOf, frames: spoken.FrameCount, answerKind: AnswerKindInbox}
	unavailable := func(reason AnswerReason, text string) recallOutcome {
		out.state, out.reason, out.text = AnswerSourceUnavailable, reason, text
		return out
	}
	switch {
	case replyQueueMismatch:
		return unavailable(AnswerReasonUnavailableHere, InboxReplyQueueText)
	case facts.Status == recall.StatusTimeout:
		out.state, out.text = AnswerSourceLookupTimeout, RecallTimeoutText
		return out
	case facts.Status != recall.StatusOK || facts.Inbox == nil:
		if facts.Reason == string(AnswerReasonUnavailableHere) {
			return unavailable(AnswerReasonUnavailableHere, InboxUnavailableHereText)
		}
		return unavailable(AnswerReasonReadFailed, InboxReadFailedText)
	}
	sum := facts.Inbox
	text := recall.InboxSpeech(sum)
	switch {
	case !sum.AnyOK():
		if sum.AllFailed() {
			return unavailable(AnswerReasonReadFailed, InboxReadFailedText)
		}
		return unavailable(AnswerReasonUnavailableHere, InboxUnavailableHereText)
	case text == "":
		return unavailable(AnswerReasonReadFailed, InboxReadFailedText)
	}
	out.inbox = sum
	out.text = text
	if recall.InboxSpeechGrounded(spoken.Text, sum) {
		out.state, out.speak = AnswerSourceVerified, true
	} else {
		out.state = AnswerSourceUnverifiedFallback
	}
	return out
}

func projectSummaryFallbackText(p *recall.ProjectSummary) string {
	if p == nil || p.TotalCount < 0 {
		return RecallUnavailableText
	}
	if p.TotalCount == 1 {
		return "You have 1 project."
	}
	return fmt.Sprintf("You have %d projects.", p.TotalCount)
}

func clarificationText(f recall.Facts) string {
	if len(f.Candidates) == 0 {
		if f.Reason == IncompleteRecapClarifyReason {
			return RecallIncompleteRecapText
		}
		return RecallNeedsTargetText
	}
	labels := make([]string, 0, len(f.Candidates))
	for _, c := range f.Candidates {
		labels = append(labels, c.Label())
	}
	return "Which one do you mean: " + strings.Join(labels, " or ") + "?"
}

func fallbackText(f recall.Facts) string {
	if text, ok := s3FallbackText(f); ok {
		return text
	}
	if len(f.Facts) > 0 && f.Facts[0].Speaker != "" {
		return "I found a reply from " + title(f.Facts[0].Speaker) + ", but I can't repeat it reliably. The original is linked below."
	}
	return "I found a reply, but I can't repeat it reliably. The original is linked below."
}

// emitRecallTerminalLocked emits a terminal answer.source (without sources) and
// a deterministic caption.
func (s *Session) emitRecallTerminalLocked(utteranceID, reqID string, state AnswerSourceState, text string, _ []recall.Fact, asOf time.Time) {
	s.emitAnswerSourceLocked(utteranceID, reqID, recallOutcome{state: state, text: text, asOf: asOf})
	s.emitTextReceiptWithVisibleKindLocked("", utteranceID, text, DirectOutcomeNone, VisibleAnswerRecall)
}

// emitAnswerSourceLocked emits the terminal answer.source for an outcome. Only
// verified and fallback outcomes carry source details.
// legacyShapedOutcomeLocked keeps every Inbox-shaped field away from a peer
// that did not negotiate inbox_read_v1. When a model calls the inbox kind on
// such a session, the answer is the plain legacy unavailable outcome: no
// answer_kind "inbox", no reason, no inbox payload, and the legacy caption.
func (s *Session) legacyShapedOutcomeLocked(out recallOutcome) recallOutcome {
	if s.inboxReadV1 {
		return out
	}
	if out.answerKind != AnswerKindInbox && out.reason == "" && out.inbox == nil {
		return out
	}
	return recallOutcome{state: AnswerSourceUnavailable, text: RecallUnavailableText, asOf: out.asOf}
}

func (s *Session) emitAnswerSourceLocked(utteranceID, reqID string, out recallOutcome) {
	if !s.recall.enabled {
		return
	}
	out = s.legacyShapedOutcomeLocked(out)
	kind := out.answerKind
	if kind == "" {
		kind = AnswerKindRecall
	}
	msg := AnswerSourceMessage{
		V: ProtocolVersion, Type: TypeAnswerSource, Epoch: s.epoch,
		UtteranceID: utteranceID, RequestID: reqID, State: out.state,
		AnswerKind: kind, AsOf: out.asOf.UTC(),
	}
	if out.state.CarriesSources() {
		msg.Sources = answerSourcesFromFacts(out.cites)
		if len(out.memoryUsed) > 0 {
			msg.MemoryUsed = out.memoryUsed
		}
	}
	if out.inbox != nil && out.state.CarriesSources() {
		msg.Sources = []AnswerSource{{
			Ref: "i1", Kind: SourceKindHub, Label: "Scion Inbox", RecordedAt: out.inbox.GeneratedAt.UTC(),
		}}
		msg.Inbox = answerInboxFrom(out.inbox)
	}
	if out.reason != "" && out.state == AnswerSourceUnavailable {
		msg.Reason = out.reason
	}
	if out.askUpdate != nil {
		msg.AskUpdate = out.askUpdate
	}
	_ = s.emitMessageLocked(msg)
}

// singleAskUpdateTarget extracts a single unambiguous destination from the
// cited facts of a recall outcome. Answers with zero facts, multiple distinct
// agents, conflicting non-empty target fingerprints, or non-source-carrying
// states never offer ask_update.
func singleAskUpdateTarget(out recallOutcome) (agentID, fingerprint, label string, ok bool) {
	if !out.state.CarriesSources() || len(out.cites) == 0 {
		return "", "", "", false
	}
	for _, f := range out.cites {
		id := strings.TrimSpace(f.AgentID)
		if id == "" {
			return "", "", "", false
		}
		if agentID == "" {
			agentID = id
			fingerprint = strings.TrimSpace(f.TargetFingerprint)
			label = sourceLabel(f.Speaker, f.Project)
		} else if agentID != id {
			return "", "", "", false
		} else if fp := strings.TrimSpace(f.TargetFingerprint); fp != "" {
			if fingerprint == "" {
				fingerprint = fp
			} else if fingerprint != fp {
				return "", "", "", false
			}
		}
	}
	if agentID == "" || label == "" {
		return "", "", "", false
	}
	return agentID, fingerprint, label, true
}

func (s *Session) recordAnswerLocked(utteranceID, agentID, fingerprint, label string) *answerRecord {
	if s.recall.answers == nil {
		s.recall.answers = make(map[string]*answerRecord)
	}
	if len(s.recall.answerOrder) >= maxAnswerRecords {
		oldest := s.recall.answerOrder[0]
		s.recall.answerOrder = s.recall.answerOrder[1:]
		delete(s.recall.answers, oldest)
	}
	s.recall.nextActionSeq++
	prefix := s.sessionID
	if len(prefix) > 24 {
		prefix = prefix[:24]
	}
	actionID := fmt.Sprintf("act_%s_%d", prefix, s.recall.nextActionSeq)
	if prefix == "" {
		actionID = fmt.Sprintf("act_%04d", s.recall.nextActionSeq)
	}
	reqID := "req_ask_" + actionID
	rec := &answerRecord{
		ActionID:    actionID,
		UtteranceID: utteranceID,
		RequestID:   reqID,
		AgentID:     agentID,
		Fingerprint: fingerprint,
		Label:       label,
		State:       answerRecordIdle,
	}
	s.recall.answers[actionID] = rec
	s.recall.answerOrder = append(s.recall.answerOrder, actionID)
	return rec
}

func askUpdateCaption(label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		return "Asked for an update."
	}
	return fmt.Sprintf("Asked %s for an update.", label)
}

func askUpdateMessageBody(label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		return "Status update requested via Voice Mode: your current work."
	}
	return fmt.Sprintf("Status update requested via Voice Mode: %s.", label)
}

// ErrAskUpdateObsolete is returned for an ask_update card action while sending
// is spoken only.
var ErrAskUpdateObsolete = errors.New("ask_update is obsolete: sending is spoken only")

// handleAskUpdateAction dispatches a server-held ask_update UI gesture through
// Session.GuardedSend (the single guardedSend choke point). The client supplies
// only action_id; destination and body come strictly from the session's own
// AnswerRecord. Repeated clicks and reconnect retries for the same action_id
// are idempotent and produce at most one dispatch.
func (s *Session) handleAskUpdateAction(ctx context.Context, msg CardActionMessage) error {
	s.mu.Lock()
	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		s.mu.Unlock()
		return err
	}
	s.lastActivity = s.clock()
	if !s.recall.enabled {
		s.emitErrorLocked(ErrCodeForbidden, "voice recall is not enabled on this session", true, "")
		s.mu.Unlock()
		return errors.New("voice recall is not enabled on this session")
	}

	if s.spokenConfirm != nil {
		// Refused before any claim, replay or state change: an old or
		// replayed action can neither dispatch nor consume pending approval.
		s.spokenConfirm.counters.Refusals++
		s.emitErrorLocked(ErrCodeForbidden, "ask for an update is not available; ask by voice instead", true, "")
		s.mu.Unlock()
		return ErrAskUpdateObsolete
	}

	rec, ok := s.recall.answers[msg.ActionID]
	if !ok {
		s.emitErrorLocked(ErrCodeInvalidMessage, "unknown or expired ask_update action", true, "")
		s.mu.Unlock()
		return fmt.Errorf("unknown ask_update action_id %q", msg.ActionID)
	}

	switch rec.State {
	case answerRecordSending:
		// Already in flight; idempotent no-op.
		s.mu.Unlock()
		return nil
	case answerRecordCompleted:
		// Already dispatched once for this action_id. On a reconnect (new
		// epoch), replay the cached tool.result (and accepted caption) without
		// dispatching again so the client can settle its button.
		var notify func()
		if rec.ToolResult != nil && rec.LastEmittedEpoch != s.epoch {
			replayed := *rec.ToolResult
			replayed.Epoch = s.epoch
			if err := s.emitMessageLocked(replayed); err == nil {
				if replayed.Outcome == ToolOutcomeAccepted && rec.CaptionText != "" {
					s.emitTextReceiptLocked(replayed.RequestID, "", rec.CaptionText)
				}
				rec.LastEmittedEpoch = s.epoch
				notify = s.onOutboundReady
			}
		}
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}

	// Atomically claim the single dispatch for this action_id.
	rec.State = answerRecordSending
	turnEpoch := msg.Epoch
	reqID := rec.RequestID
	actionID := rec.ActionID
	agentID := rec.AgentID
	fp := rec.Fingerprint
	label := rec.Label
	s.mu.Unlock()

	sendIn, err := NewUIGestureSendInput(UIGestureSendRequest{
		TurnEpoch:         turnEpoch,
		RequestID:         reqID,
		ActionID:          actionID,
		PinnedAgentID:     agentID,
		PinnedFingerprint: fp,
		Body:              askUpdateMessageBody(label),
	})
	if err != nil {
		s.mu.Lock()
		if cur, exists := s.recall.answers[actionID]; exists && cur.State == answerRecordSending {
			cur.State = answerRecordIdle
		}
		s.emitErrorLocked(ErrCodeInvalidMessage, "invalid ask_update destination", true, reqID)
		s.mu.Unlock()
		return err
	}

	outcome, sendErr := s.GuardedSend(ctx, sendIn)

	var notify func()
	s.mu.Lock()
	if cur, exists := s.recall.answers[actionID]; exists {
		switch {
		case outcome.ToolResult != nil:
			trCopy := *outcome.ToolResult
			cur.ToolResult = &trCopy
			cur.LastEmittedEpoch = trCopy.Epoch
			cur.State = answerRecordCompleted
			if trCopy.Outcome == ToolOutcomeAccepted {
				caption := askUpdateCaption(label)
				cur.CaptionText = caption
				if s.connected && s.reconciled && s.epoch == turnEpoch {
					s.emitTextReceiptLocked(trCopy.RequestID, "", caption)
					notify = s.onOutboundReady
				}
			}
		case outcome.Kind == SendOutcomeDispatched && outcome.Receipt != nil:
			// Dispatch completed after disconnect/epoch change: cache the
			// authoritative receipt so a reconnect retry settles without
			// dispatching a second time.
			r := outcome.Receipt
			cached := ToolResultMessage{
				V:          ProtocolVersion,
				Type:       TypeToolResult,
				Epoch:      turnEpoch,
				RequestID:  r.RequestID,
				ActionID:   actionID,
				Outcome:    r.Outcome,
				MessageID:  r.MessageID,
				Recipient:  r.Recipient,
				Project:    r.Project,
				Candidates: r.Candidates,
				Reason:     r.Reason,
			}
			cur.ToolResult = &cached
			cur.LastEmittedEpoch = 0
			cur.State = answerRecordCompleted
			if r.Outcome == ToolOutcomeAccepted {
				cur.CaptionText = askUpdateCaption(label)
			}
		default:
			// Blocked before dispatch ran (e.g. stale epoch before step 5);
			// allow a reconnect retry to execute the single send.
			if cur.State == answerRecordSending {
				cur.State = answerRecordIdle
			}
		}
	}
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return sendErr
}

func answerInboxFrom(sum *recall.InboxSummary) *AnswerInbox {
	in := &AnswerInbox{
		GeneratedAt: sum.GeneratedAt.UTC(),
		Partial:     sum.Partial(),
		Complete:    sum.Complete,
		Total:       sum.Total,
		TotalCapped: sum.TotalCapped,
		Href:        recall.InboxHref,
		Groups:      make([]InboxGroupCount, 0, len(sum.Groups)),
	}
	for _, g := range sum.Groups {
		in.Groups = append(in.Groups, InboxGroupCount{ID: string(g.ID), State: string(g.State), Count: g.Count, Capped: g.Capped})
	}
	return in
}

func answerSourcesFromFacts(facts []recall.Fact) []AnswerSource {
	var out []AnswerSource
	for _, f := range facts {
		if len(out) == MaxAnswerSources {
			break
		}
		if f.Kind != recall.FactReply {
			if src, ok := s3AnswerSourceFromFact(f); ok {
				out = append(out, src)
			}
			continue
		}
		if f.RecordedAt.IsZero() || f.Ref == "" {
			continue
		}
		label := sourceLabel(f.Speaker, f.Project)
		if label == "" {
			continue
		}
		src := AnswerSource{
			Ref: f.Ref, Kind: SourceKindReply, Label: label, Agent: f.Speaker, Project: f.Project,
			RecordedAt: f.RecordedAt.UTC(), Heard: string(f.Heard), VerifiedLink: f.Verified,
		}
		if len(f.Mentions) > 0 {
			src.Mentions = append([]string(nil), f.Mentions...)
		}
		if f.MessageID != "" {
			src.CardRef = &SourceCardRef{MessageID: f.MessageID, Kind: SourceKindReply}
		}
		out = append(out, src)
	}
	return out
}

func sourceLabel(agent, project string) string {
	switch {
	case agent != "" && project != "":
		return title(agent) + " · " + title(project)
	case agent != "":
		return title(agent)
	}
	return title(project)
}

// title upper-cases the first rune of s.
func title(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if size == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}
