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
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/gorilla/websocket"
)

func newProactiveSummaryLoopbackSession(t *testing.T, adapter *Adapter, renderer replyrender.ReplyRenderer, allowed bool) (*voiceproto.Session, uint64) {
	t.Helper()
	now := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)
	sess := voiceproto.NewSession(adapter, voiceproto.NewSimDispatcher(nil), voiceproto.SessionConfig{
		SessionID:       "vs_openai_proactive_sum",
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
	})
	sess.SetReplyRenderer(renderer, "listener-1", allowed)
	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityReplyRendererV1, voiceproto.CapabilityPlayRetryV1},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if err := sess.HandleActivityUpdate(context.Background(), voiceproto.ActivityUpdateMessage{
		V:        voiceproto.ProtocolVersion,
		Type:     voiceproto.TypeActivityUpdate,
		Epoch:    ready.Epoch,
		Presence: voiceproto.PresenceActive,
	}); err != nil {
		t.Fatalf("HandleActivityUpdate: %v", err)
	}
	return sess, ready.Epoch
}

func startEchoOpenAIServer(t *testing.T) (*scriptedWS, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var requests []string
	sw := startScriptedWS(t, func(_ int, conn *websocket.Conn) {
		toolFree, err := doGAHandshake(conn)
		if err != nil || !toolFree {
			return
		}
		text, err := readSynthesisTextUntilResponseCreate(conn)
		if err != nil {
			return
		}
		mu.Lock()
		requests = append(requests, text)
		mu.Unlock()
		pcm := makeDeterministicPCM(0xBEEF0010, voiceproto.DefaultAudioFormat(), 3)
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_ps"}})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": "resp_ps", "delta": base64.StdEncoding.EncodeToString(pcm)})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "resp_ps", "transcript": text})
		_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_ps", "status": "completed"}})
	})
	return sw, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...)
	}
}

