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
	"testing"
	"time"
)

type fakeClock struct {
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time { return c.now }
func (c *fakeClock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
}

func defaultTestAgents() []DirectoryAgent {
	return []DirectoryAgent{
		{AgentID: "build-red", Project: "red", DisplayName: "Build Agent (Red)", Role: "build", Allowed: true},
		{AgentID: "build-blue", Project: "blue", DisplayName: "Build Agent (Blue)", Role: "build", Allowed: true},
		{AgentID: "ops-prod", Project: "prod", DisplayName: "Ops Agent (Prod)", Role: "ops", Allowed: false},
	}
}

func newConnectedSimSession(t *testing.T, clk *fakeClock) (*Session, *SimProvider, *SimDispatcher, uint64) {
	t.Helper()
	prov := NewSimProvider()
	tprov := &transcriptProvider{SimProvider: prov, transcript: func(s string) string { return s }}
	disp := NewSimDispatcher(defaultTestAgents())
	sess := NewSession(tprov, disp, SessionConfig{
		SessionID:          "vs_test_01",
		CreditWindowFrames: DefaultCreditWindowFrames,
		IdleTimeout:        30 * time.Second,
		Clock:              clk.Now,
	})
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: DefaultCreditWindowFrames,
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if ready.Epoch != 1 || ready.CreditWindowFrames != DefaultCreditWindowFrames {
		t.Fatalf("unexpected ready: %+v", ready)
	}
	return sess, prov, disp, ready.Epoch
}

func runCommittedTurn(t *testing.T, sess *Session, epoch uint64, uttID string, streamID uint32, reqID, transcript string) {
	t.Helper()
	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, reqID, transcript); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := sess.HandleInputEnd(context.Background(), InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
}

func TestSimulatorRoutingClearAmbiguousDeniedAndReceiptSemantics(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, prov, disp, epoch := newConnectedSimSession(t, clk)

	prov.RegisterUtteranceRoute("red build", ProviderToolCall{
		TargetHint:  "build-red",
		ProjectHint: "red",
	})
	prov.RegisterUtteranceRoute("which build", ProviderToolCall{
		TargetHint: "build",
	})
	prov.RegisterUtteranceRoute("prod ops", ProviderToolCall{
		TargetHint:  "ops-prod",
		ProjectHint: "prod",
	})

	// 1. Clear routing -> accepted receipt BEFORE spoken confirmation; says "sent", never "read".
	runCommittedTurn(t, sess, epoch, "utt_1", 1, "req_clear_1", "Ask the red build agent what failed")

	msgs := sess.OutboundMessages()
	toolIdx, captionIdx := -1, -1
	var clearTool ToolResultMessage
	var clearCaption CaptionUpdateMessage
	for i, m := range msgs {
		if tr, ok := m.(ToolResultMessage); ok && tr.RequestID == "req_clear_1" {
			toolIdx = i
			clearTool = tr
		}
		if cu, ok := m.(CaptionUpdateMessage); ok && toolIdx >= 0 && captionIdx == -1 {
			captionIdx = i
			clearCaption = cu
		}
	}
	if toolIdx < 0 {
		t.Fatalf("missing tool.result for req_clear_1")
	}
	if captionIdx <= toolIdx {
		t.Fatalf("spoken confirmation caption (idx=%d) must not precede Hub tool.result (idx=%d)", captionIdx, toolIdx)
	}
	if clearTool.Outcome != ToolOutcomeAccepted || clearTool.MessageID == "" || clearTool.Recipient != "build-red" {
		t.Fatalf("unexpected clear tool.result: %+v", clearTool)
	}
	lowerCap := strings.ToLower(clearCaption.Text)
	if !strings.Contains(lowerCap, "sent") {
		t.Fatalf("expected acceptance caption to say 'sent', got %q", clearCaption.Text)
	}
	if strings.Contains(lowerCap, "read") {
		t.Fatalf("acceptance caption must never claim recipient 'read' it, got %q", clearCaption.Text)
	}

	// Ack playback completion before next turn.
	pb := lastPlaybackStart(t, sess.OutboundMessages())
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: int64(pb.TotalFrames - 1), Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("ack clear playback: %v", err)
	}

	// 2. Ambiguous routing -> clarification with EMPTY message_id and >=2 candidates.
	runCommittedTurn(t, sess, epoch, "utt_2", 2, "req_ambig_1", "Ask which build agent failed")
	ambigTool := findToolResult(t, sess.OutboundMessages(), "req_ambig_1")
	if ambigTool.Outcome != ToolOutcomeAmbiguous {
		t.Fatalf("outcome = %q, want ambiguous", ambigTool.Outcome)
	}
	if ambigTool.MessageID != "" {
		t.Fatalf("ambiguous tool.result must have empty message_id, got %q", ambigTool.MessageID)
	}
	if len(ambigTool.Candidates) != 2 {
		t.Fatalf("candidates = %d, want 2", len(ambigTool.Candidates))
	}
	ambigPB := lastPlaybackStart(t, sess.OutboundMessages())
	if ambigPB.Kind != PlaybackKindClarification {
		t.Fatalf("ambiguous playback kind = %q, want clarification", ambigPB.Kind)
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: ambigPB.PlaybackID, Generation: ambigPB.Generation, Seq: int64(ambigPB.TotalFrames - 1), Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("ack ambig playback: %v", err)
	}

	// 3. Denied routing -> denied outcome, empty message_id, zero DM persisted for ops-prod.
	runCommittedTurn(t, sess, epoch, "utt_3", 3, "req_denied_1", "Ask prod ops to restart")
	deniedTool := findToolResult(t, sess.OutboundMessages(), "req_denied_1")
	if deniedTool.Outcome != ToolOutcomeDenied || deniedTool.MessageID != "" {
		t.Fatalf("unexpected denied tool.result: %+v", deniedTool)
	}
	if len(disp.SentDMs()) != 1 {
		t.Fatalf("SentDMs = %d, want 1 (only clear send)", len(disp.SentDMs()))
	}
}

