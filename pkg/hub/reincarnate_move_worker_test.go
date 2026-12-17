//go:build !no_sqlite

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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// prepareMoveWorkerFixture gives the fixture agent a run on the source, a
// broker reservation there and an exposed port, as a running agent has.
func prepareMoveWorkerFixture(t *testing.T, f *moveFixture) {
	t.Helper()
	ctx := context.Background()
	_, err := f.s.SetAgentRunID(ctx, f.agent.ID, "run-src", nil)
	require.NoError(t, err)
	reserveBrokerSlot(t, f.s, f.src, f.agent.ID)
	require.NoError(t, f.s.UpdateAgentExposedPorts(ctx, f.agent.ID, []store.ExposedPort{{Port: 8080, Label: "web", Mode: "http"}}))
	// The target's start records its own run and placement, as a real
	// start (and its report) would.
	f.disp.runStore = f.s
	f.disp.startPlacement = api.WorkspacePlacementLocal
}

// waitForMoveSourceCleanup waits until a settled move (completed or
// failed) has recorded its source cleanup outcome, and returns the record.
// On a timeout it names the reincarnation and the last record it read.
func waitForMoveSourceCleanup(t *testing.T, s store.Store, reincarnationID string) *store.AgentReincarnation {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, err := s.GetAgentReincarnation(context.Background(), reincarnationID)
		if err == nil && r.SourceCleanup != "" {
			return r
		}
		if time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("timed out waiting for the source cleanup outcome of reincarnation %s: last read failed: %v", reincarnationID, err)
			}
			t.Fatalf("timed out waiting for the source cleanup outcome of reincarnation %s: last record state %q, error %q",
				reincarnationID, r.State, r.Error)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitForMoveSettled is waitForReincarnationSettled for a move: it also
// waits for the record's source cleanup outcome. On the completed and
// failed-with-rollback paths that outcome is the worker's last write
// (cleanUpMoveSource after a completed move; reconcileFailedMove after a
// failed one, which records it only after ensureBrokerReservationOn has
// put the source reservation back, a no-op when the rollback already did).
// On the ambiguous-start path it is written before the record fails, and
// the reconcile that follows writes nothing because the agent stays on the
// target. A test that counts reservations as soon as the record and agent
// row settle would otherwise read the count before the reservation is back
// on the source. A record that is not a move
// (no source broker) returns at once.
func waitForMoveSettled(t *testing.T, s store.Store, agentID string) *store.AgentReincarnation {
	t.Helper()
	r := waitForReincarnationSettled(t, s, agentID)
	if r.SourceBrokerID == "" {
		return r
	}
	return waitForMoveSourceCleanup(t, s, r.ID)
}

// startMove sends a real move as the agent itself and waits for the worker,
// up to its last write (waitForMoveSettled).
func startMove(t *testing.T, f *moveFixture) (*store.AgentReincarnation, *store.Agent) {
	t.Helper()
	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "moving on", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, f.src.ID, resp.SourceBrokerID)
	assert.Equal(t, f.dst.ID, resp.TargetBrokerID)
	r := waitForMoveSettled(t, f.s, f.agent.ID)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	return r, a
}

// A completed move: the agent runs on the target with the next
// generation, provisioned there with the expected workspace and started
// with the preamble; the reservation moved to the target; the source's
// exposed ports are cleared and its local state removed (sourceCleanup
// done) with a localOnly delete aimed at the source's run.
func TestReincarnateMove_CompletesOnTarget(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)

	r, a := startMove(t, f)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
	assert.Equal(t, f.src.ID, r.SourceBrokerID)
	assert.Equal(t, f.dst.ID, r.TargetBrokerID)
	assert.Equal(t, store.SourceCleanupDone, r.SourceCleanup)

	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID)
	assert.Equal(t, 2, a.Generation)
	assert.Empty(t, a.ExposedPorts, "the source's exposed ports are cleared")

	provisions, deletes, starts := f.disp.moveSnapshot()
	assert.Equal(t, []string{f.dst.ID + "|agent-dir"}, provisions)
	assert.Equal(t, []string{f.dst.ID}, starts)
	assert.Equal(t, []string{f.src.ID + "|run-src"}, deletes, "only the source's run is cleaned up, localOnly")
	f.disp.mu.Lock()
	assert.Equal(t, 1, f.disp.stopCalls)
	assert.Zero(t, f.disp.reprovisionCalls, "a move provisions fresh on the target, never reprovisions")
	require.NotNil(t, f.disp.lastStartResume)
	assert.False(t, *f.disp.lastStartResume)
	assert.Contains(t, f.disp.lastStartTask, "moving on", "the handoff reaches the new generation")
	f.disp.mu.Unlock()

	// Release before reserve: the slot is counted against the target only.
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.src.ID))
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.dst.ID))
}

// A move goes through the same worker: it clears the previous run's exit
// code and reason when it begins (ptone/scion#5282). The reason here is a
// disruption recorded while the source pod still ran.
func TestReincarnateMove_ClearsPreviousRunExitFields(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	recordPreviousRunExit(t, f.s, f.agent.ID, "running", "preempted", 143)
	obs := observeExitFieldsAtStop(t, f.s, f.disp, f.agent.ID)

	r, a := startMove(t, f)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
	obs.assertCleared(t)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID)
	assert.Empty(t, a.ExitReason, "the moved agent does not carry the previous run's exit reason")
	assert.Nil(t, a.ExitCode, "the moved agent does not carry the previous run's exit code")
}

// A failed source cleanup is recorded and never fails the move.
func TestReincarnateMove_SourceCleanupFailureRecorded(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.disp.localOnlyDeleteErr = map[string]error{f.src.ID: errors.New("source broker offline")}

	r, a := startMove(t, f)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID)
	assert.True(t, strings.HasPrefix(r.SourceCleanup, "failed:"), "sourceCleanup = %q", r.SourceCleanup)
	assert.Contains(t, r.SourceCleanup, "source broker offline")
}

