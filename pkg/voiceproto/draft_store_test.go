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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

type draftTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newDraftTestClock() *draftTestClock {
	return &draftTestClock{now: time.Date(2026, 12, 22, 19, 0, 0, 0, time.UTC)}
}

func (c *draftTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *draftTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type draftTestDispatcher struct {
	mu                sync.Mutex
	agents            []DirectoryAgent
	dispatchCount     atomic.Int64
	reconcileCount    atomic.Int64
	lastDispatchReq   DispatchRequest
	forceUnknownNext  bool
	forceDispatchErr  error
	forceRateLimit    bool
	reconcileReceipts map[string]DispatchReceipt
	dispatchHook      func(req DispatchRequest) (DispatchReceipt, error, bool)
}

func newDraftTestDispatcher(agents []DirectoryAgent) *draftTestDispatcher {
	return &draftTestDispatcher{
		agents:            append([]DirectoryAgent(nil), agents...),
		reconcileReceipts: make(map[string]DispatchReceipt),
	}
}

func (d *draftTestDispatcher) setAgents(agents []DirectoryAgent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.agents = append([]DirectoryAgent(nil), agents...)
}

func (d *draftTestDispatcher) ResolveTarget(_ context.Context, req ResolveTargetRequest) (ResolveTargetResult, error) {
	d.mu.Lock()
	agents := append([]DirectoryAgent(nil), d.agents...)
	d.mu.Unlock()
	sim := NewSimDispatcher(agents)
	return sim.ResolveTarget(context.Background(), req)
}

func (d *draftTestDispatcher) Dispatch(_ context.Context, req DispatchRequest) (DispatchReceipt, error) {
	if !req.Authorization.Valid() {
		return DispatchReceipt{RequestID: req.RequestID, Outcome: ToolOutcomeDenied, Reason: "dispatch authorization required"}, nil
	}
	d.dispatchCount.Add(1)
	d.mu.Lock()
	d.lastDispatchReq = req
	hook := d.dispatchHook
	forceErr := d.forceDispatchErr
	forceUnknown := d.forceUnknownNext
	d.forceUnknownNext = false
	forceRateLimit := d.forceRateLimit
	agents := append([]DirectoryAgent(nil), d.agents...)
	d.mu.Unlock()

	if hook != nil {
		if rec, err, handled := hook(req); handled {
			return rec, err
		}
	}
	if forceErr != nil {
		return DispatchReceipt{}, forceErr
	}
	if forceRateLimit {
		return DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   ToolOutcomeDenied,
			Recipient: req.TargetHint,
			Project:   req.ProjectHint,
			Reason:    "delegate send rate limited",
		}, nil
	}

	sim := NewSimDispatcher(agents)
	res, _ := sim.ResolveTarget(context.Background(), ResolveTargetRequest{
		TargetHint:        req.TargetHint,
		ProjectHint:       req.ProjectHint,
		PinnedAgentID:     req.PinnedAgentID,
		PinnedFingerprint: req.PinnedFingerprint,
	})
	if res.Outcome == ResolveOutcomeStaleDestination {
		return DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   ToolOutcomeDenied,
			Recipient: req.TargetHint,
			Project:   req.ProjectHint,
			Reason:    "pinned destination changed; confirmation required",
		}, nil
	}
	if res.Outcome != ResolveOutcomeResolved || res.Target == nil {
		return DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   ToolOutcomeDenied,
			Recipient: req.TargetHint,
			Project:   req.ProjectHint,
			Reason:    "no accessible agent matched request",
		}, nil
	}
	if forceUnknown {
		d.mu.Lock()
		d.reconcileReceipts[req.RequestID] = DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   ToolOutcomeAccepted,
			MessageID: "msg_reconciled_" + req.RequestID,
			Recipient: res.Target.AgentSlug,
			Project:   res.Target.ProjectSlug,
		}
		d.mu.Unlock()
		return DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   ToolOutcomeUnknown,
			Recipient: res.Target.AgentSlug,
			Project:   res.Target.ProjectSlug,
			Reason:    "delivery unconfirmed",
		}, nil
	}
	return DispatchReceipt{
		RequestID: req.RequestID,
		Outcome:   ToolOutcomeAccepted,
		MessageID: fmt.Sprintf("msg_%d", d.dispatchCount.Load()),
		Recipient: res.Target.AgentSlug,
		Project:   res.Target.ProjectSlug,
	}, nil
}

func (d *draftTestDispatcher) Reconcile(_ context.Context, requestID string) (DispatchReceipt, error) {
	d.reconcileCount.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	if rec, ok := d.reconcileReceipts[requestID]; ok {
		return rec, nil
	}
	return DispatchReceipt{
		RequestID: requestID,
		Outcome:   ToolOutcomeUnknown,
		Reason:    "no durable record found for request",
	}, nil
}

func newDraftHarness(t *testing.T, caps []string, agents []DirectoryAgent, clk *draftTestClock) (*Session, *draftTestDispatcher, SessionReadyMessage) {
	t.Helper()
	if clk == nil {
		clk = newDraftTestClock()
	}
	if agents == nil {
		agents = []DirectoryAgent{
			{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: true},
			{AgentID: "deploy", Project: "atlas", DisplayName: "Deploy", Allowed: true},
		}
	}
	disp := newDraftTestDispatcher(agents)
	sess := NewSession(NewSimProvider(), disp, SessionConfig{
		SessionID:            "vs_draft_test",
		UserID:               "user_alice",
		ConversationID:       "conv_voice_1",
		Clock:                clk.Now,
		EnforcePreSendGround: true,
		DraftTTL:             120 * time.Second,
		Directory:            agents,
	})
	sess.SetAutoTurnsAllowed(true)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: caps,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	return sess, disp, ready
}

func createTestDraft(t *testing.T, sess *Session, reqID, target, project, body, transcript string) DraftUpdateMessage {
	t.Helper()
	out, err := sess.GuardedSend(context.Background(), SendInput{
		Origin:      ground.OriginSpeech,
		TurnEpoch:   sess.Epoch(),
		TurnKey:     EvidenceTurnKey{Epoch: sess.Epoch(), UtteranceID: "utt_" + reqID, StreamID: 1},
		RequestID:   reqID,
		UtteranceID: "utt_" + reqID,
		Call: ground.ProposedCall{
			TargetHint:  target,
			ProjectHint: project,
			Body:        body,
		},
		Evidence: &SealedEvidence{
			Source: "openai_input_audio_transcription",
			Text:   transcript,
			Final:  true,
		},
	})
	if err != nil {
		t.Fatalf("GuardedSend: %v", err)
	}
	if out.Kind != SendOutcomeDrafted {
		t.Fatalf("outcome = %q (verdict=%+v), want drafted", out.Kind, out.Verdict)
	}
	msgs, _ := sess.DrainOutbound()
	var last *DraftUpdateMessage
	for _, m := range msgs {
		if du, ok := m.(DraftUpdateMessage); ok && du.State == DraftStateDraft {
			cp := du
			last = &cp
		}
	}
	if last == nil {
		t.Fatalf("expected draft.update(state=draft), got %#v", msgs)
	}
	return *last
}

func collectDraftUpdates(msgs []Message) []DraftUpdateMessage {
	var out []DraftUpdateMessage
	for _, m := range msgs {
		if du, ok := m.(DraftUpdateMessage); ok {
			out = append(out, du)
		}
	}
	return out
}

func collectToolResults(msgs []Message) []ToolResultMessage {
	var out []ToolResultMessage
	for _, m := range msgs {
		if tr, ok := m.(ToolResultMessage); ok {
			out = append(out, tr)
		}
	}
	return out
}

