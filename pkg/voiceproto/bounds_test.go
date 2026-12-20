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
	"fmt"
	"strings"
	"testing"
)

func TestProtocolBounds_CursorAndStrings(t *testing.T) {
	tooLongID := strings.Repeat("a", MaxIdentifierLen+1)
	maxOKID := strings.Repeat("a", MaxIdentifierLen)
	tooLongReason := strings.Repeat("r", MaxReasonLen+1)
	maxOKReason := strings.Repeat("r", MaxReasonLen)

	// Cursor completed_ids / superseded_ids bounds.
	tooManyIDs := make([]string, MaxCursorIDs+1)
	for i := range tooManyIDs {
		tooManyIDs[i] = fmt.Sprintf("m%d", i)
	}
	if err := (PlaybackCursor{LastAckedSeq: -1, CommittedSeq: -1, BufferedSeq: -1, CompletedIDs: tooManyIDs}).Validate(); err == nil {
		t.Fatal("expected error for completed_ids > MaxCursorIDs")
	}
	if err := (PlaybackCursor{LastAckedSeq: -1, CommittedSeq: -1, BufferedSeq: -1, SupersededIDs: tooManyIDs}).Validate(); err == nil {
		t.Fatal("expected error for superseded_ids > MaxCursorIDs")
	}
	if err := (PlaybackCursor{LastAckedSeq: -1, CommittedSeq: -1, BufferedSeq: -1, CompletedIDs: []string{""}}).Validate(); err == nil {
		t.Fatal("expected error for empty entry in completed_ids")
	}
	if err := (PlaybackCursor{LastAckedSeq: -1, CommittedSeq: -1, BufferedSeq: -1, SupersededIDs: []string{tooLongID}}).Validate(); err == nil {
		t.Fatal("expected error for oversized entry in superseded_ids")
	}
	if err := (PlaybackCursor{LastAckedSeq: -1, CommittedSeq: -1, BufferedSeq: -1, PlaybackID: tooLongID}).Validate(); err == nil {
		t.Fatal("expected error for oversized cursor playback_id")
	}

	// SessionHello SessionID.
	hello := SessionHelloMessage{V: ProtocolVersion, Type: TypeSessionHello, SessionID: tooLongID, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat()}
	if err := hello.Validate(); err == nil {
		t.Fatal("expected error for oversized session_id")
	}
	hello.SessionID = maxOKID
	if err := hello.Validate(); err != nil {
		t.Fatalf("max-length session_id should pass: %v", err)
	}

	// InputStart / InputEnd UtteranceID.
	if err := (InputStartMessage{V: ProtocolVersion, Type: TypeInputStart, Epoch: 1, UtteranceID: tooLongID, StreamID: 1, Trigger: TriggerPTT, Audio: DefaultAudioFormat()}).Validate(); err == nil {
		t.Fatal("expected error for oversized input.start utterance_id")
	}
	if err := (InputEndMessage{V: ProtocolVersion, Type: TypeInputEnd, Epoch: 1, UtteranceID: tooLongID, StreamID: 1, Disposition: InputDispositionCommit, Reason: InputEndRelease}).Validate(); err == nil {
		t.Fatal("expected error for oversized input.end utterance_id")
	}

	// PlaybackAck PlaybackID.
	if err := (PlaybackAckMessage{V: ProtocolVersion, Type: TypePlaybackAck, Epoch: 1, PlaybackID: tooLongID, Generation: 1, Seq: 0, Status: PlaybackAckProgress}).Validate(); err == nil {
		t.Fatal("expected error for oversized playback.ack playback_id")
	}

	// CardAction MessageID.
	if err := (CardActionMessage{V: ProtocolVersion, Type: TypeCardAction, Epoch: 1, MessageID: tooLongID, Action: CardActionDisplayed}).Validate(); err == nil {
		t.Fatal("expected error for oversized card.action message_id")
	}

	// ActivityUpdate ActiveView.
	if err := (ActivityUpdateMessage{V: ProtocolVersion, Type: TypeActivityUpdate, Epoch: 1, Presence: PresenceActive, ActiveView: tooLongID}).Validate(); err == nil {
		t.Fatal("expected error for oversized activity.update active_view")
	}

	// SessionCancel & SessionClose Reason.
	if err := (SessionCancelMessage{V: ProtocolVersion, Type: TypeSessionCancel, Epoch: 1, Generation: 1, Reason: tooLongReason}).Validate(); err == nil {
		t.Fatal("expected error for oversized session.cancel reason")
	}
	if err := (SessionCancelMessage{V: ProtocolVersion, Type: TypeSessionCancel, Epoch: 1, Generation: 1, Reason: maxOKReason}).Validate(); err != nil {
		t.Fatalf("max-length cancel reason should pass: %v", err)
	}
	if err := (SessionCloseMessage{V: ProtocolVersion, Type: TypeSessionClose, Code: CloseCodeNormal, Reason: tooLongReason}).Validate(); err == nil {
		t.Fatal("expected error for oversized session.close reason")
	}
	if err := (SessionCloseMessage{V: ProtocolVersion, Type: TypeSessionClose, Code: CloseCodeNormal, Reason: maxOKReason}).Validate(); err != nil {
		t.Fatalf("max-length close reason should pass: %v", err)
	}
}

