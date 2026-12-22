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
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestExtractMentions(t *testing.T) {
	cases := []struct {
		body string
		want []string
	}{
		{"I expect it by three.", []string{"by three"}},
		{"Should be ready by 3pm tomorrow morning", []string{"by 3pm tomorrow morning"}},
		{"Done at 2:30 PM, review in an hour", []string{"at 2:30 PM", "in an hour"}},
		{"Back at noon", []string{"at noon"}},
		{"By three thirty today", []string{"By three thirty today"}},
		{"no times here, three agents are busy", nil},
		{"by three and again by three", []string{"by three"}},
		{"see you on Friday afternoon", []string{"Friday afternoon"}},
	}
	for _, c := range cases {
		got := ExtractMentions(c.body)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("ExtractMentions(%q) = %q, want %q", c.body, got, c.want)
		}
	}
}

func TestExtractMentionsBounded(t *testing.T) {
	body := strings.Repeat("by three, at 4pm, by five, at 6pm, by seven, at 8pm, by nine, at 10pm, by eleven. ", 3)
	if got := ExtractMentions(body); len(got) > MaxMentions {
		t.Fatalf("got %d mentions, max %d", len(got), MaxMentions)
	}
}

func replyFacts(body string) Facts {
	q, _ := SanitizeQuoted(body, MaxQuotedTextBytes)
	return Facts{
		Status: StatusOK, AsOf: time.Now(),
		Facts: []Fact{{
			Ref: "f1", Kind: FactReply, Speaker: "designer", Project: "alpha",
			RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC),
			QuotedText: q, Mentions: ExtractMentions(q), Heard: HeardPlayed, Verified: true,
		}},
		KnownNames: []string{"designer", "alpha", "builder", "beta"},
	}
}

func rules(vs []Violation) string {
	var r []string
	for _, v := range vs {
		r = append(r, v.Rule)
	}
	return strings.Join(r, ",")
}

func TestValidateGrounded(t *testing.T) {
	eta := replyFacts("I expect it by three")
	two := Facts{Status: StatusOK, KnownNames: []string{"designer"}, Facts: []Fact{
		{Ref: "f1", Kind: FactReply, Speaker: "designer", QuotedText: "now expect it by three", Mentions: []string{"by three"}},
		{Ref: "f2", Kind: FactReply, Speaker: "designer", QuotedText: "I will finish by two", Mentions: []string{"by two"}},
	}}
	done := replyFacts("All finished.")
	empty := Facts{Status: StatusEmpty, KnownNames: []string{"designer"}}
	etaReady := replyFacts("I'll have it ready by three")
	etaDone := replyFacts("should be done by 3")
	doneShipped := replyFacts("It's done, shipped at two")

	cases := []struct {
		name   string
		answer string
		facts  Facts
		want   string
	}{
		{"grounded mention", "The designer expected it by three.", eta, ""},
		{"digit form is not the same word as the mention", "They said around 3 PM.", eta, "V1"},
		{"invented time", "The designer expected it by four.", eta, "V1"},
		{"reply time is not speakable without a zone", "They wrote that at 10:10 PM.", eta, "V1"},
		{"invented day", "They said it would be ready tomorrow.", eta, "V1,V3"},
		{"estimate is not completion", "It is ready.", eta, "V3"},
		{"eta with ready stem", "The designer says it is ready.", etaReady, "V3"},
		{"eta with done stem", "They're done.", etaDone, "V3"},
		{"done with a time mention is a log line, not support", "They said it's done.", doneShipped, "V3"},
		{"completion is never supported in S1", "Yes, the designer said they finished.", done, "V3"},
		{"completion stem differs", "It is delivered.", done, "V3"},
		{"wrong name", "The builder expected it by three.", eta, "V2"},
		{"participant name ok", "The designer in alpha expected it by three.", eta, ""},
		{"send claim", "I asked them and they said by three.", eta, "V5"},
		{"future send promise", "I'll ask them now.", eta, "V5"},
		{"offer is allowed", "They expected it by three. Want me to check with them?", eta, ""},
		{"url", "See https://example.com for details.", eta, "V6"},
		{"code fence", "Here: ```by three```", eta, "V6"},
		{"too long", strings.Repeat("They said by three. ", 30), eta, "V6"},
		{"no derived durations", "That is an hour later.", two, "V1"},
		{"wrong difference", "That is two hours later.", two, "V1"},
		{"empty evidence times", "They said by three.", empty, "V1"},
		{"empty evidence ok", "I don't have a reply I can share for that.", empty, ""},
		{"empty answer", "  ", eta, "V6"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := rules(ValidateGrounded(c.answer, c.facts, GroundingContext{}))
			if got != c.want {
				t.Fatalf("violations = %q, want %q (answer %q)", got, c.want, c.answer)
			}
		})
	}
}

