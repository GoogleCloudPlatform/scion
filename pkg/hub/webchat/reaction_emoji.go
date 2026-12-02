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

package webchat

import "strings"

// ReactionEmoji describes one curated emoji in the native chat reaction
// allowlist (ptone/scion#1039, design §3.2).
type ReactionEmoji struct {
	// Glyph is the canonical, fully qualified Unicode glyph stored in the
	// database and returned in API responses.
	Glyph string
	// Name is the shortcode accepted as an API alias (e.g. "+1", "eyes").
	Name string
}

// allowedReactionEmojis is the curated v1 allowlist of 12 emoji (design §3.2).
// Glyphs are fully qualified (including U+FE0F where applicable).
var allowedReactionEmojis = []ReactionEmoji{
	{Glyph: "\U0001F44D", Name: "+1"},           // 👍
	{Glyph: "\U0001F44E", Name: "-1"},           // 👎
	{Glyph: "\u2764\uFE0F", Name: "heart"},      // ❤️
	{Glyph: "\U0001F389", Name: "tada"},         // 🎉
	{Glyph: "\U0001F604", Name: "smile"},        // 😄
	{Glyph: "\U0001F615", Name: "confused"},     // 😕
	{Glyph: "\U0001F440", Name: "eyes"},         // 👀
	{Glyph: "\u2705", Name: "white_check_mark"}, // ✅
	{Glyph: "\u274C", Name: "x"},                // ❌
	{Glyph: "\U0001F680", Name: "rocket"},       // 🚀
	{Glyph: "\U0001F64F", Name: "pray"},         // 🙏
	{Glyph: "\U0001F6D1", Name: "stop_sign"},    // 🛑
}

var (
	reactionEmojiByGlyph map[string]ReactionEmoji
	reactionEmojiByName  map[string]ReactionEmoji
)

func init() {
	reactionEmojiByGlyph = make(map[string]ReactionEmoji, len(allowedReactionEmojis))
	reactionEmojiByName = make(map[string]ReactionEmoji, len(allowedReactionEmojis))
	for _, e := range allowedReactionEmojis {
		reactionEmojiByGlyph[e.Glyph] = e
		reactionEmojiByName[e.Name] = e
	}
}

// AllowedReactionEmojis returns a copy of the curated emoji allowlist in its
// canonical display order.
func AllowedReactionEmojis() []ReactionEmoji {
	out := make([]ReactionEmoji, len(allowedReactionEmojis))
	copy(out, allowedReactionEmojis)
	return out
}

// NormalizeReactionEmoji validates a caller-supplied emoji token (either the
// canonical glyph or its shortcode name) and returns the canonical glyph and
// shortcode name. Surrounding colons on shortcodes (e.g. ":+1:") are not
// accepted; only the canonical glyph or bare shortcode matches.
func NormalizeReactionEmoji(input string) (glyph, name string, ok bool) {
	if input == "" {
		return "", "", false
	}
	if e, found := reactionEmojiByGlyph[input]; found {
		return e.Glyph, e.Name, true
	}
	if e, found := reactionEmojiByName[strings.ToLower(input)]; found {
		return e.Glyph, e.Name, true
	}
	return "", "", false
}

// ReactionEmojiName returns the shortcode name for a stored canonical glyph,
// or "" if the glyph is no longer in the allowlist.
func ReactionEmojiName(glyph string) string {
	if e, found := reactionEmojiByGlyph[glyph]; found {
		return e.Name
	}
	return ""
}
