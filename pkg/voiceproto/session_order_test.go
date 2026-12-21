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
)

// A same-drain arrival cue and reply must drain as cue start, cue frame, cue
// end, reply start, reply frames: control and binary interleaved as emitted.
func TestSession_DrainOutboundOrderedInterleavesCueAndReply(t *testing.T) {
	ctx := context.Background()
	sess, _, _, epoch := newConnectedSimSession(t, newFakeClock())
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: epoch, Presence: PresenceActive,
	}); err != nil {
		t.Fatalf("active: %v", err)
	}
	sess.DrainOutbound()
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "m_order", Sender: "build-red", Project: "red", Summary: "Done.", FrameCount: 2,
	}); err != nil {
		t.Fatalf("deliver: %v", err)
	}

	var seq []string
	for _, it := range sess.DrainOutboundOrdered() {
		switch {
		case it.Frame != nil:
			seq = append(seq, "frame")
		case it.Message.MessageType() == TypePlaybackStart:
			seq = append(seq, "start:"+string(it.Message.(PlaybackStartMessage).Kind))
		case it.Message.MessageType() == TypePlaybackEnd:
			seq = append(seq, "end")
		}
	}
	want := []string{"start:cue", "frame", "end", "start:reply", "frame", "frame"}
	if len(seq) < len(want) {
		t.Fatalf("order = %v, want prefix %v", seq, want)
	}
	for i, w := range want {
		if seq[i] != w {
			t.Fatalf("order = %v, want prefix %v", seq, want)
		}
	}
	if items := sess.DrainOutboundOrdered(); len(items) != 0 {
		t.Fatalf("second drain returned %d items, want 0", len(items))
	}
}
