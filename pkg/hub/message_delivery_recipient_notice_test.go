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

package hub

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingTargetDispatcher fails dispatches addressed to failSlug while
// recording all other dispatches (such as DELIVERY_FAILED notices back to the
// sender) via brokerMockDispatcher.
type failingTargetDispatcher struct {
	brokerMockDispatcher
	failSlug string
	err      error
}

func (d *failingTargetDispatcher) DispatchAgentMessage(ctx context.Context, agent *store.Agent, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	if agent != nil && agent.Slug == d.failSlug {
		return d.err
	}
	return d.brokerMockDispatcher.DispatchAgentMessage(ctx, agent, message, interrupt, structuredMsg)
}

// TestSenderNotice_NamesRecipientNotSender audits every sender-facing delivery
// failure and unconfirmed notice path for agent-to-agent DMs where
// store.Message.AgentID is the sender's ID and RecipientID is the recipient's
// ID (ptone/scion#11420, design §4.6). Every emitted notice must name the
// recipient slug and must not name the sender slug.
func TestSenderNotice_NamesRecipientNotSender(t *testing.T) {
	const (
		senderSlug    = "sender-coord"
		recipientSlug = "target-worker"
		missingSlug   = "missing-worker"
	)

	type noticeCase struct {
		name              string
		recipientPhase    string
		wantStatus        string
		wantRecipientSlug string
		trigger           func(t *testing.T, ctx context.Context, srv *Server, s store.Store, proxy *MessageBrokerProxy, dispatcher *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, logBuf *bytes.Buffer)
		extraAssert       func(t *testing.T, sender, recipient *store.Agent, logBuf *bytes.Buffer)
	}

	createAgentDM := func(t *testing.T, ctx context.Context, s store.Store, projectID string, sender, recipient *store.Agent, dispatchState string) *store.Message {
		t.Helper()
		msg := &store.Message{
			ID:            api.NewUUID(),
			ProjectID:     projectID,
			Sender:        "agent:" + sender.Slug,
			SenderID:      sender.ID,
			Recipient:     "agent:" + recipient.Slug,
			RecipientID:   recipient.ID,
			Msg:           "please check status",
			Type:          messages.TypeInstruction,
			AgentID:       sender.ID, // matches agent_dm_operation.go:722
			CreatedAt:     time.Now(),
			DispatchState: dispatchState,
		}
		require.NoError(t, s.CreateMessage(ctx, msg))
		return msg
	}

	holdReadyDM := func(t *testing.T, ctx context.Context, s store.Store, msgID, recipientID string, holdTTL time.Duration) {
		t.Helper()
		held, err := s.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:       msgID,
			AgentID:         recipientID,
			HoldTTL:         holdTTL,
			MaxHeld:         100,
			HoldKind:        store.MessageHoldKindReady,
			DeliveryOutcome: `{"outcome":"not_ready","stage":"ready"}`,
		})
		require.NoError(t, err)
		require.True(t, held, "expected DM row to enter ready hold")
	}

	waitPastDeadline := func(deadline time.Time) {
		if d := time.Until(deadline); d > 0 {
			time.Sleep(d + 15*time.Millisecond)
		}
	}

	cases := []noticeCase{
		{
			name:              "sweepHeldMessages_expiry",
			recipientPhase:    "running",
			wantStatus:        "DELIVERY_FAILED",
			wantRecipientSlug: recipientSlug,
			trigger: func(t *testing.T, ctx context.Context, srv *Server, s store.Store, _ *MessageBrokerProxy, _ *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, _ *bytes.Buffer) {
				msg := createAgentDM(t, ctx, s, projectID, sender, recipient, store.MessageDispatchDispatched)
				holdTTL := 20 * time.Millisecond
				deadline := time.Now().Add(holdTTL)
				holdReadyDM(t, ctx, s, msg.ID, recipient.ID, holdTTL)
				waitPastDeadline(deadline)
				srv.sweepHeldMessages(ctx)
			},
		},
		{
			name:              "expireHeldMessagesForAgent",
			recipientPhase:    "running",
			wantStatus:        "DELIVERY_FAILED",
			wantRecipientSlug: recipientSlug,
			trigger: func(t *testing.T, ctx context.Context, srv *Server, s store.Store, _ *MessageBrokerProxy, _ *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, _ *bytes.Buffer) {
				msg := createAgentDM(t, ctx, s, projectID, sender, recipient, store.MessageDispatchDispatched)
				holdReadyDM(t, ctx, s, msg.ID, recipient.ID, 5*time.Minute)
				srv.expireHeldMessagesForAgent(ctx, recipient.ID, holdFailReasonAgentStopped)
			},
		},
		{
			name:              "expirePastDeadlineHeldMessagesForAgent",
			recipientPhase:    "running",
			wantStatus:        "DELIVERY_FAILED",
			wantRecipientSlug: recipientSlug,
			trigger: func(t *testing.T, ctx context.Context, srv *Server, s store.Store, _ *MessageBrokerProxy, _ *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, _ *bytes.Buffer) {
				msg := createAgentDM(t, ctx, s, projectID, sender, recipient, store.MessageDispatchDispatched)
				holdTTL := 20 * time.Millisecond
				deadline := time.Now().Add(holdTTL)
				holdReadyDM(t, ctx, s, msg.ID, recipient.ID, holdTTL)
				waitPastDeadline(deadline)
				srv.expirePastDeadlineHeldMessagesForAgent(ctx, recipient.ID)
			},
		},
		{
			name:              "applyBrokerMessageFailureOutcome_fail_through",
			recipientPhase:    "running",
			wantStatus:        "DELIVERY_FAILED",
			wantRecipientSlug: recipientSlug,
			trigger: func(t *testing.T, ctx context.Context, srv *Server, s store.Store, _ *MessageBrokerProxy, _ *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, _ *bytes.Buffer) {
				msg := createAgentDM(t, ctx, s, projectID, sender, recipient, store.MessageDispatchDispatched)
				outcome := srv.applyBrokerMessageFailureOutcome(ctx, recipient.RuntimeBrokerID, messageDeliveryFailure{
					MessageID: msg.ID,
					Reason:    "broker delivery failed",
				})
				require.Equal(t, brokerFailureMarked, outcome)
			},
		},
		{
			name:              "failClaimedHeldMessage",
			recipientPhase:    "running",
			wantStatus:        "DELIVERY_FAILED",
			wantRecipientSlug: recipientSlug,
			trigger: func(t *testing.T, ctx context.Context, srv *Server, s store.Store, _ *MessageBrokerProxy, _ *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, _ *bytes.Buffer) {
				msg := createAgentDM(t, ctx, s, projectID, sender, recipient, store.MessageDispatchDispatched)
				srv.failClaimedHeldMessage(ctx, recipient, msg, holdFailReasonBrokerDeliveryFailed)
			},
			extraAssert: func(t *testing.T, sender, recipient *store.Agent, logBuf *bytes.Buffer) {
				logged := logBuf.String()
				assert.Contains(t, logged, "recipient_id="+recipient.ID,
					"failClaimedHeldMessage log must record recipient_id")
				assert.NotContains(t, logged, "agent_id="+sender.ID,
					"failClaimedHeldMessage log must not attribute sender as target agent_id")
				assert.NotContains(t, logged, "recipient_id="+sender.ID,
					"failClaimedHeldMessage log must not log sender as recipient_id")
			},
		},
		{
			name:              "notifyExpiredPendingMessages",
			recipientPhase:    "running",
			wantStatus:        "DELIVERY_UNCONFIRMED",
			wantRecipientSlug: recipientSlug,
			trigger: func(t *testing.T, ctx context.Context, srv *Server, s store.Store, _ *MessageBrokerProxy, _ *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, _ *bytes.Buffer) {
				msg := createAgentDM(t, ctx, s, projectID, sender, recipient, store.MessageDispatchFailed)
				srv.notifyExpiredPendingMessages(ctx, []store.ExpiredPendingMessage{{
					ID:        msg.ID,
					Recipient: msg.Recipient,
					CreatedAt: msg.CreatedAt,
				}})
			},
		},
		{
			name:              "publishDeliveryFailed_non_running_recipient",
			recipientPhase:    "stopped",
			wantStatus:        "DELIVERY_FAILED",
			wantRecipientSlug: recipientSlug,
			trigger: func(t *testing.T, ctx context.Context, _ *Server, _ store.Store, proxy *MessageBrokerProxy, _ *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, _ *bytes.Buffer) {
				sm := messages.NewInstruction("agent:"+sender.Slug, "agent:"+recipient.Slug, "hello")
				sm.SenderID = sender.ID
				sm.RecipientID = recipient.ID
				proxy.deliverToAgent(ctx, projectID, recipient.Slug, sm)
			},
		},
		{
			name:              "publishDeliveryFailed_missing_recipient",
			recipientPhase:    "running",
			wantStatus:        "DELIVERY_FAILED",
			wantRecipientSlug: missingSlug,
			trigger: func(t *testing.T, ctx context.Context, _ *Server, _ store.Store, proxy *MessageBrokerProxy, _ *failingTargetDispatcher, projectID string, sender, _ *store.Agent, _ *bytes.Buffer) {
				sm := messages.NewInstruction("agent:"+sender.Slug, "agent:"+missingSlug, "hello")
				sm.SenderID = sender.ID
				proxy.deliverToAgent(ctx, projectID, missingSlug, sm)
			},
		},
		{
			name:              "publishDeliveryFailed_dispatch_error",
			recipientPhase:    "running",
			wantStatus:        "DELIVERY_FAILED",
			wantRecipientSlug: recipientSlug,
			trigger: func(t *testing.T, ctx context.Context, _ *Server, _ store.Store, proxy *MessageBrokerProxy, dispatcher *failingTargetDispatcher, projectID string, sender, recipient *store.Agent, _ *bytes.Buffer) {
				dispatcher.failSlug = recipient.Slug
				dispatcher.err = errors.New("permanent broker dispatch error")
				sm := messages.NewInstruction("agent:"+sender.Slug, "agent:"+recipient.Slug, "hello")
				sm.SenderID = sender.ID
				sm.RecipientID = recipient.ID
				proxy.deliverToAgent(ctx, projectID, recipient.Slug, sm)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			srv, s := testServer(t)
			projectID := setupBrokerTestProject(t, s)
			sender := setupBrokerTestAgent(t, s, projectID, senderSlug, "running")
			recipient := setupBrokerTestAgent(t, s, projectID, recipientSlug, tc.recipientPhase)

			var logBuf bytes.Buffer
			srv.messageLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			events := NewChannelEventPublisher()
			defer events.Close()
			b := eventbus.NewInProcessEventBus(slog.Default())
			defer func() { _ = b.Close() }()
			dispatcher := &failingTargetDispatcher{}
			proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
			srv.SetMessageBrokerProxy(proxy)

			tc.trigger(t, ctx, srv, s, proxy, dispatcher, projectID, sender, recipient, &logBuf)

			var notices []brokerDispatchedMsg
			for _, d := range dispatcher.getMessages() {
				if d.agentSlug == sender.Slug {
					notices = append(notices, d)
				}
			}
			require.Len(t, notices, 1, "sender must receive exactly one delivery notice")
			notice := notices[0]
			require.NotNil(t, notice.structured)
			assert.Equal(t, tc.wantStatus, notice.structured.Status)
			assert.Contains(t, notice.msg, tc.wantRecipientSlug,
				"notice text must name the recipient slug")
			assert.NotContains(t, notice.msg, sender.Slug,
				"notice text must not name the sender slug")

			if tc.extraAssert != nil {
				tc.extraAssert(t, sender, recipient, &logBuf)
			}
		})
	}
}

