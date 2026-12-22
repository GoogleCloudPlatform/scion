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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// strictLegacyV1ReplyCard mirrors the exact pre-feed-correlation v1 wire shape.
// Decoding with DisallowUnknownFields proves an unupgraded strict v1 decoder
// never fails on Hub emissions when FeedCorrelation is false.
type strictLegacyV1ReplyCard struct {
	V             int               `json:"v"`
	Type          MessageType       `json:"type"`
	Epoch         uint64            `json:"epoch"`
	MessageID     string            `json:"message_id"`
	Sender        string            `json:"sender"`
	Project       string            `json:"project"`
	Summary       string            `json:"summary"`
	Link          string            `json:"link,omitempty"`
	ArrivalSeq    uint64            `json:"arrival_seq"`
	PlaybackState CardPlaybackState `json:"playback_state"`
	HasRemainder  bool              `json:"has_remainder,omitempty"`
}

// strictLegacyV1CaptionUpdate mirrors the exact pre-feed-correlation v1 wire shape.
type strictLegacyV1CaptionUpdate struct {
	V           int            `json:"v"`
	Type        MessageType    `json:"type"`
	Epoch       uint64         `json:"epoch"`
	Speaker     CaptionSpeaker `json:"speaker"`
	SpanID      string         `json:"span_id"`
	Seq         uint64         `json:"seq"`
	Text        string         `json:"text"`
	Final       bool           `json:"final"`
	Interrupted bool           `json:"interrupted,omitempty"`
	PlaybackID  string         `json:"playback_id,omitempty"`
	Generation  uint64         `json:"generation,omitempty"`
}

func decodeStrictLegacyJSON(t *testing.T, raw []byte, dst any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		t.Fatalf("strict legacy v1 decoder rejected Hub JSON %s: %v", string(raw), err)
	}
}

type scriptedFeedProvider struct {
	planFn     func(req UtteranceRequest) ProviderPlan
	receiptFn  func(toolCallID string, receipt ToolResultMessage) SpokenResponse
	receiptErr error
	synthErr   error
}

func (p *scriptedFeedProvider) PlanUtterance(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
	if p.planFn != nil {
		return p.planFn(req), nil
	}
	return ProviderPlan{}, nil
}

func (p *scriptedFeedProvider) RespondToReceipt(_ context.Context, toolCallID string, receipt ToolResultMessage) (SpokenResponse, error) {
	if p.receiptErr != nil {
		return SpokenResponse{}, p.receiptErr
	}
	if p.receiptFn != nil {
		return p.receiptFn(toolCallID, receipt), nil
	}
	return SpokenResponse{Text: "Sent to " + receipt.Recipient, FrameCount: 2}, nil
}

func (p *scriptedFeedProvider) SynthesizeSpeech(_ context.Context, _ string, _ string, format AudioFormat, frameCount int) ([][]byte, error) {
	if p.synthErr != nil {
		return nil, p.synthErr
	}
	if frameCount <= 0 {
		frameCount = 2
	}
	out := make([][]byte, frameCount)
	for i := range out {
		out[i] = make([]byte, format.BytesPerFrame())
	}
	return out, nil
}

type scriptedFeedDispatcher struct {
	dispatchFn func(req DispatchRequest) DispatchReceipt
}

func (d *scriptedFeedDispatcher) ResolveTarget(_ context.Context, _ ResolveTargetRequest) (ResolveTargetResult, error) {
	return ResolveTargetResult{Outcome: ResolveOutcomeDenied, Reason: "not implemented"}, nil
}

func (d *scriptedFeedDispatcher) Dispatch(_ context.Context, req DispatchRequest) (DispatchReceipt, error) {
	if d.dispatchFn != nil {
		return d.dispatchFn(req), nil
	}
	return DispatchReceipt{
		RequestID: req.RequestID,
		Outcome:   ToolOutcomeAccepted,
		MessageID: "disp-" + req.RequestID,
		Recipient: req.TargetHint,
		Project:   req.ProjectHint,
	}, nil
}

