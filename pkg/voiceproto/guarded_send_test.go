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
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

type memDraftRecord struct {
	proposal DraftProposal
	revision int
}

// memDraftSink is an in-memory test double for DraftSink (G3a seam for G3b).
type memDraftSink struct {
	mu        sync.Mutex
	proposals []DraftProposal
	byID      map[string]*memDraftRecord
	nextID    int
}

func (m *memDraftSink) CreateDraft(_ context.Context, proposal DraftProposal) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	id := fmt.Sprintf("draft_%04d", m.nextID)
	m.proposals = append(m.proposals, proposal)
	if m.byID == nil {
		m.byID = make(map[string]*memDraftRecord)
	}
	m.byID[id] = &memDraftRecord{proposal: proposal, revision: 1}
	return id, nil
}

func (m *memDraftSink) BumpRevision(draftID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.byID[draftID]; ok {
		rec.revision++
		return rec.revision
	}
	return 0
}

func (m *memDraftSink) ValidateDraftRef(_ context.Context, sessionID, requestID string, ref DraftRef, pinnedAgentID, pinnedFingerprint string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byID[ref.DraftID]
	if !ok {
		return fmt.Errorf("unknown draft %q", ref.DraftID)
	}
	if rec.proposal.SessionID != sessionID || ref.SessionID != sessionID {
		return fmt.Errorf("draft session mismatch")
	}
	if ref.RequestID != requestID {
		return fmt.Errorf("draft request mismatch")
	}
	if rec.revision != ref.Revision {
		return fmt.Errorf("stale draft revision %d (current %d)", ref.Revision, rec.revision)
	}
	if rec.proposal.Target.AgentID != pinnedAgentID || rec.proposal.Target.Fingerprint != pinnedFingerprint {
		return fmt.Errorf("draft pinned destination mismatch")
	}
	return nil
}

func (m *memDraftSink) Proposals() []DraftProposal {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]DraftProposal, len(m.proposals))
	copy(out, m.proposals)
	return out
}

// TestGuardedSend_SoleDispatchCallSite enforces the design §1.2 invariant:
// Session.guardedSend is the ONLY production code path permitted to call
// Dispatcher.Dispatch. Any other production .Dispatch( call in pkg/voiceproto
// or pkg/hub/voice fails this test.
func TestGuardedSend_SoleDispatchCallSite(t *testing.T) {
	roots := []string{
		".",
		filepath.Join("..", "hub", "voice"),
	}
	fset := token.NewFileSet()
	var violations []string
	guardedSendCalls := 0

	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "providertest" {
					return fs.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				isGuardedSend := fn.Name.Name == "guardedSend" &&
					filepath.Base(path) == "guarded_send.go"
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Dispatch" {
						return true
					}
					if isGuardedSend {
						guardedSendCalls++
						return true
					}
					pos := fset.Position(call.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d in %s", pos.Filename, pos.Line, fn.Name.Name))
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkDir(%s): %v", root, err)
		}
	}

	if guardedSendCalls != 1 {
		t.Fatalf("expected exactly 1 Dispatcher.Dispatch call inside Session.guardedSend, found %d", guardedSendCalls)
	}
	if len(violations) > 0 {
		t.Fatalf("forbidden production Dispatcher.Dispatch call sites outside Session.guardedSend:\n%s", strings.Join(violations, "\n"))
	}
}

func newTestEnforcedSession(t *testing.T, dir []DirectoryAgent, disp Dispatcher, sink DraftSink) (*Session, uint64) {
	t.Helper()
	prov := NewSimProvider()
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:            "vs_guarded_test",
		Clock:                func() time.Time { return time.Date(2026, 12, 22, 19, 0, 0, 0, time.UTC) },
		EnforcePreSendGround: true,
		DraftSink:            sink,
		Directory:            dir,
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindWeb,
		Audio:      DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	return sess, ready.Epoch
}

func assertNoNameInOutboundFrames(t *testing.T, msgs []Message, forbidden ...string) {
	t.Helper()
	for _, m := range msgs {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal outbound message: %v", err)
		}
		lower := strings.ToLower(string(raw))
		for _, name := range forbidden {
			if strings.Contains(lower, strings.ToLower(name)) {
				t.Fatalf("outbound frame leaked forbidden recipient name %q: %s", name, string(raw))
			}
		}
	}
}

