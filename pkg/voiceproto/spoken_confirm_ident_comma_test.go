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
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

type identCommaSpokenCase struct {
	id           string
	group        string
	fromTok      string
	toTok        string
	sentence     string
	wantAccept   bool
	mayGroundOut bool
}

func identCommaSpokenCases() []identCommaSpokenCase {
	const (
		verTpl  = "Please deploy %s to the staging cluster today."
		multTpl = "The scale factor is %s on the staging cluster today."
		repTpl  = "Compare %s on the staging cluster today."
		numTpl  = "The quota limit is %s requests per minute."
		payTpl  = "The invoice amount is %s on the staging account today."
		offTpl  = "The temperature offset is %s degrees on staging today."
		rngTpl  = "The retry window is %s seconds today."
	)
	return []identCommaSpokenCase{
		// --- Changed letter-attached comma forms (must reject in both directions) ---
		{id: "ID-v1_000_to_v1000", group: "reject_ident_ascii", fromTok: "v1,000", toTok: "v1000", sentence: verTpl, wantAccept: false},
		{id: "ID-v1000_to_v1_000", group: "reject_ident_ascii", fromTok: "v1000", toTok: "v1,000", sentence: verTpl, wantAccept: false},
		{id: "ID-1_000x_to_1000x", group: "reject_ident_ascii", fromTok: "1,000x", toTok: "1000x", sentence: multTpl, wantAccept: false},
		{id: "ID-1000x_to_1_000x", group: "reject_ident_ascii", fromTok: "1000x", toTok: "1,000x", sentence: multTpl, wantAccept: false},

		// --- Unicode letter boundaries (both directions) ---
		{id: "UNI-alpha1_000_to_alpha1000", group: "reject_ident_unicode", fromTok: "\u03b11,000", toTok: "\u03b11000", sentence: verTpl, wantAccept: false},
		{id: "UNI-alpha1000_to_alpha1_000", group: "reject_ident_unicode", fromTok: "\u03b11000", toTok: "\u03b11,000", sentence: verTpl, wantAccept: false},
		{id: "UNI-1_000beta_to_1000beta", group: "reject_ident_unicode", fromTok: "1,000\u03b2", toTok: "1000\u03b2", sentence: multTpl, wantAccept: false},
		{id: "UNI-1000beta_to_1_000beta", group: "reject_ident_unicode", fromTok: "1000\u03b2", toTok: "1,000\u03b2", sentence: multTpl, wantAccept: false},

		// --- Multi-group identifiers (both directions) ---
		{id: "MG-v1_234_567_to_v1234567", group: "reject_ident_multigroup", fromTok: "v1,234,567", toTok: "v1234567", sentence: verTpl, wantAccept: false},
		{id: "MG-v1234567_to_v1_234_567", group: "reject_ident_multigroup", fromTok: "v1234567", toTok: "v1,234,567", sentence: verTpl, wantAccept: false},
		{id: "MG-1_234_567x_to_1234567x", group: "reject_ident_multigroup", fromTok: "1,234,567x", toTok: "1234567x", sentence: multTpl, wantAccept: false},
		{id: "MG-1234567x_to_1_234_567x", group: "reject_ident_multigroup", fromTok: "1234567x", toTok: "1,234,567x", sentence: multTpl, wantAccept: false},

		// --- Repeated tokens & swapped positions (both directions) ---
		{id: "REP-v1_000_pair_to_v1000_v1_000", group: "reject_ident_repeated", fromTok: "v1,000 v1,000", toTok: "v1000 v1,000", sentence: repTpl, wantAccept: false},
		{id: "REP-v1000_v1_000_to_v1_000_pair", group: "reject_ident_repeated", fromTok: "v1000 v1,000", toTok: "v1,000 v1,000", sentence: repTpl, wantAccept: false},
		{id: "REP-swapped_v1_000_v1000", group: "reject_ident_repeated", fromTok: "v1,000 v1000", toTok: "v1000 v1,000", sentence: repTpl, wantAccept: false},

		// --- Preserved controls ---
		{id: "CTL-self-v1_000", group: "preserve_ident_self", fromTok: "v1,000", toTok: "v1,000", sentence: verTpl, wantAccept: true},
		{id: "CTL-self-1_000x", group: "preserve_ident_self", fromTok: "1,000x", toTok: "1,000x", sentence: multTpl, wantAccept: true},
		{id: "CTL-valid-1_000_to_1000", group: "preserve_thousands", fromTok: "1,000", toTok: "1000", sentence: numTpl, wantAccept: true},
		{id: "CTL-valid-1000_to_1_000", group: "preserve_thousands", fromTok: "1000", toTok: "1,000", sentence: numTpl, wantAccept: true},
		{id: "CTL-currency-$1_000_to_$1000", group: "preserve_currency", fromTok: "$1,000", toTok: "$1000", sentence: payTpl, wantAccept: true},
		{id: "CTL-sign-neg1_000_to_neg1000", group: "preserve_sign", fromTok: "-1,000", toTok: "-1000", sentence: offTpl, wantAccept: true},
		{id: "CTL-grounding-1dotdot5_to_1_space_dot5", group: "control_grounding", fromTok: "1..5", toTok: "1 .5", sentence: rngTpl, wantAccept: false, mayGroundOut: true},
	}
}

