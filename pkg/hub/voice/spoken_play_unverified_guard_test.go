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
	"net/http"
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
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

// Note on epistemic framing:
// All erroneous or forged play_pending_reply tool calls in this file are
// offline harness simulations (explicitly scripted on local mock WebSocket
// servers) — NOT observed live provider behavior. These tests deterministically
// pin the Hub-side fail-closed enforcement boundary.

// unverifiedGuardFeed collects both control messages and binary audio frames
// from a Voice WebSocket connection without tripping gorilla's one-shot
// read-deadline failure.
type unverifiedGuardFeed struct {
	msgs   chan voiceproto.Message
	binary chan int
}

func startUnverifiedGuardFeed(t *testing.T, conn *websocket.Conn) *unverifiedGuardFeed {
	t.Helper()
	f := &unverifiedGuardFeed{
		msgs:   make(chan voiceproto.Message, 256),
		binary: make(chan int, 256),
	}
	_ = conn.SetReadDeadline(time.Time{})
	go func() {
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				close(f.msgs)
				close(f.binary)
				return
			}
			switch mt {
			case websocket.BinaryMessage:
				f.binary <- len(data)
			case websocket.TextMessage:
				if m, uerr := voiceproto.UnmarshalMessage(data); uerr == nil {
					f.msgs <- m
				}
			}
		}
	}()
	return f
}

func (f *unverifiedGuardFeed) window(d time.Duration) (msgs []voiceproto.Message, binFrames int) {
	timer := time.After(d)
	for {
		select {
		case m, ok := <-f.msgs:
			if !ok {
				return msgs, binFrames
			}
			msgs = append(msgs, m)
		case n, ok := <-f.binary:
			if !ok {
				return msgs, binFrames
			}
			if n > 0 {
				binFrames++
			}
		case <-timer:
			return msgs, binFrames
		}
	}
}

func (f *unverifiedGuardFeed) nextCard(t *testing.T) voiceproto.ReplyCardMessage {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case m, ok := <-f.msgs:
			require.True(t, ok, "connection closed")
			if c, isCard := m.(voiceproto.ReplyCardMessage); isCard {
				return c
			}
		case <-f.binary:
		case <-timeout:
			t.Fatal("timed out waiting for reply.card")
		}
	}
}

