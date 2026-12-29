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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

const (
	maxPresentedProactiveUpdates = 16
	// DefaultActiveUpdateTTL bounds how long a presented proactive update
	// remains eligible for implicit hands-free triage without explicit mention.
	DefaultActiveUpdateTTL = 2 * time.Minute
	// DefaultActiveDigestTTL bounds how long an active grouped catch-up digest
	// offer remains eligible for hands-free "Yes"/"Later" responses.
	DefaultActiveDigestTTL = 2 * time.Minute
)

// ProactiveDigestOfferRef tracks an active grouped catch-up digest offer on
// Session with a bounded lifetime (ptone/scion#12549 §4.4).
type ProactiveDigestOfferRef struct {
	DigestID  string
	Items     []ProactiveUpdateRef
	OfferedAt time.Time
}

// ErrProactiveRevisionConflict is returned by ProactiveTriager when a live
// revision check detects that the target update was modified concurrently.
var ErrProactiveRevisionConflict = errors.New("proactive update revision conflict")

// PrimaryFocusRef captures the user's original conversation focus (e.g.
// "Design" / "the mockup") independently from any temporary proactive update
// triage focus.
type PrimaryFocusRef struct {
	Label          string
	Topic          string
	AgentID        string
	ConversationID string
	Project        string
}

// ProactiveUpdateRef identifies a proactive update that was actually spoken or
// explicitly presented/opened in this session. Unheard background updates are
// never stored as activeUpdateRef.
type ProactiveUpdateRef struct {
	UpdateID        string
	Revision        int64
	SenderAgentID   string
	Sender          string
	ProjectID       string
	Project         string
	Category        string // "blocker" | "completion" | "decision"
	Topic           string
	Summary         string
	SourceMessageID string
	ConversationID  string
	DecisionID      string
	Sensitive       bool
	PresentedAt     time.Time
}

// ProactiveSourceDetail holds the live-authorized source message/report
// retrieved via #12544's verified read path (Deps.ReadRecall).
type ProactiveSourceDetail struct {
	Allowed         bool
	Sender          string
	Project         string
	Category        string
	DecisionPending bool
	Sensitive       bool
	Summary         string
	DetailText      string
	LacksDetail     bool
}

// ProactiveTriager bridges Session hands-free triage intents to Hub durable
// operations (live source visibility re-verification, #12544 ReadRecall, and
// revision-checked later/dismiss). Implementations must never approve
// decisions, never write #12551 personal memory, and never send messages.
type ProactiveTriager interface {
	CheckAndReadUpdate(ctx context.Context, ref ProactiveUpdateRef) (ProactiveSourceDetail, error)
	DeferUpdate(ctx context.Context, updateID string, expectedRevision int64, mode string) error
	DismissUpdate(ctx context.Context, updateID string, expectedRevision int64) error
}

// SetProactiveTriager installs the Hub-backed hands-free proactive triage seam.
func (s *Session) SetProactiveTriager(t ProactiveTriager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proactiveTriager = t
}

// SetProactiveDigestObserver installs optional content-free metric callbacks
// invoked when a user reads digest highlights or defers a digest offer.
func (s *Session) SetProactiveDigestObserver(onHighlightsRead, onDeferred func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onDigestHighlightsRead = onHighlightsRead
	s.onDigestDeferred = onDeferred
}

// RecordActiveDigestOffer installs an active grouped catch-up digest offer on
// the session without modifying primaryFocus.
func (s *Session) RecordActiveDigestOffer(ref ProactiveDigestOfferRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ref.OfferedAt.IsZero() {
		ref.OfferedAt = s.clock().UTC()
	}
	itemsCopy := make([]ProactiveUpdateRef, len(ref.Items))
	copy(itemsCopy, ref.Items)
	for i := range itemsCopy {
		if itemsCopy[i].Sensitive {
			itemsCopy[i].Summary = ""
		}
	}
	ref.Items = itemsCopy
	s.activeDigestOffer = &ref
}

// ActiveDigestOffer returns the active grouped catch-up digest offer, if any.
func (s *Session) ActiveDigestOffer() (ProactiveDigestOfferRef, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeDigestOffer == nil {
		return ProactiveDigestOfferRef{}, false
	}
	cp := *s.activeDigestOffer
	cp.Items = make([]ProactiveUpdateRef, len(s.activeDigestOffer.Items))
	copy(cp.Items, s.activeDigestOffer.Items)
	return cp, true
}

// ClearActiveDigestOffer clears any active grouped catch-up digest offer
// without disturbing primaryFocus.
func (s *Session) ClearActiveDigestOffer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeDigestOffer = nil
}

// SetPrimaryFocus records the user's primary conversation focus (e.g. Design /
// mockup). Speaking or presenting a proactive update never overwrites this.
func (s *Session) SetPrimaryFocus(ref PrimaryFocusRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := ref
	s.primaryFocus = &cp
}

