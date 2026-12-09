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

package store

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentHoldsBrokerCapacity_HeldAgentsDoNotCount(t *testing.T) {
	// A held agent is logically being deleted and must not count toward active
	// capacity even when ContainerStopFailed left Phase="running" or a queued
	// stop was present (ptone/scion#10610).
	for _, tc := range []struct {
		name  string
		agent *Agent
		want  bool
	}{
		{
			name:  "nil agent",
			agent: nil,
			want:  false,
		},
		{
			name:  "running non-held agent counts",
			agent: &Agent{Phase: string(state.PhaseRunning)},
			want:  true,
		},
		{
			name:  "running agent with failed delete still counts",
			agent: &Agent{Phase: string(state.PhaseRunning), DeletionState: DeletionStateFailed},
			want:  true,
		},
		{
			name: "held agent with phase running (ContainerStopFailed) does not count",
			agent: &Agent{
				Phase:         string(state.PhaseRunning),
				DeletionState: DeletionStateHeld,
				DeletionCode:  DeletionCodeCapturePending,
			},
			want: false,
		},
		{
			name: "held agent with stop_queued does not count",
			agent: &Agent{
				Phase:           string(state.PhaseStopped),
				ContainerStatus: ContainerStatusStopQueued,
				DeletionState:   DeletionStateHeld,
				DeletionCode:    DeletionCodeCapturePending,
			},
			want: false,
		},
		{
			name: "held retry in flight (deleting + capture_pending) does not count",
			agent: &Agent{
				Phase:         string(state.PhaseRunning),
				DeletionState: DeletionStateDeleting,
				DeletionCode:  DeletionCodeCapturePending,
			},
			want: false,
		},
		{
			name: "stopped non-held agent does not count",
			agent: &Agent{
				Phase: string(state.PhaseStopped),
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AgentHoldsBrokerCapacity(tc.agent))
		})
	}

	// AgentReleaseCond.NotCounted must allow releasing a held agent's
	// reservation even while Phase is still "running".
	heldRunning := &Agent{
		RunID:         "run-1",
		Phase:         string(state.PhaseRunning),
		DeletionState: DeletionStateHeld,
		DeletionCode:  DeletionCodeCapturePending,
	}
	cond := AgentReleaseCond{
		ExpectedRunID:    "run-1",
		NoStartKindClaim: true,
		NotCounted:       true,
	}
	assert.True(t, cond.Holds(heldRunning), "NotCounted must hold for a held agent even when Phase=running")
}

func TestAgentReleaseCond_NotCountedPhase(t *testing.T) {
	baseCond := AgentReleaseCond{
		ExpectedRunID:   "run-1",
		ExpectedClaimID: "claim-1",
		NotCountedPhase: true,
	}
	for _, tc := range []struct {
		name  string
		agent *Agent
		want  bool
	}{
		{
			name:  "stopped with matching claim releases",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Phase: string(state.PhaseStopped)},
			want:  true,
		},
		{
			name:  "suspended with matching claim releases",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Phase: string(state.PhaseSuspended)},
			want:  true,
		},
		{
			name:  "running with matching claim refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Phase: string(state.PhaseRunning)},
			want:  false,
		},
		{
			name:  "starting with matching claim refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Phase: string(state.PhaseStarting)},
			want:  false,
		},
		{
			name:  "active launch on stopped row refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Phase: string(state.PhaseStopped), LaunchState: LaunchStateActive},
			want:  false,
		},
		{
			name:  "stop_queued on stopped row refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Phase: string(state.PhaseStopped), ContainerStatus: ContainerStatusStopQueued},
			want:  false,
		},
		{
			name:  "mismatched claim on stopped row refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-2", StartClaimKind: StartClaimUser, Phase: string(state.PhaseStopped)},
			want:  false,
		},
		{
			name:  "capture-held running row with matching claim releases",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Phase: string(state.PhaseRunning), DeletionState: DeletionStateHeld, DeletionCode: DeletionCodeCapturePending},
			want:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, baseCond.Holds(tc.agent))
		})
	}
}

