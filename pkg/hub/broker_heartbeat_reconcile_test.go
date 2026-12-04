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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReconcileMissing_IssueScenario: two running agents, one of them blocked;
// the heartbeat omits the blocked one. Within the grace period nothing
// happens; after it, the omitted agent is terminal with exit reason
// container_missing and the reported agent is unchanged.
func TestReconcileMissing_IssueScenario(t *testing.T) {
	f := newReconcileFixture(t)
	reported := f.addAgent("reported", "running", "working")
	omitted := f.addAgent("omitted", "running", "blocked")

	f.heartbeat(completeInventory(), reported.Slug)
	f.assertUntouched(omitted.ID, "running")
	assert.Equal(t, "blocked", f.get(omitted.ID).Activity, "within the grace period the agent is left alone")
	require.True(t, f.hasClock(omitted.ID))
	assert.False(t, f.hasClock(reported.ID))

	f.expireClock(omitted.ID)
	f.heartbeat(completeInventory(), reported.Slug)

	f.assertReconciled(omitted.ID)
	assert.Equal(t, "missing", f.get(omitted.ID).ContainerStatus)
	got := f.get(reported.ID)
	assert.Equal(t, "running", got.Phase)
	assert.Equal(t, "working", got.Activity)
	assert.Empty(t, got.ExitReason)
	assert.False(t, f.hasClock(omitted.ID), "clock is dropped after the reconcile")
}

// TestReconcileMissing_ReleasesBrokerQuota: the reconciled agent's
// max_agents_per_broker reservation is released, and a reported agent keeps
// its reservation.
func TestReconcileMissing_ReleasesBrokerQuota(t *testing.T) {
	f := newReconcileFixture(t)
	ctx := context.Background()
	setBrokerAgentCeiling(t, f.s, 5)
	reported := f.addAgent("reported", "running", "working")
	omitted := f.addAgent("omitted", "running", "working")
	for _, a := range []*store.Agent{reported, omitted} {
		_, err := f.srv.checkAndReserveBrokerQuota(ctx, a)
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, brokerReservationCount(t, f.s, f.brokerID))

	f.heartbeat(completeInventory(), reported.Slug)
	f.expireClock(omitted.ID)
	f.heartbeat(completeInventory(), reported.Slug)

	f.assertReconciled(omitted.ID)
	assert.EqualValues(t, 1, brokerReservationCount(t, f.s, f.brokerID))
	def, err := f.s.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerBroker)
	require.NoError(t, err)
	has, err := f.s.HasActiveReservation(ctx, def.ID, omitted.ID)
	require.NoError(t, err)
	assert.False(t, has, "the reconciled agent's reservation is released")
	has, err = f.s.HasActiveReservation(ctx, def.ID, reported.ID)
	require.NoError(t, err)
	assert.True(t, has, "the reported agent keeps its reservation")
}

// TestReconcileMissing_PeriodicWritesDoNotDelay: the hub's periodic sweeps
// write the agent row (and bump its updated timestamp) during the grace
// period; the agent is still reconciled.
func TestReconcileMissing_PeriodicWritesDoNotDelay(t *testing.T) {
	f := newReconcileFixture(t)
	ctx := context.Background()
	omitted := f.addAgent("omitted", "running", "working", func(a *store.Agent) {
		a.LastActivityEvent = time.Now().Add(-time.Hour)
	})

	f.heartbeat(completeInventory())
	before := f.get(omitted.ID).Updated

	time.Sleep(5 * time.Millisecond)
	_, err := f.s.MarkStaleAgentsOffline(ctx, time.Now().Add(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, f.s.UpdateAgent(ctx, func() *store.Agent {
		a := f.get(omitted.ID)
		a.TaskSummary = "periodic write"
		return a
	}()))
	mid := f.get(omitted.ID)
	require.True(t, mid.Updated.After(before), "periodic writes bump updated")
	assert.Equal(t, "offline", mid.Activity)

	f.expireClock(omitted.ID)
	f.heartbeat(completeInventory())
	f.assertReconciled(omitted.ID)
}

// TestReconcileMissing_RecentLastSeenNotReconciled: an agent whose last_seen
// is recent (for example its own status reports still arrive) is left alone
// even when its missing clock has expired.
func TestReconcileMissing_RecentLastSeenNotReconciled(t *testing.T) {
	f := newReconcileFixture(t)
	a := f.addAgent("recent", "running", "working", func(a *store.Agent) { a.LastSeen = time.Now() })

	f.heartbeat(completeInventory())
	f.expireClock(a.ID)
	f.heartbeat(completeInventory())
	f.assertUntouched(a.ID, "running")
}

// TestReconcileMissing_NonRunningPhasesNotReconciled covers dispatch phases
// (container may not exist yet) and phases whose container is intentionally
// absent.
func TestReconcileMissing_NonRunningPhasesNotReconciled(t *testing.T) {
	phases := []string{"created", "provisioning", "cloning", "starting", "suspended", "stopped", "error"}
	f := newReconcileFixture(t)
	ids := map[string]string{}
	for _, p := range phases {
		ids[p] = f.addAgent("phase-"+p, p, "").ID
	}

	f.heartbeat(completeInventory())
	for _, p := range phases {
		assert.False(t, f.hasClock(ids[p]), "phase %s must not start a missing clock", p)
	}
	f.heartbeat(completeInventory())
	for _, p := range phases {
		f.assertUntouched(ids[p], p)
	}
}

// TestReconcileMissing_StoppingAgent (ptone/scion#2669): an agent left in
// stopping (its container's shutdown report arrived, its final stopped
// report never did, for example a preempted pod removed before the agent
// finished shutting down) is reconciled like a running one. A preempted or
// evicted reason already recorded is kept; a lifecycle operation in flight
// still skips it.
func TestReconcileMissing_StoppingAgent(t *testing.T) {
	f := newReconcileFixture(t)
	plain := f.addAgent("stopping-plain", "stopping", "")
	preempted := f.addAgent("stopping-preempted", "stopping", "")
	// Recorded by an earlier heartbeat while the pod was terminating; write the
	// columns directly so last_seen stays aged for the stale-agent check.
	setRawAgentColumn(t, f.s, preempted.ID, "exit_reason", string(state.ExitReasonPreempted))
	setRawAgentColumn(t, f.s, preempted.ID, "message", "Agent pod was preempted")
	busy := f.addAgent("stopping-busy", "stopping", "")

	f.heartbeat(completeInventory())
	require.True(t, f.hasClock(plain.ID), "a stopping agent absent from a complete inventory starts a missing clock")
	require.True(t, f.hasClock(preempted.ID))
	f.expireClock(plain.ID)
	f.expireClock(preempted.ID)
	f.expireClock(busy.ID)
	end := f.srv.beginLifecycleOp(busy.ID)
	defer end()
	f.heartbeat(completeInventory())

	f.assertReconciled(plain.ID)
	got := f.get(preempted.ID)
	assert.Equal(t, string(state.PhaseError), got.Phase)
	assert.Equal(t, string(state.ExitReasonPreempted), got.ExitReason, "a recorded preempted reason is kept")
	assert.Equal(t, "Agent pod was preempted", got.Message)
	f.assertUntouched(busy.ID, "stopping")
}

// reconcileBlockedCase runs a scenario in which the agent's clock would have
// expired, then asserts the agent is still running.
func reconcileBlockedCase(t *testing.T, f *reconcileFixture, a *store.Agent, second func()) {
	t.Helper()
	// First heartbeat: a normal complete inventory starts the clock.
	f.heartbeat(completeInventory())
	require.True(t, f.hasClock(a.ID))
	f.expireClock(a.ID)
	second()
	f.assertUntouched(a.ID, "running")
}

func TestReconcileMissing_GateBlocks(t *testing.T) {
	t.Run("stale broker", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			ctx := context.Background()
			b, err := f.s.GetRuntimeBroker(ctx, f.brokerID)
			require.NoError(t, err)
			b.LastHeartbeat = time.Now().Add(-time.Hour)
			require.NoError(t, f.s.UpdateRuntimeBroker(ctx, b))
			f.heartbeat(completeInventory())
		})
		assert.False(t, f.hasClock(a.ID), "a returning broker clears the clocks")
		// The next heartbeat starts counting again from zero.
		f.heartbeat(completeInventory())
		assert.True(t, f.hasClock(a.ID))
		f.assertUntouched(a.ID, "running")
	})

	t.Run("broker was offline", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			require.NoError(t, f.s.UpdateRuntimeBrokerHeartbeat(context.Background(), f.brokerID, store.BrokerStatusOffline))
			f.heartbeat(completeInventory())
		})
	})

	t.Run("heartbeat not online", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			f.send(brokerHeartbeatRequest{Status: store.BrokerStatusDegraded, Inventory: completeInventory()})
		})
		assert.False(t, f.hasClock(a.ID))
	})

	t.Run("incomplete inventory", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			f.heartbeat(&brokerInventory{Targets: []brokerInventoryTarget{{ID: "docker", Complete: false}}})
		})
		assert.False(t, f.hasClock(a.ID), "an incomplete inventory resets the clocks")
	})

	t.Run("filtered heartbeat claims no target", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			f.heartbeat(&brokerInventory{})
		})
	})

	t.Run("no inventory (older broker)", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			f.heartbeat(nil)
		})
	})
}

