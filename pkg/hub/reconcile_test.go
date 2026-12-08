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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newReconcileServer builds a minimal Server wired only with what reconcileBroker
// needs, plus an overridable executor seam.
func newReconcileServer(st store.Store, exec func(context.Context, store.BrokerDispatch) (string, error)) *Server {
	return &Server{
		store:             st,
		instanceID:        "hub-" + uuid.NewString()[:8],
		agentLifecycleLog: slog.Default(),
		execDispatch:      exec,
	}
}

func TestReconcileBroker_DrainsDispatchOnce(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	var execN int32
	s := newReconcileServer(cs,
		func(context.Context, store.BrokerDispatch) (string, error) {
			atomic.AddInt32(&execN, 1)
			return `{"ok":true}`, nil
		})

	broker := uuid.NewString()
	d := &store.BrokerDispatch{ID: uuid.NewString(), BrokerID: broker, Op: "start"}
	require.NoError(t, cs.InsertBrokerDispatch(ctx, d))

	s.reconcileBroker(ctx, broker)

	assert.Equal(t, int32(1), atomic.LoadInt32(&execN), "executor runs once")
	pending, err := cs.ListPendingDispatch(ctx, broker)
	require.NoError(t, err)
	assert.Empty(t, pending, "drained dispatch is no longer pending")
}

func TestReconcileBroker_ConcurrentDrainsExecuteOnce(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	var execN int32
	s := newReconcileServer(cs,
		func(context.Context, store.BrokerDispatch) (string, error) {
			atomic.AddInt32(&execN, 1)
			return "", nil
		})

	broker := uuid.NewString()
	require.NoError(t, cs.InsertBrokerDispatch(ctx, &store.BrokerDispatch{ID: uuid.NewString(), BrokerID: broker, Op: "start"}))

	const racers = 6
	var wg sync.WaitGroup
	wg.Add(racers)
	for i := 0; i < racers; i++ {
		go func() { defer wg.Done(); s.reconcileBroker(ctx, broker) }()
	}
	wg.Wait()

	assert.Equal(t, int32(1), atomic.LoadInt32(&execN), "concurrent drains execute the intent exactly once")
}

func TestReconcileBroker_FailedOpMarkedFailed(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	s := newReconcileServer(cs,
		func(context.Context, store.BrokerDispatch) (string, error) { return "", assertErr{} })

	broker := uuid.NewString()
	d := &store.BrokerDispatch{ID: uuid.NewString(), BrokerID: broker, Op: "start"}
	require.NoError(t, cs.InsertBrokerDispatch(ctx, d))

	s.reconcileBroker(ctx, broker)

	pending, err := cs.ListPendingDispatch(ctx, broker)
	require.NoError(t, err)
	assert.Empty(t, pending, "a failed op leaves no pending row (it is marked failed, not retried in-loop)")
}

