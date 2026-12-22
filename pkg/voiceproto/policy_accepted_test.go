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

package voiceproto

import "testing"

func TestEnforceReceiptInvariantWithDirectory_SameNameDisplayName(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "Reporter", Role: "reporter", Allowed: true},
		{AgentID: "reporter-beta", Project: "beta", DisplayName: "Reporter", Role: "reporter", Allowed: true},
		{AgentID: "designer-beta", Project: "beta", DisplayName: "Designer", Role: "designer", Allowed: true},
	}
	receipt := ToolResultMessage{
		Outcome:   ToolOutcomeAccepted,
		Recipient: "reporter-beta",
		Project:   "beta",
	}

	allowed := []string{
		"Okay, I sent that to Reporter in Beta.",
		"Sent to Reporter in project Beta.",
		"Sent to the Reporter in the Beta project.",
		"Okay, I sent that to reporter-beta in beta.",
		"Got it, sent to the Reporter.",
	}
	for _, s := range allowed {
		got, reason := EnforceReceiptInvariantWithDirectory(receipt, s, dir)
		if reason != "" || got != s {
			t.Errorf("false rejection (%s) of %q", reason, s)
		}
	}

	rejected := []struct {
		text string
		want InvariantReason
	}{
		{"Okay, I sent that to Reporter in Alpha.", InvariantReasonProjectMismatch},
		{"Sent to Reporter in project Alpha.", InvariantReasonProjectMismatch},
		{"Sent to Reporter in the Alpha project.", InvariantReasonProjectMismatch},
		{"Okay, I sent that to reporter-alpha.", InvariantReasonRecipientMismatch},
		{"Okay, I sent that to Designer in Beta.", InvariantReasonRecipientMismatch},
		{"Sent to Reporter in Beta and they read it.", InvariantReasonFalseOutcomeClaim},
	}
	for _, tc := range rejected {
		_, got := EnforceReceiptInvariantWithDirectory(receipt, tc.text, dir)
		if got != tc.want {
			t.Errorf("%q: reason = %q, want %q", tc.text, got, tc.want)
		}
	}
}
