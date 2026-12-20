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

package entadapter

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestPrepareAppDispatch_ReadyAndProjectAndHolds(t *testing.T) {
	ctx := context.Background()
	f := newHoldStoreFixture(t)

	// Starting agent is not yet ready (held with reason "starting").
	prep, err := f.cs.PrepareAppDispatch(ctx, f.agentID, f.projectID)
	require.NoError(t, err)
	assert.True(t, prep.Running)
	assert.True(t, prep.Held)
	assert.False(t, prep.Ready)
	assert.Equal(t, "starting", prep.HoldReason)

	// Transition agent to running with broker assigned.
	brokerID := uuid.NewString()
	require.NoError(t, f.cs.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:   brokerID,
		Name: "broker-app-test",
		Slug: "broker-app-test-" + brokerID[:8],
	}))
	agentUID, err := uuid.Parse(f.agentID)
	require.NoError(t, err)
	_, err = f.client.Agent.UpdateOneID(agentUID).
		SetPhase(string(state.PhaseRunning)).
		SetRuntimeBrokerID(brokerID).
		Save(ctx)
	require.NoError(t, err)

	// Exact project mismatch returns ErrNotFound.
	_, err = f.cs.PrepareAppDispatch(ctx, f.agentID, uuid.NewString())
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Running, ready, unheld agent succeeds.
	prep, err = f.cs.PrepareAppDispatch(ctx, f.agentID, f.projectID)
	require.NoError(t, err)
	assert.True(t, prep.Running)
	assert.True(t, prep.Ready)
	assert.False(t, prep.Held)
	assert.Equal(t, "run-initial", prep.RunID)
	assert.Equal(t, brokerID, prep.RuntimeBrokerID)

	// Governance AgentHold defers app dispatch without mutating anything.
	createdHolds, err := f.cs.CreateAgentHolds(ctx, []*store.AgentHold{{
		AgentID:           f.agentID,
		ProjectID:         f.projectID,
		Cause:             store.AgentHoldCauseOwnerAccessEnded,
		RootPrincipalType: "user",
		RootPrincipalID:   uuid.NewString(),
		Trigger:           store.MembershipLossTriggerMemberRemove,
		ActorKind:         "system",
		ActorID:           "test",
	}})
	require.NoError(t, err)
	require.Equal(t, 1, createdHolds)

	prep, err = f.cs.PrepareAppDispatch(ctx, f.agentID, f.projectID)
	require.NoError(t, err)
	assert.True(t, prep.Running)
	assert.True(t, prep.Held)
	assert.False(t, prep.Ready)
	assert.Equal(t, "governance_hold", prep.HoldReason)

	// Clear governance hold -> ready again.
	_, err = f.client.AgentHold.Update().SetClearedAt(f.now).Save(ctx)
	require.NoError(t, err)
	prep, err = f.cs.PrepareAppDispatch(ctx, f.agentID, f.projectID)
	require.NoError(t, err)
	assert.True(t, prep.Ready)
	assert.False(t, prep.Held)

	// Earlier held chat message gives chat priority and does NOT clear chat markers.
	msg := f.createDispatchedMsg(t, "held chat message", 0)
	held, err := f.cs.HoldMessageAwaitingSession(ctx, store.HoldMessageParams{
		MessageID: msg.ID,
		AgentID:   f.agentID,
		HoldTTL:   5 * time.Minute,
		MaxHeld:   10,
		HoldKind:  store.MessageHoldKindReady,
	})
	require.NoError(t, err)
	require.True(t, held)

	prep, err = f.cs.PrepareAppDispatch(ctx, f.agentID, f.projectID)
	require.NoError(t, err)
	assert.True(t, prep.Held)
	assert.False(t, prep.Ready)
	assert.Equal(t, "held_chat_messages", prep.HoldReason)

	// Verify chat hold marker and message row remain intact.
	hasHold, err := f.cs.HasAgentDeliveryHold(ctx, f.agentID)
	require.NoError(t, err)
	assert.True(t, hasHold)
	gotMsg, err := f.cs.GetMessage(ctx, msg.ID)
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, gotMsg.DispatchState)

	// Active idle-suspend claim reports not running (no wake).
	_, err = f.client.Agent.UpdateOneID(agentUID).
		SetIdleSuspendClaimUntil(f.now.Add(2 * time.Minute)).
		Save(ctx)
	require.NoError(t, err)

	prep, err = f.cs.PrepareAppDispatch(ctx, f.agentID, f.projectID)
	require.NoError(t, err)
	assert.False(t, prep.Running)
	assert.False(t, prep.Ready)
	assert.Equal(t, "idle_suspending", prep.HoldReason)
}
