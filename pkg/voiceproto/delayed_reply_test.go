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

		// Transport reconnect preserves prior away presence: session.hello alone
		// restores pending count and cards without emitting audio until explicit return.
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
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("expected zero audio on reconnect while still away, got %d new frames", len(sess.OutboundFrames())-framesBefore)
		}

		// Explicit return (activity.update active): 1 cue, new request first, then catch-up offer.
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceActive,
		}); err != nil {
			t.Fatalf("HandleActivityUpdate(active): %v", err)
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

func TestOfferCompletionAndReconnectPreserveUnheardReplies(t *testing.T) {
	ctx := context.Background()

	t.Run("catchup_offer_completion_leaves_pending_replies_unheard", func(t *testing.T) {
		clk := newFakeClock()
		sess, prov, _, epoch := newConnectedSimSession(t, clk)
		prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})

		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("set away: %v", err)
		}
		for _, id := range []string{"msg_cu_1", "msg_cu_2"} {
			if err := sess.DeliverDelayedReply(ctx, IncomingReply{
				MessageID: id, Sender: "build-red", Project: "red", Summary: "Pending update " + id, FrameCount: 6,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply(%s): %v", id, err)
			}
		}

		// Return active, complete a new user turn -> catchup_offer starts.
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
		}); err != nil {
			t.Fatalf("return active: %v", err)
		}
		runCommittedTurn(t, sess, epoch, "utt_cu", 1, "req_cu", "Ask red build for status")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: receiptPB.PlaybackID, Generation: receiptPB.Generation,
			Seq: int64(receiptPB.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete receipt: %v", err)
		}

		offerPB := lastPlaybackStart(t, sess.OutboundMessages())
		if offerPB.Kind != PlaybackKindCatchupOffer {
			t.Fatalf("expected catchup_offer, got %+v", offerPB)
		}
		framesBeforeOfferAck := len(sess.OutboundFrames())

		// Ack the catch-up offer itself as completed: unheard replies must remain pending and not auto-play.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: offerPB.PlaybackID, Generation: offerPB.Generation,
			Seq: int64(offerPB.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete catchup_offer: %v", err)
		}

		for _, id := range []string{"msg_cu_1", "msg_cu_2"} {
			rec, ok := sess.Reply(id)
			if !ok || rec.Completed || rec.PlaybackState == CardPlaybackCompleted {
				t.Fatalf("reply %s must remain unheard after catchup_offer completion: %+v", id, rec)
			}
		}
		if pending := sess.PendingReplyIDs(); len(pending) != 2 {
			t.Fatalf("pending = %v, want 2 unheard replies", pending)
		}
		if len(sess.OutboundFrames()) != framesBeforeOfferAck {
			t.Fatalf("completing catchup_offer must not auto-play queued replies")
		}
	})

	t.Run("remainder_offer_completion_leaves_interrupted_reply_incomplete", func(t *testing.T) {
		clk := newFakeClock()
		sess, _, _, epoch := newConnectedSimSession(t, clk)

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_rem_1", Sender: "build-red", Project: "red", Summary: "First reply.", FrameCount: 8,
		}); err != nil {
			t.Fatalf("deliver r1: %v", err)
		}
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_rem_2", Sender: "build-blue", Project: "blue", Summary: "Second reply.", FrameCount: 6,
		}); err != nil {
			t.Fatalf("deliver r2: %v", err)
		}
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
			MessageID: "msg_rem_2", Action: CardActionSelected,
		}); err != nil {
			t.Fatalf("select r2: %v", err)
		}
		pb2 := lastPlaybackStart(t, sess.OutboundMessages())
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: pb2.PlaybackID, Generation: pb2.Generation,
			Seq: int64(pb2.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete r2: %v", err)
		}

		remOfferPB := lastPlaybackStart(t, sess.OutboundMessages())
		if remOfferPB.Kind != PlaybackKindRemainderOffer {
			t.Fatalf("expected remainder_offer, got %+v", remOfferPB)
		}
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: remOfferPB.PlaybackID, Generation: remOfferPB.Generation,
			Seq: int64(remOfferPB.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete remainder_offer: %v", err)
		}

		rec1, ok := sess.Reply("msg_rem_1")
		if !ok || rec1.Completed || rec1.PlaybackState == CardPlaybackCompleted {
			t.Fatalf("interrupted reply msg_rem_1 must remain incomplete after remainder_offer completion: %+v", rec1)
		}
	})

	t.Run("reconnect_during_catchup_offer_preserves_pending_replies", func(t *testing.T) {
		clk := newFakeClock()
		sess, prov, _, epoch := newConnectedSimSession(t, clk)
		prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})

		_ = sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
		})
		_ = sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "msg_off_rc", Sender: "build-red", Project: "red", Summary: "Build failed", FrameCount: 8,
		})
		sess.Disconnect()
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		})
		if err != nil {
			t.Fatalf("reconnect hello: %v", err)
		}
		runCommittedTurn(t, sess, ready.Epoch, "utt_off", 1, "req_off", "Ask red build for commit")
		receiptPB := lastPlaybackStart(t, sess.OutboundMessages())
		_ = sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
			PlaybackID: receiptPB.PlaybackID, Generation: receiptPB.Generation,
			Seq: int64(receiptPB.TotalFrames - 1), Status: PlaybackAckCompleted,
		})
		offerPB := lastPlaybackStart(t, sess.OutboundMessages())
		if offerPB.Kind != PlaybackKindCatchupOffer {
			t.Fatalf("expected catchup_offer, got %+v", offerPB)
		}

		// Disconnect and reconnect with cursor at end of the offer stream.
		sess.Disconnect()
		if _, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
			Cursor: &PlaybackCursor{
				PlaybackID:   offerPB.PlaybackID,
				Generation:   offerPB.Generation,
				LastAckedSeq: 0,
				CommittedSeq: 1,
				BufferedSeq:  int64(offerPB.TotalFrames - 1),
			},
		}); err != nil {
			t.Fatalf("reconnect during offer: %v", err)
		}
		rec, ok := sess.Reply("msg_off_rc")
		if !ok || rec.Completed {
			t.Fatalf("unheard reply msg_off_rc must stay recoverable after offer reconnect: %+v", rec)
		}
	})
}

