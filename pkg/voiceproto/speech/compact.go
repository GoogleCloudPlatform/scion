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

package speech

import (
	"regexp"
	"strings"
	"unicode"
)

// TechnicalDetailsDisclosure is appended at most once to a compact spoken
// rendition when technical strings (UUIDs, hashes, raw timestamps, URLs,
// file paths, code blocks, JSON, or opaque IDs) were omitted.
const TechnicalDetailsDisclosure = "Technical details are in the written reply."

var (
	reSpeakableSlug   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{1,32}$`)
	reParenSpan       = regexp.MustCompile(`\([^()]*\)`)
	reSpaceBeforePunc = regexp.MustCompile(`\s+([,.;:!?])`)
	reMultiComma      = regexp.MustCompile(`,(?:\s*,)+`)
	reLeadingComma    = regexp.MustCompile(`([:(\-])\s*,`)
	reDanglingAnd     = regexp.MustCompile(`(?i),?\s+\b(?:and|or)\b\s*([.;:!?])`)
	reEmptyParens     = regexp.MustCompile(`\(\s*[,;:]*\s*\)`)
	reMultiDot        = regexp.MustCompile(`\.{2,}`)
)

var parenMetaWords = map[string]bool{
	"id":     true,
	"ids":    true,
	"uuid":   true,
	"commit": true,
	"sha":    true,
	"hash":   true,
	"ref":    true,
	"url":    true,
	"link":   true,
	"path":   true,
	"file":   true,
	"log":    true,
	"time":   true,
	"ts":     true,
	"at":     true,
	"on":     true,
	"from":   true,
	"run":    true,
	"and":    true,
	"or":     true,
	"see":    true,
}

// CompactBody returns a non-repetitive speakable rendition of body and reports
// whether any technical details were omitted.
//
// Unlike Body, CompactBody:
//  1. Unwraps backtick-quoted speakable names (e.g. `garden-planner` ->
//     "garden planner") rather than redacting them as "a technical detail".
//  2. Removes actual technical tokens (UUIDs, hashes, ISO timestamps, URLs,
//     file paths, code, JSON, opaque IDs) without repeating placeholder phrases.
//  3. Appends TechnicalDetailsDisclosure at most once when technical strings
//     were omitted and meaningful prose remains.
//
// When no meaningful prose remains, it falls back to the same fixed Fallback*
// constants as Body. Caller input is never mutated.
func CompactBody(body string) (string, bool) {
	cleaned := stripPrivate(body)
	unwrapped := unwrapSpeakableInlineNames(cleaned)

	out, kinds := redact(unwrapped)
	if len(kinds) == 0 {
		t := strings.TrimSpace(reSpace.ReplaceAllString(out, " "))
		if t == "" {
			return FallbackEmpty, false
		}
		return t, false
	}

	prose := strings.TrimSpace(reMarker.ReplaceAllString(out, " "))
	words := countWords(prose)
	if words == 0 || (kinds[kindCode] && words < 4) {
		return fallbackFor(kinds), true
	}

	// Remove parentheticals that contain only redacted technical markers and
	// short technical introducer words (e.g. "(commit <M>)" or "(<M>, id <M>)").
	out = reParenSpan.ReplaceAllStringFunc(out, func(span string) string {
		if !reMarker.MatchString(span) {
			return span
		}
		inner := strings.TrimSpace(span[1 : len(span)-1])
		withoutMarkers := reMarker.ReplaceAllString(inner, " ")
		if isTechnicalMetaOnly(withoutMarkers) {
			return ""
		}
		return span
	})

	// Remove remaining markers cleanly without repeating placeholders.
	out = reMarker.ReplaceAllString(out, " ")
	out = cleanPunctuation(out)

	if countWords(out) == 0 {
		return fallbackFor(kinds), true
	}

	if !strings.Contains(out, TechnicalDetailsDisclosure) {
		out = ensureSentenceEnd(out) + " " + TechnicalDetailsDisclosure
	}
	return out, true
}

// unwrapSpeakableInlineNames converts backtick-wrapped speakable names such as
// `garden-planner` or `voice_mode_designer` into natural spoken words while
// leaving code snippets, flags, paths, URLs, hex hashes, UUIDs, and opaque IDs
// in backticks so redact() removes them.
func unwrapSpeakableInlineNames(s string) string {
	return reInlineCode.ReplaceAllStringFunc(s, func(m string) string {
		if len(m) < 3 {
			return m
		}
		inner := m[1 : len(m)-1]
		spokenName, ok := speakableBacktickName(inner)
		if !ok {
			return m
		}
		return spokenName
	})
}

func speakableBacktickName(inner string) (string, bool) {
	if !reSpeakableSlug.MatchString(inner) {
		return "", false
	}
	last := inner[len(inner)-1]
	if last == '-' || last == '_' {
		return "", false
	}
	if reUUID.MatchString(inner) || isOpaque(inner) {
		return "", false
	}
	// Reject hex-like hashes (e.g. a8b4c9d, 0xdeadbeef).
	if reHex.MatchString(inner) && (strings.HasPrefix(inner, "0x") || strings.HasPrefix(inner, "0X") || (hasDigit(inner) && hasLetter(inner))) {
		return "", false
	}
	// Convert hyphens and underscores to spaces for natural speech.
	words := strings.FieldsFunc(inner, func(r rune) bool {
		return r == '-' || r == '_'
	})
	if len(words) == 0 {
		return "", false
	}
	// Every segment should be a short readable token, not a long opaque chunk.
	for _, w := range words {
		if len(w) > 20 {
			return "", false
		}
	}
	candidate := strings.Join(words, " ")
	if !Speakable(candidate) {
		return "", false
	}
	return candidate, true
}

func isTechnicalMetaOnly(s string) bool {
	tokens := strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, tok := range tokens {
		if !parenMetaWords[strings.ToLower(tok)] {
			return false
		}
	}
	return true
}

func cleanPunctuation(s string) string {
	s = reEmptyParens.ReplaceAllString(s, "")
	s = reSpace.ReplaceAllString(s, " ")
	s = reSpaceBeforePunc.ReplaceAllString(s, "$1")
	s = reMultiComma.ReplaceAllString(s, ",")
	s = reLeadingComma.ReplaceAllString(s, "$1 ")
	s = reDanglingAnd.ReplaceAllString(s, "$1")
	s = reMultiDot.ReplaceAllString(s, ".")
	s = reSpaceBeforePunc.ReplaceAllString(s, "$1")
	s = reSpace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, ",;:")
	return strings.TrimSpace(s)
}

func ensureSentenceEnd(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	last := s[len(s)-1]
	if last == '.' || last == '!' || last == '?' {
		return s
	}
	s = strings.TrimRight(s, ",;:")
	return s + "."
}
