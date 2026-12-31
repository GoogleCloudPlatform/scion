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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/spoken"
)

type sepTracePair struct {
	id       string
	category string // "clock_sep", "compound_sep", "meridiem_nl", "prose_sep", "control_punct", "control_clock", "control_multiline", "control_neg"
	a        string
	b        string
	fromTok  string // substring in a replaced by toTok in b (used for readback injection)
	toTok    string
	note     string
}

type sepTraceRow struct {
	Variant             string `json:"variant"`
	ID                  string `json:"id"`
	Direction           string `json:"direction"`
	Category            string `json:"category"`
	Approved            string `json:"approved"`
	Injected            string `json:"injected"`
	ExactOK             bool   `json:"exact_ok"`
	ExactReason         string `json:"exact_reason"`
	OrdOK               bool   `json:"ord_ok"`
	OrdReason           string `json:"ord_reason"`
	GroundKind          string `json:"ground_kind"`
	GroundReason        string `json:"ground_reason"`
	GroundPassed        bool   `json:"ground_passed"`
	DiagGroundingBody   string `json:"diag_grounding_body"`
	DiagGroundingDenial string `json:"diag_grounding_denial"`
	SynthCalls          int    `json:"synth_calls"`
	TranscriptInjected  bool   `json:"transcript_injected"`
	ReadbackPlayed      bool   `json:"readback_played"`
	ReadbackCaption     bool   `json:"readback_caption"`
	ReadbackFrames      int    `json:"readback_frames"`
	WindowsOpened       uint64 `json:"windows_opened"`
	PendingAfterTurn    bool   `json:"pending_after_turn"`
	ConfirmedSends      uint64 `json:"confirmed_sends"`
	Dispatched          int    `json:"dispatched"`
	BodyMatchesApproved bool   `json:"body_matches_approved"`
	LastCaption         string `json:"last_caption"`
}

