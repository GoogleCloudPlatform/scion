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
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type watchdogWSDeps struct {
	*fakeDeps
	wakes chan ReplyWake
}

func (d *watchdogWSDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return d.wakes, func() {}
}

func (d *watchdogWSDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	return &ResolvedReply{
		ReplyID:       replyID,
		SenderAgentID: "build-red",
		Incoming: voiceproto.IncomingReply{
			MessageID: "msg_wd_ws", Sender: "build-red", Project: "red",
			Summary: "Synthetic update", FrameCount: 4,
		},
	}, true, nil
}

// TestVoiceWS_IdleTickerWatchdogSettlesStalledPlayback verifies that the live
// WebSocket handler's idleTicker invokes SweepStalePlaybackIfEpoch and flushes
// a single playback.end(cancelled) without closing the session.
func TestVoiceWS_IdleTickerWatchdogSettlesStalledPlayback(t *testing.T) {
	var clkMu sync.Mutex
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		now = now.Add(d)
		clkMu.Unlock()
	}

	deps := &watchdogWSDeps{fakeDeps: newFakeDeps(), wakes: make(chan ReplyWake, 1)}
	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.Clock = clock
	cfg.IdleTimeout = 60 * time.Second
	cfg.RecheckInterval = 5 * time.Second
	ts, _ := startTestServer(t, deps, cfg)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	_ = readControl(t, conn).(voiceproto.SessionReadyMessage)
	_ = conn.SetReadDeadline(time.Time{})

	msgs := make(chan voiceproto.Message, 64)
	closeErr := make(chan error, 1)
	go func() {
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				closeErr <- err
				return
			}
			if mt != websocket.TextMessage {
				continue
			}
			if m, uerr := voiceproto.UnmarshalMessage(data); uerr == nil {
				msgs <- m
			}
		}
	}()

	// Trigger a 4-frame reply (80ms playable audio) and wait for playback.end(generated).
	deps.wakes <- ReplyWake{ReplyID: "r_wd", MessageID: "msg_wd_ws", SenderAgentID: "build-red"}
	waitGen := time.After(3 * time.Second)
	for generated := false; !generated; {
		select {
		case m := <-msgs:
			if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pe.Reason == voiceproto.PlaybackEndGenerated {
				generated = true
			}
		case err := <-closeErr:
			t.Fatalf("ws closed before playback.end(generated): %v", err)
		case <-waitGen:
			t.Fatal("timed out waiting for playback.end(generated)")
		}
	}

	// Advance fake clock past Phase 2 deadline (80ms + 10s), still well below 60s IdleTimeout.
	advance(11 * time.Second)

	waitCancel := time.After(3 * time.Second)
	for {
		select {
		case m := <-msgs:
			if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pe.Reason == voiceproto.PlaybackEndCancelled {
				if pe.Message != voiceproto.PlaybackWatchdogReasonAckTimeout {
					t.Fatalf("cancel reason = %q, want %q", pe.Message, voiceproto.PlaybackWatchdogReasonAckTimeout)
				}
				return
			}
		case err := <-closeErr:
			t.Fatalf("ws closed unexpectedly while waiting for watchdog cancel: %v", err)
		case <-waitCancel:
			t.Fatal("timed out waiting for idleTicker watchdog playback.end(cancelled)")
		}
	}
}
