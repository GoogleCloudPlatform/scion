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
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// moveRecoveryBundleStorage is a minimal storage.Storage double for D2 sweep
// tests that records DeletePrefix calls and observes agent state at the moment
// the staged bundle is deleted.
type moveRecoveryBundleStorage struct {
	storage.Storage
	mu               sync.Mutex
	objects          map[string][]byte
	deletePrefixHook func(prefix string)
}

func newMoveRecoveryBundleStorage() *moveRecoveryBundleStorage {
	return &moveRecoveryBundleStorage{
		objects: make(map[string][]byte),
	}
}

func (s *moveRecoveryBundleStorage) DeletePrefix(_ context.Context, prefix string) error {
	if s.deletePrefixHook != nil {
		s.deletePrefixHook(prefix)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			delete(s.objects, k)
		}
	}
	return nil
}

func (s *moveRecoveryBundleStorage) objectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}

// TestSweepFailStaleRecord_ProvisioningMoveRollsBackBrokerBeforeDeletingBundle
// covers D2 (ptone/scion#10732): when a cross-broker bundle move is interrupted
// in provisioning after RuntimeBrokerID was assigned to the target, the stale
// sweep must roll RuntimeBrokerID back to the source broker before deleting
// the staged bundle, and move the broker reservation back to the source.
func TestSweepFailStaleRecord_ProvisioningMoveRollsBackBrokerBeforeDeletingBundle(t *testing.T) {
	ctx := context.Background()
	f := setupMoveFixture(t, true, nil)
	stor := newMoveRecoveryBundleStorage()
	f.srv.SetStorage(stor)

	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	prevCfg := *a.AppliedConfig
	prevCfg.Image = "source-image:v1"
	freshCfg := prevCfg
	freshCfg.Image = "target-image:v2"

	// Simulate an interrupted bundle move in provisioning after the worker
	// transferred the broker reservation and assigned RuntimeBrokerID to dst.
	reserveBrokerSlot(t, f.s, f.dst, a.ID)
	a, err = f.s.SetAgentPinnedRuntimeTarget(ctx, a.ID, a.PinnedPlacement(), store.PinnedPlacement{
		RuntimeBrokerID:   f.dst.ID,
		RuntimeTargetID:   f.dst.RuntimeTarget.ID,
		RuntimeTargetType: f.dst.RuntimeTarget.Type,
	})
	require.NoError(t, err)
	a.Runtime = ""
	a.AppliedConfig = &freshCfg
	a.ReincarnationState = store.ReincarnationStateProvisioning
	require.NoError(t, f.s.UpdateAgent(ctx, a))

	rec := &store.AgentReincarnation{
		AgentID:               a.ID,
		FromGeneration:        1,
		ToGeneration:          2,
		State:                 store.AgentReincarnationStateProvisioning,
		PreviousAppliedConfig: &prevCfg,
		SourceBrokerID:        f.src.ID,
		TargetBrokerID:        f.dst.ID,
		TransferMode:          store.TransferModeBundle,
	}
	require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))

	basePath, err := storage.MoveBundlePath(f.srv.HubID(), rec.ID)
	require.NoError(t, err)
	prefix := storage.DirPrefix(basePath)
	stor.objects[prefix+"manifest.json"] = []byte(`{"version":1}`)
	stor.objects[prefix+"workspace.tar.gz"] = []byte("payload")

	var brokerAtBundleDelete string
	stor.deletePrefixHook = func(gotPrefix string) {
		if gotPrefix != prefix {
			return
		}
		cur, readErr := f.s.GetAgent(ctx, a.ID)
		if readErr == nil {
			brokerAtBundleDelete = cur.RuntimeBrokerID
		}
	}

	swept, err := f.srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, swept)

	gotRec, err := f.s.GetAgentReincarnation(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)
	assert.Equal(t, sourceCleanupSkippedInterrupted, gotRec.SourceCleanup)

	gotAgent, err := f.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStateFailed, gotAgent.ReincarnationState)
	assert.Equal(t, "error", gotAgent.Phase)
	assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID, "D2: broker assignment must roll back to source")
	require.NotNil(t, gotAgent.AppliedConfig)
	assert.Equal(t, prevCfg.Image, gotAgent.AppliedConfig.Image, "previous config must be restored")
	assert.Equal(t, f.src.ID, brokerAtBundleDelete, "D2: broker must already be rolled back to source before deleting staged bundle")
	assert.Equal(t, 0, stor.objectCount(), "staged bundle deleted after broker rollback")
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "reservation moved back to source")
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.dst.ID), "no reservation left on target")
}

