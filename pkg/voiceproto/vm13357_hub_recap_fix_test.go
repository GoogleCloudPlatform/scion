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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type vm13357SynthProvider struct {
	*SimProvider
	mu            sync.Mutex
	recapFrames   int
	recapSynthCnt int
	replySynthCnt int
}

func (p *vm13357SynthProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	bpf := format.BytesPerFrame()
	if bpf <= 0 {
		bpf = DefaultAudioFormat().BytesPerFrame()
	}
	p.mu.Lock()
	n := frameCount
	if SynthesisPurposeFromContext(ctx) == SynthesisPurposeCatchupRecap {
		p.recapSynthCnt++
		if p.recapFrames > 0 {
			n = p.recapFrames
		}
	} else {
		p.replySynthCnt++
	}
	p.mu.Unlock()
	if n <= 0 {
		n = 4
	}
	frames := make([][]byte, n)
	for i := range n {
		frames[i] = make([]byte, bpf)
		frames[i][0] = 0x10
		frames[i][1] = 0x01
	}
	return frames, text, nil
}

type vm13357SynthGen struct {
	calls atomic.Int64
	hook  func()
}

func (g *vm13357SynthGen) ProviderName() string { return "synth" }
func (g *vm13357SynthGen) ModelName() string    { return "synth-recap" }
func (g *vm13357SynthGen) Generate(_ context.Context, _ string, _ string, _ int) (string, replyrender.Usage, error) {
	g.calls.Add(1)
	if g.hook != nil {
		g.hook()
	}
	return "Alpha planner selected basil for the window box and mint for the patio pot. Beta planner selected thyme for the border bed and sage for the sunny corner.",
		replyrender.Usage{Provider: "synth", Model: "synth-recap", PromptTokens: 40, OutputTokens: 15, TotalTokens: 55},
		nil
}

func vm13357SyntheticRequests(base time.Time) []IncomingReply {
	return []IncomingReply{
		{
			MessageID:          "req-synth-1",
			SourceKey:          "src-synth-1",
			ReplyToMessageID:   "turn-synth-1",
			SenderAgentID:      "agent-alpha",
			Sender:             "alpha-planner",
			ProjectID:          "proj-synth-id",
			Project:            "proj-synth",
			Summary:            "Basil selected for window box.",
			ParentVerified:     true,
			SensitivityChecked: true,
			Sensitive:          false,
			FrameCount:         4,
			CreatedAt:          base.Add(-4 * time.Minute),
		},
		{
			MessageID:          "req-synth-2",
			SourceKey:          "src-synth-2",
			ReplyToMessageID:   "turn-synth-2",
			SenderAgentID:      "agent-alpha",
			Sender:             "alpha-planner",
			ProjectID:          "proj-synth-id",
			Project:            "proj-synth",
			Summary:            "Mint selected for patio pot.",
			ParentVerified:     true,
			SensitivityChecked: true,
			Sensitive:          false,
			FrameCount:         4,
			CreatedAt:          base.Add(-3 * time.Minute),
		},
		{
			MessageID:          "req-synth-3",
			SourceKey:          "src-synth-3",
			ReplyToMessageID:   "turn-synth-3",
			SenderAgentID:      "agent-beta",
			Sender:             "beta-planner",
			ProjectID:          "proj-synth-id",
			Project:            "proj-synth",
			Summary:            "Thyme selected for border bed.",
			ParentVerified:     true,
			SensitivityChecked: true,
			Sensitive:          false,
			FrameCount:         4,
			CreatedAt:          base.Add(-2 * time.Minute),
		},
		{
			MessageID:          "req-synth-4",
			SourceKey:          "src-synth-4",
			ReplyToMessageID:   "turn-synth-4",
			SenderAgentID:      "agent-beta",
			Sender:             "beta-planner",
			ProjectID:          "proj-synth-id",
			Project:            "proj-synth",
			Summary:            "Sage selected for sunny corner.",
			ParentVerified:     true,
			SensitivityChecked: true,
			Sensitive:          false,
			FrameCount:         4,
			CreatedAt:          base.Add(-1 * time.Minute),
		},
	}
}

