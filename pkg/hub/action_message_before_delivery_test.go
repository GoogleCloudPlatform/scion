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

package hub

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type countingBeforeDeliveryDispatcher struct {
	AgentDispatcher
	messageCalls atomic.Int32
}

func (d *countingBeforeDeliveryDispatcher) DispatchAgentMessage(_ context.Context, _ *store.Agent, _ string, _ bool, _ *messages.StructuredMessage) error {
	d.messageCalls.Add(1)
	return nil
}

type countingNonMessageFireAction struct {
	fireCalls atomic.Int32
}

func (a *countingNonMessageFireAction) Type() string       { return "test_non_message" }
func (a *countingNonMessageFireAction) Permission() string { return "agent.create" }
func (a *countingNonMessageFireAction) Validate(_ context.Context, _ Identity, _, p string) (string, error) {
	return p, nil
}
func (a *countingNonMessageFireAction) Authorize(_ context.Context, _ hubfire.FireRequest, _ FireAuthority, _ Identity) (FireAuthorized, *FireRefusal, error) {
	return struct{}{}, nil, nil
}
func (a *countingNonMessageFireAction) Fire(_ context.Context, _ hubfire.FireRequest, _ FireAuthorized) (hubfire.FireOutcome, error) {
	a.fireCalls.Add(1)
	return hubfire.FireOutcome{Status: hubfire.FireStatusFired}, nil
}
func (a *countingNonMessageFireAction) Detaches(_ hubfire.FireRequest) bool { return false }

// TestMessageAction_BeforeDelivery_OfflineLeavesMarkerUnset verifies that when
// a message action targets an offline agent with offline="queue", Core.Fire
// returns FireStatusWaiting without invoking BeforeDelivery (leaving the
// pre-delivery marker unset) and without dispatching any message.
func TestMessageAction_BeforeDelivery_OfflineLeavesMarkerUnset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const projectID = "proj-before-delivery-offline"
	ms := newMockStore()
	srv := newEventHandlerTestServer(ms.asStore())
	disp := &countingBeforeDeliveryDispatcher{}
	srv.SetDispatcher(disp)

	userID := seedEventHandlerMessageUser(ms, projectID)
	agent := &store.Agent{
		ID:        "agent-offline-1",
		Slug:      "offline-worker",
		Name:      "offline-worker",
		ProjectID: projectID,
		OwnerID:   userID,
		Phase:     "stopped",
	}
	require.NoError(t, ms.CreateAgent(ctx, agent))

	var beforeDeliveryCalls atomic.Int32
	req := hubfire.FireRequest{
		ProjectID:  projectID,
		ActionType: store.TriggerActionMessage,
		Payload:    `{"agentId":"agent-offline-1","message":"hello","offline":"queue"}`,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   "trig-1",
			FireID:         "fire-1",
		},
		Event: &hubfire.FireEvent{
			ID:        "ev-1",
			ProjectID: projectID,
			Type:      "webhook.received",
		},
		FireAt: time.Now().UTC(),
		BeforeDelivery: func(_ context.Context) error {
			beforeDeliveryCalls.Add(1)
			return nil
		},
	}

	act := &messageAction{srv: srv}
	ma := &messageAuthorized{
		agent: agent,
		payload: MessageEventPayload{
			AgentID: agent.ID,
			Message: "hello",
			Offline: MessageOfflineQueue,
		},
	}
	out, err := act.Fire(ctx, req, ma)
	require.NoError(t, err)
	assert.Equal(t, hubfire.FireStatusWaiting, out.Status)
	assert.Equal(t, int32(0), beforeDeliveryCalls.Load(), "offline target must not invoke BeforeDelivery")
	assert.Equal(t, int32(0), disp.messageCalls.Load(), "offline target must not dispatch a message")
	assert.Empty(t, ms.messages, "offline target must not persist any message row")
}

