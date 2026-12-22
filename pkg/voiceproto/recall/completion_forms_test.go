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

// completionReplies are cited replies of every shape the completion audit
// covers: stated completion, estimates, failures, negations, questions and
// negative pronouns. S1 supports a completion claim from none of them.
var completionReplies = []string{
	"I have finished the report.",
	"I've finished the report.",
	"I finished the report.",
	"We completed the migration.",
	"I have completed the review.",
	"Done!",
	"Done.",
	"Finished.",
	"All done.",
	"Work is complete.",
	"The work is done.",
	"The report is finished.",
	"It's done.",
	"It is ready.",
	"The build has been completed.",
	"The package was delivered.",
	"I finished the report. I will send it tomorrow.",
	"I will notify you as soon as the report is finished.",
	"I'll let you know as soon as the report is finished.",
	"After the review is done, I will send it.",
	"I cannot finish this without the key.",
	"I have never finished this kind of task.",
	"Unable to complete the task, blocked on access.",
	"Failed to complete the build.",
	"Is the draft ready for review?",
	"I'd say it's ready in about an hour",
	"Completion is expected at 3 pm.",
	"ETA for completion is 3pm.",
	"Estimated delivery: 3pm.",
	"It's done, shipped at two.",
	"I finished the report by three.",
	"I finished the report yesterday.",
	"The report should be done.",
	"The report will be ready.",
	"The report might be finished.",
	"The report is almost done.",
	"The report is not done.",
	"The report isn't finished.",
	"It is not yet ready.",
	"If the build is complete I will ship.",
	"When the review is done we ship.",
	"Once it is finished I will tell you.",
	"I hope it is done.",
	"Do you think it is finished",
	"Is it done?",
	"What is done?",
	"The report is ready for review.",
	"The report is finished and I will send it tomorrow.",
	"Done, thanks.",
	"I finished the report and failed to send it.",
	"Pending: report finished review",
	"No, it is not complete.",
	"Still working, nearly done.",
	"The task cannot be completed.",
	"Target completion is Friday.",
	"Planning to finish.",
	"I want it done.",
	"Let me know when it is done.",
	"Nothing is done.",
	"Nothing's done.",
	"Nobody is done.",
	"Neither is done.",
	"None is finished.",
	"The first half is done.",
	"Phase one is done.",
}

func TestValidateGrounded_CompletionClaimIsNeverSupported(t *testing.T) {
	answers := []string{
		"The designer says it is finished.",
		"The designer says it is completed.",
		"The designer says it is done.",
		"The designer says it is ready.",
		"The designer says it is delivered.",
		"The designer reports completion.",
	}
	for _, reply := range completionReplies {
		for _, answer := range answers {
			vs := ValidateGrounded(answer, timeFactsFor(reply), GroundingContext{})
			if !containsRule(vs, "V3") {
				t.Errorf("reply %q must not support %q, got %v", reply, answer, vs)
			}
		}
	}
}

// A reply that states completion can still be reported without claiming it.
func TestValidateGrounded_ReplyWithoutCompletionClaimIsFine(t *testing.T) {
	vs := ValidateGrounded("The designer replied.", timeFactsFor("I have finished the report."), GroundingContext{})
	if len(vs) != 0 {
		t.Fatalf("got %v, want none", vs)
	}
}
