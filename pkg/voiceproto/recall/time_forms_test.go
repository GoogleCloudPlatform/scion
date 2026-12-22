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
	"reflect"
	"testing"
)

// guardRow is one row of the time-forms audit: a cited reply, an answer, and
// whether V1 must fire.
type guardRow struct {
	name, quote, answer string
	notes               []string
	violation           bool
}

func timeFactsFor(quote string) Facts {
	return Facts{Status: StatusOK, KnownNames: []string{"designer"}, Facts: []Fact{{
		Ref: "f1", Kind: FactReply, Speaker: "designer", QuotedText: quote, Mentions: ExtractMentions(quote),
	}}}
}

func hasV1(vs []Violation) bool {
	for _, v := range vs {
		if v.Rule == "V1" {
			return true
		}
	}
	return false
}

func TestValidateGrounded_TimeFormsAudit(t *testing.T) {
	const by3 = "I expect the report by three."
	rows := []guardRow{
		// Forms that must still pass: the quote says three (or 3 pm).
		{"by three", by3, "They said by three.", nil, false},
		{"around three", by3, "They said around three.", nil, false},
		{"3 pm", by3, "They said 3 pm.", nil, false},
		{"3:00", by3, "They said by 3:00.", nil, false},
		{"15:00 when the quote says 3 pm", "ready by 3 pm", "They said 15:00.", nil, false},
		{"digit at", by3, "They said at 3.", nil, false},
		{"24h digit at 15", by3, "They said at 15.", nil, false},
		{"1500 hours", by3, "They said 1500 hours.", nil, false},
		{"by 1500", by3, "They said by 1500.", nil, false},
		{"three o'clock", by3, "They said three o'clock.", nil, false},
		{"three pm word", by3, "They said three pm.", nil, false},
		{"three-ish", by3, "They said by three-ish.", nil, false},
		{"plain counts are not times", by3, "Three agents are busy, and I found 2 replies.", nil, false},
		{"verbatim vague duration", "back in a few hours", "They said in a few hours.", nil, false},
		{"verbatim relative date", "ready next Tuesday", "They said next Tuesday.", nil, false},
		{"verbatim date", "due March 5", "They said March 5.", nil, false},
		{"duration equal in other units", "ready in two hours", "They said in 120 minutes.", nil, false},
		{"duration digits", "ready in two hours", "They said in 2 hours.", nil, false},
		{"window duration with note", by3, "I looked back 7 days.", []string{WindowLimitedNote}, false},

		// Reviewer's defeat inputs: the quote says three, the answer must violate.
		{"16:00", by3, "They said by 16:00.", nil, true},
		{"half past four", by3, "They said half past four.", nil, true},
		{"quarter to five", by3, "They said quarter to five.", nil, true},
		{"ten past four", by3, "They said ten past four.", nil, true},
		{"four fifteen", by3, "They said four fifteen.", nil, true},
		{"or noon", by3, "They said by three-ish, or noon.", nil, true},

		// The rest of the audit table.
		{"12h with minutes", by3, "They said 4:30 pm.", nil, true},
		{"meridiem differs", "ready by 3 pm", "They said 3 am.", nil, true},
		{"24h with colon", by3, "They said 17:45.", nil, true},
		{"midnight 24h", by3, "They said 00:15.", nil, true},
		{"hour out of range", by3, "They said 25:00.", nil, true},
		{"minute out of range", by3, "They said 13:61.", nil, true},
		{"meridiem on 24h hour", by3, "They said 16:00 pm.", nil, true},
		{"HHMM", by3, "They said by 1630.", nil, true},
		{"HHMM invalid", by3, "They said by 2500.", nil, true},
		{"HHMM hours", by3, "They said 1630 hours.", nil, true},
		{"prep digit", by3, "They said at 4.", nil, true},
		{"prep digit 24h", by3, "They said at 16.", nil, true},
		{"prep digit out of range", by3, "They said at 30.", nil, true},
		{"o'clock", by3, "They said four o'clock.", nil, true},
		{"digit o'clock", by3, "They said 4 o'clock.", nil, true},
		{"hour minute words", by3, "They said four twenty three.", nil, true},
		{"four oh five", by3, "They said four oh five.", nil, true},
		{"three thirty pm", by3, "They said three thirty pm.", nil, true},
		{"quarter past", by3, "They said a quarter past four.", nil, true},
		{"quarter of", by3, "They said quarter of five.", nil, true},
		{"twenty to", by3, "They said twenty to five.", nil, true},
		{"minutes to", by3, "They said ten minutes to five.", nil, true},
		{"half past three is not three", by3, "They said half past three.", nil, true},
		{"quarter to four is not three", by3, "They said quarter to four.", nil, true},
		{"noon", by3, "They said noon.", nil, true},
		{"at midnight", by3, "They said at midnight.", nil, true},
		{"midday", by3, "They said midday.", nil, true},
		{"quarter to noon", by3, "They said quarter to noon.", nil, true},
		{"hour word meridiem", by3, "They said four pm.", nil, true},
		{"numeric duration", by3, "They said in 45 minutes.", nil, true},
		{"word duration", by3, "They said in twenty five minutes.", nil, true},
		{"an hour", by3, "They said in an hour.", nil, true},
		{"half an hour", by3, "They said half an hour.", nil, true},
		{"hour and a half", by3, "They said an hour and a half.", nil, true},
		{"two and a half hours", by3, "They said two and a half hours.", nil, true},
		{"later", by3, "They said three hours later.", nil, true},
		{"from now", by3, "They said 5 minutes from now.", nil, true},
		{"fractional hours", by3, "They said 1.5 hours.", nil, true},
		{"a week without window note", by3, "They said a week.", nil, true},
		{"vague duration", by3, "They said a few hours.", nil, true},
		{"couple of days", by3, "They said a couple of days.", nil, true},
		{"several minutes", by3, "They said several minutes.", nil, true},
		{"seconds", by3, "They said 30 seconds.", nil, true},
		{"months", by3, "They said 2 months.", nil, true},
		{"relative date", by3, "They said next Tuesday.", nil, true},
		{"last week", by3, "They said last week.", nil, true},
		{"weekend", by3, "They said this weekend.", nil, true},
		{"EOD", by3, "They said EOD.", nil, true},
		{"end of day", by3, "They said end of the day.", nil, true},
		{"overnight", by3, "They said overnight.", nil, true},
		{"month day", by3, "They said March 5.", nil, true},
		{"ordinal of month", by3, "They said the 5th of March.", nil, true},
		{"slash date", by3, "They said 12/25.", nil, true},
		{"iso date", by3, "They said 2026-12-22.", nil, true},
		{"month alone", by3, "They said December.", nil, true},
		{"catch-all cue and number", by3, "They said at least 2.", nil, true},
		{"catch-all number word", by3, "They said by twenty.", nil, true},
		{"catch-all after", by3, "They said after the fifteen.", nil, true},
		{"day word", by3, "They said tomorrow.", nil, true},
		{"recorded time without a zone", by3, "They wrote at 10:10 PM.", nil, true},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			f := timeFactsFor(r.quote)
			f.Notes = r.notes
			got := hasV1(ValidateGrounded(r.answer, f, GroundingContext{}))
			if got != r.violation {
				t.Fatalf("answer %q against quote %q: V1 = %v, want %v (%v)", r.answer, r.quote, got, r.violation, ValidateGrounded(r.answer, f, GroundingContext{}))
			}
		})
	}
}

