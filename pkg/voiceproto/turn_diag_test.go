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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

const (
	sentinelTranscript = "SENTINEL-TRANSCRIPT-8841"
	sentinelBody       = "SENTINEL-BODY-5520"
	sentinelHint       = "SENTINEL-HINT-3307"
)

type turnDiagCase struct {
	name       string
	enforce    bool
	transcript string
	evidence   string
	plan       ProviderPlan
	forceUnk   bool

	wantInput    TurnInputCategory
	wantProposed TurnOp
	wantExecuted TurnOp
	wantDispatch TurnDispatchOutcome // "" => zero dispatch outcomes
	wantReceipt  ReceiptClass
	wantGround   *GroundingCategories
	wantDenial   GroundDenial
	wantStatus   TurnStatus
}

func sendPlan(target, body string) ProviderPlan {
	return ProviderPlan{ToolCall: &ProviderToolCall{ProviderToolCallID: "call_1", TargetHint: target, Body: body}}
}

func turnDiagCases() []turnDiagCase {
	pass := GroundingCategories{GroundCheckPass, GroundCheckPass, GroundCheckPass, GroundCheckPass, GroundDenialNone}
	return []turnDiagCase{
		{
			name: "non_enforcing_sent", transcript: "Tell build-red to run the tests",
			plan:      sendPlan("build-red", "run the tests"),
			wantInput: TurnInputSendShaped, wantProposed: TurnOpSend, wantExecuted: TurnOpSend,
			wantDispatch: TurnDispatchSent, wantReceipt: ReceiptClassAccepted,
			wantGround: func() *GroundingCategories { g := NotEvaluatedGrounding(); return &g }(),
			wantStatus: TurnStatusCompleted,
		},
		{
			name: "receipt_denied", transcript: "Tell ghost-agent to run the tests",
			plan:      sendPlan("ghost-agent", "run the tests"),
			wantInput: TurnInputSendShaped, wantProposed: TurnOpSend, wantExecuted: TurnOpNone,
			wantDispatch: TurnDispatchDenied, wantReceipt: ReceiptClassDenied,
			wantGround: func() *GroundingCategories { g := NotEvaluatedGrounding(); return &g }(),
			wantStatus: TurnStatusCompleted,
		},
		{
			name: "receipt_ambiguous", transcript: "Tell build to run the tests",
			plan:      sendPlan("build", "run the tests"),
			wantInput: TurnInputSendShaped, wantProposed: TurnOpSend, wantExecuted: TurnOpNone,
			wantDispatch: TurnDispatchClarify, wantReceipt: ReceiptClassAmbiguous,
			wantGround: func() *GroundingCategories { g := NotEvaluatedGrounding(); return &g }(),
			wantStatus: TurnStatusCompleted,
		},
		{
			name: "receipt_unknown_is_error", transcript: "Tell build-red to run the tests",
			plan: sendPlan("build-red", "run the tests"), forceUnk: true,
			wantInput: TurnInputSendShaped, wantProposed: TurnOpSend, wantExecuted: TurnOpNone,
			wantDispatch: TurnDispatchError, wantReceipt: ReceiptClassUnknown,
			wantGround: func() *GroundingCategories { g := NotEvaluatedGrounding(); return &g }(),
			wantStatus: TurnStatusCompleted,
		},
		{
			name: "grounded_draft_awaits_confirmation", enforce: true,
			evidence:  "Tell build-red to run the tests",
			plan:      sendPlan("build-red", "run the tests"),
			wantInput: TurnInputSendShaped, wantProposed: TurnOpSend, wantExecuted: TurnOpDraft,
			wantDispatch: TurnDispatchClarify, wantGround: &pass, wantStatus: TurnStatusCompleted,
		},
		{
			name: "absent_input_denied", enforce: true,
			plan:      sendPlan("build-red", "run the tests"),
			wantInput: TurnInputAbsent, wantProposed: TurnOpSend, wantExecuted: TurnOpNone,
			wantDispatch: TurnDispatchDenied, wantDenial: GroundDenialEvidence, wantStatus: TurnStatusCompleted,
			wantGround: &GroundingCategories{GroundCheckNotEvaluated, GroundCheckNotEvaluated, GroundCheckNotEvaluated, GroundCheckFail, GroundDenialEvidence},
		},
		{
			name: "neutral_input_denied_no_intent", enforce: true,
			evidence:  "What a nice day it is today",
			plan:      sendPlan("build-red", "run the tests"),
			wantInput: TurnInputNeutral, wantProposed: TurnOpSend, wantExecuted: TurnOpNone,
			wantDispatch: TurnDispatchDenied, wantDenial: GroundDenialIntent, wantStatus: TurnStatusCompleted,
			wantGround: &GroundingCategories{GroundCheckFail, GroundCheckNotEvaluated, GroundCheckNotEvaluated, GroundCheckPass, GroundDenialIntent},
		},
		{
			name: "recipient_not_grounded_clarifies", enforce: true,
			evidence:  "Tell ghost-agent to run the tests",
			plan:      sendPlan("ghost-agent", "run the tests"),
			wantInput: TurnInputSendShaped, wantProposed: TurnOpSend, wantExecuted: TurnOpClarify,
			wantDispatch: TurnDispatchClarify, wantDenial: GroundDenialRecipient, wantStatus: TurnStatusCompleted,
			wantGround: &GroundingCategories{GroundCheckPass, GroundCheckFail, GroundCheckNotEvaluated, GroundCheckPass, GroundDenialRecipient},
		},
		{
			name: "read_only_no_dispatch_outcome", transcript: "What is the status",
			plan:      ProviderPlan{},
			wantInput: TurnInputNeutral, wantProposed: TurnOpNone, wantExecuted: TurnOpNone,
			wantStatus: TurnStatusCompleted,
		},
		{
			name: "direct_answer_no_dispatch_outcome", transcript: "What is the status",
			plan:      ProviderPlan{Direct: &DirectOutcome{Kind: DirectOutcomeLimitation, Text: "I cannot do that."}},
			wantInput: TurnInputNeutral, wantProposed: TurnOpDirectAnswer, wantExecuted: TurnOpDirectAnswer,
			wantStatus: TurnStatusCompleted,
		},
		{
			name: "planning_error_no_dispatch_outcome", transcript: "Tell build-red to run the tests",
			plan:      ProviderPlan{},
			wantInput: TurnInputSendShaped, wantProposed: TurnOpNone, wantExecuted: TurnOpNone,
			wantStatus: TurnStatusPlanningError,
		},
	}
}

