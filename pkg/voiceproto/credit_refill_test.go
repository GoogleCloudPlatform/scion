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
	"testing"
	"time"
)

// TestCreditWindowDelayedRefill pins the ack-driven pacing that determines how
// long the browser can play before an underrun: the Hub never sends past
// LastAckedSeq+window, and each batched ack extends the sent range by exactly
// the number of frames it covers. The refill budget is the playback time left
// in the browser queue when a batched ack leaves it.
func TestCreditWindowDelayedRefill(t *testing.T) {
	const (
		frameDuration = 20 * time.Millisecond
		ackBatch      = 4 // browser CREDIT_BATCH_THRESHOLD
		totalFrames   = 60
	)
	for _, tc := range []struct {
		name         string
		window       int
		wantBudget   time.Duration
		wantSentPost int64 // LastSentSeq after the first batched ack (seq ackBatch-1)
	}{
		{name: "default_12", window: 12, wantBudget: 160 * time.Millisecond, wantSentPost: 15},
		{name: "requested_24", window: 24, wantBudget: 400 * time.Millisecond, wantSentPost: 27},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := newFakeClock()
			sess := NewSession(NewSimProvider(), NewSimDispatcher(defaultTestAgents()), SessionConfig{
				SessionID:          "vs_refill_01",
				CreditWindowFrames: DefaultCreditWindowFrames,
				IdleTimeout:        30 * time.Second,
				Clock:              clk.Now,
			})
			ready, err := sess.HandleHello(ctx, SessionHelloMessage{
				V:                     ProtocolVersion,
				Type:                  TypeSessionHello,
				ClientKind:            ClientKindWeb,
				Audio:                 DefaultAudioFormat(),
				RequestedCreditWindow: tc.window,
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			if ready.CreditWindowFrames != tc.window {
				t.Fatalf("negotiated window = %d, want %d", ready.CreditWindowFrames, tc.window)
			}
			if err := sess.DeliverDelayedReply(ctx, IncomingReply{
				MessageID:  "msg_refill",
				Sender:     "build-red",
				Project:    "red",
				Summary:    "A long reply.",
				FrameCount: totalFrames,
			}); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}

			var pb PlaybackStartMessage
			for _, m := range sess.OutboundMessages() {
				if s, ok := m.(PlaybackStartMessage); ok && s.Kind == PlaybackKindReply {
					pb = s
				}
			}
			if pb.PlaybackID == "" {
				t.Fatal("reply playback.start not emitted")
			}
			replyFrames := func() int64 {
				var n int64
				for _, f := range sess.OutboundFrames() {
					if f.Generation == pb.Generation {
						n++
					}
				}
				return n
			}

			// Burst: exactly one window, then silence until an ack arrives.
			if got := replyFrames(); got != int64(tc.window) {
				t.Fatalf("initial burst = %d frames, want window %d", got, tc.window)
			}
			clk.Advance(time.Second) // delayed refill: no ack, so nothing more is sent
			if got := replyFrames(); got != int64(tc.window) {
				t.Fatalf("frames sent without ack = %d, want %d", got, tc.window)
			}

			// Frames still queued in the browser when the first batched ack leaves.
			queuedAtAck := int64(tc.window) - ackBatch
			if got := time.Duration(queuedAtAck) * frameDuration; got != tc.wantBudget {
				t.Fatalf("refill budget = %v, want %v", got, tc.wantBudget)
			}

			if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
				PlaybackID: pb.PlaybackID, Generation: pb.Generation,
				Seq: ackBatch - 1, Status: PlaybackAckProgress,
			}); err != nil {
				t.Fatalf("HandlePlaybackAck: %v", err)
			}
			if got := replyFrames() - 1; got != tc.wantSentPost {
				t.Fatalf("LastSentSeq after ack = %d, want %d", got, tc.wantSentPost)
			}
		})
	}
}