func TestSession_HandleInputFrameAndDrainOutbound(t *testing.T) {
	ctx := context.Background()
	prov := NewSimProvider()
	disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "sim-agent", Project: "sim-project", Allowed: true}})
	prov.RegisterUtteranceRoute("sim:roundtrip", ProviderToolCall{TargetHint: "sim-agent", ProjectHint: "sim-project"})

	sess := NewSession(prov, disp, SessionConfig{
		SessionID:          "vs_test_bounds",
		MaxTimelineEvents:  4,
		MaxRetainedReplies: 2,
	})

	ready, err := sess.HandleHello(ctx, SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindCLI,
		Audio:      DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}

	msgs, frames := sess.DrainOutbound()
	if len(msgs) != 1 || len(frames) != 0 {
		t.Fatalf("DrainOutbound after hello = (%d msgs, %d frames), want (1, 0)", len(msgs), len(frames))
	}
	if m2, f2 := sess.DrainOutbound(); len(m2) != 0 || len(f2) != 0 {
		t.Fatalf("second DrainOutbound should be empty, got (%d, %d)", len(m2), len(f2))
	}

	// Frame before input.start fails.
	if err := sess.HandleInputFrame(AudioFrame{
		Version:  ProtocolVersion,
		Kind:     FrameKindInput,
		StreamID: 1,
		Epoch:    ready.Epoch,
		Sequence: 0,
		Payload:  []byte{1, 2, 3, 4},
	}); err == nil {
		t.Fatal("expected error for frame without active input")
	}

	if err := sess.HandleInputStart(InputStartMessage{
		V:           ProtocolVersion,
		Type:        TypeInputStart,
		Epoch:       ready.Epoch,
		UtteranceID: "utt-1",
		StreamID:    7,
		Trigger:     TriggerPTT,
		Audio:       DefaultAudioFormat(),
	}, "req-1", "sim:roundtrip"); err != nil {
		t.Fatalf("HandleInputStart: %v", err)
	}

	// Wrong stream_id rejected.
	if err := sess.HandleInputFrame(AudioFrame{
		Version:  ProtocolVersion,
		Kind:     FrameKindInput,
		StreamID: 8,
		Epoch:    ready.Epoch,
		Sequence: 0,
		Payload:  []byte{1, 2},
	}); err == nil {
		t.Fatal("expected error for mismatched stream_id")
	}

	// Playback kind rejected.
	if err := sess.HandleInputFrame(AudioFrame{
		Version:    ProtocolVersion,
		Kind:       FrameKindPlayback,
		StreamID:   7,
		Epoch:      ready.Epoch,
		Generation: 1,
		Sequence:   0,
		Payload:    []byte{1, 2},
	}); err == nil {
		t.Fatal("expected error for playback frame in HandleInputFrame")
	}

	// Monotonic sequence accepted.
	for seq := uint64(0); seq < 3; seq++ {
		if err := sess.HandleInputFrame(AudioFrame{
			Version:  ProtocolVersion,
			Kind:     FrameKindInput,
			StreamID: 7,
			Epoch:    ready.Epoch,
			Sequence: seq,
			Payload:  []byte{0xAA, 0xBB, 0xCC, 0xDD},
		}); err != nil {
			t.Fatalf("HandleInputFrame(seq=%d): %v", seq, err)
		}
	}

	// Non-monotonic sequence rejected.
	if err := sess.HandleInputFrame(AudioFrame{
		Version:  ProtocolVersion,
		Kind:     FrameKindInput,
		StreamID: 7,
		Epoch:    ready.Epoch,
		Sequence: 2,
		Payload:  []byte{1, 2},
	}); err == nil {
		t.Fatal("expected error for non-monotonic sequence")
	}

	if err := sess.HandleInputEnd(ctx, InputEndMessage{
		V:           ProtocolVersion,
		Type:        TypeInputEnd,
		Epoch:       ready.Epoch,
		UtteranceID: "utt-1",
		StreamID:    7,
		Disposition: InputDispositionCommit,
		Reason:      InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd: %v", err)
	}

	msgs, frames = sess.DrainOutbound()
	if len(msgs) == 0 || len(frames) == 0 {
		t.Fatalf("expected outbound messages and audio frames after commit, got (%d, %d)", len(msgs), len(frames))
	}

	// MaxTimelineEvents cap enforced.
	if tl := sess.Timeline(); len(tl) > 4 {
		t.Fatalf("timeline len = %d, want <= 4", len(tl))
	}

	// MaxRetainedReplies prunes oldest dismissed/completed replies while retaining pending ones.
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("reply-%d", i)
		if err := sess.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: id,
			Sender:    "sim-agent",
			Project:   "sim-project",
			Summary:   "hello",
		}); err != nil {
			t.Fatalf("DeliverDelayedReply(%s): %v", id, err)
		}
	}
	if err := sess.HandleCardAction(ctx, CardActionMessage{
		V:         ProtocolVersion,
		Type:      TypeCardAction,
		Epoch:     ready.Epoch,
		MessageID: "reply-1",
		Action:    CardActionDismissed,
	}); err != nil {
		t.Fatalf("HandleCardAction(dismiss reply-1): %v", err)
	}
	if _, ok := sess.Reply("reply-1"); ok {
		t.Fatal("expected dismissed reply-1 to be pruned when len(replies) > MaxRetainedReplies")
	}
	if _, ok := sess.Reply("reply-2"); !ok {
		t.Fatal("expected pending reply-2 to be retained")
	}
	if _, ok := sess.Reply("reply-3"); !ok {
		t.Fatal("expected pending reply-3 to be retained")
	}
}

