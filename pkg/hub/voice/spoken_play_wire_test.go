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

//go:build !no_sqlite

package voice

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

// spokenPlayRoute describes one scripted provider turn: the transcription the
// provider reports for the user's audio and the play_pending_reply call the
// mock provider emits for it.
//
// Note on epistemic framing: any play_* tool call (play_pending, play_it,
// play_ordinal, play_sender) scripted on the unverified Gemini mock adapter —
// as well as quoted/echo tool calls on either mock adapter — is an offline
// harness simulation of erroneous/forged tool selection, not observed live
// provider behavior (unverified Gemini declares navigation/list actions only).
type spokenPlayRoute struct {
	pcm        []byte
	transcript string
	args       map[string]any
}

func spokenPCM(tag byte) []byte {
	return []byte{tag, tag + 1, tag + 2, tag + 3, tag + 4, tag + 5, tag + 6, tag + 7, 0x01, 0x02}
}

func spokenPlayProviders() []struct {
	name string
	// verifiedInput is true when the adapter reports provider input
	// transcription the session can corroborate a tool call against.
	verifiedInput bool
	wire          func(t *testing.T) (Config, func(spokenPlayRoute), func() []string)
} {
	return []struct {
		name          string
		verifiedInput bool
		wire          func(t *testing.T) (Config, func(spokenPlayRoute), func() []string)
	}{
		{"gemini", false, func(t *testing.T) (Config, func(spokenPlayRoute), func() []string) {
			mock := newMockGeminiServer(t)
			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeGemini
			cfg.Gemini = GeminiProviderConfig{
				EndpointURL: mock.wsURL(), Model: gemini.DefaultModel,
				CredentialLookup: gemini.StaticCredentialLookup("test-offline-key"), AllowInsecureLoopbackWS: true,
			}
			return cfg, func(r spokenPlayRoute) {
					mock.registerPCMRoute(r.pcm, mockRoute{
						targetHint: "spoken-play", inputTranscript: r.transcript,
						evidenceMode: providertest.EvidenceBeforeTool,
						toolName:     voiceproto.PendingReplyToolName, toolArgs: r.args,
					})
				}, func() []string {
					mock.mu.Lock()
					defer mock.mu.Unlock()
					return append([]string(nil), mock.planToolsJSON...)
				}
		}},
		{"openai", true, func(t *testing.T) (Config, func(spokenPlayRoute), func() []string) {
			mock := newMockOpenAIServer(t)
			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeOpenAI
			cfg.OpenAI = OpenAIProviderConfig{
				EndpointURL: mock.wsURL(), Model: openai.DefaultModel,
				CredentialLookup: openai.StaticCredentialLookup("test-offline-key"), AllowInsecureLoopbackWS: true,
			}
			return cfg, func(r spokenPlayRoute) {
					mock.registerPCMRoute(r.pcm, mockOpenAIRoute{
						inputTranscript: r.transcript, evidenceMode: providertest.EvidenceBeforeTool,
						toolName: voiceproto.PendingReplyToolName, toolArgs: r.args,
					})
				}, func() []string {
					mock.mu.Lock()
					defer mock.mu.Unlock()
					return append([]string(nil), mock.planToolsJSON...)
				}
		}},
	}
}

// wsFeed reads control messages on one goroutine so tests can poll windows
// without tripping gorilla's one-shot read-deadline failure.
type wsFeed struct{ ch chan voiceproto.Message }

func startFeed(t *testing.T, conn *websocket.Conn) *wsFeed {
	f := &wsFeed{ch: make(chan voiceproto.Message, 256)}
	_ = conn.SetReadDeadline(time.Time{}) // the dial helper leaves a 5s deadline
	go func() {
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				close(f.ch)
				return
			}
			if mt != websocket.TextMessage {
				continue
			}
			if m, uerr := voiceproto.UnmarshalMessage(data); uerr == nil {
				f.ch <- m
			}
		}
	}()
	return f
}

// window returns every message arriving within d.
func (f *wsFeed) window(d time.Duration) []voiceproto.Message {
	var out []voiceproto.Message
	timer := time.After(d)
	for {
		select {
		case m, ok := <-f.ch:
			if !ok {
				return out
			}
			out = append(out, m)
		case <-timer:
			return out
		}
	}
}

// nextCard waits for one reply.card.
func (f *wsFeed) nextCard(t *testing.T) voiceproto.ReplyCardMessage {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case m, ok := <-f.ch:
			require.True(t, ok, "connection closed")
			if c, isCard := m.(voiceproto.ReplyCardMessage); isCard {
				return c
			}
		case <-timeout:
			t.Fatal("timed out waiting for reply.card")
		}
	}
}