type vm13357Harness struct {
	sess          *Session
	prov          *vm13357SynthProvider
	gen           *vm13357SynthGen
	now           time.Time
	claimAcquired atomic.Int64
	claimReleased atomic.Int64
}

func newVM13357Harness(t *testing.T, ext bool, visible, audioReady bool, recapFrames, creditWindow int) *vm13357Harness {
	t.Helper()
	h := &vm13357Harness{
		now:  time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC),
		prov: &vm13357SynthProvider{SimProvider: NewSimProvider(), recapFrames: recapFrames},
		gen:  &vm13357SynthGen{},
	}
	sess := NewSession(h.prov, NewSimDispatcher(nil), SessionConfig{
		SessionID:          "vs_synth_13357",
		UserID:             "user-synth-1",
		IdleTimeout:        10 * time.Minute,
		Clock:              func() time.Time { return h.now },
		CreditWindowFrames: creditWindow,
		FeedCorrelation:    true,
	})
	sess.SetExtSubprotocol(ext)
	sess.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{
		Generator:    h.gen,
		BudgetTokens: 100000,
	}), "user-synth-1", true)
	sess.SetRecapClaimer(func(_ context.Context, ids []string) ([]string, func(), bool) {
		h.claimAcquired.Add(1)
		var once sync.Once
		return ids, func() { once.Do(func() { h.claimReleased.Add(1) }) }, true
	})
	sess.BeginTransportConnect()
	_, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Capabilities:          []string{CapabilityCatchupRecapV1, CapabilityPlayRetryV1, CapabilityProactive, CapabilityAppReadinessV1},
		Visible:               visible,
		AudioReady:            audioReady,
		RequestedCreditWindow: creditWindow,
		Audio:                 DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello failed: %v", err)
	}
	_ = sess.DrainOutboundOrdered()
	h.sess = sess
	return h
}

func startSyntheticRecap(t *testing.T, h *vm13357Harness) (PlaybackStartMessage, int) {
	t.Helper()
	if err := h.sess.DeliverInitialBacklog(context.Background(), vm13357SyntheticRequests(h.now)); err != nil {
		t.Fatalf("DeliverInitialBacklog failed: %v", err)
	}
	var startMsg PlaybackStartMessage
	var frameCount int
	for _, it := range h.sess.DrainOutboundOrdered() {
		if it.Frame != nil {
			frameCount++
		}
		if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupRecap {
			startMsg = pb
		}
	}
	if startMsg.PlaybackID == "" {
		t.Fatalf("expected PlaybackKindCatchupRecap playback.start")
	}
	return startMsg, frameCount
}

