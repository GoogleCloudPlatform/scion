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

// Package speech is a deterministic, I/O-free plain-speech sanitizer for the
// voice protocol. It turns text that is about to be spoken (and captioned)
// into a speakable rendition: dense technical strings such as UUIDs, raw
// timestamps, hashes, paths, URLs, opaque IDs, code, stack traces, command
// lines and JSON are never read aloud. The written card is never modified by
// this package; callers pass in copies and use only the returned strings for
// speech and captions.
//
// The package never logs and never retains input text.
package speech

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Fixed fallback phrases. They are constants so they can never contain IDs
// and never claim an outcome.
const (
	FallbackTechnical = "They sent a technical detail. The exact text is in the message."
	FallbackID        = "They sent a request ID. It's in the message."
	FallbackTime      = "They sent a time. The exact text is in the message."
	FallbackEmpty     = "They sent a message. The exact text is in the message."

	GenericSender  = "an agent"
	GenericProject = "a project"

	// DeniedGeneric is spoken for any denied reason that is not recognised.
	DeniedGeneric = "Permission was denied."

	maxLabelRunes = 64
)

type kind int

const (
	kindUUID kind = iota + 1
	kindTime
	kindURL
	kindPath
	kindHash
	kindOpaque
	kindCode
)

// Markers are private-use runes so they cannot collide with user text
// (private-use runes in input are stripped first).
const (
	markOpen  = '\uE000'
	markClose = '\uE001'
)

func marker(k kind) string { return fmt.Sprintf("%c%d%c", markOpen, int(k), markClose) }

var spoken = map[kind]string{
	kindUUID:   "the ID on the card",
	kindTime:   "the time on the card",
	kindURL:    "a link on the card",
	kindPath:   "a file path on the card",
	kindHash:   "a hash on the card",
	kindOpaque: "an ID on the card",
	kindCode:   "a technical detail",
}