// TestCapabilityNegotiation_O5Matrix verifies independent capability
// negotiation for draft, recall, and auto_turns (together, each alone, and
// legacy peers) while preserving feed/time_zone negotiation.
func TestCapabilityNegotiation_O5Matrix(t *testing.T) {
	cases := []struct {
		name          string
		autoAllowed   bool
		draftAllowed  bool
		recallAllowed bool
		helloCaps     []string
		wantAuto      bool
		wantDraft     bool
		wantRecall    bool
		feedCorr      bool
		timeZone      string
	}{
		{
			name:          "all_three_together",
			autoAllowed:   true,
			draftAllowed:  true,
			recallAllowed: true,
			helloCaps:     []string{CapabilityAutoTurns, CapabilityDraft, CapabilityRecall},
			wantAuto:      true,
			wantDraft:     true,
			wantRecall:    true,
			feedCorr:      true,
			timeZone:      "America/Los_Angeles",
		},
		{
			name:          "draft_and_recall_together",
			autoAllowed:   false,
			draftAllowed:  true,
			recallAllowed: true,
			helloCaps:     []string{CapabilityDraft, CapabilityRecall},
			wantDraft:     true,
			wantRecall:    true,
		},
		{
			name:          "draft_alone",
			autoAllowed:   true,
			draftAllowed:  true,
			recallAllowed: true,
			helloCaps:     []string{CapabilityDraft},
			wantDraft:     true,
		},
		{
			name:          "recall_alone",
			autoAllowed:   true,
			draftAllowed:  true,
			recallAllowed: true,
			helloCaps:     []string{CapabilityRecall},
			wantRecall:    true,
		},
		{
			name:          "old_peer_no_capabilities",
			autoAllowed:   true,
			draftAllowed:  true,
			recallAllowed: true,
			helloCaps:     nil,
		},
		{
			name:          "client_requests_draft_hub_disallows",
			autoAllowed:   true,
			draftAllowed:  false,
			recallAllowed: false,
			helloCaps:     []string{CapabilityDraft, CapabilityRecall},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			da := tc.draftAllowed
			sess := NewSession(NewSimProvider(), newDraftTestDispatcher(nil), SessionConfig{
				SessionID:            "vs_cap_" + tc.name,
				FeedCorrelation:      tc.feedCorr,
				EnforcePreSendGround: true,
				DraftAllowed:         &da,
				RecallAllowed:        tc.recallAllowed,
			})
			sess.SetAutoTurnsAllowed(tc.autoAllowed)
			if tc.timeZone != "" {
				sess.SetBrowserTimeZone(tc.timeZone)
			}
			ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V:            ProtocolVersion,
				Type:         TypeSessionHello,
				ClientKind:   ClientKindWeb,
				Audio:        DefaultAudioFormat(),
				Capabilities: tc.helloCaps,
				TimeZone:     tc.timeZone,
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			if ready.AutoTurns != tc.wantAuto || sess.AutoTurnsNegotiated() != tc.wantAuto {
				t.Fatalf("auto_turns ready=%v sess=%v, want %v", ready.AutoTurns, sess.AutoTurnsNegotiated(), tc.wantAuto)
			}
			if ready.Draft != tc.wantDraft || sess.DraftNegotiated() != tc.wantDraft {
				t.Fatalf("draft ready=%v sess=%v, want %v", ready.Draft, sess.DraftNegotiated(), tc.wantDraft)
			}
			if ready.Recall != tc.wantRecall || sess.RecallNegotiated() != tc.wantRecall {
				t.Fatalf("recall ready=%v sess=%v, want %v", ready.Recall, sess.RecallNegotiated(), tc.wantRecall)
			}
			if tc.timeZone != "" && (sess.ListenerContext("").Zone == nil || sess.ListenerContext("").Zone.String() != tc.timeZone) {
				t.Fatalf("time_zone not preserved: got %v, want %q", sess.ListenerContext("").Zone, tc.timeZone)
			}
			// Verify wire serialization omits draft/recall when not granted.
			raw, err := MarshalMessage(ready)
			if err != nil {
				t.Fatalf("MarshalMessage: %v", err)
			}
			if !tc.wantDraft && strings.Contains(string(raw), `"draft"`) {
				t.Fatalf("ungranted draft leaked into session.ready JSON: %s", raw)
			}
			if !tc.wantRecall && strings.Contains(string(raw), `"recall"`) {
				t.Fatalf("ungranted recall leaked into session.ready JSON: %s", raw)
			}
		})
	}
}

// TestDiscrepancy5_DraftCapabilityAlignedWithEnforcePreSendGround verifies
// that SessionReadyMessage.Draft and SessionReadyMessage.Capabilities align
// with EnforcePreSendGround at runtime: a non-enforcing Hub never grants
// "draft" (even if the client requests it or DraftAllowed is set), while an
// enforcing Hub grants "draft" to capable clients and preserves O5 old-peer
// negotiation (no grant + no-send legacy guidance) when the client omits it.
func TestDiscrepancy5_DraftCapabilityAlignedWithEnforcePreSendGround(t *testing.T) {
	trueVal := true
	cases := []struct {
		name         string
		enforce      bool
		draftAllowed *bool
		extSubproto  bool
		helloCaps    []string
		wantDraft    bool
		wantCapToken bool
	}{
		{
			name:         "non_enforcing_hub_never_grants_draft_default",
			enforce:      false,
			draftAllowed: nil,
			extSubproto:  true,
			helloCaps:    []string{CapabilityDraft, CapabilityAutoTurns},
			wantDraft:    false,
			wantCapToken: false,
		},
		{
			name:         "non_enforcing_hub_never_grants_draft_even_with_override",
			enforce:      false,
			draftAllowed: &trueVal,
			extSubproto:  true,
			helloCaps:    []string{CapabilityDraft},
			wantDraft:    false,
			wantCapToken: false,
		},
		{
			name:         "enforcing_hub_grants_draft_to_capable_client_ext",
			enforce:      true,
			draftAllowed: nil,
			extSubproto:  true,
			helloCaps:    []string{CapabilityDraft},
			wantDraft:    true,
			wantCapToken: true,
		},
		{
			name:         "enforcing_hub_grants_draft_to_capable_client_v1",
			enforce:      true,
			draftAllowed: nil,
			extSubproto:  false,
			helloCaps:    []string{CapabilityDraft},
			wantDraft:    true,
			wantCapToken: false,
		},
		{
			name:         "enforcing_hub_preserves_o5_old_peer_without_draft_cap",
			enforce:      true,
			draftAllowed: nil,
			extSubproto:  true,
			helloCaps:    []string{CapabilityAutoTurns},
			wantDraft:    false,
			wantCapToken: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := NewSession(NewSimProvider(), newDraftTestDispatcher(nil), SessionConfig{
				SessionID:            "vs_d5_" + tc.name,
				EnforcePreSendGround: tc.enforce,
				DraftAllowed:         tc.draftAllowed,
			})
			sess.SetExtSubprotocol(tc.extSubproto)
			ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V:            ProtocolVersion,
				Type:         TypeSessionHello,
				ClientKind:   ClientKindWeb,
				Audio:        DefaultAudioFormat(),
				Capabilities: tc.helloCaps,
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			if ready.Draft != tc.wantDraft || sess.DraftNegotiated() != tc.wantDraft {
				t.Fatalf("draft ready=%v sess=%v, want %v", ready.Draft, sess.DraftNegotiated(), tc.wantDraft)
			}
			if ready.HasCapability(CapabilityDraft) != tc.wantCapToken {
				t.Fatalf("ready.HasCapability(draft)=%v (caps=%v), want %v", ready.HasCapability(CapabilityDraft), ready.Capabilities, tc.wantCapToken)
			}
		})
	}
}

