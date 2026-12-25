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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// wantTurn pins each independent diagnostics field of one turn.
type wantTurn struct {
	input    TurnInputCategory
	proposed TurnOp
	executed TurnOp
	dispatch TurnDispatchOutcome // "" => no dispatch_outcome event at all
	receipt  ReceiptClass
	body     GroundCheck // "" => no grounding event
	denial   GroundDenial
}

func assertTurn(t *testing.T, rec *turnDiagRecorder, w wantTurn) {
	t.Helper()
	plan := rec.byStage(TurnDiagStageProviderPlan)
	done := rec.byStage(TurnDiagStageComplete)
	if len(plan) != 1 || len(done) != 1 {
		t.Fatalf("provider_plan=%d turn_complete=%d events, want 1 each", len(plan), len(done))
	}
	if plan[0].InputCategory != w.input {
		t.Errorf("input_category = %q, want %q", plan[0].InputCategory, w.input)
	}
	c := done[0]
	if c.ProposedOp != w.proposed {
		t.Errorf("proposed_op = %q, want %q", c.ProposedOp, w.proposed)
	}
	if c.ExecutedOp != w.executed {
		t.Errorf("executed_op = %q, want %q", c.ExecutedOp, w.executed)
	}
	if c.DispatchOutcome != w.dispatch {
		t.Errorf("dispatch_outcome = %q, want %q", c.DispatchOutcome, w.dispatch)
	}
	if c.Receipt != w.receipt {
		t.Errorf("receipt_class = %q, want %q", c.Receipt, w.receipt)
	}
	wantDispatchEvents := 1
	if w.dispatch == TurnDispatchNone {
		wantDispatchEvents = 0
	}
	if n := len(rec.byStage(TurnDiagStageDispatch)); n != wantDispatchEvents {
		t.Errorf("dispatch_outcome events = %d, want %d", n, wantDispatchEvents)
	}
	gv := rec.byStage(TurnDiagStageGrounding)
	if w.body == "" {
		if len(gv) != 0 {
			t.Errorf("grounding events = %d, want 0", len(gv))
		}
		return
	}
	if len(gv) != 1 || gv[0].Grounding == nil {
		t.Fatalf("grounding events = %d, want 1", len(gv))
	}
	if g := gv[0].Grounding; g.Body != w.body || g.Denial != w.denial {
		t.Errorf("grounding body/denial = %q/%q, want %q/%q", g.Body, g.Denial, w.body, w.denial)
	}
}

// Original-wording vs rewritten-body cases. The evidence is what the user
// said; the plan body is what the model wants sent. Grounding must keep
// refusing a body that is not the user's wording.
func TestTurnDiag_OriginalWordingVersusRewrittenBody(t *testing.T) {
	cases := []struct {
		name string
		body string
		want wantTurn
	}{
		{
			// The body is the user's own wording: grounding passes the intent,
			// recipient and evidence, leaves the body unverified (a draft the
			// user confirms), and nothing is dispatched.
			name: "original_wording_awaits_confirmation", body: "tell me a color",
			want: wantTurn{input: TurnInputSendShaped, proposed: TurnOpSend, executed: TurnOpDraft,
				dispatch: TurnDispatchClarify, body: GroundCheckUnverified, denial: GroundDenialNone},
		},
		{
			// A rewritten body is a material mismatch: the body check fails and
			// the turn asks instead of sending or drafting.
			name: "rewritten_body_is_material_mismatch", body: "What color?",
			want: wantTurn{input: TurnInputSendShaped, proposed: TurnOpSend, executed: TurnOpClarify,
				dispatch: TurnDispatchClarify, body: GroundCheckFail, denial: GroundDenialBody},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, disp := runDiagTurn(t, "openai", turnDiagCase{
				name: tc.name, enforce: true,
				evidence: "Tell build-red to tell me a color",
				plan:     sendPlan("build-red", tc.body),
			}, "req_fu_"+tc.name)
			if n := len(disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs, want 0", n)
			}
			assertTurn(t, rec, tc.want)
		})
	}
}