// Every recognized form parses to the clock the audit table states. Together
// with the table above this pins the arithmetic, not only accept or reject.
func TestTimeSpans_ParsedValues(t *testing.T) {
	cases := []struct {
		text string
		want clock
	}{
		{"by 16:00", clock{4, 0, "pm"}},
		{"15:00", clock{3, 0, "pm"}},
		{"00:15", clock{12, 15, "am"}},
		{"3:30 pm", clock{3, 30, "pm"}},
		{"by 1530", clock{3, 30, "pm"}},
		{"0930 hours", clock{9, 30, ""}},
		{"at 15", clock{3, 0, "pm"}},
		{"three o'clock", clock{3, 0, ""}},
		{"four fifteen", clock{4, 15, ""}},
		{"four twenty three", clock{4, 23, ""}},
		{"four oh five", clock{4, 5, ""}},
		{"three thirty pm", clock{3, 30, "pm"}},
		{"half past four", clock{4, 30, ""}},
		{"a quarter past four", clock{4, 15, ""}},
		{"quarter to five", clock{4, 45, ""}},
		{"quarter to one", clock{12, 45, ""}},
		{"ten past four", clock{4, 10, ""}},
		{"twenty to five", clock{4, 40, ""}},
		{"ten minutes to five", clock{4, 50, ""}},
		{"quarter to noon", clock{11, 45, "am"}},
		{"quarter past noon", clock{12, 15, "pm"}},
		{"noon", clock{12, 0, "pm"}},
		{"midnight", clock{12, 0, "am"}},
		{"four-thirty", clock{4, 30, ""}},
	}
	for _, c := range cases {
		spans := timeSpans(c.text)
		if len(spans) != 1 || spans[0].kind != spanClock || !reflect.DeepEqual(spans[0].clocks, []clock{c.want}) {
			t.Errorf("timeSpans(%q) = %+v, want one clock %+v", c.text, spans, c.want)
		}
	}
	for text, minutes := range map[string]int{
		"in two hours": 120, "45 min": 45, "half an hour": 30, "an hour and a half": 90,
		"two and a half hours": 150, "a week": 7 * 24 * 60, "1.5 hours": 90, "twenty five minutes later": 25,
	} {
		spans := timeSpans(text)
		if len(spans) != 1 || spans[0].kind != spanDuration || !spans[0].durOK || spans[0].minutes != minutes {
			t.Errorf("timeSpans(%q) = %+v, want %d minutes", text, spans, minutes)
		}
	}
	for _, text := range []string{"a few hours", "2 months", "30 seconds", "several days"} {
		spans := timeSpans(text)
		if len(spans) != 1 || spans[0].kind != spanDuration || spans[0].durOK {
			t.Errorf("timeSpans(%q) = %+v, want an uncomputable duration", text, spans)
		}
	}
	for _, text := range []string{"25:00", "13:61", "16:00 pm", "by 2500", "at 30", "by twenty"} {
		spans := timeSpans(text)
		if len(spans) != 1 || spans[0].kind != spanUnparsed {
			t.Errorf("timeSpans(%q) = %+v, want one unparsed span", text, spans)
		}
	}
}

