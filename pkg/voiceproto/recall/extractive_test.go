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
		Ref: "f1", Kind: FactReply, Speaker: "designer", Project: "alpha", QuotedText: quote, Mentions: ExtractMentions(quote),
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

type groundRow struct {
	name, quote, answer string
	violation           bool
}

// The extractive rule: every word of an answer comes from the cited reply, the
// agent and project labels, or the closed function-word list. These rows are
// the whole audit: accepted shapes first, then every defeat input from the
// blind and security reviews, each against a source that lacks the word.
func TestValidateGrounded_ExtractiveRule(t *testing.T) {
	const by3 = "I expect it by three, maybe a bit later."
	rows := []groundRow{
		// Accepted: attribution plus the reply's own words.
		{"attribution and near-verbatim quote", by3, "The designer said I expect it by three.", false},
		{"attribution and fragment", by3, "The designer said by three.", false},
		{"label words from the facts", by3, "The designer in alpha said by three.", false},
		{"digits written as in the reply", "ready by 3 pm", "The designer said by 3 PM.", false},
		{"p.m. spelling folds to pm", "ready by 3 pm", "The designer said by 3 p.m.", false},
		{"window written as in the reply", "between two and three", "The designer said between two and three.", false},
		{"typographic apostrophe", "I'll have it by three", "The designer said I\u2019ll have it by three.", false},
		{"offer frame", by3, "They said by three. Want me to check with them?", false},
		{"non-ASCII word that the reply itself has", "caf\u00e9 at three", "The designer said caf\u00e9 at three.", false},

		// Review 6: an affirmation is not a grounded word, and symbols carry claims.
		{"bare yes", by3, "Yes.", true},
		{"yes with attribution", by3, "Yes, the designer said by three.", true},
		{"check mark emoji", by3, "The designer said by three. \u2705", true},
		{"thumbs up", by3, "The designer said by three. \U0001F44D", true},
		{"heavy check mark", by3, "The designer said \u2714", true},
		{"check mark", by3, "The designer said by three \u2713", true},
		{"ballot box with check", by3, "The designer said by three \u2611", true},
		{"party popper", by3, "The designer said by three \U0001F389", true},
		{"arrow", by3, "The designer said by three \u2192", true},
		{"ascii smiley", by3, "The designer said by three =)", true},
		{"percent signs", by3, "The designer said by three % %", true},
		{"zero-width joiner", by3, "The designer said by three\u200d", true},
		{"symbol that the reply itself has", "ship it \u2705 by three", "The designer said by three \u2705", false},
		{"plain punctuation with ungrounded words", by3, "The designer said: \u201cI expect it by three\u201d \u2014 it's, ok? Well, yes; fine!", true},
		{"plain punctuation only", by3, "The designer said: \u201cI expect it by three,\u201d - by three; by three? by three!", false},

		// Review 5: day, date and time words outside any list.
		{"ordinal date", by3, "The designer said by the fifteenth.", true},
		{"weekday abbreviation", by3, "The designer said by Fri.", true},
		{"meal", by3, "The designer said by dinner.", true},
		{"solar time", by3, "The designer said by sunset.", true},
		{"fraction character", by3, "The designer said by \u2153.", true},
		{"Cyrillic lookalike", by3, "The designer said tomorr\u043ew.", true},
		{"Cyrillic lookalike of a reply word", by3, "The designer said \u0443 three.", true},
		{"fortnight", by3, "The designer said a fortnight.", true},
		{"twice", by3, "The designer said twice.", true},
		{"right away", by3, "The designer said right away.", true},
		{"next sprint", by3, "The designer said next sprint.", true},

		// Review 5: completion paraphrases.
		{"wrapped up", by3, "The designer said it is wrapped up.", true},
		{"shipped", by3, "The designer said it shipped.", true},
		{"merged", by3, "They merged it.", true},
		{"all set", by3, "The designer said it is all set.", true},
		{"resolved", by3, "They resolved it.", true},
		{"good to go", by3, "They are good to go.", true},
		{"finalised", by3, "It's finalised.", true},
		{"finished", by3, "The designer said it is finished.", true},
		{"done", by3, "The designer said it is done.", true},
		{"ready", by3, "The designer said it is ready.", true},
		{"completed", by3, "The designer said it is completed.", true},
		{"delivered", by3, "The designer said it is delivered.", true},
		{"state claim needs the reply's copula", "I'll have it ready by three", "The designer said it is ready.", true},

		// Review 4: windows and alternatives.
		{"between three and four", by3, "Dana said between three and four.", true},
		{"between digits", by3, "Dana said between 2 and 4.", true},
		{"by three or four", by3, "Dana said by three or four.", true},
		{"three to five", by3, "Dana said three to five.", true},
		{"no later than five", by3, "Dana said by three, and no later than five.", true},
		{"no-break space", by3, "The designer said by\u00a0four.", true},
		{"narrow no-break space meridiem", by3, "The designer said 4\u202fPM.", true},
		{"nothing is done", by3, "Nothing is done.", true},
		{"none is finished", by3, "None is finished.", true},

		// Reviews 1 to 3: time forms and ETA/failure replies.
		{"24-hour", by3, "The designer said by 16:00.", true},
		{"half past", by3, "The designer said half past four.", true},
		{"quarter to", by3, "The designer said quarter to five.", true},
		{"ten past", by3, "The designer said ten past four.", true},
		{"four fifteen", by3, "The designer said four fifteen.", true},
		{"or noon", by3, "The designer said by three-ish, or noon.", true},
		{"HHMM", by3, "The designer said by 1630.", true},
		{"o'clock", by3, "The designer said four o'clock.", true},
		{"midnight", by3, "The designer said at midnight.", true},
		{"digits for a word", "I expect it by three", "The designer said 3 pm.", true},
		{"word for digits", "ready by 3 pm", "The designer said three pm.", true},
		{"24-hour for 3 pm", "ready by 3 pm", "The designer said 15:00.", true},
		{"meridiem differs", "ready by 3 pm", "The designer said 3 am.", true},
		{"computed duration", by3, "The designer said in 45 minutes.", true},
		{"unit changed", "ready in two hours", "The designer said in 120 minutes.", true},
		{"vague duration", by3, "The designer said a few hours.", true},
		{"week", by3, "The designer said a week.", true},
		{"search window", by3, "I looked back seven days.", true},
		{"day word", by3, "The designer said tomorrow.", true},
		{"weekday", by3, "The designer said Tuesday.", true},
		{"relative date", by3, "The designer said next Tuesday.", true},
		{"EOD", by3, "The designer said EOD.", true},
		{"month", by3, "The designer said March fifth.", true},
		{"slash date", by3, "The designer said 12/25.", true},
		{"count", by3, "Four agents are busy.", true},
		{"recorded time", by3, "They wrote at 10:10 PM.", true},
		{"fullwidth digit", by3, "The designer said by \uff14.", true},
		{"zero-width space inside a word", by3, "The designer said tomor\u200brow.", true},
		{"a failure reply is not a completion", "Failed to complete the build.", "The designer said it is complete.", true},
		{"a negation reply is not a completion", "I have never finished this kind of task.", "The designer said it is finished.", true},
		{"a forecast reply is not a completion", "I will notify you as soon as the report is ready.", "The designer said it shipped.", true},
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

// Labels of the facts are speakable, but names of other agents are not.
func TestValidateGrounded_OnlyCitedLabelsAreSpeakable(t *testing.T) {
	f := timeFactsFor("by three")
	f.KnownNames = []string{"designer", "builder"}
	if vs := ValidateGrounded("The builder said by three.", f, GroundingContext{}); !containsRule(vs, "V1") || !containsRule(vs, "V2") {
		t.Fatalf("got %v, want V1 and V2", vs)
	}
}

// With nothing cited, a bare affirmation has nothing to repeat and is rejected.
func TestValidateGrounded_BareYesAgainstEmptyResult(t *testing.T) {
	empty := Facts{Status: StatusEmpty, KnownNames: []string{"designer"}}
	if vs := ValidateGrounded("Yes.", empty, GroundingContext{}); !containsRule(vs, "V1") {
		t.Fatalf("got %v, want V1", vs)
	}
}