// assertRolledBackToSource checks a failed move left the agent stopped on
// the source exactly as before: broker, runtime, placement (A12) and
// applied config restored, the reservation back on the source, and the
// target's state removed with a localOnly delete.
func assertRolledBackToSource(t *testing.T, f *moveFixture, r *store.AgentReincarnation, a *store.Agent) {
	t.Helper()
	require.Equal(t, store.AgentReincarnationStateFailed, r.State)
	// The failed move's reconcile (reservation, skipped cleanup) runs just
	// after the agent row settles; wait for its last write. A no-op after
	// startMove, which already waited; the callers that settle with
	// waitForReincarnationSettled directly (RollbackPerStep, the
	// session-user and image moves) need it.
	r = waitForMoveSourceCleanup(t, f.s, r.ID)
	assert.Equal(t, f.src.ID, a.RuntimeBrokerID, "the agent stays on the source")
	assert.Equal(t, "kubernetes", a.Runtime, "the source runtime is restored")
	assert.Equal(t, api.WorkspacePlacementExport, a.WorkspacePlacement, "placement reflects the source after rollback")
	assert.Equal(t, 1, a.Generation)
	require.NotNil(t, a.AppliedConfig)
	assert.Equal(t, "old-image:v1", a.AppliedConfig.Image, "the previous applied config is restored")
	assert.Equal(t, store.ReincarnationStateFailed, a.ReincarnationState)
	assert.Equal(t, "run-src", a.RunID, "the source's run is restored")

	_, deletes, _ := f.disp.moveSnapshot()
	require.NotEmpty(t, deletes)
	assert.True(t, strings.HasPrefix(deletes[0], f.dst.ID+"|"), "the target's state is removed: %q", deletes)
	for _, d := range deletes {
		assert.False(t, strings.HasPrefix(d, f.src.ID+"|"), "the source is never cleaned up after a failed move: %q", deletes)
	}
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "the reservation is back on the source")
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.dst.ID))
	assert.Equal(t, sourceCleanupSkippedInterrupted, r.SourceCleanup)
}

// A9: the target finds no workspace on its mount (409 on the move's
// provision), so the move rolls back and the agent is never started.
func TestReincarnateMove_TargetWorkspaceMissingRollsBack(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.disp.moveProvisionErr = errors.New("broker returned 409: the agent's workspace is not on this broker's NFS export")

	r, a := startMove(t, f)
	assertRolledBackToSource(t, f, r, a)
	assert.Contains(t, r.Error, "workspace is not on this broker's NFS export")
	_, _, starts := f.disp.moveSnapshot()
	assert.Empty(t, starts, "the agent is not started anywhere")
}

// A start on the target that definitely left no container rolls back too,
// restoring the run and placement the target's start recorded.
func TestReincarnateMove_TargetStartFailureRollsBack(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.disp.startErr = fmt.Errorf("start refused by broker: %w", errStartRequestNotSent)
	before, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)

	r, a := startMove(t, f)
	assertRolledBackToSource(t, f, r, a)
	assert.Contains(t, r.Error, "start failed")
	// The rollback restores the recovery config on the source: the new
	// handoff behind the recovery addendum (ptone/scion#5511). The
	// record's PreviousAppliedConfig keeps the generation N Task.
	require.NotEmpty(t, r.Handoff)
	assert.Equal(t, reincarnationRecoveryTask(r.ToGeneration, r.Handoff, store.AgentReincarnationStateStarting), a.AppliedConfig.Task)
	require.NotNil(t, r.PreviousAppliedConfig)
	assert.Equal(t, before.AppliedConfig.Task, r.PreviousAppliedConfig.Task, "the record's PreviousAppliedConfig is not changed")
}

// A user moving an agent to a flat broker that does not yet serve the project
// is refused with 422 (runtime_broker_not_linked) rather than auto-linking.
func TestReincarnateMove_UserMoveLinksTargetProvider(t *testing.T) {
	f := setupMoveFixture(t, false, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	prepareMoveWorkerFixture(t, f)

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.agent.ID+"/reincarnate",
		ReincarnateAgentRequest{TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeRuntimeBrokerNotLinked)
	_, err := f.s.GetProjectProvider(context.Background(), f.project.ID, f.dst.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// A self-move to a broker not serving the project is refused with 409 on
// a real request too: no record, no provider link, nothing dispatched.
func TestReincarnateMove_SelfMoveRealToNonServingRefused(t *testing.T) {
	f := setupMoveFixture(t, false, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	count := f.agentCount(t)
	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	_, err := f.s.GetProjectProvider(context.Background(), f.project.ID, f.dst.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "no provider link")
	f.assertNoMoveSideEffects(t, count)
	provisions, deletes, starts := f.disp.moveSnapshot()
	assert.Empty(t, provisions)
	assert.Empty(t, deletes)
	assert.Empty(t, starts)
}

// A passthrough agent's real self-move is refused with 403.
func TestReincarnateMove_SelfMoveRealPassthroughRefused(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	ctx := context.Background()
	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	a.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModePassthrough}
	require.NoError(t, f.s.UpdateAgent(ctx, a))
	f.agent = a
	count := f.agentCount(t)

	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	_, msg, _ := decodeMoveRefusal(t, rec)
	assert.Equal(t, "this agent cannot move itself; ask a user to move you", msg)
	f.assertNoMoveSideEffects(t, count)
}

// moveBrokerQuota: when the target has no room, the error is returned and
// the source reservation is kept.
func TestMoveBrokerQuota_TargetFullKeepsSource(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	setBrokerAgentCeiling(t, f.s, 1)
	reserveBrokerSlot(t, f.s, f.src, f.agent.ID)
	reserveBrokerSlot(t, f.s, f.dst, tid("occupant"))

	err := f.srv.moveBrokerQuota(context.Background(), f.agent, &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID})
	require.Error(t, err)
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "the source reservation is kept")
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.dst.ID), "only the occupant")
}

// The worker re-checks eligibility before its first side effect, on fresh
// records, and returns the agent it validated: a target that stopped
// advertising AgentMove, or a clone-per-agent agent no longer on
// Kubernetes, is refused.
func TestRecheckMoveEligibility_RefusesChangedFacts(t *testing.T) {
	mv := func(f *moveFixture) *reincarnationMove {
		return &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID, ProjectID: f.project.ID, SelfMove: true, AgentDirWorkspace: true}
	}
	t.Run("eligible returns the validated agent", func(t *testing.T) {
		f := setupMoveFixture(t, true, nil)
		a, err := f.srv.recheckMoveEligibility(context.Background(), f.agent.ID, mv(f))
		require.NoError(t, err)
		require.NotNil(t, a)
		assert.Equal(t, f.agent.ID, a.ID)
		assert.Equal(t, f.src.ID, a.RuntimeBrokerID)
	})
	t.Run("target lost AgentMove", func(t *testing.T) {
		f := setupMoveFixture(t, true, nil)
		f.dst.Capabilities = &store.BrokerCapabilities{Reprovision: true}
		require.NoError(t, f.s.UpdateRuntimeBroker(context.Background(), f.dst))
		_, err := f.srv.recheckMoveEligibility(context.Background(), f.agent.ID, mv(f))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not support agent move")
	})
	t.Run("clone-per-agent agent no longer on kubernetes", func(t *testing.T) {
		f := setupMoveFixture(t, true, nil)
		ctx := context.Background()
		a, err := f.s.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		a.Runtime = "docker"
		require.NoError(t, f.s.UpdateAgent(ctx, a))
		_, err = f.srv.recheckMoveEligibility(ctx, f.agent.ID, mv(f))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "only on Kubernetes")
	})
}

