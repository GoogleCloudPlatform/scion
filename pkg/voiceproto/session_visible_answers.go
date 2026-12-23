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
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Visible answer tracking bounds and canonical Hub-rendered copy.
const (
	// MaxVisibleAnswers bounds the in-session ring buffer of the assistant's
	// own preceding visible answers. Retained strictly in memory for the active
	// Session (no Hub DB persistence).
	MaxVisibleAnswers = 20

	// MaxPriorAnswerSnapshot bounds the number of preceding visible answers
	// passed to Provider.PlanUtterance as quoted data.
	MaxPriorAnswerSnapshot = 3

	// NoPriorAnswerText is the canonical Hub-rendered limitation when no prior
	// visible assistant answer exists in the current conversation (e.g., start
	// of session or after reload).
	NoPriorAnswerText = EarlierAnswerUnavailableText
)

// VisibleDeliveryState tracks the observed delivery state of an assistant's
// own visible answer in the current session.
//
// Two epistemic distinctions are preserved strictly:
//   - VisibleDeliveryEmittedCaptionOnly records server-side caption emission
//     only; it never proves the client rendered the caption (never claim
//     "you saw").
//   - VisibleDeliveryPlaybackCompleted records client final-frame playback ack
//     only; it never proves the user heard it (never claim "you heard").
type VisibleDeliveryState string

const (
	// VisibleDeliveryEmittedCaptionOnly: caption was emitted server-side with
	// no completed playback stream (and without proof that the client rendered
	// it).
	VisibleDeliveryEmittedCaptionOnly VisibleDeliveryState = "emitted_caption_only"

	// VisibleDeliveryPlaybackCompleted: client acked the final audio frame
	// (PlaybackAckCompleted). Proves playback finished on the client, NOT that
	// the user actually heard it.
	VisibleDeliveryPlaybackCompleted VisibleDeliveryState = "playback_completed"

	// VisibleDeliveryInterrupted: playback was stopped after >= 1 audio frame
	// was acked (LastAckedSeq >= 0) before PlaybackAckCompleted.
	VisibleDeliveryInterrupted VisibleDeliveryState = "interrupted"
)

// VisibleAnswerKind classifies a recorded assistant visible answer.
type VisibleAnswerKind string

const (
	VisibleAnswerDirect        VisibleAnswerKind = "direct_answer"
	VisibleAnswerClarification VisibleAnswerKind = "clarification"
	VisibleAnswerLimitation    VisibleAnswerKind = "limitation"
	VisibleAnswerReceipt       VisibleAnswerKind = "receipt"
	VisibleAnswerRecall        VisibleAnswerKind = "recall"
)

// VisibleAnswerRecord is one entry in Session's in-memory ring of the
// assistant's own preceding visible answers.
type VisibleAnswerRecord struct {
	ID          string
	UtteranceID string
	SpanID      string // matches emitted CaptionUpdateMessage.SpanID
	PlaybackID  string // empty if caption-only
	Text        string
	RecordedAt  time.Time
	Kind        VisibleAnswerKind
	Delivery    VisibleDeliveryState
	Epoch       uint64
}

// VisibleAnswerSnapshot is the bounded, read-only view of a prior visible
// answer passed to Provider.PlanUtterance as quoted data.
type VisibleAnswerSnapshot struct {
	ID         string
	Text       string
	RecordedAt time.Time
	Kind       VisibleAnswerKind
	Delivery   VisibleDeliveryState
}

// VisibleAnswers returns a copy of the assistant's tracked visible answers in
// chronological order (oldest first).
func (s *Session) VisibleAnswers() []VisibleAnswerRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]VisibleAnswerRecord, len(s.visibleAnswers))
	copy(out, s.visibleAnswers)
	return out
}

func visibleAnswerKindForOutcome(kind DirectOutcomeKind) VisibleAnswerKind {
	switch kind {
	case DirectOutcomeAnswer:
		return VisibleAnswerDirect
	case DirectOutcomeClarification:
		return VisibleAnswerClarification
	case DirectOutcomeLimitation:
		return VisibleAnswerLimitation
	default:
		return VisibleAnswerReceipt
	}
}

