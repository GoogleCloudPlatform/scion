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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpdateAgent_DoesNotClobberRuntimeStatusColumns verifies ptone/scion#9919:
// a stale whole-row UpdateAgent (which passes its state_version CAS because
// UpdateAgentStatus does not bump state_version) persists config/metadata
// edits while leaving every runtime status column untouched.
func TestUpdateAgent_DoesNotClobberRuntimeStatusColumns(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "split-status-preserve")
	a.Phase = string(state.PhaseCreated)
	a.Labels = map[string]string{"v": "1"}
	a.Image = "img:v1"
	require.NoError(t, s.CreateAgent(ctx, a))

	// Reader takes a snapshot before concurrent status updates land.
	stale, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	startVersion := stale.StateVersion

	// Concurrent UpdateAgentStatus writes runtime status fields without bumping state_version.
	ec := 137
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityExecuting),
		ToolName:        "bash",
		ConnectionState: "connected",
		ContainerStatus: "Up 10 seconds",
		RuntimeState:    "running",
		Message:         "executing task",
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:      string(state.PhaseStopped),
		Activity:   string(state.ActivityCrashed),
		ExitCode:   &ec,
		ExitReason: string(state.ExitReasonCrashed),
		Message:    "oom killed",
	}))

	afterStatus, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, startVersion, afterStatus.StateVersion, "UpdateAgentStatus does not bump state_version")
	require.Equal(t, string(state.PhaseStopped), afterStatus.Phase)
	require.Equal(t, string(state.ActivityCrashed), afterStatus.Activity)

	// Stale metadata/config UpdateAgent carries old phase=created, empty activity/message/exit, etc.
	stale.Labels = map[string]string{"v": "2"}
	stale.Image = "img:v2"
	stale.Phase = string(state.PhaseCreated)
	stale.Activity = ""
	stale.ToolName = "stale-tool"
	stale.ConnectionState = "disconnected"
	stale.ContainerStatus = "stale-container"
	stale.RuntimeState = "stale-runtime"
	stale.StalledFromActivity = "thinking"
	stale.ExitCode = nil
	stale.ExitReason = ""
	stale.Message = "stale-msg"
	stale.LastActivityEvent = time.Time{}

	require.NoError(t, s.UpdateAgent(ctx, stale))
	assert.Equal(t, startVersion+1, stale.StateVersion)

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	// Config/metadata edits landed.
	assert.Equal(t, "2", got.Labels["v"])
	assert.Equal(t, "img:v2", got.Image)
	assert.Equal(t, startVersion+1, got.StateVersion)
	// Every runtime status column survived untouched.
	assert.Equal(t, afterStatus.Phase, got.Phase)
	assert.Equal(t, afterStatus.Activity, got.Activity)
	assert.Equal(t, afterStatus.ToolName, got.ToolName)
	assert.Equal(t, afterStatus.ConnectionState, got.ConnectionState)
	assert.Equal(t, afterStatus.ContainerStatus, got.ContainerStatus)
	assert.Equal(t, afterStatus.RuntimeState, got.RuntimeState)
	assert.Equal(t, afterStatus.StalledFromActivity, got.StalledFromActivity)
	assert.Equal(t, afterStatus.ExitCode, got.ExitCode)
	assert.Equal(t, afterStatus.ExitReason, got.ExitReason)
	assert.Equal(t, afterStatus.Message, got.Message)
	assert.True(t, afterStatus.LastActivityEvent.Equal(got.LastActivityEvent), "LastActivityEvent must not be rewound or cleared")
}

// TestUpdateAgentStatus_DoesNotClobberConfigColumns verifies the converse of
// ptone/scion#9919: status writes never alter config, identity, or metadata columns.
func TestUpdateAgentStatus_DoesNotClobberConfigColumns(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "split-config-preserve")
	a.Phase = string(state.PhaseCreated)
	a.Name = "Display Name"
	a.Template = "default"
	a.Image = "img:v1"
	a.Runtime = "docker"
	a.Labels = map[string]string{"env": "prod"}
	a.Annotations = map[string]string{"note": "keep"}
	a.AppliedConfig = &store.AgentAppliedConfig{Profile: "local", Image: "img:v1"}
	require.NoError(t, s.CreateAgent(ctx, a))

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseRunning),
		Activity:        string(state.ActivityThinking),
		ToolName:        "read_file",
		ConnectionState: "connected",
		ContainerStatus: "Up 5 seconds",
		RuntimeState:    "running",
		Message:         "working",
	}))

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, string(state.ActivityThinking), got.Activity)
	assert.Equal(t, "Display Name", got.Name)
	assert.Equal(t, "default", got.Template)
	assert.Equal(t, "img:v1", got.Image)
	assert.Equal(t, "docker", got.Runtime)
	assert.Equal(t, "prod", got.Labels["env"])
	assert.Equal(t, "keep", got.Annotations["note"])
	require.NotNil(t, got.AppliedConfig)
	assert.Equal(t, "local", got.AppliedConfig.Profile)
}

// TestUpdateAgentStatus_InsideWithTxCommitsAndRollsBackAtomically verifies
// that UpdateAgentStatus participates in an ambient WithTx transaction
// alongside UpdateAgent (used by writeReincarnationStep).
func TestUpdateAgentStatus_InsideWithTxCommitsAndRollsBackAtomically(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	proj := &store.Project{ID: api.NewUUID(), Name: "tx-atomic-proj", Slug: "tx-atomic-proj"}
	require.NoError(t, cs.CreateProject(ctx, proj))
	projectID := proj.ID

	a := makeAgent(projectID, "tx-atomic-split")
	a.Phase = string(state.PhaseRunning)
	a.Activity = string(state.ActivityIdle)
	require.NoError(t, cs.CreateAgent(ctx, a))

	// Rollback case: both UpdateAgent and UpdateAgentStatus revert together.
	sentinel := assert.AnError
	err := cs.WithTx(ctx, func(tx store.Store) error {
		cur, err := tx.GetAgent(ctx, a.ID)
		if err != nil {
			return err
		}
		cur.Image = "rolled-back-image"
		if err := tx.UpdateAgent(ctx, cur); err != nil {
			return err
		}
		if err := tx.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:         string(state.PhaseStopping),
			ClearActivity: true,
			Message:       "migrating",
		}); err != nil {
			return err
		}
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)

	got, err := cs.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.NotEqual(t, "rolled-back-image", got.Image)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
	assert.Equal(t, string(state.ActivityIdle), got.Activity)

	// Commit case: both UpdateAgent and UpdateAgentStatus persist together.
	err = cs.WithTx(ctx, func(tx store.Store) error {
		cur, err := tx.GetAgent(ctx, a.ID)
		if err != nil {
			return err
		}
		cur.Image = "committed-image"
		if err := tx.UpdateAgent(ctx, cur); err != nil {
			return err
		}
		return tx.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
			Phase:         string(state.PhaseStopping),
			ClearActivity: true,
			Message:       "migrating",
		})
	})
	require.NoError(t, err)

	got2, err := cs.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "committed-image", got2.Image)
	assert.Equal(t, string(state.PhaseStopping), got2.Phase)
	assert.Equal(t, "", got2.Activity)
	assert.Equal(t, "migrating", got2.Message)
}