// A4: an empty-per-agent agent with placement export on the same export
// may move (its own agent directory is expected on the target); one whose
// placement is local keeps the 400.
func TestReincarnateMove_EmptyPerAgent(t *testing.T) {
	makeEmptyPerAgent := func(t *testing.T, f *moveFixture) {
		t.Helper()
		ctx := context.Background()
		p, err := f.s.GetProject(ctx, f.project.ID)
		require.NoError(t, err)
		p.GitRemote = ""
		if p.Labels == nil {
			p.Labels = map[string]string{}
		}
		p.Labels[store.LabelWorkspaceMode] = string(store.SharingModeEmptyPerAgent)
		require.NoError(t, f.s.UpdateProject(ctx, p))
		require.True(t, p.IsEmptyPerAgent())
		a, err := f.s.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		a.AppliedConfig.GitClone = nil
		a.AppliedConfig.Workspace = ""
		require.NoError(t, f.s.UpdateAgent(ctx, a))
		f.agent = a
	}

	t.Run("placement export moves", func(t *testing.T) {
		f := setupMoveFixture(t, true, nil)
		makeEmptyPerAgent(t, f)
		prepareMoveWorkerFixture(t, f)
		r, a := startMove(t, f)
		require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
		assert.Equal(t, f.dst.ID, a.RuntimeBrokerID)
		provisions, _, _ := f.disp.moveSnapshot()
		assert.Equal(t, []string{f.dst.ID + "|agent-dir"}, provisions)
	})
	t.Run("different export identity keeps the 400", func(t *testing.T) {
		f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) {
			dst.WorkspaceStorage.NFS.ExportID = "0a0a0a0a-0000-4000-8000-000000000000"
		})
		setServerExperimentDefault(t, f.srv, experiments.AgentMoveBundle, false)
		makeEmptyPerAgent(t, f)
		count := f.agentCount(t)
		rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		_, msg, v := decodeMoveRefusal(t, rec)
		assert.Contains(t, msg, "empty-per-agent")
		assertVerdictFailedAt(t, v, moveCheckWorkspaceMode)
		f.assertNoMoveSideEffects(t, count)
	})
	t.Run("placement local keeps the 400", func(t *testing.T) {
		f := setupMoveFixture(t, true, nil)
		setServerExperimentDefault(t, f.srv, experiments.AgentMoveBundle, false)
		makeEmptyPerAgent(t, f)
		require.NoError(t, f.s.SetAgentWorkspacePlacement(context.Background(), f.agent.ID, api.WorkspacePlacementLocal))
		count := f.agentCount(t)
		rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		_, msg, v := decodeMoveRefusal(t, rec)
		assert.Contains(t, msg, "empty-per-agent")
		assertVerdictFailedAt(t, v, moveCheckWorkspaceMode)
		f.assertNoMoveSideEffects(t, count)
	})
}

// A self-move never links a provider, even should its target not serve the
// project by the time the worker runs (defense in depth behind the A8
// check).
func TestLinkMoveTargetProvider_SelfMoveNeverLinks(t *testing.T) {
	f := setupMoveFixture(t, false, nil)
	ctx := context.Background()
	mv := &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID, ProjectID: f.project.ID, SelfMove: true}
	require.NoError(t, f.srv.linkMoveTargetProvider(ctx, mv))
	_, err := f.s.GetProjectProvider(ctx, f.project.ID, f.dst.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "a self-move must not link the target")

	mv.SelfMove = false
	err = f.srv.linkMoveTargetProvider(ctx, mv)
	require.Error(t, err)
	assert.Contains(t, err.Error(), ErrCodeRuntimeBrokerNotLinked)
	_, err = f.s.GetProjectProvider(ctx, f.project.ID, f.dst.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "flat targets must not be auto-linked on move")
}

func TestLinkMoveTargetProvider_BrokerPolicyRefusesUnmanaged(t *testing.T) {
	t.Run("unmanaged target refused under policy", func(t *testing.T) {
		f := setupMoveFixture(t, false, func(dst *store.RuntimeBroker) {
			dst.CreatedBy = "move-user-owner"
			dst.AdminManaged = false
			dst.AutoProvide = false
		})
		replaceBrokerRuntimeTarget(t, f.s, f.dst.ID, nil)
		ctx := context.Background()
		setAttachBrokerPolicyState(t, f.srv, f.s, true, true)
		logs := captureBrokerPolicyWarnLogs(t)

		mv := &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID, ProjectID: f.project.ID}
		err := f.srv.linkMoveTargetProvider(ctx, mv)
		require.Error(t, err)
		assert.Contains(t, err.Error(), brokerPolicyOpMove+" refused")
		assert.Contains(t, err.Error(), brokerPolicySettingKey)
		assert.Contains(t, err.Error(), f.dst.Name)
		_, pErr := f.s.GetProjectProvider(ctx, f.project.ID, f.dst.ID)
		assert.ErrorIs(t, pErr, store.ErrNotFound, "no provider row may be created when policy refuses")
		assert.Contains(t, logs.String(), "reason="+brokerPolicyDenialReason)
		assert.Contains(t, logs.String(), "action="+brokerPolicyOpMove)
	})

	t.Run("managed embedded and auto-provide targets allowed under policy", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(b *store.RuntimeBroker)
		}{
			{"admin_managed", func(b *store.RuntimeBroker) {
				b.CreatedBy = "move-user-owner"
				b.AdminManaged = true
				b.AutoProvide = false
			}},
			{"embedded", func(b *store.RuntimeBroker) {
				b.CreatedBy = ""
				b.AdminManaged = false
				b.AutoProvide = false
			}},
			{"auto_provide", func(b *store.RuntimeBroker) {
				b.CreatedBy = "move-user-owner"
				b.AdminManaged = false
				b.AutoProvide = true
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setupMoveFixture(t, false, tc.setup)
				replaceBrokerRuntimeTarget(t, f.s, f.dst.ID, nil)
				ctx := context.Background()
				setAttachBrokerPolicyState(t, f.srv, f.s, true, true)

				mv := &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID, ProjectID: f.project.ID}
				require.NoError(t, f.srv.linkMoveTargetProvider(ctx, mv))
				p, err := f.s.GetProjectProvider(ctx, f.project.ID, f.dst.ID)
				require.NoError(t, err)
				assert.Equal(t, "agent-move", p.LinkedBy)
			})
		}
	})

	t.Run("policy off or experiment off allows unmanaged target", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			expOn    bool
			policyOn bool
		}{
			{"experiment on policy off", true, false},
			{"experiment off policy on", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setupMoveFixture(t, false, func(dst *store.RuntimeBroker) {
					dst.CreatedBy = "move-user-owner"
					dst.AdminManaged = false
					dst.AutoProvide = false
				})
				replaceBrokerRuntimeTarget(t, f.s, f.dst.ID, nil)
				ctx := context.Background()
				setAttachBrokerPolicyState(t, f.srv, f.s, tc.expOn, tc.policyOn)

				mv := &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID, ProjectID: f.project.ID}
				require.NoError(t, f.srv.linkMoveTargetProvider(ctx, mv))
				p, err := f.s.GetProjectProvider(ctx, f.project.ID, f.dst.ID)
				require.NoError(t, err)
				assert.Equal(t, "agent-move", p.LinkedBy)
			})
		}
	})
}

