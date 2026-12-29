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

type watchdogStubProvider struct {
	frames [][]byte
}

func (p *watchdogStubProvider) PlanUtterance(context.Context, UtteranceRequest) (ProviderPlan, error) {
	return ProviderPlan{}, nil
}
func (p *watchdogStubProvider) RespondToReceipt(context.Context, string, ToolResultMessage) (SpokenResponse, error) {
	return SpokenResponse{}, nil
}
func (p *watchdogStubProvider) SynthesizeSpeech(_ context.Context, _, _ string, format AudioFormat, frameCount int) ([][]byte, error) {
	if len(p.frames) > 0 {
		return p.frames, nil
	}
	return makeWatchdogPCMFrames(format, frameCount), nil
}

func makeWatchdogPCMFrames(format AudioFormat, count int) [][]byte {
	samplesPerFrame := format.SampleRateHz * format.FrameDurationMs / 1000
	byteLen := samplesPerFrame * 2 * format.Channels
	frames := make([][]byte, count)
	for i := range frames {
		buf := make([]byte, byteLen)
		for j := 0; j < len(buf); j += 2 {
			buf[j] = 0x10
			buf[j+1] = 0x01
		}
		frames[i] = buf
	}
	return frames
}

func newWatchdogTestSession(t *testing.T, now *time.Time, format AudioFormat, creditWindow int) *Session {
	t.Helper()
	sess := NewSession(&watchdogStubProvider{}, nil, SessionConfig{
		SessionID:            "sess_wd_1",
		UserID:               "user_wd_1",
		Clock:                func() time.Time { return *now },
		CreditWindowFrames:   creditWindow,
		EnforcePreSendGround: true,
		SpokenConfirm:        &SpokenConfirmConfig{},
	})
	sess.SetExtSubprotocol(true)
	sess.SetProactiveAllowed(true)
	sess.SetDraftAllowed(true)
	if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 format,
		RequestedCreditWindow: creditWindow,
		Capabilities:          []string{CapabilityProactive, CapabilityAppReadinessV1, CapabilityDraft, CapabilitySpokenConfirmV1, CapabilityPlayRetryV1},
		Visible:               true,
		AudioReady:            true,
	}); err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if err := sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
		V:        ProtocolVersion,
		Type:     TypeActivityUpdate,
		Epoch:    sess.Epoch(),
		Presence: PresenceActive,
		MicState: MicStateOff,
	}); err != nil {
		t.Fatalf("HandleActivityUpdate: %v", err)
	}
	return sess
}

func countWatchdogPlaybackEnds(msgs []Message) (generated, cancelled int) {
	for _, m := range msgs {
		if pe, ok := m.(PlaybackEndMessage); ok {
			switch pe.Reason {
			case PlaybackEndGenerated:
				generated++
			case PlaybackEndCancelled:
				cancelled++
			}
		}
	}
	return generated, cancelled
}

func drainWatchdogMsgs(s *Session) []Message {
	msgs, _ := s.DrainOutbound()
	return msgs
}