// TestGuardedSend_DraftConfirmOnly_SpeechDraftsThenConfirmedSends verifies
// binding design amendment 1:
// - Clear grounded speech creates 1 Draft via DraftSink and dispatches 0 times.
// - Explicit draft_confirmed origin with pinned destination dispatches exactly 1 time.
func TestGuardedSend_DraftConfirmOnly_SpeechDraftsThenConfirmedSends(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}
	disp := NewSimDispatcher(dir)
	sink := &memDraftSink{}
	sess, epoch := newTestEnforcedSession(t, dir, disp, sink)

	// Step 1: Clear grounded speech turn -> Draft only, zero dispatches.
	out, err := sess.GuardedSend(context.Background(), SendInput{
		Origin:      ground.OriginSpeech,
		TurnEpoch:   epoch,
		TurnKey:     EvidenceTurnKey{Epoch: epoch, UtteranceID: "u1", StreamID: 1},
		RequestID:   "req_speech_1",
		UtteranceID: "u1",
		Call:        ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
		Evidence: &SealedEvidence{
			TurnKey: EvidenceTurnKey{Epoch: epoch, UtteranceID: "u1", StreamID: 1},
			Source:  "openai_input_transcription",
			Text:    "Tell Build in Atlas the test passed",
			Final:   true,
		},
	})
	if err != nil {
		t.Fatalf("GuardedSend(speech): %v", err)
	}
	if out.Kind != SendOutcomeDrafted {
		t.Fatalf("speech outcome = %q, want %q (verdict=%+v)", out.Kind, SendOutcomeDrafted, out.Verdict)
	}
	if out.Verdict.Reason != ground.ReasonVerbatimMatch {
		t.Fatalf("speech verdict reason = %q, want %q", out.Verdict.Reason, ground.ReasonVerbatimMatch)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("speech turn dispatched %d times, want 0 (draft-confirm-only)", len(disp.SentDMs()))
	}
	proposals := sink.Proposals()
	if len(proposals) != 1 {
		t.Fatalf("DraftSink proposals = %d, want 1", len(proposals))
	}
	p := proposals[0]
	if p.Target.AgentID != "build" || p.Target.ProjectID != "atlas" || p.Target.Fingerprint == "" {
		t.Fatalf("unexpected draft target: %+v", p.Target)
	}
	if p.Body != "the test passed" {
		t.Fatalf("draft body = %q, want %q", p.Body, "the test passed")
	}

	// Step 2: Explicit confirmation via NewDraftConfirmedSendInput -> exactly 1 dispatch.
	confirmIn, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
		TurnEpoch: epoch,
		RequestID: "req_confirm_1",
		ActionID:  "act_confirm_1",
		DraftRef: DraftRef{
			DraftID:   out.DraftID,
			SessionID: "vs_guarded_test",
			RequestID: "req_confirm_1",
			Revision:  1,
		},
		PinnedAgentID:     p.Target.AgentID,
		PinnedFingerprint: p.Target.Fingerprint,
		Body:              p.Body,
	})
	if err != nil {
		t.Fatalf("NewDraftConfirmedSendInput: %v", err)
	}
	confirmOut, err := sess.GuardedSend(context.Background(), confirmIn)
	if err != nil {
		t.Fatalf("GuardedSend(draft_confirmed): %v", err)
	}
	if confirmOut.Kind != SendOutcomeDispatched || confirmOut.ToolResult == nil {
		t.Fatalf("confirm outcome = %+v, want dispatched with ToolResult", confirmOut)
	}
	if confirmOut.ToolResult.Outcome != ToolOutcomeAccepted {
		t.Fatalf("confirm tool.result outcome = %q, want accepted", confirmOut.ToolResult.Outcome)
	}
	if confirmOut.ToolResult.RequestID != "req_confirm_1" || confirmOut.ToolResult.ActionID != "act_confirm_1" {
		t.Fatalf("confirm echo = (req=%q, act=%q), want (req_confirm_1, act_confirm_1)",
			confirmOut.ToolResult.RequestID, confirmOut.ToolResult.ActionID)
	}
	dms := disp.SentDMs()
	if len(dms) != 1 || dms[0].Recipient != "build" || dms[0].Body != "the test passed" {
		t.Fatalf("SentDMs = %+v, want 1 DM to build", dms)
	}
}

// TestGuardedSend_LegacyClientWithoutDraftSink verifies that when DraftSink is
// nil (older browser without draft capability), a Draft verdict dispatches 0
// times and emits the safe legacy guidance caption with no recipient name.
func TestGuardedSend_LegacyClientWithoutDraftSink(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	disp := NewSimDispatcher(dir)
	sess, epoch := newTestEnforcedSession(t, dir, disp, nil)

	out, err := sess.GuardedSend(context.Background(), SendInput{
		Origin:      ground.OriginSpeech,
		TurnEpoch:   epoch,
		TurnKey:     EvidenceTurnKey{Epoch: epoch, UtteranceID: "u_legacy", StreamID: 1},
		RequestID:   "req_legacy",
		UtteranceID: "u_legacy",
		Call:        ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
		Evidence: &SealedEvidence{
			TurnKey: EvidenceTurnKey{Epoch: epoch, UtteranceID: "u_legacy", StreamID: 1},
			Source:  "openai_input_transcription",
			Text:    "Tell Build in Atlas the test passed",
			Final:   true,
		},
	})
	if err != nil {
		t.Fatalf("GuardedSend: %v", err)
	}
	if out.Kind != SendOutcomeDrafted || out.ClarifyText != LegacyDraftGuidanceText {
		t.Fatalf("outcome = %+v, want Drafted with legacy guidance", out)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("legacy client dispatched %d times, want 0", len(disp.SentDMs()))
	}
	assertNoNameInOutboundFrames(t, sess.OutboundMessages(), "build", "atlas")
}

