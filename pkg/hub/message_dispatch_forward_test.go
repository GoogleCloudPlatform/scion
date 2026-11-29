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
	"errors"
	"log/slog"
	"strings"
	"sync"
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
			assert.Empty(t, row.Args, "message broker_dispatch.args must be scrubbed on terminal state %s", tc.wantState)
		})
	}
}

// TestDeferredMessage_RollingTimeoutDoesNotRetryOrDuplicate verifies that when
// waitForDispatchDone expires on the rolling timeout (ErrDispatchFailed) while
// the caller's context is still live, deferredMessage returns ErrBrokerTimeout
// (never ErrMessageDeferred), so dispatchWithBrokerRetry does NOT retry and
// inserts only a single broker_dispatch row.
func TestDeferredMessage_RollingTimeoutDoesNotRetryOrDuplicate(t *testing.T) {
	origTimeout := messageDispatchWaitTimeout
	messageDispatchWaitTimeout = 80 * time.Millisecond
	t.Cleanup(func() { messageDispatchWaitTimeout = origTimeout })

	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))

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

	events := NewChannelEventPublisher()
	defer events.Close()

	fc := &forwardTriggerClient{returnErr: errMessageForward}
	disp := NewHTTPAgentDispatcherWithClient(cs, fc, false, slog.Default())
	disp.SetCrossNodeDeps(events, NoopCommandBus{})

	// Caller context stays live well past the 80ms rolling wait timeout.
	liveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	err := dispatchWithBrokerRetry(liveCtx, noopMarker(ag), nil, disp, ag, "rolling timeout", false, nil)
	require.ErrorIs(t, err, ErrBrokerTimeout, "rolling timeout must surface as ErrBrokerTimeout, not ErrMessageDeferred")
	require.NoError(t, liveCtx.Err(), "caller context must still be live when rolling timeout returns")
	assert.Equal(t, int32(1), fc.calls.Load(), "dispatchWithBrokerRetry must NOT retry after rolling timeout")

	pending, err := cs.ListPendingDispatch(ctx, brokerID)
	require.NoError(t, err)
	assert.Len(t, pending, 1, "exactly one broker_dispatch row must be inserted")
}