func visibleAnswerKindForPlayback(pbKind PlaybackKind, corr captionCorrelation) VisibleAnswerKind {
	if corr.VisibleKind != "" {
		return corr.VisibleKind
	}
	if corr.OutcomeKind != DirectOutcomeNone {
		return visibleAnswerKindForOutcome(corr.OutcomeKind)
	}
	if pbKind == PlaybackKindClarification {
		return VisibleAnswerClarification
	}
	return VisibleAnswerReceipt
}

// recordVisibleAnswerLocked appends an assistant's own emitted visible answer
// to the bounded in-session ring. Limitations are excluded so unavailability
// messages never become a "prior answer". Must be called under s.mu after the
// corresponding caption.update has been emitted.
func (s *Session) recordVisibleAnswerLocked(utteranceID, spanID, playbackID, text string, kind VisibleAnswerKind) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || spanID == "" || kind == VisibleAnswerLimitation {
		return
	}
	if kind == "" {
		kind = VisibleAnswerReceipt
	}
	s.nextVisibleAnswerSeq++
	rec := VisibleAnswerRecord{
		ID:          fmt.Sprintf("va_%04d", s.nextVisibleAnswerSeq),
		UtteranceID: utteranceID,
		SpanID:      spanID,
		PlaybackID:  playbackID,
		Text:        trimmed,
		RecordedAt:  s.clock().UTC(),
		Kind:        kind,
		Delivery:    VisibleDeliveryEmittedCaptionOnly,
		Epoch:       s.epoch,
	}
	s.visibleAnswers = append(s.visibleAnswers, rec)
	if len(s.visibleAnswers) > MaxVisibleAnswers {
		drop := len(s.visibleAnswers) - MaxVisibleAnswers
		copy(s.visibleAnswers, s.visibleAnswers[drop:])
		s.visibleAnswers = s.visibleAnswers[:MaxVisibleAnswers]
	}
}

// markVisibleAnswerPlaybackCompletedLocked upgrades the tracked record for
// playbackID to VisibleDeliveryPlaybackCompleted on verified final-frame ack.
func (s *Session) markVisibleAnswerPlaybackCompletedLocked(playbackID string) {
	if playbackID == "" {
		return
	}
	for i := len(s.visibleAnswers) - 1; i >= 0; i-- {
		if s.visibleAnswers[i].PlaybackID == playbackID {
			s.visibleAnswers[i].Delivery = VisibleDeliveryPlaybackCompleted
			return
		}
	}
}

// markVisibleAnswerInterruptedLocked upgrades the tracked record for
// playbackID to VisibleDeliveryInterrupted when playback stops after >= 1
// audio frame was acked.
func (s *Session) markVisibleAnswerInterruptedLocked(playbackID string) {
	if playbackID == "" {
		return
	}
	for i := len(s.visibleAnswers) - 1; i >= 0; i-- {
		if s.visibleAnswers[i].PlaybackID == playbackID {
			if s.visibleAnswers[i].Delivery != VisibleDeliveryPlaybackCompleted {
				s.visibleAnswers[i].Delivery = VisibleDeliveryInterrupted
			}
			return
		}
	}
}

// snapshotPriorAnswersLocked returns up to MaxPriorAnswerSnapshot preceding
// visible answers in chronological order. Must be called BEFORE planning the
// current turn so the current turn can never self-reference.
func (s *Session) snapshotPriorAnswersLocked() []VisibleAnswerSnapshot {
	if len(s.visibleAnswers) == 0 {
		return nil
	}
	start := 0
	if len(s.visibleAnswers) > MaxPriorAnswerSnapshot {
		start = len(s.visibleAnswers) - MaxPriorAnswerSnapshot
	}
	out := make([]VisibleAnswerSnapshot, 0, len(s.visibleAnswers)-start)
	for _, r := range s.visibleAnswers[start:] {
		out = append(out, VisibleAnswerSnapshot{
			ID:         r.ID,
			Text:       r.Text,
			RecordedAt: r.RecordedAt,
			Kind:       r.Kind,
			Delivery:   r.Delivery,
		})
	}
	return out
}