func TestVM13357_CatchupRecap_WatchdogPhase2DrainBoundedCleanupAndLateFrameFencing(t *testing.T) {
	h := newVM13357Harness(t, true, true, true, 4, 12)
	recapStart, emittedFrames := startSyntheticRecap(t, h)
	if emittedFrames != 4 {
		t.Fatalf("expected 4 emitted frames, got %d", emittedFrames)
	}

	// Watchdog scope must be visible and bound to live epoch/playback/generation.
	scope, ok := h.sess.ActivePlaybackWatchdogScope()
	if !ok {
		t.Fatalf("expected ActivePlaybackWatchdogScope() == true for active catchup_recap")
	}
	if scope.Epoch != h.sess.Epoch() || scope.PlaybackID != recapStart.PlaybackID || scope.Generation != recapStart.Generation {
		t.Fatalf("unexpected watchdog scope: got %+v, want epoch=%d pb=%s gen=%d", scope, h.sess.Epoch(), recapStart.PlaybackID, recapStart.Generation)
	}

	// Phase 2 deadline: 4 * 20ms (80ms) + 10s drain grace.
	outstanding := 4 * 20 * time.Millisecond
	h.now = h.now.Add(outstanding + PlaybackWatchdogDrainGrace - time.Millisecond)
	if _, _, settled := h.sess.SweepStalePlaybackIfEpochWithScope(h.sess.Epoch()); settled {
		t.Fatalf("watchdog fired 1ms before Phase 2 deadline")
	}

	// Exact deadline: settles once with playback_ack_timeout.
	h.now = h.now.Add(time.Millisecond)
	settledScope, reason, settled := h.sess.SweepStalePlaybackIfEpochWithScope(h.sess.Epoch())
	if !settled || reason != PlaybackWatchdogReasonAckTimeout {
		t.Fatalf("expected Phase 2 watchdog settlement with %q, got settled=%v reason=%q", PlaybackWatchdogReasonAckTimeout, settled, reason)
	}
	if settledScope != scope {
		t.Fatalf("settled scope mismatch: got %+v, want %+v", settledScope, scope)
	}
	if _, stillActive := h.sess.ActivePlaybackWatchdogScope(); stillActive {
		t.Fatalf("expected ActivePlaybackWatchdogScope() == false after cleanup")
	}
	if settled2, _ := h.sess.SweepStalePlayback(); settled2 {
		t.Fatalf("watchdog settlement must be idempotent")
	}
	if h.claimReleased.Load() != 1 {
		t.Fatalf("expected recap claim released once after watchdog cleanup, got %d", h.claimReleased.Load())
	}

	// Verify outbound cleanup frames: playback.end(cancelled) + caption.update(interrupted, text="").
	var sawCancelEnd, sawInterruptedCaption bool
	for _, it := range h.sess.DrainOutboundOrdered() {
		if it.Frame != nil {
			t.Fatalf("expected 0 audio frames emitted during watchdog cleanup")
		}
		if end, ok := it.Message.(PlaybackEndMessage); ok && end.Reason == PlaybackEndCancelled && end.PlaybackID == recapStart.PlaybackID {
			sawCancelEnd = true
		}
		if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.RecapStatus == RecapStatusInterrupted && capMsg.Text == "" && capMsg.Interrupted {
			sawInterruptedCaption = true
		}
	}
	if !sawCancelEnd || !sawInterruptedCaption {
		t.Fatalf("expected cancel playback.end (%v) and interrupted empty caption (%v)", sawCancelEnd, sawInterruptedCaption)
	}

	// Late frame fencing: late progress, completed, interrupted acks and late cancel are all fenced with 0 frames.
	for _, st := range []PlaybackAckStatus{PlaybackAckProgress, PlaybackAckCompleted, PlaybackAckInterrupted} {
		err := h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      h.sess.Epoch(),
			PlaybackID: recapStart.PlaybackID,
			Generation: recapStart.Generation,
			Seq:        3,
			Status:     st,
		})
		if err == nil {
			t.Fatalf("expected late playback.ack(%s) after watchdog cleanup to be rejected", st)
		}
	}
	if _, cancelSettled, err := h.sess.HandleSessionCancelWithScope(SessionCancelMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionCancel,
		Epoch:      h.sess.Epoch(),
		PlaybackID: recapStart.PlaybackID,
		Generation: recapStart.Generation,
		Reason:     "user_stop",
	}); err != nil || cancelSettled {
		t.Fatalf("expected late session.cancel to be fenced (settled=false, err=nil), got settled=%v err=%v", cancelSettled, err)
	}
	for _, it := range h.sess.DrainOutboundOrdered() {
		if it.Frame != nil {
			t.Fatalf("expected 0 late audio frames after watchdog cleanup")
		}
	}

	// Zero played credit and zero recap completion/stop persistence.
	if acks := h.sess.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("expected 0 ReplyAckEvents on silent watchdog cleanup, got %+v", acks)
	}
	if rAcks := h.sess.DrainReplyRecapAcks(); len(rAcks) != 0 {
		t.Fatalf("expected 0 ReplyRecapAckEvents on involuntary watchdog cleanup, got %+v", rAcks)
	}
	for _, id := range []string{"req-synth-1", "req-synth-2", "req-synth-3", "req-synth-4"} {
		rec, ok := h.sess.Reply(id)
		if !ok {
			t.Fatalf("missing reply %s", id)
		}
		if rec.Completed || rec.Recapped || rec.RecapOutcome != "" || rec.PlaybackState != CardPlaybackPending || !rec.AwaitExplicitSelection || !rec.RecapAttempted {
			t.Fatalf("reply %s unexpected state after watchdog cleanup: %+v", id, rec)
		}
	}
}

