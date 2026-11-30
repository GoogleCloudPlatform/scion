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
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractADF(t *testing.T) {
	t.Run("nil and empty", func(t *testing.T) {
		text, mentions, trunc := ExtractADF(nil, DefaultMaxTextBytes)
		assert.Empty(t, text)
		assert.Empty(t, mentions)
		assert.False(t, trunc)
	})

	t.Run("plain string v2 body without mentions", func(t *testing.T) {
		text, mentions, trunc := ExtractADF("Hello\r\nworld\rfrom v2", DefaultMaxTextBytes)
		assert.Equal(t, "Hello\nworld\nfrom v2", text)
		assert.Empty(t, mentions)
		assert.False(t, trunc)
	})

	t.Run("plain string body extracts deduplicated accountid mentions and ignores legacy usernames", func(t *testing.T) {
		body := "Hi [~accountid:712020:asa-1] and [~accountid:5b10ac8d], cc [~accountid:712020:asa-1] again!"
		text, mentions, trunc := ExtractADF(body, DefaultMaxTextBytes)
		assert.Equal(t, body, text)
		assert.Equal(t, []string{"712020:asa-1", "5b10ac8d"}, mentions)
		assert.False(t, trunc)

		// Legacy [~username] syntax yields no mentions.
		_, legacyMentions, legacyTrunc := ExtractADF("Hello [~alice] and [~bob.smith]", DefaultMaxTextBytes)
		assert.Empty(t, legacyMentions)
		assert.False(t, legacyTrunc)

		// Overlong (>128 bytes) or whitespace-containing accountid tokens are ignored.
		badToken := "[~accountid:" + strings.Repeat("x", 129) + "] [~accountid:has space]"
		_, badMentions, _ := ExtractADF(badToken, DefaultMaxTextBytes)
		assert.Empty(t, badMentions)
	})

	t.Run("rich ADF with mentions, dedup, hardBreak, emoji, inlineCard, unknown nodes", func(t *testing.T) {
		doc := map[string]any{
			"version": 1,
			"type":    "doc",
			"content": []any{
				map[string]any{
					"type": "paragraph",
					"content": []any{
						map[string]any{"type": "text", "text": "Hi "},
						map[string]any{
							"type":  "mention",
							"attrs": map[string]any{"id": "acct-asa-1", "text": "@Scion Bot"},
						},
						map[string]any{"type": "text", "text": " and "},
						map[string]any{
							"type":  "mention",
							"attrs": map[string]any{"id": "acct-alice", "text": "@Alice"},
						},
						map[string]any{"type": "hardBreak"},
						map[string]any{"type": "text", "text": "Ping again "},
						map[string]any{
							"type":  "mention",
							"attrs": map[string]any{"id": "acct-asa-1", "text": "@Scion Bot"},
						},
						map[string]any{"type": "text", "text": " "},
						map[string]any{
							"type":  "emoji",
							"attrs": map[string]any{"shortName": ":rocket:", "text": "🚀"},
						},
					},
				},
				map[string]any{
					"type": "futureUnknownContainer",
					"content": []any{
						map[string]any{
							"type": "paragraph",
							"content": []any{
								map[string]any{"type": "text", "text": "See "},
								map[string]any{
									"type":  "inlineCard",
									"attrs": map[string]any{"url": "https://acme.atlassian.net/browse/ENG-2"},
								},
								map[string]any{"type": "futureUnknownLeaf", "attrs": map[string]any{"foo": "bar"}},
								map[string]any{"type": "text", "text": " cc "},
								map[string]any{
									"type":  "mention",
									"attrs": map[string]any{"id": "acct-bob"},
								},
							},
						},
					},
				},
			},
		}

		text, mentions, trunc := ExtractADF(doc, DefaultMaxTextBytes)
		assert.False(t, trunc)
		assert.Equal(t, []string{"acct-asa-1", "acct-alice", "acct-bob"}, mentions)
		assert.Equal(t, "Hi @Scion Bot and @Alice\nPing again @Scion Bot 🚀\nSee https://acme.atlassian.net/browse/ENG-2 cc @acct-bob", text)
	})

	t.Run("depth bound prevents stack overflow on deeply nested ADF", func(t *testing.T) {
		node := map[string]any{
			"type": "paragraph",
			"content": []any{
				map[string]any{"type": "text", "text": "too deep"},
			},
		}
		for i := 0; i < MaxADFDepth+40; i++ {
			node = map[string]any{
				"type":    "blockquote",
				"content": []any{node},
			}
		}
		text, _, trunc := ExtractADF(node, DefaultMaxTextBytes)
		assert.True(t, trunc)
		assert.Empty(t, text)
	})

	t.Run("node count bound terminates safely on huge document", func(t *testing.T) {
		children := make([]any, MaxADFNodes+200)
		for i := range children {
			children[i] = map[string]any{"type": "text", "text": "x"}
		}
		doc := map[string]any{
			"type":    "doc",
			"content": []any{map[string]any{"type": "paragraph", "content": children}},
		}
		text, _, trunc := ExtractADF(doc, DefaultMaxTextBytes)
		assert.True(t, trunc)
		assert.LessOrEqual(t, len(text), DefaultMaxTextBytes)
	})

	t.Run("UTF-8 safe truncation at 16 KiB bound", func(t *testing.T) {
		// 3-byte UTF-8 rune repeated well past 16 KiB.
		big := strings.Repeat("日", 7000) // 21,000 bytes
		doc := map[string]any{
			"type": "doc",
			"content": []any{
				map[string]any{
					"type": "paragraph",
					"content": []any{
						map[string]any{"type": "text", "text": big},
					},
				},
			},
		}
		text, _, trunc := ExtractADF(doc, DefaultMaxTextBytes)
		assert.True(t, trunc)
		require.LessOrEqual(t, len(text), DefaultMaxTextBytes)
		assert.True(t, utf8.ValidString(text), "truncated ADF text must remain valid UTF-8")
		assert.Equal(t, 0, len(text)%3, "3-byte runes must not be split")
	})
}