// TestExecDispatchMessage_ForwardedRedriveAndLiveSend verifies that a
// forwarded hold re-drive of a claimed dispatched row while the redrive-lease
// agent_delivery_holds marker is still present delivers to the broker exactly
// once and does NOT re-hold the row in awaiting_session, and that a normal
// live send without a hold marker also delivers once.
func TestExecDispatchMessage_ForwardedRedriveAndLiveSend(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))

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
		Runtime:         "cloudrun",
		Phase:           string(state.PhaseRunning),
	}
	require.NoError(t, cs.CreateAgent(ctx, ag))
	_, err := cs.SetAgentRunID(ctx, ag.ID, uuid.NewString(), nil)
	require.NoError(t, err)

	var dispatches atomic.Int32
	ownerDisp := &reconcileTestDispatcher{
		onMessage: func(*store.Agent, string) error {
			dispatches.Add(1)
			return nil
		},
	}
	ownerSrv := &Server{
		store:             cs,
		instanceID:        "hub-owner",
		agentLifecycleLog: slog.Default(),
	}
	ownerSrv.SetDispatcher(ownerDisp)
	ownerSrv.execDispatch = ownerSrv.executeDispatch

	t.Run("forwarded_redrive_with_lease_marker", func(t *testing.T) {
		dispatches.Store(0)
		msgID := uuid.NewString()
		require.NoError(t, cs.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     proj.ID,
			Sender:        "user:u1",
			SenderID:      proj.OwnerID,
			Recipient:     "agent:" + ag.Slug,
			RecipientID:   ag.ID,
			Msg:           "held redrive body",
			Type:          messages.TypeInstruction,
			AgentID:       ag.ID,
			DispatchState: store.MessageDispatchDispatched,
		}))

		// Simulate the hold lifecycle: bind -> unbind with no_session proof ->
		// HoldMessageAwaitingSession -> acquire redrive lease -> ClaimHeldMessages.
		// After ClaimHeldMessages, the row is "dispatched" while the
		// agent_delivery_holds marker remains present (held_count=0, future hold_until).
		delID := "del-" + uuid.NewString()[:8]
		bindRes, err := cs.BindMessageDelivery(ctx, ag.ID, delID, []string{msgID}, time.Now())
		require.NoError(t, err)
		require.Equal(t, store.DeliveryBound, bindRes.Result)
		require.NoError(t, cs.UnbindMessageDeliveryWithProof(ctx, delID, []string{msgID}, store.MessageNotReachedNoSession))

		held, err := cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
			MessageID:   msgID,
			AgentID:     ag.ID,
			MaxProofAge: 2 * time.Minute,
			HoldTTL:     10 * time.Minute,
			MaxHeld:     100,
		})
		require.NoError(t, err)
		require.True(t, held)

		acquired, err := cs.AcquireAgentRedriveLease(ctx, ag.ID, "hub-redrive", 2*time.Minute)
		require.NoError(t, err)
		require.True(t, acquired)

		claimed, err := cs.ClaimHeldMessages(store.WithRedriveLeaseOwner(ctx, "hub-redrive"), ag.ID, 64)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		hasHold, err := cs.HasAgentDeliveryHold(ctx, ag.ID)
		require.NoError(t, err)
		require.True(t, hasHold, "redrive-lease marker must remain present during re-drive")

		argsJSON, err := MarshalDispatchArgs(&MessageDispatchArgs{
			MessageID:       msgID,
			Message:         "held redrive body",
			StoredMessageID: msgID,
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
		assert.Equal(t, int32(1), dispatches.Load(), "forwarded hold re-drive must deliver exactly once")

		msgRow, err := cs.GetMessage(ctx, msgID)
		require.NoError(t, err)
		assert.NotEqual(t, store.MessageDispatchAwaitingSession, msgRow.DispatchState, "forwarded re-drive must not be re-held")

		dRow, err := cs.GetBrokerDispatch(ctx, dID)
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateDone, dRow.State)
		assert.Empty(t, dRow.Args, "done message broker_dispatch.args must be scrubbed")

		require.NoError(t, cs.ReleaseAgentRedriveLease(ctx, ag.ID, "hub-redrive"))
	})

	t.Run("live_send_without_hold_marker", func(t *testing.T) {
		dispatches.Store(0)
		msgID := uuid.NewString()
		require.NoError(t, cs.CreateMessage(ctx, &store.Message{
			ID:            msgID,
			ProjectID:     proj.ID,
			Sender:        "user:u1",
			SenderID:      proj.OwnerID,
			Recipient:     "agent:" + ag.Slug,
			RecipientID:   ag.ID,
			Msg:           "live send body",
			Type:          messages.TypeInstruction,
			AgentID:       ag.ID,
			DispatchState: store.MessageDispatchDispatched,
		}))
		argsJSON, err := MarshalDispatchArgs(&MessageDispatchArgs{
			MessageID:       msgID,
			Message:         "live send body",
			StoredMessageID: msgID,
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
		assert.Equal(t, int32(1), dispatches.Load(), "live send must deliver exactly once")
		dRow, err := cs.GetBrokerDispatch(ctx, dID)
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateDone, dRow.State)
		assert.Empty(t, dRow.Args)
	})
}