func (d *scriptedFeedDispatcher) Reconcile(_ context.Context, requestID string) (DispatchReceipt, error) {
	return DispatchReceipt{RequestID: requestID, Outcome: ToolOutcomeUnknown}, nil
}

func TestStrictLegacyV1BackwardsCompatibleEmission(t *testing.T) {
	ctx := context.Background()
	step := 0
	prov := &scriptedFeedProvider{
		planFn: func(req UtteranceRequest) ProviderPlan {
			step++
			switch step {
			case 1:
				return ProviderPlan{
					ToolCall: &ProviderToolCall{
						ProviderToolCallID: "ptc-1",
						RequestID:          req.RequestID,
						TargetHint:         "builder",
						ProjectHint:        "alpha",
						Body:               "check status",
					},
				}
			case 2:
				return ProviderPlan{DirectReply: "Which build agent did you mean?"}
			default:
				return ProviderPlan{}
			}
		},
	}
	disp := &scriptedFeedDispatcher{}

	// FeedCorrelation defaults to false for strict v1 clients.
	sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_legacy_v1"})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindWeb,
		Audio:      DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()

	// Turn 1: dispatch receipt + spoken confirmation caption.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "utt-1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req-1", "ask builder"); err != nil {
		t.Fatalf("HandleInputStart 1: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "utt-1", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd 1: %v", err)
	}

	// Complete receipt playback so Turn 2 can play cleanly.
	msgs, _ := sess.DrainOutbound()
	var pbStart PlaybackStartMessage
	var sawReceiptCaption bool
	for _, m := range msgs {
		switch tm := m.(type) {
		case PlaybackStartMessage:
			pbStart = tm
		case CaptionUpdateMessage:
			sawReceiptCaption = true
			raw, err := MarshalMessage(tm)
			if err != nil {
				t.Fatalf("MarshalMessage caption: %v", err)
			}
			var legacy strictLegacyV1CaptionUpdate
			decodeStrictLegacyJSON(t, raw, &legacy)
		}
	}
	if !sawReceiptCaption {
		t.Fatal("expected receipt caption")
	}
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
		PlaybackID: pbStart.PlaybackID, Generation: pbStart.Generation,
		Seq: int64(pbStart.TotalFrames - 1), Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck receipt: %v", err)
	}
	sess.DrainOutbound()

	// Turn 2: clarification-only DirectReply.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "utt-2", StreamID: 2, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req-2", "clarify"); err != nil {
		t.Fatalf("HandleInputStart 2: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "utt-2", StreamID: 2, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd 2: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	for _, m := range msgs {
		if tm, ok := m.(CaptionUpdateMessage); ok {
			raw, err := MarshalMessage(tm)
			if err != nil {
				t.Fatalf("MarshalMessage clarification caption: %v", err)
			}
			var legacy strictLegacyV1CaptionUpdate
			decodeStrictLegacyJSON(t, raw, &legacy)
		}
		if tm, ok := m.(PlaybackStartMessage); ok {
			_ = sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
				PlaybackID: tm.PlaybackID, Generation: tm.Generation,
				Seq: int64(tm.TotalFrames - 1), Status: PlaybackAckCompleted,
			})
		}
	}
	sess.DrainOutbound()

	// Turn 3: no-dispatch caption.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "utt-3", StreamID: 3, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req-3", "hmm"); err != nil {
		t.Fatalf("HandleInputStart 3: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "utt-3", StreamID: 3, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd 3: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	for _, m := range msgs {
		if tm, ok := m.(CaptionUpdateMessage); ok {
			raw, err := MarshalMessage(tm)
			if err != nil {
				t.Fatalf("MarshalMessage no-dispatch caption: %v", err)
			}
			var legacy strictLegacyV1CaptionUpdate
			decodeStrictLegacyJSON(t, raw, &legacy)
		}
	}

	// Delayed reply with ReplyToMessageID set on IncomingReply must still omit
	// reply_to_message_id when FeedCorrelation is false.
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID:        "reply-1",
		ReplyToMessageID: "disp-req-1",
		Sender:           "builder",
		Project:          "alpha",
		Summary:          "All tests passed.",
		FrameCount:       2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	var sawCard bool
	for _, m := range msgs {
		if card, ok := m.(ReplyCardMessage); ok {
			sawCard = true
			if card.ReplyToMessageID != "" {
				t.Fatalf("expected empty reply_to_message_id for strict v1 client, got %q", card.ReplyToMessageID)
			}
			raw, err := MarshalMessage(card)
			if err != nil {
				t.Fatalf("MarshalMessage card: %v", err)
			}
			var legacy strictLegacyV1ReplyCard
			decodeStrictLegacyJSON(t, raw, &legacy)
		}
	}
	if !sawCard {
		t.Fatal("expected reply.card")
	}
}