func TestVM13357_CatchupRecap_WatchdogPhase1SendWindowStallAndPartialProgressZeroCredit(t *testing.T) {
	t.Run("zero_ack_silence_phase1", func(t *testing.T) {
		// 20 frames with creditWindow=8 -> only 8 frames sent, GeneratedSent == false (Phase 1).
		h := newVM13357Harness(t, true, true, true, 20, 8)
		recapStart, emitted := startSyntheticRecap(t, h)
		if emitted != 8 {
			t.Fatalf("expected 8 initial credit-window frames, got %d", emitted)
		}

		// Phase 1 deadline relies strictly on pb.StartedAt + outstanding(8*20ms) + 12s.
		outstanding := 8 * 20 * time.Millisecond
		h.now = h.now.Add(outstanding + PlaybackWatchdogSendWindowGrace - time.Millisecond)
		if settled, _ := h.sess.SweepStalePlayback(); settled {
			t.Fatalf("Phase 1 watchdog fired 1ms before deadline")
		}
		h.now = h.now.Add(time.Millisecond)
		settled, reason := h.sess.SweepStalePlayback()
		if !settled || reason != PlaybackWatchdogReasonSendWindowStalled {
			t.Fatalf("expected Phase 1 settlement (%q), got settled=%v reason=%q", PlaybackWatchdogReasonSendWindowStalled, settled, reason)
		}
		if h.claimReleased.Load() != 1 {
			t.Fatalf("expected recap claim released on Phase 1 cleanup, got %d", h.claimReleased.Load())
		}
		if len(h.sess.DrainReplyAcks()) != 0 || len(h.sess.DrainReplyRecapAcks()) != 0 {
			t.Fatalf("expected zero played and recap credit on Phase 1 silence")
		}
		// Late ack fenced.
		if err := h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: h.sess.Epoch(),
			PlaybackID: recapStart.PlaybackID, Generation: recapStart.Generation,
			Seq: 0, Status: PlaybackAckProgress,
		}); err == nil {
			t.Fatalf("expected late Phase 1 progress ack to be fenced")
		}
	})

	t.Run("partial_progress_ack_reanchors_and_grants_zero_credit", func(t *testing.T) {
		h := newVM13357Harness(t, true, true, true, 20, 8)
		recapStart, _ := startSyntheticRecap(t, h)

		// Premature completion ack on seq=0 must be rejected.
		if err := h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: h.sess.Epoch(),
			PlaybackID: recapStart.PlaybackID, Generation: recapStart.Generation,
			Seq: 0, Status: PlaybackAckCompleted,
		}); err == nil {
			t.Fatalf("expected premature completion ack to be rejected")
		}

		// Partial progress ack at +2s advances credit window by 1 (still 8 outstanding, !GeneratedSent).
		h.now = h.now.Add(2 * time.Second)
		if err := h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: h.sess.Epoch(),
			PlaybackID: recapStart.PlaybackID, Generation: recapStart.Generation,
			Seq: 0, Status: PlaybackAckProgress,
		}); err != nil {
			t.Fatalf("partial progress ack failed: %v", err)
		}
		_ = h.sess.DrainOutboundOrdered()

		// Old deadline (+12.16s from start, i.e., +10.16s from ack) must NOT fire yet.
		outstanding := 8 * 20 * time.Millisecond
		h.now = h.now.Add(outstanding + PlaybackWatchdogSendWindowGrace - time.Millisecond)
		if settled, _ := h.sess.SweepStalePlayback(); settled {
			t.Fatalf("watchdog fired 1ms before re-anchored Phase 1 deadline")
		}

		// Exact re-anchored deadline settles cleanly with zero credit.
		h.now = h.now.Add(time.Millisecond)
		settled, reason := h.sess.SweepStalePlayback()
		if !settled || reason != PlaybackWatchdogReasonSendWindowStalled {
			t.Fatalf("expected re-anchored Phase 1 settlement, got settled=%v reason=%q", settled, reason)
		}
		if len(h.sess.DrainReplyAcks()) != 0 || len(h.sess.DrainReplyRecapAcks()) != 0 {
			t.Fatalf("expected zero played and recap credit after partial progress stall")
		}
		for _, id := range []string{"req-synth-1", "req-synth-2", "req-synth-3", "req-synth-4"} {
			if rec, _ := h.sess.Reply(id); rec.Completed || rec.Recapped {
				t.Fatalf("reply %s must not receive credit after partial progress stall: %+v", id, rec)
			}
		}
	})
}