// The worker re-checks eligibility before its first side effect: when the
// facts changed after the request was accepted (here the target stopped
// advertising AgentMove), the move fails from pending without stopping or
// touching the agent anywhere.
func TestReincarnationWorker_MoveRecheckFailsBeforeAnySideEffect(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	ctx := context.Background()

	f.dst.Capabilities = &store.BrokerCapabilities{Reprovision: true}
	require.NoError(t, f.s.UpdateRuntimeBroker(ctx, f.dst))
	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	a.ReincarnationState = store.ReincarnationStatePending
	require.NoError(t, f.s.UpdateAgent(ctx, a))
	rec := &store.AgentReincarnation{
		AgentID: a.ID, FromGeneration: 1, ToGeneration: 2, State: store.AgentReincarnationStatePending,
		PreviousAppliedConfig: a.AppliedConfig, SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID,
	}
	require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))
	fresh := *a.AppliedConfig
	mv := &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID, ProjectID: f.project.ID, SelfMove: true, AgentDirWorkspace: true}

	f.srv.runReincarnationWorker(ctx, a.ID, rec.ID, a.AppliedConfig, &fresh, "h", time.Now(), "", &ReincarnationPlan{}, 2, a.DeletionClaim, mv, nil)

	got, err := f.s.GetAgentReincarnation(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, store.AgentReincarnationStateFailed, got.State)
	assert.Contains(t, got.Error, "does not support agent move")
	f.disp.mu.Lock()
	assert.Zero(t, f.disp.stopCalls, "nothing is stopped")
	f.disp.mu.Unlock()
	provisions, deletes, starts := f.disp.moveSnapshot()
	assert.Empty(t, provisions)
	assert.Empty(t, deletes)
	assert.Empty(t, starts)
	after, err := f.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, f.src.ID, after.RuntimeBrokerID)
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID))
	// A pending-site failure restores the recovery config too
	// (ptone/scion#5511).
	require.NotNil(t, after.AppliedConfig)
	assert.Equal(t, reincarnationRecoveryTask(2, "h", store.AgentReincarnationStatePending), after.AppliedConfig.Task)
}

// R-1: an ambiguous start on the target (a container may be running there)
// is not rolled back, even when the target can't be cleaned up: the agent
// stays assigned to the target at gen N+1 with its reservation there, the
// source is left alone, and the record fails with the source cleanup
// skipped.
func TestReincarnateMove_AmbiguousStartStaysOnTarget(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.disp.startErr = errors.New("context deadline exceeded")
	f.disp.localOnlyDeleteErr = map[string]error{f.dst.ID: errors.New("target unreachable")}

	r, a := startMove(t, f)
	require.Equal(t, store.AgentReincarnationStateFailed, r.State)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID, "the agent stays on the target")
	assert.Equal(t, sourceCleanupSkippedAmbiguousStart, r.SourceCleanup)
	_, deletes, _ := f.disp.moveSnapshot()
	assert.Empty(t, deletes, "nothing is deleted on either broker")
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.src.ID))
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.dst.ID), "the reservation stays with the agent")
}

// moveFaultStore injects failures into the steps of a move.
type moveFaultStore struct {
	store.Store
	// failUpdate, when it returns an error for the row about to be
	// written, fails that UpdateAgent.
	failUpdate func(a *store.Agent) error
	// failSetPin, when it returns an error for the placement transition,
	// fails SetAgentPinnedRuntimeTarget.
	failSetPin func(agentID string, expected, next store.PinnedPlacement) error
	// failAdvance, when it returns handled, answers that record advance.
	failAdvance    func(rec *store.AgentReincarnation, expect string) (ok bool, err error, handled bool)
	addProviderErr error
}

func (m *moveFaultStore) UpdateAgent(ctx context.Context, a *store.Agent) error {
	if m.failUpdate != nil {
		if err := m.failUpdate(a); err != nil {
			return err
		}
	}
	return m.Store.UpdateAgent(ctx, a)
}

func (m *moveFaultStore) SetAgentPinnedRuntimeTarget(ctx context.Context, agentID string, expected, next store.PinnedPlacement) (*store.Agent, error) {
	if m.failSetPin != nil {
		if err := m.failSetPin(agentID, expected, next); err != nil {
			return nil, err
		}
	}
	return m.Store.SetAgentPinnedRuntimeTarget(ctx, agentID, expected, next)
}

func (m *moveFaultStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return m.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&moveFaultStore{
			Store:          tx,
			failUpdate:     m.failUpdate,
			failSetPin:     m.failSetPin,
			failAdvance:    m.failAdvance,
			addProviderErr: m.addProviderErr,
		})
	})
}

func (m *moveFaultStore) TryAdvanceAgentReincarnation(ctx context.Context, rec *store.AgentReincarnation, expect string, olderThan time.Time) (bool, error) {
	if m.failAdvance != nil {
		if ok, err, handled := m.failAdvance(rec, expect); handled {
			return ok, err
		}
	}
	return m.Store.TryAdvanceAgentReincarnation(ctx, rec, expect, olderThan)
}

func (m *moveFaultStore) AddProjectProvider(ctx context.Context, p *store.ProjectProvider) error {
	if m.addProviderErr != nil {
		return m.addProviderErr
	}
	return m.Store.AddProjectProvider(ctx, p)
}