// TestSweepFailStaleRecord_StoppedMoveDoesNotLeakOverCapSourceReservation
// covers R1 (D2+D3, ptone/scion#10732): when a cross-broker move of an
// initially stopped agent (holding a target reservation created via
// TransferAbsent) is swept in provisioning while the source broker is at its
// per-broker cap with another running agent, rolling back to the source must
// not move the reservation onto the full source broker unchecked (leaking
// over-cap on the failed agent); instead the target reservation is released.
func TestSweepFailStaleRecord_StoppedMoveDoesNotLeakOverCapSourceReservation(t *testing.T) {
	ctx := context.Background()
	f := setupMoveFixture(t, true, nil)
	setBrokerAgentCeiling(t, f.s, 1)

	// Occupy the source broker's sole slot with another running agent.
	occ := newCreatorAgent(t, f.s, f.src, f.project, "r1-src-occ", state.PhaseRunning, tid("r1-occ-user"))
	reserveBrokerSlot(t, f.s, f.src, occ.ID)
	require.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "setup: source broker at cap 1/1")

	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	prevCfg := *a.AppliedConfig
	prevCfg.Image = "source-image:v1"
	freshCfg := prevCfg
	freshCfg.Image = "target-image:v2"

	// Simulate an interrupted provisioning move of an initially stopped agent:
	// moveBrokerQuota's TransferAbsent created a reservation on dst and the
	// worker assigned RuntimeBrokerID to dst before the hub crashed.
	reserveBrokerSlot(t, f.s, f.dst, a.ID)
	a, err = f.s.SetAgentPinnedRuntimeTarget(ctx, a.ID, a.PinnedPlacement(), store.PinnedPlacement{
		RuntimeBrokerID:   f.dst.ID,
		RuntimeTargetID:   f.dst.RuntimeTarget.ID,
		RuntimeTargetType: f.dst.RuntimeTarget.Type,
	})
	require.NoError(t, err)
	a.Phase = string(state.PhaseStopped)
	a.Runtime = ""
	a.AppliedConfig = &freshCfg
	a.ReincarnationState = store.ReincarnationStateProvisioning
	require.NoError(t, f.s.UpdateAgent(ctx, a))
	require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))

	rec := &store.AgentReincarnation{
		AgentID:               a.ID,
		FromGeneration:        1,
		ToGeneration:          2,
		State:                 store.AgentReincarnationStateProvisioning,
		PreviousAppliedConfig: &prevCfg,
		SourceBrokerID:        f.src.ID,
		TargetBrokerID:        f.dst.ID,
	}
	require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))

	swept, err := f.srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, swept)

	gotRec, err := f.s.GetAgentReincarnation(ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)
	assert.Equal(t, sourceCleanupSkippedInterrupted, gotRec.SourceCleanup)

	gotAgent, err := f.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ReincarnationStateFailed, gotAgent.ReincarnationState)
	assert.Equal(t, "error", gotAgent.Phase)
	assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID, "D2: broker assignment must roll back to source")

	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "R1/D3: source broker must stay at cap (occupant only), not over-cap")
	assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.dst.ID), "R1/D3: target reservation must be released")
	def, err := f.s.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerBroker)
	require.NoError(t, err)
	_, err = f.s.GetActiveReservation(ctx, def.ID, a.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "R1/D3: failed stopped agent must not hold an active broker reservation")
}

