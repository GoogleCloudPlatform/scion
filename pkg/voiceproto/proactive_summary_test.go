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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

const (
	proactiveComplexBody = "Two things: approve the budget by Friday, and don't merge the branch unless QA signs off. Also check the staging metrics before release. Let me know once security signs off on the rollout."
	proactiveDenseList   = "Completed workers: alpha, beta, gamma, delta."
	proactiveWantSummary = "Scout says to approve the budget by Friday, don't merge the branch unless QA signs off, and check staging metrics."
)

func TestSession_ProactiveSummary_ProvenanceAndBoundaries(t *testing.T) {
	ctx := context.Background()

	t.Run("ordinary_reply_missing_parent_not_treated_as_proactive", func(t *testing.T) {
		gen := &replyrender.FakeGenerator{Response: proactiveWantSummary}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		sess, _ := newPresentSession(t, NewSimProvider(), []string{CapabilityReplyRendererV1}, renderer, true)

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:     "msg-ord-unlinked",
			Sender:        "scout",
			SenderAgentID: "agent-scout",
			Project:       "red",
			Summary:       proactiveComplexBody,
			FrameCount:    4,
			Proactive:     false,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		if gen.Calls() != 0 {
			t.Fatalf("ordinary reply with missing parent invoked renderer: calls=%d", gen.Calls())
		}
		var lastCard ReplyCardMessage
		for _, it := range sess.DrainOutboundOrdered() {
			if c, ok := it.Message.(ReplyCardMessage); ok {
				lastCard = c
			}
		}
		if lastCard.HasSummary || lastCard.ActiveRendition != RenditionFull {
			t.Errorf("card HasSummary=%v ActiveRendition=%q, want false/full", lastCard.HasSummary, lastCard.ActiveRendition)
		}
	})

	t.Run("proactive_flag_with_dangling_reply_to_id_not_treated_as_proactive", func(t *testing.T) {
		gen := &replyrender.FakeGenerator{Response: proactiveWantSummary}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		sess, _ := newPresentSession(t, NewSimProvider(), []string{CapabilityReplyRendererV1}, renderer, true)

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:        "msg-dangling",
			ReplyToMessageID: "req-unauthorized",
			Sender:           "scout",
			SenderAgentID:    "agent-scout",
			Project:          "red",
			Summary:          proactiveComplexBody,
			FrameCount:       4,
			Proactive:        true,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		if gen.Calls() != 0 {
			t.Fatalf("reply with unauthorized ReplyToMessageID invoked renderer: calls=%d", gen.Calls())
		}
	})

	t.Run("one_word_confirmed_proactive_bypasses_and_keeps_intro_copy", func(t *testing.T) {
		gen := &replyrender.FakeGenerator{Response: "Should never be called."}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		sess, ready := newPresentSession(t, NewSimProvider(), []string{CapabilityReplyRendererV1}, renderer, true)

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:     "msg-p1",
			Sender:        "scout",
			SenderAgentID: "agent-scout",
			Project:       "red",
			Summary:       "Red",
			FrameCount:    4,
			Proactive:     true,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply p1: %v", err)
		}
		if gen.Calls() != 0 {
			t.Fatalf("one-word proactive message invoked renderer: calls=%d", gen.Calls())
		}
		var cap1 CaptionUpdateMessage
		var pb1 PlaybackStartMessage
		for _, it := range sess.DrainOutboundOrdered() {
			switch m := it.Message.(type) {
			case CaptionUpdateMessage:
				cap1 = m
			case PlaybackStartMessage:
				if m.Kind == PlaybackKindReply {
					pb1 = m
				}
			}
		}
		if cap1.Text != "New message from scout. Red" {
			t.Fatalf("first proactive caption = %q, want %q", cap1.Text, "New message from scout. Red")
		}
		if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
			PlaybackID: pb1.PlaybackID, Generation: pb1.Generation, Seq: 3, Status: PlaybackAckCompleted,
		}); err != nil {
			t.Fatalf("ack p1: %v", err)
		}

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:     "msg-p2",
			Sender:        "scout",
			SenderAgentID: "agent-scout",
			Project:       "red",
			Summary:       "Blue",
			FrameCount:    4,
			Proactive:     true,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply p2: %v", err)
		}
		if gen.Calls() != 0 {
			t.Fatalf("continuation short proactive message invoked renderer: calls=%d", gen.Calls())
		}
		var cap2 CaptionUpdateMessage
		for _, it := range sess.DrainOutboundOrdered() {
			if c, ok := it.Message.(CaptionUpdateMessage); ok {
				cap2 = c
			}
		}
		if cap2.Text != "scout says Blue" {
			t.Fatalf("continuation proactive caption = %q, want %q", cap2.Text, "scout says Blue")
		}
	})

	t.Run("confirmed_proactive_summarized_full_read_and_manual_retry_focus_bind", func(t *testing.T) {
		gen := &replyrender.FakeGenerator{Response: proactiveWantSummary}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		sess, ready := newPresentSession(t, NewSimProvider(), []string{CapabilityReplyRendererV1, CapabilityPlayRetryV1}, renderer, true)

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:     "msg-pro-long",
			Sender:        "scout",
			SenderAgentID: "agent-scout",
			Project:       "red",
			Summary:       proactiveComplexBody,
			FrameCount:    4,
			Proactive:     true,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		if gen.Calls() != 1 {
			t.Fatalf("renderer calls = %d, want 1", gen.Calls())
		}

		var card ReplyCardMessage
		var pb PlaybackStartMessage
		var capMsg CaptionUpdateMessage
		for _, it := range sess.DrainOutboundOrdered() {
			switch m := it.Message.(type) {
			case ReplyCardMessage:
				card = m
			case PlaybackStartMessage:
				if m.Kind == PlaybackKindReply {
					pb = m
				}
			case CaptionUpdateMessage:
				capMsg = m
			}
		}
		if card.Summary != proactiveComplexBody {
			t.Errorf("original card summary mutated: %q", card.Summary)
		}
		if !card.HasSummary || card.ActiveRendition != RenditionSummary {
			t.Errorf("card HasSummary=%v ActiveRendition=%q, want true/summary", card.HasSummary, card.ActiveRendition)
		}
		if pb.Rendition != RenditionSummary {
			t.Errorf("playback rendition=%q, want summary", pb.Rendition)
		}
		if capMsg.Rendition != RenditionSummary || capMsg.Text != proactiveWantSummary {
			t.Errorf("caption = (%q, %q), want (summary, %q)", capMsg.Rendition, capMsg.Text, proactiveWantSummary)
		}
		if strings.Count(strings.ToLower(capMsg.Text), "scout") != 1 {
			t.Errorf("expected single attribution in %q", capMsg.Text)
		}

		// Manual retry reuses cached summary (0 new calls), preserves attribution,
		// and binds exact follow-up focus to the source proactive message.
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V:         ProtocolVersion,
			Type:      TypeCardAction,
			Epoch:     ready.Epoch,
			MessageID: "msg-pro-long",
			Action:    CardActionSelected,
			Rendition: RenditionSummary,
			AttemptID: "pa-retry",
		}); err != nil {
			t.Fatalf("manual retry: %v", err)
		}
		if gen.Calls() != 1 {
			t.Fatalf("manual retry re-invoked renderer: calls=%d, want 1", gen.Calls())
		}
		sess.mu.Lock()
		focus := sess.recall.focus
		sess.mu.Unlock()
		if focus == nil || len(focus.Sources) != 1 || focus.Sources[0].MessageID != "msg-pro-long" {
			t.Fatalf("focus after manual retry = %+v, want bound to msg-pro-long", focus)
		}
		q, pre, reason := bindSingleFocusedSource(recall.Query{Exact: true}, focus.Sources[0], sess.clock())
		if reason != recall.FallbackReasonNone || pre != nil || q.SourceRef == nil || q.SourceRef.MessageID != "msg-pro-long" {
			t.Fatalf("exact follow-up bind = (ref=%+v, pre=%+v, reason=%v), want bound to msg-pro-long", q.SourceRef, pre, reason)
		}

		// Read full reply bypasses renderer completely and plays original.
		_ = sess.DrainOutboundOrdered()
		if err := sess.HandleCardAction(ctx, CardActionMessage{
			V:         ProtocolVersion,
			Type:      TypeCardAction,
			Epoch:     ready.Epoch,
			MessageID: "msg-pro-long",
			Action:    CardActionSelected,
			Rendition: RenditionFull,
			AttemptID: "pa-full",
		}); err != nil {
			t.Fatalf("full read: %v", err)
		}
		if gen.Calls() != 1 {
			t.Fatalf("full read invoked renderer: calls=%d, want 1", gen.Calls())
		}
		var fullCap CaptionUpdateMessage
		for _, it := range sess.DrainOutboundOrdered() {
			if c, ok := it.Message.(CaptionUpdateMessage); ok {
				fullCap = c
			}
		}
		if fullCap.Rendition != RenditionFull || !strings.Contains(fullCap.Text, "approve the budget by Friday") {
			t.Fatalf("full read caption = (%q, %q)", fullCap.Rendition, fullCap.Text)
		}
		if strings.Contains(strings.ToLower(fullCap.Text), "new message") {
			t.Errorf("manual full read must not say new: %q", fullCap.Text)
		}
	})

	t.Run("unsafe_summary_falls_back_to_original_with_proactive_intro", func(t *testing.T) {
		gen := &replyrender.FakeGenerator{
			Response: "Scout says to approve the budget by Friday and merge the branch.",
		}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		sess, _ := newPresentSession(t, NewSimProvider(), []string{CapabilityReplyRendererV1}, renderer, true)

		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:     "msg-unsafe",
			Sender:        "scout",
			SenderAgentID: "agent-scout",
			Project:       "red",
			Summary:       proactiveComplexBody,
			FrameCount:    4,
			Proactive:     true,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply: %v", err)
		}
		if gen.Calls() != 1 {
			t.Fatalf("renderer calls = %d, want 1", gen.Calls())
		}
		var card ReplyCardMessage
		var capMsg CaptionUpdateMessage
		for _, it := range sess.DrainOutboundOrdered() {
			switch m := it.Message.(type) {
			case ReplyCardMessage:
				card = m
			case CaptionUpdateMessage:
				capMsg = m
			}
		}
		if card.HasSummary || card.ActiveRendition != RenditionFull {
			t.Errorf("unsafe fallback card = HasSummary:%v ActiveRendition:%q, want false/full", card.HasSummary, card.ActiveRendition)
		}
		if !strings.HasPrefix(capMsg.Text, "New message from scout. ") || !strings.Contains(capMsg.Text, "don't merge the branch unless QA signs off") {
			t.Errorf("unsafe fallback caption = %q", capMsg.Text)
		}
	})

	t.Run("renderer_disabled_or_unconfigured_falls_back_safely", func(t *testing.T) {
		// Disabled (allowed=false)
		gen := &replyrender.FakeGenerator{Response: proactiveWantSummary}
		renderer := replyrender.NewRenderer(replyrender.Config{Generator: gen})
		sessOff, _ := newPresentSession(t, NewSimProvider(), []string{CapabilityReplyRendererV1}, renderer, false)
		if err := sessOff.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:  "msg-off",
			Sender:     "scout",
			Project:    "red",
			Summary:    proactiveDenseList,
			FrameCount: 4,
			Proactive:  true,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply off: %v", err)
		}
		if gen.Calls() != 0 {
			t.Fatalf("disabled renderer called %d times, want 0", gen.Calls())
		}

		// Unconfigured (renderer=nil)
		sessNil, _ := newPresentSession(t, NewSimProvider(), []string{CapabilityReplyRendererV1}, nil, true)
		if err := sessNil.DeliverDelayedReply(ctx, IncomingReply{
			MessageID:  "msg-nil",
			Sender:     "scout",
			Project:    "red",
			Summary:    proactiveDenseList,
			FrameCount: 4,
			Proactive:  true,
		}); err != nil {
			t.Fatalf("DeliverDelayedReply nil: %v", err)
		}
		var capNil CaptionUpdateMessage
		for _, it := range sessNil.DrainOutboundOrdered() {
			if c, ok := it.Message.(CaptionUpdateMessage); ok {
				capNil = c
			}
		}
		if !strings.HasPrefix(capNil.Text, "New message from scout. ") {
			t.Errorf("unconfigured caption = %q, want proactive intro", capNil.Text)
		}
	})
}
