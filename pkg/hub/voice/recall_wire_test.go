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

package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func recallETAFacts() recall.Facts {
	body := "I expect it by three."
	return recall.Facts{
		Status: recall.StatusOK,
		AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
		Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
			RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC),
			QuotedText: body, Mentions: recall.ExtractMentions(body), Heard: recall.HeardPlayed, Verified: true,
			MessageID: "msg-9", AgentID: "agent-designer",
		}},
		KnownNames: []string{"designer", "alpha"},
	}
}

type recallWire struct {
	ts   *httptest.Server
	deps *fakeDeps
	disp *voiceproto.SimDispatcher
	prov *voiceproto.SimProvider
}

func newRecallWire(t *testing.T, recallOn bool, answer string) *recallWire {
	t.Helper()
	deps := newFakeDeps()
	deps.recallOn = recallOn
	deps.readRecall = func(context.Context, AuthSnapshot, recall.Query) (recall.Facts, error) {
		return recallETAFacts(), nil
	}
	prov := voiceproto.NewSimProvider()
	prov.RegisterReadRoute(DefaultSimPrompt, voiceproto.ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(recall.Facts) (voiceproto.SpokenResponse, error) {
			return voiceproto.SpokenResponse{Text: answer, FrameCount: 3}, nil
		},
	})
	disp := voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, disp, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	return &recallWire{ts: ts, deps: deps, disp: disp, prov: prov}
}

func (w *recallWire) dial(t *testing.T, protos ...string) *websocket.Conn {
	t.Helper()
	d := websocket.Dialer{Subprotocols: protos}
	conn, _, err := d.Dial(wsURL(w.ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// askAndCollect sends one committed turn and returns every control message up
// to and including the first assistant caption (or until timeout).
func askAndCollect(t *testing.T, conn *websocket.Conn) []voiceproto.Message {
	t.Helper()
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	writeControl(t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_recall", StreamID: 1, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	writeControl(t, conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_recall", StreamID: 1, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	})
	var out []voiceproto.Message
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage after %d messages: %v", len(out), err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		out = append(out, msg)
		if c, ok := msg.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant {
			return out
		}
	}
}

func TestRecallWire_NegotiatedAnswerCitesSourceWithZeroSends(t *testing.T) {
	w := newRecallWire(t, true, "The designer said I expect it by three.")
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1FeedTimeZone, SubprotocolV1Feed, SubprotocolV1)
	if conn.Subprotocol() != SubprotocolV1Recall {
		t.Fatalf("subprotocol = %q, want %q", conn.Subprotocol(), SubprotocolV1Recall)
	}
	msgs := askAndCollect(t, conn)

	var src *voiceproto.AnswerSourceMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.AnswerSourceMessage:
			src = &v
		case voiceproto.ToolResultMessage:
			t.Fatalf("direct answer produced tool.result: %+v", v)
		case voiceproto.ReplyCardMessage:
			t.Fatalf("direct answer produced reply.card: %+v", v)
		}
	}
	if src == nil || src.State != voiceproto.AnswerSourceVerified || len(src.Sources) != 1 ||
		src.Sources[0].Mentions[0] != "by three" || src.Sources[0].CardRef.MessageID != "msg-9" {
		t.Fatalf("answer.source = %+v", src)
	}
	if src.UtteranceID != "u_recall" {
		t.Fatalf("answer.source utterance = %q", src.UtteranceID)
	}
	if n := len(w.disp.SentDMs()); n != 0 {
		t.Fatalf("read sent %d DMs", n)
	}
	w.deps.assertDiscoveryThenSourceRecheck(t, "msg-9", "agent-designer")
}