// noteForegroundPrimaryFocusLocked updates primaryFocus from normal
// (non-proactive) foreground activity such as an accepted dispatch or focused
// recall source. Never overwrites primaryFocus while proactive triage is active.
func (s *Session) noteForegroundPrimaryFocusLocked(agentID, label, project, conversationID string) {
	if s.activeUpdateRef != nil {
		return
	}
	resolvedLabel := strings.TrimSpace(label)
	if agentID != "" {
		for _, a := range s.directory {
			if a.AgentID == agentID && strings.TrimSpace(a.DisplayName) != "" {
				resolvedLabel = strings.TrimSpace(a.DisplayName)
				if project == "" {
					project = a.Project
				}
				break
			}
		}
	}
	if resolvedLabel == "" && agentID == "" && conversationID == "" {
		return
	}
	prevTopic := ""
	if s.primaryFocus != nil &&
		((agentID != "" && s.primaryFocus.AgentID == agentID) ||
			(resolvedLabel != "" && strings.EqualFold(s.primaryFocus.Label, resolvedLabel))) {
		prevTopic = s.primaryFocus.Topic
	}
	s.primaryFocus = &PrimaryFocusRef{
		Label:          resolvedLabel,
		Topic:          prevTopic,
		AgentID:        agentID,
		ConversationID: conversationID,
		Project:        project,
	}
}

// PrimaryFocus returns the current primary conversation focus, if set.
func (s *Session) PrimaryFocus() (PrimaryFocusRef, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.primaryFocus == nil {
		return PrimaryFocusRef{}, false
	}
	return *s.primaryFocus, true
}

// PresentProactiveUpdate records that a proactive update card was explicitly
// opened or presented in this session, setting activeUpdateRef without
// modifying primaryFocus. Never call this for unheard background updates.
func (s *Session) PresentProactiveUpdate(ref ProactiveUpdateRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordPresentedUpdateLocked(ref)
}

// RecordSpokenProactiveUpdate records that a proactive update was spoken aloud
// in this session, setting activeUpdateRef without modifying primaryFocus.
func (s *Session) RecordSpokenProactiveUpdate(ref ProactiveUpdateRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordPresentedUpdateLocked(ref)
}

// UpdateActiveUpdateRevision propagates a settled store revision (e.g. after
// CompleteSpeechAttempt / InterruptSpeechAttempt) onto activeUpdateRef and the
// presentedUpdates list so subsequent hands-free CAS actions ("Later",
// "Dismiss") pass the current revision instead of a stale pre-settlement one.
func (s *Session) UpdateActiveUpdateRevision(updateID string, revision int64) {
	if strings.TrimSpace(updateID) == "" || revision <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeUpdateRef != nil && s.activeUpdateRef.UpdateID == updateID && revision > s.activeUpdateRef.Revision {
		s.activeUpdateRef.Revision = revision
	}
	for i := range s.presentedUpdates {
		if s.presentedUpdates[i].UpdateID == updateID && revision > s.presentedUpdates[i].Revision {
			s.presentedUpdates[i].Revision = revision
		}
	}
}

// ProactiveSummaryTriager is an optional extension of ProactiveTriager for
// summary-only callers (such as digest highlight acceptance) that re-verify
// live access and sensitivity without fetching quoted detail via ReadRecall.
type ProactiveSummaryTriager interface {
	CheckUpdateSummary(ctx context.Context, ref ProactiveUpdateRef) (ProactiveSourceDetail, error)
}

func (s *Session) recordPresentedUpdateLocked(ref ProactiveUpdateRef) {
	if strings.TrimSpace(ref.UpdateID) == "" {
		return
	}
	if ref.PresentedAt.IsZero() {
		ref.PresentedAt = s.clock().UTC()
	}
	if ref.Sensitive {
		ref.Summary = ""
	}
	cp := ref
	s.activeUpdateRef = &cp

	// Deduplicate by UpdateID, moving the most recently presented to the end.
	kept := s.presentedUpdates[:0]
	for _, existing := range s.presentedUpdates {
		if existing.UpdateID != ref.UpdateID {
			kept = append(kept, existing)
		}
	}
	kept = append(kept, cp)
	if len(kept) > maxPresentedProactiveUpdates {
		kept = kept[len(kept)-maxPresentedProactiveUpdates:]
	}
	s.presentedUpdates = kept
}

// ActiveUpdateRef returns the currently active presented proactive update
// reference, if any.
func (s *Session) ActiveUpdateRef() (ProactiveUpdateRef, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeUpdateRef == nil {
		return ProactiveUpdateRef{}, false
	}
	return *s.activeUpdateRef, true
}