func assistantCaptionMsg(msgs []voiceproto.Message) (voiceproto.CaptionUpdateMessage, bool) {
	for _, m := range msgs {
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant && c.Text != "" {
			return c, true
		}
	}
	return voiceproto.CaptionUpdateMessage{}, false
}

func assistantCaption(msgs []voiceproto.Message) string {
	c, _ := assistantCaptionMsg(msgs)
	return c.Text
}

func replyPlaybackStarts(msgs []voiceproto.Message) []voiceproto.PlaybackStartMessage {
	var out []voiceproto.PlaybackStartMessage
	for _, m := range msgs {
		if p, ok := m.(voiceproto.PlaybackStartMessage); ok && p.Kind == voiceproto.PlaybackKindReply {
			out = append(out, p)
		}
	}
	return out
}

func playbackEndFor(msgs []voiceproto.Message, playbackID string) (voiceproto.PlaybackEndMessage, bool) {
	for _, m := range msgs {
		if e, ok := m.(voiceproto.PlaybackEndMessage); ok && e.PlaybackID == playbackID {
			return e, true
		}
	}
	return voiceproto.PlaybackEndMessage{}, false
}

func hasPlaybackCancel(msgs []voiceproto.Message, playbackID string) bool {
	for _, m := range msgs {
		if e, ok := m.(voiceproto.PlaybackEndMessage); ok && e.PlaybackID == playbackID && e.Reason == voiceproto.PlaybackEndCancelled {
			return true
		}
	}
	return false
}

func hasReplyCardState(msgs []voiceproto.Message, msgID string, state voiceproto.CardPlaybackState) bool {
	for _, m := range msgs {
		if c, ok := m.(voiceproto.ReplyCardMessage); ok && c.MessageID == msgID && c.PlaybackState == state {
			return true
		}
	}
	return false
}

func singleUserSession(t *testing.T, h *Handler, userID string) *voiceproto.Session {
	t.Helper()
	var sessions []*voiceproto.Session
	h.Registry().ForEachUserSession(userID, func(rec *SessionRecord) { sessions = append(sessions, rec.Session) })
	require.Len(t, sessions, 1)
	return sessions[0]
}

// setSessionAway applies msg to userID's single retained session before
// returning, so later deliveries deterministically observe the new presence.
func setSessionAway(t *testing.T, h *Handler, userID string, msg voiceproto.ActivityUpdateMessage) {
	t.Helper()
	require.NoError(t, singleUserSession(t, h, userID).HandleActivityUpdate(context.Background(), msg))
}

type spokenPlayWireHarness struct {
	t         *testing.T
	ctx       context.Context
	cfg       Config
	hub       *integratedHubDeps
	handler   *Handler
	conn      *websocket.Conn
	ready     voiceproto.SessionReadyMessage
	feed      *wsFeed
	aliceID   string
	del       *store.PersonalDelegate
	convID    string
	register  func(spokenPlayRoute)
	toolsSeen func() []string
}

func newSpokenPlayWireHarness(t *testing.T, wire func(t *testing.T) (Config, func(spokenPlayRoute), func() []string)) *spokenPlayWireHarness {
	t.Helper()
	cfg, register, toolsSeen := wire(t)
	cfg.MaxProviderTurnsBurst = 100 // each spoken answer also consumes a provider turn
	hub := newIntegratedHubDeps(t)

	return &spokenPlayWireHarness{
		t:         t,
		ctx:       context.Background(),
		cfg:       cfg,
		hub:       hub,
		aliceID:   uuid.NewString(),
		convID:    uuid.NewString(),
		register:  register,
		toolsSeen: toolsSeen,
	}
}

func (w *spokenPlayWireHarness) connect() {
	w.t.Helper()
	del, err := w.hub.st.GetOrCreatePersonalDelegate(w.ctx, w.aliceID)
	require.NoError(w.t, err)
	w.del = del

	h := NewHandler(w.hub, w.cfg)
	ts := httptest.NewServer(h)
	w.t.Cleanup(ts.Close)

	conn, ready := dialVoiceWSWithCaps(w.t, ts.URL, w.aliceID, "", []string{voiceproto.CapabilityDirectAnswers})
	feed := startFeed(w.t, conn)

	// Replies arrive while the user is away, so they stay pending.
	// Applied synchronously on the session: a fire-and-forget wire
	// update can lose the race with the first delivery below, which
	// would then autoplay instead of staying pending.
	setSessionAway(w.t, h, w.aliceID, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceAway,
	})

	w.handler = h
	w.conn = conn
	w.ready = ready
	w.feed = feed
}

