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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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
)

// gatedSynthProvider blocks SynthesizeSpeech for targeted refIDs so Hub WS
// tests can prove the read loop stays non-blocking during slow synthesis.
type gatedSynthProvider struct {
	*voiceproto.SimProvider
	mu         sync.Mutex
	holds      map[string]chan struct{}
	failRefs   map[string]int
	entered    chan string
	canceled   chan string
	synthCalls atomic.Int32
}

func newGatedSynthProvider() *gatedSynthProvider {
	return &gatedSynthProvider{
		SimProvider: voiceproto.NewSimProvider(),
		holds:       make(map[string]chan struct{}),
		failRefs:    make(map[string]int),
		entered:     make(chan string, 32),
		canceled:    make(chan string, 32),
	}
}

func (p *gatedSynthProvider) holdRef(refID string) func() {
	ch := make(chan struct{})
	p.mu.Lock()
	p.holds[refID] = ch
	p.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func (p *gatedSynthProvider) setFailRef(refID string, count int) {
	p.mu.Lock()
	p.failRefs[refID] = count
	p.mu.Unlock()
}

func (p *gatedSynthProvider) SynthesizeSpeech(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	p.synthCalls.Add(1)
	p.mu.Lock()
	hold := p.holds[refID]
	delete(p.holds, refID)
	p.mu.Unlock()

	select {
	case p.entered <- refID:
	default:
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			select {
			case p.canceled <- refID:
			default:
			}
			return nil, ctx.Err()
		}
	}

	p.mu.Lock()
	fail := p.failRefs[refID] > 0
	if fail {
		p.failRefs[refID]--
	}
	p.mu.Unlock()
	if fail {
		return nil, errors.New("forced synthesis error")
	}
	return p.SimProvider.SynthesizeSpeech(ctx, refID, text, format, frameCount)
}

