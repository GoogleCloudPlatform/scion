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
// said; the plan body is what the model wants sent. Grounding must never
// accept a body that is not the user's wording.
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
			// A wording-only rewrite is never accepted as the body (the grounder
			// still reports material_mismatch for it); the session drafts the
			// user's own words from the verified transcript instead.
			name: "rewritten_body_drafts_original_wording", body: "What color?",
			want: wantTurn{input: TurnInputSendShaped, proposed: TurnOpSend, executed: TurnOpDraft,
				dispatch: TurnDispatchClarify, body: GroundCheckUnverified, denial: GroundDenialNone},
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

// Inbox read turns. executed_op is "read" only when the recaller was actually
// invoked, even if it answered unavailable; a refusal before the read leaves it
// "none". Absent-input behavior is documented, not changed: with no transcript
// the source-mismatch guard has nothing to check, so the read proceeds.
func TestTurnDiag_InboxReadInvocationAndAnswerKind(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		transcript string // what the Session was given
		heard      string // what the model planned from
		readErr    error
		answerErr  error // RespondToRead fails after the real lookup
		wantStatus TurnStatus
		wantInput  TurnInputCategory
		wantExec   TurnOp
		wantReads  int
		wantState  AnswerSourceState
		wantKind   AnswerKind
	}{
		{
			// Verified send-shaped input proposed as an Inbox read: refused
			// before any read.
			name: "send_shaped_refused_before_read", provider: "openai",
			transcript: "Send agent Build a message", heard: "send agent build a message",
			wantInput: TurnInputSendShaped, wantExec: TurnOpNone, wantReads: 0,
			wantState: AnswerSourceUnavailableHere, wantKind: AnswerKindRecall,
		},
		{
			// Positive control: an explicit Inbox question is read and verified.
			name: "explicit_inbox_positive_control", provider: "openai",
			transcript: "what's in my scion inbox", heard: "what's in my scion inbox",
			wantInput: TurnInputNeutral, wantExec: TurnOpRead, wantReads: 1,
			wantState: AnswerSourceVerified, wantKind: AnswerKindInbox,
		},
		{
			// Gemini turn with no input transcription: nothing to veto the read.
			name: "absent_input_reads", provider: "gemini",
			transcript: "", heard: "send agent build a message",
			wantInput: TurnInputAbsent, wantExec: TurnOpRead, wantReads: 1,
			wantState: AnswerSourceVerified, wantKind: AnswerKindInbox,
		},
		{
			// The recaller ran and failed: still an executed read attempt.
			name: "read_attempt_unavailable", provider: "openai",
			transcript: "what's in my scion inbox", heard: "what's in my scion inbox",
			readErr:   errors.New("hub read failed"),
			wantInput: TurnInputNeutral, wantExec: TurnOpRead, wantReads: 1,
			wantState: AnswerSourceUnavailable, wantKind: AnswerKindInbox,
		},
		{
			// The lookup succeeded but the answer turn failed: the read still
			// ran, so executed_op is read although the turn is a stage_error.
			name: "respond_to_read_fails_after_lookup", provider: "openai",
			transcript: "what's in my scion inbox", heard: "what's in my scion inbox",
			answerErr: errors.New("answer turn failed"), wantStatus: TurnStatusStageError,
			wantInput: TurnInputNeutral, wantExec: TurnOpRead, wantReads: 1,
			wantState: AnswerSourceUnavailable, wantKind: AnswerKindRecall,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sim := NewSimProvider()
			sim.RegisterReadRoute("send agent build a message", InboxReadScript())
			inboxScript := InboxReadScript()
			if tc.answerErr != nil {
				inboxScript.Answer = func(recall.Facts) (SpokenResponse, error) { return SpokenResponse{}, tc.answerErr }
			}
			sim.RegisterReadRoute("scion inbox", inboxScript)
			agents := []DirectoryAgent{{AgentID: "build", Project: "atlas", Allowed: true}}
			disp := NewSimDispatcher(agents)
			sess := NewSession(wordlessProvider{SimProvider: sim, heard: tc.heard}, disp,
				SessionConfig{SessionID: "vs_fu_inbox", DiagProvider: tc.provider, Directory: agents, EnforcePreSendGround: true, FeedCorrelation: true})
			sess.SetExtSubprotocol(true)
			rc := &inboxRecaller{facts: seededInbox(t), readErr: tc.readErr, allow: true}
			sess.SetRecall(rc, true)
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
			msgs, _ := sess.DrainOutbound()

			if n := len(disp.SentDMs()); n != 0 {
				t.Fatalf("sent %d DMs", n)
			}
			if rc.reads != tc.wantReads {
				t.Errorf("recaller reads = %d, want %d", rc.reads, tc.wantReads)
			}
			srcs := answerSources(msgs)
			if len(srcs) == 0 {
				t.Fatal("no answer.source emitted")
			}
			if last := srcs[len(srcs)-1]; last.State != tc.wantState || last.AnswerKind != tc.wantKind {
				t.Errorf("answer.source = %s/%s, want %s/%s", last.State, last.AnswerKind, tc.wantState, tc.wantKind)
			}
			// A read is proposed as a read; it never attempts a dispatch, so
			// there is no dispatch outcome or receipt class.
			assertTurn(t, rec, wantTurn{input: tc.wantInput, proposed: TurnOpRead, executed: tc.wantExec})
			wantStatus := tc.wantStatus
			if wantStatus == "" {
				wantStatus = TurnStatusCompleted
			}
			if got := rec.byStage(TurnDiagStageComplete)[0].Status; got != wantStatus {
				t.Errorf("status = %q, want %q", got, wantStatus)
			}
		})
	}
}
