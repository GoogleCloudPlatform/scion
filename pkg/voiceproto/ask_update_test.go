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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// gatedDispatcher wraps SimDispatcher so tests can pause specific dispatches
// and release them in any order (e.g. M-R reversed-receipts and concurrent
// double-click tests), while also counting ResolveTarget calls.
type gatedDispatcher struct {
	*SimDispatcher
	mu           sync.Mutex
	onStart      func(req DispatchRequest)
	gates        map[string]chan struct{} // keyed by PinnedAgentID
	resolveCalls map[string]int           // keyed by PinnedAgentID
}

func newGatedDispatcher(agents []DirectoryAgent) *gatedDispatcher {
	return &gatedDispatcher{
		SimDispatcher: NewSimDispatcher(agents),
		gates:         make(map[string]chan struct{}),
		resolveCalls:  make(map[string]int),
	}
}

func (g *gatedDispatcher) ResolveTarget(ctx context.Context, req ResolveTargetRequest) (ResolveTargetResult, error) {
	g.mu.Lock()
	if req.PinnedAgentID != "" {
		g.resolveCalls[req.PinnedAgentID]++
	}
	g.mu.Unlock()
	return g.SimDispatcher.ResolveTarget(ctx, req)
}

func (g *gatedDispatcher) ResolveCalls(pinnedAgentID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.resolveCalls[pinnedAgentID]
}

func (g *gatedDispatcher) Dispatch(ctx context.Context, req DispatchRequest) (DispatchReceipt, error) {
	g.mu.Lock()
	cb := g.onStart
	ch := g.gates[req.PinnedAgentID]
	g.mu.Unlock()
	if cb != nil {
		cb(req)
	}
	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return DispatchReceipt{}, ctx.Err()
		}
	}
	return g.SimDispatcher.Dispatch(ctx, req)
}

type askUpdateRig struct {
	sess  *Session
	rec   *fakeRecaller
	prov  *SimProvider
	disp  *gatedDispatcher
	epoch uint64
	n     int
}

func newAskUpdateRig(t *testing.T, agents []DirectoryAgent) *askUpdateRig {
	t.Helper()
	return newAskUpdateRigWith(t, agents, nil)
}

func newAskUpdateRigWith(t *testing.T, agents []DirectoryAgent, spokenCfg *SpokenConfirmConfig) *askUpdateRig {
	t.Helper()
	sim := NewSimProvider()
	disp := newGatedDispatcher(agents)
	sess := NewSession(sim, disp, SessionConfig{
		SessionID:       "vs_ask_0001",
		FeedCorrelation: true,
		Directory:       agents,
		SpokenConfirm:   spokenCfg,
	})
	rec := &fakeRecaller{allow: true}
	sess.SetRecall(rec, true)
	sess.SetRecallTuning(0, time.Hour, 0)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	return &askUpdateRig{sess: sess, rec: rec, prov: sim, disp: disp, epoch: ready.Epoch}
}

func (r *askUpdateRig) runRecall(t *testing.T, prompt string, facts recall.Facts, answer string) AnswerSourceMessage {
	t.Helper()
	r.rec.mu.Lock()
	r.rec.facts = facts
	r.rec.mu.Unlock()
	r.prov.RegisterReadRoute(prompt, ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: facts.Facts[0].Speaker, Limit: 3}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: answer, FrameCount: 2}, nil
		},
	})
	r.n++
	utt := "utt_ask_" + string(rune('a'+r.n))
	if err := r.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: r.epoch,
		UtteranceID: utt, StreamID: uint32(r.n), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+utt, prompt); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := r.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: r.epoch,
		UtteranceID: utt, StreamID: uint32(r.n), Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	msgs, _ := r.sess.DrainOutbound()
	for _, m := range msgs {
		if a, ok := m.(AnswerSourceMessage); ok && a.State.Terminal() {
			return a
		}
	}
	t.Fatalf("no terminal answer.source emitted; got %#v", msgs)
	return AnswerSourceMessage{}
}