func TestSimulatorRetryIdempotencyNoDuplicateDM(t *testing.T) {
	clk := newFakeClock()
	sess, prov, disp, epoch := newConnectedSimSession(t, clk)

	prov.RegisterUtteranceRoute("red build", ProviderToolCall{
		TargetHint:  "build-red",
		ProjectHint: "red",
	})

	// Two turns retrying the exact same stable request_id must produce only 1 DM
	// and return the identical message_id.
	runCommittedTurn(t, sess, epoch, "utt_r1", 1, "req_idem_42", "Ask red build for logs")
	runCommittedTurn(t, sess, epoch, "utt_r2", 2, "req_idem_42", "Ask red build for logs")

	if got := disp.DispatchCalls("req_idem_42"); got != 2 {
		t.Fatalf("DispatchCalls = %d, want 2", got)
	}
	dms := disp.SentDMs()
	if len(dms) != 1 {
		t.Fatalf("SentDMs = %d, want 1 (no duplicate DM on retry)", len(dms))
	}

	var msgIDs []string
	for _, m := range sess.OutboundMessages() {
		if tr, ok := m.(ToolResultMessage); ok && tr.RequestID == "req_idem_42" {
			msgIDs = append(msgIDs, tr.MessageID)
		}
	}
	if len(msgIDs) != 2 || msgIDs[0] != msgIDs[1] || msgIDs[0] == "" {
		t.Fatalf("retry message_ids = %v, want two identical non-empty IDs", msgIDs)
	}
}

