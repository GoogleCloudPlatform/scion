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
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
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

type multiReplyWatchdogWSDeps struct {
	*fakeDeps
	wakes   chan ReplyWake
	replies map[string]ResolvedReply
}

func (d *multiReplyWatchdogWSDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return d.wakes, func() {}
}

func (d *multiReplyWatchdogWSDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	r, ok := d.replies[replyID]
	if !ok {
		return nil, false, nil
	}
	cp := r
	return &cp, true, nil
}

func TestPlaybackWatchdog_LeaseAttemptMatchedSettlement(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewVoiceContinuityStore(client)
	userID := uuid.NewString()
	replyA := uuid.NewString()
	msgA := uuid.NewString()
	replyB := uuid.NewString()
	msgB := uuid.NewString()
	replyGlobal := uuid.NewString()
	msgGlobal := uuid.NewString()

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

	deps := &multiReplyWatchdogWSDeps{
		fakeDeps: newFakeDeps(),
		wakes:    make(chan ReplyWake, 4),
		replies: map[string]ResolvedReply{
			replyA: {
				ReplyID:       replyA,
				SenderAgentID: "build-red",
				Incoming: voiceproto.IncomingReply{
					MessageID: msgA, Sender: "build-red", Project: "red",
					Summary: "Update A", FrameCount: 4,
				},
			},
			replyB: {
				ReplyID:       replyB,
				SenderAgentID: "build-blue",
				Incoming: voiceproto.IncomingReply{
					MessageID: msgB, Sender: "build-blue", Project: "blue",
					Summary: "Update B", FrameCount: 4,
				},
			},
			replyGlobal: {
				ReplyID:       replyGlobal,
				SenderAgentID: "build-green",
				Incoming: voiceproto.IncomingReply{
					MessageID: msgGlobal, Sender: "build-green", Project: "green",
					Summary: "Update Global", FrameCount: 4,
				},
			},
		},
	}

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	cfg.ContinuityStore = cs
	cfg.HubInstanceID = "hub-wd"
	cfg.Clock = clock
	cfg.IdleTimeout = 60 * time.Second
	cfg.RecheckInterval = 5 * time.Second
	ts, _ := startTestServer(t, deps, cfg)

	dialer := websocket.Dialer{Subprotocols: []string{voiceproto.SubprotocolV1Ext}}
	conn, _, err := dialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:" + userID}})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityContinuity},
		DeviceID:     "vd_wd_1",
		Visible:      true,
		AudioReady:   true,
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	_ = conn.SetReadDeadline(time.Time{})

	msgs := make(chan voiceproto.Message, 128)
	closeErr := make(chan error, 1)
	go func() {
		for {
			mt, data, rerr := conn.ReadMessage()
			if rerr != nil {
				closeErr <- rerr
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

	waitReplyStartAndGenerated := func(wantMsgID string) (pbID string, gen uint64) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		var gotStart, gotGen bool
		for !gotStart || !gotGen {
			select {
			case m := <-msgs:
				switch x := m.(type) {
				case voiceproto.PlaybackStartMessage:
					if x.Kind == voiceproto.PlaybackKindReply && len(x.MessageIDs) > 0 && x.MessageIDs[0] == wantMsgID {
						pbID = x.PlaybackID
						gen = x.Generation
						gotStart = true
					}
				case voiceproto.PlaybackEndMessage:
					if x.Reason == voiceproto.PlaybackEndGenerated && gotStart && x.PlaybackID == pbID {
						gotGen = true
					}
				}
			case rerr := <-closeErr:
				t.Fatalf("ws closed while waiting for %s: %v", wantMsgID, rerr)
			case <-deadline:
				t.Fatalf("timed out waiting for %s start+generated", wantMsgID)
			}
		}
		return pbID, gen
	}

	attemptState := func(itemID string) voiceplaybackattempt.State {
		t.Helper()
		uid := uuid.MustParse(itemID)
		rows, qerr := client.VoicePlaybackAttempt.Query().
			Where(voiceplaybackattempt.ItemIDEQ(uid)).
			All(ctx)
		require.NoError(t, qerr)
		require.Len(t, rows, 1)
		return rows[0].State
	}

	// 1. Start reply A -> lease attempt A is started.
	deps.wakes <- ReplyWake{ReplyID: replyA, MessageID: msgA, SenderAgentID: "build-red"}
	pbA, genA := waitReplyStartAndGenerated(msgA)
	require.Equal(t, voiceplaybackattempt.StateStarted, attemptState(replyA))

	// 2. Timeout A via Hub watchdog -> A cancelled & attempt A settled interrupted.
	advance(11 * time.Second)
	waitCancelA := time.After(3 * time.Second)
	for cancelled := false; !cancelled; {
		select {
		case m := <-msgs:
			if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pe.Reason == voiceproto.PlaybackEndCancelled && pe.PlaybackID == pbA {
				require.Equal(t, voiceproto.PlaybackWatchdogReasonAckTimeout, pe.Message)
				cancelled = true
			}
		case rerr := <-closeErr:
			t.Fatalf("ws closed waiting for A cancel: %v", rerr)
		case <-waitCancelA:
			t.Fatal("timed out waiting for A watchdog cancel")
		}
	}
	require.Eventually(t, func() bool {
		return attemptState(replyA) == voiceplaybackattempt.StateInterrupted
	}, 2*time.Second, 20*time.Millisecond, "attempt A must settle as interrupted on watchdog timeout")

	// 3. Start replacement reply B -> lease attempt B is started.
	deps.wakes <- ReplyWake{ReplyID: replyB, MessageID: msgB, SenderAgentID: "build-blue"}
	pbB, genB := waitReplyStartAndGenerated(msgB)
	require.NotEqual(t, pbA, pbB)
	require.Greater(t, genB, genA)
	require.Equal(t, voiceplaybackattempt.StateStarted, attemptState(replyB))

	// 4. Delayed A ack(interrupted), delayed A session.cancel, and another idleTicker
	//    sweep below B's deadline must NOT interrupt B or settle attempt B.
	writeControl(t, conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: ready.Epoch, PlaybackID: pbA, Generation: genA,
		Seq: 0, Status: voiceproto.PlaybackAckInterrupted,
	})
	writeControl(t, conn, voiceproto.SessionCancelMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
		Epoch: ready.Epoch, PlaybackID: pbA, Generation: genA,
		Reason: "playback_stalled",
	})
	// Wait for both stale_generation error responses and an idleTicker tick (+1.2s).
	advance(2 * time.Second)
	staleErrs := 0
	quietTimer := time.NewTimer(1300 * time.Millisecond)
	defer quietTimer.Stop()
	for done := false; !done; {
		select {
		case m := <-msgs:
			if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pe.Reason == voiceproto.PlaybackEndCancelled && pe.PlaybackID == pbB {
				t.Fatalf("delayed A ack/cancel or duplicate sweep interrupted replacement B: %+v", pe)
			}
			if se, ok := m.(voiceproto.SessionErrorMessage); ok && se.Code == voiceproto.ErrCodeStaleGeneration {
				staleErrs++
			}
		case rerr := <-closeErr:
			t.Fatalf("ws closed unexpectedly during B stability check: %v", rerr)
		case <-quietTimer.C:
			done = true
		}
	}
	require.GreaterOrEqual(t, staleErrs, 2, "expected both delayed A ack and delayed A cancel to be rejected as stale_generation")
	require.Equal(t, voiceplaybackattempt.StateStarted, attemptState(replyB), "replacement attempt B must remain started after delayed A ack/cancel and sweep")

	// 5. Valid matched interruption control: matched ack(interrupted) for B settles B.
	writeControl(t, conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: ready.Epoch, PlaybackID: pbB, Generation: genB,
		Seq: 0, Status: voiceproto.PlaybackAckInterrupted,
	})
	require.Eventually(t, func() bool {
		return attemptState(replyB) == voiceplaybackattempt.StateInterrupted
	}, 2*time.Second, 20*time.Millisecond, "matched interrupted ack for B must settle attempt B")

	// 5b. Global session.cancel (empty PlaybackID): stale-generation global cancel
	//     must leave the active lease attempt started; matching-generation global
	//     cancel must atomically settle it to interrupted.
	deps.wakes <- ReplyWake{ReplyID: replyGlobal, MessageID: msgGlobal, SenderAgentID: "build-green"}
	pbG, genG := waitReplyStartAndGenerated(msgGlobal)
	require.Equal(t, voiceplaybackattempt.StateStarted, attemptState(replyGlobal))

	writeControl(t, conn, voiceproto.SessionCancelMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
		Epoch: ready.Epoch, PlaybackID: "", Generation: genG - 1,
		Reason: "user_stop",
	})
	staleGlobalDeadline := time.After(2 * time.Second)
	for gotErr := false; !gotErr; {
		select {
		case m := <-msgs:
			if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pe.Reason == voiceproto.PlaybackEndCancelled && pe.PlaybackID == pbG {
				t.Fatalf("stale-generation global cancel interrupted active playback: %+v", pe)
			}
			if se, ok := m.(voiceproto.SessionErrorMessage); ok && se.Code == voiceproto.ErrCodeStaleGeneration {
				gotErr = true
			}
		case rerr := <-closeErr:
			t.Fatalf("ws closed unexpectedly on stale global cancel: %v", rerr)
		case <-staleGlobalDeadline:
			t.Fatal("timed out waiting for stale_generation error on stale global cancel")
		}
	}
	require.Equal(t, voiceplaybackattempt.StateStarted, attemptState(replyGlobal), "stale-generation global cancel must leave attempt started")

	writeControl(t, conn, voiceproto.SessionCancelMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
		Epoch: ready.Epoch, PlaybackID: "", Generation: genG,
		Reason: "user_stop",
	})
	validGlobalDeadline := time.After(2 * time.Second)
	for gotCancel := false; !gotCancel; {
		select {
		case m := <-msgs:
			if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pe.Reason == voiceproto.PlaybackEndCancelled && pe.PlaybackID == pbG {
				gotCancel = true
			}
		case rerr := <-closeErr:
			t.Fatalf("ws closed unexpectedly on valid global cancel: %v", rerr)
		case <-validGlobalDeadline:
			t.Fatal("timed out waiting for playback.end(cancelled) on valid global cancel")
		}
	}
	require.Eventually(t, func() bool {
		return attemptState(replyGlobal) == voiceplaybackattempt.StateInterrupted
	}, 2*time.Second, 20*time.Millisecond, "matching global session.cancel must settle active lease attempt to interrupted")

	// 6. Direct FinishAttemptForPlayback guard: empty playbackID, zero generation, and
	//    mismatched playback/generation never act as wildcards.
	cont, err := cs.AttachOrCreateContinuation(ctx, userID, "", "vd_wd_unit", "hub-wd", time.Hour)
	require.NoError(t, err)
	ctrl := newPlaybackLeaseController(cs, userID, "vd_wd_unit", "vi_wd_unit", cont.Continuation.ID, "hub-wd", 15*time.Second, clock, nil, nil)
	owner, _, degraded := ctrl.InitOnHello(ctx, true, true, true, true)
	require.True(t, owner)
	require.False(t, degraded)

	replyC := uuid.NewString()
	msgC := uuid.NewString()
	ok, _, _, _ := ctrl.StartReplyAttempt(ctx, replyC, msgC, "pb_C", 7)
	require.True(t, ok)
	require.Equal(t, voiceplaybackattempt.StateStarted, attemptState(replyC))

	ctrl.FinishAttemptForPlayback(ctx, "", 7, store.VoicePlaybackAttemptInterrupted)
	ctrl.FinishAttemptForPlayback(ctx, "pb_C", 0, store.VoicePlaybackAttemptInterrupted)
	ctrl.FinishAttemptForPlayback(ctx, "pb_other", 7, store.VoicePlaybackAttemptInterrupted)
	ctrl.FinishAttemptForPlayback(ctx, "pb_C", 6, store.VoicePlaybackAttemptInterrupted)
	require.Equal(t, voiceplaybackattempt.StateStarted, attemptState(replyC), "non-matching FinishAttemptForPlayback calls must not settle attempt C")

	ctrl.FinishAttemptForPlayback(ctx, "pb_C", 7, store.VoicePlaybackAttemptInterrupted)
	require.Equal(t, voiceplaybackattempt.StateInterrupted, attemptState(replyC), "exact-matching FinishAttemptForPlayback must settle attempt C")
}
