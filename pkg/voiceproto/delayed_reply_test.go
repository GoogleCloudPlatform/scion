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
	"strings"
	"testing"
	"time"
)

// TestDelayedReplyMatrix1D proves all 5 scripted delayed-reply (1D) scenarios
// with structured timeline logs (arrival, first_playable_audio, stop, completion).
func TestDelayedReplyMatrix1D(t *testing.T) {
	t.Run("1_present_quiet_connected", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		sess, prov, _, epoch := newConnectedSimSession(t, clk)

		clk.Advance(500 * time.Millisecond)
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:  "msg_1d_1",
			Sender:     "build-red",
			Project:    "red",
			Summary:    "Build failed in pkg/hub/authz_test.go.",
			Link:       "/projects/red/dm/build-red#msg_1d_1",
			FrameCount: 8,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		// Zero new tool calls and no new user turn required.
		if prov.ToolCallsCreated() != 0 {
			t.Fatalf("ToolCallsCreated = %d, want 0", prov.ToolCallsCreated())
		}

		// Verify 1 cue, 1 attributed reply playback, and attributed caption.
		var cueCount, replyPBCount int
		var replyPB PlaybackStartMessage
		var replyCaption string
		for _, m := range sess.OutboundMessages() {
			switch msg := m.(type) {
			case PlaybackStartMessage:
				switch msg.Kind {
				case PlaybackKindCue:
					cueCount++
				case PlaybackKindReply:
					replyPBCount++
					replyPB = msg
				}
			case CaptionUpdateMessage:
				if msg.PlaybackID == replyPB.PlaybackID && replyPB.PlaybackID != "" {
					replyCaption = msg.Text
				}
			}
		}
		if cueCount != 1 || replyPBCount != 1 {
			t.Fatalf("cueCount=%d replyPBCount=%d, want 1 and 1", cueCount, replyPBCount)
		}
		if !strings.Contains(replyCaption, "build-red") || !strings.Contains(replyCaption, "red") {
			t.Fatalf("expected attributed summary mentioning sender and project, got %q", replyCaption)
		}

		clk.Advance(200 * time.Millisecond)
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: replyPB.PlaybackID, Generation: replyPB.Generation, Seq: 7, Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(completed): %v", err)
		}

		// Audit structured timeline: arrival -> first_playable_audio -> completion.
		assertTimelineSequence(t, sess.Timeline(), "msg_1d_1", []TimelineEventKind{
			TimelineArrival,
			TimelineCardEmitted,
			TimelineFirstPlayableAudio,
			TimelineCompletion,
		})
	})

	t.Run("2_user_talking_preserve_turn_wait_until_safe", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		sess, _, _, epoch := newConnectedSimSession(t, clk)

		// User starts talking (PTT).
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch,
			UtteranceID: "utt_talk", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "req_talk", "Hold on let me finish"); err != nil {
			t.Fatalf("HandleInputStart: %v", err)
		}

		framesBefore := len(sess.OutboundFrames())
		clk.Advance(100 * time.Millisecond)
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:  "msg_1d_2",
			Sender:     "build-red",
			Project:    "red",
			Summary:    "Tests are green now.",
			FrameCount: 6,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply while talking: %v", err)
		}

		// Card must be shown, turn preserved, ZERO audio while user is talking.
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("audio emitted while user talking: before=%d after=%d", framesBefore, len(sess.OutboundFrames()))
		}
		if !hasReplyCard(sess.OutboundMessages(), "msg_1d_2", CardPlaybackPending) {
			t.Fatalf("expected pending reply.card while user is talking")
		}

		// User cancels/ends input -> now safe to play pending reply.
		clk.Advance(300 * time.Millisecond)
		if err := sess.HandleInputEnd(ctx, InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch,
			UtteranceID: "utt_talk", StreamID: 1, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
		}); err != nil {
			t.Fatalf("HandleInputEnd: %v", err)
		}

		pb := lastPlaybackStart(t, sess.OutboundMessages())
		if pb.Kind != PlaybackKindReply || len(pb.MessageIDs) != 1 || pb.MessageIDs[0] != "msg_1d_2" {
			t.Fatalf("expected msg_1d_2 to start playing once user finished talking, got %+v", pb)
		}
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 5, Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("ack completed: %v", err)
		}
		assertTimelineSequence(t, sess.Timeline(), "msg_1d_2", []TimelineEventKind{
			TimelineArrival,
			TimelineCardEmitted,
			TimelineFirstPlayableAudio,
			TimelineCompletion,
		})
	})

	t.Run("3_another_reply_playing_queue_select_generation_fence_and_remainder", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		sess, _, _, epoch := newConnectedSimSession(t, clk)

		// Reply 1 arrives and starts playing.
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_r1", Sender: "build-red", Project: "red", Summary: "First reply.", FrameCount: 10,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply r1: %v", err)
		}
		pb1 := lastPlaybackStart(t, sess.OutboundMessages())

		// Reply 2 arrives while Reply 1 is playing -> queued in arrival order, does NOT interrupt.
		clk.Advance(50 * time.Millisecond)
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_r2", Sender: "build-blue", Project: "blue", Summary: "Second reply.", FrameCount: 6,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply r2: %v", err)
		}
		if !hasReplyCard(sess.OutboundMessages(), "msg_r2", CardPlaybackQueued) {
			t.Fatalf("expected queued reply.card for msg_r2")
		}
		pending := sess.PendingReplyIDs()
		if len(pending) != 2 || pending[0] != "msg_r1" || pending[1] != "msg_r2" {
			t.Fatalf("pending order = %v, want [msg_r1 msg_r2]", pending)
		}

		// User explicitly selects msg_r2 -> stops msg_r1 with generation fence, plays msg_r2.
		clk.Advance(50 * time.Millisecond)
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
			MessageID: "msg_r2", Action: CardActionSelected,
		}); err != nil {
			t.Fatalf("HandleCardAction(selected): %v", err)
		}
		if !hasPlaybackEndReason(sess.OutboundMessages(), pb1.PlaybackID, PlaybackEndCancelled) {
			t.Fatalf("expected playback.end(cancelled) for interrupted reply 1")
		}
		pb2 := lastPlaybackStart(t, sess.OutboundMessages())
		if pb2.Generation <= pb1.Generation {
			t.Fatalf("selected reply generation (%d) must be > interrupted generation (%d)", pb2.Generation, pb1.Generation)
		}
		if len(pb2.MessageIDs) != 1 || pb2.MessageIDs[0] != "msg_r2" {
			t.Fatalf("expected playback for msg_r2, got %+v", pb2)
		}

		// Stale-generation ack for pb1 MUST be rejected and MUST NOT consume msg_r1.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: pb1.PlaybackID, Generation: pb1.Generation, Seq: 9, Status: PlaybackAckCompleted,
		}); err == nil {
			t.Fatalf("expected stale-generation ack for pb1 to be rejected")
		}
		rec1, _ := sess.Reply("msg_r1")
		if rec1.Completed || !rec1.HasRemainder {
			t.Fatalf("stale ack must not complete msg_r1; want HasRemainder=true, got %+v", rec1)
		}

		// Complete msg_r2 -> Hub offers remainder of interrupted msg_r1.
		clk.Advance(100 * time.Millisecond)
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: 5, Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete msg_r2: %v", err)
		}
		remPB := lastPlaybackStart(t, sess.OutboundMessages())
		if remPB.Kind != PlaybackKindRemainderOffer {
			t.Fatalf("expected remainder_offer playback after selected reply completed, got %+v", remPB)
		}

		assertTimelineSequence(t, sess.Timeline(), "msg_r1", []TimelineEventKind{
			TimelineArrival,
			TimelineFirstPlayableAudio,
			TimelineStop,
		})
		assertTimelineSequence(t, sess.Timeline(), "msg_r2", []TimelineEventKind{
			TimelineArrival,
			TimelineFirstPlayableAudio,
			TimelineCompletion,
		})
	})

	t.Run("4_away_or_expired_zero_audio_then_return_new_request_first_then_catchup", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		sess, prov, _, epoch := newConnectedSimSession(t, clk)

		prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})

		// User goes away.
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("HandleActivityUpdate(away): %v", err)
		}

		framesBefore := len(sess.OutboundFrames())
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_away_1", Sender: "build-red", Project: "red", Summary: "Deploy finished.", FrameCount: 6,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply while away: %v", err)
		}

		// Zero audio while away, reply retained in pending.
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("expected zero audio while away, got %d new frames", len(sess.OutboundFrames())-framesBefore)
		}
		if pending := sess.PendingReplyIDs(); len(pending) != 1 || pending[0] != "msg_away_1" {
			t.Fatalf("pending = %v, want [msg_away_1]", pending)
		}

		// Session also expires via idle timeout while away -> still retained, zero audio.
		clk.Advance(35 * time.Second)
		if !sess.CheckIdleTimeout() {
			t.Fatalf("expected idle timeout")
		}
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("expected zero audio after expiry")
		}

		// User returns (reconnects with session.hello): 1 cue, new request first, then catch-up offer.
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		})
		if err != nil {
			t.Fatalf("reconnect HandleHello: %v", err)
		}
		if ready.PendingCount != 1 {
			t.Fatalf("PendingCount = %d, want 1", ready.PendingCount)
		}
		cuePB := lastPlaybackStart(t, sess.OutboundMessages())
		if cuePB.Kind != PlaybackKindCue {
			t.Fatalf("expected 1 return cue, got %+v", cuePB)
		}

		// User issues a new request first.
		runCommittedTurn(t, sess, ready.Epoch, "utt_return", 1, "req_return_1", "Ask red build for current commit")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		if receiptPB.Kind != PlaybackKindReceipt {
			t.Fatalf("expected new request receipt handled first, got %+v", receiptPB)
		}

		// Once new request finishes playing, Hub offers catch-up for pending replies.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
			PlaybackID: receiptPB.PlaybackID, Generation: receiptPB.Generation, Seq: int64(receiptPB.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete new request receipt: %v", err)
		}
		catchupPB := lastPlaybackStart(t, sess.OutboundMessages())
		if catchupPB.Kind != PlaybackKindCatchupOffer {
			t.Fatalf("expected catchup_offer after new request completed, got %+v", catchupPB)
		}
	})

	t.Run("5a_disconnect_before_playback_ack_suppresses_stale_rejects_stale_epoch_recovers_item", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		sess, _, _, epoch1 := newConnectedSimSession(t, clk)

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_dc_1", Sender: "build-red", Project: "red", Summary: "Migration complete.", FrameCount: 20,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		pb1 := lastPlaybackStart(t, sess.OutboundMessages())

		// Disconnect before playback.ack(completed) (client buffered through seq 9).
		clk.Advance(100 * time.Millisecond)
		sess.Disconnect()
		framesAtDisconnect := len(sess.OutboundFrames())

		// While disconnected, stale audio is suppressed and stale-epoch ack is rejected.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch1,
			PlaybackID: pb1.PlaybackID, Generation: pb1.Generation, Seq: 19, Status: PlaybackAckCompleted,
		}); err == nil {
			t.Fatalf("expected ack while disconnected to be rejected")
		}
		if len(sess.OutboundFrames()) != framesAtDisconnect {
			t.Fatalf("stale audio emitted while disconnected")
		}

		// Reconnect with cursor showing client buffered through seq 9.
		clk.Advance(150 * time.Millisecond)
		ready2, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindCLI, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
			Cursor: &PlaybackCursor{
				PlaybackID:   pb1.PlaybackID,
				Generation:   pb1.Generation,
				LastAckedSeq: 7,
				CommittedSeq: 8,
				BufferedSeq:  9,
			},
		})
		if err != nil {
			t.Fatalf("reconnect HandleHello: %v", err)
		}
		if ready2.Epoch <= epoch1 || ready2.ResumeFromSeq != 10 || ready2.PendingCount != 1 {
			t.Fatalf("unexpected reconnect ready: %+v", ready2)
		}

		// Stale-epoch ack (epoch1) after reconnect MUST be rejected and cannot consume msg_dc_1.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch1,
			PlaybackID: pb1.PlaybackID, Generation: pb1.Generation, Seq: 19, Status: PlaybackAckCompleted,
		}); err == nil {
			t.Fatalf("expected stale-epoch ack after reconnect to be rejected")
		}
		rec, _ := sess.Reply("msg_dc_1")
		if rec.Completed {
			t.Fatalf("stale-epoch ack must NOT consume msg_dc_1")
		}

		// Resumed playback starts cleanly at seq 10 under new epoch2 and new generation.
		pbResumed := lastPlaybackStart(t, sess.OutboundMessages())
		if pbResumed.Epoch != ready2.Epoch || pbResumed.Generation <= pb1.Generation || pbResumed.StartSeq != 10 {
			t.Fatalf("unexpected resumed playback.start: %+v", pbResumed)
		}
		resumedFrames := framesForStream(sess.OutboundFrames(), pbResumed.StreamID)
		if len(resumedFrames) != 10 || resumedFrames[0].Sequence != 10 || resumedFrames[len(resumedFrames)-1].Sequence != 19 {
			t.Fatalf("resumed frames should cover seq 10..19 (10 frames), got count=%d", len(resumedFrames))
		}

		// Current-epoch, current-generation completion ack completes the recovered item.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready2.Epoch,
			PlaybackID: pbResumed.PlaybackID, Generation: pbResumed.Generation, Seq: 19, Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete recovered playback: %v", err)
		}
		rec, _ = sess.Reply("msg_dc_1")
		if !rec.Completed {
			t.Fatalf("expected msg_dc_1 completed after valid current-epoch ack")
		}
		assertTimelineSequence(t, sess.Timeline(), "msg_dc_1", []TimelineEventKind{
			TimelineArrival,
			TimelineFirstPlayableAudio,
			TimelineStop,
			TimelineFirstPlayableAudio,
			TimelineCompletion,
		})
	})

	t.Run("5b_card_preserved_if_speech_fails", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		sess, prov, _, _ := newConnectedSimSession(t, clk)

		prov.FailSpeechFor("msg_tts_fail", errors.New("simulated tts synthesizer outage"))

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_tts_fail",
			Sender:    "build-red",
			Project:   "red",
			Summary:   "Canary rollback finished cleanly.",
			Link:      "/projects/red/dm/build-red#msg_tts_fail",
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}

		rec, ok := sess.Reply("msg_tts_fail")
		if !ok {
			t.Fatalf("reply record missing")
		}
		if !rec.CardPreserved || rec.PlaybackState != CardPlaybackSpeechFailed {
			t.Fatalf("expected preserved card in speech_failed state, got %+v", rec)
		}
		if !hasReplyCard(sess.OutboundMessages(), "msg_tts_fail", CardPlaybackSpeechFailed) {
			t.Fatalf("expected reply.card(speech_failed) emitted so UI preserves card")
		}
		var sawSpeechErr bool
		for _, m := range sess.OutboundMessages() {
			if em, ok := m.(SessionErrorMessage); ok && em.Code == ErrCodeSpeechFailed && em.Recoverable {
				sawSpeechErr = true
			}
		}
		if !sawSpeechErr {
			t.Fatalf("expected recoverable session.error(speech_failed)")
		}
	})
}

func hasReplyCard(msgs []Message, msgID string, state CardPlaybackState) bool {
	for _, m := range msgs {
		if rc, ok := m.(ReplyCardMessage); ok && rc.MessageID == msgID && rc.PlaybackState == state {
			return true
		}
	}
	return false
}

func assertTimelineSequence(t *testing.T, timeline []TimelineEvent, msgID string, want []TimelineEventKind) {
	t.Helper()
	var got []TimelineEventKind
	for _, ev := range timeline {
		if ev.MessageID == msgID {
			got = append(got, ev.Kind)
		}
	}
	wi := 0
	for _, g := range got {
		if wi < len(want) && g == want[wi] {
			wi++
		}
	}
	if wi != len(want) {
		t.Fatalf("timeline for %s = %v, did not contain ordered subsequence %v", msgID, got, want)
	}
}