func TestSimulatorUnknownDeliveryStaysUnknownUntilReconciled(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, prov, disp, epoch := newConnectedSimSession(t, clk)

	prov.RegisterUtteranceRoute("red build", ProviderToolCall{
		TargetHint:  "build-red",
		ProjectHint: "red",
	})
	disp.ForceUnknown("req_unk_1", &DispatchReceipt{
		Outcome:   ToolOutcomeAccepted,
		MessageID: "msg_reconciled_001",
		Recipient: "build-red",
		Project:   "red",
	})

	runCommittedTurn(t, sess, epoch, "utt_u1", 1, "req_unk_1", "Ask red build about status")

	tr := findToolResult(t, sess.OutboundMessages(), "req_unk_1")
	if tr.Outcome != ToolOutcomeUnknown || tr.MessageID != "" {
		t.Fatalf("initial outcome = %+v, want unknown with empty message_id", tr)
	}
	// Verify no blind retry occurred and no DM yet.
	if disp.DispatchCalls("req_unk_1") != 1 {
		t.Fatalf("DispatchCalls = %d, want 1 (no blind retry)", disp.DispatchCalls("req_unk_1"))
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("SentDMs = %d, want 0 before reconciliation", len(disp.SentDMs()))
	}

	// Explicit reconciliation resolves delivery without blind re-dispatch.
	reconciled, err := sess.ReconcileUnknown(ctx, "req_unk_1")
	if err != nil {
		t.Fatalf("ReconcileUnknown: %v", err)
	}
	if reconciled.Outcome != ToolOutcomeAccepted || reconciled.MessageID != "msg_reconciled_001" {
		t.Fatalf("reconciled = %+v, want accepted msg_reconciled_001", reconciled)
	}
	if disp.DispatchCalls("req_unk_1") != 1 {
		t.Fatalf("DispatchCalls after reconcile = %d, want 1", disp.DispatchCalls("req_unk_1"))
	}
	if len(disp.SentDMs()) != 1 {
		t.Fatalf("SentDMs after reconcile = %d, want 1", len(disp.SentDMs()))
	}
}

func TestSimulatorInputDiscardEmitsZeroToolCalls(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, prov, disp, epoch := newConnectedSimSession(t, clk)

	prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})

	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch,
		UtteranceID: "utt_disc", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_disc", "Ask red build"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch,
		UtteranceID: "utt_disc", StreamID: 1, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}
	if prov.ToolCallsCreated() != 0 || len(disp.SentDMs()) != 0 {
		t.Fatalf("discarded input should produce 0 tool calls and 0 DMs, got calls=%d dms=%d", prov.ToolCallsCreated(), len(disp.SentDMs()))
	}
}

func TestSimulatorBoundedCreditPacingAndSeparationInvariants(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, _, _, epoch := newConnectedSimSession(t, clk)

	// Deliver a 30-frame delayed reply while present and quiet.
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID:  "msg_paced_1",
		Sender:     "build-red",
		Project:    "red",
		Summary:    "All 42 tests passed.",
		FrameCount: 30,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}

	pb := lastPlaybackStart(t, sess.OutboundMessages())
	if pb.Kind != PlaybackKindReply || pb.TotalFrames != 30 {
		t.Fatalf("unexpected playback.start: %+v", pb)
	}

	// Count playback frames for this stream: must be bounded by DefaultCreditWindowFrames (12).
	replyFrames := framesForStream(sess.OutboundFrames(), pb.StreamID)
	if len(replyFrames) != DefaultCreditWindowFrames {
		t.Fatalf("initial in-flight frames = %d, want bounded credit window %d", len(replyFrames), DefaultCreditWindowFrames)
	}
	if replyFrames[len(replyFrames)-1].Sequence != 11 {
		t.Fatalf("last initial seq = %d, want 11", replyFrames[len(replyFrames)-1].Sequence)
	}

	// Strict invariant: card.action(displayed) does NOT complete playback or release credit.
	if err := sess.HandleCardAction(ctx, CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
		MessageID: "msg_paced_1", Action: CardActionDisplayed,
	}); err != nil {
		t.Fatalf("HandleCardAction(displayed): %v", err)
	}
	rec, _ := sess.Reply("msg_paced_1")
	if !rec.CardDisplayed || rec.Completed {
		t.Fatalf("card displayed must not mark playback completed: %+v", rec)
	}

	// Ack progress seq=11 -> opens next 12 frames (12..23).
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 11, Status: PlaybackAckProgress,
	}); err != nil {
		t.Fatalf("progress ack 11: %v", err)
	}
	replyFrames = framesForStream(sess.OutboundFrames(), pb.StreamID)
	if len(replyFrames) != 24 {
		t.Fatalf("frames after ack 11 = %d, want 24", len(replyFrames))
	}

	// Ack progress seq=23 -> sends final 6 frames (24..29) + playback.end(generated).
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 23, Status: PlaybackAckProgress,
	}); err != nil {
		t.Fatalf("progress ack 23: %v", err)
	}
	replyFrames = framesForStream(sess.OutboundFrames(), pb.StreamID)
	if len(replyFrames) != 30 {
		t.Fatalf("frames after ack 23 = %d, want 30", len(replyFrames))
	}

	// Strict invariant: playback.end(generated) != playback.ack(completed).
	if !hasPlaybackEndReason(sess.OutboundMessages(), pb.PlaybackID, PlaybackEndGenerated) {
		t.Fatalf("expected playback.end(generated) after final frame")
	}
	rec, _ = sess.Reply("msg_paced_1")
	if rec.Completed {
		t.Fatalf("playback.end(generated) must NEVER mark reply completed")
	}

	// Only explicit playback.ack(completed) marks reply completed.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 29, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("completed ack: %v", err)
	}
	rec, _ = sess.Reply("msg_paced_1")
	if !rec.Completed || rec.PlaybackState != CardPlaybackCompleted {
		t.Fatalf("expected reply completed after playback.ack(completed), got %+v", rec)
	}
}