func replyFact(agentID, speaker, project, body string) recall.Facts {
	return recall.Facts{
		Status: recall.StatusOK,
		AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
		Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: speaker, Project: project,
			RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC),
			QuotedText: body, Mentions: recall.ExtractMentions(body),
			Heard: recall.HeardPlayed, Verified: true,
			MessageID: "msg_" + agentID, AgentID: agentID,
		}},
		KnownNames: []string{speaker, project},
	}
}

func TestCardActionAskUpdate_WireValidationAndF8(t *testing.T) {
	// Valid ask_update carries only action_id (no message_id, no destination).
	validRaw := []byte(`{"v":1,"type":"card.action","epoch":1,"action":"ask_update","action_id":"act_1"}`)
	msg, err := UnmarshalMessage(validRaw)
	if err != nil {
		t.Fatalf("valid ask_update rejected: %v", err)
	}
	ca, ok := msg.(CardActionMessage)
	if !ok || ca.Action != CardActionAskUpdate || ca.ActionID != "act_1" || ca.MessageID != "" {
		t.Fatalf("decoded = %#v", msg)
	}

	// F8: forged message_id or destination fields are rejected at decode/validate.
	cases := []struct {
		name string
		raw  string
	}{
		{"forged_message_id", `{"v":1,"type":"card.action","epoch":1,"action":"ask_update","action_id":"act_1","message_id":"msg_forged"}`},
		{"forged_destination", `{"v":1,"type":"card.action","epoch":1,"action":"ask_update","action_id":"act_1","destination":"ops"}`},
		{"forged_agent_id", `{"v":1,"type":"card.action","epoch":1,"action":"ask_update","action_id":"act_1","agent_id":"ops"}`},
		{"forged_recipient", `{"v":1,"type":"card.action","epoch":1,"action":"ask_update","action_id":"act_1","recipient":"ops"}`},
		{"missing_action_id", `{"v":1,"type":"card.action","epoch":1,"action":"ask_update"}`},
		{"oversized_action_id", `{"v":1,"type":"card.action","epoch":1,"action":"ask_update","action_id":"` + strings.Repeat("a", MaxIdentifierLen+1) + `"}`},
		{"action_id_on_selected", `{"v":1,"type":"card.action","epoch":1,"action":"selected","message_id":"msg_1","action_id":"act_1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := UnmarshalMessage([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	// ToolResultMessage echoes request_id and action_id and enforces bounds.
	trRaw := []byte(`{"v":1,"type":"tool.result","epoch":1,"request_id":"req_ask_act_1","action_id":"act_1","outcome":"accepted","message_id":"msg_1","recipient":"designer","project":"alpha"}`)
	trMsg, err := UnmarshalMessage(trRaw)
	if err != nil {
		t.Fatalf("valid tool.result with action_id rejected: %v", err)
	}
	tr := trMsg.(ToolResultMessage)
	if tr.RequestID != "req_ask_act_1" || tr.ActionID != "act_1" {
		t.Fatalf("tool.result echo = req:%q act:%q", tr.RequestID, tr.ActionID)
	}
	if err := (ToolResultMessage{
		V: ProtocolVersion, Type: TypeToolResult, Epoch: 1,
		RequestID: "req_1", ActionID: strings.Repeat("x", MaxIdentifierLen+1),
		Outcome: ToolOutcomeDenied,
	}).Validate(); err == nil {
		t.Fatal("expected error for oversized tool.result action_id")
	}
}

func TestAskUpdate_HappyPath_CaptionAndEcho(t *testing.T) {
	rig := newAskUpdateRig(t, []DirectoryAgent{
		{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
	})
	ans := rig.runRecall(t, "when is the report ready", replyFact("designer", "designer", "alpha", "I expect it by three."), "The designer said I expect it by three.")
	if ans.AskUpdate == nil || ans.AskUpdate.ActionID == "" || ans.AskUpdate.Label != "Designer · Alpha" {
		t.Fatalf("answer.source ask_update = %+v", ans.AskUpdate)
	}
	if len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("recall itself must not send DMs, got %d", len(rig.disp.SentDMs()))
	}

	if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
		Action: CardActionAskUpdate, ActionID: ans.AskUpdate.ActionID,
	}); err != nil {
		t.Fatalf("HandleCardAction(ask_update): %v", err)
	}

	msgs, _ := rig.sess.DrainOutbound()
	var tr *ToolResultMessage
	var capMsg *CaptionUpdateMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case ToolResultMessage:
			cp := v
			tr = &cp
		case CaptionUpdateMessage:
			cp := v
			capMsg = &cp
		}
	}
	if tr == nil {
		t.Fatalf("expected tool.result, got %#v", msgs)
	}
	if tr.Outcome != ToolOutcomeAccepted || tr.ActionID != ans.AskUpdate.ActionID || tr.RequestID == "" {
		t.Fatalf("tool.result = %+v, want accepted with echoed action_id=%q and request_id", tr, ans.AskUpdate.ActionID)
	}
	if tr.Recipient != "designer" || tr.Project != "alpha" {
		t.Fatalf("tool.result recipient/project = %q/%q", tr.Recipient, tr.Project)
	}
	if capMsg == nil || capMsg.Text != "Asked Designer · Alpha for an update." || capMsg.RequestID != tr.RequestID {
		t.Fatalf("caption = %+v, want 'Asked Designer · Alpha for an update.' with request_id=%q", capMsg, tr.RequestID)
	}
	dms := rig.disp.SentDMs()
	if len(dms) != 1 || dms[0].Recipient != "designer" || dms[0].Body != "Status update requested via Voice Mode: Designer · Alpha." {
		t.Fatalf("sent DMs = %+v", dms)
	}
}

// TestAskUpdate_MR_ReversedReceipts verifies M-R: two ask_update actions in
// flight whose Hub receipts arrive in reverse order each settle strictly on
// their own action_id and request_id (2 sends total).
func TestAskUpdate_MR_ReversedReceipts(t *testing.T) {
	rig := newAskUpdateRig(t, []DirectoryAgent{
		{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
		{AgentID: "builder", DisplayName: "Builder", Project: "beta", Allowed: true},
	})
	ans1 := rig.runRecall(t, "what did designer say", replyFact("designer", "designer", "alpha", "I expect it by three."), "The designer said I expect it by three.")
	ans2 := rig.runRecall(t, "what did builder say", replyFact("builder", "builder", "beta", "Build is green."), "The builder said Build is green.")
	if ans1.AskUpdate == nil || ans2.AskUpdate == nil || ans1.AskUpdate.ActionID == ans2.AskUpdate.ActionID {
		t.Fatalf("expected two distinct ask_update actions: %+v / %+v", ans1.AskUpdate, ans2.AskUpdate)
	}

	gate1 := make(chan struct{})
	started1 := make(chan struct{}, 1)
	rig.disp.mu.Lock()
	rig.disp.gates["designer"] = gate1
	rig.disp.onStart = func(req DispatchRequest) {
		if req.PinnedAgentID == "designer" {
			select {
			case started1 <- struct{}{}:
			default:
			}
		}
	}
	rig.disp.mu.Unlock()

	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	// Start action 1 first; it blocks inside Dispatcher.Dispatch.
	wg.Add(1)
	go func() {
		defer wg.Done()
		errCh <- rig.sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
			Action: CardActionAskUpdate, ActionID: ans1.AskUpdate.ActionID,
		})
	}()

	select {
	case <-started1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for action 1 to enter Dispatch")
	}

	// Start action 2; it completes immediately while action 1 is still blocked.
	if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
		Action: CardActionAskUpdate, ActionID: ans2.AskUpdate.ActionID,
	}); err != nil {
		t.Fatalf("action 2 failed: %v", err)
	}

	// Release action 1 so its receipt arrives second (reversed order).
	close(gate1)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("action 1 failed: %v", err)
		}
	}

	msgs, _ := rig.sess.DrainOutbound()
	var results []ToolResultMessage
	var captions []CaptionUpdateMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case ToolResultMessage:
			results = append(results, v)
		case CaptionUpdateMessage:
			captions = append(captions, v)
		}
	}
	if len(results) != 2 {
		t.Fatalf("got %d tool.results, want 2: %+v", len(results), results)
	}
	// Action 2 settled FIRST, Action 1 settled SECOND.
	if results[0].ActionID != ans2.AskUpdate.ActionID || results[0].Recipient != "builder" || results[0].RequestID == "" {
		t.Fatalf("first tool.result = %+v, want action_id=%q (builder)", results[0], ans2.AskUpdate.ActionID)
	}
	if results[1].ActionID != ans1.AskUpdate.ActionID || results[1].Recipient != "designer" || results[1].RequestID == "" {
		t.Fatalf("second tool.result = %+v, want action_id=%q (designer)", results[1], ans1.AskUpdate.ActionID)
	}
	if results[0].RequestID == results[1].RequestID {
		t.Fatalf("expected distinct request_ids, both %q", results[0].RequestID)
	}
	if len(captions) != 2 ||
		captions[0].Text != "Asked Builder · Beta for an update." || captions[0].RequestID != results[0].RequestID ||
		captions[1].Text != "Asked Designer · Alpha for an update." || captions[1].RequestID != results[1].RequestID {
		t.Fatalf("captions = %+v", captions)
	}
	if len(rig.disp.SentDMs()) != 2 {
		t.Fatalf("sent DMs = %d, want 2", len(rig.disp.SentDMs()))
	}
}

// TestAskUpdate_M27_DoubleClickAndReconnectRetry verifies M27: concurrent
// double-click, sequential double-click, and reconnect retry for the same
// action_id all yield exactly one send.
func TestAskUpdate_M27_DoubleClickAndReconnectRetry(t *testing.T) {
	t.Run("double_click_and_reconnect_after_completion", func(t *testing.T) {
		rig := newAskUpdateRig(t, []DirectoryAgent{
			{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
		})
		ans := rig.runRecall(t, "what did designer say", replyFact("designer", "designer", "alpha", "I expect it by three."), "The designer said I expect it by three.")
		actID := ans.AskUpdate.ActionID
		reqID := "req_ask_" + actID
		resolvesBeforeClick := rig.disp.ResolveCalls("designer")

		gate := make(chan struct{})
		started := make(chan struct{}, 1)
		rig.disp.mu.Lock()
		rig.disp.gates["designer"] = gate
		rig.disp.onStart = func(DispatchRequest) {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		rig.disp.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = rig.sess.HandleCardAction(context.Background(), CardActionMessage{
				V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
				Action: CardActionAskUpdate, ActionID: actID,
			})
		}()
		<-started

		// Concurrent second click while first is in flight: must short-circuit
		// in answerRecordSending without re-entering GuardedSend/ResolveTarget.
		if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
			Action: CardActionAskUpdate, ActionID: actID,
		}); err != nil {
			t.Fatalf("concurrent double-click err: %v", err)
		}
		if got := rig.disp.ResolveCalls("designer") - resolvesBeforeClick; got != 1 {
			t.Fatalf("ResolveTarget calls during concurrent double-click = %d, want 1", got)
		}
		close(gate)
		wg.Wait()
		rig.sess.DrainOutbound()
		if got := rig.disp.DispatchCalls(reqID); got != 1 {
			t.Fatalf("DispatchCalls(%q) after concurrent double-click = %d, want 1", reqID, got)
		}

		// Sequential double-click on same epoch: still 1 dispatch call and NO
		// duplicate tool.result or caption on the same epoch.
		if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
			Action: CardActionAskUpdate, ActionID: actID,
		}); err != nil {
			t.Fatalf("sequential double-click err: %v", err)
		}
		if len(rig.disp.SentDMs()) != 1 {
			t.Fatalf("sent DMs after double-click = %d, want 1", len(rig.disp.SentDMs()))
		}
		if got := rig.disp.DispatchCalls(reqID); got != 1 {
			t.Fatalf("DispatchCalls(%q) after sequential double-click = %d, want 1", reqID, got)
		}
		if dupMsgs, _ := rig.sess.DrainOutbound(); len(dupMsgs) != 0 {
			for _, m := range dupMsgs {
				if _, isTR := m.(ToolResultMessage); isTR {
					t.Fatalf("same-epoch double-click emitted duplicate tool.result: %+v", m)
				}
			}
			t.Fatalf("same-epoch double-click emitted unexpected messages: %#v", dupMsgs)
		}

		// Reconnect (new epoch on same session) and retry same action_id:
		// must replay cached tool.result without dispatching a second time.
		rig.sess.Disconnect()
		ready2, err := rig.sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_ask_0001",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("reconnect HandleHello: %v", err)
		}
		rig.epoch = ready2.Epoch
		rig.sess.DrainOutbound()

		if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
			Action: CardActionAskUpdate, ActionID: actID,
		}); err != nil {
			t.Fatalf("reconnect retry err: %v", err)
		}
		if len(rig.disp.SentDMs()) != 1 {
			t.Fatalf("sent DMs after reconnect retry = %d, want 1", len(rig.disp.SentDMs()))
		}
		if got := rig.disp.DispatchCalls(reqID); got != 1 {
			t.Fatalf("DispatchCalls(%q) after reconnect retry = %d, want 1", reqID, got)
		}
		msgs, _ := rig.sess.DrainOutbound()
		var replayed *ToolResultMessage
		for _, m := range msgs {
			if tr, ok := m.(ToolResultMessage); ok {
				cp := tr
				replayed = &cp
			}
		}
		if replayed == nil || replayed.Epoch != rig.epoch || replayed.ActionID != actID || replayed.Outcome != ToolOutcomeAccepted {
			t.Fatalf("expected replayed tool.result on epoch %d for %q, got %#v", rig.epoch, actID, msgs)
		}

		// A second click on the new epoch after replay must not emit another
		// tool.result or dispatch again.
		if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
			Action: CardActionAskUpdate, ActionID: actID,
		}); err != nil {
			t.Fatalf("post-replay same-epoch click err: %v", err)
		}
		if got := rig.disp.DispatchCalls(reqID); got != 1 {
			t.Fatalf("DispatchCalls(%q) after post-replay click = %d, want 1", reqID, got)
		}
		if dupMsgs, _ := rig.sess.DrainOutbound(); len(dupMsgs) != 0 {
			t.Fatalf("post-replay same-epoch click emitted duplicate messages: %#v", dupMsgs)
		}
	})

	t.Run("reconnect_during_in_flight_dispatch", func(t *testing.T) {
		rig := newAskUpdateRig(t, []DirectoryAgent{
			{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
		})
		ans := rig.runRecall(t, "what did designer say", replyFact("designer", "designer", "alpha", "I expect it by three."), "The designer said I expect it by three.")
		actID := ans.AskUpdate.ActionID
		reqID := "req_ask_" + actID

		gate := make(chan struct{})
		started := make(chan struct{}, 1)
		rig.disp.mu.Lock()
		rig.disp.gates["designer"] = gate
		rig.disp.onStart = func(DispatchRequest) {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		rig.disp.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = rig.sess.HandleCardAction(context.Background(), CardActionMessage{
				V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
				Action: CardActionAskUpdate, ActionID: actID,
			})
		}()
		<-started

		// Client disconnects and reconnects while Dispatch is still running.
		rig.sess.Disconnect()
		ready2, err := rig.sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_ask_0001",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("reconnect HandleHello: %v", err)
		}
		rig.epoch = ready2.Epoch
		rig.sess.DrainOutbound()

		// Dispatch completes on old epoch -> cached without emitting on stale epoch.
		close(gate)
		wg.Wait()

		// Client retries on epoch 2 -> settles from cached receipt with 0 extra sends.
		if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
			Action: CardActionAskUpdate, ActionID: actID,
		}); err != nil {
			t.Fatalf("reconnect retry err: %v", err)
		}
		if len(rig.disp.SentDMs()) != 1 {
			t.Fatalf("sent DMs = %d, want 1", len(rig.disp.SentDMs()))
		}
		if got := rig.disp.DispatchCalls(reqID); got != 1 {
			t.Fatalf("DispatchCalls(%q) after in-flight reconnect retry = %d, want 1", reqID, got)
		}
		msgs, _ := rig.sess.DrainOutbound()
		var tr *ToolResultMessage
		var capMsg *CaptionUpdateMessage
		for _, m := range msgs {
			switch v := m.(type) {
			case ToolResultMessage:
				cp := v
				tr = &cp
			case CaptionUpdateMessage:
				cp := v
				capMsg = &cp
			}
		}
		if tr == nil || tr.Epoch != rig.epoch || tr.ActionID != actID || tr.Outcome != ToolOutcomeAccepted {
			t.Fatalf("replayed tool.result = %+v", tr)
		}
		if capMsg == nil || capMsg.Text != "Asked Designer · Alpha for an update." {
			t.Fatalf("replayed caption = %+v", capMsg)
		}
	})
}

func TestAskUpdate_F8_ForgedAndRevokedYieldZeroSends(t *testing.T) {
	rig := newAskUpdateRig(t, []DirectoryAgent{
		{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
	})
	ans := rig.runRecall(t, "what did designer say", replyFact("designer", "designer", "alpha", "I expect it by three."), "The designer said I expect it by three.")

	// 1. Forged/unknown action_id -> error, 0 sends.
	if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
		Action: CardActionAskUpdate, ActionID: "act_forged_999",
	}); err == nil {
		t.Fatal("expected error for forged action_id")
	}
	if len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("forged action_id sent %d DMs", len(rig.disp.SentDMs()))
	}
	rig.sess.DrainOutbound()

	// 2. Forged message_id alongside real action_id -> error, 0 sends.
	if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
		Action: CardActionAskUpdate, ActionID: ans.AskUpdate.ActionID, MessageID: "msg_forged",
	}); err == nil {
		t.Fatal("expected error for ask_update with forged message_id")
	}
	if len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("forged message_id sent %d DMs", len(rig.disp.SentDMs()))
	}

	// 3. Fresh session after reload trying previous session's action_id -> error, 0 sends.
	fresh := newAskUpdateRig(t, []DirectoryAgent{
		{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
	})
	if err := fresh.sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: fresh.epoch,
		Action: CardActionAskUpdate, ActionID: ans.AskUpdate.ActionID,
	}); err == nil {
		t.Fatal("expected error for action_id from another session")
	}
	if len(fresh.disp.SentDMs()) != 0 {
		t.Fatalf("cross-session action_id sent %d DMs", len(fresh.disp.SentDMs()))
	}

	// 4. Access revoked between recall and clicking Ask -> guardedSend denies, 0 sends, no "Asked ..." caption.
	rig.disp.mu.Lock()
	rig.disp.agents[0].Allowed = false
	rig.disp.mu.Unlock()
	if err := rig.sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: rig.epoch,
		Action: CardActionAskUpdate, ActionID: ans.AskUpdate.ActionID,
	}); err != nil {
		t.Fatalf("revoked ask_update returned unexpected error: %v", err)
	}
	if len(rig.disp.SentDMs()) != 0 {
		t.Fatalf("revoked agent received %d DMs, want 0", len(rig.disp.SentDMs()))
	}
	msgs, _ := rig.sess.DrainOutbound()
	var tr *ToolResultMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case ToolResultMessage:
			cp := v
			tr = &cp
		case CaptionUpdateMessage:
			if strings.Contains(v.Text, "Asked ") {
				t.Fatalf("denied ask_update emitted false confirmation caption: %q", v.Text)
			}
		}
	}
	if tr == nil || tr.Outcome != ToolOutcomeDenied || tr.ActionID != ans.AskUpdate.ActionID {
		t.Fatalf("expected denied tool.result with echoed action_id, got %+v", tr)
	}
}

// TestAskUpdate_M26_ExplicitSpeechSendUnaffectedByHistory verifies M26: an
// explicit spoken request to ask the agent again sends 1 DM even when recall
// history already has an answer for that agent.
func TestAskUpdate_M26_ExplicitSpeechSendUnaffectedByHistory(t *testing.T) {
	rig := newAskUpdateRig(t, []DirectoryAgent{
		{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
	})
	ans := rig.runRecall(t, "what did designer say", replyFact("designer", "designer", "alpha", "I expect it by three."), "The designer said I expect it by three.")
	if ans.AskUpdate == nil {
		t.Fatal("expected ask_update on recall answer")
	}

	rig.prov.RegisterUtteranceRoute("ask the designer again", ProviderToolCall{
		TargetHint:  "designer",
		ProjectHint: "alpha",
		Body:        "Checking in on the report.",
	})
	rig.n++
	utt := "utt_m26"
	if err := rig.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: rig.epoch,
		UtteranceID: utt, StreamID: uint32(rig.n), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_m26", "ask the designer again"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := rig.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: rig.epoch,
		UtteranceID: utt, StreamID: uint32(rig.n), Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	if len(rig.disp.SentDMs()) != 1 {
		t.Fatalf("M26 explicit speech send count = %d, want 1", len(rig.disp.SentDMs()))
	}
}

// TestAskUpdate_ProjectsAndMultiAgentOmitAskUpdate verifies compatibility with
// ptone/scion#12606 (kind: "projects") and multi-agent recall answers.
func TestAskUpdate_ProjectsAndMultiAgentOmitAskUpdate(t *testing.T) {
	rig := newAskUpdateRig(t, []DirectoryAgent{
		{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
		{AgentID: "builder", DisplayName: "Builder", Project: "beta", Allowed: true},
	})

	// 1. kind: "projects" has no cited reply facts -> ask_update must be nil.
	rig.rec.mu.Lock()
	rig.rec.facts = recall.Facts{
		Status:   recall.StatusOK,
		AsOf:     time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
		Projects: &recall.ProjectSummary{TotalCount: 2, Names: []string{"Alpha", "Beta"}},
	}
	rig.rec.mu.Unlock()
	rig.prov.RegisterReadRoute("what projects do I have", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindProjects, Limit: 20}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: "You have 2 projects: Alpha and Beta.", FrameCount: 2}, nil
		},
	})
	rig.n++
	if err := rig.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: rig.epoch,
		UtteranceID: "utt_proj", StreamID: uint32(rig.n), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_proj", "what projects do I have"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := rig.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: rig.epoch,
		UtteranceID: "utt_proj", StreamID: uint32(rig.n), Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	msgs, _ := rig.sess.DrainOutbound()
	for _, m := range msgs {
		if a, ok := m.(AnswerSourceMessage); ok && a.AskUpdate != nil {
			t.Fatalf("projects answer must not carry ask_update: %+v", a.AskUpdate)
		}
	}

	// 2. Multi-agent cited facts -> not a single destination -> ask_update must be nil.
	multiFacts := recall.Facts{
		Status: recall.StatusOK,
		AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
		Facts: []recall.Fact{
			{Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha", RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC), QuotedText: "By three.", AgentID: "designer"},
			{Ref: "f2", Kind: recall.FactReply, Speaker: "builder", Project: "beta", RecordedAt: time.Date(2026, 12, 22, 22, 11, 0, 0, time.UTC), QuotedText: "Green.", AgentID: "builder"},
		},
		KnownNames: []string{"designer", "alpha", "builder", "beta"},
	}
	ansMulti := rig.runRecall(t, "any updates", multiFacts, "I found updates.")
	if ansMulti.AskUpdate != nil {
		t.Fatalf("multi-agent answer must not carry ask_update: %+v", ansMulti.AskUpdate)
	}
}

// TestAskUpdate_ConflictingTargetFingerprintsFailClosed verifies that multiple
// cited facts for the same agent with differing non-empty TargetFingerprint
// values fail closed and never offer ask_update, while matching or partially
// populated fingerprints continue to resolve normally.
func TestAskUpdate_ConflictingTargetFingerprintsFailClosed(t *testing.T) {
	ts := time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC)
	mkFact := func(ref, fp string) recall.Fact {
		return recall.Fact{
			Ref:               ref,
			Kind:              recall.FactReply,
			Speaker:           "designer",
			Project:           "alpha",
			RecordedAt:        ts,
			QuotedText:        "By three.",
			Heard:             recall.HeardPlayed,
			Verified:          true,
			MessageID:         "msg_" + ref,
			AgentID:           "designer",
			TargetFingerprint: fp,
		}
	}

	cases := []struct {
		name   string
		fps    []string
		wantOK bool
		wantFP string
	}{
		{name: "conflicting_two", fps: []string{"fp-1", "fp-2"}, wantOK: false},
		{name: "conflicting_third", fps: []string{"fp-1", "fp-1", "fp-2"}, wantOK: false},
		{name: "empty_then_conflicting", fps: []string{"", "fp-1", "fp-2"}, wantOK: false},
		{name: "matching_two", fps: []string{"fp-1", "fp-1"}, wantOK: true, wantFP: "fp-1"},
		{name: "matching_trimmed", fps: []string{" fp-1 ", "fp-1"}, wantOK: true, wantFP: "fp-1"},
		{name: "empty_then_nonempty", fps: []string{"", "fp-1"}, wantOK: true, wantFP: "fp-1"},
		{name: "nonempty_then_empty", fps: []string{"fp-1", ""}, wantOK: true, wantFP: "fp-1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cites := make([]recall.Fact, 0, len(tc.fps))
			for i, fp := range tc.fps {
				cites = append(cites, mkFact("f"+string(rune('1'+i)), fp))
			}
			agentID, fp, label, ok := singleAskUpdateTarget(recallOutcome{
				state: AnswerSourceVerified,
				cites: cites,
			})
			if ok != tc.wantOK {
				t.Fatalf("singleAskUpdateTarget(%v) ok = %v, want %v (agentID=%q fp=%q label=%q)", tc.fps, ok, tc.wantOK, agentID, fp, label)
			}
			if tc.wantOK {
				if agentID != "designer" || fp != tc.wantFP || label == "" {
					t.Fatalf("singleAskUpdateTarget(%v) = (%q, %q, %q, true), want (designer, %q, non-empty, true)", tc.fps, agentID, fp, label, tc.wantFP)
				}
			}
		})
	}

	// End-to-end session check: conflicting fingerprints on one agent omit ask_update.
	rig := newAskUpdateRig(t, []DirectoryAgent{
		{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
	})
	conflictFacts := recall.Facts{
		Status:     recall.StatusOK,
		AsOf:       time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
		Facts:      []recall.Fact{mkFact("f1", "fp-1"), mkFact("f2", "fp-2")},
		KnownNames: []string{"designer", "alpha"},
	}
	ans := rig.runRecall(t, "what did designer say", conflictFacts, "The designer said By three.")
	if ans.AskUpdate != nil {
		t.Fatalf("conflicting fingerprints must omit ask_update, got %+v", ans.AskUpdate)
	}
	if got := rig.disp.ResolveCalls("designer"); got != 0 {
		t.Fatalf("conflicting fingerprints must fail closed without ResolveTarget fallback; ResolveCalls = %d, want 0", got)
	}
}
