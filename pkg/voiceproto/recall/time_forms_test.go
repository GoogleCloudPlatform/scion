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

import "testing"

func timeFactsFor(quote string) Facts {
	return Facts{Status: StatusOK, KnownNames: []string{"designer"}, Facts: []Fact{{
		Ref: "f1", Kind: FactReply, Speaker: "designer", QuotedText: quote, Mentions: ExtractMentions(quote),
	}}}
}

func containsRule(vs []Violation, rule string) bool {
	for _, v := range vs {
		if v.Rule == rule {
			return true
		}
	}
	return false
}

type timeRow struct {
	name, quote, answer string
	violation           bool
}

// V1 is literal presence: every time-like or number-like word in the answer
// must be a word of the cited reply. These rows are the audit table.
func TestValidateGrounded_TimeLiteralPresence(t *testing.T) {
	const by3 = "I expect the report by three."
	rows := []timeRow{
		// Accepted: the same words as the reply.
		{"same words", by3, "They said by three.", false},
		{"number word repeated alone", by3, "They said three.", false},
		{"digits repeated", "ready by 3 pm", "They said by 3 PM.", false},
		{"p.m. spelling", "ready by 3 pm", "They said by 3 p.m.", false},
		{"clock written the same", "ready at 15:00", "They said at 15:00.", false},
		{"window written the same", "between two and three", "They said between two and three.", false},
		{"day written the same", "ready tomorrow morning", "They said tomorrow morning.", false},
		{"vague duration written the same", "back in a few hours", "They said in a few hours.", false},
		{"date written the same", "due March 5", "They said March 5.", false},
		{"no time words", by3, "The designer replied.", false},

		// Reviewer's defeat inputs against a source with only "by three".
		{"between three and four", by3, "Dana said between three and four.", true},
		{"between two and four", by3, "Dana said between two and four.", true},
		{"between digits", by3, "Dana said between 2 and 4.", true},
		{"by three or four", by3, "Dana said by three or four.", true},
		{"three or four", by3, "Dana said three or four.", true},
		{"three to five", by3, "Dana said three to five.", true},
		{"no later than five", by3, "Dana said by three, and no later than five.", true},
		{"no-break space", by3, "Dana said by\u00a0four.", true},
		{"narrow no-break space meridiem", by3, "Dana said 4\u202fPM.", true},

		// Earlier defeat inputs: forms that are not the reply's words.
		{"24-hour", by3, "They said by 16:00.", true},
		{"half past", by3, "They said half past four.", true},
		{"quarter to", by3, "They said quarter to five.", true},
		{"ten past", by3, "They said ten past four.", true},
		{"four fifteen", by3, "They said four fifteen.", true},
		{"or noon", by3, "They said by three-ish, or noon.", true},
		{"HHMM", by3, "They said by 1630.", true},
		{"o'clock", by3, "They said four o'clock.", true},
		{"midnight", by3, "They said at midnight.", true},
		{"hour word with meridiem", by3, "They said four pm.", true},
		{"digits for a word", by3, "They said 3 pm.", true},
		{"word for digits", "ready by 3 pm", "They said three pm.", true},
		{"24-hour for 3 pm", "ready by 3 pm", "They said 15:00.", true},
		{"meridiem differs", "ready by 3 pm", "They said 3 am.", true},
		{"computed duration", by3, "They said in 45 minutes.", true},
		{"unit changed", "ready in two hours", "They said in 120 minutes.", true},
		{"plural changed", "ready in one hour", "They said in two hours.", true},
		{"vague duration", by3, "They said a few hours.", true},
		{"week", by3, "They said a week.", true},
		{"search window", by3, "I looked back seven days.", true},
		{"day word", by3, "They said tomorrow.", true},
		{"weekday", by3, "They said Tuesday.", true},
		{"day part", by3, "They said in the morning.", true},
		{"relative date", by3, "They said next Tuesday.", true},
		{"end of day", by3, "They said EOD.", true},
		{"month", by3, "They said March fifth.", true},
		{"slash date", by3, "They said 12/25.", true},
		{"stray count", by3, "Four agents are busy.", true},
		{"soon", by3, "They said soon.", true},
		{"recorded time", by3, "They wrote at 10:10 PM.", true},
		{"fullwidth digit", by3, "They said by \uff14.", true},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			vs := ValidateGrounded(r.answer, timeFactsFor(r.quote), GroundingContext{})
			if got := containsRule(vs, "V1"); got != r.violation {
				t.Fatalf("answer %q against %q: V1 = %v, want %v (%v)", r.answer, r.quote, got, r.violation, vs)
			}
		})
	}
}