// ClearActiveUpdateRef clears the temporary proactive update triage focus
// without disturbing primaryFocus, removing the cleared update from
// presentedUpdates so it cannot cause future ambiguity.
func (s *Session) ClearActiveUpdateRef() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeUpdateRef != nil {
		s.removePresentedUpdateLocked(s.activeUpdateRef.UpdateID)
		s.activeUpdateRef = nil
	}
}

func (s *Session) removePresentedUpdateLocked(updateID string) {
	if updateID == "" || len(s.presentedUpdates) == 0 {
		return
	}
	kept := s.presentedUpdates[:0]
	for _, existing := range s.presentedUpdates {
		if existing.UpdateID != updateID {
			kept = append(kept, existing)
		}
	}
	s.presentedUpdates = kept
}

func (s *Session) pruneExpiredPresentedUpdatesLocked(now time.Time) {
	if len(s.presentedUpdates) == 0 {
		return
	}
	kept := s.presentedUpdates[:0]
	for _, existing := range s.presentedUpdates {
		if !existing.PresentedAt.IsZero() && now.Sub(existing.PresentedAt) > DefaultActiveUpdateTTL {
			continue
		}
		kept = append(kept, existing)
	}
	s.presentedUpdates = kept
}

type proactiveTriageIntent int

const (
	proactiveIntentNone proactiveTriageIntent = iota
	proactiveIntentReturnPrimary
	proactiveIntentLater
	proactiveIntentDismiss
	proactiveIntentDetails
	proactiveIntentFollowUpSend
	proactiveIntentDecisionApproveRefusal
)

func trimTriagePunct(s string) string {
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s), ".!?"))
}

func classifyProactiveTriageIntent(utterance string, active *ProactiveUpdateRef, presented []ProactiveUpdateRef, primary *PrimaryFocusRef, tc *ProviderToolCall) (proactiveTriageIntent, string) {
	norm := trimTriagePunct(strings.ToLower(utterance))
	if norm == "" {
		if tc != nil && toolCallTargetsActiveUpdate(tc, active) {
			return proactiveIntentFollowUpSend, strings.TrimSpace(tc.Body)
		}
		return proactiveIntentNone, ""
	}

	// 1. Return to primary topic: tightly anchored phrases only (never hijack
	// multi-clause commands like "go back to the repo and run tests").
	if isReturnPrimaryPhrase(norm, primary) {
		return proactiveIntentReturnPrimary, ""
	}

	// 2. Defer: whole-utterance or tightly bounded defer phrases only (never
	// hijack "later today tell Bob hello").
	if mode, ok := matchDeferPhrase(norm); ok {
		return proactiveIntentLater, mode
	}

	// 3. Dismiss: tightly bounded dismiss phrases only.
	if isDismissPhrase(norm) {
		return proactiveIntentDismiss, ""
	}

	// 4. Decision voice-approval refusal (hard safety invariant).
	if active != nil && strings.EqualFold(active.Category, "decision") && isDecisionApprovePhrase(norm) {
		return proactiveIntentDecisionApproveRefusal, ""
	}

	// 5. Follow-up send: only when explicitly addressing a presented update
	// sender by pronoun ("tell them ...") or sender name, or when a model tool
	// call targets the active update sender (never hijack sends to another agent).
	if isPronounOrPresentedSenderFollowUp(norm, active, presented) {
		return proactiveIntentFollowUpSend, extractFollowUpBody(utterance, active, presented)
	}
	if tc != nil && toolCallTargetsActiveUpdate(tc, active) {
		return proactiveIntentFollowUpSend, strings.TrimSpace(tc.Body)
	}

	// 6. Details / recall: tightly bounded detail questions only.
	if isDetailsQuestion(norm, active) {
		return proactiveIntentDetails, ""
	}

	return proactiveIntentNone, ""
}

func isReturnPrimaryPhrase(norm string, primary *PrimaryFocusRef) bool {
	// Strip optional polite lead-in ("okay, ", "never mind, ", "let's go ").
	clean := norm
	for _, lead := range []string{"okay, ", "okay ", "ok, ", "ok ", "never mind, ", "never mind ", "nevermind, ", "nevermind ", "let's go ", "lets go "} {
		if strings.HasPrefix(clean, lead) {
			clean = strings.TrimSpace(clean[len(lead):])
			break
		}
	}
	switch clean {
	case "back to the mockup", "back to mockup", "back to what i was doing", "back to what we were doing", "return to the mockup":
		return true
	}
	if primary != nil {
		if topic := trimTriagePunct(strings.ToLower(primary.Topic)); topic != "" {
			if clean == "back to "+topic || clean == "return to "+topic || clean == "back to the "+topic || clean == "return to the "+topic {
				return true
			}
		}
		if label := trimTriagePunct(strings.ToLower(primary.Label)); label != "" {
			if clean == "back to "+label || clean == "return to "+label {
				return true
			}
		}
	}
	return false
}

