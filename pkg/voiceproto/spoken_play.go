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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// maxSpokenPresentedReplies bounds the list offered for voice selection.
const maxSpokenPresentedReplies = 5

// maxSpokenOrdinal bounds the position a user can name. A list bound from a
// recap can hold up to the recap size, longer than an explicit list.
const maxSpokenOrdinal = maxCatchupRecapItems

var spokenOrdinalWords = []string{"first", "second", "third", "fourth", "fifth", "sixth", "seventh", "eighth", "ninth", "tenth", "eleventh", "twelfth"}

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
	// Fenced is true after an Updates navigation turn or a competing-source
	// clarification moved the subject away from a previously presented reply
	// list. While Fenced is true in the current epoch, ambiguous "play it" and
	// ordinal follow-ups clarify without playing or naming any old reply until
	// the user explicitly lists replies again.
	Fenced bool
}

const (
	// spokenUpdatesSafeNavCopy guides the user to the Updates view without
	// promising Play or disclosing any card content.
	spokenUpdatesSafeNavCopy = "Open Updates to choose a card."

	// spokenCompetingSourcesClarifyCopy disambiguates an uncorroborated
	// list request when both Updates and replies in Requests may exist, before
	// playing or naming any reply.
	spokenCompetingSourcesClarifyCopy = "Do you mean Updates or replies in Requests?"

	// UnverifiedSelectionHint is the honest selection hint spoken when the
	// session cannot verify spoken playback commands by voice.
	UnverifiedSelectionHint = catalog.UnverifiedVoicePlayHint
)

func isSpokenPlayAdmissionIntent(kind SpokenPlayIntentKind) bool {
	switch kind {
	case SpokenPlayPending, SpokenPlayIt, SpokenPlayOrdinal, SpokenPlaySender:
		return true
	default:
		return false
	}
}

// UnreadUpdatesCount reports the live-authorized unread proactive Updates
// count for a session without disclosing bodies, summaries, or sender details.
//
// Complete must be true only when the underlying query examined every
// candidate without hitting a page cap or error; callers must never infer 0
// when Complete is false or an error is returned.
type UnreadUpdatesCount struct {
	Count    int
	Complete bool
}

// UnreadUpdatesCounter is an optional read-only seam supplied by the Hub to
// query live-authorized unread proactive Updates. Implementations must
// revalidate authorization on every call (never returning stale cached counts)
// and deduplicate strictly by UpdateID / SourceMessageID (never by sender).
type UnreadUpdatesCounter func(ctx context.Context) (UnreadUpdatesCount, error)

// SetUnreadUpdatesCounter installs the optional read-only unread-Updates
// counter used for spoken Updates navigation and competing-source
// disambiguation.
func (s *Session) SetUnreadUpdatesCounter(fn UnreadUpdatesCounter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unreadUpdatesCounter = fn
}

// countUnreadUpdatesWithUnlockLocked queries the optional read-only unread
// Updates counter with s.mu released. Callers must revalidate
// isTurnCurrentLocked after it returns.
// Returns (res, true) only when proactive is negotiated, a counter is
// installed, and it returned err == nil with a non-negative count.
func (s *Session) countUnreadUpdatesWithUnlockLocked(ctx context.Context) (UnreadUpdatesCount, bool) {
	if !s.proactiveNegotiated || s.unreadUpdatesCounter == nil {
		return UnreadUpdatesCount{}, false
	}
	counter := s.unreadUpdatesCounter
	s.mu.Unlock()
	res, err := counter(ctx)
	s.mu.Lock()
	if err != nil || res.Count < 0 {
		return UnreadUpdatesCount{}, false
	}
	return res, true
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
func selectionHint(entries []spokenEntry, verifiedVoice bool) string {
	if !verifiedVoice {
		return UnverifiedSelectionHint
	}
	if len(entries) == 1 {
		return "Say 'play it' to hear it."
	}
	return fmt.Sprintf("Say 'play the first one' or 'play the one from %s'.", entries[0].Sender)
}

// presentationText renders the spoken list. Restored replies (already pending
// before this connection) are worded differently from newly arrived ones.
func presentationText(total int, entries []spokenEntry, verifiedVoice bool) string {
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
			return fmt.Sprintf("You still have one reply from %s waiting. %s", e.Sender, selectionHint(entries, verifiedVoice))
		}
		return fmt.Sprintf("You have one reply from %s. %s", e.Sender, selectionHint(entries, verifiedVoice))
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
	return lead + " " + selectionHint(entries, verifiedVoice)
}

