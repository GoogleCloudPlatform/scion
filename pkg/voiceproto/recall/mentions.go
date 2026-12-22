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
	type span struct {
		start, end int
	}
	var found []span
	collect := func(locs [][]int) {
		for _, l := range locs {
			found = append(found, span{l[0], l[1]})
		}
	}
	collect(prepClockRE.FindAllStringIndex(body, -1))
	collect(bareClockRE.FindAllStringIndex(body, -1))
	collect(dayRE.FindAllStringIndex(body, -1))
	collect(durationRE.FindAllStringIndex(body, -1))

	// Order by start, dropping spans contained in an earlier, longer one.
	for i := 1; i < len(found); i++ {
		for j := i; j > 0 && (found[j].start < found[j-1].start ||
			(found[j].start == found[j-1].start && found[j].end > found[j-1].end)); j-- {
			found[j], found[j-1] = found[j-1], found[j]
		}
	}
	var out []string
	seen := map[string]bool{}
	lastEnd := -1
	for _, s := range found {
		if s.start < lastEnd {
			continue
		}
		text := strings.TrimSpace(body[s.start:s.end])
		key := strings.ToLower(text)
		lastEnd = s.end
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