// TestMessageAction_BeforeDelivery_LeaseLostHasNoSideEffect verifies that when
// BeforeDelivery fails (e.g. CAS affected 0 rows / ErrFireLeaseLost) for a
// deliverable message target, Core.Fire returns content-free
// FireStatusLeaseLost with 0 dispatches and 0 persisted message rows.
func TestMessageAction_BeforeDelivery_LeaseLostHasNoSideEffect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const projectID = "proj-before-delivery-leaselost"
	ms := newMockStore()
	srv := newEventHandlerTestServer(ms.asStore())
	disp := &countingBeforeDeliveryDispatcher{}
	srv.SetDispatcher(disp)

	userID := seedEventHandlerMessageUser(ms, projectID)
	agent := &store.Agent{
		ID:        "agent-online-1",
		Slug:      "online-worker",
		Name:      "online-worker",
		ProjectID: projectID,
		OwnerID:   userID,
		Phase:     "running",
	}
	require.NoError(t, ms.CreateAgent(ctx, agent))

	var beforeDeliveryCalls atomic.Int32
	req := hubfire.FireRequest{
		ProjectID:  projectID,
		ActionType: store.TriggerActionMessage,
		Payload:    `{"agentId":"agent-online-1","message":"hello","offline":"queue"}`,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   "trig-1",
			FireID:         "fire-2",
		},
		Event: &hubfire.FireEvent{
			ID:        "ev-2",
			ProjectID: projectID,
			Type:      "webhook.received",
		},
		FireAt: time.Now().UTC(),
		BeforeDelivery: func(_ context.Context) error {
			beforeDeliveryCalls.Add(1)
			return hubfire.ErrFireLeaseLost
		},
	}

	act := &messageAction{srv: srv}
	ma := &messageAuthorized{
		agent: agent,
		payload: MessageEventPayload{
			AgentID: agent.ID,
			Message: "hello",
			Offline: MessageOfflineQueue,
		},
	}
	out, err := act.Fire(ctx, req, ma)
	require.NoError(t, err)
	assert.Equal(t, hubfire.FireStatusLeaseLost, out.Status)
	assert.Empty(t, out.Error, "FireStatusLeaseLost must be content-free")
	assert.Empty(t, out.ResultRef)
	assert.Nil(t, out.AfterRecord)
	assert.Equal(t, int32(1), beforeDeliveryCalls.Load(), "deliverable target must invoke BeforeDelivery once")
	assert.Equal(t, int32(0), disp.messageCalls.Load(), "LeaseLost must dispatch 0 messages")
	assert.Empty(t, ms.messages, "LeaseLost must persist 0 message rows")
}

// TestFireCore_BeforeDelivery_NonMessageActionLeaseLostHasNoSideEffect verifies
// that for actions that do not own BeforeDelivery (such as dispatch_agent),
// fireActionWithRawError invokes BeforeDelivery before action.Fire and returns
// content-free FireStatusLeaseLost without executing action.Fire on error.
func TestFireCore_BeforeDelivery_NonMessageActionLeaseLostHasNoSideEffect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const projectID = "proj-before-delivery-nonmsg"
	ms := newMockStore()
	srv := newEventHandlerTestServer(ms.asStore())
	userID := seedEventHandlerMessageUser(ms, projectID)
	evt := withSessionRevision(store.ScheduledEvent{ID: "fire-3", ProjectID: projectID}, userID)

	act := &countingNonMessageFireAction{}
	var beforeDeliveryCalls atomic.Int32
	req := hubfire.FireRequest{
		ProjectID:  projectID,
		ActionType: act.Type(),
		Payload:    `{}`,
		Authority: hubfire.RecordedAuthority{
			Attribution:    evt.InitiatorAttribution,
			Ceiling:        evt.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   "trig-1",
			FireID:         "fire-3",
		},
		BeforeDelivery: func(_ context.Context) error {
			beforeDeliveryCalls.Add(1)
			return hubfire.ErrFireLeaseLost
		},
	}

	out, err := srv.fireActionWithRawError(ctx, req, act)
	require.NoError(t, err)
	assert.Equal(t, hubfire.FireStatusLeaseLost, out.Status)
	assert.Empty(t, out.Error, "FireStatusLeaseLost must be content-free")
	assert.Equal(t, int32(1), beforeDeliveryCalls.Load())
	assert.Equal(t, int32(0), act.fireCalls.Load(), "LeaseLost must prevent action.Fire from executing")
}