func TestHandler_CardPlayNonBlockingReadLoop_DedupAndSwitch(t *testing.T) {
	deps := newFakeDeps()
	prov := newGatedSynthProvider()
	disp := newGatedDispatcher()

	var sessMu sync.Mutex
	var liveSess *voiceproto.Session

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		s := voiceproto.NewSession(prov, disp, sc)
		sessMu.Lock()
		liveSess = s
		sessMu.Unlock()
		return s
	}

	ts, _ := startTestServer(t, deps, cfg)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityPlayRetryV1},
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	require.True(t, ready.PlayRetryV1)

	sessMu.Lock()
	sess := liveSess
	sessMu.Unlock()
	require.NotNil(t, sess)

	// Seed two speech_failed cards via DeliverDelayedReply.
	prov.setFailRef("m_card_a", 1)
	prov.setFailRef("m_card_b", 1)
	require.NoError(t, sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID: "m_card_a", Sender: "build-red", Project: "red", Summary: "Card A text.", FrameCount: 2,
	}))
	require.NoError(t, sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
		MessageID: "m_card_b", Sender: "build-red", Project: "red", Summary: "Card B text.", FrameCount: 2,
	}))
	// Flush seeded frames by sending a no-op displayed action or waiting for outbound hook.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "m_card_a", Action: voiceproto.CardActionDisplayed,
	})

	// Drain initial delivery messages.
	var msgsMu sync.Mutex
	var received []voiceproto.Message
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			mt, data, rerr := conn.ReadMessage()
			if rerr != nil {
				return
			}
			if mt != websocket.TextMessage {
				continue
			}
			if m, uerr := voiceproto.UnmarshalMessage(data); uerr == nil {
				msgsMu.Lock()
				received = append(received, m)
				msgsMu.Unlock()
			}
		}
	}()

	require.Eventually(t, func() bool {
		msgsMu.Lock()
		defer msgsMu.Unlock()
		seenA, seenB := false, false
		for _, m := range received {
			if c, ok := m.(voiceproto.ReplyCardMessage); ok && c.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
				if c.MessageID == "m_card_a" {
					seenA = true
				}
				if c.MessageID == "m_card_b" {
					seenB = true
				}
			}
		}
		return seenA && seenB
	}, 2*time.Second, 10*time.Millisecond)

	// Hold card A synthesis open in the Step 2d worker.
	for len(prov.entered) > 0 {
		<-prov.entered
	}
	callsBefore := prov.synthCalls.Load()
	releaseA := prov.holdRef("m_card_a")
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "m_card_a", Action: voiceproto.CardActionSelected, AttemptID: "pa-1",
	})
	select {
	case ref := <-prov.entered:
		require.Equal(t, "m_card_a", ref)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_card_a synthesis")
	}

	// While m_card_a synthesis is blocked, the WS read loop MUST respond immediately
	// to a duplicate tap with card_play_busy (proving non-blocking admission + dedup).
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "m_card_a", Action: voiceproto.CardActionSelected, AttemptID: "pa-dup",
	})
	require.Eventually(t, func() bool {
		msgsMu.Lock()
		defer msgsMu.Unlock()
		for _, m := range received {
			if e, ok := m.(voiceproto.SessionErrorMessage); ok &&
				e.Stage == voiceproto.ErrorStageCardPlayBusy &&
				e.MessageID == "m_card_a" &&
				e.AttemptID == "pa-dup" {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "WS read loop must respond to duplicate tap while synthesis is blocked")

	// Switch to card B while card A is still blocked -> cancels card A and plays card B.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "m_card_b", Action: voiceproto.CardActionSelected, AttemptID: "pa-b",
	})
	select {
	case ref := <-prov.canceled:
		require.Equal(t, "m_card_a", ref)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_card_a cancellation on card switch")
	}
	releaseA()

	require.Eventually(t, func() bool {
		msgsMu.Lock()
		defer msgsMu.Unlock()
		for _, m := range received {
			if ps, ok := m.(voiceproto.PlaybackStartMessage); ok &&
				ps.Kind == voiceproto.PlaybackKindReply &&
				ps.AttemptID == "pa-b" &&
				len(ps.MessageIDs) == 1 && ps.MessageIDs[0] == "m_card_b" {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "card B must play with attempt_id=pa-b")

	// Only 2 synthesis calls (1 canceled card A + 1 card B); duplicate tap never synthesized.
	assert.Equal(t, int32(2), prov.synthCalls.Load()-callsBefore)

	_ = conn.Close()
	<-readDone
}

func TestIntegration_CardPlay_RepeatedFailureThenSuccess_GeminiAndOpenAI(t *testing.T) {
	providers := []struct {
		name string
		wire func(t *testing.T) (cfg Config, setFail func(bool))
	}{
		{
			name: "gemini",
			wire: func(t *testing.T) (Config, func(bool)) {
				mock := newMockGeminiServer(t)
				cfg := DefaultConfig()
				cfg.ProviderMode = ProviderModeGemini
				cfg.Gemini = GeminiProviderConfig{
					EndpointURL:             mock.wsURL(),
					Model:                   gemini.DefaultModel,
					CredentialLookup:        gemini.StaticCredentialLookup("test-offline-key"),
					AllowInsecureLoopbackWS: true,
				}
				return cfg, func(fail bool) {
					mock.mu.Lock()
					mock.failSynthesis = fail
					mock.mu.Unlock()
				}
			},
		},
		{
			name: "openai",
			wire: func(t *testing.T) (Config, func(bool)) {
				mock := newMockOpenAIServer(t)
				cfg := DefaultConfig()
				cfg.ProviderMode = ProviderModeOpenAI
				cfg.OpenAI = OpenAIProviderConfig{
					EndpointURL:             mock.wsURL(),
					Model:                   openai.DefaultModel,
					CredentialLookup:        openai.StaticCredentialLookup("test-offline-key"),
					AllowInsecureLoopbackWS: true,
				}
				return cfg, func(fail bool) {
					mock.mu.Lock()
					mock.failSynthesis = fail
					mock.mu.Unlock()
				}
			},
		},
	}

	for _, tc := range providers {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			hub := newIntegratedHubDeps(t)
			cfg, setFail := tc.wire(t)

			aliceID := uuid.NewString()
			_, projA, agA := seedIntEntity(t, hub.st, aliceID, "alpha", "agent-alpha")
			hub.setAllowed(aliceID, agA.ID, true)
			delAlice, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
			require.NoError(t, err)

			h := NewHandler(hub, cfg)
			ts := httptest.NewServer(h)
			defer ts.Close()

			dial := func(caps []string, sessionID string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
				wsURI := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/voice/ws"
				hdr := http.Header{
					"Origin":        []string{ts.URL},
					"Authorization": []string{"Bearer " + aliceID},
				}
				c, _, err := websocket.DefaultDialer.Dial(wsURI, hdr)
				require.NoError(t, err)
				helloRaw, _ := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
					V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
					SessionID: sessionID, ClientKind: voiceproto.ClientKindWeb,
					Audio: voiceproto.DefaultAudioFormat(), Capabilities: caps,
				})
				require.NoError(t, c.WriteMessage(websocket.TextMessage, helloRaw))
				ready, _, _ := readUntilMessage[voiceproto.SessionReadyMessage](t, c, 2*time.Second)
				return c, ready
			}

			conn, ready := dial([]string{voiceproto.CapabilityPlayRetryV1}, "")
			defer func() { _ = conn.Close() }()
			require.True(t, ready.PlayRetryV1)

			// Seed 3 replies while synthesis fails so all 3 land in speech_failed.
			setFail(true)
			convID := uuid.NewString()
			replyIDs := make([]string, 3)
			for i := 0; i < 3; i++ {
				m := &store.Message{
					ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: convID,
					Sender: "agent:" + agA.Slug, SenderID: agA.ID,
					Recipient: "delegate:" + delAlice.ID, RecipientID: delAlice.ID,
					Msg: "Synthetic reply text", Type: messages.TypeInstruction,
					DispatchState: store.MessageDispatchDelivered,
				}
				replyIDs[i] = m.ID
				_, err := hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
					DelegateID: delAlice.ID, ConversationID: convID, Message: m, SenderAgent: agA,
				})
				require.NoError(t, err)
				// Wait for the speech_failed card for this reply.
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					card, _, _ := readUntilMessage[voiceproto.ReplyCardMessage](t, conn, 3*time.Second)
					if card.MessageID == m.ID && card.PlaybackState == voiceproto.CardPlaybackSpeechFailed {
						break
					}
				}
			}

			// Reconnect to the same session with play_retry_v1 -> all 3 failed cards retained.
			_ = conn.Close()
			conn2, ready2 := dial([]string{voiceproto.CapabilityPlayRetryV1}, ready.SessionID)
			defer func() { _ = conn2.Close() }()
			require.True(t, ready2.PlayRetryV1)
			require.Equal(t, 3, ready2.PendingCount)

			// 1. Dismiss reply 0 as control.
			disRaw, _ := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
				Epoch: ready2.Epoch, MessageID: replyIDs[0], Action: voiceproto.CardActionDismissed,
			})
			require.NoError(t, conn2.WriteMessage(websocket.TextMessage, disRaw))

			// 2. Revoke access -> reply 1 gets card-scoped forbidden (stage=card_play_forbidden, message_id, attempt_id).
			hub.setAllowed(aliceID, agA.ID, false)
			selForb, _ := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
				Epoch: ready2.Epoch, MessageID: replyIDs[1], Action: voiceproto.CardActionSelected, AttemptID: "pa-forb",
			})
			require.NoError(t, conn2.WriteMessage(websocket.TextMessage, selForb))
			forbErr, _, _ := readUntilMessage[voiceproto.SessionErrorMessage](t, conn2, 2*time.Second)
			assert.Equal(t, voiceproto.ErrCodeForbidden, forbErr.Code)
			assert.Equal(t, voiceproto.ErrorStageCardPlayForbidden, forbErr.Stage)
			assert.Equal(t, replyIDs[1], forbErr.MessageID)
			assert.Equal(t, "pa-forb", forbErr.AttemptID)

			// 3. Restore access; retry reply 2 while synthesis still fails -> card-scoped speech_failed with attempt_id=pa-fail.
			hub.setAllowed(aliceID, agA.ID, true)
			selFail, _ := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
				Epoch: ready2.Epoch, MessageID: replyIDs[2], Action: voiceproto.CardActionSelected, AttemptID: "pa-fail",
			})
			require.NoError(t, conn2.WriteMessage(websocket.TextMessage, selFail))
			sfErr, _, _ := readUntilMessage[voiceproto.SessionErrorMessage](t, conn2, 3*time.Second)
			assert.Equal(t, voiceproto.ErrCodeSpeechFailed, sfErr.Code)
			assert.Equal(t, voiceproto.ErrorStageSpeechSynthesis, sfErr.Stage)
			assert.Equal(t, replyIDs[2], sfErr.MessageID)
			assert.Equal(t, "pa-fail", sfErr.AttemptID)
			sfCard, _, _ := readUntilMessage[voiceproto.ReplyCardMessage](t, conn2, 3*time.Second)
			assert.Equal(t, replyIDs[2], sfCard.MessageID)
			assert.Equal(t, voiceproto.CardPlaybackSpeechFailed, sfCard.PlaybackState)
			assert.Equal(t, "pa-fail", sfCard.AttemptID)

			// 4. Synthesis recovers; retry reply 2 -> playback.start(kind=reply, attempt_id=pa-ok) + reply.card(playing, attempt_id=pa-ok).
			setFail(false)
			selOK, _ := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
				Epoch: ready2.Epoch, MessageID: replyIDs[2], Action: voiceproto.CardActionSelected, AttemptID: "pa-ok",
			})
			require.NoError(t, conn2.WriteMessage(websocket.TextMessage, selOK))
			pbStart, _, _ := readUntilMessage[voiceproto.PlaybackStartMessage](t, conn2, 3*time.Second)
			assert.Equal(t, voiceproto.PlaybackKindReply, pbStart.Kind)
			assert.Equal(t, []string{replyIDs[2]}, pbStart.MessageIDs)
			assert.Equal(t, "pa-ok", pbStart.AttemptID)
		})
	}
}

