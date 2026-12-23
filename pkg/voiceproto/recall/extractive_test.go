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
		// Accepted: attribution plus the whole reply, word for word.
		{"attribution and whole reply", by3, "The designer said I expect it by three, maybe a bit later.", false},
		{"agent in the label", by3, "The designer agent said I expect it by three, maybe a bit later.", false},
		{"other attribution verb", by3, "The designer replied: I expect it by three, maybe a bit later.", false},
		{"digits written as in the reply", "ready by 3 pm.", "The designer said ready by 3 PM.", false},
		{"p.m. is not pm", "ready by 3 pm.", "The designer said ready by 3 p.m.", true},
		{"window written as in the reply", "between two and three.", "The designer said between two and three.", false},
		{"typographic apostrophe is not rewritten", "I'll have it by three.", "The designer said I\u2019ll have it by three.", true},
		{"offer frame", by3, "The designer said I expect it by three, maybe a bit later. Want me to check with them?", false},
		{"non-ASCII word that the reply itself has", "caf\u00e9 at three.", "The designer said caf\u00e9 at three.", false},
		{"two sentences whole", "Not yet. I expect it by three.", "The designer said not yet. I expect it by three.", false},

		// Meaning inversions: every answer here uses only the reply's own words.
		{"fragment drops a qualification", by3, "The designer said I expect it by three.", true},
		{"fragment", by3, "The designer said by three.", true},
		{"won't dropped", "I won't be done by three", "The designer said done by three.", true},
		{"not dropped", "not ready by three", "The designer said ready by three.", true},
		{"question as statement", "Is it done by three?", "The designer said it done by three.", true},
		{"question with its mark is a question", "Is it done by three?", "The designer said is it done by three?", false},
		{"question whole but mark dropped", "Is it done by three?", "The designer said is it done by three.", true},
		{"statement given a question mark", "It is done by three.", "The designer said it is done by three?", true},
		{"negation spoken back intact", "I won't be done by three.", "The designer said I won't be done by three.", false},
		{"first sentence only drops a leading negation", "Not yet. I expect it by three.", "The designer said I expect it by three.", true},
		{"last sentence only drops a trailing qualification", "I expect it by three. Unless the build fails.", "The designer said I expect it by three.", true},
		{"reordered words", "I expect it by three", "The designer said it by three I expect.", true},
		{"no attribution", by3, "I expect it by three, maybe a bit later.", true},
		{"wrong speaker label", by3, "The builder said I expect it by three, maybe a bit later.", true},
		{"two segments need both frames", by3, "The designer said I expect it by three, maybe a bit later. I expect it by three, maybe a bit later.", true},

		// Signs, currency, percent and separators are part of the quote.
		{"minus sign dropped", "It is -5 degrees", "The designer said it is 5 degrees", true},
		{"unicode minus dropped", "It is \u22125 degrees", "The designer said it is 5 degrees", true},
		{"thousands separator re-split", "Cost is 3,500", "The designer said cost is 3, 500", true},
		{"locale separator swapped", "Cost is 1.000", "The designer said cost is 1 000", true},
		{"decimal re-split", "Version 3.5", "The designer said version 3 5", true},
		{"currency dropped", "Budget is $5", "The designer said budget is 5", true},
		{"euro dropped", "Budget is \u20ac5", "The designer said budget is 5", true},
		{"percent dropped", "Done 50%", "The designer said done 50", true},
		{"degree sign dropped", "It is 5\u00b0", "The designer said it is 5", true},
		{"comparison dropped", "A < B", "The designer said a b", true},
		{"at-least dropped", "At \u2265 5", "The designer said at 5", true},
		{"sentence boundary lost", "Ready. Not before 5", "The designer said ready not before 5", true},
		{"superscript verbatim", "Cost 10\u2076.", "The designer said cost 10\u2076.", false},
		{"superscript to plain digit", "Cost 10\u2076.", "The designer said cost 106.", true},
		{"superscript square to plain digit", "Area 5\u00b2.", "The designer said area 52.", true},
		{"subscript to plain digit", "Use H\u2082O.", "The designer said use h2o.", true},
		{"superscript minus and plus", "Range \u207a5 to \u207b5.", "The designer said range +5 to -5.", true},
		{"plain digit to superscript", "Cost 106.", "The designer said cost 10\u2076.", true},
		{"fullwidth dollar is not a dollar", "Budget is $5.", "The designer said budget is \uff045.", true},
		{"ligature is not letters", "Con\ufb01rmed.", "The designer said confirmed.", true},
		{"minus kept", "It is -5 degrees", "The designer said it is -5 degrees", false},
		{"currency kept", "Budget is $5", "The designer said budget is $5", false},
		{"percent kept", "Done 50%", "The designer said done 50%", false},
		{"separator kept", "Cost is 3,500", "The designer said cost is 3,500", false},

		// Labels are speakable only inside the attribution frame.
		{"label in alpha frame is not accepted", by3, "The designer in alpha said I expect it by three, maybe a bit later.", true},
		{"project label elsewhere", by3, "The designer said I expect it by three, maybe a bit later. alpha", true},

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
		{"symbol that the reply itself has", "ship it \u2705 by three", "The designer said ship it \u2705 by three", false},
		{"plain punctuation with ungrounded words", by3, "The designer said: \u201cI expect it by three\u201d \u2014 it's, ok? Well, yes; fine!", true},
		{"quotation marks around the reply are not the reply", by3, "The designer said: \u201cI expect it by three, maybe a bit later.\u201d", true},
		{"colon after the verb", by3, "The designer said: I expect it by three, maybe a bit later.", false},
		{"whitespace and case are folded", by3, "the DESIGNER  said\n I expect it by three,   maybe a bit later.", false},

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

