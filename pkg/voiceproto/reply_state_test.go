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
		Capabilities:          []string{CapabilityReplyStateV1},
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

func TestDismissMidCardPlayAdvancesLaterArrival(t *testing.T) {
	prov := newControllableSynthProvider()
	sess, ep := newCardPlaySession(t, prov, true)
	prov.setFailNext(2)
	require.NoError(t, sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_A", Sender: "a", Project: "p", Summary: "A", FrameCount: 2,
	}))
	sess.DrainOutboundOrdered()
	prov.setFailNext(0)
	for len(prov.entered) > 0 {
		<-prov.entered
	}

	releaseA := prov.holdRef("m_A")
	ok, err := sess.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: ep, MessageID: "m_A", Action: CardActionSelected, AttemptID: "pa-1",
	})
	require.NoError(t, err)
	require.True(t, ok)

	done := make(chan struct{})
	go func() {
		defer close(done)
		sess.RunPendingCardPlay(context.Background(), nil, nil)
	}()
	select {
	case <-prov.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_A synthesis")
	}

	// Queue dismissed sibling m_B and non-dismissed later arrival m_C behind the manual play.
	require.NoError(t, sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_B", Sender: "b", Project: "p", Summary: "B", FrameCount: 2,
	}))
	require.NoError(t, sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "m_C", Sender: "c", Project: "p", Summary: "C", FrameCount: 2,
	}))
	sess.DrainOutboundOrdered()

	sess.ApplyExternalReplyStateChange(context.Background(), ExternalReplyStateChange{
		Revision:            5,
		Kind:                ReplyStateChangedBulkDismissed,
		DismissedMessageIDs: []string{"m_A", "m_B"},
	})
	releaseA()
	<-done

	var started []string
	for _, it := range sess.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
			started = append(started, m.MessageIDs...)
		}
	}
	assert.Equal(t, []string{"m_C"}, started, "later arrival m_C must start once after mid-card-play dismiss unwinds; dismissed m_B must never start")
}

func TestDismissMidAutoSynthAdvancesLaterArrival(t *testing.T) {
	prov := newControllableSynthProvider()
	sess, _ := newCardPlaySession(t, prov, true)

	releaseA := prov.holdRef("auto_A")
	deliverDone := make(chan struct{})
	go func() {
		defer close(deliverDone)
		_ = sess.DeliverDelayedReply(context.Background(), IncomingReply{
			MessageID: "auto_A", Sender: "a", Project: "p", Summary: "Auto A", FrameCount: 2,
		})
	}()
	select {
	case <-prov.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto_A synthesis")
	}

	require.NoError(t, sess.DeliverDelayedReply(context.Background(), IncomingReply{
		MessageID: "auto_C", Sender: "c", Project: "p", Summary: "Auto C", FrameCount: 2,
	}))
	sess.DrainOutboundOrdered()

	sess.ApplyExternalReplyStateChange(context.Background(), ExternalReplyStateChange{
		Revision:            6,
		Kind:                ReplyStateChangedDismissed,
		DismissedMessageIDs: []string{"auto_A"},
	})
	releaseA()
	<-deliverDone

	var started []string
	for _, it := range sess.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindReply {
			started = append(started, m.MessageIDs...)
		}
	}
	assert.Equal(t, []string{"auto_C"}, started, "later arrival auto_C must advance when in-flight auto-synth auto_A is dismissed")
}

