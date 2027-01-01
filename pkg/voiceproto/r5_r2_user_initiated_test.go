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

type r5R2TranscriptProvider struct {
	*SimProvider
}

func (p r5R2TranscriptProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	return frames, text, err
}

func TestR5R2_PlaybackStartUserInitiatedSignal(t *testing.T) {
	now := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)

	newTestSess := func(t *testing.T, ext bool) *Session {
		t.Helper()
		prov := r5R2TranscriptProvider{SimProvider: NewSimProvider()}
		sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{
			SessionID:          "vs_r5r2_sig",
			UserID:             "u_r5r2",
			IdleTimeout:        10 * time.Minute,
			Clock:              func() time.Time { return now },
			CreditWindowFrames: 12,
		})
		sess.SetExtSubprotocol(ext)
		gen := &replyrender.FakeGenerator{
			Provider: "gemini",
			Model:    "synth-model",
			Response: "Alpha says build passed and beta says lint passed.",
		}
		sess.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{
			Generator:    gen,
			BudgetTokens: 10000,
		}), "u_r5r2", true)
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
		return sess
	}

	findStart := func(items []OutboundItem, kind PlaybackKind) (PlaybackStartMessage, bool) {
		for _, it := range items {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == kind {
				return pb, true
			}
		}
		return PlaybackStartMessage{}, false
	}

	t.Run("ext_automatic_reply_omits_user_initiated_and_manual_reply_sets_true", func(t *testing.T) {
		sess := newTestSess(t, true)
		admitted, err := sess.AdmitDelayedReply(IncomingReply{
			MessageID:          "msg-1",
			SourceKey:          "message:msg-1",
			Sender:             "alpha",
			SenderAgentID:      "ag-alpha",
			Project:            "proj-one",
			Summary:            "Build passed.",
			FrameCount:         2,
			ParentVerified:     true,
			SensitivityChecked: true,
		})
		if err != nil || !admitted {
			t.Fatalf("AdmitDelayedReply: admitted=%v err=%v", admitted, err)
		}
		sess.RunPendingReplyPlay(context.Background(), nil, nil)
		autoPB, ok := findStart(sess.DrainOutboundOrdered(), PlaybackKindReply)
		if !ok {
			t.Fatalf("expected automatic PlaybackKindReply start")
		}
		if autoPB.UserInitiated {
			t.Fatalf("automatic reply must NOT set UserInitiated=true")
		}
		rawAuto, _ := json.Marshal(autoPB)
		if json.Valid(rawAuto) {
			var m map[string]any
			_ = json.Unmarshal(rawAuto, &m)
			if _, exists := m["user_initiated"]; exists {
				t.Fatalf("automatic reply JSON must omit user_initiated, got %s", string(rawAuto))
			}
		}

		// Complete automatic playback, then run manual card Play.
		_ = sess.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck,
			Epoch: autoPB.Epoch, PlaybackID: autoPB.PlaybackID,
			Generation: autoPB.Generation, Seq: int64(autoPB.TotalFrames - 1),
			Status: PlaybackAckCompleted,
		})
		_ = sess.DrainOutboundOrdered()

		err = sess.HandleCardAction(context.Background(), CardActionMessage{
			V: ProtocolVersion, Type: TypeCardAction,
			Epoch: autoPB.Epoch, MessageID: "msg-1",
			Action: CardActionSelected, AttemptID: "att_m1",
		})
		if err != nil {
			t.Fatalf("HandleCardAction: %v", err)
		}
		sess.RunPendingCardPlay(context.Background(), nil, nil)
		manPB, ok := findStart(sess.DrainOutboundOrdered(), PlaybackKindReply)
		if !ok {
			t.Fatalf("expected manual PlaybackKindReply start")
		}
		if !manPB.UserInitiated {
			t.Fatalf("manual reply on ext subprotocol MUST set UserInitiated=true")
		}
	})

	t.Run("ext_eligible_automatic_recap_omits_user_initiated_and_foreground_recap_sets_true", func(t *testing.T) {
		// 1. Eligible automatic recap actually emits playback.start(catchup_recap) with user_initiated ABSENT.
		autoSess := newTestSess(t, true)
		backlog := []IncomingReply{
			{
				MessageID: "msg-r1", SourceKey: "message:msg-r1",
				Sender: "alpha", SenderAgentID: "ag-alpha", Project: "proj-one",
				Summary: "Build passed.", FrameCount: 2,
				ParentVerified: true, SensitivityChecked: true,
				CreatedAt: now.Add(-2 * time.Minute),
			},
			{
				MessageID: "msg-r2", SourceKey: "message:msg-r2",
				Sender: "beta", SenderAgentID: "ag-beta", Project: "proj-two",
				Summary: "Lint passed.", FrameCount: 2,
				ParentVerified: true, SensitivityChecked: true,
				CreatedAt: now.Add(-1 * time.Minute),
			},
		}
		autoSess.SetAutoPlaybackGate(func(context.Context) bool { return true })
		if err := autoSess.DeliverInitialBacklog(context.Background(), backlog); err != nil {
			t.Fatalf("DeliverInitialBacklog (eligible): %v", err)
		}
		autoRecapPB, ok := findStart(autoSess.DrainOutboundOrdered(), PlaybackKindCatchupRecap)
		if !ok {
			t.Fatalf("expected eligible automatic PlaybackKindCatchupRecap start")
		}
		if autoRecapPB.UserInitiated {
			t.Fatalf("eligible automatic catchup_recap must NOT set UserInitiated=true")
		}
		rawAutoRecap, err := json.Marshal(autoRecapPB)
		if err != nil {
			t.Fatalf("json.Marshal(autoRecapPB): %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(rawAutoRecap, &m); err != nil {
			t.Fatalf("json.Unmarshal(autoRecapPB): %v", err)
		}
		if _, exists := m["user_initiated"]; exists {
			t.Fatalf("eligible automatic catchup_recap JSON must omit user_initiated, got %s", string(rawAutoRecap))
		}

		// 2. Denied automatic recap emits 0 starts; foreground recap bypasses gate AND sets UserInitiated=true.
		fgSess := newTestSess(t, true)
		fgSess.SetAutoPlaybackGate(func(context.Context) bool { return false })
		if err := fgSess.DeliverInitialBacklog(context.Background(), backlog); err != nil {
			t.Fatalf("DeliverInitialBacklog (denied): %v", err)
		}
		if _, ok := findStart(fgSess.DrainOutboundOrdered(), PlaybackKindCatchupRecap); ok {
			t.Fatalf("denied automatic recap must not emit playback.start")
		}

		fgSess.mu.Lock()
		fgSess.startForegroundGroupedCatchupLocked(context.Background())
		fgSess.mu.Unlock()
		fgPB, ok := findStart(fgSess.DrainOutboundOrdered(), PlaybackKindCatchupRecap)
		if !ok {
			t.Fatalf("expected foreground PlaybackKindCatchupRecap start")
		}
		if !fgPB.UserInitiated {
			t.Fatalf("foreground catchup_recap on ext subprotocol MUST set UserInitiated=true")
		}
	})

	t.Run("legacy_non_ext_v1_omits_user_initiated_even_on_manual_play", func(t *testing.T) {
		sess := newTestSess(t, false)
		_, _ = sess.AdmitDelayedReply(IncomingReply{
			MessageID: "msg-v1", SourceKey: "message:msg-v1",
			Sender: "alpha", SenderAgentID: "ag-alpha", Project: "proj-one",
			Summary: "Build passed.", FrameCount: 2,
			ParentVerified: true, SensitivityChecked: true,
		})
		sess.mu.Lock()
		sess.playReplyWithOptionsLocked(context.Background(), sess.replies["msg-v1"], "", "", true, "")
		sess.mu.Unlock()
		pb, ok := findStart(sess.DrainOutboundOrdered(), PlaybackKindReply)
		if !ok {
			t.Fatalf("expected manual PlaybackKindReply start on legacy v1")
		}
		if pb.UserInitiated {
			t.Fatalf("legacy non-ext v1 must omit UserInitiated")
		}
	})
}