func TestLoopback_ProactiveSummary(t *testing.T) {
	body220 := strings.Repeat("a", 219) + "."
	body221 := strings.Repeat("a", 220) + "."
	if utf8.RuneCountInString(body220) != replyrender.DefaultShortReplyMaxRunes ||
		utf8.RuneCountInString(body221) != replyrender.DefaultShortReplyMaxRunes+1 {
		t.Fatalf("unexpected length fixture sizes: %d, %d", utf8.RuneCountInString(body220), utf8.RuneCountInString(body221))
	}

	const (
		body2Sent        = "The nightly build finished cleanly. Staging deploy starts at noon."
		body3Sent        = "The nightly build finished cleanly. Staging deploy starts at noon. Please confirm the release notes before launch."
		denseList        = "Completed workers: alpha, beta, gamma, delta."
		complexMsg       = "Two things: approve the budget by Friday, and don't merge the branch unless QA signs off. Also check staging metrics before launch. Confirm once security signs off."
		pairedDueMsg     = "Please submit the budget by Friday and send the report by Monday. The team has finished reviewing the previous quarter and gathered the figures. We have added the charts to the shared folder."
		deadlineFirstMsg = "By Friday, budget; by Monday, report. The team has finished reviewing the previous quarter and gathered the figures. We have added the charts to the shared folder."
	)

	type tc struct {
		name            string
		reply           voiceproto.IncomingReply
		rendererAllowed bool
		rendererNil     bool
		modelOut        string
		wantCalls       int64
		wantSpoken      string
		wantHasSummary  bool
		wantRendition   voiceproto.RenditionKind
	}

	cases := []tc{
		{
			name: "one_word_confirmed_proactive_bypasses",
			reply: voiceproto.IncomingReply{
				MessageID: "m-one", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: "Done", FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Should not be called.",
			wantCalls:       0,
			wantSpoken:      "New message from scout. Done",
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "length_boundary_220_bypasses",
			reply: voiceproto.IncomingReply{
				MessageID: "m-220", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: body220, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout sent a long status update.",
			wantCalls:       0,
			wantSpoken:      "New message from scout. " + body220,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "length_boundary_221_summarized",
			reply: voiceproto.IncomingReply{
				MessageID: "m-221", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: body221, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout sent a long status update.",
			wantCalls:       1,
			wantSpoken:      "Scout sent a long status update.",
			wantHasSummary:  true,
			wantRendition:   voiceproto.RenditionSummary,
		},
		{
			name: "sentence_boundary_2_bypasses",
			reply: voiceproto.IncomingReply{
				MessageID: "m-s2", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: body2Sent, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says the build finished and staging deploys at noon.",
			wantCalls:       0,
			wantSpoken:      "New message from scout. " + body2Sent,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "sentence_boundary_3_summarized",
			reply: voiceproto.IncomingReply{
				MessageID: "m-s3", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: body3Sent, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says the build finished and staging deploys at noon; please confirm the release notes before launch.",
			wantCalls:       1,
			wantSpoken:      "Scout says the build finished and staging deploys at noon; please confirm the release notes before launch.",
			wantHasSummary:  true,
			wantRendition:   voiceproto.RenditionSummary,
		},
		{
			name: "dense_list_summarized",
			reply: voiceproto.IncomingReply{
				MessageID: "m-list", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: denseList, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout reports four workers finished: alpha, beta, gamma, and delta.",
			wantCalls:       1,
			wantSpoken:      "Scout reports four workers finished: alpha, beta, gamma, and delta.",
			wantHasSummary:  true,
			wantRendition:   voiceproto.RenditionSummary,
		},
		{
			name: "renderer_disabled_falls_back_safely",
			reply: voiceproto.IncomingReply{
				MessageID: "m-off", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: denseList, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: false,
			modelOut:        "Should not be called.",
			wantCalls:       0,
			wantSpoken:      "New message from scout. " + denseList,
			wantHasSummary:  false,
			wantRendition:   "",
		},
		{
			name: "renderer_unconfigured_falls_back_safely",
			reply: voiceproto.IncomingReply{
				MessageID: "m-unconf", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: denseList, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			rendererNil:     true,
			wantCalls:       0,
			wantSpoken:      "New message from scout. " + denseList,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "faithful_complex_proactive_summarized",
			reply: voiceproto.IncomingReply{
				MessageID: "m-faithful", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: complexMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to approve the budget by Friday, don't merge the branch unless QA signs off, and check staging metrics.",
			wantCalls:       1,
			wantSpoken:      "Scout says to approve the budget by Friday, don't merge the branch unless QA signs off, and check staging metrics.",
			wantHasSummary:  true,
			wantRendition:   voiceproto.RenditionSummary,
		},
		{
			name: "unsafe_summary_falls_back_to_original",
			reply: voiceproto.IncomingReply{
				MessageID: "m-unsafe", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: complexMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			// Drops negation ("don't merge ... unless QA signs off").
			modelOut:       "Scout says to approve the budget by Friday and merge the branch.",
			wantCalls:      1,
			wantSpoken:     "New message from scout. " + complexMsg,
			wantHasSummary: false,
			wantRendition:  voiceproto.RenditionFull,
		},
		{
			name: "unsafe_wrong_deadline_day_falls_back_to_original",
			reply: voiceproto.IncomingReply{
				MessageID: "m-wrong-day", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: complexMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to approve the budget by Thursday, don't merge the branch unless QA signs off, and check staging metrics.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + complexMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "unsafe_polarity_reversal_with_unrelated_no_falls_back",
			reply: voiceproto.IncomingReply{
				MessageID: "m-reversal", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: complexMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to approve the budget by Friday and merge the branch unless QA signs off. No other changes.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + complexMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "unsafe_flipped_approval_condition_falls_back",
			reply: voiceproto.IncomingReply{
				MessageID: "m-wrong-cond", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: complexMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to approve the budget by Friday and don't merge the branch unless QA refuses.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + complexMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "unsafe_unrelated_negation_borrowed_falls_back",
			reply: voiceproto.IncomingReply{
				MessageID: "m-unrel-neg", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: complexMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to approve the budget by Friday, don't review staging metrics, and merge the branch unless QA signs off.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + complexMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "unsafe_wrong_approver_finance_falls_back",
			reply: voiceproto.IncomingReply{
				MessageID: "m-wrong-appr", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: complexMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to approve the budget by Friday, don't merge the branch unless Finance signs off, and check staging metrics.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + complexMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "unsafe_conflicting_repeat_action_falls_back",
			reply: voiceproto.IncomingReply{
				MessageID: "m-repeat-verb", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: complexMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to approve the budget by Friday, don't merge the branch unless QA signs off, but merge the branch now.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + complexMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "paired_deadlines_reordered_summarized",
			reply: voiceproto.IncomingReply{
				MessageID: "m-pair-reorder", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: pairedDueMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to send the report by Monday and submit the budget by Friday.",
			wantCalls:       1,
			wantSpoken:      "Scout says to send the report by Monday and submit the budget by Friday.",
			wantHasSummary:  true,
			wantRendition:   voiceproto.RenditionSummary,
		},
		{
			name: "unsafe_paired_deadlines_swapped_falls_back",
			reply: voiceproto.IncomingReply{
				MessageID: "m-pair-swap", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: pairedDueMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to submit the budget by Monday and send the report by Friday.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + pairedDueMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "unsafe_paired_deadlines_dropped_falls_back",
			reply: voiceproto.IncomingReply{
				MessageID: "m-pair-drop", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: pairedDueMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says to submit the budget by Friday and send the report.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + pairedDueMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "deadline_first_same_order_summarized",
			reply: voiceproto.IncomingReply{
				MessageID: "m-df-same", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: deadlineFirstMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says by Friday, budget; by Monday, report.",
			wantCalls:       1,
			wantSpoken:      "Scout says by Friday, budget; by Monday, report.",
			wantHasSummary:  true,
			wantRendition:   voiceproto.RenditionSummary,
		},
		{
			name: "deadline_first_reordered_summarized",
			reply: voiceproto.IncomingReply{
				MessageID: "m-df-reorder", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: deadlineFirstMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says by Monday, report; by Friday, budget.",
			wantCalls:       1,
			wantSpoken:      "Scout says by Monday, report; by Friday, budget.",
			wantHasSummary:  true,
			wantRendition:   voiceproto.RenditionSummary,
		},
		{
			name: "unsafe_deadline_first_swapped_falls_back",
			reply: voiceproto.IncomingReply{
				MessageID: "m-df-swap", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: deadlineFirstMsg, FrameCount: 3, Proactive: true,
			},
			rendererAllowed: true,
			modelOut:        "Scout says by Monday budget, by Friday report.",
			wantCalls:       1,
			wantSpoken:      "New message from scout. " + deadlineFirstMsg,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
		{
			name: "ordinary_reply_missing_parent_not_proactive",
			reply: voiceproto.IncomingReply{
				MessageID: "m-ord", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
				Summary: denseList, FrameCount: 3, Proactive: false,
			},
			rendererAllowed: true,
			modelOut:        "Should not be called.",
			wantCalls:       0,
			wantSpoken:      "New message from scout. " + denseList,
			wantHasSummary:  false,
			wantRendition:   voiceproto.RenditionFull,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw, gotRequests := startEchoOpenAIServer(t)
			adapter, err := NewAdapter(Config{EndpointURL: sw.url, CredentialLookup: StaticCredentialLookup("test-key")})
			if err != nil {
				t.Fatalf("NewAdapter: %v", err)
			}
			defer func() { _ = adapter.Close() }()

			gen := &replyrender.FakeGenerator{Response: tc.modelOut}
			var renderer replyrender.ReplyRenderer
			if !tc.rendererNil {
				renderer = replyrender.NewRenderer(replyrender.Config{Generator: gen})
			}
			sess, _ := newProactiveSummaryLoopbackSession(t, adapter, renderer, tc.rendererAllowed)

			if err := sess.DeliverDelayedReply(context.Background(), tc.reply); err != nil {
				t.Fatalf("DeliverDelayedReply: %v", err)
			}
			if gen.Calls() != tc.wantCalls {
				t.Fatalf("renderer calls = %d, want %d", gen.Calls(), tc.wantCalls)
			}
			reqs := gotRequests()
			if len(reqs) != 1 || reqs[0] != tc.wantSpoken {
				t.Fatalf("spoken requests = %q, want [%q]", reqs, tc.wantSpoken)
			}

			var lastCard voiceproto.ReplyCardMessage
			var lastCap voiceproto.CaptionUpdateMessage
			for _, m := range sess.OutboundMessages() {
				switch msg := m.(type) {
				case voiceproto.ReplyCardMessage:
					if msg.MessageID == tc.reply.MessageID {
						lastCard = msg
					}
				case voiceproto.CaptionUpdateMessage:
					lastCap = msg
				}
			}
			if lastCard.Summary != tc.reply.Summary {
				t.Errorf("card Summary mutated: got %q, want %q", lastCard.Summary, tc.reply.Summary)
			}
			if lastCard.HasSummary != tc.wantHasSummary || lastCard.ActiveRendition != tc.wantRendition {
				t.Errorf("card HasSummary=%v ActiveRendition=%q, want %v/%q", lastCard.HasSummary, lastCard.ActiveRendition, tc.wantHasSummary, tc.wantRendition)
			}
			if lastCap.Text != tc.wantSpoken {
				t.Errorf("caption = %q, want %q", lastCap.Text, tc.wantSpoken)
			}
		})
	}
}

func TestLoopback_ProactiveSummary_ManualRetryAndFullReadBypass(t *testing.T) {
	const (
		orig    = "Two things: approve the budget by Friday, and don't merge the branch unless QA signs off. Also check staging metrics before launch. Confirm once security signs off."
		summary = "Scout says to approve the budget by Friday, don't merge the branch unless QA signs off, and check staging metrics."
		full    = "Here's what scout said. " + orig
	)
	sw, gotRequests := startEchoOpenAIServer(t)
	adapter, err := NewAdapter(Config{EndpointURL: sw.url, CredentialLookup: StaticCredentialLookup("test-key")})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	gen := &replyrender.FakeGenerator{Response: summary}
	renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
	sess, epoch := newProactiveSummaryLoopbackSession(t, adapter, renderer, true)

	if err := sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID: "m-pro-1", Sender: "scout", SenderAgentID: "ag-scout", Project: "red",
		Summary: orig, FrameCount: 3, Proactive: true,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	finishLastReplyPlayback(t, sess, epoch)

	// Manual retry (cached summary, 0 extra model calls, preserves attribution).
	if err := sess.HandleCardAction(context.Background(), voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: epoch,
		MessageID: "m-pro-1", Action: voiceproto.CardActionSelected,
		Rendition: voiceproto.RenditionSummary, AttemptID: "pa-1",
	}); err != nil {
		t.Fatalf("manual retry: %v", err)
	}
	finishLastReplyPlayback(t, sess, epoch)

	// Full-read bypass ("Read full reply" plays the original, 0 extra model calls).
	if err := sess.HandleCardAction(context.Background(), voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: epoch,
		MessageID: "m-pro-1", Action: voiceproto.CardActionSelected,
		Rendition: voiceproto.RenditionFull, AttemptID: "pa-2",
	}); err != nil {
		t.Fatalf("full read: %v", err)
	}

	if gen.Calls() != 1 {
		t.Fatalf("renderer calls = %d, want 1", gen.Calls())
	}
	wantSeq := []string{summary, summary, full}
	reqs := gotRequests()
	if strings.Join(reqs, "|") != strings.Join(wantSeq, "|") {
		t.Fatalf("spoken requests = %q, want %q", reqs, wantSeq)
	}
}