func TestSimulatorBoundedIdleTimeoutAndReconnectAudioGate(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, _, _, _ := newConnectedSimSession(t, clk)

	// Not idle yet at 29s.
	clk.Advance(29 * time.Second)
	if sess.CheckIdleTimeout() {
		t.Fatalf("session should not time out at 29s (timeout=30s)")
	}

	// Times out at 30s.
	clk.Advance(2 * time.Second)
	if !sess.CheckIdleTimeout() {
		t.Fatalf("session should time out at 31s")
	}

	var sawClose bool
	for _, m := range sess.OutboundMessages() {
		if cm, ok := m.(SessionCloseMessage); ok && cm.Code == CloseCodeIdleTimeout {
			sawClose = true
		}
	}
	if !sawClose {
		t.Fatalf("expected session.close(idle_timeout) message")
	}

	// Transport reconnects but has NOT sent session.hello yet: outbound audio must stay gated!
	sess.BeginTransportConnect()
	framesBefore := len(sess.OutboundFrames())
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg_pre_hello", Sender: "build-red", Project: "red", Summary: "Waiting for hello.", FrameCount: 6,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply pre-hello: %v", err)
	}
	if len(sess.OutboundFrames()) != framesBefore {
		t.Fatalf("outbound audio must be gated until session.hello reconciles")
	}
}

func TestPlaybackAckRangeValidationAndStaleCloseAndInputEndGuards(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, _, _, epoch := newConnectedSimSession(t, clk)

	// Start a 30-frame reply (12 frames emitted initially: seq 0..11).
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg_ack_bounds", Sender: "build-red", Project: "red", Summary: "Long output", FrameCount: 30,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	pb := lastPlaybackStart(t, sess.OutboundMessages())
	framesBefore := len(framesForStream(sess.OutboundFrames(), pb.StreamID))

	// Early completion at seq 0 must be rejected.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 0, Status: PlaybackAckCompleted,
	}); err == nil {
		t.Fatalf("expected early completion at seq 0 to be rejected")
	}
	// Completion at unsent final seq 29 must be rejected.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 29, Status: PlaybackAckCompleted,
	}); err == nil {
		t.Fatalf("expected completion at unsent seq 29 to be rejected")
	}
	// Progress past sent seq (29 > 11) must be rejected without emitting more frames.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 29, Status: PlaybackAckProgress,
	}); err == nil {
		t.Fatalf("expected progress past sent seq to be rejected")
	}
	if got := len(framesForStream(sess.OutboundFrames(), pb.StreamID)); got != framesBefore {
		t.Fatalf("rejected acks must not advance credit window: got %d frames, want %d", got, framesBefore)
	}
	if rec, _ := sess.Reply("msg_ack_bounds"); rec.Completed {
		t.Fatalf("reply must remain incomplete after rejected acks")
	}

	// Background navigation while present keeps playback working.
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch,
		Presence: PresenceBackground, ActiveView: "chat",
	}); err != nil {
		t.Fatalf("activity background: %v", err)
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 11, Status: PlaybackAckProgress,
	}); err != nil {
		t.Fatalf("progress ack during background navigation should succeed: %v", err)
	}
	if got := len(framesForStream(sess.OutboundFrames(), pb.StreamID)); got != 24 {
		t.Fatalf("expected 24 frames after valid progress ack during background navigation, got %d", got)
	}

	// Mismatched input.end must not clobber live input turn.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch,
		UtteranceID: "utt_live", StreamID: 9, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_live", "Hello"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch,
		UtteranceID: "utt_wrong", StreamID: 9, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
	}); err == nil {
		t.Fatalf("expected mismatched input.end to fail")
	}
	// Original live turn should still end cleanly.
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch,
		UtteranceID: "utt_live", StreamID: 9, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
	}); err != nil {
		t.Fatalf("original live input turn should still be active: %v", err)
	}

	// Stale-epoch session.close must be rejected without tearing down the live session.
	if err := sess.HandleClose(SessionCloseMessage{
		V: ProtocolVersion, Type: TypeSessionClose, Epoch: epoch + 1, Code: CloseCodeNormal,
	}); err == nil {
		t.Fatalf("expected stale-epoch session.close to be rejected")
	}
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
	}); err != nil {
		t.Fatalf("session should still be live after rejected stale close: %v", err)
	}
}

