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
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

type linkedRecapTestProvider struct {
	*SimProvider

	mu                 sync.Mutex
	realtimeRecapCalls int
	ttsCalls           int
	lastTTSPurpose     SynthesisPurpose
	lastTTSText        string
	ttsTranscriptFn    func(approved string) string
	ttsErr             error
	ttsHook            func(ctx context.Context)
}

func newLinkedRecapTestProvider() *linkedRecapTestProvider {
	return &linkedRecapTestProvider{SimProvider: NewSimProvider()}
}

func (p *linkedRecapTestProvider) SynthesizeCatchupRecap(_ context.Context, _ CatchupRecapRequest, _ AudioFormat) ([][]byte, string, error) {
	p.mu.Lock()
	p.realtimeRecapCalls++
	p.mu.Unlock()
	return nil, "", errors.New("FORBIDDEN: Realtime SynthesizeCatchupRecap must never be called")
}

func (p *linkedRecapTestProvider) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	p.mu.Lock()
	p.ttsCalls++
	p.lastTTSPurpose = SynthesisPurposeFromContext(ctx)
	p.lastTTSText = text
	fn := p.ttsTranscriptFn
	err := p.ttsErr
	hook := p.ttsHook
	p.mu.Unlock()

	if hook != nil {
		hook(ctx)
	}
	if err != nil {
		return nil, "", err
	}
	frames, synthErr := p.SynthesizeSpeech(ctx, refID, text, format, frameCount)
	if synthErr != nil {
		return nil, "", synthErr
	}
	tr := text
	if fn != nil {
		tr = fn(text)
	}
	return frames, tr, nil
}

func (p *linkedRecapTestProvider) counts() (realtimeCalls, ttsCalls int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.realtimeRecapCalls, p.ttsCalls
}

type nonTranscriptLinkedProvider struct {
	*SimProvider

	mu                 sync.Mutex
	realtimeRecapCalls int
}

func (p *nonTranscriptLinkedProvider) SynthesizeCatchupRecap(_ context.Context, _ CatchupRecapRequest, _ AudioFormat) ([][]byte, string, error) {
	p.mu.Lock()
	p.realtimeRecapCalls++
	p.mu.Unlock()
	return nil, "", errors.New("FORBIDDEN: Realtime SynthesizeCatchupRecap must never be called")
}

type customLinkedRecapRenderer struct {
	renderFn func(ctx context.Context, userID string, req replyrender.LinkedRecapRequest) replyrender.LinkedRecapResult
}

func (c *customLinkedRecapRenderer) Render(_ context.Context, _ string, _ replyrender.Request) replyrender.Result {
	return replyrender.Result{Outcome: replyrender.OutcomeFallbackUnconfigured}
}

func (c *customLinkedRecapRenderer) RenderLinkedRecap(ctx context.Context, userID string, req replyrender.LinkedRecapRequest) replyrender.LinkedRecapResult {
	return c.renderFn(ctx, userID, req)
}

func newLinkedRecapSession(t *testing.T, prov Provider, renderer replyrender.ReplyRenderer) *Session {
	t.Helper()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := NewSession(prov, NewSimDispatcher(nil), SessionConfig{
		SessionID:       "vs_linked_recap_test",
		IdleTimeout:     time.Minute,
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
	})
	if renderer != nil {
		s.SetReplyRenderer(renderer, "listener-linked", true)
	}
	s.BeginTransportConnect()
	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V:            ProtocolVersion,
		Type:         TypeSessionHello,
		ClientKind:   ClientKindWeb,
		Audio:        DefaultAudioFormat(),
		Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityReplyRendererV1},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if !ready.CatchupRecapV1 {
		t.Fatalf("expected CatchupRecapV1 negotiated")
	}
	_ = s.DrainOutboundOrdered()
	return s
}

func linkedGardenBacklog(base time.Time) []IncomingReply {
	return []IncomingReply{
		{
			MessageID:          "msg_window",
			SourceKey:          "message:msg_window",
			ReplyToMessageID:   "req_window",
			Sender:             "garden-planner",
			SenderAgentID:      "agent_gp",
			Project:            "yard",
			ProjectID:          "proj_yard",
			Summary:            "Basil for the window.",
			ParentVerified:     true,
			ParentLabel:        "window",
			SensitivityChecked: true,
			CreatedAt:          base.Add(-3 * time.Minute),
		},
		{
			MessageID:          "msg_patio",
			SourceKey:          "message:msg_patio",
			ReplyToMessageID:   "req_patio",
			Sender:             "garden-planner",
			SenderAgentID:      "agent_gp",
			Project:            "yard",
			ProjectID:          "proj_yard",
			Summary:            "Mint for the patio.",
			ParentVerified:     true,
			ParentLabel:        "patio",
			SensitivityChecked: true,
			CreatedAt:          base.Add(-2 * time.Minute),
		},
		{
			MessageID:          "msg_border",
			SourceKey:          "message:msg_border",
			ReplyToMessageID:   "req_border",
			Sender:             "garden-planner",
			SenderAgentID:      "agent_gp",
			Project:            "yard",
			ProjectID:          "proj_yard",
			Summary:            "Thyme for the border.",
			ParentVerified:     true,
			ParentLabel:        "border",
			SensitivityChecked: true,
			CreatedAt:          base.Add(-1 * time.Minute),
		},
	}
}

