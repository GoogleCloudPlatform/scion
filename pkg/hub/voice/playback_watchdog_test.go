//go:build !no_sqlite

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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestPlaybackWatchdog_HubProactiveSettlementAndUnblock(t *testing.T) {
	runManualPlay := func(t *testing.T, h *parityHarness, u *store.VoiceProactiveUpdate) (started bool, refusalReason string, ttsCalls int) {
		t.Helper()
		ctx := context.Background()
		var schedWakes []ProactiveWakeEvent
		var wakeMu sync.Mutex
		wireSchedulerWakeCapture(h, &schedWakes, &wakeMu)

		deps := newManualPlayTestDeps(h.ps, h.ownerID)
		httpHandler := NewProactiveHTTPHandler(deps)
		postPlayAction(t, httpHandler, u.ID, u.Revision, bindingForHarness(h))
		httpWakes := deps.drainWakes()
		require.Len(t, httpWakes, 1)

		callsBefore, _, _ := h.mock.snapshot()
		started = dispatchProactiveWake(ctx, h.sched, httpWakes[0])
		callsAfter, _, _ := h.mock.snapshot()

		wakeMu.Lock()
		for _, w := range schedWakes {
			if w.Action == "play_refused" {
				refusalReason = w.Reason
			}
		}
		wakeMu.Unlock()
		return started, refusalReason, callsAfter - callsBefore
	}

	t.Run("proactive_unacked_stall_settles_interrupted_no_played_credit_no_retry", func(t *testing.T) {
		ctx := context.Background()
		h := newParityHarness(t, "gemini", false, "")
		u1 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Card 1", h.clock())
		u2 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Card 2", h.clock())

		// Start manual play on u1 -> Hub emits playback.start + frames + playback.end(generated).
		started, reason, calls := runManualPlay(t, h, u1)
		require.True(t, started)
		require.Empty(t, reason)
		require.Equal(t, 1, calls)
		require.True(t, h.sched.IsBusy(), "scheduler holds activeUpdateID while proactive playback is unacked")
		_, _ = h.rec.Session.DrainOutbound()

		// Advance clock past Phase 2 deadline (D_outstanding + 10s).
		h.advance(15 * time.Second)
		settled, wdReason := h.rec.Session.SweepStalePlayback()
		require.True(t, settled, "Hub watchdog must settle stalled proactive playback")
		require.Equal(t, voiceproto.PlaybackWatchdogReasonAckTimeout, wdReason)
		h.sched.FlushAcks(ctx)

		// Exactly one playback.end(cancelled) emitted.
		cancelledCount := 0
		outMsgs, _ := h.rec.Session.DrainOutbound()
		for _, m := range outMsgs {
			if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pe.Reason == voiceproto.PlaybackEndCancelled {
				cancelledCount++
			}
		}
		require.Equal(t, 1, cancelledCount)

		// Second sweep is a no-op.
		settled2, _ := h.rec.Session.SweepStalePlayback()
		require.False(t, settled2)

		// Verify: no played credit (update is NOT marked spoken/completed), scheduler no longer busy, no auto-retry.
		got1, err := h.ps.GetUpdate(ctx, h.ownerID, u1.ID)
		require.NoError(t, err)
		require.NotEqual(t, store.VoiceProactiveStatusSpoken, got1.DeliveryStatus, "watchdog interruption must not grant spoken/played credit")
		require.False(t, h.sched.IsBusy(), "scheduler activeUpdateID must clear after FlushAcks")

		callsAfterFlush, _, _ := h.mock.snapshot()
		require.Equal(t, 1, callsAfterFlush, "watchdog interruption must not trigger auto-retry")

		// Subsequent manual play on u2 succeeds cleanly.
		started2, reason2, calls2 := runManualPlay(t, h, u2)
		require.True(t, started2)
		require.Empty(t, reason2)
		require.Equal(t, 1, calls2)
	})

	t.Run("non_proactive_receipt_stall_settled_by_hub_watchdog_unblocks_card_only_play", func(t *testing.T) {
		ctx := context.Background()
		h := newParityHarness(t, "gemini", false, "")
		u1 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Card 1", h.clock())
		u2 := seedUpdateWithStatus(t, h, store.VoiceProactiveStatusCardOnly, "Card 2", h.clock())

		// Trigger a real non-proactive Help turn (direct local outcome -> PlaybackKindReceipt).
		_, _ = h.rec.Session.DrainOutbound()
		require.NoError(t, h.rec.Session.HandleInputStart(voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       h.rec.Session.Epoch(),
			UtteranceID: "utt_help_wd",
			StreamID:    1,
			Trigger:     voiceproto.TriggerToggle,
			Audio:       voiceproto.DefaultAudioFormat(),
		}, "req_help_wd", "what can you help me with"))
		require.NoError(t, h.rec.Session.HandleInputEnd(ctx, voiceproto.InputEndMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputEnd,
			Epoch:       h.rec.Session.Epoch(),
			UtteranceID: "utt_help_wd",
			StreamID:    1,
			Disposition: voiceproto.InputDispositionCommit,
			Reason:      "stop",
		}))

		// Confirm NonProactiveForegroundBusy blocks manual play while receipt playback is unacked.
		fg := h.rec.Session.ProactiveForegroundSnapshot()
		require.True(t, fg.NonProactiveForegroundBusy)

		started, reason, calls := runManualPlay(t, h, u1)
		require.False(t, started)
		require.Equal(t, "foreground_busy", reason)
		require.Equal(t, 0, calls)
		_, _ = h.rec.Session.DrainOutbound()

		// Advance clock past Hub watchdog deadline and sweep.
		h.advance(15 * time.Second)
		settled, wdReason := h.rec.Session.SweepStalePlayback()
		require.True(t, settled)
		require.Equal(t, voiceproto.PlaybackWatchdogReasonAckTimeout, wdReason)
		h.sched.FlushAcks(ctx)

		require.Empty(t, h.rec.Session.DrainReplyAcks(), "stalled receipt must not grant played credit")

		// Both card_only cards now play cleanly.
		u1Fresh, err := h.ps.GetUpdate(ctx, h.ownerID, u1.ID)
		require.NoError(t, err)
		started1, reason1, calls1 := runManualPlay(t, h, u1Fresh)
		require.True(t, started1)
		require.Empty(t, reason1)
		require.Equal(t, 1, calls1)

		// Settle u1's playback via client-first interrupted ack before playing u2.
		var pbID string
		var pbGen uint64
		outMsgs, _ := h.rec.Session.DrainOutbound()
		for _, m := range outMsgs {
			if ps, ok := m.(voiceproto.PlaybackStartMessage); ok {
				pbID = ps.PlaybackID
				pbGen = ps.Generation
			}
		}
		require.NotEmpty(t, pbID)
		require.NoError(t, h.rec.Session.HandlePlaybackAck(ctx, voiceproto.PlaybackAckMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypePlaybackAck,
			Epoch:      h.rec.Session.Epoch(),
			PlaybackID: pbID,
			Generation: pbGen,
			Seq:        -1,
			Status:     voiceproto.PlaybackAckInterrupted,
		}))
		h.sched.FlushAcks(ctx)

		started2, reason2, calls2 := runManualPlay(t, h, u2)
		require.True(t, started2)
		require.Empty(t, reason2)
		require.Equal(t, 1, calls2)
	})
}
