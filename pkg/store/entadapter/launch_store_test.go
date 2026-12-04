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

// This file covers design t1-async-create-v11.md §6 test cases S-1, S-2 and
// S-3 (marked (PG) where noted; the (PG)-only assertions run identically here
// and are additionally exercised against Postgres by the integration build,
// see enttest.NewClient).
package entadapter

import (
	"context"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createLaunchableAgent seeds a fresh "created"-phase agent, ready for
// BeginLaunch.
func createLaunchableAgent(t *testing.T, ctx context.Context, s *AgentStore, projectID, slug string) *store.Agent {
	t.Helper()
	a := makeAgent(projectID, slug)
	a.Phase = "created"
	require.NoError(t, s.CreateAgent(ctx, a))
	return a
}

// setAgentLaunchError backdates a row's launch_error directly through the
// ent client (white-box test setup: UpdateAgent never sets this column from
// the caller's struct, so tests that need a genuine non-empty launch_error
// on the row — e.g. to prove UpdateAgent's T3 clear actually clears
// something — must write it this way, not via a store.Agent field).
func setAgentLaunchError(t *testing.T, ctx context.Context, s *AgentStore, agentID, launchError string) {
	t.Helper()
	uid, err := parseUUID(agentID)
	require.NoError(t, err)
	_, err = s.client.Agent.UpdateOneID(uid).SetLaunchError(launchError).Save(ctx)
	require.NoError(t, err)
}

// --- S-1: bump semantics ---------------------------------------------------

func TestLaunchStore_S1_ProgressWritesDoNotBump(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s1-bump")

	// BeginLaunch itself must not bump.
	preLaunch, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	vPreLaunch := preLaunch.StateVersion

	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	v0 := got.StateVersion
	assert.Equal(t, vPreLaunch, v0, "BeginLaunch must not bump state_version")

	// MarkLaunchAccepted moves phase created -> provisioning, so it bumps
	// state_version to prevent a stale UpdateAgent from rewinding phase
	// (ptone/scion#10606 D4). A repeat acceptance when already provisioning
	// does not change phase and must not bump.
	accepted, err := s.MarkLaunchAccepted(ctx, a.ID, launchID, "instance-1")
	require.NoError(t, err)
	assert.Equal(t, v0+1, accepted.StateVersion, "MarkLaunchAccepted must bump state_version when moving phase created -> provisioning")
	vAccepted := accepted.StateVersion

	acceptedAgain, err := s.MarkLaunchAccepted(ctx, a.ID, launchID, "instance-1")
	require.NoError(t, err)
	assert.Equal(t, vAccepted, acceptedAgain.StateVersion, "repeat MarkLaunchAccepted with no phase change must not bump state_version")

	// A step-only progress report (same phase, empty message): no bump.
	answer, updated, err := s.ApplyLaunchReport(ctx, a.ID, a.RuntimeBrokerID, store.LaunchReport{
		LaunchID: launchID, InstanceID: "instance-1", Seq: 1,
		State: store.LaunchReportStateProgress, Phase: "provisioning", Step: "cloning-repo",
	})
	require.NoError(t, err)
	assert.Equal(t, store.LaunchReportResultApplied, answer.Result)
	assert.Equal(t, vAccepted, updated.StateVersion, "a step-only progress apply without phase/message change must not bump state_version")

	// Terminal apply: bumps.
	answer, updated, err = s.ApplyLaunchReport(ctx, a.ID, a.RuntimeBrokerID, store.LaunchReport{
		LaunchID: launchID, InstanceID: "instance-1", Seq: 2,
		State: store.LaunchReportStateSucceeded,
	})
	require.NoError(t, err)
	assert.Equal(t, store.LaunchReportResultApplied, answer.Result)
	assert.Greater(t, updated.StateVersion, vAccepted, "a terminal apply must bump state_version")

	// EndLaunch on an already-ended launch: no-op, no bump (nothing to end).
	v1 := updated.StateVersion
	require.NoError(t, s.EndLaunch(ctx, a.ID, launchID, store.LaunchEndReasonNotLaunched))
	final, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, v1, final.StateVersion)
}