func TestReconcileMissing_Exclusions(t *testing.T) {
	t.Run("lifecycle operation in flight", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			end := f.srv.beginLifecycleOp(a.ID)
			defer end()
			f.heartbeat(completeInventory())
		})
	})

	t.Run("pending lifecycle dispatch", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			require.NoError(t, f.s.InsertBrokerDispatch(context.Background(), &store.BrokerDispatch{
				ID:        tid("rc-dispatch"),
				BrokerID:  f.brokerID,
				AgentID:   a.ID,
				AgentSlug: a.Slug,
				ProjectID: f.projectID,
				Op:        "restart",
				State:     "pending",
			}))
			f.heartbeat(completeInventory())
		})
	})

	t.Run("reincarnation in flight", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			cur := f.get(a.ID)
			cur.ReincarnationState = store.ReincarnationStateStarting
			require.NoError(t, f.s.UpdateAgent(context.Background(), cur))
			f.heartbeat(completeInventory())
		})
	})

	t.Run("recorded target absent from the heartbeat", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working", withRuntimeTarget(k8sTargetB))
		f.heartbeat(completeInventory("docker"))
		assert.False(t, f.hasClock(a.ID))
		f.assertUntouched(a.ID, "running")
	})

	t.Run("no recorded target", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working", withRuntimeTarget(""))
		f.heartbeat(completeInventory("docker"))
		assert.False(t, f.hasClock(a.ID))
		f.assertUntouched(a.ID, "running")
	})

	t.Run("no applied config", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working", func(a *store.Agent) { a.AppliedConfig = nil })
		f.heartbeat(completeInventory("docker"))
		assert.False(t, f.hasClock(a.ID))
	})

	t.Run("unresolved report entry with the same slug", func(t *testing.T) {
		f := newReconcileFixture(t)
		a := f.addAgent("omitted", "running", "working")
		reconcileBlockedCase(t, f, a, func() {
			f.send(brokerHeartbeatRequest{
				Status:    store.BrokerStatusOnline,
				Inventory: completeInventory(),
				Projects: []brokerProjectHeartbeat{{
					ProjectID: tid("rc-unknown-project"),
					Agents:    []brokerAgentHeartbeat{{Slug: a.Slug, Phase: "running"}},
				}},
			})
		})
	})
}

func withRuntimeTarget(target string) func(a *store.Agent) {
	return func(a *store.Agent) {
		a.AppliedConfig = &store.AgentAppliedConfig{RuntimeTarget: target}
	}
}