func TestReconnectCursorValidationAndDuplicateDeliveryIdempotency(t *testing.T) {
	ctx := context.Background()

	t.Run("buffered_final_frame_without_ack_remains_recoverable", func(t *testing.T) {
		sess, _, _, _ := newConnectedSimSession(t, newFakeClock())
		_ = sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_buf", Sender: "build-red", Project: "red", Summary: "Done", FrameCount: 8,
		})
		pb := lastPlaybackStart(t, sess.OutboundMessages())
		sess.Disconnect()
		_, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
			Cursor: &PlaybackCursor{
				PlaybackID: pb.PlaybackID, Generation: pb.Generation,
				LastAckedSeq: 0, CommittedSeq: 1, BufferedSeq: 7,
			},
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		if rec, ok := sess.Reply("m_buf"); !ok || rec.Completed {
			t.Fatalf("buffering final frame without completion ack must not consume reply: %+v", rec)
		}
	})

	t.Run("missing_cursor_retains_reply_without_auto_replay", func(t *testing.T) {
		sess, _, _, _ := newConnectedSimSession(t, newFakeClock())
		_ = sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_nocurs", Sender: "build-red", Project: "red", Summary: "Done", FrameCount: 8,
		})
		sess.Disconnect()
		before := len(sess.OutboundMessages())
		if _, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		}); err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		for _, m := range sess.OutboundMessages()[before:] {
			if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
				t.Fatalf("missing cursor must not auto-replay reply audio")
			}
		}
		if rec, ok := sess.Reply("m_nocurs"); !ok || rec.Completed {
			t.Fatalf("reply must stay recoverable when cursor is absent: %+v", rec)
		}
	})

	t.Run("stale_cursor_generation_and_unrelated_completed_ids_cannot_consume_replies", func(t *testing.T) {
		sess, _, _, _ := newConnectedSimSession(t, newFakeClock())
		_ = sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_gen1", Sender: "build-red", Project: "red", Summary: "First", FrameCount: 8,
		})
		_ = sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_gen2", Sender: "build-blue", Project: "blue", Summary: "Second", FrameCount: 8,
		})
		pb := lastPlaybackStart(t, sess.OutboundMessages())
		sess.Disconnect()
		_, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
			Cursor: &PlaybackCursor{
				PlaybackID: pb.PlaybackID, Generation: pb.Generation + 10,
				LastAckedSeq: 0, CommittedSeq: 1, BufferedSeq: 2,
				CompletedIDs: []string{"m_gen2"},
			},
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		for _, id := range []string{"m_gen1", "m_gen2"} {
			if rec, ok := sess.Reply(id); !ok || rec.Completed {
				t.Fatalf("reply %s must not be consumed by stale generation or unrelated completed_ids: %+v", id, rec)
			}
		}
	})

	t.Run("duplicate_message_id_redelivery_is_idempotent", func(t *testing.T) {
		sess, _, _, epoch := newConnectedSimSession(t, newFakeClock())
		r := IncomingReply{MessageID: "m_dup", Sender: "build-red", Project: "red", Summary: "Done", FrameCount: 8}
		if err := sess.DeliverDelayedReply(ctx, r); err != nil {
			t.Fatalf("first deliver: %v", err)
		}
		pb := lastPlaybackStart(t, sess.OutboundMessages())
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 7, Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete: %v", err)
		}
		framesBefore := len(sess.OutboundFrames())
		if err := sess.DeliverDelayedReply(ctx, r); err != nil {
			t.Fatalf("duplicate deliver: %v", err)
		}
		if rec, ok := sess.Reply("m_dup"); !ok || !rec.Completed || len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("duplicate delivery must preserve completed state and emit 0 frames: rec=%+v extraFrames=%d", rec, len(sess.OutboundFrames())-framesBefore)
		}
	})

	t.Run("away_during_active_reply_stops_stream_and_blocks_late_progress_ack", func(t *testing.T) {
		sess, _, _, epoch := newConnectedSimSession(t, newFakeClock())
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_away_mid", Sender: "build-red", Project: "red", Summary: "Long reply", FrameCount: 30,
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		pb := lastPlaybackStart(t, sess.OutboundMessages())
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("activity away: %v", err)
		}
		framesBefore := len(sess.OutboundFrames())
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 11, Status: PlaybackAckProgress,
		}); err == nil {
			t.Fatalf("expected late progress ack after away to be rejected")
		}
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("late progress ack after away emitted %d extra frames", len(sess.OutboundFrames())-framesBefore)
		}
		if rec, ok := sess.Reply("m_away_mid"); !ok || rec.Completed {
			t.Fatalf("reply must remain recoverable after away: %+v", rec)
		}
	})

	t.Run("progress_ack_at_eof_without_explicit_completion_keeps_reply_pending_on_reconnect", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			completedIDs []string
			wantComplete bool
		}{
			{name: "no_completed_ids", completedIDs: nil, wantComplete: false},
			{name: "unrelated_completed_id", completedIDs: []string{"other_reply"}, wantComplete: false},
			{name: "matching_completed_id", completedIDs: []string{"m_eof"}, wantComplete: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sess, _, _, epoch := newConnectedSimSession(t, newFakeClock())
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "m_eof", Sender: "build-red", Project: "red", Summary: "Done", FrameCount: 8,
				}); err != nil {
					t.Fatalf("deliver: %v", err)
				}
				pb := lastPlaybackStart(t, sess.OutboundMessages())
				end := int64(pb.TotalFrames - 1)
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
					PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: end, Status: PlaybackAckProgress,
				}); err != nil {
					t.Fatalf("progress at eof: %v", err)
				}
				sess.Disconnect()
				ready, err := sess.HandleHello(ctx, SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
					ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
					Cursor: &PlaybackCursor{
						PlaybackID:   pb.PlaybackID,
						Generation:   pb.Generation,
						LastAckedSeq: end,
						CommittedSeq: end,
						BufferedSeq:  end,
						CompletedIDs: tc.completedIDs,
					},
				})
				if err != nil {
					t.Fatalf("HandleHello: %v", err)
				}
				rec, ok := sess.Reply("m_eof")
				if !ok {
					t.Fatalf("reply missing")
				}
				if rec.Completed != tc.wantComplete {
					t.Fatalf("Completed = %v, want %v (pending=%d)", rec.Completed, tc.wantComplete, ready.PendingCount)
				}
			})
		}
	})

	t.Run("offered_items_stay_held_across_unrelated_turns_and_fresh_arrivals_until_selected", func(t *testing.T) {
		for _, mode := range []string{"unrelated_turn", "new_arrival", "explicit_select"} {
			t.Run(mode, func(t *testing.T) {
				sess, prov, _, epoch := newConnectedSimSession(t, newFakeClock())
				prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})
				_ = sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
				})
				_ = sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "m_old", Sender: "build-red", Project: "red", Summary: "Old update", FrameCount: 8,
				})
				_ = sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
				})
				runCommittedTurn(t, sess, epoch, "u1", 1, "r1", "Ask red build for status")
				pbReceipt := lastPlaybackStart(t, sess.OutboundMessages())
				_ = sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
					PlaybackID: pbReceipt.PlaybackID, Generation: pbReceipt.Generation,
					Seq: int64(pbReceipt.TotalFrames - 1), Status: PlaybackAckCompleted,
				})
				pbOffer := lastPlaybackStart(t, sess.OutboundMessages())
				if pbOffer.Kind != PlaybackKindCatchupOffer {
					t.Fatalf("expected catchup_offer, got %+v", pbOffer)
				}
				_ = sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
					PlaybackID: pbOffer.PlaybackID, Generation: pbOffer.Generation,
					Seq: int64(pbOffer.TotalFrames - 1), Status: PlaybackAckCompleted,
				})

				before := len(sess.OutboundMessages())
				switch mode {
				case "explicit_select":
					if err := sess.HandleCardAction(ctx, CardActionMessage{
						V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
						MessageID: "m_old", Action: CardActionSelected,
					}); err != nil {
						t.Fatalf("select m_old: %v", err)
					}
					pbOld := lastPlaybackStart(t, sess.OutboundMessages())
					if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
						V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
						PlaybackID: pbOld.PlaybackID, Generation: pbOld.Generation,
						Seq: int64(pbOld.TotalFrames - 1), Status: PlaybackAckCompleted,
					}); err != nil {
						t.Fatalf("complete m_old: %v", err)
					}
					if rec, _ := sess.Reply("m_old"); !rec.Completed {
						t.Fatalf("explicit selection must play and complete m_old")
					}
					return

				case "unrelated_turn":
					runCommittedTurn(t, sess, epoch, "u2", 2, "r2", "Ask red build for commit")
					pb2 := lastPlaybackStart(t, sess.OutboundMessages())
					_ = sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
						V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
						PlaybackID: pb2.PlaybackID, Generation: pb2.Generation,
						Seq: int64(pb2.TotalFrames - 1), Status: PlaybackAckCompleted,
					})

				case "new_arrival":
					_ = sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "m_fresh", Sender: "build-blue", Project: "blue", Summary: "Fresh update", FrameCount: 8,
					})
					pbFresh := lastPlaybackStart(t, sess.OutboundMessages())
					if len(pbFresh.MessageIDs) != 1 || pbFresh.MessageIDs[0] != "m_fresh" {
						t.Fatalf("expected fresh arrival to play, got %+v", pbFresh)
					}
					_ = sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
						V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
						PlaybackID: pbFresh.PlaybackID, Generation: pbFresh.Generation,
						Seq: int64(pbFresh.TotalFrames - 1), Status: PlaybackAckCompleted,
					})
				}

				for _, msg := range sess.OutboundMessages()[before:] {
					if pb, ok := msg.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply && len(pb.MessageIDs) > 0 && pb.MessageIDs[0] == "m_old" {
						t.Fatalf("offered item m_old auto-played without explicit selection during %s", mode)
					}
				}
			})
		}
	})

	t.Run("cards_emitted_for_away_and_disconnected_replies_on_return", func(t *testing.T) {
		// Away path: silent card emitted while away, zero audio, card re-emitted on return.
		sess, _, _, epoch := newConnectedSimSession(t, newFakeClock())
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("away: %v", err)
		}
		framesBefore := len(sess.OutboundFrames())
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_away_card", Sender: "build-red", Project: "red", Summary: "Away summary", Link: "/red#m_away_card", FrameCount: 6,
		}); err != nil {
			t.Fatalf("deliver away: %v", err)
		}
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("expected zero audio while away")
		}
		if !hasReplyCard(sess.OutboundMessages(), "m_away_card", CardPlaybackPending) {
			t.Fatalf("expected silent reply.card while connected and away")
		}
		msgsBeforeReturn := len(sess.OutboundMessages())
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
		}); err != nil {
			t.Fatalf("return active: %v", err)
		}
		if !hasReplyCard(sess.OutboundMessages()[msgsBeforeReturn:], "m_away_card", CardPlaybackPending) {
			t.Fatalf("expected pending reply.card re-emitted on away->active return")
		}

		// Disconnect path: zero cards/audio while disconnected, card emitted on HandleHello without auto-playing.
		sess.Disconnect()
		framesBeforeDC := len(sess.OutboundFrames())
		msgsBeforeDC := len(sess.OutboundMessages())
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_dc_card", Sender: "build-blue", Project: "blue", Summary: "Disconnected summary", Link: "/blue#m_dc_card", FrameCount: 6,
		}); err != nil {
			t.Fatalf("deliver disconnected: %v", err)
		}
		if len(sess.OutboundFrames()) != framesBeforeDC || len(sess.OutboundMessages()) != msgsBeforeDC {
			t.Fatalf("expected zero wire output while disconnected")
		}
		if _, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		}); err != nil {
			t.Fatalf("reconnect hello: %v", err)
		}
		if !hasReplyCard(sess.OutboundMessages()[msgsBeforeDC:], "m_dc_card", CardPlaybackPending) {
			t.Fatalf("expected reply.card for m_dc_card on reconnect")
		}
		for _, m := range sess.OutboundMessages()[msgsBeforeDC:] {
			if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
				t.Fatalf("reconnect without cursor must not auto-play reply audio")
			}
		}
	})

	t.Run("away_offline_and_pre_away_queued_backlog_held_before_catchup_offer", func(t *testing.T) {
		for _, mode := range []string{"clarification", "fresh_reply", "disconnected_then_fresh", "pre_away_queued", "explicit_select"} {
			t.Run(mode, func(t *testing.T) {
				sess, prov, _, epoch := newConnectedSimSession(t, newFakeClock())
				prov.RegisterUtteranceRoute("which build", ProviderToolCall{TargetHint: "build"})

				switch mode {
				case "disconnected_then_fresh":
					sess.Disconnect()
					_ = sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "m_backlog", Sender: "build-red", Project: "red", Summary: "Old", FrameCount: 8,
					})
					ready, err := sess.HandleHello(ctx, SessionHelloMessage{
						V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
						ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
					})
					if err != nil {
						t.Fatalf("hello: %v", err)
					}
					epoch = ready.Epoch
				case "pre_away_queued":
					// Deliver r1 (plays) and m_backlog (queued), then go away and return active.
					_ = sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "m_active", Sender: "build-blue", Project: "blue", Summary: "Active", FrameCount: 20,
					})
					_ = sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "m_backlog", Sender: "build-red", Project: "red", Summary: "Queued before away", FrameCount: 8,
					})
					_ = sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
						V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
					})
					_ = sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
						V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
					})
				default:
					_ = sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
						V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
					})
					_ = sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "m_backlog", Sender: "build-red", Project: "red", Summary: "Old", FrameCount: 8,
					})
					_ = sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
						V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
					})
				}

				before := len(sess.OutboundMessages())
				switch mode {
				case "clarification":
					runCommittedTurn(t, sess, epoch, "u_clar", 1, "r_clar", "Ask which build agent failed")
				case "explicit_select":
					if err := sess.HandleCardAction(ctx, CardActionMessage{
						V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch,
						MessageID: "m_backlog", Action: CardActionSelected,
					}); err != nil {
						t.Fatalf("select m_backlog: %v", err)
					}
				default:
					_ = sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "m_fresh_after_return", Sender: "build-blue", Project: "blue", Summary: "Fresh", FrameCount: 8,
					})
				}

				pb := lastPlaybackStart(t, sess.OutboundMessages())
				if pb.Kind == PlaybackKindReply || pb.Kind == PlaybackKindClarification {
					if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
						V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
						PlaybackID: pb.PlaybackID, Generation: pb.Generation,
						Seq: int64(pb.TotalFrames - 1), Status: PlaybackAckCompleted,
					}); err != nil {
						t.Fatalf("ack completed: %v", err)
					}
				}

				playedBacklog := false
				for _, m := range sess.OutboundMessages()[before:] {
					if start, ok := m.(PlaybackStartMessage); ok && start.Kind == PlaybackKindReply && len(start.MessageIDs) > 0 && start.MessageIDs[0] == "m_backlog" {
						playedBacklog = true
					}
				}
				if playedBacklog != (mode == "explicit_select") {
					t.Fatalf("m_backlog played=%v, want %v", playedBacklog, mode == "explicit_select")
				}
			})
		}
	})

	t.Run("cancel_and_interrupted_ack_leave_reply_pending_and_never_auto_replay", func(t *testing.T) {
		for _, mode := range []string{"session_cancel", "ack_interrupted"} {
			t.Run(mode, func(t *testing.T) {
				sess, _, _, epoch := newConnectedSimSession(t, newFakeClock())
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "m_stop", Sender: "build-red", Project: "red", Summary: "Long output", FrameCount: 20,
				}); err != nil {
					t.Fatalf("deliver m_stop: %v", err)
				}
				pb1 := lastPlaybackStart(t, sess.OutboundMessages())
				msgsBeforeStop := len(sess.OutboundMessages())

				switch mode {
				case "session_cancel":
					if err := sess.HandleSessionCancel(SessionCancelMessage{
						V: ProtocolVersion, Type: TypeSessionCancel, Epoch: epoch,
						Generation: pb1.Generation, PlaybackID: pb1.PlaybackID, Reason: "user_stop",
					}); err != nil {
						t.Fatalf("HandleSessionCancel: %v", err)
					}
				case "ack_interrupted":
					if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
						V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
						PlaybackID: pb1.PlaybackID, Generation: pb1.Generation, Seq: 4, Status: PlaybackAckInterrupted,
					}); err != nil {
						t.Fatalf("HandlePlaybackAck(interrupted): %v", err)
					}
				}

				rec, ok := sess.Reply("m_stop")
				if !ok || rec.PlaybackState != CardPlaybackPending || !rec.HasRemainder || !rec.AwaitExplicitSelection {
					t.Fatalf("after %s, m_stop must be pending with HasRemainder and AwaitExplicitSelection: %+v", mode, rec)
				}
				if !hasReplyCard(sess.OutboundMessages()[msgsBeforeStop:], "m_stop", CardPlaybackPending) {
					t.Fatalf("after %s, expected updated reply.card(pending)", mode)
				}

				// Deliver and complete a second reply: m_stop MUST NOT auto-replay when queue drains.
				msgsBeforeSecond := len(sess.OutboundMessages())
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "m_second", Sender: "build-blue", Project: "blue", Summary: "Fresh", FrameCount: 6,
				}); err != nil {
					t.Fatalf("deliver m_second: %v", err)
				}
				pb2 := lastPlaybackStart(t, sess.OutboundMessages())
				if len(pb2.MessageIDs) != 1 || pb2.MessageIDs[0] != "m_second" {
					t.Fatalf("expected m_second to play, got %+v", pb2)
				}
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
					PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: 5, Status: PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("complete m_second: %v", err)
				}
				for _, m := range sess.OutboundMessages()[msgsBeforeSecond:] {
					if start, ok := m.(PlaybackStartMessage); ok && start.Kind == PlaybackKindReply && len(start.MessageIDs) > 0 && start.MessageIDs[0] == "m_stop" {
						t.Fatalf("m_stop must not auto-replay after %s", mode)
					}
				}
			})
		}
	})

	t.Run("duplicate_hello_without_disconnect_recovers_without_wedging_queue", func(t *testing.T) {
		sess, _, _, _ := newConnectedSimSession(t, newFakeClock())
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_takeover", Sender: "build-red", Project: "red", Summary: "In-flight", FrameCount: 20,
		}); err != nil {
			t.Fatalf("deliver m_takeover: %v", err)
		}

		// Second session.hello arrives without prior Disconnect.
		msgsBefore := len(sess.OutboundMessages())
		ready2, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
			ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
		})
		if err != nil {
			t.Fatalf("takeover HandleHello: %v", err)
		}
		if ready2.Epoch != 2 || ready2.PendingCount != 1 {
			t.Fatalf("unexpected takeover ready: %+v", ready2)
		}
		rec, _ := sess.Reply("m_takeover")
		if rec.PlaybackState != CardPlaybackPending || !rec.AwaitExplicitSelection {
			t.Fatalf("m_takeover should transition to pending/recoverable on takeover: %+v", rec)
		}
		if !hasReplyCard(sess.OutboundMessages()[msgsBefore:], "m_takeover", CardPlaybackPending) {
			t.Fatalf("expected pending reply.card on takeover hello")
		}

		// Queue must not be wedged: a new arrival plays immediately under epoch 2.
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_after_takeover", Sender: "build-blue", Project: "blue", Summary: "Next", FrameCount: 6,
		}); err != nil {
			t.Fatalf("deliver m_after_takeover: %v", err)
		}
		pb := lastPlaybackStart(t, sess.OutboundMessages())
		if pb.Epoch != ready2.Epoch || len(pb.MessageIDs) != 1 || pb.MessageIDs[0] != "m_after_takeover" {
			t.Fatalf("expected m_after_takeover to play immediately under epoch 2, got %+v", pb)
		}
	})

	t.Run("away_background_active_and_repeated_activity_without_duplicate_cue", func(t *testing.T) {
		sess, prov, _, epoch := newConnectedSimSession(t, newFakeClock())
		prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})

		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("away: %v", err)
		}
		framesBefore := len(sess.OutboundFrames())
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_bg", Sender: "build-red", Project: "red", Summary: "Background return item", FrameCount: 8,
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}

		// Background alone must NOT establish active presence or emit cue/audio.
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceBackground, ActiveView: "chat",
		}); err != nil {
			t.Fatalf("background: %v", err)
		}
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("background alone must not emit audio/cue")
		}

		// Transitioning to active restores card and emits exactly 1 cue without auto-playing m_bg.
		msgsBeforeActive := len(sess.OutboundMessages())
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive, ActiveView: "voice",
		}); err != nil {
			t.Fatalf("active: %v", err)
		}
		if !hasReplyCard(sess.OutboundMessages()[msgsBeforeActive:], "m_bg", CardPlaybackPending) {
			t.Fatalf("expected pending reply.card restored on background->active")
		}
		if got := countPlaybacksByKind(sess.OutboundMessages()[msgsBeforeActive:], PlaybackKindCue); got != 1 {
			t.Fatalf("expected 1 return cue, got %d", got)
		}
		if got := countPlaybacksByKind(sess.OutboundMessages()[msgsBeforeActive:], PlaybackKindReply); got != 0 {
			t.Fatalf("expected 0 auto-played replies on return, got %d", got)
		}

		// Repeated activity.update(active) must NOT emit a duplicate cue.
		msgsBeforeRepeat := len(sess.OutboundMessages())
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive, ActiveView: "voice",
		}); err != nil {
			t.Fatalf("repeat active: %v", err)
		}
		if got := countPlaybacksByKind(sess.OutboundMessages()[msgsBeforeRepeat:], PlaybackKindCue); got != 0 {
			t.Fatalf("repeated activity.update emitted %d duplicate cues", got)
		}

		// Next user request goes first, then catch-up is offered.
		runCommittedTurn(t, sess, epoch, "u_bg", 1, "r_bg", "Ask red build for logs")
		pbReceipt := lastPlaybackStart(t, sess.OutboundMessages())
		if pbReceipt.Kind != PlaybackKindReceipt {
			t.Fatalf("expected user receipt first, got %+v", pbReceipt)
		}
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
			PlaybackID: pbReceipt.PlaybackID, Generation: pbReceipt.Generation,
			Seq: int64(pbReceipt.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete receipt: %v", err)
		}
		if offerPB := lastPlaybackStart(t, sess.OutboundMessages()); offerPB.Kind != PlaybackKindCatchupOffer {
			t.Fatalf("expected catchup_offer after user request, got %+v", offerPB)
		}
	})

	t.Run("direct_speech_from_away_commit_and_discard", func(t *testing.T) {
		for _, disp := range []InputDisposition{InputDispositionCommit, InputDispositionDiscard} {
			t.Run(string(disp), func(t *testing.T) {
				sess, prov, _, epoch := newConnectedSimSession(t, newFakeClock())
				prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})

				_ = sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
				})
				_ = sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "m_direct", Sender: "build-red", Project: "red", Summary: "Waiting item", FrameCount: 8,
				})

				// Direct speech from away: NO audio/cue over active input!
				framesAtStart := len(sess.OutboundFrames())
				if err := sess.HandleInputStart(InputStartMessage{
					V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch,
					UtteranceID: "u_dir", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
				}, "r_dir", "Ask red build what failed"); err != nil {
					t.Fatalf("input start: %v", err)
				}
				if len(sess.OutboundFrames()) != framesAtStart {
					t.Fatalf("must not emit audio/cue over active input")
				}

				reason := InputEndRelease
				if disp == InputDispositionDiscard {
					reason = InputEndCancel
				}
				msgsBeforeEnd := len(sess.OutboundMessages())
				if err := sess.HandleInputEnd(ctx, InputEndMessage{
					V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch,
					UtteranceID: "u_dir", StreamID: 1, Disposition: disp, Reason: reason,
				}); err != nil {
					t.Fatalf("input end: %v", err)
				}
				if !hasReplyCard(sess.OutboundMessages()[msgsBeforeEnd:], "m_direct", CardPlaybackPending) {
					t.Fatalf("expected pending reply.card restored after direct speech from away")
				}
				if got := countPlaybacksByKind(sess.OutboundMessages()[msgsBeforeEnd:], PlaybackKindCue); got != 1 {
					t.Fatalf("expected 1 return cue after input end, got %d", got)
				}
				if got := countPlaybacksByKind(sess.OutboundMessages()[msgsBeforeEnd:], PlaybackKindReply); got != 0 {
					t.Fatalf("held backlog must not auto-play after direct speech from away")
				}

				if disp == InputDispositionDiscard {
					if prov.ToolCallsCreated() != 0 {
						t.Fatalf("discard must make 0 provider calls, got %d", prov.ToolCallsCreated())
					}
					// Catch-up must still be available for the next committed request.
					runCommittedTurn(t, sess, epoch, "u_next", 2, "r_next", "Ask red build what failed")
				}

				pbReceipt := lastPlaybackStart(t, sess.OutboundMessages())
				if pbReceipt.Kind != PlaybackKindReceipt {
					t.Fatalf("expected user receipt prioritized first, got %+v", pbReceipt)
				}
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
					PlaybackID: pbReceipt.PlaybackID, Generation: pbReceipt.Generation,
					Seq: int64(pbReceipt.TotalFrames - 1), Status: PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("complete receipt: %v", err)
				}
				if offerPB := lastPlaybackStart(t, sess.OutboundMessages()); offerPB.Kind != PlaybackKindCatchupOffer {
					t.Fatalf("expected catchup_offer after user request completed, got %+v", offerPB)
				}
			})
		}
	})
}

func countPlaybacksByKind(msgs []Message, kind PlaybackKind) int {
	n := 0
	for _, m := range msgs {
		if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == kind {
			n++
		}
	}
	return n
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
