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
	"fmt"
	"strings"
)

// maxSpokenPresentedReplies bounds the list offered for voice selection.
const maxSpokenPresentedReplies = 5

var spokenOrdinalWords = []string{"first", "second", "third", "fourth", "fifth"}

// spokenEntry binds one presented reply to a stable source: the message ID and
// the sender agent whose access is rechecked before playing.
type spokenEntry struct {
	MessageID     string
	SenderAgentID string
	Sender        string
	// Restored is true for a reply that was already pending when this
	// connection started (reconnect backlog); false for a newly arrived one.
	Restored bool
}

// spokenPresentation is the last list offered to the user by voice. Selection
// resolves against it, not against the live queue, so new arrivals never move
// the target.
type spokenPresentation struct {
	Epoch   uint64
	Entries []spokenEntry
}

// SetSpokenPlayAllowed enables voice selection and playback of pending
// replies. It is off by default so that no playback command is offered or
// recognized unless the Hub supports it for this session.
func (s *Session) SetSpokenPlayAllowed(allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spokenPlayAllowed = allowed
}

func (s *Session) presentedEntriesLocked() []spokenEntry {
	if s.spokenPresented.Epoch != s.epoch {
		return nil
	}
	return s.spokenPresented.Entries
}

// authorizedPendingEntriesLocked lists pending replies, in arrival order,
// whose sender the user may still hear. It releases s.mu around access checks,
// so callers must revalidate turn currency afterwards.
func (s *Session) authorizedPendingEntriesLocked(ctx context.Context) []spokenEntry {
	var ids []string
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			ids = append(ids, id)
		}
	}
	var allowedIDs []string
	for _, id := range ids {
		rec, ok := s.replies[id]
		if !ok {
			continue
		}
		if s.accessAllowedWithUnlockLocked(ctx, rec.SenderAgentID) {
			allowedIDs = append(allowedIDs, id)
		}
	}
	out := make([]spokenEntry, 0, len(allowedIDs))
	for _, id := range allowedIDs {
		rec, ok := s.replies[id]
		if !ok || rec.Completed || rec.Dismissed {
			continue
		}
		out = append(out, spokenEntry{MessageID: id, SenderAgentID: rec.SenderAgentID, Sender: rec.Sender, Restored: rec.IsBacklog})
	}
	return out
}

func spokenJoin(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	}
	return strings.Join(names[:len(names)-1], ", ") + ", and " + names[len(names)-1]
}

func spokenCount(n int) string {
	words := []string{"no", "one", "two", "three", "four", "five"}
	if n >= 0 && n < len(words) {
		return words[n]
	}
	return fmt.Sprintf("%d", n)
}

// selectionHint explains how to choose from a presented list.
func selectionHint(entries []spokenEntry) string {
	if len(entries) == 1 {
		return "Say 'play it' to hear it."
	}
	return fmt.Sprintf("Say 'play the first one' or 'play the one from %s'.", entries[0].Sender)
}

// presentationText renders the spoken list. Restored replies (already pending
// before this connection) are worded differently from newly arrived ones.
func presentationText(total int, entries []spokenEntry) string {
	if total == 0 {
		return "You have no pending replies."
	}
	allRestored, noneRestored := true, true
	for _, e := range entries {
		if e.Restored {
			noneRestored = false
		} else {
			allRestored = false
		}
	}
	if len(entries) == 1 && total == 1 {
		e := entries[0]
		if e.Restored {
			return fmt.Sprintf("You still have one reply from %s waiting. %s", e.Sender, selectionHint(entries))
		}
		return fmt.Sprintf("You have one reply from %s. %s", e.Sender, selectionHint(entries))
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Sender
	}
	var lead string
	switch {
	case total > len(entries):
		lead = fmt.Sprintf("You have %d replies. The first %s are from %s.", total, spokenCount(len(entries)), spokenJoin(names))
	case allRestored:
		lead = fmt.Sprintf("You still have %s replies waiting, from %s.", spokenCount(total), spokenJoin(names))
	case noneRestored:
		lead = fmt.Sprintf("You have %s replies, from %s.", spokenCount(total), spokenJoin(names))
	default:
		parts := make([]string, len(entries))
		for i, e := range entries {
			if e.Restored {
				parts[i] = "one still waiting from " + e.Sender
			} else {
				parts[i] = "a new one from " + e.Sender
			}
		}
		lead = fmt.Sprintf("You have %s replies: %s.", spokenCount(total), spokenJoin(parts))
	}
	return lead + " " + selectionHint(entries)
}

// speakLocalLocked emits a Hub-authored spoken outcome (caption equals speech)
// and releases s.mu.
func (s *Session) speakLocalLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, kind DirectOutcomeKind, text string) error {
	return s.emitLocalDirectOutcomeLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcome{Kind: kind, Text: text}, true)
}