func TestLinkedRecap_TrustedProvenanceSensitivityAndBinding(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	t.Run("missing_source_key_fails_closed_no_msgid_fallback", func(t *testing.T) {
		gen := &replyrender.FakeGenerator{Response: "The garden planner picked basil for the window and mint for the patio."}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		prov := newLinkedRecapTestProvider()
		s := newLinkedRecapSession(t, prov, renderer)

		batch := linkedGardenBacklog(base)[:2]
		batch[0].SourceKey = ""
		batch[1].SourceKey = "   "

		if err := s.DeliverInitialBacklog(context.Background(), batch); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		rtCalls, ttsCalls := prov.counts()
		if rtCalls != 0 || ttsCalls != 0 || gen.Calls() != 0 {
			t.Fatalf("expected 0 calls when SourceKey missing, got rt=%d tts=%d gen=%d", rtCalls, ttsCalls, gen.Calls())
		}
		if s.LastLinkedRecapProvenance() != nil {
			t.Fatalf("expected nil provenance when SourceKey missing")
		}
	})

	t.Run("zero_value_sensitive_without_sensitivity_checked_fails_closed", func(t *testing.T) {
		gen := &replyrender.FakeGenerator{Response: "The garden planner picked basil for the window and mint for the patio."}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		prov := newLinkedRecapTestProvider()
		s := newLinkedRecapSession(t, prov, renderer)

		batch := linkedGardenBacklog(base)[:2]
		batch[0].Sensitive = false
		batch[0].SensitivityChecked = false
		batch[1].Sensitive = false
		batch[1].SensitivityChecked = false

		if err := s.DeliverInitialBacklog(context.Background(), batch); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		rtCalls, ttsCalls := prov.counts()
		if rtCalls != 0 || ttsCalls != 0 || gen.Calls() != 0 {
			t.Fatalf("expected 0 calls when SensitivityChecked is false, got rt=%d tts=%d gen=%d", rtCalls, ttsCalls, gen.Calls())
		}
		if s.LastLinkedRecapProvenance() != nil {
			t.Fatalf("expected nil provenance when SensitivityChecked is false")
		}
	})

	t.Run("sensitive_item_excluded_below_threshold_and_from_three_item_batch", func(t *testing.T) {
		gen := &replyrender.FakeGenerator{Response: "The garden planner picked basil for the window and mint for the patio."}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		prov := newLinkedRecapTestProvider()
		s := newLinkedRecapSession(t, prov, renderer)

		batch := linkedGardenBacklog(base)
		batch[2].Sensitive = true
		batch[2].Summary = "Secret payroll token."

		if err := s.DeliverInitialBacklog(context.Background(), batch); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		_, payload, _ := gen.LastRequest()
		if strings.Contains(payload, "Secret payroll token") || strings.Contains(payload, "msg_border") {
			t.Fatalf("sensitive item leaked into renderer payload: %s", payload)
		}
		provList := s.LastLinkedRecapProvenance()
		if len(provList) != 2 || provList[0].MessageID != "msg_window" || provList[1].MessageID != "msg_patio" {
			t.Fatalf("expected provenance for only the 2 non-sensitive items, got %+v", provList)
		}
	})

	t.Run("bound_subset_used_for_playback_followups_and_settlement", func(t *testing.T) {
		approved := "The garden planner picked basil for the window and mint for the patio."
		gen := &replyrender.FakeGenerator{Response: approved}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		prov := newLinkedRecapTestProvider()
		s := newLinkedRecapSession(t, prov, renderer)

		batch := linkedGardenBacklog(base)
		// Exceed MaxLinkedRecapItemBodyRunes (400) on the 3rd item so RenderLinkedRecap
		// summarizes only [msg_window, msg_patio].
		batch[2].Summary = strings.Repeat("word ", 120)

		ctx := context.Background()
		if err := s.DeliverInitialBacklog(ctx, batch); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		var recapStart *PlaybackStartMessage
		for _, it := range s.DrainOutboundOrdered() {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupRecap {
				cp := pb
				recapStart = &cp
			}
		}
		if recapStart == nil {
			t.Fatalf("expected PlaybackKindCatchupRecap for surviving 2 items")
		}
		if len(recapStart.MessageIDs) != 2 || recapStart.MessageIDs[0] != "msg_window" || recapStart.MessageIDs[1] != "msg_patio" {
			t.Fatalf("expected playback MessageIDs=[msg_window msg_patio], got %v", recapStart.MessageIDs)
		}

		focusedAtStart := s.FocusedAnswerSources()
		if len(focusedAtStart) != 0 {
			t.Fatalf("expected FocusedAnswerSources empty at playback.start before confirmation, got %+v", focusedAtStart)
		}
		provList := s.LastLinkedRecapProvenance()
		if len(provList) != 2 || provList[0].MessageID != "msg_window" || provList[1].MessageID != "msg_patio" {
			t.Fatalf("expected provenance bound to [msg_window msg_patio], got %+v", provList)
		}

		if err := s.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      s.Epoch(),
			PlaybackID: recapStart.PlaybackID,
			Generation: recapStart.Generation,
			Seq:        int64(recapStart.TotalFrames - 1),
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck: %v", err)
		}

		recapAcks := s.DrainReplyRecapAcks()
		if len(recapAcks) != 1 || len(recapAcks[0].MessageIDs) != 2 || recapAcks[0].MessageIDs[0] != "msg_window" || recapAcks[0].MessageIDs[1] != "msg_patio" {
			t.Fatalf("expected settlement bound to [msg_window msg_patio], got %+v", recapAcks)
		}
		rBorder, _ := s.Reply("msg_border")
		if rBorder.Recapped {
			t.Fatalf("excluded 3rd reply msg_border must not be settled as recapped")
		}

		// Grouped same-sender multi-item recap (both msg_window and msg_patio
		// from garden-planner) must not commit ordinal focus even at EOF, and
		// ordinal follow-ups clarify aloud with zero source reads.
		if focusedAtEOF := s.FocusedAnswerSources(); len(focusedAtEOF) != 0 {
			t.Fatalf("grouped same-sender bound subset must stay unbound at EOF, got %+v", focusedAtEOF)
		}
		rec := &s5TestRecaller{}
		s.SetRecall(rec, true)
		s.SetRecallTuning(time.Second, time.Minute, 20)
		prov.RegisterReadRoute("tell me more", ReadScript{
			Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}},
			Answer: func(recall.Facts) (SpokenResponse, error) {
				return SpokenResponse{Text: "unexpected answer", FrameCount: 2}, nil
			},
		})
		s.DrainOutboundOrdered()
		_, caps := s5CommitTurn(t, s, s.Epoch(), 1, "tell me more about the second one")
		if len(rec.queries) != 0 {
			t.Fatalf("grouped same-sender bound subset must clarify with 0 source reads at EOF, got %+v", rec.queries)
		}
		if len(caps) == 0 || !strings.Contains(caps[0].Text, RecallIncompleteRecapText) {
			t.Fatalf("expected incomplete-recap clarification at EOF, got %+v", caps)
		}
	})

	t.Run("bound_subset_partial_distinct_senders_clarifies_at_eof", func(t *testing.T) {
		approved := "Ann picked basil for the window. Bob picked mint for the patio."
		gen := &replyrender.FakeGenerator{Response: approved}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		prov := newLinkedRecapTestProvider()
		s := newLinkedRecapSession(t, prov, renderer)

		batch := linkedGardenBacklog(base)
		batch[0].Sender, batch[0].SenderAgentID = "Ann", "agent_ann"
		batch[1].Sender, batch[1].SenderAgentID = "Bob", "agent_bob"
		batch[2].Sender, batch[2].SenderAgentID = "Cam", "agent_cam"
		batch[2].Summary = strings.Repeat("word ", 120)

		ctx := context.Background()
		if err := s.DeliverInitialBacklog(ctx, batch); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		var recapStart *PlaybackStartMessage
		for _, it := range s.DrainOutboundOrdered() {
			if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupRecap {
				cp := pb
				recapStart = &cp
			}
		}
		if recapStart == nil {
			t.Fatalf("expected PlaybackKindCatchupRecap for surviving 2 items")
		}
		if len(recapStart.MessageIDs) != 2 || recapStart.MessageIDs[0] != "msg_window" || recapStart.MessageIDs[1] != "msg_patio" {
			t.Fatalf("expected playback MessageIDs=[msg_window msg_patio], got %v", recapStart.MessageIDs)
		}
		if focused := s.FocusedAnswerSources(); len(focused) != 0 {
			t.Fatalf("focus must stay empty at playback.start before EOF, got %+v", focused)
		}
		if err := s.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V:          ProtocolVersion,
			Type:       TypePlaybackAck,
			Epoch:      s.Epoch(),
			PlaybackID: recapStart.PlaybackID,
			Generation: recapStart.Generation,
			Seq:        int64(recapStart.TotalFrames - 1),
			Status:     PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("HandlePlaybackAck: %v", err)
		}
		// Partial recap (1 of 3 eligible backlog items excluded by body rune
		// limit) keeps bound-subset playback, provenance, and settlement,
		// while remaining unbound at EOF and clarifying aloud with 0 reads.
		if focused := s.FocusedAnswerSources(); len(focused) != 0 {
			t.Fatalf("partial bound subset must stay unbound at EOF, got %+v", focused)
		}
		recapAcks := s.DrainReplyRecapAcks()
		if len(recapAcks) != 1 || len(recapAcks[0].MessageIDs) != 2 || recapAcks[0].MessageIDs[0] != "msg_window" || recapAcks[0].MessageIDs[1] != "msg_patio" {
			t.Fatalf("expected settlement bound to [msg_window msg_patio], got %+v", recapAcks)
		}
		rBorder, _ := s.Reply("msg_border")
		if rBorder.Recapped {
			t.Fatalf("excluded 3rd reply msg_border must not be settled as recapped")
		}
		rec := &s5TestRecaller{}
		s.SetRecall(rec, true)
		s.SetRecallTuning(time.Second, time.Minute, 20)
		prov.RegisterReadRoute("tell me more", ReadScript{
			Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}},
			Answer: func(recall.Facts) (SpokenResponse, error) {
				return SpokenResponse{Text: "unexpected answer", FrameCount: 2}, nil
			},
		})
		s.DrainOutboundOrdered()
		_, caps := s5CommitTurn(t, s, s.Epoch(), 1, "tell me more about the second one")
		if len(rec.queries) != 0 {
			t.Fatalf("partial bound subset must clarify with 0 source reads at EOF, got %+v", rec.queries)
		}
		if len(caps) == 0 || !strings.Contains(caps[0].Text, RecallIncompleteRecapText) {
			t.Fatalf("expected incomplete-recap clarification at EOF, got %+v", caps)
		}
	})

	t.Run("forged_or_invalid_renderer_output_binding_fails_closed", func(t *testing.T) {
		approved := "The garden planner picked basil for the window and mint for the patio."
		realRenderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: approved}})

		cases := []struct {
			name   string
			mutate func(*replyrender.LinkedRecapResult)
		}{
			{
				name: "invented_message_id",
				mutate: func(res *replyrender.LinkedRecapResult) {
					res.IncludedIDs[1] = "msg_forged"
					res.Provenance[1].MessageID = "msg_forged"
				},
			},
			{
				name: "duplicate_message_id",
				mutate: func(res *replyrender.LinkedRecapResult) {
					res.IncludedIDs[1] = res.IncludedIDs[0]
					res.Provenance[1] = res.Provenance[0]
				},
			},
			{
				name: "mismatched_source_key",
				mutate: func(res *replyrender.LinkedRecapResult) {
					res.Provenance[1].SourceKey = "message:wrong"
				},
			},
			{
				name: "below_two_included_ids",
				mutate: func(res *replyrender.LinkedRecapResult) {
					res.IncludedIDs = res.IncludedIDs[:1]
					res.Provenance = res.Provenance[:1]
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				custom := &customLinkedRecapRenderer{
					renderFn: func(ctx context.Context, userID string, req replyrender.LinkedRecapRequest) replyrender.LinkedRecapResult {
						res := realRenderer.RenderLinkedRecap(ctx, userID, req)
						tc.mutate(&res)
						return res
					},
				}
				prov := newLinkedRecapTestProvider()
				s := newLinkedRecapSession(t, prov, custom)
				if err := s.DeliverInitialBacklog(context.Background(), linkedGardenBacklog(base)[:2]); err != nil {
					t.Fatalf("DeliverInitialBacklog: %v", err)
				}
				rtCalls, ttsCalls := prov.counts()
				if rtCalls != 0 || ttsCalls != 0 {
					t.Fatalf("expected 0 Realtime and 0 TTS calls on forged binding %s, got rt=%d tts=%d", tc.name, rtCalls, ttsCalls)
				}
				for _, it := range s.DrainOutboundOrdered() {
					if it.Frame != nil {
						t.Fatalf("expected 0 audio frames on forged binding %s", tc.name)
					}
					if pb, ok := it.Message.(PlaybackStartMessage); ok && pb.Kind == PlaybackKindCatchupRecap {
						t.Fatalf("expected 0 catchup_recap playback on forged binding %s", tc.name)
					}
				}
			})
		}
	})

	t.Run("faithful_multi_item_preserves_provenance_and_untouched_originals", func(t *testing.T) {
		approved := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
		gen := &replyrender.FakeGenerator{
			Provider: "gemini",
			Model:    "gemini-2.5-flash-lite",
			Response: approved,
			Usage:    replyrender.Usage{PromptTokens: 110, OutputTokens: 24, TotalTokens: 134},
		}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000})
		prov := newLinkedRecapTestProvider()
		s := newLinkedRecapSession(t, prov, renderer)

		backlog := linkedGardenBacklog(base)
		if err := s.DeliverInitialBacklog(context.Background(), backlog); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		rtCalls, ttsCalls := prov.counts()
		if rtCalls != 0 || ttsCalls != 1 || gen.Calls() != 1 {
			t.Fatalf("expected rt=0 tts=1 gen=1, got rt=%d tts=%d gen=%d", rtCalls, ttsCalls, gen.Calls())
		}
		if prov.lastTTSPurpose != SynthesisPurposeCatchupRecap || prov.lastTTSText != approved {
			t.Fatalf("unexpected TTS call: purpose=%q text=%q", prov.lastTTSPurpose, prov.lastTTSText)
		}

		provList := s.LastLinkedRecapProvenance()
		if len(provList) != 3 {
			t.Fatalf("expected 3 provenance entries, got %d", len(provList))
		}
		for i, want := range backlog {
			got := provList[i]
			if got.MessageID != want.MessageID || got.SourceKey != want.SourceKey || got.ReplyToMessageID != want.ReplyToMessageID || got.SenderAgentID != want.SenderAgentID || !got.CreatedAt.Equal(want.CreatedAt) {
				t.Fatalf("provenance[%d] mismatch: got %+v, want %+v", i, got, want)
			}
			rec, ok := s.Reply(want.MessageID)
			if !ok || rec.Summary != want.Summary || rec.SourceKey != want.SourceKey {
				t.Fatalf("original reply %s mutated or missing", want.MessageID)
			}
		}
	})
}

