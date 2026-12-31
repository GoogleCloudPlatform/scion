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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

type proseFoldCase struct {
	id            string
	group         string
	semanticClass string
	sideA         string
	sideB         string
	wantCandOK    bool // expected VerifyExactTranscript outcome on R3 candidate
}

func proseFoldRehearsalCases() []proseFoldCase {
	return []proseFoldCase{
		// --- Group A: AU-08 Unanchored Prose % / percent (conservative tightening) ---
		{
			id: "AU08-decl-percent-to-sym", group: "au08_percent", semanticClass: "conservative_tightening",
			sideA:      "Check what percent of builds passed on staging today.",
			sideB:      "Check what % of builds passed on staging today.",
			wantCandOK: false,
		},
		{
			id: "AU08-interrog-qmark", group: "au08_percent", semanticClass: "conservative_tightening",
			sideA:      "What percent of builds passed today?",
			sideB:      "What % of builds passed today?",
			wantCandOK: false,
		},
		{
			id: "AU08-prose-noun-percent", group: "au08_percent", semanticClass: "conservative_tightening",
			sideA:      "A high percent of retries succeeded on staging today.",
			sideB:      "A high % of retries succeeded on staging today.",
			wantCandOK: false,
		},

		// --- Group B: Sign Words (minus / negative / - / hyphen / range) ---
		{
			id: "SIGN-neg-vs-minus-meaning", group: "sign_words", semanticClass: "changed_meaning",
			sideA:      "The review feedback was negative on the staging rollout today.",
			sideB:      "The review feedback was minus on the staging rollout today.",
			wantCandOK: false,
		},
		{
			id: "SIGN-neg-vs-dash-prose", group: "sign_words", semanticClass: "changed_meaning",
			sideA:      "The test returned a negative result on staging today.",
			sideB:      "The test returned a - result on staging today.",
			wantCandOK: false,
		},
		{
			id: "SIGN-minus-prep-vs-neg", group: "sign_words", semanticClass: "changed_meaning",
			sideA:      "Send the invoice minus the discount to staging today.",
			sideB:      "Send the invoice negative the discount to staging today.",
			wantCandOK: false,
		},
		{
			id: "SIGN-spaced-dash-vs-minus", group: "sign_words", semanticClass: "changed_meaning",
			sideA:      "The fix - if approved - ships to staging today.",
			sideB:      "The fix minus if approved minus ships to staging today.",
			wantCandOK: false,
		},
		{
			id: "SIGN-range-hyphen-vs-minus", group: "sign_words", semanticClass: "changed_meaning",
			sideA:      "Wait 5-10 minutes before retrying on staging today.",
			sideB:      "Wait 5 minus 10 minutes before retrying on staging today.",
			wantCandOK: false,
		},
		{
			id: "SIGN-word-hyphen-vs-dash", group: "sign_words", semanticClass: "equiv_typo",
			sideA:      "Use a hyphen between the two words today.",
			sideB:      "Use a - between the two words today.",
			wantCandOK: false,
		},
		{
			id: "SIGN-compound-hyphen-vs-space", group: "sign_words", semanticClass: "preserved_pin",
			sideA:      "Ship the well-known fix to staging today.",
			sideB:      "Ship the well known fix to staging today.",
			wantCandOK: true,
		},

		// --- Group C: + / plus in prose ---
		{
			id: "PLUS-noun-advantage-to-sym", group: "plus_prose", semanticClass: "changed_meaning",
			sideA:      "Fast rollback is a big plus for the release team today.",
			sideB:      "Fast rollback is a big + for the release team today.",
			wantCandOK: false,
		},
		{
			id: "PLUS-conjunction-to-sym", group: "plus_prose", semanticClass: "changed_meaning",
			sideA:      "Shipping plus handling is covered for the staging order today.",
			sideB:      "Shipping + handling is covered for the staging order today.",
			wantCandOK: false,
		},

		// --- Group D: dollar/dollars, factorial in prose ---
		{
			id: "DOLLAR-prose-noun-to-sym", group: "other_folded", semanticClass: "changed_meaning",
			sideA:      "The dollar rose against the euro on the market today.",
			sideB:      "The $ rose against the euro on the market today.",
			wantCandOK: false,
		},
		{
			id: "DOLLAR-singular-vs-plural", group: "other_folded", semanticClass: "changed_meaning",
			sideA:      "The dollar rose against the euro on the market today.",
			sideB:      "The dollars rose against the euro on the market today.",
			wantCandOK: false,
		},
		{
			id: "FACT-prefix-not-vs-factorial", group: "other_folded", semanticClass: "changed_meaning",
			sideA:      "Check !flag before starting the staging rollout today.",
			sideB:      "Check factorial flag before starting the staging rollout today.",
			wantCandOK: false,
		},
		{
			id: "FACT-prose-adj-to-bang", group: "other_folded", semanticClass: "changed_meaning",
			sideA:      "Use a factorial algorithm for the staging benchmark today.",
			sideB:      "Use a ! algorithm for the staging benchmark today.",
			wantCandOK: false,
		},

		// --- Group E: Unfolded prose symbols (~, &, =, /) remain rejected ---
		{
			id: "SYM-tilde-approx", group: "unfolded_symbols", semanticClass: "unfolded_reject",
			sideA:      "Latency is ~50 ms on the staging cluster today.",
			sideB:      "Latency is approximately 50 ms on the staging cluster today.",
			wantCandOK: false,
		},
		{
			id: "SYM-amp-and", group: "unfolded_symbols", semanticClass: "unfolded_reject",
			sideA:      "Notify build & release teams on staging today.",
			sideB:      "Notify build and release teams on staging today.",
			wantCandOK: false,
		},
		{
			id: "SYM-eq-equals", group: "unfolded_symbols", semanticClass: "unfolded_reject",
			sideA:      "Set mode = strict on the staging cluster today.",
			sideB:      "Set mode equals strict on the staging cluster today.",
			wantCandOK: false,
		},
		{
			id: "SYM-slash-or", group: "unfolded_symbols", semanticClass: "unfolded_reject",
			sideA:      "Check pass/fail status on the staging cluster today.",
			sideB:      "Check pass or fail status on the staging cluster today.",
			wantCandOK: false,
		},

		// --- Group F: Nearby unrelated number & moved-symbol guards ---
		{
			id: "NEARBY-num-neg-vs-minus", group: "nearby_moved", semanticClass: "changed_meaning",
			sideA:      "All 5 builds had negative feedback on staging today.",
			sideB:      "All 5 builds had minus feedback on staging today.",
			wantCandOK: false,
		},
		{
			id: "NEARBY-num-dollar-vs-dollars", group: "nearby_moved", semanticClass: "changed_meaning",
			sideA:      "After 5 retries the dollar rose on the market today.",
			sideB:      "After 5 retries the dollars rose on the market today.",
			wantCandOK: false,
		},
		{
			id: "MOVED-dollar-prose-vs-amount", group: "nearby_moved", semanticClass: "changed_meaning",
			sideA:      "The dollar cost $5 on staging today.",
			sideB:      "The $ cost 5 dollars on staging today.",
			wantCandOK: false,
		},

		// --- Group G: Preserved numeric & narrow-pin controls + negative controls ---
		{
			id: "CTL-pct-num-pos", group: "controls", semanticClass: "legit_control",
			sideA:      "Set threshold to 5% on the staging cluster today.",
			sideB:      "Set threshold to 5 percent on the staging cluster today.",
			wantCandOK: true,
		},
		{
			id: "CTL-pct-neg-signed", group: "controls", semanticClass: "legit_control",
			sideA:      "Latency changed by -5% on the staging cluster today.",
			sideB:      "Latency changed by minus 5 percent on the staging cluster today.",
			wantCandOK: true,
		},
		{
			id: "CTL-pct-pos-delta", group: "controls", semanticClass: "legit_control",
			sideA:      "Throughput changed by +5% on the staging cluster today.",
			sideB:      "Throughput changed by plus 5 percent on the staging cluster today.",
			wantCandOK: true,
		},
		{
			id: "CTL-signed-neg-unit", group: "controls", semanticClass: "legit_control",
			sideA:      "Set offset to -5 ms on the staging cluster today.",
			sideB:      "Set offset to minus five ms on the staging cluster today.",
			wantCandOK: true,
		},
		{
			id: "CTL-signed-neg-word-negative", group: "controls", semanticClass: "legit_control",
			sideA:      "Set offset to -5 ms on the staging cluster today.",
			sideB:      "Set offset to negative five ms on the staging cluster today.",
			wantCandOK: true,
		},
		{
			id: "CTL-signed-pos-delta-unit", group: "controls", semanticClass: "legit_control",
			sideA:      "Clock skew drifted by +3.2 ms on the staging cluster today.",
			sideB:      "Clock skew drifted by plus 3.2 ms on the staging cluster today.",
			wantCandOK: true,
		},
		{
			id: "CTL-currency-pos", group: "controls", semanticClass: "legit_control",
			sideA:      "Pay $5 for the staging quota today.",
			sideB:      "Pay 5 dollars for the staging quota today.",
			wantCandOK: true,
		},
		{
			id: "CTL-currency-neg-signed", group: "controls", semanticClass: "legit_control",
			sideA:      "Net invoice adjustment was -$12 this cycle.",
			sideB:      "Net invoice adjustment was minus 12 dollars this cycle.",
			wantCandOK: true,
		},
		{
			id: "CTL-currency-pos-signed", group: "controls", semanticClass: "legit_control",
			sideA:      "Net invoice credit was +$5 this cycle.",
			sideB:      "Net invoice credit was plus 5 dollars this cycle.",
			wantCandOK: true,
		},
		{
			id: "CTL-cpp-operator", group: "controls", semanticClass: "legit_control",
			sideA:      "Use C++ for the staging worker today.",
			sideB:      "Use C plus plus for the staging worker today.",
			wantCandOK: true,
		},
		{
			id: "CTL-factorial-num", group: "controls", semanticClass: "legit_control",
			sideA:      "Compute 3! on the staging worker today.",
			sideB:      "Compute 3 factorial on the staging worker today.",
			wantCandOK: true,
		},
		{
			id: "CTL-neg-sign-flip", group: "controls", semanticClass: "neg_control",
			sideA:      "Set offset to -5 ms on the staging cluster today.",
			sideB:      "Set offset to +5 ms on the staging cluster today.",
			wantCandOK: false,
		},
		{
			id: "CTL-neg-sign-drop", group: "controls", semanticClass: "neg_control",
			sideA:      "Set offset to -5 ms on the staging cluster today.",
			sideB:      "Set offset to 5 ms on the staging cluster today.",
			wantCandOK: false,
		},

		// --- Group H: R2 review336 probes & boundary-span / currency-binding guards ---
		{
			id: "R2-row01-curr-migrate-tickets", group: "r2_review336", semanticClass: "changed_meaning",
			sideA:      "Pay 5 dollars, 10 tickets",
			sideB:      "Pay 5, 10 dollars tickets",
			wantCandOK: false,
		},
		{
			id: "R2-row02-curr-migrate-shares", group: "r2_review336", semanticClass: "changed_meaning",
			sideA:      "Pay 5 dollars, 10 shares",
			sideB:      "Pay 5, $10 shares",
			wantCandOK: false,
		},
		{
			id: "R2-row03-curr-bind-preserve", group: "r2_review336", semanticClass: "legit_control",
			sideA:      "Pay $5, 10 shares",
			sideB:      "Pay 5 dollars, 10 shares",
			wantCandOK: true,
		},
		{
			id: "R2-row04-sign-comma-neg-minus", group: "r2_review336", semanticClass: "changed_meaning",
			sideA:      "The feedback was negative, 5 reviews",
			sideB:      "The feedback was minus, 5 reviews",
			wantCandOK: false,
		},
		{
			id: "R2-row05-sign-sent-neg-dash", group: "r2_review336", semanticClass: "changed_meaning",
			sideA:      "The feedback was negative. 5 reviews",
			sideB:      "The feedback was -5 reviews",
			wantCandOK: false,
		},
		{
			id: "R2-row06-cpp-comma", group: "r2_review336", semanticClass: "changed_meaning",
			sideA:      "Use C, plus plus",
			sideB:      "Use C++",
			wantCandOK: false,
		},
		{
			id: "R2-row07-cpp-intact", group: "r2_review336", semanticClass: "legit_control",
			sideA:      "Use C++",
			sideB:      "Use C plus plus",
			wantCandOK: true,
		},
		{
			id: "R2-row08-comma-dollars-vs-pct", group: "r2_review336", semanticClass: "changed_meaning",
			sideA:      "Send 5, dollars rose",
			sideB:      "Send 5% dollars rose",
			wantCandOK: false,
		},
		{
			id: "R2-row09-fact-comma", group: "r2_review336", semanticClass: "changed_meaning",
			sideA:      "5, factorial test",
			sideB:      "5! test",
			wantCandOK: false,
		},
		{
			id: "R2-row10-pct-comma", group: "r2_review336", semanticClass: "changed_meaning",
			sideA:      "Use 5, percent complete",
			sideB:      "Use 5% complete",
			wantCandOK: false,
		},
		{
			id: "R2-curr-adjacent-no-comma", group: "r2_boundaries", semanticClass: "changed_meaning",
			sideA:      "Pay 5 dollars 10 shares",
			sideB:      "Pay 5 $10 shares",
			wantCandOK: false,
		},
		{
			id: "R2-sign-lf-break", group: "r2_boundaries", semanticClass: "changed_meaning",
			sideA:      "The feedback was negative\n5 reviews",
			sideB:      "The feedback was -5 reviews",
			wantCandOK: false,
		},
		{
			id: "R2-pct-crlf-break", group: "r2_boundaries", semanticClass: "changed_meaning",
			sideA:      "Use 5\r\npercent complete",
			sideB:      "Use 5% complete",
			wantCandOK: false,
		},
		{
			id: "R2-prose-punct-away-from-fold", group: "r2_boundaries", semanticClass: "legit_control",
			sideA:      "Pay $5, then deploy.",
			sideB:      "Pay 5 dollars then deploy",
			wantCandOK: true,
		},

		// --- Group I: R3 single-hyphen numeric compound probes & boundary controls ---
		{
			id: "R3-cmp01-curr-hyphen", group: "r3_compound", semanticClass: "legit_control",
			sideA:      "Pay $25",
			sideB:      "Pay twenty-five dollars",
			wantCandOK: true,
		},
		{
			id: "R3-cmp02-signed-pct-hyphen", group: "r3_compound", semanticClass: "legit_control",
			sideA:      "Change by -25%",
			sideB:      "Change by minus twenty-five percent",
			wantCandOK: true,
		},
		{
			id: "R3-cmp03-bare-hyphen", group: "r3_compound", semanticClass: "legit_control",
			sideA:      "Send 21",
			sideB:      "Send twenty-one",
			wantCandOK: true,
		},
		{
			id: "R3-cmp04-curr-spaced", group: "r3_compound", semanticClass: "legit_control",
			sideA:      "Pay $25",
			sideB:      "Pay twenty five dollars",
			wantCandOK: true,
		},
		{
			id: "R3-cmp05-split-20-5", group: "r3_compound", semanticClass: "changed_meaning",
			sideA:      "Use 20 5",
			sideB:      "Use twenty-five",
			wantCandOK: false,
		},
		{
			id: "R3-cmp06-comma-split", group: "r3_compound", semanticClass: "changed_meaning",
			sideA:      "Pay $25",
			sideB:      "Pay twenty, five dollars",
			wantCandOK: false,
		},
		{
			id: "R3-cmp07-well-known", group: "r3_compound", semanticClass: "preserved_pin",
			sideA:      "Use a well-known fix",
			sideB:      "Use a well known fix",
			wantCandOK: true,
		},
		{
			id: "R3-cmp-repeated-curr", group: "r3_compound", semanticClass: "legit_control",
			sideA:      "Pay $25, $35 today.",
			sideB:      "Pay twenty-five dollars, thirty-five dollars today.",
			wantCandOK: true,
		},
		{
			id: "R3-cmp-signed-curr", group: "r3_compound", semanticClass: "legit_control",
			sideA:      "Net invoice adjustment was -$25 this cycle.",
			sideB:      "Net invoice adjustment was minus twenty-five dollars this cycle.",
			wantCandOK: true,
		},
		{
			id: "R3-cmp-hyphen-unit-reject", group: "r3_compound", semanticClass: "changed_meaning",
			sideA:      "Change by -25% today.",
			sideB:      "Change by minus twenty-five-percent today.",
			wantCandOK: false,
		},
		{
			id: "R3-cmp-hyphen-sign-reject", group: "r3_compound", semanticClass: "changed_meaning",
			sideA:      "Change by -25% today.",
			sideB:      "Change by minus-twenty-five percent today.",
			wantCandOK: false,
		},
		{
			id: "R3-cmp-curr-migrate-reject", group: "r3_compound", semanticClass: "changed_meaning",
			sideA:      "Pay twenty-five dollars, 10 shares",
			sideB:      "Pay 25, $10 shares",
			wantCandOK: false,
		},
		{
			id: "R3-cmp-lf-split-reject", group: "r3_compound", semanticClass: "changed_meaning",
			sideA:      "Pay $25",
			sideB:      "Pay twenty\nfive dollars",
			wantCandOK: false,
		},
	}
}