// TestLaunchStore_S1_EndLaunchActivelyEndingDoesNotBump covers a second
// no-bump case: design §3.3 lists EndLaunch as "NO bump" unconditionally,
// not just in the already-ended no-op case the other S-1 test exercises.
// This proves it for a launch EndLaunch actually transitions from active to
// ended.
func TestLaunchStore_S1_EndLaunchActivelyEndingDoesNotBump(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s1-endlaunch-active")

	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)
	before, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, store.LaunchStateActive, before.LaunchState, "setup: the launch must be active before EndLaunch ends it")

	require.NoError(t, s.EndLaunch(ctx, a.ID, launchID, store.LaunchEndReasonNotLaunched))

	after, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, store.LaunchStateEnded, after.LaunchState, "setup: EndLaunch must have actually ended the (previously active) launch")
	assert.Equal(t, before.StateVersion, after.StateVersion, "EndLaunch must never bump state_version, even when it actively ends a launch")
}

// EndLaunchWithCode ends the launch like EndLaunch and records the code as
// the launch error, without changing the phase or bumping state_version
// (ptone/scion#5283: the dispatcher's failed not_launched cases). EndLaunch
// itself records no code.
// Mutant S1: drop the SetLaunchError in endLaunch.
func TestLaunchStore_EndLaunchWithCode_RecordsCode(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	assert.Equal(t, api.LaunchCodeDispatchFailed, store.LaunchErrorDispatchFailed, "the store code mirrors the API code")

	a := createLaunchableAgent(t, ctx, s, projectID, "endlaunch-code")
	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)
	before, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)

	require.NoError(t, s.EndLaunchWithCode(ctx, a.ID, launchID, store.LaunchEndReasonNotLaunched, store.LaunchErrorDispatchFailed))

	after, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.LaunchStateEnded, after.LaunchState)
	assert.Equal(t, store.LaunchEndReasonNotLaunched, after.LaunchEndReason)
	assert.Equal(t, store.LaunchErrorDispatchFailed, after.LaunchError)
	assert.Equal(t, before.Phase, after.Phase, "the phase is not changed")
	assert.Equal(t, before.StateVersion, after.StateVersion, "no state_version bump, as for EndLaunch")

	plain := createLaunchableAgent(t, ctx, s, projectID, "endlaunch-nocode")
	plainLaunch, err := s.BeginLaunch(ctx, plain.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)
	require.NoError(t, s.EndLaunch(ctx, plain.ID, plainLaunch, store.LaunchEndReasonNotLaunched))
	got, err := s.GetAgent(ctx, plain.ID)
	require.NoError(t, err)
	assert.Equal(t, store.LaunchEndReasonNotLaunched, got.LaunchEndReason)
	assert.Empty(t, got.LaunchError, "EndLaunch records no code")
}

// EndLaunchWithCode on a launch that is no longer the row's active one
// writes nothing, as EndLaunch does.
// Mutant S2: drop the launch ID / active check in endLaunch.
func TestLaunchStore_EndLaunchWithCode_StaleIsNoOp(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	t.Run("other launch id", func(t *testing.T) {
		a := createLaunchableAgent(t, ctx, s, projectID, "endlaunch-code-other")
		_, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
		require.NoError(t, err)

		require.NoError(t, s.EndLaunchWithCode(ctx, a.ID, uuid.NewString(), store.LaunchEndReasonNotLaunched, store.LaunchErrorDispatchFailed))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, store.LaunchStateActive, got.LaunchState)
		assert.Empty(t, got.LaunchError)
	})
	t.Run("already ended", func(t *testing.T) {
		a := createLaunchableAgent(t, ctx, s, projectID, "endlaunch-code-ended")
		launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
		require.NoError(t, err)
		require.NoError(t, s.EndLaunch(ctx, a.ID, launchID, store.LaunchEndReasonNotLaunched))

		require.NoError(t, s.EndLaunchWithCode(ctx, a.ID, launchID, store.LaunchEndReasonNotLaunched, store.LaunchErrorDispatchFailed))

		got, err := s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, store.LaunchEndReasonNotLaunched, got.LaunchEndReason)
		assert.Empty(t, got.LaunchError, "an ended launch is not rewritten")
	})
}