func (w *spokenPlayWireHarness) seedAgent(projSlug, agentSlug string) (*store.Project, *store.Agent) {
	w.t.Helper()
	_, proj, ag := seedIntEntity(w.t, w.hub.st, w.aliceID, projSlug, agentSlug)
	w.hub.setAllowed(w.aliceID, ag.ID, true)
	return proj, ag
}

func (w *spokenPlayWireHarness) deliver(proj *store.Project, ag *store.Agent) string {
	w.t.Helper()
	m := &store.Message{
		ID: uuid.NewString(), ProjectID: proj.ID, ConversationID: w.convID,
		Sender: "agent:" + ag.Slug, SenderID: ag.ID, Recipient: "delegate:" + w.del.ID, RecipientID: w.del.ID,
		Msg: "Synthetic status report", Type: messages.TypeInstruction, DispatchState: store.MessageDispatchDelivered,
	}
	_, derr := w.hub.delegateH.DeliverReply(w.ctx, hubdelegate.DeliverReplyInput{
		DelegateID: w.del.ID, ConversationID: w.convID, Message: m, SenderAgent: ag,
	})
	require.NoError(w.t, derr)
	card := w.feed.nextCard(w.t)
	require.Equal(w.t, m.ID, card.MessageID)
	return m.ID
}

func (w *spokenPlayWireHarness) setActive() {
	w.t.Helper()
	sendWSControl(w.t, w.conn, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: w.ready.Epoch,
		Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
	})
	w.feed.window(300 * time.Millisecond)
}

func (w *spokenPlayWireHarness) turn(utt string, stream uint32, pcm []byte) []voiceproto.Message {
	w.t.Helper()
	commitAudioTurnWS(w.t, w.conn, w.ready.Epoch, utt, stream, pcm)
	return w.feed.window(1500 * time.Millisecond)
}

func (w *spokenPlayWireHarness) tapPlay(msgID string) []voiceproto.Message {
	w.t.Helper()
	sendWSControl(w.t, w.conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: w.ready.Epoch, MessageID: msgID, Action: voiceproto.CardActionSelected,
	})
	return w.feed.window(1500 * time.Millisecond)
}

func (w *spokenPlayWireHarness) textTurn(utt string, stream uint32, text string) []voiceproto.Message {
	w.t.Helper()
	sess := w.session()
	require.NoError(w.t, sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
		Epoch: w.ready.Epoch, UtteranceID: utt, StreamID: stream,
		Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	}, "req_"+utt, text))
	require.NoError(w.t, sess.HandleInputEnd(w.ctx, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
		Epoch: w.ready.Epoch, UtteranceID: utt, StreamID: stream,
		Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
	}))
	var out []voiceproto.Message
	for _, it := range sess.DrainOutboundOrdered() {
		if it.Message != nil {
			out = append(out, it.Message)
		}
	}
	out = append(out, w.feed.window(1500*time.Millisecond)...)
	return out
}

func (w *spokenPlayWireHarness) session() *voiceproto.Session {
	w.t.Helper()
	return singleUserSession(w.t, w.handler, w.aliceID)
}

func (w *spokenPlayWireHarness) pendingIDs() []string {
	w.t.Helper()
	reps, err := w.hub.ListPendingReplies(w.ctx, AuthSnapshot{UserID: w.aliceID})
	require.NoError(w.t, err)
	ids := make([]string, 0, len(reps))
	for _, r := range reps {
		ids = append(ids, r.Incoming.MessageID)
	}
	return ids
}

func (w *spokenPlayWireHarness) assertPendingUnplayed(msgID string) {
	w.t.Helper()
	rec, ok := w.session().Reply(msgID)
	require.True(w.t, ok, "reply %q must exist in session", msgID)
	assert.False(w.t, rec.Completed, "reply %q must not be marked Completed early", msgID)
	assert.False(w.t, rec.Dismissed, "reply %q must not be marked Dismissed", msgID)
	assert.NotEqual(w.t, voiceproto.CardPlaybackCompleted, rec.PlaybackState, "reply %q must not have completed playback state", msgID)
	assert.Contains(w.t, w.pendingIDs(), msgID, "reply %q must remain pending in store", msgID)
}

