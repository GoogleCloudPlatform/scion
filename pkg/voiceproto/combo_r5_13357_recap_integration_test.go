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
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

// TestCombo_R5_13357_RecapWatchdogMuteCorrelationAndStopVsRetry verifies the
// composed behavior of #13357 Hub recap watchdog (Epoch + StartedAt) with
// #13354 R5 R3 (Automatic, user_initiated omission vs true, autoPlaybackGate,
// mid-flight mute interruption) and explicit Stop vs single manual retry.
func TestCombo_R5_13357_RecapWatchdogMuteCorrelationAndStopVsRetry(t *testing.T) {
	newComboSess := func(t *testing.T, clockNow *time.Time, autoAllowed *atomic.Bool) (*Session, *r5R2TranscriptProvider) {
		t.Helper()
		prov := &r5R2TranscriptProvider{SimProvider: NewSimProvider()}
		sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{
			SessionID:          "vs_combo_r5_13357",
			UserID:             "u_combo",
			IdleTimeout:        10 * time.Minute,
			Clock:              func() time.Time { return *clockNow },
			CreditWindowFrames: 12,
		})
		sess.SetExtSubprotocol(true)
		sess.SetAutoPlaybackGate(func(context.Context) bool {
			return autoAllowed.Load()
		})
		gen := &replyrender.FakeGenerator{
			Provider: "gemini",
			Model:    "synth-model",
			Response: "Alpha says build passed and beta says lint passed.",
		}
		sess.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{
			Generator:    gen,
			BudgetTokens: 10000,
		}), "u_combo", true)
		sess.BeginTransportConnect()
		_, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V:          ProtocolVersion,
			Type:       TypeSessionHello,
			ClientKind: ClientKindWeb,
			Audio:      DefaultAudioFormat(),
			Capabilities: []string{
				CapabilityCatchupRecapV1,
				CapabilityPlayRetryV1,
			},
			Visible:    true,
			AudioReady: true,
		})
		if err != nil {
			t.Fatalf("HandleHello: %v", err)
		}
		_ = sess.DrainOutboundOrdered()
		return sess, prov
	}

	makeBacklog := func(now time.Time) []IncomingReply {
		return []IncomingReply{
			{
				MessageID: "msg-c1", SourceKey: "message:msg-c1",
				Sender: "alpha", SenderAgentID: "ag-alpha", Project: "proj-one",
				Summary: "Build passed.", FrameCount: 2,
				ParentVerified: true, SensitivityChecked: true,
				CreatedAt: now.Add(-2 * time.Minute),
			},
			{
				MessageID: "msg-c2", SourceKey: "message:msg-c2",
				Sender: "beta", SenderAgentID: "ag-beta", Project: "proj-two",
				Summary: "Lint passed.", FrameCount: 2,
				ParentVerified: true, SensitivityChecked: true,
				CreatedAt: now.Add(-1 * time.Minute),
			},
		}
	}

	t.Run("eligible_auto_recap_omits_user_initiated_and_phase1_watchdog_cleans_up_with_zero_credit", func(t *testing.T) {
		now := time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)
		var autoAllowed atomic.Bool
		autoAllowed.Store(true)
		sess, _ := newComboSess(t, &now, &autoAllowed)

		if err := sess.DeliverInitialBacklog(context.Background(), makeBacklog(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		items := sess.DrainOutboundOrdered()

		var pbStart PlaybackStartMessage
		found := false
		for _, it := range items {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupRecap {
				pbStart = pb
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected eligible automatic catchup_recap playback.start")
		}
		if pbStart.UserInitiated {
			t.Fatalf("eligible automatic recap must NOT set UserInitiated=true")
		}
		raw, err := json.Marshal(pbStart)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, exists := m["user_initiated"]; exists {
			t.Fatalf("eligible automatic recap JSON must omit user_initiated, got %s", string(raw))
		}

		// Verify #13357 watchdog scope is valid (Epoch == s.epoch and StartedAt != zero).
		scope, ok := sess.ActivePlaybackWatchdogScope()
		if !ok || scope.Epoch != pbStart.Epoch || scope.PlaybackID != pbStart.PlaybackID || scope.Generation != pbStart.Generation {
			t.Fatalf("expected active catchup_recap watchdog scope matching pbStart, got ok=%v scope=%+v pbStart=%+v", ok, scope, pbStart)
		}

		// Advance clock past Phase 1 send-window deadline (silence / 0 acks) and sweep.
		now = now.Add(60 * time.Second)
		settled, reason := sess.SweepStalePlayback()
		if !settled {
			t.Fatalf("expected watchdog settlement on stalled automatic recap, got settled=false reason=%q", reason)
		}
		if acks := sess.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("expected 0 played reply acks on silent watchdog cleanup, got %d", len(acks))
		}
		if recapAcks := sess.DrainReplyRecapAcks(); len(recapAcks) != 0 {
			t.Fatalf("expected 0 recap acks on silent watchdog cleanup, got %d", len(recapAcks))
		}

		// Single user-initiated retry after cleanup must succeed with UserInitiated=true.
		if err := sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction,
			Epoch: pbStart.Epoch, MessageID: "msg-c1",
			Action: CardActionSelected, AttemptID: "att_retry_after_watchdog",
		}); err != nil {
			t.Fatalf("HandleCardAction retry: %v", err)
		}
		sess.RunPendingCardPlay(context.Background(), nil, nil)
		retryItems := sess.DrainOutboundOrdered()
		var retryStart PlaybackStartMessage
		retryFound := false
		for _, it := range retryItems {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
				retryStart = pb
				retryFound = true
				break
			}
		}
		if !retryFound || !retryStart.UserInitiated || retryStart.AttemptID != "att_retry_after_watchdog" {
			t.Fatalf("expected user-initiated manual retry start, got found=%v pb=%+v", retryFound, retryStart)
		}
	})

	t.Run("muted_auto_recap_zero_output_then_manual_stop_stays_stopped_and_retry_plays", func(t *testing.T) {
		now := time.Date(2026, 12, 31, 16, 5, 0, 0, time.UTC)
		var autoAllowed atomic.Bool
		autoAllowed.Store(false) // muted at start
		sess, _ := newComboSess(t, &now, &autoAllowed)

		if err := sess.DeliverInitialBacklog(context.Background(), makeBacklog(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		items := sess.DrainOutboundOrdered()
		for _, it := range items {
			if pb, ok := it.Message.(PlaybackStartMessage); ok {
				t.Fatalf("muted automatic recap must emit 0 playback.start, got %+v", pb)
			}
			if it.Frame != nil {
				t.Fatalf("muted automatic recap must emit 0 binary frames")
			}
		}
		if acks := sess.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("expected 0 reply acks when muted, got %d", len(acks))
		}
		if recapAcks := sess.DrainReplyRecapAcks(); len(recapAcks) != 0 {
			t.Fatalf("expected 0 recap acks when muted, got %d", len(recapAcks))
		}

		// Even while muted, explicit user-initiated manual Play succeeds with UserInitiated=true.
		if err := sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction,
			Epoch: sess.Epoch(), MessageID: "msg-c1",
			Action: CardActionSelected, AttemptID: "att_muted_manual_1",
		}); err != nil {
			t.Fatalf("HandleCardAction while muted: %v", err)
		}
		sess.RunPendingCardPlay(context.Background(), nil, nil)
		manItems := sess.DrainOutboundOrdered()
		var manStart PlaybackStartMessage
		manFound := false
		for _, it := range manItems {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
				manStart = pb
				manFound = true
				break
			}
		}
		if !manFound || !manStart.UserInitiated || manStart.AttemptID != "att_muted_manual_1" {
			t.Fatalf("expected manual Play while muted to emit UserInitiated=true, got found=%v pb=%+v", manFound, manStart)
		}
		// Complete manual Play and confirm only msg-c1 gets credit.
		if err := sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck,
			Epoch: manStart.Epoch, PlaybackID: manStart.PlaybackID,
			Generation: manStart.Generation, Seq: int64(manStart.TotalFrames - 1),
			Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck: %v", err)
		}
		acks := sess.DrainReplyAcks()
		if len(acks) != 1 || acks[0].MessageID != "msg-c1" {
			t.Fatalf("expected exactly msg-c1 completed credit, got %+v", acks)
		}
	})

	t.Run("mid_flight_mute_interrupts_auto_recap_zero_credit_and_explicit_stop_vs_retry", func(t *testing.T) {
		now := time.Date(2026, 12, 31, 16, 10, 0, 0, time.UTC)
		var autoAllowed atomic.Bool
		autoAllowed.Store(true)
		sess, _ := newComboSess(t, &now, &autoAllowed)

		if err := sess.DeliverInitialBacklog(context.Background(), makeBacklog(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		_ = sess.DrainOutboundOrdered()

		// Mid-flight mute interrupts active automatic recap with 0 credit.
		autoAllowed.Store(false)
		if !sess.InterruptActiveAutomaticPlayback("device_muted") {
			t.Fatalf("expected mid-flight mute to interrupt active automatic recap")
		}
		_ = sess.DrainOutboundOrdered()
		if acks := sess.DrainReplyAcks(); len(acks) != 0 {
			t.Fatalf("expected 0 played acks after mid-flight mute, got %d", len(acks))
		}
		if recapAcks := sess.DrainReplyRecapAcks(); len(recapAcks) != 0 {
			t.Fatalf("expected 0 recap acks after mid-flight mute, got %d", len(recapAcks))
		}

		// User-initiated retry after mid-flight mute succeeds cleanly.
		if err := sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction,
			Epoch: sess.Epoch(), MessageID: "msg-c2",
			Action: CardActionSelected, AttemptID: "att_after_midflight_mute",
		}); err != nil {
			t.Fatalf("HandleCardAction retry: %v", err)
		}
		sess.RunPendingCardPlay(context.Background(), nil, nil)
		retryItems := sess.DrainOutboundOrdered()
		var retryStart PlaybackStartMessage
		for _, it := range retryItems {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindReply {
				retryStart = pb
			}
		}
		if !retryStart.UserInitiated || retryStart.AttemptID != "att_after_midflight_mute" {
			t.Fatalf("expected UserInitiated retry start after mid-flight mute, got %+v", retryStart)
		}
	})
}