// TestNotifyExpiredHeldMessages_LegacyAgentIDFallback verifies that legacy
// pre-recipient_id rows (RecipientID == "", AgentID != "") still resolve the
// target agent via AgentID when emitting the sender failure notice.
func TestNotifyExpiredHeldMessages_LegacyAgentIDFallback(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	projectID := setupBrokerTestProject(t, s)
	sender := setupBrokerTestAgent(t, s, projectID, "sender-coord", "running")
	recipient := setupBrokerTestAgent(t, s, projectID, "legacy-worker", "running")

	events := NewChannelEventPublisher()
	defer events.Close()
	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()
	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	srv.SetMessageBrokerProxy(proxy)

	legacyRow := store.Message{
		ID:            api.NewUUID(),
		ProjectID:     projectID,
		Sender:        "agent:" + sender.Slug,
		SenderID:      sender.ID,
		Recipient:     "agent:" + recipient.Slug,
		RecipientID:   "",           // legacy pre-recipient_id row
		AgentID:       recipient.ID, // recipient stored in AgentID
		Msg:           "legacy held message",
		Type:          messages.TypeInstruction,
		DispatchState: store.MessageDispatchFailed,
	}

	srv.notifyExpiredHeldMessages(ctx, []store.Message{legacyRow}, holdFailReasonSessionTimeout)

	var notices []brokerDispatchedMsg
	for _, d := range dispatcher.getMessages() {
		if d.agentSlug == sender.Slug {
			notices = append(notices, d)
		}
	}
	require.Len(t, notices, 1, "sender must receive one DELIVERY_FAILED notice")
	assert.Equal(t, "DELIVERY_FAILED", notices[0].structured.Status)
	assert.Contains(t, notices[0].msg, recipient.Slug)
	assert.NotContains(t, notices[0].msg, sender.Slug)
}