func TestLinkedRecap_UnlockedRenderTOCTOUAndEpochFencing(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	approved := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."

	t.Run("blocked_render_revokes_access_before_tts", func(t *testing.T) {
		renderEntered := make(chan struct{})
		renderRelease := make(chan struct{})
		realRenderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: approved}})
		blockingRenderer := &customLinkedRecapRenderer{
			renderFn: func(ctx context.Context, userID string, req replyrender.LinkedRecapRequest) replyrender.LinkedRecapResult {
				close(renderEntered)
				<-renderRelease
				return realRenderer.RenderLinkedRecap(ctx, userID, req)
			},
		}

		prov := newLinkedRecapTestProvider()
		s := newLinkedRecapSession(t, prov, blockingRenderer)

		var accessAllowed atomic.Bool
		accessAllowed.Store(true)
		s.SetAccessChecker(func(_ context.Context, _ string) bool {
			return accessAllowed.Load()
		})

		var claimReleased atomic.Int32
		s.SetRecapClaimer(func(_ context.Context, ids []string) ([]string, func(), bool) {
			return ids, func() { claimReleased.Add(1) }, true
		})

		done := make(chan error, 1)
		go func() {
			done <- s.DeliverInitialBacklog(context.Background(), linkedGardenBacklog(base))
		}()

		<-renderEntered
		// Revoke sender access while RenderLinkedRecap is blocked outside s.mu.
		accessAllowed.Store(false)
		close(renderRelease)

		if err := <-done; err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		rtCalls, ttsCalls := prov.counts()
		if rtCalls != 0 || ttsCalls != 0 {
			t.Fatalf("expected 0 Realtime and 0 TTS calls when access revoked during blocked render, got rt=%d tts=%d", rtCalls, ttsCalls)
		}
		if claimReleased.Load() != 1 {
			t.Fatalf("expected claim released once, got %d", claimReleased.Load())
		}
		for _, it := range s.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("expected 0 audio frames after pre-TTS revocation")
			}
			switch m := it.Message.(type) {
			case PlaybackStartMessage:
				t.Fatalf("expected 0 playback.start after pre-TTS revocation, got %+v", m)
			case CaptionUpdateMessage:
				t.Fatalf("expected 0 captions after pre-TTS revocation, got %+v", m)
			}
		}
	})

	for _, rendererReturnsErr := range []bool{false, true} {
		name := "blocked_render_epoch_change_success_branch"
		if rendererReturnsErr {
			name = "blocked_render_epoch_change_renderer_error_branch"
		}
		t.Run(name, func(t *testing.T) {
			renderEntered := make(chan struct{})
			renderRelease := make(chan struct{})
			realRenderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: approved}})
			errRenderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Err: errors.New("upstream 500")}})

			var renderCallCount atomic.Int32
			blockingRenderer := &customLinkedRecapRenderer{
				renderFn: func(ctx context.Context, userID string, req replyrender.LinkedRecapRequest) replyrender.LinkedRecapResult {
					if renderCallCount.Add(1) == 1 {
						close(renderEntered)
						<-renderRelease
						if rendererReturnsErr {
							return errRenderer.RenderLinkedRecap(ctx, userID, req)
						}
					}
					return realRenderer.RenderLinkedRecap(ctx, userID, req)
				},
			}

			prov := newLinkedRecapTestProvider()
			s := newLinkedRecapSession(t, prov, blockingRenderer)

			var claim1Released atomic.Int32
			var claim2Released atomic.Int32
			var claimSeq atomic.Int32
			s.SetRecapClaimer(func(_ context.Context, ids []string) ([]string, func(), bool) {
				if claimSeq.Add(1) == 1 {
					return ids, func() { claim1Released.Add(1) }, true
				}
				return ids, func() { claim2Released.Add(1) }, true
			})

			epoch1Done := make(chan error, 1)
			go func() {
				epoch1Done <- s.DeliverInitialBacklog(context.Background(), linkedGardenBacklog(base))
			}()

			<-renderEntered

			// Change session epoch while Epoch 1's RenderLinkedRecap is blocked.
			s.Disconnect()
			s.BeginTransportConnect()
			if _, err := s.HandleHello(context.Background(), SessionHelloMessage{
				V:            ProtocolVersion,
				Type:         TypeSessionHello,
				ClientKind:   ClientKindWeb,
				Audio:        DefaultAudioFormat(),
				Capabilities: []string{CapabilityOfferStatusV1, CapabilityCatchupRecapV1, CapabilityReplyRendererV1},
			}); err != nil {
				t.Fatalf("reconnect HandleHello: %v", err)
			}
			_ = s.DrainOutboundOrdered()

			// Start a newer Epoch 2 recap holding claim2.
			epoch2Backlog := []IncomingReply{
				{
					MessageID: "e2_1", SourceKey: "message:e2_1", ReplyToMessageID: "req_e2_1",
					Sender: "garden-planner", SenderAgentID: "agent_gp", Project: "yard", ProjectID: "proj_yard",
					Summary: "Basil for the window.", ParentVerified: true, ParentLabel: "window",
					SensitivityChecked: true, CreatedAt: base.Add(-3 * time.Minute),
				},
				{
					MessageID: "e2_2", SourceKey: "message:e2_2", ReplyToMessageID: "req_e2_2",
					Sender: "garden-planner", SenderAgentID: "agent_gp", Project: "yard", ProjectID: "proj_yard",
					Summary: "Mint for the patio.", ParentVerified: true, ParentLabel: "patio",
					SensitivityChecked: true, CreatedAt: base.Add(-2 * time.Minute),
				},
				{
					MessageID: "e2_3", SourceKey: "message:e2_3", ReplyToMessageID: "req_e2_3",
					Sender: "garden-planner", SenderAgentID: "agent_gp", Project: "yard", ProjectID: "proj_yard",
					Summary: "Thyme for the border.", ParentVerified: true, ParentLabel: "border",
					SensitivityChecked: true, CreatedAt: base.Add(-1 * time.Minute),
				},
			}
			if err := s.DeliverInitialBacklog(context.Background(), epoch2Backlog); err != nil {
				t.Fatalf("Epoch 2 DeliverInitialBacklog: %v", err)
			}
			_ = s.DrainOutboundOrdered()
			_, ttsBeforeUnblock := prov.counts()
			if ttsBeforeUnblock != 1 {
				t.Fatalf("expected Epoch 2 to complete 1 TTS call, got %d", ttsBeforeUnblock)
			}
			if claim1Released.Load() != 1 {
				t.Fatalf("expected Epoch 1 claim released on disconnect, got %d", claim1Released.Load())
			}
			if claim2Released.Load() != 0 {
				t.Fatalf("expected Epoch 2 claim still held while Epoch 2 playback active, got %d", claim2Released.Load())
			}

			// Now unblock stale Epoch 1 render goroutine.
			close(renderRelease)
			if err := <-epoch1Done; err != nil {
				t.Fatalf("Epoch 1 DeliverInitialBacklog: %v", err)
			}

			rtCalls, ttsAfterUnblock := prov.counts()
			if rtCalls != 0 {
				t.Fatalf("FORBIDDEN: expected 0 Realtime calls, got %d", rtCalls)
			}
			if ttsAfterUnblock != ttsBeforeUnblock {
				t.Fatalf("stale Epoch 1 must make 0 TTS calls after epoch change, got %d -> %d", ttsBeforeUnblock, ttsAfterUnblock)
			}
			if claim2Released.Load() != 0 {
				t.Fatalf("stale Epoch 1 must NEVER release Epoch 2's newer claim, got claim2Released=%d", claim2Released.Load())
			}
			for _, it := range s.DrainOutboundOrdered() {
				if it.Frame != nil {
					t.Fatalf("stale Epoch 1 must emit 0 audio frames")
				}
				switch m := it.Message.(type) {
				case PlaybackStartMessage:
					t.Fatalf("stale Epoch 1 must emit 0 playback.start, got %+v", m)
				case CaptionUpdateMessage:
					t.Fatalf("stale Epoch 1 must emit 0 captions (including renderer-error fallback), got %+v", m)
				}
			}
		})
	}
}