// TestLaunchStore_S1_ReaperReapBumps covers a third bump-rule case: design
// §3.3's bump rule list includes "the reaper" as a bumping writer, alongside
// terminal ApplyLaunchReport applies.
func TestLaunchStore_S1_ReaperReapBumps(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s1-reaper-bump")

	_, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, time.Hour)
	require.NoError(t, err)
	before, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)

	setAgentLaunchDeadline(t, ctx, s, a.ID, time.Now().Add(-time.Second))
	result, err := s.RunLaunchReaperTick(ctx, testReaperParams)
	require.NoError(t, err)
	require.Equal(t, store.ReaperTickCompleted, result.Outcome)
	require.Len(t, result.Reaped, 1)
	assert.Greater(t, result.Reaped[0].StateVersion, before.StateVersion, "a reaper reap must bump state_version")
}

func TestLaunchStore_S1_ConcurrentStaleUpdateAfterTerminalConflicts(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s1-conflict")

	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)

	// A caller loads the row before the terminal write lands.
	stale, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)

	_, _, err = s.ApplyLaunchReport(ctx, a.ID, a.RuntimeBrokerID, store.LaunchReport{
		LaunchID: launchID, InstanceID: "instance-1", State: store.LaunchReportStateSucceeded,
	})
	require.NoError(t, err)

	// The stale writer's state_version no longer matches.
	stale.Message = "stale write"
	err = s.UpdateAgent(ctx, stale)
	assert.ErrorIs(t, err, store.ErrVersionConflict)
}

// --- S-2: UpdateAgent / UpdateAgentStatus running rule ----------------------

func TestLaunchStore_S2_UpdateAgentIgnoresCallerLaunchFields(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s2-ignore")

	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)

	fresh, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, launchID, fresh.LaunchID)
	require.Equal(t, store.LaunchStateActive, fresh.LaunchState)

	// A caller's struct claims the launch is unrelated/ended; UpdateAgent
	// must not let that struct field touch the stored launch_* columns.
	fresh.LaunchState = ""
	fresh.LaunchID = "forged"
	fresh.LaunchError = "forged-error"
	fresh.TaskSummary = "hello"
	require.NoError(t, s.UpdateAgent(ctx, fresh))

	after, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, launchID, after.LaunchID, "UpdateAgent must not let the caller's struct overwrite launch_id")
	assert.Equal(t, store.LaunchStateActive, after.LaunchState, "UpdateAgent must not let the caller's struct overwrite launch_state")
	assert.Equal(t, "", after.LaunchError, "launch_error was already empty and UpdateAgent doesn't touch it")
	assert.Equal(t, "hello", after.TaskSummary)
}

func TestLaunchStore_S2_UpdateAgentIgnoresRunningPhaseAndLaunchFields(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s2-clear-ua")

	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)
	setAgentLaunchError(t, ctx, s, a.ID, "launch_timeout")

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	got.Phase = "running"
	require.NoError(t, s.UpdateAgent(ctx, got))

	after, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.LaunchStateActive, after.LaunchState, "UpdateAgent must not end an active launch")
	assert.Equal(t, launchID, after.LaunchID)
	assert.Equal(t, "launch_timeout", after.LaunchError, "UpdateAgent must not clear launch_error")
}

func TestLaunchStore_S2_RunningEndsActiveLaunchViaUpdateAgentStatus(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s2-end-status")

	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)

	// Same non-vacuous setup as the UpdateAgent case above — give the row a
	// genuine non-empty launch_error first.
	setAgentLaunchError(t, ctx, s, a.ID, "broker_lost")

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))

	after, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.LaunchStateEnded, after.LaunchState)
	assert.Equal(t, store.LaunchEndReasonRunningObserved, after.LaunchEndReason)
	assert.Equal(t, launchID, after.LaunchID)
	assert.Equal(t, "", after.LaunchError, "a running write must clear launch_error (T3)")
}

