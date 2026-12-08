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

package tmuxdeliver

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Generic readiness diagnostic reason codes produced by waitReadyInContainer
// (design §4.2, ptone/scion#11376).
const (
	ReadyReasonNoSession           = "no_session"
	ReadyReasonSessionUnknownStart = "session_unknown_start"
	ReadyReasonMarkerMissing       = "ready_marker_missing"
	ReadyReasonSettling            = "settling"
	ReadyReasonPaneCaptureFailed   = "pane_capture_failed"
	ReadyReasonPaneUnmatched       = "pane_unmatched"
	ReadyReasonPanePatternInvalid  = "pane_pattern_invalid"
)

// Bounds for ReadyDiag fields (design §4.2).
const (
	MaxReadyReasonBytes = 48
	MaxReadyDetailBytes = 240
	readyDetailMaxLines = 6
	readyDetailJoinSep  = " ⏎ "
	readyDetailBlank    = "∅"
)

// ReadyDiag is the structured "why" of a failed readiness wait, produced in
// the container and carried over the wire to the hub (design §4.2).
type ReadyDiag struct {
	Reason  string `json:"reason"`
	Detail  string `json:"detail,omitempty"`
	Cleared bool   `json:"cleared,omitempty"`
}

// FormatReadyDetail renders a bounded, sanitized tail snippet from a captured
// tmux pane for ReadyDiag.Detail (design §4.2):
//   - Normalize CRLF to LF and split into lines.
//   - Strip invalid UTF-8, control (Cc), format/bidi (Cf), and line/paragraph
//     separator (Zl, Zp) runes from each line, then right-trim whitespace.
//   - Trim trailing blank lines at the end of the pane.
//   - Keep at most the last 6 lines, rendering internal blank lines as "∅".
//   - Join lines with " ⏎ " and cap at 240 bytes on a UTF-8 rune boundary.
func FormatReadyDetail(captured string) string {
	if captured == "" {
		return ""
	}
	normalized := strings.ReplaceAll(captured, "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")

	lines := make([]string, len(rawLines))
	for i, line := range rawLines {
		cleaned := stripControlAndBidi(line)
		lines[i] = strings.TrimRightFunc(cleaned, unicode.IsSpace)
	}

	// Trim trailing blank lines at the very end of the pane.
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > readyDetailMaxLines {
		lines = lines[len(lines)-readyDetailMaxLines:]
	}
	for i, line := range lines {
		if line == "" {
			lines[i] = readyDetailBlank
		}
	}
	joined := strings.Join(lines, readyDetailJoinSep)
	return truncateUTF8Bytes(joined, MaxReadyDetailBytes)
}

func stripControlAndBidi(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return s[:n]
}