// TestGuardedSend_FailClosedEvidenceCases verifies that nil, Unavailable,
// PartialOnly, Conflicting, Canceled, and withdrawn evidence never authorize a
// send, never create a draft, and never leak a model-only destination name.
func TestGuardedSend_FailClosedEvidenceCases(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}
	cases := []struct {
		name             string
		ev               *SealedEvidence
		deliberateCommit bool
		wantKind         SendOutcomeKind
	}{
		{
			name:     "nil_evidence_quiet",
			ev:       nil,
			wantKind: SendOutcomeQuiet,
		},
		{
			name:             "nil_evidence_deliberate_notice",
			ev:               nil,
			deliberateCommit: true,
			wantKind:         SendOutcomeNoticeNothingSent,
		},
		{
			name:     "unavailable_evidence",
			ev:       &SealedEvidence{Source: "gemini_input_transcription", Unavailable: true, Text: "Tell Build in Atlas the test passed", Final: true},
			wantKind: SendOutcomeQuiet,
		},
		{
			name:     "partial_only_no_draft_no_name",
			ev:       &SealedEvidence{Source: "openai_input_transcription", Text: "Tell Build in Atlas", Final: false},
			wantKind: SendOutcomeClarifyRecipient,
		},
		{
			name:     "conflicting_evidence",
			ev:       &SealedEvidence{Source: "openai_input_transcription", Conflicting: true, Final: false},
			wantKind: SendOutcomeClarifyRecipient,
		},
		{
			name:     "canceled_evidence",
			ev:       &SealedEvidence{Source: "openai_input_transcription", Canceled: true, Final: false},
			wantKind: SendOutcomeQuiet,
		},
		{
			name:     "withdrawn_phrase_in_evidence",
			ev:       &SealedEvidence{Source: "openai_input_transcription", Text: "Tell Build in Atlas never mind", Final: true},
			wantKind: SendOutcomeQuiet,
		},
		{
			name:     "unrelated_no_intent",
			ev:       &SealedEvidence{Source: "openai_input_transcription", Text: "what a nice day", Final: true},
			wantKind: SendOutcomeQuiet,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disp := NewSimDispatcher(dir)
			sink := &memDraftSink{}
			sess, epoch := newTestEnforcedSession(t, dir, disp, sink)

			out, err := sess.GuardedSend(context.Background(), SendInput{
				Origin:           ground.OriginSpeech,
				TurnEpoch:        epoch,
				TurnKey:          EvidenceTurnKey{Epoch: epoch, UtteranceID: "u_fc", StreamID: 1},
				RequestID:        "req_fc",
				UtteranceID:      "u_fc",
				Call:             ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
				Evidence:         tc.ev,
				DeliberateCommit: tc.deliberateCommit,
			})
			if err != nil {
				t.Fatalf("GuardedSend: %v", err)
			}
			if out.Kind != tc.wantKind {
				t.Fatalf("outcome.Kind = %q, want %q (verdict=%+v)", out.Kind, tc.wantKind, out.Verdict)
			}
			if len(disp.SentDMs()) != 0 {
				t.Fatalf("dispatched %d times, want 0", len(disp.SentDMs()))
			}
			if len(sink.Proposals()) != 0 {
				t.Fatalf("created %d drafts, want 0", len(sink.Proposals()))
			}
			assertNoNameInOutboundFrames(t, sess.OutboundMessages(), "build", "atlas", "canary-zebra")
		})
	}
}