// Each ETA marker is pinned on its own: a reply that carries only one of them
// must still not support a completion claim.
func TestValidateGrounded_CompletionEtaMarkersAlone(t *testing.T) {
	cases := []struct{ name, quote string }{
		{"modal lead", "They should finish the report"},
		{"will lead", "The designer will deliver it"},
		{"contraction lead", "I'll finish the report"},
		{"negation", "It hasn't finished"},
		{"have it", "I can have it done"},
		{"get lead", "I will get it ready"},
		{"trail by", "Report finished by Friday"},
		{"trail tomorrow", "Report ready tomorrow"},
		{"trail soon", "Report done soon"},
		{"trail later", "Report finished later"},
		{"trail before", "Report done before lunch"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vs := ValidateGrounded("The designer says it is finished.", timeFactsFor(c.quote), GroundingContext{})
			if rules(vs) == "" || !containsRule(vs, "V3") {
				t.Fatalf("quote %q must not support a completion claim, got %v", c.quote, vs)
			}
		})
	}
	// Control: stated as a fact it does.
	if vs := ValidateGrounded("The designer says it is finished.", timeFactsFor("I finished the report"), GroundingContext{}); containsRule(vs, "V3") {
		t.Fatalf("a stated completion must support the claim, got %v", vs)
	}
}

func containsRule(vs []Violation, rule string) bool {
	for _, v := range vs {
		if v.Rule == rule {
			return true
		}
	}
	return false
}