// A turn that goes stale after grounding approved the send but before the
// dispatch never attempted a dispatch, so it must not be counted as a denied
// (or any other) dispatch outcome.
func TestTurnDiag_StaleTurnEmitsNoDispatchOutcome(t *testing.T) {
	agents := []DirectoryAgent{{AgentID: "build-red", Project: "red", Role: "build", DisplayName: "build-red", Allowed: true}}
	disp := NewSimDispatcher(agents)
	plan := sendPlan("build-red", "run the tests")
	sess := NewSession(&fixedPlanProvider{plan: plan}, disp, SessionConfig{
		SessionID: "vs_turndiag_stale", DiagProvider: "openai", Directory: agents,
	})
	rec := &turnDiagRecorder{}
	sess.SetOnTurnDiag(rec.add)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: "utt_stale",
		StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_stale", "Tell build-red to run the tests"); err != nil {
		t.Fatal(err)
	}
	res, err := sess.AdmitCommit(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: "utt_stale",
		StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	})
	if err != nil || res.Outcome != AdmitAdmitted {
		t.Fatalf("AdmitCommit = %+v, %v", res, err)
	}
	// The gate runs before planning and again immediately before dispatch;
	// the session ends between grounding and that second call.
	calls := 0
	sess.RunQueuedTurns(context.Background(), func(context.Context, *CommittedTurn) error {
		if calls++; calls == 2 {
			sess.Disconnect()
		}
		return nil
	}, nil)
	if calls != 2 {
		t.Fatalf("gate calls = %d, want 2 (turn must reach the pre-dispatch gate)", calls)
	}
	if n := len(disp.SentDMs()); n != 0 {
		t.Fatalf("sent %d DMs", n)
	}
	gv := rec.byStage(TurnDiagStageGrounding)
	if len(gv) != 1 || gv[0].Grounding.Denial != GroundDenialNone {
		t.Fatalf("grounding did not let the send proceed first: %+v", gv)
	}
	assertTurn(t, rec, wantTurn{input: TurnInputSendShaped, proposed: TurnOpSend, executed: TurnOpNone,
		body: GroundCheckNotEvaluated, denial: GroundDenialNone})
}

// wordlessProvider plans from a fixed spoken phrase while the Session was
// given no transcript, like a Gemini turn whose input transcription is
// missing.
type wordlessProvider struct {
	*SimProvider
	heard string
}

func (p wordlessProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	req.Transcript = p.heard
	return p.SimProvider.PlanUtterance(ctx, req)
}

func TestTurnDiag_InboxReadAbsentVersusSendShapedInput(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		transcript string
		wantInput  TurnInputCategory
	}{
		// Gemini turn with no input transcription, and a verified send-shaped
		// request the model nevertheless proposed as an Inbox read.
		{"absent", "gemini", "", TurnInputAbsent},
		{"send_shaped", "openai", "Send agent Build a message", TurnInputSendShaped},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sim := NewSimProvider()
			sim.RegisterReadRoute("send agent build a message", InboxReadScript())
			agents := []DirectoryAgent{{AgentID: "build", Project: "atlas", Allowed: true}}
			disp := NewSimDispatcher(agents)
			sess := NewSession(wordlessProvider{SimProvider: sim, heard: "send agent build a message"}, disp,
				SessionConfig{SessionID: "vs_fu_inbox", DiagProvider: tc.provider, Directory: agents, EnforcePreSendGround: true, FeedCorrelation: true})
			sess.SetExtSubprotocol(true)
			sess.SetRecall(&inboxRecaller{facts: seededInbox(t), allow: true}, true)
			sess.SetReadKinds([]recall.Kind{recall.KindInbox})
			sess.SetRecallTuning(0, time.Hour, 0)
			rec := &turnDiagRecorder{}
			sess.SetOnTurnDiag(rec.add)
			ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
				Capabilities: []string{CapabilityRecall, CapabilityInboxReadV1},
			})
			if err != nil {
				t.Fatal(err)
			}
			sess.DrainOutbound()
			if err := sess.HandleInputStart(InputStartMessage{
				V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch, UtteranceID: "utt_fu",
				StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
			}, "req_fu_inbox", tc.transcript); err != nil {
				t.Fatal(err)
			}
			_ = sess.HandleInputEnd(context.Background(), InputEndMessage{
				V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch, UtteranceID: "utt_fu",
				StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
			})
			if n := len(disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs", n)
			}
			// A read is proposed and executed as a read; it never attempts a
			// dispatch, so there is no dispatch outcome or receipt class.
			assertTurn(t, rec, wantTurn{input: tc.wantInput, proposed: TurnOpRead, executed: TurnOpRead})
		})
	}
}