// TestReconcileMissing_PerTargetCompleteness: the broker has two Kubernetes
// targets; listing one is forbidden. An agent on the forbidden target is
// never concluded, while an agent on the listed target is reconciled.
func TestReconcileMissing_PerTargetCompleteness(t *testing.T) {
	f := newReconcileFixture(t)
	onForbidden := f.addAgent("on-forbidden", "running", "working", withRuntimeTarget(k8sTargetA))
	onListed := f.addAgent("on-listed", "running", "working", withRuntimeTarget(k8sTargetB))
	onDocker := f.addAgent("on-docker", "running", "working")

	inv := &brokerInventory{Targets: []brokerInventoryTarget{
		{ID: "docker", Runtime: "docker", Complete: true},
		{ID: k8sTargetA, Runtime: "kubernetes", Complete: false},
		{ID: k8sTargetB, Runtime: "kubernetes", Complete: true},
	}}
	f.heartbeat(inv, onDocker.Slug)
	assert.False(t, f.hasClock(onForbidden.ID), "an agent on an incomplete target gets no clock")
	require.True(t, f.hasClock(onListed.ID))
	f.expireClock(onListed.ID)
	f.heartbeat(inv, onDocker.Slug)

	f.assertReconciled(onListed.ID)
	f.assertUntouched(onForbidden.ID, "running")
	f.assertUntouched(onDocker.ID, "running")
}

// TestReconcileMissing_TargetReportedTwice: a target reported both complete
// and incomplete counts as incomplete.
func TestReconcileMissing_TargetReportedTwice(t *testing.T) {
	hb := &brokerHeartbeatRequest{Inventory: &brokerInventory{Targets: []brokerInventoryTarget{
		{ID: k8sTargetB, Complete: true},
		{ID: k8sTargetB, Complete: false},
		{ID: "docker", Complete: true},
		{ID: "", Complete: true},
	}}}
	assert.Equal(t, map[string]bool{"docker": true}, hb.completeTargets())
}

// TestHeartbeat_RecordsRuntimeTargetOnChange: a target is recorded after two
// consecutive heartbeats report it, steady heartbeats write nothing, and a
// change of target again needs two reports.
func TestHeartbeat_RecordsRuntimeTargetOnChange(t *testing.T) {
	f := newReconcileFixture(t)
	counting := &markCountingStore{Store: f.srv.store}
	f.srv.store = counting
	a := f.addAgent("listed", "running", "working", withRuntimeTarget(""))
	report := func(target string) {
		f.send(brokerHeartbeatRequest{
			Status:    store.BrokerStatusOnline,
			Inventory: completeInventory(k8sTargetA, k8sTargetB),
			Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{
				{Slug: a.Slug, Phase: "running", Activity: "working", RuntimeTarget: target},
			}}},
		})
	}

	v0 := f.get(a.ID).StateVersion
	report(k8sTargetB)
	got := f.get(a.ID)
	require.NotNil(t, got.AppliedConfig)
	assert.Empty(t, got.AppliedConfig.RuntimeTarget, "one report only sets a candidate")
	assert.Equal(t, k8sTargetB, got.AppliedConfig.RuntimeTargetCandidate)
	assert.Equal(t, v0, got.StateVersion, "the target write does not bump state_version")
	assert.Equal(t, int32(1), counting.targetWrites.Load())

	report(k8sTargetB)
	got = f.get(a.ID)
	assert.Equal(t, k8sTargetB, got.AppliedConfig.RuntimeTarget, "the second matching report records it")
	assert.Empty(t, got.AppliedConfig.RuntimeTargetCandidate)
	assert.Equal(t, v0, got.StateVersion)
	assert.Equal(t, int32(2), counting.targetWrites.Load())

	for i := 0; i < 3; i++ {
		report(k8sTargetB)
	}
	assert.Equal(t, int32(2), counting.targetWrites.Load(), "no store write while the target is unchanged")

	report(k8sTargetA)
	got = f.get(a.ID)
	assert.Equal(t, k8sTargetB, got.AppliedConfig.RuntimeTarget, "a single different report does not replace the record")
	assert.Equal(t, k8sTargetA, got.AppliedConfig.RuntimeTargetCandidate)

	report(k8sTargetB)
	got = f.get(a.ID)
	assert.Equal(t, k8sTargetB, got.AppliedConfig.RuntimeTarget)
	assert.Empty(t, got.AppliedConfig.RuntimeTargetCandidate, "a report matching the record drops the candidate")

	report(k8sTargetA)
	report(k8sTargetA)
	got = f.get(a.ID)
	assert.Equal(t, k8sTargetA, got.AppliedConfig.RuntimeTarget, "two matching reports replace the record")
	writes := counting.targetWrites.Load()

	report("")
	got = f.get(a.ID)
	assert.Equal(t, k8sTargetA, got.AppliedConfig.RuntimeTarget, "a report without a target leaves the record alone")
	assert.Equal(t, writes, counting.targetWrites.Load())
	assert.Equal(t, v0, got.StateVersion)
}

// TestHeartbeat_StaleReportAfterClearNotRecorded: an agent on target B is
// restarted onto target A (the clear runs when the restart is accepted). A
// heartbeat built before the restart, processed after the clear, still
// reports target B. It must not record B, so the agent is not reconciled
// against B's complete listing while its new target A cannot be listed.
func TestHeartbeat_StaleReportAfterClearNotRecorded(t *testing.T) {
	ctx := context.Background()
	f := newReconcileFixture(t)
	a := f.addAgent("moved", "running", "working", withRuntimeTarget(k8sTargetB))

	cleared, _, err := f.s.ClearAgentRuntimeTarget(ctx, a.ID, false)
	require.NoError(t, err)
	require.True(t, cleared)

	// The stale heartbeat: lists the agent on B.
	f.send(brokerHeartbeatRequest{
		Status:    store.BrokerStatusOnline,
		Inventory: completeInventory(k8sTargetB),
		Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{
			{Slug: a.Slug, Phase: "running", Activity: "working", RuntimeTarget: k8sTargetB},
		}}},
	})
	assert.Empty(t, f.get(a.ID).AppliedConfig.RuntimeTarget, "a single post-clear report records nothing")

	// Later heartbeats: B is listed complete without the agent, and A (where
	// the agent now runs) cannot be listed.
	inv := &brokerInventory{Targets: []brokerInventoryTarget{
		{ID: k8sTargetB, Complete: true},
		{ID: k8sTargetA, Complete: false},
	}}
	f.heartbeat(inv)
	assert.False(t, f.hasClock(a.ID), "no recorded target, so no clock")
	f.heartbeat(inv)
	f.assertUntouched(a.ID, "running")
	got := f.get(a.ID)
	assert.Empty(t, got.AppliedConfig.RuntimeTarget)
	assert.Equal(t, k8sTargetB, got.AppliedConfig.RuntimeTargetCandidate, "the stale report is at most a candidate")
}