func TestPlaybackWatchdog_PostGeneratedDrainBounds(t *testing.T) {
	cases := []struct {
		name       string
		frameMs    int
		frameCount int
		wantOutstd time.Duration
	}{
		{"receipt_3x20ms", 20, 3, 60 * time.Millisecond},
		{"reply_64x20ms", 20, 64, 1280 * time.Millisecond},
		{"reply_64x60ms", 60, 64, 3840 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
			fmtCfg := DefaultAudioFormat()
			fmtCfg.FrameDurationMs = tc.frameMs
			sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

			frames := makeWatchdogPCMFrames(fmtCfg, tc.frameCount)
			sess.mu.Lock()
			sess.replies["msg_1"] = &ReplyRecord{
				IncomingReply: IncomingReply{MessageID: "msg_1"},
				PlaybackState: CardPlaybackPlaying,
			}
			if err := sess.beginPlaybackWithFramesWithAttemptLocked(PlaybackKindReply, []string{"msg_1"}, "hello", frames, captionCorrelation{}, "att_1"); err != nil {
				sess.mu.Unlock()
				t.Fatalf("beginPlayback: %v", err)
			}
			sess.mu.Unlock()

			genBefore, canBefore := countWatchdogPlaybackEnds(drainWatchdogMsgs(sess))
			if genBefore != 1 || canBefore != 0 {
				t.Fatalf("want 1 generated / 0 cancelled before stall, got %d/%d", genBefore, canBefore)
			}

			// 1ms before deadline: must not fire.
			now = now.Add(tc.wantOutstd + PlaybackWatchdogDrainGrace - time.Millisecond)
			if settled, _ := sess.SweepStalePlayback(); settled {
				t.Fatalf("watchdog fired 1ms before deadline (%v + %v)", tc.wantOutstd, PlaybackWatchdogDrainGrace)
			}

			// Exact deadline: must settle once with playback_ack_timeout.
			now = now.Add(time.Millisecond)
			settled, reason := sess.SweepStalePlayback()
			if !settled || reason != PlaybackWatchdogReasonAckTimeout {
				t.Fatalf("expected settlement at deadline, got settled=%v reason=%q", settled, reason)
			}

			genAfter, canAfter := countWatchdogPlaybackEnds(drainWatchdogMsgs(sess))
			if genAfter != 0 || canAfter != 1 {
				t.Fatalf("want 0 generated / 1 cancelled on timeout, got %d/%d", genAfter, canAfter)
			}

			fg := sess.ProactiveForegroundSnapshot()
			if fg.NonProactiveForegroundBusy || fg.ForegroundBusy {
				t.Fatalf("expected foreground cleared after watchdog settlement, got %+v", fg)
			}
			if acks := sess.DrainReplyAcks(); len(acks) != 0 {
				t.Fatalf("no played credit allowed on watchdog interruption, got %+v", acks)
			}
			sess.mu.Lock()
			rec := sess.replies["msg_1"]
			completed := rec.Completed
			awaitSel := rec.AwaitExplicitSelection
			pbState := rec.PlaybackState
			sess.mu.Unlock()
			if completed || !awaitSel || pbState != CardPlaybackPending {
				t.Fatalf("want incomplete pending reply held for explicit selection, got completed=%v await=%v state=%s", completed, awaitSel, pbState)
			}
		})
	}
}

func TestPlaybackWatchdog_PreGeneratedSendWindowStall(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	fmtCfg := DefaultAudioFormat() // 20ms
	sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

	// 120 frames > W=64 -> Hub emits 0..63, GeneratedSent == false.
	frames := makeWatchdogPCMFrames(fmtCfg, 120)
	sess.mu.Lock()
	if err := sess.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "long receipt", frames, captionCorrelation{}); err != nil {
		sess.mu.Unlock()
		t.Fatalf("beginPlayback: %v", err)
	}
	if sess.activePlayback.GeneratedSent {
		sess.mu.Unlock()
		t.Fatalf("expected GeneratedSent=false for 120-frame stream with W=64")
	}
	sess.mu.Unlock()
	_ = drainWatchdogMsgs(sess)

	// At Phase 2 deadline (1.28s + 10s): must not fire (Phase 1 uses 12s grace).
	now = now.Add(1280*time.Millisecond + PlaybackWatchdogDrainGrace)
	if settled, _ := sess.SweepStalePlayback(); settled {
		t.Fatalf("pre-generated send window should not fire at Phase 2 grace")
	}

	// At Phase 1 deadline (1.28s + 12s): must fire with playback_send_window_stalled.
	now = now.Add(PlaybackWatchdogSendWindowGrace - PlaybackWatchdogDrainGrace)
	settled, reason := sess.SweepStalePlayback()
	if !settled || reason != PlaybackWatchdogReasonSendWindowStalled {
		t.Fatalf("want pre-generated stall settlement, got settled=%v reason=%q", settled, reason)
	}
	_, canAfter := countWatchdogPlaybackEnds(drainWatchdogMsgs(sess))
	if canAfter != 1 {
		t.Fatalf("want 1 playback.end(cancelled), got %d", canAfter)
	}
}

