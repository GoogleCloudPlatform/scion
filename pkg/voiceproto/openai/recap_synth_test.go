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

package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/gorilla/websocket"
)

func newOpenAIRecapSession(t *testing.T, adapter *Adapter, renderer replyrender.ReplyRenderer) *voiceproto.Session {
	t.Helper()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	sess := voiceproto.NewSession(adapter, voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
		SessionID:       "vs_openai_recap",
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
	})
	if renderer != nil {
		sess.SetReplyRenderer(renderer, "openai-recap-user", true)
	}
	sess.BeginTransportConnect()
	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityOfferStatusV1, voiceproto.CapabilityCatchupRecapV1},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if !ready.CatchupRecapV1 {
		t.Fatalf("expected CatchupRecapV1 negotiated")
	}
	_ = sess.DrainOutboundOrdered()
	return sess
}

func openaiGardenReplies(now time.Time) []voiceproto.IncomingReply {
	return []voiceproto.IncomingReply{
		{
			MessageID:          "o_win",
			SourceKey:          "message:o_win",
			ReplyToMessageID:   "r_win",
			Sender:             "garden-planner",
			SenderAgentID:      "ag_gp",
			Project:            "yard",
			ProjectID:          "pr_yard",
			Summary:            "Basil for the window.",
			ParentVerified:     true,
			ParentLabel:        "window",
			SensitivityChecked: true,
			CreatedAt:          now.Add(-3 * time.Minute),
		},
		{
			MessageID:          "o_pat",
			SourceKey:          "message:o_pat",
			ReplyToMessageID:   "r_pat",
			Sender:             "garden-planner",
			SenderAgentID:      "ag_gp",
			Project:            "yard",
			ProjectID:          "pr_yard",
			Summary:            "Mint for the patio.",
			ParentVerified:     true,
			ParentLabel:        "patio",
			SensitivityChecked: true,
			CreatedAt:          now.Add(-2 * time.Minute),
		},
		{
			MessageID:          "o_bor",
			SourceKey:          "message:o_bor",
			ReplyToMessageID:   "r_bor",
			Sender:             "garden-planner",
			SenderAgentID:      "ag_gp",
			Project:            "yard",
			ProjectID:          "pr_yard",
			Summary:            "Thyme for the border.",
			ParentVerified:     true,
			ParentLabel:        "border",
			SensitivityChecked: true,
			CreatedAt:          now.Add(-1 * time.Minute),
		},
	}
}

func startOpenAIRecapTTSWS(t *testing.T, transcript string, toolCall bool) (*scriptedWS, *atomic.Int32) {
	t.Helper()
	var conns atomic.Int32
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		conns.Add(1)
		toolFree, err := doGAHandshake(conn)
		if err != nil {
			return
		}
		if !toolFree {
			t.Errorf("expected tool-free isolated synthesis session")
			return
		}
		var itemEv map[string]any
		if err := conn.ReadJSON(&itemEv); err != nil {
			return
		}
		if encoded, mErr := json.Marshal(itemEv); mErr != nil || strings.Contains(string(encoded), `\"groups\"`) {
			t.Errorf("FORBIDDEN: OpenAI Realtime received JSON groups recap prompt instead of verified summary TTS: %s", string(encoded))
		}
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		if toolCall {
			_ = conn.WriteJSON(map[string]any{
				"type": "response.function_call_arguments.done",
				"name": sendAgentMessageToolName,
			})
			return
		}
		pcm := makeDeterministicPCM(0xBEEF1234, voiceproto.DefaultAudioFormat(), 3)
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "recap_r1"}})
		_ = conn.WriteJSON(map[string]any{
			"type":        "response.output_audio.delta",
			"response_id": "recap_r1",
			"delta":       base64.StdEncoding.EncodeToString(pcm),
		})
		_ = conn.WriteJSON(map[string]any{
			"type":        "response.output_audio_transcript.done",
			"response_id": "recap_r1",
			"transcript":  transcript,
		})
		_ = conn.WriteJSON(map[string]any{
			"type":     "response.done",
			"response": map[string]any{"id": "recap_r1", "status": "completed"},
		})
	})
	return sw, &conns
}

