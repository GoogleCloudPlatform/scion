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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/stretchr/testify/assert"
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