func TestLaunchStore_S2_RunningOnEndedLaunchLeavesItAlone(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s2-not-launched")

	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)
	require.NoError(t, s.EndLaunch(ctx, a.ID, launchID, store.LaunchEndReasonNotLaunched))

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	// A stale struct that (wrongly) claims the launch is still active must
	// not resurrect it: the write is gated on the ROW's launch_state, not
	// the caller's copy.
	got.LaunchState = store.LaunchStateActive
	got.Phase = "running"
	require.NoError(t, s.UpdateAgent(ctx, got))

	after, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.LaunchStateEnded, after.LaunchState, "an ended launch must stay ended")
	assert.Equal(t, store.LaunchEndReasonNotLaunched, after.LaunchEndReason, "must stay not_launched, not be overwritten to running_observed")
}

// TestLaunchStore_S2_RunningViaUpdateAgentStatusOnEndedOrNoLaunchLeavesItAlone
// is UpdateAgentStatus's counterpart to TestLaunchStore_S2_RunningOnEndedLaunchLeavesItAlone
// above (which only exercises UpdateAgent): design §6 S-2 says writing
// "running" through EITHER method leaves launch_state/launch_end_reason
// unchanged on an already-ended launch, and must not touch them at all on a
// row that never had one.
func TestLaunchStore_S2_RunningViaUpdateAgentStatusOnEndedOrNoLaunchLeavesItAlone(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	// (1) An already-ended launch must stay ended, with its original reason,
	// when phase=running is written via UpdateAgentStatus.
	a := createLaunchableAgent(t, ctx, s, projectID, "s2-status-ended")
	launchID, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)
	require.NoError(t, s.EndLaunch(ctx, a.ID, launchID, store.LaunchEndReasonNotLaunched))

	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))

	afterEnded, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.LaunchStateEnded, afterEnded.LaunchState, "an ended launch must stay ended")
	assert.Equal(t, store.LaunchEndReasonNotLaunched, afterEnded.LaunchEndReason, "must stay not_launched, not be overwritten to running_observed")

	// (2) A row that has never had a launch must stay untouched: writing
	// phase=running via UpdateAgentStatus must not write launch_state='ended'
	// on a feature-off row.
	b := makeAgent(projectID, "s2-status-no-launch")
	b.Phase = "provisioning"
	require.NoError(t, s.CreateAgent(ctx, b))

	require.NoError(t, s.UpdateAgentStatus(ctx, b.ID, store.AgentStatusUpdate{Phase: "running"}))

	afterNoLaunch, err := s.GetAgent(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, "", afterNoLaunch.LaunchState, "a row with no launch must not gain launch_state='ended'")
	assert.Equal(t, "", afterNoLaunch.LaunchEndReason)
}

func TestLaunchStore_S2_BeginLaunchInvalidPhase(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "s2-invalid-phase")
	a.Phase = "running"
	require.NoError(t, s.CreateAgent(ctx, a))

	_, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	assert.ErrorIs(t, err, store.ErrInvalidPhase)
}

// TestLaunchStore_S2_BeginLaunchRejectsNonCreateKind proves BeginLaunch's
// kind must be store.LaunchKindCreate; start and restart go through
// BeginStartLaunch and must be rejected here, not silently accepted and
// stored.
func TestLaunchStore_S2_BeginLaunchRejectsNonCreateKind(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s2-kind-reject")

	_, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindStart, 5*time.Minute)
	assert.ErrorIs(t, err, store.ErrInvalidInput)

	after, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "", after.LaunchID, "a rejected BeginLaunch must not write anything")
}

func TestLaunchStore_S2_RunningEndsActiveLaunchInsideWithTx(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	composite := NewCompositeStore(client)

	projectID := uuid.NewString()
	require.NoError(t, composite.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "test-project-withtx",
		Slug: "test-project-withtx",
	}))

	a := makeAgent(projectID, "s2-withtx")
	a.Phase = "created"
	require.NoError(t, composite.CreateAgent(ctx, a))

	launchID, err := composite.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)

	// A running write via UpdateAgentStatus inside store.WithTx must end the
	// active launch without a nested-transaction error.
	err = composite.WithTx(ctx, func(tx store.Store) error {
		return tx.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"})
	})
	require.NoError(t, err)

	after, err := composite.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.LaunchStateEnded, after.LaunchState)
	assert.Equal(t, store.LaunchEndReasonRunningObserved, after.LaunchEndReason)
	assert.Equal(t, launchID, after.LaunchID)
}

