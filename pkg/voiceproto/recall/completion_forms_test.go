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
	"strings"
	"testing"
)

// completionRow is one row of the completion-forms audit: a cited reply and
// the stem it supports ("" when it supports none).
type completionRow struct {
	reply, stem, why string
}

var completionAudit = []completionRow{
	{"I have finished the report.", "finish", "perfect, first person"},
	{"I've finished the report.", "finish", "perfect, contraction"},
	{"I finished the report.", "finish", "simple past"},
	{"We completed the migration.", "complet", "simple past"},
	{"I have completed the review.", "complet", "perfect"},
	{"Done!", "done", "bare completion word"},
	{"Done.", "done", "bare completion word"},
	{"Finished.", "finish", "bare completion word"},
	{"All done.", "done", "bare with 'all'"},
	{"Work is complete.", "complet", "X is complete"},
	{"The work is done.", "done", "X is done"},
	{"The report is finished.", "finish", "X is finished"},
	{"It's done.", "done", "contraction subject"},
	{"It is ready.", "ready", "X is ready"},
	{"The build has been completed.", "complet", "has been"},
	{"The package was delivered.", "deliver", "was delivered"},
	{"I finished the report. I will send it tomorrow.", "finish", "first sentence stands alone; the second sentence is a different sentence"},
	{"I will notify you as soon as the report is finished.", "", "future + as soon as"},
	{"I'll let you know as soon as the report is finished.", "", "'ll + as soon as"},
	{"After the review is done, I will send it.", "", "after + will"},
	{"I cannot finish this without the key.", "", "cannot + without"},
	{"I have never finished this kind of task.", "", "never"},
	{"Unable to complete the task, blocked on access.", "", "inability"},
	{"Failed to complete the build.", "", "failure"},
	{"Is the draft ready for review?", "", "question"},
	{"I'd say it's ready in about an hour", "", "hedge + duration"},
	{"Completion is expected at 3 pm.", "", "expected + time"},
	{"ETA for completion is 3pm.", "", "ETA + time"},
	{"Estimated delivery: 3pm.", "", "estimate + time"},
	{"It's done, shipped at two.", "", "carries a time mention (decision: any time mention makes the sentence a schedule, not a bare status)"},
	{"I finished the report by three.", "", "time mention"},
	{"I finished the report yesterday.", "", "day mention"},
	{"The report should be done.", "", "modal"},
	{"The report will be ready.", "", "future"},
	{"The report might be finished.", "", "modal"},
	{"The report is almost done.", "", "almost"},
	{"The report is not done.", "", "negation"},
	{"The report isn't finished.", "", "n't"},
	{"It is not yet ready.", "", "negation + yet"},
	{"If the build is complete I will ship.", "", "conditional"},
	{"When the review is done we ship.", "", "when"},
	{"Once it is finished I will tell you.", "", "once"},
	{"I hope it is done.", "", "hope"},
	{"Do you think it is finished", "", "question form, dependent"},
	{"Is it done?", "", "question"},
	{"What is done?", "", "question word"},
	{"The report is ready for review.", "", "not a bare status form"},
	{"The report is finished and I will send it tomorrow.", "", "extra clause with future and day"},
	{"Done, thanks.", "", "not a closed form"},
	{"I finished the report and failed to send it.", "", "failure in the same sentence"},
	{"Pending: report finished review", "", "pending cue"},
	{"No, it is not complete.", "", "negation"},
	{"Still working, nearly done.", "", "still + nearly"},
	{"The task cannot be completed.", "", "cannot"},
	{"Target completion is Friday.", "", "target + day"},
	{"Planning to finish.", "", "plan"},
	{"I want it done.", "", "want"},
	{"Let me know when it is done.", "", "let + when"},
}

func TestCompletionSupport_Audit(t *testing.T) {
	for _, r := range completionAudit {
		t.Run(r.reply, func(t *testing.T) {
			got := completionSupport(r.reply)
			if r.stem == "" {
				if len(got) != 0 {
					t.Fatalf("completionSupport(%q) = %v, want no support (%s)", r.reply, got, r.why)
				}
				return
			}
			if len(got) != 1 || !got[r.stem] {
				t.Fatalf("completionSupport(%q) = %v, want only %q (%s)", r.reply, got, r.stem, r.why)
			}
		})
	}
}

// Through the guard: an answer that claims completion is a V3 violation unless
// a supported row backs the same stem.
func TestValidateGrounded_CompletionAudit(t *testing.T) {
	answerFor := map[string]string{
		"finish":  "The designer says it is finished.",
		"complet": "The designer says it is completed.",
		"done":    "The designer says it is done.",
		"ready":   "The designer says it is ready.",
		"deliver": "The designer says it is delivered.",
	}
	for _, r := range completionAudit {
		t.Run(r.reply, func(t *testing.T) {
			stem := r.stem
			if stem == "" {
				// The answer repeats the completion word the reply used, which
				// is the claim the reply must not back.
				stem = "ready"
				if w := completionRE.FindString(r.reply); w != "" {
					if st := completionStem(strings.ToLower(w)); st != "" {
						stem = st
					}
				}
			}
			vs := ValidateGrounded(answerFor[stem], timeFactsFor(r.reply), GroundingContext{})
			if got := containsRule(vs, "V3"); got != (r.stem == "") {
				t.Fatalf("reply %q, answer %q: V3 = %v (%s)", r.reply, answerFor[stem], got, r.why)
			}
		})
	}
}