func allCaptionsText(msgs []voiceproto.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		if c, ok := m.(voiceproto.CaptionUpdateMessage); ok {
			b.WriteString(c.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func playbackEndSeq(msgs []voiceproto.Message, playbackID string) int64 {
	for _, m := range msgs {
		if e, ok := m.(voiceproto.PlaybackEndMessage); ok && e.PlaybackID == playbackID {
			return e.LastSentSeq
		}
	}
	return 0
}

func findSingleSession(t *testing.T, h *Handler, userID string) *voiceproto.Session {
	t.Helper()
	var sessions []*voiceproto.Session
	h.Registry().ForEachUserSession(userID, func(rec *SessionRecord) { sessions = append(sessions, rec.Session) })
	require.Len(t, sessions, 1)
	return sessions[0]
}

// TestHubWS_SpokenPlayUnverifiedGuard_ToolDeclarations pins that unverified
// providers (Gemini, ProviderHasVerifiedSpeechInput=false) declare only
// navigate_updates and list on play_pending_reply (never play_pending/play_it/
// play_ordinal/play_sender) and include the honest tap hint, while verified
// providers (OpenAI) retain full spoken-play actions.
func TestHubWS_SpokenPlayUnverifiedGuard_ToolDeclarations(t *testing.T) {
	ctx := context.Background()

	t.Run("gemini_declares_nav_list_only", func(t *testing.T) {
		mock := newMockGeminiServer(t)
		hub := newIntegratedHubDeps(t)
		aliceID := uuid.NewString()
		_, _, agScout := seedIntEntity(t, hub.st, aliceID, "alpha", "scout")
		hub.setAllowed(aliceID, agScout.ID, true)
		_, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
		require.NoError(t, err)

		pcmList := spokenPCM(0x11)
		mock.registerPCMRoute(pcmList, mockRoute{
			targetHint: "spoken-play",
			toolName:   voiceproto.PendingReplyToolName,
			toolArgs:   map[string]any{"action": "list"},
		})

		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeGemini
		cfg.Gemini = GeminiProviderConfig{
			EndpointURL: mock.wsURL(), Model: gemini.DefaultModel,
			CredentialLookup: gemini.StaticCredentialLookup("test-offline-key"), AllowInsecureLoopbackWS: true,
		}
		cfg.MaxProviderTurnsBurst = 50
		h := NewHandler(hub, cfg)
		ts := httptest.NewServer(h)
		defer ts.Close()

		conn, ready := dialVoiceWSWithCaps(t, ts.URL, aliceID, "", []string{voiceproto.CapabilityPlayRetryV1})
		feed := startUnverifiedGuardFeed(t, conn)
		sendWSControl(t, conn, voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch,
			Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
		})
		feed.window(200 * time.Millisecond)

		commitAudioTurnWS(t, conn, ready.Epoch, "u_decl", 1, pcmList)
		feed.window(1200 * time.Millisecond)

		mock.mu.Lock()
		tools := append([]string(nil), mock.planToolsJSON...)
		mock.mu.Unlock()
		require.NotEmpty(t, tools)
		assert.Contains(t, tools[0], `"navigate_updates"`)
		assert.Contains(t, tools[0], `"list"`)
		for _, forbid := range []string{`"play_pending"`, `"play_it"`, `"play_ordinal"`, `"play_sender"`} {
			assert.NotContains(t, tools[0], forbid, "Gemini must not declare unverified action %s", forbid)
		}
		sysInsts := mock.promptCapture.SystemInstructions()
		require.NotEmpty(t, sysInsts)
		assert.Contains(t, strings.Join(sysInsts, "\n"), "Tap Play on the reply card.")
	})

	t.Run("openai_declares_full_verified_actions", func(t *testing.T) {
		mock := newMockOpenAIServer(t)
		hub := newIntegratedHubDeps(t)
		aliceID := uuid.NewString()
		_, _, agScout := seedIntEntity(t, hub.st, aliceID, "alpha", "scout")
		hub.setAllowed(aliceID, agScout.ID, true)
		_, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
		require.NoError(t, err)

		pcmList := spokenPCM(0x12)
		mock.registerPCMRoute(pcmList, mockOpenAIRoute{
			inputTranscript: "Any replies?",
			evidenceMode:    providertest.EvidenceBeforeTool,
			toolName:        voiceproto.PendingReplyToolName,
			toolArgs:        map[string]any{"action": "list"},
		})

		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeOpenAI
		cfg.OpenAI = OpenAIProviderConfig{
			EndpointURL: mock.wsURL(), Model: openai.DefaultModel,
			CredentialLookup: openai.StaticCredentialLookup("test-offline-key"), AllowInsecureLoopbackWS: true,
		}
		cfg.MaxProviderTurnsBurst = 50
		h := NewHandler(hub, cfg)
		ts := httptest.NewServer(h)
		defer ts.Close()

		conn, ready := dialVoiceWSWithCaps(t, ts.URL, aliceID, "", []string{voiceproto.CapabilityPlayRetryV1})
		feed := startUnverifiedGuardFeed(t, conn)
		sendWSControl(t, conn, voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch,
			Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
		})
		feed.window(200 * time.Millisecond)

		commitAudioTurnWS(t, conn, ready.Epoch, "u_decl_oa", 1, pcmList)
		feed.window(1200 * time.Millisecond)

		mock.mu.Lock()
		tools := append([]string(nil), mock.planToolsJSON...)
		mock.mu.Unlock()
		require.NotEmpty(t, tools)
		for _, want := range []string{`"navigate_updates"`, `"list"`, `"play_pending"`, `"play_it"`, `"play_ordinal"`, `"play_sender"`} {
			assert.Contains(t, tools[0], want)
		}
	})
}

// TestHubWS_SpokenPlayUnverifiedGuard_ForgedToolCalls_GeminiAndOpenAI tests
// independent Hub-side fail-closed rejection of forged/simulated erroneous
// play_pending, play_it, play_ordinal, and play_sender tool calls on:
//   - Gemini audio-only (ProviderHasVerifiedSpeechInput=false)
//   - OpenAI with missing, conflicting, and unavailable per-turn evidence
//
// Also verifies: zero reply body in captions/audio, zero played credit, zero
// sends, preserved navigate_updates and list (with "Tap Play on the reply card."),
// explicit card tap recovery (Pending -> Played), trusted text controls, and
// verified OpenAI positive controls.
func TestHubWS_SpokenPlayUnverifiedGuard_ForgedToolCalls_GeminiAndOpenAI(t *testing.T) {
	const canaryBody = "orchid lantern completed three green artifacts"

	t.Run("gemini_audio_only_forged_calls_rejected_and_tap_plus_text_preserved", func(t *testing.T) {
		ctx := context.Background()
		mock := newMockGeminiServer(t)
		hub := newIntegratedHubDeps(t)

		aliceID := uuid.NewString()
		_, projA, agScout := seedIntEntity(t, hub.st, aliceID, "alpha", "scout")
		hub.setAllowed(aliceID, agScout.ID, true)
		del, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
		require.NoError(t, err)

		// Offline harness simulation of tool calls on Gemini audio-only turns.
		pcmList := spokenPCM(0x21)
		pcmNav := spokenPCM(0x22)
		pcmForgedPending := spokenPCM(0x23)
		pcmForgedIt := spokenPCM(0x24)
		pcmForgedOrdinal := spokenPCM(0x25)
		pcmForgedSender := spokenPCM(0x26)

		mock.registerPCMRoute(pcmList, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "list"}})
		mock.registerPCMRoute(pcmNav, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "navigate_updates"}})
		mock.registerPCMRoute(pcmForgedPending, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "play_pending"}})
		mock.registerPCMRoute(pcmForgedIt, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "play_it"}})
		mock.registerPCMRoute(pcmForgedOrdinal, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "play_ordinal", "ordinal": float64(1)}})
		mock.registerPCMRoute(pcmForgedSender, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "play_sender", "sender": "scout"}})

		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeGemini
		cfg.Gemini = GeminiProviderConfig{
			EndpointURL: mock.wsURL(), Model: gemini.DefaultModel,
			CredentialLookup: gemini.StaticCredentialLookup("test-offline-key"), AllowInsecureLoopbackWS: true,
		}
		cfg.MaxProviderTurnsBurst = 100
		h := NewHandler(hub, cfg)
		ts := httptest.NewServer(h)
		defer ts.Close()

		conn, ready := dialVoiceWSWithCaps(t, ts.URL, aliceID, "", []string{voiceproto.CapabilityPlayRetryV1})
		feed := startUnverifiedGuardFeed(t, conn)

		setSessionAway(t, h, aliceID, voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceAway,
		})
		convID := uuid.NewString()
		m := &store.Message{
			ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: convID,
			Sender: "agent:" + agScout.Slug, SenderID: agScout.ID, Recipient: "delegate:" + del.ID, RecipientID: del.ID,
			Msg: canaryBody, Type: messages.TypeInstruction, DispatchState: store.MessageDispatchDelivered,
		}
		_, err = hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
			DelegateID: del.ID, ConversationID: convID, Message: m, SenderAgent: agScout,
		})
		require.NoError(t, err)
		card := feed.nextCard(t)
		require.Equal(t, m.ID, card.MessageID)

		sendWSControl(t, conn, voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch,
			Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
		})
		feed.window(300 * time.Millisecond)

		// 1. Authorized list works and uses the honest selection hint.
		commitAudioTurnWS(t, conn, ready.Epoch, "u_list", 1, pcmList)
		msgs, _ := feed.window(1500 * time.Millisecond)
		listCap := assistantCaption(msgs)
		assert.Equal(t, "You have one reply from scout. Tap Play on the reply card.", listCap)
		assert.NotContains(t, allCaptionsText(msgs), canaryBody)
		assert.Empty(t, replyPlaybackStarts(msgs))

		// 2. navigate_updates is preserved (#13182).
		commitAudioTurnWS(t, conn, ready.Epoch, "u_nav", 2, pcmNav)
		msgs, _ = feed.window(1500 * time.Millisecond)
		assert.Equal(t, "Open Updates to choose a card.", assistantCaption(msgs))
		assert.NotContains(t, allCaptionsText(msgs), canaryBody)
		assert.Empty(t, replyPlaybackStarts(msgs))

		// 3. Re-list so spokenPresented is unfenced, then fire all 4 simulated
		// forged playback actions: every one must fail closed with zero body,
		// zero audio frames, zero playback starts, zero played credit, zero sends.
		commitAudioTurnWS(t, conn, ready.Epoch, "u_relist", 3, pcmList)
		feed.window(1200 * time.Millisecond)

		sess := findSingleSession(t, h, aliceID)
		for idx, tc := range []struct {
			name string
			pcm  []byte
		}{
			{"play_pending", pcmForgedPending},
			{"play_it", pcmForgedIt},
			{"play_ordinal", pcmForgedOrdinal},
			{"play_sender", pcmForgedSender},
		} {
			commitAudioTurnWS(t, conn, ready.Epoch, "u_forged_"+tc.name, uint32(10+idx), tc.pcm)
			msgs, binFrames := feed.window(1200 * time.Millisecond)
			assert.Empty(t, replyPlaybackStarts(msgs), "forged %s must not start reply playback", tc.name)
			assert.Zero(t, binFrames, "forged %s must emit 0 binary audio frames", tc.name)
			assert.Empty(t, assistantCaption(msgs), "forged %s must remain inert", tc.name)
			assert.NotContains(t, allCaptionsText(msgs), canaryBody, "forged %s must never disclose body", tc.name)
			rec, ok := sess.Reply(m.ID)
			require.True(t, ok)
			assert.False(t, rec.Completed, "forged %s must grant zero played credit", tc.name)
		}
		assert.Empty(t, hub.dispatched)

		// 4. Explicit tap recovery: card.action("selected") plays and completes on ack.
		sendWSControl(t, conn, voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction, Epoch: ready.Epoch,
			MessageID: m.ID, Action: voiceproto.CardActionSelected, AttemptID: "tap_recover_1",
		})
		msgs, binFrames := feed.window(1500 * time.Millisecond)
		starts := replyPlaybackStarts(msgs)
		require.Len(t, starts, 1, "explicit card tap must play reply")
		assert.Equal(t, []string{m.ID}, starts[0].MessageIDs)
		assert.Greater(t, binFrames, 0)

		sendWSControl(t, conn, voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready.Epoch,
			Generation: starts[0].Generation, PlaybackID: starts[0].PlaybackID,
			Seq: playbackEndSeq(msgs, starts[0].PlaybackID), Status: voiceproto.PlaybackAckCompleted,
		})
		feed.window(300 * time.Millisecond)
		rec, ok := sess.Reply(m.ID)
		require.True(t, ok)
		assert.True(t, rec.Completed, "explicit tap + ack must settle Pending -> Played")
		assert.Empty(t, hub.dispatched)
	})

	t.Run("openai_missing_conflicting_unavailable_evidence_rejected_and_verified_preserved", func(t *testing.T) {
		ctx := context.Background()
		mock := newMockOpenAIServer(t)
		hub := newIntegratedHubDeps(t)

		aliceID := uuid.NewString()
		_, projA, agScout := seedIntEntity(t, hub.st, aliceID, "alpha", "scout")
		hub.setAllowed(aliceID, agScout.ID, true)
		del, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
		require.NoError(t, err)

		// Verified list + positive control play_it.
		pcmList := spokenPCM(0x31)
		pcmVerifiedPlayIt := spokenPCM(0x32)
		mock.registerPCMRoute(pcmList, mockOpenAIRoute{
			inputTranscript: "Any replies?",
			evidenceMode:    providertest.EvidenceBeforeTool,
			toolName:        voiceproto.PendingReplyToolName,
			toolArgs:        map[string]any{"action": "list"},
		})
		mock.registerPCMRoute(pcmVerifiedPlayIt, mockOpenAIRoute{
			inputTranscript: "Play it",
			evidenceMode:    providertest.EvidenceBeforeTool,
			toolName:        voiceproto.PendingReplyToolName,
			toolArgs:        map[string]any{"action": "play_it"},
		})

		// Offline harness simulations of forged tool calls under missing,
		// conflicting, and unavailable per-turn evidence on OpenAI.
		type forgedCase struct {
			name string
			pcm  []byte
			rt   mockOpenAIRoute
		}
		forgedCases := []forgedCase{
			{
				name: "missing_evidence_play_pending",
				pcm:  spokenPCM(0x41),
				rt: mockOpenAIRoute{
					evidenceMode: providertest.EvidenceNever,
					toolName:     voiceproto.PendingReplyToolName,
					toolArgs:     map[string]any{"action": "play_pending"},
				},
			},
			{
				name: "missing_evidence_play_it",
				pcm:  spokenPCM(0x42),
				rt: mockOpenAIRoute{
					evidenceMode: providertest.EvidenceNever,
					toolName:     voiceproto.PendingReplyToolName,
					toolArgs:     map[string]any{"action": "play_it"},
				},
			},
			{
				name: "conflicting_evidence_play_ordinal",
				pcm:  spokenPCM(0x43),
				rt: mockOpenAIRoute{
					evidenceMode: providertest.EvidenceConflicting,
					toolName:     voiceproto.PendingReplyToolName,
					toolArgs:     map[string]any{"action": "play_ordinal", "ordinal": float64(1)},
				},
			},
			{
				name: "unavailable_evidence_play_sender",
				pcm:  spokenPCM(0x44),
				rt: mockOpenAIRoute{
					transcriptionFailed: true,
					toolName:            voiceproto.PendingReplyToolName,
					toolArgs:            map[string]any{"action": "play_sender", "sender": "scout"},
				},
			},
		}
		for _, fc := range forgedCases {
			mock.registerPCMRoute(fc.pcm, fc.rt)
		}

		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeOpenAI
		cfg.OpenAI = OpenAIProviderConfig{
			EndpointURL: mock.wsURL(), Model: openai.DefaultModel,
			CredentialLookup: openai.StaticCredentialLookup("test-offline-key"), AllowInsecureLoopbackWS: true,
		}
		cfg.MaxProviderTurnsBurst = 100
		h := NewHandler(hub, cfg)
		ts := httptest.NewServer(h)
		defer ts.Close()

		conn, ready := dialVoiceWSWithCaps(t, ts.URL, aliceID, "", []string{voiceproto.CapabilityPlayRetryV1})
		feed := startUnverifiedGuardFeed(t, conn)

		setSessionAway(t, h, aliceID, voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceAway,
		})
		convID := uuid.NewString()
		m := &store.Message{
			ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: convID,
			Sender: "agent:" + agScout.Slug, SenderID: agScout.ID, Recipient: "delegate:" + del.ID, RecipientID: del.ID,
			Msg: canaryBody, Type: messages.TypeInstruction, DispatchState: store.MessageDispatchDelivered,
		}
		_, err = hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
			DelegateID: del.ID, ConversationID: convID, Message: m, SenderAgent: agScout,
		})
		require.NoError(t, err)
		card := feed.nextCard(t)
		require.Equal(t, m.ID, card.MessageID)

		sendWSControl(t, conn, voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch,
			Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
		})
		feed.window(300 * time.Millisecond)

		// Verified list populates spokenPresented with the verified voice hint.
		commitAudioTurnWS(t, conn, ready.Epoch, "u_oa_list", 1, pcmList)
		msgs, _ := feed.window(1500 * time.Millisecond)
		assert.Equal(t, "You have one reply from scout. Say 'play it' to hear it.", assistantCaption(msgs))
		assert.Empty(t, replyPlaybackStarts(msgs))

		// All missing/conflicting/unavailable evidence calls fail closed.
		sess := findSingleSession(t, h, aliceID)
		for idx, fc := range forgedCases {
			commitAudioTurnWS(t, conn, ready.Epoch, "u_oa_"+fc.name, uint32(10+idx), fc.pcm)
			msgs, binFrames := feed.window(1500 * time.Millisecond)
			assert.Empty(t, replyPlaybackStarts(msgs), "%s must not start reply playback", fc.name)
			assert.Zero(t, binFrames, "%s must emit 0 binary audio frames", fc.name)
			assert.Empty(t, assistantCaption(msgs), "%s must remain inert", fc.name)
			assert.NotContains(t, allCaptionsText(msgs), canaryBody, "%s must never disclose body", fc.name)
			rec, ok := sess.Reply(m.ID)
			require.True(t, ok)
			assert.False(t, rec.Completed, "%s must grant zero played credit", fc.name)
		}

		// Verified positive control ("Play it" with EvidenceBeforeTool) plays and completes.
		commitAudioTurnWS(t, conn, ready.Epoch, "u_oa_play_ok", 30, pcmVerifiedPlayIt)
		msgs, binFrames := feed.window(1500 * time.Millisecond)
		starts := replyPlaybackStarts(msgs)
		require.Len(t, starts, 1, "verified OpenAI play_it must be admitted")
		assert.Equal(t, []string{m.ID}, starts[0].MessageIDs)
		assert.Greater(t, binFrames, 0)

		sendWSControl(t, conn, voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready.Epoch,
			Generation: starts[0].Generation, PlaybackID: starts[0].PlaybackID,
			Seq: playbackEndSeq(msgs, starts[0].PlaybackID), Status: voiceproto.PlaybackAckCompleted,
		})
		feed.window(300 * time.Millisecond)
		rec, ok := sess.Reply(m.ID)
		require.True(t, ok)
		assert.True(t, rec.Completed, "verified play_it + ack must settle Pending -> Played")
		assert.Empty(t, hub.dispatched)
	})
}