func (s *Session) findVisibleAnswerLocked(id string) (VisibleAnswerRecord, bool) {
	if id == "" {
		return VisibleAnswerRecord{}, false
	}
	for i := len(s.visibleAnswers) - 1; i >= 0; i-- {
		if s.visibleAnswers[i].ID == id {
			return s.visibleAnswers[i], true
		}
	}
	return VisibleAnswerRecord{}, false
}

// hasRecentAgentReplyLocked reports whether an agent reply card was received
// in this session, along with a speakable sender label (never an opaque ID)
// for the most recent reply.
func (s *Session) hasRecentAgentReplyLocked() (bool, string) {
	var best *ReplyRecord
	for _, rec := range s.replies {
		if rec == nil || rec.Dismissed {
			continue
		}
		if best == nil || rec.ArrivalSeq > best.ArrivalSeq {
			best = rec
		}
	}
	if best == nil {
		return false, ""
	}
	label := strings.TrimSpace(best.Sender)
	if label != "" && !containsOpaqueToken(label) {
		return true, title(label)
	}
	return true, ""
}

// Prior-answer recall query matchers.
var (
	explicitAssistantPriorAnswerRe = regexp.MustCompile(
		`(?i)\b(` +
			`what\s+(was|is)\s+(the\s+)?(last|previous|earlier)\s+(thing|answer|response|reply)\s+(you|u)\s+(told|said|gave|wrote|answered)` +
			`|what\s+did\s+(you|u)\s+(just\s+)?(tell|say|answer|write)(\s+(me|to\s+me|before|earlier|last))?` +
			`|what\s+(was|is)\s+your\s+(last|previous|earlier)\s+(answer|response|reply|message|caption)` +
			`|repeat\s+(your\s+)?(last|previous)\s+(answer|response|reply)` +
			`|say\s+(that|your\s+last\s+answer)\s+again` +
			`)\b`,
	)

	ambiguousPriorAnswerRe = regexp.MustCompile(
		`(?i)^\s*(` +
			`what\s+(was|is)\s+the\s+last\s+(thing|message|reply|answer)` +
			`|repeat\s+the\s+last\s+(thing|message|reply|answer)` +
			`)\s*\??\s*$`,
	)

	// Epistemic overclaim blockers:
	// - Playback completion != user hearing (never claim "you heard").
	// - Server-emitted caption != client rendered (never claim "you saw").
	priorAnswerEpistemicOverclaimRe = regexp.MustCompile(
		`(?i)\b(` +
			`you\s+(already\s+)?heard` +
			`|you\s+listened` +
			`|you\s+(already\s+)?saw` +
			`|on\s+your\s+screen` +
			`|rendered\s+on\s+your\s+screen` +
			`|shown\s+on\s+your\s+screen` +
			`)\b`,
	)

	// Spoken-delivery claim blockers for caption-only records.
	priorAnswerSpokenClaimRe = regexp.MustCompile(
		`(?i)\b(` +
			`i\s+(just\s+)?(told|said\s+aloud|spoke)` +
			`|my\s+last\s+spoken\s+answer` +
			`|i\s+finished\s+saying` +
			`)\b`,
	)

	priorAnswerInterruptedAckRe = regexp.MustCompile(
		`(?i)\b(interrupt(ed)?|cut\s+off)\b`,
	)

	priorAnswerCompletedClaimRe = regexp.MustCompile(
		`(?i)\b(i\s+finished|completed\s+speaking|played\s+in\s+full)\b`,
	)
)

func isExplicitAssistantPriorAnswerQuery(transcript string) bool {
	return explicitAssistantPriorAnswerRe.MatchString(strings.TrimSpace(transcript))
}

func isAmbiguousPriorAnswerQuery(transcript string) bool {
	return ambiguousPriorAnswerRe.MatchString(strings.TrimSpace(transcript))
}

func priorAnswerAmbiguousText(recentAgentLabel string) string {
	if recentAgentLabel != "" {
		return fmt.Sprintf("Do you mean my last answer, or the reply from %s?", recentAgentLabel)
	}
	return "Do you mean my last answer, or a reply from an agent?"
}