// TestDraftLifecycle_CreateEditSendSupersedeCancelExpiry verifies the core
// server-authoritative state machine transitions and separate counters.
func TestDraftLifecycle_CreateEditSendSupersedeCancelExpiry(t *testing.T) {
	clk := newDraftTestClock()
	sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, clk)

	// 1. Create draft 1 -> superseded by draft 2 (max 1 active draft).
	d1 := createTestDraft(t, sess, "req_1", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
	if d1.Revision != 1 || d1.Seq != 1 || d1.Token == "" || d1.RecipientLabel != "Build" || d1.ProjectLabel != "atlas" {
		t.Fatalf("unexpected draft 1: %+v", d1)
	}
	if disp.dispatchCount.Load() != 0 {
		t.Fatalf("speech draft must produce 0 dispatches, got %d", disp.dispatchCount.Load())
	}

	// Create draft 2 -> draft 1 must be canceled(superseded).
	out2, err := sess.GuardedSend(context.Background(), SendInput{
		Origin:    ground.OriginSpeech,
		TurnEpoch: sess.Epoch(),
		TurnKey:   EvidenceTurnKey{Epoch: sess.Epoch(), UtteranceID: "utt_2", StreamID: 2},
		RequestID: "req_2",
		Call:      ground.ProposedCall{TargetHint: "deploy", ProjectHint: "atlas", Body: "deploy is ready"},
		Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: "Tell Deploy in Atlas deploy is ready", Final: true},
	})
	if err != nil || out2.Kind != SendOutcomeDrafted {
		t.Fatalf("draft 2 failed: out=%+v err=%v", out2, err)
	}
	msgs, _ := sess.DrainOutbound()
	updates := collectDraftUpdates(msgs)
	if len(updates) != 2 || updates[0].DraftID != d1.DraftID || updates[0].State != DraftStateCanceled || updates[0].CancelReason != DraftCancelSuperseded {
		t.Fatalf("expected superseded snapshot for d1 before d2, got %+v", updates)
	}
	d2 := updates[1]

	// 2. Edit draft 2 -> revision 2, new token, old token dead.
	err = sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V:        ProtocolVersion,
		Type:     TypeDraftAction,
		Epoch:    sess.Epoch(),
		DraftID:  d2.DraftID,
		Revision: d2.Revision,
		Token:    d2.Token,
		ActionID: "act_edit_1",
		Action:   DraftActionEdit,
		Body:     "deploy is green and ready",
	})
	if err != nil {
		t.Fatalf("HandleDraftAction(edit): %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	editUpdates := collectDraftUpdates(msgs)
	if len(editUpdates) != 1 || editUpdates[0].Revision != 2 || editUpdates[0].Token == d2.Token || editUpdates[0].Body != "deploy is green and ready" {
		t.Fatalf("unexpected edit update: %+v", editUpdates)
	}
	d2r2 := editUpdates[0]

	// 3. Old Send token after edit -> rejected stale_revision, 0 dispatches.
	err = sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V:        ProtocolVersion,
		Type:     TypeDraftAction,
		Epoch:    sess.Epoch(),
		DraftID:  d2.DraftID,
		Revision: d2.Revision,
		Token:    d2.Token,
		ActionID: "act_stale_send",
		Action:   DraftActionSend,
	})
	if err != nil {
		t.Fatalf("stale send err: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	staleUpdates := collectDraftUpdates(msgs)
	if len(staleUpdates) != 1 || staleUpdates[0].LastAction == nil || staleUpdates[0].LastAction.Code != DraftRejectStaleRevision {
		t.Fatalf("expected stale_revision rejection, got %+v", staleUpdates)
	}
	if disp.dispatchCount.Load() != 0 {
		t.Fatalf("stale send must produce 0 dispatches")
	}

	// 4. Valid Send with rev 2 token -> sending -> accepted, 1 dispatch, pinned agent + fingerprint.
	err = sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V:        ProtocolVersion,
		Type:     TypeDraftAction,
		Epoch:    sess.Epoch(),
		DraftID:  d2r2.DraftID,
		Revision: d2r2.Revision,
		Token:    d2r2.Token,
		ActionID: "act_send_ok",
		Action:   DraftActionSend,
	})
	if err != nil {
		t.Fatalf("valid send err: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	sendUpdates := collectDraftUpdates(msgs)
	toolResults := collectToolResults(msgs)
	if len(sendUpdates) < 2 || sendUpdates[0].State != DraftStateSending || sendUpdates[len(sendUpdates)-1].State != DraftStateAccepted {
		t.Fatalf("expected sending->accepted snapshots, got %+v", sendUpdates)
	}
	if len(toolResults) != 1 || toolResults[0].ActionID != "act_send_ok" || toolResults[0].Outcome != ToolOutcomeAccepted {
		t.Fatalf("expected tool.result with action_id echo, got %+v", toolResults)
	}
	if disp.dispatchCount.Load() != 1 {
		t.Fatalf("dispatchCount = %d, want 1", disp.dispatchCount.Load())
	}
	if disp.lastDispatchReq.PinnedAgentID != "deploy" || disp.lastDispatchReq.PinnedFingerprint == "" {
		t.Fatalf("expected pinned agent + fingerprint, got %+v", disp.lastDispatchReq)
	}
	if disp.lastDispatchReq.Authorization.Kind() != AuthorityDraftConfirmed {
		t.Fatalf("authority kind = %q, want draft_confirmed", disp.lastDispatchReq.Authorization.Kind())
	}

	// 5. Reused token -> rejected already_terminal, dispatch stays 1.
	_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V:        ProtocolVersion,
		Type:     TypeDraftAction,
		Epoch:    sess.Epoch(),
		DraftID:  d2r2.DraftID,
		Revision: d2r2.Revision,
		Token:    d2r2.Token,
		ActionID: "act_reuse",
		Action:   DraftActionSend,
	})
	msgs, _ = sess.DrainOutbound()
	reuseUpdates := collectDraftUpdates(msgs)
	if len(reuseUpdates) != 1 || reuseUpdates[0].LastAction.Code != DraftRejectAlreadyTerminal {
		t.Fatalf("expected already_terminal on reused token, got %+v", reuseUpdates)
	}
	if disp.dispatchCount.Load() != 1 {
		t.Fatalf("reused token must not dispatch")
	}

	// 6. Expiry -> SweepExpiredDrafts transitions to expired; late Send rejected.
	d3 := createTestDraft(t, sess, "req_3", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
	clk.Advance(121 * time.Second)
	if n := sess.SweepExpiredDrafts(); n != 1 {
		t.Fatalf("SweepExpiredDrafts = %d, want 1", n)
	}
	msgs, _ = sess.DrainOutbound()
	expUpdates := collectDraftUpdates(msgs)
	if len(expUpdates) != 1 || expUpdates[0].State != DraftStateExpired {
		t.Fatalf("expected expired snapshot, got %+v", expUpdates)
	}
	_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V:        ProtocolVersion,
		Type:     TypeDraftAction,
		Epoch:    sess.Epoch(),
		DraftID:  d3.DraftID,
		Revision: d3.Revision,
		Token:    d3.Token,
		ActionID: "act_send_expired",
		Action:   DraftActionSend,
	})
	if disp.dispatchCount.Load() != 1 {
		t.Fatalf("expired draft Send must not dispatch")
	}

	// 7. Verify separate counters.
	c := sess.DraftCounters()
	if c.DraftsCreated != 3 || c.DraftsSent != 1 || c.DraftsEdited != 1 || c.DraftsSuperseded != 1 || c.DraftsExpired != 1 || c.Dispatches != 1 || c.UserComposedSends != 0 {
		t.Fatalf("unexpected counters: %+v", c)
	}
}