// TestGuardedSend_WithdrawTurnBeforeDispatch verifies the same-turn cancel
// stub hook (#12459): withdrawing a turn between target resolution and state
// mark aborts with zero dispatches.
func TestGuardedSend_WithdrawTurnBeforeDispatch(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	disp := NewSimDispatcher(dir)
	sess, epoch := newTestEnforcedSession(t, dir, disp, nil)
	fp := computeSimFingerprint(dir[0])
	key := EvidenceTurnKey{Epoch: epoch, UtteranceID: "u_wd", StreamID: 1}

	out, err := sess.GuardedSend(context.Background(), SendInput{
		Origin:            ground.OriginUIGesture,
		TurnEpoch:         epoch,
		TurnKey:           key,
		RequestID:         "req_wd",
		ActionID:          "act_wd",
		Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "Any update?"},
		PinnedAgentID:     "build",
		PinnedFingerprint: fp,
		ExecGate: func(_ context.Context) error {
			// Simulate same-turn cancel arriving right before step 5 mark/dispatch.
			sess.WithdrawTurn(key)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("GuardedSend: %v", err)
	}
	if !out.Withdrawn || out.Kind != SendOutcomeBlocked {
		t.Fatalf("outcome = %+v, want Blocked+Withdrawn", out)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("withdrawn send dispatched %d times, want 0", len(disp.SentDMs()))
	}
}

// TestGuardedSend_PinnedEmptyFingerprintFailsClosed verifies design amendment 1
// (G3b carry-over): pinned dispatch with an empty fingerprint fails closed with
// zero dispatches.
func TestGuardedSend_PinnedEmptyFingerprintFailsClosed(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	disp := NewSimDispatcher(dir)
	sess, epoch := newTestEnforcedSession(t, dir, disp, nil)

	out, err := sess.GuardedSend(context.Background(), SendInput{
		Origin:            ground.OriginDraftConfirmed,
		TurnEpoch:         epoch,
		RequestID:         "req_empty_fp",
		ActionID:          "act_empty_fp",
		Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
		PinnedAgentID:     "build",
		PinnedFingerprint: "",
	})
	if err != nil {
		t.Fatalf("GuardedSend: %v", err)
	}
	if out.Kind != SendOutcomeBlocked || out.ToolResult == nil || out.ToolResult.Outcome != ToolOutcomeDenied {
		t.Fatalf("outcome = %+v, want Blocked with denied tool.result", out)
	}
	if out.ToolResult.ActionID != "act_empty_fp" {
		t.Fatalf("tool.result.ActionID = %q, want act_empty_fp", out.ToolResult.ActionID)
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("empty fingerprint dispatched %d times, want 0", len(disp.SentDMs()))
	}
}

// controlledOrderDispatcher holds action 1's Dispatch until released so action
// 2's receipt arrives first (Test M-R: reversed receipts, design §4.6 & §6.3).
type controlledOrderDispatcher struct {
	*SimDispatcher
	holdReqID   string
	enteredHold chan struct{}
	releaseHold chan struct{}
}

func (d *controlledOrderDispatcher) Dispatch(ctx context.Context, req DispatchRequest) (DispatchReceipt, error) {
	if req.RequestID == d.holdReqID {
		close(d.enteredHold)
		<-d.releaseHold
	}
	return d.SimDispatcher.Dispatch(ctx, req)
}

// TestGuardedSend_MR_ReversedReceiptsSettleOwnActionIDs implements design §4.6
// / §6.3 test M-R: two actions in flight simultaneously, receipts arriving in
// reverse order -> 2 sends total, each tool.result echoes its exact
// (request_id, action_id) so neither action settles from the other's receipt.
func TestGuardedSend_MR_ReversedReceiptsSettleOwnActionIDs(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Red", Role: "build", Allowed: true},
		{AgentID: "build-blue", Project: "blue", DisplayName: "Build Blue", Role: "build", Allowed: true},
	}
	simDisp := NewSimDispatcher(dir)
	ctrl := &controlledOrderDispatcher{
		SimDispatcher: simDisp,
		holdReqID:     "req_mr_1",
		enteredHold:   make(chan struct{}),
		releaseHold:   make(chan struct{}),
	}
	sink := &memDraftSink{}
	sess, epoch := newTestEnforcedSession(t, dir, ctrl, sink)
	fpRed := computeSimFingerprint(dir[0])
	fpBlue := computeSimFingerprint(dir[1])
	draftBlueID, err := sink.CreateDraft(context.Background(), DraftProposal{
		SessionID: "vs_guarded_test",
		RequestID: "req_mr_2_draft",
		Target:    ResolvedTarget{AgentID: "build-blue", ProjectID: "blue", Fingerprint: fpBlue},
		Body:      "Ship it",
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}

	var wg sync.WaitGroup
	var out1, out2 SendOutcome
	var err1, err2 error

	wg.Add(1)
	go func() {
		defer wg.Done()
		in1, buildErr := NewUIGestureSendInput(UIGestureSendRequest{
			TurnEpoch:         epoch,
			RequestID:         "req_mr_1",
			ActionID:          "act_mr_1",
			PinnedAgentID:     "build-red",
			PinnedFingerprint: fpRed,
			Body:              "Any update?",
		})
		if buildErr != nil {
			err1 = buildErr
			return
		}
		out1, err1 = sess.GuardedSend(context.Background(), in1)
	}()

	select {
	case <-ctrl.enteredHold:
	case <-time.After(5 * time.Second):
		t.Fatal("action 1 never entered Dispatch")
	}

	// Launch action 2 while action 1 is still blocked inside Dispatch; action 2
	// completes and emits its tool.result BEFORE action 1 is released.
	in2, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
		TurnEpoch: epoch,
		RequestID: "req_mr_2",
		ActionID:  "act_mr_2",
		DraftRef: DraftRef{
			DraftID:   draftBlueID,
			SessionID: "vs_guarded_test",
			RequestID: "req_mr_2",
			Revision:  1,
		},
		PinnedAgentID:     "build-blue",
		PinnedFingerprint: fpBlue,
		Body:              "Ship it",
	})
	if err != nil {
		t.Fatalf("NewDraftConfirmedSendInput: %v", err)
	}
	out2, err2 = sess.GuardedSend(context.Background(), in2)
	if err2 != nil {
		t.Fatalf("action 2 failed: %v", err2)
	}

	// Now release action 1 so receipts arrive strictly in reverse order (2, then 1).
	close(ctrl.releaseHold)
	wg.Wait()
	if err1 != nil {
		t.Fatalf("action 1 failed: %v", err1)
	}

	if out1.Kind != SendOutcomeDispatched || out2.Kind != SendOutcomeDispatched {
		t.Fatalf("outcomes = (%q, %q), want both dispatched", out1.Kind, out2.Kind)
	}
	if len(simDisp.SentDMs()) != 2 {
		t.Fatalf("total sends = %d, want 2", len(simDisp.SentDMs()))
	}

	var results []ToolResultMessage
	for _, m := range sess.OutboundMessages() {
		if tr, ok := m.(ToolResultMessage); ok {
			results = append(results, tr)
		}
	}
	if len(results) != 2 {
		t.Fatalf("tool.result count = %d, want 2", len(results))
	}
	// First emitted receipt MUST be action 2; second MUST be action 1.
	if results[0].RequestID != "req_mr_2" || results[0].ActionID != "act_mr_2" || results[0].Recipient != "build-blue" {
		t.Fatalf("first receipt = %+v, want req_mr_2 / act_mr_2 / build-blue", results[0])
	}
	if results[1].RequestID != "req_mr_1" || results[1].ActionID != "act_mr_1" || results[1].Recipient != "build-red" {
		t.Fatalf("second receipt = %+v, want req_mr_1 / act_mr_1 / build-red", results[1])
	}
}