// TestExecDispatchMessage_ReplaysMessageIDAndEnvelope verifies that
// execDispatchMessage resolves the agent, attaches args.MessageID to the
// dispatch context (withDispatchMessageID), and passes the rehydrated
// StructuredMessage (sender attribution, StoredMessageID, envelope metadata)
// to DispatchAgentMessage (ptone/scion#7949).
func TestExecDispatchMessage_ReplaysMessageIDAndEnvelope(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	proj := &store.Project{ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8], OwnerID: uuid.NewString()}
	require.NoError(t, cs.CreateProject(ctx, proj))

	brokerID := uuid.NewString()
	agent, err := client.Agent.Create().
		SetSlug("a-" + uuid.NewString()[:8]).SetName("exec-dispatch-envelope").
		SetProjectID(uuid.MustParse(proj.ID)).SetRuntimeBrokerID(brokerID).
		Save(ctx)
	require.NoError(t, err)

	var gotID string
	var gotSM *messages.StructuredMessage
	var gotMsg string
	var gotInterrupt bool
	srv := &Server{store: cs, instanceID: "hub-test", agentLifecycleLog: slog.Default()}
	srv.SetDispatcher(&reconcileTestDispatcher{
		onDispatch: func(ctx context.Context, _ *store.Agent, msg string, interrupt bool, sm *messages.StructuredMessage) error {
			gotID = dispatchMessageIDFromContext(ctx)
			gotSM = sm
			gotMsg = msg
			gotInterrupt = interrupt
			return nil
		},
	})

	msgID := uuid.NewString()
	senderID := uuid.NewString()
	convID := uuid.NewString()
	created := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC).Format(time.RFC3339)
	argsJSON, err := MarshalDispatchArgs(&MessageDispatchArgs{
		MessageID:       msgID,
		Message:         "re-driven body",
		Interrupt:       true,
		StoredMessageID: msgID,
		StructuredMsg: &messages.StructuredMessage{
			Version:        messages.Version,
			Timestamp:      created,
			Sender:         "agent:original-sender",
			SenderID:       senderID,
			Recipient:      "agent:" + agent.Slug,
			RecipientID:    agent.ID.String(),
			Msg:            "re-driven body",
			Type:           messages.TypeInstruction,
			Urgent:         true,
			Broadcasted:    true,
			Channel:        "web",
			ConversationID: convID,
		},
	})
	require.NoError(t, err)

	_, err = srv.execDispatchMessage(ctx, store.BrokerDispatch{
		ID:       uuid.NewString(),
		BrokerID: brokerID,
		AgentID:  agent.ID.String(),
		Op:       brokerDispatchOpMessage,
		Args:     argsJSON,
	})
	require.NoError(t, err)

	assert.Equal(t, msgID, gotID, "dispatch context must carry args.MessageID")
	require.NotNil(t, gotSM, "execDispatchMessage must pass the rehydrated StructuredMessage")
	assert.Equal(t, msgID, gotSM.StoredMessageID)
	assert.Equal(t, "agent:original-sender", gotSM.Sender)
	assert.Equal(t, senderID, gotSM.SenderID)
	assert.Equal(t, "agent:"+agent.Slug, gotSM.Recipient)
	assert.Equal(t, agent.ID.String(), gotSM.RecipientID)
	assert.Equal(t, "re-driven body", gotSM.Msg)
	assert.Equal(t, messages.TypeInstruction, gotSM.Type)
	assert.True(t, gotSM.Urgent)
	assert.True(t, gotSM.Broadcasted)
	assert.Equal(t, "web", gotSM.Channel)
	assert.Equal(t, convID, gotSM.ConversationID)
	assert.False(t, gotSM.ConversationAsserted)
	assert.Equal(t, created, gotSM.Timestamp)
	assert.Equal(t, "re-driven body", gotMsg)
	assert.True(t, gotInterrupt)
}

