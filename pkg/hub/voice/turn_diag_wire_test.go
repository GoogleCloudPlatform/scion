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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/gorilla/websocket"
)

// turnDiagProvider plans a send to a scripted target hint and otherwise reuses
// the scripted reply provider's synthesis behavior.
type turnDiagProvider struct {
	*scriptedReplyProvider
	hint string
}

func (p *turnDiagProvider) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	plan, err := p.scriptedReplyProvider.PlanUtterance(ctx, req)
	if err == nil && p.hint != "" && plan.ToolCall != nil {
		plan.ToolCall.TargetHint = p.hint
	}
	return plan, err
}

type turnDiagRig struct {
	deps   *replyDiagDeps
	buf    *syncLogBuffer
	prov   *turnDiagProvider
	ts     *httptest.Server
	conn   *websocket.Conn
	reader *diagClientReader
	ready  voiceproto.SessionReadyMessage
}

func newTurnDiagRig(t *testing.T, hint string, diagV1 bool, sessionID, user string, deps *replyDiagDeps, buf *syncLogBuffer, ts *httptest.Server, prov *turnDiagProvider) *turnDiagRig {
	t.Helper()
	if deps == nil {
		deps, buf = newReplyDiagDeps(t)
		deps.autoTurns = true
		prov = &turnDiagProvider{scriptedReplyProvider: newScriptedReplyProvider(), hint: hint}
		cfg := DefaultConfig()
		cfg.EnforcePreSendGround = false
		cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
			sc.DiagProvider = "gemini"
			return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
		}
		ts, _ = startTestServer(t, deps, cfg)
	}
	hdr := http.Header{
		"Authorization":          []string{"Bearer user:" + user},
		"Sec-WebSocket-Protocol": []string{SubprotocolV1Feed},
	}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), hdr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	caps := []string{voiceproto.CapabilityAutoTurns}
	if diagV1 {
		caps = append(caps, voiceproto.CapabilityDiagnosticsV1)
	}
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, SessionID: sessionID,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(), Capabilities: caps,
	})
	ready, ok := readControl(t, conn).(voiceproto.SessionReadyMessage)
	if !ok {
		t.Fatal("expected session.ready")
	}
	return &turnDiagRig{deps: deps, buf: buf, prov: prov, ts: ts, conn: conn, reader: startDiagClientReader(conn), ready: ready}
}

func (r *turnDiagRig) sendTurn(t *testing.T, uttID string, streamID uint32) {
	t.Helper()
	writeControl(t, r.conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
		Epoch: r.ready.Epoch, UtteranceID: uttID, StreamID: streamID,
		Trigger: voiceproto.TriggerToggle, Audio: voiceproto.DefaultAudioFormat(),
	})
	frame, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
		StreamID: streamID, Epoch: r.ready.Epoch, Sequence: 0,
		Payload: make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
	})
	if err != nil {
		t.Fatalf("EncodeAudioFrame: %v", err)
	}
	if err := r.conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	writeControl(t, r.conn, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
		Epoch: r.ready.Epoch, UtteranceID: uttID, StreamID: streamID,
		Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndStop,
	})
}

func (r *turnDiagRig) card(msgID string) (voiceproto.ReplyCardMessage, bool) {
	ms, _ := r.reader.snapshot()
	for _, m := range ms {
		if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.MessageID == msgID {
			return c, true
		}
	}
	return voiceproto.ReplyCardMessage{}, false
}

func turnDiagLogs(t *testing.T, buf *syncLogBuffer, turnRef string) map[string][]diagLogRecord {
	t.Helper()
	out := map[string][]diagLogRecord{}
	for _, r := range parseDiagLogs(t, buf) {
		if r["msg"] == "voice.turn.diag" && r["turn_ref"] == turnRef {
			out[r["stage"].(string)] = append(out[r["stage"].(string)], r)
		}
	}
	return out
}