func (w *spokenPlayWireHarness) completePlaybackAndAssertPlayed(msgs []voiceproto.Message, targetID string) {
	w.t.Helper()
	starts := replyPlaybackStarts(msgs)
	require.Len(w.t, starts, 1, "expected 1 reply playback start, msgs=%+v", msgs)
	pbStart := starts[0]
	assert.Equal(w.t, []string{targetID}, pbStart.MessageIDs)

	pbEnd, ok := playbackEndFor(msgs, pbStart.PlaybackID)
	require.True(w.t, ok, "expected playback.end for %s, msgs=%+v", pbStart.PlaybackID, msgs)

	// No early Played credit before matched PlaybackAckCompleted.
	assert.False(w.t, hasReplyCardState(msgs, targetID, voiceproto.CardPlaybackCompleted), "must not emit completed card before PlaybackAckCompleted")
	w.assertPendingUnplayed(targetID)

	// Send matched PlaybackAckCompleted and verify Pending -> Played transition.
	sendWSControl(w.t, w.conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: w.ready.Epoch, Generation: pbStart.Generation, PlaybackID: pbStart.PlaybackID,
		Seq: pbEnd.LastSentSeq, Status: voiceproto.PlaybackAckCompleted,
	})
	ackMsgs := w.feed.window(500 * time.Millisecond)
	assert.True(w.t, hasReplyCardState(ackMsgs, targetID, voiceproto.CardPlaybackCompleted), "expected completed reply.card after PlaybackAckCompleted, msgs=%+v", ackMsgs)

	rec, exists := w.session().Reply(targetID)
	require.True(w.t, exists)
	assert.True(w.t, rec.Completed, "reply %q must be Completed after matched PlaybackAckCompleted", targetID)
	assert.Equal(w.t, voiceproto.CardPlaybackCompleted, rec.PlaybackState)
	require.Eventually(w.t, func() bool {
		for _, id := range w.pendingIDs() {
			if id == targetID {
				return false
			}
		}
		return true
	}, 2*time.Second, 20*time.Millisecond, "reply %q must settle out of pending store after PlaybackAckCompleted", targetID)
	assert.False(w.t, w.session().HasActiveInput(), "mic must not remain active after playback completion")
	assert.Empty(w.t, w.hub.dispatched, "spoken playback must never dispatch a message")
}