// presentPendingLocked lists the pending replies and records them as the
// selection list. prefix is spoken first when non-empty.
func (s *Session) presentPendingLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, prefix string, kind DirectOutcomeKind) error {
	all := s.authorizedPendingEntriesLocked(turnCtx)
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_play")
		s.mu.Unlock()
		return nil
	}
	entries := all
	if len(entries) > maxSpokenPresentedReplies {
		entries = entries[:maxSpokenPresentedReplies]
	}
	s.spokenPresented = spokenPresentation{Epoch: s.epoch, Entries: append([]spokenEntry(nil), entries...)}
	text := presentationText(len(all), entries)
	if prefix != "" {
		text = prefix + " " + text
	}
	return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, kind, text)
}

// handleSpokenPlayLocked resolves a spoken playback intent. It never sends,
// never starts the mic, and plays only through the card-play queue so the Hub
// access gate and Pending -> Played semantics are shared with a tap. Caller
// holds s.mu and returns with s.mu released.
func (s *Session) handleSpokenPlayLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, intent SpokenPlayIntent) error {
	s.recordTimelineLocked(TimelineSpokenPlay, s.generation, "", "", fmt.Sprintf("intent=%d", intent.Kind))
	switch intent.Kind {
	case SpokenPlayList:
		return s.presentPendingLocked(turnCtx, provider, in, turnEpoch, turnID, "", DirectOutcomeAnswer)

	case SpokenPlayPending:
		all := s.authorizedPendingEntriesLocked(turnCtx)
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			discardLocalSpeech(provider, in.UtteranceID)
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_play")
			s.mu.Unlock()
			return nil
		}
		if len(all) == 1 {
			s.spokenPresented = spokenPresentation{Epoch: s.epoch, Entries: all}
			return s.playSpokenEntryLocked(turnCtx, provider, in, turnEpoch, turnID, all[0], intent.Full)
		}
		kind := DirectOutcomeClarification
		if len(all) == 0 {
			kind = DirectOutcomeAnswer
		}
		return s.presentPendingLocked(turnCtx, provider, in, turnEpoch, turnID, "", kind)
	}

	entries := s.presentedEntriesLocked()
	if len(entries) == 0 {
		return s.presentPendingLocked(turnCtx, provider, in, turnEpoch, turnID, "I haven't listed your replies yet.", DirectOutcomeClarification)
	}

	switch intent.Kind {
	case SpokenPlayIt:
		if len(entries) > 1 {
			return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification,
				"Which reply? "+selectionHint(entries))
		}
		return s.playSpokenEntryLocked(turnCtx, provider, in, turnEpoch, turnID, entries[0], intent.Full)

	case SpokenPlayOrdinal:
		idx := intent.Ordinal - 1
		if intent.Ordinal < 0 {
			idx = len(entries) - 1
		}
		if idx < 0 || idx >= len(entries) {
			return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification,
				fmt.Sprintf("That list only has %s. %s", spokenCount(len(entries)), selectionHint(entries)))
		}
		return s.playSpokenEntryLocked(turnCtx, provider, in, turnEpoch, turnID, entries[idx], intent.Full)

	case SpokenPlaySender:
		var matches []int
		for i, e := range entries {
			if senderMatchesSpoken(e.Sender, intent.Sender) {
				matches = append(matches, i)
			}
		}
		switch len(matches) {
		case 0:
			return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification,
				fmt.Sprintf("I don't see a reply from %s in that list. %s", intent.Sender, selectionHint(entries)))
		case 1:
			return s.playSpokenEntryLocked(turnCtx, provider, in, turnEpoch, turnID, entries[matches[0]], intent.Full)
		}
		words := make([]string, len(matches))
		for i, m := range matches {
			words[i] = "'play the " + spokenOrdinalWord(m) + " one'"
		}
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification,
			fmt.Sprintf("I have more than one reply from %s. Say %s.", intent.Sender, spokenJoinOr(words)))
	}
	s.mu.Unlock()
	return nil
}

// spokenOrdinalWord names a zero-based list position. Lists bound from a long
// recap can exceed the explicit-list ordinals, so later positions fall back to
// the numeric form.
func spokenOrdinalWord(i int) string {
	if i < len(spokenOrdinalWords) {
		return spokenOrdinalWords[i]
	}
	return fmt.Sprintf("number %d", i+1)
}

