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
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// readWireEvents summarizes the playback control messages and binary frames
// received in WebSocket arrival order. It returns once expected events have
// arrived (after a short grace read to catch unexpected trailing events) or
// when window elapses.
func readWireEvents(t *testing.T, reader *wsReader, expected int, window time.Duration) []string {
	t.Helper()
	var events []string
	timer := time.After(window)
	for {
		select {
		case <-timer:
			return events
		case ev, ok := <-reader.events:
			if !ok {
				return events
			}
			if ev.closeErr != nil {
				t.Fatalf("unexpected websocket error: %v", ev.closeErr)
			}
			if ev.isBinary {
				events = append(events, fmt.Sprintf("frame g%d s%d", ev.frame.Generation, ev.frame.Sequence))
				if len(events) == expected {
					timer = time.After(100 * time.Millisecond)
				}
				continue
			}
			switch v := ev.msg.(type) {
			case voiceproto.PlaybackStartMessage:
				events = append(events, fmt.Sprintf("start %s g%d", v.Kind, v.Generation))
			case voiceproto.PlaybackEndMessage:
				events = append(events, fmt.Sprintf("end g%d %s", v.Generation, v.Reason))
			}
			if len(events) == expected {
				timer = time.After(100 * time.Millisecond)
			}
		}
	}
}

// Same-drain arrival cue + reply: the cue's binary frame must reach the wire
// between the cue's start/end and before the reply's playback.start.
func TestVoiceWS_ArrivalCueThenReplyKeepsEmittedWireOrder(t *testing.T) {
	deps := newCatchupFakeDeps(nil)
	prov := &catchupMockProvider{}
	cfg := DefaultConfig()
	sessCh := make(chan *voiceproto.Session, 1)
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		s := voiceproto.NewSession(prov, voiceproto.NewSimDispatcher(nil), sc)
		sessCh <- s
		return s
	}
	ts, _ := startTestServer(t, deps, cfg)
	conn, reader, ready := dialAndHello(t, ts)
	sess := <-sessCh

	active := voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: ready.Epoch, Presence: voiceproto.PresenceActive, ActiveView: "voice",
	}
	writeControl(t, conn, active)
	time.Sleep(100 * time.Millisecond) // read loop has recorded presence

	if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID: "msg_order_1", Sender: "deploy-blue", Project: "blue",
		Summary: "Deployment rolled out.", FrameCount: 2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	// Any inbound frame runs flushOutbound, draining cue and reply together.
	writeControl(t, conn, active)
	events := readWireEvents(t, reader, 7, 3*time.Second)

	want := []string{
		"start cue g1", "frame g1 s0", "end g1 generated",
		"start reply g2", "frame g2 s0", "frame g2 s1", "end g2 generated",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("wire order = %v\nwant        %v", events, want)
	}
}
