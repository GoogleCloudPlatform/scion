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

package hub

import (
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// translateMentionsOutbound translates unambiguous human-readable
// @firstname-lastname mentions into @email format for agent consumption. This
// is called when a human sends a message that is routed to an agent, so the
// agent sees canonical email identifiers instead of display-name slugs.
// Ambiguous slugs (shared by multiple humans or colliding with an agent slug)
// are left verbatim so they are never bound to the wrong person.
func translateMentionsOutbound(content string, members []chatMemberEntry) string {
	return translateMentionsOutboundWithAgents(content, members, nil)
}

// translateMentionsOutboundWithAgents is translateMentionsOutbound with
// explicit project agent slugs in scope so human slugs colliding with an agent
// slug are treated as ambiguous and left verbatim.
func translateMentionsOutboundWithAgents(content string, members []chatMemberEntry, agentSlugs []string) string {
	if !strings.Contains(content, "@") {
		return content
	}
	index := buildHumanHandleIndex(members, agentSlugs)
	for _, m := range members {
		if m.Kind != "user" || m.Email == "" || m.DisplayName == "" {
			continue
		}
		slug := humanDisplaySlug(m.DisplayName)
		if slug == "" {
			continue
		}
		target, ok := index[slug]
		if !ok || target.ambiguous {
			continue
		}
		content = replaceMention(content, slug, m.Email)
	}
	return content
}

// translateMentionsInbound translates @email mentions into human-readable
// @firstname-lastname format for known project human members when the target
// display slug is both unambiguous and mentionable, skipping inline code spans,
// fenced code blocks, and '>' blockquote lines so only prose mentions are
// rewritten for human-facing display. Ambiguous or non-mentionable slugs keep
// @email so the stored text stays resolvable.
func translateMentionsInbound(content string, members []chatMemberEntry) string {
	return translateMentionsInboundWithOptions(content, members, messages.MentionOptions{})
}

// translateMentionsInboundWithOptions is translateMentionsInbound with
// configurable mention options (such as CodeSpanMentions).
func translateMentionsInboundWithOptions(content string, members []chatMemberEntry, opts messages.MentionOptions) string {
	return translateMentionsInboundWithAgents(content, members, nil, opts)
}

// translateMentionsInboundWithAgents is translateMentionsInboundWithOptions
// with explicit project agent slugs in scope so a human whose slug collides
// with an agent slug keeps @email rather than rewriting to the agent's handle.
func translateMentionsInboundWithAgents(content string, members []chatMemberEntry, agentSlugs []string, opts messages.MentionOptions) string {
	if !strings.Contains(content, "@") {
		return content
	}
	index := buildHumanHandleIndex(members, agentSlugs)
	for _, m := range members {
		if m.Kind != "user" || m.Email == "" || m.DisplayName == "" {
			continue
		}
		slug := humanDisplaySlug(m.DisplayName)
		if slug == "" || !messages.IsMentionableHandle(slug) {
			continue
		}
		target, ok := index[slug]
		if !ok || target.ambiguous {
			continue
		}
		content = messages.ReplaceProseMentionWithOptions(content, m.Email, slug, opts)
	}
	return content
}

// isWordChar returns true for characters that are part of a word: letters,
// digits, underscore, and hyphen. Everything else (whitespace, punctuation,
// etc.) is considered a valid mention boundary.
func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '_' || b == '-'
}

// replaceMention replaces @oldName with @newName at word boundaries in content.
// The match is case-insensitive. A word boundary before the @ is any
// non-word character (whitespace, punctuation, etc.) or start-of-string.
// A word boundary after the mention is end-of-string, whitespace, or common
// punctuation. Hyphens and @ are NOT treated as word boundaries after the
// mention, preventing partial matches like @john-smith matching inside
// @john-smith-jones, and @user matching inside @user@example.com.
func replaceMention(content, oldName, newName string) string {
	if !strings.Contains(strings.ToLower(content), strings.ToLower("@"+oldName)) {
		return content
	}

	target := "@" + strings.ToLower(oldName)
	replacement := "@" + newName
	lower := strings.ToLower(content)

	var result strings.Builder
	result.Grow(len(content))
	pos := 0

	for {
		idx := strings.Index(lower[pos:], target)
		if idx < 0 {
			result.WriteString(content[pos:])
			break
		}
		absIdx := pos + idx
		end := absIdx + len(target)

		// Check word boundary before the mention: must be at start of
		// string or preceded by a non-word character (whitespace,
		// punctuation, etc.). This allows mentions like (@user) and
		// "@user" to be translated.
		boundaryBefore := absIdx == 0 || !isWordChar(content[absIdx-1])

		// Check word boundary after the mention: must be at end of string
		// or followed by whitespace / common punctuation. Hyphens and @
		// are intentionally excluded so @john-smith does not match inside
		// @john-smith-jones and @user does not match inside @user@example.com.
		boundaryAfter := end >= len(content)
		if !boundaryAfter {
			next := content[end]
			boundaryAfter = next == ' ' || next == '\n' || next == '\t' || next == '\r' ||
				next == ',' || next == '.' || next == '!' || next == '?' ||
				next == ')' || next == '(' || next == ':' || next == ';' ||
				next == '"' || next == '\'' || next == ']' || next == '['
		}

		if boundaryBefore && boundaryAfter {
			result.WriteString(content[pos:absIdx])
			result.WriteString(replacement)
		} else {
			result.WriteString(content[pos:end])
		}
		pos = end
	}

	return result.String()
}