func spokenJoinOr(items []string) string {
	if len(items) == 2 {
		return items[0] + " or " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", or " + items[len(items)-1]
}

func senderMatchesSpoken(sender, spoken string) bool {
	name := " " + strings.Join(strings.Fields(strings.ToLower(sender)), " ") + " "
	hint := strings.Join(strings.Fields(strings.ToLower(spoken)), " ")
	return hint != "" && strings.Contains(name, " "+hint+" ")
}

// playSpokenEntryLocked rechecks dismissal, completion and access for the
// bound entry, then admits it to the card-play queue. A failed recheck is
// spoken and never retargets another reply.
func (s *Session) playSpokenEntryLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, e spokenEntry, full bool) error {
	unavailable := func(text string) error {
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeUnavailable, text)
	}
	live := func() *ReplyRecord {
		rec, ok := s.replies[e.MessageID]
		if !ok || rec.Completed || rec.Dismissed || rec.SenderAgentID != e.SenderAgentID {
			return nil
		}
		return rec
	}
	// Presented positions stay fixed so ordinals keep their meaning after a
	// selection; a reply that settled or was dismissed is reported, never
	// replaced by another.
	if live() == nil {
		return unavailable("That reply is no longer available.")
	}
	allowed := s.accessAllowedWithUnlockLocked(turnCtx, e.SenderAgentID)
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_play")
		s.mu.Unlock()
		return nil
	}
	rec := live()
	if rec == nil {
		return unavailable("That reply is no longer available.")
	}
	if !allowed {
		return unavailable("I can't play that reply because access to its sender has changed.")
	}
	if !s.canEmitAudioLocked() {
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeUnavailable, "I can't play that reply right now.")
	}
	rendition := RenditionKind("")
	if full && s.replyRendererV1 {
		rendition = RenditionFull
	}
	s.admitSpokenPlayLocked(rec, rendition)
	s.recordTimelineLocked(TimelineSpokenPlay, s.generation, rec.MessageID, "", "play_admitted")
	discardLocalSpeech(provider, in.UtteranceID)
	s.mu.Unlock()
	return nil
}

// admitSpokenPlayLocked queues rec on the single card-play slot exactly as an
// explicit card.action("selected") does, so the Hub's access gate and the
// verified Play pipeline (Pending -> Played on completion) are reused.
func (s *Session) admitSpokenPlayLocked(rec *ReplyRecord, rendition RenditionKind) {
	if p := s.pendingCardPlay; p != nil && p.MessageID == rec.MessageID && p.Epoch == s.epoch && (rendition == "" || rendition == p.Rendition) {
		return
	}
	if p := s.activeCardPlay; p != nil && p.MessageID == rec.MessageID && p.Epoch == s.epoch && (rendition == "" || rendition == p.Rendition) {
		return
	}
	s.emitReplyDiagLocked(ReplyDiagEvent{
		Stage:             "reply.play_eligibility",
		Outcome:           "ok",
		MessageID:         rec.MessageID,
		PlayRefusalReason: "none",
		ManualPlay:        true,
	})
	s.dropPendingCardPlayLocked("superseded")
	s.cancelInFlightSynthLocked()
	s.stopActivePlaybackLocked(stopPlaybackOptions{
		emitCancel:        true,
		cancelMessage:     "superseded by spoken reply selection",
		timelineDetail:    "card_selected_interrupt",
		replyState:        CardPlaybackInterrupted,
		hasRemainder:      true,
		emitCard:          true,
		skipMessageID:     rec.MessageID,
		recordInterrupted: true,
	})
	rec.AwaitExplicitSelection = false
	s.pendingCardPlay = &PendingCardPlay{Epoch: s.epoch, MessageID: rec.MessageID, Rendition: rendition}
	select {
	case s.cardPlayNotify <- struct{}{}:
	default:
	}
}

// handlePendingReplyCallLocked resolves a provider play_pending_reply signal.
// When the session holds a trusted transcript (text turn or final, unconflicted
// input evidence) the deterministic matcher decides: the model's arguments are
// ignored and a transcript that is not itself the command (quoted data, an
// assistant echo) leaves the call inert. Otherwise the validated tool intent is
// used. Caller holds s.mu and returns with s.mu released.
func (s *Session) handlePendingReplyCallLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, call *PendingReplyCall, ev *SealedEvidence) error {
	inert := func(detail string) error {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineSpokenPlay, s.generation, "", "", detail)
		s.mu.Unlock()
		return nil
	}
	if !s.spokenPlayAllowed {
		s.catalogDiag.RejectedModelResponses++
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeUnavailable, "I can't play replies from here.")
	}
	trusted := in.Transcript
	if trusted == "" && ev != nil && ev.Final && !ev.Unavailable && !ev.Conflicting {
		trusted = ev.Text
	}
	intent := call.Intent
	if trusted != "" {
		matched, ok := MatchSpokenPlayIntent(trusted)
		if !ok {
			return inert("play_call_uncorroborated")
		}
		intent = matched
	}
	return s.handleSpokenPlayLocked(turnCtx, provider, in, turnEpoch, turnID, intent)
}