type turnDiagRecorder struct {
	mu     sync.Mutex
	events []TurnDiagEvent
}

func (r *turnDiagRecorder) add(ev TurnDiagEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *turnDiagRecorder) byStage(st TurnDiagStage) []TurnDiagEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []TurnDiagEvent
	for _, e := range r.events {
		if e.Stage == st {
			out = append(out, e)
		}
	}
	return out
}

func runDiagTurn(t *testing.T, provider string, tc turnDiagCase, reqID string) (*turnDiagRecorder, *SimDispatcher) {
	t.Helper()
	agents := []DirectoryAgent{
		{AgentID: "build-red", Project: "red", Role: "build", DisplayName: "build-red", Allowed: true},
		{AgentID: "build-blue", Project: "blue", Role: "build", DisplayName: "build-blue", Allowed: true},
	}
	disp := NewSimDispatcher(agents)
	if tc.forceUnk {
		disp.ForceUnknown(reqID, nil)
	}
	plan := tc.plan
	if tc.evidence != "" && plan.ToolCall != nil {
		plan.Evidence = &InputEvidence{Text: tc.evidence, Final: true, Source: "test"}
	}
	var planErr error
	if strings.HasPrefix(tc.name, "planning_error") {
		planErr = errors.New("scripted planning failure " + sentinelTranscript)
	}
	prov := &fixedPlanProvider{plan: plan, planErr: planErr}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:            "vs_turndiag_" + provider,
		DiagProvider:         provider,
		EnforcePreSendGround: tc.enforce,
		Directory:            agents,
	})
	rec := &turnDiagRecorder{}
	sess.SetOnTurnDiag(rec.add)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "utt_diag", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, reqID, tc.transcript); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	_ = sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "utt_diag", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	})
	return rec, disp
}