func TestPlaybackWatchdog_HealthySlowDrainAndDuplicateAckAntiStarvation(t *testing.T) {
	// 64 frames @ 60ms (3.84s), 3s cold start, then real progress every 2s over 32s total.
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	fmtCfg := DefaultAudioFormat()
	fmtCfg.FrameDurationMs = 60
	sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

	frames := makeWatchdogPCMFrames(fmtCfg, 64)
	sess.mu.Lock()
	if err := sess.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "slow drain", frames, captionCorrelation{}); err != nil {
		sess.mu.Unlock()
		t.Fatalf("beginPlayback: %v", err)
	}
	sess.mu.Unlock()
	sc, ok := sess.ActivePlaybackWatchdogScope()
	if !ok {
		t.Fatalf("expected active watchdog scope")
	}

	// 3s cold start before first ack -> well inside 3.84s + 10s.
	now = now.Add(3 * time.Second)
	if settled, _ := sess.SweepStalePlayback(); settled {
		t.Fatalf("interrupted during healthy 3s cold start")
	}

	// Drain in 4-frame batches every 2s (32s total wall time, >> 10s grace).
	for seq := int64(3); seq < 63; seq += 4 {
		if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      sess.Epoch(),
			PlaybackID: sc.PlaybackID,
			Generation: sc.Generation,
			Seq:        seq,
			Status:     PlaybackAckProgress,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(seq=%d): %v", seq, err)
		}
		now = now.Add(2 * time.Second)
		if settled, _ := sess.SweepStalePlayback(); settled {
			t.Fatalf("healthy slow drain interrupted at seq=%d", seq)
		}
	}
	if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V:          ProtocolVersion,
		Type:       TypePlaybackAck,
		Epoch:      sess.Epoch(),
		PlaybackID: sc.PlaybackID,
		Generation: sc.Generation,
		Seq:        63,
		Status:     PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("final completed ack failed: %v", err)
	}

	// Duplicate non-advancing progress acks (seq=0 repeated) must not starve the watchdog.
	now2 := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	fmt2 := DefaultAudioFormat() // 20ms
	sess2 := newWatchdogTestSession(t, &now2, fmt2, 64)
	sess2.mu.Lock()
	if err := sess2.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "dup acks", makeWatchdogPCMFrames(fmt2, 10), captionCorrelation{}); err != nil {
		sess2.mu.Unlock()
		t.Fatalf("beginPlayback: %v", err)
	}
	sess2.mu.Unlock()
	sc2, ok := sess2.ActivePlaybackWatchdogScope()
	if !ok {
		t.Fatalf("expected active watchdog scope for sess2")
	}

	// Advance once to seq=0 at t=1s (remaining 9 frames = 180ms, deadline = 1s + 180ms + 10s = 11.18s).
	now2 = now2.Add(1 * time.Second)
	if err := sess2.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: sess2.Epoch(),
		PlaybackID: sc2.PlaybackID, Generation: sc2.Generation, Seq: 0, Status: PlaybackAckProgress,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck(seq=0): %v", err)
	}

	// Spam duplicate seq=0 every 2s for 12s -> must fire once past 11.18s.
	fired := false
	for i := 0; i < 6; i++ {
		now2 = now2.Add(2 * time.Second)
		_ = sess2.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: sess2.Epoch(),
			PlaybackID: sc2.PlaybackID, Generation: sc2.Generation, Seq: 0, Status: PlaybackAckProgress,
		})
		if settled, _ := sess2.SweepStalePlayback(); settled {
			fired = true
			break
		}
	}
	if !fired {
		t.Fatalf("duplicate non-advancing progress acks starved the watchdog")
	}
}