func TestSpokenConfirm_IdentCommaRehearsal(t *testing.T) {
	for _, tc := range identCommaSpokenCases() {
		t.Run(tc.id, func(t *testing.T) {
			approvedSent := fmt.Sprintf(tc.sentence, tc.fromTok)
			alteredSent := fmt.Sprintf(tc.sentence, tc.toTok)

			// 1. Direct verifier check (except grounding control where direct is unchanged allow).
			exactReason := speech.VerifyExactTranscript(approvedSent, alteredSent)
			exactOK := exactReason == speech.VerifyOK
			if !tc.mayGroundOut && exactOK != tc.wantAccept {
				t.Errorf("VerifyExactTranscript(%q, %q) = %v (%q), want accept=%v",
					approvedSent, alteredSent, exactOK, exactReason, tc.wantAccept)
			}

			// 2. Guarded spoken send-confirmation (session_spoken_confirm.go, spoken.ModeOn).
			h := newSpokenHarness(t, true, spoken.ModeOn)
			injectedCalls := 0
			h.prov.transcript = func(s string) string {
				if !strings.Contains(s, SpokenInstructionsText) {
					return s
				}
				if strings.Contains(s, tc.fromTok) {
					injectedCalls++
				}
				if tc.fromTok == tc.toTok {
					return s
				}
				return strings.Replace(s, tc.fromTok, tc.toTok, 1)
			}

			h.say(spokenSendPlan("Tell Scout in Atlas "+approvedSent, true, "scout", "atlas", approvedSent))
			expectedBody := strings.TrimRight(approvedSent, ".")
			msgs := h.sess.OutboundMessages()
			starts := 0
			readbackCaption := false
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
			totalFrames := len(h.sess.OutboundFrames())
			pendingAfterSend := h.sess.SpokenPending()
			spokenText := ""
			if starts > 0 {
				spokenText = h.playOut()
			}
			readbackPlayed := strings.Contains(spokenText, expectedBody)
			limitationPlayed := spokenText == SpokenReadbackUnavailableText
			readbackFrames := 0
			limitationFrames := 0
			if readbackPlayed {
				readbackFrames = totalFrames
			} else if limitationPlayed {
				limitationFrames = totalFrames
			}
			cAfterRB := h.sess.SpokenCounters()

			h.afterEchoGuard()
			h.say(spokenEvidencePlan("send it", true))
			simDispatched := h.sent()
			cAfterConfirm := h.sess.SpokenCounters()

			t.Logf("SPOKEN_REHEARSAL id=%s group=%s from=%q to=%q | direct=%q | injected=%d rb_frames=%d lim_frames=%d windows=%d sim_dispatched=%d confirmed=%d pending=%v",
				tc.id, tc.group, tc.fromTok, tc.toTok, exactReason,
				injectedCalls, readbackFrames, limitationFrames, cAfterRB.WindowsOpened,
				simDispatched, cAfterConfirm.ConfirmedSends, pendingAfterSend)

			if tc.mayGroundOut && injectedCalls == 0 {
				if readbackFrames != 0 || cAfterRB.WindowsOpened != 0 || simDispatched != 0 || cAfterConfirm.ConfirmedSends != 0 || pendingAfterSend || readbackPlayed || readbackCaption {
					t.Fatalf("%s: unexpected leak under upstream grounding block: rb_frames=%d win=%d disp=%d confirmed=%d",
						tc.id, readbackFrames, cAfterRB.WindowsOpened, simDispatched, cAfterConfirm.ConfirmedSends)
				}
				return
			}
			if injectedCalls != 1 {
				t.Fatalf("%s: scripted transcript applied %d times, want 1", tc.id, injectedCalls)
			}
			if tc.wantAccept {
				if !pendingAfterSend || !readbackPlayed || readbackFrames == 0 {
					t.Fatalf("%s: expected readback to play; pending=%v played=%q rb_frames=%d", tc.id, pendingAfterSend, spokenText, readbackFrames)
				}
				if cAfterRB.WindowsOpened != 1 {
					t.Fatalf("%s: WindowsOpened = %d, want 1", tc.id, cAfterRB.WindowsOpened)
				}
				if simDispatched != 1 || cAfterConfirm.ConfirmedSends != 1 {
					t.Fatalf("%s: sim_dispatched=%d confirmed=%d, want 1/1", tc.id, simDispatched, cAfterConfirm.ConfirmedSends)
				}
			} else {
				if readbackFrames != 0 || cAfterRB.WindowsOpened != 0 || simDispatched != 0 || cAfterConfirm.ConfirmedSends != 0 || pendingAfterSend || readbackPlayed || readbackCaption {
					t.Fatalf("%s: defect leaked! rb_frames=%d windows=%d sim_dispatched=%d confirmed=%d pending=%v played=%v caption=%v",
						tc.id, readbackFrames, cAfterRB.WindowsOpened, simDispatched, cAfterConfirm.ConfirmedSends, pendingAfterSend, readbackPlayed, readbackCaption)
				}
				if spokenText != SpokenReadbackUnavailableText {
					t.Fatalf("%s: spoken=%q, want %q", tc.id, spokenText, SpokenReadbackUnavailableText)
				}
			}
		})
	}
}