// R-4: every failing step after the target assignment rolls back to the
// source.
func TestReincarnateMove_RollbackPerStep(t *testing.T) {
	boom := errors.New("injected failure")
	cases := []struct {
		name     string
		provider bool // dst already serves the project
		user     bool // a user moves the agent (so the target may be linked)
		inject   func(m *moveFaultStore, f *moveFixture)
		wantErr  string
		// fromState is the step the rollback fails out of, which the
		// restored recovery Task names (ptone/scion#5511).
		fromState string
	}{
		{name: "provisioning write fails", provider: true, inject: func(m *moveFaultStore, f *moveFixture) {
			m.failUpdate = func(a *store.Agent) error {
				if a.ReincarnationState == store.ReincarnationStateProvisioning {
					return boom
				}
				return nil
			}
		}, wantErr: "failed to persist new applied config", fromState: store.AgentReincarnationStateProvisioning},
		{name: "advance to starting fails", provider: true, inject: func(m *moveFaultStore, _ *moveFixture) {
			m.failAdvance = func(rec *store.AgentReincarnation, _ string) (bool, error, bool) {
				if rec.State == store.AgentReincarnationStateStarting {
					return false, boom, true
				}
				return false, nil, false
			}
		}, wantErr: "failed to advance record to starting", fromState: store.AgentReincarnationStateProvisioning},
		{name: "starting write fails", provider: true, inject: func(m *moveFaultStore, _ *moveFixture) {
			m.failUpdate = func(a *store.Agent) error {
				if a.ReincarnationState == store.ReincarnationStateStarting {
					return boom
				}
				return nil
			}
		}, wantErr: "failed to record starting state", fromState: store.AgentReincarnationStateStarting},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var f *moveFixture
			if tc.user {
				f = setupMoveFixture(t, false, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
			} else {
				f = setupMoveFixture(t, tc.provider, nil)
			}
			prepareMoveWorkerFixture(t, f)
			m := &moveFaultStore{Store: f.s}
			tc.inject(m, f)
			f.srv.store = m

			if tc.user {
				rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.agent.ID+"/reincarnate", ReincarnateAgentRequest{TargetBroker: f.dst.ID})
				require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			} else {
				rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
				require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			}
			r := waitForReincarnationSettled(t, f.s, f.agent.ID)
			a, err := f.s.GetAgent(context.Background(), f.agent.ID)
			require.NoError(t, err)
			assertRolledBackToSource(t, f, r, a)
			assert.Contains(t, r.Error, tc.wantErr)
			_, _, starts := f.disp.moveSnapshot()
			assert.Empty(t, starts, "the agent is not started")
			// The rollback restores the recovery config on the source, or
			// previous unchanged when the request carried no handoff
			// (ptone/scion#5511). The record's PreviousAppliedConfig is not
			// changed.
			require.NotNil(t, r.PreviousAppliedConfig)
			want := r.PreviousAppliedConfig.Task
			if r.Handoff != "" {
				want = reincarnationRecoveryTask(r.ToGeneration, r.Handoff, tc.fromState)
			}
			assert.Equal(t, want, a.AppliedConfig.Task)
			assert.NotContains(t, r.PreviousAppliedConfig.Task, "[SCION RECOVERY HANDOFF]")
		})
	}
}

// R-3: the reservation moves only once the worker owns the provisioning
// step, so a failure to advance there leaves it on the source.
func TestReincarnateMove_ProvisioningAdvanceFailureKeepsReservation(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.srv.store = &moveFaultStore{Store: f.s, failAdvance: func(rec *store.AgentReincarnation, _ string) (bool, error, bool) {
		if rec.State == store.AgentReincarnationStateProvisioning {
			return false, errors.New("injected failure"), true
		}
		return false, nil, false
	}}
	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	r := waitForReincarnationSettled(t, f.s, f.agent.ID)
	require.Equal(t, store.AgentReincarnationStateFailed, r.State)
	waitForMoveSourceCleanup(t, f.s, r.ID)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, f.src.ID, a.RuntimeBrokerID)
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID))
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.dst.ID))
}

// Deviation 5 / MH1: when the completion CAS is lost, the source is never
// cleaned up (the source delete happens only after the CAS is won).
func TestReincarnateMove_CompletionCASLostSkipsSourceCleanup(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.srv.store = &moveFaultStore{Store: f.s, failAdvance: func(rec *store.AgentReincarnation, _ string) (bool, error, bool) {
		if rec.State == store.AgentReincarnationStateCompleted {
			return false, nil, true
		}
		return false, nil, false
	}}
	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool {
		_, _, starts := f.disp.moveSnapshot()
		return len(starts) == 1
	}, 5*time.Second, 5*time.Millisecond)
	// The worker returns right after losing the CAS; give it a moment to
	// prove it sends nothing more.
	time.Sleep(200 * time.Millisecond)
	_, deletes, _ := f.disp.moveSnapshot()
	assert.Empty(t, deletes, "no source delete without the completion CAS")
}

// MH2: an agent re-assigned to another broker between the 202 and the
// worker is not moved; the worker fails it from pending before any side
// effect.
func TestReincarnationWorker_MoveRefusesReassignedAgent(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	ctx := context.Background()
	other := f.addMoveBroker(t, tid("move-other-"+t.Name()), "move-other", "move-other-"+tidSlugSafe(t.Name()), true)

	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	a.RuntimeBrokerID = other.ID
	a.ReincarnationState = store.ReincarnationStatePending
	require.NoError(t, f.s.UpdateAgent(ctx, a))
	rec := &store.AgentReincarnation{
		AgentID: a.ID, FromGeneration: 1, ToGeneration: 2, State: store.AgentReincarnationStatePending,
		PreviousAppliedConfig: a.AppliedConfig, SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID,
	}
	require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))
	fresh := *a.AppliedConfig
	mv := &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID, ProjectID: f.project.ID, SelfMove: true, AgentDirWorkspace: true}

	f.srv.runReincarnationWorker(ctx, a.ID, rec.ID, a.AppliedConfig, &fresh, "h", time.Now(), "", &ReincarnationPlan{}, 2, a.DeletionClaim, mv, nil)

	got, err := f.s.GetAgentReincarnation(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, store.AgentReincarnationStateFailed, got.State)
	assert.Contains(t, got.Error, "no longer on broker")
	f.disp.mu.Lock()
	assert.Zero(t, f.disp.stopCalls)
	f.disp.mu.Unlock()
	after, err := f.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, other.ID, after.RuntimeBrokerID)
}

// N-1: an agent with no run ID on the source is not cleaned up there.
func TestCleanUpMoveSource_SkipsWithoutRunID(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	ctx := context.Background()
	rec := &store.AgentReincarnation{AgentID: f.agent.ID, FromGeneration: 1, ToGeneration: 2,
		State: store.AgentReincarnationStateCompleted, SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID}
	require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))
	src := withBroker(f.agent, f.src.ID)
	src.RunID = ""

	f.srv.cleanUpMoveSource(ctx, f.disp, rec.ID, src)
	got, err := f.s.GetAgentReincarnation(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, sourceCleanupSkippedNoRunID, got.SourceCleanup)
	_, deletes, _ := f.disp.moveSnapshot()
	assert.Empty(t, deletes)
}

