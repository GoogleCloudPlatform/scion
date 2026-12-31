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
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// RecallOriginalUnavailableText is the deterministic caption spoken/shown when
// an exact-read request cannot access the authorized original reply (for
// example revoked access, missing/unverified parent, truncated/expired body, or
// no focused source).
const (
	RecallOriginalUnavailableText = "The original reply is unavailable."
	RecallOriginalTooLongText     = "The original reply is too long to read verbatim. The full original is linked below."
	RecallAmbiguousSourceText     = "Which reply do you mean?"
)

// focusedSourceRef is one server-held source record cited by the currently
// focused answer or deliberately selected reply card. It is strictly in-memory
// advisory scoping; content is never read from here and access/ownership are
// always rechecked against durable records at read time.
type focusedSourceRef struct {
	MessageID string
	AgentID   string
	Speaker   string
	Project   string
	Kind      recall.FactKind
	Verified  bool
	// Unavailable marks a position whose sender lost access. The slot keeps
	// its place so later ordinals never shift onto a neighbour, but it retains
	// no message, agent, speaker or project content.
	Unavailable bool
}

// focusedAnswer holds the session's active focus ledger entry. Newer unrelated
// card arrivals and hydrated/restored cards never overwrite it. Epoch is the
// connection epoch that wrote it; a ledger from any other epoch is never read.
type focusedAnswer struct {
	UtteranceID string
	Epoch       uint64
	Sources     []focusedSourceRef
}

// availableSources returns the focused sources that still name an item, in
// order, skipping positions marked unavailable.
func (f *focusedAnswer) availableSources() []focusedSourceRef {
	if f == nil {
		return nil
	}
	out := make([]focusedSourceRef, 0, len(f.Sources))
	for _, src := range f.Sources {
		if !src.Unavailable {
			out = append(out, src)
		}
	}
	return out
}

// currentFocusLocked returns the focus ledger written in the current
// connection epoch, or nil. Caller holds s.mu.
func (s *Session) currentFocusLocked() *focusedAnswer {
	if f := s.recall.focus; f != nil && f.Epoch == s.epoch && len(f.Sources) > 0 {
		return f
	}
	return nil
}

// setFocusLocked replaces the focus ledger for the current epoch. Any fresh
// focus or presentation ends a refused-explicit-focus or incomplete-recap
// state and supersedes any uncommitted active catch-up recap so a late
// recap.presented or EOF cannot overwrite this newer choice. Caller holds s.mu.
func (s *Session) setFocusLocked(utteranceID string, sources []focusedSourceRef) {
	s.recall.focus = &focusedAnswer{UtteranceID: utteranceID, Epoch: s.epoch, Sources: sources}
	s.recall.focusRefusedEpoch = 0
	s.recall.incompleteRecapEpoch = 0
	s.supersedeActiveRecapLocked()
}

// noteFocusRefusedLocked records that an explicit focus selection was refused
// in the current epoch. Until a fresh selection or presentation, an
// unqualified follow-up never binds another item. Caller holds s.mu.
func (s *Session) noteFocusRefusedLocked() {
	s.recall.focusRefusedEpoch = s.epoch
	s.supersedeActiveRecapLocked()
}

func (s *Session) focusRefusedLocked() bool {
	return s.recall.focusRefusedEpoch != 0 && s.recall.focusRefusedEpoch == s.epoch
}

func (s *Session) incompleteRecapLocked() bool {
	return s.recall.incompleteRecapEpoch != 0 && s.recall.incompleteRecapEpoch == s.epoch
}

func (s *Session) supersedeActiveRecapLocked() {
	if s.activePlayback != nil && s.activePlayback.Kind == PlaybackKindCatchupRecap {
		s.activePlayback.RecapSuperseded = true
	}
}

// SetRecallFallbackObserver installs an optional content-free callback invoked
// when a recall turn degrades to a deterministic fallback, clarification, or
// unavailable response. Counters/metrics consuming this seam belong to S7.
func (s *Session) SetRecallFallbackObserver(fn func(recall.FallbackReason)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recall.fallbackObserver = fn
}