func TestIntegration_CardPlay_LegacyPeerStrictDecoder(t *testing.T) {
	ctx := context.Background()
	mock := newMockGeminiServer(t)
	hub := newIntegratedHubDeps(t)

	aliceID := uuid.NewString()
	_, projA, agA := seedIntEntity(t, hub.st, aliceID, "alpha", "agent-alpha")
	hub.setAllowed(aliceID, agA.ID, true)
	delAlice, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             mock.wsURL(),
		Model:                   gemini.DefaultModel,
		CredentialLookup:        gemini.StaticCredentialLookup("test-offline-key"),
		AllowInsecureLoopbackWS: true,
	}
	h := NewHandler(hub, cfg)
	ts := httptest.NewServer(h)
	defer ts.Close()

	wsURI := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/voice/ws"
	hdr := http.Header{
		"Origin":        []string{ts.URL},
		"Authorization": []string{"Bearer " + aliceID},
	}
	conn, _, err := websocket.DefaultDialer.Dial(wsURI, hdr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	// Legacy hello: NO play_retry_v1 capability.
	helloRaw, _ := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, helloRaw))

	// Read raw ready frame and assert play_retry_v1 is omitted.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, rawReady, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, mt)
	var readyObj map[string]any
	require.NoError(t, json.Unmarshal(rawReady, &readyObj))
	_, hasPlayRetry := readyObj["play_retry_v1"]
	assert.False(t, hasPlayRetry, "legacy session.ready must omit play_retry_v1")
	readyMsg, err := voiceproto.UnmarshalMessage(rawReady)
	require.NoError(t, err)
	ready := readyMsg.(voiceproto.SessionReadyMessage)

	// Deliver a reply and revoke access -> legacy session.error(forbidden) must omit stage/message_id/attempt_id.
	mock.mu.Lock()
	mock.failSynthesis = true
	mock.mu.Unlock()
	convID := uuid.NewString()
	replyMsg := &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: convID,
		Sender: "agent:" + agA.Slug, SenderID: agA.ID,
		Recipient: "delegate:" + delAlice.ID, RecipientID: delAlice.ID,
		Msg: "Legacy reply", Type: messages.TypeInstruction,
		DispatchState: store.MessageDispatchDelivered,
	}
	_, err = hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
		DelegateID: delAlice.ID, ConversationID: convID, Message: replyMsg, SenderAgent: agA,
	})
	require.NoError(t, err)
	_, _, _ = readUntilMessage[voiceproto.ReplyCardMessage](t, conn, 3*time.Second)

	hub.setAllowed(aliceID, agA.ID, false)
	selRaw, _ := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: replyMsg.ID, Action: voiceproto.CardActionSelected,
	})
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, selRaw))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, raw, rerr := conn.ReadMessage()
		require.NoError(t, rerr)
		if mt != websocket.TextMessage {
			continue
		}
		var obj map[string]any
		require.NoError(t, json.Unmarshal(raw, &obj))
		if obj["type"] == string(voiceproto.TypeSessionError) && obj["code"] == string(voiceproto.ErrCodeForbidden) {
			_, hasStage := obj["stage"]
			_, hasMsgID := obj["message_id"]
			_, hasAttempt := obj["attempt_id"]
			assert.False(t, hasStage, "legacy forbidden error must omit stage")
			assert.False(t, hasMsgID, "legacy forbidden error must omit message_id")
			assert.False(t, hasAttempt, "legacy forbidden error must omit attempt_id")
			return
		}
	}
	t.Fatal("timed out waiting for legacy forbidden session.error")
}