// F-2: when the stale sweep fails a move's record, a move interrupted in
// provisioning rolls back to the source broker (with its reservation), while a
// move interrupted in starting stays on the target (with its reservation); both
// record source cleanup as skipped:interrupted.
func TestSweepFailedMove_ReconcilesReservation(t *testing.T) {
	cases := []struct {
		name         string
		recState     string
		agentBroker  func(f *moveFixture) string
		wantBroker   func(f *moveFixture) string
		wantOnTarget bool
	}{
		{
			name:         "provisioning on source",
			recState:     store.AgentReincarnationStateProvisioning,
			agentBroker:  func(f *moveFixture) string { return f.src.ID },
			wantBroker:   func(f *moveFixture) string { return f.src.ID },
			wantOnTarget: false,
		},
		{
			name:         "provisioning on target rolls back to source",
			recState:     store.AgentReincarnationStateProvisioning,
			agentBroker:  func(f *moveFixture) string { return f.dst.ID },
			wantBroker:   func(f *moveFixture) string { return f.src.ID },
			wantOnTarget: false,
		},
		{
			name:         "starting on target stays on target",
			recState:     store.AgentReincarnationStateStarting,
			agentBroker:  func(f *moveFixture) string { return f.dst.ID },
			wantBroker:   func(f *moveFixture) string { return f.dst.ID },
			wantOnTarget: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupMoveFixture(t, true, nil)
			ctx := context.Background()
			a, err := f.s.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)
			// Interrupted after the reservation moved to the target.
			reserveBrokerSlot(t, f.s, f.dst, a.ID)
			if tc.agentBroker(f) == f.dst.ID {
				a, err = f.s.SetAgentPinnedRuntimeTarget(ctx, a.ID, a.Placement(), store.PinnedPlacement{
					RuntimeBrokerID:   f.dst.ID,
					RuntimeTargetID:   f.dst.RuntimeTarget.ID,
					RuntimeTargetType: f.dst.RuntimeTarget.Type,
				})
				require.NoError(t, err)
			}
			a.ReincarnationState = tc.recState
			require.NoError(t, f.s.UpdateAgent(ctx, a))
			rec := &store.AgentReincarnation{
				AgentID: a.ID, FromGeneration: 1, ToGeneration: 2, State: tc.recState,
				PreviousAppliedConfig: a.AppliedConfig, SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID,
			}
			require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))

			_, err = f.srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
			require.NoError(t, err)

			got, err := f.s.GetAgentReincarnation(ctx, rec.ID)
			require.NoError(t, err)
			require.Equal(t, store.AgentReincarnationStateFailed, got.State)
			assert.Equal(t, sourceCleanupSkippedInterrupted, got.SourceCleanup)

			gotAgent, err := f.s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantBroker(f), gotAgent.RuntimeBrokerID)
			if tc.wantOnTarget {
				assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.dst.ID), "the reservation stays with the agent on the target")
				assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.src.ID))
			} else {
				assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "the reservation moves back to the source")
				assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.dst.ID))
			}
		})
	}
}

// R2-1: when the provisioning advance is lost (another owner took the
// record, no error), the worker returns before moving the reservation, so
// it stays on the source with the agent (no failure path or reconcile runs
// to repair it).
func TestReincarnateMove_ProvisioningAdvanceLostKeepsReservation(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.srv.store = &moveFaultStore{Store: f.s, failAdvance: func(rec *store.AgentReincarnation, _ string) (bool, error, bool) {
		if rec.State == store.AgentReincarnationStateProvisioning {
			return false, nil, true
		}
		return false, nil, false
	}}
	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool {
		f.disp.mu.Lock()
		defer f.disp.mu.Unlock()
		return f.disp.stopCalls == 1
	}, 5*time.Second, 5*time.Millisecond)
	// The worker returns right after losing the advance; give it a moment
	// to prove it moves nothing.
	time.Sleep(300 * time.Millisecond)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, f.src.ID, a.RuntimeBrokerID)
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID))
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.dst.ID))
}

// runMoveWorkerDirect drives the worker synchronously for a pending move
// record of the fixture agent.
func runMoveWorkerDirect(t *testing.T, f *moveFixture, mv *reincarnationMove) *store.AgentReincarnation {
	t.Helper()
	ctx := context.Background()
	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	a.ReincarnationState = store.ReincarnationStatePending
	require.NoError(t, f.s.UpdateAgent(ctx, a))
	rec := &store.AgentReincarnation{
		AgentID: a.ID, FromGeneration: 1, ToGeneration: 2, State: store.AgentReincarnationStatePending,
		PreviousAppliedConfig: a.AppliedConfig, SourceBrokerID: mv.SourceBrokerID, TargetBrokerID: mv.TargetBrokerID,
	}
	require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))
	fresh := *a.AppliedConfig
	f.srv.runReincarnationWorker(ctx, a.ID, rec.ID, a.AppliedConfig, &fresh, "h", time.Now(), "", &ReincarnationPlan{}, 2, a.DeletionClaim, mv, nil)
	got, err := f.s.GetAgentReincarnation(ctx, rec.ID)
	require.NoError(t, err)
	return got
}

// R2-2 (MX3): a self-move whose target stopped serving the project after
// the request is refused by the worker before anything is stopped.
func TestReincarnationWorker_SelfMoveTargetNoLongerServingRefused(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	require.NoError(t, f.s.RemoveProjectProvider(context.Background(), f.project.ID, f.dst.ID))

	got := runMoveWorkerDirect(t, f, &reincarnationMove{SourceBrokerID: f.src.ID, TargetBrokerID: f.dst.ID,
		ProjectID: f.project.ID, SelfMove: true, AgentDirWorkspace: true})
	assert.Equal(t, store.AgentReincarnationStateFailed, got.State)
	assert.Contains(t, got.Error, "does not serve this project")
	f.disp.mu.Lock()
	assert.Zero(t, f.disp.stopCalls, "nothing is stopped")
	f.disp.mu.Unlock()
}

// R2-2 (MX1): the worker carries the self-move flag: a self-move whose
// target stops serving the project after the re-check never links it.
func TestReincarnateMove_SelfMoveNeverLinksInWorker(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	ctx := context.Background()
	f.disp.stopHook = func() {
		_ = f.s.RemoveProjectProvider(ctx, f.project.ID, f.dst.ID)
	}

	_, _ = startMove(t, f)
	_, err := f.s.GetProjectProvider(ctx, f.project.ID, f.dst.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "a self-move must never link the target")
}

// N2-1: when another owner (the stale sweep) already failed the record,
// the worker's failure path neither rolls the agent back nor deletes on
// the target: only the CAS winner rolls back.
func TestReincarnateMove_RecordAlreadyFailedSkipsRollback(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.disp.moveProvisionErr = errors.New("broker returned 409")
	f.srv.store = &moveFaultStore{Store: f.s, failAdvance: func(rec *store.AgentReincarnation, _ string) (bool, error, bool) {
		if rec.State == store.AgentReincarnationStateFailed {
			return false, nil, true // the sweep won
		}
		return false, nil, false
	}}
	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool {
		provisions, _, _ := f.disp.moveSnapshot()
		return len(provisions) == 1
	}, 5*time.Second, 5*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	_, deletes, _ := f.disp.moveSnapshot()
	assert.Empty(t, deletes, "no target delete without winning the record")
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID, "the agent row is not rolled back")
	assert.NotEqual(t, store.ReincarnationStateFailed, a.ReincarnationState, "the agent row is not written")
}