// TestHeartbeat_TargetWriteKeepsConcurrentStatus: a start clears the target,
// a heartbeat reads the agent, the start writes phase running (a status write
// that does not bump state_version), and only then does the heartbeat write
// the target it computed. The target write must change only the target keys,
// so the phase stays running. A clear that lands after the heartbeat's read
// makes the write a no-op instead.
func TestHeartbeat_TargetWriteKeepsConcurrentStatus(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name          string
		clearAfter    bool // clear after the heartbeat's read instead of before
		wantCandidate string
	}{
		{"clear before the read", false, k8sTargetA},
		{"clear after the read", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			a := f.addAgent("starting", "suspended", "", withRuntimeTarget(k8sTargetB))
			clearTarget := func() {
				cleared, _, err := f.s.ClearAgentRuntimeTarget(ctx, a.ID, false)
				require.NoError(t, err)
				require.True(t, cleared)
			}
			if !tc.clearAfter {
				clearTarget()
			}
			read := f.get(a.ID) // the heartbeat's read
			if tc.clearAfter {
				clearTarget()
			}
			require.NoError(t, f.s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: "running", Activity: "working"}))

			f.srv.recordHeartbeatRuntimeTarget(ctx, read, k8sTargetA)

			got := f.get(a.ID)
			assert.Equal(t, "running", got.Phase, "the target write must not restore the phase the heartbeat read")
			assert.Equal(t, "working", got.Activity)
			require.NotNil(t, got.AppliedConfig)
			assert.Empty(t, got.AppliedConfig.RuntimeTarget)
			assert.Equal(t, tc.wantCandidate, got.AppliedConfig.RuntimeTargetCandidate)
		})
	}
}

func TestNextRuntimeTarget(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		cfg                     *store.AgentAppliedConfig
		reported                string
		changed                 bool
		wantTarget, wantPending string
	}{
		{"empty report", &store.AgentAppliedConfig{RuntimeTarget: "a"}, "", false, "a", ""},
		{"no config, first report", nil, "a", true, "", "a"},
		{"no record, first report", &store.AgentAppliedConfig{}, "a", true, "", "a"},
		{"second matching report", &store.AgentAppliedConfig{RuntimeTargetCandidate: "a"}, "a", true, "a", ""},
		{"steady", &store.AgentAppliedConfig{RuntimeTarget: "a"}, "a", false, "a", ""},
		{"different report", &store.AgentAppliedConfig{RuntimeTarget: "a"}, "b", true, "a", "b"},
		{"candidate replaced", &store.AgentAppliedConfig{RuntimeTarget: "a", RuntimeTargetCandidate: "b"}, "c", true, "a", "c"},
		{"record confirmed drops candidate", &store.AgentAppliedConfig{RuntimeTarget: "a", RuntimeTargetCandidate: "b"}, "a", true, "a", ""},
		{"candidate confirmed", &store.AgentAppliedConfig{RuntimeTarget: "a", RuntimeTargetCandidate: "b"}, "b", true, "b", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, pending, changed := nextRuntimeTarget(tc.cfg, tc.reported)
			assert.Equal(t, tc.changed, changed)
			assert.Equal(t, tc.wantTarget, target)
			assert.Equal(t, tc.wantPending, pending)
		})
	}
}

// markCountingStore counts MarkAgentContainerMissing and
// SetAgentRuntimeTarget calls, so a test can tell a hub-side skip from the
// store rejecting the write.
type markCountingStore struct {
	store.Store
	marks        atomic.Int32
	targetWrites atomic.Int32
}

func (s *markCountingStore) SetAgentRuntimeTarget(ctx context.Context, id string, expectedVersion int64, target, candidate string) (bool, error) {
	s.targetWrites.Add(1)
	return s.Store.SetAgentRuntimeTarget(ctx, id, expectedVersion, target, candidate)
}

func (s *markCountingStore) MarkAgentContainerMissing(ctx context.Context, id, brokerID string, cutoff time.Time, haltRuntime, message string) (*store.Agent, error) {
	s.marks.Add(1)
	return s.Store.MarkAgentContainerMissing(ctx, id, brokerID, cutoff, haltRuntime, message)
}

// TestReconcileMissing_HubGuardsSkipStoreWrite pins the hub-side last_seen
// and reincarnation checks: they skip the agent before the store write is
// attempted (the store's conditional UPDATE re-checks both as well).
func TestReconcileMissing_HubGuardsSkipStoreWrite(t *testing.T) {
	for _, tc := range []struct {
		name      string
		create    func(a *store.Agent) // applied when the agent is created
		before    func(a *store.Agent) // applied (via UpdateAgent) after the clock expired
		wantMarks int32
	}{
		{"expired agent is written", nil, nil, 1},
		{"recent last_seen", func(a *store.Agent) { a.LastSeen = time.Now() }, nil, 0},
		{"reincarnation in flight", nil, func(a *store.Agent) { a.ReincarnationState = store.ReincarnationStateStarting }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			counting := &markCountingStore{Store: f.srv.store}
			f.srv.store = counting
			var mutate []func(*store.Agent)
			if tc.create != nil {
				mutate = append(mutate, tc.create)
			}
			a := f.addAgent("omitted", "running", "working", mutate...)
			f.heartbeat(completeInventory())
			f.expireClock(a.ID)
			if tc.before != nil {
				cur := f.get(a.ID)
				tc.before(cur)
				require.NoError(t, f.s.UpdateAgent(context.Background(), cur))
			}
			f.heartbeat(completeInventory())
			assert.Equal(t, tc.wantMarks, counting.marks.Load())
		})
	}
}

// TestReconcileMissing_OtherBrokerUntouched: an agent of another broker is
// never a candidate.
func TestReconcileMissing_OtherBrokerUntouched(t *testing.T) {
	f := newReconcileFixture(t)
	other := f.addAgent("elsewhere", "running", "working", func(a *store.Agent) { a.RuntimeBrokerID = tid("rc-other-broker") })
	f.heartbeat(completeInventory())
	assert.False(t, f.hasClock(other.ID))
	f.assertUntouched(other.ID, "running")
}

