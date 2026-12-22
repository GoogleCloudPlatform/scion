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

// TestPresenceAndPlaybackTransitionMatrix verifies the presence-vs-view and
// single-playback-owner transition contract across all required sequences.
func TestPresenceAndPlaybackTransitionMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("active_background_fresh_reply_speaks_in_chat", func(t *testing.T) {
		sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
		for _, p := range []PresenceState{PresenceActive, PresenceBackground} {
			if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
				V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep,
				Presence: p, ActiveView: "chat",
			}); err != nil {
				t.Fatalf("activity %s: %v", p, err)
			}
		}
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "fresh_bg", Sender: "build-red", Project: "red", Summary: "Tests passed.", FrameCount: 8,
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		pb := lastPlaybackStart(t, sess.OutboundMessages())
		if pb.Kind != PlaybackKindReply || len(pb.MessageIDs) != 1 || pb.MessageIDs[0] != "fresh_bg" {
			t.Fatalf("expected attributed reply playback in Chat background, got %+v", pb)
		}
		if got := len(framesForStream(sess.OutboundFrames(), pb.StreamID)); got != 8 {
			t.Fatalf("stream frames = %d, want 8", got)
		}
	})

	t.Run("away_optional_held_background_new_reply_active_twice", func(t *testing.T) {
		for _, withPrior := range []bool{false, true} {
			name := "first_arrival"
			if withPrior {
				name = "additional_arrival"
			}
			t.Run(name, func(t *testing.T) {
				sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
				sendPresence := func(p PresenceState) {
					t.Helper()
					if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
						V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: p,
					}); err != nil {
						t.Fatalf("presence %s: %v", p, err)
					}
				}
				deliver := func(id string) {
					t.Helper()
					if err := sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: id, Sender: "build-red", Project: "red", Summary: "Update " + id, FrameCount: 8,
					}); err != nil {
						t.Fatalf("deliver %s: %v", id, err)
					}
				}

				sendPresence(PresenceAway)
				framesAtAway := len(sess.OutboundFrames())
				if withPrior {
					deliver("prior")
				}
				sendPresence(PresenceBackground)
				deliver("between")

				if got := len(sess.OutboundFrames()) - framesAtAway; got != 0 {
					t.Fatalf("emitted %d audio frames while still away", got)
				}

				mark := len(sess.OutboundMessages())
				sendPresence(PresenceActive)
				sendPresence(PresenceActive)

				if got := countPlaybacksByKind(sess.OutboundMessages()[mark:], PlaybackKindCue); got != 1 {
					t.Fatalf("return cues = %d, want 1", got)
				}
				if got := countPlaybacksByKind(sess.OutboundMessages()[mark:], PlaybackKindReply); got != 0 {
					t.Fatalf("auto-replayed replies = %d, want 0", got)
				}
				rec, ok := sess.Reply("between")
				if !ok || rec.Completed || !rec.AwaitExplicitSelection {
					t.Fatalf("expected held reply awaiting explicit selection, got %+v", rec)
				}
			})
		}
	})

	t.Run("away_hello_background_reply_stays_silent_until_confirmed_return", func(t *testing.T) {
		for _, withPending := range []bool{false, true} {
			name := "without_pending"
			if withPending {
				name = "with_pending"
			}
			t.Run(name, func(t *testing.T) {
				sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
				if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceAway,
				}); err != nil {
					t.Fatalf("away: %v", err)
				}
				framesAtAway := len(sess.OutboundFrames())
				if withPending {
					if err := sess.DeliverDelayedReply(ctx, IncomingReply{
						MessageID: "held_before_hello", Sender: "build-red", Project: "red", Summary: "Held", FrameCount: 8,
					}); err != nil {
						t.Fatalf("deliver prior: %v", err)
					}
				}

				sess.Disconnect()
				ready, err := sess.HandleHello(ctx, SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_test_01",
					ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), RequestedCreditWindow: 12,
				})
				if err != nil {
					t.Fatalf("hello: %v", err)
				}
				ep = ready.Epoch

				if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceBackground, ActiveView: "chat",
				}); err != nil {
					t.Fatalf("background: %v", err)
				}
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "after_hello_bg", Sender: "build-blue", Project: "blue", Summary: "Arrived while away", FrameCount: 8,
				}); err != nil {
					t.Fatalf("deliver after hello: %v", err)
				}

				if got := len(sess.OutboundFrames()) - framesAtAway; got != 0 {
					t.Fatalf("emitted %d audio frames before confirmed return", got)
				}

				mark := len(sess.OutboundMessages())
				if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceActive,
				}); err != nil {
					t.Fatalf("active: %v", err)
				}
				if got := countPlaybacksByKind(sess.OutboundMessages()[mark:], PlaybackKindCue); got != 1 {
					t.Fatalf("expected 1 return cue on confirmed active, got %d", got)
				}
				if got := countPlaybacksByKind(sess.OutboundMessages()[mark:], PlaybackKindReply); got != 0 {
					t.Fatalf("expected 0 auto-replayed replies, got %d", got)
				}
			})
		}
	})

	t.Run("long_reply_input_start_barge_in_all_dispositions", func(t *testing.T) {
		for _, mode := range []string{"accepted", "ambiguous", "direct", "discard", "cancel_first", "short_generated_then_input_start"} {
			t.Run(mode, func(t *testing.T) {
				sess, prov, _, ep := newConnectedSimSession(t, newFakeClock())
				prov.RegisterUtteranceRoute("accepted", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})
				prov.RegisterUtteranceRoute("ambiguous", ProviderToolCall{TargetHint: "build"})

				frameCount := 30
				wantInitialFrames := 12
				if mode == "short_generated_then_input_start" {
					frameCount = 8
					wantInitialFrames = 8
				}
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "old", Sender: "build-red", Project: "red", Summary: "Long report", FrameCount: frameCount,
				}); err != nil {
					t.Fatalf("deliver old: %v", err)
				}
				old := lastPlaybackStart(t, sess.OutboundMessages())
				before := len(framesForStream(sess.OutboundFrames(), old.StreamID))
				if before != wantInitialFrames {
					t.Fatalf("initial stream frames = %d, want %d", before, wantInitialFrames)
				}

				countCancelled := func() int {
					n := 0
					for _, m := range sess.OutboundMessages() {
						if end, ok := m.(PlaybackEndMessage); ok && end.PlaybackID == old.PlaybackID && end.Generation == old.Generation && end.Reason == PlaybackEndCancelled {
							n++
						}
					}
					return n
				}

				if mode == "cancel_first" {
					if err := sess.HandleSessionCancel(SessionCancelMessage{
						V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ep,
						PlaybackID: old.PlaybackID, Generation: old.Generation, Reason: "barge_in",
					}); err != nil {
						t.Fatalf("session.cancel: %v", err)
					}
				}

				if err := sess.HandleInputStart(InputStartMessage{
					V: ProtocolVersion, Type: TypeInputStart, Epoch: ep,
					UtteranceID: "u1", StreamID: 42, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
				}, "req_1", mode); err != nil {
					t.Fatalf("input.start: %v", err)
				}
				if got := countCancelled(); got != 1 {
					t.Fatalf("playback.end(cancelled) count at input.start = %d, want 1", got)
				}

				// Late progress and completion acks for old stream must be rejected.
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
					PlaybackID: old.PlaybackID, Generation: old.Generation, Seq: int64(wantInitialFrames - 1), Status: PlaybackAckProgress,
				}); err == nil {
					t.Fatalf("expected late progress ack for interrupted stream to be rejected")
				}
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
					PlaybackID: old.PlaybackID, Generation: old.Generation, Seq: int64(frameCount - 1), Status: PlaybackAckCompleted,
				}); err == nil {
					t.Fatalf("expected late completion ack for interrupted stream to be rejected")
				}
				if got := len(framesForStream(sess.OutboundFrames(), old.StreamID)) - before; got != 0 {
					t.Fatalf("emitted %d additional frames for interrupted stream", got)
				}

				disp, reason := InputDispositionCommit, InputEndRelease
				if mode == "discard" {
					disp, reason = InputDispositionDiscard, InputEndCancel
				}
				mark := len(sess.OutboundMessages())
				if err := sess.HandleInputEnd(ctx, InputEndMessage{
					V: ProtocolVersion, Type: TypeInputEnd, Epoch: ep,
					UtteranceID: "u1", StreamID: 42, Disposition: disp, Reason: reason,
				}); err != nil {
					t.Fatalf("input.end: %v", err)
				}

				if mode != "discard" {
					next := lastPlaybackStart(t, sess.OutboundMessages())
					if next.Generation <= old.Generation {
						t.Fatalf("successor generation %d must be > old generation %d", next.Generation, old.Generation)
					}
					if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
						V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
						PlaybackID: next.PlaybackID, Generation: next.Generation, Seq: int64(next.TotalFrames - 1), Status: PlaybackAckCompleted,
					}); err != nil {
						t.Fatalf("complete successor: %v", err)
					}
				}

				for _, m := range sess.OutboundMessages()[mark:] {
					if pb, ok := m.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply && len(pb.MessageIDs) > 0 && pb.MessageIDs[0] == "old" {
						t.Fatalf("interrupted reply auto-replayed")
					}
				}
				if got := countCancelled(); got != 1 {
					t.Fatalf("final cancellation count = %d, want 1", got)
				}
				rec, ok := sess.Reply("old")
				if !ok || rec.Completed || !rec.HasRemainder || !rec.AwaitExplicitSelection || rec.PlaybackState == CardPlaybackPlaying {
					t.Fatalf("interrupted reply missing recoverable held remainder: %+v", rec)
				}
			})
		}
	})

	t.Run("selected_card_switch_with_new_reply_arrival", func(t *testing.T) {
		sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
		for _, r := range []IncomingReply{
			{MessageID: "r1", Sender: "build-red", Project: "red", Summary: "First", FrameCount: 20},
			{MessageID: "r2", Sender: "build-blue", Project: "blue", Summary: "Second", FrameCount: 6},
		} {
			if err := sess.DeliverDelayedReply(ctx, r); err != nil {
				t.Fatalf("deliver %s: %v", r.MessageID, err)
			}
		}
		pb1 := lastPlaybackStart(t, sess.OutboundMessages())

		// Select r2: cancels r1 once, marks r1 interrupted with remainder & explicit selection.
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction, Epoch: ep, MessageID: "r2", Action: CardActionSelected,
		}); err != nil {
			t.Fatalf("select r2: %v", err)
		}
		pb2 := lastPlaybackStart(t, sess.OutboundMessages())
		if pb2.Generation <= pb1.Generation || len(pb2.MessageIDs) != 1 || pb2.MessageIDs[0] != "r2" {
			t.Fatalf("unexpected pb2: %+v", pb2)
		}

		// Stale completion for r1 rejected.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
			PlaybackID: pb1.PlaybackID, Generation: pb1.Generation, Seq: 11, Status: PlaybackAckProgress,
		}); err == nil {
			t.Fatalf("expected stale ack for r1 to be rejected")
		}

		// Fresh reply r3 arrives while r2 is playing -> queued without interrupting r2.
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "r3", Sender: "build-red", Project: "red", Summary: "Third", FrameCount: 6,
		}); err != nil {
			t.Fatalf("deliver r3: %v", err)
		}
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
			PlaybackID: pb2.PlaybackID, Generation: pb2.Generation, Seq: int64(pb2.TotalFrames - 1), Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("complete r2: %v", err)
		}

		// Remainder offer for r1 starts; r1 remains held and uncompleted.
		rem := lastPlaybackStart(t, sess.OutboundMessages())
		if rem.Kind != PlaybackKindRemainderOffer {
			t.Fatalf("expected remainder_offer after r2 completed, got %+v", rem)
		}
		rec1, _ := sess.Reply("r1")
		if rec1.Completed || !rec1.HasRemainder || !rec1.AwaitExplicitSelection {
			t.Fatalf("r1 should preserve remainder and require explicit selection: %+v", rec1)
		}
	})

	t.Run("away_or_active_capture_card_selection_stays_silent_and_recoverable", func(t *testing.T) {
		for _, mode := range []string{"away", "active_capture"} {
			t.Run(mode, func(t *testing.T) {
				sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
				if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
					V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceAway,
				}); err != nil {
					t.Fatalf("away: %v", err)
				}
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "m_sel", Sender: "build-red", Project: "red", Summary: "Selectable item", FrameCount: 6,
				}); err != nil {
					t.Fatalf("deliver: %v", err)
				}

				if mode == "active_capture" {
					if err := sess.HandleInputStart(InputStartMessage{
						V: ProtocolVersion, Type: TypeInputStart, Epoch: ep,
						UtteranceID: "u_cap", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
					}, "r_cap", "speaking"); err != nil {
						t.Fatalf("input.start: %v", err)
					}
				}

				framesBefore := len(sess.OutboundFrames())
				if err := sess.HandleCardAction(ctx, CardActionMessage{
					V: ProtocolVersion, Type: TypeCardAction, Epoch: ep, MessageID: "m_sel", Action: CardActionSelected,
				}); err == nil {
					t.Fatalf("expected card selection during %s to be rejected recoverably", mode)
				}
				if len(sess.OutboundFrames()) != framesBefore {
					t.Fatalf("emitted audio frames during %s card selection", mode)
				}
				rec, ok := sess.Reply("m_sel")
				if !ok || rec.Completed || rec.PlaybackState == CardPlaybackPlaying {
					t.Fatalf("card should remain intact and not playing: %+v", rec)
				}

				// Once safe (active & capture ended), explicit selection plays cleanly.
				if mode == "active_capture" {
					if err := sess.HandleInputEnd(ctx, InputEndMessage{
						V: ProtocolVersion, Type: TypeInputEnd, Epoch: ep,
						UtteranceID: "u_cap", StreamID: 1, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
					}); err != nil {
						t.Fatalf("input.end: %v", err)
					}
				} else {
					if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
						V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceActive,
					}); err != nil {
						t.Fatalf("active: %v", err)
					}
				}
				if err := sess.HandleCardAction(ctx, CardActionMessage{
					V: ProtocolVersion, Type: TypeCardAction, Epoch: ep, MessageID: "m_sel", Action: CardActionSelected,
				}); err != nil {
					t.Fatalf("select after safe: %v", err)
				}
				pb := lastPlaybackStart(t, sess.OutboundMessages())
				if pb.Kind != PlaybackKindReply || len(pb.MessageIDs) != 1 || pb.MessageIDs[0] != "m_sel" {
					t.Fatalf("expected m_sel to play after becoming safe, got %+v", pb)
				}
			})
		}
	})

	t.Run("active_cannot_clear_live_capture_and_away_beats_old_input_end", func(t *testing.T) {
		sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ep,
			UtteranceID: "u_live", StreamID: 7, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "r_live", "hello"); err != nil {
			t.Fatalf("input.start: %v", err)
		}

		// PresenceActive while capture is live must NOT clear activeInput or allow audio.
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceActive,
		}); err != nil {
			t.Fatalf("active during capture: %v", err)
		}
		framesBefore := len(sess.OutboundFrames())
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_during_cap", Sender: "build-red", Project: "red", Summary: "Wait", FrameCount: 6,
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("audio emitted while live capture still active after PresenceActive")
		}

		// Later PresenceAway takes priority over the old input ending.
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: PresenceAway,
		}); err != nil {
			t.Fatalf("away during capture: %v", err)
		}
		if err := sess.HandleInputEnd(ctx, InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ep,
			UtteranceID: "u_live", StreamID: 7, Disposition: InputDispositionDiscard, Reason: InputEndCancel,
		}); err != nil {
			t.Fatalf("input.end: %v", err)
		}
		if len(sess.OutboundFrames()) != framesBefore {
			t.Fatalf("input.end after away must remain silent")
		}
	})

	t.Run("session_cancel_validates_playback_id_identity", func(t *testing.T) {
		sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m_id", Sender: "build-red", Project: "red", Summary: "Identity check", FrameCount: 20,
		}); err != nil {
			t.Fatalf("deliver: %v", err)
		}
		pb := lastPlaybackStart(t, sess.OutboundMessages())
		if err := sess.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ep,
			Generation: pb.Generation, PlaybackID: "wrong_playback_id", Reason: "barge_in",
		}); err == nil {
			t.Fatalf("expected cancel with mismatched playback_id to be rejected")
		}
		// Original playback must still accept valid progress acks.
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
			PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 11, Status: PlaybackAckProgress,
		}); err != nil {
			t.Fatalf("expected original stream to remain live after rejected cancel: %v", err)
		}
	})

	t.Run("talking_across_credit_boundary_resumes_same_generation", func(t *testing.T) {
		for _, mode := range []string{"talking_ack_active", "talking_active_ack"} {
			t.Run(mode, func(t *testing.T) {
				sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
				activity := func(p PresenceState) {
					t.Helper()
					if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
						V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: p,
					}); err != nil {
						t.Fatalf("activity %s: %v", p, err)
					}
				}

				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "first", Sender: "build-red", Project: "red", Summary: "Build completed", FrameCount: 30,
				}); err != nil {
					t.Fatalf("deliver first: %v", err)
				}
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "second", Sender: "build-blue", Project: "blue", Summary: "Follow-up", FrameCount: 6,
				}); err != nil {
					t.Fatalf("deliver second: %v", err)
				}

				pb := lastPlaybackStart(t, sess.OutboundMessages())
				if pb.Kind != PlaybackKindReply || len(pb.MessageIDs) != 1 || pb.MessageIDs[0] != "first" {
					t.Fatalf("expected first reply playing, got %+v", pb)
				}
				if got := len(framesForStream(sess.OutboundFrames(), pb.StreamID)); got != 12 {
					t.Fatalf("initial stream frames = %d, want 12", got)
				}

				ackProgress := func(seq int64) {
					t.Helper()
					if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
						V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
						PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: seq, Status: PlaybackAckProgress,
					}); err != nil {
						t.Fatalf("progress ack seq=%d: %v", seq, err)
					}
				}

				// Bare PresenceTalking pauses credit emission without cancelling playback.
				activity(PresenceTalking)
				if mode == "talking_ack_active" {
					ackProgress(11)
				}
				if got := len(framesForStream(sess.OutboundFrames(), pb.StreamID)); got != 12 {
					t.Fatalf("frames emitted while talking: got %d, want 12", got)
				}

				activity(PresenceActive)
				if mode == "talking_active_ack" {
					ackProgress(11)
				}
				if got := len(framesForStream(sess.OutboundFrames(), pb.StreamID)); got != 24 {
					t.Fatalf("frames after active + seq 11 ack = %d, want 24", got)
				}

				// Stale generation ack remains rejected while stream is active.
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
					PlaybackID: pb.PlaybackID, Generation: pb.Generation + 1, Seq: 23, Status: PlaybackAckProgress,
				}); err == nil {
					t.Fatalf("expected stale-generation progress ack to be rejected")
				}

				// Pump remaining frames 24..29 under the same generation and stream.
				ackProgress(23)
				streamFrames := framesForStream(sess.OutboundFrames(), pb.StreamID)
				if len(streamFrames) != 30 {
					t.Fatalf("total stream frames = %d, want 30", len(streamFrames))
				}
				for i, f := range streamFrames {
					if f.Generation != pb.Generation {
						t.Fatalf("frame %d generation = %d, want %d", i, f.Generation, pb.Generation)
					}
					if f.Sequence != uint64(i) {
						t.Fatalf("frame %d sequence = %d, want %d", i, f.Sequence, i)
					}
				}

				// Complete first reply -> releases and plays the queued second reply.
				if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
					V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep,
					PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 29, Status: PlaybackAckCompleted,
				}); err != nil {
					t.Fatalf("complete first: %v", err)
				}
				rec1, _ := sess.Reply("first")
				if !rec1.Completed || rec1.PlaybackState != CardPlaybackCompleted {
					t.Fatalf("first reply should be completed: %+v", rec1)
				}
				pb2 := lastPlaybackStart(t, sess.OutboundMessages())
				if pb2.Kind != PlaybackKindReply || len(pb2.MessageIDs) != 1 || pb2.MessageIDs[0] != "second" {
					t.Fatalf("expected queued second reply to start after first completed, got %+v", pb2)
				}
			})
		}
	})

	t.Run("disconnect_reconnect_unreconciled_idle_or_close_transitions_unacked_reply_to_pending", func(t *testing.T) {
		for _, mode := range []string{"idle_timeout", "session_close"} {
			t.Run(mode, func(t *testing.T) {
				clk := newFakeClock()
				sess, _, _, _ := newConnectedSimSession(t, clk)
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "m_unacked", Sender: "build-red", Project: "red", Summary: "In flight", FrameCount: 20,
				}); err != nil {
					t.Fatalf("deliver: %v", err)
				}
				rec, _ := sess.Reply("m_unacked")
				if rec.PlaybackState != CardPlaybackPlaying {
					t.Fatalf("expected playing state before disconnect, got %s", rec.PlaybackState)
				}

				sess.Disconnect()
				sess.BeginTransportConnect()

				switch mode {
				case "idle_timeout":
					clk.Advance(31 * time.Second)
					if !sess.CheckIdleTimeout() {
						t.Fatalf("expected idle timeout on unreconciled transport")
					}
				case "session_close":
					if err := sess.HandleClose(SessionCloseMessage{
						V: ProtocolVersion, Type: TypeSessionClose, Code: CloseCodeClientExit,
					}); err != nil {
						t.Fatalf("HandleClose: %v", err)
					}
				}

				rec, ok := sess.Reply("m_unacked")
				if !ok || rec.Completed || rec.PlaybackState != CardPlaybackPending || !rec.AwaitExplicitSelection {
					t.Fatalf("after %s with unackedPlayback, reply must transition to pending/awaiting selection: %+v", mode, rec)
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
				if !hasReplyCard(sess.OutboundMessages()[msgsBefore:], "m_unacked", CardPlaybackPending) {
					t.Fatalf("expected pending reply.card on reconnect, not stuck playing")
				}
			})
		}
	})
}

