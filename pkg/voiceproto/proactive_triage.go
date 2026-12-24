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

const maxPresentedProactiveUpdates = 16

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

// SetPrimaryFocus records the user's primary conversation focus (e.g. Design /
// mockup). Speaking or presenting a proactive update never overwrites this.
func (s *Session) SetPrimaryFocus(ref PrimaryFocusRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := ref
	s.primaryFocus = &cp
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

func (s *Session) recordPresentedUpdateLocked(ref ProactiveUpdateRef) {
	if strings.TrimSpace(ref.UpdateID) == "" {
		return
	}
	if ref.PresentedAt.IsZero() {
		ref.PresentedAt = s.clock().UTC()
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
// without disturbing primaryFocus.
func (s *Session) ClearActiveUpdateRef() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeUpdateRef = nil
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

func classifyProactiveTriageIntent(utterance string, active *ProactiveUpdateRef, primary *PrimaryFocusRef, hasToolCall bool) (proactiveTriageIntent, string) {
	norm := strings.TrimSpace(strings.ToLower(utterance))
	if norm == "" {
		if hasToolCall {
			return proactiveIntentFollowUpSend, ""
		}
		return proactiveIntentNone, ""
	}

	// 1. Return to primary topic ("Back to the mockup", "Back to Design", etc.).
	if strings.HasPrefix(norm, "back to ") ||
		strings.Contains(norm, "back to the ") ||
		strings.HasPrefix(norm, "return to ") ||
		(primary != nil && primary.Topic != "" && strings.Contains(norm, strings.ToLower(primary.Topic)) && (strings.Contains(norm, "back") || strings.Contains(norm, "return"))) ||
		(primary != nil && primary.Label != "" && strings.Contains(norm, strings.ToLower(primary.Label)) && (strings.Contains(norm, "back") || strings.Contains(norm, "return"))) {
		return proactiveIntentReturnPrimary, ""
	}

	// 2. Defer ("Later", "Remind me later", "Defer that", "Snooze").
	if norm == "later" ||
		norm == "later." ||
		strings.HasPrefix(norm, "later ") ||
		strings.Contains(norm, "remind me later") ||
		strings.Contains(norm, "defer that") ||
		strings.Contains(norm, "defer it") ||
		strings.Contains(norm, "snooze") ||
		norm == "not now" ||
		norm == "not now." {
		mode := "next_session"
		if strings.Contains(norm, "hour") || strings.Contains(norm, "1h") {
			mode = "1h"
		}
		return proactiveIntentLater, mode
	}

	// 3. Dismiss ("Dismiss", "Dismiss that update", "Dismiss it").
	if norm == "dismiss" ||
		norm == "dismiss." ||
		strings.HasPrefix(norm, "dismiss ") ||
		strings.Contains(norm, "dismiss that") ||
		strings.Contains(norm, "dismiss the update") ||
		strings.Contains(norm, "clear that update") {
		return proactiveIntentDismiss, ""
	}

	// 4. Decision voice-approval refusal (hard safety invariant).
	if active != nil && strings.EqualFold(active.Category, "decision") {
		if norm == "approve" ||
			norm == "approve." ||
			strings.HasPrefix(norm, "approve ") ||
			strings.Contains(norm, "approve it") ||
			strings.Contains(norm, "approve that") ||
			strings.Contains(norm, "approve the decision") ||
			strings.Contains(norm, "yes approve") ||
			strings.Contains(norm, "yes, approve") {
			return proactiveIntentDecisionApproveRefusal, ""
		}
	}

	// 5. Follow-up send ("Tell them to investigate", "Ask them to...", or model tool call).
	if hasToolCall ||
		strings.HasPrefix(norm, "tell them ") ||
		strings.HasPrefix(norm, "ask them ") ||
		strings.HasPrefix(norm, "reply to them ") ||
		strings.HasPrefix(norm, "send them ") ||
		(active != nil && active.Sender != "" &&
			(strings.HasPrefix(norm, "tell "+strings.ToLower(active.Sender)+" ") ||
				strings.HasPrefix(norm, "ask "+strings.ToLower(active.Sender)+" "))) {
		return proactiveIntentFollowUpSend, extractFollowUpBody(utterance, active)
	}

	// 6. Details / recall ("What failed?", "What happened?", "Tell me more", etc.).
	if strings.Contains(norm, "what failed") ||
		strings.Contains(norm, "what broke") ||
		strings.Contains(norm, "what happened") ||
		strings.Contains(norm, "tell me more") ||
		strings.Contains(norm, "more details") ||
		strings.Contains(norm, "what are the details") ||
		strings.Contains(norm, "read the report") ||
		strings.Contains(norm, "what's the decision") ||
		strings.Contains(norm, "what is the decision") ||
		strings.Contains(norm, "what do they need") ||
		strings.Contains(norm, "what did they say") {
		return proactiveIntentDetails, ""
	}

	return proactiveIntentNone, ""
}

func extractFollowUpBody(utterance string, active *ProactiveUpdateRef) string {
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
	if active != nil && strings.TrimSpace(active.Sender) != "" {
		sLower := strings.ToLower(strings.TrimSpace(active.Sender))
		prefixes = append(prefixes,
			"tell "+sLower+" to ",
			"tell "+sLower+" ",
			"ask "+sLower+" to ",
			"ask "+sLower+" ",
		)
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
	seen := make(map[string]bool, len(s.presentedUpdates))
	for _, u := range s.presentedUpdates {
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
	if s.activeUpdateRef == nil {
		return false, nil
	}

	// Hard invariant: proactive updates never write #12551 personal memory.
	if plan.ProposeMemoryCall != nil {
		utterance := utteranceTextForTurn(in, plan)
		if utterance == "" {
			s.mu.Unlock()
			return true, nil
		}
	}

	utterance := utteranceTextForTurn(in, plan)
	intent, detailArg := classifyProactiveTriageIntent(utterance, s.activeUpdateRef, s.primaryFocus, plan.ToolCall != nil)
	if intent == proactiveIntentNone {
		// If the provider proposed a memory write while activeUpdateRef is set
		// on a proactive turn, block the memory write silently.
		if plan.ProposeMemoryCall != nil {
			s.recordTimelineLocked(TimelineNoDispatch, s.generation, "", "", "proactive_memory_write_blocked")
			s.mu.Unlock()
			return true, nil
		}
		return false, nil
	}

	active := *s.activeUpdateRef
	var primary *PrimaryFocusRef
	if s.primaryFocus != nil {
		cp := *s.primaryFocus
		primary = &cp
	}
	triager := s.proactiveTriager

	switch intent {
	case proactiveIntentReturnPrimary:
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
		s.mu.Unlock()
		var actionErr error
		if triager != nil {
			actionErr = triager.DeferUpdate(turnCtx, active.UpdateID, active.Revision, mode)
		}
		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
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
		s.mu.Unlock()
		var actionErr error
		if triager != nil {
			actionErr = triager.DismissUpdate(turnCtx, active.UpdateID, active.Revision)
		}
		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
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
		// Focus the resolved target update while preserving primaryFocus.
		cp := target
		s.activeUpdateRef = &cp
		s.mu.Unlock()

		var detail ProactiveSourceDetail
		var readErr error
		if triager != nil {
			detail, readErr = triager.CheckAndReadUpdate(turnCtx, target)
		} else {
			detail = ProactiveSourceDetail{
				Allowed:     true,
				Sender:      target.Sender,
				Project:     target.Project,
				Category:    target.Category,
				Sensitive:   target.Sensitive,
				Summary:     target.Summary,
				DetailText:  target.Summary,
				LacksDetail: strings.TrimSpace(target.Summary) == "",
			}
		}

		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return true, nil
		}
		if readErr != nil || !detail.Allowed {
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