func TestHandler_CardPlayDiag_PendingDropsAndDuplicateTapNoLeak(t *testing.T) {
	deps := newFakeDeps()
	var logBuf syncBuffer
	deps.logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	prov := newGatedSynthProvider()
	disp := newGatedDispatcher()

	var sessMu sync.Mutex
	var liveSess *voiceproto.Session

	cfg := DefaultConfig()
	cfg.SessionFactory = func(_ string, sc voiceproto.SessionConfig) *voiceproto.Session {
		s := voiceproto.NewSession(prov, disp, sc)
		sessMu.Lock()
		liveSess = s
		sessMu.Unlock()
		return s
	}

	ts, _ := startTestServer(t, deps, cfg)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(ts), http.Header{"Authorization": []string{"Bearer user:alice"}})
	require.NoError(t, err)

	writeControl(t, conn, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityPlayRetryV1, voiceproto.CapabilityDiagnosticsV1},
	})
	ready := readControl(t, conn).(voiceproto.SessionReadyMessage)
	require.True(t, ready.PlayRetryV1)
	require.True(t, ready.DiagV1)

	sessMu.Lock()
	sess := liveSess
	sessMu.Unlock()
	require.NotNil(t, sess)

	// Seed 3 speech_failed cards.
	for _, id := range []string{"m_da", "m_db", "m_dc"} {
		prov.setFailRef(id, 1)
		require.NoError(t, sess.DeliverDelayedReply(context.Background(), voiceproto.IncomingReply{
			MessageID: id, Sender: "build-red", Project: "red", Summary: "Diag card " + id, FrameCount: 2,
		}))
	}
	for len(prov.entered) > 0 {
		<-prov.entered
	}

	// Drain socket in background.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, _, rerr := conn.ReadMessage(); rerr != nil {
				return
			}
		}
	}()

	// 1. Hold m_da in synthesis.
	releaseA := prov.holdRef("m_da")
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "m_da", Action: voiceproto.CardActionSelected, AttemptID: "pa-a1",
	})
	select {
	case ref := <-prov.entered:
		require.Equal(t, "m_da", ref)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_da synthesis")
	}

	// 2. Duplicate tap on m_da while active -> must get its own refused terminal without clobbering pa-a1.
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "m_da", Action: voiceproto.CardActionSelected, AttemptID: "pa-a2",
	})

	// 3. Queue m_db (cancels m_da, enters pending), then immediately queue m_dc (overwrites pending m_db),
	//    then send input.start (drops pending m_dc) — wait for m_da cancel before releasing.
	// Hold m_db and m_dc too so m_dc remains pending or active cleanly before disconnect.
	releaseB := prov.holdRef("m_db")
	defer releaseB()
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "m_db", Action: voiceproto.CardActionSelected, AttemptID: "pa-b1",
	})
	writeControl(t, conn, voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: ready.Epoch, MessageID: "m_dc", Action: voiceproto.CardActionSelected, AttemptID: "pa-c1",
	})
	writeControl(t, conn, voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
		Epoch: ready.Epoch, UtteranceID: "utt-diag-1", StreamID: 1,
		Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})

	select {
	case <-prov.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m_da cancellation")
	}
	releaseA()

	// Close WS and wait for handler teardown to complete so all disconnect terminals are flushed.
	_ = conn.Close()
	<-readDone

	// Parse all voice.reply.event log records and verify EVERY play_action_written play_ref
	// received EXACTLY ONE reply.play_terminal event.
	require.Eventually(t, func() bool {
		written := map[string]int{}
		terminal := map[string]int{}
		for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) != nil {
				continue
			}
			if rec["msg"] != "voice.reply.event" {
				continue
			}
			playRef, _ := rec["play_ref"].(string)
			stage, _ := rec["stage"].(string)
			if playRef == "" {
				continue
			}
			if stage == string(DiagStageReplyPlayActionWritten) {
				written[playRef]++
			}
			if stage == string(DiagStageReplyPlayTerminal) {
				terminal[playRef]++
			}
		}
		if len(written) != 4 {
			return false
		}
		for ref := range written {
			if terminal[ref] != 1 {
				return false
			}
		}
		return true
	}, 2*time.Second, 20*time.Millisecond, "every play_action_written play_ref must have exactly one reply.play_terminal; logs:\n%s", logBuf.String())
}