func startOpenAIRecapWS(t *testing.T, transcript string, toolCall bool) (*scriptedWS, *atomic.Int32) {
	t.Helper()
	var conns atomic.Int32
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		conns.Add(1)
		toolFree, err := doGAHandshake(conn)
		if err != nil {
			return
		}
		if !toolFree {
			t.Errorf("expected tool-free isolated synthesis session")
			return
		}
		var itemEv map[string]any
		if err := conn.ReadJSON(&itemEv); err != nil {
			return
		}
		if encoded, mErr := json.Marshal(itemEv); mErr != nil || !strings.Contains(string(encoded), `\"groups\"`) {
			t.Errorf("expected structured JSON recap prompt in conversation.item.create, got %s", string(encoded))
		}
		if _, err := readUntilResponseCreate(conn); err != nil {
			return
		}
		if toolCall {
			_ = conn.WriteJSON(map[string]any{
				"type": "response.function_call_arguments.done",
				"name": sendAgentMessageToolName,
			})
			return
		}
		pcm := makeDeterministicPCM(0xBEEF1234, voiceproto.DefaultAudioFormat(), 3)
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "recap_r1"}})
		_ = conn.WriteJSON(map[string]any{
			"type":        "response.output_audio.delta",
			"response_id": "recap_r1",
			"delta":       base64.StdEncoding.EncodeToString(pcm),
		})
		_ = conn.WriteJSON(map[string]any{
			"type":        "response.output_audio_transcript.done",
			"response_id": "recap_r1",
			"transcript":  transcript,
		})
		_ = conn.WriteJSON(map[string]any{
			"type":     "response.done",
			"response": map[string]any{"id": "recap_r1", "status": "completed"},
		})
	})
	return sw, &conns
}

