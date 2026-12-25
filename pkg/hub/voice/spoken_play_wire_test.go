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
// model makes for it.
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

func assistantCaption(msgs []voiceproto.Message) string {
	for _, m := range msgs {
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant && c.Text != "" {
			return c.Text
		}
	}
	return ""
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

// setSessionAway applies msg to userID's single retained session before
// returning, so later deliveries deterministically observe the new presence.
func setSessionAway(t *testing.T, h *Handler, userID string, msg voiceproto.ActivityUpdateMessage) {
	t.Helper()
	var sessions []*voiceproto.Session
	h.Registry().ForEachUserSession(userID, func(rec *SessionRecord) { sessions = append(sessions, rec.Session) })
	require.Len(t, sessions, 1)
	require.NoError(t, sessions[0].HandleActivityUpdate(context.Background(), msg))
}

// TestHubWS_SpokenPlayPendingReplies drives play_pending_reply end to end on
// both provider adapters: list, ordinal and sender selection against the last
// presented list (with an intervening arrival), revoked access, quoted and
// echoed commands staying inert, and zero dispatches throughout.
func TestHubWS_SpokenPlayPendingReplies(t *testing.T) {
	for _, tc := range spokenPlayProviders() {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg, register, toolsSeen := tc.wire(t)
			hub := newIntegratedHubDeps(t)

			aliceID := uuid.NewString()
			_, projA, agScout := seedIntEntity(t, hub.st, aliceID, "alpha", "scout")
			_, projB, agAda := seedIntEntity(t, hub.st, aliceID, "beta", "ada")
			_, projC, agZed := seedIntEntity(t, hub.st, aliceID, "gamma", "zed")
			for _, a := range []*store.Agent{agScout, agAda, agZed} {
				hub.setAllowed(aliceID, a.ID, true)
			}
			del, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
			require.NoError(t, err)

			pcmList, pcmSecond, pcmFromScout, pcmQuoted, pcmEcho, pcmAda := spokenPCM(0x10), spokenPCM(0x20), spokenPCM(0x30), spokenPCM(0x40), spokenPCM(0x50), spokenPCM(0x60)
			register(spokenPlayRoute{pcm: pcmList, transcript: "Any replies?", args: map[string]any{"action": "list"}})
			register(spokenPlayRoute{pcm: pcmSecond, transcript: "Play the second one", args: map[string]any{"action": "play_ordinal", "ordinal": float64(2)}})
			register(spokenPlayRoute{pcm: pcmFromScout, transcript: "Play the one from Scout", args: map[string]any{"action": "play_sender", "sender": "scout"}})
			// The model wrongly calls the tool for quoted data and an assistant echo.
			register(spokenPlayRoute{pcm: pcmQuoted, transcript: `He told me "play it" yesterday`, args: map[string]any{"action": "play_it"}})
			register(spokenPlayRoute{pcm: pcmEcho, transcript: "You have one reply from Scout. Say 'play it' to hear it.", args: map[string]any{"action": "play_it"}})
			register(spokenPlayRoute{pcm: pcmAda, transcript: "Play the one from Ada", args: map[string]any{"action": "play_sender", "sender": "ada"}})

			cfg.MaxProviderTurnsBurst = 100 // each spoken answer also consumes a provider turn
			h := NewHandler(hub, cfg)
			ts := httptest.NewServer(h)
			defer ts.Close()
			conn, ready := dialVoiceWSWithCaps(t, ts.URL, aliceID, "", nil)
			feed := startFeed(t, conn)

			// Replies arrive while the user is away, so they stay pending.
			// Applied synchronously on the session: a fire-and-forget wire
			// update can lose the race with the first delivery below, which
			// would then autoplay instead of staying pending.
			setSessionAway(t, h, aliceID, voiceproto.ActivityUpdateMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceAway,
			})
			convID := uuid.NewString()
			deliver := func(proj *store.Project, ag *store.Agent) string {
				m := &store.Message{
					ID: uuid.NewString(), ProjectID: proj.ID, ConversationID: convID,
					Sender: "agent:" + ag.Slug, SenderID: ag.ID, Recipient: "delegate:" + del.ID, RecipientID: del.ID,
					Msg: "Synthetic status report", Type: messages.TypeInstruction, DispatchState: store.MessageDispatchDelivered,
				}
				_, derr := hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
					DelegateID: del.ID, ConversationID: convID, Message: m, SenderAgent: ag,
				})
				require.NoError(t, derr)
				card := feed.nextCard(t)
				require.Equal(t, m.ID, card.MessageID)
				return m.ID
			}
			idScout := deliver(projA, agScout)
			idAda := deliver(projB, agAda)
			sendWSControl(t, conn, voiceproto.ActivityUpdateMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch,
				Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
			})
			feed.window(300 * time.Millisecond)

			// The tool is declared on the planning connection.
			turn := func(utt string, stream uint32, pcm []byte) []voiceproto.Message {
				commitAudioTurnWS(t, conn, ready.Epoch, utt, stream, pcm)
				return feed.window(1500 * time.Millisecond)
			}

			// 1. List: spoken + captioned, nothing plays, nothing is sent.
			msgs := turn("u_list", 1, pcmList)
			require.NotEmpty(t, toolsSeen())
			assert.Contains(t, toolsSeen()[0], voiceproto.PendingReplyToolName)
			capt := assistantCaption(msgs)
			assert.True(t, strings.HasPrefix(capt, "You have two replies, from "), "caption = %q", capt)
			assert.Empty(t, replyPlaybackStarts(msgs))

			// 2. A new arrival between list and selection must not move the target.
			deliver(projC, agZed)
			msgs = turn("u_second", 2, pcmSecond)
			starts := replyPlaybackStarts(msgs)
			require.Len(t, starts, 1, "msgs=%+v", msgs)
			assert.Equal(t, []string{idAda}, starts[0].MessageIDs)

			// 3. Sender selection against the same list.
			msgs = turn("u_scout", 3, pcmFromScout)
			starts = replyPlaybackStarts(msgs)
			require.Len(t, starts, 1, "msgs=%+v", msgs)
			assert.Equal(t, []string{idScout}, starts[0].MessageIDs)

			// 4. Quoted data and an assistant echo are inert even though the
			// model called the tool: no caption, no playback.
			// The Gemini adapter reports no input transcription, so the
			// corroboration guard applies to adapters with verified input.
			inertPCMs := [][]byte{pcmQuoted, pcmEcho}
			if !tc.verifiedInput {
				inertPCMs = nil
			}
			for i, pcm := range inertPCMs {
				msgs = turn("u_inert"+string(rune('a'+i)), uint32(10+i), pcm)
				assert.Empty(t, replyPlaybackStarts(msgs), "inert turn %d played", i)
				assert.Empty(t, assistantCaption(msgs), "inert turn %d spoke", i)
			}

			// 5. Revoked access before play is spoken, never silently retargeted.
			hub.setAllowed(aliceID, agAda.ID, false)
			msgs = turn("u_ada", 20, pcmAda)
			assert.Empty(t, replyPlaybackStarts(msgs))
			assert.Equal(t, "I can't play that reply because access to its sender has changed.", assistantCaption(msgs))

			assert.Empty(t, hub.dispatched, "spoken playback must never dispatch a message")
		})
	}
}

// TestSpokenPlayToolSchemaIsLocalAndClosed pins the declared tool shape.
func TestSpokenPlayToolSchemaIsLocalAndClosed(t *testing.T) {
	schema := voiceproto.PendingReplyToolSchema()
	props := schema["properties"].(map[string]any)
	assert.Len(t, props, 4)
	_, err := voiceproto.ParsePendingReplyArgs(map[string]any{"action": "play_it", "body": "send this"})
	assert.Error(t, err, "unknown fields must be rejected")
}