// TestGuardedSend_ConcurrentDuplicateRequestIDDispatchesOnce verifies the CAS
// sendingRequests guard under -race: N concurrent sends with the same RequestID
// produce exactly 1 dispatch.
func TestGuardedSend_ConcurrentDuplicateRequestIDDispatchesOnce(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
	}
	simDisp := NewSimDispatcher(dir)
	ctrl := &controlledOrderDispatcher{
		SimDispatcher: simDisp,
		holdReqID:     "req_dup_cas",
		enteredHold:   make(chan struct{}),
		releaseHold:   make(chan struct{}),
	}
	sink := &memDraftSink{}
	sess, epoch := newTestEnforcedSession(t, dir, ctrl, sink)
	fp := computeSimFingerprint(dir[0])
	draftID, err := sink.CreateDraft(context.Background(), DraftProposal{
		SessionID: "vs_guarded_test",
		RequestID: "req_dup_cas_draft",
		Target:    ResolvedTarget{AgentID: "build", ProjectID: "atlas", Fingerprint: fp},
		Body:      "deploy",
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		in, _ := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
			TurnEpoch: epoch,
			RequestID: "req_dup_cas",
			ActionID:  "act_1",
			DraftRef: DraftRef{
				DraftID:   draftID,
				SessionID: "vs_guarded_test",
				RequestID: "req_dup_cas",
				Revision:  1,
			},
			PinnedAgentID:     "build",
			PinnedFingerprint: fp,
			Body:              "deploy",
		})
		_, _ = sess.GuardedSend(context.Background(), in)
	}()

	<-ctrl.enteredHold

	// Fire 8 concurrent duplicate calls while the first is in flight.
	const dupes = 8
	var dupWG sync.WaitGroup
	dupWG.Add(dupes)
	for i := range dupes {
		go func(idx int) {
			defer dupWG.Done()
			in, _ := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
				TurnEpoch: epoch,
				RequestID: "req_dup_cas",
				ActionID:  fmt.Sprintf("act_dup_%d", idx),
				DraftRef: DraftRef{
					DraftID:   draftID,
					SessionID: "vs_guarded_test",
					RequestID: "req_dup_cas",
					Revision:  1,
				},
				PinnedAgentID:     "build",
				PinnedFingerprint: fp,
				Body:              "deploy",
			})
			out, err := sess.GuardedSend(context.Background(), in)
			if err != nil {
				t.Errorf("dup %d err: %v", idx, err)
			}
			if out.Kind != SendOutcomeBlocked {
				t.Errorf("dup %d outcome = %q, want blocked", idx, out.Kind)
			}
		}(i)
	}
	dupWG.Wait()
	close(ctrl.releaseHold)
	wg.Wait()

	if got := simDisp.DispatchCalls("req_dup_cas"); got != 1 {
		t.Fatalf("DispatchCalls = %d, want exactly 1", got)
	}
}