func TestSession_OpenAIGroupedCatchup_FirstProofAndFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("first proof: 3 garden replies -> 1 natural recap, 1 attribution, 0 cues", func(t *testing.T) {
		const natural = "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
		gen := &replyrender.FakeGenerator{Response: natural}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		sw, conns := startOpenAIRecapTTSWS(t, natural, false)
		adapter, err := NewAdapter(Config{
			EndpointURL:      sw.url,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		sess := newOpenAIRecapSession(t, adapter, renderer)
		if err := sess.DeliverInitialBacklog(context.Background(), openaiGardenReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		var (
			cards      int
			cues       int
			recapStart *voiceproto.PlaybackStartMessage
			audioCount int
		)
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				audioCount++
				continue
			}
			switch m := it.Message.(type) {
			case voiceproto.ReplyCardMessage:
				cards++
			case voiceproto.PlaybackStartMessage:
				if m.Kind == voiceproto.PlaybackKindCue {
					cues++
				}
				if m.Kind == voiceproto.PlaybackKindCatchupRecap {
					cp := m
					recapStart = &cp
				}
			}
		}
		if cards != 3 || cues != 0 || recapStart == nil || audioCount == 0 {
			t.Fatalf("first proof failed: cards=%d cues=%d recapStart=%v audioFrames=%d", cards, cues, recapStart != nil, audioCount)
		}
		if gen.Calls() != 1 {
			t.Fatalf("expected 1 shared renderer call, got %d", gen.Calls())
		}
		if conns.Load() != 1 {
			t.Fatalf("expected 1 isolated OpenAI TTS turn, got %d", conns.Load())
		}
	})

	t.Run("unconfigured renderer fails closed to count_only with 0 OpenAI turns", func(t *testing.T) {
		sw, conns := startOpenAIRecapTTSWS(t, "", false)
		adapter, err := NewAdapter(Config{
			EndpointURL:      sw.url,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		sess := newOpenAIRecapSession(t, adapter, nil)
		if err := sess.DeliverInitialBacklog(context.Background(), openaiGardenReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}
		var sawCountOnly bool
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("unconfigured renderer must release 0 audio frames")
			}
			if c, ok := it.Message.(voiceproto.CaptionUpdateMessage); ok && c.RecapStatus == voiceproto.RecapStatusCountOnly {
				sawCountOnly = true
			}
		}
		if !sawCountOnly {
			t.Fatalf("expected Hub count_only fallback caption")
		}
		if conns.Load() != 0 {
			t.Fatalf("expected 0 OpenAI turns when renderer unconfigured, got %d", conns.Load())
		}
	})

	t.Run("swapped garden herbs -> 0 provider frames and Hub count_only", func(t *testing.T) {
		const approved = "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: approved}})
		sw, _ := startOpenAIRecapTTSWS(t, "The garden planner picked mint for the window, basil for the patio, and thyme for the border.", false)
		adapter, err := NewAdapter(Config{
			EndpointURL:      sw.url,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		sess := newOpenAIRecapSession(t, adapter, renderer)
		if err := sess.DeliverInitialBacklog(context.Background(), openaiGardenReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		var sawCountOnly bool
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("swapped garden herbs must release 0 provider audio frames")
			}
			if pb, ok := it.Message.(voiceproto.PlaybackStartMessage); ok {
				t.Fatalf("expected 0 playback.start, got %+v", pb)
			}
			if c, ok := it.Message.(voiceproto.CaptionUpdateMessage); ok && c.RecapStatus == voiceproto.RecapStatusCountOnly {
				sawCountOnly = true
			}
		}
		if !sawCountOnly {
			t.Fatalf("expected Hub count_only fallback caption")
		}
	})

	t.Run("swapped outcomes Alpha passed Beta failed -> 0 provider frames and Hub count_only", func(t *testing.T) {
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: "Build bot said Alpha passed and Beta failed."}})
		sw, _ := startOpenAIRecapTTSWS(t, "Build bot said Alpha failed and Beta passed.", false)
		adapter, err := NewAdapter(Config{
			EndpointURL:      sw.url,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		sess := newOpenAIRecapSession(t, adapter, renderer)
		replies := []voiceproto.IncomingReply{
			{MessageID: "oa1", SourceKey: "message:oa1", ReplyToMessageID: "ra1", Sender: "build-bot", SenderAgentID: "ag_b", Project: "core", ProjectID: "pr_c", Summary: "Alpha passed.", ParentVerified: true, SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute)},
			{MessageID: "oa2", SourceKey: "message:oa2", ReplyToMessageID: "ra2", Sender: "build-bot", SenderAgentID: "ag_b", Project: "core", ProjectID: "pr_c", Summary: "Beta failed.", ParentVerified: true, SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute)},
		}
		if err := sess.DeliverInitialBacklog(context.Background(), replies); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		var sawCountOnly bool
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("swapped outcomes must release 0 provider audio frames")
			}
			if c, ok := it.Message.(voiceproto.CaptionUpdateMessage); ok && c.RecapStatus == voiceproto.RecapStatusCountOnly {
				sawCountOnly = true
			}
		}
		if !sawCountOnly {
			t.Fatalf("expected Hub count_only fallback caption")
		}
	})

	t.Run("injected fallback phrase -> 0 provider frames and Hub count_only", func(t *testing.T) {
		const approved = "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: approved}})
		sw, _ := startOpenAIRecapTTSWS(t, "You have 3 replies. Select a reply to hear the details.", false)
		adapter, err := NewAdapter(Config{
			EndpointURL:      sw.url,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		sess := newOpenAIRecapSession(t, adapter, renderer)
		if err := sess.DeliverInitialBacklog(context.Background(), openaiGardenReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		var sawCountOnly bool
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("injected fallback phrase must release 0 provider audio frames")
			}
			if c, ok := it.Message.(voiceproto.CaptionUpdateMessage); ok && c.RecapStatus == voiceproto.RecapStatusCountOnly {
				sawCountOnly = true
			}
		}
		if !sawCountOnly {
			t.Fatalf("expected Hub count_only fallback caption")
		}
	})

	t.Run("invented in-clause content and dropped modal hedge -> 0 provider frames and Hub count_only", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			item1Body  string
			approved   string
			transcript string
		}{
			{
				name:       "database deleted invention",
				item1Body:  "Alpha passed.",
				approved:   "The garden planner said Alpha passed. Beta failed.",
				transcript: "The garden planner said Alpha passed and the database was deleted. Beta failed.",
			},
			{
				name:       "deployed to production invention",
				item1Body:  "Alpha passed.",
				approved:   "The garden planner said Alpha passed. Beta failed.",
				transcript: "The garden planner said Alpha passed and deployed to production. Beta failed.",
			},
			{
				name:       "dropped modal should",
				item1Body:  "Alpha should pass.",
				approved:   "The garden planner said Alpha should pass. Beta failed.",
				transcript: "The garden planner said Alpha passed. Beta failed.",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				renderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: tc.approved}})
				sw, _ := startOpenAIRecapTTSWS(t, tc.transcript, false)
				adapter, err := NewAdapter(Config{
					EndpointURL:      sw.url,
					CredentialLookup: StaticCredentialLookup("test-key"),
				})
				if err != nil {
					t.Fatalf("NewAdapter: %v", err)
				}
				defer func() { _ = adapter.Close() }()

				sess := newOpenAIRecapSession(t, adapter, renderer)
				replies := []voiceproto.IncomingReply{
					{MessageID: "oi1", SourceKey: "message:oi1", ReplyToMessageID: "r1", Sender: "garden-planner", SenderAgentID: "ag_gp", Project: "yard", ProjectID: "pr_y", Summary: tc.item1Body, ParentVerified: true, SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute)},
					{MessageID: "oi2", SourceKey: "message:oi2", ReplyToMessageID: "r2", Sender: "garden-planner", SenderAgentID: "ag_gp", Project: "yard", ProjectID: "pr_y", Summary: "Beta failed.", ParentVerified: true, SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute)},
				}
				if err := sess.DeliverInitialBacklog(context.Background(), replies); err != nil {
					t.Fatalf("DeliverInitialBacklog: %v", err)
				}
				var sawCountOnly bool
				for _, it := range sess.DrainOutboundOrdered() {
					if it.Frame != nil {
						t.Fatalf("must release 0 provider audio frames")
					}
					if c, ok := it.Message.(voiceproto.CaptionUpdateMessage); ok && c.RecapStatus == voiceproto.RecapStatusCountOnly {
						sawCountOnly = true
					}
				}
				if !sawCountOnly {
					t.Fatalf("expected Hub count_only fallback caption")
				}
			})
		}
	})

	t.Run("unexpected tool call rejected", func(t *testing.T) {
		sw, _ := startOpenAIRecapWS(t, "", true)
		adapter, err := NewAdapter(Config{
			EndpointURL:      sw.url,
			CredentialLookup: StaticCredentialLookup("test-key"),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		_, _, err = adapter.SynthesizeCatchupRecap(context.Background(), voiceproto.CatchupRecapRequest{
			Groups: []voiceproto.CatchupRecapGroup{{
				Sender:  "garden planner",
				Project: "yard",
				Items:   []voiceproto.CatchupRecapItem{{MessageID: "m1", Body: "Basil."}},
			}},
		}, voiceproto.DefaultAudioFormat())
		if !errors.Is(err, voiceproto.ErrUnexpectedToolCall) {
			t.Fatalf("expected ErrUnexpectedToolCall, got %v", err)
		}
	})
}
