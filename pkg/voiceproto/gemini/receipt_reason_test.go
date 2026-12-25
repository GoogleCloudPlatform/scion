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

package gemini

import (
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestEnforceReceiptInvariantReason(t *testing.T) {
	mk := func(outcome voiceproto.ToolOutcome, recip, proj string) voiceproto.ToolResultMessage {
		return voiceproto.ToolResultMessage{Outcome: outcome, Recipient: recip, Project: proj, Reason: "permission denied",
			Candidates: []voiceproto.RecipientCandidate{{AgentID: "a", Project: "p"}, {AgentID: "b", Project: "p"}}}
	}
	acc := mk(voiceproto.ToolOutcomeAccepted, "voice-mode-pm", "my-proj")
	accNoProj := mk(voiceproto.ToolOutcomeAccepted, "voice-mode-pm", "")
	tests := []struct {
		name string
		r    voiceproto.ToolResultMessage
		text string
		want InvariantReason
	}{
		{"exact accepted", acc, "Sent to voice-mode-pm in project my-proj.", ""},
		{"exact accepted no project", accNoProj, "Sent to voice-mode-pm.", ""},
		{"empty", acc, "", InvariantReasonEmptyTranscript},
		{"whitespace only", acc, "   ", InvariantReasonEmptyTranscript},
		{"spaced labels accepted", acc, "Sent to voice mode pm in project my proj.", ""},
		{"project omitted accepted", acc, "Sent to voice-mode-pm.", ""},
		{"project not in receipt but named", accNoProj, "Sent to voice-mode-pm in project my-proj.", InvariantReasonProjectMismatch},
		{"wrong recipient", acc, "Sent to other-agent in project my-proj.", InvariantReasonRecipientMismatch},
		{"wrong project", acc, "Sent to voice-mode-pm in project other.", InvariantReasonProjectMismatch},
		{"unnamed target accepted", acc, "Okay , I ’ ve sent it to someone else.", ""},
		{"unverified ack accepted", acc, "Got it.", ""},
		{"no recipient accepted", mk(voiceproto.ToolOutcomeAccepted, "", ""), "I sent it.", ""},
		{"extra question accepted", acc, "Sent it. Anything else?", ""},
		{"read claim", acc, "Sent to voice-mode-pm in project my-proj and they read it.", InvariantReasonFalseOutcomeClaim},
		{"altered outcome", acc, "Cannot send to voice-mode-pm: permission denied.", InvariantReasonFalseOutcomeClaim},
		{"friendly named receipt", acc, "Okay, sent to voice-mode-pm in project my-proj.", ""},
		{"split comma", acc, "Okay , I sent it .", ""},
		{"split apostrophe", acc, "Got it . I ’ ve sent your message.", ""},
		{"brief", acc, "Sent it!", ""},
		{"casual", acc, "Okay, I sent it.", ""},
		{"casual two sentences", acc, "Got it. I sent your message!", ""},
		{"contraction", acc, "Sure, I’ve sent it.", ""},
		{"denied casual", mk(voiceproto.ToolOutcomeDenied, "x", ""), "Okay, I sent it.", InvariantReasonDeniedNonCanonical},
		{"unknown casual", mk(voiceproto.ToolOutcomeUnknown, "x", ""), "I sent it.", InvariantReasonUnknownNonCanonical},
		{"ambiguous casual", mk(voiceproto.ToolOutcomeAmbiguous, "", ""), "Sent it!", InvariantReasonAmbiguousNonCanonical},
		{"denied ok", mk(voiceproto.ToolOutcomeDenied, "x", ""), "Cannot send to x: permission denied.", ""},
		{"denied paraphrase", mk(voiceproto.ToolOutcomeDenied, "x", ""), "Sorry, no.", InvariantReasonDeniedNonCanonical},
		{"unknown paraphrase", mk(voiceproto.ToolOutcomeUnknown, "x", ""), "It was sent.", InvariantReasonUnknownNonCanonical},
		{"ambiguous paraphrase", mk(voiceproto.ToolOutcomeAmbiguous, "", ""), "Sent to a.", InvariantReasonAmbiguousNonCanonical},
		{"unsupported outcome", mk(voiceproto.ToolOutcome("bogus"), "x", ""), "Sent to x.", InvariantReasonUnsupportedOutcome},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text, got := EnforceReceiptInvariantReason(tc.r, tc.text)
			if got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
			_, overridden := EnforceReceiptInvariant(tc.r, tc.text)
			if overridden != (tc.want != "") {
				t.Fatalf("overridden = %v with reason %q", overridden, tc.want)
			}
			if tc.want != "" && text != canonicalReceiptText(tc.r) {
				t.Fatalf("rejected text must be canonical, got %q", text)
			}
		})
	}
}

func TestReceiptInvariantErrorContentFree(t *testing.T) {
	err := error(&ReceiptInvariantError{Reason: InvariantReasonLabelSeparatorMismatch})
	if !errors.Is(err, ErrReceiptInvariantSuppressed) || !errors.Is(err, ErrSpeechUnavailable) {
		t.Fatal("must unwrap to ErrReceiptInvariantSuppressed")
	}
	if !strings.Contains(err.Error(), "reason=label_separator_mismatch") {
		t.Fatalf("error %q lacks reason", err)
	}
}
