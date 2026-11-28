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
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestMessageDispatchArgs_RoundTripMaximal verifies that MessageDispatchArgs
// round-trips a maximal message (16,000-char body, full StructuredMessage
// fields, DeliveryText, StoredMessageID, and AttachmentPlan) through JSON
// without truncation or field loss (ptone/scion#9944).
func TestMessageDispatchArgs_RoundTripMaximal(t *testing.T) {
	body := strings.Repeat("a", 16000)
	deliveryText := "---BEGIN SCION MESSAGE---\n" + body + "\n---END SCION MESSAGE---"
	msgID := uuid.NewString()
	convID := uuid.NewString()
	artID := uuid.NewString()

	origSM := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      "2026-11-28T20:00:00Z",
		Sender:         "agent:sender-a",
		SenderID:       uuid.NewString(),
		Recipient:      "agent:target-b",
		RecipientID:    uuid.NewString(),
		Recipients:     "agent:target-b",
		Msg:            body,
		Type:           messages.TypeInstruction,
		Plain:          true,
		Urgent:         true,
		Broadcasted:    false,
		Channel:        "native",
		ThreadID:       "thread-1",
		ConversationID: convID,
		Conversation: &messages.Conversation{
			Surface:     "native",
			ExternalRef: "ext-ref",
			DisplayName: "Test Conv",
			Kind:        "direct",
		},
		Metadata:        map[string]string{"custom_key": "custom_val"},
		DeliveryText:    deliveryText,
		StoredMessageID: msgID,
		AttachmentPlan: []messages.AttachmentPlanEntry{
			{
				Delivery: messages.AttachmentDelivery{
					ArtifactID: artID,
					MessageID:  msgID,
					Name:       "report.txt",
					MimeType:   "text/plain",
					Size:       4096,
					SHA256:     strings.Repeat("f", 64),
				},
				InboxPath: "~/.scion/inbox/" + msgID + "/report.txt",
				Name:      "report.txt",
				State:     messages.AttachmentDeliverable,
			},
			{
				Delivery: messages.AttachmentDelivery{
					ArtifactID: uuid.NewString(),
					MessageID:  msgID,
					Name:       "other.bin",
					MimeType:   "application/octet-stream",
					Size:       1024,
					SHA256:     strings.Repeat("0", 64),
				},
				Name:  "other.bin",
				State: messages.AttachmentUndeliverableRuntime,
			},
		},
	}

	args := &MessageDispatchArgs{
		MessageID:       msgID,
		Message:         body,
		Interrupt:       true,
		StructuredMsg:   origSM,
		StoredMessageID: origSM.StoredMessageID,
		AttachmentPlan:  origSM.AttachmentPlan,
	}

	raw, err := MarshalDispatchArgs(args)
	require.NoError(t, err)
	assert.Greater(t, len(raw), 32000, "serialized args should include full 16k body and delivery_text")

	got, err := UnmarshalMessageArgs(raw)
	require.NoError(t, err)
	assert.Equal(t, msgID, got.MessageID)
	assert.Len(t, got.Message, 16000)
	assert.Equal(t, body, got.Message)
	assert.True(t, got.Interrupt)

	sm := got.RehydratedStructuredMessage()
	require.NotNil(t, sm)
	assert.Equal(t, origSM.Version, sm.Version)
	assert.Equal(t, origSM.Timestamp, sm.Timestamp)
	assert.Equal(t, origSM.Sender, sm.Sender)
	assert.Equal(t, origSM.SenderID, sm.SenderID)
	assert.Equal(t, origSM.Recipient, sm.Recipient)
	assert.Equal(t, origSM.RecipientID, sm.RecipientID)
	assert.Equal(t, body, sm.Msg)
	assert.Equal(t, origSM.Type, sm.Type)
	assert.Equal(t, origSM.Plain, sm.Plain)
	assert.Equal(t, origSM.Urgent, sm.Urgent)
	assert.Equal(t, origSM.ConversationID, sm.ConversationID)
	assert.Equal(t, origSM.Conversation, sm.Conversation)
	assert.Equal(t, origSM.Metadata, sm.Metadata)
	assert.Equal(t, deliveryText, sm.DeliveryText)
	assert.Equal(t, msgID, sm.StoredMessageID, "json:\"-\" StoredMessageID must be rehydrated")
	assert.Equal(t, origSM.AttachmentPlan, sm.AttachmentPlan, "json:\"-\" AttachmentPlan must be rehydrated")
}