func TestStalledPlaybackAndInputTimeoutAndCloseMidPlaybackRecovery(t *testing.T) {
	ctx := context.Background()

	t.Run("stalled_playback_times_out_and_recovers_on_reconnect", func(t *testing.T) {
		clk := newFakeClock()
		sess, _, _, _ := newConnectedSimSession(t, clk)

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_stall_pb", Sender: "build-red", Project: "red", Summary: "Stalled reply", FrameCount: 20,
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		clk.Advance(31 * time.Second)
		if !sess.CheckIdleTimeout() {
			t.Fatalf("expected stalled active playback to time out after idle duration")
		}
		rec, ok := sess.Reply("msg_stall_pb")
		if !ok || rec.Completed || rec.PlaybackState != CardPlaybackPending {
			t.Fatalf("timed-out reply must transition back to pending/recoverable: %+v", rec)
		}

		msgsBefore := len(sess.OutboundMessages())
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		})
		if err != nil {
			t.Fatalf("reconnect hello: %v", err)
		}
		if ready.PendingCount != 1 {
			t.Fatalf("PendingCount = %d, want 1", ready.PendingCount)
		}
		if !hasReplyCard(sess.OutboundMessages()[msgsBefore:], "msg_stall_pb", CardPlaybackPending) {
			t.Fatalf("expected recovered pending reply.card on reconnect")
		}
		if pb := lastPlaybackStart(t, sess.OutboundMessages()); pb.Kind != PlaybackKindCue {
			t.Fatalf("expected return cue on reconnect, got %+v", pb)
		}
	})

	t.Run("stalled_input_times_out", func(t *testing.T) {
		clk := newFakeClock()
		sess, _, _, epoch := newConnectedSimSession(t, clk)

		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch,
			UtteranceID: "utt_stall", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "req_stall", "unfinished"); err != nil {
			t.Fatalf("input start: %v", err)
		}
		clk.Advance(31 * time.Second)
		if !sess.CheckIdleTimeout() {
			t.Fatalf("expected stalled active input to time out")
		}
	})

	t.Run("close_mid_playback_transitions_reply_pending_and_offers_on_return", func(t *testing.T) {
		clk := newFakeClock()
		sess, prov, _, epoch := newConnectedSimSession(t, clk)
		prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_close_mid", Sender: "build-red", Project: "red", Summary: "Interrupted by close", FrameCount: 20,
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		if err := sess.HandleClose(SessionCloseMessage{
			V: ProtocolVersion, Type: TypeSessionClose, Epoch: epoch, Code: CloseCodeClientExit,
		}); err != nil {
			t.Fatalf("HandleClose: %v", err)
		}
		rec, ok := sess.Reply("msg_close_mid")
		if !ok || rec.Completed || rec.PlaybackState != CardPlaybackPending {
			t.Fatalf("reply must become pending/recoverable after HandleClose mid-playback: %+v", rec)
		}

		msgsBefore := len(sess.OutboundMessages())
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		})
		if err != nil {
			t.Fatalf("reconnect hello: %v", err)
		}
		if !hasReplyCard(sess.OutboundMessages()[msgsBefore:], "msg_close_mid", CardPlaybackPending) {
			t.Fatalf("expected pending reply.card on reconnect after close")
		}
		runCommittedTurn(t, sess, ready.Epoch, "utt_after_close", 1, "req_after_close", "Ask red build for status")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
			PlaybackID: receiptPB.PlaybackID, Generation: receiptPB.Generation,
			Seq: int64(receiptPB.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("ack receipt: %v", err)
		}
		if offerPB := lastPlaybackStart(t, sess.OutboundMessages()); offerPB.Kind != PlaybackKindCatchupOffer {
			t.Fatalf("expected catchup_offer on return after close mid-playback, got %+v", offerPB)
		}
	})
}