func TestRecallWire_RevocationAtPlaybackSuppressesAnswer(t *testing.T) {
	w := newRecallWire(t, true, "The designer said I expect it by three.")
	var mu sync.Mutex
	revoked := false
	w.deps.mu.Lock()
	w.deps.replyAccess = func(string) bool { mu.Lock(); defer mu.Unlock(); return !revoked }
	w.deps.mu.Unlock()
	w.deps.mu.Lock()
	w.deps.readRecall = func(context.Context, AuthSnapshot, recall.Query) (recall.Facts, error) {
		f := recallETAFacts()
		mu.Lock()
		revoked = true // access disappears right after the read
		mu.Unlock()
		return f, nil
	}
	w.deps.mu.Unlock()
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1)
	msgs := askAndCollect(t, conn)
	var state voiceproto.AnswerSourceState
	for _, m := range msgs {
		if a, ok := m.(voiceproto.AnswerSourceMessage); ok {
			state = a.State
			if len(a.Sources) != 0 {
				t.Fatalf("revoked answer leaked sources: %+v", a.Sources)
			}
		}
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && strings.Contains(strings.ToLower(c.Text), "three") {
			t.Fatalf("revoked answer leaked caption %q", c.Text)
		}
	}
	if state != voiceproto.AnswerSourceAccessChanged {
		t.Fatalf("state = %q, want access_changed", state)
	}
}

func TestRecallWire_NotNegotiatedNeverReads(t *testing.T) {
	w := newRecallWire(t, true, "The designer said I expect it by three.")
	conn := w.dial(t, SubprotocolV1FeedTimeZone, SubprotocolV1)
	if conn.Subprotocol() != SubprotocolV1FeedTimeZone {
		t.Fatalf("subprotocol = %q", conn.Subprotocol())
	}
	msgs := askAndCollect(t, conn)
	for _, m := range msgs {
		if _, ok := m.(voiceproto.AnswerSourceMessage); ok {
			t.Fatal("answer.source sent to a client that did not negotiate recall")
		}
	}
	w.deps.mu.Lock()
	defer w.deps.mu.Unlock()
	if w.deps.recallReads != 0 {
		t.Fatalf("ReadRecall called %d times without negotiation", w.deps.recallReads)
	}
}

func TestRecallWire_ExperimentOffRefusesSubprotocol(t *testing.T) {
	w := newRecallWire(t, false, "x")
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1FeedTimeZone, SubprotocolV1)
	if conn.Subprotocol() == SubprotocolV1Recall {
		t.Fatal("recall subprotocol granted while hub.voice_mode is off")
	}
	if conn.Subprotocol() != SubprotocolV1FeedTimeZone {
		t.Fatalf("subprotocol = %q, want fallback %q", conn.Subprotocol(), SubprotocolV1FeedTimeZone)
	}
	askAndCollect(t, conn)
	w.deps.mu.Lock()
	defer w.deps.mu.Unlock()
	if w.deps.recallReads != 0 {
		t.Fatal("ReadRecall called with the experiment off")
	}
}

func TestRecallWire_RecallSubprotocolAcceptsTimeZone(t *testing.T) {
	w := newRecallWire(t, true, "x")
	conn := w.dial(t, SubprotocolV1Recall, SubprotocolV1)
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(), TimeZone: "America/Los_Angeles",
	})
	if _, ok := readControl(t, conn).(voiceproto.SessionReadyMessage); !ok {
		t.Fatal("recall subprotocol must accept time_zone like feed.tz")
	}
}

type gatedWireDispatcher struct {
	*voiceproto.SimDispatcher
	mu           sync.Mutex
	onStart      func(voiceproto.DispatchRequest)
	gates        map[string]chan struct{}
	resolveCalls map[string]int
}

func (g *gatedWireDispatcher) ResolveTarget(ctx context.Context, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	g.mu.Lock()
	if req.PinnedAgentID != "" {
		if g.resolveCalls == nil {
			g.resolveCalls = make(map[string]int)
		}
		g.resolveCalls[req.PinnedAgentID]++
	}
	g.mu.Unlock()
	return g.SimDispatcher.ResolveTarget(ctx, req)
}

func (g *gatedWireDispatcher) ResolveCalls(pinnedAgentID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.resolveCalls[pinnedAgentID]
}