// FocusedAnswerSources returns a snapshot of the server-held durable source
// references bound to the current focused answer, or nil if nothing is focused.
func (s *Session) FocusedAnswerSources() []recall.SourceRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	avail := s.currentFocusLocked().availableSources()
	if len(avail) == 0 {
		return nil
	}
	out := make([]recall.SourceRef, 0, len(avail))
	for _, src := range avail {
		out = append(out, recall.SourceRef{
			MessageID: src.MessageID,
			AgentID:   src.AgentID,
			Kind:      src.Kind,
		})
	}
	return out
}

// ClearFocus clears the session's in-memory focus ledger.
func (s *Session) ClearFocus() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recall.focus = nil
	s.recall.incompleteRecapEpoch = 0
	s.supersedeActiveRecapLocked()
}

// FocusUnavailableMessage is the non-enumerating recoverable error copy
// emitted when a card.action focus request targets an unknown, unauthorized,
// revoked, or unavailable reply card.
const FocusUnavailableMessage = "That conversation is no longer available."

// HandleFocusCardAction processes card.action focus and clear_focus requests.
// It is strictly read-only (zero sends, zero playback, zero capture side
// effects), treats message_id as an untrusted hint re-authorized against live
// access/durable records, and emits a recoverable focus_unavailable
// session.error on refusal without mutating the focus ledger or closing the
// WebSocket.
func (s *Session) HandleFocusCardAction(ctx context.Context, msg CardActionMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		s.mu.Unlock()
		return err
	}
	s.lastActivity = s.clock()
	if !s.recall.enabled {
		s.refuseFocusLocked()
		s.mu.Unlock()
		return nil
	}
	if msg.Action == CardActionClearFocus {
		s.recall.focus = nil
		s.recall.incompleteRecapEpoch = 0
		s.supersedeActiveRecapLocked()
		s.mu.Unlock()
		return nil
	}

	// CardActionFocus: resolve either a live in-session reply (with live access
	// recheck) or a durable restored/history reply via Recaller.Read.
	recaller := s.recall.recaller
	epoch := s.epoch
	var liveRec *ReplyRecord
	if rec, ok := s.replies[msg.MessageID]; ok && !rec.Dismissed && rec.SenderAgentID != "" {
		cp := *rec
		liveRec = &cp
	}
	s.mu.Unlock()

	if liveRec != nil {
		if recaller != nil {
			ok, err := recaller.CheckAccess(ctx, []recall.Fact{{AgentID: liveRec.SenderAgentID}})
			if err != nil || !ok {
				s.mu.Lock()
				if s.connected && s.reconciled && s.epoch == epoch {
					s.refuseFocusLocked()
				}
				s.mu.Unlock()
				return nil
			}
		}
		s.mu.Lock()
		if s.connected && s.reconciled && s.epoch == epoch {
			s.recordFocusedReplyLocked(liveRec)
		}
		s.mu.Unlock()
		return nil
	}

	// Not in s.replies (e.g. restored/history card after reload, or unknown/forged id):
	// resolve durably through the Hub recaller, which re-authorizes owner,
	// agent standing, and isolation fail-closed.
	if recaller == nil {
		s.mu.Lock()
		if s.connected && s.reconciled && s.epoch == epoch {
			s.refuseFocusLocked()
		}
		s.mu.Unlock()
		return nil
	}

	readTimeout := DefaultRecallReadTimeout
	s.mu.Lock()
	if !s.allowRecallReadLocked() {
		if s.connected && s.reconciled && s.epoch == epoch {
			s.refuseFocusLocked()
		}
		s.mu.Unlock()
		return nil
	}
	if s.recall.readTimeout > 0 {
		readTimeout = s.recall.readTimeout
	}
	s.mu.Unlock()

	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	facts, err := recaller.Read(readCtx, recall.Query{
		Requests: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}},
		SourceRef: &recall.SourceRef{
			MessageID: msg.MessageID,
			Kind:      recall.FactReply,
		},
	})
	cancel()
	if err != nil || facts.Status != recall.StatusOK || len(facts.Facts) != 1 {
		s.mu.Lock()
		if s.connected && s.reconciled && s.epoch == epoch {
			s.refuseFocusLocked()
		}
		s.mu.Unlock()
		return nil
	}
	ok, accessErr := recaller.CheckAccess(ctx, facts.Facts)
	if accessErr != nil || !ok {
		s.mu.Lock()
		if s.connected && s.reconciled && s.epoch == epoch {
			s.refuseFocusLocked()
		}
		s.mu.Unlock()
		return nil
	}

	s.mu.Lock()
	if s.connected && s.reconciled && s.epoch == epoch {
		s.recordFocusedSourcesLocked("", facts.Facts)
	}
	s.mu.Unlock()
	return nil
}