func TestVM13357_CatchupRecap_ExplicitStopVsWatchdogInterruptionDistinction(t *testing.T) {
	t.Run("explicit_stop_persists_stopped_and_keeps_caption", func(t *testing.T) {
		h := newVM13357Harness(t, true, true, true, 4, 12)
		recapStart, _ := startSyntheticRecap(t, h)

		scope, settled, err := h.sess.HandleSessionCancelWithScope(SessionCancelMessage{
			V:          ProtocolVersion,
			Type:       TypeSessionCancel,
			Epoch:      h.sess.Epoch(),
			PlaybackID: recapStart.PlaybackID,
			Generation: recapStart.Generation,
			Reason:     "recap_explicit_stop",
		})
		if err != nil || !settled {
			t.Fatalf("explicit stop failed: settled=%v err=%v", settled, err)
		}
		if scope.Epoch != h.sess.Epoch() || scope.PlaybackID != recapStart.PlaybackID {
			t.Fatalf("unexpected explicit stop scope: %+v", scope)
		}

		var sawStoppedCaption bool
		for _, it := range h.sess.DrainOutboundOrdered() {
			if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.RecapStatus == RecapStatusStopped && capMsg.Text != "" && len(capMsg.MessageIDs) == 4 {
				sawStoppedCaption = true
			}
		}
		if !sawStoppedCaption {
			t.Fatalf("expected caption.update(recap_status=stopped) with non-empty text and 4 message_ids")
		}
		rAcks := h.sess.DrainReplyRecapAcks()
		if len(rAcks) != 1 || rAcks[0].Outcome != RecapOutcomeStopped || len(rAcks[0].MessageIDs) != 4 {
			t.Fatalf("expected 1 RecapOutcomeStopped ack for 4 IDs, got %+v", rAcks)
		}
		if len(h.sess.DrainReplyAcks()) != 0 {
			t.Fatalf("explicit stop must grant 0 reply played credit")
		}
		for _, id := range []string{"req-synth-1", "req-synth-2", "req-synth-3", "req-synth-4"} {
			rec, _ := h.sess.Reply(id)
			if rec.Completed || !rec.Recapped || rec.RecapOutcome != RecapOutcomeStopped {
				t.Fatalf("reply %s expected Completed=false, Recapped=true, Outcome=stopped; got %+v", id, rec)
			}
		}
	})

	t.Run("watchdog_interruption_clears_caption_and_skips_recap_ack", func(t *testing.T) {
		h := newVM13357Harness(t, true, true, true, 4, 12)
		_, _ = startSyntheticRecap(t, h)

		h.now = h.now.Add(4*20*time.Millisecond + PlaybackWatchdogDrainGrace)
		settled, reason := h.sess.SweepStalePlayback()
		if !settled || reason != PlaybackWatchdogReasonAckTimeout {
			t.Fatalf("expected watchdog settlement, got settled=%v reason=%q", settled, reason)
		}

		var sawInterruptedEmpty bool
		for _, it := range h.sess.DrainOutboundOrdered() {
			if capMsg, ok := it.Message.(CaptionUpdateMessage); ok && capMsg.RecapStatus == RecapStatusInterrupted && capMsg.Text == "" && len(capMsg.MessageIDs) == 0 {
				sawInterruptedEmpty = true
			}
		}
		if !sawInterruptedEmpty {
			t.Fatalf("expected caption.update(recap_status=interrupted, text=\"\", message_ids=nil)")
		}
		if rAcks := h.sess.DrainReplyRecapAcks(); len(rAcks) != 0 {
			t.Fatalf("watchdog interruption must not persist ReplyRecapAckEvent, got %+v", rAcks)
		}
		for _, id := range []string{"req-synth-1", "req-synth-2", "req-synth-3", "req-synth-4"} {
			rec, _ := h.sess.Reply(id)
			if rec.Completed || rec.Recapped || rec.RecapOutcome != "" {
				t.Fatalf("reply %s expected Completed=false, Recapped=false, Outcome=\"\"; got %+v", id, rec)
			}
		}
	})
}