// TestCommandBusNotifyPayload_SmallConstantSize verifies that the NOTIFY
// payload on scion_broker_cmd carries only the tiny {broker_id, kind} wakeup
// signal and never message args (far below Postgres's 8000-byte NOTIFY cap).
func TestCommandBusNotifyPayload_SmallConstantSize(t *testing.T) {
	sig := cmdSignal{BrokerID: uuid.NewString(), Kind: "dispatch"}
	payload, err := json.Marshal(sig)
	require.NoError(t, err)
	assert.Less(t, len(payload), 128, "scion_broker_cmd NOTIFY payload must stay tiny (<128 bytes)")
	assert.Contains(t, string(payload), sig.BrokerID)
}

// TestHybridBrokerClient_MessageAgent_ForwardVsUndeliverable verifies that
// routeForward returns errMessageForward (which still satisfies
// errors.Is(err, ErrMessageDeferred)) while routeUndeliverable returns bare
// ErrMessageDeferred (NOT errMessageForward), keeping routeUndeliverable on
// the existing retry/timeout path.
func TestHybridBrokerClient_MessageAgent_ForwardVsUndeliverable(t *testing.T) {
	mgr := NewControlChannelManager(ControlChannelConfig{}, slog.Default())
	c := NewHybridBrokerClient(mgr, &mockRuntimeBrokerClient{}, nil, false)
	remoteBroker := uuid.NewString()

	c.SetAffinityLookup(func(context.Context, string) (string, bool) { return "hub-owner", true })
	fwdErr := c.MessageAgent(context.Background(), remoteBroker, "", "a1", "p1", "hi", false, nil)
	assert.ErrorIs(t, fwdErr, ErrMessageDeferred)
	assert.ErrorIs(t, fwdErr, errMessageForward)

	c.SetAffinityLookup(func(context.Context, string) (string, bool) { return "", false })
	undelivErr := c.MessageAgent(context.Background(), remoteBroker, "", "a1", "p1", "hi", false, nil)
	assert.ErrorIs(t, undelivErr, ErrMessageDeferred)
	assert.NotErrorIs(t, undelivErr, errMessageForward)
}

type forwardTriggerClient struct {
	mockRuntimeBrokerClient
	returnErr error
	calls     atomic.Int32
}

func (c *forwardTriggerClient) MessageAgent(context.Context, string, string, string, string, string, bool, *messages.StructuredMessage) error {
	c.calls.Add(1)
	return c.returnErr
}

