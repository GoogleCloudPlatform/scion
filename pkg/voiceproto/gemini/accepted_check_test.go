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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func acceptedReceipt(recipient, project string) voiceproto.ToolResultMessage {
	return voiceproto.ToolResultMessage{Outcome: voiceproto.ToolOutcomeAccepted, Recipient: recipient, Project: project}
}

func TestSystemInstruction_AcceptedSendPrefersVerifiedRecipient(t *testing.T) {
	got := strings.ToLower(buildSystemInstruction(Config{}))
	for _, banned := range []string{
		"do not say the recipient",
		"do not say the recipient, project",
		"the card already shows who it went to",
		"without naming",
	} {
		if strings.Contains(got, banned) {
			t.Errorf("prompt still instructs omitting the recipient: %q", banned)
		}
	}
	for _, want := range []string{"naming the verified recipient", "never read ids", "never claim the recipient read"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestAcceptedConfirmation_NaturalPhrasingsAccepted(t *testing.T) {
	r := acceptedReceipt("voice-mode-designer", "scion")
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "voice-mode-designer", Project: "scion", Allowed: true},
		{AgentID: "voice-mode-pm", Project: "scion", Allowed: true},
	}
	for _, s := range []string{
		"Sent it!",
		"Okay, I sent that over to the voice mode designer.",
		"Sure thing — your message is on its way to voice-mode-designer.",
		"Got it. I let the designer know in the scion project.",
		"All done, passed that along to voice mode designer in project scion.",
		"Alright, I've sent your note to the voice mode designer agent.",
		"I sent it to the designer.",
		"Message sent to the designer. I'll let you know when they answer.",
		"Done. Sent to voice-mode-designer in scion.",
		"Okay, I sent it to them.",
		"Sent! Anything else you'd like me to do?",
		"Sent to voice mode designer.",
		"I sent it to the designer to review.",
		"I told the designer to take a look.",
		"Don't worry, I sent it.",
		"Do not worry, I sent it.",
		"Not to worry, I sent it.",
		"I sent it. I'll let you know when they read it.",
		"I sent it. I'll let you know when they reply.",
		"I sent it. I will let you know once they reply.",
		"Sent to voice mode designer, in project scion.",
	} {
		if got, reason := enforceReceiptWithDirectory(r, s, dir); reason != "" || got != s {
			t.Errorf("false rejection (%s) of %q", reason, s)
		}
	}
}

func TestAcceptedConfirmation_TargetedRejections(t *testing.T) {
	r := acceptedReceipt("voice-mode-designer", "scion")
	dir := []voiceproto.DirectoryAgent{
		{AgentID: "voice-mode-designer", Project: "scion", Allowed: true},
		{AgentID: "voice-mode-pm", Project: "scion", Allowed: true},
		{AgentID: "build-red", Project: "red", Allowed: true},
	}
	cases := []struct {
		text string
		want InvariantReason
	}{
		// False outcome claims.
		{"I couldn't send that to the designer.", InvariantReasonFalseOutcomeClaim},
		{"They replied.", InvariantReasonFalseOutcomeClaim},
		{"I sent it. I'll let you know it failed.", InvariantReasonFalseOutcomeClaim},
		{"I sent it. I'll tell you it was not sent.", InvariantReasonFalseOutcomeClaim},
		{"I sent it. I'll let you know they replied.", InvariantReasonFalseOutcomeClaim},
		{"I sent it. I'll let you know when they reply, but it failed.", InvariantReasonFalseOutcomeClaim},
		{"I sent it. They read it.", InvariantReasonFalseOutcomeClaim},
		{"I sent it, they read it.", InvariantReasonFalseOutcomeClaim},
		{"I sent it and they replied.", InvariantReasonFalseOutcomeClaim},
		{"The message was not sent.", InvariantReasonFalseOutcomeClaim},
		{"Sorry, sending to voice mode designer failed.", InvariantReasonFalseOutcomeClaim},
		{"I queued it for the designer.", InvariantReasonFalseOutcomeClaim},
		{"Okay, I cancelled that message.", InvariantReasonFalseOutcomeClaim},
		{"I canceled it.", InvariantReasonFalseOutcomeClaim},
		{"I recalled your message to the designer.", InvariantReasonFalseOutcomeClaim},
		{"Delivery status is unknown.", InvariantReasonFalseOutcomeClaim},
		{"I was unable to send it.", InvariantReasonFalseOutcomeClaim},
		{"Permission denied for voice-mode-designer.", InvariantReasonFalseOutcomeClaim},
		{"Sent, and the designer has read it.", InvariantReasonFalseOutcomeClaim},
		{"Sent to the designer, who saw it already.", InvariantReasonFalseOutcomeClaim},
		{"Sorry, I couldn't reach the designer.", InvariantReasonFalseOutcomeClaim},
		{"It hasn't gone through.", InvariantReasonFalseOutcomeClaim},
		{"Sent, but it's still pending.", InvariantReasonFalseOutcomeClaim},
		{"Sent but it bounced.", InvariantReasonFalseOutcomeClaim},
		{"They answered already.", InvariantReasonFalseOutcomeClaim},
		{"The designer has confirmed.", InvariantReasonFalseOutcomeClaim},
		// Clear destination conflicts.
		{"Done, I told build-red.", InvariantReasonRecipientMismatch},
		{"Sent, build red.", InvariantReasonRecipientMismatch},
		{"Sent, build red!", InvariantReasonRecipientMismatch},
		{"Sent to the designer and build red.", InvariantReasonRecipientMismatch},
		{"Okay, I sent that to build-red.", InvariantReasonRecipientMismatch},
		{"Sent to the voice mode PM.", InvariantReasonRecipientMismatch},
		{"I passed that along to Bob.", InvariantReasonRecipientMismatch},
		{"Sent to voice-mode-designer in project red.", InvariantReasonProjectMismatch},
		{"Sent to the designer in the red project.", InvariantReasonProjectMismatch},
		{"Okay! Build red has your message.", InvariantReasonRecipientMismatch},
	}
	missed := 0
	for _, tc := range cases {
		_, got := enforceReceiptWithDirectory(r, tc.text, dir)
		if got == "" {
			missed++
			t.Errorf("missed error: accepted %q, want %s", tc.text, tc.want)
		} else if got != tc.want {
			t.Errorf("%q: reason %s, want %s", tc.text, got, tc.want)
		}
	}
	t.Logf("targeted rejection table: %d cases, %d missed errors (false rejections are tracked by the natural-phrasing test)", len(cases), missed)
}

func TestAcceptedConfirmation_NonAcceptedOutcomesStayStrict(t *testing.T) {
	for _, outcome := range []voiceproto.ToolOutcome{voiceproto.ToolOutcomeDenied, voiceproto.ToolOutcomeUnknown} {
		r := voiceproto.ToolResultMessage{Outcome: outcome, Recipient: "x"}
		if _, reason := EnforceReceiptInvariantReason(r, "Okay, I sent that to x."); reason == "" {
			t.Errorf("%s receipt accepted a send confirmation", outcome)
		}
	}
}

func TestAcceptedConfirmation_ReasonIsContentFree(t *testing.T) {
	r := acceptedReceipt("secret-agent", "secret-proj")
	_, reason := EnforceReceiptInvariantReason(r, "Sent to other-person in project secret-proj.")
	for _, leak := range []string{"secret", "other-person"} {
		if strings.Contains(string(reason), leak) {
			t.Fatalf("reason %q leaks content", reason)
		}
	}
}