func TestFeedCorrelation_CaptionsReceiptsAndReplyLinkage(t *testing.T) {
	ctx := context.Background()
	step := 0
	prov := &scriptedFeedProvider{
		planFn: func(req UtteranceRequest) ProviderPlan {
			step++
			switch step {
			case 1:
				return ProviderPlan{
					ToolCall: &ProviderToolCall{
						ProviderToolCallID: "ptc-1",
						RequestID:          req.RequestID,
						TargetHint:         "builder",
						ProjectHint:        "alpha",
						Body:               "status 1",
					},
				}
			case 2:
				return ProviderPlan{DirectReply: "Which project?"}
			default:
				return ProviderPlan{}
			}
		},
	}
	disp := &scriptedFeedDispatcher{}
	sess := NewSession(prov, disp, SessionConfig{
		SessionID:       "vs_feed_v1",
		FeedCorrelation: true,
	})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()

	// Seed a pending reply while user is away so we can verify receipt playback
	// never acks or populates playback.message_ids with dispatch/reply IDs.
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceAway,
	}); err != nil {
		t.Fatalf("PresenceAway: %v", err)
	}
	if err := sess.DeliverDelayedReply(ctx, IncomingReply{
		MessageID:        "rep-pending",
		ReplyToMessageID: "disp-earlier",
		Sender:           "builder",
		Project:          "alpha",
		Summary:          "Earlier reply waiting.",
		FrameCount:       2,
	}); err != nil {
		t.Fatalf("DeliverDelayedReply pending: %v", err)
	}
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceActive,
	}); err != nil {
		t.Fatalf("PresenceActive: %v", err)
	}
	sess.DrainOutbound()

	// Turn 1: dispatch receipt -> playback.message_ids MUST be empty, caption MUST carry request_id & utterance_id.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "utt-disp-1", StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req-disp-1", "ask builder"); err != nil {
		t.Fatalf("HandleInputStart 1: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "utt-disp-1", StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd 1: %v", err)
	}

	msgs, _ := sess.DrainOutbound()
	var receiptPB PlaybackStartMessage
	var receiptCap CaptionUpdateMessage
	for _, m := range msgs {
		switch tm := m.(type) {
		case PlaybackStartMessage:
			if tm.Kind == PlaybackKindReceipt {
				receiptPB = tm
			}
		case CaptionUpdateMessage:
			receiptCap = tm
		}
	}
	if receiptPB.PlaybackID == "" {
		t.Fatal("expected receipt playback.start")
	}
	if len(receiptPB.MessageIDs) != 0 {
		t.Fatalf("receipt playback.message_ids must be empty (reply IDs only), got %v", receiptPB.MessageIDs)
	}
	if receiptCap.RequestID != "req-disp-1" || receiptCap.UtteranceID != "utt-disp-1" {
		t.Fatalf("receipt caption correlation = (req=%q, utt=%q), want (req-disp-1, utt-disp-1)", receiptCap.RequestID, receiptCap.UtteranceID)
	}
	if receiptCap.PlaybackID != receiptPB.PlaybackID || receiptCap.Generation != receiptPB.Generation || receiptCap.Epoch != ready.Epoch || receiptCap.SpanID == "" {
		t.Fatalf("receipt caption missing playback/epoch/span identity: %+v", receiptCap)
	}

	// Completing receipt playback MUST NOT ack any pending reply.
	if err := sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
		PlaybackID: receiptPB.PlaybackID, Generation: receiptPB.Generation,
		Seq: int64(receiptPB.TotalFrames - 1), Status: PlaybackAckCompleted,
	}); err != nil {
		t.Fatalf("HandlePlaybackAck receipt: %v", err)
	}
	if acks := sess.DrainReplyAcks(); len(acks) != 0 {
		t.Fatalf("receipt playback completion must never ack a reply, got %+v", acks)
	}
	if rec, ok := sess.Reply("rep-pending"); !ok || rec.Completed {
		t.Fatalf("pending reply must remain uncompleted after receipt playback, got %+v", rec)
	}
	// Cancel any catch-up offer playback that started after return turn.
	msgs, _ = sess.DrainOutbound()
	for _, m := range msgs {
		if pb, ok := m.(PlaybackStartMessage); ok {
			_ = sess.HandleSessionCancel(SessionCancelMessage{
				V: ProtocolVersion, Type: TypeSessionCancel, Epoch: ready.Epoch,
				Generation: pb.Generation, PlaybackID: pb.PlaybackID, Reason: "test_clear",
			})
		}
	}
	sess.DrainOutbound()

	// Turn 2: clarification-only DirectReply -> caption carries utterance_id, empty request_id.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "utt-clarify-2", StreamID: 2, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req-clarify-2", "clarify"); err != nil {
		t.Fatalf("HandleInputStart 2: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "utt-clarify-2", StreamID: 2, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd 2: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	var clarCap CaptionUpdateMessage
	for _, m := range msgs {
		if tm, ok := m.(CaptionUpdateMessage); ok {
			clarCap = tm
		}
		if pb, ok := m.(PlaybackStartMessage); ok {
			if len(pb.MessageIDs) != 0 {
				t.Fatalf("clarification playback.message_ids must be empty, got %v", pb.MessageIDs)
			}
			_ = sess.HandlePlaybackAck(ctx, PlaybackAckMessage{
				V: ProtocolVersion, Type: TypePlaybackAck, Epoch: ready.Epoch,
				PlaybackID: pb.PlaybackID, Generation: pb.Generation,
				Seq: int64(pb.TotalFrames - 1), Status: PlaybackAckCompleted,
			})
		}
	}
	if clarCap.UtteranceID != "utt-clarify-2" || clarCap.RequestID != "" {
		t.Fatalf("clarification caption correlation = (req=%q, utt=%q), want ('', utt-clarify-2)", clarCap.RequestID, clarCap.UtteranceID)
	}
	sess.DrainOutbound()

	// Turn 3: no-dispatch -> caption carries utterance_id, empty request_id.
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "utt-nodisp-3", StreamID: 3, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req-nodisp-3", "nothing"); err != nil {
		t.Fatalf("HandleInputStart 3: %v", err)
	}
	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "utt-nodisp-3", StreamID: 3, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd 3: %v", err)
	}
	msgs, _ = sess.DrainOutbound()
	var noDispCap CaptionUpdateMessage
	for _, m := range msgs {
		if tm, ok := m.(CaptionUpdateMessage); ok {
			noDispCap = tm
		}
	}
	if noDispCap.UtteranceID != "utt-nodisp-3" || noDispCap.RequestID != "" {
		t.Fatalf("no-dispatch caption correlation = (req=%q, utt=%q), want ('', utt-nodisp-3)", noDispCap.RequestID, noDispCap.UtteranceID)
	}
}