// refuseFocusLocked emits the recoverable focus_unavailable error and records
// the refused explicit selection. The focus ledger itself is not mutated.
// Caller holds s.mu.
func (s *Session) refuseFocusLocked() {
	s.emitErrorLocked(ErrCodeFocusUnavailable, FocusUnavailableMessage, true, "")
	s.noteFocusRefusedLocked()
}

// recordFocusedSourcesLocked updates the focus ledger from the verified or
// fallback source citations of a completed recall turn. Caller holds s.mu.
func (s *Session) recordFocusedSourcesLocked(utteranceID string, cites []recall.Fact) {
	seen := make(map[string]bool, len(cites))
	sources := make([]focusedSourceRef, 0, len(cites))
	for _, f := range cites {
		if f.Kind != recall.FactReply && f.Kind != recall.FactSent {
			continue
		}
		if f.MessageID == "" || f.AgentID == "" || seen[f.MessageID] {
			continue
		}
		seen[f.MessageID] = true
		speaker := f.Speaker
		if f.Kind == recall.FactSent && f.Recipient != "" {
			speaker = f.Recipient
		}
		sources = append(sources, focusedSourceRef{
			MessageID: f.MessageID,
			AgentID:   f.AgentID,
			Speaker:   speaker,
			Project:   f.Project,
			Kind:      f.Kind,
			Verified:  f.Verified,
		})
	}
	if len(sources) == 0 {
		return
	}
	s.setFocusLocked(utteranceID, sources)
	if len(sources) == 1 {
		s.noteForegroundPrimaryFocusLocked(sources[0].AgentID, sources[0].Speaker, sources[0].Project, "")
	}
	s.bindSpokenPresentedToFocusLocked(sources)
}

// bindSpokenPresentedToFocusLocked makes the newest focused answer the list
// that spoken selection ("the second one", "the last one", "play it") resolves
// against, in the order the user heard it. All focused positions are kept (up
// to the recap size) so "the last one" after a long interrupted recap is the
// last item heard; the explicit-list limit does not apply here. An unavailable
// source keeps its position so playback reports it as unavailable instead of
// shifting later items up. Caller holds s.mu.
func (s *Session) bindSpokenPresentedToFocusLocked(sources []focusedSourceRef) {
	entries := make([]spokenEntry, 0, len(sources))
	for _, src := range sources {
		if src.Unavailable {
			if len(entries) >= maxCatchupRecapItems {
				break
			}
			entries = append(entries, spokenEntry{})
			continue
		}
		if src.Kind != recall.FactReply {
			continue
		}
		if len(entries) >= maxCatchupRecapItems {
			break
		}
		rec, ok := s.replies[src.MessageID]
		if !ok || rec.Dismissed || rec.SenderAgentID != src.AgentID {
			entries = append(entries, spokenEntry{MessageID: src.MessageID, SenderAgentID: src.AgentID, Sender: src.Speaker})
			continue
		}
		entries = append(entries, spokenEntry{MessageID: rec.MessageID, SenderAgentID: rec.SenderAgentID, Sender: rec.Sender, Restored: rec.IsBacklog})
	}
	if len(entries) == 0 {
		// No reply sources (for example a sent-message focus): keep the list
		// the user last heard rather than clobbering it.
		return
	}
	s.spokenPresented = spokenPresentation{Epoch: s.epoch, Entries: entries}
}

