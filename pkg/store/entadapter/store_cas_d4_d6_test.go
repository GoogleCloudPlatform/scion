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
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression tests for TLA+ store CAS findings D4–D6 (ptone/scion#10606).

// TestD4_MarkLaunchAcceptedBlocksStaleUpdateAgentRewind verifies that
// MarkLaunchAccepted advancing phase created -> provisioning bumps
// state_version so a concurrent UpdateAgent loaded before acceptance gets
// ErrVersionConflict instead of rewinding Phase back to created.
func TestD4_MarkLaunchAcceptedBlocksStaleUpdateAgentRewind(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "d4-accept")

	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)

	// Concurrent editor (e.g. labels/message-mode/home-files) reads before acceptance.
	stale, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, string(state.PhaseCreated), stale.Phase)

	accepted, err := s.MarkLaunchAccepted(ctx, a.ID, launchID, "broker-1")
	require.NoError(t, err)
	require.Equal(t, string(state.PhaseProvisioning), accepted.Phase)
	assert.Equal(t, stale.StateVersion+1, accepted.StateVersion)

	// Stale UpdateAgent must conflict rather than rewind Phase to created.
	stale.Labels = map[string]string{"stale": "yes"}
	err = s.UpdateAgent(ctx, stale)
	assert.ErrorIs(t, err, store.ErrVersionConflict)

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseProvisioning), got.Phase)
	assert.NotContains(t, got.Labels, "stale")
}

// TestD4_ApplyLaunchReportProgressBlocksStaleUpdateAgentRewind verifies that
// ApplyLaunchReport progress transitions of Phase (provisioning -> starting)
// and Message bump state_version so a concurrent stale UpdateAgent gets
// ErrVersionConflict instead of rewinding Phase or clearing Message.
func TestD4_ApplyLaunchReportProgressBlocksStaleUpdateAgentRewind(t *testing.T) {
	t.Run("phase progress", func(t *testing.T) {
		ctx := context.Background()
		s, projectID := newTestAgentStore(t)
		a := createLaunchableAgent(t, ctx, s, projectID, "d4-report-phase")

		launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
		require.NoError(t, err)
		_, err = s.MarkLaunchAccepted(ctx, a.ID, launchID, "broker-1")
		require.NoError(t, err)

		stale, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.Equal(t, string(state.PhaseProvisioning), stale.Phase)

		ans, updated, err := s.ApplyLaunchReport(ctx, a.ID, a.RuntimeBrokerID, store.LaunchReport{
			LaunchID:   launchID,
			InstanceID: "broker-1",
			Seq:        1,
			State:      store.LaunchReportStateProgress,
			Phase:      string(state.PhaseStarting),
			Step:       "starting-container",
		})
		require.NoError(t, err)
		require.Equal(t, store.LaunchReportResultApplied, ans.Result)
		require.True(t, ans.Changed)
		assert.Equal(t, stale.StateVersion+1, updated.StateVersion)

		stale.Labels = map[string]string{"stale": "yes"}
		err = s.UpdateAgent(ctx, stale)
		assert.ErrorIs(t, err, store.ErrVersionConflict)

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStarting), got.Phase)
		assert.NotContains(t, got.Labels, "stale")
	})

	t.Run("message progress", func(t *testing.T) {
		ctx := context.Background()
		s, projectID := newTestAgentStore(t)
		a := createLaunchableAgent(t, ctx, s, projectID, "d4-report-msg")

		launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
		require.NoError(t, err)
		_, err = s.MarkLaunchAccepted(ctx, a.ID, launchID, "broker-1")
		require.NoError(t, err)

		stale, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.Empty(t, stale.Message)

		ans, updated, err := s.ApplyLaunchReport(ctx, a.ID, a.RuntimeBrokerID, store.LaunchReport{
			LaunchID:   launchID,
			InstanceID: "broker-1",
			Seq:        1,
			State:      store.LaunchReportStateProgress,
			Phase:      string(state.PhaseProvisioning),
			Message:    "pulling image",
		})
		require.NoError(t, err)
		require.Equal(t, store.LaunchReportResultApplied, ans.Result)
		require.True(t, ans.Changed)
		assert.Equal(t, stale.StateVersion+1, updated.StateVersion)

		stale.Labels = map[string]string{"stale": "yes"}
		err = s.UpdateAgent(ctx, stale)
		assert.ErrorIs(t, err, store.ErrVersionConflict)

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "pulling image", got.Message)
		assert.NotContains(t, got.Labels, "stale")
	})
}

