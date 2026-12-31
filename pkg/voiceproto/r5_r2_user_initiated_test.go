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