// TestMoveStoppedAgent_FailedAfterStopDoesNotLeakOverCapSourceReservation
// covers D3 (ptone/scion#10732): when a cross-broker move of an initially
// stopped agent (holding no source broker reservation) fails after stop on a
// path other than moveBrokerQuota while the source broker is at its per-broker
// cap, rollbackMove and reconcileFailedMove must not create an unchecked
// over-cap reservation on the source broker.
func TestMoveStoppedAgent_FailedAfterStopDoesNotLeakOverCapSourceReservation(t *testing.T) {
	setupStoppedMoveAtFullSource := func(t *testing.T) (*moveFixture, *store.Agent, *store.AgentReincarnation, *reincarnationMove, *store.AgentAppliedConfig) {
		t.Helper()
		ctx := context.Background()
		f := setupMoveFixture(t, true, nil)
		setBrokerAgentCeiling(t, f.s, 1)
		// Occupy the source broker's sole slot with another running agent.
		occ := newCreatorAgent(t, f.s, f.src, f.project, "d3-src-occ", state.PhaseRunning, tid("d3-occ-user"))
		reserveBrokerSlot(t, f.s, f.src, occ.ID)
		require.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "setup: source broker at cap 1/1")

		a, err := f.s.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		a.Phase = string(state.PhaseStopped)
		a.ReincarnationState = store.ReincarnationStatePending
		require.NoError(t, f.s.UpdateAgent(ctx, a))
		require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))
		_, err = f.s.SetAgentRunID(ctx, a.ID, "run-src", nil)
		require.NoError(t, err)

		rec := &store.AgentReincarnation{
			AgentID:               a.ID,
			FromGeneration:        1,
			ToGeneration:          2,
			State:                 store.AgentReincarnationStatePending,
			PreviousAppliedConfig: a.AppliedConfig,
			SourceBrokerID:        f.src.ID,
			TargetBrokerID:        f.dst.ID,
		}
		require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))

		a, err = f.s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		fresh := *a.AppliedConfig
		mv := &reincarnationMove{
			SourceBrokerID:    f.src.ID,
			TargetBrokerID:    f.dst.ID,
			ProjectID:         f.project.ID,
			SelfMove:          true,
			AgentDirWorkspace: true,
		}
		return f, a, rec, mv, &fresh
	}

	assertNoBrokerReservationForAgent := func(t *testing.T, s store.Store, agentID string) {
		t.Helper()
		def, err := s.GetLimitDefinitionByName(context.Background(), store.LimitMaxAgentsPerBroker)
		require.NoError(t, err)
		_, err = s.GetActiveReservation(context.Background(), def.ID, agentID)
		assert.ErrorIs(t, err, store.ErrNotFound, "stopped failed agent must not hold an active broker reservation")
	}

	t.Run("fails after stop before moveBrokerQuota", func(t *testing.T) {
		ctx := context.Background()
		f, a, rec, mv, fresh := setupStoppedMoveAtFullSource(t)

		_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: sw,
				OnTryAdvanceAgentReincarnation: func(ctx context.Context, r *store.AgentReincarnation, expectState string, olderThan time.Time) (bool, error) {
					if r.State == store.AgentReincarnationStateProvisioning {
						return false, errors.New("injected advance failure")
					}
					return inner.TryAdvanceAgentReincarnation(ctx, r, expectState, olderThan)
				},
			}
		})
		fault.Arm()

		f.srv.runReincarnationWorker(ctx, a.ID, rec.ID, a.AppliedConfig, fresh, "handoff", time.Now(), "", &ReincarnationPlan{}, 2, a.DeletionClaim, mv, &reincarnationCapacity{})

		gotRec, err := f.s.GetAgentReincarnation(ctx, rec.ID)
		require.NoError(t, err)
		require.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)

		gotAgent, err := f.s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "error", gotAgent.Phase)
		assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID)
		assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "D3: source broker must stay at cap (occupant only), not over-cap")
		assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.dst.ID))
		assertNoBrokerReservationForAgent(t, f.s, a.ID)
	})

	t.Run("fails after moveBrokerQuota TransferAbsent on target provision", func(t *testing.T) {
		ctx := context.Background()
		f, a, rec, mv, fresh := setupStoppedMoveAtFullSource(t)
		f.disp.moveProvisionErr = errors.New("simulated target provision failure")

		f.srv.runReincarnationWorker(ctx, a.ID, rec.ID, a.AppliedConfig, fresh, "handoff", time.Now(), "", &ReincarnationPlan{}, 2, a.DeletionClaim, mv, &reincarnationCapacity{})

		gotRec, err := f.s.GetAgentReincarnation(ctx, rec.ID)
		require.NoError(t, err)
		require.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)

		gotAgent, err := f.s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "error", gotAgent.Phase)
		assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID)
		assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.src.ID), "D3: source broker must stay at cap (occupant only), not over-cap")
		assert.EqualValues(t, 0, brokerReservationCount(t, f.s, f.dst.ID), "D3: target reservation created on TransferAbsent must be released")
		assertNoBrokerReservationForAgent(t, f.s, a.ID)
	})
}