func TestFeedCorrelation_ReversedSameAgentAndMultiReply(t *testing.T) {
	ctx := context.Background()
	sess := NewSession(&scriptedFeedProvider{}, &scriptedFeedDispatcher{}, SessionConfig{
		SessionID:       "vs_multi_rev",
		FeedCorrelation: true,
	})
	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	// Put user away so cards emit cleanly without triggering overlapping audio.
	if err := sess.HandleActivityUpdate(ctx, ActivityUpdateMessage{
		V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: ready.Epoch, Presence: PresenceAway,
	}); err != nil {
		t.Fatalf("PresenceAway: %v", err)
	}
	sess.DrainOutbound()

	// Two dispatches to the same agent ("builder" in "alpha"): disp-1 and disp-2.
	// Replies arrive reversed: reply to disp-2 first, then two replies to disp-1,
	// plus one standalone unattributed reply.
	inputs := []IncomingReply{
		{MessageID: "rep-for-2", ReplyToMessageID: "disp-2", Sender: "builder", Project: "alpha", Summary: "Second request done"},
		{MessageID: "rep-for-1a", ReplyToMessageID: "disp-1", Sender: "builder", Project: "alpha", Summary: "First request part A"},
		{MessageID: "rep-for-1b", ReplyToMessageID: "disp-1", Sender: "builder", Project: "alpha", Summary: "First request part B"},
		{MessageID: "rep-standalone", ReplyToMessageID: "", Sender: "builder", Project: "alpha", Summary: "Unattributed update"},
	}
	for _, in := range inputs {
		if err := sess.DeliverDelayedReply(ctx, in); err != nil {
			t.Fatalf("DeliverDelayedReply(%s): %v", in.MessageID, err)
		}
	}

	msgs, _ := sess.DrainOutbound()
	byMsgID := make(map[string]ReplyCardMessage)
	for _, m := range msgs {
		if card, ok := m.(ReplyCardMessage); ok {
			byMsgID[card.MessageID] = card
		}
	}
	if len(byMsgID) != 4 {
		t.Fatalf("got %d reply cards, want 4", len(byMsgID))
	}
	if byMsgID["rep-for-2"].ReplyToMessageID != "disp-2" {
		t.Fatalf("rep-for-2 parent = %q, want disp-2", byMsgID["rep-for-2"].ReplyToMessageID)
	}
	if byMsgID["rep-for-1a"].ReplyToMessageID != "disp-1" || byMsgID["rep-for-1b"].ReplyToMessageID != "disp-1" {
		t.Fatalf("multi-reply parents = (%q, %q), want both disp-1", byMsgID["rep-for-1a"].ReplyToMessageID, byMsgID["rep-for-1b"].ReplyToMessageID)
	}
	if byMsgID["rep-for-1a"].ArrivalSeq == byMsgID["rep-for-1b"].ArrivalSeq {
		t.Fatalf("multi-reply cards must have distinct arrival_seq")
	}
	if byMsgID["rep-standalone"].ReplyToMessageID != "" {
		t.Fatalf("standalone reply must have empty reply_to_message_id, got %q", byMsgID["rep-standalone"].ReplyToMessageID)
	}
}