// TestHubWS_SpokenPlayUnverifiedGuard_CompetingSourceArrivalOrders verifies
// both competing-source arrival orders on Gemini audio-only with real SQLite
// proactive Updates:
//   - competing_updates_before_list: Update exists before list -> list clarifies
//     and fences; forged play_pending / play_it rejected fail-closed.
//   - competing_updates_after_list: list succeeds first ("Tap Play on the reply
//     card."), then Update arrives -> forged play_it / play_pending rejected
//     fail-closed (zero disclosure, zero played credit, zero sends).
func TestHubWS_SpokenPlayUnverifiedGuard_CompetingSourceArrivalOrders(t *testing.T) {
	const replyCanary = "orchid lantern completed three green artifacts"
	const updateCanary = "amber compass finished stage two"

	for _, order := range []string{"competing_updates_before_list", "competing_updates_after_list"} {
		t.Run(order, func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
			mock := newMockGeminiServer(t)
			hub := newIntegratedHubDeps(t)

			aliceID := uuid.NewString()
			_, projA, agScout := seedIntEntity(t, hub.st, aliceID, "alpha", "scout")
			hub.setAllowed(aliceID, agScout.ID, true)
			del, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
			require.NoError(t, err)

			client := enttest.NewClient(t)
			ps := entadapter.NewVoiceProactiveStore(client)

			convID := uuid.NewString()
			seedUpdate := func() {
				u := makeCountTestUpdate(aliceID, uuid.NewString(), uuid.NewString(), agScout.ID, "BuildA", store.VoiceProactiveStatusCatchUp, 1, now)
				u.ProjectID = projA.ID
				u.SourceConversationID = convID
				u.Summary = updateCanary
				_, uerr := ps.CreateUpdate(ctx, u)
				require.NoError(t, uerr)
			}

			pcmList := spokenPCM(0x51)
			pcmForgedIt := spokenPCM(0x52)
			pcmForgedPending := spokenPCM(0x53)
			mock.registerPCMRoute(pcmList, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "list"}})
			mock.registerPCMRoute(pcmForgedIt, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "play_it"}})
			mock.registerPCMRoute(pcmForgedPending, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "play_pending"}})

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeGemini
			cfg.Clock = func() time.Time { return now }
			cfg.ProactiveStore = ps
			cfg.ProactiveUpdatesEnabled = func() bool { return true }
			cfg.VerifyProactiveSourceAccess = func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
				return SourceAccessResult{Allowed: true}, nil
			}
			cfg.Gemini = GeminiProviderConfig{
				EndpointURL: mock.wsURL(), Model: gemini.DefaultModel,
				CredentialLookup: gemini.StaticCredentialLookup("test-offline-key"), AllowInsecureLoopbackWS: true,
			}
			cfg.MaxProviderTurnsBurst = 100
			h := NewHandler(hub, cfg)
			ts := httptest.NewServer(h)
			defer ts.Close()

			dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext}}
			conn, _, err := dialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer " + aliceID}})
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			writeControl(t, conn, voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
				ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
				InstallationID: "vi_guard_" + order, DeviceID: "vd_guard_" + order,
				Capabilities: []string{voiceproto.CapabilityPlayRetryV1, voiceproto.CapabilityProactive, voiceproto.CapabilityDirectAnswers},
			})
			readyMsg := readControl(t, conn)
			ready, ok := readyMsg.(voiceproto.SessionReadyMessage)
			require.True(t, ok)
			require.Contains(t, ready.Capabilities, voiceproto.CapabilityProactive)
			feed := startUnverifiedGuardFeed(t, conn)

			setSessionAway(t, h, aliceID, voiceproto.ActivityUpdateMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceAway,
			})
			m := &store.Message{
				ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: convID,
				Sender: "agent:" + agScout.Slug, SenderID: agScout.ID, Recipient: "delegate:" + del.ID, RecipientID: del.ID,
				Msg: replyCanary, Type: messages.TypeInstruction, DispatchState: store.MessageDispatchDelivered,
			}
			_, err = hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
				DelegateID: del.ID, ConversationID: convID, Message: m, SenderAgent: agScout,
			})
			require.NoError(t, err)
			card := feed.nextCard(t)
			require.Equal(t, m.ID, card.MessageID)

			sendWSControl(t, conn, voiceproto.ActivityUpdateMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch,
				Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
			})
			feed.window(300 * time.Millisecond)

			if order == "competing_updates_before_list" {
				seedUpdate()
			}

			// Turn 1: unverified list.
			commitAudioTurnWS(t, conn, ready.Epoch, "u_list", 1, pcmList)
			msgs, _ := feed.window(1500 * time.Millisecond)
			if order == "competing_updates_before_list" {
				assert.Equal(t, "Do you mean Updates or replies in Requests?", assistantCaption(msgs))
			} else {
				assert.Equal(t, "You have one reply from scout. Tap Play on the reply card.", assistantCaption(msgs))
			}
			assert.Empty(t, replyPlaybackStarts(msgs))
			assert.NotContains(t, allCaptionsText(msgs), replyCanary)
			assert.NotContains(t, allCaptionsText(msgs), updateCanary)

			if order == "competing_updates_after_list" {
				seedUpdate()
			}

			// Turn 2 & 3: simulated forged play_it and play_pending fail closed.
			sess := findSingleSession(t, h, aliceID)
			for idx, tc := range []struct {
				name string
				pcm  []byte
			}{
				{"play_it", pcmForgedIt},
				{"play_pending", pcmForgedPending},
			} {
				commitAudioTurnWS(t, conn, ready.Epoch, "u_forged_"+tc.name, uint32(10+idx), tc.pcm)
				msgs, binFrames := feed.window(1200 * time.Millisecond)
				assert.Empty(t, replyPlaybackStarts(msgs), "%s/%s must not play", order, tc.name)
				assert.Zero(t, binFrames, "%s/%s must emit 0 binary audio frames", order, tc.name)
				assert.Empty(t, assistantCaption(msgs), "%s/%s must stay inert", order, tc.name)
				assert.NotContains(t, allCaptionsText(msgs), replyCanary)
				assert.NotContains(t, allCaptionsText(msgs), updateCanary)
				rec, ok := sess.Reply(m.ID)
				require.True(t, ok)
				assert.False(t, rec.Completed)
			}
			assert.Empty(t, hub.dispatched)
		})
	}
}

