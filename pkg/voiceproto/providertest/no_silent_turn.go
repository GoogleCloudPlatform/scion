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

package providertest

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// AssertSpokenNoDispatch requires that a completed turn that dispatched
// nothing ended with exactly one audible response: one playback whose caption
// is wantText and is bound to that playback, every advertised frame emitted,
// completion on the client's final ack, no tool.result and no second playback.
// It drains sess's outbound queue.
func AssertSpokenNoDispatch(t *testing.T, sess *voiceproto.Session, epoch uint64, wantText string) {
	t.Helper()
	var starts []voiceproto.PlaybackStartMessage
	var captions []voiceproto.CaptionUpdateMessage
	var ends int
	scan := func(msgs []voiceproto.Message) {
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.ToolResultMessage:
				t.Fatalf("unexpected tool.result on a no-dispatch turn: %+v", v)
			case voiceproto.PlaybackStartMessage:
				starts = append(starts, v)
			case voiceproto.PlaybackEndMessage:
				ends++
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant {
					captions = append(captions, v)
				}
			}
		}
	}
	msgs, frames := sess.DrainOutbound()
	scan(msgs)
	heard := len(frames)
	if len(starts) != 1 {
		t.Fatalf("playback.start count = %d, want exactly 1 (captions=%+v)", len(starts), captions)
	}
	if len(captions) != 1 || captions[0].Text != wantText {
		t.Fatalf("captions = %+v, want exactly one %q", captions, wantText)
	}
	start := starts[0]
	if captions[0].PlaybackID != start.PlaybackID {
		t.Fatalf("caption playback_id = %q, want %q", captions[0].PlaybackID, start.PlaybackID)
	}
	for i := 0; i < start.TotalFrames; i++ {
		if i >= heard {
			more, moreFrames := sess.DrainOutbound()
			scan(more)
			heard += len(moreFrames)
		}
		if i >= heard {
			t.Fatalf("playback advertises %d frames but only %d were emitted", start.TotalFrames, heard)
		}
		st := voiceproto.PlaybackAckProgress
		if i == start.TotalFrames-1 {
			st = voiceproto.PlaybackAckCompleted
		}
		if err := sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: epoch,
			PlaybackID: start.PlaybackID, Generation: start.Generation, Seq: int64(i), Status: st,
		}); err != nil {
			t.Fatalf("ack %d: %v", i, err)
		}
	}
	more, moreFrames := sess.DrainOutbound()
	scan(more)
	heard += len(moreFrames)
	if heard != start.TotalFrames {
		t.Fatalf("emitted %d frames, advertised %d", heard, start.TotalFrames)
	}
	if len(starts) != 1 || len(captions) != 1 {
		t.Fatalf("duplicate narration after completion: starts=%d captions=%d", len(starts), len(captions))
	}
	if ends == 0 {
		t.Fatal("playback never completed (no playback.end)")
	}
}