func newR5R2GateTestSession(t *testing.T, sessionID string) *Session {
	t.Helper()
	now := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	prov := r5R2TranscriptProvider{SimProvider: NewSimProvider()}
	sess := NewSession(prov, NewSimDispatcher(nil), SessionConfig{
		SessionID:          sessionID,
		UserID:             "u_r5r2",
		IdleTimeout:        10 * time.Minute,
		Clock:              func() time.Time { return now },
		CreditWindowFrames: 12,
	})
	sess.SetExtSubprotocol(true)
	gen := &replyrender.FakeGenerator{
		Provider: "gemini",
		Model:    "synth-model",
		Response: "Build passed.",
	}
	sess.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{
		Generator:    gen,
		BudgetTokens: 10000,
	}), "u_r5r2", true)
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
	return sess
}

func TestR5R2_MaybeStartNextPendingReply_SkipsGateWhenEmpty(t *testing.T) {
	sess := newR5R2GateTestSession(t, "vs_r5r2_empty_gate")

	var gateCalls atomic.Int32
	sess.SetAutoPlaybackGate(func(context.Context) bool {
		gateCalls.Add(1)
		return false
	})

	// Empty queue and no return cue: gate must not be called.
	sess.mu.Lock()
	sess.maybeStartNextPendingReplyLocked(context.Background())
	sess.mu.Unlock()
	if got := gateCalls.Load(); got != 0 {
		t.Fatalf("expected 0 autoPlaybackGate calls on empty queue, got %d", got)
	}

	// Pending return cue: gate must be called once.
	sess.mu.Lock()
	sess.returnCuePending = true
	sess.maybeStartNextPendingReplyLocked(context.Background())
	sess.returnCuePending = false
	sess.mu.Unlock()
	if got := gateCalls.Load(); got != 1 {
		t.Fatalf("expected 1 autoPlaybackGate call when returnCuePending=true, got %d", got)
	}

	// Playable pending reply: gate must be called.
	_, _ = sess.admitDelayedReply(IncomingReply{
		MessageID: "msg-empty-check", SourceKey: "message:msg-empty-check",
		Sender: "alpha", SenderAgentID: "ag-alpha", Project: "proj-one",
		Summary: "Ready.", FrameCount: 2,
		ParentVerified: true, SensitivityChecked: true,
	}, false)
	sess.mu.Lock()
	sess.pendingReplyPlay = nil
	sess.replies["msg-empty-check"].AwaitExplicitSelection = false
	sess.maybeStartNextPendingReplyLocked(context.Background())
	sess.mu.Unlock()
	if got := gateCalls.Load(); got != 2 {
		t.Fatalf("expected 2 autoPlaybackGate calls with playable reply, got %d", got)
	}
}