// TestBrokerDispatch_MessageArgsScrubbedAndReaped verifies that
// broker_dispatch.args for op "message" is scrubbed on done, failed,
// ReapExpiredPendingDispatch (past deadline_at), and ReapStuckDispatch.
func TestBrokerDispatch_MessageArgsScrubbedAndReaped(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	brokerID := uuid.NewString()
	const secretBody = "SENSITIVE_MESSAGE_BODY_R2"

	insertMsgDispatch := func(t *testing.T, deadline *time.Time) string {
		t.Helper()
		id := uuid.NewString()
		argsJSON, err := MarshalDispatchArgs(&MessageDispatchArgs{
			MessageID: uuid.NewString(),
			Message:   secretBody,
		})
		require.NoError(t, err)
		require.NoError(t, cs.InsertBrokerDispatch(ctx, &store.BrokerDispatch{
			ID:         id,
			BrokerID:   brokerID,
			Op:         brokerDispatchOpMessage,
			Args:       argsJSON,
			DeadlineAt: deadline,
		}))
		return id
	}

	t.Run("done_scrubs_args", func(t *testing.T) {
		id := insertMsgDispatch(t, nil)
		claimed, err := cs.ClaimBrokerDispatch(ctx, id, "hub-a")
		require.NoError(t, err)
		require.True(t, claimed)
		require.NoError(t, cs.CompleteBrokerDispatch(ctx, id, ""))
		row, err := cs.GetBrokerDispatch(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateDone, row.State)
		assert.Empty(t, row.Args)
		assert.NotContains(t, row.Args, secretBody)
	})

	t.Run("failed_scrubs_args", func(t *testing.T) {
		id := insertMsgDispatch(t, nil)
		claimed, err := cs.ClaimBrokerDispatch(ctx, id, "hub-a")
		require.NoError(t, err)
		require.True(t, claimed)
		require.NoError(t, cs.FailBrokerDispatch(ctx, id, "boom", ""))
		row, err := cs.GetBrokerDispatch(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateFailed, row.State)
		assert.Empty(t, row.Args)
		assert.NotContains(t, row.Args, secretBody)
	})

	t.Run("reap_expired_pending_past_deadline_scrubs_args", func(t *testing.T) {
		past := time.Now().Add(-time.Second)
		id := insertMsgDispatch(t, &past)
		// staleBefore is far in the past so reaping must happen via deadline_at.
		reaped, err := cs.ReapExpiredPendingDispatch(ctx, time.Now().Add(-time.Hour))
		require.NoError(t, err)
		assert.Equal(t, 1, reaped)
		row, err := cs.GetBrokerDispatch(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateFailed, row.State)
		assert.Empty(t, row.Args)
		assert.NotContains(t, row.Args, secretBody)
	})

	t.Run("reap_stuck_in_progress_scrubs_args", func(t *testing.T) {
		past := time.Now().Add(-time.Second)
		id := insertMsgDispatch(t, &past)
		claimed, err := cs.ClaimBrokerDispatch(ctx, id, "hub-a")
		require.NoError(t, err)
		require.True(t, claimed)
		// maxAttempts=0 forces immediate terminal fail in ReapStuckDispatch.
		_, failed, err := cs.ReapStuckDispatch(ctx, time.Now().Add(-time.Hour), 0)
		require.NoError(t, err)
		assert.Equal(t, 1, failed)
		row, err := cs.GetBrokerDispatch(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateFailed, row.State)
		assert.Empty(t, row.Args)
		assert.NotContains(t, row.Args, secretBody)
	})
}