// recordFocusedReplyLocked updates the focus ledger when the user deliberately
// selects/plays a reply card. Arrivals and restored cards never call this.
// Caller holds s.mu.
func (s *Session) recordFocusedReplyLocked(rec *ReplyRecord) {
	if rec == nil || rec.MessageID == "" || rec.SenderAgentID == "" {
		return
	}
	s.setFocusLocked("", []focusedSourceRef{{
		MessageID: rec.MessageID,
		AgentID:   rec.SenderAgentID,
		Speaker:   rec.Sender,
		Project:   rec.Project,
		Kind:      recall.FactReply,
		Verified:  rec.ParentVerified || rec.isConfirmedProactive(),
	}})
	s.noteForegroundPrimaryFocusLocked(rec.SenderAgentID, rec.Sender, rec.Project, "")
}

// utteranceTextForTurn returns the user's current-turn utterance text when
// available (explicit transcript or final sealed input evidence). It never
// reads source reply content.
func utteranceTextForTurn(in *CommittedTurn, plan ProviderPlan) string {
	if in != nil && strings.TrimSpace(in.Transcript) != "" {
		return in.Transcript
	}
	if plan.Evidence != nil && plan.Evidence.Final && !plan.Evidence.Conflicting && !plan.Evidence.Unavailable {
		if t := strings.TrimSpace(plan.Evidence.Text); t != "" {
			return t
		}
	}
	return ""
}