func TestTurnDiag_TurnRefJoinsEveryStage_ExactlyOneDispatchOutcome(t *testing.T) {
	rig := newTurnDiagRig(t, "build-bot", true, "", "alice", nil, nil, nil, nil)
	rig.sendTurn(t, "utt-1", 1)
	rig.reader.waitFor(t, "tool.result", func(ms []wireMsg) bool {
		for _, m := range ms {
			if _, ok := m.msg.(voiceproto.ToolResultMessage); ok {
				return true
			}
		}
		return false
	})
	admitted := filterLogsByStage(parseDiagLogs(t, rig.buf), string(DiagStageCaptureAdmitted))
	if len(admitted) != 1 {
		t.Fatalf("capture.admitted = %d, want 1", len(admitted))
	}
	turnRef, _ := admitted[0]["turn_ref"].(string)
	if !reTurnRef.MatchString(turnRef) {
		t.Fatalf("bad turn_ref %q", turnRef)
	}
	waitForStageLog(t, rig.buf, string(DiagStageTurnComplete), nil)
	st := turnDiagLogs(t, rig.buf, turnRef)
	for _, stage := range []DiagStage{DiagStageTurnProviderPlan, DiagStageTurnDispatch, DiagStageTurnComplete} {
		if len(st[string(stage)]) != 1 {
			t.Fatalf("stage %s count = %d, want 1 (turn_ref %s)", stage, len(st[string(stage)]), turnRef)
		}
	}
	disp := st[string(DiagStageTurnDispatch)][0]
	if disp["dispatch_outcome"] != "sent" || disp["receipt_class"] != "accepted" || disp["provider"] != "gemini" {
		t.Fatalf("dispatch record = %v", disp)
	}
	done := st[string(DiagStageTurnComplete)][0]
	if done["proposed_op"] != "send" || done["executed_op"] != "send" || done["turn_status"] != "completed" {
		t.Fatalf("complete record = %v", done)
	}
	// The simulator harness supplies a fixed non-send-shaped prompt as the
	// trusted transcript; "absent" for audio-only turns is covered in voiceproto.
	if done["input_category"] != "neutral" {
		t.Fatalf("input_category = %v, want neutral", done["input_category"])
	}

	// The same turn_ref reaches the browser on the receipt (diag_v1 client).
	var wireRef string
	ms, _ := rig.reader.snapshot()
	for _, m := range ms {
		if tr, ok := m.msg.(voiceproto.ToolResultMessage); ok {
			wireRef = tr.TurnRef
		}
	}
	if wireRef != turnRef {
		t.Fatalf("tool.result turn_ref = %q, want %q", wireRef, turnRef)
	}
	if rig.deps.dispatchCount.Load() != 1 {
		t.Fatalf("dispatchCount = %d, want 1", rig.deps.dispatchCount.Load())
	}
}

func TestTurnDiag_OldPeerWithoutDiagV1ReceivesNoRefs(t *testing.T) {
	rig := newTurnDiagRig(t, "build-bot", false, "", "alice", nil, nil, nil, nil)
	rig.sendTurn(t, "utt-1", 1)
	ms := rig.reader.waitFor(t, "tool.result", func(ms []wireMsg) bool {
		for _, m := range ms {
			if _, ok := m.msg.(voiceproto.ToolResultMessage); ok {
				return true
			}
		}
		return false
	})
	for _, m := range ms {
		if strings.Contains(string(m.raw), "turn_ref") || strings.Contains(string(m.raw), "reply_ref") || strings.Contains(string(m.raw), "play_ref") {
			t.Fatalf("legacy peer received a diagnostics reference: %s", m.raw)
		}
	}
}