// TestReconcileMissing_ReappearingAgentClearsClock: an agent reported again
// before the grace period ends loses its clock.
func TestReconcileMissing_ReappearingAgentClearsClock(t *testing.T) {
	f := newReconcileFixture(t)
	a := f.addAgent("flaky", "running", "working")
	f.heartbeat(completeInventory())
	require.True(t, f.hasClock(a.ID))
	f.heartbeat(completeInventory(), a.Slug)
	assert.False(t, f.hasClock(a.ID))
	f.assertUntouched(a.ID, "running")
}

// TestReconcileMissing_MessageFailsVisibly: a message to a reconciled agent
// is rejected instead of being reported as delivered.
func TestReconcileMissing_MessageFailsVisibly(t *testing.T) {
	f := newReconcileFixture(t)
	a := f.addAgent("omitted", "running", "working")
	disp := &recordingDispatcher{}
	f.srv.SetDispatcher(disp)

	f.heartbeat(completeInventory())
	f.expireClock(a.ID)
	f.heartbeat(completeInventory())
	f.assertReconciled(a.ID)

	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/message", map[string]interface{}{
		"message":   "are you there",
		"interrupt": false,
	})
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ErrCodeAgentNotRunning)
	assert.Empty(t, disp.getCalls(), "nothing is dispatched to the broker")
}

func TestInventoryAllowsReconcile(t *testing.T) {
	now := time.Now()
	grace := 3 * time.Minute
	online := &store.RuntimeBroker{Status: store.BrokerStatusOnline, LastHeartbeat: now.Add(-30 * time.Second)}
	hb := &brokerHeartbeatRequest{Status: store.BrokerStatusOnline, Inventory: completeInventory()}

	assert.True(t, inventoryAllowsReconcile(online, hb, now, grace))
	assert.False(t, inventoryAllowsReconcile(nil, hb, now, grace), "unknown previous state")
	assert.False(t, inventoryAllowsReconcile(&store.RuntimeBroker{Status: store.BrokerStatusOnline, LastHeartbeat: now.Add(-grace)}, hb, now, grace), "stale")
	assert.False(t, inventoryAllowsReconcile(&store.RuntimeBroker{Status: store.BrokerStatusOnline}, hb, now, grace), "never heard from")
	assert.False(t, inventoryAllowsReconcile(&store.RuntimeBroker{Status: store.BrokerStatusOffline, LastHeartbeat: now}, hb, now, grace), "was offline")
	assert.False(t, inventoryAllowsReconcile(online, &brokerHeartbeatRequest{Status: store.BrokerStatusOnline}, now, grace), "no inventory")
	assert.False(t, inventoryAllowsReconcile(online, &brokerHeartbeatRequest{Status: store.BrokerStatusOnline, Inventory: &brokerInventory{}}, now, grace), "no targets")
	assert.False(t, inventoryAllowsReconcile(online, &brokerHeartbeatRequest{Status: store.BrokerStatusOnline, Inventory: &brokerInventory{Targets: []brokerInventoryTarget{{ID: "docker"}}}}, now, grace), "no complete target")
	assert.False(t, inventoryAllowsReconcile(online, &brokerHeartbeatRequest{Status: store.BrokerStatusDegraded, Inventory: completeInventory()}, now, grace), "not online")
}

func TestMissingAgentGraceFloor(t *testing.T) {
	s := &Server{}
	assert.Equal(t, DefaultMissingAgentGrace, s.missingAgentGrace())
	s.config.MissingAgentGrace = 10 * time.Second
	assert.Equal(t, DefaultMissingAgentGrace, s.missingAgentGrace())
	s.config.MissingAgentGrace = MinMissingAgentGrace - time.Second
	assert.Equal(t, DefaultMissingAgentGrace, s.missingAgentGrace(), "59s falls back")
	s.config.MissingAgentGrace = MinMissingAgentGrace
	assert.Equal(t, MinMissingAgentGrace, s.missingAgentGrace(), "exactly 1m is kept")
	s.config.MissingAgentGrace = 5 * time.Minute
	assert.Equal(t, 5*time.Minute, s.missingAgentGrace())
}

func TestLifecycleOpTracker(t *testing.T) {
	var tr lifecycleOpTracker
	end1 := tr.begin("a")
	end2 := tr.begin("a")
	assert.True(t, tr.active("a"))
	end1()
	end1() // idempotent
	assert.True(t, tr.active("a"), "second operation still in flight")
	end2()
	assert.False(t, tr.active("a"))
	tr.begin("")() // no-op
}

// noListingHeartbeat is the heartbeat a broker sends when no target was
// listed in time: online, no agent data, every target incomplete.
func noListingHeartbeat() brokerHeartbeatRequest {
	return brokerHeartbeatRequest{
		Status: store.BrokerStatusOnline,
		Inventory: &brokerInventory{Targets: []brokerInventoryTarget{
			{ID: "docker", Runtime: "docker", Complete: false},
			{ID: k8sTargetB, Runtime: "kubernetes", Complete: false},
		}},
	}
}

// TestHeartbeat_NoListingOnlineBrokerKeepsAgentState: an online broker
// whose agent listing did not finish in time sends a heartbeat with no agent
// data and every target incomplete. Even for an agent whose
// missing-container clock has already run out, nothing is concluded: no
// agent changes and the clocks restart. (The same heartbeat with the targets
// marked complete would mark that agent as having no container.)
func TestHeartbeat_NoListingOnlineBrokerKeepsAgentState(t *testing.T) {
	f := newReconcileFixture(t)
	reported := f.addAgent("reported", "running", "working")
	omitted := f.addAgent("omitted", "running", "working")

	// A complete heartbeat that omits one agent starts its clock; run the
	// clock out so the next complete heartbeat would conclude it.
	f.heartbeat(completeInventory(), reported.Slug)
	require.True(t, f.hasClock(omitted.ID))
	f.expireClock(omitted.ID)
	before := f.snapshotAgents(reported, omitted)

	f.send(noListingHeartbeat())

	f.assertAgentsUnchanged(before)
	assert.False(t, f.hasClock(omitted.ID), "an incomplete heartbeat restarts the clocks rather than concluding")
}