// S1 derives no time: the reply's recorded time is not speakable even when a
// listener zone is supplied, and the search window is not speakable either.
func TestValidateGroundedDerivesNoTime(t *testing.T) {
	zone := time.FixedZone("PST", -8*3600)
	f := replyFacts("working on it")
	gc := GroundingContext{Zone: zone, Now: time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)}
	// 22:10 UTC is 2:10 PM PST on the same local day.
	if v := ValidateGrounded("They replied at 2:10 PM today.", f, gc); rules(v) != "V1" {
		t.Fatalf("recorded time must not be spoken, got %v", v)
	}
	w := Facts{Status: StatusEmpty, Notes: []string{WindowLimitedNote}}
	if v := ValidateGrounded("I only look back seven days and found nothing.", w, GroundingContext{}); rules(v) != "V1" {
		t.Fatalf("window length must not be spoken, got %v", v)
	}
}

func TestParseArgs(t *testing.T) {
	ok := map[string]any{"facts": []any{map[string]any{"kind": "replies", "target_hint": "Designer", "limit": float64(2)}}}
	got, err := ParseArgs(ok)
	if err != nil || len(got.Facts) != 1 || got.Facts[0].TargetHint != "Designer" || got.Facts[0].Limit != 2 {
		t.Fatalf("got %+v err %v", got, err)
	}
	bad := map[string]map[string]any{
		"missing facts": {},
		"empty":         {"facts": []any{}},
		"too many":      {"facts": []any{map[string]any{"kind": "replies"}, map[string]any{"kind": "replies"}, map[string]any{"kind": "replies"}, map[string]any{"kind": "replies"}}},
		"bad kind":      {"facts": []any{map[string]any{"kind": "sent"}}},
		"id smuggled":   {"facts": []any{map[string]any{"kind": "replies", "agent_id": "x"}}},
		"hint charset":  {"facts": []any{map[string]any{"kind": "replies", "target_hint": "a; drop"}}},
		"hint long":     {"facts": []any{map[string]any{"kind": "replies", "target_hint": strings.Repeat("a", 65)}}},
		"limit range":   {"facts": []any{map[string]any{"kind": "replies", "limit": float64(9)}}},
		"limit type":    {"facts": []any{map[string]any{"kind": "replies", "limit": "3"}}},
	}
	for name, args := range bad {
		if _, err := ParseArgs(args); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestSanitizeQuoted(t *testing.T) {
	got, trunc := SanitizeQuoted("a\x00b\u202e c\n\n d", 100)
	if got != "a b c d" || trunc {
		t.Fatalf("got %q trunc=%v", got, trunc)
	}
	got, trunc = SanitizeQuoted(strings.Repeat("é", 10), 5)
	if !trunc || len(got) > 5 || strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("rune-unsafe truncation: %q", got)
	}
}

func TestModelPayloadOmitsInternalFields(t *testing.T) {
	f := replyFacts("by three")
	f.Facts[0].MessageID = "secret-message-id"
	p := f.ModelPayload()
	raw := strings.ToLower(strings.Join([]string{toJSON(t, p)}, ""))
	for _, banned := range []string{"secret-message-id", "recorded_at", "known", "2026-12-22"} {
		if strings.Contains(raw, banned) {
			t.Errorf("payload leaks %q: %s", banned, raw)
		}
	}
	if !strings.Contains(raw, `"data":true`) || !strings.Contains(raw, `"quoted_text"`) {
		t.Errorf("payload missing data-flagged quoted_text: %s", raw)
	}
}

func TestModelPayloadBounded(t *testing.T) {
	f := Facts{Status: StatusOK}
	for i := 0; i < 5; i++ {
		f.Facts = append(f.Facts, Fact{Ref: "f", Kind: FactReply, Speaker: "d", QuotedText: strings.Repeat("x", MaxQuotedTextBytes)})
	}
	if n := len(toJSON(t, f.ModelPayload())); n > MaxFactsBytes {
		t.Fatalf("payload %d bytes > %d", n, MaxFactsBytes)
	}
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