func TestLiveStaleGenerationAckAndCancelFences(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, _, _, _ := newConnectedSimSession(t, clk)

	// Start a 20-frame reply, disconnect, and resume so pbResumed keeps the SAME
	// PlaybackID with a strictly newer Generation.
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg_fence", Sender: "build-red", Project: "red", Summary: "Fenced reply", FrameCount: 20,
	}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	pb1 := lastPlaybackStart(t, sess.OutboundMessages())
	sess.Disconnect()
	ready2, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
		ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		Cursor: &PlaybackCursor{
			PlaybackID: pb1.PlaybackID, Generation: pb1.Generation,
			LastAckedSeq: 3, CommittedSeq: 4, BufferedSeq: 5,
		},
	})
	if err != nil {
		t.Fatalf("resume hello: %v", err)
	}
	pb2 := lastPlaybackStart(t, sess.OutboundMessages())
	if pb2.PlaybackID != pb1.PlaybackID || pb2.Generation <= pb1.Generation {
		t.Fatalf("expected same playback_id with higher generation: pb1=%+v pb2=%+v", pb1, pb2)
	}
	framesBefore := len(framesForStream(sess.OutboundFrames(), pb2.StreamID))

	// 1. Same PlaybackID, stale Generation -> MUST reject with stale_generation and leave playback/credit untouched.
	msgsBefore := len(sess.OutboundMessages())
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready2.Epoch,
		PlaybackID: pb2.PlaybackID, Generation: pb1.Generation, Seq: 17, Status: PlaybackAckProgress,
	}); err == nil {
		t.Fatalf("expected stale-generation ack (same playback_id) to be rejected")
	}
	if !hasSessionErrorCode(sess.OutboundMessages()[msgsBefore:], ErrCodeStaleGeneration) {
		t.Fatalf("expected stale_generation error for same-id/old-gen ack")
	}
	if got := len(framesForStream(sess.OutboundFrames(), pb2.StreamID)); got != framesBefore {
		t.Fatalf("stale-generation ack mutated credit window: got %d frames, want %d", got, framesBefore)
	}

	// 2. Matching Generation, wrong PlaybackID -> MUST reject with stale_generation and leave playback/credit untouched.
	msgsBefore = len(sess.OutboundMessages())
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready2.Epoch,
		PlaybackID: "pb_wrong_id", Generation: pb2.Generation, Seq: 17, Status: PlaybackAckProgress,
	}); err == nil {
		t.Fatalf("expected wrong-playback_id ack (matching generation) to be rejected")
	}
	if !hasSessionErrorCode(sess.OutboundMessages()[msgsBefore:], ErrCodeStaleGeneration) {
		t.Fatalf("expected stale_generation error for wrong-id/matching-gen ack")
	}
	if got := len(framesForStream(sess.OutboundFrames(), pb2.StreamID)); got != framesBefore {
		t.Fatalf("wrong-id ack mutated credit window: got %d frames, want %d", got, framesBefore)
	}

	// 3. Stale-generation session.cancel -> MUST reject with stale_generation and keep pb2 alive.
	msgsBefore = len(sess.OutboundMessages())
	if err := sess.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready2.Epoch,
		Generation: pb1.Generation, PlaybackID: pb2.PlaybackID, Reason: "stale_barge_in",
	}); err == nil {
		t.Fatalf("expected stale-generation session.cancel to be rejected")
	}
	if !hasSessionErrorCode(sess.OutboundMessages()[msgsBefore:], ErrCodeStaleGeneration) {
		t.Fatalf("expected stale_generation error for stale cancel")
	}
	if hasPlaybackEndReason(sess.OutboundMessages()[msgsBefore:], pb2.PlaybackID, PlaybackEndCancelled) {
		t.Fatalf("stale cancel must not emit playback.end(cancelled)")
	}

	// Positive control: pb2 is still alive and completable with current generation & ID.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready2.Epoch,
		PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: 17, Status: PlaybackAckProgress,
	}); err != nil {
		t.Fatalf("valid progress ack on live pb2 failed: %v", err)
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready2.Epoch,
		PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: 19, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("valid completed ack on live pb2 failed: %v", err)
	}
	if rec, _ := sess.Reply("msg_fence"); !rec.Completed {
		t.Fatalf("expected msg_fence completed after valid current-generation ack")
	}
}