func TestTurnDiag_BothProvidersVerdictsOpsAndSingleDispatchOutcome(t *testing.T) {
	for _, provider := range []string{"openai", "gemini"} {
		for _, tc := range turnDiagCases() {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				reqID := "req_diag_" + tc.name
				rec, _ := runDiagTurn(t, provider, tc, reqID)

				for _, e := range rec.events {
					if e.RequestID != reqID {
						t.Fatalf("event %s carries request %q, want %q", e.Stage, e.RequestID, reqID)
					}
					if string(e.Provider) != provider {
						t.Fatalf("provider = %q, want %q", e.Provider, provider)
					}
				}
				if n := len(rec.byStage(TurnDiagStageProviderPlan)); n != 1 {
					t.Fatalf("provider_plan events = %d, want 1", n)
				}
				plan := rec.byStage(TurnDiagStageProviderPlan)[0]
				if plan.InputCategory != tc.wantInput || plan.ProposedOp != tc.wantProposed {
					t.Fatalf("plan input/proposed = %s/%s, want %s/%s", plan.InputCategory, plan.ProposedOp, tc.wantInput, tc.wantProposed)
				}

				done := rec.byStage(TurnDiagStageComplete)
				if len(done) != 1 {
					t.Fatalf("turn_complete events = %d, want exactly 1", len(done))
				}
				c := done[0]
				if c.ExecutedOp != tc.wantExecuted || c.ProposedOp != tc.wantProposed || c.Status != tc.wantStatus {
					t.Fatalf("complete = proposed %s executed %s status %s, want %s/%s/%s",
						c.ProposedOp, c.ExecutedOp, c.Status, tc.wantProposed, tc.wantExecuted, tc.wantStatus)
				}

				disp := rec.byStage(TurnDiagStageDispatch)
				if tc.wantDispatch == TurnDispatchNone {
					if len(disp) != 0 || c.DispatchOutcome != TurnDispatchNone {
						t.Fatalf("expected zero dispatch outcomes, got %d (complete=%q)", len(disp), c.DispatchOutcome)
					}
				} else {
					if len(disp) != 1 {
						t.Fatalf("dispatch_outcome events = %d, want exactly 1", len(disp))
					}
					if disp[0].DispatchOutcome != tc.wantDispatch || c.DispatchOutcome != tc.wantDispatch {
						t.Fatalf("dispatch = %q (complete %q), want %q", disp[0].DispatchOutcome, c.DispatchOutcome, tc.wantDispatch)
					}
					if disp[0].Receipt != tc.wantReceipt {
						t.Fatalf("receipt class = %q, want %q", disp[0].Receipt, tc.wantReceipt)
					}
				}

				gv := rec.byStage(TurnDiagStageGrounding)
				if tc.wantGround == nil {
					if len(gv) != 0 {
						t.Fatalf("unexpected grounding events: %d", len(gv))
					}
					return
				}
				if len(gv) != 1 || gv[0].Grounding == nil {
					t.Fatalf("grounding events = %d, want 1 with categories", len(gv))
				}
				if *gv[0].Grounding != *tc.wantGround {
					t.Fatalf("grounding = %+v, want %+v", *gv[0].Grounding, *tc.wantGround)
				}
				if tc.wantDenial != "" && gv[0].Grounding.Denial != tc.wantDenial {
					t.Fatalf("denial = %q, want %q", gv[0].Grounding.Denial, tc.wantDenial)
				}
			})
		}
	}
}