type stubDispatcher struct {
	dispatchFn  func(ctx context.Context, req DispatchRequest) (DispatchReceipt, error)
	reconcileFn func(ctx context.Context, requestID string) (DispatchReceipt, error)
	calls       int
}

func (d *stubDispatcher) ResolveTarget(_ context.Context, _ ResolveTargetRequest) (ResolveTargetResult, error) {
	return ResolveTargetResult{Outcome: ResolveOutcomeDenied, Reason: "not implemented"}, nil
}

func (d *stubDispatcher) Dispatch(ctx context.Context, req DispatchRequest) (DispatchReceipt, error) {
	d.calls++
	return d.dispatchFn(ctx, req)
}

func (d *stubDispatcher) Reconcile(ctx context.Context, requestID string) (DispatchReceipt, error) {
	if d.reconcileFn != nil {
		return d.reconcileFn(ctx, requestID)
	}
	return DispatchReceipt{}, errors.New("not implemented")
}

type stubProvider struct {
	planFn    func(ctx context.Context, req UtteranceRequest) (ProviderPlan, error)
	receiptFn func(ctx context.Context, callID string, receipt ToolResultMessage) (SpokenResponse, error)
	synthFn   func(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, error)
}

func (p *stubProvider) PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error) {
	return p.planFn(ctx, req)
}