// TestDispatchFailureError_MessageTypedErrorsRoundTrip verifies that
// pre-dispatch and timeout errors preserve their concrete types / sentinels
// across broker_dispatch.result for op "message" while leaving lifecycle op
// (create/start) classification unchanged.
func TestDispatchFailureError_MessageTypedErrorsRoundTrip(t *testing.T) {
	t.Run("agent_idle_suspending", func(t *testing.T) {
		orig := &errAgentIdleSuspending{
			agent:         &store.Agent{ID: "ag-1", Slug: "worker-1", Phase: string(state.PhaseRunning)},
			claimActive:   true,
			suspendReason: state.SuspendReasonIdle,
		}
		res := dispatchFailureResultForOp(brokerDispatchOpMessage, orig)
		require.NotEmpty(t, res)
		rebuilt := dispatchFailureError(&store.BrokerDispatch{Op: brokerDispatchOpMessage, Error: orig.Error(), Result: res})
		var got *errAgentIdleSuspending
		require.ErrorAs(t, rebuilt, &got)
		assert.True(t, got.claimActive)
		assert.Equal(t, state.SuspendReasonIdle, got.suspendReason)
		require.NotNil(t, got.agent)
		assert.Equal(t, "worker-1", got.agent.Slug)
	})

	t.Run("delivery_mark_failed", func(t *testing.T) {
		orig := &errDeliveryMarkFailed{err: errors.New("db locked")}
		res := dispatchFailureResultForOp(brokerDispatchOpMessage, orig)
		require.NotEmpty(t, res)
		rebuilt := dispatchFailureError(&store.BrokerDispatch{Op: brokerDispatchOpMessage, Error: orig.Error(), Result: res})
		var got *errDeliveryMarkFailed
		require.ErrorAs(t, rebuilt, &got)
		assert.True(t, isPreDispatchDeliveryError(rebuilt))
	})

	t.Run("agent_not_messageable", func(t *testing.T) {
		orig := &errAgentNotMessageable{agent: &store.Agent{ID: "ag-2", Slug: "shell-1"}}
		res := dispatchFailureResultForOp(brokerDispatchOpMessage, orig)
		require.NotEmpty(t, res)
		rebuilt := dispatchFailureError(&store.BrokerDispatch{Op: brokerDispatchOpMessage, Error: orig.Error(), Result: res})
		var got *errAgentNotMessageable
		require.ErrorAs(t, rebuilt, &got)
		assert.True(t, isPreDispatchDeliveryError(rebuilt))
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"broker_timeout", ErrBrokerTimeout},
		{"message_deferred", ErrMessageDeferred},
		{"deadline_exceeded", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := dispatchFailureResultForOp(brokerDispatchOpMessage, tc.err)
			require.NotEmpty(t, res)
			rebuilt := dispatchFailureError(&store.BrokerDispatch{Op: brokerDispatchOpMessage, Error: tc.err.Error(), Result: res})
			assert.ErrorIs(t, rebuilt, tc.err)
		})
	}

	t.Run("lifecycle_op_does_not_decode_message_sentinels", func(t *testing.T) {
		for _, op := range []string{"create", "start"} {
			res := dispatchFailureResultForOp(op, context.DeadlineExceeded)
			assert.Empty(t, res, "lifecycle op %s must not encode message-only deadline_exceeded sentinel", op)
			// Even if a result envelope manually carried deadline_exceeded,
			// lifecycle op decoding must ignore message-only sentinels so
			// create/start rollback vs unknown-outcome classification is unchanged.
			rebuilt := dispatchFailureError(&store.BrokerDispatch{
				Op:     op,
				Error:  "context deadline exceeded",
				Result: `{"hubErrors":["deadline_exceeded","broker_timeout"]}`,
			})
			assert.NotErrorIs(t, rebuilt, context.DeadlineExceeded)
			assert.NotErrorIs(t, rebuilt, ErrBrokerTimeout)
		}
	})
}

// TestDeferredMessage_ForwardsOriginalStructuredMessage verifies that
// DispatchAgentMessage forwards the unmodified caller StructuredMessage (not
// the legacyAttachmentCopy) so the owning hub applies legacyAttachmentCopy
// once instead of duplicating legacy attachment lines.
func TestDeferredMessage_ForwardsOriginalStructuredMessage(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))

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

	events := NewChannelEventPublisher()
	defer events.Close()

	fc := &forwardTriggerClient{returnErr: errMessageForward}
	disp := NewHTTPAgentDispatcherWithClient(cs, fc, false, slog.Default())
	disp.SetCrossNodeDeps(events, NoopCommandBus{})

	origSM := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sender:    "user:u1",
		Recipient: "agent:" + ag.Slug,
		Msg:       "plain body without rendered DeliveryText",
		Type:      messages.TypeInstruction,
		AttachmentPlan: []messages.AttachmentPlanEntry{
			{
				Delivery: messages.AttachmentDelivery{
					ArtifactID: uuid.NewString(),
					MessageID:  uuid.NewString(),
					Name:       "doc.txt",
					MimeType:   "text/plain",
					Size:       42,
					SHA256:     strings.Repeat("a", 64),
				},
				InboxPath: "~/.scion/inbox/m1/doc.txt",
				Name:      "doc.txt",
				State:     messages.AttachmentDeliverable,
			},
		},
	}

	shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_ = disp.DispatchAgentMessage(shortCtx, ag, origSM.Msg, false, origSM)

	pending, err := cs.ListPendingDispatch(ctx, brokerID)
	require.NoError(t, err)
	require.Len(t, pending, 1)

	gotArgs, err := UnmarshalMessageArgs(pending[0].Args)
	require.NoError(t, err)
	require.NotNil(t, gotArgs.StructuredMsg)
	assert.Equal(t, "plain body without rendered DeliveryText", gotArgs.StructuredMsg.Msg,
		"forwarded StructuredMsg must be the unmodified original, not legacyAttachmentCopy")
	assert.Empty(t, gotArgs.StructuredMsg.Attachments,
		"legacyAttachmentCopy must not have populated Attachments before forwarding")
	assert.Len(t, gotArgs.AttachmentPlan, 1)
}