func TestVM13357_CatchupRecap_UserInitiatedRetrySucceedsAfterWatchdogCleanup(t *testing.T) {
	h := newVM13357Harness(t, true, true, true, 4, 12)
	recapStart, _ := startSyntheticRecap(t, h)

	// Stall and settle via Hub watchdog.
	h.now = h.now.Add(4*20*time.Millisecond + PlaybackWatchdogDrainGrace)
	if settled, _ := h.sess.SweepStalePlayback(); !settled {
		t.Fatalf("expected watchdog cleanup")
	}
	_ = h.sess.DrainOutboundOrdered()

	// User initiates one explicit retry on req-synth-1 via card.action(selected).
	admitted, err := h.sess.AdmitCardAction(CardActionMessage{
		V:         ProtocolVersion,
		Type:      TypeCardAction,
		Epoch:     h.sess.Epoch(),
		MessageID: "req-synth-1",
		Action:    CardActionSelected,
		AttemptID: "att_retry_1",
	})
	if err != nil || !admitted {
		t.Fatalf("AdmitCardAction retry failed: admitted=%v err=%v", admitted, err)
	}
	h.sess.RunPendingCardPlay(context.Background(), nil, nil)

	var retryStart PlaybackStartMessage
	var retryFrames int
	for _, it := range h.sess.DrainOutboundOrdered() {
		if it.Frame != nil {
			retryFrames++
		}
		if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
			retryStart = pb
		}
	}
	if retryStart.PlaybackID == "" || retryStart.Generation <= recapStart.Generation || retryStart.AttemptID != "att_retry_1" {
		t.Fatalf("unexpected retry playback.start: %+v (old gen=%d)", retryStart, recapStart.Generation)
	}
	if retryFrames != retryStart.TotalFrames || retryFrames <= 0 {
		t.Fatalf("expected full retry frames=%d, got %d", retryStart.TotalFrames, retryFrames)
	}

	// Complete the user-initiated retry.
	if err := h.sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V:          ProtocolVersion,
		Type:       TypePlaybackAck,
		Epoch:      h.sess.Epoch(),
		PlaybackID: retryStart.PlaybackID,
		Generation: retryStart.Generation,
		Seq:        int64(retryStart.TotalFrames - 1),
		Status:     PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("retry completion ack failed: %v", err)
	}

	replyAcks := h.sess.DrainReplyAcks()
	if len(replyAcks) != 1 || replyAcks[0].MessageID != "req-synth-1" || replyAcks[0].Action != ReplyAckCompleted {
		t.Fatalf("expected exactly 1 ReplyAckCompleted for req-synth-1, got %+v", replyAcks)
	}
	if rec, _ := h.sess.Reply("req-synth-1"); !rec.Completed {
		t.Fatalf("expected req-synth-1 Completed=true after retry")
	}
	for _, id := range []string{"req-synth-2", "req-synth-3", "req-synth-4"} {
		if rec, _ := h.sess.Reply(id); rec.Completed {
			t.Fatalf("unselected reply %s must remain unplayed", id)
		}
	}
}