func TestLinkedRecap_UnconfiguredCountOnlyControl_AndZeroRealtimeFallback(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	approved := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."

	cases := []struct {
		name         string
		renderer     replyrender.ReplyRenderer
		nonTS        bool
		tamperTTS    bool
		wantTTSCalls int
	}{
		{
			name:     "session_nil_renderer_unconfigured_control",
			renderer: nil,
		},
		{
			name:     "renderer_nil_generator",
			renderer: replyrender.NewRenderer(replyrender.Config{Generator: nil}),
		},
		{
			name:     "renderer_provider_error",
			renderer: replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Err: errors.New("upstream 500")}}),
		},
		{
			name: "renderer_timeout",
			renderer: replyrender.NewRenderer(replyrender.Config{
				Generator: &replyrender.FakeGenerator{Delay: 150 * time.Millisecond, Response: approved},
				Timeout:   15 * time.Millisecond,
			}),
		},
		{
			name:     "tampered_renderer_output",
			renderer: replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: "The garden planner picked mint for the window, basil for the patio, and thyme for the border."}}),
		},
		{
			name:         "tampered_tts_transcript",
			renderer:     replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: approved}}),
			tamperTTS:    true,
			wantTTSCalls: 1,
		},
		{
			name:     "non_transcript_provider",
			renderer: replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: approved}}),
			nonTS:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				prov   Provider
				rtProv *linkedRecapTestProvider
				ntProv *nonTranscriptLinkedProvider
			)
			if tc.nonTS {
				ntProv = &nonTranscriptLinkedProvider{SimProvider: NewSimProvider()}
				prov = ntProv
			} else {
				rtProv = newLinkedRecapTestProvider()
				if tc.tamperTTS {
					rtProv.ttsTranscriptFn = func(_ string) string {
						return "The garden planner picked rosemary for the window, mint for the patio, and thyme for the border."
					}
				}
				prov = rtProv
			}

			s := newLinkedRecapSession(t, prov, tc.renderer)
			backlog := linkedGardenBacklog(base)
			if err := s.DeliverInitialBacklog(context.Background(), backlog); err != nil {
				t.Fatalf("DeliverInitialBacklog: %v", err)
			}

			if ntProv != nil {
				if ntProv.realtimeRecapCalls != 0 {
					t.Fatalf("FORBIDDEN: Realtime SynthesizeCatchupRecap called %d times", ntProv.realtimeRecapCalls)
				}
			} else {
				rtCalls, ttsCalls := rtProv.counts()
				if rtCalls != 0 {
					t.Fatalf("FORBIDDEN: Realtime SynthesizeCatchupRecap called %d times", rtCalls)
				}
				if ttsCalls != tc.wantTTSCalls {
					t.Fatalf("expected %d TTS calls, got %d", tc.wantTTSCalls, ttsCalls)
				}
			}

			var (
				audioCount    int
				playbackCount int
				countOnlyCap  *CaptionUpdateMessage
			)
			for _, it := range s.DrainOutboundOrdered() {
				if it.Frame != nil {
					audioCount++
					continue
				}
				switch m := it.Message.(type) {
				case PlaybackStartMessage:
					playbackCount++
				case CaptionUpdateMessage:
					if m.RecapStatus == RecapStatusCountOnly {
						cp := m
						countOnlyCap = &cp
					}
				}
			}
			if audioCount != 0 || playbackCount != 0 {
				t.Fatalf("expected 0 audio frames and 0 playback.start, got audio=%d pb=%d", audioCount, playbackCount)
			}
			if countOnlyCap == nil || !strings.Contains(countOnlyCap.Text, "3 replies waiting") {
				t.Fatalf("expected deterministic RecapStatusCountOnly caption, got %+v", countOnlyCap)
			}
			for _, want := range backlog {
				rec, ok := s.Reply(want.MessageID)
				if !ok || rec.Summary != want.Summary {
					t.Fatalf("original reply %s altered or missing", want.MessageID)
				}
			}
		})
	}
}