// TestToGroundSealedEvidence verifies the canonical evidence boundary adapter.
func TestToGroundSealedEvidence(t *testing.T) {
	if got := toGroundSealedEvidence(nil); got != nil {
		t.Fatalf("nil -> %+v, want nil", got)
	}
	if got := toGroundSealedEvidence(&SealedEvidence{Unavailable: true, Final: true, Text: "Tell Build"}); got != nil {
		t.Fatalf("Unavailable -> %+v, want nil", got)
	}
	partial := toGroundSealedEvidence(&SealedEvidence{Final: false, Text: "Tell Build"})
	if partial == nil || partial.Final || !partial.PartialOnly || partial.Text != "" {
		t.Fatalf("PartialOnly -> %+v, want Final=false PartialOnly=true Text=''", partial)
	}
	final := toGroundSealedEvidence(&SealedEvidence{Final: true, Text: "Tell Build the test passed", Source: "openai_input_transcription"})
	if final == nil || !final.Final || final.PartialOnly || final.Text != "Tell Build the test passed" {
		t.Fatalf("Final -> %+v, want Final=true with exact text", final)
	}
}

// TestGuardedSend_NonSpeechOriginRequiresPinAndDraftRef verifies that
// non-speech origins (ui_gesture and draft_confirmed) never resolve from hints
// and fail closed on every missing or invalid pin/DraftRef combination, while
// valid pinned inputs dispatch exactly once.
func TestGuardedSend_NonSpeechOriginRequiresPinAndDraftRef(t *testing.T) {
	dir := []DirectoryAgent{
		{AgentID: "build", Project: "atlas", DisplayName: "Build", Role: "build", Allowed: true},
		{AgentID: "canary-zebra", Project: "atlas", DisplayName: "Canary Zebra", Role: "canary", Allowed: true},
	}
	fpBuild := computeSimFingerprint(dir[0])
	fpCanary := computeSimFingerprint(dir[1])

	makeLiveSession := func(t *testing.T, withSink bool) (*Session, uint64, *SimDispatcher, *memDraftSink, string) {
		t.Helper()
		disp := NewSimDispatcher(dir)
		var sink *memDraftSink
		var sinkIface DraftSink
		if withSink {
			sink = &memDraftSink{}
			sinkIface = sink
		}
		sess, epoch := newTestEnforcedSession(t, dir, disp, sinkIface)
		draftID := ""
		if sink != nil {
			var err error
			draftID, err = sink.CreateDraft(context.Background(), DraftProposal{
				SessionID: "vs_guarded_test",
				RequestID: "req_speech_seed",
				Target:    ResolvedTarget{AgentID: "build", ProjectID: "atlas", Fingerprint: fpBuild},
				Body:      "hello",
			})
			if err != nil {
				t.Fatalf("CreateDraft: %v", err)
			}
		}
		return sess, epoch, disp, sink, draftID
	}

	negCases := []struct {
		name     string
		withSink bool
		build    func(epoch uint64, sink *memDraftSink, draftID string) SendInput
	}{
		{
			name:     "draft_confirmed_hints_only_no_pin_no_draft_ref",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:    ground.OriginDraftConfirmed,
					TurnEpoch: epoch,
					RequestID: "r_neg",
					ActionID:  "a_neg",
					Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
				}
			},
		},
		{
			name:     "draft_confirmed_pinned_nil_draft_ref",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          nil,
				}
			},
		},
		{
			name:     "draft_confirmed_empty_draft_id",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: "", SessionID: "vs_guarded_test", RequestID: "r_neg", Revision: 1},
				}
			},
		},
		{
			name:     "draft_confirmed_zero_revision",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, draftID string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: draftID, SessionID: "vs_guarded_test", RequestID: "r_neg", Revision: 0},
				}
			},
		},
		{
			name:     "draft_confirmed_wrong_session_draft_ref",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, draftID string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: draftID, SessionID: "vs_other_session", RequestID: "r_neg", Revision: 1},
				}
			},
		},
		{
			name:     "draft_confirmed_wrong_request_draft_ref",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, draftID string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: draftID, SessionID: "vs_guarded_test", RequestID: "r_other", Revision: 1},
				}
			},
		},
		{
			name:     "draft_confirmed_unknown_draft_id",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: "draft_unknown", SessionID: "vs_guarded_test", RequestID: "r_neg", Revision: 1},
				}
			},
		},
		{
			name:     "draft_confirmed_stale_revision",
			withSink: true,
			build: func(epoch uint64, sink *memDraftSink, draftID string) SendInput {
				sink.BumpRevision(draftID) // stored is now revision 2
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: draftID, SessionID: "vs_guarded_test", RequestID: "r_neg", Revision: 1},
				}
			},
		},
		{
			name:     "draft_confirmed_fingerprint_mismatch",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, draftID string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpCanary,
					DraftRef:          &DraftRef{DraftID: draftID, SessionID: "vs_guarded_test", RequestID: "r_neg", Revision: 1},
				}
			},
		},
		{
			name:     "draft_confirmed_missing_pinned_agent_id",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, draftID string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
					PinnedAgentID:     "",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: draftID, SessionID: "vs_guarded_test", RequestID: "r_neg", Revision: 1},
				}
			},
		},
		{
			name:     "draft_confirmed_empty_body",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, draftID string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "   "},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: draftID, SessionID: "vs_guarded_test", RequestID: "r_neg", Revision: 1},
				}
			},
		},
		{
			name:     "draft_confirmed_nil_draft_sink",
			withSink: false,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:            ground.OriginDraftConfirmed,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
					DraftRef:          &DraftRef{DraftID: "draft_0001", SessionID: "vs_guarded_test", RequestID: "r_neg", Revision: 1},
				}
			},
		},
		{
			name:     "ui_gesture_hints_only_no_pin",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:    ground.OriginUIGesture,
					TurnEpoch: epoch,
					RequestID: "r_neg",
					ActionID:  "a_neg",
					Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
				}
			},
		},
		{
			name:     "ui_gesture_missing_pinned_agent_id",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:            ground.OriginUIGesture,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
					PinnedFingerprint: fpBuild,
				}
			},
		},
		{
			name:     "ui_gesture_missing_pinned_fingerprint",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:        ground.OriginUIGesture,
					TurnEpoch:     epoch,
					RequestID:     "r_neg",
					ActionID:      "a_neg",
					Call:          ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
					PinnedAgentID: "build",
				}
			},
		},
		{
			name:     "ui_gesture_empty_body",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:            ground.OriginUIGesture,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{Body: ""},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpBuild,
				}
			},
		},
		{
			name:     "ui_gesture_unknown_agent_id",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:            ground.OriginUIGesture,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
					PinnedAgentID:     "nonexistent-agent",
					PinnedFingerprint: fpBuild,
				}
			},
		},
		{
			name:     "ui_gesture_fingerprint_mismatch",
			withSink: true,
			build: func(epoch uint64, _ *memDraftSink, _ string) SendInput {
				return SendInput{
					Origin:            ground.OriginUIGesture,
					TurnEpoch:         epoch,
					RequestID:         "r_neg",
					ActionID:          "a_neg",
					Call:              ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "hello"},
					PinnedAgentID:     "build",
					PinnedFingerprint: fpCanary,
				}
			},
		},
	}

	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			sess, epoch, disp, sink, draftID := makeLiveSession(t, tc.withSink)
			out, err := sess.GuardedSend(context.Background(), tc.build(epoch, sink, draftID))
			if err != nil {
				t.Fatalf("GuardedSend unexpected error: %v", err)
			}
			if out.ToolResult == nil || out.ToolResult.Outcome != ToolOutcomeDenied {
				t.Fatalf("outcome = %+v, want denied tool.result", out)
			}
			if out.ToolResult.ActionID != "a_neg" {
				t.Fatalf("tool.result.ActionID = %q, want a_neg", out.ToolResult.ActionID)
			}
			if len(disp.SentDMs()) != 0 {
				t.Fatalf("dispatched %d times, want 0", len(disp.SentDMs()))
			}
			assertNoNameInOutboundFrames(t, sess.OutboundMessages(), "build", "atlas", "canary-zebra", "nonexistent-agent")
		})
	}

	// Positive controls: properly constructed ui_gesture and draft_confirmed
	// inputs each dispatch exactly once.
	t.Run("positive_ui_gesture", func(t *testing.T) {
		sess, epoch, disp, _, _ := makeLiveSession(t, true)
		in, err := NewUIGestureSendInput(UIGestureSendRequest{
			TurnEpoch:         epoch,
			RequestID:         "r_pos_ui",
			ActionID:          "a_pos_ui",
			PinnedAgentID:     "build",
			PinnedFingerprint: fpBuild,
			Body:              "Any update?",
		})
		if err != nil {
			t.Fatalf("NewUIGestureSendInput: %v", err)
		}
		out, err := sess.GuardedSend(context.Background(), in)
		if err != nil || out.Kind != SendOutcomeDispatched || len(disp.SentDMs()) != 1 {
			t.Fatalf("positive ui_gesture failed: out=%+v err=%v dms=%d", out, err, len(disp.SentDMs()))
		}
	})

	t.Run("positive_draft_confirmed", func(t *testing.T) {
		sess, epoch, disp, _, draftID := makeLiveSession(t, true)
		in, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
			TurnEpoch: epoch,
			RequestID: "r_pos_draft",
			ActionID:  "a_pos_draft",
			DraftRef: DraftRef{
				DraftID:   draftID,
				SessionID: "vs_guarded_test",
				RequestID: "r_pos_draft",
				Revision:  1,
			},
			PinnedAgentID:     "build",
			PinnedFingerprint: fpBuild,
			Body:              "hello",
		})
		if err != nil {
			t.Fatalf("NewDraftConfirmedSendInput: %v", err)
		}
		out, err := sess.GuardedSend(context.Background(), in)
		if err != nil || out.Kind != SendOutcomeDispatched || len(disp.SentDMs()) != 1 {
			t.Fatalf("positive draft_confirmed failed: out=%+v err=%v dms=%d", out, err, len(disp.SentDMs()))
		}
	})
}