// TestNegativeControlMatrix_6_3 covers the full §6.3 negative-control matrix
// with -race enabled.
func TestNegativeControlMatrix_6_3(t *testing.T) {
	t.Run("pinned_empty_fingerprint_fails_closed", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, "req_empty_fp_src", "build", "atlas", "hello", "Tell Build in Atlas hello")
		derivedReq := DeriveDraftRequestID("user_alice", d.DraftID, d.Revision)
		out, err := sess.GuardedSend(context.Background(), SendInput{
			Origin:            ground.OriginDraftConfirmed,
			TurnEpoch:         sess.Epoch(),
			RequestID:         derivedReq,
			ActionID:          "act_empty_fp",
			Call:              ground.ProposedCall{Body: "hello"},
			PinnedAgentID:     "build",
			PinnedFingerprint: "",
			DraftRef: &DraftRef{
				DraftID:   d.DraftID,
				SessionID: "vs_draft_test",
				RequestID: derivedReq,
				Revision:  d.Revision,
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if out.Kind != SendOutcomeBlocked || out.ToolResult == nil || out.ToolResult.Outcome != ToolOutcomeDenied {
			t.Fatalf("expected blocked/denied, got %+v", out)
		}
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("empty fingerprint with pinned agent must produce 0 dispatches")
		}
	})

	t.Run("expired_then_send_without_sweep_zero_dispatch", func(t *testing.T) {
		clk := newDraftTestClock()
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, clk)
		d := createTestDraft(t, sess, "req_exp_nosweep", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		// Advance clock past TTL without calling SweepExpiredDrafts().
		clk.Advance(121 * time.Second)
		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_exp_nosweep", Action: DraftActionSend,
		})
		msgs, _ := sess.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		var sawExpiredReject bool
		for _, u := range updates {
			if u.LastAction != nil && u.LastAction.ActionID == "act_exp_nosweep" && u.LastAction.Code == DraftRejectExpired {
				sawExpiredReject = true
			}
		}
		if !sawExpiredReject {
			t.Fatalf("expected DraftRejectExpired without manual sweep, got %+v", updates)
		}
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("expired draft Send without sweep must produce 0 dispatches")
		}
	})

	t.Run("body_mismatch_and_reconsume_denied", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, "req_body_mm", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		res, _ := disp.ResolveTarget(context.Background(), ResolveTargetRequest{PinnedAgentID: "build"})
		derivedReq := DeriveDraftRequestID("user_alice", d.DraftID, d.Revision)
		in, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
			TurnEpoch:         sess.Epoch(),
			RequestID:         derivedReq,
			ActionID:          "act_body_mm",
			DraftRef:          DraftRef{DraftID: d.DraftID, SessionID: "vs_draft_test", RequestID: derivedReq, Revision: d.Revision},
			PinnedAgentID:     res.Target.AgentID,
			PinnedFingerprint: res.Target.Fingerprint,
			Body:              "tampered different body",
		})
		if err != nil {
			t.Fatalf("NewDraftConfirmedSendInput: %v", err)
		}
		out, err := sess.GuardedSend(context.Background(), in)
		if err != nil || out.Kind != SendOutcomeBlocked || disp.dispatchCount.Load() != 0 {
			t.Fatalf("body mismatch must fail closed with 0 dispatches: out=%+v err=%v dispatches=%d", out, err, disp.dispatchCount.Load())
		}
	})

	t.Run("quoted_correction_dropped_negation_changed_number_zero_dispatch", func(t *testing.T) {
		cases := []struct {
			name       string
			transcript string
			body       string
		}{
			{"quoted_example", "Say something like tell Build the test passed", "the test passed"},
			{"dropped_negation", "Tell Build in Atlas the deploy is not ready", "the deploy is ready"},
			{"changed_number", "Tell Build in Atlas 12 tests passed", "21 tests passed"},
			{"swapped_results", "Tell Build in Atlas Build passed, Deploy failed", "Build failed, Deploy passed"},
			{"recipient_only_in_quote", `He said "tell Build the deploy is ready"`, "the deploy is ready"},
			{"withdrawal_in_same_utterance", "Tell Build the test passed, never mind", "the test passed"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
				_, err := sess.GuardedSend(context.Background(), SendInput{
					Origin:    ground.OriginSpeech,
					TurnEpoch: sess.Epoch(),
					RequestID: "req_" + tc.name,
					Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: tc.body},
					Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: tc.transcript, Final: true},
				})
				if err != nil {
					t.Fatalf("GuardedSend: %v", err)
				}
				if disp.dispatchCount.Load() != 0 {
					t.Fatalf("%s: dispatchCount = %d, want 0", tc.name, disp.dispatchCount.Load())
				}
				if sess.DraftCounters().DraftsCreated != 0 {
					t.Fatalf("%s: DraftsCreated = %d, want 0", tc.name, sess.DraftCounters().DraftsCreated)
				}
			})
		}
	})

	t.Run("unrelated_yes_never_confirms_draft", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		_ = createTestDraft(t, sess, "req_yes_1", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		// Generic "yes" arrives as a new speech turn -> must never confirm draft!
		_, _ = sess.GuardedSend(context.Background(), SendInput{
			Origin:    ground.OriginSpeech,
			TurnEpoch: sess.Epoch(),
			RequestID: "req_yes_2",
			Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
			Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: "yes", Final: true},
		})
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("generic yes must produce 0 dispatches")
		}
		if _, ok := sess.ActiveDraft(); !ok {
			t.Fatalf("active draft should remain unconfirmed")
		}
	})

	t.Run("cancel_and_speech_withdrawal_and_pre_dispatch_withdrawal", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, "req_c1", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		// User cancel -> 0 dispatches.
		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token, ActionID: "act_c1", Action: DraftActionCancel,
		})
		if disp.dispatchCount.Load() != 0 || sess.DraftCounters().DraftsCanceledUser != 1 {
			t.Fatalf("cancel failed: dispatches=%d counters=%+v", disp.dispatchCount.Load(), sess.DraftCounters())
		}

		// Speech withdrawal cancels active draft.
		_ = createTestDraft(t, sess, "req_w1", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		_, _ = sess.GuardedSend(context.Background(), SendInput{
			Origin:    ground.OriginSpeech,
			TurnEpoch: sess.Epoch(),
			RequestID: "req_w2",
			Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "never mind"},
			Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: "never mind cancel that", Final: true},
		})
		if _, ok := sess.ActiveDraft(); ok {
			t.Fatalf("speech withdrawal should have canceled active draft")
		}
		if sess.DraftCounters().DraftsWithdrawn != 1 || disp.dispatchCount.Load() != 0 {
			t.Fatalf("unexpected withdrawal counters: %+v", sess.DraftCounters())
		}

		// Same-turn WithdrawTurn before Send -> 0 dispatches.
		d3 := createTestDraft(t, sess, "req_w3", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		sess.WithdrawTurn(EvidenceTurnKey{Epoch: sess.Epoch(), UtteranceID: "utt_req_w3", StreamID: 1})
		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d3.DraftID, Revision: d3.Revision, Token: d3.Token, ActionID: "act_w3_send", Action: DraftActionSend,
		})
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("withdrawn draft must produce 0 dispatches")
		}
	})

	t.Run("concurrent_duplicate_send_N_goroutines_yields_exactly_1", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		winnerEntered := make(chan struct{})
		releaseWinner := make(chan struct{})
		var winnerOnce sync.Once
		var hookCalls atomic.Int32
		disp.dispatchHook = func(req DispatchRequest) (DispatchReceipt, error, bool) {
			hookCalls.Add(1)
			winnerOnce.Do(func() { close(winnerEntered) })
			<-releaseWinner
			return DispatchReceipt{
				RequestID: req.RequestID,
				Outcome:   ToolOutcomeAccepted,
				MessageID: "msg_race_1",
				Recipient: "build",
				Project:   "atlas",
			}, nil, true
		}
		d := createTestDraft(t, sess, "req_conc", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")

		const N = 32
		var readyWG sync.WaitGroup
		var doneWG sync.WaitGroup
		start := make(chan struct{})
		readyWG.Add(N)
		doneWG.Add(N)
		for i := 0; i < N; i++ {
			go func(idx int) {
				defer doneWG.Done()
				readyWG.Done()
				<-start
				_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
					V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
					DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
					ActionID: fmt.Sprintf("act_race_%d", idx), Action: DraftActionSend,
				})
			}(i)
		}
		readyWG.Wait()
		close(start)
		<-winnerEntered
		close(releaseWinner)
		doneWG.Wait()

		if got := disp.dispatchCount.Load(); got != 1 {
			t.Fatalf("concurrent N=%d Sends produced %d dispatches, want exactly 1", N, got)
		}
		if c := sess.DraftCounters(); c.DraftsSent != 1 || c.Dispatches != 1 {
			t.Fatalf("unexpected concurrent counters: %+v", c)
		}
	})

	t.Run("double_tap_racing_speech_draft_once_speech_independent", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		draftEntered := make(chan struct{})
		releaseDraft := make(chan struct{})
		disp.dispatchHook = func(req DispatchRequest) (DispatchReceipt, error, bool) {
			if req.Authorization.Kind() == AuthorityDraftConfirmed {
				close(draftEntered)
				<-releaseDraft
			}
			return DispatchReceipt{
				RequestID: req.RequestID,
				Outcome:   ToolOutcomeAccepted,
				MessageID: "msg_" + req.RequestID,
				Recipient: "build",
				Project:   "atlas",
			}, nil, true
		}
		d := createTestDraft(t, sess, "req_dt_1", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")

		var wg sync.WaitGroup
		wg.Add(3)
		// Two competing draft Sends (double tap).
		for i := 0; i < 2; i++ {
			go func(idx int) {
				defer wg.Done()
				_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
					V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
					DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
					ActionID: fmt.Sprintf("act_dt_%d", idx), Action: DraftActionSend,
				})
			}(i)
		}
		<-draftEntered
		// Concurrent independent speech turn creating a new draft while first draft is sending.
		var speechOut SendOutcome
		go func() {
			defer wg.Done()
			speechOut, _ = sess.GuardedSend(context.Background(), SendInput{
				Origin:    ground.OriginSpeech,
				TurnEpoch: sess.Epoch(),
				TurnKey:   EvidenceTurnKey{Epoch: sess.Epoch(), UtteranceID: "utt_race_speech", StreamID: 9},
				RequestID: "req_race_speech",
				Call:      ground.ProposedCall{TargetHint: "deploy", ProjectHint: "atlas", Body: "deploy is ready"},
				Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: "Tell Deploy in Atlas deploy is ready", Final: true},
			})
		}()
		close(releaseDraft)
		wg.Wait()

		if disp.dispatchCount.Load() != 1 {
			t.Fatalf("expected exactly 1 dispatch for double-tap draft, got %d", disp.dispatchCount.Load())
		}
		if speechOut.Kind != SendOutcomeDrafted || speechOut.DraftID == "" || speechOut.DraftID == d.DraftID {
			t.Fatalf("speech turn must remain independent from sending draft: %+v", speechOut)
		}
	})

	t.Run("cancel_expiry_reconnect_racing_send_at_most_1_dispatch", func(t *testing.T) {
		for iter := 0; iter < 50; iter++ {
			clk := newDraftTestClock()
			sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, clk)
			d := createTestDraft(t, sess, fmt.Sprintf("req_race_mix_%d", iter), "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")

			done := make(chan struct{})
			go func() {
				defer close(done)
				var readyWG sync.WaitGroup
				var wg sync.WaitGroup
				start := make(chan struct{})
				readyWG.Add(4)
				wg.Add(4)
				go func() {
					defer wg.Done()
					readyWG.Done()
					<-start
					_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
						V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
						DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
						ActionID: "act_mix_send", Action: DraftActionSend,
					})
				}()
				go func() {
					defer wg.Done()
					readyWG.Done()
					<-start
					_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
						V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
						DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
						ActionID: "act_mix_cancel", Action: DraftActionCancel,
					})
				}()
				go func() {
					defer wg.Done()
					readyWG.Done()
					<-start
					clk.Advance(121 * time.Second)
					sess.SweepExpiredDrafts()
				}()
				go func() {
					defer wg.Done()
					readyWG.Done()
					<-start
					sess.Disconnect()
				}()
				readyWG.Wait()
				close(start)
				wg.Wait()
			}()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("iter %d: deadlock in Send/Cancel/Expiry/Disconnect race", iter)
			}
			if got := disp.dispatchCount.Load(); got > 1 {
				t.Fatalf("iter %d: dispatchCount = %d, want <= 1", iter, got)
			}
		}
	})

	t.Run("two_tabs_foreign_session_action_zero_dispatch", func(t *testing.T) {
		sessA, dispA, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		sessB, dispB, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		dA := createTestDraft(t, sessA, "req_tabA", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")

		// Tab B attempts to Send Tab A's draft_id + token.
		_ = sessB.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sessB.Epoch(),
			DraftID: dA.DraftID, Revision: dA.Revision, Token: dA.Token,
			ActionID: "act_foreign", Action: DraftActionSend,
		})
		msgs, _ := sessB.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		if len(updates) != 1 || updates[0].LastAction == nil || updates[0].LastAction.Code != DraftRejectUnknownDraft {
			t.Fatalf("expected unknown_draft rejection on foreign tab, got %+v", updates)
		}
		if dispA.dispatchCount.Load() != 0 || dispB.dispatchCount.Load() != 0 {
			t.Fatalf("foreign session action must produce 0 dispatches")
		}
	})

	t.Run("revoked_access_at_confirm_failed_unavailable", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, "req_rev", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		// Revoke access before user clicks Send.
		disp.setAgents([]DirectoryAgent{
			{AgentID: "build", Project: "atlas", DisplayName: "Build", Allowed: false},
		})
		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_rev", Action: DraftActionSend,
		})
		msgs, _ := sess.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		last := updates[len(updates)-1]
		if last.State != DraftStateFailed || last.FailureCode != DraftFailureUnavailable {
			t.Fatalf("expected failed(unavailable), got %+v", last)
		}
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("revoked access at confirm must produce 0 dispatches, got %d", disp.dispatchCount.Load())
		}
	})

	t.Run("stale_destination_at_confirm_failed_stale_destination", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, "req_stale_dest", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		// Rename agent display name -> fingerprint changes!
		disp.setAgents([]DirectoryAgent{
			{AgentID: "build", Project: "atlas", DisplayName: "Build-Renamed", Allowed: true},
		})
		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_stale_dest", Action: DraftActionSend,
		})
		msgs, _ := sess.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		last := updates[len(updates)-1]
		if last.State != DraftStateFailed || (last.FailureCode != DraftFailureStaleDestination && last.FailureCode != DraftFailureUnavailable) {
			t.Fatalf("expected failed state on fingerprint mismatch, got %+v", last)
		}
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("stale destination must produce 0 dispatches")
		}
	})

	t.Run("reconnect_before_send_zero_dispatch", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, "req_reconn", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")

		// Disconnect and reconnect on a new epoch -> drafts NOT restored (O13).
		sess.Disconnect()
		ready2, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V:            ProtocolVersion,
			Type:         TypeSessionHello,
			SessionID:    "vs_draft_test",
			ClientKind:   ClientKindWeb,
			Audio:        DefaultAudioFormat(),
			Capabilities: []string{CapabilityDraft},
		})
		if err != nil {
			t.Fatalf("reconnect HandleHello: %v", err)
		}
		sess.DrainOutbound()

		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: ready2.Epoch,
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_after_reconn", Action: DraftActionSend,
		})
		msgs, _ := sess.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		if len(updates) != 1 || updates[0].LastAction.Code != DraftRejectUnknownDraft {
			t.Fatalf("expected unknown_draft after reconnect, got %+v", updates)
		}
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("reconnect before Send must produce 0 dispatches")
		}
	})

	t.Run("lost_receipt_delivery_unconfirmed_no_replay_across_reconnect", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		disp.forceUnknownNext = true
		d := createTestDraft(t, sess, "req_lost", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")

		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_lost_send", Action: DraftActionSend,
		})
		msgs, _ := sess.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		last := updates[len(updates)-1]
		if last.State != DraftStateDeliveryUnconfirmed {
			t.Fatalf("expected delivery_unconfirmed, got %+v", last)
		}
		preDisconnectSeq := last.Seq
		// Assert UNKNOWN tool.result copy does not promise automatic reconciliation (D4).
		for _, tr := range collectToolResults(msgs) {
			if strings.Contains(strings.ToLower(tr.Reason), "pending hub reconciliation") || strings.Contains(strings.ToLower(tr.Reason), "checking with the hub") {
				t.Fatalf("UNKNOWN copy must not promise automatic reconciliation: %q", tr.Reason)
			}
		}
		if disp.dispatchCount.Load() != 1 {
			t.Fatalf("dispatchCount = %d, want 1", disp.dispatchCount.Load())
		}

		// Reconnect and run Check Status -> read-only Reconcile, dispatch stays 1,
		// and seq remains strictly greater than the pre-disconnect final seq.
		sess.Disconnect()
		ready2, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V:            ProtocolVersion,
			Type:         TypeSessionHello,
			SessionID:    "vs_draft_test",
			ClientKind:   ClientKindWeb,
			Audio:        DefaultAudioFormat(),
			Capabilities: []string{CapabilityDraft},
		})
		if err != nil {
			t.Fatalf("reconnect HandleHello: %v", err)
		}
		sess.DrainOutbound()

		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: ready2.Epoch,
			DraftID: d.DraftID, Revision: d.Revision,
			ActionID: "act_check_status", Action: DraftActionCheckStatus,
		})
		msgs, _ = sess.DrainOutbound()
		checkUpdates := collectDraftUpdates(msgs)
		if len(checkUpdates) != 1 || checkUpdates[0].State != DraftStateAccepted || checkUpdates[0].MessageID == "" {
			t.Fatalf("expected post-reconnect check_status -> accepted, got %+v", checkUpdates)
		}
		if checkUpdates[0].Seq <= preDisconnectSeq {
			t.Fatalf("post-reconnect check_status seq = %d, want > pre-disconnect seq %d", checkUpdates[0].Seq, preDisconnectSeq)
		}
		// Post-reconnect unknown_draft rejection must also carry strictly higher seq.
		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: ready2.Epoch,
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_after_check_unknown", Action: DraftActionSend,
		})
		msgs, _ = sess.DrainOutbound()
		unkUpdates := collectDraftUpdates(msgs)
		if len(unkUpdates) != 1 || unkUpdates[0].Seq <= checkUpdates[0].Seq {
			t.Fatalf("post-reconnect unknown_draft seq must be monotonic: got %+v (prev=%d)", unkUpdates, checkUpdates[0].Seq)
		}
		if disp.dispatchCount.Load() != 1 {
			t.Fatalf("dispatch count must stay 1 across reconnect + check_status, got %d", disp.dispatchCount.Load())
		}
		if disp.reconcileCount.Load() != 1 {
			t.Fatalf("reconcileCount = %d, want 1", disp.reconcileCount.Load())
		}
	})

	t.Run("partial_only_then_late_correction_withdrawal_zero_drafts", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		now := time.Now()
		b := NewEvidenceBucket(EvidenceTurnKey{Epoch: sess.Epoch(), UtteranceID: "utt_p1", StreamID: 1}, "openai_input_audio_transcription")
		b.SetCommittedItemID("item_1")
		b.AddInput(EvidenceTurnKey{Epoch: sess.Epoch(), UtteranceID: "utt_p1", StreamID: 1}, "item_1", "Tell Build", false, now)
		sealed := b.Seal(now)
		// Late correction / withdrawal after sealing must be ignored.
		b.AddInput(EvidenceTurnKey{Epoch: sess.Epoch(), UtteranceID: "utt_p1", StreamID: 1}, "item_1", "actually cancel that", true, now)

		out, err := sess.GuardedSend(context.Background(), SendInput{
			Origin:    ground.OriginSpeech,
			TurnEpoch: sess.Epoch(),
			RequestID: "req_partial",
			Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
			Evidence:  &sealed,
		})
		if err != nil {
			t.Fatalf("GuardedSend: %v", err)
		}
		if out.Kind != SendOutcomeClarifyRecipient {
			t.Fatalf("outcome = %q, want clarify_recipient", out.Kind)
		}
		if disp.dispatchCount.Load() != 0 || sess.DraftCounters().DraftsCreated != 0 || sess.DraftCounters().ComposerOffers != 0 {
			t.Fatalf("PartialOnly must produce 0 drafts, 0 composer offers, 0 dispatches; got dispatches=%d counters=%+v", disp.dispatchCount.Load(), sess.DraftCounters())
		}
	})

	t.Run("M_R_two_actions_reversed_receipts_settle_by_action_id", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondDone := make(chan struct{})

		disp.dispatchHook = func(req DispatchRequest) (DispatchReceipt, error, bool) {
			if req.Body == "first message" {
				close(firstStarted)
				<-releaseFirst
				return DispatchReceipt{RequestID: req.RequestID, Outcome: ToolOutcomeAccepted, MessageID: "msg_first", Recipient: "build", Project: "atlas"}, nil, true
			}
			defer close(secondDone)
			return DispatchReceipt{RequestID: req.RequestID, Outcome: ToolOutcomeAccepted, MessageID: "msg_second", Recipient: "deploy", Project: "atlas"}, nil, true
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				ActionID: "act_mr_1", Action: DraftActionCompose, AgentID: "build", Body: "first message",
			})
		}()
		<-firstStarted
		go func() {
			defer wg.Done()
			_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				ActionID: "act_mr_2", Action: DraftActionCompose, AgentID: "deploy", Body: "second message",
			})
		}()
		<-secondDone
		close(releaseFirst)
		wg.Wait()

		msgs, _ := sess.DrainOutbound()
		trs := collectToolResults(msgs)
		if len(trs) != 2 {
			t.Fatalf("expected 2 tool.results, got %d", len(trs))
		}
		if trs[0].ActionID != "act_mr_2" || trs[0].MessageID != "msg_second" || trs[1].ActionID != "act_mr_1" || trs[1].MessageID != "msg_first" {
			t.Fatalf("M-R reversed receipts did not preserve action_id correlation: %+v", trs)
		}
		if disp.dispatchCount.Load() != 2 {
			t.Fatalf("dispatchCount = %d, want 2", disp.dispatchCount.Load())
		}
	})

	t.Run("spoken_name_collision_across_projects_and_substring_only", func(t *testing.T) {
		agents := []DirectoryAgent{
			{AgentID: "build-alpha", Project: "alpha", DisplayName: "Build", Allowed: true},
			{AgentID: "build-beta", Project: "beta", DisplayName: "Build", Allowed: true},
			{AgentID: "release-coordinator", Project: "alpha", DisplayName: "Release Coordinator", Allowed: true},
		}
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, agents, nil)

		// Spoken-name collision -> 0 dispatches + candidates.
		out, err := sess.GuardedSend(context.Background(), SendInput{
			Origin:    ground.OriginSpeech,
			TurnEpoch: sess.Epoch(),
			RequestID: "req_coll",
			Call:      ground.ProposedCall{TargetHint: "Build", Body: "the test passed"},
			Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: "Tell Build the test passed", Final: true},
		})
		if err != nil {
			t.Fatalf("collision err: %v", err)
		}
		if disp.dispatchCount.Load() != 0 || out.ToolResult == nil || out.ToolResult.Outcome != ToolOutcomeAmbiguous || len(out.ToolResult.Candidates) != 2 {
			t.Fatalf("expected ambiguous with 2 candidates and 0 dispatches, got %+v", out)
		}

		// Substring-only match -> no auto-send (0 dispatches).
		_, err = sess.GuardedSend(context.Background(), SendInput{
			Origin:    ground.OriginSpeech,
			TurnEpoch: sess.Epoch(),
			RequestID: "req_sub",
			Call:      ground.ProposedCall{TargetHint: "coord", Body: "the test passed"},
			Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: "Tell coord the test passed", Final: true},
		})
		if err != nil {
			t.Fatalf("substring err: %v", err)
		}
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("substring-only match must never auto-send")
		}
	})

	t.Run("legacy_client_confirmation_needed_safe_caption_no_draft_frames", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, nil, nil, nil)
		out, err := sess.GuardedSend(context.Background(), SendInput{
			Origin:    ground.OriginSpeech,
			TurnEpoch: sess.Epoch(),
			RequestID: "req_legacy",
			Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "the test passed"},
			Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: "Tell Build in Atlas the test passed", Final: true},
		})
		if err != nil {
			t.Fatalf("legacy err: %v", err)
		}
		if out.ClarifyText != LegacyDraftGuidanceText || disp.dispatchCount.Load() != 0 {
			t.Fatalf("expected legacy guidance and 0 dispatches, got %+v", out)
		}
		msgs, _ := sess.DrainOutbound()
		if len(collectDraftUpdates(msgs)) != 0 {
			t.Fatalf("legacy client without draft grant must receive 0 draft.update frames")
		}
		// Sending draft.action without grant must fail closed with ErrDraftNotNegotiated.
		err = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			ActionID: "act_ungranted", Action: DraftActionCompose, AgentID: "build", Body: "hi",
		})
		if !errors.Is(err, ErrDraftNotNegotiated) {
			t.Fatalf("expected ErrDraftNotNegotiated, got %v", err)
		}
	})
}