func TestPlaybackWatchdog_ScopeFencingReconnectResumeAndAttempt(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	fmtCfg := DefaultAudioFormat()
	sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

	// Use 120 frames (> W=64) so resume stays in Phase 1 (!GeneratedSent) and also
	// verifies resumePlaybackLocked initializes StartedAt properly.
	sess.mu.Lock()
	sess.replies["msg_r"] = &ReplyRecord{IncomingReply: IncomingReply{MessageID: "msg_r"}, PlaybackState: CardPlaybackPlaying}
	if err := sess.beginPlaybackWithFramesWithAttemptLocked(PlaybackKindReply, []string{"msg_r"}, "resume me", makeWatchdogPCMFrames(fmtCfg, 120), captionCorrelation{}, "att_1"); err != nil {
		sess.mu.Unlock()
		t.Fatalf("beginPlayback: %v", err)
	}
	sess.mu.Unlock()
	oldScope, ok := sess.ActivePlaybackWatchdogScope()
	if !ok {
		t.Fatalf("expected active watchdog scope before disconnect")
	}

	// Disconnect and reconnect with cursor at seq=3 -> Hub calls resumePlaybackLocked reusing PlaybackID.
	sess.Disconnect()
	now = now.Add(5 * time.Second)
	_, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 fmtCfg,
		RequestedCreditWindow: 64,
		Capabilities:          []string{CapabilityProactive, CapabilityAppReadinessV1, CapabilityPlayRetryV1},
		Visible:               true,
		AudioReady:            true,
		Cursor: &PlaybackCursor{
			PlaybackID:   oldScope.PlaybackID,
			Generation:   oldScope.Generation,
			LastAckedSeq: 3,
			CommittedSeq: 3,
			BufferedSeq:  3,
		},
	})
	if err != nil {
		t.Fatalf("reconnect HandleHello: %v", err)
	}
	newScope, ok := sess.ActivePlaybackWatchdogScope()
	if !ok {
		t.Fatalf("expected active watchdog scope after resume")
	}
	if newScope.PlaybackID != oldScope.PlaybackID {
		t.Fatalf("expected resumed playback to reuse PlaybackID %q, got %q", oldScope.PlaybackID, newScope.PlaybackID)
	}
	if newScope.Epoch <= oldScope.Epoch || newScope.Generation <= oldScope.Generation {
		t.Fatalf("expected new epoch/generation on resume: old=%+v new=%+v", oldScope, newScope)
	}
	if newScope.AttemptID != "att_1" {
		t.Fatalf("expected preserved AttemptID att_1 on resume, got %q", newScope.AttemptID)
	}

	// Immediately after resume (1s elapsed), live SweepStalePlayback must NOT fire
	// (proves resumePlaybackLocked initialized StartedAt to resume time, not zero).
	now = now.Add(1 * time.Second)
	if settled, _ := sess.SweepStalePlayback(); settled {
		t.Fatalf("resumed playback fired prematurely at +1s")
	}

	// Even far past deadline, stale epoch/scope/attempt/session checks MUST be fenced.
	now = now.Add(30 * time.Second)
	if settled, _ := sess.SweepStalePlaybackScope(oldScope); settled {
		t.Fatalf("stale scope from prior epoch/generation interrupted resumed playback")
	}
	if settled, _ := sess.SweepStalePlaybackIfEpoch(oldScope.Epoch); settled {
		t.Fatalf("stale epoch sweep interrupted resumed playback")
	}
	if settled, _ := sess.SweepStalePlaybackIfEpoch(0); settled {
		t.Fatalf("epoch 0 sweep must be a no-op")
	}
	wrongSess := newScope
	wrongSess.SessionID = "sess_other"
	if settled, _ := sess.SweepStalePlaybackScope(wrongSess); settled {
		t.Fatalf("wrong session ID interrupted active playback")
	}
	wrongAttempt := newScope
	wrongAttempt.AttemptID = "att_other"
	if settled, _ := sess.SweepStalePlaybackScope(wrongAttempt); settled {
		t.Fatalf("wrong attempt ID interrupted active playback")
	}
	wrongGen := newScope
	wrongGen.Generation++
	if settled, _ := sess.SweepStalePlaybackScope(wrongGen); settled {
		t.Fatalf("wrong generation interrupted active playback")
	}
	wrongPB := newScope
	wrongPB.PlaybackID = "pb_other"
	if settled, _ := sess.SweepStalePlaybackScope(wrongPB); settled {
		t.Fatalf("wrong playback ID interrupted active playback")
	}

	// Matching live scope settles cleanly.
	settled, reason := sess.SweepStalePlaybackScope(newScope)
	if !settled || reason != PlaybackWatchdogReasonSendWindowStalled {
		t.Fatalf("expected matching scope to settle, got settled=%v reason=%q", settled, reason)
	}
}

