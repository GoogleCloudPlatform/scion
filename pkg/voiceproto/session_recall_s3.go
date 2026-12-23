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
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

const maxUnknownSends = 16

// unknownSendRecord tracks an outbound send within this session whose dispatch
// ended with ToolOutcomeUnknown (no Hub receipt). It is merged into KindSent
// recall reads as DeliveryUnknownNoReceipt so Voice Mode never claims the
// message was sent.
type unknownSendRecord struct {
	RequestID  string
	AgentID    string
	Recipient  string
	Project    string
	Body       string
	RecordedAt time.Time
}

func (s *Session) recordUnknownSendLocked(rec DispatchReceipt, agentID, body, fallbackRecipient, fallbackProject string) {
	if rec.Outcome != ToolOutcomeUnknown {
		return
	}
	recipient := strings.TrimSpace(rec.Recipient)
	if recipient == "" {
		recipient = strings.TrimSpace(fallbackRecipient)
	}
	project := strings.TrimSpace(rec.Project)
	if project == "" {
		project = strings.TrimSpace(fallbackProject)
	}
	if recipient == "" && agentID == "" {
		return
	}
	now := s.clock().UTC()
	entry := unknownSendRecord{
		RequestID:  rec.RequestID,
		AgentID:    strings.TrimSpace(agentID),
		Recipient:  recipient,
		Project:    project,
		Body:       body,
		RecordedAt: now,
	}
	for i := range s.unknownSends {
		if entry.RequestID != "" && s.unknownSends[i].RequestID == entry.RequestID {
			s.unknownSends[i] = entry
			return
		}
	}
	s.unknownSends = append(s.unknownSends, entry)
	if len(s.unknownSends) > maxUnknownSends {
		s.unknownSends = s.unknownSends[len(s.unknownSends)-maxUnknownSends:]
	}
}

func (s *Session) clearUnknownSendLocked(requestID string) {
	if requestID == "" || len(s.unknownSends) == 0 {
		return
	}
	kept := s.unknownSends[:0]
	for _, u := range s.unknownSends {
		if u.RequestID != requestID {
			kept = append(kept, u)
		}
	}
	s.unknownSends = kept
}

// unknownSendDedupeWindow bounds matching a session-local unknown send against
// a Hub-recorded FactSent for the same agent and sanitized body when the store
// row does not expose RequestID.
const unknownSendDedupeWindow = 2 * time.Minute

// candidateUnknownSendsLocked selects bounded session-local unknown sends that
// match a KindSent request. Every candidate carries a non-empty Hub AgentID
// (speech-origin sends without a resolved AgentID fail closed here), matches
// strictly by Recipient name (never by AgentID), enforces ProjectHint even when
// u.Project is empty, and deduplicates against Hub rows already in facts.
//
// Callers MUST re-authorize each returned candidate via Recaller.CheckAccess
// before merging into facts or passing facts to RespondToRead.
func (s *Session) candidateUnknownSendsLocked(call *recall.ReadCall, facts recall.Facts) []recall.Fact {
	if call == nil || len(s.unknownSends) == 0 {
		return nil
	}
	if facts.Status != recall.StatusOK && facts.Status != recall.StatusEmpty {
		return nil
	}
	var sentReqs []recall.FactRequest
	for _, fr := range call.Args.Facts {
		if fr.Kind == recall.KindSent {
			sentReqs = append(sentReqs, fr)
		}
	}
	if len(sentReqs) == 0 {
		return nil
	}

	seenReq := make(map[string]bool, len(facts.Facts))
	for _, f := range facts.Facts {
		if f.RequestID != "" {
			seenReq[f.RequestID] = true
		}
	}

	var cands []recall.Fact
	for _, fr := range sentReqs {
		targetHint := strings.TrimSpace(fr.TargetHint)
		projectHint := strings.TrimSpace(fr.ProjectHint)
		if targetHint == "" {
			continue
		}
		addedForReq := 0
		for i := len(s.unknownSends) - 1; i >= 0; i-- {
			u := s.unknownSends[i]
			// Fail closed: cannot re-authorize a session-local unknown send
			// without a Hub AgentID (e.g. non-enforcing speech origin).
			if u.AgentID == "" {
				continue
			}
			if u.RequestID != "" && seenReq[u.RequestID] {
				continue
			}
			// hint != id: match strictly on Recipient slug/name, never AgentID.
			if !strings.EqualFold(u.Recipient, targetHint) {
				continue
			}
			// Fail closed when project_hint is supplied and u.Project is empty or mismatched.
			if projectHint != "" && (u.Project == "" || !strings.EqualFold(u.Project, projectHint)) {
				continue
			}
			text, truncated := recall.SanitizeQuoted(u.Body, recall.MaxQuotedTextBytes)
			if text == "" {
				text = "your message"
			}
			if hubFactsContainSend(facts.Facts, u.AgentID, text, u.RecordedAt) {
				continue
			}
			addedForReq++
			if u.RequestID != "" {
				seenReq[u.RequestID] = true
			}
			cands = append(cands, recall.Fact{
				Ref:        "fu" + strconv.Itoa(len(cands)+1),
				Kind:       recall.FactSent,
				Speaker:    "you",
				Recipient:  u.Recipient,
				Project:    u.Project,
				RecordedAt: u.RecordedAt,
				QuotedText: text,
				Truncated:  truncated,
				Mentions:   recall.ExtractMentions(text),
				Delivery:   recall.DeliveryUnknownNoReceipt,
				RequestID:  u.RequestID,
				AgentID:    u.AgentID,
			})
			if addedForReq >= fr.Limit {
				break
			}
		}
	}
	return cands
}