// TestHeartbeat_NoListingMarksOfflineBrokerOnline: after a control-channel
// loss marked the broker offline, a heartbeat with no agent data and every
// target incomplete marks it online again and changes no agent.
func TestHeartbeat_NoListingMarksOfflineBrokerOnline(t *testing.T) {
	f := newReconcileFixture(t)
	ctx := context.Background()
	running := f.addAgent("running", "running", "working")
	before := f.snapshotAgents(running)

	require.NoError(t, f.s.UpdateRuntimeBrokerHeartbeat(ctx, f.brokerID, store.BrokerStatusOffline))
	f.send(noListingHeartbeat())

	broker, err := f.s.GetRuntimeBroker(ctx, f.brokerID)
	require.NoError(t, err)
	assert.Equal(t, store.BrokerStatusOnline, broker.Status, "the heartbeat marks the broker online")
	f.assertAgentsUnchanged(before)
}

// TestHeartbeat_StartingPhase (ptone/scion#4756): a complete inventory
// whose entries report Phase and ContainerStatus "starting" (a start the
// runtime has not confirmed, for example one interrupted by a crash) does
// not stop, error or drop the agent, and the missing-agent reconcile does
// not treat it as missing. A provisioning row moves to starting, a starting
// row stays starting, and a running row stays running through the
// heartbeat's active-phase regression guard (intentional). A stopped or
// error row stays terminal: the heartbeat's terminal guard keeps a phase an
// explicit lifecycle write set (telling a crash-left start from a stale
// report is left to ptone/scion#4757 / ptone/scion#4759), and its stored
// container status is not set to the live "starting" either, so it never
// reads starting next to a terminal phase (ptone/scion#3607). An omitted
// running agent in the same inventory gets a missing clock, which shows the
// reconcile ran.
func TestHeartbeat_StartingPhase(t *testing.T) {
	f := newReconcileFixture(t)
	provisioning := f.addAgent("provisioning", string(state.PhaseProvisioning), "")
	starting := f.addAgent("starting", string(state.PhaseStarting), "")
	running := f.addAgent("running", string(state.PhaseRunning), "working")
	stopped := f.addAgent("stopped", string(state.PhaseStopped), "")
	errored := f.addAgent("errored", string(state.PhaseError), "")
	omitted := f.addAgent("omitted", string(state.PhaseRunning), "working")
	reported := []*store.Agent{provisioning, starting, running, stopped, errored}

	send := func() {
		hbAgents := make([]brokerAgentHeartbeat, 0, len(reported))
		for _, a := range reported {
			hbAgents = append(hbAgents, brokerAgentHeartbeat{
				Slug:            a.Slug,
				Phase:           string(state.PhaseStarting),
				ContainerStatus: "starting",
				RuntimeTarget:   "docker",
			})
		}
		f.send(brokerHeartbeatRequest{
			Status:    store.BrokerStatusOnline,
			Inventory: completeInventory(),
			Projects:  []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: hbAgents}},
		})
	}

	check := func(round string) {
		t.Helper()
		want := map[string]string{
			provisioning.ID: string(state.PhaseStarting),
			starting.ID:     string(state.PhaseStarting),
			running.ID:      string(state.PhaseRunning),
			stopped.ID:      string(state.PhaseStopped),
			errored.ID:      string(state.PhaseError),
		}
		wantContainerStatus := map[string]string{
			provisioning.ID: "starting",
			starting.ID:     "starting",
			running.ID:      "starting",
			stopped.ID:      "",
			errored.ID:      "",
		}
		for _, a := range reported {
			got := f.get(a.ID)
			assert.Equal(t, want[a.ID], got.Phase, "%s: phase of %s", round, a.Slug)
			assert.Equal(t, wantContainerStatus[a.ID], got.ContainerStatus, "%s: container status of %s", round, a.Slug)
			assert.Empty(t, got.ExitReason, "%s: exit reason of %s", round, a.Slug)
			assert.Nil(t, got.ExitCode, "%s: exit code of %s", round, a.Slug)
			assert.True(t, got.DeletedAt.IsZero(), "%s: %s is not deleted", round, a.Slug)
			assert.False(t, f.hasClock(a.ID), "%s: %s must not start a missing clock", round, a.Slug)
		}
		assert.Equal(t, "working", f.get(running.ID).Activity, "%s: running activity is kept", round)
	}

	send()
	check("first heartbeat")
	require.True(t, f.hasClock(omitted.ID), "the omitted agent starts a missing clock, so the reconcile ran")

	send()
	check("second heartbeat")
}