func (p *stubProvider) RespondToReceipt(ctx context.Context, callID string, receipt ToolResultMessage) (SpokenResponse, error) {
	return p.receiptFn(ctx, callID, receipt)
}

func (p *stubProvider) SynthesizeSpeech(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, error) {
	return p.synthFn(ctx, refID, text, format, frameCount)
}

// TestDispatchErrorEmitsStructuredUnknownOutcome verifies that dispatcher errors
// produce a structured ToolOutcomeUnknown envelope keyed by stable request_id
// without blind retries.
func TestDispatchErrorEmitsStructuredUnknownOutcome(t *testing.T) {
	ctx := context.Background()
	prov := NewSimProvider()
	prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})
	disp := &stubDispatcher{
		dispatchFn: func(_ context.Context, _ DispatchRequest) (DispatchReceipt, error) {
			return DispatchReceipt{}, errors.New("hub rpc timeout")
		},
	}
	sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_err_unk", Clock: newFakeClock().Now})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}

	runCommittedTurn(t, sess, ready.Epoch, "u_err", 1, "req_err_unk_1", "Ask red build for status")

	if disp.calls != 1 {
		t.Fatalf("dispatch calls = %d, want 1 (no blind retry)", disp.calls)
	}
	tr := findToolResult(t, sess.OutboundMessages(), "req_err_unk_1")
	if tr.Outcome != ToolOutcomeUnknown || tr.MessageID != "" || tr.Reason == "" || strings.Contains(tr.Reason, "hub rpc timeout") {
		t.Fatalf("unexpected tool.result on dispatch error: %+v", tr)
	}
	pb := lastPlaybackStart(t, sess.OutboundMessages())
	if pb.Kind != PlaybackKindReceipt {
		t.Fatalf("expected spoken unknown receipt playback, got %+v", pb)
	}
}