func TestPlaybackWatchdog_LateCompletedAckRejectedNoFalseCompletion(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	fmtCfg := DefaultAudioFormat()
	sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

	sess.mu.Lock()
	sess.replies["msg_late"] = &ReplyRecord{IncomingReply: IncomingReply{MessageID: "msg_late"}, PlaybackState: CardPlaybackPlaying}
	if err := sess.beginPlaybackWithFramesLocked(PlaybackKindReply, []string{"msg_late"}, "late ack", makeWatchdogPCMFrames(fmtCfg, 5), captionCorrelation{}); err != nil {
		sess.mu.Unlock()
		t.Fatalf("beginPlayback: %v", err)
	}
	sess.mu.Unlock()
	sc, ok := sess.ActivePlaybackWatchdogScope()
	if !ok {
		t.Fatalf("expected active watchdog scope")
	}
	_ = drainWatchdogMsgs(sess)

	now = now.Add(100*time.Millisecond + PlaybackWatchdogDrainGrace)
	settled, _ := sess.SweepStalePlayback()
	if !settled {
		t.Fatalf("expected watchdog settlement")
	}
	_ = drainWatchdogMsgs(sess)

	// Late completed ack must fail and must not mark completed or emit playback.end.
	err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: sess.Epoch(),
		PlaybackID: sc.PlaybackID, Generation: sc.Generation, Seq: 4, Status: PlaybackAckCompleted,
	})
	if err == nil {
		t.Fatalf("expected late completed ack to be rejected")
	}
	if acks := sess.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("late completed ack granted played credit: %+v", acks)
	}
	gen, can := countWatchdogPlaybackEnds(drainWatchdogMsgs(sess))
	if gen != 0 || can != 0 {
		t.Fatalf("late completed ack emitted duplicate playback.end: %d/%d", gen, can)
	}
}

func TestPlaybackWatchdog_SpokenConfirmReadbackNoArming(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	fmtCfg := DefaultAudioFormat()
	sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

	sess.mu.Lock()
	draftID, err := sess.createSessionDraftLocked(DraftProposal{
		TurnKey:     EvidenceTurnKey{Epoch: sess.epoch, UtteranceID: "utt_sp"},
		RequestID:   "req_sp",
		UtteranceID: "utt_sp",
		Target:      ResolvedTarget{AgentID: "agent_1", DisplayName: "Build", Fingerprint: "fp_1"},
		Body:        "Ship it",
	})
	if err != nil {
		sess.mu.Unlock()
		t.Fatalf("createSessionDraftLocked: %v", err)
	}
	sess.spokenConfirm.pending = &pendingSpoken{
		DraftID: draftID,
		Expires: now.Add(time.Minute),
	}
	sess.spokenConfirm.armed = draftID
	if err := sess.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "Readback: Ship it", makeWatchdogPCMFrames(fmtCfg, 4), captionCorrelation{}); err != nil {
		sess.mu.Unlock()
		t.Fatalf("beginPlayback: %v", err)
	}
	if !sess.activePlayback.SpokenReadback {
		sess.mu.Unlock()
		t.Fatalf("expected SpokenReadback=true on readback stream")
	}
	sess.mu.Unlock()

	now = now.Add(80*time.Millisecond + PlaybackWatchdogDrainGrace)
	settled, _ := sess.SweepStalePlayback()
	if !settled {
		t.Fatalf("expected watchdog settlement on stalled readback")
	}
	if sess.spokenWindowOpen() {
		t.Fatalf("confirm window must not be armed after watchdog interruption")
	}
	sess.mu.Lock()
	pending := sess.spokenConfirm.pending
	draftState := sess.drafts.drafts[draftID].State
	sess.mu.Unlock()
	if pending != nil {
		t.Fatalf("expected spokenConfirm.pending to be cleared, got %+v", pending)
	}
	if draftState != DraftStateCanceled {
		t.Fatalf("expected draft canceled on readback interruption, got %s", draftState)
	}
}