// N2-3 (MX4): when the rollback cannot restore the assignment, the
// reservation stays on the target with the agent.
func TestReincarnateMove_RollbackAssignmentRestoreFailureKeepsReservation(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.disp.moveProvisionErr = errors.New("broker returned 409")
	f.srv.store = &moveFaultStore{Store: f.s, failSetPin: func(_ string, _, next store.PinnedPlacement) error {
		// The rollback's placement restore back to the source.
		if next.RuntimeBrokerID == f.src.ID {
			return errors.New("injected failure")
		}
		return nil
	}}
	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	r := waitForReincarnationSettled(t, f.s, f.agent.ID)
	require.Equal(t, store.AgentReincarnationStateFailed, r.State)
	waitForMoveSourceCleanup(t, f.s, r.ID)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID, "the assignment could not be restored")
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.dst.ID), "the reservation stays with the agent")
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.src.ID))
}

// N3-1: a definitive start failure leaves the target's run on the row; when
// the rollback then cannot restore the assignment, the row keeps the
// target's run with the target (the source's run is restored only after the
// assignment), so later deletes address the run that exists there.
func TestReincarnateMove_RollbackAssignmentRestoreFailureKeepsTargetRun(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.disp.startErr = fmt.Errorf("start refused by broker: %w", errStartRequestNotSent)
	f.srv.store = &moveFaultStore{Store: f.s, failSetPin: func(_ string, _, next store.PinnedPlacement) error {
		// The rollback's placement restore back to the source.
		if next.RuntimeBrokerID == f.src.ID {
			return errors.New("injected failure")
		}
		return nil
	}}
	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	r := waitForReincarnationSettled(t, f.s, f.agent.ID)
	require.Equal(t, store.AgentReincarnationStateFailed, r.State)
	waitForMoveSourceCleanup(t, f.s, r.ID)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID, "the assignment could not be restored")
	assert.NotEqual(t, "run-src", a.RunID, "the target's run stays with the target")
	assert.NotEmpty(t, a.RunID)
}

// moveBySessionUser runs a real (non-self) move of the fixture agent by a
// session user holding agent.lifecycle and agent delegation in the project,
// and returns that user and the settled record. role, when set, is a --role
// patch (the user then also holds agent.update). The agent starts with an
// edge delegated by someone else (returned as old).
func moveBySessionUser(t *testing.T, f *moveFixture, role AgentRole) (*store.User, *store.DelegationEdge, *store.AgentReincarnation) {
	t.Helper()
	old := seedAgentEdge(t, f.s, tid("delegator"), f.agent)
	user := newReincarnateAuthzUser(t, f.s, tidSlugSafe(t.Name()))
	grantAgentLifecycleAtProject(t, f.s, user.ID, f.project.ID)
	grantAgentDelegationAtProject(t, f.s, user.ID, f.project.ID)
	if role != "" {
		grantPermissionViaRoleBinding(t, f.s, user.ID, "agent.update", store.RoleScopeProject, f.project.ID)
	}
	id := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "web")

	rec := httptest.NewRecorder()
	f.srv.handleReincarnateAgent(rec, reincarnateRequest(t, f.agent.ID, id, ReincarnateAgentRequest{Handoff: "h", TargetBroker: f.dst.ID, Role: string(role)}), f.agent.ID)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	r := waitForReincarnationSettled(t, f.s, f.agent.ID)
	return user, old, r
}

// assertEdgeReRecordedTo asserts the agent's single active delegation edge
// was re-recorded (replacing old) with user as delegator.
func assertEdgeReRecordedTo(t *testing.T, f *moveFixture, user *store.User, old *store.DelegationEdge) {
	t.Helper()
	edges, err := f.s.GetDelegationEdgesForDelegate(context.Background(), store.DelegationPrincipalAgent, f.agent.ID)
	require.NoError(t, err)
	require.Len(t, edges, 1)
	assert.NotEqual(t, old.ID, edges[0].ID, "the edge is re-recorded")
	assert.Equal(t, store.DelegationPrincipalUser, edges[0].DelegatorType)
	assert.Equal(t, user.ID, edges[0].DelegatorID)
	assertReincarnateReplacedEdge(t, f.s, f.agent.ID, old.ID)
}

// A move by a session user that changes the role re-records the agent's
// authority to that user, in the same claim transaction as a plain
// reincarnation.
func TestReincarnateMove_SessionUserReRecordsEdge(t *testing.T) {
	f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	prepareMoveWorkerFixture(t, f)

	user, old, r := moveBySessionUser(t, f, AgentRoleReadOnly)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID)
	assertEdgeReRecordedTo(t, f, user, old)
}

// A rolled-back move that changed the role restores the agent's prior
// delegation edge atomically with the reverted configuration
// (ptone/scion#3502).
func TestReincarnateMove_SessionUserRollbackRestoresPriorEdge(t *testing.T) {
	f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	prepareMoveWorkerFixture(t, f)
	f.disp.moveProvisionErr = errors.New("broker returned 409")

	_, old, r := moveBySessionUser(t, f, AgentRoleReadOnly)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assertRolledBackToSource(t, f, r, a)
	assertEdgeRestoredToPrior(t, f.s, f.agent.ID, r.ID, old, store.EdgeDeactivationReincarnateFailed)
}

// A move by another principal that keeps the role keeps the agent's edge,
// as a plain reincarnation does (ptone/scion#3762): planReincarnateMove and
// startReincarnation take the same authority.
func TestReincarnateMove_NonSelfMoveKeepsEdge(t *testing.T) {
	f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	prepareMoveWorkerFixture(t, f)

	_, old, r := moveBySessionUser(t, f, "")
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID, "the agent moved")
	edges, err := f.s.GetDelegationEdgesForDelegate(context.Background(), store.DelegationPrincipalAgent, f.agent.ID)
	require.NoError(t, err)
	require.Len(t, edges, 1)
	assertEdgeKept(t, f.s, f.agent.ID, old, edges[0])
}

// Merge-review Nit-1: rollback reverts to the source run without settling
// it: the runs listed before the move keep their entries in PreviousRunIDs
// (a settling CAS would clear them), so a later delete still names them.
func TestReincarnateMove_RollbackKeepsPreviousRunIDs(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	prepareMoveWorkerFixture(t, f)
	f.disp.startErr = fmt.Errorf("start refused by broker: %w", errStartRequestNotSent)

	r, a := startMove(t, f)
	assertRolledBackToSource(t, f, r, a)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "run-src", a.RunID)
	assert.Contains(t, a.PreviousRunIDs, "run-src", "the revert leaves the listed runs in place")
}

