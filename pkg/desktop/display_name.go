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

package desktop

import (
	"regexp"
	"strings"
	"unicode"
)

// maxTabDisplayNameRunes bounds a sanitized display name.
const maxTabDisplayNameRunes = 64

// Neutral display labels used whenever a principal has no safe human-readable
// name (blank, identifier-shaped, or private contact data).
const (
	NeutralHumanDisplayName = "Participant"
	NeutralAgentDisplayName = "Agent"
)

var (
	emailShapedTokenRE = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
	uuidShapedTokenRE  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// NeutralDisplayName returns the neutral label for principalKind.
func NeutralDisplayName(principalKind string) string {
	if principalKind == "agent" {
		return NeutralAgentDisplayName
	}
	return NeutralHumanDisplayName
}

// looksLikePrivateIdentifier reports whether any whitespace-separated token of
// name is email-shaped or UUID-shaped. IdP display names sometimes carry the
// account email or an opaque subject identifier; neither may reach a roster,
// operator summary, control request, tab label or recipient picker.
func looksLikePrivateIdentifier(name string) bool {
	for _, tok := range strings.Fields(name) {
		if emailShapedTokenRE.MatchString(tok) || uuidShapedTokenRE.MatchString(tok) {
			return true
		}
	}
	return false
}

// SanitizeDisplayName strips control and Unicode format/BiDi characters,
// collapses whitespace, bounds length to 64 runes, and falls back to a neutral
// label ("Participant" or "Agent") when the result is blank or when any token
// is email-shaped or UUID-shaped. It is the single sanitizer for every
// user-visible desktop name surface (roster, active operator, control
// requests, recipient picker and tab labels).
func SanitizeDisplayName(raw, principalKind string) string {
	var b strings.Builder
	b.Grow(len(raw))
	lastSpace := true
	runeCount := 0
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace && runeCount < maxTabDisplayNameRunes {
				b.WriteByte(' ')
				runeCount++
				lastSpace = true
			}
			continue
		}
		if runeCount >= maxTabDisplayNameRunes {
			break
		}
		b.WriteRune(r)
		runeCount++
		lastSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" || looksLikePrivateIdentifier(cleaned) {
		return NeutralDisplayName(principalKind)
	}
	return cleaned
}