func TestR5R2_PlayReplyGateDenied_PreservesConcurrentStateAndNormalDenial(t *testing.T) {
	newSessWithReply := func(t *testing.T, msgID string, initialState CardPlaybackState) (*Session, *ReplyRecord) {
		t.Helper()
		sess := newR5R2GateTestSession(t, "vs_r5r2_conc_"+msgID)
		_, _ = sess.AdmitDelayedReply(IncomingReply{
			MessageID: msgID, SourceKey: "message:" + msgID,
			Sender: "alpha", SenderAgentID: "ag-alpha", Project: "proj-one",
			Summary: "Build passed.", FrameCount: 2,
			ParentVerified: true, SensitivityChecked: true,
		})
		sess.mu.Lock()
		rec := sess.replies[msgID]
		rec.PlaybackState = initialState
		sess.mu.Unlock()
		return sess, rec
	}

	t.Run("normal_denial_sets_pending_and_await_explicit_for_pending_and_queued", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			state CardPlaybackState
		}{
			{name: "from_pending", state: CardPlaybackPending},
			{name: "from_queued", state: CardPlaybackQueued},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sess, rec := newSessWithReply(t, "msg-norm-"+tc.name, tc.state)
				sess.SetAutoPlaybackGate(func(context.Context) bool { return false })
				sess.mu.Lock()
				sess.playReplyWithOptionsLocked(context.Background(), rec, "", "", false, "")
				gotState := rec.PlaybackState
				gotAwait := rec.AwaitExplicitSelection
				sess.mu.Unlock()
				if gotState != CardPlaybackPending {
					t.Fatalf("expected CardPlaybackPending after denial, got %q", gotState)
				}
				if !gotAwait {
					t.Fatalf("expected AwaitExplicitSelection=true after denial")
				}
			})
		}
	})

	t.Run("pre_synth_concurrent_manual_play_not_clobbered", func(t *testing.T) {
		sess, rec := newSessWithReply(t, "msg-pre-conc", CardPlaybackQueued)
		sess.SetAutoPlaybackGate(func(context.Context) bool {
			// Simulate concurrent manual play advancing state while s.mu is unlocked.
			sess.mu.Lock()
			rec.PlaybackState = CardPlaybackPlaying
			sess.activeCardPlay = &PendingCardPlay{MessageID: rec.MessageID}
			sess.mu.Unlock()
			return false
		})
		sess.mu.Lock()
		sess.playReplyWithOptionsLocked(context.Background(), rec, "", "", false, "")
		gotState := rec.PlaybackState
		gotAwait := rec.AwaitExplicitSelection
		sess.mu.Unlock()
		if gotState != CardPlaybackPlaying {
			t.Fatalf("concurrent manual play state clobbered: got %q, want %q", gotState, CardPlaybackPlaying)
		}
		if gotAwait {
			t.Fatalf("concurrent manual play must not have AwaitExplicitSelection set to true")
		}
	})

	t.Run("post_synth_concurrent_manual_play_not_clobbered", func(t *testing.T) {
		sess, rec := newSessWithReply(t, "msg-post-conc", CardPlaybackQueued)
		var calls atomic.Int32
		sess.SetAutoPlaybackGate(func(context.Context) bool {
			if calls.Add(1) == 1 {
				return true // allow pre-synth
			}
			// Post-synth pre-emit gate: simulate concurrent manual play while unlocked.
			sess.mu.Lock()
			rec.PlaybackState = CardPlaybackPlaying
			sess.activeCardPlay = &PendingCardPlay{MessageID: rec.MessageID}
			sess.mu.Unlock()
			return false
		})
		sess.mu.Lock()
		sess.playReplyWithOptionsLocked(context.Background(), rec, "", "", false, "")
		gotState := rec.PlaybackState
		gotAwait := rec.AwaitExplicitSelection
		sess.mu.Unlock()
		if calls.Load() != 2 {
			t.Fatalf("expected 2 gate calls (pre-synth + post-synth), got %d", calls.Load())
		}
		if gotState != CardPlaybackPlaying {
			t.Fatalf("concurrent manual play state clobbered post-synth: got %q, want %q", gotState, CardPlaybackPlaying)
		}
		if gotAwait {
			t.Fatalf("concurrent manual play must not have AwaitExplicitSelection set to true post-synth")
		}
	})
}
