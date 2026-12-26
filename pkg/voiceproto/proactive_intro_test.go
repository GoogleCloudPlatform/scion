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

func completeLastReply(t *testing.T, sess *Session, epoch uint64) {
	t.Helper()
	var pb PlaybackStartMessage
	for _, m := range sess.OutboundMessages() {
		if p, ok := m.(PlaybackStartMessage); ok && p.Kind == PlaybackKindReply {
			pb = p
		}
	}
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: 3, Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("ack: %v", err)
	}
}

func selectCard(t *testing.T, sess *Session, epoch uint64, id string) {
	t.Helper()
	if err := sess.HandleCardAction(context.Background(), CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: epoch, MessageID: id, Action: CardActionSelected,
	}); err != nil {
		t.Fatalf("select %s: %v", id, err)
	}
}

func TestProactiveIntro_OnlyFreshAutomaticReadsSayNew(t *testing.T) {
	ctx := context.Background()

	t.Run("prior attempt without parent", func(t *testing.T) {
		sess, prov, _, _ := newRecordingSession(t)
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m1", Sender: "scout", Project: "red", Summary: "Red", FrameCount: 4, PriorAttempt: true,
		}); err != nil {
			t.Fatal(err)
		}
		got := prov.spokenFor("m1")
		if len(got) != 1 || got[0] != "Here's what scout said. Red" {
			t.Fatalf("spoken = %q", got)
		}
	})

	t.Run("offered replay then manual play", func(t *testing.T) {
		sess, prov, epoch, _ := newRecordingSession(t)
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m1", Sender: "scout", Project: "red", Summary: "Red", FrameCount: 4, ReplayOffered: true,
		}); err != nil {
			t.Fatal(err)
		}
		if got := prov.spokenFor("m1"); len(got) != 0 {
			t.Fatalf("replay offer must not auto-play: %q", got)
		}
		selectCard(t, sess, epoch, "m1")
		got := prov.spokenFor("m1")
		if len(got) != 1 || got[0] != "Here's what scout said. Red" {
			t.Fatalf("spoken = %q", got)
		}
	})

	t.Run("held while away then catch-up", func(t *testing.T) {
		sess, prov, epoch, _ := newRecordingSession(t)
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceAway,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: "m1", Sender: "scout", Project: "red", Summary: "Red", FrameCount: 4,
		}); err != nil {
			t.Fatal(err)
		}
		if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
			V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
		}); err != nil {
			t.Fatal(err)
		}
		selectCard(t, sess, epoch, "m1")
		for _, s := range prov.spokenFor("m1") {
			if strings.Contains(strings.ToLower(s), "new message") {
				t.Fatalf("held reply spoken as new: %q", s)
			}
		}
	})

	t.Run("manual play ends a continuation run", func(t *testing.T) {
		sess, prov, epoch, clk := newRecordingSession(t)
		deliver := func(id string) {
			if err := sess.DeliverDelayedReply(ctx, IncomingReply{
				MessageID: id, Sender: "scout", Project: "red", Summary: "Red", FrameCount: 4,
			}); err != nil {
				t.Fatal(err)
			}
			clk.Advance(100 * time.Millisecond)
			completeLastReply(t, sess, epoch)
		}
		deliver("m1")
		selectCard(t, sess, epoch, "m1")
		completeLastReply(t, sess, epoch)
		deliver("m2")
		if got := prov.spokenFor("m2"); len(got) != 1 || got[0] != "New message from scout. Red" {
			t.Fatalf("m2 spoken = %q", got)
		}
		if got := prov.spokenFor("m1"); len(got) != 2 || got[0] != "New message from scout. Red" || got[1] != "Here's what scout said. Red" {
			t.Fatalf("m1 spoken = %q", got)
		}
	})
}