func matchDeferPhrase(norm string) (string, bool) {
	switch norm {
	case "later", "not now", "remind me later", "defer", "defer that", "defer it", "defer that update", "defer the update", "snooze", "snooze that", "snooze it", "snooze that update", "snooze the update", "later next session":
		return "next_session", true
	case "later in an hour", "remind me in an hour", "remind me in 1 hour", "snooze for an hour", "snooze for 1 hour", "snooze 1 hour", "snooze 1h", "later 1h":
		return "1h", true
	}
	return "", false
}

func isDismissPhrase(norm string) bool {
	switch norm {
	case "dismiss", "dismiss it", "dismiss that", "dismiss that update", "dismiss the update", "clear that update", "clear the update":
		return true
	}
	return false
}

func isDecisionApprovePhrase(norm string) bool {
	switch norm {
	case "approve", "approve it", "approve that", "approve the decision", "yes approve", "yes, approve", "yes approve it", "yes, approve it":
		return true
	}
	return false
}

func isPronounOrPresentedSenderFollowUp(norm string, active *ProactiveUpdateRef, presented []ProactiveUpdateRef) bool {
	for _, p := range []string{"tell them ", "ask them ", "reply to them ", "send them "} {
		if strings.HasPrefix(norm, p) {
			return true
		}
	}
	checkSender := func(sender string) bool {
		sLower := strings.ToLower(strings.TrimSpace(sender))
		if sLower == "" {
			return false
		}
		for _, p := range []string{"tell " + sLower + " ", "ask " + sLower + " ", "reply to " + sLower + " "} {
			if strings.HasPrefix(norm, p) {
				return true
			}
		}
		return false
	}
	if active != nil && checkSender(active.Sender) {
		return true
	}
	for _, u := range presented {
		if checkSender(u.Sender) {
			return true
		}
	}
	return false
}

func toolCallTargetsActiveUpdate(tc *ProviderToolCall, active *ProactiveUpdateRef) bool {
	if tc == nil || active == nil {
		return false
	}
	th := strings.TrimSpace(tc.TargetHint)
	if th == "" {
		return false
	}
	if strings.EqualFold(th, "them") {
		return true
	}
	return active.Sender != "" && strings.EqualFold(th, strings.TrimSpace(active.Sender))
}

func isDetailsQuestion(norm string, active *ProactiveUpdateRef) bool {
	switch norm {
	case "what failed", "what broke", "what happened", "tell me more", "more details",
		"what are the details", "read the report", "what's the decision",
		"what is the decision", "what do they need", "what did they say",
		"what's the update", "what is the update":
		return true
	}
	if active != nil && strings.TrimSpace(active.Sender) != "" {
		sLower := strings.ToLower(strings.TrimSpace(active.Sender))
		if norm == "what did "+sLower+" say" || norm == "what failed in "+sLower || norm == "tell me more about "+sLower {
			return true
		}
	}
	return false
}

func extractFollowUpBody(utterance string, active *ProactiveUpdateRef, presented []ProactiveUpdateRef) string {
	trimmed := strings.TrimSpace(utterance)
	lower := strings.ToLower(trimmed)
	prefixes := []string{
		"tell them to ",
		"tell them ",
		"ask them to ",
		"ask them ",
		"reply to them ",
		"send them ",
	}
	addSender := func(sender string) {
		sLower := strings.ToLower(strings.TrimSpace(sender))
		if sLower == "" {
			return
		}
		prefixes = append(prefixes,
			"tell "+sLower+" to ",
			"tell "+sLower+" ",
			"ask "+sLower+" to ",
			"ask "+sLower+" ",
			"reply to "+sLower+" ",
		)
	}
	if active != nil {
		addSender(active.Sender)
	}
	for _, u := range presented {
		addSender(u.Sender)
	}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			body := strings.TrimSpace(trimmed[len(p):])
			if body != "" {
				return body
			}
		}
	}
	return trimmed
}

// resolvePresentedTarget resolves which presented proactive update an
// utterance refers to. If multiple updates were presented in this session and
// the utterance does not name one unambiguously, ambiguous is returned true
// with the candidate sender labels.
func (s *Session) resolvePresentedTargetLocked(utterance string) (target ProactiveUpdateRef, ambiguous bool, candidateLabels []string) {
	if s.activeUpdateRef == nil {
		return ProactiveUpdateRef{}, false, nil
	}
	s.pruneExpiredPresentedUpdatesLocked(s.clock().UTC())
	if len(s.presentedUpdates) <= 1 {
		return *s.activeUpdateRef, false, nil
	}

	norm := normalizeHintToken(utterance)
	var matched []ProactiveUpdateRef
	for _, u := range s.presentedUpdates {
		sTok := normalizeHintToken(u.Sender)
		tTok := normalizeHintToken(u.Topic)
		pTok := normalizeHintToken(u.Project)
		if (sTok != "" && strings.Contains(" "+norm+" ", " "+sTok+" ")) ||
			(tTok != "" && strings.Contains(" "+norm+" ", " "+tTok+" ")) ||
			(pTok != "" && strings.Contains(" "+norm+" ", " "+pTok+" ")) {
			matched = append(matched, u)
		}
	}
	if len(matched) == 1 {
		return matched[0], false, nil
	}

	// Multiple presented updates and utterance didn't name one uniquely.
	candidates := s.presentedUpdates
	if len(matched) > 1 {
		candidates = matched
	}
	seen := make(map[string]bool, len(candidates))
	for _, u := range candidates {
		lbl := speech.Label(u.Sender, speech.GenericSender)
		if !seen[lbl] {
			seen[lbl] = true
			candidateLabels = append(candidateLabels, lbl)
		}
	}
	if len(candidateLabels) <= 1 {
		return *s.activeUpdateRef, false, nil
	}
	return *s.activeUpdateRef, true, candidateLabels
}