func TestBrokerQuotaCountedPhase_ExcludesPreDispatchAndResting(t *testing.T) {
	for _, p := range []state.Phase{
		state.PhaseCreated,
		state.PhaseProvisioning,
		state.PhaseStopped,
		state.PhaseSuspended,
		state.PhaseError,
		state.PhaseHalted,
	} {
		assert.False(t, BrokerQuotaCountedPhase(string(p)), "phase %q must not be counted", p)
	}
	for _, p := range []state.Phase{
		state.PhaseCloning,
		state.PhaseStarting,
		state.PhaseRunning,
		state.PhaseStopping,
	} {
		assert.True(t, BrokerQuotaCountedPhase(string(p)), "phase %q must be counted", p)
	}
}

func TestAgentHoldsBrokerCapacityAt_ClaimsLaunchesPreDispatchAndLegacy(t *testing.T) {
	const grace = 30 * time.Minute
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name             string
		agent            *Agent
		now              time.Time
		grace            time.Duration
		countPreDispatch bool
		want             bool
	}{
		{
			name:  "created without claim does not count when countPreDispatch=false",
			agent: &Agent{Phase: string(state.PhaseCreated)},
			now:   base, grace: grace, countPreDispatch: false, want: false,
		},
		{
			name:  "provisioning without claim does not count when countPreDispatch=false",
			agent: &Agent{Phase: string(state.PhaseProvisioning)},
			now:   base, grace: grace, countPreDispatch: false, want: false,
		},
		{
			name:  "created counts when countPreDispatch=true",
			agent: &Agent{Phase: string(state.PhaseCreated)},
			now:   base, grace: grace, countPreDispatch: true, want: true,
		},
		{
			name:  "provisioning counts when countPreDispatch=true",
			agent: &Agent{Phase: string(state.PhaseProvisioning)},
			now:   base, grace: grace, countPreDispatch: true, want: true,
		},
		{
			name:  "non-stop StartClaimLive on stopped holds capacity",
			agent: &Agent{Phase: string(state.PhaseStopped), StartClaimID: "c1", StartClaimKind: StartClaimUser, StartClaimState: StartClaimLive},
			now:   base, grace: grace, want: true,
		},
		{
			name:  "non-stop StartClaimUnconfirmed on created holds capacity",
			agent: &Agent{Phase: string(state.PhaseCreated), StartClaimID: "c1", StartClaimKind: StartClaimCreate, StartClaimState: StartClaimUnconfirmed},
			now:   base, grace: grace, want: true,
		},
		{
			name:  "StartClaimStop on stopped does not hold capacity",
			agent: &Agent{Phase: string(state.PhaseStopped), StartClaimID: "c1", StartClaimKind: StartClaimStop},
			now:   base, grace: grace, want: false,
		},
		{
			name:  "LaunchStateActive on created holds capacity",
			agent: &Agent{Phase: string(state.PhaseCreated), LaunchState: LaunchStateActive},
			now:   base, grace: grace, want: true,
		},
		{
			name:  "capture-held overrides start claim and launch state",
			agent: &Agent{Phase: string(state.PhaseRunning), StartClaimID: "c1", StartClaimKind: StartClaimUser, LaunchState: LaunchStateActive, DeletionState: DeletionStateHeld, DeletionCode: DeletionCodeCapturePending},
			now:   base, grace: grace, want: false,
		},
		{
			name:  "legacy running+created+zero LastSeen at 29m59s holds capacity",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: base},
			now:   base.Add(grace - time.Second), grace: grace, want: true,
		},
		{
			name:  "legacy running+created+zero LastSeen at exactly 30m00s released",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: base},
			now:   base.Add(grace), grace: grace, want: false,
		},
		{
			name:  "legacy running+created+zero LastSeen fails closed on zero now",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: base},
			now:   time.Time{}, grace: grace, want: true,
		},
		{
			name:  "legacy running+created+zero LastSeen fails closed on zero grace",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: base},
			now:   base.Add(time.Hour), grace: 0, want: true,
		},
		{
			name:  "legacy running+created+zero LastSeen fails closed on zero Created",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created"},
			now:   base.Add(time.Hour), grace: grace, want: true,
		},
		{
			name:  "legacy running+created+zero LastSeen fails closed on future Created",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: base.Add(time.Hour)},
			now:   base, grace: grace, want: true,
		},
		{
			name:  "running+created with non-zero LastSeen still counts after 30m",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: base, LastSeen: base.Add(time.Minute)},
			now:   base.Add(time.Hour), grace: grace, want: true,
		},
		{
			name:  "running+non-created with zero LastSeen still counts after 30m",
			agent: &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "running", Created: base},
			now:   base.Add(time.Hour), grace: grace, want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AgentHoldsBrokerCapacityAt(tc.agent, tc.now, tc.grace, tc.countPreDispatch))
		})
	}

	// Verify 29m59s vs 30m00s boundary across all 24 hours of the day in 3 timezones
	// (including around UTC midnight).
	zones := []string{"UTC", "America/Los_Angeles", "Asia/Tokyo"}
	for _, z := range zones {
		loc, err := time.LoadLocation(z)
		require.NoError(t, err)
		for hour := 0; hour < 24; hour++ {
			created := time.Date(2026, 12, 7, hour, 45, 0, 0, loc)
			legacy := &Agent{Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: created}
			assert.True(t, AgentHoldsBrokerCapacityAt(legacy, created.Add(grace-time.Second), grace, false),
				"zone=%s hour=%d 29m59s must hold capacity", z, hour)
			assert.False(t, AgentHoldsBrokerCapacityAt(legacy, created.Add(grace), grace, false),
				"zone=%s hour=%d 30m00s must expire", z, hour)
		}
	}
}