func boundPriorAnswerText(prefix, body string) string {
	full := prefix + body
	if utf8.RuneCountInString(full) <= maxDirectAnswerRunes {
		return full
	}
	runes := []rune(full)
	return string(runes[:maxDirectAnswerRunes-1]) + "…"
}

func isValidPriorAnswerRestatement(candidate, sourceText string) bool {
	trimmed := strings.TrimSpace(candidate)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxDirectAnswerRunes {
		return false
	}
	if hasControlChars(trimmed) || containsOpaqueToken(trimmed) {
		return false
	}
	norm := normalizeQuestionBody(trimmed)
	if hasUnverifiedActionClaim(norm) || priorAnswerEpistemicOverclaimRe.MatchString(trimmed) {
		return false
	}
	srcNorm := normalizeQuestionBody(sourceText)
	if srcNorm == "" {
		return false
	}
	return strings.Contains(norm, srcNorm)
}

// enforcePriorAnswerOutcomeLocked enforces deterministic truth and UX
// delivery-state rules when a turn cites a prior assistant answer or asks
// about the assistant's prior answer.
//
// Returns (outcome, citedRecord, handled). When handled is false, the turn is
// not a prior-answer recall turn and normal direct-outcome handling applies.
func (s *Session) enforcePriorAnswerOutcomeLocked(
	plan ProviderPlan,
	transcript string,
	priorSnap []VisibleAnswerSnapshot,
) (DirectOutcome, *VisibleAnswerRecord, bool) {
	var citedID, modelText string
	if plan.Direct != nil {
		citedID = strings.TrimSpace(plan.Direct.CitedAnswerID)
		modelText = strings.TrimSpace(plan.Direct.Text)
	} else if plan.DirectReply != "" {
		modelText = strings.TrimSpace(plan.DirectReply)
	}

	isExplicit := isExplicitAssistantPriorAnswerQuery(transcript)
	isAmbiguous := !isExplicit && isAmbiguousPriorAnswerQuery(transcript)
	hasCitation := citedID != ""

	if !hasCitation && !isExplicit && !isAmbiguous {
		return DirectOutcome{}, nil, false
	}

	// If the user did not ask about a prior answer, only honor a model-supplied
	// CitedAnswerID when it actually matches a snapshotted record and carries
	// no unverified action claim; otherwise let ValidateDirectAnswer fail closed
	// to the standard DirectLimitationText.
	if hasCitation && !isExplicit && !isAmbiguous {
		if hasUnverifiedActionClaim(normalizeQuestionBody(modelText)) {
			return DirectOutcome{}, nil, false
		}
		inSnap := false
		for _, sn := range priorSnap {
			if sn.ID == citedID {
				inSnap = true
				break
			}
		}
		if !inSnap {
			return DirectOutcome{}, nil, false
		}
	}

	// Ambiguous unqualified question ("What was the last thing?") when both a
	// prior assistant answer and a recent agent reply exist in this session:
	// Hub-rendered canonical clarifying question (zero model prose, zero sends).
	if isAmbiguous && !hasCitation {
		hasReply, agentLabel := s.hasRecentAgentReplyLocked()
		if len(priorSnap) > 0 && hasReply {
			return DirectOutcome{
				Kind: DirectOutcomeClarification,
				Text: priorAnswerAmbiguousText(agentLabel),
			}, nil, true
		}
	}

	// Unavailable (empty ring / start of session / post-reload).
	// When the provider returned an empty plan (e.g., adapter rejected a
	// fabricated reply and discarded its audio), fall through to
	// emitNoDispatchLimitationLocked so the unavailable limitation is emitted
	// caption-only (never speaking rejected audio).
	if len(priorSnap) == 0 {
		if plan.Direct == nil && strings.TrimSpace(plan.DirectReply) == "" {
			return DirectOutcome{}, nil, false
		}
		return DirectOutcome{
			Kind: DirectOutcomeLimitation,
			Text: NoPriorAnswerText,
		}, nil, true
	}

	// Resolve target record strictly from priorSnap (excluding the current
	// turn) and recheck live presence in s.visibleAnswers.
	targetID := citedID
	if targetID != "" {
		inSnap := false
		for _, sn := range priorSnap {
			if sn.ID == targetID {
				inSnap = true
				break
			}
		}
		if !inSnap {
			return DirectOutcome{
				Kind: DirectOutcomeLimitation,
				Text: NoPriorAnswerText,
			}, nil, true
		}
	} else {
		targetID = priorSnap[len(priorSnap)-1].ID
	}

	rec, ok := s.findVisibleAnswerLocked(targetID)
	if !ok || rec.Epoch > s.epoch {
		return DirectOutcome{
			Kind: DirectOutcomeLimitation,
			Text: NoPriorAnswerText,
		}, nil, true
	}

	var finalText string
	switch rec.Delivery {
	case VisibleDeliveryEmittedCaptionOnly:
		// Caption-only: MUST acknowledge written/caption-only delivery via
		// "My last written answer was…" and never claim spoken delivery,
		// user hearing, or confirmed client rendering.
		if isValidPriorAnswerRestatement(modelText, rec.Text) &&
			strings.HasPrefix(strings.ToLower(modelText), "my last written answer was") &&
			!priorAnswerSpokenClaimRe.MatchString(modelText) {
			finalText = modelText
		} else {
			finalText = boundPriorAnswerText("My last written answer was: ", rec.Text)
		}

	case VisibleDeliveryInterrupted:
		// Interrupted / barged-in: MUST acknowledge interruption and never
		// claim playback completed or that the user heard/saw it.
		if isValidPriorAnswerRestatement(modelText, rec.Text) &&
			priorAnswerInterruptedAckRe.MatchString(modelText) &&
			!priorAnswerCompletedClaimRe.MatchString(modelText) {
			finalText = modelText
		} else {
			finalText = boundPriorAnswerText("My last answer was interrupted. The written caption was: ", rec.Text)
		}

	case VisibleDeliveryPlaybackCompleted:
		// Playback completed: proves client audio playback completed, NEVER
		// that the user heard it.
		if isValidPriorAnswerRestatement(modelText, rec.Text) {
			finalText = modelText
		} else {
			finalText = boundPriorAnswerText("My last spoken answer was: ", rec.Text)
		}

	default:
		finalText = boundPriorAnswerText("My last written answer was: ", rec.Text)
	}

	return DirectOutcome{
		Kind:          DirectOutcomeAnswer,
		Text:          finalText,
		CitedAnswerID: rec.ID,
	}, &rec, true
}