func TestHandleSilence_AudioOnlyPreservesQueuedAndReleasesRecapClaim(t *testing.T) {
	ctx := context.Background()
	sim := NewSimProvider()
	s := NewSession(sim, nil, SessionConfig{
		SessionID:       "sess-audio-only",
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

	released := false
	s.mu.Lock()
	s.activeRecapRelease = func() { released = true }
	s.mu.Unlock()

	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "m1", Sender: "a", Project: "p", Summary: "One.", FrameCount: 4,
	}))
	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "m2", Sender: "b", Project: "p", Summary: "Two.", FrameCount: 4,
	}))
	_ = s.DrainOutboundOrdered()

	// audio_only stops active playback without marking queued m2 AwaitExplicitSelection.
	require.NoError(t, s.HandleSilence(SessionSilenceMessage{
		V:     ProtocolVersion,
		Type:  TypeSessionSilence,
		Epoch: s.Epoch(),
		Scope: SilenceScopeAudioOnly,
	}))
	s.mu.Lock()
	assert.Nil(t, s.activePlayback)
	assert.False(t, s.replies["m2"].AwaitExplicitSelection, "audio_only silence must not hold unrelated queued replies")
	s.mu.Unlock()

	// all_pending releases recap claim.
	require.NoError(t, s.HandleSilence(SessionSilenceMessage{
		V:     ProtocolVersion,
		Type:  TypeSessionSilence,
		Epoch: s.Epoch(),
		Scope: SilenceScopeAllPending,
	}))
	assert.True(t, released, "all_pending silence must release any held recap claim")
}

func TestApplyExternalReplyStateChange_CompletedStopsDuplicateAndSkipsSelfEchoReplay(t *testing.T) {
	ctx := context.Background()
	sim := NewSimProvider()
	s := NewSession(sim, nil, SessionConfig{
		SessionID:       "sess-completed-ext",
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

	// 1. First read playing on this tab, completed externally on another tab -> stops duplicate playback.
	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "ext-1", Sender: "a", Project: "p", Summary: "First read.", FrameCount: 4,
	}))
	_ = s.DrainOutboundOrdered()

	s.ApplyExternalReplyStateChange(ctx, ExternalReplyStateChange{
		Revision:            11,
		Kind:                ReplyStateChangedCompleted,
		CompletedMessageIDs: []string{"ext-1"},
	})
	s.mu.Lock()
	assert.Nil(t, s.activePlayback, "external completion must stop duplicate first-read playback")
	assert.True(t, s.replies["ext-1"].Completed)
	s.mu.Unlock()
	_ = s.DrainOutboundOrdered()

	// 2. Immediate replay of already-completed ext-1: async self-echo Completed event must NOT interrupt replay.
	ok, err := s.AdmitCardAction(CardActionMessage{
		V: ProtocolVersion, Type: TypeCardAction, Epoch: s.Epoch(), MessageID: "ext-1", Action: CardActionSelected,
	})
	require.NoError(t, err)
	require.True(t, ok)
	s.RunPendingCardPlay(ctx, nil, nil)
	_ = s.DrainOutboundOrdered()

	s.mu.Lock()
	require.NotNil(t, s.activePlayback, "replay playback should be active")
	s.mu.Unlock()

	s.ApplyExternalReplyStateChange(ctx, ExternalReplyStateChange{
		Revision:            12,
		Kind:                ReplyStateChangedCompleted,
		CompletedMessageIDs: []string{"ext-1"},
	})
	s.mu.Lock()
	assert.NotNil(t, s.activePlayback, "self-echo Completed event must not interrupt an active replay")
	s.mu.Unlock()
}

func TestApplyExternalReplyStateChange_ChunksOverMaxCursorIDs(t *testing.T) {
	ctx := context.Background()
	sim := NewSimProvider()
	s := NewSession(sim, nil, SessionConfig{
		SessionID:       "sess-chunk",
		FeedCorrelation: true,
	})
	_, err := s.HandleHello(ctx, SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: 8,
		Capabilities:          []string{CapabilityReplyStateV1},
	})
	require.NoError(t, err)
	_ = s.DrainOutboundOrdered()

	ids := make([]string, 300)
	for i := range ids {
		ids[i] = "msg-" + time.Duration(i).String()
	}
	s.ApplyExternalReplyStateChange(ctx, ExternalReplyStateChange{
		Revision:                50,
		Kind:                    ReplyStateChangedPlayedCleared,
		ClearedPlayedMessageIDs: ids,
	})

	var chunks []ReplyStateChangedMessage
	var total int
	for _, it := range s.DrainOutboundOrdered() {
		if m, ok := it.Message.(ReplyStateChangedMessage); ok {
			require.NoError(t, m.Validate())
			chunks = append(chunks, m)
			total += len(m.ClearedPlayedMessageIDs)
		}
	}
	require.Len(t, chunks, 2)
	assert.Equal(t, MaxCursorIDs, len(chunks[0].ClearedPlayedMessageIDs))
	assert.Equal(t, 300-MaxCursorIDs, len(chunks[1].ClearedPlayedMessageIDs))
	assert.Equal(t, 300, total)
}

