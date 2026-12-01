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

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReactionEmojiAllowlist(t *testing.T) {
	all := AllowedReactionEmojis()
	if len(all) != 12 {
		t.Fatalf("expected 12 curated reaction emojis, got %d", len(all))
	}

	seenGlyph := make(map[string]bool, len(all))
	seenName := make(map[string]bool, len(all))
	for _, e := range all {
		if e.Glyph == "" || e.Name == "" {
			t.Fatalf("empty glyph or name in allowlist: %+v", e)
		}
		if seenGlyph[e.Glyph] {
			t.Fatalf("duplicate glyph %q", e.Glyph)
		}
		if seenName[e.Name] {
			t.Fatalf("duplicate name %q", e.Name)
		}
		seenGlyph[e.Glyph] = true
		seenName[e.Name] = true

		// Glyph lookup returns canonical glyph and name.
		g, n, ok := NormalizeReactionEmoji(e.Glyph)
		if !ok || g != e.Glyph || n != e.Name {
			t.Fatalf("NormalizeReactionEmoji(%q) = (%q, %q, %v), want (%q, %q, true)", e.Glyph, g, n, ok, e.Glyph, e.Name)
		}
		// Shortcode lookup (case-insensitive) returns canonical glyph and name.
		g, n, ok = NormalizeReactionEmoji(e.Name)
		if !ok || g != e.Glyph || n != e.Name {
			t.Fatalf("NormalizeReactionEmoji(%q) = (%q, %q, %v), want (%q, %q, true)", e.Name, g, n, ok, e.Glyph, e.Name)
		}
		g, n, ok = NormalizeReactionEmoji(strings.ToUpper(e.Name))
		if !ok || g != e.Glyph || n != e.Name {
			t.Fatalf("NormalizeReactionEmoji(%q) = (%q, %q, %v), want (%q, %q, true)", strings.ToUpper(e.Name), g, n, ok, e.Glyph, e.Name)
		}
		if got := ReactionEmojiName(e.Glyph); got != e.Name {
			t.Fatalf("ReactionEmojiName(%q) = %q, want %q", e.Glyph, got, e.Name)
		}
	}

	// Returned slice is a defensive copy.
	all[0].Name = "mutated"
	if AllowedReactionEmojis()[0].Name == "mutated" {
		t.Fatal("AllowedReactionEmojis returned aliased slice")
	}

	// Reject non-allowlisted glyphs, colon-wrapped shortcodes, unqualified heart, and empty strings.
	for _, bad := range []string{"", "🔥", "😀", ":+1:", ":heart:", "\u2764", "thumbsup", "invalid"} {
		if g, n, ok := NormalizeReactionEmoji(bad); ok {
			t.Errorf("NormalizeReactionEmoji(%q) unexpectedly succeeded: (%q, %q)", bad, g, n)
		}
	}
	if got := ReactionEmojiName("🔥"); got != "" {
		t.Errorf("ReactionEmojiName(unknown) = %q, want empty", got)
	}
}

func TestReactionEmojiAllowlist_MatchesFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "reaction_emoji.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture struct {
		Emojis []struct {
			Glyph string `json:"glyph"`
			Name  string `json:"name"`
		} `json:"emojis"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	got := AllowedReactionEmojis()
	if len(got) != len(fixture.Emojis) {
		t.Fatalf("allowlist length = %d, fixture length = %d", len(got), len(fixture.Emojis))
	}
	for i, want := range fixture.Emojis {
		if got[i].Glyph != want.Glyph || got[i].Name != want.Name {
			t.Errorf("entry %d: got {%q, %q}, fixture wants {%q, %q}", i, got[i].Glyph, got[i].Name, want.Glyph, want.Name)
		}
	}
}