// --- S-3: predicate truth tables --------------------------------------------

func TestLaunchStore_S3_InFlightPredicate(t *testing.T) {
	cases := []struct {
		name        string
		launchState string
		phase       string
		deletedAt   bool
		want        bool
	}{
		{"active+provisioning", store.LaunchStateActive, "provisioning", false, true},
		{"active+created", store.LaunchStateActive, "created", false, true},
		{"active+cloning", store.LaunchStateActive, "cloning", false, true},
		{"active+starting", store.LaunchStateActive, "starting", false, true},
		{"active+running", store.LaunchStateActive, "running", false, false},
		{"active+error", store.LaunchStateActive, "error", false, false},
		{"ended+provisioning", store.LaunchStateEnded, "provisioning", false, false},
		{"active+provisioning+deleted", store.LaunchStateActive, "provisioning", true, false},
		{"empty+provisioning", "", "provisioning", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &store.Agent{LaunchState: tc.launchState, Phase: tc.phase}
			if tc.deletedAt {
				a.DeletedAt = time.Now()
			}
			assert.Equal(t, tc.want, a.IsInFlight())
		})
	}
}

func TestLaunchStore_S3_IncompleteCreatePredicate(t *testing.T) {
	cases := []struct {
		name        string
		kind        string
		phase       string
		launchState string
		launchError string
		deletedAt   bool
		want        bool
	}{
		{"active create wind-down, stopped", store.LaunchKindCreate, "stopped", store.LaunchStateActive, "", false, true},
		{"active create wind-down, error", store.LaunchKindCreate, "error", store.LaunchStateActive, "", false, true},
		{"ended create with error", store.LaunchKindCreate, "error", store.LaunchStateEnded, "launch_timeout", false, true},
		{"ended create with error, stopped phase", store.LaunchKindCreate, "stopped", store.LaunchStateEnded, "launch_stopped", false, true},
		{"ended create, no error: agent ran once", store.LaunchKindCreate, "error", store.LaunchStateEnded, "", false, false},
		{"running phase never matches", store.LaunchKindCreate, "running", store.LaunchStateActive, "launch_timeout", false, false},
		{"provisioning phase never matches", store.LaunchKindCreate, "provisioning", store.LaunchStateActive, "", false, false},
		{"start kind never matches in P1a", store.LaunchKindStart, "error", store.LaunchStateEnded, "launch_timeout", false, false},
		{"deleted row never matches", store.LaunchKindCreate, "error", store.LaunchStateEnded, "launch_timeout", true, false},
		{"suspended wind-down", store.LaunchKindCreate, "suspended", store.LaunchStateActive, "", false, true},
		{"stopping wind-down", store.LaunchKindCreate, "stopping", store.LaunchStateActive, "", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &store.Agent{LaunchKind: tc.kind, Phase: tc.phase, LaunchState: tc.launchState, LaunchError: tc.launchError}
			if tc.deletedAt {
				a.DeletedAt = time.Now()
			}
			assert.Equal(t, tc.want, a.IsIncompleteCreate())
		})
	}
}

// TestLaunchStore_S3_RanOnceNeverMatchesAgain proves the "an agent that ran
// once and was then stopped or errored never matches" rule end to end
// through the real write paths (UpdateAgentStatus's running clear), not just
// the pure predicate function.
func TestLaunchStore_S3_RanOnceNeverMatchesAgain(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := createLaunchableAgent(t, ctx, s, projectID, "s3-ran-once")

	_, err := s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 5*time.Minute)
	require.NoError(t, err)
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running"}))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "stopped"}))

	after, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.False(t, after.IsIncompleteCreate(), "an agent that has run once must never match the incomplete-create predicate again")
}