func TestPlaybackWatchdog_IdempotentDoubleSweepAndClientFirstRace(t *testing.T) {
	// 1. Double sweep on Hub -> exactly 1 playback.end(cancelled).
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	fmtCfg := DefaultAudioFormat()
	sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

	sess.mu.Lock()
	_ = sess.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "idem", makeWatchdogPCMFrames(fmtCfg, 3), captionCorrelation{})
	sess.mu.Unlock()
	_ = drainWatchdogMsgs(sess)

	now = now.Add(60*time.Millisecond + PlaybackWatchdogDrainGrace)
	s1, _ := sess.SweepStalePlayback()
	s2, _ := sess.SweepStalePlayback()
	if !s1 || s2 {
		t.Fatalf("want first sweep true, second false; got %v, %v", s1, s2)
	}
	_, can := countWatchdogPlaybackEnds(drainWatchdogMsgs(sess))
	if can != 1 {
		t.Fatalf("want exactly 1 playback.end(cancelled), got %d", can)
	}

	// 2. Client-first playback.ack(interrupted) + session.cancel -> 0 playback.end(cancelled), Hub sweep no-op.
	sess2 := newWatchdogTestSession(t, &now, fmtCfg, 64)
	sess2.mu.Lock()
	_ = sess2.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "client-first", makeWatchdogPCMFrames(fmtCfg, 3), captionCorrelation{})
	sess2.mu.Unlock()
	sc2, ok := sess2.ActivePlaybackWatchdogScope()
	if !ok {
		t.Fatalf("expected active watchdog scope")
	}
	_ = drainWatchdogMsgs(sess2)

	if err := sess2.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: sess2.Epoch(),
		PlaybackID: sc2.PlaybackID, Generation: sc2.Generation, Seq: -1, Status: PlaybackAckInterrupted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck(interrupted): %v", err)
	}
	if err := sess2.HandleSessionCancel(SessionCancelMessage{
		V: ProtocolVersion, Type: TypeSessionCancel, Epoch: sess2.Epoch(),
		Generation: sc2.Generation, PlaybackID: sc2.PlaybackID, Reason: "playback_stalled",
	}); err != nil {
		t.Fatalf("HandleSessionCancel after ack(interrupted): %v", err)
	}
	now = now.Add(20 * time.Second)
	if settled, _ := sess2.SweepStalePlayback(); settled {
		t.Fatalf("Hub sweep must be a no-op after client-first settlement")
	}
	_, can2 := countWatchdogPlaybackEnds(drainWatchdogMsgs(sess2))
	if can2 != 0 {
		t.Fatalf("want 0 playback.end(cancelled) on client-first settlement, got %d", can2)
	}
}

func TestPlaybackWatchdog_CueExcluded(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	fmtCfg := DefaultAudioFormat()
	sess := newWatchdogTestSession(t, &now, fmtCfg, 64)
	sess.mu.Lock()
	err := sess.emitCueLocked(context.Background(), "waiting_cue")
	sess.mu.Unlock()
	if err != nil {
		t.Fatalf("emitCueLocked: %v", err)
	}
	if _, ok := sess.ActivePlaybackWatchdogScope(); ok {
		t.Fatalf("cue stream must not expose an active playback watchdog scope")
	}
	now = now.Add(30 * time.Second)
	if settled, _ := sess.SweepStalePlayback(); settled {
		t.Fatalf("cue stream must not be settled by active playback watchdog")
	}
}

