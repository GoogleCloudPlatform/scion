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
	eta := replyFacts("I expect it by three.")
	etaReady := replyFacts("I'll have it ready by three.")
	empty := Facts{Status: StatusEmpty, KnownNames: []string{"designer"}}

	cases := []struct {
		name   string
		answer string
		facts  Facts
		want   string
	}{
		{"attribution with the whole reply", "The designer said I expect it by three.", eta, ""},
		{"attribution with a fragment", "The designer said by three.", eta, "V1"},
		{"label outside the frame", "The designer in alpha said I expect it by three.", eta, "V1"},
		{"verbatim ETA reply with a status word in it", "The designer said I'll have it ready by three.", etaReady, ""},
		{"paraphrase of the verb is not the reply's word", "The designer expected it by three.", eta, "V1"},
		{"invented time", "The designer said by four.", eta, "V1"},
		{"digit form is not the reply's word", "The designer said around 3 PM.", eta, "V1"},
		{"reply time is never spoken", "They wrote that at 10:10 PM.", eta, "V1"},
		{"invented day", "The designer said tomorrow.", eta, "V1"},
		{"status claim without the reply's words", "The designer says it is ready.", eta, "V1"},
		{"status claim built on an ETA reply needs the copula", "The designer says it is ready.", etaReady, "V1"},
		{"wrong name", "The builder said I expect it by three.", eta, "V1,V2"},
		{"send claim", "I asked them and they said by three.", eta, "V5,V1"},
		{"future send promise", "I'll ask them now.", eta, "V5,V1"},
		{"offer frame is allowed", "The designer said I expect it by three. Want me to check with them?", eta, ""},
		{"url", "See https://example.com for details.", eta, "V6,V1,V1"},
		{"code fence", "Here: ```by three```", eta, "V6,V1,V1"},
		{"too long", strings.Repeat("The designer said I expect it by three. ", 30), eta, "V6"},
		{"empty evidence has nothing to repeat", "They said by three.", empty, "V1"},
		{"free text is not a grounded answer", "I don't have a reply I can share for that.", empty, "V1"},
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
		"bad kind":      {"facts": []any{map[string]any{"kind": "unknown_kind"}}},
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

func TestParseArgs_Projects(t *testing.T) {
	got, err := ParseArgs(map[string]any{"facts": []any{map[string]any{"kind": "projects"}}})
	if err != nil {
		t.Fatalf("ParseArgs(projects) err = %v", err)
	}
	if len(got.Facts) != 1 || got.Facts[0].Kind != KindProjects || got.Facts[0].Limit != MaxProjectNames {
		t.Fatalf("got %+v, want kind=projects limit=%d", got.Facts, MaxProjectNames)
	}
	gotCap, err := ParseArgs(map[string]any{"facts": []any{map[string]any{"kind": "projects", "limit": float64(5)}}})
	if err != nil || gotCap.Facts[0].Limit != 5 {
		t.Fatalf("got %+v err %v", gotCap, err)
	}
	if _, err := ParseArgs(map[string]any{"facts": []any{map[string]any{"kind": "projects", "limit": float64(MaxProjectNames + 1)}}}); err == nil {
		t.Fatal("expected error for projects limit > MaxProjectNames")
	}
	if _, err := ParseArgs(map[string]any{"facts": []any{map[string]any{"kind": "projects", "limit": float64(0)}}}); err == nil {
		t.Fatal("expected error for projects limit == 0")
	}
}

func TestProjectSummary_ModelPayloadAndBound(t *testing.T) {
	f := Facts{
		Status: StatusOK,
		Projects: &ProjectSummary{
			TotalCount: 5,
			Names:      []string{"alpha", "beta", "gamma", "delta", "epsilon"},
			Truncated:  false,
		},
	}
	payload := f.ModelPayload()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"total_count":5`) || !strings.Contains(s, `"data":true`) {
		t.Fatalf("unexpected project payload: %s", s)
	}

	// Bound trims tail names to fit MaxFactsBytes without altering TotalCount.
	bigNames := make([]string, 80)
	for i := range bigNames {
		bigNames[i] = strings.Repeat("p", 120)
	}
	big := Facts{
		Status: StatusOK,
		Projects: &ProjectSummary{
			TotalCount: 80,
			Names:      bigNames,
			Truncated:  false,
		},
	}
	big.Bound()
	if big.Projects.TotalCount != 80 {
		t.Fatalf("TotalCount changed after Bound: %d", big.Projects.TotalCount)
	}
	if !big.Projects.Truncated || len(big.Projects.Names) >= 80 {
		t.Fatalf("expected names truncated after Bound, got len=%d truncated=%v", len(big.Projects.Names), big.Projects.Truncated)
	}
	boundedRaw, err := json.Marshal(big.ModelPayload())
	if err != nil || len(boundedRaw) > MaxFactsBytes {
		t.Fatalf("bounded payload len=%d err=%v (max %d)", len(boundedRaw), err, MaxFactsBytes)
	}
}

func TestValidateGrounded_ProjectSummary(t *testing.T) {
	five := Facts{
		Status: StatusOK,
		Projects: &ProjectSummary{
			TotalCount: 5,
			Names:      []string{"alpha", "beta", "gamma", "delta", "epsilon"},
		},
		KnownNames: []string{"alpha", "beta", "secret-proj"},
	}
	zero := Facts{
		Status: StatusOK,
		Projects: &ProjectSummary{
			TotalCount: 0,
			Names:      []string{},
		},
	}
	withDigits := Facts{
		Status: StatusOK,
		Projects: &ProjectSummary{
			TotalCount: 2,
			Names:      []string{"app-42", "beta"},
		},
	}
	three := Facts{
		Status: StatusOK,
		Projects: &ProjectSummary{
			TotalCount: 3,
			Names:      []string{"alpha", "beta", "gamma"},
		},
	}
	numericName := Facts{
		Status: StatusOK,
		Projects: &ProjectSummary{
			TotalCount: 1,
			Names:      []string{"2"},
		},
	}
	cases := []struct {
		name   string
		answer string
		facts  Facts
		want   string
	}{
		{"exact digit count", "You have 5 projects.", five, ""},
		{"exact count with names", "You have access to 5 projects: alpha and beta.", five, ""},
		{"exact english word count", "You have five projects.", five, ""},
		{"exact count three digits", "You have 3 projects.", three, ""},
		{"exact count three word", "You have three projects.", three, ""},
		{"compound thirty-three rejected", "You have thirty-three projects.", three, "V1"},
		{"compound twenty-three rejected", "You have twenty-three projects.", three, "V1"},
		{"large hundred and three rejected", "You have a hundred and three projects.", three, "V1"},
		{"large three hundred rejected", "You have three hundred projects.", three, "V1"},
		{"large three thousand rejected", "You have three thousand projects.", three, "V1"},
		{"large three dozen rejected", "You have three dozen projects.", three, "V1"},
		{"wrong count from directory", "You have 3 projects.", five, "V1"},
		{"wrong word count", "You have three projects.", five, "V1"},
		{"extra conflicting number", "You have 5 projects and 2 agents.", five, "V1"},
		{"missing count", "You have several projects.", five, "V1"},
		{"unauthorized name", "You have 5 projects including secret-proj.", five, "V2"},
		{"send claim", "I sent a message. You have 5 projects.", five, "V5"},
		{"verified zero digits", "You have 0 projects.", zero, ""},
		{"verified zero phrase", "You have no projects.", zero, ""},
		{"verified zero contraction", "You don't have any projects.", zero, ""},
		{"verified zero wrong count", "You have 1 project.", zero, "V1"},
		{"digit inside project name", "You have 2 projects: app-42 and beta.", withDigits, ""},
		{"numeric project name exact count allowed", "You have 1 project: 2.", numericName, ""},
		{"numeric project name does not strip digits from 12", "You have 12 projects.", numericName, "V1"},
		{"numeric project name does not strip digits from 20", "You have 20 projects.", numericName, "V1"},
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