// TestDecisionRouteContextForHeldRow_PrefersRecipientIDOverAgentID verifies
// that decisionRouteContextForHeldRow checks RecipientID (not AgentID) when
// detecting whether a held decision response was redirected to a supervisor.
func TestDecisionRouteContextForHeldRow_PrefersRecipientIDOverAgentID(t *testing.T) {
	ctx := context.Background()
	srv, _ := testServer(t)

	decision := &store.Decision{
		AskerAgentID:   "asker-agent-id",
		AskerAgentName: "asker-worker",
		ChatKey:        "dm:agent:asker-agent-id:user:u1",
	}

	// Row where AgentID holds the sender/asker while RecipientID holds the supervisor.
	redirectedRow := &store.Message{
		ID:          api.NewUUID(),
		SenderID:    "asker-agent-id",
		AgentID:     "asker-agent-id",
		RecipientID: "supervisor-agent-id",
	}
	got := srv.decisionRouteContextForHeldRow(ctx, redirectedRow, decision)
	require.NotNil(t, got, "redirected row must produce route context even when AgentID == AskerAgentID")
	assert.Equal(t, "asker-agent-id", got.OriginalAskerID)
	assert.Equal(t, "asker-worker", got.OriginalAskerName)
	assert.True(t, got.IsDM)

	// Row addressed to the original asker must not produce redirect context even if AgentID differs.
	directRow := &store.Message{
		ID:          api.NewUUID(),
		SenderID:    "other-agent-id",
		AgentID:     "other-agent-id",
		RecipientID: "asker-agent-id",
	}
	assert.Nil(t, srv.decisionRouteContextForHeldRow(ctx, directRow, decision))
}