// softDeleteOnProvisionDispatcher soft-deletes the agent during target
// provision and fails the provision, simulating a concurrent soft-delete
// during an in-flight cross-broker move that then fails (D4).
type softDeleteOnProvisionDispatcher struct {
	*reincarnateTestDispatcher
	once        sync.Once
	onProvision func()
}

func (d *softDeleteOnProvisionDispatcher) DispatchAgentProvisionForMove(ctx context.Context, agent *store.Agent, expectedWorkspace, moveMarkerID string) error {
	if d.onProvision != nil {
		d.once.Do(d.onProvision)
	}
	return d.reincarnateTestDispatcher.DispatchAgentProvisionForMove(ctx, agent, expectedWorkspace, moveMarkerID)
}

// TestMoveRollback_SoftDeletedAgentRestoresConsistentBrokerAndConfig covers D4
// (ptone/scion#10732): if the agent is soft-deleted during an in-flight move
// that then fails, rollback must restore a consistent source broker, runtime,
// workspace placement, and previous config onto the soft-deleted row instead
// of leaving it pointing at the target broker with deleted files.
func TestMoveRollback_SoftDeletedAgentRestoresConsistentBrokerAndConfig(t *testing.T) {
	ctx := context.Background()
	f := setupMoveFixture(t, true, nil)

	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	prevCfg := *a.AppliedConfig
	prevCfg.Image = "source-image:v1"
	a.AppliedConfig = &prevCfg
	a.Runtime = "kubernetes"
	a.ReincarnationState = store.ReincarnationStatePending
	require.NoError(t, f.s.UpdateAgent(ctx, a))
	_, err = f.s.SetAgentRunID(ctx, a.ID, "run-src", nil)
	require.NoError(t, err)
	require.NoError(t, f.s.SetAgentWorkspacePlacement(ctx, a.ID, api.WorkspacePlacementExport))

	freshCfg := prevCfg
	freshCfg.Image = "target-image:v2"

	rec := &store.AgentReincarnation{
		AgentID:               a.ID,
		FromGeneration:        1,
		ToGeneration:          2,
		State:                 store.AgentReincarnationStatePending,
		PreviousAppliedConfig: &prevCfg,
		SourceBrokerID:        f.src.ID,
		TargetBrokerID:        f.dst.ID,
	}
	require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))

	f.disp.moveProvisionErr = errors.New("simulated target provision failure")
	sdDisp := &softDeleteOnProvisionDispatcher{
		reincarnateTestDispatcher: f.disp,
		onProvision: func() {
			_, runErr := f.s.SetAgentRunID(ctx, a.ID, "run-target", nil)
			require.NoError(t, runErr)
			deletedAt := time.Now()
			n, delErr := f.s.FinalizeAgentDeletion(ctx, a.ID, store.DeletionPredicate{}, store.DeletionFinalizeSoft,
				store.DeletionFields{DeletedAt: &deletedAt}, nil)
			require.NoError(t, delErr)
			require.Equal(t, 1, n)
		},
	}
	f.srv.SetDispatcher(sdDisp)

	a, err = f.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	mv := &reincarnationMove{
		SourceBrokerID:    f.src.ID,
		TargetBrokerID:    f.dst.ID,
		ProjectID:         f.project.ID,
		SelfMove:          true,
		AgentDirWorkspace: true,
	}

	f.srv.runReincarnationWorker(ctx, a.ID, rec.ID, &prevCfg, &freshCfg, "handoff", time.Now(), "", &ReincarnationPlan{}, 2, a.DeletionClaim, mv, &reincarnationCapacity{})

	gotRec, err := f.s.GetAgentReincarnation(ctx, rec.ID)
	require.NoError(t, err)
	require.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)

	gotAgent, err := f.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.False(t, gotAgent.DeletedAt.IsZero(), "agent must remain soft-deleted")
	assert.Equal(t, store.ReincarnationStateFailed, gotAgent.ReincarnationState)
	require.NotNil(t, gotAgent.AppliedConfig)
	assert.Equal(t, prevCfg.Image, gotAgent.AppliedConfig.Image, "source config must be restored")
	assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID, "D4: soft-deleted agent must be restored to source broker, not left on target")
	assert.Equal(t, "kubernetes", gotAgent.Runtime, "D4: soft-deleted agent must restore source runtime")
	assert.Equal(t, api.WorkspacePlacementExport, gotAgent.WorkspacePlacement, "D4: soft-deleted agent must keep source workspace placement")
	assert.Equal(t, "run-src", gotAgent.RunID, "D4: soft-deleted agent must revert run ID to source")
}