// TestMessageDispatchDeadline_ClockSkewMargin verifies that
// messageDispatchDeadline subtracts a bounded safety margin from the caller's
// deadline.
func TestMessageDispatchDeadline_ClockSkewMargin(t *testing.T) {
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, now.Add(29*time.Second), messageDispatchDeadline(now.Add(30*time.Second), now))
	assert.Equal(t, now.Add(1600*time.Millisecond), messageDispatchDeadline(now.Add(2*time.Second), now))
	assert.Equal(t, now.Add(320*time.Millisecond), messageDispatchDeadline(now.Add(400*time.Millisecond), now))
}

// TestExecDispatchMessage_NeverNestedForwards verifies that if the owning hub's
// route flips to routeForward between claim and execution, execDispatchMessage
// fails with ErrMessageDeferred rather than inserting a nested broker_dispatch
// row.
func TestExecDispatchMessage_NeverNestedForwards(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))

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

	events := NewChannelEventPublisher()
	defer events.Close()

	fc := &forwardTriggerClient{returnErr: errMessageForward}
	ownerDisp := NewHTTPAgentDispatcherWithClient(cs, fc, false, slog.Default())
	ownerDisp.SetCrossNodeDeps(events, NoopCommandBus{})

	ownerSrv := &Server{
		store:             cs,
		instanceID:        "hub-owner",
		agentLifecycleLog: slog.Default(),
		events:            events,
	}
	ownerSrv.SetDispatcher(ownerDisp)
	ownerSrv.execDispatch = ownerSrv.executeDispatch

	argsJSON, err := MarshalDispatchArgs(&MessageDispatchArgs{Message: "no nested forward"})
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

	// No nested broker_dispatch row was created.
	pending, err := cs.ListPendingDispatch(ctx, brokerID)
	require.NoError(t, err)
	assert.Empty(t, pending, "owner must never insert a nested broker_dispatch row")

	row, err := cs.GetBrokerDispatch(ctx, dID)
	require.NoError(t, err)
	assert.Equal(t, store.DispatchStateFailed, row.State)
	assert.ErrorIs(t, dispatchFailureError(row), ErrMessageDeferred, "failed row must surface ErrMessageDeferred so originator can retry")
}