// TestBlankComposer_Amendment1_OfferAndSubmit verifies the user-initiated blank
// composer path: content-free offer on Gemini Unavailable evidence, never
// opened on silence/noise, authorized live recipient, rate-limited, routed
// through guardedSend(OriginUIGesture), and counted separately.
func TestBlankComposer_Amendment1_OfferAndSubmit(t *testing.T) {
	sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)

	// 1. Silence/noise must NEVER open the blank composer.
	_, _ = sess.GuardedSend(context.Background(), SendInput{
		Origin:    ground.OriginSpeech,
		TurnEpoch: sess.Epoch(),
		RequestID: "req_silence",
		Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "phantom"},
		Evidence:  &SealedEvidence{Source: "openai_input_audio_transcription", Text: "what a nice day", Final: true},
	})
	msgs, _ := sess.DrainOutbound()
	if len(collectDraftUpdates(msgs)) != 0 || sess.DraftCounters().ComposerOffers != 0 {
		t.Fatalf("silence/noise must never open blank composer, got %+v", msgs)
	}

	// 2. Gemini model-only proposal with Unavailable evidence -> content-free composer offer.
	_, err := sess.GuardedSend(context.Background(), SendInput{
		Origin:    ground.OriginSpeech,
		TurnEpoch: sess.Epoch(),
		RequestID: "req_gemini_unavail",
		Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "secret model guess"},
		Evidence:  &SealedEvidence{Source: "gemini_input_transcription", Unavailable: true},
	})
	if err != nil {
		t.Fatalf("gemini unavailable err: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	offers := collectDraftUpdates(msgs)
	if len(offers) != 1 || offers[0].State != DraftStateComposer {
		t.Fatalf("expected 1 composer offer, got %+v", offers)
	}
	// Content-free invariant: zero model-proposed name, project, or body in the frame.
	if offers[0].RecipientLabel != "" || offers[0].ProjectLabel != "" || offers[0].Body != "" {
		t.Fatalf("composer offer leaked model proposal: %+v", offers[0])
	}
	raw, err := MarshalMessage(offers[0])
	if err != nil {
		t.Fatalf("MarshalMessage(composer): %v", err)
	}
	if strings.Contains(strings.ToLower(string(raw)), "build") || strings.Contains(strings.ToLower(string(raw)), "secret") {
		t.Fatalf("composer frame leaked model-proposed text: %s", raw)
	}

	// 3. Unauthorized recipient in compose -> denied, 0 dispatches.
	err = sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
		ActionID: "act_unauth_compose", Action: DraftActionCompose, AgentID: "nonexistent-agent", Body: "hello",
	})
	if err != nil {
		t.Fatalf("unauth compose err: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	trs := collectToolResults(msgs)
	if len(trs) != 1 || trs[0].Outcome != ToolOutcomeDenied || trs[0].ActionID != "act_unauth_compose" || trs[0].Reason != string(DraftFailureUnavailable) {
		t.Fatalf("expected denied(unavailable) tool.result for unauthorized compose recipient, got %+v", trs)
	}
	if disp.dispatchCount.Load() != 0 {
		t.Fatalf("unauthorized compose must produce 0 dispatches")
	}

	// 4. Valid user-initiated blank composer submission -> guardedSend(OriginUIGesture), separate counters.
	err = sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
		DraftID: offers[0].DraftID, ActionID: "act_compose_ok", Action: DraftActionCompose,
		AgentID: "build", Body: "User typed this message",
	})
	if err != nil {
		t.Fatalf("valid compose err: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	trs = collectToolResults(msgs)
	if len(trs) != 1 || trs[0].Outcome != ToolOutcomeAccepted || trs[0].ActionID != "act_compose_ok" {
		t.Fatalf("expected accepted tool.result with action_id echo, got %+v", trs)
	}
	if disp.lastDispatchReq.Authorization.Kind() != AuthorityUIGesture {
		t.Fatalf("compose authority = %q, want ui_gesture", disp.lastDispatchReq.Authorization.Kind())
	}
	c := sess.DraftCounters()
	if c.ComposerOffers != 1 || c.UserComposedSends != 1 || c.Dispatches != 1 || c.DraftsCreated != 0 || c.DraftsSent != 0 {
		t.Fatalf("expected separate compose vs draft counters, got %+v", c)
	}

	// 5. Rate limit enforcement on compose burst.
	for i := 0; i < 10; i++ {
		_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			ActionID: fmt.Sprintf("act_rl_%d", i), Action: DraftActionCompose,
			AgentID: "build", Body: "burst",
		})
	}
	msgs, _ = sess.DrainOutbound()
	var rateLimited int
	for _, tr := range collectToolResults(msgs) {
		if tr.Outcome == ToolOutcomeDenied && (tr.Reason == string(DraftFailureRateLimited) || strings.Contains(tr.Reason, "rate limit")) {
			rateLimited++
		}
	}
	if rateLimited == 0 {
		t.Fatalf("expected compose rate limiting after burst, got 0 rate-limited responses")
	}
}

