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

package recall

import "strings"

// MaxMentions bounds the spans extracted from one body.
const MaxMentions = 8

// MaxMentionBytes bounds one span.
const MaxMentionBytes = 80

// ExtractMentions returns verbatim time-like spans written in body, in order
// of appearance and without duplicates. A span is what the writer said ("by
// three", "tomorrow morning", "in an hour"); it is never resolved to an
// instant, so no time zone or day is guessed.
func ExtractMentions(body string) []string {
	// timeSpans is the one recognizer the grounding guard also uses. Spans it
	// cannot parse are kept: they are exactly the phrases a reader must see
	// verbatim.
	spans := timeSpans(body)

	var out []string
	seen := map[string]bool{}
	for _, s := range spans {
		text := strings.TrimSpace(body[s.start:s.end])
		key := strings.ToLower(text)
		if text == "" || len(text) > MaxMentionBytes || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, text)
		if len(out) == MaxMentions {
			break
		}
	}
	return out
}
