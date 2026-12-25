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

package ground

import (
	"strings"
	"unicode/utf8"
)

// HasSendShape reports whether text, as verified evidence, reads as an active
// send request: valid UTF-8, not withdrawn, and containing an outer send-intent
// construction in its unquoted, non-reported-speech part. It is a pure shape
// check used only for content-free diagnostics; it never authorizes a send and
// the text never leaves the caller.
func HasSendShape(text string) bool {
	if !utf8.ValidString(text) || len(text) > MaxEvidenceBytes {
		return false
	}
	raw := strings.TrimSpace(text)
	if raw == "" || IsWithdrawal(raw) {
		return false
	}
	// A terminal "?" is re-decided without the mark by Decide; mirror that so a
	// rising-tone send request still reads as send-shaped.
	raw = strings.TrimRight(strings.TrimSuffix(raw, "?"), " \t\r\n")
	unquoted, _ := splitQuotedSpans(raw)
	active, _ := splitReportedSpeech(unquoted)
	_, ok := parseSendIntent(active)
	return ok
}