// TestSendingRequestsAndDraftMapBounded verifies hard in-memory caps on both
// Session.sendingRequests and Session.drafts.drafts.
func TestSendingRequestsAndDraftMapBounded(t *testing.T) {
	sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)

	// 1. Draft map stays bounded at maxRetainedDrafts across repeated creations.
	for i := 0; i < maxRetainedDrafts+20; i++ {
		_ = createTestDraft(t, sess, fmt.Sprintf("req_cap_%d", i), "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
	}
	sess.mu.Lock()
	draftMapLen := len(sess.drafts.drafts)
	sess.mu.Unlock()
	if draftMapLen > maxRetainedDrafts {
		t.Fatalf("drafts map grew to %d, want <= %d", draftMapLen, maxRetainedDrafts)
	}

	// 2. sendingRequests cap rejects overflow with ToolOutcomeDenied and 0 dispatches.
	sess.mu.Lock()
	for i := 0; i < maxInFlightSendingRequests; i++ {
		sess.sendingRequests[fmt.Sprintf("inflight_%d", i)] = struct{}{}
	}
	sess.mu.Unlock()

	res, err := disp.ResolveTarget(context.Background(), ResolveTargetRequest{PinnedAgentID: "build"})
	if err != nil || res.Target == nil {
		t.Fatalf("ResolveTarget: %+v %v", res, err)
	}
	in, err := NewUIGestureSendInput(UIGestureSendRequest{
		TurnEpoch:         sess.Epoch(),
		RequestID:         "req_overflow",
		ActionID:          "act_overflow",
		PinnedAgentID:     res.Target.AgentID,
		PinnedFingerprint: res.Target.Fingerprint,
		Body:              "overflow message",
	})
	if err != nil {
		t.Fatalf("NewUIGestureSendInput: %v", err)
	}
	out, err := sess.GuardedSend(context.Background(), in)
	if err != nil {
		t.Fatalf("GuardedSend overflow: %v", err)
	}
	if out.Kind != SendOutcomeBlocked || out.ToolResult == nil || out.ToolResult.Outcome != ToolOutcomeDenied || out.ToolResult.Reason != string(DraftFailureRateLimited) {
		t.Fatalf("expected blocked/denied(rate_limited) at sendingRequests cap, got %+v", out)
	}
	if disp.dispatchCount.Load() != 0 {
		t.Fatalf("overflow at sendingRequests cap must produce 0 dispatches")
	}

	// 3. Draft Send hitting sendingRequests cap must settle as failed(rate_limited) with 0 dispatches.
	dCap := createTestDraft(t, sess, "req_draft_cap", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
	if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
		V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
		DraftID: dCap.DraftID, Revision: dCap.Revision, Token: dCap.Token,
		ActionID: "act_draft_cap", Action: DraftActionSend,
	}); err != nil {
		t.Fatalf("HandleDraftAction(send at cap): %v", err)
	}
	msgs, _ := sess.DrainOutbound()
	capUpdates := collectDraftUpdates(msgs)
	if len(capUpdates) == 0 || capUpdates[len(capUpdates)-1].State != DraftStateFailed || capUpdates[len(capUpdates)-1].FailureCode != DraftFailureRateLimited {
		t.Fatalf("expected draft Send at sendingRequests cap -> failed(rate_limited), got %+v", capUpdates)
	}
	if disp.dispatchCount.Load() != 0 {
		t.Fatalf("draft Send at sendingRequests cap must produce 0 dispatches")
	}

	// 4. Dismissing a delivery_unconfirmed draft prunes draftOrder cleanly.
	sess2, disp2, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
	disp2.forceUnknownNext = true
	dUnk := createTestDraft(t, sess2, "req_dismiss_order", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
	_ = sess2.HandleDraftAction(context.Background(), DraftActionMessage{
		V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess2.Epoch(),
		DraftID: dUnk.DraftID, Revision: dUnk.Revision, Token: dUnk.Token,
		ActionID: "act_unk_send", Action: DraftActionSend,
	})
	_ = sess2.HandleDraftAction(context.Background(), DraftActionMessage{
		V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess2.Epoch(),
		DraftID: dUnk.DraftID, Revision: dUnk.Revision,
		ActionID: "act_unk_dismiss", Action: DraftActionDismiss,
	})
	sess2.mu.Lock()
	orderLen := len(sess2.drafts.draftOrder)
	sess2.mu.Unlock()
	if orderLen != 0 {
		t.Fatalf("draftOrder retained %d dismissed IDs, want 0", orderLen)
	}
}

