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

package catalog

import (
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// SourceMismatchAction classifies what the Hub must do when a model-proposed
// read_context call conflicts with the trusted user transcript.
type SourceMismatchAction string

const (
	// SourceMismatchNone means no cross-source conflict was detected.
	SourceMismatchNone SourceMismatchAction = ""
	// SourceMismatchRewriteInbox means the trusted transcript unambiguously
	// asked for consolidated Scion Inbox, Inbox is available, and the model
	// mistakenly proposed KindReplies; discard the replies call and build a
	// fresh solo KindInbox lookup with zero carried-over hints or limits.
	SourceMismatchRewriteInbox SourceMismatchAction = "rewrite_inbox"
	// SourceMismatchInboxUnavailable means the trusted transcript unambiguously
	// asked for consolidated Scion Inbox, Inbox is unavailable, and the model
	// mistakenly proposed KindReplies; emit unavailable_here instead of silently
	// substituting the Voice reply queue.
	SourceMismatchInboxUnavailable SourceMismatchAction = "inbox_unavailable"
	// SourceMismatchRejectInboxForReplies means the model proposed KindInbox
	// while the trusted transcript explicitly named unplayed Voice replies;
	// reject and emit unavailable_here.
	SourceMismatchRejectInboxForReplies SourceMismatchAction = "reject_inbox_for_replies"
	// SourceMismatchClarifyAmbiguous means the trusted transcript is genuinely
	// ambiguous between Scion Inbox and unplayed Voice replies when both are
	// available; clarify once before reading either source.
	SourceMismatchClarifyAmbiguous SourceMismatchAction = "clarify_ambiguous"
	// SourceMismatchRoutePendingReplies means the model proposed KindInbox for a
	// trusted transcript that asks to catch up on or summarize pending messages
	// or replies while Live pending replies exist; discard the Inbox read and
	// answer from the Live pending replies instead.
	SourceMismatchRoutePendingReplies SourceMismatchAction = "route_pending_replies"
	// SourceMismatchRejectInboxForSend means the model proposed KindInbox while
	// the trusted transcript is shaped like a request to message an agent;
	// reject the read and emit unavailable_here. Nothing is sent: the user must
	// repeat the request so it goes through send grounding on its own turn.
	SourceMismatchRejectInboxForSend SourceMismatchAction = "reject_inbox_for_send"
	// SourceMismatchPendingQueueRecap means the trusted transcript asked about
	// the plural pending agent messages or replies as a whole (no Inbox, no
	// named sender) while the model proposed a read or no tool at all; discard
	// the read and speak a queue recap for 0, 1 or many pending replies.
	SourceMismatchPendingQueueRecap SourceMismatchAction = "pending_queue_recap"
	// SourceMismatchPendingQueueBare means the trusted transcript was only the
	// bare word "pending"; speak the queue recap when replies are pending and
	// otherwise ask whether agent replies or the Scion Inbox is meant. A single
	// sender is never chosen implicitly.
	SourceMismatchPendingQueueBare SourceMismatchAction = "pending_queue_bare"
	// SourceMismatchPendingQueueMessages means the trusted transcript was an
	// unqualified literal "Do I have [any] messages?" ask while the model
	// proposed a read; discard the read, clarify when sources compete or are
	// unknown, and otherwise answer existence/count only without content recap.
	SourceMismatchPendingQueueMessages SourceMismatchAction = "pending_queue_messages"
)

// PendingQueueAsk classifies a trusted transcript that asks about the pending
// agent reply queue as a whole.
type PendingQueueAsk int

const (
	// PendingQueueNone is any other utterance.
	PendingQueueNone PendingQueueAsk = iota
	// PendingQueuePlural is a plural pending agent messages or replies ask.
	PendingQueuePlural
	// PendingQueueBare is the bare word "pending" (optionally as "what's pending").
	PendingQueueBare
	// PendingQueueMessages is an unqualified literal "Do I have [any] messages?" ask.
	PendingQueueMessages
)

// CanonicalPendingClarifyText is the spoken clarification for a bare "pending"
// when no agent reply is pending.
const CanonicalPendingClarifyText = "Do you mean agent replies or your Scion Inbox?"

// CanonicalMessagesClarifyText is the spoken clarification for an unqualified
// "Do I have [any] messages?" ask when competing or unknown sources (Updates,
// Requests, Scion Inbox) must be disambiguated before any disclosure, read, or
// playback.
const CanonicalMessagesClarifyText = "Do you mean Updates, replies in Requests, or your Scion Inbox?"

// CanonicalInboxUnavailableText is the task-specific unavailable_here caption
// for consolidated Scion Inbox reads.
const CanonicalInboxUnavailableText = "I can’t access your Scion Inbox here."

// CanonicalInboxSendShapedText is the caption when a send-shaped utterance was
// proposed as an Inbox read; nothing was read or sent.
const CanonicalInboxSendShapedText = "I didn’t send that or read your Inbox. Say the message again to send it."

// CanonicalInboxAmbiguousText is the clarification caption when a trusted
// utterance could refer to either Scion Inbox or unplayed Voice replies.
const CanonicalInboxAmbiguousText = "Your Scion Inbox or unplayed Voice replies?"

var (
	// Explicit consolidated Scion Inbox asks where the Inbox is the request
	// object (outside quoted spans). Bare topic mentions like "about the inbox
	// redesign" or "what Holly said about my inbox" intentionally do not match.
	unambiguousInboxRe = regexp.MustCompile(
		`^(?:` +
			`(?:please )?(?:check|show(?: me)?|read(?: me)?|summarize|open|review|get) (?:my |the )?(?:scion )?inbox` +
			`|(?:what(?:'s| is)|anything|is anything|do i have anything) (?:in |waiting in )?(?:my |the )?(?:scion )?inbox` +
			`|(?:my |the )?scion inbox(?: summary| status)?` +
			`|(?:what needs|anything need(?:ing|s)|does anything need) my attention` +
			`|(?:please )?(?:check|show(?: me)?|tell me) what needs my attention` +
			`)$`,
	)

	// Explicit unplayed Voice replies / specific agent reply asks (outside quoted spans).
	unambiguousVoiceRepliesRe = regexp.MustCompile(
		`\b(?:` +
			`unplayed (?:voice )?repl(?:y|ies)` +
			`|voice repl(?:y|ies)` +
			`|which (?:voice )?repl(?:y|ies) haven'?t played` +
			`|recent (?:agent )?repl(?:y|ies)` +
			`|(?:what|when) did [a-z0-9][a-z0-9._-]* say` +
			`)\b`,
	)

	// Catch-up and pending-message asks that name no Inbox: they refer to the
	// Live replies queued in this session. An explicit Inbox ask never matches.
	pendingLiveRepliesRe = regexp.MustCompile(
		`^(?:please )?(?:` +
			`catch me up(?: on (?:my |the )?pending (?:messages|replies))?` +
			`)(?: please)?$`,
	)

	// Plural pending agent messages/replies asked about as a whole queue. Fixed
	// shapes only: a named sender ("pending messages from Holly") or an Inbox
	// mention never matches.
	pendingQueuePluralRe = regexp.MustCompile(
		`^(?:please |hey |ok |okay )*(?:` +
			`(?:what(?:'s| is| are)?|which are|show me|tell me|read me|read|check|summarize|summarise|recap|list)` +
			`|(?:do|did) i have(?: any)?` +
			`|(?:are|is) there(?: any)?` +
			`|(?:any)` +
			`|how many` +
			`)? ?(?:of )?(?:my |the |our )?(?:` +
			`pending (?:agent |voice )?(?:messages|replies)` +
			`|(?:waiting|unread|new) (?:agent|voice) (?:messages|replies)` +
			`|(?:agent |voice )?(?:messages|replies) (?:that are |which are |are )?pending` +
			`|(?:agent|voice) (?:messages|replies) (?:that are |which are |are )?waiting` +
			`)(?: (?:do i have|are there|are waiting|are pending|i have))?(?: please)?$`,
	)

	// Bare "pending", with an optional question lead-in.
	pendingQueueBareRe = regexp.MustCompile(
		`^(?:please |hey |ok |okay )*(?:(?:what(?:'s| is)|anything|is anything|any|show me|tell me|check) )?pending(?: please)?$`,
	)

	// Unqualified "Do I have [any] messages?" without an explicit Inbox,
	// Updates, Requests, or named-sender qualifier. Routed through
	// PendingQueueMessages so competing or unknown sources clarify before
	// disclosure and clear Live context answers existence/count only.
	bareMessagesAskRe = regexp.MustCompile(
		`^(?:(?:please|hey|ok|okay),? )*do i have(?: any)? messages(?:,? please)?$`,
	)

	// Send-shaped utterances: an optional polite lead-in, a messaging verb and
	// a following object. isSendShaped excludes "tell me/us", "send me/us" and
	// "ask me/us", which address the assistant rather than an agent.
	sendShapedRe = regexp.MustCompile(
		`^(?:(?:please|hey|ok|okay|can you|could you|would you|will you) )*` +
			`(?:send|tell|ask|message|text|notify|ping|let) (\S.*)$`,
	)

	// Genuinely ambiguous asks that could mean Scion Inbox or unplayed Voice replies.
	ambiguousWaitingRe = regexp.MustCompile(
		`\b(?:` +
			`what(?:'s| is) waiting(?: for me)?` +
			`|anything waiting(?: for me)?` +
			`|is anything waiting` +
			`|do i have anything waiting` +
			`)\b`,
	)
)

// ClassifyPendingQueueAsk reports whether a trusted transcript asks about the
// pending agent reply queue as a whole. Quoted spans are data and never match;
// any Inbox mention (an explicit Inbox ask) never matches.
func ClassifyPendingQueueAsk(transcript string) PendingQueueAsk {
	if strings.TrimSpace(transcript) == "" {
		return PendingQueueNone
	}
	u := normalizeUtterance(StripQuotedSpans(transcript))
	if u == "" || strings.Contains(u, "inbox") {
		return PendingQueueNone
	}
	switch {
	case pendingQueueBareRe.MatchString(u):
		return PendingQueueBare
	case bareMessagesAskRe.MatchString(u):
		return PendingQueueMessages
	case pendingQueuePluralRe.MatchString(u):
		return PendingQueuePlural
	}
	return PendingQueueNone
}

// ClassifySourceMismatch checks whether a model-proposed read_context call
// conflicts with a trusted user transcript. Never routes from a quoted phrase
// alone. Returns SourceMismatchNone when transcript is empty (audio-only turn).
func ClassifySourceMismatch(transcript string, reqs []recall.FactRequest, snap Snapshot) (SourceMismatchAction, string) {
	return ClassifySourceMismatchWithPending(transcript, reqs, snap, 0)
}

// ClassifySourceMismatchWithPending is ClassifySourceMismatch with the number
// of Live replies still pending in the session. When pendingLive > 0, a
// proposed Inbox read does not survive a catch-up or pending-message ask (it is
// routed to the Live pending replies) or an ambiguous "what's waiting" ask (it
// is clarified aloud). Explicit Inbox asks are unaffected.
func ClassifySourceMismatchWithPending(transcript string, reqs []recall.FactRequest, snap Snapshot, pendingLive int) (SourceMismatchAction, string) {
	if strings.TrimSpace(transcript) == "" || len(reqs) == 0 {
		return SourceMismatchNone, ""
	}
	unquoted := normalizeUtterance(StripQuotedSpans(transcript))
	if unquoted == "" {
		return SourceMismatchNone, ""
	}

	hasReplies := false
	hasInbox := false
	repliesNamesHintInUtterance := false
	for _, fr := range reqs {
		switch fr.Kind {
		case recall.KindReplies:
			hasReplies = true
			if hintInUtterance(unquoted, fr.TargetHint) || hintInUtterance(unquoted, fr.ProjectHint) {
				repliesNamesHintInUtterance = true
			}
		case recall.KindInbox:
			hasInbox = true
		}
	}

	// Plural, bare, or unqualified messages asks never resolve to one sender
	// or to the Inbox, whichever read the model proposed.
	switch ClassifyPendingQueueAsk(transcript) {
	case PendingQueuePlural:
		return SourceMismatchPendingQueueRecap, ""
	case PendingQueueBare:
		return SourceMismatchPendingQueueBare, ""
	case PendingQueueMessages:
		return SourceMismatchPendingQueueMessages, ""
	}

	asksInbox := unambiguousInboxRe.MatchString(unquoted)
	asksVoiceReplies := unambiguousVoiceRepliesRe.MatchString(unquoted)
	asksAmbiguousWaiting := ambiguousWaitingRe.MatchString(unquoted)

	// Reverse mismatch: model proposed KindInbox when trusted transcript names
	// unplayed Voice replies (and not Scion Inbox).
	if hasInbox && asksVoiceReplies && !asksInbox {
		return SourceMismatchRejectInboxForReplies, "I can’t check unplayed Voice replies through your Scion Inbox."
	}

	// Send-shaped text must never silently become an Inbox read. An explicit
	// Inbox ask ("tell me what needs my attention") is not send-shaped.
	if hasInbox && !asksInbox && !asksVoiceReplies && isSendShaped(unquoted) {
		return SourceMismatchRejectInboxForSend, CanonicalInboxSendShapedText
	}

	// Live pending replies exist and the user asked to catch up on them without
	// naming the Inbox: the Inbox is the wrong source.
	if hasInbox && pendingLive > 0 && !asksInbox && !asksVoiceReplies {
		if pendingLiveRepliesRe.MatchString(unquoted) {
			return SourceMismatchRoutePendingReplies, ""
		}
		if asksAmbiguousWaiting {
			return SourceMismatchClarifyAmbiguous, CanonicalInboxAmbiguousText
		}
	}

	// Forward mismatch: trusted transcript unambiguously asks for consolidated
	// Scion Inbox as the request object while model proposed KindReplies
	// (without KindInbox) and without a transcript-confirmed agent/project hint.
	if asksInbox && !asksVoiceReplies && !repliesNamesHintInUtterance && hasReplies && !hasInbox {
		if snap.InboxReadAvailable() {
			return SourceMismatchRewriteInbox, ""
		}
		return SourceMismatchInboxUnavailable, CanonicalInboxUnavailableText
	}

	// Genuine ambiguity: "What's waiting for me?" when both Inbox and Voice
	// replies/queue are available — clarify before reading either source.
	if asksAmbiguousWaiting && !asksInbox && !asksVoiceReplies && (hasInbox || hasReplies) {
		voiceAvailable := snap.AllowsTask(TaskVoicePending) || snap.AllowsTask(TaskAgentReply)
		if snap.InboxReadAvailable() && voiceAvailable {
			return SourceMismatchClarifyAmbiguous, CanonicalInboxAmbiguousText
		}
	}

	return SourceMismatchNone, ""
}

func hintInUtterance(normUtterance, hint string) bool {
	h := normalizeUtterance(hint)
	if h == "" {
		return false
	}
	return strings.Contains(" "+normUtterance+" ", " "+h+" ") ||
		strings.Contains(normUtterance, h+"'s")
}

func isSendShaped(normUtterance string) bool {
	m := sendShapedRe.FindStringSubmatch(normUtterance)
	if m == nil {
		return false
	}
	rest := m[1]
	for _, pron := range []string{"me", "us"} {
		if rest == pron || strings.HasPrefix(rest, pron+" ") {
			return false
		}
	}
	return true
}