func TestLinkedRecap_PlaybackGateDenialAndErrorPathRevocationFailClosed(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	approved := "The garden planner picked basil for the window, mint for the patio, and thyme for the border."

	for _, mode := range []string{
		"gate_deny_before_render",
		"gate_deny_before_tts",
		"gate_deny_before_release",
		"revoke_during_render_failure",
		"revoke_during_tts_failure",
		"revoke_during_claim_failure",
		"authorized_render_error_count_only_control",
		"positive_control",
	} {
		t.Run(mode, func(t *testing.T) {
			var accessAllowed atomic.Bool
			accessAllowed.Store(true)
			var gateAllowed atomic.Bool
			gateAllowed.Store(mode != "gate_deny_before_render")
			var claimReleased atomic.Int32

			gen := &replyrender.FakeGenerator{Response: approved}
			real := replyrender.NewRenderer(replyrender.Config{Generator: gen})
			renderer := &customLinkedRecapRenderer{
				renderFn: func(ctx context.Context, userID string, req replyrender.LinkedRecapRequest) replyrender.LinkedRecapResult {
					switch mode {
					case "revoke_during_render_failure":
						accessAllowed.Store(false)
						return replyrender.LinkedRecapResult{Outcome: replyrender.OutcomeFallbackProviderErr}
					case "authorized_render_error_count_only_control":
						return replyrender.LinkedRecapResult{Outcome: replyrender.OutcomeFallbackProviderErr}
					case "gate_deny_before_tts":
						res := real.RenderLinkedRecap(ctx, userID, req)
						gateAllowed.Store(false)
						return res
					default:
						return real.RenderLinkedRecap(ctx, userID, req)
					}
				},
			}

			prov := newLinkedRecapTestProvider()
			switch mode {
			case "revoke_during_tts_failure":
				prov.ttsHook = func(context.Context) { accessAllowed.Store(false) }
				prov.ttsErr = errors.New("synthetic tts error")
			case "gate_deny_before_release":
				prov.ttsHook = func(context.Context) { gateAllowed.Store(false) }
			}

			s := newLinkedRecapSession(t, prov, renderer)
			s.SetPlaybackGate(func(context.Context) bool { return gateAllowed.Load() })
			s.SetAccessChecker(func(context.Context, string) bool { return accessAllowed.Load() })
			if mode == "revoke_during_claim_failure" {
				s.SetRecapClaimer(func(_ context.Context, _ []string) ([]string, func(), bool) {
					accessAllowed.Store(false)
					return nil, nil, false
				})
			} else {
				s.SetRecapClaimer(func(_ context.Context, ids []string) ([]string, func(), bool) {
					return ids, func() { claimReleased.Add(1) }, true
				})
			}

			backlog := linkedGardenBacklog(base)
			if err := s.DeliverInitialBacklog(context.Background(), backlog); err != nil {
				t.Fatalf("DeliverInitialBacklog: %v", err)
			}

			var (
				cards  int
				frames int
				starts int
				caps   []CaptionUpdateMessage
			)
			for _, it := range s.DrainOutboundOrdered() {
				if it.Frame != nil {
					frames++
					continue
				}
				switch m := it.Message.(type) {
				case ReplyCardMessage:
					cards++
				case PlaybackStartMessage:
					starts++
				case CaptionUpdateMessage:
					caps = append(caps, m)
				}
			}

			rtCalls, ttsCalls := prov.counts()
			if rtCalls != 0 {
				t.Fatalf("FORBIDDEN: expected 0 Realtime calls, got %d", rtCalls)
			}
			if cards != 3 {
				t.Fatalf("expected all 3 original cards preserved, got %d", cards)
			}

			switch mode {
			case "positive_control":
				if gen.Calls() != 1 || ttsCalls != 1 || starts != 1 || frames != 4 || len(caps) != 1 || caps[0].RecapStatus != RecapStatusPlaying {
					t.Fatalf("positive control failed: render=%d tts=%d starts=%d frames=%d caps=%+v", gen.Calls(), ttsCalls, starts, frames, caps)
				}
			case "authorized_render_error_count_only_control":
				if ttsCalls != 0 || starts != 0 || frames != 0 || len(caps) != 1 || caps[0].RecapStatus != RecapStatusCountOnly {
					t.Fatalf("authorized count-only control failed: tts=%d starts=%d frames=%d caps=%+v", ttsCalls, starts, frames, caps)
				}
				if claimReleased.Load() != 1 {
					t.Fatalf("expected claim released once, got %d", claimReleased.Load())
				}
			case "gate_deny_before_render":
				if gen.Calls() != 0 || ttsCalls != 0 || starts != 0 || frames != 0 || len(caps) != 0 {
					t.Fatalf("gate_deny_before_render leaked output/calls: render=%d tts=%d starts=%d frames=%d caps=%+v", gen.Calls(), ttsCalls, starts, frames, caps)
				}
			case "gate_deny_before_tts":
				if ttsCalls != 0 || starts != 0 || frames != 0 || len(caps) != 0 {
					t.Fatalf("gate_deny_before_tts leaked output/TTS: tts=%d starts=%d frames=%d caps=%+v", ttsCalls, starts, frames, caps)
				}
				if claimReleased.Load() != 1 {
					t.Fatalf("expected claim released once, got %d", claimReleased.Load())
				}
			case "gate_deny_before_release":
				if starts != 0 || frames != 0 || len(caps) != 0 {
					t.Fatalf("gate_deny_before_release leaked output: starts=%d frames=%d caps=%+v", starts, frames, caps)
				}
				if claimReleased.Load() != 1 {
					t.Fatalf("expected claim released once, got %d", claimReleased.Load())
				}
			case "revoke_during_render_failure", "revoke_during_tts_failure":
				if starts != 0 || frames != 0 || len(caps) != 0 {
					t.Fatalf("%s leaked output/caption: starts=%d frames=%d caps=%+v", mode, starts, frames, caps)
				}
				if claimReleased.Load() != 1 {
					t.Fatalf("expected claim released once on %s, got %d", mode, claimReleased.Load())
				}
			case "revoke_during_claim_failure":
				if gen.Calls() != 0 || ttsCalls != 0 || starts != 0 || frames != 0 || len(caps) != 0 {
					t.Fatalf("revoke_during_claim_failure leaked output: render=%d tts=%d starts=%d frames=%d caps=%+v", gen.Calls(), ttsCalls, starts, frames, caps)
				}
			}
		})
	}
}