func isDigestAcceptPhrase(norm string) bool {
	switch norm {
	case "yes", "yeah", "yep", "sure", "okay", "ok", "please",
		"yes please", "yes, please", "sure please", "sure, please",
		"what are they", "yes what are they", "yes, what are they",
		"sure what are they", "sure, what are they",
		"read them", "read the highlights", "give me the highlights",
		"highlights", "tell me", "go ahead":
		return true
	}
	return false
}

func matchDigestDeferPhrase(norm string) (string, bool) {
	if mode, ok := matchDeferPhrase(norm); ok {
		return mode, true
	}
	switch norm {
	case "defer them", "defer all", "snooze them", "snooze all",
		"no", "no thanks", "no, thanks", "no thank you", "no, thank you",
		"skip", "skip them", "maybe later":
		return "next_session", true
	}
	return "", false
}

// tryHandleProactiveDigestLocked handles hands-free responses to an active
// grouped catch-up digest offer ("Yes" / "What are they?" / "Later") with a
// bounded TTL and clean non-hijacking exit on unrelated foreground turns.
// Called with s.mu held; if it returns handled == true, it has released s.mu.
func (s *Session) tryHandleProactiveDigestLocked(
	turnCtx context.Context,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	plan ProviderPlan,
) (bool, error) {
	if s.activeDigestOffer == nil {
		return false, nil
	}
	now := s.clock().UTC()
	if !s.activeDigestOffer.OfferedAt.IsZero() && now.Sub(s.activeDigestOffer.OfferedAt) > DefaultActiveDigestTTL {
		s.activeDigestOffer = nil
		return false, nil
	}

	utterance := utteranceTextForTurn(in, plan)
	norm := trimTriagePunct(strings.ToLower(utterance))
	if norm == "" {
		s.activeDigestOffer = nil
		return false, nil
	}

	// Hard safety invariant: never allow voice approval of decisions.
	if isDecisionApprovePhrase(norm) {
		text := "Decisions cannot be approved by voice. Review decision is available on screen."
		return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))
	}

	offer := *s.activeDigestOffer
	offer.Items = make([]ProactiveUpdateRef, len(s.activeDigestOffer.Items))
	copy(offer.Items, s.activeDigestOffer.Items)
	triager := s.proactiveTriager
	onHighlights := s.onDigestHighlightsRead
	onDefer := s.onDigestDeferred

	if isDigestAcceptPhrase(norm) {
		if triager == nil {
			s.activeDigestOffer = nil
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("I couldn't check your updates right now."))
		}
		s.mu.Unlock()

		var verifiedItems []ProactiveUpdateRef
		var highlightItems []speech.DigestHighlightItem
		summaryTriager, hasSummaryOnly := triager.(ProactiveSummaryTriager)
		for _, item := range offer.Items {
			var (
				detail ProactiveSourceDetail
				err    error
			)
			if hasSummaryOnly {
				detail, err = summaryTriager.CheckUpdateSummary(turnCtx, item)
			} else {
				detail, err = triager.CheckAndReadUpdate(turnCtx, item)
			}
			if err != nil || !detail.Allowed {
				continue
			}
			cat := firstNonEmpty(detail.Category, item.Category)
			if strings.EqualFold(cat, "decision") && !detail.DecisionPending {
				continue
			}
			sender := firstNonEmpty(detail.Sender, item.Sender)
			project := firstNonEmpty(detail.Project, item.Project)
			sensitive := detail.Sensitive || item.Sensitive
			summary := ""
			if !sensitive {
				summary = firstNonEmpty(detail.Summary, item.Summary)
			}

			cp := item
			cp.Sender = sender
			cp.Project = project
			cp.Category = cat
			cp.Sensitive = sensitive
			cp.Summary = summary
			cp.PresentedAt = now
			verifiedItems = append(verifiedItems, cp)

			highlightItems = append(highlightItems, speech.DigestHighlightItem{
				Sender:    sender,
				Project:   project,
				Category:  cat,
				Summary:   summary,
				Sensitive: sensitive,
			})
		}

		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
		if s.activeDigestOffer != nil && s.activeDigestOffer.DigestID == offer.DigestID {
			s.activeDigestOffer = nil
		}
		for _, v := range verifiedItems {
			s.recordPresentedUpdateLocked(v)
		}
		if len(highlightItems) > 0 && onHighlights != nil {
			onHighlights()
		}
		rend := speech.ProactiveDigestHighlights(highlightItems)
		return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, rend)
	}

	if mode, ok := matchDigestDeferPhrase(norm); ok {
		if triager == nil {
			s.activeDigestOffer = nil
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("I couldn't defer your updates right now."))
		}
		s.mu.Unlock()

		deferredCount := 0
		for _, item := range offer.Items {
			if err := triager.DeferUpdate(turnCtx, item.UpdateID, item.Revision, mode); err == nil {
				deferredCount++
			}
		}

		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
		if s.activeDigestOffer != nil && s.activeDigestOffer.DigestID == offer.DigestID {
			s.activeDigestOffer = nil
		}
		s.activeUpdateRef = nil
		if deferredCount > 0 && onDefer != nil {
			onDefer()
		}
		text := "Deferred your updates."
		if deferredCount == 0 {
			text = "I couldn't defer your updates right now."
		}
		return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))
	}

	// Non-digest foreground turn: exit active digest offer cleanly without
	// hijacking unrelated utterances or blocking unrelated #12551 memory
	// proposals.
	s.activeDigestOffer = nil
	return false, nil
}