// speakLocalLocked emits a Hub-authored spoken outcome (caption equals speech)
// and releases s.mu.
func (s *Session) speakLocalLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, kind DirectOutcomeKind, text string) error {
	return s.emitLocalDirectOutcomeLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcome{Kind: kind, Text: text}, true)
}

// presentEntriesLocked records all (capped to maxSpokenPresentedReplies) as
// the selection list and speaks the rendered presentation. Caller holds s.mu
// and returns with s.mu released.
func (s *Session) presentEntriesLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, all []spokenEntry, prefix string, kind DirectOutcomeKind, verified bool) error {
	entries := all
	if len(entries) > maxSpokenPresentedReplies {
		entries = entries[:maxSpokenPresentedReplies]
	}
	s.spokenPresented = spokenPresentation{Epoch: s.epoch, Entries: append([]spokenEntry(nil), entries...)}
	s.focusPresentedEntriesLocked(entries)
	allowVoiceHint := verified && s.providerCanVerifySpokenAnswerLocked()
	text := presentationText(len(all), entries, allowVoiceHint)
	if prefix != "" {
		text = prefix + " " + text
	}
	return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, kind, text)
}

// focusPresentedEntriesLocked makes a freshly presented reply list the recall
// focus, in the order the user heard it, so "tell me more about the second
// one" follows the same list as "play the second one". An empty list leaves
// focus unchanged. Caller holds s.mu.
func (s *Session) focusPresentedEntriesLocked(entries []spokenEntry) {
	if len(entries) == 0 {
		return
	}
	sources := make([]focusedSourceRef, 0, len(entries))
	for _, e := range entries {
		src := focusedSourceRef{MessageID: e.MessageID, AgentID: e.SenderAgentID, Speaker: e.Sender, Kind: recall.FactReply}
		if rec, ok := s.replies[e.MessageID]; ok && rec.SenderAgentID == e.SenderAgentID {
			src.Project = rec.Project
			src.Verified = rec.ParentVerified || rec.isConfirmedProactive()
		}
		sources = append(sources, src)
	}
	s.setFocusLocked("", sources)
}

// presentPendingLocked lists the pending replies and records them as the
// selection list. prefix is spoken first when non-empty.
func (s *Session) presentPendingLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, prefix string, kind DirectOutcomeKind, verified bool) error {
	all := s.authorizedPendingEntriesLocked(turnCtx)
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_play")
		s.mu.Unlock()
		return nil
	}
	return s.presentEntriesLocked(turnCtx, provider, in, turnEpoch, turnID, all, prefix, kind, verified)
}

// handleUpdatesNavLocked answers an explicit Updates navigation request.
// It never opens items, reads bodies, plays audio for any card, mutates
// s.spokenPresented, or dispatches messages. An exact count is stated only for
// a verified request with a complete authorized result; errors and incomplete
// results never infer 0. Uses DirectOutcomeLimitation so exact transcript
// verification protects spoken numbers against alteration. Caller holds s.mu
// and returns with s.mu released.
func (s *Session) handleUpdatesNavLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, verified bool) error {
	if !verified || !s.proactiveNegotiated || s.unreadUpdatesCounter == nil {
		s.spokenPresented = spokenPresentation{Epoch: s.epoch, Fenced: true}
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeLimitation, spokenUpdatesSafeNavCopy)
	}
	res, ok := s.countUnreadUpdatesWithUnlockLocked(turnCtx)
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_play")
		s.mu.Unlock()
		return nil
	}
	s.spokenPresented = spokenPresentation{Epoch: s.epoch, Fenced: true}
	if !ok || !res.Complete {
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeLimitation, spokenUpdatesSafeNavCopy)
	}
	var text string
	switch res.Count {
	case 0:
		text = "You have no unread updates."
	case 1:
		text = "You have one unread update. " + spokenUpdatesSafeNavCopy
	default:
		text = fmt.Sprintf("You have %s unread updates. %s", spokenCount(res.Count), spokenUpdatesSafeNavCopy)
	}
	return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeLimitation, text)
}