// A truncated reply cannot be repeated whole, so no answer built from it passes.
func TestValidateGrounded_TruncatedReplyIsNotQuotable(t *testing.T) {
	f := timeFactsFor("I expect it by three.")
	f.Facts[0].Truncated = true
	if vs := ValidateGrounded("The designer said I expect it by three.", f, GroundingContext{}); !containsRule(vs, "V1") {
		t.Fatalf("got %v, want V1", vs)
	}
}

// Speaker and project labels may appear only in the attribution frame. An agent
// slugged for a status word must not make that word speakable anywhere else.
func TestValidateGrounded_LabelsDoNotWhitelistWords(t *testing.T) {
	for _, slug := range []string{"done-bot", "ready"} {
		f := timeFactsFor("I expect it by three.")
		f.Facts[0].Speaker = slug
		f.KnownNames = []string{slug}
		for _, answer := range []string{
			"The " + slug + " said it is done.",
			"The " + slug + " said I expect it by three. It is done and ready.",
			"The " + slug + " said ready.",
		} {
			if vs := ValidateGrounded(answer, f, GroundingContext{}); !containsRule(vs, "V1") {
				t.Errorf("slug %q answer %q: got %v, want V1", slug, answer, vs)
			}
		}
		// The slug still works as the speaker in the frame.
		if vs := ValidateGrounded("The "+slug+" said I expect it by three.", f, GroundingContext{}); len(vs) != 0 {
			t.Errorf("slug %q: frame plus whole reply rejected: %v", slug, vs)
		}
	}
	// A project label is not speakable at all.
	f := timeFactsFor("I expect it by three.")
	f.Facts[0].Project = "done"
	if vs := ValidateGrounded("The designer said I expect it by three. Done.", f, GroundingContext{}); !containsRule(vs, "V1") {
		t.Fatalf("project label made a word speakable: %v", vs)
	}
}

// Two cited replies are each quoted whole with their own speaker.
func TestValidateGrounded_TwoReplies(t *testing.T) {
	f := timeFactsFor("I expect it by three.")
	f.Facts = append(f.Facts, Fact{Ref: "f2", Kind: FactReply, Speaker: "builder", Project: "alpha", QuotedText: "Not before five."})
	f.KnownNames = []string{"designer", "builder"}
	if vs := ValidateGrounded("The designer said I expect it by three. The builder said not before five.", f, GroundingContext{}); len(vs) != 0 {
		t.Fatalf("both quoted whole: %v", vs)
	}
	if vs := ValidateGrounded("The designer said I expect it by three. The builder said before five.", f, GroundingContext{}); !containsRule(vs, "V1") {
		t.Fatalf("second reply lost its negation: %v", vs)
	}
}

func TestContainsWord(t *testing.T) {
	for _, c := range []struct {
		hay, needle string
		want        bool
	}{
		{"ask builder now", "builder", true},
		{"builder", "builder", true},
		{"rebuilder builder", "builder", true},
		{"rebuilder", "builder", false},
		{"builders", "builder", false},
		{"builder2", "builder", false},
		{"x-builder.", "builder", true},
		{"caf\u00e9 \u00e9t\u00e9", "\u00e9t\u00e9", true},
		{"caf\u00e9t\u00e9", "\u00e9t\u00e9", false},
		{"anything", "", false},
	} {
		if got := containsWord(c.hay, c.needle); got != c.want {
			t.Errorf("containsWord(%q,%q) = %v, want %v", c.hay, c.needle, got, c.want)
		}
	}
}

// The symbol rule stands on its own: a symbol the reply lacks is rejected even
// when the rest of the answer is a faithful quote, and one the reply has passes.
func TestUngroundedRune(t *testing.T) {
	f := timeFactsFor("Ship it \u2705 by three.")
	if r, bad := ungroundedRune("The designer said ship it \u2705 by three.", f); bad {
		t.Fatalf("symbol present in the reply rejected: %q", r)
	}
	for _, sym := range []string{"\u2705", "\U0001F44D", "\u2713", "\u2192", "\u00a9"} {
		f := timeFactsFor("I expect it by three.")
		if _, bad := ungroundedRune("The designer said I expect it by three. "+sym, f); !bad {
			t.Errorf("symbol %q accepted", sym)
		}
		if vs := ValidateGrounded("The designer said I expect it by three. "+sym, f, GroundingContext{}); !containsRule(vs, "V1") {
			t.Errorf("symbol %q after a faithful quote: %v", sym, vs)
		}
	}
}

// Normalization is NFC, not NFKC: compatibility forms stay distinct, so a
// superscript is never read as a plain digit and a compatibility form the model
// emits in place of the reply's own form falls back.
func TestFoldExactIsNFCNotNFKC(t *testing.T) {
	if foldExact("10\u2076") == foldExact("106") {
		t.Fatal("superscript folded to a plain digit")
	}
	if foldExact("\uff21") == foldExact("a") {
		t.Fatal("fullwidth letter folded to ASCII")
	}
	if foldExact("e\u0301") != foldExact("\u00e9") {
		t.Fatal("canonically equivalent forms must match")
	}
	if foldExact("  A \n\tB ") != "a b" {
		t.Fatalf("whitespace and case: %q", foldExact("  A \n\tB "))
	}
}