// TestDeferredMessage_TimeoutDoesNotRetryOrDuplicate verifies that when a
// cross-node message dispatch times out while the owning hub has not yet
// completed, deferredMessage returns ErrBrokerTimeout (never
// ErrMessageDeferred), so dispatchWithBrokerRetry does NOT retry and inserts
// only a single broker_dispatch row. It also verifies that execDispatchMessage
// skips expired rows and rows already delivered/failed.
func TestDeferredMessage_TimeoutDoesNotRetryOrDuplicate(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	proj := &store.Project{ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8], OwnerID: uuid.NewString()}
	require.NoError(t, cs.CreateProject(ctx, proj))
	brokerID := uuid.NewString()
	require.NoError(t, cs.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "b", Slug: "b-" + uuid.NewString()[:8], Status: store.BrokerStatusOnline,
	}))
	ag := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "a-" + uuid.NewString()[:8],
		Name:            "a",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, cs.CreateAgent(ctx, ag))

	msgID := uuid.NewString()
	require.NoError(t, cs.CreateMessage(ctx, &store.Message{
		ID:            msgID,
		ProjectID:     proj.ID,
		Sender:        "user:u1",
		SenderID:      proj.OwnerID,
		Recipient:     "agent:" + ag.Slug,
		RecipientID:   ag.ID,
		Msg:           "hello timeout",
		Type:          messages.TypeInstruction,
		AgentID:       ag.ID,
		DispatchState: store.MessageDispatchDispatched,
	}))

	events := NewChannelEventPublisher()
	defer events.Close()

	fc := &forwardTriggerClient{returnErr: errMessageForward}
	disp := NewHTTPAgentDispatcherWithClient(cs, fc, false, slog.Default())
	disp.SetCrossNodeDeps(events, NoopCommandBus{})

	shortCtx, cancel := context.WithTimeout(withDispatchMessageID(ctx, msgID), 120*time.Millisecond)
	defer cancel()

	err := dispatchWithBrokerRetry(shortCtx, noopMarker(ag), nil, disp, ag, "hello timeout", false, &messages.StructuredMessage{
		Version:         messages.Version,
		Timestamp:       time.Now().UTC().Format(time.RFC3339),
		Sender:          "user:u1",
		Recipient:       "agent:" + ag.Slug,
		Msg:             "hello timeout",
		Type:            messages.TypeInstruction,
		StoredMessageID: msgID,
	})
	require.ErrorIs(t, err, ErrBrokerTimeout, "timeout must surface as ErrBrokerTimeout")
	assert.Equal(t, int32(1), fc.calls.Load(), "dispatchWithBrokerRetry must NOT retry after deferredMessage timeout")

	pending, err := cs.ListPendingDispatch(ctx, brokerID)
	require.NoError(t, err)
	require.Len(t, pending, 1, "exactly one broker_dispatch row must be inserted")
	assert.Equal(t, brokerDispatchOpMessage, pending[0].Op)
	require.NotNil(t, pending[0].DeadlineAt)

	// Now simulate the owning hub running reconcileBroker AFTER the caller's
	// deadline has passed: it must skip dispatching to the broker.
	var brokerCalls atomic.Int32
	ownerDisp := &reconcileTestDispatcher{
		onMessage: func(*store.Agent, string) error {
			brokerCalls.Add(1)
			return nil
		},
	}
	ownerSrv := &Server{
		store:             cs,
		instanceID:        "hub-owner",
		agentLifecycleLog: slog.Default(),
		events:            events,
	}
	ownerSrv.SetDispatcher(ownerDisp)
	ownerSrv.execDispatch = ownerSrv.executeDispatch

	ownerSrv.reconcileBroker(ctx, brokerID)
	assert.Equal(t, int32(0), brokerCalls.Load(), "expired broker_dispatch message row must not be dispatched late")

	// Also verify idempotency when a non-expired dispatch row targets a message
	// already in delivered or failed state.
	for _, tc := range []struct {
		name      string
		state     string
		wantState string
	}{
		{"already_delivered", store.MessageDispatchDelivered, store.DispatchStateDone},
		{"already_failed", store.MessageDispatchFailed, store.DispatchStateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mid := uuid.NewString()
			require.NoError(t, cs.CreateMessage(ctx, &store.Message{
				ID:            mid,
				ProjectID:     proj.ID,
				Sender:        "user:u1",
				SenderID:      proj.OwnerID,
				Recipient:     "agent:" + ag.Slug,
				RecipientID:   ag.ID,
				Msg:           "idempotent check",
				Type:          messages.TypeInstruction,
				AgentID:       ag.ID,
				DispatchState: tc.state,
			}))
			argsJSON, err := MarshalDispatchArgs(&MessageDispatchArgs{
				MessageID: mid,
				Message:   "idempotent check",
			})
			require.NoError(t, err)
			dl := time.Now().Add(30 * time.Second)
			dID := uuid.NewString()
			require.NoError(t, cs.InsertBrokerDispatch(ctx, &store.BrokerDispatch{
				ID:         dID,
				BrokerID:   brokerID,
				AgentID:    ag.ID,
				AgentSlug:  ag.Slug,
				ProjectID:  proj.ID,
				Op:         brokerDispatchOpMessage,
				Args:       argsJSON,
				DeadlineAt: &dl,
			}))
			ownerSrv.reconcileBroker(ctx, brokerID)
			assert.Equal(t, int32(0), brokerCalls.Load(), "must not dispatch a %s message row", tc.state)
			row, err := cs.GetBrokerDispatch(ctx, dID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantState, row.State)
		})
	}
}