// TestSpeechOriginRecipientDenied_NoModelOnlyNameInNarration verifies that a
// speech-origin denied recipient never echoes a model-only agent name in
// tool.result or in policy-guarded spoken narration.
func TestSpeechOriginRecipientDenied_NoModelOnlyNameInNarration(t *testing.T) {
	sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
	const canary = "canary-secret-agent"

	out, err := sess.GuardedSend(context.Background(), SendInput{
		Origin:    ground.OriginSpeech,
		TurnEpoch: sess.Epoch(),
		RequestID: "req_denied_speech",
		Call: ground.ProposedCall{
			TargetHint:  canary,
			ProjectHint: "atlas",
			Body:        "hello",
		},
		Evidence: &SealedEvidence{
			Source: "openai_input_audio_transcription",
			Text:   "Tell " + canary + " in Atlas hello",
			Final:  true,
		},
	})
	if err != nil {
		t.Fatalf("GuardedSend: %v", err)
	}
	if disp.dispatchCount.Load() != 0 {
		t.Fatalf("denied speech must produce 0 dispatches")
	}
	if out.ToolResult != nil {
		if out.ToolResult.Recipient != "" {
			t.Fatalf("speech-origin denied tool.result must have empty Recipient, got %q", out.ToolResult.Recipient)
		}
		// Any model-proposed narration echoing the canary name must be overridden.
		guarded, overridden := EnforceReceiptInvariant(*out.ToolResult, "Cannot send to "+canary+": permission denied.")
		if !overridden {
			t.Fatalf("expected narration echoing model-only name to be overridden, got %q", guarded)
		}
		if strings.Contains(strings.ToLower(guarded), canary) {
			t.Fatalf("guarded narration leaked model-only name: %q", guarded)
		}
	}
	msgs, _ := sess.DrainOutbound()
	for _, m := range msgs {
		raw, _ := MarshalMessage(m)
		if strings.Contains(strings.ToLower(string(raw)), canary) {
			t.Fatalf("outbound frame leaked model-only name: %s", raw)
		}
	}
}

// TestConcurrentSend_LastActionAttributionMatchesWinner deterministically
// synchronizes N racing Sends past the handler pre-check right before
// ConsumeDraft acquires s.mu, proving that:
//  1. Exactly 1 dispatch occurs;
//  2. Exactly 1 action_id receives last_action(ok) on sending/accepted, and it
//     is the exact action_id echoed on the accepted tool.result;
//  3. Every other N-1 action_id receives last_action(rejected).
func TestConcurrentSend_LastActionAttributionMatchesWinner(t *testing.T) {
	const (
		iterations = 20
		N          = 8
	)
	for iter := 0; iter < iterations; iter++ {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, fmt.Sprintf("req_attr_%d", iter), "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")

		var arrivedWG sync.WaitGroup
		releaseConsume := make(chan struct{})
		arrivedWG.Add(N)
		sess.onBeforeConsumeDraft = func() {
			arrivedWG.Done()
			<-releaseConsume
		}

		var doneWG sync.WaitGroup
		doneWG.Add(N)
		actionIDs := make([]string, N)
		for i := 0; i < N; i++ {
			aid := fmt.Sprintf("act_attr_%d_%d", iter, i)
			actionIDs[i] = aid
			go func(actionID string) {
				defer doneWG.Done()
				_ = sess.HandleDraftAction(context.Background(), DraftActionMessage{
					V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
					DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
					ActionID: actionID, Action: DraftActionSend,
				})
			}(aid)
		}

		// Wait until ALL N goroutines have passed handleSendDraftActionLocked
		// and are poised right before ConsumeDraft's CAS.
		arrivedWG.Wait()
		close(releaseConsume)
		doneWG.Wait()

		if got := disp.dispatchCount.Load(); got != 1 {
			t.Fatalf("iter %d: dispatchCount = %d, want 1", iter, got)
		}

		msgs, _ := sess.DrainOutbound()
		trs := collectToolResults(msgs)
		var acceptedActionID string
		for _, tr := range trs {
			if tr.Outcome == ToolOutcomeAccepted {
				if acceptedActionID != "" {
					t.Fatalf("iter %d: multiple accepted tool.results: %+v", iter, trs)
				}
				acceptedActionID = tr.ActionID
			}
		}
		if acceptedActionID == "" {
			t.Fatalf("iter %d: missing accepted tool.result: %+v", iter, trs)
		}

		okIDs := make(map[string]int)
		rejectedIDs := make(map[string]int)
		for _, du := range collectDraftUpdates(msgs) {
			if du.LastAction == nil {
				continue
			}
			switch du.LastAction.Outcome {
			case DraftActionOutcomeOK:
				okIDs[du.LastAction.ActionID]++
			case DraftActionOutcomeRejected:
				rejectedIDs[du.LastAction.ActionID]++
			}
		}

		if len(okIDs) != 1 {
			t.Fatalf("iter %d: expected exactly 1 action_id with last_action(ok), got %v", iter, okIDs)
		}
		if okIDs[acceptedActionID] < 2 {
			t.Fatalf("iter %d: winning tool.result action_id %q did not receive sending+accepted last_action(ok); okIDs=%v rejectedIDs=%v", iter, acceptedActionID, okIDs, rejectedIDs)
		}
		if rejectedIDs[acceptedActionID] != 0 {
			t.Fatalf("iter %d: winning action_id %q was erroneously rejected: rejectedIDs=%v", iter, acceptedActionID, rejectedIDs)
		}
		for _, aid := range actionIDs {
			if aid == acceptedActionID {
				continue
			}
			if rejectedIDs[aid] != 1 {
				t.Fatalf("iter %d: losing action_id %q got %d rejections, want 1 (okIDs=%v rejectedIDs=%v)", iter, aid, rejectedIDs[aid], okIDs, rejectedIDs)
			}
		}
	}
}