func TestApplyExternalReplyStateChange_NotNegotiatedSuppressesWireButCancelsState(t *testing.T) {
	ctx := context.Background()
	s := NewSession(NewSimProvider(), nil, SessionConfig{
		SessionID:       "sess-pre-p2",
		FeedCorrelation: true,
	})
	ready, err := s.HandleHello(ctx, SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: 8,
	})
	require.NoError(t, err)
	assert.False(t, ready.HasCapability(CapabilityReplyStateV1))
	assert.False(t, s.ReplyStateNegotiated())
	_ = s.DrainOutboundOrdered()

	for _, id := range []string{"msg-1", "msg-2", "msg-3"} {
		require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
			MessageID: id, Sender: "agent-a", Project: "proj", Summary: "Reply " + id + ".", FrameCount: 4, CreatedAt: time.Now().UTC(),
			Revision: 7, CreatedRevision: 5,
		}))
	}
	for _, it := range s.DrainOutboundOrdered() {
		if card, ok := it.Message.(ReplyCardMessage); ok {
			assert.Zero(t, card.Revision)
			assert.Zero(t, card.CreatedRevision)
		}
	}

	ids := make([]string, 300)
	for i := range ids {
		ids[i] = "other-" + time.Duration(i).String()
	}
	s.ApplyExternalReplyStateChange(ctx, ExternalReplyStateChange{
		Revision:            10,
		Kind:                ReplyStateChangedBulkDismissed,
		DismissedMessageIDs: append([]string{"msg-1", "msg-2"}, ids...),
	})

	var started []string
	for _, it := range s.DrainOutboundOrdered() {
		switch m := it.Message.(type) {
		case ReplyStateChangedMessage:
			t.Fatalf("unexpected reply.state_changed without reply_state_v1: %+v", m)
		case PlaybackStartMessage:
			started = append(started, m.MessageIDs...)
		}
	}
	assert.Equal(t, []string{"msg-3"}, started, "server-side cancellation and queue advance must still run")
	s.mu.Lock()
	assert.True(t, s.replies["msg-1"].Dismissed)
	assert.True(t, s.replies["msg-2"].Dismissed)
	s.mu.Unlock()
}

func TestReplyCard_RevisionFieldsRequireReplyStateV1(t *testing.T) {
	ctx := context.Background()
	s := NewSession(NewSimProvider(), nil, SessionConfig{
		SessionID:       "sess-card-rev",
		FeedCorrelation: true,
	})
	_, err := s.HandleHello(ctx, SessionHelloMessage{
		V:                     ProtocolVersion,
		Type:                  TypeSessionHello,
		ClientKind:            ClientKindWeb,
		Audio:                 DefaultAudioFormat(),
		RequestedCreditWindow: 8,
		Capabilities:          []string{CapabilityReplyStateV1},
	})
	require.NoError(t, err)
	_ = s.DrainOutboundOrdered()
	require.NoError(t, s.DeliverDelayedReply(ctx, IncomingReply{
		MessageID: "msg-1", Sender: "agent-a", Project: "proj", Summary: "Reply one.", FrameCount: 4,
		CreatedAt: time.Now().UTC(), Revision: 7, CreatedRevision: 5,
	}))
	var saw bool
	for _, it := range s.DrainOutboundOrdered() {
		if card, ok := it.Message.(ReplyCardMessage); ok {
			saw = true
			assert.Equal(t, int64(7), card.Revision)
			assert.Equal(t, int64(5), card.CreatedRevision)
		}
	}
	assert.True(t, saw)
}
