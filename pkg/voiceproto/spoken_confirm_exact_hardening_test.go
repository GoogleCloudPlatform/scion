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

import (
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

type exactHardeningCase struct {
	id           string
	category     string // "homograph", "malformed_grouping", "control_pos", "control_pos_intended_reject", "control_neg"
	inOriginal   bool   // true if part of the original 29 defect cases
	mayGroundOut bool   // true if upstream grounding may block readback before transcript injection
	approved     string
	altered      string
	fromTok      string
	toTok        string
	wantAccept   bool
}

func exactHardeningCases() []exactHardeningCase {
	return []exactHardeningCase{
		// --- 22 bidirectional apostrophe homograph defect cases (18 original + 4 reverse) ---
		{id: "AD-33_well_to_well_apos", category: "homograph", inOriginal: true,
			approved: "The nightly rollout went well on the staging cluster today.",
			altered:  "The nightly rollout went we'll on the staging cluster today.",
			fromTok:  "well", toTok: "we'll", wantAccept: false},
		{id: "AD-33_well_apos_to_well", category: "homograph", inOriginal: true,
			approved: "The nightly rollout went we'll on the staging cluster today.",
			altered:  "The nightly rollout went well on the staging cluster today.",
			fromTok:  "we'll", toTok: "well", wantAccept: false},
		{id: "AD-33_curly_well_to_well_apos", category: "homograph", inOriginal: true,
			approved: "The nightly rollout went well on the staging cluster today.",
			altered:  "The nightly rollout went we\u2019ll on the staging cluster today.",
			fromTok:  "well", toTok: "we\u2019ll", wantAccept: false},
		{id: "AD-33_curly_well_apos_to_well", category: "homograph", inOriginal: false,
			approved: "The nightly rollout went we\u2019ll on the staging cluster today.",
			altered:  "The nightly rollout went well on the staging cluster today.",
			fromTok:  "we\u2019ll", toTok: "well", wantAccept: false},
		{id: "AD-39_ID_to_Id", category: "homograph", inOriginal: true,
			approved: "Please check the ID before starting the staging rollout today.",
			altered:  "Please check the I'd before starting the staging rollout today.",
			fromTok:  "ID", toTok: "I'd", wantAccept: false},
		{id: "AD-39_Id_to_ID", category: "homograph", inOriginal: true,
			approved: "Please check the I'd before starting the staging rollout today.",
			altered:  "Please check the ID before starting the staging rollout today.",
			fromTok:  "I'd", toTok: "ID", wantAccept: false},
		{id: "AD-39_dot_ID_to_Id", category: "homograph", inOriginal: true, mayGroundOut: true,
			approved: "Please check the I.D. before starting the staging rollout today.",
			altered:  "Please check the I'd before starting the staging rollout today.",
			fromTok:  "I.D.", toTok: "I'd", wantAccept: false},
		{id: "AD-39_Id_to_dot_ID", category: "homograph", inOriginal: false,
			approved: "Please check the I'd before starting the staging rollout today.",
			altered:  "Please check the I.D. before starting the staging rollout today.",
			fromTok:  "I'd", toTok: "I.D.", wantAccept: false},
		{id: "AD-40_ill_to_Ill", category: "homograph", inOriginal: true,
			approved: "The worker looked ill after the memory spike today.",
			altered:  "The worker looked I'll after the memory spike today.",
			fromTok:  "ill", toTok: "I'll", wantAccept: false},
		{id: "AD-40_Ill_to_ill", category: "homograph", inOriginal: true,
			approved: "The worker looked I'll after the memory spike today.",
			altered:  "The worker looked ill after the memory spike today.",
			fromTok:  "I'll", toTok: "ill", wantAccept: false},
		{id: "AD-38_lets_to_lets_apos", category: "homograph", inOriginal: true,
			approved: "The policy lets operators approve the staging rollout today.",
			altered:  "The policy let's operators approve the staging rollout today.",
			fromTok:  "lets", toTok: "let's", wantAccept: false},
		{id: "AD-38_lets_apos_to_lets", category: "homograph", inOriginal: true,
			approved: "The policy let's operators approve the staging rollout today.",
			altered:  "The policy lets operators approve the staging rollout today.",
			fromTok:  "let's", toTok: "lets", wantAccept: false},
		{id: "AD-24_its_to_its_apos", category: "homograph", inOriginal: true,
			approved: "The cluster renewed its lease before the maintenance window closed today.",
			altered:  "The cluster renewed it's lease before the maintenance window closed today.",
			fromTok:  "its", toTok: "it's", wantAccept: false},
		{id: "AD-24_its_apos_to_its", category: "homograph", inOriginal: true,
			approved: "The cluster renewed it's lease before the maintenance window closed today.",
			altered:  "The cluster renewed its lease before the maintenance window closed today.",
			fromTok:  "it's", toTok: "its", wantAccept: false},
		{id: "AD-35_were_to_were_apos", category: "homograph", inOriginal: true,
			approved: "The archived logs were kept on the staging cluster today.",
			altered:  "The archived logs we're kept on the staging cluster today.",
			fromTok:  "were", toTok: "we're", wantAccept: false},
		{id: "AD-35_were_apos_to_were", category: "homograph", inOriginal: true,
			approved: "The archived logs we're kept on the staging cluster today.",
			altered:  "The archived logs were kept on the staging cluster today.",
			fromTok:  "we're", toTok: "were", wantAccept: false},
		{id: "AD-37_shell_to_shell_apos", category: "homograph", inOriginal: true,
			approved: "The container opened a shell on the staging cluster today.",
			altered:  "The container opened a she'll on the staging cluster today.",
			fromTok:  "shell", toTok: "she'll", wantAccept: false},
		{id: "AD-37_shell_apos_to_shell", category: "homograph", inOriginal: true,
			approved: "The container opened a she'll on the staging cluster today.",
			altered:  "The container opened a shell on the staging cluster today.",
			fromTok:  "she'll", toTok: "shell", wantAccept: false},
		{id: "AD-cant_to_cant_apos", category: "homograph", inOriginal: true,
			approved: "The release notes avoided empty cant during the staging review today.",
			altered:  "The release notes avoided empty can't during the staging review today.",
			fromTok:  "cant", toTok: "can't", wantAccept: false},
		{id: "AD-cant_apos_to_cant", category: "homograph", inOriginal: false,
			approved: "The release notes avoided empty can't during the staging review today.",
			altered:  "The release notes avoided empty cant during the staging review today.",
			fromTok:  "can't", toTok: "cant", wantAccept: false},
		{id: "AD-wont_to_wont_apos", category: "homograph", inOriginal: true,
			approved: "As was their usual wont, the team reviewed the staging logs today.",
			altered:  "As was their usual won't, the team reviewed the staging logs today.",
			fromTok:  "wont", toTok: "won't", wantAccept: false},
		{id: "AD-wont_apos_to_wont", category: "homograph", inOriginal: false,
			approved: "As was their usual won't, the team reviewed the staging logs today.",
			altered:  "As was their usual wont, the team reviewed the staging logs today.",
			fromTok:  "won't", toTok: "wont", wantAccept: false},

		// --- 18 bidirectional malformed digit grouping defect cases (11 original + 7 reverse) ---
		{id: "MG-bare_1_00_to_100", category: "malformed_grouping", inOriginal: true,
			approved: "1,00", altered: "one hundred",
			fromTok: "1,00", toTok: "one hundred", wantAccept: false},
		{id: "MG-bare_100_to_1_00", category: "malformed_grouping", inOriginal: false,
			approved: "one hundred", altered: "1,00",
			fromTok: "one hundred", toTok: "1,00", wantAccept: false},
		{id: "MG-1_00_to_one_hundred", category: "malformed_grouping", inOriginal: true,
			approved: "The quota limit is 1,00 requests per minute.",
			altered:  "The quota limit is one hundred requests per minute.",
			fromTok:  "1,00", toTok: "one hundred", wantAccept: false},
		{id: "MG-one_hundred_to_1_00", category: "malformed_grouping", inOriginal: true,
			approved: "The quota limit is one hundred requests per minute.",
			altered:  "The quota limit is 1,00 requests per minute.",
			fromTok:  "one hundred", toTok: "1,00", wantAccept: false},
		{id: "MG-10000_to_ten_thousand", category: "malformed_grouping", inOriginal: true,
			approved: "The batch size is 1,0000 records today.",
			altered:  "The batch size is ten thousand records today.",
			fromTok:  "1,0000", toTok: "ten thousand", wantAccept: false},
		{id: "MG-ten_thousand_to_1_0000", category: "malformed_grouping", inOriginal: true,
			approved: "The batch size is ten thousand records today.",
			altered:  "The batch size is 1,0000 records today.",
			fromTok:  "ten thousand", toTok: "1,0000", wantAccept: false},
		{id: "MG-10000_to_10000", category: "malformed_grouping", inOriginal: true,
			approved: "The batch size is 1,0000 records today.",
			altered:  "The batch size is 10000 records today.",
			fromTok:  "1,0000", toTok: "10000", wantAccept: false},
		{id: "MG-10000_rev_10000_to_1_0000", category: "malformed_grouping", inOriginal: false,
			approved: "The batch size is 10000 records today.",
			altered:  "The batch size is 1,0000 records today.",
			fromTok:  "10000", toTok: "1,0000", wantAccept: false},
		{id: "MG-1_2_to_twelve", category: "malformed_grouping", inOriginal: true,
			approved: "The latency threshold is 1,2 seconds today.",
			altered:  "The latency threshold is twelve seconds today.",
			fromTok:  "1,2", toTok: "twelve", wantAccept: false},
		{id: "MG-twelve_to_1_2", category: "malformed_grouping", inOriginal: false,
			approved: "The latency threshold is twelve seconds today.",
			altered:  "The latency threshold is 1,2 seconds today.",
			fromTok:  "twelve", toTok: "1,2", wantAccept: false},
		{id: "MG-0_125_to_0125", category: "malformed_grouping", inOriginal: true,
			approved: "The weight is 0,125 units today.",
			altered:  "The weight is 0125 units today.",
			fromTok:  "0,125", toTok: "0125", wantAccept: false},
		{id: "MG-0125_to_0_125", category: "malformed_grouping", inOriginal: false,
			approved: "The weight is 0125 units today.",
			altered:  "The weight is 0,125 units today.",
			fromTok:  "0125", toTok: "0,125", wantAccept: false},
		{id: "MG-0_125_to_125_words", category: "malformed_grouping", inOriginal: true,
			approved: "The weight is 0,125 units today.",
			altered:  "The weight is one hundred twenty five units today.",
			fromTok:  "0,125", toTok: "one hundred twenty five", wantAccept: false},
		{id: "MG-125_words_to_0_125", category: "malformed_grouping", inOriginal: false,
			approved: "The weight is one hundred twenty five units today.",
			altered:  "The weight is 0,125 units today.",
			fromTok:  "one hundred twenty five", toTok: "0,125", wantAccept: false},
		{id: "MG-1234_567_to_1234567", category: "malformed_grouping", inOriginal: true,
			approved: "The count is 1234,567 items today.",
			altered:  "The count is 1234567 items today.",
			fromTok:  "1234,567", toTok: "1234567", wantAccept: false},
		{id: "MG-1234567_to_1234_567", category: "malformed_grouping", inOriginal: false,
			approved: "The count is 1234567 items today.",
			altered:  "The count is 1234,567 items today.",
			fromTok:  "1234567", toTok: "1234,567", wantAccept: false},
		{id: "MG-12_34_to_1234", category: "malformed_grouping", inOriginal: true,
			approved: "The total is 12,34 units today.",
			altered:  "The total is 1234 units today.",
			fromTok:  "12,34", toTok: "1234", wantAccept: false},
		{id: "MG-1234_to_12_34", category: "malformed_grouping", inOriginal: false,
			approved: "The total is 1234 units today.",
			altered:  "The total is 12,34 units today.",
			fromTok:  "1234", toTok: "12,34", wantAccept: false},
		{id: "MG-double_comma_prefix_fwd", category: "malformed_grouping", inOriginal: false,
			approved: "The estimate is 1,000,,234 units for the staging rollout today.",
			altered:  "The estimate is 1000,,234 units for the staging rollout today.",
			fromTok:  "1,000,,234", toTok: "1000,,234", wantAccept: false},
		{id: "MG-double_comma_prefix_rev", category: "malformed_grouping", inOriginal: false,
			approved: "The estimate is 1000,,234 units for the staging rollout today.",
			altered:  "The estimate is 1,000,,234 units for the staging rollout today.",
			fromTok:  "1000,,234", toTok: "1,000,,234", wantAccept: false},
		{id: "MG-double_comma_suffix_fwd", category: "malformed_grouping", inOriginal: false,
			approved: "The estimate is 1,,234,567 units for the staging rollout today.",
			altered:  "The estimate is 1,,234567 units for the staging rollout today.",
			fromTok:  "1,,234,567", toTok: "1,,234567", wantAccept: false},
		{id: "MG-double_comma_suffix_rev", category: "malformed_grouping", inOriginal: false,
			approved: "The estimate is 1,,234567 units for the staging rollout today.",
			altered:  "The estimate is 1,,234,567 units for the staging rollout today.",
			fromTok:  "1,,234567", toTok: "1,,234,567", wantAccept: false},
		{id: "MG-numeric_dot_1..5_fwd", category: "malformed_grouping", inOriginal: false, mayGroundOut: true,
			approved: "The estimate is 1..5 units for the staging rollout today.",
			altered:  "The estimate is 1 5 units for the staging rollout today.",
			fromTok:  "1..5", toTok: "1 5", wantAccept: false},
		{id: "MG-numeric_dot_1..5_rev", category: "malformed_grouping", inOriginal: false, mayGroundOut: true,
			approved: "The estimate is 1 5 units for the staging rollout today.",
			altered:  "The estimate is 1..5 units for the staging rollout today.",
			fromTok:  "1 5", toTok: "1..5", wantAccept: false},
		{id: "MG-bare_dot_..5_fwd", category: "malformed_grouping", inOriginal: false, mayGroundOut: true,
			approved: "The estimate is ..5 units for the staging rollout today.",
			altered:  "The estimate is 5 units for the staging rollout today.",
			fromTok:  "..5", toTok: "5", wantAccept: false},
		{id: "MG-bare_dot_..5_rev", category: "malformed_grouping", inOriginal: false,
			approved: "The estimate is 5 units for the staging rollout today.",
			altered:  "The estimate is ..5 units for the staging rollout today.",
			fromTok:  "5", toTok: "..5", wantAccept: false},
		{id: "MG-numeric_dot_1..1000_fwd", category: "malformed_grouping", inOriginal: false, mayGroundOut: true,
			approved: "The estimate is 1..1,000 units for the staging rollout today.",
			altered:  "The estimate is 1 1000 units for the staging rollout today.",
			fromTok:  "1..1,000", toTok: "1 1000", wantAccept: false},
		{id: "MG-numeric_dot_1..1000_rev", category: "malformed_grouping", inOriginal: false, mayGroundOut: true,
			approved: "The estimate is 1 1000 units for the staging rollout today.",
			altered:  "The estimate is 1..1,000 units for the staging rollout today.",
			fromTok:  "1 1000", toTok: "1..1,000", wantAccept: false},
		{id: "MG-numeric_dot_1...5_fwd", category: "malformed_grouping", inOriginal: false, mayGroundOut: true,
			approved: "The estimate is 1...5 units for the staging rollout today.",
			altered:  "The estimate is 1 5 units for the staging rollout today.",
			fromTok:  "1...5", toTok: "1 5", wantAccept: false},
		{id: "MG-numeric_dot_1...5_rev", category: "malformed_grouping", inOriginal: false, mayGroundOut: true,
			approved: "The estimate is 1 5 units for the staging rollout today.",
			altered:  "The estimate is 1...5 units for the staging rollout today.",
			fromTok:  "1 5", toTok: "1...5", wantAccept: false},

		// --- 10 preserved positive controls ---
		{id: "CTL-pos-verbatim", category: "control_pos",
			approved: "The nightly rollout went well on the staging cluster today.",
			altered:  "The nightly rollout went well on the staging cluster today.",
			fromTok:  "", toTok: "", wantAccept: true},
		{id: "CTL-pos-valid-thousands-digits", category: "control_pos",
			approved: "The quota limit is 1,000 requests per minute.",
			altered:  "The quota limit is 1000 requests per minute.",
			fromTok:  "1,000", toTok: "1000", wantAccept: true},
		{id: "CTL-pos-valid-thousands-millions", category: "control_pos",
			approved: "The count is 1,234,567 items today.",
			altered:  "The count is 1234567 items today.",
			fromTok:  "1,234,567", toTok: "1234567", wantAccept: true},
		{id: "CTL-pos-valid-thousands-decimal", category: "control_pos",
			approved: "The balance is 1,000.50 units today.",
			altered:  "The balance is 1000.50 units today.",
			fromTok:  "1,000.50", toTok: "1000.50", wantAccept: true},
		{id: "CTL-pos-apos-typo-well", category: "control_pos",
			approved: "We'll deploy the staging cluster today.",
			altered:  "We\u2019ll deploy the staging cluster today.",
			fromTok:  "We'll", toTok: "We\u2019ll", wantAccept: true},
		{id: "CTL-pos-apos-typo-its", category: "control_pos",
			approved: "It's ready for the staging cluster today.",
			altered:  "It\u2019s ready for the staging cluster today.",
			fromTok:  "It's", toTok: "It\u2019s", wantAccept: true},
		{id: "CTL-pos-apos-typo-cant", category: "control_pos",
			approved: "The job can't deploy to production today.",
			altered:  "The job can\u2019t deploy to production today.",
			fromTok:  "can't", toTok: "can\u2019t", wantAccept: true},
		{id: "CTL-pos-apos-typo-theyve", category: "control_pos",
			approved: "They've finished the staging rollout today.",
			altered:  "They\u2019ve finished the staging rollout today.",
			fromTok:  "They've", toTok: "They\u2019ve", wantAccept: true},
		{id: "CTL-pos-identical-malformed-1_00", category: "control_pos",
			approved: "The quota limit is 1,00 requests per minute.",
			altered:  "The quota limit is 1,00 requests per minute.",
			fromTok:  "", toTok: "", wantAccept: true},
		{id: "CTL-pos-identical-malformed-0_125", category: "control_pos",
			approved: "The weight is 0,125 units today.",
			altered:  "The weight is 0,125 units today.",
			fromTok:  "", toTok: "", wantAccept: true},

		// --- 1 intended control_pos rejection (foldNumbers omits "thousand") ---
		{id: "CTL-pos-valid-thousands-words", category: "control_pos_intended_reject",
			approved: "The quota limit is 1,000 requests per minute.",
			altered:  "The quota limit is one thousand requests per minute.",
			fromTok:  "1,000", toTok: "one thousand", wantAccept: false},

		// --- 2 negative controls ---
		{id: "CTL-neg-altered-word", category: "control_neg",
			approved: "The nightly rollout went well on the staging cluster today.",
			altered:  "The nightly rollout went poorly on the staging cluster today.",
			fromTok:  "well", toTok: "poorly", wantAccept: false},
		{id: "CTL-neg-altered-number", category: "control_neg",
			approved: "The quota limit is 1,000 requests per minute.",
			altered:  "The quota limit is two thousand requests per minute.",
			fromTok:  "1,000", toTok: "two thousand", wantAccept: false},
	}
}

func TestSpokenConfirm_ExactVerifierHardening(t *testing.T) {
	for _, tc := range exactHardeningCases() {
		t.Run(tc.id, func(t *testing.T) {
			// Direct verifier check.
			exactReason := speech.VerifyExactTranscript(tc.approved, tc.altered)
			exactOK := exactReason == speech.VerifyOK
			if exactOK != tc.wantAccept {
				t.Errorf("VerifyExactTranscript(%q, %q) = %v (%q), want accept=%v",
					tc.approved, tc.altered, exactOK, exactReason, tc.wantAccept)
			}

			// Guarded spoken send-confirmation (session_spoken_confirm.go, spoken.ModeOn).
			h := newSpokenHarness(t, true, spoken.ModeOn)
			applied := 0
			h.prov.transcript = func(s string) string {
				if !strings.Contains(s, SpokenInstructionsText) {
					return s
				}
				if tc.fromTok == "" {
					return s
				}
				if strings.Contains(s, tc.fromTok) {
					applied++
				}
				return strings.Replace(s, tc.fromTok, tc.toTok, 1)
			}

			h.say(spokenSendPlan("Tell Scout in Atlas "+tc.approved, true, "scout", "atlas", tc.approved))
			expectedBody := strings.TrimRight(tc.approved, ".")
			msgs := h.sess.OutboundMessages()
			readbackCaption := false
			starts := 0
			for _, m := range msgs {
				switch v := m.(type) {
				case CaptionUpdateMessage:
					if v.Speaker == CaptionSpeakerAssistant && strings.Contains(v.Text, expectedBody) {
						readbackCaption = true
					}
				case PlaybackStartMessage:
					starts++
				}
			}
			frames := len(h.sess.OutboundFrames())
			pending := h.sess.SpokenPending()
			spokenText := ""
			if starts > 0 {
				spokenText = h.playOut()
			}
			readbackPlayed := strings.Contains(spokenText, expectedBody)
			readbackFrames := 0
			if readbackPlayed {
				readbackFrames = frames
			}
			countersAfterReadback := h.sess.SpokenCounters()

			h.afterEchoGuard()
			h.say(spokenEvidencePlan("send it", true))
			credit := h.sent()
			countersAfterConfirm := h.sess.SpokenCounters()

			// Cases like "I.D." or numeric dot runs ("1..5", "..5", "1..1,000",
			// "1...5") may be blocked upstream by grounding before readback synthesis.
			if tc.mayGroundOut && !tc.wantAccept && applied == 0 {
				if readbackFrames != 0 || countersAfterReadback.WindowsOpened != 0 || credit != 0 || countersAfterConfirm.ConfirmedSends != 0 || pending || readbackPlayed || readbackCaption {
					t.Fatalf("%s: unexpected frames/window/dispatch when upstream blocked: frames=%d win=%d credit=%d confirmed=%d pending=%v played=%v caption=%v",
						tc.id, readbackFrames, countersAfterReadback.WindowsOpened, credit, countersAfterConfirm.ConfirmedSends, pending, readbackPlayed, readbackCaption)
				}
				return
			}
			if tc.fromTok != "" && applied != 1 {
				t.Fatalf("%s: scripted transcript applied %d times, want 1", tc.id, applied)
			}
			if tc.wantAccept {
				if !pending || !readbackPlayed || readbackFrames == 0 {
					t.Fatalf("%s: expected readback to play; pending=%v played=%q frames=%d", tc.id, pending, spokenText, readbackFrames)
				}
				if countersAfterReadback.WindowsOpened != 1 {
					t.Fatalf("%s: WindowsOpened = %d, want 1", tc.id, countersAfterReadback.WindowsOpened)
				}
				if credit != 1 || countersAfterConfirm.ConfirmedSends != 1 {
					t.Fatalf("%s: dispatched=%d confirmed=%d, want 1/1", tc.id, credit, countersAfterConfirm.ConfirmedSends)
				}
			} else {
				if readbackFrames != 0 || countersAfterReadback.WindowsOpened != 0 || credit != 0 || countersAfterConfirm.ConfirmedSends != 0 || pending || readbackPlayed || readbackCaption {
					t.Fatalf("%s: defect leaked! frames=%d windows=%d dispatched=%d confirmed=%d pending=%v played=%v caption=%v",
						tc.id, readbackFrames, countersAfterReadback.WindowsOpened, credit, countersAfterConfirm.ConfirmedSends, pending, readbackPlayed, readbackCaption)
				}
				if spokenText != SpokenReadbackUnavailableText {
					t.Fatalf("%s: spoken=%q, want %q", tc.id, spokenText, SpokenReadbackUnavailableText)
				}
			}
		})
	}
}