// emitAssistantAnswerSourceLocked rechecks that the cited visible answer is
// still present in the active authenticated session and, when direct_answers
// capability is negotiated, emits an AnswerSourceMessage attributing the
// restatement to the assistant's original caption span.
func (s *Session) emitAssistantAnswerSourceLocked(utteranceID, requestID string, cited *VisibleAnswerRecord) {
	if cited == nil || !s.directAnswers || !s.connected || !s.reconciled {
		return
	}
	liveRec, ok := s.findVisibleAnswerLocked(cited.ID)
	if !ok || liveRec.SpanID == "" || liveRec.RecordedAt.IsZero() || liveRec.Epoch > s.epoch {
		return
	}
	_ = s.emitMessageLocked(AnswerSourceMessage{
		V:           ProtocolVersion,
		Type:        TypeAnswerSource,
		Epoch:       s.epoch,
		UtteranceID: utteranceID,
		RequestID:   requestID,
		State:       AnswerSourceVerified,
		AnswerKind:  AnswerKindDirect,
		AsOf:        s.clock().UTC(),
		Sources: []AnswerSource{{
			Ref:        "a1",
			Kind:       SourceKindAssistant,
			Label:      "Assistant",
			RecordedAt: liveRec.RecordedAt.UTC(),
			CardRef: &SourceCardRef{
				SpanID: liveRec.SpanID,
				Kind:   SourceKindAssistant,
			},
		}},
	})
}
