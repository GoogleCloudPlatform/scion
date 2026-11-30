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

package jira

import (
	"regexp"
	"strings"
)

const (
	// MaxADFDepth bounds iterative ADF tree descent to prevent pathological
	// nesting from consuming excessive stack or CPU.
	MaxADFDepth = 64
	// MaxADFNodes bounds the total number of ADF nodes visited in a single document.
	MaxADFNodes = 10000
)

// plainMentionRe matches Jira Cloud wiki-markup accountId mention tokens of the
// form "[~accountid:<id>]" where <id> is 1..128 non-whitespace, non-']' bytes.
// Legacy username mentions such as "[~alice]" do not match.
var plainMentionRe = regexp.MustCompile(`\[~accountid:([^\]\s]{1,128})\]`)

type adfFrame struct {
	node      map[string]any
	depth     int
	emitBreak bool
	emitTab   bool
}

// ExtractADF renders an Atlassian Document Format (ADF) JSON object or a
// plain-string (Jira wiki-markup) body into bounded plain text and extracts
// deduplicated mention accountIds in deterministic document order (capped at
// maxListItems).
//
// For plain-string bodies, mentions are extracted from "[~accountid:<id>]"
// tokens (id length 1..128 with no whitespace or ']'). Legacy "[~username]"
// tokens are ignored.
//
// ADF traversal is iterative and bounded by MaxADFDepth and MaxADFNodes.
// Unknown node types are tolerated: if an unknown node carries a "content"
// array its children are still walked; otherwise it is ignored.
func ExtractADF(body any, maxTextBytes int) (text string, mentions []string, truncated bool) {
	if maxTextBytes <= 0 {
		maxTextBytes = DefaultMaxTextBytes
	}
	if body == nil {
		return "", nil, false
	}

	// Plain-string (wiki-markup) body.
	if s, ok := body.(string); ok {
		cleaned := strings.TrimSpace(normalizeNewlines(s))
		mentions, mentionTrunc := extractPlainMentions(cleaned)
		out, textTrunc := truncateUTF8Bytes(cleaned, maxTextBytes)
		return out, mentions, mentionTrunc || textTrunc
	}

	root, ok := body.(map[string]any)
	if !ok || root == nil {
		return "", nil, false
	}

	var (
		buf         strings.Builder
		seenMention = make(map[string]struct{})
		stack       = []adfFrame{{node: root, depth: 0}}
		visited     = 0
		textCapped  = false
		// Allow a small slack over maxTextBytes before stopping appends so
		// leading/trailing whitespace trimming does not under-fill, while
		// still preventing unbounded buffer growth on giant documents.
		bufCap = maxTextBytes + 64
	)

	appendText := func(s string) {
		if s == "" {
			return
		}
		if textCapped {
			return
		}
		if buf.Len()+len(s) > bufCap {
			rem := bufCap - buf.Len()
			if rem > 0 {
				part, _ := truncateUTF8Bytes(s, rem)
				buf.WriteString(part)
			}
			textCapped = true
			truncated = true
			return
		}
		buf.WriteString(s)
	}

	appendNewline := func() {
		if textCapped || buf.Len() == 0 {
			return
		}
		s := buf.String()
		if !strings.HasSuffix(s, "\n") {
			appendText("\n")
		}
	}

	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if top.emitBreak {
			appendNewline()
			continue
		}
		if top.emitTab {
			if !textCapped && buf.Len() > 0 {
				s := buf.String()
				if !strings.HasSuffix(s, "\n") && !strings.HasSuffix(s, "\t") {
					appendText("\t")
				}
			}
			continue
		}

		if top.node == nil {
			continue
		}
		visited++
		if visited > MaxADFNodes {
			truncated = true
			break
		}

		nodeType, _ := top.node["type"].(string)
		attrs, _ := top.node["attrs"].(map[string]any)

		switch nodeType {
		case "text":
			if t, ok := top.node["text"].(string); ok {
				appendText(t)
			}
			continue
		case "hardBreak":
			appendText("\n")
			continue
		case "rule":
			appendNewline()
			continue
		case "mention":
			id := strings.TrimSpace(mapString(attrs, "id"))
			if id != "" {
				if cappedID, idTrunc := truncateUTF8Bytes(id, maxListElementBytes); cappedID != "" {
					if idTrunc {
						truncated = true
					}
					if _, exists := seenMention[cappedID]; !exists {
						if len(mentions) < maxListItems {
							seenMention[cappedID] = struct{}{}
							mentions = append(mentions, cappedID)
						} else {
							truncated = true
						}
					}
				}
			}
			label := mapString(attrs, "text")
			if label == "" && id != "" {
				label = "@" + id
			}
			appendText(label)
			continue
		case "emoji":
			if t := mapString(attrs, "text"); t != "" {
				appendText(t)
			} else if sn := mapString(attrs, "shortName"); sn != "" {
				appendText(sn)
			}
			continue
		case "inlineCard", "blockCard", "embedCard":
			if u := mapString(attrs, "url"); u != "" {
				appendText(u)
			}
			if nodeType != "inlineCard" {
				appendNewline()
			}
			continue
		case "status":
			if t := mapString(attrs, "text"); t != "" {
				appendText(t)
			}
			continue
		case "date":
			if ts := mapString(attrs, "timestamp"); ts != "" {
				appendText(ts)
			}
			continue
		}

		children, hasChildren := top.node["content"].([]any)
		if !hasChildren || len(children) == 0 {
			continue
		}
		if top.depth >= MaxADFDepth {
			truncated = true
			continue
		}

		if isBlockNode(nodeType) {
			stack = append(stack, adfFrame{emitBreak: true})
		} else if nodeType == "tableCell" || nodeType == "tableHeader" {
			stack = append(stack, adfFrame{emitTab: true})
		}

		for i := len(children) - 1; i >= 0; i-- {
			if child, ok := children[i].(map[string]any); ok {
				stack = append(stack, adfFrame{node: child, depth: top.depth + 1})
			}
		}
	}

	cleaned := strings.TrimSpace(normalizeNewlines(buf.String()))
	out, byteTrunc := truncateUTF8Bytes(cleaned, maxTextBytes)
	if byteTrunc {
		truncated = true
	}
	return out, mentions, truncated
}

func extractPlainMentions(s string) (mentions []string, truncated bool) {
	if !strings.Contains(s, "[~accountid:") {
		return nil, false
	}
	matches := plainMentionRe.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		id := m[1]
		if _, exists := seen[id]; exists {
			continue
		}
		if len(mentions) >= maxListItems {
			truncated = true
			break
		}
		seen[id] = struct{}{}
		mentions = append(mentions, id)
	}
	return mentions, truncated
}

func isBlockNode(nodeType string) bool {
	switch nodeType {
	case "paragraph", "heading", "blockquote", "codeBlock", "listItem", "tableRow", "panel":
		return true
	default:
		return false
	}
}

func mapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}