// TestHeartbeat_StartingKeepsCreateLaunchActive (ptone/scion#5365): during
// an async create on Kubernetes the broker heartbeat reports an agent whose
// pod is still Pending (waiting for a node) as phase starting, container
// status "Pending" (the runtime's List mapping; see TestList_PendingPodPhase
// in pkg/runtime). This pins the hub side of that contract: the row moves to
// starting and the active launch stays open, so the broker's own succeeded
// or failed report (for example a capacity timeout) still decides how the
// launch ends, and the CLI keeps waiting. A heartbeat reporting running for a
// Running pod still ends the launch as running_observed, which shows the
// heartbeat reached the store. No hub code changed for #5365, so this test
// passes without the runtime change too.
func TestHeartbeat_StartingKeepsCreateLaunchActive(t *testing.T) {
	f := newReconcileFixture(t)
	ctx := context.Background()
	onKubernetes := func(a *store.Agent) { a.Runtime = "kubernetes" }
	pending := f.addAgent("pending-pod", string(state.PhaseProvisioning), "", onKubernetes, withRuntimeTarget(k8sTargetA))
	running := f.addAgent("running-pod", string(state.PhaseProvisioning), "", onKubernetes, withRuntimeTarget(k8sTargetA))
	for _, a := range []*store.Agent{pending, running} {
		_, err := f.s.BeginLaunch(ctx, a.ID, store.LaunchKindCreate, 10*time.Minute)
		require.NoError(t, err, "begin launch for %s", a.Slug)
		require.Equal(t, store.LaunchStateActive, f.get(a.ID).LaunchState, "launch of %s is active before the heartbeat", a.Slug)
	}

	f.send(brokerHeartbeatRequest{
		Status: store.BrokerStatusOnline,
		Projects: []brokerProjectHeartbeat{{ProjectID: f.projectID, Agents: []brokerAgentHeartbeat{
			{Slug: pending.Slug, Phase: string(state.PhaseStarting), ContainerStatus: "Pending", RuntimeTarget: k8sTargetA},
			{Slug: running.Slug, Phase: string(state.PhaseRunning), ContainerStatus: "Running", RuntimeTarget: k8sTargetA},
		}}},
	})

	gotPending := f.get(pending.ID)
	assert.Equal(t, string(state.PhaseStarting), gotPending.Phase, "a Pending pod's agent moves to starting, not running")
	assert.Equal(t, "Pending", gotPending.ContainerStatus)
	assert.Equal(t, store.LaunchStateActive, gotPending.LaunchState, "a Pending pod's heartbeat must not end the launch")
	assert.Empty(t, gotPending.LaunchEndReason, "a Pending pod's heartbeat must not record a launch end reason")

	gotRunning := f.get(running.ID)
	assert.Equal(t, string(state.PhaseRunning), gotRunning.Phase)
	assert.Equal(t, store.LaunchStateEnded, gotRunning.LaunchState, "a running heartbeat ends the launch")
	assert.Equal(t, store.LaunchEndReasonRunningObserved, gotRunning.LaunchEndReason)
}

func withPendingTarget(pending string) func(a *store.Agent) {
	return func(a *store.Agent) {
		a.AppliedConfig = &store.AgentAppliedConfig{RuntimeTargetPending: pending}
	}
}

// flatPendingFixture is a flat Runtime Broker (one runtime target, listed as
// "docker" in its heartbeats) with a running agent that has no recorded
// target, made online and fresh by one heartbeat.
type flatPendingFixture struct {
	t *testing.T
	f *flatHubFixture
	a *store.Agent
}

func newFlatPendingFixture(t *testing.T, mutate func(a *store.Agent)) *flatPendingFixture {
	t.Helper()
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.pinnedAgentWith(t, "pending", string(state.PhaseRunning), func(a *store.Agent) {
		a.Activity = "working"
		a.LastSeen = time.Now().Add(-time.Hour)
		if mutate != nil {
			mutate(a)
		}
	})
	p := &flatPendingFixture{t: t, f: f, a: a}
	p.send(completeInventory())
	return p
}

// send sends an online heartbeat with inv and the given agent reports.
func (p *flatPendingFixture) send(inv *brokerInventory, agents ...brokerAgentHeartbeat) {
	p.t.Helper()
	sendFlatHeartbeat(p.t, p.f, p.f.flat.ID, brokerHeartbeatRequest{
		Status:    store.BrokerStatusOnline,
		Inventory: inv,
		Projects:  []brokerProjectHeartbeat{{ProjectID: p.f.project.ID, Agents: agents}},
	})
}

func (p *flatPendingFixture) hasClock() bool {
	tr := &p.f.srv.missingAgents
	tr.mu.Lock()
	defer tr.mu.Unlock()
	_, ok := tr.since[p.f.flat.ID][p.a.ID]
	return ok
}

func (p *flatPendingFixture) expireClock() {
	p.t.Helper()
	tr := &p.f.srv.missingAgents
	tr.mu.Lock()
	defer tr.mu.Unlock()
	require.Contains(p.t, tr.since[p.f.flat.ID], p.a.ID, "agent has no missing clock")
	tr.since[p.f.flat.ID][p.a.ID] = time.Now().Add(-2 * p.f.srv.missingAgentGrace())
}

func (p *flatPendingFixture) get() *store.Agent {
	p.t.Helper()
	got, err := p.f.s.GetAgent(context.Background(), p.a.ID)
	require.NoError(p.t, err)
	return got
}

// TestReconcileMissing_FlatBrokerContainerGoneRightAfterStart
// (ptone/scion#7251): on a flat Runtime Broker a start is accepted (the
// recorded target is cleared and the pending target recorded), and the
// container disappears before any heartbeat lists the agent. Complete
// inventories of the broker's one target omit the agent for longer than the
// grace period, so the agent is reconciled against its pending target.
func TestReconcileMissing_FlatBrokerContainerGoneRightAfterStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string // recorded before the start; "" means none
	}{
		{"previous target", "docker"},
		{"no previous target", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newFlatPendingFixture(t, func(a *store.Agent) { a.AppliedConfig.RuntimeTarget = tc.target })
			_, _, err := p.f.s.ClearAgentRuntimeTarget(context.Background(), p.a.ID, true) // the accepted start
			require.NoError(t, err)
			cfg := p.get().AppliedConfig
			require.Empty(t, cfg.RuntimeTarget)
			require.NotEmpty(t, cfg.RuntimeTargetPending)

			p.send(completeInventory())
			require.True(t, p.hasClock(), "the pending target starts the clock")
			assert.Equal(t, string(state.PhaseRunning), p.get().Phase)
			p.expireClock()
			p.send(completeInventory())
			got := p.get()
			assert.Equal(t, string(state.PhaseError), got.Phase)
			assert.Equal(t, string(state.ExitReasonContainerMissing), got.ExitReason)
		})
	}
}