func TestTurnDiag_UnsolicitedReplyDuringActiveTurn_ReplyRefStablePlayRefDistinct(t *testing.T) {
	deps, buf := newReplyDiagDeps(t)
	deps.autoTurns = true
	prov := &turnDiagProvider{scriptedReplyProvider: newScriptedReplyProvider(), hint: "build-bot"}
	hold := make(chan struct{})
	prov.planHolds[1] = hold
	// Initial presentation and both Play attempts fail synthesis so the card
	// stays retryable and every attempt is observable.
	for i := 0; i < 3; i++ {
		prov.enqueueScript(synthScript{fail: true, errText: "scripted synth failure"})
	}
	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		sc.DiagProvider = "openai"
		return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	rig := newTurnDiagRig(t, "", true, "", "alice", deps, buf, ts, prov)

	rig.sendTurn(t, "utt-1", 1)
	select {
	case <-prov.planEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for planning")
	}
	activeTurnRef, _ := waitForStageLog(t, buf, string(DiagStageCaptureAdmitted), nil)["turn_ref"].(string)

	// An unsolicited reply (no originating turn) arrives during the unrelated active turn.
	deps.registerAndWake(ResolvedReply{
		ReplyID: "rep-unsolicited", SenderAgentID: "build-bot",
		Incoming: voiceproto.IncomingReply{MessageID: "msg-unsolicited", Sender: "build-bot", Project: "alpha", Summary: "Unrequested note."},
	})
	rig.reader.waitFor(t, "card before play", func(ms []wireMsg) bool {
		_, ok := rig.card("msg-unsolicited")
		return ok
	})
	card, _ := rig.card("msg-unsolicited")
	if !reReplyRef.MatchString(card.ReplyRef) {
		t.Fatalf("card reply_ref = %q, want full vr- reference before any play", card.ReplyRef)
	}
	if card.ReplyRef == activeTurnRef || card.LinkedTurnRef == activeTurnRef || card.LinkedTurnRef != "" {
		t.Fatalf("unsolicited card must not use the active turn_ref: card=%+v active=%s", card, activeTurnRef)
	}
	if card.PlayRef != "" {
		t.Fatalf("play_ref %q present before any play", card.PlayRef)
	}
	resolved := waitForStageLog(t, buf, string(DiagStageReplyResolved), nil)
	if resolved["reply_ref"] != card.ReplyRef {
		t.Fatalf("logged reply_ref %v != wire reply_ref %q", resolved["reply_ref"], card.ReplyRef)
	}
	if resolved["linked_turn_ref"] == activeTurnRef {
		t.Fatal("unsolicited reply logged the unrelated active turn_ref as its link")
	}

	close(hold)
	rig.reader.waitFor(t, "tool.result", func(ms []wireMsg) bool {
		for _, m := range ms {
			if _, ok := m.msg.(voiceproto.ToolResultMessage); ok {
				return true
			}
		}
		return false
	})
	// The unrelated turn records no outcome for the unrequested arrival.
	waitForStageLog(t, buf, string(DiagStageTurnComplete), nil)
	if n := len(turnDiagLogs(t, buf, activeTurnRef)[string(DiagStageTurnDispatch)]); n != 1 {
		t.Fatalf("active turn dispatch outcomes = %d, want 1", n)
	}

	for i := 0; i < 2; i++ {
		writeControl(t, rig.conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: rig.ready.Epoch, MessageID: "msg-unsolicited", Action: voiceproto.CardActionSelected,
		})
		want := i + 1
		deadline := time.Now().Add(4 * time.Second)
		for len(filterLogsByStage(parseDiagLogs(t, buf), string(DiagStageReplyPlayTerminal))) < want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	actions := filterLogsByStage(parseDiagLogs(t, buf), string(DiagStageReplyPlayActionWritten))
	if len(actions) != 2 {
		t.Fatalf("play_action_written = %d, want 2", len(actions))
	}
	p1, _ := actions[0]["play_ref"].(string)
	p2, _ := actions[1]["play_ref"].(string)
	if !rePlayRef.MatchString(p1) || !rePlayRef.MatchString(p2) || p1 == p2 {
		t.Fatalf("retry must use a new play_ref: %q %q", p1, p2)
	}
	for _, a := range actions {
		if a["reply_ref"] != card.ReplyRef {
			t.Fatalf("source reply_ref changed across play attempts: %v vs %q", a["reply_ref"], card.ReplyRef)
		}
		if a["play_ref"] == activeTurnRef || a["reply_ref"] == activeTurnRef {
			t.Fatal("play event reused the unrelated turn_ref")
		}
	}
	ms, _ := rig.reader.snapshot()
	for _, m := range ms {
		if c, ok := m.msg.(voiceproto.ReplyCardMessage); ok && c.MessageID == "msg-unsolicited" {
			if c.ReplyRef != card.ReplyRef {
				t.Fatalf("wire reply_ref changed: %q vs %q", c.ReplyRef, card.ReplyRef)
			}
			if c.PlayRef != "" && c.PlayRef != p1 && c.PlayRef != p2 {
				t.Fatalf("wire play_ref %q is not one of the logged attempts", c.PlayRef)
			}
		}
	}
}