func hasSessionErrorCode(msgs []Message, code ErrorCode) bool {
	for _, m := range msgs {
		if em, ok := m.(SessionErrorMessage); ok && em.Code == code {
			return true
		}
	}
	return false
}

func TestLiveStaleEpochRejectedAcrossAllHandlers(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	sess, _, _, epoch1 := newConnectedSimSession(t, clk)

	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg_ep", Sender: "build-red", Project: "red", Summary: "Epoch fenced", FrameCount: 20,
	}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	pb1 := lastPlaybackStart(t, sess.OutboundMessages())

	// Reconnect to epoch 2, resuming pb2 from seq 6.
	sess.Disconnect()
	ready2, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
		ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		Cursor: &PlaybackCursor{
			PlaybackID: pb1.PlaybackID, Generation: pb1.Generation,
			LastAckedSeq: 3, CommittedSeq: 4, BufferedSeq: 5,
		},
	})
	if err != nil {
		t.Fatalf("reconnect hello: %v", err)
	}
	epoch2 := ready2.Epoch
	if epoch2 <= epoch1 {
		t.Fatalf("expected epoch2 > epoch1, got %d <= %d", epoch2, epoch1)
	}
	pb2 := lastPlaybackStart(t, sess.OutboundMessages())

	// Positive control: current-epoch message is accepted.
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch2, Presence: PresenceActive, ActiveView: "voice",
	}); err != nil {
		t.Fatalf("current-epoch activity.update failed: %v", err)
	}

	framesBefore := len(framesForStream(sess.OutboundFrames(), pb2.StreamID))

	cases := []struct {
		name string
		call func() error
	}{
		{
			name: "playback_ack_progress",
			call: func() error {
				return sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch1,
					PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: 17, Status: PlaybackAckProgress,
				})
			},
		},
		{
			name: "playback_ack_completed",
			call: func() error {
				return sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch1,
					PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: 19, Status: PlaybackAckCompleted,
				})
			},
		},
		{
			name: "session_cancel",
			call: func() error {
				return sess.HandleSessionCancel(SessionCancelMessage{
					V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch1,
					Generation: pb2.Generation, PlaybackID: pb2.PlaybackID, Reason: "stale_cancel",
				})
			},
		},
		{
			name: "card_action_dismiss",
			call: func() error {
				return sess.HandleCardAction(ctx, CardActionMessage{
					V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch1,
					MessageID: "msg_ep", Action: CardActionDismissed,
				})
			},
		},
		{
			name: "input_start",
			call: func() error {
				return sess.HandleInputStart(InputStartMessage{
					V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch1,
					UtteranceID: "utt_stale", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
				}, "req_stale", "stale")
			},
		},
		{
			name: "input_end",
			call: func() error {
				return sess.HandleInputEnd(ctx, InputEndMessage{
					V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch1,
					UtteranceID: "utt_stale", StreamID: 1, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
				})
			},
		},
		{
			name: "activity_update_away",
			call: func() error {
				return sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch1, Presence: PresenceAway,
				})
			},
		},
		{
			name: "session_close",
			call: func() error {
				return sess.HandleClose(SessionCloseMessage{
					V: ProtocolVersion, Type: TypeSessionClose, Epoch: epoch1, Code: CloseCodeNormal,
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgsBefore := len(sess.OutboundMessages())
			if err := tc.call(); err == nil {
				t.Fatalf("expected stale-epoch %s to be rejected", tc.name)
			}
			if !hasSessionErrorCode(sess.OutboundMessages()[msgsBefore:], ErrCodeStaleEpoch) {
				t.Fatalf("expected ErrCodeStaleEpoch for %s", tc.name)
			}
		})
	}

	// Verify live state was completely untouched by all stale-epoch calls.
	if got := len(framesForStream(sess.OutboundFrames(), pb2.StreamID)); got != framesBefore {
		t.Fatalf("stale-epoch calls mutated credit window: got %d frames, want %d", got, framesBefore)
	}
	rec, ok := sess.Reply("msg_ep")
	if !ok || rec.Completed || rec.Dismissed {
		t.Fatalf("stale-epoch calls must not consume or dismiss reply: %+v", rec)
	}

	// Positive control: current-epoch playback is still live and completable.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch2,
		PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: 17, Status: PlaybackAckProgress,
	}); err != nil {
		t.Fatalf("current-epoch progress ack failed: %v", err)
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch2,
		PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: 19, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("current-epoch completed ack failed: %v", err)
	}
	if rec, _ := sess.Reply("msg_ep"); !rec.Completed {
		t.Fatalf("expected msg_ep completed under current epoch")
	}
}

