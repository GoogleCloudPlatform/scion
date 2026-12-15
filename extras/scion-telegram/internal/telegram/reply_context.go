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

package telegram

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// maxReplyQuoteRunes bounds the quoted snippet inside RE-to metadata so
	// long Telegram messages stay compact and well under StructuredMessage's
	// MaxMetadataValueSize (4096 bytes) even with 4-byte UTF-8 runes.
	maxReplyQuoteRunes = 300

	// maxReplySenderRunes bounds the formatted sender label in RE-to metadata.
	maxReplySenderRunes = 64
)

// agentToAgentReplyRe captures both sender and recipient slugs from the
// FormatMessageV2 observer header ("👀 🤖 sender → 🤖 recipient 👀").
var agentToAgentReplyRe = regexp.MustCompile(`^(?:\[URGENT\] )?(?:\[Broadcast\] )?👀 🤖 (\S+) → 🤖 (\S+) 👀`)

// tgMessageTextOrCaption returns msg.Text when non-empty, falling back to
// msg.Caption for media messages.
func tgMessageTextOrCaption(msg *TGMessage) string {
	if msg == nil {
		return ""
	}
	if msg.Text != "" {
		return msg.Text
	}
	return msg.Caption
}

// tgMessageHasContent reports whether msg carries any user-visible text,
// caption, or supported media payload.
func tgMessageHasContent(msg *TGMessage) bool {
	if msg == nil {
		return false
	}
	if strings.TrimSpace(msg.Text) != "" || strings.TrimSpace(msg.Caption) != "" {
		return true
	}
	return len(msg.Photo) > 0 ||
		msg.Document != nil ||
		msg.Audio != nil ||
		msg.Video != nil ||
		msg.Sticker != nil ||
		msg.Animation != nil
}

// isForumTopicStub reports whether tgMsg.ReplyToMessage is Telegram's implicit
// forum topic creation stub rather than an explicit user reply. In supergroups
// with Forum Topics enabled, Telegram attaches reply_to_message pointing to
// the topic-creation service message (message_id == message_thread_id, empty
// text/caption/media, forum_topic_created set) on every top-level message in
// the topic.
func isForumTopicStub(tgMsg *TGMessage) bool {
	if tgMsg == nil || tgMsg.ReplyToMessage == nil {
		return false
	}
	reply := tgMsg.ReplyToMessage
	if reply.ForumTopicCreated != nil {
		return true
	}
	if tgMsg.MessageThreadID != 0 && reply.MessageID == tgMsg.MessageThreadID && !tgMessageHasContent(reply) {
		return true
	}
	return false
}

// formatReplyContext extracts and formats reply/quote context from tgMsg for
// the Hub's RE-to metadata key (promoted to DeliveryEnvelope.ReplyContext).
// Returns "" when tgMsg is not a real reply or carries no quotable content.
func formatReplyContext(tgMsg *TGMessage, botInfo *BotUser) string {
	if tgMsg == nil {
		return ""
	}

	quoteText := ""
	if tgMsg.Quote != nil {
		quoteText = sanitizeReplyText(tgMsg.Quote.Text)
	}

	reply := tgMsg.ReplyToMessage
	if reply == nil || isForumTopicStub(tgMsg) {
		if quoteText == "" {
			return ""
		}
		return truncateRunes(quoteText, maxReplyQuoteRunes)
	}

	isBot := botInfo != nil && botInfo.ID != 0 && reply.From != nil && reply.From.ID == botInfo.ID

	var senderLabel, quoted string
	if isBot {
		agentSender, botBody := extractBotReplySenderAndBody(tgMessageTextOrCaption(reply))
		if agentSender != "" {
			senderLabel = agentSender
		} else {
			senderLabel = formatReplyUser(reply.From, botInfo)
		}
		switch {
		case quoteText != "":
			quoted = quoteText
		case sanitizeReplyText(botBody) != "":
			quoted = sanitizeReplyText(botBody)
		default:
			quoted = formatReplyMediaLabel(reply)
		}
	} else {
		senderLabel = formatReplyUser(reply.From, nil)
		switch {
		case quoteText != "":
			quoted = quoteText
		case sanitizeReplyText(tgMessageTextOrCaption(reply)) != "":
			quoted = sanitizeReplyText(tgMessageTextOrCaption(reply))
		default:
			quoted = formatReplyMediaLabel(reply)
		}
	}

	if quoted == "" {
		return ""
	}

	quoted = truncateRunes(quoted, maxReplyQuoteRunes)
	if senderLabel != "" {
		senderLabel = truncateRunes(sanitizeReplyText(senderLabel), maxReplySenderRunes)
	}

	ts := ""
	if reply.Date > 0 {
		ts = time.Unix(reply.Date, 0).UTC().Format(time.RFC3339)
	}

	switch {
	case senderLabel != "" && ts != "":
		return fmt.Sprintf("%s (%s): %s", senderLabel, ts, quoted)
	case senderLabel != "":
		return fmt.Sprintf("%s: %s", senderLabel, quoted)
	case ts != "":
		return fmt.Sprintf("(%s): %s", ts, quoted)
	default:
		return quoted
	}
}

// formatReplyContext reads botInfo safely under the broker lock and formats
// reply/quote context for tgMsg.
func (b *TelegramBrokerV2) formatReplyContext(tgMsg *TGMessage) string {
	b.mu.RLock()
	var botCopy *BotUser
	if b.botInfo != nil {
		c := *b.botInfo
		botCopy = &c
	}
	b.mu.RUnlock()
	return formatReplyContext(tgMsg, botCopy)
}