// TestHubWS_SpokenPlayPendingReplies drives play_pending_reply end to end on
// both provider adapters: single-reply list->play_it and direct play_pending,
// multi-reply ordinal/sender selection with intervening arrival, ambiguous choice
// clarification, dismissal and revoked access before play, subject-change
// fencing, barge-in and stop interruption, quoted/echo inertness, matched
// Pending -> Played completion, no leftover active input, and zero dispatches.
//
// On the unverified Gemini mock adapter (verifiedInput=false), scripted play_*
// tool calls are offline harness simulations of erroneous/forged tool selection
// (not observed live provider behavior, since unverified Gemini declares
// navigation/list only) used to verify the Hub-side fail-closed guard; positive
// settlement, stop, barge-in, dismissal, and fencing paths are verified via
// explicit card taps or trusted text.
func TestHubWS_SpokenPlayPendingReplies(t *testing.T) {
	for _, tc := range spokenPlayProviders() {
		t.Run(tc.name+"/multi_reply_and_guards", func(t *testing.T) {
			w := newSpokenPlayWireHarness(t, tc.wire)
			projA, agScout := w.seedAgent("alpha", "scout")
			projB, agAda := w.seedAgent("beta", "ada")
			projC, agZed := w.seedAgent("gamma", "zed")

			pcmList, pcmSecond, pcmFromScout, pcmQuoted, pcmEcho, pcmAda := spokenPCM(0x10), spokenPCM(0x20), spokenPCM(0x30), spokenPCM(0x40), spokenPCM(0x50), spokenPCM(0x60)
			w.register(spokenPlayRoute{pcm: pcmList, transcript: "Any replies?", args: map[string]any{"action": "list"}})
			w.register(spokenPlayRoute{pcm: pcmSecond, transcript: "Play the second one", args: map[string]any{"action": "play_ordinal", "ordinal": float64(2)}})
			w.register(spokenPlayRoute{pcm: pcmFromScout, transcript: "Play the one from Scout", args: map[string]any{"action": "play_sender", "sender": "scout"}})
			// The model wrongly calls the tool for quoted data and an assistant echo.
			w.register(spokenPlayRoute{pcm: pcmQuoted, transcript: `He told me "play it" yesterday`, args: map[string]any{"action": "play_it"}})
			w.register(spokenPlayRoute{pcm: pcmEcho, transcript: "You have one reply from Scout. Say 'play it' to hear it.", args: map[string]any{"action": "play_it"}})
			w.register(spokenPlayRoute{pcm: pcmAda, transcript: "Play the one from Ada", args: map[string]any{"action": "play_sender", "sender": "ada"}})

			w.connect()
			idScout := w.deliver(projA, agScout)
			idAda := w.deliver(projB, agAda)
			w.setActive()

			// 1. List: spoken + captioned, nothing plays, nothing is sent.
			msgs := w.turn("u_list", 1, pcmList)
			require.NotEmpty(t, w.toolsSeen())
			assert.Contains(t, w.toolsSeen()[0], voiceproto.PendingReplyToolName)
			capt := assistantCaption(msgs)
			assert.True(t, strings.HasPrefix(capt, "You have two replies, from "), "caption = %q", capt)
			assert.Empty(t, replyPlaybackStarts(msgs))

			// 2. A new arrival between list and selection must not move the target.
			// On unverified audio-only adapters (Gemini), spoken playback fails closed.
			w.deliver(projC, agZed)
			msgs = w.turn("u_second", 2, pcmSecond)
			starts := replyPlaybackStarts(msgs)
			if tc.verifiedInput {
				require.Len(t, starts, 1, "msgs=%+v", msgs)
				assert.Equal(t, []string{idAda}, starts[0].MessageIDs)
			} else {
				assert.Empty(t, starts, "unverified audio-only play_ordinal must fail closed")
				assert.Empty(t, assistantCaption(msgs))
			}

			// 3. Sender selection against the same list.
			msgs = w.turn("u_scout", 3, pcmFromScout)
			starts = replyPlaybackStarts(msgs)
			if tc.verifiedInput {
				require.Len(t, starts, 1, "msgs=%+v", msgs)
				assert.Equal(t, []string{idScout}, starts[0].MessageIDs)
			} else {
				assert.Empty(t, starts, "unverified audio-only play_sender must fail closed")
				assert.Empty(t, assistantCaption(msgs))
			}

			// 4. Quoted data and an assistant echo are inert on both adapters:
			// no caption, no playback.
			for i, pcm := range [][]byte{pcmQuoted, pcmEcho} {
				msgs = w.turn("u_inert"+string(rune('a'+i)), uint32(10+i), pcm)
				assert.Empty(t, replyPlaybackStarts(msgs), "inert turn %d played", i)
				assert.Empty(t, assistantCaption(msgs), "inert turn %d spoke", i)
			}

			// 5. Revoked access before play is spoken on verified input, never silently retargeted.
			w.hub.setAllowed(w.aliceID, agAda.ID, false)
			msgs = w.turn("u_ada", 20, pcmAda)
			assert.Empty(t, replyPlaybackStarts(msgs))
			if tc.verifiedInput {
				assert.Equal(t, "I can't play that reply because access to its sender has changed.", assistantCaption(msgs))
			} else {
				assert.Empty(t, assistantCaption(msgs))
			}

			assert.False(t, w.session().HasActiveInput(), "mic must not remain active")
			assert.Empty(t, w.hub.dispatched, "spoken playback must never dispatch a message")
		})

		t.Run(tc.name+"/single_reply_list_then_play_it", func(t *testing.T) {
			w := newSpokenPlayWireHarness(t, tc.wire)
			projA, agScout := w.seedAgent("alpha", "scout")

			pcmList, pcmPlayIt := spokenPCM(0x11), spokenPCM(0x21)
			w.register(spokenPlayRoute{pcm: pcmList, transcript: "Any replies?", args: map[string]any{"action": "list"}})
			w.register(spokenPlayRoute{pcm: pcmPlayIt, transcript: "Play it", args: map[string]any{"action": "play_it"}})

			w.connect()
			idScout := w.deliver(projA, agScout)
			w.setActive()

			msgs := w.turn("u_single_list", 1, pcmList)
			capt := assistantCaption(msgs)
			assert.Contains(t, capt, "scout", "caption = %q", capt)
			if !tc.verifiedInput {
				assert.Contains(t, capt, "Tap Play on the reply card.", "caption = %q", capt)
			}
			assert.Empty(t, replyPlaybackStarts(msgs))
			w.assertPendingUnplayed(idScout)

			msgs = w.turn("u_single_play_it", 2, pcmPlayIt)
			if tc.verifiedInput {
				w.completePlaybackAndAssertPlayed(msgs, idScout)
			} else {
				assert.Empty(t, replyPlaybackStarts(msgs), "unverified audio-only play_it must fail closed")
				assert.Empty(t, assistantCaption(msgs))
				w.assertPendingUnplayed(idScout)
				// Explicit card tap preserves Pending -> Played settlement.
				w.completePlaybackAndAssertPlayed(w.tapPlay(idScout), idScout)
			}
		})

		t.Run(tc.name+"/single_reply_direct_play_pending", func(t *testing.T) {
			w := newSpokenPlayWireHarness(t, tc.wire)
			projA, agScout := w.seedAgent("alpha", "scout")

			pcmDirect := spokenPCM(0x31)
			w.register(spokenPlayRoute{pcm: pcmDirect, transcript: "Read my pending reply", args: map[string]any{"action": "play_pending"}})

			w.connect()
			idScout := w.deliver(projA, agScout)
			w.setActive()

			msgs := w.turn("u_direct_play", 1, pcmDirect)
			if tc.verifiedInput {
				w.completePlaybackAndAssertPlayed(msgs, idScout)
			} else {
				assert.Empty(t, replyPlaybackStarts(msgs), "unverified audio-only play_pending must fail closed")
				assert.Empty(t, assistantCaption(msgs))
				w.assertPendingUnplayed(idScout)
				// Trusted text input preserves Pending -> Played settlement.
				w.completePlaybackAndAssertPlayed(w.textTurn("u_direct_text", 2, "Read my pending reply"), idScout)
			}
		})

		t.Run(tc.name+"/ambiguous_choice", func(t *testing.T) {
			w := newSpokenPlayWireHarness(t, tc.wire)
			projA, agScout := w.seedAgent("alpha", "scout")
			projB, agAda := w.seedAgent("beta", "ada")

			pcmList, pcmPlayIt := spokenPCM(0x41), spokenPCM(0x51)
			w.register(spokenPlayRoute{pcm: pcmList, transcript: "Any replies?", args: map[string]any{"action": "list"}})
			w.register(spokenPlayRoute{pcm: pcmPlayIt, transcript: "Play it", args: map[string]any{"action": "play_it"}})

			w.connect()
			idScout := w.deliver(projA, agScout)
			idAda := w.deliver(projB, agAda)
			w.setActive()

			msgs := w.turn("u_ambig_list", 1, pcmList)
			assert.Empty(t, replyPlaybackStarts(msgs))

			msgs = w.turn("u_ambig_play_it", 2, pcmPlayIt)
			assert.Empty(t, replyPlaybackStarts(msgs), "ambiguous play_it must not silently play")
			if tc.verifiedInput {
				capt, ok := assistantCaptionMsg(msgs)
				require.True(t, ok, "expected clarifying caption, msgs=%+v", msgs)
				assert.True(t, strings.HasPrefix(capt.Text, "Which reply? "), "caption = %q", capt.Text)
				assert.Equal(t, voiceproto.DirectOutcomeClarification, capt.OutcomeKind)
			} else {
				assert.Empty(t, assistantCaption(msgs))
			}

			w.assertPendingUnplayed(idScout)
			w.assertPendingUnplayed(idAda)
			assert.False(t, w.session().HasActiveInput())
			assert.Empty(t, w.hub.dispatched)
		})

		t.Run(tc.name+"/dismissal_before_play", func(t *testing.T) {
			w := newSpokenPlayWireHarness(t, tc.wire)
			projA, agScout := w.seedAgent("alpha", "scout")
			projB, agAda := w.seedAgent("beta", "ada")

			pcmList, pcmFromScout := spokenPCM(0x61), spokenPCM(0x71)
			w.register(spokenPlayRoute{pcm: pcmList, transcript: "Any replies?", args: map[string]any{"action": "list"}})
			w.register(spokenPlayRoute{pcm: pcmFromScout, transcript: "Play the one from Scout", args: map[string]any{"action": "play_sender", "sender": "scout"}})

			w.connect()
			idScout := w.deliver(projA, agScout)
			idAda := w.deliver(projB, agAda)
			w.setActive()

			msgs := w.turn("u_dismiss_list", 1, pcmList)
			assert.Empty(t, replyPlaybackStarts(msgs))

			sendWSControl(w.t, w.conn, voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
				Epoch: w.ready.Epoch, MessageID: idScout, Action: voiceproto.CardActionDismissed,
			})
			require.Eventually(t, func() bool {
				rec, ok := w.session().Reply(idScout)
				return ok && rec.Dismissed
			}, 2*time.Second, 20*time.Millisecond, "dismissed card state must apply before play")
			w.feed.window(150 * time.Millisecond)

			msgs = w.turn("u_dismiss_play_scout", 2, pcmFromScout)
			assert.Empty(t, replyPlaybackStarts(msgs), "dismissed reply must not play or retarget")
			if tc.verifiedInput {
				capt, ok := assistantCaptionMsg(msgs)
				require.True(t, ok, "expected unavailable caption, msgs=%+v", msgs)
				assert.Equal(t, "That reply is no longer available.", capt.Text)
				assert.Equal(t, voiceproto.DirectOutcomeUnavailable, capt.OutcomeKind)
			} else {
				assert.Empty(t, assistantCaption(msgs))
				// Verified trusted-text selection still reports unavailable without retargeting.
				textMsgs := w.textTurn("u_dismiss_text_scout", 3, "Play the one from Scout")
				assert.Empty(t, replyPlaybackStarts(textMsgs))
				capt, ok := assistantCaptionMsg(textMsgs)
				require.True(t, ok, "expected unavailable caption on trusted text, msgs=%+v", textMsgs)
				assert.Equal(t, "That reply is no longer available.", capt.Text)
				assert.Equal(t, voiceproto.DirectOutcomeUnavailable, capt.OutcomeKind)
			}

			// Remaining pending reply must stay untouched.
			w.assertPendingUnplayed(idAda)
			assert.False(t, w.session().HasActiveInput())
			assert.Empty(t, w.hub.dispatched)
		})

		t.Run(tc.name+"/subject_change_fencing", func(t *testing.T) {
			w := newSpokenPlayWireHarness(t, tc.wire)
			projA, agScout := w.seedAgent("alpha", "scout")

			pcmList, pcmNav, pcmPlayIt, pcmFirst := spokenPCM(0x81), spokenPCM(0x91), spokenPCM(0xA1), spokenPCM(0xB1)
			w.register(spokenPlayRoute{pcm: pcmList, transcript: "Any replies?", args: map[string]any{"action": "list"}})
			w.register(spokenPlayRoute{pcm: pcmNav, transcript: "Read pending updates", args: map[string]any{"action": "navigate_updates"}})
			w.register(spokenPlayRoute{pcm: pcmPlayIt, transcript: "Play it", args: map[string]any{"action": "play_it"}})
			w.register(spokenPlayRoute{pcm: pcmFirst, transcript: "Play the first one", args: map[string]any{"action": "play_ordinal", "ordinal": float64(1)}})

			w.connect()
			idScout := w.deliver(projA, agScout)
			w.setActive()

			msgs := w.turn("u_fence_list", 1, pcmList)
			assert.Empty(t, replyPlaybackStarts(msgs))

			msgs = w.turn("u_fence_nav", 2, pcmNav)
			assert.Empty(t, replyPlaybackStarts(msgs), "navigate_updates must never play a reply")
			navCapt, ok := assistantCaptionMsg(msgs)
			require.True(t, ok, "expected updates navigation caption, msgs=%+v", msgs)
			assert.Equal(t, "Open Updates to choose a card.", navCapt.Text)
			assert.Equal(t, voiceproto.DirectOutcomeLimitation, navCapt.OutcomeKind)

			for i, step := range []struct {
				utt  string
				text string
				pcm  []byte
			}{
				{utt: "u_fence_play_it", text: "Play it", pcm: pcmPlayIt},
				{utt: "u_fence_play_first", text: "Play the first one", pcm: pcmFirst},
			} {
				msgs = w.turn(step.utt, uint32(3+i), step.pcm)
				assert.Empty(t, replyPlaybackStarts(msgs), "fenced turn %s must not play", step.utt)
				if tc.verifiedInput {
					capt, ok := assistantCaptionMsg(msgs)
					require.True(t, ok, "expected fenced clarification for %s, msgs=%+v", step.utt, msgs)
					assert.Equal(t, "Do you mean Updates or replies in Requests?", capt.Text)
					assert.Equal(t, voiceproto.DirectOutcomeClarification, capt.OutcomeKind)
				} else {
					assert.Empty(t, assistantCaption(msgs))
					textMsgs := w.textTurn(step.utt+"_text", uint32(20+i), step.text)
					assert.Empty(t, replyPlaybackStarts(textMsgs))
					capt, ok := assistantCaptionMsg(textMsgs)
					require.True(t, ok, "expected fenced clarification on trusted text %s, msgs=%+v", step.utt, textMsgs)
					assert.Equal(t, "Do you mean Updates or replies in Requests?", capt.Text)
					assert.Equal(t, voiceproto.DirectOutcomeClarification, capt.OutcomeKind)
				}
			}

			w.assertPendingUnplayed(idScout)
			assert.False(t, w.session().HasActiveInput())
			assert.Empty(t, w.hub.dispatched)
		})

		t.Run(tc.name+"/barge_in_and_stop", func(t *testing.T) {
			w := newSpokenPlayWireHarness(t, tc.wire)
			projA, agScout := w.seedAgent("alpha", "scout")

			pcmDirect := spokenPCM(0xC1)
			w.register(spokenPlayRoute{pcm: pcmDirect, transcript: "Read my pending reply", args: map[string]any{"action": "play_pending"}})

			w.connect()
			idScout := w.deliver(projA, agScout)
			w.setActive()

			startPlayback := func(utt string, stream uint32) []voiceproto.Message {
				if tc.verifiedInput {
					return w.turn(utt, stream, pcmDirect)
				}
				return w.tapPlay(idScout)
			}

			if !tc.verifiedInput {
				// Independent negative probe: unverified audio-only play_pending fails closed.
				rejMsgs := w.turn("u_unverified_reject", 50, pcmDirect)
				assert.Empty(t, replyPlaybackStarts(rejMsgs))
				assert.Empty(t, assistantCaption(rejMsgs))
				w.assertPendingUnplayed(idScout)
			}

			// 1. Explicit stop (session.cancel) interrupts active reply playback cleanly.
			msgs := startPlayback("u_stop_play", 1)
			starts := replyPlaybackStarts(msgs)
			require.Len(t, starts, 1, "msgs=%+v", msgs)
			pbStop := starts[0]
			assert.Equal(t, []string{idScout}, pbStop.MessageIDs)
			_, hasEnd := playbackEndFor(msgs, pbStop.PlaybackID)
			require.True(t, hasEnd)

			sendWSControl(w.t, w.conn, voiceproto.SessionCancelMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionCancel,
				Epoch: w.ready.Epoch, Generation: pbStop.Generation, PlaybackID: pbStop.PlaybackID, Reason: "user_stop",
			})
			stopMsgs := w.feed.window(400 * time.Millisecond)
			assert.True(t, hasPlaybackCancel(stopMsgs, pbStop.PlaybackID), "session.cancel must emit playback.cancel, msgs=%+v", stopMsgs)
			assert.True(t, hasReplyCardState(stopMsgs, idScout, voiceproto.CardPlaybackPending), "session.cancel must return card to pending, msgs=%+v", stopMsgs)
			w.assertPendingUnplayed(idScout)
			assert.False(t, w.session().HasActiveInput())

			// 2. Barge-in (input.start) interrupts active reply playback cleanly.
			msgs = startPlayback("u_barge_play", 2)
			starts = replyPlaybackStarts(msgs)
			require.Len(t, starts, 1, "msgs=%+v", msgs)
			pbBarge := starts[0]
			assert.Equal(t, []string{idScout}, pbBarge.MessageIDs)
			_, hasEnd = playbackEndFor(msgs, pbBarge.PlaybackID)
			require.True(t, hasEnd)

			sendWSControl(w.t, w.conn, voiceproto.InputStartMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
				Epoch: w.ready.Epoch, UtteranceID: "u_barge_in", StreamID: 99,
				Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
			})
			bargeMsgs := w.feed.window(400 * time.Millisecond)
			assert.True(t, hasPlaybackCancel(bargeMsgs, pbBarge.PlaybackID), "input.start barge-in must emit playback.cancel, msgs=%+v", bargeMsgs)
			assert.True(t, hasReplyCardState(bargeMsgs, idScout, voiceproto.CardPlaybackPending), "input.start barge-in must return card to pending, msgs=%+v", bargeMsgs)

			// Discard the barge-in input so no input remains active.
			sendWSControl(w.t, w.conn, voiceproto.InputEndMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
				Epoch: w.ready.Epoch, UtteranceID: "u_barge_in", StreamID: 99,
				Disposition: voiceproto.InputDispositionDiscard, Reason: voiceproto.InputEndCancel,
			})
			require.Eventually(t, func() bool {
				return !w.session().HasActiveInput()
			}, 2*time.Second, 20*time.Millisecond, "barge-in input must clear after discard")

			w.assertPendingUnplayed(idScout)
			assert.Empty(t, w.hub.dispatched)
		})
	}
}

// TestSpokenPlayToolSchemaIsLocalAndClosed pins the declared tool shape.
func TestSpokenPlayToolSchemaIsLocalAndClosed(t *testing.T) {
	schema := voiceproto.PendingReplyToolSchema()
	props := schema["properties"].(map[string]any)
	assert.Len(t, props, 4)
	assert.Equal(t, 12, props["ordinal"].(map[string]any)["maximum"])
	_, err := voiceproto.ParsePendingReplyArgs(map[string]any{"action": "play_it", "body": "send this"})
	assert.Error(t, err, "unknown fields must be rejected")
}