// TestD4_UpdateAgentCannotRewindUpdateAgentStatusLaunchProgress verifies that
// even when UpdateAgentStatus advances launch phase without bumping
// state_version (created -> provisioning -> starting -> running), a concurrent
// stale UpdateAgent carrying an earlier pre-running phase is rejected with
// ErrVersionConflict and leaves both Phase and Message intact.
func TestD4_UpdateAgentCannotRewindUpdateAgentStatusLaunchProgress(t *testing.T) {
	cases := []struct {
		name         string
		initialPhase state.Phase
		advanceTo    state.Phase
	}{
		{"created to provisioning", state.PhaseCreated, state.PhaseProvisioning},
		{"created to cloning", state.PhaseCreated, state.PhaseCloning},
		{"created to starting", state.PhaseCreated, state.PhaseStarting},
		{"created to running", state.PhaseCreated, state.PhaseRunning},
		{"provisioning to cloning", state.PhaseProvisioning, state.PhaseCloning},
		{"provisioning to starting", state.PhaseProvisioning, state.PhaseStarting},
		{"cloning to starting", state.PhaseCloning, state.PhaseStarting},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, projectID := newTestAgentStore(t)
			a := makeAgent(projectID, "d4-status-"+string(tc.initialPhase)+"-"+string(tc.advanceTo))
			a.Phase = string(tc.initialPhase)
			require.NoError(t, s.CreateAgent(ctx, a))

			stale, err := s.GetAgent(ctx, a.ID)
			require.NoError(t, err)

			require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
				Phase:   string(tc.advanceTo),
				Message: "progressing",
			}))

			stale.Labels = map[string]string{"stale": "yes"}
			err = s.UpdateAgent(ctx, stale)
			assert.ErrorIs(t, err, store.ErrVersionConflict)

			got, err := s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, string(tc.advanceTo), got.Phase)
			assert.Equal(t, "progressing", got.Message)
			assert.NotContains(t, got.Labels, "stale")
		})
	}
}

// TestD5_ClaimAgentReincarnationRefusesDeletedOrDeleteHeld verifies that
// ClaimAgentReincarnation refuses soft-deleted agents and agents held by a
// delete (deleting with live lease, finalizing with live or expired lease, or
// capture-held) with ErrDeleteInProgress, while still allowing claims on
// expired-lease deleting or failed-delete rows (matching ClaimAgentStart).
func TestD5_ClaimAgentReincarnationRefusesDeletedOrDeleteHeld(t *testing.T) {
	now := time.Now()
	liveLease := now.Add(5 * time.Minute)
	expiredLease := now.Add(-5 * time.Minute)
	strPtr := func(s string) *string { return &s }

	cases := []struct {
		name      string
		fields    store.DeletionFields
		wantAllow bool
	}{
		{
			name:      "soft-deleted",
			fields:    store.DeletionFields{DeletedAt: &now},
			wantAllow: false,
		},
		{
			name:      "deleting with live lease",
			fields:    store.DeletionFields{State: strPtr(store.DeletionStateDeleting), LeaseAt: &liveLease},
			wantAllow: false,
		},
		{
			name:      "finalizing with live lease",
			fields:    store.DeletionFields{State: strPtr(store.DeletionStateFinalizing), LeaseAt: &liveLease},
			wantAllow: false,
		},
		{
			name:      "finalizing with expired lease",
			fields:    store.DeletionFields{State: strPtr(store.DeletionStateFinalizing), LeaseAt: &expiredLease},
			wantAllow: false,
		},
		{
			name:      "held for capture",
			fields:    store.DeletionFields{State: strPtr(store.DeletionStateHeld)},
			wantAllow: false,
		},
		{
			name:      "deleting with expired lease",
			fields:    store.DeletionFields{State: strPtr(store.DeletionStateDeleting), LeaseAt: &expiredLease},
			wantAllow: true,
		},
		{
			name:      "failed deletion",
			fields:    store.DeletionFields{State: strPtr(store.DeletionStateFailed)},
			wantAllow: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, projectID := newTestAgentStore(t)
			a := makeAgent(projectID, "d5-"+tc.name)
			a.Phase = string(state.PhaseStopped)
			require.NoError(t, s.CreateAgent(ctx, a))

			// Capture pre-delete version too, to verify stale-version racing a
			// delete also surfaces ErrDeleteInProgress rather than claiming.
			preDelete, err := s.GetAgent(ctx, a.ID)
			require.NoError(t, err)

			n, err := s.UpdateAgentDeletion(ctx, a.ID, store.DeletionPredicate{}, tc.fields)
			require.NoError(t, err)
			require.Equal(t, 1, n)

			// Read directly via ent client so soft-deleted rows are visible too.
			entRow, err := s.client.Agent.Get(ctx, uuid.MustParse(a.ID))
			require.NoError(t, err)
			curVersion := entRow.StateVersion

			at := now.Truncate(time.Second)
			if !tc.wantAllow {
				// Matching current state_version must still be refused.
				_, err = s.ClaimAgentReincarnation(ctx, a.ID, curVersion, at)
				assert.ErrorIs(t, err, store.ErrDeleteInProgress)

				// Pre-delete stale state_version must also surface ErrDeleteInProgress.
				_, err = s.ClaimAgentReincarnation(ctx, a.ID, preDelete.StateVersion, at)
				assert.ErrorIs(t, err, store.ErrDeleteInProgress)

				after, err := s.client.Agent.Get(ctx, uuid.MustParse(a.ID))
				require.NoError(t, err)
				assert.Equal(t, store.ReincarnationStateNone, after.ReincarnationState)
				assert.Equal(t, curVersion, after.StateVersion)
			} else {
				v, err := s.ClaimAgentReincarnation(ctx, a.ID, curVersion, at)
				require.NoError(t, err)
				assert.Equal(t, curVersion+1, v)

				after, err := s.client.Agent.Get(ctx, uuid.MustParse(a.ID))
				require.NoError(t, err)
				assert.Equal(t, store.ReincarnationStatePending, after.ReincarnationState)
			}
		})
	}
}