// TestExecDispatchMessage_ConduitRowBindingDedupSeesSameID verifies that
// repeated execDispatchMessage replays of the same message produce the same
// broker wire message_id and StructuredMessage.StoredMessageID with preserved
// sender attribution so Conduit row-binding dedup binds both attempts to the
// same hub message row (ptone/scion#7949).
func TestExecDispatchMessage_ConduitRowBindingDedupSeesSameID(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	proj := &store.Project{ID: uuid.NewString(), Name: "p", Slug: "p-" + uuid.NewString()[:8], OwnerID: uuid.NewString()}
	require.NoError(t, cs.CreateProject(ctx, proj))

	brokerID := uuid.NewString()
	agent, err := client.Agent.Create().
		SetSlug("a-" + uuid.NewString()[:8]).SetName("exec-dispatch-dedup").
		SetProjectID(uuid.MustParse(proj.ID)).SetRuntimeBrokerID(brokerID).
		Save(ctx)
	require.NoError(t, err)

	var wireMessageIDs []string
	var storedIDs []string
	var wireSenders []string
	srv := &Server{store: cs, instanceID: "hub-test", agentLifecycleLog: slog.Default()}
	srv.SetDispatcher(&reconcileTestDispatcher{
		onDispatch: func(ctx context.Context, a *store.Agent, msg string, interrupt bool, sm *messages.StructuredMessage) error {
			raw, err := marshalBrokerMessageRequest(ctx, a.ProjectID, msg, interrupt, sm)
			if err != nil {
				return err
			}
			var wire struct {
				MessageID         string                      `json:"message_id"`
				StructuredMessage *messages.StructuredMessage `json:"structured_message"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				return err
			}
			wireMessageIDs = append(wireMessageIDs, wire.MessageID)
			if sm != nil {
				storedIDs = append(storedIDs, sm.StoredMessageID)
			}
			if wire.StructuredMessage != nil {
				wireSenders = append(wireSenders, wire.StructuredMessage.Sender)
			}
			return nil
		},
	})

	msgID := uuid.NewString()
	argsJSON, err := MarshalDispatchArgs(&MessageDispatchArgs{
		MessageID:       msgID,
		Message:         "dedup body",
		StoredMessageID: msgID,
		StructuredMsg: &messages.StructuredMessage{
			Version:     messages.Version,
			Timestamp:   time.Now().UTC().Format(time.RFC3339),
			Sender:      "user:alice@example.com",
			SenderID:    uuid.NewString(),
			Recipient:   "agent:" + agent.Slug,
			RecipientID: agent.ID.String(),
			Msg:         "dedup body",
			Type:        messages.TypeInstruction,
		},
	})
	require.NoError(t, err)

	dispatchRow := store.BrokerDispatch{
		ID:       uuid.NewString(),
		BrokerID: brokerID,
		AgentID:  agent.ID.String(),
		Op:       brokerDispatchOpMessage,
		Args:     argsJSON,
	}

	_, err = srv.execDispatchMessage(ctx, dispatchRow)
	require.NoError(t, err)
	_, err = srv.execDispatchMessage(ctx, dispatchRow)
	require.NoError(t, err)

	require.Equal(t, []string{msgID, msgID}, wireMessageIDs, "wire message_id must match args.MessageID on every replay")
	require.Equal(t, []string{msgID, msgID}, storedIDs, "StructuredMessage.StoredMessageID must match args.StoredMessageID on every replay")
	require.Equal(t, []string{"user:alice@example.com", "user:alice@example.com"}, wireSenders, "wire structured_message.sender must be preserved on every replay")
}

// TestExecDispatchMessage_MissingAgent returns an error when the agent doesn't exist.
func TestExecDispatchMessage_MissingAgent(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	srv := &Server{
		store:             cs,
		instanceID:        "hub-test",
		agentLifecycleLog: slog.Default(),
	}

	argsJSON, err := MarshalDispatchArgs(&MessageDispatchArgs{
		MessageID: uuid.NewString(),
		Message:   "test",
	})
	require.NoError(t, err)
	_, err = srv.execDispatchMessage(ctx, store.BrokerDispatch{
		ID:       uuid.NewString(),
		BrokerID: uuid.NewString(),
		AgentID:  uuid.NewString(),
		Op:       brokerDispatchOpMessage,
		Args:     argsJSON,
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "resolve agent")
}

// reconcileTestDispatcher is a minimal AgentDispatcher for reconcile tests.
type reconcileTestDispatcher struct {
	onMessage  func(agent *store.Agent, msg string) error
	onDispatch func(ctx context.Context, agent *store.Agent, msg string, interrupt bool, sm *messages.StructuredMessage) error
}

func (d *reconcileTestDispatcher) DispatchAgentCreate(context.Context, *store.Agent) (*CreateDispatchResult, error) {
	return nil, nil
}
func (d *reconcileTestDispatcher) DispatchAgentProvision(context.Context, *store.Agent) error {
	return nil
}

func (d *reconcileTestDispatcher) DispatchAgentReprovision(context.Context, *store.Agent, ReprovisionOptions) error {
	return nil
}
func (d *reconcileTestDispatcher) DispatchAgentStart(context.Context, *store.Agent, string, bool) error {
	return nil
}
func (d *reconcileTestDispatcher) DispatchAgentStop(context.Context, *store.Agent) error { return nil }
func (d *reconcileTestDispatcher) DispatchAgentRestart(context.Context, *store.Agent) error {
	return nil
}
func (d *reconcileTestDispatcher) DispatchAgentResetAuth(_ context.Context, _ *store.Agent) error {
	return nil
}
func (d *reconcileTestDispatcher) DispatchAgentDelete(_ context.Context, _ *store.Agent, _, _, _ bool, _ time.Time) error {
	return nil
}
func (d *reconcileTestDispatcher) DispatchAgentMessage(ctx context.Context, agent *store.Agent, msg string, interrupt bool, sm *messages.StructuredMessage) error {
	if d.onDispatch != nil {
		return d.onDispatch(ctx, agent, msg, interrupt, sm)
	}
	if d.onMessage != nil {
		return d.onMessage(agent, msg)
	}
	return nil
}
func (d *reconcileTestDispatcher) DispatchAgentLogs(context.Context, *store.Agent, int) (string, error) {
	return "", nil
}
func (d *reconcileTestDispatcher) DispatchAgentExec(context.Context, *store.Agent, []string, int) (string, int, error) {
	return "", 0, nil
}
func (d *reconcileTestDispatcher) DispatchCheckAgentPrompt(context.Context, *store.Agent) (bool, error) {
	return false, nil
}
func (d *reconcileTestDispatcher) DispatchAgentCreateWithGather(context.Context, *store.Agent) (*CreateDispatchResult, error) {
	return nil, nil
}
func (d *reconcileTestDispatcher) DispatchFinalizeEnv(context.Context, *store.Agent, map[string]string) (*CreateDispatchResult, error) {
	return nil, nil
}

type assertErr struct{}

func (assertErr) Error() string { return "boom" }