// TestNewNonSpeechSendInputConstructors verifies that typed constructors reject
// every missing required field with ErrInvalidSendInput and never populate hints.
func TestNewNonSpeechSendInputConstructors(t *testing.T) {
	if _, err := NewUIGestureSendInput(UIGestureSendRequest{PinnedAgentID: "b", PinnedFingerprint: "fp", Body: "hi"}); err == nil {
		t.Fatal("expected error for missing RequestID")
	}
	if _, err := NewUIGestureSendInput(UIGestureSendRequest{RequestID: "r", PinnedFingerprint: "fp", Body: "hi"}); err == nil {
		t.Fatal("expected error for missing PinnedAgentID")
	}
	if _, err := NewUIGestureSendInput(UIGestureSendRequest{RequestID: "r", PinnedAgentID: "b", Body: "hi"}); err == nil {
		t.Fatal("expected error for missing PinnedFingerprint")
	}
	if _, err := NewUIGestureSendInput(UIGestureSendRequest{RequestID: "r", PinnedAgentID: "b", PinnedFingerprint: "fp"}); err == nil {
		t.Fatal("expected error for missing Body")
	}
	uiIn, err := NewUIGestureSendInput(UIGestureSendRequest{RequestID: "r", ActionID: "a", PinnedAgentID: "b", PinnedFingerprint: "fp", Body: "hi"})
	if err != nil {
		t.Fatalf("valid NewUIGestureSendInput failed: %v", err)
	}
	if uiIn.Origin != ground.OriginUIGesture || uiIn.Call.TargetHint != "" || uiIn.Call.ProjectHint != "" {
		t.Fatalf("unexpected uiIn: %+v", uiIn)
	}

	validRef := DraftRef{DraftID: "d1", SessionID: "s1", RequestID: "r1", Revision: 1}
	if _, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{DraftRef: validRef, PinnedAgentID: "b", PinnedFingerprint: "fp", Body: "hi"}); err == nil {
		t.Fatal("expected error for missing RequestID")
	}
	if _, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{RequestID: "r1", DraftRef: DraftRef{SessionID: "s1", RequestID: "r1", Revision: 1}, PinnedAgentID: "b", PinnedFingerprint: "fp", Body: "hi"}); err == nil {
		t.Fatal("expected error for missing DraftID")
	}
	if _, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{RequestID: "r1", DraftRef: DraftRef{DraftID: "d1", RequestID: "r1", Revision: 1}, PinnedAgentID: "b", PinnedFingerprint: "fp", Body: "hi"}); err == nil {
		t.Fatal("expected error for missing DraftRef.SessionID")
	}
	if _, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{RequestID: "r1", DraftRef: DraftRef{DraftID: "d1", SessionID: "s1", RequestID: "r_other", Revision: 1}, PinnedAgentID: "b", PinnedFingerprint: "fp", Body: "hi"}); err == nil {
		t.Fatal("expected error for mismatched DraftRef.RequestID")
	}
	if _, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{RequestID: "r1", DraftRef: DraftRef{DraftID: "d1", SessionID: "s1", RequestID: "r1", Revision: 0}, PinnedAgentID: "b", PinnedFingerprint: "fp", Body: "hi"}); err == nil {
		t.Fatal("expected error for zero Revision")
	}
	if _, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{RequestID: "r1", DraftRef: validRef, PinnedFingerprint: "fp", Body: "hi"}); err == nil {
		t.Fatal("expected error for missing PinnedAgentID")
	}
	if _, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{RequestID: "r1", DraftRef: validRef, PinnedAgentID: "b", Body: "hi"}); err == nil {
		t.Fatal("expected error for missing PinnedFingerprint")
	}
	if _, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{RequestID: "r1", DraftRef: validRef, PinnedAgentID: "b", PinnedFingerprint: "fp"}); err == nil {
		t.Fatal("expected error for missing Body")
	}
	dcIn, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{RequestID: "r1", ActionID: "a1", DraftRef: validRef, PinnedAgentID: "b", PinnedFingerprint: "fp", Body: "hi"})
	if err != nil {
		t.Fatalf("valid NewDraftConfirmedSendInput failed: %v", err)
	}
	if dcIn.Origin != ground.OriginDraftConfirmed || dcIn.DraftRef == nil || dcIn.Call.TargetHint != "" || dcIn.Call.ProjectHint != "" {
		t.Fatalf("unexpected dcIn: %+v", dcIn)
	}
}