func TestTurnDiag_ClarificationLinksToOriginAndRefsSurviveReconnect(t *testing.T) {
	deps, buf := newReplyDiagDeps(t)
	deps.autoTurns = true
	prov := &turnDiagProvider{scriptedReplyProvider: newScriptedReplyProvider(), hint: "build-bot"}
	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, &delegateTestDispatcher{deps: deps}, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)

	rig := newTurnDiagRig(t, "", true, "", "alice", deps, buf, ts, prov)
	rig.sendTurn(t, "utt-1", 1)
	var dispatchMsgID string
	rig.reader.waitFor(t, "tool.result", func(ms []wireMsg) bool {
		for _, m := range ms {
			if tr, ok := m.msg.(voiceproto.ToolResultMessage); ok {
				dispatchMsgID = tr.MessageID
				return true
			}
		}
		return false
	})
	turn1, _ := waitForStageLog(t, buf, string(DiagStageCaptureAdmitted), nil)["turn_ref"].(string)
	sessionID := rig.ready.SessionID
	_ = rig.conn.Close()

	// Reconnect to the same session: a reply to the original dispatch resolves
	// to the same turn_ref, and its reply_ref is stable on the wire.
	rig2 := newTurnDiagRig(t, "", true, sessionID, "alice", deps, buf, ts, prov)
	deps.registerAndWake(ResolvedReply{
		ReplyID: "rep-after-reconnect", SenderAgentID: "build-bot",
		Incoming: voiceproto.IncomingReply{MessageID: "msg-after", ReplyToMessageID: dispatchMsgID, Sender: "build-bot", Project: "alpha", Summary: "Done."},
	})
	rig2.reader.waitFor(t, "card", func([]wireMsg) bool { _, ok := rig2.card("msg-after"); return ok })
	card, _ := rig2.card("msg-after")
	if card.LinkedTurnRef != turn1 {
		t.Fatalf("linked_turn_ref after reconnect = %q, want %q", card.LinkedTurnRef, turn1)
	}
	if !reReplyRef.MatchString(card.ReplyRef) {
		t.Fatalf("reply_ref = %q", card.ReplyRef)
	}

	// Another account never sees this session's references.
	bob := newTurnDiagRigNoReady(t, ts, "bob", sessionID)
	for _, raw := range bob {
		for _, ref := range []string{turn1, card.ReplyRef} {
			if strings.Contains(raw, ref) {
				t.Fatalf("another account received %q: %s", ref, raw)
			}
		}
	}
}

// newTurnDiagRigNoReady dials as user, requests sessionID, and returns every
// raw frame received within a short window.
func newTurnDiagRigNoReady(t *testing.T, ts *httptest.Server, user, sessionID string) []string {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:" + user}})
	if err != nil {
		return nil
	}
	defer func() { _ = conn.Close() }()
	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, SessionID: sessionID,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDiagnosticsV1},
	})
	var out []string
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return out
		}
		out = append(out, string(data))
	}
}

type ambiguousDispatcher struct{ delegateTestDispatcher }

