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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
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

// Deterministic recall captions. They use only Hub data and never claim a send.
const (
	RecallUnavailableText   = "I couldn't check that right now."
	RecallEmptyText         = "I don't have a reply I can share for that."
	RecallTimeoutText       = "Couldn't check the Hub right now."
	RecallAccessChangedText = "That source is no longer available to you."
	RecallNeedsTargetText   = "Which agent do you mean?"
)

// Recall defaults.
const (
	DefaultRecallReadTimeout   = 3 * time.Second
	DefaultRecallCheckingDelay = 300 * time.Millisecond
	// DefaultRecallReadsPerMinute bounds recall reads per session so a model
	// cannot be used to scrape history.
	DefaultRecallReadsPerMinute = 10
)

type recallState struct {
	recaller      Recaller
	enabled       bool
	readTimeout   time.Duration
	checkingDelay time.Duration
	readsPerMin   int
	reads         []time.Time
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
	state      AnswerSourceState
	answerKind AnswerKind
	text       string
	speak      bool
	frames     int
	cites      []recall.Fact
	asOf       time.Time
}

// runRecallTurnLocked runs one bounded read round trip. It is entered with s.mu
// held and releases it before returning. It never calls the dispatcher and
// never writes Hub state: a read cannot send, ack, mark played or retry.
func (s *Session) runRecallTurnLocked(ctx context.Context, in *CommittedTurn, turnEpoch, turnID uint64, plan ProviderPlan) error {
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
	allowed := s.allowRecallReadLocked()
	readTimeout := s.recall.readTimeout
	if readTimeout <= 0 {
		readTimeout = DefaultRecallReadTimeout
	}
	checkingDelay := s.recall.checkingDelay
	if checkingDelay == 0 {
		checkingDelay = DefaultRecallCheckingDelay
	}
	s.mu.Unlock()

	// 1. Read durable facts. The checking state is shown only if the read is
	// still outstanding after checkingDelay.
	facts := recall.Facts{Status: recall.StatusUnavailable}
	if recaller != nil && enabled && allowed {
		facts = s.readWithChecking(ctx, recaller, call, in.UtteranceID, reqID, turnEpoch, turnID, readTimeout, checkingDelay)
	}
	if facts.AsOf.IsZero() {
		facts.AsOf = s.clock().UTC()
	}

	s.mu.Lock()
	if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_recall_read")
		s.mu.Unlock()
		return nil
	}
	unknownCands := s.candidateUnknownSendsLocked(call, facts)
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
		if notify != nil {
			notify()
		}
		return &ProviderStageError{Stage: ErrorStageReceiptResponse, Err: err, Handled: true}
	}

	out := decideRecallOutcome(spoken, facts)

	// 3. Synthesize audio (releases and retakes s.mu), then re-authorize the
	// cited sources immediately before anything is emitted, so a revocation
	// during synthesis suppresses source details, caption and audio.
	var frames [][]byte
	if out.speak && s.speechAllowedForTurnLocked() {
		fc := out.frames
		if fc <= 0 {
			fc = 4
		}
		f, synthErr := s.synthesizeLocked(ctx, call.ProviderToolCallID, out.text, fc)
		if synthErr == nil {
			frames = f
		}
		if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_recall_synthesis")
			s.mu.Unlock()
			return nil
		}
	}
	s.mu.Unlock()

	// Only cited facts are re-authorized here. Candidate labels (ambiguous and
	// needs_target) and empty outcomes carry no reply content: just agent and
	// project names the caller was authorized to see at read time, moments ago.
	if len(out.cites) > 0 && recaller != nil {
		ok, accessErr := recaller.CheckAccess(ctx, out.cites)
		if accessErr != nil || !ok {
			out = recallOutcome{state: AnswerSourceAccessChanged, text: RecallAccessChangedText, asOf: facts.AsOf}
			frames = nil
		}
	}

	s.mu.Lock()
	if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_recall_emit")
		s.mu.Unlock()
		return nil
	}
	if s.activePlayback != nil {
		frames = nil
	}
	s.emitAnswerSourceLocked(in.UtteranceID, reqID, out)
	if len(frames) > 0 && s.canEmitAudioLocked() {
		if err := s.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, out.text, frames, captionCorrelation{UtteranceID: in.UtteranceID}); err == nil {
			s.mu.Unlock()
			return nil
		}
	}
	s.emitTextReceiptLocked("", in.UtteranceID, out.text)
	s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", in.UtteranceID)
	if s.inFlightTurnID == turnID {
		s.inFlightTurnID = 0
		s.inFlightCancel = nil
	}
	if s.canEmitAudioLocked() && s.activePlayback == nil {
		s.drainOrOfferCatchupLocked(ctx)
	}
	s.mu.Unlock()
	return nil
}

// readWithChecking calls the Hub read with a bounded timeout and emits a
// checking state only if it is still outstanding after checkingDelay.
func (s *Session) readWithChecking(ctx context.Context, r Recaller, call *recall.ReadCall, utteranceID, reqID string, turnEpoch, turnID uint64, timeout, checkingDelay time.Duration) recall.Facts {
	done := false
	var timer *time.Timer
	showChecking := func() {
		s.mu.Lock()
		if done || !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
			s.mu.Unlock()
			return
		}
		_ = s.emitMessageLocked(AnswerSourceMessage{
			V: ProtocolVersion, Type: TypeAnswerSource, Epoch: s.epoch,
			UtteranceID: utteranceID, RequestID: reqID, State: AnswerSourceChecking,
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

	readCtx, cancel := context.WithTimeout(ctx, timeout)
	facts, err := r.Read(readCtx, recall.Query{Requests: call.Args.Facts})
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
		return recall.Facts{Status: recall.StatusTimeout, AsOf: s.clock().UTC()}
	case err != nil:
		return recall.Facts{Status: recall.StatusUnavailable, AsOf: s.clock().UTC()}
	}
	return facts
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
	s.emitTextReceiptLocked("", utteranceID, text)
}

// emitAnswerSourceLocked emits the terminal answer.source for an outcome. Only
// verified and fallback outcomes carry source details.
func (s *Session) emitAnswerSourceLocked(utteranceID, reqID string, out recallOutcome) {
	if !s.recall.enabled {
		return
	}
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
	}
	_ = s.emitMessageLocked(msg)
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
