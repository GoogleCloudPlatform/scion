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
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPatchAgent_DoesNotClobberConcurrentStatusUpdate verifies ptone/scion#9919
// at the Hub layer: a metadata/config PATCH (via UpdateAgent) never clobbers
// runtime status columns written by UpdateAgentStatus (including sticky
// suspended phase, suspend_reason, activity, message, and exit fields).
func TestPatchAgent_DoesNotClobberConcurrentStatusUpdate(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	_, _, ag := setupOnlineBrokerAgent(t, s, "patch-no-clobber")

	ec := 137
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseStopped),
		Activity:        string(state.ActivityCrashed),
		ExitCode:        &ec,
		ExitReason:      string(state.ExitReasonCrashed),
		ContainerStatus: "Exited (137)",
		Message:         "oom killed",
	}))

	rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+ag.ID, map[string]any{
		"labels":      map[string]string{"team": "infra"},
		"taskSummary": "updated metadata",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got := mustGetAgent(t, s, ag.ID)
	assert.Equal(t, "infra", got.Labels["team"])
	assert.Equal(t, "updated metadata", got.TaskSummary)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)
	assert.Equal(t, string(state.ActivityCrashed), got.Activity)
	require.NotNil(t, got.ExitCode)
	assert.Equal(t, 137, *got.ExitCode)
	assert.Equal(t, string(state.ExitReasonCrashed), got.ExitReason)
	assert.Equal(t, "Exited (137)", got.ContainerStatus)
	assert.Equal(t, "oom killed", got.Message)
}

// TestSyncResumeAfterStart_PreservesEarlyIdleActivity_9859 verifies
// ptone/scion#9859 / #9919: on the synchronous resume path, if the resumed
// container posts its first idle status report before afterStart's post-start
// write runs, afterStart (persistDispatchedConfig + persistDispatchedStatus)
// preserves Activity="idle" and fresh LastActivityEvent so the stall sweep
// never marks the quiet resumed agent STALLED.
func TestSyncResumeAfterStart_PreservesEarlyIdleActivity_9859(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	_, _, ag := setupOnlineBrokerAgent(t, s, "resume-early-idle")

	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonIdle),
	}))
	// Snapshot taken before start (as handleExistingAgent holds).
	existingAgent := mustGetAgent(t, s, ag.ID)

	// beginStartDispatch transitions the row to starting.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:   string(state.PhaseStarting),
		IfPhase: string(state.PhaseSuspended),
	}))

	// Container boots quickly and posts its first idle report BEFORE afterStart runs.
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:    string(state.PhaseRunning),
		Activity: string(state.ActivityIdle),
	}))

	// Now afterStart runs with the stale snapshot, setting Phase=running and empty Activity.
	existingAgent.Phase = string(state.PhaseRunning)
	existingAgent.Activity = ""
	existingAgent.ToolName = ""
	existingAgent.Message = ""
	existingAgent.StalledFromActivity = ""
	existingAgent.ExitReason = ""
	existingAgent.ExitCode = nil
	softDeleted, err := srv.persistDispatchedConfig(ctx, existingAgent)
	require.NoError(t, err)
	require.False(t, softDeleted)
	require.NoError(t, srv.persistDispatchedStatus(ctx, existingAgent, false))

	got := mustGetAgent(t, s, ag.ID)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, string(state.ActivityIdle), got.Activity, "early idle report must not be clobbered to empty")
	assert.False(t, got.LastActivityEvent.IsZero())

	// Even after StallThreshold elapses, an idle agent is never marked STALLED.
	stalled, err := s.MarkStalledAgents(ctx, store.StallCutoffs{
		Activity: time.Now().Add(time.Hour),
		Thinking: time.Now().Add(time.Hour),
	}, time.Now().Add(-2*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, stalled, "quiet resumed agent with preserved idle activity must not be marked STALLED")
}

// TestReincarnationStep_AtomicConfigAndStatus verifies that
// updateReincarnationStep atomically writes reincarnation/config fields via
// UpdateAgent and status fields via UpdateAgentStatus inside one transaction.
func TestReincarnationStep_AtomicConfigAndStatus(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	_, _, ag := setupOnlineBrokerAgent(t, s, "reincarnate-split-step")

	ec := 137
	require.NoError(t, s.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseRunning),
		Activity:   string(state.ActivityWorking),
		ExitCode:   &ec,
		ExitReason: string(state.ExitReasonPreempted),
	}))

	migMsg := "migrating to generation 2"
	written, err := srv.updateReincarnationStep(ctx, ag.ID, reincarnationStepUpdate{
		reincarnationState: store.ReincarnationStateStopping,
		phase:              string(state.PhaseStopping),
		activity:           reincarnateStrPtr(""),
		message:            reincarnateStrPtr(migMsg),
		clearExit:          true,
	}, 3)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStateStopping, written.ReincarnationState)
	assert.Equal(t, string(state.PhaseStopping), written.Phase)
	assert.Equal(t, "", written.Activity)
	assert.Equal(t, migMsg, written.Message)
	assert.Nil(t, written.ExitCode)
	assert.Equal(t, "", written.ExitReason)

	// Completion step clears the migrating message via ClearMessageIf only if unchanged.
	toGen := 2
	completed, err := srv.updateReincarnationStep(ctx, ag.ID, reincarnationStepUpdate{
		reincarnationState:   store.ReincarnationStateNone,
		generation:           &toGen,
		clearMessageIfEquals: migMsg,
	}, 3)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStateNone, completed.ReincarnationState)
	assert.Equal(t, 2, completed.Generation)
	assert.Equal(t, "", completed.Message)
}