// TestReconcileMissing_FlatBrokerPendingGuards: an agent with only a pending
// target on a flat Runtime Broker is not concluded when any guard fails.
func TestReconcileMissing_FlatBrokerPendingGuards(t *testing.T) {
	pending := func(p string) func(a *store.Agent) {
		return func(a *store.Agent) { a.AppliedConfig.RuntimeTargetPending = p }
	}
	// blocked starts the clock with a complete inventory, expires it, runs
	// second and asserts the agent is still running.
	blocked := func(t *testing.T, p *flatPendingFixture, second func()) {
		t.Helper()
		p.send(completeInventory())
		require.True(t, p.hasClock())
		p.expireClock()
		second()
		got := p.get()
		assert.Equal(t, string(state.PhaseRunning), got.Phase)
		assert.Empty(t, got.ExitReason)
	}

	t.Run("listing failed", func(t *testing.T) {
		p := newFlatPendingFixture(t, pending(store.RuntimeTargetPendingDefault))
		blocked(t, p, func() {
			p.send(&brokerInventory{Targets: []brokerInventoryTarget{{ID: "docker", Complete: false}}})
		})
		assert.False(t, p.hasClock())
	})

	t.Run("no target listed", func(t *testing.T) {
		p := newFlatPendingFixture(t, pending(store.RuntimeTargetPendingDefault))
		blocked(t, p, func() { p.send(&brokerInventory{}) })
	})

	t.Run("more than one target listed", func(t *testing.T) {
		p := newFlatPendingFixture(t, pending(store.RuntimeTargetPendingDefault))
		blocked(t, p, func() { p.send(completeInventory("docker", k8sTargetA)) })
		assert.False(t, p.hasClock(), "a heartbeat that is not flat-shaped proves nothing")
	})

	t.Run("pending target differs from the listed target", func(t *testing.T) {
		p := newFlatPendingFixture(t, pending(k8sTargetA))
		p.send(completeInventory())
		assert.False(t, p.hasClock())
		p.send(completeInventory())
		assert.Equal(t, string(state.PhaseRunning), p.get().Phase)
	})

	t.Run("lifecycle operation in flight", func(t *testing.T) {
		p := newFlatPendingFixture(t, pending(store.RuntimeTargetPendingDefault))
		blocked(t, p, func() {
			end := p.f.srv.beginLifecycleOp(p.a.ID)
			defer end()
			p.send(completeInventory())
		})
	})

	t.Run("recent last_seen", func(t *testing.T) {
		p := newFlatPendingFixture(t, func(a *store.Agent) {
			a.AppliedConfig.RuntimeTargetPending = store.RuntimeTargetPendingDefault
			a.LastSeen = time.Now()
		})
		blocked(t, p, func() { p.send(completeInventory()) })
	})

	t.Run("agent listed", func(t *testing.T) {
		p := newFlatPendingFixture(t, pending(store.RuntimeTargetPendingDefault))
		blocked(t, p, func() { p.send(completeInventory(), flatAgentHeartbeat(p.a.Slug)) })
		assert.False(t, p.hasClock(), "a listed agent is present")
	})
}

// TestReconcileMissing_NonFlatBrokerIgnoresPending: on a Runtime Broker that
// is not flat, the heartbeat lists only the targets the broker has
// registered, so an agent may run on a runtime the inventory does not list
// at all while every listed target is complete. Its pending target is not
// used, so it is never concluded.
func TestReconcileMissing_NonFlatBrokerIgnoresPending(t *testing.T) {
	for _, pending := range []string{store.RuntimeTargetPendingDefault, "docker"} {
		t.Run(pending, func(t *testing.T) {
			f := newReconcileFixture(t)
			// The agent runs on a Kubernetes target the broker has not
			// registered yet, so no heartbeat lists it.
			a := f.addAgent("unlisted-runtime", "running", "working", withPendingTarget(pending))
			for i := 0; i < 3; i++ {
				f.heartbeat(completeInventory("docker"))
				assert.False(t, f.hasClock(a.ID), "no clock without a recorded target")
			}
			f.assertUntouched(a.ID, "running")
		})
	}
}

// TestHeartbeat_RecordedTargetDropsPending: once two heartbeats have
// recorded a target, the pending target is gone and the recorded target is
// what the reconcile uses.
func TestHeartbeat_RecordedTargetDropsPending(t *testing.T) {
	f := newReconcileFixture(t)
	a := f.addAgent("listed", "running", "working", withPendingTarget(k8sTargetB))
	f.heartbeat(completeInventory(), a.Slug)
	assert.Equal(t, k8sTargetB, f.get(a.ID).AppliedConfig.RuntimeTargetPending, "a candidate alone keeps the pending target")
	f.heartbeat(completeInventory(), a.Slug)
	got := f.get(a.ID)
	assert.Equal(t, "docker", got.AppliedConfig.RuntimeTarget)
	assert.Empty(t, got.AppliedConfig.RuntimeTargetPending)
}

func TestReconcileTarget(t *testing.T) {
	one := &brokerHeartbeatRequest{Inventory: completeInventory("docker")}
	two := &brokerHeartbeatRequest{Inventory: completeInventory("docker", k8sTargetA)}
	failed := &brokerHeartbeatRequest{Inventory: &brokerInventory{Targets: []brokerInventoryTarget{{ID: "docker", Complete: false}}}}
	cfg := func(target, pending string) *store.Agent {
		return &store.Agent{AppliedConfig: &store.AgentAppliedConfig{RuntimeTarget: target, RuntimeTargetPending: pending}}
	}
	def := store.RuntimeTargetPendingDefault
	for _, tc := range []struct {
		name string
		a    *store.Agent
		hb   *brokerHeartbeatRequest
		flat bool
		want string
	}{
		{"recorded target wins", cfg(k8sTargetA, def), one, true, k8sTargetA},
		{"recorded target on a non-flat broker", cfg(k8sTargetA, ""), two, false, k8sTargetA},
		{"flat: default maps to the sole target", cfg("", def), one, true, "docker"},
		{"flat: concrete pending equal to the sole target", cfg("", "docker"), one, true, "docker"},
		{"flat: concrete pending differs from the sole target", cfg("", k8sTargetA), one, true, ""},
		{"flat: two targets listed", cfg("", def), two, true, ""},
		{"flat: sole target incomplete", cfg("", def), failed, true, ""},
		{"flat: no inventory", cfg("", def), &brokerHeartbeatRequest{}, true, ""},
		{"flat: empty inventory", cfg("", def), &brokerHeartbeatRequest{Inventory: &brokerInventory{}}, true, ""},
		{"non-flat: pending not used", cfg("", def), one, false, ""},
		{"non-flat: concrete pending not used", cfg("", "docker"), one, false, ""},
		{"neither", cfg("", ""), one, true, ""},
		{"no applied config", &store.Agent{}, one, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, reconcileTarget(tc.a, tc.hb, tc.flat))
		})
	}
}