var (
	reFence      = regexp.MustCompile("(?s)```.*?(?:```|$)")
	reInlineCode = regexp.MustCompile("`[^`\n]+`")
	reTraceLine  = regexp.MustCompile(`(?m)^[ \t]*(?:at\s+\S+\(.*|goroutine\s+\d+.*|Traceback.*|panic:.*|File ".*", line \d+.*|\S+\.go:\d+.*|Caused by:.*|Exception in thread.*)$`)
	reCmdLine    = regexp.MustCompile(`(?m)^[ \t]*(?:\$ .*|[\w./-]+(?:[ \t]+-{1,2}[\w-]+(?:=\S+)?)+.*|.*\S[ \t]\|[ \t]\S.*)$`)

	reUUID   = regexp.MustCompile(`(?i)\b[0-9a-f]{8}(?:-[0-9a-f]{4}){1,3}(?:-[0-9a-f]{1,12})?\b`)
	reTime   = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[Tt ]\d{2}:\d{2}(?::\d{2}(?:[.,]\d+)?)?(?:[Zz]|[+-]\d{2}(?::?\d{2})?)?`)
	reURL    = regexp.MustCompile(`(?i)\b(?:[a-z][a-z0-9+.-]*://|www\.)\S+`)
	rePath   = regexp.MustCompile(`[A-Za-z]:\\\S+|(?:~|\.{1,2})?(?:/[\w.@+=-]+){2,}/?|\b[\w.-]+(?:/[\w.@+=-]+){2,}/?`)
	reHex    = regexp.MustCompile(`\b(?:0[xX][0-9a-fA-F]{4,}|[0-9a-fA-F]{7,64})\b`)
	reOpaque = regexp.MustCompile(`\b[A-Za-z0-9]+(?:[_-][A-Za-z0-9]+)+\b|\b[A-Za-z0-9+/=]{20,}\b`)

	reMarker = regexp.MustCompile(string(markOpen) + `(\d+)` + string(markClose))
	reSpace  = regexp.MustCompile(`\s+`)
)

// Rendition is the sanitized spoken form of a reply. Caption is always
// identical to Spoken so the caption matches the audio.
type Rendition struct {
	Spoken  string
	Caption string
	// Redacted reports whether any dense content was removed or replaced.
	Redacted bool
}

// Reply renders the spoken sentence for a delayed reply. sender and project
// are sanitized as labels; body is redacted. The inputs are not modified.
func Reply(sender, project, body string) Rendition {
	text, redacted := Body(body)
	s := fmt.Sprintf("Reply from %s in project %s: %s",
		Label(sender, GenericSender), Label(project, GenericProject), text)
	return Rendition{Spoken: s, Caption: s, Redacted: redacted}
}

// ProactiveUpdate renders a short, attributed spoken notice for a proactive
// agent update. Caption is always identical to Spoken. Untrusted agent text is
// sanitized and checked against dense/sensitive redaction filters; empty,
// sensitive, or redacted sources render a generic notice and never pass
// sensitive text to TTS.
func ProactiveUpdate(sender, project, category, summary string) Rendition {
	_ = project
	_ = category
	cleanSender := Label(sender, GenericSender)
	generic := fmt.Sprintf("Quick heads-up from %s. There is a new update to review.", cleanSender)
	if strings.TrimSpace(stripPrivate(summary)) == "" {
		return Rendition{Spoken: generic, Caption: generic, Redacted: true}
	}
	text, redacted := Body(summary)
	if redacted || text == FallbackEmpty || text == FallbackTechnical || text == FallbackID || text == FallbackTime {
		return Rendition{Spoken: generic, Caption: generic, Redacted: true}
	}
	if len(text) > 0 {
		if last := text[len(text)-1]; last != '.' && last != '!' && last != '?' {
			text += "."
		}
	}
	s := fmt.Sprintf("Quick heads-up from %s. %s", cleanSender, text)
	return Rendition{Spoken: s, Caption: s, Redacted: false}
}

// ProactiveDigestOffer renders a single grouped catch-up offer prompt for
// multiple proactive updates. Caption is always identical to Spoken.
func ProactiveDigestOffer(count, projectCount int) Rendition {
	if count < 0 {
		count = 0
	}
	if projectCount < 0 {
		projectCount = 0
	}
	updateWord := "updates"
	if count == 1 {
		updateWord = "update"
	}
	var s string
	if projectCount > 0 {
		projectWord := "projects"
		if projectCount == 1 {
			projectWord = "project"
		}
		s = fmt.Sprintf("You have %d %s from %d %s. Want the highlights?", count, updateWord, projectCount, projectWord)
	} else {
		s = fmt.Sprintf("You have %d %s. Want the highlights?", count, updateWord)
	}
	return Rendition{Spoken: s, Caption: s, Redacted: false}
}

// DigestHighlightItem describes one live-authorized proactive update included
// in a spoken catch-up digest highlight readout.
type DigestHighlightItem struct {
	Sender    string
	Project   string
	Category  string // "blocker" | "completion" | "decision"
	Summary   string
	Sensitive bool
}

// ProactiveDigestHighlights renders one short attributed highlight per current
// authorized item for a grouped catch-up digest readout. Caption is always
// identical to Spoken. Sensitive or redacted items fall back to a generic
// notice, and decision items are announced as needing review on screen (never
// approved by voice).
func ProactiveDigestHighlights(items []DigestHighlightItem) Rendition {
	if len(items) == 0 {
		s := "There are no current updates to read."
		return Rendition{Spoken: s, Caption: s, Redacted: false}
	}
	parts := make([]string, 0, len(items))
	anyRedacted := false
	for _, it := range items {
		cleanSender := Label(it.Sender, GenericSender)
		cleanProject := ""
		if strings.TrimSpace(it.Project) != "" {
			cleanProject = Label(it.Project, "")
		}
		isDecision := strings.EqualFold(strings.TrimSpace(it.Category), "decision")
		prefix := cleanSender
		if cleanProject != "" {
			prefix = fmt.Sprintf("%s in %s", cleanSender, cleanProject)
		}

		if it.Sensitive || strings.TrimSpace(stripPrivate(it.Summary)) == "" {
			anyRedacted = true
			if isDecision {
				parts = append(parts, fmt.Sprintf("%s has a decision to review on screen.", prefix))
			} else {
				parts = append(parts, fmt.Sprintf("%s has a new update to review.", prefix))
			}
			continue
		}

		text, redacted := Body(it.Summary)
		if redacted || text == FallbackEmpty || text == FallbackTechnical || text == FallbackID || text == FallbackTime {
			anyRedacted = true
			if isDecision {
				parts = append(parts, fmt.Sprintf("%s has a decision to review on screen.", prefix))
			} else {
				parts = append(parts, fmt.Sprintf("%s has a new update to review.", prefix))
			}
			continue
		}
		if len(text) > 0 {
			if last := text[len(text)-1]; last != '.' && last != '!' && last != '?' {
				text += "."
			}
		}
		if isDecision {
			parts = append(parts, fmt.Sprintf("%s has a decision: %s Review decision is available on screen.", prefix, text))
		} else {
			parts = append(parts, fmt.Sprintf("%s: %s", prefix, text))
		}
	}
	s := strings.Join(parts, " ")
	return Rendition{Spoken: s, Caption: s, Redacted: anyRedacted}
}

// ProactiveDetail renders a short attributed summary of a proactive update's
// verified source message or report. Caption is always identical to Spoken.
// Empty, sensitive, or redacted detail falls back to a safe generic notice.
func ProactiveDetail(sender, detail string) Rendition {
	cleanSender := Label(sender, GenericSender)
	generic := fmt.Sprintf("From %s: there is a technical detail in the thread on screen.", cleanSender)
	if strings.TrimSpace(stripPrivate(detail)) == "" {
		return Rendition{Spoken: generic, Caption: generic, Redacted: true}
	}
	text, redacted := Body(detail)
	if text == FallbackEmpty || text == FallbackTechnical || text == FallbackID || text == FallbackTime {
		return Rendition{Spoken: generic, Caption: generic, Redacted: true}
	}
	if len(text) > 0 {
		if last := text[len(text)-1]; last != '.' && last != '!' && last != '?' {
			text += "."
		}
	}
	s := fmt.Sprintf("From %s: %s", cleanSender, text)
	return Rendition{Spoken: s, Caption: s, Redacted: redacted}
}

// ProactiveTriage renders a fixed/deterministic hands-free triage phrase with
// Caption == Spoken and private/control runes stripped.
func ProactiveTriage(text string) Rendition {
	clean := strings.TrimSpace(reSpace.ReplaceAllString(stripPrivate(text), " "))
	if clean == "" {
		clean = "Done."
	}
	return Rendition{Spoken: clean, Caption: clean, Redacted: false}
}

// Body returns the speakable form of a free-form message body and whether
// anything was redacted.
func Body(body string) (string, bool) {
	body = stripPrivate(body)
	out, kinds := redact(body)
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
	out = reMarker.ReplaceAllStringFunc(out, func(m string) string {
		var k int
		_, _ = fmt.Sscan(reMarker.FindStringSubmatch(m)[1], &k)
		return spoken[kind(k)]
	})
	return strings.TrimSpace(reSpace.ReplaceAllString(out, " ")), true
}

// Speakable reports whether text contains no dense technical content.
func Speakable(text string) bool {
	_, kinds := redact(stripPrivate(text))
	return len(kinds) == 0
}

// Label sanitizes a sender or project label. Empty labels, UUIDs and labels
// containing opaque IDs or hashes are replaced by generic (never by a raw ID).
func Label(label, generic string) string {
	l := strings.TrimSpace(reSpace.ReplaceAllString(stripPrivate(label), " "))
	if l == "" || !Speakable(l) {
		return generic
	}
	if r := []rune(l); len(r) > maxLabelRunes {
		l = strings.TrimSpace(string(r[:maxLabelRunes]))
	}
	return l
}

var deniedReasons = map[string]string{
	"voice session standing revoked or disabled":                 "Voice access is turned off.",
	"caller identity unavailable":                                "I couldn't confirm who is asking.",
	"unable to resolve target agent":                             "I couldn't find that agent.",
	"no accessible agent matched request":                        "I couldn't find an agent you can reach for that.",
	"multiple accessible agents matched; clarification required": "More than one agent matched.",
	"delegate send denied":                                       "Sending was not allowed.",
	"delegate send rate limited":                                 "Too many messages sent. Try again shortly.",
	"rate_limited":                                               "Too many messages sent. Try again shortly.",
	"unavailable":                                                "That recipient is not available.",
	"pinned destination changed; confirmation required":          "The recipient changed. Please try again.",
	"delivery unconfirmed":                                       "Delivery is unconfirmed. It may or may not have been sent.",
	"delivery status unknown; pending hub reconciliation":        "Delivery is unconfirmed. It may or may not have been sent.",
	"no durable record found for request":                        "There is no record of that request.",
}

// DeniedReason maps a denied receipt Reason to fixed plain-language wording.
// Unknown or unrecognised reasons map to DeniedGeneric; the raw reason text is
// never spoken.
func DeniedReason(reason string) string {
	if p, ok := deniedReasons[strings.ToLower(strings.TrimSpace(reason))]; ok {
		return p
	}
	return DeniedGeneric
}

func redact(s string) (string, map[kind]bool) {
	kinds := map[kind]bool{}
	sub := func(re *regexp.Regexp, k kind, keep func(string) bool) {
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			trail := ""
			if k == kindURL || k == kindPath {
				t := strings.TrimRight(m, ".,;:!?)]}\"'")
				trail, m = m[len(t):], t
			}
			if keep != nil && !keep(m) {
				return m + trail
			}
			kinds[k] = true
			return marker(k) + trail
		})
	}
	sub(reFence, kindCode, nil)
	s = replaceJSON(s, kinds)
	sub(reInlineCode, kindCode, nil)
	sub(reTraceLine, kindCode, nil)
	sub(reCmdLine, kindCode, nil)
	sub(reUUID, kindUUID, nil)
	sub(reTime, kindTime, nil)
	sub(reURL, kindURL, nil)
	sub(rePath, kindPath, func(m string) bool { return hasLetter(m) })
	sub(reHex, kindHash, func(m string) bool {
		if strings.HasPrefix(m, "0x") || strings.HasPrefix(m, "0X") {
			return true
		}
		return hasDigit(m) && strings.IndexFunc(m, unicode.IsLetter) >= 0
	})
	sub(reOpaque, kindOpaque, isOpaque)
	return s, kinds
}