func (d *ambiguousDispatcher) Dispatch(_ context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	return voiceproto.DispatchReceipt{
		RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeAmbiguous,
		Candidates: []voiceproto.RecipientCandidate{
			{AgentID: "a-1", Project: "alpha", DisplayName: "Build One"},
			{AgentID: "a-2", Project: "alpha", DisplayName: "Build Two"},
		},
	}, nil
}

func TestTurnDiag_ClarificationTurnLinksToOriginatingTurn(t *testing.T) {
	deps, buf := newReplyDiagDeps(t)
	deps.autoTurns = true
	prov := &turnDiagProvider{scriptedReplyProvider: newScriptedReplyProvider(), hint: "build"}
	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		return voiceproto.NewSession(prov, &ambiguousDispatcher{delegateTestDispatcher{deps: deps}}, sc)
	}
	ts, _ := startTestServer(t, deps, cfg)
	rig := newTurnDiagRig(t, "", true, "", "alice", deps, buf, ts, prov)

	rig.sendTurn(t, "utt-1", 1)
	waitForStageLog(t, buf, string(DiagStageTurnComplete), nil)
	first, _ := waitForStageLog(t, buf, string(DiagStageCaptureAdmitted), nil)["turn_ref"].(string)
	d := waitForStageLog(t, buf, string(DiagStageTurnDispatch), nil)
	if d["dispatch_outcome"] != "clarify" || d["receipt_class"] != "ambiguous" || d["turn_ref"] != first {
		t.Fatalf("first turn dispatch = %v", d)
	}

	rig.sendTurn(t, "utt-2", 2)
	deadline := time.Now().Add(4 * time.Second)
	var admitted []diagLogRecord
	for time.Now().Before(deadline) {
		admitted = filterLogsByStage(parseDiagLogs(t, buf), string(DiagStageCaptureAdmitted))
		if len(admitted) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(admitted) != 2 {
		t.Fatalf("capture.admitted = %d, want 2", len(admitted))
	}
	second, _ := admitted[1]["turn_ref"].(string)
	if second == first || admitted[1]["linked_turn_ref"] != first {
		t.Fatalf("clarification turn = %v, want own turn_ref linked to %s", admitted[1], first)
	}
	if _, has := admitted[0]["linked_turn_ref"]; has {
		t.Fatal("the originating turn must not carry a link")
	}
	rig.sendTurn(t, "utt-3", 3)
	time.Sleep(200 * time.Millisecond)
	for _, r := range filterLogsByStage(parseDiagLogs(t, buf), string(DiagStageCaptureAdmitted)) {
		if r["turn_ref"] != first && r["turn_ref"] != second && r["linked_turn_ref"] == first {
			t.Fatal("link must be consumed by the next turn only")
		}
	}
}

func TestLogTurnDiag_HostileEnumValuesAreSanitized(t *testing.T) {
	buf := &syncLogBuffer{}
	d := newConnDiagTracker(slog.New(slog.NewJSONHandler(buf, nil)), nil)
	const s = "SENTINEL-ENUM-9913"
	g := voiceproto.GroundingCategories{Intent: s, Recipient: s, Body: s, Evidence: s, Denial: s}
	for _, st := range []voiceproto.TurnDiagStage{
		voiceproto.TurnDiagStageProviderPlan, voiceproto.TurnDiagStageGrounding,
		voiceproto.TurnDiagStageDispatch, voiceproto.TurnDiagStageComplete,
	} {
		d.LogTurnDiag("vt-x", voiceproto.TurnDiagEvent{
			Stage: st, RequestID: s, Provider: s, InputCategory: s, ProposedOp: s, ExecutedOp: s,
			Grounding: &g, DispatchOutcome: s, Receipt: s, Status: s,
		})
	}
	if strings.Contains(buf.String(), s) {
		t.Fatalf("unsanitized value reached the log:\n%s", buf.String())
	}
	if n := len(parseDiagLogs(t, buf)); n != 4 {
		t.Fatalf("records = %d, want 4", n)
	}
}