// handleUncorroboratedListLocked resolves an uncorroborated (audio-only) list
// tool call. When proactive Updates are negotiated and unread Updates exist —
// or their count is unknown (missing counter, lookup error, or incomplete
// result, none of which may be treated as zero) — it clarifies before naming
// any reply, or offers safe navigation when no pending replies exist. Live
// reply access is verified after any unlocked Updates lookup. It never admits
// playback. Caller holds s.mu and returns with s.mu released.
func (s *Session) handleUncorroboratedListLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64) error {
	proactive := s.proactiveNegotiated
	var updates UnreadUpdatesCount
	var updatesOK bool
	if proactive {
		updates, updatesOK = s.countUnreadUpdatesWithUnlockLocked(turnCtx)
	}
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_play")
		s.mu.Unlock()
		return nil
	}
	// Verify live reply access and liveness after the unlocked Updates lookup
	// so a sender revoked while the counter ran is never named.
	all := s.authorizedPendingEntriesLocked(turnCtx)
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_spoken_play")
		s.mu.Unlock()
		return nil
	}
	updatesMayExist := proactive && (!updatesOK || !updates.Complete || updates.Count > 0)
	if len(all) > 0 && updatesMayExist {
		// Competing sources (including unknown Updates state): fence any prior
		// reply list and clarify before naming any reply.
		s.spokenPresented = spokenPresentation{Epoch: s.epoch, Fenced: true}
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification, spokenCompetingSourcesClarifyCopy)
	}
	if len(all) == 0 {
		if updatesMayExist {
			s.spokenPresented = spokenPresentation{Epoch: s.epoch, Fenced: true}
			return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeLimitation,
				presentationText(0, nil, false)+" "+spokenUpdatesSafeNavCopy)
		}
		s.spokenPresented = spokenPresentation{Epoch: s.epoch, Entries: nil}
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeAnswer, presentationText(0, nil, false))
	}
	return s.presentEntriesLocked(turnCtx, provider, in, turnEpoch, turnID, all, "", DirectOutcomeAnswer, false)
}

