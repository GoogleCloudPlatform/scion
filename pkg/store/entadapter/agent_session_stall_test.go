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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestUpdateAgentStatus_SessionStartStallDroppedWhenSessionConfirmed(t *testing.T) {
	ctx := context.Background()
	s, projID := newTestAgentStore(t)

	ag := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "toctou-agent",
		Name:      "toctou-agent",
		ProjectID: projID,
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityInitializing),
		Message:   "Agent started",
		LastSeen:  time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))

	// Concurrent SessionStart confirms the session on the row.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:          string(state.PhaseRunning),
		Activity:       string(state.ActivityWorking),
		Message:        "Session started",
		ConfirmSession: true,
	}))

	confirmed, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	require.NotNil(t, confirmed.SessionConfirmedAt)
	assert.Equal(t, string(state.ActivityWorking), confirmed.Activity)

	// A racing Hub-authored session-start stall write must be dropped inside
	// the locked UpdateAgentStatus transaction.
	reason := "session_start_timeout"
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:               string(state.PhaseRunning),
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &reason,
		Message:             "late timeout detail",
	}))

	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityWorking), got.Activity, "confirmed session must not be overwritten by stalled")
	assert.Empty(t, got.StalledFromActivity)
	assert.Nil(t, got.StallReason)
	assert.Equal(t, "Session started", got.Message)
	assert.NotNil(t, got.SessionConfirmedAt)
}

func TestUpdateAgentStatus_StopModeSuspendClearsSessionConfirmed_NativePreserves(t *testing.T) {
	ctx := context.Background()
	s, projID := newTestAgentStore(t)

	ag := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "suspend-mode-agent",
		Name:      "suspend-mode-agent",
		ProjectID: projID,
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityInitializing),
		LastSeen:  time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))

	// Confirm session.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:          string(state.PhaseRunning),
		Activity:       string(state.ActivityWorking),
		Message:        "Session started",
		ConfirmSession: true,
	}))

	// 1. Native Suspender suspend (ClearSessionConfirmed == false) preserves SessionConfirmedAt across suspend -> starting.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStarting),
	}))
	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.NotNil(t, got.SessionConfirmedAt, "native suspend/restore must preserve SessionConfirmedAt")

	// 2. Stop-mode suspend (ClearSessionConfirmed == true) clears SessionConfirmedAt so a resumed container can stall if SessionStart never arrives.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:                 string(state.PhaseSuspended),
		SuspendReason:         string(state.SuspendReasonIdle),
		ClearSessionConfirmed: true,
	}))
	got, err = s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Nil(t, got.SessionConfirmedAt, "stop-mode suspend must clear SessionConfirmedAt")

	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseStarting),
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityInitializing),
		Message:  "Agent started",
	}))
	reason := "session_start_timeout"
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:               string(state.PhaseRunning),
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &reason,
		Message:             "Sign in required",
	}))
	got, err = s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityStalled), got.Activity)
	assert.Equal(t, string(state.ActivityInitializing), got.StalledFromActivity)
	require.NotNil(t, got.StallReason)
	assert.Equal(t, reason, *got.StallReason)
}

func TestUpdateAgentStatus_SessionStartStallDroppedWhenNotInitializing(t *testing.T) {
	ctx := context.Background()
	s, projID := newTestAgentStore(t)

	ag := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "not-init-agent",
		Name:      "not-init-agent",
		ProjectID: projID,
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityWorking),
		Message:   "Harness started",
		LastSeen:  time.Now().UTC(),
	}
	require.NoError(t, s.CreateAgent(ctx, ag))

	// Even when SessionConfirmedAt is nil, a Hub-authored session-start stall
	// must be dropped inside the locked transaction if current.Activity is no
	// longer initializing.
	reason := "session_start_timeout"
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:               string(state.PhaseRunning),
		Activity:            string(state.ActivityStalled),
		StalledFromActivity: string(state.ActivityInitializing),
		StallReason:         &reason,
		Message:             "stale timeout",
	}))

	got, err := s.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.ActivityWorking), got.Activity, "non-initializing row must not be overwritten by session-start stall")
	assert.Empty(t, got.StalledFromActivity)
	assert.Nil(t, got.StallReason)
	assert.Equal(t, "Harness started", got.Message)
}
