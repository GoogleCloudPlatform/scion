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

package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/gorilla/websocket"
)

func newGeminiRecapSession(t *testing.T, adapter *Adapter, renderer replyrender.ReplyRenderer) *voiceproto.Session {
	t.Helper()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	sess := voiceproto.NewSession(adapter, voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
		SessionID:       "vs_gemini_recap",
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
	})
	if renderer != nil {
		sess.SetReplyRenderer(renderer, "gemini-recap-user", true)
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

func geminiGardenReplies(now time.Time) []voiceproto.IncomingReply {
	return []voiceproto.IncomingReply{
		{
			MessageID:          "g_win",
			SourceKey:          "message:g_win",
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
			MessageID:          "g_pat",
			SourceKey:          "message:g_pat",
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
			MessageID:          "g_bor",
			SourceKey:          "message:g_bor",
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

func TestSession_GeminiGroupedCatchup_FirstProofAndFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("first proof: 3 garden replies -> 1 natural recap, 1 attribution, 0 cues", func(t *testing.T) {
		const natural = "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
		gen := &replyrender.FakeGenerator{Response: natural}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		ss := newSynthServer(t, func(turnText string) *string {
			if strings.Contains(turnText, `"groups"`) {
				t.Errorf("FORBIDDEN: Gemini Realtime received JSON groups recap prompt instead of verified summary TTS: %q", turnText)
			}
			if !strings.Contains(turnText, natural) {
				t.Errorf("expected Gemini TTS turn to contain approved summary %q, got %q", natural, turnText)
			}
			return strPtr(natural)
		})
		adapter := newSynthAdapter(t, ss)
		sess := newGeminiRecapSession(t, adapter, renderer)

		if err := sess.DeliverInitialBacklog(context.Background(), geminiGardenReplies(now)); err != nil {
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
		if conns, turns := ss.counts(); conns != 1 || turns != 1 {
			t.Fatalf("expected 1 isolated Gemini TTS turn, got conns=%d turns=%d", conns, turns)
		}
	})

	t.Run("unconfigured renderer fails closed to count_only with 0 Gemini turns", func(t *testing.T) {
		ss := newSynthServer(t, func(string) *string {
			t.Errorf("expected 0 Gemini turns when renderer is unconfigured")
			return strPtr("")
		})
		adapter := newSynthAdapter(t, ss)
		sess := newGeminiRecapSession(t, adapter, nil)
		if err := sess.DeliverInitialBacklog(context.Background(), geminiGardenReplies(now)); err != nil {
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
		if conns, turns := ss.counts(); conns != 0 || turns != 0 {
			t.Fatalf("expected 0 Gemini turns when renderer unconfigured, got conns=%d turns=%d", conns, turns)
		}
	})

	t.Run("swapped garden herbs -> 0 provider frames and Hub count_only", func(t *testing.T) {
		const approved = "The garden planner picked basil for the window, mint for the patio, and thyme for the border."
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: &replyrender.FakeGenerator{Response: approved}})
		ss := newSynthServer(t, func(string) *string {
			return strPtr("The garden planner picked mint for the window, basil for the patio, and thyme for the border.")
		})
		adapter := newSynthAdapter(t, ss)
		sess := newGeminiRecapSession(t, adapter, renderer)

		if err := sess.DeliverInitialBacklog(context.Background(), geminiGardenReplies(now)); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		var sawCountOnly bool
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("swapped garden herbs must release 0 provider audio frames")
			}
			if pb, ok := it.Message.(voiceproto.PlaybackStartMessage); ok {
				t.Fatalf("expected 0 playback.start on swapped garden herbs, got %+v", pb)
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
		ss := newSynthServer(t, func(string) *string {
			return strPtr("Build bot said Alpha failed and Beta passed.")
		})
		adapter := newSynthAdapter(t, ss)
		sess := newGeminiRecapSession(t, adapter, renderer)

		replies := []voiceproto.IncomingReply{
			{MessageID: "a1", SourceKey: "message:a1", ReplyToMessageID: "ra1", Sender: "build-bot", SenderAgentID: "ag_b", Project: "core", ProjectID: "pr_c", Summary: "Alpha passed.", ParentVerified: true, SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute)},
			{MessageID: "a2", SourceKey: "message:a2", ReplyToMessageID: "ra2", Sender: "build-bot", SenderAgentID: "ag_b", Project: "core", ProjectID: "pr_c", Summary: "Beta failed.", ParentVerified: true, SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute)},
		}
		if err := sess.DeliverInitialBacklog(context.Background(), replies); err != nil {
			t.Fatalf("DeliverInitialBacklog: %v", err)
		}

		var sawCountOnly bool
		for _, it := range sess.DrainOutboundOrdered() {
			if it.Frame != nil {
				t.Fatalf("swapped outcome facts must release 0 provider audio frames")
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
		ss := newSynthServer(t, func(string) *string {
			return strPtr("You have 3 replies. Select a reply to hear the details.")
		})
		adapter := newSynthAdapter(t, ss)
		sess := newGeminiRecapSession(t, adapter, renderer)

		if err := sess.DeliverInitialBacklog(context.Background(), geminiGardenReplies(now)); err != nil {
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
				ss := newSynthServer(t, func(string) *string { return strPtr(tc.transcript) })
				adapter := newSynthAdapter(t, ss)
				sess := newGeminiRecapSession(t, adapter, renderer)
				replies := []voiceproto.IncomingReply{
					{MessageID: "gi1", SourceKey: "message:gi1", ReplyToMessageID: "r1", Sender: "garden-planner", SenderAgentID: "ag_gp", Project: "yard", ProjectID: "pr_y", Summary: tc.item1Body, ParentVerified: true, SensitivityChecked: true, CreatedAt: now.Add(-2 * time.Minute)},
					{MessageID: "gi2", SourceKey: "message:gi2", ReplyToMessageID: "r2", Sender: "garden-planner", SenderAgentID: "ag_gp", Project: "yard", ProjectID: "pr_y", Summary: "Beta failed.", ParentVerified: true, SensitivityChecked: true, CreatedAt: now.Add(-1 * time.Minute)},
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
}

func TestGemini_SynthesizeCatchupRecap_RejectsUnexpectedToolCall(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var setup map[string]any
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		var turn map[string]any
		if err := conn.ReadJSON(&turn); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []map[string]any{
					{"id": "fc1", "name": "send_agent_message", "args": map[string]any{}},
				},
			},
		})
	}))
	defer srv.Close()

	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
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
	if !errors.Is(err, ErrUnexpectedToolCall) {
		raw, _ := json.Marshal(err)
		t.Fatalf("expected ErrUnexpectedToolCall, got %v (%s)", err, raw)
	}
}