// extractBotReplySenderAndBody extracts the originating agent identity and
// body text from a bot-formatted outbound message so reply context attributes
// the agent cleanly without repeating the outbound header line.
func extractBotReplySenderAndBody(text string) (sender, body string) {
	if text == "" {
		return "", ""
	}

	// Agent-to-agent observer format: attribute the originating sender slug.
	if m := agentToAgentReplyRe.FindStringSubmatch(text); m != nil {
		slug := strings.TrimRight(m[1], ":")
		if slug != "" {
			sender = "agent:" + slug
		}
		if idx := strings.IndexByte(text, '\n'); idx >= 0 {
			if rest := strings.TrimSpace(text[idx+1:]); rest != "" {
				return sender, rest
			}
		}
		return sender, text
	}

	// Standard agent message format ("🤖 slug ..." or "🤖 slug: body").
	if m := standardAgentRe.FindStringSubmatch(text); m != nil {
		rawSlug := m[1]
		slug := strings.TrimRight(rawSlug, ":")
		if slug != "" {
			sender = "agent:" + slug
		}
		if idx := strings.IndexByte(text, '\n'); idx >= 0 {
			if rest := strings.TrimSpace(text[idx+1:]); rest != "" {
				return sender, rest
			}
		} else if strings.HasSuffix(rawSlug, ":") {
			if rest := strings.TrimSpace(text[len(m[0]):]); rest != "" {
				return sender, rest
			}
		}
		return sender, text
	}

	// State-change card format ("✅ slug — Completed\n..."): keep the full
	// card text so the state label on line 1 is preserved.
	if m := stateChangeCardRe.FindStringSubmatch(text); m != nil {
		slug := strings.TrimRight(m[1], ":")
		if slug != "" {
			sender = "agent:" + slug
		}
		return sender, text
	}

	return "", text
}

// formatReplyUser formats a Telegram user (with optional BotUser fallback)
// into a concise sender label.
func formatReplyUser(u *TGUser, botFallback *BotUser) string {
	if u != nil {
		if username := sanitizeReplyText(u.Username); username != "" {
			return "@" + username
		}
		if name := sanitizeReplyText(strings.TrimSpace(u.FirstName + " " + u.LastName)); name != "" {
			return name
		}
		if u.ID != 0 {
			return fmt.Sprintf("telegram:%d", u.ID)
		}
	}
	if botFallback != nil {
		if username := sanitizeReplyText(botFallback.Username); username != "" {
			return "@" + username
		}
		if name := sanitizeReplyText(botFallback.FirstName); name != "" {
			return name
		}
	}
	return ""
}

// formatReplyMediaLabel returns a clean bracketed fallback label when replying
// to a media message that has no text or caption.
func formatReplyMediaLabel(msg *TGMessage) string {
	if msg == nil {
		return ""
	}
	switch {
	case msg.Document != nil:
		return formatBracketedMediaLabel("document", sanitizeReplyText(msg.Document.FileName))
	case len(msg.Photo) > 0:
		return "[photo]"
	case msg.Audio != nil:
		if title := sanitizeReplyText(msg.Audio.Title); title != "" {
			return formatBracketedMediaLabel("audio", title)
		}
		return formatBracketedMediaLabel("audio", sanitizeReplyText(msg.Audio.FileName))
	case msg.Video != nil:
		return formatBracketedMediaLabel("video", sanitizeReplyText(msg.Video.FileName))
	case msg.Animation != nil:
		return "[animation]"
	case msg.Sticker != nil:
		return "[sticker]"
	default:
		return ""
	}
}

// formatBracketedMediaLabel formats "[<kind>]" or "[<kind>: <detail>]",
// truncating detail before wrapping so oversized filenames/titles stay within
// maxReplyQuoteRunes and preserve the closing "]".
func formatBracketedMediaLabel(kind, detail string) string {
	if detail == "" {
		return "[" + kind + "]"
	}
	// Reserve runes for "[" + kind + ": " + "]" (len(kind)+4) plus "..." (3)
	// when truncation occurs so the wrapped label fits in maxReplyQuoteRunes.
	innerMax := maxReplyQuoteRunes - len(kind) - 4 - 3
	if innerMax < 1 {
		return "[" + kind + "]"
	}
	return fmt.Sprintf("[%s: %s]", kind, truncateRunes(detail, innerMax))
}

// sanitizeReplyText normalizes whitespace to single ASCII spaces, trims
// leading/trailing spaces, and strips invalid UTF-8 bytes, control characters,
// and bidirectional formatting characters.
func sanitizeReplyText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			continue
		}
		if unicode.IsSpace(r) || r == '\u2028' || r == '\u2029' {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		if unicode.IsControl(r) || isBidiControl(r) {
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return strings.TrimRight(b.String(), " ")
}

// isBidiControl reports whether r is a Unicode bidirectional override,
// embedding, isolate, or mark control character.
func isBidiControl(r rune) bool {
	return (r >= '\u202A' && r <= '\u202E') ||
		(r >= '\u2066' && r <= '\u2069') ||
		r == '\u200E' || r == '\u200F' || r == '\u061C'
}

// truncateRunes bounds s to at most maxRunes Unicode code points on a valid
// UTF-8 rune boundary, appending "..." when truncation occurs.
func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return strings.TrimRight(s[:i], " ") + "..."
		}
		count++
	}
	return s
}