func isOpaque(m string) bool {
	if !hasDigit(m) {
		return false
	}
	i := strings.LastIndexAny(m, "_-")
	if i < 0 {
		return len(m) >= 20
	}
	last := m[i+1:]
	if len(last) < 4 || !hasDigit(last) {
		return false
	}
	return len(last) >= 6 || strings.IndexFunc(last, unicode.IsLetter) >= 0
}

// replaceJSON replaces balanced {...} / [...] spans that look like JSON
// (contain a quoted key followed by a colon, or are nested structures).
func replaceJSON(s string, kinds map[kind]bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c == '{' || c == '[' {
			if end := matchBracket(s, i); end > 0 && looksJSON(s[i:end+1]) {
				b.WriteString(marker(kindCode))
				kinds[kindCode] = true
				i = end + 1
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func matchBracket(s string, start int) int {
	depth, inStr := 0, false
	for i := start; i < len(s); i++ {
		c := s[i]
		switch {
		case inStr:
			switch c {
			case '\\':
				i++
			case '"':
				inStr = false
			}
		case c == '"':
			inStr = true
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

var reJSONKey = regexp.MustCompile(`"[^"\n]*"\s*:`)

func looksJSON(s string) bool {
	return reJSONKey.MatchString(s) || strings.Contains(s, "[{") || strings.Contains(s, "{{")
}

// StripPrivate removes Unicode private-use runes and control characters
// (other than newline and tab) from s so emitted captions match verified text.
func StripPrivate(s string) string {
	return stripPrivate(s)
}

func stripPrivate(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= '\uE000' && r <= '\uF8FF') || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return -1
		}
		return r
	}, s)
}

func fallbackFor(kinds map[kind]bool) string {
	if kinds[kindCode] || kinds[kindPath] || kinds[kindURL] || kinds[kindHash] {
		return FallbackTechnical
	}
	if kinds[kindUUID] || kinds[kindOpaque] {
		return FallbackID
	}
	if kinds[kindTime] {
		return FallbackTime
	}
	return FallbackTechnical
}

func countWords(s string) int {
	n := 0
	for _, f := range strings.Fields(s) {
		if strings.IndexFunc(f, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0 {
			n++
		}
	}
	return n
}

func hasDigit(s string) bool  { return strings.IndexFunc(s, unicode.IsDigit) >= 0 }
func hasLetter(s string) bool { return strings.IndexFunc(s, unicode.IsLetter) >= 0 }