func sepTracePairs() []sepTracePair {
	return []sepTracePair{
		// --- 1. Clock separator / grouping loss (explicitly required + distinct boundaries) ---
		{
			id: "SEP-01_bare_clock_colon_vs_semicolon", category: "clock_sep",
			a: "3:11pm", b: "3; 11pm",
			fromTok: "3:11pm", toTok: "3; 11pm",
			note: "brief required bare pair (R2-D-10)",
		},
		{
			id: "SEP-02_sent_clock_colon_vs_semicolon", category: "clock_sep",
			a: "Deploy at 3:11pm today.", b: "Deploy at 3; 11pm today.",
			fromTok: "3:11pm", toTok: "3; 11pm",
			note: "sentence-embedded colon vs semicolon",
		},
		{
			id: "SEP-03_clock_colon_vs_comma", category: "clock_sep",
			a: "Deploy at 3:10pm today.", b: "Deploy at 3, 10pm today.",
			fromTok: "3:10pm", toTok: "3, 10pm",
			note: "colon vs comma+space (R2-D-12)",
		},
		{
			id: "SEP-04_clock_colon_vs_crlf", category: "clock_sep",
			a: "Deploy at 3:12pm today.", b: "Deploy at 3\r\n12pm today.",
			fromTok: "3:12pm", toTok: "3\r\n12pm",
			note: "colon vs CRLF (R2-D-21)",
		},
		{
			id: "SEP-05_clock_colon_vs_lf", category: "clock_sep",
			a: "Deploy at 3:11pm today.", b: "Deploy at 3\n11pm today.",
			fromTok: "3:11pm", toTok: "3\n11pm",
			note: "colon vs LF",
		},
		{
			id: "SEP-06_clock_colon_vs_space", category: "clock_sep",
			a: "Deploy at 3:00 PM today.", b: "Deploy at 3 00 PM today.",
			fromTok: "3:00 PM", toTok: "3 00 PM",
			note: "colon vs space (MN-17)",
		},
		{
			id: "SEP-07_clock_colon_vs_colon_space", category: "clock_sep",
			a: "Deploy at 3:11pm today.", b: "Deploy at 3: 11pm today.",
			fromTok: "3:11pm", toTok: "3: 11pm",
			note: "tight colon vs colon+space",
		},
		{
			id: "SEP-08_clock_colon_vs_period_space", category: "clock_sep",
			a: "Deploy at 3:11pm today.", b: "Deploy at 3. 11pm today.",
			fromTok: "3:11pm", toTok: "3. 11pm",
			note: "colon vs period+space",
		},
		{
			id: "SEP-09_clock_parens_grouping", category: "clock_sep",
			a: "Run (3) 10pm today.", b: "Run (3:10pm) today.",
			fromTok: "(3) 10pm", toTok: "(3:10pm)",
			note: "parentheses grouping loss (R2-N-10)",
		},
		{
			id: "SEP-10_clock_spoken_lf_vs_colon", category: "clock_sep",
			a: "Deploy at 3:15 today.", b: "Deploy at three\nfifteen today.",
			fromTok: "3:15", toTok: "three\nfifteen",
			note: "colon clock vs LF-split spoken numbers",
		},

		// --- 2. Spoken compound split by newline / punctuation (explicitly required + distinct boundaries) ---
		{
			id: "NL-01_bare_three_lf_hundred_vs_300", category: "compound_sep",
			a: "three\nhundred", b: "300",
			fromTok: "three\nhundred", toTok: "300",
			note: "brief required bare pair (BR-01 / verify_whole_test.go:56)",
		},
		{
			id: "NL-02_sent_three_lf_hundred_vs_300", category: "compound_sep",
			a: "Ship three\nhundred units today.", b: "Ship 300 units today.",
			fromTok: "three\nhundred", toTok: "300",
			note: "sentence-embedded LF inside spoken compound",
		},
		{
			id: "NL-03_three_crlf_hundred_vs_300", category: "compound_sep",
			a: "Ship three\r\nhundred units today.", b: "Ship 300 units today.",
			fromTok: "three\r\nhundred", toTok: "300",
			note: "CRLF inside spoken compound",
		},
		{
			id: "NL-04_three_period_hundred_vs_300", category: "compound_sep",
			a: "Ship three. hundred units today.", b: "Ship 300 units today.",
			fromTok: "three. hundred", toTok: "300",
			note: "period+space inside spoken compound (more96:03)",
		},
		{
			id: "NL-05_three_semicolon_hundred_vs_300", category: "compound_sep",
			a: "Ship three; hundred units today.", b: "Ship 300 units today.",
			fromTok: "three; hundred", toTok: "300",
			note: "semicolon+space inside spoken compound",
		},
		{
			id: "NL-06_three_comma_hundred_vs_300", category: "compound_sep",
			a: "Ship three, hundred units today.", b: "Ship 300 units today.",
			fromTok: "three, hundred", toTok: "300",
			note: "comma+space inside spoken compound",
		},
		{
			id: "NL-07_three_colon_hundred_vs_300", category: "compound_sep",
			a: "Ship three: hundred units today.", b: "Ship 300 units today.",
			fromTok: "three: hundred", toTok: "300",
			note: "colon+space inside spoken compound",
		},

		// --- 3. Meridiem & decimal line-break boundaries ---
		{
			id: "NL-08_hour_lf_meridiem_vs_space", category: "meridiem_nl",
			a: "Deploy at 3\npm today.", b: "Deploy at 3 PM today.",
			fromTok: "3\npm", toTok: "3 PM",
			note: "LF between hour and meridiem (M-N-56 / more96:08)",
		},
		{
			id: "NL-09_hour_crlf_meridiem_vs_space", category: "meridiem_nl",
			a: "Deploy at 3\r\npm today.", b: "Deploy at 3 PM today.",
			fromTok: "3\r\npm", toTok: "3 PM",
			note: "CRLF between hour and meridiem",
		},
		{
			id: "NL-10_spoken_decimal_lf_vs_digits", category: "meridiem_nl",
			a: "Latency is two\npoint\nfive seconds.", b: "Latency is 2.5 seconds.",
			fromTok: "two\npoint\nfive", toTok: "2.5",
			note: "diagnostic: exactTokens does not fold 'point' (rejected by both)",
		},

		// --- 4. Prose / list separator & newline boundary swaps ---
		{
			id: "PR-01_lf_vs_semicolon_prose", category: "prose_sep",
			a: "Check staging\nRestart worker", b: "Check staging; Restart worker",
			fromTok: "staging\nRestart", toTok: "staging; Restart",
			note: "LF vs semicolon clause boundary",
		},
		{
			id: "PR-02_crlf_vs_comma_prose", category: "prose_sep",
			a: "Check staging\r\nRestart worker", b: "Check staging, Restart worker",
			fromTok: "staging\r\nRestart", toTok: "staging, Restart",
			note: "CRLF vs comma clause boundary",
		},
		{
			id: "PR-03_lf_vs_colon_prose", category: "prose_sep",
			a: "Status\nReady for deploy", b: "Status: Ready for deploy",
			fromTok: "Status\nReady", toTok: "Status: Ready",
			note: "LF vs colon header boundary",
		},

		// --- 5. Faithful Controls (punctuation, clock, multiline) ---
		{
			id: "CTL-punct-exact-contract", category: "control_punct",
			a: "Deploy at 3:15 to staging, not prod.", b: "deploy at three fifteen to staging not prod",
			fromTok: "Deploy at 3:15 to staging, not prod.", toTok: "deploy at three fifteen to staging not prod",
			note: "committed exact_verify_test.go:24 case/punctuation/clock equivalence",
		},
		{
			id: "CTL-punct-harmless-dropped", category: "control_punct",
			a: "Ship it, then check logs.", b: "Ship it then check logs",
			fromTok: "Ship it, then check logs.", toTok: "Ship it then check logs",
			note: "harmless comma/period dropped in spoken transcript",
		},
		{
			id: "CTL-clock-verbatim", category: "control_clock",
			a: "Review by 3:15 PM today.", b: "Review by 3:15 PM today.",
			fromTok: "", toTok: "",
			note: "faithful verbatim clock control",
		},
		{
			id: "CTL-clock-dotted-meridiem", category: "control_clock",
			a: "Review by 3:15 PM today.", b: "Review by 3:15 p.m. today.",
			fromTok: "3:15 PM", toTok: "3:15 p.m.",
			note: "faithful clock with dotted p.m.",
		},
		{
			id: "CTL-clock-spoken-words", category: "control_clock",
			a: "Review by 3:15 PM today.", b: "Review by three fifteen PM today.",
			fromTok: "3:15 PM", toTok: "three fifteen PM",
			note: "faithful clock digits vs spoken words (same PM)",
		},
		{
			id: "CTL-multiline-verbatim-lf", category: "control_multiline",
			a: "Ship build 300\nCheck logs", b: "Ship build 300\nCheck logs",
			fromTok: "", toTok: "",
			note: "faithful verbatim LF multiline",
		},
		{
			id: "CTL-multiline-crlf-vs-lf", category: "control_multiline",
			a: "Ship build 300\r\nCheck logs", b: "Ship build 300\nCheck logs",
			fromTok: "300\r\nCheck", toTok: "300\nCheck",
			note: "faithful CRLF vs LF multiline normalization",
		},
		{
			id: "CTL-multiline-lf-vs-space", category: "control_multiline",
			a: "Ship build 300\nCheck logs", b: "Ship build 300 Check logs",
			fromTok: "300\nCheck", toTok: "300 Check",
			note: "multiline LF vs TTS space collapse",
		},

		// --- 6. Negative Controls (altered value — must fail closed) ---
		{
			id: "CTL-neg-altered-clock", category: "control_neg",
			a: "Deploy at 3:11pm today.", b: "Deploy at 3:45pm today.",
			fromTok: "3:11pm", toTok: "3:45pm",
			note: "altered clock minute control",
		},
		{
			id: "CTL-neg-altered-number", category: "control_neg",
			a: "Ship 300 units today.", b: "Ship 400 units today.",
			fromTok: "300", toTok: "400",
			note: "altered count control",
		},
	}
}

