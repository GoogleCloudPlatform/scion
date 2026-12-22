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
		{"spaced recipient stays strict", acc, "Sent to voice mode pm in project my-proj.", InvariantReasonLabelSeparatorMismatch},
		{"spaced project stays strict", acc, "Sent to voice-mode-pm in project my proj.", InvariantReasonLabelSeparatorMismatch},
		{"spaced both stays strict", acc, "Sent to voice mode pm in project my proj", InvariantReasonLabelSeparatorMismatch},
		{"spaced recipient no project", accNoProj, "Sent to voice mode pm.", InvariantReasonLabelSeparatorMismatch},
		{"spaced recipient with wrong project", acc, "Sent to voice mode pm in project other.", InvariantReasonRecipientMismatch},
		{"spaced with wrong recipient", acc, "Sent to voice mode xx in project my proj.", InvariantReasonRecipientMismatch},
		{"punctuation difference", acc, "Sent to voice-mode-pm, in project my-proj.", InvariantReasonNonCanonicalText},
		{"punctuation stripped label", acc, "Sent to voicemodepm in project myproj.", InvariantReasonRecipientMismatch},
		{"wrong recipient", acc, "Sent to other-agent in project my-proj.", InvariantReasonRecipientMismatch},
		{"wrong project", acc, "Sent to voice-mode-pm in project other.", InvariantReasonProjectMismatch},
		{"project omitted", acc, "Sent to voice-mode-pm.", InvariantReasonProjectMismatch},
		{"project added", accNoProj, "Sent to voice-mode-pm in project my-proj.", InvariantReasonProjectMismatch},
		{"friendly named receipt", acc, "Okay, sent to voice-mode-pm in project my-proj.", ""},
		{"split comma", acc, "Okay , I sent it .", ""},
		{"split apostrophe", acc, "Got it . I ’ ve sent your message.", ""},
		{"split unsafe", acc, "Okay , I ’ ve sent it to someone else.", InvariantReasonNonCanonicalText},
		{"brief", acc, "Sent it!", ""},
		{"casual", acc, "Okay, I sent it.", ""},
		{"casual two sentences", acc, "Got it. I sent your message!", ""},
		{"contraction", acc, "Sure, I’ve sent it.", ""},
		{"no recipient", mk(voiceproto.ToolOutcomeAccepted, "", ""), "I sent it.", InvariantReasonNonCanonicalText},
		{"unverified", acc, "Got it.", InvariantReasonNonCanonicalText},
		{"denied casual", mk(voiceproto.ToolOutcomeDenied, "x", ""), "Okay, I sent it.", InvariantReasonNonCanonicalText},
		{"unknown casual", mk(voiceproto.ToolOutcomeUnknown, "x", ""), "I sent it.", InvariantReasonNonCanonicalText},
		{"ambiguous casual", mk(voiceproto.ToolOutcomeAmbiguous, "", ""), "Sent it!", InvariantReasonNonCanonicalText},
		{"casual wrong recipient", acc, "Okay, sent to other in project my-proj.", InvariantReasonNonCanonicalText},
		{"extra action", acc, "I sent it and closed the issue.", InvariantReasonNonCanonicalText},
		{"quoted body", acc, "I sent it. The lantern is violet.", InvariantReasonNonCanonicalText},
		{"extra question", acc, "Sent it. Anything else?", InvariantReasonNonCanonicalText},
		{"extra claim", acc, "Sent to voice-mode-pm in project my-proj and they read it.", InvariantReasonNonCanonicalText},
		{"altered outcome", acc, "Cannot send to voice-mode-pm: permission denied.", InvariantReasonNonCanonicalText},
		{"denied ok", mk(voiceproto.ToolOutcomeDenied, "x", ""), "Cannot send to x: permission denied.", ""},
		{"denied paraphrase", mk(voiceproto.ToolOutcomeDenied, "x", ""), "Sorry, no.", InvariantReasonNonCanonicalText},
		{"unknown paraphrase", mk(voiceproto.ToolOutcomeUnknown, "x", ""), "It was sent.", InvariantReasonNonCanonicalText},
		{"ambiguous paraphrase", mk(voiceproto.ToolOutcomeAmbiguous, "", ""), "Sent to a.", InvariantReasonNonCanonicalText},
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

func TestSpokenRecipientRequiresUniqueDirectoryTarget(t *testing.T) {
	r := voiceproto.ToolResultMessage{Outcome: voiceproto.ToolOutcomeAccepted, Recipient: "voice-mode-designer", Project: "scion"}
	target := voiceproto.DirectoryAgent{AgentID: r.Recipient, Project: r.Project, Allowed: true}
	dir := []voiceproto.DirectoryAgent{target}
	for _, s := range []string{
		"I sent your message to the voice mode designer agent.",
		"I sent your message to the voice mode designer.",
		"Okay, sent to voice-mode-designer.",
		"I've sent it to voice mode designer.",
		"Sent to the voice-mode-designer.",
		"Sent to voice-mode-designer agent.",
		"Sent to the voice_mode_designer agent.",
	} {
		if got, reason := enforceReceiptWithDirectory(r, s, dir); reason != "" || got != s {
			t.Errorf("rejected %q", s)
		}
	}
	for _, s := range []string{"I sent it to the designer.", "Sent to voice mode designer in other.", "Sent to voice mode designer and they saw it.", "Sent to voice mode designer?"} {
		if matchSpokenRecipient(r, s, dir) {
			t.Errorf("allowed %q", s)
		}
	}
	const text = "I sent your message to the voice mode designer."
	for _, ambiguous := range [][]voiceproto.DirectoryAgent{
		nil, {target, target}, {{AgentID: r.Recipient, Project: "other", Allowed: true}},
		{target, {AgentID: "voice_mode_designer", Project: "other", Allowed: true}},
		{target, {AgentID: "voice-mode-designer-agent", Project: "scion", Allowed: true}},
		{target, {AgentID: "the-voice-mode-designer", Project: "scion", Allowed: true}},
		{target, {AgentID: "other", DisplayName: "Voice Mode Designer", Allowed: true}},
		{{AgentID: r.Recipient, Project: r.Project, Allowed: false}},
	} {
		if matchSpokenRecipient(r, text, ambiguous) {
			t.Errorf("allowed with directory %+v", ambiguous)
		}
	}
	r.Outcome = voiceproto.ToolOutcomeDenied
	if matchSpokenRecipient(r, text, dir) {
		t.Fatal("denied send was confirmed")
	}
}