// TestInvalidDispatcherAndProviderOutputReturnsErrorsWithoutPanic verifies that
// malformed provider or dispatcher outputs return explicit errors and never panic.
func TestInvalidDispatcherAndProviderOutputReturnsErrorsWithoutPanic(t *testing.T) {
	ctx := context.Background()

	t.Run("invalid_dispatcher_receipt_returns_error", func(t *testing.T) {
		prov := NewSimProvider()
		prov.RegisterUtteranceRoute("red build", ProviderToolCall{TargetHint: "build-red", ProjectHint: "red"})
		disp := &stubDispatcher{
			dispatchFn: func(_ context.Context, req DispatchRequest) (DispatchReceipt, error) {
				// Invalid: accepted with empty message_id.
				return DispatchReceipt{RequestID: req.RequestID, Outcome: ToolOutcomeAccepted, Recipient: "build-red"}, nil
			},
		}
		sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_bad_disp", Clock: newFakeClock().Now})
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("hello: %v", err)
		}
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "req_bad", "Ask red build"); err != nil {
			t.Fatalf("input.start: %v", err)
		}
		if err := sess.HandleInputEnd(ctx, InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u1", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		}); err == nil {
			t.Fatalf("expected error for invalid dispatcher receipt")
		}
		if !hasSessionErrorCode(sess.OutboundMessages(), ErrCodeProviderError) {
			t.Fatalf("expected recoverable provider_error for invalid dispatcher receipt")
		}
	})

	t.Run("zero_frames_and_oversized_frame_from_provider_do_not_panic", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			frames [][]byte
		}{
			{name: "zero_frames", frames: nil},
			{name: "oversized_frame", frames: [][]byte{make([]byte, MaxAudioFramePayloadBytes+1)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prov := &stubProvider{
					planFn: func(_ context.Context, _ UtteranceRequest) (ProviderPlan, error) {
						return ProviderPlan{DirectReply: "Hello"}, nil
					},
					receiptFn: func(_ context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
						return SpokenResponse{Text: "Done", FrameCount: 1}, nil
					},
					synthFn: func(_ context.Context, _, _ string, _ AudioFormat, _ int) ([][]byte, error) {
						return tc.frames, nil
					},
				}
				sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{SessionID: "vs_bad_prov", Clock: newFakeClock().Now})
				ready, err := sess.HandleHello(ctx, SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
				})
				if err != nil {
					t.Fatalf("hello: %v", err)
				}
				if err := sess.HandleInputStart(InputStartMessage{
					V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
					UtteranceID: "u1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
				}, "req_1", "hello"); err != nil {
					t.Fatalf("input.start: %v", err)
				}
				if err := sess.HandleInputEnd(ctx, InputEndMessage{
					V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
					UtteranceID: "u1", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
				}); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				// Delayed reply with invalid synth also preserves card without panicking.
				if err := sess.DeliverDelayedReply(ctx, IncomingReply{
					MessageID: "m_bad", Sender: "build-red", Project: "red", Summary: "Preserved", FrameCount: 4,
				}); err != nil {
					t.Fatalf("DeliverDelayedReply: %v", err)
				}
				rec, ok := sess.Reply("m_bad")
				if !ok || !rec.CardPreserved || rec.PlaybackState != CardPlaybackSpeechFailed {
					t.Fatalf("expected preserved card in speech_failed state, got %+v", rec)
				}
			})
		}
	})

	t.Run("empty_receipt_text_returns_error", func(t *testing.T) {
		prov := &stubProvider{
			planFn: func(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
				return ProviderPlan{ToolCall: &ProviderToolCall{
					ProviderToolCallID: "pc_1", RequestID: req.RequestID, TargetHint: "build-red", ProjectHint: "red", Body: req.Transcript,
				}}, nil
			},
			receiptFn: func(_ context.Context, _ string, _ ToolResultMessage) (SpokenResponse, error) {
				return SpokenResponse{Text: "   ", FrameCount: 2}, nil
			},
			synthFn: func(_ context.Context, _, _ string, _ AudioFormat, _ int) ([][]byte, error) {
				return [][]byte{make([]byte, 16)}, nil
			},
		}
		sess := NewSession(prov, NewSimDispatcher(defaultTestAgents()), SessionConfig{SessionID: "vs_empty_txt", Clock: newFakeClock().Now})
		ready, err := sess.HandleHello(ctx, SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatalf("hello: %v", err)
		}
		if err := sess.HandleInputStart(InputStartMessage{
			V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
			UtteranceID: "u1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
		}, "req_empty", "Ask red build"); err != nil {
			t.Fatalf("input.start: %v", err)
		}
		if err := sess.HandleInputEnd(ctx, InputEndMessage{
			V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
			UtteranceID: "u1", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
		}); err == nil {
			t.Fatalf("expected error for empty receipt text")
		}
	})
}