func hubFactsContainSend(existing []recall.Fact, agentID, sanitizedBody string, recordedAt time.Time) bool {
	for _, f := range existing {
		if f.Kind != recall.FactSent || f.AgentID != agentID {
			continue
		}
		if f.QuotedText != sanitizedBody {
			continue
		}
		diff := f.RecordedAt.Sub(recordedAt)
		if diff < 0 {
			diff = -diff
		}
		if diff <= unknownSendDedupeWindow {
			return true
		}
	}
	return false
}

// mergeAuthorizedUnknownSends merges already-re-authorized session-local
// unknown send facts into facts, sorting newest-first and enforcing MaxFactsBytes.
func mergeAuthorizedUnknownSends(facts recall.Facts, authorized []recall.Fact) recall.Facts {
	if len(authorized) == 0 {
		return facts
	}
	facts.Facts = append(facts.Facts, authorized...)
	for i := 1; i < len(facts.Facts); i++ {
		for j := i; j > 0 && recallFactTime(facts.Facts[j]).After(recallFactTime(facts.Facts[j-1])); j-- {
			facts.Facts[j], facts.Facts[j-1] = facts.Facts[j-1], facts.Facts[j]
		}
	}
	facts.Status = recall.StatusOK
	facts.Notes = nil
	facts.Bound()
	return facts
}

func recallFactTime(f recall.Fact) time.Time {
	if !f.RecordedAt.IsZero() {
		return f.RecordedAt
	}
	if f.Lifecycle != nil {
		return f.Lifecycle.ObservedAt
	}
	return time.Time{}
}

func s3AnswerKind(facts recall.Facts) AnswerKind {
	hasStatus := facts.Projects != nil
	hasRecall := false
	for _, f := range facts.Facts {
		if f.Kind == recall.FactLifecycle {
			hasStatus = true
		} else {
			hasRecall = true
		}
	}
	switch {
	case hasStatus && hasRecall:
		return AnswerKindMixed
	case hasStatus:
		return AnswerKindStatus
	default:
		return AnswerKindRecall
	}
}

func s3FallbackText(f recall.Facts) (string, bool) {
	if len(f.Facts) == 0 {
		return "", false
	}
	first := f.Facts[0]
	switch first.Kind {
	case recall.FactLifecycle:
		if first.Lifecycle == nil {
			return RecallUnavailableText, true
		}
		who := title(first.Speaker)
		if who == "" {
			who = "The agent"
		}
		prefix := ""
		if first.Lifecycle.Stale {
			prefix = "As of the last check, "
		}
		if strings.EqualFold(first.Lifecycle.Activity, "completed") {
			return fmt.Sprintf("%s%s is marked completed in the Hub. This says nothing about whether any report or task is finished.", prefix, who), true
		}
		if first.Lifecycle.Activity != "" {
			return fmt.Sprintf("%s%s is %s and %s.", prefix, who, first.Lifecycle.Phase, first.Lifecycle.Activity), true
		}
		return fmt.Sprintf("%s%s is %s.", prefix, who, first.Lifecycle.Phase), true
	case recall.FactSent:
		who := title(first.Recipient)
		if who == "" {
			who = "them"
		}
		if first.Delivery == recall.DeliveryUnknownNoReceipt {
			return fmt.Sprintf("I tried to message %s but never got confirmation, so I can't say it was sent.", who), true
		}
		return fmt.Sprintf("I found a message you sent to %s, but I can't repeat it reliably. The original is linked below.", who), true
	default:
		return "", false
	}
}

func s3AnswerSourceFromFact(f recall.Fact) (AnswerSource, bool) {
	if f.Ref == "" {
		return AnswerSource{}, false
	}
	switch f.Kind {
	case recall.FactSent:
		if f.RecordedAt.IsZero() {
			return AnswerSource{}, false
		}
		label := sourceLabel(f.Recipient, f.Project)
		if label == "" {
			return AnswerSource{}, false
		}
		src := AnswerSource{
			Ref:        f.Ref,
			Kind:       SourceKindSent,
			Label:      label,
			Agent:      f.Recipient,
			Project:    f.Project,
			RecordedAt: f.RecordedAt.UTC(),
			Delivery:   string(f.Delivery),
		}
		if len(f.Mentions) > 0 {
			src.Mentions = append([]string(nil), f.Mentions...)
		}
		if f.MessageID != "" {
			src.CardRef = &SourceCardRef{MessageID: f.MessageID, Kind: SourceKindSent}
		}
		return src, true
	case recall.FactLifecycle:
		if f.Lifecycle == nil || f.Lifecycle.Phase == "" {
			return AnswerSource{}, false
		}
		label := sourceLabel(f.Speaker, f.Project)
		if label == "" {
			return AnswerSource{}, false
		}
		lc := &SourceLifecycle{
			Phase:    f.Lifecycle.Phase,
			Activity: f.Lifecycle.Activity,
			Stale:    f.Lifecycle.Stale,
		}
		if !f.Lifecycle.ObservedAt.IsZero() {
			lc.ObservedAt = f.Lifecycle.ObservedAt.UTC()
		}
		return AnswerSource{
			Ref:       f.Ref,
			Kind:      SourceKindLifecycle,
			Label:     label,
			Agent:     f.Speaker,
			Project:   f.Project,
			Lifecycle: lc,
		}, true
	default:
		return AnswerSource{}, false
	}
}
