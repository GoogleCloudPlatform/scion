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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
)

type blockingReconcileContinuityStore struct {
	ContinuityStore

	reconcileCalls atomic.Int32
	conn1Entered   chan struct{}
	releaseConn1   chan struct{}
	conn1Done      chan struct{}
	releaseOnce    sync.Once
}

func (s *blockingReconcileContinuityStore) ListUnresolvedSendIntents(ctx context.Context, ownerUserID string, limit int) ([]store.VoiceSendIntent, error) {
	if s.reconcileCalls.Add(1) == 1 {
		close(s.conn1Entered)
		<-s.releaseConn1
	}
	return s.ContinuityStore.ListUnresolvedSendIntents(ctx, ownerUserID, limit)
}

func (s *blockingReconcileContinuityStore) SettleSendIntent(ctx context.Context, in store.SettleSendIntentInput) (store.VoiceSendIntent, bool, error) {
	// Wait for the superseded conn1 to finish its post-reconcile flushOutbound
	// before conn2's turn worker flushes its own outbound queue.
	s.releaseOnce.Do(func() { close(s.releaseConn1) })
	<-s.conn1Done
	return s.ContinuityStore.SettleSendIntent(ctx, in)
}

// A superseded connection that is still executing post-hello startup (or any
// other flush path) must not drain the session's outbound queue after a
// successor connection has advanced the session epoch.
func TestVoiceHandler_SupersededConnDoesNotStealSuccessorOutbound(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-superseded-drain@example.com").SetDisplayName("Superseded Drain").Save(ctx)
	require.NoError(t, err)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := upgrader.Upgrade(w, r, nil)
		if uerr != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup json.RawMessage
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			var msg json.RawMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if !strings.Contains(string(msg), "activityEnd") && !strings.Contains(string(msg), "clientContent") {
				continue
			}
			_ = conn.WriteJSON(map[string]any{
				"serverContent": map[string]any{
					"turnComplete": true,
				},
			})
			return
		}
	}))
	defer geminiSrv.Close()

	baseDeps := newFakeDeps()
	baseDeps.admit = func(*http.Request) AdmitResult {
		return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}}
	}

	contStore := &blockingReconcileContinuityStore{
		ContinuityStore: entadapter.NewVoiceContinuityStore(client),
		conn1Entered:    make(chan struct{}),
		releaseConn1:    make(chan struct{}),
		conn1Done:       make(chan struct{}),
	}

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             "ws" + strings.TrimPrefix(geminiSrv.URL, "http"),
		CredentialLookup:        gemini.StaticCredentialLookup("test-key"),
		AllowInsecureLoopbackWS: true,
		TurnTimeout:             5 * time.Second,
	}
	cfg.ContinuityStore = contStore

	wsHandler := NewHandler(baseDeps, cfg)
	var connCount atomic.Int32
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connCount.Add(1)
		wsHandler.ServeHTTP(w, r)
		if n == 1 {
			close(contStore.conn1Done)
		}
	}))
	defer func() {
		contStore.releaseOnce.Do(func() { close(contStore.releaseConn1) })
		wsSrv.Close()
	}()

	dial := func() *websocket.Conn {
		wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
		d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext, SubprotocolV1}}
		c, _, derr := d.Dial(wsURL, http.Header{"Origin": {wsSrv.URL}})
		require.NoError(t, derr)
		return c
	}
	sendMsg := func(c *websocket.Conn, msg voiceproto.Message) {
		raw, merr := voiceproto.MarshalMessage(msg)
		require.NoError(t, merr)
		require.NoError(t, c.WriteMessage(websocket.TextMessage, raw))
	}
	readMsg := func(c *websocket.Conn, timeout time.Duration) voiceproto.Message {
		_ = c.SetReadDeadline(time.Now().Add(timeout))
		for {
			mt, data, rerr := c.ReadMessage()
			require.NoError(t, rerr)
			if mt != websocket.TextMessage {
				continue
			}
			m, uerr := voiceproto.UnmarshalMessage(data)
			require.NoError(t, uerr)
			return m
		}
	}

	// 1. conn1 connects, receives session.ready, and blocks in ReconcileOwnerIntents
	// right before its second post-hello flushOutbound(rec).
	conn1 := dial()
	sendMsg(conn1, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	ready1 := readMsg(conn1, 3*time.Second).(voiceproto.SessionReadyMessage)
	<-contStore.conn1Entered
	_ = conn1.Close()

	// 2. conn2 reattaches to the same session_id while conn1 is still blocked
	// before its second flushOutbound(rec), then commits a turn.
	conn2 := dial()
	defer func() { _ = conn2.Close() }()
	sendMsg(conn2, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		SessionID:  ready1.SessionID,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	ready2 := readMsg(conn2, 3*time.Second).(voiceproto.SessionReadyMessage)
	require.Greater(t, ready2.Epoch, ready1.Epoch)

	sendMsg(conn2, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       ready2.Epoch,
		UtteranceID: "utt_superseded_drain",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	frameBytes, ferr := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version:  voiceproto.ProtocolVersion,
		Kind:     voiceproto.FrameKindInput,
		StreamID: 1,
		Epoch:    ready2.Epoch,
		Sequence: 0,
		Payload:  make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
	})
	require.NoError(t, ferr)
	require.NoError(t, conn2.WriteMessage(websocket.BinaryMessage, frameBytes))
	sendMsg(conn2, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       ready2.Epoch,
		UtteranceID: "utt_superseded_drain",
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})

	// conn2 must receive its turn's outbound message instead of timing out after
	// conn1 drains the session's outbound queue into conn1's closed socket.
	_ = readMsg(conn2, 3*time.Second)
}
