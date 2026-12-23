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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplyStateProtocolCodecRoundTrip(t *testing.T) {
	sil := SessionSilenceMessage{
		V:     ProtocolVersion,
		Type:  TypeSessionSilence,
		Epoch: 2,
		Scope: SilenceScopeAllPending,
	}
	raw, err := MarshalMessage(sil)
	require.NoError(t, err)
	decoded, err := UnmarshalMessage(raw)
	require.NoError(t, err)
	assert.Equal(t, sil, decoded)

	badSil := SessionSilenceMessage{V: ProtocolVersion, Type: TypeSessionSilence, Epoch: 1, Scope: "invalid"}
	assert.Error(t, badSil.Validate())

	ev := ReplyStateChangedMessage{
		V:                       ProtocolVersion,
		Type:                    TypeReplyStateChanged,
		Epoch:                   2,
		Revision:                42,
		Kind:                    ReplyStateChangedBulkDismissed,
		DismissedMessageIDs:     []string{"msg-1", "msg-2"},
		CompletedMessageIDs:     []string{"msg-3"},
		ClearedPlayedMessageIDs: []string{"msg-4"},
	}
	rawEv, err := MarshalMessage(ev)
	require.NoError(t, err)
	decodedEv, err := UnmarshalMessage(rawEv)
	require.NoError(t, err)
	assert.Equal(t, ev, decodedEv)
}

func TestHandleSilence_StopsPlaybackAndHoldsQueuedReplies(t *testing.T) {
	ctx := context.Background()
	sim := NewSimProvider()
	s := NewSession(sim, nil, SessionConfig{
		SessionID:       "sess-silence",
		FeedCorrelation: true,
	})
	_, err := s.HandleHello(ctx, SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: 8,
	})
	require.NoError(t, err)
	_ = s.DrainOutboundOrdered()

	// Deliver 2 replies: r1 starts playing immediately, r2 queues behind it.
	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg-1", Sender: "agent-a", Project: "proj", Summary: "First reply.", FrameCount: 4,
	}))
	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg-2", Sender: "agent-b", Project: "proj", Summary: "Second reply.", FrameCount: 4,
	}))
	_ = s.DrainOutboundOrdered()

	// Send session.silence(all_pending).
	require.NoError(t, s.HandleSilence(SessionSilenceMessage{
		V:     ProtocolVersion,
		Type:  TypeSessionSilence,
		Epoch: s.Epoch(),
		Scope: SilenceScopeAllPending,
	}))

	// Active playback must be cancelled and queued msg-2 must be held behind AwaitExplicitSelection.
	out := s.DrainOutboundOrdered()
	sawCancel := false
	for _, it := range out {
		if end, ok := it.Message.(PlaybackEndMessage); ok && end.Reason == PlaybackEndCancelled {
			sawCancel = true
		}
		if _, ok := it.Message.(PlaybackStartMessage); ok {
			t.Fatalf("unexpected PlaybackStartMessage after session.silence(all_pending)")
		}
	}
	assert.True(t, sawCancel, "expected PlaybackEndCancelled from session.silence")

	s.mu.Lock()
	assert.Nil(t, s.activePlayback)
	require.NotNil(t, s.replies["msg-2"])
	assert.True(t, s.replies["msg-2"].AwaitExplicitSelection, "queued msg-2 must not auto-start after silence(all_pending)")
	s.mu.Unlock()
}

func TestApplyExternalReplyStateChange_MarksBatchDismissedAndAdvancesLaterArrival(t *testing.T) {
	ctx := context.Background()
	sim := NewSimProvider()
	s := NewSession(sim, nil, SessionConfig{
		SessionID:       "sess-ext-state",
		FeedCorrelation: true,
	})
	_, err := s.HandleHello(ctx, SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: 8,
	})
	require.NoError(t, err)
	_ = s.DrainOutboundOrdered()

	// Deliver 3 replies: msg-1 plays, msg-2 and msg-3 queue behind it.
	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg-1", Sender: "agent-a", Project: "proj", Summary: "Reply one.", FrameCount: 4, CreatedAt: time.Now().UTC(),
	}))
	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg-2", Sender: "agent-b", Project: "proj", Summary: "Reply two.", FrameCount: 4, CreatedAt: time.Now().UTC(),
	}))
	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg-3", Sender: "agent-c", Project: "proj", Summary: "Reply three fresh arrival.", FrameCount: 4, CreatedAt: time.Now().UTC(),
	}))
	_ = s.DrainOutboundOrdered()

	// External bulk dismiss covers snapshot {msg-1, msg-2}, leaving fresh arrival msg-3 untouched.
	s.ApplyExternalReplyStateChange(ctx, ExternalReplyStateChange{
		Revision:            10,
		Kind:                ReplyStateChangedBulkDismissed,
		DismissedMessageIDs: []string{"msg-1", "msg-2"},
	})

	out := s.DrainOutboundOrdered()
	var (
		sawStateChanged bool
		startedIDs      []string
	)
	for _, it := range out {
		switch m := it.Message.(type) {
		case ReplyStateChangedMessage:
			sawStateChanged = true
			assert.Equal(t, int64(10), m.Revision)
			assert.Equal(t, ReplyStateChangedBulkDismissed, m.Kind)
			assert.Equal(t, []string{"msg-1", "msg-2"}, m.DismissedMessageIDs)
		case PlaybackStartMessage:
			startedIDs = append(startedIDs, m.MessageIDs...)
		}
	}
	assert.True(t, sawStateChanged, "expected reply.state_changed outbound envelope")
	assert.Equal(t, []string{"msg-3"}, startedIDs, "dismissed msg-2 must never auto-start; fresh arrival msg-3 must advance and start")

	s.mu.Lock()
	assert.True(t, s.replies["msg-1"].Dismissed)
	assert.True(t, s.replies["msg-2"].Dismissed)
	assert.False(t, s.replies["msg-3"].Dismissed)
	s.mu.Unlock()
}