func TestTurnDiag_SentinelsNeverAppearInEvents(t *testing.T) {
	tc := turnDiagCase{
		name: "sentinel", enforce: true,
		transcript: sentinelTranscript + " tell " + sentinelHint,
		evidence:   "Tell " + sentinelHint + " to " + sentinelBody,
		plan:       sendPlan(sentinelHint, sentinelBody),
	}
	for _, provider := range []string{"openai", "gemini", "bogus"} {
		rec, _ := runDiagTurn(t, provider, tc, "req_sentinel")
		if len(rec.events) == 0 {
			t.Fatal("no events recorded")
		}
		for _, e := range rec.events {
			e.RequestID = "" // session-local lookup key, never logged by the Hub
			dump := fmt.Sprintf("%+v", e)
			if e.Grounding != nil {
				dump += fmt.Sprintf("%+v", *e.Grounding)
			}
			for _, s := range []string{sentinelTranscript, sentinelBody, sentinelHint} {
				if strings.Contains(dump, s) {
					t.Fatalf("event leaks %q: %s", s, dump)
				}
			}
		}
	}
	// An unknown provider name is reported as "unknown".
	rec, _ := runDiagTurn(t, "bogus", tc, "req_sentinel2")
	if got := rec.events[0].Provider; got != TurnDiagProviderUnknown {
		t.Fatalf("provider = %q, want unknown", got)
	}
}

func TestGroundingCategoriesFor_AllReasonsMapped(t *testing.T) {
	reasons := []ground.Reason{
		ground.ReasonGrounded, ground.ReasonVerbatimMatch, ground.ReasonUIGesture, ground.ReasonDraftConfirmed,
		ground.ReasonUnknownOrigin, ground.ReasonMissingEvidence, ground.ReasonPartialEvidence,
		ground.ReasonConflictingEvidence, ground.ReasonCanceledEvidence, ground.ReasonNoIntent,
		ground.ReasonQuotedOrExample, ground.ReasonWithdrawn, ground.ReasonRecipientNotGrounded,
		ground.ReasonRecipientInQuote, ground.ReasonRecipientAmbiguous, ground.ReasonRecipientDenied,
		ground.ReasonRecipientMismatch, ground.ReasonMaterialMismatch, ground.ReasonMaterialUncertain,
		ground.ReasonWordingUncertain, ground.ReasonSelfCorrection, ground.ReasonSubstringMatchOnly,
		ground.ReasonEmptyBody, ground.ReasonInputTooLong,
	}
	for _, r := range reasons {
		c := GroundingCategoriesFor(ground.Verdict{Kind: ground.VerdictQuiet, Reason: r})
		if c.Denial == GroundDenialUnknown {
			t.Errorf("reason %q is unmapped", r)
		}
	}
	if c := GroundingCategoriesFor(ground.Verdict{Reason: "brand_new"}); c.Denial != GroundDenialUnknown {
		t.Errorf("unrecognized reason denial = %q, want unknown", c.Denial)
	}
}

func TestReceiptInvariant_SeparatesDeniedUnknownAmbiguousClasses(t *testing.T) {
	mk := func(o ToolOutcome) ToolResultMessage {
		r := ToolResultMessage{Outcome: o, Recipient: "x"}
		return r
	}
	for o, want := range map[ToolOutcome]InvariantReason{
		ToolOutcomeDenied:    InvariantReasonDeniedNonCanonical,
		ToolOutcomeUnknown:   InvariantReasonUnknownNonCanonical,
		ToolOutcomeAmbiguous: InvariantReasonAmbiguousNonCanonical,
	} {
		text, got := EnforceReceiptInvariantReason(mk(o), "Okay, I sent it, totally.")
		if got != want {
			t.Errorf("%s: reason = %q, want %q", o, got, want)
		}
		if text != CanonicalReceiptText(mk(o)) {
			t.Errorf("%s: settlement text changed: %q", o, text)
		}
	}
}

func TestHasSendShape(t *testing.T) {
	for text, want := range map[string]bool{
		"Tell build-red to run the tests":      true,
		"tell build-red to run the tests?":     true,
		"What a nice day":                      false,
		"":                                     false,
		"cancel that, never mind":              false,
		"he said \"tell build-red to go now\"": false,
	} {
		if got := ground.HasSendShape(text); got != want {
			t.Errorf("HasSendShape(%q) = %v, want %v", text, got, want)
		}
	}
}