// normalizeHintToken folds human display names, slugs, and utterance tokens
// into a canonical space-separated alphanumeric form so display-name hints
// like "Build Red" match slug "build-red" and utterance mentions adjacent to
// punctuation or possessives (e.g. "build-red?", "Holly's").
func normalizeHintToken(s string) string {
	var b strings.Builder
	lastSpace := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
			continue
		}
		if !lastSpace && b.Len() > 0 {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func hintMatches(a, b string) bool {
	na, nb := normalizeHintToken(a), normalizeHintToken(b)
	return na != "" && na == nb
}

func utteranceMentionsHint(utterance, hint string) bool {
	nh := normalizeHintToken(hint)
	if nh == "" {
		return false
	}
	nu := normalizeHintToken(utterance)
	return strings.Contains(" "+nu+" ", " "+nh+" ")
}

// pruneFocusedAgentsLocked marks focused sources belonging to revoked or
// unauthorized agent IDs unavailable, keeping every position so later
// ordinals never shift onto a neighbour. epoch is the connection epoch whose
// access check produced revoked; a check from any other epoch never touches the
// current ledger. Caller holds s.mu.
func (s *Session) pruneFocusedAgentsLocked(epoch uint64, revoked map[string]bool) {
	if len(revoked) == 0 || epoch != s.epoch {
		return
	}
	f := s.currentFocusLocked()
	if f == nil {
		return
	}
	for i, src := range f.Sources {
		if !src.Unavailable && revoked[src.AgentID] {
			f.Sources[i] = focusedSourceRef{Unavailable: true}
		}
	}
}

// reFocusPronoun matches an unqualified reference to "the current item".
var reFocusPronoun = regexp.MustCompile(`\b(?:it|its|that one|this one|they|them|their)\b`)

// isUnqualifiedFollowUp reports whether an un-hinted utterance refers to the
// current item without naming a position: a detail request, an exact read, or
// a pronoun reference.
func isUnqualifiedFollowUp(utterance string, exact bool) bool {
	if _, ordinal := focusOrdinal(utterance, maxCatchupRecapItems); ordinal {
		return false
	}
	return exact || isDetailFollowUp(utterance) || reFocusPronoun.MatchString(strings.ToLower(utterance))
}

// buildRecallQueryLocked builds the Hub recall.Query for this turn. A
// positional or detail follow-up binds to the focused answer even when the user
// does not ask for the exact wording. When exact
// is true, it binds strictly to the focused answer's single authorized source
// reply (never silently selecting a newer unrelated card).
//
// When multiple focused sources match, focusCands is returned so the caller can
// re-authorize each candidate via Recaller.CheckAccess outside s.mu before
// either clarifying or binding to a sole surviving authorized source.
// Caller holds s.mu.
func (s *Session) buildRecallQueryLocked(call *recall.ReadCall, exact bool, utterance string) (q recall.Query, preResolved *recall.Facts, preReason recall.FallbackReason, focusCands []focusedSourceRef) {
	q = recall.Query{
		Requests: call.Args.Facts,
		Exact:    exact,
	}

	var targetHint, projectHint string
	for _, fr := range call.Args.Facts {
		if fr.Kind == recall.KindReplies || fr.Kind == recall.KindSent {
			if targetHint == "" && strings.TrimSpace(fr.TargetHint) != "" {
				targetHint = strings.TrimSpace(fr.TargetHint)
			}
			if projectHint == "" && strings.TrimSpace(fr.ProjectHint) != "" {
				projectHint = strings.TrimSpace(fr.ProjectHint)
			}
		}
	}

	now := s.clock().UTC()
	focus := s.currentFocusLocked()

	// When the user's current utterance is known and does NOT name the
	// model-supplied hint (e.g. bare "read it all" / "what did they say
	// exactly?"), treat the turn as un-hinted so an untrusted model hint cannot
	// bypass the focused answer.
	if strings.TrimSpace(utterance) != "" {
		if targetHint != "" && !utteranceMentionsHint(utterance, targetHint) {
			targetHint = ""
		}
		if projectHint != "" && !utteranceMentionsHint(utterance, projectHint) {
			projectHint = ""
		}
	}

	// After an unconfirmed interrupted catch-up recap (focus is nil and
	// incompleteRecapEpoch == s.epoch), clarify aloud with zero source reads
	// for any ordinal follow-up (even when carrying a speaker/project hint)
	// and for any un-hinted detail/exact/pronoun follow-up, while allowing
	// independent explicit non-ordinal requests.
	if focus == nil && s.incompleteRecapLocked() {
		_, ordinal := focusOrdinal(utterance, maxCatchupRecapItems)
		if ordinal || (targetHint == "" && projectHint == "" && isUnqualifiedFollowUp(utterance, exact)) {
			f := recall.Facts{
				Status: recall.StatusNeedsTarget,
				Reason: IncompleteRecapClarifyReason,
				AsOf:   now,
			}
			return q, &f, recall.FallbackReasonAmbiguousSource, nil
		}
	}

	// Un-hinted follow-up that points into the focused answer by position
	// ("the second one") or asks for more depth ("tell me more"), whether or
	// not it wants the exact wording: bind to the ordered focused source, or
	// clarify among them, never to a newer unrelated card.
	if targetHint == "" && projectHint == "" {
		// After a refused explicit focus selection, an unqualified follow-up
		// never binds another item until a fresh selection or presentation.
		if s.focusRefusedLocked() && isUnqualifiedFollowUp(utterance, exact) {
			f := recall.Facts{Status: recall.StatusEmpty, AsOf: now}
			return q, &f, recall.FallbackReasonOriginalUnavailable, nil
		}
		if bq, pr, prReason, cands, handled := bindFocusedFollowUp(q, focus, utterance, now); handled {
			return bq, pr, prReason, cands
		}
	} else if bq, pr, prReason, handled := bindHintedOrdinal(q, focus, utterance, targetHint, projectHint, now); handled {
		// Confirmed hint plus a position, whether or not it wants the exact
		// wording: the position picks the slot and the hint must agree.
		return bq, pr, prReason, nil
	}
	if !exact {
		return q, nil, recall.FallbackReasonNone, nil
	}

	// Un-hinted exact follow-up: must bind strictly to the focused answer's
	// source reply; never silently pick the newest card.
	if targetHint == "" && projectHint == "" {
		avail := focus.availableSources()
		if len(avail) == 0 {
			f := recall.Facts{Status: recall.StatusNeedsTarget, AsOf: now}
			return q, &f, recall.FallbackReasonOriginalUnavailable, nil
		}
		if len(avail) > 1 {
			return q, nil, recall.FallbackReasonAmbiguousSource, avail
		}
		q, pr, prReason := bindSingleFocusedSource(q, avail[0], now)
		return q, pr, prReason, nil
	}

	// Hinted exact read: if the focus ledger has entries, match using normalized
	// display-name/slug comparison so display names bind to focus rather than
	// falling through to an unbound newest-reply read.
	if avail := focus.availableSources(); len(avail) > 0 {
		var matched []focusedSourceRef
		for _, src := range avail {
			if targetHint != "" && !hintMatches(src.Speaker, targetHint) {
				continue
			}
			if projectHint != "" && !hintMatches(src.Project, projectHint) {
				continue
			}
			matched = append(matched, src)
		}
		if len(matched) == 1 {
			q, pr, prReason := bindSingleFocusedSource(q, matched[0], now)
			return q, pr, prReason, nil
		}
		if len(matched) > 1 {
			return q, nil, recall.FallbackReasonAmbiguousSource, matched
		}
		// If no utterance text confirmed the hint (pure audio turn), do not let
		// an unverified model hint bypass an active focus to read the newest
		// card of another agent; clarify against active focus instead.
		if strings.TrimSpace(utterance) == "" {
			cands := avail
			if len(cands) > 1 {
				return q, nil, recall.FallbackReasonAmbiguousSource, cands
			}
			f := recall.Facts{Status: recall.StatusNeedsTarget, AsOf: now}
			return q, &f, recall.FallbackReasonAmbiguousSource, nil
		}
	}

	// Direct exact read for an explicit target named by the user (or when no
	// focus is active): keep only the confirmed matching FactRequest so extra
	// unmentioned secondary requests cannot inject an unrelated agent's reply,
	// and pass extracted topic terms so the Hub resolves the requested topic
	// rather than silently returning the newest reply.
	var filtered []recall.FactRequest
	for _, fr := range call.Args.Facts {
		if fr.Kind != recall.KindReplies && fr.Kind != recall.KindSent {
			continue
		}
		if targetHint != "" && !hintMatches(fr.TargetHint, targetHint) {
			continue
		}
		if projectHint != "" && fr.ProjectHint != "" && !hintMatches(fr.ProjectHint, projectHint) {
			continue
		}
		filtered = append(filtered, fr)
		break
	}
	if len(filtered) > 0 {
		q.Requests = filtered
	}
	q.TopicTerms = recall.ExtractTopicTerms(utterance, targetHint, projectHint)
	return q, nil, recall.FallbackReasonNone, nil
}

func bindSingleFocusedSource(q recall.Query, src focusedSourceRef, now time.Time) (recall.Query, *recall.Facts, recall.FallbackReason) {
	if src.MessageID == "" || src.AgentID == "" {
		f := recall.Facts{Status: recall.StatusUnavailable, AsOf: now}
		return q, &f, recall.FallbackReasonOriginalUnavailable
	}
	if src.Kind == recall.FactReply && !src.Verified {
		f := recall.Facts{Status: recall.StatusUnavailable, AsOf: now}
		return q, &f, recall.FallbackReasonMissingParent
	}
	q.SourceRef = &recall.SourceRef{
		MessageID: src.MessageID,
		AgentID:   src.AgentID,
		Kind:      src.Kind,
	}
	return q, nil, recall.FallbackReasonNone
}

func candidatesFromFocusedSources(sources []focusedSourceRef) []recall.Candidate {
	seen := make(map[recall.Candidate]bool, len(sources))
	out := make([]recall.Candidate, 0, len(sources))
	for _, src := range sources {
		c := recall.Candidate{Agent: src.Speaker, Project: src.Project}
		if c.Label() == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
		if len(out) == recall.MaxCandidates {
			break
		}
	}
	return out
}

// decideRecallOutcomeWithIntent selects the presentation of a recall turn,
// preserving existing safe fallbacks and enforcing strict exact-read rules
// when exact is true.
func decideRecallOutcomeWithIntent(spoken SpokenResponse, facts recall.Facts, exact bool, intent recall.ReadIntent, preReason recall.FallbackReason) recallOutcome {
	if exact {
		return decideExactRecallOutcome(spoken, facts, preReason)
	}
	out := decideRecallOutcome(spoken, facts)
	switch out.state {
	case AnswerSourceVerified:
		out.fallbackReason = recall.FallbackReasonNone
	case AnswerSourceUnverifiedFallback:
		if intent == recall.ReadIntentSummary {
			out.fallbackReason = recall.FallbackReasonSummaryVerifyFailed
		} else {
			out.fallbackReason = recall.FallbackReasonGroundingFailed
		}
	case AnswerSourceLookupTimeout:
		out.fallbackReason = recall.FallbackReasonLookupTimeout
	case AnswerSourceUnavailable:
		switch facts.Status {
		case recall.StatusAmbiguous, recall.StatusNeedsTarget:
			out.fallbackReason = recall.FallbackReasonAmbiguousSource
		case recall.StatusEmpty:
			out.fallbackReason = recall.FallbackReasonOriginalUnavailable
		default:
			out.fallbackReason = recall.FallbackReasonLookupUnavailable
		}
	}
	return out
}

func decideExactRecallOutcome(spoken SpokenResponse, facts recall.Facts, preReason recall.FallbackReason) recallOutcome {
	text := strings.TrimSpace(spoken.Text)
	out := recallOutcome{asOf: facts.AsOf, frames: spoken.FrameCount, answerKind: s3AnswerKind(facts)}
	switch facts.Status {
	case recall.StatusTimeout:
		out.state, out.text, out.fallbackReason = AnswerSourceLookupTimeout, RecallTimeoutText, recall.FallbackReasonLookupTimeout
	case recall.StatusAmbiguous, recall.StatusNeedsTarget:
		reason := preReason
		if reason == recall.FallbackReasonNone {
			reason = recall.FallbackReasonAmbiguousSource
		}
		caption := clarificationText(facts)
		if facts.Status == recall.StatusAmbiguous && len(facts.Candidates) < 2 {
			caption = RecallAmbiguousSourceText
		}
		out.state, out.text, out.fallbackReason = AnswerSourceUnavailable, caption, reason
	case recall.StatusEmpty, recall.StatusUnavailable:
		reason := preReason
		if reason == recall.FallbackReasonNone {
			reason = recall.FallbackReasonOriginalUnavailable
		}
		out.state, out.text, out.fallbackReason = AnswerSourceUnavailable, RecallOriginalUnavailableText, reason
	default:
		if len(facts.Facts) == 0 {
			out.state, out.text, out.fallbackReason = AnswerSourceUnavailable, RecallOriginalUnavailableText, recall.FallbackReasonOriginalUnavailable
			return out
		}
		if len(facts.Facts) > 1 {
			out.state, out.text, out.fallbackReason = AnswerSourceUnavailable, RecallAmbiguousSourceText, recall.FallbackReasonAmbiguousSource
			return out
		}
		for _, f := range facts.Facts {
			if f.Kind == recall.FactReply && !f.Verified {
				out.state, out.text, out.fallbackReason = AnswerSourceUnavailable, RecallOriginalUnavailableText, recall.FallbackReasonMissingParent
				return out
			}
			if (f.Kind == recall.FactReply || f.Kind == recall.FactSent) && (f.Truncated || strings.TrimSpace(f.QuotedText) == "") {
				out.state, out.text, out.fallbackReason = AnswerSourceUnavailable, RecallOriginalUnavailableText, recall.FallbackReasonOriginalUnavailable
				return out
			}
		}
		out.cites = facts.Facts
		if recall.ExactQuoteExceedsSpeechLimit(facts) {
			// Original exceeds ValidateGrounded's V6 400-rune speech cap:
			// disclose once cleanly, keep the full original accessible via the
			// linked source card, and never call altered speech exact.
			out.state, out.text = AnswerSourceUnverifiedFallback, RecallOriginalTooLongText
			out.fallbackReason = recall.FallbackReasonOriginalTooLong
			return out
		}
		if text != "" && len(recall.ValidateExactRead(text, facts, recall.GroundingContext{})) == 0 {
			out.state, out.text, out.speak = AnswerSourceVerified, text, true
			out.fallbackReason = recall.FallbackReasonNone
		} else {
			// Model paraphrased/summarized or failed whole-quote validation:
			// never pass a summary as a quote; preserve existing safe fallback.
			out.state, out.text = AnswerSourceUnverifiedFallback, fallbackText(facts)
			out.fallbackReason = recall.FallbackReasonGroundingFailed
		}
	}
	return out
}
