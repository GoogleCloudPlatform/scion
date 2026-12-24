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
	"errors"
	"net"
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
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

type ackFailDeps struct {
	*integratedHubDeps
	ackErr error
}

func (d *ackFailDeps) AckPendingReply(ctx context.Context, snap AuthSnapshot, replyID, action, detail string) error {
	if d.ackErr != nil {
		return d.ackErr
	}
	return d.integratedHubDeps.AckPendingReply(ctx, snap, replyID, action, detail)
}

func TestVoiceWS_FlushReplyAcksErrorSurfacesAndCrossTabStateFanOut(t *testing.T) {
	runReplyStateWS(t, true)
}

// A client that does not negotiate reply_state_v1 must never receive
// reply.state_changed, session.error(ack_failed) or reply.card revision fields.
func TestVoiceWS_ReplyStateV1NotNegotiatedSuppressesWireAdditions(t *testing.T) {
	runReplyStateWS(t, false)
}

func runReplyStateWS(t *testing.T, negotiated bool) {
	ctx := context.Background()
	base := newIntegratedHubDeps(t)
	deps := &ackFailDeps{integratedHubDeps: base, ackErr: errors.New("simulated store failure")}

	userID := uuid.NewString()
	base.setStanding(userID, StandingAllowed)
	require.NoError(t, base.st.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))
	proj := &store.Project{ID: uuid.NewString(), Name: "Alpha", Slug: "alpha"}
	require.NoError(t, base.st.CreateProject(ctx, proj))
	ag := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "agent-a",
		Name:        "agent-a",
		ProjectID:   proj.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, base.st.CreateAgent(ctx, ag))
	base.setAllowed(userID, ag.ID, true)

	del, err := base.st.GetOrCreatePersonalDelegate(ctx, userID)
	require.NoError(t, err)
	convID := uuid.NewString()
	msg := &store.Message{
		ID:             uuid.NewString(),
		ConversationID: convID,
		ProjectID:      proj.ID,
		Sender:         "agent:" + ag.Slug,
		SenderID:       ag.ID,
		Recipient:      hubdelegate.PrincipalKind + ":" + del.ID,
		RecipientID:    del.ID,
		Msg:            "Hello from agent-a.",
		Type:           "instruction",
		CreatedAt:      time.Now().UTC(),
	}
	_, err = base.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
		DelegateID:     del.ID,
		ConversationID: convID,
		Message:        msg,
		SenderAgent:    ag,
	})
	require.NoError(t, err)

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	h := NewHandler(deps, cfg)
	srv := httptest.NewServer(h)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Feed, SubprotocolV1}}
	hdr := http.Header{"Authorization": []string{"Bearer " + userID}}
	conn, _, err := dialer.Dial(wsURL, hdr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	// Handshake.
	var helloCaps []string
	if negotiated {
		helloCaps = []string{voiceproto.CapabilityReplyStateV1}
	}
	helloBytes, err := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
		V:                     voiceproto.ProtocolVersion,
		Type:                  voiceproto.TypeSessionHello,
		ClientKind:            voiceproto.ClientKindWeb,
		Audio:                 voiceproto.DefaultAudioFormat(),
		RequestedCreditWindow: 8,
		Capabilities:          helloCaps,
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, helloBytes))

	// Wait for reply.card for msg.ID.
	var epoch uint64
	deadline := time.Now().Add(5 * time.Second)
	sawCard := false
	for time.Now().Before(deadline) && !sawCard {
		_ = conn.SetReadDeadline(deadline)
		mt, data, rErr := conn.ReadMessage()
		require.NoError(t, rErr)
		if mt != websocket.TextMessage {
			continue
		}
		m, uErr := voiceproto.UnmarshalMessage(data)
		require.NoError(t, uErr)
		switch typed := m.(type) {
		case voiceproto.SessionReadyMessage:
			epoch = typed.Epoch
			assert.Equal(t, negotiated, typed.HasCapability(voiceproto.CapabilityReplyStateV1))
		case voiceproto.ReplyCardMessage:
			if typed.MessageID == msg.ID {
				sawCard = true
				if !negotiated {
					assert.Zero(t, typed.Revision)
					assert.Zero(t, typed.CreatedRevision)
				}
			}
		}
	}
	require.True(t, sawCard, "expected initial reply.card")
	require.GreaterOrEqual(t, epoch, uint64(1))

	// 1. Send card.action(dismissed) while AckPendingReply fails -> expect session.error(ack_failed).
	dismissBytes, err := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeCardAction,
		Epoch:     epoch,
		MessageID: msg.ID,
		Action:    voiceproto.CardActionDismissed,
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, dismissBytes))

	sawAckFailed := false
	deadline = time.Now().Add(5 * time.Second)
	if !negotiated {
		deadline = time.Now().Add(1 * time.Second)
	}
	for time.Now().Before(deadline) && !sawAckFailed {
		_ = conn.SetReadDeadline(deadline)
		mt, data, rErr := conn.ReadMessage()
		if !negotiated && isTimeout(rErr) {
			break
		}
		require.NoError(t, rErr)
		if mt != websocket.TextMessage {
			continue
		}
		m, uErr := voiceproto.UnmarshalMessage(data)
		require.NoError(t, uErr)
		if se, ok := m.(voiceproto.SessionErrorMessage); ok && se.Code == voiceproto.ErrCodeAckFailed {
			assert.Equal(t, msg.ID, se.MessageID)
			assert.True(t, se.Recoverable)
			sawAckFailed = true
		}
	}
	if !negotiated {
		require.False(t, sawAckFailed, "ack_failed must not be sent without reply_state_v1")
	} else {
		require.True(t, sawAckFailed, "expected recoverable session.error(ack_failed) when AckPendingReply fails")
	}

	// 2. Publish external ReplyStateChangedEvent -> expect reply.state_changed over WS.
	base.publishStateChanged(userID, hubdelegate.ReplyStateChangedEvent{
		DelegateID:          del.ID,
		Revision:            99,
		Kind:                hubdelegate.ReplyStateChangeBulkDismissed,
		DismissedMessageIDs: []string{msg.ID},
	})

	sawStateChanged := false
	deadline = time.Now().Add(5 * time.Second)
	if !negotiated {
		deadline = time.Now().Add(1 * time.Second)
	}
	for time.Now().Before(deadline) && !sawStateChanged {
		_ = conn.SetReadDeadline(deadline)
		mt, data, rErr := conn.ReadMessage()
		if !negotiated && isTimeout(rErr) {
			break
		}
		require.NoError(t, rErr)
		if mt != websocket.TextMessage {
			continue
		}
		m, uErr := voiceproto.UnmarshalMessage(data)
		require.NoError(t, uErr)
		if sc, ok := m.(voiceproto.ReplyStateChangedMessage); ok {
			assert.Equal(t, int64(99), sc.Revision)
			assert.Equal(t, voiceproto.ReplyStateChangedBulkDismissed, sc.Kind)
			assert.Equal(t, []string{msg.ID}, sc.DismissedMessageIDs)
			sawStateChanged = true
		}
	}
	if !negotiated {
		require.False(t, sawStateChanged, "reply.state_changed must not be sent without reply_state_v1")
	} else {
		require.True(t, sawStateChanged, "expected reply.state_changed frame pushed to connected WS session")
	}

	// 3. Revoked standing before replyStateCh closes the WS instead of applying state change.
	base.setStanding(userID, StandingForbidden)
	base.publishStateChanged(userID, hubdelegate.ReplyStateChangedEvent{
		DelegateID:              del.ID,
		Revision:                100,
		Kind:                    hubdelegate.ReplyStateChangePlayedCleared,
		ClearedPlayedMessageIDs: []string{msg.ID},
	})
	deadline = time.Now().Add(3 * time.Second)
	closedOnRevoke := false
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, rErr := conn.ReadMessage()
		if rErr != nil {
			closedOnRevoke = true
			break
		}
		if mt == websocket.TextMessage {
			if m, uErr := voiceproto.UnmarshalMessage(data); uErr == nil {
				if _, isState := m.(voiceproto.ReplyStateChangedMessage); isState {
					t.Fatalf("revoked session must not receive reply.state_changed")
				}
			}
		}
	}
	assert.True(t, closedOnRevoke, "expected WS close after standing revoked on replyStateCh")
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func TestVoiceWS_FlushReplyAcksIgnoresBenignNotFound(t *testing.T) {
	ctx := context.Background()
	base := newIntegratedHubDeps(t)
	deps := &ackFailDeps{integratedHubDeps: base, ackErr: store.ErrNotFound}

	userID := uuid.NewString()
	base.setStanding(userID, StandingAllowed)
	require.NoError(t, base.st.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "bob@example.com",
		DisplayName: "Bob",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))
	proj := &store.Project{ID: uuid.NewString(), Name: "Beta", Slug: "beta"}
	require.NoError(t, base.st.CreateProject(ctx, proj))
	ag := &store.Agent{
		ID:          uuid.NewString(),
		Slug:        "agent-b",
		Name:        "agent-b",
		ProjectID:   proj.ID,
		MessageMode: store.MessageModeDirect,
	}
	require.NoError(t, base.st.CreateAgent(ctx, ag))
	base.setAllowed(userID, ag.ID, true)

	del, err := base.st.GetOrCreatePersonalDelegate(ctx, userID)
	require.NoError(t, err)
	convID := uuid.NewString()
	msg := &store.Message{
		ID:             uuid.NewString(),
		ConversationID: convID,
		ProjectID:      proj.ID,
		Sender:         "agent:" + ag.Slug,
		SenderID:       ag.ID,
		Recipient:      hubdelegate.PrincipalKind + ":" + del.ID,
		RecipientID:    del.ID,
		Msg:            "Hello from agent-b.",
		Type:           "instruction",
		CreatedAt:      time.Now().UTC(),
	}
	_, err = base.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
		DelegateID:     del.ID,
		ConversationID: convID,
		Message:        msg,
		SenderAgent:    ag,
	})
	require.NoError(t, err)

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeSimulator
	h := NewHandler(deps, cfg)
	srv := httptest.NewServer(h)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Feed, SubprotocolV1}}
	hdr := http.Header{"Authorization": []string{"Bearer " + userID}}
	conn, _, err := dialer.Dial(wsURL, hdr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	helloBytes, err := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
		V:                     voiceproto.ProtocolVersion,
		Type:                  voiceproto.TypeSessionHello,
		ClientKind:            voiceproto.ClientKindWeb,
		Audio:                 voiceproto.DefaultAudioFormat(),
		RequestedCreditWindow: 8,
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, helloBytes))

	var epoch uint64
	deadline := time.Now().Add(5 * time.Second)
	sawCard := false
	for time.Now().Before(deadline) && !sawCard {
		_ = conn.SetReadDeadline(deadline)
		mt, data, rErr := conn.ReadMessage()
		require.NoError(t, rErr)
		if mt != websocket.TextMessage {
			continue
		}
		m, uErr := voiceproto.UnmarshalMessage(data)
		require.NoError(t, uErr)
		switch typed := m.(type) {
		case voiceproto.SessionReadyMessage:
			epoch = typed.Epoch
		case voiceproto.ReplyCardMessage:
			if typed.MessageID == msg.ID {
				sawCard = true
			}
		}
	}
	require.True(t, sawCard)

	dismissBytes, err := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
		V:         voiceproto.ProtocolVersion,
		Type:      voiceproto.TypeCardAction,
		Epoch:     epoch,
		MessageID: msg.ID,
		Action:    voiceproto.CardActionDismissed,
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, dismissBytes))

	// Send session.silence afterward and verify no ack_failed error was emitted.
	silenceBytes, err := voiceproto.MarshalMessage(voiceproto.SessionSilenceMessage{
		V:     voiceproto.ProtocolVersion,
		Type:  voiceproto.TypeSessionSilence,
		Epoch: epoch,
		Scope: voiceproto.SilenceScopeAudioOnly,
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, silenceBytes))

	shortDeadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(shortDeadline) {
		_ = conn.SetReadDeadline(shortDeadline)
		mt, data, rErr := conn.ReadMessage()
		if rErr != nil {
			break
		}
		if mt != websocket.TextMessage {
			continue
		}
		if m, uErr := voiceproto.UnmarshalMessage(data); uErr == nil {
			if se, ok := m.(voiceproto.SessionErrorMessage); ok && se.Code == voiceproto.ErrCodeAckFailed {
				t.Fatalf("benign ErrNotFound must not emit session.error(ack_failed)")
			}
		}
	}
}
