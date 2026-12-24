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
	var proj *ProjectSummary
	if f.Projects != nil {
		cp := *f.Projects
		cp.Names = append([]string(nil), f.Projects.Names...)
		proj = &cp
	}
	for {
		payload := f.modelPayload(facts, proj)
		raw, err := json.Marshal(payload)
		if err != nil || len(raw) <= MaxFactsBytes {
			return payload
		}
		if len(facts) > 0 {
			facts = facts[:len(facts)-1]
			continue
		}
		if proj != nil && len(proj.Names) > 0 {
			proj.Names = proj.Names[:len(proj.Names)-1]
			proj.Truncated = proj.TotalCount > len(proj.Names)
			continue
		}
		return payload
	}
}

// Bound drops the oldest facts (and then tail project names, without altering
// TotalCount) until the model payload fits MaxFactsBytes, so a source is never
// cited that the model did not see.
func (f *Facts) Bound() {
	for {
		raw, err := json.Marshal(f.modelPayload(f.Facts, f.Projects))
		if err == nil && len(raw) <= MaxFactsBytes {
			return
		}
		if len(f.Facts) > 0 {
			f.Facts = f.Facts[:len(f.Facts)-1]
			continue
		}
		if f.Projects != nil && len(f.Projects.Names) > 0 {
			f.Projects.Names = f.Projects.Names[:len(f.Projects.Names)-1]
			f.Projects.Truncated = f.Projects.TotalCount > len(f.Projects.Names)
			continue
		}
		return
	}
}

func (f Facts) modelPayload(facts []Fact, proj *ProjectSummary) map[string]any {
	items := make([]map[string]any, 0, len(facts))
	for _, x := range facts {
		var item map[string]any
		switch x.Kind {
		case FactSent:
			item = map[string]any{
				"ref":         x.Ref,
				"kind":        string(x.Kind),
				"speaker":     x.Speaker,
				"recipient":   x.Recipient,
				"quoted_text": x.QuotedText,
				"data":        true,
				"delivery":    string(x.Delivery),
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
		case FactLifecycle:
			item = map[string]any{
				"ref":     x.Ref,
				"kind":    string(x.Kind),
				"speaker": x.Speaker,
				"data":    true,
			}
			if x.Project != "" {
				item["project"] = x.Project
			}
			if x.Lifecycle != nil {
				lc := map[string]any{
					"phase": x.Lifecycle.Phase,
					"stale": x.Lifecycle.Stale,
				}
				if x.Lifecycle.Activity != "" {
					lc["activity"] = x.Lifecycle.Activity
				}
				if x.Lifecycle.Note != "" {
					lc["note"] = x.Lifecycle.Note
				}
				item["lifecycle"] = lc
			}
		default:
			item = map[string]any{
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
		}
		items = append(items, item)
	}
	out := map[string]any{
		"status":       string(f.Status),
		"newest_first": true,
		"facts":        items,
	}
	if proj != nil {
		names := proj.Names
		if names == nil {
			names = []string{}
		}
		out["projects"] = map[string]any{
			"total_count": proj.TotalCount,
			"names":       names,
			"truncated":   proj.Truncated,
			"data":        true,
		}
	}
	if f.Inbox != nil {
		out["inbox"] = f.Inbox.ModelPayload()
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