// Merge-review Nit-2: the authority check runs before the move target is
// resolved, so a requester who cannot delegate gets 403 for an unknown or
// ambiguous target alike, never the target's 404 or 409.
func TestReincarnateMove_AuthorityRefusedBeforeTargetResolution(t *testing.T) {
	f := setupMoveFixture(t, true, nil)
	f.addMoveBroker(t, tid("amb-1-"+t.Name()), "amb-twin", "amb-twin-1-"+tidSlugSafe(t.Name()), true)
	f.addMoveBroker(t, tid("amb-2-"+t.Name()), "amb-twin", "amb-twin-2-"+tidSlugSafe(t.Name()), true)
	user := newReincarnateAuthzUser(t, f.s, tidSlugSafe(t.Name()))
	grantAgentLifecycleAtProject(t, f.s, user.ID, f.project.ID) // lifecycle, but no delegation
	id := NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "web")
	count := f.agentCount(t)

	for _, target := range []string{"no-such-broker", "amb-twin"} {
		for _, dryRun := range []bool{true, false} {
			rec := httptest.NewRecorder()
			f.srv.handleReincarnateAgent(rec, reincarnateRequest(t, f.agent.ID, id, ReincarnateAgentRequest{Handoff: "h", DryRun: dryRun, TargetBroker: target}), f.agent.ID)
			assert.Equal(t, http.StatusForbidden, rec.Code, "target %q dryRun=%t: %s", target, dryRun, rec.Body.String())
		}
	}
	f.assertNoMoveSideEffects(t, count)
}

// A patch combines with a move: the patched config is what the agent is
// provisioned with on the target, and the plan reports the patch.
func TestReincarnateMove_PatchAppliedOnTarget(t *testing.T) {
	f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	prepareMoveWorkerFixture(t, f)

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.agent.ID+"/reincarnate",
		ReincarnateAgentRequest{TargetBroker: f.dst.ID, Image: "patched-image:v2"})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Contains(t, resp.Plan.Patched, "image")
	r := waitForReincarnationSettled(t, f.s, f.agent.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, f.dst.ID, a.RuntimeBrokerID)
	require.NotNil(t, a.AppliedConfig)
	assert.Equal(t, "patched-image:v2", a.AppliedConfig.Image)
}

// Patch validation runs in the handler, before the move's first side
// effect: an invalid patch on a move is refused with nothing stopped or
// recorded.
func TestReincarnateMove_InvalidPatchRefusedBeforeStop(t *testing.T) {
	f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	prepareMoveWorkerFixture(t, f)
	count := f.agentCount(t)

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.agent.ID+"/reincarnate",
		ReincarnateAgentRequest{TargetBroker: f.dst.ID, Role: "not-a-role"})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	f.assertNoMoveSideEffects(t, count)
	provisions, deletes, starts := f.disp.moveSnapshot()
	assert.Empty(t, provisions)
	assert.Empty(t, deletes)
	assert.Empty(t, starts)
}

// A patched move that rolls back restores the pre-patch config on the
// source.
func TestReincarnateMove_PatchedMoveRollbackRestoresPrePatchConfig(t *testing.T) {
	f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	prepareMoveWorkerFixture(t, f)
	f.disp.moveProvisionErr = errors.New("broker returned 409")

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+f.agent.ID+"/reincarnate",
		ReincarnateAgentRequest{TargetBroker: f.dst.ID, Image: "patched-image:v2"})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	r := waitForReincarnationSettled(t, f.s, f.agent.ID)
	a, err := f.s.GetAgent(context.Background(), f.agent.ID)
	require.NoError(t, err)
	assertRolledBackToSource(t, f, r, a) // includes Image == old-image:v1
}

// makePassthroughAgent gives the fixture agent a GCP passthrough identity.
func makePassthroughAgent(t *testing.T, f *moveFixture) {
	t.Helper()
	ctx := context.Background()
	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	a.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModePassthrough}
	require.NoError(t, f.s.UpdateAgent(ctx, a))
	f.agent = a
}

// Patch-merge Nit 1: the move's access checks judge the patched config. A
// passthrough agent refused at the target's passthrough gate passes once
// the same request patches in a service account (assign mode).
func TestReincarnateMove_ServiceAccountPatchReplacesPassthroughForMoveChecks(t *testing.T) {
	f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
	makePassthroughAgent(t, f)
	sa := patchTestSA(t, f.s, f.project.ID, true, "someone")

	rec := reincarnateAsDev(t, f.srv, f.agent.ID, ReincarnateAgentRequest{DryRun: true, TargetBroker: f.dst.ID})
	require.Equal(t, http.StatusForbidden, rec.Code, "precondition: the passthrough gate refuses the move: %s", rec.Body.String())
	_, _, v := decodeMoveRefusal(t, rec)
	assertVerdictFailedAt(t, v, moveCheckAccess)

	rec = reincarnateAsDev(t, f.srv, f.agent.ID, ReincarnateAgentRequest{DryRun: true, TargetBroker: f.dst.ID, ServiceAccount: sa.ID})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.MoveVerdict)
	assert.True(t, resp.MoveVerdict.Eligible)
	assert.Contains(t, resp.Plan.Patched, "serviceAccount")
}

// Patch-merge Nit 2: the patch gates run on moves too, before anything is
// stopped or recorded, dry run or not: --role above the project maximum
// and a --service-account the project cannot use are refused.
func TestReincarnateMove_PatchGatesRunOnMoves(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T, f *moveFixture) ReincarnateAgentRequest
		status   int
		contains string
	}{
		{name: "role above the project maximum", setup: func(t *testing.T, f *moveFixture) ReincarnateAgentRequest {
			p, err := f.s.GetProject(context.Background(), f.project.ID)
			require.NoError(t, err)
			p.Annotations = map[string]string{projectSettingMaxAgentRole: string(AgentRoleBaseline)}
			require.NoError(t, f.s.UpdateProject(context.Background(), p))
			return ReincarnateAgentRequest{Role: "full"}
		}, status: http.StatusForbidden, contains: "project maximum"},
		{name: "another project's service account", setup: func(t *testing.T, f *moveFixture) ReincarnateAgentRequest {
			return ReincarnateAgentRequest{ServiceAccount: patchTestSA(t, f.s, tid("some-other-project"), true, "someone").ID}
		}, status: http.StatusBadRequest, contains: msgSANotAvailableInProject},
	}
	for _, tc := range cases {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s dryRun=%t", tc.name, dryRun), func(t *testing.T) {
				f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) { dst.AutoProvide = true })
				prepareMoveWorkerFixture(t, f)
				body := tc.setup(t, f)
				body.TargetBroker, body.DryRun = f.dst.ID, dryRun
				count := f.agentCount(t)

				rec := reincarnateAsDev(t, f.srv, f.agent.ID, body)
				require.Equal(t, tc.status, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), tc.contains)
				f.assertNoMoveSideEffects(t, count)
				provisions, deletes, starts := f.disp.moveSnapshot()
				assert.Empty(t, provisions)
				assert.Empty(t, deletes)
				assert.Empty(t, starts)
			})
		}
	}
}