func TestVM13357_CatchupRecap_REPRO3B_BackgroundAudioAndPlaybackGatePolicy(t *testing.T) {
	t.Run("playback_gate_closed_on_passive_audio_not_ready_preserves_cards", func(t *testing.T) {
		// Mirrors Hub playbackLeaseController.InitOnHello refusing passive lease
		// when extNegotiated && !claimPlayback && !audioReady.
		h := newVM13357Harness(t, true, true, false, 4, 12)
		h.sess.SetPlaybackGate(func(context.Context) bool { return false })
		if err := h.sess.DeliverInitialBacklog(context.Background(), vm13357SyntheticRequests(h.now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		var cardCount int
		for _, it := range h.sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("expected 0 audio frames when playbackGate is closed")
			}
			if pb, ok := it.Message.(PlaybackStartMessage); ok {
				t.Fatalf("expected 0 playback.start when playbackGate is closed, got %+v", pb)
			}
			if _, ok := it.Message.(ReplyCardMessage); ok {
				cardCount++
			}
		}
		if cardCount != 4 {
			t.Fatalf("expected 4 visible reply.card messages preserved, got %d", cardCount)
		}
		if h.gen.calls.Load() != 0 || h.claimAcquired.Load() != 0 {
			t.Fatalf("expected 0 renderer/claim calls when playbackGate is closed, got gen=%d claim=%d", h.gen.calls.Load(), h.claimAcquired.Load())
		}
	})

	t.Run("open_gate_with_audio_not_ready_still_bounded_by_watchdog", func(t *testing.T) {
		// When playbackGate is absent/open (e.g. claim_playback=true with a
		// suspended browser AudioContext or unit-test session without lease),
		// catchup_recap is still bounded by REPRO-3A's Hub watchdog and grants 0 credit.
		h := newVM13357Harness(t, true, true, false, 4, 12)
		recapStart, emitted := startSyntheticRecap(t, h)
		if emitted != 4 {
			t.Fatalf("expected 4 frames when gate is open, got %d", emitted)
		}
		scope, ok := h.sess.ActivePlaybackWatchdogScope()
		if !ok || scope.Epoch != h.sess.Epoch() || scope.PlaybackID != recapStart.PlaybackID {
			t.Fatalf("expected valid watchdog scope, got ok=%v scope=%+v", ok, scope)
		}
		h.now = h.now.Add(4*20*time.Millisecond + PlaybackWatchdogDrainGrace)
		settled, reason := h.sess.SweepStalePlayback()
		if !settled || reason != PlaybackWatchdogReasonAckTimeout {
			t.Fatalf("expected bounded watchdog settlement, got settled=%v reason=%q", settled, reason)
		}
		if len(h.sess.DrainReplyAcks()) != 0 || len(h.sess.DrainReplyRecapAcks()) != 0 {
			t.Fatalf("expected 0 played/recap credit after watchdog cleanup")
		}
	})

	t.Run("ext_background_active_audio_output_preserved", func(t *testing.T) {
		// Background tab (Visible=false, PresenceBackground) with an active audio output (AudioReady=true):
		// intentional background audio policy MUST still allow catchup_recap playback.
		h := newVM13357Harness(t, true, false, true, 4, 12)
		visFalse := false
		audTrue := true
		if err := h.sess.HandleActivityUpdate(context.Background(), ActivityUpdateMessage{
			V:          ProtocolVersion,
			Type:       TypeActivityUpdate,
			Epoch:      h.sess.Epoch(),
			Presence:   PresenceBackground,
			ActiveView: "chat",
			Visible:    &visFalse,
			AudioReady: &audTrue,
		}); err != nil {
			t.Fatalf("HandleActivityUpdate(background): %v", err)
		}
		_ = h.sess.DrainOutboundOrdered()

		recapStart, emitted := startSyntheticRecap(t, h)
		if emitted != 4 {
			t.Fatalf("expected 4 background recap frames on active audio output, got %d", emitted)
		}
		scope, ok := h.sess.ActivePlaybackWatchdogScope()
		if !ok || scope.Epoch != h.sess.Epoch() || scope.PlaybackID != recapStart.PlaybackID {
			t.Fatalf("expected valid watchdog scope on background recap, got ok=%v scope=%+v", ok, scope)
		}
	})
}