// TestSweepFailStaleRecord_SoftDeletedProvisioningMoveRestoresBrokerAndConfig
// covers D2+D4 together: sweeping a stale provisioning move on a soft-deleted
// agent restores both RuntimeBrokerID and AppliedConfig consistently.
func TestSweepFailStaleRecord_SoftDeletedProvisioningMoveRestoresBrokerAndConfig(t *testing.T) {
	ctx := context.Background()
	f := setupMoveFixture(t, true, nil)

	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	prevCfg := *a.AppliedConfig
	prevCfg.Image = "source-image:v1"
	freshCfg := prevCfg
	freshCfg.Image = "target-image:v2"

	a.RuntimeBrokerID = f.dst.ID
	a.Runtime = ""
	a.AppliedConfig = &freshCfg
	a.ReincarnationState = store.ReincarnationStateProvisioning
	require.NoError(t, f.s.UpdateAgent(ctx, a))

	deletedAt := time.Now()
	n, err := f.s.FinalizeAgentDeletion(ctx, a.ID, store.DeletionPredicate{}, store.DeletionFinalizeSoft,
		store.DeletionFields{DeletedAt: &deletedAt}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	rec := &store.AgentReincarnation{
		AgentID:               a.ID,
		FromGeneration:        1,
		ToGeneration:          2,
		State:                 store.AgentReincarnationStateProvisioning,
		PreviousAppliedConfig: &prevCfg,
		SourceBrokerID:        f.src.ID,
		TargetBrokerID:        f.dst.ID,
	}
	require.NoError(t, f.s.CreateAgentReincarnation(ctx, rec))

	swept, err := f.srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, swept)

	gotAgent, err := f.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.False(t, gotAgent.DeletedAt.IsZero(), "agent must remain soft-deleted")
	assert.Equal(t, store.ReincarnationStateFailed, gotAgent.ReincarnationState)
	assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID, "D2+D4: sweep must restore source broker on soft-deleted agent")
	require.NotNil(t, gotAgent.AppliedConfig)
	assert.Equal(t, prevCfg.Image, gotAgent.AppliedConfig.Image, "previous config must be restored")
}