// tryHandleProactiveTriageLocked intercepts hands-free proactive triage
// intents when an active proactive update was spoken or presented in this
// session. Called with s.mu held; if it returns handled == true, it has
// released s.mu before returning.
func (s *Session) tryHandleProactiveTriageLocked(
	turnCtx context.Context,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	plan ProviderPlan,
	sealedEv *SealedEvidence,
	evKey EvidenceTurnKey,
	gate ExecGate,
) (bool, error) {
	if handled, err := s.tryHandleProactiveDigestLocked(turnCtx, in, turnEpoch, turnID, plan); handled {
		return true, err
	}
	if s.activeUpdateRef == nil {
		return false, nil
	}

	// Bound activeUpdateRef lifetime: expire after DefaultActiveUpdateTTL so a
	// user who moved on is never trapped in triage mode.
	now := s.clock().UTC()
	s.pruneExpiredPresentedUpdatesLocked(now)
	if !s.activeUpdateRef.PresentedAt.IsZero() && now.Sub(s.activeUpdateRef.PresentedAt) > DefaultActiveUpdateTTL {
		s.removePresentedUpdateLocked(s.activeUpdateRef.UpdateID)
		s.activeUpdateRef = nil
		return false, nil
	}

	utterance := utteranceTextForTurn(in, plan)
	intent, detailArg := classifyProactiveTriageIntent(utterance, s.activeUpdateRef, s.presentedUpdates, s.primaryFocus, plan.ToolCall)
	if intent == proactiveIntentNone {
		// Non-triage foreground turn: exit temporary triage focus cleanly,
		// drop stale presented candidates, and let normal turn handling
		// (including unrelated memory proposals or sends to other agents)
		// proceed unobstructed.
		s.activeUpdateRef = nil
		s.presentedUpdates = nil
		return false, nil
	}

	// On any actual proactive triage turn, never write #12551 personal memory
	// (we handle the triage intent below and return without invoking
	// handleProposeMemoryTurnLocked).
	active := *s.activeUpdateRef
	var primary *PrimaryFocusRef
	if s.primaryFocus != nil {
		cp := *s.primaryFocus
		primary = &cp
	}
	triager := s.proactiveTriager

	switch intent {
	case proactiveIntentReturnPrimary:
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
		s.removePresentedUpdateLocked(active.UpdateID)
		s.activeUpdateRef = nil
		var text string
		if primary != nil && strings.TrimSpace(primary.Topic) != "" {
			text = fmt.Sprintf("Back to %s.", speech.StripPrivate(primary.Topic))
		} else if primary != nil && strings.TrimSpace(primary.Label) != "" {
			text = fmt.Sprintf("Back to %s.", speech.Label(primary.Label, "your conversation"))
		} else {
			text = "Okay, back to what you were working on."
		}
		return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))

	case proactiveIntentDecisionApproveRefusal:
		text := "Decisions cannot be approved by voice. Review decision is available on screen."
		return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))

	case proactiveIntentLater:
		mode := detailArg
		if mode == "" {
			mode = "next_session"
		}
		if triager == nil {
			// Fail closed: never claim an update was deferred without persisting.
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("I couldn't defer that update right now."))
		}
		s.mu.Unlock()
		actionErr := triager.DeferUpdate(turnCtx, active.UpdateID, active.Revision, mode)
		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
		s.removePresentedUpdateLocked(active.UpdateID)
		s.activeUpdateRef = nil
		if errors.Is(actionErr, ErrProactiveRevisionConflict) {
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("That update already changed."))
		}
		if actionErr != nil {
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("I couldn't defer that update right now."))
		}
		sender := speech.Label(active.Sender, speech.GenericSender)
		text := fmt.Sprintf("Deferred %s's update.", sender)
		return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))

	case proactiveIntentDismiss:
		if triager == nil {
			// Fail closed: never claim an update was dismissed without persisting.
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("I couldn't dismiss that update right now."))
		}
		s.mu.Unlock()
		actionErr := triager.DismissUpdate(turnCtx, active.UpdateID, active.Revision)
		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
		s.removePresentedUpdateLocked(active.UpdateID)
		s.activeUpdateRef = nil
		if errors.Is(actionErr, ErrProactiveRevisionConflict) {
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("That update already changed."))
		}
		if actionErr != nil {
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("I couldn't dismiss that update right now."))
		}
		text := "Dismissed."
		if strings.EqualFold(active.Category, "decision") {
			text = "Dismissed. Review decision is still available on screen."
		}
		return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))

	case proactiveIntentDetails:
		target, ambiguous, candLabels := s.resolvePresentedTargetLocked(utterance)
		if ambiguous {
			text := formatAmbiguousUpdateQuestion(candLabels)
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))
		}
		if triager == nil {
			// Fail closed: never bypass live access checks via cached summary.
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("I couldn't check that update right now."))
		}
		// Focus the resolved target update while preserving primaryFocus.
		cp := target
		s.activeUpdateRef = &cp
		s.mu.Unlock()

		detail, readErr := triager.CheckAndReadUpdate(turnCtx, target)

		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
		if readErr != nil || !detail.Allowed {
			s.removePresentedUpdateLocked(target.UpdateID)
			s.activeUpdateRef = nil
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage("That update is no longer available."))
		}
		sender := speech.Label(firstNonEmpty(detail.Sender, target.Sender), speech.GenericSender)
		if detail.Sensitive || target.Sensitive {
			text := fmt.Sprintf("%s's update is sensitive. Open thread on screen to read it.", sender)
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))
		}
		if strings.EqualFold(firstNonEmpty(detail.Category, target.Category), "decision") {
			base := speech.ProactiveDetail(sender, firstNonEmpty(detail.DetailText, detail.Summary, target.Summary))
			text := base.Spoken + " Review decision is available on screen."
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))
		}
		if detail.LacksDetail {
			text := fmt.Sprintf("The report doesn't list the failing test. Want me to ask %s?", sender)
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))
		}
		rend := speech.ProactiveDetail(sender, firstNonEmpty(detail.DetailText, detail.Summary, target.Summary))
		return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, rend)

	case proactiveIntentFollowUpSend:
		// If multiple updates were presented and the utterance uses an
		// unqualified pronoun ("them") without naming a sender, ask which
		// update before drafting a follow-up.
		target, ambiguous, candLabels := s.resolvePresentedTargetLocked(utterance)
		if ambiguous && (plan.ToolCall == nil || strings.TrimSpace(plan.ToolCall.TargetHint) == "" || strings.EqualFold(strings.TrimSpace(plan.ToolCall.TargetHint), "them")) {
			text := formatAmbiguousUpdateQuestion(candLabels)
			return true, s.speakProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, speech.ProactiveTriage(text))
		}
		// Route EXCLUSIVELY through #12555's Session.guardedSend with
		// ForcePreSendGround=true so draft.update pre-send grounding review is
		// mandatory and DispatchDelegate never executes without explicit
		// confirmation.
		reqID := in.RequestID
		targetHint := target.Sender
		projectHint := ""
		body := detailArg
		if plan.ToolCall != nil {
			if plan.ToolCall.RequestID != "" {
				reqID = plan.ToolCall.RequestID
			}
			if th := strings.TrimSpace(plan.ToolCall.TargetHint); th != "" && !strings.EqualFold(th, "them") {
				targetHint = th
			}
			if ph := strings.TrimSpace(plan.ToolCall.ProjectHint); ph != "" {
				projectHint = ph
			}
			if b := strings.TrimSpace(plan.ToolCall.Body); b != "" {
				body = b
			}
		}
		// Ensure sealed evidence is present for speech-origin grounding. When
		// the user addressed the server-authoritative activeUpdateRef by
		// pronoun ("tell them to ..."), resolve the pronoun to the presented
		// sender so ground.Decide produces a named draft.update for mandatory
		// human confirmation (never auto-sending).
		ev := sealedEv
		if ev == nil && strings.TrimSpace(utterance) != "" {
			ev = &SealedEvidence{
				TurnKey:  evKey,
				Text:     utterance,
				Final:    true,
				SealedAt: s.clock(),
			}
		}
		if ev != nil && ev.Final && !ev.Conflicting && !ev.Unavailable && targetHint != "" {
			boundText := bindProactivePronoun(ev.Text, targetHint)
			if boundText != ev.Text {
				cp := *ev
				cp.Text = boundText
				ev = &cp
			}
		}
		s.mu.Unlock()

		var gateErr error
		var execGate func(context.Context) error
		if gate != nil {
			execGate = func(gctx context.Context) error {
				if err := gate(gctx, in); err != nil {
					gateErr = err
					return err
				}
				return nil
			}
		}

		deliberateCommit := in.Trigger == TriggerPTT || in.Reason == InputEndStop || in.Reason == InputEndRelease
		_, sendErr := s.guardedSend(turnCtx, SendInput{
			Origin:             ground.OriginSpeech,
			TurnEpoch:          turnEpoch,
			TurnID:             turnID,
			TurnKey:            evKey,
			RequestID:          reqID,
			UtteranceID:        in.UtteranceID,
			Call:               ground.ProposedCall{TargetHint: targetHint, ProjectHint: projectHint, Body: body},
			Evidence:           ev,
			DeliberateCommit:   deliberateCommit,
			ForcePreSendGround: true,
			ExecGate:           execGate,
		})
		if gateErr != nil {
			return true, s.rejectTurnNotExecuted(turnCtx, in, gateErr)
		}
		return true, sendErr
	}

	return false, nil
}