// TestD6_UpdateAgentReincarnationSnapshotsNeverRewindsUpdatedAt verifies that
// when a concurrent update advances updated_at between UpdateAgentReincarnationSnapshots'
// read and its conditional UPDATE, the snapshot write returns (false, nil),
// does not overwrite snapshots, and never rewinds updated_at — keeping an
// active reincarnation from looking stale to ListStaleNonTerminalAgentReincarnations.
func TestD6_UpdateAgentReincarnationSnapshotsNeverRewindsUpdatedAt(t *testing.T) {
	ctx := context.Background()
	s := newTestAgentReincarnationStore(t)

	rec := &store.AgentReincarnation{
		AgentID:               "agent-d6",
		FromGeneration:        1,
		ToGeneration:          2,
		State:                 store.AgentReincarnationStatePending,
		PreviousAppliedConfig: &store.AgentAppliedConfig{Image: "old", Env: map[string]string{"SECRET": "1"}},
		NewAppliedConfig:      &store.AgentAppliedConfig{Image: "new", Env: map[string]string{"KEEP": "2"}},
	}
	require.NoError(t, s.CreateAgentReincarnation(ctx, rec))

	// Pin updated_at to an older instant so the concurrent advancement is
	// clearly separated and testable against ListStaleNonTerminalAgentReincarnations.
	oldTime := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	newTime := time.Now().UTC().Truncate(time.Microsecond)
	cutoff := oldTime.Add(5 * time.Minute)

	_, err := s.client.AgentReincarnation.UpdateOneID(uuid.MustParse(rec.ID)).
		SetUpdatedAt(oldTime).
		Save(ctx)
	require.NoError(t, err)

	// Inject a concurrent update that advances updated_at while keeping the
	// same state ("pending") right between Get and Update.
	hookCalled := false
	reincarnationSnapshotRaceHook = func() {
		hookCalled = true
		_, hookErr := s.client.AgentReincarnation.UpdateOneID(uuid.MustParse(rec.ID)).
			SetUpdatedAt(newTime).
			Save(ctx)
		require.NoError(t, hookErr)
	}
	defer func() { reincarnationSnapshotRaceHook = nil }()

	rewritten := &store.AgentReincarnation{
		ID:                    rec.ID,
		PreviousAppliedConfig: &store.AgentAppliedConfig{Image: "old", Env: map[string]string{}},
	}
	ok, err := s.UpdateAgentReincarnationSnapshots(ctx, rewritten, store.AgentReincarnationStatePending)
	require.NoError(t, err)
	require.True(t, hookCalled, "precondition: race hook must have fired")
	assert.False(t, ok, "concurrent updated_at advancement must cause snapshot CAS to return false")

	got, err := s.GetAgentReincarnation(ctx, rec.ID)
	require.NoError(t, err)
	assert.True(t, got.UpdatedAt.Equal(newTime),
		"updated_at must not move backwards: got %v, want %v", got.UpdatedAt, newTime)
	assert.Equal(t, map[string]string{"SECRET": "1"}, got.PreviousAppliedConfig.Env,
		"failed snapshot CAS must not overwrite snapshots")

	// The active reincarnation must NOT appear stale after the failed snapshot write.
	stale, err := s.ListStaleNonTerminalAgentReincarnations(ctx, cutoff)
	require.NoError(t, err)
	assert.Empty(t, stale, "active reincarnation must not be reaped as stale")
}