func TestBeginTransportConnectIdleClockAndNoHelloExpiry(t *testing.T) {
	clk := newFakeClock()
	sess, _, _, _ := newConnectedSimSession(t, clk)

	// Idle close after 31s (idleTimeout=30s).
	clk.Advance(31 * time.Second)
	if !sess.CheckIdleTimeout() {
		t.Fatalf("expected initial idle close")
	}

	// Long gap (1 hour), then fresh transport connect before session.hello.
	clk.Advance(time.Hour)
	sess.BeginTransportConnect()

	// Immediate CheckIdleTimeout tick must NOT kill the fresh pre-hello transport.
	if sess.CheckIdleTimeout() {
		t.Fatalf("fresh BeginTransportConnect must receive a full idleTimeout window before expiring")
	}

	// Still alive just before idleTimeout (29s).
	clk.Advance(29 * time.Second)
	if sess.CheckIdleTimeout() {
		t.Fatalf("pre-hello transport should remain alive at 29s (< 30s idleTimeout)")
	}

	// Bounded no-hello expiry: expires once idleTimeout elapses without session.hello.
	clk.Advance(2 * time.Second)
	if !sess.CheckIdleTimeout() {
		t.Fatalf("hello-less transport must expire after idleTimeout")
	}
}

// --- Test helpers ---

func findToolResult(t *testing.T, msgs []Message, reqID string) ToolResultMessage {
	t.Helper()
	for i := len(msgs) - 1; i >= 0; i-- {
		if tr, ok := msgs[i].(ToolResultMessage); ok && tr.RequestID == reqID {
			return tr
		}
	}
	t.Fatalf("tool.result for request_id %q not found", reqID)
	return ToolResultMessage{}
}

func lastPlaybackStart(t *testing.T, msgs []Message) PlaybackStartMessage {
	t.Helper()
	for i := len(msgs) - 1; i >= 0; i-- {
		if pb, ok := msgs[i].(PlaybackStartMessage); ok {
			return pb
		}
	}
	t.Fatalf("no playback.start message found")
	return PlaybackStartMessage{}
}

func framesForStream(frames []AudioFrame, streamID uint32) []AudioFrame {
	var out []AudioFrame
	for _, f := range frames {
		if f.StreamID == streamID {
			out = append(out, f)
		}
	}
	return out
}

func hasPlaybackEndReason(msgs []Message, pbID string, reason PlaybackEndReason) bool {
	for _, m := range msgs {
		if pe, ok := m.(PlaybackEndMessage); ok && pe.PlaybackID == pbID && pe.Reason == reason {
			return true
		}
	}
	return false
}