func TestAgentReleaseCond_HoldsAt_CountPreDispatchAndLegacyGrace(t *testing.T) {
	const grace = 30 * time.Minute
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	createdRow := &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimCreate, Phase: string(state.PhaseCreated)}
	legacyExpired := &Agent{RunID: "run-1", StartClaimID: "claim-1", StartClaimKind: StartClaimUser, Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: base}

	// NotCountedPhase propagates CountPreDispatch (L1):
	inClaimSteady := AgentReleaseCond{ExpectedRunID: "run-1", ExpectedClaimID: "claim-1", NotCountedPhase: true, LegacyRunningGrace: grace, CountPreDispatch: false}
	inClaimRolling := AgentReleaseCond{ExpectedRunID: "run-1", ExpectedClaimID: "claim-1", NotCountedPhase: true, LegacyRunningGrace: grace, CountPreDispatch: true}
	assert.True(t, inClaimSteady.HoldsAt(createdRow, base), "NotCountedPhase with CountPreDispatch=false releases created")
	assert.False(t, inClaimRolling.HoldsAt(createdRow, base), "NotCountedPhase with CountPreDispatch=true keeps created")

	// NotCountedPhase propagates LegacyRunningGrace (L1):
	assert.False(t, inClaimSteady.HoldsAt(legacyExpired, base.Add(grace-time.Second)), "NotCountedPhase keeps legacy row at 29m59s")
	assert.True(t, inClaimSteady.HoldsAt(legacyExpired, base.Add(grace)), "NotCountedPhase releases legacy row at 30m00s")
	assert.False(t, inClaimSteady.HoldsAt(legacyExpired, time.Time{}), "NotCountedPhase fails closed on zero now")

	// NotCounted with CountPreDispatch and LegacyRunningGrace:
	preClaimExpired := &Agent{RunID: "run-1", Phase: string(state.PhaseRunning), ContainerStatus: "created", Created: base}
	preClaimCreated := &Agent{RunID: "run-1", Phase: string(state.PhaseCreated)}
	preSteady := AgentReleaseCond{ExpectedRunID: "run-1", NoStartKindClaim: true, NotCounted: true, LegacyRunningGrace: grace, CountPreDispatch: false}
	preRolling := AgentReleaseCond{ExpectedRunID: "run-1", NoStartKindClaim: true, NotCounted: true, LegacyRunningGrace: grace, CountPreDispatch: true}
	assert.True(t, preSteady.HoldsAt(preClaimCreated, base))
	assert.False(t, preRolling.HoldsAt(preClaimCreated, base))
	assert.False(t, preSteady.HoldsAt(preClaimExpired, base.Add(grace-time.Second)))
	assert.True(t, preSteady.HoldsAt(preClaimExpired, base.Add(grace)))
	assert.False(t, preSteady.HoldsAt(preClaimExpired, time.Time{}))
}