// TestHubWS_SpokenPlayUnverifiedGuard_StaleSelection_RevokedAccess_And_TrustedText
// verifies stale selection (before listing / across reconnect), revoked access,
// and trusted text input controls on an unverified-speech (Gemini) session.
func TestHubWS_SpokenPlayUnverifiedGuard_StaleSelection_RevokedAccess_And_TrustedText(t *testing.T) {
	const canaryBody = "cobalt sparrow verified release notes"
	ctx := context.Background()
	mock := newMockGeminiServer(t)
	hub := newIntegratedHubDeps(t)

	aliceID := uuid.NewString()
	_, projA, agScout := seedIntEntity(t, hub.st, aliceID, "alpha", "scout")
	_, projB, agAda := seedIntEntity(t, hub.st, aliceID, "beta", "ada")
	hub.setAllowed(aliceID, agScout.ID, true)
	hub.setAllowed(aliceID, agAda.ID, true)
	del, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)

	pcmList := spokenPCM(0x61)
	pcmForgedIt := spokenPCM(0x62)
	pcmForgedSender := spokenPCM(0x63)
	mock.registerPCMRoute(pcmList, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "list"}})
	mock.registerPCMRoute(pcmForgedIt, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "play_it"}})
	mock.registerPCMRoute(pcmForgedSender, mockRoute{targetHint: "sp", toolName: voiceproto.PendingReplyToolName, toolArgs: map[string]any{"action": "play_sender", "sender": "ada"}})

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL: mock.wsURL(), Model: gemini.DefaultModel,
		CredentialLookup: gemini.StaticCredentialLookup("test-offline-key"), AllowInsecureLoopbackWS: true,
	}
	cfg.MaxProviderTurnsBurst = 100
	h := NewHandler(hub, cfg)
	ts := httptest.NewServer(h)
	defer ts.Close()

	conn, ready := dialVoiceWSWithCaps(t, ts.URL, aliceID, "", nil)
	feed := startUnverifiedGuardFeed(t, conn)

	setSessionAway(t, h, aliceID, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch, Presence: voiceproto.PresenceAway,
	})
	convID := uuid.NewString()
	deliver := func(proj *store.Project, ag *store.Agent, body string) string {
		m := &store.Message{
			ID: uuid.NewString(), ProjectID: proj.ID, ConversationID: convID,
			Sender: "agent:" + ag.Slug, SenderID: ag.ID, Recipient: "delegate:" + del.ID, RecipientID: del.ID,
			Msg: body, Type: messages.TypeInstruction, DispatchState: store.MessageDispatchDelivered,
		}
		_, derr := hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
			DelegateID: del.ID, ConversationID: convID, Message: m, SenderAgent: ag,
		})
		require.NoError(t, derr)
		card := feed.nextCard(t)
		require.Equal(t, m.ID, card.MessageID)
		return m.ID
	}
	idScout := deliver(projA, agScout, canaryBody)
	idAda := deliver(projB, agAda, "ada private body")

	sendWSControl(t, conn, voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: ready.Epoch,
		Presence: voiceproto.PresenceActive, MicState: voiceproto.MicStateOnDevice,
	})
	feed.window(300 * time.Millisecond)

	// 1. Stale selection (before any list is presented): forged unverified play_it
	// fails closed inertly without leaking senders or playing.
	commitAudioTurnWS(t, conn, ready.Epoch, "u_stale_forged", 1, pcmForgedIt)
	msgs, binFrames := feed.window(1200 * time.Millisecond)
	assert.Empty(t, replyPlaybackStarts(msgs))
	assert.Zero(t, binFrames)
	assert.Empty(t, assistantCaption(msgs))

	// 2. Revoked access: revoke Ada, then forged play_sender("ada") fails closed
	// and list omits Ada without leaking her body.
	hub.setAllowed(aliceID, agAda.ID, false)
	commitAudioTurnWS(t, conn, ready.Epoch, "u_revoked_forged", 2, pcmForgedSender)
	msgs, binFrames = feed.window(1200 * time.Millisecond)
	assert.Empty(t, replyPlaybackStarts(msgs))
	assert.Zero(t, binFrames)
	assert.Empty(t, assistantCaption(msgs))

	commitAudioTurnWS(t, conn, ready.Epoch, "u_list_after_revoke", 3, pcmList)
	msgs, _ = feed.window(1500 * time.Millisecond)
	assert.Equal(t, "You have one reply from scout. Tap Play on the reply card.", assistantCaption(msgs))
	assert.NotContains(t, allCaptionsText(msgs), "ada")
	assert.NotContains(t, allCaptionsText(msgs), "ada private body")

	// 3. Trusted text control on Gemini session: "Read my pending reply" plays
	// Scout's reply through the Hub card-play pipeline and settles on ack, with
	// zero sends.
	sess := findSingleSession(t, h, aliceID)
	require.NoError(t, sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: ready.Epoch,
		UtteranceID: "u_text_play", StreamID: 40, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	}, "req_text_play", "Read my pending reply"))
	require.NoError(t, sess.HandleInputEnd(ctx, voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: ready.Epoch,
		UtteranceID: "u_text_play", StreamID: 40, Disposition: voiceproto.InputDispositionCommit,
		Reason: voiceproto.InputEndRelease,
	}))
	msgs, binFrames = feed.window(1500 * time.Millisecond)
	starts := replyPlaybackStarts(msgs)
	require.Len(t, starts, 1, "trusted text 'Read my pending reply' must remain preserved")
	assert.Equal(t, []string{idScout}, starts[0].MessageIDs)
	assert.Greater(t, binFrames, 0)

	sendWSControl(t, conn, voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: ready.Epoch,
		Generation: starts[0].Generation, PlaybackID: starts[0].PlaybackID,
		Seq: playbackEndSeq(msgs, starts[0].PlaybackID), Status: voiceproto.PlaybackAckCompleted,
	})
	feed.window(300 * time.Millisecond)
	recScout, ok := sess.Reply(idScout)
	require.True(t, ok)
	assert.True(t, recScout.Completed)
	recAda, ok := sess.Reply(idAda)
	require.True(t, ok)
	assert.False(t, recAda.Completed)
	assert.Empty(t, hub.dispatched)
}