// handleSpokenPlayLocked resolves a spoken playback intent. It never sends,
// never starts the mic, and plays only through the card-play queue so the Hub
// access gate and Pending -> Played semantics are shared with a tap. Caller
// holds s.mu and returns with s.mu released.
func (s *Session) handleSpokenPlayLocked(turnCtx context.Context, provider Provider, in *CommittedTurn, turnEpoch, turnID uint64, intent SpokenPlayIntent, verified bool) error {
	s.recordTimelineLocked(TimelineSpokenPlay, s.generation, "", "", fmt.Sprintf("intent=%d", intent.Kind))
	// Independent Hub-side fail-closed guard: never admit playback or leak
	// reply metadata on an unverified play_* intent.
	if !verified && isSpokenPlayAdmissionIntent(intent.Kind) {
		s.catalogDiag.RejectedModelResponses++
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineSpokenPlay, s.generation, "", "", "play_call_unverified")
		s.mu.Unlock()
		return nil
	}
	switch intent.Kind {
	case SpokenPlayUpdatesNav:
		return s.handleUpdatesNavLocked(turnCtx, provider, in, turnEpoch, turnID, verified)

	case SpokenPlayList:
		if !verified {
			return s.handleUncorroboratedListLocked(turnCtx, provider, in, turnEpoch, turnID)
		}
		return s.presentPendingLocked(turnCtx, provider, in, turnEpoch, turnID, "", DirectOutcomeAnswer, true)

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
		return s.presentEntriesLocked(turnCtx, provider, in, turnEpoch, turnID, all, "", kind, true)
	}

	if s.spokenPresented.Epoch == s.epoch && s.spokenPresented.Fenced &&
		(intent.Kind == SpokenPlayIt || intent.Kind == SpokenPlayOrdinal) {
		copyText := spokenCompetingSourcesClarifyCopy
		if s.incompleteRecapLocked() {
			copyText = RecallIncompleteRecapText
		}
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification, copyText)
	}

	entries := s.presentedEntriesLocked()
	if len(entries) == 0 {
		return s.presentPendingLocked(turnCtx, provider, in, turnEpoch, turnID, "I haven't listed your replies yet.", DirectOutcomeClarification, true)
	}

	allowVoiceHint := s.providerCanVerifySpokenAnswerLocked()
	switch intent.Kind {
	case SpokenPlayIt:
		if len(entries) > 1 {
			return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification,
				"Which reply? "+selectionHint(entries, allowVoiceHint))
		}
		return s.playSpokenEntryLocked(turnCtx, provider, in, turnEpoch, turnID, entries[0], intent.Full)

	case SpokenPlayOrdinal:
		idx := intent.Ordinal - 1
		if intent.Ordinal < 0 {
			idx = len(entries) - 1
		}
		if idx < 0 || idx >= len(entries) {
			return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification,
				fmt.Sprintf("That list only has %s. %s", spokenCount(len(entries)), selectionHint(entries, allowVoiceHint)))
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
				fmt.Sprintf("I don't see a reply from %s in that list. %s", intent.Sender, selectionHint(entries, allowVoiceHint)))
		case 1:
			return s.playSpokenEntryLocked(turnCtx, provider, in, turnEpoch, turnID, entries[matches[0]], intent.Full)
		}
		words := make([]string, len(matches))
		for i, m := range matches {
			words[i] = "'play the " + spokenOrdinalWords[m] + " one'"
		}
		return s.speakLocalLocked(turnCtx, provider, in, turnEpoch, turnID, DirectOutcomeClarification,
			fmt.Sprintf("I have more than one reply from %s. Say %s.", intent.Sender, spokenJoinOr(words)))
	}
	s.mu.Unlock()
	return nil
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
// When the session holds a trusted transcript (text turn or final, unconflicted,
// non-canceled input evidence) the deterministic matcher decides: the model's
// arguments are ignored and a transcript that is not itself the command (quoted
// data, an assistant echo) leaves the call inert. When no verified transcript
// is available (audio-only Gemini or missing/conflicting/unavailable per-turn
// evidence on OpenAI), only navigation/list intents are allowed and every
// playback action (play_pending, play_it, play_ordinal, play_sender) fails
// closed. Caller holds s.mu and returns with s.mu released.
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
	trusted := strings.TrimSpace(in.Transcript)
	if trusted == "" && s.providerCanVerifySpokenAnswerLocked() && ev != nil && ev.Final && !ev.Unavailable && !ev.Conflicting && !ev.Canceled {
		trusted = strings.TrimSpace(ev.Text)
	}
	intent := call.Intent
	verified := false
	if trusted != "" {
		matched, ok := MatchSpokenPlayIntent(trusted)
		if !ok {
			return inert("play_call_uncorroborated")
		}
		intent = matched
		verified = true
	}
	if !verified && isSpokenPlayAdmissionIntent(intent.Kind) {
		s.catalogDiag.RejectedModelResponses++
		return inert("play_call_unverified")
	}
	return s.handleSpokenPlayLocked(turnCtx, provider, in, turnEpoch, turnID, intent, verified)
}