// TestFireCore_MessageAction_BeforeDeliveryRouting pins R3: routing a
// messageAction through the real core entry point (fireActionWithRawError)
// honors messageAction.OwnsBeforeDelivery() so BeforeDelivery is NEVER invoked
// before offline checks (offline -> 0 calls, Waiting), is invoked EXACTLY ONCE
// on an online target (delivered, Fired), and aborts with content-free
// LeaseLost and 0 side effects on CAS failure.
func TestFireCore_MessageAction_BeforeDeliveryRouting(t *testing.T) {
	t.Parallel()

	newFixture := func(t *testing.T, phase string) (*mockScheduledEventStore, *Server, *countingBeforeDeliveryDispatcher, *store.Agent, hubfire.RecordedAuthority) {
		t.Helper()
		ctx := context.Background()
		const projectID = "proj-core-msg-bd"
		ms := newMockStore()
		srv := newEventHandlerTestServer(ms.asStore())
		disp := &countingBeforeDeliveryDispatcher{}
		srv.SetDispatcher(disp)

		userID := seedEventHandlerMessageUser(ms, projectID)
		agent := &store.Agent{
			ID:          "agent-core-" + phase,
			Slug:        "worker-" + phase,
			Name:        "worker-" + phase,
			ProjectID:   projectID,
			OwnerID:     userID,
			Phase:       phase,
			MessageMode: store.MessageModeProject,
		}
		require.NoError(t, ms.CreateAgent(ctx, agent))
		evt := withSessionRevision(store.ScheduledEvent{ID: "fire-core-" + phase, ProjectID: projectID}, userID)
		auth := hubfire.RecordedAuthority{
			Attribution:    evt.InitiatorAttribution,
			Ceiling:        evt.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   "trig-core-1",
			FireID:         "fire-core-" + phase,
		}
		return ms, srv, disp, agent, auth
	}

	t.Run("offline target returns Waiting with 0 BeforeDelivery calls", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		ms, srv, disp, agent, auth := newFixture(t, "stopped")

		var calls atomic.Int32
		req := hubfire.FireRequest{
			ProjectID:  agent.ProjectID,
			ActionType: store.TriggerActionMessage,
			Payload:    `{"agentId":"` + agent.ID + `","message":"hello","offline":"queue"}`,
			Authority:  auth,
			Event: &hubfire.FireEvent{
				ID:         "ev-core-off",
				ProjectID:  agent.ProjectID,
				SourceKind: store.TriggerSourceKindGitHub,
				SourceID:   "github",
				Type:       "push",
			},
			FireAt: time.Now().UTC(),
			BeforeDelivery: func(_ context.Context) error {
				calls.Add(1)
				return nil
			},
		}

		out, err := srv.fireActionWithRawError(ctx, req, &messageAction{srv: srv})
		require.NoError(t, err)
		assert.Equal(t, hubfire.FireStatusWaiting, out.Status)
		assert.Equal(t, int32(0), calls.Load(), "core must not call BeforeDelivery before messageAction offline check")
		assert.Equal(t, int32(0), disp.messageCalls.Load())
		assert.Empty(t, ms.messages)
	})

	t.Run("online target invokes BeforeDelivery once and delivers", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		_, srv, disp, agent, auth := newFixture(t, "running")

		var calls atomic.Int32
		req := hubfire.FireRequest{
			ProjectID:  agent.ProjectID,
			ActionType: store.TriggerActionMessage,
			Payload:    `{"agentId":"` + agent.ID + `","message":"hello","offline":"queue"}`,
			Authority:  auth,
			Event: &hubfire.FireEvent{
				ID:         "ev-core-on",
				ProjectID:  agent.ProjectID,
				SourceKind: store.TriggerSourceKindGitHub,
				SourceID:   "github",
				Type:       "push",
			},
			FireAt: time.Now().UTC(),
			BeforeDelivery: func(_ context.Context) error {
				// Simulate real StartTriggerFireDelivery CAS: second call sees marker set -> LeaseLost.
				if calls.Add(1) > 1 {
					return hubfire.ErrFireLeaseLost
				}
				return nil
			},
		}

		out, err := srv.fireActionWithRawError(ctx, req, &messageAction{srv: srv})
		require.NoError(t, err)
		assert.Equal(t, hubfire.FireStatusFired, out.Status, "online message must be delivered when BeforeDelivery runs once")
		assert.Equal(t, int32(1), calls.Load(), "BeforeDelivery must be invoked exactly once")
		assert.Equal(t, int32(1), disp.messageCalls.Load(), "message must be dispatched once")
	})

	t.Run("online target CAS failure returns content-free LeaseLost with 0 side effects", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		ms, srv, disp, agent, auth := newFixture(t, "running")

		var calls atomic.Int32
		req := hubfire.FireRequest{
			ProjectID:  agent.ProjectID,
			ActionType: store.TriggerActionMessage,
			Payload:    `{"agentId":"` + agent.ID + `","message":"hello","offline":"queue"}`,
			Authority:  auth,
			Event: &hubfire.FireEvent{
				ID:         "ev-core-ll",
				ProjectID:  agent.ProjectID,
				SourceKind: store.TriggerSourceKindGitHub,
				SourceID:   "github",
				Type:       "push",
			},
			FireAt: time.Now().UTC(),
			BeforeDelivery: func(_ context.Context) error {
				calls.Add(1)
				return hubfire.ErrFireLeaseLost
			},
		}

		out, err := srv.fireActionWithRawError(ctx, req, &messageAction{srv: srv})
		require.NoError(t, err)
		assert.Equal(t, hubfire.FireStatusLeaseLost, out.Status)
		assert.Empty(t, out.Error, "FireStatusLeaseLost must be content-free")
		assert.Empty(t, out.ResultRef)
		assert.Equal(t, int32(1), calls.Load())
		assert.Equal(t, int32(0), disp.messageCalls.Load())
		assert.Empty(t, ms.messages)
	})
}