func TestFeedCorrelation_ValidationBounds(t *testing.T) {
	tooLong := strings.Repeat("x", MaxIdentifierLen+1)

	card := ReplyCardMessage{
		V: ProtocolVersion, Type: TypeReplyCard, Epoch: 1,
		MessageID: "m1", ReplyToMessageID: tooLong,
		Sender: "builder", Project: "alpha", Summary: "ok", ArrivalSeq: 1, PlaybackState: CardPlaybackPending,
	}
	if err := card.Validate(); err == nil {
		t.Fatal("expected ReplyCardMessage.Validate to reject oversized reply_to_message_id")
	}

	capReq := CaptionUpdateMessage{
		V: ProtocolVersion, Type: TypeCaptionUpdate, Epoch: 1,
		Speaker: CaptionSpeakerAssistant, SpanID: "cap_0001", Seq: 1, Text: "ok", Final: true,
		RequestID: tooLong,
	}
	if err := capReq.Validate(); err == nil {
		t.Fatal("expected CaptionUpdateMessage.Validate to reject oversized request_id")
	}

	capUtt := CaptionUpdateMessage{
		V: ProtocolVersion, Type: TypeCaptionUpdate, Epoch: 1,
		Speaker: CaptionSpeakerAssistant, SpanID: "cap_0001", Seq: 1, Text: "ok", Final: true,
		UtteranceID: tooLong,
	}
	if err := capUtt.Validate(); err == nil {
		t.Fatal("expected CaptionUpdateMessage.Validate to reject oversized utterance_id")
	}
}

