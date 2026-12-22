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

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SanitizeQuoted prepares another party's words for use as data: control and
// format characters become spaces, runs of whitespace collapse, and the text
// is truncated at a rune boundary to at most max bytes.
func SanitizeQuoted(s string, max int) (string, bool) {
	var b strings.Builder
	lastSpace := false
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.IsSpace(r) || r == utf8.RuneError {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			lastSpace = true
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if max <= 0 || len(out) <= max {
		return out, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return strings.TrimSpace(out[:cut]), true
}

// ModelPayload renders the facts as the JSON-compatible tool response given to
// the model. Quoted text is a plain string field flagged as data; Hub ids,
// message ids, and recorded times never appear (a recorded time would invite
// the model to speak an instant the guard cannot verify). Facts are dropped,
// oldest first, until the payload fits MaxFactsBytes.
func (f Facts) ModelPayload() map[string]any {
	facts := f.Facts
	for {
		payload := f.modelPayload(facts)
		raw, err := json.Marshal(payload)
		if err != nil || len(raw) <= MaxFactsBytes || len(facts) == 0 {
			return payload
		}
		facts = facts[:len(facts)-1]
	}
}

// Bound drops the oldest facts until the model payload fits MaxFactsBytes, so
// a source is never cited that the model did not see.
func (f *Facts) Bound() {
	for len(f.Facts) > 0 {
		raw, err := json.Marshal(f.modelPayload(f.Facts))
		if err == nil && len(raw) <= MaxFactsBytes {
			return
		}
		f.Facts = f.Facts[:len(f.Facts)-1]
	}
}

func (f Facts) modelPayload(facts []Fact) map[string]any {
	items := make([]map[string]any, 0, len(facts))
	for _, x := range facts {
		item := map[string]any{
			"ref":           x.Ref,
			"kind":          string(x.Kind),
			"speaker":       x.Speaker,
			"quoted_text":   x.QuotedText,
			"data":          true,
			"heard":         string(x.Heard),
			"verified_link": x.Verified,
		}
		if x.Project != "" {
			item["project"] = x.Project
		}
		if x.Truncated {
			item["truncated"] = true
		}
		if len(x.Mentions) > 0 {
			item["mentions"] = x.Mentions
		}
		items = append(items, item)
	}
	out := map[string]any{
		"status":       string(f.Status),
		"newest_first": true,
		"facts":        items,
	}
	if len(f.Candidates) > 0 {
		labels := make([]string, 0, len(f.Candidates))
		for _, c := range f.Candidates {
			labels = append(labels, c.Label())
		}
		out["candidates"] = labels
	}
	if len(f.Notes) > 0 {
		out["notes"] = f.Notes
	}
	return out
}
