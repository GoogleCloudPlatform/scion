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
)

// CanonicalInboxUnavailableText is the task-specific unavailable_here caption
// for consolidated Scion Inbox reads.
const CanonicalInboxUnavailableText = "I can’t access your Scion Inbox here."

// CanonicalInboxAmbiguousText is the clarification caption when a trusted
// utterance could refer to either Scion Inbox or unplayed Voice replies.
const CanonicalInboxAmbiguousText = "Your Scion Inbox or unplayed Voice replies?"

var (
	// Explicit consolidated Scion Inbox asks (outside quoted spans).
	unambiguousInboxRe = regexp.MustCompile(
		`\b(?:` +
			`(?:my |the )?(?:scion )?inbox` +
			`|what needs my attention` +
			`|anything need(?:ing|s) my attention` +
			`|what(?:'s| is) in (?:my |the )?(?:scion )?inbox` +
			`|check (?:my |the )?(?:scion )?inbox` +
			`)\b`,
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

// ClassifySourceMismatch checks whether a model-proposed read_context call
// conflicts with a trusted user transcript. Never routes from a quoted phrase
// alone. Returns SourceMismatchNone when transcript is empty (audio-only turn).
func ClassifySourceMismatch(transcript string, reqs []recall.FactRequest, snap Snapshot) (SourceMismatchAction, string) {
	if strings.TrimSpace(transcript) == "" || len(reqs) == 0 {
		return SourceMismatchNone, ""
	}
	unquoted := normalizeUtterance(StripQuotedSpans(transcript))
	if unquoted == "" {
		return SourceMismatchNone, ""
	}

	hasReplies := false
	hasInbox := false
	for _, fr := range reqs {
		switch fr.Kind {
		case recall.KindReplies:
			hasReplies = true
		case recall.KindInbox:
			hasInbox = true
		}
	}

	asksInbox := unambiguousInboxRe.MatchString(unquoted)
	asksVoiceReplies := unambiguousVoiceRepliesRe.MatchString(unquoted)
	asksAmbiguousWaiting := ambiguousWaitingRe.MatchString(unquoted)

	// Reverse mismatch: model proposed KindInbox when trusted transcript names
	// unplayed Voice replies (and not Scion Inbox).
	if hasInbox && asksVoiceReplies && !asksInbox {
		return SourceMismatchRejectInboxForReplies, "I can’t check unplayed Voice replies through your Scion Inbox."
	}

	// Forward mismatch: trusted transcript unambiguously asks for consolidated
	// Scion Inbox while model proposed KindReplies (without KindInbox).
	if asksInbox && !asksVoiceReplies && hasReplies && !hasInbox {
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