func TestPlaybackWatchdog_ScopedCancelPreservesUnrelatedState(t *testing.T) {
	t.Run("rejected_scoped_cancel_preserves_inbox_confirm_and_cues_and_deadline", func(t *testing.T) {
		now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
		fmtCfg := DefaultAudioFormat()
		sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

		sess.mu.Lock()
		if err := sess.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "test", makeWatchdogPCMFrames(fmtCfg, 3), captionCorrelation{}); err != nil {
			sess.mu.Unlock()
			t.Fatalf("beginPlayback: %v", err)
		}
		sess.pendingCues = append(sess.pendingCues, cueStreamState{
			PlaybackID: "cue_unrelated",
			Epoch:      sess.epoch,
			Generation: 99,
			LastSeq:    2,
		})
		sess.mu.Unlock()

		sc, ok := sess.ActivePlaybackWatchdogScope()
		if !ok {
			t.Fatalf("expected active watchdog scope")
		}
		_ = drainWatchdogMsgs(sess)

		now = now.Add(9 * time.Second)
		if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: sc.Epoch,
			Generation: sc.Generation, PlaybackID: "other", Status: PlaybackAckInterrupted, Seq: 0,
		}); err == nil {
			t.Fatalf("expected wrong playback ID ack to be rejected")
		}

		sess.mu.Lock()
		sess.recall.pendingInboxConfirm = &pendingInboxConfirm{Epoch: sc.Epoch, UtteranceID: "new", AskedAt: now}
		sess.mu.Unlock()

		if err := sess.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: sc.Epoch,
			Generation: sc.Generation, PlaybackID: "other", Reason: "playback_stalled",
		}); err == nil {
			t.Fatalf("expected wrong playback ID cancel to be rejected")
		}

		sess.mu.Lock()
		confirmIntact := sess.recall.pendingInboxConfirm != nil
		cueCancelled := sess.pendingCues[len(sess.pendingCues)-1].Cancelled
		sess.mu.Unlock()
		if !confirmIntact {
			t.Fatalf("rejected scoped cancellation cleared unrelated Inbox confirmation")
		}
		if cueCancelled {
			t.Fatalf("rejected scoped cancellation cancelled unrelated pending cue")
		}

		// Original deadline (60ms + 10s = 10.06s) must remain intact.
		now = now.Add(1060 * time.Millisecond)
		if settled, _ := sess.SweepStalePlaybackIfEpoch(sc.Epoch + 1); settled {
			t.Fatalf("wrong epoch settled active playback")
		}
		if settled, _ := sess.SweepStalePlaybackScope(sc); !settled {
			t.Fatalf("expected original deadline to settle active playback")
		}
		if settled, _ := sess.SweepStalePlaybackScope(sc); settled {
			t.Fatalf("duplicate sweep must be a no-op")
		}
		var activeGen, activeCan int
		for _, m := range drainWatchdogMsgs(sess) {
			if pe, ok := m.(PlaybackEndMessage); ok && pe.PlaybackID == sc.PlaybackID {
				switch pe.Reason {
				case PlaybackEndGenerated:
					activeGen++
				case PlaybackEndCancelled:
					activeCan++
				}
			}
		}
		if activeGen != 0 || activeCan != 1 {
			t.Fatalf("want 0 generated / 1 cancelled for active playback, got %d/%d", activeGen, activeCan)
		}
	})

	t.Run("ack_first_then_late_scoped_cancel_preserves_unrelated_state", func(t *testing.T) {
		now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
		fmtCfg := DefaultAudioFormat()
		sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

		sess.mu.Lock()
		if err := sess.beginPlaybackWithFramesLocked(PlaybackKindReceipt, nil, "ack-first", makeWatchdogPCMFrames(fmtCfg, 3), captionCorrelation{}); err != nil {
			sess.mu.Unlock()
			t.Fatalf("beginPlayback: %v", err)
		}
		sess.mu.Unlock()
		sc, ok := sess.ActivePlaybackWatchdogScope()
		if !ok {
			t.Fatalf("expected active watchdog scope")
		}

		if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: sc.Epoch,
			PlaybackID: sc.PlaybackID, Generation: sc.Generation, Seq: -1, Status: PlaybackAckInterrupted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(interrupted): %v", err)
		}

		// Install unrelated pending Inbox confirmation and cue after A settled.
		sess.mu.Lock()
		sess.recall.pendingInboxConfirm = &pendingInboxConfirm{Epoch: sc.Epoch, UtteranceID: "after_ack", AskedAt: now}
		sess.pendingCues = append(sess.pendingCues, cueStreamState{
			PlaybackID: "cue_after_ack",
			Epoch:      sess.epoch,
			Generation: 77,
			LastSeq:    2,
		})
		sess.mu.Unlock()

		// Late scoped cancel for A must be an idempotent no-op without side effects.
		if err := sess.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: sc.Epoch,
			Generation: sc.Generation, PlaybackID: sc.PlaybackID, Reason: "playback_stalled",
		}); err != nil {
			t.Fatalf("late scoped HandleSessionCancel: %v", err)
		}

		sess.mu.Lock()
		confirmIntact := sess.recall.pendingInboxConfirm != nil
		cueCancelled := sess.pendingCues[len(sess.pendingCues)-1].Cancelled
		sess.mu.Unlock()
		if !confirmIntact {
			t.Fatalf("late scoped cancel cleared unrelated Inbox confirmation")
		}
		if cueCancelled {
			t.Fatalf("late scoped cancel cancelled unrelated pending cue")
		}
	})

	t.Run("intentional_global_cancel_clears_inbox_confirm_and_cues", func(t *testing.T) {
		now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
		fmtCfg := DefaultAudioFormat()
		sess := newWatchdogTestSession(t, &now, fmtCfg, 64)

		sess.mu.Lock()
		sess.recall.pendingInboxConfirm = &pendingInboxConfirm{Epoch: sess.epoch, UtteranceID: "global_u", AskedAt: now}
		sess.pendingCues = append(sess.pendingCues, cueStreamState{
			PlaybackID: "cue_global",
			Epoch:      sess.epoch,
			Generation: 12,
			LastSeq:    2,
		})
		sess.mu.Unlock()

		// Global cancel (empty PlaybackID) with no active playback clears both
		// and reports settled=false.
		if _, settled, err := sess.HandleSessionCancelWithScope(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: sess.Epoch(),
			Generation: 1, PlaybackID: "", Reason: "user_stop",
		}); err != nil || settled {
			t.Fatalf("global HandleSessionCancelWithScope(idle): settled=%v err=%v", settled, err)
		}

		sess.mu.Lock()
		confirmCleared := sess.recall.pendingInboxConfirm == nil
		cueCancelled := sess.pendingCues[len(sess.pendingCues)-1].Cancelled
		sess.mu.Unlock()
		if !confirmCleared {
			t.Fatalf("intentional global cancel must clear pending Inbox confirmation")
		}
		if !cueCancelled {
			t.Fatalf("intentional global cancel must cancel pending cues")
		}

		// Global cancel with an active playback returns its exact settled scope atomically.
		sess.mu.Lock()
		if err := sess.beginPlaybackWithFramesWithAttemptLocked(PlaybackKindReceipt, nil, "global-active", makeWatchdogPCMFrames(fmtCfg, 3), captionCorrelation{}, "att_global"); err != nil {
			sess.mu.Unlock()
			t.Fatalf("beginPlayback: %v", err)
		}
		sess.mu.Unlock()
		wantScope, ok := sess.ActivePlaybackWatchdogScope()
		if !ok {
			t.Fatalf("expected active watchdog scope")
		}
		gotScope, settled, err := sess.HandleSessionCancelWithScope(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: wantScope.Epoch,
			Generation: wantScope.Generation, PlaybackID: "", Reason: "user_stop",
		})
		if err != nil || !settled || gotScope != wantScope {
			t.Fatalf("global HandleSessionCancelWithScope(active): got (%+v, %v, %v), want (%+v, true, nil)", gotScope, settled, err, wantScope)
		}
	})
}