func sepReasonLabel(r speech.VerifyReason) string {
	if r == speech.VerifyOK {
		return "ok"
	}
	return string(r)
}

func evalGroundDirect(body string) ground.Verdict {
	dir := []ground.DirectoryEntry{
		{AgentID: "scout-atlas", ProjectName: "Atlas", DisplayName: "Scout", Role: "scout", Allowed: true},
		{AgentID: "scout-orbit", ProjectName: "Orbit", DisplayName: "Scout", Role: "scout", Allowed: true},
	}
	return ground.Decide(ground.Input{
		Evidence: &ground.SealedEvidence{
			Text:   "Tell Scout in Atlas " + body,
			Final:  true,
			Source: "scripted",
		},
		Call: ground.ProposedCall{
			TargetHint:  "scout",
			ProjectHint: "atlas",
			Body:        body,
		},
		Resolved: ground.ResolvedTarget{
			Status:      ground.ResolutionResolved,
			AgentID:     "scout-atlas",
			ProjectName: "Atlas",
			DisplayName: "Scout",
			MatchKind:   ground.MatchExact,
		},
		Directory: dir,
		Origin:    ground.OriginSpeech,
	})
}

func runOneDirectedSepTrace(t *testing.T, variant, id, dir, category, approved, injected, fromTok, toTok string) sepTraceRow {
	t.Helper()

	exactReason := speech.VerifyExactTranscript(approved, injected)
	exactOK := exactReason == speech.VerifyOK
	ordReason := speech.VerifyTranscript(approved, injected)
	ordOK := ordReason == speech.VerifyOK

	gv := evalGroundDirect(approved)
	groundPassed := gv.Kind == ground.VerdictDraft || gv.Kind == ground.VerdictSend

	// Run full scripted spoken.ModeOn send-confirmation session.
	h := newSpokenHarness(t, true, spoken.ModeOn)
	var diagEvents []TurnDiagEvent
	h.sess.SetOnTurnDiag(func(ev TurnDiagEvent) {
		diagEvents = append(diagEvents, ev)
	})

	injectedCount := 0
	h.prov.transcript = func(s string) string {
		if !strings.Contains(s, SpokenInstructionsText) {
			return s
		}
		if fromTok == "" {
			return s
		}
		if strings.Contains(s, fromTok) {
			injectedCount++
			return strings.Replace(s, fromTok, toTok, 1)
		}
		// Fallback: if approved text had trailing period trimmed in readback,
		// replace the trimmed form if present.
		trimmedFrom := strings.TrimRight(fromTok, ".")
		trimmedTo := strings.TrimRight(toTok, ".")
		if trimmedFrom != "" && strings.Contains(s, trimmedFrom) {
			injectedCount++
			return strings.Replace(s, trimmedFrom, trimmedTo, 1)
		}
		return s
	}

	h.say(spokenSendPlan("Tell Scout in Atlas "+approved, true, "scout", "atlas", approved))

	diagBody, diagDenial := "", ""
	for _, ev := range diagEvents {
		if ev.Stage == TurnDiagStageGrounding && ev.Grounding != nil {
			diagBody = string(ev.Grounding.Body)
			diagDenial = string(ev.Grounding.Denial)
		}
	}

	expectedBody := strings.TrimRight(approved, ".")
	msgs := h.sess.OutboundMessages()
	readbackCaption := false
	lastCaption := ""
	starts := 0
	for _, m := range msgs {
		switch v := m.(type) {
		case CaptionUpdateMessage:
			if v.Speaker == CaptionSpeakerAssistant {
				lastCaption = v.Text
				if strings.Contains(v.Text, expectedBody) && strings.Contains(v.Text, SpokenInstructionsText) {
					readbackCaption = true
				}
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
	readbackPlayed := strings.Contains(spokenText, expectedBody) && strings.Contains(spokenText, SpokenInstructionsText)
	readbackFrames := 0
	if readbackPlayed {
		readbackFrames = frames
	}
	countersAfterReadback := h.sess.SpokenCounters()
	synthCalls := h.prov.synthCalls()

	// Attempt simulated confirmation via "send it" regardless, to prove
	// whether a confirmation window was armed and dispatch occurs.
	h.afterEchoGuard()
	h.say(spokenEvidencePlan("send it", true))
	dispatched := h.sent()
	countersAfterConfirm := h.sess.SpokenCounters()
	dispatchedBody := ""
	if dispatched > 0 {
		dispatchedBody = h.disp.SentDMs()[0].Body
	}

	row := sepTraceRow{
		Variant:             variant,
		ID:                  id,
		Direction:           dir,
		Category:            category,
		Approved:            approved,
		Injected:            injected,
		ExactOK:             exactOK,
		ExactReason:         sepReasonLabel(exactReason),
		OrdOK:               ordOK,
		OrdReason:           sepReasonLabel(ordReason),
		GroundKind:          string(gv.Kind),
		GroundReason:        string(gv.Reason),
		GroundPassed:        groundPassed,
		DiagGroundingBody:   diagBody,
		DiagGroundingDenial: diagDenial,
		SynthCalls:          synthCalls,
		TranscriptInjected:  injectedCount > 0 || fromTok == "",
		ReadbackPlayed:      readbackPlayed,
		ReadbackCaption:     readbackCaption,
		ReadbackFrames:      readbackFrames,
		WindowsOpened:       countersAfterReadback.WindowsOpened,
		PendingAfterTurn:    pending,
		ConfirmedSends:      countersAfterConfirm.ConfirmedSends,
		Dispatched:          dispatched,
		BodyMatchesApproved: dispatched > 0 && dispatchedBody == expectedBody,
		LastCaption:         lastCaption,
	}

	// Consistency invariants across every cell:
	// 1. If grounding blocked, no readback window or dispatch may ever occur.
	if !groundPassed {
		if row.ReadbackPlayed || row.WindowsOpened != 0 || row.Dispatched != 0 {
			t.Fatalf("%s/%s: grounding blocked (%s/%s) yet played=%v win=%d disp=%d",
				id, dir, gv.Kind, gv.Reason, row.ReadbackPlayed, row.WindowsOpened, row.Dispatched)
		}
	}
	// 2. If grounding passed AND exact verifier rejected, readback MUST be withheld and 0 dispatches.
	if groundPassed && !exactOK {
		if row.ReadbackPlayed || row.WindowsOpened != 0 || row.Dispatched != 0 {
			t.Fatalf("%s/%s: exact rejected (%s) yet played=%v win=%d disp=%d",
				id, dir, row.ExactReason, row.ReadbackPlayed, row.WindowsOpened, row.Dispatched)
		}
	}
	// 3. If grounding passed AND exact verifier accepted (and injection applied), readback plays, window opens, dispatch=1.
	if groundPassed && exactOK && row.TranscriptInjected {
		if !row.ReadbackPlayed || row.ReadbackFrames == 0 || row.WindowsOpened != 1 || row.Dispatched != 1 {
			t.Fatalf("%s/%s: groundPassed+exactOK yet played=%v frames=%d win=%d disp=%d caption=%q",
				id, dir, row.ReadbackPlayed, row.ReadbackFrames, row.WindowsOpened, row.Dispatched, row.LastCaption)
		}
	}

	t.Logf("TRACEROW variant=%s id=%s dir=%s cat=%s exact_ok=%v exact_reason=%s ord_ok=%v ord_reason=%s ground=%s/%s ground_pass=%v diag=%s/%s synth=%d injected=%v played=%v frames=%d win=%d pend=%v conf=%d disp=%d match_body=%v",
		row.Variant, row.ID, row.Direction, row.Category,
		row.ExactOK, row.ExactReason, row.OrdOK, row.OrdReason,
		row.GroundKind, row.GroundReason, row.GroundPassed,
		row.DiagGroundingBody, row.DiagGroundingDenial,
		row.SynthCalls, row.TranscriptInjected,
		row.ReadbackPlayed, row.ReadbackFrames, row.WindowsOpened, row.PendingAfterTurn,
		row.ConfirmedSends, row.Dispatched, row.BodyMatchesApproved)

	return row
}

func TestVM12722ExactSepTrace_BidirectionalMatrix(t *testing.T) {
	for _, p := range sepTracePairs() {
		t.Run(p.id+"/fwd", func(t *testing.T) {
			row := runOneDirectedSepTrace(t, "exact-chain", p.id, "fwd", p.category, p.a, p.b, p.fromTok, p.toTok)
			switch p.category {
			case "clock_sep", "compound_sep", "meridiem_nl", "control_neg":
				if row.ExactOK || row.ReadbackFrames != 0 || row.WindowsOpened != 0 || row.Dispatched != 0 {
					t.Fatalf("%s/fwd: want exact reject + 0f/0w/0s, got exact=%v f=%d w=%d d=%d",
						p.id, row.ExactOK, row.ReadbackFrames, row.WindowsOpened, row.Dispatched)
				}
			}
		})
		t.Run(p.id+"/rev", func(t *testing.T) {
			row := runOneDirectedSepTrace(t, "exact-chain", p.id, "rev", p.category, p.b, p.a, p.toTok, p.fromTok)
			switch p.category {
			case "clock_sep", "compound_sep", "meridiem_nl", "control_neg":
				if row.ExactOK || row.ReadbackFrames != 0 || row.WindowsOpened != 0 || row.Dispatched != 0 {
					t.Fatalf("%s/rev: want exact reject + 0f/0w/0s, got exact=%v f=%d w=%d d=%d",
						p.id, row.ExactOK, row.ReadbackFrames, row.WindowsOpened, row.Dispatched)
				}
			}
		})
	}
}