func pfReasonLabel(r speech.VerifyReason) string {
	if r == speech.VerifyOK {
		return "ok"
	}
	return string(r)
}

func pfEvalGround(evidenceBody, callBody string) ground.Verdict {
	dir := []ground.DirectoryEntry{
		{
			AgentID:     "agent-scout",
			ProjectID:   "proj-atlas",
			ProjectName: "atlas",
			DisplayName: "Scout",
			Slug:        "scout",
			Allowed:     true,
		},
	}
	res := ground.ResolvedTarget{
		Status:      ground.ResolutionResolved,
		AgentID:     "agent-scout",
		ProjectID:   "proj-atlas",
		ProjectName: "atlas",
		DisplayName: "Scout",
		Slug:        "scout",
		MatchKind:   ground.MatchExact,
	}
	return ground.Decide(ground.Input{
		Evidence: &ground.SealedEvidence{
			Text:  "Tell Scout in Atlas " + evidenceBody,
			Final: true,
		},
		Call: ground.ProposedCall{
			TargetHint:  "scout",
			ProjectHint: "atlas",
			Body:        callBody,
		},
		Resolved:         res,
		Directory:        dir,
		Origin:           ground.OriginSpeech,
		DeliberateCommit: true,
	})
}

// TestVMExactProseFoldRehearsal_ModeOn runs the full bidirectional spoken.ModeOn
// matrix for prose symbol/sign-word folding, asserting every target verdict and
// zero-frame/window/send invariant.
func TestVMExactProseFoldRehearsal_ModeOn(t *testing.T) {
	for _, tc := range proseFoldRehearsalCases() {
		dirs := []struct {
			dir      string
			approved string
			altered  string
		}{
			{"fwd", tc.sideA, tc.sideB},
			{"rev", tc.sideB, tc.sideA},
		}
		for _, d := range dirs {
			name := fmt.Sprintf("%s/%s", tc.id, d.dir)
			t.Run(name, func(t *testing.T) {
				ordReason := speech.VerifyTranscript(d.approved, d.altered)
				ordOK := ordReason == speech.VerifyOK
				exactReason := speech.VerifyExactTranscript(d.approved, d.altered)
				exactOK := exactReason == speech.VerifyOK

				gSame := pfEvalGround(d.approved, d.approved)
				gCross := pfEvalGround(d.approved, d.altered)

				h := newSpokenHarness(t, true, spoken.ModeOn)
				expectedBody := strings.TrimRight(d.approved, ".!?")
				alteredBody := strings.TrimRight(d.altered, ".!?")
				applied := 0
				h.prov.transcript = func(s string) string {
					if !strings.Contains(s, SpokenInstructionsText) {
						return s
					}
					if strings.Contains(s, expectedBody) {
						applied++
						return strings.Replace(s, expectedBody, alteredBody, 1)
					}
					return s
				}

				h.say(spokenSendPlan("Tell Scout in Atlas "+d.approved, true, "scout", "atlas", d.approved))
				msgs := h.sess.OutboundMessages()
				starts := 0
				for _, m := range msgs {
					if _, ok := m.(PlaybackStartMessage); ok {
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
				dispatched := h.sent()
				countersAfterConfirm := h.sess.SpokenCounters()
				dispatchedBody := ""
				if dispatched > 0 {
					dispatchedBody = h.disp.SentDMs()[0].Body
				}

				spokenOutcome := "withheld"
				if applied == 0 {
					spokenOutcome = "blocked_upstream"
				} else if readbackPlayed && countersAfterReadback.WindowsOpened == 1 && dispatched == 1 {
					spokenOutcome = "play_window_dispatch"
				} else if readbackPlayed {
					spokenOutcome = "play_no_dispatch"
				}

				t.Logf("REHEARSALROW id=%s dir=%s group=%s sem=%s want_cand_ok=%v ord_ok=%v exact_ok=%v exact_reason=%s g_same=%s:%s g_cross=%s:%s spoken_outcome=%s applied=%d readback_frames=%d pending=%v windows_opened=%d confirmed_sends=%d dispatched=%d body_matches=%v",
					tc.id, d.dir, tc.group, tc.semanticClass, tc.wantCandOK,
					ordOK, exactOK, pfReasonLabel(exactReason),
					gSame.Kind, gSame.Reason, gCross.Kind, gCross.Reason,
					spokenOutcome, applied, readbackFrames, pending,
					countersAfterReadback.WindowsOpened, countersAfterConfirm.ConfirmedSends,
					dispatched, dispatched > 0 && dispatchedBody == expectedBody,
				)

				if exactOK != tc.wantCandOK {
					t.Fatalf("%s: VerifyExactTranscript=%v (%q), want ok=%v", name, exactOK, exactReason, tc.wantCandOK)
				}

				if applied == 1 {
					if exactOK {
						if !pending || !readbackPlayed || readbackFrames == 0 || countersAfterReadback.WindowsOpened != 1 || dispatched != 1 || dispatchedBody != expectedBody {
							t.Fatalf("%s: VerifyExactTranscript=ok but ModeOn did not play/open/dispatch: pending=%v played=%v frames=%d win=%d disp=%d body=%q",
								name, pending, readbackPlayed, readbackFrames, countersAfterReadback.WindowsOpened, dispatched, dispatchedBody)
						}
					} else {
						if pending || readbackPlayed || readbackFrames != 0 || countersAfterReadback.WindowsOpened != 0 || countersAfterConfirm.ConfirmedSends != 0 || dispatched != 0 {
							t.Fatalf("%s: mismatch leaked in ModeOn: pending=%v played=%v frames=%d win=%d conf=%d disp=%d",
								name, pending, readbackPlayed, readbackFrames, countersAfterReadback.WindowsOpened, countersAfterConfirm.ConfirmedSends, dispatched)
						}
						if spokenText != SpokenReadbackUnavailableText {
							t.Fatalf("%s: withheld spoken=%q, want %q", name, spokenText, SpokenReadbackUnavailableText)
						}
					}
				} else if applied == 0 {
					if pending || readbackPlayed || readbackFrames != 0 || countersAfterReadback.WindowsOpened != 0 || countersAfterConfirm.ConfirmedSends != 0 || dispatched != 0 {
						t.Fatalf("%s: upstream-blocked turn leaked: pending=%v played=%v frames=%d win=%d conf=%d disp=%d",
							name, pending, readbackPlayed, readbackFrames, countersAfterReadback.WindowsOpened, countersAfterConfirm.ConfirmedSends, dispatched)
					}
				} else {
					t.Fatalf("%s: applied=%d, want 0 or 1", name, applied)
				}
			})
		}
	}
}