func TestReturnCatchupCueAckIsAcceptedQuietly(t *testing.T) {
	ctx := context.Background()
	sess, _, _, ep := newConnectedSimSession(t, newFakeClock())
	send := func(p PresenceState) {
		t.Helper()
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ep, Presence: p,
		}); err != nil {
			t.Fatalf("presence %s: %v", p, err)
		}
	}
	send(PresenceAway)
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "between", Sender: "build-red", Project: "red", Summary: "Update", FrameCount: 8,
	}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	send(PresenceActive)
	var cue *PlaybackStartMessage
	for _, m := range sess.OutboundMessages() {
		if ps, ok := m.(PlaybackStartMessage); ok && ps.Kind == PlaybackKindCue {
			cp := ps
			cue = &cp
		}
	}
	if cue == nil {
		t.Fatal("no return cue emitted")
	}
	sess.DrainOutbound()
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ep, PlaybackID: cue.PlaybackID,
		Generation: cue.Generation, Seq: 0, Status: PlaybackAckCompleted, CreditGrant: 1,
	}); err != nil {
		t.Fatalf("cue ack: %v", err)
	}
	for _, m := range sess.OutboundMessages() {
		if _, ok := m.(SessionErrorMessage); ok {
			t.Fatalf("unexpected session.error after cue ack: %+v", m)
		}
	}
}