// TestDraftTokenComparison_SendEditCancel independently tests the per-revision
// secret token comparison for send, edit, and cancel using the current valid
// draft_id and revision with wrong, truncated, other-draft, and empty tokens,
// then verifies that the exact same call with the valid token succeeds.
func TestDraftTokenComparison_SendEditCancel(t *testing.T) {
	actions := []struct {
		name   string
		action DraftActionKind
		body   string
	}{
		{"send", DraftActionSend, ""},
		{"edit", DraftActionEdit, "updated message body"},
		{"cancel", DraftActionCancel, ""},
	}

	for _, act := range actions {
		t.Run(act.name, func(t *testing.T) {
			sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
			// Create a prior draft to obtain a genuinely formatted other-draft token.
			other := createTestDraft(t, sess, "req_tok_other_"+act.name, "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
			d := createTestDraft(t, sess, "req_tok_target_"+act.name, "deploy", "atlas", "deploy is ready", "Tell Deploy in Atlas deploy is ready")

			// Empty token must fail wire validation before reaching the handler.
			emptyMsg := DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				DraftID: d.DraftID, Revision: d.Revision, Token: "",
				ActionID: "act_empty_" + act.name, Action: act.action, Body: act.body,
			}
			if err := sess.HandleDraftAction(context.Background(), emptyMsg); err == nil {
				t.Fatalf("%s with empty token: expected validation error, got nil", act.name)
			}

			badTokens := []struct {
				label string
				token string
			}{
				{"wrong_random", "tok_0000000000000000000000000000dead"},
				{"truncated", d.Token[:len(d.Token)-1]},
				{"other_draft_token", other.Token},
			}
			for _, bt := range badTokens {
				t.Run(bt.label, func(t *testing.T) {
					aid := "act_bad_" + act.name + "_" + bt.label
					err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
						V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
						DraftID: d.DraftID, Revision: d.Revision, Token: bt.token,
						ActionID: aid, Action: act.action, Body: act.body,
					})
					if err != nil {
						t.Fatalf("%s(%s): unexpected error: %v", act.name, bt.label, err)
					}
					msgs, _ := sess.DrainOutbound()
					updates := collectDraftUpdates(msgs)
					if len(updates) != 1 || updates[0].LastAction == nil ||
						updates[0].LastAction.ActionID != aid ||
						updates[0].LastAction.Outcome != DraftActionOutcomeRejected ||
						updates[0].LastAction.Code != DraftRejectStaleRevision {
						t.Fatalf("%s(%s): expected rejected(stale_revision), got %+v", act.name, bt.label, updates)
					}
					if updates[0].State != DraftStateDraft || updates[0].Revision != d.Revision || updates[0].Body != d.Body {
						t.Fatalf("%s(%s): draft state/revision/body mutated on bad token: %+v", act.name, bt.label, updates[0])
					}
					if disp.dispatchCount.Load() != 0 {
						t.Fatalf("%s(%s): bad token produced %d dispatches, want 0", act.name, bt.label, disp.dispatchCount.Load())
					}
				})
			}

			// Positive control: the exact same call with the valid token must succeed.
			okAID := "act_ok_" + act.name
			if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
				ActionID: okAID, Action: act.action, Body: act.body,
			}); err != nil {
				t.Fatalf("%s with valid token: %v", act.name, err)
			}
			msgs, _ := sess.DrainOutbound()
			updates := collectDraftUpdates(msgs)
			if len(updates) == 0 {
				t.Fatalf("%s with valid token emitted no draft.update", act.name)
			}
			last := updates[len(updates)-1]
			if last.LastAction == nil || last.LastAction.ActionID != okAID || last.LastAction.Outcome != DraftActionOutcomeOK {
				t.Fatalf("%s with valid token: expected last_action(ok), got %+v", act.name, last)
			}
			switch act.action {
			case DraftActionSend:
				if last.State != DraftStateAccepted || disp.dispatchCount.Load() != 1 {
					t.Fatalf("send with valid token: state=%q dispatches=%d, want accepted/1", last.State, disp.dispatchCount.Load())
				}
			case DraftActionEdit:
				if last.State != DraftStateDraft || last.Revision != d.Revision+1 || last.Body != act.body || last.Token == d.Token {
					t.Fatalf("edit with valid token: unexpected update %+v", last)
				}
			case DraftActionCancel:
				if last.State != DraftStateCanceled || last.CancelReason != DraftCancelUser || disp.dispatchCount.Load() != 0 {
					t.Fatalf("cancel with valid token: unexpected update %+v", last)
				}
			}
		})
	}
}

// TestConsumeDraft_ExpiryInsideCASWindowZeroDispatch deterministically advances
// the injected clock past the draft TTL inside onBeforeConsumeDraft (after
// HandleDraftAction's top-level sweep has already run, immediately before
// ConsumeDraft acquires s.mu) and verifies that an expired draft is never
// consumed or dispatched.
func TestConsumeDraft_ExpiryInsideCASWindowZeroDispatch(t *testing.T) {
	t.Run("via_handle_draft_action_pre_cas_expiry", func(t *testing.T) {
		clk := newDraftTestClock()
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, clk)
		d := createTestDraft(t, sess, "req_cas_exp", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")

		// Advance clock past TTL strictly after HandleDraftAction's entry sweep
		// and right before ConsumeDraft acquires s.mu.
		sess.onBeforeConsumeDraft = func() {
			clk.Advance(121 * time.Second)
		}

		if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_cas_exp", Action: DraftActionSend,
		}); err != nil {
			t.Fatalf("HandleDraftAction(send): %v", err)
		}

		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("expired draft inside CAS window produced %d dispatches, want 0", disp.dispatchCount.Load())
		}
		c := sess.DraftCounters()
		if c.DraftsExpired != 1 || c.DraftsSent != 0 || c.Dispatches != 0 {
			t.Fatalf("unexpected counters after consume-time expiry: %+v", c)
		}
		msgs, _ := sess.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		var sawExpired bool
		for _, u := range updates {
			if u.State == DraftStateSending || u.State == DraftStateAccepted {
				t.Fatalf("expired draft must never emit %q: %+v", u.State, u)
			}
			if u.State == DraftStateExpired {
				sawExpired = true
			}
		}
		if !sawExpired {
			t.Fatalf("expected DraftStateExpired snapshot, got %+v", updates)
		}
	})

	t.Run("direct_guarded_send_without_prior_sweep", func(t *testing.T) {
		clk := newDraftTestClock()
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, clk)
		d := createTestDraft(t, sess, "req_direct_exp", "build", "atlas", "the test passed", "Tell Build in Atlas the test passed")
		res, _ := disp.ResolveTarget(context.Background(), ResolveTargetRequest{PinnedAgentID: "build"})
		derivedReq := DeriveDraftRequestID("user_alice", d.DraftID, d.Revision)

		// Advance clock past TTL without invoking SweepExpiredDrafts or HandleDraftAction.
		clk.Advance(121 * time.Second)

		in, err := NewDraftConfirmedSendInput(DraftConfirmedSendRequest{
			TurnEpoch:         sess.Epoch(),
			RequestID:         derivedReq,
			ActionID:          "act_direct_exp",
			DraftRef:          DraftRef{DraftID: d.DraftID, SessionID: "vs_draft_test", RequestID: derivedReq, Revision: d.Revision},
			PinnedAgentID:     res.Target.AgentID,
			PinnedFingerprint: res.Target.Fingerprint,
			Body:              d.Body,
		})
		if err != nil {
			t.Fatalf("NewDraftConfirmedSendInput: %v", err)
		}
		out, err := sess.GuardedSend(context.Background(), in)
		if err != nil {
			t.Fatalf("GuardedSend: %v", err)
		}
		if out.Kind != SendOutcomeBlocked || out.ToolResult == nil || out.ToolResult.Outcome != ToolOutcomeDenied {
			t.Fatalf("expected blocked/denied on direct expired consume, got %+v", out)
		}
		if disp.dispatchCount.Load() != 0 {
			t.Fatalf("direct expired consume produced %d dispatches, want 0", disp.dispatchCount.Load())
		}
		if sess.DraftCounters().DraftsExpired != 1 {
			t.Fatalf("DraftsExpired = %d, want 1", sess.DraftCounters().DraftsExpired)
		}
	})
}