func TestFeedCorrelation_ReceiptFallbackCaption(t *testing.T) {
	cases := []struct {
		name       string
		receiptErr error
		receiptFn  func(string, ToolResultMessage) SpokenResponse
		synthErr   error
	}{
		{
			name:       "unexpected_tool_call",
			receiptErr: ErrUnexpectedToolCall,
		},
		{
			name: "empty_receipt_response",
			receiptFn: func(_ string, _ ToolResultMessage) SpokenResponse {
				return SpokenResponse{Text: "   ", FrameCount: 2}
			},
		},
		{
			name:     "speech_unavailable",
			synthErr: ErrSpeechUnavailable,
		},
	}

	for _, feedCorr := range []bool{true, false} {
		mode := "legacy_v1"
		if feedCorr {
			mode = "v1_feed"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				prov := &scriptedFeedProvider{
					planFn: func(req UtteranceRequest) ProviderPlan {
						return ProviderPlan{
							ToolCall: &ProviderToolCall{
								ProviderToolCallID: "ptc-fb-1",
								RequestID:          req.RequestID,
								TargetHint:         "builder",
								ProjectHint:        "alpha",
								Body:               "deploy now",
							},
						}
					},
					receiptFn:  tc.receiptFn,
					receiptErr: tc.receiptErr,
					synthErr:   tc.synthErr,
				}
				sess := NewSession(prov, &scriptedFeedDispatcher{}, SessionConfig{
					SessionID:       "vs_fb_" + mode + "_" + tc.name,
					FeedCorrelation: feedCorr,
				})
				ready, err := sess.HandleHello(ctx, SessionHelloMessage{
					V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
				})
				if err != nil {
					t.Fatalf("HandleHello: %v", err)
				}
				sess.DrainOutbound()

				const (
					reqID = "req-fb-1"
					uttID = "utt-fb-1"
				)
				if err := sess.HandleInputStart(InputStartMessage{
					V: ProtocolVersion, Type: TypeInputStart, Epoch: ready.Epoch,
					UtteranceID: uttID, StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
				}, reqID, "deploy now"); err != nil {
					t.Fatalf("HandleInputStart: %v", err)
				}
				err = sess.HandleInputEnd(ctx, InputEndMessage{
					V: ProtocolVersion, Type: TypeInputEnd, Epoch: ready.Epoch,
					UtteranceID: uttID, StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease,
				})
				var stageErr *ProviderStageError
				if !errors.As(err, &stageErr) || !stageErr.Handled {
					t.Fatalf("expected handled ProviderStageError, got %v", err)
				}

				msgs, _ := sess.DrainOutbound()
				var fbCap *CaptionUpdateMessage
				for _, m := range msgs {
					if cm, ok := m.(CaptionUpdateMessage); ok && cm.Text == ReceiptFallbackSpokenText {
						copy := cm
						fbCap = &copy
					}
				}
				if fbCap == nil {
					t.Fatalf("expected fallback caption %q in outbound messages", ReceiptFallbackSpokenText)
				}
				if !fbCap.Final {
					t.Fatalf("expected fallback caption Final=true")
				}

				if feedCorr {
					if fbCap.RequestID != reqID || fbCap.UtteranceID != uttID {
						t.Fatalf("fallback caption correlation = (req=%q, utt=%q), want (%q, %q)", fbCap.RequestID, fbCap.UtteranceID, reqID, uttID)
					}
				} else {
					if fbCap.RequestID != "" || fbCap.UtteranceID != "" {
						t.Fatalf("legacy v1 fallback caption must omit correlation, got (req=%q, utt=%q)", fbCap.RequestID, fbCap.UtteranceID)
					}
					raw, err := MarshalMessage(*fbCap)
					if err != nil {
						t.Fatalf("MarshalMessage fallback caption: %v", err)
					}
					var legacy strictLegacyV1CaptionUpdate
					decodeStrictLegacyJSON(t, raw, &legacy)
				}
			})
		}
	}
}