func (g *gatedWireDispatcher) Dispatch(ctx context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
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
			return voiceproto.DispatchReceipt{}, ctx.Err()
		}
	}
	return g.SimDispatcher.Dispatch(ctx, req)
}

func TestRecallWire_AskUpdate_ReversedReceiptsAndF8(t *testing.T) {
	deps := newFakeDeps()
	deps.recallOn = true
	var callMu sync.Mutex
	readCall := 0
	deps.readRecall = func(_ context.Context, _ AuthSnapshot, q recall.Query) (recall.Facts, error) {
		// An exact source re-read returns only the referenced record; discovery
		// reads alternate designer then builder.
		designer := q.SourceRef != nil && q.SourceRef.MessageID == "msg-designer"
		if q.SourceRef == nil {
			callMu.Lock()
			readCall++
			designer = readCall == 1
			callMu.Unlock()
		}
		if designer {
			body := "I expect it by three."
			return recall.Facts{
				Status: recall.StatusOK,
				AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
				Facts: []recall.Fact{{
					Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
					RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC),
					QuotedText: body, Mentions: recall.ExtractMentions(body), Heard: recall.HeardPlayed, Verified: true,
					MessageID: "msg-designer", AgentID: "designer",
				}},
				KnownNames: []string{"designer", "alpha"},
			}, nil
		}
		body := "Build is green."
		return recall.Facts{
			Status: recall.StatusOK,
			AsOf:   time.Date(2026, 12, 22, 22, 42, 0, 0, time.UTC),
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactReply, Speaker: "builder", Project: "beta",
				RecordedAt: time.Date(2026, 12, 22, 22, 11, 0, 0, time.UTC),
				QuotedText: body, Heard: recall.HeardPlayed, Verified: true,
				MessageID: "msg-builder", AgentID: "builder",
			}},
			KnownNames: []string{"builder", "beta"},
		}, nil
	}

	prov := voiceproto.NewSimProvider()
	prov.RegisterReadRoute(DefaultSimPrompt, voiceproto.ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(f recall.Facts) (voiceproto.SpokenResponse, error) {
			if len(f.Facts) > 0 && f.Facts[0].Speaker == "builder" {
				return voiceproto.SpokenResponse{Text: "The builder said Build is green.", FrameCount: 2}, nil
			}
			return voiceproto.SpokenResponse{Text: "The designer said I expect it by three.", FrameCount: 2}, nil
		},
	})
	disp := &gatedWireDispatcher{
		SimDispatcher: voiceproto.NewSimDispatcher([]voiceproto.DirectoryAgent{
			{AgentID: "designer", DisplayName: "Designer", Project: "alpha", Allowed: true},
			{AgentID: "builder", DisplayName: "Builder", Project: "beta", Allowed: true},
		}),
		gates: make(map[string]chan struct{}),
	}
	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, disp, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)

	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Recall, SubprotocolV1}}
	conn, _, err := d.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)

	readUntilCaption := func(utt string, stream uint32) voiceproto.AnswerSourceMessage {
		writeControl(t, conn, voiceproto.InputStartMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: utt, StreamID: stream, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
		})
		writeControl(t, conn, voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: utt, StreamID: stream, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
		})
		var ans *voiceproto.AnswerSourceMessage
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("ReadMessage(%s): %v", utt, err)
			}
			if mt != websocket.TextMessage {
				continue
			}
			msg, err := voiceproto.UnmarshalMessage(data)
			if err != nil {
				t.Fatalf("UnmarshalMessage: %v", err)
			}
			switch v := msg.(type) {
			case voiceproto.AnswerSourceMessage:
				if v.State.Terminal() {
					cp := v
					ans = &cp
				}
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant && ans != nil {
					return *ans
				}
			}
		}
	}

	ans1 := readUntilCaption("u_ask_1", 1)
	ans2 := readUntilCaption("u_ask_2", 2)
	if ans1.AskUpdate == nil || ans2.AskUpdate == nil {
		t.Fatalf("expected ask_update on both answers: %+v / %+v", ans1.AskUpdate, ans2.AskUpdate)
	}

	// F8: forged action_id over WebSocket yields session.error and 0 sends.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
		Action: voiceproto.CardActionAskUpdate, ActionID: "act_forged_ws",
	})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage(forged): %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		if se, ok := msg.(voiceproto.SessionErrorMessage); ok {
			if !se.Recoverable {
				t.Fatalf("expected recoverable error for forged action_id, got %+v", se)
			}
			break
		}
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("forged action_id sent %d DMs", len(disp.SentDMs()))
	}

	// M-R over WebSocket: gate action 1, send action 1 then action 2, expect
	// action 2's tool.result first and action 1's tool.result second.
	gate1 := make(chan struct{})
	started1 := make(chan struct{}, 1)
	disp.mu.Lock()
	disp.gates["designer"] = gate1
	disp.onStart = func(req voiceproto.DispatchRequest) {
		if req.PinnedAgentID == "designer" {
			select {
			case started1 <- struct{}{}:
			default:
			}
		}
	}
	disp.mu.Unlock()

	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
		Action: voiceproto.CardActionAskUpdate, ActionID: ans1.AskUpdate.ActionID,
	})
	select {
	case <-started1:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WS action 1 to enter Dispatch")
	}

	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
		Action: voiceproto.CardActionAskUpdate, ActionID: ans2.AskUpdate.ActionID,
	})

	var results []voiceproto.ToolResultMessage
	var captions []voiceproto.CaptionUpdateMessage
	released := false
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for len(results) < 2 || len(captions) < 2 {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage(M-R) after %d results, %d captions: %v", len(results), len(captions), err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		switch v := msg.(type) {
		case voiceproto.ToolResultMessage:
			results = append(results, v)
			if len(results) == 1 && !released {
				released = true
				close(gate1)
			}
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				captions = append(captions, v)
			}
		}
	}

	if results[0].ActionID != ans2.AskUpdate.ActionID || results[0].Recipient != "builder" {
		t.Fatalf("first WS tool.result = %+v, want action_id=%q (builder)", results[0], ans2.AskUpdate.ActionID)
	}
	if results[1].ActionID != ans1.AskUpdate.ActionID || results[1].Recipient != "designer" {
		t.Fatalf("second WS tool.result = %+v, want action_id=%q (designer)", results[1], ans1.AskUpdate.ActionID)
	}
	if len(disp.SentDMs()) != 2 {
		t.Fatalf("WS sent DMs = %d, want 2", len(disp.SentDMs()))
	}
	if got := disp.DispatchCalls("req_ask_" + ans1.AskUpdate.ActionID); got != 1 {
		t.Fatalf("WS DispatchCalls(ans1) = %d, want 1", got)
	}
	if got := disp.DispatchCalls("req_ask_" + ans2.AskUpdate.ActionID); got != 1 {
		t.Fatalf("WS DispatchCalls(ans2) = %d, want 1", got)
	}

	// Same-epoch duplicate ask_update over WS must not re-dispatch or emit a
	// duplicate tool.result. Follow immediately with a forged action_id as a
	// fence so we prove no tool.result preceded the fence error.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
		Action: voiceproto.CardActionAskUpdate, ActionID: ans1.AskUpdate.ActionID,
	})
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
		Action: voiceproto.CardActionAskUpdate, ActionID: "act_fence_no_dup",
	})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage(dup fence): %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		if tr, ok := msg.(voiceproto.ToolResultMessage); ok {
			t.Fatalf("same-epoch duplicate ask_update over WS emitted duplicate tool.result: %+v", tr)
		}
		if _, ok := msg.(voiceproto.SessionErrorMessage); ok {
			break
		}
	}
	if got := disp.DispatchCalls("req_ask_" + ans1.AskUpdate.ActionID); got != 1 {
		t.Fatalf("WS DispatchCalls(ans1) after same-epoch duplicate = %d, want 1", got)
	}

	// Experiment toggled off mid-session rejects ask_update with forbidden and 0 new sends.
	deps.mu.Lock()
	deps.recallOn = false
	deps.mu.Unlock()
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
		Action: voiceproto.CardActionAskUpdate, ActionID: ans1.AskUpdate.ActionID,
	})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage(experiment off): %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage: %v", err)
		}
		if se, ok := msg.(voiceproto.SessionErrorMessage); ok {
			if se.Code != voiceproto.ErrCodeForbidden {
				t.Fatalf("expected forbidden error when experiment off, got %+v", se)
			}
			break
		}
	}
	if len(disp.SentDMs()) != 2 {
		t.Fatalf("experiment-off ask_update dispatched extra DM; total = %d, want 2", len(disp.SentDMs()))
	}
}