// TestDeferredMessage_DefaultDeadlineWhenCtxHasNone verifies that deferredMessage
// sets a bounded DeadlineAt even when the caller context has no deadline.
func TestDeferredMessage_DefaultDeadlineWhenCtxHasNone(t *testing.T) {
	origTimeout := messageDispatchWaitTimeout
	messageDispatchWaitTimeout = 60 * time.Millisecond
	t.Cleanup(func() { messageDispatchWaitTimeout = origTimeout })

	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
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

	events := NewChannelEventPublisher()
	defer events.Close()

	fc := &forwardTriggerClient{returnErr: errMessageForward}
	disp := NewHTTPAgentDispatcherWithClient(cs, fc, false, slog.Default())
	disp.SetCrossNodeDeps(events, NoopCommandBus{})

	before := time.Now()
	err := disp.DispatchAgentMessage(ctx, ag, "no-deadline", false, nil)
	require.ErrorIs(t, err, ErrBrokerTimeout)

	pending, err := cs.ListPendingDispatch(ctx, brokerID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NotNil(t, pending[0].DeadlineAt, "DeadlineAt must be set even when caller ctx has no deadline")
	assert.WithinDuration(t, before.Add(messageDispatchWaitTimeout), *pending[0].DeadlineAt, time.Second)
}

// TestEnqueueReconcileBroker_ConcurrentMessagesAndBrokerIsolation verifies
// under -race that EnqueueReconcileBroker runs per-broker drains asynchronously
// and coalesced, executes op "message" rows concurrently up to the per-broker
// bound, and isolates a blocked broker X from a healthy broker Y.
func TestEnqueueReconcileBroker_ConcurrentMessagesAndBrokerIsolation(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	events := NewChannelEventPublisher()
	defer events.Close()

	brokerX := uuid.NewString()
	brokerY := uuid.NewString()

	var (
		inflightX    atomic.Int32
		maxInflightX atomic.Int32
		blockX       atomic.Bool
		xBlockedCh   = make(chan struct{}, 1)
		xReleaseCh   = make(chan struct{})
		yDoneCh      = make(chan struct{}, 1)
	)
	t.Cleanup(func() {
		select {
		case <-xReleaseCh:
		default:
			close(xReleaseCh)
		}
	})

	srv := &Server{
		store:             cs,
		instanceID:        "hub-owner",
		agentLifecycleLog: slog.Default(),
		events:            events,
	}
	srv.execDispatch = func(execCtx context.Context, d store.BrokerDispatch) (string, error) {
		if d.BrokerID == brokerY {
			select {
			case yDoneCh <- struct{}{}:
			default:
			}
			return "", nil
		}
		if blockX.Load() {
			select {
			case xBlockedCh <- struct{}{}:
			default:
			}
			select {
			case <-xReleaseCh:
			case <-execCtx.Done():
			}
			return "", nil
		}
		cur := inflightX.Add(1)
		for {
			prev := maxInflightX.Load()
			if cur <= prev || maxInflightX.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inflightX.Add(-1)
		time.Sleep(150 * time.Millisecond)
		return "", nil
	}

	// (a) 5 concurrent message rows on brokerX run in parallel via EnqueueReconcileBroker.
	const n = 5
	ids := make([]string, n)
	var subWG sync.WaitGroup
	start := time.Now()
	for i := 0; i < n; i++ {
		id := uuid.NewString()
		ids[i] = id
		ch, unsub := events.Subscribe("broker.dispatch." + id + ".done")
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			defer unsub()
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Errorf("dispatch %s did not complete", id)
			}
		}()
		require.NoError(t, cs.InsertBrokerDispatch(ctx, &store.BrokerDispatch{
			ID: id, BrokerID: brokerX, Op: brokerDispatchOpMessage, Args: `{"message":"hi"}`,
		}))
		srv.EnqueueReconcileBroker(ctx, brokerX)
	}
	subWG.Wait()
	elapsed := time.Since(start)
	assert.Greater(t, maxInflightX.Load(), int32(1), "message rows on broker X must execute concurrently")
	assert.Less(t, elapsed, 600*time.Millisecond, "5×150ms concurrent sends should finish near 1× latency; took %v", elapsed)

	// (b) Blocked message on brokerX must not delay brokerY on the same Server.
	blockX.Store(true)
	xID := uuid.NewString()
	require.NoError(t, cs.InsertBrokerDispatch(ctx, &store.BrokerDispatch{
		ID: xID, BrokerID: brokerX, Op: brokerDispatchOpMessage, Args: `{"message":"block-x"}`,
	}))
	srv.EnqueueReconcileBroker(ctx, brokerX)
	select {
	case <-xBlockedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("blocked message on broker X did not start")
	}

	yID := uuid.NewString()
	require.NoError(t, cs.InsertBrokerDispatch(ctx, &store.BrokerDispatch{
		ID: yID, BrokerID: brokerY, Op: brokerDispatchOpMessage, Args: `{"message":"fast-y"}`,
	}))
	srv.EnqueueReconcileBroker(ctx, brokerY)
	select {
	case <-yDoneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("broker Y was blocked by broker X")
	}

	close(xReleaseCh)
	srv.brokerWork.closeAdmission()
	assert.Equal(t, 0, srv.brokerWork.wait(ctx, 5*time.Second), "shutdown must join all tracked reconcile drains")
}