// speakProactiveTriageLocked synthesizes and plays a verified tool-free
// proactive triage response (Caption == Spoken). Entered with s.mu held and
// releases s.mu before returning.
func (s *Session) speakProactiveTriageLocked(
	ctx context.Context,
	in *CommittedTurn,
	turnEpoch, turnID uint64,
	rendition speech.Rendition,
) error {
	refID := "proactive_triage_" + in.UtteranceID
	if !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		s.mu.Unlock()
		return nil
	}
	captionText := speech.StripPrivate(rendition.Caption)
	if captionText == "" {
		captionText = speech.StripPrivate(rendition.Spoken)
	}
	if !s.speechAllowedForTurnLocked() || !s.canEmitAudioLocked() {
		s.emitTextReceiptLocked(in.RequestID, in.UtteranceID, captionText)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return nil
	}

	synthCtx := WithSynthesisPurpose(ctx, SynthesisPurposeProactiveUpdate)
	frames, transcript, checked, err := s.synthesizeVerifiedLocked(synthCtx, refID, rendition.Spoken, 3, true)
	if errors.Is(err, errPlaybackSuperseded) || !s.isTurnCurrentLocked(turnEpoch, turnID, ctx) {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return nil
	}
	if err != nil || !checked || speech.VerifyTranscript(rendition.Spoken, transcript) != speech.VerifyOK {
		// Fail closed on verification failure: withhold audio, surface verified
		// caption text so the user is never left without feedback.
		provider := s.provider
		s.emitTextReceiptLocked(in.RequestID, in.UtteranceID, captionText)
		notify := s.onOutboundReady
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		if notify != nil {
			notify()
		}
		return nil
	}

	if err := s.beginPlaybackWithFramesLocked(PlaybackKindProactiveUpdate, nil, captionText, frames, captionCorrelation{
		RequestID:   in.RequestID,
		UtteranceID: in.UtteranceID,
	}); err != nil {
		provider := s.provider
		s.mu.Unlock()
		discardLocalSpeech(provider, refID)
		return nil
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return nil
}

func formatAmbiguousUpdateQuestion(labels []string) string {
	switch len(labels) {
	case 0:
		return "Which update do you mean?"
	case 1:
		return fmt.Sprintf("Do you mean %s's update?", labels[0])
	case 2:
		return fmt.Sprintf("Which update do you mean — %s or %s?", labels[0], labels[1])
	default:
		return fmt.Sprintf("Which update do you mean — %s, %s, or another?", labels[0], labels[1])
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// bindProactivePronoun substitutes a leading pronoun addressing clause
// ("tell them ", "ask them ", "reply to them ", "send them ") with the
// server-authoritative presented update sender label so ground.Decide builds
// a named draft.update for mandatory human confirmation.
func bindProactivePronoun(utterance, sender string) string {
	trimmed := strings.TrimSpace(utterance)
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"tell them ", "ask them ", "reply to them ", "send them "} {
		if strings.HasPrefix(lower, prefix) {
			verb := strings.TrimSpace(strings.TrimSuffix(prefix, "them "))
			rest := strings.TrimSpace(trimmed[len(prefix):])
			if verb == "reply to" {
				verb = "tell"
			}
			return verb + " " + sender + " " + rest
		}
	}
	return utterance
}