// TestRecallWire_AskUpdate_NoDuplicateErrorWhenConcurrentlyDrained verifies
// that when another flusher drains Session.DrainOutboundOrdered between
// HandleCardAction returning an error and the ask_update worker acquiring
// flushMu, the worker does not emit a second, spurious session.error.
func TestRecallWire_AskUpdate_NoDuplicateErrorWhenConcurrentlyDrained(t *testing.T) {
	deps := newFakeDeps()
	deps.recallOn = true
	h := NewHandler(deps, DefaultConfig())

	prov := voiceproto.NewSimProvider()
	disp := voiceproto.NewSimDispatcher(nil)
	sess := voiceproto.NewSession(prov, disp, voiceproto.SessionConfig{
		SessionID:     "vs_concurrent_drain",
		RecallAllowed: true,
	})
	sess.SetRecall(nil, true)
	if _, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	_ = sess.DrainOutboundOrdered()

	rec := &SessionRecord{Session: sess}
	var workerWG sync.WaitGroup
	var flushMu sync.Mutex
	var writeMu sync.Mutex
	var written []voiceproto.Message
	writeText := func(msg voiceproto.Message) error {
		writeMu.Lock()
		written = append(written, msg)
		writeMu.Unlock()
		return nil
	}
	writeBinary := func(voiceproto.AudioFrame) error { return nil }

	// Hold flushMu to simulate another concurrent flusher (such as a second
	// ask_update worker or onOutboundReady) draining the session outbound queue
	// after HandleCardAction enqueues its SessionErrorMessage but before this
	// worker acquires flushMu.
	flushMu.Lock()
	h.handleAskUpdateCardAction(context.Background(), rec, sess.Epoch(), voiceproto.CardActionMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeCardAction,
		Epoch:    sess.Epoch(),
		Action:   voiceproto.CardActionAskUpdate,
		ActionID: "act_unknown_concurrent_drain",
	}, &workerWG, &flushMu, writeText, writeBinary)

	// Wait for HandleCardAction to enqueue its authoritative SessionErrorMessage
	// and drain it as the concurrent flusher.
	var drained []voiceproto.OutboundItem
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		drained = sess.DrainOutboundOrdered()
		if len(drained) > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	flushMu.Unlock()
	workerWG.Wait()

	if len(drained) != 1 {
		t.Fatalf("concurrent flusher drained %d items, want 1", len(drained))
	}
	se, ok := drained[0].Message.(voiceproto.SessionErrorMessage)
	if !ok || se.Code != voiceproto.ErrCodeInvalidMessage {
		t.Fatalf("concurrent flusher drained %+v, want invalid_message session.error", drained[0].Message)
	}

	writeMu.Lock()
	gotWritten := append([]voiceproto.Message(nil), written...)
	writeMu.Unlock()
	if len(gotWritten) != 0 {
		t.Fatalf("handleAskUpdateCardAction emitted %d duplicate message(s) after concurrent drain: %+v", len(gotWritten), gotWritten)
	}
}