func TestSimulator_HistoryBounds(t *testing.T) {
	ctx := context.Background()

	// Explicit small cap bounds both SimDispatcher and SimProvider history.
	disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "sim-agent", Project: "sim-project", Allowed: true}})
	disp.SetMaxHistory(5)
	prov := NewSimProvider()
	prov.SetMaxHistory(5)

	for i := range 20 {
		reqID := fmt.Sprintf("req-%02d", i)
		rec, err := disp.Dispatch(ctx, DispatchRequest{
			RequestID:   reqID,
			TargetHint:  "sim-agent",
			ProjectHint: "sim-project",
			Body:        "hello",
		})
		if err != nil {
			t.Fatalf("Dispatch(%s): %v", reqID, err)
		}
		if _, err := prov.RespondToReceipt(ctx, fmt.Sprintf("call-%02d", i), ToolResultMessage{
			V:         ProtocolVersion,
			Type:      TypeToolResult,
			Epoch:     1,
			RequestID: reqID,
			Outcome:   rec.Outcome,
			MessageID: rec.MessageID,
			Recipient: rec.Recipient,
			Project:   rec.Project,
		}); err != nil {
			t.Fatalf("RespondToReceipt(%s): %v", reqID, err)
		}
	}

	if got := len(disp.SentDMs()); got != 5 {
		t.Fatalf("len(SentDMs) = %d, want 5", got)
	}
	if disp.SentDMs()[0].RequestID != "req-15" || disp.SentDMs()[4].RequestID != "req-19" {
		t.Fatalf("SentDMs retained range = [%s..%s], want [req-15..req-19]", disp.SentDMs()[0].RequestID, disp.SentDMs()[4].RequestID)
	}
	disp.mu.Lock()
	byReqLen := len(disp.byRequestID)
	countsLen := len(disp.dispatchCallCounts)
	orderLen := len(disp.requestOrder)
	disp.mu.Unlock()
	if byReqLen != 5 || countsLen != 5 || orderLen != 5 {
		t.Fatalf("dispatcher map/order sizes = (%d, %d, %d), want (5, 5, 5)", byReqLen, countsLen, orderLen)
	}

	prov.mu.Lock()
	obsLen := len(prov.receiptsObserved)
	firstObs := prov.receiptsObserved[0].RequestID
	lastObs := prov.receiptsObserved[obsLen-1].RequestID
	prov.mu.Unlock()
	if obsLen != 5 || firstObs != "req-15" || lastObs != "req-19" {
		t.Fatalf("provider receiptsObserved = len %d [%s..%s], want len 5 [req-15..req-19]", obsLen, firstObs, lastObs)
	}

	// DefaultMaxSimHistory applies without explicit SetMaxHistory call.
	defDisp := NewSimDispatcher([]DirectoryAgent{{AgentID: "sim-agent", Project: "sim-project", Allowed: true}})
	for i := range DefaultMaxSimHistory + 40 {
		if _, err := defDisp.Dispatch(ctx, DispatchRequest{
			RequestID:   fmt.Sprintf("def-%04d", i),
			TargetHint:  "sim-agent",
			ProjectHint: "sim-project",
			Body:        "hello",
		}); err != nil {
			t.Fatalf("default Dispatch(%d): %v", i, err)
		}
	}
	if got := len(defDisp.SentDMs()); got != DefaultMaxSimHistory {
		t.Fatalf("default len(SentDMs) = %d, want %d", got, DefaultMaxSimHistory)
	}
}