func TestAgentReleaseCond_OnlyIfDeleteHeld(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	liveLease := now.Add(time.Minute)
	exactBoundaryLease := now
	expiredLease := now.Add(-time.Second)

	cond := AgentReleaseCond{
		ExpectedRunID:    "run-1",
		ExpectedClaimID:  "claim-1",
		OnlyIfDeleteHeld: true,
	}

	for _, tc := range []struct {
		name  string
		agent *Agent
		now   time.Time
		want  bool
	}{
		{
			name:  "live deleting lease releases",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseStopping), DeletionState: DeletionStateDeleting, DeletionLeaseAt: &liveLease},
			now:   now,
			want:  true,
		},
		{
			name:  "exact boundary deleting lease (leaseAt == now) refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseStopping), DeletionState: DeletionStateDeleting, DeletionLeaseAt: &exactBoundaryLease},
			now:   now,
			want:  false,
		},
		{
			name:  "expired deleting lease refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseStopping), DeletionState: DeletionStateDeleting, DeletionLeaseAt: &expiredLease},
			now:   now,
			want:  false,
		},
		{
			name:  "failed/rolled-back delete on running row refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseRunning), DeletionState: DeletionStateFailed},
			now:   now,
			want:  false,
		},
		{
			name:  "no delete on running row refuses",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseRunning)},
			now:   now,
			want:  false,
		},
		{
			name:  "finalizing row releases even with expired lease",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseStopping), DeletionState: DeletionStateFinalizing, DeletionLeaseAt: &expiredLease},
			now:   now,
			want:  true,
		},
		{
			name:  "capture-held row releases even on running phase",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseRunning), DeletionState: DeletionStateHeld, DeletionCode: DeletionCodeCapturePending},
			now:   now,
			want:  true,
		},
		{
			name:  "soft-deleted row releases even with zero now",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseStopping), DeletedAt: now},
			now:   time.Time{},
			want:  true,
		},
		{
			name:  "non-soft-deleted deleting row fails closed on zero now",
			agent: &Agent{RunID: "run-1", StartClaimID: "claim-1", Phase: string(state.PhaseStopping), DeletionState: DeletionStateDeleting, DeletionLeaseAt: &expiredLease},
			now:   time.Time{},
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cond.HoldsAt(tc.agent, tc.now))
		})
	}
}

func TestAgentReleaseCond_OnlyIfAgentAbsent(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	liveLease := now.Add(time.Minute)
	cond := AgentReleaseCond{OnlyIfAgentAbsent: true}

	for _, tc := range []struct {
		name  string
		agent *Agent
		want  bool
	}{
		{name: "nil agent (absent row) releases", agent: nil, want: true},
		{name: "running agent refuses", agent: &Agent{RunID: "run-1", Phase: string(state.PhaseRunning)}, want: false},
		{name: "starting agent refuses", agent: &Agent{RunID: "run-1", Phase: string(state.PhaseStarting), StartClaimID: "c1"}, want: false},
		{name: "created agent refuses", agent: &Agent{RunID: "run-1", Phase: string(state.PhaseCreated)}, want: false},
		{name: "stopped agent refuses", agent: &Agent{RunID: "run-1", Phase: string(state.PhaseStopped)}, want: false},
		{name: "delete-held agent refuses", agent: &Agent{RunID: "run-1", Phase: string(state.PhaseStopping), DeletionState: DeletionStateDeleting, DeletionLeaseAt: &liveLease}, want: false},
		{name: "soft-deleted agent refuses", agent: &Agent{RunID: "run-1", Phase: string(state.PhaseStopped), DeletedAt: now}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cond.HoldsAt(tc.agent, now))
		})
	}

	// Without OnlyIfAgentAbsent, nil agent fails closed.
	assert.False(t, (AgentReleaseCond{}).HoldsAt(nil, now))
}
